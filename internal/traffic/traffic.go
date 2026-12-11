// Package traffic 负责网卡级流量的累计与持久化。
//
// 为什么不能直接读 /sys 的计数器就完事：那是内核自设备出现起的累计值，
// 网卡重新插拔或系统重启后**归零重来**。手机 USB 共享会频繁插拔，
// 直接拿当前值做月度统计必然严重偏低。见 DESIGN.md §6.8。
package traffic

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Sample 是一次采样的原始读数。
type Sample struct {
	Key string // 网卡稳定标识，优先用 USB vid:pid
	Rx  uint64
	Tx  uint64
}

// Counter 记录一张网卡的累计流量。
type Counter struct {
	Key string `json:"key"`

	// LastRx/LastTx 是上次采样读到的**原始**计数器值，
	// 用于判断计数器是否被重置。
	LastRx uint64 `json:"lastRx"`
	LastTx uint64 `json:"lastTx"`

	// TotalRx/TotalTx 是跨重置的累计值。
	TotalRx uint64 `json:"totalRx"`
	TotalTx uint64 `json:"totalTx"`

	// Resets 记录检测到计数器归零的次数，可用于判断设备插拔频率。
	Resets int `json:"resets"`

	// Periods 按账单周期归档，key 形如 "2026-08"。
	Periods map[string]*Period `json:"periods"`

	// Days 按自然日归档，key 形如 "2026-08-21"，用本地时区，每天 00:00 换档。
	//
	// 为什么单独存而不从 Periods 推算：Periods 的分档跟着账单起始日走，
	// 起始日是 15 号时 "2026-08" 这一档横跨两个自然月，
	// 从中根本还原不出某一天用了多少。
	Days map[string]*Period `json:"days,omitempty"`

	UpdatedAt time.Time `json:"updatedAt"`
}

// Period 是一个账单周期内的流量。
type Period struct {
	Rx uint64 `json:"rx"`
	Tx uint64 `json:"tx"`
}

// Total 返回收发合计。多数套餐按上下行合计计费。
func (p *Period) Total() uint64 {
	if p == nil {
		return 0
	}
	return p.Rx + p.Tx
}

// Store 是流量数据的持久化存储。
type Store struct {
	path string
	mu   sync.Mutex
	data map[string]*Counter
	// dirty 标记有未落盘的更改，避免每次采样都写磁盘。
	dirty bool
}

// Open 加载已有数据，文件不存在时返回空存储。
func Open(path string) (*Store, error) {
	s := &Store{path: path, data: map[string]*Counter{}}

	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("读取流量数据 %s: %w", path, err)
	}
	if len(b) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(b, &s.data); err != nil {
		// 数据损坏时不应让整个 daemon 起不来 —— 流量统计是辅助功能。
		// 备份原文件后从空开始，避免静默丢数据。
		_ = os.Rename(path, path+".corrupt")
		s.data = map[string]*Counter{}
		return s, fmt.Errorf("流量数据损坏，已备份为 %s.corrupt，从空重新统计: %w", path, err)
	}
	return s, nil
}

// Record 记录一次采样，自动处理计数器重置。
//
// billingDay 是账单起始日（1-28）。
func (s *Store) Record(sm Sample, billingDay int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.data[sm.Key]
	if !ok {
		c = &Counter{Key: sm.Key, Periods: map[string]*Period{}}
		s.data[sm.Key] = c
		// 首次见到这张网卡：把当前读数当基线，不计入统计。
		// 否则会把设备启用至今的历史流量一次性算进本周期。
		c.LastRx, c.LastTx = sm.Rx, sm.Tx
		c.UpdatedAt = time.Now()
		s.dirty = true
		return
	}
	if c.Periods == nil {
		c.Periods = map[string]*Period{}
	}

	var dRx, dTx uint64

	// 读数变小 = 计数器被重置（网卡重新插拔或系统重启）。
	// 此时当前值本身就是重置后的增量。
	if sm.Rx < c.LastRx || sm.Tx < c.LastTx {
		c.Resets++
		dRx, dTx = sm.Rx, sm.Tx
	} else {
		dRx = sm.Rx - c.LastRx
		dTx = sm.Tx - c.LastTx
	}

	c.LastRx, c.LastTx = sm.Rx, sm.Tx
	c.TotalRx += dRx
	c.TotalTx += dTx

	now := time.Now()

	key := PeriodKey(now, billingDay)
	p, ok := c.Periods[key]
	if !ok {
		p = &Period{}
		c.Periods[key] = p
	}
	p.Rx += dRx
	p.Tx += dTx

	// 自然日归档。与账单周期分开累加，两者互不影响。
	if c.Days == nil {
		c.Days = map[string]*Period{}
	}
	dayKey := DayKey(now)
	d, ok := c.Days[dayKey]
	if !ok {
		d = &Period{}
		c.Days[dayKey] = d
		// 跨天时顺手清掉过期的日档。放在这里是因为每天最多触发一次，
		// 而采样每 20 秒一次 —— 每次都去遍历整个 map 是浪费。
		pruneDays(c.Days, now)
	}
	d.Rx += dRx
	d.Tx += dTx

	c.UpdatedAt = now
	s.dirty = true
}

