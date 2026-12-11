package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"cnetwork/internal/api"
	"cnetwork/internal/channel"
	"cnetwork/internal/config"
	"cnetwork/internal/iphistory"
	"cnetwork/internal/logbuf"
	"cnetwork/internal/mtproto"
	"cnetwork/internal/traffic"
)

func cmdRun(args []string) error {
	// 变量名不用 fs —— 会遮蔽 io/fs 包，下面判断文件不存在要用到它
	flags := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := flags.String("config", defaultConfigPath(), "配置文件路径")
	dataDir := flags.String("data", defaultDataDir(), "数据目录")
	sockPath := flags.String("socket", defaultSocketPath(), "控制面 Unix socket 路径")
	if err := flags.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		// 首次运行时配置还不存在，这不是错误 —— 自动建一份空的。
		// 要求用户先手动跑一次 config init 是糟糕的体验：
		// GUI 会自动拉起 daemon，那一步失败用户根本看不到原因。
		if errors.Is(err, fs.ErrNotExist) {
			cfg = config.Default()
			if serr := cfg.Save(*cfgPath); serr != nil {
				return fmt.Errorf("创建初始配置 %s 失败: %w", *cfgPath, serr)
			}
			log.Printf("首次运行，已创建空配置: %s", *cfgPath)
			log.Print("尚未定义任何通道 —— 请在界面「网络环境」页查看网卡后建立通道")
		} else {
			return err
		}
	}

	store, err := traffic.Open(filepath.Join(*dataDir, "traffic.json"))
	if err != nil {
		// 流量数据损坏不应阻止 daemon 启动，它是辅助功能。
		log.Printf("警告: %v", err)
	}

	// 日志同时写 stderr（journal 收集）和内存环形缓冲（控制面查询）
	logs := logbuf.New(1000)
	log.SetOutput(io.MultiWriter(os.Stderr, logs))

	mgr := channel.New(cfg, store, *cfgPath)

	// 公网 IP 变更日志。打不开（文件损坏等）时仍可用，只是从空历史开始。
	ipHistory, err := iphistory.Open(filepath.Join(*dataDir, iphistory.FileName))
	if err != nil {
		log.Printf("警告: %v", err)
	}

	// 动态 IP 上报器在控制面启动前创建：控制面要用它查询服务器上的变更记录。
	// 上报循环本身要等通道启动后才开始跑（见下方 runAddressReporter）。
	reporter := loadAddressReporter(mgr)

	// MTProto 入口。生成链接时用动态 IP 上报得到的公网 IP 作为备用地址。
	mtprotoSvc := mtproto.New(func() string { return mgr.AddressReportStatus().IP })

	// 来源 IP 白名单（访问控制）。必须在启动任何通道和 MTProto 入口之前设置好，
	// 否则先启动的入口会在没有白名单的情况下对外开放。
	// accessCtx 在 daemon 退出时取消，动态名单订阅随之停止。
	accessCtx, accessCancel := context.WithCancel(context.Background())
	defer accessCancel()
	// 白名单总是套在入口上（没启用时处于「全部放行」状态），界面里随时可以打开、修改，不用重启。
	accessCtl := newAccessController(accessCtx, cfg.AccessControl, reporter, *dataDir)
	mgr.SetAccessGate(accessCtl.Gate())
	mtprotoSvc.SetAccessGate(accessCtl.Gate())

	// 控制面请求停止时，走的是和收到信号完全一样的那条优雅退出路径。
	// 缓冲 1 + 非阻塞发送：重复点几次「停止」不该阻塞 HTTP 处理协程，
	// 也不该排队触发多轮关闭。
	shutdownReq := make(chan struct{}, 1)

	ctrl := &api.Server{
		SocketPath: *sockPath,
		Manager:    mgr,
		Traffic:    store,
		Logs:       logs,
		// MTProto 入口、公网 IP 变更日志、服务器变更记录查询。
		MTProto:         mtprotoSvc,
		IPHistory:       ipHistory,
		AddressReporter: reporter,
		Access:          accessCtl,
		OnShutdown: func() {
			select {
			case shutdownReq <- struct{}{}:
			default:
			}
		},
		// 传实际生效的路径（可能被命令行参数覆盖），不是默认值。
		Paths: api.PathInfo{
			Config:   *cfgPath,
			Data:     *dataDir,
			Socket:   *sockPath,
			Portable: portableEnabled(),
		},
	}
	if err := ctrl.Start(); err != nil {
		return err
	}

	fmt.Printf("cnetworkd 已启动\n")
	fmt.Printf("  配置:   %s\n", *cfgPath)
	fmt.Printf("  数据:   %s\n", *dataDir)
	fmt.Printf("  控制面: %s\n", *sockPath)
	fmt.Println()

	mgr.StartEnabled()
	printChannels(mgr)

	// MTProto 入口启动失败（端口被占用等）不影响 daemon 和通道，
	// 原因会显示在界面的 MTProto 页里，用户改好设置后会自动重启入口。
	if cfg.MTProto.Enabled {
		_ = mtprotoSvc.Apply(mgr.Config().MTProto)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reportDone := runAddressReporter(ctx, mgr, reporter, ipHistory)

	// 必须等 Run 退出后再继续：它在返回前会把流量数据落盘，
	// 不等的话进程先退出，最后一个采样周期的数据就丢了。
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		mgr.Run(ctx)
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, shutdownSignals()...)

	// 两条触发途径，收尾流程共用一份 —— 分开写的话，改了一处忘了另一处，
	// 就会出现「命令行 Ctrl+C 数据完整、界面点停止丢数据」这类难查的差异。
	// Windows 尤其依赖控制面这条：那边收不到 SIGTERM。
	select {
	case <-stop:
		fmt.Println("\n正在停止...")
	case <-shutdownReq:
		fmt.Println("\n收到停止请求，正在停止...")
	}

	cancel()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		log.Print("警告: 后台任务未在 5 秒内退出，流量数据可能未完整落盘")
	}
	select {
	case <-reportDone:
	case <-time.After(5 * time.Second):
		log.Print("警告: 动态 IP 上报任务未及时退出")
	}
	mgr.StopAll()
	mtprotoSvc.Stop()

	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	return ctrl.Stop(sctx)
}

