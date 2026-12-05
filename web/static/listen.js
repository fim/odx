// Listen: the everyday remote. Volume, input, the speaker correction and room EQ as real switches with pickers that
// show what will change before anything is sent, and a summary of the outputs. Everything else (every EQ band,
// output trims and delays, profile files, unit details) is in Library › System. State arrives over /api/events;
// after an EQ or profile write the shell (shell.js) offers Undo.

import { $, $$, cleanError, checkIcon, request } from './ds.js';
import { SOURCES, MIN_DB, bandDiff, deepestCut, displayName, eqStatus, fmtDb, fmtHz, minus, setLabel, sourceName, streamSource } from './format.js';
import { onSets } from './shell.js';
import { volumeSender } from './volume.js';
import { startMeters } from './meters.js';
import { graph, sweepsFor } from './soundviz.js';
import { loadPrefs, onPrefs, watchRev, favFirst, starred, notesPanel, renameSource } from './prefs.js';

let state = null;
let sets = [];
let volumeKnown = false; // the snapshot carries a zero volume until the gateway has read the unit
let maxDb = NaN;
let localVol = null; // while the user is adjusting, their value rather than the lagging pushed one
let localUntil = 0;
let busy = false; // one sound write at a time: a double tap must not send two
let profileNotes = null;
let setNotes = null;

// ---- requests and notices -----------------------------------------------------------------------------------------

let noticeTimer;
function notice(msg) {
  const n = $('#notice');
  n.textContent = msg;
  n.hidden = false;
  clearTimeout(noticeTimer);
  noticeTimer = setTimeout(() => (n.hidden = true), 6000);
}

