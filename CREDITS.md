# 参考与致谢

本项目在设计与实现上参考了以下三个开源项目。除特别说明外，均为**思路与交互上的借鉴**；中文化部分包含直接派生的数据与规则，因此本项目整体按 GPL-3.0 发布。

---

## 1. BeyondDimension/SteamTools

<https://github.com/BeyondDimension/SteamTools>

**参考内容**：加速部分的整体思路——不走 DNS、不接管证书、只在 TCP 层把目标域名指到可用 IP，让 TLS 保持端到端。

本项目**没有复制该仓库的代码**，仅借鉴了上述设计方向；出口选择、连接层重放、出口健康账本等实现均为独立编写。该仓库的许可证以它自己的声明为准，与本项目的 GPL-3.0 不冲突。

---

## 2. maboloshi/github-chinese

<https://github.com/maboloshi/github-chinese>

**参考并直接使用的内容**：

- `dict/zh-dict.json`、`dict/locals.js` —— 中文词典数据；
- `dict/main.user.js` —— 上游用户脚本（v1.9.2）；
- `goapp/www/dict.js`、`goapp/www/regex.js`、`goapp/www/translator.js` —— 由上述数据与规则生成/改编后随程序内嵌，用于在文档创建时逐节点翻译。

该项目的许可证为 **GPL-3.0**。由于本项目分发内嵌了派生于它的词典与规则，**本项目整体同样以 GPL-3.0 发布**，并在此保留原作者署名。词典内容版权归原作者及贡献者所有。

若你是该项目的作者并希望调整署名或分发方式，请通过 issue 联系。

---

## 3. ziyuanhuishequ/release-downloader

<https://github.com/ziyuanhuishequ/release-downloader>

**参考内容**：下载器的交互形态与分段下载思路——在 Release 附件旁给出下载入口、显示进度、由宿主而非浏览器下载 API 落地文件。

直接参照的上游实现还包括 Chrome 扩展 `GitHub-Release-Downloader-Ext`（v1.6.2）。本项目的 `goapp/www/release.js` 与 `goapp/download.go` 在这一思路下重写：页面只上报 URL 与文件名，字节由 Go 侧分段并发拉取、按段竞速换出口、最后校验长度。

上述两处均未整段复制其代码；若上游对本项目的用法有异议，请通过 issue 联系，会立即调整。

---

## 其它依赖

| 依赖 | 用途 | 许可证 |
| --- | --- | --- |
| [jchv/go-webview2](https://github.com/jchv/go-webview2) | WebView2 绑定（本项目使用本地补丁副本，见 `third_party/go-webview2/LICENSE`） | MIT |
| [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) | Windows 系统调用 | BSD-3-Clause |

---

## 免责声明

本项目仅用于改善个人网络环境下的访问体验，不提供任何 GitHub 内容，也不绕过 GitHub 的账号与安全策略（例如注册页的机器人防护、登录失败限流）。请遵守 GitHub 服务条款与所在地法律法规。
