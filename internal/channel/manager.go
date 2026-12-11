// Package channel 管理通道的生命周期：解析网卡、建立路由表、启动代理、
// 定期探测出口与采样流量。
package channel

import (
	"context"
	"fmt"
	"log"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"cnetwork/internal/access"
	"cnetwork/internal/addressreport"
	"cnetwork/internal/advertise"
	"cnetwork/internal/config"
	"cnetwork/internal/netif"
	"cnetwork/internal/probe"
	"cnetwork/internal/proxy"
	"cnetwork/internal/route"
	"cnetwork/internal/traffic"
)

// Status 是通道的运行状态。
type Status string

const (
	StatusStopped     Status = "stopped"
	StatusRunning     Status = "running"
	StatusUnavailable Status = "unavailable" // 网卡不存在或已拔出
	StatusError       Status = "error"
)

// State 是通道对外暴露的完整状态。
type State struct {
	AddressReport      *addressreport.Status `json:"addressReport,omitempty"`
	ID                 string                `json:"id"`
	Status             Status                `json:"status"`
	Error              string                `json:"error,omitempty"`
	Listen             string                `json:"listen"`
	Port               int                   `json:"port"`
	UDPAdvertiseIP     string                `json:"udpAdvertiseIP"`
	UDPAdvertiseStatus *advertise.Status     `json:"udpAdvertiseStatus,omitempty"`
	HasAuth            bool                  `json:"hasAuth"`
	// AuthUser 是认证用户名。
	//
	// 用户名不是机密 —— 它本来就要原样填进客户端（Clash / v2rayN）的配置里。
	// 暴露它是为了让编辑表单能预填真实值：此前表单里填的是占位串 "(已配置)"，
	// 用户看不到自己配的是什么，也无法只改密码不改用户名。
	// 密码始终不出控制面。
	AuthUser string         `json:"authUser,omitempty"`
	Bind     string         `json:"bind"` // 匹配条件的可读形式
	Iface    *IfaceState    `json:"iface,omitempty"`
	Route    *route.Entry   `json:"route,omitempty"`
	Probe    *probe.Result  `json:"probe,omitempty"`
	Stats    proxy.Snapshot `json:"stats"`
	Traffic  *TrafficState  `json:"traffic,omitempty"`
}

// IfaceState 是通道绑定网卡的当前信息。
type IfaceState struct {
	Name    string   `json:"name"`
	USB     string   `json:"usb,omitempty"`
	Driver  string   `json:"driver,omitempty"`
	IPv4    []string `json:"ipv4"`
	Gateway string   `json:"gateway"`
	DNS     []string `json:"dns"`
	HasIPv6 bool     `json:"hasIPv6"`
	Label   string   `json:"label,omitempty"`
	Kind    string   `json:"kind,omitempty"`
	// HasDefaultRoute 表示这张网卡持有系统默认路由。
	HasDefaultRoute bool `json:"hasDefaultRoute"`
}

// TrafficState 是网卡级流量与配额。
type TrafficState struct {
	// PeriodRx/PeriodTx 是当前**账单周期**的流量，起止跟着 billingDay 走。
	PeriodRx uint64 `json:"periodRx"`
	PeriodTx uint64 `json:"periodTx"`

	// DayRx/DayTx 是今天的流量，本地时区每天 00:00 归零重算。
	DayRx uint64 `json:"dayRx"`
	DayTx uint64 `json:"dayTx"`

	// MonthRx/MonthTx 是本**自然月**的流量。
	//
	// 账单起始日不是 1 号时，它和 PeriodRx/PeriodTx 不是一回事，
	// 所以界面上分开显示：一个对应"这个月用了多少"的直觉，
	// 一个对应运营商实际结算的那个区间。
	MonthRx uint64 `json:"monthRx"`
	MonthTx uint64 `json:"monthTx"`

	Quota     uint64 `json:"quota,omitempty"`
	WarnAt    int    `json:"warnAt,omitempty"`
	Resets    int    `json:"resets"`
	PeriodEnd string `json:"periodEnd,omitempty"`
}

