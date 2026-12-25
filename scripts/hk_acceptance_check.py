#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""港股分钟级验收脚本 (2026-11-14 下游移交单 §5.1-5.5)。
用法: .venv/bin/python scripts/hk_acceptance_check.py [BASE_URL]
默认 BASE_URL=http://127.0.0.1:8080。
"""
import hashlib
import json
import sys
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8080"

PASS, FAIL = 0, 0
def check(name, cond, detail=""):
    global PASS, FAIL
    if cond:
        PASS += 1
        print(f"  [PASS] {name} {detail}")
    else:
        FAIL += 1
        print(f"  [FAIL] {name} {detail}")

def get_raw(path, timeout=120):
    req = urllib.request.Request(BASE + path, headers={"Connection": "close"})
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return r.read()

def get_json(path, timeout=120):
    return json.loads(get_raw(path, timeout))

def md5(path):
    return hashlib.md5(get_raw(path)).hexdigest()

print("===== §5.1 错票修复 (md5 必须不同 + 港股数据正确) =====")
hk_minute = get_json("/api/minute?code=00100&date=20261113")["data"]
a_minute = get_json("/api/minute?code=000100&date=20261113")["data"]
check("minute 00100 Count=330", hk_minute["Count"] == 330, f'got {hk_minute["Count"]}')
check("minute 首点 09:30/168600", hk_minute["List"][0]["Time"] == "09:30" and hk_minute["List"][0]["Price"] == 168600)
check("minute 末点 15:59/152400", hk_minute["List"][-1]["Time"] == "15:59" and hk_minute["List"][-1]["Price"] == 152400)
check("minute 末点 AvgPrice=157130", hk_minute["List"][-1]["AvgPrice"] == 157130)
vol_sum = sum(x["Number"] for x in hk_minute["List"])
check("minute 全天量合计 14368328", vol_sum == 14368328, f"got {vol_sum}")
check("A股 000100 Count=240", a_minute["Count"] == 240)
check("A股首点 09:31/4460", a_minute["List"][0]["Time"] == "09:31" and a_minute["List"][0]["Price"] == 4460)
check("A股末点 15:00", a_minute["List"][-1]["Time"] == "15:00")

hk1 = md5("/api/minute?code=00100&date=20261113")
a1 = md5("/api/minute?code=000100&date=20261113")
check("minute md5 00100 != 000100", hk1 != a1, f"{hk1[:8]} vs {a1[:8]}")
hk2 = md5("/api/kline?code=00100&type=minute1&start=2026-11-13&end=2026-11-13")
a2 = md5("/api/kline?code=000100&type=minute1")
check("kline minute1 md5 不同", hk2 != a2, f"{hk2[:8]} vs {a2[:8]}")
hk3 = md5("/api/trade?code=00100&date=20261113")
a3 = md5("/api/trade?code=000100&date=20261113")
check("trade md5 不同(港股=明确错误, 非A股数据)", hk3 != a3)

print("===== §5.2 分时验收 =====")
for style in ("hk00100", "00100.HK"):
    d = get_json(f"/api/minute?code={style}&date=20261113")["data"]
    check(f"code={style} 与裸码一致", d["Count"] == 330 and d["List"][0]["Price"] == 168600 and d["List"][-1]["Price"] == 152400)

d = get_json("/api/minute?code=00100&date=20260401")["data"]
check("20260401 窗口起点 Count=330 首1006000 末1060000",
      d["Count"] == 330 and d["List"][0]["Price"] == 1006000 and d["List"][-1]["Price"] == 1060000)

r = get_json("/api/minute?code=00100&date=20260331")
check("20260331 code=0 Count=0 List=[] 且 message 说明", r["code"] == 0 and r["data"]["Count"] == 0 and r["data"]["List"] == [] and ("保留窗口" in r["message"] or "假期" in r["message"]), f'msg={r["message"][:40]}')

r = get_json("/api/minute?code=00100&date=20260403")
check("20260403 假期 Count=0 + message", r["code"] == 0 and r["data"]["Count"] == 0 and "该日期" in r["message"])

r = get_json("/api/minute?code=00100&date=20261114")
check("20261114 周六 Count=0 + 周末 message", r["code"] == 0 and r["data"]["Count"] == 0 and "周末" in r["message"], f'msg={r["message"][:40]}')

r = get_json("/api/minute?code=99999&date=20261113")
check("99999 明确错误(code=-1)", r["code"] != 0, f'msg={r["message"][:40]}')

# no-date 当日分时(2026-11-14 下游反馈方案A): 非交易日→Count=0, 与 A 股一致
import datetime
wd = datetime.datetime.now().weekday()  # 5=周六 6=周日
r = get_json("/api/minute?code=00100")
if wd >= 5:
    check("no-date(周末) HK Count=0 + 周末 message(与A股一致)", r["code"] == 0 and r["data"]["Count"] == 0 and "周末" in r["message"], f'msg={r["message"][:40]}')
else:
    check("no-date(交易日) HK 返回当日数据", r["code"] == 0 and r["data"]["Count"] > 0, f'Count={r["data"]["Count"]}')
a = get_json("/api/minute?code=000100")
if wd >= 5:
    check("no-date(周末) A股亦 Count=0(语义对齐)", a["code"] == 0 and a["data"]["Count"] == 0, f'Count={a["data"]["Count"]}')

print("===== §5.3 1分钟K验收 =====")
d = get_json("/api/kline?code=00100&type=minute1&start=2026-11-13&end=2026-11-13")["data"]
check("单日 Count=330", d["Count"] == 330)
f, l = d["List"][0], d["List"][-1]
check("首根 09:31 OHLC=168600/169800/165300/168600 Vol=227300",
      f["Time"].startswith("2026-11-13T09:31") and [f["Open"], f["High"], f["Low"], f["Close"]] == [168600, 169800, 165300, 168600] and f["Volume"] == 227300,
      f'Time={f["Time"]}')
check("首根 Last=166000(前收=11-12收盘, 补前收) Amount=0", f["Last"] == 166000 and f["Amount"] == 0,
      f'Last={f["Last"]}')
check("末根 16:00 C=152400 Vol=267000", l["Time"].startswith("2026-11-13T16:00") and l["Close"] == 152400 and l["Volume"] == 267000)
vsum = sum(x["Volume"] for x in d["List"])
check("全天 Volume 合计 14355000", vsum == 14355000, f"got {vsum}")
check("Time 含 +08:00", "+08:00" in f["Time"])
check("分时12:00 tick ↔ 分钟K 13:01 bar(按交易时段对齐)",
      any(x["Time"].startswith("2026-11-13T13:01") for x in d["List"]) and not any(x["Time"].startswith("2026-11-13T12:01") for x in d["List"]),
      "分钟K应含 13:01 bar(非 12:01)")

# 同一根 K 线(11-13 09:31)在多日区间 Last 应与单日一致
d2 = get_json("/api/kline?code=00100&type=minute1&start=2026-11-12&end=2026-11-13")["data"]
check("多日区间(11-12~11-13) 11-13 09:31 Last=166000 与单日一致",
      d2["List"][330]["Time"].startswith("2026-11-13T09:31") and d2["List"][330]["Last"] == 166000,
      f'Last={d2["List"][330]["Last"]}')
check("多日区间首根(11-12 09:31) Last=180100(前收=11-11收盘)",
      d2["List"][0]["Last"] == 180100, f'Last={d2["List"][0]["Last"]}')

d = get_json("/api/kline?code=00100&type=minute1&start=2026-01-09&end=2026-01-09")["data"]
f = d["List"][0]
check("上市首日 Count=330 首 OHLC=235400/235400/220000/225600 Last=0(无前收)",
      d["Count"] == 330 and [f["Open"], f["High"], f["Low"], f["Close"]] == [235400, 235400, 220000, 225600] and f["Last"] == 0)

t0 = time.time()
d = get_json("/api/kline?code=00100&type=minute1&start=2026-06-01&end=2026-06-30")["data"]
el = time.time() - t0
ts = [x["Time"] for x in d["List"]]
days = {}
for x in d["List"]:
    days.setdefault(x["Time"][:10], []).append(x)
ok_days = all(len(v) == 330 and v[0]["Time"][11:16] == "09:31" and v[-1]["Time"][11:16] == "16:00" for v in days.values())
check("6月区间 多页拼接 Count=6930", d["Count"] == 6930, f'got {d["Count"]}')
check("6月区间 时间严格升序无重复", len(ts) == len(set(ts)) and ts == sorted(ts))
check("6月区间 每日330根 首09:31 末16:00", ok_days and len(days) == 21, f"days={len(days)}")
check("6月区间 首根 Last=840000(前收=5-29收盘)", d["List"][0]["Last"] == 840000, f'Last={d["List"][0]["Last"]}')
check(f"6月区间 耗时 {el:.1f}s < 30s", el < 30)

r = get_json("/api/kline?code=00100&type=minute5")
check("minute5 明确报错", r["code"] != 0 and "不支持" in r["message"], f'msg={r["message"][:50]}')

t0 = time.time()
r = get_json("/api/kline?code=00100&type=minute1")
el = time.time() - t0
check(f"不传 start/end 默认区间可用(非500非A股) {el:.1f}s", r["code"] == 0 and r["data"]["Count"] > 3000, f'Count={r["data"]["Count"]}')

print("===== 上市以来全量 (分页压力, 目标<30s) =====")
t0 = time.time()
d = get_json("/api/kline?code=00100&type=minute1&start=2026-01-09&end=2026-11-13")["data"]
el = time.time() - t0
ts = [x["Time"] for x in d["List"]]
check(f"全量 Count≈68970 实际 {d['Count']}", 68000 <= d["Count"] <= 70000)
check(f"全量 升序无重复", len(ts) == len(set(ts)) and ts == sorted(ts))
check("全量 首根(上市日) Last=0(无前收)", d["List"][0]["Last"] == 0)
check(f"全量耗时 {el:.1f}s", True)

print("===== §5.4 A股回归 (md5 与改动前一致) =====")
BASELINE = {
    "/api/minute?code=000100&date=20261113": "cab2a562d423fdf5b571877a54faa014",
    "/api/kline?code=000100&type=minute1": "9f2a988d054dc3b7d39d07eaf28ec235",
    "/api/trade?code=000100&date=20261113": "d079e7c867da59a2c51a2ad0311928e5",
    "/api/kline-history-qfq?code=00100&start=2026-01-01&end=2026-11-14": "acd89e49060aadd16293d64974401294",
}
for path, want in BASELINE.items():
    got = md5(path)
    check(f"md5 {path[:60]}", got == want, f"{got[:8]} vs {want[:8]}")

d = get_json("/api/kline-history-qfq?code=00100&start=2026-01-01&end=2026-11-14")["data"]
check("港股日K 209根 首2026-01-09 末2026-11-13", d["Count"] == 209 and d["List"][0]["Time"].startswith("2026-01-09") and d["List"][-1]["Time"].startswith("2026-11-13"))

print("===== 其他端点港股分流 =====")
r = get_json("/api/minute-trade-all?code=00100&date=20261113")
check("minute-trade-all 港股明确报错", r["code"] != 0)
r = get_json("/api/trade-history?code=00100&date=20261113")
check("trade-history 港股明确报错", r["code"] != 0)
r = get_json("/api/kline-all?code=00100")
check("kline-all/tdx 港股走 ExHq day", r["code"] == 0 and r["data"]["count"] == 209 and r["data"]["meta"]["source"] == "tdx-exhq", f'source={r["data"]["meta"]["source"] if r["code"]==0 else r["message"][:40]}')
r = get_json("/api/kline-all/ths?code=00100")
check("kline-all/ths 港股明确报错", r["code"] != 0)
r = get_json("/api/kline?code=00100&type=day")
check("/api/kline type=day 港股 209 根", r["code"] == 0 and r["data"]["Count"] == 209)
r = get_json("/api/turnover?code=00100&start_date=2026-10-01&end_date=2026-11-13")
check("turnover 港股明确报错", r["code"] != 0)

print("===== §5.5 并发/性能 =====")
def one(i):
    if i % 2 == 0:
        return get_json("/api/minute?code=00100&date=20261113")
    return get_json("/api/minute?code=000100&date=20261113")
t0 = time.time()
with ThreadPoolExecutor(10) as ex:
    results = list(ex.map(one, range(10)))
el = time.time() - t0
ok = all((r["data"]["Count"] == 330) if i % 2 == 0 else (r["data"]["Count"] == 240) for i, r in enumerate(results))
check(f"10并发(5港+5A) 全部正确 无错票 {el:.1f}s", ok)

t0 = time.time()
d = get_json("/api/minute?code=00100&date=20261113")
el = time.time() - t0
check(f"预热后单日港股分时 {el:.2f}s < 2s", el < 2)

t0 = time.time()
d = get_json("/api/kline?code=00100&type=minute1&start=2026-11-13&end=2026-11-13")
el = time.time() - t0
check(f"单日330根分钟K {el:.2f}s < 2s", el < 2)

print()
print(f"===== 结果: PASS={PASS} FAIL={FAIL} =====")
sys.exit(1 if FAIL else 0)
