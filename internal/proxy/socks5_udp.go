package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// 本文件实现 SOCKS5 的 UDP ASSOCIATE（RFC 1928 §7），让 UDP 流量
// 也能从指定网卡出去。
//
// 为什么需要它：HTTP 代理协议里根本没有 UDP 的位置。客户端（Clash 等）
// 把本工具当 http 节点用时，QUIC、游戏、语音、DNS 这些 UDP 流量会被
// 直接放弃 —— 表现往往不是报错，而是"某些应用就是用不了"。
// SOCKS5 的 UDP ASSOCIATE 是各家客户端都支持的唯一通行办法。
//
// 数据面和控制面是**分开的两条通道**，这是理解本文件的关键：
//
//	控制通道（TCP）  客户端 --连到通道端口--> 本服务
//	                 只用来建立关联和感知断开，之后不再传数据
//
//	数据通道（UDP）  客户端 --relay 端口--> 本服务 --出口网卡--> 目标
//	                 每个数据报前面带一个 SOCKS5 UDP 头，写明真正的目标
//
// 控制连接断开或空闲超时会销毁对应关联。共享的 UDP 入站监听器
// 在通道停用时关闭；UDP 本身没有类似 TCP 的关闭事件。

const (
	// udpMaxPacket 是单个 UDP 数据报的读缓冲大小。
	//
	// 取 UDP 理论上限 65535 而不是常见的 MTU 大小：Go 的 ReadFromUDP 对
	// 超出缓冲区的数据报**直接截断且不报错**，而 QUIC 的握手包被截断后
	// 表现为"连接偶尔失败、重试又好"，是最难排查的一类问题。
	// 中继共用一个读缓冲，出口按地址族分配读缓冲，待处理队列另设上限。
	udpMaxPacket = 65535

	// udpDNSCacheTTL 是 UDP 目标域名解析结果的缓存时长。
	//
	// 必须有缓存：Clash 在 fake-ip 模式下会把**真实域名**放进 SOCKS5 UDP 头
	// （这是好事，意味着由本工具用手机的 DNS 解析），但 QUIC 每秒能发几十个包，
	// 每个包都查一次 DNS 会把链路彻底拖垮。
	udpDNSCacheTTL = 60 * time.Second

	// udpDNSCacheMax 是域名缓存的条目上限，超过就整体清空。
	// 简单粗暴，但一个关联通常只对几个域名说话，正常情况下永远撞不到。
	udpDNSCacheMax = 256

	// 未命中 DNS 缓存的数据报最多同时保留这么多份，避免慢 DNS 下无限堆积。
	udpMaxPendingDNS = 32

	// udpDefaultIdle 是关联的空闲超时。
	//
	// 正常情况下关联由控制连接断开来销毁，这个超时只是兜底：
	// 客户端进程被强杀时，TCP 连接可能长时间处于半开状态不返回 EOF，
	// 没有兜底的话这些关联会带着端口一直泄漏下去。
	udpDefaultIdle = 5 * time.Minute

	// udpIdleCheckInterval 是空闲检查的频率。
	udpIdleCheckInterval = 30 * time.Second

	// udpMaxLoggedErrors 是每个关联最多打印的转发错误条数。
	//
	// UDP 出错是常态（目标不可达、域名解析失败），不设上限的话
	// 一个坏目标就能在几秒内刷几万条日志，把环形缓冲里真正有用的
	// 信息全部挤掉。超过上限后静默丢弃，错误总数仍计入 Stats.Errors。
	udpMaxLoggedErrors = 5
)

