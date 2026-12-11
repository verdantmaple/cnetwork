//go:build windows

package main

import (
	"os"
	"path/filepath"
)

// Windows 用标准的应用数据目录：
//   配置放漫游目录（%APPDATA%），随用户配置文件同步；
//   运行数据放本地目录（%LOCALAPPDATA%），不参与漫游。

func appDataDir(local bool) string {
	env := "APPDATA"
	if local {
		env = "LOCALAPPDATA"
	}
	if d := os.Getenv(env); d != "" {
		return filepath.Join(d, "cnetwork")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "AppData", map[bool]string{true: "Local", false: "Roaming"}[local], "cnetwork")
}

// 三个路径都优先落在便携目录下 —— 要么全在程序目录，要么全在系统目录，
// 不能一半一半，否则「拷走整个文件夹」就带不全状态了。

func defaultConfigPath() string {
	if root := portableRoot(); root != "" {
		return filepath.Join(root, "config.yaml")
	}
	return filepath.Join(appDataDir(false), "config.yaml")
}

func defaultDataDir() string {
	if root := portableRoot(); root != "" {
		return root
	}
	return appDataDir(true)
}

// defaultSocketPath 返回控制面 Unix socket 路径。
//
// Windows 10 1803+ 原生支持 AF_UNIX，Go 也支持，因此两个平台可以用同一套代码。
// 但 socket 文件不会在进程退出时自动消失，api 包启动时会先清理残留。
func defaultSocketPath() string {
	if root := portableRoot(); root != "" {
		return filepath.Join(root, "cnetworkd.sock")
	}
	return filepath.Join(appDataDir(true), "cnetworkd.sock")
}

// shutdownSignals 是触发优雅退出的信号。
//
// Windows 没有 POSIX 信号，syscall.SIGTERM 虽然有定义但不会真正投递，
// 实际能收到的只有 Ctrl+C / Ctrl+Break 映射出的 os.Interrupt。
// 作为服务运行时，停止请求由服务控制管理器发出，需另行处理。
func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

// nonPortableConfigPath 是忽略便携模式时的配置路径，供切换模式时迁移旧配置。
func nonPortableConfigPath() string {
	return filepath.Join(appDataDir(false), "config.yaml")
}
