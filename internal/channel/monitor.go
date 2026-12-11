package channel

import (
	"cnetwork/internal/config"
	"cnetwork/internal/proxy"
	"fmt"
	"slices"
	"time"
)

type MonitorState struct {
	ID      string                `json:"id"`
	Status  Status                `json:"status"`
	Monitor proxy.MonitorSnapshot `json:"monitor"`
}

// Monitor reads only in-memory counters. It does not enumerate NICs, resolve DNS,
// probe exits, or persist traffic history on the one-second UI path.
func (m *Manager) Monitor(details map[string]bool) (time.Time, []MonitorState) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MonitorState, 0, len(m.order))
	for _, id := range m.order {
		ch := m.channels[id]
		item := MonitorState{ID: id, Status: ch.status}
		item.Monitor.DetailsEnabled = !ch.cfg.DisableConnectionDetails
		if ch.server != nil {
			item.Monitor = ch.server.Monitor(details[id])
		}
		out = append(out, item)
	}
	return time.Now(), out
}

// SetConnectionDetails persists before applying, without restarting a channel.
func (m *Manager) SetConnectionDetails(id string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.channels[id]
	if !ok {
		return fmt.Errorf("通道 %s 不存在", id)
	}
	next := m.cloneConfig()
	idx := slices.IndexFunc(next.Channels, func(c config.Channel) bool { return c.ID == id })
	if idx < 0 {
		return fmt.Errorf("配置中找不到通道 %s", id)
	}
	next.Channels[idx].DisableConnectionDetails = !enabled
	if err := m.commit(next); err != nil {
		return err
	}
	ch.cfg = next.Channels[idx]
	if ch.server != nil {
		ch.server.SetConnectionDetails(enabled)
	}
	return nil
}
