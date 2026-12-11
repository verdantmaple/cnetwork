package proxy

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"time"
)

// SOCKS5 协议常量，见 RFC 1928 / RFC 1929。
const (
	socks5Version = 0x05

	authNone         = 0x00
	authUserPass     = 0x02
	authNoAcceptable = 0xff

	authUserPassVersion = 0x01
	authStatusSuccess   = 0x00
	authStatusFailure   = 0x01

	cmdConnect      = 0x01
	cmdUDPAssociate = 0x03

	atypIPv4   = 0x01
	atypDomain = 0x03
	atypIPv6   = 0x04

	repSuccess         = 0x00
	repGeneralFailure  = 0x01
	repNetworkUnreach  = 0x03
	repHostUnreach     = 0x04
	repConnRefused     = 0x05
	repCmdNotSupported = 0x07
	repAtypNotSupport  = 0x08
)

// handleSOCKS5 处理一个 SOCKS5 连接。
//
// 实现 CONNECT 和 UDP ASSOCIATE 两个命令。
//
// BIND 不实现：它要求服务端反向监听等待目标回连，只有 FTP 主动模式
// 这类古老协议在用，且没有客户端会向本工具发这个命令。
//
// UDP ASSOCIATE 是后加的（原先只有 CONNECT）。加它的原因很实际：
// HTTP 代理协议里没有 UDP 的位置，客户端（如 Clash）把本工具当
// http 节点用时，QUIC、游戏、语音这些 UDP 流量会被直接放弃。
// 要让 UDP 也从指定网卡出去，SOCKS5 的 UDP ASSOCIATE 是唯一通行的办法。
func (s *Server) handleSOCKS5(ctx context.Context, relay *udpRelay, conn net.Conn) {
	defer conn.Close()

	s.stats.Conns.Add(1)
	s.stats.ActiveConns.Add(1)
	defer s.stats.ActiveConns.Add(-1)

	if err := s.socks5Handshake(conn); err != nil {
		log.Printf("[%s] SOCKS5 握手失败: %v", s.ID, err)
		return
	}

	cmd, target, err := s.socks5ReadRequest(conn)
	if err != nil {
		log.Printf("[%s] SOCKS5 请求解析失败: %v", s.ID, err)
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	// UDP 关联走完全不同的一条路：这条 TCP 连接之后只用来维持关联，
	// 真正的数据在通道的同端口 UDP 监听器上收发。函数返回即代表关联结束。
	if cmd == cmdUDPAssociate {
		s.handleUDPAssociate(ctx, relay, conn, target)
		return
	}

	rec := s.monitor.begin("SOCKS5 TCP", conn.RemoteAddr().String(), target)
	defer s.monitor.finish(rec)
	upstream, err := s.Dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		s.stats.Errors.Add(1)
		rec.fail("目标连接失败")
		log.Printf("[%s] SOCKS5 连接 %s 失败: %v", s.ID, target, err)
		_ = socks5Reply(conn, replyCodeFor(err), nil)
		return
	}
	defer upstream.Close()

	if err := socks5Reply(conn, repSuccess, upstream.LocalAddr()); err != nil {
		return
	}
	rec.connected()
	s.tunnel(ctx, conn, upstream, rec)
}

// socks5Handshake 完成方法协商，必要时执行用户名密码认证。
func (s *Server) socks5Handshake(conn net.Conn) error {
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fmt.Errorf("读取版本: %w", err)
	}
	if head[0] != socks5Version {
		return fmt.Errorf("不支持的 SOCKS 版本: %d", head[0])
	}

	methods := make([]byte, head[1])
	if _, err := io.ReadFull(conn, methods); err != nil {
		return fmt.Errorf("读取认证方法: %w", err)
	}

	want := byte(authNone)
	if s.Username != "" {
		want = authUserPass
	}
	if !containsByte(methods, want) {
		_, _ = conn.Write([]byte{socks5Version, authNoAcceptable})
		if want == authUserPass {
			return errors.New("客户端不支持用户名密码认证，但本通道要求认证")
		}
		return errors.New("客户端未提供可接受的认证方法")
	}
	if _, err := conn.Write([]byte{socks5Version, want}); err != nil {
		return err
	}
	if want == authNone {
		return nil
	}
	return s.socks5Auth(conn)
}

// socks5Auth 执行 RFC 1929 用户名密码认证。
func (s *Server) socks5Auth(conn net.Conn) error {
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fmt.Errorf("读取认证头: %w", err)
	}
	if head[0] != authUserPassVersion {
		return fmt.Errorf("不支持的认证子协议版本: %d", head[0])
	}

	user := make([]byte, head[1])
	if _, err := io.ReadFull(conn, user); err != nil {
		return fmt.Errorf("读取用户名: %w", err)
	}
	plen := make([]byte, 1)
	if _, err := io.ReadFull(conn, plen); err != nil {
		return fmt.Errorf("读取密码长度: %w", err)
	}
	pass := make([]byte, plen[0])
	if _, err := io.ReadFull(conn, pass); err != nil {
		return fmt.Errorf("读取密码: %w", err)
	}

	uOK := subtle.ConstantTimeCompare(user, []byte(s.Username)) == 1
	pOK := subtle.ConstantTimeCompare(pass, []byte(s.Password)) == 1
	if !uOK || !pOK {
		_, _ = conn.Write([]byte{authUserPassVersion, authStatusFailure})
		return errors.New("认证失败")
	}
	_, err := conn.Write([]byte{authUserPassVersion, authStatusSuccess})
	return err
}

