// Package api 通过 Unix socket 暴露 HTTP 接口。
//
// 用普通 HTTP 而不是某个 GUI 框架的专有绑定，是为了让前端可替换：
// Wails 若出问题，或者需要从别的机器查看状态（daemon 跑在软路由上时），
// 换个消费者即可，业务逻辑一行不用改。见 DESIGN.md §4.2。
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"cnetwork/internal/addressreport"
	"cnetwork/internal/channel"
	"cnetwork/internal/iphistory"
	"cnetwork/internal/logbuf"
	"cnetwork/internal/mtproto"
	"cnetwork/internal/netif"
	"cnetwork/internal/route"
	"cnetwork/internal/traffic"
)

// Server 是控制面 HTTP 服务。
type Server struct {
	SocketPath string
	Manager    *channel.Manager
	Traffic    *traffic.Store
	Logs       *logbuf.Buffer

	// OnShutdown 在收到 POST /v1/shutdown 时调用，用于请求 daemon 退出。
	//
	// 之所以做成回调而不是让 api 包自己退出：优雅退出要按顺序停后台任务、
	// 落盘流量数据、关闭全部通道，这些编排逻辑属于 cmd 层。控制面只负责
	// 把「有人请求停止」这件事转达出去。
	//
	// 为 nil 时该端点返回 501，daemon 照常运行。
	OnShutdown func()

	// Paths 是 daemon 实际在用的文件位置，供界面显示和「打开所在目录」。
	//
	// 由 cmd 层注入而不是让 api 包自己算：这些路径可能被命令行参数覆盖，
	// 只有启动它的那一层知道最终用的是哪个。界面显示的必须是实际值，
	// 否则用户照着去找会扑空。
	Paths PathInfo

	// MTProto 是 Telegram 专用代理入口的服务，为 nil 时相关接口返回 501。
	MTProto *mtproto.Service

	// IPHistory 是本机记录的公网 IP 变更日志，可以为 nil。
	IPHistory *iphistory.Store

	// AddressReporter 用于向上报服务器查询服务器上的 IP 变更记录。
	// 没有启用动态 IP 上报时为 nil。
	AddressReporter *addressreport.Reporter

	// Access 是来源 IP 白名单（访问控制）的控制器，可以为 nil（相关修改接口返回 501）。
	// 用接口而不是具体类型：控制器在 cmd 层实现（它要同时用到配置、上报器和数据目录）。
	Access AccessController

	srv *http.Server
	ln  net.Listener
}

// PathInfo 描述 daemon 使用的文件位置。
type PathInfo struct {
	Config   string `json:"config"`
	Data     string `json:"data"`
	Socket   string `json:"socket"`
	Portable bool   `json:"portable"`
}

// Start 在 Unix socket 上开始监听。
func (s *Server) Start() error {
	if err := os.MkdirAll(filepath.Dir(s.SocketPath), 0o755); err != nil {
		return fmt.Errorf("创建 socket 目录: %w", err)
	}
	// 上次异常退出可能留下 socket 文件，Listen 会因此失败。
	if err := os.Remove(s.SocketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("清理旧 socket: %w", err)
	}

	ln, err := net.Listen("unix", s.SocketPath)
	if err != nil {
		return fmt.Errorf("监听 %s: %w", s.SocketPath, err)
	}
	// 控制面不开 TCP 端口，避免把通道管理能力暴露到网络上；
	// 访问控制由 socket 文件权限负责，具体做法各平台不同。
	if err := secureSocket(s.SocketPath); err != nil {
		_ = ln.Close()
		return err
	}

	s.ln = ln
	s.srv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := s.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("控制面退出: %v", err)
		}
	}()
	return nil
}

