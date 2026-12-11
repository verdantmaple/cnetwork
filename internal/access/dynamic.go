package access

// 本文件实现动态白名单的订阅：从地址服务器（cnet-addressd）的 allowlist/events 接口
// 接收完整名单，替换 Gate 的动态部分，并缓存到磁盘。
//
// 失败策略是「保留最后一份名单」（不放行、也不清空）：
//   - 地址服务器连不上：继续用内存里/磁盘缓存里的最后一份名单，每 3 秒重连；
//   - 收到格式不对的名单：丢弃这一份，断开重连，不用可疑数据；
//   - 启动时还没连上：先用磁盘缓存；连缓存都没有，就只有固定部分（本机、局域网、配置里的条目）生效。
// 任何情况下都不会因为「拿不到名单」而放行所有人。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"cnetwork/internal/hubclient"
)

// CacheFileName 是动态名单缓存文件名，放在 cnetworkd 的数据目录里。
const CacheFileName = "access-allowlist.json"

// maxDynamicEntries 是一份动态名单的条目上限，超过视为异常数据。
// 服务器端最多 256 条手动 + 64 台设备 × 8 个 IP = 768 条，这里留足余量。
const maxDynamicEntries = 2048

// retryDelay 是订阅断开后的重连间隔。
const retryDelay = 3 * time.Second

// DynamicConfig 是订阅动态名单所需的参数，来自程序旁的 address-report.json。
type DynamicConfig struct {
	// Server 是地址服务器，例如 https://11.22.44.134:58119。
	Server string
	// Endpoint 是地址入口名，一般为 home。
	Endpoint string
	// Token 是上报密钥：白名单接口只对 cnetwork 机器本身开放。
	Token string
	// CertFile 是服务器证书路径。
	CertFile string
	// CachePath 是本机缓存文件的完整路径。
	CachePath string
}

// message 是服务器推送的名单（与 addresshub.Allowlist 的 JSON 格式一致）。
// 这里单独定义而不引用 addresshub 包，避免 cnetworkd 依赖服务器端代码。
type message struct {
	Endpoint   string `json:"endpoint"`
	Version    uint64 `json:"version"`
	TTLSeconds int    `json:"ttlSeconds"`
	Entries    []struct {
		CIDR   string `json:"cidr"`
		Source string `json:"source"`
		Name   string `json:"name,omitempty"`
	} `json:"entries"`
}

// Status 是访问控制的运行状态，给控制面和界面显示。
type Status struct {
	// Enabled 表示是否启用了访问控制。
	Enabled bool `json:"enabled"`
	// Dynamic 表示是否订阅了地址服务器的动态名单。
	Dynamic bool `json:"dynamic"`
	// Connected 表示此刻与地址服务器的订阅连接是否正常。
	Connected bool `json:"connected"`
	// Version 是当前动态名单的版本号（来自服务器）。
	Version uint64 `json:"version,omitempty"`
	// StaticCount / DynamicCount 是固定部分、动态部分的条目数。
	StaticCount  int `json:"staticCount"`
	DynamicCount int `json:"dynamicCount"`
	// Entries 是当前动态名单（CIDR + 来源 + 名字），便于排查谁被放行了。
	Entries []string `json:"entries,omitempty"`
	// Items 是当前动态名单的结构化版本（给界面画表格用），按 CIDR 排序。
	Items []DynamicItem `json:"items,omitempty"`
	// RecentRejected 是最近被拒绝的来源 IP（最多 20 个，最近的在前），由控制面填。
	RecentRejected []Rejection `json:"recentRejected,omitempty"`
	// Rejected 是启动以来被拒绝的连接数。
	Rejected uint64 `json:"rejected"`
	// UpdatedAt 是最近一次动态名单内容变化的时间。
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
	// Error 是最近一次订阅失败的原因，连接正常后清空。
	Error string `json:"error,omitempty"`
}

// DynamicItem 是动态名单里的一条。
type DynamicItem struct {
	// CIDR 是放行的网段，单个 IP 为 /32。
	CIDR string `json:"cidr"`
	// Source 是来源：device（使用端上报）或 manual（地址服务器上手动加的）。
	// 同一网段同时来自多处时用逗号连接，例如 "device,manual"。
	Source string `json:"source"`
	// Name 是设备名或手动条目的备注，多处来源时用逗号连接。
	Name string `json:"name,omitempty"`
}

