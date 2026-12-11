/* Release 下载面板：只在 GitHub 的发布页出现。
 *
 * 分工：
 *   页面负责「看得见的部分」—— 解析资产列表、勾选、进度条、速度、剩余时间；
 *   宿主负责「搬字节」—— 分段并发、每段竞速选路、失败重试、长度校验。
 *
 * 为什么不用 fetch + base64 自己下：那是浏览器扩展的唯一出路，我们是原生宿主，
 * 没必要让字节在 JS 字符串里走一遍（体积膨胀 33%，每 256KB 一次 IPC）。
 */
(function () {
  "use strict";

  var isLocal = location.hostname === "127.0.0.1" || location.hostname === "localhost";

  if (!isLocal && !/(^|\.)github\.com$/i.test(location.host)) return;
  if (window.__pocRelease) return;
  window.__pocRelease = true;

  var PANEL_ID = "poc-release-panel";
  var pollTimer = 0;
  var assets = [];
  var tasks = [];
  var open = false;
  var host = null;

  // 注意：这段 CSS 是塞进 shadow root 的，所以容器本身只能用 :host 选中。
  // 早先写成 "#poc-release-panel{position:fixed…}"，而该 id 在 shadow 树里根本不存在，
  // 结果宿主 div 没有任何定位与尺寸，被排到页面最末尾，看起来就是「面板没出现」。
  var CSS =
    ":host{position:fixed;right:16px;bottom:16px;z-index:2147483646;" +
    "width:340px;max-height:min(520px,calc(100vh - 40px));display:flex;flex-direction:column;" +
    "background:rgba(22,24,28,.94);color:#e6edf3;border:1px solid rgba(255,255,255,.16);" +
    "border-radius:12px;box-shadow:0 16px 40px rgba(0,0,0,.42);backdrop-filter:blur(14px);" +
    "-webkit-backdrop-filter:blur(14px);font:12px/1.5 -apple-system,'Segoe UI','Microsoft YaHei',sans-serif;" +
    "overflow:hidden}" +
    // 收起状态只剩一个圆形按钮，外框要跟着隐形，否则会留一个空的黑框
    ":host(.poc-min){width:auto;background:transparent;border-color:transparent;box-shadow:none;" +
    "overflow:visible;backdrop-filter:none;-webkit-backdrop-filter:none}" +
    "*{box-sizing:border-box;margin:0;padding:0}" +
    ".hd{display:flex;align-items:center;gap:8px;padding:9px 11px;" +
    "background:rgba(255,255,255,.06);border-bottom:1px solid rgba(255,255,255,.1);cursor:default}" +
    ".hd .t{font-weight:700;font-size:12.5px}" +
    ".hd .c{margin-left:auto;font-size:11px;color:#8b949e}" +
    ".hd .x{border:0;background:transparent;color:#8b949e;cursor:pointer;font-size:15px;line-height:1;padding:0 2px}" +
    ".hd .x:hover{color:#fff}" +
    ".list{overflow:auto;flex:1;max-height:300px}" +
    ".row{display:flex;align-items:center;gap:8px;padding:7px 11px;cursor:pointer;" +
    "border-bottom:1px solid rgba(255,255,255,.06)}" +
    ".row:hover{background:rgba(255,255,255,.07)}" +
    ".row .nm{flex:1;min-width:0;font-family:ui-monospace,Consolas,monospace;font-size:11.5px;" +
    "overflow-wrap:anywhere;color:#e6edf3}" +
    ".row .sz{font-size:10.5px;color:#8b949e;white-space:nowrap}" +
    ".row .dl{font-size:10.5px;color:#4493f8;white-space:nowrap}" +
    ".empty{padding:14px 11px;color:#8b949e;text-align:center;line-height:1.7}" +
    ".tasks{border-top:1px solid rgba(255,255,255,.1);max-height:190px;overflow:auto}" +
    ".tk{padding:7px 11px;border-bottom:1px solid rgba(255,255,255,.06)}" +
    ".tk .r1{display:flex;align-items:center;gap:6px;font-size:11px;color:#8b949e}" +
    ".tk .r1 .n{flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;color:#c9d1d9}" +
    ".tk .bar{height:5px;border-radius:3px;background:rgba(255,255,255,.12);margin:4px 0 3px;overflow:hidden}" +
    ".tk .bar i{display:block;height:100%;background:#3fb950;transition:width .2s}" +
    ".tk .r2{display:flex;gap:8px;font-size:10.5px;color:#8b949e}" +
    ".tk .r2 .sp{margin-left:auto;color:#3fb950}" +
    ".tk.err .bar i{background:#f85149}" +
    ".tk.err .r2{color:#f85149}" +
    ".ft{padding:7px 11px;font-size:10.5px;color:#8b949e;border-top:1px solid rgba(255,255,255,.1)}" +
    ".fab{width:46px;height:46px;border-radius:999px;border:1px solid rgba(255,255,255,.2);" +
    "background:rgba(28,28,30,.82);color:#e6edf3;cursor:pointer;display:flex;align-items:center;justify-content:center;" +
    "box-shadow:0 8px 22px rgba(0,0,0,.36);backdrop-filter:blur(12px);position:relative;margin-left:auto}" +
    ".fab:hover{background:rgba(48,48,52,.92)}" +
    ".fab svg{width:20px;height:20px}" +
    ".fab .n{position:absolute;right:-4px;top:-5px;background:#3fb950;color:#08240f;" +
    "font-size:10px;font-weight:800;min-width:17px;height:17px;border-radius:999px;display:flex;" +
    "align-items:center;justify-content:center;padding:0 4px}";

  function fmtSize(n) {
    if (!n || n < 0) return "—";
    var u = ["B", "KB", "MB", "GB", "TB"], i = 0, v = n;
    while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
    return (v >= 100 || i === 0 ? Math.round(v) : v.toFixed(1)) + " " + u[i];
  }

  function fmtSpeed(bps) {
    if (!bps || bps < 0) return "";
    return fmtSize(bps) + "/s";
  }

  function fmtEta(sec) {
    if (!sec || sec < 0 || !isFinite(sec)) return "";
    sec = Math.round(sec);
    if (sec < 60) return sec + " 秒";
    if (sec < 3600) return Math.floor(sec / 60) + " 分 " + (sec % 60) + " 秒";
    return Math.floor(sec / 3600) + " 时 " + Math.floor((sec % 3600) / 60) + " 分";
  }

  function esc(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, function (c) {
      return { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c];
    });
  }

  // 只认 /owner/repo/releases、/releases/tag/xxx、/releases/latest，
  // 具体文件的 /releases/download/... 页不挂面板（那是直接下载地址）
  function onReleasePage() {
    var p = location.pathname;
    // 本机回归页：结构与真实发行版页一致，用来离线验证面板
    if (isLocal) return /^\/rel\.html$/.test(p);
    if (/\/releases\/download\//.test(p)) return false;
    return /^\/[^/]+\/[^/]+\/releases(\/(tag|latest|expanded_assets)\/?.*)?\/?$/.test(p);
  }

  // 体积文本只认「整段就是一个体积」的节点，避免把 sha256 摘要当成大小
  var SIZE_ONLY = /^[\d.]+\s*(?:TB|GB|MB|KB|B)$/i;
  function sizeOf(box) {
    if (!box) return 0;
    var els = box.querySelectorAll("span,div,td");
    for (var i = 0; i < els.length; i++) {
      var el = els[i];
      if (el.children && el.children.length) continue;
      var t = (el.textContent || "").trim();
      if (t && t.length <= 16 && SIZE_ONLY.test(t)) return parseSize(t);
    }
    var m = (box.textContent || "").match(/([\d.]+\s*(?:TB|GB|MB|KB|B))(?![\w])/gi);
    return m && m.length ? parseSize(m[m.length - 1]) : 0;
  }

  function parseSize(t) {
    var m = String(t).trim().match(/^([\d.]+)\s*(TB|GB|MB|KB|B)$/i);
    if (!m) return 0;
    var mul = { B: 1, KB: 1024, MB: 1048576, GB: 1073741824, TB: 1099511627776 };
    return Math.round(parseFloat(m[1]) * mul[m[2].toUpperCase()]);
  }

  function collect() {
    var seen = {}, out = [];
    var links = document.querySelectorAll('a[href*="/releases/download/"]');
    for (var i = 0; i < links.length; i++) {
      var a = links[i];
      var href = a.getAttribute("href") || "";
      if (!href) continue;
      var abs = href.indexOf("http") === 0 ? href : location.origin + href;
      var name = "";
      try { name = decodeURIComponent(abs.split("/").pop().split("?")[0]); } catch (e) { name = abs.split("/").pop(); }
      if (!name || seen[name]) continue;
      seen[name] = 1;
      var box = a.closest("div.Box-row") || a.closest("li") || a.parentElement;
      out.push({ name: name, url: abs, size: sizeOf(box) });
    }
    return out;
  }

  function dlCmd(obj) {
    return new Promise(function (resolve) {
      try {
        if (!window.pocDl) return resolve("");
        var p = window.pocDl(JSON.stringify(obj));
        if (p && typeof p.then === "function") p.then(function (v) { resolve(v); }, function () { resolve(""); });
        else resolve("");
      } catch (e) { resolve(""); }
    });
  }

  function activeCount() {
    return tasks.filter(function (t) {
      return t.status === "downloading" || t.status === "probing";
    }).length;
  }

  function render() {
    if (!host) return;
    host.classList.toggle("poc-min", !open);
    var root = host.shadowRoot;
    var app = root.getElementById("app");
    if (!app) return;

    if (!open) {
      app.innerHTML =
        '<button class="fab" id="fab" title="Release 下载">' +
        '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">' +
        '<path d="M12 3v11"/><path d="M7.5 10.5 12 15l4.5-4.5"/><path d="M4 19h16"/></svg>' +
        (activeCount() ? '<span class="n">' + activeCount() + "</span>" : "") +
        "</button>";
      var fab = app.querySelector("#fab");
      if (fab) fab.addEventListener("click", function () { open = true; render(); startPoll(); });
      return;
    }

    var rows = assets.length
      ? assets.map(function (a, i) {
          return '<div class="row" data-i="' + i + '" title="' + esc(a.url) + '">' +
            '<span class="nm">' + esc(a.name) + "</span>" +
            '<span class="sz">' + (a.size ? fmtSize(a.size) : "—") + "</span>" +
            '<span class="dl">下载</span></div>';
        }).join("")
      : '<div class="empty">这个版本没有找到可下载的文件<br><span style="font-size:10.5px">（点下面刷新重试）</span></div>';

    var taskHtml = "";
    if (tasks.length) {
      taskHtml = '<div class="tasks">' + tasks.map(function (t) {
        var total = t.total || 0;
        var pct = total > 0 ? Math.min(100, Math.round(t.received / total * 100)) : 0;
        var meta = "";
        if (t.status === "probing") meta = "探测中…";
        else if (t.status === "done") meta = "已完成 " + fmtSize(total);
        else if (t.status === "error") meta = t.err || "失败";
        else if (t.status === "canceled") meta = "已取消";
        else {
          meta = pct + "% · " + fmtSize(t.received) + (total ? " / " + fmtSize(total) : "");
          if (t.speed) meta += " · 剩 " + fmtEta((total - t.received) / t.speed);
        }
        return '<div class="tk' + (t.status === "error" ? " err" : "") + '">' +
          '<div class="r1"><span class="n">' + esc(t.name) + "</span>" +
          (t.status === "downloading" && t.segs > 1 ? "<span>" + t.segs + " 段</span>" : "") +
          "</div>" +
          '<div class="bar"><i style="width:' + pct + '%"></i></div>' +
          '<div class="r2"><span>' + esc(meta) + "</span>" +
          (t.speed && t.status === "downloading" ? '<span class="sp">' + fmtSpeed(t.speed) + "</span>" : "") +
          "</div></div>";
      }).join("") + "</div>";
    }

    app.innerHTML =
      '<div class="hd"><span class="t">Release 下载</span>' +
      '<span class="c">' + assets.length + " 个文件</span>" +
      '<button class="x" id="close" title="收起">×</button></div>' +
      '<div class="list">' + rows + "</div>" +
      taskHtml +
      '<div class="ft">保存到 exe 同目录的 downloads\\</div>';

    var close = app.querySelector("#close");
    if (close) close.addEventListener("click", function () { open = false; render(); stopPoll(); });

    app.querySelectorAll(".row").forEach(function (el) {
      el.addEventListener("click", function () {
        var a = assets[parseInt(el.getAttribute("data-i"), 10)];
        if (!a) return;
        el.querySelector(".dl").textContent = "加入中…";
        dlCmd({ op: "start", url: a.url, name: a.name }).then(function (res) {
          var r = {};
          try { r = JSON.parse(res || "{}"); } catch (e) {}
          el.querySelector(".dl").textContent = r.error ? "失败" : "已开始";
          if (r.error) el.title = r.error;
          startPoll();
          refreshTasks();
        });
      });
    });
  }

  function refreshTasks() {
    dlCmd({ op: "list" }).then(function (res) {
      var arr = [];
      try { arr = JSON.parse(res || "[]"); } catch (e) { arr = []; }
      if (!Array.isArray(arr)) arr = [];
      tasks = arr;
      if (host) render();
      if (open && activeCount() === 0 && tasks.length) {
        // 全部收尾后放慢轮询，避免空转
        stopPoll();
      }
    });
  }

  function startPoll() {
    if (pollTimer) return;
    pollTimer = setInterval(refreshTasks, 800);
    refreshTasks();
  }

  function stopPoll() {
    if (pollTimer) { clearInterval(pollTimer); pollTimer = 0; }
  }

  function mount() {
    if (!onReleasePage()) {
      if (host) host.style.display = "none";
      stopPoll();
      return;
    }
    assets = collect();
    if (host && document.documentElement.contains(host)) {
      host.style.display = "";
      render();
      return;
    }
    host = document.createElement("div");
    host.id = PANEL_ID;
    host.setAttribute("data-poc-skip", "1"); // 翻译脚本跳过整棵子树
    var sh = host.attachShadow({ mode: "open" });
    sh.innerHTML = "<style>" + CSS + '</style><div id="app"></div>';
    document.documentElement.appendChild(host);
    open = assets.length > 0; // 有可下的文件就直接展开，省一次点击
    render();
    if (open) startPoll();
    // GitHub 的资产清单是异步注入的（progressive load），首屏往往还看不到链接。
    // 这里补几轮扫描：先从 0 条变成有，再在新的条目出现时同步进来。
    watchAssets();
  }

  var watchTimer = 0;
  function watchAssets() {
    if (watchTimer) return;
    var n = 0;
    watchTimer = setInterval(function () {
      n++;
      var cur = collect();
      var changed = cur.length !== assets.length;
      if (changed) {
        assets = cur;
        if (assets.length && !open) open = true;
        render();
        if (assets.length) startPoll();
      }
      if (n >= 20) { clearInterval(watchTimer); watchTimer = 0; }
    }, 700);
  }

  // 直接点页面上的资产链接时接管：不让 WebView2 走原生下载（那条路拿不到字节、没法加速）
  document.addEventListener("click", function (e) {
    if (e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    if (e.defaultPrevented) return;
    var a = e.target && e.target.closest && e.target.closest('a[href*="/releases/download/"]');
    if (!a || !a.href) return;
    e.preventDefault();
    e.stopPropagation();
    open = true;
    if (!host || !document.documentElement.contains(host)) mount();
    var name = "";
    try { name = decodeURIComponent(a.href.split("/").pop().split("?")[0]); } catch (err) { name = a.href.split("/").pop(); }
    dlCmd({ op: "start", url: a.href, name: name }).then(function () {
      startPoll();
      refreshTasks();
    });
  }, true);

  ["turbo:load", "turbo:render", "pjax:end"].forEach(function (ev) {
    document.addEventListener(ev, function () { setTimeout(mount, 300); });
  });

  // Turbo 站内跳转可能不改 pathname 事件，兜一层路径变化检测
  var lastPath = location.pathname;
  setInterval(function () {
    if (location.pathname !== lastPath) {
      lastPath = location.pathname;
      mount();
    }
  }, 1000);

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", mount, { once: true });
  } else {
    mount();
  }
})();
