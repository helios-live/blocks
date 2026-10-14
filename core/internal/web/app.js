'use strict';

// ---------- auth ----------
const params = new URLSearchParams(location.hash.slice(1));
const TOKEN = params.get('token') || '';
if (location.hash) history.replaceState(null, '', location.pathname);
const AUTH = { 'Authorization': 'Bearer ' + TOKEN, 'Content-Type': 'application/json' };

const $ = (id) => document.getElementById(id);
const scroll = $('scroll');
const streamEl = $('stream');
const input = $('input');
const sendBtn = $('sendBtn');
const composerBox = $('composerBox');

const DEFAULT_SETTINGS = {
  provider: 'openrouter',
  chatModel: 'anthropic/claude-sonnet-4.5', judgeModel: 'openai/gpt-4o-mini',
  claudeChatModel: 'sonnet', claudeJudgeModel: 'haiku',
  theme: 'system', nitro: false, mode: 'default',
};

const isClaude = () => state.settings.provider === 'claude';
const activeChatModel = () => (isClaude() ? state.settings.claudeChatModel : state.settings.chatModel);
// hasCredential reports whether the active provider can run a turn.
const hasCredential = () => (isClaude() ? !!state.settings.claudeToken : !!state.settings.apiKey);

// Permission modes, cycled with Shift+Tab. `warn` marks modes that loosen
// approvals so the chip can flag them in red.
const MODES = [
  { id: 'default', label: 'Normal', hint: 'Policy and judge decide; asks when unsure' },
  { id: 'acceptEdits', label: 'Accept edits', hint: 'Auto-approve file edits inside the project' },
  { id: 'plan', label: 'Plan', hint: 'Read-only: no edits or commands' },
  { id: 'bypass', label: 'Bypass', hint: 'Allow everything without asking', warn: true },
];

const state = {
  tabs: [],
  activeId: null,
  settings: Object.assign({}, DEFAULT_SETTINGS),
  words: [],
  // Provider model catalogue for the Settings pickers, for provider modelsFor.
  models: [],
  modelsFor: '',
  modelsLoaded: false,
  modelsError: '',
};

// ---------- theme ----------
// Applies the stored preference ('light' | 'dark' | 'system') to <html>,
// resolving 'system' against the OS setting and tracking live changes.
const themeMedia = window.matchMedia('(prefers-color-scheme: dark)');
// Cookie is a first-paint hint: unlike localStorage it survives the port
// changing every launch, so dark users don't get a white flash before /config.
function readThemeCookie() {
  const m = document.cookie.match(/(?:^|;\s*)blocks_theme=([^;]+)/);
  return m ? decodeURIComponent(m[1]) : '';
}
function applyTheme(pref) {
  const mode = pref || 'system';
  state.settings.theme = mode;
  const dark = mode === 'dark' || (mode === 'system' && themeMedia.matches);
  document.documentElement.dataset.theme = dark ? 'dark' : 'light';
  document.cookie = 'blocks_theme=' + encodeURIComponent(mode) + '; path=/; max-age=31536000; SameSite=Lax';
}
applyTheme(readThemeCookie() || 'system');
themeMedia.addEventListener('change', () => {
  if ((state.settings.theme || 'system') === 'system') applyTheme('system');
});

// ---------- bridge column resizing ----------
// Two drag handles in orchestrator mode: the bridge's left edge (chat ⇄
// subagents) and the board/rail seam (subagents ⇄ todo). Widths live in CSS
// vars on <body> and persist in a cookie (survives the per-launch port change,
// like the theme). Double-click a handle to reset it.
const BRIDGE_MIN_CHAT = 380, BRIDGE_MIN_BOARD = 260, RAIL_MIN = 180;
const bridgeLayout = (() => {
  try {
    const m = document.cookie.match(/(?:^|;\s*)blocks_layout=([^;]+)/);
    return m ? JSON.parse(decodeURIComponent(m[1])) || {} : {};
  } catch (_) { return {}; }
})();
function applyBridgeLayout() {
  const s = document.body.style;
  if (bridgeLayout.bridge) s.setProperty('--bridge-w', bridgeLayout.bridge + 'px');
  else s.removeProperty('--bridge-w');
  if (bridgeLayout.rail) s.setProperty('--rail-w', bridgeLayout.rail + 'px');
  else s.removeProperty('--rail-w');
}
function saveBridgeLayout() {
  document.cookie = 'blocks_layout=' + encodeURIComponent(JSON.stringify(bridgeLayout)) +
    '; path=/; max-age=31536000; SameSite=Lax';
}
function initBridgeResizers() {
  applyBridgeLayout();
  for (const h of document.querySelectorAll('.b-resizer')) {
    const kind = h.dataset.resize; // 'bridge' | 'rail'
    h.addEventListener('pointerdown', (e) => {
      if (e.button !== 0) return;
      e.preventDefault();
      const ws = document.getElementById('workspace');
      const bridge = document.getElementById('bridge');
      const rail = bridge.querySelector('.b-rail');
      h.setPointerCapture(e.pointerId);
      h.classList.add('dragging');
      document.body.classList.add('b-resizing');
      const move = (ev) => {
        if (kind === 'bridge') {
          const wr = ws.getBoundingClientRect();
          const railW = rail.getBoundingClientRect().width;
          const max = Math.max(0, wr.width - BRIDGE_MIN_CHAT);
          const min = Math.min(max, railW + BRIDGE_MIN_BOARD);
          bridgeLayout.bridge = Math.round(Math.min(max, Math.max(min, wr.right - ev.clientX)));
        } else {
          const br = bridge.getBoundingClientRect();
          const max = Math.max(RAIL_MIN, br.width - BRIDGE_MIN_BOARD);
          bridgeLayout.rail = Math.round(Math.min(max, Math.max(RAIL_MIN, br.right - ev.clientX)));
        }
        applyBridgeLayout();
      };
      const up = () => {
        h.removeEventListener('pointermove', move);
        h.removeEventListener('pointerup', up);
        h.removeEventListener('pointercancel', up);
        h.classList.remove('dragging');
        document.body.classList.remove('b-resizing');
        saveBridgeLayout();
      };
      h.addEventListener('pointermove', move);
      h.addEventListener('pointerup', up);
      h.addEventListener('pointercancel', up);
    });
    h.addEventListener('dblclick', () => {
      delete bridgeLayout[kind];
      applyBridgeLayout();
      saveBridgeLayout();
    });
  }
}
if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', initBridgeResizers);
else initBridgeResizers();

