// lg.netkitty.dev/admin — owner-only node management. Vanilla JS, no build step.
// Every action goes through /api/admin/* with the ADMIN_TOKEN as a Bearer token.
'use strict';

const $ = (s, r = document) => r.querySelector(s);
const el = (tag, attrs = {}, ...kids) => {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids) if (k !== null && k !== undefined && k !== false) e.append(k);
  return e;
};

const LS_KEY = 'lg-admin-token';
const POLL = 15000;
const RE_ID = /^[a-z0-9][a-z0-9-]{0,31}$/;

const state = { token: '', nodes: [], timer: 0, editing: null, testedNode: null, installNode: null };

// ---------- api ----------
class AuthError extends Error {}
async function api(method, path, body, raw = false) {
  const headers = { Authorization: 'Bearer ' + state.token };
  let data;
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    data = raw ? body : JSON.stringify(body);
  }
  let r;
  try {
    r = await fetch(path, { method, headers, body: data, cache: 'no-store', credentials: 'omit' });
  } catch {
    throw new Error('сеть недоступна');
  }
  let out = {};
  try { out = await r.json(); } catch { /* non-JSON (proxy error page) */ }
  if (r.status === 401 || r.status === 403) {
    throw new AuthError(r.status === 401 ? 'Токен не принят (401)' : 'Доступ запрещён (403)');
  }
  if (!r.ok) throw new Error(out.error || `HTTP ${r.status}`);
  return out;
}
// Runs an admin call; on 401/403 drops back to the login screen.
async function guard(fn) {
  try { return await fn(); }
  catch (e) {
    if (e instanceof AuthError) { logout(e.message + ' — войдите заново.'); return undefined; }
    throw e;
  }
}

// ---------- formatting ----------
const dtf = new Intl.DateTimeFormat('ru-RU', { day: '2-digit', month: '2-digit', year: '2-digit', hour: '2-digit', minute: '2-digit' });
const fmtDate = (unix) => unix ? dtf.format(new Date(unix * 1000)).replace(',', '') : '—';
function ago(unix) {
  if (!unix) return 'никогда';
  const s = Math.max(0, Math.floor(Date.now() / 1000 - unix));
  if (s < 60) return `${s} с назад`;
  if (s < 3600) return `${Math.floor(s / 60)} мин назад`;
  if (s < 86400) return `${Math.floor(s / 3600)} ч назад`;
  return `${Math.floor(s / 86400)} д назад`;
}
const gradeCls = (g) => { const c = (g || '').trim().charAt(0).toLowerCase(); return 'abcdf'.includes(c) && c ? 'g-' + c : 'g-x'; };

const TR = { а: 'a', б: 'b', в: 'v', г: 'g', д: 'd', е: 'e', ё: 'e', ж: 'zh', з: 'z', и: 'i', й: 'y', к: 'k', л: 'l', м: 'm', н: 'n', о: 'o', п: 'p', р: 'r', с: 's', т: 't', у: 'u', ф: 'f', х: 'h', ц: 'ts', ч: 'ch', ш: 'sh', щ: 'sch', ъ: '', ы: 'y', ь: '', э: 'e', ю: 'yu', я: 'ya' };
function slugify(s) {
  return [...(s || '').toLowerCase()].map((c) => TR[c] ?? c).join('')
    .normalize('NFKD').replace(/[̀-ͯ]/g, '')
    .replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 32).replace(/-+$/, '');
}

// ---------- toast ----------
let toastT = 0;
function toast(msg, bad = false) {
  const t = $('#toast');
  t.textContent = msg;
  t.classList.toggle('bad', bad);
  t.classList.add('on');
  clearTimeout(toastT);
  toastT = setTimeout(() => t.classList.remove('on'), 3200);
}

