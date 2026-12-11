package main

import (
	"context"
	"log"
	"path/filepath"
	"sync"

	"cnetwork/internal/access"
	"cnetwork/internal/addressreport"
	"cnetwork/internal/config"
)

// accessController 管理来源 IP 白名单（访问控制）的运行时状态，让界面改了白名单之后立即生效、不用重启。
//
// 它持有唯一一个 access.Gate，这个 Gate 在启动任何入口之前就套在所有监听器上
// （即使配置里没启用，也套上，只是处于「关闭 = 全部放行」状态），所以之后随时可以打开。
//
// Apply 按新配置做三件事：
//  1. 替换固定部分（局域网默认段 + static）；
//  2. 需要动态名单而订阅没在跑时启动订阅；不需要时停掉订阅并清空动态部分；
//  3. 最后才打开/关闭总开关 —— 先把名单准备好再打开，打开的那一刻名单已经是完整的。
//
// 并发：Apply 和 Status 可能同时被控制面的不同请求调用，用 mu 串行化。
type accessController struct {
	// ctx 是 daemon 的生命周期；订阅循环的 ctx 从它派生。
	ctx context.Context
	// gate 是唯一的白名单，创建后不变。
	gate *access.Gate
	// reporter 是动态 IP 上报器（可能为 nil）。订阅动态名单要用它的服务器地址、证书和上报密钥。
	reporter *addressreport.Reporter
	// dataDir 是数据目录，动态名单缓存放在这里。
	dataDir string

	mu sync.Mutex
	// cfg 是最近一次 Apply 的配置。
	cfg config.AccessControl
	// sub / subCancel / subDone 是正在运行的动态订阅；没在跑时都为 nil。
	sub       *access.Subscriber
	subCancel context.CancelFunc
	subDone   chan struct{}
}

// newAccessController 创建访问控制器并按启动时的配置生效一次。
//
// 参数：
//   - ctx：daemon 的生命周期，取消时动态订阅随之停止；
//   - cfg：配置文件里的 accessControl 段；
//   - reporter：动态 IP 上报器，可以为 nil（此时 dynamic 无法生效，状态里会说明原因）；
//   - dataDir：数据目录。
//
// 失败策略：启用了 dynamic 但没有可用的 address-report.json 时，不会退回「全部放行」，
// 而是只让固定部分（本机、局域网、static）生效，并在日志和状态里说明原因。
// 白名单是安全功能，配置出错时宁可把人挡在外面，也不能悄悄失效。
func newAccessController(ctx context.Context, cfg config.AccessControl, reporter *addressreport.Reporter, dataDir string) *accessController {
	gate, _ := access.NewGate(false, nil)
	// NewGate 创建出来是「已启用」的；先关掉，由 Apply 按配置决定开不开。
	gate.SetEnabled(false)
	c := &accessController{ctx: ctx, gate: gate, reporter: reporter, dataDir: dataDir}
	c.Apply(cfg)
	return c
}

// Gate 返回白名单，交给通道和 MTProto 入口套在监听器上。
func (c *accessController) Gate() *access.Gate {
	return c.gate
}

// DynamicAvailable 报告能不能订阅动态名单（程序旁有已启用且有效的 address-report.json）。
func (c *accessController) DynamicAvailable() bool {
	return c.reporter != nil
}

// Apply 让新配置立即生效。配置应已通过 config.Validate（控制面先落盘再调用这里）。
func (c *accessController) Apply(cfg config.AccessControl) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.cfg
	c.cfg = cfg

	// 1. 固定部分。配置校验过，正常不会失败；万一失败，只放行本机和局域网。
	if err := c.gate.SetStatic(cfg.DenyLAN, cfg.StaticCIDRs()); err != nil {
		log.Printf("访问控制：固定白名单无效（%v），只放行本机和局域网", err)
		_ = c.gate.SetStatic(false, nil)
	}

	// 2. 动态部分：只有「启用 + dynamic + 有上报配置」时才订阅。
	wantSub := cfg.Enabled && cfg.Dynamic && c.reporter != nil
	if wantSub && c.sub == nil {
		c.startSubscriberLocked()
	}
	if !wantSub && c.sub != nil {
		c.stopSubscriberLocked()
	}
	if cfg.Enabled && cfg.Dynamic && c.reporter == nil {
		log.Print("访问控制：配置了 dynamic，但程序旁没有已启用且有效的 address-report.json，无法订阅动态白名单；现在只有固定白名单生效")
	}

	// 3. 总开关最后动：打开的那一刻固定部分、动态缓存都已经就位。
	c.gate.SetEnabled(cfg.Enabled)
	switch {
	case cfg.Enabled && !prev.Enabled:
		log.Printf("访问控制：已启用，固定白名单 %d 条（含默认放行的本机和局域网：%v），动态白名单：%v", c.gate.StaticCount(), !cfg.DenyLAN, cfg.Dynamic)
	case !cfg.Enabled && prev.Enabled:
		log.Print("访问控制：已关闭，所有来源都可以连接（仍需通过密码认证）")
	case cfg.Enabled:
		log.Printf("访问控制：白名单设置已更新，固定白名单 %d 条，动态白名单：%v", c.gate.StaticCount(), cfg.Dynamic)
	}
}

// startSubscriberLocked 启动动态名单订阅。调用方必须持有 mu。
// 订阅一启动就先加载磁盘缓存（见 Subscriber.Run），所以重新打开动态名单时不用等服务器推送。
func (c *accessController) startSubscriberLocked() {
	rc := c.reporter.Config()
	sub := access.NewSubscriber(c.gate, access.DynamicConfig{
		Server:    rc.Server,
		Endpoint:  rc.Endpoint,
		Token:     rc.ReportToken,
		CertFile:  rc.CertificateFile,
		CachePath: filepath.Join(c.dataDir, access.CacheFileName),
	})
	ctx, cancel := context.WithCancel(c.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sub.Run(ctx)
	}()
	c.sub, c.subCancel, c.subDone = sub, cancel, done
}

// stopSubscriberLocked 停止动态名单订阅并清空动态部分。调用方必须持有 mu。
//
// 必须等订阅循环真正退出后再清空：否则它可能在清空之后又收到一份名单、把动态部分写回去。
// 订阅循环对 ctx 取消的响应是即时的（正在进行的 HTTP 请求随 ctx 中断），等待时间很短。
func (c *accessController) stopSubscriberLocked() {
	c.subCancel()
	<-c.subDone
	c.sub, c.subCancel, c.subDone = nil, nil, nil
	c.gate.SetDynamic(nil)
}

// Status 返回运行状态给控制面和界面显示。
func (c *accessController) Status() access.Status {
	c.mu.Lock()
	cfg := c.cfg
	sub := c.sub
	c.mu.Unlock()

	var st access.Status
	if sub != nil {
		st = sub.Status()
	}
	st.Enabled = cfg.Enabled
	st.Dynamic = cfg.Dynamic
	st.StaticCount = c.gate.StaticCount()
	st.DynamicCount = c.gate.DynamicCount()
	st.Rejected = c.gate.Rejected()
	st.RecentRejected = c.gate.RecentRejections()
	if cfg.Enabled && cfg.Dynamic && c.reporter == nil {
		st.Error = "没有可用的 address-report.json，无法订阅动态白名单"
	}
	return st
}
