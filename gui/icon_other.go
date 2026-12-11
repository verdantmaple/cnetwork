//go:build !windows

package main

import "github.com/wailsapp/wails/v3/pkg/application"

// applyTitleBarIcon 在非 Windows 平台是空操作。
//
// 标题栏图标由窗口管理器按 .desktop 文件或应用 ID 决定，
// 不需要程序自己往窗口上挂图标 —— 这是 Windows 独有的补丁，
// 成因见 icon_windows.go 的说明。
func applyTitleBarIcon(_ *application.WebviewWindow) {}
