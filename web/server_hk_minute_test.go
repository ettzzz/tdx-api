package main

// 港股分钟级单元测试 (2026-11-14 下游移交单 §5.6)。
// 全部为纯函数/注入假数据源的测试, 不依赖网络与 TDX 连接。

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/injoyai/tdx/protocol"
)

// wireF32 模拟 wire 值: 服务端 float32 → float64 的精度损失路径。
func wireF32(f float64) float64 { return float64(float32(f)) }

func TestIsHKCode(t *testing.T) {
	cases := []struct {
		code string
		want bool
	}{
		{"00100", true},
		{"00700", true},
		{"hk00100", true},
		{"HK00700", true},
		{"00100.HK", true},
		{"000100", false}, // A股(深)
		{"600519", false}, // A股(沪)
		{"sh600519", false},
		{"SZ000100", false},
		{"", false},
		{"AAPL", false}, // 美股
	}
	for _, c := range cases {
		if got := isHKCode(c.code); got != c.want {
			t.Errorf("isHKCode(%q) = %v, want %v", c.code, got, c.want)
		}
	}
}

// TestHkYuanWirePrecision 关键精度测试: float32 wire 值必须四舍五入,
// protocol.Yuan 直接截断会产生 152399 这类错值(2026-11-14 实测)。
func TestHkYuanWirePrecision(t *testing.T) {
	cases := []struct {
		f    float64
		want protocol.Price
	}{
		{wireF32(152.4), 152400},     // 152.39999389648438, Yuan 截断=152399 ✗
		{wireF32(168.6), 168600},     // 168.60000610351562
		{168.09983825683594, 168100}, // 分时 AvgPrice wire 实测值, Yuan=168099 ✗
		{167.6156005859375, 167616},  // AvgPrice 四舍五入进位场景
		{wireF32(235.4), 235400},     // 上市首日开盘
		{wireF32(1006.0), 1006000},   // 保留窗口起点
		{0, 0},
	}
	for _, c := range cases {
		if got := hkYuan(c.f); got != c.want {
			t.Errorf("hkYuan(%v) = %d, want %d", c.f, got, c.want)
		}
	}
	// 文档化为什么不能用 protocol.Yuan: 截断丢 1 厘
	if v := int64(protocol.Yuan(wireF32(152.4))); v == 152400 {
		t.Logf("注意: protocol.Yuan(152.4f) 在当前工具链下恰好=%d (不再作为契约)", v)
	}
}

func mkTick(hour, minute int, price, avg float64, vol uint32) protocol.ExMinuteTick {
	return protocol.ExMinuteTick{Hour: hour, Minute: minute, Price: price, AvgPrice: avg, Volume: vol}
}

func TestExTicksToMinute(t *testing.T) {
	ticks := []protocol.ExMinuteTick{
		mkTick(15, 59, wireF32(152.4), 157.1298828125, 267060),
		mkTick(9, 30, wireF32(168.6), 168.09983825683594, 227300),
		mkTick(9, 30, wireF32(168.6), 168.0, 1), // 重复时间点, 应只保留首条
	}
	out := exTicksToMinute(ticks)
	if len(out) != 2 {
		t.Fatalf("len=%d, want 2 (去重)", len(out))
	}
	first := out[0]
	if first.Time != "09:30" || first.Price != 168600 || first.AvgPrice != 168100 || first.Number != 227300 {
		t.Errorf("first = %+v, want {09:30 168600 168100 227300}", first)
	}
	last := out[1]
	if last.Time != "15:59" || last.Price != 152400 || last.AvgPrice != 157130 || last.Number != 267060 {
		t.Errorf("last = %+v, want {15:59 152400 157130 267060}", last)
	}
}

