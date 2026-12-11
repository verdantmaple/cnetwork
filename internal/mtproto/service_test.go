package mtproto

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cnetwork/internal/config"
)

// fakeSocks5 是测试用的最小 SOCKS5 服务器：只支持无认证 + CONNECT，
// 记录每次 CONNECT 的目标地址，然后回复成功并立刻关闭连接（不真正转发）。
// 用来验证「出站确实走了上游」以及走向了哪个目标。
type fakeSocks5 struct {
	ln      net.Listener
	mu      sync.Mutex
	targets []string
}

func startFakeSocks5(t *testing.T) *fakeSocks5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSocks5{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeSocks5) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	// 问候：VER NMETHODS METHODS...
	head := make([]byte, 2)
	if _, err := io.ReadFull(c, head); err != nil {
		return
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	c.Write([]byte{5, 0}) // 选择「无认证」
	// 请求：VER CMD RSV ATYP ADDR PORT
	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		io.ReadFull(c, b)
		host = net.IP(b).String()
	case 3:
		l := make([]byte, 1)
		io.ReadFull(c, l)
		b := make([]byte, l[0])
		io.ReadFull(c, b)
		host = string(b)
	case 4:
		b := make([]byte, 16)
		io.ReadFull(c, b)
		host = net.IP(b).String()
	}
	pb := make([]byte, 2)
	io.ReadFull(c, pb)
	f.mu.Lock()
	f.targets = append(f.targets, net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb)))))
	f.mu.Unlock()
	c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}) // 成功
}

func (f *fakeSocks5) url() string { return "socks5://" + f.ln.Addr().String() }

// waitTarget 等待上游收到指定目标的 CONNECT，最多 3 秒。
func (f *fakeSocks5) waitTarget(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		for _, got := range f.targets {
			if got == want {
				f.mu.Unlock()
				return
			}
		}
		f.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	t.Fatalf("上游没有收到 CONNECT %s，实际收到: %v", want, f.targets)
}

// freePort 找一个当前空闲的本地端口。
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestServiceLifecycleAndFronting 验证：
//   - 启用后入口在监听，状态为运行中，链接按对外地址生成；
//   - 不是 Telegram 的连接（这里发一段垃圾数据，相当于扫描器）会被当作探测，
//     计入 Fronted（mtg 的域名前置固定直连，不经过上游，所以这里不检查上游）；
//   - 反复重启、停止不会卡住。
func TestServiceLifecycleAndFronting(t *testing.T) {
	up := startFakeSocks5(t)
	port := freePort(t)
	svc := New(func() string { return "198.51.100.7" })
	cfg := config.MTProto{
		Enabled: true,
		Listen:  "127.0.0.1",
		Port:    port,
		// 伪装域名用 localhost：探测连接被转给它时立即连接失败，测试不依赖外网。
		Secret:   NewSecret("localhost"),
		Upstream: up.url(),
	}
	if err := svc.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	defer svc.Stop()

	st := svc.Status()
	if !st.Running || st.Error != "" || st.Domain != "localhost" {
		t.Fatalf("状态不对: %+v", st)
	}
	// 没配域名时用上报 IP 生成链接。
	if st.LinkHostSource != "reportIP" || !strings.Contains(st.Link, "server=198.51.100.7") || !strings.HasPrefix(st.Link, "tg://proxy?") {
		t.Fatalf("链接不对: %s (%s)", st.Link, st.LinkHostSource)
	}

	// 扫描器式连接：发一段不是 TLS ClientHello 的数据。
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	deadline := time.Now().Add(3 * time.Second)
	for svc.Status().Stats.Fronted == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	c.Close()
	if svc.Status().Stats.Fronted != 1 {
		t.Fatalf("探测连接应计入 Fronted，实际统计: %+v", svc.Status().Stats)
	}

	// 配了对外域名后链接改用域名。
	cfg.PublicHost = "home.example.net"
	if err := svc.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	st = svc.Status()
	if st.LinkHostSource != "publicHost" || !strings.Contains(st.Link, "server=home.example.net") {
		t.Fatalf("配置域名后链接不对: %s", st.Link)
	}
	u, err := url.Parse(st.WebLink)
	if err != nil || u.Query().Get("secret") != cfg.Secret || u.Query().Get("port") != strconv.Itoa(port) {
		t.Fatalf("t.me 链接参数不对: %s", st.WebLink)
	}

	// 停用后端口应释放。
	cfg.Enabled = false
	if err := svc.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	if svc.Status().Running {
		t.Fatal("停用后仍显示运行中")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("停用后端口没有释放: %v", err)
	}
	ln.Close()
}

// TestServicePortInUse 验证端口被占用时启动失败、原因记在状态里。
func TestServicePortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	svc := New(nil)
	err = svc.Apply(config.MTProto{Enabled: true, Listen: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Secret: NewSecret("")})
	if err == nil {
		svc.Stop()
		t.Fatal("端口被占用时应启动失败")
	}
	st := svc.Status()
	if st.Running || st.Error == "" || st.Link != "" {
		t.Fatalf("失败状态不对: %+v", st)
	}
}

// TestTestUpstream 验证上游测试的请求确实经由 SOCKS5 发出（目标是测试地址）。
// 假 SOCKS5 不转发数据，所以这里预期失败，但上游必须收到 CONNECT。
func TestTestUpstream(t *testing.T) {
	up := startFakeSocks5(t)
	old := testUpstreamURL
	testUpstreamURL = "http://tg-test.invalid:8080/getProxyConfig"
	defer func() { testUpstreamURL = old }()
	if _, err := TestUpstream(context.Background(), up.url()); err == nil {
		t.Fatal("假上游不转发数据，测试应失败")
	}
	up.waitTarget(t, "tg-test.invalid:8080")
}

// TestNewSecretFormat 验证生成的密钥能被配置校验接受，并带上伪装域名。
func TestNewSecretFormat(t *testing.T) {
	s := NewSecret("")
	if !strings.HasPrefix(s, config.MTProtoSecretPrefix) || config.MTProtoSecretDomain(s) != DefaultDomain {
		t.Fatalf("密钥格式不对: %s", s)
	}
	cfg := config.Config{MTProto: config.MTProto{Enabled: true, Port: 29992, Secret: s}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if NewSecret("") == s {
		t.Fatal("两次生成的密钥不应相同")
	}
}
