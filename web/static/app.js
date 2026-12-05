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
  tSeen: null,       // tested report id seen in /api/nodes for the selected node
  tPick: '',         // report id picked by the user ('' = newest)
  tTok: 0,           // request token for /tested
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
        el('span', { class: 'n3r' },
          el('span', { class: 'muted', text: n.metrics && n.metrics.cpu_steal != null ? 'steal ' + pct(n.metrics.cpu_steal) : (n.tariff || '') }),
          testedBadge(n))));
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
    // re-fetch tested results only when a new report arrived
    const tid = O(n.tested) ? S(n.tested.id) : '';
    if (tid !== state.tSeen) loadTested(state.tPick);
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
  state.tPick = '';
  $('#tested').replaceChildren(el('p', { class: 'muted mono', text: 'загрузка…' }));
  loadTested('');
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

// ---------- tested-cli reports ----------
// Reports are untrusted JSON: every field may be missing or of the wrong type,
// so everything goes through the N/S/A/O guards and textContent only.
const TESTED_CMD = 'curl -sL tested.netkitty.dev | sudo sh -s -- --json /var/lib/lg-agent/tested.json';
const isNum = (v) => typeof v === 'number' && Number.isFinite(v);
const N = (v) => isNum(v) ? v : 0;
const S = (v) => typeof v === 'string' ? v : isNum(v) ? String(v) : '';
const A = (v) => Array.isArray(v) ? v : [];
const O = (v) => v && typeof v === 'object' && !Array.isArray(v) ? v : null;
const AO = (v) => A(v).map(O).filter(Boolean);
const clamp01 = (x) => Math.max(0, Math.min(1, isNum(x) ? x : 0));
const logFrac = (v, lo, hi) => v > 0 ? clamp01((Math.log(v) - Math.log(lo)) / (Math.log(hi) - Math.log(lo))) : 0;
const linFrac = (v, lo, hi) => clamp01((N(v) - lo) / (hi - lo));
const levelOf = (f) => f >= 0.66 ? 2 : f >= 0.4 ? 1 : 0;
const levelOfGrade = (g) => g.startsWith('A') || g === 'B' ? 2 : g === 'C' ? 1 : 0;

// number formats as tested-cli prints them
const tf0 = (v) => isNum(v) ? Math.round(v).toString() : '—';
const tf1 = (v) => isNum(v) ? v.toFixed(1) : '—';
const tpct = (v, d = 1) => isNum(v) ? v.toFixed(d) + '%' : '—';
const kfmt = (v) => N(v) >= 1000 ? (v / 1000).toFixed(1) + 'k' : tf0(N(v));
const mbfmt = (v) => N(v) >= 1000 ? (v / 1000).toFixed(2) + ' GB/s' : tf0(N(v)) + ' MB/s';
const mbpsf = (v) => N(v) >= 1000 ? (v / 1000).toFixed(2) + ' Gbps' : tf0(N(v)) + ' Mbps';
const msf = (v) => !N(v) ? '—' : v < 10 ? v.toFixed(1) + ' ms' : Math.round(v) + ' ms';
const usf = (v) => !isNum(v) ? '—' : v >= 10000 ? (v / 1000).toFixed(1) + ' ms' : v >= 1000 ? (v / 1000).toFixed(2) + ' ms' : Math.round(v) + ' µs';
const gib = (b) => !isNum(b) ? '—' : b >= 2 ** 30 ? (b / 2 ** 30).toFixed(1) + ' GiB' : Math.floor(b / 2 ** 20) + ' MiB';
function tdur(sec) { // Go time.Duration.String() rounded to seconds
  if (!isNum(sec) || sec < 0) return '—';
  const s = Math.round(sec);
  if (s >= 86400) return `${Math.floor(s / 86400)}d ${Math.floor(s % 86400 / 3600)}h`;
  const h = Math.floor(s / 3600), m = Math.floor(s % 3600 / 60), x = s % 60;
  return h ? `${h}h${m}m${x}s` : m ? `${m}m${x}s` : `${x}s`;
}
const rdf = new Intl.DateTimeFormat('ru-RU', { day: '2-digit', month: '2-digit', hour: '2-digit', minute: '2-digit' });
const fmtRun = (unix) => isNum(unix) && unix > 0 ? rdf.format(new Date(unix * 1000)).replace(',', '') : '—';
function countsStr(m, sep) {
  const o = O(m);
  if (!o) return '';
  return Object.keys(o).sort((a, b) => N(o[b]) - N(o[a]) || (a < b ? -1 : 1)).map((k) => `${k}×${N(o[k])}`).join(sep);
}

function gcls(g) {
  g = S(g);
  return g.startsWith('A') ? 'g-a' : ({ B: 'g-b', C: 'g-c', D: 'g-d', F: 'g-f' })[g] || 'g-x';
}
const ICONS = [['✗', 'bad', 'плохо'], ['⚠', 'warn', 'внимание'], ['✓', 'ok', 'хорошо']];
const icon = (lv) => el('span', { class: 't-i c-' + ICONS[lv][1], role: 'img', 'aria-label': ICONS[lv][2], text: ICONS[lv][0] });
const span = (cls, text) => el('span', { class: cls, text });
const pill = (g, prefix) => el('span', { class: 't-pill ' + gcls(g), text: (prefix ? prefix + ' ' : '') + (S(g) || '?') });

// red → yellow → green ramp, as ui.Health / ui.Spark
const RGB = { red: [226, 120, 106], yellow: [227, 179, 95], green: [159, 207, 143] };
function ramp(t, ...stops) {
  t = clamp01(t);
  const seg = t * (stops.length - 1), i = Math.min(Math.floor(seg), stops.length - 2), f = seg - i;
  const c = stops[i].map((a, k) => Math.round(a + (stops[i + 1][k] - a) * f));
  return `rgb(${c.join(',')})`;
}

function testedBadge(n) {
  const t = O(n.tested);
  if (!t) return null;
  const g = S(t.grade) || '?';
  const tip = ['tested', S(t.mode) || '?', isNum(t.finished_at) && t.finished_at > 0 ? fmtTime(t.finished_at * 1000) : '',
    N(t.score) > 0 ? 'score ' + t.score.toFixed(2) : ''].filter(Boolean).join(' · ');
  return el('span', { class: 'tb ' + gcls(g), title: tip }, span('', 'tested'), el('b', { text: g }));
}

