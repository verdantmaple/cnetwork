package proxy

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cnetwork/internal/access"
	"cnetwork/internal/advertise"
)

// Server 是绑定到指定网卡的混合代理，同一 TCP 端口支持 HTTP 和 SOCKS5。
//
// 它只做一件事：从这个端口进来的流量，一定从绑定的网卡出去。
// 分流规则、策略组、链式代理全部交给 Clash，本工具不参与。
type Server struct {
	ID     string
	Listen string // "127.0.0.1:29990"
	Dialer *Dialer

	// UDPAdvertiseIP 是客户端可达的 IP 或 DDNS 域名；留空使用 TCP 入站本地 IP。
	// UDP 中继始终与 TCP 监听共用端口号，USB 出口 socket 独立分配源端口。
	UDPAdvertiseIP  string
	advertiseLookup advertise.LookupFunc // nil 使用系统 DNS；测试可注入解析器。

	// Username/Password 非空时启用 Basic 认证。
	// 监听地址非回环时必须设置——局域网上的无认证代理等于把
	// 出口白送给同网段所有人。
	Username string
	Password string

	// Gate 是来源 IP 白名单（访问控制），nil 表示不启用、全部放行。
	// 在 Accept 层检查，不在白名单的连接读第一个字节之前就被关闭。
	// UDP 不需要单独检查：UDP 关联只接受与已认证 TCP 控制连接同一来源 IP 的数据报。
	Gate *access.Gate

	// IdleTimeout 是 UDP 关联的空闲超时，0 使用默认值 5 分钟。
	// TCP 隧道不主动按空闲时间断开。
	IdleTimeout time.Duration

	dynamicAdvertise atomic.Pointer[netip.Addr]

	stats   Stats
	monitor connectionMonitor
	mu      sync.Mutex // 串行化 Start/Stop，防止旧服务尚未退出就重用端口。
	run     *serverRun
}

// serverRun 的监听器和上下文只属于一次启动，分派协程不读取 Server 上的
// 可变字段。所有入站连接都登记，包括尚未握手的连接和 HTTP 劫持后的隧道。
type serverRun struct {
	ln     net.Listener
	httpLn *chanListener
	srv    *http.Server
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	udp    *udpRelay

	mu     sync.Mutex
	closed bool
	conns  map[*trackedConn]struct{}
}

type trackedConn struct {
	net.Conn
	run *serverRun
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.run.mu.Lock()
	delete(c.run.conns, c)
	c.run.mu.Unlock()
	return err
}

func (c *trackedConn) CloseWrite() error { return closeWrite(c.Conn) }

