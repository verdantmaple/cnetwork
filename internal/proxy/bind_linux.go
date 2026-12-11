//go:build linux

package proxy

import (
	"errors"
	"fmt"
	"syscall"
)

// bindToDevice 返回一个把 socket 绑定到指定网卡的 Control 函数。
//
// Linux 用 SO_BINDTODEVICE，按**网卡名**绑定，index 参数用不上。
//
// 需要 CAP_NET_RAW（实测 Linux 7.0 上无需该权限，但不能假设所有内核都如此）。
// 权限不足时必须让连接失败，而不是悄悄走默认网卡 —— 静默走错出口正是本工具要防的事。
func bindToDevice(iface string, _ int) func(network, address string, c syscall.RawConn) error {
	if iface == "" {
		return nil
	}
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, iface)
		}); err != nil {
			return err
		}
		if serr != nil {
			if errors.Is(serr, syscall.EPERM) {
				return fmt.Errorf("绑定网卡 %s 失败: 缺少 CAP_NET_RAW 权限 "+
					"(执行 setcap cap_net_admin,cap_net_raw+ep <二进制> 后重试)", iface)
			}
			return fmt.Errorf("绑定网卡 %s 失败: %w", iface, serr)
		}
		return nil
	}
}
