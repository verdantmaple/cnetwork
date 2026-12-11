// One lightweight local API request per second, only while the channel page is visible.
export function rates(previous, current, at) {
  const seconds = previous ? (at - previous.at) / 1000 : 0;
  if (!previous || previous.epoch !== current.epoch || seconds <= 0 || seconds > 10 ||
      current.stats.tx < previous.tx || current.stats.rx < previous.rx) return null;
  return { tx: (current.stats.tx - previous.tx) / seconds, rx: (current.stats.rx - previous.rx) / seconds };
}

export function connectionStatus(c) {
  if (c.error) return c.error;
  const transferred = c.tx > 0 || c.rx > 0;
  const ended = c.ended && !c.ended.startsWith('0001-');
  if (ended) return transferred ? '已结束 · 有传输' : c.connected ? '已结束 · 无数据' : '未建立';
  if (c.tx > 0 && c.rx > 0) return '双向有传输';
  if (c.tx > 0) return '已上传 · 等待回包';
  if (c.rx > 0) return '已收到数据';
  return c.connected ? '已建立 · 等待数据' : '正在建立';
}

export function createMonitor({ api, bytes, esc, visible }) {
  const pending = new Set(), toggleErrors = new Map();
  const expanded = new Set(), snapshots = new Map(), previous = new Map(), histories = new Map();
  let busy = false, error = '', sequence = 0;
  const speed = value => {
    let n = Number(value);
    if (!Number.isFinite(n) || n < 0) n = 0;
    const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
    let unit = 0;
    while (n >= 1024 && unit < units.length - 1) { n /= 1024; unit++; }
    return `${n.toFixed(2)} ${units[unit]}/s`;
  };
  function panel(id) {
    return `<section class="live-monitor" data-monitor="${esc(id)}">
      <div class="live-summary">实时监控正在连接…</div>
      <label class="live-switch"><input type="checkbox" data-monitor-switch="${esc(id)}" disabled> 连接明细 <span class="live-switch-note">正在读取设置…</span></label>
      <div class="live-switch-error" role="status"></div>
      <details class="live-details" data-monitor-details="${esc(id)}"${expanded.has(id) ? ' open' : ''}>
        <summary>连接记录 <span class="muted">来源 · 目标 · TCP / UDP</span></summary>
        <p class="live-hint">仅统计经过本通道的流量。来源为服务端看到的地址，NAT 后无法直接识别设备。UDP 每行代表一个关联，显示最近请求目标。保留最近 5 分钟内最多 128 条结束记录，最多展示 256 条活动记录；记录不写入磁盘。</p>
        <label class="live-filter-label">筛选来源或目标 <input class="live-filter" placeholder="例如目标域名关键字或客户端 IP" aria-label="筛选连接来源或目标"></label>
        <div class="live-rows">展开后加载连接记录…</div>
      </details></section>`;
  }
  const filters = new Map();
  function rows(box, state) {
    const id = box.dataset.monitor;
    if (!state.monitor.detailsEnabled) {
      box.querySelector('.live-rows').textContent = '连接明细已关闭，已有记录已清空。';
      return;
    }
    if (!expanded.has(id)) return;
    const q = (filters.get(id) || '').trim().toLowerCase();
    const list = (state.monitor.connections || []).filter(c => `${c.source} ${c.target} ${c.protocol}`.toLowerCase().includes(q));
    const rows = list.slice(0, 60).map(c => {
      const end = c.ended && !c.ended.startsWith('0001-') ? Date.parse(c.ended) : state.at;
      const seconds = Math.max(0, Math.floor((end - Date.parse(c.started)) / 1000));
      return `<tr><td><span class="tag mono">${esc(c.protocol)}</span><div class="live-state${c.error ? ' error' : ''}">${esc(connectionStatus(c))}</div></td>
        <td class="mono">${esc(c.source)}</td><td class="mono live-target">${esc(c.target)}</td>
        <td class="live-numbers">↑ ${bytes(c.tx)}<br>↓ ${bytes(c.rx)}</td><td class="live-numbers">${seconds}s</td></tr>`;
    }).join('');
    const priorScroll = box.querySelector('.live-table-wrap')?.scrollTop || 0;
    box.querySelector('.live-rows').innerHTML = list.length ? `<div class="live-table-wrap"><table class="live-table"><thead><tr><th>协议 / 状态</th><th>客户端来源</th><th>目标（UDP 为最近请求）</th><th>传输量</th><th>时长</th></tr></thead><tbody>${rows}</tbody></table></div><div class="live-hint">显示 ${Math.min(list.length,60)} / ${list.length} 条${state.monitor.omitted ? ` · 本次服务有 ${state.monitor.omitted} 条连接因记录上限未收录，汇总流量仍正常统计` : ''}</div>` : '<div class="live-hint">暂无匹配的连接。让使用端通过这个通道访问一下目标网站后再观察。</div>';
    const scrollBox = box.querySelector('.live-table-wrap');
    if (scrollBox) scrollBox.scrollTop = priorScroll;
  }
  function paint() {
    document.querySelectorAll('[data-monitor]').forEach(box => {
      const id = box.dataset.monitor, state = snapshots.get(id);
      const details = box.querySelector('details');
      const control = box.querySelector('[data-monitor-switch]');
      control.disabled = !state || !!error || pending.has(id);
      control.checked = !!state?.monitor.detailsEnabled;
      details.hidden = !state?.monitor.detailsEnabled;
      box.querySelector('.live-switch-note').textContent = state?.monitor.detailsEnabled
        ? '开启：记录新连接。关闭会清空记录，不影响转发。'
        : '已关闭 · 基础统计继续；开启后从新建连接开始记录。';
      box.querySelector('.live-switch-error').textContent = toggleErrors.get(id) || '';
      details.open = expanded.has(id);
      const input = box.querySelector('.live-filter');
      if (input !== document.activeElement) input.value = filters.get(id) || '';
      if (error) {
        box.querySelector('.live-summary').textContent = `实时监控不可用：${error}`;
        box.querySelector('.live-rows').textContent = '连接记录暂不可用，等待重新连接。';
        return;
      }
      if (!state) return;
      const stats = state.monitor.stats, r = state.rate;
      const history = histories.get(id) || [];
      const max = Math.max(1, ...history.flatMap(p => [p.tx, p.rx]));
      const points = key => history.map((p,i) => `${i*240/119},${30-p[key]*28/max}`).join(' ');
      box.querySelector('.live-summary').innerHTML = `<div class="live-rates"><span>实时上传 <b>${r ? speed(r.tx) : '—'}</b></span><span>实时下载 <b>${r ? speed(r.rx) : '—'}</b></span></div>
        <svg class="live-chart" viewBox="0 0 240 32" role="img" aria-label="最近两分钟上传下载速率，蓝色上传，绿色下载"><polyline points="${points('tx')}" fill="none" stroke="var(--info)" stroke-width="1.5"/><polyline points="${points('rx')}" fill="none" stroke="var(--ok)" stroke-width="1.5"/></svg>
        <div class="live-counts"><span title="包括 SOCKS5 UDP 的 TCP 控制连接">TCP 连接 <b>${stats.activeConns}</b></span><span>UDP 关联 <b>${stats.activeUdpAssocs}</b></span><span>累计 ↑${bytes(stats.tx)} ↓${bytes(stats.rx)}</span><span>${state.status === 'running' ? '每秒刷新' : '通道已停止'}</span></div>`;
      rows(box, state);
    });
  }
  async function refresh() {
    if (busy || pending.size || !visible()) return;
    busy = true;
    const requestSequence = sequence;
    try {
      const query = new URLSearchParams();
      expanded.forEach(id => { if (snapshots.get(id)?.monitor.detailsEnabled) query.append('details', id); });
      const data = await api('/v1/monitor?' + query.toString());
      if (requestSequence !== sequence) return;
      error = '';
      const at = Date.parse(data.at), live = new Set();
      for (const state of data.channels || []) {
        live.add(state.id);
        if (!state.monitor.detailsEnabled) { expanded.delete(state.id); state.monitor.connections = []; }
        const m = state.monitor, prev = previous.get(state.id), rate = rates(prev,m,at);
        if (!rate) histories.set(state.id, []);
        const history = histories.get(state.id) || [];
        if (rate) { history.push(rate); if(history.length>120) history.shift(); }
        histories.set(state.id,history);
        previous.set(state.id,{at,epoch:m.epoch,tx:m.stats.tx,rx:m.stats.rx});
        snapshots.set(state.id,{...state,at,rate});
      }
      for (const id of snapshots.keys()) if(!live.has(id)) { snapshots.delete(id); previous.delete(id); histories.delete(id); expanded.delete(id); filters.delete(id); }
      paint();
    } catch(e) { error=e.message; previous.clear(); paint(); }
    finally { busy=false; }
  }
  document.addEventListener('change', async e => {
    const id = e.target.dataset?.monitorSwitch;
    if (id === undefined || pending.has(id)) return;
    const enabled = e.target.checked;
    pending.add(id); sequence++; toggleErrors.delete(id); e.target.disabled = true;
    try {
      await api(`/v1/channels/${encodeURIComponent(id)}/monitor`, {
        method: 'PATCH', headers: {'Content-Type':'application/json'}, body: JSON.stringify({enabled}),
      });
      const state = snapshots.get(id);
      if (state) { state.monitor.detailsEnabled = enabled; state.monitor.connections = []; }
      if (!enabled) { expanded.delete(id); filters.delete(id); }
      else expanded.add(id);
    } catch (e) { toggleErrors.set(id, `设置未完成：${e.message}，将重新读取实际状态。`); }
    finally { pending.delete(id); sequence++; paint(); refresh(); }
  });
  document.addEventListener('toggle', e => {
    const id = e.target.dataset?.monitorDetails;
    if (id === undefined || !e.target.isConnected) return;
    if(e.target.open && snapshots.get(id)?.monitor.detailsEnabled) expanded.add(id); else expanded.delete(id);
    refresh();
  }, true);
  document.addEventListener('input', e => {
    if(!e.target.classList.contains('live-filter')) return;
    const box=e.target.closest('[data-monitor]');
    filters.set(box.dataset.monitor,e.target.value);
    const state=snapshots.get(box.dataset.monitor); if(state) rows(box,state);
  });
  document.addEventListener('visibilitychange', () => {
    sequence++; previous.clear();
    if(!document.hidden) refresh();
  });
  return { panel, paint, refresh };
}
