package channel

import (
	"errors"
	"fmt"
	"slices"

	"cnetwork/internal/config"
)

// 本文件是通道与配置的写操作。读操作在 manager.go。
//
// 所有写操作遵循同一个顺序：先在配置副本上校验，校验通过再落盘，
// 落盘成功才修改内存状态。这样配置文件与运行状态不会出现一方成功一方失败
// 的中间态 —— 尤其是端口冲突、非回环监听缺认证这类错误，
// 必须在真正动通道之前就被拦住。

// cloneConfig 深拷贝配置，避免在校验阶段污染当前生效的配置。
// Validate 会就地填充默认值，直接在 m.cfg 上做会留下改了一半的状态。
func (m *Manager) cloneConfig() config.Config {
	c := m.cfg
	c.Channels = slices.Clone(m.cfg.Channels)
	c.Interfaces = slices.Clone(m.cfg.Interfaces)
	return c
}

// notSavedError 标记「失败发生在落盘之前，配置一点没动」这一类错误。
//
// 它必须和「配置已经保存了、只是通道没起来」区分开。两者对用户的含义完全相反：
// 后者提示"已保存但启动失败"是对的，前者这么说会让用户以为改动生效了 ——
// 而配置文件根本没被碰过，下次重启又回到老样子。
//
// 只做标记，不改错误文案：文案本身（比如"必须配置 auth"）已经说清了原因。
type notSavedError struct{ err error }

func (e notSavedError) Error() string { return e.err.Error() }
func (e notSavedError) Unwrap() error { return e.err }

// IsNotSaved 报告这次失败是否发生在落盘之前，即配置完全没有变更。
// 控制面据此决定报成 4xx 错误还是"已保存但启动失败"的警告。
func IsNotSaved(err error) bool {
	var n notSavedError
	return errors.As(err, &n)
}

// commit 校验并落盘，成功后替换内存配置。
//
// 返回的错误一律裹上 notSavedError —— 走到这里失败就意味着配置没动。
func (m *Manager) commit(next config.Config) error {
	if err := next.Validate(); err != nil {
		return notSavedError{err}
	}
	if m.cfgPath != "" {
		if err := next.Save(m.cfgPath); err != nil {
			return notSavedError{err}
		}
	}
	m.cfg = next
	return nil
}

// AddChannel 新增一个通道。cc.Enabled 为 true 时立即启动。
func (m *Manager) AddChannel(cc config.Channel) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// 以下两种失败都发生在落盘之前，标记成 notSaved，
	// 免得控制面把它们报成"已创建但未启动"。
	if cc.ID == "" {
		return notSavedError{fmt.Errorf("通道 id 不能为空")}
	}
	if _, exists := m.channels[cc.ID]; exists {
		return notSavedError{fmt.Errorf("通道 %s 已存在", cc.ID)}
	}

	next := m.cloneConfig()
	next.Channels = append(next.Channels, cc)
	if err := m.commit(next); err != nil {
		return err
	}
	// commit 里的 Validate 会填默认值（listen、route 等），
	// 取回填充后的那一份，避免内存与配置文件不一致。
	saved := next.Channels[len(next.Channels)-1]

	ch := &channel{cfg: saved, status: StatusStopped}
	m.channels[saved.ID] = ch
	m.order = append(m.order, saved.ID)

	if saved.Enabled {
		if err := m.startLocked(ch); err != nil {
			ch.errMsg = err.Error()
			// 通道已创建成功，只是没起来 —— 返回错误让界面显示原因，
			// 但不回滚配置，否则用户改个网关还得重新填一遍表单。
			return fmt.Errorf("通道已创建但启动失败: %w", err)
		}
		ch.status = StatusRunning
	}
	return nil
}

// mergeAuth 决定一次修改之后，通道最终该用哪份认证凭据。
//
// old 是原有凭据，next 是本次请求带来的凭据，provided 表示请求里
// 出现过 auth 字段。返回值就是要写进配置的那一份。
//
// 规则：
//  1. 请求没提 auth                  -> 原样保留 old；
//  2. 提了但为空（用户名清空）        -> 取消认证，返回 nil；
//  3. 提了且填了新密码                -> 全用新的；
//  4. 提了、用户名没变、密码栏留空    -> 沿用 old 的密码。
//
// 第 4 条对应界面上密码框那句"留空则保持不变"：控制面从不把密码发给前端，
// 前端也就无从回填，只能在这里补上。
//
// 第 4 条特意要求用户名没变。换了用户名还套用旧密码，会让用户以为
// 自己换了一套凭据、实际密码根本没动，这种误解在对局域网开放的端口上很危险。
func mergeAuth(old, next *config.Auth, provided bool) *config.Auth {
	if !provided {
		return old
	}
	if next == nil || next.Username == "" {
		return nil
	}
	if next.Password != "" || next.PasswordFile != "" {
		return next
	}
	if old != nil && old.Username == next.Username {
		merged := *next
		merged.Password = old.Password
		merged.PasswordFile = old.PasswordFile
		return &merged
	}
	return next
}

