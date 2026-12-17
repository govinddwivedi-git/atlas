'use strict';
// All text from the server is inserted with textContent / createTextNode, never
// as HTML. Links are only made for http(s) URLs.
const form = document.getElementById('form');
const input = document.getElementById('q');
const results = document.getElementById('results');
const meta = document.getElementById('meta');
const dym = document.getElementById('dym');
const box = document.getElementById('suggest');
const state = document.getElementById('state');
const root = document.documentElement;

let suggestions = [], selected = -1, suggestCtl = null, timer = null, searchSeq = 0;

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}
function safeHref(u) { return /^https?:\/\//i.test(u) ? u : null; }

// ── theme: follow the OS until the user picks one ───────────────────────────
const THEME_KEY = 'atlas-theme';
const media = matchMedia('(prefers-color-scheme: dark)');
function applyTheme(t) { if (t === 'light' || t === 'dark') root.dataset.theme = t; else delete root.dataset.theme; }
try { applyTheme(localStorage.getItem(THEME_KEY)); } catch (e) { /* storage blocked */ }
document.getElementById('theme').addEventListener('click', () => {
  const dark = root.dataset.theme ? root.dataset.theme === 'dark' : media.matches;
  const next = dark ? 'light' : 'dark';
  applyTheme(next);
  try { localStorage.setItem(THEME_KEY, next); } catch (e) { /* ignore */ }
});

// ── result rendering ────────────────────────────────────────────────────────
function showState(title, text) {
  state.replaceChildren(el('strong', '', title));
  if (text) state.append(el('p', '', text));
  state.hidden = false;
}
function skeleton() {
  const s = el('div', 'skel');
  s.setAttribute('aria-hidden', 'true');
  for (let i = 0; i < 4; i++) { const d = el('div'); d.append(el('span'), el('span'), el('span')); s.append(d); }
  return s;
}
const SOURCES = { 'docs.python.org': 'Python', 'go.dev': 'Go', 'www.postgresql.org': 'PostgreSQL' };
function urlParts(u) {
  try {
    const p = new URL(u);
    const rest = (p.pathname + p.search).replace(/\/$/, '');
    return [p.host, rest];
  } catch (e) { return [u, '']; }
}

async function search(q, push) {
  hideSuggest();
  q = q.trim();
  if (push) history.pushState({ q }, '', q ? '?q=' + encodeURIComponent(q) : location.pathname);
  const seq = ++searchSeq;
  results.replaceChildren(); state.hidden = true; dym.hidden = true; meta.textContent = '';
  results.removeAttribute('aria-busy');
  document.body.classList.toggle('searched', !!q);
  document.title = q ? q + ' — Atlas' : 'Atlas search';
  if (!q) return;

  results.setAttribute('aria-busy', 'true');
  const loading = skeleton();
  results.after(loading);
  let data;
  try {
    const r = await fetch('/api/search?k=10&q=' + encodeURIComponent(q));
    if (!r.ok) throw new Error(r.status);
    data = await r.json();
  } catch (e) {
    if (seq !== searchSeq) return;
    loading.remove(); results.removeAttribute('aria-busy');
    showState('Search failed', 'The server did not answer. Check that it is running and try again.');
    return;
  }
  if (seq !== searchSeq) return; // a newer search replaced this one
  loading.remove(); results.removeAttribute('aria-busy');

  if (data.did_you_mean) {
    dym.replaceChildren(document.createTextNode('Showing results for the query as typed. Did you mean '));
    const a = el('a', '', data.did_you_mean);
    a.href = '?q=' + encodeURIComponent(data.did_you_mean);
    a.addEventListener('click', ev => { ev.preventDefault(); input.value = data.did_you_mean; search(data.did_you_mean, true); });
    dym.append(a, document.createTextNode('?'));
    dym.hidden = false;
  }

  const hits = data.hits || [];
  const ms = data.took_us / 1000;
  meta.textContent = hits.length + (hits.length === 1 ? ' result' : ' results') + ' · ' + (ms < 10 ? ms.toFixed(1) : Math.round(ms)) + ' ms';
  if (!hits.length) {
    showState('Nothing matched “' + q + '”', 'Try fewer or broader words, or check the spelling.');
    return;
  }

  const top = Math.max(...hits.map(h => h.score), 1e-9);
  hits.forEach((h, i) => {
    const li = el('li', 'hit');
    li.style.setProperty('--i', i);
    const rank = el('span', 'rank', String(i + 1).padStart(2, '0'));
    const body = el('div', 'body');

    const [host, rest] = urlParts(h.url);
    const u = el('div', 'url'); u.title = h.url;
    if (SOURCES[host]) u.append(el('em', 'src', SOURCES[host]));
    u.append(el('b', '', host), el('span', '', rest));

    const t = el('h2', 'title');
    const href = safeHref(h.url);
    if (href) { const a = el('a', '', h.title || h.url); a.href = href; a.rel = 'noopener noreferrer'; t.append(a); } else { t.textContent = h.title || h.url; }

    const s = el('p', 'snip');
    for (const p of h.snippet || []) s.append(p.match ? el('mark', '', p.text) : document.createTextNode(p.text));

    const sc = el('div', 'score');
    const bar = el('i'); bar.style.setProperty('--w', Math.max(h.score / top, 0.04).toFixed(3));
    sc.append(bar, el('span', '', 'score ' + h.score.toFixed(2) + ' · text ' + h.bm25.toFixed(2)));
    sc.title = 'Relative to the best match on this page';

    body.append(u, t, s, sc);
    li.append(rank, body);
    results.append(li);
  });
}

// ── autocomplete ────────────────────────────────────────────────────────────
function hideSuggest() {
  box.hidden = true; box.replaceChildren(); suggestions = []; selected = -1;
  input.removeAttribute('aria-activedescendant'); input.setAttribute('aria-expanded', 'false');
}
function renderSuggest() {
  box.replaceChildren();
  suggestions.forEach((s, i) => {
    const li = el('li', '', s);
    li.id = 'sg' + i; li.setAttribute('role', 'option');
    li.setAttribute('aria-selected', i === selected ? 'true' : 'false');
    li.addEventListener('mousedown', ev => { ev.preventDefault(); input.value = s; search(s, true); });
    box.append(li);
  });
  box.hidden = suggestions.length === 0;
  input.setAttribute('aria-expanded', String(!box.hidden));
  if (selected >= 0) input.setAttribute('aria-activedescendant', 'sg' + selected); else input.removeAttribute('aria-activedescendant');
}
function scheduleSuggest() {
  clearTimeout(timer);
  const q = input.value;
  if (!q.trim()) { hideSuggest(); return; }
  timer = setTimeout(async () => {
    if (suggestCtl) suggestCtl.abort();
    suggestCtl = new AbortController();
    try {
      const r = await fetch('/api/suggest?q=' + encodeURIComponent(q), { signal: suggestCtl.signal });
      if (!r.ok) return;
      const d = await r.json();
      if (input.value !== q) return; // the user kept typing
      suggestions = d.suggestions || []; selected = -1; renderSuggest();
    } catch (e) { /* aborted or offline: no suggestions */ }
  }, 120);
}

input.addEventListener('input', scheduleSuggest);
input.addEventListener('keydown', ev => {
  if (box.hidden) return;
  if (ev.key === 'ArrowDown') { selected = (selected + 1) % suggestions.length; renderSuggest(); ev.preventDefault(); }
  else if (ev.key === 'ArrowUp') { selected = (selected - 1 + suggestions.length) % suggestions.length; renderSuggest(); ev.preventDefault(); }
  else if (ev.key === 'Enter' && selected >= 0) { input.value = suggestions[selected]; ev.preventDefault(); search(input.value, true); }
  else if (ev.key === 'Escape') { hideSuggest(); }
});
input.addEventListener('blur', () => setTimeout(hideSuggest, 100));
form.addEventListener('submit', ev => { ev.preventDefault(); search(input.value, true); });
window.addEventListener('popstate', () => { const q = new URLSearchParams(location.search).get('q') || ''; input.value = q; search(q, false); });
// "/" jumps to the search box from anywhere that isn't a text field.
document.addEventListener('keydown', ev => {
  if (ev.key !== '/' || ev.ctrlKey || ev.metaKey || ev.altKey) return;
  const t = ev.target;
  if (t instanceof HTMLElement && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName))) return;
  ev.preventDefault(); input.focus(); input.select();
});

// Show how many pages are searchable on the home page.
fetch('/healthz').then(r => r.json()).then(d => {
  if (d && d.docs) document.getElementById('count').textContent = d.docs.toLocaleString() + ' pages indexed';
}).catch(() => {});
// Example queries run in place instead of reloading the page.
document.getElementById('try').addEventListener('click', ev => {
  const a = ev.target.closest('a'); if (!a) return;
  ev.preventDefault();
  input.value = new URL(a.href).searchParams.get('q'); search(input.value, true);
});

const initial = new URLSearchParams(location.search).get('q');
if (initial) { input.value = initial; search(initial, false); }
