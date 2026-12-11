package channel

import (
	"testing"

	"cnetwork/internal/config"
)

func TestUpdateChannelUDPAdvertiseIP(t *testing.T) {
	cc := config.Channel{ID: "udp", Bind: config.Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 29991, UDPAdvertiseIP: "198.51.100.10"}
	m := newTestManager(t, cc)
	cc.UDPAdvertiseIP = ""
	if err := m.UpdateChannel("udp", cc, false); err != nil {
		t.Fatal(err)
	}
	if m.Config().Channels[0].UDPAdvertiseIP != "198.51.100.10" {
		t.Fatal("旧客户端编辑丢失对外 IP")
	}
	cc.UDPAdvertiseIP = "203.0.113.10"
	if err := m.UpdateChannel("udp", cc, false, true); err != nil {
		t.Fatal(err)
	}
	st, _ := m.Get("udp")
	if st.UDPAdvertiseIP != cc.UDPAdvertiseIP {
		t.Fatal("新 IP 未写入状态")
	}
	cc.UDPAdvertiseIP = ""
	if err := m.UpdateChannel("udp", cc, false, true); err != nil {
		t.Fatal(err)
	}
	if m.Config().Channels[0].UDPAdvertiseIP != "" {
		t.Fatal("无法显式清除对外 IP")
	}
}

// TestMergeAuth 覆盖认证合并的四种意图。
//
// 这套规则的存在理由见 mergeAuth 的注释：控制面从不把密码发给前端，
// 前端也就无从回填，"这次没碰认证"和"要把认证清掉"必须能分辨开。
func TestMergeAuth(t *testing.T) {
	old := &config.Auth{Username: "u1", Password: "p1"}

	// 规则 1：请求里根本没提 auth，原样保留。
	if got := mergeAuth(old, nil, false); got != old {
		t.Errorf("没提供 auth 时应保留旧凭据，得到 %+v", got)
	}

	// 规则 2：提了但用户名为空 —— 取消认证。
	if got := mergeAuth(old, nil, true); got != nil {
		t.Errorf("显式清空时应取消认证，得到 %+v", got)
	}
	if got := mergeAuth(old, &config.Auth{Username: ""}, true); got != nil {
		t.Errorf("用户名为空时应取消认证，得到 %+v", got)
	}

	// 规则 3：填了新密码，全用新的。
	got := mergeAuth(old, &config.Auth{Username: "u2", Password: "p2"}, true)
	if got == nil || got.Username != "u2" || got.Password != "p2" {
		t.Errorf("应完全采用新凭据，得到 %+v", got)
	}

	// 规则 4：用户名没变、密码栏留空 —— 沿用旧密码。
	got = mergeAuth(old, &config.Auth{Username: "u1"}, true)
	if got == nil || got.Username != "u1" || got.Password != "p1" {
		t.Errorf("密码留空且用户名未变时应沿用旧密码，得到 %+v", got)
	}

	// 规则 4 的边界：换了用户名又不填密码，不能套用旧密码 ——
	// 那会让用户以为换了一套凭据，其实密码没动。
	got = mergeAuth(old, &config.Auth{Username: "u2"}, true)
	if got == nil || got.Password != "" {
		t.Errorf("换了用户名时不应沿用旧密码，得到 %+v", got)
	}

	// 原凭据不能被就地改写：调用方（cloneConfig 之后的那份配置）
	// 仍持有它，改坏了会污染当前生效的配置。
	if old.Username != "u1" || old.Password != "p1" {
		t.Errorf("旧凭据被就地修改了: %+v", old)
	}
}

// newTestManager 造一个带单通道的管理器，不落盘、不启动。
func newTestManager(t *testing.T, ch config.Channel) *Manager {
	t.Helper()
	cfg := config.Config{Channels: []config.Channel{ch}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("初始配置应当合法: %v", err)
	}
	return New(cfg, nil, "")
}

