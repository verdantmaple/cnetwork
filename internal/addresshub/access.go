package addresshub

// 本文件实现「访问白名单」：决定哪些来源 IP 可以连接 cnetwork 的代理入口。
//
// 白名单由两部分组成：
//
//  1. 设备上报（device）：每台使用端装一个上报程序（cnet-allow-client 或 cnet-receiver），
//     拿着自己独立的设备令牌每隔几秒请求一次 client-report 接口。服务器不信任请求体里的任何
//     IP，只把这次 TCP 连接的来源地址记成这台设备当前的公网 IP。
//  2. 手动条目（manual）：管理员在服务器本机用命令行加的固定 IP 或网段（例如办公室出口）。
//
// cnetwork 机器（cnetworkd）用上报密钥订阅 allowlist/events，拿到完整名单后在本机 Accept 时检查。
//
// 设计上的几个取舍：
//   - 设备令牌只存 SHA-256 摘要，明文只在创建时打印一次。服务器文件泄露也拿不到可用令牌。
//   - 设备 IP 有过期时间（默认 10 分钟没再上报就移出名单），旧 IP 不立即删除：
//     网络来回切换时不用每次都重新等一轮上报。
//   - 名单状态（含设备最近 IP）写盘。服务器重启后不会推一份空名单给 cnetworkd，
//     否则重启的那几秒内所有使用端都会被拒绝。
//   - 心跳上报（IP 没变）只刷新内存里的 lastSeen，不写盘，避免每 3 秒一次磁盘写入。

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 访问白名单的容量上限。个人使用远远到不了，设上限是为了防止误操作或异常输入把文件撑大。
const (
	// maxDevices 是设备令牌的最大数量。
	maxDevices = 64
	// maxManualEntries 是手动条目的最大数量。
	maxManualEntries = 256
	// maxIPsPerDevice 是每台设备同时保留的 IP 数。超过时丢弃最久没见到的那个。
	// 正常一台设备同一时刻只有一个出口 IP；旧 IP 默认要保留 12 小时，
	// 期间设备可能在 Wi-Fi/4G 之间来回切换、换过好几次 IP，所以留 8 个。
	maxIPsPerDevice = 8
	// maxAccessFileBytes 是白名单状态文件的读取上限。
	maxAccessFileBytes = 1 << 20
	// defaultClientIPTTL 是设备 IP 的默认有效期：某个 IP 最后一次上报后这么久没有再从它上报，就移出名单。
	//
	// 设备一直在线时，它的当前 IP 每几秒刷新一次，永远不会过期；这个值决定的是
	// 「设备换了 IP 之后，旧 IP 还保留多久」以及「设备关机后，最后的 IP 还保留多久」。
	// 默认 12 小时（OWNER 2026-11-17 要求）：旧 IP 保留久一些，设备切回原来的网络时不用等上报。
	// 代价：运营商把这个旧 IP 分给别人后，最长 12 小时内别人也在名单里（仍要过密码这一关）。
	defaultClientIPTTL = 12 * time.Hour
)

// ErrInvalidDevice / ErrInvalidCIDR 等是管理命令的输入错误，管理接口据此返回 422。
var (
	ErrInvalidDevice  = errors.New("device name must be 1-32 characters of a-z, 0-9, - or _")
	ErrDeviceExists   = errors.New("device already exists")
	ErrDeviceNotFound = errors.New("device not found")
	ErrTooManyDevices = errors.New("too many devices")
	ErrInvalidCIDR    = errors.New("entry must be an IP address or CIDR; IPv4 prefix must be /8 or longer, IPv6 /32 or longer")
	ErrInvalidNote    = errors.New("note must be at most 64 characters on one line")
	ErrEntryExists    = errors.New("entry already exists")
	ErrEntryNotFound  = errors.New("entry not found")
	ErrTooManyEntries = errors.New("too many manual entries")
)

