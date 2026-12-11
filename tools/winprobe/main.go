//go:build windows

// winprobe 验证 Windows 上"绑定指定网卡出网"这件事是否成立。
//
// v1 被 Clash 的 Fake-IP 污染（所有请求指向 198.18.x.x），v2 分离了 DNS 与连接
// 并证明了 IP_UNICAST_IF 绑定生效、且能绕过 Clash TUN。v3 解决剩下的问题：
// 当某张网卡失败时，分不清是链路断了、上行不通、DNS 有问题，还是目标不可达。
//
// 因此这一版按五层逐级探测，哪一层断掉一目了然：
//
//	1 网关连通  TCP 连本网卡网关        —— 链路层是否可用
//	2 国内上行  TCP 连 223.5.5.5:53     —— 能否出到公网
//	3 国际上行  TCP 连 1.1.1.1:53       —— 国际方向是否受限
//	4 DNS 解析  用本网卡 DNS 查询        —— 解析是否正常、是否拿到 Fake-IP
//	5 出口 IP   HTTP 取公网出口          —— 完整链路，并给出实际出口
//
// 编译：GOOS=windows GOARCH=amd64 go build -o winprobe.exe ./tools/winprobe
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// IP_UNICAST_IF 在 x/sys/windows 里没有定义，值取自 Winsock 头文件。
//
// 两个层级的 optname 都是 31，但**字节序要求不同**：IPv4 要求接口索引
// 以网络字节序（大端）传入，IPv6 则是主机字节序。搞反了会静默地绑不上。
const (
	ipUnicastIf   = 31
	ipv6UnicastIf = 31
)

// GetAdaptersAddresses 标志位，x/sys/windows v0.10 未定义，取自 iptypes.h。
const (
	gaaFlagSkipMulticast   = 0x0004
	gaaFlagIncludeGateways = 0x0080
)

const stepTimeout = 5 * time.Second

// 出口探测端点。ip-api.com 信息最全但在部分国内网络上 TCP 受阻，
// 因此备了两个国内可达的纯 IP 服务 —— 避免把"单一服务不可达"
// 误判成"这张网卡不通"。
var exitEndpoints = []struct {
	host, path string
	json       bool
}{
	{"ip-api.com", "/json?fields=status,message,country,city,isp,mobile,proxy,query", true},
	{"ip.3322.net", "/", false},
	{"4.ipw.cn", "/", false},
}

type adapter struct {
	Index       uint32
	Name        string
	Description string
	IPv4        []string
	GW4, DNS4   []string
	GW6, DNS6   []string
	OperUp      bool
	IfType      uint32
}

// kind 依据网段和描述推断网卡性质，用于识别移动设备。
//
// Windows 拿不到 USB vid:pid（Linux 上用它做主键，因为安卓的 MAC 是随机的），
// 只能靠这些特征组合判断。所幸 USB 网络共享的网段是各家固定的。
func (a adapter) kind() string {
	d := strings.ToLower(a.Description + " " + a.Name)
	for _, ip := range a.IPv4 {
		v4 := net.ParseIP(ip).To4()
		if v4 == nil {
			continue
		}
		switch {
		case v4[0] == 192 && v4[1] == 168 && v4[2] == 42:
			return "Android USB 共享"
		case v4[0] == 172 && v4[1] == 20 && v4[2] == 10:
			return "iPhone USB 共享"
		case v4[0] == 192 && v4[1] == 168 && v4[2] == 43:
			return "Android 热点"
		}
	}
	if strings.Contains(d, "ndis") {
		return "USB 共享设备"
	}
	if a.suspectTunnel() {
		return "虚拟隧道"
	}
	return ""
}

func (a adapter) suspectTunnel() bool {
	d := strings.ToLower(a.Description + " " + a.Name)
	for _, k := range []string{"tunnel", "tap-windows", "wintun", "mihomo", "clash", "meta", "wireguard", "flyingbird"} {
		if strings.Contains(d, k) {
			return true
		}
	}
	for _, ip := range a.IPv4 {
		if isFakeIP(net.ParseIP(ip)) {
			return true
		}
	}
	return a.IfType == 53
}

