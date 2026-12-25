package main

// zhbprobe 盘后包诊断工具(临时, 不随服务部署):
// 多台服务器各拉一次原始 zhb.zip, 对比 zip 条目 Modified 时间戳 / 聚合 md5 / statDate,
// 用于排查「statDate 不更新」是上游没发新包, 还是包在更新而 Date 字段口径不符,
// 或各 report file 服务器间数据不同步。
// 运行: docker run --rm -v $PWD:/app -w /app -e GOPROXY=https://goproxy.cn,direct golang:1.26-alpine go run ./tools/zhbprobe

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/injoyai/tdx"
	"github.com/injoyai/tdx/protocol"
)

// 固定时区: zip 条目 mtime 与结论输出统一按北京时间展示。
var cst = time.FixedZone("CST", 8*3600)

func main() {
	hosts := pickHosts()
	for _, addr := range hosts {
		probe(addr)
	}
}

// pickHosts 四个区域各取一台 + 静态表前两台(与 web 默认拨号顺序最接近), 去重。
func pickHosts() []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range []string{
		tdx.BJHosts[0], tdx.WHHosts[0], tdx.SHHosts[0], tdx.GZHosts[0],
		tdx.Hosts[0], tdx.Hosts[1],
	} {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

func probe(addr string) {
	start := time.Now()
	cli, err := tdx.Dial(addr)
	if err != nil {
		fmt.Printf("[%s] dial 失败: %v\n", addr, err)
		return
	}
	defer cli.Close()

	raw, err := cli.GetReportFile(protocol.ReportZHB)
	if err != nil {
		fmt.Printf("[%s] GetReportFile 失败: %v\n", addr, err)
		return
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		fmt.Printf("[%s] zip 解压失败: %v\n", addr, err)
		return
	}

	// 聚合 md5: 文件名+长度+内容顺序拼
	h := md5.New()
	statData := []byte(nil)
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	for _, name := range names {
		f, _ := zr.Open(name)
		b, _ := io.ReadAll(f)
		f.Close()
		io.WriteString(h, name)
		fmt.Fprintf(h, "%d:", len(b))
		h.Write(b)
		if name == protocol.FileTdxStat {
			statData = b
		}
	}

	fmt.Printf("[%s] 包大小=%.1fMB 耗时=%s 聚合md5=%x zip注释=%q\n",
		addr, float64(len(raw))/1024/1024, time.Since(start).Round(time.Millisecond), h.Sum(nil)[:8], zr.Comment)

	// zip 条目 mtime 最早/最晚: 上游若重打包, mtime 会刷新
	var minT, maxT time.Time
	for _, f := range zr.File {
		mt := f.Modified
		if minT.IsZero() || mt.Before(minT) {
			minT = mt
		}
		if maxT.IsZero() || mt.After(maxT) {
			maxT = mt
		}
	}
	fmt.Printf("  zip内 mtime: 最早=%s 最晚=%s\n",
		minT.In(cst).Format("2006-01-02 15:04:05"), maxT.In(cst).Format("2006-01-02 15:04:05"))

	// statDate 与 tdxstat.cfg 首行原始内容
	if statData != nil {
		stat := protocol.ParseTdxStat(statData)
		maxDate := ""
		for _, s := range stat {
			if s.Date > maxDate {
				maxDate = s.Date
			}
		}
		head := string(bytes.SplitN(statData, []byte("\n"), 2)[0])
		fmt.Printf("  statDate=%s 行数=%d 首行=%q\n", maxDate, len(stat), head)
	}
}