// TestUpdateChannelKeepsAuthWhenNotProvided 锁定用户实际踩到的那个 bug：
// 编辑一个监听 0.0.0.0 的通道、没有碰认证那两栏，保存时报
// 「通道 xxx 监听 0.0.0.0（非回环），必须配置 auth」—— 而认证明明早就配过。
func TestUpdateChannelKeepsAuthWhenNotProvided(t *testing.T) {
	m := newTestManager(t, config.Channel{
		ID:     "lan",
		Bind:   config.Match{Ifname: "eth0"},
		Listen: "0.0.0.0",
		Port:   29991,
		Auth:   &config.Auth{Username: "u", Password: "p"},
	})

	// 只改端口，请求里不带 auth
	err := m.UpdateChannel("lan", config.Channel{
		Bind:   config.Match{Ifname: "eth0"},
		Listen: "0.0.0.0",
		Port:   29992,
	}, false)
	if err != nil {
		t.Fatalf("未提供 auth 时不应报错: %v", err)
	}

	st, err := m.Get("lan")
	if err != nil {
		t.Fatalf("取通道状态: %v", err)
	}
	if !st.HasAuth || st.AuthUser != "u" {
		t.Errorf("认证应被保留，得到 hasAuth=%v authUser=%q", st.HasAuth, st.AuthUser)
	}
	if st.Port != 29992 {
		t.Errorf("端口应已更新为 29992，得到 %d", st.Port)
	}
	// 密码也要还在，否则下次启动会因为"认证密码为空"起不来
	if pw := m.Config().Channels[0].Auth.Password; pw != "p" {
		t.Errorf("密码应被保留，得到 %q", pw)
	}
}

// TestUpdateChannelKeepsPasswordWhenBlank 覆盖密码框那句"留空则保持不变"：
// 用户名原样、密码不填，改的是别的字段。
func TestUpdateChannelKeepsPasswordWhenBlank(t *testing.T) {
	m := newTestManager(t, config.Channel{
		ID:     "lan",
		Bind:   config.Match{Ifname: "eth0"},
		Listen: "0.0.0.0",
		Port:   29991,
		Auth:   &config.Auth{Username: "u", Password: "p"},
	})

	err := m.UpdateChannel("lan", config.Channel{
		Bind:   config.Match{Ifname: "eth0"},
		Listen: "0.0.0.0",
		Port:   29991,
		DNS:    []string{"1.1.1.1"},
		Auth:   &config.Auth{Username: "u"}, // 密码栏留空
	}, true)
	if err != nil {
		t.Fatalf("密码留空时不应报错: %v", err)
	}

	got := m.Config().Channels[0]
	if got.Auth == nil || got.Auth.Password != "p" {
		t.Errorf("密码应沿用旧值，得到 %+v", got.Auth)
	}
	if len(got.DNS) != 1 || got.DNS[0] != "1.1.1.1" {
		t.Errorf("DNS 应已更新，得到 %v", got.DNS)
	}
}

// TestUpdateChannelCanClearAuth 确认取消认证仍然做得到 ——
// 保留原值的规则不能把"清空认证"这条路堵死。
func TestUpdateChannelCanClearAuth(t *testing.T) {
	m := newTestManager(t, config.Channel{
		ID:     "lan",
		Bind:   config.Match{Ifname: "eth0"},
		Listen: "0.0.0.0",
		Port:   29991,
		Auth:   &config.Auth{Username: "u", Password: "p"},
	})

	// 同时把监听改回回环，否则校验会拦下"非回环且无认证"
	err := m.UpdateChannel("lan", config.Channel{
		Bind:   config.Match{Ifname: "eth0"},
		Listen: "127.0.0.1",
		Port:   29991,
	}, true)
	if err != nil {
		t.Fatalf("取消认证不应报错: %v", err)
	}
	if got := m.Config().Channels[0].Auth; got != nil {
		t.Errorf("认证应被清除，得到 %+v", got)
	}
}

// TestUpdateChannelStillRejectsUnauthenticatedLAN 确认放宽只针对"没提 auth"，
// 真的把认证清掉又要监听 0.0.0.0 时仍然必须被拦住 ——
// 那个端口对整个局域网可见。
func TestUpdateChannelStillRejectsUnauthenticatedLAN(t *testing.T) {
	m := newTestManager(t, config.Channel{
		ID:     "lan",
		Bind:   config.Match{Ifname: "eth0"},
		Listen: "0.0.0.0",
		Port:   29991,
		Auth:   &config.Auth{Username: "u", Password: "p"},
	})

	err := m.UpdateChannel("lan", config.Channel{
		Bind:   config.Match{Ifname: "eth0"},
		Listen: "0.0.0.0",
		Port:   29991,
	}, true) // 显式清空认证
	if err == nil {
		t.Fatal("非回环监听且清空认证时应当报错")
	}

	// 控制面要能认出"这次根本没保存"，否则界面会显示
	// 「已保存但启动失败：…必须配置 auth」—— 前半句是假的。
	if !IsNotSaved(err) {
		t.Errorf("校验失败应被标记为未保存: %v", err)
	}

	// 校验失败不能留下改了一半的状态
	if got := m.Config().Channels[0].Auth; got == nil || got.Username != "u" {
		t.Errorf("校验失败后原配置应保持不变，得到 %+v", got)
	}
}