func isFakeIP(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return (v4[0] == 198 && (v4[1] == 18 || v4[1] == 19)) || (v4[0] == 172 && v4[1] == 19)
}

// report 是一张网卡的分层探测结果。
type report struct {
	ad       adapter
	gwOK     bool
	cnOK     bool
	intlOK   bool
	dnsIP    string
	dnsFake  bool
	dnsErr   error
	exitIP   string
	exitInfo string
	exitErr  error
}

// diagnose 把五层结果翻译成一句可操作的结论。
// 这是本工具的核心价值 —— 光看"超时"没法知道该去查哪里。
func (r report) diagnose() string {
	switch {
	case len(r.ad.GW4) == 0 && len(r.ad.IPv4) > 0:
		return "该网卡没有 IPv4 网关，只能用于局域网，无法作为出口"
	case !r.gwOK && !r.cnOK && !r.intlOK:
		return "连网关都不通 —— 链路本身有问题，检查网卡/驱动/线缆"
	case !r.cnOK && !r.intlOK:
		return "网关可达但出不了公网 —— 手机请确认移动数据已开启且共享未被限制"
	case r.cnOK && !r.intlOK:
		return "国内可达、国际不通 —— 该链路国际出口受限，属正常现象"
	case r.dnsErr != nil:
		return "上行正常但 DNS 失败 —— 检查该网卡下发的 DNS 是否可用"
	case r.dnsFake:
		return "解析到 Fake-IP —— DNS 被 TUN 劫持，必须用该网卡自己的 DNS 查询"
	case r.exitIP == "":
		return "链路与 DNS 均正常，但所有出口探测端点都连不上 —— 可能是目标被阻断"
	default:
		return "正常"
	}
}

func main() {
	fmt.Println("cnetwork Windows 可行性探测 v3")
	fmt.Println("============================================================")
	fmt.Println()

	ads, err := adapters()
	if err != nil {
		fatal("枚举网卡失败: %v", err)
	}

	var testable []adapter
	fmt.Printf("【1】枚举到 %d 张网卡\n\n", len(ads))
	for _, a := range ads {
		tag := ""
		if k := a.kind(); k != "" {
			tag = "   ← " + k
		}
		fmt.Printf("  [%d] %s%s\n", a.Index, a.Name, tag)
		fmt.Printf("      描述:      %s\n", a.Description)
		fmt.Printf("      类型/状态: %s / %s\n", ifTypeName(a.IfType), upText(a.OperUp))
		fmt.Printf("      IPv4:      %s\n", orDash(a.IPv4))
		fmt.Printf("      IPv4 网关: %s      DNS: %s\n", orDash(a.GW4), orDash(a.DNS4))
		if len(a.GW6) > 0 || len(a.DNS6) > 0 {
			fmt.Printf("      IPv6:      网关 %s  DNS %s\n", orDash(a.GW6), orDash(a.DNS6))
		}
		fmt.Println()

		if a.OperUp && len(a.IPv4) > 0 && a.IfType != windows.IF_TYPE_SOFTWARE_LOOPBACK {
			testable = append(testable, a)
		}
	}

	fmt.Println("============================================================")
	fmt.Printf("【2】对 %d 张网卡分层探测\n", len(testable))
	fmt.Println()

	var reports []report
	for _, a := range testable {
		fmt.Printf("  [%d] %s   (%s)\n", a.Index, a.Name, trunc(a.Description, 42))
		r := probeAdapter(a)
		reports = append(reports, r)

		gw := "—"
		if len(a.GW4) > 0 {
			gw = a.GW4[0]
		}
		fmt.Printf("      1 网关连通  %-22s %s\n", gw, mark(r.gwOK))
		fmt.Printf("      2 国内上行  %-22s %s\n", "223.5.5.5:53", mark(r.cnOK))
		fmt.Printf("      3 国际上行  %-22s %s\n", "1.1.1.1:53", mark(r.intlOK))

		switch {
		case r.dnsErr != nil:
			fmt.Printf("      4 DNS 解析  %-22s ✗ %v\n", dnsOf(a), r.dnsErr)
		case r.dnsFake:
			fmt.Printf("      4 DNS 解析  %-22s ⚠ %s (Fake-IP)\n", dnsOf(a), r.dnsIP)
		default:
			fmt.Printf("      4 DNS 解析  %-22s ✓ %s\n", dnsOf(a), r.dnsIP)
		}

		if r.exitIP != "" {
			fmt.Printf("      5 出口 IP   %s\n", r.exitInfo)
		} else {
			fmt.Printf("      5 出口 IP   %-22s ✗ %v\n", "", r.exitErr)
		}
		fmt.Printf("      → %s\n\n", r.diagnose())
	}

	fmt.Printf("  %-14s", "不绑定（默认路由）")
	if info, _, err := exitVia(0, ""); err != nil {
		fmt.Printf("✗ %v\n", err)
	} else {
		fmt.Printf("%s\n", info)
	}

	fmt.Println()
	fmt.Println("============================================================")
	fmt.Println("【3】结论")
	fmt.Println()

	ips := map[string]bool{}
	ok := 0
	for _, r := range reports {
		if r.exitIP != "" {
			ok++
			ips[r.exitIP] = true
		}
	}
	fmt.Printf("  %d/%d 张网卡拿到出口 IP，共 %d 个不同出口\n", ok, len(reports), len(ips))
	if len(ips) > 1 {
		fmt.Println("  ✓ 绑定生效，Windows 移植方案成立")
	} else if ok > 0 {
		fmt.Println("  ? 只有一个出口，无法判定绑定是否生效")
		fmt.Println("    需要至少两条不同上行（如宽带 + 手机移动数据）才能形成对照")
	} else {
		fmt.Println("  ✗ 没有网卡成功，请先按上面各自的诊断结论排查")
	}

	fmt.Println()
	fmt.Println("【4】移动设备识别")
	fmt.Println()
	fmt.Println("  Windows 拿不到 USB vid:pid，改用网段 + 描述组合识别：")
	for _, a := range testable {
		k := a.kind()
		if k == "" {
			k = "普通网卡"
		}
		fmt.Printf("    [%2d] %-24s %-18s %s\n", a.Index, trunc(a.Name, 24), k, trunc(a.Description, 34))
	}

	fmt.Println()
	fmt.Println("============================================================")
	fmt.Print("按回车键退出...")
	fmt.Scanln()
}