// ---------- copy ----------
async function writeClipboard(text, near) {
  try { await navigator.clipboard.writeText(text); return true; } catch { /* fall through */ }
  const ta = el('textarea', { class: 'sr', readonly: true });
  ta.value = text;
  // inside an open modal everything outside it is inert, so the helper must live there
  (near?.closest('dialog') || document.body).append(ta);
  ta.select();
  let ok = false;
  try { ok = document.execCommand('copy'); } catch { /* ignore */ }
  ta.remove();
  return ok;
}
function copyButton(getText, label = 'Скопировать') {
  const tip = el('span', { class: 'tip', role: 'status' });
  const btn = el('button', { type: 'button', class: 'btn-sm', text: 'copy', 'aria-label': label });
  let t = 0;
  btn.addEventListener('click', async () => {
    const ok = await writeClipboard(getText(), btn);
    clearTimeout(t);
    btn.removeAttribute('data-copied'); btn.removeAttribute('data-failed');
    btn.setAttribute(ok ? 'data-copied' : 'data-failed', '');
    btn.textContent = ok ? '✓ скопировано' : 'не удалось';
    tip.textContent = '';
    t = setTimeout(() => { btn.removeAttribute('data-copied'); btn.removeAttribute('data-failed'); btn.textContent = 'copy'; }, 1800);
  });
  return el('span', { class: 'copy' }, tip, btn);
}

// ---------- dialogs ----------
document.addEventListener('click', (e) => {
  const c = e.target.closest('[data-close]');
  if (c) c.closest('dialog')?.close('cancel');
});
// click on the backdrop closes (the dialog box itself has padding:0)
for (const d of document.querySelectorAll('dialog')) {
  d.addEventListener('click', (e) => { if (e.target === d) d.close('cancel'); });
}

function confirmBox({ title, text, want = '', ok = 'Да', danger = true }) {
  const d = $('#dlg-confirm');
  $('#dc-title').textContent = title;
  $('#dc-text').replaceChildren(...(Array.isArray(text) ? text : [text]));
  $('#dc-ok').textContent = ok;
  $('#dc-ok').classList.toggle('adm-danger', danger);
  const typef = $('#dc-typef'), inp = $('#dc-type');
  typef.hidden = !want;
  $('#dc-want').textContent = want;
  inp.value = '';
  $('#dc-ok').disabled = !!want;
  inp.oninput = () => { $('#dc-ok').disabled = inp.value.trim() !== want; };
  return new Promise((resolve) => {
    d.returnValue = '';
    d.addEventListener('close', () => resolve(d.returnValue === 'ok'), { once: true });
    $('#confirm-form').onsubmit = (e) => {
      e.preventDefault();
      if (want && inp.value.trim() !== want) return;
      d.close('ok');
    };
    d.showModal();
    (want ? inp : $('#dc-ok')).focus();
  });
}

// ---------- auth / views ----------
function showLogin(err = '') {
  clearInterval(state.timer);
  $('#app-view').hidden = true;
  $('#who').hidden = true;
  $('#login-view').hidden = false;
  $('#login-err').textContent = err;
  for (const d of document.querySelectorAll('dialog[open]')) d.close('cancel');
  $('#login-token').value = '';
  $('#login-token').focus();
}
function logout(err = '') {
  state.token = '';
  state.nodes = [];
  try { localStorage.removeItem(LS_KEY); } catch { /* private mode */ }
  showLogin(err);
}
function showApp() {
  $('#login-view').hidden = true;
  $('#app-view').hidden = false;
  $('#who').hidden = false;
  clearInterval(state.timer);
  state.timer = setInterval(() => { if (!document.hidden && !document.querySelector('dialog[open]')) load(true); }, POLL);
}

$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const tok = $('#login-token').value.trim();
  if (!tok) return;
  const btn = $('#login-btn');
  btn.disabled = true;
  $('#login-err').textContent = '';
  state.token = tok;
  try {
    const out = await api('GET', '/api/admin/nodes');
    try { localStorage.setItem(LS_KEY, tok); } catch { /* private mode: session only */ }
    showApp();
    render(out);
  } catch (err) {
    state.token = '';
    $('#login-err').textContent = err instanceof AuthError ? 'Неверный токен — проверьте ADMIN_TOKEN.' : 'Ошибка: ' + err.message;
    $('#login-token').select();
  } finally { btn.disabled = false; }
});
$('#logout').addEventListener('click', () => logout());
$('#refresh').addEventListener('click', () => load());
$('#add').addEventListener('click', () => openNodeForm(null));