// ---------- helpers ----------
function uid() { return Math.random().toString(36).slice(2, 10); }
function api(path, body) {
  return fetch(path, { method: 'POST', headers: AUTH, body: JSON.stringify(body || {}) });
}
function apiGet(path) { return fetch(path, { headers: AUTH }); }
function basename(p) { return (p || '').split('/').filter(Boolean).pop() || ''; }
function activeTab() { return state.tabs.find((t) => t.id === state.activeId) || null; }
function tabBySession(sid) { return state.tabs.find((t) => t.sessionId === sid) || null; }
function esc(s) {
  return String(s == null ? '' : s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}

// Subsequence fuzzy match (like Sublime/VS Code): the query characters must
// appear in order, scoring consecutive and word-boundary runs higher. Returns
// a score (higher is better) or -1 for no match.
function fuzzyScore(query, text) {
  const q = (query || '').toLowerCase();
  const t = (text || '').toLowerCase();
  if (!q) return 0;
  let qi = 0, score = 0, streak = 0;
  for (let ti = 0; ti < t.length && qi < q.length; ti++) {
    if (t[ti] === q[qi]) {
      streak++;
      score += 1 + streak * 2;
      if (ti === 0 || /[\s/_.\-]/.test(t[ti - 1])) score += 6; // word boundary
      qi++;
    } else {
      streak = 0;
    }
  }
  if (qi < q.length) return -1;
  return score - t.length * 0.05; // slight preference for shorter fields
}
// Matches a session against a fuzzy query over title + project + root.
function fuzzySessionScore(q, s) {
  const fields = [s.title || '', basename(s.root || ''), s.root || ''];
  let best = -1;
  for (let i = 0; i < fields.length; i++) {
    const sc = fuzzyScore(q, fields[i]);
    if (sc > best) best = sc - i * 0.5; // title matches rank above root matches
  }
  return best;
}
function fuzzyProjectScore(q, p) {
  return Math.max(fuzzyScore(q, p.name || ''), fuzzyScore(q, basename(p.root || ''))) - 0.25;
}
// Ranks a catalogue model against a query over id + display name.
function fuzzyModelScore(q, m) {
  return Math.max(fuzzyScore(q, m.id || ''), fuzzyScore(q, m.name || ''));
}

// ---------- markdown ----------
// Input to inline() is already esc()'d, so attribute values only need quotes
// neutralised on top.
function attrQ(s) { return String(s).replace(/"/g, '&quot;'); }
// Images become placeholders; hydrateMedia() resolves their source after the
// HTML is in the DOM (local paths need an authenticated fetch).
function mdImage(src, alt) {
  return `<img class="md-img" data-src="${attrQ(src.trim())}" alt="${attrQ(alt || '')}">`;
}
function inline(s) {
  const imgs = [];
  const keep = (html) => { imgs.push(html); return `\u0000${imgs.length - 1}\u0000`; };
  return s
    // code spans first: nothing inside them is markup
    .replace(/`([^`]+)`/g, (_, c) => keep('<code>' + c + '</code>'))
    // ![alt](src "title") — pulled out before the link rule can eat it
    .replace(/!\[([^\]]*)\]\(\s*([^)\s]+)(?:\s+&quot;[^)]*&quot;|\s+"[^)]*")?\s*\)/g, (_, alt, src) => keep(mdImage(src, alt)))
    // raw <img src="..."> tags (models often emit these instead of markdown)
    .replace(/&lt;img\b([^]*?)\/?&gt;/gi, (m, attrs) => {
      const src = attrs.match(/\bsrc\s*=\s*["']([^"']+)["']/i);
      if (!src) return m;
      const alt = attrs.match(/\balt\s*=\s*["']([^"']*)["']/i);
      return keep(mdImage(src[1], alt ? alt[1] : ''));
    })
    .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
    .replace(/(^|[\s(])\*([^*\n]+)\*/g, '$1<em>$2</em>')
    .replace(/\[([^\]]+)\]\(([^)]+)\)/g, (_, t, href) => `<a href="${attrQ(href)}" target="_blank">${t}</a>`)
    .replace(/\u0000(\d+)\u0000/g, (_, i) => imgs[+i]);
}
// Fenced blocks in these languages render as a live, sandboxed preview.
const PREVIEW_LANGS = new Set(['html', 'htm', 'svg', 'xhtml']);
function splitRow(line) {
  let l = line.trim();
  if (l.startsWith('|')) l = l.slice(1);
  if (l.endsWith('|')) l = l.slice(0, -1);
  return l.split('|').map((c) => c.trim());
}
function isSepRow(line) {
  const cells = splitRow(line);
  return cells.length > 0 && cells.every((c) => /^:?-{1,}:?$/.test(c));
}
function markdown(src) {
  const lines = String(src || '').split('\n');
  let out = '', inCode = false, listOpen = false, para = [];
  const flushPara = () => { if (para.length) { out += '<p>' + inline(para.join(' ')) + '</p>'; para = []; } };
  const closeList = () => { if (listOpen) { out += '</ul>'; listOpen = false; } };

  let codeLang = '';
  for (let i = 0; i < lines.length; i++) {
    const line = esc(lines[i]);
    if (line.trim().startsWith('```')) {
      flushPara(); closeList();
      if (inCode) {
        // Only a *closed* preview fence is marked ready: while the reply is
        // still streaming, a half-written document stays plain source.
        out += '</code></pre>' + (PREVIEW_LANGS.has(codeLang) ? '<i class="html-ready" hidden></i></div>' : '');
      } else {
        codeLang = lines[i].trim().slice(3).trim().split(/\s+/)[0].toLowerCase();
        out += (PREVIEW_LANGS.has(codeLang) ? '<div class="html-block">' : '') + '<pre><code>';
      }
      inCode = !inCode;
      continue;
    }
    if (inCode) { out += line + '\n'; continue; }

    // table: header + separator
    if (line.includes('|') && i + 1 < lines.length && isSepRow(lines[i + 1])) {
      flushPara(); closeList();
      const head = splitRow(line);
      out += '<table><thead><tr>' + head.map((c) => '<th>' + inline(c) + '</th>').join('') + '</tr></thead><tbody>';
      i += 2;
      while (i < lines.length && lines[i].includes('|') && lines[i].trim() !== '') {
        const cells = splitRow(lines[i]);
        out += '<tr>' + cells.map((c) => '<td>' + inline(c) + '</td>').join('') + '</tr>';
        i++;
      }
      i--;
      out += '</tbody></table>';
      continue;
    }

    if (/^\s*[-*]\s+/.test(line)) {
      flushPara();
      if (!listOpen) { out += '<ul>'; listOpen = true; }
      out += '<li>' + inline(line.replace(/^\s*[-*]\s+/, '')) + '</li>';
      continue;
    }
    if (/^#{1,6}\s/.test(line)) {
      flushPara(); closeList();
      const m = line.match(/^(#{1,6})\s+(.*)$/);
      const lvl = Math.min(m[1].length, 3);
      out += `<h${lvl}>` + inline(m[2]) + `</h${lvl}>`;
      continue;
    }
    if (line.trim() === '') { flushPara(); closeList(); continue; }
    para.push(line);
  }
  flushPara(); closeList();
  if (inCode) out += '</code></pre>' + (PREVIEW_LANGS.has(codeLang) ? '</div>' : '');
  return out;
}

// ---------- inline media ----------
// Markdown images and ```html blocks are emitted as inert placeholders;
// hydrateMedia() brings them to life once they are in the DOM.
//
// Images: http(s)/data:image sources load directly. Anything else is treated
// as a path in the session's project and fetched through /file?raw=1 with the
// auth header, then shown from a blob URL (an <img src> can't send the token).
//
// HTML: rendered in an <iframe sandbox="allow-scripts"> via srcdoc. Without
// allow-same-origin the frame gets an opaque origin, so it can run its own
// scripts but can never touch this page, its token, or the daemon's API.
const mediaCache = new Map(); // sessionId|path -> Promise<blob URL>
function localMediaURL(sessionId, path) {
  const key = (sessionId || '') + '|' + path;
  if (!mediaCache.has(key)) {
    const p = apiGet(`/file?raw=1&path=${encodeURIComponent(path)}&session_id=${encodeURIComponent(sessionId || '')}`)
      .then(async (r) => {
        if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
        return URL.createObjectURL(await r.blob());
      });
    p.catch(() => mediaCache.delete(key)); // let a later render retry
    mediaCache.set(key, p);
  }
  return mediaCache.get(key);
}
const IMAGE_EXT = /\.(png|jpe?g|gif|webp|svg|bmp|ico|avif)$/i;
const HTML_EXT = /\.(html?|xhtml)$/i;
function isDirectSrc(src) { return /^(https?:|data:image\/|blob:)/i.test(src); }
function stripFileScheme(src) {
  let s = src.replace(/^file:\/\//i, '');
  try { s = decodeURIComponent(s); } catch (_) {}
  return s;
}
function hydrateImage(im, sessionId) {
  if (im.dataset.hydrated) return;
  im.dataset.hydrated = '1';
  im.loading = 'lazy';
  im.onclick = (ev) => { ev.preventDefault(); ev.stopPropagation(); if (im.src) openLightbox(im.src); };
  const src = im.dataset.src || '';
  const fail = (msg) => {
    const span = document.createElement('span');
    span.className = 'md-img-err';
    span.textContent = `🖼 ${im.alt || src}` + (msg ? ` — ${msg}` : '');
    span.title = src;
    im.replaceWith(span);
  };
  im.onerror = () => fail('could not load image');
  if (isDirectSrc(src)) { im.src = src; return; }
  if (/^[a-z][a-z0-9+.-]*:/i.test(src) && !/^file:/i.test(src)) { fail('unsupported source'); return; }
  localMediaURL(sessionId, stripFileScheme(src))
    .then((url) => { im.src = url; })
    .catch((e) => fail(e.message || String(e)));
}

// Frame heights are remembered per document so a rebuilt frame opens at its
// final size instead of collapsing and jumping.
const frameHeights = new Map();
const FRAME_MIN = 60, FRAME_MAX = 720;
function frameKey(src) {
  let h = 0;
  for (let i = 0; i < src.length; i++) h = (h * 31 + src.charCodeAt(i)) | 0;
  return src.length + ':' + h;
}
// The frame reports its own height; it has no other channel to us.
const FRAME_SIZER = '<script>(function(){function p(){var d=document.documentElement,b=document.body;' +
  'parent.postMessage({blocksFrameHeight:Math.max(d.scrollHeight,b?b.scrollHeight:0)},"*")}' +
  'addEventListener("load",p);if(window.ResizeObserver)new ResizeObserver(p).observe(document.documentElement);p()})()<\/script>';
window.addEventListener('message', (e) => {
  const h = e.data && e.data.blocksFrameHeight;
  if (typeof h !== 'number') return;
  for (const f of document.querySelectorAll('iframe.html-frame')) {
    if (f.contentWindow !== e.source) continue;
    const px = Math.max(FRAME_MIN, Math.min(FRAME_MAX, Math.ceil(h)));
    frameHeights.set(f.dataset.key, px);
    f.style.height = px + 'px';
  }
});
function htmlFrame(src) {
  const f = document.createElement('iframe');
  f.className = 'html-frame';
  f.setAttribute('sandbox', 'allow-scripts allow-popups allow-forms');
  f.setAttribute('referrerpolicy', 'no-referrer');
  f.dataset.key = frameKey(src);
  f.style.height = (frameHeights.get(f.dataset.key) || 160) + 'px';
  f.srcdoc = src + FRAME_SIZER;
  return f;
}
// htmlPreview builds the Preview/Source widget around a document. srcHtml is
// the already-highlighted source view.
function htmlPreview(src, srcHtml, state) {
  state = state || {};
  const box = document.createElement('div');
  box.className = 'html-preview';
  const bar = document.createElement('div');
  bar.className = 'html-bar';
  const label = document.createElement('span');
  label.className = 'html-label';
  label.textContent = 'HTML preview';
  const mk = (txt, tip) => {
    const b = document.createElement('button');
    b.type = 'button'; b.textContent = txt; b.title = tip; return b;
  };
  const toggle = mk('Source', 'Show the source');
  bar.append(label, toggle);
  const frame = htmlFrame(src);
  const code = document.createElement('pre');
  code.className = 'html-source';
  code.innerHTML = '<code>' + srcHtml + '</code>';
  const show = () => {
    frame.hidden = !!state.source;
    code.hidden = !state.source;
    toggle.textContent = state.source ? 'Preview' : 'Source';
    toggle.classList.toggle('on', !!state.source);
  };
  toggle.onclick = (ev) => { ev.stopPropagation(); state.source = !state.source; show(); };
  box.append(bar, frame, code);
  show();
  return box;
}
// syncChildren makes parent's children exactly `nodes`, in order, without
// detaching any node that is already in place. Detaching an iframe destroys
// its document, so this is what keeps live previews from reloading.
function syncChildren(parent, nodes) {
  const keep = new Set(nodes);
  for (const c of [...parent.childNodes]) if (!keep.has(c)) c.remove();
  let cur = parent.firstChild;
  for (const n of nodes) {
    if (n === cur) { cur = cur.nextSibling; continue; }
    parent.insertBefore(n, cur);
  }
}
// morphMarkdown updates rendered markdown in place: top-level blocks whose
// source markup is unchanged keep their (possibly hydrated) DOM node.
const rawMarkup = new WeakMap(); // top-level node -> markup it was built from
function morphMarkdown(el, html) {
  const tmp = document.createElement('div');
  tmp.innerHTML = html;
  const old = [...el.childNodes];
  const next = [...tmp.childNodes].map((n, i) => {
    const raw = n.outerHTML != null ? n.outerHTML : n.textContent;
    const o = old[i];
    if (o && rawMarkup.get(o) === raw) return o;
    rawMarkup.set(n, raw);
    return n;
  });
  syncChildren(el, next);
}
const previewState = new WeakMap(); // DOM-independent toggle state per turn
function hydrateMedia(root, sessionId, owner) {
  for (const im of root.querySelectorAll('img.md-img')) hydrateImage(im, sessionId);
  let n = 0;
  for (const blk of root.querySelectorAll('.html-block')) {
    const idx = n++;
    if (!blk.querySelector('.html-ready') || blk.dataset.hydrated) continue;
    blk.dataset.hydrated = '1';
    const codeEl = blk.querySelector('pre code');
    const src = codeEl ? codeEl.textContent : '';
    let st = null;
    if (owner) {
      if (!previewState.has(owner)) previewState.set(owner, []);
      const arr = previewState.get(owner);
      st = arr[idx] || (arr[idx] = {});
    }
    blk.replaceChildren(htmlPreview(src, highlightCode(src, 'html'), st));
  }
}

// ---------- tabs ----------
function newTab(root) {
  const t = { id: uid(), sessionId: null, root: '', projectId: '', title: 'New Tab', turns: [], busy: false, pending: null, draft: '', scrollTop: null, following: true, todos: [], planExpanded: true, subs: null, trayOpen: true, mode: 'chat' };
  state.tabs.push(t);
  state.activeId = t.id;
  renderTabs();
  if (root) openSession(t, root);
  else { renderTranscript(); renderPlan(); }
  syncPermit();
  return t;
}
// closeTab removes a tab and closes its server session. A tab whose session is
// still running can't be closed silently: the user must confirm that closing
// will stop the run (the server's /close cancels it). `force` skips the prompt
// for callers that already ended the session (e.g. delete).
function closeTab(id, force) {
  const i = state.tabs.findIndex((t) => t.id === id);
  if (i < 0) return;
  const cur = state.tabs[i];
  if (!force && cur.busy && cur.sessionId) {
    if (!confirm('"' + cur.title + '" is still running.\n\nClosing this tab will stop the session. Stop and close?')) return;
    api('/cancel', { session_id: cur.sessionId });
  }
  const [t] = state.tabs.splice(i, 1);
  if (t.sessionId) api('/close', { session_id: t.sessionId });
  if (state.tabs.length === 0) { newTab(); return; }
  if (state.activeId === id) state.activeId = state.tabs[Math.min(i, state.tabs.length - 1)].id;
  renderTabs(); renderTranscript(); restoreScroll(activeTab()); focusInput();
  syncPermit();
}
// captureScroll persists where the active tab's viewport sits. Whether we're at
// the tail is stored as the `following` flag (so a backgrounded tab that keeps
// streaming re-pins to the bottom when shown again); otherwise the exact offset
// is kept so reading position survives a tab switch.
function captureScroll() {
  const t = activeTab();
  if (!t) return;
  t.following = atBottom();
  t.scrollTop = t.following ? null : scroll.scrollTop;
}
function selectTab(id) {
  const cur = activeTab();
  if (cur) { cur.draft = input.value; captureScroll(); }
  state.activeId = id;
  renderTabs();
  const t = activeTab();
  touchRoot(t);
  input.value = t ? t.draft || '' : '';
  renderAttachments();
  autosize();
  renderTranscript();
  restoreScroll(t);
  renderPlan();
  renderBridge();
  updateComposer();
  focusInput();
  // Switching tabs must re-sync the approval card: a card belongs to the
  // session that asked, so it disappears on another tab and returns here.
  syncPermit();
  // Pull this tab's orchestrator board in case it changed while backgrounded.
  loadBridge();
  reconcile(t);
}
// renderTabs reconciles the tab strip in place rather than rebuilding it. While
// a command runs every streamed token rerenders, and destroying the tab nodes
// each time would cancel an in-progress click on the close button (the pressed
// node is gone before mouseup, so no click is ever delivered). Reusing the same
// elements keeps the click target alive.
function renderTabs() {
  const bar = $('tabbar');
  const add = $('newTab');
  const ids = new Set();
  let prev = null;
  state.tabs.forEach((t) => {
    ids.add(t.id);
    let el = bar.querySelector('.tab[data-tab-id="' + t.id + '"]');
    if (!el) {
      el = document.createElement('div');
      el.className = 'tab';
      el.dataset.tabId = t.id;
      el.innerHTML = '<span class="tab-badge">b</span><span class="tab-title"></span><span class="tab-close">×</span>';
      el.onclick = (e) => { if (!e.target.classList.contains('tab-close')) selectTab(t.id); };
      el.ondblclick = (e) => {
        if (e.target.classList.contains('tab-close')) return;
        e.preventDefault();
        startTabRename(t, el);
      };
      el.querySelector('.tab-close').onclick = (e) => { e.stopPropagation(); closeTab(t.id); };
    }
    const badge = el.firstElementChild;
    const spinning = badge.classList.contains('tab-spin');
    if (spinning !== !!t.busy) {
      badge.className = t.busy ? 'tab-spin' : 'tab-badge';
      badge.textContent = t.busy ? '' : 'b';
      if (t.busy) kickSpinner(badge);
    }
    el.classList.toggle('active', t.id === state.activeId);
    const titleEl = el.querySelector('.tab-title');
    if (titleEl.textContent !== t.title) titleEl.textContent = t.title;
    // Only move the node when its position actually changed: a move during a
    // click can also abort it.
    const want = prev ? prev.nextSibling : bar.firstChild;
    if (el !== want) bar.insertBefore(el, want);
    prev = el;
  });
  bar.querySelectorAll('.tab').forEach((e) => { if (!ids.has(e.dataset.tabId)) e.remove(); });
}
// startTabRename swaps the tab's title for an inline text field. (prompt() is
// not usable here: the native WKWebView has no text-input panel, so it just
// returns null.) Enter or blur commits, Escape cancels. The title span stays
// in the DOM, only hidden, so renderTabs keeps reconciling it untouched while
// the field is open.
function startTabRename(t, el) {
  if (el.querySelector('.tab-rename')) return;
  const titleEl = el.querySelector('.tab-title');
  const input = document.createElement('input');
  input.className = 'tab-rename';
  input.value = t.title;
  input.spellcheck = false;
  titleEl.style.display = 'none';
  titleEl.after(input);
  let done = false;
  const finish = (commit) => {
    if (done) return;
    done = true;
    const next = input.value.trim();
    input.remove();
    titleEl.style.display = '';
    if (commit && next && next !== t.title) {
      t.title = next;
      renderTabs();
      if (t.sessionId) api('/rename', { session_id: t.sessionId, title: next });
    }
  };
  input.onkeydown = (e) => {
    e.stopPropagation(); // keep app shortcuts (Shift+Tab, etc.) out of the field
    if (e.key === 'Enter') { e.preventDefault(); finish(true); }
    else if (e.key === 'Escape') { e.preventDefault(); finish(false); }
  };
  input.onblur = () => finish(true);
  // Clicks inside the field shouldn't re-select the tab or start another rename.
  input.onmousedown = input.onclick = input.ondblclick = (e) => e.stopPropagation();
  input.focus();
  input.select();
}
function persistTabs() {
}

// renderPlan paints the pinned task-list panel for the active tab. It is hidden
// entirely when the session has no todos. Clicking the header toggles between a
// one-line summary and the full checklist.
const planIcon = { pending: '○', in_progress: '', completed: '✓' };
function renderPlan() {
  const bar = $('planBar');
  if (!bar) return;
  const t = activeTab();
  const todos = (t && t.todos) || [];
  if (!todos.length) { bar.className = 'planbar'; bar.innerHTML = ''; return; }
  bar.className = 'planbar open';

  const done = todos.filter((x) => x.status === 'completed').length;
  const cur = todos.find((x) => x.status === 'in_progress');
  const label = cur ? (cur.activeForm || cur.content) : (done === todos.length ? 'All tasks complete' : 'Plan');

  const rows = t.planExpanded ? todos.map((x) => {
    const label2 = x.status === 'in_progress' ? (x.activeForm || x.content) : x.content;
    const mark = x.status === 'in_progress'
      ? '<span class="plan-spin"></span>'
      : `<span class="plan-check">${planIcon[x.status] || planIcon.pending}</span>`;
    return `<div class="plan-row ${esc(x.status)}">${mark}<span class="plan-text">${esc(label2)}</span></div>`;
  }).join('') : '';

  bar.innerHTML = `
    <button class="plan-head" id="planToggle">
      <span class="plan-caret ${t.planExpanded ? 'open' : ''}">▸</span>
      <span class="plan-sum">${done}/${todos.length}</span>
      <span class="plan-cur">${esc(label)}</span>
    </button>
    <div class="plan-list">${rows}</div>`;
  $('planToggle').onclick = () => { t.planExpanded = !t.planExpanded; renderPlan(); };
}

// The floating plan widget sits just above the composer (and any permission
// prompt). Keep its bottom offset in sync as those grow and shrink.
(function syncPlanOffset() {
  const main = $('mainchat'), composer = $('composer'), permit = $('permitHost');
  if (!main || !composer || typeof ResizeObserver === 'undefined') return;
  const update = () => {
    const h = (composer.offsetHeight || 0) + (permit ? permit.offsetHeight : 0);
    main.style.setProperty('--composer-h', h + 'px');
  };
  const ro = new ResizeObserver(update);
  ro.observe(composer);
  if (permit) ro.observe(permit);
  update();
})();

// ---------- command bridge ----------
// The bridge groups this session's subagents into the three sections the
// orchestrator owns: current, paused, and done. It is hidden until the session
// actually has subagents, so ordinary single-agent chats are unaffected.
// ---------- command bridge ----------
// The bridge is the whole window when a session has subagents: orchestrator
// chat on the left, subagent tiles grouped into Current / Paused / Done in the
// middle, and a right rail carrying the grouped todo and the inbox. Until a
// session has subagents the plain single-column chat is shown instead, so
// ordinary sessions are unaffected.
const bridgeSectionOrder = [
  { key: 'current', label: 'Current', dot: 'b-dot-run' },
  { key: 'paused', label: 'Paused', dot: 'b-dot-waiting' },
  { key: 'done', label: 'Done', dot: 'b-dot-done' },
];
const bridgeTodoGroups = [
  { label: 'Now', statuses: ['in_progress'] },
  { label: 'Next', statuses: ['pending'] },
  { label: 'Done', statuses: ['completed'] },
];

// inboxKind maps a subagent state to how it should read in the inbox: the
// things that want the user (an approval, a question, a block) versus a plain
// progress report.
function bridgeInboxKind(s) {
  if (s.state === 'waiting') return { kind: 'waiting', color: 'var(--amber)', label: 'needs input' };
  if (s.state === 'paused') return { kind: 'paused', color: 'var(--amber)', label: 'paused' };
  if (s.state === 'failed') return { kind: 'failed', color: 'var(--red)', label: 'failed' };
  if (s.state === 'done') return { kind: 'report', color: 'var(--green)', label: 'done' };
  return null; // running / queued subagents are not inbox items
}

// The mode is an explicit, user-controlled choice per tab, not something that
// appears on its own: the header switch (or ⌘⇧O) enters orchestrator mode and
// the Chat button returns to the single-agent transcript. A session with no
// subagents still opens the bridge — it just shows an empty board, so the mode
// is never a dead end.
function bridgeActive(t) {
  return !!(t && t.mode === 'orch');
}

// setViewMode switches a tab between the chat and orchestrator views. Named
// apart from the permission-mode setMode below, which is unrelated.
function setViewMode(mode) {
  const t = activeTab();
  if (!t) return;
  t.mode = mode;
  syncModeSwitch();
  renderBridge();
  if (mode === 'chat') { renderTranscript(); renderPlan(); focusInput(); }
}

function syncModeSwitch() {
  const t = activeTab();
  const mode = (t && t.mode) || 'chat';
  document.querySelectorAll('#modeSwitch button').forEach((b) => {
    b.classList.toggle('on', b.dataset.mode === mode);
  });
}

function renderBridge() {
  const t = activeTab();
  const on = bridgeActive(t);
  document.body.classList.toggle('bridge-open', on);
  syncModeSwitch();
  if (!on) return;
  const subs = t.subs || {};

  // --- left column: orchestrator chat ---
  // NOTE: the bridge deliberately does NOT render its own copy of the chat.
  // The transcript and composer in .mainchat stay mounted in both modes, so
  // there is exactly one place your work happens. The bridge only paints the
  // orchestration surface: the subagent board and the todo/inbox rail.

  // --- subagent board: the three sections ---
  const host = $('subsSections');
  const total = (subs.all || []).length;
  if (host && !total) {
    // Nobody has been delegated to yet. Say so plainly rather than showing
    // three empty groups, and point at how to fill it.
    host.innerHTML = `<div class="b-blank">
      <div class="b-blank-t">No subagents yet</div>
      <div class="b-blank-s">Ask the orchestrator to split the work — it delegates with the
        <code>subagent</code> tool, and each worker appears here grouped as
        Current, Paused, or Done.</div>
    </div>`;
  } else if (host) {
    host.innerHTML = bridgeSectionOrder.map((sec) => {
      const items = subs[sec.key] || [];
      const tiles = items.length
        ? items.map(bridgeTile).join('')
        : '<div class="b-empty">nothing here</div>';
      return `<div class="b-sec">
        <div class="b-sec-h"><span class="dot ${sec.dot}"></span>${sec.label}
          <span class="b-sec-n">${items.length}</span></div>
        <div class="b-grid">${tiles}</div>
      </div>`;
    }).join('');
    const s = $('subsSub');
    if (s) s.textContent = (subs.current || []).length + ' active';
    for (const el of host.querySelectorAll('[data-sub]')) {
      const id = el.dataset.sub;
      const open = el.querySelector('[data-act="open"]');
      if (open) open.onclick = () => openSubagentOperator(id);
      const pause = el.querySelector('[data-act="pause"]');
      if (pause) pause.onclick = () => subagentAction('pause', id);
      const resume = el.querySelector('[data-act="resume"]');
      if (resume) resume.onclick = () => subagentAction('resume', id);
      const done = el.querySelector('[data-act="done"]');
      if (done) done.onclick = () => subagentAction('state', id, 'done');
    }
  }
  // --- right rail: grouped todo + inbox ---
  renderRailTodo(t);
  renderRailInbox(t);

  // --- board controls ---
  const toggle = $('subsToggle');
  if (toggle) {
    toggle.textContent = t.trayOpen ? 'Hide' : 'Show';
    toggle.onclick = () => {
      t.trayOpen = !t.trayOpen;
      const host = $('subsSections');
      if (host) host.classList.toggle('hidden', !t.trayOpen);
      toggle.textContent = t.trayOpen ? 'Hide' : 'Show';
    };
  }
  // Delegate sends the work through the SAME /message path the composer uses,
  // so delegation is the agent's job and the chat stays the place you type.
  const deleg = $('delegateBtn');
  if (deleg) {
    deleg.onclick = () => {
      const box = $('input');
      if (box) {
        focusInput();
        box.placeholder = 'Describe the work to split across subagents…';
      }
    };
  }
}

// bridgeTile renders one subagent: status, progress bar, tokens, actions.
function bridgeTile(s) {
  const pct = Math.round((s.progress || 0) * 100);
  const st = s.state;
  const barCls = st === 'done' ? 'done' : (st === 'waiting' || st === 'paused') ? 'wait' : '';
  const canPause = st === 'running' || st === 'waiting' || st === 'queued';
  const canResume = st === 'paused';
  const canDone = st !== 'done' && st !== 'failed';
  const action = canPause
    ? '<button class="b-btn" data-act="pause" title="Pause">❚❚</button>'
    : canResume
      ? '<button class="b-btn" data-act="resume" title="Resume">▶</button>'
      : '';
  return `<div class="b-tile" data-sub="${esc(s.id)}">
    <div class="b-tile-h"><span class="dot b-dot-${esc(st)}"></span>
      <b>${esc(s.name)}</b><span class="b-state">${esc(st)}</span>
      <span class="spacer"></span><span class="b-frac">${s.done}/${s.total}</span></div>
    ${s.task ? `<div class="b-task">${esc(s.task)}</div>` : ''}
    <div class="b-bar ${barCls}"><i style="width:${pct}%"></i></div>
    <div class="b-tile-f"><span class="b-frac">${pct}%</span>
      <span class="b-frac">${(s.tokens || 0).toLocaleString()} tok</span></div>
    <div class="b-actions">
      ${action}
      ${canDone ? '<button class="b-btn grow" data-act="done">Mark done</button>' : ''}
      <button class="b-btn grow" data-act="open">Open operator</button>
    </div>
  </div>`;
}

// renderRailTodo paints the grouped todo (Now / Next / Done) in the right rail.
function renderRailTodo(t) {
  const host = $('railTodo');
  if (!host) return;
  const todos = t.todos || [];
  host.innerHTML = bridgeTodoGroups.map((g) => {
    const items = todos.filter((x) => g.statuses.includes(x.status));
    return `<div class="b-tg"><h5>${g.label}<span class="n">${items.length}</span></h5>
      ${items.length
        ? items.map((x) => `<div class="b-trow ${esc(x.status)}">
            <span class="k">${x.status === 'completed' ? '✓' : x.status === 'in_progress' ? '▸' : '○'}</span>
            <span class="t" title="${esc(x.content)}">${esc(x.status === 'in_progress' ? (x.activeForm || x.content) : x.content)}</span>
          </div>`).join('')
        : '<div class="b-tg-empty">none</div>'}</div>`;
  }).join('');
  const sum = $('railTodoSum');
  if (sum) sum.textContent = todos.filter((x) => x.status === 'completed').length + '/' + todos.length;
}

// renderRailInbox surfaces the subagents that want the user: paused, waiting,
// failed, or newly done. Action buttons mirror the tile actions.
function renderRailInbox(t) {
  const host = $('railInbox');
  if (!host) return;
  const subs = (t.subs && t.subs.all) || [];
  const items = subs.filter((s) => !s.dismissed && bridgeInboxKind(s));
  if (!items.length) {
    host.innerHTML = '<div class="b-ibx-empty">Inbox zero — nothing needs you</div>';
  } else {
    host.innerHTML = items.map((s) => {
      const k = bridgeInboxKind(s);
      const acts = s.state === 'paused'
        ? `<button class="b-btn" data-ibx="resume" data-id="${esc(s.id)}">Resume</button>`
        : s.state === 'waiting'
          ? `<button class="b-btn" data-ibx="resume" data-id="${esc(s.id)}">Release</button>`
          : '';
      return `<div class="b-ibx" style="border-left-color:${k.color}">
        <div class="b-ibx-h"><span class="dot b-dot-${esc(s.state)}"></span><b>${esc(s.name)}</b>
          <span class="b-ibx-kind" style="color:${k.color}">${esc(k.label)}</span>
          <span class="spacer"></span><span class="b-frac">${esc(s.role || '')}</span>
          <button class="b-ibx-x" data-ibx="dismiss" data-id="${esc(s.id)}"
            title="Remove from inbox (stays on the board)" aria-label="Remove from inbox">×</button></div>
        ${s.task ? `<div class="b-ibx-task">${esc(s.task)}</div>` : ''}
        <div class="b-ibx-acts">${acts}
          <button class="b-btn" data-ibx="open" data-id="${esc(s.id)}">Open operator</button>
          ${s.state !== 'done' && s.state !== 'failed'
            ? `<button class="b-btn" data-ibx="done" data-id="${esc(s.id)}">Acknowledge</button>` : ''}
        </div></div>`;
    }).join('');
  }
  const sum = $('railInboxSum');
  if (sum) sum.textContent = items.length + ' need you';
  const clear = $('railInboxClear');
  if (clear) {
    clear.hidden = !items.length;
    clear.onclick = () => subagentAction('dismiss', '');
  }
  for (const b of host.querySelectorAll('[data-ibx]')) {
    const action = b.dataset.ibx, id = b.dataset.id;
    b.onclick = () => {
      if (action === 'open') return openSubagentOperator(id);
      if (action === 'dismiss') return subagentAction('dismiss', id);
      if (action === 'done') return subagentAction('state', id, 'done');
      return subagentAction('resume', id);
    };
  }
}

// subagentAction POSTs a lifecycle change and repaints from the response.
function subagentAction(action, id, st) {
  const t = activeTab();
  if (!t || !t.sessionId) return;
  const body = { session_id: t.sessionId, action, id };
  if (st) body.state = st;
  api('/subagents', body)
    .then((r) => (r.ok ? r.json() : null))
    .then((j) => { if (j && j.subagents) { t.subs = j.subagents; renderBridge(); } else loadBridge(); })
    .catch(() => {});
}

// openSubagentOperator focuses one subagent. The desktop shell has no separate
// window, so focus is surfaced by highlighting the tile and the inbox item;
// the full operator view can layer on later.
function openSubagentOperator(id) {
  const t = activeTab();
  if (!t || !t.sessionId) return;
  const view = $('opView');
  if (!view) return;
  t.focusedSub = id;
  view.classList.add('on');
  $('opName').textContent = 'subagent';
  $('opState').textContent = '';
  $('opProg').textContent = '';
  $('opTask').textContent = '';
  $('opBody').innerHTML = '<div class="op-loading">loading…</div>';
  apiGet('/subagents?session_id=' + encodeURIComponent(t.sessionId) + '&id=' + encodeURIComponent(id))
    .then((r) => (r.ok ? r.json() : null))
    .then((j) => { if (j) renderOperatorView(j); else $('opBody').innerHTML = '<div class="op-none">subagent not found</div>'; })
    .catch(() => { $('opBody').innerHTML = '<div class="op-none">could not load subagent</div>'; });
}

// closeOperatorView hides the drill-in overlay.
function closeOperatorView() {
  const view = $('opView');
  if (view) view.classList.remove('on');
}

// renderOperatorView paints one subagent's transcript: the task it was given,
// each tool call it made, and its final result. Tool calls reuse the same
// glyphs and highlighting as the main transcript.
function renderOperatorView(j) {
  $('opDot').className = 'dot b-dot-' + (j.state || 'idle');
  $('opName').textContent = j.name || 'subagent';
  $('opState').textContent = j.state || '';
  $('opRole').textContent = j.role || '';
  $('opProg').textContent = (j.done || 0) + '/' + (j.total || 0);
  $('opTask').innerHTML = '<b>Task:</b> ' + esc(j.task || '(none)');

  const msgs = j.messages || [];
  const body = msgs.map((m) => {
    if (m.role === 'tool') {
      return `<div class="op-tool"><span class="ic">${toolIcons[m.tool] || '•'}</span>`
        + `<span class="nm">${esc(m.tool)}</span>`
        + `<span class="ar">${esc(toolPillArg({ tool: m.tool, args: m.args }))}</span></div>`;
    }
    const who = m.role === 'user' ? 'task' : 'assistant';
    return `<div class="op-msg ${esc(m.role)}"><div class="who">${who}</div>`
      + `<div class="txt">${esc(m.text || '')}</div></div>`;
  }).join('');

  const result = j.result
    ? `<div class="op-result"><div class="who">result</div><div class="val">${esc(j.result)}</div></div>`
    : '';

  $('opBody').innerHTML = (body || '<div class="op-none">this subagent has no transcript yet</div>') + result;
}

// loadBridge pulls the authoritative board for the active session. Called on
// session open and after any mutation, mirroring the /status reconcile path.
function loadBridge() {
  const t = activeTab();
  if (!t || !t.sessionId) return;
  apiGet('/subagents?session_id=' + encodeURIComponent(t.sessionId))
    .then((r) => (r.ok ? r.json() : null))
    .then((j) => { if (j) t.subs = j; if (t.id === state.activeId) renderBridge(); })
    .catch(() => {});
}
// ---------- rendering ----------
const toolIcons = { read: '◧', glob: '✦', grep: '⌕', write: '✎', edit: '✎', delete: '⌫', bash: '⌘', todo: '☑' };

function renderTranscript() {
  const t = activeTab();
  // The thinking indicator lives in the composer bar, left of the send button.
  const thinkInd = $('thinkingInd');
  if (thinkInd) thinkInd.hidden = !(t && t.turns.some((x) => x.kind === 'thinking'));
  if (!t || !t.root || t.turns.length === 0) streamEl.innerHTML = '';
  if (!t) { streamEl.className = 'stream empty'; return; }
  if (!t.root) { renderHome(t); return; }
  if (t.turns.length === 0) {
    streamEl.className = 'stream empty';
    streamEl.innerHTML = '<div class="logo">blocks</div><div class="hint">Ask anything to get started</div>';
    return;
  }
  streamEl.className = 'stream';
  // With the in-flow ticker on, tool runs leave the transcript entirely (it
  // holds prose only) and ONE live line is parked at the end of the stream.
  // Clicking it opens the full log in place, below the line.
  let anyTools = false;
  const nodes = [];
  for (const turn of t.turns) {
    if (turn.kind === 'thinking') continue; // shown in the composer bar instead
    if (tickerOn && turn.kind === 'tools') { anyTools = anyTools || turn.calls.length > 0; continue; }
    nodes.push(renderTurn(t, turn));
  }
  if (tickerOn && anyTools) {
    nodes.push(tickerEl(t));
    if (t.tickerOpen) nodes.push(tickerOpenEl(t));
    else {
      const tail = tickerTailEl(t);
      if (tail) nodes.push(tail);
    }
  }
  // Most nodes are rebuilt each pass; reused ones (assistant prose, which may
  // hold live HTML previews) must stay attached, so sync rather than clear.
  syncChildren(streamEl, nodes);
}

// renderHome is the new-tab page: always shows projects and recent sessions,
// with a "New project" action. Data is fetched fresh each render.
let homeSeq = 0;
async function renderHome(t) {
  streamEl.className = 'stream home';
  const seq = ++homeSeq;
  updateComposer();
  streamEl.innerHTML = `
    <div class="homewrap">
      <div class="homelogo">blocks</div>
      <input id="homeSearch" class="homesearch" placeholder="Search projects and sessions…" autocomplete="off" spellcheck="false" />
      <div class="homeactions">
        <button class="btn primary" id="homeNewProject">+ New project</button>
        <button class="btn ghost" id="homePick">Open folder…</button>
        <button class="btn ghost" id="homeBrowse">All sessions…</button>
      </div>
      <div class="homesection" id="homeSearchResults" style="display:none">
        <div class="homesec-head"><span>Results</span></div>
        <div class="homelist" id="homeResults"></div>
      </div>
      <div class="homesection" id="homeRecent">
        <div class="homesec-head"><span>Recent sessions</span><span class="homesec-hint">⌘P</span></div>
        <div class="homelist" id="homeRecentList"><div class="lib-empty">Loading…</div></div>
      </div>
      <div class="homesection" id="homeProjects">
        <div class="homesec-head"><span>Projects</span></div>
        <div class="homelist" id="homeProjectsList"></div>
      </div>
    </div>`;
  const newProject = () => nativePickFolder();
  $('homeNewProject').onclick = newProject;
  $('homePick').onclick = newProject;
  $('homeBrowse').onclick = () => openLibrary('recent');

  let data = { projects: [], sessions: [] };
  try {
    const r = await apiGet('/projects');
    data = await r.json();
  } catch (_) {}
  if (seq !== homeSeq || !document.body.contains(streamEl)) return;
  // A later render may have replaced the home markup (e.g. switching to a
  // session tab) while our fetch was in flight; bail if the nodes are gone.
  if (!$('homeRecentList') || !$('homeProjectsList')) return;

  const when = (iso) => {
    const mins = Math.round((Date.now() - new Date(iso || 0).getTime()) / 60000);
    if (mins < 1) return 'just now';
    if (mins < 60) return mins + 'm ago';
    if (mins < 60 * 24) return Math.round(mins / 60) + 'h ago';
    return Math.round(mins / (60 * 24)) + 'd ago';
  };
  const sessions = (data.sessions || []).filter((s) => !s.archived);
  const projects = data.projects || [];
  const expanded = new Set();
  // Fallback target for typing straight into the new-tab composer when no
  // project is open: the most recently active session's project.
  const newest = sessions.filter((s) => s.root).sort((a, b) =>
    new Date(b.last_active || b.created_at) - new Date(a.last_active || a.created_at))[0];
  state.homeRoot = (newest && newest.root) || (projects[0] && projects[0].root) || '';
  if (activeTab() === t) updateComposer();

  // Opening from the home page should fill the blank new-tab page in place
  // rather than spawning yet another tab. Only allocate a fresh tab when the
  // active one is already bound to a session.
  const blankOrNewTab = () => { const t2 = activeTab(); return (t2 && !t2.root) ? t2 : newTab(); };
  const openSessionRow = (sid) => async () => {
    const tab = await resumeTab(blankOrNewTab(), sid);
    selectTab(tab.id);
  };
  const openProject = (root) => () => {
    const tab = blankOrNewTab();
    openSession(tab, root).then(() => selectTab(tab.id));
  };
  const newSessionIn = (root) => (e) => {
    if (e) e.stopPropagation();
    const tab = blankOrNewTab();
    openSession(tab, root).then(() => selectTab(tab.id));
  };
  const sessionRow = (s) => `
    <button class="homerow" data-sid="${esc(s.id)}">
      <span class="homerow-title">${esc(s.title || basename(s.root) || '(untitled)')}</span>
      <span class="homerow-meta">${esc(basename(s.root) || s.root)} · ${esc(when(s.last_active || s.created_at))}</span>
    </button>`;

  const paintLists = () => {
    const q = ($('homeSearch') ? $('homeSearch').value.trim() : '');
    const resultsSec = $('homeSearchResults');
    const resultsList = $('homeResults');
    const recent = $('homeRecent');
    const projSec = $('homeProjects');
    if (q) {
      // Search mode: one ranked list across sessions and projects.
      const hits = [];
      for (const s of sessions) {
        const sc = fuzzySessionScore(q, s);
        if (sc >= 0) hits.push({ kind: 'session', s, score: sc });
      }
      for (const p of projects) {
        const sc = fuzzyProjectScore(q, p);
        if (sc >= 0) {
          const count = sessions.filter((s) => s.project_id === p.id).length;
          hits.push({ kind: 'project', p, count, score: sc + 1 });
        }
      }
      hits.sort((a, b) => b.score - a.score);
      recent.style.display = 'none';
      projSec.style.display = 'none';
      resultsSec.style.display = '';
      resultsList.innerHTML = hits.length ? hits.map((h) => {
        if (h.kind === 'project') {
          return `<div class="homerow-row">
            <button class="homerow" data-root="${esc(h.p.root)}">
              <span class="homerow-title">${esc(h.p.name || basename(h.p.root))}</span>
              <span class="homerow-meta">${esc(h.p.root)} · ${h.count} session${h.count === 1 ? '' : 's'}</span>
            </button>
            <button class="homerow-add" data-newroot="${esc(h.p.root)}" title="New session in this project">+ New session</button>
          </div>`;
        }
        return sessionRow(h.s);
      }).join('') : '<div class="lib-empty">No matches.</div>';
    } else {
      resultsSec.style.display = 'none';
      recent.style.display = '';
      projSec.style.display = '';
      const rec = sessions.slice().sort((a, b) =>
        new Date(b.last_active || b.created_at) - new Date(a.last_active || a.created_at)).slice(0, 8);
      $('homeRecentList').innerHTML = rec.length ? rec.map(sessionRow).join('') : '<div class="lib-empty">No sessions yet.</div>';
      $('homeProjectsList').innerHTML = projects.length ? projects.map((p) => {
        const kids = sessions.filter((s) => s.project_id === p.id);
        const open = expanded.has(p.id);
        const caret = kids.length ? `<span class="homecaret ${open ? 'open' : ''}">▸</span>` : '<span class="homecaret empty"></span>';
        const kidsHtml = open && kids.length
          ? `<div class="homeproj-sessions">${kids.map(sessionRow).join('')}</div>` : '';
        return `<div class="homeproj">
          <div class="homerow-row">
            <button class="homerow" data-root="${esc(p.root)}" data-toggle="${esc(p.id)}">
              <span class="homerow-head"><span class="homerow-title">${esc(p.name || basename(p.root))}</span>${caret}</span>
              <span class="homerow-meta">${esc(p.root)} · ${kids.length} session${kids.length === 1 ? '' : 's'}</span>
            </button>
            <button class="homerow-add" data-newroot="${esc(p.root)}" title="New session in this project">+ New session</button>
          </div>
          ${kidsHtml}
        </div>`;
      }).join('') : '<div class="lib-empty">No projects yet.</div>';
    }
    streamEl.querySelectorAll('[data-sid]').forEach((b) => { b.onclick = openSessionRow(b.dataset.sid); });
    streamEl.querySelectorAll('[data-newroot]').forEach((b) => { b.onclick = newSessionIn(b.dataset.newroot); });
    streamEl.querySelectorAll('[data-toggle]').forEach((b) => {
      b.onclick = () => {
        const id = b.dataset.toggle;
        if (expanded.has(id)) expanded.delete(id); else expanded.add(id);
        paintLists();
      };
    });
    // Plain project buttons (in search results) open a session; toggles don't.
    streamEl.querySelectorAll('[data-root]').forEach((b) => {
      if (b.dataset.toggle) return;
      b.onclick = openProject(b.dataset.root);
    });
  };

  paintLists();
  if ($('homeSearch')) $('homeSearch').oninput = paintLists;
}

const turnNodes = new WeakMap(); // assistant turn -> { el, text, sid }
function renderTurn(tab, tr) {
  const el = document.createElement('div');
  el.className = 'turn ' + tr.kind;
  if (tr.kind === 'user') {
    const b = document.createElement('div');
    b.className = 'bubble' + (tr.pending ? ' pending' : '');
    if (tr.pending) {
      const ico = document.createElement('span');
      ico.className = 'pending-ico';
      ico.textContent = '⏳';
      b.appendChild(ico);
    }
    if (tr.images && tr.images.length) {
      const strip = document.createElement('div');
      strip.className = 'bubble-images';
      for (const img of tr.images) {
        const im = document.createElement('img');
        im.src = imageURL(img);
        im.alt = 'attached image';
        im.onclick = (ev) => { ev.stopPropagation(); openLightbox(im.src); };
        strip.appendChild(im);
      }
      b.appendChild(strip);
    }
    if (tr.text) b.appendChild(document.createTextNode(tr.text));
    if (tr.pending) {
      b.title = 'Queued for the next round — click to retract';
      b.onclick = () => retractQueued(tab, tr);
    }
    el.appendChild(b);
    if (tr.pending) {
      el.classList.add('pending');
      const acts = document.createElement('div');
      acts.className = 'queued-actions';
      const link = (label, fn) => {
        const a = document.createElement('button');
        a.type = 'button';
        a.className = 'queued-link';
        a.textContent = label;
        a.onclick = (ev) => { ev.stopPropagation(); fn(tab, tr); };
        return a;
      };
      if (tr.sending) {
        el.classList.add('sending');
        const s = document.createElement('span');
        s.className = 'queued-note';
        s.textContent = 'sending…';
        acts.appendChild(s);
      } else {
        acts.appendChild(link('send now', sendQueuedNow));
        acts.appendChild(link('edit', editQueued));
      }
      el.appendChild(acts);
    }
  } else if (tr.kind === 'assistant') {
    // Reuse the node while the text is unchanged: the transcript is rebuilt on
    // every streamed event, and a re-created iframe would reload (and flash)
    // each time. renderTranscript keeps reused nodes attached in place.
    const cached = turnNodes.get(tr);
    if (cached && cached.sid === tab.sessionId) {
      if (cached.text !== tr.text) {
        morphMarkdown(cached.el, markdown(tr.text));
        hydrateMedia(cached.el, tab.sessionId, tr);
        cached.text = tr.text;
      }
      return cached.el;
    }
    el.classList.add('md');
    morphMarkdown(el, markdown(tr.text));
    hydrateMedia(el, tab.sessionId, tr);
    turnNodes.set(tr, { el, text: tr.text, sid: tab.sessionId });
  } else if (tr.kind === 'error') {
    el.textContent = tr.text;
  } else if (tr.kind === 'thinking') {
    el.innerHTML = '<span class="dots"><i></i><i></i><i></i></span><span class="tlabel">Thinking</span>';
  } else if (tr.kind === 'tools') {
    el.className = 'turn tools';
    const pill = (c, expand) => {
      const p = document.createElement('button');
      p.className = 'pill' + (c.ok === false && !c.pending ? ' is-error' : '');
      const jcls = c.verdict === 'allow' ? 'allow' : c.verdict === 'deny' ? 'deny' : c.verdict === 'ask' ? 'ask' : '';
      const jico = jcls ? `<span class="jico ${jcls}">${verdictIcon[jcls]}</span>` : '';
      p.innerHTML = `<span class="pico">${toolIcons[c.tool] || '•'}</span>` + jico +
        `<span class="parg">${esc(toolPillArg(c))}</span>`;
      p.title = `${c.tool} — show all tool calls`;
      p.onclick = () => { tr.expanded = true; rerender(); };
      return p;
    };
    const showAll = () => {
      const more = document.createElement('button');
      more.className = 'pill pill-more';
      more.textContent = 'show all';
      more.title = `${tr.calls.length} tool calls`;
      more.onclick = () => { tr.expanded = true; rerender(); };
      return more;
    };
    if (tr.expanded) {
      if (tr.calls.length > 1) {
        const collapse = document.createElement('button');
        collapse.className = 'pill pill-more';
        collapse.textContent = 'collapse';
        collapse.onclick = () => { tr.expanded = false; rerender(); };
        el.appendChild(collapse);
        // Left rail marks the open group; clicking it collapses back to pills.
        el.classList.add('is-expanded');
        el.appendChild(collapseRail(() => { tr.expanded = false; rerender(); }));
      }
      for (const c of tr.calls) el.appendChild(renderTool(tab, c));
    } else if (tr.calls.length > 1 && tr.closed) {
      // The agent has moved on (started writing text again), so the whole run of
      // commands collapses to inline pills. One click expands the full list.
      const pills = document.createElement('div');
      pills.className = 'tool-pills';
      for (const c of tr.calls) pills.appendChild(pill(c));
      pills.appendChild(showAll());
      el.appendChild(pills);
    } else if (tr.calls.length > 1) {
      // Active run: earlier calls collapse to pills, the latest stays on its own
      // line while it is still the current focus.
      const pills = document.createElement('div');
      pills.className = 'tool-pills';
      for (const c of tr.calls.slice(0, -1)) pills.appendChild(pill(c));
      pills.appendChild(showAll());
      el.appendChild(pills);
      el.appendChild(renderTool(tab, tr.calls[tr.calls.length - 1]));
    } else {
      for (const c of tr.calls) el.appendChild(renderTool(tab, c));
    }
  } else if (tr.kind === 'system') {
    el.textContent = tr.text;
  }
  return el;
}

function toolArgLabel(c) {
  try {
    const o = JSON.parse(c.args);
    return o.path || o.pattern || o.command || c.args || '';
  } catch (_) { return c.args || ''; }
}

// toolPillArg shows only the command itself (bash) or the target path/pattern,
// so inline pills stay to one line.
function toolPillArg(c) {
  const v = toolArgLabel(c);
  return String(v).replace(/\s+/g, ' ').trim();
}

// --- in-flow ticker (experiment) ---------------------------------------------
// Collapses every tool run to a SINGLE line: spinner/dot, tool name, current
// command, progress. Mutates in place instead of appending a row per call.
// Default ON (the chosen compact view); the header button turns it off, and
// that choice is remembered. The key is versioned so an "off" saved while
// this was an opt-in experiment does not silently keep it hidden.
let tickerOn = true;
try { tickerOn = localStorage.getItem('blocks.ticker.v2') !== '0'; } catch (_) {}

// the newest thing the agent is doing, across this tab's turns
function tickerState(tab) {
  let last = null, total = 0, done = 0, denied = 0, pending = false;
  for (const tr of tab.turns) {
    if (tr.kind !== 'tools') continue;
    for (const c of tr.calls) {
      total++;
      if (c.pending) { pending = true; last = c; }
      else done++;
      if ((c.ok === false && !c.cancelled) || c.verdict === 'deny') denied++;
    }
  }
  if (!last) { // nothing running: show the most recent finished call
    for (let i = tab.turns.length - 1; i >= 0 && !last; i--) {
      const tr = tab.turns[i];
      if (tr.kind === 'tools' && tr.calls.length) last = tr.calls[tr.calls.length - 1];
    }
  }
  return { last, total, done, denied, pending };
}

function tickerEl(tab) {
  const s = tickerState(tab);
  const line = document.createElement('div');
  line.className = 'turn ticker';
  if (!s.total) return line;
  // Three states. A pending call: show the command executing right now.
  // No call pending but the turn is still going: the model is thinking (or
  // writing its reply), which is NOT idle. Only when the turn has ended is it
  // idle, waiting for the user.
  const thinking = tab.turns.some((x) => x.kind === 'thinking');
  const working = !s.pending && (thinking || tab.busy);
  const live = s.pending || working;
  const cls = live ? '' : s.denied ? 'err' : '';
  const icon = live
    ? '<span class="tspin"></span>'
    : `<span class="tdot ${cls}"></span>`;
  let name, arg;
  if (s.pending && s.last) { name = s.last.tool; arg = toolPillArg(s.last); }
  else if (working) { name = thinking ? 'thinking' : 'writing'; arg = ''; }
  else { name = 'idle'; arg = 'waiting for you'; }
  line.innerHTML = icon +
    `<span class="tname">${esc(name)}</span>` +
    `<span class="targ" title="${esc(arg)}">${esc(arg)}</span>` +
    `<span class="tsep">·</span><span class="tprog">${s.done}/${s.total}</span>` +
    (s.denied ? `<span class="tsep">·</span><span class="tprog"><b>${s.denied} denied</b></span>` : '');
  line.title = 'Tool activity — click to expand all calls';
  line.onclick = () => { tab.tickerOpen = !tab.tickerOpen; rerender(); };
  return line;
}

// tickerTailEl shows the last lines a running command has printed, right under
// the ticker line, so output is visible without opening the full log.
const TAIL_LINES = 8;
function tickerTailEl(tab) {
  const s = tickerState(tab);
  const c = s.pending && s.last;
  if (!c || !c.live) return null;
  const lines = c.live.replace(/\n+$/, '').split('\n');
  const el = document.createElement('div');
  el.className = 'turn ticker-tail hl';
  el.innerHTML = highlightOutput(lines.slice(-TAIL_LINES).join('\n'));
  el.title = 'Live output — click to open the full log';
  el.onclick = () => { tab.tickerOpen = true; rerender(); };
  return el;
}

// collapseRail is the clickable left rail on an expanded tool list.
function collapseRail(onCollapse) {
  const rail = document.createElement('button');
  rail.className = 'tools-rail';
  rail.title = 'Collapse tool calls';
  rail.setAttribute('aria-label', 'Collapse tool calls');
  rail.onclick = (e) => { e.stopPropagation(); onCollapse(); };
  return rail;
}

// the raw list, only built on demand
function tickerOpenEl(tab) {
  const wrap = document.createElement('div');
  wrap.className = 'turn tool-log';
  for (const tr of tab.turns) {
    if (tr.kind !== 'tools') continue;
    for (const c of tr.calls) wrap.appendChild(renderTool(tab, c));
  }
  const hide = document.createElement('button');
  hide.className = 'pill pill-more';
  hide.textContent = 'collapse';
  hide.onclick = () => { tab.tickerOpen = false; rerender(); };
  wrap.insertBefore(hide, wrap.firstChild);
  wrap.classList.add('is-expanded');
  wrap.appendChild(collapseRail(() => { tab.tickerOpen = false; rerender(); }));
  return wrap;
}

function setTicker(on) {
  tickerOn = on;
  try { localStorage.setItem('blocks.ticker.v2', on ? '1' : '0'); } catch (_) {}
  const b = $('tickerBtn');
  if (b) { b.classList.toggle('on', on); b.textContent = on ? 'Ticker: on' : 'Ticker: off'; }
  rerender();
}


// msTxt formats a tool's run time like the mock-up: "38ms", "4.1s".
function msTxt(ms) {
  if (ms < 1) return '<1ms';
  if (ms < 1000) return Math.round(ms) + 'ms';
  return (ms / 1000).toFixed(1) + 's';
}

const verdictIcon = { allow: '\u2705', deny: '\u274c', ask: '\u2049\ufe0f' };
function judgeLabel(c) {
  if (!c.verdict) return '';
  const layer = c.layer || '';
  const verb = c.verdict === 'allow' ? 'allowed' : c.verdict === 'deny' ? 'denied' : 'needs approval';
  const reason = c.reason || verb;
  return `${layer ? layer + ': ' : ''}${reason}`;
}

function renderTool(tab, c) {
  const wrap = document.createElement('div');
  wrap.className = 'tool-wrap';

  const d = document.createElement('details');
  d.className = 'tool' + (c.ok === false && !c.pending ? ' is-error' : '');
  const s = document.createElement('summary');
  s.innerHTML = `<span class="ticon">${toolIcons[c.tool] || '•'}</span>` +
    `<span class="tname">${esc(c.tool)}</span>` +
    `<span class="targ">${esc(toolPillArg(c))}</span>` +
    (c.ms ? `<span class="tms">${msTxt(c.ms)}</span>` : '');

  // Judge status is a single glyph pinned to the end of the command line, so it
  // costs one icon of width. Clicking it toggles the full verdict (layer,
  // reason, risk). The open state lives on the call object so a rerender
  // (streamed audit/tool events) keeps it expanded.
  let detail = null;
  if (c.verdict || c.pending) {
    const cls = c.verdict ? (c.verdict === 'allow' ? 'allow' : c.verdict === 'deny' ? 'deny' : 'ask') : '';
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'jbtn' + (cls ? ' ' + cls : '');
    if (c.verdict) {
      btn.textContent = verdictIcon[cls] || '';
      btn.title = judgeLabel(c) + (c.risk ? ' · risk: ' + c.risk : '');
      btn.setAttribute('aria-expanded', c.jopen ? 'true' : 'false');
    } else {
      btn.innerHTML = '<span class="spin"></span>';
      btn.title = 'judging…';
    }
    detail = document.createElement('div');
    detail.className = 'jdetail' + (cls ? ' ' + cls : '');
    detail.hidden = !c.jopen;
    detail.textContent = judgeLabel(c) + (c.risk ? ' · risk: ' + c.risk : '');
    btn.onclick = (e) => {
      e.preventDefault();
      e.stopPropagation();
      c.jopen = !c.jopen;
      detail.hidden = !c.jopen;
      btn.setAttribute('aria-expanded', c.jopen ? 'true' : 'false');
    };
    s.appendChild(btn);
  }
  d.appendChild(s);

  const body = document.createElement('div');
  body.className = 'tbody';
  d.appendChild(body);
  wrap.appendChild(d);
  if (detail) wrap.appendChild(detail);

  // Command lines and file contents are highlighted so a long command or a
  // diff is scannable. highlightCommand already escapes, so nothing here may
  // be passed through esc() a second time.
  const cmdHtml = c.tool === 'bash'
    ? `<div class="tcmd hl">${highlightCommand(toolArgLabel(c))}</div>`
    : '';

  const load = () => {
    if (body.dataset.loaded) return;
    if (c.pending) {
      // Still running: show whatever output has streamed in so far, pinned to
      // its newest line.
      body.innerHTML = cmdHtml +
        (c.live ? `<div class="tresult hl live">${highlightOutput(c.live)}</div>` : '') +
        '<div class="tloading">running…</div>';
      const out = body.querySelector('.tresult.live');
      if (out) requestAnimationFrame(() => { out.scrollTop = out.scrollHeight; });
      return;
    }
    body.dataset.loaded = '1';
    const fpath = String(toolArgLabel(c));
    const fileTool = c.tool === 'read' || c.tool === 'write' || c.tool === 'edit';
    if (fileTool && IMAGE_EXT.test(fpath)) {
      // An image file: show the picture, not its bytes.
      const im = document.createElement('img');
      im.className = 'md-img tool-img';
      im.dataset.src = fpath;
      im.alt = basename(fpath);
      body.replaceChildren(im);
      hydrateImage(im, tab.sessionId);
      return;
    }
    if (c.tool === 'edit' && c.ok !== false) {
      // An edit shows what changed, not the whole file. The live tool_result
      // carries a hunked diff with line context; calls restored from history
      // fall back to old_string -> new_string from the arguments.
      const diff = (c.diff && c.diff.length) ? c.diff : editArgsDiff(c.args);
      if (diff) { body.innerHTML = renderDiff(diff); return; }
    }
    const showHtml = (content) => body.replaceChildren(
      htmlPreview(content, highlightFile(content, fpath), c.preview || (c.preview = {})));
    if ((c.tool === 'write' || c.tool === 'edit') && HTML_EXT.test(fpath) && c.fileContent != null) {
      showHtml(c.fileContent);
      return;
    }
    if (c.tool === 'write' || c.tool === 'edit') {
      // Cached on the call: an open entry is rebuilt on every streamed event,
      // and refetching each time would flash "loading file…" while you read.
      if (c.fileHtml) { body.innerHTML = c.fileHtml; return; }
      body.innerHTML = '<div class="tloading">loading file…</div>';
      apiGet(`/file?path=${encodeURIComponent(toolArgLabel(c))}&session_id=${encodeURIComponent(tab.sessionId || '')}`)
        .then(async (r) => {
          const txt = await r.text();
          if (!r.ok) { body.innerHTML = `<div class="tresult is-error">${esc(txt.trim())}</div>`; return; }
          let j;
          try { j = JSON.parse(txt); } catch (_) { body.innerHTML = `<div class="tresult is-error">${esc(txt.trim())}</div>`; return; }
          if (!j.error && !j.truncated && HTML_EXT.test(fpath)) {
            c.fileContent = j.content;
            showHtml(j.content);
            return;
          }
          body.innerHTML = j.error
            ? `<div class="tresult is-error">${esc(j.error)}</div>`
            : `<div class="tresult hl">${highlightFile(j.content, toolArgLabel(c))}`
              + `${j.truncated ? hlEsc('\n… (truncated)') : ''}</div>`;
          if (!j.error) c.fileHtml = body.innerHTML;
        })
        .catch((e) => { body.innerHTML = `<div class="tresult is-error">${esc(String(e))}</div>`; });
    } else if (c.text) {
      body.innerHTML = cmdHtml + `<div class="tresult hl">${highlightOutput(c.text)}</div>`;
    } else {
      body.innerHTML = cmdHtml + '<div class="tloading">no output</div>';
    }
  };
  // The open state lives on the call object, like the judge detail above: the
  // transcript is rebuilt on every streamed event, so state kept only on the
  // <details> element would be lost and every open entry would snap shut
  // whenever a new call arrived.
  d.addEventListener('toggle', () => { c.open = d.open; if (d.open) load(); });
  // A running command opens itself once it prints something, so its output is
  // visible without a click. Closing it by hand (c.open === false) sticks.
  if (c.open == null && c.pending && c.live) c.open = true;
  if (c.open) { d.open = true; load(); }
  wrap.appendChild(d);
  return wrap;
}

// ---------- scroll following ----------
// The transcript grows *after* the first paint: streamed tokens, async markdown
// and font layout, and expanding tool output all change its height later. A
// one-shot "scroll to bottom" therefore lands on a stale bottom and leaves the
// user stranded mid-transcript. Instead we track a per-tab `following` flag: as
// long as the viewport is parked at the tail, a ResizeObserver re-pins it to the
// bottom on every height change. Scrolling up disengages the follow so reading
// back through history isn't yanked away.
function atBottom() {
  return scroll.scrollHeight - scroll.scrollTop - scroll.clientHeight < 120;
}
// restoring guards the scroll listener from mistaking our own programmatic
// scrollTop writes (which fire `scroll`) for the user scrolling.
let restoring = false;
let following = true;
function pinBottom() {
  const t = activeTab();
  if (!t || !t.root || !following) return; // never auto-scroll the home page
  scroll.scrollTop = scroll.scrollHeight;
}
function lockScroll() {
  restoring = true;
  requestAnimationFrame(() => requestAnimationFrame(() => { restoring = false; }));
}
scroll.addEventListener('scroll', () => {
  if (restoring) return;
  const t = activeTab();
  following = atBottom();
  if (t) t.following = following;
}, { passive: true });

function scrollDown() { lockScroll(); requestAnimationFrame(pinBottom); }
// restoreScroll returns a tab's viewport to where the user left it. A tab with
// no remembered position (freshly opened) lands at the bottom — the latest
// messages — so you never have to scroll down to catch up.
function restoreScroll(t) {
  if (!t) return;
  following = t.following !== false;
  lockScroll();
  requestAnimationFrame(() => {
    if (!t.root) { scroll.scrollTop = 0; return; } // home page starts at top
    scroll.scrollTop = following ? scroll.scrollHeight : (t.scrollTop || 0);
  });
}
function rerender(scrollToEnd) {
  const t = activeTab();
  const prevTop = scroll.scrollTop;
  renderTranscript();
  renderTabs();
  renderPlan();
  renderBridge();
  if (scrollToEnd) { following = true; if (t) t.following = true; }
  if (following) {
    lockScroll(); pinBottom();
  } else if (t) {
    // Reading back through history: renderTranscript rebuilt the DOM and reset
    // the offset, so put the viewport back where it was.
    const top = t.scrollTop != null ? t.scrollTop : prevTop;
    lockScroll();
    requestAnimationFrame(() => { scroll.scrollTop = top; });
  }
}

// Content that changes height after the first paint (token streaming, markdown,
// fonts) re-pins the tail while the user is following.
if (typeof ResizeObserver !== 'undefined') {
  new ResizeObserver(() => { if (following) pinBottom(); }).observe(streamEl);
}

// ---------- thinking / busy ----------
function addThinking(tab) {
  tab.turns = tab.turns.filter((x) => x.kind !== 'thinking');
  tab.turns.push({ kind: 'thinking' });
}
function clearThinking(tab) {
  tab.turns = tab.turns.filter((x) => x.kind !== 'thinking');
}
// latestRoot is the project a message typed on the new-tab page lands in: the
// most recently used open project, else the root of the most recent persisted
// session (or first project) as fetched by the home page.
function latestRoot() {
  const open = state.tabs.filter((x) => x.root).sort((a, b) => (b.usedAt || 0) - (a.usedAt || 0));
  if (open.length && open[0].usedAt) return open[0].root;
  return state.lastRoot || (open.length ? open[0].root : '') || state.homeRoot || '';
}
function touchRoot(t) {
  if (!t || !t.root) return;
  t.usedAt = Date.now();
  state.lastRoot = t.root;
}
// composeRoot is the root a send from tab t will use (its own, or the latest).
function composeRoot(t) { return t ? (t.root || latestRoot()) : ''; }
function updateComposer() {
  const t = activeTab();
  input.disabled = !composeRoot(t);
  const busy = !!(t && t.busy);
  // While the agent runs, the send button stays a send button: pressing it
  // queues the message for the next round. Stopping is a separate control.
  sendBtn.classList.remove('stop');
  sendBtn.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4"><path d="M12 19V5M5 12l7-7 7 7"/></svg>';
  sendBtn.disabled = !composeRoot(t);
  sendBtn.title = busy ? 'Queue for the next round' : 'Send';
  const stopBtn = $('stopBtn');
  if (stopBtn) stopBtn.hidden = !busy;
  $('modelName').textContent = activeChatModel() || '—';
  const nitroChip = $('nitroChip');
  if (nitroChip) {
    nitroChip.hidden = isClaude();
    nitroChip.firstChild.textContent = state.settings.nitro ? 'Nitro ' : 'Normal ';
    nitroChip.classList.toggle('on', !!state.settings.nitro);
  }
  const mode = MODES.find((m) => m.id === state.settings.mode) || MODES[0];
  const modeChip = $('modeChip');
  if (modeChip) {
    $('modeName').textContent = mode.label;
    modeChip.classList.toggle('on', mode.id !== 'default');
    modeChip.classList.toggle('warn', !!mode.warn);
    modeChip.title = mode.hint;
  }
  const rootLabel = $('rootLabel');
  const cr = composeRoot(t);
  rootLabel.textContent = t && t.root ? t.root : (cr ? 'new session in ' + basename(cr) : 'no folder');
  rootLabel.title = cr || '';
}
function setBusy(tab, b) {
  tab.busy = b;
  if (b) startWatch(tab); else stopWatch(tab);
  if (!b) { clearThinking(tab); settleCalls(tab); }
  renderTabs();
  updateComposer();
  if (swRepaint) swRepaint();
}

// settleCalls closes out tool calls still marked pending once the turn is over.
// A cancelled turn (Esc / stop) can end without a tool_result for the call in
// flight, which would otherwise leave the ticker stuck on "running" forever.
function settleCalls(tab) {
  for (const tr of tab.turns) {
    if (tr.kind !== 'tools') continue;
    for (const c of tr.calls) {
      if (!c.pending) continue;
      c.pending = false;
      c.ok = false;
      c.cancelled = true;
      c.live = null;
      if (!c.text) c.text = '[cancelled]';
    }
    tr.closed = true;
  }
}

// While the agent is running, poll authoritative status as a safety net: if the
// live stream dropped a permission request, this surfaces the card instead of
// leaving the turn stuck on "judging…" forever.
const watchers = new Map();
function startWatch(tab) {
  if (watchers.has(tab.id)) return;
  const iv = setInterval(() => { reconcile(tab); kickTabSpinners(); }, 2500);
  watchers.set(tab.id, iv);
}
function stopWatch(tab) {
  const iv = watchers.get(tab.id);
  if (iv) { clearInterval(iv); watchers.delete(tab.id); }
}

// The tab spinner is a long-lived node (renderTabs reuses it so clicks are not
// aborted), so its CSS animation is never recreated. WebKit's compositor can
// leave such an infinite animation frozen (notably after the window was
// hidden, occluded or lost focus) while the agent keeps running. Restart it
// periodically, phase-locked to the wall clock so the restart is invisible.
function kickSpinner(el) {
  const SPIN_MS = 700; // matches `animation: spin .7s` in style.css
  el.style.animation = 'none';
  void el.offsetWidth; // force a style flush so the animation is re-created
  el.style.animation = '';
  el.style.animationDelay = -(Date.now() % SPIN_MS) + 'ms';
}
function kickTabSpinners() {
  document.querySelectorAll('#tabbar .tab-spin').forEach(kickSpinner);
}
document.addEventListener('visibilitychange', () => { if (!document.hidden) kickTabSpinners(); });
window.addEventListener('focus', kickTabSpinners);
window.addEventListener('pageshow', kickTabSpinners);

// ---------- SSE ----------
function connectEvents() {
  fetch('/events', { headers: AUTH }).then((resp) => {
    const reader = resp.body.getReader();
    const dec = new TextDecoder();
    let buf = '';
    // Reconcile every session once the stream is (re)connected: a permission
    // request or completion that fired while we were disconnected would
    // otherwise leave a card stuck on "judging…" with no way forward.
    reconcileAll();
    const pump = () => reader.read().then(({ value, done }) => {
      if (done) { setTimeout(connectEvents, 500); return; }
      buf += dec.decode(value, { stream: true });
      let i;
      while ((i = buf.indexOf('\n\n')) >= 0) {
        const chunk = buf.slice(0, i); buf = buf.slice(i + 2);
        for (const line of chunk.split('\n')) {
          if (line.startsWith('data:')) {
            try { onEvent(JSON.parse(line.slice(5).trim())); } catch (_) {}
          }
        }
      }
      pump();
    }).catch(() => setTimeout(connectEvents, 500));
    pump();
  }).catch(() => setTimeout(connectEvents, 800));
}

// reconcile pulls authoritative state from the server and repairs the tab if a
// live event was missed.
async function reconcile(tab) {
  if (!tab || !tab.sessionId) return;
  let j;
  try {
    const r = await apiGet('/status?session_id=' + encodeURIComponent(tab.sessionId));
    if (!r.ok) return;
    j = await r.json();
  } catch (_) { return; }
  let changed = false;
  if (j.pending) {
    if (!tab.pending || tab.pending.call_id !== j.pending.call_id) {
      tab.pending = j.pending;
      changed = true;
    }
  } else if (tab.pending) {
    tab.pending = null;
    changed = true;
  }
  if (!j.running && tab.busy) { setBusy(tab, false); changed = true; }
  // The reverse also happens: a turn the tab never saw start (e.g. it was
  // running before this tab bound to the session). A stale reply here is
  // harmless — the busy watcher re-polls and clears it.
  else if (j.running && !tab.busy) { setBusy(tab, true); changed = true; }
  // Reconcile pending (queued) user bubbles against the server's queue so a
  // missed event can't leave a stale hourglass behind or a queued message
  // invisible. Match by text with a multiset so duplicates are handled.
  const counts = new Map();
  for (const text of (j.queue || [])) counts.set(text, (counts.get(text) || 0) + 1);
  for (const x of tab.turns) {
    if (x.kind !== 'user' || !x.pending) continue;
    const c = counts.get(x.text) || 0;
    if (c > 0) counts.set(x.text, c - 1);
    else { x.pending = false; changed = true; }
  }
  for (const [text, c] of counts) {
    for (let i = 0; i < c; i++) { tab.turns.push({ kind: 'user', text, pending: true }); changed = true; }
  }
  if (changed && tab.id === state.activeId) {
    syncPermit();
    rerender();
  }
}
function reconcileAll() { for (const t of state.tabs) reconcile(t); }

// findCall locates a tool call by id, newest run first.
function findCall(tab, id) {
  for (let i = tab.turns.length - 1; i >= 0; i--) {
    const tr = tab.turns[i];
    if (tr.kind !== 'tools') continue;
    const c = tr.calls.find((x) => x.call_id === id);
    if (c) return c;
  }
  return null;
}

// rerenderSoon coalesces bursts (streamed command output) into one repaint
// per frame instead of rebuilding the transcript for every chunk.
let rerenderQueued = false;
function rerenderSoon() {
  if (rerenderQueued) return;
  rerenderQueued = true;
  requestAnimationFrame(() => { rerenderQueued = false; rerender(); });
}

function onEvent(e) {
  // Route by session id so an event for a background session can never be
  // painted onto whichever tab happens to be active. Only events with no
  // session (rare) fall back to the active tab.
  const tab = e.session_id ? tabBySession(e.session_id) : activeTab();
  if (!tab) return;
  switch (e.type) {
    case 'queued':
      // Optimistically rendered when the user pressed Enter; nothing to do.
      return;
    case 'user': {
      // The agent folded a queued message into the transcript. Clear the
      // hourglass on the matching bubble (or add one if we never showed it).
      // The bubble moves to where the model actually received it, after any
      // tool activity that ran while it waited in the queue.
      const pend = tab.turns.find((x) => x.kind === 'user' && x.pending && x.text === (e.text || ''));
      for (const t of tab.turns) if (t.kind === 'tools' && !t.closed) t.closed = true;
      if (pend) {
        pend.pending = false;
        pend.sending = false;
        tab.turns = tab.turns.filter((x) => x !== pend);
        tab.turns.push(pend);
      } else tab.turns.push({ kind: 'user', text: e.text || '', images: e.images || [] });
      if (tab.id === state.activeId) rerender();
      return;
    }
    case 'token': {
      clearThinking(tab);
      const last = tab.turns[tab.turns.length - 1];
      if (!last || last.kind !== 'assistant') {
        // The agent finished its commands and is writing prose again: seal the
        // previous run so it collapses to pills.
        for (const t of tab.turns) if (t.kind === 'tools' && !t.closed) t.closed = true;
        tab.turns.push({ kind: 'assistant', text: '' });
      }
      tab.turns[tab.turns.length - 1].text += e.text || '';
      if (tab.id === state.activeId) rerender();
      return;
    }
    case 'thinking':
      addThinking(tab);
      if (tab.id === state.activeId) rerender();
      return;
    case 'tool_call': {
      clearThinking(tab);
      let run = tab.turns[tab.turns.length - 1];
      if (!run || run.kind !== 'tools' || run.closed) {
        run = { kind: 'tools', calls: [], closed: false };
        tab.turns.push(run);
      }
      run.calls.push({ tool: e.tool, args: e.args, call_id: e.call_id, pending: true, text: '' });
      if (tab.id === state.activeId) rerender();
      return;
    }
    case 'audit': {
      const run = tab.turns[tab.turns.length - 1];
      if (run && run.kind === 'tools') {
        const c = run.calls.find((x) => x.call_id === e.call_id) || run.calls[run.calls.length - 1];
        if (c) { c.verdict = e.verdict; c.layer = e.layer; c.reason = e.reason; c.risk = e.risk; }
      }
      if (tab.id === state.activeId) rerender();
      return;
    }
    case 'tool_output': {
      // Live output of a running command, appended chunk by chunk. The final
      // tool_result replaces it with the complete text.
      const c = findCall(tab, e.call_id);
      if (c && c.pending) {
        c.live = (c.live || '') + (e.text || '');
        if (tab.id === state.activeId) rerenderSoon();
      }
      return;
    }
    case 'tool_result': {
      const run = tab.turns[tab.turns.length - 1];
      if (run && run.kind === 'tools') {
        const c = run.calls.find((x) => x.call_id === e.call_id) || run.calls[run.calls.length - 1];
        if (c) {
          c.pending = false; c.ok = e.ok; c.text = e.text || ''; c.live = null;
          if (e.diff) c.diff = e.diff;
          if (e.duration_ms) c.ms = e.duration_ms;
        }
      }
      // A call can end while its approval card is still up (e.g. the user
      // sent a message instead of answering): drop the stale card.
      if (tab.pending && tab.pending.call_id === e.call_id) clearPending(tab);
      if (tab.id === state.activeId) rerender();
      return;
    }
    case 'permission_request':
      tab.pending = e;
      if (tab.id === state.activeId) syncPermit();
      return;
    case 'todos':
      tab.todos = e.todos || [];
      if (tab.id === state.activeId) renderPlan();
      return;
    case 'subagents':
      tab.subs = e.subagents || null;
      // If the focused subagent vanished (removed/finished), drop the focus.
      if (tab.focusedSub && !(tab.subs && (tab.subs.all || []).some((s) => s.id === tab.focusedSub))) {
        tab.focusedSub = null;
      }
      if (tab.id === state.activeId) renderBridge();
      return;
    case 'error':
      clearThinking(tab);
      tab.turns.push({ kind: 'error', text: e.text || 'error' });
      tab.turns = tab.turns.filter((x) => x.kind !== 'thinking');
      clearPending(tab);
      clearQueued(tab);
      setBusy(tab, false);
      if (tab.id === state.activeId) rerender(true);
      return;
    case 'done':
      clearThinking(tab);
      clearPending(tab);
      clearQueued(tab);
      setBusy(tab, false);
      if (tab.id === state.activeId) rerender(true);
      return;
  }
}

// ---------- permission card ----------
let permitButtons = [];
// clearPermit removes the card from the DOM. The card is a view of the active
// tab's pending approval, never a standalone widget.
function clearPermit() {
  $('permitHost').innerHTML = '';
  permitButtons = [];
}
// syncPermit paints exactly the active tab's pending approval (or nothing).
// Every tab switch, turn end and live event funnels through here, so a request
// is always shown on the session that raised it and nowhere else.
function syncPermit() {
  const t = activeTab();
  if (t && t.pending) showPermit(t.pending);
  else clearPermit();
}
// Clear a tab's pending approval. Used when a turn ends so a stale card can
// never outlive its request.
function clearPending(tab) {
  if (!tab || !tab.pending) return;
  tab.pending = null;
  if (tab.id === state.activeId) clearPermit();
}
// clearQueued settles any optimistic "pending" user bubbles once the turn is
// over, so no hourglass outlives its message.
function clearQueued(tab) {
  if (!tab) return;
  for (const x of tab.turns) if (x.kind === 'user' && x.pending) x.pending = false;
}
function showPermit(e) {
  let body;
  if (e.diff && e.diff.length) {
    body = renderDiff(e.diff);
  } else {
    let args = e.args || '';
    try {
      const o = JSON.parse(args);
      if (o.command) args = o.command; else args = JSON.stringify(o, null, 2);
    } catch (_) {}
    body = `<pre>${esc(args)}</pre>`;
  }
  const host = $('permitHost');
  host.innerHTML = `
    <div class="permit"><div class="card">
      <div class="ptitle"><span class="dot"></span> Approve <b>&nbsp;${esc(e.tool)}</b>?</div>
      <div class="pwhy">${esc(e.reason || 'This action needs your approval')}${e.risk ? ' · risk: ' + esc(e.risk) : ''}</div>
      ${body}
      <div class="prow">
        <button class="btn primary" data-i="0">Allow once</button>
        <button class="btn ghost" data-i="1">Allow for session</button>
        ${e.outside ? '<button class="btn ghost" data-i="3">Allow all outside reads (session)</button>' : ''}
        <button class="btn danger" data-i="2">Deny</button>
      </div>
      <div class="pkbd">← → to choose · Enter to confirm · Esc to deny</div>
    </div></div>`;
  permitButtons = Array.from(host.querySelectorAll('.btn'));
  permitButtons.forEach((b) => {
    b.onclick = () => respondPermit(Number(b.dataset.i));
    b.onmouseenter = () => setPermitFocus(permitButtons.indexOf(b));
  });
  setPermitFocus(0);
}
// renderDiff turns a unified diff into a colored patch: removed lines red,
// added lines green, context dim, hunk headers accented. Every line is escaped.
function renderDiff(diff) {
  const rows = diff.map((l) => {
    if (l.kind === '@') return `<span class="dline hunk">${esc(l.text)}</span>`;
    const cls = l.kind === '-' ? 'del' : l.kind === '+' ? 'add' : 'ctx';
    return `<span class="dline ${cls}"><span class="dsign">${esc(l.kind)}</span>${esc(l.text)}</span>`;
  }).join('');
  return `<pre class="diff">${rows}</pre>`;
}
// editArgsDiff builds a plain old -> new patch from an edit call's arguments.
// It is the fallback for calls restored from history, where the applied diff
// (with file line numbers and context) was not persisted.
function editArgsDiff(args) {
  let a;
  try { a = typeof args === 'string' ? JSON.parse(args) : args; } catch (_) { return null; }
  if (!a || typeof a.old_string !== 'string' || typeof a.new_string !== 'string') return null;
  const lines = (s) => { const l = s.split('\n'); if (l.length && l[l.length - 1] === '') l.pop(); return l; };
  const ol = lines(a.old_string), nl = lines(a.new_string);
  return [
    { kind: '@', text: a.replace_all ? '@@ every occurrence @@' : '@@ edit @@' },
    ...ol.map((text) => ({ kind: '-', text })),
    ...nl.map((text) => ({ kind: '+', text })),
  ];
}
function setPermitFocus(i) {
  permitButtons.forEach((b, j) => b.classList.toggle('kbd-focus', j === i));
  permitButtons.forEach((b, j) => { b.tabIndex = j === i ? 0 : -1; });
  if (permitButtons[i]) permitButtons[i].focus();
}
function currentPermitIndex() {
  return Math.max(0, permitButtons.findIndex((b) => b.classList.contains('kbd-focus')));
}
// respondPermit answers the active tab's pending request. The session id comes
// from that tab, so the response can never land on a different session.
function respondPermit(i) {
  const tab = activeTab();
  const e = tab && tab.pending;
  if (!e) return;
  tab.pending = null;
  clearPermit();
  const allow = i !== 2;
  const scope = i === 3 ? 'read_outside' : '';
  api('/permission', { id: e.call_id, allow, remember: i === 1 || i === 3, scope, session_id: tab.sessionId });
  focusInput();
}
document.addEventListener('keydown', (ev) => {
  if (!permitButtons.length) return;
  if (ev.key === 'ArrowLeft' || ev.key === 'ArrowRight') {
    ev.preventDefault();
    const n = permitButtons.length;
    const d = ev.key === 'ArrowRight' ? 1 : -1;
    setPermitFocus((currentPermitIndex() + d + n) % n);
  } else if (ev.key === 'Tab') {
    ev.preventDefault();
    const n = permitButtons.length;
    setPermitFocus((currentPermitIndex() + (ev.shiftKey ? n - 1 : 1)) % n);
  } else if (ev.key === 'Enter') {
    ev.preventDefault();
    respondPermit(currentPermitIndex());
  } else if (ev.key === 'Escape') {
    ev.preventDefault();
    respondPermit(2);
  }
}, true);

// ---------- composer ----------
function autosize() {
  const prev = composerBox.offsetHeight;
  input.style.height = 'auto';
  input.style.height = Math.min(input.scrollHeight, 200) + 'px';
  const growth = composerBox.offsetHeight - prev;
  if (growth > 0) scroll.scrollTop += growth;
}
function focusInput() { if (!input.disabled) input.focus(); }

sendBtn.onclick = () => { send(); };
const stopBtnEl = $('stopBtn');
if (stopBtnEl) stopBtnEl.onclick = () => {
  const t = activeTab();
  if (t) api('/cancel', { session_id: t.sessionId });
};
input.addEventListener('input', () => { const t = activeTab(); if (t) t.draft = input.value; autosize(); updateGhost(); });
input.addEventListener('scroll', positionGhost);
input.addEventListener('focus', () => composerBox.classList.add('focus'));
input.addEventListener('blur', () => composerBox.classList.remove('focus'));
input.addEventListener('keydown', (ev) => {
  if (ghostVisible) {
    if (ev.key === 'Tab' || (ev.key === 'ArrowRight' && input.selectionStart === input.value.length)) {
      ev.preventDefault(); acceptGhost(); return;
    }
    if (ev.key === 'Escape') { ev.preventDefault(); clearGhost(); return; }
  }
  if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) { ev.preventDefault(); send(); }
});
input.addEventListener('click', updateGhost);
input.addEventListener('keyup', (ev) => { if (ev.key.startsWith('Arrow') || ev.key === 'End' || ev.key === 'Home') updateGhost(); });

// ---------- image attachments ----------
// Pasted, dropped or picked images wait in a per-tab tray above the textarea
// and ride along with the next message. Large images are downscaled so the
// payload stays small and within what vision models accept.
const ATTACH_MAX_SIDE = 1568;
const ATTACH_MAX_BYTES = 3.5 * 1024 * 1024;
const ATTACH_MAX_COUNT = 10;
const ATTACH_TYPES = ['image/png', 'image/jpeg', 'image/gif', 'image/webp'];
const attachInput = $('attachInput');

function imageURL(img) { return 'data:' + img.media_type + ';base64,' + img.data; }

function readAsDataURL(blob) {
  return new Promise((resolve, reject) => {
    const fr = new FileReader();
    fr.onload = () => resolve(fr.result);
    fr.onerror = () => reject(fr.error);
    fr.readAsDataURL(blob);
  });
}
function loadImage(url) {
  return new Promise((resolve, reject) => {
    const im = new Image();
    im.onload = () => resolve(im);
    im.onerror = () => reject(new Error('could not decode image'));
    im.src = url;
  });
}
function splitDataURL(url) {
  const m = /^data:([^;,]+);base64,(.*)$/.exec(url);
  return m ? { media_type: m[1], data: m[2] } : null;
}

// fileToAttachment turns a pasted/dropped file into {media_type, data},
// re-encoding it when it is too big or not a type the models accept.
async function fileToAttachment(file) {
  const url = await readAsDataURL(file);
  const im = await loadImage(url);
  const w = im.naturalWidth, h = im.naturalHeight;
  const ok = ATTACH_TYPES.includes(file.type);
  if (ok && Math.max(w, h) <= ATTACH_MAX_SIDE && file.size <= ATTACH_MAX_BYTES) {
    return splitDataURL(url);
  }
  const scale = Math.min(1, ATTACH_MAX_SIDE / Math.max(w, h));
  const cw = Math.max(1, Math.round(w * scale)), ch = Math.max(1, Math.round(h * scale));
  const c = document.createElement('canvas');
  c.width = cw; c.height = ch;
  const g = c.getContext('2d');
  // Screenshots stay crisp as PNG; fall back to JPEG when PNG is still heavy.
  g.drawImage(im, 0, 0, cw, ch);
  let out = c.toDataURL('image/png');
  if (out.length * 0.75 > ATTACH_MAX_BYTES) {
    g.fillStyle = '#fff'; g.fillRect(0, 0, cw, ch); g.drawImage(im, 0, 0, cw, ch);
    out = c.toDataURL('image/jpeg', 0.85);
  }
  return splitDataURL(out);
}

async function addAttachments(files) {
  const t = activeTab();
  if (!composeRoot(t)) return;
  t.attachments = t.attachments || [];
  for (const f of files) {
    if (!f || !f.type || !f.type.startsWith('image/')) continue;
    if (t.attachments.length >= ATTACH_MAX_COUNT) break;
    try {
      const a = await fileToAttachment(f);
      if (a) t.attachments.push(a);
    } catch (err) {
      t.turns.push({ kind: 'error', text: 'Could not attach image: ' + (err.message || err) });
      rerender(true);
    }
  }
  renderAttachments();
  focusInput();
}

function renderAttachments() {
  const attachTray = $('attachTray');
  if (!attachTray) return;
  const t = activeTab();
  const list = (t && t.attachments) || [];
  attachTray.innerHTML = '';
  attachTray.hidden = list.length === 0;
  list.forEach((a, i) => {
    const cell = document.createElement('div');
    cell.className = 'attach-thumb';
    const im = document.createElement('img');
    im.src = imageURL(a);
    im.alt = 'attachment';
    im.onclick = () => openLightbox(im.src);
    const x = document.createElement('button');
    x.className = 'attach-x';
    x.title = 'Remove';
    x.textContent = '×';
    x.onclick = (ev) => { ev.stopPropagation(); t.attachments.splice(i, 1); renderAttachments(); focusInput(); };
    cell.append(im, x);
    attachTray.appendChild(cell);
  });
}

function openLightbox(src) {
  const box = document.createElement('div');
  box.className = 'lightbox';
  const im = document.createElement('img');
  im.src = src;
  box.appendChild(im);
  const close = () => { box.remove(); document.removeEventListener('keydown', onKey, true); };
  const onKey = (ev) => { if (ev.key === 'Escape') { ev.preventDefault(); ev.stopPropagation(); close(); } };
  box.onclick = close;
  document.addEventListener('keydown', onKey, true);
  document.body.appendChild(box);
}

function clipboardImages(dt) {
  const out = [];
  if (!dt) return out;
  for (const it of dt.items || []) {
    if (it.kind === 'file' && it.type.startsWith('image/')) {
      const f = it.getAsFile();
      if (f) out.push(f);
    }
  }
  if (!out.length) for (const f of dt.files || []) if (f.type.startsWith('image/')) out.push(f);
  return out;
}

input.addEventListener('paste', (ev) => {
  const imgs = clipboardImages(ev.clipboardData);
  if (!imgs.length) return;
  // Keep any text that came along (e.g. copying from a doc); only swallow the
  // paste when the clipboard holds nothing but the image.
  if (!ev.clipboardData.getData('text/plain')) ev.preventDefault();
  addAttachments(imgs);
});
composerBox.addEventListener('dragover', (ev) => {
  if (ev.dataTransfer && [...ev.dataTransfer.types].includes('Files')) {
    ev.preventDefault();
    composerBox.classList.add('drop');
  }
});
composerBox.addEventListener('dragleave', () => composerBox.classList.remove('drop'));
composerBox.addEventListener('drop', (ev) => {
  composerBox.classList.remove('drop');
  const imgs = clipboardImages(ev.dataTransfer);
  if (!imgs.length) return;
  ev.preventDefault();
  addAttachments(imgs);
});
$('plusChip').onclick = () => { if (!input.disabled) attachInput.click(); };
attachInput.onchange = () => { addAttachments([...attachInput.files]); attachInput.value = ''; };

async function send() {
  const t = activeTab();
  const text = input.value.trim();
  const images = (t && t.attachments) || [];
  if ((!text && !images.length) || !t) return;
  if (!t.root) {
    // New-tab page: start a fresh session in the latest project, then send.
    const root = latestRoot();
    if (!root || t.opening) return;
    t.opening = true;
    input.value = '';
    t.draft = '';
    t.attachments = [];
    renderAttachments();
    autosize();
    clearGhost();
    try { await openSession(t, root); } finally { t.opening = false; }
    if (!t.sessionId) {
      // Session failed to open; give the text back so it isn't lost.
      if (t.id === state.activeId && !input.value) { input.value = text; autosize(); }
      t.draft = text;
      return;
    }
  } else {
    input.value = '';
    t.draft = '';
    t.attachments = [];
    renderAttachments();
    autosize();
    clearGhost();
  }
  await submit(t, text, images);
}

// submit posts a message to the tab's session: queued if the agent is mid-turn,
// otherwise starting a new turn.
async function submit(t, text, images) {
  touchRoot(t);
  const payload = { text, session_id: t.sessionId };
  if (images.length) payload.images = images;
  if (t.busy) {
    // The agent is mid-turn: queue this message instead of interrupting it.
    // The server folds every queued message into the next round.
    t.turns.push({ kind: 'user', text, images, pending: true, queueId: uid() });
    if (t.id === state.activeId) rerender(true);
    try {
      const r = await api('/message', payload);
      if (r.status >= 300) throw new Error((await r.text()).trim());
    } catch (err) {
      // Roll back the optimistic bubble if the server refused it.
      t.turns = t.turns.filter((x) => !(x.kind === 'user' && x.pending && x.text === text));
      t.turns.push({ kind: 'error', text: String(err.message || err) });
      if (t.id === state.activeId) rerender(true);
    }
    return;
  }
  t.turns.push({ kind: 'user', text, images });
  // First message names the tab, matching the server-side auto-title.
  if (t.title === 'New Tab' || t.title === basename(t.root)) {
    const name = text || 'Image';
    t.title = name.length > 60 ? name.slice(0, 60).trim() + '…' : name;
    renderTabs();
  }
  setBusy(t, true);
  rerender(true);
  try {
    const r = await api('/message', payload);
    if (r.status >= 300) throw new Error((await r.text()).trim());
  } catch (err) {
    t.turns.push({ kind: 'error', text: String(err.message || err) });
    setBusy(t, false);
    rerender(true);
  }
}

// retractQueued removes a still-queued message before the agent picks it up.
async function retractQueued(tab, turn) {
  if (!tab || !turn || !turn.pending) return;
  try {
    const r = await api('/queue', { session_id: tab.sessionId, text: turn.text });
    if (r.status >= 300) return;
  } catch (_) { return; }
  tab.turns = tab.turns.filter((x) => x !== turn);
  if (tab.id === state.activeId) rerender();
}

// editQueued pulls a still-queued message back into the composer so it can be
// changed and re-sent.
async function editQueued(tab, turn) {
  if (!tab || !turn || !turn.pending) return;
  try {
    const r = await api('/queue', { session_id: tab.sessionId, text: turn.text });
    if (r.status >= 300) return;
  } catch (_) { return; }
  tab.turns = tab.turns.filter((x) => x !== turn);
  const text = turn.text || '';
  const images = turn.images || [];
  if (tab.id === state.activeId) {
    const cur = input.value.trim();
    input.value = cur ? text + '\n\n' + cur : text;
    tab.draft = input.value;
    tab.attachments = [...images, ...(tab.attachments || [])];
    renderAttachments();
    autosize();
    clearGhost();
    rerender();
    input.focus();
    input.setSelectionRange(text.length, text.length);
  } else {
    tab.draft = tab.draft ? text + '\n\n' + tab.draft : text;
    tab.attachments = [...images, ...(tab.attachments || [])];
  }
}

// sendQueuedNow delivers the queue to the running turn without stopping it:
// the server moves a running command to the background (telling the model how
// to check on it), skips calls that have not started, and hands the queued
// messages to the model right away. The bubbles settle on the "user" event.
async function sendQueuedNow(tab, turn) {
  if (!tab || !turn || !turn.pending || turn.sending) return;
  const queued = tab.turns.filter((x) => x.kind === 'user' && x.pending);
  for (const x of queued) x.sending = true;
  if (tab.id === state.activeId) rerender();
  let ok = false;
  try {
    const r = await api('/queue', { session_id: tab.sessionId, action: 'now' });
    ok = r.status < 300 && (await r.json()).interjected;
  } catch (_) { /* leave it queued */ }
  if (!ok) {
    // Nothing to nudge (the turn just ended or already took it): restore the
    // links; the queue still delivers on its own.
    for (const x of queued) x.sending = false;
    if (tab.id === state.activeId) rerender();
  }
}

// ---------- ghost completion ----------
let ghostVisible = false, ghostSuggestion = '', ghostPrefix = '', ghostStart = -1;
function currentWord() {
  const pos = input.selectionStart;
  const before = input.value.slice(0, pos);
  const m = before.match(/[A-Za-z_][A-Za-z0-9_]*$/);
  if (!m) return null;
  return { prefix: m[0], start: pos - m[0].length };
}
function bestSuggestion(prefix) {
  const low = prefix.toLowerCase();
  let best = '';
  for (const w of state.words) {
    if (w.length <= prefix.length) continue;
    if (w.toLowerCase().startsWith(low)) { if (!best || w.length < best.length) best = w; }
  }
  return best;
}
function updateGhost() {
  clearGhost();
  if (input.disabled || input.selectionStart !== input.selectionEnd) return;
  const cw = currentWord();
  if (!cw || cw.prefix.length < 2) return;
  const s = bestSuggestion(cw.prefix);
  if (!s) return;
  ghostPrefix = cw.prefix; ghostStart = cw.start; ghostSuggestion = s;
  ghostVisible = true;
  renderGhost();
}
function renderGhost() {
  let g = $('ghost');
  if (!g) { g = document.createElement('span'); g.id = 'ghost'; g.className = 'ghost-text'; composerBox.appendChild(g); }
  g.textContent = ghostSuggestion.slice(ghostPrefix.length);
  positionGhost();
}
function positionGhost() {
  const g = $('ghost');
  if (!g || !ghostVisible) return;
  const pos = caretCoords(input, ghostStart + ghostPrefix.length);
  const ir = input.getBoundingClientRect();
  const br = composerBox.getBoundingClientRect();
  g.style.left = (ir.left - br.left + pos.left - input.scrollLeft) + 'px';
  g.style.top = (ir.top - br.top + pos.top - input.scrollTop) + 'px';
}
function caretCoords(ta, index) {
  const cs = getComputedStyle(ta);
  const mirror = document.createElement('div');
  for (const p of ['fontFamily', 'fontSize', 'fontWeight', 'lineHeight', 'letterSpacing', 'paddingTop', 'paddingLeft', 'paddingRight', 'paddingBottom', 'borderTopWidth', 'borderLeftWidth', 'boxSizing', 'width', 'whiteSpace', 'wordWrap', 'overflowWrap']) {
    mirror.style[p] = cs[p];
  }
  mirror.style.position = 'absolute';
  mirror.style.visibility = 'hidden';
  mirror.style.whiteSpace = 'pre-wrap';
  mirror.style.wordWrap = 'break-word';
  mirror.style.top = '0'; mirror.style.left = '0';
  mirror.style.height = 'auto';
  mirror.textContent = ta.value.slice(0, index);
  const marker = document.createElement('span');
  marker.textContent = '\u200b';
  mirror.appendChild(marker);
  document.body.appendChild(mirror);
  // The inline marker's offsetTop is the font box top (vertically centered in the
  // line box), which sits a few px below the textarea's first line. Derive the
  // line-box top from the line index and line-height instead.
  const lh = parseFloat(cs.lineHeight) || 21;
  const line = (ta.value.slice(0, index).match(/\n/g) || []).length;
  const out = { left: marker.offsetLeft, top: line * lh };
  document.body.removeChild(mirror);
  return out;
}
function acceptGhost() {
  if (!ghostVisible) return;
  const end = ghostStart + ghostPrefix.length;
  input.value = input.value.slice(0, ghostStart) + ghostSuggestion + input.value.slice(end);
  const caret = ghostStart + ghostSuggestion.length;
  input.setSelectionRange(caret, caret);
  const t = activeTab(); if (t) t.draft = input.value;
  autosize();
  clearGhost();
  updateGhost();
}
function clearGhost() {
  ghostVisible = false;
  const g = $('ghost');
  if (g) g.remove();
}

// ---------- session / settings ----------
async function openSession(tab, root) {
  tab.root = root;
  tab.turns = [];
  tab.todos = [];
  tab.subs = null;
  tab.focusedSub = null;
  try {
    const r = await api('/session', { root });
    const j = await r.json();
    if (r.status >= 300) throw new Error(j.error || r.status);
    tab.sessionId = j.id;
    tab.projectId = j.project_id || '';
    tab.title = basename(root) || 'Session';
    touchRoot(tab);
    input.disabled = false;
    tab.turns.push({ kind: 'system', text: 'session · ' + root });
    renderTabs();
    if (tab.id === state.activeId) { rerender(true); focusInput(); }
    loadWords(tab);
    loadBridge();
  } catch (e) {
    tab.turns.push({ kind: 'error', text: 'session: ' + (e.message || e) });
    tab.title = 'Error';
    renderTabs();
    if (tab.id === state.activeId) rerender(true);
  }
}
async function loadWords(tab) {
  try {
    const r = await apiGet('/completion?session_id=' + encodeURIComponent(tab.sessionId || ''));
    const j = await r.json();
    if (j.words) state.words = j.words;
  } catch (_) {}
}

// resumeTab restores a persisted session's transcript into a fresh tab and
// returns the tab that now shows the session (callers should select that one).
// If another tab already has the session, that tab is returned and the blank
// `tab` is discarded: two tabs bound to one session would split its live
// events (routing picks the first match) and hide the running turn.
async function resumeTab(tab, sessionId) {
  const existing = state.tabs.find((x) => x !== tab && (x.sessionId === sessionId || x.resuming === sessionId));
  if (existing) {
    if (!tab.sessionId && !tab.resuming) {
      const i = state.tabs.indexOf(tab);
      if (i >= 0) state.tabs.splice(i, 1);
      if (state.activeId === tab.id) state.activeId = existing.id;
      renderTabs();
    }
    reconcile(existing);
    return existing;
  }
  tab.resuming = sessionId;
  try {
    const r = await api('/resume', { id: sessionId });
    const j = await r.json();
    if (r.status >= 300) throw new Error(j.error || r.status);
    tab.sessionId = j.id;
    tab.root = j.root || '';
    tab.projectId = j.project_id || '';
    tab.title = j.title || basename(tab.root) || 'Session';
    tab.turns = [];
    tab.todos = j.todos || [];
    touchRoot(tab);
    input.disabled = false;
    tab.turns.push({ kind: 'system', text: 'resumed · ' + tab.root });
    // Audit entries restore each call's judge verdict, matched by call_id.
    const auditByCall = new Map();
    for (const a of (j.audit || [])) {
      if (a.call_id) auditByCall.set(a.call_id, a);
      else auditByCall.set(a.tool + ':' + a.args, a);
    }
    const msgs = j.messages || [];
    const resultById = new Map();
    const msById = new Map();
    for (const m of msgs) {
      if (m.role === 'tool' && m.tool_call_id) {
        resultById.set(m.tool_call_id, m.content || '');
        if (m.duration_ms) msById.set(m.tool_call_id, m.duration_ms);
      }
    }
    for (const m of msgs) {
      if (m.role === 'user') {
        tab.turns.push({ kind: 'user', text: m.content || '', images: m.images || [] });
      } else if (m.role === 'assistant') {
        if (m.content) tab.turns.push({ kind: 'assistant', text: m.content });
        const calls = m.tool_calls || [];
        if (calls.length) {
          const run = { kind: 'tools', calls: [], closed: true, expanded: false };
          for (const c of calls) {
            const a = auditByCall.get(c.id) || auditByCall.get(c.function.name + ':' + c.function.arguments) || {};
            const hasResult = resultById.has(c.id);
            // In a live turn a call without a result is still executing (or
            // awaiting approval), not failed.
            const inFlight = !!j.running && !hasResult;
            if (inFlight) run.closed = false;
            run.calls.push({
              tool: c.function.name,
              args: c.function.arguments,
              call_id: c.id,
              pending: inFlight,
              ok: hasResult,
              text: resultById.get(c.id) || '',
              ms: msById.get(c.id),
              verdict: a.verdict,
              layer: a.layer,
              reason: a.reason,
            });
          }
          tab.turns.push(run);
        }
      }
    }
    // The session may have a turn in flight (it was already live in the
    // daemon). Restore the busy state, any approval it is blocked on and any
    // queued messages; the busy watcher clears them once the turn ends.
    tab.resuming = null;
    for (const text of (j.queue || [])) tab.turns.push({ kind: 'user', text, pending: true });
    tab.pending = j.pending || null;
    if (j.running) {
      const last = tab.turns[tab.turns.length - 1];
      if (last && last.kind === 'user') addThinking(tab);
      setBusy(tab, true);
    }
    renderTabs();
    if (tab.id === state.activeId) { syncPermit(); rerender(true); }
    loadWords(tab);
    // Restore the orchestrator board so the command bridge reappears after a
    // reload rather than waiting for the next subagent event.
    loadBridge();
  } catch (e) {
    tab.resuming = null;
    tab.turns.push({ kind: 'error', text: 'resume: ' + (e.message || e) });
    tab.title = 'Error';
    renderTabs();
    if (tab.id === state.activeId) rerender(true);
  }
  return tab;
}

function nativePickFolder() {
  const h = window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.blocks;
  if (h) h.postMessage({ cmd: 'pickFolder' });
  else { const p = prompt('Project folder path:'); if (p) nativeFolderResult(p); }
}
function nativeFolderResult(path) {
  if (!path) return;
  const t = activeTab();
  if (t && !t.root) openSession(t, path);
  else newTab(path);
}
window.blocksFolderPicked = nativeFolderResult;

// openLibrary is the Projects / Recent view. A segmented toggle switches
// between grouping sessions by project and a flat recent list. Sessions can be
// renamed, archived (recoverable) or deleted (permanent) inline.
async function openLibrary(initialTab) {
  const host = $('permitHost');
  let view = initialTab || state.libraryView || 'projects';
  let data = { projects: [], sessions: [] };
  let showArchived = false;
  try {
    const r = await apiGet('/projects');
    data = await r.json();
  } catch (e) {
    host.innerHTML = `<div class="permit"><div class="card settings" style="width:600px">
      <div class="ptitle">Projects</div><div class="pwhy">Could not load: ${esc(String(e))}</div>
      <div class="prow"><button class="btn ghost" id="bClose">Close</button></div></div></div>`;
    $('bClose').onclick = () => { syncPermit(); focusInput(); };
    return;
  }

  const render = () => {
    state.libraryView = view;
    const projects = data.projects || [];
    const sessions = data.sessions || [];
    const active = sessions.filter((s) => showArchived ? s.archived : !s.archived);
    const byProject = new Map();
    for (const s of active) {
      const key = s.project_id || 'none';
      if (!byProject.has(key)) byProject.set(key, []);
      byProject.get(key).push(s);
    }
    const when = (iso) => {
      const d = new Date(iso || 0);
      const mins = Math.round((Date.now() - d.getTime()) / 60000);
      if (mins < 1) return 'just now';
      if (mins < 60) return mins + 'm ago';
      if (mins < 60 * 24) return Math.round(mins / 60) + 'h ago';
      return Math.round(mins / (60 * 24)) + 'd ago';
    };
    const row = (s) => {
      const title = s.title || basename(s.root) || '(untitled)';
      return `<div class="srow" data-id="${esc(s.id)}">
        <button class="srow-main" data-open="${esc(s.id)}">
          <span class="sr-title">${esc(title)}</span>
          <span class="sr-meta">${esc(when(s.last_active || s.created_at))} · ${s.messages} msg</span>
        </button>
        <span class="srow-actions">
          <button class="mini" data-act="rename" title="Rename">✎</button>
          <button class="mini" data-act="archive" title="${s.archived ? 'Restore' : 'Archive'}">${s.archived ? '↺' : '⌄'}</button>
          <button class="mini danger" data-act="delete" title="Delete permanently">🗑</button>
        </span>
      </div>`;
    };

    let body = '';
    if (view === 'projects') {
      if (!projects.length) body = '<div class="pwhy">No projects yet.</div>';
      for (const p of projects) {
        const list = byProject.get(p.id) || [];
        body += `<div class="proj">
          <div class="proj-head"><span class="proj-name">${esc(p.name || basename(p.root))}</span>
            <span class="proj-root">${esc(p.root)}</span>
            <button class="mini add" data-newroot="${esc(p.root)}" title="New session in this project">+ New</button></div>
          ${list.length ? list.map(row).join('') : '<div class="pwhy" style="padding:2px 8px">No sessions</div>'}
        </div>`;
      }
      const orphan = byProject.get('none') || [];
      if (orphan.length) {
        body += `<div class="proj"><div class="proj-head"><span class="proj-name">Ungrouped</span></div>${orphan.map(row).join('')}</div>`;
      }
    } else {
      body = active.length ? active.map(row).join('') : '<div class="pwhy">No sessions yet.</div>';
    }

    host.innerHTML = `
      <div class="permit"><div class="card settings" style="width:600px">
        <div class="lib-head">
          <div class="seg">
            <button class="seg-btn ${view === 'projects' ? 'on' : ''}" data-view="projects">Projects</button>
            <button class="seg-btn ${view === 'recent' ? 'on' : ''}" data-view="recent">Recent</button>
          </div>
          <label class="arch-toggle"><input type="checkbox" id="archChk" ${showArchived ? 'checked' : ''}/> Archived</label>
        </div>
        <div class="library">${body}</div>
        <div class="prow">
          <button class="btn ghost" id="bClose">Close</button>
          <span class="pkbd">⌘P for quick switch</span>
        </div>
      </div></div>`;

    host.querySelectorAll('.seg-btn').forEach((b) => { b.onclick = () => { view = b.dataset.view; render(); }; });
    $('archChk').onchange = (e) => { showArchived = e.target.checked; render(); };
    host.querySelectorAll('[data-open]').forEach((b) => {
      b.onclick = async () => {
        const sid = b.dataset.open;
        host.innerHTML = '';
        const t = await resumeTab(newTab(), sid);
        selectTab(t.id);
      };
    });
    host.querySelectorAll('[data-newroot]').forEach((b) => {
      b.onclick = async (e) => {
        e.stopPropagation();
        const root = b.dataset.newroot;
        host.innerHTML = '';
        const t = newTab();
        await openSession(t, root);
        selectTab(t.id);
      };
    });
    host.querySelectorAll('.srow').forEach((r) => {
      const id = r.dataset.id;
      r.querySelector('[data-act="rename"]').onclick = async (e) => {
        e.stopPropagation();
        const cur = (data.sessions.find((s) => s.id === id) || {}).title || '';
        const next = prompt('Rename session', cur);
        if (next == null || !next.trim()) return;
        await api('/rename', { session_id: id, title: next.trim() });
        const s = data.sessions.find((x) => x.id === id); if (s) s.title = next.trim();
        const tab = state.tabs.find((t) => t.sessionId === id); if (tab) { tab.title = next.trim(); renderTabs(); }
        render();
      };
      r.querySelector('[data-act="archive"]').onclick = async (e) => {
        e.stopPropagation();
        const s = data.sessions.find((x) => x.id === id) || {};
        await api('/archive', { session_id: id, archived: !s.archived });
        render(); reloadLibrary();
      };
      r.querySelector('[data-act="delete"]').onclick = async (e) => {
        e.stopPropagation();
        if (!confirm('Delete this session permanently? This cannot be undone.')) return;
        await api('/delete', { session_id: id });
        const t = state.tabs.find((x) => x.sessionId === id);
        if (t) closeTab(t.id, true);
        render(); reloadLibrary();
      };
    });
    $('bClose').onclick = () => { syncPermit(); focusInput(); };
  };

  async function reloadLibrary() {
    try {
      const r = await apiGet('/projects');
      data = await r.json();
      render();
    } catch (_) {}
  }

  render();
}

// tabSearchText finds q (lowercased) in an open tab's chat turns and returns a
// short snippet around the first hit, or ''.
function tabSnippet(t, q) {
  for (const turn of t.turns || []) {
    if (turn.kind !== 'user' && turn.kind !== 'assistant') continue;
    const text = turn.text || '';
    const i = text.toLowerCase().indexOf(q);
    if (i < 0) continue;
    const start = Math.max(0, i - 30), end = Math.min(text.length, i + q.length + 50);
    return (start > 0 ? '…' : '') + text.slice(start, end).replace(/\s+/g, ' ') + (end < text.length ? '…' : '');
  }
  return '';
}
// markSnippet escapes a snippet and highlights occurrences of q.
function markSnippet(s, q) {
  if (!q) return esc(s);
  const lower = s.toLowerCase(), ql = q.toLowerCase();
  let out = '', at = 0, i;
  while ((i = lower.indexOf(ql, at)) >= 0) {
    out += esc(s.slice(at, i)) + '<mark>' + esc(s.slice(i, i + q.length)) + '</mark>';
    at = i + q.length;
  }
  return out + esc(s.slice(at));
}

// swRepaint refreshes the open switcher (e.g. when a tab starts/stops running).
var swRepaint = null; // var: setBusy (defined earlier) may run before this line

// openSwitcher is the Cmd+P jump: open tabs, sessions and projects in one
// list. Matches titles fuzzily and chat content by substring (open tabs in
// memory, stored sessions via /search).
async function openSwitcher() {
  const host = $('permitHost');
  let sessions = [], projects = [];
  try {
    const r = await apiGet('/projects');
    const j = await r.json();
    sessions = (j.sessions || []).filter((s) => !s.archived);
    projects = j.projects || [];
  } catch (_) {}
  // Content hits from the server, keyed by the query they answer.
  let hits = [], hitsFor = '', searchTimer = null, searchSeq = 0;
  const runSearch = (q) => {
    clearTimeout(searchTimer);
    if (!q) { hits = []; hitsFor = ''; return; }
    const seq = ++searchSeq;
    searchTimer = setTimeout(async () => {
      try {
        const r = await apiGet('/search?q=' + encodeURIComponent(q));
        const j = await r.json();
        if (seq !== searchSeq) return;
        hits = j.hits || []; hitsFor = q;
        if ($('swList')) paint();
      } catch (_) {}
    }, 120);
  };
  let sel = 0;
  const close = () => { clearTimeout(searchTimer); swRepaint = null; syncPermit(); focusInput(); };
  const tabFor = (sid) => state.tabs.find((t) => t.sessionId === sid);
  // Build one ranked list of {kind, t/s/p} for the current query.
  const results = () => {
    const q = ($('swInput') ? $('swInput').value : '').trim();
    const ql = q.toLowerCase();
    if (!q) {
      const open = state.tabs.filter((t) => t.id !== state.activeId).map((t) => ({ kind: 'tab', t }));
      const recent = sessions
        .filter((s) => !tabFor(s.id))
        .sort((a, b) => new Date(b.last_active || b.created_at) - new Date(a.last_active || a.created_at))
        .slice(0, 12)
        .map((s) => ({ kind: 'session', s }));
      return open.concat(recent);
    }
    const out = [];
    const taken = new Set();
    // Title score: a literal substring beats a scattered fuzzy match.
    const titleScore = (title) => {
      if (title && title.toLowerCase().includes(ql)) return 100 + fuzzyScore(q, title);
      return fuzzyScore(q, title);
    };
    for (const t of state.tabs) {
      const ts = titleScore(t.title || '');
      const snip = tabSnippet(t, ql);
      const sc = Math.max(ts, snip ? 40 : -1);
      if (sc < 0) continue;
      if (t.sessionId) taken.add(t.sessionId);
      out.push({ kind: 'tab', t, snip: ts >= 100 ? '' : snip, score: sc + 5 });
    }
    const contentHit = new Map();
    if (hitsFor === q) for (const h of hits) contentHit.set(h.id, h);
    const bySession = new Map(sessions.map((s) => [s.id, s]));
    for (const h of contentHit.values()) if (!bySession.has(h.id)) bySession.set(h.id, h);
    for (const s of bySession.values()) {
      if (taken.has(s.id)) continue;
      const fs = fuzzySessionScore(q, s);
      const ts = (s.title || '').toLowerCase().includes(ql) ? 100 + fs : fs;
      const h = contentHit.get(s.id);
      const sc = Math.max(ts, h ? 40 : -1);
      if (sc < 0) continue;
      out.push({ kind: 'session', s, snip: h && ts < 100 ? h.snippet || '' : '', score: sc - (s.archived ? 20 : 0) });
    }
    for (const p of projects) {
      const sc = fuzzyProjectScore(q, p);
      if (sc >= 0) {
        const count = sessions.filter((s) => s.project_id === p.id).length;
        out.push({ kind: 'project', p, count, score: sc + 1 });
      }
    }
    out.sort((a, b) => b.score - a.score);
    return out.slice(0, 20);
  };
  const paint = () => {
    const list = results();
    if (sel >= list.length) sel = Math.max(0, list.length - 1);
    const rows = list.map((r, i) => {
      if (r.kind === 'project') {
        return `<button class="sw-row ${i === sel ? 'on' : ''}" data-i="${i}">
          <span class="sw-kind">▸</span>
          <span class="sw-title">${esc(r.p.name || basename(r.p.root))}</span>
          <span class="sw-root">${esc(r.p.root)} · ${r.count} session${r.count === 1 ? '' : 's'}</span>
        </button>`;
      }
      const q = ($('swInput') ? $('swInput').value : '').trim();
      const isTab = r.kind === 'tab';
      const title = isTab ? r.t.title : (r.s.title || basename(r.s.root) || '(untitled)');
      const root = isTab ? r.t.root : r.s.root;
      return `<button class="sw-row ${i === sel ? 'on' : ''}" data-i="${i}">
        <span class="sw-kind">${isTab && r.t.busy ? '<span class="sw-spin" title="running"></span>' : isTab ? '●' : '·'}</span>
        <span class="sw-main">
          <span class="sw-title">${markSnippet(title || '(untitled)', q)}</span>
          ${r.snip ? `<span class="sw-snip">${markSnippet(r.snip, q)}</span>` : ''}
        </span>
        ${isTab ? '<span class="sw-open">open</span>' : ''}
        <span class="sw-root">${esc(basename(root) || root || '')}${!isTab && r.s.archived ? ' · archived' : ''}</span>
      </button>`;
    }).join('') || '<div class="pwhy">No matches</div>';
    const listEl = $('swList');
    if (listEl) {
      listEl.innerHTML = rows;
      // Rows are rebuilt on every hover/keypress; phase-lock spinners to the
      // clock so the rebuild does not visibly restart them.
      listEl.querySelectorAll('.sw-spin').forEach((el) => { el.style.animationDelay = -(Date.now() % 700) + 'ms'; });
      const on = listEl.querySelector('.sw-row.on');
      if (on) on.scrollIntoView({ block: 'nearest' });
    }
    host.querySelectorAll('.sw-row').forEach((b) => {
      b.onclick = () => choose(Number(b.dataset.i));
      b.onmouseenter = () => { sel = Number(b.dataset.i); paint(); };
    });
  };
  const choose = async (i) => {
    const r = results()[i];
    if (!r) return;
    host.innerHTML = '';
    clearTimeout(searchTimer);
    // An open tab (or a session one already shows): just switch to it.
    const existing = r.kind === 'tab' ? r.t : r.kind === 'session' ? tabFor(r.s.id) : null;
    if (existing) { selectTab(existing.id); syncPermit(); return; }
    let t = newTab();
    if (r.kind === 'session') {
      t = await resumeTab(t, r.s.id);
    } else {
      await openSession(t, r.p.root);
    }
    selectTab(t.id);
  };
  host.innerHTML = `
    <div class="sw-backdrop">
      <div class="switcher">
        <input id="swInput" placeholder="Search tabs, sessions, chat content and projects…" autocomplete="off" spellcheck="false" />
        <div id="swList" class="sw-list"></div>
        <div class="sw-hint"><span>↑↓ navigate</span><span>↵ open</span><span>esc close</span></div>
      </div>
    </div>`;
  paint();
  swRepaint = () => { if ($('swList')) paint(); else swRepaint = null; };
  const inp = $('swInput');
  inp.focus();
  inp.oninput = () => { sel = 0; runSearch(inp.value.trim()); paint(); };
  inp.onkeydown = (e) => {
    const list = results();
    if (e.key === 'ArrowDown') { e.preventDefault(); sel = Math.min(sel + 1, list.length - 1); paint(); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); sel = Math.max(sel - 1, 0); paint(); }
    else if (e.key === 'Enter') { e.preventDefault(); choose(sel); }
    else if (e.key === 'Escape') { e.preventDefault(); close(); }
  };
  host.querySelector('.sw-backdrop').onmousedown = (e) => {
    if (e.target === e.currentTarget) close();
  };
}

// Aliases kept for the existing start-page / header bindings.
function openBrowser() { return openLibrary('recent'); }

function openSettings() {
  const s = state.settings;
  const host = $('permitHost');
  host.innerHTML = `
    <div class="permit"><div class="card settings">
      <div class="ptitle">Settings</div>
      <div class="sform">
        <label class="sfield">Provider
          <select id="sProvider">
            <option value="openrouter">OpenRouter</option>
            <option value="claude">Claude subscription</option>
          </select>
        </label>
        <label class="sfield" id="sKeyRow">OpenRouter API key
          <input id="sKey" type="password" value="${esc(s.apiKey || '')}" spellcheck="false" autocomplete="off" />
        </label>
        <label class="sfield" id="sTokRow">Claude token
          <input id="sTok" type="password" value="${esc(s.claudeToken || '')}" spellcheck="false" autocomplete="off" />
        </label>
        <div class="sfield">Chat model<div class="combo" id="sChat"></div></div>
        <div class="sfield">Judge model<div class="combo" id="sJudge"></div></div>
        <label class="sfield">Appearance
          <select id="sTheme">
            <option value="system">System</option>
            <option value="light">Light</option>
            <option value="dark">Dark</option>
          </select>
        </label>
      </div>
      <div class="prow">
        <button class="btn primary" id="sSave">Save</button>
        <button class="btn ghost" id="sClose">Close</button>
      </div>
    </div></div>`;
  const themeSel = $('sTheme');
  themeSel.value = s.theme || 'system';
  themeSel.onchange = () => applyTheme(themeSel.value);

  // Each provider keeps its own model pair; switching swaps the pickers.
  const models = {
    openrouter: { chat: s.chatModel || DEFAULT_SETTINGS.chatModel, judge: s.judgeModel || DEFAULT_SETTINGS.judgeModel },
    claude: { chat: s.claudeChatModel || DEFAULT_SETTINGS.claudeChatModel, judge: s.claudeJudgeModel || DEFAULT_SETTINGS.claudeJudgeModel },
  };
  const provSel = $('sProvider');
  provSel.value = s.provider === 'claude' ? 'claude' : 'openrouter';
  let prov = provSel.value;
  let chatPick, judgePick;
  const showProvider = () => {
    $('sKeyRow').hidden = prov === 'claude';
    $('sTokRow').hidden = prov !== 'claude';
    chatPick = modelPicker($('sChat'), models[prov].chat);
    judgePick = modelPicker($('sJudge'), models[prov].judge);
    loadModels(prov, () => { chatPick.refresh(); judgePick.refresh(); });
  };
  provSel.onchange = () => {
    models[prov] = { chat: chatPick.value().trim() || models[prov].chat, judge: judgePick.value().trim() || models[prov].judge };
    prov = provSel.value;
    showProvider();
  };
  showProvider();

  $('sClose').onclick = () => { applyTheme(state.settings.theme); syncPermit(); focusInput(); };
  $('sSave').onclick = async () => {
    models[prov] = { chat: chatPick.value().trim() || models[prov].chat, judge: judgePick.value().trim() || models[prov].judge };
    state.settings = {
      provider: prov,
      apiKey: $('sKey').value.trim(),
      claudeToken: $('sTok').value.trim(),
      chatModel: models.openrouter.chat,
      judgeModel: models.openrouter.judge,
      claudeChatModel: models.claude.chat,
      claudeJudgeModel: models.claude.judge,
      theme: themeSel.value,
      nitro: !!state.settings.nitro,
      mode: state.settings.mode,
    };
    const st = state.settings;
    applyTheme(st.theme);
    await api('/config', {
      provider: st.provider,
      api_key: st.apiKey,
      claude_token: st.claudeToken,
      chat_model: st.chatModel,
      judge_model: st.judgeModel,
      claude_chat_model: st.claudeChatModel,
      claude_judge_model: st.claudeJudgeModel,
      theme: st.theme,
      nitro: st.nitro,
      mode: st.mode,
    });
    host.innerHTML = '';
    updateComposer();
    if (!state.tabs.some((t) => t.root)) nativePickFolder();
    else focusInput();
  };
  setTimeout(() => $(prov === 'claude' ? 'sTok' : 'sKey').focus(), 30);
}

// loadModels fetches a provider's catalogue (cached until the provider
// changes) and calls done when ready.
async function loadModels(provider, done) {
  if (state.modelsLoaded && state.modelsFor === provider) { if (done) done(); return; }
  state.models = [];
  state.modelsLoaded = false;
  state.modelsError = '';
  state.modelsFor = provider;
  try {
    const r = await apiGet('/models?provider=' + encodeURIComponent(provider));
    if (state.modelsFor !== provider) return;
    const j = await r.json();
    if (r.ok && j.models) {
      // Claude's three tiers keep their order (Opus, Sonnet, Haiku).
      state.models = j.models.filter((m) => m && m.id);
      if (provider !== 'claude') state.models.sort((a, b) => (a.name || a.id).localeCompare(b.name || b.id));
      state.modelsLoaded = true;
    } else {
      state.modelsError = j.error || ('HTTP ' + r.status);
    }
  } catch (e) {
    state.modelsError = String(e.message || e);
  }
  if (done) done();
}

// modelPicker turns a container into a free-text input with a fuzzy-filtered
// dropdown over the model catalogue. The typed value is always honored, so a
// model missing from the list can still be entered by hand.
function modelPicker(container, initial) {
  let value = initial || '';
  // typed is false until the user edits the field, so opening the list shows
  // the whole catalogue with the current model selected, not just that model.
  let open = false, sel = 0, filtered = [], typed = false;
  container.innerHTML = `<input class="model-input" spellcheck="false" autocomplete="off" />`;
  const inp = container.querySelector('input');
  inp.value = value;

  const rank = (q) => {
    if (!q) return state.models.slice(0, 60);
    const hits = [];
    for (const m of state.models) {
      const sc = fuzzyModelScore(q, m);
      if (sc >= 0) hits.push({ m, score: sc });
    }
    hits.sort((a, b) => b.score - a.score);
    return hits.slice(0, 60).map((h) => h.m);
  };

  const paint = () => {
    const old = container.querySelector('.combo-list');
    if (old) old.remove();
    if (!open) return;
    if (!state.modelsLoaded && !state.modelsError) {
      container.insertAdjacentHTML('beforeend', '<div class="combo-list"><div class="combo-empty">Loading models…</div></div>');
      return;
    }
    filtered = rank(typed ? inp.value.trim() : '');
    if (sel < 0) sel = Math.max(0, filtered.findIndex((m) => m.id === inp.value.trim()));
    if (sel >= filtered.length) sel = Math.max(0, filtered.length - 1);
    const items = filtered.map((m, i) =>
      `<button type="button" class="combo-item ${i === sel ? 'on' : ''}" data-i="${i}">
        <span class="combo-name">${esc(m.name || m.id)}</span>
        <span class="combo-id">${esc(m.id)}</span>
      </button>`).join('');
    const errored = state.modelsError && !state.modelsLoaded;
    const note = errored ? `<div class="combo-note">Couldn't load models</div>` : '';
    if (!items && !note) return;
    container.insertAdjacentHTML('beforeend', `<div class="combo-list">${note}${items}</div>`);
    const list = container.querySelector('.combo-list');
    list.querySelectorAll('.combo-item').forEach((b) => {
      b.onmousedown = (e) => { e.preventDefault(); choose(Number(b.dataset.i)); };
      b.onmouseenter = () => { sel = Number(b.dataset.i); };
    });
    const on = list.querySelector('.combo-item.on');
    if (on) on.scrollIntoView({ block: 'nearest' });
  };
  const choose = (i) => {
    const m = filtered[i];
    if (!m) return;
    value = m.id;
    inp.value = m.id;
    close();
    inp.focus();
  };
  const openList = () => { if (!open) { open = true; typed = false; sel = -1; paint(); } };
  const close = () => { open = false; const l = container.querySelector('.combo-list'); if (l) l.remove(); };

  inp.oninput = () => { value = inp.value; open = true; typed = true; sel = 0; paint(); };
  inp.onfocus = () => openList();
  inp.onblur = () => setTimeout(close, 120);
  inp.onkeydown = (e) => {
    if (e.key === 'ArrowDown') { e.preventDefault(); if (!open) openList(); else { sel = Math.min(sel + 1, filtered.length - 1); paint(); } }
    else if (e.key === 'ArrowUp') { e.preventDefault(); sel = Math.max(sel - 1, 0); paint(); }
    else if (e.key === 'Enter') { if (open && filtered[sel]) { e.preventDefault(); choose(sel); } }
    else if (e.key === 'Escape') { e.preventDefault(); close(); inp.blur(); }
  };

  return {
    value: () => (inp.value.trim() || value),
    refresh: () => { if (open) paint(); },
  };
}

// ---------- window drag ----------
document.addEventListener('mousedown', (ev) => {
  if (ev.button !== 0) return;
  if (ev.target.closest('button, input, textarea, .tab, .chip, a, summary, .tool')) return;
  const bar = ev.target.closest('.tabbar, .header');
  if (!bar) return;
  const h = window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.blocks;
  if (h) h.postMessage({ cmd: 'drag' });
});

$('folderBtn').onclick = nativePickFolder;
$('settingsBtn').onclick = () => openLibrary('projects');
{
  const tb = $('tickerBtn');
  tb.classList.toggle('on', tickerOn);
  tb.textContent = tickerOn ? 'Ticker: on' : 'Ticker: off';
  tb.onclick = () => setTicker(!tickerOn);
}
$('sessionsBtn').onclick = () => openLibrary('recent');

// Header mode switch: Chat ⇄ Orchestrator. ⌘⇧O toggles it too.
document.querySelectorAll('#modeSwitch button').forEach((b) => {
  b.onclick = () => setViewMode(b.dataset.mode);
});

// Operator view close: button, backdrop click, or Esc.
const opClose = $('opClose');
if (opClose) opClose.onclick = closeOperatorView;
const opView = $('opView');
if (opView) opView.onclick = (e) => { if (e.target === opView) closeOperatorView(); };
// Esc peels back one layer at a time: anything that already handled it (permit
// prompt, ghost suggestion, switcher, rename field, lightbox) calls
// preventDefault; then open overlays/menus close; only after that does Esc
// cancel the active tab's running turn.
document.addEventListener('keydown', (e) => {
  if (e.key !== 'Escape' || e.defaultPrevented || e.isComposing) return;
  const view = $('opView');
  if (view && view.classList.contains('on')) { e.preventDefault(); closeOperatorView(); return; }
  const menu = document.querySelector('.chipmenu');
  if (menu) { e.preventDefault(); menu.remove(); return; }
  const host = $('permitHost');
  if (host && host.childElementCount) return; // settings/dialog owns Esc
  const t = activeTab();
  if (t && t.busy && t.sessionId) {
    e.preventDefault();
    api('/cancel', { session_id: t.sessionId });
  }
});
document.addEventListener('keydown', (e) => {
  if ((e.metaKey || e.ctrlKey) && e.shiftKey && e.key.toLowerCase() === 'o') {
    e.preventDefault();
    const t = activeTab();
    setViewMode(t && t.mode === 'orch' ? 'chat' : 'orch');
  }
});
$('newTab').onclick = () => newTab();
$('modelChip').onclick = openSettings;

// Normal / Nitro routing toggle for the chat model. Nitro asks OpenRouter to
// sort providers by throughput; the choice is persisted server-side and takes
// effect on the next message without reopening the tab.
$('nitroChip').onclick = async () => {
  state.settings.nitro = !state.settings.nitro;
  updateComposer();
  await api('/config', {
    chat_model: state.settings.chatModel || '',
    judge_model: state.settings.judgeModel || '',
    nitro: state.settings.nitro,
  });
};

// Permission mode: click the chip for a menu, Shift+Tab cycles. Persisted with
// the rest of settings; takes effect on the next tool call.
async function setMode(id) {
  if (!MODES.some((m) => m.id === id)) return;
  state.settings.mode = id;
  updateComposer();
  await api('/config', {
    chat_model: state.settings.chatModel || '',
    judge_model: state.settings.judgeModel || '',
    mode: id,
  });
}
function cycleMode(dir) {
  const cur = MODES.findIndex((m) => m.id === state.settings.mode);
  const next = MODES[((cur < 0 ? 0 : cur) + dir + MODES.length) % MODES.length];
  setMode(next.id);
}
function toggleModeMenu(anchor) {
  const existing = document.querySelector('.chipmenu');
  if (existing) { existing.remove(); return; }
  const menu = document.createElement('div');
  menu.className = 'chipmenu';
  menu.innerHTML = MODES.map((m) => `
    <button class="chipmenu-item${m.id === state.settings.mode ? ' on' : ''}${m.warn ? ' warn' : ''}" data-mode="${m.id}">
      <span class="chipmenu-label">${m.label}</span>
      <span class="chipmenu-hint">${m.hint}</span>
    </button>`).join('');
  document.body.appendChild(menu);
  const r = anchor.getBoundingClientRect();
  menu.style.left = Math.round(r.left) + 'px';
  menu.style.bottom = Math.round(window.innerHeight - r.top + 6) + 'px';
  menu.querySelectorAll('.chipmenu-item').forEach((b) => {
    b.onclick = () => { menu.remove(); setMode(b.dataset.mode); };
  });
  const away = (ev) => {
    if (menu.contains(ev.target) || anchor.contains(ev.target)) return;
    menu.remove();
    document.removeEventListener('mousedown', away, true);
  };
  setTimeout(() => document.addEventListener('mousedown', away, true), 0);
}
$('modeChip').onclick = (e) => { e.stopPropagation(); toggleModeMenu($('modeChip')); };

// Cmd/Ctrl+P quick session switcher; Cmd/Ctrl+K opens the library too.
document.addEventListener('keydown', (e) => {
  if (e.key === 'Tab' && e.shiftKey && !e.metaKey && !e.ctrlKey && !e.altKey &&
      (document.activeElement === input || document.activeElement === document.body)) {
    e.preventDefault();
    cycleMode(1);
    return;
  }
  if ((e.metaKey || e.ctrlKey) && !e.shiftKey && e.key.toLowerCase() === 'p') {
    e.preventDefault();
    openSwitcher();
    return;
  }
  // Cmd/Ctrl+N: open a fresh tab page (projects / recent sessions).
  if ((e.metaKey || e.ctrlKey) && !e.shiftKey && e.key.toLowerCase() === 'n') {
    e.preventDefault();
    newTabPage();
    return;
  }
  // Cmd/Ctrl+W: close the active tab (same as the × button).
  if ((e.metaKey || e.ctrlKey) && !e.shiftKey && e.key.toLowerCase() === 'w') {
    e.preventDefault();
    closeActiveTab();
    return;
  }
}, true);

// Shown as File ▸ New Tab / Close Tab and invoked from the native menu (the
// app menu intercepts the key equivalent before it reaches the web view, so the
// handlers above cover browser/dev mode and these cover the packaged app).
function newTabPage() { newTab(); focusInput(); }
function closeActiveTab() { if (state.activeId) closeTab(state.activeId); }
window.blocksHotkey = (cmd) => {
  if (cmd === 'newTab') newTabPage();
  else if (cmd === 'closeTab') closeActiveTab();
};

// ---------- boot ----------
(async function boot() {
  connectEvents();
  // Settings are stored server-side (origin-scoped localStorage would be lost
  // because the port changes every launch).
  try {
    const r = await apiGet('/config');
    const cfg = await r.json();
    state.settings = {
      provider: cfg.provider || DEFAULT_SETTINGS.provider,
      apiKey: cfg.api_key || '',
      claudeToken: cfg.claude_token || '',
      chatModel: cfg.chat_model || DEFAULT_SETTINGS.chatModel,
      judgeModel: cfg.judge_model || DEFAULT_SETTINGS.judgeModel,
      claudeChatModel: cfg.claude_chat_model || DEFAULT_SETTINGS.claudeChatModel,
      claudeJudgeModel: cfg.claude_judge_model || DEFAULT_SETTINGS.claudeJudgeModel,
      theme: cfg.theme || DEFAULT_SETTINGS.theme,
      nitro: !!cfg.nitro,
      mode: cfg.mode || DEFAULT_SETTINGS.mode,
    };
    applyTheme(state.settings.theme);
  } catch (_) {}

  let open = [];
  try {
    const r = await apiGet('/sessions');
    const j = await r.json();
    open = j.open || [];
  } catch (_) {}

  if (open.length) {
    for (const sid of open) {
      const t = await resumeTab(newTab(), sid);
      selectTab(t.id);
    }
  } else {
    newTab();
  }
  updateComposer();
  if (!hasCredential()) openSettings();
  focusInput();
})();
