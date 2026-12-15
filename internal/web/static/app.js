'use strict';
// All text from the server is inserted with textContent / createTextNode, never
// as HTML. Links are only made for http(s) URLs.
const form = document.getElementById('form');
const input = document.getElementById('q');
const results = document.getElementById('results');
const meta = document.getElementById('meta');
const dym = document.getElementById('dym');
const box = document.getElementById('suggest');

let suggestions = [], selected = -1, suggestCtl = null, timer = null;

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}
function safeHref(u) { return /^https?:\/\//i.test(u) ? u : null; }

async function search(q, push) {
  hideSuggest();
  q = q.trim();
  if (push) history.pushState({ q }, '', q ? '?q=' + encodeURIComponent(q) : location.pathname);
  results.replaceChildren(); dym.hidden = true; meta.textContent = '';
  if (!q) return;
  let data;
  try {
    const r = await fetch('/api/search?k=10&q=' + encodeURIComponent(q));
    if (!r.ok) throw new Error(r.status);
    data = await r.json();
  } catch (e) { meta.textContent = 'Search failed.'; return; }

  if (data.did_you_mean) {
    dym.replaceChildren(document.createTextNode('Did you mean '));
    const a = el('a', '', data.did_you_mean);
    a.href = '?q=' + encodeURIComponent(data.did_you_mean);
    a.addEventListener('click', ev => { ev.preventDefault(); input.value = data.did_you_mean; search(data.did_you_mean, true); });
    dym.append(a, document.createTextNode('?'));
    dym.hidden = false;
  }
  meta.textContent = data.hits.length + (data.hits.length === 1 ? ' result' : ' results') + ' in ' + (data.took_us / 1000).toFixed(1) + ' ms';
  for (const h of data.hits) {
    const li = el('li', 'hit');
    const t = el('div', 'title');
    const href = safeHref(h.url);
    if (href) { const a = el('a', '', h.title); a.href = href; a.rel = 'noopener noreferrer'; t.append(a); } else { t.textContent = h.title; }
    const u = el('div', 'url', h.url);
    const s = el('div', 'snip');
    for (const p of h.snippet || []) s.append(p.match ? el('mark', '', p.text) : document.createTextNode(p.text));
    const sc = el('div', 'score', 'score ' + h.score.toFixed(2) + ' (text ' + h.bm25.toFixed(2) + ')');
    li.append(t, u, s, sc);
    results.append(li);
  }
}

function hideSuggest() { box.hidden = true; box.replaceChildren(); suggestions = []; selected = -1; input.removeAttribute('aria-activedescendant'); }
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

const initial = new URLSearchParams(location.search).get('q');
if (initial) { input.value = initial; search(initial, false); }
