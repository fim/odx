// Play: the gateway as a network player (docs/STREAMER.md). What plays to it now (artwork, title, source, format,
// progress, the transport its source offers), how to play to it when nothing does (the front ends, each with a switch),
// where it plays (wired or wireless, and the DEQX's input when that is another one), and the volume, which stays on
// the DEQX. The full state is GET /api/streamer; the snapshot (/api/events) carries a trimmed `streamer`, and any
// change of it, or of the unit's input, reads the full state again.

import { $, $$, request, toast } from './ds.js';
import { MIN_DB, fmtClock, fmtDb, fmtDelay, fmtFormat, sourceName, streamSource } from './format.js';
import { volumeSender } from './volume.js';

let state = null; // the snapshot
let st = null; // GET /api/streamer
let stError = ''; // why it could not be read
let stAt = 0; // when st arrived (performance.now()): the position ticks on from there
let busy = false; // one streamer write at a time: a double tap must not send two
let dragMs = null; // the position under the pointer while the bar is dragged

const playerName = () => st?.name || 'odx';
const session = () => st?.session || null;

// ---- reading and writing -------------------------------------------------------------------------------------------

let loadSeq = 0; // an answer overtaken by a newer read or write is dropped
function take(data, error) {
  loadSeq++;
  st = error ? null : data;
  stError = error || '';
  stAt = performance.now();
  render();
  document.body.dataset.ready = '';
}
async function load() {
  const seq = ++loadSeq;
  const r = await request('GET', '/api/streamer');
  if (seq === loadSeq) take(r.data, r.error);
}

/** A streamer write. The gateway answers with the new state; a refusal is said, and the page shows what is true. */
async function write(path, body) {
  if (busy) return false;
  busy = true;
  const r = await request('POST', path, body);
  busy = false;
  if (r.error) { toast(r.error, { key: 'play' }); await load(); return false; }
  if (r.data && Array.isArray(r.data.frontends)) take(r.data);
  else await load();
  return true;
}

// ---- now playing ---------------------------------------------------------------------------------------------------

const ICONS = { play: '<path d="M7 5v14l11-7z"/>', pause: '<path d="M6 5h4v14H6zM14 5h4v14h-4z"/>' };

function position() {
  const s = session();
  if (!s) return 0;
  let p = s.positionMs || 0;
  if (s.state === 'playing') p += performance.now() - stAt;
  const d = s.meta?.durationMs || 0;
  return Math.max(0, d ? Math.min(p, d) : p);
}

function hash(str) {
  let h = 5381;
  for (let i = 0; i < str.length; i++) h = ((h << 5) + h + str.charCodeAt(i)) >>> 0;
  return h.toString(36);
}

/** The artwork, through the gateway (a controller's own URL may be LAN-only or self-signed); asked once per track. */
function renderArt(meta) {
  const img = $('#art');
  const key = meta.artUrl ? hash([meta.artUrl, meta.title, meta.album].join('\n')) : '';
  if (img.dataset.key !== key) {
    img.dataset.key = key;
    delete img.dataset.failed;
    if (key) img.src = `/api/streamer/art?v=${key}`;
    else img.removeAttribute('src');
  }
  const show = Boolean(key) && !img.dataset.failed;
  img.hidden = !show;
  img.alt = show ? `Artwork: ${meta.album || meta.title || 'this track'}` : '';
  $('#art-none').hidden = show;
}

/** Roon gives its titles and artwork once the owner enables the gateway's extension in Roon; until then, say where. */
function renderRoon() {
  $('#roon-notice').hidden = st?.roon?.state !== 'waiting for approval';
}

function renderNow() {
  const s = session();
  document.body.dataset.playing = String(Boolean(s));
  $('#now').hidden = !s;
  $('#idle').hidden = Boolean(s);
  if (!s) {
    $('#idle-text').textContent = stError ? `The gateway's player is not available: ${stError}`
      : st?.enabled === false ? 'No player is switched on on the gateway (odx serve --frontends names them).'
      : `Play to “${playerName()}” from Roon, a UPnP app, AirPlay or Spotify. It shows here and plays through the DEQX.`;
    return;
  }
  const meta = s.meta || {};
  const from = streamSource(s.source);
  const st8 = $('#now-state');
  st8.dataset.state = s.state;
  st8.textContent = { playing: 'Playing', paused: 'Paused', buffering: 'Buffering…' }[s.state] || '';
  $('#title').textContent = meta.title || `Playing from ${from}`;
  $('#artist').textContent = meta.artist || '';
  $('#album').textContent = meta.album || '';
  $('#from').textContent = `from ${from}${s.controller ? ` · controlled by ${s.controller}` : ''}`;
  // Bit-perfect only when the gateway says nothing was resampled or attenuated on the way.
  const fmt = $('#format');
  fmt.textContent = fmtFormat(s.format, s.codec ?? s.format?.codec);
  if (fmt.textContent && (s.bitPerfect === true || s.format?.bitPerfect === true)) {
    const bp = document.createElement('span');
    bp.className = 'bp';
    bp.textContent = 'bit-perfect';
    fmt.append(' · ', bp);
  }
  renderArt(meta);
  renderTransport(s, from);
  renderProgress();
}

