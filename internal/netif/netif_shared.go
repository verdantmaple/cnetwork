// Package netif 负责网卡发现：枚举接口、识别设备、获取网关与 DNS、
// 读取流量计数器，以及判断系统默认路由落在哪张网卡上。
//
// List 与 DefaultRoute 是平台相关的，实现分别在 netif_linux.go 和
// netif_windows.go；本文件只放两边共用的类型和逻辑。
package netif

import (
	"fmt"
	"strings"
)

// Interface 描述一张网卡的完整状态。
type Interface struct {
	Name string `json:"name"`
	// Index 是内核分配的接口索引。Windows 绑定出口靠它（IP_UNICAST_IF），
	// Linux 侧则用 Name（SO_BINDTODEVICE），两边都填上以便上层统一处理。
	Index int    `json:"index"`
	MAC   string `json:"mac"`
	Up    bool   `json:"up"`
	Flags string `json:"flags"`

	IPv4 []string `json:"ipv4"`
	IPv6 []string `json:"ipv6"` // 仅全局地址，link-local 不计入

	// USB 为 "vid:pid" 形式（如 "1234:5678"），非 USB 设备或无法获取时为空。
	//
	// Linux 上这是识别移动设备的稳定主键 —— Android RNDIS 的 MAC 是随机的，
	// 每次插拔都会变，接口名 enx<mac> 也跟着变。
	// Windows 拿不到 vid:pid，改用 Kind 字段（网段+描述推断）。
	USB    string `json:"usb"`
	Driver string `json:"driver"`

	// Description 是设备描述，Windows 上用于辨认网卡型号，Linux 上通常为空。
	Description string `json:"description,omitempty"`
	// Kind 是推断出的设备性质，如 "Android USB 共享"，可能为空。
	Kind string `json:"kind,omitempty"`

	Gateway string   `json:"gateway"`
	DNS     []string `json:"dns"`

	// HasDefaultRoute 表示该网卡持有系统默认路由。
	HasDefaultRoute bool `json:"hasDefaultRoute"`

	// Metric 是接口的路由跃点数（Windows 上叫 InterfaceMetric）。
	//
	// 多张网卡都有默认路由时，系统选 metric 最小的那张。把限流量网卡的
	// metric 调高，就能让普通程序的流量不落到它上面 —— 这是在不删除
	// 默认路由的前提下，防止手机流量被误用的主要手段。
	//
	// 0 表示未知或本平台未采集。
	Metric int `json:"metric,omitempty"`

	RxBytes uint64 `json:"rxBytes"`
	TxBytes uint64 `json:"txBytes"`
}

// IsLoopback 判断是否回环接口。回环无法出公网，不适合作为通道出口。
func (i Interface) IsLoopback() bool {
	return i.Name == "lo" || strings.HasPrefix(i.Flags, "LOOPBACK") ||
		strings.Contains(strings.ToLower(i.Description), "loopback")
}

// Usable 判断该网卡是否可作为通道出口：已启用、有 IPv4 地址、非回环。
//
// 注意"可作为出口"不等于"能出公网"：Linux 上还需要一条默认路由，
// 那由 route 包通过独立路由表提供；Windows 上网卡自带默认路由，无需额外处理。
func (i Interface) Usable() bool {
	return i.Up && len(i.IPv4) > 0 && !i.IsLoopback()
}

// Get 返回指定网卡的信息。
func Get(name string) (Interface, error) {
	list, err := List()
	if err != nil {
		return Interface{}, err
	}
	for _, i := range list {
		if i.Name == name {
			return i, nil
		}
	}
	return Interface{}, fmt.Errorf("网卡 %s 不存在", name)
}

// FindByUSB 按 USB vid:pid 查找网卡。
// 仅 Linux 有效，Windows 上 USB 字段始终为空。
func FindByUSB(vidpid string) (Interface, error) {
	want := strings.ToLower(vidpid)
	list, err := List()
	if err != nil {
		return Interface{}, err
	}
	for _, i := range list {
		if i.USB != "" && strings.ToLower(i.USB) == want {
			return i, nil
		}
	}
	return Interface{}, fmt.Errorf("未找到 USB 设备 %s", vidpid)
}

// guessKind 依据网段推断设备性质。
//
// USB 网络共享的网段是各家固定的，这在 Windows 上是识别移动设备的主要手段
// （拿不到 USB vid:pid），Linux 上作为补充信息。
func guessKind(ipv4 []string, desc string) string {
	for _, s := range ipv4 {
		p := strings.Split(s, "/")[0]
		switch {
		case strings.HasPrefix(p, "192.168.42."):
			return "Android USB 共享"
		case strings.HasPrefix(p, "172.20.10."):
			return "iPhone USB 共享"
		case strings.HasPrefix(p, "192.168.43."):
			return "Android 热点"
		}
	}
	d := strings.ToLower(desc)
	switch {
	case strings.Contains(d, "ndis"):
		return "USB 共享设备"
	case strings.Contains(d, "tunnel"), strings.Contains(d, "wintun"),
		strings.Contains(d, "tap-windows"):
		return "虚拟隧道"
	}
	return ""
}
