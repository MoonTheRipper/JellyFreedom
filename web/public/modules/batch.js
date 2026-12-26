/* ==========================================================================
   Request a list: paste titles in any layout, check what was found, request it.

   Two steps, like the dashboard's Links page and for the same reason: a list
   says "Crash" and means one of four films. POST /api/batch/match reads the
   list and queues nothing; POST /api/batch/request queues what is ticked, in one
   call, so a phone that locks its screen does not leave half a list behind.

   What needs a decision comes first. Sure matches are ticked; guesses are not,
   and say what does not agree.
   ========================================================================== */

import {apiFetch, esc, num, toast} from '../shared/api.js';
import {icon} from '../shared/icons.js';
import {state, on, loadSeasons, cachedSeasons, loadSubscriptions} from './state.js';
import {requireLogin} from './auth.js';
import {pollQueue} from './queue.js';

/* Mean of 1,418 requests on a real server, one at a time. Only used to say
   "roughly how long", which is what makes "all seasons" an informed choice. */
const SECONDS_EACH = 45;
const DRAFT = 'jf_batch_text';

/* Each item: {key, line, query, state, why, match, others, named, show, ready,
   queued, on, seasons, open, busy, note}
   seasons: 'all' | 'first' | 'latest' | 'named' | '3' */
let items = [];
let extra = null;        // {skipped, repeated, dropped, limit}
let outcome = null;      // the answer to the last request, until the next list
let busy = '';           // '' | 'finding' | 'requesting'
let keySeq = 1;

function el(id) { return document.getElementById(id); }
const plural = (n, one, many) => `${n.toLocaleString()} ${n === 1 ? one : many || one + 's'}`;

export function initBatch() {
  const text = el('batch-text');
  try { text.value = sessionStorage.getItem(DRAFT) || ''; } catch (_) { /* blocked storage */ }
  text.addEventListener('input', saveDraft);
  // Enter is a new line in a list; Ctrl/Cmd+Enter submits.
  text.addEventListener('keydown', e => {
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); find(); }
  });
  el('batch-form').addEventListener('submit', e => { e.preventDefault(); find(); });
  el('batch-clear').addEventListener('click', clearAll);
  el('batch-request').addEventListener('click', () => requireLogin(request));

  const box = el('batch-results');
  box.addEventListener('click', onClick);
  box.addEventListener('change', onChange);
  box.addEventListener('submit', e => {
    const form = e.target.closest('[data-bt-retry]');
    if (!form) return;
    e.preventDefault();
    lookAgain(form.dataset.btRetry, form.querySelector('input').value);
  });
  // The matches say what THIS account already has, so they go when it does.
  on('auth', () => { if (!state.user && items.length) { items = []; extra = null; render(); } });
  render();
}

function saveDraft() {
  try { sessionStorage.setItem(DRAFT, el('batch-text').value); } catch (_) {}
  el('batch-clear').hidden = !el('batch-text').value && !items.length;
}

function clearAll() {
  el('batch-text').value = '';
  items = []; extra = null; outcome = null;
  saveDraft();
  render();
  el('batch-text').focus();
}

/* ── Finding ──────────────────────────────────────────────────────────────── */

function find() {
  const text = el('batch-text').value;
  if (!text.trim()) { toast('Paste a list first', {ok: false}); el('batch-text').focus(); return; }
  requireLogin(() => runFind(text));
}

function match(text) {
  return apiFetch('/api/batch/match', {
    method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({text}),
  });
}

async function runFind(text) {
  if (busy) return;
  busy = 'finding'; items = []; extra = null; outcome = null;
  render();
  try {
    const d = await match(text);
    items = (d.titles || []).map(toItem);
    extra = {skipped: d.skipped || [], repeated: num(d.repeated), dropped: num(d.dropped), limit: num(d.limit)};
    if (!items.length) toast('No titles found in that text', {ok: false});
  } catch (e) {
    if (e.status !== 401) toast(e.message, {ok: false, timeout: 7000});
  }
  busy = '';
  render();
  if (items.length) el('batch-results').scrollIntoView({block: 'start', behavior: 'smooth'});
}

