package proxy

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func TestDynamicAddressPreservesLiveTCPAndUDP(t *testing.T) {
	s := startTestProxy(t, 0)
	listen := s.Addr()
	udp := udpClient(t)
	_, first := explicitUDP(t, s, udp)
	target, stop := startUDPEcho(t)
	defer stop()
	tcpTarget := startTCPHandler(t, func(c net.Conn) { io.Copy(c, c) })
	conn, reader := connectHTTP(t, s, tcpTarget, "")
	transfer := func() {
		t.Helper()
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		conn.Write([]byte("live"))
		b := make([]byte, 4)
		if _, err := io.ReadFull(reader, b); err != nil || string(b) != "live" {
			t.Fatal("TCP interrupted", err)
		}
		udpRoundTrip(t, udp, first, target)
	}
	transfer()
	for _, ip := range []string{"11.22.33.202", "11.22.33.203"} {
		if err := s.SetDynamicAdvertiseIP(ip); err != nil {
			t.Fatal(err)
		}
		_, next := explicitUDP(t, s, udpClient(t))
		if next.IP.String() != ip || next.Port != first.Port || s.Addr() != listen {
			t.Fatal("wrong dynamic relay", next)
		}
		if s.UDPAdvertiseStatus().Addresses[0] != ip {
			t.Fatal("wrong status")
		}
		transfer()
	}
	if err := s.SetDynamicAdvertiseIP("192.168.1.2"); err == nil {
		t.Fatal("private override accepted")
	}
	if err := s.SetDynamicAdvertiseIP(""); err != nil {
		t.Fatal(err)
	}
	_, restored := explicitUDP(t, s, udpClient(t))
	if !restored.IP.Equal(first.IP) {
		t.Fatal("fallback not restored")
	}
	transfer()
}
func TestDynamicAddressConcurrentUpdates(t *testing.T) {
	s := startTestProxy(t, 0)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				s.SetDynamicAdvertiseIP("11.22.33.202")
				s.UDPAdvertiseStatus()
				s.SetDynamicAdvertiseIP("")
			}
		}()
	}
	wg.Wait()
}
