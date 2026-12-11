//go:build windows

package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"
)

// setupLogging 把日志写入文件。
//
// GUI 用 -H windowsgui 编译（否则每次打开都会附带一个控制台窗口），
// 而那样一来 stdout/stderr 就没有去处了 —— 出问题时完全看不到线索。
// 所以必须落盘，否则"界面打不开"这类故障将无从排查。
//
// 只保留单个文件并在超过上限时截断：这些日志是给排查用的，
// 不值得为它引入轮转逻辑，但也不能让它无限增长。
func setupLogging() string {
	dir := filepath.Join(localAppData(), "cnetwork")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	path := filepath.Join(dir, "gui.log")

	// 超过 1MB 就从头开始，避免长期运行后文件失控
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		_ = os.Remove(path)
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return ""
	}
	// 同时保留 stderr：从命令行启动时（比如排查用）仍能直接看到输出
	log.SetOutput(io.MultiWriter(os.Stderr, f))
	log.SetFlags(log.LstdFlags)
	fmt.Fprintf(f, "\n===== %s 启动 =====\n", nowStamp())
	return path
}

func localAppData() string {
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "AppData", "Local")
}

func nowStamp() string {
	return time.Now().Format("2006-01-02 15:04:05")
}
