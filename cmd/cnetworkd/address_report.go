package main

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"

	"cnetwork/internal/addressreport"
	"cnetwork/internal/channel"
	"cnetwork/internal/iphistory"
)

// loadAddressReporter 读取程序旁的 address-report.json 并创建上报器。
//
// The sidecar travels with the Windows binaries, without replacing the user's
// existing channel configuration. Credentials are never exposed through the API.
//
// 拆成「加载」和「运行」两步，是因为控制面（查询服务器上的 IP 变更记录）
// 在启动时就要拿到上报器，而上报循环要等 daemon 其余部分就绪后才开始跑。
//
// 返回 nil 表示没有配置或未启用上报；配置有问题时也返回 nil，
// 同时把错误写进 mgr 的上报状态，让界面顶部能显示出原因。
func loadAddressReporter(mgr *channel.Manager) *addressreport.Reporter {
	exe, err := os.Executable()
	if err != nil {
		log.Print("自动上报：无法确定程序目录")
		return nil
	}
	path := filepath.Join(filepath.Dir(exe), addressreport.FileName)
	cfg, err := addressreport.Load(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		log.Print("自动上报配置无效，请检查程序旁的 address-report.json")
		mgr.SetAddressReport(addressreport.Status{Enabled: true, Port: 29991, Error: "自动上报配置无效，请检查 address-report.json"})
		return nil
	}
	if !cfg.Enabled {
		return nil
	}
	reporter, err := addressreport.New(cfg)
	if err != nil {
		log.Printf("自动上报：%v", err)
		mgr.SetAddressReport(addressreport.Status{Enabled: true, Server: cfg.Server, Port: cfg.ProxyPort, Error: err.Error()})
		return nil
	}
	return reporter
}

// runAddressReporter 在后台运行上报循环，返回的通道在循环退出后关闭。
//
// 参数：
//   - reporter 为 nil 时直接返回已关闭的通道（没有启用上报）；
//   - history 为 nil 时不记录本机 IP 变更日志。
//
// 每次上报成功都会把 IP 交给 history.Record：IP 没变时它什么都不做，
// 变了才追加一条记录并写盘。
func runAddressReporter(ctx context.Context, mgr *channel.Manager, reporter *addressreport.Reporter, history *iphistory.Store) <-chan struct{} {
	done := make(chan struct{})
	if reporter == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		lastIP, lastError := "", ""
		reporter.Run(ctx, func(state addressreport.Status) {
			mgr.SetAddressReport(state)
			if state.Error != "" && state.Error != lastError {
				log.Printf("动态 IP 上报：%s", state.Error)
			}
			if state.Error == "" && state.IP != "" && (state.IP != lastIP || lastError != "") {
				log.Printf("动态 IP 上报成功：%s:%d（系统默认出口）", state.IP, state.Port)
			}

			// 记录本机 IP 变更日志。
			// 变更时间优先取服务器记录的 UpdatedAt（服务器收到新 IP 的时刻）；
			// 只有服务器没给时才用本机当前时间。
			if history != nil && state.Error == "" && state.IP != "" {
				at := state.UpdatedAt
				if at.IsZero() {
					at = time.Now()
				}
				changed, err := history.Record(state.IP, at)
				if err != nil {
					log.Printf("公网 IP 变更日志写盘失败：%v", err)
				}
				if changed && lastIP != "" && lastIP != state.IP {
					log.Printf("公网入口 IP 变更：%s → %s", lastIP, state.IP)
				}
			}
			lastIP, lastError = state.IP, state.Error
		})
	}()
	return done
}
