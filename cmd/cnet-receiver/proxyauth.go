package main

// 本文件实现转发端口的「代为认证」模式：receiver.json 的 forward 里填了 username / password 时，
// 本机程序连 127.0.0.1:29991 不用带账号密码，由接收端替它向 cnetwork 认证。
//
// cnetwork 的通道端口同时支持 HTTP 代理和 SOCKS5（按第一个字节区分：SOCKS5 以 0x05 开头，
// HTTP 请求行以字母开头），这里用同样的办法判断本机程序说的是哪种协议：
//
//   - SOCKS5：接收端分别和两边握手。对 cnetwork 用用户名密码认证（RFC 1929）；
//     对本机程序回答「不需要认证」（程序如果只提供用户名密码方式，也接受，账号内容不检查）。
//     握手完成后，后面的 CONNECT / UDP ASSOCIATE 请求原样转发，和纯转发模式一样。
//   - HTTP：逐个读取本机程序的请求，补上 Proxy-Authorization 头再发给 cnetwork，
//     再把 cnetwork 的响应原样写回。CONNECT 请求成功后，连接变成隧道，之后原样双向转发。
//     同一条连接上的多个请求（keep-alive）每个都补头，因为 cnetwork 对每个请求都检查认证。
//
// 为什么不对 HTTP 只改第一个请求再原样转发：keep-alive 连接上的第二个请求就没有认证头了，
// cnetwork 会回 407，程序的连接池复用连接时会随机失败。逐个请求处理虽然多写几行，但行为确定。

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// SOCKS5 协议里用到的常量（RFC 1928 / RFC 1929）。
const (
	socksVersion5        = 0x05 // SOCKS 协议版本
	socksMethodNone      = 0x00 // 认证方式：不需要认证
	socksMethodUserPass  = 0x02 // 认证方式：用户名密码
	socksMethodNoAccept  = 0xFF // 认证方式：没有可接受的方式
	socksUserPassVersion = 0x01 // 用户名密码子协商的版本号
	socksUserPassOK      = 0x00 // 用户名密码认证成功
	socksUserPassFail    = 0x01 // 用户名密码认证失败（任何非 0 都算失败，回复时用 1）
)

// handshakeTimeout 是认证握手阶段的超时：本机程序或 cnetwork 在这段时间内没把握手做完就放弃这条连接，
// 避免半截连接一直占着。握手完成后清除超时，隧道里的数据不受限制。
const handshakeTimeout = 30 * time.Second

// authResult 是代为认证的结果。
type authResult struct {
	// splice 为 true 时，调用方继续把 clientSrc ↔ upstreamSrc 原样双向转发（SOCKS5 握手完、CONNECT 隧道建立后）；
	// 为 false 时连接已经处理完（普通 HTTP 请求全部处理完毕或出错），调用方直接关闭。
	splice bool
	// clientSrc / upstreamSrc 是继续转发时读数据的来源。
	// 握手时用了带缓冲的读取，缓冲里可能已经有对方提前发来的数据，所以必须从缓冲读取器继续读，
	// 不能直接读原始连接，否则这部分数据会丢。
	clientSrc   io.Reader
	upstreamSrc io.Reader
}

// authenticate 在本机程序（client）和 cnetwork（upstream）之间完成代为认证。
//
// 参数 username / password 是 cnetwork 通道的代理账号（已经过配置校验：非空、不超过 255 字节、无控制字符）。
// 返回 authResult 说明之后怎么处理；返回错误时调用方关闭连接即可（错误只用于日志）。
// 本机程序直接断开（比如只连了一下就关）返回 io.EOF，调用方不必记日志。
func authenticate(client, upstream net.Conn, username, password string) (authResult, error) {
	clientReader := bufio.NewReader(client)
	upstreamReader := bufio.NewReader(upstream)

	// 看第一个字节判断协议，不消耗它（Peek 不移动读取位置）。
	_ = client.SetReadDeadline(time.Now().Add(handshakeTimeout))
	first, err := clientReader.Peek(1)
	if err != nil {
		return authResult{}, io.EOF
	}
	if first[0] == socksVersion5 {
		if err := socksHandshake(client, clientReader, upstream, upstreamReader, username, password); err != nil {
			return authResult{}, err
		}
		// 握手完成，清掉超时，之后的隧道数据不限时。
		_ = client.SetDeadline(time.Time{})
		_ = upstream.SetDeadline(time.Time{})
		return authResult{splice: true, clientSrc: clientReader, upstreamSrc: upstreamReader}, nil
	}
	// 不是 SOCKS5 就按 HTTP 处理。HTTP 请求之间可能空闲很久（keep-alive），所以先清掉超时。
	_ = client.SetReadDeadline(time.Time{})
	return httpProxyWithAuth(client, clientReader, upstream, upstreamReader, username, password)
}

