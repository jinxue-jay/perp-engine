// 永续合约看盘网页。数据只有一个来源：/api/stream（Server-Sent Events）。
//
// 服务端每走一步模拟（1 个模拟分钟）推一次完整的状态（sim.State 的 JSON），这里收到就整页重画。
// 不做增量更新，也就不用处理"漏了一条消息"：断线以后 EventSource 自己重连，服务端连上先推一次完整状态，页面自然就对了。
// 场景按钮：POST /api/scenario/{name}；暂停、继续、单步：POST /api/control/{op}。
//
// 服务端的数字全是整数（价格是 tick，金额是 1e-6 USDT，比率是 1e-8），只在显示的时候换算成小数。
'use strict';

const BOOK_ROWS = 7; // 盘口每边显示几档（和 style.css 里 .side 的高度对应：每行 20px）

const $ = (id) => document.getElementById(id);
let S = null; // 最新的状态
let shownSeq = 0; // 事件流已经画到第几条（Event.seq）
let filter = 'all'; // 事件流的筛选
let hoverX = null; // 鼠标在价格图上的横坐标

// ---------- 数字格式 ----------

const fmt = (n, d) => n.toLocaleString('en-US', { minimumFractionDigits: d, maximumFractionDigits: d });
const px = (p) => fmt(p / 10 ** S.price_decimals, S.price_decimals); // 价格：tick → USDT
const qty = (q) => fmt(q / 10 ** S.qty_decimals, S.qty_decimals); // 数量：步长 → BTC
const usd = (x) => fmt(x / 1e6, 2); // 金额：1e-6 USDT → USDT
const signedUsd = (x) => (x > 0 ? '+' : '') + usd(x);
const rate = (r, d = 4) => `${(r / 1e6).toFixed(d)}%`; // 比率：1e-8 → 百分数（0.01% 是 10,000）
const pad2 = (n) => String(n).padStart(2, '0');
const hhmm = (ms) => {
  const d = new Date(ms);
  return `${pad2(d.getUTCHours())}:${pad2(d.getUTCMinutes())}`;
};
const esc = (s) => String(s).replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);
const upDown = (x) => (x > 0 ? 'up' : x < 0 ? 'down' : '');

// ---------- 连接 ----------

function connect() {
  const es = new EventSource('/api/stream');
  es.onopen = () => setConn('ok', '实时');
  es.onmessage = (e) => {
    S = JSON.parse(e.data);
    render();
  };
  // EventSource 断线以后会按服务端给的 retry（1 秒）自己重连，这里只改一下状态显示
  es.onerror = () => setConn('wait', '断开了，自动重连中…');
}

function setConn(kind, text) {
  const el = $('conn');
  el.className = `conn ${kind}`;
  el.lastElementChild.textContent = text;
}

// ---------- 按钮 ----------

function initButtons() {
  for (const b of document.querySelectorAll('[data-op]')) {
    b.onclick = () => post(`/api/scenario/${b.dataset.op}`, b);
  }
  $('pause').onclick = () => post(`/api/control/${S && S.paused ? 'resume' : 'pause'}`, $('pause'));
  $('step').onclick = () => post('/api/control/step', $('step'));
  for (const b of document.querySelectorAll('[data-filter]')) {
    b.onclick = () => {
      filter = b.dataset.filter;
      for (const x of document.querySelectorAll('[data-filter]')) x.classList.toggle('on', x === b);
      if (S) renderEvents(true);
    };
  }
}

async function post(path, btn) {
  btn.classList.add('busy');
  try {
    const r = await fetch(path, { method: 'POST' });
    const body = await r.json().catch(() => ({}));
    if (!r.ok) toast(body.error || `HTTP ${r.status}`, true);
    else if (body.scenario) toast(`${body.scenario.title}：${body.scenario.what}`);
  } catch (e) {
    toast(`请求失败：${e.message}`, true);
  } finally {
    btn.classList.remove('busy');
  }
}

let toastTimer = 0;
function toast(text, isErr) {
  const el = $('toast');
  el.textContent = text;
  el.className = `toast${isErr ? ' err' : ''}`;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => (el.textContent = ''), 8000);
}

