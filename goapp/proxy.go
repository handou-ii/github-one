// 本地 TCP 转发代理：不信任 DNS，按 host 覆写出口 IP。
//
// 设计要点（每条都来自实测，不是推测）：
//
//  1. 不要 MITM。对 github.com 保留 SNI 不变、TLS 端到端，GitHub 自己的证书就是有效证书，
//     因此不需要生成根证书、不需要修改 hosts、不需要管理员权限。
//
//  2. 不要相信系统 DNS。实测 github.com 经 DoH 解析到 20.247.166.64，该 IP 静默丢包；
//     强制指向 140.82.112.3 时能拿到 45501 字节的真实登录页。浏览器走 HTTP 代理时不会
//     自己解析域名，CONNECT 直接甩给我们，于是 DNS 污染被整段绕过。
//
//  3. **阻断是按连接随机的，不是按 IP 固定的**（2026-12-11 隔离实测，这是本文件最重要的一条）。
//     同一时刻对同一批 IP 连打：140.82.112.3 TCP 超时、113.3 拿到 200、114.3 TCP 能连上但
//     59ms 被 RST、116.3/121.3 超时；而 curl 对 114.3 又能成功。说明每一次连接都是一次
//     独立抽签。推论有两条，而且都是反直觉的：
//       a. 「探测一次、记住结论」在原理上不成立——探测通过不代表下一次连接能过；
//       b. 探针失败就剔除候选是**有害**的——本来 5 个里还有 1 个能用，剔除后变成 0 个，
//          浏览器直接 ERR_TUNNEL_CONNECTION_FAILED。所以探针结论只能用来**排序**，
//          绝不能用来**否决**。
//
//  4. 真正的解法在连接层：隧道在「还没收到上游任何一个字节」时断掉，就在另一条 IP 上
//     重建并**重放**客户端已经发出的字节。对 https 来说客户端发的是 TLS ClientHello，
//     端到端加密且无状态，换条出口重放完全等价于客户端自己重连——浏览器毫无察觉。
//     一旦上游回过字节就停止重放（避免把可能已被处理的请求再提交一遍）。
package main

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type proxyRoutes struct {
	Exact    map[string][]string `json:"exact"`
	Suffixes map[string][]string `json:"suffix"`
}

var routes proxyRoutes

func loadRoutes(b []byte) error {
	if err := json.Unmarshal(b, &routes); err != nil {
		return err
	}
	routesMu.Lock()
	defer routesMu.Unlock()
	if routes.Exact == nil {
		routes.Exact = map[string][]string{}
	}
	if routes.Suffixes == nil {
		routes.Suffixes = map[string][]string{}
	}
	return nil
}

type proxyStat struct {
	Host      string `json:"host"`
	Upstream  string `json:"upstream"`
	WinnerIdx int    `json:"winnerIdx"`
	Attempts  int    `json:"attempts"`
	OK        bool   `json:"ok"`
	ElapsedMs int64  `json:"elapsedMs"`
	Bytes     int64  `json:"bytes"`
	Tries     int    `json:"tries,omitempty"`
	Err       string `json:"err,omitempty"`
}

var (
	pstatMu   sync.Mutex
	pstats    map[string]*proxyStat
	connSeq   int64
	dialFail  int64
	dialTotal int64
)

func recordStat(st proxyStat) {
	pstatMu.Lock()
	defer pstatMu.Unlock()
	if pstats == nil {
		pstats = map[string]*proxyStat{}
	}
	cur, ok := pstats[st.Host]
	if !ok {
		cp := st
		pstats[st.Host] = &cp
		return
	}
	cur.Bytes += st.Bytes
	cur.Attempts += st.Attempts
	if st.ElapsedMs > cur.ElapsedMs {
		cur.ElapsedMs = st.ElapsedMs
	}
	if st.OK {
		cur.OK = true
		cur.Upstream = st.Upstream
		cur.WinnerIdx = st.WinnerIdx
	} else if cur.OK == false {
		cur.Err = st.Err
	}
}