func closeWrite(c net.Conn) error {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// Stats 是通道级流量统计。
//
// 它只覆盖经过本通道的流量。要发现"有程序绕过 cnetwork 直接烧手机流量"，
// 需要对照网卡级计数器（netif.Interface.RxBytes/TxBytes），
// 两者的差值本身就是有用信号。见 DESIGN.md §6.8。
type Stats struct {
	Rx          atomic.Uint64 // 从目标接收的字节数（下载）
	Tx          atomic.Uint64 // 向目标发送的字节数（上传）
	Conns       atomic.Uint64 // 累计连接数
	ActiveConns atomic.Int64  // 当前活跃连接数
	Errors      atomic.Uint64 // 连接失败次数

	// UDP 关联单独计数。UDP 的字节数已经并入上面的 Rx/Tx —— 出口是同一张
	// 限流量网卡，配额不区分协议，混在一起统计才是对的。
	// 这两个计数器只用来在界面上回答"UDP 到底有没有在走"，
	// 排查时能一眼区分"没配 UDP"和"配了但不通"。
	UDPAssocs       atomic.Uint64 // 累计 UDP 关联数
	ActiveUDPAssocs atomic.Int64  // 当前活跃 UDP 关联数
}

// Snapshot 是 Stats 的可序列化快照。
type Snapshot struct {
	Rx          uint64 `json:"rx"`
	Tx          uint64 `json:"tx"`
	Conns       uint64 `json:"conns"`
	ActiveConns int64  `json:"activeConns"`
	Errors      uint64 `json:"errors"`

	UDPAssocs       uint64 `json:"udpAssocs"`
	ActiveUDPAssocs int64  `json:"activeUdpAssocs"`
}

func (s *Server) Snapshot() Snapshot {
	return Snapshot{
		Rx:          s.stats.Rx.Load(),
		Tx:          s.stats.Tx.Load(),
		Conns:       s.stats.Conns.Load(),
		ActiveConns: s.stats.ActiveConns.Load(),
		Errors:      s.stats.Errors.Load(),

		UDPAssocs:       s.stats.UDPAssocs.Load(),
		ActiveUDPAssocs: s.stats.ActiveUDPAssocs.Load(),
	}
}

// Start 开始监听。调用后立即返回，服务在后台运行。
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		return errors.New("通道已启动")
	}

	if err := s.validate(); err != nil {
		return err
	}

	ln, err := net.Listen("tcp", s.Listen)
	if err != nil {
		return fmt.Errorf("监听 %s: %w", s.Listen, err)
	}
	// 加上来源 IP 白名单检查（Gate 为 nil 时原样返回）。
	ln = s.Gate.Wrap(ln, s.ID)
	ctx, cancel := context.WithCancel(context.Background())
	run := &serverRun{ln: ln, ctx: ctx, cancel: cancel, conns: make(map[*trackedConn]struct{})}
	run.udp, err = newUDPRelay(ln.Addr().(*net.TCPAddr))
	if err != nil {
		cancel()
		_ = ln.Close()
		return fmt.Errorf("监听同端口 UDP: %w", err)
	}
	run.udp.advertise = advertise.New(s.UDPAdvertiseIP, s.advertiseLookup)
	run.httpLn = &chanListener{
		conns: make(chan net.Conn, 32),
		addr:  ln.Addr(),
		done:  make(chan struct{}),
	}
	run.srv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			run.mu.Lock()
			if run.closed {
				run.mu.Unlock()
				http.Error(w, "通道已停止", http.StatusServiceUnavailable)
				return
			}
			run.wg.Add(1)
			run.mu.Unlock()
			defer run.wg.Done()
			s.serveHTTP(run.ctx, w, r)
		}),
		BaseContext: func(net.Listener) context.Context { return ctx },
		// 不设 ReadTimeout —— CONNECT 隧道会长时间保持空闲，
		// 设了会把正常的长连接掐断。
		ReadHeaderTimeout: 15 * time.Second,
	}

	// 自己接管 Accept 循环以便按首字节分派协议，
	// HTTP 连接再转交给 http.Server。
	s.run = run
	run.wg.Add(4)
	go func() { defer run.wg.Done(); run.udp.advertise.Run(run.ctx) }()
	go func() { defer run.wg.Done(); run.udp.readLoop() }()
	go s.acceptLoop(run)
	go func() {
		defer run.wg.Done()
		err := run.srv.Serve(run.httpLn)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Printf("[%s] 服务退出: %v", s.ID, err)
		}
	}()
	return nil
}

// acceptLoop 接收连接并按协议分派。
func (s *Server) acceptLoop(run *serverRun) {
	defer run.wg.Done()
	for {
		c, err := run.ln.Accept()
		if err != nil {
			return
		}
		tracked := &trackedConn{Conn: c, run: run}
		run.mu.Lock()
		if run.closed {
			run.mu.Unlock()
			_ = c.Close()
			return
		}
		run.conns[tracked] = struct{}{}
		run.mu.Unlock()
		// acceptLoop 自身也在 wg 中，因此 Stop 等待时不会从零开始 Add。
		run.wg.Add(1)
		go func() {
			defer run.wg.Done()
			s.dispatch(run, tracked)
		}()
	}
}

// dispatch 依据首字节区分 SOCKS5 和 HTTP。
//
// SOCKS5 的第一个字节是版本号 0x05，而 HTTP 请求行必然以 ASCII 字母开头
// （GET/POST/CONNECT…），两者不会混淆。这样一个端口同时支持两种协议，
// 用户不必为 curl 和浏览器分别配置不同端口。
func (s *Server) dispatch(run *serverRun, c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReader(c)
	head, err := br.Peek(1)
	if err != nil {
		_ = c.Close()
		return
	}

	wrapped := &bufConn{Conn: c, r: br}
	if head[0] == socks5Version {
		s.handleSOCKS5(run.ctx, run.udp, wrapped)
		return
	}

	_ = c.SetReadDeadline(time.Time{})
	select {
	case run.httpLn.conns <- wrapped:
	case <-run.httpLn.done:
		_ = c.Close()
	}
}

