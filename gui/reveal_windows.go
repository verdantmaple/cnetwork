//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// revealInFileManager 用资源管理器打开目标。
//
// 目标是文件时用 /select 把它选中，比只打开目录更省事 ——
// 用户要找的往往就是那个文件本身。
func revealInFileManager(target string) error {
	args := []string{}
	if st, err := os.Stat(target); err == nil && !st.IsDir() {
		args = append(args, "/select,"+target)
	} else {
		args = append(args, dirOf(target))
	}

	cmd := exec.Command("explorer.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	// explorer.exe 打开成功时也可能返回非零退出码，这是它的老毛病，
	// 因此只看能不能启动，不看退出码。
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("打开资源管理器失败: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
