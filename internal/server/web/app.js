'use strict';
// OCILens UI — dependency-free. All DOM is built with h()/textContent, never innerHTML with data.

const ICONS = {
  folder: '<path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/>',
  box: '<path d="M21 8l-9-5-9 5v8l9 5 9-5z"/><path d="M3 8l9 5 9-5M12 13v8"/>',
  lock: '<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/>',
  unlock: '<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 7-2"/>',
  chev: '<path d="M9 6l6 6-6 6"/>', trash: '<path d="M4 7h16M10 11v6M14 11v6M6 7l1 13h10l1-13M9 7V4h6v3"/>',
  refresh: '<path d="M20 11a8 8 0 1 0-2 6M20 4v7h-7"/>', copy: '<rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15V6a2 2 0 0 1 2-2h9"/>',
  x: '<path d="M6 6l12 12M18 6L6 18"/>', search: '<circle cx="11" cy="11" r="7"/><path d="M21 21l-4-4"/>',
  wand: '<path d="M4 20L16 8M14 6l4 4M18 3v3M16.5 4.5h3M6 5v2M5 6h2"/>', moon: '<path d="M20 14A8 8 0 1 1 10 4a6 6 0 0 0 10 10z"/>',
};
function icon(n) { const s = document.createElementNS('http://www.w3.org/2000/svg', 'svg'); s.setAttribute('viewBox', '0 0 24 24'); s.setAttribute('class', 'i'); s.innerHTML = ICONS[n] || ''; return s; }
function h(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === false || v == null) continue;
    if (k === 'class') e.className = v; else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (k === 'checked' || k === 'disabled' || k === 'value' || k === 'selected') e[k] = v; else e.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids.flat(Infinity)) { if (k == null || k === false) continue; e.append(k instanceof Node ? k : document.createTextNode(String(k))); }
  return e;
}
const $ = (s, r = document) => r.querySelector(s);

