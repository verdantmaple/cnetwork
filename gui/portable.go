package main

import (
	"os"
	"path/filepath"
)

// 便携模式的判定。
//
// **这份实现必须与 cmd/cnetworkd/portable.go 完全一致** ——
// GUI 和 daemon 各自算 socket 路径，算不到一处就连不上，
// 表现为「界面一直显示未连接，但 cnetworkd 明明在跑」。
//
// gui 是独立的 Go module，没法直接引用主模块的 internal 包，
// 这份重复是模块边界带来的，不是疏忽。为降低不同步的风险，
// GUI 启动 daemon 时会显式传 -socket（见 ensureDaemon），
// 这样即使两边判断出现分歧，被拉起来的 daemon 也会用 GUI 认定的路径。

// portableMarker 是启用便携模式的标记文件名。与 daemon 侧一致。
const portableMarker = "cnetwork.portable"

// portableRoot 返回便携模式的根目录，未启用时返回空字符串。
func portableRoot() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	if st, err := os.Stat(filepath.Join(dir, portableMarker)); err == nil && !st.IsDir() {
		return dir
	}
	return ""
}
