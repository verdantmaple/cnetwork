package main

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cnetwork/internal/addresshub"
)

// startEcho 启动一个本地 TCP 服务：每读到一行，回一行「名字:内容」，用来区分连到了哪个目标。
func startEcho(t *testing.T, name string) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					if _, err := io.WriteString(c, name+":"+sc.Text()+"\n"); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// roundTrip 通过连接发一行并读回一行。
func roundTrip(t *testing.T, c net.Conn, r *bufio.Reader, line string) (string, error) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, line+"\n"); err != nil {
		return "", err
	}
	got, err := r.ReadString('\n')
	return strings.TrimSpace(got), err
}

// 转发端口：没有目标时拒绝；有目标时原样转发；切换目标时旧连接被关闭、新连接到新目标。
func TestForwarderSwitchesAndClosesOldConnections(t *testing.T) {
	a := startEcho(t, "A")
	b := startEcho(t, "B")
	f, err := NewForwarder("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go f.Serve()
	defer f.Close()

	// 没有目标：连上就被关闭。
	c0, err := net.Dial("tcp4", f.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roundTrip(t, c0, bufio.NewReader(c0), "x"); err == nil {
		t.Fatal("connection without target should be closed")
	}
	c0.Close()

	f.SetTarget(a)
	c1, _ := net.Dial("tcp4", f.Addr().String())
	defer c1.Close()
	r1 := bufio.NewReader(c1)
	if got, err := roundTrip(t, c1, r1, "hello"); err != nil || got != "A:hello" {
		t.Fatalf("got %q %v", got, err)
	}

	// 切到 B：连在 A 上的旧连接被关闭。
	if closed := f.SetTarget(b); closed != 1 {
		t.Fatalf("closed %d connections, want 1", closed)
	}
	if _, err := roundTrip(t, c1, r1, "again"); err == nil {
		t.Fatal("old connection should be closed after target change")
	}
	c2, _ := net.Dial("tcp4", f.Addr().String())
	defer c2.Close()
	if got, err := roundTrip(t, c2, bufio.NewReader(c2), "hi"); err != nil || got != "B:hi" {
		t.Fatalf("got %q %v", got, err)
	}
}

// 快照校验：入口不符、私网地址、端口不对都报错；离线返回不可用但不报错。
func TestValidateSnapshot(t *testing.T) {
	cfg := Config{Endpoint: "home", ProxyPort: 29991}
	good := snapshot{Endpoint: "home", IP: "11.22.33.202", Port: 29991, Version: 1, Online: true}
	if ok, err := validate(good, cfg); !ok || err != nil {
		t.Fatal(ok, err)
	}
	offline := good
	offline.Online = false
	if ok, err := validate(offline, cfg); ok || err != nil {
		t.Fatal("offline should be unusable without error", ok, err)
	}
	for _, mutate := range []func(*snapshot){
		func(s *snapshot) { s.Endpoint = "other" },
		func(s *snapshot) { s.IP = "192.168.1.1" },
		func(s *snapshot) { s.IP = "2001:db8::1" },
		func(s *snapshot) { s.Port = 1 },
		func(s *snapshot) { s.Version = 0 },
	} {
		s := good
		mutate(&s)
		if _, err := validate(s, cfg); err == nil {
			t.Errorf("bad snapshot accepted: %+v", s)
		}
	}
}

// 转发端口只能监听回环地址。
func TestForwardListenMustBeLoopback(t *testing.T) {
	base := Config{Server: "https://198.51.100.1:58119", ReadToken: strings.Repeat("b", 64), CertificateFile: "/x.crt"}
	for listen, ok := range map[string]bool{"127.0.0.1:29991": true, "[::1]:29991": true, "0.0.0.0:29991": false, "10.0.0.5:29991": false, "127.0.0.1:0": false} {
		c := base
		c.Forward = &ForwardConfig{Listen: listen}
		if err := c.Validate(); (err == nil) != ok {
			t.Errorf("%s: err=%v", listen, err)
		}
	}
}

// 端到端：真实地址服务器跑在 TLS 测试服务器上。地址变化后，接收端写出地址文件（北京时间）、
// 切换转发目标、执行 onChange 命令；离线时保留最后地址只改在线状态；重启后从文件恢复地址。
func TestSyncerEndToEnd(t *testing.T) {
	dir := t.TempDir()
	hubCfg := addresshub.Config{Listen: "127.0.0.1:0", CertFile: "unused", KeyFile: "unused", StateFile: filepath.Join(dir, "hub", "state.json"),
		Endpoint: "home", ProxyPort: 29991, ReportToken: strings.Repeat("a", 64), ReadToken: strings.Repeat("b", 64)}
	if err := os.MkdirAll(filepath.Dir(hubCfg.StateFile), 0o700); err != nil {
		t.Fatal(err)
	}
	hub, err := addresshub.New(hubCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(hub)
	defer srv.Close()
	certFile := filepath.Join(dir, "server.crt")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	// onChange 命令：把收到的环境变量追加写进一个文件。
	hookOut := filepath.Join(dir, "hook.log")
	hookScript := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(hookScript, []byte("#!/bin/sh\necho \"$CNET_ADDRESS $CNET_VERSION\" >> "+hookOut+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Server: srv.URL, ReadToken: hubCfg.ReadToken, CertificateFile: certFile, StateFile: filepath.Join(dir, "state", "current.json"), OnChange: []string{hookScript}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	f, err := NewForwarder("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go f.Serve()
	defer f.Close()

	syncer := NewSyncer(cfg, f)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { syncer.Run(ctx); close(done) }()

	readState := func() State {
		var st State
		data, err := os.ReadFile(cfg.StateFile)
		if err == nil {
			_ = json.Unmarshal(data, &st)
		}
		return st
	}
	waitFor := func(cond func() bool, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s; state=%+v", what, readState())
	}

	if _, err := hub.SetManualIP("11.22.33.202"); err != nil {
		t.Fatal(err)
	}
	waitFor(func() bool { return readState().Address == "11.22.33.202:29991" }, "first address")
	st := readState()
	if !st.Online || !strings.HasSuffix(st.WrittenAt, "+08:00") {
		t.Fatalf("bad state: %+v", st)
	}
	f.mu.Lock()
	target := f.target
	f.mu.Unlock()
	if target != "11.22.33.202:29991" {
		t.Fatalf("forward target = %q", target)
	}

	if _, err := hub.SetManualIP("11.22.33.203"); err != nil {
		t.Fatal(err)
	}
	waitFor(func() bool { return readState().Address == "11.22.33.203:29991" }, "changed address")
	waitFor(func() bool {
		data, _ := os.ReadFile(hookOut)
		return strings.Contains(string(data), "11.22.33.203:29991 2")
	}, "hook for second address")

	cancel()
	<-done

	// 重启：从地址文件恢复，转发目标立即可用（不用等服务器）。
	f2, err := NewForwarder("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	NewSyncer(cfg, f2)
	f2.mu.Lock()
	restored := f2.target
	f2.mu.Unlock()
	if restored != "11.22.33.203:29991" {
		t.Fatalf("restored target = %q", restored)
	}
}
