package addresshub

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{Listen: "127.0.0.1:0", CertFile: "unused", KeyFile: "unused", StateFile: filepath.Join(t.TempDir(), "state.json"), Endpoint: "home", ProxyPort: 29991, ReportToken: strings.Repeat("a", 64), ReadToken: strings.Repeat("b", 64)}
}
func request(h *Hub, method, path, token, ip, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = net.JoinHostPort(ip, "12345")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Forwarded-For", "8.8.8.8")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func newHub(t *testing.T) *Hub {
	t.Helper()
	h, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func TestReportLifecycle(t *testing.T) {
	h := newHub(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	for _, tc := range []struct {
		ip      string
		version uint64
	}{{"11.22.33.202", 1}, {"11.22.33.202", 1}, {"11.22.33.203", 2}} {
		w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, tc.ip, "{}")
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		var s Snapshot
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		if s.IP != tc.ip || s.Version != tc.version || !s.Online || s.Port != 29991 {
			t.Fatalf("bad snapshot: %+v", s)
		}
		if w.Header().Get("Connection") != "close" {
			t.Fatal("reports must use a fresh connection next time")
		}
		now = now.Add(5 * time.Second)
	}
	now = now.Add(31 * time.Second)
	if h.Snapshot().Online {
		t.Fatal("expired heartbeat still online")
	}
	reloaded, err := New(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if s := reloaded.Snapshot(); s.Version != 2 || s.Online || !s.LastSeen.IsZero() {
		t.Fatalf("bad persisted state: %+v", s)
	}
	w := request(h, "GET", "/v1/endpoints/home", h.cfg.ReadToken, "1.1.1.1", "")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w)
	}
}
func TestAuthAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, token, ip, body string
		status                              int
	}{
		{"no token", "POST", "/v1/endpoints/home/report", "", "11.22.33.202", "", 401},
		{"reader cannot report", "POST", "/v1/endpoints/home/report", strings.Repeat("b", 64), "11.22.33.202", "", 401},
		{"reporter cannot read", "GET", "/v1/endpoints/home", strings.Repeat("a", 64), "11.22.33.202", "", 401},
		{"no spoofed body", "POST", "/v1/endpoints/home/report", strings.Repeat("a", 64), "11.22.33.202", `{"ip":"8.8.8.8"}`, 400},
		{"oversize", "POST", "/v1/endpoints/home/report", strings.Repeat("a", 64), "11.22.33.202", strings.Repeat("x", 1025), 413},
		{"private peer despite forwarded", "POST", "/v1/endpoints/home/report", strings.Repeat("a", 64), "192.168.8.17", "", 422},
		{"no token in query", "GET", "/v1/endpoints/home?token=anything", strings.Repeat("b", 64), "11.22.33.202", "", 400},
		{"no arbitrary endpoint", "GET", "/v1/endpoints/other", strings.Repeat("b", 64), "11.22.33.202", "", 404},
		{"no unexpected method", "DELETE", "/v1/endpoints/home", strings.Repeat("b", 64), "11.22.33.202", "", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHub(t)
			w := request(h, tc.method, tc.path, tc.token, tc.ip, tc.body)
			if w.Code != tc.status {
				t.Fatal(w.Code, w.Body.String())
			}
			if h.Snapshot().Version != 0 {
				t.Fatal("invalid request changed state")
			}
		})
	}
}
func TestFailedPersistenceDoesNotPublish(t *testing.T) {
	h := newHub(t)
	h.save = func(string, []byte) error { return errors.New("disk full") }
	ch := make(chan struct{}, 1)
	h.subs[ch] = "test"
	w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, "11.22.33.202", "")
	if w.Code != 503 || h.Snapshot().Version != 0 || len(ch) != 0 {
		t.Fatal("failed save published")
	}
}
func TestLimits(t *testing.T) {
	h := newHub(t)
	fixed := time.Now()
	h.now = func() time.Time { return fixed }
	for i := 0; i < 30; i++ {
		w := request(h, "GET", "/v1/endpoints/home", "wrong", "1.1.1.1", "")
		if w.Code != 401 {
			t.Fatal(i, w.Code)
		}
	}
	if w := request(h, "GET", "/v1/endpoints/home", h.cfg.ReadToken, "1.1.1.1", ""); w.Code != 429 {
		t.Fatal(w.Code)
	}
	h = newHub(t)
	h.now = func() time.Time { return fixed }
	for i := 0; i < 6; i++ {
		if w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, fmt.Sprintf("11.22.33.%d", i+1), ""); w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	if w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, "11.22.34.1", ""); w.Code != 429 {
		t.Fatal("report limit", w.Code)
	}
	l := limiter{peers: map[string]*bucket{}, swept: fixed}
	for i := 0; i < 4096; i++ {
		l.peers[fmt.Sprint(i)] = &bucket{at: fixed, tokens: 1}
	}
	if l.allow("new", fixed) || len(l.peers) != 4096 {
		t.Fatal("unbounded limiter")
	}
	if !l.allow("new", fixed.Add(6*time.Minute)) {
		t.Fatal("expired buckets not reclaimed")
	}
}
func TestConcurrentReadsReportsAndSubscriptions(t *testing.T) {
	h := newHub(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, fmt.Sprintf("11.22.33.%d", i+1), "")
				h.Snapshot()
				ch := make(chan struct{}, 1)
				h.mu.Lock()
				h.subs[ch] = "test"
				h.mu.Unlock()
				h.mu.Lock()
				delete(h.subs, ch)
				h.mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
}
func TestEventsSnapshotReconnectAndCleanup(t *testing.T) {
	h := newHub(t)
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/endpoints/home/events", nil)
	req.Header.Set("Authorization", "Bearer "+h.cfg.ReadToken)
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	readEvent := func() string {
		var b strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			b.WriteString(line)
			if line == "\n" {
				return b.String()
			}
		}
	}
	if got := readEvent(); !strings.Contains(got, `"version":0`) {
		t.Fatal(got)
	}
	w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, "11.22.33.202", "")
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	if got := readEvent(); !strings.Contains(got, `"ip":"11.22.33.202"`) || !strings.Contains(got, "id: 1") {
		t.Fatal(got)
	}
	cancel()
	res.Body.Close()
	deadline := time.Now().Add(time.Second)
	for {
		h.mu.Lock()
		n := len(h.subs)
		h.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("subscriber leaked")
		}
		time.Sleep(time.Millisecond)
	}
	req, _ = http.NewRequest("GET", srv.URL+"/v1/endpoints/home/events", nil)
	req.Header.Set("Authorization", "Bearer "+h.cfg.ReadToken)
	req.Header.Set("Last-Event-ID", "999")
	res, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader = bufio.NewReader(res.Body)
	if got := readEvent(); !strings.Contains(got, "id: 1") {
		t.Fatal("reconnect needs current snapshot", got)
	}
}
func TestSubscriberCap(t *testing.T) {
	h := newHub(t)
	for i := 0; i < 4; i++ {
		h.subs[make(chan struct{}, 1)] = "1.1.1.1"
	}
	if w := request(h, "GET", "/v1/endpoints/home/events", h.cfg.ReadToken, "1.1.1.1", ""); w.Code != 429 {
		t.Fatal(w.Code)
	}
	for i := 4; i < 32; i++ {
		h.subs[make(chan struct{}, 1)] = "8.8.8.8"
	}
	if w := request(h, "GET", "/v1/endpoints/home/events", h.cfg.ReadToken, "9.9.9.9", ""); w.Code != 429 {
		t.Fatal(w.Code)
	}
}
func TestInitCertificateAndPermissions(t *testing.T) {
	dir := t.TempDir()
	fp, err := Initialize(dir, "11.22.44.134", "0.0.0.0:58119", filepath.Join(dir, "state.json"), 29991)
	if err != nil {
		t.Fatal(err)
	}
	if len(fp) != 64 {
		t.Fatal(fp)
	}
	cfg, err := LoadConfig(filepath.Join(dir, "server.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReportToken == cfg.ReadToken {
		t.Fatal("tokens reused")
	}
	for _, name := range []string{"server.key", "server.json"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("unsafe permissions", name)
		}
	}
	b, _ := os.ReadFile(cfg.CertFile)
	block, _ := pem.Decode(b)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	if _, err = cert.Verify(x509.VerifyOptions{DNSName: "11.22.44.134", Roots: pool}); err != nil {
		t.Fatal(err)
	}
	if _, err = cert.Verify(x509.VerifyOptions{DNSName: "11.22.44.135", Roots: pool}); err == nil {
		t.Fatal("wrong IP accepted")
	}
	if _, err = Initialize(dir, "11.22.44.134", "0.0.0.0:58119", cfg.StateFile, 29991); err == nil {
		t.Fatal("overwrote credentials")
	}
}
func TestLimitListenerReleasesSlots(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := LimitListener(raw, 1)
	defer l.Close()
	c1, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	a1, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 1)
	go func() { c, _ := l.Accept(); accepted <- c }()
	c2, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	c2.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if _, err = c2.Read(b[:]); err == nil {
		t.Fatal("excess connection not rejected")
	}
	a1.Close()
	a1.Close()
	c3, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	select {
	case a3 := <-accepted:
		if a3 == nil {
			t.Fatal("accept failed")
		}
		a3.Close()
	case <-time.After(time.Second):
		t.Fatal("slot leaked")
	}
}

