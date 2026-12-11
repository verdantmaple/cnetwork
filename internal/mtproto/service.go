// Package mtproto 在 cnetwork 里提供一个 Telegram 专用的 MTProto 代理入口。
//
// 用途：手机上的 Telegram 直接填这个入口（tg:// 链接），不用开 VPN 就能一直连着。
// 链路是：
//
//	手机 Telegram ──MTProto(FakeTLS 加密)──> 本入口 ──SOCKS5──> 上游(Clash Verge) ──> Telegram 服务器
//
// 协议实现完全交给开源库 mtg（github.com/9seconds/mtg，MIT 许可），
// 本包只负责：按配置启动/停止、把出站接到上游 SOCKS5、统计连接与流量、
// 生成 tg:// 链接。不自己写任何加密代码。
//
// 术语：
//   - MTProto：Telegram 自己的通信协议，这里指它的代理模式。
//   - FakeTLS：把代理流量伪装成访问某个正常网站（伪装域名）的 TLS 连接；
//     密钥以 ee 开头即表示 FakeTLS。
//   - 域名前置（domain fronting）：密钥不对的连接（扫描器、探测）会被原样
//     转给伪装域名的真实网站，探测者看到的就是一个普通 HTTPS 站点。
package mtproto

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/9seconds/mtg/v2/antireplay"
	"github.com/9seconds/mtg/v2/ipblocklist"
	"github.com/9seconds/mtg/v2/mtglib"
	mtgnet "github.com/9seconds/mtg/v2/network/v2"

	"cnetwork/internal/access"
	"cnetwork/internal/config"
)

// DefaultDomain 是生成新密钥时默认使用的伪装域名。
//
// 选一个全球可达、几乎不会被封、本身就是 HTTPS 的大站。
// 密钥不对的连接会被转给它，所以它必须真实可访问（经由上游代理访问）。
const DefaultDomain = "www.microsoft.com"

// DefaultPort 是首次启用时建议的端口。
const DefaultPort = 29992

// NewSecret 生成一个新的 FakeTLS 密钥（十六进制字符串）。
//
// 参数 domain 是伪装域名，为空时用 DefaultDomain。
// 密钥里的 16 字节随机数来自 crypto/rand（mtglib.GenerateSecret 内部实现）。
func NewSecret(domain string) string {
	if domain == "" {
		domain = DefaultDomain
	}
	return mtglib.GenerateSecret(domain).Hex()
}

// Status 是对外（控制面 / 界面）暴露的运行状态。
type Status struct {
	// 配置部分（直接来自 config.MTProto，Secret 除外）
	Enabled    bool   `json:"enabled"`
	Listen     string `json:"listen"`
	Port       int    `json:"port"`
	Upstream   string `json:"upstream"`
	PublicHost string `json:"publicHost"`
	// Domain 是密钥里的伪装域名。
	Domain string `json:"domain"`

	// Secret 是完整密钥。
	//
	// 这是唯一的凭据，但界面必须能显示和复制它（它本来就要原样发给手机）。
	// 控制面只监听本机 Unix socket，并由 GUI 令牌保护，不对网络开放。
	Secret string `json:"secret"`

	// 运行部分
	Running   bool      `json:"running"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"startedAt,omitzero"`

	// 链接部分
	// LinkHost 是链接里填的服务器地址；LinkHostSource 说明它从哪来：
	// "publicHost"（配置的域名）、"reportIP"（动态 IP 上报的当前 IP）、""（无可用地址）。
	LinkHost       string `json:"linkHost"`
	LinkHostSource string `json:"linkHostSource"`
	// Link 是 tg:// 链接，手机上点开即可导入；WebLink 是等价的 https://t.me/ 链接，
	// 在聊天软件里发送时可以点击。
	Link    string `json:"link,omitempty"`
	WebLink string `json:"webLink,omitempty"`

	Stats Stats `json:"stats"`
}

