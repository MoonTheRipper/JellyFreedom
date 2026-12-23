/* ==========================================================================
   Live TV section: read an IPTV playlist, look at what is in it, keep the
   channels you want, and hand those to Jellyfin.

   Two steps on purpose, like Links: nothing is stored and nothing reaches
   Jellyfin until Save. The browser never learns a channel's address. Logos and
   previews are relay paths on this server, so opening this page does not put
   the home address in front of a station. See cmd/orchestrator/livetv.go.
   ========================================================================== */

import {apiFetch, esc, toast, errorState, relTime, debounce} from '../../shared/api.js';
import {icon} from '../../shared/icons.js';

// Rows drawn at once. A public playlist can hold thousands.
const PAGE = 60;
// How many channels one check request asks about. The server's limit is 12.
const CHECK_BATCH = 8;
// Requests at once, and channels in each, while hunting. One slow station holds up its whole
// request, so several small ones keep results coming.
const HUNT_LANES = 4, HUNT_BATCH = 4;

let state = null;      // the last GET /api/livetv
let draft = null;      // the playlist being edited, or null
let shown = PAGE;
let player = null;     // the hls.js instance behind the open preview
let checkRun = 0;      // bumped to abandon a running background check
let pollTimer = null;

const $ = id => document.getElementById(id);
const post = (path, body) => apiFetch(path, {
  method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body || {}),
});

export function initLiveTV() {
  const section = $('section-livetv');
  section.addEventListener('click', e => {
    const hit = name => e.target.closest(`[data-tv-${name}]`);
    if (hit('read'))      { readPlaylist($('tv-url').value); return; }
    if (hit('upload'))    { $('tv-file').click(); return; }
    if (hit('refresh'))   { refreshLiveTV(); return; }
    if (hit('cancel'))    { closeDraft(); return; }
    if (hit('save'))      { save(); return; }
    if (hit('more'))      { shown += PAGE; renderRows(); checkVisible(); return; }
    if (hit('all'))       { setAll(true); return; }
    if (hit('none'))      { setAll(false); return; }
    if (hit('hunt'))      { hunt(); return; }
    if (hit('stop'))      { stopPreview(); return; }
    if (hit('sync'))      { act('/api/livetv/sync', 'Updating Jellyfin'); return; }
    if (hit('protect'))   { protect(); return; }
    let el;
    if ((el = hit('toggle')))  { toggle(Number(el.dataset.tvToggle)); return; }
    if ((el = hit('preview'))) { preview(el.dataset.tvPreview, el.dataset.name); return; }
    if ((el = hit('edit')))    { edit(Number(el.dataset.tvEdit)); return; }
    if ((el = hit('drop')))    { dropChannel(el.dataset.tvDrop, el.dataset.name); return; }
    if ((el = hit('delete')))  { dropSource(Number(el.dataset.tvDelete), el.dataset.name); }
  });
  section.addEventListener('change', e => {
    const t = e.target;
    if (t.id === 'tv-genre') {
      draft.genre = t.value;
      draft.rating = genre(t.value).default_rating;
      renderDraft();
    } else if (t.id === 'tv-rating') {
      draft.rating = t.value;
      renderRows();
    } else if (t.id === 'tv-file') {
      if (t.files[0]) upload(t.files[0]);
      t.value = ''; // so the same file can be picked again
    } else if (t.id === 'tv-name') {
      draft.name = t.value;
    } else if (t.dataset.tvRowRating !== undefined) {
      row(t.dataset.tvRowRating).rating = t.value;
    } else if (t.dataset.tvSavedRating) {
      setRating(t.dataset.tvSavedRating, t.value);
    }
  });
  $('tv-search').addEventListener('input', debounce(() => { shown = PAGE; renderRows(); checkVisible(); }, 200));
  $('tv-url').addEventListener('keydown', e => { if (e.key === 'Enter') readPlaylist($('tv-url').value); });
}

export function enterLiveTV() {
  refreshLiveTV();
  checkVisible(); // picks up where leaving the page stopped it
}

export function leaveLiveTV() {
  stopPreview();
  checkRun++;
  clearTimeout(pollTimer);
}

export async function refreshLiveTV() {
  clearTimeout(pollTimer);
  try {
    state = await apiFetch('/api/livetv');
  } catch (e) {
    $('tv-status').innerHTML = errorState(e.message, {retryAttr: 'data-tv-refresh="1"', compact: true});
    return;
  }
  renderStatus();
  renderSaved();
  if (state.sync.running) pollTimer = setTimeout(refreshLiveTV, 2000);
}