// handleUDPAssociate 注册一个已认证关联，所有客户端共用通道的固定 UDP 端口。
// 控制连接结束仅回收该关联的出口 socket，不关闭共享监听器。
func (s *Server) handleUDPAssociate(parent context.Context, relay *udpRelay, ctrl net.Conn, requested string) {
	rec := s.monitor.begin("SOCKS5 UDP", ctrl.RemoteAddr().String(), "等待 UDP 数据")
	defer s.monitor.finish(rec)
	local, ok := ctrl.LocalAddr().(*net.TCPAddr)
	if !ok {
		_ = socks5Reply(ctrl, repGeneralFailure, nil)
		return
	}
	peer, ok := ctrl.RemoteAddr().(*net.TCPAddr)
	if !ok {
		_ = socks5Reply(ctrl, repGeneralFailure, nil)
		return
	}
	bound := &net.UDPAddr{IP: local.IP, Zone: local.Zone, Port: relay.conn.LocalAddr().(*net.UDPAddr).Port}
	if ip := s.dynamicAdvertise.Load(); ip != nil && local.IP.To4() != nil {
		bound.IP, bound.Zone = net.IP(ip.AsSlice()), ""
	} else if relay.advertise != nil {
		ip, err := relay.advertise.Address(parent, local.IP.To4() == nil)
		if err != nil {
			s.stats.Errors.Add(1)
			rec.fail("UDP 关联建立失败")
			log.Printf("[%s] UDP ASSOCIATE: %v", s.ID, err)
			_ = socks5Reply(ctrl, repHostUnreach, nil)
			return
		}
		bound.IP, bound.Zone = net.IP(ip.AsSlice()), ""
	}
	idle := s.IdleTimeout
	if idle <= 0 {
		idle = udpDefaultIdle
	}
	ctx, cancel := context.WithCancel(parent)
	a := &udpAssoc{
		srv: s, ctrl: ctrl, peer: peer, relay: relay, record: rec,
		idle: idle, ctx: ctx, cancel: cancel,
		dns:        make(map[string]udpDNSEntry),
		pendingDNS: make(chan struct{}, udpMaxPendingDNS),
		packets:    make(chan udpPacket, 64),
	}
	a.touch()
	if err := relay.add(a, requested); err != nil {
		cancel()
		s.stats.Errors.Add(1)
		rec.fail("UDP 关联建立失败")
		log.Printf("[%s] UDP ASSOCIATE: %v", s.ID, err)
		_ = socks5Reply(ctrl, repGeneralFailure, nil)
		return
	}
	stop := context.AfterFunc(ctx, a.close)
	defer stop()
	s.stats.ActiveUDPAssocs.Add(1)
	defer s.stats.ActiveUDPAssocs.Add(-1)
	defer func() {
		a.close()
		a.wg.Wait()
	}()

	if err := socks5Reply(ctrl, repSuccess, bound); err != nil {
		return
	}
	rec.connected()
	s.stats.UDPAssocs.Add(1)
	a.wg.Add(2)
	go func() { defer a.wg.Done(); a.clientLoop() }()
	go func() { defer a.wg.Done(); a.idleWatch() }()
	_, _ = io.Copy(io.Discard, ctrl)
}

// udpDNSEntry 是一条域名解析缓存。
type udpDNSEntry struct {
	ip  net.IP
	exp time.Time
}

// udpAssoc 是一次 UDP 关联的全部状态。
//
// 控制连接断开 -> close() -> 该关联的出口 socket 关闭、转发循环退出。
// 共享中继监听器的生命周期由 Server 管理。
type udpAssoc struct {
	record *connectionRecord
	srv    *Server
	ctrl   net.Conn
	peer   *net.TCPAddr

	// relay 是通道共享的入站监听器，不绑定出口网卡。
	relay   *udpRelay
	packets chan udpPacket

	idle       time.Duration
	ctx        context.Context
	cancel     context.CancelFunc
	once       sync.Once
	wg         sync.WaitGroup
	pendingDNS chan struct{}

	mu sync.Mutex

	// client 是锁定的客户端地址，由第一个到达的数据报确定。
	//
	// 之后只接受来自这个地址的包（RFC 1928 的要求）。这既是安全边界，
	// 也是正确性要求 —— 回包必须发回同一个地址，记错了就全丢。
	client *net.UDPAddr

	// out4 / out6 是绑定出口网卡的发送 socket，按目标地址族选用。
	//
	// 惰性创建：绝大多数目标是 IPv4，而手机网卡常常没有可用的全局 IPv6，
	// 提前创建 out6 只会在这类网卡上白白失败一次、多打一条无用的错误日志。
	out4 *net.UDPConn
	out6 *net.UDPConn

	// dns 是域名解析缓存，见 udpDNSCacheTTL 的说明。
	dns map[string]udpDNSEntry

	closed bool

	// lastActive 是最后一次收发数据的时间（UnixNano），供空闲检查使用。
	lastActive atomic.Int64

	// logged 是已打印的错误条数，用来给日志刹车，见 udpMaxLoggedErrors。
	logged atomic.Uint64
}

