// Fair listening comparisons: level-matched A/B, blind and ABX, run by the gateway (/api/compare). The level match
// and the seat sweeps it comes from are shown before starting (POST /api/compare/preview); a running comparison
// switches by pad or key and keeps a log; the results carry the ABX p-value and notes. The gateway keeps the blind
// secret; this page only ever shows what a comparison's view discloses.

import { $, $$, cleanError, checkIcon } from './ds.js';
import { displayName as pretty, fmtDb as fmtDbF, fmtWhen, sameBands, setLabel, sourceName } from './format.js';
import { loadPrefs, prefsNow, watchRev, isFav, favFirst, starred, notesPanel } from './prefs.js';
import { series, deltas, summary, chartSVG } from './plots/compare.js';

const fmtDb = (db) => fmtDbF(db);
const MAX_ROWS = 4;
const TRIM_STEP = 0.5;

let state = null; // the gateway snapshot, from /api/events
let view = null; // the comparison shown (active, or the one whose results are open)
let sets = [];
let seats = { L: [], R: [] };
let mode = 'ab';
let busy = false; // one switch or answer at a time: a double tap must not send two
let previous = null; // the label played before the current one, for Space
let runlog = []; // what happened in the running comparison, for the session log

// ---- gateway ------------------------------------------------------------------------------------------------------

let noticeTimer;
function notice(msg) {
  const n = $('#notice');
  n.textContent = msg;
  n.hidden = false;
  clearTimeout(noticeTimer);
  noticeTimer = setTimeout(() => (n.hidden = true), 7000);
}