func probeAdapter(a adapter) report {
	r := report{ad: a}

	if len(a.GW4) > 0 {
		// 网关的 53 端口通常开着（家用路由器和手机共享都兼做 DNS）；
		// 退而求其次试 80，两者都不通才判定链路有问题。
		r.gwOK = tcpOK(a.Index, a.GW4[0], "53") || tcpOK(a.Index, a.GW4[0], "80")
	}
	r.cnOK = tcpOK(a.Index, "223.5.5.5", "53")
	r.intlOK = tcpOK(a.Index, "1.1.1.1", "53")

	if len(a.DNS4) > 0 {
		ip, err := resolveVia(a.Index, a.DNS4[0], exitEndpoints[0].host)
		if err != nil {
			r.dnsErr = err
		} else {
			r.dnsIP = ip
			r.dnsFake = isFakeIP(net.ParseIP(ip))
		}
	} else {
		r.dnsErr = fmt.Errorf("该网卡未下发 IPv4 DNS")
	}

	dns := ""
	if len(a.DNS4) > 0 {
		dns = a.DNS4[0]
	}
	if info, ip, err := exitVia(a.Index, dns); err == nil {
		r.exitInfo, r.exitIP = info, ip
	} else {
		r.exitErr = err
	}
	return r
}

// tcpOK 测试绑定该网卡后能否建立到目标的 TCP 连接。
// 比 ICMP 更可靠：不需要特权，且很多网络会屏蔽 ping 但放行 TCP。
func tcpOK(idx uint32, host, port string) bool {
	d := &net.Dialer{Timeout: stepTimeout, Control: bindInterface(idx)}
	c, err := d.Dial("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// resolveVia 用指定网卡和 DNS 服务器解析域名。
// DNS 查询本身也绑定该网卡 —— 否则查询走默认路由，被 TUN 劫持后返回 Fake-IP。
func resolveVia(idx uint32, dnsServer, host string) (string, error) {
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: stepTimeout, Control: bindInterface(idx)}
			return d.DialContext(ctx, network, net.JoinHostPort(dnsServer, "53"))
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepTimeout+2*time.Second)
	defer cancel()

	ips, err := r.LookupIPAddr(ctx, host)
	if err != nil {
		return "", trimErr(err)
	}
	for _, ip := range ips {
		if v4 := ip.IP.To4(); v4 != nil {
			return v4.String(), nil
		}
	}
	return "", fmt.Errorf("无 IPv4 结果")
}

