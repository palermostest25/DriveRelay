'use strict';
// DriveRelay web console. All text is inserted with textContent / DOM APIs (never innerHTML),
// because drive and user names are user-controlled.

const $ = (s, r = document) => r.querySelector(s);
const h = (tag, attrs, ...kids) => {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k === 'class') e.className = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (v !== false && v != null) e.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids.flat()) if (k != null && k !== false) e.append(k.nodeType ? k : document.createTextNode(String(k)));
  return e;
};

const state = { token: localStorage.getItem('dr_token'), me: null, view: 'overview', es: null, events: [] };

async function api(method, path, body) {
  const r = await fetch(path, {
    method,
    headers: { ...(state.token ? { Authorization: 'Bearer ' + state.token } : {}), ...(body ? { 'Content-Type': 'application/json' } : {}) },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (r.status === 401 && state.token && !path.includes('/auth/')) { signOut(); throw new Error('Session expired. Please sign in again.'); }
  const text = await r.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = { error: text }; }
  if (!r.ok) throw new Error((data && data.error) || `HTTP ${r.status}`);
  return data;
}

function toast(msg, err) {
  const t = h('div', { class: err ? 'err' : '' }, msg);
  $('#toast').append(t);
  setTimeout(() => t.remove(), err ? 7000 : 3500);
}
const guard = (fn) => async (...a) => { try { await fn(...a); } catch (e) { toast(e.message, true); } };

const fmtBytes = (n) => {
  if (n == null) return '—';
  const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB']; let i = 0, v = n;
  while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  return `${v >= 100 || i === 0 ? v.toFixed(0) : v.toFixed(1)} ${u[i]}`;
};
const fmtTime = (s) => new Date(s * 1000).toLocaleString();
const ago = (s) => { const d = Math.max(0, Date.now() / 1000 - s); return d < 60 ? 'just now' : d < 3600 ? `${Math.floor(d / 60)} min ago` : d < 86400 ? `${Math.floor(d / 3600)} h ago` : `${Math.floor(d / 86400)} d ago`; };

function leaseBadge(d) {
  const st = d.lease && d.lease.state;
  if (d.archived_at) return h('span', { class: 'badge' }, 'archived');
  if (st === 'active') return h('span', { class: 'badge ok' }, d.live && d.live.attached ? 'attached' : 'leased');
  if (st === 'fenced') return h('span', { class: 'badge bad' }, 'fenced — recovery needed');
  return h('span', { class: 'badge' }, 'ejected / free');
}

// ---------- shell ----------
function signOut() {
  localStorage.removeItem('dr_token'); state.token = null; state.me = null;
  if (state.es) { state.es.close(); state.es = null; }
  render();
}

function render() {
  const root = $('#app'); root.replaceChildren();
  if (!state.token) return root.append(loginView());
  if (!state.me) { api('GET', '/api/v1/me').then((m) => { state.me = m; render(); }).catch(() => signOut()); return; }
  startEvents();
  const nav = h('nav', {}, h('div', { class: 'brand' }, h('i'), 'DriveRelay'));
  const items = [['overview', 'Overview'], ['drives', 'Drives'], ...(state.me.role === 'admin' ? [['users', 'Users']] : []), ['account', 'Account']];
  for (const [id, label] of items) nav.append(h('a', { class: state.view === id ? 'on' : '', onclick: () => { state.view = id; render(); } }, label));
  nav.append(h('div', { class: 'sp' }), h('a', { onclick: signOut }, `Sign out (${state.me.username})`));
  const main = h('main');
  root.append(h('div', { class: 'shell' }, nav, main));
  ({ overview: overviewView, drives: drivesView, users: usersView, account: accountView }[state.view])(main).catch((e) => main.append(h('div', { class: 'warnbox' }, e.message)));
}

function loginView() {
  const err = h('div', { class: 'warnbox', hidden: true });
  const u = h('input', { name: 'username', autocomplete: 'username', autofocus: true });
  const p = h('input', { name: 'password', type: 'password', autocomplete: 'current-password' });
  const go = async (ev) => {
    ev.preventDefault();
    try {
      const r = await api('POST', '/api/v1/auth/login', { username: u.value, password: p.value });
      state.token = r.token; localStorage.setItem('dr_token', r.token); state.me = r.user; render();
    } catch (e) { err.textContent = e.message; err.hidden = false; }
  };
  return h('form', { class: 'login', onsubmit: go }, h('h1', {}, 'DriveRelay'), h('p', { class: 'mute' }, 'Sign in to manage your virtual USB drives.'), err,
    h('label', {}, 'Username'), u, h('label', {}, 'Password'), p, h('div', { class: 'actions' }, h('button', { class: 'btn p', type: 'submit' }, 'Sign in')));
}

// ---------- live events ----------
function startEvents() {
  if (state.es || !state.token) return;
  api('GET', '/api/v1/events?limit=30' + (state.me.role === 'admin' ? '' : '&drive=none')).then((l) => { state.events = l; }).catch(() => {});
  const es = new EventSource('/api/v1/events/stream?token=' + encodeURIComponent(state.token));
  es.onmessage = () => {};
  const onEvt = (e) => {
    const ev = JSON.parse(e.data); state.events.unshift(ev); state.events = state.events.slice(0, 60);
    if (['overview', 'drives'].includes(state.view) && !$('dialog[open]')) render();
    else if ($('#evlist')) $('#evlist').replaceWith(eventList());
  };
  for (const t of ['session.attached', 'session.released', 'lease.fenced', 'lease.recovered', 'drive.created', 'drive.cloned', 'drive.archived', 'drive.restored', 'drive.formatted', 'drive.checked', 'snapshot.created', 'snapshot.restored', 'drive.flush_failed', 'user.created', 'auth.login_failed']) es.addEventListener(t, onEvt);
  state.es = es;
}

function eventList() {
  const l = h('div', { id: 'evlist' });
  if (!state.events.length) l.append(h('div', { class: 'mute' }, 'No activity yet.'));
  for (const e of state.events.slice(0, 15)) l.append(h('div', { class: 'ev' }, h('span', { class: 'mute small' }, fmtTime(e.ts)), h('span', {}, e.type, e.data && e.data.clean === false ? ' (emergency)' : '', e.data && e.data.reason ? ` — ${e.data.reason}` : '')));
  return l;
}

// ---------- overview ----------
async function overviewView(main) {
  const drives = await api('GET', '/api/v1/drives');
  main.append(h('div', { class: 'top' }, h('h1', {}, 'Overview')));
  if (state.me.role === 'admin') {
    const s = await api('GET', '/api/v1/system');
    const tile = (label, val, sub) => h('div', { class: 'tile' }, h('span', {}, label), h('b', {}, val), sub && h('span', {}, sub));
    main.append(h('div', { class: 'tiles' },
      tile('Drives', s.drives, `${fmtBytes(s.storage.provisioned_bytes)} provisioned`),
      tile('Attached now', s.active_leases, `${s.tunnel_connections} data-plane connection(s)`),
      tile('Needs recovery', s.fenced_leases, s.fenced_leases ? 'fenced drives' : 'all clear'),
      tile('Server disk free', fmtBytes(s.storage.free_bytes), `${fmtBytes(s.storage.allocated_bytes)} used by drives`)));
    if (s.fenced_leases) main.append(h('div', { class: 'warnbox' }, `${s.fenced_leases} drive(s) are fenced after an interrupted session. Open the drive, then Recover and Check it before reconnecting.`));
    const updBody = h('div', { class: 'mute small' }, `Running ${s.version}. Click Check for updates to query GitHub Releases.`);
    const renderUpd = (u) => {
      updBody.replaceChildren();
      if (u.error) { updBody.append(h('div', { class: 'warnbox' }, u.error)); return; }
      if (u.update_available) {
        updBody.append(
          h('div', {}, `Update available: `, h('b', {}, u.latest_version), ` (running ${u.current_version}).`),
          h('div', { class: 'small mute', style: 'margin-top:6px' }, 'Server upgrade: ', h('span', { class: 'mono' }, u.docker_command)),
          h('div', { class: 'actions', style: 'margin-top:8px' },
            u.release_url && h('a', { class: 'btn', href: u.release_url, target: '_blank', rel: 'noreferrer' }, 'Release notes'),
            u.mac_dmg_url && h('a', { class: 'btn p', href: u.mac_dmg_url, target: '_blank', rel: 'noreferrer' }, 'Download Mac DMG')));
      } else {
        updBody.append(h('div', {}, `Up to date (${u.current_version}${u.latest_version ? `, latest ${u.latest_version}` : ''}).`),
          u.mac_dmg_url && h('div', { class: 'actions', style: 'margin-top:8px' }, h('a', { class: 'btn', href: u.mac_dmg_url, target: '_blank', rel: 'noreferrer' }, 'Download Mac DMG')));
      }
    };
    const checkBtn = h('button', { class: 'btn', onclick: guard(async () => { renderUpd(await api('GET', '/api/v1/system/updates?refresh=1')); }) }, 'Check for updates');
    main.append(h('div', { class: 'panel' }, h('div', { class: 'row' }, h('h2', {}, 'Updates'), checkBtn), updBody));
    api('GET', '/api/v1/system/updates').then(renderUpd).catch(() => {});
  }
  const need = drives.filter((d) => d.needs_check);
  if (need.length) main.append(h('div', { class: 'warnbox' }, 'Flagged for a filesystem check: ' + need.map((d) => d.name).join(', ')));
  main.append(h('div', { class: 'panel' }, h('h2', {}, 'Recent activity'), eventList()));
}

// ---------- drives ----------
async function drivesView(main) {
  const drives = await api('GET', '/api/v1/drives');
  main.append(h('div', { class: 'top' }, h('h1', {}, 'Virtual drives'), state.me.role === 'admin' && h('button', { class: 'btn p', onclick: createDriveDialog }, 'New drive')));
  if (!drives.length) { main.append(h('div', { class: 'empty' }, state.me.role === 'admin' ? 'No drives yet. Create one to get started.' : 'No drives have been shared with you.')); return; }
  const grid = h('div', { class: 'grid' }); main.append(grid);
  for (const d of drives) {
    const pct = d.used_bytes != null ? Math.min(100, (d.used_bytes / d.capacity_bytes) * 100) : 0;
    grid.append(h('div', { class: 'card', onclick: () => driveDialog(d.id) },
      h('div', { class: 'row' }, h('h3', {}, d.name), leaseBadge(d)),
      h('div', { class: 'bar' }, h('i', { style: `width:${pct}%` })),
      h('div', { class: 'row small mute' }, h('span', {}, `${fmtBytes(d.used_bytes)} of ${fmtBytes(d.capacity_bytes)}`), h('span', {}, d.filesystem.toUpperCase() + ' · MBR')),
      d.needs_check && h('div', { class: 'badge warn' }, 'needs filesystem check'),
      h('div', { class: 'small mute' }, d.lease.state === 'active' ? `Write owner: ${d.lease.holder_client || 'unknown'}` : `Access: ${d.access}`)));
  }
}

function dlg(title, body) {
  const d = $('#dlg'); d.replaceChildren(h('div', { class: 'row' }, h('h2', {}, title), h('button', { class: 'btn', onclick: () => d.close() }, 'Close')), body);
  if (!d.open) d.showModal();
  return d;
}

function createDriveDialog() {
  const name = h('input', { name: 'name', placeholder: 'e.g. Main DJ USB' });
  const cap = h('select', {}, ...[8, 16, 32, 64, 128, 256, 512, 1024].map((g) => h('option', { value: g, selected: g === 64 }, g >= 1024 ? `${g / 1024} TiB` : `${g} GB`)));
  const label = h('input', { placeholder: 'Volume label (max 11)', maxlength: 11 });
  const prof = h('select', {}, h('option', { value: 'dj' }, 'DJ — FAT32 + MBR (rekordbox / CDJ compatible)'), h('option', { value: 'generic' }, 'Generic FAT32 + MBR'));
  dlg('New virtual drive', h('div', {}, h('label', {}, 'Name'), name, h('label', {}, 'Capacity (sparse — only written data uses server disk)'), cap, h('label', {}, 'Volume label'), label, h('label', {}, 'Profile'), prof,
    h('div', { class: 'actions' }, h('button', { class: 'btn p', onclick: guard(async () => {
      const r = await api('POST', '/api/v1/drives', { name: name.value, capacity_bytes: Number(cap.value) * 1024 ** 3, label: label.value, profile: prof.value });
      (r.warnings || []).forEach((w) => toast(w, true));
      $('#dlg').close(); toast('Drive created'); render();
    }) }, 'Create'))));
}

async function driveDialog(id) {
  const d = await api('GET', '/api/v1/drives/' + id);
  const snaps = await api('GET', `/api/v1/drives/${id}/snapshots`);
  const admin = state.me.role === 'admin';
  const body = h('div', {});
  const kv = (k, v) => h('tr', {}, h('th', {}, k), h('td', {}, v));
  body.append(h('table', {},
    kv('Status', leaseBadge(d)),
    kv('Capacity', `${fmtBytes(d.capacity_bytes)} (${fmtBytes(d.used_bytes)} used)`),
    kv('USB identity', h('span', { class: 'mono' }, `${d.usb_manufacturer} · ${d.usb_product} · serial ${d.usb_serial} · ${d.usb_vendor_id.toString(16)}:${d.usb_product_id.toString(16)}`)),
    kv('Volume', `${d.filesystem.toUpperCase()}, label ${d.inspect ? d.inspect.label : d.label}, profile ${d.profile}`),
    kv('Write lease', d.lease.state === 'free' ? 'none' : `${d.lease.state} · epoch ${d.lease.epoch} · ${d.lease.holder_client || ''}`),
    d.live && kv('Live I/O', `read ${fmtBytes(d.live.read_bytes)}, written ${fmtBytes(d.live.write_bytes)}, ${d.live.scsi_errors} SCSI errors`),
    d.inspect && kv('Filesystem check', d.inspect.problems && d.inspect.problems.length ? d.inspect.problems.join('; ') : 'structure OK, clean shutdown' + (d.lease.state === 'active' ? ' (advisory while attached)' : ''))));
  if (d.lease.state === 'fenced') body.append(h('div', { class: 'warnbox' }, 'This drive was left in an uncertain state by an interrupted session. Nothing can write to it until an administrator runs Recover, then Check.'));
  if (d.needs_check && d.lease.state !== 'fenced') body.append(h('div', { class: 'warnbox' }, 'Flagged for a check. Run Check to verify the filesystem structure.'));

  body.append(h('h3', { style: 'margin-top:16px' }, 'Snapshots'));
  if (!snaps.length) body.append(h('div', { class: 'mute small' }, 'None yet.'));
  else {
    const t = h('table', {}, h('tr', {}, h('th', {}, 'Taken'), h('th', {}, 'Reason'), h('th', {}, 'SHA-256'), h('th')));
    for (const s of snaps) t.append(h('tr', {}, h('td', {}, ago(s.created_at)), h('td', {}, s.reason), h('td', { class: 'mono' }, s.sha256.slice(0, 12) + '…'),
      h('td', {}, admin && h('button', { class: 'btn d', onclick: guard(async () => {
        const c = prompt(`Restore replaces the current contents of "${d.name}" (a safety snapshot is taken first).\nType the drive name to confirm:`);
        if (c == null) return;
        await api('POST', `/api/v1/drives/${id}/snapshots/${s.id}/restore`, { confirm: c }); toast('Restored'); $('#dlg').close(); render();
      }) }, 'Restore'))));
    body.append(t);
  }

  if (admin) {
    const act = (label, fn, cls = '') => h('button', { class: 'btn ' + cls, onclick: guard(async () => { await fn(); $('#dlg').close(); render(); }) }, label);
    const post = (p, b) => api('POST', `/api/v1/drives/${id}/${p}`, b);
    body.append(h('div', { class: 'actions' },
      act('Snapshot', async () => { await post('snapshots'); toast('Snapshot taken'); }),
      act('Check', async () => { const r = await post('check'); toast(r.problems && r.problems.length ? 'Problems: ' + r.problems.join('; ') : 'Filesystem structure OK', !!(r.problems && r.problems.length)); }),
      act('Clone…', async () => { const n = prompt('Name for the clone:'); if (!n) throw new Error('Cancelled'); await post('clone', { name: n }); toast('Cloned'); }),
      d.lease.state === 'fenced' && act('Recover', async () => { if (!confirm('Only recover if the old client is really gone. The drive stays flagged until checked.')) throw new Error('Cancelled'); await post('recover'); toast('Recovered — now run Check'); }, 'p'),
      h('a', { class: 'btn', href: '#', onclick: guard(async (ev) => {
        ev.preventDefault();
        const r = await fetch(`/api/v1/drives/${id}/image`, { headers: { Authorization: 'Bearer ' + state.token } });
        if (!r.ok) throw new Error((await r.json()).error || 'Download failed');
        const a = h('a', { href: URL.createObjectURL(await r.blob()), download: d.name + '.img' }); a.click();
      }) }, 'Download image'),
      act('Format…', async () => { const c = prompt(`FORMAT erases all data on "${d.name}" (a safety snapshot is kept).\nType the drive name to confirm:`); if (c == null) throw new Error('Cancelled'); await post('format', { confirm: c }); toast('Formatted'); }, 'd'),
      act(d.archived_at ? 'Unarchive' : 'Archive', () => post(d.archived_at ? 'unarchive' : 'archive'))));
    const users = await api('GET', '/api/v1/users');
    const who = h('select', {}, ...users.filter((u) => u.role !== 'admin').map((u) => h('option', { value: u.id }, u.username)));
    const acc = h('select', {}, h('option', { value: 'write' }, 'read + write'), h('option', { value: 'read' }, 'read only'), h('option', { value: '' }, 'no access'));
    if (users.some((u) => u.role !== 'admin')) body.append(h('h3', { style: 'margin-top:16px' }, 'Sharing'), h('div', { class: 'row' }, who, acc, h('button', { class: 'btn', onclick: guard(async () => { await api('PUT', `/api/v1/drives/${id}/permissions/${who.value}`, { access: acc.value }); toast('Permission updated'); }) }, 'Apply')),
      h('div', { class: 'small mute' }, 'Read-only users can see the drive but cannot attach it.'));
  }
  dlg(d.name, body);
}

// ---------- users & account ----------
async function usersView(main) {
  const users = await api('GET', '/api/v1/users');
  main.append(h('div', { class: 'top' }, h('h1', {}, 'Users'), h('button', { class: 'btn p', onclick: () => {
    const u = h('input'), p = h('input', { type: 'password', autocomplete: 'new-password' }), r = h('select', {}, h('option', { value: 'user' }, 'User'), h('option', { value: 'admin' }, 'Administrator'));
    dlg('New user', h('div', {}, h('label', {}, 'Username'), u, h('label', {}, 'Password (min 10 characters)'), p, h('label', {}, 'Role'), r,
      h('div', { class: 'actions' }, h('button', { class: 'btn p', onclick: guard(async () => { await api('POST', '/api/v1/users', { username: u.value, password: p.value, role: r.value }); $('#dlg').close(); toast('User created'); render(); }) }, 'Create'))));
  } }, 'New user')));
  const t = h('table', {}, h('tr', {}, h('th', {}, 'Username'), h('th', {}, 'Role'), h('th', {}, 'Created')));
  for (const u of users) t.append(h('tr', {}, h('td', {}, u.username), h('td', {}, u.role), h('td', {}, fmtTime(u.created_at))));
  main.append(h('div', { class: 'panel' }, t));
}

async function accountView(main) {
  main.append(h('div', { class: 'top' }, h('h1', {}, 'Account')));
  const cur = h('input', { type: 'password', autocomplete: 'current-password' }), nw = h('input', { type: 'password', autocomplete: 'new-password' });
  main.append(h('div', { class: 'panel' }, h('h2', {}, 'Change password'), h('label', {}, 'Current password'), cur, h('label', {}, 'New password (min 10 characters)'), nw,
    h('div', { class: 'actions' }, h('button', { class: 'btn p', onclick: guard(async () => { await api('PUT', '/api/v1/me/password', { current: cur.value, new: nw.value }); toast('Password changed. Please sign in again.'); signOut(); }) }, 'Change password'))));
  const toks = await api('GET', '/api/v1/tokens');
  const t = h('table', {}, h('tr', {}, h('th', {}, 'Name'), h('th', {}, 'Type'), h('th', {}, 'Last used'), h('th')));
  for (const k of toks) t.append(h('tr', {}, h('td', {}, k.name), h('td', {}, k.kind), h('td', {}, k.last_used_at ? ago(k.last_used_at) : 'never'),
    h('td', {}, h('button', { class: 'btn d', onclick: guard(async () => { await api('DELETE', '/api/v1/tokens/' + k.id); toast('Revoked'); render(); }) }, 'Revoke'))));
  const name = h('input', { placeholder: 'Token name, e.g. Mac client' });
  main.append(h('div', { class: 'panel' }, h('h2', {}, 'Sessions and API tokens'), t, h('div', { class: 'row', style: 'margin-top:12px' }, name,
    h('button', { class: 'btn', onclick: guard(async () => { const r = await api('POST', '/api/v1/tokens', { name: name.value }); dlg('API token', h('div', {}, h('p', {}, 'Copy this now. It cannot be shown again.'), h('input', { class: 'mono', readonly: true, value: r.token, onfocus: (e) => e.target.select() }))); }) }, 'Create API token'))));
}

render();