// ---------- 整页重画 ----------

function render() {
  renderHeader();
  renderBook();
  renderSources();
  renderEvents(false);
  renderCards();
  drawCharts();
}

function renderHeader() {
  const p = S.prices;
  $('symbol').textContent = S.symbol;
  $('mark').textContent = p.mark ? px(p.mark) : '—';
  $('index').textContent = p.index ? px(p.index) : '—';
  // 最新成交价离标记价格超过 1% 就上色：插针的时候一眼能看出来
  const last = $('last');
  const dev = p.last && p.mark ? (p.last - p.mark) / p.mark : 0;
  last.textContent = p.last ? px(p.last) : '还没有成交';
  last.className = Math.abs(dev) > 0.01 ? upDown(dev) : '';
  last.title = p.last ? `比标记价格 ${(dev * 100).toFixed(2)}%` : '';

  const f = S.funding;
  setRate($('estimate'), f.estimate, `这一期 ${f.samples} 个溢价采样，加权平均溢价 ${rate(f.avg_premium)}；最近一次采样 ${rate(f.premium)}`);
  setRate($('last-rate'), f.last ? f.last.rate : null, f.last
    ? `${hhmm(f.last.time)} 结算，按标记价格 ${px(f.last.mark)} 算名义价值：付款合计 ${usd(f.last.paid)}，收款合计 ${usd(f.last.received)}，差额进保险基金`
    : '还没有结算过');
  const mins = Math.max(0, Math.round((f.next - S.time) / 60000));
  $('countdown').textContent = `${pad2(Math.floor(mins / 60))}:${pad2(mins % 60)}（约 ${Math.ceil((mins * S.step_millis) / 1000)} 秒）`;
  $('clock').textContent = new Date(S.time).toISOString().slice(5, 16).replace('T', ' ');
  $('insurance').textContent = usd(S.insurance);
  $('oi').textContent = `${qty(S.recon.long)} / ${qty(S.recon.short)}`;

  const r = S.recon;
  const item = (ok, text) => `<span class="${ok ? 'ok' : 'bad'}">${text} ${ok ? '✓' : '✗'}</span>`;
  $('recon').innerHTML = [
    item(r.conserved, '资金守恒'),
    item(r.long === r.short, '多空持仓相等'),
    item(r.invariants && !S.halted, '不变量'),
  ].join(' ');
  $('recon').title =
    `钱包 + 逐仓保证金 + 保险基金 + 手续费 + 空仓成本 − 多仓成本 = ${usd(r.left)}\n` +
    `累计充值（含保险基金注资）− 累计提现 = ${usd(r.right)}\n` +
    `多仓合计 ${qty(r.long)} BTC，空仓合计 ${qty(r.short)} BTC\n每条命令之后都跑一次 CheckInvariants，对不上模拟就停下`;

  const halted = $('halted');
  halted.hidden = !S.halted;
  if (S.halted) halted.textContent = `模拟已停下：对账失败（正常情况下不会出现，说明有 bug）。点“重置”从头开始。\n${S.halted}`;

  $('pause').textContent = S.paused ? '继续' : '暂停';
  $('step').disabled = !S.paused || !!S.halted;
  $('scenario').textContent = S.scenario || '';
  $('speed').textContent = `${S.step_millis} 毫秒`;
  if ($('conn').classList.contains('ok') || $('conn').classList.contains('paused')) {
    setConn(S.paused ? 'paused' : 'ok', S.paused ? '已暂停' : '实时');
  }
  document.title = `${p.mark ? px(p.mark) : '—'} ${S.symbol} · 永续合约看盘`;
}

function setRate(el, r, title) {
  el.textContent = r === null ? '—' : rate(r);
  el.className = r === null ? '' : upDown(r);
  el.title = title || '';
}

// ---------- 盘口 ----------