// Device 是一台登记过的使用端。
type Device struct {
	// Name 是设备名，只用于显示和日志，例如 laptop、office-pc。
	Name string `json:"name"`
	// TokenHash 是设备令牌的 SHA-256 摘要（十六进制）。令牌明文不保存。
	TokenHash string `json:"tokenHash"`
	// CreatedAt 是登记时间（UTC）。
	CreatedAt time.Time `json:"createdAt"`
}

// ManualEntry 是管理员手动加入的固定条目。
type ManualEntry struct {
	// CIDR 是规范化后的网段，单个 IP 存成 /32（IPv6 为 /128）。
	CIDR string `json:"cidr"`
	// Note 是备注，例如「办公室出口」。
	Note string `json:"note,omitempty"`
	// AddedAt 是添加时间（UTC）。
	AddedAt time.Time `json:"addedAt"`
}

// AllowEntry 是推送给 cnetworkd 的一条有效白名单条目。
type AllowEntry struct {
	// CIDR 是放行的网段，单个 IP 为 /32。
	CIDR string `json:"cidr"`
	// Source 是条目来源：manual（手动）或 device（设备上报）。
	Source string `json:"source"`
	// Name 是设备名（device）或备注（manual），只用于日志和界面显示。
	Name string `json:"name,omitempty"`
	// LastSeen 是设备最后一次从这个 IP 上报的时间；手动条目为空。
	LastSeen *time.Time `json:"lastSeen,omitempty"`
}

// Allowlist 是一份完整的有效白名单快照。
type Allowlist struct {
	// Endpoint 是地址入口名，cnetworkd 用它核对没有订阅错入口。
	Endpoint string `json:"endpoint"`
	// Version 在名单内容（不含 lastSeen）每次变化时加一。
	Version uint64 `json:"version"`
	// TTLSeconds 是设备 IP 的有效期，供使用方显示。
	TTLSeconds int `json:"ttlSeconds"`
	// Entries 按 CIDR 排序，内容相同的两份名单序列化结果也相同。
	Entries []AllowEntry `json:"entries"`
}

// accessFile 是写盘的白名单状态（access.json）。
type accessFile struct {
	Version uint64        `json:"version"`
	Devices []Device      `json:"devices"`
	Manual  []ManualEntry `json:"manual"`
	// Seen 是每台设备最近出现过的 IP 及最后上报时间：设备名 -> IP -> 时间。
	Seen map[string]map[string]time.Time `json:"seen"`
}

// accessState 是白名单的内存状态，所有字段受 Hub.mu 保护。
type accessState struct {
	version uint64
	devices []Device
	manual  []ManualEntry
	seen    map[string]map[string]time.Time
	// signature 是上一次计算出的名单内容签名，用来判断名单是否真的变了。
	signature string
	// deviceBuckets 是每台设备的上报限速桶，防止单个令牌被滥用刷请求。
	deviceBuckets map[string]*bucket
	// subs 是 allowlist/events 的订阅者，值为订阅者来源 IP（用于每 IP 连接数限制）。
	subs map[chan struct{}]string
}

// AccessPath 返回白名单状态文件路径：固定放在 stateFile 同目录下的 access.json。
// 那个目录 systemd 已放行写入，不用改部署配置。
func (c Config) AccessPath() string {
	return filepath.Join(filepath.Dir(c.StateFile), "access.json")
}

// ClientIPTTL 返回设备 IP 的有效期。配置里没写（0）时用默认 12 小时。
func (c Config) ClientIPTTL() time.Duration {
	if c.ClientIPTTLSeconds == 0 {
		return defaultClientIPTTL
	}
	return time.Duration(c.ClientIPTTLSeconds) * time.Second
}

