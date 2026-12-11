package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cnetwork/internal/channel"
	"cnetwork/internal/config"
	"cnetwork/internal/logbuf"
	"cnetwork/internal/netif"
	"cnetwork/internal/probe"
	"cnetwork/internal/proxy"
	"cnetwork/internal/selfcheck"
	"cnetwork/internal/traffic"
)

// 本文件是控制面的写操作与辅助查询：通道增删改、日志、流量历史、设置。
// 基础的通道状态查询在 api.go。

// channelPayload 是创建/修改通道的请求体。
//
// 与 config.Channel 分开定义，是为了不把 YAML 的字段命名和可选性
// 直接暴露成 API 契约 —— 两者的演进节奏不同。
type channelPayload struct {
	ID             string       `json:"id"`
	Bind           config.Match `json:"bind"`
	Listen         string       `json:"listen"`
	Port           int          `json:"port"`
	UDPAdvertiseIP *string      `json:"udpAdvertiseIP"`
	DNS            []string     `json:"dns"`
	Route          string       `json:"route"`
	Enabled        bool         `json:"enabled"`
	Auth           *struct {
		Username     string `json:"username"`
		Password     string `json:"password"`
		PasswordFile string `json:"passwordFile"`
	} `json:"auth"`
}

func (p channelPayload) toConfig() config.Channel {
	cc := config.Channel{
		ID:      p.ID,
		Bind:    p.Bind,
		Listen:  p.Listen,
		Port:    p.Port,
		DNS:     p.DNS,
		Route:   p.Route,
		Enabled: p.Enabled,
	}
	if p.Auth != nil && p.Auth.Username != "" {
		cc.Auth = &config.Auth{
			Username:     p.Auth.Username,
			Password:     p.Auth.Password,
			PasswordFile: p.Auth.PasswordFile,
		}
	}
	if p.UDPAdvertiseIP != nil {
		cc.UDPAdvertiseIP = *p.UDPAdvertiseIP
	}
	return cc
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("请求体解析失败: %w", err)
	}
	return nil
}

// decodeChannelPayload 解析通道请求体，并额外报告 auth 字段有没有出现过。
//
// 为什么要多看一眼原始 JSON：Go 把「没有 auth 字段」和「auth 为 null」
// 都解成同一个 nil 指针，可这两者在 PATCH 语义下含义正好相反 ——
// 前者是"别动认证"，后者是"取消认证"。只能回到原始字节里分辨。
//
// 返回的第二个值即 authProvided，直接传给 Manager.UpdateChannel。
func decodeChannelPayload(r *http.Request) (channelPayload, bool, error) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err != nil {
		return channelPayload{}, false, fmt.Errorf("读取请求体失败: %w", err)
	}

	var p channelPayload
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return channelPayload{}, false, fmt.Errorf("请求体解析失败: %w", err)
	}

	// 只关心顶层有没有 auth 这个键，值本身由上面的解码负责。
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil {
		return channelPayload{}, false, fmt.Errorf("请求体解析失败: %w", err)
	}
	_, authProvided := keys["auth"]
	return p, authProvided, nil
}

