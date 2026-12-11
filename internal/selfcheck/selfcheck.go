// Package selfcheck 回答一个问题：现在这套东西是不是正常工作的。
//
// 界面打开时自动跑一遍（系统重启后尤其需要），CLI 的 doctor 命令用同一套逻辑 ——
// 两处结论必须一致，否则"命令行说没问题、界面说有问题"会让人无从判断。
//
// 每项检查都带一条可操作的提示。只报告"失败"而不说该怎么办是没用的，
// 尤其 daemon 开机自启后在后台无窗口运行，出问题时看不到任何输出。
package selfcheck

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"cnetwork/internal/channel"
	"cnetwork/internal/config"
	"cnetwork/internal/netif"
	"cnetwork/internal/probe"
	"cnetwork/internal/proxy"
	"cnetwork/internal/route"
)

// Status 是单项检查的结论。
type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

// Item 是一项检查结果。
type Item struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

// Report 是完整的自检结果。
type Report struct {
	Items   []Item    `json:"items"`
	Fails   int       `json:"fails"`
	Warns   int       `json:"warns"`
	OK      bool      `json:"ok"` // 没有 fail 即为 true，warn 不算失败
	Summary string    `json:"summary"`
	At      time.Time `json:"at"`
}

func (r *Report) add(it Item) {
	r.Items = append(r.Items, it)
	switch it.Status {
	case StatusFail:
		r.Fails++
	case StatusWarn:
		r.Warns++
	}
}

// Options 控制检查范围。
type Options struct {
	ConfigPath string
	SocketPath string
	// Deep 会对运行中的通道做真实出口探测。
	// 默认关闭：那会产生真实流量，而限流量网卡上每一次探测都算进套餐。
	Deep bool
}

// Run 依据当前运行状态执行自检。
//
// mgr 为 nil 时（CLI 场景，daemon 可能没在跑）只做静态检查；
// 传入时会一并核对通道的实际运行状态与配置是否相符 ——
// 这正是"系统重启后配置有没有成功加载并启动"要回答的问题。
func Run(cfg config.Config, mgr *channel.Manager, opt Options) *Report {
	rep := &Report{At: time.Now()}

	ifaces, ifErr := netif.List()
	checkInterfaces(rep, cfg, ifaces, ifErr)
	checkDaemon(rep, mgr, opt)
	checkChannels(rep, cfg, mgr, ifaces, opt)

	rep.OK = rep.Fails == 0
	switch {
	case rep.Fails > 0:
		rep.Summary = fmt.Sprintf("%d 项异常，%d 项提醒", rep.Fails, rep.Warns)
	case rep.Warns > 0:
		rep.Summary = fmt.Sprintf("运行正常，%d 项提醒", rep.Warns)
	default:
		rep.Summary = "全部正常"
	}
	return rep
}

func checkInterfaces(rep *Report, cfg config.Config, ifaces []netif.Interface, err error) {
	if err != nil {
		rep.add(Item{Name: "网卡枚举", Status: StatusFail, Detail: err.Error()})
		return
	}

	usable := 0
	for _, it := range ifaces {
		if it.Usable() {
			usable++
		}
	}
	st := StatusOK
	hint := ""
	if usable == 0 {
		st, hint = StatusWarn, "没有可用出口，检查网卡是否启用、是否分配到 IPv4"
	}
	rep.add(Item{Name: "网卡", Status: st,
		Detail: fmt.Sprintf("%d 张，%d 张可作为出口", len(ifaces), usable), Hint: hint})

	dev, gw := netif.DefaultRoute()
	if dev == "" {
		rep.add(Item{Name: "默认路由", Status: StatusWarn, Detail: "无",
			Hint: "未绑定网卡的程序将无法联网"})
		return
	}

	// 默认路由落在限流量网卡上时，未绑定的程序都在烧套餐 ——
	// 这是本工具最想让人看见的一件事，见 DESIGN.md §6.7。
	metered := false
	for _, it := range ifaces {
		if it.Name != dev {
			continue
		}
		if lb, ok := cfg.LabelFor(it.USB, it.MAC, it.Name); ok {
			metered = lb.Kind == config.KindMetered
		}
	}
	d := dev
	if gw != "" {
		d += " via " + gw
	}
	if metered {
		rep.add(Item{Name: "默认路由", Status: StatusWarn, Detail: d,
			Hint: "默认路由在限流量网卡上，未绑定的程序（含 Clash 连接上游订阅节点、订阅更新）都在消耗它"})
		return
	}
	rep.add(Item{Name: "默认路由", Status: StatusOK, Detail: d})
}

func checkDaemon(rep *Report, mgr *channel.Manager, opt Options) {
	if mgr != nil {
		rep.add(Item{Name: "服务进程", Status: StatusOK, Detail: "运行中"})
		return
	}
	// CLI 场景：daemon 可能没跑，用能否连上控制面判断
	if c, err := net.DialTimeout("unix", opt.SocketPath, 800*time.Millisecond); err == nil {
		_ = c.Close()
		rep.add(Item{Name: "服务进程", Status: StatusOK, Detail: "运行中 · " + opt.SocketPath})
		return
	}
	if _, err := os.Stat(opt.SocketPath); err == nil {
		rep.add(Item{Name: "服务进程", Status: StatusWarn,
			Detail: "socket 文件存在但连不上",
			Hint:   "上次异常退出的残留，下次启动会自动清理"})
		return
	}
	rep.add(Item{Name: "服务进程", Status: StatusWarn, Detail: "未运行",
		Hint: "打开界面会自动拉起，或手动执行 cnetworkd run"})
}

