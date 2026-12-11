package api

// 本文件是来源 IP 白名单（访问控制）的控制面接口，给界面「访问白名单」页用：
//
//	GET  /v1/access                 当前配置 + 运行状态（动态名单、最近被拒绝的来源）
//	PATCH /v1/access                开关：{"enabled":true,"dynamic":true,"denyLAN":false}，字段都可选
//	POST /v1/access/static          加本机固定条目：{"cidr":"203.0.113.7","note":"办公室"}
//	POST /v1/access/static/remove   删本机固定条目：{"cidr":"203.0.113.7"}
//
// 所有修改都是「先校验并写进配置文件，再立即生效」，不用重启 cnetworkd。
// 校验失败时配置文件和运行状态都不变。

import (
	"fmt"
	"net/http"
	"strings"

	"cnetwork/internal/access"
	"cnetwork/internal/channel"
	"cnetwork/internal/config"
)

// AccessController 是控制面需要的访问控制器能力，由 cmd/cnetworkd 实现。
type AccessController interface {
	// Status 返回运行状态（是否启用、动态名单、被拒计数和最近被拒绝的来源）。
	Status() access.Status
	// Apply 让一份已经校验并保存过的配置立即生效。
	Apply(cfg config.AccessControl)
	// DynamicAvailable 报告能不能订阅地址服务器的动态名单（有没有可用的 address-report.json）。
	DynamicAvailable() bool
}

// accessView 是 GET /v1/access 以及各修改接口的返回内容。
type accessView struct {
	// Enabled / Dynamic / DenyLAN / Static 是配置文件里保存的设置。
	Enabled bool                 `json:"enabled"`
	Dynamic bool                 `json:"dynamic"`
	DenyLAN bool                 `json:"denyLAN"`
	Static  []config.StaticEntry `json:"static"`
	// DynamicAvailable 为 false 时界面提示「需要先配置动态 IP 上报」，动态名单开关不可用。
	DynamicAvailable bool `json:"dynamicAvailable"`
	// Status 是运行状态。
	Status access.Status `json:"status"`
}

// accessViewNow 组装当前的 accessView。
func (s *Server) accessViewNow() accessView {
	ac := s.Manager.Config().AccessControl
	static := append([]config.StaticEntry{}, ac.Static...) // 空列表序列化成 [] 而不是 null
	return accessView{
		Enabled:          ac.Enabled,
		Dynamic:          ac.Dynamic,
		DenyLAN:          ac.DenyLAN,
		Static:           static,
		DynamicAvailable: s.Access.DynamicAvailable(),
		Status:           s.Access.Status(),
	}
}

// requireAccess 在没有访问控制器时返回 501。返回 false 时调用方直接 return。
func (s *Server) requireAccess(w http.ResponseWriter) bool {
	if s.Access == nil {
		writeErr(w, http.StatusNotImplemented, fmt.Errorf("此实例不支持访问白名单"))
		return false
	}
	return true
}

// handleGetAccess 返回白名单配置和运行状态。
func (s *Server) handleGetAccess(w http.ResponseWriter, r *http.Request) {
	if !s.requireAccess(w) {
		return
	}
	writeJSON(w, http.StatusOK, s.accessViewNow())
}

// handleUpdateAccess 修改开关（enabled / dynamic / denyLAN），没出现的字段保持不变。
func (s *Server) handleUpdateAccess(w http.ResponseWriter, r *http.Request) {
	if !s.requireAccess(w) {
		return
	}
	var p struct {
		Enabled *bool `json:"enabled"`
		Dynamic *bool `json:"dynamic"`
		DenyLAN *bool `json:"denyLAN"`
	}
	if err := decode(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	next := s.Manager.Config().AccessControl
	if p.Enabled != nil {
		next.Enabled = *p.Enabled
	}
	if p.Dynamic != nil {
		next.Dynamic = *p.Dynamic
	}
	if p.DenyLAN != nil {
		next.DenyLAN = *p.DenyLAN
	}
	s.saveAndApplyAccess(w, next)
}

// handleAddAccessStatic 加一条本机固定条目。地址先规范化（单个 IP 存成 /32），重复的拒绝。
func (s *Server) handleAddAccessStatic(w http.ResponseWriter, r *http.Request) {
	if !s.requireAccess(w) {
		return
	}
	var p struct {
		CIDR string `json:"cidr"`
		Note string `json:"note"`
	}
	if err := decode(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	prefix, err := access.ParseCIDR(p.CIDR)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	next := s.Manager.Config().AccessControl
	for _, e := range next.Static {
		// 配置文件里可能是手写的非规范写法（如 203.0.113.7），比较前同样规范化。
		if existing, err := access.ParseCIDR(e.CIDR); err == nil && existing == prefix {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%s 已经在白名单里", prefix))
			return
		}
	}
	// 复制一份再追加，不改动 Manager 里当前配置的底层数组。
	static := append([]config.StaticEntry(nil), next.Static...)
	next.Static = append(static, config.StaticEntry{CIDR: prefix.String(), Note: strings.TrimSpace(p.Note)})
	s.saveAndApplyAccess(w, next)
}

// handleRemoveAccessStatic 删一条本机固定条目。输入同样先规范化，所以 1.2.3.4 能删掉 1.2.3.4/32。
func (s *Server) handleRemoveAccessStatic(w http.ResponseWriter, r *http.Request) {
	if !s.requireAccess(w) {
		return
	}
	var p struct {
		CIDR string `json:"cidr"`
	}
	if err := decode(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	prefix, err := access.ParseCIDR(p.CIDR)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	next := s.Manager.Config().AccessControl
	var kept []config.StaticEntry
	found := false
	for _, e := range next.Static {
		if existing, err := access.ParseCIDR(e.CIDR); err == nil && existing == prefix {
			found = true
			continue
		}
		kept = append(kept, e)
	}
	if !found {
		writeErr(w, http.StatusNotFound, fmt.Errorf("%s 不在本机白名单里", prefix))
		return
	}
	next.Static = kept
	s.saveAndApplyAccess(w, next)
}

// saveAndApplyAccess 保存配置并立即生效，然后返回最新的 accessView。
// 失败：校验不通过或写配置文件失败时返回错误，配置和运行状态都不变。
func (s *Server) saveAndApplyAccess(w http.ResponseWriter, next config.AccessControl) {
	saved, err := s.Manager.UpdateAccessControl(next)
	if err != nil {
		code := http.StatusBadRequest
		if !channel.IsNotSaved(err) {
			code = http.StatusInternalServerError
		}
		writeErr(w, code, err)
		return
	}
	s.Access.Apply(saved)
	writeJSON(w, http.StatusOK, s.accessViewNow())
}
