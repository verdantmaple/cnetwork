// Package config 定义并校验 cnetwork 的配置。
//
// 配置分两部分：interfaces 是对网卡的人工标注（程序无法自动判断
// 哪张是宽带、哪张限流量），channels 是实际的通道定义。
// 见 DESIGN.md §5。
package config

import (
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cnetwork/internal/access"
	"cnetwork/internal/advertise"

	"gopkg.in/yaml.v3"
)

// Config 是完整配置。
type Config struct {
	Probe      Probe       `yaml:"probe"`
	Interfaces []Interface `yaml:"interfaces"`
	Channels   []Channel   `yaml:"channels"`

	// MTProto 是 Telegram 专用的 MTProto 代理入口，可选。
	// 用值类型而不是指针：cloneConfig 做浅拷贝时不会和旧配置共享同一份数据。
	// 全部字段为零值时 yaml 会省略整段，老配置文件不受影响。
	MTProto MTProto `yaml:"mtproto,omitempty"`

	// AccessControl 是来源 IP 白名单（访问控制），可选。
	// 全部字段为零值时 yaml 会省略整段，老配置文件不受影响（默认不启用）。
	AccessControl AccessControl `yaml:"accessControl,omitempty"`
}

// AccessControl 是来源 IP 白名单的配置。
//
// 启用后，所有通道入口和 MTProto 入口只接受白名单内来源 IP 的新连接，其他连接直接关闭。
// 它是密码之外多加的一层：密码被暴力破解，攻击者的 IP 不在名单里也连不进来。
//
// 名单 = 固定部分（本机和局域网，除非 denyLAN；加上 static）+ 动态部分（dynamic 时从地址服务器订阅）。
// 通过界面（控制面 /v1/access 接口）修改立即生效；直接改配置文件需要重启 cnetworkd。
type AccessControl struct {
	// Enabled 表示是否启用白名单。
	Enabled bool `yaml:"enabled" json:"enabled"`

	// Dynamic 表示是否订阅地址服务器上的动态白名单（使用端上报的 IP + 服务器上手动加的条目）。
	// 需要程序旁有已启用的 address-report.json：服务器地址、证书和上报密钥都取自那里。
	Dynamic bool `yaml:"dynamic,omitempty" json:"dynamic"`

	// DenyLAN 为 true 时不默认放行本机和局域网地址（127.0.0.0/8、10/8、172.16/12、192.168/16 等）。
	// 一般保持 false：局域网里的设备默认可信，路由器回环转发进来的连接来源也可能是局域网地址。
	DenyLAN bool `yaml:"denyLAN,omitempty" json:"denyLAN"`

	// Static 是固定放行的 IP 或网段，例如 203.0.113.7、198.51.100.0/24，可带备注。
	// 只在本机生效；需要统一管理、推送的条目请加在地址服务器上（cnet-addressd -allow-add）。
	// 可以在界面「访问白名单」页里增删，改完立即生效，不用重启。
	Static []StaticEntry `yaml:"static,omitempty" json:"static"`
}

// StaticEntry 是一条固定放行的 IP 或网段。
//
// 配置文件里两种写法都认：
//
//	static:
//	  - 203.0.113.7                       # 老写法：只有地址
//	  - cidr: 198.51.100.0/24             # 新写法：带备注
//	    note: 办公室
//
// 保存时没有备注的条目仍写成老写法，老配置文件改动最小。
type StaticEntry struct {
	// CIDR 是 IP 或网段。界面添加的条目会先规范化（单个 IP 写成 /32）。
	CIDR string `yaml:"cidr" json:"cidr"`
	// Note 是备注，只用于显示，例如「办公室」「手机热点」。
	Note string `yaml:"note,omitempty" json:"note,omitempty"`
}

// UnmarshalYAML 同时接受纯字符串（老写法）和 {cidr, note} 映射（新写法）。
func (e *StaticEntry) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		e.CIDR = n.Value
		e.Note = ""
		return nil
	}
	// 用别名类型解码映射，避免递归调用自己。
	type plain StaticEntry
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*e = StaticEntry(p)
	return nil
}