func (s *Server) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	p, _, err := decodeChannelPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.Manager.AddChannel(p.toConfig()); err != nil {
		// 校验没过 = 什么都没建，必须报成错误。走下面的 warning 分支会
		// 显示"已创建但未启动"，而配置里根本没有这个通道。
		if channel.IsNotSaved(err) {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		// 通道可能已创建但启动失败，这种情况仍然返回状态让界面显示原因
		if st, gerr := s.Manager.Get(p.ID); gerr == nil {
			writeJSON(w, http.StatusCreated, map[string]any{
				"channel": st, "warning": err.Error(),
			})
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	st, _ := s.Manager.Get(p.ID)
	writeJSON(w, http.StatusCreated, st)
}

func (s *Server) handleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, authProvided, err := decodeChannelPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.Manager.UpdateChannel(id, p.toConfig(), authProvided, p.UDPAdvertiseIP != nil); err != nil {
		// 校验没过 = 配置一点没动，必须报成错误。
		//
		// 此前这里一律走下面的 warning 分支，界面于是显示
		// "已保存但启动失败：通道 xxx 监听 0.0.0.0（非回环），必须配置 auth" ——
		// 前半句是假的，配置文件根本没被写过。
		if channel.IsNotSaved(err) {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if st, gerr := s.Manager.Get(id); gerr == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"channel": st, "warning": err.Error(),
			})
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	st, _ := s.Manager.Get(id)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	if err := s.Manager.RemoveChannel(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// trafficView 是单张网卡的流量归档。
type trafficView struct {
	Key     string            `json:"key"`
	Label   string            `json:"label,omitempty"`
	Kind    string            `json:"kind,omitempty"`
	Iface   string            `json:"iface,omitempty"`
	Quota   uint64            `json:"quota,omitempty"`
	WarnAt  int               `json:"warnAt,omitempty"`
	Resets  int               `json:"resets"`
	TotalRx uint64            `json:"totalRx"`
	TotalTx uint64            `json:"totalTx"`
	Periods map[string]period `json:"periods"`
	Current string            `json:"current"`

	// Days 是按自然日的归档，key 形如 "2026-08-21"，供界面画日趋势。
	Days map[string]period `json:"days"`
	// Today 是今天的档位键，界面据此高亮"今天"这一格。
	Today string `json:"today"`
	// MonthRx/MonthTx 是本自然月合计，与账单周期区分开。
	MonthRx uint64 `json:"monthRx"`
	MonthTx uint64 `json:"monthTx"`
}

type period struct {
	Rx uint64 `json:"rx"`
	Tx uint64 `json:"tx"`
}

func (s *Server) handleTraffic(w http.ResponseWriter, r *http.Request) {
	if s.Traffic == nil {
		writeJSON(w, http.StatusOK, map[string]any{"traffic": []trafficView{}})
		return
	}
	cfg := s.Manager.Config()
	all := s.Traffic.All()

	// 把流量键映射回当前的网卡名，方便界面显示。
	// 键用的是 USB vid:pid（见 §6.5），网卡名会随插拔变化，所以反查而不是存名字。
	ifaceOf := map[string]string{}
	for _, st := range s.Manager.List() {
		if st.Iface == nil {
			continue
		}
		key := "if:" + st.Iface.Name
		if st.Iface.USB != "" {
			key = "usb:" + st.Iface.USB
		}
		ifaceOf[key] = st.Iface.Name
	}

	out := make([]trafficView, 0, len(all))
	for key, c := range all {
		v := trafficView{
			Key:     key,
			Iface:   ifaceOf[key],
			Resets:  c.Resets,
			TotalRx: c.TotalRx,
			TotalTx: c.TotalTx,
			Periods: map[string]period{},
		}
		day := 1
		// 用 USB / 网卡名反查标注，拿到配额与 metered 标记
		usb, ifname := "", ifaceOf[key]
		if len(key) > 4 && key[:4] == "usb:" {
			usb = key[4:]
		}
		if lb, ok := cfg.LabelFor(usb, "", ifname); ok {
			v.Label, v.Kind = lb.Label, string(lb.Kind)
			if lb.Quota != nil {
				v.Quota, v.WarnAt, day = uint64(lb.Quota.Monthly), lb.Quota.WarnAt, lb.Quota.BillingDay
			}
		}
		for k, p := range c.Periods {
			v.Periods[k] = period{Rx: p.Rx, Tx: p.Tx}
		}

		// 日档：同时算出本自然月合计，省得界面自己再累加一遍。
		now := time.Now()
		monthPrefix := traffic.MonthKey(now) + "-"
		v.Days = map[string]period{}
		for k, p := range c.Days {
			v.Days[k] = period{Rx: p.Rx, Tx: p.Tx}
			if strings.HasPrefix(k, monthPrefix) {
				v.MonthRx += p.Rx
				v.MonthTx += p.Tx
			}
		}
		v.Today = traffic.DayKey(now)

		v.Current = traffic.PeriodKey(now, day)
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"traffic": out})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if s.Logs == nil {
		writeJSON(w, http.StatusOK, map[string]any{"logs": []logbuf.Entry{}})
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 200
	}
	level := logbuf.Level(r.URL.Query().Get("level"))

	writeJSON(w, http.StatusOK, map[string]any{
		"logs":   s.Logs.Entries(limit, level),
		"counts": s.Logs.Counts(),
	})
}

// settingsPayload 是设置页的读写结构。
type settingsPayload struct {
	Probe struct {
		Interval string `json:"interval"`
		Timeout  string `json:"timeout"`
		Endpoint string `json:"endpoint"`
	} `json:"probe"`
	Interfaces []struct {
		Match config.Match `json:"match"`
		Label string       `json:"label"`
		Kind  string       `json:"kind"`
		Quota *struct {
			Monthly    string `json:"monthly"`
			WarnAt     int    `json:"warnAt"`
			BillingDay int    `json:"billingDay"`
		} `json:"quota"`
	} `json:"interfaces"`
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg := s.Manager.Config()

	var p settingsPayload
	p.Probe.Interval = cfg.Probe.Interval.Std().String()
	p.Probe.Timeout = cfg.Probe.Timeout.Std().String()
	p.Probe.Endpoint = cfg.Probe.Endpoint

	for _, it := range cfg.Interfaces {
		e := struct {
			Match config.Match `json:"match"`
			Label string       `json:"label"`
			Kind  string       `json:"kind"`
			Quota *struct {
				Monthly    string `json:"monthly"`
				WarnAt     int    `json:"warnAt"`
				BillingDay int    `json:"billingDay"`
			} `json:"quota"`
		}{Match: it.Match, Label: it.Label, Kind: string(it.Kind)}
		if it.Quota != nil {
			e.Quota = &struct {
				Monthly    string `json:"monthly"`
				WarnAt     int    `json:"warnAt"`
				BillingDay int    `json:"billingDay"`
			}{
				Monthly:    config.FormatBytes(uint64(it.Quota.Monthly)),
				WarnAt:     it.Quota.WarnAt,
				BillingDay: it.Quota.BillingDay,
			}
		}
		p.Interfaces = append(p.Interfaces, e)
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var p settingsPayload
	if err := decode(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	var pr config.Probe
	if p.Probe.Interval != "" {
		d, err := time.ParseDuration(p.Probe.Interval)
		if err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("探测间隔格式错误: %w", err))
			return
		}
		// 太频繁会烧限流量网卡的套餐，而探测本身没有实时性需求。
		if d < 30*time.Second {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("探测间隔不得短于 30s"))
			return
		}
		pr.Interval = config.Duration(d)
	}
	if p.Probe.Timeout != "" {
		d, err := time.ParseDuration(p.Probe.Timeout)
		if err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("探测超时格式错误: %w", err))
			return
		}
		pr.Timeout = config.Duration(d)
	}
	pr.Endpoint = p.Probe.Endpoint

	var ifs []config.Interface
	for _, e := range p.Interfaces {
		it := config.Interface{Match: e.Match, Label: e.Label, Kind: config.Kind(e.Kind)}
		if e.Quota != nil && e.Quota.Monthly != "" {
			n, err := config.ParseBytes(e.Quota.Monthly)
			if err != nil {
				writeErr(w, http.StatusBadRequest,
					fmt.Errorf("配额 %q 格式错误（如 50GB）: %w", e.Quota.Monthly, err))
				return
			}
			it.Quota = &config.Quota{
				Monthly:    config.Bytes(n),
				WarnAt:     e.Quota.WarnAt,
				BillingDay: e.Quota.BillingDay,
			}
		}
		ifs = append(ifs, it)
	}

	if err := s.Manager.UpdateSettings(pr, ifs); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.handleGetSettings(w, r)
}

