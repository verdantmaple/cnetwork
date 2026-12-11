package addresshub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// decodeAllowlist 把响应体解析成 Allowlist，失败直接让测试失败。
func decodeAllowlist(t *testing.T, body []byte) Allowlist {
	t.Helper()
	var list Allowlist
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err, string(body))
	}
	return list
}

// cidrs 取出名单里的全部 CIDR，便于断言。
func cidrs(list Allowlist) []string {
	var out []string
	for _, e := range list.Entries {
		out = append(out, e.CIDR)
	}
	return out
}

// 设备上报的完整生命周期：令牌校验、记录来源 IP、心跳不改版本、换 IP 保留旧 IP、过期清理、删除设备。
func TestClientReportLifecycle(t *testing.T) {
	h := newHub(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	token, err := h.AddDevice("laptop")
	if err != nil {
		t.Fatal(err)
	}

	// 错误令牌、上报密钥、只读密钥都不能当设备令牌用。
	for _, bad := range []string{strings.Repeat("c", 64), h.cfg.ReportToken, h.cfg.ReadToken} {
		if w := request(h, "POST", "/v1/endpoints/home/client-report", bad, "11.22.33.10", ""); w.Code != 401 {
			t.Fatalf("bad token accepted: %d", w.Code)
		}
	}
	// 私网来源不接受（只信任直接到达的公网 IPv4）。
	if w := request(h, "POST", "/v1/endpoints/home/client-report", token, "192.168.1.2", ""); w.Code != 422 {
		t.Fatalf("private source accepted: %d", w.Code)
	}

	w := request(h, "POST", "/v1/endpoints/home/client-report", token, "11.22.33.10", "{}")
	if w.Code != 200 || w.Header().Get("Connection") != "close" {
		t.Fatal(w.Code, w.Body.String())
	}
	first := h.Allowlist()
	if got := cidrs(first); len(got) != 1 || got[0] != "11.22.33.10/32" || first.Entries[0].Name != "laptop" {
		t.Fatalf("bad allowlist: %+v", first)
	}

	// 同一 IP 再上报只是心跳，版本号不变。
	now = now.Add(3 * time.Second)
	request(h, "POST", "/v1/endpoints/home/client-report", token, "11.22.33.10", "")
	if h.Allowlist().Version != first.Version {
		t.Fatal("heartbeat must not bump version")
	}

	// 换了 IP：新旧两个都在名单里（旧的等过期）。
	now = now.Add(3 * time.Second)
	request(h, "POST", "/v1/endpoints/home/client-report", token, "11.22.33.11", "")
	second := h.Allowlist()
	if got := cidrs(second); len(got) != 2 || second.Version <= first.Version {
		t.Fatalf("new IP not added: %+v", second)
	}

	// 旧 IP 超过有效期后被清理；新 IP 一直在上报所以保留。
	now = now.Add(defaultClientIPTTL - time.Second)
	request(h, "POST", "/v1/endpoints/home/client-report", token, "11.22.33.11", "")
	now = now.Add(2 * time.Second)
	h.SweepAccess()
	if got := cidrs(h.Allowlist()); len(got) != 1 || got[0] != "11.22.33.11/32" {
		t.Fatalf("old IP not expired: %v", got)
	}

	// 删除设备：令牌立即失效，IP 立即移出名单。
	if err := h.RemoveDevice("laptop"); err != nil {
		t.Fatal(err)
	}
	if len(h.Allowlist().Entries) != 0 {
		t.Fatal("removed device still allowed")
	}
	if w := request(h, "POST", "/v1/endpoints/home/client-report", token, "11.22.33.11", ""); w.Code != 401 {
		t.Fatalf("removed device token still works: %d", w.Code)
	}
}

// 每台设备最多保留 maxIPsPerDevice 个 IP，超出时丢最旧的。
func TestClientReportCapsIPsPerDevice(t *testing.T) {
	h := newHub(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	token, _ := h.AddDevice("phone")
	for i := 0; i < maxIPsPerDevice+2; i++ {
		now = now.Add(2 * time.Second)
		ip := "11.22.33." + strconv.Itoa(i+1)
		if w := request(h, "POST", "/v1/endpoints/home/client-report", token, ip, ""); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	got := cidrs(h.Allowlist())
	if len(got) != maxIPsPerDevice {
		t.Fatalf("expected %d IPs, got %v", maxIPsPerDevice, got)
	}
	for _, c := range got {
		if c == "11.22.33.1/32" || c == "11.22.33.2/32" {
			t.Fatalf("oldest IPs should be dropped: %v", got)
		}
	}
}

// 手动条目：规范化、拒绝过宽网段、拒绝重复、删除时接受未规范化的写法。
func TestManualEntries(t *testing.T) {
	h := newHub(t)
	if _, err := h.AddManual("203.0.113.7", "office"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.AddManual("198.51.100.77/24", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.AddManual("203.0.113.7/32", ""); !errors.Is(err, ErrEntryExists) {
		t.Fatalf("duplicate accepted: %v", err)
	}
	for _, bad := range []string{"0.0.0.0/0", "10.0.0.0/7", "::/0", "not-an-ip", "fe80::1%eth0"} {
		if _, err := h.AddManual(bad, ""); !errors.Is(err, ErrInvalidCIDR) {
			t.Fatalf("%s accepted: %v", bad, err)
		}
	}
	if _, err := h.AddManual("203.0.113.8", "line1\nline2"); !errors.Is(err, ErrInvalidNote) {
		t.Fatalf("multi-line note accepted: %v", err)
	}
	got := cidrs(h.Allowlist())
	if len(got) != 2 || got[0] != "198.51.100.0/24" || got[1] != "203.0.113.7/32" {
		t.Fatalf("bad manual entries: %v", got)
	}
	if err := h.RemoveManual("203.0.113.7"); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveManual("203.0.113.7"); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("double remove: %v", err)
	}
}

// 重启后设备、手动条目、设备最近 IP 都还在；设备 IP 的 lastSeen 从启动时刻重新计时。
func TestAccessPersistsAcrossRestart(t *testing.T) {
	h := newHub(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	token, _ := h.AddDevice("laptop")
	h.AddManual("203.0.113.7", "office")
	request(h, "POST", "/v1/endpoints/home/client-report", token, "11.22.33.10", "")
	version := h.Allowlist().Version

	reloaded, err := New(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	list := reloaded.Allowlist()
	if got := cidrs(list); len(got) != 2 || list.Version != version {
		t.Fatalf("state lost after restart: %+v", list)
	}
	if w := request(reloaded, "POST", "/v1/endpoints/home/client-report", token, "11.22.33.10", ""); w.Code != 200 {
		t.Fatal("device token lost after restart", w.Code)
	}
}

// 白名单文件损坏时拒绝启动（不能悄悄从空名单开始，见 loadAccess）。
func TestCorruptAccessFileBlocksStart(t *testing.T) {
	cfg := testConfig(t)
	if err := AtomicWrite(cfg.AccessPath(), []byte("{broken")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err == nil {
		t.Fatal("corrupt access file must block start")
	}
}

// 登记设备时写盘失败：撤销登记，不发出重启后就会失效的令牌。
func TestAddDeviceWriteFailureRollsBack(t *testing.T) {
	h := newHub(t)
	h.saveAccess = func(string, []byte) error { return errors.New("disk full") }
	if _, err := h.AddDevice("laptop"); err == nil {
		t.Fatal("expected failure")
	}
	if len(h.AccessView().Devices) != 0 {
		t.Fatal("device kept after failed save")
	}
}

// 白名单接口只接受上报密钥；只读密钥和设备令牌都看不到名单。
func TestAllowlistReadRequiresReportToken(t *testing.T) {
	h := newHub(t)
	token, _ := h.AddDevice("laptop")
	for _, bad := range []string{h.cfg.ReadToken, token} {
		if w := request(h, "GET", "/v1/endpoints/home/allowlist", bad, "1.1.1.1", ""); w.Code != 401 {
			t.Fatalf("allowlist readable with wrong token: %d", w.Code)
		}
	}
	w := request(h, "GET", "/v1/endpoints/home/allowlist", h.cfg.ReportToken, "1.1.1.1", "")
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	if list := decodeAllowlist(t, w.Body.Bytes()); list.Endpoint != "home" || list.Entries == nil {
		t.Fatalf("bad list: %+v", list)
	}
}

// SSE 订阅：连上先收到一份名单，名单变化后立即收到新的一份。
func TestAllowlistEventsPushChanges(t *testing.T) {
	h := newHub(t)
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequest("GET", srv.URL+"/v1/endpoints/home/allowlist/events", nil).WithContext(ctx)
	req.RequestURI = ""
	req.Header.Set("Authorization", "Bearer "+h.cfg.ReportToken)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	sc := bufio.NewScanner(res.Body)
	next := func() Allowlist {
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				return decodeAllowlist(t, []byte(data))
			}
		}
		t.Fatal("stream ended", sc.Err())
		return Allowlist{}
	}
	if first := next(); len(first.Entries) != 0 {
		t.Fatalf("expected empty list first: %+v", first)
	}
	if _, err := h.AddManual("203.0.113.7", ""); err != nil {
		t.Fatal(err)
	}
	if got := cidrs(next()); len(got) != 1 || got[0] != "203.0.113.7/32" {
		t.Fatalf("change not pushed: %v", got)
	}
}

// 默认有效期是 12 小时：设备换 IP 后，旧 IP 11 小时后仍在名单里，12 小时多一点后被清理。
// 管理员也可以用 RemoveDeviceIP 立即删掉某个旧 IP。
func TestOldDeviceIPKeptTwelveHoursAndManualRemove(t *testing.T) {
	if defaultClientIPTTL != 12*time.Hour {
		t.Fatalf("default TTL = %s, want 12h", defaultClientIPTTL)
	}
	h := newHub(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	token, _ := h.AddDevice("laptop")
	report := func(ip string) {
		t.Helper()
		if w := request(h, "POST", "/v1/endpoints/home/client-report", token, ip, ""); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	report("11.22.33.10")
	now = now.Add(5 * time.Second)
	report("11.22.33.11") // 换了 IP，之后一直从新 IP 上报

	// 11 小时后：旧 IP 还在。
	now = now.Add(11 * time.Hour)
	report("11.22.33.11")
	h.SweepAccess()
	if got := cidrs(h.Allowlist()); len(got) != 2 {
		t.Fatalf("old IP should be kept within 12h: %v", got)
	}
	// 再过 1 小时多：旧 IP 被清理，新 IP 保留。
	now = now.Add(time.Hour + time.Minute)
	report("11.22.33.11")
	h.SweepAccess()
	if got := cidrs(h.Allowlist()); len(got) != 1 || got[0] != "11.22.33.11/32" {
		t.Fatalf("old IP should expire after 12h: %v", got)
	}

	// 手动删除：立即生效；不存在的 IP 报 ErrIPNotFound；非法输入报 ErrInvalidCIDR。
	now = now.Add(5 * time.Second)
	report("11.22.33.12")
	devices, err := h.RemoveDeviceIP("11.22.33.11")
	if err != nil || len(devices) != 1 || devices[0] != "laptop" {
		t.Fatal(devices, err)
	}
	if got := cidrs(h.Allowlist()); len(got) != 1 || got[0] != "11.22.33.12/32" {
		t.Fatalf("manual remove not applied: %v", got)
	}
	if _, err := h.RemoveDeviceIP("11.22.33.11"); !errors.Is(err, ErrIPNotFound) {
		t.Fatal(err)
	}
	if _, err := h.RemoveDeviceIP("not-an-ip"); !errors.Is(err, ErrInvalidCIDR) {
		t.Fatal(err)
	}
}
