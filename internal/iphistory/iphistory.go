// Package iphistory 在工作机本地记录「家庭宽带公网入口 IP」的变更历史。
//
// 背景：公网 IP 由运营商动态分配，多久变一次没有任何地方能查（路由器的
// DDNS 面板、云服务商的域名解析面板都只显示当前值）。这里把每一次观察到的变化
// 追加记录下来，界面据此显示变更日志和每个 IP 持续了多久。
//
// 数据来源是动态 IP 上报（addressreport）：上报服务器返回的 IP 就是
// 家庭宽带的出口 IP。本包只负责记录与持久化，不做任何网络请求。
package iphistory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// FileName 是历史文件在数据目录下的文件名。
const FileName = "public-ip-history.json"

// MaxEntries 是保留的最大条数。
//
// 动态 IP 一般几天到几周变一次，1000 条足够覆盖多年；
// 设上限是为了防止异常情况（比如 IP 来回跳）让文件无限增长。
// 超出时丢弃最旧的记录。
const MaxEntries = 1000

// Entry 是一次 IP 变更记录。
type Entry struct {
	// IP 是变更后的新公网 IP。
	IP string `json:"ip"`
	// At 是这个 IP 开始生效的时间（UTC）。
	// 优先取上报服务器记录的变更时间，拿不到时用本机观察到的时间。
	At time.Time `json:"at"`
}

// Store 是带持久化的 IP 变更历史。并发安全。
type Store struct {
	mu      sync.Mutex
	path    string
	entries []Entry
}

// Open 读取历史文件并返回 Store。
//
// 参数 path 是历史文件的完整路径。
// 文件不存在时返回空历史，不算错误（首次运行就是这种情况）。
// 文件损坏时同样返回一个可用的空 Store，同时返回错误供调用方记日志 ——
// 历史记录是辅助功能，不能因为它坏了就让 daemon 起不来。
// 损坏的旧文件会在下一次成功写入时被覆盖。
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("读取公网 IP 历史 %s: %w", path, err)
	}
	var saved []Entry
	if err := json.Unmarshal(data, &saved); err != nil {
		return s, fmt.Errorf("公网 IP 历史文件格式错误，已忽略旧记录: %w", err)
	}
	// 只保留最新的 MaxEntries 条，防止手工编辑过的超大文件撑爆内存。
	if len(saved) > MaxEntries {
		saved = saved[len(saved)-MaxEntries:]
	}
	s.entries = saved
	return s, nil
}

// Record 记录一次观察到的公网 IP。
//
// 参数 ip 是当前公网 IP；at 是该 IP 的生效时间，零值时用当前时间。
// 返回值 changed 表示是否新增了记录：IP 与最近一条相同时什么都不做
// （上报每 5 秒一次，绝大多数调用都是这种情况）。
// 返回的 error 只表示落盘失败；此时内存里已经有了新记录，界面照样能看到，
// 下一次变更成功写盘时会把它一起写进去。
func (s *Store) Record(ip string, at time.Time) (changed bool, err error) {
	if ip == "" {
		return false, nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if n := len(s.entries); n > 0 && s.entries[n-1].IP == ip {
		return false, nil
	}
	s.entries = append(s.entries, Entry{IP: ip, At: at.UTC()})
	if len(s.entries) > MaxEntries {
		s.entries = s.entries[len(s.entries)-MaxEntries:]
	}
	return true, s.saveLocked()
}

// List 返回全部记录的副本，按时间从旧到新排列。
func (s *Store) List() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, len(s.entries))
	copy(out, s.entries)
	return out
}

// saveLocked 原子写回历史文件：先写临时文件再改名，
// 写到一半断电也只会留下旧文件，不会留下半截 JSON。
// 调用方必须持有 s.mu。
func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(s.entries, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("创建数据目录: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("写入公网 IP 历史: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("提交公网 IP 历史: %w", err)
	}
	return nil
}