function toItem(t) {
  const it = {
    key: 'b' + (keySeq++), line: t.line || '', query: t.query || '', state: t.state, why: t.why || '',
    match: t.match || null, others: t.others || [], named: t.seasons || [], show: t.show || null,
    ready: num(t.ready), queued: num(t.queued), have: t.have || {}, seasons: 'all', open: false, busy: false, note: '',
  };
  if (it.named.length) it.seasons = 'named';
  it.on = it.state === 'sure' && !covered(it) && !it.match.unreleased;
  it.group = groupOf(it);
  return it;
}

/** lookAgain runs one corrected line, for a title that was not found or is wrong. */
async function lookAgain(key, text) {
  const it = byKey(key);
  if (!it || it.busy || !text.trim()) return;
  it.busy = true; it.note = '';
  renderRow(it);
  try {
    const d = await match(text);
    const t = (d.titles || []).find(x => x.match);
    if (!t) {
      it.note = `Nothing found for “${text}”.`;
      it.query = text;
    } else {
      const fresh = toItem(t);
      if (!fresh.named.length) { fresh.named = it.named; fresh.seasons = it.seasons; }
      // A title someone typed out is a decision, not a guess.
      Object.assign(it, fresh, {key: it.key, line: it.line, group: it.group, open: fresh.state !== 'sure',
        on: fresh.state === 'sure' && !covered(fresh)});
    }
  } catch (e) {
    it.note = e.message;
  }
  it.busy = false;
  renderRow(it);
  renderBar();
}

/* ── What an item stands for ──────────────────────────────────────────────── */

function byKey(k) { return items.find(i => i.key === k); }

/** seasonsOf — the season numbers a choice means, null when they are unknown. */
function seasonsOf(it) {
  if (it.seasons === 'named') return it.named;
  const all = it.show ? it.show.seasons || [] : null;
  if (/^\d+$/.test(it.seasons)) return [num(it.seasons)];
  if (!all || !all.length) return null;
  if (it.seasons === 'first') return [all[0].number];
  if (it.seasons === 'latest') return [all[all.length - 1].number];
  return all.map(s => s.number);
}

/** episodesOf — how many episodes a show's choice would add to the queue. */
function episodesOf(it) {
  const want = seasonsOf(it);
  if (!want || !it.show) return 0;
  return (it.show.seasons || []).filter(s => want.includes(s.number))
    .reduce((n, s) => n + Math.max(0, num(s.episodes) - num(it.have[s.number])), 0);
}

function isTV(it) { return !!it.match && it.match.media_type === 'tv'; }

/** covered — everything asked for is in the library or on its way. */
function covered(it) {
  if (!it.match || it.ready + it.queued === 0) return false;
  return !isTV(it) || (!!it.show && !!seasonsOf(it) && episodesOf(it) === 0);
}

function groupOf(it) {
  if (!it.match) return 'none';
  if (covered(it)) return 'have';
  return it.state === 'sure' ? 'sure' : 'check';
}

/* ── Events ───────────────────────────────────────────────────────────────── */

function onClick(e) {
  const b = e.target.closest('[data-bt]');
  if (!b) return;
  const it = byKey(b.dataset.key);
  switch (b.dataset.bt) {
    case 'open':   if (it) { it.open = !it.open; renderRow(it); } break;
    case 'choose': if (it) choose(it, num(b.dataset.at)); break;
    case 'group':  tickGroup(b.dataset.group); break;
    case 'depth':  setDepth(b.dataset.depth); break;
    case 'again':  clearAll(); break;
    case 'queue':  location.hash = 'queue'; break;
  }
}