const genre = id => state.genres.find(g => g.id === id) || state.genres[0];
const row = i => draft.channels.find(c => c.i === Number(i));
const options = (list, sel) => list.map(([v, label]) =>
  `<option value="${esc(v)}"${v === sel ? ' selected' : ''}>${esc(label)}</option>`).join('');
// Adult is only ever XXX, so there is no choice to offer.
const ratingOptions = (genreId, sel) => options(
  (genreId === 'adult' ? ['XXX'] : state.ratings).map(r => [r, r]), sel);

/* ── Status ───────────────────────────────────────────────────────────── */

function callout(kind, ic, title, body) {
  return `<div class="callout ${kind}">${icon(ic)}<div class="callout-body">
    <div class="callout-title">${title}</div>${body}</div></div>`;
}

function renderStatus() {
  const s = state.sync, out = [];
  if (s.held > 0) {
    const names = s.exposed.map(u => esc(u.name)).join(', ');
    out.push(callout('warn', 'alert', `${s.held} adult channel${s.held === 1 ? ' is' : 's are'} not in Jellyfin yet`,
      `<p>${names || 'An account'} has a rating limit in Jellyfin but can still see channels that have no rating,
       and a new channel has none for a few seconds. Block unrated channels for ${s.exposed.length === 1 ? 'that account' : 'those accounts'}
       and the adult channels will be added.</p>
       <button class="btn primary" type="button" data-tv-protect="1">Block unrated channels</button>`));
  }
  if (s.running) {
    out.push(callout('', 'info', 'Updating Jellyfin…', '<p>Jellyfin is loading the channels. This can take a minute.</p>'));
  } else if (s.error) {
    out.push(callout('warn', 'alert', 'Jellyfin is not up to date',
      `<p>${esc(s.error)}</p><button class="btn" type="button" data-tv-sync="1">Try again</button>`));
  } else if (s.at && state.channels.length) {
    out.push(callout('good', 'shield', 'Channels are in Jellyfin, under Live TV',
      `<p>Every channel is fetched through the VPN and stops if it goes down. Updated ${esc(relTime(s.at))}.</p>`));
  }
  $('tv-status').innerHTML = out.join('');
}

async function act(path, msg) {
  try { await post(path); toast(msg); } catch (e) { toast(e.message, {ok: false}); }
  refreshLiveTV();
}

function protect() {
  const names = state.sync.exposed.map(u => u.name).join(', ');
  if (!confirm(`Change these Jellyfin accounts so they cannot see unrated TV channels?\n\n${names}\n\nNothing else about them changes.`)) return;
  act('/api/livetv/protect', 'Accounts updated');
}

/* ── Reading a playlist ───────────────────────────────────────────────── */

function readPlaylist(url) {
  if (!url.trim()) { toast('Paste a playlist address first', {ok: false}); return; }
  openDraft('[data-tv-read]', () => post('/api/livetv/preview', {url}));
}

function upload(file) {
  if (file.size > 8 << 20) { toast('That file is larger than 8 MB', {ok: false}); return; }
  openDraft('[data-tv-upload]', () => apiFetch(`/api/livetv/upload?name=${encodeURIComponent(file.name)}`, {
    method: 'POST', headers: {'Content-Type': 'application/octet-stream'}, body: file,
  }));
}

async function openDraft(button, read) {
  if (!state) await refreshLiveTV();
  const btn = document.querySelector(button), label = btn.textContent;
  btn.disabled = true;
  btn.textContent = 'Reading…';
  try {
    const p = await read();
    const g = genre(p.genre || guessGenre({...p, name: p.name || ''}));
    draft = {
      id: p.preview_id, name: p.name || '', genre: g.id, rating: p.rating || g.default_rating,
      saved: p.saved, truncated: p.truncated, skipped: p.skipped, hunt: false,
      channels: p.channels.map(c => ({...c, status: '', touched: p.saved})),
    };
    // A short list starts with everything kept, so you remove what you do not want. A long
    // one starts empty: clicking X a thousand times is not a way to choose ten channels.
    if (!p.saved && p.channels.length <= roomLeft()) draft.channels.forEach(c => { c.kept = true; });
    shown = PAGE;
    $('tv-search').value = '';
    $('tv-url').value = '';
    $('tv-draft').hidden = false;
    renderDraft();
    $('tv-draft').scrollIntoView({behavior: 'smooth', block: 'start'});
    checkVisible();
  } catch (e) {
    toast(e.message, {ok: false});
  } finally {
    btn.disabled = false;
    btn.textContent = label;
  }
}