function renderBook() {
  const asks = (S.book.asks || []).slice(0, BOOK_ROWS); // 最低的卖价在前
  const bids = (S.book.bids || []).slice(0, BOOK_ROWS); // 最高的买价在前
  const withTotal = (rows) => {
    let sum = 0;
    return rows.map((l) => ({ ...l, total: (sum += l.qty) }));
  };
  const a = withTotal(asks);
  const b = withTotal(bids);
  const max = Math.max(1, a.length ? a[a.length - 1].total : 0, b.length ? b[b.length - 1].total : 0);
  const row = (l, side) =>
    `<div class="row ${side}" style="--w:${((l.total / max) * 100).toFixed(1)}%">` +
    `<span class="px">${px(l.price)}</span><span>${qty(l.qty)}</span><span>${qty(l.total)}</span></div>`;
  // 卖盘从高到低往下排，最优卖价贴着中间
  $('asks').innerHTML = a.slice().reverse().map((l) => row(l, 'ask')).join('') || '<div class="empty">没有卖单</div>';
  $('bids').innerHTML = b.map((l) => row(l, 'bid')).join('') || '<div class="empty">没有买单</div>';
  const mark = S.prices.mark ? px(S.prices.mark) : '—';
  if (asks.length && bids.length) {
    const spread = asks[0].price - bids[0].price;
    const mid = (asks[0].price + bids[0].price) / 2;
    $('spread').innerHTML = `<b>${mark}</b><span>标记价格 · 价差 ${px(spread)}（${((spread / mid) * 100).toFixed(3)}%）</span>`;
  } else {
    $('spread').innerHTML = `<b>${mark}</b><span>标记价格 · 盘口缺了一边</span>`;
  }
  $('book-meta').textContent = `买 ${(S.book.bids || []).length} 档 · 卖 ${(S.book.asks || []).length} 档`;
}

// ---------- 价格怎么来的：现货来源 → 指数，P1、P2、P3 → 标记价格 ----------

function renderSources() {
  const rows = (S.sources || []).map((s) => {
    const note = s.kept ? `权重 ${s.weight}` : `${s.verdict} ${(s.deviation / 1e6).toFixed(2)}%`;
    return `<div class="src${s.kept ? '' : ' out'}" title="偏离中位数 ${(s.deviation / 1e6).toFixed(4)}%">` +
      `<span>${esc(s.name)}</span><span class="v">${px(s.price)}</span><span class="tag">${note}</span></div>`;
  });
  rows.push(`<div class="src result"><span>指数</span><span class="v">${S.prices.index ? px(S.prices.index) : '—'}</span><span class="tag">留下的按权重平均</span></div>`);
  $('sources').innerHTML = rows.join('');

  const p = S.prices;
  if (!p.mark) {
    $('mark-parts').innerHTML = '';
    return;
  }
  const part = (name, v, note, title) =>
    `<div class="src${v === p.mark ? ' chosen' : ''}" title="${title}"><span>${name}</span><span class="v">${px(v)}</span><span class="tag">${note}</span></div>`;
  $('mark-parts').innerHTML = [
    part('P1', p.p1, '指数 + 资金费', '指数 × (1 + 上一期资金费率 × 距离下次结算的时间 ÷ 8 小时)'),
    part('P2', p.p2, `指数 + 基差 ${px(p.basis)}`, `指数 + 最近 ${p.basis_samples} 个基差采样的平均（基差 = 盘口中间价 − 指数）`),
    part('P3', p.p3, '最新成交', '最新成交价：最灵敏，也最容易被插针'),
    `<div class="src result"><span>标记</span><span class="v">${px(p.mark)}</span><span class="tag">三个取中位数</span></div>`,
  ].join('');
}

// ---------- 事件流 ----------

const KIND_NAMES = { scenario: '场景', liquidation: '强平', bankruptcy: '穿仓', funding: '资金费', index: '指数', info: '动态', error: '对账失败' };
const FILTERS = { all: null, risk: ['liquidation', 'bankruptcy', 'error'], funding: ['funding'], scenario: ['scenario', 'index', 'error'] };
const TAG_CLASS = { ADL: 't-adl', 保险基金赔付: 't-pay', 救回来了: 't-ok' };

