import { createMonitor } from "./monitor.js";
import {
  renderIPHistoryHTML, renderMTProtoHTML, mtprotoFormHTML, mtprotoRotateHTML,
  renderAccessHTML, accessAddFormHTML, accessEnableWarnHTML,
} from "./pages.js";
// cnetwork GUI 前端。
//
// 所有 /v1/* 请求由 Wails 的 asset middleware 转发到 cnetworkd 的 Unix socket，
// 因此这里的 fetch 与在浏览器里直连 daemon 时完全一致。

const REFRESH_MS = 5000;

// ── 工具 ────────────────────────────────────────────────

const $ = (id) => document.getElementById(id);

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, (c) =>
    ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

function bytes(n) {
  n = Number(n) || 0;
  if (n < 1024) return `${n} B`;
  const u = ['KB', 'MB', 'GB', 'TB', 'PB'];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < u.length - 1);
  return `${n.toFixed(1)} ${u[i]}`;
}

function bytesParts(n) {
  const s = bytes(n);
  const i = s.indexOf(' ');
  return { num: s.slice(0, i), unit: s.slice(i + 1) };
}

function ago(iso) {
  if (!iso) return '尚未探测';
  const d = (Date.now() - new Date(iso).getTime()) / 1000;
  if (d < 0 || !isFinite(d)) return '尚未探测';
  if (d < 60) return `${Math.floor(d)} 秒前探测`;
  if (d < 3600) return `${Math.floor(d / 60)} 分钟前探测`;
  return `${Math.floor(d / 3600)} 小时前探测`;
}

function hhmmss(iso) {
  const d = new Date(iso);
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

// 用 · 连接时必须先滤掉空串，否则 city/org/as 缺失会拼出 "Example Country · · AS64500"
function joinParts(parts, sep = '<span class="sep">·</span>') {
  return parts.filter((p) => p !== undefined && p !== null && p !== '').join(sep);
}

let toastTimer = null;
function toast(msg) {
  const t = $('toast');
  $('toastMsg').textContent = msg;
  t.classList.add('show');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.remove('show'), 2800);
}

// API 基址与令牌，由 /app/bootstrap 提供。
//
// 为什么不直接用相对路径：WebView 拦截自定义 scheme 请求时**不传递 POST body**
// （Windows 的 WebView2 上 GetContent() 返回 nil），所有写操作到达 daemon 时
// 都是空请求体，报 "EOF"。改走 http://127.0.0.1:<port> 是真实网络请求，body 正常。
//
// 留空时回退到相对路径 —— 本地 API 起不来时至少只读功能可用。
let API_BASE = '';
let API_TOKEN = '';

async function bootstrap() {
  try {
    // /app/* 由 GUI 本地处理，且这是 GET，不受上述限制影响
    const r = await fetch('/app/bootstrap');
    if (r.ok) {
      const d = await r.json();
      API_BASE = d.apiBase || '';
      API_TOKEN = d.token || '';
    }
  } catch {
    // 浏览器里调试（没有 GUI 外壳）时走这里，相对路径即可
  }
}

async function api(path, opts = {}) {
  const url = path.startsWith('/v1/') && API_BASE ? API_BASE + path : path;
  if (API_TOKEN && url !== path) {
    opts = { ...opts, headers: { ...(opts.headers || {}), 'X-Cnetwork-Token': API_TOKEN } };
  }
  const r = await fetch(url, opts);
  const body = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(body.error || `HTTP ${r.status}`);
  return body;
}

const jsonReq = (method, data) => ({
  method,
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(data),
});


// ── 界面偏好 ────────────────────────────────────────────
//
// 纯展示选项，存在本地而不进 daemon 配置 —— 那份配置描述的是通道行为，
// 混进 UI 状态会让"改配置"这件事变得模糊，也不该因为换了台电脑看界面
// 就改动服务端的运行配置。

const PREFS_KEY = 'cnetwork.prefs';
const prefs = { showInactive: false };

function loadPrefs() {
  try {
    Object.assign(prefs, JSON.parse(localStorage.getItem(PREFS_KEY) || '{}'));
  } catch {
    // 存储被禁用或内容损坏时用默认值，不影响使用
  }
}

function savePrefs() {
  try { localStorage.setItem(PREFS_KEY, JSON.stringify(prefs)); } catch {}
}

// visibleIfaces 按偏好过滤网卡列表，返回 [可见列表, 被隐藏数量]。
//
// 隐藏依据是 usable：未启用、没有 IPv4、或回环 —— 这些网卡既不能建通道，
// 也不会有出口可测，显示它们只是噪音。但必须把隐藏数量告诉用户，
// 否则会以为网卡凭空消失了。
function visibleIfaces(list) {
  if (prefs.showInactive) return [list, 0];
  const shown = list.filter((i) => i.usable);
  return [shown, list.length - shown.length];
}

function hiddenNote(n) {
  if (!n) return '';
  return `<div class="hidden-note">已隐藏 ${n} 张未启用的网卡 ·
    <a href="#" data-showinactive="1">显示全部</a></div>`;
}

// ── 模态框 ──────────────────────────────────────────────

let modalOK = null;

function openModal(title, bodyHTML, onOK, okLabel = '保存') {
  $('modalTitle').textContent = title;
  $('modalBody').innerHTML = bodyHTML;
  $('modalErr').textContent = '';
  $('modalOK').textContent = okLabel;
  $('modal').hidden = false;
  modalOK = onOK;
  const first = $('modalBody').querySelector('input,select');
  if (first) first.focus();
}

function closeModal() {
  $('modal').hidden = true;
  modalOK = null;
}

function modalError(msg) {
  $('modalErr').textContent = msg;
}

// ── 页面路由 ────────────────────────────────────────────

let page = 'channels';

function go(next) {
  // 进入「公网 IP」页时重新查一次服务器记录；页面停留期间的自动刷新不再查，
  // 避免每 5 秒都去请求服务器。想看最新的点卡片上的「刷新」。
  if (next === 'ip' && page !== 'ip') ipServerWanted = true;
  page = next;
  document.querySelectorAll('.page').forEach((el) => {
    el.hidden = el.dataset.page !== next;
  });
  document.querySelectorAll('.rail-btn').forEach((b) => {
    if (b.dataset.page === next) b.setAttribute('aria-current', 'page');
    else b.removeAttribute('aria-current');
  });
  refresh();
}

// ── 通道页 ──────────────────────────────────────────────

const STATE = {
  running: { cls: 'ok', glyph: 'ok', text: '运行中' },
  stopped: { cls: 'muted', glyph: 'off', text: '已停用' },
  unavailable: { cls: 'danger', glyph: 'err', text: '网卡已拔出' },
  error: { cls: 'danger', glyph: 'err', text: '错误' },
};

function renderRoute(defaultRoute, ifaces) {
  const banner = $('routeBanner');
  const dev = defaultRoute?.dev || '';
  const it = ifaces.find((i) => i.name === dev);
  const metered = it?.kind === 'metered';

  banner.classList.toggle('calm', !metered);
  const tags = [];
  if (it?.kind) {
    tags.push(metered
      ? '<span class="tag warn">限流量 metered</span>'
      : '<span class="tag ok">不限量 unlimited</span>');
  }
  if (it?.label) tags.push(`<span class="tag muted">${esc(it.label)}</span>`);

  banner.querySelector('.l1').innerHTML =
    `系统默认路由 <span class="arrow">→</span> <code>${esc(dev || '(无)')}</code> ${tags.join(' ')}`;
  $('routeMsg').textContent = !dev
    ? '当前没有默认路由，未绑定网卡的程序无法联网。'
    : metered
      ? '未绑定网卡的程序（含 Clash Verge 连接上游订阅节点、订阅更新、节点健康检查）流量全部走这里，正在消耗手机套餐。'
      : '未绑定网卡的程序流量都走这里。';
}

function exitPane(c) {
  const p = c.probe;
  if (!p) {
    return `<div class="exit-ip muted">—</div><div class="exit-geo">${
      c.status === 'running' ? '尚未探测' : '通道未运行'}</div>`;
  }
  const geo = joinParts([
    joinParts([p.country, p.city], ' '),
    p.isp,
    p.as ? p.as.split(' ')[0] : '',
  ]);
  // "确定是 false" 和 "字段缺失" 含义不同：缺失时整块不渲染，
  // 而不是显示一个会误导的"否"。
  const flag = (k, label) => p[k] === undefined ? ''
    : p[k] ? `<span class="tag info"><span class="glyph info"></span>${label}</span>`
           : `<span class="tag muted">${label} 否</span>`;

  return `
    <div class="exit-ip">${esc(p.ip)}</div>
    <div class="exit-geo" title="${esc(joinParts([p.country, p.city, p.isp, p.as], ' · '))}">${geo || '—'}</div>
    <div class="flags">${flag('mobile', 'mobile')}${flag('proxy', 'proxy')}${flag('hosting', 'hosting')}</div>`;
}

function trafficPane(c) {
  const t = c.traffic;
  if (!t) return '<div class="exit-geo">无统计数据</div>';
  const used = (t.periodRx || 0) + (t.periodTx || 0);
  const { num, unit } = bytesParts(used);

  // 今日与本月单独列出来。
  //
  // 上面那个大数字是「账单周期」的用量，起止跟着账单起始日走 ——
  // 起始日不是 1 号时，它和"这个月用了多少"的直觉对不上，
  // 而"今天用了多少"更是完全看不出来。这两项是日常最常看的数。
  const day = (t.dayRx || 0) + (t.dayTx || 0);
  const month = (t.monthRx || 0) + (t.monthTx || 0);
  // 本月的 title 要点明"升级前的量不计入"：按日归档是后加的，
  // 老的 traffic.json 里没有这份数据，也无法从账单周期档里还原出来。
  // 不说清楚的话，用户会以为统计出错了。
  const split = `<div class="traffic-split">
    <span title="本地时间每天 0 点归零重算">今日 <b>${bytes(day)}</b></span>
    <span class="dot-sep">·</span>
    <span title="自然月，每月 1 号归零重算。按日归档自本次升级起才有，升级之前的用量不计入这一项">本月 <b>${bytes(month)}</b></span>
  </div>`;

  if (!t.quota) {
    return `<div class="traffic-num"><b>${num}</b><span class="of">${unit}</span></div>
      ${split}
      <div class="bar flat" title="未配置配额"><i style="width:0"></i></div>
      <div class="traffic-foot"><span>未配置配额</span><span>不计入告警</span></div>`;
  }
  const pct = Math.min(100, (used / t.quota) * 100);
  const warn = t.warnAt || 80;
  return `<div class="traffic-num"><b>${num}</b><span class="of">${unit} / ${bytes(t.quota)}</span></div>
    ${split}
    <div class="bar${pct >= warn ? ' warn' : ''}" title="已用 ${pct.toFixed(1)}%，阈值 ${warn}%">
      <i style="width:${pct.toFixed(1)}%"></i><u style="left:${warn}%"></u></div>
    <div class="traffic-foot">
      <span>${pct.toFixed(1)}% · 剩余 ${bytes(Math.max(0, t.quota - used))}</span>
      <span>${t.resets ? `重置 ${t.resets} 次 · ` : ''}阈值 ${warn}%</span></div>`;
}

// pendingToggle / pendingProbe 记录正在处理中的通道。
//
// 它们参与渲染（按钮的 disabled 与忙碌动画由此决定），而不是在点击时
// 直接去改 DOM —— 渲染必须只有一个数据来源，否则下一次刷新会把手改的样子覆盖掉。
const pendingToggle = new Set();
const pendingProbe = new Set();

const liveMonitor = createMonitor({api, bytes, esc, visible: () => page === "channels" && !document.hidden && $("modal").hidden});