// loadAccess 读取白名单状态文件。
//
// 文件不存在：返回空状态（首次部署）。
// 文件损坏：返回错误，阻止服务启动。这和 IP 历史文件的「损坏就从空开始」不同 ——
// 白名单是安全相关的，从空开始会让所有设备令牌失效、推一份空名单给 cnetworkd，
// 结果是所有使用端突然被拒绝，原因还很难查。启动失败反而能让管理员立刻发现。
//
// 已保存的设备 IP 的 lastSeen 统一改成 now：服务器停机期间设备没法上报，
// 不能因此在启动那一刻就全部判定过期。代价是这些 IP 会再保留一个有效期。
func loadAccess(path string, now time.Time) (accessState, error) {
	st := accessState{seen: map[string]map[string]time.Time{}, deviceBuckets: map[string]*bucket{}, subs: map[chan struct{}]string{}}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAccessFileBytes+1))
	if err != nil {
		return st, err
	}
	if len(data) > maxAccessFileBytes {
		return st, fmt.Errorf("access file %s is too large", path)
	}
	var saved accessFile
	if err := json.Unmarshal(data, &saved); err != nil {
		return st, fmt.Errorf("access file %s is corrupt: %w", path, err)
	}
	st.version = saved.Version
	for _, d := range saved.Devices {
		if !validDeviceName(d.Name) {
			return st, fmt.Errorf("access file %s has invalid device name %q", path, d.Name)
		}
		if b, err := hex.DecodeString(d.TokenHash); err != nil || len(b) != sha256.Size {
			return st, fmt.Errorf("access file %s has invalid token hash for device %s", path, d.Name)
		}
		st.devices = append(st.devices, d)
	}
	for _, m := range saved.Manual {
		p, err := parseAllowCIDR(m.CIDR)
		if err != nil {
			return st, fmt.Errorf("access file %s has invalid entry %q", path, m.CIDR)
		}
		m.CIDR = p.String()
		st.manual = append(st.manual, m)
	}
	for name, ips := range saved.Seen {
		// 设备已被删除但 seen 还残留的记录直接丢弃。
		if st.findDevice(name) < 0 {
			continue
		}
		for ip := range ips {
			addr, err := netip.ParseAddr(ip)
			if err != nil {
				continue
			}
			if st.seen[name] == nil {
				st.seen[name] = map[string]time.Time{}
			}
			st.seen[name][addr.String()] = now
		}
	}
	return st, nil
}

// findDevice 返回设备在 devices 中的下标，找不到返回 -1。
func (st *accessState) findDevice(name string) int {
	for i, d := range st.devices {
		if d.Name == name {
			return i
		}
	}
	return -1
}

// validDeviceName 检查设备名：1-32 个小写字母、数字、- 或 _。
// 限制字符集是为了设备名可以安全地出现在日志和命令行里。
func validDeviceName(name string) bool {
	return len(name) >= 1 && len(name) <= 32 && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-_") == ""
}

// parseAllowCIDR 把管理员输入的单个 IP 或网段解析成规范化的网段。
//
// 单个 IP 变成 /32（IPv6 为 /128）；网段会把主机位清零（203.0.113.7/24 -> 203.0.113.0/24）。
// 前缀太短（IPv4 短于 /8、IPv6 短于 /32）直接拒绝：0.0.0.0/0 这类输入等于关掉白名单，
// 几乎一定是手误。
func parseAllowCIDR(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	var p netip.Prefix
	if strings.Contains(s, "/") {
		parsed, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, ErrInvalidCIDR
		}
		p = parsed
	} else {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Prefix{}, ErrInvalidCIDR
		}
		// 带网卡后缀的链路本地地址（fe80::1%eth0）只在本机某张网卡上有意义，不能放进白名单。
		// 必须在构造网段之前检查：PrefixFrom 会悄悄丢掉后缀。
		if addr.Zone() != "" {
			return netip.Prefix{}, ErrInvalidCIDR
		}
		addr = addr.Unmap()
		p = netip.PrefixFrom(addr, addr.BitLen())
	}
	if !p.IsValid() {
		return netip.Prefix{}, ErrInvalidCIDR
	}
	p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()).Masked()
	if p.Addr().Is4() && p.Bits() < 8 {
		return netip.Prefix{}, ErrInvalidCIDR
	}
	if p.Addr().Is6() && p.Bits() < 32 {
		return netip.Prefix{}, ErrInvalidCIDR
	}
	return p, nil
}

