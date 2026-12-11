/* 注入式 GitHub 中文化脚本（A 路线验证版）
   与 Greasemonkey 版的差异：
   - 不使用任何 GM_* API（GM_setValue / GM_addStyle / GM_xmlhttpRequest 在 WebView2 里不存在）
   - 词库内联，不再 @require 远程词典（真实产品改为打包资源 + 本地缓存增量更新）
   - 通过 window.chrome.webview.postMessage 把执行结果回报给宿主，便于自检
*/
(function () {
  if (window.top !== window) return;
  if (window.__pocTranslatorLoaded) return;
  window.__pocTranslatorLoaded = true;

  // 全量词库由 dict.js 在文档创建时先写入 window.__GH_DICT（上游 locals.js 的
  // 290 个分组里所有 static 表压平而来，14k+ 条）；缺失时退回下面的演示词表。
  var DEMO = {
    "Code": "代码", "Issues": "议题", "Pull requests": "拉取请求", "Pull Request": "拉取请求",
    "Actions": "操作", "Projects": "项目", "Wiki": "维基", "Security": "安全",
    "Insights": "洞察", "Settings": "设置", "Releases": "发行版", "Latest": "最新",
    "Watch": "关注", "Unwatch": "取消关注", "Fork": "复刻", "Star": "星标", "Starred": "已星标",
    "Public": "公开", "Private": "私有", "Assets": "资源", "About": "关于",
    "Contributors": "贡献者", "Branches": "分支", "Tags": "标签", "Releases ": "发行版",
    "Source code (zip)": "源代码 (zip)", "Source code (tar.gz)": "源代码 (tar.gz)",
    "Discussions": "讨论", "Packages": "软件包", "Notifications": "通知",
    "Sign in": "登录", "Sign up": "注册", "Sign out": "退出", "Dashboard": "控制面板",
    "Explore": "探索", "Marketplace": "应用市场", "Pricing": "定价", "Features": "功能",
    "Enterprise": "企业版", "Team": "团队", "Education": "教育", "Search or jump to...": "搜索或跳转…",
    "Pull requests ": "拉取请求", "Issues ": "议题", "Commit": "提交", "Commits": "提交",
    "Files changed": "文件变更", "Conversation": "讨论", "Checks": "检查",
    "Merge pull request": "合并拉取请求", "Create new file": "新建文件",
    "Go to file": "转到文件", "Add file": "添加文件", "Clone": "克隆", "Download ZIP": "下载 ZIP"
  };

  // 合并策略：上游全量词库优先，演示词表只补它没有的键。
  // 必须合并而非直接替换——上游词库按页面上下文分组，通用分组里缺 "Actions"/"Wiki"
  // 这类在特定页面才出现的词，直接替换会让它们回退成英文。
  var MAP = DEMO;
  if (window.__GH_DICT) {
    var merged = {};
    // 先铺演示词表，再只在「全量词典的译文与原文不同」时才覆盖。
    // 上游把恒等映射（原文 === 译文）当作「此词不译」的标记，交给正则规则处理；
    // 本引擎只做精确匹配，这类条目本身没用，但若先覆盖再删，会把演示词表里
    // 已有的有效译法一起抹掉（"Actions"、"Wiki" 就是这样变成不翻译的）。
    for (var dk in DEMO) {
      if (DEMO[dk] && DEMO[dk] !== dk) merged[dk] = DEMO[dk];
    }
    for (var fk in window.__GH_DICT) {
      var fv = window.__GH_DICT[fk];
      if (fv && fv !== fk) merged[fk] = fv;
    }
    MAP = merged;
  }
  var DICT_SOURCE = window.__GH_DICT ? "full+demo" : "demo";
  var DICT_SIZE = Object.keys(MAP).length;

  // 上游词库未收录、但页面顶栏实际存在的词（GitHub 改版新增导航）。
  // 只在词典没有该键时补入，绝不覆盖上游译法。
  var SUPPLEMENT = {
    "Businesses": "企业",
    "Solutions": "解决方案",
    "Code quality": "代码质量",
    "Security and quality": "安全和质量"
  };

  for (var supKey in SUPPLEMENT) {
    if (!MAP[supKey]) MAP[supKey] = SUPPLEMENT[supKey];
  }
  DICT_SIZE = Object.keys(MAP).length;

  var ATTRS = ["placeholder", "aria-label", "title"];
  var count = 0;
  var regexCount = 0;
  var samples = [];

  // 相对时间与计数类短语。上游把这类规则放在 time-regexp 里，但替换值是函数而不是字符串，
  // 无法直接搬运，这里按同一口径手写一份，排在上游 regexp 之前优先命中。
  var TIME_RULES = [
    [/^(just now|now)$/i, "刚刚"],
    [/^(\d+)\s*seconds?\s+ago$/i, "$1 秒前"],
    [/^(\d+)\s*minutes?\s+ago$/i, "$1 分钟前"],
    [/^(\d+)\s*hours?\s+ago$/i, "$1 小时前"],
    [/^(\d+)\s*days?\s+ago$/i, "$1 天前"],
    [/^(\d+)\s*weeks?\s+ago$/i, "$1 周前"],
    [/^(\d+)\s*months?\s+ago$/i, "$1 个月前"],
    [/^(\d+)\s*years?\s+ago$/i, "$1 年前"],
    [/^in\s+(\d+)\s*seconds?$/i, "$1 秒后"],
    [/^in\s+(\d+)\s*minutes?$/i, "$1 分钟后"],
    [/^in\s+(\d+)\s*hours?$/i, "$1 小时后"],
    [/^in\s+(\d+)\s*days?$/i, "$1 天后"],
    [/^in\s+(\d+)\s*months?$/i, "$1 个月后"],
    [/^yesterday$/i, "昨天"],
    [/^today$/i, "今天"],
    [/^last week$/i, "上周"],
    [/^last month$/i, "上个月"],
    [/^last year$/i, "去年"]
  ];

  // 上游 1146 条去重后的正则规则（构建期由 tools/gen-regex.js 生成关键字索引）。
  // 全量逐条试跑会让页面卡死，故只在文本里出现的关键词对应规则中挑选候选。
  var RX = null;
  if (window.__GH_REGEX && window.__GH_REGEX.rules) {
    var raw = window.__GH_REGEX;
    var compiled = new Array(raw.rules.length);
    for (var ri = 0; ri < raw.rules.length; ri++) {
      var rr = raw.rules[ri];
      try {
        // 上游有 55 条规则的替换值是 null（本意是「抹掉这段文本」）。JavaScript 里
        // String.replace(re, null) 不会删除，而是插入字面量 "null"——实测发布页每个
        // 资产行后面都多出一个 "null"。这类规则一律跳过：真要藏文本得删节点，
        // 而我们全页生效，删错节点的代价比不译大得多。
        if (typeof rr[2] !== "string") {
          compiled[ri] = null;
          continue;
        }
        // 去掉 g 标记：规则只对单个文本节点做一次首匹配，带 g 会让 exec 变成有状态。
        compiled[ri] = [new RegExp(rr[0], (rr[1] || "").replace(/g/g, "")), rr[2]];
      } catch (e) {
        compiled[ri] = null;
      }
    }
    RX = {
      compiled: compiled,
      idx: raw.idx || {},
      wild: raw.wild || [],
      stamp: new Int32Array(raw.rules.length),
      gen: 0
    };
  }
  var RX_SOURCE = RX ? "full" : "dark";
  var RX_SIZE = RX ? RX.compiled.length : 0;

  function applyTimeRules(text) {
    for (var t = 0; t < TIME_RULES.length; t++) {
      if (TIME_RULES[t][0].test(text)) return text.replace(TIME_RULES[t][0], TIME_RULES[t][1]);
    }
    return null;
  }

  function applyRegex(text) {
    var timed = applyTimeRules(text);
    if (timed !== null) return timed;
    if (!RX) return null;
    var toks = text.toLowerCase().match(/[a-z]{2,}/g);
    if (!toks) return null;

    // 只接受「整段匹配」的规则。上游词库是按具体选择器写的，允许部分匹配；
    // 我们的引擎对全页生效，部分匹配必然产生中英混排的碎句
    // （实测 "Join us live" 会被 "Join ([^ ]+)" 改成 "加入 us live"）。
    function fullCover(c) {
      var m = c[0].exec(text);
      return m && m[0].length === text.length;
    }

    RX.gen++;
    var g = RX.gen;
    for (var k = 0; k < toks.length; k++) {
      var list = RX.idx[toks[k]];
      if (!list) continue;
      for (var j = 0; j < list.length; j++) {
        var id = list[j];
        if (RX.stamp[id] === g) continue;
        RX.stamp[id] = g;
        var c = RX.compiled[id];
        if (!c || !fullCover(c)) continue;
        return text.replace(c[0], c[1]);
      }
    }
    for (var w = 0; w < RX.wild.length; w++) {
      var cw = RX.compiled[RX.wild[w]];
      if (cw && fullCover(cw)) return text.replace(cw[0], cw[1]);
    }
    return null;
  }

  function commit(node, raw, text, to, viaRegex) {
    var at = raw.indexOf(text);
    var lead = raw.slice(0, at);
    var tail = raw.slice(at + text.length, raw.length);
    node.nodeValue = lead + to + tail;
    count++;
    if (viaRegex) regexCount++;
    if (samples.length < 12) samples.push(text + " → " + to);
  }

  function translateTextNode(node) {
    if (!node) return;
    var raw = node.nodeValue;
    if (!raw) return;
    var text = raw.trim();
    if (!text || text.length > 120) return;

    var hit = MAP[text];
    if (hit && hit !== text) {
      commit(node, raw, text, hit, false);
      return;
    }
    var rx = applyRegex(text);
    if (rx && rx !== text) commit(node, raw, text, rx, true);
  }

  function translateAttr(el) {
    for (var i = 0; i < ATTRS.length; i++) {
      var v = el.getAttribute && el.getAttribute(ATTRS[i]);
      if (!v) continue;
      var key = v.trim();
      var hit = MAP[key];
      if (!hit || hit === key) {
        hit = applyRegex(key);
        if (!hit || hit === key) continue;
      }
      el.setAttribute(ATTRS[i], hit);
      count++;
      if (samples.length < 12) samples.push(key + " → " + hit);
    }
  }

  // 一次遍历同时处理元素属性与文本节点。
  // 旧实现只对传入的根元素调 translateAttr，后代元素的 placeholder / aria-label / title
  // 一律漏掉（"Go to file" 就是这么漏的）；且遇到 SCRIPT/STYLE 只跳自身、仍会深入其文本。
  var SKIP_TAGS = { SCRIPT: 1, STYLE: 1, NOSCRIPT: 1, TEMPLATE: 1 };
  var NODE_FILTER = {
    acceptNode: function (n) {
      // 壳层自己注入的节点（导航条）不翻译：里面有 SVG path、aria-label 和注释文本，
      // 交给词库和正则只会被改出噪声
      if (n.nodeType === 1 && n.getAttribute && n.getAttribute("data-poc-skip")) return NodeFilter.FILTER_REJECT;
      if (n.nodeType === 1 && SKIP_TAGS[n.tagName]) return NodeFilter.FILTER_REJECT;
      return NodeFilter.FILTER_ACCEPT;
    }
  };

  function walk(root) {
    if (!root) return;
    if (root.nodeType === 3) {
      translateTextNode(root);
      return;
    }
    if (root.nodeType === 1 && SKIP_TAGS[root.tagName]) return;
    if (root.nodeType !== 1 && root.nodeType !== 9 && root.nodeType !== 11) return;

    var tw = document.createTreeWalker(
      root,
      NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT,
      NODE_FILTER,
      false
    );
    var n = tw.nextNode();
    while (n) {
      if (n.nodeType === 1) {
        translateAttr(n);
        // GitHub 的 <relative-time> 把「2 weeks ago」渲染在自己的 shadow root 里，
        // 从 document 出发的遍历看不到，必须逐个宿主挂进去。
        if (n.shadowRoot) hookShadow(n);
      } else if (n.nodeType === 3) {
        translateTextNode(n);
      }
      n = tw.nextNode();
    }
  }

  var shadowHooked = 0;

  function hookShadow(host) {
    if (!host || !host.shadowRoot || host.__pocShadowHooked) return;
    host.__pocShadowHooked = true;
    shadowHooked++;
    walk(host.shadowRoot);
    observeRoot(host.shadowRoot);
  }

  // 全量扫描一次 shadow 宿主。页面元素多，只在启动和随后几秒内做有限次。
  function discoverShadow() {
    if (!document.body) return;
    var all = document.body.querySelectorAll("*");
    for (var i = 0; i < all.length; i++) {
      if (all[i].shadowRoot && !all[i].__pocShadowHooked) hookShadow(all[i]);
    }
  }

  function report(stage) {
    // 与宿主无关的自省出口：WebView2 宿主可读 window.__pocTranslatorStats，
    // 浏览器/无头环境可用 CDP Runtime.evaluate 读同一字段
    window.__pocTranslatorStats = {
      count: count,
      regexCount: regexCount,
      samples: samples.slice(),
      url: location.href,
      title: document.title,
      stage: stage,
      dictSource: DICT_SOURCE,
      dictSize: DICT_SIZE,
      rxSource: RX_SOURCE,
      rxSize: RX_SIZE,
      shadowHooked: shadowHooked
    };
    try {
      // 必须走 pocReport 绑定，不能走 chrome.webview.postMessage：
      // 后者的消息会被宿主当成 RPC 报文解析（要求 {id,method,params}），
      // 我们的结构不匹配，宿主只会打印 "invalid RPC message" 然后丢弃。
      if (window.pocReport) {
        window.pocReport(JSON.stringify({ type: "translate", data: window.__pocTranslatorStats }));
      } else if (window.chrome && window.chrome.webview) {
        window.chrome.webview.postMessage({
          type: "poc-translate",
          stage: stage,
          url: location.href,
          title: document.title,
          count: count,
          samples: samples
        });
      }
    } catch (e) {}
  }

  var OBSERVE_CFG = {
    childList: true,
    subtree: true,
    characterData: true,
    attributes: true,
    attributeFilter: ATTRS
  };

  var reportTimer = null;
  var shadowPasses = 0;

  function onRecords(records) {
    for (var i = 0; i < records.length; i++) {
      var r = records[i];
      if (r.type === "characterData") {
        translateTextNode(r.target);
      } else if (r.type === "attributes") {
        // placeholder / aria-label / title 常由脚本在插入节点之后才写入，
        // 只观察 childList 会漏掉这类。
        translateAttr(r.target);
      } else {
        for (var j = 0; j < r.addedNodes.length; j++) walk(r.addedNodes[j]);
      }
    }
    // 新插入的子树里可能带 shadow 宿主，顺手补扫（次数上限避免拖慢页面）
    if (shadowPasses < 12) {
      shadowPasses++;
      discoverShadow();
    }
    if (reportTimer) clearTimeout(reportTimer);
    reportTimer = setTimeout(function () { report("mutation"); }, 400);
  }

  function observeRoot(root) {
    var mo = new MutationObserver(onRecords);
    mo.observe(root, OBSERVE_CFG);
    return mo;
  }

  function boot() {
    walk(document.body || document.documentElement);
    discoverShadow();
    report("initial");

    observeRoot(document.documentElement);
    // shadow 宿主是分批渲染出来的：再补几轮有限次的全量扫描，
    // 之后完全交给观察器，不做无休止轮询。
    var passes = 0;
    var timer = setInterval(function () {
      passes++;
      discoverShadow();
      if (passes >= 8) clearInterval(timer);
    }, 700);
    setTimeout(function () { report("settled"); }, 2200);
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", boot);
  } else {
    boot();
  }
})();