// MarshalYAML 没有备注时写成纯字符串，有备注时写成映射。
func (e StaticEntry) MarshalYAML() (any, error) {
	if e.Note == "" {
		return e.CIDR, nil
	}
	type plain StaticEntry
	return plain(e), nil
}

// StaticCIDRs 返回全部固定条目的地址部分（不含备注），给 access.Gate 用。
func (a AccessControl) StaticCIDRs() []string {
	out := make([]string, 0, len(a.Static))
	for _, e := range a.Static {
		out = append(out, e.CIDR)
	}
	return out
}

// MTProto 是 MTProto 代理入口的配置。
//
// MTProto（Telegram 自己的代理协议）只能给 Telegram 客户端用。
// 手机上的 Telegram 直接填这个入口，流量加密并伪装成访问某个正常网站的 TLS，
// 再由 cnetwork 转给上游代理（通常是本机 Clash Verge 的端口）出去。
// 和通道不同，它不绑定网卡：出口由上游代理决定。
type MTProto struct {
	// Enabled 表示是否启动这个入口。
	Enabled bool `yaml:"enabled"`

	// Listen 是监听地址，默认 0.0.0.0（所有网卡）。
	// 要从公网连就必须监听在非回环地址上；MTProto 自带加密和密钥校验，
	// 所以这里不像通道那样强制要求 auth。
	Listen string `yaml:"listen,omitempty"`

	// Port 是监听端口（TCP）。不能和任何通道的端口相同。
	// 从公网访问时，路由器上要把同一个端口映射到这台机器。
	Port int `yaml:"port,omitempty"`

	// Secret 是 MTProto 密钥，十六进制字符串。
	//
	// 格式：ee + 16 字节随机密钥 + 伪装域名的 ASCII 编码。
	// ee 表示 FakeTLS（把流量伪装成访问伪装域名的 TLS 连接）。
	// 它是唯一的凭据，拿到它就能用这个代理（但只能连 Telegram）。
	// 由界面「更换密钥」生成，一般不需要手填。
	Secret string `yaml:"secret,omitempty"`

	// Upstream 是上游代理地址，例如 socks5://127.0.0.1:7897（Clash Verge 的端口）。
	// 留空表示不经过上游，直接从系统默认路由连 Telegram 服务器。
	// 只支持 SOCKS5；可以带用户名密码：socks5://user:pass@host:port。
	Upstream string `yaml:"upstream,omitempty"`

	// PublicHost 是生成 tg:// 链接时填的服务器地址，通常是路由器上配的
	// 动态域名（DDNS）。留空时用动态 IP 上报得到的公网 IP ——
	// 但 IP 一变链接就失效，所以建议填域名。
	PublicHost string `yaml:"publicHost,omitempty"`
}

// MTProtoSecretPrefix 是 FakeTLS 密钥的首字节（十六进制）。
const MTProtoSecretPrefix = "ee"

// MTProtoSecretDomain 从密钥里取出伪装域名。密钥格式不对时返回空串。
func MTProtoSecretDomain(secret string) string {
	b, err := hex.DecodeString(secret)
	if err != nil || len(b) < 18 || b[0] != 0xee {
		return ""
	}
	return string(b[17:])
}