function onChange(e) {
  const it = byKey(e.target.dataset.key);
  if (!it) return;
  if (e.target.matches('[data-bt-on]')) {
    it.on = e.target.checked;
    renderRow(it, true);
  } else if (e.target.matches('[data-bt-seasons]')) {
    it.seasons = e.target.value;
    // Choosing what to get is asking for it.
    it.on = true;
    const row = e.target.closest('.bt-row');
    row.classList.add('on');
    row.querySelector('[data-bt-on]').checked = true;
  }
  renderHeads();
  renderBar();
}

/** choose swaps in one of the other titles. The one it replaces stays on offer. */
async function choose(it, at) {
  const next = it.others[at];
  if (!next) return;
  const rest = it.others.filter((_, i) => i !== at);
  Object.assign(it, {others: [it.match, ...rest].filter(Boolean), match: next, on: true, open: false,
    why: '', note: '', state: 'sure', show: null, ready: 0, queued: 0, have: {}});
  renderRow(it);
  renderHeads();
  renderBar();
  if (next.media_type !== 'tv') return;
  await loadSeasons(next.tmdb_id);
  if (it.match !== next) return;
  const today = new Date().toISOString().slice(0, 10);
  const list = (cachedSeasons(next.tmdb_id) || []).filter(s => s.air_date && s.air_date <= today);
  if (list.length) it.show = {seasons: list.map(s => ({number: num(s.season_number), episodes: num(s.episode_count)}))};
  renderRow(it);
  renderBar();
}

function tickGroup(g) {
  const list = items.filter(i => i.group === g && i.match);
  const all = list.every(i => i.on);
  list.forEach(i => { i.on = !all; });
  render();
}

function setDepth(d) {
  for (const it of items) if (isTV(it) && it.seasons !== 'named') it.seasons = d;
  render();
}

/* ── Requesting ───────────────────────────────────────────────────────────── */

async function request() {
  const chosen = items.filter(i => i.on && i.match);
  if (!chosen.length || busy) return;
  busy = 'requesting';
  renderBar();
  try {
    outcome = await apiFetch('/api/batch/request', {
      method: 'POST', headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({
        movie_library: el('batch-lib-movie')?.value || '',
        tv_library: el('batch-lib-tv')?.value || '',
        titles: chosen.map(i => ({
          tmdb_id: i.match.tmdb_id, type: i.match.media_type, title: i.match.title, year: i.match.year,
          poster_url: i.match.poster_url || '',
          // Every season is left to the server: it knows which have started.
          seasons: isTV(i) && i.seasons !== 'all' ? seasonsOf(i) || [] : [],
        })),
      }),
    });
  } catch (e) {
    busy = '';
    renderBar();
    if (e.status !== 401) toast(e.message, {ok: false, timeout: 7000});
    return;
  }
  busy = '';
  // What was left unticked stays, so the doubtful ones can still be sorted out.
  items = items.filter(i => !i.on && i.group !== 'have');
  extra = null;
  if (!items.length) { el('batch-text').value = ''; }
  saveDraft();
  render();
  window.scrollTo({top: 0, behavior: 'instant'});
  pollQueue();
  loadSubscriptions();
}

/* ── Rendering ────────────────────────────────────────────────────────────── */

const GROUPS = [
  {key: 'check', title: 'Check these', help: 'The best guess for each. Tick the ones that are right.'},
  {key: 'none',  title: 'Not found',   help: 'Correct the name or the year and look again.'},
  {key: 'sure',  title: 'Found',       help: ''},
  {key: 'have',  title: 'Already in your library or queue', help: ''},
];

