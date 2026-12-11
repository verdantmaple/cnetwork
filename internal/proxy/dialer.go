package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"syscall"
	"time"
)

// Dialer 把出站连接绑定到指定网卡，并使用该网卡专属的 DNS 解析域名。
//
// 两件事必须成对做，缺一不可（见 DESIGN.md §6.2）：
// 用 A 网卡的 DNS 解析、却从 B 网卡出去，轻则拿到就近 CDN 地址连错节点，
// 重则拿到 NAT64 合成地址（部分 IPv6-only 移动网络就会这样）——那种地址
// 只在原网络内部可路由，换条链路直接连不上。
type Dialer struct {
	// Iface 是出口网卡名，Linux 侧用它做 SO_BINDTODEVICE。
	// 空字符串表示不绑定，走系统默认路由。
	Iface string

	// Index 是接口索引，Windows 侧用它做 IP_UNICAST_IF。
	// 两个字段都填上，由各平台的 bindToDevice 取用需要的那个。
	Index int

	// HasIPv6 表示出口网卡是否有可用的全局 IPv6。
	// 为 false 时丢弃 AAAA 记录，避免每次连接都先撞一次必然失败的 IPv6。
	HasIPv6 bool

	// Timeout 是单次 TCP 连接的超时。
	Timeout time.Duration

	resolver *net.Resolver
}

// NewDialer 创建绑定到指定网卡的拨号器。
// dnsServers 为该网卡专属的 DNS，为空时回退到系统解析器并在日志中告警——
// 回退是有风险的妥协，不是正常路径。
func NewDialer(iface string, index int, hasIPv6 bool, dnsServers []string, timeout time.Duration) *Dialer {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	d := &Dialer{Iface: iface, Index: index, HasIPv6: hasIPv6, Timeout: timeout}
	d.resolver = newResolver(iface, index, dnsServers, timeout)
	return d
}

// newResolver 构造一个把 DNS 查询也绑定到出口网卡的解析器。
func newResolver(iface string, index int, servers []string, timeout time.Duration) *net.Resolver {
	if len(servers) == 0 {
		// 没有专属 DNS 时用系统解析器。调用方应当在配置校验阶段拦住这种情况，
		// 这里只是不让程序崩溃。
		return net.DefaultResolver
	}

	servers = slices.Clone(servers)
	var idx atomic.Uint64
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			// 轮换 DNS 服务器，避免单点故障时全部查询卡在同一台上。
			srv := servers[(idx.Add(1)-1)%uint64(len(servers))]

			nd := &net.Dialer{
				Timeout: timeout,
				Control: bindToDevice(iface, index),
			}
			// DNS 服务器地址可能不带端口。
			if _, _, err := net.SplitHostPort(srv); err != nil {
				srv = net.JoinHostPort(srv, "53")
			}
			return nd.DialContext(ctx, network, srv)
		},
	}
}

// DialContext 解析域名并从绑定网卡建立连接。
func (d *Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("解析目标地址 %q: %w", addr, err)
	}

	nd := &net.Dialer{
		Timeout: d.Timeout,
		Control: bindToDevice(d.Iface, d.Index),
	}

	// 目标本身就是 IP 时不必解析。
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil && !d.HasIPv6 {
			return nil, fmt.Errorf("出口网卡 %s 无可用 IPv6，无法连接 %s", d.Iface, host)
		}
		return nd.DialContext(ctx, network, addr)
	}

	ips, err := d.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("解析 %s: %w", host, err)
	}

	candidates := make([]net.IPAddr, 0, len(ips))
	for _, ip := range ips {
		// 出口网卡没有全局 IPv6 时丢弃 AAAA。
		// 这些地址在本链路上不可路由，其中还可能混有 NAT64 合成地址
		// （64:ff9b::/96），那种地址只在原运营商网络内有效。
		if ip.IP.To4() == nil && !d.HasIPv6 {
			continue
		}
		candidates = append(candidates, ip)
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("解析 %s 无可用地址（出口网卡 %s 支持 IPv6: %v）", host, d.Iface, d.HasIPv6)
	}

	var lastErr error
	for _, ip := range candidates {
		target := net.JoinHostPort(ip.IP.String(), port)
		conn, err := nd.DialContext(ctx, network, target)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		// 权限问题对所有候选地址都一样，没必要重试。
		if errors.Is(err, syscall.EPERM) {
			break
		}
	}
	return nil, fmt.Errorf("连接 %s 失败: %w", host, lastErr)
}