func printChannels(mgr *channel.Manager) {
	for _, st := range mgr.List() {
		icon := "○"
		switch st.Status {
		case channel.StatusRunning:
			icon = "●"
		case channel.StatusUnavailable, channel.StatusError:
			icon = "✕"
		}
		fmt.Printf("%s %-12s %s:%d → %s", icon, st.ID, st.Listen, st.Port, st.Bind)
		if st.Iface != nil {
			fmt.Printf(" (%s)", st.Iface.Name)
		}
		fmt.Println()
		if st.Error != "" {
			fmt.Printf("    %s\n", st.Error)
		}
		if st.Route != nil {
			fmt.Printf("    路由表 %d, priority %d, via %s\n",
				st.Route.Table, st.Route.Priority, st.Route.Gateway)
		}
	}
	fmt.Println()
}

// cmdConfigPortable 开关便携模式。
//
// 便携模式把配置和数据放在程序目录下，整个文件夹拷走就带走全部状态。
// 开启时会把现有配置搬过来，避免出现「换了模式后通道全没了」。
func cmdConfigPortable(off bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	marker := filepath.Join(dir, portableMarker)

	if off {
		if err := os.Remove(marker); err != nil {
			if os.IsNotExist(err) {
				fmt.Println("当前不是便携模式，无需关闭")
				return nil
			}
			return fmt.Errorf("删除标记文件失败: %w", err)
		}
		fmt.Printf("已关闭便携模式。配置改回读取: %s\n", defaultConfigPath())
		fmt.Printf("程序目录下的 config.yaml 不会被自动删除，确认无用后可自行清理。\n")
		return nil
	}

	if portableRoot() != "" {
		fmt.Printf("已经是便携模式: %s\n", dir)
		return nil
	}

	// 先确认目录可写 —— 装在 Program Files 之类只读位置时应当立刻失败，
	// 而不是等到保存配置时才报错。
	if err := os.WriteFile(marker, []byte(
		"这个文件的存在表示 cnetwork 使用便携模式：\n"+
			"配置与数据保存在本目录，而不是系统的用户数据目录。\n"+
			"删除它即可改回系统目录（也可以用 cnetworkd config portable off）。\n"), 0o644); err != nil {
		return fmt.Errorf("无法在程序目录写入文件，便携模式不可用（%w）；\n"+
			"程序若装在 Program Files 等只读位置，请改放到有写权限的目录", err)
	}

	// 把原有配置搬过来。不搬的话开启便携模式等于从零开始，
	// 用户会以为通道被删了。
	oldCfg := filepath.Join(appDataConfigDir(), "config.yaml")
	newCfg := filepath.Join(dir, "config.yaml")
	if _, err := os.Stat(newCfg); os.IsNotExist(err) {
		if data, rerr := os.ReadFile(oldCfg); rerr == nil {
			if werr := os.WriteFile(newCfg, data, 0o600); werr == nil {
				fmt.Printf("已复制原有配置: %s\n            → %s\n", oldCfg, newCfg)
			}
		}
	}

	fmt.Printf("已开启便携模式: %s\n", dir)
	fmt.Printf("  配置:   %s\n", defaultConfigPath())
	fmt.Printf("  数据:   %s\n", defaultDataDir())
	fmt.Printf("  控制面: %s\n", defaultSocketPath())

	// Unix socket 的路径长度有硬上限（sockaddr_un.sun_path，通常 108 字节），
	// 超了在 bind 时报的是 "invalid argument"，看不出跟路径长度有关。
	// 程序放在很深的目录里就会撞上，提前说清楚。
	if sock := defaultSocketPath(); len(sock) > 100 {
		fmt.Println()
		fmt.Printf("  ⚠ 控制面路径 %d 字节，接近系统上限（约 108）。\n", len(sock))
		fmt.Println("    过长会导致 daemon 启动失败且错误信息含糊（invalid argument）。")
		fmt.Println("    建议把程序放到路径更短的目录，例如 C:\\cnetwork\\ 或 ~/cnetwork/。")
	}

	fmt.Println()
	fmt.Println("正在运行的 cnetworkd 仍用旧路径，重启它才会生效。")
	return nil
}

