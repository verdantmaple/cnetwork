package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// accessControl 配置段：能正确解析；static 里有非法条目时报错；
// 启用了却没有任何放行来源（无 dynamic、无 static、还拒绝局域网）时报错。
func TestAccessControlConfig(t *testing.T) {
	cfg, err := Parse([]byte("accessControl:\n  enabled: true\n  dynamic: true\n  static:\n    - 203.0.113.7\n    - 198.51.100.0/24\n"))
	if err != nil {
		t.Fatal(err)
	}
	ac := cfg.AccessControl
	if !ac.Enabled || !ac.Dynamic || ac.DenyLAN || len(ac.Static) != 2 {
		t.Fatalf("bad parse: %+v", ac)
	}
	if _, err := Parse([]byte("accessControl:\n  enabled: true\n  static: [\"0.0.0.0/0\"]\n")); err == nil || !strings.Contains(err.Error(), "accessControl.static") {
		t.Fatalf("too-wide static entry accepted: %v", err)
	}
	if _, err := Parse([]byte("accessControl:\n  enabled: true\n  denyLAN: true\n")); err == nil {
		t.Fatal("allowlist with no sources accepted")
	}
	// 不写这一段：默认不启用，老配置不受影响。
	cfg, err = Parse([]byte("probe:\n  interval: 5m\n"))
	if err != nil || cfg.AccessControl.Enabled {
		t.Fatalf("default should be disabled: %+v %v", cfg.AccessControl, err)
	}
}

// static 两种写法：纯字符串（老写法）和带备注的映射（新写法）都能读；
// 保存时没备注的仍写成纯字符串，有备注的写成映射，再读回来内容不变。
func TestAccessControlStaticNotesRoundTrip(t *testing.T) {
	cfg, err := Parse([]byte("accessControl:\n  enabled: true\n  static:\n    - 203.0.113.7\n    - cidr: 198.51.100.0/24\n      note: 办公室\n"))
	if err != nil {
		t.Fatal(err)
	}
	st := cfg.AccessControl.Static
	if len(st) != 2 || st[0].CIDR != "203.0.113.7" || st[0].Note != "" || st[1].CIDR != "198.51.100.0/24" || st[1].Note != "办公室" {
		t.Fatalf("bad parse: %+v", st)
	}
	out, err := yaml.Marshal(cfg.AccessControl)
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if !strings.Contains(text, "- 203.0.113.7\n") || !strings.Contains(text, "note: 办公室") {
		t.Fatalf("unexpected yaml:\n%s", text)
	}
	var back AccessControl
	if err := yaml.Unmarshal(out, &back); err != nil || len(back.Static) != 2 || back.Static[1].Note != "办公室" {
		t.Fatalf("round trip failed: %+v %v", back, err)
	}
	// 备注里有换行：拒绝。
	if _, err := Parse([]byte("accessControl:\n  enabled: true\n  static:\n    - cidr: 203.0.113.7\n      note: \"a\\nb\"\n")); err == nil {
		t.Fatal("multi-line note accepted")
	}
}
