package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/injoyai/tdx"
	"github.com/injoyai/tdx/extend"
	"github.com/injoyai/tdx/protocol"
)

// 扩展API接口

// 获取股票代码列表
func handleGetCodes(w http.ResponseWriter, r *http.Request) {
	exchange := r.URL.Query().Get("exchange")

	type CodesResponse struct {
		Total     int                 `json:"total"`
		Exchanges map[string]int      `json:"exchanges"`
		Codes     []map[string]string `json:"codes"`
	}

	resp := &CodesResponse{
		Exchanges: map[string]int{
			"sh": 0,
			"sz": 0,
			"bj": 0,
		},
		Codes: []map[string]string{},
	}

	allCodes, err := getAllCodeModels()
	if err != nil {
		errorResponse(w, "获取代码列表失败: "+err.Error())
		return
	}
	targetExchange := strings.ToLower(exchange)

	for _, model := range allCodes {
		fullCode := model.FullCode()
		if !protocol.IsStock(fullCode) {
			continue
		}
		exName := strings.ToLower(model.Exchange)
		resp.Exchanges[exName]++

		if targetExchange != "" && targetExchange != "all" && targetExchange != exName {
			continue
		}

		resp.Codes = append(resp.Codes, map[string]string{
			"code":     model.Code,
			"name":     model.Name,
			"exchange": exName,
		})
	}

	resp.Total = len(resp.Codes)

	successResponse(w, resp)
}