// ---- building blocks ----
function meter(frac) {
  frac = clamp01(frac);
  if (frac > 0 && frac < 0.05) frac = 0.05;
  const fill = el('i');
  fill.style.clipPath = `inset(0 ${(100 - frac * 100).toFixed(1)}% 0 0)`;
  return el('span', { class: 't-bar', 'aria-hidden': 'true' }, fill);
}
// rows: [label, frac, value, level, hint (string | Node | array)]
function metrics(rows) {
  const box = el('div', { class: 't-mt' });
  for (const r of rows) {
    if (!r) continue;
    box.append(span('t-ml', r[0]), meter(r[1]), el('b', { class: 't-mv', text: r[2] }), icon(r[3]),
      el('span', { class: 't-mh' }, ...[].concat(r[4] == null ? [] : r[4]).filter((x) => x != null && x !== '')));
  }
  return box;
}
// cells: string | Node | {t, c}
function tbl(headers, rows, right = [], label) {
  const R = new Set(right);
  const cell = (tag, c, i) => {
    const e = el(tag, { class: R.has(i) ? 'r' : null });
    if (c instanceof Node) e.append(c);
    else if (O(c)) { e.textContent = S(c.t); if (c.c) e.classList.add(...c.c.split(' ')); }
    else e.textContent = S(c);
    return e;
  };
  const head = el('tr', {}, ...headers.map((h, i) => { const th = cell('th', h, i); th.scope = 'col'; return th; }));
  const t = el('table', { class: 't-tbl' }, el('thead', {}, head),
    el('tbody', {}, ...rows.map((r) => el('tr', {}, ...r.map((c, i) => cell('td', c, i))))));
  return el('div', { class: 't-scroll', tabindex: '0', role: 'region', 'aria-label': label || 'таблица' }, t);
}
const sec = (text, ...kids) => el('div', { class: 't-grp' }, el('h4', { class: 't-sec', text }), ...kids.filter(Boolean));
const line = (...kids) => el('p', { class: 't-ln' }, ...kids.filter((k) => k != null && k !== ''));
function kv(pairs) {
  const rows = pairs.filter((p) => p && (p[1] instanceof Node || S(p[1]) !== ''));
  if (!rows.length) return null;
  return el('div', { class: 't-kv' }, ...rows.map(([k, v]) => el('div', {}, span('', k), v instanceof Node ? v : el('b', { text: S(v) }))));
}
function tbox(ic, name, sub, badge, ...body) {
  return el('section', { class: 't-box', 'aria-label': name },
    el('div', { class: 't-bh' }, span('t-c1', ''),
      el('h3', { class: 't-bt' }, el('span', { class: 't-ic', 'aria-hidden': 'true', text: ic }), ' ', el('b', { text: name }),
        sub ? span('t-sub', ' · ' + sub) : null),
      span('t-fill', ''), badge || null, span('t-c2', '')),
    el('div', { class: 't-bb' }, ...body.filter(Boolean)));
}
const badgeOf = (r, area) => AO(r.verdict).find((b) => b.area === area);
function reasons(b) {
  const rs = b ? A(b.reasons).map(S).filter(Boolean) : [];
  if (!rs.length) return null;
  return el('p', { class: 't-rs' }, icon(Math.min(1, levelOfGrade(S(b.grade)))), ' ', rs.join(' · '));
}
const areaPill = (r, area) => { const b = badgeOf(r, area); return b ? pill(b.grade) : null; };

// averages xs into n buckets (or takes the bucket max)
function resample(xs, n, useMax) {
  if (xs.length <= n) return xs;
  const out = [];
  for (let i = 0; i < n; i++) {
    const a = Math.floor(i * xs.length / n), b = Math.max(a + 1, Math.floor((i + 1) * xs.length / n));
    let s = 0, m = -Infinity;
    for (let j = a; j < b; j++) { s += xs[j]; m = Math.max(m, xs[j]); }
    out.push(useMax ? m : s / (b - a));
  }
  return out;
}
const BARS = '▁▂▃▄▅▆▇█';
function sparkIdx(xs, lowIsGood) {
  let lo = Math.min(...xs), hi = Math.max(...xs), span0 = hi - lo;
  if (lowIsGood) span0 = Math.max(span0, 0.3 * hi);
  return { lo, hi, idx: xs.map((v) => span0 > 0 ? Math.min(7, Math.floor((v - lo) / span0 * 7)) : 4) };
}
// unicode sparkline tinted yellow → green by health (ui.Spark)
function sparkU(xs, max, lowIsGood) {
  xs = A(xs).filter(isNum);
  if (!xs.length) return null;
  xs = resample(xs, max);
  const { lo, hi, idx } = sparkIdx(xs, lowIsGood);
  const flat = hi <= lo || (hi - lo) / Math.max(Math.abs(hi), 1e-9) < 0.05;
  const w = el('span', { class: 't-spark', 'aria-hidden': 'true' });
  for (const i of idx) {
    let t = flat ? (lowIsGood ? 0 : 1) : i / 7;
    if (lowIsGood) t = 1 - t;
    const c = el('span', { text: BARS[i] });
    c.style.color = ramp(t, RGB.yellow, RGB.green);
    w.append(c);
  }
  return w;
}
// unicode sparkline in the brand gradient (ui.SparkGradient)
function sparkBrand(xs, max) {
  xs = A(xs).filter(isNum);
  if (!xs.length) return null;
  return el('span', { class: 't-spark t-brand', 'aria-hidden': 'true', text: sparkIdx(resample(xs, max), false).idx.map((i) => BARS[i]).join('') });
}
// time chart: series = [{pts: [[t, v]], cls, area, lo, hi}]
function tChart(T, series, label) {
  const W = 600, H = 60;
  const svg = document.createElementNS(SVG, 'svg');
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
  svg.setAttribute('preserveAspectRatio', 'none');
  svg.setAttribute('class', 'spark t-chart');
  svg.setAttribute('role', 'img');
  svg.setAttribute('aria-label', label);
  for (const s of series) {
    let pts = s.pts.filter((p) => isNum(p[0]) && isNum(p[1]));
    if (!pts.length || !(T > 0)) continue;
    const n = Math.min(300, pts.length);
    const ts = resample(pts.map((p) => p[0]), n), vs = resample(pts.map((p) => p[1]), n, s.max);
    const lo = s.lo ?? 0, hi = s.hi > lo ? s.hi : lo + 1;
    const xy = ts.map((t, i) => [(t / T * W).toFixed(1), (H - 2 - clamp01((vs[i] - lo) / (hi - lo)) * (H - 4)).toFixed(1)]);
    const str = xy.map((p) => p.join(',')).join(' ');
    if (s.area) {
      const a = document.createElementNS(SVG, 'polygon');
      a.setAttribute('points', `${xy[0][0]},${H} ${str} ${xy[xy.length - 1][0]},${H}`);
      a.setAttribute('class', 'area ' + s.cls);
      svg.append(a);
    }
    if (s.noLine) continue;
    const pl = document.createElementNS(SVG, 'polyline');
    pl.setAttribute('points', str);
    pl.setAttribute('class', s.cls);
    svg.append(pl);
  }
  return svg;
}
const legend = (...items) => el('div', { class: 'g-legend' }, ...items.map(([cls, t]) => span(cls, t)));

