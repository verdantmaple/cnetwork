package main

import (
	"context"
	"net/netip"
	"testing"

	"cnetwork/internal/config"
)

// 控制器：启动时未启用 → 全部放行；运行中启用 → 立即检查；改固定条目立即生效；再关闭 → 全部放行。
// 没有上报配置却开了 dynamic：只有固定部分生效，状态里给出原因（不会退回全部放行）。
func TestAccessControllerApplyAtRuntime(t *testing.T) {
	c := newAccessController(context.Background(), config.AccessControl{}, nil, t.TempDir())
	stranger := netip.MustParseAddr("8.8.8.8")
	if !c.Gate().Allow(stranger) {
		t.Fatal("disabled controller must allow everything")
	}
	c.Apply(config.AccessControl{Enabled: true, Static: []config.StaticEntry{{CIDR: "203.0.113.7"}}})
	if c.Gate().Allow(stranger) || !c.Gate().Allow(netip.MustParseAddr("203.0.113.7")) || !c.Gate().Allow(netip.MustParseAddr("192.168.1.2")) {
		t.Fatal("enabled allowlist not applied")
	}
	c.Apply(config.AccessControl{Enabled: true, Dynamic: true, Static: []config.StaticEntry{{CIDR: "8.8.8.8"}}})
	if !c.Gate().Allow(stranger) || c.Gate().Allow(netip.MustParseAddr("203.0.113.7")) {
		t.Fatal("static change not applied")
	}
	if st := c.Status(); !st.Enabled || !st.Dynamic || st.Error == "" {
		t.Fatalf("status should explain missing address-report.json: %+v", st)
	}
	c.Apply(config.AccessControl{Enabled: false, Static: []config.StaticEntry{{CIDR: "8.8.8.8"}}})
	if !c.Gate().Allow(netip.MustParseAddr("198.51.100.1")) {
		t.Fatal("disabled again but still rejecting")
	}
}