// exitVia 依次尝试各端点获取公网出口 IP，返回可读信息与纯 IP。
//
// 必须先用该网卡自己的 DNS 把域名解析成 IP 再直连，不能直接拿域名发请求 ——
// 否则 Go 会走系统 DNS，被 TUN 劫持后返回只在隧道上有效的 Fake-IP，
// 绑定到物理网卡就必然连不上。这正是 per-channel DNS 存在的理由。
func exitVia(idx uint32, dnsServer string) (info, ip string, err error) {
	for _, ep := range exitEndpoints {
		dial := ep.host
		if dnsServer != "" {
			resolved, rerr := resolveVia(idx, dnsServer, ep.host)
			if rerr != nil {
				err = fmt.Errorf("%s 解析失败: %w", ep.host, rerr)
				continue
			}
			dial = resolved
		}
		i, p, e := httpExit(idx, dial, ep.host, ep.path, ep.json)
		if e == nil {
			return i, p, nil
		}
		err = fmt.Errorf("%s: %w", ep.host, e)
	}
	return "", "", err
}

// httpExit 连接 dialHost（通常是已解析的 IP），Host 头用 hostHeader，
// 从而完全跳过连接阶段的 DNS。
func httpExit(idx uint32, dialHost, hostHeader, path string, isJSON bool) (string, string, error) {
	dialer := &net.Dialer{Timeout: stepTimeout}
	if idx != 0 {
		dialer.Control = bindInterface(idx)
	}
	client := &http.Client{
		Timeout:   stepTimeout + 3*time.Second,
		Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true},
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepTimeout+3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+dialHost+path, nil)
	if err != nil {
		return "", "", err
	}
	req.Host = hostHeader // 虚拟主机路由靠这个，同时避免连接阶段再解析域名

	resp, err := client.Do(req)
	if err != nil {
		return "", "", trimErr(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
	if err != nil {
		return "", "", err
	}

	if !isJSON {
		s := strings.TrimSpace(string(body))
		if net.ParseIP(s) == nil {
			return "", "", fmt.Errorf("响应不是 IP")
		}
		return s + "   (via " + hostHeader + ")", s, nil
	}

	var r struct {
		Status, Message, Query, Country, City, ISP string
		Mobile, Proxy                              bool
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", "", fmt.Errorf("响应非 JSON")
	}
	if r.Status != "success" {
		return "", "", fmt.Errorf("服务报错: %s", r.Message)
	}

	s := r.Query
	if r.Country != "" {
		s += "  " + r.Country
		if r.City != "" {
			s += " " + r.City
		}
	}
	if r.ISP != "" {
		s += " · " + trunc(r.ISP, 26)
	}
	if r.Mobile {
		s += " [移动]"
	}
	if r.Proxy {
		s += " [代理]"
	}
	return s, r.Query, nil
}

// bindInterface 把 socket 绑定到指定接口索引，对应 Linux 的 SO_BINDTODEVICE。
//
// 已实测确认：它能绕过 Clash TUN 接管的默认路由，
// 说明该 TUN 走路由表而非 WFP 内核过滤。
func bindInterface(idx uint32) func(network, address string, c syscall.RawConn) error {
	if idx == 0 {
		return nil
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], idx)
	beIdx := int(binary.LittleEndian.Uint32(b[:])) // IPv4 需网络字节序

	return func(network, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			h := syscall.Handle(fd)
			switch network {
			case "tcp6", "udp6":
				serr = syscall.SetsockoptInt(h, syscall.IPPROTO_IPV6, ipv6UnicastIf, int(idx))
			default:
				serr = syscall.SetsockoptInt(h, syscall.IPPROTO_IP, ipUnicastIf, beIdx)
			}
		}); err != nil {
			return err
		}
		if serr != nil {
			return fmt.Errorf("IP_UNICAST_IF(idx=%d): %w", idx, serr)
		}
		return nil
	}
}

