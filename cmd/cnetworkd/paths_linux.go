//go:build linux

package main

import (
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

// 路径遵循 XDG 规范，装在用户目录即可运行，不需要 root。

func defaultConfigPath() string {
	if root := portableRoot(); root != "" {
		return filepath.Join(root, "config.yaml")
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "cnetwork", "config.yaml")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "cnetwork", "config.yaml")
}

func defaultDataDir() string {
	if root := portableRoot(); root != "" {
		return root
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "cnetwork")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "cnetwork")
}

func defaultSocketPath() string {
	if root := portableRoot(); root != "" {
		return filepath.Join(root, "cnetworkd.sock")
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "cnetwork.sock")
	}
	return filepath.Join(defaultDataDir(), "cnetworkd.sock")
}

// shutdownSignals 是触发优雅退出的信号。
// systemd 停止服务时发 SIGTERM，因此必须监听它。
func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

var _ = signal.Notify

// nonPortableConfigPath 是忽略便携模式时的配置路径，供切换模式时迁移旧配置。
func nonPortableConfigPath() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "cnetwork", "config.yaml")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "cnetwork", "config.yaml")
}
