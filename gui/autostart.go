package main

// 开机自启动。
//
// 注册的是 **daemon 而不是 GUI** —— 开机后代理通道应当直接可用，
// 不该要求先打开界面。GUI 只是观察和配置的工具，随时开关都不影响转发。
//
// 各平台的实现在 autostart_linux.go / autostart_windows.go。

// autostartState 描述当前的自启动状态，供界面显示。
type autostartState struct {
	// Supported 为 false 时界面应隐藏该开关而不是显示一个点不动的控件。
	Supported bool `json:"supported"`
	Enabled   bool `json:"enabled"`
	// Detail 说明具体注册在哪里，出问题时用户能自己去查。
	Detail string `json:"detail,omitempty"`
	// Error 是查询状态时遇到的问题，不影响其他功能。
	Error string `json:"error,omitempty"`
}
