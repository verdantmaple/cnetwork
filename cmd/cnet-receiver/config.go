package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"cnetwork/internal/clientreport"
	"cnetwork/internal/hubclient"
)

// Config 是接收端配置（receiver.json）。
type Config struct {
	// Server 是地址服务器，例如 https://11.22.44.134:58119。
	Server string `json:"server"`
	// Endpoint 是地址入口名，一般为 home。
	Endpoint string `json:"endpoint"`
	// ReadToken 是只读密钥：用来订阅 cnetwork 的公网入口地址（与 Clash 同步程序用的是同一种密钥）。
	ReadToken string `json:"readToken"`
	// CertificateFile 是服务器证书。相对路径按配置文件所在目录展开。
	CertificateFile string `json:"certificateFile"`
	// ProxyPort 是 cnetwork 对外的代理端口，用来核对服务器推来的地址，默认 29991。
	ProxyPort int `json:"proxyPort,omitempty"`

	// StateFile 是当前地址文件，地址变化时原子写入，供需要知道真实 IP 的程序读取。
	// 默认 /var/lib/cnet-receiver/current.json。
	StateFile string `json:"stateFile,omitempty"`

	// Forward 是本机固定转发端口，留空表示不启用。
	Forward *ForwardConfig `json:"forward,omitempty"`

	// OnChange 是地址变化时执行的命令（数组形式：程序路径 + 参数，不经过 shell），可选。
	// 新地址通过环境变量传入：CNET_IP、CNET_PORT、CNET_VERSION、CNET_ONLINE。
	OnChange []string `json:"onChange,omitempty"`

	// Report 是本机的 IP 上报设置，可选。填了就顺便把本机 IP 上报进 cnetwork 的白名单。
	// 服务器地址、入口和证书沿用上面的设置，这里只填设备令牌和间隔。
	Report *ReportConfig `json:"report,omitempty"`
}

// ForwardConfig 是本机转发端口设置。
type ForwardConfig struct {
	// Listen 是本机监听地址，例如 127.0.0.1:29991。只允许回环地址，原因见 Validate。
	Listen string `json:"listen"`
	// Username / Password 是 cnetwork 通道的代理账号，可选，要么都填要么都不填。
	//
	// 不填：纯转发，本机程序自己带账号密码连代理（原来的行为）。
	// 填了：接收端替本机程序登录 cnetwork —— 本机程序把代理写成 127.0.0.1:29991、不带账号密码，
	// 接收端在 HTTP 请求里补上认证头，SOCKS5 则由接收端和 cnetwork 完成用户名密码认证。
	// 代价：这台机器上任何程序都能不带密码用这个端口，所以只适合自己独占的机器。
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// HasAuth 报告是否配置了代理账号（接收端代为认证）。
func (f ForwardConfig) HasAuth() bool {
	return f.Username != "" || f.Password != ""
}

// ReportConfig 是本机 IP 上报设置。
type ReportConfig struct {
	// DeviceToken 是本机的设备令牌（服务器上 cnet-addressd -device-add 生成）。
	DeviceToken string `json:"deviceToken"`
	// IntervalSeconds 是上报间隔，2–60 秒，默认 3。
	IntervalSeconds int `json:"intervalSeconds,omitempty"`
}

// ClientReportConfig 把接收端配置转换成上报循环需要的配置。Report 为 nil 时不应调用。
func (c Config) ClientReportConfig() clientreport.Config {
	return clientreport.Config{
		Server:          c.Server,
		Endpoint:        c.Endpoint,
		DeviceToken:     c.Report.DeviceToken,
		CertificateFile: c.CertificateFile,
		IntervalSeconds: c.Report.IntervalSeconds,
	}
}

// LoadConfig 读取并校验配置文件。
//
// 文件只能有一个 JSON 对象，不允许未知字段（字段名写错会直接报错，而不是被悄悄忽略）。
func LoadConfig(path string) (Config, error) {
	var c Config
	f, err := os.Open(path)
	if err != nil {
		return c, fmt.Errorf("打开配置文件 %s 失败: %w", path, err)
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 16384))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("配置文件 %s 格式错误: %w", path, err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return c, fmt.Errorf("配置文件 %s 只能包含一个 JSON 对象", path)
	}
	if c.CertificateFile != "" && !filepath.IsAbs(c.CertificateFile) {
		c.CertificateFile = filepath.Join(filepath.Dir(path), c.CertificateFile)
	}
	if err := c.Validate(); err != nil {
		return c, fmt.Errorf("配置文件 %s 有误: %w", path, err)
	}
	return c, nil
}