function card(c) {
  const st = STATE[c.status] || STATE.error;
  const it = c.iface;
  const on = c.status === 'running';
  const toggling = pendingToggle.has(c.id);
  const probing = pendingProbe.has(c.id);

  const tags = [];
  if (it?.kind === 'metered') tags.push('<span class="tag warn">限流量 metered</span>');
  else if (it?.kind) tags.push('<span class="tag ok">不限量 unlimited</span>');
  if (it?.hasDefaultRoute) tags.push('<span class="tag info" title="系统默认路由当前在这张网卡上">默认路由</span>');
  if (it?.usb) tags.push(`<span class="tag muted mono" title="USB 厂商:产品 ID">usb ${esc(it.usb)}</span>`);

  const foot = [`<span class="tag mono" title="TCP 和 UDP 共用此端口">${esc(c.listen)}:${c.port} TCP/UDP</span>`];
  const report = c.addressReport;
  if (report?.enabled) {
    const label = report.ip ? `动态入口 ${report.ip}:${c.port}` : "动态入口等待上报";
    const last = Date.parse(report.lastSuccess) > 0 ? `最近成功：${new Date(report.lastSuccess).toLocaleString()}` : "尚未成功上报";
    foot.push(`<span class="tag ${report.error ? 'warn' : report.ip ? 'ok' : 'muted'} mono" title="${esc(`${last}；${report.error || '通过默认出口自动上报'}`)}">${esc(label)}${report.error ? '（上报异常）' : ''}</span>`);
  }
  if (!report?.ip && c.udpAdvertiseIP) foot.push(`<span class="tag mono" title="映射后的客户端访问地址">对外 ${esc(c.udpAdvertiseIP.includes(':') ? '[' + c.udpAdvertiseIP + ']' : c.udpAdvertiseIP)}:${c.port}</span>`);
  const advertised = c.udpAdvertiseStatus;
  if (!report?.ip && advertised?.domain) {
    if (advertised.usable) {
      foot.push(`<span class="tag ${advertised.error ? 'warn' : 'ok'} mono" title="${esc(advertised.error ? 'DNS 暂时失败，使用最近两分钟内的解析结果：' + advertised.error : 'DDNS 每 30 秒自动刷新；客户端节点保留域名')} ">解析 ${esc(advertised.addresses.join(' / '))}${advertised.error ? '（缓存）' : ''}</span>`);
    } else {
      foot.push(`<span class="tag ${advertised.error ? 'danger' : 'muted'}" title="${esc(advertised.error || '首次解析完成后即可建立 UDP 关联')} ">${advertised.error ? 'DDNS 解析不可用 · 新 UDP 关联暂停' : 'DDNS 解析中'}</span>`);
    }
  }
  if (c.hasAuth) foot.push('<span class="tag ok">已认证</span>');
  if (it?.dns?.length) foot.push(`<span class="dot-sep">·</span><span>DNS <code>${esc(it.dns.join(' '))}</code></span>`);
  else if (on) foot.push('<span class="dot-sep">·</span><span class="tag danger">DNS 未配置</span>');
  if (c.route) foot.push(`<span class="dot-sep">·</span><span>路由表 <code>${c.route.table}</code></span>`);

  const err = c.error
    ? `<div class="card-err">${esc(c.error)}</div>`
    : (it && !it.gateway && !it.hasDefaultRoute
      ? '<div class="card-err">该网卡无默认路由且网关未知，无法建立路由表，请手工指定网关</div>' : '');

  return `
  <article class="card" data-id="${esc(c.id)}" data-state="${st.glyph}">
    <div class="card-head">
      <span class="glyph ${st.glyph}"></span>
      <span class="ifname">${esc(it?.name || c.bind)}</span>
      ${it?.label ? `<span class="label" title="${esc(it.label)}">${esc(it.label)}</span>` : ''}
      ${tags.join(' ')}
      <span class="grow"></span>
      <span class="tag ${st.cls}">${st.text}</span>
      <button class="switch" role="switch" aria-checked="${on}" aria-label="启用 ${esc(c.id)}"
              data-toggle="${esc(c.id)}" data-on="${on}"${toggling ? ' disabled' : ''}></button>
    </div>
    ${err}
    <div class="card-body">
      <div class="pane">
        <div class="pane-title"><span>出口</span><span class="grow"></span>
          <span class="ago" data-at="${esc(c.probe?.at || '')}"></span>
          <button class="btn tiny ghost${probing ? ' busy' : ''}" data-probe="${esc(c.id)}"
                  title="立即探测"${probing ? ' disabled' : ''}>
            <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor"
                 stroke-width="2.4" stroke-linecap="round"><path d="M21 12a9 9 0 1 1-2.64-6.36"/><path d="M21 3v6h-6"/></svg>
          </button>
        </div>${exitPane(c)}
      </div>
      <div class="pane">
        <div class="pane-title"><span>本期流量</span><span class="grow"></span>
          <span title="读 /sys/class/net 计数器，覆盖所有程序">网卡级</span></div>
        ${trafficPane(c)}
      </div>
    </div>
    ${liveMonitor.panel(c.id)}
    <div class="card-foot">
      <div class="meta">${foot.join(' ')}</div>
      <span class="grow"></span>
      <button class="btn tiny" data-copy="${esc(c.id)}">复制 Clash 节点</button>
      <button class="btn tiny ghost" data-edit="${esc(c.id)}" title="编辑">编辑</button>
      <button class="btn tiny ghost" data-del="${esc(c.id)}" title="删除">✕</button>
    </div>
  </article>`;
}

// ── 通道列表渲染 ────────────────────────────────────────
//
// 这里刻意不用"整块 innerHTML 重写"。那样每次刷新都会把所有卡片连同里面的
// 按钮一起销毁重建：刚拨过去的开关会闪回旧样子，鼠标悬停和焦点也一并丢失，
// 看上去就像"点了半天才有反应"。列表每 5 秒自动刷新一次，这个代价是一直在付的。

// lastCardHTML 记录每张卡片上一次渲染出的 HTML，用来判断这轮要不要动 DOM。
const lastCardHTML = new Map();

function renderChannels() {
  const box = $('channels');

  if (!channels.length) {
    box.innerHTML = '<div class="empty">还没有通道，点右上角「建通道」新建。</div>';
    lastCardHTML.clear();
    return;
  }

  // 数量或顺序变了（新建、删除通道）就整体重建 —— 这种情况只在用户
  // 明确增删时发生，重建一次没有代价。
  const ids = channels.map((c) => c.id);
  const curIds = [...box.children].map((el) => el.dataset.id || '');
  if (ids.length !== curIds.length || ids.some((id, i) => id !== curIds[i])) {
    lastCardHTML.clear();
    box.innerHTML = channels.map((c) => {
      const html = card(c);
      lastCardHTML.set(c.id, html);
      return html;
    }).join('');
    tickAgo();
    liveMonitor.paint();
    return;
  }

  // 顺序一致：逐张比对，只替换内容真正变了的那几张。
  channels.forEach((c, i) => {
    const html = card(c);
    if (lastCardHTML.get(c.id) === html) return;
    lastCardHTML.set(c.id, html);
    // Keep the live panel in place so typing, expansion and table scroll survive
    // the slower card refresh (traffic totals, DDNS state, probe results).
    const current = box.children[i];
    const template = document.createElement('template');
    template.innerHTML = html;
    const fresh = template.content.firstElementChild;
    const live = current.querySelector('.live-monitor');
    if (!live) { current.replaceWith(fresh); return; }
    current.dataset.state = fresh.dataset.state;
    [...current.children].forEach(child => { if (child !== live) child.remove(); });
    let afterLive = false;
    [...fresh.children].forEach(child => {
      if (child.classList.contains('live-monitor')) { afterLive = true; return; }
      if (afterLive) current.append(child); else current.insertBefore(child, live);
    });
  });
  tickAgo();
  liveMonitor.paint();
}

// tickAgo 单独刷新"N 秒前探测"这类相对时间。
//
// 它必须独立于卡片 HTML：这段文字每秒都在变，若写进 card() 的输出里，
// 每轮刷新都会判定"内容变了"而重建整张卡，上面的差量比对就白做了。
// 所以 card() 只输出 data-at（探测时刻本身，不随时间变），文字由这里填。
function tickAgo() {
  document.querySelectorAll('.ago[data-at]').forEach((el) => {
    el.textContent = ago(el.dataset.at);
  });
}

function updateChannelCount() {
  const running = channels.filter((c) => c.status === 'running').length;
  $('chCount').textContent = `${channels.length} 个 · ${running} 个运行中`;
}

// applyChannelState 用一次写操作的返回值就地更新对应通道，成功返回 true。
//
// enable / disable / PATCH 的响应里已经带着该通道的完整新状态，
// 再跑一整轮 refresh（两个接口 + 整表重绘）纯属多余 ——
// 而那一轮恰恰是"按钮变化慢"的主要来源。
function applyChannelState(st) {
  if (!st || !st.id) return false;
  const i = channels.findIndex((c) => c.id === st.id);
  if (i < 0) return false;
  channels[i] = st;
  if (page === 'channels') {
    renderChannels();
    updateChannelCount();
  }
  return true;
}

function candidate(it) {
  const why = it.blocker || (it.needsRoute ? '需建独立路由表（启用时自动处理）' : '');
  return `<div class="cand">
    <span class="glyph ${it.usable ? 'info' : 'off'}"></span>
    <span class="ifname">${esc(it.name)}</span>
    ${it.usb ? `<span class="tag muted mono">usb ${esc(it.usb)}</span>` : ''}
    <span class="desc" title="${esc(why)}">${esc(it.ipv4?.[0] || '无 IPv4')}${why ? ' · ' + esc(why) : ''}</span>
    <span class="grow"></span>
    ${it.usable ? `<button class="btn tiny ghost" data-new="${esc(it.name)}">建通道</button>` : ''}
  </div>`;
}

// ── 通道表单 ────────────────────────────────────────────

