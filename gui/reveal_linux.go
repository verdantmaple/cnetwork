//go:build linux

package main

import (
	"fmt"
	"os/exec"
)

// revealInFileManager 用 xdg-open 打开目标所在目录。
//
// 不像 Windows 那样选中文件 —— xdg-open 没有等价选项，
// 各家文件管理器的参数也不统一，打开目录是唯一稳妥的做法。
func revealInFileManager(target string) error {
	dir := dirOf(target)
	if _, err := exec.LookPath("xdg-open"); err != nil {
		return fmt.Errorf("找不到 xdg-open，无法打开文件管理器；路径是 %s", dir)
	}
	cmd := exec.Command("xdg-open", dir)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("打开文件管理器失败: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