func proxyStatsSnapshot() (map[string]interface{}, []string) {
	pstatMu.Lock()
	defer pstatMu.Unlock()
	hosts := make([]string, 0, len(pstats))
	out := map[string]*proxyStat{}
	for h, s := range pstats {
		hosts = append(hosts, h)
		cp := *s
		out[h] = &cp
	}
	sort.Strings(hosts)

	lines := make([]string, 0, len(hosts))
	for _, h := range hosts {
		s := out[h]
		state := "失败"
		if s.OK {
			state = "成功"
		}
		lines = append(lines, fmt.Sprintf("%s -> %s（第 %d 个候选命中，共试 %d 个，耗时 %dms，%d 字节，%s）",
			h, s.Upstream, s.WinnerIdx, s.Attempts, s.ElapsedMs, s.Bytes, state))
	}

	agg := map[string]interface{}{
		"hosts":      out,
		"connTotal":  atomic.LoadInt64(&connSeq),
		"dialTotal":  atomic.LoadInt64(&dialTotal),
		"dialFailed": atomic.LoadInt64(&dialFail),
	}
	return agg, lines
}

// ---------- 出口健康账本（只用于排序，永不用于否决） ----------

const (
	probeCacheTTL = 3 * time.Minute // 一次预检结论的有效期
	suspectWindow = 3 * time.Minute // 降权时长（短一点，因为阻断本身是随机的）
	badThreshold  = 3               // 连续被抓到几次才降权
	replayMaxBytes = 16 << 10       // 可重放的客户端字节上限（TLS ClientHello 通常 1~2KB）
	firstByteWait  = 2500 * time.Millisecond
	replayAttempts = 20              // 轮数上限只是防死循环；真正的刹车是 handshakeBudget
	firstByteWaitFast = 1200 * time.Millisecond // 第 3 轮起用更短的等待

	// 下面三条是 2026-12-11 第二轮修复新增的，针对「白板」的真正成因（见 run.log 11:38:52）。
	//
	// 日志证据：两条隧道（源端口 58388/58390）在同一秒内启动，各自独立跑重放，
	// 1 秒内对 GitHub 打出去 10 多次连接，结果 112.3/113.3/114.3 各被记「坏 3 次」——
	// 那是**我们自己**在同一瞬间重复打出来的，不是这三个 IP 真的一起坏了。
	//
	//   - ipCooldown：刚被掐过的出口歇 400ms，让并发的另一条隧道换抽签对象，避免自伤；
	//   - jitter*：轮次之间随机错开，把「0.3 秒烧完 6 轮」摊成「约 1.5 秒分散打完」；
	//   - handshakeMax：同时处于握手阶段的隧道上限，压住浏览器并发造成的突发。
	ipCooldown   = 400 * time.Millisecond
	jitterMin    = 180 * time.Millisecond
	jitterMax    = 350 * time.Millisecond
	handshakeMax = 4

	// handshakeBudget 是整条隧道握手的**总**时间预算。
	// 没有它，6 轮 × 2.5 秒等待在「全段被封」时会算出 15 秒以上，
	// 实测把浏览器挂到 45 秒才报错（run.log 11:45:21 那两条竞速验收）。
	// 超过预算就放手，让浏览器自己显示错误页——能给用户重试的机会，
	// 比无声挂着一条死连接强。
	//
	// 2026-12-12 由 9 秒放宽到 15 秒：出口池整体被封时（当天 11 个硬编码 IP
	// 一分钟内同时失效），9 秒只够抽 4 轮签，实测 20 轮重放 0 次成功；放宽后
	// 同样的封锁强度能多抽 2~3 轮，且 DoH 补池需要约 1~4 秒把新出口补进来，
	// 预算太短会在补池生效前就把连接判死。代价是极端情况下错误页晚 6 秒出现。
	handshakeBudget = 15 * time.Second
	gateWaitMax     = 5 * time.Second
)