async function send(method, path, body) {
  try {
    const res = await fetch(path, {
      method,
      headers: method === 'GET' ? {} : { 'Content-Type': 'application/json' }, // the gateway takes only JSON writes, a bare DELETE too
      body: method === 'GET' ? undefined : JSON.stringify(body ?? {}),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      notice(data.error ? cleanError(data.error) : `The gateway answered ${res.status}.`);
      return null;
    }
    return data;
  } catch {
    notice('The gateway is not responding. Check that odx serve is running.');
    return null;
  }
}
const post = (path, body) => send('POST', path, body ?? {});

async function getJSON(path) {
  try {
    const res = await fetch(path);
    const body = await res.json().catch(() => ({}));
    return res.ok ? { data: body } : { error: body.error || `HTTP ${res.status}` };
  } catch {
    return { error: 'the gateway is not responding' };
  }
}

// ---- volume ---------------------------------------------------------------------------------------------------------

// Fader taper: the bottom 12 % covers −∞ up to a knee (−70 dB, or 30 dB below a very low ceiling); the rest is
// linear in dB up to the ceiling. With a ceiling within 30 dB of −∞ the whole fader is linear.
const KNEE_POS = 0.12;
function taper() {
  const kneeDb = Math.min(-70, maxDb - 30);
  return kneeDb <= MIN_DB ? { pos: 0, db: MIN_DB } : { pos: KNEE_POS, db: kneeDb };
}
function dbToPos(db) {
  const k = taper();
  if (db <= MIN_DB) return 0;
  if (db <= k.db) return (k.pos * (db - MIN_DB)) / (k.db - MIN_DB);
  return Math.min(1, k.pos + ((1 - k.pos) * (db - k.db)) / (maxDb - k.db));
}
function posToDb(pos) {
  const k = taper();
  pos = Math.max(0, Math.min(1, pos));
  const db = pos <= k.pos && k.pos > 0 ? MIN_DB + (pos / k.pos) * (k.db - MIN_DB) : k.db + ((pos - k.pos) / (1 - k.pos)) * (maxDb - k.db);
  return clampDb(Math.round(db * 2) / 2);
}
const clampDb = (db) => Math.max(MIN_DB, Math.min(maxDb, db));

// Every control sends an absolute target from what the user sees, clamped to the ceiling (volume.js, shared with
// Play).
const currentVol = () => localVol ?? state.volumeDb;
const stepVolume = (delta) => setVolume(Math.round((currentVol() + delta) * 2) / 2);
const setVolume = volumeSender({
  post, clamp: clampDb,
  onLocal: (db) => { if (db === null) { localVol = null; renderVolume(); } else showLocal(db); },
});
function showLocal(db) {
  localVol = db;
  localUntil = performance.now() + 1500;
  renderVolume();
}

function renderVolume() {
  if (!state) return;
  const fader = $('#fader');
  if (!volumeKnown) {
    $('#vol-readout .num').textContent = '–';
    fader.classList.add('unknown');
    return;
  }
  fader.classList.remove('unknown');
  const useLocal = localVol !== null && performance.now() < localUntil;
  if (!useLocal) localVol = null;
  const db = useLocal ? localVol : state.volumeDb;
  $('#vol-readout .num').textContent = fmtDb(db);
  fader.setAttribute('aria-valuenow', String(db));
  fader.setAttribute('aria-valuemax', String(maxDb));
  fader.setAttribute('aria-valuetext', `${fmtDb(db)} dB`);
  fader.style.setProperty('--pos', `${dbToPos(db) * 100}%`);
}

function renderTicks() {
  const marks = [MIN_DB, -60, -50, -40, -30, -20, maxDb].filter((d, i, a) => d <= maxDb && a.indexOf(d) === i);
  $('.ticks').replaceChildren(...marks.map((d) => {
    const t = document.createElement('span');
    t.className = 'tick' + (d === maxDb ? ' max' : '');
    t.style.left = `${dbToPos(d) * 100}%`;
    t.textContent = d === MIN_DB ? '−∞' : minus(String(d));
    if (d === maxDb) t.title = 'Volume ceiling set on the gateway';
    return t;
  }));
  $('#ceiling strong').textContent = `${minus(String(maxDb))} dB`;
}

function wireFader() {
  const fader = $('#fader');
  const groove = $('.groove', fader);
  const dbAt = (e) => {
    const r = groove.getBoundingClientRect();
    return posToDb((e.clientX - r.left) / r.width);
  };
  fader.addEventListener('pointerdown', (e) => {
    if (!state?.connected || !volumeKnown) return;
    fader.setPointerCapture(e.pointerId);
    fader.classList.add('dragging');
    fader.focus();
    setVolume(dbAt(e));
  });
  fader.addEventListener('pointermove', (e) => {
    if (fader.classList.contains('dragging')) setVolume(dbAt(e));
  });
  const end = () => fader.classList.remove('dragging');
  fader.addEventListener('pointerup', end);
  fader.addEventListener('pointercancel', end);
  fader.addEventListener('keydown', (e) => {
    if (!state?.connected) return;
    const cur = currentVol();
    const step = { ArrowUp: 0.5, ArrowRight: 0.5, ArrowDown: -0.5, ArrowLeft: -0.5, PageUp: 3, PageDown: -3 }[e.key];
    let target;
    if (step !== undefined) target = cur + step;
    else if (e.key === 'End') target = maxDb;
    else if (e.key === 'Home') target = MIN_DB;
    else return;
    e.preventDefault();
    setVolume(Math.round(target * 2) / 2);
  });
  // The wheel adjusts volume only once the fader has focus, so scrolling the page past it never changes the level.
  fader.addEventListener('wheel', (e) => {
    if (!state?.connected || document.activeElement !== fader || e.deltaY === 0) return;
    e.preventDefault();
    stepVolume(e.deltaY < 0 ? 0.5 : -0.5);
  }, { passive: false });
}

// ---- sources --------------------------------------------------------------------------------------------------------

function buildSources() {
  const groups = ['Digital', 'Analogue', 'Network'].map((kind) => {
    const g = document.createElement('div');
    g.className = 'src-group';
    const h = document.createElement('h3');
    h.textContent = kind;
    const tiles = document.createElement('div');
    tiles.className = 'src-tiles';
    for (const s of SOURCES.filter((x) => x.kind === kind)) {
      const b = document.createElement('button');
      b.type = 'button';
      b.className = 'tile';
      b.dataset.source = s.id;
      b.dataset.writes = 'level';
      b.setAttribute('aria-pressed', 'false');
      const name = document.createElement('span');
      name.className = 'tile-name';
      const n = document.createElement('span');
      n.className = 'name';
      name.append(n, checkIcon());
      const sub = document.createElement('span');
      sub.className = 'tile-sub kind';
      b.append(name, sub);
      b.addEventListener('click', () => post('/api/source', { source: s.id }));
      tiles.append(b);
    }
    g.append(h, tiles);
    return g;
  });
  $('#sources').replaceChildren(...groups);
}

// Each input under its shown name; a renamed one keeps its usual name underneath.
function renderSources() {
  for (const b of $$('[data-source]')) {
    const s = SOURCES.find((x) => x.id === b.dataset.source);
    const name = sourceName(state, s.id);
    const renamed = name !== s.name;
    $('.name', b).textContent = name;
    $('.kind', b).textContent = renamed ? s.name : s.kind === 'Network' ? 'Network player' : s.kind;
    b.setAttribute('aria-pressed', String(state.source === s.id));
    b.title = renamed ? `${name} (${s.name})` : s.name;
  }
  $('#now-source').textContent = state.source === 'setup' ? 'Setup mode: music is muted' : sourceName(state, state.source);
}

function wireRename() {
  const form = $('#rename');
  const sel = $('#rename-source');
  const fill = () => {
    const src = sel.value;
    const l = state?.sourceLabels?.[src];
    $('#rename-label').value = l?.origin === 'local' ? l.label : '';
    $('#rename-label').placeholder = sourceName(state, src);
  };
  $('#rename-open').addEventListener('click', (e) => {
    form.hidden = !form.hidden;
    e.currentTarget.setAttribute('aria-expanded', String(!form.hidden));
    if (form.hidden) return;
    sel.replaceChildren(...SOURCES.map((s) => new Option(sourceName(state, s.id) === s.name ? s.name : `${sourceName(state, s.id)} (${s.name})`, s.id)));
    sel.value = SOURCES.some((s) => s.id === state?.source) ? state.source : SOURCES[0].id;
    fill();
    $('#rename-label').focus();
  });
  sel.addEventListener('change', fill);
  const done = (err) => {
    if (err) { notice(err); return; }
    form.hidden = true;
    $('#rename-open').setAttribute('aria-expanded', 'false');
  };
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const label = $('#rename-label').value.trim();
    done(await renameSource(sel.value, label || null));
  });
  $('#rename-clear').addEventListener('click', async () => done(await renameSource(sel.value, null)));
}