// touch 记录一次活动，推迟空闲超时。
func (a *udpAssoc) touch() {
	a.lastActive.Store(time.Now().UnixNano())
}

// logErr 打印一条转发错误，超过上限后静默丢弃。
//
// 错误总数无论是否打印都计入 Stats.Errors —— 界面上看得到次数，
// 只是日志里不再重复刷同一条。
func (a *udpAssoc) logErr(format string, args ...any) {
	a.record.fail("UDP 转发曾出错，详见日志")
	a.srv.stats.Errors.Add(1)
	n := a.logged.Add(1)
	if n > udpMaxLoggedErrors {
		return
	}
	msg := fmt.Sprintf(format, args...)
	if n == udpMaxLoggedErrors {
		msg += "（同类错误过多，本关联后续不再打印）"
	}
	log.Printf("[%s] UDP: %s", a.srv.ID, msg)
}

// clientLoop 处理共享监听器分派到本关联的数据报，出口仍绑定通道网卡。
func (a *udpAssoc) clientLoop() {
	defer a.close()
	var lastHost string
	var lastPort int
	for {
		var packet udpPacket
		select {
		case <-a.ctx.Done():
			return
		case packet = <-a.packets:
		}
		if a.ctx.Err() != nil {
			return
		}
		a.touch()
		if packet.host != lastHost || packet.port != lastPort {
			lastHost, lastPort = packet.host, packet.port
			a.record.target(net.JoinHostPort(packet.host, fmt.Sprint(packet.port)))
		}
		if dst, ok := a.cachedTarget(packet.host, packet.port); ok {
			a.send(packet.payload, dst)
			continue
		}
		select {
		case a.pendingDNS <- struct{}{}:
			a.wg.Add(1)
			go func() {
				defer a.wg.Done()
				defer func() { <-a.pendingDNS }()
				a.resolveAndSend(packet.payload, packet.host, packet.port)
			}()
		case <-a.ctx.Done():
			return
		default:
			a.logErr("DNS 待解析数据报过多，已丢弃")
		}
	}
}

