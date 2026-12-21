/* mobile.js — 手机端（≤760px）联动逻辑：抽屉开合 + 宽表卡片化的字段名标签。
 *
 * 必须在 app.js 之后加载：依赖 app.js 的全局（$、esc 等）。
 * 分工：样式在 mobile.css；CSS 表达不了的联动放这里。
 */
const MOBILE_MQ = matchMedia('(max-width: 760px)');
const navDrawer = document.querySelector('.nav');
const navBtn = $('navBtn'), navVeil = $('navVeil');

function drawerSet(open) {
  if (navDrawer) navDrawer.classList.toggle('open', open);
  if (navVeil) navVeil.classList.toggle('on', open);
  if (navBtn) navBtn.setAttribute('aria-expanded', open ? 'true' : 'false');
}
function drawerClose() { drawerSet(false); }
function drawerToggle() { drawerSet(!(navDrawer && navDrawer.classList.contains('open'))); }

if (navBtn) navBtn.addEventListener('click', drawerToggle);
if (navVeil) navVeil.addEventListener('click', drawerClose);
if (navDrawer) navDrawer.addEventListener('click', ev => { if (ev.target.closest('a')) drawerClose(); });
addEventListener('keydown', ev => { if (ev.key === 'Escape') drawerClose(); });
function drawerResetIfWide() { if (!MOBILE_MQ.matches) drawerClose(); }
if (MOBILE_MQ.addEventListener) MOBILE_MQ.addEventListener('change', drawerResetIfWide);
else if (MOBILE_MQ.addListener) MOBILE_MQ.addListener(drawerResetIfWide);
addEventListener('resize', drawerResetIfWide);

/* ── 表格字段名 → data-l ─────────────────────────────────────────────
   卡片模式隐藏了表头，把每个 th 的纯文本抄进同列 td 的 data-l，CSS 用
   content: attr(data-l) 渲染。行都是 JS 动态 innerHTML 出来的，故用
   MutationObserver 监听 body 子树，任何一次重渲染后自动补标签。 */
function thLabel(th) {
  let t = '';
  for (const n of th.childNodes) if (n.nodeType === 3) t += n.nodeValue;
  return t.replace(/\s+/g, ' ').trim();
}
const SHORT_LABEL = {
  '成功 / 失败': '成功',
  '上下文长度': '上下文',
  '最大输出': '输出',
  '积分倍率': '倍率',
  '最近使用': '最近',
};
function labelTable(table) {
  const head = table.tHead;
  if (!head || !head.rows.length) return;
  const labels = [];
  for (const th of head.rows[head.rows.length - 1].cells) labels.push(thLabel(th));
  for (const body of table.tBodies) {
    for (const tr of body.rows) {
      let col = 0;
      for (const td of tr.cells) {
        const span = td.colSpan > 1 ? td.colSpan : 1;
        const full = span === 1 ? (labels[col] || '') : '';
        const label = SHORT_LABEL[full] || full;
        if (label) td.setAttribute('data-l', label);
        else td.removeAttribute('data-l');
        col += span;
      }
    }
  }
}
function labelTables() {
  document.querySelectorAll('table').forEach(labelTable);
}
const ACT_SHORT = { '暂停选号': '暂停', '恢复选号': '恢复' };
function shortenActLabels() {
  if (!MOBILE_MQ.matches) return;
  for (const b of document.querySelectorAll('.acc .acts button')) {
    const t = (b.textContent || '').trim();
    if (t.length <= 3) continue;
    if (!b.title) b.title = t;
    b.textContent = ACT_SHORT[t] || t.slice(0, 2);
  }
}
let labelPending = false;
function queueLabels() {
  if (labelPending) return;
  labelPending = true;
  setTimeout(() => { labelPending = false; labelTables(); shortenActLabels(); }, 0);
}
labelTables();
shortenActLabels();
new MutationObserver(queueLabels).observe(document.body, { childList: true, subtree: true });