// countingBody 在转发请求体的同时累计上行字节数。
type countingBody struct {
	rc     io.ReadCloser
	n      *atomic.Uint64
	record *connectionRecord
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 {
		c.n.Add(uint64(n))
		c.record.add(n, true)
	}
	return n, err
}

func (c *countingBody) Close() error { return c.rc.Close() }

// bufConn 让 Peek 过的数据仍能被后续读取到。
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }
func (c *bufConn) CloseWrite() error          { return closeWrite(c.Conn) }

// chanListener 把已分派的 HTTP 连接喂给 http.Server。
type chanListener struct {
	conns chan net.Conn
	addr  net.Addr
	done  chan struct{}
	once  sync.Once
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

// validate 检查配置的安全性。
func (s *Server) validate() error {
	host, _, err := net.SplitHostPort(s.Listen)
	if err != nil {
		return fmt.Errorf("监听地址 %q 格式错误: %w", s.Listen, err)
	}
	ip := net.ParseIP(host)
	isLoopback := ip != nil && ip.IsLoopback()

	// 非回环监听强制要求认证。中转场景下这些端口对整个局域网可见，
	// 无认证意味着任何人都能用你的手机流量和固定区域出口。
	if !isLoopback && s.Username == "" {
		return fmt.Errorf("通道 %s 监听在 %s（非回环），必须设置用户名密码", s.ID, s.Listen)
	}
	if s.Dialer == nil {
		return fmt.Errorf("通道 %s 未配置出口网卡", s.ID)
	}
	if err := advertise.Validate(s.UDPAdvertiseIP); err != nil {
		return err
	}
	return nil
}

// Stop 停止监听并断开客户端。
//
// ctx 是留给进行中请求的宽限期，不是"必须在此期间成功"的期限：
// 宽限期内自然收尾的请求不会被打断，到点还没结束的直接强制断开，
// 函数始终返回 nil。
//
// 为什么超时不当作错误：停用通道本来就承诺"正在使用的客户端会立即断开"，
// 端口这时已经关了。若把超时报成失败，界面会显示"操作失败"，
// 可下一次刷新又显示通道已停用 —— 用户只会更困惑。而调用方（Manager）
// 是持着写锁调用它的，让它无上限地等下去会把所有状态查询一起卡住。
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.run
	if run == nil {
		return nil
	}

	_ = run.ln.Close()
	_ = run.httpLn.Close()
	if err := run.srv.Shutdown(ctx); err != nil {
		// 宽限期内没能收完尾（例如正在通过代理下载大文件），强制断开剩余连接。
		_ = run.srv.Close()
	}
	// Shutdown 不管理 SOCKS 和已 Hijack 的 CONNECT。取消它们的拨号/转发，
	// 并关闭所有登记的连接，UDP 控制连接也会随之结束。
	run.cancel()
	run.udp.close()
	run.mu.Lock()
	run.closed = true
	conns := make([]*trackedConn, 0, len(run.conns))
	for c := range run.conns {
		conns = append(conns, c)
	}
	run.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	run.wg.Wait()
	s.run = nil
	return nil
}

// Addr 返回实际监听地址，端口为 0 时可用它拿到系统分配的端口。
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == nil {
		return ""
	}
	return s.run.ln.Addr().String()
}

func (s *Server) UDPAdvertiseStatus() *advertise.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == nil {
		return nil
	}
	if ip := s.dynamicAdvertise.Load(); ip != nil {
		return &advertise.Status{Addresses: []string{ip.String()}, Usable: true}
	}
	return s.run.udp.advertise.Status()
}

