package api

import (
	"cnetwork/internal/channel"
	"cnetwork/internal/config"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMonitorEndpointStoppedChannel(t *testing.T) {
	cfg := config.Config{Channels: []config.Channel{{ID: "phone", Bind: config.Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 29991, Auth: &config.Auth{Username: "private-user", Password: "private-password"}}}}
	s := &Server{Manager: channel.New(cfg, nil, "")}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, httptest.NewRequest("GET", "/v1/monitor?details=phone", nil))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	var result struct {
		At       string                 `json:"at"`
		Channels []channel.MonitorState `json:"channels"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.At == "" || len(result.Channels) != 1 || result.Channels[0].ID != "phone" || result.Channels[0].Monitor.Stats.Tx != 0 {
		t.Fatalf("invalid monitor response %s", w.Body.String())
	}
	var raw map[string]any
	json.Unmarshal(w.Body.Bytes(), &raw)
	// State is deliberately narrower than the editable channel response.
	ch := raw["channels"].([]any)[0].(map[string]any)
	if _, ok := ch["authUser"]; ok {
		t.Fatal("unexpected authentication data")
	}
}

func TestMonitorToggleAPIValidation(t *testing.T) {
	cfg := config.Config{Channels: []config.Channel{{ID: "phone", Bind: config.Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 29991}}}
	s := &Server{Manager: channel.New(cfg, nil, "")}
	for _, body := range []string{`{}`, `{"enabled":null}`, `{"enabled":"false"}`, `{"enabled":false,"extra":1}`, `{"enabled":false} {}`} {
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest("PATCH", "/v1/channels/phone/monitor", strings.NewReader(body)))
		if w.Code != 400 {
			t.Fatalf("accepted invalid payload %s: %d", body, w.Code)
		}
	}
	for _, enabled := range []bool{false, true} {
		body := fmt.Sprintf(`{"enabled":%v}`, enabled)
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest("PATCH", "/v1/channels/phone/monitor", strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatalf("toggle failed %s", w.Body.String())
		}
		_, rows := s.Manager.Monitor(nil)
		if rows[0].Monitor.DetailsEnabled != enabled {
			t.Fatal("API did not apply preference")
		}
	}
}
