package access

import (
	"context"
	"encoding/pem"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cnetwork/internal/addresshub"
)

// 固定部分：默认放行本机和局域网，denyLAN 后不放行；static 条目生效；公网陌生地址拒绝。
func TestGateStaticAndLAN(t *testing.T) {
	g, err := NewGate(false, []string{"203.0.113.7", "198.51.100.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "192.168.1.5": true, "10.1.2.3": true, "::1": true, "::ffff:192.168.1.5": true,
		"203.0.113.7": true, "198.51.100.200": true,
		"203.0.113.8": false, "8.8.8.8": false, "2001:db8::1": false,
	} {
		if got := g.Allow(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: got %v want %v", ip, got, want)
		}
	}
	strict, _ := NewGate(true, nil)
	if strict.Allow(netip.MustParseAddr("192.168.1.5")) {
		t.Error("denyLAN should reject LAN")
	}
	// nil Gate 表示未启用：全部放行。
	var off *Gate
	if !off.Allow(netip.MustParseAddr("8.8.8.8")) {
		t.Error("nil gate must allow everything")
	}
}

// 动态部分整份替换。
func TestGateDynamicReplace(t *testing.T) {
	g, _ := NewGate(true, nil)
	g.SetDynamic([]netip.Prefix{netip.MustParsePrefix("11.22.33.10/32")})
	if !g.Allow(netip.MustParseAddr("11.22.33.10")) {
		t.Fatal("dynamic entry not allowed")
	}
	g.SetDynamic([]netip.Prefix{netip.MustParsePrefix("11.22.33.11/32")})
	if g.Allow(netip.MustParseAddr("11.22.33.10")) || !g.Allow(netip.MustParseAddr("11.22.33.11")) {
		t.Fatal("dynamic list not replaced")
	}
}

// ParseCIDR 的规范化和拒绝规则。
func TestParseCIDR(t *testing.T) {
	for in, want := range map[string]string{"203.0.113.7": "203.0.113.7/32", "198.51.100.77/24": "198.51.100.0/24", "2001:db8::1": "2001:db8::1/128"} {
		p, err := ParseCIDR(in)
		if err != nil || p.String() != want {
			t.Errorf("%s: got %v %v", in, p, err)
		}
	}
	for _, bad := range []string{"0.0.0.0/0", "1.0.0.0/7", "::/0", "x", "fe80::1%eth0", ""} {
		if _, err := ParseCIDR(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// 包装后的监听器：不在名单里的连接被直接关闭，Accept 继续等下一个；放行的连接正常返回。
// 用 127.0.0.1 测试，所以 denyLAN=true 且不加 static：127.0.0.1 不在名单里，先被拒；
// 之后把 127.0.0.1 加进动态名单，再连就能被 Accept 返回。
func TestWrappedListenerRejectsThenAccepts(t *testing.T) {
	g, _ := NewGate(true, []string{"203.0.113.7"})
	raw, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := g.Wrap(raw, "test")
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	// 第一次连接：被拒，对端读到 EOF。
	c1, err := net.Dial("tcp4", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c1.Read(make([]byte, 1)); err == nil {
		t.Fatal("rejected connection should be closed")
	}
	c1.Close()
	if g.Rejected() != 1 {
		t.Fatalf("rejected count = %d", g.Rejected())
	}

	// 放行后第二次连接：Accept 返回它。
	g.SetDynamic([]netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")})
	c2, err := net.Dial("tcp4", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	select {
	case c := <-accepted:
		c.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("allowed connection not accepted")
	}
}

// 订阅器端到端：真实的地址服务器（addresshub）跑在 TLS 测试服务器上，
// 服务器上加手动条目后，订阅器很快把它装进 Gate，并写出缓存；
// 新建订阅器时先从缓存恢复名单。
func TestSubscriberEndToEnd(t *testing.T) {
	dir := t.TempDir()
	hubCfg := addresshub.Config{Listen: "127.0.0.1:0", CertFile: "unused", KeyFile: "unused", StateFile: filepath.Join(dir, "state.json"),
		Endpoint: "home", ProxyPort: 29991, ReportToken: strings.Repeat("a", 64), ReadToken: strings.Repeat("b", 64)}
	hub, err := addresshub.New(hubCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(hub)
	defer srv.Close()
	certFile := filepath.Join(dir, "server.crt")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	gate, _ := NewGate(true, nil)
	cache := filepath.Join(dir, CacheFileName)
	sub := NewSubscriber(gate, DynamicConfig{Server: srv.URL, Endpoint: "home", Token: hubCfg.ReportToken, CertFile: certFile, CachePath: cache})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sub.Run(ctx)

	waitFor := func(cond func() bool, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s; status=%+v", what, sub.Status())
	}
	waitFor(func() bool { return sub.Status().Connected }, "connected")
	target := netip.MustParseAddr("203.0.113.7")
	if gate.Allow(target) {
		t.Fatal("not yet added")
	}
	if _, err := hub.AddManual("203.0.113.7", "office"); err != nil {
		t.Fatal(err)
	}
	waitFor(func() bool { return gate.Allow(target) }, "manual entry pushed")
	if _, err := os.Stat(cache); err != nil {
		t.Fatal("cache not written:", err)
	}

	// 用缓存启动另一个订阅器（服务器地址故意写错，模拟服务器连不上）：名单应来自缓存。
	gate2, _ := NewGate(true, nil)
	sub2 := NewSubscriber(gate2, DynamicConfig{Server: "https://127.0.0.1:1", Endpoint: "home", Token: hubCfg.ReportToken, CertFile: certFile, CachePath: cache})
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go sub2.Run(ctx2)
	deadline := time.Now().Add(2 * time.Second)
	for !gate2.Allow(target) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !gate2.Allow(target) {
		t.Fatal("cache not loaded")
	}
}

// 入口名不符或含非法条目的名单整份拒绝，不改动 Gate。
func TestSubscriberRejectsBadLists(t *testing.T) {
	gate, _ := NewGate(true, nil)
	sub := NewSubscriber(gate, DynamicConfig{Endpoint: "home", CachePath: filepath.Join(t.TempDir(), "c.json")})
	for _, bad := range []string{
		`{"endpoint":"other","entries":[{"cidr":"203.0.113.7/32","source":"manual"}]}`,
		`{"endpoint":"home","entries":[{"cidr":"0.0.0.0/0","source":"manual"}]}`,
		`not json`,
	} {
		if err := sub.apply([]byte(bad), false); err == nil {
			t.Errorf("accepted bad list %s", bad)
		}
	}
	if gate.DynamicCount() != 0 {
		t.Fatal("bad list changed gate")
	}
}

// 运行中修改：关闭后全部放行、再打开恢复检查；固定部分整份替换；非法条目替换失败时原名单不变。
// 被拒绝的来源记进「最近被拒绝」列表，同一 IP 合并计数，最多保留 recentLimit 个。
func TestGateRuntimeChangesAndRecentRejections(t *testing.T) {
	g, _ := NewGate(true, []string{"203.0.113.7"})
	stranger := netip.MustParseAddr("8.8.8.8")
	if g.Allow(stranger) {
		t.Fatal("stranger allowed while enabled")
	}
	g.SetEnabled(false)
	if !g.Allow(stranger) || g.Enabled() {
		t.Fatal("disabled gate must allow everything")
	}
	g.SetEnabled(true)
	if g.Allow(stranger) {
		t.Fatal("re-enabled gate must check again")
	}
	if err := g.SetStatic(true, []string{"8.8.8.0/24"}); err != nil {
		t.Fatal(err)
	}
	if !g.Allow(stranger) || g.Allow(netip.MustParseAddr("203.0.113.7")) {
		t.Fatal("static list not replaced")
	}
	if err := g.SetStatic(true, []string{"0.0.0.0/0"}); err == nil {
		t.Fatal("too-wide entry accepted")
	}
	if !g.Allow(stranger) {
		t.Fatal("failed SetStatic must keep the old list")
	}

	// 同一 IP 拒绝 3 次 → 一条记录，计数 3。
	remote := &net.TCPAddr{IP: net.ParseIP("198.51.100.9"), Port: 5000}
	for i := 0; i < 3; i++ {
		g.reject("ch1", remote)
	}
	recent := g.RecentRejections()
	if len(recent) != 1 || recent[0].IP != "198.51.100.9" || recent[0].Count != 3 || recent[0].Label != "ch1" {
		t.Fatalf("bad recent: %+v", recent)
	}
	// 超过上限：只保留 recentLimit 个。
	for i := 0; i < recentLimit+5; i++ {
		g.reject("ch1", &net.TCPAddr{IP: net.IPv4(198, 18, 0, byte(i)), Port: 1})
	}
	if n := len(g.RecentRejections()); n != recentLimit {
		t.Fatalf("recent list size %d, want %d", n, recentLimit)
	}
}
