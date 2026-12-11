//go:build linux

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func daemonExeName() string { return "cnetworkd" }

func lookPath(name string) (string, error) { return exec.LookPath(name) }

// startDaemon 启动 daemon 进程。
//
// 优先交给 systemd：用户级 unit 已经处理好了崩溃重启、日志收集和开机自启，
// 由它接管比 GUI 自己拉一个裸进程更合适。只有在 systemd 不可用或
// unit 没安装时才回退到直接启动。
func startDaemon(bin, sock string) error {
	// 便携模式下跳过 systemd：unit 文件里的路径是安装时写死的，
	// 与程序当前所在目录无关，交给它启动会连到另一个 socket 上，
	// 表现为「daemon 起来了但界面还是连不上」。
	if portableRoot() == "" {
		if _, err := exec.LookPath("systemctl"); err == nil {
			cmd := exec.Command("systemctl", "--user", "start", "cnetworkd")
			if err := cmd.Run(); err == nil {
				return nil
			}
			// unit 未安装或启动失败，落到下面直接起进程
		}
	}

	// 显式传 -socket：GUI 和 daemon 各有一份便携模式判定
	// （模块边界导致的重复），万一两边判断不一致，
	// 被拉起来的 daemon 也会用 GUI 认定的这个路径，不至于连不上。
	cmd := exec.Command(bin, "run", "-socket", sock)
	cmd.Stdout = nil
	cmd.Stderr = nil
	// 独立进程组：GUI 退出（甚至被 Ctrl-C）时不会把 daemon 一起带走。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// 不 Wait —— daemon 要活得比 GUI 久。
	go func() { _ = cmd.Process.Release() }()
	return nil
}

var _ = os.Getpid