// cachedTarget 在不做 DNS 查询的前提下解析目标。
//
// 目标本身是 IP，或域名已在缓存中且未过期时返回 (地址, true)；
// 需要真正查询 DNS 时返回 (nil, false)，由调用方决定怎么查。
func (a *udpAssoc) cachedTarget(host string, port int) (*net.UDPAddr, bool) {
	if ip := net.ParseIP(host); ip != nil {
		return &net.UDPAddr{IP: ip, Port: port}, true
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.dns[host]
	if !ok || time.Now().After(e.exp) {
		return nil, false
	}
	return &net.UDPAddr{IP: e.ip, Port: port}, true
}

// resolveAndSend 用通道专属 DNS 解析域名，然后把数据报发出去。
//
// 在独立 goroutine 里运行，不阻塞 clientLoop。解析结果写入缓存，
// 后续同域名的包就走同步的快路径了。
func (a *udpAssoc) resolveAndSend(payload []byte, host string, port int) {
	// 解析超时挂在关联的生命周期上：关联销毁时正在进行的查询立即取消，
	// 不会留下一堆等 DNS 超时的僵尸 goroutine。
	ctx, cancel := context.WithTimeout(a.ctx, a.srv.Dialer.Timeout)
	defer cancel()

	dst, err := a.srv.Dialer.ResolveUDPTarget(ctx, host, port)
	if err != nil {
		if a.ctx.Err() == nil {
			a.logErr("解析 %s 失败: %v", host, err)
		}
		return
	}

	a.mu.Lock()
	// 缓存满了整体清空。见 udpDNSCacheMax 的说明。
	if len(a.dns) >= udpDNSCacheMax {
		a.dns = make(map[string]udpDNSEntry)
	}
	a.dns[host] = udpDNSEntry{ip: dst.IP, exp: time.Now().Add(udpDNSCacheTTL)}
	a.mu.Unlock()

	a.send(payload, dst)
}

// send 把一个数据报从出口网卡发往目标，并计入上行流量。
func (a *udpAssoc) send(payload []byte, dst *net.UDPAddr) {
	out, err := a.outFor(dst.IP)
	if err != nil {
		a.logErr("准备出口 socket 失败（目标 %s）: %v", dst, err)
		return
	}

	n, err := out.WriteToUDP(payload, dst)
	if err != nil {
		a.logErr("发往 %s 失败: %v", dst, err)
		return
	}
	a.srv.stats.Tx.Add(uint64(n))
	a.record.add(n, true)
	a.touch()
}

// outFor 返回适用于目标地址族的出口 socket，必要时创建它。
//
// 创建出来的 socket 绑定在通道的出口网卡上（这正是本工具存在的意义），
// 并立刻启动对应的回包循环。
//
// 出口网卡没有可用 IPv6 时，发往 IPv6 目标会在这里失败并返回错误 ——
// **不会**回落到默认路由。静默换出口是本工具明确要防的事（DESIGN.md §6.4），
// 宁可这个包发不出去。
func (a *udpAssoc) outFor(ip net.IP) (*net.UDPConn, error) {
	isV4 := ip.To4() != nil

	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return nil, errors.New("关联已关闭")
	}

	if isV4 {
		if a.out4 != nil {
			return a.out4, nil
		}
	} else if a.out6 != nil {
		return a.out6, nil
	}

	network := "udp6"
	if isV4 {
		network = "udp4"
	}

	conn, err := a.srv.Dialer.ListenUDP(a.ctx, network)
	if err != nil {
		return nil, err
	}

	if isV4 {
		a.out4 = conn
	} else {
		a.out6 = conn
	}
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.outLoop(conn) }()
	return conn, nil
}

// outLoop 读取目标发回来的数据报，加上 SOCKS5 头后转给客户端。
//
// 这是"下行"方向。循环随出口 socket 关闭而退出。
func (a *udpAssoc) outLoop(out *net.UDPConn) {
	defer a.close()
	// 复用一个缓冲区：头部最长 22 字节（IPv6 地址的情况），
	// 预留在前面，收包时直接读到偏移位置，省掉一次内存拷贝。
	const maxHeader = 22
	buf := make([]byte, maxHeader+udpMaxPacket)

	for {
		n, src, err := out.ReadFromUDP(buf[maxHeader:])
		if err != nil {
			return
		}
		a.srv.stats.Rx.Add(uint64(n))
		a.record.add(n, false)
		a.touch()

		a.mu.Lock()
		client := a.client
		a.mu.Unlock()
		if client == nil {
			// 还没收到过客户端的包却收到了回包，不可能发生；
			// 真发生了也无处可送，丢弃。
			continue
		}

		// 把 SOCKS5 UDP 头拼在负载前面。
		//
		// 头里的地址填目标的**真实 IP**，即使客户端当初发的是域名。
		// 客户端靠自己的会话状态匹配回包，不依赖这个字段的形式，
		// mihomo、v2ray 等都能正确处理。
		header := appendUDPHeader(nil, src)
		start := maxHeader - len(header)
		copy(buf[start:], header)

		if _, err := a.relay.conn.WriteToUDP(buf[start:maxHeader+n], client); err != nil {
			a.logErr("回送客户端 %s 失败: %v", client, err)
		}
	}
}

// idleWatch 定期检查关联是否已经空闲太久，是则销毁它。
//
// 这只是兜底，正常销毁路径是控制连接断开。见 udpDefaultIdle 的说明。
func (a *udpAssoc) idleWatch() {
	t := time.NewTicker(min(a.idle, udpIdleCheckInterval))
	defer t.Stop()

	for {
		select {
		case <-a.ctx.Done():
			return
		case <-t.C:
			last := time.Unix(0, a.lastActive.Load())
			if time.Since(last) > a.idle {
				log.Printf("[%s] UDP 关联空闲超过 %v，已回收", a.srv.ID, a.idle)
				a.close()
				return
			}
		}
	}
}

