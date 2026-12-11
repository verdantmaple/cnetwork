package channel

import (
	"fmt"
	"net"
	"testing"
	"time"

	"cnetwork/internal/config"
	"cnetwork/internal/netif"
)

// 使用真实代理监听器和可控的网卡快照，避免测试修改宿主机路由。
func hotplugManager(t *testing.T) (*Manager, *netif.Interface, *[]netif.Interface) {
	t.Helper()
	cc := config.Channel{ID: "usb", Bind: config.Match{Ifname: "USB tether"}, Listen: "127.0.0.1", Route: "never"}
	m := New(config.Config{Channels: []config.Channel{cc}}, nil, "")
	it := &netif.Interface{Name: "USB tether", Index: 7, Up: true, IPv4: []string{"192.168.42.2/24"}, DNS: []string{"192.168.42.1"}, Gateway: "192.168.42.1"}
	list := []netif.Interface{*it}
	m.listIfaces = func() ([]netif.Interface, error) { return list, nil }
	m.checkRoute = func(string, string) error { return nil }
	t.Cleanup(m.StopAll)
	return m, it, &list
}

func TestHotplugRecreatesProxyAndStopsOldConnections(t *testing.T) {
	m, it, list := hotplugManager(t)
	if err := m.Start("usb"); err != nil {
		t.Fatal(err)
	}
	ch := m.channels["usb"]
	original := ch.server
	c, err := net.DialTimeout("tcp", original.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// USB 断开后即使网卡记录仍然存在，也不能继续显示运行中。
	it.Up = false
	*list = []netif.Interface{*it}
	m.refreshIfaces()
	if ch.status != StatusUnavailable || ch.server != nil || original.Addr() != "" {
		t.Fatalf("断开后未停用旧通道: status=%s server=%v", ch.status, ch.server)
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("旧连接没有关闭")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("旧连接仍然阻塞")
	}

	// 重新共享 USB 后 Windows 可能分配新接口索引和 DNS，并取得 IPv6。
	it.Up, it.Index = true, 19
	it.DNS = []string{"192.168.43.1"}
	it.IPv4 = []string{"192.168.43.2/24"}
	it.IPv6 = []string{"2001:db8::2/64"}
	it.Gateway = "192.168.43.1"
	*list = []netif.Interface{*it}
	m.refreshIfaces()
	if ch.status != StatusRunning || ch.server == nil || ch.server == original {
		t.Fatalf("恢复后未重建服务: %s %s", ch.status, ch.errMsg)
	}
	if d := ch.server.Dialer; d.Index != 19 || d.Iface != it.Name || !d.HasIPv6 {
		t.Fatalf("仍使用旧拨号器: %+v", d)
	}
	if ch.iface.DNS[0] != "192.168.43.1" {
		t.Fatal("DNS 快照没有更新")
	}

	// 只更新流量计数器不应断开正常请求。
	recovered := ch.server
	it.RxBytes += 1024
	*list = []netif.Interface{*it}
	m.refreshIfaces()
	if ch.server != recovered {
		t.Fatal("流量采样导致通道被无故重启")
	}

	// 没观察到 down 也要检测索引变化，不能只依赖状态从 unavailable 恢复。
	it.Index++
	*list = []netif.Interface{*it}
	m.refreshIfaces()
	if ch.server == recovered || ch.server.Dialer.Index != it.Index || recovered.Addr() != "" {
		t.Fatal("运行中索引变化没有替换旧服务")
	}
}

func TestHotplugFailedRecoveryIsRetriedAndManualStopIsRespected(t *testing.T) {
	m, it, list := hotplugManager(t)
	if err := m.Start("usb"); err != nil {
		t.Fatal(err)
	}
	*list = nil
	m.refreshIfaces()
	it.DNS = nil
	*list = []netif.Interface{*it}
	m.refreshIfaces()
	ch := m.channels["usb"]
	if ch.status != StatusError || ch.server != nil || ch.errMsg == "" {
		t.Fatal("DNS 尚未下发时被误报为运行中")
	}
	it.DNS = []string{"192.168.42.1"}
	*list = []netif.Interface{*it}
	m.refreshIfaces()
	if ch.status != StatusRunning || ch.server == nil {
		t.Fatalf("DHCP 完成后没有恢复: %s", ch.errMsg)
	}
	if err := m.Stop("usb"); err != nil {
		t.Fatal(err)
	}
	m.refreshIfaces()
	if ch.status != StatusStopped || ch.server != nil {
		t.Fatal("手动停用的通道被自动重新启动")
	}
}

func TestHotplugDNSChangeRebuildsUnlessOverridden(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprint(override), func(t *testing.T) {
			m, it, list := hotplugManager(t)
			ch := m.channels["usb"]
			if override {
				ch.cfg.DNS = []string{"1.1.1.1"}
			}
			if err := m.Start("usb"); err != nil {
				t.Fatal(err)
			}
			before := ch.server
			it.DNS = []string{"192.168.42.254"}
			*list = []netif.Interface{*it}
			m.refreshIfaces()
			if (ch.server == before) != override {
				t.Fatalf("DNS 变更处理不正确，显式 DNS=%v", override)
			}
		})
	}
}

func TestStartMissingInterfaceRemainsUnavailableAndRecovers(t *testing.T) {
	m, it, list := hotplugManager(t)
	*list = nil
	if err := m.Start("usb"); err == nil || m.channels["usb"].status != StatusUnavailable {
		t.Fatal("启动时网卡缺失状态不正确")
	}
	*list = []netif.Interface{*it}
	m.refreshIfaces()
	if m.channels["usb"].status != StatusRunning {
		t.Fatal("启动失败后没有自动恢复")
	}
}

func TestMatchIfaceNeverFallsBackToReusedName(t *testing.T) {
	other := netif.Interface{Name: "usb0", MAC: "aa:bb:cc:dd:ee:ff", Up: true, Index: 3, IPv4: []string{"192.168.1.2/24"}}
	for _, match := range []config.Match{
		{USB: "1234:5678", Ifname: "usb0"},
		{MAC: "11:22:33:44:55:66", Ifname: "usb0"},
	} {
		if _, err := matchIface(match, []netif.Interface{other}); err == nil {
			t.Fatalf("设备缺失时错误回退到名称: %+v", match)
		}
	}
}