// 批量获取行情
func handleBatchQuote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, "只支持POST请求")
		return
	}

	var req struct {
		Codes []string `json:"codes"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, "请求参数错误: "+err.Error())
		return
	}

	if len(req.Codes) == 0 {
		errorResponse(w, "股票代码列表不能为空")
		return
	}

	// 限制最多50只
	if len(req.Codes) > 50 {
		errorResponse(w, "一次最多查询50只股票")
		return
	}

	quotes, err := client.GetQuote(req.Codes...)
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取行情失败: %v", err))
		return
	}

	successResponse(w, quotes)
}

// 获取历史K线（指定日期范围，数据源为通达信原始不复权数据）
// 支持 start_date/end_date 按时间区间过滤,缺省时不限制
// 注意: amount 字段来自 TDX 协议,不为 0; 但 K 线为不复权, 除权除息当日会有跳空
// 路由: /api/kline-history-tdx
func handleGetKlineHistoryTDX(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	klineType := r.URL.Query().Get("type")

	if code == "" {
		errorResponse(w, "股票代码不能为空")
		return
	}

	// 解析日期范围
	start, end, err := parseKlineDateRange(r)
	if err != nil {
		errorResponse(w, err.Error())
		return
	}

	// 港股分流: gbbq(A股除权除息)不覆盖港股(实测 hk00700 gbbq count=0),
	// 历史K线端点对港股统一走 ExHq 不复权日线(见 server_hk.go),
	// 避免港股代码发往标准行情主机(会拿到静默映射的错票数据)。
	if isHKCode(code) {
		handleHKKlineHistory(w, code, klineType, start, end)
		return
	}

	var resp *protocol.KlineResp
	var qerr error

	switch klineType {
	case "minute1":
		resp, _ = client.GetKlineMinuteAll(code)
	case "minute5":
		resp, _ = client.GetKline5MinuteAll(code)
	case "minute15":
		resp, _ = client.GetKline15MinuteAll(code)
	case "minute30":
		resp, _ = client.GetKline30MinuteAll(code)
	case "hour":
		resp, _ = client.GetKlineHourAll(code)
	case "week":
		resp, qerr = client.GetKlineWeekAll(code)
	case "month":
		resp, qerr = client.GetKlineMonthAll(code)
	case "day":
		fallthrough
	default:
		// 日K线直接走 TDX 原始 (不复权)
		resp, qerr = client.GetKlineDayAll(code)
	}

	if resp == nil || len(resp.List) == 0 {
		msg := "获取K线失败"
		if qerr != nil {
			msg = fmt.Sprintf("获取K线失败: %v", qerr)
		}
		errorResponse(w, msg)
		return
	}

	// 日期过滤
	filtered := make([]*protocol.Kline, 0, len(resp.List))
	for _, k := range resp.List {
		if k == nil {
			continue
		}
		if !inDateRange(k.Time, start, end) {
			continue
		}
		filtered = append(filtered, k)
	}
	resp.List = filtered
	resp.Count = uint16(len(filtered))

	successResponse(w, resp)
}

// handleGetKlineHistoryTHS 获取历史K线 (同花顺前复权)
// 行为与改造前的 /api/kline-history 一致: 日/周/月K线走同花顺前复权
// 用于需要看到连贯复权曲线的场景 (如长期回测、显示连续价格)
// 注意: amount 字段同花顺不返回,恒为 0
func handleGetKlineHistoryTHS(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	klineType := r.URL.Query().Get("type")

	if code == "" {
		errorResponse(w, "股票代码不能为空")
		return
	}

	start, end, err := parseKlineDateRange(r)
	if err != nil {
		errorResponse(w, err.Error())
		return
	}

	// 港股分流: gbbq(A股除权除息)不覆盖港股(实测 hk00700 gbbq count=0),
	// 历史K线端点对港股统一走 ExHq 不复权日线(见 server_hk.go)。
	if isHKCode(code) {
		handleHKKlineHistory(w, code, klineType, start, end)
		return
	}

	var resp *protocol.KlineResp
	var qerr error

	switch klineType {
	case "week":
		resp, qerr = getQfqKlineDay(code)
		if err == nil && resp != nil {
			resp = convertToWeekKline(resp)
		}
	case "month":
		resp, qerr = getQfqKlineDay(code)
		if err == nil && resp != nil {
			resp = convertToMonthKline(resp)
		}
	case "day":
		fallthrough
	default:
		resp, qerr = getQfqKlineDay(code)
	}

	if resp == nil || len(resp.List) == 0 {
		msg := "获取K线失败"
		if qerr != nil {
			msg = fmt.Sprintf("获取K线失败: %v", qerr)
		}
		errorResponse(w, msg)
		return
	}

	filtered := make([]*protocol.Kline, 0, len(resp.List))
	for _, k := range resp.List {
		if k == nil {
			continue
		}
		if !inDateRange(k.Time, start, end) {
			continue
		}
		filtered = append(filtered, k)
	}
	resp.List = filtered
	resp.Count = uint16(len(filtered))

	successResponse(w, resp)
}

// handleGetKlineHistoryQFQ 获取历史K线 (仿射前复权)
// 使用 TDX 原始 K 线 + gbbq 事件计算前复权
// 与 /api/kline-history (THS) 结果一致，但不依赖外部 HTTP
// 注意：gbbq 缓存必须已填充，否则返回错误
func handleGetKlineHistoryQFQ(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	klineType := r.URL.Query().Get("type")

	if code == "" {
		errorResponse(w, "股票代码不能为空")
		return
	}

	start, end, err := parseKlineDateRange(r)
	if err != nil {
		errorResponse(w, err.Error())
		return
	}

	// 港股分流(必须先于 gbbq 检查): gbbq(A股除权除息)不覆盖港股,
	// 实测 hk00700 gbbq 返回 count=0, 走 gbbq 路径只会得到"缓存为空"。
	// 港股统一走 ExHq 不复权日线(见 server_hk.go), 无前复权。
	if isHKCode(code) {
		handleHKKlineHistory(w, code, klineType, start, end)
		return
	}

	// 检查 gbbq 缓存
	if gbbq == nil {
		errorResponse(w, "gbbq 缓存未初始化")
		return
	}

	fullCode := protocol.AddPrefix(code)
	xrxdList := gbbq.All()[fullCode]
	if len(xrxdList) == 0 {
		// gbbq 缓存为空，建议调用 POST /api/gbbq/refresh
		errorResponse(w, "gbbq 缓存为空，请先调用 POST /api/gbbq/refresh 刷新")
		return
	}

	// 获取原始日 K 线
	var resp *protocol.KlineResp
	var qerr error

	switch klineType {
	case "week":
		resp, qerr = client.GetKlineDayAll(code)
		if qerr == nil && resp != nil {
			resp = convertToWeekKline(resp)
		}
	case "month":
		resp, qerr = client.GetKlineDayAll(code)
		if qerr == nil && resp != nil {
			resp = convertToMonthKline(resp)
		}
	case "day":
		fallthrough
	default:
		resp, qerr = client.GetKlineDayAll(code)
	}

	if resp == nil || len(resp.List) == 0 {
		msg := "获取K线失败"
		if qerr != nil {
			msg = fmt.Sprintf("获取K线失败: %v", qerr)
		}
		errorResponse(w, msg)
		return
	}

	// 计算复权因子
	factors := gbbq.GetFactors(fullCode, resp.List)
	if len(factors) == 0 {
		// 无除权除息事件，直接返回原始数据
		// 日期过滤
		filtered := make([]*protocol.Kline, 0, len(resp.List))
		for _, k := range resp.List {
			if k == nil {
				continue
			}
			if !inDateRange(k.Time, start, end) {
				continue
			}
			filtered = append(filtered, k)
		}
		resp.List = filtered
		resp.Count = uint16(len(filtered))
		successResponse(w, resp)
		return
	}

	// 应用复权因子 (上游仿射模型: price_adj = A*raw + B, 对齐通达信桌面端)
	adjusted := protocol.ApplyQFQ(resp.List, factors)

	// 日期过滤
	filtered := make([]*protocol.Kline, 0, len(adjusted))
	for _, k := range adjusted {
		if k == nil {
			continue
		}
		if !inDateRange(k.Time, start, end) {
			continue
		}
		filtered = append(filtered, k)
	}

	successResponse(w, &protocol.KlineResp{
		Count: uint16(len(filtered)),
		List:  filtered,
	})
}

// 获取指数数据
func handleGetIndex(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	klineType := r.URL.Query().Get("type")
	limitStr := r.URL.Query().Get("limit")

	if code == "" {
		errorResponse(w, "指数代码不能为空")
		return
	}

	// 解析limit，默认100，最大800
	limit := uint16(100)
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			if l > 800 {
				l = 800
			}
			limit = uint16(l)
		}
	}

	var resp *protocol.KlineResp
	var err error

	// 根据类型选择对应的指数接口
	switch klineType {
	case "minute1":
		resp, err = client.GetIndex(protocol.TypeKlineMinute, code, 0, limit)
	case "minute5":
		resp, err = client.GetIndex(protocol.TypeKline5Minute, code, 0, limit)
	case "minute15":
		resp, err = client.GetIndex(protocol.TypeKline15Minute, code, 0, limit)
	case "minute30":
		resp, err = client.GetIndex(protocol.TypeKline30Minute, code, 0, limit)
	case "hour":
		resp, err = client.GetIndex(protocol.TypeKline60Minute, code, 0, limit)
	case "week":
		resp, err = client.GetIndexWeekAll(code)
		if resp != nil && len(resp.List) > int(limit) {
			resp.List = resp.List[:limit]
			resp.Count = limit
		}
	case "month":
		resp, err = client.GetIndexMonthAll(code)
		if resp != nil && len(resp.List) > int(limit) {
			resp.List = resp.List[:limit]
			resp.Count = limit
		}
	case "day":
		fallthrough
	default:
		resp, err = client.GetIndexDay(code, 0, limit)
	}

	if err != nil {
		errorResponse(w, fmt.Sprintf("获取指数数据失败: %v", err))
		return
	}

	successResponse(w, resp)
}

// 获取指数全部历史K线
func handleGetIndexAll(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		errorResponse(w, "指数代码不能为空")
		return
	}

	klineType := strings.TrimSpace(r.URL.Query().Get("type"))
	if klineType == "" {
		klineType = "day"
	}

	limit := parsePositiveInt(r.URL.Query().Get("limit"))
	list, err := fetchIndexAll(code, klineType)
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取指数历史数据失败: %v", err))
		return
	}

	if limit > 0 && len(list) > limit {
		list = list[len(list)-limit:]
	}

	successResponse(w, map[string]interface{}{
		"count": len(list),
		"list":  list,
	})
}

// 获取市场统计
func handleGetMarketStats(w http.ResponseWriter, r *http.Request) {
	type MarketStats struct {
		SH struct {
			Total int `json:"total"`
			Up    int `json:"up"`
			Down  int `json:"down"`
			Flat  int `json:"flat"`
		} `json:"sh"`
		SZ struct {
			Total int `json:"total"`
			Up    int `json:"up"`
			Down  int `json:"down"`
			Flat  int `json:"flat"`
		} `json:"sz"`
		BJ struct {
			Total int `json:"total"`
			Up    int `json:"up"`
			Down  int `json:"down"`
			Flat  int `json:"flat"`
		} `json:"bj"`
		UpdateTime string `json:"update_time"`
	}

	stats := &MarketStats{}
	allCodes, err := getAllCodeModels()
	if err != nil {
		errorResponse(w, "获取市场统计失败: "+err.Error())
		return
	}

	for _, model := range allCodes {
		fullCode := model.FullCode()
		if !protocol.IsStock(fullCode) {
			continue
		}
		lastPrice := model.LastPrice
		switch strings.ToLower(model.Exchange) {
		case "sh":
			stats.SH.Total++
			classifyPrice(lastPrice, &stats.SH.Up, &stats.SH.Down, &stats.SH.Flat)
		case "sz":
			stats.SZ.Total++
			classifyPrice(lastPrice, &stats.SZ.Up, &stats.SZ.Down, &stats.SZ.Flat)
		case "bj":
			stats.BJ.Total++
			classifyPrice(lastPrice, &stats.BJ.Up, &stats.BJ.Down, &stats.BJ.Flat)
		}
	}

	successResponse(w, stats)
}

// 获取各交易所证券数量
func handleGetMarketCount(w http.ResponseWriter, r *http.Request) {
	type ExchangeCount struct {
		Exchange string `json:"exchange"`
		Count    uint16 `json:"count"`
	}

	type Response struct {
		Total     uint32          `json:"total"`
		Exchanges []ExchangeCount `json:"exchanges"`
	}

	exchanges := []protocol.Exchange{protocol.ExchangeSH, protocol.ExchangeSZ, protocol.ExchangeBJ}
	names := map[protocol.Exchange]string{
		protocol.ExchangeSH: "sh",
		protocol.ExchangeSZ: "sz",
		protocol.ExchangeBJ: "bj",
	}

	resp := Response{
		Exchanges: make([]ExchangeCount, 0, len(exchanges)),
	}

	for _, ex := range exchanges {
		countResp, err := client.GetCount(ex)
		if err != nil {
			errorResponse(w, fmt.Sprintf("获取 %s 数量失败: %v", names[ex], err))
			return
		}
		resp.Exchanges = append(resp.Exchanges, ExchangeCount{
			Exchange: names[ex],
			Count:    countResp.Count,
		})
		resp.Total += uint32(countResp.Count)
	}

	successResponse(w, resp)
}

// 获取全部股票代码列表
func handleGetStockCodes(w http.ResponseWriter, r *http.Request) {
	if tdx.DefaultCodes == nil {
		errorResponse(w, "股票代码缓存未初始化")
		return
	}

	limit := parsePositiveInt(r.URL.Query().Get("limit"))
	prefixParam := strings.TrimSpace(r.URL.Query().Get("prefix"))
	includePrefix := true
	if prefixParam != "" {
		includePrefix = strings.ToLower(prefixParam) != "false"
	}

	codes := tdx.DefaultCodes.GetStockCodes()
	if limit > 0 && len(codes) > limit {
		codes = codes[:limit]
	}

	if !includePrefix {
		for i, code := range codes {
			if len(code) > 2 {
				codes[i] = code[2:]
			}
		}
	}

	successResponse(w, map[string]interface{}{
		"count": len(codes),
		"list":  codes,
	})
}

// 获取全部ETF代码列表
func handleGetETFCodes(w http.ResponseWriter, r *http.Request) {
	if tdx.DefaultCodes == nil {
		errorResponse(w, "代码缓存未初始化")
		return
	}

	limit := parsePositiveInt(r.URL.Query().Get("limit"))
	prefixParam := strings.TrimSpace(r.URL.Query().Get("prefix"))
	includePrefix := true
	if prefixParam != "" {
		includePrefix = strings.ToLower(prefixParam) != "false"
	}

	codes := tdx.DefaultCodes.GetETFCodes()
	if limit > 0 && len(codes) > limit {
		codes = codes[:limit]
	}

	if !includePrefix {
		for i, code := range codes {
			if len(code) > 2 {
				codes[i] = code[2:]
			}
		}
	}

	successResponse(w, map[string]interface{}{
		"count": len(codes),
		"list":  codes,
	})
}

// 获取ETF列表
func handleGetETFList(w http.ResponseWriter, r *http.Request) {
	exchangeFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("exchange")))
	limitStr := strings.TrimSpace(r.URL.Query().Get("limit"))
	limit := 0
	if limitStr != "" {
		if v, err := strconv.Atoi(limitStr); err == nil && v > 0 {
			limit = v
		}
	}

	models, err := getAllCodeModels()
	if err != nil {
		errorResponse(w, "获取ETF列表失败: "+err.Error())
		return
	}

	type ETF struct {
		Code      string  `json:"code"`
		Name      string  `json:"name"`
		Exchange  string  `json:"exchange"`
		LastPrice float64 `json:"last_price"`
	}

	result := struct {
		Total int   `json:"total"`
		List  []ETF `json:"list"`
	}{List: []ETF{}}

	for _, model := range models {
		fullCode := model.FullCode()
		if !protocol.IsETF(fullCode) {
			continue
		}
		ex := strings.ToLower(model.Exchange)
		if exchangeFilter != "" && exchangeFilter != "all" && exchangeFilter != ex {
			continue
		}
		result.List = append(result.List, ETF{
			Code:      model.Code,
			Name:      model.Name,
			Exchange:  ex,
			LastPrice: model.LastPrice,
		})
		if limit > 0 && len(result.List) >= limit {
			break
		}
	}
	result.Total = len(result.List)
	successResponse(w, result)
}

// 获取历史分时成交（分页）
func handleGetTradeHistory(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	startStr := strings.TrimSpace(r.URL.Query().Get("start"))
	countStr := strings.TrimSpace(r.URL.Query().Get("count"))

	if code == "" || date == "" {
		errorResponse(w, "code 与 date 均为必填参数")
		return
	}

	// 港股分流(错票修复 2026-11-14): 分笔暂不实现, 明确报错, 绝不落入 A 股路径(错票)
	if isHKCode(code) {
		errorResponse(w, errHKTradeUnsupported)
		return
	}

	start := 0
	if startStr != "" {
		if v, err := strconv.Atoi(startStr); err == nil && v >= 0 {
			start = v
		} else {
			errorResponse(w, "start 参数无效")
			return
		}
	}

	count := 2000
	if countStr != "" {
		if v, err := strconv.Atoi(countStr); err == nil && v > 0 {
			if v > 2000 {
				v = 2000
			}
			count = v
		} else {
			errorResponse(w, "count 参数无效")
			return
		}
	}

	resp, err := client.GetHistoryMinuteTrade(date, code, uint16(start), uint16(count))
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取历史分时成交失败: %v", err))
		return
	}

	successResponse(w, resp)
}

// 获取全天分时成交
func handleGetMinuteTradeAll(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	date := strings.TrimSpace(r.URL.Query().Get("date"))

	if code == "" {
		errorResponse(w, "code 为必填参数")
		return
	}

	// 港股分流(错票修复 2026-11-14): 分笔暂不实现, 明确报错, 绝不落入 A 股路径(错票)
	if isHKCode(code) {
		errorResponse(w, errHKTradeUnsupported)
		return
	}

	var (
		resp *protocol.TradeResp
		err  error
	)

	if date != "" {
		resp, err = client.GetHistoryMinuteTradeDay(date, code)
	} else {
		resp, err = client.GetMinuteTradeAll(code)
	}
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取分时成交失败: %v", err))
		return
	}

	successResponse(w, resp)
}

// 获取上市以来的全部历史分时成交
func handleGetTradeHistoryFull(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	startParam := strings.TrimSpace(r.URL.Query().Get("start_date"))
	endParam := strings.TrimSpace(r.URL.Query().Get("end_date"))
	beforeParam := strings.TrimSpace(r.URL.Query().Get("before"))
	includeToday := parseBool(strings.TrimSpace(r.URL.Query().Get("include_today")))

	if code == "" {
		errorResponse(w, "code 为必填参数")
		return
	}
	// 港股分流(错票修复 2026-11-14): 分笔暂不实现, 明确报错, 绝不落入 A 股路径(错票)
	if isHKCode(code) {
		errorResponse(w, errHKTradeUnsupported)
		return
	}
	if manager == nil || manager.Workday == nil {
		errorResponse(w, "交易日模块未初始化")
		return
	}

	limit := parsePositiveInt(r.URL.Query().Get("limit"))

	var start time.Time
	var end time.Time
	var err error

	if startParam != "" {
		start, err = parseWorkdayDate(startParam)
		if err != nil {
			errorResponse(w, "start_date 参数格式错误，应为 YYYYMMDD 或 YYYY-MM-DD")
			return
		}
	} else {
		start = time.Now().AddDate(0, 0, -30)
	}

	if beforeParam != "" {
		end, err = parseWorkdayDate(beforeParam)
		if err != nil {
			errorResponse(w, "before 参数格式错误，应为 YYYYMMDD 或 YYYY-MM-DD")
			return
		}
	} else if endParam != "" {
		end, err = parseWorkdayDate(endParam)
		if err != nil {
			errorResponse(w, "end_date 参数格式错误，应为 YYYYMMDD 或 YYYY-MM-DD")
			return
		}
	} else {
		end = time.Now()
	}

	if start.After(end) {
		start, end = end, start
	}

	historyEnd := end
	yesterday := time.Now().AddDate(0, 0, -1)
	if historyEnd.After(yesterday) {
		historyEnd = yesterday
	}

	type tradeItem struct {
		Time   string  `json:"time"`
		Price  float64 `json:"price"`
		Volume int     `json:"volume"`
		Status int     `json:"status"`
		Number int     `json:"number"`
	}

	items := []tradeItem{}
	truncated := false
	daysCovered := []string{}
	var lastErr error

	if !start.After(historyEnd) {
		manager.Workday.Range(
			time.Date(start.Year(), start.Month(), start.Day(), 15, 0, 0, 0, time.Local),
			time.Date(historyEnd.Year(), historyEnd.Month(), historyEnd.Day(), 15, 0, 0, 0, time.Local).Add(24*time.Hour),
			func(t time.Time) bool {
				dateStr := t.Format("20060102")
				resp, err := client.GetHistoryMinuteTradeDay(dateStr, code)
				if err != nil {
					lastErr = err
					return true
				}
				if resp == nil || len(resp.List) == 0 {
					return true
				}
				daysCovered = append(daysCovered, dateStr)
				for _, v := range resp.List {
					items = append(items, tradeItem{
						Time:   v.Time.Format(time.RFC3339),
						Price:  v.Price.Float64(),
						Volume: v.Volume,
						Status: v.Status,
						Number: v.Number,
					})
					if limit > 0 && len(items) >= limit {
						truncated = true
						return false
					}
				}
				return true
			},
		)
	}

	if includeToday && !truncated {
		now := time.Now()
		resp, err := client.GetMinuteTradeAll(code)
		if err == nil && resp != nil && len(resp.List) > 0 {
			dateStr := now.Format("20060102")
			daysCovered = append(daysCovered, dateStr)
			for _, v := range resp.List {
				items = append(items, tradeItem{
					Time:   v.Time.Format(time.RFC3339),
					Price:  v.Price.Float64(),
					Volume: v.Volume,
					Status: v.Status,
					Number: v.Number,
				})
				if limit > 0 && len(items) >= limit {
					truncated = true
					break
				}
			}
		} else if err != nil {
			lastErr = err
		}
	}

	if lastErr != nil && len(items) == 0 {
		errorResponse(w, fmt.Sprintf("获取分时成交失败: %v", lastErr))
		return
	}

	successResponse(w, map[string]interface{}{
		"code":          code,
		"start_date":    start.Format("2006-01-02"),
		"end_date":      end.Format("2006-01-02"),
		"limit":         limit,
		"count":         len(items),
		"truncated":     truncated,
		"covered_dates": daysCovered,
		"list":          items,
	})
}

// 获取股票全部历史K线（通达信）
func handleGetKlineAllTDX(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		errorResponse(w, "股票代码不能为空")
		return
	}

	klineType := strings.TrimSpace(r.URL.Query().Get("type"))
	if klineType == "" {
		klineType = "day"
	}
	limit := parsePositiveInt(r.URL.Query().Get("limit"))

	// 港股分流(错票修复 2026-11-14): 仅支持 day(ExHq 不复权日线), 其余明确报错
	if isHKCode(code) {
		if strings.ToLower(klineType) != "day" {
			errorResponse(w, fmt.Sprintf("港股暂不支持 %s 周期(kline-all 仅支持 day, 分钟级请用 /api/kline?type=minute1)", klineType))
			return
		}
		list, err := hkKlineDayAll(code)
		if err != nil {
			errorResponse(w, fmt.Sprintf("获取K线失败: %v", err))
			return
		}
		if limit > 0 && len(list) > limit {
			list = list[len(list)-limit:]
		}
		respondKlineSuccess(w, "tdx-exhq", klineType, list)
		return
	}

	list, err := fetchStockKlineAllTDX(code, klineType)
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取K线失败: %v", err))
		return
	}

	if limit > 0 && len(list) > limit {
		list = list[len(list)-limit:]
	}

	respondKlineSuccess(w, "tdx", klineType, list)
}

// 获取股票全部历史K线（同花顺前复权）
func handleGetKlineAllTHS(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		errorResponse(w, "股票代码不能为空")
		return
	}

	// 港股分流(错票修复 2026-11-14): THS 源不覆盖港股, 明确报错, 绝不落入 A 股路径(错票)
	if isHKCode(code) {
		errorResponse(w, "港股暂无同花顺源(港股无前复权), 请使用 /api/kline-all/tdx 或 /api/kline-history-qfq")
		return
	}

	klineType := strings.TrimSpace(r.URL.Query().Get("type"))
	if klineType == "" {
		klineType = "day"
	}
	limit := parsePositiveInt(r.URL.Query().Get("limit"))

	list, err := fetchStockKlineAllTHS(code, klineType)
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取同花顺K线失败: %v", err))
		return
	}

	if limit > 0 && len(list) > limit {
		list = list[len(list)-limit:]
	}

	respondKlineSuccess(w, "ths", klineType, list)
}

// 获取交易日信息
func handleGetWorkday(w http.ResponseWriter, r *http.Request) {
	if manager == nil || manager.Workday == nil {
		errorResponse(w, "交易日模块未初始化")
		return
	}

	dateParam := strings.TrimSpace(r.URL.Query().Get("date"))
	countStr := strings.TrimSpace(r.URL.Query().Get("count"))

	count := 1
	if countStr != "" {
		if v, err := strconv.Atoi(countStr); err == nil {
			if v < 1 {
				v = 1
			}
			if v > 30 {
				v = 30
			}
			count = v
		}
	}

	target := time.Now()
	if dateParam != "" {
		parsed, err := parseWorkdayDate(dateParam)
		if err != nil {
			errorResponse(w, "date 参数格式错误，应为 YYYYMMDD 或 YYYY-MM-DD")
			return
		}
		target = parsed
	}

	isWorkday := manager.Workday.Is(target)

	response := map[string]interface{}{
		"date": map[string]string{
			"iso":     target.Format("2006-01-02"),
			"numeric": target.Format("20060102"),
		},
		"is_workday": isWorkday,
		"next":       collectNeighborWorkdays(target, count, 1),
		"previous":   collectNeighborWorkdays(target, count, -1),
	}

	successResponse(w, response)
}

// 获取指定范围内的交易日列表
func handleGetWorkdayRange(w http.ResponseWriter, r *http.Request) {
	if manager == nil || manager.Workday == nil {
		errorResponse(w, "交易日模块未初始化")
		return
	}

	startParam := strings.TrimSpace(r.URL.Query().Get("start"))
	endParam := strings.TrimSpace(r.URL.Query().Get("end"))
	if startParam == "" || endParam == "" {
		errorResponse(w, "start 与 end 均为必填参数")
		return
	}

	startDate, err := parseWorkdayDate(startParam)
	if err != nil {
		errorResponse(w, "start 参数格式错误，应为 YYYYMMDD 或 YYYY-MM-DD")
		return
	}
	endDate, err := parseWorkdayDate(endParam)
	if err != nil {
		errorResponse(w, "end 参数格式错误，应为 YYYYMMDD 或 YYYY-MM-DD")
		return
	}
	if endDate.Before(startDate) {
		errorResponse(w, "end 必须大于或等于 start")
		return
	}

	list := make([]map[string]string, 0)
	manager.Workday.Range(startDate, endDate.AddDate(0, 0, 1), func(t time.Time) bool {
		list = append(list, map[string]string{
			"iso":     t.Format("2006-01-02"),
			"numeric": t.Format("20060102"),
		})
		return true
	})

	if len(list) == 0 {
		if err := manager.Workday.Update(); err == nil {
			manager.Workday.Range(startDate, endDate.AddDate(0, 0, 1), func(t time.Time) bool {
				list = append(list, map[string]string{
					"iso":     t.Format("2006-01-02"),
					"numeric": t.Format("20060102"),
				})
				return true
			})
		} else {
			log.Printf("刷新交易日失败: %v", err)
		}
	}

	successResponse(w, map[string]interface{}{
		"count": len(list),
		"list":  list,
	})
}

// 获取服务器状态
func handleGetServerStatus(w http.ResponseWriter, r *http.Request) {
	type ServerStatus struct {
		Status    string `json:"status"`
		Connected bool   `json:"connected"`
		Version   string `json:"version"`
		Uptime    string `json:"uptime"`
	}

	status := &ServerStatus{
		Status:    "running",
		Connected: true,
		Version:   "1.0.0",
		Uptime:    "unknown",
	}

	successResponse(w, status)
}

// 健康检查
// 返回进程级健康状态 + 关键运行时指标, 用于 docker healthcheck / k8s liveness probe
// 字段:
//   - status:        固定 "healthy" (只要进程能响应就 200)
//   - time:          当前 unix 时间戳 (秒), 不再是写死的 1730617200
//   - uptime_seconds: 进程启动至今的秒数, 与 /api/ready 同一基准
//   - gbbq_cache_size: gbbq 内存缓存中的股票数 (0 表示尚未拉过, 正常冷启动状态)
//   - goroutines:    当前 goroutine 数, 用来辅助观察是否有泄漏
//   - memory_mb:     当前堆分配内存 (Alloc, MB), 粗略指标
//
// 注: 已切到标准响应信封 (code/message/data), 老格式 `{"status":..,"time":..}` 不再保留.
//
//	历史冒烟脚本 run_api_checks.py 通过 `data.code==0` 判定, 不受影响.
func handleHealthCheck(w http.ResponseWriter, r *http.Request) {
	gbbqSize := 0
	if gbbq != nil {
		gbbqSize = len(gbbq.All())
	}

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	memMB := memStats.Alloc / 1024 / 1024

	successResponse(w, map[string]interface{}{
		"status":          "healthy",
		"time":            time.Now().Unix(),
		"uptime_seconds":  int64(time.Since(startedAt).Seconds()),
		"gbbq_cache_size": gbbqSize,
		"goroutines":      runtime.NumGoroutine(),
		"memory_mb":       memMB,
	})
}

// 基于K线的收益率计算
func handleGetIncome(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	startParam := strings.TrimSpace(r.URL.Query().Get("start_date"))
	daysParam := strings.TrimSpace(r.URL.Query().Get("days"))

	if code == "" {
		errorResponse(w, "code 为必填参数")
		return
	}
	// 港股分流(错票修复 2026-11-14): 收益计算依赖 A 股日K路径, 港股进入只会
	// 拿到错票数据, 明确报错
	if isHKCode(code) {
		errorResponse(w, "港股暂不支持收益计算(N日收益依赖 A 股日K与 gbbq, 港股请用 /api/kline-history-qfq 自行计算)")
		return
	}
	if startParam == "" {
		errorResponse(w, "start_date 为必填参数")
		return
	}

	startDate, err := parseFullDate(startParam)
	if err != nil {
		errorResponse(w, "start_date 格式错误，应为 YYYYMMDD 或 YYYY-MM-DD")
		return
	}

	dayOffsets := parseDaysParam(daysParam)
	if len(dayOffsets) == 0 {
		dayOffsets = []int{5, 10, 20, 60, 120}
	}

	resp, err := getQfqKlineDay(code)
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取K线失败: %v", err))
		return
	}
	if resp == nil || len(resp.List) == 0 {
		successResponse(w, map[string]interface{}{
			"count": 0,
			"list":  []interface{}{},
		})
		return
	}

	// DoIncomes 直接消费 protocol.Klines (上游签名)
	incomes := extend.DoIncomes(resp.List, startDate, dayOffsets...)

	list := make([]map[string]interface{}, 0, len(incomes))
	for _, income := range incomes {
		if income == nil {
			continue
		}
		list = append(list, map[string]interface{}{
			"offset":    income.Offset,
			"time":      income.Time.Format(time.RFC3339),
			"rise":      income.Rise().Float64(),
			"rise_rate": income.RiseRate(),
			"source": map[string]float64{
				"open":  income.Source.Open.Float64(),
				"high":  income.Source.High.Float64(),
				"low":   income.Source.Low.Float64(),
				"close": income.Source.Close.Float64(),
			},
			"current": map[string]float64{
				"open":  income.Current.Open.Float64(),
				"high":  income.Current.High.Float64(),
				"low":   income.Current.Low.Float64(),
				"close": income.Current.Close.Float64(),
			},
		})
	}

	successResponse(w, map[string]interface{}{
		"count": len(list),
		"list":  list,
	})
}

func getAllCodeModels() ([]*tdx.CodeModel, error) {
	if tdx.DefaultCodes != nil {
		list := make([]*tdx.CodeModel, 0, 4096)
		for _, v := range tdx.DefaultCodes.Iter() {
			list = append(list, v)
		}
		if len(list) > 0 {
			return list, nil
		}
	}

	aggregate := []*tdx.CodeModel{}
	for _, ex := range []protocol.Exchange{protocol.ExchangeSH, protocol.ExchangeSZ, protocol.ExchangeBJ} {
		resp, err := client.GetCodeAll(ex)
		if err != nil || resp == nil {
			if err != nil {
				log.Printf("从服务器获取代码失败(%s): %v", ex.String(), err)
			}
			continue
		}
		for _, v := range resp.List {
			aggregate = append(aggregate, &tdx.CodeModel{
				Name:      v.Name,
				Code:      v.Code,
				Exchange:  ex.String(),
				Multiple:  v.Multiple,
				Decimal:   v.Decimal,
				LastPrice: v.LastPrice,
			})
		}
	}

	return aggregate, nil
}

func classifyPrice(price float64, up, down, flat *int) {
	switch {
	case price > 0:
		*up = *up + 1
	case price < 0:
		*down = *down + 1
	default:
		*flat = *flat + 1
	}
}

func parseWorkdayDate(value string) (time.Time, error) {
	layouts := []string{"20060102", "2006-01-02"}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid date %s", value)
}

func collectNeighborWorkdays(base time.Time, count int, step int) []map[string]string {
	result := make([]map[string]string, 0, count)
	if manager == nil || manager.Workday == nil {
		return result
	}
	cursor := base
	attempts := 0
	maxAttempts := 366
	for len(result) < count && attempts < maxAttempts {
		attempts++
		cursor = cursor.AddDate(0, 0, step)
		if manager.Workday.Is(cursor) {
			result = append(result, map[string]string{
				"iso":     cursor.Format("2006-01-02"),
				"numeric": cursor.Format("20060102"),
			})
		}
	}
	return result
}

func parsePositiveInt(value string) int {
	if value == "" {
		return 0
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func parseFullDate(value string) (time.Time, error) {
	t, err := parseWorkdayDate(value)
	if err != nil {
		return time.Time{}, err
	}
	return time.Date(t.Year(), t.Month(), t.Day(), 15, 0, 0, 0, t.Location()), nil
}

func parseDaysParam(value string) []int {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	days := make([]int, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if n, err := strconv.Atoi(part); err == nil && n > 0 {
			days = append(days, n)
		}
	}
	return days
}

func parseBool(value string) bool {
	if value == "" {
		return false
	}
	switch strings.ToLower(value) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func fetchStockKlineAllTDX(code, klineType string) ([]*protocol.Kline, error) {
	switch strings.ToLower(klineType) {
	case "minute1":
		resp, err := client.GetKlineMinuteAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "minute5":
		resp, err := client.GetKline5MinuteAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "minute15":
		resp, err := client.GetKline15MinuteAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "minute30":
		resp, err := client.GetKline30MinuteAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "hour":
		resp, err := client.GetKlineHourAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "day":
		resp, err := client.GetKlineDayAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "week":
		resp, err := client.GetKlineWeekAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "month":
		resp, err := client.GetKlineMonthAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "quarter":
		resp, err := client.GetKlineQuarterAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "year":
		resp, err := client.GetKlineYearAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	default:
		return nil, fmt.Errorf("不支持的K线类型: %s", klineType)
	}
}

func fetchStockKlineAllTHS(code, klineType string) ([]*protocol.Kline, error) {
	resp, err := getQfqKlineDay(code)
	if err != nil {
		return nil, err
	}

	switch strings.ToLower(klineType) {
	case "", "day":
		return resp.List, nil
	case "week":
		return convertToWeekKline(resp).List, nil
	case "month":
		return convertToMonthKline(resp).List, nil
	default:
		return nil, fmt.Errorf("同花顺接口暂仅支持 type=day/week/month")
	}
}

func respondKlineSuccess(w http.ResponseWriter, source, klineType string, list []*protocol.Kline) {
	kType := strings.ToLower(klineType)
	meta := map[string]interface{}{
		"source": source,
		"type":   kType,
	}

	switch source {
	case "tdx":
		meta["batch_limit"] = 800
		meta["notes"] = []string{
			"通达信单次底层请求最多返回 800 条数据，服务端已顺序拼接全量结果",
			"对于上市时间较长的标的，请预估调用耗时（通常 1-5 秒），客户端可增加超时时间",
		}
	case "tdx-exhq":
		// 港股扩展行情(ExHq)日线, 与 "tdx" 同为 800 条/页拼接 (2026-11-14)
		meta["batch_limit"] = 800
		meta["notes"] = []string{
			"港股走扩展行情(ExHq)不复权日线, 单次底层请求最多 800 条, 服务端已顺序拼接全量结果",
		}
	case "ths":
		meta["batch_limit"] = len(list)
		meta["notes"] = []string{
			"同花顺接口一次性返回前复权数据，响应时长取决于网络与标的数据量（通常 2-8 秒）",
			"建议调用方在 Python 等客户端中设置 ≥10 秒超时时间，并准备兜底策略",
		}
	default:
		meta["notes"] = []string{"未知数据源，请检查 source 参数"}
	}

	successResponse(w, map[string]interface{}{
		"count": len(list),
		"list":  list,
		"meta":  meta,
	})
}

func fetchIndexAll(code, klineType string) ([]*protocol.Kline, error) {
	switch strings.ToLower(klineType) {
	case "minute1":
		resp, err := client.GetIndexAll(protocol.TypeKlineMinute, code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "minute5":
		resp, err := client.GetIndexAll(protocol.TypeKline5Minute, code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "minute15":
		resp, err := client.GetIndexAll(protocol.TypeKline15Minute, code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "minute30":
		resp, err := client.GetIndexAll(protocol.TypeKline30Minute, code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "hour":
		resp, err := client.GetIndexAll(protocol.TypeKline60Minute, code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "week":
		resp, err := client.GetIndexWeekAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "month":
		resp, err := client.GetIndexMonthAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "quarter":
		resp, err := client.GetIndexQuarterAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "year":
		resp, err := client.GetIndexYearAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	case "day":
		fallthrough
	default:
		resp, err := client.GetIndexDayAll(code)
		if err != nil {
			return nil, err
		}
		return resp.List, nil
	}
}

// parseKlineDateRange 解析 start_date/end_date, 缺省时不报错(返回 zero 值表示不限制)
func parseKlineDateRange(r *http.Request) (start, end time.Time, err error) {
	if s := r.URL.Query().Get("start_date"); s != "" {
		start, err = parseFullDate(s)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("start_date 格式错误: %w", err)
		}
	}
	if e := r.URL.Query().Get("end_date"); e != "" {
		end, err = parseFullDate(e)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("end_date 格式错误: %w", err)
		}
	}
	if !start.IsZero() && !end.IsZero() && start.After(end) {
		return time.Time{}, time.Time{}, errors.New("start_date 早于 end_date")
	}
	return start, end, nil
}

// inDateRange 检查 t 是否在 [start, end] 区间内, 零值表示不限
func inDateRange(t, start, end time.Time) bool {
	if !start.IsZero() && t.Before(start) {
		return false
	}
	if !end.IsZero() && t.After(end) {
		return false
	}
	return true
}

// handleGetTurnover 获取个股换手率序列
// 计算逻辑: turnover = kline.Volume * 100 / 流通股本 * 100,单位为百分比
// volume 单位为手 (1 手 = 100 股),所以乘 100 转成股
func handleGetTurnover(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	if code == "" {
		errorResponse(w, "股票代码不能为空")
		return
	}

	start, end, err := parseKlineDateRange(r)
	if err != nil {
		errorResponse(w, err.Error())
		return
	}

	// 拉取日K线 (不复权,换手率与价格无关)
	// 港股分流(错票修复 2026-11-14): 此处日K是 A 股标准行情, 港股进入只会拿到
	// 错票数据, 且 gbbq 股本不覆盖港股 —— 明确报错
	if isHKCode(code) {
		errorResponse(w, "港股暂不支持换手率查询(gbbq 股本数据不覆盖港股)")
		return
	}
	klines, err := client.GetKlineDayAll(code)
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取K线失败: %v", err))
		return
	}

	list := make([]map[string]any, 0, len(klines.List))
	for _, k := range klines.List {
		if k == nil {
			continue
		}
		if !inDateRange(k.Time, start, end) {
			continue
		}
		// 取当日生效的流通股本
		eq := gbbq.GetEquity(code, k.Time)
		var turnover float64
		var floatShares int64
		if eq != nil && eq.Float > 0 {
			// TDX 成交量单位是手,需 * 100 转成股
			turnover = float64(k.Volume*100) / float64(eq.Float) * 100
			floatShares = eq.Float
		}
		list = append(list, map[string]any{
			"date":     k.Time.Format("2006-01-02"),
			"turnover": turnover,
			"float":    floatShares,
		})
	}

	successResponse(w, map[string]any{
		"code":  protocol.AddPrefix(code),
		"count": len(list),
		"list":  list,
	})
}

// handleRefreshGbbq 主动触发 gbbq 数据拉取
// POST /api/gbbq/refresh
// 请求体: {"codes": ["sh600000", ...]}  // 可选, 缺省 = 全量
// 响应: { success_count, failed_count, failed: {code: err}, duration_ms }
// 注意: 同步阻塞, 全量 11000+ 只约 9 分钟, 客户端需要 -m 600 以上的超时
func handleRefreshGbbq(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, "只支持 POST 请求")
		return
	}
	if gbbq == nil {
		errorResponse(w, "gbbq 管理器未初始化")
		return
	}

	// 请求体可能为空 (e.g. `{}` 或全空) => 全量
	var req struct {
		Codes []string `json:"codes"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			errorResponse(w, "请求参数错误: "+err.Error())
			return
		}
	}

	start := time.Now()
	success, failed, err := gbbq.Refresh(req.Codes)
	if err != nil {
		errorResponse(w, fmt.Sprintf("刷新 gbbq 失败: %v", err))
		return
	}

	// failed map 转 string-string (JSON 序列化不友好)
	failedMap := make(map[string]string, len(failed))
	for code, e := range failed {
		failedMap[code] = e.Error()
	}

	successResponse(w, map[string]any{
		"success_count": len(success),
		"failed_count":  len(failed),
		"failed":        failedMap,
		"duration_ms":   time.Since(start).Milliseconds(),
	})
}