// Service 管理 MTProto 入口的生命周期。并发安全。
type Service struct {
	mu sync.Mutex

	// cfg 是当前生效的配置。
	cfg config.MTProto
	// proxy / ln 只在运行中时非 nil。
	proxy *mtglib.Proxy
	ln    net.Listener
	// serveDone 在 proxy.Serve 返回后关闭，Stop 用它等待接收循环真正退出。
	serveDone chan struct{}
	startedAt time.Time
	// errMsg 是最近一次启动失败的原因，启动成功后清空。
	errMsg string

	// stats 跨重启保留（daemon 生命周期内累计），改配置重启入口不清零。
	stats *statsCollector

	// publicIP 返回动态 IP 上报得到的当前公网 IP，用于生成链接。
	// 可以为 nil（没有启用上报）。
	publicIP func() string

	// gate 是来源 IP 白名单，nil 表示不启用。由 SetAccessGate 在启动入口前设置。
	gate *access.Gate
}

// SetAccessGate 设置来源 IP 白名单，下次（重新）启动入口时生效。传 nil 表示不启用。
func (s *Service) SetAccessGate(g *access.Gate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate = g
}

// New 创建服务，不启动。publicIP 可以为 nil。
func New(publicIP func() string) *Service {
	return &Service{stats: newStatsCollector(), publicIP: publicIP}
}

// Apply 按新配置重启入口。
//
// 流程：先停掉旧入口，再在 cfg.Enabled 时按新配置启动。
// 返回值是启动失败的原因（端口被占用、上游地址无效等）；失败时入口保持停止，
// 原因同时记在状态里供界面显示。配置本身已经由调用方保存，这里不负责落盘。
//
// 停止旧入口会断开所有正在使用的 Telegram 连接，Telegram 客户端会自动重连。
func (s *Service) Apply(cfg config.MTProto) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.stopLocked()
	s.cfg = cfg
	s.errMsg = ""
	if !cfg.Enabled {
		return nil
	}
	if err := s.startLocked(); err != nil {
		s.errMsg = err.Error()
		log.Printf("MTProto 入口启动失败：%v", err)
		return err
	}
	log.Printf("MTProto 入口已启动：%s（上游 %s）", net.JoinHostPort(cfg.Listen, strconv.Itoa(cfg.Port)), upstreamLabel(cfg.Upstream))
	return nil
}

// Stop 停止入口。daemon 退出时调用。
func (s *Service) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLocked()
}