function channelForm(c, ifaces) {
  // 判断是否新建要看有没有 ID，不能看 c 是否为空 ——
  // 从网卡列表点"建通道"时会传一个预填了 bind 的对象，
  // 那仍然是新建，ID 必须可输入。
  const isNew = !c?.id;
  c = c || { listen: '127.0.0.1', port: 29990, route: 'auto', enabled: true, bind: {} };
  const bindKey = c.bindRaw?.usb ? 'usb' : c.bindRaw?.mac ? 'mac' : 'ifname';
  const bindVal = c.bindRaw?.usb || c.bindRaw?.mac || c.bindRaw?.ifname || '';

  const opts = ifaces.filter((i) => i.usable).map((i) =>
    `<option value="${esc(i.name)}"${i.name === bindVal ? ' selected' : ''}>${esc(i.name)}${
      i.usb ? ` (usb ${esc(i.usb)})` : ''}${i.label ? ` — ${esc(i.label)}` : ''}</option>`).join('');

  // 网卡下拉：直接列出可选网卡，选中后自动推导匹配条件。
  // 手填 "1234:5678" 或 "以太网 2" 太容易出错，尤其 Windows 上网卡名带空格和中文。
  const usableIfaces = ifaces.filter((i) => i.usable);
  const curVal = bindKey === 'usb' ? `usb:${bindVal}` : `ifname:${bindVal}`;
  let matched = false;
  const ifaceOpts = usableIfaces.map((i) => {
    const v = i.usb ? `usb:${i.usb}` : `ifname:${i.name}`;
    const sel = v === curVal;
    if (sel) matched = true;
    const bits = [];
    if (i.kind) bits.push(i.kind);
    if (i.ipv4?.[0]) bits.push(i.ipv4[0].split('/')[0]);
    if (i.hasDefaultRoute) bits.push('默认路由');
    return `<option value="${esc(v)}"${sel ? ' selected' : ''}>${esc(i.name)}${
      bits.length ? ' — ' + esc(bits.join(' · ')) : ''}</option>`;
  }).join('');

  // 已有配置指向一张当前不存在的网卡（比如手机拔了）时，不能把它悄悄丢掉
  const manualOpen = !isNew && !matched && bindVal;

  // 监听地址：绝大多数人只需要在"仅本机"和"局域网可连"之间二选一，
  // 手填 IP 反而容易错。下拉给出这两个常用选项，要精确指定时再展开输入框。
  const listenVal = c.listen || '127.0.0.1';
  const listenPreset = (listenVal === '127.0.0.1' || listenVal === '0.0.0.0')
    ? listenVal : '__custom__';

  // 本机的非回环地址，供"只监听某一个 IP"时参考 —— 让用户从实际存在的
  // 地址里挑，而不是凭印象敲一个可能已经变过的 IP。
  const lanIPs = [];
  for (const i of ifaces) {
    for (const cidr of (i.ipv4 || [])) {
      const ip = String(cidr).split('/')[0];
      if (!isLoopback(ip)) lanIPs.push(`${ip}（${i.name}）`);
    }
  }

  return `
  <div class="field">
    <label>通道 ID</label>
    <input id="fId" class="mono" value="${esc(c.id || '')}" ${isNew ? '' : 'disabled'}
           placeholder="phone / broadband">
    <div class="hint">${isNew ? '创建后不可修改。' : 'ID 不支持修改，如需改名请删除后重建。'}</div>
  </div>

  <div class="field">
    <label>出口网卡（bind）—— 流量从哪张网卡出去</label>
    <select id="fIfacePick">
      <option value="">— 请选择网卡 —</option>
      ${ifaceOpts}
      <option value="__manual__"${manualOpen ? ' selected' : ''}>手动指定匹配条件…</option>
    </select>
    <div class="hint">${usableIfaces.length
      ? '选中后会自动使用最稳定的匹配方式：有 USB vid:pid 的用它，否则用接口名。'
        + '移动设备优先选 USB —— Android 共享的 MAC 是随机的，重新插拔后 MAC 和接口名都会变。'
      : '当前没有可用作出口的网卡。请到「网络环境」页确认网卡状态。'}</div>
  </div>

  <div class="field" id="manualBind"${manualOpen ? '' : ' hidden'}>
    <label>匹配条件</label>
    <div class="row">
      <select id="fBindKind">
        <option value="usb"${bindKey === 'usb' ? ' selected' : ''}>USB vid:pid</option>
        <option value="ifname"${bindKey === 'ifname' ? ' selected' : ''}>接口名</option>
        <option value="mac"${bindKey === 'mac' ? ' selected' : ''}>MAC 地址</option>
      </select>
      <input id="fBindVal" class="mono" value="${esc(bindVal)}" placeholder="1234:5678">
    </div>
    <div class="hint">${manualOpen
      ? '当前配置指向的网卡不在线，保留原值以免丢失配置。'
      : '网卡不在线、或需要精确控制匹配方式时用这里。'}</div>
  </div>

  <div class="row">
    <div class="field">
      <label>监听地址（listen）—— 谁能连进来</label>
      <select id="fListenPick">
        <option value="127.0.0.1"${listenPreset === '127.0.0.1' ? ' selected' : ''}
        >仅本机 127.0.0.1 —— 只有这台电脑上的程序能连</option>
        <option value="0.0.0.0"${listenPreset === '0.0.0.0' ? ' selected' : ''}
        >局域网可连 0.0.0.0 —— 同网段的设备也能连（必须设认证）</option>
        <option value="__custom__"${listenPreset === '__custom__' ? ' selected' : ''}
        >只监听指定的某一个 IP…</option>
      </select>
    </div>
    <div class="field">
      <label>端口（TCP 和 UDP 共用）</label>
      <input id="fPort" type="number" value="${c.port}" min="1" max="65535">
    </div>
  </div>

  <div class="field" id="customListen"${listenPreset === '__custom__' ? '' : ' hidden'}>
    <label>监听 IP</label>
    <input id="fListen" class="mono" value="${esc(listenVal)}" placeholder="192.168.1.10">
    <div class="hint">本机当前可用的地址：${lanIPs.length ? esc(lanIPs.join('、')) : '（无）'}</div>
  </div>

  <div class="hint" id="listenHint" style="margin:-2px 0 11px">${listenHintHTML(listenVal)}</div>
  <div class="hint" style="margin:-6px 0 11px">
    listen 与 bind 是<b>两张不同的网卡</b>：入站从 LAN 网卡进来，出站从绑定网卡出去。
  </div>

  <div class="field">
    <label>对外访问地址（IP 或 DDNS 域名）</label>
    ${c.addressReport?.enabled ? '<div class="hint">自动上报已启用：成功后优先使用动态 IP；此处保留为首次上报成功前的备用地址。</div>' : ''}
    <input id="fUDPAdvertiseIP" class="mono" value="${esc(c.udpAdvertiseIP || '')}" placeholder="如 proxy.example.com；留空使用入站本地 IP">
    <div class="hint">填写路由器的公网 IP 或 DDNS 域名，不带 http://、端口或路径。域名每 30 秒自动刷新；DDNS 更新由路由器或你的 DDNS 工具负责。监听地址和手机出口网卡不变，映射需同时放行相同端口的 TCP、UDP。</div>
  </div>

  <div class="row">
    <div class="field"><label>认证用户名（非回环监听必填）</label>
      <input id="fUser" value="${esc(c.authUser || '')}" placeholder="留空表示不启用认证"></div>
    <div class="field"><label>认证密码</label>
      <input id="fPass" type="password" placeholder="${c.hasAuth ? '留空则保持不变' : ''}"></div>
  </div>

  <div class="row">
    <div class="field"><label>DNS（逗号分隔，留空用该网卡下发的）</label>
      <input id="fDNS" class="mono" value="${esc((c.dns || []).join(','))}" placeholder="自动"></div>
    <div class="field"><label>路由表策略</label>
      <select id="fRoute">
        <option value="auto"${c.route === 'auto' ? ' selected' : ''}>auto — 网卡无默认路由时才建</option>
        <option value="always"${c.route === 'always' ? ' selected' : ''}>always — 总是建</option>
        <option value="never"${c.route === 'never' ? ' selected' : ''}>never — 从不建</option>
      </select></div>
  </div>

  <label class="check"><input type="checkbox" id="fEnabled" ${c.enabled ? 'checked' : ''}> 保存后立即启用</label>`;
}

// isLoopback 判断一个监听地址是否只对本机开放。
function isLoopback(addr) {
  return addr === '::1' || /^127\./.test(addr);
}

// listenHintHTML 生成监听地址下方的说明文字。
//
// 文案必须跟着当前选择走。此前这里固定写着"填 0.0.0.0 时必须设认证"，
// 选了「仅本机」的用户会以为自己也得配；而选了 0.0.0.0 的用户又容易
// 把这句话当成泛泛的提醒略过去。
//
// 回环那一支特意点明"局域网连不上是回环地址的固有行为"：
// 这是 socket 绑定的语义，不是配置没生效，否则用户会反复怀疑程序有 bug。
function listenHintHTML(addr) {
  if (isLoopback(addr)) {
    return `监听 <code>${esc(addr)}</code> 只绑定回环网卡：<b>只有这台电脑上的程序连得上</b>，
      局域网里的手机和其他电脑都连不上 —— 这是回环地址本身的含义，不是配置没生效。
      要给别的设备用，请改选「局域网可连 0.0.0.0」。仅本机使用时可以不设认证。`;
  }
  return `监听 <code>${esc(addr)}</code>：同网段的设备都能连进来，
    <b>必须填写下面的认证用户名和密码</b>，否则局域网里任何人都能用你的出口网卡和流量。`;
}

// readListen 取监听地址：选了预设就用预设，选「只监听指定的某一个 IP」才读输入框。
function readListen() {
  const pick = $('fListenPick')?.value || '127.0.0.1';
  if (pick !== '__custom__') return pick;
  return $('fListen')?.value.trim() || '127.0.0.1';
}

function readForm() {
  const bind = {};
  const pick = $('fIfacePick')?.value || '';

  if (pick && pick !== '__manual__') {
    // 下拉的值形如 "usb:1234:5678" 或 "ifname:以太网 2"，
    // 只在第一个冒号处切分 —— USB vid:pid 本身就含冒号。
    const i = pick.indexOf(':');
    bind[pick.slice(0, i)] = pick.slice(i + 1);
  } else {
    const kind = $('fBindKind').value;
    const val = $('fBindVal').value.trim();
    if (val) bind[kind] = val;
  }

  const user = $('fUser').value.trim();
  const pass = $('fPass').value;

  return {
    id: $('fId').value.trim(),
    bind,
    listen: readListen(),
    port: Number($('fPort').value),
    udpAdvertiseIP: $('fUDPAdvertiseIP').value.trim(),
    dns: $('fDNS').value.split(',').map((s) => s.trim()).filter(Boolean),
    route: $('fRoute').value,
    enabled: $('fEnabled').checked,
    // auth 这个键必须始终发出去，用 null 表示"取消认证"。
    //
    // 少发这个键的话，后端无从区分"这次没碰认证"和"要把认证清掉"：
    // 编辑一个监听 0.0.0.0 的通道时，它会把"没碰"当成"没有认证"，
    // 于是报出「必须配置 auth」—— 而用户明明早就配过了。
    // 密码留空时后端会沿用原密码，见 Go 侧的 mergeAuth。
    auth: user ? { username: user, password: pass, passwordFile: '' } : null,
  };
}

// validateForm 在提交前挡下明显的错误，省掉一次注定失败的往返。
// 返回空串表示通过，否则是给用户看的原因。
function validateForm(p, isNew) {
  if (isNew && !p.id) return '通道 ID 不能为空';
  if (!Object.keys(p.bind).length) return '必须指定出口网卡';
  if (!p.port || p.port < 1 || p.port > 65535) return '端口必须是 1-65535 之间的数字';
  // 非回环监听必须有认证。后端也会拦，但在这里说明白，
  // 用户不用等一次往返、也不用去猜那句报错在说什么。
  if (!isLoopback(p.listen) && !p.auth) {
    return `监听 ${p.listen} 时同网段的任何人都能连进来，必须填写认证用户名和密码`;
  }
  return '';
}

// ── 流量页 ──────────────────────────────────────────────

