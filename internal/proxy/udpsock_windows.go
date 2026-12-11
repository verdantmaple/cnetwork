//go:build windows

package proxy

import (
	"fmt"
	"net"
	"syscall"
	"unsafe"
)

// SIO_UDP_CONNRESET 的 ioctl 控制码，取自 Winsock 头文件 mswsock.h：
//
//	_WSAIOW(IOC_VENDOR, 12) = IOC_IN | IOC_VENDOR | 12
//	                        = 0x80000000 | 0x18000000 | 12
//	                        = 0x9800000C
//
// x/sys/windows 和 syscall 都没有定义它，只能手写常量。
const sioUDPConnReset = 0x9800000C

// fixUDPConnReset 关闭 Windows 特有的 UDP "连接重置"上报行为。
//
// 为什么必须做这件事：
//
// Windows 上，一个 UDP socket 往某个目标发包后，如果对端回了
// ICMP Port Unreachable（端口不可达），内核会把这件事记在 socket 上，
// 让**下一次** ReadFrom 返回 WSAECONNRESET（错误码 10054），
// 而不是继续等待其它目标的回包。
//
// 这对 UDP 转发是致命的：本服务的一个出口 socket 同时服务多个目标，
// 只要其中任意一个目标不可达（QUIC 探测被拒、游戏服务器关了、
// DNS 服务器换端口），整个读循环就会带着一个错误退出，
// 于是**其它本来正常的目标也一起断掉**。
//
// 症状是"UDP 用着用着突然全断，重连又好"，且日志里只有一条
// 语焉不详的 connection reset —— 属于最难排查的一类问题。
//
// 把标志设为 0 后，ICMP 不可达被静默忽略，读循环不再被打断。
// 这也正是 UDP 该有的语义：发出去的包本来就不保证送达。
//
// Linux 上没有这个行为（对未连接的 socket 不上报 ICMP 错误），
// 所以对应的 Linux 实现是空的。
//
// 失败时返回错误而不是忽略：设不上就说明这个 socket 的行为不可预期，
// 与其带着隐患跑，不如让通道启动时就暴露出来。
func fixUDPConnReset(c *net.UDPConn) error {
	rc, err := c.SyscallConn()
	if err != nil {
		return fmt.Errorf("获取 UDP socket 句柄: %w", err)
	}

	var ioctlErr error
	ctrlErr := rc.Control(func(fd uintptr) {
		// 0 = 不上报 CONNRESET，1 = 上报（Windows 默认）。
		flag := uint32(0)
		var bytesReturned uint32
		ioctlErr = syscall.WSAIoctl(
			syscall.Handle(fd),
			sioUDPConnReset,
			(*byte)(unsafe.Pointer(&flag)),
			uint32(unsafe.Sizeof(flag)),
			nil,
			0,
			&bytesReturned,
			nil,
			0,
		)
	})
	if ctrlErr != nil {
		return fmt.Errorf("访问 UDP socket 句柄: %w", ctrlErr)
	}
	if ioctlErr != nil {
		return fmt.Errorf("关闭 SIO_UDP_CONNRESET: %w", ioctlErr)
	}
	return nil
}