func (s *Server) serveHTTP(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if !s.authOK(r) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="cnetwork"`)
		http.Error(w, "需要代理认证", http.StatusProxyAuthRequired)
		return
	}

	s.stats.Conns.Add(1)
	s.stats.ActiveConns.Add(1)
	defer s.stats.ActiveConns.Add(-1)

	if r.Method == http.MethodConnect {
		s.handleConnect(ctx, w, r)
		return
	}
	s.handleHTTP(w, r)
}

// authOK 校验 Proxy-Authorization。用常数时间比较避免计时攻击。
func (s *Server) authOK(r *http.Request) bool {
	if s.Username == "" {
		return true
	}
	const prefix = "Basic "
	h := r.Header.Get("Proxy-Authorization")
	if !strings.HasPrefix(h, prefix) {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(h[len(prefix):])
	if err != nil {
		return false
	}
	user, pass, ok := strings.Cut(string(raw), ":")
	if !ok {
		return false
	}
	uOK := subtle.ConstantTimeCompare([]byte(user), []byte(s.Username)) == 1
	pOK := subtle.ConstantTimeCompare([]byte(pass), []byte(s.Password)) == 1
	return uOK && pOK
}

// handleConnect 处理 HTTPS 隧道。
func (s *Server) handleConnect(tunnelCtx context.Context, w http.ResponseWriter, r *http.Request) {
	rec := s.monitor.begin("HTTPS CONNECT", r.RemoteAddr, r.URL.Host)
	defer s.monitor.finish(rec)
	upstream, err := s.Dialer.DialContext(r.Context(), "tcp", r.URL.Host)
	if err != nil {
		s.stats.Errors.Add(1)
		rec.fail("目标连接失败")
		log.Printf("[%s] CONNECT %s 失败: %v", s.ID, r.URL.Host, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer upstream.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "服务器不支持连接劫持", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hj.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer client.Close()

	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	// net/http 可能预读了 CONNECT 后紧跟的数据，不能把这部分丢掉。
	// Hijack 后上传方向的 EOF 仍可能取消 HTTP 请求上下文；隧道改用本次
	// 服务启动的上下文，允许客户端半关闭上传后继续接收目标回包。
	rec.connected()
	s.tunnel(tunnelCtx, &bufConn{Conn: client, r: buffered.Reader}, upstream, rec)
}

// tunnel 在客户端和目标之间双向转发，并累计流量。
func (s *Server) tunnel(ctx context.Context, client, upstream net.Conn, records ...*connectionRecord) {
	var rec *connectionRecord
	if len(records) > 0 {
		rec = records[0]
	}
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	defer stop()
	var wg sync.WaitGroup
	wg.Add(2)

	// 客户端 -> 目标：上传
	go func() {
		defer wg.Done()
		_, _ = io.Copy(meteredWriter{dst: upstream, total: &s.stats.Tx, record: rec, upload: true}, client)
		// 半关闭，让对端知道没有更多数据，避免长连接互相干等。
		_ = closeWrite(upstream)
	}()

	// 目标 -> 客户端：下载
	go func() {
		defer wg.Done()
		_, _ = io.Copy(meteredWriter{dst: client, total: &s.stats.Rx, record: rec}, upstream)
		_ = closeWrite(client)
	}()

	wg.Wait()
}

// handleHTTP 处理普通 HTTP 代理请求（非 CONNECT）。
func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() {
		http.Error(w, "代理请求必须使用绝对 URL", http.StatusBadRequest)
		return
	}

	rec := s.monitor.begin("HTTP", r.RemoteAddr, r.URL.Host)
	defer s.monitor.finish(rec)
	tr := &http.Transport{
		DialContext:           s.Dialer.DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableKeepAlives:     true,
	}
	defer tr.CloseIdleConnections()

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	// 逐跳首部不能转发给上游。
	outReq.Header.Del("Proxy-Authorization")
	outReq.Header.Del("Proxy-Connection")
	// 统计上行。不包住请求体的话，POST/PUT 的流量会完全漏掉，
	// 而限流量网卡上"漏统计"比"统计不精确"危险得多。
	if outReq.Body != nil {
		outReq.Body = &countingBody{rc: outReq.Body, n: &s.stats.Tx, record: rec}
	}

	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		s.stats.Errors.Add(1)
		rec.fail("HTTP 转发失败")
		log.Printf("[%s] %s %s 失败: %v", s.ID, r.Method, r.URL, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	rec.connected()

	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(meteredWriter{dst: w, total: &s.stats.Rx, record: rec}, resp.Body)
}