function renderTraffic(all) {
  // 这一页按"有没有流量"过滤，而不是按网卡当前是否可用 ——
  // 手机拔掉后网卡就不在了，但本月已用多少仍然是要看的数据。
  const list = prefs.showInactive
    ? all
    : all.filter((t) => t.totalRx + t.totalTx > 0);
  const hidden = all.length - list.length;

  if (!list.length) {
    $('trafficBody').innerHTML = all.length
      ? `<div class="empty">没有产生过流量的网卡。</div>${hiddenNote(hidden)}`
      : '<div class="empty">还没有流量数据，daemon 每 20 秒采样一次。</div>';
    return;
  }
  $('trafficBody').innerHTML = list.map((t) => {
    const keys = Object.keys(t.periods).sort().reverse();
    const max = Math.max(1, ...keys.map((k) => t.periods[k].rx + t.periods[k].tx));
    const rows = keys.map((k) => {
      const v = t.periods[k].rx + t.periods[k].tx;
      const cur = k === t.current;
      return `<div class="tr-row">
        <span class="k">${esc(k)}${cur ? ' ·' : ''}</span>
        <span class="tr-bar${cur ? ' cur' : ''}"><i style="width:${(v / max * 100).toFixed(1)}%"></i></span>
        <span class="v">${bytes(v)}${t.quota ? ` / ${bytes(t.quota)}` : ''}</span>
      </div>`;
    }).join('');

    // 最近 14 天的日用量。日档是新加的，老数据里没有，所以整块按有无数据决定显示。
    const dayKeys = Object.keys(t.days || {}).sort().reverse().slice(0, 14);
    const dayMax = Math.max(1, ...dayKeys.map((k) => t.days[k].rx + t.days[k].tx));
    const dayRows = dayKeys.map((k) => {
      const v = t.days[k].rx + t.days[k].tx;
      const isToday = k === t.today;
      return `<div class="tr-row">
        <span class="k">${esc(k.slice(5))}${isToday ? ' 今天' : ''}</span>
        <span class="tr-bar${isToday ? ' cur' : ''}"><i style="width:${(v / dayMax * 100).toFixed(1)}%"></i></span>
        <span class="v">${bytes(v)}</span>
      </div>`;
    }).join('');

    const todayUsed = t.days?.[t.today]
      ? t.days[t.today].rx + t.days[t.today].tx : 0;
    const monthUsed = (t.monthRx || 0) + (t.monthTx || 0);

    return `<div class="tr-card">
      <div class="tr-head">
        <span class="ifname">${esc(t.iface || t.key)}</span>
        ${t.label ? `<span class="label">${esc(t.label)}</span>` : ''}
        ${t.kind === 'metered' ? '<span class="tag warn">限流量</span>'
          : t.kind ? '<span class="tag ok">不限量</span>' : ''}
        <span class="grow"></span>
        ${t.resets ? `<span class="tag muted" title="网卡重新插拔或系统重启会让内核计数器归零，程序已累加处理">计数器重置 ${t.resets} 次</span>` : ''}
        <span class="tag muted mono">累计 ↓${bytes(t.totalRx)} ↑${bytes(t.totalTx)}</span>
      </div>
      <div class="tr-summary">
        <span title="本地时间每天 0 点归零重算">今日 <b>${bytes(todayUsed)}</b></span>
        <span title="自然月，1 号归零重算">本月 <b>${bytes(monthUsed)}</b></span>
      </div>
      <div class="tr-sub">按自然日</div>
      <div class="tr-periods">${dayRows
        || '<div class="empty">还没有按日的数据 —— 这项从本次升级后开始记录。</div>'}</div>
      <div class="tr-sub">按账单周期</div>
      <div class="tr-periods">${rows || '<div class="empty">暂无归档</div>'}</div>
    </div>`;
  }).join('') + (hidden ? `<div class="hidden-note">已隐藏 ${hidden} 张无流量的网卡 ·
    <a href="#" data-showinactive="1">显示全部</a></div>` : '');
}

// ── 日志页 ──────────────────────────────────────────────

let logLevel = '';

function renderLogs(d) {
  const c = d.counts || {};
  $('logCount').textContent = `错误 ${c.error || 0} · 警告 ${c.warn || 0} · 信息 ${c.info || 0}`;
  const logs = d.logs || [];
  if (!logs.length) {
    $('logBody').innerHTML = '<div class="empty">没有匹配的日志。</div>';
    return;
  }
  $('logBody').innerHTML = logs.map((e) => `
    <div class="log-row ${esc(e.level)}">
      <span class="t">${hhmmss(e.time)}</span>
      <span class="tag ${e.level === 'error' ? 'danger' : e.level === 'warn' ? 'warn' : 'muted'}">${esc(e.level)}</span>
      <span class="m">${esc(e.msg)}</span>
    </div>`).join('');
}

// ── 设置页 ──────────────────────────────────────────────

// renderAutostart 单独渲染，因为它的数据来自 GUI 本地端点而非 daemon，
// 且平台不支持时应当整块隐藏 —— 显示一个点了没反应的开关比不显示更糟。
async function renderAutostart() {
  const box = $('autostartBox');
  if (!box) return;
  try {
    const st = await fetch('/app/autostart').then((r) => r.json());
    if (!st.supported) {
      box.innerHTML = st.error
        ? `<div class="hint">开机自启动不可用：${esc(st.error)}</div>` : '';
      return;
    }
    box.innerHTML = `
      <label class="check">
        <input type="checkbox" id="pAutostart" ${st.enabled ? 'checked' : ''}>
        开机自动启动 cnetworkd
      </label>
      <div class="hint" style="margin-top:4px">
        注册的是 daemon 而不是界面 —— 开机后代理直接可用，不必先打开这个窗口。
        ${esc(st.detail || '')}
      </div>`;
  } catch (e) {
    box.innerHTML = `<div class="hint">无法读取自启动状态：${esc(e.message)}</div>`;
  }
}

// renderPaths 显示配置、数据、日志的实际位置，每项配一个打开目录的按钮。
//
// 加这块是因为「配置到底存在哪」此前只能翻文档或看 daemon 启动输出 ——
// 而 GUI 启动的 daemon 根本没有可见的控制台。路径取自 daemon 报告的实际值，
// 不是前端按规则推算的，命令行覆盖过路径时也能显示对。
async function renderPaths() {
  const box = $('pathsBox');
  const mode = $('pathsMode');
  try {
    const p = await fetch('/app/paths').then((r) => r.json());
    if (p.error) {
      mode.textContent = '未连接';
      box.innerHTML = `<div class="hint">无法读取：${esc(p.error)}</div>`;
      return;
    }

    mode.textContent = p.portable ? '便携模式' : '标准模式';
    mode.className = p.portable ? 'tag info' : 'tag muted';

    const rows = [
      ['config', '配置文件', p.config],
      ['data', '数据目录', p.data],
      ['log', '界面日志', p.log],
    ].filter(([, , v]) => v);

    box.innerHTML = rows.map(([key, name, val]) => `
      <div class="net-row">
        <b>${name}</b>
        <span style="display:flex;align-items:center;gap:6px;min-width:0">
          <code class="mono" style="overflow-wrap:anywhere">${esc(val)}</code>
          <button class="btn tiny ghost" data-reveal="${key}" title="在文件管理器中打开">打开</button>
        </span>
      </div>`).join('') + `
      <div class="hint" style="margin-top:8px">
        ${p.portable
          ? '当前是便携模式：配置和数据都在程序目录，整个文件夹拷走即可迁移。'
          : '配置存放在系统的用户数据目录。想让它跟着程序走，可在命令行运行 <code class="mono">cnetworkd config portable</code>。'}
      </div>`;
  } catch (e) {
    mode.textContent = '读取失败';
    box.innerHTML = `<div class="hint">${esc(e.message)}</div>`;
  }
}

// addableIfaces 列出还没有标注过的在线网卡。
//
// 配额是挂在「网卡标注」上的，配置里没有对应条目就无处可填。
// 此前这一区在没有条目时只显示一句"配置里还没有网卡标注"，
// 没有任何添加入口 —— 而通道卡片上又一直提示"未配置配额"，
// 指向一个界面上根本不存在的地方。
function addableIfaces(s) {
  const done = new Set();
  for (const it of (s.interfaces || [])) {
    for (const v of [it.match?.usb, it.match?.mac, it.match?.ifname]) {
      if (v) done.add(v);
    }
  }
  return (ifaceList || []).filter((i) =>
    i.usable && !done.has(i.usb) && !done.has(i.mac) && !done.has(i.name));
}

function renderSettings(s) {
  // 匹配条件的取舍和建通道时一致：有 USB vid:pid 就用它。
  // 手机共享出来的接口名和 MAC 每次插拔都会变，拿它们做匹配等于配一次废一次。
  const addOpts = addableIfaces(s).map((i) => {
    const v = i.usb ? `usb:${i.usb}` : `ifname:${i.name}`;
    const bits = [];
    if (i.usb) bits.push(`usb ${i.usb}`);
    if (i.ipv4?.[0]) bits.push(i.ipv4[0].split('/')[0]);
    return `<option value="${esc(v)}">${esc(i.name)}${
      bits.length ? ' — ' + esc(bits.join(' · ')) : ''}</option>`;
  }).join('');

  const ifs = (s.interfaces || []).map((it, i) => `
    <div class="tr-card">
      <div class="tr-head">
        <span class="ifname">${esc(it.match.usb || it.match.ifname || it.match.mac || '?')}</span>
        <span class="label">${esc(it.label || '')}</span>
        <span class="grow"></span>
        <span class="tag ${it.kind === 'metered' ? 'warn' : 'ok'}">${esc(it.kind)}</span>
      </div>
      <div class="tr-periods">
        <div class="row">
          <div class="field"><label>标签</label><input data-if="${i}" data-k="label" value="${esc(it.label || '')}"></div>
          <div class="field"><label>类型</label>
            <select data-if="${i}" data-k="kind">
              <option value="unlimited"${it.kind === 'unlimited' ? ' selected' : ''}>不限量</option>
              <option value="metered"${it.kind === 'metered' ? ' selected' : ''}>限流量</option>
            </select></div>
        </div>
        <div class="row">
          <div class="field"><label>月配额（如 50GB，留空不限）</label>
            <input data-if="${i}" data-k="monthly" class="mono" value="${esc(it.quota?.monthly || '')}"></div>
          <div class="row">
            <div class="field"><label>告警阈值 %</label>
              <input data-if="${i}" data-k="warnAt" type="number" min="1" max="100" value="${it.quota?.warnAt || 80}"></div>
            <div class="field"><label>账单起始日</label>
              <input data-if="${i}" data-k="billingDay" type="number" min="1" max="28" value="${it.quota?.billingDay || 1}"></div>
          </div>
        </div>
      </div>
    </div>`).join('');

  $('settingsBody').innerHTML = `
    <div class="tr-card">
      <div class="tr-head"><span>文件位置</span>
        <span class="grow"></span>
        <span class="tag muted" id="pathsMode">读取中…</span>
      </div>
      <div class="tr-periods" id="pathsBox">
        <div class="hint">正在读取…</div>
      </div>
    </div>

    <div class="tr-card">
      <div class="tr-head"><span>界面显示</span>
        <span class="grow"></span>
        <span class="tag muted">本地设置 · 即时生效</span>
      </div>
      <div class="tr-periods">
        <label class="check">
          <input type="checkbox" id="pShowInactive" ${prefs.showInactive ? 'checked' : ''}>
          显示未启用的网卡
        </label>
        <div id="autostartBox" style="margin-top:9px"></div>
        <div style="margin-top:11px">
          <button class="btn tiny ghost" id="runCheck">立即运行自检</button>
          <span class="hint" style="margin-left:8px">
            检查配置是否加载、通道是否真的在监听、默认路由是否落在限流量网卡上
          </span>
        </div>
        <div class="hint" style="margin-top:6px">
          默认隐藏未启用、无 IPv4 和回环网卡 —— 它们不能建通道也不会有流量数据。
          同时作用于「通道」页的候选列表、「网络环境」和「流量统计」三处。
          流量页按有无流量判断，所以拔掉的手机只要本月用过就仍然可见。
        </div>
      </div>
    </div>

    <div class="tr-card">
      <div class="tr-head"><span>出口探测</span>
        <span class="grow"></span>
        <span class="tag muted">保存后生效</span>
      </div>
      <div class="tr-periods">
        <div class="row">
          <div class="field"><label>探测间隔</label>
            <input id="sInterval" class="mono" value="${esc(s.probe.interval)}" placeholder="5m">
            <div class="hint">最短 30s。限流量网卡上探测本身也耗流量，不宜过频。</div></div>
          <div class="field"><label>超时</label>
            <input id="sTimeout" class="mono" value="${esc(s.probe.timeout)}" placeholder="15s"></div>
        </div>
        <div class="field"><label>探测端点（留空用内置 ip-api.com）</label>
          <input id="sEndpoint" class="mono" value="${esc(s.probe.endpoint || '')}"
                 placeholder="http://ip-api.com/json?fields=...">
          <div class="hint">需返回 JSON，含 query/country/isp 字段。
            mobile/proxy/hosting 字段可用于自动预标注与风控提示。</div></div>
      </div>
    </div>

    <div class="sec-head"><span>访问白名单</span><span class="count">只允许名单里的来源 IP 连接通道和 MTProto；改动立即生效，不用点「保存设置」</span><span class="line"></span></div>

    <div id="settingsAccessBox"><div class="hint">正在读取…</div></div>

    <div class="sec-head"><span>网卡标注与流量配额</span><span class="count">程序无法自动判断哪张限流量，需人工标注</span><span class="line"></span></div>

    <div class="tr-card">
      <div class="tr-head"><span>添加一张网卡</span>
        <span class="grow"></span>
        <span class="tag muted">配额填在标注里</span>
      </div>
      <div class="tr-periods">
        <div class="row">
          <div class="field"><label>选择网卡</label>
            <select id="addIface">
              <option value="">— 请选择 —</option>
              ${addOpts}
            </select></div>
          <div class="field"><label>&nbsp;</label>
            <button class="btn tiny" id="addIfaceBtn"${addOpts ? '' : ' disabled'}>添加标注</button></div>
        </div>
        <div class="hint">
          ${addOpts
            ? '添加后即可在下面填写月配额和告警阈值。配额是<b>按网卡</b>算的，不是按通道 ——'
              + '同一张手机网卡上开几个通道，用的是同一份套餐。'
            : '当前在线的可用网卡都已经标注过了。'}
        </div>
      </div>
    </div>

    ${ifs || '<div class="empty">还没有网卡标注，用上面的下拉添加一张，就能设置配额了。</div>'}

    <div style="display:flex;gap:8px;margin-top:12px">
      <span class="grow"></span>
      <button class="btn tiny primary" id="saveSettings">保存设置</button>
    </div>`;
}