/** Only the controls the source offers; a play/pause it offers one half of says what it cannot do. */
function renderTransport(s, from) {
  const can = new Set(s.controls || []);
  const who = s.controller || 'its own app';
  for (const b of $$('#transport [data-control]')) {
    const c = b.dataset.control;
    if (c !== 'toggle') { b.hidden = !can.has(c); continue; }
    const want = s.state === 'paused' ? 'play' : 'pause';
    b.hidden = !can.has('play') && !can.has('pause');
    b.disabled = !can.has(want);
    b.setAttribute('aria-label', want === 'play' ? 'Play' : 'Pause');
    if (b.dataset.shows !== want) { b.dataset.shows = want; $('svg', b).innerHTML = ICONS[want]; }
  }
  const toggle = $('[data-control="toggle"]');
  const why = !['play', 'pause', 'next', 'prev', 'stop'].some((c) => can.has(c)) ? `${from} is controlled from ${who}: it takes no commands from here.`
    : !toggle.hidden && toggle.disabled ? `${from} cannot be ${s.state === 'paused' ? 'started' : 'paused'} from here: use ${who}.` : '';
  toggle.title = toggle.disabled ? why : '';
  $('#transport-why').textContent = why;
  $('#transport-why').hidden = !why;
  const seek = $('#seek');
  const d = s.meta?.durationMs || 0;
  seek.hidden = !d;
  seek.setAttribute('aria-disabled', String(!can.has('seek')));
  seek.tabIndex = can.has('seek') ? 0 : -1;
  seek.setAttribute('aria-valuemax', String(d));
  $('#duration').textContent = d ? fmtClock(d) : '';
}

function renderProgress() {
  const s = session();
  if (!s) return;
  const d = s.meta?.durationMs || 0;
  const p = dragMs ?? position();
  $('#elapsed').textContent = fmtClock(p);
  const seek = $('#seek');
  seek.setAttribute('aria-valuenow', String(Math.round(p)));
  seek.setAttribute('aria-valuetext', d ? `${fmtClock(p)} of ${fmtClock(d)}` : fmtClock(p));
  seek.style.setProperty('--pos', d ? `${(p / d) * 100}%` : '0%');
}

const canSeek = () => Boolean(session()?.controls?.includes('seek') && session().meta?.durationMs);
const seekTo = (ms) => write('/api/streamer/control', { action: 'seek', positionMs: Math.round(Math.max(0, Math.min(session().meta.durationMs, ms))) });

function wireNow() {
  for (const b of $$('#transport [data-control]')) {
    b.addEventListener('click', () => {
      const s = session();
      if (!s) return;
      const c = b.dataset.control;
      write('/api/streamer/control', { action: c === 'toggle' ? (s.state === 'paused' ? 'play' : 'pause') : c });
    });
  }
  $('#art').addEventListener('error', (e) => { e.target.dataset.failed = 'true'; if (session()) renderArt(session().meta || {}); });
  // The bar: a click or a drag seeks on release; the arrow keys move 10 s.
  const seek = $('#seek');
  const msAt = (e) => {
    const r = $('.groove', seek).getBoundingClientRect();
    return Math.max(0, Math.min(1, (e.clientX - r.left) / r.width)) * session().meta.durationMs;
  };
  seek.addEventListener('pointerdown', (e) => {
    if (!canSeek()) return;
    seek.setPointerCapture(e.pointerId);
    dragMs = msAt(e);
    renderProgress();
  });
  seek.addEventListener('pointermove', (e) => { if (dragMs !== null && canSeek()) { dragMs = msAt(e); renderProgress(); } });
  seek.addEventListener('pointerup', async () => {
    if (dragMs === null) return;
    const to = dragMs;
    if (canSeek()) await seekTo(to); // the bar stays where it was let go until the gateway answers
    dragMs = null;
    renderProgress();
  });
  seek.addEventListener('pointercancel', () => { dragMs = null; renderProgress(); });
  seek.addEventListener('keydown', (e) => {
    const step = { ArrowRight: 10000, ArrowUp: 10000, ArrowLeft: -10000, ArrowDown: -10000 }[e.key];
    if (!step || !canSeek()) return;
    e.preventDefault();
    seekTo(position() + step);
  });
  setInterval(() => { if (document.visibilityState === 'visible') renderProgress(); }, 250);
}

// ---- the front ends: how to play to the gateway --------------------------------------------------------------------

