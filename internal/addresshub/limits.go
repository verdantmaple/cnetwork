package addresshub

import (
	"net"
	"sync"
	"time"
)

type bucket struct {
	tokens float64
	at     time.Time
}

func (b *bucket) take(now time.Time, rate, burst float64) bool {
	if b.at.IsZero() {
		b.tokens = burst
	} else {
		b.tokens = min(burst, b.tokens+max(0, now.Sub(b.at).Seconds())*rate)
	}
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

type limiter struct {
	mu     sync.Mutex
	global bucket
	peers  map[string]*bucket
	swept  time.Time
}

// Bounded storage prevents a stream of new source IPs growing memory indefinitely.
func (l *limiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.global.take(now, 20, 80) {
		return false
	}
	if l.peers == nil {
		l.peers = make(map[string]*bucket)
	}
	if now.Sub(l.swept) >= time.Minute {
		for k, b := range l.peers {
			if now.Sub(b.at) > 5*time.Minute {
				delete(l.peers, k)
			}
		}
		l.swept = now
	}
	b := l.peers[ip]
	if b == nil {
		if len(l.peers) >= 4096 {
			return false
		}
		b = &bucket{}
		l.peers[ip] = b
	}
	return b.take(now, 2, 30) // 120 requests/minute/IP, burst 30, including bad authentication.
}

// LimitListener caps TCP connections before TLS negotiation; HTTP/2 is disabled
// by the command so concurrent streams cannot bypass this connection budget.
func LimitListener(l net.Listener, maxConns int) net.Listener {
	return &limitedListener{Listener: l, slots: make(chan struct{}, maxConns)}
}

type limitedListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &limitedConn{Conn: c, release: func() { <-l.slots }}, nil
		default:
			c.Close()
		}
	}
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }
