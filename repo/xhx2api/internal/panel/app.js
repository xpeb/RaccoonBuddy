'use strict';
/* Raccoon 网关控制台前端（工程惯例与 workbuddy2api 面板严格对齐）
 *
 * - 纯原生 JS（无框架、无构建），与二进制一起 go:embed；所有网络请求都经 api()。
 * - 顶层函数/变量风格（非 IIFE）：mobile.js 直接复用 $ / esc 等全局。
 * - 所有接口路径相对 /panel/api/：api('overview') → GET /panel/api/overview。
 * - 状态集中在模块级变量，渲染函数只读状态 → DOM，不做双向绑定。
 */

/* ── 状态 ─────────────────────────────────────────────────────────── */
// 统一网关下小浣熊面板挂在 /xhx/panel/，独立部署时在 /panel/；由此推导前缀。
const PANEL_BASE = location.pathname.includes('/panel/') ? location.pathname.slice(0, location.pathname.indexOf('/panel/')) : '';
const LS_KEY = 'xhx_key';
const LS_THEME = 'xhx_theme';
const LS_ACC_VIEW = 'xhx_accview.v1';
let theme = localStorage.getItem(LS_THEME) || 'auto';   // auto | light | dark
let view = 'accounts';
let overviewData = null, cfgLoaded = null;
let logPin = true, logLines = [];
let refTimer = null;
let accRows = new Map();

/* 账号池视图状态（搜索 / 状态筛选 / 排序 / 分页）。
   全部是内存运算：数据源仍是 overview 快照，筛选与翻页只重渲染表格，不发请求。 */
const ACC_STATUS = ['all', 'issue', 'ok', 'cool', 'paused', 'off'];
const ACC_STATUS_LABEL = { all: '全部', issue: '需处理', ok: '可用', cool: '冷却', paused: '暂停', off: '禁用' };
// 账号类型筛选：付费会员（user_info.pro_office_*）与普通账号分开看。
const ACC_KINDS = ['all', 'paid', 'free'];
const ACC_KIND_LABEL = { all: '类型', paid: '付费', free: '普号' };
let accView = { q: '', status: 'all', kind: 'all', sort: 'default', size: 50, page: 1 };
try {
  const v = JSON.parse(localStorage.getItem(LS_ACC_VIEW) || '{}') || {};
  if (typeof v.q === 'string') accView.q = v.q;
  if (ACC_STATUS.indexOf(v.status) >= 0) accView.status = v.status;
  if (ACC_KINDS.indexOf(v.kind) >= 0) accView.kind = v.kind;
  if (typeof v.sort === 'string' && ACC_SORTS[v.sort]) accView.sort = v.sort;
  if ([0, 20, 50, 100, 200].indexOf(Number(v.size)) >= 0) accView.size = Number(v.size);
} catch (e) {}

/* 模型 / 请求 / 用量 / 配置视图状态 */
let mdAll = [], mdOrphans = [], mdImage = [], mdDefault = '', mdRefreshedAt = '';
let mdRedirects = {};
let mdFilter = { q: '', promo: '', cap: '', sort: 'default' };
let reqEntries = [], reqMetrics = null, reqFilter = { q: '', outcome: '' };
let usageData = null, errData = null, usDim = 'account', usSort = 'total', errKind = '';
let pointsData = null;
let lastPointsLoad = 0;
let configView = 'form';

const $ = id => document.getElementById(id);

/* ── 主题（首次跟随系统，点击切到可见外观的对侧；两态翻转让按钮永远有反馈）── */
function effTheme() {
  return theme === 'auto' ? (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark') : theme;
}
function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  const ico = $('icoTheme');
  if (ico) {
    ico.innerHTML = eff === 'light'
      ? '<circle cx="8" cy="8" r="3"/><path d="M8 1.2v1.9M8 12.9v1.9M1.2 8h1.9M12.9 8h1.9M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
      : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  }
  const btn = $('btnTheme');
  if (btn) btn.title = eff === 'light' ? '切换到深色' : '切换到浅色';
}
const mqLight = matchMedia('(prefers-color-scheme: light)');
if (mqLight.addEventListener) mqLight.addEventListener('change', () => { if (theme === 'auto') applyTheme(); });
if ($('btnTheme')) $('btnTheme').onclick = () => {
  theme = effTheme() === 'light' ? 'dark' : 'light';
  localStorage.setItem(LS_THEME, theme);
  applyTheme();
};
applyTheme();

/* ── 请求：超时 + 同路径防重入（只对 GET 生效：POST 是用户动作，跳过等于点了没反应）── */
const API_TIMEOUT_MS = 8000;
const API_POST_TIMEOUT_MS = 300000;
let apiSeq = 0;
const apiLatestSeq = new Map();
const apiInflight = new Map();

async function api(path, opts = {}) {
  const method = String(opts.method || 'GET').toUpperCase();
  const polling = method === 'GET';
  const timeoutMs = Number(opts.timeoutMs) > 0
    ? Number(opts.timeoutMs)
    : (polling ? API_TIMEOUT_MS : API_POST_TIMEOUT_MS);
  if (polling && apiInflight.has(path)) throw new Error('上一次请求仍在进行中，本轮跳过');
  const h = Object.assign({}, opts.headers || {});
  const k = localStorage.getItem(LS_KEY);
  if (k) h['Authorization'] = 'Bearer ' + k;
  let body = opts.body;
  if (body != null && typeof body !== 'string') {
    body = JSON.stringify(body);
    h['Content-Type'] = 'application/json';
  }
  const init = Object.assign({ cache: 'no-store' }, opts, { headers: h, body });
  delete init.timeoutMs;
  const ctl = typeof AbortController === 'function' ? new AbortController() : null;
  let timer = null;
  if (ctl) {
    init.signal = ctl.signal;
    timer = setTimeout(() => ctl.abort(), timeoutMs);
  }
  const seq = ++apiSeq;
  if (polling) { apiLatestSeq.set(path, seq); apiInflight.set(path, true); }
  try {
    const r = await fetch(PANEL_BASE + '/panel/api/' + path, init);
    if (polling && apiLatestSeq.get(path) !== seq) throw new Error('响应已过期（有更新的请求）');
    if (r.status === 401) { showLogin('密钥无效，请重新输入'); throw new Error('密钥无效或未填写'); }
    const d = await r.json().catch(() => ({}));
    if (!r.ok) {
      const err = new Error(d.error || ('HTTP ' + r.status));
      err.status = r.status;
      throw err;
    }
    return d;
  } catch (e) {
    if (e && e.name === 'AbortError') throw new Error('请求超时（' + Math.round(timeoutMs / 1000) + ' 秒无响应）');
    throw e;
  } finally {
    if (timer) clearTimeout(timer);
    if (polling) apiInflight.delete(path);
  }
}

function toast(msg, cls) {
  const box = $('toasts');
  if (!box) return;
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  box.appendChild(el);
  setTimeout(() => el.remove(), 3600);
}
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}

/* ── 格式化 ───────────────────────────────────────────────────────── */
function fmtNum(n) {
  if (n === null || n === undefined || Number.isNaN(Number(n))) return '-';
  return Number(n).toLocaleString('zh-CN');
}
function fmtDur(ms) {
  if (!ms || ms < 0) return '-';
  if (ms < 1000) return Math.round(ms) + 'ms';
  if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
  return Math.floor(ms / 60000) + 'm' + Math.round((ms % 60000) / 1000) + 's';
}
function fmtMs(ms) {
  ms = Number(ms || 0);
  if (!ms) return '—';
  if (ms >= 1000) return (ms / 1000).toFixed(2) + 's';
  return Math.round(ms) + 'ms';
}
function fmtTok(n) {
  n = Number(n || 0);
  if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
  return String(n);
}
function fmtLen(n) {
  n = Number(n || 0);
  if (!n) return '—';
  if (n >= 1e6) return (Math.round(n / 1e5) / 10) + 'M';
  if (n >= 1e4) return (Math.round(n / 1e3) / 10) + 'K';
  return String(n);
}
function fmtCredShort(n) {
  n = Number(n || 0);
  const short = v => (v >= 10 ? String(Math.round(v)) : String(Math.round(v * 10) / 10));
  if (n >= 1e6) return short(n / 1e6) + 'M';
  if (n >= 1e3) return short(n / 1e3) + 'K';
  return String(n);
}
function parseAPITime(value) {
  const text = String(value || '');
  if (!text || text.startsWith('0001-')) return 0;
  const ms = Date.parse(text);
  return Number.isFinite(ms) ? ms : 0;
}
function fmtLocalDateTime(ms) {
  const d = new Date(ms);
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' +
    p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
}
function fmtTime(v) {
  if (!v) return '-';
  let d;
  if (typeof v === 'number') d = new Date(v < 1e12 ? v * 1000 : v);
  else d = new Date(v);
  if (Number.isNaN(d.getTime())) return '-';
  const p = x => String(x).padStart(2, '0');
  const now = new Date();
  const sameDay = d.toDateString() === now.toDateString();
  const time = p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
  return sameDay ? time : p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + time;
}
function agoSec(ts) {
  if (!ts) return '—';
  const s = Date.now() / 1000 - Number(ts);
  if (s < 0) return '刚刚';
  if (s < 60) return Math.floor(s) + ' 秒前';
  if (s < 3600) return Math.floor(s / 60) + ' 分钟前';
  if (s < 86400) return Math.floor(s / 3600) + ' 小时前';
  return Math.floor(s / 86400) + ' 天前';
}
function dur(sec) {
  sec = Math.max(0, Math.round(sec));
  const h = Math.floor(sec / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  return h ? h + '时' + String(m).padStart(2, '0') + '分' : m ? m + '分' + String(s).padStart(2, '0') + '秒' : s + '秒';
}
/* Token 到期：后端 expires_at 为 Unix 毫秒（0 = 未知）。
   剩余天数按自然日向上取整；列签名用「到期日 + 剩余天数」两段，
   跨天时才会触发这一行重绘（不把秒级变化塞进签名）。 */
function expInfo(ts) {
  const n = Number(ts) || 0;
  if (n <= 0) return null;
  const ms = n < 1e12 ? n * 1000 : n;
  if (!Number.isFinite(ms)) return null;
  return { ms, days: Math.ceil((ms - Date.now()) / 86400000) };
}
function expSig(ts) {
  const e = expInfo(ts);
  return e ? Math.floor(e.ms / 86400000) + ':' + e.days : '-';
}
function expiryCell(ts) {
  const e = expInfo(ts);
  if (!e) return '<span style="color:var(--ink-3)" title="未知（凭证里没有到期时间）">—</span>';
  const d = new Date(e.ms);
  const p = n => String(n).padStart(2, '0');
  const dateStr = d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate());
  const tag = e.days <= 0
    ? '<span class="tag bad">已过期</span>'
    : e.days <= 3
      ? '<span class="tag warn">剩 ' + e.days + ' 天</span>'
      : '<span class="tag mute">剩 ' + e.days + ' 天</span>';
  return '<div title="到期 ' + esc(fmtLocalDateTime(e.ms)) + '">' + dateStr + '</div>' +
    '<div class="hint">' + tag + '</div>';
}
function todayStr() {
  const d = new Date();
  const p = x => String(x).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate());
}
function fmtUptime(sec) {
  const s = Math.max(0, Math.floor(Number(sec || 0)));
  const d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  return (d ? d + ' 天 ' : '') + h + ' 时 ' + m + ' 分';
}

/* ── 密钥门 ───────────────────────────────────────────────────────── */
function showLogin(msg) {
  const app = $('app');
  if (app) app.hidden = true;
  const m = $('modal-login');
  if (!m) return;
  m.hidden = false;
  m.classList.add('on');
  const box = $('login-msg');
  if (box) { box.textContent = msg || '密钥不正确，请重试'; box.hidden = !msg; }
  setTimeout(() => { const inp = $('login-key'); if (inp) inp.focus(); }, 40);
}
function hideLogin() {
  const m = $('modal-login');
  if (m) { m.classList.remove('on'); m.hidden = true; }
  const app = $('app');
  if (app) app.hidden = false;
}
async function tryEnter() {
  try {
    await api('overview');
  } catch (e) {
    showLogin(e && e.message && e.message !== '密钥无效或未填写' ? e.message : '密钥不正确，请重试');
    return false;
  }
  hideLogin();
  start();
  routeFromHash();
  handleDeepLink();
  return true;
}
if ($('login-form')) $('login-form').addEventListener('submit', e => e.preventDefault());
if ($('login-key')) $('login-key').addEventListener('keydown', e => {
  if (e.key === 'Enter') { e.preventDefault(); if ($('btn-login')) $('btn-login').click(); }
});
if ($('btn-login')) $('btn-login').onclick = async () => {
  const v = ($('login-key') && $('login-key').value || '').trim();
  if (v) localStorage.setItem(LS_KEY, v); else localStorage.removeItem(LS_KEY);
  await tryEnter();
};

/* ── 路由 ─────────────────────────────────────────────────────────── */
const TITLES = { accounts: '账号池', usage: '用量', errors: '错误分布', points: '积分', models: '模型', config: '配置', logs: '运行日志' };
function go(v) {
  if (!(v in TITLES)) v = 'accounts';
  view = v;
  document.querySelectorAll('.view').forEach(s => { s.hidden = s.id !== 'view-' + v; });
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  if (v === 'models') { loadModels(); loadModelRedirects(); }
  if (v === 'usage') loadUsage();
  if (v === 'errors') loadErrors();
  if (v === 'points') { loadPoints(); loadOverview(true); }
  if (v === 'config') loadConfig();
  if (v === 'logs') { loadOverview(true, true); loadLogs(); loadRequests(); }
  if (v === 'accounts') loadOverview(true);
}
document.querySelectorAll('.nav a').forEach(a => {
  a.onclick = e => {
    e.preventDefault();
    go(a.dataset.view);
    history.replaceState(null, '', '#' + a.dataset.view);
  };
});
addEventListener('hashchange', () => {
  const h = location.hash.slice(1);
  if (h in TITLES && h !== view) go(h);
});
function routeFromHash() {
  const hash = (location.hash || '#accounts').slice(1);
  go(hash in TITLES ? hash : 'accounts');
}

/* ── 账号池：状态口径只有 accStatus 一处（筛选 / 异常条 / 排序分组共用）── */
function coolKindLabel(kind) {
  return {
    plan_limit: '额度冷却', plan_low: '余额偏低', soft_rate: '限流冷却', risk_lock: '风控锁定', session_dead: '登录态',
    gateway: '网关', busy: '排队', not_found: '404',
  }[kind] || '冷却';
}
function accCool(s) {
  const now = Date.now() / 1000;
  const rest = Math.max(0, (s.cooldown_until || 0) - now);
  const bl = Math.max(0, (s.breaker_until || 0) - now);
  const dg = Math.max(0, (s.degrade_until || 0) - now);
  const cool = Math.max(rest, bl, dg);
  const kind = cool <= 0 ? ''
    : bl > Math.max(rest, dg) ? '熔断'
      : (dg > rest ? '连败降权' : coolKindLabel(s.cooldown_kind));
  const bucket = cool <= 0 ? '' : (cool > 60 ? 'm' + Math.ceil(cool / 60) : 's' + Math.ceil(cool));
  return { cool, kind, bucket };
}
function accStatus(s) {
  if (s.disabled) return 'off';
  if (s.paused) return 'paused';
  if (accCool(s).cool > 0) return 'cool';
  return 'ok';
}
function accRank(s) {
  const st = accStatus(s);
  return st === 'off' ? 0 : st === 'cool' ? 1 : st === 'paused' ? 2 : 3;
}
function errOf(s) {
  if (s.fail != null) return Number(s.fail) || 0;
  return Math.max(0, (Number(s.total) || 0) - (Number(s.success) || 0));
}
function agoBucket(ts) {
  if (!ts) return -1;
  const sec = Math.max(0, Date.now() / 1000 - Number(ts));
  if (sec < 3600) return Math.floor(sec / 60);
  if (sec < 86400) return 60 + Math.floor(sec / 3600);
  return 24 * 60 + Math.floor(sec / 86400);
}
// phoneKey 把手机号归一成纯数字，搜索时不带 +/空格/- 也能命中（+852… / 852… / 尾号都行）。
function phoneKey(p) { return String(p || '').replace(/[^\d]/g, ''); }
function accMatches(s) {
  if (accView.status !== 'all') {
    if (accView.status === 'issue') {
      if (accStatus(s) === 'ok') return false;
    } else if (accStatus(s) !== accView.status) return false;
  }
  if (accView.kind === 'paid' && !s.paid) return false;
  if (accView.kind === 'free' && s.paid) return false;
  const q = (accView.q || '').trim().toLowerCase();
  if (!q) return true;
  const text = [s.nickname, s.uid, s.file, s.phone, phoneKey(s.phone), s.paid ? '付费' : '普号']
    .filter(Boolean).join(' ').toLowerCase();
  return q.split(/\s+/).filter(Boolean).every(k => text.includes(k));
}
const ACC_SORTS = {
  default: (a, b) => (accRank(a) - accRank(b)) || ((parseAPITime(b.imported_at) || 0) - (parseAPITime(a.imported_at) || 0)),
  paid: (a, b) => ((b.paid ? 1 : 0) - (a.paid ? 1 : 0)) || ACC_SORTS.default(a, b),
  credits_desc: (a, b) => ((b.credits || 0) - (a.credits || 0)) || ((parseAPITime(b.imported_at) || 0) - (parseAPITime(a.imported_at) || 0)),
  credits_asc: (a, b) => ((a.credits || 0) - (b.credits || 0)) || ((parseAPITime(b.imported_at) || 0) - (parseAPITime(a.imported_at) || 0)),
  fails_desc: (a, b) => (errOf(b) - errOf(a)) || ((parseAPITime(b.imported_at) || 0) - (parseAPITime(a.imported_at) || 0)),
  success_desc: (a, b) => ((b.success || 0) - (a.success || 0)) || ((parseAPITime(b.imported_at) || 0) - (parseAPITime(a.imported_at) || 0)),
  last_used: (a, b) => (Number(b.last_used) || 0) - (Number(a.last_used) || 0),
  imported: (a, b) => (parseAPITime(b.imported_at) || 0) - (parseAPITime(a.imported_at) || 0),
  name: (a, b) => String(a.nickname || a.uid).localeCompare(String(b.nickname || b.uid), 'zh-CN'),
};
function accSortList(list) {
  const cmp = ACC_SORTS[accView.sort] || ACC_SORTS.default;
  return list.slice().sort(cmp);
}
function saveAccView() {
  try {
    localStorage.setItem(LS_ACC_VIEW, JSON.stringify({
      q: accView.q, status: accView.status, kind: accView.kind, sort: accView.sort, size: accView.size,
    }));
  } catch (e) {}
}

/* 每日 300 的待手动过验证账号表（overview.scheduler.manual_claim，uid → 原因）。
   有标记的行在签到列显示「需手动验证」并给出「过验证」按钮（内嵌浏览器）。 */
function manualClaims() {
  const sc = overviewData && overviewData.scheduler;
  const m = sc && sc.manual_claim;
  return (m && typeof m === 'object') ? m : {};
}

/* 行签名：只收「变了就必须重画这一行」的字段，绝不含秒级倒计时。
   两处倒计时按分钟桶入签名，避免每轮全表重建又把「剩余 5分30秒」冻住。 */
