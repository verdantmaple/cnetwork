//go:build linux

// route 的 Linux 实现：为每张网卡建立独立路由表。
//
// 为什么需要它：SO_BINDTODEVICE 只限制包从哪张网卡发出，
// **不改变路由查找的结果**。如果该网卡在路由表里没有默认路由
// （配置了 never-default 的网卡就是这样），内核会把公网目标当作
// 同链路直连去 ARP，必然失败，报 "No route to host"。
//
// 解法是给每张网卡一张独立路由表，用 oif 规则命中，等价于：
//
//	ip route replace default via <网关> dev <网卡> table <N>
//	ip rule add oif <网卡> lookup <N> priority <P>
//
// oif 规则只匹配显式绑定了该网卡的连接。未绑定的流量出接口由 main 表决定，
// 走不到这条规则，所以**对系统默认路由零影响**。见 DESIGN.md §6.1。
//
// 实现用 netlink 直接下发而不是 exec ip 命令 —— 这不是性能考量：
// capability 不会传递给 exec 出来的子进程，setcap 给了 cnetworkd 也没用，
// ip 进程照样拿不到 CAP_NET_ADMIN。必须在本进程内发起系统调用。
package route

import (
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"
)

const (
	// tableBase 是路由表号的起始值。表号 0/253/254/255 为系统保留。
	tableBase = 100
	// priorityBase 是 ip rule 优先级起始值。
	//
	// 必须远离两端：local 表在 0，main 在 32766。取 1000 段既保证
	// 在 main 之前被检查（否则绑定网卡的流量会先命中 main 表走错出口），
	// 又不会干扰 local 表的本地地址处理。
	//
	// 如果系统上跑着 Mihomo/Clash 的 TUN（其 auto-route 规则通常在 9000 段），
	// 1000 段同样排在它前面，绑定流量不会被 TUN 截走。
	priorityBase = 1000
	// maxChannels 限制同时管理的通道数，避免表号无限增长。
	maxChannels = 64
)

// Ensure 为指定网卡建立独立路由表和 oif 规则，幂等。
//
// 即使该网卡已在 main 表持有默认路由也照样建表，这样通道行为与系统配置解耦，
// 用户改动默认路由不会影响已启用的通道。
func Ensure(iface, gateway string) (Entry, error) {
	if iface == "" {
		return Entry{}, errors.New("网卡名为空")
	}
	if gateway == "" {
		return Entry{}, fmt.Errorf("网卡 %s 的网关未知，无法建立路由表；"+
			"请检查 DHCP 是否下发 routers 选项，或手工指定网关", iface)
	}
	gw := net.ParseIP(gateway)
	if gw == nil {
		return Entry{}, fmt.Errorf("网关地址 %q 无法解析", gateway)
	}

	link, err := netlink.LinkByName(iface)
	if err != nil {
		return Entry{}, fmt.Errorf("查找网卡 %s: %w", iface, err)
	}

	// 已存在则复用，保证幂等。
	if e, ok := find(iface); ok {
		if e.Gateway == gateway {
			return e, nil
		}
		// 网关变了（比如手机重新拨号），替换默认路由即可，规则不用动。
		if err := replaceDefault(link, gw, e.Table); err != nil {
			return Entry{}, err
		}
		e.Gateway = gateway
		return e, nil
	}

	slot, err := freeSlot()
	if err != nil {
		return Entry{}, err
	}
	e := Entry{
		Iface:    iface,
		Table:    tableBase + slot,
		Priority: priorityBase + slot,
		Gateway:  gateway,
	}

	if err := replaceDefault(link, gw, e.Table); err != nil {
		return Entry{}, err
	}
	if err := netlink.RuleAdd(ruleFor(e)); err != nil {
		// 规则加失败就把刚建的表清掉，不留半截状态。
		_ = flushTable(e.Table)
		return Entry{}, wrapPerm(fmt.Sprintf("添加 ip rule (oif %s table %d)", e.Iface, e.Table), err)
	}
	return e, nil
}

// Remove 清理指定网卡的路由表和规则，幂等。
func Remove(iface string) error {
	e, ok := find(iface)
	if !ok {
		return nil
	}
	// 先删规则再清表：反过来的话会有一个短暂窗口，
	// 规则指向空表导致流量落到 main 表走错出口。
	if err := netlink.RuleDel(ruleFor(e)); err != nil && !errors.Is(err, syscall.ENOENT) {
		return wrapPerm(fmt.Sprintf("删除 ip rule (priority %d)", e.Priority), err)
	}
	return flushTable(e.Table)
}

// List 返回所有由本程序建立的路由规则。
// 识别方式是 priority 落在本程序的保留区间内。
func List() ([]Entry, error) {
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		return nil, fmt.Errorf("读取 ip rule: %w", err)
	}

	var entries []Entry
	for _, r := range rules {
		if r.Priority < priorityBase || r.Priority >= priorityBase+maxChannels {
			continue
		}
		if r.OifName == "" || r.Table == 0 {
			continue
		}
		entries = append(entries, Entry{
			Iface:    r.OifName,
			Table:    r.Table,
			Priority: r.Priority,
			Gateway:  tableGateway(r.Table),
		})
	}
	return entries, nil
}