func TestGlobalLimitAndNotificationCoalescing(t *testing.T) {
	fixed := time.Now()
	l := limiter{}
	for i := 0; i < 80; i++ {
		if !l.allow(fmt.Sprint(i), fixed) {
			t.Fatal("early global limit", i)
		}
	}
	if l.allow("extra", fixed) {
		t.Fatal("global limit bypassed")
	}
	if !l.allow("extra", fixed.Add(time.Second)) {
		t.Fatal("global bucket never refills")
	}
	h := newHub(t)
	now := fixed
	h.now = func() time.Time { return now }
	ch := make(chan struct{}, 1)
	h.subs[ch] = "test"
	for i := 0; i < 10; i++ {
		w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, fmt.Sprintf("11.22.33.%d", i+1), "")
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		now = now.Add(5 * time.Second)
	}
	if len(ch) != 1 || h.Snapshot().Version != 10 {
		t.Fatal("notifications did not coalesce")
	}
}

func TestEventsSurviveHTTPTimeouts(t *testing.T) {
	h := newHub(t)
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadHeaderTimeout = time.Second
	srv.Config.ReadTimeout = 2 * time.Second
	srv.Config.WriteTimeout = 2 * time.Second
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/endpoints/home/events", nil)
	req.Header.Set("Authorization", "Bearer "+h.cfg.ReadToken)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	scan := bufio.NewScanner(res.Body)
	events := 0
	for scan.Scan() {
		if strings.HasPrefix(scan.Text(), "event: snapshot") {
			events++
			if events == 2 {
				return
			}
		}
	}
	t.Fatalf("stream failed before heartbeat: events=%d err=%v", events, scan.Err())
}