// startLocked 按 s.cfg 启动入口。调用方必须持有 s.mu。
func (s *Service) startLocked() error {
	secret, err := mtglib.ParseSecret(s.cfg.Secret)
	if err != nil {
		return fmt.Errorf("密钥无效: %w", err)
	}

	// 出站网络。基础网络负责直连（含 DNS），上游配置了 SOCKS5 时在外面再包一层。
	//
	// 注意 mtg 的一个固定行为：连 Telegram 服务器走这里的 network（即上游），
	// 但「域名前置」（把探测连接转给伪装域名）用的是 NativeDialer，总是直连，
	// 不经过上游。这些只是扫描器/密钥错误的连接，流量很小，直连反而更像一个
	// 真实网站；只是要知道它们走的是系统默认路由。
	//
	// DNS 用系统解析器：经过 SOCKS5 上游时域名交给上游解析（x/net/proxy 会把
	// 域名原样发给 SOCKS5 服务器），本地解析只在「无上游直连」时才会用到。
	// Telegram 数据中心地址是写死在 mtg 里的 IP，不需要解析。
	base := mtgnet.New(nil, "", 10*time.Second, 30*time.Second, 5*time.Minute, net.KeepAliveConfig{Enable: true})
	var network mtglib.Network = base
	if s.cfg.Upstream != "" {
		u, err := url.Parse(s.cfg.Upstream)
		if err != nil {
			return fmt.Errorf("上游代理地址无效: %w", err)
		}
		proxied, err := mtgnet.NewProxyNetwork(base, u)
		if err != nil {
			return fmt.Errorf("上游代理地址无效: %w", err)
		}
		network = proxied
	}

	opts := mtglib.ProxyOpts{
		Secret:  secret,
		Network: network,
		// 防重放：记住见过的握手，同一个握手包被重放时当作探测处理。
		// 用 mtg 推荐的默认大小（约 1MB 内存）。
		AntiReplayCache: antireplay.NewStableBloomFilter(antireplay.DefaultStableBloomFilterMaxSize, antireplay.DefaultStableBloomFilterErrorRate),
		IPBlocklist:     ipblocklist.NewNoop(),
		// 允许名单必须给一个「全部允许」的实现。
		// 注意不能用 ipblocklist.NewNoop()：它的 Contains 永远返回 false，
		// 放在允许名单位置上等于拒绝所有连接。
		IPAllowlist: allowAll{},
		EventStream: s.stats,
		Logger:      newLogger(s.stats),

		// Telegram 服务器优先走 IPv4：上游 Clash 和家庭网络未必有可用的 IPv6，
		// mtg 默认的 prefer-ipv6 在这种环境下会先失败一次再回退，拖慢连接。
		PreferIP: "prefer-ipv4",
		// FakeTLS 握手里带客户端时间戳，和本机时间相差超过这个值就当作探测拒绝。
		// mtg 默认 3 秒，对手机和 Windows 的时钟误差太严格，放宽到 30 秒；
		// 重放由上面的防重放缓存兜底。
		TolerateTimeSkewness: 30 * time.Second,
		// 未知数据中心编号时随便选一个可用的，而不是拒绝 ——
		// Telegram 任何数据中心都能处理请求，只是延迟不同。
		AllowFallbackOnUnknownDC: true,
		// 并发上限：个人使用远远到不了，设上限是为了被扫描时不至于耗尽资源。
		Concurrency: 512,
	}
	proxy, err := mtglib.NewProxy(opts)
	if err != nil {
		return fmt.Errorf("创建 MTProto 代理失败: %w", err)
	}

	addr := net.JoinHostPort(s.cfg.Listen, strconv.Itoa(s.cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		proxy.Shutdown()
		return fmt.Errorf("监听 %s 失败（端口可能被占用）: %w", addr, err)
	}
	// 加上来源 IP 白名单检查（gate 为 nil 时原样返回）。
	// 在 FakeTLS 握手之前就拦下，扫描器连伪装网站的证书都看不到。
	ln = s.gate.Wrap(ln, "mtproto")

	s.proxy = proxy
	s.ln = ln
	s.startedAt = time.Now()
	done := make(chan struct{})
	s.serveDone = done
	go func() {
		defer close(done)
		// Serve 只在监听器关闭（正常停止）或接收出错时返回。
		// 正常停止时 Stop 会先关监听器，这里返回的错误可以忽略。
		_ = proxy.Serve(ln)
	}()
	return nil
}

// stopLocked 停止入口。调用方必须持有 s.mu。没在运行时什么都不做。
//
// 顺序很重要：必须先关监听器，再调用 proxy.Shutdown。
// Shutdown 会等待包括接收循环在内的所有协程退出，而接收循环卡在 Accept 上，
// 不先关监听器它永远不会返回，Shutdown 就会一直等下去（mtg 自己的命令行也是这个顺序）。
func (s *Service) stopLocked() {
	if s.proxy == nil {
		return
	}
	_ = s.ln.Close()
	s.proxy.Shutdown()
	<-s.serveDone
	s.proxy, s.ln, s.serveDone = nil, nil, nil
	s.startedAt = time.Time{}
	log.Print("MTProto 入口已停止")
}

// Status 返回当前状态，包括生成好的 tg:// 链接。
func (s *Service) Status() Status {
	s.mu.Lock()
	cfg := s.cfg
	st := Status{
		Enabled:    cfg.Enabled,
		Listen:     cfg.Listen,
		Port:       cfg.Port,
		Upstream:   cfg.Upstream,
		PublicHost: cfg.PublicHost,
		Domain:     config.MTProtoSecretDomain(cfg.Secret),
		Secret:     cfg.Secret,
		Running:    s.proxy != nil,
		Error:      s.errMsg,
		StartedAt:  s.startedAt,
	}
	s.mu.Unlock()

	st.Stats = s.stats.snapshot()

	// 链接地址：优先用配置的域名（IP 变了也不用重新导入），
	// 其次用动态 IP 上报得到的当前公网 IP。
	switch {
	case cfg.PublicHost != "":
		st.LinkHost, st.LinkHostSource = cfg.PublicHost, "publicHost"
	case s.publicIP != nil && s.publicIP() != "":
		st.LinkHost, st.LinkHostSource = s.publicIP(), "reportIP"
	}
	if st.LinkHost != "" && cfg.Secret != "" && cfg.Port != 0 {
		st.Link, st.WebLink = BuildLinks(st.LinkHost, cfg.Port, cfg.Secret)
	}
	return st
}

// BuildLinks 生成 Telegram 代理链接。
//
// 返回 tg://proxy?... 和 https://t.me/proxy?... 两种形式，内容相同：
// 前者在手机上点开直接进 Telegram，后者在聊天软件里能显示成可点击链接。
func BuildLinks(host string, port int, secret string) (tg, web string) {
	q := url.Values{}
	q.Set("server", host)
	q.Set("port", strconv.Itoa(port))
	q.Set("secret", secret)
	// url.Values.Encode 会按键名排序，结果是 port、secret、server 的顺序，Telegram 不在乎顺序。
	enc := q.Encode()
	return "tg://proxy?" + enc, "https://t.me/proxy?" + enc
}

// upstreamLabel 把上游地址转成日志里显示的文字：去掉用户名密码，空值写成「直连」。
func upstreamLabel(raw string) string {
	if raw == "" {
		return "无，直连"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "（格式错误）"
	}
	u.User = nil
	return u.String()
}

// allowAll 是「允许所有 IP」的允许名单实现。
type allowAll struct{}

func (allowAll) Contains(net.IP) bool { return true }
func (allowAll) Run(time.Duration)    {}
func (allowAll) Shutdown()            {}

// TestUpstream 检查上游 SOCKS5 代理能不能真正连通 Telegram。
//
// 只建一条 TCP 连接是不够的：Clash 这类代理收到 SOCKS5 CONNECT 后会先回复「成功」
// 再去连目标，所以「连上了」只能说明 Clash 端口开着。
// 这里改为经上游请求 Telegram 官方的 https://core.telegram.org/getProxyConfig
// （MTProto 代理用来获取数据中心列表的公开接口，无需登录），
// 读到包含 proxy_for 的响应才算通，返回的耗时就是一次完整往返的时间。
// 上游为空时测试直连。超时 10 秒。
// 用途：界面上「测试上游」按钮，帮用户确认 Clash 端口和规则是否可用。
func TestUpstream(ctx context.Context, upstream string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	base := mtgnet.New(nil, "", 8*time.Second, 10*time.Second, time.Minute, net.KeepAliveConfig{Enable: true})
	var network mtglib.Network = base
	if upstream != "" {
		u, err := url.Parse(upstream)
		if err != nil {
			return 0, fmt.Errorf("上游代理地址无效: %w", err)
		}
		proxied, err := mtgnet.NewProxyNetwork(base, u)
		if err != nil {
			return 0, fmt.Errorf("上游代理地址无效: %w", err)
		}
		network = proxied
	}
	client := network.MakeHTTPClient(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, testUpstreamURL, nil)
	if err != nil {
		return 0, err
	}
	start := time.Now()
	res, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("经上游访问 Telegram 失败（检查 Clash 端口是否开启、规则是否放行 Telegram）: %w", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "proxy_for") {
		return 0, fmt.Errorf("经上游访问 Telegram 得到异常响应（HTTP %d），上游可能把请求转到了错误的地方", res.StatusCode)
	}
	return time.Since(start), nil
}

// testUpstreamURL 是上游测试请求的地址，测试里会替换成本地服务器。
var testUpstreamURL = "https://core.telegram.org/getProxyConfig"