type channel struct {
	cfg    config.Channel
	server *proxy.Server
	entry  *route.Entry
	iface  netif.Interface
	label  config.Interface
	status Status
	errMsg string
	last   *probe.Result
}

// Manager 管理全部通道。
type Manager struct {
	addressReport addressreport.Status
	mu            sync.RWMutex
	cfg           config.Config
	channels      map[string]*channel
	order         []string
	store         *traffic.Store
	cfgPath       string

	// 网卡发现和路由自检是只读的系统边界；测试可提供确定的拔插快照。
	listIfaces func() ([]netif.Interface, error)
	checkRoute func(string, string) error

	// settingsChanged 让 Run 循环感知探测间隔的变更，无需重启 daemon。
	settingsChanged chan struct{}

	// accessGate 是来源 IP 白名单，nil 表示不启用。启动时由 SetAccessGate 设置一次，
	// 之后每个新启动的通道都会带上它。
	accessGate *access.Gate

	stopOnce sync.Once
	done     chan struct{}
}

// SetAccessGate 设置来源 IP 白名单，必须在 StartEnabled 之前调用。
// 传 nil 表示不启用访问控制。已经在运行的通道不受影响（启动时只调用一次，不存在这种情况）。
func (m *Manager) SetAccessGate(g *access.Gate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accessGate = g
}

// New 依据配置创建管理器。cfgPath 为空时所有写操作只改内存不落盘。
func New(cfg config.Config, store *traffic.Store, cfgPath string) *Manager {
	m := &Manager{
		cfg:             cfg,
		channels:        map[string]*channel{},
		store:           store,
		cfgPath:         cfgPath,
		listIfaces:      netif.List,
		checkRoute:      route.Check,
		settingsChanged: make(chan struct{}, 1),
		done:            make(chan struct{}),
	}
	for _, cc := range cfg.Channels {
		m.channels[cc.ID] = &channel{cfg: cc, status: StatusStopped}
		m.order = append(m.order, cc.ID)
	}
	return m
}