// ---- sections ----
const BIG = {
  A: [' ███ ', '█   █', '█████', '█   █', '█   █'], B: ['████ ', '█   █', '████ ', '█   █', '████ '],
  C: [' ████', '█    ', '█    ', '█    ', ' ████'], D: ['████ ', '█   █', '█   █', '█   █', '████ '],
  F: ['█████', '█    ', '████ ', '█    ', '█    '], '+': ['   ', ' █ ', '███', ' █ ', '   '],
  '?': ['████ ', '    █', '  ██ ', '     ', '  █  '],
};
function bigGrade(g) {
  const w = el('div', { class: 't-big ' + gcls(g), role: 'img', 'aria-label': 'Итоговая оценка ' + g });
  for (const ch of g.slice(0, 3)) {
    const gl = BIG[ch] || BIG['?'];
    const L = el('span', { class: 't-bl' });
    L.style.gridTemplateColumns = `repeat(${gl[0].length},var(--px))`;
    gl.forEach((row, i) => { for (const c of row) L.append(el('i', { class: c === '█' ? 'r' + i : null })); });
    w.append(L);
  }
  return w;
}

function tVerdict(r) {
  const ov = O(r.overall) || {};
  const g = S(ov.grade) || '?';
  const areas = AO(r.verdict);
  const right = el('div', { class: 't-ovr' },
    el('p', { class: 't-verd ' + gcls(g), text: S(ov.verdict) || 'нет вердикта' }),
    areas.length ? el('p', { class: 't-achips' }, ...areas.flatMap((b, i) => [i ? span('c-dim', '  ·  ') : null,
      span('c-key', S(b.area) + ' '), el('b', { class: gcls(b.grade), text: S(b.grade) || '?' })]).filter(Boolean)) : null);
  const pros = A(ov.pros).map(S).filter(Boolean), cons = A(ov.cons).map(S).filter(Boolean);
  if (pros.length + cons.length) {
    right.append(el('ul', { class: 't-pc', 'aria-label': 'Плюсы и минусы' },
      ...pros.map((t) => el('li', { class: 'pro', text: t })), ...cons.map((t) => el('li', { class: 'con', text: t }))));
  } else right.append(line(span('c-dim', 'no notable findings')));
  const grid = el('div', { class: 't-areas' });
  for (const b of areas) {
    grid.append(span('c-key', S(b.area)), el('b', { class: gcls(b.grade), text: S(b.grade) || '?' }), span('t-sum', S(b.summary)));
    for (const x of A(b.reasons).map(S).filter(Boolean)) grid.append(span('t-rsn', '↳ ' + x));
  }
  if (S(ov.formula) || A(ov.reasons).length) {
    grid.append(span('c-key t-ovk', 'Overall'), el('b', { class: gcls(g) + ' t-ovk', text: g }), span('t-sum c-dim t-ovk', S(ov.formula)));
    for (const x of A(ov.reasons).map(S).filter(Boolean)) grid.append(span('t-rsn', '↳ ' + x));
  }
  const errs = A(r.errors).map(S).filter(Boolean);
  return tbox('★', 'Вердикт', '', pill(g, 'overall'),
    el('div', { class: 't-ov' }, bigGrade(g), right),
    grid.childElementCount ? grid : null,
    errs.length ? line(icon(1), ' ', span('c-warn', errs.join('; '))) : null);
}

function tSystem(r) {
  const s = O(r.system);
  if (!s) return null;
  const cores = N(s.cores), thr = N(s.threads);
  const freq = [N(s.base_mhz) ? `base ${tf0(s.base_mhz)} MHz` : '', N(s.max_mhz) ? `max ${tf0(s.max_mhz)} MHz` : '',
    N(s.cur_mhz) ? `сейчас ${tf0(s.cur_mhz)} MHz` : ''].filter(Boolean).join(' · ');
  const yn = (b) => b === true ? span('c-ok', '✓') : span('c-dim', '✗');
  const stack = el('b', {}, 'IPv4 ', yn(s.ipv4), '  IPv6 ', yn(s.ipv6));
  return tbox('▸', 'Система', S(s.hostname), null, kv([
    ['CPU', S(s.cpu_model)],
    ['Ядра', cores || thr ? `${cores} ${plural(cores, 'ядро', 'ядра', 'ядер')} / ${thr} ${plural(thr, 'поток', 'потока', 'потоков')}` +
      (N(s.sockets) > 1 ? ` · ${s.sockets} сокета` : '') : ''],
    ['Частота', freq],
    ['Флаги', A(s.cpu_flags).map(S).join(' ')],
    ['RAM', N(s.ram_bytes) ? gib(s.ram_bytes) + (N(s.ram_available_bytes) ? ` (${gib(s.ram_available_bytes)} свободно)` : '') : ''],
    ['Swap', isNum(s.swap_bytes) ? (s.swap_bytes ? gib(s.swap_bytes) : 'нет') : ''],
    ['Диск /', N(s.root_disk_bytes) ? gib(s.root_disk_bytes) + (N(s.root_disk_free_bytes) ? ` (${gib(s.root_disk_free_bytes)} свободно)` : '') : ''],
    ['Виртуализация', [S(s.virtualization), S(s.virtualization_detail)].filter(Boolean).join(' · ')],
    ['ОС', S(s.os)],
    ['Ядро', S(s.kernel) + (S(s.arch) ? ` (${S(s.arch)})` : '')],
    ['TCP CC', [S(s.tcp_congestion_control), S(s.default_qdisc)].filter(Boolean).join(' / ')],
    ['Сеть', stack],
    ['Аптайм', N(s.uptime_sec) ? fmtUptime(s.uptime_sec) : ''],
    ['Load', S(s.loadavg)],
  ]));
}

