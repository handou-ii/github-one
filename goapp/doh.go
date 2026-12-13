// 运行时补池：用 DoH 现查 GitHub 边缘 IP，把结果**追加**进候选表。
//
// 为什么需要它：routes.json 里的 11 个 140.82.112~121.x 是硬编码的，
// 2026-12-12 实测这批 IP 在一分钟内被同时封掉，浏览器直接拿到 502 →
// ERR_TUNNEL_CONNECTION_FAILED。而同一时刻 DoH 解析出来的 20.205.243.166、
// 20.247.166.64、57.155.223.240、20.169.109.160 四条 TLS 握手全部成功
// （证书 CN=github.com）。也就是说：**出口池会整体过期，而 DNS 知道新出口**。
//
// 三条硬规矩：
//  1. 查询绝不能走本进程的代理（否则是「用被墙的出口去查怎么绕墙」的自指死锁），
//     所以这里用 Proxy: nil 的独立 client 直连。
//  2. 只**追加**、不删除、不重排已有候选，且追加在尾部。静态表里的 IP 至少经过
//     过一轮预检，DoH 刚查到的地址什么证明都没有；让未验证的新人排到已验证的
//     老将前面，等于把「TCP 快但传到一半就停」的半死出口优先塞给浏览器
//     （2026-12-12 实测过这个坑，见 mergeRouteIPs 注释）。
//  3. 失败一律静默降级。补池是锦上添花，查不到就继续用静态表，绝不阻塞任何连接。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DoH 源按优先级排列。全部是「GET + JSON」形态的公开接口，
// 不自己拼 DNS 报文——少一层手写解析就少一类半夜才发现的边界 bug。
// 四个源互为备份：任意一个通就够用，全不通就静默跳过这一轮。
var dohEndpoints = []struct {
	name string
	url  string
}{
	{"doh.pub", "https://doh.pub/dns-query?name=%s&type=A"},
	{"alidns-223", "https://223.5.5.5/resolve?name=%s&type=A"},
	{"alidns-com", "https://dns.alidns.com/resolve?name=%s&type=A"},
	{"cloudflare", "https://1.1.1.1/dns-query?name=%s&type=A"},
}

const (
	dohMinInterval  = 20 * time.Second // 两次补池之间的最短间隔，防「全失败」时被打爆
	dohMaxPerHost   = 24               // 单个 host 的候选上限，避免表无限膨胀
	dohQueryTimeout = 4 * time.Second
)

var (
	routesMu     sync.RWMutex // 保护 routes.Exact：连接期会并发读，补池会写
	dohRunning   int32
	dohLastRunNs int64
)