// ── 网络环境页 ──────────────────────────────────────────
//
// 配通道之前需要先看清有哪些网卡、各自通向哪里。
// Windows 上尤其必要：网卡名（"以太网 2"）本身看不出是宽带还是手机共享。

// exitCache 保存各网卡的探测结果。刷新页面不该丢掉刚测出来的出口，
// 因为探测要几秒，而列表每 5 秒自动刷新一次。
const exitCache = new Map();

// meteredAtRisk 判断一张限流量网卡是否可能被普通程序误用。
//
// 条件是「被标注为限流量」+「持有默认路由」+「跃点数还不够高」。
// 只要它有默认路由，有线网一断系统就会切过来 —— 哪怕此刻默认出口
// 并不是它。这正是需要主动降优先级的场景。
function meteredAtRisk(it) {
  return it.kind === 'metered' && it.hasDefaultRoute &&
    (!it.metric || it.metric < 9999);
}

// meteredRiskNote 在跃点数后面补一句风险说明或已处理标记。
function meteredRiskNote(it) {
  if (it.kind !== 'metered' || !it.hasDefaultRoute) return '';
  if (it.metric >= 9999) {
    return ' <span class="tag ok" title="普通程序不会再选择这张网卡">已降级</span>';
  }
  return ' <span class="tag warn" title="有线网一旦断开，系统会切到这张网卡，普通程序将开始消耗手机流量">可能被抢用</span>';
}

function netCard(it) {
  const usable = it.usable;
  const tags = [];
  if (it.kind) tags.push(`<span class="tag info">${esc(it.kind)}</span>`);
  if (it.hasDefaultRoute) tags.push('<span class="tag warn" title="未绑定网卡的程序流量都走这里">默认路由</span>');
  if (it.usb) tags.push(`<span class="tag muted mono">usb ${esc(it.usb)}</span>`);
  if (!it.up) tags.push('<span class="tag muted">未启用</span>');

  const rows = [];
  const row = (k, v) => v ? `<div class="net-row"><b>${k}</b><span>${v}</span></div>` : '';
  rows.push(row('IPv4', (it.ipv4 || []).map((x) => `<code>${esc(x)}</code>`).join(' ') || '—'));
  rows.push(row('网关', it.gateway ? `<code>${esc(it.gateway)}</code>` : '—'));
  rows.push(row('DNS', (it.dns || []).map((x) => `<code>${esc(x)}</code>`).join(' ') || '—'));
  if (it.ipv6?.length) rows.push(row('IPv6', (it.ipv6 || []).map((x) => `<code>${esc(x)}</code>`).join(' ')));
  if (it.mac) rows.push(row('MAC', `<code>${esc(it.mac)}</code>`));
  if (it.description) rows.push(row('描述', esc(it.description)));
  if (it.driver) rows.push(row('驱动', esc(it.driver)));
  if (it.metric) rows.push(row('跃点数', `<code>${it.metric}</code>${meteredRiskNote(it)}`));
  rows.push(row('流量', `↓ ${bytes(it.rxBytes)}　↑ ${bytes(it.txBytes)}`));

  const cached = exitCache.get(it.name);
  let exit = '';
  if (cached?.err) {
    exit = `<div class="net-exit err">探测失败：${esc(cached.err)}</div>`;
  } else if (cached?.r) {
    const r = cached.r;
    const flags = [];
    if (r.mobile) flags.push('<span class="tag info">移动网络</span>');
    if (r.proxy) flags.push('<span class="tag warn">代理</span>');
    if (r.hosting) flags.push('<span class="tag muted">机房</span>');
    exit = `<div class="net-exit">
      <div class="ip">${esc(r.ip)}</div>
      <div>${esc(joinParts([joinParts([r.country, r.city], ' '), r.isp, r.as], ' · '))}</div>
      ${flags.length ? `<div class="flags" style="margin-top:5px">${flags.join('')}</div>` : ''}
    </div>`;
  } else if (cached?.pending) {
    exit = '<div class="net-exit">正在探测…</div>';
  }

  return `
  <div class="net-card${usable ? '' : ' dim'}">
    <div class="net-head">
      <span class="glyph ${usable ? 'ok' : 'off'}"></span>
      <span class="ifname">${esc(it.name)}</span>
      ${tags.join(' ')}
      <span class="grow"></span>
      ${it.blocker ? `<span class="tag muted" title="${esc(it.blocker)}">不可用</span>` : ''}
    </div>
    <div class="net-body">${rows.join('')}${exit}</div>
    <div class="net-foot">
      ${it.blocker ? `<span style="font-size:11px;color:var(--text-3)">${esc(it.blocker)}</span>` : ''}
      ${it.needsRoute ? '<span class="tag warn" title="启用通道时会自动建立独立路由表">需独立路由表</span>' : ''}
      <span class="grow"></span>
      ${meteredAtRisk(it) ? `<button class="btn tiny warn" data-deprio="${esc(it.name)}" title="把这张网卡的跃点数调到最高，普通程序就不会走它">降低优先级</button>` : ''}
      ${usable ? `<button class="btn tiny" data-nprobe="${esc(it.name)}">测试出口 IP</button>` : ''}
      ${usable ? `<button class="btn tiny ghost" data-nnew="${esc(it.name)}">建通道</button>` : ''}
    </div>
  </div>`;
}

function renderNetwork(d) {
  const list = d.interfaces || [];
  const dev = d.defaultRoute?.dev || '';
  const [shown, hidden] = visibleIfaces(list);

  $('netCount').textContent = `${list.length} 张网卡 · ${list.filter((i) => i.usable).length} 张可作为出口` +
    (dev ? ` · 默认路由在 ${dev}` : '');
  $('netBody').innerHTML = (shown.map(netCard).join('') || '<div class="empty">没有可用网卡。</div>')
    + hiddenNote(hidden);
}

// probeIface 探测单张网卡的出口，结果写入 exitCache 供渲染使用。
async function probeIface(name) {
  exitCache.set(name, { pending: true });
  if (page === 'network') refresh();
  try {
    const r = await api(`/v1/interfaces/${encodeURIComponent(name)}/probe`, { method: 'POST' });
    exitCache.set(name, { r });
    toast(`${name} 出口 ${r.ip}${r.country ? ' · ' + r.country : ''}`);
  } catch (e) {
    exitCache.set(name, { err: e.message });
    toast(`${name} 探测失败`);
  }
  if (page === 'network') refresh();
}


// ── 启动自检 ────────────────────────────────────────────
//
// 系统重启后打开界面，最需要立刻知道的是"配置有没有加载成功、通道有没有起来"，
// 而不是自己逐页翻。所以打开时自动跑一遍，有问题才打扰用户。

let checkShown = false;

async function runSelfCheck(manual = false) {
  const box = $('checkBanner');
  if (!box) return;
  try {
    const rep = await api('/v1/selfcheck');

    // 全部正常时不常驻占地方 —— 手动触发才给个确认，
    // 自动跑的结果只在有问题时才显示。
    if (rep.ok && !rep.warns) {
      box.hidden = true;
      if (manual) toast('自检通过：' + rep.summary);
      return;
    }

    const rows = rep.items
      .filter((i) => i.status !== 'ok')
      .map((i) => `<div class="chk-row ${esc(i.status)}">
        <span class="glyph ${i.status === 'fail' ? 'err' : 'warn'}"></span>
        <span class="chk-name">${esc(i.name)}</span>
        <span class="chk-detail">${esc(i.detail)}${
          i.hint ? `<br><span class="chk-hint">→ ${esc(i.hint)}</span>` : ''}</span>
      </div>`).join('');

    box.className = 'chk-banner' + (rep.fails ? ' fail' : '');
    box.innerHTML = `
      <div class="chk-head">
        <span class="glyph ${rep.fails ? 'err' : 'warn'}"></span>
        <b>启动自检：${esc(rep.summary)}</b>
        <span class="grow"></span>
        <button class="btn tiny ghost" id="recheck">重新检查</button>
        <button class="btn tiny ghost" id="closeCheck">✕</button>
      </div>
      ${rows}`;
    box.hidden = false;
    checkShown = true;
  } catch (e) {
    if (manual) toast(`自检失败：${e.message}`);
  }
}

// ── 节点配置生成 ────────────────────────────────────────

// clashNodeName 生成一个在各类客户端里都安全的节点名。
//
// 优先用通道 ID：它是用户自己起的短标识。网卡名不能直接用 ——
// 中文 Windows 上是「以太网 4」这种带空格的中文，放进 YAML 节点名
// 或分享链接里会出问题（此前复制出来的就是 `CNET-以太网 4`）。
function clashNodeName(c) {
  const base = c.id || c.iface?.name || 'channel';
  const safe = base
    .replace(/[^A-Za-z0-9_-]/g, '-')  // 非 ASCII 与空格一律换成连字符
    .replace(/-+/g, '-')
    .replace(/^-|-$/g, '');
  return 'CNET-' + (safe || 'channel').toUpperCase();
}

// reachableHost 推断客户端该连哪个地址。
//
// 不能直接用 listen —— `0.0.0.0` 是「监听所有网卡」的意思，
// 不是一个能连的地址。客户端拿它去连必然失败。
//
// 返回 {host, guessed}：guessed 为真表示这是猜的，需要提示用户核对。
function reachableHost(c) {
  if (c.addressReport?.enabled && c.addressReport.ip) return { host: c.addressReport.ip, guessed: false };
  if (c.udpAdvertiseIP) return { host: c.udpAdvertiseIP, guessed: false };
  const listen = c.listen || '';
  // 监听具体地址时直接用它，没有歧义。
  if (listen && listen !== '0.0.0.0' && listen !== '::') {
    return { host: listen, guessed: false };
  }

  // 监听 0.0.0.0 时从本机网卡里挑一个局域网地址。
  // 排除出口网卡本身：手机 USB 网段（如 10.201.123.x）是手机分配的，
  // 局域网里其他机器根本访问不到，填上去等于给了个不通的地址。
  const bindName = c.iface?.name;
  for (const i of ifaceList) {
    if (i.name === bindName || i.name === 'lo') continue;
    for (const cidr of (i.ipv4 || [])) {
      const ip = String(cidr).split('/')[0];
      if (/^(192\.168\.|10\.|172\.(1[6-9]|2\d|3[01])\.)/.test(ip)) {
        return { host: ip, guessed: true };
      }
    }
  }
  return { host: '工作机的局域网IP', guessed: true };
}