// handleGetGbbq 获取个股股本变迁/除权除息记录
// TDX 推送时间 15:00 = ex-day 当日,即为对外有效日期,不再 +24h
func handleGetGbbq(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	if code == "" {
		errorResponse(w, "股票代码不能为空")
		return
	}

	start, end, err := parseKlineDateRange(r)
	if err != nil {
		errorResponse(w, err.Error())
		return
	}

	fullCode := protocol.AddPrefix(code)
	equity := make([]map[string]any, 0)
	xrxd := make([]map[string]any, 0)

	if gbbq != nil {
		for _, g := range gbbq.All()[fullCode] {
			if g == nil {
				continue
			}
			// TDX 推 15:00 = ex-day 当日 15:00, 即为对外有效日期。
			// 不要再 +24h,否则下游会出现"原始行 + 次日行"双行入库,
			// 触发重复事件导致 ex-day 错误地多叠加一次除权修正。
			effectiveDate := g.Time
			if !inDateRange(effectiveDate, start, end) {
				continue
			}
			d := effectiveDate.Format("2006-01-02")
			if g.IsEquity() {
				e := g.Equity()
				equity = append(equity, map[string]any{
					"date":     d,
					"category": e.Category,
					"float":    e.Float,
					"total":    e.Total,
				})
			}
			if g.IsXRXD() {
				x := g.XRXD()
				xrxd = append(xrxd, map[string]any{
					"date":        d,
					"fenhong":     x.Fenhong,
					"peigujia":    x.Peigujia,
					"songzhuangu": x.Songzhuangu,
					"peigu":       x.Peigu,
				})
			}
		}
	}

	successResponse(w, map[string]any{
		"code":   fullCode,
		"equity": equity,
		"xrxd":   xrxd,
	})
}

