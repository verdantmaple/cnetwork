package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"cnetwork/internal/channel"
	"cnetwork/internal/config"
)

func TestUpdateUDPAdvertiseThroughAPI(t *testing.T) {
	cfg := config.Config{Channels: []config.Channel{{ID: "phone", Bind: config.Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 29991, UDPAdvertiseIP: "198.51.100.10"}}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := channel.New(cfg, nil, "")
	s := &Server{Manager: m}
	for _, tc := range []struct{ field, want string }{
		{"", "198.51.100.10"},
		{`,"udpAdvertiseIP":"203.0.113.20"`, "203.0.113.20"},
		{`,"udpAdvertiseIP":"proxy.example.com"`, "proxy.example.com"},
		{"", "proxy.example.com"},
		{`,"udpAdvertiseIP":""`, ""},
	} {
		body := `{"bind":{"ifname":"usb"},"listen":"127.0.0.1","port":29991,"enabled":false` + tc.field + `}`
		r := httptest.NewRequest("PATCH", "/v1/channels/phone", strings.NewReader(body))
		r.SetPathValue("id", "phone")
		w := httptest.NewRecorder()
		s.handleUpdateChannel(w, r)
		if w.Code != 200 {
			t.Fatalf("更新失败: %d %s", w.Code, w.Body.String())
		}
		if got := m.Config().Channels[0].UDPAdvertiseIP; got != tc.want {
			t.Fatalf("得到 %q，期望 %q", got, tc.want)
		}
		var state map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		var got string
		if value, ok := state["udpAdvertiseIP"]; !ok || json.Unmarshal(value, &got) != nil || got != tc.want {
			t.Fatal("响应遗漏对外 IP")
		}
	}
}
