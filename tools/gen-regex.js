// 把上游 locals.js 里的 6460 条 regexp 规则抽出来，并为每条规则建「关键字索引」。
//
// 为什么要建索引：6460 条正则对每个文本节点全量跑一遍，3000 个节点就是近 2000 万次
// 正则匹配，页面会直接卡死。这里在构建期从每条规则的字面量里抽出英文关键词，
// 运行时只对文本里实际出现的关键词去取候选规则，通常每个节点只剩几十条要试。
//
// 输出：goapp/www/regex.js -> window.__GH_REGEX
const fs = require('fs');
const path = require('path');
const vm = require('vm');

const ROOT = path.resolve(__dirname, '..');

const sandbox = {};
vm.createContext(sandbox);
vm.runInContext(
  fs.readFileSync(path.join(ROOT, 'dict', 'locals.js'), 'utf8') + '\n;globalThis.OUT=I18N;',
  sandbox,
  { timeout: 120000 }
);

const zh = sandbox.OUT['zh-CN'];
if (!zh) throw new Error('locals.js 里找不到 zh-CN 节点');

// 从正则源码里抽关键词：先抹掉转义序列和字符类，避免把 \d \w [a-z] 里的字母当关键词。
function keywordsOf(src) {
  let s = src.replace(/\\./g, ' ');
  s = s.replace(/\[[^\]]*\]/g, ' ');
  s = s.replace(/\(\?[:=!]/g, ' ');
  const out = new Set();
  const re = /[A-Za-z]{2,}/g;
  let m;
  while ((m = re.exec(s))) {
    const w = m[0].toLowerCase();
    if (w.length >= 2) out.add(w);
  }
  return Array.from(out);
}

const seen = new Set();
const rules = [];
const idx = {};
const wild = [];

for (const groupName of Object.keys(zh)) {
  const g = zh[groupName];
  if (!g || !Array.isArray(g.regexp)) continue;
  for (const entry of g.regexp) {
    if (!Array.isArray(entry) || entry.length < 2) continue;
    const re = entry[0];
    const to = entry[1];
    // 注意：re 来自 vm 沙箱，属于另一个 realm，instanceof RegExp 在本域恒为 false，
    // 只能用鸭子类型判断（有 source / flags 字符串即为正则对象）。
    if (!re || typeof re.source !== 'string' || typeof re.flags !== 'string') continue;
    const dedupeKey = re.source + '\u0000' + re.flags + '\u0000' + to;
    if (seen.has(dedupeKey)) continue;
    seen.add(dedupeKey);

    const id = rules.length;
    rules.push([re.source, re.flags, to]);
    const keys = keywordsOf(re.source);
    if (keys.length === 0) {
      wild.push(id);
    } else {
      for (const k of keys) {
        if (!idx[k]) idx[k] = [];
        idx[k].push(id);
      }
    }
  }
}

const payload = { n: rules.length, rules: rules, idx: idx, wild: wild };
const js = 'window.__GH_REGEX = ' + JSON.stringify(payload) + ';\n';
fs.writeFileSync(path.join(ROOT, 'goapp', 'www', 'regex.js'), js, 'utf8');

const sizeKB = (Buffer.byteLength(js, 'utf8') / 1024).toFixed(1);
console.log('规则总数: ' + rules.length + '（其中无关键词、需逐节点尝试的: ' + wild.length + '）');
console.log('索引词条: ' + Object.keys(idx).length);
console.log('输出 goapp/www/regex.js，' + sizeKB + ' KB');