// handleGetKlineIndexHistory 获取指数/板块历史日K线
// 仅日 K,不不复权,日期范围可选
func handleGetKlineIndexHistory(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	if code == "" {
		errorResponse(w, "指数代码不能为空")
		return
	}

	start, end, err := parseKlineDateRange(r)
	if err != nil {
		errorResponse(w, err.Error())
		return
	}

	klines, err := client.GetIndexDayAll(code)
	if err != nil {
		errorResponse(w, fmt.Sprintf("获取指数K线失败: %v", err))
		return
	}

	list := make([]*protocol.Kline, 0, len(klines.List))
	for _, k := range klines.List {
		if k == nil {
			continue
		}
		if !inDateRange(k.Time, start, end) {
			continue
		}
		list = append(list, k)
	}

	successResponse(w, map[string]any{
		"count": len(list),
		"list":  list,
	})
}

// snapshotCache 缓存当日快照, 避免同日重复拉取.
// Key: YYYY-MM-DD (当天日期, 跨日自动失效, 重新拉取).
// Value: successResponse 的 map[string]any 载荷 (包含 date/count/list/failed).
// 设计取舍: 缓存的是已格式化的响应, 不是 raw Kline, 命中后 < 1ms 直接返回.
var snapshotCache sync.Map

// handleMarketSnapshot 全市场当日 K 线断面
// 用于: 量化系统每天 16:00 调一次, 拉全市场 5300+ 只 OHLCV 入 MySQL
// 设计: 4 路并发 (manager.Pool) + chunkSize=64 + 失败二次重试 + 同日内存缓存
// 性能: 串行 ~10-15 分钟 -> 并发 ~3-5 分钟, 命中缓存 < 1ms
// 字段: code/open/high/low/close/volume/last_close/change_pct
// - 价格/昨收: 厘 (×0.001 = 元)
// - 成交量: 手 (×100 = 股)
// - change_pct: 百分比, 直接由 protocol.Kline.RiseRate() 返回
// 不返回 name/date/amount/change, 减少响应体积
// 注意: 此端点首次拉取耗时长 (3-5 分钟), 客户端要设大超时 (curl -m 600)
func handleMarketSnapshot(w http.ResponseWriter, r *http.Request) {
	if tdx.DefaultCodes == nil {
		errorResponse(w, "代码库未初始化")
		return
	}
	today := time.Now().Format("2006-01-02")

	// 1) 同日内存缓存命中 (P0-6): 跨日自动失效
	if cached, ok := snapshotCache.Load(today); ok {
		successResponse(w, cached)
		return
	}

	codes := tdx.DefaultCodes.GetStockCodes() // 5300+ 只

	// 2) 4 路并发拉取 (P0-5): chunkSize=64, 走 manager.Pool
	snapshots, failed, err := extend.PullDaySnapshotForCodes(manager, codes)
	if err != nil {
		log.Printf("部分股票快照拉取失败: %v", err) // 不阻断,继续返回成功的
	}

	// 3) 失败股票二次重试 (P0-7): 500ms 延迟, 仅一次
	if len(failed) > 0 {
		log.Printf("快照拉取首次失败 %d 只, 500ms 后二次重试", len(failed))
		time.Sleep(500 * time.Millisecond)
		retried, stillFailed, retryErr := extend.PullDaySnapshotForCodes(manager, failed)
		if retryErr != nil {
			log.Printf("快照二次重试部分失败: %v", retryErr)
		}
		for k, v := range retried {
			snapshots[k] = v
		}
		failed = stillFailed
	}

	list := make([]map[string]any, 0, len(snapshots))
	for _, code := range codes {
		k, ok := snapshots[code]
		if !ok {
			continue
		}
		list = append(list, map[string]any{
			"code":       code,
			"open":       k.Open,
			"high":       k.High,
			"low":        k.Low,
			"close":      k.Close,
			"volume":     k.Volume,
			"last_close": k.Last,
			"change_pct": k.RiseRate(),
		})
	}

	resp := map[string]any{
		"date":   today,
		"count":  len(list),
		"list":   list,
		"failed": failed,
	}

	// 4) 写入当日缓存 (P0-6): 下一次同日调用直接命中
	snapshotCache.Store(today, resp)
	successResponse(w, resp)
}

