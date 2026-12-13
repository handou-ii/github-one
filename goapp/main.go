// A 路线原生壳：单 exe + 系统 WebView2 运行时
//
// 验证三件事：
//  1. 单文件 exe 能否承载 WebView2 窗口（页面与脚本用 go:embed 打进 exe，不落盘）
//  2. 注入式中文化脚本能否在文档创建时生效（Init ≈ AddScriptToExecuteOnDocumentCreatedAsync）
//  3. 下载能否不经浏览器下载 API 而由页面 fetch + Base64 经桥接交给宿主写盘
//     （上游 off.js 分片下载就是这个架构，因此 WebView2 无需暴露 DownloadStarting 也能落地）
package main

import (
	"bytes"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	webview2 "github.com/jchv/go-webview2"
)

//go:embed www
var embedded embed.FS

//go:embed routes.json
var routesJSON []byte

var (
	mu         sync.Mutex
	notes      []string
	reports    = map[string]json.RawMessage{}
	finishOnce sync.Once
)

// 下载落盘目录（exe 同级的 downloads）。放包级是因为 download.go 也要用。
var downloadsDir string

func dlDirPath() string { return downloadsDir }

// appVersion 是发布版本号。
//
//	1.0   首个公开版本
//	1.0.1 修正浏览器数据目录命名（PocWebView2 → GitHubOneClient）；
//	      出口池扩容 + 运行时 DoH 补池 + 握手预算 9s → 15s（整表被封时的容量修复）
const appVersion = "1.0.1"

// watchSecs 返回自测观察窗长度。默认 14 秒，POC_WATCH 可覆盖——
// 启动页多了一次探测往返，14 秒有时会把「正在打开」这一帧截在窗口里，
// 排查时要能把窗口拉长到看完整条链路。
func watchSecs() int {
	if v := os.Getenv("POC_WATCH"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return 14
}

func note(format string, a ...interface{}) {
	line := "[" + time.Now().Format("15:04:05") + "] " + fmt.Sprintf(format, a...)
	mu.Lock()
	notes = append(notes, line)
	mu.Unlock()
	log.Println(line)
}

func startServer() (string, error) {
	sub, err := fs.Sub(embedded, "www")
	if err != nil {
		return "", err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/artifact.bin", func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 2*1024*1024)
		for i := range buf {
			buf[i] = byte((i * 31) >> 3)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprint(len(buf)))
		_, _ = w.Write(buf)
	})
	mux.Handle("/", http.FileServer(http.FS(sub)))
	// 下载引擎的确定性自测素材：24MB，字节按固定公式生成，支持 Range。
	// 用 ServeContent 而不是手写 Write，是因为它会正确实现 206/Content-Range，
	// 正好验证「探测总长 + 分段并发 + 长度校验」这条主路径。
	mux.HandleFunc("/dl-test.bin", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "dl-test.bin", time.Time{}, bytes.NewReader(dlTestPayload()))
	})
	// 回归用的假 release 资产：路径和真实 GitHub 一致（含 /releases/download/），
	// 这样下载面板的解析与点击接管逻辑可以在完全离线的情况下验证，
	// 不必依赖 github.com 当时通不通。
	mux.HandleFunc("/releases/download/", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(dlTestPayload()))
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	go func() { _ = http.Serve(ln, mux) }()
	return "http://" + ln.Addr().String(), nil
}

type saveRequest struct {
	Name string `json:"name"`
	B64  string `json:"b64"`
}

// 24MB 确定性素材：内容按 byte((i*31)>>3) 生成，下载完成后可逐字节核对，
// 避免「文件下下来了但内容是坏的」这种只有校验长度才发现不了的问题。
var (
	dlTestOnce sync.Once
	dlTestBuf  []byte
)

const dlTestSize = 24 << 20

func dlTestPayload() []byte {
	dlTestOnce.Do(func() {
		dlTestBuf = make([]byte, dlTestSize)
		for i := range dlTestBuf {
			dlTestBuf[i] = byte((i * 31) >> 3)
		}
	})
	return dlTestBuf
}