// A starting point only; the operator sees it and can change it before anything is saved.
// A genre brings its rating with it, so it is only guessed when most of the list agrees. A
// mixed list is General: calling it Kids because of three cartoons would rate the rest G.
const GENRE_WORDS = {kids: /kids|cartoon|children|animation/, news: /news|nachrichten/, documentary: /documentar|nature|history/,
  music: /music|musik/, comedy: /comedy/, movies: /movie|film|cinema|series/, sports: /sport/};

function guessGenre(p) {
  const texts = p.channels.map(c => (c.group + ' ' + c.name).toLowerCase());
  // Any sign of adult content decides it: guessing too mild is the mistake that matters.
  if ([p.name.toLowerCase(), ...texts].some(t => /adult|xxx|porn|18\+/.test(t))) return 'adult';
  for (const [id, re] of Object.entries(GENRE_WORDS)) {
    if (texts.filter(t => re.test(t)).length > texts.length * 0.6) return id;
  }
  return 'general';
}

const roomLeft = () => state.max_channels - state.channels.length;

function closeDraft() {
  stopPreview();
  checkRun++;
  draft = null;
  $('tv-draft').hidden = true;
}

function renderDraft() {
  $('tv-name').value = draft.name;
  $('tv-genre').innerHTML = options(state.genres.map(g => [g.id, g.label]), draft.genre);
  $('tv-rating').innerHTML = ratingOptions(draft.genre, draft.rating);
  const notes = [`${draft.channels.length} channels in this playlist.`];
  if (draft.truncated) notes.push('It has more; only the first 5,000 were read.');
  if (draft.skipped) notes.push(`${draft.skipped} skipped because they are not web streams.`);
  $('tv-draft-note').textContent = notes.join(' ');
  renderRows();
}

function searched() {
  const q = $('tv-search').value.trim().toLowerCase();
  return q ? draft.channels.filter(c => (c.name + ' ' + c.group).toLowerCase().includes(q)) : draft.channels;
}

// While hunting, only what is known to work is listed, so rows are only ever added and
// nothing moves under a finger.
const matching = () => draft.hunt ? searched().filter(c => c.status === 'ok' || c.kept) : searched();

/* Old lists are mostly dead: hundreds of rows can hide a dozen that play. This checks every
   channel instead of the ones on screen. */
function hunt() {
  draft.hunt = !draft.hunt;
  shown = PAGE;
  renderRows();
  checkVisible();
}

function renderHunt() {
  const btn = $('tv-hunt'), all = searched();
  btn.hidden = draft.channels.length <= PAGE;
  btn.textContent = draft.hunt ? 'Show all channels' : 'Find working channels';
  const ok = all.filter(c => c.status === 'ok').length, done = ok + all.filter(c => c.status === 'bad').length;
  $('tv-hunt-note').textContent = !draft.hunt ? ''
    : done < all.length ? `Checking… ${done} of ${all.length} done, ${ok} work so far.`
    : `Checked all ${all.length}. ${ok} work.`;
}

function renderRows() {
  if (!draft) return;
  const list = matching();
  $('tv-rows').innerHTML = list.slice(0, shown).map(draftRow).join('') ||
    (draft.hunt ? '' : '<p class="hint">No channel matches that search.</p>');
  $('tv-more').hidden = list.length <= shown;
  renderHunt();
  renderCount();
}

function renderCount() {
  const n = draft.channels.filter(c => c.kept).length;
  $('tv-count').textContent = n ? `Save ${n} channel${n === 1 ? '' : 's'}` : 'Save';
  document.querySelector('[data-tv-save]').disabled = !n;
}

