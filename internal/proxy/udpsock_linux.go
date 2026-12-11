//go:build linux

package proxy

import "net"

// fixUDPConnReset 在 Linux 上无事可做。
//
// 这个函数存在的唯一原因是 Windows：那里 UDP socket 收到 ICMP 端口不可达后，
// 下一次读会返回 WSAECONNRESET，把整个转发循环打断。
// 详见 udpsock_windows.go 里的说明。
//
// Linux 对未连接的 UDP socket 不上报 ICMP 错误（需要显式开启 IP_RECVERR
// 才会收到），行为正是我们想要的，因此直接返回 nil。
// 不要因为"这里是空的"就把调用点删掉 —— 调用点是给 Windows 用的。
func fixUDPConnReset(_ *net.UDPConn) error { return nil }
