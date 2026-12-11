// Package access 实现 cnetworkd 的来源 IP 白名单（访问控制）。
//
// 白名单只在「新连接刚进来」（Accept）时检查一次，之后不再检查：
//   - 已建立的连接不会因为名单变化被断开；
//   - 使用端公网 IP 变化时，它的旧连接本来就会断（TCP 靠来源 IP+端口认连接），
//     所以白名单不会额外造成断连。唯一的影响是 IP 刚变的几秒内，新 IP 还没上报到
//     地址服务器、也还没推到这里，这期间的新连接会被拒绝，客户端重试即可。
//
// 名单有两部分：
//   - 固定部分（static）：配置文件里写的 IP/网段，加上默认放行的本机和局域网地址；
//   - 动态部分（dynamic）：从地址服务器订阅来的名单（使用端上报的 IP + 服务器上的手动条目），
//     见 dynamic.go。
//
// 被拒绝的连接直接关闭，不回任何内容：扫描器看到的只是「连上就断」，探测不出这里是代理。
package access

import (
	"fmt"
	"log"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// lanPrefixes 是默认放行的本机和局域网地址段（配置 denyLAN: true 时不放行）。
//
// 白名单要防的是公网上的陌生人；局域网里的设备（包括家里其他电脑、路由器回环转发过来的连接）
// 默认信任，否则开启白名单后局域网里的使用端也会被拒。
var lanPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),    // IPv4 本机回环
	netip.MustParsePrefix("10.0.0.0/8"),     // 私网
	netip.MustParsePrefix("172.16.0.0/12"),  // 私网
	netip.MustParsePrefix("192.168.0.0/16"), // 私网
	netip.MustParsePrefix("169.254.0.0/16"), // IPv4 链路本地
	netip.MustParsePrefix("::1/128"),        // IPv6 本机回环
	netip.MustParsePrefix("fc00::/7"),       // IPv6 私网（ULA）
	netip.MustParsePrefix("fe80::/10"),      // IPv6 链路本地
}

// ParseCIDR 把单个 IP 或网段解析成规范化的网段（与地址服务器的规则一致）。
//
// 单个 IP 变成 /32（IPv6 为 /128），网段的主机位清零。
// 前缀太短（IPv4 短于 /8、IPv6 短于 /32）拒绝：0.0.0.0/0 这种输入等于关掉白名单，几乎一定是手误。
// 带网卡后缀的 IPv6（fe80::1%eth0）拒绝。
func ParseCIDR(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	var p netip.Prefix
	if strings.Contains(s, "/") {
		parsed, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%q 不是合法的网段", s)
		}
		p = parsed
	} else {
		addr, err := netip.ParseAddr(s)
		if err != nil || addr.Zone() != "" {
			return netip.Prefix{}, fmt.Errorf("%q 不是合法的 IP", s)
		}
		addr = addr.Unmap()
		p = netip.PrefixFrom(addr, addr.BitLen())
	}
	if !p.IsValid() {
		return netip.Prefix{}, fmt.Errorf("%q 不是合法的网段", s)
	}
	p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()).Masked()
	if p.Addr().Is4() && p.Bits() < 8 {
		return netip.Prefix{}, fmt.Errorf("%q 范围太大：IPv4 网段至少 /8", s)
	}
	if p.Addr().Is6() && p.Bits() < 32 {
		return netip.Prefix{}, fmt.Errorf("%q 范围太大：IPv6 网段至少 /32", s)
	}
	return p, nil
}

// Gate 是白名单本身。nil 的 *Gate 表示没有启用访问控制，所有方法都按「全部放行」处理，
// 调用方不用到处判断 nil。
//
// 运行中可以修改（界面里改白名单不用重启 cnetworkd）：
//   - SetEnabled：整体开关。关闭时 Allow 永远放行，但监听器仍然套着检查，随时可以重新打开；
//   - SetStatic：整份替换固定部分；
//   - SetDynamic：整份替换动态部分。
//
// 三者都用原子操作，Accept 路径上读取不加锁。
type Gate struct {
	// enabled 是总开关。
	enabled atomic.Bool
	// static 是固定部分（局域网默认段 + 配置里的条目），整份替换。
	static atomic.Pointer[[]netip.Prefix]
	// dynamic 是动态部分，整份替换（原子指针），读的一方不加锁。
	// 从未收到过动态名单时为 nil 指针，等价于空名单。
	dynamic atomic.Pointer[[]netip.Prefix]

	// rejected 是启动以来被拒绝的连接总数。
	rejected atomic.Uint64

	// 日志限流：同一个来源 IP 每 10 分钟最多记一条拒绝日志，避免被扫描时刷屏。
	logMu     sync.Mutex
	loggedAt  map[netip.Addr]time.Time
	logSwept  time.Time
	nowForLog func() time.Time

	// recent 是最近被拒绝的来源（按 IP 合并，最多 recentLimit 个），受 logMu 保护。
	// 给界面显示「谁被挡在外面」，用户可以一键把自己的新 IP 加进白名单。
	recent map[netip.Addr]*Rejection
}