function tCPU(r) {
  const c = O(r.cpu);
  if (!c) return null;
  const th = N(c.threads), ss = N(c.score_single), sm = N(c.score_multi);
  const rows = [['Одно ядро', logFrac(ss, 250, 2500), `${tf0(ss)} pts`, levelOf(logFrac(ss, 250, 2500)), '1000 = один vCPU EPYC Milan']];
  if (th > 1) {
    const f = logFrac(sm / th, 250, 2500), sc = linFrac(c.scaling_pct, 40, 95);
    rows.push(['Все ядра', f, `${tf0(sm)} pts`, levelOf(f), `${th} ${plural(th, 'поток', 'потока', 'потоков')}`]);
    rows.push(['Масштаб', sc, `${tf0(N(c.scaling_pct))}%`, levelOf(sc), 'multi ÷ (single × потоки)']);
  }
  const avg = N(c.steal_avg_pct), peak = N(c.steal_max_pct);
  rows.push(['Steal', 1 - linFrac(avg, 0, 10), tpct(avg, 2), avg >= 3 || peak >= 10 ? 0 : avg >= 1 || peak >= 5 ? 1 : 2,
    `среднее · пик ${tpct(peak, 2)} · оверселл`]);
  const su = O(c.sustained);
  if (su) {
    const f = 1 - linFrac(su.drop_pct, 0, 25);
    rows.push(['Под нагрузкой', f, `−${tf1(N(su.drop_pct))}%`, levelOf(f), [`${tf0(N(su.seconds))}s `, sparkBrand(AO(su.samples).map((x) => x.rate), 22)]]);
  }
  const single = AO(c.single), multi = AO(c.multi);
  const trows = single.map((s, i) => {
    const m = multi[i];
    const row = [S(s.workload), `${tf0(s.rate)} ${S(s.unit)}`];
    if (m) row.push(`${tf0(m.rate)} ${S(m.unit)}`, N(s.rate) > 0 && th ? tpct(N(m.rate) / (s.rate * th) * 100) : '', tpct(m.steal_pct), tpct(m.cv_pct));
    return row;
  });
  const body = [metrics(rows)];
  if (trows.length) body.push(tbl(['kernel', '1 thread', `${th} threads`, 'scaling', 'steal', 'cv'], trows, [1, 2, 3, 4, 5], 'CPU бенчмарки'));
  body.push(line(span('c-key', 'score '), el('b', { text: `${tf0(ss)} single / ${tf0(sm)} multi` }), span('c-dim', ' (1000 = один vCPU EPYC Milan) · steal avg '),
    span(avg >= 3 ? 'c-bad' : avg >= 1 ? 'c-warn' : 'c-ok', tpct(avg, 2)), span('c-dim', ' · пик '), span(peak >= 10 ? 'c-bad' : peak >= 5 ? 'c-warn' : 'c-ok', tpct(peak, 2))));
  if (su) {
    body.push(sec(`устойчивость · ${tf0(N(su.seconds))} с все потоки` + (S(su.workload) ? ' · ' + S(su.workload) : ''),
      kv([['первые 10 с', `${tf0(su.first_rate)} ops/s`], ['последние 20 с', `${tf0(su.last_rate)} ops/s`],
        ['просадка', tpct(su.drop_pct)], ['вариация', tpct(su.cv_pct)],
        ['steal', `avg ${tpct(su.steal_avg_pct, 2)} · max ${tpct(su.steal_max_pct, 2)}`],
        ['частота', N(su.mhz_first) && N(su.mhz_last) ? `${tf0(su.mhz_first)} → ${tf0(su.mhz_last)} MHz` : ''],
        ['кривая', sparkBrand(AO(su.samples).map((x) => x.rate), 40) || '']])));
  }
  const cf = AO(c.core_freqs);
  const drop = N(c.freq_drop_pct), dropCls = drop >= 10 ? 'c-bad' : drop >= 3 ? 'c-warn' : 'c-ok';
  const dropLbl = drop >= 3 ? `−${drop.toFixed(1)}% drop` : 'stable';
  if (cf.length) {
    body.push(sec('частота, MHz (начало → конец нагрузки)',
      N(c.load_start_mhz) && N(c.load_end_mhz) ? line(span('c-dim', `avg ${tf0(c.load_start_mhz)} → ${tf0(c.load_end_mhz)} · `), span(dropCls, dropLbl)) : null,
      el('div', { class: 't-cores' }, ...cf.map((x) => {
        const d = N(x.start_mhz) && N(x.end_mhz) ? (x.start_mhz - x.end_mhz) / x.start_mhz * 100 : 0;
        return el('span', {}, span('c-key', `c${N(x.core)}: `), N(x.start_mhz) ? tf0(x.start_mhz) : '—', span('c-dim', ' → '),
          el('b', { class: d >= 10 ? 'c-bad' : d >= 3 ? 'c-warn' : '', text: N(x.end_mhz) ? tf0(x.end_mhz) : '—' }));
      }))));
  } else if (N(c.load_start_mhz) && N(c.load_end_mhz)) {
    body.push(line(span('c-dim', `частота ${tf0(c.load_start_mhz)} → ${tf0(c.load_end_mhz)} MHz (`), span(dropCls, dropLbl), span('c-dim', ')')));
  } else if (N(c.idle_mhz) && N(c.load_mhz)) {
    body.push(line(span('c-dim', `частота ${tf0(c.idle_mhz)} → ${tf0(c.load_mhz)} MHz под нагрузкой`)));
  }
  body.push(reasons(badgeOf(r, 'CPU')));
  return tbox('◆', 'CPU', 'оверселл и производительность', areaPill(r, 'CPU'), ...body);
}