function renderEvents(force) {
  const evs = S.events || [];
  const newest = evs.length ? evs[evs.length - 1].seq : 0;
  if (!force && newest === shownSeq) return;
  const want = FILTERS[filter];
  const html = evs
    .filter((e) => !want || want.includes(e.kind))
    .reverse()
    .map((e) => {
      const fresh = shownSeq > 0 && e.seq > shownSeq ? ' fresh' : '';
      const tags = (e.tags || []).map((t) => `<span class="chip ${TAG_CLASS[t] || ''}">${esc(t)}</span>`).join('');
      const lines = (e.lines || []).map((l) => `<li>${esc(l)}</li>`).join('');
      return `<div class="ev ${e.kind}${fresh}"><div class="head"><span class="t">${hhmm(e.time)}</span>` +
        `<span class="chip k-${e.kind}">${KIND_NAMES[e.kind] || e.kind}</span>` +
        `<span class="text">${esc(e.text)}<span class="tags">${tags}</span></span></div>${lines ? `<ul>${lines}</ul>` : ''}</div>`;
    })
    .join('');
  // 用户往下翻着看旧事件时，新事件加在上面，不要把正在看的内容顶走
  const box = $('events');
  const top = box.scrollTop;
  const before = box.scrollHeight;
  box.innerHTML = html || '<div class="empty">还没有事件</div>';
  if (top > 0) box.scrollTop = top + (box.scrollHeight - before);
  shownSeq = newest;
}

// ---------- 交易员卡片 ----------

function renderCards() {
  $('cards').innerHTML = (S.traders || []).map(card).join('');
  $('others').innerHTML = (S.others || [])
    .map((o) => {
      const pos = o.size
        ? `<span class="${o.size > 0 ? 'up' : 'down'}">${o.size > 0 ? '多' : '空'} ${qty(Math.abs(o.size))} BTC</span>，未实现盈亏 <span class="${upDown(o.upnl)}">${signedUsd(o.upnl)}</span>`
        : '没有仓位';
      return `<span><b>${esc(o.name)}</b>（${esc(o.role)}）${pos} · 钱包 ${usd(o.wallet)}</span>`;
    })
    .join('');
}

function card(t) {
  const badges = (t.badges || []).map((b) => `<span class="badge ${b.kind}">${esc(b.text)}</span>`);
  if (t.wait_until) badges.push(`<span class="badge wait">歇着，${hhmm(t.wait_until)} 重新充值再进场</span>`);
  const hot = (t.badges || []).some((b) => b.kind === 'liq' || b.kind === 'bankrupt');
  const head =
    `<div class="top"><span class="name">${esc(t.name)}</span><span class="chip">${esc(t.mode)} ${t.leverage} 倍</span>` +
    `<span class="chip">${esc(t.style)}</span></div>`;
  const tail = `<div class="kv"><span>累计被强平 / 重新充值</span><span>${t.liquidations} / ${t.top_ups} 次</span></div>` +
    (badges.length ? `<div class="badges">${badges.join('')}</div>` : '');
  if (!t.size) {
    return `<div class="card${hot ? ' liq' : ''}">${head}<div class="flat">没有仓位 · 钱包 ${usd(t.wallet)} USDT</div>${tail}</div>`;
  }
  const long = t.size > 0;
  const ratio = t.margin_ratio / 1e8; // 1 就是 100%：到了就强平
  const w = Math.min(1, Math.max(0, ratio));
  const color = `hsl(${Math.round(140 - 140 * w)}, 72%, 46%)`; // 离强平越近越红
  const ratioText = ratio >= 1 ? '≥ 100%' : `${(ratio * 100).toFixed(1)}%`;
  const kv = (k, v, cls = '') => `<div class="kv"><span>${k}</span><span class="${cls}">${v}</span></div>`;
  const liq = t.liq_price ? `${px(t.liq_price)}（还差 ${(t.liq_distance / 1e6).toFixed(2)}%）` : '无（跌到 0 也不会强平）';
  const wallet = t.mode === '逐仓' ? `${usd(t.wallet)} + 逐仓保证金 ${usd(t.isolated_margin)}` : usd(t.wallet);
  return (
    `<div class="card${hot ? ' liq' : ''}">${head}` +
    `<div class="pos"><span class="${long ? 'up' : 'down'}">${long ? '多' : '空'}</span> ${qty(Math.abs(t.size))} BTC @ ${px(t.entry)}</div>` +
    kv('未实现盈亏', signedUsd(t.upnl), upDown(t.upnl)) +
    kv('权益 / 维持保证金', `${usd(t.equity)} / ${usd(t.maint_margin)}`) +
    `<div class="kv"><span>保证金率</span><span style="color:${color}">${ratioText}</span></div>` +
    `<div class="bar-wrap"><div class="bar-fill" style="width:${(w * 100).toFixed(1)}%;background:${color}"></div></div>` +
    kv('强平价格', liq) +
    kv('破产价格', px(t.bankruptcy_price)) +
    kv('钱包', wallet) +
    (t.take_profit ? kv('止盈单（只减仓）', `${t.take_profit.side} ${qty(t.take_profit.qty)} @ ${px(t.take_profit.price)}`) : '') +
    `${tail}</div>`
  );
}

