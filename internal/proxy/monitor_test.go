package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMonitorTCPBeforeClose(t *testing.T) {
	for _, protocol := range []string{"HTTPS CONNECT", "SOCKS5 TCP"} {
		t.Run(protocol, func(t *testing.T) {
			s := startTestProxy(t, 0)
			target := startTCPHandler(t, func(c net.Conn) { io.Copy(c, c) })
			var c net.Conn
			var reader io.Reader
			if protocol == "HTTPS CONNECT" {
				c, reader = connectHTTP(t, s, target, "")
			} else {
				var err error
				c, err = net.DialTimeout("tcp", s.Addr(), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				c.SetDeadline(time.Now().Add(3 * time.Second))
				c.Write([]byte{5, 1, 0})
				b := make([]byte, 2)
				if _, err = io.ReadFull(c, b); err != nil {
					t.Fatal(err)
				}
				addr, _ := net.ResolveUDPAddr("udp", target)
				req := appendUDPHeader(nil, addr)
				req[0], req[1] = 5, 1
				c.Write(req)
				readReply(t, c)
				reader = c
			}
			c.Write([]byte("live-data"))
			b := make([]byte, 9)
			if _, err := io.ReadFull(reader, b); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return s.Snapshot().Tx == 9 && s.Snapshot().Rx == 9 })
			rows := s.Monitor(true).Connections
			if len(rows) != 1 || rows[0].Tx != 9 || rows[0].Rx != 9 || !rows[0].Ended.IsZero() || !rows[0].Connected || rows[0].Target != target || rows[0].Protocol != protocol {
				t.Fatalf("invalid live snapshot: %+v", rows)
			}
			if len(s.Monitor(false).Connections) != 0 {
				t.Fatal("summary exposed details")
			}
			c.Close()
			waitFor(t, func() bool { rows = s.Monitor(true).Connections; return len(rows) == 1 && !rows[0].Ended.IsZero() })
			if s.Snapshot().Tx != 9 || s.Snapshot().Rx != 9 {
				t.Fatal("tunnel close double counted bytes")
			}
		})
	}
}

func TestMonitorUDPActivityAndStop(t *testing.T) {
	s := startTestProxy(t, 0)
	client := udpClient(t)
	ctrl, relay := explicitUDP(t, s, client)
	target, stop := startUDPEcho(t)
	defer stop()
	before := s.Monitor(true).Connections
	if len(before) != 1 || before[0].Tx != 0 || before[0].Rx != 0 {
		t.Fatalf("association alone counted activity: %+v", before)
	}
	udpRoundTrip(t, client, relay, target)
	waitFor(t, func() bool { r := s.Monitor(true).Connections; return len(r) == 1 && r[0].Tx > 0 && r[0].Rx > 0 })
	row := s.Monitor(true).Connections[0]
	if row.Protocol != "SOCKS5 UDP" || row.Target != target.String() || row.LastActivity == 0 {
		t.Fatalf("missing UDP metadata %+v", row)
	}
	ctrl.Close()
	waitFor(t, func() bool { return !s.Monitor(true).Connections[0].Ended.IsZero() })
}

func TestMonitorStreamingHTTPAndPrivacy(t *testing.T) {
	s := startTestProxy(t, 0)
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write(bytes.Repeat([]byte("c"), 8192))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer target.Close()
	defer close(release)
	proxyURL, _ := url.Parse("http://" + s.Addr())
	tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	resp, err := client.Post(target.URL+"/private?token=never-expose", "text/plain", strings.NewReader("upload"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	waitFor(t, func() bool { return s.Snapshot().Tx == 6 && s.Snapshot().Rx == 8192 })
	rows := s.Monitor(true).Connections
	if len(rows) != 1 || rows[0].Ended.IsZero() == false {
		t.Fatalf("stream should remain open: %+v", rows)
	}
	raw, _ := json.Marshal(rows)
	if bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("never-expose")) {
		t.Fatal("URL path leaked into monitor")
	}
}

func TestMonitorBoundsConcurrentAndExpiry(t *testing.T) {
	s := &Server{}
	records := make([]*connectionRecord, monitorActiveLimit)
	for i := range records {
		records[i] = s.monitor.begin("TCP", "source", "target")
	}
	if r := s.monitor.begin("TCP", "source", "target"); r != nil {
		t.Fatal("active detail bound not enforced")
	}
	var wg sync.WaitGroup
	for _, r := range records {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				r.connected()
				r.target("latest")
				r.add(10, true)
				s.Monitor(true)
			}
			s.monitor.finish(r)
		}()
	}
	wg.Wait()
	snapshot := s.Monitor(true)
	if len(snapshot.Connections) != monitorRecentLimit || snapshot.Omitted != 1 {
		t.Fatalf("bad bounds: %d/%d", len(snapshot.Connections), snapshot.Omitted)
	}
	s.monitor.mu.Lock()
	for _, r := range s.monitor.recent {
		r.view.Ended = time.Now().Add(-6 * time.Minute)
	}
	s.monitor.mu.Unlock()
	if len(s.Monitor(true).Connections) != 0 {
		t.Fatal("expired rows retained")
	}
}