function render() {
  const find = el('batch-find');
  find.disabled = busy === 'finding';
  find.innerHTML = busy === 'finding' ? `${icon('refresh', 'spin')} Looking up your list…` : `${icon('search')} Find titles`;
  saveDraft();

  let html = outcomeHTML();
  if (items.length) {
    html += controlsHTML();
    for (const g of GROUPS) {
      const list = items.filter(i => i.group === g.key);
      if (!list.length) continue;
      html += `<section class="bt-group" aria-labelledby="bt-h-${g.key}">
        <div class="bt-head"><h2 id="bt-h-${g.key}">${g.title} <span class="lib-count">${list.length}</span></h2>
          ${g.key === 'none' || g.key === 'have' ? '' : `<button type="button" class="btn sm" data-bt="group" data-group="${g.key}"></button>`}</div>
        ${g.help ? `<p class="bf-help">${g.help}</p>` : ''}
        <ul class="bt-list">${list.map(rowHTML).join('')}</ul></section>`;
    }
  }
  html += extraHTML();
  el('batch-results').innerHTML = html;
  renderHeads();
  renderBar();
}

function outcomeHTML() {
  const o = outcome;
  if (!o) return '';
  const added = [];
  if (num(o.movies)) added.push(plural(num(o.movies), 'movie'));
  if (num(o.episodes)) added.push(`${plural(num(o.episodes), 'episode')} of ${plural(num(o.shows), 'show')}`);
  const already = num(o.already) + num(o.already_eps);
  const names = list => list.map(esc).join(', ');
  const lines = [];
  if (added.length) lines.push(`They are fetched one at a time, movies first, and appear in Jellyfin as they finish. Roughly ${duration(num(o.movies) + num(o.episodes))} in all.`);
  if (already) lines.push(`${already.toLocaleString()} already in your library or queue.`);
  if (num(o.followed)) lines.push(`${plural(num(o.followed), 'show is', 'shows are')} still running: new episodes are fetched as they air.`);
  if ((o.nothing_to_add || []).length) lines.push(`Nothing has aired yet for ${names(o.nothing_to_add)}.`);
  const failed = (o.failed || []).length;
  if (failed) lines.push(`Could not queue everything for ${names(o.failed)}. Request ${failed === 1 ? 'it' : 'them'} again in a moment.`);
  return `<div class="callout ${failed ? 'warn' : 'good'}">${icon(failed ? 'alert' : 'check')}<div class="callout-body">
    <div class="callout-title">${added.length ? `Added ${added.join(' and ')} to the queue` : 'Nothing new to add'}</div>
    ${lines.map(l => `<p>${l}</p>`).join('')}
    <div class="callout-actions"><button type="button" class="btn sm" data-bt="queue">${icon('list')} View queue</button>
      ${items.length ? '' : `<button type="button" class="btn sm" data-bt="again">${icon('plus')} Another list</button>`}</div></div></div>`;
}

function duration(n) {
  const min = n * SECONDS_EACH / 60;
  if (min < 2) return 'a minute';
  if (min < 55) return `${Math.round(min / 5) * 5 || 2} minutes`;
  const h = Math.max(1, Math.round(min / 60));
  return h === 1 ? 'an hour' : `${h} hours`;
}

function libraryHTML(type, label) {
  const libs = state.libraries.filter(l => l.type === type);
  if (libs.length < 2) return '';
  return `<div class="bf-field"><label class="bf-label" for="batch-lib-${type}">${label}</label>
    <select id="batch-lib-${type}">${libs.map(l =>
      `<option value="${esc(l.name)}"${l.default ? ' selected' : ''}>${esc(l.name)}</option>`).join('')}</select></div>`;
}

function controlsHTML() {
  const shows = items.filter(isTV);
  const depth = shows.length ? `<div class="bf-field"><span class="bf-label" id="bt-depth">Of each show, get</span>
    <div class="bf-seg" role="group" aria-labelledby="bt-depth">${[['all', 'All seasons'], ['first', 'First'], ['latest', 'Latest']].map(([v, l]) => {
      const sel = shows.every(i => i.seasons === v || i.seasons === 'named') && shows.some(i => i.seasons === v);
      return `<button type="button" class="bf-seg-btn${sel ? ' active' : ''}" aria-pressed="${sel}" data-bt="depth" data-depth="${v}">${l}</button>`;
    }).join('')}</div></div>` : '';
  const html = depth + (items.some(i => i.match && !isTV(i)) ? libraryHTML('movie', 'Movies go to') : '') +
    (shows.length ? libraryHTML('tv', 'Shows go to') : '');
  return html ? `<div class="bf-row bt-controls">${html}</div>` : '';
}

