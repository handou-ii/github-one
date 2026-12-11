module poc-webview2

go 1.22.10

require github.com/jchv/go-webview2 v0.0.0-20260205173254-56598839c808

require (
	github.com/jchv/go-winloader v0.0.0-20250406163304-c1995be93bd1 // indirect
	golang.org/x/sys v0.0.0-20210218145245-beda7e5e158e // indirect
)

// 本地副本：补齐上游缺失的 ICoreWebView2EnvironmentOptions，
// 使 --proxy-server 能通过官方环境选项接口送进浏览器进程。
replace github.com/jchv/go-webview2 => ../third_party/go-webview2
