package proxy

import (
	"fmt"
	"net/netip"
)

// SetDynamicAdvertiseIP changes only the IP returned by future UDP ASSOCIATE
// handshakes. Existing TCP/UDP sockets and the USB-bound outbound dialer remain.
// Empty clears the override and restores the configured IP/DDNS behavior.
func (s *Server) SetDynamicAdvertiseIP(value string) error {
	if value == "" {
		s.dynamicAdvertise.Store(nil)
		return nil
	}
	ip, err := netip.ParseAddr(value)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return fmt.Errorf("动态对外地址必须为公网 IPv4")
	}
	s.dynamicAdvertise.Store(&ip)
	return nil
}
