package channel

import (
	"encoding/json"
	"strings"
	"testing"

	"cnetwork/internal/addressreport"
	"cnetwork/internal/config"
)

func TestAddressReportScopesToPortAndPreservesConfig(t *testing.T) {
	cfg := config.Config{Channels: []config.Channel{{ID: "phone", Port: 29991, UDPAdvertiseIP: "home.example.net"}, {ID: "other", Port: 29992, UDPAdvertiseIP: "other.example"}}}
	m := New(cfg, nil, "")
	report := addressreport.Status{Enabled: true, Port: 29991, IP: "11.22.33.202", Server: "https://11.22.44.134:58119"}
	m.SetAddressReport(report)
	first, _ := m.Get("phone")
	other, _ := m.Get("other")
	if first.AddressReport == nil || first.AddressReport.IP != report.IP || other.AddressReport != nil {
		t.Fatal("wrong channel scope")
	}
	if m.Config().Channels[0].UDPAdvertiseIP != "home.example.net" {
		t.Fatal("overwrote persistent fallback")
	}
	first.AddressReport.IP = "8.8.8.8"
	if m.AddressReportStatus().IP != report.IP {
		t.Fatal("status not copied")
	}
	raw, _ := json.Marshal(m.AddressReportStatus())
	if strings.Contains(string(raw), "Token") || strings.Contains(string(raw), "certificateFile") {
		t.Fatal("private configuration exposed")
	}
	m.SetAddressReport(addressreport.Status{})
	first, _ = m.Get("phone")
	if first.AddressReport != nil {
		t.Fatal("disable not reflected")
	}
}
