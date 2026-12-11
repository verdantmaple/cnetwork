package addresshub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

type Snapshot struct {
	Endpoint  string    `json:"endpoint"`
	IP        string    `json:"ip"`
	Port      int       `json:"port"`
	Version   uint64    `json:"version"`
	UpdatedAt time.Time `json:"updatedAt"`
	LastSeen  time.Time `json:"lastSeen"`
	Online    bool      `json:"online"`
	Manual    bool      `json:"manual,omitempty"`
}

// HistoryEntry 是一条 IP 变更记录。
//
// 只在 IP 真正变化时追加；同一 IP 的重复上报（每 5 秒一次）不会产生记录。
type HistoryEntry struct {
	// IP 是变更后的新 IP。
	IP string `json:"ip"`
	// PreviousIP 是变更前的 IP；服务器上的第一条记录为空。
	PreviousIP string `json:"previousIP,omitempty"`
	// At 是服务器收到新 IP 第一次上报的时间（UTC）。
	At time.Time `json:"at"`
	// Version 是变更后的地址版本号，与 Snapshot.Version 一致。
	Version uint64 `json:"version"`
	Source  string `json:"source,omitempty"`
}

// maxHistory 是服务器保留的最大历史条数，超出时丢弃最旧的。
// 动态 IP 通常几天到几周才变一次，1000 条可以覆盖很多年。
const maxHistory = 1000

// maxHistoryFileBytes 是历史文件的读取上限。1000 条约 120KB，1MB 留足余量。
const maxHistoryFileBytes = 1 << 20

type Hub struct {
	cfg                  Config
	reportHash, readHash [32]byte
	limits               limiter
	mu                   sync.Mutex
	state                Snapshot
	reporters            bucket
	subs                 map[chan struct{}]string
	now                  func() time.Time
	save                 func(string, []byte) error

	// history 是 IP 变更历史，按时间从旧到新。受 mu 保护。
	history []HistoryEntry
	// saveHistory 与 save 分开：历史写盘失败不能影响地址发布，
	// 测试里也可以单独模拟两者各自失败。
	saveHistory func(string, []byte) error

	// access 是访问白名单状态（设备、手动条目、设备最近 IP、白名单订阅者），受 mu 保护。
	// 详见 access.go。
	access accessState
	// saveAccess 是白名单状态的写盘函数，默认 AtomicWrite；测试里可以替换成模拟失败。
	saveAccess func(string, []byte) error
}

func New(c Config) (*Hub, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	h := &Hub{cfg: c, reportHash: tokenHash(c.ReportToken), readHash: tokenHash(c.ReadToken), subs: make(map[chan struct{}]string), now: time.Now, save: AtomicWrite, saveHistory: AtomicWrite, saveAccess: AtomicWrite}
	h.state = Snapshot{Endpoint: c.Endpoint, Port: c.ProxyPort}
	data, err := os.ReadFile(c.StateFile)
	if err == nil {
		if len(data) > 4096 {
			return nil, fmt.Errorf("state file too large")
		}
		var saved Snapshot
		if err = json.Unmarshal(data, &saved); err != nil {
			return nil, fmt.Errorf("invalid state: %w", err)
		}
		if saved.Endpoint != c.Endpoint || !publicIPv4(saved.IP) || saved.Version == 0 || saved.Port < 1 || saved.Port > 65535 {
			return nil, fmt.Errorf("state does not match endpoint or is invalid")
		}
		// Automatic addresses require a fresh report after restart. A manually
		// published address remains usable until a real report resumes.
		saved.LastSeen = time.Time{}
		saved.Online = false
		h.state = saved
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	h.history = loadHistory(c.HistoryPath())
	// 访问白名单状态。文件损坏时拒绝启动，原因见 loadAccess 的注释。
	access, err := loadAccess(c.AccessPath(), h.now().UTC())
	if err != nil {
		return nil, err
	}
	h.access = access
	// 记下启动时的名单签名，之后只有内容真正变化才加版本号。
	_, h.access.signature = h.buildAllowlistLocked(h.now().UTC())
	// 首次升级到带历史功能的版本时历史文件还不存在，
	// 但 state 里已经有当前 IP 和它的生效时间 —— 补成第一条记录，
	// 这样界面上至少能看到「当前 IP 从什么时候开始用的」。
	if len(h.history) == 0 && h.state.IP != "" && !h.state.UpdatedAt.IsZero() {
		h.history = []HistoryEntry{{IP: h.state.IP, At: h.state.UpdatedAt, Version: h.state.Version}}
		data, _ := json.Marshal(h.history)
		if err := h.saveHistory(c.HistoryPath(), data); err != nil {
			log.Printf("cannot persist initial history: %v", err)
		}
	}
	return h, nil
}

// loadHistory 读取历史文件。
//
// 历史是辅助信息：文件不存在、过大或损坏时只记日志并从空历史开始，
// 绝不阻止服务启动 —— 地址发布才是这个服务的主业。
// 损坏的文件会在下一次 IP 变更时被新内容覆盖。
func loadHistory(path string) []HistoryEntry {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		log.Printf("cannot open history %s: %v (starting with empty history)", path, err)
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxHistoryFileBytes+1))
	if err != nil || len(data) > maxHistoryFileBytes {
		log.Printf("history %s unreadable or too large (starting with empty history)", path)
		return nil
	}
	var saved []HistoryEntry
	if err := json.Unmarshal(data, &saved); err != nil {
		log.Printf("history %s is corrupt: %v (starting with empty history)", path, err)
		return nil
	}
	if len(saved) > maxHistory {
		saved = saved[len(saved)-maxHistory:]
	}
	return saved
}