// StartEnabled 启动配置中标记为 enabled 的通道。
// 单个通道失败不影响其他通道，错误记录在各自状态里。
func (m *Manager) StartEnabled() {
	m.mu.RLock()
	ids := make([]string, 0, len(m.order))
	for _, id := range m.order {
		if m.channels[id].cfg.Enabled {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()

	for _, id := range ids {
		if err := m.Start(id); err != nil {
			log.Printf("[%s] 启动失败: %v", id, err)
		}
	}
}

// Start 启动一个通道。
func (m *Manager) Start(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	ch, ok := m.channels[id]
	if !ok {
		return fmt.Errorf("通道 %s 不存在", id)
	}
	if ch.status == StatusRunning {
		return nil
	}

	if err := m.startLocked(ch); err != nil {
		ch.errMsg = err.Error()
		return err
	}
	ch.status = StatusRunning
	ch.errMsg = ""
	return nil
}

func (m *Manager) startLocked(ch *channel) error {
	// 不可用或失败状态也可能遗留资源，启动前先完成清理。
	if ch.server != nil || ch.entry != nil {
		if err := m.stopLocked(ch.cfg.ID); err != nil {
			ch.status = StatusError
			return err
		}
	}
	list, err := m.listIfaces()
	if err != nil {
		ch.status = StatusUnavailable
		return err
	}
	it, err := matchIface(ch.cfg.Bind, list)
	if err != nil {
		ch.status = StatusUnavailable
		return err
	}
	return m.startOnInterfaceLocked(ch, it)
}

func (m *Manager) startOnInterfaceLocked(ch *channel, it netif.Interface) error {
	ch.status = StatusError // 任一步失败都不能显示为运行中。
	ch.iface = it
	ch.label, _ = m.cfg.LabelFor(it.USB, it.MAC, it.Name)
	ch.last = nil

	dns := ch.cfg.DNS
	if len(dns) == 0 {
		dns = it.DNS
	}
	if len(dns) == 0 {
		// 不静默回落到系统 DNS：那会用另一张网卡视角解析，
		// 轻则连错 CDN，重则拿到只在原网络有效的 NAT64 地址。
		return fmt.Errorf("网卡 %s 无可用 DNS，请在通道配置中显式指定 dns", it.Name)
	}
	// 在创建路由前读取凭据，避免密码文件不可读时遗留路由。
	pass, err := ch.cfg.Auth.Resolve()
	if err != nil {
		return err
	}
	user := ""
	if ch.cfg.Auth != nil {
		user = ch.cfg.Auth.Username
	}

	// 路由表：没有默认路由的网卡必须建表，否则 SO_BINDTODEVICE 之后
	// 内核会把公网目标当直连去 ARP。
	need := ch.cfg.Route == "always" || (ch.cfg.Route != "never" && !it.HasDefaultRoute)
	if need {
		e, err := route.Ensure(it.Name, it.Gateway)
		if err != nil {
			return err
		}
		ch.entry = &e
	}
	if err := m.checkRoute(it.Name, ""); err != nil {
		if ch.entry != nil {
			_ = route.Remove(it.Name)
			ch.entry = nil
		}
		return err
	}

	srv := &proxy.Server{
		ID:             ch.cfg.ID,
		Listen:         net.JoinHostPort(ch.cfg.Listen, strconv.Itoa(ch.cfg.Port)),
		Dialer:         proxy.NewDialer(it.Name, it.Index, len(it.IPv6) > 0, dns, 10*time.Second),
		Username:       user,
		Password:       pass,
		UDPAdvertiseIP: ch.cfg.UDPAdvertiseIP,
		Gate:           m.accessGate,
	}
	srv.SetConnectionDetails(!ch.cfg.DisableConnectionDetails)
	if m.addressReport.Enabled && m.addressReport.Port == ch.cfg.Port && m.addressReport.IP != "" {
		if err := srv.SetDynamicAdvertiseIP(m.addressReport.IP); err != nil {
			return err
		}
	}
	if err := srv.Start(); err != nil {
		if ch.entry != nil {
			_ = route.Remove(it.Name)
			ch.entry = nil
		}
		return err
	}
	ch.server = srv
	return nil
}

// Stop 停止一个通道并清理它建立的路由表。
func (m *Manager) Stop(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked(id)
}

func (m *Manager) stopLocked(id string) error {
	ch, ok := m.channels[id]
	if !ok {
		return fmt.Errorf("通道 %s 不存在", id)
	}
	var firstErr error
	if ch.server != nil {
		// 宽限期只给 800ms。这段等待是在写锁里发生的，期间所有状态查询
		// （GET /v1/channels）都被挡住，界面会表现为"点了停用之后卡住不动"。
		// 800ms 足够正常请求收尾，到点未结束的由 Stop 强制断开。
		ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
		if err := ch.server.Stop(ctx); err != nil {
			firstErr = err
		}
		cancel()
		ch.server = nil
	}
	if ch.entry != nil {
		if err := route.Remove(ch.entry.Iface); err != nil && firstErr == nil {
			firstErr = err
		}
		ch.entry = nil
	}
	ch.status = StatusStopped
	return firstErr
}

// StopAll 停止全部通道，用于 daemon 退出。
func (m *Manager) StopAll() {
	m.stopOnce.Do(func() { close(m.done) })

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.order {
		if err := m.stopLocked(id); err != nil {
			log.Printf("[%s] 停止时出错: %v", id, err)
		}
	}
}

// List 返回全部通道的状态快照。
func (m *Manager) List() []State {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]State, 0, len(m.order))
	for _, id := range m.order {
		out = append(out, m.stateLocked(m.channels[id]))
	}
	return out
}

