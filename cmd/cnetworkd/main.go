// cnetworkd 把每一张网卡变成一个本地代理端口。
// 设计文档见 DESIGN.md。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"cnetwork/internal/netif"
	"cnetwork/internal/probe"
	"cnetwork/internal/proxy"
	"cnetwork/internal/route"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "list":
		err = cmdList()
	case "serve":
		err = cmdServe(os.Args[2:])
	case "probe":
		err = cmdProbe(os.Args[2:])
	case "route":
		err = cmdRoute(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "config":
		err = cmdConfig(os.Args[2:])
	case "doctor":
		err = cmdDoctor(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `cnetworkd - 网卡出口代理

用法:
  cnetworkd run    [-config <路径>]      守护进程模式：按配置启动全部通道
  cnetworkd config init|check           生成示例配置 / 校验现有配置
  cnetworkd doctor [-deep]              自检：配置、网卡、通道、端口、权限
  cnetworkd list                        列出所有网卡及其出口信息
  cnetworkd probe  -iface <网卡>         直接绑定网卡探测公网出口
  cnetworkd serve  -iface <网卡> [选项]   启动单个通道（不读配置，用于调试）
  cnetworkd route  list|cleanup         查看/清理本程序建立的路由表

serve 选项:
  -iface   出口网卡名（必填）
  -listen  监听地址，默认 127.0.0.1
  -port    监听端口，默认 29990
  -user    Basic 认证用户名（监听非回环地址时必填）
  -pass    Basic 认证密码
  -dns     指定 DNS 服务器，逗号分隔；留空则用该网卡 DHCP 下发的 DNS
  -route   路由表策略: auto(默认,仅在网卡无默认路由时建) / always / never
  -keep    退出时保留路由表，默认退出即清理
`)
}

// buildDialer 根据网卡状态构造拨号器，并打印将要使用的出口配置。
func buildDialer(ifaceName, dnsOverride string) (*proxy.Dialer, netif.Interface, error) {
	it, err := netif.Get(ifaceName)
	if err != nil {
		return nil, netif.Interface{}, err
	}
	if !it.Up {
		return nil, it, fmt.Errorf("网卡 %s 未启用", ifaceName)
	}

	dns := it.DNS
	if dnsOverride != "" {
		dns = strings.Split(dnsOverride, ",")
	}
	if len(dns) == 0 {
		// 不静默回落到系统 DNS —— 那会拿到另一张网卡视角的解析结果，
		// 轻则连错 CDN 节点，重则拿到只在原网络有效的 NAT64 地址。
		return nil, it, fmt.Errorf("网卡 %s 没有可用 DNS，请用 -dns 显式指定", ifaceName)
	}

	hasIPv6 := len(it.IPv6) > 0
	return proxy.NewDialer(it.Name, it.Index, hasIPv6, dns, 10*time.Second), it, nil
}

func describeIface(it netif.Interface, dnsUsed []string) {
	fmt.Printf("出口网卡: %s", it.Name)
	if it.USB != "" {
		fmt.Printf(" (USB %s, %s)", it.USB, it.Driver)
	}
	fmt.Println()
	if len(it.IPv4) > 0 {
		fmt.Printf("  本地地址: %s\n", strings.Join(it.IPv4, " "))
	}
	fmt.Printf("  网关:     %s\n", orNone(it.Gateway))
	fmt.Printf("  DNS:      %s\n", strings.Join(dnsUsed, " "))
	fmt.Printf("  IPv6:     %s\n", ipv6State(it))
	if !it.HasDefaultRoute {
		fmt.Printf("  ⚠ 该网卡无默认路由，需要独立路由表才能出公网（网关 %s）\n", orNone(it.Gateway))
	}
}

func ipv6State(it netif.Interface) string {
	if len(it.IPv6) > 0 {
		return strings.Join(it.IPv6, " ")
	}
	return "无全局地址（将丢弃 AAAA 解析结果）"
}

