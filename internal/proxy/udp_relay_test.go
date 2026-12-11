package proxy

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"
)

func requestUDP(t *testing.T, proxyAddr string, port int) (net.Conn, byte, *net.UDPAddr) {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxyAddr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(8 * time.Second))
	_, _ = c.Write([]byte{5, 1, 0})
	method := make([]byte, 2)
	if _, err := io.ReadFull(c, method); err != nil || method[1] != 0 {
		t.Fatalf("握手失败: %v %v", method, err)
	}
	req := binary.BigEndian.AppendUint16([]byte{5, 3, 0, 1, 0, 0, 0, 0}, uint16(port))
	_, _ = c.Write(req)
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		t.Fatal(err)
	}
	n := 4
	if head[3] == atypIPv6 {
		n = 16
	} else if head[3] != atypIPv4 {
		t.Fatalf("异常地址类型 %d", head[3])
	}
	b := make([]byte, n+2)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatal(err)
	}
	return c, head[1], &net.UDPAddr{IP: net.IP(b[:n]), Port: int(binary.BigEndian.Uint16(b[n:]))}
}

func explicitUDP(t *testing.T, s *Server, c *net.UDPConn) (net.Conn, *net.UDPAddr) {
	t.Helper()
	ctrl, rep, relay := requestUDP(t, s.Addr(), c.LocalAddr().(*net.UDPAddr).Port)
	if rep != repSuccess {
		t.Fatalf("UDP 请求失败: %d", rep)
	}
	return ctrl, relay
}

func expectNoUDP(t *testing.T, c *net.UDPConn, relay, target *net.UDPAddr) {
	t.Helper()
	_, _ = c.WriteToUDP(append(appendUDPHeader(nil, target), 'x'), relay)
	_ = c.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, _, err := c.ReadFromUDP(make([]byte, 256)); err == nil {
		t.Fatal("收到了本应被丢弃的数据报")
	}
}

func TestSharedUDPPortAndAssociationIsolation(t *testing.T) {
	s := startTestProxy(t, 0)
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	one, two := udpClient(t), udpClient(t)
	ctrl1, relay1 := explicitUDP(t, s, one)
	_, relay2 := explicitUDP(t, s, two)
	_, tcpPort, _ := net.SplitHostPort(s.Addr())
	if strconv.Itoa(relay1.Port) != tcpPort || !sameUDPAddr(relay1, relay2) {
		t.Fatal("TCP/UDP 没有共享通道端口")
	}
	// 逆序发送，不能按控制连接创建顺序错配会话。
	udpRoundTrip(t, two, relay2, target)
	udpRoundTrip(t, one, relay1, target)
	ctrl1.Close()
	waitFor(t, func() bool { return s.Snapshot().ActiveUDPAssocs == 1 })
	expectNoUDP(t, one, relay1, target)
	udpRoundTrip(t, two, relay2, target)

	// 旧关联迟到的数据不能抢占新关联尚未确定的源端点。
	_, next := associateUDP(t, s)
	expectNoUDP(t, one, next, target)
	udpRoundTrip(t, udpClient(t), next, target)
}

func TestSharedUDPRejectsAmbiguousRequests(t *testing.T) {
	s := startTestProxy(t, 0)
	ctrl1, relay := associateUDP(t, s)
	_, rep, _ := requestUDP(t, s.Addr(), 0)
	if rep != repGeneralFailure {
		t.Fatalf("同来源的两个未知端点应拒绝歧义请求，得到 %d", rep)
	}
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	udpRoundTrip(t, udpClient(t), relay, target)
	// 第一个会话已确认端点后，相同 IP 的后续未知端点关联可以创建。
	_, next := associateUDP(t, s)
	other := udpClient(t)
	udpRoundTrip(t, other, next, target)
	ctrl1.Close()
	waitFor(t, func() bool { return s.Snapshot().ActiveUDPAssocs == 1 })
	udpRoundTrip(t, other, next, target)
}

func TestSharedUDPSerializesConcurrentUnknownEndpoints(t *testing.T) {
	s := startTestProxy(t, 0)
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			ctrl, rep, relay := requestUDP(t, s.Addr(), 0)
			defer ctrl.Close()
			if rep != repSuccess {
				t.Errorf("并发请求失败: %d", rep)
				return
			}
			udpRoundTrip(t, udpClient(t), relay, target)
		})
	}
	wg.Wait()
	if s.Snapshot().UDPAssocs != 4 {
		t.Fatal("并发关联未全部成功")
	}
}