// validate 校验 MTProto 段并填充默认值。
//
// channelPorts 是所有通道占用的端口，MTProto 端口不能与它们重复
// （通道同时占用同号的 TCP 和 UDP 端口）。
// 完全没配置（全零值）时直接通过，不填任何默认值，保持配置文件原样。
func (m *MTProto) validate(channelPorts map[int]string) error {
	if *m == (MTProto{}) {
		return nil
	}
	if m.Listen == "" {
		m.Listen = "0.0.0.0"
	}
	if net.ParseIP(m.Listen) == nil {
		return fmt.Errorf("mtproto: 监听地址 %q 不是合法 IP", m.Listen)
	}
	if m.Port != 0 && (m.Port < 1 || m.Port > 65535) {
		return fmt.Errorf("mtproto: 端口 %d 无效", m.Port)
	}
	if m.Enabled && m.Port == 0 {
		return fmt.Errorf("mtproto: 启用时必须指定端口")
	}
	if id, ok := channelPorts[m.Port]; ok && m.Port != 0 {
		return fmt.Errorf("mtproto: 端口 %d 已被通道 %s 使用", m.Port, id)
	}

	// 密钥：ee + 16 字节密钥 + 至少 1 个字节的伪装域名。
	if m.Secret != "" {
		domain := MTProtoSecretDomain(m.Secret)
		if domain == "" {
			return fmt.Errorf("mtproto: 密钥格式错误（应为 ee 开头的十六进制 FakeTLS 密钥）")
		}
		if !validHostname(domain) {
			return fmt.Errorf("mtproto: 密钥中的伪装域名 %q 不合法", domain)
		}
	}
	if m.Enabled && m.Secret == "" {
		return fmt.Errorf("mtproto: 启用时必须有密钥")
	}

	// 上游：只接受 socks5 / socks5h，必须有 host:port，不能带路径和参数。
	if m.Upstream != "" {
		u, err := url.Parse(m.Upstream)
		if err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Hostname() == "" || u.Port() == "" ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("mtproto: 上游代理格式应为 socks5://主机:端口（可带 用户名:密码@）")
		}
	}

	// 对外地址：IP 或域名，不带协议和端口。
	if m.PublicHost != "" && net.ParseIP(m.PublicHost) == nil && !validHostname(m.PublicHost) {
		return fmt.Errorf("mtproto: 对外地址 %q 应为域名或 IP，不带 http:// 和端口", m.PublicHost)
	}
	return nil
}