// History 返回历史记录副本，按时间从旧到新。
func (h *Hub) History() []HistoryEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]HistoryEntry, len(h.history))
	copy(out, h.history)
	return out
}

var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
}

func publicIPv4(s string) bool {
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
func peerIP(remote string) (string, error) {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return "", err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return "", err
	}
	return ip.Unmap().String(), nil
}
func (h *Hub) snapshotLocked() Snapshot {
	s := h.state
	s.Online = s.Manual || (!s.LastSeen.IsZero() && h.now().Sub(s.LastSeen) < 30*time.Second)
	return s
}
func (h *Hub) Snapshot() Snapshot { h.mu.Lock(); defer h.mu.Unlock(); return h.snapshotLocked() }
func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func failure(w http.ResponseWriter, status int, msg string) {
	respond(w, status, map[string]string{"error": msg})
}
func limited(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	failure(w, 429, "rate or connection limit exceeded")
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	ip, err := peerIP(r.RemoteAddr)
	if err != nil {
		failure(w, 400, "invalid peer")
		return
	}
	if !h.limits.allow(ip, h.now()) {
		limited(w)
		return
	}
	if len(r.URL.RawQuery) > 0 {
		failure(w, 400, "query parameters are not supported")
		return
	}
	base := "/v1/endpoints/" + h.cfg.Endpoint
	report := r.URL.Path == base+"/report" && r.Method == http.MethodPost
	read := r.Method == http.MethodGet && (r.URL.Path == base || r.URL.Path == base+"/events")
	// history 是只读的变更历史。它同时接受只读密钥和上报密钥：
	// 工作机上只存了上报密钥，界面要显示「服务器上的变更记录」就得用它来查；
	// 查询历史不会改变任何状态，所以放宽到上报密钥没有额外风险。
	history := r.Method == http.MethodGet && r.URL.Path == base+"/history"
	// 访问白名单相关的三个接口（见 access.go）：
	//   clientReport   使用端用自己的设备令牌上报，服务器记下来源 IP；
	//   allowlistRead  cnetworkd 用上报密钥读取一次完整白名单；
	//   allowlistWatch cnetworkd 用上报密钥订阅白名单变化（SSE）。
	// 白名单只给 cnetwork 机器本身看（它要据此放行连接），所以用上报密钥而不是只读密钥：
	// 只读密钥会发给各个 Clash 接收端，没必要让它们看到全部使用端的 IP。
	clientReport := r.URL.Path == base+"/client-report" && r.Method == http.MethodPost
	allowlistRead := r.Method == http.MethodGet && r.URL.Path == base+"/allowlist"
	allowlistWatch := r.Method == http.MethodGet && r.URL.Path == base+"/allowlist/events"
	if !report && !read && !history && !clientReport && !allowlistRead && !allowlistWatch {
		failure(w, 404, "not found")
		return
	}
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") {
		failure(w, 401, "unauthorized")
		return
	}
	token := strings.TrimPrefix(auth[0], "Bearer ")
	authorized := false
	switch {
	case clientReport:
		// 设备令牌在 clientReport 里查（需要持锁读取设备列表），这里先放行到读完请求体。
		authorized = true
	case report, allowlistRead, allowlistWatch:
		authorized = matchToken(token, h.reportHash)
	case history:
		// 两个都算一遍再合并，避免短路求值让两种密钥的校验耗时不同。
		okRead := matchToken(token, h.readHash)
		okReport := matchToken(token, h.reportHash)
		authorized = okRead || okReport
	default:
		authorized = matchToken(token, h.readHash)
	}
	if !authorized {
		failure(w, 401, "unauthorized")
		return
	}
	// No request accepts an IP from the body or Forwarded/X-Forwarded-For.
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		failure(w, 413, "body too large or unreadable")
		return
	}
	if strings.TrimSpace(string(body)) != "" && (!(report || clientReport) || strings.TrimSpace(string(body)) != "{}") {
		failure(w, 400, "use an empty body or {} for reports")
		return
	}
	if report {
		w.Header().Set("Connection", "close") // Force the next observation onto a fresh TCP connection.
		h.report(w, ip)
		return
	}
	if clientReport {
		// 和 report 一样强制关闭连接：下一次上报必须走新的 TCP 连接，
		// 才能反映使用端此刻真实的出口 IP（复用旧连接会一直看到旧 IP）。
		w.Header().Set("Connection", "close")
		h.clientReport(w, ip, token)
		return
	}
	if allowlistWatch {
		h.allowlistEvents(w, r, ip)
		return
	}
	if allowlistRead {
		respond(w, 200, h.Allowlist())
		return
	}
	if r.URL.Path == base+"/events" {
		h.events(w, r, ip)
		return
	}
	if history {
		respond(w, 200, map[string]any{"endpoint": h.cfg.Endpoint, "entries": h.History()})
		return
	}
	respond(w, 200, h.Snapshot())
}