// ---- sound: correction and room EQ, each a switch and a picker with a review ------------------------------------------

const activeProfile = () => state?.profiles?.find((p) => p.name === state.profile);
const activeSet = () => { const e = eqStatus(state, sets); return e.kind === 'set' ? sets.find((s) => s.name === e.name) : null; };
let profileReview = null; // {name, sig}: the profile picked and waiting for Apply, and what its review said
let eqReview = null; // {name, sig}: the set picked and waiting for Apply, likewise

function renderSound() {
  const blind = Boolean(state.blind);
  document.body.dataset.blind = String(blind);
  $('#blind-banner').hidden = !blind;
  $('#snd-hidden').hidden = !blind;
  refreshReviews();
  if (blind) return;
  // Correction.
  const corr = $('#corr-switch');
  corr.setAttribute('aria-checked', String(!state.bypassed));
  const hasBypass = Boolean(activeProfile()?.hasBypass);
  corr.dataset.available = String(hasBypass);
  corr.title = hasBypass ? '' : 'This profile has no bypass version';
  const pick = $('#profile-pick');
  const want = JSON.stringify(favFirst(state.profiles || [], 'profile', (p) => p.name).map((p) => starred('profile', p.name, displayName(p.name)) + p.name));
  if (pick.dataset.drawn !== want) {
    pick.replaceChildren(...favFirst(state.profiles || [], 'profile', (p) => p.name).map((p) => new Option(starred('profile', p.name, displayName(p.name)), p.name)));
    pick.dataset.drawn = want;
  }
  if (!profileReview) pick.value = state.profile;
  $('#corr-note').textContent = state.bypassed ? 'Bypassed: the speakers play uncorrected.' : `On: ${displayName(state.profile) || '–'}${activeProfile()?.builtIn ? ' (factory profile)' : ''}.`;
  // Room EQ.
  const eq = eqStatus(state, sets);
  $('#eq-switch').setAttribute('aria-checked', String(!state.peqOff));
  const ep = $('#eq-pick');
  const opts = favFirst(sets, 'eqset', (s) => s.name).map((s) => new Option(`${starred('eqset', s.name, setLabel(s))} · ${s.bands.length} band${s.bands.length === 1 ? '' : 's'}`, s.name));
  if (eq.kind === 'custom' || eq.kind === 'none' || eq.kind === 'off') {
    const label = eq.kind === 'off' ? 'EQ off (bands kept aside)' : eq.kind === 'none' ? 'No bands' : `Unsaved bands · ${eq.bands}`;
    opts.unshift(new Option(label, ''));
  }
  const sig = opts.map((o) => o.value + o.text).join('\n');
  if (ep.dataset.drawn !== sig) { ep.replaceChildren(...opts); ep.dataset.drawn = sig; }
  if (!eqReview) ep.value = eq.kind === 'set' ? eq.name : '';
  drawCurve();
  const cut = deepestCut(state.peq || []);
  $('#eq-note').textContent = state.peqOff ? 'EQ off: its bands are kept aside.'
    : cut ? `Deepest cut ${fmtDb(cut.dB)} dB at ${fmtHz(cut.Fc)}` : (state.peq || []).length ? 'Boosts only' : 'No bands';
  profileNotes?.update();
  setNotes?.update();
}

