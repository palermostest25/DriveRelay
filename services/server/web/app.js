'use strict';
// DriveRelay web console. All text is inserted with textContent / DOM APIs (never innerHTML),
// because drive, file, provider and user names are user-controlled.

const $ = (s, r = document) => r.querySelector(s);
const h = (tag, attrs, ...kids) => {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k === 'class') e.className = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (k === 'checked') e.checked = !!v;
    else if (k === 'value') e.value = v ?? '';
    else if (v !== false && v != null) e.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids.flat()) if (k != null && k !== false) e.append(k.nodeType ? k : document.createTextNode(String(k)));
  return e;
};

// Capture OIDC callback token from URL fragment before initial render (never hits server logs).
(function captureOIDCToken() {
  if (location.hash && location.hash.startsWith('#oidc_token=')) {
    const tok = decodeURIComponent(location.hash.slice('#oidc_token='.length));
    if (tok) localStorage.setItem('dr_token', tok);
    history.replaceState(null, '', location.pathname);
  }
})();

const state = {
  token: localStorage.getItem('dr_token'),
  me: null,
  view: 'overview',
  es: null,
  events: [],
  driveFilter: '',
  driveFSFilter: '',
  showArchived: false,
};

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

async function downloadAuthFile(url, filename) {
  const r = await fetch(url, { headers: { Authorization: 'Bearer ' + state.token } });
  if (!r.ok) {
    let msg = `HTTP ${r.status}`;
    try { msg = (await r.json()).error || msg; } catch {}
    throw new Error(msg);
  }
  const a = h('a', { href: URL.createObjectURL(await r.blob()), download: filename });
  a.click();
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
const fmtTime = (s) => s ? new Date(s * 1000).toLocaleString() : '—';
const ago = (s) => {
  if (!s) return 'never';
  const d = Math.max(0, Date.now() / 1000 - s);
  return d < 60 ? 'just now' : d < 3600 ? `${Math.floor(d / 60)} min ago` : d < 86400 ? `${Math.floor(d / 3600)} h ago` : `${Math.floor(d / 86400)} d ago`;
};

function leaseBadge(d) {
  const st = d.lease && d.lease.state;
  if (d.archived_at) return h('span', { class: 'badge' }, 'archived');
  if (st === 'active') {
    const ro = d.live && d.live.read_only ? ' (RO)' : '';
    return h('span', { class: 'badge ok' }, (d.live && d.live.attached ? 'attached' : 'leased') + ro);
  }
  if (st === 'fenced') return h('span', { class: 'badge bad' }, 'fenced — recovery needed');
  return h('span', { class: 'badge' }, 'ejected / free');
}

function syncBadge(d) {
  if (!d.sync_policy || !d.sync_policy.enabled) return null;
  const j = d.last_sync;
  if (!j) return h('span', { class: 'badge' }, 'cloud configured');
  if (j.state === 'running' || j.state === 'queued') return h('span', { class: 'badge warn' }, 'syncing…');
  if (j.state === 'failed') return h('span', { class: 'badge bad' }, 'sync failed');
  return h('span', { class: 'badge ok' }, 'synced ' + ago(j.finished_at || j.created_at));
}

function jobBadge(st) {
  const cls = st === 'succeeded' ? 'ok' : st === 'failed' ? 'bad' : 'warn';
  return h('span', { class: 'badge ' + cls }, st);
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
  const isAdmin = state.me.role === 'admin';
  const nav = h('nav', {}, h('div', { class: 'brand' }, h('i'), 'DriveRelay'));
  const items = [
    ['overview', 'Overview'],
    ['drives', 'Drives'],
    ...(isAdmin ? [['storage', 'Storage']] : []),
    ['sync', 'Sync & Backups'],
    ...(isAdmin ? [['integrations', 'Integrations'], ['users', 'Users']] : []),
    ['account', 'Account'],
  ];
  for (const [id, label] of items) nav.append(h('a', { class: state.view === id ? 'on' : '', onclick: () => { state.view = id; render(); } }, label));
  nav.append(h('div', { class: 'sp' }), h('a', { onclick: signOut }, `Sign out (${state.me.username})`));
  const main = h('main');
  root.append(h('div', { class: 'shell' }, nav, main));
  const views = {
    overview: overviewView,
    drives: drivesView,
    storage: storageView,
    sync: syncView,
    integrations: integrationsView,
    users: usersView,
    account: accountView,
  };
  (views[state.view] || overviewView)(main).catch((e) => main.append(h('div', { class: 'warnbox' }, e.message)));
}

function loginView() {
  const err = h('div', { class: 'warnbox', hidden: true });
  const u = h('input', { name: 'username', autocomplete: 'username', autofocus: true });
  const p = h('input', { name: 'password', type: 'password', autocomplete: 'current-password' });
  const ssoBox = h('div');
  const go = async (ev) => {
    ev.preventDefault();
    try {
      const r = await api('POST', '/api/v1/auth/login', { username: u.value, password: p.value });
      state.token = r.token; localStorage.setItem('dr_token', r.token); state.me = r.user; render();
    } catch (e) { err.textContent = e.message; err.hidden = false; }
  };
  fetch('/api/v1/auth/oidc/providers').then((r) => r.ok ? r.json() : []).then((ps) => {
    if (!ps || !ps.length) return;
    ssoBox.append(h('div', { class: 'divider' }, 'or sign in with SSO'));
    const row = h('div', { class: 'actions' });
    for (const pr of ps) {
      row.append(h('a', { class: 'btn', style: 'width:100%;justify-content:center', href: `/api/v1/auth/oidc/${encodeURIComponent(pr.id)}/start` }, `Continue with ${pr.name}`));
    }
    ssoBox.append(row);
  }).catch(() => {});
  return h('div', { class: 'login' },
    h('form', { onsubmit: go },
      h('h1', {}, 'DriveRelay'),
      h('p', { class: 'mute' }, 'Sign in to manage your virtual USB drives.'),
      err,
      h('label', {}, 'Username'), u,
      h('label', {}, 'Password'), p,
      h('div', { class: 'actions' }, h('button', { class: 'btn p', type: 'submit', style: 'width:100%;justify-content:center' }, 'Sign in'))),
    ssoBox);
}

// ---------- live events ----------
function startEvents() {
  if (state.es || !state.token) return;
  api('GET', '/api/v1/events?limit=30' + (state.me.role === 'admin' ? '' : '&drive=none')).then((l) => { state.events = l; }).catch(() => {});
  const es = new EventSource('/api/v1/events/stream?token=' + encodeURIComponent(state.token));
  es.onmessage = () => {};
  const onEvt = (e) => {
    const ev = JSON.parse(e.data); state.events.unshift(ev); state.events = state.events.slice(0, 60);
    if (['overview', 'drives', 'sync'].includes(state.view) && !$('dialog[open]')) render();
    else if ($('#evlist')) $('#evlist').replaceWith(eventList());
  };
  const types = [
    'session.attached', 'session.released', 'lease.fenced', 'lease.recovered',
    'drive.created', 'drive.imported', 'drive.cloned', 'drive.archived', 'drive.restored',
    'drive.formatted', 'drive.checked', 'snapshot.created', 'snapshot.restored',
    'drive.flush_failed', 'sync.started', 'sync.completed', 'sync.failed', 'sync.restored',
    'provider.created', 'user.created', 'auth.login_failed', 'auth.oidc_login',
  ];
  for (const t of types) es.addEventListener(t, onEvt);
  state.es = es;
}

function eventList() {
  const l = h('div', { id: 'evlist' });
  if (!state.events.length) l.append(h('div', { class: 'mute' }, 'No activity yet.'));
  for (const e of state.events.slice(0, 20)) {
    const extra = e.data && e.data.error ? ` — ${e.data.error}` : e.data && e.data.reason ? ` — ${e.data.reason}` : e.data && e.data.clean === false ? ' (emergency)' : '';
    l.append(h('div', { class: 'ev' }, h('span', { class: 'mute small' }, fmtTime(e.ts)), h('span', {}, e.type + extra)));
  }
  return l;
}

// ---------- overview ----------
async function overviewView(main) {
  const drives = await api('GET', '/api/v1/drives');
  const isAdmin = state.me.role === 'admin';
  main.append(h('div', { class: 'top' },
    h('h1', {}, 'Overview'),
    isAdmin && h('button', { class: 'btn', onclick: guard(() => downloadAuthFile('/api/v1/system/diagnostics', 'driverelay-diagnostics.tar.gz')) }, 'Export diagnostics')));
  if (isAdmin) {
    const s = await api('GET', '/api/v1/system');
    const tile = (label, val, sub) => h('div', { class: 'tile' }, h('span', {}, label), h('b', {}, val), sub && h('span', {}, sub));
    main.append(h('div', { class: 'tiles' },
      tile('Drives', s.drives, `${fmtBytes(s.storage.provisioned_bytes)} provisioned`),
      tile('Attached now', s.active_leases, `${s.tunnel_connections} data-plane connection(s)`),
      tile('Needs recovery', s.fenced_leases, s.fenced_leases ? 'fenced drives' : 'all clear'),
      tile('Server disk free', fmtBytes(s.storage.free_bytes), `${fmtBytes(s.storage.allocated_bytes)} sparse on disk`)));
    if (s.fenced_leases) main.append(h('div', { class: 'warnbox' }, `${s.fenced_leases} drive(s) are fenced after an interrupted session. Open the drive, then Recover and Check it before reconnecting.`));
    const updBody = h('div', { class: 'mute small', style: 'margin-top:8px' }, `Running ${s.version}. Click Check for updates to query GitHub Releases.`);
    const renderUpd = (u) => {
      updBody.replaceChildren();
      if (u.error) { updBody.append(h('div', { class: 'warnbox' }, u.error)); return; }
      if (u.update_available) {
        updBody.append(
          h('div', {}, 'Update available: ', h('b', {}, u.latest_version), ` (running ${u.current_version}).`),
          h('div', { class: 'small mute', style: 'margin-top:6px' }, 'Server upgrade: ', h('span', { class: 'mono' }, u.docker_command)),
          h('div', { class: 'actions', style: 'margin-top:8px' },
            u.release_url && h('a', { class: 'btn', href: u.release_url, target: '_blank', rel: 'noreferrer' }, 'Release notes'),
            u.mac_dmg_url && h('a', { class: 'btn p', href: u.mac_dmg_url, target: '_blank', rel: 'noreferrer' }, 'Download Mac DMG')));
      } else {
        updBody.append(
          h('div', {}, `Up to date (${u.current_version}${u.latest_version ? `, latest ${u.latest_version}` : ''}).`),
          u.mac_dmg_url && h('div', { class: 'actions', style: 'margin-top:8px' }, h('a', { class: 'btn', href: u.mac_dmg_url, target: '_blank', rel: 'noreferrer' }, 'Download Mac DMG')));
      }
    };
    const checkBtn = h('button', { class: 'btn sm', onclick: guard(async () => { renderUpd(await api('GET', '/api/v1/system/updates?refresh=1')); }) }, 'Check for updates');
    main.append(h('div', { class: 'panel' }, h('div', { class: 'row' }, h('h2', {}, 'Updates'), checkBtn), updBody));
    api('GET', '/api/v1/system/updates').then(renderUpd).catch(() => {});
  }
  const need = drives.filter((d) => d.needs_check);
  if (need.length) main.append(h('div', { class: 'warnbox' }, 'Flagged for a filesystem check: ' + need.map((d) => d.name).join(', ')));
  main.append(h('div', { class: 'panel' }, h('h2', { style: 'margin-bottom:8px' }, 'Recent activity'), eventList()));
}

// ---------- drives ----------
async function drivesView(main) {
  const drives = await api('GET', '/api/v1/drives' + (state.showArchived ? '?archived=1' : ''));
  const isAdmin = state.me.role === 'admin';
  main.append(h('div', { class: 'top' },
    h('h1', {}, 'Virtual drives'),
    isAdmin && h('div', { class: 'tags' },
      h('button', { class: 'btn', onclick: importDriveDialog }, 'Import .img'),
      h('button', { class: 'btn p', onclick: createDriveDialog }, 'New drive'))));

  const qInput = h('input', { placeholder: 'Search drives…', value: state.driveFilter, oninput: (e) => { state.driveFilter = e.target.value; drawGrid(); } });
  const fsSel = h('select', { onchange: (e) => { state.driveFSFilter = e.target.value; drawGrid(); } },
    h('option', { value: '' }, 'All filesystems'),
    h('option', { value: 'fat32', selected: state.driveFSFilter === 'fat32' }, 'FAT32'),
    h('option', { value: 'exfat', selected: state.driveFSFilter === 'exfat' }, 'exFAT'),
    h('option', { value: 'raw', selected: state.driveFSFilter === 'raw' }, 'Raw'));
  const archChk = h('label', { class: 'chk', style: 'margin:0' },
    h('input', { type: 'checkbox', checked: state.showArchived, onchange: (e) => { state.showArchived = e.target.checked; render(); } }),
    'Show archived');
  main.append(h('div', { class: 'toolbar' }, qInput, fsSel, archChk));

  const gridHost = h('div');
  main.append(gridHost);
  function drawGrid() {
    gridHost.replaceChildren();
    const q = state.driveFilter.trim().toLowerCase();
    const filtered = drives.filter((d) =>
      (!q || d.name.toLowerCase().includes(q) || (d.label || '').toLowerCase().includes(q)) &&
      (!state.driveFSFilter || d.filesystem === state.driveFSFilter));
    if (!filtered.length) {
      gridHost.append(h('div', { class: 'empty' }, drives.length ? 'No drives match your filter.' : (isAdmin ? 'No drives yet. Create one to get started.' : 'No drives have been shared with you.')));
      return;
    }
    const grid = h('div', { class: 'grid' });
    for (const d of filtered) {
      const pct = d.used_bytes != null && d.capacity_bytes ? Math.min(100, (d.used_bytes / d.capacity_bytes) * 100) : 0;
      const scheme = (d.partition_scheme || 'mbr').toUpperCase();
      grid.append(h('div', { class: 'card', onclick: () => driveDialog(d.id) },
        h('div', { class: 'row' }, h('h3', {}, d.name), leaseBadge(d)),
        h('div', { class: 'bar' }, h('i', { style: `width:${pct}%` })),
        h('div', { class: 'row small mute' },
          h('span', {}, `${fmtBytes(d.used_bytes)} of ${fmtBytes(d.capacity_bytes)}`),
          h('span', {}, `${d.filesystem.toUpperCase()} · ${scheme}`)),
        h('div', { class: 'tags' },
          d.write_through && h('span', { class: 'badge' }, 'write-through'),
          d.needs_check && h('span', { class: 'badge warn' }, 'needs check'),
          syncBadge(d)),
        h('div', { class: 'small mute' }, d.lease.state === 'active' ? `Owner: ${d.lease.holder_client || 'unknown'}` : `Access: ${d.access}`)));
    }
    gridHost.append(grid);
  }
  drawGrid();
}

function dlg(title, body) {
  const d = $('#dlg');
  d.replaceChildren(h('div', { class: 'row', style: 'margin-bottom:10px' }, h('h2', {}, title), h('button', { class: 'btn sm', onclick: () => d.close() }, 'Close')), body);
  if (!d.open) d.showModal();
  return d;
}

function createDriveDialog() {
  const name = h('input', { placeholder: 'e.g. Main DJ USB' });
  const prof = h('select', {},
    h('option', { value: 'dj' }, 'DJ (rekordbox / CDJ defaults)'),
    h('option', { value: 'generic' }, 'Generic USB storage'));
  const fsSel = h('select', {},
    h('option', { value: 'fat32' }, 'FAT32 — universal (rekordbox & all CDJs, up to 2 TiB)'),
    h('option', { value: 'exfat' }, 'exFAT — large files (>4 GiB) & drives up to 16 TiB'),
    h('option', { value: 'raw' }, 'Raw — format yourself in macOS Disk Utility (APFS/HFS+)'));
  const schemeSel = h('select', {},
    h('option', { value: 'mbr' }, 'MBR — classic DJ & legacy compatibility (<= 2 TiB)'),
    h('option', { value: 'gpt' }, 'GPT — modern GUID partition table (up to 16 TiB)'),
    h('option', { value: 'none' }, 'None — blank unpartitioned disk (Raw only)'));
  const cap = h('select');
  const label = h('input', { placeholder: 'Volume label (max 11)', maxlength: 11 });
  const wt = h('input', { type: 'checkbox' });

  function updateCapacities() {
    const allowHuge = schemeSel.value === 'gpt' && fsSel.value !== 'fat32';
    const sizes = allowHuge ? [8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384] : [8, 16, 32, 64, 128, 256, 512, 1024];
    const prev = Number(cap.value) || 64;
    cap.replaceChildren(...sizes.map((g) => h('option', { value: g, selected: g === prev }, g >= 1024 ? `${g / 1024} TiB` : `${g} GiB`)));
  }
  fsSel.addEventListener('change', () => {
    if (fsSel.value !== 'raw' && schemeSel.value === 'none') schemeSel.value = 'mbr';
    updateCapacities();
  });
  schemeSel.addEventListener('change', () => {
    if (schemeSel.value === 'none') fsSel.value = 'raw';
    updateCapacities();
  });
  updateCapacities();

  dlg('New virtual USB drive', h('div', {},
    h('label', {}, 'Name'), name,
    h('div', { class: 'two' },
      h('div', {}, h('label', {}, 'Filesystem'), fsSel),
      h('div', {}, h('label', {}, 'Partition table'), schemeSel)),
    h('div', { class: 'two' },
      h('div', {}, h('label', {}, 'Capacity (sparse allocation)'), cap),
      h('div', {}, h('label', {}, 'Volume label'), label)),
    h('label', {}, 'Compatibility profile'), prof,
    h('label', { class: 'chk' }, wt, 'Write-Through durability (SCSI WCE=0 — fsync every write; slower, maximum power-loss safety)'),
    h('div', { class: 'actions' }, h('button', { class: 'btn p', onclick: guard(async () => {
      const r = await api('POST', '/api/v1/drives', {
        name: name.value,
        capacity_bytes: Number(cap.value) * 1024 ** 3,
        filesystem: fsSel.value,
        partition_scheme: schemeSel.value,
        label: label.value,
        profile: prof.value,
        write_through: wt.checked,
      });
      (r.warnings || []).forEach((w) => toast(w, true));
      $('#dlg').close(); toast('Drive created'); render();
    }) }, 'Create drive'))));
}

function importDriveDialog() {
  const name = h('input', { placeholder: 'Name for imported drive' });
  const prof = h('select', {}, h('option', { value: 'generic' }, 'Generic'), h('option', { value: 'dj' }, 'DJ'));
  const fileIn = h('input', { type: 'file', accept: '.img,.raw,.dd' });
  const status = h('div', { class: 'small mute', style: 'margin-top:8px' });
  dlg('Import raw disk image (.img)', h('div', {},
    h('p', { class: 'small mute' }, 'Upload an existing FAT32, exFAT, MBR, or GPT disk image. Filesystem and partition table are auto-detected.'),
    h('label', {}, 'Drive name'), name,
    h('label', {}, 'Profile'), prof,
    h('label', {}, 'Disk image file'), fileIn,
    status,
    h('div', { class: 'actions' }, h('button', { class: 'btn p', onclick: guard(async () => {
      const f = fileIn.files && fileIn.files[0];
      if (!f) throw new Error('Select a .img file first');
      if (!name.value.trim()) throw new Error('Enter a drive name');
      status.textContent = `Uploading ${fmtBytes(f.size)}…`;
      const fd = new FormData();
      fd.append('name', name.value.trim());
      fd.append('profile', prof.value);
      fd.append('image', f);
      const r = await fetch('/api/v1/drives/import', { method: 'POST', headers: { Authorization: 'Bearer ' + state.token }, body: fd });
      const data = await r.json();
      if (!r.ok) throw new Error(data.error || `HTTP ${r.status}`);
      $('#dlg').close(); toast('Drive imported'); render();
    }) }, 'Upload & import'))));
}

async function browseFilesDialog(drive, snaps, initialSnapID = '') {
  let curPath = '/';
  let snapID = initialSnapID;
  const wrap = h('div');
  const snapSel = h('select', { onchange: () => { snapID = snapSel.value; curPath = '/'; load(); } },
    h('option', { value: '' }, 'Live drive (must be ejected or read-only)'),
    ...snaps.map((s) => h('option', { value: s.id, selected: s.id === snapID }, `Snapshot ${ago(s.created_at)} — ${s.reason}`)));
  const crumbs = h('div', { class: 'crumbs' });
  const listHost = h('div');
  wrap.append(h('label', {}, 'Source view'), snapSel, crumbs, listHost);

  async function load() {
    listHost.replaceChildren(h('div', { class: 'mute small' }, 'Loading…'));
    const qs = new URLSearchParams({ path: curPath });
    if (snapID) qs.set('snapshot_id', snapID);
    try {
      const res = await api('GET', `/api/v1/drives/${drive.id}/files?${qs}`);
      crumbs.replaceChildren();
      const parts = res.path.split('/').filter(Boolean);
      crumbs.append(h('a', { onclick: () => { curPath = '/'; load(); } }, drive.name));
      let acc = '';
      for (const part of parts) {
        acc += '/' + part;
        const target = acc;
        crumbs.append(' / ', h('a', { onclick: () => { curPath = target; load(); } }, part));
      }
      listHost.replaceChildren();
      if (!res.entries.length) {
        listHost.append(h('div', { class: 'empty' }, 'Directory is empty.'));
        return;
      }
      const tbl = h('table', {}, h('tr', {}, h('th', {}, 'Name'), h('th', {}, 'Size'), h('th')));
      for (const ent of res.entries) {
        const nextPath = (res.path === '/' ? '' : res.path) + '/' + ent.name;
        const tr = h('tr', { class: ent.is_dir ? 'file-row' : '', onclick: ent.is_dir ? () => { curPath = nextPath; load(); } : undefined },
          h('td', {}, ent.is_dir ? `📁 ${ent.name}/` : `📄 ${ent.name}`),
          h('td', { class: 'small mute' }, ent.is_dir ? 'Folder' : fmtBytes(ent.size)),
          h('td', {}, !ent.is_dir && h('button', { class: 'btn sm', onclick: guard((ev) => {
            ev.stopPropagation();
            const dqs = new URLSearchParams({ path: nextPath });
            if (snapID) dqs.set('snapshot_id', snapID);
            return downloadAuthFile(`/api/v1/drives/${drive.id}/files/download?${dqs}`, ent.name);
          }) }, 'Download')));
        tbl.append(tr);
      }
      listHost.append(tbl);
    } catch (e) {
      listHost.replaceChildren(h('div', { class: 'warnbox' }, e.message));
    }
  }
  dlg(`Files — ${drive.name}`, wrap);
  await load();
}

async function driveDialog(id) {
  const [d, snaps] = await Promise.all([
    api('GET', '/api/v1/drives/' + id),
    api('GET', `/api/v1/drives/${id}/snapshots`),
  ]);
  const admin = state.me.role === 'admin';
  const body = h('div');
  const kv = (k, v) => h('tr', {}, h('th', {}, k), h('td', {}, v));
  const scheme = (d.partition_scheme || 'mbr').toUpperCase();
  body.append(h('table', {},
    kv('Status', leaseBadge(d)),
    kv('Capacity', `${fmtBytes(d.capacity_bytes)} (${fmtBytes(d.used_bytes)} used)`),
    kv('Format', `${d.filesystem.toUpperCase()} · ${scheme} · label ${d.inspect ? d.inspect.label : d.label} · profile ${d.profile}`),
    kv('Durability', d.write_through ? 'Write-Through (SCSI WCE=0, fsync per write)' : 'Write-Back (OS cache + SYNCHRONIZE CACHE on flush/eject)'),
    kv('USB identity', h('span', { class: 'mono' }, `${d.usb_manufacturer} · ${d.usb_product} · serial ${d.usb_serial} · ${d.usb_vendor_id.toString(16).padStart(4, '0')}:${d.usb_product_id.toString(16).padStart(4, '0')}`)),
    kv('Lease', d.lease.state === 'free' ? 'none' : `${d.lease.state} · epoch ${d.lease.epoch} · ${d.lease.holder_client || ''}`),
    d.live && kv('Live I/O', `read ${fmtBytes(d.live.read_bytes)}, written ${fmtBytes(d.live.write_bytes)}, ${d.live.scsi_errors} SCSI errors${d.live.read_only ? ' (hardware read-only)' : ''}`),
    d.inspect && kv('Filesystem check', d.inspect.problems && d.inspect.problems.length ? d.inspect.problems.join('; ') : 'structure OK, clean shutdown' + (d.lease.state === 'active' ? ' (advisory while attached)' : ''))));
  if (d.lease.state === 'fenced') body.append(h('div', { class: 'warnbox' }, 'This drive was left in an uncertain state by an interrupted session. Nothing can write to it until an administrator runs Recover, then Check.'));
  if (d.needs_check && d.lease.state !== 'fenced') body.append(h('div', { class: 'warnbox' }, 'Flagged for a check. Run Check to verify the filesystem structure.'));

  // Primary action bar
  const actions = h('div', { class: 'actions' },
    h('button', { class: 'btn', onclick: () => browseFilesDialog(d, snaps) }, 'Browse files'));

  if (admin) {
    const act = (label, fn, cls = '') => h('button', { class: 'btn ' + cls, onclick: guard(async () => { await fn(); $('#dlg').close(); render(); }) }, label);
    const post = (p, b) => api('POST', `/api/v1/drives/${id}/${p}`, b);
    actions.append(
      act('Snapshot', async () => { await post('snapshots'); toast('Snapshot taken'); }),
      act('Check', async () => { const r = await post('check'); toast(r.problems && r.problems.length ? 'Problems: ' + r.problems.join('; ') : 'Filesystem structure OK', !!(r.problems && r.problems.length)); }),
      act('Clone…', async () => { const n = prompt('Name for the clone:'); if (!n) throw new Error('Cancelled'); await post('clone', { name: n }); toast('Cloned'); }),
      d.lease.state === 'fenced' && act('Recover', async () => { if (!confirm('Only recover if the old client is really gone.')) throw new Error('Cancelled'); await post('recover'); toast('Recovered — now run Check'); }, 'p'),
      h('button', { class: 'btn', onclick: guard(() => downloadAuthFile(`/api/v1/drives/${id}/image`, d.name + '.img')) }, 'Download .img'),
      h('button', { class: 'btn d', onclick: () => formatDriveDialog(d) }, 'Format…'),
      act(d.archived_at ? 'Unarchive' : 'Archive', () => post(d.archived_at ? 'unarchive' : 'archive')));
  }
  body.append(actions);

  // Snapshots table
  const snapSec = h('div', { class: 'section' }, h('h3', {}, 'Snapshots'));
  if (!snaps.length) snapSec.append(h('div', { class: 'mute small', style: 'margin-top:6px' }, 'None yet.'));
  else {
    const t = h('table', {}, h('tr', {}, h('th', {}, 'Taken'), h('th', {}, 'Reason'), h('th', {}, 'SHA-256'), h('th')));
    for (const s of snaps) t.append(h('tr', {},
      h('td', {}, ago(s.created_at)),
      h('td', {}, s.reason),
      h('td', { class: 'mono' }, s.sha256.slice(0, 12) + '…'),
      h('td', { class: 'tags' },
        h('button', { class: 'btn sm', onclick: () => browseFilesDialog(d, snaps, s.id) }, 'Browse'),
        admin && h('button', { class: 'btn sm d', onclick: guard(async () => {
          const c = prompt(`Restore replaces the current contents of "${d.name}" (a safety snapshot is taken first).\nType the drive name to confirm:`);
          if (c == null) return;
          await api('POST', `/api/v1/drives/${id}/snapshots/${s.id}/restore`, { confirm: c });
          toast('Restored'); $('#dlg').close(); render();
        }) }, 'Restore'))));
    snapSec.append(t);
  }
  body.append(snapSec);

  if (admin) {
    // Cloud Sync Policy section
    const [providers, jobs] = await Promise.all([
      api('GET', '/api/v1/providers'),
      api('GET', `/api/v1/sync-jobs?drive_id=${id}`),
    ]);
    const syncSec = h('div', { class: 'section' }, h('h3', {}, 'Cloud sync & backup'));
    if (!providers.length) {
      syncSec.append(h('div', { class: 'small mute', style: 'margin-top:6px' }, 'Configure a storage provider in the Storage tab to enable automatic cloud backups and file sync.'));
    } else {
      const pol = d.sync_policy || { provider_id: providers[0].id, mode: 'image_incremental', prefix: '', sync_on_eject: true, interval_minutes: 0, keep_snapshots: 5, enabled: true };
      const provSel = h('select', {}, ...providers.map((p) => h('option', { value: p.id, selected: p.id === pol.provider_id }, `${p.name} (${p.kind})`)));
      const modeSel = h('select', {},
        h('option', { value: 'image_incremental', selected: pol.mode === 'image_incremental' }, 'Incremental disk backup (4 MiB deduplicated chunks)'),
        h('option', { value: 'files_sync', selected: pol.mode === 'files_sync' }, 'File-level sync (sync exported music/folders directly)'));
      const prefixIn = h('input', { value: pol.prefix || '', placeholder: 'Remote prefix, e.g. dj-backups' });
      const keepIn = h('input', { type: 'number', min: 0, value: pol.keep_snapshots ?? 5 });
      const intIn = h('input', { type: 'number', min: 0, value: pol.interval_minutes ?? 0 });
      const onEject = h('input', { type: 'checkbox', checked: pol.sync_on_eject });
      const enChk = h('input', { type: 'checkbox', checked: pol.enabled });
      syncSec.append(
        h('div', { class: 'two' },
          h('div', {}, h('label', {}, 'Storage provider'), provSel),
          h('div', {}, h('label', {}, 'Sync mode'), modeSel)),
        h('div', { class: 'two' },
          h('div', {}, h('label', {}, 'Remote folder / prefix'), prefixIn),
          h('div', {}, h('label', {}, 'Keep local snapshots (0 = unlimited)'), keepIn)),
        h('label', {}, 'Scheduled interval (minutes, 0 = manual / on-eject only)'), intIn,
        h('label', { class: 'chk' }, onEject, 'Automatically sync after safe eject'),
        h('label', { class: 'chk' }, enChk, 'Sync policy enabled'),
        h('div', { class: 'actions' },
          h('button', { class: 'btn p sm', onclick: guard(async () => {
            await api('PUT', `/api/v1/drives/${id}/sync-policy`, {
              provider_id: provSel.value, mode: modeSel.value, prefix: prefixIn.value,
              sync_on_eject: onEject.checked, interval_minutes: Number(intIn.value) || 0,
              keep_snapshots: Number(keepIn.value) || 0, enabled: enChk.checked,
            });
            toast('Sync policy saved'); driveDialog(id);
          }) }, 'Save policy'),
          d.sync_policy && h('button', { class: 'btn sm', onclick: guard(async () => {
            await api('POST', `/api/v1/drives/${id}/sync`);
            toast('Sync queued in background'); driveDialog(id);
          }) }, 'Sync now'),
          d.sync_policy && h('button', { class: 'btn sm d', onclick: guard(async () => {
            await api('DELETE', `/api/v1/drives/${id}/sync-policy`);
            toast('Sync policy removed'); driveDialog(id);
          }) }, 'Disable sync')));
      if (jobs.length) {
        const jt = h('table', { style: 'margin-top:10px' }, h('tr', {}, h('th', {}, 'When'), h('th', {}, 'Mode'), h('th', {}, 'Status'), h('th', {}, 'Uploaded'), h('th')));
        for (const j of jobs.slice(0, 5)) {
          jt.append(h('tr', {},
            h('td', { class: 'small' }, ago(j.created_at)),
            h('td', { class: 'small' }, `${j.mode} (${j.trigger})`),
            h('td', {}, jobBadge(j.state), j.error && h('div', { class: 'small mute' }, j.error)),
            h('td', { class: 'small' }, fmtBytes(j.bytes_uploaded)),
            h('td', {}, j.manifest_key && h('button', { class: 'btn sm d', onclick: guard(async () => {
              const c = prompt(`Restore "${d.name}" from cloud manifest ${j.manifest_key}?\nA local safety snapshot is taken first. Type drive name to confirm:`);
              if (c == null) return;
              await api('POST', `/api/v1/drives/${id}/cloud-restore`, {
                provider_id: j.provider_id, prefix: pol.prefix || '', manifest_key: j.manifest_key, confirm: c,
              });
              toast('Restored from cloud'); $('#dlg').close(); render();
            }) }, 'Restore'))));
        }
        syncSec.append(jt);
      }
    }
    body.append(syncSec);

    // Advanced USB & Durability settings
    const wtChk = h('input', { type: 'checkbox', checked: d.write_through });
    const mfgIn = h('input', { value: d.usb_manufacturer });
    const prodIn = h('input', { value: d.usb_product });
    body.append(h('div', { class: 'section' },
      h('h3', {}, 'USB identity & durability'),
      h('div', { class: 'two' },
        h('div', {}, h('label', {}, 'USB Manufacturer'), mfgIn),
        h('div', {}, h('label', {}, 'USB Product'), prodIn)),
      h('label', { class: 'chk' }, wtChk, 'Write-Through mode (SCSI WCE=0, fsync every write)'),
      h('div', { class: 'actions' }, h('button', { class: 'btn sm', onclick: guard(async () => {
        await api('PATCH', `/api/v1/drives/${id}`, { write_through: wtChk.checked, usb_manufacturer: mfgIn.value.trim(), usb_product: prodIn.value.trim() });
        toast('Drive settings saved (takes effect on next connect)'); driveDialog(id);
      }) }, 'Save USB settings'))));

    // Sharing
    const users = await api('GET', '/api/v1/users');
    if (users.some((u) => u.role !== 'admin')) {
      const who = h('select', {}, ...users.filter((u) => u.role !== 'admin').map((u) => h('option', { value: u.id }, u.username)));
      const acc = h('select', {}, h('option', { value: 'write' }, 'read + write'), h('option', { value: 'read' }, 'read only (RO USB + browse)'), h('option', { value: '' }, 'no access'));
      body.append(h('div', { class: 'section' },
        h('h3', {}, 'Sharing'),
        h('div', { class: 'row', style: 'margin-top:8px' }, who, acc,
          h('button', { class: 'btn sm', onclick: guard(async () => { await api('PUT', `/api/v1/drives/${id}/permissions/${who.value}`, { access: acc.value }); toast('Permission updated'); }) }, 'Apply')),
        h('div', { class: 'small mute', style: 'margin-top:4px' }, 'Read-only users can browse files/snapshots and attach the drive as a hardware write-protected USB stick.')));
    }
  }
  dlg(d.name, body);
}

function formatDriveDialog(d) {
  const fsSel = h('select', {},
    h('option', { value: 'fat32', selected: d.filesystem === 'fat32' }, 'FAT32'),
    h('option', { value: 'exfat', selected: d.filesystem === 'exfat' }, 'exFAT'),
    h('option', { value: 'raw', selected: d.filesystem === 'raw' }, 'Raw (unformatted)'));
  const schSel = h('select', {},
    h('option', { value: 'mbr', selected: (d.partition_scheme || 'mbr') === 'mbr' }, 'MBR'),
    h('option', { value: 'gpt', selected: d.partition_scheme === 'gpt' }, 'GPT'),
    h('option', { value: 'none', selected: d.partition_scheme === 'none' }, 'None (Raw only)'));
  const lblIn = h('input', { value: d.label, maxlength: 11 });
  const confIn = h('input', { placeholder: `Type "${d.name}" to confirm` });
  dlg(`Format ${d.name}`, h('div', {},
    h('div', { class: 'warnbox' }, 'Formatting erases all data on this drive. An automatic local safety snapshot is taken before formatting.'),
    h('div', { class: 'two' },
      h('div', {}, h('label', {}, 'New filesystem'), fsSel),
      h('div', {}, h('label', {}, 'New partition table'), schSel)),
    h('label', {}, 'Volume label'), lblIn,
    h('label', {}, `Confirmation (type "${d.name}")`), confIn,
    h('div', { class: 'actions' }, h('button', { class: 'btn d', onclick: guard(async () => {
      await api('POST', `/api/v1/drives/${d.id}/format`, {
        confirm: confIn.value, filesystem: fsSel.value, partition_scheme: schSel.value, label: lblIn.value,
      });
      toast('Formatted (safety snapshot kept)'); $('#dlg').close(); render();
    }) }, 'Erase & format'))));
}

// ---------- storage providers ----------
async function storageView(main) {
  const [catalog, provs] = await Promise.all([api('GET', '/api/v1/providers/catalog'), api('GET', '/api/v1/providers')]);
  main.append(h('div', { class: 'top' },
    h('h1', {}, 'Storage providers'),
    h('button', { class: 'btn p', onclick: () => addProviderDialog(catalog) }, 'Add provider')));

  if (!provs.length) {
    main.append(h('div', { class: 'empty' }, 'No remote or secondary storage providers configured yet. Add TrueNAS/NFS/SMB, S3/MinIO, WebDAV, or Google Drive / OneDrive / Dropbox / SFTP via rclone.'));
  } else {
    const tbl = h('table', {}, h('tr', {}, h('th', {}, 'Name'), h('th', {}, 'Type'), h('th', {}, 'Target'), h('th', {}, 'Status'), h('th')));
    for (const p of provs) {
      const target = p.config.path || p.config.bucket || p.config.url || p.config.rclone_type || '—';
      const st = p.last_error ? h('span', { class: 'badge bad' }, p.last_error) : p.last_tested_at ? h('span', { class: 'badge ok' }, 'tested ' + ago(p.last_tested_at)) : h('span', { class: 'badge' }, 'untested');
      tbl.append(h('tr', {},
        h('td', {}, p.name),
        h('td', { class: 'mono' }, p.kind),
        h('td', { class: 'mono small' }, target),
        h('td', {}, st),
        h('td', { class: 'tags' },
          h('button', { class: 'btn sm', onclick: guard(async () => {
            const r = await api('POST', `/api/v1/providers/${p.id}/test`);
            toast(r.ok ? `${p.name}: connection OK` : `${p.name}: ${r.error}`, !r.ok);
            render();
          }) }, 'Test'),
          h('button', { class: 'btn sm d', onclick: guard(async () => {
            if (!confirm(`Delete provider "${p.name}"?`)) return;
            await api('DELETE', `/api/v1/providers/${p.id}`);
            toast('Provider deleted'); render();
          }) }, 'Delete'))));
    }
    main.append(h('div', { class: 'panel' }, tbl));
  }

  // Supported adapters overview
  const catTbl = h('table', {}, h('tr', {}, h('th', {}, 'Adapter'), h('th', {}, 'Notes'), h('th', {}, 'Auth'), h('th', {}, 'Available')));
  for (const c of catalog) {
    catTbl.append(h('tr', {},
      h('td', {}, c.label),
      h('td', { class: 'small mute' }, c.note || 'Native pure-Go adapter'),
      h('td', { class: 'small' }, (c.auth_methods || []).join(', ')),
      h('td', {}, h('span', { class: 'badge ' + (c.available ? 'ok' : 'warn') }, c.available ? 'ready' : 'install rclone'))));
  }
  main.append(h('div', { class: 'panel' }, h('h2', { style: 'margin-bottom:8px' }, 'Available storage adapters'), catTbl));
}

function addProviderDialog(catalog) {
  const name = h('input', { placeholder: 'e.g. TrueNAS Backups or Backblaze B2' });
  const kind = h('select', {}, ...catalog.map((c) => h('option', { value: c.kind }, `${c.label} (${c.kind})`)));
  const fields = h('div');

  const refs = {};
  function renderFields() {
    fields.replaceChildren();
    Object.keys(refs).forEach((k) => delete refs[k]);
    const add = (key, label, attrs = {}) => {
      const inp = h('input', attrs);
      refs[key] = inp;
      fields.append(h('label', {}, label), inp);
    };
    if (kind.value === 'local') {
      add('path', 'Mounted server directory (TrueNAS / NFS / SMB / local disk)', { placeholder: '/mnt/truenas/driverelay-backups' });
    } else if (kind.value === 's3') {
      add('endpoint', 'Endpoint URL', { placeholder: 'https://s3.amazonaws.com or http://minio:9000' });
      add('region', 'Region', { value: 'us-east-1' });
      add('bucket', 'Bucket name', { placeholder: 'driverelay-backups' });
      add('prefix', 'Key prefix (optional)', { placeholder: 'drives' });
      add('access_key_id', 'Access Key ID');
      add('secret_access_key', 'Secret Access Key', { type: 'password' });
      const ps = h('input', { type: 'checkbox' });
      refs.path_style = ps;
      fields.append(h('label', { class: 'chk' }, ps, 'Use path-style URLs (recommended for MinIO)'));
    } else if (kind.value === 'webdav') {
      add('url', 'WebDAV URL', { placeholder: 'https://cloud.example.com/remote.php/dav/files/user/DriveRelay' });
      add('username', 'Username');
      add('password', 'Password / App password', { type: 'password' });
    } else if (kind.value === 'rclone') {
      const rt = h('select', {},
        h('option', { value: 'drive' }, 'Google Drive (OAuth token JSON)'),
        h('option', { value: 'onedrive' }, 'Microsoft OneDrive (OAuth token JSON)'),
        h('option', { value: 'dropbox' }, 'Dropbox (OAuth token JSON)'),
        h('option', { value: 'sftp' }, 'SFTP'),
        h('option', { value: 'smb' }, 'SMB / CIFS'));
      refs.rclone_type = rt;
      fields.append(h('label', {}, 'rclone backend'), rt);
      add('rclone_path', 'Remote folder path', { placeholder: 'DriveRelay' });
      const opts = h('textarea', { rows: 4, class: 'mono', placeholder: '{"token":"{\\"access_token\\":\\"...\\"}"}\n-- or for SFTP: {"host":"nas","user":"backup","pass":"..."}' });
      refs.rclone_params = opts;
      fields.append(h('label', {}, 'Backend params (JSON key/value, encrypted at rest with AES-256-GCM)'), opts);
    }
  }
  kind.addEventListener('change', renderFields);
  renderFields();

  dlg('Add storage provider', h('div', {},
    h('label', {}, 'Provider name'), name,
    h('label', {}, 'Adapter type'), kind,
    fields,
    h('div', { class: 'actions' }, h('button', { class: 'btn p', onclick: guard(async () => {
      const cfg = {};
      for (const [k, el] of Object.entries(refs)) {
        if (k === 'rclone_params') {
          if (el.value.trim()) cfg.rclone_params = JSON.parse(el.value);
        } else if (k === 'path_style') {
          if (el.checked) cfg.path_style = true;
        } else if (el.value.trim()) {
          cfg[k] = el.value.trim();
        }
      }
      await api('POST', '/api/v1/providers', { name: name.value, kind: kind.value, config: cfg });
      $('#dlg').close(); toast('Provider saved (credentials encrypted at rest)'); render();
    }) }, 'Save provider'))));
}

// ---------- sync jobs ----------
async function syncView(main) {
  main.append(h('div', { class: 'top' }, h('h1', {}, 'Sync & Backups')));
  const isAdmin = state.me.role === 'admin';
  if (!isAdmin) {
    main.append(h('div', { class: 'panel mute' }, 'Open any drive from the Drives tab to view its backup & sync status.'));
    return;
  }
  const jobs = await api('GET', '/api/v1/sync-jobs');
  if (!jobs.length) {
    main.append(h('div', { class: 'empty' }, 'No sync or cloud backup jobs have run yet. Configure a Storage provider, then enable a Sync Policy on any drive.'));
    return;
  }
  const tbl = h('table', {}, h('tr', {}, h('th', {}, 'Started'), h('th', {}, 'Drive ID'), h('th', {}, 'Mode'), h('th', {}, 'Trigger'), h('th', {}, 'Status'), h('th', {}, 'Uploaded'), h('th', {}, 'Details')));
  for (const j of jobs) {
    tbl.append(h('tr', {},
      h('td', { class: 'small' }, fmtTime(j.created_at)),
      h('td', { class: 'mono small' }, j.drive_id.slice(0, 10) + '…'),
      h('td', { class: 'small' }, j.mode),
      h('td', { class: 'small' }, j.trigger),
      h('td', {}, jobBadge(j.state)),
      h('td', { class: 'small' }, `${fmtBytes(j.bytes_uploaded)}${j.files_total ? ` (${j.files_uploaded}/${j.files_total} files)` : ''}`),
      h('td', { class: 'small mute mono' }, j.error || j.manifest_key || '—')));
  }
  main.append(h('div', { class: 'panel' }, tbl));
}

// ---------- integrations (OIDC + Webhooks) ----------
async function integrationsView(main) {
  const [oidcs, hooks] = await Promise.all([api('GET', '/api/v1/oidc-providers'), api('GET', '/api/v1/webhooks')]);
  main.append(h('div', { class: 'top' }, h('h1', {}, 'Integrations')));

  // OIDC section
  const oidcPanel = h('div', { class: 'panel' },
    h('div', { class: 'row', style: 'margin-bottom:10px' },
      h('h2', {}, 'OIDC / Single Sign-On (Google, Authentik, Keycloak, Pocket ID)'),
      h('button', { class: 'btn p sm', onclick: addOIDCDialog }, 'Add OIDC provider')));
  if (!oidcs.length) oidcPanel.append(h('div', { class: 'small mute' }, 'No OIDC providers configured. Add one to enable SSO on both the web dashboard and the native macOS app.'));
  else {
    const t = h('table', {}, h('tr', {}, h('th', {}, 'Name'), h('th', {}, 'Issuer'), h('th', {}, 'Callback URL'), h('th', {}, 'Role'), h('th')));
    for (const o of oidcs) {
      const cb = `${location.origin}/api/v1/auth/oidc/${o.id}/callback`;
      t.append(h('tr', {},
        h('td', {}, o.name),
        h('td', { class: 'mono small' }, o.issuer_url),
        h('td', { class: 'mono small' }, cb),
        h('td', { class: 'small' }, o.default_role),
        h('td', {}, h('button', { class: 'btn sm d', onclick: guard(async () => { await api('DELETE', `/api/v1/oidc-providers/${o.id}`); toast('OIDC provider removed'); render(); }) }, 'Delete'))));
    }
    oidcPanel.append(t);
  }
  main.append(oidcPanel);

  // Webhooks section
  const hookPanel = h('div', { class: 'panel' },
    h('div', { class: 'row', style: 'margin-bottom:10px' },
      h('h2', {}, 'Webhooks (HMAC-SHA256 signed events)'),
      h('button', { class: 'btn p sm', onclick: addWebhookDialog }, 'Add webhook')));
  if (!hooks.length) hookPanel.append(h('div', { class: 'small mute' }, 'No webhooks configured. Receive real-time HTTP POST notifications when drives attach, eject, sync, or fence.'));
  else {
    const t = h('table', {}, h('tr', {}, h('th', {}, 'Name'), h('th', {}, 'Endpoint'), h('th', {}, 'Events'), h('th')));
    for (const w of hooks) {
      t.append(h('tr', {},
        h('td', {}, w.name),
        h('td', { class: 'mono small' }, w.url),
        h('td', { class: 'mono small' }, w.events || '*'),
        h('td', { class: 'tags' },
          h('button', { class: 'btn sm', onclick: guard(async () => {
            const r = await api('POST', `/api/v1/webhooks/${w.id}/test`);
            toast(r.error ? `Failed: ${r.error}` : `Delivered (HTTP ${r.status_code})`, !!r.error);
          }) }, 'Test ping'),
          h('button', { class: 'btn sm', onclick: guard(async () => {
            const ds = await api('GET', `/api/v1/webhooks/${w.id}/deliveries`);
            const dt = h('table', {}, h('tr', {}, h('th', {}, 'Time'), h('th', {}, 'Event'), h('th', {}, 'Status'), h('th', {}, 'Error')));
            for (const item of ds) dt.append(h('tr', {}, h('td', { class: 'small' }, fmtTime(item.ts)), h('td', { class: 'mono small' }, item.event_type), h('td', {}, item.status_code || '—'), h('td', { class: 'small mute' }, item.error || '—')));
            dlg(`Deliveries — ${w.name}`, ds.length ? dt : h('div', { class: 'mute' }, 'No deliveries yet.'));
          }) }, 'Logs'),
          h('button', { class: 'btn sm d', onclick: guard(async () => { await api('DELETE', `/api/v1/webhooks/${w.id}`); toast('Webhook deleted'); render(); }) }, 'Delete'))));
    }
    hookPanel.append(t);
  }
  main.append(hookPanel);
}

function addOIDCDialog() {
  const name = h('input', { placeholder: 'e.g. Google or Authentik' });
  const iss = h('input', { placeholder: 'https://accounts.google.com' });
  const cid = h('input', { placeholder: 'OAuth Client ID' });
  const csec = h('input', { type: 'password', placeholder: 'Client Secret (optional for public PKCE)' });
  const role = h('select', {}, h('option', { value: 'user' }, 'User'), h('option', { value: 'admin' }, 'Administrator'));
  dlg('Add OIDC provider', h('div', {},
    h('label', {}, 'Display name'), name,
    h('label', {}, 'Issuer URL (with /.well-known/openid-configuration)'), iss,
    h('label', {}, 'Client ID'), cid,
    h('label', {}, 'Client Secret (encrypted at rest)'), csec,
    h('label', {}, 'Default role for auto-provisioned users'), role,
    h('div', { class: 'actions' }, h('button', { class: 'btn p', onclick: guard(async () => {
      await api('POST', '/api/v1/oidc-providers', { name: name.value, issuer_url: iss.value, client_id: cid.value, client_secret: csec.value, default_role: role.value });
      $('#dlg').close(); toast('OIDC provider added — copy its Callback URL into your IdP'); render();
    }) }, 'Add provider'))));
}

function addWebhookDialog() {
  const name = h('input', { placeholder: 'e.g. Home Assistant or DJ Sync' });
  const url = h('input', { placeholder: 'https://hooks.example.com/driverelay' });
  const secret = h('input', { type: 'password', placeholder: 'HMAC-SHA256 signing secret (optional)' });
  const events = h('input', { value: '*', placeholder: '*, session.*, sync.*, drive.*' });
  dlg('Add webhook', h('div', {},
    h('label', {}, 'Name'), name,
    h('label', {}, 'Payload URL'), url,
    h('label', {}, 'Signing secret (sent as X-DriveRelay-Signature: sha256=...)'), secret,
    h('label', {}, 'Event filter (comma-separated, supports prefix.*)'), events,
    h('div', { class: 'actions' }, h('button', { class: 'btn p', onclick: guard(async () => {
      await api('POST', '/api/v1/webhooks', { name: name.value, url: url.value, secret: secret.value, events: events.value });
      $('#dlg').close(); toast('Webhook added'); render();
    }) }, 'Save webhook'))));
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
    h('td', {}, h('button', { class: 'btn sm d', onclick: guard(async () => { await api('DELETE', '/api/v1/tokens/' + k.id); toast('Revoked'); render(); }) }, 'Revoke'))));
  const name = h('input', { placeholder: 'Token name, e.g. Mac client' });
  main.append(h('div', { class: 'panel' }, h('h2', {}, 'Sessions and API tokens'), t, h('div', { class: 'row', style: 'margin-top:12px' }, name,
    h('button', { class: 'btn', onclick: guard(async () => { const r = await api('POST', '/api/v1/tokens', { name: name.value }); dlg('API token', h('div', {}, h('p', {}, 'Copy this now. It cannot be shown again.'), h('input', { class: 'mono', readonly: true, value: r.token, onfocus: (e) => e.target.select() }))); }) }, 'Create API token'))));
}

render();