// ---------- list ----------
async function load(quiet = false) {
  try {
    const out = await guard(() => api('GET', '/api/admin/nodes'));
    if (out) render(out);
  } catch (e) {
    if (!quiet) toast('Не удалось обновить: ' + e.message, true);
    $('#upd').textContent = 'ошибка обновления';
  }
}

function lastContact(n) {
  return Math.max(n.last_seen || 0, n.hw_seen || 0, n.metrics?.ts ? Math.floor(n.metrics.ts) : 0);
}

function render(out) {
  state.nodes = out.nodes || [];
  const on = state.nodes.filter((n) => n.online).length;
  $('#nodes-count').textContent = state.nodes.length ? `${state.nodes.length} · online ${on}` : '';
  $('#who-info').textContent = 'вход выполнен';
  $('#upd').textContent = 'обновлено ' + new Date().toLocaleTimeString('ru-RU');
  const box = $('#nodes');
  if (!state.nodes.length) {
    box.replaceChildren(el('div', { class: 'empty' },
      el('b', { text: 'Серверов пока нет' }),
      'Нажмите «+ Добавить сервер» — после создания покажем команды установки.'));
    return;
  }
  const head = el('thead', {}, el('tr', {},
    ...['Статус', 'Сервер', 'Провайдер', 'Локация', 'IP', 'Тариф', 'tested', 'Контакт', ''].map((h) => el('th', { scope: 'col', text: h }))));
  const body = el('tbody');
  for (const n of state.nodes) body.append(row(n));
  box.replaceChildren(el('div', { class: 'adm-tblw' }, el('table', { class: 'adm-tbl' }, head, body)));
}

function row(n) {
  const lc = lastContact(n);
  const status = el('td', { 'data-l': 'Статус', class: 'adm-c-st' },
    el('span', { class: 'st' + (n.online ? ' on' : ''), text: n.online ? 'online' : 'offline' }),
    el('span', { class: 'adm-srcs' },
      n.agent_connected ? el('span', { class: 'badge clean', title: 'lg-agent подключён', text: 'agent' + (n.agent_version ? ' ' + n.agent_version : '') }) : null,
      n.hostwatch ? el('span', { class: 'badge info', title: 'hostwatch присылал данные за 15 мин', text: 'hw' }) : null));
  const name = el('td', { 'data-l': 'Сервер', class: 'adm-c-name' },
    el('a', { href: '/?node=' + encodeURIComponent(n.id), target: '_blank', rel: 'noopener', text: n.name || n.id }),
    el('code', { text: n.id }));
  const ips = el('td', { 'data-l': 'IP', class: 'adm-c-ip mono' },
    n.ipv4 ? el('span', { text: n.ipv4, title: n.manual_ipv4 ? 'задан вручную' : 'от агента' }) : null,
    n.ipv6 ? el('span', { class: 'muted', text: n.ipv6, title: n.manual_ipv6 ? 'задан вручную' : 'от агента' }) : null,
    !n.ipv4 && !n.ipv6 ? el('span', { class: 'muted', text: '—' }) : null);
  const t = n.tested;
  const tested = el('td', { 'data-l': 'tested' },
    t ? el('span', { class: 'tb ' + gradeCls(t.grade), title: `${t.verdict || ''} · ${t.count} отч.` }, el('span', { text: t.mode || 'run' }), el('b', { text: t.grade || '?' }))
      : el('span', { class: 'muted', text: '—' }));
  const contact = el('td', { 'data-l': 'Контакт', class: 'mono adm-c-lc', title: lc ? fmtDate(lc) : '' }, el('span', { text: ago(lc) }));
  const act = (label, fn, cls = '') => el('button', { type: 'button', class: 'btn-sm ' + cls, text: label, onclick: fn });
  const actions = el('td', { class: 'adm-c-act' }, el('div', { class: 'adm-acts' },
    act('Установка', () => openInstall(n)),
    act('Изменить', () => openNodeForm(n)),
    act('Новый токен', () => rotate(n)),
    act('tested.json', () => openTested(n)),
    act('Удалить', () => del(n), 'adm-del')));
  return el('tr', {}, status, name,
    el('td', { 'data-l': 'Провайдер', text: n.provider || '—' }),
    el('td', { 'data-l': 'Локация', text: n.location || '—' }),
    ips,
    el('td', { 'data-l': 'Тариф', class: 'adm-c-tariff', text: n.tariff || '—', title: n.note || '' }),
    tested, contact, actions);
}

