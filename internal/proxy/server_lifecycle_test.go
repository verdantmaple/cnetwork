package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func startTestProxy(t *testing.T, idle time.Duration) *Server {
	t.Helper()
	s := &Server{ID: t.Name(), Listen: "127.0.0.1:0", Dialer: NewDialer("", 0, false, nil, time.Second), IdleTimeout: idle}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestProxy(t, s) })
	return s
}

func stopTestProxy(t *testing.T, s *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if predicate() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等待状态变更超时")
}

func assertClosed(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	if n, err := c.Read(b[:]); err == nil || n != 0 {
		t.Fatalf("连接未关闭: n=%d err=%v", n, err)
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("连接仍然阻塞: %v", err)
	}
}

// HTTP 与 HTTPS 都使用同一个混合监听端口，桌面无需改成 SOCKS5。
func TestHTTPAndHTTPSProxy(t *testing.T) {
	s := startTestProxy(t, 0)
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprint("TLS=", secure), func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Proxy-Authorization") != "" {
					t.Error("代理凭据泄漏到目标")
				}
				b, _ := io.ReadAll(r.Body)
				_, _ = w.Write(append([]byte("reply:"), b...))
			})
			var target *httptest.Server
			if secure {
				target = httptest.NewTLSServer(handler)
			} else {
				target = httptest.NewServer(handler)
			}
			defer target.Close()
			proxyURL, _ := url.Parse("http://" + s.Addr())
			tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
			if secure {
				roots := x509.NewCertPool()
				roots.AddCert(target.Certificate())
				tr.TLSClientConfig = &tls.Config{RootCAs: roots}
			}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
			resp, err := client.Post(target.URL, "text/plain", strings.NewReader("hello"))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "reply:hello" {
				t.Fatalf("转发错误: %q %v", body, err)
			}
		})
	}
}

func startTCPHandler(t *testing.T, handler func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		handler(c)
	}()
	return ln.Addr().String()
}

func connectHTTP(t *testing.T, s *Server, target, earlyData string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", s.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, err = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n%s", target, target, earlyData)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %s", resp.Status)
	}
	return c, br
}

func TestCONNECTPreservesBufferedDataAndHalfClose(t *testing.T) {
	s := startTestProxy(t, 0)
	target := startTCPHandler(t, func(c net.Conn) {
		b, _ := io.ReadAll(c)
		_, _ = c.Write(append([]byte("reply:"), b...))
	})
	c, br := connectHTTP(t, s, target, "early-data")
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(br)
	if err != nil || string(b) != "reply:early-data" {
		t.Fatalf("预读数据或半关闭损坏: %q %v", b, err)
	}
}

func TestStopClosesCONNECTAndUpstream(t *testing.T) {
	s := startTestProxy(t, 0)
	closed := make(chan struct{})
	target := startTCPHandler(t, func(c net.Conn) {
		_, _ = io.Copy(c, c)
		close(closed)
	})
	c, br := connectHTTP(t, s, target, "ping")
	b := make([]byte, 4)
	if _, err := io.ReadFull(br, b); err != nil || string(b) != "ping" {
		t.Fatalf("隧道未建立: %q %v", b, err)
	}
	stopTestProxy(t, s)
	assertClosed(t, c)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("上游连接仍然存在")
	}
	waitFor(t, func() bool { return s.Snapshot().ActiveConns == 0 })
}

func TestStopCancelsStreamingHTTPAfterGracePeriod(t *testing.T) {
	s := startTestProxy(t, 0)
	upstreamClosed := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// 足够大的首段确保代理的响应缓冲区已向客户端写出。
		_, _ = io.WriteString(w, strings.Repeat("data: hello\n\n", 1024))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamClosed)
	}))
	defer target.Close()
	proxyURL, _ := url.Parse("http://" + s.Addr())
	tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	stopTestProxy(t, s)
	select {
	case <-upstreamClosed:
	case <-time.After(time.Second):
		t.Fatal("HTTP 流式请求未取消")
	}
	if s.Snapshot().ActiveConns != 0 {
		t.Fatal("HTTP 处理器未退出")
	}
}

func TestRestartClosesPendingHandshakes(t *testing.T) {
	s := startTestProxy(t, 0)
	for range 10 {
		var clients []net.Conn
		for _, first := range [][]byte{nil, {'G'}, {socks5Version}} {
			c, err := net.DialTimeout("tcp", s.Addr(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			_, _ = c.Write(first)
			clients = append(clients, c)
		}
		stopTestProxy(t, s)
		for _, c := range clients {
			assertClosed(t, c)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
	}
}
