package main

// 港股分钟级数据 (2026-11-14 下游移交单: 错票修复 + 分时/1分钟K 暴露)。
//
// 背景: handleGetMinute / handleGetKline / handleGetTrade 过去不判港股, 5 位代码
// 交给 A 股标准行情连接后被上游补零成 6 位 A 股错票(00100 → sz000100),
// 属静默数据污染。本文件把港股分钟级请求统一分流到扩展行情(market=31):
//   - 历史分时: ExHistMinute (逐日, 上游仅保留约 2026-04-01 起)
//   - 当日分时: ExMinute    (非交易时段返回最近一个交易日的分时, 与 A 股语义一致)
//   - 1分钟K:   ExBarsRange (区间式, 单次上限 1500 根, 服务端翻页去重拼接)
//   - 分笔:     ExHistTrade 翻页为倒序回退且含 16:08 盘后竞价、秒级边界重叠、
//               B/S 方向不可解码, 本轮不实现, 明确报错(见 handleGetTrade)
//
// 单位口径(2026-11-14 实测, 与下游验收锚点对齐):
//   - 价格: 上游 float32 元 → 厘(×1000) 必须四舍五入(hkYuan)。wire 值
//     152.40 实为 152.39999389648438, protocol.Yuan 直接截断得 152399,
//     四舍五入才是 152400。A股路径不受影响(不经过本文件)。
//   - 分时 Volume: 已是股, 直传。
//   - 分钟K Trade: 手, ×100 转股(实测 2273 手 = 227300 股)。
//   - 分钟K Amount: 上游无该字段, 恒 0, 不伪造。
//
// 时间口径: 分时 tick 为 bar 起始 09:30–15:59; 1分钟K 为 bar 结束 09:31–16:00
// (09:31 的 K 线对应 09:30 的分时 tick)。均保持上游原生时间, 不做平移。

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/injoyai/tdx/protocol"
)

// hkZone 港股时区(固定 UTC+8): 容器 TZ=Asia/Shanghai 时与 time.Local 一致,
// 显式声明以保证 kline Time 序列化恒为 +08:00。
var hkZone = time.FixedZone("CST", 8*3600)

// hkYuan 浮点元 → 厘(×1000), 四舍五入。
// 勿换成 protocol.Yuan: 那是直接截断, 对 float32 wire 值会丢 1 厘
// (152.39999389648438 → 152399, 见文件头注释)。仅用于港股扩展行情转换。
func hkYuan(f float64) protocol.Price {
	return protocol.Price(math.Round(f * 1000))
}

// successResponseMsg 带自定义 message 的成功信封(code=0)。
// 港股"无数据"场景用: data 里给 Count=0 空列表, message 写明原因,
// 而不是把上游 330 个全 0 占位 tick 原样吐给下游。
func successResponseMsg(w http.ResponseWriter, message string, data interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(Response{
		Code:    0,
		Message: message,
		Data:    data,
	})
}

// ---- 港股分时 ----

// hkMinuteTick 港股分时一笔。字段名与 A 股 PriceNumber 对齐(大写),
// AvgPrice 为港股扩展(A 股分时无此字段, A 股响应不受影响)。
type hkMinuteTick struct {
	Time     string         `json:"Time"`     // HH:MM, 港股原生 09:30–15:59
	Price    protocol.Price `json:"Price"`    // 厘
	AvgPrice protocol.Price `json:"AvgPrice"` // 厘, 当日均价
	Number   int            `json:"Number"`   // 股(上游已是股, 实测全天合计与日线±0.06%)
}

// exTicksAllZero 判断是否为上游"无数据"全 0 占位
// (实测无数据日期返回 330 个 Price/AvgPrice/Volume 全 0 的 tick)。
func exTicksAllZero(ticks []protocol.ExMinuteTick) bool {
	for _, t := range ticks {
		if t.Price != 0 || t.AvgPrice != 0 || t.Volume != 0 {
			return false
		}
	}
	return true
}