// Subscriber 负责订阅动态名单并更新 Gate。
type Subscriber struct {
	gate *Gate
	cfg  DynamicConfig

	mu sync.Mutex
	// status 中的 Connected、Version、Entries、UpdatedAt、Error 由订阅循环维护。
	status Status
	// signature 是当前名单内容的签名，用来判断是否真的变了。
	signature string
	// current 是当前名单的「CIDR（名字）」描述，用来在日志里列出新增和移除了哪些。
	current map[string]string
}

// NewSubscriber 创建订阅器。gate 不能为 nil。
func NewSubscriber(gate *Gate, cfg DynamicConfig) *Subscriber {
	return &Subscriber{gate: gate, cfg: cfg, status: Status{Enabled: true, Dynamic: true}, current: map[string]string{}}
}

// Status 返回运行状态的副本（含 Gate 的实时计数）。
func (s *Subscriber) Status() Status {
	s.mu.Lock()
	st := s.status
	st.Entries = append([]string(nil), s.status.Entries...)
	st.Items = append([]DynamicItem(nil), s.status.Items...)
	s.mu.Unlock()
	st.StaticCount = s.gate.StaticCount()
	st.DynamicCount = s.gate.DynamicCount()
	st.Rejected = s.gate.Rejected()
	return st
}

