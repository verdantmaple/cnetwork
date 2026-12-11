// Package clientreport 实现使用端的 IP 上报循环：每隔几秒用设备令牌请求一次地址服务器的
// client-report 接口，服务器把这次连接的来源 IP 记为本设备当前 IP，加进 cnetwork 的访问白名单。
//
// 使用者：
//   - cmd/cnet-allow-client：独立的上报程序，装在 Windows / Ubuntu 使用端上；
//   - cmd/cnet-receiver：Ubuntu 服务器上的接收端，顺便上报自己的 IP。
//
// 这个循环本身不需要知道自己的 IP：服务器看到的来源地址就是答案，返回值里会带回来，仅用于日志。
package clientreport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"cnetwork/internal/hubclient"
)

// Config 是上报参数。
type Config struct {
	// Server 是地址服务器，例如 https://11.22.44.134:58119。
	Server string `json:"server"`
	// Endpoint 是地址入口名，一般为 home。
	Endpoint string `json:"endpoint"`
	// DeviceToken 是本设备的令牌（服务器上 cnet-addressd -device-add 生成，64 位十六进制）。
	DeviceToken string `json:"deviceToken"`
	// CertificateFile 是服务器证书路径。相对路径由调用方按配置文件所在目录展开。
	CertificateFile string `json:"certificateFile"`
	// IntervalSeconds 是上报间隔，2–60 秒，默认 3。
	// 间隔越短，IP 变化后被拒绝的空窗越短；服务器端每台设备限速每秒 1 次，2 秒是安全下限。
	IntervalSeconds int `json:"intervalSeconds,omitempty"`
}

// Validate 检查配置并填默认值（IntervalSeconds 为 0 时设为 3）。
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
	if err := hubclient.ValidateToken("deviceToken", c.DeviceToken); err != nil {
		return err
	}
	if c.CertificateFile == "" {
		return fmt.Errorf("缺少服务器证书 certificateFile")
	}
	if c.IntervalSeconds == 0 {
		c.IntervalSeconds = 3
	}
	if c.IntervalSeconds < 2 || c.IntervalSeconds > 60 {
		return fmt.Errorf("intervalSeconds 必须在 2–60 之间")
	}
	return nil
}

// reply 是服务器 client-report 接口的返回。
type reply struct {
	Device     string `json:"device"`
	IP         string `json:"ip"`
	TTLSeconds int    `json:"ttlSeconds"`
}

// Status 是上报循环的当前状态（给接收端写状态文件、显示用）。
type Status struct {
	// IP 是服务器最近一次看到的本机出口 IP。
	IP string `json:"ip,omitempty"`
	// Device 是服务器认出的设备名。
	Device string `json:"device,omitempty"`
	// LastSuccess 是最近一次上报成功的时间。
	LastSuccess time.Time `json:"lastSuccess,omitempty"`
	// Error 是最近一次失败的原因，成功后清空。
	Error string `json:"error,omitempty"`
}

// ReportOnce 上报一次，返回服务器看到的 IP 和设备名。
// 失败：网络错误、令牌无效（*hubclient.HTTPError 401）、限速（429）等原样返回。
func ReportOnce(ctx context.Context, client *http.Client, cfg Config) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	body, err := hubclient.Do(ctx, client, http.MethodPost, hubclient.EndpointURL(cfg.Server, cfg.Endpoint, "/client-report"), cfg.DeviceToken)
	if err != nil {
		return Status{}, err
	}
	var r reply
	if err := json.Unmarshal(body, &r); err != nil {
		return Status{}, fmt.Errorf("服务器返回格式错误: %w", err)
	}
	return Status{IP: r.IP, Device: r.Device, LastSuccess: time.Now()}, nil
}

// Describe 把上报错误转成给人看的一句话（-once / -check 打印结果时也用它）。
func Describe(err error) string {
	var httpErr *hubclient.HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.Status {
		case http.StatusUnauthorized:
			return "设备令牌无效（可能已在服务器上删除，或填错了）"
		case http.StatusNotFound:
			return "服务器没有 client-report 接口，请先升级服务器上的 cnet-addressd"
		case http.StatusUnprocessableEntity:
			return "服务器看到的来源不是公网 IPv4（本机访问服务器可能走了代理或内网）"
		case http.StatusTooManyRequests:
			return "上报过于频繁，被服务器限速"
		}
	}
	return err.Error()
}

// Run 运行上报循环，直到 ctx 取消。每次上报后调用 onStatus（可为 nil）。
//
// 日志策略：IP 变化、第一次成功、出错（同一错误只记一次）、恢复时各记一条，心跳不记。
// 令牌无效时把间隔放慢到 30 秒：重试也不会成功，没必要每几秒打一次服务器。
//
// 失败：证书文件无效时立即返回错误（重试没有意义）；其他错误都在循环里重试。
func Run(ctx context.Context, cfg Config, onStatus func(Status)) error {
	client, err := hubclient.NewClient(cfg.CertificateFile, 10*time.Second)
	if err != nil {
		return err
	}
	interval := time.Duration(cfg.IntervalSeconds) * time.Second
	var last Status
	for {
		st, err := ReportOnce(ctx, client, cfg)
		if ctx.Err() != nil {
			return nil
		}
		wait := interval
		if err != nil {
			msg := Describe(err)
			if msg != last.Error {
				log.Printf("IP 上报失败（%s 后重试）: %s", interval, msg)
			}
			var httpErr *hubclient.HTTPError
			if errors.As(err, &httpErr) && httpErr.Status == http.StatusUnauthorized {
				wait = 30 * time.Second
			}
			// 失败时保留上一次成功的 IP 和时间，只更新错误。
			last.Error = msg
		} else {
			switch {
			case last.IP == "":
				log.Printf("IP 上报成功：设备 %s，当前出口 IP %s", st.Device, st.IP)
			case st.IP != last.IP:
				log.Printf("出口 IP 变化：%s → %s（已上报，白名单随即更新）", last.IP, st.IP)
			case last.Error != "":
				log.Printf("IP 上报已恢复：设备 %s，出口 IP %s", st.Device, st.IP)
			}
			last = st
		}
		if onStatus != nil {
			onStatus(last)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}
