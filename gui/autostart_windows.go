//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// 用注册表的 Run 键而不是计划任务或 Windows 服务：
//
//   - Run 键写在 HKEY_CURRENT_USER 下，**不需要管理员权限**。
//     Windows 版的 cnetworkd 本来就不需要提权（不建路由表），
//     为了自启动而要求 UAC 提权是本末倒置。
//   - 计划任务能做到"开机即启动、无需登录"，但注册需要管理员。
//     中转工作机通常保持登录状态，登录后启动已经够用。
//   - Windows 服务最正式，但要在代码里处理 SCM 的启停消息，
//     而且同样需要管理员权限安装。
const (
	runKeyPath = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue   = "cnetworkd"
)

// daemonCommand 返回写入注册表的启动命令。
// 路径含空格时必须加引号，否则 Windows 会把它当成多个参数。
func daemonCommand() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	bin := filepath.Join(filepath.Dir(exe), daemonExeName())
	if _, err := os.Stat(bin); err != nil {
		return "", fmt.Errorf("找不到 %s: %w", daemonExeName(), err)
	}
	return `"` + bin + `" run`, nil
}

func autostartStatus() autostartState {
	st := autostartState{Supported: true, Detail: `HKCU\` + runKeyPath + `\` + runValue}

	k, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.QUERY_VALUE)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	defer k.Close()

	v, _, err := k.GetStringValue(runValue)
	if err != nil {
		// 值不存在就是未启用，不算错误
		return st
	}
	st.Enabled = true

	// 路径变了（比如程序被移动过）时要提醒，否则开机会启动到旧位置
	if want, err := daemonCommand(); err == nil && !strings.EqualFold(v, want) {
		st.Detail += "  ⚠ 已注册的路径与当前程序不一致，建议重新开关一次"
	}
	return st
}

func setAutostart(enable bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("打开注册表: %w", err)
	}
	defer k.Close()

	if !enable {
		if err := k.DeleteValue(runValue); err != nil && !os.IsNotExist(err) {
			// 值本来就不存在时 DeleteValue 会报错，视作已达成目标
			if !strings.Contains(err.Error(), "cannot find") {
				return fmt.Errorf("删除自启动项: %w", err)
			}
		}
		return nil
	}

	cmd, err := daemonCommand()
	if err != nil {
		return err
	}
	if err := k.SetStringValue(runValue, cmd); err != nil {
		return fmt.Errorf("写入自启动项: %w", err)
	}
	return nil
}