function tDisk(r) {
  const d = O(r.disk);
  if (!d) return null;
  const ph = (k) => O(d[k]);
  const rows = [];
  const add = (label, p, iops, lo, hi) => {
    if (!p || S(p.error)) return;
    const v = iops ? N(p.iops) : N(p.mb_s);
    const f = logFrac(v, lo, hi);
    rows.push([label, f, iops ? kfmt(v) + ' IOPS' : mbfmt(v), levelOf(f), 'p99 ' + usf(p.lat_p99_us)]);
  };
  add('4K read QD16', ph('rand_read_4k_qd16'), true, 1000, 100000);
  add('4K write QD16', ph('rand_write_4k_qd16'), true, 500, 60000);
  add('4K read QD1', ph('rand_read_4k_qd1'), true, 500, 20000);
  add('Seq read', ph('seq_read_1m'), false, 80, 5000);
  add('Seq write', ph('seq_write_1m'), false, 50, 3000);
  const curve = A(d.seq_write_curve_mb_s).filter(isNum);
  if (curve.length > 1 && N(d.burst_mb_s) > 0) {
    const f = clamp01(N(d.sustained_mb_s) / d.burst_mb_s);
    rows.push(['Write curve', f, `${tf0(N(d.sustained_mb_s))} MB/s`, f < 0.5 ? 0 : f < 0.8 ? 1 : 2,
      [sparkBrand(curve, 24), ` burst ${tf0(d.burst_mb_s)} → sustained`]]);
  }
  const trows = [];
  for (const [name, k] of [['seq write 1M', 'seq_write_1m'], ['seq read 1M ×4', 'seq_read_1m'], ['4K rand read QD1', 'rand_read_4k_qd1'],
    ['4K rand read QD16', 'rand_read_4k_qd16'], ['4K rand write QD1', 'rand_write_4k_qd1'], ['4K rand write QD16', 'rand_write_4k_qd16']]) {
    const p = ph(k);
    if (!p) continue;
    const err = S(p.error);
    trows.push([err ? { t: `${name} (${err})`, c: 'c-bad' } : name, tf0(p.iops), tf1(p.mb_s), usf(p.lat_p50_us), usf(p.lat_p95_us), usf(p.lat_p99_us)]);
  }
  const body = [rows.length ? metrics(rows) : null,
    trows.length ? tbl(['test', 'IOPS', 'MB/s', 'p50', 'p95', 'p99'], trows, [1, 2, 3, 4, 5], 'Диск') : null];
  if (S(d.error)) body.push(line(icon(0), ' ', span('c-bad', 'error: ' + S(d.error))));
  for (const w of A(d.warnings).map(S).filter(Boolean)) body.push(line(icon(1), ' ', span('c-warn', w)));
  if (d.direct === false) body.push(line(span('c-dim', 'без O_DIRECT: page cache может завышать цифры')));
  body.push(reasons(badgeOf(r, 'Disk')));
  const sub = [S(d.dir), S(d.fs) || '?', S(d.cache_bypass), N(d.file_bytes) ? gib(d.file_bytes) + ' файл' : ''].filter(Boolean).join(' · ');
  return tbox('▤', 'Диск', sub, areaPill(r, 'Disk'), ...body);
}

function tNet(r) {
  const n = O(r.net);
  if (!n) return null;
  const dl = N(n.best_download_mbps), ul = N(n.best_upload_mbps), bloat = N(n.bufferbloat_ms), bg = S(n.bufferbloat_grade);
  const fd = logFrac(dl, 20, 2000), fu = logFrac(ul, 20, 2000), fb = 1 - linFrac(bloat, 0, 150);
  const body = [metrics([
    ['Download', fd, mbpsf(dl), levelOf(fd), 'лучшее зеркало'],
    ['Upload', fu, mbpsf(ul), levelOf(fu), ''],
    ['Bufferbloat', fb, `+${tf0(bloat)} ms`, bg ? levelOfGrade(bg) : levelOf(fb), `grade ${bg || '?'} · RTT под нагрузкой`],
  ])];
  const pings = AO(n.pings).slice().sort((a, b) => (N(a.recv) === 0) - (N(b.recv) === 0) || N(a.p50_ms) - N(b.p50_ms));
  if (pings.length) {
    body.push(sec('зеркала · TCP RTT', tbl(['', 'location', 'p50', 'min', 'jitter', 'loss', 'samples'], pings.map((p) => {
      const down = N(p.recv) === 0 && N(p.sent) > 0 || (N(p.recv) === 0 && S(p.error));
      const loss = N(p.loss_pct);
      return [el('span', { class: 't-cc', text: (S(p.cc).replace(/-/g, '') || '··').padEnd(2) }),
        el('span', {}, S(p.city), span('c-dim', ' ' + S(p.id))),
        down ? { t: (S(p.error).split(': ').pop() || 'down').slice(0, 24), c: 'c-bad' } : { t: msf(p.p50_ms), c: 't-v' },
        down ? '' : msf(p.min_ms), down ? '' : msf(p.jitter_ms),
        down ? { t: '100%', c: 'c-bad' } : { t: tpct(loss), c: loss >= 5 ? 'c-bad' : loss > 0 ? 'c-warn' : 'c-dim' },
        down ? '' : (sparkU(p.samples_ms, 12, true) || '')];
    }), [2, 3, 4, 5], 'Пинги до зеркал')));
  }
  const speeds = AO(n.speeds);
  if (speeds.length) {
    let streams = 0;
    const notes = [];
    body.push(sec('скорость и задержка под нагрузкой', tbl(['target', 'dir', 'Mbps', 'peak', 'idle', 'loaded', 'bloat', ''], speeds.map((s) => {
      streams = Math.max(streams, N(s.streams));
      const err = S(s.error), note = S(s.note), failed = err && !N(s.mbps);
      if (note) notes.push(`${S(s.id)}: ${note}`);
      return [el('span', {}, S(s.id), span('c-dim', ' ' + S(s.city))),
        { t: S(s.direction) === 'upload' ? '↑' : '↓', c: 'c-acc' },
        failed ? { t: 'err', c: 'c-bad' } : { t: tf0(s.mbps), c: 't-v' },
        failed ? '' : tf0(s.peak_mbps), msf(s.idle_rtt_ms), msf(s.loaded_rtt_p50_ms),
        failed ? '' : { t: `+${tf0(N(s.bloat_ms))} ms`, c: N(s.bloat_ms) >= 100 ? 'c-bad' : N(s.bloat_ms) >= 30 ? 'c-warn' : '' },
        failed ? { t: err, c: 'c-bad' } : note ? { t: '* ' + note, c: 'c-dim' } : ''];
    }), [2, 3, 4, 5, 6], 'Скорость')));
    body.push(line(span('c-dim', 'bufferbloat '), el('b', { class: gcls(bg), text: bg || '?' }),
      span('c-dim', ` (+${tf0(bloat)} ms под нагрузкой) · ${streams} ${plural(streams, 'поток', 'потока', 'потоков')} · TCP connect RTT`)));
  }
  body.push(reasons(badgeOf(r, 'Net')));
  return tbox('⇅', 'Сеть', 'зеркала и задержки', areaPill(r, 'Net'), ...body);
}