// dohAnswer 覆盖 doh.pub / AliDNS / Cloudflare 三家共用的 JSON 形态。
type dohAnswer struct {
	Status int `json:"Status"`
	Answer []struct {
		Name string `json:"name"`
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

// dohTargets 返回需要补池的 host：只有 *.github.com 这一族会真正换边缘 IP。
// raw/objects/avatars 那几个走 Fastly 的 185.199.x，地址多年不变，查了也是浪费。
func dohTargets() []string {
	routesMu.RLock()
	defer routesMu.RUnlock()
	out := make([]string, 0, len(routes.Exact))
	for host := range routes.Exact {
		if host == "github.com" || strings.HasSuffix(host, ".github.com") {
			out = append(out, host)
		}
	}
	return out
}

// plausibleEdge 过滤掉不可能是 GitHub 边缘的地址。
//
// 2026-12-12 实测：DoH 对 gist.github.com 回了一个 243.185.187.39 ——
// 属于 240/4 保留段，是典型的投毒/劫持应答。这类地址一旦插进候选表，
// 会先占着「新出口」的位置浪费抽签次数，所以在入口处就挡掉：
//
//	0/8 本网络、10/8 与 172.16/12 与 192.168/16 私网、127/8 环回、
//	169.254/16 链路本地、240/4 保留、以及 Go 自己判定为非全局单播的一切。
func plausibleEdge(ip net.IP) bool {
	if ip == nil || ip.To4() == nil || !ip.IsGlobalUnicast() {
		return false
	}
	v4 := ip.To4()
	switch {
	case v4[0] == 0, v4[0] == 10, v4[0] == 127:
		return false
	case v4[0] >= 240: // 240/4 保留段 + 255 广播
		return false
	case v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31:
		return false
	case v4[0] == 192 && v4[1] == 168:
		return false
	case v4[0] == 169 && v4[1] == 254:
		return false
	}
	return true
}

func dohLookup(client *http.Client, host string) []string {
	for _, ep := range dohEndpoints {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf(ep.url, host), nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/dns-json")
		req.Header.Set("User-Agent", "GitHubOneClient/"+appVersion)
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			continue
		}
		var a dohAnswer
		if json.Unmarshal(body, &a) != nil || a.Status != 0 {
			continue
		}
		var ips []string
		for _, ans := range a.Answer {
			if ans.Type != 1 { // 只要 A 记录；AAAA 在这里没用
				continue
			}
			ip := net.ParseIP(strings.TrimSpace(ans.Data))
			if !plausibleEdge(ip) {
				continue
			}
			ips = append(ips, ip.String())
		}
		if len(ips) > 0 {
			return ips
		}
	}
	return nil
}

// mergeRouteIPs 把新 IP 插到候选表最前面，返回新增条数。
// 已有 IP 一律保留——这是文件头第 2 条规矩。
func mergeRouteIPs(host string, ips []string) int {
	if len(ips) == 0 {
		return 0
	}
	routesMu.Lock()
	defer routesMu.Unlock()
	cur := routes.Exact[host]
	seen := make(map[string]bool, len(cur)+len(ips))
	for _, ip := range cur {
		seen[ip] = true
	}
	fresh := make([]string, 0, len(ips))
	for _, ip := range ips {
		if seen[ip] {
			continue
		}
		seen[ip] = true
		fresh = append(fresh, ip)
	}
	if len(fresh) == 0 {
		return 0
	}
	// 追加在**尾部**，不抢静态表的队头。理由来自 2026-12-12 的实测：
	// DoH 现查到的 IP 有两种不靠谱形态——保留段投毒（243.185.187.39）、
	// 以及「TLS 握手能过但传到 17KB 就停」的半死边缘（20.6.7.x）。
	// 这种出口在竞速里靠 TCP 快先赢，然后浏览器在 pump 阶段干等，
	// 比直接 502 还糟。所以新地址只当**兜底**：静态表全死时才轮到它们。
	// 排序层（rankCandidates）还会把「预检通过」的 IP 继续排在未知之前，
	// 两处叠加保证新地址永远不会绕过既有验证直接上位。
	merged := make([]string, 0, len(cur)+len(fresh))
	merged = append(merged, cur...)
	merged = append(merged, fresh...)
	if len(merged) > dohMaxPerHost {
		merged = merged[:dohMaxPerHost]
	}
	routes.Exact[host] = merged
	return len(fresh)
}

// refreshRoutesViaDoH 跑一轮补池。并发安全：同时只允许一轮在跑，
// 且两轮之间至少隔 dohMinInterval，避免「全部出口失败」时每条隧道都去打一遍 DoH。
// 应始终以 go refreshRoutesViaDoH(...) 的方式调用。
func refreshRoutesViaDoH(reason string) {
	if !atomic.CompareAndSwapInt32(&dohRunning, 0, 1) {
		return
	}
	defer atomic.StoreInt32(&dohRunning, 0)

	now := time.Now()
	if last := atomic.LoadInt64(&dohLastRunNs); last != 0 && now.Sub(time.Unix(0, last)) < dohMinInterval {
		return
	}
	atomic.StoreInt64(&dohLastRunNs, now.UnixNano())

	targets := dohTargets()
	if len(targets) == 0 {
		return
	}
	client := &http.Client{
		Timeout: dohQueryTimeout,
		Transport: &http.Transport{
			Proxy:               nil, // 必须直连，绝不能走本进程代理（自己查自己）
			TLSHandshakeTimeout: 3 * time.Second,
			DisableKeepAlives:   true,
		},
	}

	start := time.Now()
	type result struct {
		host     string
		ips      []string
		rejected []string
	}
	ch := make(chan result, len(targets))
	for _, host := range targets {
		go func(host string) {
			ips := dohLookup(client, host)
			good := make([]string, 0, len(ips))
			var bad []string
			for _, ip := range ips {
				// 证书校验是唯一能把「投毒应答」和「真边缘」分开的判据。
				// 实测依据（2026-12-12）：gist.github.com 被某些 DoH 源答成
				// 46.82.174.68 / 37.61.54.158 / 243.185.187.39，这些地址拿不出
				// github.com 的证书，握手必然失败；而真边缘（20.205.243.x、
				// 20.6.7.x）证书一验就过。过了就顺手记成「预检通过」，
				// 让排序层知道它不是来路不明的地址。
				if probeUpstream(host, ip, "443", 2500*time.Millisecond) {
					markVerified(ip)
					good = append(good, ip)
				} else {
					bad = append(bad, ip)
				}
			}
			ch <- result{host, good, bad}
		}(host)
	}

	added, resolved, dropped := 0, 0, 0
	for i := 0; i < len(targets); i++ {
		r := <-ch
		for _, ip := range r.rejected {
			// 两种「校验没过」要说清楚，否则日志会误导人：
			// 已有候选里的老 IP 偶尔一次握手失败是阻断随机性，不是投毒，
			// 它不会被删；只有表里根本没有的新地址才叫「丢弃」。
			if routeHasIP(r.host, ip) {
				note("补池 %s：%s 本次校验未通过（已在候选表中，保留不动）", r.host, ip)
				continue
			}
			dropped++
			note("补池 %s：丢弃 %s（TLS 握手或证书校验未通过，判定为投毒应答）", r.host, ip)
		}
		if len(r.ips) == 0 {
			if len(r.rejected) == 0 {
				note("补池 %s：四个 DoH 源都没给出 A 记录（沿用现有候选）", r.host)
			}
			continue
		}
		resolved++
		if n := mergeRouteIPs(r.host, r.ips); n > 0 {
			added += n
			note("补池 %s：+%d 个新出口 %v（总计 %d 个候选）", r.host, n, r.ips, routeLen(r.host))
		}
	}
	note("补池完成（触发原因：%s）：查 %d 个 host，%d 个有可用结果，新增 %d 个出口，丢弃 %d 个可疑应答，耗时 %dms",
		reason, len(targets), resolved, added, dropped, time.Since(start).Milliseconds())
}

func routeLen(host string) int {
	routesMu.RLock()
	defer routesMu.RUnlock()
	return len(routes.Exact[host])
}

func routeHasIP(host, ip string) bool {
	routesMu.RLock()
	defer routesMu.RUnlock()
	for _, cur := range routes.Exact[host] {
		if cur == ip {
			return true
		}
	}
	return false
}

// routeCounts 给启动日志用：精确域 / 后缀规则各有多少条。
func routeCounts() (int, int) {
	routesMu.RLock()
	defer routesMu.RUnlock()
	return len(routes.Exact), len(routes.Suffixes)
}

// requestRefresh 给「隧道全失败」这类热路径用的非阻塞入口：
// 立即返回，补池在后台跑，救的是**下一次**连接。
func requestRefresh(reason string) {
	go refreshRoutesViaDoH(reason)
}