// ===================== 盘后数据端点(zhb 缓存, 见 server_zhb.go) =====================

// blockItem /api/blocks 单个板块条目。
type blockItem struct {
	Name      string   `json:"name"`       // 板块名称
	Index     string   `json:"index"`      // 板块指数代码(880xxx/881xxx), 指数板块(zs)无此码为空
	Ref       string   `json:"ref"`        // 行业分类码: hy=通达信 T 码, sw=申万 X 码, gn/fg/zs/sp 为空; 即 /api/tdx-hy 的 tdx_hy/sw_hy 前缀键
	Type      uint16   `json:"type"`       // 通达信原始类型码
	TypeName  string   `json:"type_name"`  // 中文类型名
	Source    string   `json:"source"`     // 来源标识: gn/hy/fg/zs/sp
	CodeCount int      `json:"code_count"` // 成分股数量
	Codes     []string `json:"codes"`      // 成分股, 6 位代码(sp 的 7 位市场前缀格式已归一)
}

// handleGetBlocks 行业/概念/风格地域/指数/专业板块全量及成分股。
// 数据源 zhb.zip 盘后包(每交易日一份), 首次或过期请求会同步触发刷新(实测约 6-8s, 客户端超时 >=30s)。
// ?type=gn,hy,fg,zs,sp 过滤, 缺省返回全部 5 类。
func handleGetBlocks(w http.ResponseWriter, r *http.Request) {
	want, errMsg := zhbQueryTypes(r.URL.Query().Get("type"))
	if errMsg != "" {
		errorResponse(w, errMsg)
		return
	}
	snap, err := zhbGet(false)
	if err != nil {
		errorResponse(w, "盘后数据不可用: "+err.Error())
		return
	}
	all := len(want) == 0
	items := make([]*blockItem, 0, 1024)
	for _, t := range zhbBlockTypes {
		if !all && !want[t.key] {
			continue
		}
		for _, b := range snap.blocks[t.key] {
			items = append(items, &blockItem{
				Name: b.Name, Index: b.Index, Type: b.Type,
				Ref:   b.Ref,
				TypeName: t.typeName, Source: t.key,
				CodeCount: len(b.Codes), Codes: b.Codes,
			})
		}
	}
	if all || want["sp"] {
		for _, b := range snap.sp {
			codes := make([]string, 0, len(b.Codes))
			for _, c := range b.Codes {
				codes = append(codes, zhbStripMarketCode(c))
			}
			items = append(items, &blockItem{
				Name: b.Name, TypeName: zhbBlockTypeName("sp"), Source: "sp",
				CodeCount: len(codes), Codes: codes,
			})
		}
	}
	if all || want["sw"] {
		for _, b := range snap.sw {
			items = append(items, &blockItem{
				Name: b.Name, Index: b.Index, Type: b.Type,
				Ref:   b.Ref,
				TypeName: zhbBlockTypeName("sw"), Source: "sw",
				CodeCount: len(b.Codes), Codes: b.Codes,
			})
		}
	}
	successResponse(w, map[string]any{
		"count":      len(items),
		"stat_date":  snap.statDate,
		"fetched_at": snap.fetchedAt.Format(time.DateTime),
		"errors":     snap.errors,
		"list":       items,
	})
}

