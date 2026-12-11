package traffic

import (
	"path/filepath"
	"testing"
	"time"
)

// total 返回收发合计。
//
// 不直接用 Period.Total()：那是指针方法，而 Today/Month 返回的是值，
// 函数返回值不可寻址，编译不过。
func total(p Period) uint64 { return p.Rx + p.Tx }

// TestDayAndMonthBuckets 覆盖日档与自然月的累加。
//
// 重点是它们与账单周期各算各的：账单起始日设成 15，
// "今日"和"本月"仍然按自然日、自然月走。
func TestDayAndMonthBuckets(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "traffic.json"))
	if err != nil {
		t.Fatalf("打开存储: %v", err)
	}

	const key = "usb:1234:5678"
	const billingDay = 15

	// 第一次采样只建基线，不计入统计 —— 否则会把设备启用至今的
	// 历史流量一次性算进来。
	s.Record(Sample{Key: key, Rx: 1000, Tx: 500}, billingDay)
	if got := total(s.Today(key)); got != 0 {
		t.Errorf("首次采样应只建基线，今日流量应为 0，得到 %d", got)
	}

	// 之后的增量才计数
	s.Record(Sample{Key: key, Rx: 3000, Tx: 1500}, billingDay)
	if got := total(s.Today(key)); got != 3000 {
		t.Errorf("今日流量应为 3000（2000 收 + 1000 发），得到 %d", got)
	}
	if got := total(s.Month(key)); got != 3000 {
		t.Errorf("本月流量应为 3000，得到 %d", got)
	}

	// 计数器归零（网卡重新插拔）后，当前读数本身就是增量
	s.Record(Sample{Key: key, Rx: 100, Tx: 50}, billingDay)
	if got := total(s.Today(key)); got != 3150 {
		t.Errorf("计数器重置后应继续累加到 3150，得到 %d", got)
	}
	if c, _ := s.Get(key); c.Resets != 1 {
		t.Errorf("应记录 1 次计数器重置，得到 %d", c.Resets)
	}

	// 账单周期与自然月是两套分档，互不干扰
	c, _ := s.Get(key)
	if len(c.Days) != 1 {
		t.Errorf("应只有今天一个日档，得到 %d 个", len(c.Days))
	}
	if _, ok := c.Days[DayKey(time.Now())]; !ok {
		t.Errorf("日档的键应是今天，得到 %v", c.Days)
	}
	if _, ok := c.Periods[PeriodKey(time.Now(), billingDay)]; !ok {
		t.Errorf("账单周期档缺失，得到 %v", c.Periods)
	}
}

// TestPruneDays 确认日档不会无限增长。
//
// 它每天新增一条，而 traffic.json 每次落盘都要整体序列化，
// 不清理的话文件会一直变大。
func TestPruneDays(t *testing.T) {
	now := time.Now()
	days := map[string]*Period{
		DayKey(now):                     {Rx: 1},
		DayKey(now.AddDate(0, 0, -1)):   {Rx: 1}, // 昨天，保留
		DayKey(now.AddDate(0, 0, -61)):  {Rx: 1}, // 仍在保留期内
		DayKey(now.AddDate(0, 0, -100)): {Rx: 1}, // 过期，删除
		DayKey(now.AddDate(0, 0, -365)): {Rx: 1}, // 过期，删除
	}
	pruneDays(days, now)

	if len(days) != 3 {
		t.Errorf("应保留 3 条日档，得到 %d 条: %v", len(days), days)
	}
	if _, ok := days[DayKey(now.AddDate(0, 0, -100))]; ok {
		t.Error("100 天前的日档应被清掉")
	}
	if _, ok := days[DayKey(now)]; !ok {
		t.Error("今天的日档不该被清掉")
	}
}

// TestMonthIgnoresOtherMonths 确认本月合计不会把别的月份算进来。
func TestMonthIgnoresOtherMonths(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "traffic.json"))
	if err != nil {
		t.Fatalf("打开存储: %v", err)
	}

	const key = "if:ens33"
	now := time.Now()

	// 直接构造跨月的日档 —— 靠 Record 造需要改系统时间，做不到。
	s.data[key] = &Counter{
		Key:     key,
		Periods: map[string]*Period{},
		Days: map[string]*Period{
			DayKey(now):                   {Rx: 100, Tx: 50},
			DayKey(now.AddDate(0, -1, 0)): {Rx: 999999, Tx: 999999}, // 上个月，不该算进来
		},
	}

	if got := total(s.Month(key)); got != 150 {
		t.Errorf("本月合计应为 150（不含上月），得到 %d", got)
	}
	if got := total(s.Today(key)); got != 150 {
		t.Errorf("今日应为 150，得到 %d", got)
	}
}