// recentLimit 是「最近被拒绝的来源」最多保留的 IP 个数。满了丢掉最久没出现的那个。
const recentLimit = 20

// Rejection 是一个被拒绝的来源 IP 的汇总。
type Rejection struct {
	// IP 是来源 IP。
	IP string `json:"ip"`
	// Count 是这个 IP 被拒绝的次数（从它进入列表开始算）。
	Count uint64 `json:"count"`
	// Last 是最近一次被拒绝的时间。
	Last time.Time `json:"last"`
	// Label 是最近一次被拒绝时连的入口（通道 ID 或 mtproto）。
	Label string `json:"label"`
}

// NewGate 创建一个已启用的白名单。
//
// 参数：
//   - denyLAN：true 时不默认放行本机和局域网地址（一般不需要）；
//   - static：配置文件里的固定 IP/网段。
//
// 失败：static 里有非法条目时返回错误（配置校验阶段应已拦下）。
func NewGate(denyLAN bool, static []string) (*Gate, error) {
	g := &Gate{loggedAt: map[netip.Addr]time.Time{}, nowForLog: time.Now, recent: map[netip.Addr]*Rejection{}}
	if err := g.SetStatic(denyLAN, static); err != nil {
		return nil, err
	}
	g.enabled.Store(true)
	return g, nil
}

// SetEnabled 打开或关闭白名单检查。关闭时所有来源都放行（等同于没有启用访问控制）。
func (g *Gate) SetEnabled(on bool) {
	if g == nil {
		return
	}
	g.enabled.Store(on)
}

// Enabled 返回白名单检查是否打开。nil 的 Gate 返回 false。
func (g *Gate) Enabled() bool {
	return g != nil && g.enabled.Load()
}

// SetStatic 整份替换固定部分。
//
// 参数同 NewGate。失败：static 里有非法条目时返回错误，此时原来的固定部分保持不变
// （不会出现「替换到一半」的名单）。
func (g *Gate) SetStatic(denyLAN bool, static []string) error {
	if g == nil {
		return nil
	}
	var list []netip.Prefix
	if !denyLAN {
		list = append(list, lanPrefixes...)
	}
	for _, s := range static {
		p, err := ParseCIDR(s)
		if err != nil {
			return err
		}
		list = append(list, p)
	}
	g.static.Store(&list)
	return nil
}

// Allow 判断来源地址是否放行。g 为 nil（未启用访问控制）时总是放行。
func (g *Gate) Allow(addr netip.Addr) bool {
	if g == nil || !g.enabled.Load() {
		return true
	}
	addr = addr.Unmap().WithZone("")
	if list := g.static.Load(); list != nil {
		for _, p := range *list {
			if p.Contains(addr) {
				return true
			}
		}
	}
	if list := g.dynamic.Load(); list != nil {
		for _, p := range *list {
			if p.Contains(addr) {
				return true
			}
		}
	}
	return false
}

// AllowAddr 是 Allow 的便捷版本，接受 net.Addr（TCP/UDP 的 RemoteAddr）。
// 无法解析出 IP 的地址（不应出现）一律拒绝。g 为 nil 时总是放行。
func (g *Gate) AllowAddr(a net.Addr) bool {
	if g == nil {
		return true
	}
	var addr netip.Addr
	switch v := a.(type) {
	case *net.TCPAddr:
		addr, _ = netip.AddrFromSlice(v.IP)
	case *net.UDPAddr:
		addr, _ = netip.AddrFromSlice(v.IP)
	default:
		ap, err := netip.ParseAddrPort(a.String())
		if err != nil {
			return false
		}
		addr = ap.Addr()
	}
	if !addr.IsValid() {
		return false
	}
	return g.Allow(addr)
}

// SetDynamic 整份替换动态部分。传 nil 或空切片表示动态部分为空。
func (g *Gate) SetDynamic(list []netip.Prefix) {
	if g == nil {
		return
	}
	copied := append([]netip.Prefix(nil), list...)
	g.dynamic.Store(&copied)
}