// How each is reached from its controller, with the player's name as that controller lists it.
const HOW = {
  slimproto: (n) => [['Roon', `Settings › Setup › Enable Squeezebox support, then enable “${n}” under Audio`], ['Lyrion', `pick “${n}” in the player menu`]],
  upnp: (n) => [['UPnP apps', `pick “${n}” as the renderer in BubbleUPnP or mconnect`]],
  airplay: (n) => [['AirPlay', `pick “${n}” in the AirPlay menu`]],
  spotify: (n) => [['Spotify', `pick “${n}” in Spotify's device list`]],
};
const STATE_WORD = { starting: 'Starting…', ready: 'Ready', playing: 'Playing', error: 'Not working', off: 'Off' };

function feRow(f) {
  const li = document.createElement('li');
  li.className = 'fe';
  li.dataset.fe = f.id;
  li.innerHTML = '<span class="fe-dot" aria-hidden="true"></span><div class="fe-text"><span class="fe-name"></span><span class="fe-detail"></span></div><button class="switch" type="button" role="switch" aria-checked="false" data-writes="stream"></button>';
  const text = $('.fe-text', li);
  for (const [who, how] of (HOW[f.id] || (() => []))(playerName())) {
    const p = document.createElement('p');
    p.className = 'fe-how';
    const b = document.createElement('b');
    b.textContent = who;
    p.append(b, `: ${how}`);
    text.append(p);
  }
  $('.switch', li).addEventListener('click', (e) => write('/api/streamer/frontend', { id: f.id, on: e.currentTarget.getAttribute('aria-checked') !== 'true' }));
  return li;
}

function renderFrontends() {
  const list = st?.frontends || [];
  $('#fe-card').hidden = !list.length;
  const host = $('#frontends');
  const drawn = JSON.stringify([playerName(), list.map((f) => f.id)]);
  if (host.dataset.drawn !== drawn) { // rows are kept while the list is the same, so a switch keeps the focus
    host.replaceChildren(...list.map(feRow));
    host.dataset.drawn = drawn;
  }
  for (const f of list) {
    const li = host.querySelector(`[data-fe="${CSS.escape(f.id)}"]`);
    const status = typeof f.status === 'string' ? { state: f.status } : f.status || {};
    const stateNow = f.on ? status.state || 'starting' : 'off';
    li.dataset.state = stateNow;
    $('.fe-name', li).textContent = f.name || f.id;
    $('.fe-detail', li).textContent = !f.on ? 'Off' : status.detail || STATE_WORD[stateNow] || stateNow;
    const sw = $('.switch', li);
    sw.setAttribute('aria-checked', String(Boolean(f.on)));
    sw.setAttribute('aria-label', `${f.name || f.id} on`);
  }
}

// ---- output ----------------------------------------------------------------------------------------------------------

function setLine(el, text, bad) {
  el.textContent = text;
  el.dataset.bad = String(Boolean(bad));
}

function renderOutput() {
  const o = st?.output;
  $('#output-card').hidden = !o;
  if (!o) return;
  for (const b of $$('[data-output]')) b.setAttribute('aria-checked', String(o.selected === b.dataset.output));
  $('#output-none').hidden = Boolean(o.selected);
  $('#wired').hidden = o.selected !== 'wired';
  $('#wireless').hidden = o.selected !== 'wireless';

  // The DEQX on another input than the one this output feeds: said, with the switch one tap away. Never by itself.
  const di = st.deqxInput;
  const off = Boolean(di && di.matches === false && di.wanted);
  $('#input-notice').hidden = !off;
  if (off) {
    $('#input-text').textContent = `The DEQX is on ${sourceName(state, di.current)}:`;
    $('#input-switch').textContent = `Switch to ${sourceName(state, di.wanted)}`;
  }

  const w = o.wired || {};
  const devices = w.devices || [];
  const pick = $('#wired-device');
  const opts = devices.map((d) => new Option(d.name, d.name));
  if (!w.device) opts.unshift(new Option('No output chosen', ''));
  else if (!devices.some((d) => d.name === w.device)) opts.unshift(new Option(`${w.device} (not connected)`, w.device));
  const sig = opts.map((x) => `${x.value}\t${x.text}`).join('\n');
  if (pick.dataset.drawn !== sig) { pick.replaceChildren(...opts); pick.dataset.drawn = sig; }
  if (document.activeElement !== pick) pick.value = w.device || '';
  pick.disabled = !devices.length;
  setLine($('#wired-state'), w.error ? w.error
    : !w.device ? 'No output chosen: pick the one the DEQX is connected to, usually its USB input.'
    : !w.available ? `${w.device} is not available.`
    : session() ? `Playing to ${w.device}.` : `Ready on ${w.device}.`, w.error || (w.device && !w.available));

  const wl = o.wireless || {};
  const delay = fmtDelay(wl.delayMs);
  setLine($('#wireless-state'), wl.error ? wl.error
    : !wl.available ? 'The DEQX\'s streamer is not available.'
    : wl.playing ? `Playing on the DEQX's streamer${delay ? `, ${delay}` : ''}.`
    : `Starts on the DEQX's streamer when something plays${delay ? `, ${delay}` : ''}.`, wl.error || !wl.available);
}