function tIP(r) {
  const ip = O(r.ip);
  if (!ip) return null;
  const b = badgeOf(r, 'IP');
  const geo = AO(ip.geo), svcs = AO(ip.services), bl = O(ip.dnsbl), dt = O(ip.dtih);
  const measured = geo.length || svcs.length || bl;
  const notes = A(ip.notes).map(S).filter(Boolean);
  const body = [];
  if (measured) {
    let score = N(ip.score);
    const m = /^(\d+)\/100/.exec(S(b && b.summary)); // tested recomputes the score into the badge
    if (m) score = +m[1];
    body.push(metrics([['Чистота', score / 100, `${score}/100`, b ? levelOfGrade(S(b.grade)) : levelOf(score / 100), notes[0] || '']]));
  }
  let flags = A(ip.flags).map(S).filter(Boolean).join(', ');
  if (ip.hosting === true) flags = (flags ? flags + ', ' : '') + 'hosting/datacenter';
  const cc = S(ip.country)
    ? el('b', {}, S(ip.country), ip.geo_mismatch === true ? span('c-warn', '  базы расходятся: ' + countsStr(ip.countries, ' ')) : null) : '';
  body.push(kv([['IPv4', S(ip.ipv4)], ['IPv6', S(ip.ipv6)], ['ASN', N(ip.asn) ? `AS${ip.asn} ${S(ip.org)}` : S(ip.org)],
    ['rDNS', S(ip.rdns)], ['Страна', cc], ['Флаги', measured ? flags || 'none' : flags]]));
  if (geo.length) {
    body.push(sec('базы геолокации', tbl(['source', 'country', 'city', 'asn', 'type'], geo.map((g) => {
      if (S(g.error)) return [S(g.source), '—', { t: S(g.error), c: 'c-dim' }, '', ''];
      const c = S(g.country);
      const type = [S(g.type), ...['hosting', 'proxy', 'vpn', 'tor', 'abuser'].filter((k) => g[k] === true && k !== S(g.type))].filter(Boolean).join(', ');
      return [S(g.source), { t: c, c: S(ip.country) && c && c !== S(ip.country) ? 'c-warn' : '' }, S(g.city), N(g.asn) ? `AS${g.asn}` : '', type];
    }), [], 'Базы геолокации')));
  }
  if (svcs.length) {
    const SC = { ok: 'c-ok', error: 'c-dim', captcha: 'c-warn' };
    const ok = svcs.filter((s) => s.status === 'ok').length;
    body.push(sec(`как сервисы видят этот IP · ${ok}/${svcs.length} ok`, tbl(['service', 'status', 'region', 'detail'], svcs.map((s) => {
      const reg = S(s.region);
      const regBad = reg && S(ip.country) && reg.length === 2 && reg.toUpperCase() !== S(ip.country).toUpperCase();
      return [S(s.name), { t: S(s.status) || '?', c: SC[S(s.status)] || 'c-bad' }, { t: reg, c: regBad ? 'c-warn' : 'c-dim' }, { t: S(s.detail), c: 'c-dim' }];
    }), [], 'Сервисы')));
  }
  if (bl) {
    const listed = AO(bl.listed), refused = A(bl.refused).map(S).filter(Boolean);
    body.push(sec(`DNSBL · проверено ${N(bl.checked)}, в списках ${listed.length}`,
      !listed.length ? line(icon(2), ' ', `чисто во всех ${N(bl.checked)} списках`) : null,
      ...listed.map((h) => line(icon(h.major === true ? 0 : 1), ' ', el('b', { text: S(h.zone) }), span('c-dim', ' → ' + S(h.answer)))),
      refused.length ? line(span('c-dim', 'отказ резолвера (не учитывается): ' + refused.join(', '))) : null,
      N(bl.errors) ? line(span('c-dim', `ошибок запросов: ${N(bl.errors)}`)) : null));
  }
  if (dt) {
    const L = [];
    if (S(dt.error)) L.push(line(span('c-dim', '· недоступно (' + S(dt.error) + ')')));
    else {
      if (dt.listed === true) {
        const det = [S(dt.match_network), A(dt.attack_types).map(S).join(', ')].filter(Boolean).join(' · ');
        L.push(line(icon(0), ' ', span('c-bad', 'IP в списке'), det ? span('c-dim', ` (${det})`) : null));
      } else L.push(line(icon(2), ' ', `IP чист (проверено ${N(dt.total_entries)} записей)`));
      if (S(dt.subnet24)) {
        const h = N(dt.subnet24_hits);
        L.push(h ? line(icon(h >= 3 ? 0 : 1), ' ', span('c-key', S(dt.subnet24) + ' '), el('b', { text: `${h} hits` }), span('c-dim', ` (${countsStr(dt.subnet24_types, ', ') || 'unknown'})`))
          : line(icon(2), ' ', span('c-key', S(dt.subnet24) + ' '), span('c-dim', 'clean (0 hits)')));
      }
      if (N(dt.asn) && N(dt.asn_prefixes)) {
        const h = N(dt.asn_hits);
        L.push(h ? line(icon(1), ' ', span('c-key', `AS${dt.asn} `), el('b', { text: `${h} hits` }), span('c-dim', ` в ${dt.asn_prefixes} префиксах (${countsStr(dt.asn_types, ', ') || 'unknown'})`))
          : line(icon(2), ' ', span('c-key', `AS${dt.asn} `), span('c-dim', `чисто в ${dt.asn_prefixes} префиксах`)));
      }
    }
    body.push(sec('Kinetio DTIH · dtih.kinetio.cc', ...L));
  }
  const restNotes = measured ? notes.slice(1) : notes;
  for (const x of restNotes) body.push(line(icon(1), ' ', span('c-dim', x)));
  if (measured) body.push(reasons(b));
  return tbox('◎', 'IP', 'репутация' + (S(ip.country) ? ' · ' + S(ip.country) : ''), areaPill(r, 'IP'), ...body);
}

