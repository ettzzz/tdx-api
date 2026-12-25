package main

// exminuteprobe 补前收诊断: ExBarsRange 区间响应中 11-12/11-13 边界处的 bar 结构。
import (
	"fmt"
	"strings"
	"time"

	"github.com/injoyai/tdx"
)

func main() {
	hosts := tdx.SortExHosts(2 * time.Second)
	if len(hosts) == 0 {
		panic("无可用扩展行情主机")
	}
	fmt.Println("可用主机:", hosts[0])
	cli, err := tdx.DialExHqHosts(hosts, tdx.WithDebug(false))
	if err != nil {
		panic(err)
	}
	defer cli.CloseAll()
	cli.SetTimeout(8 * time.Second)
	time.Sleep(500 * time.Millisecond)

	bars, err := cli.ExBarsRange(31, "00100", 20261030, 20261113)
	if err != nil {
		panic(err)
	}
	fmt.Printf("range 20261030~20261113 count=%d\n", len(bars))

	// 每天的首根与末根
	byDay := map[string][]int{}
	for i, b := range bars {
		day := b.Datetime[:10]
		byDay[day] = append(byDay[day], i)
	}
	for day, idx := range byDay {
		if day < "2026-11-10" {
			continue
		}
		first, last := bars[idx[0]], bars[idx[len(idx)-1]]
		fmt.Printf("%s bars=%d first=%s C=%.2f  last=%s C=%.2f\n",
			day, len(idx), first.Datetime, first.Close, last.Datetime, last.Close)
	}

	// 11-12 与 11-13 的 09:31 前后 & 16:00 前后的所有 bar
	for _, b := range bars {
		if strings.HasSuffix(b.Datetime, "09:30") || strings.HasSuffix(b.Datetime, "16:08") ||
			strings.HasPrefix(b.Datetime, "2026-11-13 09:") && b.Datetime[14:16] != "31" ||
			strings.HasPrefix(b.Datetime, "2026-11-12 16:") {
			fmt.Printf("SPECIAL %s O=%.2f H=%.2f L=%.2f C=%.2f trade=%d\n",
				b.Datetime, b.Open, b.High, b.Low, b.Close, b.Trade)
		}
	}
}