var (
	ipGateMu     sync.Mutex
	ipCoolUntil  = map[string]time.Time{}
	handshakeSem = make(chan struct{}, handshakeMax)
)

func ipCooling(ip string) bool {
	ipGateMu.Lock()
	defer ipGateMu.Unlock()
	t, ok := ipCoolUntil[ip]
	return ok && time.Now().Before(t)
}

func ipCool(ip string) {
	if ip == "" {
		return
	}
	ipGateMu.Lock()
	defer ipGateMu.Unlock()
	ipCoolUntil[ip] = time.Now().Add(ipCooldown)
}

// warmPool 把正在冷却的 IP 挑出去；过滤后若一个不剩，调用方应忽略本函数的结论。
func warmPool(ips []string) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		if !ipCooling(ip) {
			out = append(out, ip)
		}
	}
	return out
}

func jitter() time.Duration {
	d := jitterMin
	if span := int64(jitterMax - jitterMin); span > 0 {
		d += time.Duration(rand.Int63n(span))
	}
	return d
}

// validTLSRecordHeader 校验 5 字节 TLS 记录头：type(1) + version(2) + length(2)。
// 半死出口的典型形态是「吐一两个字节就干净关闭」，那连长度字段都没到，
// 喂给浏览器就是截断记录 → 白屏且没有任何错误提示。所以判据必须落在这里。
func validTLSRecordHeader(b []byte) bool {
	if len(b) < 5 {
		return false
	}
	switch b[0] {
	case 0x14, 0x15, 0x16, 0x17: // ChangeCipherSpec / Alert / Handshake / ApplicationData
	default:
		return false
	}
	if b[1] != 0x03 || b[2] > 0x04 { // TLS 主版本恒为 3
		return false
	}
	ln := int(b[3])<<8 | int(b[4])
	return ln > 0 && ln <= 16384
}

// readTLSProof 读出一条**完整**的首记录，作为「这条出口真的能用」的证明。
//
// 为什么必须读全整条而不是只看头：日志里出现过两类半死出口——「收到 0/5 字节」
// 和「收到 10 字节」。后者能凑出一个合法记录头，正文却断了；浏览器解不出
// ServerHello，结果还是白屏。只有把头 + 声明长度的正文一起读满，
// 「通」这个判断才站得住。此时一个字节都还没转给客户端，失败重放仍然安全。
func readTLSProof(up net.Conn, port string, wait time.Duration) ([]byte, error) {
	if port != "443" {
		b := make([]byte, 1)
		_ = up.SetReadDeadline(time.Now().Add(wait))
		n, err := io.ReadFull(up, b)
		_ = up.SetReadDeadline(time.Time{})
		if n < 1 || err != nil {
			return nil, fmt.Errorf("首字节未到达：%v", err)
		}
		return b[:1], nil
	}
	hdr := make([]byte, 5)
	_ = up.SetReadDeadline(time.Now().Add(wait))
	n, err := io.ReadFull(up, hdr)
	_ = up.SetReadDeadline(time.Time{})
	if n < 5 || err != nil {
		return nil, fmt.Errorf("记录头只收到 %d/5 字节：%v", n, err)
	}
	if !validTLSRecordHeader(hdr) {
		return nil, fmt.Errorf("记录头不合法：% x", hdr)
	}
	bodyLen := int(hdr[3])<<8 | int(hdr[4])
	body := make([]byte, bodyLen)
	_ = up.SetReadDeadline(time.Now().Add(wait))
	bn, berr := io.ReadFull(up, body)
	_ = up.SetReadDeadline(time.Time{})
	if bn < bodyLen || berr != nil {
		return nil, fmt.Errorf("记录正文只收到 %d/%d 字节：%v", bn, bodyLen, berr)
	}
	// Alert（0x15）不是「通」，是「服务器拒绝握手」。日志里 127 字节那一条就是
	// 这个：一条完整、合法的 Alert 记录，被判成功，浏览器拿到它只能白屏。
	// 必须当成坏出口换一条重抽——此时仍然一个字节都没转给客户端，重放安全。
	if hdr[0] == 0x15 {
		lvl, desc := 0, 0
		if len(body) > 0 {
			lvl = int(body[0])
		}
		if len(body) > 1 {
			desc = int(body[1])
		}
		return nil, fmt.Errorf("服务器回了 TLS Alert（级别 %d 描述 %d），拒绝握手", lvl, desc)
	}
	return append(hdr, body...), nil
}

