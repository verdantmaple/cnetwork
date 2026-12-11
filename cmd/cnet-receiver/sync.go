package main

// 本文件实现地址同步：订阅地址服务器的 events（SSE），拿到 cnetwork 当前公网入口，
// 地址变化时依次：更新转发目标、写地址文件、执行 onChange 命令。
//
// 失败策略与常见的 Clash 节点同步脚本一致：
//   - 服务器连不上、cnetwork 离线：保留最后一个地址，不清空、不切走；
//   - 收到不合法的地址（不是公网 IPv4、端口不对、入口不符）：丢弃并断开重连，不用可疑数据。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"cnetwork/internal/hubclient"
)

// snapshot 是服务器推送的地址快照（与 addresshub.Snapshot 的 JSON 格式一致）。
type snapshot struct {
	Endpoint  string    `json:"endpoint"`
	IP        string    `json:"ip"`
	Port      int       `json:"port"`
	Version   uint64    `json:"version"`
	UpdatedAt time.Time `json:"updatedAt"`
	Online    bool      `json:"online"`
}

// State 是写进地址文件（stateFile）的内容，也是给其他程序读的格式。
type State struct {
	// IP / Port 是 cnetwork 当前公网入口。
	IP   string `json:"ip"`
	Port int    `json:"port"`
	// Address 是 IP:端口，方便直接使用。
	Address string `json:"address"`
	// Version 是地址版本号，每次地址变化加一；读的一方可以用它判断是否变了。
	Version uint64 `json:"version"`
	// Online 表示 cnetwork 此刻是否在线（最近 30 秒内向服务器上报过）。
	// 离线时 IP 仍是最后一次的地址。
	Online bool `json:"online"`
	// UpdatedAt 是服务器记录的「这个 IP 开始生效」的时间（北京时间）。
	UpdatedAt string `json:"updatedAt,omitempty"`
	// WrittenAt 是接收端写这个文件的时间（北京时间）。
	WrittenAt string `json:"writtenAt"`
}

// beijing 是北京时间时区。程序内嵌了时区数据（main.go 导入 time/tzdata），不依赖服务器的系统时区。
var beijing = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		// 内嵌了时区数据，正常不会走到这里；万一走到，用固定 +08:00。
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

// formatBeijing 把时间格式化成带 +08:00 的 RFC3339 文字。零值返回空字符串。
func formatBeijing(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(beijing).Format(time.RFC3339)
}

// validate 检查快照能不能用。
//
// 返回：
//   - usable=true：在线且地址合法，可以切换过去；
//   - usable=false, err=nil：cnetwork 离线或还没有地址，应保留最后一个地址；
//   - err!=nil：数据不合法（入口不符、不是公网 IPv4、端口或版本不对），整份丢弃并重连。
func validate(s snapshot, cfg Config) (bool, error) {
	if s.Endpoint != cfg.Endpoint {
		return false, fmt.Errorf("入口不符：期望 %s，收到 %s", cfg.Endpoint, s.Endpoint)
	}
	if !s.Online || s.IP == "" {
		return false, nil
	}
	ip, err := netip.ParseAddr(s.IP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false, fmt.Errorf("收到的地址不是公网 IPv4: %q", s.IP)
	}
	if s.Port != cfg.ProxyPort {
		return false, fmt.Errorf("收到的端口 %d 与配置的 proxyPort %d 不一致", s.Port, cfg.ProxyPort)
	}
	if s.Version < 1 {
		return false, fmt.Errorf("收到的版本号无效")
	}
	return true, nil
}

// Syncer 是地址同步状态机。
type Syncer struct {
	cfg     Config
	forward *Forwarder // 可以为 nil（没启用转发端口）

	// 以下字段只在 Run 所在的协程里读写，不需要锁。
	current   State // 最后一个可用地址（从文件恢复或服务器推送）
	connected bool
	lastError string

	// hook 相关：同一时刻只跑一个 onChange 命令；跑的过程中地址又变了，跑完再用最新地址跑一次。
	hookMu      sync.Mutex
	hookRunning bool
	hookPending *State
}

// NewSyncer 创建同步器，并从地址文件恢复上次的地址（文件不存在或损坏时从空开始）。
// 恢复出的地址会立即设为转发目标：接收端重启后，地址服务器连不上时转发端口仍然可用。
func NewSyncer(cfg Config, forward *Forwarder) *Syncer {
	s := &Syncer{cfg: cfg, forward: forward}
	data, err := os.ReadFile(cfg.StateFile)
	if err == nil {
		var st State
		if json.Unmarshal(data, &st) == nil && st.IP != "" && st.Port > 0 {
			s.current = st
			log.Printf("已从地址文件恢复上次的地址 %s（版本 %d）", st.Address, st.Version)
			if forward != nil {
				forward.SetTarget(st.Address)
			}
		}
	}
	return s
}