// tdxStatItem /api/tdx-stat 单行(仅输出已核验命名字段 + 35 槽位原始值)。
type tdxStatItem struct {
	Market    uint8    `json:"market"`     // 0=深 1=沪 2=京
	Code      string   `json:"code"`       // 6 位代码
	Date      string   `json:"date"`       // 数据日期 YYYYMMDD
	PETTM     float64  `json:"pettm"`      // 市盈率 TTM(已核验)
	PEStatic  float64  `json:"pe_static"`  // 静态市盈率(已核验)
	DivYield  float64  `json:"div_yield"`  // 股息率%(通达信口径, 已核验)
	TrendDays int      `json:"trend_days"` // 连涨连跌天数, 正涨负跌(已核验)
	ChangePct float64  `json:"change_pct"` // 当日涨跌幅%(已核验)
	Chg5      float64  `json:"chg5"`       // 5 日涨跌幅%(已核验)
	Chg10     float64  `json:"chg10"`      // 10 日涨跌幅%(已核验)
	Chg20     float64  `json:"chg20"`      // 20 日涨跌幅%(已核验)
	Chg60     float64  `json:"chg60"`      // 60 日涨跌幅%(已核验)
	ChgYTD    float64  `json:"chg_ytd"`    // 年初至今涨跌幅%, 基准上年末(已核验)
	Fields    []string `json:"fields"`     // 全部 35 个原始字段(0 基), 槽位说明见顶层 field_names
}