// Stop 关闭服务并清理 socket 文件。
func (s *Server) Stop(ctx context.Context) error {
	if s.srv == nil {
		return nil
	}
	err := s.srv.Shutdown(ctx)
	_ = os.Remove(s.SocketPath)
	return err
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "time": time.Now()})
	})

	mux.HandleFunc("GET /v1/address-report", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.Manager.AddressReportStatus())
	})

	// 来源 IP 白名单（访问控制）：查看状态、开关、增删本机固定条目（见 access.go）。
	mux.HandleFunc("GET /v1/access", s.handleGetAccess)
	mux.HandleFunc("PATCH /v1/access", s.handleUpdateAccess)
	mux.HandleFunc("POST /v1/access/static", s.handleAddAccessStatic)
	mux.HandleFunc("POST /v1/access/static/remove", s.handleRemoveAccessStatic)

	// 公网 IP 变更日志：本机记录，加 ?server=1 附带上报服务器上的记录。
	mux.HandleFunc("GET /v1/address-report/history", s.handleIPHistory)

	// MTProto 入口（Telegram 专用代理）。
	mux.HandleFunc("GET /v1/mtproto", s.handleGetMTProto)
	mux.HandleFunc("PATCH /v1/mtproto", s.handleUpdateMTProto)
	mux.HandleFunc("POST /v1/mtproto/secret", s.handleRotateMTProtoSecret)
	mux.HandleFunc("POST /v1/mtproto/test-upstream", s.handleTestMTProtoUpstream)

	mux.HandleFunc("GET /v1/interfaces", s.handleInterfaces)
	mux.HandleFunc("GET /v1/channels", s.handleChannels)
	mux.HandleFunc("GET /v1/channels/{id}", s.handleChannel)
	mux.HandleFunc("POST /v1/channels/{id}/enable", s.handleEnable)
	mux.HandleFunc("POST /v1/channels/{id}/disable", s.handleDisable)
	mux.HandleFunc("POST /v1/channels/{id}/probe", s.handleProbe)
	mux.HandleFunc("GET /v1/routes", s.handleRoutes)
	mux.HandleFunc("POST /v1/interfaces/{name}/probe", s.handleProbeInterface)

	// 调整网卡跃点数：把限流量网卡挪出「默认出口」的候选。
	mux.HandleFunc("POST /v1/interfaces/{name}/metric", s.handleSetMetric)

	// 写操作
	mux.HandleFunc("POST /v1/channels", s.handleCreateChannel)
	mux.HandleFunc("PATCH /v1/channels/{id}", s.handleUpdateChannel)
	mux.HandleFunc("DELETE /v1/channels/{id}", s.handleDeleteChannel)

	// 流量、日志、设置
	mux.HandleFunc("GET /v1/traffic", s.handleTraffic)
	mux.HandleFunc("GET /v1/monitor", s.handleMonitor)
	mux.HandleFunc("PATCH /v1/channels/{id}/monitor", s.handleMonitorToggle)
	mux.HandleFunc("GET /v1/logs", s.handleLogs)
	mux.HandleFunc("GET /v1/selfcheck", s.handleSelfCheck)
	mux.HandleFunc("GET /v1/settings", s.handleGetSettings)
	mux.HandleFunc("PATCH /v1/settings", s.handleUpdateSettings)

	// 文件位置：界面据此显示"配置在哪"并提供打开目录的入口。
	mux.HandleFunc("GET /v1/paths", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.Paths)
	})

	// 停止 daemon。放在最后是因为它会终结上面所有端点。
	mux.HandleFunc("POST /v1/shutdown", s.handleShutdown)

	return logRequests(mux)
}