func adapters() ([]adapter, error) {
	const flags = gaaFlagIncludeGateways | gaaFlagSkipMulticast

	size := uint32(15000)
	var buf []byte
	for range 4 {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])), &size)
		if err == nil {
			break
		}
		if err != windows.ERROR_BUFFER_OVERFLOW {
			return nil, err
		}
	}

	var out []adapter
	for p := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); p != nil; p = p.Next {
		a := adapter{
			Index:       p.IfIndex,
			Name:        windows.UTF16PtrToString(p.FriendlyName),
			Description: windows.UTF16PtrToString(p.Description),
			IfType:      p.IfType,
			OperUp:      p.OperStatus == windows.IfOperStatusUp,
		}
		if a.Index == 0 {
			a.Index = p.Ipv6IfIndex
		}
		for u := p.FirstUnicastAddress; u != nil; u = u.Next {
			if ip := sockaddrIP(u.Address); ip != nil && ip.To4() != nil {
				a.IPv4 = append(a.IPv4, ip.String())
			}
		}
		// 网关和 DNS 必须按地址族分开：IPv6 link-local 会和 IPv4 网关
		// 混在同一个链表里，混用会把 fe80:: 当成 IPv4 网关。
		for g := p.FirstGatewayAddress; g != nil; g = g.Next {
			if ip := sockaddrIP(g.Address); ip != nil {
				if ip.To4() != nil {
					a.GW4 = append(a.GW4, ip.String())
				} else {
					a.GW6 = append(a.GW6, ip.String())
				}
			}
		}
		for d := p.FirstDnsServerAddress; d != nil; d = d.Next {
			if ip := sockaddrIP(d.Address); ip != nil {
				if ip.To4() != nil {
					a.DNS4 = append(a.DNS4, ip.String())
				} else {
					a.DNS6 = append(a.DNS6, ip.String())
				}
			}
		}
		out = append(out, a)
	}
	return out, nil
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

func mark(ok bool) string {
	if ok {
		return "✓"
	}
	return "✗"
}

func dnsOf(a adapter) string {
	if len(a.DNS4) == 0 {
		return "—"
	}
	return a.DNS4[0]
}

func ifTypeName(t uint32) string {
	switch t {
	case windows.IF_TYPE_ETHERNET_CSMACD:
		return "以太网"
	case windows.IF_TYPE_IEEE80211:
		return "无线"
	case windows.IF_TYPE_SOFTWARE_LOOPBACK:
		return "回环"
	case windows.IF_TYPE_PPP:
		return "PPP"
	case windows.IF_TYPE_TUNNEL:
		return "隧道"
	case 53:
		return "虚拟"
	default:
		return fmt.Sprintf("类型%d", t)
	}
}

func upText(up bool) string {
	if up {
		return "已启用"
	}
	return "未启用"
}

func orDash(s []string) string {
	if len(s) == 0 {
		return "—"
	}
	return strings.Join(s, " ")
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// trimErr 精简 Go 网络错误里冗长的 URL 前缀，让输出可读。
func trimErr(err error) error {
	s := err.Error()
	for _, k := range []string{"context deadline exceeded", "i/o timeout"} {
		if strings.Contains(s, k) {
			return fmt.Errorf("超时")
		}
	}
	if strings.Contains(s, "unreachable network") {
		return fmt.Errorf("网络不可达")
	}
	if strings.Contains(s, "refused") {
		return fmt.Errorf("连接被拒绝")
	}
	if i := strings.LastIndex(s, ": "); i > 0 && len(s)-i < 60 {
		return fmt.Errorf("%s", s[i+2:])
	}
	return err
}

func fatal(format string, a ...any) {
	fmt.Printf("\n错误: "+format+"\n", a...)
	fmt.Print("\n按回车键退出...")
	fmt.Scanln()
	os.Exit(1)
}