// ---------- create / edit ----------
const F = (k) => $('#f-' + k);
const FIELDS = ['name', 'provider', 'location', 'tariff', 'ipv4', 'ipv6', 'note'];

function openNodeForm(n) {
  state.editing = n;
  const create = !n;
  $('#dn-title').textContent = create ? 'Новый сервер' : `Редактировать · ${n.name}`;
  $('#node-save').textContent = create ? 'Создать' : 'Сохранить';
  $('#node-err').textContent = '';
  F('id').value = create ? '' : n.id;
  F('id').readOnly = !create;
  $('#f-id-hint').textContent = create ? '[a-z0-9-], до 32. Пусто — из имени.' : 'ID менять нельзя (на нём токены и история).';
  for (const k of FIELDS) F(k).value = create ? '' : (k === 'ipv4' ? n.manual_ipv4 : k === 'ipv6' ? n.manual_ipv6 : n[k]) || '';
  F('sort').value = create ? String(nextSort()) : String(n.sort ?? 0);
  if (!create) {
    F('ipv4').placeholder = n.ipv4 && !n.manual_ipv4 ? n.ipv4 + ' (от агента)' : '203.0.113.5';
    F('ipv6').placeholder = n.ipv6 && !n.manual_ipv6 ? n.ipv6 + ' (от агента)' : '2001:db8::5';
  } else {
    F('ipv4').placeholder = '203.0.113.5';
    F('ipv6').placeholder = '2001:db8::5';
  }
  syncSlug();
  $('#dlg-node').showModal();
  F('name').focus();
}
function nextSort() {
  return state.nodes.length ? Math.max(...state.nodes.map((n) => n.sort || 0)) + 10 : 0;
}
function autoSlug() {
  return slugify(F('name').value);
}
function syncSlug() {
  if (state.editing) { F('id').placeholder = ''; return; }
  F('id').placeholder = autoSlug() || 'aeza-fra';
}
F('name').addEventListener('input', syncSlug);
F('id').addEventListener('input', () => {
  const v = F('id').value;
  const low = v.toLowerCase().replace(/[^a-z0-9-]/g, '-');
  if (low !== v) F('id').value = low;
});

$('#node-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const err = $('#node-err');
  err.textContent = '';
  const create = !state.editing;
  const body = {};
  for (const k of FIELDS) body[k] = F(k).value.trim();
  const sort = parseInt(F('sort').value, 10);
  body.sort = Number.isFinite(sort) ? sort : 0;
  if (!body.name) { err.textContent = 'Имя обязательно.'; F('name').focus(); return; }
  if (body.ipv4 && !/^\d{1,3}(\.\d{1,3}){3}$/.test(body.ipv4)) { err.textContent = 'IPv4: неверный адрес.'; F('ipv4').focus(); return; }
  if (body.ipv6 && !body.ipv6.includes(':')) { err.textContent = 'IPv6: неверный адрес.'; F('ipv6').focus(); return; }
  if (create) {
    body.id = F('id').value.trim() || autoSlug();
    if (!RE_ID.test(body.id)) {
      err.textContent = body.id ? 'ID: только a-z, 0-9 и «-», начинается с буквы/цифры, до 32 символов.' : 'Не получилось собрать ID из имени — задайте вручную.';
      F('id').focus();
      return;
    }
  }
  const btn = $('#node-save');
  btn.disabled = true;
  try {
    const out = await guard(() => create
      ? api('POST', '/api/admin/nodes', body)
      : api('PATCH', '/api/admin/nodes/' + encodeURIComponent(state.editing.id), body));
    if (!out) return;
    $('#dlg-node').close('ok');
    await load(true);
    if (create) {
      toast(`Сервер ${out.node.id} создан`);
      showInstall(out.node, out.install, out.token, 'created');
    } else {
      toast('Сохранено');
    }
  } catch (e2) {
    err.textContent = 'Ошибка: ' + e2.message;
  } finally { btn.disabled = false; }
});

