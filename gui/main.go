// cnetwork-gui 是 cnetworkd 的桌面前端。
//
// 它不包含任何业务逻辑，只是控制面 HTTP API 的一个消费者 ——
// daemon 崩了、升级了、或者你想换个前端，通道都照常工作。
// 见 DESIGN.md §4.1 / §4.2。
package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed build/appicon.png
var appIcon []byte

// guiLogPath 是本进程日志文件的实际路径。
//
// GUI 以 windowsgui 子系统编译时没有控制台，日志只能落盘，
// 所以「打开日志目录」是排查界面问题的主要入口。
// daemon 不知道这个路径（那是 GUI 自己的文件），只能在这边记下来。
var guiLogPath string

// apiProxy 把 /v1/* 请求转发到 daemon 的 Unix socket。
//
// WebView 里的 fetch 没法直接连 Unix socket，所以必须由 Go 层中转。
// 好处是前端代码与在浏览器里调试时完全一致（都是 fetch('/v1/...')），
// UI 原型不需要为 Wails 改任何一行。
func apiProxy(sock string, local *localAPI) application.Middleware {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", sock)
		},
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			// Unix socket 没有真实主机名，给一个合法占位值即可。
			pr.Out.URL.Host = "cnetworkd"
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			// daemon 没起来时给出可操作的提示，而不是一个空白页面。
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"` + daemonHint + `"}`))
		},
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// /app/* 由 GUI 本地处理 —— daemon 没起来时也能响应，
			// 这正是"启动 daemon"这类操作必须放在这一层的原因。
			if strings.HasPrefix(r.URL.Path, "/app/") {
				handleApp(w, r, sock, local)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/v1/") {
				proxy.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// handleApp 处理 GUI 自身的控制端点。
func handleApp(w http.ResponseWriter, r *http.Request, sock string, local *localAPI) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	switch r.URL.Path {
	case "/app/bootstrap":
		// 前端启动时先取这里，拿到本地 API 地址与令牌。
		// 这是 GET，不受 WebView 不传 body 的影响。
		resp := map[string]any{"apiBase": "", "token": ""}
		if local != nil {
			resp["apiBase"] = local.BaseURL()
			resp["token"] = local.token
		}
		_ = json.NewEncoder(w).Encode(resp)

	case "/app/daemon/status":
		running := daemonRunning(sock)
		bin, ferr := findDaemon()
		resp := map[string]any{"running": running, "socket": sock, "binary": bin}
		if ferr != nil {
			resp["binaryError"] = ferr.Error()
		}
		_ = json.NewEncoder(w).Encode(resp)

	case "/app/autostart":
		// 开机自启动的注册位置在各平台不同，由 GUI 处理而非 daemon ——
		// 它知道自己和 daemon 可执行文件的实际路径。
		if r.Method == http.MethodPost {
			var body struct {
				Enabled bool `json:"enabled"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "请求体解析失败"})
				return
			}
			if err := setAutostart(body.Enabled); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(autostartStatus())

	case "/app/reveal":
		// 在文件管理器里打开配置/数据/日志所在位置。
		// 必须由 GUI 做：daemon 可能作为服务运行，没有桌面会话。
		handleReveal(w, r, sock)

	case "/app/paths":
		// 汇总 daemon 的路径和 GUI 自己的日志路径，供设置页显示。
		resp := map[string]any{"log": guiLogPath}
		if pr, err := daemonGet(sock, "/v1/paths"); err == nil {
			defer pr.Body.Close()
			var dp map[string]any
			if json.NewDecoder(pr.Body).Decode(&dp) == nil {
				for k, v := range dp {
					resp[k] = v
				}
			}
		} else {
			resp["error"] = err.Error()
		}
		_ = json.NewEncoder(w).Encode(resp)

	case "/app/daemon/start":
		if err := ensureDaemon(sock); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})

	default:
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "未知端点"})
	}
}

