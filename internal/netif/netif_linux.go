//go:build linux

// netif 的 Linux 实现。
//
// 关于网关和 DNS 的获取顺序，见 DESIGN.md §6.1：配置了 never-default 的网卡
// 在 main 路由表里没有默认路由，nmcli 的 IP4.GATEWAY 也是空的，
// 只有 DHCP 选项里保留着完整信息。
package netif

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// List 枚举所有网卡并填充完整信息。
func List() ([]Interface, error) {
	sysIfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("枚举网卡: %w", err)
	}

	defaultDevs := defaultRouteDevs()
	// 一次拿到所有设备的 DHCP 选项。逐网卡查的话每张要起两个 nmcli
	// 子进程（网关 + DNS），三张网卡就是 6 次约 90ms；批量只需 15ms。
	dhcp := cachedDHCP(ifaceSignature(sysIfaces))

	out := make([]Interface, 0, len(sysIfaces))
	for _, si := range sysIfaces {
		it := Interface{
			Name:  si.Name,
			Index: si.Index,
			MAC:   si.HardwareAddr.String(),
			Up:    si.Flags&net.FlagUp != 0,
			Flags: si.Flags.String(),
		}

		if addrs, err := si.Addrs(); err == nil {
			for _, a := range addrs {
				ipn, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				if v4 := ipn.IP.To4(); v4 != nil {
					it.IPv4 = append(it.IPv4, ipn.String())
					continue
				}
				// link-local (fe80::/10) 对出口判断没有意义，跳过。
				// 这个区分很关键：DESIGN.md §6.2 提到，网卡是否有可用 IPv6
				// 决定了要不要丢弃 DNS 返回的 AAAA 记录。
				if !ipn.IP.IsLinkLocalUnicast() {
					it.IPv6 = append(it.IPv6, ipn.String())
				}
			}
		}

		it.USB, it.Driver = deviceInfo(si.Name)
		it.RxBytes, it.TxBytes = counters(si.Name)
		it.HasDefaultRoute = defaultDevs[si.Name]

		if d, ok := dhcp[si.Name]; ok {
			it.Gateway, it.DNS = d.gateway, d.dns
		}
		// 批量结果里没有（例如静态配置的网卡）时再走单设备查询。
		//
		// 但回环和未启用的网卡直接跳过：它们不可能有网关和 DNS，
		// 却会各触发 5 次 nmcli/ip 子进程去查一个注定为空的结果 ——
		// 这曾是 List() 最大的一笔开销。
		if !it.IsLoopback() && it.Up {
			if it.Gateway == "" {
				it.Gateway = gateway(si.Name)
			}
			if len(it.DNS) == 0 {
				it.DNS = dnsServers(si.Name)
			}
		}

		it.Kind = guessKind(it.IPv4, it.Driver)
		out = append(out, it)
	}
	return out, nil
}

// deviceInfo 从 sysfs 读取 USB vid:pid 和驱动名。
//
// /sys/class/net/<dev>/device/uevent 中的 PRODUCT 形如 "1234/5678/515"，
// 三段分别是 vid/pid/bcdDevice，均为十六进制且**不带前导零**，
// 所以要补齐到 4 位才能和 lsusb 的输出对上。
func deviceInfo(name string) (usb, driver string) {
	base := filepath.Join("/sys/class/net", name, "device")

	if link, err := os.Readlink(filepath.Join(base, "driver")); err == nil {
		driver = filepath.Base(link)
	}

	f, err := os.Open(filepath.Join(base, "uevent"))
	if err != nil {
		return "", driver
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		v, ok := strings.CutPrefix(line, "PRODUCT=")
		if !ok {
			continue
		}
		parts := strings.Split(v, "/")
		if len(parts) < 2 {
			continue
		}
		vid, err1 := strconv.ParseUint(parts[0], 16, 16)
		pid, err2 := strconv.ParseUint(parts[1], 16, 16)
		if err1 != nil || err2 != nil {
			continue
		}
		usb = fmt.Sprintf("%04x:%04x", vid, pid)
		break
	}
	return usb, driver
}

// counters 读取网卡级流量计数器。
//
// 这是全量统计，包含所有程序的流量 —— 相比通道级统计，它能发现
// "有程序绕过 cnetwork 直接烧手机流量"的情况。见 DESIGN.md §6.8。
//
// 注意计数器在网卡重新插拔或系统重启后会归零，调用方需要自行处理累计。
func counters(name string) (rx, tx uint64) {
	read := func(kind string) uint64 {
		b, err := os.ReadFile(filepath.Join("/sys/class/net", name, "statistics", kind))
		if err != nil {
			return 0
		}
		n, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		return n
	}
	return read("rx_bytes"), read("tx_bytes")
}

// defaultRouteDevs 返回持有 main 表默认路由的网卡集合。
// 未绑定网卡的程序（如 Clash Verge）流量都走这里，见 DESIGN.md §6.7。
func defaultRouteDevs() map[string]bool {
	devs := map[string]bool{}
	out, err := exec.Command("ip", "route", "show", "default").Output()
	if err != nil {
		return devs
	}
	for _, line := range strings.Split(string(out), "\n") {
		if dev := fieldAfter(line, "dev"); dev != "" {
			devs[dev] = true
		}
	}
	return devs
}

// DefaultRoute 返回系统默认路由的网卡名和网关地址，供 UI 顶部状态条显示。
func DefaultRoute() (dev, gw string) {
	out, err := exec.Command("ip", "route", "show", "default").Output()
	if err != nil {
		return "", ""
	}
	// 多条默认路由时取 metric 最小的一条，即 ip 命令输出的第一条。
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "default") {
			continue
		}
		return fieldAfter(line, "dev"), fieldAfter(line, "via")
	}
	return "", ""
}