type ipHealth struct {
	good      int
	bad       int
	verified  time.Time
	suspectTo time.Time
	lastWhy   string
}

var (
	healthMu sync.Mutex
	health   = map[string]*ipHealth{}
)

func getHealthLocked(ip string) *ipHealth {
	h, ok := health[ip]
	if !ok {
		h = &ipHealth{}
		health[ip] = h
	}
	return h
}

func healthyLocked(h *ipHealth) bool {
	return time.Now().After(h.suspectTo) && !h.verified.IsZero() && time.Since(h.verified) < probeCacheTTL
}

func markGood(ip string) {
	if ip == "" {
		return
	}
	healthMu.Lock()
	defer healthMu.Unlock()
	h := getHealthLocked(ip)
	h.good++
	h.bad = 0
	h.suspectTo = time.Time{}
}

// markVerified 由预检调用：只说明「这一刻它通过了一次」，不代表以后每次都过
func markVerified(ip string) {
	healthMu.Lock()
	defer healthMu.Unlock()
	h := getHealthLocked(ip)
	h.verified = time.Now()
	h.suspectTo = time.Time{}
}

func markBad(ip, why string) {
	if ip == "" {
		return
	}
	healthMu.Lock()
	defer healthMu.Unlock()
	h := getHealthLocked(ip)
	h.bad++
	h.good = 0
	h.lastWhy = why
	if h.bad >= badThreshold {
		h.suspectTo = time.Now().Add(suspectWindow)
	}
}

func isVerified(ip string) bool {
	healthMu.Lock()
	defer healthMu.Unlock()
	h, ok := health[ip]
	if !ok {
		return false
	}
	return healthyLocked(h)
}

func isSuspect(ip string) bool {
	healthMu.Lock()
	defer healthMu.Unlock()
	h, ok := health[ip]
	if !ok {
		return false
	}
	return time.Now().Before(h.suspectTo)
}

func healthLines() []string {
	healthMu.Lock()
	defer healthMu.Unlock()
	if len(health) == 0 {
		return nil
	}
	ips := make([]string, 0, len(health))
	for ip := range health {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		h := health[ip]
		state := "未预检"
		if healthyLocked(h) {
			state = "预检通过"
		} else if time.Now().Before(h.suspectTo) {
			state = "降权至 " + h.suspectTo.Format("15:04:05")
		}
		out = append(out, fmt.Sprintf("%s 好%d/坏%d %s %s", ip, h.good, h.bad, state, h.lastWhy))
	}
	return out
}

// ---------- 候选与竞速 ----------

func candidates(host string) []string {
	routesMu.RLock()
	defer routesMu.RUnlock()
	if ips, ok := routes.Exact[host]; ok && len(ips) > 0 {
		return ips
	}
	// 后缀规则须最长优先，避免 .githubusercontent.com 被更短的规则抢先命中
	best := ""
	var bestIPs []string
	for suf, ips := range routes.Suffixes {
		if strings.HasSuffix(host, suf) && len(suf) > len(best) && len(ips) > 0 {
			best = suf
			bestIPs = ips
		}
	}
	return bestIPs
}