function draftRow(c) {
  const g = c.genre || draft.genre;
  const status = {ok: ['good', 'Works'], bad: ['bad', 'Not working: ' + c.error], busy: ['', 'Checking…']}[c.status];
  return `<div class="tv-row${c.kept ? '' : ' tv-out'}" data-tv-row="${c.i}">
    ${logo(c)}
    <div class="tv-main"><div class="tv-name">${esc(c.name)}</div>
      <div class="tv-meta">${esc(c.group)}${status ? ` <span class="tv-st ${status[0]}">${esc(status[1])}</span>` : ''}</div></div>
    ${c.kept ? `<select data-tv-row-rating="${c.i}" aria-label="Rating of ${esc(c.name)}">${ratingOptions(g, c.rating || draft.rating)}</select>` : ''}
    <button class="btn" type="button" data-tv-preview="${esc(c.play)}" data-name="${esc(c.name)}">Watch</button>
    ${c.kept
      ? `<button class="btn tv-x" type="button" data-tv-toggle="${c.i}" aria-label="Remove ${esc(c.name)}">✕</button>`
      : `<button class="btn" type="button" data-tv-toggle="${c.i}">Keep</button>`}
  </div>`;
}

const logo = c => `<div class="tv-logo">${/^\/livetv\/logo\/[\w-]+$/.test(c.logo || '')
  ? `<img src="${c.logo}" alt="" loading="lazy">` : ''}</div>`;

function redraw(c) {
  const el = document.querySelector(`[data-tv-row="${c.i}"]`);
  if (el) el.outerHTML = draftRow(c);
}

function toggle(i) {
  const c = row(i);
  c.kept = !c.kept;
  c.touched = true;
  redraw(c);
  renderCount();
}

function setAll(on) {
  for (const c of matching()) { c.kept = on; c.touched = true; }
  renderRows();
}

/* Check what is on screen, or everything while hunting, a few at a time. A channel that does
   not work is dropped from the selection, unless the operator has already decided about it. */
function checkVisible() {
  const run = ++checkRun;
  if (!draft) return;
  // Whatever an abandoned run was still asking about is asked again.
  draft.channels.forEach(c => { if (c.status === 'busy') c.status = ''; });
  for (let i = 0; i < (draft.hunt ? HUNT_LANES : 1); i++) checkLane(run, draft);
}

async function checkLane(run, mine) {
  for (;;) {
    const batch = (mine.hunt ? searched() : matching().slice(0, shown)).filter(c => !c.status)
      .slice(0, mine.hunt ? HUNT_BATCH : CHECK_BATCH);
    if (!batch.length) return;
    batch.forEach(c => { c.status = 'busy'; redraw(c); });
    let res;
    try {
      res = await post('/api/livetv/check', {preview_id: mine.id, i: batch.map(c => c.i)});
    } catch (_) {
      batch.forEach(c => { c.status = ''; });
      if (draft === mine && run === checkRun) renderRows();
      return;
    }
    if (draft !== mine) return;
    for (const r of res) {
      const c = row(r.i);
      c.status = r.ok ? 'ok' : 'bad';
      c.error = r.error || '';
      if (!r.ok && !c.touched) c.kept = false;
      redraw(c);
      const rows = $('tv-rows');
      if (mine.hunt && r.ok && run === checkRun && rows.childElementCount < shown && !rows.querySelector(`[data-tv-row="${c.i}"]`)) {
        rows.insertAdjacentHTML('beforeend', draftRow(c));
      }
    }
    if (mine.hunt) { $('tv-more').hidden = matching().length <= shown; renderHunt(); }
    renderCount();
    if (run !== checkRun) return;
  }
}

async function save() {
  const kept = draft.channels.filter(c => c.kept);
  const btn = document.querySelector('[data-tv-save]');
  btn.disabled = true;
  try {
    await post('/api/livetv/sources', {
      preview_id: draft.id, name: $('tv-name').value, genre: draft.genre, rating: draft.rating,
      keep: kept.map(c => ({i: c.i, genre: c.genre || '', rating: draft.genre === 'adult' ? 'XXX' : c.rating || ''})),
    });
    toast(`Saved ${kept.length} channels`);
    closeDraft();
    refreshLiveTV();
  } catch (e) {
    toast(e.message, {ok: false});
    btn.disabled = false;
  }
}

/* ── Preview ──────────────────────────────────────────────────────────── */

