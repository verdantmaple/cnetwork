package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"
)

// localAPI 是 GUI 内嵌的一个本地 HTTP 服务，负责把前端请求转发到 daemon。
//
// 为什么不直接用 Wails 的 asset middleware：
// WebView 拦截自定义 scheme 请求时**不传递 POST body**（Windows 上
// WebView2 的 GetContent() 返回 nil，Wails 随即把 body 换成 http.NoBody），
// 于是所有写操作到达 daemon 时都是空请求体，报 "EOF"。
// GET 不受影响，所以表现为"界面能看、不能改"。
//
// 让前端改用 http://127.0.0.1:<port> 发请求，走的就是真实网络栈，
// 不经过资源拦截，body 正常传递。
//
// 监听在回环地址，并用一次性 token 校验 —— 端口是随机的，
// 但同机器上的其他程序仍可能扫到，token 保证只有本 GUI 的前端能用。
type localAPI struct {
	addr  string
	token string
	ln    net.Listener
}

func newToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// startLocalAPI 在回环地址上监听随机端口，把 /v1/* 转发到 daemon 的 Unix socket。
func startLocalAPI(sock string) (*localAPI, error) {
	token, err := newToken()
	if err != nil {
		return nil, fmt.Errorf("生成访问令牌: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("监听本地端口: %w", err)
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", sock)
		},
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "cnetworkd"
			pr.Out.Header.Del("X-Cnetwork-Token")
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"` + daemonHint + `"}`))
		},
	}

	api := &localAPI{addr: ln.Addr().String(), token: token, ln: ln}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// WebView 页面的源是 wails:// 之类，请求本地 HTTP 端口属于跨源，
		// 必须给 CORS 头，否则浏览器直接拦下、前端只看到 "Failed to fetch"。
		//
		// Allow-Origin 用 * 是安全的：真正的门禁是下面的 token，
		// 而且这里不使用 cookie 凭据（用自定义头传令牌）。
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Cnetwork-Token")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Max-Age", "600")

		// 预检请求不带自定义头，因此必须在 token 校验之前放行，
		// 否则预检被 403 挡住，真正的请求根本发不出来。
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// 常数时间比较，避免 token 被逐字节试探出来
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Cnetwork-Token")), []byte(token)) != 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"令牌无效"}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			proxy.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"未知端点"}`))
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("本地 API 退出: %v", err)
		}
	}()

	return api, nil
}

// BaseURL 返回前端应当使用的 API 前缀。
func (l *localAPI) BaseURL() string {
	if l == nil {
		return ""
	}
	return "http://" + l.addr
}
