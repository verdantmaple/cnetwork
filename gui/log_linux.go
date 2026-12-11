//go:build linux

package main

// setupLogging 在 Linux 上不做重定向。
//
// GUI 通常由 systemd 或桌面环境启动，stderr 会被 journal 收集；
// 从终端手动启动时也能直接看到输出。没有 Windows 上
// "windowsgui 子系统没有控制台"那个问题，因此不需要落盘。
func setupLogging() string { return "" }
