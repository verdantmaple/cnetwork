package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

// Keep real TCP and UDP sessions active while the production refresh timer
// changes the DDNS answer. Only new UDP associations should see the new IP.
func TestDDNSRefreshPreservesEstablishedConnections(t *testing.T) {
	var answer atomic.Value
	answer.Store("127.0.0.1")
	s := &Server{
		Listen: "127.0.0.1:0", UDPAdvertiseIP: "router.example",
		Dialer: NewDialer("", 0, false, nil, time.Second),
		advertiseLookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(answer.Load().(string)), netip.MustParseAddr("2001:db8::1")}, nil
		},
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestProxy(t, s) })
	listen := s.Addr()
	udp := udpClient(t)
	_, first := explicitUDP(t, s, udp)
	if first.IP.String() != "127.0.0.1" {
		t.Fatalf("DDNS address family selection: %s", first)
	}
	target, stopEcho := startUDPEcho(t)
	defer stopEcho()
	echoTCP := startTCPHandler(t, func(c net.Conn) {
		_ = c.SetDeadline(time.Time{})
		_, _ = io.Copy(c, c)
	})
	conn, reader := connectHTTP(t, s, echoTCP, "")
	checkTraffic := func() {
		t.Helper()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		body := make([]byte, 4)
		if _, err := io.ReadFull(reader, body); err != nil || string(body) != "ping" {
			t.Fatalf("HTTP tunnel interrupted: %q %v", body, err)
		}
		udpRoundTrip(t, udp, first, target)
	}
	checkTraffic()
	answer.Store("127.0.0.2")
	deadline := time.Now().Add(35 * time.Second)
	for {
		checkTraffic()
		state := s.UDPAdvertiseStatus()
		if len(state.Addresses) > 0 && state.Addresses[0] == "127.0.0.2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("DDNS did not refresh: %+v", state)
		}
		time.Sleep(250 * time.Millisecond)
	}
	_, next := explicitUDP(t, s, udpClient(t))
	if next.IP.String() != "127.0.0.2" || next.Port != first.Port || s.Addr() != listen {
		t.Fatalf("DDNS change altered the listener or used stale address: %s -> %s", first, next)
	}
	checkTraffic()
}

func TestDDNSFailureDoesNotFallBackToPrivateIPOrBlockHTTP(t *testing.T) {
	s := &Server{
		Listen: "127.0.0.1:0", UDPAdvertiseIP: "router.example",
		Dialer: NewDialer("", 0, false, nil, time.Second),
		advertiseLookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return nil, errors.New("DNS unavailable")
		},
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestProxy(t, s) })
	ctrl, rep, _ := requestUDP(t, s.Addr(), 0)
	ctrl.Close()
	if rep != repHostUnreach || s.Snapshot().ActiveUDPAssocs != 0 {
		t.Fatalf("unresolved DDNS accepted UDP association: rep=%d", rep)
	}
	target := startTCPHandler(t, func(c net.Conn) { _, _ = c.Write([]byte("ok")) })
	_, reader := connectHTTP(t, s, target, "")
	data := make([]byte, 2)
	if _, err := io.ReadFull(reader, data); err != nil || string(data) != "ok" {
		t.Fatalf("DDNS failure broke HTTP: %q %v", data, err)
	}
	if state := s.UDPAdvertiseStatus(); state.Usable || state.Error == "" {
		t.Fatalf("DNS error missing from status: %+v", state)
	}
}

func TestDDNSLookupCancelledOnStopAndFreshAfterRestart(t *testing.T) {
	started, cancelled := make(chan struct{}), make(chan struct{})
	s := &Server{
		Listen: "127.0.0.1:0", UDPAdvertiseIP: "router.example",
		Dialer: NewDialer("", 0, false, nil, time.Second),
		advertiseLookup: func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		},
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestProxy(t, s) })
	<-started
	stopTestProxy(t, s)
	select {
	case <-cancelled:
	default:
		t.Fatal("Stop leaked a DDNS lookup")
	}
	s.advertiseLookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	_, rep, relay := requestUDP(t, s.Addr(), 0)
	if rep != repSuccess || relay.IP.String() != "127.0.0.1" {
		t.Fatalf("new run reused cancelled resolver: rep=%d relay=%s", rep, relay)
	}
}