// buildNodeSnippet 生成可直接粘贴使用的节点配置。
//
// 给的是 **socks5** 节点而不是 http，因为只有 SOCKS5 能带 UDP。
// 通道的同一个端口上 HTTP 和 SOCKS5 都在监听（按首字节自动分派），
// 所以这里换成 socks5 不需要改任何服务端配置，纯赚。
//
// 为什么这件事重要：HTTP 代理协议里没有 UDP 的位置。节点写成 type: http 时，
// Clash 会把 QUIC、游戏、语音这些 UDP 流量直接放弃 —— 不报错，
// 就是某些应用用不了。写成 socks5 且 udp: true 才能让它们也走指定网卡。
//
// 同时给出 v2rayN / NekoBox 这类客户端的手填参数 —— 它们不吃 Clash 的 YAML，
// 而 SOCKS5 没有统一的分享链接格式，与其给一条各家解析不一的链接，
// 不如把参数列清楚。
function buildNodeSnippet(c) {
  const name = clashNodeName(c);
  const { host, guessed } = reachableHost(c);

  const lines = [];
  if (guessed) {
    lines.push(`# 注意：通道监听的是 ${c.listen}（所有网卡），下面的地址是推断的，`);
    lines.push(`# 请确认它是客户端能访问到的那个 IP。`);
  }
  lines.push(`  - name: ${name}`);
  lines.push(`    type: socks5`);
  lines.push(`    server: ${host}`);
  lines.push(`    port: ${c.port}`);
  if (c.hasAuth) {
    // 用户名由控制面返回，可以直接填好 —— 它本来就要原样写进客户端配置。
    // 密码不经过控制面（也不该经过），只能留占位让用户自己补。
    lines.push(`    username: ${c.authUser || '填你设置的用户名'}`);
    lines.push(`    password: 填你设置的密码`);
  }
  lines.push(`    udp: true`);
  lines.push('');
  lines.push(`# udp: true 是 UDP（QUIC、游戏、语音）能走这个出口的开关，别删。`);
  lines.push(`# 若客户端只支持 HTTP 代理，把 type 改成 http 也能用，但会失去 UDP。`);
  lines.push('');
  lines.push(`# v2rayN / NekoBox 等客户端手动添加：`);
  lines.push(`#   类型 SOCKS5    地址 ${host}    端口 ${c.port}`);
  if (c.hasAuth) {
    lines.push(`#   并填入该通道的用户名与密码`);
  }
  return lines.join('\n');
}

// 顶部地址来自同一上报状态，不额外探测公网，也不读取 USB 出口 IP。
let publicIPStatus = null;
let publicIPUnavailable = false;
function renderPublicIP() {
  const state = publicIPStatus;
  const button = $('copyPublicIP');
  const known = !!state?.ip;
  const last = Date.parse(state?.lastSuccess);
  const stale = publicIPUnavailable || !!state?.error || (known && (!(last > 0) || Date.now() - last > 30000));
  $('publicIPValue').textContent = known ? state.ip : '—';
  $('publicIPState').textContent = publicIPUnavailable ? '状态未知' : !state?.enabled ? '未启用上报' : stale ? '上报异常' : known ? '已同步' : '等待上报';
  button.disabled = !known;
  button.classList.toggle('stale', stale);
  button.title = ['家庭宽带公网入口地址，点击仅复制 IP', last > 0 ? `最近成功：${new Date(last).toLocaleString()}` : '尚未成功上报', state?.error || '', stale && known ? '当前保留最近一次成功地址' : ''].filter(Boolean).join('；');
}
async function refreshPublicIP() {
  try { publicIPStatus = await api('/v1/address-report'); publicIPUnavailable = false; }
  catch { publicIPUnavailable = true; }
  renderPublicIP();
}
$('copyPublicIP').addEventListener('click', async () => {
  if (!publicIPStatus?.ip) return;
  try { await navigator.clipboard.writeText(publicIPStatus.ip); toast(`已复制公网入口 IP：${publicIPStatus.ip}`); }
  catch { toast('复制失败，请手动复制顶部显示的 IP'); }
});

// ── 公网 IP 变更日志页 ──────────────────────────────────
//
// 本机记录每次刷新都取（daemon 读内存，开销为零）；
// 服务器记录要 daemon 发一次 HTTPS 请求，只在进入页面和点「刷新」时取，
// 结果缓存在 ipServer 里，自动刷新时继续显示缓存。

let ipServer = null;        // 最近一次的服务器记录 {entries, error}，没查过为 null
let ipServerWanted = false; // 下一次刷新是否要带上服务器记录

async function refreshIPHistory() {
  const withServer = ipServerWanted;
  ipServerWanted = false;
  const d = await api(`/v1/address-report/history${withServer ? '?server=1' : ''}`);
  if (withServer) ipServer = d.server || null;
  const local = d.local || [];
  $('ipCount').textContent = local.length ? `本机 ${local.length} 条` : '';
  $('ipBody').innerHTML = renderIPHistoryHTML(local, ipServer, publicIPStatus, esc);
}

// ── MTProto 页 ──────────────────────────────────────────

let mtStatus = null; // 最近一次的 MTProto 状态，按钮处理时用

// 复制 MTProto 链接 / 密钥。复制的是完整值，页面上显示的是遮住中间的版本。
async function copyMTProto(kind) {
  if (!mtStatus) return;
  const value = kind === 'link' ? mtStatus.link : kind === 'web' ? mtStatus.webLink : mtStatus.secret;
  const name = kind === 'link' ? 'tg:// 链接' : kind === 'web' ? 't.me 链接' : '密钥';
  if (!value) return;
  try { await navigator.clipboard.writeText(value); toast(`已复制${name}`); }
  catch { toast('复制失败，剪贴板不可用'); }
}

// 「修改设置」对话框。保存后入口立即按新设置重启。
function editMTProto() {
  if (!mtStatus) return;
  openModal('MTProto 设置', mtprotoFormHTML(mtStatus, esc), async () => {
    const port = Number($('mtPort').value);
    if (!Number.isInteger(port) || port < 1 || port > 65535) { modalError('端口应为 1–65535'); return; }
    const payload = {
      port,
      listen: $('mtListen').value.trim(),
      upstream: $('mtUpstream').value.trim(),
      publicHost: $('mtPublicHost').value.trim(),
    };
    try {
      mtStatus = await api('/v1/mtproto', jsonReq('PATCH', payload));
      closeModal();
      toast(mtStatus.error ? `已保存，但启动失败：${mtStatus.error}` : '已保存');
      refresh();
    } catch (e) { modalError(e.message); }
  });
}

// 启用 / 停用。首次启用时 daemon 会自动分配默认端口并生成密钥。
async function toggleMTProto() {
  if (!mtStatus) return;
  const on = !mtStatus.enabled;
  try {
    mtStatus = await api('/v1/mtproto', jsonReq('PATCH', { enabled: on }));
    toast(on ? (mtStatus.error ? `启动失败：${mtStatus.error}` : 'MTProto 入口已启动') : 'MTProto 入口已停用');
  } catch (e) { toast(`操作失败：${e.message}`); }
  refresh();
}

// 「更换密钥」对话框。旧链接会立即失效。
function rotateMTProto() {
  if (!mtStatus) return;
  openModal('更换 MTProto 密钥', mtprotoRotateHTML(mtStatus, esc), async () => {
    try {
      mtStatus = await api('/v1/mtproto/secret', jsonReq('POST', { domain: $('mtDomain').value.trim() }));
      closeModal();
      toast('已更换密钥，请把新链接重新导入到各设备');
      refresh();
    } catch (e) { modalError(e.message); }
  }, '更换');
}

// 测试上游：daemon 经上游请求一次 Telegram 官方接口。结果用提示条显示 ——
// 页面每 5 秒重绘，写进页面里的结果马上就会被冲掉。
async function testMTProtoUpstream(btn) {
  btn.disabled = true;
  btn.textContent = '测试中…';
  try {
    const r = await api('/v1/mtproto/test-upstream', jsonReq('POST', {}));
    toast(`上游可用：经上游访问 Telegram 往返 ${r.latencyMs} ms`);
  } catch (e) {
    toast(`上游不可用：${e.message}`);
  } finally {
    btn.disabled = false;
    btn.textContent = '测试上游';
  }
}

// 这两页按钮的点击处理，单独一个监听器，和其他页面的处理互不影响。
document.addEventListener('click', async (ev) => {
  if (ev.target.closest('#ipHistoryBtn')) { go('ip'); return; }
  if (ev.target.closest('#ipServerRefresh')) { ipServerWanted = true; ipServer = null; refresh(); return; }
  const copy = ev.target.closest('[data-mtcopy]');
  if (copy) { await copyMTProto(copy.dataset.mtcopy); return; }
  if (ev.target.closest('#mtEdit')) { editMTProto(); return; }
  if (ev.target.closest('#mtToggle')) { await toggleMTProto(); return; }
  if (ev.target.closest('#mtRotate')) { rotateMTProto(); return; }
  const test = ev.target.closest('#mtTestUpstream');
  if (test) { await testMTProtoUpstream(test); }
});

// ── 访问白名单页 ────────────────────────────────────────

let acView = null; // 最近一次的白名单状态，按钮处理时用

// renderAccess 用最新状态重绘白名单管理界面。
//
// 同一套管理界面出现在两个地方：左侧「访问白名单」页（#acBody）和「设置」页里的
// 「访问白名单」一节（#settingsAccessBox）。按钮都是按 id / data 属性用 closest 识别的，
// 两处共用同一组点击处理，不需要另写一份。
// 为了不让页面里同时存在两份相同 id 的元素，只画到当前所在页面的那个容器里，
// 另一个容器清空（切回去时 refresh 会重新拉取并画出来）。
function renderAccess(v) {
  acView = v;
  const html = renderAccessHTML(v, esc);
  const settingsBox = $('settingsAccessBox');
  if (page === 'settings' && settingsBox) {
    settingsBox.innerHTML = html;
    $('acBody').innerHTML = '';
  } else {
    $('acBody').innerHTML = html;
    if (settingsBox) settingsBox.innerHTML = '';
  }
}

// refreshSettingsAccess 在「设置」页里拉取并显示白名单管理。
//
// 单独请求、单独兜错误：daemon 是旧版本（没有 /v1/access）或请求失败时，
// 只在这一节显示原因，不影响设置页其他部分。
async function refreshSettingsAccess() {
  const box = $('settingsAccessBox');
  if (!box) return;
  // 设置页每次刷新都会整页重画，先用上一次的状态立即画出来，避免这一节闪一下空白。
  if (acView) {
    box.innerHTML = renderAccessHTML(acView, esc);
    $('acBody').innerHTML = ''; // 同样避免两处同时存在相同 id
  }
  try {
    const v = await api('/v1/access');
    // 请求期间用户可能已经切到别的页面，这时不再往设置页里画。
    if (page === 'settings') renderAccess(v);
  } catch (e) {
    box.innerHTML = `<div class="card-err">读取白名单失败：${esc(e.message)}
      <div class="hint">cnetworkd 版本过旧时没有这个功能，请换成新版 cnetworkd.exe。</div></div>`;
  }
}

