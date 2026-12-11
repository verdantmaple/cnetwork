package proxy

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func associateUDP(t *testing.T, s *Server) (net.Conn, *net.UDPAddr) {
	t.Helper()
	c, err := net.DialTimeout("tcp", s.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write([]byte{socks5Version, 1, authNone})
	var method [2]byte
	if _, err := io.ReadFull(c, method[:]); err != nil || method != [2]byte{socks5Version, authNone} {
		t.Fatalf("SOCKS 握手: %v %v", method, err)
	}
	_, _ = c.Write([]byte{socks5Version, cmdUDPAssociate, 0, atypIPv4, 0, 0, 0, 0, 0, 0})
	return c, readReply(t, c)
}

func udpClient(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func udpRoundTrip(t *testing.T, c *net.UDPConn, relay, target *net.UDPAddr) {
	t.Helper()
	pkt := append(appendUDPHeader(nil, target), []byte("ping")...)
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.WriteToUDP(pkt, relay); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 256)
	n, source, err := c.ReadFromUDP(b)
	if err != nil {
		t.Fatal(err)
	}
	if !sameUDPAddr(source, relay) {
		t.Fatalf("UDP 回包未从中继端口返回: got=%s want=%s", source, relay)
	}
	_, host, port, payload, err := parseUDPRequest(b[:n])
	if err != nil || string(payload) != "ping" || host != target.IP.String() || port != target.Port {
		t.Fatalf("UDP 转发损坏: %q %v", b[:n], err)
	}
}

func TestStopClosesEstablishedUDP(t *testing.T) {
	s := startTestProxy(t, 0)
	ctrl, relay := associateUDP(t, s)
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	c := udpClient(t)
	udpRoundTrip(t, c, relay, target)
	stopTestProxy(t, s)
	assertClosed(t, ctrl)
	if st := s.Snapshot(); st.ActiveUDPAssocs != 0 || st.ActiveConns != 0 {
		t.Fatalf("停用后会话未回收: %+v", st)
	}
	// 重新占住原端口，确认 relay 已释放且旧关联不可能继续回送数据。
	replacement, err := net.ListenUDP("udp", relay)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	before := s.Snapshot().Tx
	_, _ = c.WriteToUDP(append(appendUDPHeader(nil, target), 'x'), relay)
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := c.ReadFromUDP(make([]byte, 256)); err == nil {
		t.Fatal("停用后仍收到旧关联回包")
	}
	if after := s.Snapshot().Tx; after != before {
		t.Fatalf("停用后仍在转发: %d -> %d", before, after)
	}
}

func TestUDPIdleClosesControlAndKeepsSharedRelay(t *testing.T) {
	s := startTestProxy(t, 80*time.Millisecond)
	ctrl, relay := associateUDP(t, s)
	assertClosed(t, ctrl)
	waitFor(t, func() bool {
		st := s.Snapshot()
		return st.ActiveUDPAssocs == 0 && st.ActiveConns == 0
	})
	c, err := net.ListenUDP("udp", relay)
	if err == nil {
		c.Close()
		t.Fatal("空闲关联关闭了共享中继端口")
	}
	_, next := associateUDP(t, s)
	if !sameUDPAddr(next, relay) {
		t.Fatal("关联重建后中继地址发生变化")
	}
}

func TestUDPActivityExtendsIdleDeadline(t *testing.T) {
	s := startTestProxy(t, 300*time.Millisecond)
	ctrl, relay := associateUDP(t, s)
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	c := udpClient(t)
	for range 8 {
		udpRoundTrip(t, c, relay, target)
		time.Sleep(70 * time.Millisecond)
	}
	if s.Snapshot().ActiveUDPAssocs != 1 {
		t.Fatal("有数据传输时关联被错误回收")
	}
	assertClosed(t, ctrl)
}

func TestMalformedUDPDoesNotPinClientPort(t *testing.T) {
	s := startTestProxy(t, 0)
	_, relay := associateUDP(t, s)
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	bad := udpClient(t)
	_, _ = bad.WriteToUDP([]byte{0, 0}, relay)
	waitFor(t, func() bool { return s.Snapshot().Errors > 0 })
	udpRoundTrip(t, udpClient(t), relay, target)
}

func TestUDPRejectsDifferentPeerIP(t *testing.T) {
	s := startTestProxy(t, 0)
	_, relay := associateUDP(t, s)
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	other, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2)})
	if err != nil {
		t.Skipf("平台不支持第二个回环地址: %v", err)
	}
	defer other.Close()
	_, _ = other.WriteToUDP(append(appendUDPHeader(nil, target), 'x'), relay)
	_ = other.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := other.ReadFromUDP(make([]byte, 256)); err == nil {
		t.Fatal("接受了非控制连接客户端的 UDP")
	}
	udpRoundTrip(t, udpClient(t), relay, target)
}

func TestStopCancelsPendingUDPDNS(t *testing.T) {
	s := startTestProxy(t, 0)
	var pending atomic.Int64
	// 在任何连接建立前替换测试解析器，模拟没有回应的网卡 DNS。
	s.Dialer.resolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		pending.Add(1)
		defer pending.Add(-1)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	_, relay := associateUDP(t, s)
	c := udpClient(t)
	host := "pending.example."
	pkt := append([]byte{0, 0, 0, atypDomain, byte(len(host))}, host...)
	pkt = append(pkt, 0, 53, 'x')
	_, _ = c.WriteToUDP(pkt, relay)
	waitFor(t, func() bool { return pending.Load() > 0 })
	stopTestProxy(t, s)
	waitFor(t, func() bool { return pending.Load() == 0 })
	if s.Snapshot().ActiveUDPAssocs != 0 {
		t.Fatal("DNS 未完成时无法回收关联")
	}
}