// UpdateChannel 修改通道配置。运行中的通道会先停后启。
//
// authProvided 说明调用方这次有没有表达认证方面的意图：
//
//	false —— 请求里根本没提 auth，保留原有认证不动；
//	true  —— 请求里带了 auth，以 cc.Auth 为准（为 nil 即取消认证）。
//
// 这个区分是必需的。界面上编辑一个监听 0.0.0.0 的通道时，用户通常
// 只想改端口或 DNS，压根没碰认证那两栏；若把"没提"一律当成"没有认证"，
// 校验会立刻拦下来报「必须配置 auth」—— 而用户明明早就配过了。
// udpAdvertiseProvided 省略或为 false 时保留对外 IP，兼容旧客户端的编辑请求。
// 为 true 时允许通过空字符串明确清除该字段。
func (m *Manager) UpdateChannel(id string, cc config.Channel, authProvided bool, udpAdvertiseProvided ...bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	ch, ok := m.channels[id]
	if !ok {
		return notSavedError{fmt.Errorf("通道 %s 不存在", id)}
	}
	// 不允许改 ID：它是 order、channels 和配置三处的关联键，
	// 改名等价于删除再新建，让调用方显式做更清晰。
	if cc.ID != "" && cc.ID != id {
		return notSavedError{fmt.Errorf("不支持修改通道 id，请删除后重建")}
	}
	cc.ID = id

	next := m.cloneConfig()
	idx := slices.IndexFunc(next.Channels, func(c config.Channel) bool { return c.ID == id })
	if idx < 0 {
		return notSavedError{fmt.Errorf("配置中找不到通道 %s", id)}
	}
	// 凭据不回传，旧客户端也没有 UDP 对外地址字段，未提供时需保留。
	cc.Auth = mergeAuth(next.Channels[idx].Auth, cc.Auth, authProvided)
	// The monitoring switch has its own live-update API; ordinary edits preserve it.
	cc.DisableConnectionDetails = next.Channels[idx].DisableConnectionDetails
	if len(udpAdvertiseProvided) == 0 || !udpAdvertiseProvided[0] {
		cc.UDPAdvertiseIP = next.Channels[idx].UDPAdvertiseIP
	}
	next.Channels[idx] = cc
	if err := m.commit(next); err != nil {
		return err
	}
	saved := next.Channels[idx]

	if ch.server != nil || ch.entry != nil {
		if err := m.stopLocked(id); err != nil {
			return fmt.Errorf("停止旧通道失败: %w", err)
		}
	}
	ch.cfg = saved

	if saved.Enabled {
		if err := m.startLocked(ch); err != nil {
			ch.errMsg = err.Error()
			return fmt.Errorf("配置已保存但通道启动失败: %w", err)
		}
		ch.status = StatusRunning
		ch.errMsg = ""
	} else {
		ch.status = StatusStopped
		ch.errMsg = ""
	}
	return nil
}

// RemoveChannel 停止并删除通道。
func (m *Manager) RemoveChannel(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.channels[id]; !ok {
		return notSavedError{fmt.Errorf("通道 %s 不存在", id)}
	}

	// 先停：它会清理路由表和监听端口。
	// 顺序反过来的话，配置已删但路由规则还在，下次启动时槽位被占。
	if err := m.stopLocked(id); err != nil {
		return notSavedError{fmt.Errorf("停止通道失败: %w", err)}
	}

	next := m.cloneConfig()
	next.Channels = slices.DeleteFunc(next.Channels,
		func(c config.Channel) bool { return c.ID == id })
	if err := m.commit(next); err != nil {
		return err
	}

	delete(m.channels, id)
	m.order = slices.DeleteFunc(m.order, func(s string) bool { return s == id })
	return nil
}

// UpdateSettings 修改探测参数与网卡标注。
//
// 探测间隔的变更由 Run 循环通过 probeIntervalChanged 感知，
// 这里只负责落盘和更新内存配置。
func (m *Manager) UpdateSettings(probe config.Probe, interfaces []config.Interface) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	next := m.cloneConfig()
	next.Probe = probe
	if interfaces != nil {
		next.Interfaces = interfaces
	}
	if err := m.commit(next); err != nil {
		return err
	}

	// 网卡标注变了，已运行通道缓存的 label/quota 也要刷新，
	// 否则界面上的配额和 metered 标记会停留在旧值。
	for _, id := range m.order {
		ch := m.channels[id]
		if ch.iface.Name != "" {
			ch.label, _ = m.cfg.LabelFor(ch.iface.USB, ch.iface.MAC, ch.iface.Name)
		}
	}

	select {
	case m.settingsChanged <- struct{}{}:
	default: // 已有待处理的通知，丢弃即可
	}
	return nil
}

// UpdateMTProto 修改并保存 MTProto 入口配置，返回校验后（已填好默认值）的配置。
//
// 只负责校验和落盘，不负责启动/停止入口 —— 入口由 mtproto.Service 管理，
// 调用方（控制面）拿到返回值后再交给 Service.Apply。
// 放在 Manager 里是因为配置文件只有它一个写入者：通道和 MTProto 写在同一个
// 文件里，分两处各写各的会互相覆盖。
// 端口和通道冲突、密钥格式错误等都会在这里被拦下，此时配置文件完全没动。
func (m *Manager) UpdateMTProto(mt config.MTProto) (config.MTProto, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	next := m.cloneConfig()
	next.MTProto = mt
	if err := m.commit(next); err != nil {
		return config.MTProto{}, err
	}
	return m.cfg.MTProto, nil
}

// UpdateAccessControl 修改并保存来源 IP 白名单（访问控制）配置，返回保存后的配置。
//
// 和 UpdateMTProto 一样只负责校验和落盘（配置文件只有 Manager 一个写入者），
// 让白名单立即生效由调用方（控制面）拿到返回值后交给访问控制器去做。
// 校验失败（条目非法、启用了却没有任何放行来源）时配置文件完全没动，错误带 notSaved 标记。
func (m *Manager) UpdateAccessControl(ac config.AccessControl) (config.AccessControl, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	next := m.cloneConfig()
	// cloneConfig 是浅拷贝：复制一份 Static，避免和调用方、旧配置共用同一个底层数组。
	ac.Static = append([]config.StaticEntry(nil), ac.Static...)
	next.AccessControl = ac
	if err := m.commit(next); err != nil {
		return config.AccessControl{}, err
	}
	return m.cfg.AccessControl, nil
}
