//go:build windows

package proxy

import (
	"encoding/binary"
	"fmt"
	"syscall"
)

// IP_UNICAST_IF 的 optname。x/sys/windows 没有定义，值取自 Winsock 头文件。
//
// IPv4 与 IPv6 层的 optname 都是 31，但**字节序要求不同**：
// IPv4 要求接口索引以网络字节序（大端）传入，IPv6 则是主机字节序。
// 搞反了不会报错，只会静默地绑不上 —— 这是最难排查的一类问题。
const (
	ipUnicastIf   = 31
	ipv6UnicastIf = 31
)

// bindToDevice 返回一个把 socket 绑定到指定网卡的 Control 函数。
//
// Windows 用 IP_UNICAST_IF，按**接口索引**绑定，iface 名称参数用不上。
//
// 与 Linux 的 SO_BINDTODEVICE 有语义差别：后者强制包从该设备发出，
// 前者影响的是路由选择时的出接口，依赖该接口自身有到目标的路由。
// Windows 上每张有网关的网卡都自带默认路由（仅 metric 不同），
// 因此不需要像 Linux 那样为 never-default 的网卡建独立路由表。
//
// 实测确认（2026-08-13）：该机制能绕过 Clash/Mihomo TUN 接管的默认路由 ——
// 默认路由走 TUN 出日本时，绑定物理网卡仍能拿到本地 ISP 的真实出口 IP。
// 这说明此类 TUN 走路由表而非 WFP 内核过滤。
//
// 另外不需要管理员权限：setsockopt 是普通调用，不涉及提权。
func bindToDevice(_ string, index int) func(network, address string, c syscall.RawConn) error {
	if index <= 0 {
		return nil
	}

	// IPv4 需网络字节序：按大端写入再按主机序读回，
	// 得到的整数传给 setsockopt 才是内核期望的布局。
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(index))
	beIdx := int(binary.LittleEndian.Uint32(b[:]))

	return func(network, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			h := syscall.Handle(fd)
			switch network {
			case "tcp6", "udp6":
				serr = syscall.SetsockoptInt(h, syscall.IPPROTO_IPV6, ipv6UnicastIf, index)
			default:
				serr = syscall.SetsockoptInt(h, syscall.IPPROTO_IP, ipUnicastIf, beIdx)
			}
		}); err != nil {
			return err
		}
		if serr != nil {
			return fmt.Errorf("绑定网卡索引 %d 失败: %w", index, serr)
		}
		return nil
	}
}