func (h *Hub) report(w http.ResponseWriter, ip string) {
	if !publicIPv4(ip) {
		failure(w, 422, "report must arrive directly over public IPv4")
		return
	}
	h.mu.Lock()
	now := h.now().UTC()
	if !h.reporters.take(now, 0.5, 6) {
		h.mu.Unlock()
		limited(w)
		return
	}
	snapshot, err := h.applyLocked(ip, false, now)
	h.mu.Unlock()
	if err != nil {
		failure(w, 503, "cannot persist address; retry later")
		return
	}
	respond(w, 200, snapshot)
}

// SetManualIP publishes an operator-supplied address until the next real report.
// It is exposed only on the local, permission-restricted administration socket.
func (h *Hub) SetManualIP(ip string) (Snapshot, error) {
	if !publicIPv4(ip) {
		return Snapshot{}, ErrInvalidIP
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.applyLocked(ip, true, time.Time{})
}

var ErrInvalidIP = errors.New("IP must be a public IPv4 address")

// applyLocked shares persistence, history and notifications between automatic
// reports and manual changes. A failed state write never publishes an update.
func (h *Hub) applyLocked(ip string, manual bool, seen time.Time) (Snapshot, error) {
	now := h.now().UTC()
	addressChanged := h.state.IP != ip || h.state.Port != h.cfg.ProxyPort
	changed := addressChanged || h.state.Manual != manual
	next := h.state
	next.IP = ip
	next.Port = h.cfg.ProxyPort
	next.Manual = manual
	next.LastSeen = seen
	if changed {
		next.Version++
		if addressChanged {
			next.UpdatedAt = now
		}
		data, _ := json.Marshal(next)
		if err := h.save(h.cfg.StateFile, data); err != nil {
			return Snapshot{}, err
		}
	}
	previousIP := h.state.IP
	h.state = next
	if changed {
		source := "report"
		if manual {
			source = "manual"
		}
		h.appendHistoryLocked(HistoryEntry{IP: next.IP, PreviousIP: previousIP, At: now, Version: next.Version, Source: source})
		log.Printf("address updated: source=%s previous=%s ip=%s port=%d version=%d", source, previousIP, next.IP, next.Port, next.Version)
		for ch := range h.subs {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	return h.snapshotLocked(), nil
}

// Every subscriber receives a snapshot first, even on reconnect with Last-Event-ID.
// Pending events are coalesced to the latest snapshot, so slow readers cannot grow queues.
func (h *Hub) events(w http.ResponseWriter, r *http.Request, ip string) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	// 订阅数限制与白名单订阅共用，见 subscriberSlotLocked。
	if !h.subscriberSlotLocked(ip) {
		h.mu.Unlock()
		limited(w)
		return
	}
	h.subs[ch] = ip
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.subs, ch); h.mu.Unlock() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	ctl := http.NewResponseController(w)
	write := func() error {
		if err := ctl.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return err
		}
		s := h.Snapshot()
		data, _ := json.Marshal(s)
		if _, err := fmt.Fprintf(w, "id: %d\nevent: snapshot\ndata: %s\n\n", s.Version, data); err != nil {
			return err
		}
		return ctl.Flush()
	}
	if err := write(); err != nil {
		return
	}
	// Snapshots as heartbeats expose online/offline transitions, even without an IP change.
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			if write() != nil {
				return
			}
		case <-ticker.C:
			if write() != nil {
				return
			}
		}
	}
}

// appendHistoryLocked 追加一条变更记录并写盘。调用方必须持有 h.mu。
//
// 写盘失败只记日志：地址状态已经成功保存并会照常发布，
// 不能因为历史文件写不进去就让上报返回失败（那会让客户端拿不到新地址）。
// 失败的这条仍留在内存里，下一次变更写盘时会一起写入。
// 只有 IP 变化时才会调用，频率很低，每次整份重写也没有性能问题。
func (h *Hub) appendHistoryLocked(e HistoryEntry) {
	if e.PreviousIP == e.IP {
		// 只有端口变化（proxyPort 改了配置）时 IP 相同，不算 IP 变更。
		return
	}
	h.history = append(h.history, e)
	if len(h.history) > maxHistory {
		h.history = h.history[len(h.history)-maxHistory:]
	}
	data, err := json.Marshal(h.history)
	if err != nil {
		log.Printf("cannot encode history: %v", err)
		return
	}
	if err := h.saveHistory(h.cfg.HistoryPath(), data); err != nil {
		log.Printf("cannot persist history: %v", err)
	}
}