// validHostname 粗略校验域名：只允许字母、数字、点和连字符，不以点或连字符开头结尾。
// 只用来挡住明显的输入错误（带协议、带端口、有空格），不做完整的 RFC 校验。
func validHostname(h string) bool {
	if h == "" || len(h) > 253 || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") ||
		strings.HasPrefix(h, "-") || strings.HasSuffix(h, "-") {
		return false
	}
	for _, c := range h {
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// Probe 控制公网出口探测。
type Probe struct {
	// Interval 是自动探测间隔。移动流量计费，默认取较保守的值。
	Interval Duration `yaml:"interval"`
	Endpoint string   `yaml:"endpoint"`
	Timeout  Duration `yaml:"timeout"`
}

// Match 描述如何定位一张网卡。
//
// 匹配优先级 usb > mac > ifname。移动设备必须用 usb，
// 因为 Android RNDIS 的 MAC 是随机的，重新插拔后 MAC 和
// 接口名 enx<mac> 都会变。见 DESIGN.md §6.5。
// json 标签不能省。控制面把 Match 直接编码进 /v1/settings 的响应里，
// 不写标签的话输出的是 Go 字段名（USB/MAC/Ifname），而界面按小写读，
// 于是网卡标注的标题永远显示成 "?"。
// 解码方向一直是好的 —— encoding/json 匹配字段名时不区分大小写。
type Match struct {
	USB    string `yaml:"usb,omitempty" json:"usb,omitempty"`
	MAC    string `yaml:"mac,omitempty" json:"mac,omitempty"`
	Ifname string `yaml:"ifname,omitempty" json:"ifname,omitempty"`
}

func (m Match) empty() bool {
	return m.USB == "" && m.MAC == "" && m.Ifname == ""
}

func (m Match) String() string {
	switch {
	case m.USB != "":
		return "usb=" + m.USB
	case m.MAC != "":
		return "mac=" + m.MAC
	case m.Ifname != "":
		return "ifname=" + m.Ifname
	}
	return "(空)"
}

// Kind 标记网卡的流量性质。
type Kind string

const (
	KindMetered   Kind = "metered"   // 限流量，需要配额告警
	KindUnlimited Kind = "unlimited" // 不限量
)

// Interface 是对一张网卡的人工标注。
type Interface struct {
	Match Match  `yaml:"match"`
	Label string `yaml:"label"`
	Kind  Kind   `yaml:"kind"`
	Quota *Quota `yaml:"quota,omitempty"`
}

// Quota 是限流量网卡的月度配额。
type Quota struct {
	// Monthly 支持 "50GB" / "500MB" 这类写法。
	Monthly Bytes `yaml:"monthly"`
	// WarnAt 是告警阈值百分比，如 80 表示用到 80% 时告警。
	WarnAt int `yaml:"warnAt"`
	// BillingDay 是账单起始日（1-28）。多数套餐不是 1 号结算。
	BillingDay int `yaml:"billingDay"`
}

// Channel 是一个通道定义。
type Channel struct {
	// DisableConnectionDetails disables in-memory routing metadata; aggregate traffic remains enabled.
	DisableConnectionDetails bool   `yaml:"disableConnectionDetails,omitempty"`
	ID                       string `yaml:"id"`

	// Bind 指定出口网卡：流量从哪张网卡发出去。
	Bind Match `yaml:"bind"`

	// Listen 是入站监听地址：谁能连进来。
	//
	// 与 Bind 是两张不同的网卡，不要混淆。中转场景下入站走 LAN 网卡、
	// 出站走手机网卡。手机 USB 网段是手机分配的私网，
	// 其他电脑根本访问不到，监听地址必须是 LAN 网卡的 IP。
	Listen string `yaml:"listen"`
	Port   int    `yaml:"port"`

	// UDPAdvertiseIP 为端口映射后的对外 IP 或 DDNS 域名；保留原字段名兼容配置。
	// 域名在运行时自动刷新，TCP/UDP 使用同一个 Port。
	// 留空则向 SOCKS5 客户端返回 TCP 连接的本地入站 IP。
	UDPAdvertiseIP string `yaml:"udpAdvertiseIP,omitempty"`

	Auth *Auth    `yaml:"auth,omitempty"`
	DNS  []string `yaml:"dns,omitempty"`

	// Route 是路由表策略：auto（默认，仅在网卡无默认路由时建）/ always / never。
	Route string `yaml:"route,omitempty"`

	Enabled bool `yaml:"enabled"`
}

// Auth 是通道的 Basic 认证凭据。
type Auth struct {
	Username string `yaml:"username"`
	// PasswordFile 指向一个仅含密码的文件。
	// 密码不写进主配置，便于把配置纳入版本管理而不泄露凭据。
	PasswordFile string `yaml:"passwordFile"`
	// Password 是明文密码，仅供测试；生产应使用 PasswordFile。
	Password string `yaml:"password,omitempty"`
}

// Resolve 读取实际密码。
func (a *Auth) Resolve() (string, error) {
	if a == nil {
		return "", nil
	}
	if a.PasswordFile != "" {
		b, err := os.ReadFile(a.PasswordFile)
		if err != nil {
			return "", fmt.Errorf("读取密码文件 %s: %w", a.PasswordFile, err)
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	return a.Password, nil
}

// Default 返回带合理默认值的配置。
func Default() Config {
	return Config{
		Probe: Probe{
			Interval: Duration(5 * time.Minute),
			Timeout:  Duration(15 * time.Second),
		},
	}
}

// Load 从文件读取配置并校验。
func Load(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("读取配置 %s: %w", path, err)
	}
	return Parse(b)
}

// Parse 解析并校验配置内容。
func Parse(b []byte) (Config, error) {
	cfg := Default()
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return Config{}, fmt.Errorf("解析配置: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Save 原子写回配置文件。
//
// 注意 yaml.Marshal 不保留注释 —— 一旦通过界面改过配置，
// 手写的注释就会丢失，所以这里补一段固定的文件头说明这件事。
func (c *Config) Save(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	body, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("序列化配置: %w", err)
	}

	const header = `# cnetwork 配置
#
# 本文件由 cnetwork 管理，通过界面修改后会被重写，手工添加的注释会丢失。
# 各字段含义见 DESIGN.md §5。
#
# 要点：
#   bind   = 流量从哪张网卡出去；listen = 谁能连进来，两者是不同的网卡
#   match  优先级 usb > mac > ifname，移动设备必须用 usb（MAC 会随插拔变化）
#   listen 为非回环地址时必须配置 auth

`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建配置目录: %w", err)
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append([]byte(header), body...), 0o644); err != nil {
		return fmt.Errorf("写入配置: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("提交配置: %w", err)
	}
	return nil
}

// Validate 校验配置的完整性与安全性。
func (c *Config) Validate() error {
	// 访问控制的固定条目必须都能解析；启用了但既没有动态也没有固定条目、还拒绝局域网，
	// 等于谁都连不进来，几乎一定是写错了。
	// 备注限制在一行、64 个字符以内：它会显示在界面和日志里。
	for _, e := range c.AccessControl.Static {
		if _, err := access.ParseCIDR(e.CIDR); err != nil {
			return fmt.Errorf("accessControl.static: %w", err)
		}
		if len([]rune(e.Note)) > 64 || strings.ContainsAny(e.Note, "\r\n") {
			return fmt.Errorf("accessControl.static: %s 的备注太长或包含换行", e.CIDR)
		}
	}
	if c.AccessControl.Enabled && !c.AccessControl.Dynamic && c.AccessControl.DenyLAN && len(c.AccessControl.Static) == 0 {
		return fmt.Errorf("accessControl: 启用了白名单但没有任何放行来源（dynamic、static 都为空且 denyLAN 为 true）")
	}

	if c.Probe.Interval <= 0 {
		c.Probe.Interval = Duration(5 * time.Minute)
	}
	if c.Probe.Timeout <= 0 {
		c.Probe.Timeout = Duration(15 * time.Second)
	}

	for i := range c.Interfaces {
		it := &c.Interfaces[i]
		if it.Match.empty() {
			return fmt.Errorf("interfaces[%d]: match 不能为空", i)
		}
		switch it.Kind {
		case "":
			it.Kind = KindUnlimited
		case KindMetered, KindUnlimited:
		default:
			return fmt.Errorf("interfaces[%d]: kind 取值无效 %q（可选 metered/unlimited）", i, it.Kind)
		}
		if it.Quota != nil {
			if it.Quota.WarnAt <= 0 || it.Quota.WarnAt > 100 {
				it.Quota.WarnAt = 80
			}
			if it.Quota.BillingDay < 1 || it.Quota.BillingDay > 28 {
				it.Quota.BillingDay = 1
			}
		}
	}

	seenID := map[string]bool{}
	seenPort := map[int]string{}
	for i := range c.Channels {
		ch := &c.Channels[i]
		if ch.ID == "" {
			return fmt.Errorf("channels[%d]: id 不能为空", i)
		}
		if seenID[ch.ID] {
			return fmt.Errorf("通道 id 重复: %s", ch.ID)
		}
		seenID[ch.ID] = true

		if ch.Bind.empty() {
			return fmt.Errorf("通道 %s: bind 不能为空", ch.ID)
		}
		if ch.Port < 1 || ch.Port > 65535 {
			return fmt.Errorf("通道 %s: 端口 %d 无效", ch.ID, ch.Port)
		}
		if other, ok := seenPort[ch.Port]; ok {
			return fmt.Errorf("通道 %s 与 %s 端口冲突: %d", ch.ID, other, ch.Port)
		}
		seenPort[ch.Port] = ch.ID

		if ch.Listen == "" {
			ch.Listen = "127.0.0.1"
		}
		ip := net.ParseIP(ch.Listen)
		if ip == nil {
			return fmt.Errorf("通道 %s: 监听地址 %q 不是合法 IP", ch.ID, ch.Listen)
		}
		if err := advertise.Validate(ch.UDPAdvertiseIP); err != nil {
			return fmt.Errorf("通道 %s: udpAdvertiseIP: %w", ch.ID, err)
		}

		// 非回环监听强制要求认证。中转场景下这些端口对整个局域网可见，
		// 无认证意味着同网段任何人都能用你的手机流量和固定区域出口。
		if !ip.IsLoopback() {
			if ch.Auth == nil || ch.Auth.Username == "" {
				return fmt.Errorf("通道 %s 监听在 %s（非回环），必须配置 auth", ch.ID, ch.Listen)
			}
			pass, err := ch.Auth.Resolve()
			if err != nil {
				return fmt.Errorf("通道 %s: %w", ch.ID, err)
			}
			if pass == "" {
				return fmt.Errorf("通道 %s: 认证密码为空", ch.ID)
			}
		}

		switch ch.Route {
		case "", "auto":
			ch.Route = "auto"
		case "always", "never":
		default:
			return fmt.Errorf("通道 %s: route 取值无效 %q（可选 auto/always/never）", ch.ID, ch.Route)
		}
	}

	// MTProto 端口要和通道端口错开，所以放在通道校验之后。
	if err := c.MTProto.validate(seenPort); err != nil {
		return err
	}
	return nil
}

// LabelFor 返回与给定网卡属性匹配的标注。
// 匹配优先级 usb > mac > ifname。
func (c *Config) LabelFor(usb, mac, ifname string) (Interface, bool) {
	var byMAC, byName *Interface
	for i := range c.Interfaces {
		it := &c.Interfaces[i]
		switch {
		case it.Match.USB != "" && usb != "" && strings.EqualFold(it.Match.USB, usb):
			return *it, true
		case it.Match.MAC != "" && mac != "" && strings.EqualFold(it.Match.MAC, mac):
			if byMAC == nil {
				byMAC = it
			}
		case it.Match.Ifname != "" && it.Match.Ifname == ifname:
			if byName == nil {
				byName = it
			}
		}
	}
	if byMAC != nil {
		return *byMAC, true
	}
	if byName != nil {
		return *byName, true
	}
	return Interface{}, false
}

// Duration 让 YAML 支持 "300s" / "5m" 这类写法。
type Duration time.Duration

func (d Duration) Std() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		var secs int64
		if err2 := n.Decode(&secs); err2 != nil {
			return fmt.Errorf("无法解析时长 %q", n.Value)
		}
		*d = Duration(time.Duration(secs) * time.Second)
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("无法解析时长 %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// Bytes 让 YAML 支持 "50GB" / "500MB" 这类写法。
type Bytes uint64

func (b *Bytes) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		var raw uint64
		if err2 := n.Decode(&raw); err2 != nil {
			return fmt.Errorf("无法解析容量 %q", n.Value)
		}
		*b = Bytes(raw)
		return nil
	}
	v, err := ParseBytes(s)
	if err != nil {
		return err
	}
	*b = Bytes(v)
	return nil
}

func (b Bytes) MarshalYAML() (any, error) { return FormatBytes(uint64(b)), nil }

// ParseBytes 解析 "50GB" / "500 MB" / "1024" 形式的容量。
func ParseBytes(s string) (uint64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	mult := uint64(1)
	for _, u := range []struct {
		suffix string
		mult   uint64
	}{
		{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10},
		{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1},
	} {
		if rest, ok := strings.CutSuffix(s, u.suffix); ok {
			s = strings.TrimSpace(rest)
			mult = u.mult
			break
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("无法解析容量 %q", s)
	}
	if f < 0 {
		return 0, fmt.Errorf("容量不能为负: %q", s)
	}
	return uint64(f * float64(mult)), nil
}

// FormatBytes 输出人类可读的容量。
func FormatBytes(n uint64) string {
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
