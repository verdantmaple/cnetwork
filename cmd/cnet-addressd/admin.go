package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"cnetwork/internal/addresshub"
)

// adminRequest 通过本机 admin.sock 调用一次管理接口，返回接口的原始 JSON 响应体。
//
// 参数：
//   - method/path：管理接口的 HTTP 方法和路径，例如 POST /devices；
//   - payload：POST 请求体（会编码成 JSON）；GET 请求传 nil。
//
// 失败：连不上 socket（服务没运行或没有权限，需要 sudo）、接口返回非 200 时返回错误，
// 错误里带着接口给出的原因。
func adminRequest(cfg addresshub.Config, method, path string, payload map[string]string) ([]byte, error) {
	var body io.Reader
	if method == http.MethodPost {
		data, _ := json.Marshal(payload)
		body = bytes.NewReader(data)
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", cfg.AdminSocketPath())
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	req, err := http.NewRequest(method, "http://cnet-addressd"+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot connect to local admin socket; ensure cnet-addressd is running and use sudo: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("admin command failed (HTTP %d): %s", res.StatusCode, data)
	}
	return data, nil
}

// adminCommand 调用管理接口，并把返回的 JSON 格式化打印到标准输出。参数和失败行为同 adminRequest。
func adminCommand(cfg addresshub.Config, method, path string, payload map[string]string) error {
	data, err := adminRequest(cfg, method, path, payload)
	if err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, data, "", "  "); err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, pretty.String())
	return err
}