function accRowSig(s, maxCred) {
  const c = accCool(s);
  const total = Number(s.total) || 0;
  const pct = Math.min(100, Math.round((Number(s.credits) || 0) / maxCred * 100));
  const rate = total ? Math.round((Number(s.success) || 0) / total * 100) : -1;
  return [
    s.uid, s.nickname, s.credits, pct,
    s.checked_in === todayStr() ? 1 : 0, s.device_bound || '', s.has_refresh ? 1 : 0,
    manualClaims()[s.uid] || '',
    s.disabled ? 1 : 0, s.paused ? 1 : 0, c.kind, c.bucket,
    s.cooldown_note || '', s.last_error || '', s.in_flight || 0,
    total, s.success || 0, errOf(s), s.avg_latency_ms || 0, rate,
    agoBucket(s.last_used), s.session_dead || 0,
    expSig(s.expires_at), s.has_password ? 1 : 0, s.has_phone ? 1 : 0,
    s.phone || '', s.paid ? 1 : 0, s.paid_until || '',
  ].join('\u0001');
}
function accRowHtml(s, maxCred) {
  const { cool, kind } = accCool(s);
  let cls = '', tag;
  if (s.disabled) { cls = 'off'; tag = '<span class="tag bad">已禁用</span>'; }
  else if (s.paused) { cls = 'off'; tag = '<span class="tag warn">已暂停选号</span>'; }
  else if (cool > 0) { cls = 'cool'; tag = '<span class="tag warn">' + esc(kind) + ' · ' + dur(cool) + '</span>'; }
  else tag = '<span class="tag ok">可用</span>';
  const extra = [];
  if (s.session_dead > 0) {
    extra.push('<span class="tag bad" title="连续登录态失效 ' + s.session_dead + ' 次（达 3 次自动禁用），需重新登录或续期">登录态失效×' + s.session_dead + '</span>');
  }
  const noteText = (cool > 0 && s.cooldown_note) ? s.cooldown_note : '';
  const errText = (!noteText && s.last_error) ? s.last_error : '';
  const noteHtml = noteText ? '<div class="hint">' + esc(noteText) + '</div>'
    : errText ? '<div class="hint" title="' + esc(errText) + '">' + esc(String(errText).slice(0, 48)) + '</div>' : '';
  const signed = s.checked_in === todayStr();
  const manualNote = manualClaims()[s.uid] || '';
  const checkin = signed
    ? '<span class="tag ok">已签</span>'
    : manualNote
      ? '<span class="tag warn" title="' + esc(manualNote) + '">需手动验证</span>'
      : s.device_bound === 'unbound'
        ? '<span class="tag warn" title="上游只给已绑定可信设备的账号发每日积分；需在官方客户端登录一次完成绑定，或在账号行点「补绑设备」">未绑设备</span>'
        : '<span class="tag mute">未签</span>';
  const pct = Math.min(100, Math.round((Number(s.credits) || 0) / maxCred * 100));
  const total = Number(s.total) || 0;
  const okN = Number(s.success) || 0;
  const failN = errOf(s);
  const rate = total ? Math.round(okN / total * 100) + '%' : '—';
  const lat = fmtMs(s.avg_latency_ms);
  const usageTitle = '请求 ' + total + ' 次 · 成功率 ' + rate + ' · 平均延迟 ' + (lat === '—' ? '—' : lat);
  const acts = [];
  if (manualNote && !signed) {
    acts.push('<button class="xs primary" data-a="manual-claim" data-u="' + esc(s.uid) +
      '" title="' + esc(manualNote) + '">过验证</button>');
  }
  acts.push('<button class="xs ghost" data-a="checkin" data-u="' + esc(s.uid) + '"' +
    (signed ? ' title="今日已签到；点击可重新签到并刷新余额"' : '') + '>' + (signed ? '已签' : '签到') + '</button>');
  acts.push('<button class="xs ghost" data-a="balance" data-u="' + esc(s.uid) + '" title="刷新余额">余额</button>');
  acts.push('<button class="xs ghost" data-a="set-password" data-u="' + esc(s.uid) + '" title="用账号当前票据设置登录密码；设好后可用手机号+密码登录，免再接码">设密码</button>');
  if (s.disabled) {
    acts.push('<button class="xs primary" data-a="enable" data-u="' + esc(s.uid) + '">启用</button>');
  } else if (s.paused) {
    acts.push('<button class="xs primary" data-a="resume" data-u="' + esc(s.uid) + '">恢复</button>');
  } else if (cool > 0) {
    acts.push('<button class="xs primary" data-a="revive" data-u="' + esc(s.uid) + '" title="清掉冷却与熔断计数">解冻</button>');
  } else {
    acts.push('<button class="xs ghost" data-a="pause" data-u="' + esc(s.uid) + '" title="临时退出选号，签到 / 续期照常">暂停</button>');
  }
  if (!s.disabled) {
    acts.push('<button class="xs ghost" data-a="disable" data-u="' + esc(s.uid) + '" title="不参与选号，但仍会签到 / 续期；点「启用」恢复">禁用</button>');
  }
  acts.push('<button class="xs ghost danger" data-a="remove" data-u="' + esc(s.uid) + '">移除</button>');
  const credTitle = '剩余 ' + fmtNum(s.credits || 0) + '（池内最高 ' + fmtNum(maxCred) + '）';
  const renewHint = s.has_refresh ? ''
    : (!s.has_phone ? ' · 无续期令牌'
      : (s.has_password ? ' · 密码续期' : ' · 自动设密'));
  const renewTitle = s.has_refresh ? ''
    : (!s.has_phone ? '无手机号，到期后需重新登录或验证码登录'
      : (s.has_password ? '到期前自动用手机号+密码重登换新票' : '到期前自动设置登录密码（落盘固化）并密码重登换新票'));
  // 账号列：手机号做主标识（昵称重名率太高，十几个 RaccoonLiam 根本分不清），
  // 昵称 + uid 退到第二行；付费号带「付费」标签，普号标「普号」。
  const phone = String(s.phone || '').trim();
  const kindTag = s.paid
    ? '<span class="tag pay" title="付费会员' + (s.paid_until ? ' · 到期 ' + esc(String(s.paid_until).slice(0, 10)) : '') + '">付费</span>'
    : '<span class="tag mute" title="普通账号（非付费会员）">普号</span>';
  const whoMain = phone ? esc(phone)
    : (s.nickname ? esc(s.nickname) : '<span style="color:var(--ink-3)">未命名</span>');
  const whoSub = (phone && s.nickname ? esc(s.nickname) + ' · ' : '') + esc(s.uid) + renewHint;
  return '<tr class="' + cls + '" data-uid="' + esc(s.uid) + '" title="uid: ' + esc(s.uid) + (phone ? ' · 手机号 ' + esc(phone) : '') + (s.file ? ' · ' + esc(s.file) : '') + '">' +
    '<td class="mark" aria-hidden="true"><i></i></td>' +
    '<td class="who"><div class="nm">' + kindTag + '<span class="ph">' + whoMain + '</span></div>' +
      '<div class="id" title="' + esc(renewTitle) + '">' + whoSub + '</div></td>' +
    '<td>' + tag + (extra.length ? ' ' + extra.join(' ') : '') + noteHtml + '</td>' +
    '<td>' + checkin + '</td>' +
    '<td class="cred" title="' + esc(credTitle) + '"><div class="n">' + fmtNum(s.credits || 0) + '</div>' +
      '<div class="bar"><i style="width:' + pct + '%"></i></div></td>' +
    '<td class="num">' + okN + ' <span style="color:var(--ink-3)">/</span> <span style="color:var(--bad)">' + failN + '</span></td>' +
    '<td class="num">' + (s.in_flight || 0) + '</td>' +
    '<td class="num usage-cell" title="' + esc(usageTitle) + '"><span class="usage-line" aria-label="' + esc(usageTitle) + '">' +
      '<span class="usage-item usage-count"><b>' + total + '</b><em>次</em></span>' +
      '<span class="usage-item usage-latency"><b>' + lat + '</b></span>' +
      '<span class="usage-item usage-rate"><b>' + rate + '</b></span>' +
    '</span></td>' +
    '<td class="num" style="color:var(--ink-3)" title="' + (s.last_used ? esc(fmtLocalDateTime(s.last_used * 1000)) : '还没使用过') + '">' + agoSec(s.last_used) + '</td>' +
    '<td class="num exp-cell">' + expiryCell(s.expires_at) + '</td>' +
    '<td class="acts">' + acts.join('') + '</td>' +
    '</tr>';
}
function trFromHtml(html) {
  const tpl = document.createElement('template');
  tpl.innerHTML = html;
  return tpl.content.firstElementChild;
}
function renderAccStatusChips(all) {
  const box = $('accStatusChips');
  if (!box) return;
  const n = { all: all.length, issue: 0, ok: 0, cool: 0, paused: 0, off: 0 };
  all.forEach(s => { const st = accStatus(s); n[st]++; if (st !== 'ok') n.issue++; });
  const sig = ACC_STATUS.map(k => k + n[k]).join('|') + '|' + accView.status;
  if (box.dataset.sig === sig) return;
  box.dataset.sig = sig;
  box.innerHTML = ACC_STATUS.map(k =>
    '<button class="xs chip' + (accView.status === k ? ' on' : '') + '" data-filter="' + k + '" type="button">' +
      esc(ACC_STATUS_LABEL[k]) + '<span class="n">' + n[k] + '</span></button>').join('');
}
/* 账号类型 chips：付费 / 普号分开看（与状态筛选叠加，互不干扰）。 */
function renderAccKindChips(all) {
  const box = $('accKindChips');
  if (!box) return;
  const paid = all.filter(s => s.paid).length;
  const n = { all: all.length, paid: paid, free: all.length - paid };
  const sig = ACC_KINDS.map(k => k + n[k]).join('|') + '|' + accView.kind;
  if (box.dataset.sig === sig) return;
  box.dataset.sig = sig;
  box.innerHTML = ACC_KINDS.map(k =>
    '<button class="xs chip' + (accView.kind === k ? ' on' : '') + '" data-kind="' + k + '" type="button">' +
      esc(ACC_KIND_LABEL[k]) + '<span class="n">' + n[k] + '</span></button>').join('');
}
function renderAlertBar(accounts) {
  const bar = $('alertBar');
  if (!bar) return;
  const n = { off: 0, cool: 0, paused: 0 };
  (accounts || []).forEach(s => {
    const st = accStatus(s);
    if (st === 'off' || st === 'cool' || st === 'paused') n[st]++;
  });
  const total = n.off + n.cool + n.paused;
  if (!total) { bar.hidden = true; return; }
  bar.hidden = false;
  bar.classList.toggle('sev-bad', n.off > 0);
  const dot = $('alertDot');
  if (dot) { dot.classList.toggle('bad', n.off > 0); dot.classList.toggle('warn', n.off === 0); }
  $('alertText').textContent = total + ' 个号需处理';
  const chips = [];
  if (n.cool) chips.push('<button class="xs chip' + (accView.status === 'cool' ? ' on' : '') + '" data-filter="cool" type="button">冷却<span class="n">' + n.cool + '</span></button>');
  if (n.paused) chips.push('<button class="xs chip' + (accView.status === 'paused' ? ' on' : '') + '" data-filter="paused" type="button">暂停<span class="n">' + n.paused + '</span></button>');
  if (n.off) chips.push('<button class="xs chip' + (accView.status === 'off' ? ' on' : '') + '" data-filter="off" type="button">已禁用<span class="n">' + n.off + '</span></button>');
  const html = chips.join('');
  const box = $('alertChips');
  if (box && box.dataset.sig !== html) { box.innerHTML = html; box.dataset.sig = html; }
}
function renderAccPager(total, pages, start, shown) {
  const info = $('accPageInfo'), num = $('accPageNum'), prev = $('accPrev'), next = $('accNext');
  if (info) info.textContent = total ? '第 ' + (start + 1) + '–' + (start + shown) + ' 条 · 共 ' + total + ' 条' : '共 0 条';
  if (num) num.textContent = pages > 1 ? accView.page + ' / ' + pages : '';
  if (prev) prev.disabled = accView.page <= 1;
  if (next) next.disabled = accView.page >= pages;
}
function syncAccControls() {
  const q = $('accQ');
  if (q && q.value.trim() !== accView.q) q.value = accView.q;
  const box = $('accSearch');
  if (box) box.classList.toggle('has-q', !!accView.q);
  if ($('accSort')) $('accSort').value = accView.sort;
  if ($('accSize')) $('accSize').value = String(accView.size);
}
function linkStatFilters() {
  const map = { all: 'all', ok: 'ok', cool: 'cool', off: 'off', paused: 'paused' };
  document.querySelectorAll('.stats .stat[data-filter]').forEach(tile => {
    if (!tile.dataset.linked) {
      tile.dataset.linked = '1';
      tile.classList.add('linked');
      tile.setAttribute('role', 'button');
      tile.setAttribute('tabindex', '0');
      const f = tile.dataset.filter;
      const desc = { all: '全部', ok: '可用', cool: '冷却', off: '已禁用', paused: '已暂停选号' }[f] || f;
      tile.title = '点击只看' + desc + '账号';
      const act = () => {
        const want = map[f] || 'all';
        setAccFilter(want !== 'all' && accView.status === want ? 'all' : want);
      };
      tile.addEventListener('click', act);
      tile.addEventListener('keydown', e => {
        if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); act(); }
      });
    }
    const f = map[tile.dataset.filter] || 'all';
    const on = f !== 'all' && accView.status === f;
    tile.classList.toggle('on', on);
    tile.setAttribute('aria-pressed', on ? 'true' : 'false');
  });
}
function markZeroStats() {
  ['sTotal', 'sHealthy', 'sCooling', 'sDisabled', 'sPaused', 'sCredits', 'sPaid', 'sSticky'].forEach(id => {
    const el = $(id);
    if (!el) return;
    const tile = el.closest('.stat');
    if (!tile) return;
    const raw = (el.textContent || '').trim();
    const parts = raw.split('/').map(x => x.replace(/[^\d.]/g, '')).filter(Boolean);
    const allZero = raw === '-' || raw === '—' || raw === '0' || (parts.length > 0 && parts.every(x => Number(x) === 0));
    tile.classList.toggle('zero', allZero);
  });
}
const ACC_SEP_KEY = '__sep__';
function accSepHtml(n) {
  return '<tr class="acc-sep" data-uid="' + ACC_SEP_KEY + '"><td colspan="11">其余 ' + n + ' 个号</td></tr>';
}
function renderAccounts(list) {
  linkStatFilters();
  const tb = $('accBody');
  if (!tb) return;
  const all = list || [];
  const maxCred = Math.max(1, ...all.map(s => Number(s.credits) || 0));
  // 过滤 → 排序 → 分页，顺序不能换：先分页再排序会让「第 2 页」的含义随排序漂移。
  const shown = all.filter(accMatches);
  const ranked = accSortList(shown);
  const total = ranked.length;
  const size = accView.size > 0 ? accView.size : Math.max(1, total);
  const pages = Math.max(1, Math.ceil(total / size));
  if (accView.page > pages) accView.page = pages;
  if (accView.page < 1) accView.page = 1;
  const start = (accView.page - 1) * size;
  const pageRows = ranked.slice(start, start + size);

  renderAccStatusChips(all);
  renderAccKindChips(all);
  renderAccPager(total, pages, start, pageRows.length);
  renderAlertBar(all);
  syncAccControls();

  if (!pageRows.length) {
    accRows.clear();
    tb.innerHTML = all.length
      ? '<tr><td colspan="11"><div class="empty"><div class="big">没有匹配的账号</div>' +
        '当前筛选下 ' + all.length + ' 个号里没有命中的。' +
        ' <button class="xs ghost" data-filter="all" type="button">清除全部筛选</button></div></td></tr>'
      : '<tr><td colspan="11"><div class="empty"><div class="big">账号池是空的</div>' +
        '点右上角「添加账号」导入凭证，或用「客户端目录」「手机号」登录。' +
        '<div class="empty-act"><button class="xs primary" data-add-acc="1" type="button">添加账号</button></div></div></td></tr>';
    return;
  }
  const abnN = ranked.reduce((n, x) => n + (accRank(x) < 3 ? 1 : 0), 0);
  const sepN = (accView.sort === 'default' && accView.status === 'all' && !accView.q &&
    size >= total && abnN > 0 && abnN < ranked.length) ? ranked.length - abnN : 0;
  const items = [];
  pageRows.forEach((s, i) => {
    items.push({ key: s.uid, sig: accRowSig(s, maxCred), html: () => accRowHtml(s, maxCred) });
    if (sepN && i === abnN - 1) items.push({ key: ACC_SEP_KEY, sig: ACC_SEP_KEY + ':' + sepN, html: () => accSepHtml(sepN) });
  });
  if (!accRows.size) {
    tb.innerHTML = items.map(it => it.html()).join('');
    items.forEach((it, i) => accRows.set(it.key, { el: tb.children[i], sig: it.sig }));
    return;
  }
  const seen = new Set(items.map(it => it.key));
  for (const [key, row] of accRows) {
    if (seen.has(key)) continue;
    row.el.remove();
    accRows.delete(key);
  }
  let cursor = tb.firstElementChild;
  for (const it of items) {
    let row = accRows.get(it.key);
    const atCursor = !!row && row.el === cursor;
    if (!row) {
      row = { el: trFromHtml(it.html()), sig: it.sig };
      accRows.set(it.key, row);
    } else if (row.sig !== it.sig) {
      const fresh = trFromHtml(it.html());
      row.el.replaceWith(fresh);
      row.el = fresh;
      row.sig = it.sig;
    }
    if (atCursor) cursor = row.el.nextElementSibling;
    else tb.insertBefore(row.el, cursor);
  }
  while (cursor) { const next = cursor.nextElementSibling; cursor.remove(); cursor = next; }
}
function setAccFilter(f) {
  if (f !== 'all' && ACC_STATUS.indexOf(f) < 0) f = 'all';
  accView.status = f;
  if (f === 'all') {
    accView.q = '';
    const q = $('accQ');
    if (q) q.value = '';
  }
  accView.page = 1;
  saveAccView();
  const accounts = (overviewData && overviewData.accounts) || [];
  renderAccounts(accounts);
  renderAlertBar(accounts);
}

/* 账号表事件委托（行是增量重建的，事件挂在 tbody 上不会丢） */
if ($('accBody')) {
  $('accBody').addEventListener('click', async ev => {
    const filterBtn = ev.target.closest('[data-filter]');
    if (filterBtn) { setAccFilter(filterBtn.getAttribute('data-filter')); return; }
    const addBtn = ev.target.closest('[data-add-acc]');
    if (addBtn) { openAdd(); return; }
    const b = ev.target.closest('button[data-a]');
    if (!b) return;
    const u = b.dataset.u, a = b.dataset.a;
    if (a === 'remove' && !confirm('确定移除账号 ' + u + '？凭证会备份到 auths/removed/')) return;
    if (a === 'disable' && !confirm('禁用后该账号不再参与选号（保活 / 签到仍照常），需手动启用才能恢复。确认禁用？')) return;
    if (a === 'set-password') {
      const acc = ((overviewData && overviewData.accounts) || []).find(x => x.uid === u);
      openSetPassword(u, acc && acc.nickname);
      return;
    }
    if (a === 'manual-claim') { openManualClaim(u); return; }
    b.disabled = true;
    try {
      if (a === 'checkin') {
        const r = await api('accounts/' + encodeURIComponent(u) + '/checkin', { method: 'POST', timeoutMs: 200000 });
        const kind = r.status === 'failed' ? 'err' : (r.status === 'ok' || r.status === 'already') ? 'ok' : 'warn';
        toast('签到：' + (r.status || '?') + ' — ' + (r.message || ''), kind);
        if (r.status === 'manual') {
          toast('自动过验证失败，需要你在内嵌浏览器里手动完成安全验证', 'warn');
          await openManualClaim(u);
        }
      } else if (a === 'balance') {
        const r = await api('accounts/' + encodeURIComponent(u) + '/balance', { method: 'POST' });
        toast('余额 ' + fmtNum(r.remain) + ' 分（每日 ' + fmtNum(r.daily) + ' / 奖励 ' + fmtNum(r.reward) + '）', 'ok');
      } else if (a === 'enable') {
        await api('accounts/' + encodeURIComponent(u) + '/enable', { method: 'POST' });
        toast('已启用', 'ok');
      } else if (a === 'resume') {
        await api('accounts/' + encodeURIComponent(u) + '/resume', { method: 'POST' });
        toast('已恢复选号', 'ok');
      } else if (a === 'revive') {
        await api('accounts/' + encodeURIComponent(u) + '/revive', { method: 'POST' });
        toast('已解冻', 'ok');
      } else if (a === 'pause') {
        await api('accounts/' + encodeURIComponent(u) + '/pause', { method: 'POST' });
        toast('已暂停选号（签到 / 续期照常）', 'ok');
      } else if (a === 'disable') {
        await api('accounts/' + encodeURIComponent(u) + '/disable', { method: 'POST' });
        toast('已禁用', 'ok');
      } else if (a === 'remove') {
        await api('accounts/' + encodeURIComponent(u) + '/remove', { method: 'POST' });
        toast('已移除', 'ok');
      }
    } catch (e) {
      if (!/密钥无效/.test(e.message || '')) toast(e.message, 'err');
    } finally {
      b.disabled = false;
      loadOverview(true);
    }
  });
}
if ($('accStatusChips')) {
  $('accStatusChips').addEventListener('click', ev => {
    const chip = ev.target.closest('[data-filter]');
    if (!chip) return;
    const f = chip.getAttribute('data-filter');
    setAccFilter(f === 'all' ? 'all' : (accView.status === f ? 'all' : f));
  });
}
if ($('alertChips')) {
  $('alertChips').addEventListener('click', ev => {
    const chip = ev.target.closest('[data-filter]');
    if (!chip) return;
    const f = chip.getAttribute('data-filter');
    setAccFilter(accView.status === f ? 'all' : f);
  });
}
if ($('accKindChips')) {
  $('accKindChips').addEventListener('click', ev => {
    const chip = ev.target.closest('[data-kind]');
    if (!chip) return;
    const k = chip.getAttribute('data-kind');
    accView.kind = (ACC_KINDS.indexOf(k) >= 0 && accView.kind !== k) ? k : 'all';
    accView.page = 1;
    saveAccView();
    const accounts = (overviewData && overviewData.accounts) || [];
    renderAccounts(accounts);
  });
}
let accQTimer = null;
if ($('accQ')) $('accQ').oninput = () => {
  clearTimeout(accQTimer);
  accQTimer = setTimeout(() => {
    accView.q = ($('accQ') ? $('accQ').value : '').trim();
    accView.page = 1;
    saveAccView();
    const accounts = (overviewData && overviewData.accounts) || [];
    renderAccounts(accounts);
    const box = $('accSearch');
    if (box) box.classList.toggle('has-q', !!accView.q);
  }, 120);
};
if ($('accQClear')) $('accQClear').onclick = () => {
  if ($('accQ')) { $('accQ').value = ''; $('accQ').dispatchEvent(new Event('input')); $('accQ').focus(); }
};
if ($('accSort')) $('accSort').onchange = () => { accView.sort = $('accSort').value; accView.page = 1; saveAccView(); renderAccounts((overviewData && overviewData.accounts) || []); };
if ($('accSize')) $('accSize').onchange = () => { accView.size = Number($('accSize').value) || 0; accView.page = 1; saveAccView(); renderAccounts((overviewData && overviewData.accounts) || []); };
if ($('accPrev')) $('accPrev').onclick = () => { if (accView.page > 1) { accView.page--; renderAccounts((overviewData && overviewData.accounts) || []); } };
if ($('accNext')) $('accNext').onclick = () => {
  const all = (overviewData && overviewData.accounts) || [];
  const total = all.filter(accMatches).length;
  const size = accView.size > 0 ? accView.size : Math.max(1, total);
  const pages = Math.max(1, Math.ceil(total / size));
  if (accView.page < pages) { accView.page++; renderAccounts(all); }
};