async function preview(path, name) {
  stopPreview();
  const box = $('tv-player'), video = $('tv-video'), note = $('tv-player-note');
  if (!/^\/livetv\/s\/[\w-]+\/index\.m3u8$/.test(path)) return;
  $('tv-player-name').textContent = name;
  note.textContent = 'Loading…';
  box.hidden = false;
  video.onplaying = () => { note.textContent = ''; };
  const failed = codec => {
    note.textContent = codec
      ? 'This browser cannot play this channel’s video format. It may still work in Jellyfin.'
      : 'This channel is not answering right now.';
  };
  const {default: Hls} = await import('../vendor/hls.light.min.mjs');
  if (box.hidden) return;
  if (Hls.isSupported()) {
    // No worker: it would load from a blob: address, which the page's policy forbids.
    player = new Hls({enableWorker: false, maxBufferLength: 20});
    player.on(Hls.Events.ERROR, (_, d) => {
      if (d.fatal && d.response?.code === 415) {
        note.textContent = 'This channel sends plain video, which a browser cannot preview. It plays in Jellyfin.';
        player?.destroy(); player = null;
      } else if (d.fatal) { failed(d.type === Hls.ErrorTypes.MEDIA_ERROR || /codec|incompatible/i.test(d.details)); player?.destroy(); player = null; }
    });
    player.loadSource(path);
    player.attachMedia(video);
  } else {
    // iPhone Safari plays HLS itself and has no Media Source to hand to hls.js.
    video.onerror = () => failed(video.error && video.error.code !== 2);
    video.src = path;
  }
  video.play().catch(() => { note.textContent ||= 'Press play to start.'; });
}

function stopPreview() {
  const video = $('tv-video');
  player?.destroy();
  player = null;
  video.onerror = video.onplaying = null;
  video.pause();
  video.removeAttribute('src');
  video.load();
  $('tv-player').hidden = true;
}

/* ── What is saved ────────────────────────────────────────────────────── */

function renderSaved() {
  $('tv-total').textContent = `${state.channels.length} of ${state.max_channels}`;
  if (!state.sources.length) {
    $('tv-saved').innerHTML = '<p class="hint">No playlists yet.</p>';
    return;
  }
  $('tv-saved').innerHTML = state.sources.map(s => {
    const chans = state.channels.filter(c => c.source_id === s.id);
    return `<div class="tv-source">
      <div class="tv-source-head">
        <div class="tv-main"><div class="tv-name">${esc(s.name)}</div>
          <div class="tv-meta">${esc(genre(s.genre).label)} · ${chans.length} channels${
            s.url.startsWith('upload:') ? ` · file uploaded ${esc(relTime(s.added_at))}`
              : s.fetched_at ? ` · read ${esc(relTime(s.fetched_at))}` : ''}</div>
          ${s.last_error ? `<div class="ws-error">${icon('alert')} ${esc(s.last_error)}</div>` : ''}</div>
        <button class="btn" type="button" data-tv-edit="${s.id}">Choose channels</button>
        <button class="btn danger" type="button" data-tv-delete="${s.id}" data-name="${esc(s.name)}">Remove</button>
      </div>
      ${chans.map(savedRow).join('')}
    </div>`;
  }).join('');
}

function savedRow(c) {
  return `<div class="tv-row">
    <div class="tv-num">${c.number}</div>${logo(c)}
    <div class="tv-main"><div class="tv-name">${esc(c.name)}</div>
      ${c.last_error ? `<div class="tv-meta"><span class="tv-st bad">Not working: ${esc(c.last_error)}</span></div>` : ''}</div>
    <select data-tv-saved-rating="${esc(c.id)}" aria-label="Rating of ${esc(c.name)}">${ratingOptions(c.genre, c.rating)}</select>
    <button class="btn" type="button" data-tv-preview="${esc(c.play)}" data-name="${esc(c.name)}">Watch</button>
    <button class="btn tv-x" type="button" data-tv-drop="${esc(c.id)}" data-name="${esc(c.name)}" aria-label="Remove ${esc(c.name)}">✕</button>
  </div>`;
}

const edit = id => readPlaylist(state.sources.find(s => s.id === id).url);

async function change(path, opts, msg) {
  try { await apiFetch(path, opts); toast(msg); } catch (e) { toast(e.message, {ok: false}); }
  refreshLiveTV();
}

const setRating = (id, rating) => change(`/api/livetv/channels/${encodeURIComponent(id)}/rating`,
  {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({rating})}, 'Rating changed');

const dropChannel = (id, name) => change(`/api/livetv/channels/${encodeURIComponent(id)}`, {method: 'DELETE'}, `Removed ${name}`);

function dropSource(id, name) {
  if (!confirm(`Remove “${name}” and all its channels from Jellyfin?`)) return;
  change(`/api/livetv/sources/${id}`, {method: 'DELETE'}, `Removed ${name}`);
}