// handleGetTdxStat 全市场盘后统计(tdxstat.cfg, 无逐股请求)。
// 响应约 10MB(8055 行 × 35 槽位), 供下游每日落库沉淀估值/动量历史。
func handleGetTdxStat(w http.ResponseWriter, r *http.Request) {
	snap, err := zhbGet(false)
	if err != nil {
		errorResponse(w, "盘后数据不可用: "+err.Error())
		return
	}
	list := make([]*tdxStatItem, 0, len(snap.stat))
	for _, s := range snap.stat {
		list = append(list, &tdxStatItem{
			Market: s.Market, Code: s.Code, Date: s.Date,
			PETTM: s.PETTM, PEStatic: s.PEStatic, DivYield: s.DivYield,
			TrendDays: s.TrendDays, ChangePct: s.ChangePct,
			Chg5: s.Chg5, Chg10: s.Chg10, Chg20: s.Chg20, Chg60: s.Chg60, ChgYTD: s.ChgYTD,
			Fields: s.Fields,
		})
	}
	successResponse(w, map[string]any{
		"date":        snap.statDate,
		"count":       len(list),
		"field_names": zhbFieldStat,
		"errors":      snap.errors,
		"list":        list,
	})
}

// tdxStat2Item /api/tdx-stat2 单行(仅输出已核验命名字段 + 21 槽位原始值)。
type tdxStat2Item struct {
	Market     uint8    `json:"market"`       // 0=深 1=沪 2=京
	Code       string   `json:"code"`         // 6 位代码
	Date       string   `json:"date"`         // 数据日期 YYYYMMDD
	Amount     float64  `json:"amount_today"` // 今日成交额(万元, 已核验)
	AmountPrev float64  `json:"amount_prev"`  // 昨日成交额(万元, 已核验)
	IPOPrice   float64  `json:"ipo_price"`    // IPO 发行价(已核验)
	High52W    float64  `json:"high_52w"`     // 52 周最高价(已核验)
	Low52W     float64  `json:"low_52w"`      // 52 周最低价(已核验)
	BlockIndex string   `json:"block_index"`  // 所属/领涨板块指数代码(880xxx, 已核验)
	Fields     []string `json:"fields"`       // 全部 21 个原始字段(0 基)
}

