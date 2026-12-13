// 下载引擎：字节由宿主自己拉，不走页面 fetch + base64。
//
// 三条设计来自前面的实测与取舍：
//
//  1. 传输策略必须留在宿主。WebView2 的 DownloadStarting 只能「允许/取消/改路径」，
//     字节流归 Edge 下载栈，拿不到数据就没法做分段并发、没法按段换 IP、没法控制重试。
//     而这个产品的价值就在「加速」——所以下载器自己写。
//
//  2. 分段并发 + 每段独立竞速。proxy.go 的 dialUpstream 每次调用都会重新在候选 IP 里
//     错开发车，因此每一段请求天然是一次独立的选路；某段的 IP 中途死掉，其余段不受影响。
//
//  3. 必须校验长度。GitHub 的 release 资产走 302 跳到 *.githubusercontent.com，
//     中途断流时读到的字节数会少于 Content-Length；不校验就会留下一个静默损坏的文件。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	dlMinSegSize = 2 << 20 // 每段至少 2MB，太小反而被握手开销吃掉
	dlMaxSegs    = 6       // 上限 6 段：再多对单用户带宽没有收益，只是并发连接数增加
	dlRetries    = 3       // 每段最多尝试 3 次，每次都会重新竞速选路
)

type dlTask struct {
	ID     string   `json:"id"`
	URL    string   `json:"url"`
	Name   string   `json:"name"`
	Path   string   `json:"path"`
	Total  int64    `json:"total"`
	Status string   `json:"status"` // probing / downloading / done / error / canceled
	Err    string   `json:"err,omitempty"`
	Segs   int      `json:"segs"`
	Routes int      `json:"routes"` // 实际用过的不同出口 IP 条数
	Exits  []string `json:"exits,omitempty"`

	received int64 // 原子累加
	started  time.Time
	mu       sync.Mutex
	speed    int64
	lastAt   time.Time
	lastByte int64

	ctx    context.Context
	cancel context.CancelFunc
}

var (
	dlMu    sync.Mutex
	dlTasks = map[string]*dlTask{}
	dlSeq   int64
)

func (t *dlTask) addBytes(n int64) { atomic.AddInt64(&t.received, n) }

func (t *dlTask) setStatus(s string, err error) {
	t.mu.Lock()
	t.Status = s
	if err != nil {
		t.Err = err.Error()
	}
	t.mu.Unlock()
}

// snapshot 算一次瞬时速度（按上次取样算，不用总平均，否则大文件后段看不出卡顿）
func (t *dlTask) snapshot() map[string]interface{} {
	rec := atomic.LoadInt64(&t.received)
	t.mu.Lock()
	now := time.Now()
	if !t.lastAt.IsZero() {
		if dt := now.Sub(t.lastAt).Seconds(); dt > 0.2 {
			t.speed = int64(float64(rec-t.lastByte) / dt)
			t.lastByte = rec
			t.lastAt = now
		}
	} else {
		t.lastAt = now
		t.lastByte = rec
	}
	out := map[string]interface{}{
		"id":       t.ID,
		"name":     t.Name,
		"status":   t.Status,
		"err":      t.Err,
		"total":    t.Total,
		"received": rec,
		"speed":    t.speed,
		"segs":     t.Segs,
		"routes":   t.Routes,
		"exits":    t.Exits,
	}
	t.mu.Unlock()
	return out
}

// raceTransport 让每个连接都经过 proxy.go 的候选 IP 竞速：
// 同一个 host 的每次 dial 都重新发车，因此换段即换路，单段还能自动重试换 IP。
// onDial 把「这次实际连到了哪个 IP」回传给任务，用来统计真的用了几条出口；
// 不能用 Content-Range 之类响应头去数，那统计的是分段数，不是出口数。
func raceTransport(onDial func(ip string)) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				host, port = addr, "443"
			}
			c, ip, _, _, derr := dialUpstream(host, port, 120*time.Millisecond)
			if derr == nil && onDial != nil && ip != "" {
				onDial(ip)
			}
			return c, derr
		},
		ForceAttemptHTTP2:     false, // 关掉 H2：Range 分段在 HTTP/1.1 下行为最可预期
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		MaxIdleConnsPerHost:   dlMaxSegs,
		IdleConnTimeout:       30 * time.Second,
	}
}