async function send(method, path, body, { quiet = false, signal } = {}) {
  try {
    const res = await fetch(path, {
      method,
      signal,
      headers: method === 'GET' ? {} : { 'Content-Type': 'application/json' }, // the gateway takes only JSON writes, a bare DELETE too
      body: method === 'GET' ? undefined : JSON.stringify(body ?? {}),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      const msg = data.error ? cleanError(data.error).replace(/^volume above the configured ceiling: /, '') : `The gateway answered ${res.status}.`;
      if (!quiet) notice(msg);
      return quiet ? { error: msg, status: res.status } : null;
    }
    return data;
  } catch {
    if (!quiet) notice('The gateway is not responding. Check that odx serve is running.');
    return quiet ? { error: 'The gateway is not responding.' } : null;
  }
}
const get = (path) => send('GET', path);
const post = (path, body = {}) => send('POST', path, body);

// gone is an answer saying the gateway has no such comparison: it restarted without it.
const gone = (r) => r?.status === 404 && /no comparison/.test(r.error);

// act sends a write on the comparison shown. If the gateway no longer has it, the page says so (lost) rather than
// showing the raw error; any other refusal is a notice. It returns the answer, or null.
async function act(path, body = {}) {
  const r = await send('POST', path, body, { quiet: true });
  if (!r?.error) return r;
  if (gone(r)) lost();
  else notice(r.error);
  return null;
}

// The options a comparison was started with, kept by the page that started it so it can be started again if the
// gateway loses it: a blind test's view names no contenders until it ends. The listener chose them, so they are no
// secret; the order is never here.
const SETUP_KEY = 'odx.compare.setup';
function rememberSetup(id, body) {
  try { localStorage.setItem(SETUP_KEY, JSON.stringify({ id, ...body })); } catch { /* no storage: labelled and ABX views still name theirs */ }
}
function recalledSetup(v) {
  let s = null;
  try { s = JSON.parse(localStorage.getItem(SETUP_KEY) || 'null'); } catch { /* no storage */ }
  if (s?.id === v.id && Array.isArray(s.contenders)) {
    const { id, ...body } = s;
    return body;
  }
  const named = v.labels.filter((l) => l.contender).map((l) => l.contender);
  if (v.mode === 'blind' || named.length < 2) return null;
  const body = { mode: v.mode, contenders: named, seat: v.seat };
  if (v.mode === 'abx') body.trials = v.abx?.trials;
  return body;
}

// ---- what to expect: the predicted curves -------------------------------------------------------------------------

// The gateway's curves (compare.CurvesOf) for the options: each one at the seat or its filter alone, level-matched,
// and each other one minus a reference (A unless picked), with a sentence per option. One choice of view for every
// panel on the page, remembered; the reference is each panel's own.
const VIEW_KEY = 'odx.compare.curves';
let curvesView = 'seat';
try { if (localStorage.getItem(VIEW_KEY) === 'filter') curvesView = 'filter'; } catch { /* no storage: the seat view */ }
const panels = [];

const VIEW_NOTES = {
  seat: 'Predicted at your seat from the seat sweeps, each option at its matched level, 1/6-octave smoothed.',
  filter: 'Each option’s correction and EQ alone, without the room, at its matched level.',
};

// fromName reads a contender's name (PROFILE[:bypass][@EQSET]) back, for the legend.
function fromName(name = '') {
  const at = name.indexOf('@');
  const prof = at < 0 ? name : name.slice(0, at);
  const c = { profile: prof.replace(/:bypass$/, '') };
  if (prof.endsWith(':bypass')) c.bypass = true;
  if (at >= 0) c.eq = name.slice(at + 1);
  return c;
}

const SVG_NS = 'http://www.w3.org/2000/svg';

// expectPanel fills root with the curves' view: the toggle, the options' curves with their legend, the delta panel
// and the caption. set(curves) draws them; set(null, why) shows why there are none (or hides the panel without why).
function expectPanel(root, heading = 'h3') {
  root.classList.add('cmp-expect', 'cmp-stack');
  root.innerHTML = `<div class="card-head cmp-expect-head"><${heading} class="eyebrow">What to expect</${heading}>
    <div class="seg" role="group" aria-label="Curves to show"><button type="button" data-view="seat">At the seat</button><button type="button" data-view="filter">The change only</button></div></div>
    <p class="lbl cmp-expect-note"></p>
    <div class="plot cmp-plot-levels"><svg class="cmp-levels" xmlns="${SVG_NS}" role="img"></svg></div>
    <ul class="plot-legend cmp-expect-legend"></ul>
    <div class="cmp-ref"><span class="lbl">Difference from</span><div class="seg" role="group" aria-label="Difference from"></div></div>
    <p class="lbl cmp-delta-title"></p>
    <div class="plot cmp-plot-delta"><svg class="cmp-delta" xmlns="${SVG_NS}" role="img"></svg></div>
    <p class="cmp-expect-caption" aria-live="polite"></p>`;
  const levels = $('svg.cmp-levels', root);
  const delta = $('svg.cmp-delta', root);
  const refSeg = $('.cmp-ref .seg', root);
  let data = null;
  let why = '';
  let refLabel = null; // the option the others are drawn against; the first (A, or 1) unless picked
  refSeg.addEventListener('click', (e) => {
    const b = e.target.closest('[data-ref]');
    if (!b) return;
    refLabel = b.dataset.ref;
    draw();
  });
  const fit = (svg) => {
    const r = svg.getBoundingClientRect();
    const W = Math.max(240, Math.round(r.width) || 340);
    const H = Math.max(80, Math.round(r.height) || 200);
    svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
    return [W, H];
  };
  const draw = () => {
    for (const b of $$('[data-view]', root)) b.setAttribute('aria-pressed', String(b.dataset.view === curvesView));
    const has = Boolean(data?.contenders?.length > 1);
    for (const el of root.children) if (!el.classList.contains('cmp-expect-head') && !el.classList.contains('cmp-expect-caption')) el.hidden = !has;
    $('.seg', root).hidden = !has;
    if (!has) {
      $('.cmp-expect-caption', root).textContent = why;
      return;
    }
    const labels = data.contenders.map((c) => c.label);
    const ref = Math.max(0, labels.indexOf(refLabel));
    const s = series(data, curvesView);
    const d = deltas(data, curvesView, ref);
    const a = labels[ref];
    if (refSeg.dataset.built !== labels.join(',')) {
      refSeg.replaceChildren(...labels.map((l) => Object.assign(document.createElement('button'), { type: 'button', textContent: l, title: `Draw the others against ${l}` })));
      [...refSeg.children].forEach((b, i) => { b.dataset.ref = labels[i]; b.setAttribute('aria-label', `Difference from ${labels[i]}`); });
      refSeg.dataset.built = labels.join(',');
    }
    for (const b of refSeg.children) b.setAttribute('aria-pressed', String(b.dataset.ref === a));
    $('.cmp-expect-note', root).textContent = VIEW_NOTES[curvesView];
    levels.innerHTML = chartSVG(s, ...fit(levels)).svg;
    levels.setAttribute('aria-label', `${curvesView === 'seat' ? 'Predicted response at the seat' : 'The change each option makes'}: ${s.map((x) => x.label).join(', ')}`);
    delta.innerHTML = chartSVG(d, ...fit(delta), { delta: true }).svg;
    delta.setAttribute('aria-label', `Difference from ${a}`);
    $('.cmp-delta-title', root).textContent = d.length === 1 ? `${d[0].label} − ${a}: above the line, ${d[0].label} is louder there` : `Each option − ${a}: above the line, louder than ${a} there`;
    $('.cmp-expect-legend', root).replaceChildren(...s.map((x) => {
      const li = document.createElement('li');
      li.style.color = x.colour;
      const i = document.createElement('i');
      const t = document.createElement('span');
      t.textContent = `${x.label} · ${describe(fromName(x.name))}`;
      li.append(i, t);
      return li;
    }));
    $('.cmp-expect-caption', root).replaceChildren(...summary(data, curvesView, ref).map((line) => Object.assign(document.createElement('span'), { textContent: line })));
  };
  for (const b of $$('[data-view]', root)) {
    b.addEventListener('click', () => {
      curvesView = b.dataset.view;
      try { localStorage.setItem(VIEW_KEY, curvesView); } catch { /* no storage: this visit only */ }
      for (const p of panels) p.draw();
    });
  }
  if (typeof ResizeObserver === 'function') {
    let w = 0;
    new ResizeObserver(([e]) => { const nw = Math.round(e.contentRect.width); if (nw !== w) { w = nw; if (!root.hidden) draw(); } }).observe(root);
  }
  const panel = {
    key: null, // what the curves shown are of (a stored comparison's id and offsets), so they are fetched once
    set(curves, reason = '') {
      data = curves;
      why = reason;
      root.hidden = !curves && !reason;
      draw();
    },
    draw,
  };
  panels.push(panel);
  return panel;
}

let setupExpect, sessionExpect, resultsExpect;

// showStoredCurves draws comparison v's curves into panel from the gateway, once per comparison and offsets. A blind
// or ABX test's are only asked for once it has ended: the gateway refuses them before, and the page never asks.
async function showStoredCurves(panel, v) {
  if (v.mode !== 'ab' && v.active) {
    panel.key = null;
    panel.set(null);
    return;
  }
  const key = `${v.id}:${v.labels.map((l) => `${l.offsetDb ?? ''}`).join(',')}`;
  if (panel.key === key) return;
  panel.key = key;
  const r = await send('GET', `/api/compare/${encodeURIComponent(v.id)}/curves`, undefined, { quiet: true });
  if (panel.key !== key) return; // superseded
  if (r?.error) panel.set(null, `No curves for this comparison: ${r.error}`);
  else panel.set(r);
}

// ---- setup --------------------------------------------------------------------------------------------------------

const MODE_HINTS = {
  ab: 'Each option under its letter, with its level match.',
  blind: 'Shuffled numbers: rate what you hear, and see which was which at the end.',
  abx: 'Two options. In each trial X is one of them at random; say which.',
};
const START_LABELS = { ab: 'Start comparison', blind: 'Start blind session', abx: 'Start ABX' };

function profileOptions() {
  return favFirst(state?.profiles || [], 'profile', (p) => p.name).map((p) => new Option(starred('profile', p.name, pretty(p.name)), p.name));
}

function eqOptions() {
  return [new Option('Its own EQ', 'stored'), new Option('No EQ', 'off'), ...favFirst(sets, 'eqset', (s) => s.name).map((s) => {
    const o = new Option(starred('eqset', s.name, setLabel(s)), `set:${s.name}`);
    o.title = s.name; // the stored name, as the Library shows it
    return o;
  })];
}

function field(label, control) {
  const l = document.createElement('label');
  l.className = 'fld';
  const s = document.createElement('span');
  s.className = 'lbl';
  s.textContent = label;
  l.append(s, control);
  return l;
}

function addRow(c = {}) {
  const rows = $('#rows');
  if (rows.children.length >= MAX_ROWS) return;
  const li = document.createElement('li');
  li.className = 'cmp-row';
  const letter = document.createElement('span');
  letter.className = 'cmp-row-letter';
  letter.setAttribute('aria-hidden', 'true');
  const prof = document.createElement('select');
  prof.className = 'sel';
  prof.dataset.field = 'profile';
  prof.append(...profileOptions());
  const eq = document.createElement('select');
  eq.className = 'sel';
  eq.dataset.field = 'eq';
  eq.append(...eqOptions());
  const bypass = document.createElement('button');
  bypass.type = 'button';
  bypass.className = 'btn cmp-bypass';
  bypass.dataset.field = 'bypass';
  bypass.textContent = 'Bypass';
  bypass.title = 'Play this profile’s bypass version (no correction)';
  bypass.setAttribute('aria-pressed', String(Boolean(c.bypass)));
  bypass.addEventListener('click', () => { bypass.setAttribute('aria-pressed', String(bypass.getAttribute('aria-pressed') !== 'true')); schedulePreview(); });
  const level = document.createElement('div');
  level.className = 'cmp-level';
  level.innerHTML = '<span class="lbl">Level match</span><span class="val">–</span><div class="lm-bar"><i></i></div>';
  const remove = document.createElement('button');
  remove.type = 'button';
  remove.className = 'link-btn cmp-remove';
  remove.textContent = 'Remove';
  remove.addEventListener('click', () => { li.remove(); renumber(); schedulePreview(); });
  if (c.profile) prof.value = c.profile;
  eq.value = c.eq === undefined ? 'stored' : c.eq === 'off' ? 'off' : `set:${c.eq}`;
  if (!eq.value) eq.value = 'stored';
  prof.addEventListener('change', schedulePreview);
  eq.addEventListener('change', schedulePreview);
  const profLine = document.createElement('div');
  profLine.className = 'cmp-prof-line';
  profLine.append(prof, bypass);
  li.append(letter, field('Speaker correction', profLine), field('Room EQ', eq), level, remove);
  rows.append(li);
  renumber();
}

function renumber() {
  const rows = [...$('#rows').children];
  rows.forEach((li, i) => {
    const l = 'ABCD'[i];
    $('.cmp-row-letter', li).textContent = l;
    $('[data-field="profile"]', li).setAttribute('aria-label', `Option ${l}: profile`);
    $('[data-field="eq"]', li).setAttribute('aria-label', `Option ${l}: EQ`);
    $('[data-field="bypass"]', li).setAttribute('aria-label', `Option ${l}: bypass`);
    $('.cmp-remove', li).hidden = rows.length <= 2;
  });
  const max = mode === 'abx' ? 2 : MAX_ROWS;
  $('#add-row').hidden = rows.length >= max;
  $('#add-now').hidden = rows.length >= max;
}

function setMode(m) {
  mode = m;
  for (const b of $$('[data-mode]')) b.setAttribute('aria-checked', String(b.dataset.mode === m));
  $('#mode-hint').textContent = MODE_HINTS[m];
  $('#start').textContent = START_LABELS[m];
  $('#trials-field').hidden = m !== 'abx';
  if (m === 'abx') while ($('#rows').children.length > 2) $('#rows').lastElementChild.remove();
  renumber();
  schedulePreview();
}

// Sensible first rows: the listener's starred profiles first, then the rest of their own, then the unit's built-in
// ones, each in the unit's order. A starred EQ set goes on both rows, so the two corrections are heard through the
// same room EQ; with none starred each row keeps its own.
function defaultRows() {
  const all = state?.profiles || [];
  const names = [...all.filter((p) => !p.builtIn), ...all.filter((p) => p.builtIn)].map((p) => p.name);
  const eq = sets.map((s) => s.name).find((n) => isFav('eqset', n));
  $('#rows').replaceChildren();
  for (const p of favFirst(names, 'profile').slice(0, 2)) addRow({ profile: p, eq });
}

function seatLabel(m) {
  return `${m.name} · ${fmtWhen(m.at)}`;
}

function fillSeats() {
  for (const [side, sel] of [['L', $('#seat-left')], ['R', $('#seat-right')]]) {
    sel.replaceChildren(...seats[side].map((m) => new Option(seatLabel(m), m.id)));
  }
  renderSeatSource();
}

function renderSeatSource() {
  const l = seats.L.find((m) => m.id === $('#seat-left').value);
  const r = seats.R.find((m) => m.id === $('#seat-right').value);
  $('#seat-source').textContent = l && r ? `${l.name} / ${r.name} · ${fmtWhen(l.at)}` : 'no seat sweeps yet';
}

async function loadSetupData() {
  const [s, m] = await Promise.all([get('/api/peq/sets'), get('/api/measure')]);
  sets = s?.sets || [];
  renderNow();
  const all = (m?.measurements || []).slice().sort((a, b) => (a.at < b.at ? 1 : -1));
  seats = { L: all.filter((x) => x.channel === -1), R: all.filter((x) => x.channel === -2) };
  fillSeats();
}

function readRows() {
  return [...$('#rows').children].map((li) => {
    const c = { profile: $('[data-field="profile"]', li).value };
    if ($('[data-field="bypass"]', li).getAttribute('aria-pressed') === 'true') c.bypass = true;
    const eq = $('[data-field="eq"]', li).value;
    if (eq === 'off') c.eq = 'off';
    else if (eq.startsWith('set:')) c.eq = eq.slice(4);
    return c;
  });
}

// The level match up front: predicted for the rows as they stand, a moment after the last change.
let previewTimer = null;
let previewSeq = 0;
let previewAbort = null;
function schedulePreview() {
  clearTimeout(previewTimer);
  previewTimer = setTimeout(preview, 250);
}
async function preview() {
  if ($('#setup').hidden) return;
  const rows = [...$('#rows').children];
  const show = (li, text, w, quietest, err) => {
    const lv = $('.cmp-level', li);
    lv.dataset.quietest = String(Boolean(quietest));
    $('.val', lv).innerHTML = '';
    $('.val', lv).append(text);
    if (quietest !== undefined && !err) {
      const n = document.createElement('span');
      n.className = 'lm-note';
      n.textContent = quietest ? 'quietest' : 'turned down';
      $('.val', lv).append(n);
    }
    $('.val', lv).classList.toggle('err', Boolean(err));
    $('.lm-bar > i', lv).style.setProperty('--w', `${w}%`);
  };
  if (rows.length < 2 || !seats.L.length || !seats.R.length) {
    for (const li of rows) show(li, '–', 0);
    previewSeq++; // an answer still on its way is for other rows
    setupExpect.set(null);
    return;
  }
  const seq = ++previewSeq;
  previewAbort?.abort(); // a superseded prediction must not keep the gateway reading profiles
  previewAbort = new AbortController();
  const r = await send('POST', '/api/compare/preview', { contenders: readRows(), seat: { left: $('#seat-left').value, right: $('#seat-right').value } }, { quiet: true, signal: previewAbort.signal });
  if (seq !== previewSeq) return;
  if (!r || r.error) {
    rows.forEach((li, i) => show(li, i === 0 ? `Cannot predict: ${r?.error || 'no answer'}` : '–', 0, undefined, true));
    setupExpect.set(null);
    return;
  }
  setupExpect.set(r.curves || null);
  const lo = Math.min(...r.offsetDb);
  rows.forEach((li, i) => {
    const off = r.offsetDb[i];
    show(li, `${fmtDb(off)} dB`, lo < 0 ? Math.round(100 * (1 - off / (lo * 1.4))) : 100, Math.abs(off) < 0.05);
  });
}

async function start() {
  if (busy) return;
  const contenders = readRows();
  if (!seats.L.length || !seats.R.length) {
    notice('There are no seat sweeps to predict the levels from. Measure the seat in Tune › Measure first.');
    return;
  }
  const body = { mode, contenders, seat: { left: $('#seat-left').value, right: $('#seat-right').value } };
  if (mode === 'abx') body.trials = Number($('#trials').value) || 10;
  busy = true;
  $('#start').textContent = 'Predicting the levels…';
  $('#start').disabled = true;
  const v = await post('/api/compare', body);
  busy = false;
  $('#start').textContent = START_LABELS[mode];
  $('#start').disabled = false;
  if (v) { rememberSetup(v.id, body); runlog = []; previous = null; show(v); }
}

// ---- session ------------------------------------------------------------------------------------------------------

const MODE_TITLES = { ab: 'Labelled comparison', blind: 'Blind comparison', abx: 'ABX test' };
// An EQ set by what plus when ("Harman · 11 Nov 18:21"), its stored name for one deleted since.
const setName = (name) => { const s = sets.find((x) => x.name === name); return s ? setLabel(s) : name; };
const describe = (c) => (c ? pretty(c.profile) + (c.bypass ? ' bypassed' : '') + (c.eq === 'off' ? ', no EQ' : c.eq ? `, ${setName(c.eq)}` : ', own EQ') : '');

function keyFor(label) {
  return /^[A-D]$/.test(label) ? label : label === 'X' ? 'X' : label;
}

function keyCell(lv) {
  const cell = document.createElement('div');
  cell.className = 'cmp-cell';
  cell.dataset.label = lv.label;
  const key = document.createElement('button');
  key.type = 'button';
  key.className = 'cmp-key';
  key.dataset.writes = 'measure'; // a switch of what plays (writes.js)
  key.setAttribute('aria-pressed', 'false');
  key.setAttribute('aria-keyshortcuts', keyFor(lv.label));
  const kbd = document.createElement('kbd');
  kbd.textContent = keyFor(lv.label);
  kbd.setAttribute('aria-hidden', 'true');
  const label = document.createElement('span');
  label.className = 'cmp-label';
  label.textContent = lv.label;
  key.append(kbd, checkIcon(), label);
  if (lv.name) {
    const name = document.createElement('span');
    name.className = 'cmp-name';
    name.textContent = describe(lv.contender);
    key.append(name);
  }
  key.setAttribute('aria-label', lv.name ? `Play ${lv.label}: ${describe(lv.contender)}` : `Play ${lv.label}`);
  key.addEventListener('click', () => play(lv.label));
  cell.append(key);
  const measure = document.createElement('button');
  measure.type = 'button';
  measure.className = 'link-btn cmp-measure';
  measure.dataset.measure = lv.label;
  measure.dataset.writes = 'measure';
  measure.textContent = 'Measure this';
  measure.setAttribute('aria-label', `Play ${lv.label} and measure it with the microphone`);
  measure.addEventListener('click', () => measureLabel(lv.label));
  if (view.mode === 'abx' && lv.label === 'X') {
    cell.append(measure);
    return cell;
  }
  const info = document.createElement('div');
  info.className = 'cmp-info';
  const off = document.createElement('span');
  off.className = 'cmp-offset';
  info.append(off);
  const trim = document.createElement('span');
  trim.className = 'cmp-trim';
  for (const d of [-TRIM_STEP, TRIM_STEP]) {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'chip';
    b.dataset.trim = String(d);
    b.dataset.writes = 'measure';
    b.textContent = d < 0 ? '−' : '+';
    b.setAttribute('aria-label', `${d < 0 ? 'Lower' : 'Raise'} ${lv.label} by ${TRIM_STEP} dB`);
    b.addEventListener('click', () => trimBy(lv.label, d));
    trim.append(b);
  }
  info.append(trim);
  cell.append(info);
  if (view.mode !== 'abx') { // ratings: the score of a blind test, optional beside a preference when labelled
    const scale = document.createElement('div');
    scale.className = 'seg cmp-rate';
    scale.setAttribute('role', 'group');
    scale.setAttribute('aria-label', `Rate ${lv.label}`);
    for (let r = 1; r <= 5; r++) {
      const b = document.createElement('button');
      b.type = 'button';
      b.dataset.rate = String(r);
      b.textContent = String(r);
      b.setAttribute('aria-label', `Rate ${lv.label} ${r} of 5`);
      b.addEventListener('click', () => rate(lv.label, r));
      scale.append(b);
    }
    cell.append(scale);
  }
  cell.append(measure);
  return cell;
}

function renderSession() {
  $('#session-h').textContent = MODE_TITLES[view.mode];
  $('#end').textContent = view.mode === 'ab' ? 'End comparison' : 'End and reveal';
  const bank = $('#bank');
  const want = view.mode + ':' + view.labels.map((l) => l.label + (l.name || '')).join(',');
  if (bank.dataset.built !== want) {
    bank.replaceChildren(...view.labels.map(keyCell));
    bank.dataset.built = want;
    bank.dataset.mode = view.mode;
  }
  for (const lv of view.labels) {
    const cell = bank.querySelector(`[data-label="${lv.label}"]`);
    $('.cmp-key', cell).setAttribute('aria-pressed', String(view.current === lv.label));
    const off = $('.cmp-offset', cell);
    if (off) {
      const parts = [];
      if (lv.offsetDb !== undefined) parts.push(`${fmtDb(lv.offsetDb)} dB`);
      if (lv.trimDb) parts.push(`trim ${lv.trimDb > 0 ? '+' : ''}${fmtDb(lv.trimDb)}`);
      off.textContent = parts.join(', ') || 'Trim';
    }
    for (const b of $$('[data-rate]', cell)) b.setAttribute('aria-pressed', String(Number(b.dataset.rate) === lv.rating));
  }
  $('#now').textContent = view.current ? `Playing ${view.current}` : 'Tap a pad or press its key to play it';
  const abx = view.mode === 'abx' && view.abx;
  $('#abx').hidden = !abx;
  $('#answer').hidden = !abx;
  if (abx) {
    $('#trial').textContent = `Trial ${abx.trial || abx.trials} of ${abx.trials}: X is…`;
    const pips = $('#pips');
    if (pips.children.length !== abx.trials) pips.replaceChildren(...Array.from({ length: abx.trials }, () => Object.assign(document.createElement('li'), { className: 'pip' })));
    [...pips.children].forEach((p, i) => { p.dataset.state = i < abx.answered ? 'done' : i === abx.answered ? 'now' : ''; });
  }
  const pb = $('#prefer');
  pb.hidden = view.mode !== 'ab';
  if (!pb.hidden) preferButtons(pb, view);
  renderBase();
  renderRunlog();
  showStoredCurves(sessionExpect, view);
}

// ---- preference -----------------------------------------------------------------------------------------------------

// What the listener prefers, in words: "B: speakers v3, own EQ", "none", or '' when not said.
function preferenceText(v) {
  if (!v.preference) return '';
  if (v.preference === 'none') return 'none';
  const l = v.labels.find((x) => x.label === v.preference);
  return l?.contender ? `${l.label}: ${describe(l.contender)}` : v.preference;
}

// preferButtons fills box's segmented group with "I prefer A" … "No preference" for comparison v, pressed as v says.
function preferButtons(box, v) {
  const seg = $('.seg', box);
  const opts = [...v.labels.filter((l) => l.label !== 'X').map((l) => [l.label, `I prefer ${l.label}`]), ['none', 'No preference']];
  const want = opts.map(([k]) => k).join(',');
  if (seg.dataset.built !== want) {
    seg.replaceChildren(...opts.map(([k, text]) => {
      const b = document.createElement('button');
      b.type = 'button';
      b.dataset.prefer = k;
      b.textContent = text;
      b.addEventListener('click', () => prefer(k));
      return b;
    }));
    seg.dataset.built = want;
  }
  for (const b of seg.children) b.setAttribute('aria-pressed', String(b.dataset.prefer === v.preference));
}

async function prefer(label) {
  if (!view || busy) return;
  const value = view.preference === label ? '' : label; // a second tap takes it back
  const v = await act(`/api/compare/${encodeURIComponent(view.id)}/prefer`, { label: value });
  if (!v) return;
  view = v;
  if (v.active) {
    logEvent(!value ? 'Took back the preference' : value === 'none' ? 'No preference' : `You prefer ${value}`);
    renderSession();
  } else renderResults();
}

function logEvent(text) {
  runlog.push({ at: new Date(), text });
  renderRunlog();
}

function renderRunlog() {
  const ol = $('#runlog');
  ol.replaceChildren(...runlog.slice().reverse().map((e) => {
    const li = document.createElement('li');
    const t = document.createElement('time');
    t.dateTime = e.at.toISOString();
    t.textContent = e.at.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23' });
    const s = document.createElement('span');
    s.textContent = e.text;
    li.append(t, s);
    return li;
  }));
  ol.hidden = !runlog.length;
  $('#runlog-empty').hidden = runlog.length > 0;
}

function renderBase() {
  const c = state?.compare;
  $('#base .num').textContent = c && view && c.id === view.id ? fmtDb(c.baseDb) : '–';
}

async function play(label) {
  if (busy || !view?.active) return;
  busy = true;
  document.body.dataset.busy = 'true';
  $('#now').textContent = `Switching to ${label}…`;
  const was = view.current;
  const r = await act(`/api/compare/${encodeURIComponent(view.id)}/select`, { label });
  busy = false;
  delete document.body.dataset.busy;
  if (!view) return; // lost
  if (r) {
    view = r.comparison;
    if (was && was !== label) previous = was;
    logEvent(`Played ${label}`);
  } else view = { ...view, current: undefined };
  renderSession();
}

// measureLabel plays label, then opens the microphone page tagged with this comparison, so the measurement's context
// records the comparison and the label (the gateway hides what played until a blind test ends). The tab is opened
// at the tap, as browsers only allow that, and closed again if the switch is refused.
async function measureLabel(label) {
  if (busy || !view?.active) return;
  const tab = window.open('', '_blank');
  const id = view.id;
  await play(label);
  if (view?.current === label) {
    const url = `measure.html?${new URLSearchParams({ tag: id, purpose: 'validation' })}`;
    if (tab) tab.location.href = url;
    else location.href = url;
  } else if (tab) {
    tab.close();
  }
}

async function trimBy(label, d) {
  const lv = view.labels.find((l) => l.label === label);
  const db = Math.round(((lv?.trimDb || 0) + d) * 10) / 10;
  const v = await act(`/api/compare/${encodeURIComponent(view.id)}/trim`, { label, db });
  if (v) { view = v; logEvent(`Trimmed ${label} to ${fmtDb(db)} dB`); renderSession(); }
}

async function rate(label, r) {
  const lv = view.labels.find((l) => l.label === label);
  const rating = lv?.rating === r ? 0 : r;
  const v = await act(`/api/compare/${encodeURIComponent(view.id)}/rate`, { label, rating });
  if (v) { view = v; logEvent(rating ? `Rated ${label} ${rating} of 5` : `Cleared the rating of ${label}`); renderSession(); }
}

async function answer(a) {
  if (busy || !view?.active) return;
  busy = true;
  const n = view.abx?.trial;
  const v = await act(`/api/compare/${encodeURIComponent(view.id)}/answer`, { answer: a });
  busy = false;
  if (v) { logEvent(`Trial ${n}: X is ${a}`); show(v); }
}

async function end() {
  if (!view || !confirm(view.mode === 'ab' ? 'End this comparison?' : 'End the test and reveal which was which?')) return;
  const v = await act(`/api/compare/${encodeURIComponent(view.id)}/end`);
  if (v) show(v);
}

async function abandon() {
  if (!view || !confirm('Abandon this comparison? Its ratings and answers are lost.')) return;
  const r = await send('DELETE', `/api/compare/${encodeURIComponent(view.id)}`);
  if (r) { view = null; showSetup(); }
}

// Keys: A–D (and 1–4 in a blind test) play that option, X plays X, Space goes back to the one played before.
function onKey(e) {
  if (!view?.active || $('#session').hidden || e.metaKey || e.ctrlKey || e.altKey) return;
  if (e.target.closest?.('input, select, textarea, [contenteditable="true"]')) return;
  if (document.querySelector('.cmp-key[data-writes-off]')) return; // the keys do what the buttons do, which are off
  const k = e.key.length === 1 ? e.key.toUpperCase() : e.key;
  const labels = view.labels.map((l) => l.label);
  if (k === ' ') {
    if (previous && labels.includes(previous)) { e.preventDefault(); play(previous); }
    return;
  }
  // The keys printed on the buttons, and also by position: 1–4 and A–D both pick the n-th contender, so the same
  // keys work in labelled (A, B…) and blind (1, 2…) comparisons. X stays X in ABX.
  let pick = labels.includes(k) ? k : null;
  if (!pick) {
    const ordered = labels.filter((l) => l !== 'X');
    const i = /^[1-4]$/.test(k) ? Number(k) - 1 : /^[A-D]$/.test(k) ? k.charCodeAt(0) - 65 : -1;
    if (i >= 0 && i < ordered.length) pick = ordered[i];
  }
  if (pick) { e.preventDefault(); play(pick); }
}

// ---- results ------------------------------------------------------------------------------------------------------

function verdict(a) {
  if (!a.answered) return 'No trials were answered.';
  const p = a.pValue;
  const right = `${a.correct} of ${a.answered} right, p = ${p.toFixed(3)}.`;
  if (p < 0.01) return `${right} You heard a difference: guessing does this well less than once in a hundred tries.`;
  if (p < 0.05) return `${right} Very likely a real difference: guessing does this well less than once in twenty tries.`;
  return `${right} Not enough to tell from guessing${a.answered < 10 ? '; more trials would help' : ''}.`;
}

let resultNotes = null; // the notes on the comparison whose results are shown

function renderResults() {
  const a = view.abx;
  resultNotes ??= notesPanel($('#results-notes'), () => (view && !view.active ? { kind: 'compare', name: view.id, title: 'Notes on this comparison' } : null), { open: true });
  resultNotes.update();
  $('#review').href = `sessions.html?${new URLSearchParams({ tag: view.id })}`;
  $('#results-h').textContent = view.mode === 'abx' ? 'ABX result' : view.mode === 'blind' ? 'Blind comparison revealed' : 'Comparison ended';
  const idle = view.endedIdle ? 'It ended by itself: nothing was switched, trimmed or rated for an hour. ' : '';
  const pref = preferenceText(view);
  const said = pref === 'none' ? 'No preference between them.' : pref ? `You preferred ${pref}.` : '';
  $('#verdict').textContent = idle + (a ? verdict(a) : view.mode === 'blind' ? `${said ? `${said} ` : ''}Which number was which, with your ratings:` : said || 'No preference recorded yet.');
  const rp = $('#results-prefer');
  rp.hidden = view.mode !== 'ab'; // a labelled comparison takes it after the end too; a blind one only before the reveal
  if (!rp.hidden) preferButtons(rp, view);
  $('#reveal').replaceChildren(...view.labels.filter((l) => l.contender).map((l) => {
    const li = document.createElement('li');
    const tag = document.createElement('span');
    tag.className = 'cmp-reveal-label';
    tag.textContent = l.label;
    const what = document.createElement('span');
    what.textContent = describe(l.contender);
    const meta = document.createElement('span');
    meta.className = 'cmp-reveal-meta';
    meta.textContent = [l.offsetDb !== undefined ? `level ${fmtDb(l.offsetDb)} dB` : '', l.rating ? `rated ${l.rating} of 5` : ''].filter(Boolean).join(', ');
    li.append(tag, what, meta);
    return li;
  }));
  $('#log').replaceChildren(...(a?.log || []).map((t) => {
    const li = document.createElement('li');
    li.className = 'trial';
    li.dataset.correct = String(t.correct);
    li.textContent = `Trial ${t.n}: X was ${t.x}, you said ${t.answer}`;
    return li;
  }));
  showStoredCurves(resultsExpect, view);
}

// ---- lost ---------------------------------------------------------------------------------------------------------

let lostSetup = null; // the options to start again with, when known

// soFar is what the listener had done, from the last view the page had: ratings and ABX progress. Which number was
// which, and whether the answers were right, went with the gateway's secret.
function soFar(v) {
  const out = [];
  if (v.mode === 'abx' && v.abx) {
    out.push(`${v.abx.answered} of ${v.abx.trials} trials answered${v.abx.answered ? '; whether they were right went with the comparison' : ''}.`);
    return out;
  }
  const rated = v.labels.filter((l) => l.rating);
  for (const l of rated) out.push(`${v.mode === 'blind' ? l.label : `${l.label}, ${describe(l.contender)}`}: rated ${l.rating} of 5`);
  if (!rated.length) out.push('Nothing was rated yet.');
  else if (v.mode === 'blind') out.push('Which number was which went with the comparison.');
  return out;
}

// lost shows that the gateway no longer has the comparison on screen, with its results so far, and offers to start
// it again with the same options.
function lost() {
  const v = view;
  if (!v) return;
  view = null;
  lostSetup = recalledSetup(v);
  $('#setup').hidden = true;
  $('#session').hidden = true;
  $('#results').hidden = true;
  $('#lost').hidden = false;
  $('#lost-h').textContent = `${MODE_TITLES[v.mode]} lost`;
  $('#lost-msg').textContent = 'The comparison was lost when the gateway restarted; its results so far:';
  $('#lost-results').replaceChildren(...soFar(v).map((t) => Object.assign(document.createElement('li'), { textContent: t })));
  const ol = $('#lost-log');
  ol.replaceChildren(...[...$('#runlog').children].map((li) => li.cloneNode(true)));
  ol.hidden = !ol.children.length;
  $('#restart').hidden = !lostSetup;
  $('#lost-hint').textContent = lostSetup ? '' : 'This page did not start it, so it does not know a blind test’s options: set it up again.';
  $('#lost-hint').hidden = Boolean(lostSetup);
}

async function restart() {
  if (busy || !lostSetup) return;
  busy = true;
  $('#restart').disabled = true;
  const v = await post('/api/compare', lostSetup);
  busy = false;
  $('#restart').disabled = false;
  if (v) { rememberSetup(v.id, lostSetup); runlog = []; previous = null; show(v); }
}

// ---- screens ------------------------------------------------------------------------------------------------------

function show(v) {
  view = v;
  $('#lost').hidden = true;
  $('#setup').hidden = true;
  $('#session').hidden = !v.active;
  $('#results').hidden = v.active;
  if (v.active) renderSession();
  else renderResults();
}

function resultText(c) {
  if (c.abx?.answered) return `${c.abx.correct} of ${c.abx.answered}, p = ${c.abx.pValue.toFixed(3)}`;
  if (c.mode === 'abx') return 'no answers';
  const parts = [];
  if (c.preference === 'none') parts.push('No preference');
  else if (c.preference) {
    const l = c.labels.find((x) => x.label === c.preference);
    parts.push(`Preferred ${c.preference}${l?.contender ? ` (${pretty(l.contender.profile)}${l.contender.bypass ? ' bypassed' : ''})` : ''}`);
  }
  const rated = c.labels.filter((l) => l.rating);
  if (rated.length) parts.push(rated.map((l) => `${l.contender ? describe(l.contender).split(',')[0] : l.label} ${l.rating}/5`).join(', '));
  if (parts.length) return parts.join('; ');
  return c.mode === 'blind' ? 'not rated' : 'no preference given';
}

async function showSetup() {
  $('#lost').hidden = true;
  $('#session').hidden = true;
  $('#results').hidden = true;
  $('#setup').hidden = false;
  await Promise.all([loadSetupData(), prefsNow() ? null : loadPrefs()]); // the first rows come from the stars
  defaultRows();
  setMode(mode);
  const list = await get('/api/compare');
  const ended = (list?.comparisons || []).filter((c) => !c.active);
  $('#history').hidden = !ended.length;
  $('#history-list').replaceChildren(...ended.map((c) => {
    const tr = document.createElement('tr');
    const when = document.createElement('td');
    when.className = 'when';
    when.textContent = fmtWhen(c.ended || c.created);
    const what = document.createElement('td');
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'link-btn';
    const names = c.labels.filter((l) => l.contender).map((l) => describe(l.contender)).join(' vs ');
    b.textContent = `${MODE_TITLES[c.mode]}: ${names}`;
    b.addEventListener('click', () => show(c));
    what.append(b);
    const res = document.createElement('td');
    res.className = 'num';
    res.textContent = resultText(c);
    tr.append(when, what, res);
    return tr;
  }));
}

// playing describes the unit's current profile and EQ as a contender: the saved set its bands match, "off" when the
// EQ is switched off, or the profile's stored bands (eq undefined) when they match no set.
function playing() {
  if (!state || state.blind || !state.profile) return null;
  const c = { profile: state.profile };
  if (state.bypassed) c.bypass = true;
  if (state.peqOff) c.eq = 'off';
  else {
    const peq = state.peq || [];
    const set = sets.find((s) => sameBands(s.bands, peq));
    if (set) c.eq = set.name;
    else if (!peq.length) c.eq = 'off';
    c.custom = !set && peq.length > 0;
    c.bands = peq.length;
  }
  return c;
}

function renderNow() {
  const el = $('#unit-now');
  if (!state) { el.textContent = ''; return; }
  if (state.blind) { el.textContent = 'Now playing: hidden while the blind test runs'; return; }
  const c = playing();
  if (!c) { el.textContent = ''; return; }
  const eq = c.eq === 'off' ? (state.peqOff ? 'EQ off' : 'no EQ bands') : c.custom ? `custom EQ (${c.bands} bands, no saved set)` : `EQ "${setName(c.eq)}"`;
  el.textContent = `Now playing: ${pretty(c.profile)}${c.bypass ? ' (bypass)' : ''} · ${eq}${state.source ? ` · input ${sourceName(state, state.source)}` : ''}`;
}

function renderConn() {
  const online = Boolean(state?.connected);
  document.body.dataset.online = String(online);
  $('#conn-text').textContent = online ? 'Connected' : `Not connected (${state?.error || 'no reply'})`;
}

async function init() {
  setupExpect = expectPanel($('#expect'), 'h2');
  sessionExpect = expectPanel($('#session-expect'));
  resultsExpect = expectPanel($('#results-expect'));
  for (const b of $$('[data-mode]')) b.addEventListener('click', () => setMode(b.dataset.mode));
  $('#add-row').addEventListener('click', () => { addRow({ profile: state?.profile }); schedulePreview(); });
  $('#add-now').addEventListener('click', () => {
    const c = playing();
    if (!c) { notice('What is playing is hidden or not known yet.'); return; }
    addRow({ profile: c.profile, bypass: c.bypass, eq: c.custom ? undefined : c.eq });
    schedulePreview();
  });
  $('#seat-change').addEventListener('click', (e) => {
    const box = $('#seat-pick');
    box.hidden = !box.hidden;
    e.currentTarget.setAttribute('aria-expanded', String(!box.hidden));
  });
  for (const s of [$('#seat-left'), $('#seat-right')]) s.addEventListener('change', () => { renderSeatSource(); schedulePreview(); });
  $('#start').addEventListener('click', start);
  $('#base-up').addEventListener('click', () => post('/api/volume', { delta: 1 }));
  $('#base-down').addEventListener('click', () => post('/api/volume', { delta: -1 }));
  for (const b of $$('[data-answer]')) b.addEventListener('click', () => answer(b.dataset.answer));
  $('#end').addEventListener('click', end);
  $('#abandon').addEventListener('click', abandon);
  $('#again').addEventListener('click', () => { view = null; showSetup(); });
  $('#restart').addEventListener('click', restart);
  $('#lost-new').addEventListener('click', () => { view = null; showSetup(); });
  document.addEventListener('keydown', onKey);

  state = await get('/api/state');
  await loadPrefs(); // favourites order the pickers
  watchRev(state);
  sets = (await get('/api/peq/sets'))?.sets || [];
  renderConn();
  renderNow();
  const list = await get('/api/compare');
  if (list?.active) show(list.active);
  else await showSetup();

  const events = new EventSource('/api/events');
  events.addEventListener('state', (e) => {
    const was = state?.compare?.id;
    state = JSON.parse(e.data);
    watchRev(state);
    renderConn();
    renderNow();
    renderBase();
    // Another client (the CLI, another phone) moved the comparison on: follow it.
    const now = state.compare;
    if (view?.active && now && now.id === view.id && now.current !== view.current && !busy) {
      view = { ...view, current: now.current };
      renderSession();
    } else if (view?.active && was === view.id && !now && !busy) {
      // Ended or abandoned elsewhere, or lost with a gateway restart.
      send('GET', `/api/compare/${encodeURIComponent(view.id)}`, undefined, { quiet: true }).then((r) => {
        if (!r?.error) show(r);
        else if (gone(r)) lost();
        else { notice(r.error); showSetup(); }
      });
    }
  });
  events.addEventListener('error', () => { state = { ...(state || {}), connected: false, error: 'gateway unreachable' }; renderConn(); });
  document.body.dataset.ready = '';
}

init();
