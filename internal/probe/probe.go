// Package probe 探测出口的公网 IP 及其归属信息。
//
// 探测优先通过通道自己的代理端口发起，这样验证的是用户实际会走的完整路径；
// 失败时退回"直接绑定网卡"再试一次，用于区分"网卡不通"和"代理逻辑有问题"。
// 见 DESIGN.md §6.3。
package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// DefaultEndpoint 显式列出所需字段，减少传输量。
// mobile/proxy/hosting 三个布尔字段有实际用处：
// mobile 可用于自动预标注限流量网卡，proxy/hosting 则提示该出口
// 会被很多网站和在线服务按代理或机房 IP 对待。
const DefaultEndpoint = "http://ip-api.com/json?fields=status,message,country,countryCode,city,isp,org,as,mobile,proxy,hosting,query"

// Result 是一次探测的结果。
type Result struct {
	IP          string    `json:"ip"`
	Country     string    `json:"country"`
	CountryCode string    `json:"countryCode"`
	City        string    `json:"city"`
	ISP         string    `json:"isp"`
	Org         string    `json:"org"`
	AS          string    `json:"as"`
	Mobile      bool      `json:"mobile"`
	Proxy       bool      `json:"proxy"`
	Hosting     bool      `json:"hosting"`
	At          time.Time `json:"at"`

	// Via 记录这次探测走的路径："proxy" 或 "direct"。
	// 两者结果不一致意味着代理逻辑有问题，值得在 UI 上提示。
	Via string `json:"via"`
}

// String 返回适合单行展示的摘要。
func (r Result) String() string {
	s := r.IP
	if r.Country != "" {
		s += " · " + r.Country
		if r.City != "" {
			s += " " + r.City
		}
	}
	if r.ISP != "" {
		s += " · " + r.ISP
	}
	var tags string
	if r.Mobile {
		tags += " [移动网络]"
	}
	if r.Proxy {
		tags += " [代理]"
	}
	if r.Hosting {
		tags += " [机房]"
	}
	return s + tags
}

// apiResponse 对应 ip-api.com 的返回结构。
type apiResponse struct {
	Status      string `json:"status"`
	Message     string `json:"message"`
	Query       string `json:"query"`
	Country     string `json:"country"`
	CountryCode string `json:"countryCode"`
	City        string `json:"city"`
	ISP         string `json:"isp"`
	Org         string `json:"org"`
	AS          string `json:"as"`
	Mobile      bool   `json:"mobile"`
	Proxy       bool   `json:"proxy"`
	Hosting     bool   `json:"hosting"`
}

// Do 用给定的 client 执行一次探测。
func Do(ctx context.Context, client *http.Client, endpoint, via string) (Result, error) {
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Result{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("探测请求失败: %w", err)
	}
	defer resp.Body.Close()

	// 限制读取大小，避免探测端点返回异常内容时占满内存。
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return Result{}, fmt.Errorf("读取探测响应: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("探测端点返回 %d", resp.StatusCode)
	}

	var ar apiResponse
	if err := json.Unmarshal(body, &ar); err != nil {
		return Result{}, fmt.Errorf("解析探测响应: %w", err)
	}
	if ar.Status != "success" {
		msg := ar.Message
		if msg == "" {
			msg = ar.Status
		}
		return Result{}, fmt.Errorf("探测端点报错: %s", msg)
	}

	return Result{
		IP:          ar.Query,
		Country:     ar.Country,
		CountryCode: ar.CountryCode,
		City:        ar.City,
		ISP:         ar.ISP,
		Org:         ar.Org,
		AS:          ar.AS,
		Mobile:      ar.Mobile,
		Proxy:       ar.Proxy,
		Hosting:     ar.Hosting,
		At:          time.Now(),
		Via:         via,
	}, nil
}

// ViaProxy 通过指定的代理地址探测，验证的是完整链路。
func ViaProxy(ctx context.Context, proxyAddr, username, password, endpoint string, timeout time.Duration) (Result, error) {
	u := &url.URL{Scheme: "http", Host: proxyAddr}
	if username != "" {
		u.User = url.UserPassword(username, password)
	}
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(u),
			DisableKeepAlives: true,
		},
	}
	return Do(ctx, client, endpoint, "proxy")
}

// ViaDialer 直接用绑定网卡的拨号器探测，绕开代理逻辑。
// 用于在 ViaProxy 失败后判断问题出在网卡还是代理。
func ViaDialer(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), endpoint string, timeout time.Duration) (Result, error) {
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:       dial,
			DisableKeepAlives: true,
		},
	}
	return Do(ctx, client, endpoint, "direct")
}