// ListenUDP 创建一个绑定到出口网卡的 UDP socket，用于把 UDP 数据报
// 从指定网卡发出去。返回的 socket 是**未连接**的，可以用 WriteToUDP
// 发往任意目标，一个 socket 服务一次关联下的全部目标。
//
// 为什么不用连接态 socket（每个目标一个）：UDP 关联下目标数量不可预知，
// QUIC 和游戏还会中途换目标 IP；未连接 socket 的行为等价于全锥形 NAT
// （full cone），对 P2P 和游戏更友好，也不必维护"目标 -> socket"的表。
//
// network 只接受 "udp4" 或 "udp6"，**不能传 "udp"**：
// Go 收到 "udp" 会建一个双栈 socket，而 Windows 的 IP_UNICAST_IF 是
// 分层设置的（IPPROTO_IP 与 IPPROTO_IPV6 各一份），bindToDevice 拿到
// "udp" 时无法判断该设哪一层，结果是只绑上其中一边、另一边静默地
// 走了默认路由。静默走错出口正是本工具要防的事，所以这里强制调用方
// 明确写出地址族，宁可多一个参数也不留这种隐患。
//
// 出口网卡没有可用 IPv6 时请求 udp6 会直接报错，而不是建一个注定发不出
// 包的 socket —— 早失败比晚失败好排查。
func (d *Dialer) ListenUDP(ctx context.Context, network string) (*net.UDPConn, error) {
	if network != "udp4" && network != "udp6" {
		return nil, fmt.Errorf("ListenUDP 只支持 udp4/udp6，收到 %q", network)
	}
	if network == "udp6" && !d.HasIPv6 {
		return nil, fmt.Errorf("出口网卡 %s 无可用 IPv6，无法创建 udp6 socket", d.Iface)
	}

	lc := net.ListenConfig{Control: bindToDevice(d.Iface, d.Index)}
	// 本地端口交给系统分配。绑定到通配地址，源 IP 由内核按出接口决定 ——
	// 这正是 SO_BINDTODEVICE / IP_UNICAST_IF 起作用的地方。
	pc, err := lc.ListenPacket(ctx, network, ":0")
	if err != nil {
		return nil, fmt.Errorf("创建出口 UDP socket (%s, 网卡 %s): %w", network, d.Iface, err)
	}

	uc, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("创建出口 UDP socket (%s): 得到的不是 *net.UDPConn", network)
	}

	// Windows 上必须关掉 ICMP 不可达导致的读错误，否则一个不可达目标
	// 会把整个转发循环打断。Linux 上是空操作。详见 udpsock_windows.go。
	if err := fixUDPConnReset(uc); err != nil {
		_ = uc.Close()
		return nil, err
	}
	return uc, nil
}

// ResolveUDPTarget 把 SOCKS5 UDP 头里的目标地址解析成具体的 *net.UDPAddr。
//
// host 可以是 IP 字面量，也可以是域名。域名**必须**用本通道的 DNS 解析，
// 理由和 TCP 侧完全一样（见 DESIGN.md §6.2）：用别的网卡视角解析、
// 却从本网卡发出去，轻则连错 CDN 节点，重则拿到 NAT64 合成地址。
//
// UDP 上这个问题比 TCP 更隐蔽：TCP 连不上会明确报错，UDP 只是静默丢包，
// 表现为"能连上但没反应"，非常难查。
//
// 出口网卡没有全局 IPv6 时丢弃 AAAA 结果，与 DialContext 保持一致。
// 一个域名解析出多个地址时取第一个可用的 —— UDP 没有"连接建立"这一步，
// 无法像 TCP 那样逐个试连，只能选一个发出去。
func (d *Dialer) ResolveUDPTarget(ctx context.Context, host string, port int) (*net.UDPAddr, error) {
	// 目标本身就是 IP 时不必解析。
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil && !d.HasIPv6 {
			return nil, fmt.Errorf("出口网卡 %s 无可用 IPv6，无法发往 %s", d.Iface, host)
		}
		return &net.UDPAddr{IP: ip, Port: port}, nil
	}

	ips, err := d.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("解析 %s: %w", host, err)
	}

	for _, ip := range ips {
		// 与 DialContext 同理：本链路不可路由的 AAAA 直接丢弃，
		// 其中可能混有只在原运营商网络内有效的 NAT64 合成地址。
		if ip.IP.To4() == nil && !d.HasIPv6 {
			continue
		}
		return &net.UDPAddr{IP: ip.IP, Port: port, Zone: ip.Zone}, nil
	}
	return nil, fmt.Errorf("解析 %s 无可用地址（出口网卡 %s 支持 IPv6: %v）", host, d.Iface, d.HasIPv6)
}