function tDPI(r) {
  const d = O(O(r.ip) && r.ip.dpi);
  if (!d) return null;
  const total = N(d.total), blocked = N(d.blocked);
  const f = total > 0 ? 1 - blocked / total : 1;
  const SC = { ok: 'c-ok', error: 'c-dim', throttled: 'c-warn' };
  const IC = { ok: icon(2), error: span('c-dim', '·') };
  const probes = AO(d.probes);
  const badge = blocked > 0 ? el('span', { class: 't-pill g-f', text: S(d.verdict) || 'blocked' }) : el('span', { class: 't-pill g-a', text: 'clean' });
  return tbox('⊘', 'DPI / цензура', S(d.reason), badge,
    metrics([['Доступность', f, `${total - blocked}/${total}`, levelOf(f), 'verdict: ' + (S(d.verdict) || '?')]]),
    probes.length ? tbl(['', 'probe', 'kind', 'status', 'detail'], probes.map((p) => {
      const st = S(p.status);
      return [st in IC ? IC[st].cloneNode(true) : icon(st === 'throttled' ? 1 : 0), el('span', {}, S(p.name), span('c-dim', S(p.target) ? ' ' + S(p.target) : '')),
        { t: S(p.kind), c: 'c-key' }, { t: st || '?', c: SC[st] || 'c-bad' }, { t: S(p.detail), c: 'c-dim' }];
    }), [], 'DPI пробы') : null);
}

function tLong(r) {
  const l = O(r.long);
  if (!l) return null;
  const cpuS = AO(l.cpu_samples), cv = N(l.cpu_cv_pct), smax = N(l.steal_max_pct);
  const fc = 1 - linFrac(cv, 0, 15), fs = 1 - linFrac(smax, 0, 10);
  const T = N(l.seconds) || Math.max(1, ...cpuS.map((x) => N(x.t_sec)));
  const body = [metrics([
    ['Стабильность CPU', fc, `cv ${tf1(cv)}%`, levelOf(fc), sparkBrand(cpuS.map((x) => x.ops_s), 24)],
    ['Steal max', fs, tpct(smax, 2), levelOf(fs), `avg ${tpct(N(l.steal_avg_pct), 2)} · ${cpuS.length} замеров`],
  ]), line(span('c-key', 'cpu 1 поток '), span('c-dim', 'медиана '), el('b', { text: `${tf0(N(l.cpu_ops_median))} ops/s` }),
    span('c-dim', ` (мин ${tf0(N(l.cpu_ops_min))}, cv ${tf1(cv)}%) · steal avg ${tpct(N(l.steal_avg_pct), 2)} max ${tpct(smax, 2)}`))];
  if (cpuS.length > 1) {
    const ops = cpuS.map((x) => [N(x.t_sec), x.ops_s]).filter((p) => isNum(p[1]));
    const vs = ops.map((p) => p[1]);
    const lo = Math.min(...vs), hi = Math.max(...vs), pad = Math.max(1, (hi - lo) * 0.1);
    const st = cpuS.map((x) => [N(x.t_sec), x.steal_pct]).filter((p) => isNum(p[1]));
    body.push(el('div', { class: 't-chartw' },
      tChart(T, [{ pts: st, cls: 'bad', area: true, lo: 0, hi: Math.max(10, ...st.map((p) => p[1])) },
        { pts: ops, cls: 'a', lo: lo - pad, hi: hi + pad }], 'CPU ops/s и steal во времени'),
      legend(['lg-a', `ops/s ${tf0(lo)}–${tf0(hi)}`], ['lg-bad', 'steal %'], ['', tdur(T)])));
  }
  const targets = AO(l.targets), pmap = O(l.ping_samples) || {};
  const rttOf = (id) => AO(pmap[id]).map((p) => p.rtt_ms).filter((v) => isNum(v) && v >= 0);
  if (targets.length) {
    body.push(sec('smokeping', tbl(['target', 'p50', 'p95', 'p99', 'max', 'jitter', 'loss', 'spikes', ''], targets.map((x) => {
      const loss = N(x.loss_pct);
      return [el('span', {}, S(x.id), span('c-dim', ' ' + S(x.city))), { t: msf(x.p50_ms), c: 't-v' }, msf(x.p95_ms), msf(x.p99_ms), msf(x.max_ms), msf(x.jitter_ms),
        { t: tpct(loss, 2), c: loss >= 1 ? 'c-bad' : loss > 0 ? 'c-warn' : 'c-dim' }, tf0(N(x.spikes)), sparkU(rttOf(S(x.id)), 16, true) || ''];
    }), [1, 2, 3, 4, 5, 6, 7], 'Пинги длительного прогона')));
    // RTT over time: one small chart per target, each on its own scale (min … p99 of the samples), spikes clipped
    const charts = targets.slice(0, 4).map((x) => {
      const pts = AO(pmap[S(x.id)]).filter((p) => isNum(p.rtt_ms) && p.rtt_ms >= 0).map((p) => [N(p.t_sec), p.rtt_ms]);
      if (pts.length < 2) return null;
      const sorted = pts.map((p) => p[1]).sort((a, b) => a - b);
      const lo = sorted[0], hi = Math.max(lo + 0.5, sorted[Math.floor((sorted.length - 1) * 0.99)] * 1.1);
      return el('div', { class: 't-chartw' }, tChart(T, [{ pts, cls: 'b', area: true, noLine: true, max: true, lo, hi }, { pts, cls: 'b', lo, hi }], `RTT до ${S(x.id)} во времени`),
        legend(['lg-b', S(x.id)], ['', `${lo.toFixed(1)}–${tf0(hi)} ms · заливка = максимум`]));
    }).filter(Boolean);
    if (charts.length) body.push(el('div', { class: 't-charts' }, ...charts));
  }
  const iv = AO(l.intervals);
  if (iv.length) {
    const ids = targets.map((x) => S(x.id));
    body.push(sec('интервалы', tbl(['interval', 'cpu avg', 'cpu min', 'steal max', ...ids.map((x) => x + ' p50/p95/loss')], iv.map((x) => {
      const sm = N(x.steal_max_pct);
      return [`${tdur(N(x.from_sec))}–${tdur(N(x.to_sec))}`, tf0(N(x.cpu_ops_avg)), tf0(N(x.cpu_ops_min)),
        { t: tpct(sm), c: sm >= 5 ? 'c-bad' : sm >= 2 ? 'c-warn' : '' },
        ...AO(x.targets).slice(0, ids.length).map((t) => ({ t: `${tf0(N(t.p50_ms))}/${tf0(N(t.p95_ms))}/${tpct(N(t.loss_pct))}`, c: N(t.loss_pct) >= 1 ? 'c-warn' : '' }))];
    }), [1, 2, 3, ...ids.map((_, i) => 4 + i)], 'Интервалы')));
  }
  const evs = AO(l.events);
  if (evs.length) {
    const shown = evs.slice(0, 30);
    body.push(sec(`события · ${evs.length}`, tbl(['at', 'kind', 'target', 'detail'],
      shown.map((e) => [tdur(N(e.t_sec)), { t: S(e.kind), c: 'c-warn' }, S(e.target), { t: S(e.detail), c: 'c-dim' }]), [], 'События'),
    evs.length > shown.length ? line(span('c-dim', `… ещё ${evs.length - shown.length} в JSON`)) : null));
  }
  body.push(reasons(badgeOf(r, 'Long')));
  return tbox('◷', 'Длительный прогон', tdur(N(l.seconds)), areaPill(r, 'Long'), ...body);
}

