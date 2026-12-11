package api

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cnetwork/internal/access"
	"cnetwork/internal/channel"
	"cnetwork/internal/config"
)

// fakeAccess 记录最近一次 Apply 的配置，代替 cmd/cnetworkd 里的真实控制器。
type fakeAccess struct {
	applied []config.AccessControl
}

func (f *fakeAccess) Status() access.Status          { return access.Status{} }
func (f *fakeAccess) Apply(cfg config.AccessControl) { f.applied = append(f.applied, cfg) }
func (f *fakeAccess) DynamicAvailable() bool         { return false }

// 访问白名单接口：开关、增删固定条目都会写进配置文件并立即调用 Apply；
// 重复、非法、不存在的条目报错且不调用 Apply。
func TestAccessEndpoints(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	m := channel.New(config.Default(), nil, cfgPath)
	fake := &fakeAccess{}
	s := &Server{Manager: m, Access: fake}
	call := func(method, path, body string) (int, accessView) {
		t.Helper()
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		var v accessView
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}

	if code, v := call("GET", "/v1/access", ""); code != 200 || v.Enabled || v.Static == nil {
		t.Fatalf("GET: %d %+v", code, v)
	}
	if code, v := call("POST", "/v1/access/static", `{"cidr":"203.0.113.7","note":"办公室"}`); code != 200 || len(v.Static) != 1 || v.Static[0].CIDR != "203.0.113.7/32" {
		t.Fatalf("add: %d %+v", code, v)
	}
	// 同一地址换种写法也算重复。
	if code, _ := call("POST", "/v1/access/static", `{"cidr":"203.0.113.7/32"}`); code != 400 {
		t.Fatalf("duplicate accepted: %d", code)
	}
	if code, _ := call("POST", "/v1/access/static", `{"cidr":"0.0.0.0/0"}`); code != 400 {
		t.Fatalf("too-wide accepted: %d", code)
	}
	if code, v := call("PATCH", "/v1/access", `{"enabled":true}`); code != 200 || !v.Enabled {
		t.Fatalf("enable: %d %+v", code, v)
	}
	// 配置文件里已经写进去了（带备注的写法）。
	data, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(data), "accessControl:") || !strings.Contains(string(data), "note: 办公室") {
		t.Fatalf("config not saved:\n%s", data)
	}
	if code, _ := call("POST", "/v1/access/static/remove", `{"cidr":"198.51.100.1"}`); code != 404 {
		t.Fatalf("remove missing: %d", code)
	}
	if code, v := call("POST", "/v1/access/static/remove", `{"cidr":"203.0.113.7"}`); code != 200 || len(v.Static) != 0 {
		t.Fatalf("remove: %d %+v", code, v)
	}
	// 成功的修改各调用一次 Apply（添加、启用、删除），失败的不调用。
	if len(fake.applied) != 3 || !fake.applied[2].Enabled || len(fake.applied[2].Static) != 0 {
		t.Fatalf("applied: %+v", fake.applied)
	}
	// 启用状态下拒绝局域网、又没有任何条目：校验失败，不保存不生效。
	if code, _ := call("PATCH", "/v1/access", `{"denyLAN":true}`); code != 400 || len(fake.applied) != 3 {
		t.Fatalf("no-source config accepted: %d", code)
	}
}
