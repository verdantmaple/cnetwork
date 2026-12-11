package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"cnetwork/internal/addressreport"
	"cnetwork/internal/channel"
	"cnetwork/internal/config"
)

func TestAddressReportEndpointWithoutChannels(t *testing.T) {
	m := channel.New(config.Config{}, nil, "")
	m.SetAddressReport(addressreport.Status{Enabled: true, IP: "11.22.33.202", Port: 29991})
	s := &Server{Manager: m}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, httptest.NewRequest("GET", "/v1/address-report", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"11.22.33.202"`) {
		t.Fatal(w.Code, w.Body.String())
	}
}