func TestMonitorFailedConnect(t *testing.T) {
	s := startTestProxy(t, 0)
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := target.Addr().String()
	target.Close()
	c, err := net.DialTimeout("tcp", s.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", address, address)
	io.ReadAll(c)
	waitFor(t, func() bool { r := s.Monitor(true).Connections; return len(r) == 1 && !r[0].Ended.IsZero() })
	r := s.Monitor(true).Connections[0]
	if r.Error == "" || r.Connected || r.Tx != 0 || r.Rx != 0 {
		t.Fatalf("failed dial reported success: %+v", r)
	}
}

type readerOnly struct{ io.Reader }

func BenchmarkMonitorCopy(b *testing.B) {
	payload := bytes.Repeat([]byte("x"), 1024*1024)
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprint(enabled), func(b *testing.B) {
			var counter atomic.Uint64
			record := &connectionRecord{}
			var dst io.Writer = io.Discard
			if enabled {
				dst = meteredWriter{dst: io.Discard, total: &counter, record: record, upload: true}
			}
			// Hide Discard.ReadFrom as well so both paths use identical 32 KiB chunks.
			dst = struct{ io.Writer }{dst}
			buf := make([]byte, 32*1024)
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				io.CopyBuffer(dst, readerOnly{bytes.NewReader(payload)}, buf)
			}
		})
	}
}

func TestMonitorTogglePreservesLiveTCPAndUDP(t *testing.T) {
	s := startTestProxy(t, 0)
	target := startTCPHandler(t, func(c net.Conn) { io.Copy(c, c) })
	c, reader := connectHTTP(t, s, target, "")
	client := udpClient(t)
	ctrl, relay := explicitUDP(t, s, client)
	udpTarget, stop := startUDPEcho(t)
	defer stop()
	transfer := func() {
		t.Helper()
		c.Write([]byte("ping"))
		if _, err := io.ReadFull(reader, make([]byte, 4)); err != nil {
			t.Fatal(err)
		}
		udpRoundTrip(t, client, relay, udpTarget)
	}
	transfer()
	if len(s.Monitor(true).Connections) != 2 {
		t.Fatal("missing initial connections")
	}
	address := s.Addr()
	s.SetConnectionDetails(false)
	before := s.Snapshot()
	for i := 0; i < 3; i++ {
		transfer()
	}
	waitFor(t, func() bool { return s.Snapshot().Rx > before.Rx && s.Snapshot().Tx > before.Tx })
	snap := s.Monitor(true)
	if snap.DetailsEnabled || len(snap.Connections) != 0 || s.Addr() != address {
		t.Fatal("toggle changed proxy or retained records")
	}
	if s.monitor.begin("TCP", "new-source", "new-target") != nil {
		t.Fatal("disabled monitor collected a connection")
	}
	s.SetConnectionDetails(true)
	transfer()
	c.Close()
	ctrl.Close()
	waitFor(t, func() bool { return s.Snapshot().ActiveConns == 0 })
	if len(s.Monitor(true).Connections) != 0 {
		t.Fatal("old records reappeared after enabling")
	}
	newTarget := startTCPHandler(t, func(c net.Conn) { io.Copy(c, c) })
	_, _ = connectHTTP(t, s, newTarget, "")
	waitFor(t, func() bool { return len(s.Monitor(true).Connections) == 1 })
}

func TestMonitorToggleConcurrentMetadataCleared(t *testing.T) {
	s := &Server{}
	r := s.monitor.begin("UDP", "private-source", "private-target")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				r.target("private-target")
				r.connected()
				r.fail("private-error")
				r.add(1, true)
			}
		}()
	}
	s.SetConnectionDetails(false)
	wg.Wait()
	v := r.snapshot()
	if v.Source != "" || v.Target != "" || v.Error != "" {
		t.Fatalf("disabled record retains metadata: %+v", v)
	}
	s.SetConnectionDetails(true)
	s.monitor.finish(r)
	if len(s.Monitor(true).Connections) != 0 {
		t.Fatal("stale finished row restored")
	}
}