// handleShutdown 请求 daemon 优雅退出。
//
// 调用方拿到 200 只代表「请求已受理」，不代表进程已经退出 ——
// 真正的退出要等后台任务收尾、流量数据落盘，通常几百毫秒内完成。
// 想确认退没退，检查控制面 socket 是否还能连上。
func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if s.OnShutdown == nil {
		writeErr(w, http.StatusNotImplemented, fmt.Errorf("此实例未启用远程停止"))
		return
	}

	// 必须先把响应写完再触发关闭：关闭会连带停掉 HTTP 服务，
	// 顺序反了的话调用方看到的是连接被切断，无法区分「停止成功」
	// 和「daemon 崩了」。
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "正在停止"})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	log.Print("收到控制面停止请求")
	// 放到单独的 goroutine：OnShutdown 会等 HTTP 服务自己关闭，
	// 在这里同步调用等于自己等自己，必然超时。
	go s.OnShutdown()
}

// ifaceView 是网卡列表的返回结构，附带可用性判断。
type ifaceView struct {
	netif.Interface
	Label string `json:"label,omitempty"`
	Kind  string `json:"kind,omitempty"`
	// Usable 表示可作为通道出口。
	Usable bool `json:"usable"`
	// NeedsRoute 表示绑定它之前必须建独立路由表。
	NeedsRoute bool `json:"needsRoute"`
	// Blocker 说明为什么不可用，为空表示可用。
	Blocker string `json:"blocker,omitempty"`
}

func (s *Server) handleInterfaces(w http.ResponseWriter, r *http.Request) {
	list, err := netif.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	cfg := s.Manager.Config()

	dev, gw := netif.DefaultRoute()
	views := make([]ifaceView, 0, len(list))
	for _, it := range list {
		v := ifaceView{Interface: it, Usable: it.Usable()}
		if lb, ok := cfg.LabelFor(it.USB, it.MAC, it.Name); ok {
			v.Label = lb.Label
			v.Kind = string(lb.Kind)
		}
		switch {
		case it.IsLoopback():
			v.Blocker = "回环接口，不能作为出口"
		case !it.Up:
			v.Blocker = "网卡未启用"
		case len(it.IPv4) == 0:
			v.Blocker = "无 IPv4 地址"
		case !it.HasDefaultRoute && it.Gateway == "" && route.RequiresTable:
			// 仅 Linux 会走到这里：没有网关就没法建独立路由表，通道起不来。
			v.Blocker = "无默认路由且网关未知，需手工指定网关"
			v.NeedsRoute = true
		case !it.HasDefaultRoute && route.RequiresTable:
			v.NeedsRoute = true
		}
		views = append(views, v)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"defaultRoute": map[string]string{"dev": dev, "gateway": gw},
		"interfaces":   views,
	})
}

func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"channels": s.Manager.List()})
}

func (s *Server) handleChannel(w http.ResponseWriter, r *http.Request) {
	st, err := s.Manager.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleEnable(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Manager.Start(id); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	st, _ := s.Manager.Get(id)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleDisable(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Manager.Stop(id); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	st, _ := s.Manager.Get(id)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	res, err := s.Manager.Probe(ctx, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRoutes(w http.ResponseWriter, r *http.Request) {
	entries, err := route.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routes": entries})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		log.Printf("写响应失败: %v", err)
	}
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		// 控制面请求量很小，全量记录便于排查；
		// 这里不含任何凭据，密码只在通道配置中且不经过控制面返回。
		log.Printf("%s %s %v", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}

// handleMonitor exposes bounded metadata on the existing local control socket.
func (s *Server) handleMonitor(w http.ResponseWriter, r *http.Request) {
	details := make(map[string]bool)
	for _, id := range r.URL.Query()["details"] {
		details[id] = true
	}
	at, channels := s.Manager.Monitor(details)
	writeJSON(w, http.StatusOK, map[string]any{"at": at, "channels": channels})
}

func (s *Server) handleMonitorToggle(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Enabled *bool `json:"enabled"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.Enabled == nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("需要 enabled 布尔值"))
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("请求只能包含一个 JSON 对象"))
		return
	}
	if _, err := s.Manager.Get(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("通道不存在"))
		return
	}
	if err := s.Manager.SetConnectionDetails(r.PathValue("id"), *input.Enabled); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"enabled": *input.Enabled})
}
