package main

import (
	"os"
	"path/filepath"
)

// 便携模式：把配置和数据放在程序自己的目录里，而不是系统的用户数据目录。
//
// 好处是整个文件夹拷走就带走了全部状态，换机器、备份、放 U 盘都不用再去
// AppData 里翻。代价见下面 portableRoot 的说明。
//
// **GUI 侧有一份完全相同的实现（gui/portable.go），两边必须保持一致** ——
// 它们要各自算出同一个 socket 路径才能连上。改动这里时必须同步改那边。
// GUI 启动 daemon 时会显式传 -socket 作为双保险，但 daemon 被单独运行
// （命令行、开机自启）时仍然只能靠自己判断。

// portableMarker 是启用便携模式的标记文件名。
//
// 用显式标记而不是「程序目录下有 config.yaml 就算」：后者太隐式，
// 用户只是想拷一份配置出来看看，就会意外切换模式，
// 且切换后旧配置还在原处，会出现「改了没生效」的困惑。
const portableMarker = "cnetwork.portable"

// portableRoot 返回便携模式的根目录，未启用时返回空字符串。
//
// 判定条件是程序所在目录下存在 portableMarker 文件。用 os.Executable
// 而不是工作目录 —— 从别处双击或用服务方式启动时，工作目录不是程序目录。
//
// 注意：程序装在 Program Files 之类只读位置时不要开便携模式，
// 那里普通用户没有写权限，配置会保存失败。
func portableRoot() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	// 解析符号链接：Linux 上程序可能通过 /usr/local/bin 的软链调用，
	// 标记文件应该跟着真实文件走。
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	if st, err := os.Stat(filepath.Join(dir, portableMarker)); err == nil && !st.IsDir() {
		return dir
	}
	return ""
}

// portableEnabled 供 doctor 与启动信息显示当前处于哪种模式。
func portableEnabled() bool { return portableRoot() != "" }

// appDataConfigDir 返回**非便携模式下**的配置目录。
//
// 开启便携模式时要从这里把旧配置搬过去，所以不能直接用
// defaultConfigPath —— 那个在标记文件写好之后已经指向程序目录了。
func appDataConfigDir() string {
	return filepath.Dir(nonPortableConfigPath())
}