func TestExTicksAllZero(t *testing.T) {
	zeros := make([]protocol.ExMinuteTick, 330)
	for i := range zeros {
		zeros[i] = protocol.ExMinuteTick{Hour: 9, Minute: 30 + i}
	}
	if !exTicksAllZero(zeros) {
		t.Error("330 个全 0 tick 应判定为占位")
	}
	withData := append(zeros[:3], mkTick(9, 33, 100.0, 99.0, 500))
	if exTicksAllZero(withData) {
		t.Error("含非 0 tick 不应判定为占位")
	}
	if exTicksAllZero(nil) != true {
		t.Error("空列表按空真处理(调用方先判 len==0 走'代码不存在'分支)")
	}
}

func TestHkMinuteNoDataMessage(t *testing.T) {
	if msg := hkMinuteNoDataMessage("20261114"); !strings.Contains(msg, "周末") {
		t.Errorf("周六应提示周末, got %q", msg)
	}
	if msg := hkMinuteNoDataMessage("20260331"); !strings.Contains(msg, "保留窗口") {
		t.Errorf("窗口前工作日应提示保留窗口, got %q", msg)
	}
	if msg := hkMinuteNoDataMessage("20260403"); !strings.Contains(msg, "保留窗口") {
		t.Errorf("假期应提示保留窗口, got %q", msg)
	}
}

// hkSynthSessions 合成港股分钟K数据源: 每个交易日 330 根
// (09:31–12:00 共 150 根 + 13:01–16:00 共 180 根)。
// Close 按日区分(10 + d%50/10 元), 用于验证补前收取到的是"正确那天"的收盘
// —— 若回看窗口被单页 1500 根截断, 取到的会是更早日期的收盘而暴露。
func hkSynthSessions(dates []uint32) map[uint32][]protocol.ExRangeKline {
	m := map[uint32][]protocol.ExRangeKline{}
	for _, d := range dates {
		t0, _ := time.ParseInLocation("20060102", fmt.Sprint(d), hkZone)
		dayClose := 10 + float64(d%50)/10
		var bars []protocol.ExRangeKline
		add := func(ts time.Time) {
			bars = append(bars, protocol.ExRangeKline{
				Datetime: ts.Format("2006-01-02 15:04"),
				Open:     10, High: 11, Low: 9, Close: dayClose,
				Trade: uint32(ts.Hour()*100 + ts.Minute()),
			})
		}
		// 上午 09:31..12:00
		for i := 1; i <= 150; i++ {
			add(time.Date(t0.Year(), t0.Month(), t0.Day(), 9, 30+i, 0, 0, hkZone))
		}
		// 下午 13:01..16:00
		for i := 1; i <= 180; i++ {
			add(time.Date(t0.Year(), t0.Month(), t0.Day(), 13, i, 0, 0, hkZone))
		}
		m[d] = bars
	}
	return m
}

// fakeExBarsRange 仿真上游 ExBarsRange 语义: 从 date 当日 09:31 起升序返回,
// 单次上限 pageSize 根, date2 之后不含。
func fakeExBarsRange(sessions map[uint32][]protocol.ExRangeKline, dates []uint32, pageSize int) hkBarsRangeFetcher {
	return func(date, date2 uint32) ([]protocol.ExRangeKline, error) {
		var all []protocol.ExRangeKline
		for _, d := range dates {
			if d < date || d > date2 {
				continue
			}
			all = append(all, sessions[d]...)
			if len(all) >= pageSize {
				return all[:pageSize], nil
			}
		}
		return all, nil
	}
}