// socks5ReadRequest 解析请求，返回命令码和 "host:port" 形式的目标地址。
//
// 域名类型（ATYP=0x03）原样返回域名而不在这里解析 —— 解析必须交给
// Dialer，它才知道该用哪个 DNS、从哪张网卡查询。客户端自己先解析域名
// （socks5:// 而非 socks5h://）会绕过这套机制，拿到错误网卡视角的结果。
//
// 对 UDP ASSOCIATE 而言，请求里的地址字段是"客户端打算用哪个地址发 UDP"，
// 而不是目标地址。绝大多数客户端（含 Clash/mihomo）在这里填全零，
// 表示"还不确定，你先给我端口"。非零端口用于共享中继的会话匹配；
// 全零请求则在收到首个合法 UDP 数据报时锁定来源端点。
func (s *Server) socks5ReadRequest(conn net.Conn) (byte, string, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return 0, "", fmt.Errorf("读取请求头: %w", err)
	}
	if head[0] != socks5Version {
		return 0, "", fmt.Errorf("请求版本错误: %d", head[0])
	}
	cmd := head[1]
	if cmd != cmdConnect && cmd != cmdUDPAssociate {
		_ = socks5Reply(conn, repCmdNotSupported, nil)
		return 0, "", fmt.Errorf("仅支持 CONNECT 和 UDP ASSOCIATE，收到命令 %d", cmd)
	}

	var host string
	switch head[3] {
	case atypIPv4:
		b := make([]byte, 4)
		if _, err := io.ReadFull(conn, b); err != nil {
			return 0, "", err
		}
		host = net.IP(b).String()
	case atypIPv6:
		b := make([]byte, 16)
		if _, err := io.ReadFull(conn, b); err != nil {
			return 0, "", err
		}
		host = net.IP(b).String()
	case atypDomain:
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			return 0, "", err
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(conn, b); err != nil {
			return 0, "", err
		}
		host = string(b)
	default:
		_ = socks5Reply(conn, repAtypNotSupport, nil)
		return 0, "", fmt.Errorf("不支持的地址类型: %d", head[3])
	}

	pb := make([]byte, 2)
	if _, err := io.ReadFull(conn, pb); err != nil {
		return 0, "", err
	}
	port := binary.BigEndian.Uint16(pb)
	return cmd, net.JoinHostPort(host, strconv.Itoa(int(port))), nil
}

// socks5Reply 发送响应。bound 为空时回填全零地址。
//
// 对 CONNECT，客户端通常不关心 BND 字段，回全零也能用。
// 对 UDP ASSOCIATE 则完全不同：BND 字段是**客户端接下来要往哪里发 UDP**，
// 填错了的症状是 TCP 通、UDP 全丢，且两边都不报错 —— 必须填对。
// 所以这里额外支持 *net.UDPAddr。
func socks5Reply(conn net.Conn, code byte, bound net.Addr) error {
	resp := []byte{socks5Version, code, 0x00, atypIPv4, 0, 0, 0, 0, 0, 0}

	// 从 TCPAddr / UDPAddr 里取出 IP 和端口，两者字段名相同但类型不同，
	// Go 没有共同接口可用，只能分开取。
	var ip net.IP
	var port int
	switch a := bound.(type) {
	case *net.TCPAddr:
		ip, port = a.IP, a.Port
	case *net.UDPAddr:
		ip, port = a.IP, a.Port
	}

	if ip != nil {
		if v4 := ip.To4(); v4 != nil {
			resp = append([]byte{socks5Version, code, 0x00, atypIPv4}, v4...)
			resp = binary.BigEndian.AppendUint16(resp, uint16(port))
		} else if v6 := ip.To16(); v6 != nil {
			resp = append([]byte{socks5Version, code, 0x00, atypIPv6}, v6...)
			resp = binary.BigEndian.AppendUint16(resp, uint16(port))
		}
	}
	_, err := conn.Write(resp)
	return err
}

// replyCodeFor 把连接错误翻译成 SOCKS5 响应码，
// 让客户端能区分"网络不可达"和"连接被拒"。
func replyCodeFor(err error) byte {
	var oe *net.OpError
	if errors.As(err, &oe) {
		if se, ok := oe.Err.(interface{ Timeout() bool }); ok && se.Timeout() {
			return repHostUnreach
		}
	}
	msg := err.Error()
	switch {
	case containsAny(msg, "connection refused"):
		return repConnRefused
	case containsAny(msg, "network is unreachable", "无可用地址"):
		return repNetworkUnreach
	case containsAny(msg, "no route to host", "host is unreachable"):
		return repHostUnreach
	}
	return repGeneralFailure
}

func containsByte(bs []byte, b byte) bool {
	for _, v := range bs {
		if v == b {
			return true
		}
	}
	return false
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && len(s) >= len(sub) && indexOf(s, sub) >= 0 {
			return true
		}
	}
	return false
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