/* ── 调度器展示 ───────────────────────────────────────────────────── */
function renderScheduler(sc, sess) {
  const tb = $('schedBody'), note = $('schedNote');
  if (!tb) return;
  if (!sc || !sc.config) {
    tb.innerHTML = '<tr><td colspan="3"><div class="empty">调度器未启用</div></td></tr>';
    if (note) note.textContent = '';
    return;
  }
  const cfg = sc.config || {}, res = sc.results || {};
  const hours = arr => (arr || []).map(h => String(h).padStart(2, '0') + ':00').join(' / ') || '—';
  const keepalive = (cfg.KeepaliveHours || []).length >= 24 ? '每小时' : hours(cfg.KeepaliveHours);
  const renewText = cfg.TokenRenewEnabled === false
    ? ' · 密码续期已关闭'
    : ' · 密码续期：到期前 ' + (Number(cfg.TokenRenewDays) || 3) + ' 天';
  const rows = [
    ['签到', (cfg.CheckinEnabled ? '开启 · ' + hours(cfg.CheckinHours) : '已关闭') +
      ' · 自动领每日 300：' + (cfg.DailyClaimEnabled === false ? '关（仅观测流水）' : '开（每小时自动补领/重试）'), res.checkin],
    ['自动领积分', cfg.DailyClaimEnabled === false ? '新人礼自动补领' : '每小时自动补领每日 300 + 新人礼', res.points],
    ['冬季打卡', cfg.WinterCheckinEnabled ? '开启 · ' + hours(cfg.WinterCheckinHours) : '已关闭', res.winter],
    ['保活续期', (cfg.KeepaliveEnabled ? '开启 · ' + keepalive : '已关闭') + renewText, res.keepalive],
    ['余额刷新', cfg.BalanceRefreshEnabled === false ? '已关闭' : '每 ' + (Number(cfg.BalanceRefreshMinutes) || 5) + ' 分钟', res.balance],
  ];
  tb.innerHTML = rows.map(([name, cfgText, r]) => {
    let cell;
    if (!r) cell = '<span class="muted">还没跑过</span>';
    else {
      const bits = [(r.ok || 0) + ' 成功', (r.skipped || 0) + ' 跳过', (r.failed || 0) + ' 失败'];
      if (r.manual) bits.push(r.manual + ' 需手动验证');
      cell = esc(bits.join(' / ')) + (r.ended_at ? ' <span class="muted">· ' + esc(fmtTime(r.ended_at)) + '</span>' : '');
    }
    return '<tr><td>' + esc(name) + '</td><td>' + esc(cfgText) + '</td><td class="num">' + cell + '</td></tr>';
  }).join('');
  const extra = [];
  if (cfg.IncludeDisabled) extra.push('含已禁用账号');
  if (cfg.NewAccountGraceDays) extra.push('新号静默 ' + cfg.NewAccountGraceDays + ' 天');
  if (cfg.Concurrency) extra.push('并发 ' + cfg.Concurrency);
  if (sess && sess.enabled) extra.push('粘性绑定 ' + (sess.bindings || 0) + ' · 命中 ' + Math.round((sess.hit_rate || 0) * 100) + '%');
  if (note) note.textContent = extra.join(' · ');
}

/* ── 总览加载 ─────────────────────────────────────────────────────── */
async function loadOverview(quiet, metricsOnly) {
  try {
    const d = await api('overview');
    overviewData = d;
    const counts = d.counts || {};
    const accounts = d.accounts || [];
    // 状态计数统一走 accStatus()：与筛选 chips / 异常汇总条 / 排序分组同一口径。
    // 后端 counts.cooling 把暂停号也算进冷却，直接展示会和下方 chips 对不上。
    const byStatus = { ok: 0, cool: 0, paused: 0, off: 0 };
    accounts.forEach(a => { byStatus[accStatus(a)]++; });
    if ($('sTotal')) $('sTotal').textContent = String(accounts.length);
    if ($('sHealthy')) $('sHealthy').textContent = String(byStatus.ok);
    if ($('sCooling')) $('sCooling').textContent = String(byStatus.cool);
    if ($('sDisabled')) $('sDisabled').textContent = String(byStatus.off);
    if ($('sPaused')) $('sPaused').textContent = String(byStatus.paused);
    const remSum = accounts.reduce((a, s) => a + (Number(s.credits) || 0), 0);
    if ($('sCredits')) {
      $('sCredits').textContent = fmtCredShort(remSum);
      $('sCredits').parentNode.title = '剩余 ' + fmtNum(remSum) + ' 分（' + accounts.length + ' 个号）';
    }
    if ($('sPaid')) {
      const paidAccs = accounts.filter(a => a.paid);
      const paidSum = paidAccs.reduce((a, s) => a + (Number(s.credits) || 0), 0);
      $('sPaid').textContent = String(paidAccs.length);
      $('sPaid').parentNode.title = '付费会员 ' + paidAccs.length + ' 个（剩余 ' + fmtNum(paidSum) +
        ' 分）· 普号 ' + (accounts.length - paidAccs.length) + ' 个；点筛选可只看付费号';
    }
    if ($('sSticky')) {
      const sess = d.session || {};
      $('sSticky').textContent = sess.enabled ? String(sess.bindings || 0) : '—';
      $('sSticky').parentNode.title = sess.enabled
        ? '绑定 ' + (sess.bindings || 0) + ' 个会话 · 命中率 ' + Math.round((sess.hit_rate || 0) * 100) + '%'
        : '会话粘性未启用';
    }
    markZeroStats();
    if ($('navVer')) {
      // version.String() 从 v0.1.x 起已带 v 前缀；前端别再拼一个，否则面板显示 vv0.1.74。
      const ver = String(d.version || '').trim();
      const label = !ver ? 'dev' : ((/^v\d/i.test(ver) || /^dev/i.test(ver)) ? ver : 'v' + ver);
      $('navVer').textContent = label;
      $('navVer').title = '网关 / 面板版本 ' + label;
      if ($('topVer')) {
        $('topVer').textContent = label;
        $('topVer').title = '网关 / 面板版本 ' + label;
      }
    }
    if ($('navState')) {
      $('navState').textContent = byStatus.ok > 0 ? '服务正常' : (accounts.length ? '无可用账号' : '待添加账号');
    }
    if ($('navPulse')) {
      $('navPulse').className = 'pulse' + (byStatus.ok > 0 ? '' : (accounts.length ? ' warn' : ' bad'));
    }
    if ($('accNote')) $('accNote').textContent = (counts.in_flight || 0) > 0 ? '在途 ' + counts.in_flight : '';
    if ($('subMeta')) $('subMeta').textContent = '运行 ' + fmtUptime(d.uptime_s || 0);
    if (!metricsOnly) {
      renderAccounts(accounts);
      renderAlertBar(accounts);
      renderScheduler(d.scheduler, d.session);
    }
  } catch (e) {
    if (!quiet && !/密钥无效/.test(e.message || '')) toast(e.message, 'err');
  }
}

