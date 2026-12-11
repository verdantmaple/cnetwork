//go:build !windows

package main

// 确认对话框的按钮标签。
//
// 非 Windows 平台（Linux 用 GTK 的 AlertDialog）会把 Label 直接作为
// 按钮文字显示，回调也按索引对应，因此这里可以填中文。
// Windows 上则完全相反 —— 原因见 confirm_windows.go。
const (
	confirmButtonLabel = "停止并退出"
	cancelButtonLabel  = "取消"
)