func TestHkBarsRangeAllSingleDay(t *testing.T) {
	sessions := hkSynthSessions([]uint32{20261113})
	fetch := fakeExBarsRange(sessions, []uint32{20261113}, hkMinute1PageSize)

	bars, err := hkBarsRangeAll(fetch, 20261113, 20261113, hkMinute1MaxBars)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(bars) != 330 {
		t.Fatalf("count=%d, want 330", len(bars))
	}
	first, last := bars[0], bars[len(bars)-1]
	if first.Time.Format("15:04") != "09:31" || last.Time.Format("15:04") != "16:00" {
		t.Errorf("首末时间 = %s/%s, want 09:31/16:00", first.Time, last.Time)
	}
	if first.Last != 0 {
		t.Errorf("首根 Last=%d, want 0", first.Last)
	}
	if bars[1].Last != first.Close {
		t.Errorf("第二根 Last=%d, want 上一根 Close=%d", bars[1].Last, first.Close)
	}
	if first.Volume != int64(sessions[20261113][0].Trade)*100 {
		t.Errorf("Volume=%d, want 手×100=%d", first.Volume, int64(sessions[20261113][0].Trade)*100)
	}
	if first.Amount != 0 {
		t.Errorf("Amount=%d, want 0(不伪造)", first.Amount)
	}
	if first.Open != protocol.Price(10000) {
		t.Errorf("Open=%d, want 10000", first.Open)
	}
}

func TestHkBarsRangeAllMultiPage(t *testing.T) {
	// 22 个交易日 → 7260 根, 必然跨 1500 根页边界(5 页)
	dates := make([]uint32, 0, 22)
	for d := 20260601; d <= 20260630; d++ {
		dates = append(dates, uint32(d))
	}
	sessions := hkSynthSessions(dates)
	fetch := fakeExBarsRange(sessions, dates, hkMinute1PageSize)

	bars, err := hkBarsRangeAll(fetch, 20260601, 20260630, hkMinute1MaxBars)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(bars) != len(dates)*330 {
		t.Fatalf("count=%d, want %d", len(bars), len(dates)*330)
	}
	// 升序 + 无重复
	seen := map[int64]bool{}
	for i, b := range bars {
		key := b.Time.Unix()
		if seen[key] {
			t.Fatalf("时间重复: %s", b.Time)
		}
		seen[key] = true
		if i > 0 && bars[i-1].Time.After(b.Time) {
			t.Fatalf("时间乱序: %s After %s", bars[i-1].Time, b.Time)
		}
	}
	// 每日 330 根, 首 09:31 末 16:00
	byDay := map[string][]*protocol.Kline{}
	for _, b := range bars {
		key := b.Time.Format("2006-01-02")
		byDay[key] = append(byDay[key], b)
	}
	if len(byDay) != len(dates) {
		t.Fatalf("天数=%d, want %d", len(byDay), len(dates))
	}
	for day, list := range byDay {
		if len(list) != 330 {
			t.Errorf("%s 根数=%d, want 330", day, len(list))
		}
		if list[0].Time.Format("15:04") != "09:31" || list[len(list)-1].Time.Format("15:04") != "16:00" {
			t.Errorf("%s 首末=%s/%s", day, list[0].Time, list[len(list)-1].Time)
		}
	}
	// Last 链跨日连续: 每日首根 Last = 上一日末根 Close
	for i := 1; i < len(dates); i++ {
		prevDay := bars[(i-1)*330 : i*330]
		curDay := bars[i*330 : (i+1)*330]
		if curDay[0].Last != prevDay[len(prevDay)-1].Close {
			t.Errorf("%d 首根 Last=%d, want 上一日收盘 %d", dates[i], curDay[0].Last, prevDay[len(prevDay)-1].Close)
		}
	}
}

func TestHkBarsRangeAllEmpty(t *testing.T) {
	sessions := hkSynthSessions([]uint32{20261113})
	fetch := fakeExBarsRange(sessions, []uint32{20261113}, hkMinute1PageSize)
	bars, err := hkBarsRangeAll(fetch, 20250101, 20250131, hkMinute1MaxBars)
	if err != nil {
		t.Fatalf("空区间不应报错, err=%v", err)
	}
	if len(bars) != 0 {
		t.Fatalf("count=%d, want 0", len(bars))
	}
}