// patchAccess 修改开关（enabled / dynamic / denyLAN），成功后重绘并提示。
async function patchAccess(payload, okMsg) {
  try {
    renderAccess(await api('/v1/access', jsonReq('PATCH', payload)));
    toast(okMsg);
  } catch (e) {
    toast(`修改失败：${e.message}`);
  }
}

// toggleAccess 启用或关闭白名单。启用前弹确认框说明影响（没有外网条目时额外警告）。
function toggleAccess() {
  if (!acView) return;
  if (acView.enabled) {
    patchAccess({ enabled: false }, '白名单已关闭，所有来源都能连接（仍需密码）');
    return;
  }
  const remote = (acView.static || []).length + ((acView.status || {}).dynamicCount || 0);
  const dynamic = acView.dynamic && acView.dynamicAvailable;
  openModal('启用访问白名单', accessEnableWarnHTML(remote, dynamic), async () => {
    try {
      renderAccess(await api('/v1/access', jsonReq('PATCH', { enabled: true })));
      closeModal();
      toast('白名单已启用');
    } catch (e) {
      modalError(e.message);
    }
  }, '启用');
}

// addAccessStatic 弹出「添加 IP」对话框。prefill 是预填的地址（从被拒列表点「加入白名单」时）。
function addAccessStatic(prefill) {
  openModal('添加到白名单', accessAddFormHTML(prefill, esc), async () => {
    const cidr = $('acCidr').value.trim();
    if (!cidr) { modalError('请填写 IP 或网段'); return; }
    try {
      renderAccess(await api('/v1/access/static', jsonReq('POST', { cidr, note: $('acNote').value.trim() })));
      closeModal();
      toast(`已加入白名单：${cidr}`);
    } catch (e) {
      modalError(e.message);
    }
  }, '添加');
  // 预填了地址时光标放到备注框，用户通常只需要补个备注。
  if (prefill) $('acNote').focus();
}

// removeAccessStatic 删除一条固定条目。删除可以随时再加回来，所以不弹确认框。
async function removeAccessStatic(cidr) {
  try {
    renderAccess(await api('/v1/access/static/remove', jsonReq('POST', { cidr })));
    toast(`已从白名单删除：${cidr}`);
  } catch (e) {
    toast(`删除失败：${e.message}`);
  }
}

// 白名单页按钮的点击处理，单独一个监听器，和其他页面的处理互不影响。
document.addEventListener('click', async (ev) => {
  if (ev.target.closest('#acToggle')) { toggleAccess(); return; }
  if (ev.target.closest('#acLanToggle')) {
    if (!acView) return;
    await patchAccess({ denyLAN: !acView.denyLAN }, acView.denyLAN ? '局域网已改为放行' : '局域网已改为不放行');
    return;
  }
  if (ev.target.closest('#acDynToggle')) {
    if (!acView) return;
    await patchAccess({ dynamic: !acView.dynamic }, acView.dynamic ? '已停止订阅动态名单' : '已开始订阅动态名单');
    return;
  }
  if (ev.target.closest('#acAdd')) { addAccessStatic(''); return; }
  const allow = ev.target.closest('[data-acallow]');
  if (allow) { addAccessStatic(allow.dataset.acallow); return; }
  const remove = ev.target.closest('[data-acremove]');
  if (remove) { await removeAccessStatic(remove.dataset.acremove); }
});

// ── 主流程 ──────────────────────────────────────────────

let channels = [];
let ifaceList = [];

// refresh 拉取当前页需要的数据并重绘。
//
// refreshing / refreshQueued 防止刷新叠加：定时器每 5 秒来一次，手动操作后
// 也会触发，上一轮还没回来就再发一轮的话，请求会排队堆积，界面反而更新得更慢。
// 期间来的请求不会被丢掉，而是压成一次，等这轮结束后补跑 —— 直接丢弃的话
// 切换页面时可能永远不渲染新页。
let refreshing = false;
let refreshQueued = false;

async function refresh() {
  if (refreshing) {
    refreshQueued = true;
    return;
  }
  refreshing = true;
  try {
    await Promise.all([doRefresh(), refreshPublicIP()]);
  } finally {
    refreshing = false;
  }
  if (refreshQueued) {
    refreshQueued = false;
    await refresh();
  }
}

async function doRefresh() {
  try {
    if (page === 'channels') {
      const [chData, ifData] = await Promise.all([api('/v1/channels'), api('/v1/interfaces')]);
      channels = chData.channels || [];
      ifaceList = ifData.interfaces || [];
      renderRoute(ifData.defaultRoute, ifaceList);

      updateChannelCount();
      renderChannels();

      const used = new Set(channels.map((c) => c.iface?.name).filter(Boolean));
      const all = ifaceList.filter((i) => !used.has(i.name) && i.name !== 'lo');
      const [cands, hidden] = visibleIfaces(all);
      $('candHead').hidden = cands.length === 0 && hidden === 0;
      $('candCount').textContent = `${cands.length} 个未建通道`;
      $('candidates').innerHTML = cands.map(candidate).join('') + hiddenNote(hidden);
    } else if (page === 'network') {
      const d = await api('/v1/interfaces');
      ifaceList = d.interfaces || [];
      renderNetwork(d);
    } else if (page === 'traffic') {
      renderTraffic((await api('/v1/traffic')).traffic || []);
    } else if (page === 'logs') {
      renderLogs(await api(`/v1/logs?limit=300${logLevel ? '&level=' + logLevel : ''}`));
    } else if (page === 'ip') {
      await refreshIPHistory();
    } else if (page === 'mtproto') {
      mtStatus = await api('/v1/mtproto');
      $('mtBody').innerHTML = renderMTProtoHTML(mtStatus, esc, bytes);
    } else if (page === 'access') {
      renderAccess(await api('/v1/access'));
    } else if (page === 'settings') {
      // 这一页也要网卡列表：新增网卡标注时要从当前在线的网卡里挑，
      // 让用户从实际存在的网卡里选，而不是手敲 vid:pid。
      const [sData, ifData] = await Promise.all([api('/v1/settings'), api('/v1/interfaces')]);
      ifaceList = ifData.interfaces || [];
      renderSettings(sData);
      // 设置页里的「访问白名单」一节，数据单独拉取（见 refreshSettingsAccess）。
      await refreshSettingsAccess();
      // 路径走 /app/ 而不是 /v1/ —— 要合并 GUI 自己的日志路径，
      // 且 daemon 没起来时也该显示出已知的那部分。
      renderPaths();
      renderAutostart();
    }
    document.querySelector('.daemon').innerHTML = '<span class="glyph ok"></span> daemon 已连接';
  } catch (e) {
    document.querySelector('.daemon').innerHTML = '<span class="glyph err"></span> daemon 未连接';

    // 下面会把通道容器换成错误提示，缓存的卡片 HTML 随之失效。
    // 不清掉的话，恢复连接后差量比对会拿旧 HTML 和新卡片比，可能漏掉更新。
    lastCardHTML.clear();

    // 横幅里的内容是页面初始的占位文本，连不上时必须清掉，
    // 否则会把上一次（甚至别的机器的）状态当成当前状态显示。
    const banner = $('routeBanner');
    banner.classList.add('calm');
    banner.querySelector('.l1').innerHTML = '系统默认路由 <span class="arrow">→</span> <code>未知</code>';
    $('routeMsg').textContent = 'daemon 未连接，无法读取网络状态。';

    const box = page === 'channels' ? $('channels')
      : page === 'network' ? $('netBody')
      : page === 'traffic' ? $('trafficBody')
      : page === 'logs' ? $('logBody')
      : page === 'ip' ? $('ipBody')
      : page === 'mtproto' ? $('mtBody')
      : page === 'access' ? $('acBody') : $('settingsBody');
    if (box) {
      box.innerHTML = `<div class="card-err" style="margin:10px 0">${esc(e.message)}</div>
        <div style="display:flex;gap:8px;margin-top:10px">
          <button class="btn tiny primary" id="startDaemon">启动 cnetworkd</button>
          <button class="btn tiny ghost" id="retryConn">重试连接</button>
        </div>`;
    }
    ['chCount', 'netCount'].forEach((id) => { if ($(id)) $(id).textContent = '未连接'; });
  }
}

// ── 交互 ────────────────────────────────────────────────

