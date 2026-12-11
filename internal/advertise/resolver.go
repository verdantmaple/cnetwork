package advertise

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	refreshInterval = 30 * time.Second
	lookupTimeout   = 5 * time.Second
	maxStaleAge     = 2 * time.Minute
)

type LookupFunc func(context.Context, string, string) ([]netip.Addr, error)

// Status is a read-only snapshot for the GUI. Addresses are the DNS answers,
// not a measurement of the phone's public exit address.
type Status struct {
	Domain      bool      `json:"domain"`
	Addresses   []string  `json:"addresses,omitempty"`
	Usable      bool      `json:"usable"`
	LastSuccess time.Time `json:"lastSuccess,omitempty"`
	Error       string    `json:"error,omitempty"`
}

// Resolver is scoped to one server run. Only Run performs DNS queries, so a
// burst of UDP associations shares one lookup and cannot flood the resolver.
type Resolver struct {
	host   string
	domain bool
	lookup LookupFunc
	ready  chan struct{}

	mu          sync.RWMutex
	ips         []netip.Addr
	lastSuccess time.Time
	lastError   string
}

// New requires a previously validated host. A literal IP never performs DNS.
// Domain lookups use the system resolver, independently of the USB exit dialer.
func New(host string, lookup LookupFunc) *Resolver {
	if host == "" {
		return nil
	}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	r := &Resolver{host: host, lookup: lookup, ready: make(chan struct{})}
	if ip, err := netip.ParseAddr(host); err == nil {
		r.ips = []netip.Addr{ip.Unmap()}
		close(r.ready)
	} else {
		r.domain = true
	}
	return r
}

// Run starts with an immediate lookup and then refreshes without restarting the
// channel or interrupting HTTP, TCP, or existing UDP associations.
func (r *Resolver) Run(ctx context.Context) {
	if r == nil || !r.domain {
		return
	}
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	r.refresh(ctx)
	close(r.ready)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.refresh(ctx)
		}
	}
}

func (r *Resolver) refresh(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, lookupTimeout)
	defer cancel()
	// Absolute name: never append local DNS search suffixes to a DDNS address.
	answers, err := r.lookup(ctx, "ip", strings.TrimSuffix(r.host, ".")+".")
	if parent.Err() != nil {
		return
	}
	var ips []netip.Addr
	if err == nil {
		for _, ip := range answers {
			if usableIP(ip) && !slices.Contains(ips, ip.Unmap()) {
				ips = append(ips, ip.Unmap())
			}
		}
		slices.SortFunc(ips, func(a, b netip.Addr) int { return a.Compare(b) })
		if len(ips) == 0 {
			err = fmt.Errorf("域名没有可用的 A 或 AAAA 地址")
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		msg := err.Error()
		if msg != r.lastError {
			log.Printf("UDP 对外域名 %s 解析失败: %s", r.host, msg)
		}
		r.lastError = msg
		return // A transient failure may reuse the last result for at most 2 min.
	}
	if r.lastError != "" || !slices.Equal(r.ips, ips) {
		log.Printf("UDP 对外域名 %s 更新为 %v", r.host, ips)
	}
	r.ips, r.lastSuccess, r.lastError = ips, time.Now(), ""
}

// Address returns an IP for the same address family as the TCP control
// connection. A USB interface's IPv6 support is irrelevant to inbound reachability.
func (r *Resolver) Address(ctx context.Context, ipv6 bool) (netip.Addr, error) {
	select {
	case <-ctx.Done():
		return netip.Addr{}, ctx.Err()
	case <-r.ready:
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.domain && (len(r.ips) == 0 || time.Since(r.lastSuccess) >= maxStaleAge) {
		return netip.Addr{}, fmt.Errorf("对外域名 %s 无有效解析结果（缓存最长保留 2 分钟）: %s", r.host, r.lastError)
	}
	for _, ip := range r.ips {
		// Preserve literal-IP configurations, including explicit cross-family mappings.
		if !r.domain || ip.Is6() == ipv6 {
			return ip, nil
		}
	}
	family := "A / IPv4"
	if ipv6 {
		family = "AAAA / IPv6"
	}
	return netip.Addr{}, fmt.Errorf("对外域名 %s 缺少与入站连接匹配的 %s 地址", r.host, family)
}

func (r *Resolver) Status() *Status {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	s := &Status{Domain: r.domain, LastSuccess: r.lastSuccess, Error: r.lastError}
	for _, ip := range r.ips {
		s.Addresses = append(s.Addresses, ip.String())
	}
	s.Usable = len(r.ips) > 0 && (!r.domain || time.Since(r.lastSuccess) < maxStaleAge)
	return s
}
