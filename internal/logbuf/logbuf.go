// Package logbuf 把 daemon 的日志同时留一份在内存环形缓冲里，
// 供控制面查询 —— 用户级服务的 journal 未必方便读，
// 界面上能直接看到最近的错误比让人去翻日志有用得多。
package logbuf

import (
	"strings"
	"sync"
	"time"
)

// Level 是从日志内容推断出的级别。
//
// daemon 用的是标准库 log，没有结构化级别，所以这里按关键词归类。
// 这不精确，但对"界面上把错误标红"这个用途足够，
// 且不必为此引入结构化日志库改写所有调用点。
type Level string

const (
	LevelError Level = "error"
	LevelWarn  Level = "warn"
	LevelInfo  Level = "info"
)

// Entry 是一条日志。
type Entry struct {
	Time  time.Time `json:"time"`
	Level Level     `json:"level"`
	Msg   string    `json:"msg"`
}

// Buffer 是固定容量的环形缓冲，写满后覆盖最旧的记录。
type Buffer struct {
	mu    sync.RWMutex
	items []Entry
	next  int
	full  bool
}

// New 创建容量为 size 的缓冲。
func New(size int) *Buffer {
	if size <= 0 {
		size = 500
	}
	return &Buffer{items: make([]Entry, size)}
}

// Write 实现 io.Writer，可直接挂给 log.SetOutput。
func (b *Buffer) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\n")
	if msg == "" {
		return len(p), nil
	}

	// 标准库 log 会给每行加时间前缀（"2026/08/04 01:23:45 "），
	// 这里剥掉，时间用结构化字段表达。
	if len(msg) > 20 && msg[4] == '/' && msg[7] == '/' && msg[13] == ':' {
		if i := strings.Index(msg, " "); i > 0 {
			if j := strings.Index(msg[i+1:], " "); j > 0 {
				msg = msg[i+1+j+1:]
			}
		}
	}

	b.mu.Lock()
	b.items[b.next] = Entry{Time: time.Now(), Level: classify(msg), Msg: msg}
	b.next = (b.next + 1) % len(b.items)
	if b.next == 0 {
		b.full = true
	}
	b.mu.Unlock()
	return len(p), nil
}

func classify(msg string) Level {
	switch {
	case containsAny(msg, "错误", "失败", "无法", "不可用", "拒绝", "error", "failed"):
		return LevelError
	case containsAny(msg, "警告", "warning", "warn"):
		return LevelWarn
	default:
		return LevelInfo
	}
}

func containsAny(s string, subs ...string) bool {
	low := strings.ToLower(s)
	for _, sub := range subs {
		if strings.Contains(low, strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

// Entries 返回最近的日志，最新的在前。
// level 为空表示不过滤；limit <= 0 表示不限条数。
func (b *Buffer) Entries(limit int, level Level) []Entry {
	b.mu.RLock()
	defer b.mu.RUnlock()

	n := len(b.items)
	count := b.next
	if b.full {
		count = n
	}

	out := make([]Entry, 0, count)
	// 从最新往回遍历
	for i := range count {
		idx := (b.next - 1 - i + n*2) % n
		e := b.items[idx]
		if e.Time.IsZero() {
			continue
		}
		if level != "" && e.Level != level {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// Counts 按级别统计当前缓冲中的条数，供界面显示徽标。
func (b *Buffer) Counts() map[Level]int {
	b.mu.RLock()
	defer b.mu.RUnlock()

	m := map[Level]int{LevelError: 0, LevelWarn: 0, LevelInfo: 0}
	for _, e := range b.items {
		if !e.Time.IsZero() {
			m[e.Level]++
		}
	}
	return m
}