// The two graphs: each speaker at 1 m and the seat, as measured and through what plays (soundviz.js). The sweeps are
// read once and again when the Library changes (a page that stored one fires a storage event; the shell's own
// refreshSteps does too).
let sweeps = null;
let corrGraph = null, eqGraph = null;
async function loadSweeps() {
  const r = await request('GET', '/api/measure');
  sweeps = sweepsFor(r.data ? r.data.measurements || [] : []);
  drawCurve();
}

function drawCurve() {
  if (!sweeps || !state || state.blind) return;
  const legend = (id, sw, word) => {
    const names = ['L', 'R'].map((s) => sw[s] && `${s === 'L' ? 'Left' : 'Right'}: ${sw[s].name}`).filter(Boolean);
    $(id).textContent = names.length ? `${word} ${names.join(' · ')}` : '';
  };
  const hasSpk = Boolean(sweeps.speaker.L || sweeps.speaker.R);
  $('#corr-empty').hidden = hasSpk;
  $('#corr-curve').toggleAttribute('hidden', !hasSpk); // an <svg> has no .hidden property
  legend('#corr-legend', sweeps.speaker, 'At 1 m:');
  if (hasSpk) {
    // Bypassed: the speakers play uncorrected, so only the measurement is drawn.
    const through = state.bypassed || !state.profile ? '' : `profile=${encodeURIComponent(state.profile)}`;
    corrGraph(sweeps.speaker, through);
  }
  const hasSeat = Boolean(sweeps.seat.L || sweeps.seat.R);
  $('#eq-empty').hidden = hasSeat;
  $('#eq-curve').toggleAttribute('hidden', !hasSeat);
  legend('#eq-legend', sweeps.seat, 'At the seat:');
  if (hasSeat) {
    const bands = state.peqOff ? [] : state.peq || [];
    eqGraph(sweeps.seat, bands.length ? 'eq=unit' : '', JSON.stringify(bands));
  }
  $('#eq-curve').dataset.off = String(Boolean(state.peqOff));
}