// ---------- formatting ----------
const sizeText = n => n == null ? '—' : n === 0 ? '0 B' : fmtSize(n);
const fmtSize = n => { if (!n) return '—'; const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB']; let i = 0; while (n >= 1024 && i < 4) { n /= 1024; i++; } return n.toFixed(i ? 1 : 0) + ' ' + u[i]; };
const shortDigest = d => d ? d.replace('sha256:', '').slice(0, 12) : '';
function ago(iso) {
  if (!iso) return '—'; const s = (Date.now() - new Date(iso)) / 1000;
  if (s < 90) return 'just now'; const m = s / 60; if (m < 90) return Math.round(m) + 'm ago';
  const hr = m / 60; if (hr < 36) return Math.round(hr) + 'h ago'; const d = hr / 24; if (d < 60) return Math.round(d) + 'd ago';
  const mo = d / 30.4; if (mo < 24) return Math.round(mo) + 'mo ago'; return Math.round(d / 365) + 'y ago';
}
const when = iso => h('span', { title: iso ? new Date(iso).toLocaleString() : '' }, ago(iso));
const segs = p => p.split('/').map(encodeURIComponent).join('/');

// ---------- state ----------
const S = { cfg: null, reg: null, tree: null, path: '', expanded: new Set(), tags: [], mans: null, view: 'tags',
  sel: new Set(), filter: '', sort: 'updated', order: 'desc', untaggedOnly: false, drawer: null, loading: false, treeFilter: '',
  tagLoader: null, manLoader: null, manMap: {}, show: 300, loadToken: 0, home: false, stats: null, statsTimer: null, statsErr: null, shown: {}, tk: {}, tagCounts: {}, sizes: {}, folderSizes: {}, regStorage: {}, topBy: 'tags', enter: true, bulkShown: false, mapReg: '' };
const REDUCED = matchMedia('(prefers-reduced-motion: reduce)').matches;
const PAGE = 500, SIZES_AUTO_MAX = 2000, SHOW_STEP = 300;
const sleep = ms => new Promise(r => setTimeout(r, ms));
const curReg = () => S.cfg.registries.find(r => r.id === S.reg);

async function api(path, opts = {}) {
  const init = { method: opts.method || 'GET', headers: {}, credentials: 'same-origin' };
  if (opts.body !== undefined) { init.body = JSON.stringify(opts.body); init.headers['Content-Type'] = 'application/json'; }
  const idempotent = init.method === 'GET';
  for (let attempt = 0; ; attempt++) {
    const ctl = new AbortController(); const to = setTimeout(() => ctl.abort(), 110000); init.signal = ctl.signal;
    let r;
    try { r = await fetch('api/v1/' + path, init); }
    catch (e) {
      clearTimeout(to);
      if (idempotent && attempt < 2) { await sleep(600 * 2 ** attempt); continue; }
      const err = new Error(e.name === 'AbortError' ? 'The request timed out.' : 'Lost connection to OCILens (network error, or a proxy/ingress timeout in front of it).');
      err.network = true; throw err;
    }
    clearTimeout(to);
    if (idempotent && [502, 503, 504].includes(r.status) && attempt < 2) { await sleep(600 * 2 ** attempt); continue; }
    let j = null; try { j = await r.json(); } catch { /* empty */ }
    if (!r.ok) { const e = new Error((j && j.error) || r.statusText); e.status = r.status; e.body = j; throw e; }
    return j;
  }
}
function toast(msg, err) { const t = h('div', { class: 'toast' + (err ? ' err' : '') }, msg); document.body.append(t); setTimeout(() => t.remove(), err ? 7000 : 2800); }
async function copy(text) { try { await navigator.clipboard.writeText(text); toast('Copied'); } catch { toast('Copy failed — select and copy manually', true); } }

// ---------- routing ----------
function go(reg, path) { const hash = '#/' + encodeURIComponent(reg) + (path ? '/' + segs(path) : ''); if (location.hash === hash) route(); else location.hash = hash; }
async function route() {
  clearTimeout(S.statsTimer); S.statsTimer = null; S.enter = true;
  const pal = $('.pal'); if (pal && pal._close) pal._close();
  let raw; try { raw = decodeURIComponent(location.hash.replace(/^#\/?/, '')); } catch { location.hash = '#/'; return; }
  if (!raw) { S.home = true; S.reg = null; S.path = ''; S.drawer = null; S.loadToken++; render(); loadStats(); return; }
  S.home = false;
  const parts = raw.split('/');
  const reg = parts.shift();
  const path = parts.join('/');
  if (!S.cfg.registries.some(r => r.id === reg)) { location.hash = '#/'; return; }
  if (reg !== S.reg || !S.tree) { S.reg = reg; S.tree = null; S.expanded = new Set(); await loadTree(); }
  S.path = path; S.sel = new Set(); S.tags = []; S.mans = null; S.manMap = {}; S.view = 'tags'; S.filter = ''; S.drawer = null; S.show = SHOW_STEP; S.loadToken++; S.tagLoader = S.manLoader = null;
  expandTo(path); render();
  const n = findNode(path);
  if (n && n.isRepo) loadRepo(); else { loadCounts(); loadSizes(); }
}
function expandTo(path) { const p = path.split('/'); for (let i = 1; i < p.length; i++) S.expanded.add(p.slice(0, i).join('/')); }
function findNode(path) { if (!path) return S.tree; let n = S.tree; for (const p of path.split('/')) { n = n && (n.children || []).find(c => c.name === p); if (!n) return null; } return n; }

async function loadTree(refresh) {
  if (refresh) { S.tagCounts = {}; S.sizes = {}; S.folderSizes = {}; S.regStorage = {}; }
  S.loading = true; render();
  try { const r = await api(`registries/${encodeURIComponent(S.reg)}/tree${refresh ? '?refresh=1' : ''}`); S.tree = r.tree; }
  catch (e) { S.tree = { children: [], count: 0 }; S.error = e.message; toast('Loading repositories failed: ' + e.message, true); }
  S.loading = false; render();
  if (refresh) { loadCounts(); loadSizes(); }
}
// Listings stream in bounded pages (the server caps each page by count and time),
// so even repositories with a huge number of tags never need one long request.
let renderTimer = null;
function scheduleRender() { if (renderTimer) return; renderTimer = setTimeout(() => { renderTimer = null; render(); }, 250); }

function newLoader(kind) { return { kind, cursor: '', n: 0, state: 'idle', err: null }; }
async function runLoader(L) {
  const token = S.loadToken, repo = S.path, reg = S.reg;
  L.state = 'loading'; L.err = null; render();
  try {
    do {
      let r, tries = 0;
      for (;;) {
        try { r = await api(`registries/${encodeURIComponent(reg)}/repositories/${segs(repo)}/${L.kind}?limit=${PAGE}${L.cursor ? '&cursor=' + encodeURIComponent(L.cursor) : ''}`); break; }
        catch (e) { if (e.status && e.status < 500 || ++tries > 3) throw e; await sleep(800 * tries); if (S.loadToken !== token || L.state !== 'loading') return; }
      }
      if (S.loadToken !== token) return;            // navigated away
      if (L.kind === 'tags') S.tags.push(...r.tags);
      else { S.mans = (S.mans || []).concat(r.manifests); for (const m of r.manifests) S.manMap[m.digest] = m; }
      L.n += (r.tags || r.manifests).length; L.cursor = r.nextCursor || '';
      if (L.state !== 'loading') { render(); return; } // stopped by the user
      scheduleRender();
    } while (L.cursor);
    L.state = 'done';
  } catch (e) { if (S.loadToken !== token) return; L.state = 'error'; L.err = e.message; }
  if (S.loadToken === token) render();
}
function startTags() {
  S.tags = []; S.manMap = {}; S.mans = null; S.manLoader = null; S.error = null;
  S.tagLoader = newLoader('tags');
  runLoader(S.tagLoader).then(maybeLoadSizes);
}
function maybeLoadSizes() {
  const L = S.tagLoader, r = curReg();
  if (!r || !r.capabilities.manifestListing || S.manLoader || !L || L.state !== 'done') return;
  if (S.tags.length <= SIZES_AUTO_MAX) startManifests();
}
function startManifests() { S.manLoader = newLoader('manifests'); S.mans = []; runLoader(S.manLoader); }
async function loadRepo() { S.loadToken++; startTags(); }

// ---------- rendering ----------
function render() {
  hideTip();
  const app = $('#app'); const keep = $('.content') ? $('.content').scrollTop : 0; const sb = $('.side') ? $('.side').scrollTop : 0;
  const focusId = document.activeElement && document.activeElement.id; const caret = document.activeElement && document.activeElement.selectionStart;
  if (!S.sel.size) S.bulkShown = false;
  app.replaceChildren(...[h('div', { class: 'app' }, topbar(), h('div', { class: 'main' }, sidebar(), h('div', { class: 'content' + (S.home ? ' home' : '') }, h('div', { class: 'view' + (S.enter ? ' enter' : '') }, content())))), S.drawer ? drawer() : null].filter(Boolean));
  S.enter = false;
  if ($('.content')) $('.content').scrollTop = keep; if ($('.side')) $('.side').scrollTop = sb;
  if (focusId) { const el = document.getElementById(focusId); if (el) { el.focus(); try { el.setSelectionRange(caret, caret); } catch { /* n/a */ } } }
}

function topbar() {
  const r = S.reg && curReg();
  const sel = h('select', { id: 'regsel', class: 'pill-select', title: 'Switch registry', onchange: e => { if (e.target.value) go(e.target.value, ''); else location.hash = '#/'; } },
    [h('option', { value: '', selected: !S.reg }, 'All registries')].concat(S.cfg.registries.map(x => h('option', { value: x.id, selected: x.id === S.reg }, x.name))));
  const mac = /Mac|iPhone|iPad/.test(navigator.platform);
  return h('div', { class: 'top' },
    h('a', { class: 'brand', href: '#/', title: 'Overview' }, h('img', { src: 'favicon.svg', alt: '' }), S.cfg.title),
    sel, r ? h('span', { class: 'badge ' + (r.allowDelete ? 'rw' : 'ro'), title: r.allowDelete ? 'Deletes are enabled for this registry' : 'Deletes are disabled by server config' }, r.allowDelete ? 'READ-WRITE' : 'READ-ONLY') : null,
    r && r.requireConfirm ? h('span', { class: 'badge', title: 'Typed confirmation required before deleting' }, 'CONFIRM') : null,
    r ? h('span', { class: 'badge' }, r.type.toUpperCase()) : null,
    h('div', { class: 'spacer' }),
    h('button', { class: 'searchbtn', id: 'gsearch', title: 'Search repositories in all registries', onclick: openPalette }, icon('search'), h('span', { class: 't' }, 'Search repositories'), h('span', { class: 'kbd' }, mac ? '⌘K' : 'Ctrl K')),
    h('button', { class: 'btn icon ghost', title: 'Toggle theme', onclick: toggleTheme }, icon('moon')),
    S.cfg.authMode !== 'none' ? h('span', { class: 'muted', title: 'Signed in' }, S.cfg.user) : null);
}
function toggleTheme() { const t = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark'; document.documentElement.dataset.theme = t; localStorage.setItem('theme', t); }

function sidebar() {
  if (S.home) return h('div', { class: 'side' },
    h('div', { class: 'tree-row sel' }, h('span', { class: 'chev' }), icon('folder'), h('span', { class: 'name' }, 'Overview')),
    h('div', { class: 'side-h' }, 'Registries'),
    S.cfg.registries.map(r => h('div', { class: 'tree-row', onclick: () => go(r.id, ''), title: r.host }, h('span', { class: 'chev' }), icon('box'), h('span', { class: 'name' }, r.name), h('span', { class: 'badge ' + (r.allowDelete ? 'rw' : 'ro') }, r.allowDelete ? 'RW' : 'RO'))));
  const filt = h('div', { style: 'padding:0 10px 8px' }, h('input', { id: 'tfilter', type: 'search', style: 'width:100%', placeholder: 'Filter folders…', value: S.treeFilter, oninput: e => { S.treeFilter = e.target.value; render(); } }));
  const rows = [];
  const f = S.treeFilter.toLowerCase();
  const walk = (n, depth) => {
    for (const c of n.children || []) {
      if (f && !c.path.toLowerCase().includes(f)) { if (!(c.children || []).length) continue; }
      const kids = c.children || []; const open = f ? true : S.expanded.has(c.path);
      if (f && !subtreeMatches(c, f)) continue;
      rows.push(h('div', { class: 'tree-row' + (S.path === c.path ? ' sel' : ''), style: `padding-left:${10 + depth * 14}px`, title: c.path,
        onclick: () => { if (kids.length && S.path === c.path) { S.expanded.has(c.path) ? S.expanded.delete(c.path) : S.expanded.add(c.path); render(); } else { if (kids.length) S.expanded.add(c.path); go(S.reg, c.path); } } },
        h('span', { class: 'chev' + (open ? ' open' : ''), onclick: ev => { if (!kids.length) return; ev.stopPropagation(); S.expanded.has(c.path) ? S.expanded.delete(c.path) : S.expanded.add(c.path); render(); } }, kids.length ? icon('chev') : null),
        icon(c.isRepo ? 'box' : 'folder'), h('span', { class: 'name' }, c.name), kids.length ? h('span', { class: 'cnt' }, c.count) : null));
      if (open && kids.length) walk(c, depth + 1);
    }
  };
  if (S.tree) walk(S.tree, 0);
  return h('div', { class: 'side' },
    h('div', { class: 'tree-row' + (S.path === '' ? ' sel' : ''), onclick: () => go(S.reg, '') }, h('span', { class: 'chev' }), icon('folder'), h('span', { class: 'name' }, curReg() ? curReg().name : ''), S.tree ? h('span', { class: 'cnt' }, S.tree.count) : null),
    filt, rows, S.loading && !S.tree ? h('div', { class: 'muted', style: 'padding:10px 22px' }, h('span', { class: 'spin' }), ' loading…') : null);
}
function subtreeMatches(n, f) { return n.path.toLowerCase().includes(f) || (n.children || []).some(c => subtreeMatches(c, f)); }

function crumbs() {
  const parts = S.path ? S.path.split('/') : []; const out = [h('a', { onclick: () => go(S.reg, '') }, curReg().name)];
  parts.forEach((p, i) => { out.push(h('span', { class: 'muted' }, '/')); const path = parts.slice(0, i + 1).join('/'); out.push(i === parts.length - 1 ? h('b', {}, p) : h('a', { onclick: () => go(S.reg, path) }, p)); });
  return h('div', { class: 'crumbs' }, out);
}

function content() {
  if (S.home) return dashboard();
  if (!S.reg) return h('div', { class: 'empty' }, 'No registries configured.');
  if (S.error && !S.tree) return h('div', {}, crumbs(), h('div', { class: 'note err' }, S.error));
  const n = findNode(S.path);
  if (!S.tree) return skeleton();
  if (!n) return h('div', {}, crumbs(), h('div', { class: 'empty' }, 'Nothing at this path. It may have been deleted.'));
  if (n.isRepo) return repoView(n);
  return folderView(n);
}

// Tag counts for the repository tiles on a folder page: fetched in the background in small
// batches and filled in as they arrive (ACR only; generic OCI cannot report counts cheaply).
const ckey = (reg, repo) => reg + '\u0000' + repo;
async function loadCounts() {
  const r = S.reg && curReg(), n = S.tree && findNode(S.path);
  if (!r || !r.capabilities.repoStats || !n || n.isRepo) return;
  const token = S.loadToken, reg = S.reg;
  const todo = (n.children || []).filter(c => c.isRepo && !(ckey(reg, c.path) in S.tagCounts)).map(c => c.path);
  for (let i = 0; i < todo.length; i += 25) {
    if (S.loadToken !== token) return;
    const batch = todo.slice(i, i + 25);
    try {
      const res = await api(`registries/${encodeURIComponent(reg)}/tag-counts?` + batch.map(x => 'repo=' + encodeURIComponent(x)).join('&'));
      if (S.loadToken !== token) return;
      for (const x of batch) S.tagCounts[ckey(reg, x)] = x in res.counts ? res.counts[x] : null;  // null: unreadable
    } catch { for (const x of batch) S.tagCounts[ckey(reg, x)] = null; }
    scheduleRender();
  }
}
// Image sizes for a folder page: repository tiles are computed on demand (cached on the server;
// slow ones come back as pending and are asked for again), folder tiles and the page total
// are summed from the last dashboard collection.
async function loadSizes() {
  const r = S.reg && curReg(), n = S.tree && findNode(S.path);
  if (!r || !r.sizes || !n || n.isRepo) return;
  const token = S.loadToken, reg = S.reg, base = `registries/${encodeURIComponent(reg)}/sizes?`, kids = n.children || [];
  let folders = [S.path, ...kids.filter(c => !c.isRepo).map(c => c.path)].filter(f => !(ckey(reg, f) in S.folderSizes));
  let repos = kids.filter(c => c.isRepo && !(ckey(reg, c.path) in S.sizes)).map(c => c.path);
  for (let tries = 0; (folders.length || repos.length) && tries < 40; tries++) {
    if (tries) await sleep(3000);
    const nextF = tries % 5 ? folders : [], nextR = [];  // folder sums: ask every 15 s until a collection has them
    for (let i = 0; i < (tries % 5 ? 0 : folders.length); i += 50) {
      const batch = folders.slice(i, i + 50);
      try {
        const res = await api(base + batch.map(f => 'folder=' + encodeURIComponent(f)).join('&'));
        if (S.loadToken !== token) return;
        if (res.storage != null) S.regStorage[reg] = res.storage;
        for (const f of batch) if (res.folders[f]) S.folderSizes[ckey(reg, f)] = res.folders[f]; else nextF.push(f);  // not collected yet
      } catch { if (S.loadToken !== token) return; }
      scheduleRender();
    }
    for (let i = 0; i < repos.length; i += 25) {
      const batch = repos.slice(i, i + 25);
      try {
        const res = await api(base + batch.map(x => 'repo=' + encodeURIComponent(x)).join('&'));
        if (S.loadToken !== token) return;
        for (const x of batch) {
          if (x in res.sizes) S.sizes[ckey(reg, x)] = res.sizes[x];
          else if (res.pending.includes(x)) nextR.push(x);
          else S.sizes[ckey(reg, x)] = null;  // unreadable
        }
      } catch { if (S.loadToken !== token) return; for (const x of batch) S.sizes[ckey(reg, x)] = null; }
      scheduleRender();
    }
    folders = nextF; repos = nextR;
  }
}
// Shown size for a folder sum ({size, unknown}): a lower bound when some repositories were unreadable.
const folderSizeText = f => (f.unknown ? '≥ ' : '') + sizeText(f.size);
const sizeTitle = 'Image size: the sum of compressed image sizes. Layers shared between images are counted once per image, so registry storage is usually smaller.';
const storageTitle = 'Storage used, as reported by the Azure management API (the figure the Azure portal shows): each layer counted once. For a geo-replicated registry, the home region.';
function tileCount(c) {
  const r = curReg(), nested = (c.children || []).length;
  if (!c.isRepo) {
    const f = S.folderSizes[ckey(S.reg, c.path)];
    return `${c.count.toLocaleString()} repositor${c.count === 1 ? 'y' : 'ies'}` + (f ? ' · ' + folderSizeText(f) : '');
  }
  const v = S.tagCounts[ckey(S.reg, c.path)], suffix = nested ? ` · ${c.count - 1} nested` : '';
  const z = S.sizes[ckey(S.reg, c.path)], size = r.sizes && z != null ? ' · ' + sizeText(z) : '';
  if (!r.capabilities.repoStats) return 'repository' + suffix;
  if (v === undefined) return [h('span', { class: 'skel', style: 'display:inline-block;width:64px;height:12px;vertical-align:-1px' }), suffix];
  return (v === null ? 'repository' : `${v.toLocaleString()} tag${v === 1 ? '' : 's'}`) + size + suffix;
}
function skeleton() {
  return h('div', {}, h('div', { class: 'skel', style: 'height:14px;width:180px;margin-bottom:16px' }), h('div', { class: 'skel', style: 'height:38px;width:min(420px,70%);margin-bottom:28px' }),
    [0, 1, 2, 3, 4, 5].map(i => h('div', { class: 'skel', style: `height:44px;margin:10px 0;opacity:${1 - i * .13}` })));
}
function folderView(n) {
  const kids = n.children || [];
  return h('div', {}, crumbs(), h('h1', {}, S.path ? S.path.split('/').pop() : curReg().name),
    h('div', { class: 'sub' }, `${n.count.toLocaleString()} repositor${n.count === 1 ? 'y' : 'ies'}`,
      !S.path && S.regStorage[S.reg] != null ? h('span', { title: storageTitle }, '· ' + sizeText(S.regStorage[S.reg]) + ' storage used') : null,
      S.folderSizes[ckey(S.reg, S.path)] ? h('span', { title: sizeTitle }, '· ' + folderSizeText(S.folderSizes[ckey(S.reg, S.path)]) + ' image size') : null, h('button', { class: 'btn ghost', onclick: () => loadTree(true) }, icon('refresh'), 'Refresh')),
    kids.length ? h('div', { class: 'tiles' }, kids.map(c => h('button', { class: 'tile', onclick: () => { if ((c.children || []).length) S.expanded.add(c.path); go(S.reg, c.path); } },
      icon(c.isRepo ? 'box' : 'folder'), h('div', { class: 'n' }, c.name),
      h('div', { class: 'c', title: curReg().sizes ? sizeTitle : null }, tileCount(c))))) : h('div', { class: 'empty' }, 'Empty.'));
}

// ----- repository view -----
function enrich(t) { const m = S.manMap[t.digest]; return m ? { ...t, size: m.size, os: m.os, architecture: m.architecture, multiArch: /index|manifest\.list/.test(m.mediaType || '') } : t; }
function visibleTags() {
  const f = S.filter.toLowerCase(); let t = S.tags.filter(x => !f || x.name.toLowerCase().includes(f) || x.digest.includes(f)).map(enrich);
  const k = { name: x => x.name.toLowerCase(), size: x => x.size || 0, created: x => x.createdAt || '', updated: x => x.updatedAt || '' }[S.sort];
  const dir = S.order === 'asc' ? 1 : -1;
  return t.sort((a, b) => (k(a) > k(b) ? 1 : k(a) < k(b) ? -1 : 0) * dir);
}
function visibleMans() {
  const f = S.filter.toLowerCase();
  return (S.mans || []).filter(m => (!S.untaggedOnly || !m.tags.length) && (!f || m.digest.includes(f) || m.tags.some(t => t.toLowerCase().includes(f))))
    .sort((a, b) => ((a.createdAt || '') < (b.createdAt || '') ? 1 : -1));
}
const pullBase = () => `${curReg().host}/${S.path}`;

function repoView() {
  const r = curReg(), cap = r.capabilities, isTags = S.view === 'tags';
  const rows = isTags ? visibleTags() : visibleMans(); const key = isTags ? (x => x.name) : (x => x.digest);
  const allSel = rows.length && rows.every(x => S.sel.has(key(x)));
  const hdr = (label, col, cls) => h('th', { class: (cls || '') + ' sortable', onclick: () => { if (S.sort === col) S.order = S.order === 'asc' ? 'desc' : 'asc'; else { S.sort = col; S.order = col === 'name' ? 'asc' : 'desc'; } render(); } }, label + (S.sort === col ? (S.order === 'asc' ? ' ▲' : ' ▼') : ''));
  const lockableOK = r.allowDelete && cap.lock;
  return h('div', {}, crumbs(), h('h1', {}, S.path),
    h('div', { class: 'sub' }, isTags ? `${S.tags.length.toLocaleString()}${partial(S.tagLoader)} tag${S.tags.length === 1 ? '' : 's'}` : `${(S.mans || []).length.toLocaleString()}${partial(S.manLoader)} manifests`, !isTags && S.mans ? ` · ${S.mans.filter(m => !m.tags.length).length.toLocaleString()} untagged` : ''),
    loaderBanner(isTags ? S.tagLoader : S.manLoader, isTags ? 'tags' : 'manifests'),
    isTags ? sizesBanner() : null,
    cap.manifestListing ? h('div', { style: 'margin-top:20px' }, h('div', { class: 'seg', role: 'tablist' }, ['tags', 'manifests'].map(v => h('button', { role: 'tab', class: S.view === v ? 'on' : '', onclick: () => { S.view = v; S.sel = new Set(); S.filter = ''; S.show = SHOW_STEP; if (v === 'manifests' && !S.manLoader) startManifests(); else render(); } }, v === 'tags' ? 'Tags' : 'All manifests (incl. untagged)')))) : null,
    h('div', { class: 'toolbar' },
      h('input', { id: 'rfilter', type: 'search', placeholder: isTags ? 'Filter tags or digest…' : 'Filter tag or digest…', value: S.filter, oninput: e => { S.filter = e.target.value; S.show = SHOW_STEP; render(); } }),
      !isTags ? h('label', { class: 'row', style: 'margin:0' }, h('input', { type: 'checkbox', checked: S.untaggedOnly, onchange: e => { S.untaggedOnly = e.target.checked; render(); } }), 'Untagged only') : null,
      h('div', { class: 'spacer' }),
      r.allowDelete ? h('button', { class: 'btn', onclick: smartSelect, title: 'Select by age, count or pattern' }, icon('wand'), 'Smart select') : null,
      h('button', { class: 'btn', onclick: () => { const v = S.view; loadRepo(); if (v === 'manifests') startManifests(); } }, icon('refresh'), 'Refresh')),
    S.sel.size ? bulkBar(lockableOK, isTags) : null,
    S.error ? h('div', { class: 'note err' }, S.error) : null,
    rows.length ? h('table', {}, h('thead', {}, h('tr', {},
      h('th', { style: 'width:30px' }, r.allowDelete || lockableOK ? h('input', { type: 'checkbox', checked: !!allSel, title: 'Select all matching rows (including those not yet shown)', onchange: e => { rows.forEach(x => e.target.checked ? S.sel.add(key(x)) : S.sel.delete(key(x))); render(); } }) : null),
      isTags ? [hdr('Tag', 'name'), h('th', {}, 'Digest'), h('th', {}, 'Platform'), hdr('Size', 'size', 'num'), hdr('Created', 'created'), hdr('Updated', 'updated'), h('th', {}, 'State'), h('th', {})]
        : [h('th', {}, 'Digest'), h('th', {}, 'Tags'), h('th', {}, 'Platform'), h('th', { class: 'num' }, 'Size'), h('th', {}, 'Created'), h('th', {}, 'State'), h('th', {})])),
      h('tbody', {}, rows.slice(0, S.show).map(x => isTags ? tagRow(x, r) : manRow(x, r)))) : (loaderBusy(isTags ? S.tagLoader : S.manLoader) ? null : h('div', { class: 'empty' }, S.filter ? 'No matches.' : 'Nothing here.')),
    rows.length > S.show ? h('div', { class: 'row', style: 'justify-content:center' }, h('span', { class: 'muted' }, `Showing ${S.show.toLocaleString()} of ${rows.length.toLocaleString()}`), h('button', { class: 'btn', onclick: () => { S.show += SHOW_STEP; render(); } }, `Show ${SHOW_STEP} more`), h('button', { class: 'btn', onclick: () => { S.show = rows.length; render(); } }, 'Show all'), h('span', { class: 'muted' }, 'Use the filter to narrow down. Select-all and Smart select act on all matches, not just the visible rows.')) : null);
}
const partial = L => (L && L.state !== 'done' && L.state !== 'idle') ? '+' : '';
const loaderBusy = L => !!L && (L.state === 'loading' || L.state === 'idle');
function loaderBanner(L, noun) {
  if (!L || L.state === 'done') return null;
  if (L.state === 'loading' || L.state === 'idle') return h('div', { class: 'note info' }, h('span', { class: 'spin' }), `Loaded ${L.n.toLocaleString()} ${noun} so far (newest first) — large repositories load in the background.`, h('div', { class: 'spacer' }), h('button', { class: 'btn', onclick: () => { L.state = 'stopped'; render(); } }, 'Stop'));
  if (L.state === 'stopped') return h('div', { class: 'note' }, `Stopped: showing the first ${L.n.toLocaleString()} ${noun}. `, h('button', { class: 'link', onclick: () => runLoader(L) }, 'Load more'));
  return h('div', { class: 'note err' }, `Loading stopped after ${L.n.toLocaleString()} ${noun}: ${L.err} `, h('button', { class: 'link', onclick: () => runLoader(L) }, 'Resume'));
}
function sizesBanner() {
  const r = curReg(), L = S.tagLoader;
  if (!r.capabilities.manifestListing || !L || L.state !== 'done' || S.manLoader) return null;
  return h('div', { class: 'note' }, `Size and platform columns are not loaded for repositories above ${SIZES_AUTO_MAX.toLocaleString()} tags (it costs one extra API pass). `, h('button', { class: 'link', onclick: startManifests }, 'Load sizes & platforms'));
}
function platform(x) { return x.multiArch ? h('span', { class: 'badge' }, 'multi-arch') : (x.os || x.architecture) ? `${x.os || '?'}/${x.architecture || '?'}` : h('span', { class: 'muted' }, '—'); }
function stateCell(x) { return h('span', {}, x.locked ? h('span', { class: 'badge lock', title: 'deleteEnabled/writeEnabled is false' }, '🔒 locked') : null, x.signed ? h('span', { class: 'badge good' }, 'signed') : null); }
function chk(key) { if (!curReg().allowDelete) return h('td', {}); return h('td', {}, h('input', { type: 'checkbox', checked: S.sel.has(key), onchange: e => { e.target.checked ? S.sel.add(key) : S.sel.delete(key); render(); } })); }
function tagRow(t, r) {
  return h('tr', { class: S.sel.has(t.name) ? 'checked' : '' }, chk(t.name),
    h('td', {}, h('button', { class: 'link', onclick: () => openDrawer(t.name, t) }, t.name)),
    h('td', { class: 'mono' }, h('span', { title: t.digest }, shortDigest(t.digest)), ' ', h('button', { class: 'btn ghost icon rowact', title: 'Copy digest', onclick: () => copy(t.digest) }, icon('copy'))),
    h('td', {}, platform(t)), h('td', { class: 'num' }, fmtSize(t.size)), h('td', {}, when(t.createdAt)), h('td', {}, when(t.updatedAt)), h('td', {}, stateCell(t)),
    h('td', {}, h('button', { class: 'btn ghost icon rowact', title: 'Copy docker pull', onclick: () => copy(`docker pull ${pullBase()}:${t.name}`) }, icon('copy'))));
}
function manRow(m, r) {
  return h('tr', { class: S.sel.has(m.digest) ? 'checked' : '' }, chk(m.digest),
    h('td', { class: 'mono' }, h('button', { class: 'link mono', title: m.digest, onclick: () => openDrawer(m.digest, m) }, shortDigest(m.digest))),
    h('td', {}, m.tags.length ? m.tags.map(t => h('span', { class: 'chip' }, t)) : h('span', { class: 'badge rw' }, 'untagged')),
    h('td', {}, platform(m)), h('td', { class: 'num' }, fmtSize(m.size)), h('td', {}, when(m.createdAt)), h('td', {}, stateCell(m)),
    h('td', {}, h('button', { class: 'btn ghost icon rowact', title: 'Copy docker pull', onclick: () => copy(`docker pull ${pullBase()}@${m.digest}`) }, icon('copy'))));
}
function bulkBar(lockable, isTags) {
  const r = curReg(), first = !S.bulkShown; S.bulkShown = true;
  return h('div', { class: 'bulk' + (first ? ' in' : ''), role: 'toolbar', 'aria-label': 'Selection actions' }, h('b', {}, `${S.sel.size} selected`),
    r.allowDelete ? h('button', { class: 'btn danger', onclick: () => deleteDialog(isTags ? 'untag' : 'manifest') }, icon('trash'), 'Delete…') : h('span', { class: 'muted' }, 'registry is read-only'),
    lockable ? [h('button', { class: 'btn', onclick: () => doLock(true) }, icon('lock'), 'Lock'), h('button', { class: 'btn', onclick: () => doLock(false) }, icon('unlock'), 'Unlock')] : null,
    h('button', { class: 'btn ghost', onclick: () => { S.sel = new Set(); render(); } }, 'Clear'));
}
const selItems = () => [...S.sel].map(k => S.view === 'tags' ? { tag: k } : { digest: k });

// ----- modals -----
function modal(title, body, foot) {
  const close = () => ov.remove();
  const ov = h('div', { class: 'overlay', onmousedown: e => { if (e.target === ov) close(); } }, h('div', { class: 'modal', role: 'dialog', 'aria-label': title }, h('h2', {}, title), h('div', { class: 'body' }, body), h('div', { class: 'foot' }, foot(close))));
  document.body.append(ov); document.addEventListener('keydown', function esc(e) { if (e.key === 'Escape') { ov.remove(); document.removeEventListener('keydown', esc); } });
  return { close, el: ov };
}

// Big selections go in small sequential batches: each request stays short
// (no proxy/ingress timeouts), the UI can show progress, and the server's
// per-request item cap is never hit.
const BATCH = 200;
async function bulk(reg, repo, items, mode, dryRun, confirm, onProgress) {
  const results = [], summary = {};
  // A tag whose manifest an earlier batch deleted (shared with another selected
  // tag) comes back as "no longer exists": it is gone as asked, so count it ok.
  const gone = new Set(), digestOf = Object.fromEntries(S.tags.map(t => [t.name, t.digest]));
  for (let i = 0; i < items.length; i += BATCH) {
    const res = await api(`registries/${encodeURIComponent(reg)}/repositories/${segs(repo)}/bulk-delete`, { method: 'POST', body: { dryRun, confirm, items: items.slice(i, i + BATCH).map(x => ({ ...x, mode })) } });
    const sum = res.summary || {};
    if (!dryRun && mode === 'manifest') for (const x of res.results) {
      if (x.status === 'ok' && x.digest) gone.add(x.digest);
      else if (x.status === 'skipped' && x.tag && gone.has(digestOf[x.tag])) { x.status = 'ok'; delete x.error; sum.skipped--; sum.ok = (sum.ok || 0) + 1; if (!sum.skipped) delete sum.skipped; }
    }
    results.push(...res.results); for (const [k, v] of Object.entries(sum)) summary[k] = (summary[k] || 0) + v;
    if (onProgress) onProgress(Math.min(i + BATCH, items.length), items.length);
  }
  return { results, summary };
}

async function deleteDialog(mode) {
  const r = curReg(), repo = S.path, items = selItems(), canUntag = S.view === 'tags' && r.capabilities.deleteTagOnly;
  const state = { mode: S.view === 'tags' ? (canUntag ? 'untag' : 'manifest') : 'manifest', plan: null, busy: false };
  const typed = h('input', { type: 'text', id: 'confirmtext', autocomplete: 'off', style: 'width:100%' });
  const bodyEl = h('div', {}); const goBtn = h('button', { class: 'btn danger' }, 'Delete');
  const need = r.requireConfirm ? repo : (items.length >= 10 ? 'delete' : null);
  async function plan() {
    state.plan = null; bodyEl.replaceChildren(h('span', { class: 'spin' }), ' checking…'); goBtn.disabled = true;
    try {
      const res = await bulk(S.reg, repo, items, state.mode, true, '', (d, t) => bodyEl.replaceChildren(h('span', { class: 'spin' }), ` checking ${d.toLocaleString()} / ${t.toLocaleString()}…`));
      state.plan = res.results; paint();
    } catch (e) { bodyEl.replaceChildren(h('div', { class: 'note err' }, e.message)); }
  }
  function paint() {
    const ok = state.plan.filter(p => p.status === 'planned'), skip = state.plan.filter(p => p.status !== 'planned');
    // The server sees one batch at a time: drop tags selected in other batches.
    const chosen = new Set(items.map(x => x.tag).filter(Boolean));
    const collateral = [...new Set(ok.flatMap(p => p.collateralTags || []))].filter(t => !chosen.has(t));
    bodyEl.replaceChildren(...[
      S.view === 'tags' ? h('div', { class: 'row' }, h('label', {}, h('input', { type: 'radio', name: 'm', checked: state.mode === 'untag', disabled: !canUntag, onchange: () => { state.mode = 'untag'; plan(); } }), 'Untag only (keep manifest)'),
        h('label', {}, h('input', { type: 'radio', name: 'm', checked: state.mode === 'manifest', onchange: () => { state.mode = 'manifest'; plan(); } }), 'Delete manifest (removes all its tags)')) : null,
      !canUntag && S.view === 'tags' ? h('div', { class: 'muted' }, 'This registry type deletes by manifest digest only.') : null,
      h('div', { class: 'list' }, ok.slice(0, 200).map(p => h('div', { class: 'mono' }, p.tag || p.digest)), ok.length > 200 ? h('div', { class: 'muted' }, `…and ${(ok.length - 200).toLocaleString()} more`) : null),
      collateral.length ? h('div', { class: 'note' }, `⚠ Also removes ${collateral.length} tag(s) that share these manifests but were not selected: ${collateral.slice(0, 12).join(', ')}${collateral.length > 12 ? '…' : ''}`) : null,
      ok.some(p => p.warning) ? h('div', { class: 'note' }, `⚠ ${ok.filter(p => p.warning).length} manifest(s) not yet checked against multi-arch image indexes (large repository, scan still running). They will be skipped unless the scan finishes first; retry shortly.`) : null,
      skip.length ? h('div', { class: 'note' }, `${skip.length} will be skipped: `, skip.slice(0, 5).map(p => `${p.tag || shortDigest(p.digest)} (${p.error})`).join('; '), skip.length > 5 ? '…' : '') : null,
      need ? h('div', {}, h('div', { class: 'muted' }, 'Type ', h('b', {}, need), ' to confirm:'), typed) : null].filter(Boolean));
    goBtn.disabled = !ok.length || !!need; if (need) typed.oninput = () => { goBtn.disabled = typed.value !== need || !ok.length; };
  }
  const m = modal(`Delete ${items.length} ${S.view === 'tags' ? 'tag' : 'manifest'}${items.length === 1 ? '' : 's'} from ${repo}`, bodyEl, close => [
    h('button', { class: 'btn', onclick: close }, 'Cancel'),
    (goBtn.onclick = async () => {
      goBtn.disabled = true; goBtn.textContent = 'Deleting…';
      try {
        const res = await bulk(S.reg, repo, items, state.mode, false, r.requireConfirm ? typed.value : '', (d, t) => { goBtn.textContent = `Deleting ${d.toLocaleString()} / ${t.toLocaleString()}…`; });
        close(); const s = res.summary; toast(`Deleted ${s.ok || 0}` + (s.skipped ? `, skipped ${s.skipped}` : '') + (s.failed ? `, failed ${s.failed}` : ''), !!s.failed);
        const bad = res.results.filter(x => x.status === 'failed'); if (bad.length) showFailures(bad);
        S.sel = new Set(); const v = S.view; loadRepo(); if (v === 'manifests') startManifests(); loadTree(true);
      } catch (e) { toast(e.message + ' — some items may already be deleted; refreshing.', true); close(); S.sel = new Set(); loadRepo(); loadTree(true); }
    }, goBtn)]);
  plan();
}
function showFailures(bad) { modal('Some deletions failed', h('div', { class: 'list', style: 'max-height:320px' }, bad.map(b => h('div', {}, h('b', { class: 'mono' }, b.tag || shortDigest(b.digest)), ' — ', b.error))), close => [h('button', { class: 'btn primary', onclick: close }, 'OK')]); }

async function doLock(locked) {
  try {
    const items = selItems(), results = [];
    for (let i = 0; i < items.length; i += BATCH) {
      const res = await api(`registries/${encodeURIComponent(S.reg)}/repositories/${segs(S.path)}/lock`, { method: 'POST', body: { locked, items: items.slice(i, i + BATCH) } });
      results.push(...res.results);
    }
    const bad = results.filter(x => x.status !== 'ok'); toast(`${locked ? 'Locked' : 'Unlocked'} ${results.length - bad.length}` + (bad.length ? `, ${bad.length} failed` : ''), !!bad.length);
    if (bad.length) showFailures(bad); { const v = S.view; loadRepo(); if (v === 'manifests') startManifests(); }
  } catch (e) { toast(e.message, true); }
}

function smartSelect() {
  const isTags = S.view === 'tags'; const src = isTags ? S.tags.map(enrich) : (S.mans || []); const L = isTags ? S.tagLoader : S.manLoader; const busy = loaderBusy(L);
  const o = h('input', { type: 'number', min: 0, placeholder: 'e.g. 30', style: 'width:90px' }), keep = h('input', { type: 'number', min: 0, placeholder: 'e.g. 10', style: 'width:90px' }), re = h('input', { type: 'text', placeholder: 'regex, e.g. ^pr-\\d+', style: 'width:210px' });
  const untag = h('input', { type: 'checkbox' }); const out = h('div', { class: 'muted' });
  const compute = () => {
    let rx = null; if (re.value) { try { rx = new RegExp(re.value); } catch { out.textContent = 'Invalid regex'; return null; } }
    const sorted = [...src].sort((a, b) => ((a.updatedAt || a.createdAt || '') < (b.updatedAt || b.createdAt || '') ? 1 : -1));
    const protectedKeys = new Set(sorted.slice(0, +keep.value || 0).map(x => isTags ? x.name : x.digest));
    const cut = o.value !== '' ? Date.now() - o.value * 864e5 : null;
    return sorted.filter(x => !x.locked && !protectedKeys.has(isTags ? x.name : x.digest)
      && (cut === null || (x.updatedAt || x.createdAt) && new Date(x.updatedAt || x.createdAt) < cut)
      && (!rx || (isTags ? rx.test(x.name) : x.tags.some(t => rx.test(t))))
      && (!untag.checked || (!isTags && !x.tags.length))).filter(x => o.value !== '' || keep.value !== '' || re.value || untag.checked);
  };
  const upd = () => { const m = compute(); if (m) out.textContent = `${m.length} match (locked items are never selected)`; };
  const warn = L && L.state !== 'done' ? h('div', { class: 'note' }, busy ? 'Still loading: stop the load first, or wait, so the matches are based on everything.' : `Based on the ${src.length.toLocaleString()} loaded so far only — the list is incomplete.`) : null;
  [o, keep, re].forEach(i => i.oninput = upd); untag.onchange = upd;
  modal('Smart select', h('div', {}, h('div', { class: 'row' }, 'Not updated in the last ', o, ' days'), h('div', { class: 'row' }, 'Always keep the newest ', keep), h('div', { class: 'row' }, 'Name matches ', re),
    !isTags ? h('label', { class: 'row' }, untag, 'Untagged manifests only') : null, warn, out, h('div', { class: 'muted' }, 'Conditions are combined with AND. Review the selection before deleting.')),
    close => [h('button', { class: 'btn', onclick: close }, 'Cancel'), h('button', { class: 'btn primary', disabled: busy, onclick: () => { const m = compute(); if (!m) return; S.sel = new Set(m.map(x => isTags ? x.name : x.digest)); close(); render(); } }, 'Select matches')]);
}

// ----- drawer -----
async function openDrawer(ref, row) {
  S.drawer = { ref, row, loading: true, stack: [] }; render();
  await loadDrawer(ref, row);
}
async function loadDrawer(ref, row) {
  const d = S.drawer; if (!d) return; d.ref = ref; d.row = row || d.row; d.loading = true; d.err = null; render();
  try { d.data = await api(`registries/${encodeURIComponent(S.reg)}/repositories/${segs(S.path)}/inspect?ref=${encodeURIComponent(ref)}`); } catch (e) { d.err = e.message; }
  d.loading = false; render();
}
function cmdLine(text) { return h('div', { class: 'cmd' }, h('code', {}, text), h('button', { class: 'btn ghost icon', onclick: () => copy(text), title: 'Copy' }, icon('copy'))); }
function drawer() {
  const d = S.drawer, m = d.data; const isDigest = d.ref.startsWith('sha');
  const ref = isDigest ? '@' + d.ref : ':' + d.ref;
  const body = [], first = !d.shown; d.shown = true;
  body.push(h('div', { style: 'display:flex;align-items:flex-start;gap:8px' }, h('div', { class: 'dtitle' }, S.path + (isDigest ? '@' + shortDigest(d.ref) : ':' + d.ref)), h('div', { class: 'spacer' }), h('button', { class: 'btn icon', title: 'Close (Esc)', onclick: closeDrawer }, icon('x'))));
  if (d.stack.length) body.push(h('button', { class: 'link', onclick: () => { const p = d.stack.pop(); loadDrawer(p); } }, '← back to image index'));
  body.push(h('h3', {}, 'Pull'), cmdLine(`docker pull ${pullBase()}${ref}`), cmdLine(`crane pull ${pullBase()}${ref} image.tar`));
  if (d.loading) body.push(h('div', { class: 'skel', style: 'height:90px;margin-top:20px' }), h('div', { class: 'skel', style: 'height:140px;margin-top:14px' }));
  if (d.err) body.push(h('div', { class: 'note err' }, d.err));
  if (m) {
    body.push(h('h3', {}, 'Summary'), h('dl', { class: 'kv' },
      h('dt', {}, 'Digest'), h('dd', { class: 'mono' }, m.digest, ' ', h('button', { class: 'btn ghost icon', onclick: () => copy(m.digest) }, icon('copy'))),
      h('dt', {}, 'Media type'), h('dd', { class: 'mono' }, m.mediaType), artifactKind(m) ? [h('dt', {}, 'Kind'), h('dd', {}, h('span', { class: 'badge ro' }, artifactKind(m)))] : null, m.artifactType ? [h('dt', {}, 'Artifact'), h('dd', { class: 'mono' }, m.artifactType)] : null,
      m.os ? [h('dt', {}, 'Platform'), h('dd', {}, `${m.os}/${m.architecture}`)] : null,
      h('dt', {}, 'Compressed size'), h('dd', {}, fmtSize(m.totalSize)), m.created ? [h('dt', {}, 'Built'), h('dd', {}, new Date(m.created).toLocaleString())] : null));
    if (artifactKind(m) === 'Helm chart') body.push(h('h3', {}, 'Helm'), cmdLine(isDigest ? `helm pull oci://${pullBase()}@${d.ref}` : `helm pull oci://${pullBase()} --version ${d.ref}`), cmdLine(isDigest ? `helm show values oci://${pullBase()}@${d.ref}` : `helm show values oci://${pullBase()} --version ${d.ref}`));
    if (m.manifests && m.manifests.length) {
      body.push(h('h3', {}, `Platforms (${m.manifests.length})`), h('div', { class: 'note' }, 'This is an image index. Deleting it by manifest removes the index; per-platform manifests are separate digests.'),
        h('table', {}, h('tbody', {}, m.manifests.map(x => h('tr', {}, h('td', {}, x.platform ? `${x.platform.os}/${x.platform.architecture}${x.platform.variant ? '/' + x.platform.variant : ''}` : (x.artifactType || 'artifact')),
          h('td', { class: 'mono' }, shortDigest(x.digest)), h('td', { class: 'num' }, fmtSize(x.size)), h('td', {}, h('button', { class: 'btn', onclick: () => { d.stack.push(d.ref); loadDrawer(x.digest); } }, 'Inspect')))))));
    }
    if (m.layers && m.layers.length) {
      const steps = (m.history || []).filter(x => !x.emptyLayer).map(x => x.createdBy);
      body.push(h('h3', {}, `Layers (${m.layers.length})`), h('table', {}, h('tbody', {}, m.layers.map((l, i) => h('tr', {}, h('td', { class: 'muted' }, i + 1),
        h('td', {}, h('div', { class: 'mono' }, shortDigest(l.digest)), steps[i] ? h('div', { class: 'layer-cmd' }, cleanStep(steps[i])) : null), h('td', { class: 'num' }, fmtSize(l.size)))))));
    }
    if (m.runtime) {
      const rt = m.runtime; const kv = [];
      const add = (k, v) => { if (v && v.length) kv.push(h('dt', {}, k), h('dd', { class: 'mono' }, Array.isArray(v) ? v.join(' ') : v)); };
      add('Entrypoint', rt.entrypoint); add('Cmd', rt.cmd); add('WorkingDir', rt.workingDir); add('User', rt.user); add('Ports', rt.exposedPorts);
      if (kv.length) body.push(h('h3', {}, 'Runtime'), h('dl', { class: 'kv' }, kv));
      if (rt.env && rt.env.length) body.push(h('h3', {}, 'Environment'), h('div', { class: 'note' }, 'Values are shown as stored in the image config. Do not put secrets in image ENV.'), h('pre', { class: 'raw' }, rt.env.join('\n')));
    }
    if (m.labels && Object.keys(m.labels).length) body.push(h('h3', {}, 'Labels'), h('dl', { class: 'kv' }, Object.entries(m.labels).flatMap(([k, v]) => [h('dt', { style: 'word-break:break-all' }, k), h('dd', {}, v)])));
    if (m.raw) { let pretty = m.raw; try { pretty = JSON.stringify(JSON.parse(m.raw), null, 2); } catch { /* keep raw */ } body.push(h('h3', {}, 'Raw manifest'), h('pre', { class: 'raw' }, pretty)); }
  }
  return h('div', {}, h('div', { class: 'scrim' + (first ? ' enter' : ''), onmousedown: closeDrawer }), h('div', { class: 'drawer' + (first ? ' enter' : ''), role: 'dialog', 'aria-label': 'Inspect ' + d.ref }, body));
}
function closeDrawer() { S.drawer = null; render(); }
// Recognisable non-image artifacts stored in OCI registries.
function artifactKind(m) {
  const t = (m.artifactType || '') + ' ' + ((m.config && m.config.mediaType) || '');
  if (/helm/.test(t)) return 'Helm chart';
  if (/sigstore|cosign|notary|signature/.test(t)) return 'Signature';
  if (/sbom|spdx|cyclonedx/.test(t)) return 'SBOM';
  if (/wasm/.test(t)) return 'Wasm module';
  return '';
}
function cleanStep(s) { return s.replace(/^\/bin\/sh -c #\(nop\)\s*/, '').replace(/^\/bin\/sh -c /, 'RUN ').replace(/\s+/g, ' ').slice(0, 400); }

// ----- overview dashboard -----
async function loadStats() {
  try { S.stats = await api('stats'); S.statsErr = null; } catch (e) { S.statsErr = e.message; }
  if (!S.home) return;
  render();
  if (S.stats && S.stats.totals.collecting > 0) { clearTimeout(S.statsTimer); S.statsTimer = setTimeout(loadStats, 2000); }  // poll only while collecting
}
async function refreshStats(registry) {
  try { S.stats = await api('stats/refresh', { method: 'POST', body: registry ? { registry } : undefined }); render(); clearTimeout(S.statsTimer); S.statsTimer = setTimeout(loadStats, 800); }
  catch (e) { toast(e.message, true); }
}
const num = n => (n || 0).toLocaleString();
const AGE_COLORS = ['var(--a0)', 'var(--a1)', 'var(--a2)', 'var(--a3)', 'var(--a4)', 'var(--a5)'];

function ageBar(age, labels) {
  const total = age.reduce((a, b) => a + b, 0);
  if (!total) return h('div', { class: 'agebar empty' }, h('span', { class: 'muted' }, 'no data'));
  return h('div', { class: 'agebar', role: 'img', 'aria-label': 'Repositories by age of last update: ' + age.map((n, i) => `${labels[i]}: ${n}`).join(', ') },
    age.map((n, i) => n ? h('span', { style: `flex:${n};background:${AGE_COLORS[i]}`, title: `${labels[i]}: ${num(n)} repositories` }) : null));
}
function repoTable(title, hint, rows, cols, tools) {
  return h('div', { class: 'panel' }, tools ? h('div', { style: 'display:flex;align-items:center;gap:12px' }, h('h3', { style: 'flex:1' }, title), tools) : h('h3', {}, title), hint ? h('div', { class: 'hint' }, hint) : null,
    rows.length ? h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Repository'), cols.map(c => h('th', { class: c.num ? 'num' : '' }, c.label)))),
      h('tbody', {}, rows.map(r => h('tr', {}, h('td', {}, h('span', { class: 'badge' }, regName(r.registry)), ' ', h('button', { class: 'link', title: r.repo, onclick: () => { expandTo(r.repo); go(r.registry, r.repo); } }, r.repo)),
        cols.map(c => h('td', { class: c.num ? 'num' : '' }, c.cell(r))))))) : h('div', { class: 'muted', style: 'padding:8px 0' }, 'Nothing to show.'));
}
const regName = id => (S.cfg.registries.find(r => r.id === id) || { name: id }).name;

function regCard(st) {
  const busy = st.state === 'collecting', pct = st.total ? Math.round(100 * st.done / st.total) : 0;
  return h('div', { class: 'card' },
    h('div', { class: 'card-head' }, h('div', {}, h('b', {}, st.name), h('div', { class: 'muted mono' }, st.host)),
      h('div', { style: 'display:flex;gap:6px;align-items:center' }, h('span', { class: 'badge' }, st.type.toUpperCase()), h('span', { class: 'badge ' + (st.allowDelete ? 'rw' : 'ro') }, st.allowDelete ? 'READ-WRITE' : 'READ-ONLY'))),
    st.state === 'error' ? h('div', { class: 'note err' }, st.error) : null,
    h('div', { class: 'card-nums' },
      h('div', {}, h('div', { class: 'n' }, st.state === 'idle' || (st.state === 'error' && !st.repos) ? '—' : num(st.repos || st.total)), h('div', { class: 'muted' }, 'repositories')),
      st.detail ? [h('div', {}, h('div', { class: 'n' }, st.state === 'idle' || st.state === 'error' && !st.tags ? '—' : num(st.tags)), h('div', { class: 'muted' }, 'tags')),
        h('div', {}, h('div', { class: 'n' }, st.state === 'idle' || st.state === 'error' && !st.manifests ? '—' : num(st.manifests)), h('div', { class: 'muted' }, 'manifests'))] : null,
      st.storage != null ? h('div', { title: storageTitle }, h('div', { class: 'n' }, sizeText(st.storage)), h('div', { class: 'muted' }, 'storage used')) : null,
      st.sizes && st.storage == null ? h('div', { title: sizeTitle }, h('div', { class: 'n' }, st.state !== 'done' && !st.size ? '—' : (st.sizeUnknown ? '≥ ' : '') + sizeText(st.size)), h('div', { class: 'muted' }, 'image size')) : null),
    st.sizes && st.storage != null && st.state === 'done' ? h('div', { class: 'muted', style: 'font-size:12.5px', title: sizeTitle }, `Image size ${(st.sizeUnknown ? '≥ ' : '') + sizeText(st.size)} (shared layers counted per image)`) : null,
    st.hasStorage && st.storageError && st.storage == null ? h('div', { class: 'muted', style: 'font-size:12.5px', title: st.storageError }, 'Storage used unavailable: ' + st.storageError) : null,
    !st.detail ? h('div', { class: 'muted', style: 'font-size:12.5px' }, st.type === 'ghcr' ? 'Repository names only here; open a repository for its tags and history.' : 'Generic OCI registries expose repository names only; tag and manifest counts need ACR.') : null,
    busy ? h('div', {}, h('div', { class: 'progress' }, h('span', { style: `width:${pct}%` })), h('div', { class: 'muted', style: 'font-size:12.5px' }, st.total ? `Reading repositories ${num(st.done)} / ${num(st.total)}` : 'Listing repositories…')) : null,
    st.detail && st.state === 'done' ? [ageBar(st.age, S.stats.ageLabels), h('div', { class: 'muted', style: 'font-size:12.5px' }, `${num(st.staleRepos)} stale (no update in ${S.stats.staleDays}+ days)`, st.failed ? ` · ${num(st.failed)} repositories unreadable` : '')] : null,
    h('div', { class: 'card-foot' }, h('span', { class: 'muted', style: 'font-size:12.5px' }, st.collectedAt ? 'Updated ' : st.state === 'idle' ? 'Not collected yet' : '', st.collectedAt ? when(st.collectedAt) : null),
      h('div', { class: 'spacer' }), h('button', { class: 'btn ghost', disabled: busy, onclick: () => refreshStats(st.id) }, icon('refresh'), 'Refresh'), h('button', { class: 'btn', onclick: () => go(st.id, '') }, 'Open')));
}

// Numbers count up once, then stay put: re-renders (polling) continue from the value last shown.
function countUp(key, value, fmt = num) {
  const el = h('span', { class: 'tnum' }), from = S.shown[key] || 0;
  if (from === value || REDUCED) { S.shown[key] = value; el.textContent = fmt(value); return el; }
  const tk = S.tk[key] = (S.tk[key] || 0) + 1, t0 = performance.now(), dur = 900;
  el.textContent = fmt(from);
  (function f(t) {
    if (S.tk[key] !== tk) return;
    const p = Math.min(1, (t - t0) / dur), v = Math.round(from + (value - from) * (1 - Math.pow(1 - p, 3)));
    S.shown[key] = v; el.textContent = fmt(v);
    if (p < 1) requestAnimationFrame(f);
  })(t0);
  return el;
}
function big(key, label, value, tone, sub, fmt) {
  return h('div', { class: 'big' + (tone ? ' ' + tone : '') }, h('div', { class: 'v' }, countUp(key, value, fmt)), h('div', { class: 'l' }, label), sub ? h('div', { class: 'muted', style: 'font-size:12.5px' }, sub) : null);
}

// Squarified treemap (Bruls et al.): lays items (sorted by weight, descending) into W×H.
function squarify(items, W, H) {
  const total = items.reduce((a, b) => a + b.w, 0), scale = W * H / total, out = [];
  let x = 0, y = 0, w = W, hh = H, row = [];
  const rest = items.map(i => ({ i, a: i.w * scale }));
  const worst = (r, side) => { const s = r.reduce((a, b) => a + b.a, 0); let mx = 0, mn = Infinity; for (const c of r) { mx = Math.max(mx, c.a); mn = Math.min(mn, c.a); } return Math.max(side * side * mx / (s * s), s * s / (side * side * mn)); };
  const lay = r => {
    const s = r.reduce((a, b) => a + b.a, 0);
    if (w >= hh) { const rw = s / hh; let yy = y; for (const c of r) { const rh = c.a / rw; out.push({ it: c.i, x, y: yy, w: rw, h: rh }); yy += rh; } x += rw; w -= rw; }
    else { const rh = s / w; let xx = x; for (const c of r) { const rw = c.a / rh; out.push({ it: c.i, x: xx, y, w: rw, h: rh }); xx += rw; } y += rh; hh -= rh; }
  };
  let k = 0;
  while (k < rest.length) {
    const side = Math.min(w, hh), nx = rest[k];
    if (!row.length || worst([...row, nx], side) <= worst(row, side)) { row.push(nx); k++; } else { lay(row); row = []; }
  }
  if (row.length) lay(row);
  return out;
}
function hideTip() { document.querySelectorAll('.maptip').forEach(e => e.remove()); }
function showTip(x, y, c) {
  hideTip();
  const t = h('div', { class: 'maptip dark-tip' }, h('b', {}, c.r), h('div', { class: 'muted' }, `${regName(c.reg)} · ${num(c.t)} tags`), h('div', { class: 'muted' }, c.a >= 0 ? 'Updated ' + S.stats.ageLabels[c.a] : 'Update time unknown'));
  document.body.append(t);
  const bw = t.offsetWidth, bh = t.offsetHeight;
  t.style.left = Math.max(8, Math.min(x + 16, innerWidth - bw - 8)) + 'px'; t.style.top = Math.max(8, Math.min(y + 16, innerHeight - bh - 8)) + 'px';
}
function fleetMap(st) {
  const regs = st.registries.filter(r => r.detail && r.map && r.map.length);
  if (!regs.length) return h('div', { class: 'empty', style: 'background:var(--panel)' }, st.totals.collecting ? 'Reading registries…' : 'The fleet map appears once tag counts are collected (ACR registries).');
  const sel = S.mapReg && regs.some(r => r.id === S.mapReg) ? S.mapReg : '';
  const src = regs.filter(r => !sel || r.id === sel);
  const cells = src.flatMap(r => r.map.map(c => ({ ...c, reg: r.id }))).sort((a, b) => b.t - a.t).slice(0, 400);
  const more = src.reduce((n, r) => n + r.repos, 0) - cells.length;
  const VW = 1000, VH = 430, light = [0, 1, 4, 5];
  const rects = squarify(cells.map(c => ({ ...c, w: Math.pow(Math.max(c.t, 1), .4) })), VW, VH);
  const map = h('div', { class: 'map', role: 'group', 'aria-label': 'Fleet map: repositories sized by tag count and coloured by age of last update' }, rects.map(r => {
    const c = r.it, bg = c.a >= 0 ? `var(--a${c.a})` : '#3b4652', fg = c.a >= 0 && !light.includes(c.a) || c.a < 0 ? '#eef2f6' : '#05161a';
    const label = r.w > 80 && r.h > 38, count = label && r.h > 60;
    return h('button', { class: 'cell', style: `left:${r.x / VW * 100}%;top:${r.y / VH * 100}%;width:${r.w / VW * 100}%;height:${r.h / VH * 100}%;color:${fg}`, 'aria-label': `${c.r}, ${c.t} tags`,
      onclick: () => { hideTip(); expandTo(c.r); go(c.reg, c.r); },
      onmousemove: e => showTip(e.clientX, e.clientY, c), onmouseleave: hideTip,
      onfocus: e => { const b = e.target.getBoundingClientRect(); showTip(b.left, b.top, c); }, onblur: hideTip },
      h('i', { style: `background:${bg}` }), label ? h('span', {}, c.r) : null, count ? h('em', {}, `${num(c.t)} tags`) : null);
  }));
  return h('div', {},
    h('div', { class: 'map-tools' }, h('div', { class: 'seg' }, [{ id: '', name: 'All registries' }, ...regs.map(r => ({ id: r.id, name: r.name }))].map(o => h('button', { class: o.id === sel ? 'on' : '', onclick: () => { S.mapReg = o.id; render(); } }, o.name)))),
    map,
    h('div', { class: 'legend' }, st.ageLabels.map((l, i) => h('span', {}, h('i', { style: `background:var(--a${i})` }), l)), h('span', {}, h('i', { style: 'background:#3b4652' }), 'unknown')),
    h('div', { class: 'mapnote' }, `Area reflects tag count (compressed so large repositories do not hide small ones), colour reflects age of last update. Showing the ${num(cells.length)} largest repositories${more > 0 ? `; ${num(more)} smaller ones are not drawn` : ''}.`));
}

function dashboard() {
  const st = S.stats;
  if (!st) return h('section', { class: 'band dark hero', style: 'min-height:70vh' }, h('div', { class: 'wrap' }, h('div', { class: 'eyebrow' }, 'Overview'),
    S.statsErr ? h('div', { class: 'note err' }, S.statsErr) : [h('div', { class: 'skel', style: 'height:56px;width:min(520px,80%);margin:10px 0 18px' }), h('div', { class: 'skel', style: 'height:20px;width:min(360px,60%)' }),
      h('div', { class: 'bigs' }, [0, 1, 2, 3].map(() => h('div', { class: 'big' }, h('div', { class: 'skel', style: 'height:56px;width:70%' }))))]));
  const t = st.totals, busy = t.collecting > 0, anyIdle = st.registries.some(r => r.state === 'idle');
  const last = st.registries.map(r => r.collectedAt).filter(Boolean).sort().pop();
  const n = `${t.registries} registr${t.registries === 1 ? 'y' : 'ies'}`;
  const status = busy ? [`Reading ${t.collecting} of ${n}… totals are partial until it finishes.`] : last ? [`${n}, ${t.writable} writable. Updated `, when(last), '.'] : [`${n} configured.`];
  const done = st.registries.filter(r => r.detail && r.state === 'done');
  const bySize = t.sizes && S.topBy === 'size';
  const sizedRegs = st.registries.filter(r => r.sizes || r.hasStorage).length;
  const storageSub = (t.storageRegs < sizedRegs ? `from Azure for ${t.storageRegs} of ${sizedRegs} registries · ` : 'from Azure · ') + `image size ${(t.sizeUnknown ? '≥ ' : '') + sizeText(t.size)}`;
  const sizeCol = t.sizes ? { label: 'Image size', num: true, cell: r => sizeText(r.size) } : null;
  return h('div', {},
    h('section', { class: 'band dark hero' }, h('div', { class: 'wrap' },
      h('div', { class: 'eyebrow' }, 'Overview'),
      h('div', { class: 'hero-top' }, h('div', { style: 'flex:1;min-width:280px' }, h('h1', {}, 'Every registry, one view.'), h('p', { class: 'lede' }, h('span', {}, busy ? h('span', { class: 'spin' }) : null, busy ? ' ' : null, status))),
        h('button', { class: 'btn' + (anyIdle && st.mode === 'manual' ? ' primary' : ''), disabled: busy, onclick: () => refreshStats() }, icon('refresh'), anyIdle && st.mode === 'manual' ? 'Collect statistics' : 'Refresh all')),
      st.mode === 'manual' && anyIdle ? h('div', { class: 'note', style: 'max-width:640px' }, 'Statistics collection is set to manual (server.stats: manual). Press “Collect statistics” to read the registries.') : null,
      S.statsErr ? h('div', { class: 'note err' }, S.statsErr) : null,
      t.errors ? h('div', { class: 'note err', style: 'max-width:640px' }, `${t.errors} registr${t.errors === 1 ? 'y' : 'ies'} could not be read. Details are on the cards below.`) : null,
      h('div', { class: 'bigs' }, big('repos', 'Repositories', t.repos), big('tags', 'Tags', t.tags), big('manifests', 'Manifests', t.manifests),
        t.storageRegs ? Object.assign(big('storage', 'Storage used', t.storage, 'size', storageSub, sizeText), { title: storageTitle })
          : t.sizes ? Object.assign(big('size', 'Image size', t.size, 'size', t.sizeUnknown ? `at least; ${num(t.sizeUnknown)} repositories unreadable` : 'shared layers counted per image', sizeText), { title: sizeTitle }) : null,
        big('stale', 'Stale repositories', t.staleRepos, t.staleRepos ? 'warn' : '', `no update in ${st.staleDays}+ days`)))),
    h('section', { class: 'band light' }, h('div', { class: 'wrap' },
      h('div', { class: 'sect-h' }, h('div', {}, h('h2', {}, 'Registries'), h('p', {}, 'Open one to browse, filter and clean up.'))),
      h('div', { class: 'cards' }, st.registries.map(regCard)))),
    h('section', { class: 'band dark' }, h('div', { class: 'wrap' },
      h('div', { class: 'sect-h' }, h('div', {}, h('h2', {}, 'Fleet map'), h('p', {}, 'Where the tags live, and how fresh they are. Select a block to open the repository.'))),
      fleetMap(st))),
    h('section', { class: 'band light' }, h('div', { class: 'wrap' },
      h('div', { class: 'sect-h' }, h('div', {}, h('h2', {}, 'Activity and cleanup'), h('p', {}, 'Age of the last push, largest repositories and what has gone quiet.'))),
      t.age.some(n => n) ? h('div', { class: 'panel' }, h('h3', {}, 'Repositories by age of last update'),
        h('div', { class: 'agerow' }, h('span', { class: 'agelabel' }, 'All registries'), ageBar(t.age, st.ageLabels), h('span', { class: 'muted num' }, num(t.age.reduce((a, b) => a + b, 0)))),
        done.map(r => h('div', { class: 'agerow' }, h('span', { class: 'agelabel', title: r.name }, r.name), ageBar(r.age, st.ageLabels), h('span', { class: 'muted num' }, num(r.age.reduce((a, b) => a + b, 0))))),
        h('div', { class: 'legend' }, st.ageLabels.map((l, i) => h('span', {}, h('i', { style: `background:${AGE_COLORS[i]}` }), `${l} (${num(t.age[i])})`)))) : null,
      h('div', { class: 'two' },
        repoTable('Largest repositories', bySize ? 'by image size' : 'by number of tags', bySize ? st.topSize : st.top, [{ label: 'Tags', num: true, cell: r => num(r.tags) }, sizeCol, sizeCol ? null : { label: 'Manifests', num: true, cell: r => num(r.manifests) }, { label: 'Updated', cell: r => when(r.updatedAt) }].filter(Boolean),
          t.sizes ? h('div', { class: 'seg' }, [['tags', 'Tags'], ['size', 'Size']].map(([k, l]) => h('button', { class: S.topBy === k ? 'on' : '', onclick: () => { S.topBy = k; render(); } }, l))) : null),
        repoTable('Recently updated', 'latest pushes across all registries', st.recent, [{ label: 'Tags', num: true, cell: r => num(r.tags) }, sizeCol, { label: 'Updated', cell: r => when(r.updatedAt) }].filter(Boolean))),
      repoTable('Cleanup candidates', `repositories not updated in ${st.staleDays}+ days, oldest first`, st.stale, [{ label: 'Tags', num: true, cell: r => num(r.tags) }, sizeCol, { label: 'Manifests', num: true, cell: r => num(r.manifests) }, { label: 'Last update', cell: r => when(r.updatedAt) }].filter(Boolean)))));
}

// ----- command palette -----
function openPalette() {
  const had = $('.pal'); if (had) { $('input', had).focus(); return; }
  let hits = [], idx = 0, seq = 0, note = '';
  const input = h('input', { type: 'search', placeholder: 'Search repositories across all registries…', autocomplete: 'off', spellcheck: 'false', 'aria-label': 'Search repositories' });
  const list = h('div', { class: 'palres', role: 'listbox' });
  const close = () => { ov.remove(); document.removeEventListener('keydown', onkey, true); };
  const choose = x => { close(); S.drawer = null; expandTo(x.repo); go(x.registry, x.repo); };
  const mark = () => { [...list.children].forEach((c, i) => c.classList.toggle('on', i === idx)); const c = list.children[idx]; if (c && c.scrollIntoView) c.scrollIntoView({ block: 'nearest' }); };
  const paint = () => {
    list.replaceChildren(...(hits.length ? hits.map((x, i) => h('div', { class: 'palitem' + (i === idx ? ' on' : ''), role: 'option', onmousemove: () => { if (idx !== i) { idx = i; mark(); } }, onclick: () => choose(x) },
      icon(x.repo ? 'box' : 'folder'), h('span', { class: 't' }, x.repo || x.label), h('span', { class: 'badge' }, regName(x.registry)))) : [h('div', { class: 'muted', style: 'padding:16px' }, note)]));
  };
  const home = () => { hits = S.cfg.registries.map(r => ({ registry: r.id, repo: '', label: 'Open ' + r.name })); idx = 0; note = ''; paint(); };
  const search = async () => {
    const q = input.value.trim(); if (q.length < 2) { home(); return; }
    const my = ++seq;
    try {
      const r = await api('search?q=' + encodeURIComponent(q)); if (my !== seq) return;
      hits = r.hits; idx = 0;
      const errs = Object.entries(r.errors || {}); note = hits.length ? '' : 'No repositories found' + (errs.length ? ` (${errs.map(([k, v]) => k + ': ' + v).join('; ')})` : '');
    } catch (e) { if (my !== seq) return; hits = []; note = e.message; }
    paint();
  };
  const onkey = e => {
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); close(); }
    else if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); if (hits.length) { idx = (idx + (e.key === 'ArrowDown' ? 1 : hits.length - 1)) % hits.length; mark(); } }
    else if (e.key === 'Enter' && hits[idx]) { e.preventDefault(); choose(hits[idx]); }
  };
  input.addEventListener('input', debounce(search, 180));
  const ov = h('div', { class: 'overlay pal', onmousedown: e => { if (e.target === ov) close(); } },
    h('div', { class: 'palbox', role: 'dialog', 'aria-label': 'Search' }, input, list, h('div', { class: 'palfoot' }, h('span', {}, '↑↓ navigate'), h('span', {}, '↵ open'), h('span', {}, 'esc close'))));
  ov._close = close; document.body.append(ov); document.addEventListener('keydown', onkey, true); home(); input.focus();
}
function debounce(fn, ms) { let t; return (...a) => { clearTimeout(t); t = setTimeout(() => fn(...a), ms); }; }

// ----- boot -----
(async function () {
  const t = localStorage.getItem('theme') || (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light'); document.documentElement.dataset.theme = t;
  try { S.cfg = await api('config/ui'); } catch (e) { $('#app').textContent = 'Failed to load configuration: ' + e.message; return; }
  document.title = S.cfg.title;
  window.addEventListener('hashchange', route);
  document.addEventListener('keydown', e => {
    const typing = /^(INPUT|SELECT|TEXTAREA)$/.test(document.activeElement && document.activeElement.tagName);
    if ((e.key === 'k' && (e.metaKey || e.ctrlKey)) || (e.key === '/' && !typing)) { e.preventDefault(); openPalette(); }
    else if (e.key === 'Escape' && S.drawer && !$('.overlay')) closeDrawer();
  });
  route();
})();