// Get 返回单个通道状态。
func (m *Manager) Get(id string) (State, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	ch, ok := m.channels[id]
	if !ok {
		return State{}, fmt.Errorf("通道 %s 不存在", id)
	}
	return m.stateLocked(ch), nil
}

func (m *Manager) stateLocked(ch *channel) State {
	st := State{
		ID:             ch.cfg.ID,
		Status:         ch.status,
		Error:          ch.errMsg,
		Listen:         ch.cfg.Listen,
		Port:           ch.cfg.Port,
		UDPAdvertiseIP: ch.cfg.UDPAdvertiseIP,
		HasAuth:        ch.cfg.Auth != nil && ch.cfg.Auth.Username != "",
		Bind:           ch.cfg.Bind.String(),
		Route:          ch.entry,
		Probe:          ch.last,
	}
	if m.addressReport.Enabled && m.addressReport.Port == ch.cfg.Port {
		report := m.addressReport
		st.AddressReport = &report
	}
	if ch.cfg.Auth != nil {
		st.AuthUser = ch.cfg.Auth.Username
	}
	if ch.server != nil {
		st.Stats = ch.server.Snapshot()
		st.UDPAdvertiseStatus = ch.server.UDPAdvertiseStatus()
	}
	if ch.iface.Name != "" {
		st.Iface = &IfaceState{
			Name:            ch.iface.Name,
			USB:             ch.iface.USB,
			Driver:          ch.iface.Driver,
			IPv4:            ch.iface.IPv4,
			Gateway:         ch.iface.Gateway,
			DNS:             ch.iface.DNS,
			HasIPv6:         len(ch.iface.IPv6) > 0,
			Label:           ch.label.Label,
			Kind:            string(ch.label.Kind),
			HasDefaultRoute: ch.iface.HasDefaultRoute,
		}
		st.Traffic = m.trafficLocked(ch)
	}
	return st
}

func (m *Manager) trafficLocked(ch *channel) *TrafficState {
	if m.store == nil {
		return nil
	}
	key := trafficKey(ch.iface)
	day := 1
	var quota uint64
	warn := 0
	if ch.label.Quota != nil {
		day = ch.label.Quota.BillingDay
		quota = uint64(ch.label.Quota.Monthly)
		warn = ch.label.Quota.WarnAt
	}

	p := m.store.Current(key, day)
	today := m.store.Today(key)
	month := m.store.Month(key)
	ts := &TrafficState{
		PeriodRx: p.Rx,
		PeriodTx: p.Tx,
		DayRx:    today.Rx,
		DayTx:    today.Tx,
		MonthRx:  month.Rx,
		MonthTx:  month.Tx,
		Quota:    quota,
		WarnAt:   warn,
	}
	if c, ok := m.store.Get(key); ok {
		ts.Resets = c.Resets
	}
	_, end := traffic.PeriodRange(time.Now(), day)
	ts.PeriodEnd = end.Format("2006-01-02")
	return ts
}

// Probe 立即探测指定通道的公网出口。
//
// 优先通过通道自己的代理端口发起（验证完整链路），
// 失败时退回直接绑定网卡再试，用于区分"网卡不通"和"代理逻辑有问题"。
func (m *Manager) Probe(ctx context.Context, id string) (probe.Result, error) {
	m.mu.RLock()
	ch, ok := m.channels[id]
	if !ok {
		m.mu.RUnlock()
		return probe.Result{}, fmt.Errorf("通道 %s 不存在", id)
	}
	srv := ch.server
	it := ch.iface
	dns := ch.cfg.DNS
	user, pass := "", ""
	if ch.cfg.Auth != nil {
		user = ch.cfg.Auth.Username
		pass, _ = ch.cfg.Auth.Resolve()
	}
	endpoint := m.cfg.Probe.Endpoint
	timeout := m.cfg.Probe.Timeout.Std()
	m.mu.RUnlock()

	if len(dns) == 0 {
		dns = it.DNS
	}

	var result probe.Result
	var err error

	if srv != nil {
		result, err = probe.ViaProxy(ctx, srv.Addr(), user, pass, endpoint, timeout)
		if err == nil {
			m.recordProbe(id, result)
			return result, nil
		}
	}

	if it.Name == "" {
		return probe.Result{}, fmt.Errorf("通道 %s 未绑定到具体网卡", id)
	}
	d := proxy.NewDialer(it.Name, it.Index, len(it.IPv6) > 0, dns, timeout)
	direct, derr := probe.ViaDialer(ctx, d.DialContext, endpoint, timeout)
	if derr != nil {
		if err != nil {
			return probe.Result{}, fmt.Errorf("经代理和直接绑定均失败: 代理=%v; 直接=%w", err, derr)
		}
		return probe.Result{}, derr
	}
	m.recordProbe(id, direct)
	return direct, nil
}

