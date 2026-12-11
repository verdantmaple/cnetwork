//go:build linux

package main

import (
	"os"
	"path/filepath"
)

// socketPath 与 cnetworkd 的默认值保持一致。
func socketPath() string {
	if p := os.Getenv("CNETWORK_SOCKET"); p != "" {
		return p
	}
	// 便携模式下 socket 也在程序目录，与 daemon 的判断保持一致。
	if root := portableRoot(); root != "" {
		return filepath.Join(root, "cnetworkd.sock")
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "cnetwork.sock")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "cnetwork", "cnetworkd.sock")
}
