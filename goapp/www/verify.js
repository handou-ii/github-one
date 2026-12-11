/* 壳层验证脚本：只在本地受控页执行
   1) 把翻译统计回报给 Go 宿主
   2) 用 fetch 拉取资源，分块 base64 后经 Bind 桥交给宿主写盘
      —— 这正是上游 off.js 分片下载的架构：下载由页面发起，字节交宿主落地，
         不依赖浏览器的 downloads API。
*/
(function () {
  if (location.hostname !== "127.0.0.1") return;

  function callBridge(name, str) {
    return new Promise(function (resolve) {
      try {
        var p = window[name](str);
        if (p && typeof p.then === "function") p.then(resolve, function (e) { resolve("REJECT " + e); });
        else resolve("NO-PROMISE");
      } catch (e) {
        resolve("THROW " + e);
      }
    });
  }

  // 词典覆盖自检：页面里 #dictcheck 的每条 li 都带 data-exp（期望译文），
  // 统计翻译后实际等于期望译文的条数，并保留前若干条失败样例。
  function checkDictCoverage() {
    var items = document.querySelectorAll("#dictcheck li[data-exp]");
    if (!items.length) return null;
    var total = items.length;
    var matched = 0;
    var misses = [];
    for (var i = 0; i < items.length; i++) {
      var exp = items[i].getAttribute("data-exp");
      var got = items[i].textContent.trim();
      if (got === exp) matched++;
      else if (misses.length < 8) misses.push(got + "  ≠  " + exp);
    }
    return { total: total, matched: matched, misses: misses };
  }

  async function run() {
    var stats = window.__pocTranslatorStats || null;
    await callBridge("pocReport", JSON.stringify({
      type: "translate",
      data: { stats: stats, coverage: checkDictCoverage() }
    }));

    try {
      var t0 = Date.now();
      var resp = await fetch("artifact.bin");
      var buf = await resp.arrayBuffer();
      var bytes = new Uint8Array(buf);

      // 必须取 3 的倍数：btoa 按 3 字节一组编码，分块长度非 3 倍数会在块尾补 '='，
      // 拼接后整体不再是合法 base64（会导致宿主解码在块边界失败）
      var CH = 262143; // 256 KiB - 1
      var parts = [];
      for (var i = 0; i < bytes.length; i += CH) {
        var sub = bytes.subarray(i, Math.min(i + CH, bytes.length));
        var s = "";
        for (var j = 0; j < sub.length; j++) s += String.fromCharCode(sub[j]);
        parts.push(btoa(s));
      }
      var b64 = parts.join("");

      var saved = await callBridge("pocSave", JSON.stringify({
        name: "artifact-via-webview2.bin",
        b64: b64
      }));

      await callBridge("pocReport", JSON.stringify({
        type: "download",
        data: {
          fetchedBytes: bytes.length,
          base64Chars: b64.length,
          elapsedMs: Date.now() - t0,
          saved: saved
        }
      }));
    } catch (e) {
      await callBridge("pocReport", JSON.stringify({ type: "download", data: { error: String(e) } }));
    }
  }

  if (document.readyState === "complete") {
    setTimeout(run, 1200);
  } else {
    window.addEventListener("load", function () { setTimeout(run, 1200); });
  }
})();