// validNote 检查备注：最多 64 个字符，不能换行（备注会出现在日志里，换行会伪造日志行）。
func validNote(note string) bool {
	return len([]rune(note)) <= 64 && !strings.ContainsAny(note, "\r\n")
}

// buildAllowlistLocked 根据当前状态计算有效名单。调用方必须持有 h.mu。
//
// 参数 now 用来判断设备 IP 是否过期；过期的 IP 不会出现在结果里
// （真正从 seen 里删掉由 sweepAccessLocked 负责）。
// 返回值 signature 只包含 CIDR、来源和名字，不含 lastSeen：
// 心跳刷新 lastSeen 不应被当成「名单变了」去推送。
func (h *Hub) buildAllowlistLocked(now time.Time) (Allowlist, string) {
	ttl := h.cfg.ClientIPTTL()
	var entries []AllowEntry
	for _, m := range h.access.manual {
		entries = append(entries, AllowEntry{CIDR: m.CIDR, Source: "manual", Name: m.Note})
	}
	for _, d := range h.access.devices {
		for ip, seen := range h.access.seen[d.Name] {
			if now.Sub(seen) > ttl {
				continue
			}
			addr, err := netip.ParseAddr(ip)
			if err != nil {
				continue
			}
			t := seen.UTC()
			entries = append(entries, AllowEntry{CIDR: netip.PrefixFrom(addr, addr.BitLen()).String(), Source: "device", Name: d.Name, LastSeen: &t})
		}
	}
	// 固定顺序：先按 CIDR，再按来源和名字。这样签名稳定，推送给 cnetworkd 的内容也可比较。
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].CIDR != entries[j].CIDR {
			return entries[i].CIDR < entries[j].CIDR
		}
		if entries[i].Source != entries[j].Source {
			return entries[i].Source < entries[j].Source
		}
		return entries[i].Name < entries[j].Name
	})
	var sig strings.Builder
	for _, e := range entries {
		sig.WriteString(e.CIDR)
		sig.WriteByte('|')
		sig.WriteString(e.Source)
		sig.WriteByte('|')
		sig.WriteString(e.Name)
		sig.WriteByte('\n')
	}
	if entries == nil {
		// 序列化成 [] 而不是 null，使用方不用特殊处理。
		entries = []AllowEntry{}
	}
	return Allowlist{Endpoint: h.cfg.Endpoint, Version: h.access.version, TTLSeconds: int(ttl / time.Second), Entries: entries}, sig.String()
}

// Allowlist 返回当前有效白名单。
func (h *Hub) Allowlist() Allowlist {
	h.mu.Lock()
	defer h.mu.Unlock()
	list, _ := h.buildAllowlistLocked(h.now())
	return list
}