// Validate 检查配置并填默认值。
func (c *Config) Validate() error {
	if err := hubclient.ValidateServer(c.Server); err != nil {
		return err
	}
	if c.Endpoint == "" {
		c.Endpoint = "home"
	}
	if err := hubclient.ValidateEndpoint(c.Endpoint); err != nil {
		return err
	}
	if err := hubclient.ValidateToken("readToken", c.ReadToken); err != nil {
		return err
	}
	if c.CertificateFile == "" {
		return fmt.Errorf("缺少服务器证书 certificateFile")
	}
	if c.ProxyPort == 0 {
		c.ProxyPort = 29991
	}
	if c.ProxyPort < 1 || c.ProxyPort > 65535 {
		return fmt.Errorf("proxyPort 无效")
	}
	if c.StateFile == "" {
		c.StateFile = "/var/lib/cnet-receiver/current.json"
	}
	if !filepath.IsAbs(c.StateFile) {
		return fmt.Errorf("stateFile 必须是绝对路径")
	}
	if c.Forward != nil {
		// 转发端口只能监听回环地址。
		// 原因：转发出去的连接在 cnetwork 看来来自本服务器的公网 IP（它在白名单里），
		// 如果监听在公网或内网地址上，别人就能借这个端口绕过 cnetwork 的白名单。
		host, port, err := net.SplitHostPort(c.Forward.Listen)
		if err != nil || port == "" || port == "0" {
			return fmt.Errorf("forward.listen 格式应为 127.0.0.1:端口")
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.IsLoopback() {
			return fmt.Errorf("forward.listen 只能监听回环地址（127.0.0.1 或 ::1），否则别人能借它绕过白名单")
		}
		// 代理账号：要么都填要么都不填。
		// 长度上限 255 字节来自 SOCKS5 用户名密码认证（RFC 1929，长度字段只有一个字节）；
		// 用户名不能含冒号，因为 HTTP Basic 认证用第一个冒号分隔用户名和密码；
		// 不允许控制字符（换行等），避免拼进 HTTP 头时出问题。
		if c.Forward.HasAuth() {
			if c.Forward.Username == "" || c.Forward.Password == "" {
				return fmt.Errorf("forward.username 和 forward.password 要么都填，要么都不填")
			}
			if len(c.Forward.Username) > 255 || len(c.Forward.Password) > 255 {
				return fmt.Errorf("forward.username / forward.password 最长 255 字节")
			}
			if strings.Contains(c.Forward.Username, ":") {
				return fmt.Errorf("forward.username 不能包含冒号")
			}
			if hasControlChar(c.Forward.Username) || hasControlChar(c.Forward.Password) {
				return fmt.Errorf("forward.username / forward.password 不能包含换行等控制字符")
			}
		}
	}
	if len(c.OnChange) > 0 && !filepath.IsAbs(c.OnChange[0]) {
		return fmt.Errorf("onChange 的第一项必须是程序的绝对路径")
	}
	if c.Report != nil {
		rc := c.ClientReportConfig()
		if err := rc.Validate(); err != nil {
			return fmt.Errorf("report: %w", err)
		}
		// Validate 会填默认间隔，写回去。
		c.Report.IntervalSeconds = rc.IntervalSeconds
	}
	return nil
}

// hasControlChar 报告字符串里有没有 ASCII 控制字符（0x00–0x1F 和 0x7F）。
func hasControlChar(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return true
		}
	}
	return false
}