function reviewPanel(box, title, items, applyId, applyText, onApply, onCancel, changed = false) {
  box.replaceChildren();
  const h = document.createElement('h3');
  h.textContent = title;
  const ul = document.createElement('ul');
  for (const it of items) {
    const li = document.createElement('li');
    li.dataset.kind = it.kind;
    li.textContent = it.text;
    ul.append(li);
  }
  const actions = document.createElement('div');
  actions.className = 'review-actions';
  const apply = document.createElement('button');
  apply.type = 'button';
  apply.className = 'btn primary';
  apply.id = applyId;
  apply.textContent = applyText;
  apply.addEventListener('click', onApply);
  const cancel = document.createElement('button');
  cancel.type = 'button';
  cancel.className = 'btn';
  cancel.textContent = 'Cancel';
  cancel.addEventListener('click', onCancel);
  actions.append(apply, cancel);
  box.append(h, ul, actions);
  box.hidden = false;
  if (changed) {
    // The text under the button just changed: a tap already under way must not confirm what nobody has read.
    apply.disabled = true;
    setTimeout(() => { apply.disabled = false; if (!box.hidden && box.contains(apply)) apply.focus(); }, REVIEW_PAUSE_MS);
  } else apply.focus();
}

const REVIEW_PAUSE_MS = 800;
const STALE = { kind: 'stale', text: 'The unit changed: review again' };

function closeProfileReview() {
  profileReview = null;
  $('#profile-review').hidden = true;
  if (state) renderSound();
}
function closeEqReview() {
  eqReview = null;
  $('#eq-review').hidden = true;
  if (state) renderSound();
}

/** What switching to a profile would do now: {items, idle}, or null when it no longer applies (gone, or playing). */
function profileReviewOf(name) {
  const target = (state.profiles || []).find((p) => p.name === name);
  if (!target || state.blind || name === state.profile) return null;
  return { idle: false, items: [
    { kind: 'changed', text: `${displayName(state.profile)}${state.bypassed ? ' (bypassed)' : ''} → ${displayName(name)}` },
    { kind: 'note', text: `${displayName(name)} brings its own stored EQ bands, so the room EQ may change too.` },
    ...(target.builtIn ? [{ kind: 'note', text: 'It is a factory profile.' }] : []),
  ] };
}

/** What applying a set would do now: {items, idle (the unit holds its bands already)}, or null when the set is gone. */
function setReviewOf(name) {
  const set = sets.find((s) => s.name === name);
  if (!set || state.blind) return null;
  const now = state.peqOff ? [] : state.peq || [];
  const diff = bandDiff(now, set.bands);
  const items = diff.length ? diff : [{ kind: 'note', text: 'The bands are the same as now.' }];
  if (state.peqOff) items.push({ kind: 'note', text: 'The EQ is off: applying turns it on with these bands.' });
  items.push({ kind: 'note', text: `Written to ${displayName(state.profile)}${state.bypassed ? ' (bypassed)' : ''}.` });
  return { items, idle: !diff.length && !state.peqOff };
}

function reviewProfile(name, changed = false) {
  const r = profileReviewOf(name);
  if (!r) { closeProfileReview(); return; }
  profileReview = { name, sig: JSON.stringify(r.items) };
  reviewPanel($('#profile-review'), 'Switch the speaker correction?', changed ? [STALE, ...r.items] : r.items, 'profile-apply', 'Switch', async () => {
    if (busy) return;
    busy = true;
    await post('/api/profile', { name, bypass: false });
    busy = false;
    closeProfileReview();
  }, closeProfileReview, changed);
}

function reviewSet(name, changed = false) {
  const r = setReviewOf(name);
  if (!r) { closeEqReview(); return; }
  eqReview = { name, sig: JSON.stringify(r.items) };
  reviewPanel($('#eq-review'), `Apply "${name}"?`, changed ? [STALE, ...r.items] : r.items, 'eq-apply', 'Apply to the unit', async () => {
    if (busy) return;
    busy = true;
    await post(`/api/peq/sets/${encodeURIComponent(name)}/apply`);
    busy = false;
    closeEqReview();
  }, closeEqReview, changed);
}

/**
 * A review can sit open for hours while the unit changes under it. On every snapshot (and every change to the sets)
 * each open review is computed again: when what it would do changed, its text is replaced, marked, and Apply waits a
 * moment; when nothing is left to do (the unit holds it already, the set or profile is gone, a blind test began) it
 * closes. What Apply writes is then always what the panel says.
 */
