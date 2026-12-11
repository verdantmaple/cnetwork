package addressreport

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestFetchServerHistory 验证历史查询用上报密钥、GET 正确路径，并解析返回的记录。
func TestFetchServerHistory(t *testing.T) {
	at := time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC)
	r := testReporter(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "GET" || req.URL.Path != "/v1/endpoints/home/history" || req.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 64) {
			t.Errorf("incorrect history request: %s %s", req.Method, req.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{"endpoint": "home", "entries": []ServerHistoryEntry{
			{IP: "11.22.33.202", At: at, Version: 1},
			{IP: "11.22.33.203", PreviousIP: "11.22.33.202", At: at.Add(time.Hour), Version: 2},
		}})
	})
	h, err := r.FetchServerHistory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Entries) != 2 || h.Entries[1].PreviousIP != "11.22.33.202" || !h.Entries[1].At.Equal(at.Add(time.Hour)) {
		t.Fatalf("bad history: %+v", h)
	}
}

// TestFetchServerHistoryOldServer 验证旧版服务器（没有历史接口，返回 404）给出明确提示。
func TestFetchServerHistoryOldServer(t *testing.T) {
	r := testReporter(t, func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, `{"error":"not found"}`, 404)
	})
	_, err := r.FetchServerHistory(context.Background())
	if err == nil || !strings.Contains(err.Error(), "版本过旧") {
		t.Fatalf("old server should produce an upgrade hint, got %v", err)
	}
}

// TestFetchServerHistoryWrongEndpoint 验证入口名对不上时拒绝结果。
func TestFetchServerHistoryWrongEndpoint(t *testing.T) {
	r := testReporter(t, func(w http.ResponseWriter, req *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"endpoint": "other", "entries": []ServerHistoryEntry{}})
	})
	if _, err := r.FetchServerHistory(context.Background()); err == nil {
		t.Fatal("mismatched endpoint must be rejected")
	}
}