// ensureRoute 按策略为网卡准备独立路由表，返回清理函数。
//
// 没有默认路由的网卡（配置了 never-default 的就是这样）必须建表，
// 否则 SO_BINDTODEVICE 之后内核会把公网目标当直连去 ARP，报 No route to host。
func ensureRoute(it netif.Interface, policy string) (cleanup func(), err error) {
	need := false
	switch policy {
	case "never":
		need = false
	case "always":
		need = true
	case "auto", "":
		need = !it.HasDefaultRoute
	default:
		return nil, fmt.Errorf("-route 取值无效: %s（可选 auto/always/never）", policy)
	}

	if !need {
		// 即便不建表也做一次路由自检，能在连接失败前给出明确原因。
		if err := route.Check(it.Name, ""); err != nil {
			return nil, err
		}
		return func() {}, nil
	}

	e, err := route.Ensure(it.Name, it.Gateway)
	if err != nil {
		return nil, err
	}
	if err := route.Check(it.Name, ""); err != nil {
		_ = route.Remove(it.Name)
		return nil, err
	}
	fmt.Printf("  路由表:   table %d, rule priority %d, via %s\n", e.Table, e.Priority, e.Gateway)
	return func() {
		// 清理失败必须让人看见：残留的规则会一直影响后续绑定该网卡的连接，
		// 静默忽略等于把问题留给下一次启动。
		if err := route.Remove(it.Name); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 清理路由表失败: %v\n"+
				"  可稍后执行 cnetworkd route cleanup 手工清理\n", err)
		}
	}, nil
}

func cmdRoute(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: cnetworkd route list|cleanup")
	}
	switch args[0] {
	case "list":
		entries, err := route.List()
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			fmt.Println("没有由 cnetworkd 建立的路由表")
			return nil
		}
		fmt.Printf("%-18s %-8s %-10s %s\n", "网卡", "表号", "优先级", "网关")
		for _, e := range entries {
			fmt.Printf("%-18s %-8d %-10d %s\n", e.Iface, e.Table, e.Priority, e.Gateway)
		}
		return nil
	case "cleanup":
		n, err := route.Cleanup()
		fmt.Printf("已清理 %d 条\n", n)
		return err
	default:
		return fmt.Errorf("未知子命令: %s（可选 list/cleanup）", args[0])
	}
}

func cmdProbe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	iface := fs.String("iface", "", "出口网卡名")
	dnsFlag := fs.String("dns", "", "DNS 服务器，逗号分隔")
	endpoint := fs.String("endpoint", probe.DefaultEndpoint, "探测端点")
	routePolicy := fs.String("route", "auto", "路由表策略: auto/always/never")
	keep := fs.Bool("keep", false, "退出时保留路由表")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *iface == "" {
		return fmt.Errorf("必须指定 -iface")
	}

	d, it, err := buildDialer(*iface, *dnsFlag)
	if err != nil {
		return err
	}
	describeIface(it, dnsOf(it, *dnsFlag))

	cleanup, err := ensureRoute(it, *routePolicy)
	if err != nil {
		return err
	}
	if !*keep {
		defer cleanup()
	}
	fmt.Println()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	r, err := probe.ViaDialer(ctx, d.DialContext, *endpoint, 15*time.Second)
	if err != nil {
		return err
	}
	fmt.Println("探测结果:", r)
	fmt.Printf("  AS:       %s\n", r.AS)
	fmt.Printf("  标记:     mobile=%v proxy=%v hosting=%v\n", r.Mobile, r.Proxy, r.Hosting)
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	iface := fs.String("iface", "", "出口网卡名")
	listen := fs.String("listen", "127.0.0.1", "监听地址")
	port := fs.Int("port", 29990, "监听端口")
	user := fs.String("user", "", "Basic 认证用户名")
	pass := fs.String("pass", "", "Basic 认证密码")
	dnsFlag := fs.String("dns", "", "DNS 服务器，逗号分隔")
	routePolicy := fs.String("route", "auto", "路由表策略: auto/always/never")
	keep := fs.Bool("keep", false, "退出时保留路由表")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *iface == "" {
		return fmt.Errorf("必须指定 -iface")
	}

	d, it, err := buildDialer(*iface, *dnsFlag)
	if err != nil {
		return err
	}

	describeIface(it, dnsOf(it, *dnsFlag))
	cleanup, err := ensureRoute(it, *routePolicy)
	if err != nil {
		return err
	}
	if !*keep {
		defer cleanup()
	}

	srv := &proxy.Server{
		ID:       *iface,
		Listen:   fmt.Sprintf("%s:%d", *listen, *port),
		Dialer:   d,
		Username: *user,
		Password: *pass,
	}
	if err := srv.Start(); err != nil {
		return err
	}

	fmt.Println()
	fmt.Printf("代理已启动: http://%s\n", srv.Addr())
	if *user != "" {
		fmt.Println("  已启用 Basic 认证")
	}
	fmt.Println()
	fmt.Println("测试:")
	fmt.Printf("  curl -x http://%s http://ip-api.com/json\n", srv.Addr())
	fmt.Printf("  curl -x socks5h://%s http://ip-api.com/json\n", srv.Addr())
	fmt.Println()
	// 给的是 socks5 节点：同一个端口上 HTTP 和 SOCKS5 都在监听，
	// 但只有 SOCKS5 能带 UDP。写成 type: http 的话，QUIC、游戏、语音
	// 这些 UDP 流量会被客户端直接放弃，且不会有任何报错。
	fmt.Println("Clash 节点配置（socks5 才有 UDP，http 没有）:")
	fmt.Printf("  - name: %s\n    type: socks5\n    server: %s\n    port: %d\n    udp: true\n",
		clashName(it), *listen, *port)
	fmt.Println()
	fmt.Println("按 Ctrl-C 停止")

	// 每 10 秒打印一次流量，方便观察通道是否真的在转发。
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s := srv.Snapshot()
			if s.Conns > 0 {
				fmt.Printf("  [统计] 连接 %d (活跃 %d)  ↓ %s  ↑ %s  错误 %d\n",
					s.Conns, s.ActiveConns, humanBytes(s.Rx), humanBytes(s.Tx), s.Errors)
			}
		case <-stop:
			fmt.Println("\n正在停止...")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := srv.Stop(ctx); err != nil {
				return err
			}
			s := srv.Snapshot()
			fmt.Printf("累计: 连接 %d  ↓ %s  ↑ %s  错误 %d\n",
				s.Conns, humanBytes(s.Rx), humanBytes(s.Tx), s.Errors)
			return nil
		}
	}
}