// parse 校验并转换一份名单。
//
// 返回：放行网段列表、内容签名、「CIDR -> 描述」映射。
// 失败：入口名不符、条目过多、有非法网段时返回错误（整份丢弃）。
func (s *Subscriber) parse(data []byte) (message, []netip.Prefix, string, map[string]string, error) {
	var msg message
	if err := json.Unmarshal(data, &msg); err != nil {
		return msg, nil, "", nil, fmt.Errorf("白名单格式错误: %w", err)
	}
	if msg.Endpoint != s.cfg.Endpoint {
		return msg, nil, "", nil, fmt.Errorf("白名单入口不符：期望 %s，收到 %s", s.cfg.Endpoint, msg.Endpoint)
	}
	if len(msg.Entries) > maxDynamicEntries {
		return msg, nil, "", nil, fmt.Errorf("白名单条目过多（%d）", len(msg.Entries))
	}
	prefixes := make([]netip.Prefix, 0, len(msg.Entries))
	described := map[string]string{}
	for _, e := range msg.Entries {
		p, err := ParseCIDR(e.CIDR)
		if err != nil {
			return msg, nil, "", nil, fmt.Errorf("白名单含非法条目: %w", err)
		}
		prefixes = append(prefixes, p)
		desc := e.Source
		if e.Name != "" {
			desc = e.Source + ":" + e.Name
		}
		// 同一网段可能同时来自手动和设备，描述拼在一起。
		if old, ok := described[p.String()]; ok {
			desc = old + "," + desc
		}
		described[p.String()] = desc
	}
	keys := make([]string, 0, len(described))
	for k := range described {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sig strings.Builder
	for _, k := range keys {
		sig.WriteString(k + "=" + described[k] + "\n")
	}
	return msg, prefixes, sig.String(), described, nil
}

// buildItems 把一份（已校验过的）名单转成界面用的条目：同一网段的多个来源合并成一条，按 CIDR 排序。
func buildItems(msg message) []DynamicItem {
	byCIDR := map[string]*DynamicItem{}
	var order []string
	for _, e := range msg.Entries {
		p, err := ParseCIDR(e.CIDR)
		if err != nil {
			continue // parse 已校验过，这里不会出现
		}
		key := p.String()
		it := byCIDR[key]
		if it == nil {
			it = &DynamicItem{CIDR: key, Source: e.Source, Name: e.Name}
			byCIDR[key] = it
			order = append(order, key)
			continue
		}
		it.Source += "," + e.Source
		if e.Name != "" {
			if it.Name != "" {
				it.Name += ","
			}
			it.Name += e.Name
		}
	}
	sort.Strings(order)
	items := make([]DynamicItem, 0, len(order))
	for _, k := range order {
		items = append(items, *byCIDR[k])
	}
	return items
}

// apply 把一份已校验的名单装进 Gate。内容没变时只更新版本号。
// fromCache 为 true 时表示来自磁盘缓存（启动时），不再写回缓存。
func (s *Subscriber) apply(data []byte, fromCache bool) error {
	msg, prefixes, sig, described, err := s.parse(data)
	if err != nil {
		return err
	}
	s.mu.Lock()
	changed := sig != s.signature
	s.status.Version = msg.Version
	var added, removed []string
	if changed {
		for k, v := range described {
			if _, ok := s.current[k]; !ok {
				added = append(added, k+"（"+v+"）")
			}
		}
		for k, v := range s.current {
			if _, ok := described[k]; !ok {
				removed = append(removed, k+"（"+v+"）")
			}
		}
		sort.Strings(added)
		sort.Strings(removed)
		s.signature = sig
		s.current = described
		s.status.UpdatedAt = time.Now()
		entries := make([]string, 0, len(described))
		for k, v := range described {
			entries = append(entries, k+"（"+v+"）")
		}
		sort.Strings(entries)
		s.status.Entries = entries
		s.status.Items = buildItems(msg)
	}
	s.mu.Unlock()
	if !changed {
		return nil
	}
	s.gate.SetDynamic(prefixes)
	if fromCache {
		log.Printf("访问控制：已加载上次缓存的动态白名单 %d 条（等待地址服务器推送最新名单）", len(prefixes))
		return nil
	}
	if len(added) > 0 {
		log.Printf("访问控制：白名单新增 %s", strings.Join(added, "、"))
	}
	if len(removed) > 0 {
		log.Printf("访问控制：白名单移除 %s", strings.Join(removed, "、"))
	}
	// 缓存写失败不影响名单生效，只是重启后要等连上服务器才有动态名单。
	if err := writeFileAtomic(s.cfg.CachePath, data); err != nil {
		log.Printf("访问控制：白名单缓存写盘失败: %v", err)
	}
	return nil
}

// loadCache 启动时读取磁盘缓存。文件不存在或损坏只记日志，不影响启动。
func (s *Subscriber) loadCache() {
	data, err := os.ReadFile(s.cfg.CachePath)
	if errors.Is(err, os.ErrNotExist) {
		log.Print("访问控制：还没有动态白名单缓存，连上地址服务器之前只有固定白名单生效")
		return
	}
	if err != nil {
		log.Printf("访问控制：读取白名单缓存失败: %v", err)
		return
	}
	if err := s.apply(data, true); err != nil {
		log.Printf("访问控制：白名单缓存无效，已忽略: %v", err)
	}
}

// setConnection 更新连接状态和错误信息。同一个错误只在第一次出现时记日志。
func (s *Subscriber) setConnection(connected bool, errMsg string) {
	s.mu.Lock()
	prevErr := s.status.Error
	prevConnected := s.status.Connected
	s.status.Connected = connected
	s.status.Error = errMsg
	s.mu.Unlock()
	if errMsg != "" && errMsg != prevErr {
		log.Printf("访问控制：订阅白名单失败（保留最后一份名单，%s 后重试）: %s", retryDelay, errMsg)
	}
	if connected && !prevConnected {
		log.Print("访问控制：已连上地址服务器，开始接收白名单")
	}
}

// Run 运行订阅循环，直到 ctx 取消。先加载磁盘缓存，再连接服务器；断开后每 3 秒重连。
func (s *Subscriber) Run(ctx context.Context) {
	s.loadCache()
	client, err := hubclient.NewClient(s.cfg.CertFile, 0)
	if err != nil {
		// 证书问题重试也没用，记下原因后退出循环；固定白名单和缓存仍然生效。
		s.setConnection(false, err.Error())
		return
	}
	url := hubclient.EndpointURL(s.cfg.Server, s.cfg.Endpoint, "/allowlist/events")
	for {
		err := hubclient.Stream(ctx, client, url, s.cfg.Token, func(event string, data []byte) error {
			if event != "allowlist" {
				return nil
			}
			if err := s.apply(data, false); err != nil {
				return err
			}
			s.setConnection(true, "")
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		msg := err.Error()
		var httpErr *hubclient.HTTPError
		if errors.As(err, &httpErr) && httpErr.Status == http.StatusUnauthorized {
			msg = "地址服务器拒绝了上报密钥（address-report.json 里的 reportToken 不对，或服务器端未升级到支持白名单的版本）"
		}
		if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
			msg = "地址服务器没有白名单接口，请先升级服务器上的 cnet-addressd"
		}
		s.setConnection(false, msg)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryDelay):
		}
	}
}

// writeFileAtomic 先写同目录临时文件再改名替换，读的一方永远不会读到写了一半的内容。
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".access-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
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