// ---------- 图表（canvas 自己画，不用外部库）----------

let drawQueued = false;
function drawCharts() {
  if (drawQueued) return;
  drawQueued = true;
  requestAnimationFrame(() => {
    drawQueued = false;
    if (!S) return;
    drawPrice();
    drawInsurance();
  });
}

// prepare 让 canvas 的像素尺寸跟上容器（高分屏乘 devicePixelRatio），返回画笔和读 CSS 变量的函数。
function prepare(wrapId, canvasId) {
  const wrap = $(wrapId);
  const cv = $(canvasId);
  const W = wrap.clientWidth;
  const H = wrap.clientHeight;
  if (!W || !H) return null;
  const dpr = window.devicePixelRatio || 1;
  if (cv.width !== Math.round(W * dpr) || cv.height !== Math.round(H * dpr)) {
    cv.width = Math.round(W * dpr);
    cv.height = Math.round(H * dpr);
  }
  const g = cv.getContext('2d');
  g.setTransform(dpr, 0, 0, dpr, 0, 0);
  g.clearRect(0, 0, W, H);
  const css = getComputedStyle(document.documentElement);
  const color = (name) => css.getPropertyValue(name).trim();
  g.font = `11px ${color('--mono')}`;
  g.lineWidth = 1;
  return { g, W, H, color };
}

// timeAxis 返回横坐标的换算：最近的 History 覆盖的时间段，至少 1 小时。
function timeAxis(plotW) {
  const pts = S.history;
  const t0 = pts[0].t;
  const t1 = Math.max(pts[pts.length - 1].t, t0 + 60 * 60000);
  return { t0, t1, x: (t) => ((t - t0) / (t1 - t0)) * plotW };
}

function drawTimeLabels(g, color, ax, H) {
  const span = (ax.t1 - ax.t0) / 60000;
  const every = [15, 30, 60, 120, 180, 240].find((m) => span / m <= 7) || 360;
  g.fillStyle = color('--muted');
  g.textAlign = 'center';
  g.textBaseline = 'alphabetic';
  const unit = every * 60000;
  const plotW = ax.x(ax.t1);
  for (let t = Math.ceil(ax.t0 / unit) * unit; t <= ax.t1; t += unit) {
    const xx = ax.x(t);
    if (xx >= 18 && xx <= plotW - 18) g.fillText(hhmm(t), xx, H - 5); // 贴着两边的不画，免得被裁掉一半
  }
}

// drawScenarioLines 在场景注入、资金费结算的时刻画竖线。
function drawScenarioLines(g, color, ax, top, bottom, withLabels) {
  for (const m of S.markers || []) {
    if (m.kind !== 'scenario' && m.kind !== 'funding') continue;
    const xx = Math.round(ax.x(m.t)) + 0.5;
    g.save();
    g.strokeStyle = m.kind === 'scenario' ? color('--accent') : color('--funding');
    g.globalAlpha = m.kind === 'scenario' ? 0.9 : 0.45;
    g.setLineDash(m.kind === 'scenario' ? [5, 4] : [2, 4]);
    g.beginPath();
    g.moveTo(xx, top);
    g.lineTo(xx, bottom);
    g.stroke();
    g.restore();
    if (withLabels) {
      g.fillStyle = m.kind === 'scenario' ? color('--accent') : color('--funding');
      g.textAlign = 'left';
      g.textBaseline = 'top';
      g.fillText(m.label, xx + 3, m.kind === 'scenario' ? top + 2 : bottom - 14);
    }
  }
}