// Cleanup 清理所有由本程序建立的规则和表。
// 对应 route cleanup 子命令，用于异常退出后恢复系统状态。
func Cleanup() (int, error) {
	entries, err := List()
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, e := range entries {
		if err := Remove(e.Iface); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		n++
	}
	return n, firstErr
}

// Check 验证内核对目标地址的路由决策是否确实走了指定网卡。
// 用于启用通道后自检，比"能不能连上"更早暴露配置问题。
//
// 这里仍用 ip 命令：它是纯读操作不需要任何权限，
// 而且 `ip route get ... oif` 的输出格式恰好把"当成直连"的情况表达得很清楚。
func Check(iface, target string) error {
	if target == "" {
		target = "1.1.1.1"
	}
	out, err := exec.Command("ip", "route", "get", target, "oif", iface).CombinedOutput()
	if err != nil {
		return fmt.Errorf("路由检查失败: %s", strings.TrimSpace(string(out)))
	}
	line := strings.TrimSpace(string(out))
	// 没有 via 说明内核把目标当成了同链路直连，
	// 这正是缺默认路由时的表现，后续 ARP 会失败。
	if !strings.Contains(line, "via ") {
		return fmt.Errorf("网卡 %s 缺少默认路由，内核将目标视为直连（%s）", iface, line)
	}
	if dev := fieldAfter(line, "dev"); dev != iface {
		return fmt.Errorf("路由未走预期网卡: 期望 %s，实际 %s", iface, dev)
	}
	return nil
}

// ruleFor 构造与 Entry 对应的 netlink 规则。
// 删除时依据 priority + table + oif 匹配，所以构造方式必须和添加时一致。
func ruleFor(e Entry) *netlink.Rule {
	r := netlink.NewRule()
	r.OifName = e.Iface
	r.Table = e.Table
	r.Priority = e.Priority
	r.Family = netlink.FAMILY_V4
	return r
}

// replaceDefault 在指定表中写入默认路由。Dst 为 nil 即表示 0.0.0.0/0。
func replaceDefault(link netlink.Link, gw net.IP, table int) error {
	rt := &netlink.Route{
		LinkIndex: link.Attrs().Index,
		Gw:        gw,
		Table:     table,
		Dst:       nil,
	}
	if err := netlink.RouteReplace(rt); err != nil {
		return wrapPerm(fmt.Sprintf("写入默认路由 (table %d via %s dev %s)",
			table, gw, link.Attrs().Name), err)
	}
	return nil
}

// flushTable 清空指定路由表。
func flushTable(table int) error {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4,
		&netlink.Route{Table: table}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return fmt.Errorf("读取 table %d: %w", table, err)
	}
	for i := range routes {
		if err := netlink.RouteDel(&routes[i]); err != nil && !errors.Is(err, syscall.ESRCH) {
			return wrapPerm(fmt.Sprintf("删除 table %d 中的路由", table), err)
		}
	}
	return nil
}

// find 查找指定网卡已有的规则。
func find(iface string) (Entry, bool) {
	entries, err := List()
	if err != nil {
		return Entry{}, false
	}
	for _, e := range entries {
		if e.Iface == iface {
			return e, true
		}
	}
	return Entry{}, false
}

// freeSlot 分配一个未被占用的表号/优先级槽位。
func freeSlot() (int, error) {
	entries, err := List()
	if err != nil {
		return 0, err
	}
	used := make(map[int]bool, len(entries))
	for _, e := range entries {
		used[e.Priority-priorityBase] = true
	}
	for i := range maxChannels {
		if !used[i] {
			return i, nil
		}
	}
	return 0, fmt.Errorf("路由表槽位已用尽（上限 %d）", maxChannels)
}

// tableGateway 读取指定表中默认路由的网关。
func tableGateway(table int) string {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4,
		&netlink.Route{Table: table}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return ""
	}
	for i := range routes {
		if isDefault(&routes[i]) && routes[i].Gw != nil {
			return routes[i].Gw.String()
		}
	}
	return ""
}

// isDefault 判断是否默认路由。
//
// 不能只判断 Dst == nil：写入时 nil 表示默认路由，但内核读回来的是
// 展开后的 0.0.0.0/0 IPNet，两种表示都要认。
func isDefault(r *netlink.Route) bool {
	if r.Dst == nil {
		return true
	}
	ones, _ := r.Dst.Mask.Size()
	return ones == 0 && r.Dst.IP.IsUnspecified()
}

// wrapPerm 把权限错误翻译成可操作的提示。
//
// 裸的 "operation not permitted" 对使用者毫无帮助，
// 而权限恰恰是这个模块最常见的失败原因。
func wrapPerm(what string, err error) error {
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		return fmt.Errorf("%s: 权限不足，需要 CAP_NET_ADMIN\n"+
			"  执行一次: sudo setcap cap_net_admin,cap_net_raw+ep <cnetworkd 路径>\n"+
			"  注意每次重新编译都会丢失 capability，需要重新设置", what)
	}
	return fmt.Errorf("%s: %w", what, err)
}

func fieldAfter(s, key string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		if f == key && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

// RequiresTable 表示本平台是否需要为无默认路由的网卡建立独立路由表。
//
// Linux 上必须建：SO_BINDTODEVICE 不改变路由查找结果，
// 没有默认路由时内核会把公网目标当同链路直连去 ARP。
const RequiresTable = true