function wireOutput() {
  for (const b of $$('[data-output]')) {
    b.addEventListener('click', () => { if (st?.output?.selected !== b.dataset.output) write('/api/streamer/output', { output: b.dataset.output }); });
  }
  $('#wired-device').addEventListener('change', (e) => {
    e.target.blur(); // the answer may set it again
    if (e.target.value) write('/api/streamer/output', { output: 'wired', device: e.target.value });
  });
  // The same switch Listen's source tiles make (POST /api/source), then what the gateway's player sees of it.
  $('#input-switch').addEventListener('click', async (e) => {
    const wanted = st?.deqxInput?.wanted;
    if (!wanted) return;
    const b = e.currentTarget;
    b.disabled = true;
    const r = await request('POST', '/api/source', { source: wanted });
    b.disabled = false;
    if (r.error) toast(`The DEQX is still on ${sourceName(state, st.deqxInput.current)}: ${r.error}`, { key: 'play' });
    await load();
  });
}

// ---- volume ----------------------------------------------------------------------------------------------------------

const MODE_WHY = {
  fixed: 'The volume slider in Roon, on the phone or in Spotify does nothing here, so nothing on the network can change how loud the system plays.',
  down: 'The controller\'s slider can turn the music down, never louder than the DEQX\'s own volume allows. Turned down, playback is no longer bit-perfect.',
};

let volumeKnown = false; // the snapshot carries a zero volume until the gateway has read the unit
let localVol = null; // while the listener is stepping, their value rather than the lagging pushed one
let localTimer;
const setVolume = volumeSender({
  post: async (path, body) => {
    const r = await request('POST', path, body);
    if (r.error) toast(r.error, { key: 'volume' });
    return r.data || null;
  },
  clamp: (db) => Math.max(MIN_DB, Math.min(state.maxVolumeDb, db)),
  onLocal: (db) => {
    localVol = db;
    clearTimeout(localTimer);
    if (db !== null) localTimer = setTimeout(() => { localVol = null; renderVolume(); }, 1500);
    renderVolume();
  },
});
const stepVolume = (delta) => setVolume(Math.round(((localVol ?? state.volumeDb) + delta) * 2) / 2);

function renderVolume() {
  const mode = st?.volume?.mode;
  $('#mode').hidden = !mode;
  if (mode) {
    for (const b of $$('[data-mode]')) b.setAttribute('aria-checked', String(mode === b.dataset.mode));
    $('#mode-why').textContent = MODE_WHY[mode] || '';
  }
  if (!state) return;
  const online = Boolean(state.connected);
  if (online) volumeKnown = true;
  document.body.dataset.muted = String(Boolean(state.muted));
  $('#vol-readout').textContent = volumeKnown ? `${fmtDb(localVol ?? state.volumeDb)} dB` : '– dB';
  $('#vol-readout').title = state.muted ? 'Muted' : '';
  $('#vol-down').disabled = $('#vol-up').disabled = !online || !volumeKnown;
}

function wireVolume() {
  $('#vol-up').addEventListener('click', () => stepVolume(1));
  $('#vol-down').addEventListener('click', () => stepVolume(-1));
  for (const b of $$('[data-mode]')) {
    b.addEventListener('click', () => { if (st?.volume?.mode !== b.dataset.mode) write('/api/streamer/volume-mode', { mode: b.dataset.mode }); });
  }
}

// ---- state -----------------------------------------------------------------------------------------------------------

function render() {
  renderRoon();
  renderNow();
  renderFrontends();
  renderOutput();
  renderVolume();
}

/** What of the snapshot the streamer's full state depends on: its session, and the input the unit is on. */
const follows = (s) => JSON.stringify([s?.streamer ?? null, s?.source ?? null]);

function wire() {
  wireNow();
  wireOutput();
  wireVolume();
  const events = new EventSource('/api/events');
  events.addEventListener('state', (e) => {
    const next = JSON.parse(e.data);
    const changed = state !== null && follows(next) !== follows(state);
    state = next;
    if (changed) load();
    else render();
  });
  events.addEventListener('error', () => { if (state) { state = { ...state, connected: false }; render(); } });
  load();
  // The rest (a front end coming up, the output's state, the position drifting) has no event: read it now and then.
  setInterval(() => { if (document.visibilityState === 'visible' && !busy && dragMs === null) load(); }, 5000);
  document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'visible') load(); });
}

wire();