// close 销毁关联，关闭控制连接和出口 socket。共享中继保持监听。可以重复调用。
//
// 关闭 socket 会让阻塞在 ReadFromUDP 上的各个循环立即返回，
// 这是 Go 里终止这类循环的标准手段。
func (a *udpAssoc) close() {
	a.once.Do(func() {
		a.cancel()

		a.mu.Lock()
		a.closed = true
		out4, out6 := a.out4, a.out6
		a.mu.Unlock()

		a.relay.remove(a)
		if out4 != nil {
			_ = out4.Close()
		}
		if out6 != nil {
			_ = out6.Close()
		}
		// 让客户端立即获知关联已失效，同时唤醒 handleUDPAssociate 的读操作。
		_ = a.ctrl.Close()
	})
}

// parseUDPRequest 解析 SOCKS5 UDP 请求头（RFC 1928 §7）。
//
// 报文布局：
//
//	+-----+------+------+----------+----------+----------+
//	| RSV | FRAG | ATYP | DST.ADDR | DST.PORT |   DATA   |
//	+-----+------+------+----------+----------+----------+
//	|  2  |  1   |  1   | 可变     |    2     |   可变   |
//	+-----+------+------+----------+----------+----------+
//
// 返回的 payload 是入参 b 的切片，不是拷贝 —— 调用方若要跨越
// 下一次读取继续使用它，必须自己复制一份。
func parseUDPRequest(b []byte) (frag byte, host string, port int, payload []byte, err error) {
	// 最短合法头是单字符域名：2+1+1+1+1+2 = 8 字节。
	if len(b) < 8 {
		return 0, "", 0, nil, fmt.Errorf("报文过短: %d 字节", len(b))
	}
	if b[0] != 0 || b[1] != 0 {
		return 0, "", 0, nil, errors.New("RSV 必须为零")
	}

	frag = b[2]
	atyp := b[3]
	pos := 4

	switch atyp {
	case atypIPv4:
		if len(b) < pos+4+2 {
			return 0, "", 0, nil, errors.New("IPv4 地址字段不完整")
		}
		host = net.IP(b[pos : pos+4]).String()
		pos += 4
	case atypIPv6:
		if len(b) < pos+16+2 {
			return 0, "", 0, nil, errors.New("IPv6 地址字段不完整")
		}
		host = net.IP(b[pos : pos+16]).String()
		pos += 16
	case atypDomain:
		l := int(b[pos])
		pos++
		if l == 0 || len(b) < pos+l+2 {
			return 0, "", 0, nil, errors.New("域名字段不完整")
		}
		host = string(b[pos : pos+l])
		pos += l
	default:
		return 0, "", 0, nil, fmt.Errorf("不支持的地址类型: %d", atyp)
	}

	port = int(binary.BigEndian.Uint16(b[pos : pos+2]))
	pos += 2
	return frag, host, port, b[pos:], nil
}

// appendUDPHeader 把回包的 SOCKS5 UDP 头追加到 dst 后面并返回。
//
// RSV 和 FRAG 都填 0：本实现不做分片，回包也不需要分片。
func appendUDPHeader(dst []byte, src *net.UDPAddr) []byte {
	dst = append(dst, 0x00, 0x00, 0x00)

	if v4 := src.IP.To4(); v4 != nil {
		dst = append(dst, atypIPv4)
		dst = append(dst, v4...)
	} else {
		dst = append(dst, atypIPv6)
		dst = append(dst, src.IP.To16()...)
	}
	return binary.BigEndian.AppendUint16(dst, uint16(src.Port))
}

// sameUDPAddr 判断两个 UDP 地址是否指向同一个端点。
//
// 不能直接比较结构体：同一个 IP 可能以 4 字节或 16 字节形式存在
// （net.IP 是字节切片），直接比会把 127.0.0.1 的两种表示判成不同地址。
func sameUDPAddr(a, b *net.UDPAddr) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Port == b.Port && a.IP.Equal(b.IP) && a.Zone == b.Zone
}