// exTicksToMinute 上游分时 tick → 响应结构: 升序、按时间去重。
func exTicksToMinute(ticks []protocol.ExMinuteTick) []hkMinuteTick {
	out := make([]hkMinuteTick, 0, len(ticks))
	for _, t := range ticks {
		if t.Price == 0 && t.AvgPrice == 0 && t.Volume == 0 {
			continue // 个别 0 点丢弃(全天全 0 由 exTicksAllZero 先行处理)
		}
		out = append(out, hkMinuteTick{
			Time:     fmt.Sprintf("%02d:%02d", t.Hour, t.Minute),
			Price:    hkYuan(t.Price),
			AvgPrice: hkYuan(t.AvgPrice),
			Number:   int(t.Volume),
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time < out[j].Time })
	// 去重相邻同时间点(上游理论不重复, 防御性保留首条)
	dedup := out[:0]
	for i, t := range out {
		if i > 0 && t.Time == out[i-1].Time {
			continue
		}
		dedup = append(dedup, t)
	}
	return dedup
}

// hkMinuteNoDataMessage 全 0 占位 → 无数据原因说明。
// 上游对"保留窗口前/假期/周末"统一返回全 0 占位, 按请求日期给出更具体的提示。
func hkMinuteNoDataMessage(date string) string {
	if t, err := time.ParseInLocation("20060102", date, hkZone); err == nil {
		switch t.Weekday() {
		case time.Saturday, time.Sunday:
			return fmt.Sprintf("该日期(%s)为周末, 无港股分时数据", date)
		}
		return fmt.Sprintf("该日期(%s)无港股分时数据(假期, 或超出上游保留窗口: 仅保留约 2026-04-01 起)", date)
	}
	return fmt.Sprintf("该日期无港股分时数据(超出上游保留窗口: 仅保留约 2026-04-01 起)")
}

// hkHistMinute 历史分时(date=YYYYMMDD), hkMu 内串行, 失败重拨一次再试。
func hkHistMinute(body string, date uint32) ([]protocol.ExMinuteTick, error) {
	hkMu.Lock()
	defer hkMu.Unlock()

	cli, err := getHKClient()
	if err != nil {
		return nil, err
	}
	ticks, err := cli.ExHistMinute(protocol.ExchangeHK.Uint8(), body, date)
	if err != nil {
		// 连接可能已假死(扩展行情长空闲会被服务端断开): 重拨一次
		resetHKClient()
		if cli, err = getHKClient(); err != nil {
			return nil, err
		}
		if ticks, err = cli.ExHistMinute(protocol.ExchangeHK.Uint8(), body, date); err != nil {
			return nil, err
		}
	}
	return ticks, nil
}

// hkMinuteCurrent 当日分时(非交易时段上游返回最近交易日数据, 与 A 股语义一致)。
func hkMinuteCurrent(body string) ([]protocol.ExMinuteTick, error) {
	hkMu.Lock()
	defer hkMu.Unlock()

	cli, err := getHKClient()
	if err != nil {
		return nil, err
	}
	ticks, err := cli.ExMinute(protocol.ExchangeHK.Uint8(), body)
	if err != nil {
		resetHKClient()
		if cli, err = getHKClient(); err != nil {
			return nil, err
		}
		if ticks, err = cli.ExMinute(protocol.ExchangeHK.Uint8(), body); err != nil {
			return nil, err
		}
	}
	return ticks, nil
}

// hkMinuteResponse 构造港股分时响应负载, /api/minute 与 /api/stock-info 共用。
// 返回 (data, message, isNoData, err):
//   - err != nil               → 上游/参数错误, message 为错误文案
//   - isNoData=true            → data 为 Count=0 空列表, message 带无数据原因
//   - 其余                     → message 恒 "success"
func hkMinuteResponse(code, date string) (map[string]interface{}, string, bool, error) {
	_, body, err := protocol.DecodeCode(code)
	if err != nil {
		return nil, "", false, fmt.Errorf("港股代码无效: %v", err)
	}

	usedDate := strings.TrimSpace(date)
	if usedDate == "" {
		// 不传 date: 当日分时(见 hkMinuteToday, 与 A 股"当日无数据→Count=0"一致)
		return hkMinuteToday(code, body)
	}
	if len(usedDate) != 8 {
		return nil, "", false, fmt.Errorf("date 格式错误, 应为 YYYYMMDD")
	}
	d, perr := strconv.ParseUint(usedDate, 10, 32)
	if perr != nil {
		return nil, "", false, fmt.Errorf("date 格式错误, 应为 YYYYMMDD")
	}
	ticks, err := hkHistMinute(body, uint32(d))
	if err != nil {
		return nil, "", false, err
	}
	return hkMinuteData(usedDate, ticks, code)
}

// hkMinuteData 由上游 tick 构造分时响应负载, 统一处理两种"无数据"形态:
// 空列表(代码不存在, 报错)与全 0 占位(窗口前/假期/周末, Count=0 + message)。
func hkMinuteData(date string, ticks []protocol.ExMinuteTick, code string) (map[string]interface{}, string, bool, error) {
	if len(ticks) == 0 {
		return nil, "", false, fmt.Errorf("扩展行情无此港股代码或无数据: %s", code)
	}
	if exTicksAllZero(ticks) {
		return map[string]interface{}{
			"date":  date,
			"Count": 0,
			"List":  []hkMinuteTick{},
		}, hkMinuteNoDataMessage(date), true, nil
	}
	list := exTicksToMinute(ticks)
	return map[string]interface{}{
		"date":  date,
		"Count": len(list),
		"List":  list,
	}, "success", false, nil
}

// hkMinuteTickClose 港股完整会话分时末 tick(收盘竞价后的最后一笔)。
const hkMinuteTickClose = "15:59"

// hkMinuteToday 当日分时(不传 date), 语义与 A 股端点对齐(2026-11-14 下游反馈,
// 采纳其方案 A): 当日无会话(周末/假期/未开盘) → Count=0 + message,
// 不再把最近交易日数据打上今日日期返回(A 股周六实测亦为 Count=0)。
//
// 归属判定(周六 2026-11-14 实测可行; 盘中/盘后窗口待交易日复测):
//  1. ExMinute 末 tick != 15:59 → 进行中的会话(含午休), 即当日实时分时, 直返;
//     (已知年度边界: 半日市次日盘前会误判为当日, 待接交易日历后修复)
//  2. ExMinute 末 tick == 15:59(完整会话, 可能属于之前交易日) →
//     查 ExHistMinute(今日): 有数据 → 今日会话已收盘, 返回今日数据;
//     全 0 占位 → 今日无会话 → Count=0 + message。
func hkMinuteToday(code, body string) (map[string]interface{}, string, bool, error) {
	todayStr := time.Now().In(hkZone).Format("20060102")

	ticks, err := hkMinuteCurrent(body)
	if err != nil {
		return nil, "", false, err
	}
	if len(ticks) == 0 {
		return nil, "", false, fmt.Errorf("扩展行情无此港股代码或无数据: %s", code)
	}
	last := fmt.Sprintf("%02d:%02d", ticks[len(ticks)-1].Hour, ticks[len(ticks)-1].Minute)
	if last != hkMinuteTickClose {
		// 进行中的会话 → 当日实时分时
		return hkMinuteData(todayStr, ticks, code)
	}
	// 完整会话 → 用历史分时接口判定归属日
	todayNum, _ := strconv.ParseUint(todayStr, 10, 32)
	histToday, herr := hkHistMinute(body, uint32(todayNum))
	if herr == nil && len(histToday) > 0 && !exTicksAllZero(histToday) {
		// 今日会话已收盘
		return hkMinuteData(todayStr, histToday, code)
	}
	// 今日无会话(周末/假期/未开盘) → 与 A 股一致 Count=0
	return map[string]interface{}{
		"date":  todayStr,
		"Count": 0,
		"List":  []hkMinuteTick{},
	}, hkMinuteNoTodayMessage(todayStr), true, nil
}

// hkMinuteNoTodayMessage 当日无会话的原因说明(区别于历史日期的 hkMinuteNoDataMessage)。
func hkMinuteNoTodayMessage(today string) string {
	if t, err := time.ParseInLocation("20060102", today, hkZone); err == nil {
		switch t.Weekday() {
		case time.Saturday, time.Sunday:
			return fmt.Sprintf("今日(%s)为周末, 无当日港股分时数据", today)
		}
		return fmt.Sprintf("今日(%s)无港股分时数据(假期或未开盘)", today)
	}
	return "今日无港股分时数据(假期或未开盘)"
}

// handleHKMinute /api/minute 港股分流入口 (错票修复 2026-11-14)。
func handleHKMinute(w http.ResponseWriter, code, date string) {
	data, msg, noData, err := hkMinuteResponse(code, date)
	if err != nil {
		log.Printf("[港股] %s 分时获取失败 date=%q: %v", code, date, err)
		errorResponse(w, fmt.Sprintf("获取分时数据失败: %v", err))
		return
	}
	if noData {
		successResponseMsg(w, msg, data)
		return
	}
	successResponse(w, data)
}

// ---- 港股 1 分钟K ----

const (
	hkMinute1PageSize = 1500   // ExBarsRange 单次返回上限(2026-11-14 实测)
	hkMinute1MaxBars  = 100000 // 单次请求防御上限(上市以来全量约 6.9 万根)
	hkMinute1MaxPages = 300    // 翻页次数防御上限
)

// hkBarsRangeFetcher ExBarsRange 拉取抽象, 单测可注入假数据源。
type hkBarsRangeFetcher func(date, date2 uint32) ([]protocol.ExRangeKline, error)

// hkExBarsRange 单页拉取, hkMu 内串行, 失败重拨一次再试。
func hkExBarsRange(body string, date, date2 uint32) ([]protocol.ExRangeKline, error) {
	hkMu.Lock()
	defer hkMu.Unlock()

	cli, err := getHKClient()
	if err != nil {
		return nil, err
	}
	bars, err := cli.ExBarsRange(protocol.ExchangeHK.Uint8(), body, date, date2)
	if err != nil {
		resetHKClient()
		if cli, err = getHKClient(); err != nil {
			return nil, err
		}
		if bars, err = cli.ExBarsRange(protocol.ExchangeHK.Uint8(), body, date, date2); err != nil {
			return nil, err
		}
	}
	return bars, nil
}

// hkDateOfDatetime "2026-06-05 13:30" → 20260605, 解析失败返回 0。
func hkDateOfDatetime(dt string) uint32 {
	if len(dt) < 10 {
		return 0
	}
	y := dt[0:4]
	m := dt[5:7]
	d := dt[8:10]
	n, err := strconv.ParseUint(y+m+d, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

// hkBarsRangeAll 分页拉取 [startDate, endDate] 的 1 分钟K 并拼接:
//   - 每页从 pageDate 当日 09:31 起升序返回, 满页 1500 根;
//     下一页从末根日期重发(整天重叠), 按 Datetime 去重(2026-11-14 实测翻页语义)。
//   - Last 为上一根 Close(含跨日), 首根 0。
//   - 防御: maxBars 上限 / 翻页次数上限 / 连续满页零新增(上游翻页异常)报错, 不死循环。
func hkBarsRangeAll(fetch hkBarsRangeFetcher, startDate, endDate uint32, maxBars int) ([]*protocol.Kline, error) {
	seen := map[string]bool{}
	out := make([]*protocol.Kline, 0, 1024)
	pageDate := startDate
	stuck := 0 // 连续"满页但零新增"计数, 诚实上游不可能连续出现

	for page := 0; page < hkMinute1MaxPages; page++ {
		if len(out) > maxBars {
			return nil, fmt.Errorf("区间数据量超过上限(%d根), 请缩小 start/end 区间分段请求", maxBars)
		}
		pg, err := fetch(pageDate, endDate)
		if err != nil {
			return nil, err
		}
		if len(pg) == 0 {
			break
		}

		newCnt := 0
		lastDate := uint32(0)
		for _, b := range pg {
			// 越过 endDate 的数据防御性丢弃(上游语义实测尊重 date2, 此处兜底)
			if d := hkDateOfDatetime(b.Datetime); d > endDate {
				continue
			}
			if seen[b.Datetime] {
				continue
			}
			seen[b.Datetime] = true
			newCnt++
			t, perr := time.ParseInLocation("2006-01-02 15:04", b.Datetime, hkZone)
			if perr != nil {
				continue
			}
			out = append(out, &protocol.Kline{
				// Trade 为手, ×100 转股(实测 2273 手 = 227300 股);
				// Amount 上游无该字段, 恒 0 不伪造
				Open:   hkYuan(b.Open),
				High:   hkYuan(b.High),
				Low:    hkYuan(b.Low),
				Close:  hkYuan(b.Close),
				Volume: int64(b.Trade) * 100,
				Time:   t,
			})
			lastDate = hkDateOfDatetime(b.Datetime)
		}

		if len(pg) < hkMinute1PageSize {
			break // 未满页 → 已取到 endDate 结尾
		}

		// 满页 → 推进: 下一页从末根日期重发
		if newCnt == 0 {
			// 整页全为重复(末根恰为某日收盘的重叠场景): 日期 +1 天跳过整天
			stuck++
			if stuck >= 2 {
				return nil, fmt.Errorf("港股分钟K翻页异常: 连续满页无新增(date=%d), 已终止", pageDate)
			}
			if lastDate == 0 || lastDate < pageDate {
				lastDate = pageDate
			}
			pageDate = hkShiftDate(lastDate, 1)
		} else {
			stuck = 0
			if lastDate == 0 || lastDate <= pageDate {
				return nil, fmt.Errorf("港股分钟K翻页无前进(date=%d), 已终止", pageDate)
			}
			pageDate = lastDate
		}
		if pageDate > endDate {
			break
		}
	}
	if len(out) > maxBars {
		return nil, fmt.Errorf("区间数据量超过上限(%d根), 请缩小 start/end 区间分段请求", maxBars)
	}

	// 升序保障 + Last 链(上一根 Close, 含跨日; 首根 0)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	var prev protocol.Price
	for i, k := range out {
		if i == 0 {
			k.Last = 0
		} else {
			k.Last = prev
		}
		prev = k.Close
	}
	return out, nil
}

// hkShiftDate YYYYMMDD ± days(跨月/跨年由 time 处理), 非法输入返回 0。
func hkShiftDate(date uint32, days int) uint32 {
	t, err := time.ParseInLocation("20060102", strconv.FormatUint(uint64(date), 10), hkZone)
	if err != nil {
		return 0
	}
	v, err := strconv.ParseUint(t.AddDate(0, 0, days).Format("20060102"), 10, 32)
	if err != nil {
		return 0
	}
	return uint32(v)
}

// hkSeedFirstLast 补区间首根 Last(前收): 取早于首根的最新一根 Close。
// 与 A 股分钟K的 Last 语义一致(真实前收), 使单日/多日区间对同一根 K 线给出
// 相同 Last(2026-11-14 下游反馈)。
// 回看方式: 自 startDate 向前按 4 自然日窗口倒序探测(每窗口 ≤4 个交易日
// ≤1320 根, **单页必容纳**; 不可一次性回看 14+ 自然日 —— >1500 根会被上游
// 单页上限截断, 首页末根不是真正的"最近前收", 2026-11-14 实测踩坑), 最多
// 4 个窗口覆盖 16 自然日(长假安全); 拿不到前收(上市首日/上游失败)保持 0。
func hkSeedFirstLast(fetch hkBarsRangeFetcher, startDate uint32, bars []*protocol.Kline) {
	if len(bars) == 0 {
		return
	}
	first := bars[0]
	for k := 0; k < 4; k++ {
		hi := hkShiftDate(startDate, -(4*k + 1)) // 窗口上界(不含首根当日)
		lo := hkShiftDate(startDate, -(4*k + 4)) // 窗口下界
		if lo == 0 || hi == 0 {
			return
		}
		prior, err := fetch(lo, hi)
		if err != nil {
			return
		}
		if len(prior) == 0 {
			continue // 窗口全为假期, 继续向前探
		}
		// 窗口升序, 取末根(必然早于首根: 窗口上界 ≤ startDate-1)
		var prev protocol.Price
		found := false
		for _, b := range prior {
			t, perr := time.ParseInLocation("2006-01-02 15:04", b.Datetime, hkZone)
			if perr != nil || !t.Before(first.Time) {
				continue
			}
			prev = hkYuan(b.Close)
			found = true
		}
		if found {
			bars[0].Last = prev
		}
		return
	}
}

// parseHKBarsRange 解析 1 分钟K区间参数:
// 优先 start/end, 兼容 start_date/end_date(kline-history 系风格);
// 布局 YYYY-MM-DD 与 YYYYMMDD。缺省: 最近 45 个自然日(≈30 个港股交易日)。
// 返回 uint32 YYYYMMDD。
func parseHKBarsRange(r *http.Request) (uint32, uint32, error) {
	q := r.URL.Query()
	startStr := strings.TrimSpace(q.Get("start"))
	endStr := strings.TrimSpace(q.Get("end"))
	if startStr == "" {
		startStr = strings.TrimSpace(q.Get("start_date"))
	}
	if endStr == "" {
		endStr = strings.TrimSpace(q.Get("end_date"))
	}

	end := time.Now().In(hkZone) // 东八区"今天", 不随宿主机时区漂移
	if endStr != "" {
		t, err := hkParseDate(endStr)
		if err != nil {
			return 0, 0, fmt.Errorf("end 格式错误, 应为 YYYY-MM-DD 或 YYYYMMDD")
		}
		end = t
	}
	start := end.AddDate(0, 0, -45) // 缺省回溯≈30个港股交易日
	if startStr != "" {
		t, err := hkParseDate(startStr)
		if err != nil {
			return 0, 0, fmt.Errorf("start 格式错误, 应为 YYYY-MM-DD 或 YYYYMMDD")
		}
		start = t
	}
	if start.After(end) {
		return 0, 0, fmt.Errorf("start 晚于 end")
	}

	s, err := strconv.ParseUint(start.Format("20060102"), 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("start 日期无效")
	}
	e, err := strconv.ParseUint(end.Format("20060102"), 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("end 日期无效")
	}
	return uint32(s), uint32(e), nil
}

// hkParseDate YYYY-MM-DD / YYYYMMDD → time。
func hkParseDate(s string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if t, err := time.ParseInLocation(layout, s, hkZone); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("日期格式无效: %q", s)
}

// handleHKKlineMinute1 /api/kline?type=minute1 港股实现 (错票修复 2026-11-14)。
func handleHKKlineMinute1(w http.ResponseWriter, code string, r *http.Request) {
	_, body, err := protocol.DecodeCode(code)
	if err != nil {
		errorResponse(w, fmt.Sprintf("港股代码无效: %v", err))
		return
	}
	startDate, endDate, err := parseHKBarsRange(r)
	if err != nil {
		errorResponse(w, err.Error())
		return
	}

	fetch := func(date, date2 uint32) ([]protocol.ExRangeKline, error) {
		return hkExBarsRange(body, date, date2)
	}
	bars, err := hkBarsRangeAll(fetch, startDate, endDate, hkMinute1MaxBars)
	if err != nil {
		log.Printf("[港股] %s minute1 获取失败 start=%d end=%d: %v", code, startDate, endDate, err)
		errorResponse(w, fmt.Sprintf("获取K线失败: 港股 %s minute1: %v", code, err))
		return
	}
	if len(bars) == 0 {
		successResponseMsg(w,
			fmt.Sprintf("区间(%d~%d)内无港股分钟K数据(可能早于上市日或日期无效)", startDate, endDate),
			map[string]interface{}{"Count": 0, "List": []*protocol.Kline{}})
		return
	}
	// 补区间首根前收(2026-11-14 下游反馈): 单日/多日区间对同一根 K 线给出相同 Last
	hkSeedFirstLast(fetch, startDate, bars)
	successResponse(w, struct {
		Count int
		List  []*protocol.Kline
	}{Count: len(bars), List: bars})
}

// handleHKKline /api/kline 港股分流入口 (错票修复 2026-11-14)。
// day/week/month 复用港股日K(server_hk.go handleHKKlineHistory, 不复权);
// minute1 走本文件 ExBarsRange 实现; 其余周期明确报错, 绝不落入 A 股路径。
func handleHKKline(w http.ResponseWriter, code, klineType string, r *http.Request) {
	switch klineType {
	case "minute1":
		handleHKKlineMinute1(w, code, r)
	case "minute5", "minute15", "minute30", "hour":
		errorResponse(w, fmt.Sprintf("港股暂不支持 %s 周期(扩展行情仅提供 1 分钟K, 可用 minute1 自行聚合)", klineType))
	case "", "day", "week", "month":
		start, end, err := parseKlineDateRange(r)
		if err != nil {
			errorResponse(w, err.Error())
			return
		}
		handleHKKlineHistory(w, code, klineType, start, end)
	default:
		errorResponse(w, fmt.Sprintf("不支持的K线类型: %s", klineType))
	}
}

// errHKTradeUnsupported 港股分笔统一错误文案。
// ExHistTrade 实测(2026-11-14): 倒序分页(start 增大向日初回退)、含 16:08 盘后
// 竞价 tick、秒级边界两页重叠无法可靠去重、B/S 方向字段全为中性不可解码 ——
// 本轮不实现, 明确报错, 绝不回退 A 股路径(错票)。
const errHKTradeUnsupported = "港股分笔暂不支持: 扩展行情分笔为倒序分页且含盘后竞价时段, 暂未实现;" +
	" 港股分钟级数据请使用 /api/minute(分时) 或 /api/kline?code=xxx&type=minute1(1分钟K)"

// handleHKStockInfo /api/stock-info 港股分流: 行情/日K/分时全部走扩展行情。
func handleHKStockInfo(w http.ResponseWriter, code string) {
	result := make(map[string]interface{})

	// 1. 五档行情(扩展行情, getQuotesMixed 内部分流)
	if quotes, err := getQuotesMixed([]string{code}); err == nil && len(quotes) > 0 {
		result["quote"] = quotes[0]
	}

	// 2. 最近 30 根日K(不复权, 与 kline-history 系港股语义一致)
	if days, err := hkKlineDayAll(code); err == nil && len(days) > 0 {
		if len(days) > 30 {
			days = days[len(days)-30:]
		}
		result["kline_day"] = &protocol.KlineResp{Count: uint16(len(days)), List: days}
	}

	// 3. 分时(当日, 非交易时段为最近交易日)
	if data, _, noData, err := hkMinuteResponse(code, ""); err == nil && !noData {
		result["minute"] = data
	}

	successResponse(w, result)
}
