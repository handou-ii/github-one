/* 壳层导航条：给这个没有浏览器界面的原生窗口补上「后退 / 前进 / 刷新 / 首页」。
 *
 * 为什么不在页面里用 history.back()：
 *   GitHub 用 Turbo 做站内导航，一次跳转只 push 一条 history 记录，跨文档时
 *   页面上下文还会整个换掉。真正可靠的是 WebView2 自己的历史栈，所以按钮一律
 *   把操作交给宿主（window.pocNav），宿主再调 ICoreWebView2 的 GoBack/GoForward。
 *
 * 为什么用浮层而不是顶部工具栏：
 *   顶部固定条会把 GitHub 的 header 顶下去，改一次布局就错位一次；浮层不参与
 *   文档流，不会影响页面本身的排版。
 *
 * 需要考虑的生命周期：
 *   - AddScriptToExecuteOnDocumentCreated 在每次文档创建时执行，所以整页加载后
 *     浮层会重建，正常。
 *   - Turbo 站内跳转会替换 body 内容，浮层可能被一起抹掉，因此挂了观察器补回。
 */
(function () {
  "use strict";

  // 自检页（内嵌的 test.html）与启动闸门页（boot.html）不加浮层：
  // 前者避免干扰验证画面，后者本身就是一屏提示，加浮层只会碍事。
  if (/\/test\.html$/.test(location.pathname)) return;
  if (/\/boot\.html$/.test(location.pathname)) return;

  // 把页面内未捕获的异常记下来，供宿主用 POC_EVAL 探针读取。
  // 这类错误不会写进 run.log，没有这个通道就只能靠猜。
  if (!window.__pocErrs) {
    window.__pocErrs = [];
    window.addEventListener("error", function (e) {
      try {
        window.__pocErrs.push(String(e.message) + " @" + String(e.filename || "").split("/").pop() + ":" + e.lineno);
      } catch (err) { /* 记录本身失败就算了 */ }
    }, true);
  }

  if (window.__pocNavBar) return;
  window.__pocNavBar = true;

  var BAR_ID = "poc-nav-bar";

  var CSS =
    "#" + BAR_ID + "{position:fixed;left:14px;bottom:14px;z-index:2147483647;" +
    "display:flex;align-items:center;gap:2px;padding:3px;border-radius:999px;" +
    "background:rgba(28,28,30,.72);border:1px solid rgba(255,255,255,.16);" +
    "box-shadow:0 8px 24px rgba(0,0,0,.28);backdrop-filter:blur(12px);" +
    "-webkit-backdrop-filter:blur(12px);opacity:.72;transition:opacity .16s ease;" +
    "font-family:-apple-system,'Segoe UI',sans-serif;user-select:none}" +
    "#" + BAR_ID + ":hover{opacity:1}" +
    "#" + BAR_ID + " button{width:32px;height:32px;padding:0;margin:0;border:0;" +
    "border-radius:999px;background:transparent;color:#f0f0f2;cursor:pointer;" +
    "display:flex;align-items:center;justify-content:center;line-height:0;" +
    "transition:background .12s ease}" +
    "#" + BAR_ID + " button:hover{background:rgba(255,255,255,.16)}" +
    "#" + BAR_ID + " button:active{background:rgba(255,255,255,.26)}" +
    "#" + BAR_ID + " button[disabled]{opacity:.3;cursor:default;background:transparent}" +
    "#" + BAR_ID + " svg{width:18px;height:18px;display:block}" +
    "#" + BAR_ID + ".poc-spin .poc-reload svg{animation:poc-spin .9s linear infinite}" +
    "@keyframes poc-spin{to{transform:rotate(360deg)}}";

  var ICONS = {
    back: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M15 5l-7 7 7 7"/></svg>',
    forward: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M9 5l7 7-7 7"/></svg>',
    reload: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M20 12a8 8 0 1 1-2.3-5.6"/><path d="M20 4v4h-4"/></svg>',
    home: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M4 11l8-7 8 7"/><path d="M6 10v9h12v-9"/></svg>'
  };

  var HOME = "https://github.com";

  function nav(op) {
    try {
      if (window.pocNav) {
        var p = window.pocNav(op);
        if (p && typeof p.then === "function") return p;
      }
    } catch (e) { /* 宿主未绑定：忽略 */ }
    // 宿主不可用时的退路，至少别让按钮点了没反应
    if (op === "back") history.back();
    else if (op === "forward") history.forward();
    else if (op === "reload") location.reload();
    else if (op === "home") location.href = HOME;
    return null;
  }

  function makeBtn(op, label) {
    var b = document.createElement("button");
    b.type = "button";
    b.className = "poc-" + op;
    b.setAttribute("aria-label", label);
    b.setAttribute("title", label);
    b.innerHTML = ICONS[op];
    b.addEventListener("click", function (ev) {
      ev.preventDefault();
      ev.stopPropagation();
      if (b.disabled) return;
      if (op === "reload") bar.classList.add("poc-spin");
      var p = nav(op);
      // 导航是异步的，稍等一下再问状态，避免读到跳转前的旧值
      setTimeout(refresh, 600);
      setTimeout(refresh, 1400);
      if (p && typeof p.then === "function") p.then(refresh, refresh);
    }, true);
    return b;
  }

  var bar = null;
  var btnBack = null;
  var btnForward = null;

  function build() {
    bar = document.createElement("div");
    bar.id = BAR_ID;
    // 翻译脚本遇到这个属性会整棵子树跳过，避免把图标 aria-label 或注释文本
    // 喂给词库规则
    bar.setAttribute("data-poc-skip", "1");

    var style = document.createElement("style");
    style.textContent = CSS;
    bar.appendChild(style);

    btnBack = makeBtn("back", "后退");
    btnForward = makeBtn("forward", "前进");
    bar.appendChild(btnBack);
    bar.appendChild(btnForward);
    bar.appendChild(makeBtn("reload", "刷新"));
    bar.appendChild(makeBtn("home", "回到 GitHub 首页"));
    return bar;
  }

  // 状态查询：宿主返回 "1,1" 形式（可否后退,可否前进）
  function refresh() {
    if (!window.pocNav || !bar) return;
    var p;
    try { p = window.pocNav("state"); } catch (e) { return; }
    if (!p || typeof p.then !== "function") return;
    p.then(function (s) {
      var parts = String(s || "").split(",");
      var back = parts[0] === "1";
      var fwd = parts[1] === "1";
      if (btnBack) btnBack.disabled = !back;
      if (btnForward) btnForward.disabled = !fwd;
      if (!/^poc-loading/.test(document.readyState)) bar.classList.remove("poc-spin");
    }, function () { /* 忽略 */ });
  }

  function ensure() {
    if (!document.body) return;
    var el = document.getElementById(BAR_ID);
    if (!el || el !== bar) {
      // 被 Turbo 换掉后重建时，旧引用已经失效，重新绑一次
      if (!bar) bar = build();
      btnBack = bar.querySelector(".poc-back");
      btnForward = bar.querySelector(".poc-forward");
      document.body.appendChild(bar);
    }
    refresh();
  }

  function boot() {
    ensure();

    // Turbo / pjax 站内跳转不会重建文档，只能靠事件和轮询兜住
    var events = ["turbo:load", "turbo:render", "turbo:frame-load", "pjax:end", "popstate", "pageshow"];
    for (var i = 0; i < events.length; i++) {
      window.addEventListener(events[i], function () {
        ensure();
        setTimeout(refresh, 300);
      }, true);
    }

    document.addEventListener("DOMContentLoaded", ensure);

    // body 被整体替换时把浮层补回来（只补浮层，不动页面其他内容）
    try {
      var mo = new MutationObserver(function () {
        if (!document.getElementById(BAR_ID)) ensure();
      });
      mo.observe(document.documentElement, { childList: true, subtree: false });
      mo.observe(document.body, { childList: true });
    } catch (e) { /* 观察器不可用时靠下面的轮询 */ }

    // 页面加载后密集问几轮状态，之后交给事件驱动
    var n = 0;
    var t = setInterval(function () {
      refresh();
      if (++n >= 24) clearInterval(t);
    }, 500);

    // Alt+← / Alt+→ 走同一套逻辑，和系统浏览器习惯一致
    document.addEventListener("keydown", function (ev) {
      if (!ev.altKey || ev.ctrlKey || ev.metaKey) return;
      if (ev.key === "ArrowLeft") { ev.preventDefault(); nav("back"); }
      else if (ev.key === "ArrowRight") { ev.preventDefault(); nav("forward"); }
    }, true);

    // 鼠标侧键（3=后退 4=前进）
    document.addEventListener("mouseup", function (ev) {
      if (ev.button === 3) { ev.preventDefault(); nav("back"); }
      else if (ev.button === 4) { ev.preventDefault(); nav("forward"); }
    }, true);
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", boot, { once: true });
  } else {
    boot();
  }
})();