// ---------- install ----------
const CMDS = [
  ['agent', 'lg-agent', 'Looking Glass (ping/MTR/traceroute), live-метрики и автозагрузка tested.json. Запускать на VPS от root.'],
  ['hostwatch', 'hostwatch', 'Мониторинг пауз/миграций/смены железа; шлёт события и метрики в хаб.'],
  ['tested', 'tested-cli · quick', '~30 с; отчёт кладётся в /var/lib/lg-agent/tested.json, агент сам отправит его.'],
  ['tested_full', 'tested-cli · full', '3–5 мин, подробнее.'],
  ['tested_long', 'tested-cli · long', '2 ч наблюдения (лучше в tmux/screen).'],
  ['uninstall', 'удалить lg-agent', ''],
];
const PLACEHOLDER = '<TOKEN>';

function renderCmds(install, token) {
  const box = $('#di-cmds');
  box.replaceChildren();
  for (const [k, title, hint] of CMDS) {
    let cmd = install?.[k];
    if (!cmd) continue;
    if (token) cmd = cmd.split(PLACEHOLDER).join(token);
    const needsTok = cmd.includes(PLACEHOLDER);
    const pre = el('pre', { class: 'adm-cmd', tabindex: '0' }, el('code', { text: cmd }));
    box.append(el('div', { class: 'adm-cmdw' + (k === 'uninstall' ? ' adm-cmd-dim' : '') },
      el('div', { class: 'adm-cmdh' },
        el('b', { text: title }),
        needsTok ? el('span', { class: 'badge warn', text: 'нужен токен' }) : null,
        copyButton(() => cmd, 'Скопировать команду ' + title)),
      hint ? el('p', { class: 'adm-hint', text: hint }) : null,
      pre));
  }
}

// mode: 'created' | 'rotated' | 'view'
function showInstall(node, install, token, mode) {
  state.installNode = node;
  $('#di-title').textContent = `Установка · ${node.name || node.id}`;
  const note = $('#di-note');
  const tokf = $('#di-tokf');
  const ti = $('#di-token');
  ti.value = '';
  if (token) {
    tokf.hidden = true;
    note.className = 'adm-note warn';
    note.replaceChildren(
      el('b', { text: mode === 'created' ? 'Сервер создан. ' : 'Токен перевыпущен — старый уже не работает. ' }),
      'Токен показан один раз (в базе только хеш). Скопируйте команды сейчас: ',
      el('span', { class: 'adm-tokline' }, el('code', { text: token }), copyButton(() => token, 'Скопировать токен')));
  } else {
    tokf.hidden = false;
    note.className = 'adm-note';
    note.replaceChildren('Токен хранится только как хеш, поэтому в командах — ', el('code', { text: PLACEHOLDER }),
      '. Вставьте сохранённый токен ниже или нажмите «Новый токен» (старый перестанет работать).');
  }
  ti.oninput = () => renderCmds(install, ti.value.trim());
  renderCmds(install, token);
  const d = $('#dlg-install');
  if (!d.open) d.showModal();
  d.querySelector('.adm-cmdh .btn-sm')?.focus();
}

