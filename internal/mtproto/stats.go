package mtproto

import (
	"context"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/9seconds/mtg/v2/mtglib"
)

// Stats 是 MTProto 入口的累计统计（daemon 启动以来）。
type Stats struct {
	// Active 是当前打开的入站连接数（含正在握手的）。
	Active int `json:"active"`
	// Sessions 是成功连到 Telegram 服务器的连接总数。
	// 一个 Telegram 客户端通常同时开好几条连接，所以它比「设备数」大得多。
	Sessions uint64 `json:"sessions"`
	// Fronted 是被转给伪装域名的连接数：密钥不对、时间偏差过大、
	// 扫描器探测都会落到这里。自己的手机连不上时，看这个数有没有涨。
	Fronted uint64 `json:"fronted"`
	// ReplayAttacks 是检测到的重放握手次数（有人截获并重发了握手包）。
	ReplayAttacks uint64 `json:"replayAttacks"`
	// Limited 是因并发上限被拒绝的连接数。
	Limited uint64 `json:"limited"`
	// BytesUp / BytesDown 是经由本入口转发的字节数：
	// Up = 客户端发往 Telegram，Down = Telegram 发回客户端。
	BytesUp   uint64 `json:"bytesUp"`
	BytesDown uint64 `json:"bytesDown"`
	// LastSessionAt 是最近一次成功连到 Telegram 的时间。
	LastSessionAt time.Time `json:"lastSessionAt,omitzero"`
	// LastWarning 是 mtg 最近一条警告（比如连不上 Telegram 服务器），
	// 用于在界面上直接看到上游出了什么问题。
	LastWarning   string    `json:"lastWarning,omitempty"`
	LastWarningAt time.Time `json:"lastWarningAt,omitzero"`
	// Clients 是最近成功使用过本入口的客户端 IP，按最近使用时间倒序，最多 20 个。
	Clients []Client `json:"clients"`
}

// Client 是一个客户端 IP 的使用情况。
type Client struct {
	IP       string    `json:"ip"`
	LastSeen time.Time `json:"lastSeen"`
	Sessions uint64    `json:"sessions"`
}

// maxClients 是保留的客户端 IP 个数上限，防止被扫描时无限增长。
const maxClients = 20

// statsCollector 同时实现 mtglib.EventStream（接收 mtg 的事件）并汇总统计。
//
// mtg 在每条连接的处理协程里同步调用 Send，所以这里只做加减计数和小 map 操作，
// 持锁时间极短，不做任何 I/O。
type statsCollector struct {
	mu    sync.Mutex
	stats Stats
	// streams 记录每条连接的客户端 IP（streamID → IP），连接结束时删除。
	// 「连到 Telegram」事件里只有 Telegram 服务器 IP，要靠它找回是哪个客户端。
	streams map[string]string
	clients map[string]*Client
}

func newStatsCollector() *statsCollector {
	return &statsCollector{streams: map[string]string{}, clients: map[string]*Client{}}
}

// Send 实现 mtglib.EventStream，按事件类型更新统计。
func (c *statsCollector) Send(_ context.Context, evt mtglib.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch e := evt.(type) {
	case mtglib.EventStart:
		c.stats.Active++
		c.streams[e.StreamID()] = e.RemoteIP.String()
	case mtglib.EventFinish:
		if _, ok := c.streams[e.StreamID()]; ok {
			c.stats.Active--
			delete(c.streams, e.StreamID())
		}
	case mtglib.EventConnectedToDC:
		c.stats.Sessions++
		c.stats.LastSessionAt = e.Timestamp()
		if ip := c.streams[e.StreamID()]; ip != "" {
			c.touchClientLocked(ip, e.Timestamp())
		}
	case mtglib.EventTraffic:
		// IsRead 指的是对「远端」（Telegram 服务器）的读：
		// 从 Telegram 读到的数据要发回客户端，所以算下行。
		if e.IsRead {
			c.stats.BytesDown += uint64(e.Traffic)
		} else {
			c.stats.BytesUp += uint64(e.Traffic)
		}
	case mtglib.EventDomainFronting:
		c.stats.Fronted++
	case mtglib.EventReplayAttack:
		c.stats.ReplayAttacks++
	case mtglib.EventConcurrencyLimited:
		c.stats.Limited++
	}
}