// rankCandidates 按健康状况重排：预检通过的排前面、被降权的排最后。
// 注意这里只**排序**，不删除任何候选——阻断是随机的，被降权的 IP 下一秒可能就通了。
func rankCandidates(ips []string) []string {
	okList := make([]string, 0, len(ips))
	unkList := make([]string, 0, len(ips))
	badList := make([]string, 0, len(ips))
	for _, ip := range ips {
		switch {
		case isVerified(ip):
			okList = append(okList, ip)
		case isSuspect(ip):
			badList = append(badList, ip)
		default:
			unkList = append(unkList, ip)
		}
	}
	out := make([]string, 0, len(ips))
	out = append(out, okList...)
	out = append(out, unkList...)
	out = append(out, badList...)
	return out
}

// probeUpstream 预检：TLS 握手 + 真的发一个 HTTP 请求并读回状态行。
// 结论**只用于排序**，失败也不会让这个 IP 退出候选（见文件头第 3 条）。
func probeUpstream(host, ip, port string, timeout time.Duration) bool {
	if port == "" {
		port = "443"
	}
	if port != "443" {
		return true
	}
	d := &net.Dialer{Timeout: timeout}
	conn, err := tls.DialWithDialer(d, "tcp", net.JoinHostPort(ip, port), &tls.Config{ServerName: host})
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	req := "HEAD / HTTP/1.1\r\nHost: " + host + "\r\n" +
		"User-Agent: GitHubOneClient/" + appVersion + "\r\nAccept: */*\r\nConnection: close\r\n\r\n"
	if _, werr := io.WriteString(conn, req); werr != nil {
		return false
	}
	line, rerr := bufio.NewReader(conn).ReadString('\n')
	if rerr != nil {
		return false
	}
	return strings.HasPrefix(line, "HTTP/")
}

// warmUpExits 启动时把所有候选出口预检一遍（按 IP 去重），填好排序用的信息。
// 异步调用：预检只是锦上添花，不该让窗口晚开几秒。
func warmUpExits() {
	done := map[string]bool{}
	type job struct{ host, ip string }
	var jobs []job
	routesMu.RLock()
	for host, ips := range routes.Exact {
		for _, ip := range ips {
			if done[ip] {
				continue
			}
			done[ip] = true
			jobs = append(jobs, job{host, ip})
		}
	}
	routesMu.RUnlock()
	start := time.Now()
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	var verified int64
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if probeUpstream(j.host, j.ip, "443", 2500*time.Millisecond) {
				atomic.AddInt64(&verified, 1)
				markVerified(j.ip)
			} else {
				markBad(j.ip, "预检未通过")
			}
		}(j)
	}
	wg.Wait()
	note("出口预检完成：%d 个候选 IP（%d 个通过），耗时 %dms（结论仅用于排序，不影响可用性）",
		len(jobs), atomic.LoadInt64(&verified), time.Since(start).Milliseconds())
	for _, l := range healthLines() {
		note("出口账本 %s", l)
	}
	// 一个都没通过 = 整张静态表已经过期，立刻去 DNS 要一批新的。
	// 这不是致命错误：补池是后台的，浏览器当前这条连接该怎么失败还怎么失败。
	if len(jobs) > 0 && atomic.LoadInt64(&verified) == 0 {
		requestRefresh("启动预检全部失败")
	}
}

type dialResult struct {
	c   net.Conn
	ip  string
	err error
}

// dialUpstream 对候选 IP 错开发车，取第一个 TCP 握手成功的连接。
func dialUpstream(host, port string, stagger time.Duration) (net.Conn, string, int, int, error) {
	return dialUpstreamExcept(host, port, stagger, nil)
}

