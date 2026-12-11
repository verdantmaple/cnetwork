package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

// TestUDPAssociateRoundTrip 端到端验证 SOCKS5 UDP ASSOCIATE：
// 建立关联、发一个数据报到回声服务、收回来，检查内容和 SOCKS5 头。
//
// 不绑定出口网卡（Iface 为空）—— 绑定行为依赖真实多网卡环境，无法在
// 这里测（见 ROADMAP.md 第 4 节）。本测试覆盖的是协议实现本身：
// 握手、关联建立、头部编解码、双向转发、流量统计。
func TestUDPAssociateRoundTrip(t *testing.T) {
	echoAddr, stopEcho := startUDPEcho(t)
	defer stopEcho()

	srv := &Server{
		ID:     "test",
		Listen: "127.0.0.1:0",
		Dialer: NewDialer("", 0, false, nil, 5*time.Second),
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("启动服务: %v", err)
	}
	defer srv.Stop(context.Background())

	ctrl, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("连接控制端口: %v", err)
	}
	defer ctrl.Close()

	// 无认证握手。
	if _, err := ctrl.Write([]byte{socks5Version, 1, authNone}); err != nil {
		t.Fatalf("发送握手: %v", err)
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(ctrl, resp); err != nil {
		t.Fatalf("读握手响应: %v", err)
	}
	if resp[0] != socks5Version || resp[1] != authNone {
		t.Fatalf("握手响应错误: %v", resp)
	}

	// UDP ASSOCIATE，地址字段按惯例填全零。
	req := []byte{socks5Version, cmdUDPAssociate, 0x00, atypIPv4, 0, 0, 0, 0, 0, 0}
	if _, err := ctrl.Write(req); err != nil {
		t.Fatalf("发送 ASSOCIATE: %v", err)
	}

	relayAddr := readReply(t, ctrl)
	if relayAddr.Port == 0 {
		t.Fatal("服务端回了 0 端口，客户端将无处发送 UDP")
	}

	client, err := net.DialUDP("udp", nil, relayAddr)
	if err != nil {
		t.Fatalf("连接 relay: %v", err)
	}
	defer client.Close()

	// 组装数据报：SOCKS5 UDP 头 + 负载。
	payload := []byte("hello udp")
	pkt := appendUDPHeader(nil, echoAddr)
	pkt = append(pkt, payload...)
	if _, err := client.Write(pkt); err != nil {
		t.Fatalf("发送数据报: %v", err)
	}

	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4096)
	n, err := client.Read(buf)
	if err != nil {
		t.Fatalf("读回包: %v", err)
	}

	frag, host, port, got, err := parseUDPRequest(buf[:n])
	if err != nil {
		t.Fatalf("解析回包: %v", err)
	}
	if frag != 0 {
		t.Errorf("回包 FRAG 应为 0，得到 %d", frag)
	}
	if port != echoAddr.Port {
		t.Errorf("回包端口应为 %d，得到 %d", echoAddr.Port, port)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Errorf("回包地址应为回环地址，得到 %q", host)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("负载不一致：发出 %q，收回 %q", payload, got)
	}

	snap := srv.Snapshot()
	if snap.UDPAssocs != 1 {
		t.Errorf("累计 UDP 关联数应为 1，得到 %d", snap.UDPAssocs)
	}
	if snap.Tx < uint64(len(payload)) || snap.Rx < uint64(len(payload)) {
		t.Errorf("流量未被统计：Tx=%d Rx=%d，至少应各有 %d", snap.Tx, snap.Rx, len(payload))
	}
}

// TestUDPAssociateClosesWithControlConn 验证控制连接断开后关联被销毁：
// 会话回收后共享端口仍可接收下一次关联。
func TestUDPAssociateClosesWithControlConn(t *testing.T) {
	srv := &Server{
		ID:     "test",
		Listen: "127.0.0.1:0",
		Dialer: NewDialer("", 0, false, nil, 5*time.Second),
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("启动服务: %v", err)
	}
	defer srv.Stop(context.Background())

	ctrl, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("连接控制端口: %v", err)
	}
	if _, err := ctrl.Write([]byte{socks5Version, 1, authNone}); err != nil {
		t.Fatalf("发送握手: %v", err)
	}
	if _, err := io.ReadFull(ctrl, make([]byte, 2)); err != nil {
		t.Fatalf("读握手响应: %v", err)
	}
	req := []byte{socks5Version, cmdUDPAssociate, 0x00, atypIPv4, 0, 0, 0, 0, 0, 0}
	if _, err := ctrl.Write(req); err != nil {
		t.Fatalf("发送 ASSOCIATE: %v", err)
	}
	relayAddr := readReply(t, ctrl)

	if got := srv.Snapshot().ActiveUDPAssocs; got != 1 {
		t.Fatalf("关联建立后活跃数应为 1，得到 %d", got)
	}

	ctrl.Close()

	// 等待服务端察觉断开并回收。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if srv.Snapshot().ActiveUDPAssocs == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := srv.Snapshot().ActiveUDPAssocs; got != 0 {
		t.Fatalf("控制连接断开后活跃关联数应归零，得到 %d", got)
	}

	// 共享中继端口随通道生存，不随单个关联关闭。
	probe, err := net.ListenUDP("udp", relayAddr)
	if err == nil {
		probe.Close()
		t.Fatal("单个关联关闭导致共享中继端口释放")
	}
	_, next := associateUDP(t, srv)
	if !sameUDPAddr(next, relayAddr) {
		t.Fatalf("下一次关联改变了中继端口: %s -> %s", relayAddr, next)
	}
	target, closeEcho := startUDPEcho(t)
	defer closeEcho()
	udpRoundTrip(t, udpClient(t), next, target)
}

// TestParseUDPRequest 覆盖 SOCKS5 UDP 头解析的各种地址类型和畸形输入。
func TestParseUDPRequest(t *testing.T) {
	tests := []struct {
		name     string
		in       []byte
		wantHost string
		wantPort int
		wantData string
		wantErr  bool
	}{
		{
			name:     "单字符域名和零长负载",
			in:       []byte{0, 0, 0, atypDomain, 1, 'a', 0, 53},
			wantHost: "a",
			wantPort: 53,
		},
		{
			name:    "非零保留字段",
			in:      []byte{1, 0, 0, atypIPv4, 1, 2, 3, 4, 0, 53},
			wantErr: true,
		},
		{
			name:    "空域名",
			in:      []byte{0, 0, 0, atypDomain, 0, 0, 53, 'x'},
			wantErr: true,
		},
		{
			name:     "IPv4 目标",
			in:       append([]byte{0, 0, 0, atypIPv4, 1, 2, 3, 4, 0x01, 0xbb}, []byte("data")...),
			wantHost: "1.2.3.4",
			wantPort: 443,
			wantData: "data",
		},
		{
			name:     "域名目标",
			in:       append([]byte{0, 0, 0, atypDomain, 11, 'e', 'x', 'a', 'm', 'p', 'l', 'e', '.', 'c', 'o', 'm', 0x00, 0x35}, []byte("q")...),
			wantHost: "example.com",
			wantPort: 53,
			wantData: "q",
		},
		{
			name:     "零长负载",
			in:       []byte{0, 0, 0, atypIPv4, 8, 8, 8, 8, 0x00, 0x35},
			wantHost: "8.8.8.8",
			wantPort: 53,
			wantData: "",
		},
		{
			name:    "报文过短",
			in:      []byte{0, 0, 0, atypIPv4, 1, 2},
			wantErr: true,
		},
		{
			name:    "域名长度越界",
			in:      []byte{0, 0, 0, atypDomain, 200, 'a', 'b', 0x00, 0x35},
			wantErr: true,
		},
		{
			name:    "未知地址类型",
			in:      []byte{0, 0, 0, 0x09, 1, 2, 3, 4, 0x00, 0x35},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, host, port, data, err := parseUDPRequest(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("应当报错，却成功解析出 %s:%d", host, port)
				}
				return
			}
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if host != tc.wantHost || port != tc.wantPort {
				t.Errorf("目标应为 %s:%d，得到 %s:%d", tc.wantHost, tc.wantPort, host, port)
			}
			if string(data) != tc.wantData {
				t.Errorf("负载应为 %q，得到 %q", tc.wantData, data)
			}
		})
	}
}

// TestAppendUDPHeaderRoundTrip 验证头部编码与解码互为逆运算。
func TestAppendUDPHeaderRoundTrip(t *testing.T) {
	for _, addr := range []*net.UDPAddr{
		{IP: net.ParseIP("192.0.2.10"), Port: 5353},
		{IP: net.ParseIP("2001:db8::1"), Port: 443},
	} {
		pkt := append(appendUDPHeader(nil, addr), []byte("x")...)
		_, host, port, data, err := parseUDPRequest(pkt)
		if err != nil {
			t.Fatalf("%s: 解析自己编码的头失败: %v", addr, err)
		}
		if !net.ParseIP(host).Equal(addr.IP) || port != addr.Port {
			t.Errorf("往返后地址变了：编码 %s，解出 %s:%d", addr, host, port)
		}
		if string(data) != "x" {
			t.Errorf("%s: 负载损坏: %q", addr, data)
		}
	}
}

// startUDPEcho 起一个把收到的内容原样发回的 UDP 服务，返回它的地址。
func startUDPEcho(t *testing.T) (*net.UDPAddr, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("启动回声服务: %v", err)
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, src, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = conn.WriteToUDP(buf[:n], src)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr), func() { conn.Close() }
}

// readReply 读取一条 SOCKS5 响应，检查成功码，返回其中的 BND 地址。
func readReply(t *testing.T, conn net.Conn) *net.UDPAddr {
	t.Helper()
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		t.Fatalf("读响应头: %v", err)
	}
	if head[1] != repSuccess {
		t.Fatalf("服务端返回错误码 %d", head[1])
	}

	var ip net.IP
	switch head[3] {
	case atypIPv4:
		b := make([]byte, 4)
		if _, err := io.ReadFull(conn, b); err != nil {
			t.Fatalf("读 IPv4 地址: %v", err)
		}
		ip = net.IP(b)
	case atypIPv6:
		b := make([]byte, 16)
		if _, err := io.ReadFull(conn, b); err != nil {
			t.Fatalf("读 IPv6 地址: %v", err)
		}
		ip = net.IP(b)
	default:
		t.Fatalf("响应里的地址类型不支持: %d", head[3])
	}

	pb := make([]byte, 2)
	if _, err := io.ReadFull(conn, pb); err != nil {
		t.Fatalf("读端口: %v", err)
	}
	return &net.UDPAddr{IP: ip, Port: int(binary.BigEndian.Uint16(pb))}
}
