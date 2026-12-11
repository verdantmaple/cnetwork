// Package addressreport reports the system-default IPv4 egress to a trusted
// address directory. It never uses the channel's USB-bound proxy dialer.
package addressreport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const FileName = "address-report.json"

type Config struct {
	Enabled         bool   `json:"enabled"`
	Server          string `json:"server"`
	Endpoint        string `json:"endpoint"`
	ReportToken     string `json:"reportToken"`
	CertificateFile string `json:"certificateFile"`
	ProxyPort       int    `json:"proxyPort"`
	IntervalSeconds int    `json:"intervalSeconds"`
}

type Status struct {
	Enabled bool   `json:"enabled"`
	Server  string `json:"server"`
	Port    int    `json:"port"`
	IP      string `json:"ip,omitempty"`
	Version uint64 `json:"version,omitempty"`
	// UpdatedAt 是上报服务器记录的「当前 IP 开始生效」的时间。
	// 本机 IP 变更日志用它作为变更时间，比本机观察到的时间更准
	// （服务器在收到第一条带新 IP 的上报时就记下了）。
	UpdatedAt   time.Time `json:"updatedAt,omitempty"`
	LastAttempt time.Time `json:"lastAttempt,omitempty"`
	LastSuccess time.Time `json:"lastSuccess,omitempty"`
	Error       string    `json:"error,omitempty"`
}

type reply struct {
	Endpoint  string    `json:"endpoint"`
	IP        string    `json:"ip"`
	Port      int       `json:"port"`
	Version   uint64    `json:"version"`
	UpdatedAt time.Time `json:"updatedAt"`
	LastSeen  time.Time `json:"lastSeen"`
	Online    bool      `json:"online"`
}

type Reporter struct {
	cfg       Config
	client    *http.Client
	transport *http.Transport
}

func Load(path string) (Config, error) {
	c := Config{Endpoint: "home", ProxyPort: 29991, IntervalSeconds: 5}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 16385))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&c); err != nil {
		return c, fmt.Errorf("自动上报配置格式错误")
	}
	if dec.Decode(new(any)) != io.EOF {
		return c, fmt.Errorf("自动上报配置只能包含一个 JSON 对象")
	}
	if c.CertificateFile != "" && !filepath.IsAbs(c.CertificateFile) {
		c.CertificateFile = filepath.Join(filepath.Dir(path), c.CertificateFile)
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	u, err := url.Parse(c.Server)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("上报服务器必须是 HTTPS 地址，不带路径、认证或查询参数")
	}
	// IPv4 avoids accidentally discovering a different IPv6 egress/mapping.
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.Is4() {
		return fmt.Errorf("上报服务器请填写固定 IPv4 地址")
	}
	if c.Endpoint == "" || len(c.Endpoint) > 48 || strings.Trim(c.Endpoint, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return fmt.Errorf("无效的上报入口名称")
	}
	token, err := hex.DecodeString(c.ReportToken)
	if err != nil || len(token) != 32 {
		return fmt.Errorf("上报密钥必须为 64 位十六进制字符串")
	}
	if c.CertificateFile == "" {
		return fmt.Errorf("缺少上报服务器信任证书")
	}
	if c.ProxyPort < 1 || c.ProxyPort > 65535 {
		return fmt.Errorf("无效的代理入口端口")
	}
	if c.IntervalSeconds < 5 || c.IntervalSeconds > 300 {
		return fmt.Errorf("上报间隔必须为 5–300 秒")
	}
	return nil
}