function refreshReviews() {
  for (const [open, of, redraw, box, clear] of [
    [eqReview, setReviewOf, reviewSet, '#eq-review', () => { eqReview = null; }],
    [profileReview, profileReviewOf, reviewProfile, '#profile-review', () => { profileReview = null; }],
  ]) {
    if (!open || busy) continue;
    const r = of(open.name);
    if (r && JSON.stringify(r.items) === open.sig) continue;
    if (!r || r.idle) { clear(); $(box).hidden = true; } else redraw(open.name, true);
  }
}

function wireSound() {
  $('#profile-pick').addEventListener('change', (e) => reviewProfile(e.target.value));
  $('#eq-pick').addEventListener('change', (e) => (e.target.value ? reviewSet(e.target.value) : closeEqReview()));
  $('#corr-switch').addEventListener('click', async () => {
    if (busy || !state) return;
    busy = true;
    await post('/api/profile/bypass', { on: !state.bypassed });
    busy = false;
  });
  $('#eq-switch').addEventListener('click', async () => {
    if (busy || !state) return;
    busy = true;
    await post(state.peqOff ? '/api/peq/on' : '/api/peq/off');
    busy = false;
  });
  profileNotes = notesPanel($('#profile-notes'), () => (state && !state.blind && state.profile
    ? { kind: 'profile', name: state.profile, title: 'Notes on this profile' } : null), { open: true });
  setNotes = notesPanel($('#set-notes'), () => {
    const s = state && !state.blind ? activeSet() : null;
    return s ? { kind: 'eqset', name: s.name, title: `Notes on ${s.name}` } : null;
  }, { open: true });
  // Notes open from an (i) beside each name, in an overlay; the button carries their count.
  for (const k of ['profile', 'set']) {
    const btn = $(`#${k}-notes-btn`), dlg = $(`#${k}-notes-dlg`), count = $('.notes-count', $(`#${k}-notes`));
    btn.addEventListener('click', () => dlg.showModal());
    dlg.addEventListener('click', (e) => { if (e.target === dlg) dlg.close(); }); // a click on the backdrop
    const sync = () => { btn.querySelector('.info-count').textContent = (count?.textContent || '').replace(/\D/g, ''); };
    if (count) new MutationObserver(sync).observe(count, { childList: true, characterData: true, subtree: true });
    sync();
  }
  corrGraph = graph($('#corr-curve'), { smooth: 1 / 12, refHz: [300, 3000], request });
  eqGraph = graph($('#eq-curve'), { smooth: 1 / 6, refHz: [300, 600], request });
  loadSweeps();
  window.addEventListener('storage', (e) => { if (e.key === 'odx.measure.session') loadSweeps(); });
  onPrefs(() => { if (state) renderSound(); });
  onSets((list) => { sets = list; if (state) renderSound(); });
}

// ---- outputs summary --------------------------------------------------------------------------------------------------

const OUT_GROUPS = [['Sub', 0], ['Bass', 2], ['Mid', 4], ['High', 6]];

function buildOutputs() {
  $('#out-groups').replaceChildren(...OUT_GROUPS.map(([name, i]) => {
    const g = document.createElement('div');
    g.className = 'out-group';
    g.innerHTML = `<h3></h3>
      <div class="meter-row"><span class="mono ch-l">L</span><div class="lvl" role="meter" data-meter="out-${i}" aria-valuemin="-80" aria-valuemax="0" aria-valuenow="-120"><i></i></div></div>
      <div class="meter-row"><span class="mono ch-r">R</span><div class="lvl r" role="meter" data-meter="out-${i + 1}" aria-valuemin="-80" aria-valuemax="0" aria-valuenow="-120"><i></i></div></div>
      <div class="mono out-state" data-out="${i}"></div>`;
    $('h3', g).textContent = name;
    $(`[data-meter="out-${i}"]`, g).setAttribute('aria-label', `${name} left level`);
    $(`[data-meter="out-${i + 1}"]`, g).setAttribute('aria-label', `${name} right level`);
    return g;
  }));
}