// dialUpstreamExcept 同上，但可排除最近已经试过并失败的 IP。
func dialUpstreamExcept(host, port string, stagger time.Duration, skip map[string]bool) (net.Conn, string, int, int, error) {
	ips := candidates(host)
	if len(ips) == 0 {
		atomic.AddInt64(&dialTotal, 1)
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 6*time.Second)
		if err != nil {
			atomic.AddInt64(&dialFail, 1)
		}
		return c, host, 0, 1, err
	}

	ordered := rankCandidates(ips)
	pool := make([]string, 0, len(ordered))
	for _, ip := range ordered {
		if skip != nil && skip[ip] {
			continue
		}
		pool = append(pool, ip)
	}
	if len(pool) == 0 {
		return nil, "", -1, 0, fmt.Errorf("该 host 的候选 IP 都已试过并失败")
	}
	// 冷却过滤：刚失败过的出口先让开，让并发中的另一条隧道换个抽签对象。
	// 过滤后一个不剩就忽略冷却——冷却只是避让，永远不是否决。
	if warm := warmPool(pool); len(warm) > 0 {
		pool = warm
	}

	ch := make(chan dialResult, len(pool))
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopAll := func() { stopOnce.Do(func() { close(stop) }) }

	for i := range pool {
		go func(i int) {
			if i > 0 {
				select {
				case <-stop:
					return
				case <-time.After(time.Duration(i) * stagger):
				}
			}
			select {
			case <-stop:
				return
			default:
			}
			atomic.AddInt64(&dialTotal, 1)
			// 2 秒而不是 5 秒：实测坏的出口要么立刻 RST、要么 SYN 石沉大海。
			// 5 秒会让「全候选失败」的一轮白等 5 秒，9 秒预算只够试 1 轮（日志里重放 0 次），
			// 抽签次数直接被压死。压到 2 秒后同样预算能试 4 轮。
			c, err := net.DialTimeout("tcp", net.JoinHostPort(pool[i], port), 2*time.Second)
			if err != nil {
				atomic.AddInt64(&dialFail, 1)
			}
			ch <- dialResult{c, pool[i], err}
		}(i)
	}

	var lastErr error
	tried := 0
	for got := 0; got < len(pool); got++ {
		r := <-ch
		tried++
		if r.err != nil {
			lastErr = r.err
			continue
		}
		stopAll()
		go func(remain int) {
			for k := 0; k < remain; k++ {
				select {
				case rr := <-ch:
					if rr.c != nil {
						_ = rr.c.Close()
					}
				case <-time.After(6 * time.Second):
					return
				}
			}
		}(len(pool) - got - 1)
		return r.c, r.ip, tried, tried, nil
	}
	stopAll()
	return nil, "", -1, tried, lastErr
}

// readErrRecorder 记下「从上游读」这一侧的异常，用来区分两种断法：
//   - 上游被掐（unexpected EOF / RST）→ 这是我们要抓的坏连接；
//   - 客户端主动断开（用户点了别的链接）→ io.Copy 报的是写错误，上游读侧没有错误。
type readErrRecorder struct {
	r   io.Reader
	err error
}

func (e *readErrRecorder) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		e.err = err
	}
	return n, err
}

// pump 上游已经确认能回字节之后的普通双向透传。
func pump(client net.Conn, br *bufio.Reader, up net.Conn, first int64) (int64, bool) {
	var total int64
	atomic.StoreInt64(&total, first)
	done := make(chan struct{})
	go func() {
		n, _ := io.Copy(up, br)
		atomic.AddInt64(&total, n)
		if tc, ok := up.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		close(done)
	}()
	rec := &readErrRecorder{r: up}
	n, _ := io.Copy(client, rec)
	atomic.AddInt64(&total, n)
	<-done
	_ = up.Close()
	return atomic.LoadInt64(&total), rec.err != nil
}