func TestSharedUDPRejectsUnassociatedAndFragmentPackets(t *testing.T) {
	s := startTestProxy(t, 0)
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	addr, _ := net.ResolveUDPAddr("udp", s.Addr())
	expectNoUDP(t, udpClient(t), addr, target)
	_, relay := associateUDP(t, s)
	bad := udpClient(t)
	pkt := append(appendUDPHeader(nil, target), 'x')
	pkt[2] = 1
	_, _ = bad.WriteToUDP(pkt, relay)
	waitFor(t, func() bool { return s.Snapshot().Errors > 0 })
	udpRoundTrip(t, udpClient(t), relay, target)
}

func TestSharedUDPBindFailureReleasesTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	udpAddr, _ := net.ResolveUDPAddr("udp4", addr)
	occupied, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	s := &Server{Listen: addr, Dialer: NewDialer("", 0, false, nil, time.Second)}
	if err := s.Start(); err == nil {
		s.Stop(context.Background())
		t.Fatal("UDP 端口占用时不应启动成功")
	}
	if s.Addr() != "" {
		t.Fatal("启动失败仍显示监听地址")
	}
	check, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("启动失败遗留 TCP 监听: %v", err)
	}
	check.Close()
}

func TestSharedUDPIPv6(t *testing.T) {
	s := &Server{Listen: "[::1]:0", Dialer: NewDialer("", 0, true, nil, time.Second)}
	if err := s.Start(); err != nil {
		t.Skipf("无 IPv6 回环支持: %v", err)
	}
	t.Cleanup(func() { stopTestProxy(t, s) })
	echo, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		b := make([]byte, 1024)
		for {
			n, a, err := echo.ReadFromUDP(b)
			if err != nil {
				return
			}
			_, _ = echo.WriteToUDP(b[:n], a)
		}
	}()
	c, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, relay := explicitUDP(t, s, c)
	udpRoundTrip(t, c, relay, echo.LocalAddr().(*net.UDPAddr))
}

// 模拟 NAT：外部 127.0.0.2:P 的 TCP 和 UDP 都映射到内部 127.0.0.1:P。
// TCP/UDP 中转各自新建源端口，服务必须返回外部 IP，并从同一个 P 回包。
func TestSinglePortMappingRoundTrip(t *testing.T) {
	for _, advertised := range []string{"127.0.0.2", "router.example"} {
		t.Run(advertised, func(t *testing.T) { testSinglePortMappingRoundTrip(t, advertised) })
	}
}

func testSinglePortMappingRoundTrip(t *testing.T, advertised string) {
	s := &Server{Listen: "127.0.0.1:0", UDPAdvertiseIP: "127.0.0.2", Dialer: NewDialer("", 0, false, nil, time.Second)}
	s.UDPAdvertiseIP = advertised
	s.advertiseLookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.2")}, nil
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestProxy(t, s) })
	_, p, _ := net.SplitHostPort(s.Addr())
	public := net.JoinHostPort("127.0.0.2", p)
	tcpMap, err := net.Listen("tcp4", public)
	if err != nil {
		t.Skipf("无第二回环地址: %v", err)
	}
	defer tcpMap.Close()
	publicAddr, _ := net.ResolveUDPAddr("udp4", public)
	udpMap, err := net.ListenUDP("udp4", publicAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer udpMap.Close()
	var workers sync.WaitGroup
	workers.Go(func() {
		client, err := tcpMap.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		up, err := net.DialTimeout("tcp", s.Addr(), time.Second)
		if err != nil {
			return
		}
		defer up.Close()
		_ = client.SetDeadline(time.Now().Add(5 * time.Second))
		_ = up.SetDeadline(time.Now().Add(5 * time.Second))
		done := make(chan struct{})
		go func() { defer close(done); _, _ = io.Copy(up, client); _ = up.Close() }()
		_, _ = io.Copy(client, up)
		_ = client.Close()
		<-done
	})
	internal, _ := net.ResolveUDPAddr("udp4", s.Addr())
	forward, err := net.DialUDP("udp4", nil, internal)
	if err != nil {
		t.Fatal(err)
	}
	defer forward.Close()
	workers.Go(func() {
		buf := make([]byte, 4096)
		_ = udpMap.SetDeadline(time.Now().Add(5 * time.Second))
		n, client, err := udpMap.ReadFromUDP(buf)
		if err != nil {
			return
		}
		_ = forward.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = forward.Write(buf[:n])
		n, err = forward.Read(buf)
		if err == nil {
			_, _ = udpMap.WriteToUDP(buf[:n], client)
		}
	})
	// 顺序：先结束 TCP 控制连接，再等待中转协程，避免失败路径阻塞。
	defer func() { tcpMap.Close(); udpMap.Close(); forward.Close(); workers.Wait() }()
	ctrl, rep, relay := requestUDP(t, public, 0)
	defer ctrl.Close()
	if rep != repSuccess || !sameUDPAddr(relay, publicAddr) {
		t.Fatalf("没有通告映射地址: rep=%d relay=%s", rep, relay)
	}
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	udpRoundTrip(t, udpClient(t), relay, target)
}
