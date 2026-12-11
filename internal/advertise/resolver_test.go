package advertise

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestValidate(t *testing.T) {
	for _, host := range []string{"", "198.51.100.10", "2001:db8::1", "proxy.example.com", "My-Router.example.com.", "xn--fiqs8s.example", "router.123.example"} {
		if err := Validate(host); err != nil {
			t.Errorf("valid %q: %v", host, err)
		}
	}
	for _, host := range []string{"0.0.0.0", "::", "::ffff:0.0.0.0", "224.0.0.1", "ff02::1", "255.255.255.255", "fe80::1%eth0", "[2001:db8::1]", "999.1.2.3", "https://proxy.example.com", "proxy.example.com:29991", "proxy.example.com/path", "a@proxy.example.com", "*.example.com", "localhost", "a..com", "-a.example", "a-.example", "a_b.example", " a.example", "a.example\n", "中文.example", strings.Repeat("a", 64) + ".example", strings.Repeat("a.", 127) + "com"} {
		if err := Validate(host); err == nil {
			t.Errorf("accepted invalid %q", host)
		}
	}
}

func TestResolverRefreshStaleExpiryAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ip := "198.51.100.10"
		var failure error
		calls := 0
		var mu sync.Mutex
		r := New("proxy.example", func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			mu.Lock()
			defer mu.Unlock()
			calls++
			if network != "ip" || host != "proxy.example." {
				t.Errorf("lookup: %s %s", network, host)
			}
			return []netip.Addr{netip.MustParseAddr(ip), netip.MustParseAddr("2001:db8::1")}, failure
		})
		go r.Run(ctx)
		synctest.Wait()
		check := func(ipv6 bool, want string) {
			t.Helper()
			got, err := r.Address(ctx, ipv6)
			if err != nil || got.String() != want {
				t.Fatalf("Address: %s %v; want %s", got, err, want)
			}
		}
		check(false, ip)
		check(true, "2001:db8::1")
		mu.Lock()
		ip = "203.0.113.20"
		mu.Unlock()
		time.Sleep(refreshInterval)
		synctest.Wait()
		check(false, ip)
		if calls != 2 {
			t.Fatalf("refresh calls=%d", calls)
		}
		mu.Lock()
		failure = errors.New("temporary DNS failure")
		mu.Unlock()
		time.Sleep(refreshInterval)
		synctest.Wait()
		check(false, ip)
		if state := r.Status(); !state.Usable || state.Error == "" {
			t.Fatalf("missing cached-result warning: %+v", state)
		}
		time.Sleep(maxStaleAge)
		synctest.Wait()
		if _, err := r.Address(ctx, false); err == nil || r.Status().Usable {
			t.Fatal("stale DDNS result remained usable indefinitely")
		}
		mu.Lock()
		failure, ip = nil, "203.0.113.30"
		mu.Unlock()
		time.Sleep(refreshInterval)
		synctest.Wait()
		check(false, ip)
		if state := r.Status(); !state.Usable || state.Error != "" {
			t.Fatalf("did not recover: %+v", state)
		}
	})
}

func TestResolverInitialFailureFamilyAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		answers := []netip.Addr{netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("ff02::1")}
		var mu sync.Mutex
		r := New("proxy.example", func(context.Context, string, string) ([]netip.Addr, error) {
			mu.Lock()
			defer mu.Unlock()
			return answers, nil
		})
		go r.Run(ctx)
		synctest.Wait()
		if _, err := r.Address(ctx, false); err == nil {
			t.Fatal("invalid initial answers accepted")
		}
		mu.Lock()
		answers = []netip.Addr{netip.MustParseAddr("2001:db8::1")}
		mu.Unlock()
		time.Sleep(refreshInterval)
		synctest.Wait()
		if _, err := r.Address(ctx, false); err == nil {
			t.Fatal("IPv4 control connection received an IPv6-only DDNS address")
		}
		if ip, err := r.Address(ctx, true); err != nil || ip.String() != "2001:db8::1" {
			t.Fatalf("IPv6: %s %v", ip, err)
		}
	})
}

func TestResolverCoalescesFirstLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		gate := make(chan struct{})
		r := New("proxy.example", func(context.Context, string, string) ([]netip.Addr, error) {
			calls++
			<-gate
			return []netip.Addr{netip.MustParseAddr("198.51.100.1")}, nil
		})
		go r.Run(ctx)
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if _, err := r.Address(ctx, false); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("concurrent lookups=%d", calls)
		}
		close(gate)
		wg.Wait()
	})
}

func TestResolverTimeoutAndStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := New("proxy.example", func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		done := make(chan struct{})
		go func() { defer close(done); r.Run(ctx) }()
		start := time.Now()
		if _, err := r.Address(ctx, false); err == nil || time.Since(start) != lookupTimeout {
			t.Fatalf("initial lookup did not time out at %v: %v", lookupTimeout, err)
		}
		cancel()
		<-done
	})
}

func TestLiteralIPDoesNotResolveOrExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New("198.51.100.1", func(context.Context, string, string) ([]netip.Addr, error) {
			t.Error("literal IP unexpectedly performed DNS")
			return nil, nil
		})
		r.Run(t.Context())
		time.Sleep(24 * time.Hour)
		if got, err := r.Address(t.Context(), false); err != nil || got.String() != "198.51.100.1" || !r.Status().Usable {
			t.Fatalf("literal IP expired: %s %v", got, err)
		}
	})
}