// apply 处理一份快照。地址变化时切换转发目标、写文件、执行 onChange；只是在线状态变化时只写文件。
func (s *Syncer) apply(snap snapshot) error {
	usable, err := validate(snap, s.cfg)
	if err != nil {
		return err
	}
	if !usable {
		// cnetwork 离线：保留最后一个地址，只把在线状态写进文件。
		if s.current.IP != "" && s.current.Online {
			log.Printf("cnetwork 已离线（地址服务器超过 30 秒没收到它的上报），保留最后的地址 %s", s.current.Address)
			s.current.Online = false
			s.writeState()
		}
		return nil
	}
	address := net.JoinHostPort(snap.IP, strconv.Itoa(snap.Port))
	addressChanged := address != s.current.Address
	onlineChanged := !s.current.Online
	if !addressChanged && !onlineChanged {
		return nil // 心跳，什么都没变。
	}
	previous := s.current.Address
	s.current = State{IP: snap.IP, Port: snap.Port, Address: address, Version: snap.Version, Online: true, UpdatedAt: formatBeijing(snap.UpdatedAt)}
	if addressChanged {
		closed := 0
		if s.forward != nil {
			closed = s.forward.SetTarget(address)
		}
		if previous == "" {
			log.Printf("cnetwork 当前地址 %s（版本 %d）", address, snap.Version)
		} else {
			log.Printf("cnetwork 地址变化：%s → %s（版本 %d，关闭了 %d 条连在旧地址上的转发连接）", previous, address, snap.Version, closed)
		}
	} else {
		log.Printf("cnetwork 已恢复在线，地址 %s", address)
	}
	s.writeState()
	if addressChanged {
		s.runHook(s.current)
	}
	return nil
}

// writeState 原子写地址文件。写失败只记日志：转发端口不依赖这个文件。
func (s *Syncer) writeState() {
	st := s.current
	st.WrittenAt = formatBeijing(time.Now())
	data, _ := json.MarshalIndent(st, "", "  ")
	data = append(data, '\n')
	if err := writeFileAtomic(s.cfg.StateFile, data); err != nil {
		log.Printf("写地址文件 %s 失败: %v", s.cfg.StateFile, err)
	}
}

// runHook 在后台执行 onChange 命令（没配置时什么都不做）。
//
// 同一时刻只跑一个：上一个还没跑完时地址又变了，就记下最新地址，等它跑完再跑一次，
// 中间的地址直接跳过（命令关心的只是最新地址）。每次最多跑 60 秒，超时强制结束。
func (s *Syncer) runHook(st State) {
	if len(s.cfg.OnChange) == 0 {
		return
	}
	s.hookMu.Lock()
	if s.hookRunning {
		s.hookPending = &st
		s.hookMu.Unlock()
		return
	}
	s.hookRunning = true
	s.hookMu.Unlock()
	go func() {
		next := &st
		for next != nil {
			s.execHook(*next)
			s.hookMu.Lock()
			next = s.hookPending
			s.hookPending = nil
			if next == nil {
				s.hookRunning = false
			}
			s.hookMu.Unlock()
		}
	}()
}

// execHook 执行一次 onChange 命令，新地址通过环境变量传入。命令的输出写进日志（最多 2KB）。
func (s *Syncer) execHook(st State) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.cfg.OnChange[0], s.cfg.OnChange[1:]...)
	cmd.Env = append(os.Environ(),
		"CNET_IP="+st.IP,
		"CNET_PORT="+strconv.Itoa(st.Port),
		"CNET_ADDRESS="+st.Address,
		"CNET_VERSION="+strconv.FormatUint(st.Version, 10),
		"CNET_ONLINE="+strconv.FormatBool(st.Online),
	)
	out, err := cmd.CombinedOutput()
	if len(out) > 2048 {
		out = out[:2048]
	}
	if err != nil {
		log.Printf("onChange 命令执行失败（地址 %s）: %v；输出: %s", st.Address, err, out)
		return
	}
	log.Printf("onChange 命令执行完成（地址 %s）", st.Address)
}

// setConnection 更新连接状态，同一错误只记一次日志。
func (s *Syncer) setConnection(connected bool, errMsg string) {
	if errMsg != "" && errMsg != s.lastError {
		log.Printf("订阅地址失败（保留最后的地址，3 秒后重连）: %s", errMsg)
	}
	if connected && !s.connected {
		log.Print("已连上地址服务器")
	}
	s.connected = connected
	s.lastError = errMsg
}

// Run 订阅地址直到 ctx 取消；断开后每 3 秒重连。
// 失败：证书无效时立即返回错误（重试没意义）。
func (s *Syncer) Run(ctx context.Context) error {
	client, err := hubclient.NewClient(s.cfg.CertificateFile, 0)
	if err != nil {
		return err
	}
	url := hubclient.EndpointURL(s.cfg.Server, s.cfg.Endpoint, "/events")
	for {
		err := hubclient.Stream(ctx, client, url, s.cfg.ReadToken, func(event string, data []byte) error {
			if event != "snapshot" {
				return nil
			}
			var snap snapshot
			if err := json.Unmarshal(data, &snap); err != nil {
				return fmt.Errorf("地址快照格式错误: %w", err)
			}
			if err := s.apply(snap); err != nil {
				return err
			}
			s.setConnection(true, "")
			return nil
		})
		if ctx.Err() != nil {
			return nil
		}
		msg := err.Error()
		var httpErr *hubclient.HTTPError
		if errors.As(err, &httpErr) && httpErr.Status == http.StatusUnauthorized {
			msg = "地址服务器拒绝了 readToken（填错了，或服务器换过密钥）"
		}
		s.setConnection(false, msg)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(3 * time.Second):
		}
	}
}

// writeFileAtomic 先写同目录临时文件再改名替换，读的一方永远读不到写了一半的内容。
// 文件权限 0644：地址文件需要给其他程序读，里面没有密钥。
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".current-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