function drawPrice() {
  const c = prepare('price-wrap', 'price-chart');
  const pts = S.history || [];
  if (!c || !pts.length) return;
  const { g, W, H, color } = c;
  const axisW = 76;
  const top = 18;
  const bottom = H - 22;
  const plotW = W - axisW;
  const ax = timeAxis(plotW);

  // 纵轴范围：三条线和强平点都要装下
  let lo = Infinity;
  let hi = -Infinity;
  const take = (v) => {
    if (v > 0) {
      lo = Math.min(lo, v);
      hi = Math.max(hi, v);
    }
  };
  for (const p of pts) [p.index, p.mark, p.last].forEach(take);
  const liqs = (S.markers || []).filter((m) => m.kind === 'liq_long' || m.kind === 'liq_short');
  for (const m of liqs) take(m.price);
  const pad = Math.max((hi - lo) * 0.08, hi * 0.001);
  lo -= pad;
  hi += pad;
  const y = (v) => top + ((hi - v) / (hi - lo)) * (bottom - top);

  // 网格和价格刻度
  for (let i = 0; i <= 4; i++) {
    const v = lo + ((hi - lo) * i) / 4;
    const yy = Math.round(y(v)) + 0.5;
    g.strokeStyle = color('--line');
    g.beginPath();
    g.moveTo(0, yy);
    g.lineTo(plotW, yy);
    g.stroke();
    g.fillStyle = color('--muted');
    g.textAlign = 'left';
    g.textBaseline = 'middle';
    g.fillText(px(Math.round(v)), plotW + 6, yy);
  }
  drawTimeLabels(g, color, ax, H);
  drawScenarioLines(g, color, ax, top, bottom, true);

  // 三条线：指数、最新成交、标记价格（标记价格最粗，画在最上面）
  const line = (key, stroke, width, alpha) => {
    g.save();
    g.strokeStyle = stroke;
    g.lineWidth = width;
    g.globalAlpha = alpha;
    g.lineJoin = 'round';
    g.beginPath();
    let pen = false;
    for (const p of pts) {
      const v = p[key];
      if (!(v > 0)) {
        pen = false;
        continue;
      }
      const xx = ax.x(p.t);
      if (pen) g.lineTo(xx, y(v));
      else g.moveTo(xx, y(v));
      pen = true;
    }
    g.stroke();
    g.restore();
  };
  line('index', color('--index'), 1.5, 0.9);
  line('last', color('--last'), 1, 0.85);
  line('mark', color('--accent'), 2.2, 1);

  // 强平：在当时的标记价格上打点，红色是多仓被强平，绿色是空仓被强平
  for (const m of liqs) {
    g.beginPath();
    g.arc(ax.x(m.t), y(m.price), 4.5, 0, Math.PI * 2);
    g.fillStyle = m.kind === 'liq_long' ? color('--down') : color('--up');
    g.fill();
    g.lineWidth = 1.5;
    g.strokeStyle = color('--panel');
    g.stroke();
  }

  // 右边标出最新的标记价格
  const lastPt = pts[pts.length - 1];
  const ly = Math.round(y(lastPt.mark)) + 0.5;
  g.fillStyle = color('--accent');
  g.fillRect(plotW, ly - 9, axisW, 18);
  g.fillStyle = '#111';
  g.textAlign = 'left';
  g.textBaseline = 'middle';
  g.fillText(px(lastPt.mark), plotW + 6, ly);

  if (hoverX !== null && hoverX < plotW) drawHover(g, color, ax, pts, liqs, plotW, top, bottom);
}