// verifyDlTestFile 逐字节核对下载结果，返回不一致的偏移位置（-1 表示完全一致）
func verifyDlTestFile(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return -1, err
	}
	defer f.Close()
	want := dlTestPayload()
	buf := make([]byte, 1<<20)
	var off int
	for {
		n, rerr := f.Read(buf)
		for i := 0; i < n; i++ {
			if off+i >= len(want) {
				return off + i, nil
			}
			if buf[i] != want[off+i] {
				return off + i, nil
			}
		}
		off += n
		if rerr != nil {
			break
		}
	}
	if off != len(want) {
		return off, nil
	}
	return -1, nil
}

// domProbeJS 在页面内执行，把关键结构的实测信息回报给宿主。
const domProbeJS = `(function () {
  var out = { times: [], inputs: [], agoNodes: [], shadowHosts: [] };

  var rt = document.querySelectorAll("relative-time");
  for (var i = 0; i < Math.min(rt.length, 5); i++) {
    var e = rt[i];
    out.times.push({
      text: (e.textContent || "").trim(),
      shadow: !!e.shadowRoot,
      parent: e.parentNode ? e.parentNode.tagName : null
    });
  }

  var inputs = document.querySelectorAll("input[placeholder]");
  for (var j = 0; j < Math.min(inputs.length, 6); j++) {
    out.inputs.push({ ph: inputs[j].getAttribute("placeholder"), cls: String(inputs[j].className || "").slice(0, 40) });
  }

  var w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT, null, false);
  var n, c = 0;
  while ((n = w.nextNode())) {
    var v = (n.nodeValue || "").trim();
    if (/ago$/.test(v) && c < 5) {
      out.agoNodes.push({
        value: v,
        parent: n.parentNode ? n.parentNode.tagName : null,
        inShadow: !!(n.parentNode && n.parentNode.getRootNode && n.parentNode.getRootNode().host)
      });
      c++;
    }
  }

  var all = document.querySelectorAll("*");
  for (var k = 0; k < all.length && out.shadowHosts.length < 5; k++) {
    if (all[k].shadowRoot) out.shadowHosts.push(all[k].tagName);
  }

  if (window.pocReport) {
    window.pocReport(JSON.stringify({ type: "domprobe", data: out }));
  }
  return "probe-done";
})()`

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	dir := filepath.Dir(exe)
	outDir := dir
	dlDir := filepath.Join(dir, "downloads")
	_ = os.MkdirAll(outDir, 0o755)
	_ = os.MkdirAll(dlDir, 0o755)
	downloadsDir = dlDir

	if f, e := os.Create(filepath.Join(outDir, "run.log")); e == nil {
		log.SetOutput(f)
		defer f.Close()
	}

	note("exe 路径 %s，大小由编译产物决定", exe)
	note("GitHub 一体客户端 v%s", appVersion)

	baseURL, err := startServer()
	if err != nil {
		note("本地服务启动失败: %v", err)
		return
	}
	note("本地服务已启动 %s（页面与脚本均来自 exe 内嵌资源）", baseURL)

	// 加速层：在创建 WebView2 之前必须把代理参数注入环境变量，
	// 因为它只在创建浏览器环境那一刻被读取，创建之后再设无效。
	if err := loadRoutes(routesJSON); err != nil {
		note("路由表解析失败: %v", err)
		return
	}
	proxyAddr, err := startProxy()
	if err != nil {
		note("代理启动失败: %v", err)
		return
	}
	nExact, nSuffix := routeCounts()
	note("代理已启动 %s（共 %d 个精确覆写域 + %d 条后缀规则）", proxyAddr, nExact, nSuffix)

	// 出口预检只用于排序，异步跑：窗口该多快就多快开，预检结果回来后
	// 后续连接的候选顺序会自然变好。
	//
	// 顺序很重要：先向 DoH 补池（约 100ms~4s），再预检。反过来的话，
	// 预检的是那张即将过期的静态表，新出口还要等下一次预检才被认识。
	go func() {
		refreshRoutesViaDoH("启动")
		warmUpExits()
	}()

	// 竞速验收：走本进程代理连续取 N 次登录页，统计真实成功率。
	// POC_RACETEST=次数；再加 POC_RACETEST_ONLY=1 则只跑验收、不开窗口。
	if v := os.Getenv("POC_RACETEST"); v != "" {
		n := 5
		if k, e := strconv.Atoi(v); e == nil && k > 0 {
			n = k
		}
		raceTest(proxyAddr, n)
		if os.Getenv("POC_RACETEST_ONLY") != "" {
			note("仅验收模式，进程退出")
			return
		}
	}

	// 本机 WebView2 运行时（155.0.4283.62）的二进制里没有 WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS
	// 这个字符串，环境变量方式不生效；改走官方 ICoreWebView2EnvironmentOptions（见 third_party 补丁）。
	//
	// 旁路清单：Edge 自己的遥测/防护域名（config.edge.skype.com、*.smartscreen.microsoft.com）
	// 与 GitHub 无关，让它们直连即可。走代理不仅多一跳，还会在出口账本里留下无意义的记录，
	// 更关键的是它们一旦被竞速拖慢，会连带影响窗口启动速度。
	bypass := "127.0.0.1;localhost;*.skype.com;*.smartscreen.microsoft.com;*.bing.com"
	browserArgs := "--proxy-server=http://" + proxyAddr + " --proxy-bypass-list=" + bypass
	note("浏览器附加参数（经环境选项接口传入）: %s", browserArgs)

	// 默认打开真实的 GitHub 首页，窗口常驻到用户自己关闭。
	// 内嵌自检页只在显式指定时使用（POC_SELFTEST=1），它跑完下载验证会回报结果，
	// 配合 POC_AUTOEXIT 才会自动收尾——否则双击后一秒内窗口就会自己关掉，
	// 表现为「打不开、闪退」。
	selfTest := os.Getenv("POC_SELFTEST") != ""
	autoExit := os.Getenv("POC_AUTOEXIT") != ""

	targetURL := "https://github.com"
	if selfTest {
		targetURL = baseURL + "/test.html"
	}
	if v := os.Getenv("POC_TARGET"); v != "" {
		// local = 内嵌的导航自测首页（离线可复现，不依赖网络）
		if v == "local" {
			v = baseURL + "/nav-a.html"
		} else if v == "rel" {
			// 本机假发行版页：离线验证下载面板与点击接管
			v = baseURL + "/rel.html"
		}
		targetURL = v
		selfTest = strings.HasPrefix(v, baseURL)
	}
	externalTarget := !strings.HasPrefix(targetURL, baseURL)
	note("导航目标 %s（外部站点=%v，自检模式=%v，自动退出=%v）", targetURL, externalTarget, selfTest, autoExit)

	// 词典必须先注册：它在文档创建时把全量词库写入 window.__GH_DICT，
	// 翻译脚本随后读取；两者顺序颠倒会退回演示词表。
	dictJS, err := embedded.ReadFile("www/dict.js")
	if err != nil {
		note("读取内嵌词典失败: %v", err)
		return
	}
	regexJS, err := embedded.ReadFile("www/regex.js")
	if err != nil {
		note("读取内嵌正则规则失败: %v", err)
		return
	}
	translator, err := embedded.ReadFile("www/translator.js")
	if err != nil {
		note("读取内嵌翻译脚本失败: %v", err)
		return
	}
	verify, err := embedded.ReadFile("www/verify.js")
	if err != nil {
		note("读取内嵌壳层脚本失败: %v", err)
		return
	}
	chromeBar, err := embedded.ReadFile("www/chrome.js")
	if err != nil {
		note("读取内嵌导航条脚本失败: %v", err)
		return
	}
	releaseJS, err := embedded.ReadFile("www/release.js")
	if err != nil {
		note("读取内嵌下载面板脚本失败: %v", err)
		return
	}

	// 浏览器数据目录（历史记录、Cookie、缓存都在这里）。
	// 目录名必须与程序名一致，不要沿用开发阶段的临时命名：
	// 换了名字就等于换了一个全新的 profile，老版本留下的记录不会被继承。
	dataPath := filepath.Join(os.Getenv("LOCALAPPDATA"), "GitHubOneClient", "userdata")
	// POC_PROFILE 指定独立的浏览器配置目录，换新目录即等于清空磁盘缓存，
	// 用来确认页面确实是从网络取回、而不是命中上一轮的缓存。
	if v := os.Getenv("POC_PROFILE"); v != "" {
		dataPath = filepath.Join(os.Getenv("LOCALAPPDATA"), "GitHubOneClient", "userdata-"+v)
	}
	_ = os.MkdirAll(dataPath, 0o755)

	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:                      true,
		DataPath:                   dataPath,
		AutoFocus:                  true,
		AdditionalBrowserArguments: browserArgs,
		WindowOptions: webview2.WindowOptions{
			Title:  "GitHub 一体客户端 " + appVersion,
			Width:  1180,
			Height: 820,
			Center: true,
		},
	})
	if w == nil {
		note("WebView2 初始化失败：系统未安装 WebView2 运行时")
		return
	}
	defer w.Destroy()
	note("WebView2 窗口已创建")

	hold := 0
	if v := os.Getenv("POC_HOLD"); v != "" {
		_, _ = fmt.Sscanf(v, "%d", &hold)
	}

	finish := func() {
		finishOnce.Do(func() {
			agg, lines := proxyStatsSnapshot()
			for _, l := range lines {
				note("代理统计 %s", l)
			}
			// 出口账本：哪个 IP 被判死、判了几次、为什么，直接摊在日志里
			for _, l := range healthLines() {
				note("出口账本 %s", l)
			}
			mu.Lock()
			payload := map[string]interface{}{
				"generatedAt": time.Now().Format("2006-01-02 15:04:05"),
				"exe":         exe,
				"notes":       notes,
				"translate":   reports["translate"],
				"domprobe":    reports["domprobe"],
				"download":    reports["download"],
				"proxy":       agg,
				"target":      targetURL,
			}
			b, _ := json.MarshalIndent(payload, "", "  ")
			mu.Unlock()
			p := filepath.Join(outDir, "webview2-report.json")
			_ = os.WriteFile(p, b, 0o644)
			note("验证报告已写入 %s", p)
			// Terminate 内部是 PostQuitMessage(0)，只对调用线程的消息队列生效，
			// 必须 Dispatch 回 UI 线程调用，否则退出消息投错线程、窗口不关。
			go func() {
				if os.Getenv("POC_SHOT") != "" {
					time.Sleep(600 * time.Millisecond)
					shotPath := filepath.Join(outDir, "shot-2-native-window.png")
					if err := captureWindow(uintptr(w.Window()), shotPath); err != nil {
						note("窗口自截失败: %v", err)
					} else if st, e := os.Stat(shotPath); e == nil {
						note("窗口自截已保存 %s，%d 字节", shotPath, st.Size())
					}
				}
				// 只有自检/自动化场景才关窗。正常双击运行时窗口必须常驻，
				// 否则页面刚渲染完就自己关掉，用户看到的就是「闪退」。
				if !autoExit {
					note("非自动退出模式，窗口保持打开，关闭窗口即结束进程")
					return
				}
				if hold > 0 {
					note("POC_HOLD=%d，保持窗口 %d 秒供人工查看", hold, hold)
					time.Sleep(time.Duration(hold) * time.Second)
				}
				w.Dispatch(func() { w.Terminate() })
				time.Sleep(3 * time.Second)
				note("兜底退出：Dispatch 后 3 秒窗口仍未关闭")
				os.Exit(0)
			}()
		})
	}

	_ = w.Bind("pocReport", func(payload string) string {
		var msg struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(payload), &msg); err != nil {
			note("回报解析失败: %v", err)
			return "ERROR"
		}
		mu.Lock()
		reports[msg.Type] = msg.Data
		count := len(reports)
		mu.Unlock()
		note("收到页面回报 type=%s，累计 %d 类", msg.Type, count)
		// 探针/调试类回报直接写进日志，因为常驻模式不会走 finish()，
		// 报告文件那一套在双击运行时根本不生成
		if msg.Type == "debug" {
			note("探针结果 %s", string(msg.Data))
		}
		if msg.Type == "download" && autoExit {
			finish()
		}
		return "ok"
	})

	_ = w.Bind("pocSave", func(payload string) string {
		var req saveRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return "ERROR 解析失败: " + err.Error()
		}
		data, err := base64.StdEncoding.DecodeString(req.B64)
		if err != nil {
			return "ERROR base64 解码失败: " + err.Error()
		}
		target := filepath.Join(dlDir, filepath.Base(req.Name))
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return "ERROR 写盘失败: " + err.Error()
		}
		note("宿主写盘 %s，%d 字节", target, len(data))
		return fmt.Sprintf("OK %s %d", target, len(data))
	})

	// 导航条桥：页面里的「后退/前进/刷新/首页」都走这里，由宿主调 WebView2
	// 自身的导航历史（页面内 history.back() 在 Turbo 导航下不可靠）。
	// op="state" 只回报状态，供按钮置灰；返回值统一为 "<可后退>,<可前进>"。
	_ = w.Bind("pocNav", func(op string) string {
		state := func() string {
			b, f := byte(0), byte(0)
			if w.CanGoBack() {
				b = 1
			}
			if w.CanGoForward() {
				f = 1
			}
			return string([]byte{'0' + b, ',', '0' + f})
		}
		switch op {
		case "back":
			if w.CanGoBack() {
				w.GoBack()
			}
		case "forward":
			if w.CanGoForward() {
				w.GoForward()
			}
		case "reload":
			w.Reload()
		case "home":
			w.Navigate("https://github.com")
		case "state":
			return state()
		default:
			note("导航条收到未知操作 %s", op)
			return state()
		}
		note("导航条操作 %s", op)
		return state()
	})

	// 下载桥：页面只报 URL 和文件名，字节由宿主自己拉（见 download.go）。
	// 这样分段并发、按段竞速换 IP、长度校验都留在 Go 侧，页面只管显示进度。
	_ = w.Bind("pocDl", func(cmd string) string { return dlHandle(cmd) })

	w.Init(string(dictJS))
	w.Init(string(regexJS))
	w.Init(string(translator))
	w.Init(string(verify))
	w.Init(string(chromeBar))
	w.Init(string(releaseJS))
	note("已注册注入脚本：词典 %d 字符 + 正则 %d 字符 + 翻译 %d 字符 + 壳层 %d 字符 + 导航条 %d 字符 + 下载面板 %d 字符",
		len(dictJS), len(regexJS), len(translator), len(verify), len(chromeBar), len(releaseJS))

	// 外部站点先过一道本机启动页（boot.html）：远端首屏要等隧道谈完，
	// 实测 1~6 秒，偶尔更久；这期间窗口里什么都没有，用户看到的就是「白板」。
	// 启动页本机直出、几十毫秒就渲染出来，连上了再跳远端；连不上就原地给
	// 重试按钮——把「一块白板」换成「一句人话 + 一个按钮」。
	navURL := targetURL
	if externalTarget && os.Getenv("POC_NOBOOT") == "" {
		navURL = baseURL + "/boot.html?u=" + url.QueryEscape(targetURL)
	}

	w.Navigate(navURL)
	note("已导航到 %s", navURL)

	// 观察窗与看门狗只在自动退出模式下启用。正常双击运行时不能有任何
	// 「到点自己关窗」的定时器，否则用户会看到窗口莫名消失。
	if autoExit {
		if externalTarget {
			go func() {
				// DOM 探针：定位「相对时间 / 占位符」这类漏译词究竟处在什么结构里
				// （是否 Shadow DOM、是否自定义元素、父链是什么），避免靠猜。
				if os.Getenv("POC_DOMPROBE") != "" {
					time.Sleep(6 * time.Second)
					w.Dispatch(func() { w.Eval(domProbeJS) })
					note("已注入 DOM 探针，等待页面回报")
				}
				time.Sleep(time.Duration(watchSecs()) * time.Second)
				note("外部站点观察窗结束，收尾")
				finish()
			}()
		}

		go func() {
			time.Sleep(35 * time.Second)
			note("看门狗触发：35 秒未完成，强制收尾")
			finish()
		}()
	} else if os.Getenv("POC_SHOT") != "" {
		// 常驻模式下也允许延后自截一次，用于人工核对画面，不改变窗口生命周期。
		go func() {
			time.Sleep(8 * time.Second)
			shotPath := filepath.Join(outDir, "shot-2-native-window.png")
			if err := captureWindow(uintptr(w.Window()), shotPath); err != nil {
				note("窗口自截失败: %v", err)
				return
			}
			if st, e := os.Stat(shotPath); e == nil {
				note("窗口自截已保存 %s，%d 字节", shotPath, st.Size())
			}
		}()
	}

	// POC_NAVTEST：验证页面里的导航条桥接是否真的驱动 WebView2 自己的历史栈
	// （而不是只改了页面 JS 状态）。流程：跳到第二页 → 截图 → 触发后退 → 截图。
	// 取值：空 = 不测；local = 跳到内嵌的 nav-b.html（离线可复现）；
	//       其他 = 当作目标 URL。
	if navTarget := os.Getenv("POC_NAVTEST"); navTarget != "" {
		if navTarget == "local" {
			navTarget = baseURL + "/nav-b.html"
		}
		go func() {
			time.Sleep(8 * time.Second)
			note("导航测试：跳转到第二页 %s", navTarget)
			w.Dispatch(func() { w.Navigate(navTarget) })
			time.Sleep(5 * time.Second)
			before := filepath.Join(outDir, "shot-4-navtest-before.png")
			if err := captureWindow(uintptr(w.Window()), before); err != nil {
				note("导航测试截图失败: %v", err)
			} else {
				note("导航测试：第二页已截图 %s", before)
			}
			note("导航测试：经导航条桥接触发后退")
			w.Dispatch(func() { w.Eval("window.pocNav && window.pocNav('back')") })
			time.Sleep(4 * time.Second)
			navShot := filepath.Join(outDir, "shot-3-navtest.png")
			if err := captureWindow(uintptr(w.Window()), navShot); err != nil {
				note("导航测试截图失败: %v", err)
			} else if st, e := os.Stat(navShot); e == nil {
				note("导航测试截图已保存 %s，%d 字节", navShot, st.Size())
			}
		}()
	}

	// POC_DLTEST：不经过界面直接验证下载引擎。
	// 取值 local = 下载内嵌的 24MB 确定性素材并逐字节核对；
	// 其他 = 当作 URL 下载（用来测真实的 GitHub 资产链路）。
	if dlTarget := os.Getenv("POC_DLTEST"); dlTarget != "" {
		go func() {
			time.Sleep(2 * time.Second)
			if dlTarget == "local" {
				dlTarget = baseURL + "/dl-test.bin"
			}
			t, err := startDownload(dlTarget, "", dlDirPath())
			if err != nil {
				note("下载自测：启动失败 %v", err)
				return
			}
			note("下载自测：已启动 id=%s url=%s", t.ID, dlTarget)
			for i := 0; i < 180; i++ {
				time.Sleep(time.Second)
				s := t.snapshot()
				st, _ := s["status"].(string)
				if i%3 == 0 && st == "downloading" {
					note("下载自测：进度 %v/%v 字节，%v B/s，%v 段",
						s["received"], s["total"], s["speed"], s["segs"])
				}
				if st == "done" || st == "error" || st == "canceled" {
					note("下载自测：结束 status=%s 收到=%v 总长=%v 出口=%v 段=%v 错误=%v",
						st, s["received"], s["total"], s["routes"], s["segs"], s["err"])
					if st == "done" && dlTarget == baseURL+"/dl-test.bin" {
						bad, verr := verifyDlTestFile(t.Path)
						if verr != nil {
							note("下载自测：校验读文件失败 %v", verr)
						} else if bad >= 0 {
							note("下载自测：内容校验失败，首个不一致偏移 %d", bad)
						} else {
							note("下载自测：内容逐字节一致，共 %d 字节", dlTestSize)
						}
					}
					return
				}
			}
			note("下载自测：180 秒未结束，放弃等待")
		}()
	}

	// POC_EVAL：把一段 JS 在页面里执行一次，用于探查注入脚本的运行状态
	// （比如面板为什么没出现）。脚本内部可调 window.pocReport 把结果写进 run.log。
	if js := os.Getenv("POC_EVAL"); js != "" {
		go func() {
			// 5 秒执行，早于 POC_SHOT 的 8 秒自截，这样截图能拍到脚本执行后的画面
			time.Sleep(5 * time.Second)
			w.Dispatch(func() { w.Eval(js) })
			note("已执行 POC_EVAL 探针脚本")
		}()
	}

	w.Run()
	note("窗口已关闭，进程退出")
}