func main() {
	// 必须最先做：GUI 以 windowsgui 子系统编译时没有控制台，
	// 日志不落盘的话出问题完全看不到线索。
	if p := setupLogging(); p != "" {
		guiLogPath = p
		log.Printf("日志文件: %s", p)
	}

	sock := socketPath()

	// 本地 HTTP API：绕开 WebView 拦截层不传 POST body 的限制。
	// 启动失败不致命 —— 前端会回退到相对路径，至少只读功能可用。
	local, lerr := startLocalAPI(sock)
	if lerr != nil {
		// 用 stderr 直接输出：Wails 可能接管 log 的输出目标，
		// 而这条信息在排查"能看不能改"时是关键线索。
		fmt.Fprintf(os.Stderr, "本地 API 启动失败，写操作将不可用: %v\n", lerr)
	} else {
		fmt.Fprintf(os.Stderr, "本地 API: %s\n", local.BaseURL())
	}

	// 先把 daemon 拉起来再开窗口。两个进程是刻意的架构选择，
	// 但不该让用户为此先去敲一遍命令行。
	// 失败不阻塞启动：界面会显示未连接状态和具体原因，并提供重试按钮。
	if err := ensureDaemon(sock); err != nil {
		log.Printf("自动启动 cnetworkd 失败: %v", err)
	}

	app := application.New(application.Options{
		Name:        "cnetwork",
		Description: "出口网卡代理",
		// Windows 上窗口图标优先从 exe 资源里按固定 ID 取（见 tools/mksyso），
		// 这里的 PNG 是那条路径失败时的回退。托盘图标则一直用它。
		Icon: appIcon,
		Assets: application.AssetOptions{
			Handler:    application.AssetFileServerFS(assets),
			Middleware: apiProxy(sock, local),
		},
	})

	window := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "cnetwork · 出口网卡代理",
		Name:  "main",
		// 与 UI 原型的设计尺寸一致：52px 侧栏 + 748px 内容。
		Width:     800,
		Height:    640,
		MinWidth:  680,
		MinHeight: 480,
		URL:       "/",
		// UI 已用 prefers-color-scheme 适配深浅两套，这里取深色底避免加载瞬间闪白。
		BackgroundColour: application.NewRGB(19, 20, 23),
	})

	// 补上标题栏左上角的小图标。Wails 只设置了任务栏用的 ICON_BIG，
	// 标题栏的 ICON_SMALL 得自己发消息，详见 icon_windows.go。
	applyTitleBarIcon(window)

	// 关闭窗口只隐藏，不退出 —— 真正常驻的是 daemon，
	// 但 GUI 也该留在托盘里随时唤起，而不是每次重新启动。
	window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		window.Hide()
		e.Cancel()
	})

	tray := app.SystemTray.New()
	tray.SetLabel("cnetwork")
	tray.SetTooltip("cnetwork · 出口网卡代理")
	if len(appIcon) > 0 {
		tray.SetIcon(appIcon)
	}

	menu := app.NewMenu()
	menu.Add("打开主界面").OnClick(func(*application.Context) {
		window.Show()
		window.Focus()
	})
	menu.AddSeparator()
	menu.Add("退出（不影响代理通道）").OnClick(func(*application.Context) {
		// 只退出 GUI。通道由 daemon 持有，不受影响 ——
		// 菜单文案写清楚，否则用户会以为关掉界面代理就断了。
		app.Quit()
	})
	menu.Add("退出并停止代理").OnClick(func(*application.Context) {
		// 这一项会真正中断正在使用的连接，所以要问一次。
		// 中转场景下局域网里可能还有别的机器在用，误点的代价不小。
		dialog := app.Dialog.Question()
		dialog.SetTitle("停止代理服务")
		dialog.SetMessage("将关闭所有代理通道并停止后台服务。\n\n" +
			"正在使用这些端口的程序会立即断开，局域网内的其他设备也会受影响。\n" +
			"确定要继续吗？")

		// 按钮标签必须用平台常量，Windows 上填中文会导致回调永远不触发，
		// 详见 confirm_windows.go。
		dialog.AddButton(cancelButtonLabel).SetAsCancel()
		dialog.AddButton(confirmButtonLabel).OnClick(func() {
			// 必须放到 goroutine 里，有两个原因：
			//   1. stopDaemon 要等 daemon 收尾（可能几秒），同步等会卡住界面；
			//   2. 这个回调本身是在主线程上跑的（对话框的 show 内部调用），
			//      而 app.Quit() 走 InvokeSync 派发回主线程 —— 在主线程里
			//      调用它就是自己等自己，必然死锁。
			go func() {
				if err := stopDaemon(sock); err != nil {
					log.Printf("停止 daemon 失败: %v", err)
					// 停不掉就别退出 GUI —— 用户还需要界面来看状态、重试。
					// 直接退的话他会以为成功了，其实代理还在跑。
					warn := app.Dialog.Info()
					warn.SetTitle("停止失败")
					warn.SetMessage(fmt.Sprintf(
						"代理服务未能停止：\n\n%v\n\n后台服务可能仍在运行。", err))
					warn.Show()
					return
				}
				log.Print("代理已停止，正在退出界面")
				app.Quit()
			}()
		})
		dialog.Show()
	})
	tray.SetMenu(menu)
	tray.OnClick(func() {
		if window.IsVisible() {
			window.Hide()
		} else {
			window.Show()
			window.Focus()
		}
	})

	log.Printf("控制面 socket: %s", sock)
	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
