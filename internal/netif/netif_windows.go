//go:build windows

// netif 的 Windows 实现。
//
// 相比 Linux 需要起 nmcli 子进程解析 DHCP 选项、再从 sysfs 读设备信息，
// Windows 一次 GetAdaptersAddresses 就能拿到接口索引、IP、网关和 DNS，
// 实现反而更简单。
//
// 实测确认（2026-08-13）：Windows 上每张有网关的网卡自带默认路由（仅 metric 不同），
// 因此绑定出口不需要像 Linux 那样建独立路由表，也不需要管理员权限。
package netif

import (
	"fmt"
	"net"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// GetAdaptersAddresses 标志位，x/sys/windows 未全部定义，取自 iptypes.h。
const (
	gaaFlagSkipMulticast   = 0x0004
	gaaFlagIncludeGateways = 0x0080
)

// List 枚举所有网卡并填充完整信息。
func List() ([]Interface, error) {
	const flags = gaaFlagIncludeGateways | gaaFlagSkipMulticast

	size := uint32(15000)
	var buf []byte
	var lastErr error
	for range 4 {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])), &size)
		if err == nil {
			lastErr = nil
			break
		}
		lastErr = err
		if err != windows.ERROR_BUFFER_OVERFLOW {
			return nil, fmt.Errorf("枚举网卡: %w", err)
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("枚举网卡: %w", lastErr)
	}

	defaultIdx := defaultRouteIndex()

	var out []Interface
	for p := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); p != nil; p = p.Next {
		idx := p.IfIndex
		if idx == 0 {
			idx = p.Ipv6IfIndex
		}

		it := Interface{
			Name:        windows.UTF16PtrToString(p.FriendlyName),
			Index:       int(idx),
			Description: windows.UTF16PtrToString(p.Description),
			Up:          p.OperStatus == windows.IfOperStatusUp,
			MAC:         macOf(p),
			// GetAdaptersAddresses 顺带就给了跃点数，不必再查一次接口表。
			Metric: int(p.Ipv4Metric),
		}
		if p.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			it.Flags = "LOOPBACK"
		}

		for u := p.FirstUnicastAddress; u != nil; u = u.Next {
			ip := sockaddrIP(u.Address)
			if ip == nil {
				continue
			}
			if v4 := ip.To4(); v4 != nil {
				it.IPv4 = append(it.IPv4, v4.String())
				continue
			}
			// link-local 对出口判断没有意义。这个区分很关键：
			// 网卡有无可用 IPv6 决定了要不要丢弃 DNS 返回的 AAAA 记录。
			if !ip.IsLinkLocalUnicast() {
				it.IPv6 = append(it.IPv6, ip.String())
			}
		}

		// 网关和 DNS 必须按地址族分开取。实测中 IPv6 link-local 会和
		// IPv4 网关混在同一个链表里，混用会把 fe80:: 当成 IPv4 网关。
		for g := p.FirstGatewayAddress; g != nil; g = g.Next {
			if ip := sockaddrIP(g.Address); ip != nil && ip.To4() != nil {
				it.Gateway = ip.String()
				break
			}
		}
		for d := p.FirstDnsServerAddress; d != nil; d = d.Next {
			if ip := sockaddrIP(d.Address); ip != nil && ip.To4() != nil {
				it.DNS = append(it.DNS, ip.String())
			}
		}

		it.HasDefaultRoute = int(idx) == defaultIdx
		it.RxBytes, it.TxBytes = counters(idx)
		it.Kind = guessKind(it.IPv4, it.Description)

		out = append(out, it)
	}
	return out, nil
}

// DefaultRoute 返回系统默认路由的网卡名和网关地址，供 UI 顶部状态条显示。
func DefaultRoute() (dev, gw string) {
	idx := defaultRouteIndex()
	if idx == 0 {
		return "", ""
	}
	list, err := List()
	if err != nil {
		return "", ""
	}
	for _, it := range list {
		if it.Index == idx {
			return it.Name, it.Gateway
		}
	}
	return "", ""
}

// defaultRouteIndex 返回持有默认路由的接口索引。
//
// 用 GetBestInterfaceEx 查询到一个公网地址的最佳出接口 —— 这正是
// 未绑定网卡的流量会走的路径，语义上等同于 Linux 的 main 表默认路由。
func defaultRouteIndex() int {
	var sa windows.RawSockaddrInet4
	sa.Family = windows.AF_INET
	sa.Addr = [4]byte{1, 1, 1, 1}

	var idx uint32
	r, _, _ := procGetBestInterfaceEx.Call(
		uintptr(unsafe.Pointer(&sa)),
		uintptr(unsafe.Pointer(&idx)),
	)
	if r != 0 {
		return 0
	}
	return int(idx)
}

var (
	iphlpapi               = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetBestInterfaceEx = iphlpapi.NewProc("GetBestInterfaceEx")
)

// counters 读取网卡级流量计数器。
//
// MIB_IFROW 的 InOctets/OutOctets 是 **uint32，约 4GB 就会回绕**。
// traffic 包的重置检测（新值 < 旧值即视为归零并累加历史值）能顺带处理回绕，
// 只会在回绕点丢失一个采样周期内的量。要完全精确需改用 GetIfEntry2（uint64），
// 但那需要手工声明 MIB_IF_ROW2 结构，收益不抵复杂度。
func counters(idx uint32) (rx, tx uint64) {
	var row windows.MibIfRow
	row.Index = idx
	if err := windows.GetIfEntry(&row); err != nil {
		return 0, 0
	}
	return uint64(row.InOctets), uint64(row.OutOctets)
}

func macOf(p *windows.IpAdapterAddresses) string {
	n := p.PhysicalAddressLength
	if n == 0 || n > uint32(len(p.PhysicalAddress)) {
		return ""
	}
	parts := make([]string, 0, n)
	for i := range n {
		parts = append(parts, fmt.Sprintf("%02x", p.PhysicalAddress[i]))
	}
	return strings.Join(parts, ":")
}

func sockaddrIP(sa windows.SocketAddress) net.IP {
	if sa.Sockaddr == nil {
		return nil
	}
	r, err := sa.Sockaddr.Sockaddr()
	if err != nil {
		return nil
	}
	switch v := r.(type) {
	case *syscall.SockaddrInet4:
		return net.IP(v.Addr[:])
	case *syscall.SockaddrInet6:
		return net.IP(v.Addr[:])
	}
	return nil
}

// InvalidateCache 在 Windows 上是空操作：GetAdaptersAddresses 本身很快
// （实测远低于 Linux 上起 nmcli 子进程的开销），不需要缓存层。
func InvalidateCache() {}