// probeAsset 拿总长度与是否支持分段。用 Range: bytes=0-0 而不是 HEAD：
// GitHub 的资产地址经过 302 后 HEAD 有时不返回 Content-Length，Range 请求拿到的
// Content-Range 里一定带着总长度，是这个场景下更可靠的来源。
func probeAsset(ctx context.Context, cl *http.Client, rawURL string) (size int64, ranges bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, false, err
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("User-Agent", "GitHubOneClient/"+appVersion)
	resp, err := cl.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1))

	switch resp.StatusCode {
	case http.StatusPartialContent:
		// Content-Range: bytes 0-0/123456
		cr := resp.Header.Get("Content-Range")
		if i := strings.LastIndex(cr, "/"); i >= 0 {
			if n, e := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64); e == nil && n > 0 {
				return n, true, nil
			}
		}
		return 0, false, fmt.Errorf("响应缺少 Content-Range 总长度: %s", cr)
	case http.StatusOK:
		// 服务器不支持 Range，退化成单流；长度可能没有，靠读多少算多少
		return resp.ContentLength, false, nil
	default:
		return 0, false, fmt.Errorf("探测失败 HTTP %d", resp.StatusCode)
	}
}

// fetchSeg 下载 [start, end] 这一段并写进文件对应偏移。
// 失败就整段重来（不是续写），因为部分写入的字节无法确认完整性；
// 每段都会新建连接，等于每次重试都重新做一次候选 IP 竞速。
func (t *dlTask) fetchSeg(f *os.File, cl *http.Client, start, end int64) error {
	var lastErr error
	for attempt := 0; attempt < dlRetries; attempt++ {
		if err := t.ctx.Err(); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(t.ctx, http.MethodGet, t.URL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		req.Header.Set("User-Agent", "GitHubOneClient/"+appVersion)

		resp, err := cl.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("分段请求 HTTP %d", resp.StatusCode)
			continue
		}

		// 显式指定偏移写入：多个 goroutine 并发写同一文件的互不重叠区间是安全的
		off := start
		buf := make([]byte, 128<<10)
		ok := true
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := f.WriteAt(buf[:n], off); werr != nil {
					_ = resp.Body.Close()
					return werr
				}
				off += int64(n)
				t.addBytes(int64(n))
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				ok = false
				lastErr = rerr
				break
			}
			if off > end {
				// 服务器多给了字节（不该发生），截断到本段边界
				break
			}
		}
		_ = resp.Body.Close()
		if ok && off == end+1 {
			return nil
		}
		if ok {
			lastErr = fmt.Errorf("分段字节数不足：期望 %d，实得 %d", end-start+1, off-start)
		}
		// 重试前把这段的进度退回去，避免速度与总进度被重复累加
		t.addBytes(-(off - start))
	}
	if lastErr == nil {
		lastErr = errors.New("分段下载失败")
	}
	return lastErr
}

// singleStream 是不支持 Range 时的退化路径：一条连接从头读到尾。
func (t *dlTask) singleStream(f *os.File, cl *http.Client) error {
	req, err := http.NewRequestWithContext(t.ctx, http.MethodGet, t.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "GitHubOneClient/"+appVersion)
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	buf := make([]byte, 256<<10)
	var off int64
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.WriteAt(buf[:n], off); werr != nil {
				return werr
			}
			off += int64(n)
			t.addBytes(int64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	return nil
}

func safeName(raw string) string {
	// 资产名可能带 URL 编码（%20 之类），先解一次再清洗路径分隔符
	if d, err := url.PathUnescape(raw); err == nil {
		raw = d
	}
	raw = filepath.Base(strings.TrimSpace(raw))
	raw = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			return '_'
		}
		return r
	}, raw)
	if raw == "" || raw == "." || raw == ".." {
		return "download.bin"
	}
	return raw
}

// startDownload 起一个任务并立刻返回 ID，进度靠 dlSnapshot 轮询。
func startDownload(rawURL, rawName, dir string) (*dlTask, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("地址无效")
	}
	name := safeName(rawName)
	if name == "download.bin" {
		name = safeName(filepath.Base(u.Path))
	}
	_ = os.MkdirAll(dir, 0o755)

	ctx, cancel := context.WithCancel(context.Background())
	id := strconv.FormatInt(atomic.AddInt64(&dlSeq, 1), 10)
	t := &dlTask{
		ID:      id,
		URL:     u.String(),
		Name:    name,
		Path:    filepath.Join(dir, name),
		Status:  "probing",
		started: time.Now(),
		ctx:     ctx,
		cancel:  cancel,
	}

	dlMu.Lock()
	dlTasks[id] = t
	dlMu.Unlock()

	go t.run()
	return t, nil
}