// touchClientLocked 更新客户端 IP 的最近使用时间。调用方必须持有 c.mu。
// 超过上限时淘汰最久没用的那个。
func (c *statsCollector) touchClientLocked(ip string, at time.Time) {
	cl := c.clients[ip]
	if cl == nil {
		if len(c.clients) >= maxClients {
			var oldest string
			for k, v := range c.clients {
				if oldest == "" || v.LastSeen.Before(c.clients[oldest].LastSeen) {
					oldest = k
				}
			}
			delete(c.clients, oldest)
		}
		cl = &Client{IP: ip}
		c.clients[ip] = cl
	}
	cl.LastSeen = at
	cl.Sessions++
}

// recordWarning 记下 mtg 的最近一条警告。
func (c *statsCollector) recordWarning(msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats.LastWarning = msg
	c.stats.LastWarningAt = time.Now()
}

// snapshot 返回统计副本，客户端列表按最近使用时间倒序。
func (c *statsCollector) snapshot() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.stats
	out.Clients = make([]Client, 0, len(c.clients))
	for _, cl := range c.clients {
		out.Clients = append(out.Clients, *cl)
	}
	sort.Slice(out.Clients, func(i, j int) bool { return out.Clients[i].LastSeen.After(out.Clients[j].LastSeen) })
	return out
}

// mtgLogger 把 mtg 的日志接到 cnetwork 的标准日志上。
//
// 只转发 Warning 级别：Info / Debug 是每条连接的开始结束，量太大，
// 写进日志页反而淹没有用的信息。
// 同一条警告一分钟内只写一次 —— 被扫描时「检测到重放」这类警告会成片出现。
// 无论是否写日志，警告都会记进统计的 LastWarning，界面总能看到最新的那条。
type mtgLogger struct {
	name  string
	stats *statsCollector
	// shared 在所有 Named/Bind 派生出的 logger 之间共享，用于去重限流。
	shared *logLimiter
}

type logLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func newLogger(stats *statsCollector) *mtgLogger {
	return &mtgLogger{stats: stats, shared: &logLimiter{last: map[string]time.Time{}}}
}

func (l *mtgLogger) Named(name string) mtglib.Logger {
	n := name
	if l.name != "" {
		n = l.name + "." + name
	}
	return &mtgLogger{name: n, stats: l.stats, shared: l.shared}
}

// Bind 系列只用于给结构化日志附加字段（客户端 IP、数据中心编号等）。
// 这里不记录这些字段（尤其是客户端 IP，避免日志里堆满地址），直接返回自身。
func (l *mtgLogger) BindInt(string, int) mtglib.Logger    { return l }
func (l *mtgLogger) BindStr(string, string) mtglib.Logger { return l }
func (l *mtgLogger) BindJSON(string, string) mtglib.Logger {
	return l
}

// Printf 在 mtg 里用于逐条连接的调试信息（比如每条转发结束时的
// "... has been finished"），量很大且不是问题，所以和 Info 一样丢弃。
func (l *mtgLogger) Printf(string, ...any)    {}
func (l *mtgLogger) Info(string)              {}
func (l *mtgLogger) InfoError(string, error)  {}
func (l *mtgLogger) Debug(string)             {}
func (l *mtgLogger) DebugError(string, error) {}
func (l *mtgLogger) Warning(msg string)       { l.warn(msg) }
func (l *mtgLogger) WarningError(msg string, err error) {
	if err != nil {
		msg = msg + ": " + err.Error()
	}
	l.warn(msg)
}

// warn 记录统计并按限流规则写日志。
func (l *mtgLogger) warn(msg string) {
	full := msg
	if l.name != "" {
		full = l.name + ": " + msg
	}
	l.stats.recordWarning(full)

	l.shared.mu.Lock()
	now := time.Now()
	last, seen := l.shared.last[full]
	if seen && now.Sub(last) < time.Minute {
		l.shared.mu.Unlock()
		return
	}
	// 防止不同的错误文本（比如带不同 IP）让 map 无限增长：超过 200 条直接清空重来。
	if len(l.shared.last) > 200 {
		l.shared.last = map[string]time.Time{}
	}
	l.shared.last[full] = now
	l.shared.mu.Unlock()
	log.Printf("警告: MTProto %s", full)
}
