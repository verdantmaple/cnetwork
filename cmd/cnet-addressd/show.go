package main

// 本文件实现 -show 命令：把「cnetwork 当前公网地址」和「访问白名单」合成一页给人看的中文总览。
//
// 数据来自本机 admin.sock 上已有的两个管理接口（GET /status、GET /access），不新增接口；
// -status / -access 仍然输出原始 JSON，方便脚本处理。
// 时间一律按北京时间显示（文件头导入了 time/tzdata，不依赖服务器装没装时区数据）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	// 内嵌时区数据：-show 固定按北京时间显示，不依赖服务器的系统时区和 tzdata 包。
	_ "time/tzdata"

	"cnetwork/internal/addresshub"
)

// beijing 是北京时间时区。加载失败（理论上不会，已内嵌时区数据）时退回固定 +08:00。
var beijing = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

// showTime 把时间格式化成「2026-11-17 10:24:05」（北京时间）。零值显示为「-」。
func showTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.In(beijing).Format("2006-01-02 15:04:05")
}

// showAgo 把时间差格式化成「3 秒前」「5 分钟前」「2 小时前」这类大致说法。
func showAgo(t, now time.Time) string {
	if t.IsZero() {
		return "从未"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d 秒前", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%.1f 小时前", d.Hours())
	default:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	}
}

// showLeft 把剩余时间格式化成「还剩 11.5 小时」「还剩 20 分钟」。已过期（等待清理）显示「即将移除」。
func showLeft(d time.Duration) string {
	switch {
	case d <= 0:
		return "即将移除"
	case d < time.Hour:
		return fmt.Sprintf("还剩 %d 分钟", int(d/time.Minute)+1)
	default:
		return fmt.Sprintf("还剩 %.1f 小时", d.Hours())
	}
}

// showOverview 打印总览。
//
// 失败：连不上 admin.sock（服务没运行、没用 sudo）或返回内容无法解析时返回错误。
func showOverview(cfg addresshub.Config) error {
	// 第一部分：cnetwork 当前地址（GET /status）。
	statusData, err := adminRequest(cfg, http.MethodGet, "/status", nil)
	if err != nil {
		return err
	}
	var snap addresshub.Snapshot
	if err := json.Unmarshal(statusData, &snap); err != nil {
		return fmt.Errorf("cannot parse /status: %w", err)
	}
	// 第二部分：白名单（GET /access）。
	accessData, err := adminRequest(cfg, http.MethodGet, "/access", nil)
	if err != nil {
		return err
	}
	var view addresshub.AccessView
	if err := json.Unmarshal(accessData, &view); err != nil {
		return fmt.Errorf("cannot parse /access: %w", err)
	}
	now := time.Now()
	ttl := time.Duration(view.Effective.TTLSeconds) * time.Second

	fmt.Printf("cnet-addressd 状态总览（北京时间 %s）\n\n", showTime(now))

	// ── cnetwork 当前公网地址 ──
	fmt.Printf("■ cnetwork 公网入口（地址入口 %s）\n", snap.Endpoint)
	if snap.IP == "" {
		fmt.Println("  还没有地址：cnetwork 从未上报过，也没有手动设置过。")
	} else {
		online := "离线（超过 30 秒没收到 cnetwork 的上报，地址保留为最后一次的值）"
		if snap.Online {
			online = "在线"
		}
		fmt.Printf("  当前地址：%s:%d   %s\n", snap.IP, snap.Port, online)
		fmt.Printf("  最后上报：%s（%s）\n", showTime(snap.LastSeen), showAgo(snap.LastSeen, now))
		fmt.Printf("  此 IP 生效于：%s   地址版本：%d", showTime(snap.UpdatedAt), snap.Version)
		if snap.Manual {
			fmt.Print("   （手动设置，cnetwork 下次上报会覆盖）")
		}
		fmt.Println()
	}
	fmt.Println()

	// ── 使用端设备 ──
	fmt.Printf("■ 使用端设备（%d 台；某个 IP 超过 %s没再上报就移出白名单）\n", len(view.Devices), showDuration(ttl))
	if len(view.Devices) == 0 {
		fmt.Println("  还没有登记设备。登记：sudo cnet-addressd -device-add 名字")
	}
	for _, d := range view.Devices {
		fmt.Printf("  %s（登记于 %s）\n", d.Name, showTime(d.CreatedAt))
		if len(d.IPs) == 0 {
			fmt.Println("      没有 IP：从未上报过，或旧 IP 已全部过期")
			continue
		}
		// 最近上报的排在前面：第一行就是这台设备当前的出口 IP。
		type seenIP struct {
			ip   string
			last time.Time
		}
		var list []seenIP
		for ip, t := range d.IPs {
			list = append(list, seenIP{ip, t})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].last.After(list[j].last) })
		// 只有最近那个 IP 的上报时间严格晚于其他 IP 时，才能确定它是「当前」IP。
		// 服务器重启后所有已保存 IP 的上报时间都被重置成同一时刻，这时分不出谁是当前，就都不标。
		haveCurrent := len(list) == 1 || list[0].last.After(list[1].last)
		for i, s := range list {
			mark := "     "
			if haveCurrent && i == 0 {
				mark = "当前 "
			} else if haveCurrent {
				mark = "旧 IP"
			}
			fmt.Printf("      %-15s  %s  最后上报 %s（%s），%s\n", s.ip, mark, showTime(s.last), showAgo(s.last, now), showLeft(s.last.Add(ttl).Sub(now)))
		}
	}
	fmt.Println()

	// ── 手动条目 ──
	fmt.Printf("■ 手动条目（%d 条，永久有效，直到手动删除）\n", len(view.Manual))
	if len(view.Manual) == 0 {
		fmt.Println("  没有。添加：sudo cnet-addressd -allow-add 1.2.3.4 -note 备注")
	}
	for _, m := range view.Manual {
		note := m.Note
		if note == "" {
			note = "（无备注）"
		}
		fmt.Printf("  %-18s  %s  添加于 %s\n", m.CIDR, note, showTime(m.AddedAt))
	}
	fmt.Println()

	// ── 汇总 ──
	fmt.Printf("■ 此刻推送给 cnetworkd 的白名单：共 %d 条（名单版本 %d）\n", len(view.Effective.Entries), view.Effective.Version)
	var cidrs []string
	for _, e := range view.Effective.Entries {
		cidrs = append(cidrs, e.CIDR)
	}
	if len(cidrs) > 0 {
		fmt.Printf("  %s\n", strings.Join(cidrs, "  "))
	}
	fmt.Println()

	// ── 修改方法提示 ──
	fmt.Println("修改（都要 sudo）：")
	fmt.Println("  cnet-addressd -set-ip 1.2.3.4               手动设置 cnetwork 地址（cnetwork 下次上报会覆盖）")
	fmt.Println("  cnet-addressd -allow-add 1.2.3.4 -note 备注  加手动条目（也可以是网段 1.2.3.0/24）")
	fmt.Println("  cnet-addressd -allow-remove 1.2.3.4          删手动条目")
	fmt.Println("  cnet-addressd -device-ip-remove 1.2.3.4      立即删掉某个设备 IP，不等它过期")
	fmt.Println("  cnet-addressd -device-add 名字 / -device-remove 名字   登记 / 删除设备")
	return nil
}

// showDuration 把有效期显示成「12 小时」「10 分钟」「45 秒」。
func showDuration(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return fmt.Sprintf("%d 小时", int(d/time.Hour))
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	default:
		return fmt.Sprintf("%d 秒", int(d/time.Second))
	}
}