func dnsOf(it netif.Interface, override string) []string {
	if override != "" {
		return strings.Split(override, ",")
	}
	return it.DNS
}

// clashName 生成一个便于识别的 Clash 节点名。
func clashName(it netif.Interface) string {
	if it.USB != "" {
		return "CNET-USB-" + strings.ReplaceAll(it.USB, ":", "")
	}
	return "CNET-" + strings.ToUpper(it.Name)
}

func cmdList() error {
	ifaces, err := netif.List()
	if err != nil {
		return err
	}

	dev, gw := netif.DefaultRoute()
	fmt.Printf("系统默认路由: %s", orNone(dev))
	if gw != "" {
		fmt.Printf(" via %s", gw)
	}
	fmt.Println("\n  ↑ 未绑定网卡的程序（含 Clash Verge）流量都走这里")
	fmt.Println()

	for _, i := range ifaces {
		mark := "  "
		if i.HasDefaultRoute {
			mark = "★ "
		}
		state := "down"
		if i.Up {
			state = "up"
		}

		fmt.Printf("%s%-18s %-5s %s\n", mark, i.Name, state, strings.Join(i.IPv4, " "))

		detail := func(k, v string) {
			if v != "" {
				fmt.Printf("    %-9s %s\n", k+":", v)
			}
		}
		detail("MAC", i.MAC)
		detail("USB", i.USB)
		detail("驱动", i.Driver)
		detail("网关", i.Gateway)
		detail("DNS", strings.Join(i.DNS, " "))
		detail("IPv6", strings.Join(i.IPv6, " "))
		fmt.Printf("    %-9s ↓ %s  ↑ %s\n", "流量:", humanBytes(i.RxBytes), humanBytes(i.TxBytes))

		switch {
		case i.IsLoopback():
			fmt.Printf("    %-9s 回环接口，不能作为出口\n", "可用性:")
		case !i.Usable():
			fmt.Printf("    %-9s 不可用（未启用或无 IPv4 地址）\n", "可用性:")
		case i.HasDefaultRoute:
			fmt.Printf("    %-9s ✅ 可直接绑定（已有默认路由）\n", "可用性:")
		case i.Gateway == "":
			fmt.Printf("    %-9s ⚠ 无默认路由且网关未知，需手工指定网关\n", "可用性:")
		default:
			fmt.Printf("    %-9s ⚠ 无默认路由，需建独立路由表（网关 %s）\n", "可用性:", i.Gateway)
		}
		fmt.Println()
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "(无)"
	}
	return s
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