// tunnelConnect 处理 CONNECT：带「换出口重放」的握手。
//
// 流程：连上上游 → 回 200 → 读客户端首个数据块（TLS ClientHello）→ 转给上游 →
// 等上游第一个字节。等到就转入普通透传；等不到（超时/被 RST）就换一条 IP 重建，
// 把刚才那一段客户端字节原样重放。最多重放 replayAttempts 轮。
//
// 为什么重放是安全的：此时上游一个字节都还没回过，客户端也还没收到任何响应，
// 整段交互在语义上等于「什么都没发生」，换条出口重发就像客户端自己重连一次。
// 一旦上游回过字节就调用 pump，不再有任何重放。
func tunnelConnect(c net.Conn, br *bufio.Reader, host, port string) (ip string, total int64, ok bool, sent200 bool, attempts int) {
	// 限流：同时只允许 handshakeMax 条隧道处于握手阶段。浏览器开首页会并发建多条
	// 隧道，不限的话它们会把同一批 IP 在同一秒里打个遍，等于自己制造突发。
	held := false
	select {
	case handshakeSem <- struct{}{}:
		held = true
	case <-time.After(gateWaitMax):
		// 排队太久也要放行——限流是为了避让，绝不能把连接卡死
	}
	// release 幂等：握手一成功就要立刻放行，不能等整条连接结束——
	// 否则首页的长时间下载会把其它连接的握手全堵住。
	release := func() {
		if held {
			<-handshakeSem
			held = false
		}
	}
	defer release()

	start := time.Now()
	skip := map[string]bool{}
	var pending []byte
	sentOK := false
	var lastErr error
	lastIP := ""

	for attempt := 1; attempt <= replayAttempts; attempt++ {
		// 总预算到了就收手，剩下的轮次不再试——把错误尽快还给浏览器
		if time.Since(start) > handshakeBudget {
			lastErr = fmt.Errorf("握手超出总预算 %s", handshakeBudget)
			break
		}
		up, ip, _, attempts, derr := dialUpstreamExcept(host, port, 120*time.Millisecond, skip)
		if derr != nil {
			lastErr = derr
			// 一轮候选全试完了（或被冷却/排除挡空）：清空排除表，重新开始抽。
			// 阻断是按连接随机的——刚才被掐的那个 IP，下一秒完全可能通；
			// 因为「它刚才失败过」就永久把它排除，等于自己把候选池缩小到零。
			// 真正的刹车是循环顶部的 handshakeBudget，不是排除表。
			skip = map[string]bool{}
			time.Sleep(jitter())
			continue
		}
		skip[ip] = true
		lastIP = ip

		if !sentOK {
			_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			_ = c.SetDeadline(time.Time{})
			sentOK = true
		} else {
			note("隧道重试 %s 第 %d 次，改用 %s", host, attempt, ip)
		}

		// 第一轮：读客户端首块并转给上游；后续轮次直接重放
		if pending == nil {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, replayMaxBytes)
			n, _ := br.Read(buf)
			_ = c.SetReadDeadline(time.Time{})
			if n == 0 {
				// 客户端 3 秒内没发数据（典型是预连接）。没有可重放的字节，
				// 直接关掉让浏览器重新按需连接，比挂着一条不确定的隧道更干净。
				_ = up.Close()
				if !sentOK {
					return "", 0, false, sentOK, attempts
				}
				recordStat(proxyStat{Host: host, Upstream: ip, Attempts: attempts, OK: true, ElapsedMs: time.Since(start).Milliseconds()})
				return ip, 0, true, true, attempts
			}
			pending = buf[:n]
		}
		if _, werr := up.Write(pending); werr != nil {
			_ = up.Close()
			lastErr = werr
			markBad(ip, "写上游失败")
			ipCool(ip)
			continue
		}

		// 等上游「一条完整合法的 TLS 记录」——这是这条连接到底通不通的唯一硬证据。
		// 以前只读 1 字节就算赢，结果把 116.3 那种「吐 2 字节就干净 EOF」的半死出口
		// 当成了成功（账本 好2/坏0），浏览器拿到截断记录直接白屏。
		// 前两轮给足 2.5 秒（可能是慢而通）；第三轮起缩到 1.2 秒，
		// 因为这时多半是死挂的连接，不值得再等——省下的时间用来多试几个出口。
		wait := firstByteWait
		if attempt >= 3 {
			wait = firstByteWaitFast
		}
		// 剩余预算不够就按剩余时间等，别为了等够 2.5 秒把总预算撑破
		if rem := handshakeBudget - time.Since(start); rem < wait {
			wait = rem
		}
		if wait < 200*time.Millisecond {
			lastErr = fmt.Errorf("握手预算耗尽")
			break
		}
		proof, perr := readTLSProof(up, port, wait)
		if perr != nil {
			_ = up.Close()
			lastErr = perr
			markBad(ip, "首记录未到达")
			ipCool(ip)
			note("隧道失败 %s -> %s（%v，已换出口重放）", host, ip, perr)
			// 此时一个字节都没转给客户端，重放依然安全
			if attempt < replayAttempts {
				time.Sleep(jitter())
			}
			continue
		}
		if _, werr := c.Write(proof); werr != nil {
			_ = up.Close()
			return ip, 0, true, true, attempts
		}
		release() // 握手已成，放开名额让后面的连接开始
		total, upErr := pump(c, br, up, int64(len(proof)))
		// 只搬了一两百字节的连接，多数是 Chrome 的预连接（preconnect）：
		// 它开一条备用 socket，拿到 ServerHello 就丢掉，改用另一条。
		// 这类连接既不能证明出口好，也不能证明坏，所以**不动账本**，只记一笔。
		// （早先把它记成「好」，会让账本里堆满从没真正搬过内容的出口。）
		if total < 512 {
			note("隧道早断 %s -> %s（首记录 %d 字节，整条只搬了 %d 字节，上游错误=%v）",
				host, ip, len(proof), total, upErr)
		} else {
			markGood(ip)
			if upErr && total < 4096 {
				markBad(ip, "上游中途中断")
			}
		}
		recordStat(proxyStat{Host: host, Upstream: ip, Attempts: attempts, OK: true,
			ElapsedMs: time.Since(start).Milliseconds(), Bytes: total, Tries: attempt})
		return ip, total, true, true, attempts
	}

	// 走到这里说明整条预算烧完了，一个出口都没谈成。这正是静态表整体过期的
	// 典型形态（2026-12-12：11 个硬编码 IP 同时失效），去 DNS 要一批新出口，
	// 救的是浏览器的**下一次**重试——本次请求已经救不回来了。
	requestRefresh("隧道全部出口失败")
	recordStat(proxyStat{Host: host, Upstream: lastIP, Attempts: 1, OK: false,
		ElapsedMs: time.Since(start).Milliseconds(), Err: fmt.Sprint(lastErr)})
	return lastIP, 0, false, sentOK, 1
}

