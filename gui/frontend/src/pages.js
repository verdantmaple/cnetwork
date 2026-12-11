// 「公网 IP」和「MTProto」两个页面的渲染函数。
//
// 只负责把 daemon 返回的数据拼成 HTML，不发请求、不绑定事件 ——
// 请求和点击处理都在 main.js 里，和其他页面保持同一套刷新流程。
// 拆成单独文件只是因为 main.js 已经很长，不代表这两页有特殊机制。

// ── 时间格式 ─────────────────────────────────────────────
//
// 这两页的时间一律按北京时间（Asia/Shanghai）显示，并在表头注明。
// 原因：家庭宽带和上报服务器都在国内，看日志、对运营商的时候说的都是北京时间；
// 而工作机的系统时区不一定是北京（比如出差时），跟着系统时区显示会对不上。

const BJ_FORMAT = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai',
  year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', hour12: false,
});

// isZeroTime 判断后端返回的是不是「没有时间」：空值、解析失败，
// 或 Go 的零值时间 0001-01-01（序列化后就是这个样子）。
export function isZeroTime(iso) {
  if (!iso) return true;
  const t = Date.parse(iso);
  return !(t > 0);
}

// fmtBJ 把 ISO 时间转成「2026-10-26 13:04」形式的北京时间。没有时间时返回「—」。
export function fmtBJ(iso) {
  if (isZeroTime(iso)) return '—';
  // Intl 输出形如 "2026/10/26 13:04"，统一换成横杠。
  return BJ_FORMAT.format(new Date(iso)).replace(/\//g, '-');
}

// fmtDuration 把毫秒数转成「3 天 4 小时」「25 分钟」这类说法。
// 只保留最大的两级单位：IP 持续时长精确到分钟没有意义。
export function fmtDuration(ms) {
  if (!(ms > 0)) return '—';
  const min = Math.floor(ms / 60000);
  if (min < 1) return '不到 1 分钟';
  const d = Math.floor(min / 1440);
  const h = Math.floor((min % 1440) / 60);
  const m = min % 60;
  if (d > 0) return h > 0 ? `${d} 天 ${h} 小时` : `${d} 天`;
  if (h > 0) return m > 0 ? `${h} 小时 ${m} 分钟` : `${h} 小时`;
  return `${m} 分钟`;
}

// ── 公网 IP 变更日志 ─────────────────────────────────────

// withDurations 给按时间从旧到新排列的记录算出每个 IP 用了多久。
//
// 第 i 条的持续时间 = 第 i+1 条的时间 − 第 i 条的时间；
// 最后一条（当前 IP）还没结束，持续时间算到现在，并标记 current。
// 返回新数组，按时间从新到旧（界面上最新的在最上面）。
export function withDurations(entries, now = Date.now()) {
  const out = entries.map((e, i) => {
    const start = Date.parse(e.at);
    const next = i + 1 < entries.length ? Date.parse(entries[i + 1].at) : now;
    return { ...e, ms: next - start, current: i === entries.length - 1 };
  });
  return out.reverse();
}

// ipStats 统计已结束的 IP 的持续时长：次数、平均、最短、最长。
//
// 只算「已经换掉的」IP：当前 IP 还在用，把它算进去会把平均值拉低。
// 第一条记录的开始时间往往只是「开始记录的时间」而不是真实分配时间，
// 也排除掉，否则第一段会被算短。所以至少要 3 条记录才有统计值。
export function ipStats(entries) {
  const spans = [];
  for (let i = 1; i + 1 < entries.length; i++) {
    const ms = Date.parse(entries[i + 1].at) - Date.parse(entries[i].at);
    if (ms > 0) spans.push(ms);
  }
  if (!spans.length) return null;
  const sum = spans.reduce((a, b) => a + b, 0);
  return { count: spans.length, avg: sum / spans.length, min: Math.min(...spans), max: Math.max(...spans) };
}

// statsLine 把统计结果拼成一行概览。
function statsLine(entries, esc) {
  const current = entries[entries.length - 1];
  const parts = [];
  if (current) {
    parts.push(`当前 <b class="mono">${esc(current.ip)}</b>`);
    parts.push(`已用 <b>${fmtDuration(Date.now() - Date.parse(current.at))}</b>`);
  }
  parts.push(`共 <b>${entries.length}</b> 条记录`);
  const s = ipStats(entries);
  if (s) {
    parts.push(`平均 <b>${fmtDuration(s.avg)}</b> 变一次`);
    parts.push(`最短 <b>${fmtDuration(s.min)}</b>`);
    parts.push(`最长 <b>${fmtDuration(s.max)}</b>`);
  } else {
    parts.push('<span title="第一条只是开始记录的时间，不是真实分配时间；至少再变两次才能算出间隔">变更次数太少，暂时算不出间隔</span>');
  }
  // 每项包一层 span：概览条是 flex 布局，靠 gap 分隔，裸文本会挤在一起。
  return parts.map((x) => `<span>${x}</span>`).join('');
}

// historyRows 生成记录表格。showPrev 为 true 时多一列「原 IP」（服务器记录有这项）。
function historyRows(entries, esc, showPrev) {
  const rows = withDurations(entries).map((e) => `
    <div class="ip-row${e.current ? ' cur' : ''}">
      <span class="mono">${esc(fmtBJ(e.at))}</span>
      <span class="mono ip">${esc(e.ip)}</span>
      ${showPrev ? `<span class="mono prev">${e.previousIP ? esc(e.previousIP) : '—'}</span>` : ''}
      <span class="dur">${e.current ? `已用 ${fmtDuration(e.ms)}` : fmtDuration(e.ms)}</span>
    </div>`).join('');
  return `
    <div class="ip-row head${showPrev ? ' prev-col' : ''}">
      <span>生效时间（北京）</span><span>IP</span>${showPrev ? '<span>原 IP</span>' : ''}<span class="dur">持续</span>
    </div>${rows}`;
}

// renderIPHistoryHTML 生成「公网 IP」页的全部内容。
//
// 参数：
//   local  —— 本机记录（daemon 返回的 local 数组，从旧到新）
//   server —— 服务器记录视图 {entries, error}；还没查过时为 null
//   report —— 动态 IP 上报状态（顶部那个），用来提示「没启用上报」
export function renderIPHistoryHTML(local, server, report, esc) {
  const reportOff = !report?.enabled;
  const localCard = `
    <div class="tr-card">
      <div class="tr-head"><span>本机记录</span>
        <span class="grow"></span>
        <span class="tag muted">cnetwork 运行期间观察到的变更</span>
      </div>
      ${local.length ? `<div class="tr-summary ip-summary">${statsLine(local, esc)}</div>` : ''}
      <div class="tr-periods">
        ${local.length ? historyRows(local, esc, false)
          : `<div class="empty">${reportOff
            ? '未启用动态 IP 上报（程序旁没有 address-report.json），无法得知公网 IP。'
            : '还没有记录。上报成功后会记下当前 IP，之后每次变化追加一条。'}</div>`}
      </div>
    </div>`;

  let serverBody;
  if (!server) {
    serverBody = '<div class="empty">正在查询…</div>';
  } else if (server.error && !server.entries?.length) {
    serverBody = `<div class="card-err" style="margin:0">${esc(server.error)}</div>`;
  } else if (!server.entries?.length) {
    serverBody = '<div class="empty">服务器上还没有变更记录。</div>';
  } else {
    serverBody = (server.error ? `<div class="card-err">${esc(server.error)}</div>` : '') + historyRows(server.entries, esc, true);
  }
  const serverCard = `
    <div class="tr-card">
      <div class="tr-head"><span>服务器记录</span>
        <span class="grow"></span>
        <span class="tag muted">上报服务器收到新 IP 的时间，cnetwork 关闭期间的变化也在这里</span>
        <button class="btn tiny ghost" id="ipServerRefresh">刷新</button>
      </div>
      ${server?.entries?.length ? `<div class="tr-summary ip-summary">${statsLine(server.entries, esc)}</div>` : ''}
      <div class="tr-periods">${serverBody}</div>
    </div>`;

  return localCard + serverCard + `
    <div class="page-note">
      公网 IP 由运营商分配，多久变一次没有地方能查，这里从开始记录起累计统计。
      光猫 / 路由器重新拨号（断电、重启、运营商定期断线）通常会换 IP。
      服务器记录升级 cnet-addressd 后才有；第一条的时间是「开始记录」的时间，不一定是真实分配时间。
    </div>`;
}

// ── MTProto ─────────────────────────────────────────────

// maskSecret 遮住密钥中间部分，界面上显示用；复制按钮复制的是完整值。
// 这样截图发给别人看问题时不会把密钥一起泄露。
export function maskSecret(secret) {
  if (!secret || secret.length < 16) return secret || '';
  return `${secret.slice(0, 6)}…${secret.slice(-4)}`;
}

// maskLink 把链接里的 secret 参数遮住。
export function maskLink(link, secret) {
  if (!link || !secret) return link || '';
  return link.replace(secret, maskSecret(secret));
}

// mtprotoStateTag 返回状态标签。
function mtprotoStateTag(st) {
  if (st.running) return '<span class="tag ok">运行中</span>';
  if (st.enabled && st.error) return '<span class="tag danger">启动失败</span>';
  if (st.enabled) return '<span class="tag warn">未运行</span>';
  return '<span class="tag muted">已停用</span>';
}

// linkHostNote 说明链接里的服务器地址是从哪来的，以及有什么风险。
function linkHostNote(st, esc) {
  if (st.linkHostSource === 'publicHost') {
    return `<span class="tag ok">动态域名</span> 公网 IP 变化后链接仍然有效。`;
  }
  if (st.linkHostSource === 'reportIP') {
    return `<span class="tag warn">当前公网 IP</span> IP 一变链接就失效，建议在「修改设置」里填路由器上配的动态域名。`;
  }
  return `<span class="tag danger">没有地址</span> 既没填对外地址，也没有动态 IP 上报结果，无法生成链接。请在「修改设置」里填动态域名。`;
}

// renderMTProtoHTML 生成「MTProto」页的全部内容。
// 页面只显示状态，修改都通过按钮弹出的对话框进行：
// 页面每 5 秒自动刷新，直接放输入框会把正在输入的内容冲掉（对话框打开时刷新暂停）。
export function renderMTProtoHTML(st, esc, bytes) {
  const s = st.stats || {};
  const listen = st.port ? `${st.listen || '0.0.0.0'}:${st.port}` : '—';

  const statusCard = `
    <div class="tr-card">
      <div class="tr-head"><span>MTProto 入口</span>
        ${mtprotoStateTag(st)}
        <span class="grow"></span>
        <button class="btn tiny ghost" id="mtEdit">修改设置</button>
        <button class="btn tiny ${st.enabled ? 'ghost' : 'primary'}" id="mtToggle">${st.enabled ? '停用' : '启用'}</button>
      </div>
      <div class="tr-periods net-body">
        ${st.error ? `<div class="card-err" style="margin:0 0 6px">${esc(st.error)}</div>` : ''}
        <div class="net-row"><b>监听</b><span><code class="mono">${esc(listen)}</code>
          ${st.running ? ` · 启动于 ${esc(fmtBJ(st.startedAt))}（北京）` : ''}</span></div>
        <div class="net-row"><b>上游</b><span>${st.upstream
          ? `<code class="mono">${esc(st.upstream.replace(/\/\/[^@/]*@/, '//***@'))}</code>`
          : '无（直连，走系统默认路由）'}
          <button class="btn tiny ghost" id="mtTestUpstream" style="margin-left:6px">测试上游</button>
          <span id="mtTestResult" class="hint"></span></span></div>
        <div class="net-row"><b>伪装域名</b><span><code class="mono">${esc(st.domain || '—')}</code>
          <span class="hint">密钥不对的连接会被转给这个网站，探测者看到的是一个普通 HTTPS 站点</span></span></div>
      </div>
    </div>`;

  const linkCard = `
    <div class="tr-card">
      <div class="tr-head"><span>导入到 Telegram</span>
        <span class="grow"></span>
        <button class="btn tiny ghost" id="mtRotate"${st.secret ? '' : ' disabled'}>更换密钥</button>
      </div>
      <div class="tr-periods net-body">
        <div class="net-row"><b>服务器</b><span>${st.linkHost ? `<code class="mono">${esc(st.linkHost)}</code> ` : ''}${linkHostNote(st, esc)}</span></div>
        <div class="net-row"><b>端口</b><span><code class="mono">${esc(st.port || '—')}</code>
          <span class="hint">路由器上要把这个 TCP 端口映射到这台电脑</span></span></div>
        <div class="net-row"><b>密钥</b><span><code class="mono">${esc(maskSecret(st.secret) || '—')}</code>
          ${st.secret ? '<button class="btn tiny ghost" data-mtcopy="secret">复制密钥</button>' : ''}</span></div>
        <div class="net-row"><b>链接</b><span>${st.link
          ? `<code class="mono">${esc(maskLink(st.link, st.secret))}</code>
             <div style="margin-top:5px;display:flex;gap:6px;flex-wrap:wrap">
               <button class="btn tiny primary" data-mtcopy="link">复制 tg:// 链接</button>
               <button class="btn tiny ghost" data-mtcopy="web">复制 t.me 链接</button>
             </div>`
          : '—'}</span></div>
        <div class="hint" style="margin-top:4px">
          把链接发到手机（比如发给 Telegram 的「收藏夹 / Saved Messages」），在手机上点开即可添加代理。
          密钥就是唯一的凭据，不要发到公开的地方；泄露后点「更换密钥」，旧链接立即失效。
        </div>
      </div>
    </div>`;

  const clients = (s.clients || []).map((c) => `
    <div class="ip-row client">
      <span class="mono ip">${esc(c.ip)}</span>
      <span class="mono">${esc(fmtBJ(c.lastSeen))}</span>
      <span class="dur">${c.sessions} 次</span>
    </div>`).join('');
  const statsCard = `
    <div class="tr-card">
      <div class="tr-head"><span>使用情况</span>
        <span class="grow"></span>
        <span class="tag muted">本次 daemon 启动以来累计</span>
      </div>
      <div class="tr-summary ip-summary">
        <span title="当前打开的入站连接，含正在握手的">当前连接 <b>${s.active || 0}</b></span>
        <span title="成功连到 Telegram 服务器的次数；一台手机会同时开好几条连接">Telegram 会话 <b>${s.sessions || 0}</b></span>
        <span title="Telegram 发回手机的数据量">下行 <b>${bytes(s.bytesDown || 0)}</b></span>
        <span title="手机发往 Telegram 的数据量">上行 <b>${bytes(s.bytesUp || 0)}</b></span>
      </div>
      <div class="tr-periods net-body">
        <div class="net-row"><b>最近使用</b><span>${s.lastSessionAt && !isZeroTime(s.lastSessionAt) ? esc(fmtBJ(s.lastSessionAt)) + '（北京）' : '还没有成功的连接'}</span></div>
        <div class="net-row"><b>被拒连接</b><span>${s.fronted || 0} 次
          <span class="hint">密钥不对、手机时间偏差太大、或扫描器探测。自己的手机连不上时看这个数有没有涨</span></span></div>
        ${s.replayAttacks ? `<div class="net-row"><b>重放</b><span>${s.replayAttacks} 次 <span class="hint">有人截获并重发了握手包，已拒绝</span></span></div>` : ''}
        ${s.limited ? `<div class="net-row"><b>超并发</b><span>${s.limited} 次</span></div>` : ''}
        ${s.lastWarning ? `<div class="net-row"><b>最近警告</b><span class="mono" style="color:var(--warn)">${esc(fmtBJ(s.lastWarningAt))} ${esc(s.lastWarning)}</span></div>` : ''}
        <div class="tr-sub" style="padding-left:0">最近使用过的客户端 IP</div>
        ${clients
          ? `<div class="ip-row head client"><span>IP</span><span>最近使用（北京）</span><span class="dur">会话</span></div>${clients}`
          : '<div class="hint">暂无</div>'}
      </div>
    </div>`;

  return statusCard + linkCard + statsCard;
}

// mtprotoFormHTML 生成「修改设置」对话框的表单。
export function mtprotoFormHTML(st, esc) {
  return `
    <div class="field"><label>端口（TCP）</label>
      <input id="mtPort" class="mono" type="number" min="1" max="65535" value="${esc(st.port || 29992)}">
      <div class="hint">不能和通道端口相同。从外网连需要在路由器上映射同一个 TCP 端口到这台电脑。</div></div>
    <div class="field"><label>监听地址</label>
      <input id="mtListen" class="mono" value="${esc(st.listen || '0.0.0.0')}" placeholder="0.0.0.0">
      <div class="hint">0.0.0.0 表示所有网卡。MTProto 自带加密和密钥校验，可以直接对公网开放。</div></div>
    <div class="field"><label>上游代理</label>
      <input id="mtUpstream" class="mono" value="${esc(st.upstream || '')}" placeholder="socks5://127.0.0.1:7897">
      <div class="hint">通常填本机 Clash Verge 的端口（Clash 设置里的「端口设置」，默认 7897）。
        只支持 socks5://，有密码时写 socks5://用户名:密码@地址:端口。留空表示直连。
        Clash 里要有放行 Telegram IP 段的规则。</div></div>
    <div class="field"><label>对外地址（写进链接里的服务器地址）</label>
      <input id="mtPublicHost" class="mono" value="${esc(st.publicHost || '')}" placeholder="例如 home.example.com">
      <div class="hint">填路由器上配的动态域名（DDNS），公网 IP 变化后链接不用重新导入。
        留空则用动态 IP 上报的当前 IP。只写域名，不带 http:// 和端口。</div></div>`;
}

// mtprotoRotateHTML 生成「更换密钥」对话框的内容。
export function mtprotoRotateHTML(st, esc) {
  return `
    <div class="card-err" style="margin:0 0 10px">更换后旧链接立即失效，所有设备都要重新导入新链接。</div>
    <div class="field"><label>伪装域名</label>
      <input id="mtDomain" class="mono" value="${esc(st.domain || '')}" placeholder="www.microsoft.com">
      <div class="hint">一个真实存在、本身就是 HTTPS 的大网站。一般保持不变即可。</div></div>`;
}

// ── 访问白名单 ──────────────────────────────────────────

// accessSourceLabel 把动态名单条目的来源翻译成中文。
// 同一网段可能同时来自多处（如 "device,manual"），逐个翻译后用顿号连接。
function accessSourceLabel(source) {
  return (source || '').split(',').map((s) => (
    s === 'device' ? '设备上报' : s === 'manual' ? '服务器手动' : s
  )).join('、');
}

// renderAccessHTML 生成「访问白名单」页的全部内容。
//
// 参数 v 是 GET /v1/access 的返回：{enabled, dynamic, denyLAN, static, dynamicAvailable, status}。
// 和 MTProto 页一样，页面只显示状态，输入都放在按钮弹出的对话框里（页面每 5 秒刷新会冲掉输入框）。
export function renderAccessHTML(v, esc) {
  const st = v.status || {};
  const statics = v.static || [];
  const items = st.items || [];
  const rejected = st.recentRejected || [];

  // ── 卡片 1：总开关和状态 ──
  const stateTag = v.enabled
    ? '<span class="tag ok">已启用</span>'
    : '<span class="tag muted">未启用 · 所有来源都能连（仍需密码）</span>';
  let dynamicLine;
  if (!v.dynamicAvailable) {
    dynamicLine = `<span class="tag muted">不可用</span>
      <span class="hint">需要先在程序旁配置并启用 address-report.json（动态 IP 上报），白名单从同一个地址服务器订阅</span>`;
  } else if (!v.dynamic) {
    dynamicLine = '<span class="tag muted">未订阅</span> <span class="hint">只用本机固定条目和局域网</span>';
  } else if (!v.enabled) {
    dynamicLine = '<span class="tag muted">白名单未启用时不订阅</span>';
  } else if (st.connected) {
    dynamicLine = `<span class="tag ok">已连接</span> 名单版本 ${esc(st.version || 0)}，${esc(st.dynamicCount || 0)} 条`;
  } else {
    dynamicLine = `<span class="tag warn">未连接</span> 继续使用最后一份名单（${esc(st.dynamicCount || 0)} 条）`;
  }
  const statusCard = `
    <div class="tr-card">
      <div class="tr-head"><span>白名单</span>
        ${stateTag}
        <span class="grow"></span>
        <button class="btn tiny ${v.enabled ? 'ghost' : 'primary'}" id="acToggle">${v.enabled ? '关闭' : '启用'}</button>
      </div>
      <div class="tr-periods net-body">
        ${st.error ? `<div class="card-err" style="margin:0 0 6px">${esc(st.error)}</div>` : ''}
        <div class="net-row"><b>局域网</b><span>${v.denyLAN
          ? '<span class="tag warn">不放行</span> 连局域网里的设备也必须在名单里'
          : '<span class="tag ok">放行</span> 本机、192.168.x.x 等局域网地址默认可以连'}
          <button class="btn tiny ghost" id="acLanToggle" style="margin-left:6px">${v.denyLAN ? '改为放行' : '改为不放行'}</button></span></div>
        <div class="net-row"><b>动态名单</b><span>${dynamicLine}
          ${v.dynamicAvailable ? `<button class="btn tiny ghost" id="acDynToggle" style="margin-left:6px">${v.dynamic ? '停止订阅' : '订阅'}</button>` : ''}</span></div>
        <div class="net-row"><b>被拒连接</b><span>${esc(st.rejected || 0)} 次
          <span class="hint">本次 daemon 启动以来，因为来源不在名单里被直接关掉的连接</span></span></div>
        <div class="hint" style="margin-top:4px">
          白名单只在新连接进来时检查一次，改动立即生效，不用重启；已经连上的连接不会被断开。
        </div>
      </div>
    </div>`;

  // ── 卡片 2：本机固定条目 ──
  const staticRows = statics.map((e) => `
    <div class="ac-row">
      <span class="ip">${esc(e.cidr)}</span>
      <span>${e.note ? esc(e.note) : '<span class="hint">（无备注）</span>'}</span>
      <span><button class="btn tiny ghost" data-acremove="${esc(e.cidr)}">删除</button></span>
    </div>`).join('');
  const staticCard = `
    <div class="tr-card">
      <div class="tr-head"><span>本机固定条目</span>
        <span class="tag muted">${statics.length} 条 · 永久有效</span>
        <span class="grow"></span>
        <button class="btn tiny primary" id="acAdd">添加 IP</button>
      </div>
      <div class="tr-periods net-body">
        ${staticRows
          ? `<div class="ac-row head"><span>IP / 网段</span><span>备注</span><span></span></div>${staticRows}`
          : '<div class="hint">还没有。可以把固定不变的 IP（公司出口、云服务器）加在这里。</div>'}
        <div class="hint" style="margin-top:4px">
          只对这台 cnetwork 生效。会变的 IP（家里宽带、手机）请在使用端装上报程序，由地址服务器自动维护。
        </div>
      </div>
    </div>`;

  // ── 卡片 3：最近被拒绝的来源 ──
  const rejectRows = rejected.map((r) => `
    <div class="ac-row rej">
      <span class="ip">${esc(r.ip)}</span>
      <span class="mono">${esc(fmtBJ(r.last))}</span>
      <span class="hint">入口 ${esc(r.label)}</span>
      <span class="num">${esc(r.count)} 次</span>
      <span><button class="btn tiny ghost" data-acallow="${esc(r.ip)}">加入白名单</button></span>
    </div>`).join('');
  const rejectCard = `
    <div class="tr-card">
      <div class="tr-head"><span>最近被拒绝的来源</span>
        <span class="tag muted">最多 20 个 IP</span>
      </div>
      <div class="tr-periods net-body">
        ${rejectRows
          ? `<div class="ac-row rej head"><span>来源 IP</span><span>最近（北京）</span><span>入口</span><span class="num">次数</span><span></span></div>${rejectRows}`
          : '<div class="hint">暂无。自己的设备连不上时先看这里有没有它的 IP。</div>'}
        <div class="hint" style="margin-top:4px">
          陌生 IP 多半是扫描器，不用理会。确认是自己的设备再加入白名单。
        </div>
      </div>
    </div>`;

  // ── 卡片 4：地址服务器推送的动态名单（只读） ──
  const itemRows = items.map((it) => `
    <div class="ac-row">
      <span class="ip">${esc(it.cidr)}</span>
      <span>${esc(accessSourceLabel(it.source))}${it.name ? ` · ${esc(it.name)}` : ''}</span>
      <span></span>
    </div>`).join('');
  const dynCard = v.dynamic && v.dynamicAvailable ? `
    <div class="tr-card">
      <div class="tr-head"><span>地址服务器推送的名单</span>
        <span class="tag muted">只读 · ${items.length} 条</span>
      </div>
      <div class="tr-periods net-body">
        ${itemRows
          ? `<div class="ac-row head"><span>IP / 网段</span><span>来源</span><span></span></div>${itemRows}`
          : '<div class="hint">名单为空，或还没连上地址服务器。</div>'}
        <div class="hint" style="margin-top:4px">
          这部分在地址服务器上管理：sudo cnet-addressd -show 查看，-allow-add / -allow-remove 增删，
          -device-ip-remove 立即删掉某个设备的旧 IP。设备换 IP 后旧 IP 默认保留 12 小时。
        </div>
      </div>
    </div>` : '';

  return statusCard + staticCard + rejectCard + dynCard;
}

// accessAddFormHTML 生成「添加 IP」对话框的表单。prefill 是预填的地址（从被拒列表点进来时）。
export function accessAddFormHTML(prefill, esc) {
  return `
    <div class="field"><label>IP 或网段</label>
      <input id="acCidr" class="mono" value="${esc(prefill || '')}" placeholder="例如 203.0.113.7 或 198.51.100.0/24">
      <div class="hint">单个 IP 会存成 /32。网段 IPv4 至少 /8、IPv6 至少 /32（0.0.0.0/0 这种等于关掉白名单，不允许）。</div></div>
    <div class="field"><label>备注（可选）</label>
      <input id="acNote" value="" maxlength="64" placeholder="例如 公司出口、云服务器">
      <div class="hint">只用于显示，方便以后认出这条是什么。</div></div>`;
}

// accessEnableWarnHTML 生成「启用白名单」的确认内容：启用后外网只有名单里的来源能连。
// remoteCount 是此刻能放行外网来源的条目数（固定条目 + 动态名单）。
export function accessEnableWarnHTML(remoteCount, dynamic) {
  const warn = remoteCount === 0 && !dynamic
    ? '<div class="card-err" style="margin:0 0 10px">现在名单里没有任何外网 IP，也没订阅动态名单：启用后外网的设备全部连不上，只有本机和局域网能连。</div>'
    : '';
  return `${warn}
    <div class="hint" style="font-size:12px;line-height:1.7">
      启用后，所有通道入口和 MTProto 入口只接受名单里来源的新连接，其他连接直接关闭。<br>
      已经连上的连接不受影响。界面本身走本机，不会被挡在外面，随时可以回来关掉。
    </div>`;
}