func New(c Config) (*Reporter, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if !c.Enabled {
		return nil, fmt.Errorf("自动上报未启用")
	}
	cert, err := os.ReadFile(c.CertificateFile)
	if err != nil {
		return nil, fmt.Errorf("无法读取上报服务器信任证书")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		return nil, fmt.Errorf("上报服务器证书无效")
	}
	dialer := &net.Dialer{Timeout: 4 * time.Second}
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true, ForceAttemptHTTP2: false,
		DialContext: func(ctx context.Context, _ string, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
		TLSClientConfig:     &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 3 * time.Second, MaxResponseHeaderBytes: 8192,
	}
	return &Reporter{cfg: c, transport: tr, client: &http.Client{Transport: tr, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Config 返回上报配置。访问控制要用同一份服务器地址、证书和上报密钥订阅白名单。
func (r *Reporter) Config() Config {
	return r.cfg
}

func (r *Reporter) InitialStatus() Status {
	return Status{Enabled: true, Server: r.cfg.Server, Port: r.cfg.ProxyPort}
}

var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
}

func validIP(s string) bool {
	ip, err := netip.ParseAddr(s)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func (r *Reporter) report(ctx context.Context) (reply, time.Duration, error) {
	var out reply
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.cfg.Server, "/")+"/v1/endpoints/"+r.cfg.Endpoint+"/report", nil)
	if err != nil {
		return out, 0, fmt.Errorf("无法构造上报请求")
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.ReportToken)
	req.Header.Set("User-Agent", "cnetwork-address-report/1")
	req.Close = true
	res, err := r.client.Do(req)
	if err != nil {
		return out, 0, fmt.Errorf("上报连接失败，请检查默认出口、服务器连通性、系统时间和信任证书")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		delay := time.Duration(0)
		if res.StatusCode == 429 {
			if seconds, e := strconv.Atoi(res.Header.Get("Retry-After")); e == nil {
				delay = time.Duration(max(5, min(seconds, 300))) * time.Second
			}
		}
		return out, delay, fmt.Errorf("上报服务器返回 HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 8193))
	if err != nil || len(data) > 8192 {
		return out, 0, fmt.Errorf("上报响应过大或读取失败")
	}
	if err = json.Unmarshal(data, &out); err != nil {
		return out, 0, fmt.Errorf("上报响应格式错误")
	}
	if out.Endpoint != r.cfg.Endpoint || out.Port != r.cfg.ProxyPort || !validIP(out.IP) || out.Version == 0 || !out.Online || out.LastSeen.IsZero() || out.UpdatedAt.IsZero() {
		return reply{}, 0, fmt.Errorf("上报响应地址、端口或在线状态不匹配")
	}
	return out, 0, nil
}

// Run sends immediately, then at the configured interval. Failures retain the
// last successful address; cancellation ends in-flight network operations.
func (r *Reporter) Run(ctx context.Context, publish func(Status)) {
	defer r.transport.CloseIdleConnections()
	state := r.InitialStatus()
	publish(state)
	interval := time.Duration(r.cfg.IntervalSeconds) * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		state.LastAttempt = started
		result, retryAfter, err := r.report(ctx)
		if ctx.Err() != nil {
			return
		}
		wait := interval - time.Since(started)
		if err != nil {
			state.Error = err.Error()
			wait = max(wait, retryAfter)
		} else {
			state.IP = result.IP
			state.Version = result.Version
			state.UpdatedAt = result.UpdatedAt
			state.LastSuccess = time.Now()
			state.Error = ""
		}
		publish(state)
		timer := time.NewTimer(max(0, wait))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// ServerHistoryEntry 是上报服务器保存的一条 IP 变更记录。
type ServerHistoryEntry struct {
	// IP 是变更后的新 IP。
	IP string `json:"ip"`
	// PreviousIP 是变更前的 IP，第一条记录为空。
	PreviousIP string `json:"previousIP,omitempty"`
	// At 是服务器收到新 IP 第一次上报的时间（UTC）。
	At time.Time `json:"at"`
	// Version 是变更后的地址版本号，每变一次加一。
	Version uint64 `json:"version"`
}

// ServerHistory 是上报服务器返回的完整历史。
type ServerHistory struct {
	Endpoint string               `json:"endpoint"`
	Entries  []ServerHistoryEntry `json:"entries"`
}

// FetchServerHistory 向上报服务器查询 IP 变更历史。
//
// 用上报密钥（reportToken）认证：服务器的历史接口同时接受上报密钥和只读密钥，
// 这样工作机不需要额外保存一份只读密钥。
// 失败时返回中文错误说明，供界面直接显示；不会重试，由界面决定何时再查。
// 旧版服务器没有这个接口，会返回 HTTP 404，这里专门转成「服务器版本过旧」的提示。
func (r *Reporter) FetchServerHistory(ctx context.Context) (ServerHistory, error) {
	var out ServerHistory
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(r.cfg.Server, "/")+"/v1/endpoints/"+r.cfg.Endpoint+"/history", nil)
	if err != nil {
		return out, fmt.Errorf("无法构造历史查询请求")
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.ReportToken)
	req.Header.Set("User-Agent", "cnetwork-address-report/1")
	req.Close = true
	res, err := r.client.Do(req)
	if err != nil {
		return out, fmt.Errorf("连接上报服务器失败，无法读取服务器上的变更记录")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return out, fmt.Errorf("上报服务器版本过旧，不支持查询变更记录，请更新服务器上的 cnet-addressd")
	}
	if res.StatusCode != http.StatusOK {
		return out, fmt.Errorf("上报服务器返回 HTTP %d", res.StatusCode)
	}
	// 1000 条记录约 120KB，上限给 1MB 留足余量，同时防止异常响应撑爆内存。
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(data) > 1<<20 {
		return out, fmt.Errorf("变更记录响应过大或读取失败")
	}
	if err = json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("变更记录响应格式错误")
	}
	if out.Endpoint != r.cfg.Endpoint {
		return ServerHistory{}, fmt.Errorf("变更记录的入口名称与本机配置不一致")
	}
	return out, nil
}