func handleProxyConn(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(120 * time.Second))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}

	if req.Method == http.MethodConnect {
		host, port, splitErr := net.SplitHostPort(req.Host)
		if splitErr != nil {
			host, port = req.Host, "443"
		}
		ip, _, ok, sent200, _ := tunnelConnect(c, br, host, port)
		if !ok {
			if !sent200 {
				_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
			}
			note("CONNECT 失败 %s（候选 %s，失败原因已记入账本）", req.Host, ip)
			return
		}
		return
	}

	// 明文 HTTP（非 CONNECT）：读到哪写到哪，Host 头原样保留
	host := req.URL.Host
	port := req.URL.Port()
	if port == "" {
		port = "80"
	}
	if host == "" {
		host = req.Host
		if h, p, e := net.SplitHostPort(host); e == nil {
			host, port = h, p
		}
	}
	up, _, _, _, derr := dialUpstream(host, port, 120*time.Millisecond)
	if derr != nil {
		_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
		return
	}
	defer up.Close()
	req.RequestURI = ""
	if err := req.Write(up); err != nil {
		return
	}
	_, _ = io.Copy(c, up)
}

func startProxy() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt64(&connSeq, 1)
			go handleProxyConn(c)
		}
	}()
	return ln.Addr().String(), nil
}
