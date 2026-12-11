//go:build linux

package main

import (
	"fmt"
	"os/exec"
	"strings"
)

// Linux 交给 systemd 用户级 unit —— 它已经处理好崩溃重启、日志收集
// 和开机自启，比自己往 autostart 目录塞 .desktop 文件可靠得多。
//
// 前提是 unit 已安装（deploy/systemd/cnetworkd.service）。
// 没装时 Supported 为 false，界面会隐藏该开关而不是给一个点了没反应的控件。
const unitName = "cnetworkd.service"

func autostartStatus() autostartState {
	st := autostartState{Detail: "systemctl --user " + unitName}

	if _, err := exec.LookPath("systemctl"); err != nil {
		st.Error = "系统没有 systemctl"
		return st
	}
	// unit 未安装时 is-enabled 会报 "No such file or directory"
	out, err := exec.Command("systemctl", "--user", "is-enabled", unitName).CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil && (strings.Contains(s, "No such file") || strings.Contains(s, "not found")) {
		st.Error = "未安装 unit，请先复制 deploy/systemd/cnetworkd.service 到 ~/.config/systemd/user/"
		return st
	}

	st.Supported = true
	st.Enabled = s == "enabled"
	return st
}

func setAutostart(enable bool) error {
	verb := "disable"
	if enable {
		verb = "enable"
	}
	out, err := exec.Command("systemctl", "--user", verb, unitName).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %s", verb, strings.TrimSpace(string(out)))
	}
	return nil
}