function extraHTML() {
  if (!extra) return '';
  const bits = [];
  if (extra.dropped) bits.push(`<p class="bt-extra warn">${plural(extra.dropped, 'title was', 'titles were')} left out: a list can have ${extra.limit}. Paste the rest as a second list.</p>`);
  if (extra.repeated) bits.push(`<p class="bt-extra">${plural(extra.repeated, 'title was', 'titles were')} in the list twice.</p>`);
  if (extra.skipped.length) bits.push(`<details class="bt-extra"><summary>${plural(extra.skipped.length, 'line')} skipped, not a title</summary>
    <ul>${extra.skipped.map(s => `<li>${esc(s)}</li>`).join('')}</ul></details>`);
  return bits.join('');
}

function renderRow(it, keepFocus) {
  const row = document.querySelector(`[data-bt-row="${it.key}"]`);
  if (!row) return;
  if (keepFocus) { row.classList.toggle('on', it.on); return; }
  row.outerHTML = rowHTML(it);
}

function renderHeads() {
  document.querySelectorAll('#batch-results [data-bt="group"]').forEach(b => {
    b.textContent = items.filter(i => i.group === b.dataset.group && i.match).every(i => i.on) ? 'Untick all' : 'Tick all';
  });
}

function posterHTML(m) {
  return m.poster_url ? `<img src="${esc(m.poster_url)}" alt="" loading="lazy">`
    : `<span class="bt-noposter">${icon(m.media_type === 'tv' ? 'tv' : 'film')}</span>`;
}

function titleHTML(m) {
  const tv = m.media_type === 'tv';
  return `<span class="bt-name">${esc(m.title)}</span> <span class="bt-year">${esc(m.year || 'no year')}</span>
    <span class="badge ${tv ? 'tv' : 'movie'}">${tv ? 'Show' : 'Movie'}</span>`;
}

function rowHTML(it) {
  const m = it.match;
  const note = it.note ? `<p class="bt-why warn">${esc(it.note)}</p>` : '';
  if (!m) {
    return `<li class="bt-row" data-bt-row="${it.key}"><div class="bt-main">
      <p class="bt-line">${esc(it.line)}</p>
      ${note || (it.state === 'failed' ? '<p class="bt-why warn">TMDB did not answer for this one.</p>' : '')}
      ${retryHTML(it)}</div></li>`;
  }
  const facts = [];
  if (it.state !== 'sure' && it.why) facts.push(`<p class="bt-why warn">${esc(it.why)}</p>`);
  if (m.unreleased) facts.push('<p class="bt-why warn">Not released yet.</p>');
  if (isTV(it) && it.ready + it.queued > 0) facts.push(`<p class="bt-why">You have ${plural(it.ready, 'episode')}${it.queued ? `, ${it.queued} queued` : ''}. Those are skipped.</p>`);
  else if (it.ready) facts.push('<p class="bt-why">In your library.</p>');
  else if (it.queued) facts.push('<p class="bt-why">In the queue.</p>');
  const done = it.group === 'have' && covered(it);
  return `<li class="bt-row${it.on ? ' on' : ''}" data-bt-row="${it.key}">
    ${done ? `<span class="bt-tick done">${icon('check')}</span>` : `<label class="bt-tick"><input type="checkbox" data-bt-on data-key="${it.key}"${it.on ? ' checked' : ''}>
      <span class="sr-only">Request ${esc(m.title)}</span></label>`}
    <button type="button" class="bt-poster" data-nav-item="1" data-type="${m.media_type === 'tv' ? 'tv' : 'movie'}"
      data-tmdb-id="${num(m.tmdb_id)}" aria-label="About ${esc(m.title)}">${posterHTML(m)}</button>
    <div class="bt-main">
      <p class="bt-title">${titleHTML(m)}</p>
      ${it.state === 'sure' && !it.open ? '' : `<p class="bt-line">Your list: ${esc(it.line)}</p>`}
      ${facts.join('')}${note}
      <div class="bt-row-actions">
        ${isTV(it) && !done ? seasonsHTML(it) : ''}
        <button type="button" class="bt-link" data-bt="open" data-key="${it.key}" aria-expanded="${it.open}">${it.open ? 'Close' : 'Not this one?'}</button>
      </div>
      ${it.open ? othersHTML(it) : ''}
    </div></li>`;
}

