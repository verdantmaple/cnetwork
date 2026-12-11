package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func stringReader(s string) io.Reader { return strings.NewReader(s) }

// TestLocalAPICORS 验证跨源访问的关键行为。
//
// 前端从 WebView 页面（源是 wails:// 之类）请求 http://127.0.0.1:<port>，
// 属于跨源请求。浏览器会先发 OPTIONS 预检，而预检**不带自定义头**，
// 因此必须在 token 校验之前放行 —— 否则预检被 403 挡住，
// 真正的请求根本发不出去，前端只能看到一句 "Failed to fetch"。
func TestLocalAPICORS(t *testing.T) {
	// socket 路径随便给：这些用例都在到达代理之前就返回了
	api, err := startLocalAPI("/nonexistent.sock")
	if err != nil {
		t.Fatalf("启动本地 API: %v", err)
	}
	defer api.ln.Close()

	base := api.BaseURL()
	client := &http.Client{}

	t.Run("预检放行且带 CORS 头", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodOptions, base+"/v1/channels", nil)
		req.Header.Set("Origin", "wails://wails")
		req.Header.Set("Access-Control-Request-Method", "POST")
		req.Header.Set("Access-Control-Request-Headers", "content-type,x-cnetwork-token")

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("预检状态码 = %d, 期望 204", resp.StatusCode)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("Allow-Origin = %q, 期望 *", got)
		}
		// 前端用自定义头传令牌，这个头必须被允许，否则预检失败
		if got := resp.Header.Get("Access-Control-Allow-Headers"); got == "" {
			t.Error("缺少 Access-Control-Allow-Headers")
		} else if !contains(got, "X-Cnetwork-Token") {
			t.Errorf("Allow-Headers = %q, 未包含 X-Cnetwork-Token", got)
		}
		for _, m := range []string{"POST", "PATCH", "DELETE"} {
			if !contains(resp.Header.Get("Access-Control-Allow-Methods"), m) {
				t.Errorf("Allow-Methods 未包含 %s", m)
			}
		}
	})

	t.Run("无令牌被拒但仍带 CORS 头", func(t *testing.T) {
		// 没有 CORS 头的话，浏览器连这个 403 都读不到，
		// 前端会退化成含义模糊的 "Failed to fetch"
		req, _ := http.NewRequest(http.MethodGet, base+"/v1/health", nil)
		req.Header.Set("Origin", "wails://wails")

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("状态码 = %d, 期望 403", resp.StatusCode)
		}
		if resp.Header.Get("Access-Control-Allow-Origin") == "" {
			t.Error("错误响应缺少 CORS 头，浏览器将无法读取错误内容")
		}
	})

	t.Run("错误令牌被拒", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, base+"/v1/health", nil)
		req.Header.Set("X-Cnetwork-Token", "wrong-token")

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("状态码 = %d, 期望 403", resp.StatusCode)
		}
	})

	t.Run("正确令牌可穿透到代理", func(t *testing.T) {
		// socket 不存在，所以会走 ErrorHandler 返回 503 —— 这正说明
		// 请求通过了令牌校验并进入了转发逻辑
		req, _ := http.NewRequest(http.MethodGet, base+"/v1/health", nil)
		req.Header.Set("X-Cnetwork-Token", api.token)

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("状态码 = %d, 期望 503（daemon 不可达）", resp.StatusCode)
		}
	})

	t.Run("POST 请求体能穿透令牌校验", func(t *testing.T) {
		// 这是整件事的起因：WebView 拦截层不传 POST body，
		// 改走本地 HTTP 后必须确认 body 真的被转发出去了
		req, _ := http.NewRequest(http.MethodPost, base+"/v1/channels",
			stringReader(`{"id":"x","bind":{"ifname":"eth0"},"port":1234}`))
		req.Header.Set("X-Cnetwork-Token", api.token)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("状态码 = %d, 期望 503（说明已进入转发）", resp.StatusCode)
		}
	})
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
