package channel

import "cnetwork/internal/addressreport"

// SetAddressReport publishes status and applies the runtime address only to the
// configured proxy port. Configuration, DNS fallback and channel lifecycle remain unchanged.
func (m *Manager) SetAddressReport(state addressreport.Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addressReport = state
	for _, ch := range m.channels {
		if ch.server == nil {
			continue
		}
		ip := ""
		if state.Enabled && ch.cfg.Port == state.Port {
			ip = state.IP
		}
		_ = ch.server.SetDynamicAdvertiseIP(ip)
	}
}

func (m *Manager) AddressReportStatus() addressreport.Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.addressReport
}