// DynamicCount 返回动态部分的条目数。
func (g *Gate) DynamicCount() int {
	if g == nil {
		return 0
	}
	if list := g.dynamic.Load(); list != nil {
		return len(*list)
	}
	return 0
}

// StaticCount 返回固定部分的条目数（含默认的局域网网段）。
func (g *Gate) StaticCount() int {
	if g == nil {
		return 0
	}
	if list := g.static.Load(); list != nil {
		return len(*list)
	}
	return 0
}

// Rejected 返回启动以来被拒绝的连接总数。
func (g *Gate) Rejected() uint64 {
	if g == nil {
		return 0
	}
	return g.rejected.Load()
}

// reject 记一次拒绝：计数加一，并按限流规则决定是否打日志。
// label 是入口名（通道 ID 或 mtproto），写进日志方便看是哪个入口被扫。
func (g *Gate) reject(label string, remote net.Addr) {
	total := g.rejected.Add(1)
	ap, err := netip.ParseAddrPort(remote.String())
	if err != nil {
		return
	}
	ip := ap.Addr().Unmap()
	now := g.nowForLog()
	g.logMu.Lock()
	// 每 10 分钟清一次过期的限流记录；表满（被大量不同 IP 扫描）时也清空，内存有上限。
	if now.Sub(g.logSwept) > 10*time.Minute || len(g.loggedAt) >= 1024 {
		g.loggedAt = map[netip.Addr]time.Time{}
		g.logSwept = now
	}
	last, seen := g.loggedAt[ip]
	shouldLog := !seen || now.Sub(last) > 10*time.Minute
	if shouldLog {
		g.loggedAt[ip] = now
	}
	g.recordRecentLocked(ip, label, now)
	g.logMu.Unlock()
	if shouldLog {
		log.Printf("[%s] 访问控制：拒绝不在白名单内的来源 %s（累计拒绝 %d 次；同一来源 10 分钟内只记一次）", label, ip, total)
	}
}

// recordRecentLocked 把一次拒绝记进「最近被拒绝的来源」。调用方必须持有 logMu。
// 列表满了（recentLimit 个 IP）时丢掉最久没出现的那个，内存有上限。
func (g *Gate) recordRecentLocked(ip netip.Addr, label string, now time.Time) {
	if g.recent == nil {
		g.recent = map[netip.Addr]*Rejection{}
	}
	r := g.recent[ip]
	if r == nil {
		if len(g.recent) >= recentLimit {
			var oldestIP netip.Addr
			var oldest time.Time
			first := true
			for k, v := range g.recent {
				if first || v.Last.Before(oldest) {
					oldestIP, oldest, first = k, v.Last, false
				}
			}
			delete(g.recent, oldestIP)
		}
		r = &Rejection{IP: ip.String()}
		g.recent[ip] = r
	}
	r.Count++
	r.Last = now
	r.Label = label
}

// RecentRejections 返回最近被拒绝的来源，最近的排在前面。nil 的 Gate 返回空。
func (g *Gate) RecentRejections() []Rejection {
	if g == nil {
		return nil
	}
	g.logMu.Lock()
	out := make([]Rejection, 0, len(g.recent))
	for _, r := range g.recent {
		out = append(out, *r)
	}
	g.logMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Last.After(out[j].Last) })
	return out
}

// Wrap 给监听器加上白名单检查：Accept 只返回放行的连接，不放行的直接关闭后继续等下一个。
// g 为 nil 时原样返回 ln。
//
// 为什么在监听器层做而不是在协议处理里做：这样 SOCKS5、HTTP 代理、MTProto 都在
// 读第一个字节之前就被拦下，不会泄露任何协议特征，也不会消耗认证、TLS 握手的资源。
func (g *Gate) Wrap(ln net.Listener, label string) net.Listener {
	if g == nil {
		return ln
	}
	return &gatedListener{Listener: ln, gate: g, label: label}
}

// gatedListener 是带白名单检查的监听器。
type gatedListener struct {
	net.Listener
	gate  *Gate
	label string
}

// Accept 循环接收连接，直到拿到一个放行的连接或监听器出错（例如被关闭）。
func (l *gatedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.gate.AllowAddr(c.RemoteAddr()) {
			return c, nil
		}
		l.gate.reject(l.label, c.RemoteAddr())
		_ = c.Close()
	}
}