// commitAccessLocked 在白名单状态被修改后调用：判断名单是否变化，变了就加版本号、写盘、通知订阅者。
// 调用方必须持有 h.mu。
//
// 参数 forceSave：设备增删这类不一定改变有效名单、但必须写盘的修改传 true。
// 返回写盘错误。写盘失败时内存状态已经改了 —— 对设备 IP 来说这可以接受（下次变化会一起写），
// 管理命令则把错误返回给管理员，让他知道这次修改重启后会丢。
func (h *Hub) commitAccessLocked(now time.Time, forceSave bool) error {
	_, sig := h.buildAllowlistLocked(now)
	changed := sig != h.access.signature
	if changed {
		h.access.version++
		h.access.signature = sig
	}
	var err error
	if changed || forceSave {
		err = h.saveAccessLocked()
	}
	if changed {
		for ch := range h.access.subs {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	return err
}

// saveAccessLocked 把白名单状态原子写盘。调用方必须持有 h.mu。
func (h *Hub) saveAccessLocked() error {
	data, err := json.MarshalIndent(accessFile{Version: h.access.version, Devices: h.access.devices, Manual: h.access.manual, Seen: h.access.seen}, "", "  ")
	if err != nil {
		return err
	}
	return h.saveAccess(h.cfg.AccessPath(), data)
}

// matchDeviceLocked 找出令牌对应的设备名，找不到返回空字符串。调用方必须持有 h.mu。
//
// 每个设备都比较一遍且不提前退出，比较耗时与令牌是否命中、命中第几个无关，
// 不给计时攻击留线索。设备数最多 64 个，开销可以忽略。
func (h *Hub) matchDeviceLocked(token string) string {
	got := sha256.Sum256([]byte(token))
	found := ""
	for _, d := range h.access.devices {
		want, err := hex.DecodeString(d.TokenHash)
		if err != nil || len(want) != sha256.Size {
			continue
		}
		if subtle.ConstantTimeCompare(got[:], want) == 1 {
			found = d.Name
		}
	}
	return found
}

// clientReport 处理使用端的上报：把来源 IP 记为该设备当前 IP。
//
// 参数 ip 是 TCP 连接的来源地址（已去掉端口）；token 是请求里的 Bearer 令牌。
// 失败：令牌不对返回 401；来源不是公网 IPv4 返回 422；上报过于频繁返回 429。
func (h *Hub) clientReport(w http.ResponseWriter, ip, token string) {
	h.mu.Lock()
	device := h.matchDeviceLocked(token)
	if device == "" {
		h.mu.Unlock()
		failure(w, 401, "unauthorized")
		return
	}
	if !publicIPv4(ip) {
		h.mu.Unlock()
		failure(w, 422, "report must arrive directly over public IPv4")
		return
	}
	now := h.now().UTC()
	// 每台设备每秒最多 1 次、突发 5 次。正常 2-3 秒上报一次，远低于这个值。
	b := h.access.deviceBuckets[device]
	if b == nil {
		b = &bucket{}
		h.access.deviceBuckets[device] = b
	}
	if !b.take(now, 1, 5) {
		h.mu.Unlock()
		limited(w)
		return
	}
	ips := h.access.seen[device]
	if ips == nil {
		ips = map[string]time.Time{}
		h.access.seen[device] = ips
	}
	_, known := ips[ip]
	ips[ip] = now
	// 超出每设备 IP 上限时，删掉最久没见到的那个（不会是刚刚上报的这个）。
	for len(ips) > maxIPsPerDevice {
		oldestIP := ""
		var oldest time.Time
		for k, t := range ips {
			if oldestIP == "" || t.Before(oldest) {
				oldestIP, oldest = k, t
			}
		}
		delete(ips, oldestIP)
	}
	if !known {
		log.Printf("access: device %s reported new IP %s", device, ip)
	}
	// IP 没变只是心跳：commitAccessLocked 会发现签名没变，不写盘也不推送。
	err := h.commitAccessLocked(now, false)
	ttl := int(h.cfg.ClientIPTTL() / time.Second)
	h.mu.Unlock()
	if err != nil {
		// 名单已在内存里生效并已推送，只是没能写盘；记日志即可，不让上报端以为失败而反复重试。
		log.Printf("access: cannot persist access state: %v", err)
	}
	respond(w, 200, map[string]any{"device": device, "ip": ip, "ttlSeconds": ttl})
}

// SweepAccess 清理过期的设备 IP。名单因此变化时会推送给订阅者。
// 由 RunAccessSweeper 定时调用；测试里可以直接调用。
func (h *Hub) SweepAccess() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now().UTC()
	ttl := h.cfg.ClientIPTTL()
	for name, ips := range h.access.seen {
		for ip, t := range ips {
			if now.Sub(t) > ttl {
				delete(ips, ip)
				log.Printf("access: device %s IP %s expired (no report for %s)", name, ip, ttl)
			}
		}
		if len(ips) == 0 {
			delete(h.access.seen, name)
		}
	}
	if err := h.commitAccessLocked(now, false); err != nil {
		log.Printf("access: cannot persist access state: %v", err)
	}
}

// RunAccessSweeper 每 5 秒清理一次过期设备 IP，直到 stop 关闭。
// 5 秒的粒度相对于有效期（最短 30 秒，默认 12 小时）足够精确。
func (h *Hub) RunAccessSweeper(stop <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			h.SweepAccess()
		}
	}
}