func (m *Manager) recordProbe(id string, r probe.Result) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ch, ok := m.channels[id]; ok {
		ch.last = &r
	}
}

// Run 启动后台任务：定期采样流量、定期探测出口、感知网卡变化。
// 阻塞直到 ctx 取消或 StopAll 被调用。
func (m *Manager) Run(ctx context.Context) {
	probeTick := time.NewTicker(m.cfg.Probe.Interval.Std())
	defer probeTick.Stop()
	// 流量采样比探测频繁得多：读 /sys 不耗流量也不耗时，
	// 采样密一点能减少计数器重置时的丢失量。
	sampleTick := time.NewTicker(20 * time.Second)
	defer sampleTick.Stop()
	saveTick := time.NewTicker(2 * time.Minute)
	defer saveTick.Stop()

	m.sample()
	m.probeAll(ctx)

	for {
		select {
		case <-ctx.Done():
			m.flush()
			return
		case <-m.done:
			m.flush()
			return
		case <-sampleTick.C:
			m.sample()
			m.refreshIfaces()
		case <-probeTick.C:
			m.probeAll(ctx)
		case <-saveTick.C:
			m.flush()
		case <-m.settingsChanged:
			// 探测间隔改了就换一个 ticker，不必重启 daemon
			m.mu.RLock()
			iv := m.cfg.Probe.Interval.Std()
			m.mu.RUnlock()
			probeTick.Reset(iv)
			log.Printf("探测间隔已更新为 %v", iv)
		}
	}
}

// sample 采样所有已绑定网卡的流量计数器。
func (m *Manager) sample() {
	if m.store == nil {
		return
	}
	ifaces, err := netif.List()
	if err != nil {
		return
	}

	m.mu.RLock()
	days := map[string]int{}
	for _, id := range m.order {
		ch := m.channels[id]
		day := 1
		if ch.label.Quota != nil {
			day = ch.label.Quota.BillingDay
		}
		if ch.iface.Name != "" {
			days[ch.iface.Name] = day
		}
	}
	m.mu.RUnlock()

	for _, it := range ifaces {
		if it.IsLoopback() {
			continue
		}
		day, ok := days[it.Name]
		if !ok {
			day = 1
		}
		m.store.Record(traffic.Sample{
			Key: trafficKey(it),
			Rx:  it.RxBytes,
			Tx:  it.TxBytes,
		}, day)
	}
}

