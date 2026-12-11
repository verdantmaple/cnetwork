package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// 在系统文件管理器里打开某个路径。
//
// 这件事必须由 GUI 做而不是 daemon：daemon 可能作为服务在后台运行，
// 没有桌面会话，起出来的窗口没人看得见。
//
// **只允许打开 daemon 报告过的那几个位置。** 否则这个端点就成了
// 「任意路径打开器」—— 虽然它只监听回环且校验令牌，但没有理由
// 把权限开得比需要的大。

// revealTargets 向 daemon 查询它实际在用的文件位置。
//
// 每次都现查而不是启动时缓存一份：配置路径可能因为切换便携模式而改变，
// 缓存会让「打开目录」跳到旧位置。
func revealTargets(sock string) (map[string]string, error) {
	resp, err := daemonGet(sock, "/v1/paths")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var p struct {
		Config string `json:"config"`
		Data   string `json:"data"`
		Socket string `json:"socket"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		return nil, fmt.Errorf("解析路径信息: %w", err)
	}

	out := map[string]string{}
	// 配置和 socket 给的是文件路径，要打开的是它所在的目录。
	if p.Config != "" {
		out["config"] = p.Config
	}
	if p.Data != "" {
		out["data"] = p.Data
	}
	// GUI 自己的日志 daemon 不知道，这里补上 —— 排查界面问题时要看它。
	if guiLogPath != "" {
		out["log"] = guiLogPath
	}
	return out, nil
}

// handleReveal 处理 /app/reveal，在文件管理器里打开指定位置。
//
// 请求体 {"key":"config"}，key 取自 revealTargets 的键，
// 不接受直接传路径 —— 传路径就得做各种规范化和越权判断，
// 用固定的键名从源头上避免这个问题。
func handleReveal(w http.ResponseWriter, r *http.Request, sock string) {
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "请求体解析失败"})
		return
	}

	targets, err := revealTargets(sock)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	target, ok := targets[body.Key]
	if !ok || target == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "未知的位置: " + body.Key})
		return
	}

	if err := revealInFileManager(target); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": target})
}

// dirOf 返回要在文件管理器里打开的目录。
//
// 目标是文件时打开它所在的目录，是目录时就打开自己。
// 文件还不存在（比如配置尚未生成）也返回其父目录，总比什么都不打开好。
func dirOf(target string) string {
	if st, err := os.Stat(target); err == nil && st.IsDir() {
		return target
	}
	if strings.HasSuffix(target, string(os.PathSeparator)) {
		return filepath.Clean(target)
	}
	return filepath.Dir(target)
}