// AddDevice 登记一台新设备，返回令牌明文。令牌只在这里出现一次，服务器只保存摘要。
func (h *Hub) AddDevice(name string) (string, error) {
	if !validDeviceName(name) {
		return "", ErrInvalidDevice
	}
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(token))
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.access.findDevice(name) >= 0 {
		return "", ErrDeviceExists
	}
	if len(h.access.devices) >= maxDevices {
		return "", ErrTooManyDevices
	}
	h.access.devices = append(h.access.devices, Device{Name: name, TokenHash: hex.EncodeToString(sum[:]), CreatedAt: h.now().UTC()})
	if err := h.commitAccessLocked(h.now().UTC(), true); err != nil {
		// 写盘失败就撤销，避免管理员拿到一个重启后就失效的令牌。
		h.access.devices = h.access.devices[:len(h.access.devices)-1]
		return "", err
	}
	log.Printf("access: device %s added", name)
	return token, nil
}

// RemoveDevice 删除设备：它的令牌立即失效，它的 IP 立即移出名单。
func (h *Hub) RemoveDevice(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := h.access.findDevice(name)
	if i < 0 {
		return ErrDeviceNotFound
	}
	h.access.devices = append(h.access.devices[:i:i], h.access.devices[i+1:]...)
	delete(h.access.seen, name)
	delete(h.access.deviceBuckets, name)
	log.Printf("access: device %s removed", name)
	// 删除即使写盘失败也已在内存生效（令牌已不可用），这里把写盘错误告诉管理员。
	return h.commitAccessLocked(h.now().UTC(), true)
}

