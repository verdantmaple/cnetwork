package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"

	"cnetwork/internal/config"
	"cnetwork/internal/selfcheck"
)

// doctor 是 selfcheck 的命令行外壳。
//
// 检查逻辑放在 internal/selfcheck，与界面共用同一套 —— 否则
// "命令行说没问题、界面说有问题"会让人无从判断。
// 这里 daemon 可能没在运行，因此传 nil manager，走静态检查路径。
func cmdDoctor(args []string) error {
	flags := flag.NewFlagSet("doctor", flag.ExitOnError)
	cfgPath := flags.String("config", defaultConfigPath(), "配置文件路径")
	sockPath := flags.String("socket", defaultSocketPath(), "控制面 socket 路径")
	deep := flags.Bool("deep", false, "额外做出口探测（会产生真实流量）")
	if err := flags.Parse(args); err != nil {
		return err
	}

	fmt.Println("cnetworkd 自检")
	fmt.Println("============================================================")
	fmt.Println()

	// 先说清楚配置从哪来 —— 便携模式和系统目录两种可能，
	// 弄错的话后面所有"配置里没有这个通道"的疑惑都无从查起。
	if portableEnabled() {
		fmt.Printf("  ✓ %-14s 便携模式（配置与数据都在程序目录）\n", "运行模式")
	} else {
		fmt.Printf("  ✓ %-14s 标准模式（配置在系统用户目录）\n", "运行模式")
	}

	cfg, cfgErr := config.Load(*cfgPath)
	switch {
	case cfgErr == nil:
		fmt.Printf("  ✓ %-14s %s（通道 %d 个，网卡标注 %d 条）\n",
			"配置", *cfgPath, len(cfg.Channels), len(cfg.Interfaces))
	case errors.Is(cfgErr, fs.ErrNotExist):
		fmt.Printf("  ! %-14s 尚不存在: %s\n", "配置", *cfgPath)
		fmt.Printf("      → 首次运行 cnetworkd run 时会自动创建\n")
	default:
		fmt.Printf("  ✗ %-14s %v\n", "配置", cfgErr)
		fmt.Printf("      → 修正后用 cnetworkd config check 校验\n")
		return fmt.Errorf("自检未通过")
	}

	rep := selfcheck.Run(cfg, nil, selfcheck.Options{
		ConfigPath: *cfgPath,
		SocketPath: *sockPath,
		Deep:       *deep,
	})

	for _, it := range rep.Items {
		icon := "✓"
		switch it.Status {
		case selfcheck.StatusFail:
			icon = "✗"
		case selfcheck.StatusWarn:
			icon = "!"
		}
		fmt.Printf("  %s %-14s %s\n", icon, it.Name, it.Detail)
		if it.Hint != "" {
			fmt.Printf("      → %s\n", it.Hint)
		}
	}

	fmt.Println()
	fmt.Println("============================================================")
	fmt.Printf("  %s\n", rep.Summary)
	if !rep.OK {
		return fmt.Errorf("自检未通过")
	}
	return nil
}
