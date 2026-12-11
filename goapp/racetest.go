package main

import (
	"io"
	"net/http"
	"net/url"
	"time"
)

// raceTest 直接验收加速层：连续 N 次取登录页，每次都走本进程的代理，
// 与浏览器完全同一条链路（CONNECT 隧道 + 竞速 + 落地确认）。
//
// 判据刻意不设成「TCP 握手成功」——半死出口恰好会在这里露馅：
// 连接建立得起来，正文却拿不到。所以要求「状态 200 且正文 ≥ 20000 字节」，
// 真实登录页是 45501 字节，门槛取一半，既能抓住截断的响应，又不会因
// GitHub 页面改版缩水而误报。
func raceTest(proxyAddr string, n int) bool {
	pu, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		note("竞速验收：代理地址解析失败 %v", err)
		return false
	}
	tr := &http.Transport{
		Proxy:               http.ProxyURL(pu),
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 15 * time.Second,
	}
	client := &http.Client{Transport: tr, Timeout: 45 * time.Second}

	ok := 0
	for i := 1; i <= n; i++ {
		start := time.Now()
		resp, gerr := client.Get("https://github.com/login")
		if gerr != nil {
			note("竞速验收 第%d次 连不上：%v（耗时 %dms）", i, gerr, time.Since(start).Milliseconds())
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		good := resp.StatusCode == 200 && len(body) >= 20000
		if good {
			ok++
		}
		verdict := "失败"
		if good {
			verdict = "成功"
		}
		note("竞速验收 第%d次 %s：状态 %d，正文 %d 字节，耗时 %dms",
			i, verdict, resp.StatusCode, len(body), time.Since(start).Milliseconds())
	}
	note("竞速验收合计 %d/%d 成功（判据：状态 200 且正文 ≥ 20000 字节）", ok, n)
	for _, l := range healthLines() {
		note("出口账本 %s", l)
	}
	return ok == n
}
