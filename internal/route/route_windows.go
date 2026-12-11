//go:build windows

// route 的 Windows 实现：全部是空操作。
//
// 这不是"尚未实现"，而是这个平台确实不需要。
//
// Linux 上必须建独立路由表，是因为 SO_BINDTODEVICE 只限制包从哪张网卡发出、
// 不改变路由查找结果；配置了 never-default 的网卡没有默认路由，
// 内核会把公网目标当同链路直连去 ARP，必然失败。
//
// Windows 上每张有网关的网卡都自带默认路由（仅 metric 不同），
// IP_UNICAST_IF 绑定后直接可用。实测确认于 2026-08-13：
// 默认路由走 Clash TUN 出日本时，绑定物理网卡仍能拿到本地 ISP 的真实出口。
//
// 连带的好处是 Windows 版不需要管理员权限 —— 路由表操作是唯一需要提权的部分。
//
// "网卡是否可用作出口"的校验放在 channel 层做（那里本来就持有 netif.Interface），
// 不必在这里重复一遍网卡枚举。
package route

// Ensure 不做任何事，返回一个仅含标识信息的 Entry。
// 保留 gateway 参数是为了与 Linux 版签名一致，调用方无需关心平台差异。
func Ensure(iface, gateway string) (Entry, error) {
	return Entry{Iface: iface, Gateway: gateway}, nil
}

// Remove 无需清理。
func Remove(iface string) error { return nil }

// List 始终为空 —— 本程序不在 Windows 上建立任何路由规则。
func List() ([]Entry, error) { return nil, nil }

// Cleanup 无事可做。
func Cleanup() (int, error) { return 0, nil }

// Check 直接通过。绑定能否出网由上层的出口探测实际验证，
// 比在这里猜测路由状态更可靠。
func Check(iface, target string) error { return nil }

// RequiresTable 表示本平台是否需要为无默认路由的网卡建立独立路由表。
//
// Windows 上不需要：每张有网关的网卡自带默认路由，IP_UNICAST_IF 绑定即可出网。
// 界面据此决定要不要显示"需建独立路由表"提示 —— 在这个平台上显示它是误导。
const RequiresTable = false