// handleProbeInterface 直接探测指定网卡的公网出口，不需要先建通道。
//
// 配置通道之前需要先弄清每张网卡通向哪里 —— 尤其在 Windows 上，
// 网卡名（"以太网 2"）本身看不出是宽带还是手机共享。
// 这个端点让界面能像 winprobe 那样逐个试，避免靠猜来填配置。
func (s *Server) handleProbeInterface(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	it, err := netif.Get(name)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if !it.Usable() {
		writeErr(w, http.StatusBadRequest,
			fmt.Errorf("网卡 %s 不可用于出口（未启用、无 IPv4 或为回环）", name))
		return
	}

	dns := it.DNS
	if v := r.URL.Query().Get("dns"); v != "" {
		dns = strings.Split(v, ",")
	}
	if len(dns) == 0 {
		writeErr(w, http.StatusBadRequest,
			fmt.Errorf("网卡 %s 未下发 DNS，无法探测；可用 ?dns= 指定", name))
		return
	}

	cfg := s.Manager.Config()
	timeout := cfg.Probe.Timeout.Std()
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout+10*time.Second)
	defer cancel()

	d := proxy.NewDialer(it.Name, it.Index, len(it.IPv6) > 0, dns, timeout)
	res, err := probe.ViaDialer(ctx, d.DialContext, cfg.Probe.Endpoint, timeout)
	if err != nil {
		// 失败原因对用户很关键：Linux 上没有默认路由的网卡必须先建路由表，
		// 而这个端点是只读探测，不会去改系统状态。
		hint := ""
		if !it.HasDefaultRoute && it.Gateway != "" {
			hint = "；该网卡没有默认路由，建通道并启用后会自动建立独立路由表再重试"
		}
		writeErr(w, http.StatusBadGateway, fmt.Errorf("%w%s", err, hint))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleSetMetric 调整网卡的路由跃点数。
//
// 用途只有一个：把限流量网卡（手机 USB）的跃点数调高，
// 让普通程序的流量不落到它上面。详见 internal/netif/metric_windows.go。
//
// 请求体 {"deprioritize": true} 设为最高跃点，{"deprioritize": false} 恢复自动。
// 需要 daemon 以管理员权限运行，否则返回 403 并说明原因。
func (s *Server) handleSetMetric(w http.ResponseWriter, r *http.Request) {
	if !netif.SupportsMetric {
		writeErr(w, http.StatusNotImplemented,
			fmt.Errorf("本平台不支持调整跃点数"))
		return
	}

	name := r.PathValue("name")
	ifaces, err := netif.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var found *netif.Interface
	for i := range ifaces {
		if ifaces[i].Name == name {
			found = &ifaces[i]
			break
		}
	}
	if found == nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("找不到网卡 %s", name))
		return
	}

	var body struct {
		Deprioritize bool `json:"deprioritize"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	metric := 0 // 0 = 恢复自动跃点
	if body.Deprioritize {
		metric = netif.MetricDeprioritized
	}
	if err := netif.SetMetric(found.Index, metric); err != nil {
		// 绝大多数失败是权限不足。用 403 而不是 500 —— 这不是程序出错，
		// 是调用方需要换个方式运行。
		writeErr(w, http.StatusForbidden, err)
		return
	}

	// 重新读一次，把生效后的实际值返回，而不是把请求值原样回显 ——
	// 界面据此刷新，回显的话看不出到底有没有真的改上。
	after, err := netif.List()
	if err == nil {
		for _, it := range after {
			if it.Name == name {
				writeJSON(w, http.StatusOK, map[string]any{
					"name": it.Name, "metric": it.Metric,
					"hasDefaultRoute": it.HasDefaultRoute,
				})
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "metric": metric})
}

// handleSelfCheck 返回自检结果。
//
// 界面打开时会自动调用一次 —— 系统重启后用户最需要知道的是
// "配置有没有加载成功、通道有没有起来"，而不是自己逐页去看。
// CLI 的 doctor 命令用的是同一套逻辑，两处结论必须一致。
func (s *Server) handleSelfCheck(w http.ResponseWriter, r *http.Request) {
	deep := r.URL.Query().Get("deep") == "1"
	rep := selfcheck.Run(s.Manager.Config(), s.Manager, selfcheck.Options{Deep: deep})
	writeJSON(w, http.StatusOK, rep)
}
