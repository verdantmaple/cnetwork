package iphistory

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRecordOnlyOnChange 验证：同一 IP 重复上报不新增记录，换 IP 才新增，
// 并且重新打开文件后历史还在（daemon 重启不丢记录、不重复记一条）。
func TestRecordOnlyOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	if changed, err := s.Record("1.2.3.4", t0); err != nil || !changed {
		t.Fatalf("首条记录应新增: changed=%v err=%v", changed, err)
	}
	if changed, _ := s.Record("1.2.3.4", t0.Add(5*time.Second)); changed {
		t.Fatal("相同 IP 不应新增记录")
	}
	if changed, _ := s.Record("5.6.7.8", t0.Add(48*time.Hour)); !changed {
		t.Fatal("IP 变化应新增记录")
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	list := reopened.List()
	if len(list) != 2 || list[0].IP != "1.2.3.4" || list[1].IP != "5.6.7.8" {
		t.Fatalf("重新打开后的历史不对: %+v", list)
	}
	if changed, _ := reopened.Record("5.6.7.8", time.Time{}); changed {
		t.Fatal("重启后首次上报的 IP 与最后一条相同，不应新增")
	}
}

// TestCorruptFileStillUsable 验证历史文件损坏时仍返回可用的 Store。
func TestCorruptFileStillUsable(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err == nil {
		t.Fatal("损坏文件应返回错误供记录日志")
	}
	if s == nil {
		t.Fatal("损坏文件也必须返回可用的 Store")
	}
	if changed, err := s.Record("1.2.3.4", time.Time{}); !changed || err != nil {
		t.Fatalf("损坏后应能正常记录并覆盖旧文件: changed=%v err=%v", changed, err)
	}
}

// TestMaxEntries 验证超过上限时丢弃最旧的记录。
func TestMaxEntries(t *testing.T) {
	s := &Store{}
	for i := 0; i < MaxEntries+5; i++ {
		s.Record(fmt.Sprintf("ip-%d", i), time.Time{})
	}
	list := s.List()
	if len(list) != MaxEntries {
		t.Fatalf("条数应被限制在 %d，实际 %d", MaxEntries, len(list))
	}
	if list[0].IP != "ip-5" {
		t.Fatalf("应丢弃最旧的 5 条，第一条却是 %s", list[0].IP)
	}
}