func TestHkBarsRangeAllMaxBarsGuard(t *testing.T) {
	dates := []uint32{20260601, 20260602, 20260603}
	sessions := hkSynthSessions(dates)
	fetch := fakeExBarsRange(sessions, dates, hkMinute1PageSize)
	_, err := hkBarsRangeAll(fetch, 20260601, 20260603, 500)
	if err == nil || !strings.Contains(err.Error(), "上限") {
		t.Errorf("超过 maxBars 应报错, got %v", err)
	}
}

// TestHkBarsRangeAllStuckGuard 病态数据源(无视 date 参数, 恒返回同一满页)
// 必须报错终止, 不允许死循环。
func TestHkBarsRangeAllStuckGuard(t *testing.T) {
	sessions := hkSynthSessions([]uint32{20260601, 20260602, 20260603, 20260604, 20260605})
	var page []protocol.ExRangeKline
	for _, d := range []uint32{20260601, 20260602, 20260603, 20260604, 20260605} {
		page = append(page, sessions[d]...)
		if len(page) >= hkMinute1PageSize {
			break // 1500 根: 4 个整天 + 第 5 天前 180 根, 全部真实数据
		}
	}
	page = page[:hkMinute1PageSize]
	fetch := func(date, date2 uint32) ([]protocol.ExRangeKline, error) {
		return page, nil // 无视入参
	}
	// 注意 endDate 要大于数据末日(20260605), 否则 +1 天爬进越界提前 break,
	// 探测不到翻页异常
	_, err := hkBarsRangeAll(fetch, 20260601, 20260630, hkMinute1MaxBars)
	if err == nil || !strings.Contains(err.Error(), "翻页异常") {
		t.Errorf("病态数据源应报错终止, got %v", err)
	}
}

func TestHkDateHelpers(t *testing.T) {
	if got := hkDateOfDatetime("2026-06-05 13:30"); got != 20260605 {
		t.Errorf("hkDateOfDatetime = %d, want 20260605", got)
	}
	if got := hkDateOfDatetime("bad"); got != 0 {
		t.Errorf("非法输入应返回 0, got %d", got)
	}
	cases := []struct {
		in   uint32
		days int
		want uint32
	}{
		{20260630, 1, 20260701},
		{20261231, 1, 20270101},
		{20261113, 1, 20261114},
		{20260601, -14, 20260518},
		{20260301, -1, 20260228},
	}
	for _, c := range cases {
		if got := hkShiftDate(c.in, c.days); got != c.want {
			t.Errorf("hkShiftDate(%d,%d) = %d, want %d", c.in, c.days, got, c.want)
		}
	}
	if got := hkShiftDate(99999999, 1); got != 0 {
		t.Errorf("非法日期应返回 0, got %d", got)
	}
}

func TestHkMinuteNoTodayMessage(t *testing.T) {
	if msg := hkMinuteNoTodayMessage("20261114"); !strings.Contains(msg, "周末") {
		t.Errorf("周六应提示周末, got %q", msg)
	}
	if msg := hkMinuteNoTodayMessage("20261117"); !strings.Contains(msg, "假期或未开盘") {
		t.Errorf("工作日应提示假期或未开盘, got %q", msg)
	}
}