func cmdConfig(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: cnetworkd config init|check|portable")
	}
	path := defaultConfigPath()
	if len(args) > 1 {
		path = args[1]
	}

	switch args[0] {
	case "init":
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("配置已存在，不覆盖: %s", path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(exampleConfig), 0o644); err != nil {
			return err
		}
		fmt.Printf("已生成示例配置: %s\n", path)
		fmt.Println("请按实际网卡修改 match 条件后，用 cnetworkd config check 校验")
		return nil

	case "check":
		cfg, err := config.Load(path)
		if err != nil {
			return err
		}
		fmt.Printf("配置校验通过: %s\n", path)
		fmt.Printf("  网卡标注 %d 条，通道 %d 个\n", len(cfg.Interfaces), len(cfg.Channels))
		for _, ch := range cfg.Channels {
			state := "停用"
			if ch.Enabled {
				state = "启用"
			}
			auth := ""
			if ch.Auth != nil && ch.Auth.Username != "" {
				auth = " [已认证]"
			}
			fmt.Printf("  - %-12s %s:%d → %s  %s%s\n",
				ch.ID, ch.Listen, ch.Port, ch.Bind, state, auth)
		}
		return nil

	case "portable":
		return cmdConfigPortable(len(args) > 1 && args[1] == "off")

	default:
		return fmt.Errorf("未知子命令: %s（可选 init/check/portable）", args[0])
	}
}
