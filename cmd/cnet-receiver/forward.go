package main

// 本文件实现本机固定转发端口。
//
// 服务器上的程序把代理固定写成 127.0.0.1:29991（举例），接收端把每个连进来的连接原样（TCP 层）
// 转发到 cnetwork 当前的公网入口。cnetwork 的 IP 变了，程序什么都不用改。
//
// 关键行为：地址变化时，主动关闭所有连在旧地址上的转发连接。
// 原因：cnetwork 换 IP 后，连在旧 IP 上的 TCP 连接已经没用了，但 TCP 不一定马上报错，
// 可能要等几十秒甚至几分钟超时。程序的连接池会一直拿着这些死连接。主动关掉之后，
// 程序立刻收到连接断开，重连时就连到了新地址。
//
// 只转发 TCP。SOCKS5 的 UDP 不经过这里：cnetwork 会在 UDP ASSOCIATE 的回复里告诉客户端
// 自己的公网地址，客户端的 UDP 直接发过去；cnetwork 只接受和 TCP 控制连接同一来源 IP 的 UDP，
// 而两者都是本服务器的公网 IP，所以能通。
//
// 代理的用户名密码：默认由程序自己发给 cnetwork，接收端不接触也不需要知道。
// receiver.json 的 forward 里填了 username / password 时改为「代为认证」：程序不带账号密码，
// 接收端替它认证（见 proxyauth.go）。

import (
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"
)

// Forwarder 是本机转发端口。
type Forwarder struct {
	ln net.Listener

	mu sync.Mutex
	// target 是当前转发目标（cnetwork 的 IP:端口），空字符串表示还不知道地址。
	target string
	// conns 是正在转发的连接对，值为它连接时的目标，用于地址变化时找出旧连接。
	conns map[*forwardPair]string
	// noTargetLogged 防止「还不知道地址」的日志刷屏：每次进入这种状态只记一次。
	noTargetLogged bool

	// username / password 是代为认证用的代理账号，空表示纯转发。
	// 只在 Serve 之前由 SetProxyAuth 设置一次，之后只读，所以不用加锁。
	username string
	password string

	wg sync.WaitGroup
}

// forwardPair 是一对互相转发的连接：client 是本机程序连进来的，upstream 是连向 cnetwork 的。
type forwardPair struct {
	client   net.Conn
	upstream net.Conn
	once     sync.Once
}

// close 关闭两端。重复调用安全。
func (p *forwardPair) close() {
	p.once.Do(func() {
		_ = p.client.Close()
		_ = p.upstream.Close()
	})
}

// NewForwarder 在 listen 地址上监听。还没有目标地址时，连进来的连接会被直接关闭。
func NewForwarder(listen string) (*Forwarder, error) {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	return &Forwarder{ln: ln, conns: map[*forwardPair]string{}}, nil
}

// SetProxyAuth 设置代为认证用的代理账号。必须在 Serve 之前调用；不调用就是纯转发。
func (f *Forwarder) SetProxyAuth(username, password string) {
	f.username = username
	f.password = password
}

// Addr 返回实际监听地址（测试里端口写 0 时用来拿到真实端口）。
func (f *Forwarder) Addr() net.Addr { return f.ln.Addr() }

// SetTarget 切换转发目标，并关闭所有连在其他目标上的连接。target 为空表示没有可用地址。
// 返回被关闭的连接数（用于日志）。
func (f *Forwarder) SetTarget(target string) int {
	f.mu.Lock()
	f.target = target
	if target != "" {
		f.noTargetLogged = false
	}
	var stale []*forwardPair
	for p, t := range f.conns {
		if t != target {
			stale = append(stale, p)
		}
	}
	f.mu.Unlock()
	// 在锁外关闭：close 会让转发协程退出并回头来拿锁删除自己。
	for _, p := range stale {
		p.close()
	}
	return len(stale)
}

// Serve 接收并转发连接，直到 Close 被调用。
func (f *Forwarder) Serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// 临时错误（文件描述符耗尽等）稍等再试，避免空转占满 CPU。
			log.Printf("转发端口接收连接出错: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			f.handle(c)
		}()
	}
}

// Close 停止监听，关闭所有转发连接，并等待转发协程全部退出。
func (f *Forwarder) Close() {
	_ = f.ln.Close()
	f.mu.Lock()
	pairs := make([]*forwardPair, 0, len(f.conns))
	for p := range f.conns {
		pairs = append(pairs, p)
	}
	f.mu.Unlock()
	for _, p := range pairs {
		p.close()
	}
	f.wg.Wait()
}

// handle 处理一个本机连接：连向当前目标，然后双向转发直到任一方向结束。
func (f *Forwarder) handle(client net.Conn) {
	f.mu.Lock()
	target := f.target
	logNoTarget := target == "" && !f.noTargetLogged
	if logNoTarget {
		f.noTargetLogged = true
	}
	f.mu.Unlock()
	if target == "" {
		if logNoTarget {
			log.Print("转发端口：还没有拿到 cnetwork 的地址，暂时拒绝连接")
		}
		_ = client.Close()
		return
	}

	// 连 cnetwork：只走 IPv4（地址服务器发布的就是 IPv4），5 秒连不上就放弃。
	upstream, err := net.DialTimeout("tcp4", target, 5*time.Second)
	if err != nil {
		log.Printf("转发端口：连接 cnetwork %s 失败: %v", target, err)
		_ = client.Close()
		return
	}

	pair := &forwardPair{client: client, upstream: upstream}
	f.mu.Lock()
	// 连接期间地址可能刚好变了：目标已经不是当前目标的话，直接放弃这条连接，让程序重连。
	if f.target != target {
		f.mu.Unlock()
		pair.close()
		return
	}
	f.conns[pair] = target
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, pair)
		f.mu.Unlock()
		pair.close()
	}()

	// 默认从原始连接读数据。代为认证模式下先完成认证握手，之后从握手用过的缓冲读取器继续读
	// （缓冲里可能已有对方提前发来的数据）。
	var clientSrc io.Reader = client
	var upstreamSrc io.Reader = upstream
	if f.username != "" {
		res, err := authenticate(client, upstream, f.username, f.password)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("转发端口：代为认证失败: %v", err)
			}
			return
		}
		if !res.splice {
			// 普通 HTTP 请求已经全部处理完，连接结束。
			return
		}
		clientSrc, upstreamSrc = res.clientSrc, res.upstreamSrc
	}

	// 双向转发。一个方向读到 EOF 时只关闭对端的写方向（半关闭），让另一个方向把剩余数据传完；
	// 两个方向都结束（或出错）后整对关闭。
	done := make(chan struct{}, 2)
	copyHalf := func(dst net.Conn, src io.Reader) {
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go copyHalf(upstream, clientSrc)
	go copyHalf(client, upstreamSrc)
	<-done
	<-done
}
