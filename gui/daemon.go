package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 本文件负责在 GUI 启动时确保 cnetworkd 在运行。
//
// daemon 与 GUI 是两个进程，这是刻意的设计：真正该常驻的是代理通道，
// 关掉窗口不该断掉别人正在用的连接（见 DESIGN.md §4.1）。
// 但"两个进程"不该变成"用户要先敲命令行"——所以 GUI 负责把它拉起来，
// 默认退出时**不**杀掉它。
//
// 想连代理一起停的，走托盘菜单里那一项 —— 见 stopDaemon。

// daemonRunning 通过能否连上控制面 socket 判断 daemon 是否在运行。
func daemonRunning(sock string) bool {
	c, err := net.DialTimeout("unix", sock, 800*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// findDaemon 定位 cnetworkd 可执行文件。
//
// 优先找 GUI 自己所在的目录 —— 两个文件通常一起分发，
// 这样用户把整个文件夹放哪都能用，不必配置 PATH。
func findDaemon() (string, error) {
	name := daemonExeName()

	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	// 开发时 GUI 在 gui/ 下、daemon 在 bin/ 下，顺带照顾一下
	if wd, err := os.Getwd(); err == nil {
		for _, rel := range []string{name, filepath.Join("bin", name), filepath.Join("..", "bin", name)} {
			cand := filepath.Join(wd, rel)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand, nil
			}
		}
	}
	if p, err := lookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("找不到 %s，请把它与本程序放在同一目录", name)
}

// stopDaemon 请求 daemon 优雅退出，并等待它真正结束。
//
// 走控制面的 /v1/shutdown 而不是直接杀进程，是因为 daemon 退出前
// 要把流量统计落盘。强杀会丢掉最后一个采样周期的数据 ——
// 这个坑在开发阶段踩过一次，表现是 traffic.json 始终少最后一段。
// Windows 上更没有别的选择：那边收不到 SIGTERM。
//
// daemon 本来就没在运行时直接返回 nil —— 目标是"它停了"，
// 本来就没起来也算达成，不该报错吓人。
func stopDaemon(sock string) error {
	if !daemonRunning(sock) {
		return nil
	}

	client := daemonClient(sock)

	// Unix socket 没有真实主机名，给个合法占位值即可。
	req, err := http.NewRequest(http.MethodPost, "http://cnetworkd/v1/shutdown", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("请求停止失败: %w", err)
	}
	defer resp.Body.Close()

	// 404 几乎总是同一个原因：正在跑的 daemon 是旧版本，没有这个端点。
	// 换了 exe 但没结束旧进程时就会这样 —— GUI 发现控制面能连上就不会
	// 再启动新的，内存里那个仍是旧的。直接把排查步骤写进提示，
	// 否则用户只看到一个 404 无从下手。
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("正在运行的 cnetworkd 是旧版本，不支持从界面停止。\n\n" +
			"换过程序文件后旧进程仍在内存里运行。请：\n" +
			"1. 在任务管理器结束 cnetworkd.exe\n" +
			"2. 重新打开本程序（会自动拉起新版 daemon）")
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("daemon 拒绝停止请求（HTTP %d）: %s",
			resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// 200 只表示请求被受理，进程还在收尾。等它真正退出，
	// 否则 GUI 先关了、daemon 还活着，用户以为没生效又去开任务管理器。
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if !daemonRunning(sock) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("已请求停止，但 daemon 在 8 秒内仍未退出")
}

// ensureDaemon 确保 daemon 在运行，必要时启动它并等待就绪。
func ensureDaemon(sock string) error {
	if daemonRunning(sock) {
		return nil
	}

	bin, err := findDaemon()
	if err != nil {
		return err
	}
	if err := startDaemon(bin, sock); err != nil {
		return fmt.Errorf("启动 %s 失败: %w", filepath.Base(bin), err)
	}

	// 等待控制面就绪。首次启动要读配置、建通道、可能还要建路由表，
	// 给足时间但不能无限等，否则界面会卡在空白。
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for {
		if daemonRunning(sock) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("已启动 %s，但控制面在 8 秒内未就绪；"+
				"可手动运行它查看错误输出", filepath.Base(bin))
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// daemonClient 返回一个走 Unix socket 的 HTTP 客户端。
//
// WebView 里的 fetch 连不了 Unix socket，Go 侧访问控制面都要经过它。
func daemonClient(sock string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", sock)
			},
		},
		Timeout: 5 * time.Second,
	}
}

// daemonGet 向控制面发一个 GET 请求。调用方负责关闭 Body。
func daemonGet(sock, path string) (*http.Response, error) {
	resp, err := daemonClient(sock).Get("http://cnetworkd" + path)
	if err != nil {
		return nil, fmt.Errorf("控制面无响应: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("控制面返回 HTTP %d（daemon 可能是旧版本）", resp.StatusCode)
	}
	return resp, nil
}
