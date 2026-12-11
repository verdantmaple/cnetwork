package proxy

import (
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const monitorActiveLimit = 256
const monitorRecentLimit = 128
const monitorRetention = 5 * time.Minute

// ConnectionView contains routing metadata only, never credentials or URL paths.
// UDP rows represent associations; Target is their most recently requested target.
type ConnectionView struct {
	ID           uint64    `json:"id"`
	Protocol     string    `json:"protocol"`
	Source       string    `json:"source"`
	Target       string    `json:"target"`
	Started      time.Time `json:"started"`
	Ended        time.Time `json:"ended,omitempty"`
	Connected    bool      `json:"connected"`
	Error        string    `json:"error,omitempty"`
	Tx           uint64    `json:"tx"`
	Rx           uint64    `json:"rx"`
	LastActivity int64     `json:"lastActivity"`
}

type connectionRecord struct {
	disabled atomic.Bool
	mu       sync.Mutex
	view     ConnectionView
	tx, rx   atomic.Uint64
	activity atomic.Int64
}

func (r *connectionRecord) add(n int, upload bool) {
	if r == nil || r.disabled.Load() || n <= 0 {
		return
	}
	if upload {
		r.tx.Add(uint64(n))
	} else {
		r.rx.Add(uint64(n))
	}
	r.activity.Store(time.Now().UnixMilli())
}
func (r *connectionRecord) connected() {
	if r != nil && !r.disabled.Load() {
		r.mu.Lock()
		if r.disabled.Load() {
			r.mu.Unlock()
			return
		}
		r.view.Connected = true
		r.mu.Unlock()
	}
}
func (r *connectionRecord) fail(reason string) {
	if r != nil && !r.disabled.Load() {
		r.mu.Lock()
		if r.disabled.Load() {
			r.mu.Unlock()
			return
		}
		r.view.Error = reason
		r.mu.Unlock()
	}
}
func (r *connectionRecord) target(target string) {
	if r != nil && !r.disabled.Load() {
		r.mu.Lock()
		if r.disabled.Load() {
			r.mu.Unlock()
			return
		}
		r.view.Target = target
		r.mu.Unlock()
	}
}
func (r *connectionRecord) snapshot() ConnectionView {
	r.mu.Lock()
	v := r.view
	r.mu.Unlock()
	v.Tx, v.Rx, v.LastActivity = r.tx.Load(), r.rx.Load(), r.activity.Load()
	return v
}

type connectionMonitor struct {
	disabled bool
	epoch    string
	mu       sync.Mutex
	next     uint64
	active   map[uint64]*connectionRecord
	recent   []*connectionRecord
	omitted  uint64
}

func (m *connectionMonitor) begin(protocol, source, target string) *connectionRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.disabled {
		return nil
	}
	if len(m.active) >= monitorActiveLimit {
		m.omitted++
		return nil
	}
	if m.active == nil {
		m.active = make(map[uint64]*connectionRecord)
	}
	m.next++
	r := &connectionRecord{view: ConnectionView{ID: m.next, Protocol: protocol, Source: source, Target: target, Started: time.Now()}}
	m.active[m.next] = r
	return r
}
func (m *connectionMonitor) finish(r *connectionRecord) {
	if r == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.active[r.view.ID]; !ok {
		return
	}
	r.mu.Lock()
	r.view.Ended = time.Now()
	r.mu.Unlock()
	delete(m.active, r.view.ID)
	// Fixed bound; completed records do not accumulate with traffic volume.
	if len(m.recent) == monitorRecentLimit {
		copy(m.recent, m.recent[1:])
		m.recent[len(m.recent)-1] = r
	} else {
		m.recent = append(m.recent, r)
	}
}

type MonitorSnapshot struct {
	DetailsEnabled bool             `json:"detailsEnabled"`
	Epoch          string           `json:"epoch"`
	Stats          Snapshot         `json:"stats"`
	Connections    []ConnectionView `json:"connections,omitempty"`
	Omitted        uint64           `json:"omitted"`
}

func (s *Server) Monitor(details bool) MonitorSnapshot {
	result := MonitorSnapshot{Stats: s.Snapshot()}
	m := &s.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.epoch == "" {
		m.epoch = time.Now().Format(time.RFC3339Nano)
	}
	result.DetailsEnabled = !m.disabled
	result.Epoch = m.epoch
	result.Omitted = m.omitted
	cutoff := time.Now().Add(-monitorRetention)
	for len(m.recent) > 0 && m.recent[0].view.Ended.Before(cutoff) {
		m.recent[0] = nil
		m.recent = m.recent[1:]
	}
	if !details || m.disabled {
		return result
	}
	result.Connections = make([]ConnectionView, 0, len(m.active)+len(m.recent))
	for _, r := range m.active {
		result.Connections = append(result.Connections, r.snapshot())
	}
	for _, r := range m.recent {
		result.Connections = append(result.Connections, r.snapshot())
	}
	sort.Slice(result.Connections, func(i, j int) bool {
		a, b := result.Connections[i], result.Connections[j]
		if a.Ended.IsZero() != b.Ended.IsZero() {
			return a.Ended.IsZero()
		}
		return a.ID > b.ID
	})
	return result
}

// Count successful writes while tunnels remain open. Wrapping the destination
// avoids io.Copy's ReaderFrom shortcut bypassing the per-chunk counters.
type meteredWriter struct {
	dst    io.Writer
	total  *atomic.Uint64
	record *connectionRecord
	upload bool
}

func (w meteredWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 {
		w.total.Add(uint64(n))
		w.record.add(n, w.upload)
	}
	return n, err
}

// SetConnectionDetails affects only metadata, never sockets or aggregate counters.
// Retained handles are disabled permanently, so enabling starts with new sessions.
func (s *Server) SetConnectionDetails(enabled bool) {
	m := &s.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disabled = !enabled
	if enabled {
		return
	}
	clearRecord := func(r *connectionRecord) {
		r.disabled.Store(true)
		r.mu.Lock()
		r.view.Source = ""
		r.view.Target = ""
		r.view.Protocol = ""
		r.view.Error = ""
		r.mu.Unlock()
		r.tx.Store(0)
		r.rx.Store(0)
		r.activity.Store(0)
	}
	for _, r := range m.active {
		clearRecord(r)
	}
	for _, r := range m.recent {
		clearRecord(r)
	}
	m.active = nil
	m.recent = nil
	m.omitted = 0
}