/* ── 批量任务 ─────────────────────────────────────────────────────── */
async function batchAction(btn, path, name, timeoutMs) {
  if (!confirm('执行「' + name + '」？账号多时可能需要一两分钟。')) return;
  const old = btn.textContent;
  btn.disabled = true;
  btn.textContent = '执行中…';
  try {
    if (path === 'accounts/bind-device-all') {
      const r = await api(path, { method: 'POST' });
      const list = r.results || [];
      const skipped = list.filter(x => x.skipped).length;
      const failed = list.filter(x => x.error).length;
      const already = list.filter(x => x.note).length;
      const extra = already ? '（' + already + ' 个此前已绑定，已同步本地状态）' : '';
      toast('补绑完成：成功 ' + (r.ok || 0) + ' / 已绑跳过 ' + skipped + ' / 失败 ' + failed + extra, failed ? 'warn' : 'ok');
      if (failed) console.warn('补绑失败详情:', list.filter(x => x.error));
    } else {
      const r = await api(path, { method: 'POST', timeoutMs: timeoutMs || API_POST_TIMEOUT_MS });
      const manual = Number(r.manual) || 0;
      toast('完成：成功 ' + (r.ok || 0) + ' / 跳过 ' + (r.skipped || 0) + ' / 失败 ' + (r.failed || 0) +
        (manual ? '（其中 ' + manual + ' 个需手动过验证）' : ''), r.failed ? 'warn' : 'ok');
    }
    await loadOverview(true);
  } catch (e) {
    if (!/密钥无效/.test(e.message || '')) toast(e.message, 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
}
if ($('btnCheckinAll')) $('btnCheckinAll').onclick = e => batchAction(e.currentTarget, 'checkin_all', '全部签到');
if ($('btnWinterAll')) $('btnWinterAll').onclick = e => batchAction(e.currentTarget, 'winter_all', '冬季打卡', 1300000);
if ($('btnKeepaliveAll')) $('btnKeepaliveAll').onclick = e => batchAction(e.currentTarget, 'keepalive_all', '保活续期');
if ($('btnBalanceAll')) $('btnBalanceAll').onclick = e => batchAction(e.currentTarget, 'balance_all', '刷新余额');
if ($('btnBindDeviceAll')) $('btnBindDeviceAll').onclick = e => batchAction(e.currentTarget, 'accounts/bind-device-all', '补填可信设备');

/* ── 模型目录 ─────────────────────────────────────────────────────── */
function isFreeModel(m) {
  return m.billing_status === 'limited_free' || m.credits === 'x0';
}
function hasPromoModel(m) {
  return isFreeModel(m) || !!m.free_note || (!!m.base_credits && m.base_credits !== m.credits);
}
function mdSearchText(m) {
  return [m.id, m.name, (m.aliases || []).join(' '), m.category, m.free_note].filter(Boolean).join(' ').toLowerCase();
}
function mdMatch(m, f) {
  f = f || mdFilter;
  if (f.promo === 'free' && !isFreeModel(m)) return false;
  if (f.promo === 'promo' && !hasPromoModel(m)) return false;
  if (f.promo === 'discount' && !(hasPromoModel(m) && !isFreeModel(m))) return false;
  if (f.cap === 'default' && !m.default) return false;
  if (f.cap === 'reasoning' && !m.reasoning) return false;
  if (f.cap === 'vision' && !m.vision) return false;
  if (f.cap === 'unlisted' && !m.unlisted) return false;
  if (f.cap === 'hidden' && !m.hidden) return false;
  if (f.q) {
    const text = mdSearchText(m);
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) if (!text.includes(kw)) return false;
  }
  return true;
}
function mdRateOf(m) {
  const n = parseFloat(String(m.credits || '').replace('x', ''));
  return Number.isFinite(n) ? n : 999;
}
function mdSortList(list, f) {
  const arr = list.slice();
  if (!f || f.sort === 'default') return arr;
  if (f.sort === 'rate') return arr.sort((a, b) => mdRateOf(a) - mdRateOf(b) || String(a.id).localeCompare(String(b.id)));
  if (f.sort === 'context') return arr.sort((a, b) => (b.context_length || 0) - (a.context_length || 0));
  if (f.sort === 'output') return arr.sort((a, b) => (b.max_output_tokens || 0) - (a.max_output_tokens || 0));
  if (f.sort === 'name') return arr.sort((a, b) => String(a.id).localeCompare(String(b.id)));
  return arr;
}
function mdRateCell(m) {
  if (isFreeModel(m)) {
    return '<span class="tag ok">限时免费</span>' + (m.base_credits ? ' <s style="color:var(--ink-3)">' + esc(m.base_credits) + '</s>' : '');
  }
  return m.credits ? '<span class="num">' + esc(m.credits) + '</span>' : '—';
}
function mdRowHtml(m) {
  const tags = [];
  if (m.image) tags.push('<span class="tag ok">生图</span>');
  if (m.orphan) tags.push('<span class="tag warn" title="目标不在当前上游目录，可能已下线或改名；调用会被网关拒绝">目录外</span>');
  if (m.default) tags.push('<span class="tag ok">默认</span>');
  if (m.reasoning) tags.push('<span class="tag mute">思考</span>');
  if (m.vision) tags.push('<span class="tag mute">视觉</span>');
  if (m.category && !m.image) tags.push('<span class="tag mute">' + esc(m.category) + '</span>');
  if (m.unlisted) tags.push('<span class="tag warn" title="上游目录未在官网选择器里展示，但实测可调用">上游未列出</span>');
  if (m.hidden) tags.push('<span class="tag bad">已拉黑</span>');
  const aliases = (m.aliases || []).map(a =>
    '<button class="tag alias" type="button" data-copy="' + esc(a) + '" title="点击复制别名">' + esc(a) + '</button>').join(' ');
  const stats = [];
  if (m.recent_ms) stats.push('<span title="最近成功对话请求的中位耗时（实时统计）">' + fmtDur(m.recent_ms) + '</span>');
  if (m.recent_failures) stats.push('<span class="tag bad" title="最近窗口内该模型的失败 / 超时次数">失败 ' + m.recent_failures + '</span>');
  const freeNote = m.free_note ? '<div class="hint">' + esc(m.free_note) + '</div>' : '';
  return '<tr>' +
    '<td class="mark" aria-hidden="true"><i></i></td>' +
    '<td class="who" title="' + esc(m.name || '') + '"><div class="nm"><span class="mid md-copy" data-copy="' + esc(m.id) + '" title="点击复制模型 ID">' + esc(m.id) + '</span></div>' +
      (m.name ? '<div class="id">' + esc(m.name) + '</div>' : '') + freeNote + '</td>' +
    '<td class="num">' + mdRateCell(m) + '</td>' +
    '<td class="tags-cell">' + (tags.join(' ') || '<span class="muted">—</span>') + '</td>' +
    '<td class="num">' + fmtLen(m.context_length) + '</td>' +
    '<td class="num">' + fmtLen(m.max_output_tokens) + '</td>' +
    '<td class="efs" style="white-space:normal">' + (aliases || '<span class="muted">—</span>') + '</td>' +
    '<td class="num">' + (stats.join(' ') || '<span class="muted">—</span>') + '</td>' +
    '</tr>';
}
function groupOrphans(orphans) {
  const by = {};
  (orphans || []).forEach(o => { (by[o.target] = by[o.target] || []).push(o.alias); });
  return by;
}
function renderModels() {
  const tb = $('mdBody');
  if (!tb) return;
  const filtered = mdSortList(mdAll.filter(m => mdMatch(m)), mdFilter);
  const rows = filtered.map(mdRowHtml);
  // 目录外别名目标：只有不筛价格/能力时才展示（没有倍率与能力信息，硬筛会误伤）。
  const q = (mdFilter.q || '').trim().toLowerCase();
  if (!mdFilter.promo && !mdFilter.cap) {
    const byTarget = groupOrphans(mdOrphans);
    Object.keys(byTarget).sort().forEach(target => {
      const aliases = byTarget[target].slice().sort();
      if (q && !((target + ' ' + aliases.join(' ')).toLowerCase().includes(q))) return;
      rows.push(mdRowHtml({
        id: target, orphan: true, name: '别名指向的目标不在当前上游目录（可能已下线或改名），调用会被网关拒绝；请更新或删除该重定向',
        aliases, context_length: 0, max_output_tokens: 0,
      }));
    });
    if (mdImage.length && (!q || ('生图 images ' + mdImage.join(' ')).toLowerCase().includes(q))) {
      const [main, ...rest] = mdImage;
      rows.push(mdRowHtml({
        id: main, image: true,
        name: '文生图 POST /v1/images/generations；图生图 POST /v1/images/edits（上游忽略 model，真正生效的是 size 与 quality）',
        aliases: rest, context_length: 0, max_output_tokens: 0,
      }));
    }
  }
  tb.innerHTML = rows.length ? rows.join('')
    : '<tr><td colspan="8"><div class="empty">' + (mdAll.length ? '没有符合当前筛选条件的模型' : '目录为空（上游不可达？点「从上游刷新」重试）') + '</div></td></tr>';

  if ($('mdNote')) {
    const defMissing = !!mdDefault && mdAll.length > 0 &&
      !mdAll.some(m => String(m.id || '').toLowerCase() === mdDefault.toLowerCase());
    const defText = mdDefault ? ' · 默认模型 ' + mdDefault + (defMissing ? '（不在当前目录，请更新配置）' : '') : '';
    $('mdNote').textContent = mdRefreshedAt
      ? '目录更新于 ' + fmtTime(mdRefreshedAt) + defText
      : '尚未拉取过目录（当前可能是兜底清单）' + defText;
    $('mdNote').className = defMissing ? 'note src-off' : 'note';
  }
  if ($('mdCount')) {
    const filterOn = !!(mdFilter.q || mdFilter.promo || mdFilter.cap);
    const extra = (mdOrphans.length ? ' · ' + mdOrphans.length + ' 个目录外别名' : '') +
      (mdImage.length ? ' · 生图 ' + mdImage.length + ' 个别名' : '');
    $('mdCount').textContent = mdAll.length
      ? (filterOn ? '命中 ' + filtered.length + ' / ' + mdAll.length + ' 个模型' : mdAll.length + ' 个模型' + extra)
      : '';
    $('mdCount').className = filterOn ? 'note src-off' : 'note';
  }
}
if ($('mdQ')) {
  let mdQTimer = null;
  $('mdQ').oninput = () => {
    clearTimeout(mdQTimer);
    mdQTimer = setTimeout(() => { mdFilter.q = $('mdQ').value.trim(); renderModels(); }, 120);
  };
}
for (const [id, key] of [['mdPromo', 'promo'], ['mdCap', 'cap'], ['mdSort', 'sort']]) {
  const el = $(id);
  if (el) el.onchange = () => { mdFilter[key] = el.value; renderModels(); };
}
if ($('mdReset')) $('mdReset').onclick = () => {
  mdFilter = { q: '', promo: '', cap: '', sort: 'default' };
  ['mdQ', 'mdPromo', 'mdCap'].forEach(id => { if ($(id)) $(id).value = ''; });
  if ($('mdSort')) $('mdSort').value = 'default';
  renderModels();
};
if ($('mdBody')) $('mdBody').addEventListener('click', async ev => {
  const el = ev.target.closest('[data-copy]');
  if (!el) return;
  const text = el.getAttribute('data-copy') || '';
  try {
    await navigator.clipboard.writeText(text);
    toast('已复制 ' + text, 'ok');
  } catch (e) {
    prompt('复制这个模型名：', text);
  }
});
if ($('btnModels')) $('btnModels').onclick = async () => {
  const btn = $('btnModels');
  btn.disabled = true;
  const old = btn.textContent;
  btn.textContent = '刷新中…';
  try {
    const d = await api('models/refresh', { method: 'POST' });
    await loadModels();
    let msg = '目录已刷新：' + (Number(d.count) || mdAll.length) + ' 个模型';
    const added = d.added || [], removed = d.removed || [];
    if (added.length || removed.length) {
      const parts = [];
      if (added.length) parts.push('新增 ' + added.length + '（' + added.join('、') + '）');
      if (removed.length) parts.push('移除 ' + removed.length + '（' + removed.join('、') + '）');
      msg += '；' + parts.join('，');
    } else {
      msg += '（无变化）';
    }
    toast(msg, 'ok');
  } catch (e) {
    if (!/密钥无效/.test(e.message || '')) toast(e.message, 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
};
async function loadModels(quiet) {
  try {
    const d = await api('models');
    mdAll = d.models || [];
    mdOrphans = d.orphans || [];
    mdImage = d.image_models || [];
    mdDefault = d.default_model || '';
    mdRefreshedAt = d.refreshed_at || '';
    if ($('mdBilling')) {
      $('mdBilling').textContent = '计费口径（实测）：每请求最低 2 分；x1 约 0.5 分/千 token，倍率线性缩放。'
        + '卡片上的单价是按目录倍率推算的估值，实际以积分流水为准。'
        + '生图走 POST /v1/images/generations（图生图走 POST /v1/images/edits）：上游忽略 model 字段（真正生效的是 size 与 quality），实测 20 分/张；'
        + '尺寸上限最长边 ≤3840、总像素 ≤3840×2160，超了网关自动等比压缩并在响应头 X-XHX-Image-Size 标注实际尺寸；'
        + '垫图（image/mask）收 URL / data URI / 裸 base64，一次最多 16 张、单张 20MB、合计 48MB。';
    }
    renderModels();
    syncRedirectDatalist();
  } catch (e) {
    if (!quiet && !/密钥无效/.test(e.message || '')) toast(e.message, 'err');
  }
}

/* ── 模型重定向（模型页内直接编辑 models.redirect）──────────────────
 * 上游 id 带 sn- 等非标准前缀，客户端想用干净名字调用时在这里配：请求名 → 上游 id。
 * 行编辑（不是原始 JSON textarea）：目标输入框挂 datalist 可下拉选目录里的模型 id；
 * 保存走 POST /panel/api/config 的合并语义（只提交 models.redirect，其它配置不动）。 */
function rdrRowHtml(k, v) {
  return '<div class="rdr-row">' +
    '<input data-rk type="text" spellcheck="false" autocomplete="off" placeholder="请求名，如 deepseek-flash" value="' + esc(k || '') + '">' +
    '<span class="rdr-arrow" aria-hidden="true">→</span>' +
    '<input data-rv type="text" spellcheck="false" autocomplete="off" list="mdModelIds" placeholder="上游 id，如 sn-deepseek-v4-1-flash-1017" value="' + esc(v || '') + '">' +
    '<button class="xs danger" type="button" data-rdel title="删除这条重定向" aria-label="删除这条重定向">×</button>' +
    '</div>';
}
function syncRedirectDatalist() {
  const dl = $('mdModelIds');
  if (!dl) return;
  const ids = (mdAll || []).map(m => m.id).filter(Boolean).sort();
  if (!ids.length && mdImage && mdImage.length) ids.push(mdImage[0]);
  dl.innerHTML = ids.map(id => '<option value="' + esc(id) + '"></option>').join('');
}
function renderRedirectRows() {
  const host = $('mdRedirectRows');
  if (!host) return;
  syncRedirectDatalist();
  const keys = Object.keys(mdRedirects).sort();
  // 没有配置时也给一行空输入：打开页面就能直接打字，不用先点「添加」。
  host.innerHTML = keys.length
    ? keys.map(k => rdrRowHtml(k, mdRedirects[k])).join('')
    : rdrRowHtml('', '');
  if ($('mdRedirectNote')) {
    $('mdRedirectNote').textContent = keys.length ? keys.length + ' 条 · 已生效' : '暂未配置';
  }
}
async function loadModelRedirects(quiet) {
  try {
    const d = await api('config');
    const m = (d.config && d.config.models && d.config.models.redirect) || {};
    mdRedirects = {};
    Object.keys(m).sort().forEach(k => { mdRedirects[k] = String(m[k] == null ? '' : m[k]); });
    renderRedirectRows();
  } catch (e) {
    const host = $('mdRedirectRows');
    if (host) host.innerHTML = '<div class="hint err-text">读取重定向配置失败：' + esc(e.message || e) + '</div>';
    if (!quiet && !/密钥无效/.test(e.message || '')) toast('读取重定向配置失败：' + e.message, 'err');
  }
}
if ($('btnAddRedirect')) $('btnAddRedirect').onclick = () => {
  const host = $('mdRedirectRows');
  if (!host) return;
  const rows = host.querySelectorAll('.rdr-row');
  // 只有一行且空着时直接聚焦那一行，别再叠一行空行
  if (rows.length === 1) {
    const k = rows[0].querySelector('input[data-rk]');
    const v = rows[0].querySelector('input[data-rv]');
    if (k && v && !k.value.trim() && !v.value.trim()) { k.focus(); return; }
  }
  host.insertAdjacentHTML('beforeend', rdrRowHtml('', ''));
  const added = host.querySelector('.rdr-row:last-child input[data-rk]');
  if (added) added.focus();
};
if ($('mdRedirectRows')) $('mdRedirectRows').addEventListener('click', ev => {
  const btn = ev.target.closest('[data-rdel]');
  if (!btn) return;
  const row = btn.closest('.rdr-row');
  if (row) row.remove();
  const host = $('mdRedirectRows');
  if (host && !host.querySelector('.rdr-row')) host.innerHTML = rdrRowHtml('', '');
});
if ($('mdRedirectRows')) $('mdRedirectRows').addEventListener('keydown', ev => {
  if (ev.key === 'Enter') {
    ev.preventDefault();
    if ($('btnSaveRedirects')) $('btnSaveRedirects').click();
  }
});
if ($('btnSaveRedirects')) $('btnSaveRedirects').onclick = async () => {
  const host = $('mdRedirectRows');
  if (!host) return;
  const map = {};
  let bad = null;
  host.querySelectorAll('.rdr-row').forEach(row => {
    const ki = row.querySelector('input[data-rk]'), vi = row.querySelector('input[data-rv]');
    if (!ki || !vi) return;
    ki.classList.remove('invalid');
    vi.classList.remove('invalid');
    const k = ki.value.trim(), v = vi.value.trim();
    if (!k && !v) return;
    if (!k) { ki.classList.add('invalid'); bad = bad || { el: ki, msg: '请求名不能为空' }; return; }
    if (!v) { vi.classList.add('invalid'); bad = bad || { el: vi, msg: '上游 id 不能为空' }; return; }
    if (k === v) { vi.classList.add('invalid'); bad = bad || { el: vi, msg: '请求名与上游 id 相同，无需重定向：' + k }; return; }
    if (Object.prototype.hasOwnProperty.call(map, k)) { ki.classList.add('invalid'); bad = bad || { el: ki, msg: '请求名重复：' + k }; return; }
    map[k] = v;
  });
  if (bad) { toast(bad.msg, 'err'); if (bad.el) bad.el.focus(); return; }
  const btn = $('btnSaveRedirects');
  btn.disabled = true;
  const old = btn.textContent;
  btn.textContent = '保存中…';
  try {
    await api('config', { method: 'POST', body: { models: { redirect: map } } });
    mdRedirects = map;
    renderRedirectRows();
    toast('模型重定向已保存并立即生效', 'ok');
    // 别名标签 / 目录外卡片跟随热配置刷新
    await loadModels(true);
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
};

/* ── 运行日志：请求记录 + 进程日志 ───────────────────────────────── */
function protoLabel(p) {
  return { chat: 'OpenAI', messages: 'Anthropic', responses: 'Responses', images: '生图' }[p] || p || '-';
}
function c2paTag(s) {
  if (!s) return '<span class="muted" title="这次响应没有 C2PA 溯源凭证">—</span>';
  if (s === 'mixed') return '<span class="tag warn" title="同一次响应里多张图来自不同后端">mixed</span>';
  const short = String(s).includes('OpenAI') ? 'OpenAI' : String(s).includes('Microsoft') ? 'Azure' : String(s);
  return '<span class="tag mute" title="' + esc(s) + '">' + esc(short) + '</span>';
}
function ipRouteTag(e) {
  const from = e.client_ip || '', to = e.egress_ip || '';
  if (!from && !to) return '<span class="muted" title="未记录入口/出口 IP（来源记录已关或未配置出口）">—</span>';
  const fromHTML = from
    ? '<span class="mono" title="入口 IP（客户端来源）：' + esc(from) + '">' + esc(from) + '</span>'
    : '<span class="muted" title="入口 IP 未记录（logging.request_client_info 关闭）">?</span>';
  const toHTML = to
    ? '<span class="mono" title="出口 IP（账号出站）：' + esc(to) + '">' + esc(to) + '</span>'
    : '<span class="muted" title="出口 IP 未知（直连或代理尚未探测）">?</span>';
  return fromHTML + ' <span class="muted">→</span> ' + toHTML;
}
function reqIsOK(e) {
  return Number(e && e.status || 0) < 400 && !(e && e.error_kind);
}
// TPS = 输出 tokens ÷ 生成秒数。
//
// 流式的总耗时里含着排队与等首字的空转，扣掉首字之后的时段才是在吐 token；
// 非流式没有增量输出，首字耗时记的就是完整响应耗时，只能按端到端耗时估算。
// 上游没回 usage（completion=0）、时长缺失或生成窗口不足 1ms 时返回 0，
// 面板显示「—」，不硬除出一个失真的尖峰。
function reqTPS(e) {
  const comp = Number(e.completion_tokens) || 0;
  const dur = Number(e.duration_ms) || 0;
  if (comp <= 0 || dur <= 0) return 0;
  const gen = e.stream ? dur - (Number(e.ttfb_ms) || 0) : dur;
  if (gen <= 0) return 0;
  return comp / (gen / 1000);
}
function fmtTPS(tps) {
  if (!tps) return '—';
  return tps >= 100 ? String(Math.round(tps)) : tps.toFixed(1);
}
// uid → 账号快照（overviewData 换新时重建）：请求记录只存 uid/昵称，手机号、
// 付费标识要从账号表映射；日志页没有轮询 overview，切过去时补拉一次。
let accIndexRef = null, accIndexCache = {};
function accIndexMap() {
  if (accIndexRef !== overviewData) {
    accIndexRef = overviewData;
    accIndexCache = {};
    ((overviewData && overviewData.accounts) || []).forEach(a => { accIndexCache[a.uid] = a; });
  }
  return accIndexCache;
}
function reqMatch(e) {
  if (reqFilter.outcome === 'ok' && !reqIsOK(e)) return false;
  if (reqFilter.outcome === 'err' && reqIsOK(e)) return false;
  if (reqFilter.q) {
    const acc = accIndexMap()[e.uid] || {};
    const text = [e.id, e.time, e.model, e.account, e.uid, acc.phone, phoneKey(acc.phone), acc.paid ? '付费' : '',
      e.protocol, protoLabel(e.protocol), e.error_kind, e.error, e.c2pa_signer, e.client_ip, e.egress_ip]
      .filter(Boolean).join(' ').toLowerCase();
    for (const kw of reqFilter.q.toLowerCase().split(/\s+/).filter(Boolean)) if (!text.includes(kw)) return false;
  }
  return true;
}
function renderRequestMetrics(m) {
  m = m || {};
  const total = Number(m.total) || 0;
  const success = Number(m.success) || 0;
  const failure = Number(m.failure) || 0;
  const rate = total ? ((success / total) * 100).toFixed(1) + '%' : '—';
  if ($('reqSummary')) {
    $('reqSummary').textContent = '已完成 ' + fmtNum(total) + ' · 成功 ' + fmtNum(success) + ' · 失败 ' + fmtNum(failure) +
      ' · 成功率 ' + rate + ' · 平均 ' + fmtDur(m.latency_avg_ms) + ' · 在途 ' + fmtNum(m.in_flight || 0);
  }
  if ($('reqNote')) {
    const bits = [];
    if (m.rpm) bits.push('RPM ' + Number(m.rpm).toFixed(1));
    bits.push('P50 ' + fmtDur(m.latency_p50_ms), 'P95 ' + fmtDur(m.latency_p95_ms));
    bits.push('Token ' + fmtTok(m.tokens_total || 0));
    if ((Number(m.cache_hit_tokens) || 0) + (Number(m.cache_miss_tokens) || 0) > 0) {
      bits.push('缓存命中率 ' + usCachePct(m.cache_hit_tokens, m.cache_miss_tokens));
    }
    if (m.unmetered) bits.push(fmtNum(m.unmetered) + ' 条未记账');
    $('reqNote').textContent = bits.join(' · ');
  }
}
function renderRequestTable() {
  const tb = $('reqBody');
  if (!tb) return;
  const list = reqEntries.filter(reqMatch);
  tb.innerHTML = list.map(e => {
    const ok = reqIsOK(e);
    const ch = Number(e.cache_hit_tokens) || 0;
    const cm = Number(e.cache_miss_tokens) || 0;
    const prompt = Number(e.prompt_tokens) || 0;
    const completion = Number(e.completion_tokens) || 0;
    const total = Number(e.total_tokens || e.total) || 0;
    // Token 列分两行：第一行「输入 / 输出」，有缓存观测时第二行「缓存 ↓ 读取」。
    // 旧记录可能只有 total（prompt/completion 都缺省），退化为只显示合计。
    const tokMain = (prompt || completion)
      ? fmtNum(prompt) + ' / ' + fmtNum(completion)
      : fmtNum(total);
    const tokTitle = '输入 ' + fmtNum(prompt) + ' · 输出 ' + fmtNum(completion) +
      ' · 合计 ' + fmtNum(total || prompt + completion);
    const tokens = e.usage_missing
      ? '<span class="muted" title="上游未返回 usage，这一条的用量未知">?</span>'
      : '<span title="' + tokTitle + '">' + tokMain + '</span>' +
        (ch + cm > 0
          ? '<div class="note" title="前缀缓存读取 ' + fmtNum(ch) + ' · 未命中 ' + fmtNum(cm) + ' · 命中率 ' + usCachePct(ch, cm) + '">缓存 ↓ ' + fmtNum(ch) + '</div>'
          : '');
    const statusTag = '<span class="tag ' + (ok ? 'ok' : 'bad') + '">' + esc(e.status == null ? '—' : e.status) + '</span>';
    const protoTag = '<span class="tag mute">' + esc(protoLabel(e.protocol)) + '</span>';
    // 流式 / 非流式两种都显式标出：非流式留白会被读成「记录缺字段」。
    const modeTag = e.stream
      ? '<span class="tag mute" title="流式（SSE 逐帧返回）">流式</span>'
      : '<span class="tag mute" title="非流式（一次返回完整响应）">非流式</span>';
    const tps = reqTPS(e);
    const genMs = e.stream ? (Number(e.duration_ms) || 0) - (Number(e.ttfb_ms) || 0) : (Number(e.duration_ms) || 0);
    const tpsCell = tps
      ? '<span title="' + (e.stream ? '输出 tokens ÷ 首字之后的生成时段' : '输出 tokens ÷ 端到端耗时（含首字等待）') +
        '：' + fmtNum(e.completion_tokens) + ' tok / ' + fmtDur(genMs) + '">' + fmtTPS(tps) + '</span>'
      : '<span class="muted" title="缺少输出用量或时长，无法计算">—</span>';
    const note = e.error_kind
      ? '<span class="tag bad" title="' + esc(e.error || '') + '">' + esc(e.error_kind) + '</span>'
      : '';
    const rowTitle = e.error ? ('error: ' + e.error) : '';
    // 账号列同账号表口径：手机号做主标识（昵称重名多、没有区分度），
    // 昵称 · uid 退第二行；付费号带「付费」标签。
    const acc = accIndexMap()[e.uid] || {};
    const accPhone = String(acc.phone || '').trim();
    const accCell = '<td class="who req-who" title="' +
      esc([accPhone, e.account || acc.nickname || '', e.uid || ''].filter(Boolean).join(' · ')) + '">' +
      (acc.paid ? '<span class="tag pay">付费</span> ' : '') +
      '<span class="ph">' + esc(accPhone || e.account || e.uid || '-') + '</span>' +
      (accPhone || acc.nickname || e.account
        ? '<div class="id">' + esc([acc.nickname || e.account || '', e.uid || ''].filter(Boolean).join(' · ')) + '</div>'
        : '') + '</td>';
    return '<tr' + (rowTitle ? ' title="' + esc(rowTitle) + '"' : '') + '>' +
      '<td class="num nowrap">' + esc(fmtTime(e.time)) + '</td>' +
      '<td>' + protoTag + '</td>' +
      '<td>' + modeTag + '</td>' +
      '<td class="mono">' + esc(e.model || '-') + '</td>' +
      accCell +
      '<td>' + ipRouteTag(e) + '</td>' +
      '<td>' + statusTag + '</td>' +
      '<td class="num">' + fmtDur(e.duration_ms) + '</td>' +
      '<td class="num">' + fmtDur(e.ttfb_ms) + '</td>' +
      '<td class="num">' + tokens + '</td>' +
      '<td class="num">' + tpsCell + '</td>' +
      '<td>' + c2paTag(e.c2pa_signer) + '</td>' +
      '<td>' + note + '</td>' +
      '</tr>';
  }).join('') || '<tr><td colspan="13"><div class="empty">' + (reqEntries.length ? '没有符合当前筛选条件的请求记录' : '还没有请求记录') + '</div></td></tr>';

  if ($('reqCount')) {
    const filtered = list.length !== reqEntries.length;
    $('reqCount').textContent = !reqEntries.length ? '' : (filtered ? '命中 ' + list.length + ' / ' + reqEntries.length + ' 条' : reqEntries.length + ' 条');
    $('reqCount').className = filtered ? 'note src-off' : 'note';
  }
}
async function loadRequests(quiet) {
  const limit = ($('reqLimit') && $('reqLimit').value) || '100';
  try {
    const d = await api('requests?limit=' + encodeURIComponent(limit));
    reqMetrics = d.metrics || {};
    reqEntries = d.events || [];
    renderRequestMetrics(reqMetrics);
    renderRequestTable();
  } catch (e) {
    if (!quiet && !/密钥无效|本轮跳过|响应已过期/.test(e.message || '')) toast(e.message, 'err');
  }
}
let reqQTimer = null;
if ($('reqQ')) $('reqQ').oninput = () => {
  clearTimeout(reqQTimer);
  reqQTimer = setTimeout(() => { reqFilter.q = $('reqQ').value.trim(); renderRequestTable(); }, 150);
};
if ($('reqOutcome')) $('reqOutcome').onchange = () => { reqFilter.outcome = $('reqOutcome').value; renderRequestTable(); };
if ($('reqLimit')) $('reqLimit').onchange = () => loadRequests();
if ($('btnReqReload')) $('btnReqReload').onclick = () => loadRequests();

function renderLogBox() {
  const box = $('logBox');
  if (!box) return;
  const lines = logLines.slice().reverse(); // Ring 返回新的在前：终端按时间正序、新的在底部
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
  box.innerHTML = lines.length ? lines.map(l => {
    const lvl = /error|失败|错误|fatal|panic/i.test(l.text || '') ? ' e'
      : /warn|冷却|熔断/i.test(l.text || '') ? ' w' : '';
    return '<span class="ln' + lvl + '"><span class="lt">' + esc(l.time || '') + '</span>' + esc(l.text || '') + '</span>';
  }).join('') : '<span style="color:var(--ink-3)">暂无日志</span>';
  if (logPin && (atEnd || !box.dataset.loaded)) box.scrollTop = box.scrollHeight;
  box.dataset.loaded = '1';
  if ($('logNote')) $('logNote').textContent = '最近 ' + lines.length + ' 行';
}
async function loadLogs(quiet) {
  try {
    const d = await api('logs?limit=300');
    logLines = d.lines || [];
    renderLogBox();
  } catch (e) {
    if (!quiet && !/密钥无效|本轮跳过|响应已过期/.test(e.message || '')) toast(e.message, 'err');
  }
}
if ($('btnLogPin')) $('btnLogPin').onclick = () => {
  logPin = !logPin;
  $('btnLogPin').textContent = '自动滚动：' + (logPin ? '开' : '关');
  if (logPin && $('logBox')) $('logBox').scrollTop = $('logBox').scrollHeight;
};

/* ── 用量 ─────────────────────────────────────────────────────────── */
function usKpi(v, k, cls, sub, bar, title) {
  return '<div class="kpi ' + (cls || '') + '"' + (title ? ' title="' + esc(title) + '"' : '') + '>' +
    '<div class="k">' + esc(k) + '</div>' +
    '<div class="v">' + esc(v) + '</div>' +
    (bar || '') +
    (sub ? '<div class="s">' + esc(sub) + '</div>' : '') +
    '</div>';
}
function usMixBar(prompt, completion, total) {
  const t = Number(total || 0);
  if (!t) return '';
  const pp = Math.max(0, Math.min(100, Number(prompt || 0) / t * 100));
  const pc = Math.max(0, Math.min(100, Number(completion || 0) / t * 100));
  return '<span class="us-mix" title="prompt ' + pp.toFixed(1) + '% · completion ' + pc.toFixed(1) + '%">' +
    '<i class="p" style="width:' + pp.toFixed(2) + '%"></i>' +
    '<i class="c" style="width:' + pc.toFixed(2) + '%"></i>' +
    '</span>';
}
function usPct(part, total) {
  const t = Number(total || 0);
  if (!t) return '—';
  return (Number(part || 0) / t * 100).toFixed(1) + '%';
}
// 前缀缓存命中率：分母是「上游回报过的命中+未命中 token」；没有观测时返回 —，
// 而不是 0%（0% 会被误读成「缓存完全不工作」）。
function usCachePct(hit, miss) {
  const h = Number(hit) || 0, m = Number(miss) || 0, den = h + m;
  if (!den) return '—';
  return (h / den * 100).toFixed(1) + '%';
}
function renderUsage() {
  const d = usageData || {};
  const life = d.lifetime || {};
  const models = d.models || [];
  const totalReq = Number(life.requests) || 0;
  const fail = Number(life.failures) || 0;
  const okReq = Math.max(0, totalReq - fail);
  const prompt = Number(life.prompt_tokens) || 0;
  const comp = Number(life.completion_tokens) || 0;
  const totalTok = Number(life.total_tokens) || 0;
  const cacheHit = Number(life.cache_hit_tokens) || 0;
  const cacheMiss = Number(life.cache_miss_tokens) || 0;
  const cacheDen = cacheHit + cacheMiss;
  if ($('usStats')) {
    $('usStats').innerHTML = [
      usKpi(fmtNum(totalReq), '请求总数', 'c-accent', '失败 ' + fmtNum(fail)),
      usKpi(totalReq ? ((okReq / totalReq) * 100).toFixed(1) + '%' : '—', '成功率', fail ? 'c-bad' : 'c-ok', '成功 ' + fmtNum(okReq)),
      usKpi(fmtTok(prompt), '输入 tokens', 'c-soft', usPct(prompt, totalTok) + ' 占比'),
      usKpi(fmtTok(comp), '输出 tokens', 'c-ok', usPct(comp, totalTok) + ' 占比'),
      usKpi(fmtTok(totalTok), '总 tokens', 'c-mute', '输入 + 输出', usMixBar(prompt, comp, totalTok)),
      usKpi(usCachePct(cacheHit, cacheMiss), '缓存命中率', cacheDen ? 'c-ok' : 'c-mute',
        cacheDen ? '命中 ' + fmtTok(cacheHit) + ' / ' + fmtTok(cacheDen) : '上游未回报缓存维度'),
      usKpi(fmtNum((d.accounts || []).length), '活跃账号', 'c-mute', (d.days || []).length + ' 天有记录'),
    ].join('');
  }
  if ($('usNote')) $('usNote').textContent = '账号 ' + (d.accounts || []).length + ' 个 · 模型 ' + models.length + ' 个 · 天数 ' + (d.days || []).length;
  renderUsageDim();
}
function usageSortRows(rows) {
  const field = usSort === 'requests' ? 'requests' : usSort === 'errors' ? 'failures' : 'total_tokens';
  return rows.slice().sort((a, b) => (Number(b[field]) || 0) - (Number(a[field]) || 0));
}
function renderUsageDim() {
  const d = usageData || {};
  const isDay = usDim === 'day';
  const isModel = usDim === 'model';
  let rows;
  if (isDay) {
    rows = (d.days || []).map(x => Object.assign({}, x, { name: x.date || '—', sub: '' }));
  } else if (isModel) {
    rows = (d.models || []).map(x => Object.assign({}, x, { name: x.model || '—', sub: '' }));
  } else {
    rows = (d.accounts || []).map(x => Object.assign({}, x, {
      name: x.account || x.uid || '—',
      sub: x.account && x.uid ? x.uid : '',
    }));
  }
  rows = usageSortRows(rows);
  const head = $('usDimHead'), body = $('usDimBody');
  if (!head || !body) return;
  const dimLabel = isDay ? '日期' : (isModel ? '模型' : '账号');
  head.innerHTML = '<tr>' +
    '<th scope="col" class="mark" aria-hidden="true"></th>' +
    '<th scope="col">' + dimLabel + '</th>' +
    '<th scope="col" class="num">请求</th><th scope="col" class="num">失败</th><th scope="col" class="num">成功率</th>' +
    '<th scope="col" class="num">输入 tokens</th>' +
    '<th scope="col" class="num" title="前缀缓存命中率 = 命中 ÷（命中 + 未命中）；上游未回报缓存维度时显示 —">缓存命中率</th>' +
    '<th scope="col" class="num">输出 tokens</th>' +
    '<th scope="col" class="num">合计 Token</th>' +
    (isDay ? '' : '<th scope="col">最近使用</th>') +
    '</tr>';
  body.innerHTML = rows.length ? rows.map(a => {
    const reqs = Number(a.requests) || 0;
    const fails = Number(a.failures) || 0;
    const p = Number(a.prompt_tokens) || 0;
    const c = Number(a.completion_tokens) || 0;
    const tt = Number(a.total_tokens) || 0;
    const cHit = Number(a.cache_hit_tokens) || 0;
    const cMiss = Number(a.cache_miss_tokens) || 0;
    const cacheCell = cHit + cMiss > 0
      ? '<span title="命中 ' + fmtNum(cHit) + ' · 未命中 ' + fmtNum(cMiss) + '">' + usCachePct(cHit, cMiss) + '</span>' +
        '<div class="note">' + fmtTok(cHit) + ' / ' + fmtTok(cHit + cMiss) + '</div>'
      : '—';
    const rate = reqs ? (((reqs - fails) / reqs) * 100).toFixed(1) + '%' : '—';
    const nameHTML = isModel
      ? '<span class="mono">' + esc(a.name) + '</span>'
      : esc(a.name) + (a.sub ? '<div class="note">' + esc(a.sub) + '</div>' : '');
    return '<tr>' +
      '<td class="mark" aria-hidden="true"></td>' +
      '<td>' + nameHTML + '</td>' +
      '<td class="num">' + fmtNum(reqs) + '</td>' +
      '<td class="num">' + (fails ? '<span style="color:var(--warn)">' + fmtNum(fails) + '</span>' : '—') + '</td>' +
      '<td class="num">' + rate + '</td>' +
      '<td class="num">' + fmtTok(p) + '</td>' +
      '<td class="num">' + cacheCell + '</td>' +
      '<td class="num">' + fmtTok(c) + '</td>' +
      '<td class="num">' + fmtTok(tt) + usMixBar(p, c, tt) + '</td>' +
      (isDay ? '' : '<td class="nowrap" style="color:var(--ink-3)">' + esc(fmtTime(a.last_used)) + '</td>') +
      '</tr>';
  }).join('') : '<tr><td colspan="' + (isDay ? 9 : 10) + '"><div class="empty">暂无数据——发起一次对话后再刷新</div></td></tr>';
  if ($('usDimNote')) $('usDimNote').textContent = rows.length + ' 条 · 按' + dimLabel;
}
if ($('usDimTabs')) $('usDimTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-dim]');
  if (!b) return;
  usDim = b.dataset.dim;
  $('usDimTabs').querySelectorAll('button').forEach(x => x.classList.toggle('on', x === b));
  renderUsageDim();
});
if ($('usSort')) $('usSort').onchange = () => { usSort = $('usSort').value; renderUsageDim(); };
if ($('btnUsage')) $('btnUsage').onclick = () => loadUsage();
async function resetStats() {
  if (!confirm('重置用量与错误统计？历史归档不受影响。')) return;
  try {
    await api('usage/reset', { method: 'POST' });
    if (view === 'usage') await loadUsage();
    if (view === 'errors') await loadErrors();
    loadOverview(true);
    toast('已重置', 'ok');
  } catch (e) {
    if (!/密钥无效/.test(e.message || '')) toast(e.message, 'err');
  }
}
if ($('btnUsageReset')) $('btnUsageReset').onclick = resetStats;
/* ── 错误分布 / 高频错误（独立「错误分布」页）────────────────────── */
// 错误聚合由 reqlog 从请求归档重放重建（重启不丢，Reset 后按重置时刻清空），
// 模板已把 request id / uuid / 长随机串替换成 <id>；这里只做展示与筛选。
// 页面层级自上而下：概览 KPI → 类型占比条 / 类型筛选 → 高频模板表，
// 先回答「失败了多少、主要集中在哪类」，再下钻到具体模板与请求。
function errKindClass(kind) {
  kind = String(kind || '');
  if (/^(server|gateway|internal|timeout|error)$/i.test(kind) || /^(server|gateway)/i.test(kind)) return 'bad';
  if (/rate|limit|session|dead|not_found|client|auth|model|risk|content_filter|context|exceed/i.test(kind)) return 'warn';
  return 'mute';
}
function errKindLabel(kind) {
  return {
    client: 'client（客户端/参数）', server: 'server（上游故障）', gateway: 'gateway（网关/超时）',
    session_dead: 'session_dead（登录态）', soft_rate: 'soft_rate（限流）', rate_limit: 'rate_limit（限流）',
    not_found: 'not_found（404）', model_missing: 'model_missing（模型下线）', content_filter: 'content_filter（内容审核）',
    context_length_exceeded: 'context_length_exceeded（超上下文上限）',
    plan_limit: 'plan_limit（额度不足）', reasoning_exhausted: 'reasoning_exhausted（预算不足）',
    risk_lock: 'risk_lock（风控锁）', busy: 'busy（排队）', network: 'network（网络）',
  }[kind] || kind;
}
// KPI 卡的值用中文短名，避免 context_length_exceeded 这类长 kind 撑爆数字字号；
// 原始 kind 仍保留在副标题与 title 里，方便对照日志。
function errKindShort(kind) {
  return {
    client: '参数/客户端', server: '上游故障', gateway: '网关/超时',
    session_dead: '登录态', soft_rate: '限流', rate_limit: '限流', not_found: '404',
    model_missing: '模型下线', content_filter: '内容审核', context_length_exceeded: '超上下文上限',
    plan_limit: '额度不足', reasoning_exhausted: '预算不足', risk_lock: '风控锁',
    busy: '排队', network: '网络',
  }[kind] || kind;
}
function renderErrors() {
  const d = errData || {};
  const total = Number(d.total_failures) || 0;
  const distinct = Number(d.distinct) || 0;
  const byKind = d.by_kind || {};
  const kinds = Object.keys(byKind).map(k => ({ kind: k, count: Number(byKind[k]) || 0 }))
    .filter(k => k.count > 0)
    .sort((a, b) => (b.count - a.count) || a.kind.localeCompare(b.kind));
  const byStatus = d.by_status || {};
  const statusList = Object.keys(byStatus).map(code => ({ code: code, count: Number(byStatus[code]) || 0 }))
    .filter(s => s.count > 0)
    .sort((a, b) => (b.count - a.count) || (Number(a.code) - Number(b.code)));
  const count4 = statusList.filter(s => Number(s.code) < 500).reduce((n, s) => n + s.count, 0);
  const count5 = statusList.filter(s => Number(s.code) >= 500).reduce((n, s) => n + s.count, 0);
  const top = d.top || [];

  const statsEl = $('usErrStats');
  if (statsEl) {
    const models = new Set();
    top.forEach(b => (b.models || []).forEach(m => models.add(m.model)));
    const lead = kinds[0] || null;
    const leadPct = lead && total ? (lead.count / total * 100).toFixed(1) + '%' : '—';
    const topShare = top.length && total ? (Number(top[0].count) / total * 100).toFixed(1) + '%' : '—';
    const leadCls = !lead ? 'c-mute'
      : errKindClass(lead.kind) === 'bad' ? 'c-bad'
      : errKindClass(lead.kind) === 'warn' ? 'c-warn' : 'c-mute';
    statsEl.innerHTML = [
      usKpi(fmtNum(total), '失败总数', total ? 'c-bad' : 'c-mute',
        total ? '涉及 ' + models.size + ' 个模型' : '暂无失败请求', '',
        '保留期内归档重建的失败请求数（重启不丢，重置后清空）'),
      usKpi(fmtNum(distinct), '错误模板', 'c-mute',
        distinct ? '最频模板占 ' + topShare : '暂无错误模板', '',
        '归一化 request id / uuid / 长随机串后合并的模板数'),
      usKpi(lead ? errKindShort(lead.kind) : '—', '主要错误类型', leadCls,
        lead ? lead.kind + ' · ' + fmtNum(lead.count) + ' 次 · 占 ' + leadPct : '—', '',
        lead ? errKindLabel(lead.kind) : ''),
      usKpi(total ? (count5 / total * 100).toFixed(1) + '%' : '—', '5xx 占比', count5 ? 'c-bad' : 'c-mute',
        total ? '4xx ' + fmtNum(count4) + ' · 5xx ' + fmtNum(count5) : '—', '',
        '按对外 HTTP 状态码划分：5xx 为网关或上游故障，4xx 为请求参数 / 账号额度问题'),
    ].join('');
  }

  const segEl = $('usErrSeg');
  if (segEl) {
    segEl.classList.toggle('has-on', !!errKind);
    segEl.innerHTML = total && kinds.length ? kinds.map(k => {
      const pct = (k.count / total * 100).toFixed(1) + '%';
      const on = errKind === k.kind ? ' on' : '';
      return '<i class="' + errKindClass(k.kind) + on + '" style="flex:' + k.count + ' 1 0" title="' +
        esc(errKindLabel(k.kind) + ' · ' + fmtNum(k.count) + ' 次 · ' + pct) + '"></i>';
    }).join('') : '';
  }

  const chipsEl = $('usErrKinds');
  if (chipsEl) {
    chipsEl.innerHTML = total && kinds.length
      ? '<button type="button" class="chip' + (errKind === '' ? ' on' : '') + '" data-err-kind="">全部 <span class="n">' + fmtNum(total) + '</span></button>' +
        kinds.map(k => {
          const pct = (k.count / total * 100).toFixed(1) + '%';
          const cls = errKind === k.kind ? 'on' : errKindClass(k.kind);
          return '<button type="button" class="chip ' + cls + '" data-err-kind="' + esc(k.kind) +
            '" title="' + esc(errKindLabel(k.kind) + ' · ' + pct + ' 的失败') + '">' +
            esc(k.kind) + ' <span class="n">' + fmtNum(k.count) + '</span></button>';
        }).join('')
      : '';
  }

  const stNote = $('usErrStatusNote');
  if (stNote) {
    const shown = statusList.slice(0, 4).map(s => 'HTTP ' + s.code + ' ×' + fmtNum(s.count));
    stNote.textContent = shown.length
      ? shown.join(' · ') + (statusList.length > 4 ? ' · +' + (statusList.length - 4) : '')
      : '';
  }

  const list = top.filter(b => !errKind || b.kind === errKind);
  const body = $('usErrBody');
  if (body) {
    body.innerHTML = list.length ? list.map(b => {
      const cnt = Number(b.count) || 0;
      const pct = total ? (cnt / total * 100).toFixed(1) + '%' : '—';
      const allModels = b.models || [];
      const modelsHTML = allModels.slice(0, 4).map(m =>
        '<span class="tag mute" title="' + esc(m.model) + ' × ' + fmtNum(m.count) + '">' +
        esc(m.model) + (Number(m.count) > 1 ? ' ×' + fmtNum(m.count) : '') + '</span>').join(' ');
      const moreModels = allModels.length > 4 ? ' <span class="note">+' + (allModels.length - 4) + '</span>' : '';
      const sample = String(b.sample || b.template || '');
      const sampleShort = sample.length > 400 ? sample.slice(0, 400) + '…' : sample;
      const reqID = b.last_request_id || '';
      const reqCell = reqID
        ? '<button type="button" class="xs ghost err-req" data-err-req="' + esc(reqID) +
          '" title="在请求记录中查看 ' + esc(reqID) + '">' + esc(reqID) + '</button>'
        : '<span class="muted">—</span>';
      return '<tr>' +
        '<td class="mark" aria-hidden="true"></td>' +
        '<td class="num err-count">' + fmtNum(cnt) + '</td>' +
        '<td class="num">' + pct + '</td>' +
        '<td><span class="tag ' + errKindClass(b.kind) + '" title="' + esc(errKindLabel(b.kind)) + '">' + esc(b.kind || '-') + '</span></td>' +
        '<td class="err-cell"><div class="err-tpl mono" title="' + esc(sampleShort) + '">' + esc(b.template || '（无错误文案）') + '</div>' +
          '<button type="button" class="xs ghost" data-copy="' + esc(sample) + '">复制原文</button></td>' +
        '<td class="err-models">' + (modelsHTML || '<span class="muted">—</span>') + moreModels + '</td>' +
        '<td class="nowrap" style="color:var(--ink-3)">' + esc(fmtTime(b.last_seen)) + '</td>' +
        '<td class="nowrap">' + reqCell + '</td>' +
        '</tr>';
    }).join('') : '<tr><td colspan="8"><div class="empty">' +
      (total ? '当前筛选下没有错误模板' : '还没有失败请求——错误会按类型与归一化文案自动聚合在这里') +
      '</div></td></tr>';
  }
  if ($('usErrNote')) {
    $('usErrNote').textContent = total
      ? '失败 ' + fmtNum(total) + ' 次 · ' + fmtNum(distinct) + ' 种错误模板' + (errKind ? ' · 筛选 ' + errKind : '')
      : '暂无失败';
  }
  if ($('usErrListNote')) {
    $('usErrListNote').textContent = total
      ? '显示 ' + list.length + ' / ' + top.length + ' 条' + (errKind ? ' · 筛选 ' + errKind : '')
      : '—';
  }
}
async function loadErrors(quiet) {
  try {
    errData = (await api('errors?top=50')) || {};
    renderErrors();
  } catch (e) {
    if (!quiet && !/密钥无效/.test(e.message || '')) toast(e.message, 'err');
  }
}
if ($('usErrDist')) $('usErrDist').addEventListener('click', ev => {
  const b = ev.target.closest('[data-err-kind]');
  if (!b) return;
  const k = b.getAttribute('data-err-kind') || '';
  errKind = (k && errKind === k) ? '' : k;
  renderErrors();
});
if ($('usErrBody')) $('usErrBody').addEventListener('click', async ev => {
  const cp = ev.target.closest('[data-copy]');
  if (cp) {
    const text = cp.getAttribute('data-copy') || '';
    try {
      await navigator.clipboard.writeText(text);
      toast('已复制错误原文', 'ok');
    } catch (e) {
      prompt('复制错误原文：', text);
    }
    return;
  }
  const jump = ev.target.closest('[data-err-req]');
  if (!jump) return;
  const id = jump.getAttribute('data-err-req') || '';
  if (!id) return;
  reqFilter.q = id;
  reqFilter.outcome = '';
  if ($('reqQ')) $('reqQ').value = id;
  if ($('reqOutcome')) $('reqOutcome').value = '';
  if ($('reqLimit')) $('reqLimit').value = '500';
  go('logs');
  history.replaceState(null, '', '#logs');
});
if ($('btnErrReload')) $('btnErrReload').onclick = () => loadErrors();
if ($('btnErrReset')) $('btnErrReset').onclick = resetStats;

async function loadUsage(quiet) {
  try {
    usageData = (await api('usage')) || {};
    renderUsage();
  } catch (e) {
    if (!quiet && !/密钥无效/.test(e.message || '')) toast(e.message, 'err');
  }
}

/* ── 积分来源 / 任务 ────────────────────────────────────────────────── */
// 任务 / 邀请列：直接渲染上游 points/v1/tasks 的快照（tasks = {new_user_tasks,
// invitee_tasks, invite}）。未知任务 key 或未知状态由后端原样透传，这里用
// t.name || t.key / t.status_label || t.status 兜底，上游加任务面板自动出现。
function taskCell(a) {
  const src = key => (a.sources || []).find(s => s.key === key) || {};
  const tags = [], hints = [];
  const tasks = a.tasks;
  if (tasks) {
    const nu = tasks.new_user_tasks || [];
    if (nu.length) {
      const pending = nu.filter(t => t.status !== 'completed');
      if (!pending.length) {
        tags.push('<span class="tag ok" title="新人任务全部完成">新人任务 ' + nu.length + '/' + nu.length + '</span>');
      } else {
        pending.forEach(t => tags.push('<span class="tag warn">' +
          esc((t.name || t.key) + ' · ' + (t.status_label || t.status)) + '</span>'));
      }
    }
    (tasks.invitee_tasks || []).forEach(t => {
      const cls = t.status === 'completed' ? 'ok' : (t.status === 'expired' ? 'mute' : 'warn');
      const name = t.name || t.key;
      let label = name + ' · ' + (t.status_label || t.status);
      if (t.key === 'active_7d' && t.status !== 'completed' && t.status !== 'expired') {
        label = name + ' ' + (Number(t.active_days) || 0) + '/' + (t.active_target || 3) + ' 天';
      }
      const tip = t.deadline ? ' title="截止 ' + esc(t.deadline) + '"' : '';
      tags.push('<span class="tag ' + cls + '"' + tip + '>' + esc(label) + '</span>');
    });
    if (tasks.invite) {
      const inv = tasks.invite;
      const total = (Number(inv.registered_invitee_count) || 0) + (Number(inv.remaining_reward_invitees) || 0);
      hints.push('<div class="hint">邀请 已邀 ' + fmtNum(inv.registered_invitee_count) + '/' + fmtNum(total) +
        ' 人 · 注册 +' + fmtNum(inv.register_reward_points) + '/人 · 已得 +' + fmtNum(inv.granted_points) + '</div>');
      if (inv.invite_code) {
        hints.push('<div class="hint">邀请码 <span class="md-copy" data-copy="' + esc(inv.invite_code) +
          '" title="点击复制邀请码">' + esc(inv.invite_code) + '</span></div>');
      }
    }
  } else if (a.tasks_error) {
    hints.push('<div class="hint err-text" title="' + esc(a.tasks_error) + '">任务面板读取失败</div>');
  }
  const invReward = src('invite'), actReward = src('activity');
  if (invReward.claimed) tags.push('<span class="tag ok">邀请到账 +' + fmtNum(invReward.points) + '</span>');
  if (actReward.claimed) tags.push('<span class="tag ok">活动/任务到账 +' + fmtNum(actReward.points) + '</span>');
  if (!tags.length && !hints.length) return '<span class="muted">—</span>';
  return (tags.length ? '<div class="chips">' + tags.join('') + '</div>' : '') + hints.join('');
}

function renderPoints() {
  const tb = $('ptsBody');
  if (!tb) return;
  const rows = (pointsData && pointsData.accounts) || [];
  if (!rows.length) {
    tb.innerHTML = '<tr><td colspan="11"><div class="empty">还没有账号</div></td></tr>';
    if ($('pointsNote')) $('pointsNote').textContent = '';
    return;
  }
  tb.innerHTML = rows.map(row => {
    if (!row.audit) {
      return '<tr><td>' + esc(row.nickname || row.uid) + '</td><td colspan="10"><span class="hint err-text">' + esc(row.error || '读取失败') + '</span></td></tr>';
    }
    const a = row.audit;
    const src = key => (a.sources || []).find(s => s.key === key) || {};
    const daily = src('daily'), newUser = src('new_user'), desktop = src('desktop_login'), mobile = src('mobile_login');
    // 新人三件套以任务面板状态为准：流水 type=income 只有最近 100 条（约 100 天），
    // 老号的注册/首登奖励早被每日 300 挤出窗口，只看流水会把已完成的号误报成「未领」。
    const taskOf = key => ((a.tasks && a.tasks.new_user_tasks) || []).find(t => t.key === key);
    const nt = taskOf('register_pack'), dt = taskOf('desktop_login'), mt = taskOf('mobile_login');
    const newDone = nt ? nt.status === 'completed' : !!newUser.claimed;
    const desktopDone = dt ? dt.status === 'completed' : !!desktop.claimed;
    const mobileDone = mt ? mt.status === 'completed' : !!mobile.claimed;
    const ptsOf = (srcRow, task, done) => (srcRow.claimed && srcRow.points) ? srcRow.points : (done && task ? task.points : 0);
    const today = todayStr();
    const dailyOK = !!(daily.claimed && (a.daily > 0 || String(daily.last_at || '').slice(0, 10) === today));
    const dc = a.daily_claim;
    const manualNote = manualClaims()[row.uid] || '';
    let dailyTag;
    if (dc && dc.enabled) {
      dailyTag = dc.status === 'claimed' ? '<span class="tag ok">已领取</span>'
        : dc.status === 'claimable' ? '<span class="tag warn" title="网关会自动领取，无需手动操作">待自动领取</span>'
        : '<span class="tag mute">' + esc(dc.status || '未知') + '</span>';
    } else {
      dailyTag = dailyOK ? '<span class="tag ok">已到账</span>' : '<span class="tag warn">未到账</span>';
    }
    if (manualNote && !dailyOK && (!dc || dc.status !== 'claimed')) {
      dailyTag += ' <button class="xs primary" type="button" data-manual-claim="' + esc(row.uid) +
        '" title="' + esc(manualNote) + '">手动过验证</button>';
    }
    const expire = a.expire ? new Date(a.expire * 1000).toLocaleString('zh-CN') : '不过期';
    const canClaim = !desktopDone || !mobileDone;
    const burn = a.spent_7d ? '<span class="tag bad">-' + fmtNum(a.spent_7d) + '</span>' : '<span class="muted">—</span>';
    const left = a.days_left < 0 ? '<span class="muted">不消耗</span>'
      : '<b>' + Math.floor(a.days_left) + '</b> <span class="hint">天</span>';
    return '<tr>' +
      '<td>' + esc(row.nickname || row.uid) + '<div class="hint">#' + esc(row.uid) + '</div></td>' +
      '<td class="num"><b>' + fmtNum(a.remain) + '</b></td>' +
      '<td>' + burn + (a.spent_today ? '<div class="hint">今日 -' + fmtNum(a.spent_today) + '</div>' : '') + '</td>' +
      '<td>' + left + '</td>' +
      '<td>' + dailyTag + (a.note ? '<div class="hint">' + esc(a.note) + '</div>' : '') + '</td>' +
      '<td>' + (newDone ? '<span class="tag ok">+' + fmtNum(ptsOf(newUser, nt, newDone)) + '</span>' : '<span class="tag warn">未领</span>') + '</td>' +
      '<td>' + (desktopDone ? '<span class="tag ok">+' + fmtNum(ptsOf(desktop, dt, desktopDone)) + '</span>' : '<span class="tag warn" title="网关会自动补领，无需手动操作">待自动补领</span>') + '</td>' +
      '<td>' + (mobileDone ? '<span class="tag ok">+' + fmtNum(ptsOf(mobile, mt, mobileDone)) + '</span>' : '<span class="tag warn" title="网关会自动补领，无需手动操作">待自动补领</span>') + '</td>' +
      '<td class="task-cell">' + taskCell(a) + '</td>' +
      '<td class="nowrap"><span class="hint">' + esc(expire) + '</span></td>' +
      '<td>' + (canClaim ? '<button class="xs" type="button" data-claim="' + esc(row.uid) + '" title="应急兜底：正常情况下网关会自动补领">立即补领</button>' : '') + '</td>' +
      '</tr>';
  }).join('');
  if ($('pointsNote')) $('pointsNote').textContent = rows.length + ' 个账号 · ' + rows.filter(r => r.audit).length + ' 个已查到';
}
if ($('ptsBody')) $('ptsBody').addEventListener('click', async ev => {
  const cp = ev.target.closest('[data-copy]');
  if (cp) {
    const text = cp.getAttribute('data-copy') || '';
    try {
      await navigator.clipboard.writeText(text);
      toast('已复制 ' + text, 'ok');
    } catch (e) {
      prompt('复制邀请码：', text);
    }
    return;
  }
  const mbtn = ev.target.closest('[data-manual-claim]');
  if (mbtn) { openManualClaim(mbtn.getAttribute('data-manual-claim')); return; }
  const btn = ev.target.closest('[data-claim]');
  if (!btn) return;
  const uid = btn.dataset.claim;
  btn.disabled = true;
  const old = btn.textContent;
  btn.textContent = '补领中…';
  try {
    const res = await api('accounts/' + encodeURIComponent(uid) + '/points/claim', { method: 'POST', timeoutMs: 90000 });
    const got = (res.desktop_granted ? 3000 : 0) + (res.mobile_granted ? 3000 : 0);
    toast(got ? '补领成功 +' + got : '没有可补领的奖励（已领过）', got ? 'ok' : 'warn');
    await loadPoints(true);
    loadOverview(true);
  } catch (e) {
    if (!/密钥无效/.test(e.message || '')) toast(e.message, 'err');
    btn.disabled = false;
    btn.textContent = old;
  }
});
if ($('btnPointsRefresh')) $('btnPointsRefresh').onclick = () => loadPoints();
async function loadPoints(quiet) {
  const tb = $('ptsBody');
  lastPointsLoad = Date.now();
  if (tb && !quiet) tb.innerHTML = '<tr><td colspan="11"><span class="hint">读取中…（逐号查上游，可能要几秒）</span></td></tr>';
  try {
    const d = await api('points', { timeoutMs: 60000 });
    pointsData = d;
    renderPoints();
  } catch (e) {
    if (/密钥无效/.test(e.message || '')) return;
    // 后台静默刷新失败时保留上一版表格，不要把正在看的列表清成报错行。
    if (quiet) return;
    if (tb) tb.innerHTML = '<tr><td colspan="11"><span class="hint err-text">' + esc(e.message) + '</span></td></tr>';
    toast(e.message, 'err');
  }
}

/* ── 配置：表单 ⇄ JSON ────────────────────────────────────────────────
 * 表单是「按 schema 生成」的，加字段只改 CONFIG_SCHEMA。保存时只提交表单里
 * 出现的键（服务端 merge）；JSON 视图提交整份（?mode=replace，删掉的键真删）。 */
const CONFIG_SCHEMA = [
  { title: '基础', fields: [
    { path: 'listen', label: '监听地址', hint: '如 0.0.0.0:7867', restart: true },
    { path: 'api_key', label: 'API Key', type: 'password', hint: '空 = 不鉴权（仅限本机/私网）' },
    { path: 'default_model', label: '默认模型', hint: '请求未带 model 时使用' },
    { path: 'auth_dir', label: '账号目录', restart: true },
    { path: 'state_file', label: '状态文件', restart: true },
  ] },
  { title: '账号池', fields: [
    { path: 'pool.strategy', label: '选号策略', type: 'select', options: [
      ['round_robin', '轮转（默认）'], ['least_in_flight', '最少在途'], ['priority', '优先级'], ['weighted_random', '加权随机'],
    ] },
    { path: 'pool.max_in_flight', label: 'v1 单号在途上限', type: 'number', hint: '非流式(v1)单账号同时最多几个在途（默认 10）；与 v2 分开计数，v2 流式另按 v2 单号并发上限' },
    { path: 'pool.queue_wait', label: '名额等待', hint: '全部号都满时最多等多久，如 2s；0 = 不等' },
    { path: 'pool.v2_tokens_per_min', label: 'v2 单号 token 预算', type: 'number', hint: '每分钟单账号流式(v2)token 上限；超预算换号，防 200109 风控锁；只针对流式请求（非流式含改走上游流式不判定不扣减）；0 = 关闭（默认 40000）' },
    { path: 'pool.v2_budget_reject', label: '预算耗尽直接拒绝', type: 'bool', hint: '关：全池预算打满仍放行（软回退，只记透支次数）；开：流式请求对外 429 让调用方退避（非流式不受影响）' },
    { path: 'pool.v2_max_in_flight', label: 'v2 单号并发上限', type: 'number', hint: 'v2 面（流式 + 改走上游流式的非流式）单账号同时最多几个在途（默认 2，1 最严）；与 v1 分开计数、互不占槽；多会话同时打一个号是 200109 风控特征' },
    { path: 'pool.breaker_threshold', label: '熔断阈值', type: 'number', hint: '连续失败几次触发熔断' },
    { path: 'pool.breaker_cooldown', label: '熔断冷却', hint: '如 10m' },
    { path: 'pool.degrade_threshold', label: '降权阈值', type: 'number' },
    { path: 'pool.degrade_cooldown', label: '降权冷却', hint: '如 10m' },
  ] },
  { title: '冷却', fields: [
    { path: 'cooldown.plan_credit', label: '额度不足冷却', hint: '如 12h；0 = 到次日 04:00' },
    { path: 'cooldown.soft_rate', label: '限流冷却基数', hint: '如 60s，连续触发指数退避' },
    { path: 'cooldown.soft_rate_max', label: '限流冷却封顶', hint: '如 2h' },
  ] },
  { title: '定时任务', fields: [
    { path: 'schedule.checkin_enabled', label: '开启签到', type: 'bool' },
    { path: 'schedule.daily_claim_enabled', label: '自动领每日积分', type: 'bool', hint: '每日 300 由无头浏览器自动过阿里云滑块领取并跨时段重试；关掉只观测流水' },
    { path: 'schedule.winter_checkin_enabled', label: '自动冬季打卡', type: 'bool', hint: '每天自动跑活动案例并结算打卡' },
    { path: 'schedule.keepalive_enabled', label: '开启保活', type: 'bool' },
    { path: 'schedule.token_renew_enabled', label: '临期自动续期（密码重登）', type: 'bool', defaultTrue: true,
      hint: '无 refresh_token 的 IAM 票（30 天）临期时用手机号+密码重登换新票；没密码的号先用当前有效票自动设密并把密码落盘（账号文件 0600）' },
    { path: 'schedule.token_renew_days', label: '续期提前天数', type: 'number', hint: '到期前多少天触发续期（默认 3，1-29）；保活按小时检查，窗口远大于检查间隔' },
    { path: 'schedule.balance_refresh_enabled', label: '定时刷余额', type: 'bool' },
    { path: 'schedule.checkin_hours', label: '签到小时', type: 'list', hint: '逗号分隔，如 9' },
    { path: 'schedule.winter_checkin_hours', label: '冬季打卡小时', type: 'list', hint: '逗号分隔，默认 9,15（失败了下午还能补一次）' },
    { path: 'schedule.browser_path', label: '无头浏览器路径', hint: '每日领积分过验证码用；留空自动查找 chromium / Chrome' },
    { path: 'schedule.daily_claim_min_interval', label: '验证码铸造最小间隔（秒）', type: 'number', hint: '两次浏览器过滑块之间至少间隔多久（默认 20）；同一出口连续铸造会被阿里云验证码风控（滑块不弹 / 票据无效）' },
    { path: 'schedule.keepalive_hours', label: '保活小时', type: 'list', hint: '默认 0-23 每小时检查一次；间隔必须小于 6h 续期窗口，收窄会漏号' },
    { path: 'schedule.concurrency', label: '任务并发', type: 'number' },
    { path: 'schedule.balance_refresh_minutes', label: '刷余额间隔（分钟）', type: 'number' },
    { path: 'schedule.new_account_grace_days', label: '新号静默期（天）', type: 'number' },
  ] },
  { title: '会话粘性', fields: [
    { path: 'session_sticky.enabled', label: '启用', type: 'bool', restart: true, hint: '默认关闭；为压低同会话跨号的风控特征而设，与模型目录缓存无关（改了要重启）' },
    { path: 'session_sticky.ttl', label: '绑定有效期', restart: true, hint: '如 30m' },
    { path: 'session_sticky.gc_interval', label: '清理间隔', restart: true, hint: '如 5m' },
    { path: 'session_sticky.prefix_affinity', label: '前缀也粘性', type: 'bool', hint: '同 system 的请求钉在一个号（多号池会退化）' },
  ] },
  { title: '服务', fields: [
    { path: 'server.read_timeout', label: '请求读超时', restart: true, hint: '如 300s' },
    { path: 'server.prefill_heartbeat_seconds', label: '首包心跳间隔（秒）', type: 'number', restart: true, hint: '上游首包前每 N 秒发 SSE 注释帧防空闲断流（经 new-api 必开）；0 = 关闭，默认 15' },
  ] },
  { title: '上游', fields: [
    { path: 'upstream.timeout_seconds', label: '短请求超时（秒）', type: 'number', restart: true },
    { path: 'upstream.header_timeout_seconds', label: '等响应头超时（秒）', type: 'number', restart: true },
    { path: 'upstream.idle_timeout_seconds', label: '流内空闲上限（秒）', type: 'number', restart: true },
    { path: 'upstream.nonstream_via_stream', label: '非流式改走上游流式（模型）', type: 'list', hint: '逗号分隔的上游 id（如 sn-minimax-m4）：这些模型的非流式请求改走上游 SSE 再聚合返回，避免长输出等响应头超时 504；留空 = 关闭' },
    { path: 'upstream.user_agent', label: 'User-Agent', restart: true, hint: '空 = 内置' },
    { path: 'upstream.client_version', label: '客户端版本', restart: true, hint: '空 = 内置' },
    { path: 'upstream.llm_base', label: 'LLM 基址', restart: true, hint: '空 = 官方' },
    { path: 'upstream.auth_base', label: '认证基址', restart: true, hint: '空 = 官方' },
    { path: 'upstream.points_base', label: '积分基址', restart: true, hint: '空 = 官方' },
    { path: 'upstream.origin', label: '站点 Origin', restart: true, hint: '空 = 官方' },
    { path: 'upstream.proxy.enabled', label: '按账号走代理', type: 'bool', hint: '每个账号固定一个出口，避免同 IP 批量查积分被风控' },
    { path: 'upstream.proxy.template', label: '代理模板', wide: true, hint: 'socks5h://user-{account}:pass@host:port；{account} 换成 uid' },
    { path: 'upstream.proxy.scope', label: '代理作用域', hint: 'points = 只积分域走代理（推荐）；all = 全部走' },
    { path: 'upstream.proxy.egress_ttl_minutes', label: '出口 IP 缓存（分钟）', type: 'number' },
    { path: 'upstream.proxy.egress_check_url', label: '出口探测地址', hint: '空 = 内置兜底列表' },
    { path: 'upstream.egress.mode', label: '本机多 IP 出口', type: 'select', options: [['off', '关闭'], ['local', 'local（按账号绑定本机公网 IP）']], hint: '对齐 ips 出口机：按 uid 均匀分到下方 IP 池，用 LocalAddr 绑源地址出网；需 network_mode: host，生效时优先于代理' },
    { path: 'upstream.egress.local_ips', label: '本机出口 IP 池', type: 'lines', wide: true, hint: '一行一个本机公网 IP（如 ips-3 的 32 个）；按最少负载均匀分配给账号，留空 = 不启用' },
  ] },
  { title: '登录与导入', fields: [
    { path: 'login.enabled', label: '允许浏览器授权', type: 'bool' },
    { path: 'login.app_name', label: '授权页客户端名' },
    { path: 'login.callback_base', label: '回调基址', hint: '本机留空；线上填 https://你的域名' },
    { path: 'import.client_dirs', label: '额外扫描目录', type: 'lines', wide: true, hint: '每行一个路径（文件或目录），用于「客户端目录」扫描' },
  ] },
  { title: '请求归档', fields: [
    { path: 'logging.request_archive_enabled', label: '记录请求', type: 'bool' },
    { path: 'logging.request_retention_days', label: '保留天数', type: 'number' },
    { path: 'logging.request_archive_max_mb', label: '上限（MB）', type: 'number' },
    { path: 'logging.request_client_info', label: '记录客户端信息', type: 'bool' },
  ] },
  { title: '生图', fields: [
    { path: 'images.enabled', label: '开启生图通道', type: 'bool', defaultTrue: true, restart: true, hint: '默认开；关掉后 /v1/images/generations 直接拒绝' },
    { path: 'images.timeout_seconds', label: '单张超时（秒）', type: 'number', restart: true, hint: '实测 49-267s（267s 是 4096x4096 压到 2880 那次），默认 600' },
    { path: 'images.aliases', label: '图片模型别名', type: 'lines', wide: true, omitIfEmpty: true,
      hint: '一行一个，默认 gpt-image-1 / gpt-image-1-mini / gpt-image-2 / gpt-image-2.5 / dall-e-2 / dall-e-3。实测上游生图忽略 model，别名只是让客户端能选中；留空 = 用默认表，要彻底禁用请到 JSON 视图写 []' },
    { path: 'images.response_format', label: '默认返回形态', type: 'select', restart: true,
      options: [['url', 'url（只回链接，默认）'], ['b64_json', 'b64_json（只回 base64）'], ['both', 'both（链接 + base64）']],
      hint: '客户端没传 response_format（或传 null/None）时用这个；显式传了以客户端为准' },
    { path: 'images.return_url', label: '提供可访问 url', type: 'bool', defaultTrue: true, restart: true,
      hint: '默认开：图落盘/传对象存储并提供 /v1/images/<id>。关掉后只能回 base64，点名要 url 会 400' },
    { path: 'images.public_base', label: 'url 对外基址', restart: true, hint: '线上填 https://你的域名；空 = 按请求 Host 推导' },
    { path: 'images.dir', label: '图片落盘目录', restart: true, hint: '空 = state 同目录 images/' },
    { path: 'images.max_total_mb', label: '图片目录上限（MB）', type: 'number', restart: true, omitIfEmpty: true,
      hint: '默认 2048，0 = 不限制。超限按修改时间删最旧的（旧链接会 404）' },
    { path: 'images.generations_accepts_image', label: 'generations 也收图', type: 'bool', restart: true,
      hint: '默认关：按 OpenAI，/v1/images/generations 只做文生图，带 image 会 400 并指向 /v1/images/edits。打开则兼容老用法（有图自动转图生图）' },
    { path: 'images.url_input', label: '接受 URL 垫图', type: 'bool', defaultTrue: true, restart: true,
      hint: '默认开：image/mask 可传 http(s) 链接。指向本网关 /v1/images/<id> 的直接读盘、不发网络请求；其余地址要过 SSRF 守卫——环回 / 私网 / 链路本地 / 云元数据 / 组播一律拒绝，这道守卫没有开关' },
    { path: 'images.url_fetch_timeout_seconds', label: 'URL 垫图下载预算（秒）', type: 'number', restart: true, omitIfEmpty: true,
      hint: '一批图共享的总预算，默认 30；单张连接 5s、响应头 10s。只在 url_input 开着时有意义' },
    { path: 'images.url_fetch_allow_hosts', label: '图源域名白名单', type: 'lines', wide: true,
      hint: '一行一个域名，留空 = 不限域名（只过 IP 守卫）。按标签边界匹配：cdn.example.com 不会放行 evilcdn.example.com' },
  ] },
  { title: '模型映射', fields: [
    { path: 'models.hidden', label: '隐藏模型', type: 'lines', wide: true, hint: '每行一个模型 id：不列出、点名也拒绝' },
    { path: 'models.include_upstream_hidden', label: '列出上游未展示的模型', type: 'bool', defaultTrue: true, restart: true, hint: '上游 visible=false 的模型仍可调用（默认模型就在其中）；关掉则 /v1/models 只列它官网展示的' },
    { path: 'models.redirect', label: '模型重定向（请求名 → 上游 id）', type: 'map', wide: true,
      hint: '每行一条，如 deepseek-flash: sn-deepseek-v4-1-flash-1017（冒号或等号都行）。上游 id 常带 sn- 这类非标准前缀，客户端用这里的干净名字调用即可；重定向名会出现在 /v1/models，与下面的 aliases 合并生效、冲突时重定向优先' },
    { path: 'aliases', label: '通用名别名（兼容旧配置）', type: 'map', wide: true, hint: '每行一条，如 gpt-4o: raccoon-chat-ml-5-5（也支持 =）。与模型重定向合并，冲突时 redirect 优先' },
  ] },
];
const CONFIG_FIELDS = (() => {
  const m = {};
  CONFIG_SCHEMA.forEach(sec => sec.fields.forEach(f => { m[f.path] = f; }));
  return m;
})();
function getPath(obj, path) {
  return path.split('.').reduce((o, k) => (o == null ? undefined : o[k]), obj);
}
function setPath(obj, path, value) {
  const keys = path.split('.');
  let cur = obj;
  for (let i = 0; i < keys.length - 1; i++) {
    if (typeof cur[keys[i]] !== 'object' || cur[keys[i]] === null) cur[keys[i]] = {};
    cur = cur[keys[i]];
  }
  cur[keys[keys.length - 1]] = value;
}
function fieldHTML(f, value) {
  const id = 'cfg-' + f.path.replace(/\./g, '-');
  const label = esc(f.label) + (f.restart ? ' <span class="tag warn">需重启</span>' : '') + ' <code>' + esc(f.path) + '</code>';
  const hint = f.hint ? '<span class="hint">' + esc(f.hint) + '</span>' : '';
  const wide = f.wide ? ' field-wide' : '';
  if (f.type === 'bool') {
    const checked = value == null ? !!f.defaultTrue : !!value;
    return '<div class="sw-item' + wide + '"><div class="switch"><span class="lb">' + label + '</span>' +
      '<input type="checkbox" id="' + id + '" data-path="' + f.path + '" data-type="bool"' + (checked ? ' checked' : '') + '></div>' + hint + '</div>';
  }
  if (f.type === 'select') {
    const opts = f.options.map(([v, t]) => '<option value="' + esc(v) + '"' + (v === value ? ' selected' : '') + '>' + esc(t) + '</option>').join('');
    return '<label class="fld' + wide + '" for="' + id + '"><span class="lb">' + label + '</span>' +
      '<select id="' + id + '" data-path="' + f.path + '" data-type="text">' + opts + '</select>' + hint + '</label>';
  }
  if (f.type === 'number') {
    return '<label class="fld' + wide + '" for="' + id + '"><span class="lb">' + label + '</span>' +
      '<input type="number" id="' + id + '" data-path="' + f.path + '" data-type="number" value="' + (value == null ? '' : esc(String(value))) + '">' + hint + '</label>';
  }
  if (f.type === 'list') {
    return '<label class="fld' + wide + '" for="' + id + '"><span class="lb">' + label + '</span>' +
      '<input type="text" id="' + id + '" data-path="' + f.path + '" data-type="list" value="' + esc((value || []).join(',')) + '">' + hint + '</label>';
  }
  if (f.type === 'lines') {
    return '<label class="fld' + wide + '" for="' + id + '"><span class="lb">' + label + '</span>' +
      '<textarea id="' + id + '" data-path="' + f.path + '" data-type="lines" spellcheck="false">' + esc((value || []).join('\n')) + '</textarea>' + hint + '</label>';
  }
  if (f.type === 'map') {
    const rows = Object.entries(value || {}).map(([k, v]) => k + ': ' + v).join('\n');
    return '<label class="fld' + wide + '" for="' + id + '"><span class="lb">' + label + '</span>' +
      '<textarea id="' + id + '" data-path="' + f.path + '" data-type="map" spellcheck="false">' + esc(rows) + '</textarea>' + hint + '</label>';
  }
  return '<label class="fld' + wide + '" for="' + id + '"><span class="lb">' + label + '</span>' +
    '<input type="' + (f.type === 'password' ? 'password' : 'text') + '" id="' + id + '" data-path="' + f.path + '" data-type="text" value="' + (value == null ? '' : esc(String(value))) + '">' + hint + '</label>';
}
function renderConfigForm() {
  const host = $('config-form');
  if (!host) return;
  const cfg = cfgLoaded || {};
  host.innerHTML = CONFIG_SCHEMA.map(sec => {
    const fields = sec.fields.map(f => fieldHTML(f, getPath(cfg, f.path))).join('');
    return '<div class="box"><header><h3>' + esc(sec.title) + '</h3></header>' +
      '<div class="pad"><div class="grid2">' + fields + '</div></div></div>';
  }).join('');
}
function collectConfigForm() {
  const out = {};
  document.querySelectorAll('#config-form [data-path]').forEach(el => {
    const path = el.dataset.path;
    const type = el.dataset.type;
    let v;
    if (type === 'bool') v = el.checked;
    else if (type === 'number') {
      if (el.value === '' && CONFIG_FIELDS[path] && CONFIG_FIELDS[path].omitIfEmpty) return;
      v = el.value === '' ? 0 : Number(el.value);
    } else if (type === 'list') {
      v = el.value.split(',').map(x => x.trim()).filter(Boolean).map(x => (isNaN(Number(x)) ? x : Number(x)));
    } else if (type === 'lines') {
      v = el.value.split('\n').map(x => x.trim()).filter(Boolean);
    } else if (type === 'map') {
      v = {};
      el.value.split('\n').forEach(line => {
        // 映射行：`请求名: 上游 id` 或 `请求名=上游 id`（也认 -> / →），与 YAML/配置习惯兼容。
        const m = line.trim().match(/^(.+?)\s*(?:->|→|=>|=|:)\s*(.+)$/);
        if (m) v[m[1].trim()] = m[2].trim();
      });
    } else v = el.value;
    // omitIfEmpty：留空不下发，让服务端 merge 后保留原有值/默认值；
    // 否则空数组会把「默认别名表」硬覆盖成 []，等于静默关掉功能。
    if ((type === 'list' || type === 'lines') && Array.isArray(v) && v.length === 0 &&
      CONFIG_FIELDS[path] && CONFIG_FIELDS[path].omitIfEmpty) return;
    setPath(out, path, v);
  });
  return out;
}
function deepMerge(base, patch) {
  const out = JSON.parse(JSON.stringify(base || {}));
  for (const [k, v] of Object.entries(patch || {})) {
    if (v && typeof v === 'object' && !Array.isArray(v) && out[k] && typeof out[k] === 'object' && !Array.isArray(out[k])) {
      out[k] = deepMerge(out[k], v);
    } else {
      out[k] = v;
    }
  }
  return out;
}
function switchConfigView(next) {
  if (next === configView) return;
  const editor = $('config-editor');
  if (next === 'json') {
    const merged = deepMerge(cfgLoaded || {}, collectConfigForm());
    if (editor) editor.value = JSON.stringify(merged, null, 2);
    if ($('config-form')) $('config-form').hidden = true;
    if ($('config-json-box')) $('config-json-box').hidden = false;
  } else {
    let parsed;
    try {
      parsed = JSON.parse(editor ? editor.value : '{}');
    } catch (e) {
      toast('JSON 语法错误，先修好再切回表单', 'err');
      return;
    }
    cfgLoaded = parsed;
    renderConfigForm();
    if ($('config-json-box')) $('config-json-box').hidden = true;
    if ($('config-form')) $('config-form').hidden = false;
  }
  configView = next;
  document.querySelectorAll('#configView button').forEach(b => b.classList.toggle('on', b.dataset.view === next));
}
if ($('configView')) $('configView').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-view]');
  if (b) switchConfigView(b.dataset.view);
});
function updateConfigSaveNote(text) {
  if (!$('cfgNote')) return;
  $('cfgNote').textContent = text || '';
  $('cfgNote').className = /需要重启/.test(text || '') ? 'restart-note' : 'note';
}
async function loadConfig() {
  try {
    const d = await api('config');
    cfgLoaded = d.config || {};
    if ($('cfgPath')) $('cfgPath').textContent = d.path || '';
    if ($('config-editor')) $('config-editor').value = JSON.stringify(cfgLoaded, null, 2);
    renderConfigForm();
    updateConfigSaveNote('');
  } catch (e) {
    if (!/密钥无效/.test(e.message || '')) toast('读取配置失败：' + e.message, 'err');
  }
}
if ($('btnCfgReload')) $('btnCfgReload').onclick = async () => {
  await loadConfig();
  toast('已重新读取', 'ok');
};
if ($('cfgForm')) $('cfgForm').onsubmit = async ev => {
  ev.preventDefault();
  const btn = $('btnCfgSave');
  let payload, path;
  if (configView === 'json') {
    try {
      payload = JSON.parse(($('config-editor') && $('config-editor').value) || '');
    } catch (e) {
      updateConfigSaveNote('JSON 语法错误：' + e.message);
      toast('JSON 语法错误：' + e.message, 'err');
      return;
    }
    path = 'config?mode=replace';
  } else {
    payload = collectConfigForm();
    path = 'config';
  }
  if (btn) { btn.disabled = true; btn.textContent = '保存中…'; }
  try {
    const r = await api(path, { method: 'POST', body: payload });
    const need = (r.restart_required || []).filter(Boolean);
    updateConfigSaveNote(need.length ? '已保存。以下字段需要重启进程才生效：' + need.join('、') : '已保存并热生效。');
    toast(need.length ? '配置已保存，其中 ' + need.length + ' 项需重启进程生效' : '配置已保存并立即生效', 'ok');
    // 密钥可能已改：本次会话沿用新值，避免下一次轮询被 401。
    if (payload && typeof payload.api_key === 'string' && payload.api_key.trim()) {
      localStorage.setItem(LS_KEY, payload.api_key.trim());
    }
    await loadConfig();
    await loadOverview(true);
  } catch (e) {
    updateConfigSaveNote(e.message);
    toast('保存失败：' + e.message, 'err');
  } finally {
    if (btn) { btn.disabled = false; btn.textContent = '保存配置'; }
  }
};

