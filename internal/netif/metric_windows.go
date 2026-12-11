//go:build windows

package netif

// 调整网卡的路由跃点数（InterfaceMetric）。
//
// 用途：手机 USB 共享一插上，Windows 就会给它一条默认路由。虽然平时
// 有线网卡的 metric 更小、流量不会走手机，但这个保障是脆弱的 ——
// 有线网一断，手机网卡就成了唯一有默认路由的，Chrome、Windows Update
// 这些程序会立刻开始烧手机流量。
//
// 把手机网卡的 metric 调到很高，普通流量就不会落到它上面。
// cnetwork 自己的通道不受影响：它用 IP_UNICAST_IF 显式指定出接口，
// 不参与 metric 竞争。
//
// **这不是绝对保障** —— 有线网彻底断开时，系统仍会退而选择手机网卡
// （那是唯一能用的）。要绝对隔离得删掉它的默认路由，但那样
// IP_UNICAST_IF 绑定还能不能出网尚未验证，见 ROADMAP.md。
//
// 为什么用 netsh 而不是 SetIpInterfaceEntry：后者要填 MIB_IPINTERFACE_ROW，
// 那是个五十多个字段的结构体，x/sys/windows 没有封装，手写出错风险高，
// 且必须先 Get 再改再 Set。netsh 是一条命令的事，行为明确，
// 用户也能自己在命令行复现和撤销。
//
// 权限：需要管理员。非管理员运行时 netsh 会返回非零退出码。

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// SupportsMetric 表示本平台能否调整接口跃点数。
const SupportsMetric = true

// MetricDeprioritized 是「不要用这张网卡做默认出口」时设置的跃点数。
//
// Windows 的接口跃点数上限是 9999。取这个最大值，确保任何自动计算出来的
// 跃点（有线网通常是 5~35）都比它小。
const MetricDeprioritized = 9999

// SetMetric 设置指定接口的 IPv4 跃点数。
//
// metric 传 0 表示恢复为「自动跃点」，由系统按链路速度计算。
// 需要管理员权限，失败时返回的错误里带上 netsh 的输出。
func SetMetric(index int, metric int) error {
	if index <= 0 {
		return fmt.Errorf("接口索引无效: %d", index)
	}

	arg := "metric=automatic"
	if metric > 0 {
		if metric > 9999 {
			return fmt.Errorf("跃点数 %d 超出范围（最大 9999）", metric)
		}
		arg = "metric=" + strconv.Itoa(metric)
	}

	// 用接口索引而不是名字：中文 Windows 上网卡名是「以太网 4」这类
	// 带空格的中文，作为命令行参数要处理引号和编码，索引没有这些问题。
	cmd := exec.Command("netsh", "interface", "ipv4", "set", "interface",
		strconv.Itoa(index), arg)
	// 不要弹出控制台窗口 —— GUI 是 windowsgui 子系统，
	// 子进程带窗口的话会闪一下黑框。
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		// netsh 的输出是本地化的，不解析内容，只把原文带给用户 ——
		// 最常见的失败就是没有管理员权限。
		return fmt.Errorf("设置跃点数失败（需要管理员权限）: %s", msg)
	}
	return nil
}