function renderOutputs() {
  if (state.blind || !state.trims) return;
  let changed = 0;
  for (const [, i] of OUT_GROUPS) {
    const parts = [];
    let alert = false;
    for (const [side, ch] of [['L', i], ['R', i + 1]]) {
      const t = state.trims[ch];
      const d = state.delays?.[ch] || 0;
      const bits = [];
      if (t.muted) { bits.push('muted'); alert = true; }
      if (t.db) bits.push(`${fmtDb(t.db, { sign: true })} dB`);
      if (t.inverted) bits.push('inverted');
      if (d) bits.push(`${(d / 48).toFixed(2)} ms`);
      if (bits.length) { changed++; parts.push(`${side} ${bits.join(', ')}`); }
    }
    const el = $(`[data-out="${i}"]`);
    el.textContent = parts.join(' · ') || '0 dB · 0.00 ms';
    el.dataset.alert = String(alert);
  }
  $('#out-summary').textContent = changed ? `8 outputs · ${changed} with a trim, mute, inversion or delay` : '8 outputs · no trims, mutes or delays';
}

// ---- streamer ---------------------------------------------------------------------------------------------------------

const ICONS = {
  play: '<path d="M7 5v14l11-7z"/>',
  pause: '<path d="M6 5h4v14H6zM14 5h4v14h-4z"/>',
  stop: '<path d="M6 6h12v12H6z"/>',
};
let gatewayPlaying = false; // the gateway's own playback (a test signal): the button stops it
let measuring = false; // ... unless it is a measurement (Automatic, Live), which its own page stops

let streamOnly = false; // the streamer plays a web stream (one of our test signals, a radio): it stops, it cannot pause