// refreshIfaces 刷新各通道绑定网卡的当前信息，感知拔出与重新插入。
func (m *Manager) refreshIfaces() {
	m.mu.Lock()
	defer m.mu.Unlock()
	list, listErr := m.listIfaces()

	for _, id := range m.order {
		ch := m.channels[id]
		if ch.status == StatusStopped {
			continue
		}
		it, err := matchIface(ch.cfg.Bind, list)
		if listErr != nil {
			err = listErr
		}
		if err != nil {
			if ch.status != StatusUnavailable || ch.errMsg != err.Error() {
				log.Printf("[%s] 绑定网卡已不可用: %v", id, err)
			}
			// 关闭旧的绑定 socket，避免 Windows 重用接口索引后误走另一出口。
			if stopErr := m.stopLocked(id); stopErr != nil {
				log.Printf("[%s] 清理旧通道失败: %v", id, stopErr)
			}
			ch.status = StatusUnavailable
			ch.errMsg = err.Error()
			ch.last = nil
			continue
		}
		if ch.server != nil && ch.status == StatusRunning && !egressChanged(ch.cfg, ch.iface, it) {
			ch.iface = it
			ch.label, _ = m.cfg.LabelFor(it.USB, it.MAC, it.Name)
			continue
		}
		// Dialer 的接口索引、DNS 和 IPv6 能力在创建时固定，不能只改 UI 快照。
		previousError := ch.errMsg
		if err := m.stopLocked(id); err != nil {
			ch.status, ch.errMsg = StatusError, err.Error()
			continue
		}
		if err := m.startOnInterfaceLocked(ch, it); err != nil {
			ch.errMsg = err.Error()
			if previousError != ch.errMsg {
				log.Printf("[%s] 重建通道失败: %v", id, err)
			}
			continue
		}
		ch.status, ch.errMsg = StatusRunning, ""
		log.Printf("[%s] 已按当前出口信息重建通道: %s（索引 %d）", id, it.Name, it.Index)
	}
}

func egressChanged(cfg config.Channel, before, after netif.Interface) bool {
	return before.Name != after.Name || before.Index != after.Index || before.MAC != after.MAC ||
		before.Gateway != after.Gateway ||
		(cfg.Route == "auto" && before.HasDefaultRoute != after.HasDefaultRoute) ||
		!sameAddresses(before.IPv4, after.IPv4) || !sameAddresses(before.IPv6, after.IPv6) ||
		(len(cfg.DNS) == 0 && !slices.Equal(before.DNS, after.DNS))
}

func sameAddresses(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func (m *Manager) probeAll(ctx context.Context) {
	m.mu.RLock()
	ids := make([]string, 0, len(m.order))
	for _, id := range m.order {
		if m.channels[id].status == StatusRunning {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()

	for _, id := range ids {
		c, cancel := context.WithTimeout(ctx, m.cfg.Probe.Timeout.Std()+5*time.Second)
		if _, err := m.Probe(c, id); err != nil {
			log.Printf("[%s] 探测失败: %v", id, err)
		}
		cancel()
	}
}

func (m *Manager) flush() {
	if m.store == nil {
		return
	}
	if err := m.store.Save(); err != nil {
		log.Printf("保存流量数据失败: %v", err)
	}
}

// Config 返回当前配置副本。
func (m *Manager) Config() config.Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// matchIface 按最高优先级的匹配条件定位网卡（usb > mac > ifname）。
// 指定设备缺失时不能退回较弱条件，以免复用的名称指向另一张网卡。
func matchIface(match config.Match, list []netif.Interface) (netif.Interface, error) {
	for _, it := range list {
		var matches bool
		switch {
		case match.USB != "":
			matches = strings.EqualFold(it.USB, match.USB)
		case match.MAC != "":
			matches = strings.EqualFold(it.MAC, match.MAC)
		case match.Ifname != "":
			matches = it.Name == match.Ifname
		}
		if !matches {
			continue
		}
		if !it.Up || it.Index <= 0 || it.IsLoopback() || len(it.IPv4)+len(it.IPv6) == 0 {
			return netif.Interface{}, fmt.Errorf("网卡 %s 不可用：需已启用并取得 IP 地址", it.Name)
		}
		return it, nil
	}
	return netif.Interface{}, fmt.Errorf("未找到匹配 %s 的网卡", match)
}

// trafficKey 为网卡生成稳定的流量统计键。
//
// 优先用 USB vid:pid：接口名 enx<mac> 会随 MAC 随机化而改变，
// 用它做键会导致每次插拔都从零开始统计。
func trafficKey(it netif.Interface) string {
	if it.USB != "" {
		return "usb:" + it.USB
	}
	return "if:" + it.Name
}