// TestHkSeedFirstLast 区间首根补前收: 单日/多日区间对同一根 K 线给出相同 Last;
// 无前收(上市首日)保持 0。
// 数据源含 12 个交易日(≈4000 根): 若回看实现一次性请求 >1500 根被单页截断,
// 取到的会是更早日期的收盘, 本测试立即暴露(2026-11-14 实测踩过的坑)。
func TestHkSeedFirstLast(t *testing.T) {
	dates := make([]uint32, 0, 12)
	for d := 20261102; d <= 20261113; d++ {
		dates = append(dates, uint32(d))
	}
	sessions := hkSynthSessions(dates)
	fetch := fakeExBarsRange(sessions, dates, hkMinute1PageSize)

	dayClose := func(d uint32) protocol.Price {
		return protocol.Price((10 + float64(d%50)/10) * 1000)
	}

	// 区间 20261112~20261113: 首根 Last = 20261111 收盘
	bars, err := hkBarsRangeAll(fetch, 20261112, 20261113, hkMinute1MaxBars)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if bars[0].Last != 0 {
		t.Fatalf("补前收前 Last=%d, want 0", bars[0].Last)
	}
	hkSeedFirstLast(fetch, 20261112, bars)
	if want := dayClose(20261111); bars[0].Last != want {
		t.Errorf("区间首根 Last=%d, want %d(20261111收盘)", bars[0].Last, want)
	}

	// 同一根 K 线(11-13 09:31)在单日区间内 Last 应与多日区间一致
	single, err := hkBarsRangeAll(fetch, 20261113, 20261113, hkMinute1MaxBars)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	hkSeedFirstLast(fetch, 20261113, single)
	if want := dayClose(20261112); single[0].Last != want {
		t.Errorf("单日首根 Last=%d, want %d(与多日区间一致)", single[0].Last, want)
	}

	// 无前收(区间早于全部数据, 视同上市首日): 保持 0
	first, err := hkBarsRangeAll(fetch, 20261102, 20261102, hkMinute1MaxBars)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	hkSeedFirstLast(fetch, 20261102, first)
	if first[0].Last != 0 {
		t.Errorf("上市首根 Last=%d, want 0", first[0].Last)
	}
}

func TestParseHKBarsRange(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/kline?code=00100&type=minute1&start=2026-11-13&end=2026-11-13", nil)
	s, e, err := parseHKBarsRange(r)
	if err != nil || s != 20261113 || e != 20261113 {
		t.Errorf("YYYY-MM-DD 区间 = %d~%d err=%v, want 20261113~20261113", s, e, err)
	}

	r = httptest.NewRequest("GET", "/api/kline?code=00100&start=20261113&end=20261114", nil)
	if s, e, err = parseHKBarsRange(r); err != nil || s != 20261113 || e != 20261114 {
		t.Errorf("YYYYMMDD 区间 = %d~%d err=%v", s, e, err)
	}

	r = httptest.NewRequest("GET", "/api/kline?code=00100&start_date=2026-01-09&end_date=2026-01-10", nil)
	if s, e, err = parseHKBarsRange(r); err != nil || s != 20260109 || e != 20260110 {
		t.Errorf("start_date/end_date 兼容 = %d~%d err=%v", s, e, err)
	}

	// 缺省: end=今天, start=end-45 自然日
	r = httptest.NewRequest("GET", "/api/kline?code=00100&type=minute1", nil)
	s, e, err = parseHKBarsRange(r)
	if err != nil {
		t.Fatalf("缺省参数不应报错: %v", err)
	}
	wantStart := time.Now().In(hkZone).AddDate(0, 0, -45)
	wantStartDate := uint32(wantStart.Year()*10000 + int(wantStart.Month())*100 + wantStart.Day())
	now := time.Now().In(hkZone)
	wantEndDate := uint32(now.Year()*10000 + int(now.Month())*100 + now.Day())
	if s != wantStartDate {
		t.Errorf("缺省 start=%d, want %d", s, wantStartDate)
	}
	if e != wantEndDate {
		t.Errorf("缺省 end=%d, want %d", e, wantEndDate)
	}

	// start > end 报错
	r = httptest.NewRequest("GET", "/api/kline?code=00100&start=2026-11-14&end=2026-11-13", nil)
	if _, _, err = parseHKBarsRange(r); err == nil {
		t.Error("start 晚于 end 应报错")
	}
	// 非法格式报错
	r = httptest.NewRequest("GET", "/api/kline?code=00100&start=abc", nil)
	if _, _, err = parseHKBarsRange(r); err == nil {
		t.Error("非法 start 应报错")
	}
}