/** A stream Volumio cannot pause: the gateway's own file (left playing if its playback's gateway restarted), a radio. */
const cannotPause = (np) => !!np && np.status === 'play' && (np.service === 'webradio' || np.trackType === 'webradio' || /\/api\/play\/stream\//.test(np.uri || ''));

/** The gateway's own player (play.html) while a source plays to it: the snapshot's {source, state, title, artist}. */
const hub = () => state?.streamer || null;

/**
 * The middle button: stop for the gateway's own test signal, pause or play for the gateway's player while a source
 * plays to it, else stop for a stream on the DEQX's streamer, pause while that plays, otherwise play.
 */
function renderToggle() {
  const h = hub();
  const status = volumio.np && volumio.np.status;
  const shows = gatewayPlaying ? 'stop' : h ? (h.state === 'paused' ? 'play' : 'pause') : streamOnly ? 'stop' : status === 'play' ? 'pause' : 'play';
  const b = $('[data-stream="toggle"]');
  b.disabled = measuring;
  b.title = measuring ? 'A measurement is playing: stop it on its page.' : '';
  if (b.dataset.shows === shows) return;
  b.dataset.shows = shows;
  b.setAttribute('aria-label', shows[0].toUpperCase() + shows.slice(1));
  $('svg', b).innerHTML = ICONS[shows];
}

async function refreshStream() {
  const [{ data: np, error }, play] = await Promise.all([getJSON('/api/stream'), getJSON('/api/play')]);
  const active = play.data && play.data.active;
  gatewayPlaying = !!active;
  measuring = !!active && active.owner !== 'play'; // a measurement's playback: not stopped from here
  streamOnly = cannotPause(np);
  volumio = { np, error };
  renderNow();
}

// What the DEQX's own streamer last answered (GET /api/stream), kept so a snapshot can redraw the widget.
let volumio = { np: null, error: '' };

/** The now-playing line: the gateway's player while a source plays to it (linking to Play), else the DEQX's streamer. */
function renderNow() {
  renderToggle();
  const el = $('#np');
  const h = hub();
  if (h) {
    const what = [h.title, h.artist].filter(Boolean).join(' · ') || 'Playing';
    const from = streamSource(h.source);
    el.innerHTML = '<a class="title" href="play.html"></a><span class="artist"></span>';
    $('.title', el).textContent = what;
    $('.artist', el).textContent = `${from ? ` · from ${from}` : ''}${h.state === 'paused' ? ' (paused)' : ''}`;
    el.dataset.hub = 'true';
    return;
  }
  delete el.dataset.hub;
  const { np, error } = volumio;
  if (!np && !error) return; // not asked yet
  if (error) { el.textContent = `Streamer not reachable: ${error}`; return; }
  if (!np.title) { el.textContent = 'Streamer: nothing playing'; return; }
  el.innerHTML = '<span class="title"></span> · <span class="artist"></span>';
  $('.title', el).textContent = np.title;
  $('.artist', el).textContent = [np.artist, np.album].filter(Boolean).join(', ') + (np.status === 'play' ? '' : ` (${np.status === 'pause' ? 'paused' : 'stopped'})`);
}

// ---- state ---------------------------------------------------------------------------------------------------------

function render() {
  if (!state) return;
  if (state.maxVolumeDb !== maxDb) { maxDb = state.maxVolumeDb; renderTicks(); }
  const online = state.connected;
  if (online) volumeKnown = true;
  document.body.dataset.online = String(online);
  document.body.dataset.muted = String(state.muted);
  $('#conn-text').textContent = online ? 'Connected' : `Not connected. Retrying (${state.error || 'no reply'})`;
  $('#vol-state').textContent = !online ? 'Controls are paused until the unit is back.' : state.muted ? 'Muted' : state.source === 'setup' ? 'Setup mode: music is muted' : '';
  $('#mute').setAttribute('aria-pressed', String(state.muted));
  $('.mute-label').textContent = state.muted ? 'Muted' : 'Mute';
  $('#mute').setAttribute('aria-label', state.muted ? 'Unmute' : 'Mute');
  renderVolume();
  renderSources();
  renderNow();
  renderSound();
  renderOutputs();
  setEnabled(online);
}

function setEnabled(online) {
  for (const el of $$('#vol-down, #vol-up, #mute, [data-source], #profile-pick, #eq-pick, #eq-switch')) el.disabled = !online;
  $('#corr-switch').disabled = !online || $('#corr-switch').dataset.available !== 'true';
  $('#fader').setAttribute('aria-disabled', String(!online));
}

function wire() {
  buildSources();
  buildOutputs();
  wireFader();
  wireRename();
  wireSound();
  $('#vol-up').addEventListener('click', () => stepVolume(1));
  $('#vol-down').addEventListener('click', () => stepVolume(-1));
  $('#mute').addEventListener('click', async () => {
    // A mute right after a source switch is held by the gateway until the input settles (up to ~4 s).
    const slow = setTimeout(() => { $('#vol-state').textContent = state?.muted ? 'Unmuting…' : 'Muting…'; }, 400);
    await post('/api/mute', { toggle: true });
    clearTimeout(slow);
    render();
  });
  for (const b of $$('[data-stream]')) {
    b.addEventListener('click', async () => {
      const h = hub();
      if (b.dataset.stream === 'toggle' && gatewayPlaying) await post('/api/play/stop');
      // The gateway's player: its source does what it can and the gateway says why when it cannot (409).
      else if (h) await post('/api/streamer/control', { action: b.dataset.stream === 'toggle' ? (h.state === 'paused' ? 'play' : 'pause') : b.dataset.stream });
      else await post(`/api/stream/${b.dataset.stream === 'toggle' && streamOnly ? 'stop' : b.dataset.stream}`);
      setTimeout(refreshStream, 400);
    });
  }
  const events = new EventSource('/api/events');
  events.addEventListener('state', (e) => {
    const hadHub = Boolean(hub());
    state = JSON.parse(e.data);
    if (hadHub !== Boolean(hub())) refreshStream(); // the DEQX's own streamer started or stopped with the session
    watchRev(state);
    render();
    document.body.dataset.ready = '';
  });
  events.addEventListener('error', () => {
    if (state) { state = { ...state, connected: false, error: 'gateway unreachable' }; render(); }
    $('#conn-text').textContent = 'Not connected to the gateway. Retrying';
  });
  refreshStream();
  loadPrefs();
  startMeters();
  setInterval(() => { if (document.visibilityState === 'visible') refreshStream(); }, 10000);
}

wire();