func checkChannels(rep *Report, cfg config.Config, mgr *channel.Manager,
	ifaces []netif.Interface, opt Options) {

	if len(cfg.Channels) == 0 {
		rep.add(Item{Name: "通道", Status: StatusWarn, Detail: "尚未配置任何通道",
			Hint: "在「网络环境」页选一张网卡建立通道"})
		return
	}

	// 有 manager 时用实际运行状态判断，这才是"配置有没有成功加载并启动"的答案
	if mgr != nil {
		for _, st := range mgr.List() {
			checkRunningChannel(rep, st, opt)
		}
		return
	}
	for _, ch := range cfg.Channels {
		checkStaticChannel(rep, ch, ifaces)
	}
}

// checkRunningChannel 核对通道的实际状态与配置期望是否相符。
func checkRunningChannel(rep *Report, st channel.State, opt Options) {
	name := "通道 " + st.ID
	addr := fmt.Sprintf("%s:%d", st.Listen, st.Port)

	switch st.Status {
	case channel.StatusRunning:
		detail := addr
		if st.Iface != nil {
			detail += " → " + st.Iface.Name
		}
		// 端口真的在监听吗 —— 状态说 running 但端口连不上是最坏的情况：
		// 界面显示正常，客户端却连不上，排查时会先怀疑网络。
		if !portAlive(st.Listen, st.Port) {
			rep.add(Item{Name: name, Status: StatusFail,
				Detail: detail + "（状态为运行中，但端口无法连接）",
				Hint:   "尝试在界面上停用再启用该通道"})
			return
		}
		if opt.Deep && st.Iface != nil {
			if info, err := probeChannel(st); err != nil {
				rep.add(Item{Name: name, Status: StatusWarn, Detail: detail,
					Hint: "出口探测失败: " + err.Error()})
				return
			} else {
				detail += "  出口 " + info
			}
		}
		rep.add(Item{Name: name, Status: StatusOK, Detail: detail})

	case channel.StatusStopped:
		rep.add(Item{Name: name, Status: StatusOK, Detail: addr + "（已停用）"})

	case channel.StatusUnavailable:
		rep.add(Item{Name: name, Status: StatusWarn,
			Detail: "绑定网卡不可用 · " + st.Bind,
			Hint:   "设备未接入。这是预期行为：出口不可用时不会自动切换到别的网卡"})

	default:
		hint := "查看「日志与诊断」页了解详情"
		if st.Error != "" {
			hint = st.Error
		}
		rep.add(Item{Name: name, Status: StatusFail, Detail: addr + " 启动失败", Hint: hint})
	}
}

// checkStaticChannel 在 daemon 未运行时，静态判断通道能否起来。
func checkStaticChannel(rep *Report, ch config.Channel, ifaces []netif.Interface) {
	name := "通道 " + ch.ID

	var found *netif.Interface
	for i := range ifaces {
		if matches(&ifaces[i], ch.Bind) {
			found = &ifaces[i]
			break
		}
	}
	if found == nil {
		st := StatusFail
		if !ch.Enabled {
			st = StatusWarn
		}
		rep.add(Item{Name: name, Status: st, Detail: "找不到网卡 " + ch.Bind.String(),
			Hint: "设备未接入，或匹配条件写错了（cnetworkd list 可查看实际值）"})
		return
	}

	dns := ch.DNS
	if len(dns) == 0 {
		dns = found.DNS
	}
	if len(dns) == 0 {
		rep.add(Item{Name: name, Status: StatusFail, Detail: found.Name + " 无可用 DNS",
			Hint: "在通道配置里显式指定 dns —— 回落到系统 DNS 会连错节点"})
		return
	}
	if route.RequiresTable && !found.HasDefaultRoute && found.Gateway == "" {
		rep.add(Item{Name: name, Status: StatusFail,
			Detail: found.Name + " 无默认路由且网关未知",
			Hint:   "无法建立独立路由表，请手工指定网关"})
		return
	}

	detail := fmt.Sprintf("%s:%d → %s", ch.Listen, ch.Port, found.Name)
	if !ch.Enabled {
		detail += "（未启用）"
	}
	rep.add(Item{Name: name, Status: StatusOK, Detail: detail})
}

// portAlive 检查端口是否真的接受连接。
// 监听 0.0.0.0 时用回环地址探测。
func portAlive(listen string, port int) bool {
	host := listen
	if host == "0.0.0.0" || host == "" || host == "::" {
		host = "127.0.0.1"
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprint(port)), time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func probeChannel(st channel.State) (string, error) {
	dns := st.Iface.DNS
	if len(dns) == 0 {
		return "", fmt.Errorf("无可用 DNS")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	d := proxy.NewDialer(st.Iface.Name, 0, st.Iface.HasIPv6, dns, 15*time.Second)
	r, err := probe.ViaDialer(ctx, d.DialContext, "", 15*time.Second)
	if err != nil {
		return "", err
	}
	return r.String(), nil
}

func matches(it *netif.Interface, m config.Match) bool {
	switch {
	case m.USB != "":
		return it.USB != "" && eqFold(it.USB, m.USB)
	case m.MAC != "":
		return it.MAC != "" && eqFold(it.MAC, m.MAC)
	case m.Ifname != "":
		return it.Name == m.Ifname
	}
	return false
}

func eqFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 32
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 32
		}
		if ca != cb {
			return false
		}
	}
	return true
}
