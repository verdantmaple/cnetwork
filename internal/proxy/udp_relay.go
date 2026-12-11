package proxy

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"cnetwork/internal/advertise"
)

// udpRelay 是每个通道唯一的入站 UDP socket，与该通道的 TCP 共用端口号。
// 每个已认证关联仍有独立的出口 socket、DNS 缓存和生命周期。
type udpRelay struct {
	advertise *advertise.Resolver // 与共享监听器一同启动、停止。
	conn      *net.UDPConn
	mu        sync.Mutex
	closed    bool
	assocs    map[*udpAssoc]struct{}
	clients   map[netip.AddrPort]*udpAssoc
	pending   map[netip.Addr]*udpAssoc
	// 防止已关闭关联的迟到包被认作新关联的首包；显式声明源端口可立即重用。
	retired   map[netip.AddrPort]time.Time
	changed   chan struct{}
	lastPrune time.Time
}

type udpPacket struct {
	host    string
	port    int
	payload []byte
}

func newUDPRelay(listen *net.TCPAddr) (*udpRelay, error) {
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: listen.IP, Zone: listen.Zone, Port: listen.Port})
	if err != nil {
		return nil, err
	}
	if err := fixUDPConnReset(c); err != nil {
		_ = c.Close()
		return nil, err
	}
	return &udpRelay{
		conn:   c,
		assocs: make(map[*udpAssoc]struct{}), clients: make(map[netip.AddrPort]*udpAssoc),
		pending: make(map[netip.Addr]*udpAssoc), retired: make(map[netip.AddrPort]time.Time),
		changed: make(chan struct{}),
	}, nil
}

func udpEndpoint(a *net.UDPAddr) netip.AddrPort {
	ap := a.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

func (r *udpRelay) add(a *udpAssoc, requested string) error {
	_, portText, err := net.SplitHostPort(requested)
	if err != nil {
		return err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return err
	}
	// 必须使用 TCP 看到的客户端 IP，不接受请求里伪造的来源地址。
	client := &net.UDPAddr{IP: a.peer.IP, Zone: a.peer.Zone, Port: int(port)}
	key := udpEndpoint(client)
	// 同 IP 的未知端点请求短暂排队，前一个首包确认后再向下一个返回成功。
	// 这样常见客户端并行建流时不必立即失败，又不会把首包猜配给错误控制连接。
	wait := time.NewTimer(5 * time.Second)
	defer wait.Stop()
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return net.ErrClosed
		}
		if port != 0 || r.pending[key.Addr()] == nil {
			break
		}
		changed := r.changed
		r.mu.Unlock()
		select {
		case <-changed:
		case <-a.ctx.Done():
			return a.ctx.Err()
		case <-wait.C:
			return errors.New("同一客户端 IP 的上一 UDP 关联在 5 秒内未确认源端口；请先发送首包或在请求中指定 UDP 源端口")
		}
	}
	defer r.mu.Unlock()
	now := time.Now()
	if now.Sub(r.lastPrune) >= udpIdleCheckInterval {
		for k, until := range r.retired {
			if !now.Before(until) {
				delete(r.retired, k)
			}
		}
		r.lastPrune = now
	}
	if port == 0 {
		r.pending[key.Addr()] = a
	} else {
		if r.clients[key] != nil {
			return fmt.Errorf("UDP 来源端点 %s 已被其他关联使用", key)
		}
		delete(r.retired, key)
		r.clients[key] = a
		a.client = client // add 返回前未启动该关联的转发协程。
	}
	r.assocs[a] = struct{}{}
	return nil
}

func (r *udpRelay) remove(a *udpAssoc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.assocs, a)
	r.notifyLocked()
	peer := udpEndpoint(&net.UDPAddr{IP: a.peer.IP, Zone: a.peer.Zone}).Addr()
	if r.pending[peer] == a {
		delete(r.pending, peer)
	}
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client != nil {
		key := udpEndpoint(client)
		if r.clients[key] == a {
			delete(r.clients, key)
			r.retired[key] = time.Now().Add(udpDefaultIdle)
		}
	}
}

func (r *udpRelay) readLoop() {
	defer r.close()
	buf := make([]byte, udpMaxPacket)
	for {
		n, src, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		key := udpEndpoint(src)
		r.mu.Lock()
		a := r.clients[key]
		if a == nil && !time.Now().Before(r.retired[key]) {
			a = r.pending[key.Addr()]
		}
		if a == nil {
			r.mu.Unlock()
			continue // 没有已认证的 TCP 关联，不转发。
		}
		frag, host, port, payload, err := parseUDPRequest(buf[:n])
		if err != nil || frag != 0 {
			r.mu.Unlock()
			a.logErr("丢弃无效 UDP 数据报（FRAG=%d）: %v", frag, err)
			continue
		}
		if r.clients[key] == nil {
			delete(r.pending, key.Addr())
			r.notifyLocked()
			r.clients[key] = a
			a.mu.Lock()
			a.client = src
			a.mu.Unlock()
		}
		r.mu.Unlock()
		packet := udpPacket{host: host, port: port, payload: append([]byte(nil), payload...)}
		select {
		case <-a.ctx.Done():
		case a.packets <- packet:
		default:
			a.logErr("客户端处理队列已满，已丢弃数据报")
		}
	}
}

func (r *udpRelay) close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.notifyLocked()
	assocs := make([]*udpAssoc, 0, len(r.assocs))
	for a := range r.assocs {
		assocs = append(assocs, a)
	}
	r.mu.Unlock()
	_ = r.conn.Close()
	for _, a := range assocs {
		a.close()
	}
}

func (r *udpRelay) notifyLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}
