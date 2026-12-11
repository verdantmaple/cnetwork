package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"cnetwork/internal/addressreport"
	"cnetwork/internal/channel"
	"cnetwork/internal/config"
	"cnetwork/internal/iphistory"
	"cnetwork/internal/mtproto"
)

// 本文件是 MTProto 入口和公网 IP 变更日志两组接口。
//
//	GET   /v1/mtproto                     入口状态、链接、统计
//	PATCH /v1/mtproto                     修改设置（启用/端口/上游/对外地址），立即生效
//	POST  /v1/mtproto/secret              生成新密钥（旧链接立即失效）
//	POST  /v1/mtproto/test-upstream       测试上游能否连到 Telegram 服务器
//	GET   /v1/address-report/history      公网 IP 变更日志（本机记录；?server=1 时附带服务器记录）

// mtprotoPayload 是 PATCH /v1/mtproto 的请求体。
// 字段都是指针：没出现的字段保持原值不变（PATCH 语义）。
type mtprotoPayload struct {
	Enabled    *bool   `json:"enabled"`
	Listen     *string `json:"listen"`
	Port       *int    `json:"port"`
	Upstream   *string `json:"upstream"`
	PublicHost *string `json:"publicHost"`
}

// handleGetMTProto 返回 MTProto 入口状态。
// 没有注入 MTProto 服务（比如测试里）时返回 501。
func (s *Server) handleGetMTProto(w http.ResponseWriter, r *http.Request) {
	if s.MTProto == nil {
		writeErr(w, http.StatusNotImplemented, fmt.Errorf("此实例未启用 MTProto 功能"))
		return
	}
	writeJSON(w, http.StatusOK, s.MTProto.Status())
}

// handleUpdateMTProto 修改 MTProto 设置并立即重启入口。
//
// 首次启用时自动补齐：没有端口就用默认端口，没有密钥就生成一个。
// 配置校验失败（端口冲突、地址格式错）返回 400，配置文件不变。
// 配置保存成功但入口启动失败（比如端口被别的程序占用）时仍返回 200，
// 失败原因在返回状态的 error 字段里 —— 配置已经改了，这时报 4xx 会让人误以为没保存。
func (s *Server) handleUpdateMTProto(w http.ResponseWriter, r *http.Request) {
	if s.MTProto == nil {
		writeErr(w, http.StatusNotImplemented, fmt.Errorf("此实例未启用 MTProto 功能"))
		return
	}
	var p mtprotoPayload
	if err := decode(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	// 在当前配置上合并本次修改。
	next := s.Manager.Config().MTProto
	if p.Enabled != nil {
		next.Enabled = *p.Enabled
	}
	if p.Listen != nil {
		next.Listen = *p.Listen
	}
	if p.Port != nil {
		next.Port = *p.Port
	}
	if p.Upstream != nil {
		next.Upstream = *p.Upstream
	}
	if p.PublicHost != nil {
		next.PublicHost = *p.PublicHost
	}
	if next.Enabled && next.Port == 0 {
		next.Port = mtproto.DefaultPort
	}
	if next.Enabled && next.Secret == "" {
		next.Secret = mtproto.NewSecret("")
	}

	s.saveAndApplyMTProto(w, next)
}

// handleRotateMTProtoSecret 生成新密钥。
//
// 请求体可选 {"domain": "伪装域名"}，留空沿用当前密钥里的域名（没有就用默认域名）。
// 换密钥后旧的 tg:// 链接立即失效，所有设备都要重新导入新链接 ——
// 这正是它的用途：密钥泄露时让旧链接作废。
func (s *Server) handleRotateMTProtoSecret(w http.ResponseWriter, r *http.Request) {
	if s.MTProto == nil {
		writeErr(w, http.StatusNotImplemented, fmt.Errorf("此实例未启用 MTProto 功能"))
		return
	}
	var p struct {
		Domain string `json:"domain"`
	}
	if err := decodeOptional(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	next := s.Manager.Config().MTProto
	domain := p.Domain
	if domain == "" {
		domain = config.MTProtoSecretDomain(next.Secret)
	}
	next.Secret = mtproto.NewSecret(domain)
	s.saveAndApplyMTProto(w, next)
}

// saveAndApplyMTProto 保存配置并重启入口，然后写回最新状态。
func (s *Server) saveAndApplyMTProto(w http.ResponseWriter, next config.MTProto) {
	saved, err := s.Manager.UpdateMTProto(next)
	if err != nil {
		code := http.StatusBadRequest
		if !channel.IsNotSaved(err) {
			code = http.StatusInternalServerError
		}
		writeErr(w, code, err)
		return
	}
	// 启动失败的原因已经记进 Status().Error，这里不单独返回。
	_ = s.MTProto.Apply(saved)
	writeJSON(w, http.StatusOK, s.MTProto.Status())
}

// handleTestMTProtoUpstream 测试上游代理能否连到 Telegram 服务器。
//
// 请求体可选 {"upstream": "socks5://..."}：给了就测这个地址（用于保存前试一试），
// 不给就测当前配置里的上游。成功返回连接耗时，失败返回 502 和原因。
func (s *Server) handleTestMTProtoUpstream(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Upstream *string `json:"upstream"`
	}
	if err := decodeOptional(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	upstream := s.Manager.Config().MTProto.Upstream
	if p.Upstream != nil {
		upstream = *p.Upstream
	}
	// 先走一遍配置校验，格式错的地址直接报 400，不去连。
	// 复用 Config.Validate 里的上游格式检查；Port 随便填一个合法值，
	// 只是为了让这段配置不是「全零值」（全零值会跳过校验）。
	probe := config.MTProto{Upstream: upstream, Port: 1}
	if err := (&config.Config{MTProto: probe}).Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	elapsed, err := mtproto.TestUpstream(ctx, upstream)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "latencyMs": elapsed.Milliseconds()})
}