/* ── 添加账号弹层（五种通道）────────────────────────────────────────── */
const smsState = { verificationID: '', captcha: 'idle' };
const qrState = { id: null, timer: null };
const deviceState = { id: null, url: '', timer: null };

function openAdd() {
  const m = $('addVeil');
  if (!m) return;
  m.classList.add('on');
  switchAddTab('paste');
  const content = $('import-content');
  if (content) content.value = '';
  // 密码只活在这一次提交里：重开或关闭都不留在 DOM 里
  if ($('pwd-password')) $('pwd-password').value = '';
  if ($('pwd-status')) $('pwd-status').textContent = '';
  if ($('auto-auth-password')) $('auto-auth-password').value = '';
  if ($('auto-auth-status')) $('auto-auth-status').textContent = '';
}
function closeAdd() {
  const m = $('addVeil');
  if (m) m.classList.remove('on');
  if ($('pwd-password')) $('pwd-password').value = '';
  if ($('auto-auth-password')) $('auto-auth-password').value = '';
  if ($('auto-auth-status')) $('auto-auth-status').textContent = '';
  stopLoginTimers();
  // 关掉添加账号弹层时，把该流程开的内嵌授权浏览器一并收掉，别留孤儿会话。
  if (browserState.open && browserState.kind === 'url') closeBrowser(true);
}
if ($('btnAdd')) $('btnAdd').onclick = openAdd;
if ($('btnCloseAdd')) $('btnCloseAdd').onclick = closeAdd;
if ($('addVeil')) $('addVeil').addEventListener('click', ev => { if (ev.target === $('addVeil')) closeAdd(); });
addEventListener('keydown', ev => {
  if (ev.key === 'Escape' && $('addVeil') && $('addVeil').classList.contains('on')) closeAdd();
});
function switchAddTab(tab) {
  if (!['paste', 'qr', 'device', 'client', 'sms', 'password'].includes(tab)) tab = 'paste';
  document.querySelectorAll('#addTabs .tab').forEach(b => b.classList.toggle('on', b.dataset.tab === tab));
  document.querySelectorAll('#addVeil .tab-panel').forEach(p => { p.hidden = p.id !== 'addTab-' + tab; });
  if (tab === 'qr') startQr();
  if (tab === 'device') renderCallbackBase();
  if (tab === 'client') scanClient();
  if (tab === 'sms') prepareSms();
}
if ($('addTabs')) $('addTabs').addEventListener('click', ev => {
  const b = ev.target.closest('.tab');
  if (b) switchAddTab(b.dataset.tab);
});

