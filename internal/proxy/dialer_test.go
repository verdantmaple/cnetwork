package proxy

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

// Resolver 的 Dial 会被 A/AAAA 查询和多个请求并发调用；地址轮换必须无竞争。
func TestResolverConcurrentDial(t *testing.T) {
	first := udpClient(t)
	second := udpClient(t)
	servers := []string{first.LocalAddr().String(), second.LocalAddr().String()}
	r := newResolver("", 0, servers, time.Second)
	servers[0] = "invalid-address" // 已创建的拨号器应持有配置快照。
	counts := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			c, err := r.Dial(context.Background(), "udp", "ignored:53")
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			mu.Lock()
			counts[c.RemoteAddr().String()]++
			mu.Unlock()
		})
	}
	wg.Wait()
	for _, c := range []net.PacketConn{first, second} {
		if got := counts[c.LocalAddr().String()]; got != 20 {
			t.Errorf("DNS %s 轮换次数=%d，期望 20", c.LocalAddr(), got)
		}
	}
}
