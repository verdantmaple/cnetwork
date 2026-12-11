package main

// 代为认证模式的测试。上游用的是 cnetwork 真正的代理服务（internal/proxy.Server，开了账号密码），
// 目标网站用 httptest 起在本机，所以测的是和线上一致的协议行为，不是自己写的假服务器。

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"cnetwork/internal/proxy"
)

const (
	testProxyUser = "cnet"
	testProxyPass = "p@ss:w0rd" // 密码里带冒号和特殊字符，确认 Basic 和 SOCKS5 都能正确处理
)

// startAuthProxy 启动一个要求账号密码的 cnetwork 代理（从本机默认路由出去），返回它的地址。
func startAuthProxy(t *testing.T) string {
	t.Helper()
	s := &proxy.Server{ID: t.Name(), Listen: "127.0.0.1:0", Dialer: proxy.NewDialer("", 0, false, nil, 2*time.Second),
		Username: testProxyUser, Password: testProxyPass}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	return s.Addr()
}

// startForwarder 启动转发端口，指向 upstream；user 非空时开启代为认证。
func startForwarder(t *testing.T, upstream, user, pass string) string {
	t.Helper()
	f, err := NewForwarder("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if user != "" {
		f.SetProxyAuth(user, pass)
	}
	f.SetTarget(upstream)
	go f.Serve()
	t.Cleanup(f.Close)
	return f.Addr().String()
}

// newTarget 起一个目标网站：返回「hello 路径」。
func newTarget(t *testing.T, tlsOn bool) *httptest.Server {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "hello %s", r.URL.Path)
	})
	var srv *httptest.Server
	if tlsOn {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	return srv
}

// httpGetVia 通过 HTTP 代理（不带账号密码）请求 target，返回状态码和响应体。
func httpGetVia(t *testing.T, client *http.Client, target string) (int, string) {
	t.Helper()
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// HTTP 代理：同一条 keep-alive 连接上的多个请求都要能通过（每个请求都补认证头），
// HTTPS 走 CONNECT 隧道也能通过。程序侧完全不带账号密码。
func TestForwardAuthHTTP(t *testing.T) {
	fwd := startForwarder(t, startAuthProxy(t), testProxyUser, testProxyPass)
	proxyURL, _ := url.Parse("http://" + fwd)

	plain := newTarget(t, false)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), MaxIdleConns: 1}}
	for i := 0; i < 3; i++ {
		code, body := httpGetVia(t, client, plain.URL+fmt.Sprintf("/p%d", i))
		if code != 200 || body != fmt.Sprintf("hello /p%d", i) {
			t.Fatalf("第 %d 个请求：%d %q", i, code, body)
		}
	}

	secure := newTarget(t, true)
	tlsClient := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if code, body := httpGetVia(t, tlsClient, secure.URL+"/tls"); code != 200 || body != "hello /tls" {
		t.Fatalf("HTTPS 经 CONNECT：%d %q", code, body)
	}
}

// 没配置账号时仍是纯转发：程序不带账号密码会被 cnetwork 拒绝（407），带了才通过。
func TestForwardWithoutAuthIsPlainForward(t *testing.T) {
	fwd := startForwarder(t, startAuthProxy(t), "", "")
	target := newTarget(t, false)

	noCred, _ := url.Parse("http://" + fwd)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(noCred)}}
	if code, _ := httpGetVia(t, client, target.URL); code != http.StatusProxyAuthRequired {
		t.Fatalf("纯转发不带密码应得到 407，实际 %d", code)
	}
	withCred, _ := url.Parse("http://" + url.UserPassword(testProxyUser, testProxyPass).String() + "@" + fwd)
	client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(withCred)}}
	if code, body := httpGetVia(t, client, target.URL+"/x"); code != 200 || body != "hello /x" {
		t.Fatalf("纯转发带密码：%d %q", code, body)
	}
}

// 账号配错：HTTP 程序收到 cnetwork 的 407。
func TestForwardAuthWrongPasswordHTTP(t *testing.T) {
	fwd := startForwarder(t, startAuthProxy(t), testProxyUser, "wrong")
	proxyURL, _ := url.Parse("http://" + fwd)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	if code, _ := httpGetVia(t, client, newTarget(t, false).URL); code != http.StatusProxyAuthRequired {
		t.Fatalf("账号错误应得到 407，实际 %d", code)
	}
}