/* 粘贴凭证导入 */
if ($('btn-import-submit')) $('btn-import-submit').onclick = async e => {
  const content = ($('import-content') && $('import-content').value || '').trim();
  if (!content) { toast('请先粘贴内容', 'warn'); return; }
  const btn = e.currentTarget;
  btn.disabled = true;
  const old = btn.textContent;
  btn.textContent = '导入中…';
  try {
    const r = await api('accounts/import', { method: 'POST', body: { content } });
    toast('已导入 ' + (r.nickname || r.uid), 'ok');
    if ($('import-content')) $('import-content').value = '';
    closeAdd();
    await loadOverview(true);
  } catch (err) {
    if (!/密钥无效/.test(err.message || '')) toast(err.message, 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
};

/* 扫码 */
async function startQr() {
  stopQrTimer();
  const status = $('qr-status');
  if (status) { status.textContent = '正在生成二维码…'; status.className = 'qr-status'; }
  try {
    const r = await api('login/qr/start', { method: 'POST' });
    qrState.id = r.id;
    const img = $('qr-image');
    if (img) {
      img.src = PANEL_BASE + '/panel/api/login/qr/png?id=' + encodeURIComponent(r.id) + '&key=' + encodeURIComponent(localStorage.getItem(LS_KEY) || '');
      img.hidden = false;
    }
    if (status) status.textContent = '等待扫码（微信扫一扫）';
    qrState.timer = setInterval(() => pollQr(r.id), 2000);
  } catch (e) {
    if (status) { status.textContent = e.message; status.className = 'qr-status bad'; }
  }
}
async function pollQr(id) {
  try {
    const r = await api('login/qr/poll?id=' + encodeURIComponent(id));
    const status = $('qr-status');
    if (r.done) {
      stopQrTimer();
      if (status) { status.textContent = '已入池：' + (r.nickname || r.uid); status.className = 'qr-status ok'; }
      toast('扫码登录成功', 'ok');
      await loadOverview(true);
      setTimeout(closeAdd, 1200);
    } else if (status) {
      status.textContent = r.status || '';
    }
  } catch (e) {
    stopQrTimer();
    const status = $('qr-status');
    if (status) { status.textContent = e.message; status.className = 'qr-status bad'; }
  }
}
function stopQrTimer() { if (qrState.timer) { clearInterval(qrState.timer); qrState.timer = null; } }
if ($('btn-qr-start')) $('btn-qr-start').onclick = startQr;

/* 自动授权（优先用脚本过滑块）：后端密码登录 → 无头浏览器打开授权页 → 点确认授权
   → 人类轨迹拖滑块 → 授权码换票入池；自动过不了后端回 {ok:false, manual:true, id, url}，
   这里自动切到内嵌浏览器让用户手动完成（同一个 DeviceLogin 会话，pollDevice 照常入池）。 */
if ($('btn-auto-auth')) $('btn-auto-auth').onclick = async e => {
  const phone = (($('auto-auth-phone') && $('auto-auth-phone').value) || '').trim();
  const password = (($('auto-auth-password') && $('auto-auth-password').value) || '');
  const status = $('auto-auth-status');
  const showStatus = text => { if (status) status.textContent = text || ''; };
  if (!phone || !password) { showStatus('需要手机号和账号密码'); toast('填手机号和账号密码', 'warn'); return; }
  const btn = e.currentTarget;
  const old = btn.textContent;
  btn.disabled = true;
  btn.textContent = '自动授权中…';
  showStatus('密码登录 → 打开授权页 → 自动过安全验证（约 10–40 秒）…');
  try {
    const r = await api('login/device/auto', {
      method: 'POST',
      body: { phone: phone, password: password },
      timeoutMs: 200000,
    });
    if (r.ok) {
      showStatus('已入池：' + (r.nickname || r.uid) + (r.has_refresh ? '（含 refresh_token）' : ''));
      toast('自动授权成功，已入池：' + (r.nickname || r.uid), 'ok');
      if ($('auto-auth-password')) $('auto-auth-password').value = '';
      await loadOverview(true);
      setTimeout(closeAdd, 1200);
      return;
    }
    // 自动过不了 → 转内嵌浏览器人工完成
    deviceState.id = r.id;
    deviceState.url = r.url;
    const reason = r.error || '自动过验证未成功';
    showStatus('自动未成功：' + reason + '；已转内嵌浏览器手动授权');
    if ($('device-status')) $('device-status').textContent = '请在内嵌浏览器里登录并确认授权（遇到滑块手动拖过）…';
    toast('自动过滑块未成功，已切到内嵌浏览器手动完成', 'warn');
    stopDeviceTimer();
    deviceState.timer = setInterval(() => pollDevice(r.id), 2000);
    await openBrowser({ kind: 'url', url: r.url, title: '浏览器授权 · Raccoon' });
  } catch (err) {
    showStatus(err.message || '自动授权失败');
    if (!/密钥无效/.test(err.message || '')) toast(err.message || '自动授权失败', 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
};
/* 浏览器授权：优先用面板内嵌浏览器（服务器侧 Chrome 能直接访问回调地址，
   用户也能在画面里亲手过滑块/登录）；外部新窗口保留作兜底。 */
if ($('btn-device-start')) $('btn-device-start').onclick = async () => {
  const status = $('device-status');
  if (status) status.textContent = '正在创建会话…';
  try {
    const r = await api('login/device/start', { method: 'POST' });
    deviceState.id = r.id;
    deviceState.url = r.url;
    if (status) status.textContent = '已在内嵌浏览器打开授权页，登录并确认授权后自动入池…';
    deviceState.timer = setInterval(() => pollDevice(r.id), 2000);
    await openBrowser({ kind: 'url', url: r.url, title: '浏览器授权 · Raccoon' });
  } catch (e) {
    if (status) status.textContent = e.message;
  }
};
if ($('btn-device-external')) $('btn-device-external').onclick = () => {
  const url = deviceState.url;
  if (!url) { toast('先点「内嵌浏览器打开」生成授权链接', 'warn'); return; }
  const win = window.open(url, '_blank', 'noopener');
  if (!win) toast('弹窗被拦截，请点「复制授权链接」手动打开', 'warn');
};
if ($('btn-device-copy')) $('btn-device-copy').onclick = async () => {
  const url = deviceState.url;
  if (!url) { toast('先点「打开授权页」生成链接', 'warn'); return; }
  try {
    await navigator.clipboard.writeText(url);
    toast('授权链接已复制', 'ok');
  } catch (e) {
    prompt('复制这条授权链接：', url);
  }
};
async function pollDevice(id) {
  try {
    const r = await api('login/device/poll?id=' + encodeURIComponent(id));
    const status = $('device-status');
    if (r.done) {
      stopDeviceTimer();
      if (status) status.textContent = '已入池：' + (r.nickname || r.uid);
      toast('授权登录成功', 'ok');
      await loadOverview(true);
      if (browserState.open && browserState.kind === 'url') closeBrowser(true);
      setTimeout(closeAdd, 1200);
    } else if (status) {
      status.textContent = r.status || '';
    }
  } catch (e) {
    stopDeviceTimer();
    if ($('device-status')) $('device-status').textContent = e.message;
  }
}
function stopDeviceTimer() { if (deviceState.timer) { clearInterval(deviceState.timer); deviceState.timer = null; } }
function stopLoginTimers() { stopQrTimer(); stopDeviceTimer(); }
function renderCallbackBase() {
  const base = (overviewData && overviewData.callback_base) || '';
  const code = $('callback-base'), warn = $('device-warn');
  if (base) {
    if (code) code.textContent = base + '/auth/callback';
    if (warn) warn.hidden = true;
  } else {
    if (code) code.textContent = '（未配置）';
    if (warn) {
      warn.hidden = false;
      warn.textContent = '当前无法自动回跳：请在 config.json 里设置 login.callback_base' +
        '（例如 https://xhx2api.1task.cn），或直接用「粘贴凭证」。';
    }
  }
}

/* 客户端目录扫描 */
let scanCandidates = [];
async function scanClient() {
  const status = $('client-status'), list = $('client-list');
  if (status) status.textContent = '扫描中…';
  if (list) list.innerHTML = '';
  if ($('btn-client-import')) $('btn-client-import').disabled = true;
  try {
    const r = await api('accounts/scan');
    scanCandidates = (r.candidates || []).filter(c => !c.error && !c.verify_error && c.uid);
    renderScanList(r);
    if ($('btn-client-import')) $('btn-client-import').disabled = scanCandidates.length === 0;
    if (status) {
      status.textContent = scanCandidates.length
        ? '找到 ' + scanCandidates.length + ' 个可用凭据'
        : '没找到可用凭据（已查 ' + ((r.locations || []).length) + ' 个位置）';
    }
  } catch (e) {
    if (!/密钥无效/.test(e.message || '')) toast(e.message, 'err');
    if (status) status.textContent = '扫描失败：' + e.message;
  }
}
function renderScanList(r) {
  const list = $('client-list');
  if (!list) return;
  const all = r.candidates || [];
  const usable = all.filter(c => !c.error && !c.verify_error && c.uid);
  const broken = all.filter(c => c.error || c.verify_error || !c.uid);
  if ($('client-empty')) $('client-empty').hidden = all.length > 0;
  const parts = [];
  for (const c of usable) {
    const exp = c.expires_at ? new Date(c.expires_at).toLocaleDateString('zh-CN') : '未知';
    const tags = [];
    if (c.already_imported) tags.push('已在池（会更新票）');
    if (c.note) tags.push(c.note);
    parts.push('<label class="scan-item picked"><input type="checkbox" class="scan-pick" value="' + esc(c.path) + '" checked>' +
      '<div class="body"><div class="who">' + esc(c.nickname || c.uid) + ' <span class="hint">#' + esc(c.uid) + '</span></div>' +
      '<div class="path" title="' + esc(c.path) + '">' + esc(c.path) + '</div>' +
      '<div class="meta">' + (c.phone ? '手机 ' + esc(c.phone) + ' · ' : '') + '到期 ' + esc(exp) +
      (tags.length ? ' · ' + esc(tags.join(' · ')) : '') + '</div></div></label>');
  }
  for (const c of broken) {
    parts.push('<div class="scan-item"><div class="body"><div class="who bad">读不出来</div>' +
      '<div class="path" title="' + esc(c.path) + '">' + esc(c.path) + '</div>' +
      '<div class="meta bad">' + esc(c.error || c.verify_error || '未知错误') + '</div></div></div>');
  }
  if (!all.length) {
    const paths = (r.locations || []).map(l => (l.exists ? '✓ ' : '· ') + l.path).join('\n');
    parts.push('<div class="scan-item"><div class="body"><div class="meta">已检查以下位置（✓ = 文件存在）：</div>' +
      '<div class="path" style="white-space:pre-wrap">' + esc(paths) + '</div></div></div>');
  }
  list.innerHTML = parts.join('');
  list.querySelectorAll('.scan-pick').forEach(el => {
    el.addEventListener('change', () => { el.closest('.scan-item').classList.toggle('picked', el.checked); });
  });
}
if ($('btn-client-scan')) $('btn-client-scan').onclick = scanClient;
if ($('btn-client-import')) $('btn-client-import').onclick = async e => {
  const picked = Array.from(document.querySelectorAll('.scan-pick:checked')).map(el => el.value);
  if (!picked.length) { toast('先勾选要导入的凭据', 'warn'); return; }
  const btn = e.currentTarget;
  btn.disabled = true;
  const old = btn.textContent;
  btn.textContent = '导入中…';
  try {
    const r = await api('accounts/scan/import', { method: 'POST', body: { paths: picked } });
    const ok = (r.results || []).filter(x => x.ok);
    const failed = (r.results || []).filter(x => !x.ok);
    if (ok.length) toast('已导入 ' + ok.length + ' 个账号', 'ok');
    if (failed.length) toast('失败 ' + failed.length + ' 个：' + failed[0].error, 'err');
    await loadOverview(true);
    if (ok.length) closeAdd(); else scanClient();
  } catch (err) {
    if (!/密钥无效/.test(err.message || '')) toast(err.message, 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
};

/* 手机号验证码：上游 /send_sms 强制要求阿里云验证码票据（实测假票 → 100006） */
function loadScript(src, timeoutMs) {
  return new Promise((resolve, reject) => {
    const existing = document.querySelector('script[src="' + src + '"]');
    if (existing && window.initAliyunCaptcha) { resolve(); return; }
    const el = document.createElement('script');
    const timer = setTimeout(() => { el.remove(); reject(new Error('加载超时')); }, timeoutMs || 15000);
    el.src = src;
    el.async = true;
    el.onload = () => { clearTimeout(timer); resolve(); };
    el.onerror = () => { clearTimeout(timer); reject(new Error('脚本加载失败（域名可能不在白名单）')); };
    document.head.appendChild(el);
  });
}
async function prepareSms() {
  if (smsState.captcha !== 'idle') return;
  smsState.captcha = 'loading';
  const status = $('sms-status');
  if (status) status.textContent = '正在加载人机验证…';
  try {
    const cfg = await api('login/sms/config');
    window.AliyunCaptchaConfig = { region: cfg.region, prefix: cfg.prefix };
    await loadScript('https://o.alicdn.com/captcha-frontend/aliyunCaptcha/AliyunCaptcha.js', 12000);
    window.initAliyunCaptcha({
      SceneId: cfg.scene,
      mode: 'popup',
      element: '#captcha-element',
      button: '#btn-sms-send',
      language: 'cn',
      slideStyle: { width: 360, height: 40 },
      getInstance(inst) { if (inst) smsState.captcha = 'ready'; },
      onError() { smsCaptchaFailed('人机验证加载失败'); },
      onClose(reason) { if (reason && reason !== 'userDismiss') smsCaptchaFailed('人机验证被关闭'); },
      async captchaVerifyCallback(param) {
        try {
          await sendSmsWith(param);
          return { captchaResult: true, bizResult: true };
        } catch (err) {
          smsCaptchaFailed(err.message);
          return { captchaResult: false, bizResult: false };
        }
      },
    });
    if (status) status.textContent = '点「发送验证码」会弹出人机验证';
  } catch (e) {
    smsCaptchaFailed(e.message || '加载失败');
  }
}
function smsCaptchaFailed(msg) {
  smsState.captcha = 'failed';
  const status = $('sms-status');
  if (status) status.textContent = '人机验证不可用：' + msg + '。可以展开下面的「手动填票据」，或改用「浏览器授权」。';
  const manual = $('sms-manual');
  if (manual) manual.open = true;
}
async function sendSmsWith(captchaParam) {
  const phone = ($('sms-phone') && $('sms-phone').value || '').trim();
  if (!phone) throw new Error('先填手机号');
  if (!captchaParam) throw new Error('没拿到人机验证票据');
  const r = await api('login/sms/send', {
    method: 'POST',
    body: {
      phone,
      captcha_param: captchaParam,
      inviter_user_id: ($('sms-inviter') && $('sms-inviter').value || '').trim(),
      invite_code: ($('sms-invite-code') && $('sms-invite-code').value || '').trim(),
      login_via: ($('sms-channel') && $('sms-channel').value) || 'iam',
    },
  });
  smsState.verificationID = r.verification_id || '';
  if ($('sms-status')) $('sms-status').textContent = '验证码已发送，请查收短信';
  if ($('sms-code')) $('sms-code').focus();
  toast('验证码已发送', 'ok');
}
if ($('btn-sms-send-manual')) $('btn-sms-send-manual').onclick = async e => {
  const btn = e.currentTarget;
  btn.disabled = true;
  try {
    await sendSmsWith(($('sms-captcha-manual') && $('sms-captcha-manual').value || '').trim());
  } catch (err) {
    if ($('sms-status')) $('sms-status').textContent = err.message;
    toast(err.message, 'err');
  } finally {
    btn.disabled = false;
    btn.classList.remove('loading');
  }
};
if ($('btn-sms-login')) $('btn-sms-login').onclick = async e => {
  const phone = ($('sms-phone') && $('sms-phone').value || '').trim();
  const code = ($('sms-code') && $('sms-code').value || '').trim();
  if (!phone || !code) { toast('填手机号和验证码', 'warn'); return; }
  const btn = e.currentTarget;
  btn.disabled = true;
  const old = btn.textContent;
  btn.textContent = '登录中…';
  try {
    const r = await api('login/sms/verify', {
      method: 'POST',
      timeoutMs: 90000,
      body: {
        phone, code,
        verification_id: smsState.verificationID || '',
        inviter_user_id: ($('sms-inviter') && $('sms-inviter').value || '').trim(),
        invite_code: ($('sms-invite-code') && $('sms-invite-code').value || '').trim(),
        login_via: ($('sms-channel') && $('sms-channel').value) || 'iam',
      },
    });
    toast((r.updated ? '已更新 ' : '已导入 ') + ((r.account && (r.account.nickname || r.account.uid)) || ''), 'ok');
    if ($('sms-code')) $('sms-code').value = '';
    smsState.verificationID = '';
    closeAdd();
    await loadOverview(true);
  } catch (err) {
    if (!/密钥无效/.test(err.message || '')) {
      if ($('sms-status')) $('sms-status').textContent = err.message;
      toast(err.message, 'err');
    }
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
};

/* 账号密码登录：上游 /api/iam/v1/auth/login/password/phone（不需要验证码） */
if ($('btn-pwd-login')) $('btn-pwd-login').onclick = async e => {
  const phone = ($('pwd-phone') && $('pwd-phone').value || '').trim();
  const password = ($('pwd-password') && $('pwd-password').value) || '';
  if (!phone || !password) { toast('填手机号和密码', 'warn'); return; }
  const btn = e.currentTarget;
  btn.disabled = true;
  const old = btn.textContent;
  btn.textContent = '登录中…';
  try {
    const r = await api('login/password', {
      method: 'POST',
      timeoutMs: 60000,
      body: { phone, password },
    });
    toast((r.updated ? '已更新 ' : '已导入 ') + ((r.account && (r.account.nickname || r.account.uid)) || ''), 'ok');
    if ($('pwd-password')) $('pwd-password').value = '';
    if ($('pwd-status')) $('pwd-status').textContent = '';
    closeAdd();
    await loadOverview(true);
  } catch (err) {
    if (!/密钥无效/.test(err.message || '')) {
      if ($('pwd-status')) $('pwd-status').textContent = err.message;
      toast(err.message, 'err');
    }
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
};
if ($('pwd-password')) $('pwd-password').addEventListener('keydown', ev => {
  if (ev.key === 'Enter') {
    ev.preventDefault();
    if ($('btn-pwd-login')) $('btn-pwd-login').click();
  }
});

/* 用现有 IAM 票给接码号设登录密码（密码只随请求转发，不落盘、不写日志） */
const setPwdState = { uid: '' };
function openSetPassword(uid, nickname) {
  setPwdState.uid = uid || '';
  const m = $('setpwdVeil');
  if (!m) return;
  if ($('setpwd-target')) $('setpwd-target').textContent = (nickname ? nickname + ' · ' : '') + 'uid ' + uid;
  ['setpwd-new', 'setpwd-confirm'].forEach(id => { if ($(id)) $(id).value = ''; });
  if ($('setpwd-status')) $('setpwd-status').textContent = '';
  m.classList.add('on');
  if ($('setpwd-new')) $('setpwd-new').focus();
}
function closeSetPassword() {
  const m = $('setpwdVeil');
  if (m) m.classList.remove('on');
  setPwdState.uid = '';
  ['setpwd-new', 'setpwd-confirm'].forEach(id => { if ($(id)) $(id).value = ''; });
  if ($('setpwd-status')) $('setpwd-status').textContent = '';
}
function pwdRuleOK(pw) {
  if (!/^[\x21-\x7e]{8,32}$/.test(pw)) return false;
  return [/[a-z]/, /[A-Z]/, /[0-9]/, /[\x21-\x2f\x3a-\x40\x5b-\x60\x7b-\x7e]/].filter(re => re.test(pw)).length >= 3;
}
if ($('btn-setpwd-cancel')) $('btn-setpwd-cancel').onclick = closeSetPassword;
if ($('setpwdVeil')) $('setpwdVeil').addEventListener('click', ev => { if (ev.target === $('setpwdVeil')) closeSetPassword(); });
addEventListener('keydown', ev => {
  if (ev.key === 'Escape' && $('setpwdVeil') && $('setpwdVeil').classList.contains('on')) closeSetPassword();
});
if ($('btn-setpwd-save')) $('btn-setpwd-save').onclick = async e => {
  const uid = setPwdState.uid;
  const pw = ($('setpwd-new') && $('setpwd-new').value) || '';
  const confirmPw = ($('setpwd-confirm') && $('setpwd-confirm').value) || '';
  const show = msg => { if ($('setpwd-status')) $('setpwd-status').textContent = msg; };
  if (!uid) return;
  if (!pwdRuleOK(pw)) { show('密码需 8–32 位非空格英文字符，大写字母 / 小写字母 / 数字 / 特殊字符至少三类'); return; }
  if (pw !== confirmPw) { show('两次输入的密码不一致'); return; }
  const btn = e.currentTarget;
  btn.disabled = true;
  const old = btn.textContent;
  btn.textContent = '保存中…';
  show('');
  try {
    await api('accounts/' + encodeURIComponent(uid) + '/set-password', {
      method: 'POST',
      timeoutMs: 40000,
      body: { password: pw },
    });
    toast('已设置密码，之后可用手机号+密码登录', 'ok');
    closeSetPassword();
  } catch (err) {
    if (!/密钥无效/.test(err.message || '')) {
      show(err.message);
      toast(err.message, 'err');
    }
  } finally {
    btn.disabled = false;
    btn.textContent = old;
  }
};

/* ── 内嵌浏览器（手动过安全验证 / 浏览器授权）──────────────────────
 * 画面：/panel/api/browser/ws?ticket=… 二进制 JPEG 帧 → <canvas>
 * 输入：Pointer / Wheel / Keyboard / Paste → JSON 命令（mouse/wheel/text/key/reload/stop）
 * 坐标：canvas 显示尺寸按 meta.width/height 等比映射到远程 1280×800 视口 */
const browserState = {
  open: false, ws: null, sessionId: '', kind: '', uid: '', title: '',
  meta: { width: 1280, height: 800 },
  decoding: false, pendingFrame: null,
  dragDown: false, pendingMove: null, moveRaf: 0,
  closingByResult: false,
};

function browserOverlay(text, isErr) {
  const ov = $('browserOverlay');
  if (!ov) return;
  if (!text) { ov.hidden = true; return; }
  ov.hidden = false;
  ov.textContent = text;
  ov.classList.toggle('err', !!isErr);
}
function browserStatus(text) {
  const el = $('browserStatus');
  if (el) el.textContent = text || '—';
}
function browserSend(obj) {
  const ws = browserState.ws;
  if (!ws || ws.readyState !== 1) return false;
  try { ws.send(JSON.stringify(obj)); return true; } catch (e) { return false; }
}
function browserMetaWH() {
  const m = browserState.meta || {};
  return { w: Number(m.width) || 1280, h: Number(m.height) || 800 };
}
/* 画布的像素尺寸必须等于远程浏览器真实视口（meta）。否则帧会被拉伸，鼠标
   坐标按声明尺寸反算就会偏移（真机实测：视口 1280×661 被当成 1280×800 时，
   滑块处 y 偏 66px，正好点在手柄外面 → 拖不动、看着像没反应）。 */
function browserSyncCanvasSize() {
  const cv = $('browserCanvas');
  if (!cv) return;
  const { w, h } = browserMetaWH();
  if (cv.width === w && cv.height === h) return;
  cv.width = w;
  cv.height = h;
  try {
    const ctx = cv.getContext('2d');
    ctx.fillStyle = '#0b0d12';
    ctx.fillRect(0, 0, w, h);
  } catch (e) {}
}
function browserPoint(ev) {
  const cv = $('browserCanvas');
  const rect = cv.getBoundingClientRect();
  const { w, h } = browserMetaWH();
  const x = (ev.clientX - rect.left) * (w / (rect.width || 1));
  const y = (ev.clientY - rect.top) * (h / (rect.height || 1));
  return {
    x: Math.round(Math.max(0, Math.min(w, x)) * 10) / 10,
    y: Math.round(Math.max(0, Math.min(h, y)) * 10) / 10,
  };
}
function decodeBrowserFrame(buf) {
  const st = browserState;
  if (st.decoding) { st.pendingFrame = buf; return; }
  st.decoding = true;
  (async () => {
    try {
      const blob = new Blob([buf], { type: 'image/jpeg' });
      let img;
      if (window.createImageBitmap) {
        img = await createImageBitmap(blob);
      } else {
        img = await new Promise((resolve, reject) => {
          const im = new Image();
          im.onload = () => resolve(im);
          im.onerror = reject;
          im.src = URL.createObjectURL(blob);
        });
      }
      const cv = $('browserCanvas');
      if (cv && st.open) {
        browserSyncCanvasSize();
        cv.getContext('2d').drawImage(img, 0, 0, cv.width, cv.height);
      }
      if (img && img.close) img.close();
    } catch (e) {}
    st.decoding = false;
    if (st.pendingFrame) {
      const next = st.pendingFrame;
      st.pendingFrame = null;
      decodeBrowserFrame(next);
    }
  })();
}
function handleBrowserEvent(msg) {
  const st = browserState;
  if (!msg || typeof msg !== 'object') return;
  if (msg.type === 'state') {
    if (msg.meta && msg.meta.width && msg.meta.height) {
      st.meta = msg.meta;
      browserSyncCanvasSize();
    }
    if (msg.state === 'starting') {
      browserStatus('页面加载中…');
    } else if (msg.state === 'live') {
      browserOverlay('');
      browserStatus(st.kind === 'daily_claim'
        ? '页面已就绪：请拖动画面里的滑块完成安全验证，通过后自动提交领取'
        : '页面已就绪：可直接在画面里操作（登录 / 确认授权 / 拖动滑块）');
      const cv = $('browserCanvas');
      if (cv) { try { cv.focus({ preventScroll: true }); } catch (e) { cv.focus(); } }
    } else if (msg.state === 'error') {
      browserOverlay(msg.message || '会话出错', true);
      browserStatus('出错');
    } else if (msg.state === 'closed') {
      if (!st.closingByResult && st.open) {
        browserOverlay(msg.message || '会话已结束', false);
        browserStatus('会话已结束');
      }
    }
  } else if (msg.type === 'notice') {
    browserStatus(msg.message || '');
    if (!st.closingByResult) browserOverlay('');
    if (msg.message) toast(msg.message, 'warn');
  } else if (msg.type === 'result') {
    if (msg.ok) {
      st.closingByResult = true;
      const text = msg.message || '完成';
      browserStatus(text);
      browserOverlay(text, false);
      toast(text, 'ok');
      if (st.uid) {
        loadOverview(true);
        if (view === 'points') loadPoints(true);
      }
      setTimeout(() => { if (st.closingByResult) closeBrowser(true); }, 1500);
    } else if (msg.retry) {
      browserStatus(msg.message || '验证码未被接受，正在重新加载页面…');
      browserOverlay((msg.message || '请重新拖动滑块') + '\n页面即将刷新，请重新拖动滑块', false);
      setTimeout(() => { if (st.open && !st.closingByResult) browserOverlay(''); }, 1600);
    } else {
      browserStatus(msg.message || '操作失败');
      browserOverlay(msg.message || '操作失败', true);
      toast(msg.message || '操作失败', 'err');
    }
  }
}
function connectBrowserWS(wsPath) {
  if (PANEL_BASE && wsPath.startsWith('/panel/')) wsPath = PANEL_BASE + wsPath;
  const proto = location.protocol === 'https:' ? 'wss://' : 'ws://';
  let ws;
  try {
    ws = new WebSocket(proto + location.host + wsPath);
  } catch (e) {
    browserOverlay('连接内嵌浏览器失败：' + e.message, true);
    return;
  }
  ws.binaryType = 'arraybuffer';
  browserState.ws = ws;
  ws.onopen = () => { if (browserState.open) browserStatus('已连接，等待页面画面…'); };
  ws.onmessage = ev => {
    if (ev.data instanceof ArrayBuffer) { decodeBrowserFrame(ev.data); return; }
    try { handleBrowserEvent(JSON.parse(ev.data)); } catch (e) {}
  };
  ws.onerror = () => {
    if (browserState.open && !browserState.closingByResult) browserStatus('连接异常');
  };
  ws.onclose = () => {
    if (browserState.ws === ws) browserState.ws = null;
    if (!browserState.open || browserState.closingByResult) return;
    browserStatus('连接已断开');
    const ov = $('browserOverlay');
    if (ov && ov.hidden) browserOverlay('连接已断开，可关闭后重试', true);
  };
}
async function openBrowser(opts) {
  const veil = $('browserVeil');
  if (!veil) return;
  browserState.open = true;
  browserState.closingByResult = false;
  browserState.kind = opts.kind || '';
  browserState.uid = opts.uid || '';
  browserState.dragDown = false;
  browserState.pendingMove = null;
  $('browserTitle').textContent = opts.title || '内嵌浏览器';
  browserStatus('正在启动无头浏览器…');
  browserOverlay('正在启动无头浏览器…（如后台自动领取正占用会先中断它，最多等约 25 秒）', false);
  const trigBtn = $('btnBrowserTrigger');
  if (trigBtn) trigBtn.hidden = (opts.kind !== 'daily_claim');
  const cv = $('browserCanvas');
  if (cv) {
    const ctx = cv.getContext('2d');
    ctx.fillStyle = '#0b0d12';
    ctx.fillRect(0, 0, cv.width, cv.height);
  }
  veil.classList.add('on');
  if (browserState.ws) {
    try { browserState.ws.onclose = null; browserState.ws.close(); } catch (e) {}
    browserState.ws = null;
  }
  try {
    const r = await api('browser/start', { method: 'POST', body: opts, timeoutMs: 45000 });
    if (!browserState.open) return; // 启动期间用户已点关闭
    browserState.sessionId = r.session_id || '';
    browserState.kind = r.kind || browserState.kind;
    browserState.uid = r.uid || browserState.uid;
    if (r.title) $('browserTitle').textContent = r.title;
    if (r.meta && r.meta.width && r.meta.height) browserState.meta = r.meta;
    connectBrowserWS(r.ws || ('/panel/api/browser/ws?ticket=' + encodeURIComponent(r.ticket || '')));
  } catch (e) {
    browserOverlay(e.message || '启动失败', true);
    browserStatus('启动失败');
    if (!/密钥无效/.test(e.message || '')) toast(e.message || '启动失败', 'err');
  }
}
function openManualClaim(uid) {
  const acc = ((overviewData && overviewData.accounts) || []).find(x => x.uid === uid);
  const name = (acc && (acc.nickname || acc.uid)) || uid;
  return openBrowser({ kind: 'daily_claim', uid: uid, title: '每日积分 · 手动过验证（' + name + '）' });
}
function closeBrowser(stopSession) {
  const st = browserState;
  const sid = st.sessionId;
  const wasOpen = st.open;
  st.open = false;
  st.closingByResult = false;
  st.dragDown = false;
  st.pendingMove = null;
  if (st.ws) {
    if (stopSession !== false) { try { st.ws.send(JSON.stringify({ t: 'stop' })); } catch (e) {} }
    try { st.ws.onclose = null; st.ws.close(); } catch (e) {}
    st.ws = null;
  }
  const veil = $('browserVeil');
  if (veil) veil.classList.remove('on');
  browserOverlay('正在启动无头浏览器…', false);
  browserStatus('—');
  if (wasOpen && sid && stopSession !== false) {
    api('browser/stop', { method: 'POST', body: { session_id: sid }, timeoutMs: 8000 }).catch(() => {});
  }
}
const BROWSER_KEY_CODES = {
  Backspace: 8, Tab: 9, Enter: 13, Shift: 16, Control: 17, Alt: 18, Escape: 27,
  PageUp: 33, PageDown: 34, End: 35, Home: 36, ArrowLeft: 37, ArrowUp: 38, ArrowRight: 39, ArrowDown: 40, Delete: 46,
};
function browserKeyCode(ev) {
  if (ev.keyCode) return ev.keyCode;
  if (ev.key && ev.key.length === 1) return ev.key.toUpperCase().charCodeAt(0);
  return BROWSER_KEY_CODES[ev.key] || 0;
}
function browserModifiers(ev) {
  return (ev.altKey ? 1 : 0) | (ev.ctrlKey ? 2 : 0) | (ev.metaKey ? 4 : 0) | (ev.shiftKey ? 8 : 0);
}
function bindBrowserInput() {
  const cv = $('browserCanvas');
  if (!cv || cv.dataset.bound) return;
  cv.dataset.bound = '1';
  const queueMove = (p, buttons) => {
    const st = browserState;
    st.pendingMove = { t: 'mouse', type: 'mouseMoved', x: p.x, y: p.y, button: 'none', buttons: buttons };
    if (!st.moveRaf) {
      st.moveRaf = requestAnimationFrame(() => {
        st.moveRaf = 0;
        const m = st.pendingMove;
        st.pendingMove = null;
        if (m) browserSend(m);
      });
    }
  };
  cv.addEventListener('pointerdown', ev => {
    if (ev.pointerType === 'mouse' && ev.button !== 0) return;
    ev.preventDefault();
    try { cv.focus({ preventScroll: true }); } catch (e) { cv.focus(); }
    try { cv.setPointerCapture(ev.pointerId); } catch (e) {}
    const p = browserPoint(ev);
    browserState.dragDown = true;
    browserSend({ t: 'mouse', type: 'mousePressed', x: p.x, y: p.y, button: 'left', buttons: 1, clickCount: 1 });
  });
  cv.addEventListener('pointermove', ev => {
    queueMove(browserPoint(ev), browserState.dragDown ? 1 : 0);
  });
  const finishDrag = ev => {
    if (!browserState.dragDown) return;
    browserState.dragDown = false;
    const p = browserPoint(ev);
    browserSend({ t: 'mouse', type: 'mouseMoved', x: p.x, y: p.y, button: 'none', buttons: 1 });
    browserSend({ t: 'mouse', type: 'mouseReleased', x: p.x, y: p.y, button: 'left', buttons: 0, clickCount: 1 });
  };
  cv.addEventListener('pointerup', finishDrag);
  cv.addEventListener('pointercancel', () => { browserState.dragDown = false; });
  cv.addEventListener('wheel', ev => {
    ev.preventDefault();
    const p = browserPoint(ev);
    browserSend({ t: 'wheel', x: p.x, y: p.y, deltaX: ev.deltaX || 0, deltaY: ev.deltaY || 0 });
  }, { passive: false });
  cv.addEventListener('contextmenu', ev => ev.preventDefault());
  cv.addEventListener('paste', ev => {
    const text = (ev.clipboardData && ev.clipboardData.getData('text')) || '';
    if (text) { ev.preventDefault(); browserSend({ t: 'text', text: text }); }
  });
  cv.addEventListener('compositionend', ev => {
    if (ev.data) browserSend({ t: 'text', text: ev.data });
  });
  cv.addEventListener('keydown', ev => {
    if (!browserState.open) return;
    if (ev.isComposing || ev.key === 'Process') return;
    if (ev.key.length === 1 && !ev.ctrlKey && !ev.metaKey && !ev.altKey) {
      ev.preventDefault();
      browserSend({ t: 'text', text: ev.key });
      return;
    }
    const code = browserKeyCode(ev);
    if (!code && ev.key.length === 1) return;
    ev.preventDefault();
    browserSend({ t: 'key', type: 'keyDown', key: ev.key, code: ev.code || '', keyCode: code, modifiers: browserModifiers(ev) });
  });
  cv.addEventListener('keyup', ev => {
    if (!browserState.open || ev.isComposing || ev.key === 'Process') return;
    if (ev.key.length === 1 && !ev.ctrlKey && !ev.metaKey && !ev.altKey) return;
    browserSend({ t: 'key', type: 'keyUp', key: ev.key, code: ev.code || '', keyCode: browserKeyCode(ev), modifiers: browserModifiers(ev) });
  });
}
bindBrowserInput();
if ($('btnBrowserTrigger')) $('btnBrowserTrigger').onclick = () => {
  if (!browserState.ws) { toast('会话尚未连接', 'warn'); return; }
  browserSend({ t: 'click' });
  browserStatus('已请求重新弹出验证码…');
};
if ($('btnBrowserClose')) $('btnBrowserClose').onclick = () => closeBrowser(true);
if ($('btnBrowserReload')) $('btnBrowserReload').onclick = () => {
  if (!browserState.ws) { toast('会话尚未连接', 'warn'); return; }
  browserSend({ t: 'reload' });
  browserStatus('正在刷新远程页面…');
  browserOverlay('正在加载页面…', false);
  setTimeout(() => {
    if (!browserState.open || browserState.closingByResult) return;
    browserOverlay('');
    browserStatus(browserState.kind === 'daily_claim'
      ? '页面已刷新：请重新拖动滑块完成安全验证'
      : '页面已刷新：可直接在画面里操作');
  }, 1500);
};

/* ── 顶栏刷新 / 轮询 / 启动 ────────────────────────────────────────── */
if ($('btnRefresh')) $('btnRefresh').onclick = async () => {
  const btn = $('btnRefresh');
  btn.disabled = true;
  btn.classList.add('loading');
  let ok = true;
  try {
    await loadOverview(true);
    if (view === 'models') await loadModels(true);
    if (view === 'usage') await loadUsage(true);
    if (view === 'errors') await loadErrors(true);
    if (view === 'points') await loadPoints(true);
    if (view === 'config') await loadConfig();
    if (view === 'logs') { await Promise.all([loadLogs(true), loadRequests(true)]); }
  } catch (e) {
    ok = false;
    if (!/密钥无效/.test(e.message || '')) toast('刷新失败：' + (e.message || '未知错误'), 'err');
  } finally {
    btn.disabled = false;
    btn.classList.remove('loading');
  }
  if (ok) toast('已刷新', 'ok');
};
function refreshVisible() {
  if (document.visibilityState !== 'visible') return;
  if (view === 'accounts') loadOverview(true);
  else if (view === 'logs') { loadOverview(true, true); loadLogs(true); loadRequests(true); }
  // 积分页自动刷新（60s，一次要逐号查上游，不能跟 5s 账号轮询同频）：
  // 任务 / 邀请列要“实时”，自动领取后的到账也会随下一轮刷新出现。
  else if (view === 'points' && Date.now() - lastPointsLoad >= 60000) { loadOverview(true); loadPoints(true); }
}
function start() {
  loadOverview(true);
  if (refTimer) clearInterval(refTimer);
  refTimer = setInterval(refreshVisible, 5000);
}
function handleDeepLink() {
  const params = new URLSearchParams(location.search);
  const want = params.get('import');
  if (!want) return;
  openAdd();
  switchAddTab(want);
  const phone = params.get('phone'); if (phone && $('sms-phone')) $('sms-phone').value = phone;
  const inviter = params.get('inviter'); if (inviter && $('sms-inviter')) $('sms-inviter').value = inviter;
  const inviteCode = params.get('invite_code'); if (inviteCode && $('sms-invite-code')) $('sms-invite-code').value = inviteCode;
}

async function boot() {
  const params = new URLSearchParams(location.search);
  const urlKey = params.get('key');
  if (urlKey) localStorage.setItem(LS_KEY, urlKey);
  await tryEnter();
}
boot();
