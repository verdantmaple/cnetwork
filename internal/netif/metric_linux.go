//go:build linux

package netif

import "fmt"

// Linux 上不提供调整跃点数的功能。
//
// 不是做不到，是这个平台有更彻底的办法：NetworkManager 的
// `ipv4.never-default yes` 直接让该连接不产生默认路由，
// 重连、DHCP 续约都不会复活它 —— 比调高跃点数干净得多，
// 而且是持久化配置，不会因为重启丢失。
//
//	nmcli connection modify <连接名> ipv4.never-default yes ipv6.never-default yes
//	nmcli connection up <连接名>
//
// 这也正是本项目在 Linux 上需要建独立路由表的原因：网卡没有默认路由后，
// 光靠 SO_BINDTODEVICE 出不了网（见 DESIGN.md §6.1）。
// Windows 那边不具备等价机制，才需要 SetMetric 这个折中手段。

// SupportsMetric 表示本平台能否调整接口跃点数。
const SupportsMetric = false

// MetricDeprioritized 在本平台无意义，仅为跨平台编译保留。
const MetricDeprioritized = 0

// SetMetric 在 Linux 上直接返回错误，并给出该平台真正该用的做法。
func SetMetric(index int, metric int) error {
	return fmt.Errorf("Linux 上请用 NetworkManager 的 never-default 而非调整跃点数：" +
		"nmcli connection modify <连接名> ipv4.never-default yes")
}
