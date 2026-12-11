// Package route 管理通道出口所需的路由。
//
// 两个平台的需求完全不同：
//
//   - Linux：SO_BINDTODEVICE 只限制包从哪张网卡发出，不改变路由查找结果。
//     配置了 never-default 的网卡没有默认路由，内核会把公网目标当同链路直连去 ARP，
//     必然失败。因此必须为每张网卡建独立路由表 + oif 规则，且需要 CAP_NET_ADMIN。
//
//   - Windows：每张有网关的网卡都自带默认路由（仅 metric 不同），
//     IP_UNICAST_IF 绑定后直接可用，无需建表也无需提权。
//     实测确认于 2026-08-13，见 DESIGN.md。
//
// 因此本包在 Linux 上是完整实现，在 Windows 上基本是空操作。
package route

// Entry 描述一条为通道建立的路由规则。
// Windows 上不需要建表，因此该结构在那里始终为空。
type Entry struct {
	Iface    string `json:"iface"`
	Table    int    `json:"table"`
	Priority int    `json:"priority"`
	Gateway  string `json:"gateway"`
}
