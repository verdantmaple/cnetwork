// Package hubclient 是访问地址服务器（cnet-addressd）的公共客户端代码。
//
// 三个程序共用它：
//   - cnetworkd：订阅访问白名单（allowlist/events）；
//   - cnet-allow-client：使用端定时上报自己的 IP（client-report）；
//   - cnet-receiver：Ubuntu 服务器上订阅 cnetwork 的入口地址（events），并顺便上报自己的 IP。
//
// 所有连接都满足同样的约束（和 internal/addressreport 一致）：
//   - 只走 IPv4：服务器只监听 IPv4，上报时也必须让服务器看到我们的 IPv4 出口；
//   - 不走任何代理（Proxy: nil）：上报的意义就是让服务器看到本机直连出口 IP，
//     走了代理服务器看到的就是代理的 IP，白名单就记错了；
//   - 只信任随部署分发的服务器证书（自签名），不使用系统根证书。
package hubclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

// ValidateServer 检查服务器地址：必须是 https://固定IPv4:端口，不带路径、认证或查询参数。
//
// 要求固定 IPv4 而不是域名：域名解析可能拿到 IPv6，上报的出口就和代理入口不是同一个了。
func ValidateServer(server string) error {
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("服务器地址必须是 https://IPv4:端口，不带路径、认证或查询参数")
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.Is4() {
		return fmt.Errorf("服务器地址请填写固定 IPv4")
	}
	return nil
}

// ValidateEndpoint 检查地址入口名：1-48 个小写字母、数字、- 或 _（与服务器端规则一致）。
func ValidateEndpoint(endpoint string) error {
	if endpoint == "" || len(endpoint) > 48 || strings.Trim(endpoint, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return fmt.Errorf("无效的入口名称 %q", endpoint)
	}
	return nil
}

// ValidateToken 检查令牌格式：64 位十六进制（32 字节随机数）。name 只用于错误提示。
func ValidateToken(name, token string) error {
	b, err := hex.DecodeString(token)
	if err != nil || len(b) != 32 {
		return fmt.Errorf("%s 必须为 64 位十六进制字符串", name)
	}
	return nil
}

// EndpointURL 拼出某个入口下的接口地址，例如 EndpointURL(server, "home", "/allowlist/events")。
// suffix 为空表示入口本身（读取当前地址快照）。
func EndpointURL(server, endpoint, suffix string) string {
	return strings.TrimRight(server, "/") + "/v1/endpoints/" + endpoint + suffix
}

// NewClient 创建访问地址服务器的 HTTPS 客户端。
//
// 参数：
//   - certFile：服务器证书（PEM），只信任它；
//   - timeout：整个请求的超时。订阅 SSE 长连接时传 0（不限时，由 Stream 自己做空闲检测）。
//
// 每个请求都用新的 TCP 连接（DisableKeepAlives）：上报时服务器要看到本机此刻的出口 IP，
// 复用旧连接会一直看到旧 IP；对订阅来说一条连接本来就只发一个请求，没有影响。
//
// 失败：证书文件读不到或不是有效 PEM 时返回错误。
func NewClient(certFile string, timeout time.Duration) (*http.Client, error) {
	pem, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("无法读取服务器证书 %s: %w", certFile, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("服务器证书 %s 无效", certFile)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		ForceAttemptHTTP2: false,
		// 强制 IPv4，原因见包注释。
		DialContext: func(ctx context.Context, _ string, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
		TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  5 * time.Second,
		MaxResponseHeaderBytes: 8192,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		// 服务器从不重定向；收到重定向说明连错了地方，不跟随。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// HTTPError 是服务器返回非 200 时的错误，带状态码，调用方可据此区分认证失败和临时故障。
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("服务器返回 HTTP %d", e.Status)
	}
	return fmt.Sprintf("服务器返回 HTTP %d: %s", e.Status, e.Body)
}

// readErrorBody 读取错误响应体的前 200 字节（服务器的错误响应是 {"error":"..."}，不含敏感信息）。
func readErrorBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 200))
	return strings.TrimSpace(string(b))
}

// Do 发一个带 Bearer 令牌的请求，返回 200 响应的正文（最多 64KB）。
//
// 参数 method 为 GET 或 POST；POST 时发送 "{}" 作为请求体（服务器只接受空体或 {}）。
// 失败：网络错误原样返回；非 200 返回 *HTTPError。
func Do(ctx context.Context, client *http.Client, method, url, token string) ([]byte, error) {
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, &HTTPError{Status: res.StatusCode, Body: readErrorBody(res.Body)}
	}
	return io.ReadAll(io.LimitReader(res.Body, 64<<10))
}

// ErrStreamIdle 表示订阅连接太久没有收到任何数据（服务器每 15 秒必推一次心跳）。
var ErrStreamIdle = errors.New("订阅连接超过 45 秒没有收到数据")

// streamIdleTimeout 是 SSE 连接的空闲上限。服务器心跳间隔 15 秒，留 3 倍余量。
// 网络断了（比如本机换 IP）TCP 不一定马上报错，靠这个尽快发现并重连。
const streamIdleTimeout = 45 * time.Second

// maxEventBytes 是单个 SSE 事件 data 的上限。名单最多几百条，64KB 足够。
const maxEventBytes = 64 << 10

// Stream 订阅一个 SSE 接口，每收到一个完整事件就调用一次 onEvent(事件名, data)。
//
// 返回条件（总是返回非 nil 错误，调用方负责等一会儿再重连）：
//   - ctx 取消：返回 ctx.Err()；
//   - 服务器返回非 200：返回 *HTTPError；
//   - 连接断开或 45 秒没有数据：返回对应错误或 ErrStreamIdle；
//   - onEvent 返回错误：原样返回（例如数据校验失败，断开重连比继续用可疑数据安全）。
//
// 只解析本项目服务器会发的字段：event 和 data（单行），忽略 id 和注释行。
func Stream(parent context.Context, client *http.Client, url, token string, onEvent func(event string, data []byte) error) error {
	// ctx 只会被两种情况取消：parent 取消（程序退出），或下面的空闲计时器到期。
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return &HTTPError{Status: res.StatusCode, Body: readErrorBody(res.Body)}
	}

	// 空闲检测：每收到一行就重置计时器；计时器到期就取消请求，让下面的读取立即返回。
	idle := time.AfterFunc(streamIdleTimeout, cancel)
	defer idle.Stop()

	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 4096), maxEventBytes+1024)
	event, data := "", []byte(nil)
	for sc.Scan() {
		idle.Reset(streamIdleTimeout)
		line := sc.Text()
		switch {
		case line == "":
			// 空行表示一个事件结束。
			if data != nil {
				if err := onEvent(event, data); err != nil {
					return err
				}
			}
			event, data = "", nil
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = []byte(strings.TrimPrefix(line, "data: "))
		}
	}
	// 先判断是不是程序退出；不是的话 ctx 被取消只可能是空闲计时器触发的。
	if err := parent.Err(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ErrStreamIdle
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("订阅连接被服务器关闭")
}