// socksHandshake 完成 SOCKS5 两边的认证握手。
//
// 顺序：先读本机程序的问候，再和 cnetwork 完成用户名密码认证，最后才回答本机程序。
// 这样 cnetwork 拒绝账号时，可以明确告诉本机程序「没有可接受的认证方式」，程序会报认证失败，
// 而不是先告诉它成功、再莫名其妙断开。
func socksHandshake(client net.Conn, clientReader *bufio.Reader, upstream net.Conn, upstreamReader *bufio.Reader, username, password string) error {
	// ── 1. 读本机程序的问候：版本(1) 方式数量(1) 方式列表(n) ──
	head := make([]byte, 2)
	if _, err := io.ReadFull(clientReader, head); err != nil {
		return fmt.Errorf("读取本机程序的 SOCKS5 问候失败: %w", err)
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(clientReader, methods); err != nil {
		return fmt.Errorf("读取本机程序的 SOCKS5 认证方式失败: %w", err)
	}
	offersNone := false
	offersUserPass := false
	for _, m := range methods {
		if m == socksMethodNone {
			offersNone = true
		}
		if m == socksMethodUserPass {
			offersUserPass = true
		}
	}
	if !offersNone && !offersUserPass {
		_, _ = client.Write([]byte{socksVersion5, socksMethodNoAccept})
		return errors.New("本机程序的 SOCKS5 既不支持无认证也不支持用户名密码")
	}

	// ── 2. 和 cnetwork 认证 ──
	if err := socksLoginUpstream(upstream, upstreamReader, username, password); err != nil {
		_, _ = client.Write([]byte{socksVersion5, socksMethodNoAccept})
		return err
	}

	// ── 3. 回答本机程序 ──
	// 优先选「不需要认证」；程序只提供用户名密码方式时（有的程序配置里写了账号就只报这一种），
	// 选用户名密码，读掉它发来的账号但不检查 —— 真正的认证已经在第 2 步由接收端做完了。
	if offersNone {
		_, err := client.Write([]byte{socksVersion5, socksMethodNone})
		return err
	}
	if _, err := client.Write([]byte{socksVersion5, socksMethodUserPass}); err != nil {
		return err
	}
	// 子协商：版本(1) 用户名长度(1) 用户名 密码长度(1) 密码
	sub := make([]byte, 2)
	if _, err := io.ReadFull(clientReader, sub); err != nil {
		return fmt.Errorf("读取本机程序的 SOCKS5 账号失败: %w", err)
	}
	if _, err := io.CopyN(io.Discard, clientReader, int64(sub[1])); err != nil {
		return fmt.Errorf("读取本机程序的 SOCKS5 用户名失败: %w", err)
	}
	plen := make([]byte, 1)
	if _, err := io.ReadFull(clientReader, plen); err != nil {
		return fmt.Errorf("读取本机程序的 SOCKS5 密码失败: %w", err)
	}
	if _, err := io.CopyN(io.Discard, clientReader, int64(plen[0])); err != nil {
		return fmt.Errorf("读取本机程序的 SOCKS5 密码失败: %w", err)
	}
	_, err := client.Write([]byte{socksUserPassVersion, socksUserPassOK})
	return err
}

// socksLoginUpstream 以 SOCKS5 用户名密码方式登录 cnetwork。
// cnetwork 没开认证（回答「不需要认证」）时也算成功。
func socksLoginUpstream(upstream net.Conn, upstreamReader *bufio.Reader, username, password string) error {
	_ = upstream.SetDeadline(time.Now().Add(handshakeTimeout))
	// 问候：只提供用户名密码一种方式。
	if _, err := upstream.Write([]byte{socksVersion5, 1, socksMethodUserPass}); err != nil {
		return fmt.Errorf("向 cnetwork 发送 SOCKS5 问候失败: %w", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(upstreamReader, reply); err != nil {
		return fmt.Errorf("读取 cnetwork 的 SOCKS5 回答失败: %w", err)
	}
	if reply[0] != socksVersion5 {
		return fmt.Errorf("cnetwork 的 SOCKS5 回答版本不对（0x%02x）", reply[0])
	}
	if reply[1] == socksMethodNone {
		return nil
	}
	if reply[1] != socksMethodUserPass {
		return fmt.Errorf("cnetwork 不接受用户名密码认证（选择了 0x%02x）", reply[1])
	}
	// 子协商：版本(1) 用户名长度(1) 用户名 密码长度(1) 密码。长度已由配置校验保证不超过 255。
	msg := make([]byte, 0, 3+len(username)+len(password))
	msg = append(msg, socksUserPassVersion, byte(len(username)))
	msg = append(msg, username...)
	msg = append(msg, byte(len(password)))
	msg = append(msg, password...)
	if _, err := upstream.Write(msg); err != nil {
		return fmt.Errorf("向 cnetwork 发送 SOCKS5 账号失败: %w", err)
	}
	if _, err := io.ReadFull(upstreamReader, reply); err != nil {
		return fmt.Errorf("读取 cnetwork 的 SOCKS5 认证结果失败: %w", err)
	}
	if reply[1] != socksUserPassOK {
		return errors.New("cnetwork 拒绝了 SOCKS5 用户名密码，请检查 receiver.json 里 forward 的 username / password")
	}
	return nil
}

// httpProxyWithAuth 逐个处理本机程序的 HTTP 代理请求：补认证头 → 发给 cnetwork → 把响应写回。
//
// 遇到 CONNECT 且 cnetwork 回答 2xx 时，返回 splice=true，调用方把连接当隧道原样转发；
// 其他情况处理到连接结束（任一方关闭、或响应要求关闭连接）后返回 splice=false。
func httpProxyWithAuth(client net.Conn, clientReader *bufio.Reader, upstream net.Conn, upstreamReader *bufio.Reader, username, password string) (authResult, error) {
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
	for {
		req, err := http.ReadRequest(clientReader)
		if err != nil {
			// 本机程序关闭连接（keep-alive 结束）是正常情况。
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
				return authResult{}, io.EOF
			}
			return authResult{}, fmt.Errorf("读取本机程序的 HTTP 代理请求失败: %w", err)
		}
		// 用接收端的账号替换掉程序可能自带的认证头。
		req.Header.Set("Proxy-Authorization", authHeader)
		// Go 写请求时，没有 User-Agent 头会自动补一个「Go-http-client/1.1」。
		// 程序本来没发 User-Agent 就保持不发：设成空值，Go 会跳过不写。
		if _, ok := req.Header["User-Agent"]; !ok {
			req.Header["User-Agent"] = []string{""}
		}

		if req.Method == http.MethodConnect {
			return httpConnectWithAuth(client, clientReader, upstream, upstreamReader, req)
		}

		// 普通 HTTP 请求：用代理格式（完整 URL）发给 cnetwork，请求体随之一起转发。
		if err := req.WriteProxy(upstream); err != nil {
			return authResult{}, fmt.Errorf("向 cnetwork 转发 HTTP 请求失败: %w", err)
		}
		if req.Body != nil {
			_ = req.Body.Close()
		}
		// 读响应。1xx（如 100 Continue）是中间响应，写回后继续读最终响应；101 协议升级除外。
		var resp *http.Response
		for {
			resp, err = http.ReadResponse(upstreamReader, req)
			if err != nil {
				return authResult{}, fmt.Errorf("读取 cnetwork 的 HTTP 响应失败: %w", err)
			}
			if resp.StatusCode >= 100 && resp.StatusCode < 200 && resp.StatusCode != http.StatusSwitchingProtocols {
				if err := resp.Write(client); err != nil {
					return authResult{}, err
				}
				continue
			}
			break
		}
		// 101 协议升级（如经 HTTP 代理的 WebSocket）：写回响应后，连接变成原样双向转发。
		if resp.StatusCode == http.StatusSwitchingProtocols {
			if err := resp.Write(client); err != nil {
				return authResult{}, err
			}
			return authResult{splice: true, clientSrc: clientReader, upstreamSrc: upstreamReader}, nil
		}
		// 写回响应（含响应体）。长度未知的响应体 Go 会写到 cnetwork 关闭为止，并标记连接需要关闭。
		writeErr := resp.Write(client)
		_ = resp.Body.Close()
		if writeErr != nil {
			return authResult{}, writeErr
		}
		// 任一方要求关闭连接，或响应长度未知（读到 cnetwork 关闭才结束），就不再复用这条连接。
		if req.Close || resp.Close {
			return authResult{}, nil
		}
	}
}

// httpConnectWithAuth 处理 CONNECT 请求（HTTPS 等走隧道的流量）。
func httpConnectWithAuth(client net.Conn, clientReader *bufio.Reader, upstream net.Conn, upstreamReader *bufio.Reader, req *http.Request) (authResult, error) {
	_ = upstream.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := req.Write(upstream); err != nil {
		return authResult{}, fmt.Errorf("向 cnetwork 转发 CONNECT 请求失败: %w", err)
	}
	resp, err := http.ReadResponse(upstreamReader, req)
	if err != nil {
		return authResult{}, fmt.Errorf("读取 cnetwork 的 CONNECT 响应失败: %w", err)
	}
	_ = upstream.SetDeadline(time.Time{})
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// 失败（如 407 账号不对、502 连不上目标）：把 cnetwork 的响应原样写回给程序，然后关闭。
		_ = resp.Write(client)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusProxyAuthRequired {
			return authResult{}, errors.New("cnetwork 拒绝了代理账号（407），请检查 receiver.json 里 forward 的 username / password")
		}
		return authResult{}, nil
	}
	// 成功：只写状态行和空行，不用 resp.Write —— 隧道响应没有响应体，
	// resp.Write 可能按「长度未知」去读响应体，把隧道里后续的数据吞掉。
	if _, err := fmt.Fprintf(client, "HTTP/1.1 %s\r\n\r\n", resp.Status); err != nil {
		return authResult{}, err
	}
	return authResult{splice: true, clientSrc: clientReader, upstreamSrc: upstreamReader}, nil
}