document.addEventListener('click', async (ev) => {
  const showAll = ev.target.closest('[data-showinactive]');
  if (showAll) {
    ev.preventDefault();
    prefs.showInactive = true;
    savePrefs();
    refresh();
    toast('已显示全部网卡，可在设置页关闭');
    return;
  }

  if (ev.target.closest('#recheck')) { await runSelfCheck(true); return; }
  if (ev.target.closest('#closeCheck')) { $('checkBanner').hidden = true; return; }
  if (ev.target.closest('#runCheck')) { await runSelfCheck(true); return; }

  const rail = ev.target.closest('.rail-btn[data-page]');
  if (rail) { go(rail.dataset.page); return; }

  const seg = ev.target.closest('#logFilter button');
  if (seg) {
    document.querySelectorAll('#logFilter button').forEach((b) => b.classList.remove('on'));
    seg.classList.add('on');
    logLevel = seg.dataset.level;
    refresh();
    return;
  }

  if (ev.target.closest('#modalCancel, #modalClose') ||
      (ev.target.id === 'modal')) { closeModal(); return; }

  if (ev.target.closest('#modalOK') && modalOK) {
    const fn = modalOK;
    $('modalOK').disabled = true;
    try { await fn(); } finally { $('modalOK').disabled = false; }
    return;
  }

  if (ev.target.closest('#saveSettings')) { await saveSettings(); return; }

  if (ev.target.closest('#addIfaceBtn')) {
    const pick = $('addIface')?.value || '';
    if (!pick) { toast('请先选择一张网卡'); return; }
    await addIfaceLabel(pick);
    return;
  }

  if (ev.target.closest('#startDaemon')) {
    const btn = ev.target.closest('#startDaemon');
    btn.disabled = true;
    btn.textContent = '正在启动…';
    try {
      await api('/app/daemon/start', { method: 'POST' });
      toast('cnetworkd 已启动');
    } catch (e) {
      toast(`启动失败：${e.message}`);
    }
    await refresh();
    return;
  }
  if (ev.target.closest('#retryConn')) { await refresh(); return; }

  if (ev.target.closest('#probeAll')) {
    const names = [...document.querySelectorAll('[data-nprobe]')].map((b) => b.dataset.nprobe);
    toast(`正在依次探测 ${names.length} 张网卡…`);
    // 串行探测：并发会让多张网卡同时抢占上行，结果不准，
    // 而且限流量网卡上每次探测都是真实流量。
    for (const n of names) await probeIface(n);
    return;
  }

  const np = ev.target.closest('[data-nprobe]');
  if (np) { await probeIface(np.dataset.nprobe); return; }

  const rv = ev.target.closest('[data-reveal]');
  if (rv) {
    try {
      const r = await fetch('/app/reveal', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ key: rv.dataset.reveal }),
      }).then((x) => x.json());
      if (r.error) throw new Error(r.error);
    } catch (e) {
      toast(`打开失败：${e.message}`);
    }
    return;
  }

  const dp = ev.target.closest('[data-deprio]');
  if (dp) {
    const name = dp.dataset.deprio;
    dp.disabled = true;
    try {
      const r = await api(`/v1/interfaces/${encodeURIComponent(name)}/metric`,
        jsonReq('POST', { deprioritize: true }));
      // 返回的是改完之后重新读出来的实际值，不是请求值 —— 这样
      // "没改上但没报错" 的情况也能被看出来。
      toast(`${name} 跃点数已设为 ${r.metric}，普通程序不会再走它`);
      await refresh();
    } catch (e) {
      // 最常见的失败是 daemon 没有管理员权限。用弹窗而不是 toast：
      // 这条提示要交代怎么解决，一行的提示条放不下也留不住。
      openModal('降低优先级失败',
        `<div class="hint">${esc(e.message)}</div>
         <div class="hint" style="margin-top:10px">
           这项操作要修改系统的接口跃点数，需要 <b>cnetworkd 以管理员身份运行</b>。<br>
           也可以在管理员命令提示符里手动执行：<br>
           <code class="mono">netsh interface ipv4 set interface ${esc(name)} metric=9999</code>
         </div>`,
        () => closeModal(), '知道了');
    } finally {
      dp.disabled = false;
    }
    return;
  }

  const nn = ev.target.closest('[data-nnew]');
  if (nn) {
    const it = ifaceList.find((i) => i.name === nn.dataset.nnew);
    go('channels');
    setTimeout(() => {
      const pre = {
        bindRaw: it?.usb ? { usb: it.usb } : { ifname: nn.dataset.nnew },
        listen: '127.0.0.1', port: 29991, route: 'auto', enabled: true,
      };
      openModal('新建通道', channelForm(pre, ifaceList), async () => {
        const p = readForm();
        const bad = validateForm(p, true);
        if (bad) return modalError(bad);
        try {
          const r = await api('/v1/channels', jsonReq('POST', p));
          closeModal();
          toast(r.warning ? `已创建但未启动：${r.warning}` : `通道 ${p.id} 已创建`);
          await refresh();
        } catch (e) { modalError(e.message); }
      }, '创建');
    }, 350);
    return;
  }

  const t = ev.target.closest('[data-toggle],[data-probe],[data-copy],[data-edit],[data-del],[data-new],#refreshAll,#newChannel');
  if (!t) return;

  if (t.id === 'refreshAll') { toast('正在刷新…'); await refresh(); return; }

  if (t.id === 'newChannel' || t.dataset.new) {
    const pre = t.dataset.new
      ? { bindRaw: ifaceList.find((i) => i.name === t.dataset.new)?.usb
            ? { usb: ifaceList.find((i) => i.name === t.dataset.new).usb }
            : { ifname: t.dataset.new },
          listen: '127.0.0.1', port: 29991, route: 'auto', enabled: true }
      : null;
    openModal('新建通道', channelForm(pre, ifaceList), async () => {
      const p = readForm();
      const bad = validateForm(p, true);
      if (bad) return modalError(bad);
      try {
        const r = await api('/v1/channels', jsonReq('POST', p));
        closeModal();
        toast(r.warning ? `通道已创建但未启动：${r.warning}` : `通道 ${p.id} 已创建`);
        await refresh();
      } catch (e) { modalError(e.message); }
    }, '创建');
    return;
  }

  if (t.dataset.edit) {
    const c = channels.find((x) => x.id === t.dataset.edit);
    if (!c) return;
    // bind 在状态里是可读字符串（"usb=1234:5678"），这里还原成结构。
    // authUser 是控制面返回的真实用户名，直接预填 —— 此前这里填的是
    // 占位串 "(已配置)"，用户既看不到自己配的是什么，也没法只改密码。
    const [k, v] = (c.bind || '').split('=');
    const pre = { ...c, bindRaw: { [k]: v } };
    openModal(`编辑通道 ${c.id}`, channelForm(pre, ifaceList), async () => {
      const p = readForm();
      const bad = validateForm(p, false);
      if (bad) return modalError(bad);
      try {
        const r = await api(`/v1/channels/${encodeURIComponent(c.id)}`, jsonReq('PATCH', p));
        closeModal();
        toast(r.warning ? `已保存但启动失败：${r.warning}` : `通道 ${c.id} 已更新`);
        // 成功时响应体就是通道状态；带 warning 时它在 channel 字段里。
        if (!applyChannelState(r.channel || r)) await refresh();
      } catch (e) { modalError(e.message); }
    });
    return;
  }

  if (t.dataset.del) {
    const id = t.dataset.del;
    openModal('删除通道', `<div style="font-size:12.5px;line-height:1.7">
      确定删除通道 <code>${esc(id)}</code>？<br>
      监听端口会关闭，它建立的独立路由表也会一并清理。<br>
      <span style="color:var(--text-3)">正在使用该端口的客户端会立即断开。</span></div>`,
      async () => {
        try {
          await api(`/v1/channels/${encodeURIComponent(id)}`, { method: 'DELETE' });
          closeModal(); toast(`通道 ${id} 已删除`); await refresh();
        } catch (e) { modalError(e.message); }
      }, '删除');
    return;
  }

  if (t.dataset.toggle) {
    const id = t.dataset.toggle;
    const on = t.dataset.on === 'true';
    if (pendingToggle.has(id)) return; // 已在处理中，忽略连点

    // 先把本地状态拨过去再发请求。后端要关监听、拆路由表，一来一回
    // 从几百毫秒到几秒不等；等它回来才动界面，用户会以为点了没反应。
    // 注意改的是数据再重绘，而不是直接改 DOM —— 否则下一轮刷新会把手改的样子盖掉。
    pendingToggle.add(id);
    const i = channels.findIndex((c) => c.id === id);
    if (i >= 0) channels[i] = { ...channels[i], status: on ? 'stopped' : 'running' };
    renderChannels();
    updateChannelCount();

    try {
      const st = await api(
        `/v1/channels/${encodeURIComponent(id)}/${on ? 'disable' : 'enable'}`, { method: 'POST' });
      toast(on ? `通道 ${id} 已停用` : `通道 ${id} 已启用`);
      pendingToggle.delete(id);
      // 响应里就是这个通道的完整新状态，直接用它更新那张卡；
      // 拿不到（比如通道已被删）才退回整轮刷新。
      if (!applyChannelState(st)) await refresh();
    } catch (e) {
      // 失败时不能停在乐观状态上，必须用服务端的真实状态盖回来
      toast(`操作失败：${e.message}`);
      pendingToggle.delete(id);
      await refresh();
    }
    return;
  }

  if (t.dataset.probe) {
    const id = t.dataset.probe;
    if (pendingProbe.has(id)) return; // 已在探测中，忽略连点

    pendingProbe.add(id);
    renderChannels(); // 让刷新图标转起来，表示确实在做事
    toast(`正在探测 ${id} 的出口…`);
    try {
      const r = await api(`/v1/channels/${encodeURIComponent(id)}/probe`, { method: 'POST' });
      toast(`${id} 出口 ${r.ip}${r.country ? ' · ' + r.country : ''}`);
      // 探测结果的字段与卡片里用的 c.probe 完全一致，直接写进去即可。
      // 此前这里要再跑一整轮 refresh 把同一份数据重新取回来，
      // 探测本身两三秒就完了，界面却要等那一轮才更新。
      const i = channels.findIndex((c) => c.id === id);
      if (i >= 0) channels[i] = { ...channels[i], probe: r };
    } catch (e) {
      toast(`探测失败：${e.message}`);
    } finally {
      pendingProbe.delete(id);
      renderChannels();
    }
    return;
  }

  if (t.dataset.copy) {
    const c = channels.find((x) => x.id === t.dataset.copy);
    if (!c) return;
    try {
      await navigator.clipboard.writeText(buildNodeSnippet(c));
      toast(`已复制 ${clashNodeName(c)} 的节点配置`);
    } catch { toast('复制失败，请手动选取'); }
  }
});

// addIfaceLabel 为一张网卡新建一条标注，默认不限量、无配额。
//
// 加完之后它才会出现在下面的列表里，用户也才有地方填月配额。
// 这里只追加条目、不动其他设置：直接复用界面上现有的输入框做提交，
// 会把用户还没改完的内容一起写进去。
async function addIfaceLabel(pick) {
  // 值形如 "usb:1234:5678" 或 "ifname:以太网 2"，只在第一个冒号处切分 ——
  // USB vid:pid 本身就含冒号。
  const i = pick.indexOf(':');
  const match = { [pick.slice(0, i)]: pick.slice(i + 1) };

  try {
    // 以服务端当前的配置为基准追加，避免覆盖别处刚改过的内容
    const cur = await api('/v1/settings');
    await api('/v1/settings', jsonReq('PATCH', {
      probe: cur.probe,
      interfaces: [...(cur.interfaces || []),
        { match, label: '', kind: 'unlimited', quota: null }],
    }));
    toast('已添加网卡标注，现在可以在下面填月配额了');
    await refresh();
  } catch (e) {
    toast(`添加失败：${e.message}`);
  }
}

async function saveSettings() {
  const ifs = [];
  document.querySelectorAll('[data-if]').forEach((el) => {
    const i = Number(el.dataset.if);
    ifs[i] = ifs[i] || { quota: {} };
    const k = el.dataset.k;
    if (k === 'label' || k === 'kind') ifs[i][k] = el.value;
    else ifs[i].quota[k] = k === 'monthly' ? el.value : Number(el.value);
  });

  const cur = await api('/v1/settings');
  const payload = {
    probe: {
      interval: $('sInterval').value.trim(),
      timeout: $('sTimeout').value.trim(),
      endpoint: $('sEndpoint').value.trim(),
    },
    interfaces: (cur.interfaces || []).map((it, i) => ({
      match: it.match,
      label: ifs[i]?.label ?? it.label,
      kind: ifs[i]?.kind ?? it.kind,
      quota: ifs[i]?.quota?.monthly ? ifs[i].quota : null,
    })),
  };
  try {
    await api('/v1/settings', jsonReq('PATCH', payload));
    toast('设置已保存');
    await refresh();
  } catch (e) { toast(`保存失败：${e.message}`); }
}

document.addEventListener('change', async (ev) => {
  // 选择"手动指定"时展开匹配条件输入框
  if (ev.target.id === 'fIfacePick') {
    const manual = $('manualBind');
    if (manual) manual.hidden = ev.target.value !== '__manual__';
    return;
  }

  // 监听地址一变，下面那段说明也要跟着换 —— 「仅本机连不上局域网」
  // 和「对局域网开放必须设认证」是两件相反的事，不能用同一句话糊过去。
  if (ev.target.id === 'fListenPick' || ev.target.id === 'fListen') {
    const custom = $('customListen');
    if (custom && ev.target.id === 'fListenPick') {
      custom.hidden = ev.target.value !== '__custom__';
    }
    const hint = $('listenHint');
    if (hint) hint.innerHTML = listenHintHTML(readListen());
    return;
  }
  // 界面偏好即时生效，不需要点保存 —— 它不涉及 daemon 配置
  if (ev.target.id === 'pShowInactive') {
    prefs.showInactive = ev.target.checked;
    savePrefs();
    refresh();
    return;
  }
  if (ev.target.id === 'pAutostart') {
    const on = ev.target.checked;
    ev.target.disabled = true;
    try {
      const r = await fetch('/app/autostart', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled: on }),
      });
      const d = await r.json();
      if (!r.ok) throw new Error(d.error || '设置失败');
      toast(on ? '已设为开机自动启动' : '已取消开机自动启动');
    } catch (e) {
      toast(`设置失败：${e.message}`);
    }
    ev.target.disabled = false;
    renderAutostart();
  }
});

document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape' && !$('modal').hidden) closeModal();
});

(async () => {
  loadPrefs();
  await bootstrap();
  await refresh();
  // 自检放在首次刷新之后：那时 daemon 已经拉起、通道也该启动完了，
  // 太早跑会把"正在启动"误报成"启动失败"。
  runSelfCheck();
  setInterval(() => { if ($('modal').hidden) refresh(); else refreshPublicIP(); }, REFRESH_MS);
  // "N 秒前探测"每秒走一格。这一步只改几个文本节点，不碰卡片结构，
  // 所以可以比数据刷新频繁得多。
  setInterval(() => { tickAgo(); renderPublicIP(); }, 1000);
  liveMonitor.refresh();
  setInterval(() => liveMonitor.refresh(), 1000);
})();