// handleGetTdxStat2 全市场资金流向 + 板块归属(tdxstat2.cfg)。
// 注意: zhb.zip 不含融资融券数据(上游已对东财两融全字段比对确认)。
func handleGetTdxStat2(w http.ResponseWriter, r *http.Request) {
	snap, err := zhbGet(false)
	if err != nil {
		errorResponse(w, "盘后数据不可用: "+err.Error())
		return
	}
	list := make([]*tdxStat2Item, 0, len(snap.stat2))
	for _, s := range snap.stat2 {
		list = append(list, &tdxStat2Item{
			Market: s.Market, Code: s.Code, Date: s.Date,
			Amount: s.Amount, AmountPrev: s.AmountPrev,
			IPOPrice: s.IPOPrice, High52W: s.High52W, Low52W: s.Low52W,
			BlockIndex: s.BlockIndex,
			Fields:     s.Fields,
		})
	}
	successResponse(w, map[string]any{
		"date":        snap.statDate,
		"count":       len(list),
		"field_names": zhbFieldStat2,
		"errors":      snap.errors,
		"list":        list,
	})
}

// tdxHyItem /api/tdx-hy 单行。
type tdxHyItem struct {
	Market uint8  `json:"market"` // 0=深 1=沪
	Code   string `json:"code"`   // 6 位代码
	TdxHy  string `json:"tdx_hy"` // 通达信新行业代码(T 前缀)
	SwHy   string `json:"sw_hy"`  // 申万行业代码(X 前缀)
}

// handleGetTdxHy 全市场个股行业归属(tdxhy.cfg, 通达信行业 + 申万行业)。
// ?code= 可选单股过滤(600000.SH / sh600000 / 600000 均可)。
// 覆盖沪深 5663 只(不含北交所); 全市场统计见 /api/tdx-stat(含京市)。
func handleGetTdxHy(w http.ResponseWriter, r *http.Request) {
	snap, err := zhbGet(false)
	if err != nil {
		errorResponse(w, "盘后数据不可用: "+err.Error())
		return
	}
	var code6 string
	if param := strings.TrimSpace(r.URL.Query().Get("code")); param != "" {
		code6 = normalizeCode(param)
		if code6 == "" {
			errorResponse(w, "无法识别的股票代码: "+param)
			return
		}
	}
	list := make([]*tdxHyItem, 0, len(snap.hy))
	for _, v := range snap.hy {
		if code6 != "" && v.Code != code6 {
			continue
		}
		list = append(list, &tdxHyItem{Market: v.Market, Code: v.Code, TdxHy: v.TdxHy, SwHy: v.SwHy})
	}
	successResponse(w, map[string]any{
		"count":     len(list),
		"stat_date": snap.statDate,
		"errors":    snap.errors,
		"list":      list,
	})
}

// handleRefreshZhb 强制刷新盘后数据缓存(zhb.zip + 板块文件 + 行业归属, 实测约 6-8s)。
// 与 GET 的自动过期刷新共用同一份缓存; 模式对齐 POST /api/gbbq/refresh。
func handleRefreshZhb(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, "只支持 POST 请求")
		return
	}
	start := time.Now()
	snap, err := zhbGet(true)
	if err != nil {
		errorResponse(w, "刷新失败: "+err.Error())
		return
	}
	successResponse(w, map[string]any{
		"duration_ms": time.Since(start).Milliseconds(),
		"stat_date":   snap.statDate,
		"fetched_at":  snap.fetchedAt.Format(time.DateTime),
		// 退避截止 unix 秒, 0=无退避(已拿到期望日期)。非 0 说明上游尚未发布当日盘后包,
		// stat_date 为上一交易日属正常, 窗口内 GET 直接复用本快照不再重复下载。
		"cooldown_until": zhbCooldownUntil.Load(),
		"errors":         snap.errors,
		"counts": map[string]int{
			"blocks_gn": len(snap.blocks["gn"]),
			"blocks_hy": len(snap.blocks["hy"]),
			"blocks_fg": len(snap.blocks["fg"]),
			"blocks_zs": len(snap.blocks["zs"]),
			"sp":        len(snap.sp),
			"sw":        len(snap.sw),
			"stat":      len(snap.stat),
			"stat2":     len(snap.stat2),
			"hy":        len(snap.hy),
		},
	})
}