// dayRetention 是日档的保留天数。
//
// 只留两个月：日档每天一条，不清理的话 traffic.json 会一直变大，
// 而它每次落盘都要整体序列化一遍。62 天足以覆盖"本月 + 上月"的对比。
const dayRetention = 62

// pruneDays 删除超出保留期的日档。
func pruneDays(days map[string]*Period, now time.Time) {
	cutoff := DayKey(now.AddDate(0, 0, -dayRetention))
	for k := range days {
		// 键的格式是 "2006-01-02"，字典序恰好等于时间序，可直接比字符串
		if k < cutoff {
			delete(days, k)
		}
	}
}

// DayKey 返回给定时刻所属自然日的档位键（本地时区）。
func DayKey(t time.Time) string { return t.Format("2006-01-02") }

// MonthKey 返回给定时刻所属自然月的档位键（本地时区）。
//
// 注意它和 PeriodKey 不是一回事：PeriodKey 跟着账单起始日走，
// 起始日不是 1 号时两者会指向不同的区间。
func MonthKey(t time.Time) string { return t.Format("2006-01") }

// Today 返回指定网卡今天（本地时区，00:00 起算）的流量。
func (s *Store) Today(key string) Period {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.data[key]
	if !ok || c.Days == nil {
		return Period{}
	}
	if p, ok := c.Days[DayKey(time.Now())]; ok {
		return *p
	}
	return Period{}
}

// Month 返回指定网卡本自然月的流量。
//
// 由日档累加而来，而不是再单独存一份月档：两份数据各自累加，
// 迟早会因为某次写入漏掉而对不上；从同一个来源算出来就不会。
// 日档保留 62 天，覆盖整个当月绰绰有余。
func (s *Store) Month(key string) Period {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.data[key]
	if !ok || c.Days == nil {
		return Period{}
	}
	prefix := MonthKey(time.Now()) + "-"
	var out Period
	for k, p := range c.Days {
		if strings.HasPrefix(k, prefix) {
			out.Rx += p.Rx
			out.Tx += p.Tx
		}
	}
	return out
}

// Current 返回指定网卡当前账单周期的流量。
func (s *Store) Current(key string, billingDay int) Period {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.data[key]
	if !ok || c.Periods == nil {
		return Period{}
	}
	if p, ok := c.Periods[PeriodKey(time.Now(), billingDay)]; ok {
		return *p
	}
	return Period{}
}

// Get 返回指定网卡的完整计数器副本。
func (s *Store) Get(key string) (Counter, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.data[key]
	if !ok {
		return Counter{}, false
	}
	cp := *c
	cp.Periods = make(map[string]*Period, len(c.Periods))
	for k, v := range c.Periods {
		p := *v
		cp.Periods[k] = &p
	}
	cp.Days = make(map[string]*Period, len(c.Days))
	for k, v := range c.Days {
		p := *v
		cp.Days[k] = &p
	}
	return cp, true
}

// All 返回所有计数器的副本。
func (s *Store) All() map[string]Counter {
	s.mu.Lock()
	keys := make([]string, 0, len(s.data))
	for k := range s.data {
		keys = append(keys, k)
	}
	s.mu.Unlock()

	out := make(map[string]Counter, len(keys))
	for _, k := range keys {
		if c, ok := s.Get(k); ok {
			out[k] = c
		}
	}
	return out
}

// Save 落盘。原子写：先写临时文件再 rename，避免断电时留下半截文件。
func (s *Store) Save() error {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	b, err := json.MarshalIndent(s.data, "", "  ")
	s.dirty = false
	s.mu.Unlock()

	if err != nil {
		return fmt.Errorf("序列化流量数据: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("创建目录: %w", err)
	}

	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("写入流量数据: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("提交流量数据: %w", err)
	}
	return nil
}

// PeriodKey 计算给定时刻所属的账单周期标识。
//
// billingDay 是每月的账单起始日。若当前日期早于起始日，
// 说明还处在上一个周期内。例如起始日为 15，8 月 3 日属于 "2026-07" 周期。
func PeriodKey(t time.Time, billingDay int) string {
	if billingDay < 1 || billingDay > 28 {
		billingDay = 1
	}
	if t.Day() < billingDay {
		t = t.AddDate(0, -1, 0)
	}
	return t.Format("2006-01")
}

// PeriodRange 返回账单周期的起止时间，供 UI 显示"距重置还有 N 天"。
func PeriodRange(t time.Time, billingDay int) (start, end time.Time) {
	if billingDay < 1 || billingDay > 28 {
		billingDay = 1
	}
	y, m, _ := t.Date()
	start = time.Date(y, m, billingDay, 0, 0, 0, 0, t.Location())
	if t.Day() < billingDay {
		start = start.AddDate(0, -1, 0)
	}
	return start, start.AddDate(0, 1, 0)
}