async function openInstall(n) {
  try {
    const out = await guard(() => api('GET', `/api/admin/nodes/${encodeURIComponent(n.id)}/install`));
    if (out) showInstall(n, out.install, '', 'view');
  } catch (e) { toast('Не удалось получить команды: ' + e.message, true); }
}
$('#di-rotate').addEventListener('click', () => { if (state.installNode) rotate(state.installNode); });

async function rotate(n) {
  const ok = await confirmBox({
    title: 'Новый токен',
    text: [el('span', { text: `Перевыпустить токен для «${n.name}» (${n.id})? ` }),
      el('span', { class: 'muted', text: 'Старый токен перестанет работать сразу: агент и hostwatch на сервере отвалятся, пока не переустановите их с новым.' })],
    ok: 'Перевыпустить',
  });
  if (!ok) return;
  try {
    const out = await guard(() => api('POST', `/api/admin/nodes/${encodeURIComponent(n.id)}/token`));
    if (!out) return;
    load(true);
    showInstall(n, out.install, out.token, 'rotated');
  } catch (e) { toast('Ошибка: ' + e.message, true); }
}

// ---------- delete ----------
async function del(n) {
  const ok = await confirmBox({
    title: 'Удалить сервер',
    text: [el('span', { text: 'Удалить ' }), el('b', { text: `«${n.name}»` }), el('span', { text: ` (${n.id}) вместе с метриками, событиями hostwatch и отчётами tested? Отменить нельзя.` })],
    want: n.id,
    ok: 'Удалить',
  });
  if (!ok) return;
  try {
    const out = await guard(() => api('DELETE', '/api/admin/nodes/' + encodeURIComponent(n.id)));
    if (!out) return;
    toast(`Сервер ${n.id} удалён`);
    load(true);
  } catch (e) { toast('Ошибка удаления: ' + e.message, true); }
}

// ---------- tested.json ----------
const MAX_TESTED = 4 << 20;
let testedFile = null;

function openTested(n) {
  state.testedNode = n;
  testedFile = null;
  $('#dt-title').textContent = `tested.json · ${n.name}`;
  $('#dt-file').value = '';
  $('#dt-fname').textContent = '';
  $('#dt-text').value = '';
  $('#dt-err').textContent = '';
  $('#dt-ok').textContent = '';
  $('#dt-drop').classList.remove('has');
  $('#dlg-tested').showModal();
  loadReports();
}

function pickFile(f) {
  $('#dt-err').textContent = '';
  $('#dt-ok').textContent = '';
  if (!f) return;
  if (f.size > MAX_TESTED) { $('#dt-err').textContent = `Файл ${(f.size / 1048576).toFixed(1)} МБ — больше 4 МБ.`; return; }
  testedFile = f;
  $('#dt-text').value = '';
  $('#dt-fname').textContent = `${f.name} · ${(f.size / 1024).toFixed(0)} КБ`;
  $('#dt-drop').classList.add('has');
}
$('#dt-file').addEventListener('change', (e) => pickFile(e.target.files[0]));
$('#dt-text').addEventListener('input', () => {
  if ($('#dt-text').value.trim()) { testedFile = null; $('#dt-fname').textContent = ''; $('#dt-drop').classList.remove('has'); }
});
const drop = $('#dt-drop');
for (const ev of ['dragenter', 'dragover']) drop.addEventListener(ev, (e) => { e.preventDefault(); drop.classList.add('over'); });
for (const ev of ['dragleave', 'dragend']) drop.addEventListener(ev, () => drop.classList.remove('over'));
drop.addEventListener('drop', (e) => {
  e.preventDefault();
  drop.classList.remove('over');
  pickFile(e.dataTransfer?.files?.[0]);
});
// stray drops outside the zone must not navigate away from the page
window.addEventListener('dragover', (e) => e.preventDefault());
window.addEventListener('drop', (e) => e.preventDefault());

