package addresshub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestManualAddressPersistsNotifiesAndAutomaticReportResumes(t *testing.T) {
	h := newHub(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	ch := make(chan struct{}, 1)
	h.subs[ch] = "test"
	s, err := h.SetManualIP("11.22.33.202")
	if err != nil || !s.Manual || !s.Online || !s.LastSeen.IsZero() || s.Version != 1 || len(ch) != 1 {
		t.Fatalf("manual publication failed: %+v %v", s, err)
	}
	<-ch
	now = now.Add(time.Hour)
	if !h.Snapshot().Online {
		t.Fatal("manual address expired without an automatic report")
	}
	if _, err := h.SetManualIP(s.IP); err != nil || h.Snapshot().Version != 1 || len(h.History()) != 1 || len(ch) != 0 {
		t.Fatal("repeating a manual address should not create changes")
	}
	reloaded, err := New(h.cfg)
	if err != nil || !reloaded.Snapshot().Manual || !reloaded.Snapshot().Online || reloaded.History()[0].Source != "manual" {
		t.Fatalf("manual state did not survive restart: %v", err)
	}
	w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, s.IP, "")
	s = h.Snapshot()
	if w.Code != 200 || s.Manual || !s.Online || s.LastSeen.IsZero() || s.Version != 2 || len(h.History()) != 1 || len(ch) != 1 {
		t.Fatalf("same-IP automatic report did not resume: %+v HTTP %d", s, w.Code)
	}
	reloaded, err = New(h.cfg)
	if err != nil || reloaded.Snapshot().Manual || reloaded.Snapshot().Online {
		t.Fatal("automatic mode was not persisted")
	}
	now = now.Add(31 * time.Second)
	if h.Snapshot().Online {
		t.Fatal("automatic mode should expire normally")
	}
	w = request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, "11.22.33.203", "")
	if w.Code != 200 || h.History()[1].Source != "report" {
		t.Fatal("automatic change history missing")
	}
}

func TestManualInvalidIPAndWriteFailureNeverPublish(t *testing.T) {
	h := newHub(t)
	for _, ip := range []string{"", "bad", "192.168.1.1", "127.0.0.1", "100.64.0.1", "203.0.113.1", "::1"} {
		if _, err := h.SetManualIP(ip); !errors.Is(err, ErrInvalidIP) {
			t.Fatalf("accepted %q", ip)
		}
	}
	ch := make(chan struct{}, 1)
	h.subs[ch] = "test"
	h.save = func(string, []byte) error { return errors.New("disk full") }
	if _, err := h.SetManualIP("11.22.33.202"); err == nil || h.Snapshot().Version != 0 || len(ch) != 0 || len(h.History()) != 0 {
		t.Fatal("failed persistence published an address")
	}
}

func TestLocalAdminSocketAndPublicAPISeparation(t *testing.T) {
	h := newHub(t)
	ln, err := h.ListenAdmin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	st, err := os.Stat(h.cfg.AdminSocketPath())
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("admin socket must be private")
	}
	if extra, err := h.ListenAdmin(); err == nil {
		extra.Close()
		t.Fatal("replaced an active socket")
	}
	srv := &http.Server{Handler: h.AdminHandler()}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", h.cfg.AdminSocketPath())
	}}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr, Timeout: time.Second}
	res, err := client.Post("http://admin/ip", "application/json", strings.NewReader(`{"ip":"11.22.33.202"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var state Snapshot
	if err := json.NewDecoder(res.Body).Decode(&state); err != nil || res.StatusCode != 200 || !state.Manual {
		t.Fatal("local manual command failed", err)
	}
	for _, path := range []string{"/status", "/history"} {
		res, err := client.Get("http://admin" + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(path, res.StatusCode)
		}
	}
	for _, path := range []string{"/ip", "/v1/endpoints/home/ip"} {
		w := request(h, "POST", path, h.cfg.ReportToken, "11.22.33.202", `{"ip":"11.22.33.203"}`)
		if w.Code != 404 {
			t.Fatal("manual update exposed publicly", w.Code)
		}
	}
}

func TestAdminRejectsMalformedOrInvalidRequests(t *testing.T) {
	for _, body := range []string{`{}`, `{"ip":"192.168.1.1"}`, `{"ip":"11.22.33.202","extra":true}`, `{"ip":"11.22.33.202"} {}`, strings.Repeat("x", 1025)} {
		h := newHub(t)
		w := httptest.NewRecorder()
		h.AdminHandler().ServeHTTP(w, httptest.NewRequest("POST", "/ip", strings.NewReader(body)))
		if w.Code < 400 || h.Snapshot().Version != 0 {
			t.Fatal("invalid request accepted", w.Code)
		}
	}
}

func TestAdminSocketRecoversAfterCrashAndPreservesRegularFiles(t *testing.T) {
	h := newHub(t)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: h.cfg.AdminSocketPath(), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	recovered, err := h.ListenAdmin()
	if err != nil {
		t.Fatal("stale socket recovery failed", err)
	}
	recovered.Close()
	if err := os.WriteFile(h.cfg.AdminSocketPath(), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if ln, err := h.ListenAdmin(); err == nil {
		ln.Close()
		t.Fatal("overwrote a regular file")
	}
	data, _ := os.ReadFile(h.cfg.AdminSocketPath())
	if string(data) != "keep" {
		t.Fatal("regular file changed")
	}
}
