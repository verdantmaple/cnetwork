//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

func daemonExeName() string { return "cnetworkd.exe" }

func lookPath(name string) (string, error) { return exec.LookPath(name) }

// Windows 进程创建标志，取自 processthreadsapi.h。
//
// **CREATE_NO_WINDOW 与 DETACHED_PROCESS 互斥**（MSDN 明确说明
// DETACHED_PROCESS、CREATE_NEW_CONSOLE、CREATE_NO_WINDOW 三者不能同时使用）。
// 早先两个都设了，结果是行为未定义 —— CREATE_NO_WINDOW 失效，
// 每次打开界面都会弹出一个 cmd 窗口。
const (
	createNoWindow        = 0x08000000
	createNewProcessGroup = 0x00000200
)

// startDaemon 启动 daemon 进程。
//
//   - CREATE_NO_WINDOW      给进程一个控制台但不显示窗口。
//     不用 DETACHED_PROCESS（完全不给控制台）是因为两者互斥，
//     而且保留控制台后 daemon 的日志写入不会出错。
//   - CREATE_NEW_PROCESS_GROUP  让 daemon 不接收父进程的 Ctrl+C/Ctrl+Break，
//     这样关掉 GUI 不会连带杀掉正在服务的代理通道（见 DESIGN.md §4.1）。
//
// cnetworkd 本身编译为 console 子系统 —— 它要能在命令行直接用
// （list / probe / config check），所以不能改成 windowsgui，
// 隐藏窗口只能靠这里的创建标志。
func startDaemon(bin, sock string) error {
	// 显式传 -socket：GUI 和 daemon 各有一份便携模式判定
	// （模块边界导致的重复），万一两边判断不一致，
	// 被拉起来的 daemon 也会用 GUI 认定的这个路径，不至于连不上。
	cmd := exec.Command(bin, "run", "-socket", sock)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | createNewProcessGroup,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// 不 Wait —— daemon 要活得比 GUI 久。
	go func() { _ = cmd.Process.Release() }()
	return nil
}