func (t *dlTask) run() {
	// 记录本任务实际用过的出口 IP：竞速每次都可能选到不同候选，
	// 这个集合就是「换线真的发生了」的直接证据。
	ipSet := &sync.Map{}
	cl := &http.Client{
		Transport: raceTransport(func(ip string) { ipSet.Store(ip, struct{}{}) }),
		Timeout:   0,
	}
	defer cl.CloseIdleConnections()

	size, rangeOK, err := probeAsset(t.ctx, cl, t.URL)
	if err != nil {
		t.setStatus("error", err)
		note("下载失败 %s：探测阶段 %v", t.Name, err)
		return
	}
	t.mu.Lock()
	t.Total = size
	t.mu.Unlock()

	f, err := os.OpenFile(t.Path+".part", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.setStatus("error", err)
		return
	}

	segs := 1
	if rangeOK && size > 0 {
		segs = int(size / dlMinSegSize)
		if segs < 1 {
			segs = 1
		}
		if segs > dlMaxSegs {
			segs = dlMaxSegs
		}
	}
	t.mu.Lock()
	t.Segs = segs
	t.Status = "downloading"
	t.mu.Unlock()
	note("开始下载 %s（%d 字节，%d 段并发，支持分段=%v）", t.Name, size, segs, rangeOK)

	var runErr error
	if !rangeOK || size <= 0 {
		runErr = t.singleStream(f, cl)
	} else {
		chunk := size / int64(segs)
		var wg sync.WaitGroup
		errCh := make(chan error, segs)
		for i := 0; i < segs; i++ {
			start := int64(i) * chunk
			end := start + chunk - 1
			if i == segs-1 {
				end = size - 1
			}
			wg.Add(1)
			go func(s, e int64) {
				defer wg.Done()
				if err := t.fetchSeg(f, cl, s, e); err != nil {
					errCh <- err
				}
			}(start, end)
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			runErr = e
		}
	}

	var ips []string
	ipSet.Range(func(k, _ interface{}) bool {
		if s, ok := k.(string); ok {
			ips = append(ips, s)
		}
		return true
	})
	t.mu.Lock()
	t.Routes = len(ips)
	t.Exits = ips
	t.mu.Unlock()

	if cerr := f.Close(); cerr != nil && runErr == nil {
		runErr = cerr
	}

	if runErr != nil || t.ctx.Err() != nil {
		_ = os.Remove(t.Path + ".part")
		if t.ctx.Err() != nil {
			t.setStatus("canceled", nil)
		} else {
			t.setStatus("error", runErr)
		}
		note("下载中断 %s：%v", t.Name, runErr)
		return
	}

	// 长度校验：不通过就删掉，绝不留一个看起来正常、其实截断的文件
	st, serr := os.Stat(t.Path + ".part")
	if serr != nil {
		t.setStatus("error", serr)
		return
	}
	if t.Total > 0 && st.Size() != t.Total {
		_ = os.Remove(t.Path + ".part")
		t.setStatus("error", fmt.Errorf("长度校验失败：期望 %d 字节，实得 %d", t.Total, st.Size()))
		note("下载校验失败 %s", t.Name)
		return
	}
	if err := os.Rename(t.Path+".part", t.Path); err != nil {
		t.setStatus("error", err)
		return
	}
	t.setStatus("done", nil)
	note("下载完成 %s（%d 字节，耗时 %s）", t.Path, st.Size(), time.Since(t.started).Round(time.Second))
}

// dlSnapshot 给页面轮询：所有任务的最新状态
func dlSnapshot() []map[string]interface{} {
	dlMu.Lock()
	list := make([]*dlTask, 0, len(dlTasks))
	for _, t := range dlTasks {
		list = append(list, t)
	}
	dlMu.Unlock()

	out := make([]map[string]interface{}, 0, len(list))
	for _, t := range list {
		out = append(out, t.snapshot())
	}
	// 新的在前
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j]["id"].(string) > out[i]["id"].(string) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func dlCancel(id string) bool {
	dlMu.Lock()
	t := dlTasks[id]
	dlMu.Unlock()
	if t == nil {
		return false
	}
	t.cancel()
	return true
}

// dlHandle 处理页面过来的 JSON 指令，返回 JSON 字符串。
// 之所以全部走字符串进出：Bind 的反射调用按参数类型解码，字符串最省事也最不容易错。
func dlHandle(cmd string) string {
	var req struct {
		Op   string `json:"op"`
		URL  string `json:"url"`
		Name string `json:"name"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal([]byte(cmd), &req); err != nil {
		return `{"error":"指令解析失败"}`
	}
	switch req.Op {
	case "start":
		t, err := startDownload(req.URL, req.Name, dlDirPath())
		if err != nil {
			b, _ := json.Marshal(map[string]string{"error": err.Error()})
			return string(b)
		}
		b, _ := json.Marshal(map[string]interface{}{"id": t.ID, "name": t.Name})
		return string(b)
	case "cancel":
		b, _ := json.Marshal(map[string]bool{"ok": dlCancel(req.ID)})
		return string(b)
	case "list":
		b, _ := json.Marshal(dlSnapshot())
		return string(b)
	default:
		return `{"error":"未知操作"}`
	}
}
