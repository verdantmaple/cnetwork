package addresshub

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

// TestHistoryRecordsChanges 验证：
//   - 只有 IP 变化才追加历史，重复上报不追加；
//   - 历史接口同时接受只读密钥和上报密钥，错误密钥被拒；
//   - 服务重启后历史还在。
func TestHistoryRecordsChanges(t *testing.T) {
	h := newHub(t)
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	for _, ip := range []string{"11.22.33.202", "11.22.33.202", "11.22.33.203"} {
		if w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, ip, "{}"); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		now = now.Add(time.Hour)
	}

	for _, token := range []string{h.cfg.ReadToken, h.cfg.ReportToken} {
		w := request(h, "GET", "/v1/endpoints/home/history", token, "1.1.1.1", "")
		if w.Code != 200 {
			t.Fatalf("history with valid token: %d %s", w.Code, w.Body.String())
		}
		var got struct {
			Endpoint string         `json:"endpoint"`
			Entries  []HistoryEntry `json:"entries"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Endpoint != "home" || len(got.Entries) != 2 {
			t.Fatalf("bad history: %+v", got)
		}
		second := got.Entries[1]
		if second.IP != "11.22.33.203" || second.PreviousIP != "11.22.33.202" || second.Version != 2 || !second.At.Equal(time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC)) {
			t.Fatalf("bad second entry: %+v", second)
		}
	}
	if w := request(h, "GET", "/v1/endpoints/home/history", "c"+h.cfg.ReadToken[1:], "1.1.1.1", ""); w.Code != 401 {
		t.Fatalf("wrong token must be rejected, got %d", w.Code)
	}

	reloaded, err := New(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.History(); len(got) != 2 {
		t.Fatalf("history not persisted: %+v", got)
	}
}

// TestHistorySeededFromState 验证老服务器升级后（只有 state 没有历史文件）
// 会把当前 IP 补成第一条记录。
func TestHistorySeededFromState(t *testing.T) {
	h := newHub(t)
	if w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, "11.22.33.202", "{}"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if err := os.Remove(h.cfg.HistoryPath()); err != nil {
		t.Fatal(err)
	}
	reloaded, err := New(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := reloaded.History()
	if len(got) != 1 || got[0].IP != "11.22.33.202" || got[0].Version != 1 {
		t.Fatalf("history should be seeded from state: %+v", got)
	}
}

// TestHistoryWriteFailureDoesNotBlockReport 验证历史写盘失败时上报照常成功。
func TestHistoryWriteFailureDoesNotBlockReport(t *testing.T) {
	h := newHub(t)
	h.saveHistory = func(string, []byte) error { return errors.New("disk full") }
	w := request(h, "POST", "/v1/endpoints/home/report", h.cfg.ReportToken, "11.22.33.202", "{}")
	if w.Code != 200 || h.Snapshot().IP != "11.22.33.202" {
		t.Fatalf("report must succeed even if history cannot be saved: %d", w.Code)
	}
	if len(h.History()) != 1 {
		t.Fatal("entry should stay in memory")
	}
}

// TestCorruptHistoryDoesNotBlockStart 验证历史文件损坏时服务照常启动。
func TestCorruptHistoryDoesNotBlockStart(t *testing.T) {
	cfg := testConfig(t)
	if err := os.WriteFile(cfg.HistoryPath(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err != nil {
		t.Fatalf("corrupt history must not block start: %v", err)
	}
}