// gateway 按可靠性顺序获取网卡的网关地址。
//
// 顺序不是随意排的：配置 never-default 的网卡在 main 表没有默认路由，
// 且 nmcli 的 IP4.GATEWAY 返回空字符串 —— 实测确认，见 DESIGN.md §6.1。
// DHCP 选项是唯一始终可靠的来源，所以排第一。
func gateway(name string) string {
	if gw := dhcpOption(name, "routers"); gw != "" {
		return firstField(gw)
	}
	if out, err := exec.Command("ip", "route", "show", "default", "dev", name).Output(); err == nil {
		if gw := fieldAfter(string(out), "via"); gw != "" {
			return gw
		}
	}
	if out, err := exec.Command("nmcli", "-g", "IP4.GATEWAY", "device", "show", name).Output(); err == nil {
		if gw := strings.TrimSpace(string(out)); gw != "" {
			return gw
		}
	}
	// 不猜测 .1 / .254 —— 猜错会把流量送进黑洞，让调用方报错更安全。
	return ""
}

// dnsServers 获取网卡的 DNS 服务器。
// 与 gateway 同理：ignore-auto-dns 时 nmcli 的 IP4.DNS 为空，
// 必须从 DHCP 选项读。见 DESIGN.md §6.2。
func dnsServers(name string) []string {
	if v := dhcpOption(name, "domain_name_servers"); v != "" {
		return strings.Fields(v)
	}
	if out, err := exec.Command("nmcli", "-g", "IP4.DNS", "device", "show", name).Output(); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			return strings.Split(s, "|")
		}
	}
	return nil
}

type dhcpEntry struct {
	gateway string
	dns     []string
}

// dhcpCache 缓存 DHCP 查询结果。
//
// 起一个 nmcli 子进程要 15ms 上下，占了 List() 的大头，而 DHCP 下发的
// 网关和 DNS 在租期内基本不变，没必要每次刷新都重新查。
//
// 缓存用"网卡集合签名"而不是单纯的时间戳来失效：网卡插拔、IP 变化时
// 签名随之改变，下一次调用立刻重新查询，不会因为 TTL 未到就返回过期数据。
// TTL 只是兜底，覆盖 DHCP 续租换了网关这类签名不变的情况。
var dhcpCache struct {
	sync.Mutex
	data map[string]dhcpEntry
	sig  string
	at   time.Time
}

const dhcpTTL = 30 * time.Second

// ifaceSignature 生成网卡集合的签名，用于判断拓扑是否变化。
func ifaceSignature(ifs []net.Interface) string {
	var b strings.Builder
	for _, i := range ifs {
		b.WriteString(i.Name)
		b.WriteByte('/')
		b.WriteString(i.HardwareAddr.String())
		b.WriteByte('/')
		b.WriteString(i.Flags.String())
		b.WriteByte(';')
	}
	return b.String()
}

func cachedDHCP(sig string) map[string]dhcpEntry {
	dhcpCache.Lock()
	defer dhcpCache.Unlock()

	if dhcpCache.data != nil && dhcpCache.sig == sig && time.Since(dhcpCache.at) < dhcpTTL {
		return dhcpCache.data
	}
	d := allDHCP()
	dhcpCache.data, dhcpCache.sig, dhcpCache.at = d, sig, time.Now()
	return d
}

// InvalidateCache 丢弃缓存，强制下次查询走 nmcli。
// 通道启用前调用，确保拿到的是最新网关。
func InvalidateCache() {
	dhcpCache.Lock()
	dhcpCache.data = nil
	dhcpCache.Unlock()
}

// allDHCP 一次性取回所有设备的 DHCP 网关与 DNS。
//
// terse 模式输出形如：
//
//	GENERAL.DEVICE:enx1a2b3c4d5e6f
//	DHCP4.OPTION[27]:routers = 10.201.123.102
//	DHCP4.OPTION[6]:domain_name_servers = 10.201.123.102
//	GENERAL.DEVICE:ens33
//	...
//
// 每遇到一次 GENERAL.DEVICE 就切换当前设备，后续选项归属它。
func allDHCP() map[string]dhcpEntry {
	out := map[string]dhcpEntry{}
	raw, err := exec.Command("nmcli", "-t", "-f", "GENERAL.DEVICE,DHCP4.OPTION", "device", "show").Output()
	if err != nil {
		return out
	}

	cur := ""
	for _, line := range strings.Split(string(raw), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if key == "GENERAL.DEVICE" {
			cur = strings.TrimSpace(val)
			continue
		}
		if cur == "" || !strings.HasPrefix(key, "DHCP4.OPTION") {
			continue
		}
		name, v, ok := strings.Cut(val, "=")
		if !ok {
			continue
		}
		name, v = strings.TrimSpace(name), strings.TrimSpace(v)

		e := out[cur]
		switch name {
		case "routers":
			e.gateway = firstField(v)
		case "domain_name_servers":
			e.dns = strings.Fields(v)
		}
		out[cur] = e
	}
	return out
}

// dhcpOption 从 nmcli 的 DHCP4 选项中提取指定字段（单设备回退路径）。
// 输出形如：  DHCP4.OPTION[27]:  routers = 192.168.140.2
func dhcpOption(dev, key string) string {
	out, err := exec.Command("nmcli", "-f", "DHCP4", "device", "show", dev).Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		_, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v, ok := strings.Cut(val, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// fieldAfter 返回 ip 命令输出中某个关键字后面紧跟的值，如 "dev eth0" -> "eth0"。
func fieldAfter(line, key string) string {
	fields := strings.Fields(line)
	for i, f := range fields {
		if f == key && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

func firstField(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}