$('#tested-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const n = state.testedNode;
  const err = $('#dt-err'), okEl = $('#dt-ok');
  err.textContent = ''; okEl.textContent = '';
  let text = $('#dt-text').value.trim();
  if (testedFile) text = await testedFile.text();
  if (!text) { err.textContent = 'Выберите файл или вставьте JSON.'; return; }
  if (new Blob([text]).size > MAX_TESTED) { err.textContent = 'Отчёт больше 4 МБ.'; return; }
  try { JSON.parse(text); } catch { err.textContent = 'Это не JSON — проверьте содержимое.'; return; }
  const btn = $('#dt-send');
  btn.disabled = true;
  try {
    const out = await guard(() => api('POST', `/api/admin/nodes/${encodeURIComponent(n.id)}/tested`, text, true));
    if (!out) return;
    okEl.textContent = out.duplicate
      ? `Такой отчёт уже есть (${out.id}) — дубль не сохранён.`
      : `Загружено: ${out.id} · ${out.mode} · оценка ${out.grade} (${Number(out.score).toFixed(2)})`;
    testedFile = null;
    $('#dt-file').value = ''; $('#dt-text').value = ''; $('#dt-fname').textContent = ''; $('#dt-drop').classList.remove('has');
    loadReports();
    load(true);
  } catch (e2) {
    err.textContent = 'Ошибка: ' + e2.message;
  } finally { btn.disabled = false; }
});

async function loadReports() {
  const n = state.testedNode;
  const box = $('#dt-reps');
  try {
    const r = await fetch(`/api/nodes/${encodeURIComponent(n.id)}/tested`, { cache: 'no-store' });
    const out = await r.json();
    if (state.testedNode !== n) return;
    const reps = out.reports || [];
    if (!reps.length) { box.replaceChildren(el('p', { class: 'adm-hint', text: 'Отчётов пока нет.' })); return; }
    box.replaceChildren(el('p', { class: 'adm-lbl', text: `Отчёты на сайте (${reps.length}, хранится до 20)` }),
      el('ul', { class: 'adm-replist' }, ...reps.map((t) => el('li', {},
        el('span', { class: 'tb ' + gradeCls(t.grade) }, el('span', { text: t.mode || 'run' }), el('b', { text: t.grade || '?' })),
        el('span', { class: 'mono muted', text: fmtDate(t.finished_at) }),
        el('a', { class: 'mono', href: `/api/nodes/${encodeURIComponent(n.id)}/tested/${t.id}/raw`, text: t.id }),
        el('button', { type: 'button', class: 'btn-sm adm-del', text: 'удалить', 'aria-label': 'Удалить отчёт ' + t.id, onclick: () => delReport(n, t) })))));
  } catch {
    box.replaceChildren(el('p', { class: 'adm-err', text: 'Не удалось загрузить список отчётов.' }));
  }
}

async function delReport(n, t) {
  const d = $('#dlg-tested');
  d.close('cancel');
  const ok = await confirmBox({ title: 'Удалить отчёт', text: `Удалить отчёт ${t.id} (${t.mode}, ${t.grade}, ${fmtDate(t.finished_at)}) у «${n.name}»?`, ok: 'Удалить' });
  d.showModal();
  if (!ok) return;
  try {
    const out = await guard(() => api('DELETE', `/api/admin/nodes/${encodeURIComponent(n.id)}/tested/${t.id}`));
    if (!out) return;
    $('#dt-ok').textContent = `Отчёт ${t.id} удалён.`;
    loadReports();
    load(true);
  } catch (e) { $('#dt-err').textContent = 'Ошибка: ' + e.message; }
}

// ---------- boot ----------
(async function boot() {
  let tok = '';
  try { tok = localStorage.getItem(LS_KEY) || ''; } catch { /* ignore */ }
  if (!tok) { showLogin(); return; }
  state.token = tok;
  showApp();
  try {
    const out = await guard(() => api('GET', '/api/admin/nodes'));
    if (out) render(out);
  } catch (e) {
    $('#nodes').replaceChildren(el('p', { class: 'adm-err', text: 'Ошибка загрузки: ' + e.message }));
  }
})();
