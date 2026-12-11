/*
 * 构建期生成器：把 14k 条词典装进 exe，并生成一张覆盖测试页。
 *
 * 1) goapp/www/dict.js      —— window.__GH_DICT = {原文: 译文, ...}
 * 2) goapp/www/test.html    —— 由模板 + 300 条确定性抽样词条渲染
 *
 * 抽样规则固定（按键名排序后等距取），因此每次构建生成的页面完全一致，
 * 覆盖结果可复现、可对比。
 */
const fs = require('node:fs');
const path = require('node:path');

const ROOT = path.resolve(__dirname, '..');
const DICT = JSON.parse(fs.readFileSync(path.join(ROOT, 'dict', 'zh-dict.json'), 'utf8'));
const SAMPLE_N = 300;

const keys = Object.keys(DICT)
  .filter((k) => {
    if (!k || k !== k.trim()) return false;          // 首尾有空白的不做精确匹配
    if (k.length > 120) return false;                 // 过长的整段文本交给正则引擎
    if (/[\r\n\t]/.test(k)) return false;
    if (!DICT[k] || typeof DICT[k] !== 'string') return false;
    return true;
  })
  .sort();

const stride = Math.max(1, Math.floor(keys.length / SAMPLE_N));
const picked = [];
for (let i = 0; i < keys.length && picked.length < SAMPLE_N; i += stride) {
  const k = keys[i];
  // 抽样只取「真实会独立成为文本节点」的 UI 文案：
  // 至少两个连续字母、长度 3–60，排除标点碎片与整段说明
  if (!/[A-Za-z]{2}/.test(k)) continue;
  if (k.length < 3 || k.length > 60) continue;
  if (/^[^\w"'(\[]/.test(k)) continue;
  picked.push(k);
}

const esc = (s) =>
  s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');

const rows = picked
  .map((en) => `    <li data-exp="${esc(DICT[en])}">${esc(en)}</li>`)
  .join('\n');

const tpl = fs.readFileSync(path.join(ROOT, 'src', 'www', 'test.template.html'), 'utf8');
if (!tpl.includes('<!--DICT_SAMPLES-->')) {
  throw new Error('模板缺少 <!--DICT_SAMPLES--> 占位符');
}
fs.writeFileSync(path.join(ROOT, 'goapp', 'www', 'test.html'), tpl.replace('<!--DICT_SAMPLES-->', rows), 'utf8');

// 词典注入文件：作为 Init 脚本先于翻译脚本注册
const dictJs = 'window.__GH_DICT = ' + JSON.stringify(DICT) + ';\n';
fs.writeFileSync(path.join(ROOT, 'goapp', 'www', 'dict.js'), dictJs, 'utf8');

console.log('词典词条（可用精确匹配）', keys.length);
console.log('抽样条数', picked.length, '步长', stride);
console.log('dict.js 字节', fs.statSync(path.join(ROOT, 'goapp', 'www', 'dict.js')).size);
console.log('test.html 字节', fs.statSync(path.join(ROOT, 'goapp', 'www', 'test.html')).size);
