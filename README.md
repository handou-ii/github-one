# GitHub 一体客户端（GitHubOne）

把「访问加速 + 界面中文化 + 发行版下载」合到一个单文件 Windows 程序里。双击即用，不装扩展、不改 hosts、不要管理员权限。

当前版本：**1.0.1**

---

## 它做什么

| 能力 | 说明 |
| --- | --- |
| 加速访问 | 不走 DNS、不做 MITM，在 TCP 层把 `github.com` 等域名指到可用出口，失败时换出口重放 |
| 界面中文化 | 注入式翻译，词典与规则在文档创建时即生效，不依赖扩展或代理服务器 |
| 发行版下载 | 页面里的 Release 附件由宿主直接拉取并写盘，支持分段并发、按段换出口 |
| 原生外壳 | 基于系统 WebView2，窗口自带后退 / 前进 / 刷新 / 首页，无需浏览器地址栏 |

单 exe 约 7.9 MB，页面、脚本、词典全部内嵌，不落盘解压。

---

## 工作原理

### 1. 不用 DNS，直接换出口

浏览器走 HTTP 代理时不会自己解析域名，`CONNECT github.com:443` 直接交给本地代理。代理按内置路由表连到指定 IP，**保留原始 SNI、TLS 端到端**——所以不需要生成根证书、不需要改 hosts、不需要管理员权限。

### 2. 阻断是按连接随机的，所以判据必须严

实测同一时刻对同一批 IP 逐个直连，有的 TCP 超时、有的被 RST、有的正常。这带来两个反直觉的结论：

- 「探测一次、记住结论」在原理上不成立——探测通过不代表下一次能过；
- 探针失败就剔除候选是**有害**的——本来五个里还有一个能用，剔除后变成零个。

因此出口预检**只用于排序，永不用于否决**。真正的解法在连接层：隧道在「上游还没回过任何字节」时断掉，就在另一条出口上重建并**重放**客户端已发出的字节。对 HTTPS 来说那一段是 TLS ClientHello，端到端加密且无状态，换出口重放等价于客户端自己重连，浏览器毫无察觉。

判断「这条出口真的能用」的证据是**读满一条完整的 TLS 记录**（5 字节记录头 + 声明长度的正文），而不是「收到 1 个字节」。只认首字节会把两类半死出口误判成功：

- 只吐 2 字节就干净关闭的；
- 吐一条完整 ServerHello 就被丢掉的（这类多半是浏览器的预连接，会被当成成功写进账本）。

另外，`Alert` 记录（0x15）不是「通」，是「服务器拒绝握手」，必须换出口重抽。

### 3. 中文化

文档创建时注入词典、正则规则与翻译脚本，`MutationObserver` 兜住动态节点，因此站内 Turbo 导航后依然保持中文。词典来自 `maboloshi/github-chinese`，见 [CREDITS.md](CREDITS.md)。

### 4. 下载

页面只报 URL 和文件名，字节由宿主拉取。分段并发、按段竞速换出口、长度校验都留在 Go 侧，页面只负责显示进度。

### 5. 启动闸门页

远端首屏要等隧道协商完（实测 1~6 秒，偶尔更久）。这段时间窗口里什么都没有，用户看到的就是一块白板。所以程序先打开一张本机页面（几十毫秒渲染），700 ms 后跳转目标站点——Chromium 在新文档到达前会一直显示当前页，等待期看的就不再是空白。20 秒仍未跳过去，才提示超时并给重试按钮。

---

## 使用

1. 双击 `GitHubOneClient.exe`。
2. 首次打开会看到「正在打开 GitHub…」的卡片，通常 1~6 秒进入首页。
3. 窗口左下角浮层是后退 / 前进 / 刷新 / 首页。

**环境要求**：Windows 10 1809 及以上，且已安装 WebView2 运行时（Windows 11 自带；Windows 10 若缺失，安装微软的 Evergreen 运行时即可）。

---

## 自行构建

需要 Go 1.22 及以上。

```bash
cd goapp
go build -trimpath -ldflags "-s -w -H windowsgui" -o ../out/GitHubOneClient.exe .
```

`goapp/go.mod` 里有一条 `replace`，把 `github.com/jchv/go-webview2` 指向 `third_party/go-webview2`——那是一份本地补丁副本，补齐了上游缺失的 `ICoreWebView2EnvironmentOptions`，让 `--proxy-server` 能通过官方环境选项接口送进浏览器进程。构建时不要删掉它。

### 调试开关

| 环境变量 | 作用 |
| --- | --- |
| `POC_PROFILE=名字` | 使用独立的浏览器配置目录（等于换一份干净的缓存） |
| `POC_TARGET=URL` | 指定启动目标，`local` / `rel` 为内嵌离线页 |
| `POC_WATCH=秒` | 自测观察窗长度，默认 14 |
| `POC_AUTOEXIT=1` | 观察窗结束后自动退出 |
| `POC_SHOT=1` | 收尾时截一张窗口图到 `out/` |
| `POC_RACETEST=n` | 跑 n 次连接层竞速验收 |
| `POC_NOBOOT=1` | 跳过启动闸门页，直接导航目标站 |

---

## 已知限制

- **注册可能被挡**：`github.com/signup` 由 DataDome 保护，无论直连还是走代理都可能返回 403 挑战页。这是 GitHub 侧按客户端信誉判定，与网络无关。要注册请先用普通浏览器完成。
- **登录有次数限制**：连续失败后 GitHub 会提示「There have been several failed attempts to sign in from this account or IP address」。判定依据是账号与**出口公网 IP**，换目标 IP 无效；换网络（例如手机热点）或等待一段时间才行。
- **阻断时段性**：个别时段整段出口都不可用，此时任何重放都救不回来，程序会给出错误页或超时提示。
- **仅 Windows**：依赖 WebView2 运行时。
- **未做**：私有仓库认证、断点续传、多镜像前缀测速、`git clone` 加速。

---

## 浏览器数据放在哪

程序本身是无状态的，历史记录、Cookie、登录状态、页面缓存都存在这里：

```
%LOCALAPPDATA%\GitHubOneClient\userdata
```

所以**重新下载 exe 不会带走历史记录**——exe 换了，数据目录没换，看到的还是上一次留下的记录。

想恢复成全新环境，退出程序后删掉整个 `%LOCALAPPDATA%\GitHubOneClient` 目录即可，下次启动会自动重建。

> 1.0.1 起数据目录名从 `PocWebView2` 改为 `GitHubOneClient`，与程序名一致。
> 若你运行过 1.0，旧的 `%LOCALAPPDATA%\PocWebView2` 已不再被读取，可以直接删除。


---

## 目录结构

```
goapp/                 主程序（Go）
  main.go              窗口、导航、注入、启动闸门
  proxy.go             TCP 层出口覆写与连接层重放
  download.go          发行版下载（分段并发、按段换出口）
  racetest.go          连接层竞速验收
  routes.json          域名 → 候选出口 IP
  www/                 内嵌页面与脚本（词典、正则、翻译、导航条、启动页）
third_party/
  go-webview2/         webview2 绑定的本地补丁副本（MIT，见其 LICENSE）
dict/                 词典源数据与上游用户脚本
tools/                词典/正则生成脚本
```

---

## 参考与致谢

本项目参考了三个开源项目的思路与实现，详见 [CREDITS.md](CREDITS.md)。其中中文化部分派生自 GPL-3.0 的 `maboloshi/github-chinese`，因此**本项目整体按 GPL-3.0 发布**。

## 许可证

[GNU General Public License v3.0](LICENSE)。