// AddManual 加入一条手动条目（单个 IP 或网段）。
func (h *Hub) AddManual(cidr, note string) (ManualEntry, error) {
	p, err := parseAllowCIDR(cidr)
	if err != nil {
		return ManualEntry{}, err
	}
	note = strings.TrimSpace(note)
	if !validNote(note) {
		return ManualEntry{}, ErrInvalidNote
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.access.manual {
		if m.CIDR == p.String() {
			return ManualEntry{}, ErrEntryExists
		}
	}
	if len(h.access.manual) >= maxManualEntries {
		return ManualEntry{}, ErrTooManyEntries
	}
	entry := ManualEntry{CIDR: p.String(), Note: note, AddedAt: h.now().UTC()}
	h.access.manual = append(h.access.manual, entry)
	if err := h.commitAccessLocked(h.now().UTC(), true); err != nil {
		return ManualEntry{}, err
	}
	log.Printf("access: manual entry %s added", entry.CIDR)
	return entry, nil
}

// RemoveManual 删除一条手动条目。输入会先规范化，所以 1.2.3.4 能删掉 1.2.3.4/32。
func (h *Hub) RemoveManual(cidr string) error {
	p, err := parseAllowCIDR(cidr)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, m := range h.access.manual {
		if m.CIDR == p.String() {
			h.access.manual = append(h.access.manual[:i:i], h.access.manual[i+1:]...)
			log.Printf("access: manual entry %s removed", m.CIDR)
			return h.commitAccessLocked(h.now().UTC(), true)
		}
	}
	return ErrEntryNotFound
}

// ErrIPNotFound 表示要删除的设备 IP 不在任何设备的记录里。
var ErrIPNotFound = errors.New("no device has this IP")

// RemoveDeviceIP 立即把一个 IP 从所有设备的记录里删掉（不用等有效期到），返回涉及的设备名。
//
// 用途：设备换了网络，旧 IP 默认还要保留 12 小时，管理员想马上收回时用。
// 注意：如果设备此刻仍在从这个 IP 上报，几秒后它会被重新加回来 —— 要彻底禁止一台设备，
// 应该用 RemoveDevice 删除设备本身。
//
// 失败：ip 不是合法 IP 返回 ErrInvalidCIDR；没有任何设备记录过它返回 ErrIPNotFound；写盘失败原样返回
// （此时内存里已经删掉并推送，只是重启后会恢复）。
func (h *Hub) RemoveDeviceIP(ip string) ([]string, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || addr.Zone() != "" {
		return nil, ErrInvalidCIDR
	}
	key := addr.Unmap().String()
	h.mu.Lock()
	defer h.mu.Unlock()
	var devices []string
	for name, ips := range h.access.seen {
		if _, ok := ips[key]; !ok {
			continue
		}
		delete(ips, key)
		if len(ips) == 0 {
			delete(h.access.seen, name)
		}
		devices = append(devices, name)
	}
	if len(devices) == 0 {
		return nil, ErrIPNotFound
	}
	sort.Strings(devices)
	log.Printf("access: IP %s removed from device(s) %s by admin", key, strings.Join(devices, ","))
	return devices, h.commitAccessLocked(h.now().UTC(), true)
}

// AccessView 是管理命令 -access 显示的完整视图。
type AccessView struct {
	// Devices 是登记的设备及其当前 IP（不含令牌摘要）。
	Devices []DeviceView `json:"devices"`
	// Manual 是手动条目。
	Manual []ManualEntry `json:"manual"`
	// Effective 是此刻推送给 cnetworkd 的有效名单。
	Effective Allowlist `json:"effective"`
}

// DeviceView 是一台设备的显示信息。
type DeviceView struct {
	Name      string               `json:"name"`
	CreatedAt time.Time            `json:"createdAt"`
	IPs       map[string]time.Time `json:"ips"`
}

// AccessView 返回管理视图。
func (h *Hub) AccessView() AccessView {
	h.mu.Lock()
	defer h.mu.Unlock()
	view := AccessView{Devices: []DeviceView{}, Manual: append([]ManualEntry{}, h.access.manual...)}
	for _, d := range h.access.devices {
		ips := map[string]time.Time{}
		for ip, t := range h.access.seen[d.Name] {
			ips[ip] = t
		}
		view.Devices = append(view.Devices, DeviceView{Name: d.Name, CreatedAt: d.CreatedAt, IPs: ips})
	}
	view.Effective, _ = h.buildAllowlistLocked(h.now())
	return view
}

// allowlistEvents 以 SSE 推送白名单：连上先推一份完整名单，之后名单变化时推、每 15 秒心跳推一次。
// 心跳也推完整名单（名单很小），订阅方不需要处理增量。
//
// 订阅数限制与地址订阅（events）共用：全局 32 个、每个来源 IP 4 个。
func (h *Hub) allowlistEvents(w http.ResponseWriter, r *http.Request, ip string) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if !h.subscriberSlotLocked(ip) {
		h.mu.Unlock()
		limited(w)
		return
	}
	h.access.subs[ch] = ip
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.access.subs, ch); h.mu.Unlock() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	ctl := http.NewResponseController(w)
	write := func() error {
		if err := ctl.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return err
		}
		list := h.Allowlist()
		data, _ := json.Marshal(list)
		if _, err := fmt.Fprintf(w, "id: %d\nevent: allowlist\ndata: %s\n\n", list.Version, data); err != nil {
			return err
		}
		return ctl.Flush()
	}
	if err := write(); err != nil {
		return
	}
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

// subscriberSlotLocked 判断还能不能再接受一个 SSE 订阅。调用方必须持有 h.mu。
// 地址订阅和白名单订阅合计：全局最多 32 个，同一来源 IP 最多 4 个。
func (h *Hub) subscriberSlotLocked(ip string) bool {
	total := len(h.subs) + len(h.access.subs)
	count := 0
	for _, peer := range h.subs {
		if peer == ip {
			count++
		}
	}
	for _, peer := range h.access.subs {
		if peer == ip {
			count++
		}
	}
	return total < 32 && count < 4
}
