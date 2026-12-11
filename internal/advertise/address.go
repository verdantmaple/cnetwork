// Package advertise resolves the client-facing address of a port-mapped UDP relay.
// It does not discover or change the proxy's outbound interface or public exit IP.
package advertise

import (
	"fmt"
	"net/netip"
	"strings"
)

func usableIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	return ip.IsValid() && !ip.IsUnspecified() && !ip.IsMulticast() && ip.String() != "255.255.255.255"
}

// Validate accepts an empty automatic address, a unicast IP, or an ASCII DNS
// hostname. URLs, ports and malformed numeric IPs must not become DNS queries.
func Validate(host string) error {
	if host == "" {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if usableIP(ip) {
			return nil
		}
		return fmt.Errorf("对外地址必须是单播 IP，不能使用通配、组播或带区域的地址")
	}
	name := strings.TrimSuffix(host, ".")
	labels := strings.Split(name, ".")
	valid := len(name) <= 253 && len(labels) >= 2
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			valid = false
			break
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				valid = false
			}
		}
	}
	// DNS hostnames have an alphabetic top-level label; this also catches typos
	// such as 999.1.2.3 instead of letting a resolver reinterpret them.
	if !strings.ContainsAny(labels[len(labels)-1], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		valid = false
	}
	if !valid {
		return fmt.Errorf("对外地址请填写 IP 或完整域名（如 proxy.example.com），不带协议、端口或路径；中文域名请使用 Punycode")
	}
	return nil
}