// ipHistoryResponse 是 GET /v1/address-report/history 的返回结构。
type ipHistoryResponse struct {
	// Local 是本机记录的变更日志，从旧到新。
	Local []iphistory.Entry `json:"local"`
	// Server 是上报服务器上的变更记录，只在 ?server=1 时查询。
	Server *serverHistoryView `json:"server,omitempty"`
}

type serverHistoryView struct {
	Entries []addressreport.ServerHistoryEntry `json:"entries"`
	// Error 是查询失败的原因（服务器连不上、版本过旧等）。
	// 查询失败不算整个请求失败：本机记录照样返回。
	Error string `json:"error,omitempty"`
}

// handleIPHistory 返回公网 IP 变更日志。
//
// 本机记录每次都返回（读内存，开销为零）；服务器记录要发一次 HTTPS 请求，
// 只在带 ?server=1 时才查，界面在打开页面和点「刷新」时才带上，
// 避免每 5 秒的自动刷新都去打扰服务器。
func (s *Server) handleIPHistory(w http.ResponseWriter, r *http.Request) {
	resp := ipHistoryResponse{Local: []iphistory.Entry{}}
	if s.IPHistory != nil {
		resp.Local = s.IPHistory.List()
	}
	if r.URL.Query().Get("server") == "1" {
		view := &serverHistoryView{Entries: []addressreport.ServerHistoryEntry{}}
		if s.AddressReporter == nil {
			view.Error = "未启用动态 IP 上报，没有可查询的服务器"
		} else {
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			h, err := s.AddressReporter.FetchServerHistory(ctx)
			if err != nil {
				view.Error = err.Error()
			} else if h.Entries != nil {
				view.Entries = h.Entries
			}
		}
		resp.Server = view
	}
	writeJSON(w, http.StatusOK, resp)
}

// decodeOptional 解析可以为空的 JSON 请求体：空请求体视为没有参数，不报错。
// 不能只看 Content-Length —— 分块传输时它是 -1，得把内容读出来才知道是不是空的。
func decodeOptional(r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<16))
	if err != nil {
		return fmt.Errorf("读取请求体失败: %w", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("请求体解析失败: %w", err)
	}
	return nil
}
