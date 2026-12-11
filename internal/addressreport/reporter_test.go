package addressreport

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func goodReply() reply {
	return reply{Endpoint: "home", IP: "11.22.33.202", Port: 29991, Version: 1, UpdatedAt: time.Now(), LastSeen: time.Now(), Online: true}
}
func testReporter(t *testing.T, handler http.HandlerFunc) *Reporter {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	cert := filepath.Join(t.TempDir(), "server.crt")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := New(Config{Enabled: true, Server: srv.URL, Endpoint: "home", ProxyPort: 29991, ReportToken: strings.Repeat("a", 64), CertificateFile: cert, IntervalSeconds: 5})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.transport.CloseIdleConnections)
	return r
}
func TestReportUsesTrustedTLSFreshDirectConnections(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	peers := make(chan string, 2)
	r := testReporter(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "POST" || req.URL.Path != "/v1/endpoints/home/report" || req.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 64) || !req.Close {
			t.Error("incorrect report request")
		}
		peers <- req.RemoteAddr
		json.NewEncoder(w).Encode(goodReply())
	})
	for i := 0; i < 2; i++ {
		res, _, err := r.report(context.Background())
		if err != nil || res.IP != "11.22.33.202" {
			t.Fatal(res, err)
		}
	}
	if <-peers == <-peers {
		t.Fatal("report reused a TCP connection")
	}
	if r.transport.Proxy != nil || r.transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("proxy or TLS verification bypass")
	}
}
func TestReportRejectsBadResponses(t *testing.T) {
	for _, name := range []string{"private", "cgnat", "fakeip", "port", "endpoint", "offline", "version", "oversize", "invalid", "rate", "redirect"} {
		t.Run(name, func(t *testing.T) {
			r := testReporter(t, func(w http.ResponseWriter, req *http.Request) {
				value := goodReply()
				switch name {
				case "private":
					value.IP = "192.168.8.17"
				case "cgnat":
					value.IP = "100.64.1.1"
				case "fakeip":
					value.IP = "198.18.0.1"
				case "port":
					value.Port = 12345
				case "endpoint":
					value.Endpoint = "other"
				case "offline":
					value.Online = false
				case "version":
					value.Version = 0
				case "oversize":
					w.Write([]byte(strings.Repeat("x", 8193)))
					return
				case "invalid":
					w.Write([]byte(`{"secret":"should-not-appear"}`))
					return
				case "rate":
					w.Header().Set("Retry-After", "17")
					w.WriteHeader(429)
					return
				case "redirect":
					w.Header().Set("Location", "https://127.0.0.1:1/steal")
					w.WriteHeader(302)
					return
				}
				json.NewEncoder(w).Encode(value)
			})
			_, delay, err := r.report(context.Background())
			if err == nil {
				t.Fatal("accepted", name)
			}
			if strings.Contains(err.Error(), "should-not-appear") || strings.Contains(err.Error(), r.cfg.ReportToken) {
				t.Fatal("sensitive error")
			}
			if name == "rate" && delay != 17*time.Second {
				t.Fatal(delay)
			}
		})
	}
}
func TestTLSMustMatchTrustedCertificate(t *testing.T) {
	r := testReporter(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("untrusted server received authenticated request")
	})
	r.transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	if _, _, err := r.report(context.Background()); err == nil {
		t.Fatal("untrusted certificate accepted")
	}
}

func TestRunRetainsSuccessfulAddressOnFailure(t *testing.T) {
	var calls atomic.Int32
	r := testReporter(t, func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 1 {
			json.NewEncoder(w).Encode(goodReply())
		} else {
			w.WriteHeader(503)
		}
	})
	r.cfg.IntervalSeconds = 0 // Test scheduler only: public configuration forbids this.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var states []Status
	r.Run(ctx, func(s Status) {
		states = append(states, s)
		if s.Error != "" {
			cancel()
		}
	})
	if len(states) != 3 || states[1].IP == "" || states[2].IP != states[1].IP || states[2].LastSuccess != states[1].LastSuccess || states[2].Error == "" {
		t.Fatalf("bad state transitions: %+v", states)
	}
}
func TestRunCancellationInterruptsRequest(t *testing.T) {
	entered := make(chan struct{})
	r := testReporter(t, func(w http.ResponseWriter, req *http.Request) { close(entered); <-req.Context().Done() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { r.Run(ctx, func(Status) {}); close(done) }()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("report did not cancel")
	}
}
func TestLoadRelativeCertificateAndStrictConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	c := Config{Enabled: true, Server: "https://11.22.44.134:58119", Endpoint: "home", ReportToken: strings.Repeat("a", 64), CertificateFile: "server.crt", ProxyPort: 29991, IntervalSeconds: 5}
	data, _ := json.Marshal(c)
	os.WriteFile(path, data, 0600)
	loaded, err := Load(path)
	if err != nil || loaded.CertificateFile != filepath.Join(dir, "server.crt") {
		t.Fatal(loaded.CertificateFile, err)
	}
	for _, bad := range []string{`{"enabled":true,"secret-typo":1}`, `{} {}`, `{"enabled":true,"server":"http://11.22.44.134"}`} {
		os.WriteFile(path, []byte(bad), 0600)
		if _, err = Load(path); err == nil {
			t.Fatal("invalid configuration accepted")
		}
	}
}