// socksConnect 手工走一遍 SOCKS5：问候（提供 methods）→ 需要时发账号 → CONNECT target。
// 返回问候阶段服务器选择的方式和连接；选择的是 0xFF 时连接已不可用。
func socksConnect(t *testing.T, fwd string, methods []byte, target string) (byte, net.Conn) {
	t.Helper()
	c, err := net.DialTimeout("tcp", fwd, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(c)
	_, _ = c.Write(append([]byte{0x05, byte(len(methods))}, methods...))
	reply := make([]byte, 2)
	if _, err := io.ReadFull(r, reply); err != nil {
		t.Fatalf("读取问候回答: %v", err)
	}
	if reply[1] == 0xFF {
		return reply[1], c
	}
	if reply[1] == 0x02 {
		// 程序自带的账号随便填，接收端不检查。
		_, _ = c.Write([]byte{0x01, 3, 'a', 'b', 'c', 3, 'x', 'y', 'z'})
		if _, err := io.ReadFull(r, reply); err != nil || reply[1] != 0x00 {
			t.Fatalf("子协商失败: %v %v", reply, err)
		}
	}
	// CONNECT 请求：目标是 IPv4 地址。
	host, portStr, _ := net.SplitHostPort(target)
	ip := net.ParseIP(host).To4()
	var port uint16
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	req := []byte{0x05, 0x01, 0x00, 0x01}
	req = append(req, ip...)
	req = binary.BigEndian.AppendUint16(req, port)
	_, _ = c.Write(req)
	head := make([]byte, 10) // 回复：VER REP RSV ATYP(=IPv4) 4 字节地址 2 字节端口
	if _, err := io.ReadFull(r, head); err != nil {
		t.Fatalf("读取 CONNECT 回复: %v", err)
	}
	if head[1] != 0x00 {
		t.Fatalf("CONNECT 失败，REP=0x%02x", head[1])
	}
	return reply[1], &bufConn{Conn: c, r: r}
}

// bufConn 让后续读取继续用握手时的缓冲读取器。
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// SOCKS5：程序提供「不需要认证」或只提供「用户名密码」（内容随便填）都能通过，
// 之后经隧道发 HTTP 请求能拿到目标网站的响应。
func TestForwardAuthSOCKS5(t *testing.T) {
	fwd := startForwarder(t, startAuthProxy(t), testProxyUser, testProxyPass)
	target := newTarget(t, false)
	addr := strings.TrimPrefix(target.URL, "http://")
	for name, methods := range map[string][]byte{"无认证": {0x00}, "只提供用户名密码": {0x02}, "两种都提供": {0x02, 0x00}} {
		chosen, c := socksConnect(t, fwd, methods, addr)
		if chosen == 0xFF {
			t.Fatalf("%s：被拒绝", name)
		}
		_, _ = fmt.Fprintf(c, "GET /s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "hello /s" {
			t.Fatalf("%s：%d %q", name, resp.StatusCode, body)
		}
	}
}

// SOCKS5 账号配错：程序收到「没有可接受的认证方式」（0xFF），而不是先成功再断开。
func TestForwardAuthWrongPasswordSOCKS5(t *testing.T) {
	fwd := startForwarder(t, startAuthProxy(t), testProxyUser, "wrong")
	chosen, _ := socksConnect(t, fwd, []byte{0x00}, "127.0.0.1:1")
	if chosen != 0xFF {
		t.Fatalf("账号错误应回答 0xFF，实际 0x%02x", chosen)
	}
}

// forward 的账号配置校验。
func TestForwardAuthConfigValidate(t *testing.T) {
	base := Config{Server: "https://198.51.100.1:58119", ReadToken: strings.Repeat("b", 64), CertificateFile: "/x.crt"}
	cases := []struct {
		name   string
		user   string
		pass   string
		wantOK bool
	}{
		{"都不填", "", "", true},
		{"都填", "cnet", "secret", true},
		{"只填用户名", "cnet", "", false},
		{"只填密码", "", "secret", false},
		{"用户名带冒号", "a:b", "secret", false},
		{"密码带换行", "cnet", "a\nb", false},
		{"用户名过长", strings.Repeat("u", 256), "secret", false},
		{"密码 255 字节", "cnet", strings.Repeat("p", 255), true},
	}
	for _, tc := range cases {
		c := base
		c.Forward = &ForwardConfig{Listen: "127.0.0.1:29991", Username: tc.user, Password: tc.pass}
		if err := c.Validate(); (err == nil) != tc.wantOK {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}
