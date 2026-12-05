// lg.netkitty.dev — vanilla JS, no build step, no third-party code.
'use strict';

const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];
const el = (tag, attrs = {}, ...kids) => {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else e.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids) if (k !== null && k !== undefined) e.append(k);
  return e;
};
const SVG = 'http://www.w3.org/2000/svg';

const WINDOW_MIN = 30;           // sparkline window
const POLL_NODES = 4000;
const POLL_EVENTS = 20000;

const state = {
  nodes: [],
  sel: null,         // selected node id
  hist: [],          // metric samples of the selected node
  sev: '',
  es: null,          // running EventSource
  myip: null,
};

// ---------- formatting ----------
const KB = 1024, MB = KB * 1024, GB = MB * 1024, TB = GB * 1024;
function fmtBytes(b) {
  if (b == null) return '—';
  if (b >= TB) return (b / TB).toFixed(1) + ' ТБ';
  if (b >= GB) return (b / GB).toFixed(b >= 10 * GB ? 0 : 1) + ' ГБ';
  if (b >= MB) return (b / MB).toFixed(0) + ' МБ';
  return (b / KB).toFixed(0) + ' КБ';
}
function fmtRate(bps) { // bytes/s → bits/s
  if (bps == null) return '—';
  const b = bps * 8;
  if (b >= 1e9) return (b / 1e9).toFixed(2) + ' Гбит/с';
  if (b >= 1e6) return (b / 1e6).toFixed(1) + ' Мбит/с';
  if (b >= 1e3) return (b / 1e3).toFixed(0) + ' Кбит/с';
  return b.toFixed(0) + ' бит/с';
}
const pct = (v) => v == null ? '—' : v.toFixed(v < 10 ? 1 : 0) + '%';
function fmtUptime(s) {
  if (s == null) return '—';
  const d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  return d ? `${d} д ${h} ч` : h ? `${h} ч ${m} мин` : `${m} мин`;
}
const dtf = new Intl.DateTimeFormat('ru-RU', { day: '2-digit', month: '2-digit', year: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit' });
const fmtTime = (ms) => dtf.format(new Date(ms)).replace(',', '');
function ago(unix) {
  if (!unix) return 'никогда';
  const s = Math.max(0, Date.now() / 1000 - unix);
  if (s < 60) return 'только что';
  if (s < 3600) return Math.floor(s / 60) + ' мин назад';
  if (s < 86400) return Math.floor(s / 3600) + ' ч назад';
  return Math.floor(s / 86400) + ' д назад';
}
function plural(n, one, few, many) {
  const m10 = n % 10, m100 = n % 100;
  if (m10 === 1 && m100 !== 11) return one;
  if (m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14)) return few;
  return many;
}

const TYPES = {
  vm_pause: 'Пауза VM / миграция',
  clock_jump: 'Скачок часов',
  steal_high: 'Скачок Steal',
  steal_sustained: 'Оверселл (Steal)',
  iowait_spike: 'Скачок IOWait',
  hardware_change: 'Смена железа / CPU',
  node_fingerprint_change: 'Смена ноды (DMI/PCI/MAC)',
  unexpected_reboot: 'Перезагрузка',
  kernel_change: 'Смена ядра',
  network_change: 'Изменение сети',
  perf_drift: 'Дрейф производительности',
  baseline_created: 'Baseline',
  agent_start: 'Старт мониторинга',
  test_alert: 'Тест',
};
const SEV = { critical: 'CRITICAL', warn: 'WARN', info: 'INFO' };

// ---------- data ----------
async function getJSON(url) {
  const r = await fetch(url, { cache: 'no-store' });
  if (!r.ok) throw new Error(`HTTP ${r.status}`);
  return r.json();
}

function badgeFor(n) {
  const c = n.events.critical || 0, w = n.events.warn || 0;
  if (c + w === 0) return el('span', { class: 'badge clean', text: 'Чисто' });
  const total = c + w;
  return el('span', { class: 'badge ' + (c ? 'crit' : 'warn'), title: `за 30 дней: critical ${c}, warn ${w}`,
    text: `${total} ${plural(total, 'событие', 'события', 'событий')}` });
}

function renderNodes() {
  const box = $('#nodes');
  if (!state.nodes.length) {
    box.replaceChildren(el('p', { class: 'muted mono', text: 'Серверы ещё не добавлены.' }));
    return;
  }
  box.replaceChildren(...state.nodes.map((n) => {
    const b = el('button', { type: 'button', class: 'node', 'aria-pressed': String(n.id === state.sel), 'data-id': n.id },
      el('span', { class: 'n1' }, el('b', { text: n.name }), badgeFor(n)),
      el('span', { class: 'n2', text: [n.provider, n.location].filter(Boolean).join(' · ') || '—' }),
      el('span', { class: 'n3' },
        el('span', { class: 'st' + (n.online ? ' on' : ''), text: n.online ? 'Online' : 'Offline' }),
        el('span', { class: 'muted', text: n.metrics && n.metrics.cpu_steal != null ? 'steal ' + pct(n.metrics.cpu_steal) : (n.tariff || '') })));
    b.addEventListener('click', () => select(n.id));
    return b;
  }));
}

async function loadNodes() {
  try {
    const d = await getJSON('/api/nodes');
    state.nodes = d.nodes || [];
  } catch (e) {
    if (!state.nodes.length) $('#nodes').replaceChildren(el('p', { class: 'muted mono', text: 'Не удалось загрузить список серверов: ' + e.message }));
    return;
  }
  if (!state.sel || !state.nodes.some((n) => n.id === state.sel)) {
    const want = new URLSearchParams(location.search).get('node');
    const pick = state.nodes.find((n) => n.id === want) || state.nodes.find((n) => n.online) || state.nodes[0];
    if (pick) { select(pick.id, true); return; }
  }
  renderNodes();
  const n = cur();
  if (n) {
    // append the newest sample to the history
    const m = n.metrics;
    if (m && (!state.hist.length || m.ts > state.hist[state.hist.length - 1].ts)) state.hist.push(m);
    trimHist();
    renderState();
  }
}

const cur = () => state.nodes.find((n) => n.id === state.sel);

async function select(id, initial) {
  if (state.sel === id && !initial) return;
  state.sel = id;
  const u = new URL(location.href);
  u.searchParams.set('node', id);
  history.replaceState(null, '', u);
  $('#node-view').hidden = false;
  state.hist = [];
  renderNodes();
  renderState();
  resetTerm();
  loadEvents();
  try {
    const d = await getJSON(`/api/nodes/${encodeURIComponent(id)}/metrics?minutes=${WINDOW_MIN}`);
    if (state.sel !== id) return;
    state.hist = d.metrics || [];
    const m = cur() && cur().metrics;
    if (m && (!state.hist.length || m.ts > state.hist[state.hist.length - 1].ts)) state.hist.push(m);
    renderState();
  } catch { /* charts stay empty */ }
}

function trimHist() {
  const min = Date.now() / 1000 - WINDOW_MIN * 60;
  while (state.hist.length && state.hist[0].ts < min) state.hist.shift();
}

// ---------- state block ----------
function ipRow(label, ip) {
  if (!ip) return [el('dt', { text: label }), el('dd', { class: 'muted', text: 'нет' })];
  const id = 'ip-' + label.toLowerCase();
  return [el('dt', { text: label }),
    el('dd', { class: 'ip' }, el('code', { id, text: ip }),
      el('span', { class: 'copy' },
        el('button', { type: 'button', class: 'btn-sm', 'data-copy': id, 'aria-label': `Скопировать ${label} сервера`, text: 'copy' }),
        el('span', { class: 'tip', role: 'status' })))];
}

function renderState() {
  const n = cur();
  if (!n) return;
  const sp = n.specs || {};
  const m = n.metrics || {};
  $('#p-title').textContent = n.name;
  $('#p-sub').textContent = [n.provider, n.location, n.tariff].filter(Boolean).join(' · ');
  const rows = [
    ['CPU', sp.cpu_model || '—'],
    ['Ядра', sp.cpu_cores ? `${sp.cpu_cores} vCPU` + (sp.arch ? ` · ${sp.arch}` : '') : '—'],
    ['RAM', fmtBytes(sp.mem_total || m.mem_total)],
    ['Диск', fmtBytes(sp.disk_total || m.disk_total)],
    ['Виртуализация', sp.virt ? sp.virt.toUpperCase() : '—'],
    ['ОС', sp.os || '—'],
    ['Ядро', sp.kernel || '—'],
    ['Аптайм', fmtUptime(m.uptime)],
  ];
  const dl = $('#passport');
  const pubRows = [];
  if (n.public_url) {
    const hostLabel = n.public_url.replace(/^https?:\/\//, '');
    pubRows.push(
      el('dt', { text: 'Веб-тест' }),
      el('dd', { class: 'mono' },
        el('a', { href: n.public_url, target: '_blank', rel: 'noopener noreferrer', text: hostLabel + ' ↗' }))
    );
    const files = (n.test_files && n.test_files.length) ? n.test_files : ['10M', '100M', '1G'];
    const curlFile = files.includes('100M') ? '100M' : files[0];
    const curlCmd = `curl -o /dev/null ${n.public_url}/dl/${curlFile}`;
    pubRows.push(
      el('dt', { text: 'Загрузка' }),
      el('dd', { class: 'dl-dd' },
        ...files.map((sz) => el('a', { class: 'dl-pill', href: `${n.public_url}/dl/${encodeURIComponent(sz)}`, download: '', text: sz })),
        el('span', { class: 'copy' },
          el('button', { type: 'button', class: 'btn-sm', 'data-copy-text': curlCmd, 'aria-label': 'Скопировать curl для теста скорости', text: 'curl' }),
          el('span', { class: 'tip', role: 'status' })))
    );
  }
  dl.replaceChildren(...rows.flatMap(([k, v]) => [el('dt', { text: k }), el('dd', { text: v })]),
    ...ipRow('IPv4', n.ipv4), ...ipRow('IPv6', n.ipv6),
    ...pubRows,
    el('dt', { text: 'Агент' }), el('dd', { class: n.agent_connected ? '' : 'muted',
      text: n.agent_connected ? `lg-agent ${n.agent_version || ''}`.trim() + ' · в сети' : 'не подключён · ' + ago(n.last_seen) }),
    el('dt', { text: 'hostwatch' }), el('dd', { class: n.hostwatch ? '' : 'muted',
      text: n.hostwatch ? 'активен · ' + ago(n.hw_seen) : (n.hw_seen ? 'нет связи · ' + ago(n.hw_seen) : 'не подключён') }));

  $('#live-badge').classList.toggle('off', !n.online);
  $('#live-badge').textContent = n.online ? 'live' : 'offline';

  const set = (k, v) => { const e = $(`[data-v="${k}"]`); if (e) e.textContent = v; };
  set('cpu', pct(m.cpu_pct));
  set('cpu-sub', `user ${pct(m.cpu_user)} · sys ${pct(m.cpu_sys)} · iowait ${pct(m.cpu_iowait)}`);
  set('steal', pct(m.cpu_steal));
  const stealEl = $('[data-v="steal"]');
  stealEl.className = m.cpu_steal >= 15 ? 'bad' : m.cpu_steal >= 3 ? 'warn' : '';
  const memPct = m.mem_total ? m.mem_used / m.mem_total * 100 : null;
  set('ram', pct(memPct));
  set('ram-sub', m.mem_total ? `${fmtBytes(m.mem_used)} / ${fmtBytes(m.mem_total)} · кэш ${fmtBytes(m.mem_cached)}` : '—');
  set('swap', m.swap_total ? `${fmtBytes(m.swap_used)} / ${fmtBytes(m.swap_total)}` : 'нет');
  set('load', m.load1 != null ? m.load1.toFixed(2) : '—');
  set('load-sub', m.load1 != null ? `${m.load1.toFixed(2)} · ${m.load5.toFixed(2)} · ${m.load15.toFixed(2)}` + (sp.cpu_cores ? ` на ${sp.cpu_cores} vCPU` : '') : '—');
  set('disk', m.disk_total ? `${pct(m.disk_used / m.disk_total * 100)} · ${fmtBytes(m.disk_used)} / ${fmtBytes(m.disk_total)}` : '—');
  set('net', m.net_rx_bps != null ? fmtRate(m.net_rx_bps + m.net_tx_bps) : '—');
  set('net-sub', `RX ${fmtRate(m.net_rx_bps)} · TX ${fmtRate(m.net_tx_bps)}`);
  set('uptime', fmtUptime(m.uptime));

  const h = state.hist;
  spark('cpu', [{ k: 'cpu_pct', c: 'a', area: true }, { k: 'cpu_steal', c: 'bad', area: true }], 100);
  spark('ram', [{ k: (x) => x.mem_total ? x.mem_used / x.mem_total * 100 : null, c: 'a', area: true }], 100);
  spark('load', [{ k: 'load1', c: 'a', area: true }], Math.max(1, sp.cpu_cores || 1, ...h.map((x) => x.load1 || 0)));
  spark('net', [{ k: 'net_rx_bps', c: 'a' }, { k: 'net_tx_bps', c: 'b' }], Math.max(1, ...h.map((x) => Math.max(x.net_rx_bps || 0, x.net_tx_bps || 0))));

  const src = m.source === 'hostwatch' ? 'метрики от hostwatch' : m.source ? 'метрики от lg-agent' : 'метрик пока нет';
  $('#state-hint').textContent = `${src} · графики за ${WINDOW_MIN} мин · точек: ${h.length}` + (m.ts ? ` · обновлено ${new Date(m.ts * 1000).toLocaleTimeString('ru-RU')}` : '');

  // LG availability
  const lgOk = n.agent_connected;
  $$('#lg-tools input').forEach((i) => { if (i.value !== 'bgp') i.disabled = !lgOk; });
  if (!lgOk && $('#lg-tools input:checked').value !== 'bgp') $('#lg-tools input[value="bgp"]').checked = true;
}

// Draw series into a 300×60 SVG. Gaps > 30 s break the line.
function spark(name, series, max) {
  const svg = $(`svg[data-s="${name}"]`);
  const h = state.hist;
  const W = 300, H = 60, now = Date.now() / 1000, t0 = now - WINDOW_MIN * 60;
  const kids = [];
  for (const s of series) {
    const get = typeof s.k === 'function' ? s.k : (x) => x[s.k];
    let seg = [], prevT = null;
    const segs = [];
    for (const x of h) {
      const v = get(x);
      if (v == null || Number.isNaN(v)) continue;
      if (prevT !== null && x.ts - prevT > 30 && seg.length) { segs.push(seg); seg = []; }
      const px = (x.ts - t0) / (now - t0) * W;
      const py = H - 2 - Math.min(1, Math.max(0, v / max)) * (H - 4);
      seg.push([px.toFixed(1), py.toFixed(1)]);
      prevT = x.ts;
    }
    if (seg.length) segs.push(seg);
    for (const sg of segs) {
      if (sg.length === 1) sg.push([String(+sg[0][0] + 1), sg[0][1]]);
      const pts = sg.map((p) => p.join(',')).join(' ');
      if (s.area) {
        const a = document.createElementNS(SVG, 'polygon');
        a.setAttribute('points', `${sg[0][0]},${H} ${pts} ${sg[sg.length - 1][0]},${H}`);
        a.setAttribute('class', 'area ' + s.c);
        kids.push(a);
      }
      const pl = document.createElementNS(SVG, 'polyline');
      pl.setAttribute('points', pts);
      pl.setAttribute('class', s.c);
      kids.push(pl);
    }
  }
  svg.replaceChildren(...kids);
}

// ---------- copy ----------
const timers = new WeakMap();
let lastMessage = '';
function report(btn, ok) {
  const tip = btn.nextElementSibling;
  clearTimeout(timers.get(btn));
  btn.removeAttribute('data-copied'); btn.removeAttribute('data-failed');
  let msg = ok ? 'скопировано' : 'не удалось';
  if (msg === lastMessage) msg += ' ';
  lastMessage = msg;
  tip.textContent = '';
  btn.setAttribute(ok ? 'data-copied' : 'data-failed', '');
  requestAnimationFrame(() => { tip.textContent = msg; });
  timers.set(btn, setTimeout(() => {
    btn.removeAttribute('data-copied'); btn.removeAttribute('data-failed'); tip.textContent = '';
  }, 1800));
}
async function copyText(btn, text) {
  try {
    if (!text) throw new Error('empty');
    await navigator.clipboard.writeText(text);
    report(btn, true);
  } catch { report(btn, false); }
}
document.addEventListener('click', (e) => {
  const b = e.target.closest('button[data-copy], button[data-copy-text]');
  if (!b) return;
  if (b.dataset.copyText) { copyText(b, b.dataset.copyText); return; }
  const t = document.getElementById(b.dataset.copy);
  if (t) copyText(b, t.innerText.trim());
});
$('#term-copy').addEventListener('click', (e) => copyText(e.currentTarget, $('#term').innerText.trim()));

// ---------- looking glass ----------
const term = $('#term');
function resetTerm() {
  if (state.es) { state.es.close(); state.es = null; }
  term.replaceChildren(el('i', { text: 'Выберите инструмент и цель. Команда выполняется на выбранном VPS, вывод идёт построчно.' }));
  $('#term-title').textContent = 'готов';
  $('#lg-run').disabled = false;
}
function termLine(text, cls) {
  const stick = term.scrollTop + term.clientHeight >= term.scrollHeight - 8;
  const s = cls ? el('span', { class: cls, text }) : document.createTextNode(text);
  term.append(s, '\n');
  if (stick) term.scrollTop = term.scrollHeight;
}

async function myIP() {
  if (state.myip) return state.myip;
  const r = await fetch('/api/myip', { cache: 'no-store' });
  state.myip = (await r.text()).trim();
  return state.myip;
}

$('#lg-chips').addEventListener('click', async (e) => {
  const b = e.target.closest('button[data-t]');
  if (!b) return;
  let t = b.dataset.t;
  if (t === '@me') {
    try { t = await myIP(); } catch { return; }
  }
  $('#lg-target').value = t;
  if (b.dataset.tool) $(`#lg-tools input[value="${b.dataset.tool}"]`).checked = true;
  else if ($('#lg-tools input:checked').value === 'bgp' && cur() && cur().agent_connected) $('#lg-tools input[value="ping"]').checked = true;
  $('#lg-target').focus();
});

$('#lg-form').addEventListener('submit', (e) => {
  e.preventDefault();
  const n = cur();
  if (!n) return;
  const tool = $('#lg-tools input:checked').value;
  const target = $('#lg-target').value.trim();
  if (!target) return;
  if (state.es) state.es.close();
  const q = new URLSearchParams({ node: n.id, tool, target, family: $('#lg-family').value });
  term.replaceChildren();
  const where = tool === 'bgp' ? 'hub · RIPEstat' : `${n.name}${n.location ? ', ' + n.location : ''}`;
  $('#term-title').textContent = `${tool} ${target} · ${where}`;
  $('#lg-run').disabled = true;
  termLine(`# ${where}`, 'c');
  const t0 = performance.now();
  const es = new EventSource('/api/lg?' + q);
  state.es = es;
  es.addEventListener('line', (ev) => {
    const l = JSON.parse(ev.data).line;
    termLine(l, l.startsWith('$ ') ? 'cmd' : l.startsWith('#') ? 'c' : null);
  });
  es.addEventListener('done', (ev) => {
    const d = JSON.parse(ev.data);
    const secs = ((performance.now() - t0) / 1000).toFixed(1);
    if (d.error) termLine(`✗ ${d.error}`, 'e');
    else termLine(`# завершено за ${secs} с, код ${d.exit}`, d.exit === 0 ? 'ok' : 'c');
    es.close(); state.es = null;
    $('#lg-run').disabled = false;
  });
  es.onerror = () => {
    if (state.es !== es) return;
    termLine('✗ соединение прервано', 'e');
    es.close(); state.es = null;
    $('#lg-run').disabled = false;
  };
});

// ---------- hostwatch reports ----------
function fmtVal(v) {
  if (v == null) return '—';
  if (typeof v === 'object') return JSON.stringify(v);
  return String(v);
}

function detailsTable(det) {
  const rows = Object.entries(det || {});
  if (!rows.length) return null;
  const tbody = el('tbody');
  for (const [k, v] of rows) {
    if (v && typeof v === 'object' && !Array.isArray(v) && ('was' in v || 'now' in v)) {
      tbody.append(el('tr', {}, el('td', { text: k }), el('td', { class: 'was', text: fmtVal(v.was) }),
        el('td', { class: 'arrow', text: '→' }), el('td', { class: 'now', text: fmtVal(v.now) })));
    } else {
      tbody.append(el('tr', {}, el('td', { text: k }), el('td', { class: 'now', colspan: '3', text: fmtVal(v) })));
    }
  }
  return el('table', { class: 'diff' },
    el('thead', {}, el('tr', {}, el('th', { text: 'параметр' }), el('th', { text: 'было' }), el('th', { text: '' }), el('th', { text: 'стало' }))),
    tbody);
}

function renderEvents(evs) {
  const box = $('#events');
  const n = cur();
  const hw = $('#hw-status');
  hw.className = 'mono ' + (n && n.hostwatch ? 'on' : 'muted');
  hw.textContent = !n ? '' : n.hostwatch ? `● мониторинг активен · последний отчёт ${ago(n.hw_seen)}`
    : n.hw_seen ? `○ hostwatch не выходил на связь ${ago(n.hw_seen)}` : '○ hostwatch не подключён';
  if (!evs.length) {
    const msg = state.sev ? `Событий уровня ${SEV[state.sev]} нет.` : 'Подозрительной активности не зафиксировано';
    box.replaceChildren(el('div', { class: 'empty' },
      el('b', { text: msg }),
      document.createTextNode(n && n.hostwatch ? 'Мониторинг активен: паузы VM, steal, железо, DMI/PCI, ребуты, сеть и производительность под наблюдением.'
        : 'Как только hostwatch на сервере пришлёт отчёт, он появится здесь.')));
    return;
  }
  box.replaceChildren(...evs.map((e) => {
    const det = el('details', { class: 'ev' },
      el('summary', {},
        el('time', { datetime: new Date(e.ts).toISOString(), text: fmtTime(e.ts) }),
        el('span', { class: 'sev ' + e.severity, text: SEV[e.severity] || e.severity }),
        el('span', { class: 'ty', text: TYPES[e.type] || e.type, title: e.type }),
        el('span', { class: 'ti', text: e.title })));
    det.addEventListener('toggle', () => {
      if (!det.open || det.dataset.built) return;
      det.dataset.built = '1';
      const body = el('div', { class: 'ev-body' });
      const t = detailsTable(e.details);
      if (t) body.append(t);
      body.append(el('div', { class: 'mono muted', text: `type: ${e.type} · id: ${e.id}` + (e.host ? ` · host: ${e.host}` : '') + ` · получено ${fmtTime(e.received)}` }));
      if (e.raw && Object.keys(e.raw).length) body.append(el('pre', { class: 'raw', text: JSON.stringify(e.raw, null, 2) }));
      det.append(body);
    }, { once: false });
    return det;
  }));
}

async function loadEvents() {
  const id = state.sel;
  if (!id) return;
  try {
    const q = new URLSearchParams({ limit: '200' });
    if (state.sev) q.set('severity', state.sev);
    const d = await getJSON(`/api/nodes/${encodeURIComponent(id)}/events?${q}`);
    if (state.sel !== id) return;
    // keep open rows open across refreshes
    const open = new Set($$('#events details[open] time').map((t) => t.closest('details').dataset.key));
    renderEvents(d.events || []);
    $$('#events details').forEach((det, i) => {
      const e = d.events[i];
      det.dataset.key = e.id;
      if (open.has(e.id)) det.open = true;
    });
  } catch (e) {
    $('#events').replaceChildren(el('div', { class: 'empty', text: 'Не удалось загрузить события: ' + e.message }));
  }
}

$('#rep-filter').addEventListener('change', (e) => { state.sev = e.target.value; loadEvents(); });

// ---------- boot ----------
loadNodes();
setInterval(loadNodes, POLL_NODES);
setInterval(loadEvents, POLL_EVENTS);