// drawHover 画十字线和这一分钟的三个价格。
function drawHover(g, color, ax, pts, liqs, plotW, top, bottom) {
  let best = pts[0];
  for (const p of pts) if (Math.abs(ax.x(p.t) - hoverX) < Math.abs(ax.x(best.t) - hoverX)) best = p;
  const xx = Math.round(ax.x(best.t)) + 0.5;
  g.save();
  g.strokeStyle = color('--muted');
  g.setLineDash([3, 3]);
  g.beginPath();
  g.moveTo(xx, top);
  g.lineTo(xx, bottom);
  g.stroke();
  g.restore();
  const rows = [
    `${hhmm(best.t)} UTC`,
    `指数     ${px(best.index)}`,
    `标记     ${px(best.mark)}`,
    `最新成交 ${best.last ? px(best.last) : '—'}`,
  ];
  if (best.last && best.mark) rows.push(`成交价比标记 ${(((best.last - best.mark) / best.mark) * 100).toFixed(2)}%`);
  for (const m of liqs) if (m.t === best.t) rows.push(`强平 ${m.label}（${m.kind === 'liq_long' ? '多' : '空'}）`);
  const w = Math.max(...rows.map((r) => g.measureText(r).width)) + 16;
  const h = rows.length * 16 + 8;
  const bx = xx + 10 + w > plotW ? xx - 10 - w : xx + 10;
  g.fillStyle = color('--panel');
  g.strokeStyle = color('--line');
  g.globalAlpha = 0.95;
  g.fillRect(bx, top + 4, w, h);
  g.globalAlpha = 1;
  g.strokeRect(bx + 0.5, top + 4.5, w, h);
  g.fillStyle = color('--text');
  g.textAlign = 'left';
  g.textBaseline = 'top';
  rows.forEach((r, i) => g.fillText(r, bx + 8, top + 9 + i * 16));
}

function drawInsurance() {
  const c = prepare('insurance-wrap', 'insurance-chart');
  const pts = S.history || [];
  if (!c || !pts.length) return;
  const { g, W, H, color } = c;
  const axisW = 76;
  const top = 10;
  const bottom = H - 20;
  const plotW = W - axisW;
  const ax = timeAxis(plotW);
  const vals = pts.map((p) => p.insurance);
  let lo = Math.min(...vals);
  let hi = Math.max(...vals);
  const pad = Math.max((hi - lo) * 0.12, 50e6); // 至少留 50 USDT 的空
  lo = Math.max(0, lo - pad);
  hi += pad;
  const y = (v) => top + ((hi - v) / (hi - lo)) * (bottom - top);

  for (const v of [lo, (lo + hi) / 2, hi]) {
    const yy = Math.round(y(v)) + 0.5;
    g.strokeStyle = color('--line');
    g.beginPath();
    g.moveTo(0, yy);
    g.lineTo(plotW, yy);
    g.stroke();
    g.fillStyle = color('--muted');
    g.textAlign = 'left';
    g.textBaseline = 'middle';
    g.fillText(usd(v), plotW + 6, yy);
  }
  drawTimeLabels(g, color, ax, H);
  drawScenarioLines(g, color, ax, top, bottom, false);

  // 面积 + 折线
  g.beginPath();
  pts.forEach((p, i) => (i ? g.lineTo(ax.x(p.t), y(p.insurance)) : g.moveTo(ax.x(p.t), y(p.insurance))));
  g.strokeStyle = color('--insurance');
  g.lineWidth = 2;
  g.stroke();
  g.lineTo(ax.x(pts[pts.length - 1].t), bottom);
  g.lineTo(ax.x(pts[0].t), bottom);
  g.closePath();
  g.globalAlpha = 0.14;
  g.fillStyle = color('--insurance');
  g.fill();
  g.globalAlpha = 1;

  const first = pts[0].insurance;
  const now = pts[pts.length - 1].insurance;
  $('insurance-meta').textContent = `${hhmm(pts[0].t)} 起 ${usd(first)} → 现在 ${usd(now)}（${signedUsd(now - first)}）`;
}

// ---------- 启动 ----------

function init() {
  initButtons();
  const cv = $('price-chart');
  cv.addEventListener('mousemove', (e) => {
    hoverX = e.offsetX;
    drawCharts();
  });
  cv.addEventListener('mouseleave', () => {
    hoverX = null;
    drawCharts();
  });
  new ResizeObserver(drawCharts).observe($('price-wrap'));
  new ResizeObserver(drawCharts).observe($('insurance-wrap'));
  matchMedia('(prefers-color-scheme: light)').addEventListener('change', drawCharts);
  connect();
}

init();
