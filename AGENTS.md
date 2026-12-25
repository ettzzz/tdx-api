# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

A Go library + HTTP/Web frontend for retrieving Chinese A-share stock data via the 通达信 (TDX) binary protocol, with a SQLite-backed `Codes` cache, a connection pool, and an `extend` package for batch K-line pulling and 同花顺 (THS) 前复权 (forward-adjusted) data. Forks [`injoyai/tdx`](https://github.com/injoyai/tdx).

The repository contains **two Go modules**:

| Path | Module | Purpose |
|------|--------|---------|
| `/` | `github.com/injoyai/tdx` | Core library: protocol, client, pool, codes, workday, manage |
| `/web` | `web` (local replace `=> ../`) | HTTP API + static frontend |

Always run `go` commands from the module that owns the code under edit. Edits inside `web/` need `cd web` first.

## Commands

### Build & run

```bash
# Library (root)
go build ./...

# HTTP server (must use "." — see caveat below)
cd web && go run .

# Docker
docker-compose up -d
docker-compose logs -f stock-web
docker-compose down
```

**Caveat:** The README explicitly forbids `go run server.go` from `web/`. The web package is `package main` spread across `server.go`, `server_api_extended.go`, `tasks.go`, and `data/` — running a single file skips the other handlers.

### Tests

```bash
# Protocol round-trip / parser tests live in /protocol
cd /Users/eee/Desktop/git_repos/tdx-api
go test ./protocol/...

# Extend (spider-ths has a live HTTP test — requires network to d.10jqka.com.cn)
go test ./extend/...
```

Test layout:
- `protocol/model_*_test.go` - 协议层单元测试(quote, kline, gbbq, history trade 等)
- `extend/spider-ths_test.go` - 同花顺前复权 HTTP 拉取,需要外网到 `d.10jqka.com.cn`

The library has no top-level `_test.go` files. The protocol package is the only place with unit tests.

### Live API smoke test

`scripts/run_api_checks.py` hits ~50 endpoints against a locally running server. Uses the repo-local venv `.venv/`（宿主机无系统级 pip，依赖装在 venv 里，`.gitignore` 已排除）and the server on `127.0.0.1:8080`:

```bash
# 首次: python3 -m venv .venv && .venv/bin/pip install requests
go run .  # in web/
.venv/bin/python scripts/run_api_checks.py
```

宿主机（Debian bullseye, python3.9）没有 `pip3`/`requests`，直接 `python3 scripts/run_api_checks.py` 会 ImportError——必须走 `.venv/bin/python`。

## Architecture

### Layering

```
web/                      ← HTTP handlers (net/http, no framework)
  ├─ server.go            core endpoints (quote, kline, minute, trade, search, stock-info, tasks)
  ├─ server_api_extended.go  extended endpoints (~20 more, incl. kline-all/tdx, kline-all/ths)
  └─ tasks.go             in-memory TaskManager with context-cancel

extend/                   ← higher-level utilities built on tdx
  ├─ pull-kline.go        PullKline: cron-scheduled full-history K-line pull to SQLite
  ├─ pull-trade.go        PullTrade: same for tick data
  ├─ codes-server.go      standalone HTTP server for codes.db (/stocks, /etfs)
  ├─ codes-bj.go          BJ exchange code fetcher
  ├─ income.go            N-day return calc over K-lines
  ├─ spider-ths.go        THS HTTP scraper for 前复权/后复权 day K-line
  └─ ths-factor.go        forward/back adjustment factor computation

(/) protocol/             ← binary wire format (no I/O)
  ├─ frame.go             Frame encode/decode, ReadFrom rsc → Response
  ├─ const.go             message type codes (0x053E=quote, 0x052D=kline, ...)
  ├─ model_quote.go       5-level quote (Decode)
  ├─ model_kline.go       all K-line periods
  ├─ model_minute.go      intraday minute bars
  ├─ model_trade.go       intraday ticks
  ├─ model_history_*.go   date-scoped minute/trade pulls
  └─ types_price.go       Price is int64 in 厘 (1/100 yuan); Float64() helper

(/) client.go             ← Client (high-level), DialDefault, heartbeat + connect + 假死看门狗
(/) dial.go               ← 5 dial strategies: TCP / Host round-robin / Random / Range(串行) / Race(并发竞速)
(/) pool.go               ← bounded channel pool; Do() / Go() helpers
(/) codes.go              ← Codes backed by xorm (SQLite or MySQL) — code cache
(/) workday.go            ← Workday backed by xorm — trading-day calendar
(/) manage.go             ← Manage: pool + Codes + Workday + cron
(/) hosts.go              ← TDX server IPs (SH/BJ/GZ/WH) + SortHosts 并发测速(有界等待, 空结果不回写)
(/) client_bj_code.go     BJ-specific code list
```

### TDX protocol flow

1. `Client.Write(connect.Frame())` — handshake (model_connect.go).
2. Server pushes 30s heartbeat (`MHeart`) via `GoTimerWriter`.
3. Each request = `Frame{ MsgID, Control:0x01, Type:<msgCode>, Data }`. Single client, single TCP connection; concurrent calls are serialized through `Wait` (a 2s gate in `client.go:79`).
4. `client.Event.OnReadFrom = protocol.ReadFrom` splits the TCP stream into frames by `Prefix 0x0C`; `OnDealMessage` dispatches by `Type`.
5. Response `data` field is zlib-compressed for some message types (handled in `frame.go Decode`).

### Connection pooling

`Pool` (pool.go) is a fixed-size channel of `*Client`. `Manage` (manage.go) wraps it and adds `Codes`, `Workday`, and a `robfig/cron` scheduler. Use `Manage.Pool.Do(fn)` for one-off and `Pool.Go(fn)` for fire-and-forget.

`FastHosts` (hosts.go) TCP-pings all server IPs in parallel and sorts by latency — used to pick the best server on startup.

### 连接健壮性 (2026-10-13, 下游 trader_harness 故障复盘落地)

- **`DialDefault` 走并发竞速拨号 `NewRaceDial`** (dial.go): 全部主机同时 `net.DialTimeout(2s)` 取最先成功, 其余连接立即关闭。单台拒连不再像 `NewRangeDial`(串行, 每台拒连 sleep 2s, 最坏 ~20s+, 仍保留给 extend/httpserver) 那样拖慢重拨, 最坏窗口 ≈ 2s。日志带 `[重拨]` 前缀: 开始台数/每台拒绝/成功(地址+耗时)/全部失败。
- **`NewRaceDial(nil)` 每次拨号动态读取包级 `Hosts`** (经 `hostSnapshot`/`hostsMu`), 而 `DialHostsRange` 是调用时一次性快照 —— 想让重测结果对重拨生效必须走 Race 入口。
- **主机列表维护**: web 层启动 `SortHosts(2s)` 测速 + **每 10 分钟后台重测回写** (web/server.go init)。`SortHosts`/`SortExHosts` 已加固: "至少一台成功"等待最多再等一个 timeout(全部不可达时返回空而非挂死); **空结果不回写** Hosts(防网络抖动清空列表)。
- **连接假死看门狗** (client.go `startZombieWatchdog`, 每个客户端常驻): TCP 半开时既无断开事件也无重拨日志、请求持续"超时"(2026-10-13 14:47~14:53 下游三连 P0 即此形态)。触发条件(同时满足才主动断开重拨): ①超 120s 无任何服务器下行(`onDealMessage` 探针, 心跳 30s/轮); ②最近 5 分钟内有请求等待超时(`SendFrame` 打点) —— 双条件避免误伤夜间纯空闲连接。发现延迟上界 ≈ 30s 巡检 + 2s 竞速拨号。**勿用 ios 库的 `SetReadTimeout`**: v1.2.6 实现缺陷, 定时器不随读数据重置, 等于无条件定期断连。
- **错误文案是跨仓契约**: `/api/quote` 等返回 `message` 含 **"超时"** 时, 下游 harness 判为瞬态并重试(2s/5s 退避) —— 不要改 `获取行情失败: %v` 的格式或 wait 库的 "超时" 文案。下游同时明确**不要**失败回退缓存旧价(close-based 纪律链宁可失败不吃陈旧数据)。

### 港股行情与请求帧污染 (2026-10-14, 下游移交单落地)

- **TDX 服务端按固定结构逐字节解析请求帧, 对字节流错位零容忍**(实测单字节杂散即可让连接后续请求全部超时)。所有标准协议帧的代码域必须是 **1 字节市场 + 6 字节代码** —— `protocol.PadCode6` 负责右侧 `\x00` 补齐, quote/kline/trade/gbbq/minute/history_*/callAuction 的 Frame 构建器均已接入。**任何新帧构建器嵌入代码必须走 PadCode6**, 否则 5 字节代码(港股/美股/期货)会造成帧短 1 字节: 服务端等满超时不回包, 且吃掉紧随其后的下一帧首字节 —— 一次坏请求污染一个后续请求(2026-10-14 15:12/15:30 下游 patrol P0 的根因; 机制验证工具 `tools/hkprobe`)。
- **标准行情主机(7709)不提供港股**: 即使帧格式正确, market=31(港股)的报价也会被服务端静默映射成深市错票数据(实测 hk00100 → 返回 sz000100 行情)。因此 `Client.GetQuote` 对非沪深京市场**显式拒绝**(错误文案含市场名, 不含"超时", 下游不会误重试)。
- **港股报价走扩展行情(7727, TdxExHq)**: web 层 `web/server_hk.go` 懒加载独立连接(启动预热, 失败 8s 拨号预算, 假死自动重拨一次), `handleGetQuote` 按市场分流(`getQuotesMixed`), 混合批次(港股+A股)结果保持入参顺序。ExHq 报价(float 元)经 `exQuoteToQuote` 转成与 A 股同形状的 Quote(厘), Exchange=31。
- **港股历史K线: 三类 kline-history 端点(kline-history / -ths / -qfq / -tdx)对港股统一分流 ExHq ExBars(category 9 日K, 不复权)** (`handleHKKlineHistory`)。港股没有 gbbq(实测 hk00700 gbbq count=0, gbbq 即 A 股除权除息机制, `GetStockCodes` 只出 A 股故 refresh 也拉不到), 因此港股无前复权能力; 港股日K `Last` 恒 0(昨收取前一交易日 Close)。**单位已归一化(v2.1.7, 下游复测修正)**: 价格一律 `protocol.Yuan()`(×1000, 勿手写 ×100 —— Price 的厘 = 0.001 元, 见 types_price.go Float64()/1000); quote 的 Last=昨收(PreClose)、Close=现价(对齐 A 股语义); ExBars 的 Trade 对港股是万股, kline Volume 统一 ×10000 转股, 与 quote 的 ZongLiang(股) 同单位可比(下游放量判定依赖)。分流同时堵住了"港股代码发往标准主机拿错票数据"的通道(v2.1.5 实测标准主机把 hk00100 静默映射成 sz000100)。
- **`/api/quote` 失败必写服务端日志**(`[quote] 获取行情失败 codes=...`), 2026-10-14 事故中"服务端零日志"已修复, 排查不再依赖外部探测。
- **指数行情价格缩放是已知显示 bug(未修)**: `999999` 是上证指数别名(sh000001 同数据), 指数原始价格单位 0.001 而解码按 0.01(厘) → 显示 ×10(如 3800860 实为 3800.86 点)。下游勿将指数 quote 的 Kline 价格直接入库; 待另开单按 Codes 的 Decimal 修正。

### 量比端点 (2026-10-28, `web/server_volume_ratio.go`, 下游实盘/回测双场景)

- **通达信线性口径是跨仓契约**: `量比(t) = 当日累计量(t) ÷ (前5交易日平均每分钟量 × 已开市分钟数(t))`。分母只需日级数据(5日总量÷1200, 一次日K请求), 不依赖任何日内粒度数据; 分子统一 5 秒粒度单条计算路径, 分钟级是 5s 序列的整分钟边界点过滤(累计口径下边界点即分钟值, 已实测 240/240 与分时 bar 直算两小数一致)。**与 `/api/realtime/quote` 的 `volume_ratio`(同时段累计均值口径, 需 preheat 窗口)是两套并存口径, 勿混用也勿互相"修齐"**。
- `GET /api/volume-ratio?codes=`(实盘快照, ≤20只): 分母日内内存备忘(`vrDenCache`, 当日有效, 非落库), 首查每只 1 个日K请求, 之后仅 1 个批量 quote(20 只实测 ≈60ms), 下游按 ≥5s 轮询。竞价量计入分子; elapsed=0(未开盘/09:25-09:30)时 ratio=null; quote 的 Kline.Time 非当日(节假日未滚动)给 per-item "非当日行情" 错误。
- `GET /api/volume-ratio/history?code=&date=&granularity=5s|1m`(回测, 5s=2880 点 / 1m=240 点, 缺省 5s): 分子由历史分时成交 tick 重建——**tick 只带 HH:MM 无秒**(时间字段是 uint16 分钟数, 协议级限制, 上游同), 但服务器按 3 秒快照推送, 分钟内第 k 条置于 `[k*3, k*3+3)` 窗口, 分钟边界只计已完结窗口 → **边界累计精确等于分时 bar(实测对齐)**; 竞价(09:25)全部置于 t=0; **11:30/15:00 标签的 tick 属早盘/午盘最后一个 3 秒窗口(7197/14397), 收盘集合竞价量在 15:00 bar 里, 勿把边界窗口算到全天之外**(rc1 曾因 +57 偏移静默丢 15:00 bar, 下游复盘定位)。分母目标日前 ≤5 交易日现算无备忘(停牌日无 bar 按个股实际交易日滚动); **日K必须从最近往回翻页取(800根/页), 只取最近 N 根会让 N 个交易日前的目标日筛空报"无日K数据"**(rc1 下游问题1)。
- **非沪深京按只前置过滤**(`vrAShare`): GetQuote 对港股等非沪深京是整批拒绝, 一只坏码曾拖垮整批(实测已修); 历史端点直接报错。
- 数据完整性: 全天 5s 桶加总与日K量**逐手一致(±1手取整)**; 15:00 后盘后 tick(大宗/盘后定价)不计入, 与日K口径一致。历史端点取**当日盘中**数据不可靠(盘后才完整), 盘中走实时端点。tick 保留实测 ≥630 自然日; 分母日K翻页取, 覆盖任意老日期。
- 数值锚点(rc2, 可回归): 300613 2026-10-28: 09:30:05=278.01 / 09:31:00=56.98 / 09:35:00=38.02 / 收盘=1.0795; 600519 2026-10-27: 收盘=0.9232(15:00 bar 1382手已含)。

### 港股分钟级与错票修复 (2026-11-14, 下游移交单落地, `web/server_hk_minute.go`)

- **错票通道已全量封堵**: `handleGetMinute` / `handleGetKline` / `handleGetTrade` / `handleGetStockInfo`(server.go) 与 `handleGetMinuteTradeAll` / `handleGetTradeHistory(-full)` / `handleGetKlineAllTDX` / `handleGetKlineAllTHS` / `handleGetTurnover` / `handleGetIncome`(server_api_extended.go) 入口先判 `isHKCode`, 港股一律分流扩展行情或明确报错, **绝不落入 A 股标准行情路径**(此前 5 位代码进 A 股分钟路径被上游补零成 6 位错票, 如 00100 → sz000100, 三组接口 md5 与 000100 完全相同)。新增港股入口先查 `web/server_hk_minute.go`。
- **分时** `/api/minute?code=<港股>&date=`: `ExHistMinute` 逐日 / `ExMinute` 当日。**当日(no-date)语义 = A 股一致(2026-11-14 下游反馈采纳方案A)**: 当日无会话(周末/假期/未开盘) → `Count=0` + message(`hkMinuteToday`), 不把最近交易日数据打上今日日期(初版曾返回 date=周六+周五数据, 下游指出与 A 股 Count=0 不一致)。归属判定: ExMinute 末 tick != 15:59 = 进行中会话直返; == 15:59 再查 ExHistMinute(今日) 区分今日盘后/无会话。已知年度边界: **半日市次日盘前会误判为当日**(末 tick 12:00), 待接交易日历修复。**全 0 占位(330 个 0, 窗口前/假期/周末)必须转 `Count=0, List=[]` + message**(code=0, `successResponseMsg` 自定义 message); **上游对不存在代码(99999)返回空列表, 走 code=-1 错误** —— 两种"无数据"形态不同, 勿合并。分时保留窗口约 **2026-04-01 起**。Time 09:30–15:59 原生, 多 `AvgPrice` 字段(A股分时无此字段, 勿"修齐")。
- **1分钟K** `/api/kline?code=<港股>&type=minute1&start=&end=`: `ExBarsRange` 区间拉取, **单次上限 1500 根且翻页重请求整天重叠**(下一页从末根日期重发, 按 Datetime 去重); 闭区间(兼容 start/end 与 start_date/end_date), 缺省=最近 45 自然日; 上限 10 万根。**Trade 是手 ×100 转股; Amount 恒 0 不伪造; Time=bar 结束 09:31–16:00 RFC3339 +08:00**。**Last=真实前收(2026-11-14 下游反馈补 `hkSeedFirstLast`)**: 区间首根由服务端**按 4 自然日窗口倒序探测**取前一日收盘(单日/多日区间对同一根 K 线 Last 一致, 如 11-13 09:31 恒 Last=166000), 上市首日/取不到时 0; **勿一次性回看 14+ 自然日** —— >1500 根被上游单页截断, 首页末根≠最近前收(2026-11-14 实测踩坑, 单测已加 12 日数据回归覆盖)。**时间对齐按交易时段三段式: 早盘 tick 09:30–11:59 ↔ bar 09:31–12:00(+1min); tick 12:00 ↔ bar 13:01(午休跳接); 午盘 tick 13:00–15:59 ↔ bar 13:02–16:00(+1min), 勿全局平移**(下游反馈+量值实测吻合)。响应 Count 是 **int**(全量 68,970 根溢出 uint16)。day/week/month 复用 `handleHKKlineHistory`(ExHq 不复权, kline-all/tdx 港股同路 meta.source=tdx-exhq); minute5/15/30/hour 明确报错。
- **价格换算 HK 分钟路径用 `hkYuan`(math.Round ×1000)**: wire 是 float32, 152.40 实为 152.39999389648438, `protocol.Yuan` 截断得 152399 错值(168.099838→168099 同理)。**既有 `hkKlineDayAll`/`exQuoteToQuote` 的截断转换保持未动** —— A 股基线 md5 + 港股日K基线 md5 是跨仓验收契约(2026-11-14: cab2a562/9f2a988d/d079e7c8/acd89e49 四组逐字节一致), 动它们会毁掉回归证据; ±1 厘差异已写入接口文档。
- **港股分笔明确不支持**(`/api/trade`、`/api/minute-trade-all`、`/api/trade-history*` 统一返回 `errHKTradeUnsupported`): ExHistTrade 倒序分页(start 增大向日初回退)、含 16:08 盘后竞价 tick、秒级边界两页重叠无法可靠去重、B/S 方向全为中性不可解码。**勿"顺手实现"**。
- 分页防御(`hkBarsRangeAll`, fetch 函数注入可单测): 满页零新增连续 2 次=翻页异常报错; maxBars/maxPages 双上限; endDate 越界数据丢弃兜底。单测在 `web/server_hk_minute_test.go`(纯注入无网络, web 包首个测试文件; 宿主机无 go, 容器内 `docker run -v $PWD:/repo -w /repo golang:1.26-alpine sh -c 'cd web && go test .'`)。
- 数值锚点(00100 可回归): 2026-11-13 分时首点 09:30/168600/168100/227300、末点 15:59/152400/157130/267060、全天量合计 14,368,328; 分钟K 单日 330 根、首根 09:31 OHLC=168600/169800/165300/168600 Vol=227300、末根 16:00 C=152400 Vol=267000、全天合计 14,355,000; 全量 68,970 根实测 4.1s。验收脚本 `scripts/hk_acceptance_check.py`(48 项断言全过)。

### `Codes` / `Workday` databases

- `DefaultDatabaseDir = "./data/database"` (created on first run).
- `tdx.DefaultCodes` is a package-level singleton initialized in `web/server.go:init()`.
- Use `NewCodesSqlite`/`NewCodesMysql` (in codes.go) to choose backend; `Workday` is the same pattern in workday.go.

### Frontend

- `web/static/index.html` + `app.js` + `style.css`. Vanilla JS, ECharts loaded from CDN.
- The `app.js` `switchTab` and ECharts resize call (see `docs/update-2025-11-10.md`) requires the `requestAnimationFrame + resize()` pattern — if charts render only on the left half, check this first.
- Server serves `/static/*` and a single `/` that returns `index.html`.

## Conventions

- **Response envelope** (all JSON handlers):
  ```json
  { "code": 0, "message": "success", "data": <any> }
  ```
  `code != 0` is an error. Use `successResponse(w, data)` and `errorResponse(w, msg)`.

- **Prices are in 厘** (× 0.01 yuan). Use `protocol.Price` and its `.Float64()` / `.String()` helpers — don't divide by hand.

- **Date strings**: `YYYYMMDD` for TDX history endpoints (e.g., `20241108`), `YYYY-MM-DD` for HTTP query params.

- **K-line types** accepted in `type=` query param: `minute1`, `minute5`, `minute15`, `minute30`, `hour`, `day`, `week`, `month`. Day/week/month return 前复权 (THS source) by default via `getQfqKlineDay` in `web/server.go`; minutes are unadjusted. Failure to reach `d.10jqka.com.cn` silently falls back to raw TDX data. `/api/kline-history-qfq` 支持 `day`/`week`/`month`,使用本地 gbbq 事件计算前复权,不依赖外部 HTTP;需 gbbq 缓存已填充。

- **Kline full-history endpoints** `/api/kline-all/tdx` and `/api/kline-all/ths` return `{ count, list, meta: { source, type, batch_limit, notes } }`. TDX底层单次返回最多 800 条 — the server concatenates batches. Set a generous client timeout (1–5s for long-history symbols).

- **Trade pull endpoints** also batch: `/api/trade-history/full?start_date=…&end_date=…` walks trading days and caps at `limit`.

- **Workday** queries auto-trigger `manager.Workday.Update()` when the table is empty — handled in `/api/workday/range`.

- **New date-range endpoints** (2025-11+, 计划文档 PLAN.md §5):
  - `GET /api/turnover?code=&start_date=&end_date=` - 个股换手率序列,内部走 `Client.GetKlineDayAll` + `gbbq.GetEquity`
  - `GET /api/gbbq?code=&start_date=&end_date=` - 个股股本变迁/除权除息,数据源为 gbbq 内存缓存
  - `POST /api/gbbq/refresh` - 主动刷新 gbbq 缓存,body `{"codes":[..]}`(可省),缺省 = 全量;**同步阻塞**,全量 9-15 分钟
  - `GET /api/kline-index-history?code=&start_date=&end_date=` - 指数/板块日 K,`code` 必须显式带交易所前缀
  - `GET /api/kline-history?code=&type=&start_date=&end_date=` - **修复了日期范围过滤,日/周/月走同花顺前复权(原始语义)**,**仅服务个股**;`Amount` 恒为 0,价格曲线连续无缝
  - `GET /api/kline-history-tdx?code=&type=&start_date=&end_date=` - 走通达信原始(不复权)数据;`Amount` 字段有真实值,除权日跳空
  - `GET /api/kline-history-ths?code=&type=&start_date=&end_date=` - `/api/kline-history` 的显式命名别名,语义一致(同花顺前复权)
  - `GET /api/kline-history-qfq?code=&type=&start_date=&end_date=` - 仿射前复权数据,使用 TDX 原始 K 线 + gbbq 事件本地计算,与 THS QFQ 结果一致但不依赖外部 HTTP;gbbq 缓存必须已填充(否则返回错误,需先 `POST /api/gbbq/refresh`);`Amount` 有真实调整值(优于 THS 的 Amount=0)
  - `GET /api/market-snapshot` - 全市场 5300+ 只股票当日 OHLCV 断面(`client.GetDaySnapshot`,**同步阻塞** 4-15 分钟,客户端要 `curl -m 900`);`tdx-api` 纯中转,不复权/不计算/不入库
  - `GET /api/health` - 进程级健康检查(PLAN_v2 §2.3.3 增强版):返回 `status` / `time`(unix 秒) / `uptime_seconds` / `gbbq_cache_size` / `goroutines` / `memory_mb`;已切到标准信封,给 docker healthcheck / k8s liveness 用
  - `GET /api/ready` - 就绪检查(PLAN_v2 §2.3.4 新增):返回 `{ready:true, uptime_seconds}`;gbbq 缓存是否为空不再阻塞 ready,给 k8s readiness probe / 反向代理 upstream 用
  - 盘后数据端点(v2.1.0, 2026-09-20, 实现在 `web/server_zhb.go`, 数据源 zhb.zip 盘后包, 完整字段核验状态见 `API_接口文档.md` "盘后数据接口"节):
    - `GET /api/blocks?type=gn,hy,fg,zs,sp,sw` - 概念/通达信行业/风格地域/指数/专业/申万行业板块全量及成分股(codes 统一 6 位);`block_hy.dat` 已无服务器提供,hy 类(880 系,146 个)由 tdxzs.cfg(Ref=T码)×tdxhy.cfg(个股T码前缀匹配)合成,sw 类(881 系申万,467 个)由 tdxzs3.cfg(Ref=X码)×tdxhy.SwHy 合成
    - `GET /api/tdx-stat` / `GET /api/tdx-stat2` - 全市场盘后统计/资金流向+板块归属(8055 行, 含 35/21 槽位原始字段与 field_names 槽位说明)
    - `GET /api/tdx-hy?code=` - 个股行业归属(通达信 T 码 + 申万 X 码, 沪深 5663 只)
    - `POST /api/blocks/refresh` - 强制刷新盘后缓存(与 gbbq/refresh 同模式)
    - 四个 GET 共享一份缓存:首次或数据日期早于最近已收盘交易日(16:00 就绪线)时**同步触发刷新,实测约 2-8s,客户端超时 ≥30s**;命中缓存毫秒级。列表字段统一小写 `list`(下游要求,勿用大写 `List`)
  - 所有上述端点共享 `parseKlineDateRange` / `inDateRange` 辅助函数(`web/server_api_extended.go`)
  - 实时行情 NDJSON (commit eccd882 之后, 见 `docs/realtime-usage.md` 完整使用指南):
    - `GET /api/realtime/quote?codes=600000.SH,000001.SZ` - **NDJSON 流式推送**, 1 秒 1 轮批量 `client.GetQuote`; fan-out 架构只占 1 个 Pool slot; 含价/量/5档/盘中量比
    - `GET /api/realtime/health` - broker 状态 (poll 次数/最近错误/订阅者数)
    - `POST /api/realtime/preheat` - 主动预热量比窗口, body `{"codes":[...], "ratio_basis":5}`
    - `GET /api/realtime/codes` - 已预热量比窗口列表
    - 实现细节在 `web/server_realtime.go`,零协议/连接层改动;代码格式归一化接受 `600000.SH` / `SH600000` / `600000` 三种入参

- **Tasks** (`web/tasks.go`): in-memory only, not persisted. Each task has a `context.CancelFunc`; cancellation sets status to `cancelled` and ends the task. Test scripts cancel tasks on exit.

- **Chinese comments everywhere** — the project is bilingual by intent. Keep new comments in 简体中文 to match.

- **No formal linter configured.** No `.golangci.yml`, no `gofumpt`/`gofmt` hook in CI. `go vet ./...` is the minimum sanity check.

## Docker

Multi-stage build with 国内镜像 sources (Alpine + Go proxy both pointed at Aliyun). Builds inside `web/` (`go build -o ../stock-web .`) then copies the binary + `web/static/` to a non-root `appuser` Alpine image. Healthcheck hits `/api/health` via `wget --spider`. `TZ=Asia/Shanghai` is set in both image and compose file — keep this; the protocol date math assumes Shanghai.

**PLAN_v2 §2 落地后的生产化要点**：

- 版本固定：`golang:1.26-alpine`（构建）/ `alpine:3.20`（运行）。`latest` 不可控，某天升级可能破坏兼容；1.22 缺 `time.DateOnly` 等新特性。
- 构建缓存优化：`Dockerfile` 拆成两层——第一层只 COPY `go.mod`/`go.sum` + `go mod download`；第二层 COPY 源码 + 编译。源码改动不破坏 go mod 下载层。
- 权限收敛：用 `COPY --chown=appuser:appuser ...` 替代后置 `chown -R /app`（仅 `/app/data` 仍需 chown，因为是 RUN mkdir 创建的）。
- 镜像可独立 tag：`image: tdx-stock-web:${VERSION:-latest}`，配合 `VERSION=v1.2.3 docker-compose build` 支持版本回滚。
- 端口可配置：`ports: "${HOST_PORT:-8080}:8080"` + `environment: PORT=8080`（与 `web/server.go` 的 `PORT` env var 配套）。
- 资源限制：`deploy.resources.limits: { cpus: '2.0', memory: 1G }`——防止 OOM 拖垮宿主机。
- 日志轮转：`logging: { driver: json-file, options: { max-size: '10m', max-file: '3' } }`——防止容器日志把磁盘吃满。
- 健康检查：`HEALTHCHECK` 保留 `start-period=600s` 兜底（gbbq 按需拉取后实际冷启动秒级，但 codes/workday 仍要从 TDX 拉一次）。

**健康/就绪端点**：
- `GET /api/health`（已增强）— 进程级健康 + 运行时指标：`status` / `time`（unix 秒，不再写死）/ `uptime_seconds` / `gbbq_cache_size` / `goroutines` / `memory_mb`（MB）。已切到标准信封 `{code,message,data}`，老格式 `{"status":..,"time":..}` 不再保留。
- `GET /api/ready`（新增）— 就绪检查，返回 `{ready:true, uptime_seconds}`。语义：服务可接收 HTTP 请求即可。gbbq 缓存是否为空不再阻塞 ready（缓存空时 `/api/turnover` 等端点仍 200，由调用方按需 `POST /api/gbbq/refresh`）。

## Common pitfalls

- **Don't `go run server.go`** — silently drops `server_api_extended.go` and `tasks.go`. Always `go run .` in `web/`.
- **`tdx.DefaultCodes` is package-level.** Multiple test runs in the same process share state.
- **`/api/kline` day/week/month** depends on outbound to `d.10jqka.com.cn`. Behind a firewall, they degrade silently to TDX raw data — log a warning if you need to detect this.
- **TDX servers change IPs.** `hosts.go` was last updated 2024-11-30; servers go offline without notice. `FastHosts` is the resilience layer, not a permanent server list.
- **Single client per connection.** Don't spawn many goroutines hammering one `*Client`; use the `Pool` (via `Manage`) instead. Concurrent calls on one client serialize behind a 2s gate.
- **`gbbq` 改为按需拉取(PLAN_v2 §3)** — `NewGbbq` 不再启动 cron 也不再调用 `Update()`,空缓存冷启动是秒级。需要数据时调 `POST /api/gbbq/refresh`(单只秒级,全量约 9-15 分钟)。`/api/turnover` 在 gbbq 缓存空时返回 turnover=0,**不会**自动补拉;查询路径与更新路径已解耦。
- **`/api/market-snapshot` 是耗时长端点(PLAN_v2 §4)** — 单线程串行拉全市场 5300+ 只,**同步阻塞 4-15 分钟**。HTTP 客户端必须设大超时(`curl -m 900`)。响应体积 ≈ 1MB(5300+ × 200B)。失败模式宽松(单只失败不阻断)。建议调用时序:每个交易日 16:00 之后(避开 15:00 收盘数据回填期)。`run_api_checks.py` 把这个端点标为 `slow=True`,默认不跑,需加 `--slow` 启用。

---
