//go:build linux

package api

import (
	"fmt"
	"os"
)

// secureSocket 用 0660 限制访问：属主与同组用户可用，其他人不可。
// GUI 以普通用户身份运行，加入同一属组即可访问控制面。
func secureSocket(path string) error {
	if err := os.Chmod(path, 0o660); err != nil {
		return fmt.Errorf("设置 socket 权限: %w", err)
	}
	return nil
}