function renderTestedReport(r) {
  const out = [];
  for (const f of [tVerdict, tSystem, tCPU, tDisk, tNet, tIP, tDPI, tLong]) {
    try { const n = f(r); if (n) out.push(n); } catch (e) { console.warn('tested: section failed', f.name, e); }
  }
  return out;
}

function testedHint() {
  return el('p', { class: 't-hint' },
    span('', 'Тестов ещё не было. Запуск на сервере:'),
    el('code', { text: TESTED_CMD }),
    el('span', { class: 'copy' },
      el('button', { type: 'button', class: 'btn-sm', 'data-copy-text': TESTED_CMD, 'aria-label': 'Скопировать команду запуска tested', text: 'copy' }),
      el('span', { class: 'tip', role: 'status' })),
    span('muted', 'lg-agent загрузит отчёт сам.'));
}

function renderTested(d) {
  const box = $('#tested');
  const reps = AO(d && d.reports);
  const r = O(d && d.latest);
  if (!reps.length && !r) { box.replaceChildren(testedHint()); return; }
  const selId = S(d.id) || (reps[0] ? S(reps[0].id) : '');
  const meta = reps.find((x) => S(x.id) === selId) || {};
  const kids = [];
  if (reps.length > 1) {
    kids.push(el('div', { class: 't-runs', role: 'group', 'aria-label': 'Прогоны tested' }, ...reps.map((x, i) => {
      const id = S(x.id), g = S(x.grade) || '?';
      const b = el('button', { type: 'button', class: 't-run', 'aria-pressed': String(id === selId),
        'aria-label': `Прогон ${fmtRun(x.finished_at)}, ${S(x.mode) || '?'}, оценка ${g}` },
      span('', fmtRun(x.finished_at)), span('c-dim', S(x.mode) || '?'), el('b', { class: gcls(g), text: g }));
      b.addEventListener('click', () => { if (id !== selId) loadTested(i === 0 ? '' : id); });
      return b;
    })));
  }
  const fin = r && Date.parse(S(r.finished_at));
  const when = isNum(fin) && fin > 0 ? fmtTime(fin) : fmtRun(meta.finished_at);
  const rid = selId;
  kids.push(el('div', { class: 't-headw' },
    el('div', { class: 't-head' },
      span('t-brand', 'tested-cli'), span('t-key', S(r && r.version) || S(meta.version)),
      span('', '·'), span('t-key', 'profile'), el('b', { class: 't-val', text: S(r && r.profile) || S(meta.mode) || '?' }),
      span('', '· ' + when + (r && isNum(r.duration_sec) ? ' · ' + tdur(r.duration_sec) : '')),
      rid ? el('a', { class: 't-dl dl-pill', href: `/api/nodes/${encodeURIComponent(state.sel)}/tested/${encodeURIComponent(rid)}/raw`,
        download: `tested-${rid}.json`, text: 'скачать JSON ↓' }) : null),
    el('div', { class: 't-rule', 'aria-hidden': 'true' })));
  if (r) kids.push(...renderTestedReport(r));
  else kids.push(el('p', { class: 'muted mono', text: 'Отчёт не найден.' }));
  box.replaceChildren(...kids);
}

async function loadTested(pick) {
  const id = state.sel;
  if (!id) return;
  const n = cur();
  state.tSeen = n && O(n.tested) ? S(n.tested.id) : '';
  const tok = ++state.tTok;
  const box = $('#tested');
  box.setAttribute('aria-busy', 'true');
  try {
    const d = await getJSON(`/api/nodes/${encodeURIComponent(id)}/tested` + (pick ? '?id=' + encodeURIComponent(pick) : ''));
    if (tok !== state.tTok || state.sel !== id) return;
    state.tPick = pick || '';
    renderTested(d);
  } catch (e) {
    if (tok !== state.tTok || state.sel !== id) return;
    if (pick) { loadTested(''); return; } // the picked run is gone: fall back to the newest
    if (!(n && O(n.tested))) box.replaceChildren(testedHint());
    else box.replaceChildren(el('p', { class: 'hint mono', text: 'Не удалось загрузить результаты tested: ' + e.message }));
  } finally {
    if (tok === state.tTok) box.removeAttribute('aria-busy');
  }
}

// ---------- boot ----------
loadNodes();
setInterval(loadNodes, POLL_NODES);
setInterval(loadEvents, POLL_EVENTS);