function seasonsHTML(it) {
  const all = it.show ? it.show.seasons || [] : [];
  const total = all.reduce((n, s) => n + num(s.episodes), 0);
  const opt = (v, label) => `<option value="${esc(v)}"${it.seasons === v ? ' selected' : ''}>${esc(label)}</option>`;
  let html = '';
  if (it.named.length) html += opt('named', `Season ${it.named.length > 1 ? `${it.named[0]}–${it.named[it.named.length - 1]}` : it.named[0]}, as in your list`);
  html += opt('all', total ? `${all.length > 1 ? 'All ' : ''}${plural(all.length, 'season')} · ${plural(total, 'episode')}` : 'All seasons');
  if (all.length > 1 || !all.length) html += opt('first', 'First season') + opt('latest', 'Latest season');
  if (all.length > 1) html += all.map(s => opt(String(s.number), `Season ${s.number} · ${plural(num(s.episodes), 'episode')}`)).join('');
  return `<label class="sr-only" for="bs-${it.key}">Seasons of ${esc(it.match.title)}</label>
    <select id="bs-${it.key}" data-bt-seasons data-key="${it.key}">${html}</select>`;
}

function othersHTML(it) {
  return `<div class="bt-others">
    ${it.others.map((o, i) => `<button type="button" class="bt-other" data-bt="choose" data-key="${it.key}" data-at="${i}">
      <span class="bt-poster">${posterHTML(o)}</span><span class="bt-other-text"><span>${titleHTML(o)}</span>
      ${o.overview ? `<span class="bt-over">${esc(o.overview)}</span>` : ''}</span></button>`).join('')}
    ${retryHTML(it)}</div>`;
}

function retryHTML(it) {
  return `<form class="bt-retry" data-bt-retry="${it.key}">
    <label class="sr-only" for="br-${it.key}">Look for another title</label>
    <input type="text" id="br-${it.key}" value="${esc(it.match ? '' : it.query)}" placeholder="Name and year" autocomplete="off" enterkeyhint="search">
    <button type="submit" class="btn"${it.busy ? ' disabled' : ''}>${it.busy ? icon('refresh', 'spin') : icon('search')} Look again</button></form>`;
}

function renderBar() {
  const chosen = items.filter(i => i.on && i.match);
  const shows = chosen.filter(isTV);
  const movies = chosen.length - shows.length;
  const eps = shows.reduce((n, i) => n + episodesOf(i), 0);
  el('batch-bar').hidden = !chosen.length;
  const btn = el('batch-request');
  btn.disabled = !chosen.length || busy === 'requesting';
  const what = [];
  if (movies) what.push(plural(movies, 'movie'));
  if (shows.length) what.push(plural(shows.length, 'show'));
  btn.innerHTML = busy === 'requesting' ? `${icon('refresh', 'spin')} Adding to the queue…`
    : `${icon('plus')} Request ${what.join(' and ')}`;
  el('batch-bar-note').textContent = `${eps ? `${plural(eps, 'episode')}. ` : ''}One at a time, roughly ${duration(movies + eps)}.`;
}
