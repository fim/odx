// Tune 2 · Speaker correction (board 05): designs an FIR correction from the 1 m speaker measurements
// (/api/correct/preview, the realised filter), shows it against the measurement and against a profile already on the
// unit (phase and step through plots/phasestep.js), and installs it under a new name after a review
// (/api/correct/install, then optionally POST /api/profile). Before installing, the design can be heard on the music
// the gateway streams, A/B against the installed profile (/api/audition: the unit plays its bypass and the gateway
// filters). Also: a filter WAV installed as a profile
// (/api/import/fir). "In the room, at the seat" (?mode=room) designs the in-room correction instead (engine "room":
// seat sweeps, more positions, band, target, optional excess-phase correction), auditioned and installed the same way.

import { $, $$, request, toast, setBlocked } from './ds.js';
import { displayName, eqStatus, fmtHz, minus } from './format.js';
import { pick, takeNumbers, optionText, sideOf } from './measlib.js';
import * as PS from './plots/phasestep.js';
import { loadPrefs, onPrefs, prefsNow } from './prefs.js';
import { setTuneStep } from './shell.js';

let list = []; // GET /api/measure's measurements
let takes = new Map();
let state = null; // the snapshot
let sets = []; // EQ sets, to name the EQ in the review
let correction = null; // last preview, with .request: what Install sends
let view = 'mag'; // mag | phase | step
let shownSide = 'L';
let compareTo = null; // profile name to compare with; null until the user (or the default) picks one
const meas = new Map(); // url -> a measurement's response (GET /api/measure/{id}/response)
const details = new Map(); // url -> /detail answer, or {error}
let installing = false;
let mode = new URLSearchParams(location.search).get('mode') === 'room' ? 'room' : 'speaker'; // speaker | room
let presets = []; // GET /api/roomeq/targets, for the room's target
let aud = null; // GET /api/audition; null until read, or when it could not be
let audKey = ''; // what in the snapshot bears on the audition, as last seen
let audNote = ''; // the audition's status line
let audSeen = false; // this page saw an audition running: its end is worth a line
let audBusy = false; // a start is on its way
let audTimer = null; // the keepalive while one runs

// ---- requests -------------------------------------------------------------------------------------------------

function fail(msg) { toast(msg, { key: 'corr' }); }

async function loadList() {
  const r = await request('GET', '/api/measure');
  if (r.error) { fail(`Measurements unavailable: ${r.error}`); return; }
  list = r.data.measurements || [];
  takes = takeNumbers(list);
  renderPickers();
  renderAll();
}

async function loadSets() {
  const r = await request('GET', '/api/peq/sets');
  sets = r.data?.sets || [];
}

function watchUnit() {
  const es = new EventSource('/api/events');
  es.addEventListener('state', (e) => {
    state = JSON.parse(e.data);
    renderCompareOptions();
    suggestName();
    renderBlocks();
    const key = JSON.stringify([state.audition || null, state.streamer || null, state.source, state.profile, state.bypassed, state.connected, state.blind]);
    if (key !== audKey) { audKey = key; loadAudition(); }
  });
}

const enc = encodeURIComponent;

/** A measurement's gated response at the design's window, 1/12-octave smoothed as the design reads it: {response} or {error}. */
async function measurement(id) {
  if (!id) return null;
  const gate = mode === 'room' ? 'max' : gateFor(id); // at the seat the room is what is measured
  const url = `/api/measure/${enc(id)}/response?gate=${gate}&smooth=${(1 / 12).toFixed(5)}`;
  if (!meas.has(url)) {
    const r = await request('GET', url);
    meas.set(url, r.error ? { error: r.error } : { response: r.data.freqs.map((hz, i) => ({ hz, db: r.data.db[i] })) });
  }
  return meas.get(url);
}

async function detail(url) {
  if (!details.has(url)) {
    const r = await request('GET', url);
    details.set(url, r.error ? { error: r.error } : r.data);
  }
  return details.get(url);
}

// ---- the form ---------------------------------------------------------------------------------------------------

const both = () => mode === 'speaker' && $('#corr-both').checked;
const smoothOct = () => Number($('#corr-smooth [aria-checked="true"]').dataset.oct);

/** The measurement drawn for a side: its picker's, or with one design for both, the one chosen for both. */
function sideMeasurement(s) {
  if (both()) return $('#corr-left').value;
  return s === 'L' ? $('#corr-left').value : $('#corr-right').value;
}

function fillPicker(sel, items, guess) {
  const keep = sel.value;
  const key = items.map((m) => m.id).join('\n');
  if (sel.dataset.ids !== key) {
    sel.textContent = '';
    sel.append(new Option('None', ''));
    for (const m of items) sel.append(new Option(optionText(m, takes), m.id));
    sel.dataset.ids = key;
  }
  sel.value = items.some((m) => m.id === keep) ? keep : '';
  if (!sel.value && !sel.dataset.touched && guess) sel.value = guess.id;
}

// A seat-loop run (Tune's validation loop, tagged seat-loop-…) records its takes as speaker sweeps, but they are taken
// at the seat: never a 1 m sweep to design a correction from.
const seatLoop = (m) => /^seat-loop-/.test(m.context?.tag || '');
const showAll = () => $('#corr-all').checked;

/**
 * What a side's picker offers: 1 m speaker sweeps taken to design from (validation takes and seat-loop runs left
 * out), or with "Show all measurements" every measurement of that side. keep stays listed whatever the filter.
 */
function choices(side, keep) {
  if (showAll()) return pick(list, { side, keep, noisy: true });
  if (mode === 'room') return pick(list, { subject: 'seat', side, keep, loose: true });
  return pick(list, { subject: 'speaker', purpose: 'design', side, keep, loose: true }).filter((m) => m.id === keep || !seatLoop(m));
}

/** A side's "more positions" list: the side's other seat sweeps, the chosen ones kept. */
function fillMore(sel, side, main) {
  const keep = new Set([...sel.selectedOptions].map((o) => o.value));
  const items = choices(side).filter((m) => m.id !== main);
  sel.textContent = '';
  for (const m of items) {
    const o = new Option(optionText(m, takes), m.id);
    o.selected = keep.has(m.id);
    sel.append(o);
  }
  sel.disabled = !main || !items.length;
}

function renderPickers() {
  const l = $('#corr-left'), r = $('#corr-right');
  // With one design for both, the speaker may come from either side.
  const lefts = choices(both() ? undefined : 'L', l.value || undefined);
  const rights = choices('R', r.value || undefined);
  fillPicker(l, lefts, lefts.find((m) => sideOf(m) === 'L') || lefts[0]);
  fillPicker(r, rights, rights[0]);
  const shown = new Set([...lefts, ...rights].map((m) => m.id));
  const hidden = pick(list).filter((m) => !shown.has(m.id)).length; // noisy and archived takes aside, as ever
  const others = hidden ? ` (${hidden} other${hidden === 1 ? '' : 's'} hidden` : '';
  if (mode === 'room') {
    fillMore($('#room-more-left'), 'L', l.value);
    fillMore($('#room-more-right'), 'R', r.value);
    $('#corr-pick-hint').textContent = showAll()
      ? 'Every measurement of the side is listed, the 1 m speaker sweeps included.'
      : `Only sweeps taken at the seat are listed${others ? `${others}: 1 m speaker and driver sweeps)` : ''}.`;
  } else {
    $('#corr-pick-hint').textContent = showAll()
      ? 'Every measurement of the side is listed, the seat and validation takes included.'
      : `Only 1 m speaker sweeps taken to design from are listed${others ? `${others}: seat, validation and seat-loop takes)` : ''}.`;
  }
  $('#take-new').href = mode === 'room' ? 'measure.html?job=room' : 'measure.html?subject=speaker';
  $('#right-field').hidden = both();
  $('#left-label').textContent = mode === 'room' ? 'Left, at the seat' : both() ? 'Speaker, for both sides' : 'Left speaker';
  $('#right-label').textContent = mode === 'room' ? 'Right, at the seat' : 'Right speaker';
}

function outputs() {
  const parts = $('#corr-outputs').value.split(',').map((s) => s.trim());
  if (parts.length !== 2 || parts.some((s) => !/^\d+$/.test(s))) throw new Error('Outputs wants two numbers, left and right, e.g. 2,3');
  return { left: Number(parts[0]), right: Number(parts[1]) };
}

function correctionRequest() {
  const outs = outputs();
  const left = $('#corr-left').value;
  const right = both() ? left : $('#corr-right').value;
  if (!left && !right) throw new Error('Pick a measurement for at least one speaker');
  if (mode === 'room') return roomRequest(left, right, outs);
  const params = {
    gateMs: Number($('#corr-gate').value) || 0, maxHz: Math.round(Number($('#corr-max').value) * 1000), boostDb: Number($('#corr-boost').value), cutDb: Number($('#corr-cut').value),
    smoothOctaves: 1 / smoothOct(), linearPhase: !$('#corr-phase').checked,
  };
  return { left, right, params, outputs: outs };
}

/** The room engine's request: the seat sweeps, the band, limits and target, and what is asked beyond that. */
function roomRequest(left, right, outs) {
  const room = {
    lowHz: Number($('#room-low').value), highHz: Number($('#room-high').value),
    boostDb: Number($('#corr-boost').value), cutDb: Number($('#corr-cut').value),
    target: { id: $('#room-target').value || 'default' },
  };
  const more = (sel, main) => (main ? [...$(sel).selectedOptions].map((o) => o.value).filter((id) => id !== main) : []);
  const positions = {};
  if (more('#room-more-left', left).length) positions.left = more('#room-more-left', left);
  if (more('#room-more-right', right).length) positions.right = more('#room-more-right', right);
  if (Object.keys(positions).length) room.positions = positions;
  if ($('#room-phase').checked) room.phase = { on: true };
  return { engine: 'room', left, right, outputs: outs, room };
}

/** What the room design did beyond its curves, for the side shown: positions, extension, nulls, the phase. */
function renderRoomInfo() {
  const ul = $('#room-info');
  ul.textContent = '';
  const sd = correction?.bySide?.[shownSide];
  if (mode !== 'room' || !sd || !sd.room) return;
  const add = (html) => { const li = document.createElement('li'); li.innerHTML = html; ul.append(li); };
  const n = sd.room.positions.length;
  add(`From <b>${n}</b> position${n === 1 ? '' : 's'}${sd.room.extensionHz ? `; no boost below the speaker’s bass extension, <b>${fmtHz(sd.room.extensionHz)}</b>` : ''}.`);
  const nulls = sd.room.notFilled || [];
  if (nulls.length) add(`Left alone, as nulls that move with the seat: ${nulls.map((x) => `<b>${fmtHz(x.hz)}</b> (${minus(x.db.toFixed(1))} dB)`).join(', ')}.`);
  const ph = sd.room.phase;
  if (ph) {
    const pr = ph.preRing || {};
    const fpr = ph.filterPreRing;
    const alone = fpr ? `, the filter alone ${minus(fpr.preEnergyDb.toFixed(1))} dB` : '';
    add(`Excess phase: strength <b>${ph.strength.toFixed(2)}</b>${ph.maxStrength < 1 ? ` (the most the filter can anticipate allows ${ph.maxStrength.toFixed(2)})` : ''}, ${ph.advanceMs.toFixed(2)} ms ahead of the lobe; excess group delay <b>${ph.excessBeforeMs.toFixed(2)} → ${ph.excessAfterMs.toFixed(2)} ms</b> RMS; pre-ringing at the seat ${minus(pr.preEnergyDb.toFixed(1))} dB${alone}, ${pr.pass && (!fpr || fpr.pass) ? 'within' : 'past'} the ${minus(String(pr.limitDb))} dB limit.`);
  }
}

// The window: typed, or the measurement's own (just before its first reflection), and what it lets the design
// correct: everything above 1/window.
async function renderGate() {
  const out = $('#gate-readout');
  const typed = Number($('#corr-gate').value);
  const m = list.find((x) => x.id === sideMeasurement(shownSide)) || list.find((x) => x.id === sideMeasurement('L'));
  if (typed > 0) {
    out.innerHTML = `corrects above <b>${fmtHz(1000 / typed)}</b>`;
    return;
  }
  if (!m) { out.textContent = 'auto: just before the first reflection'; return; }
  const a = m.analysis || {};
  const gate = a.gateMs || 5;
  const refl = a.reflectionMs ? `<b>${a.reflectionMs.toFixed(2)} ms</b> first reflection → ` : 'no reflection found → ';
  out.innerHTML = `auto · ${refl}corrects above <b>${fmtHz(1000 / gate)}</b>`;
}

// ---- preview ----------------------------------------------------------------------------------------------------

function invalidate() {
  renderGate();
  if (aud && aud.state === 'running') {
    audNote = 'The settings changed: what you hear is still the design you started with. Stop and listen again to hear the new one.';
    renderAudition();
  }
  if (!correction) return;
  correction = null;
  $('#corr-status').textContent = 'Settings changed. Preview again before installing.';
  $('#corr-confirm').hidden = true;
  renderAll();
}

async function preview() {
  let body;
  try { body = correctionRequest(); } catch (e) { fail(e.message); return; }
  $('#corr-status').textContent = 'Designing…';
  $('#corr-preview').disabled = true;
  const r = await request('POST', '/api/correct/preview', body);
  $('#corr-preview').disabled = false;
  if (r.error) {
    $('#corr-status').textContent = '';
    fail(r.error);
    renderBlocks();
    return;
  }
  correction = r.data;
  correction.request = body; // what Install sends: the design on the screen, not whatever the form says later
  // The answer lists the left side first when there is one.
  const sides = correction.sides || [];
  correction.bySide = { L: body.left ? sides[0] : null, R: body.right ? sides[body.left ? 1 : 0] : null };
  if (!correction.bySide[shownSide]) shownSide = correction.bySide.L ? 'L' : 'R';
  const lows = sides.map((sd) => fmtHz(sd.lowHz)).join(' / ');
  $('#corr-status').textContent = body.engine === 'room'
    ? `Corrects ${fmtHz(body.room.lowHz)}–${fmtHz(body.room.highHz)} at the seat. ${(sides[0].notes || [])[0] || ''} Grey is the seat as measured, dotted the target, the coloured line with the filter.`
    : `Corrects from ${lows} up. Grey is the speaker as measured, the coloured line with the filter.`;
  setView('mag');
}

// ---- plots ------------------------------------------------------------------------------------------------------

const svgNS = 'http://www.w3.org/2000/svg';
const sv = (name, attrs = {}, text) => {
  const e = document.createElementNS(svgNS, name);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  if (text !== undefined) e.textContent = text;
  return e;
};
const PAD = { l: 44, r: 14, t: 14, b: 26 };
const GRID_F = [20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 20000];
const fLabel = (f) => (f >= 1000 ? `${f / 1000}k` : String(f));
const median = (xs) => { if (!xs.length) return 0; const s = [...xs].sort((a, b) => a - b); return s[Math.floor(s.length / 2)]; };
/** The level a curve is drawn relative to: its median over 500 Hz–2 kHz, so shapes compare, not gains. */
const midLevel = (pts) => median(pts.filter((p) => p.hz >= 500 && p.hz <= 2000).map((p) => p.db));

function legendItem(cls, text, dash = false) {
  const li = document.createElement('li');
  li.className = cls;
  const i = document.createElement('i');
  if (dash) i.className = dash === true ? 'dashed' : dash;
  li.append(i, text);
  return li;
}

async function drawMag() {
  const svg = $('#plot');
  const r = svg.getBoundingClientRect();
  const W = Math.max(200, Math.round(r.width)), H = Math.max(120, Math.round(r.height));
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
  const id = sideMeasurement(shownSide);
  const c = shownSide === 'L' ? 'l' : 'r';
  const sd = correction?.bySide?.[shownSide];
  const m = sd ? null : await measurement(id);
  const room = mode === 'room';
  const cmp = !room && compareTo && id ? await detail(`/api/measure/${enc(id)}/detail?${PS.detailQuery({ gate: gateFor(id), profile: compareTo })}`) : null;
  // A later call may have drawn meanwhile; draw what is current now.
  if (id !== sideMeasurement(shownSide) || view !== 'mag') return;
  svg.textContent = '';
  const legend = $('#legend');
  legend.textContent = '';
  const measured = sd ? sd.measured : m && !m.error ? m.response : null;
  if (!measured) {
    $('#plot-empty').hidden = false;
    $('#plot-empty').textContent = id ? `This measurement cannot be shown: ${(m && m.error) || 'no response'}` :`Pick a ${shownSide === 'L' ? 'left' : 'right'} speaker measurement to design from.`;
    svg.dataset.traces = '0';
    return;
  }
  $('#plot-empty').hidden = true;
  const span = 15;
  const fx = (hz) => PAD.l + (Math.log10(hz / 20) / 3) * (W - PAD.l - PAD.r);
  const fy = (db) => Math.max(PAD.t, Math.min(H - PAD.b, PAD.t + (1 - (db + span) / (2 * span)) * (H - PAD.t - PAD.b)));
  const g = sv('g', { class: 'grid' });
  for (const f of GRID_F) {
    g.append(sv('line', { x1: fx(f), x2: fx(f), y1: PAD.t, y2: H - PAD.b }));
    if (W > 420 || [20, 100, 1000, 10000].includes(f)) g.append(sv('text', { x: fx(f), y: H - 8, 'text-anchor': 'middle' }, fLabel(f)));
  }
  for (let d = -span; d <= span; d += 5) {
    g.append(sv('line', { x1: PAD.l, x2: W - PAD.r, y1: fy(d), y2: fy(d) }));
    g.append(sv('text', { x: PAD.l - 6, y: fy(d) + 4, 'text-anchor': 'end' }, d === 0 ? '0 dB' : minus(String(d))));
  }
  svg.append(g);
  svg.append(sv('line', { class: 'zero', x1: PAD.l, x2: W - PAD.r, y1: fy(0), y2: fy(0) }));
  // The room design's curves are already relative to its reference band (0 dB): drawn as they are, with the target.
  const ref = sd && sd.room ? 0 : midLevel(measured);
  const poly = (pts, cls, off = ref) => svg.append(sv('polyline', {
    class: `trace ${cls}`,
    points: pts.filter((p) => p.hz >= 20 && p.hz <= 20000).map((p) => `${fx(p.hz).toFixed(1)},${fy(p.db - off).toFixed(1)}`).join(' '),
  }));
  let traces = 0;
  if (sd) {
    const lo = Math.max(20, Math.min(20000, sd.lowHz));
    const hi = sd.room ? Math.max(lo, Math.min(20000, sd.room.highHz)) : 20000;
    const lx = fx(lo), hx = sd.room ? fx(hi) : W - PAD.r;
    svg.append(sv('rect', { class: `band ${c}`, x: lx, y: PAD.t, width: hx - lx, height: H - PAD.t - PAD.b }));
    svg.append(sv('line', { class: `low ${c}`, x1: lx, x2: lx, y1: PAD.t, y2: H - PAD.b }));
    if (sd.room) svg.append(sv('line', { class: `low ${c}`, x1: hx, x2: hx, y1: PAD.t, y2: H - PAD.b }));
    svg.append(sv('text', { class: `low-label ${c}`, x: lx + 6, y: PAD.t + 12 }, sd.room ? `corrected ${fmtHz(lo)}–${fmtHz(hi)}` : `corrected above ${fmtHz(sd.lowHz)}`));
  }
  if (sd) { // the design's target: the room design's own curve, else its level, flat over the band it corrects
    const maxHz = correction.request?.params?.maxHz || 20000;
    const target = sd.target || sd.measured.filter((p) => p.hz >= sd.lowHz && p.hz <= maxHz).map((p) => ({ hz: p.hz, db: 0 }));
    if (target.length) { poly(target, 'target'); traces++; legend.append(legendItem('target', 'Target', 'dotted')); }
  }
  poly(measured, 'measured'); traces++;
  legend.append(legendItem('measured', room ? 'Measured at the seat' : 'Measured'));
  if (sd) { poly(sd.corrected, c); traces++; legend.append(legendItem(c, 'Predicted with the new filter')); }
  if (cmp && !cmp.error) {
    const pts = cmp.freqs.map((hz, i) => ({ hz, db: cmp.magDb[i] }));
    poly(pts, `compare ${c}`, midLevel(pts)); traces++;
    legend.append(legendItem(c, `With ${displayName(compareTo)} (installed)`, true));
  }
  svg.dataset.traces = String(traces);
  svg.dataset.side = shownSide;
  renderCompareNote(cmp);
  renderRoomInfo();
}

function renderCompareNote(cmp) {
  const note = $('#compare-note');
  if (!compareTo) { note.textContent = 'Pick a profile to see the measurement through its filter next to the new design.'; return; }
  if (cmp && cmp.error) { note.textContent = `With ${displayName(compareTo)}: ${cmp.error}`; return; }
  note.textContent = view === 'mag'
    ? `Dashed: the measurement through ${displayName(compareTo)}’s filter, as installed. Each curve is drawn about its own 500 Hz–2 kHz level.`
    : `Thin: the measurement as it is; bold: through ${displayName(compareTo)}’s filter. The new design shows here once installed.`;
}

/** The window for a detail view: the design's, else the measurement's own. */
function gateFor(id) {
  const typed = Number($('#corr-gate').value);
  if (typed > 0) return typed;
  const m = list.find((x) => x.id === id);
  return (m && m.analysis && m.analysis.gateMs) || 5;
}

let cv, ctx2d;
async function drawDetail() {
  const id = sideMeasurement(shownSide);
  const legend = $('#legend');
  if (!id) {
    legend.textContent = '';
    $('#plot-empty').hidden = false;
    $('#plot-empty').textContent = `Pick a ${shownSide === 'L' ? 'left' : 'right'} speaker measurement first.`;
    ctx2d?.clearRect(0, 0, cv.width, cv.height);
    return;
  }
  const gate = gateFor(id);
  const beforeUrl = `/api/measure/${enc(id)}/detail?${PS.detailQuery({ gate })}`;
  const afterUrl = compareTo ? `/api/measure/${enc(id)}/detail?${PS.detailQuery({ gate, profile: compareTo })}` : null;
  const [before, after] = await Promise.all([detail(beforeUrl), afterUrl ? detail(afterUrl) : null]);
  if (id !== sideMeasurement(shownSide) || view === 'mag') return;
  if (before.error) {
    $('#plot-empty').hidden = false;
    $('#plot-empty').textContent = `Phase and step are not available: ${before.error}`;
    return;
  }
  $('#plot-empty').hidden = true;
  const r = cv.getBoundingClientRect();
  const dpr = window.devicePixelRatio || 1;
  const W = Math.max(200, Math.round(r.width)), H = Math.max(120, Math.round(r.height));
  cv.width = Math.round(W * dpr); cv.height = Math.round(H * dpr);
  ctx2d = cv.getContext('2d');
  ctx2d.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx2d.clearRect(0, 0, W, H);
  const cs = getComputedStyle(document.documentElement);
  const v = (n, fb) => cs.getPropertyValue(n).trim() || fb;
  const colour = shownSide === 'L' ? v('--left', '#F5A524') : v('--right', '#6CB4FF');
  const good = after && !after.error ? after : null;
  const model = { kind: view, before, after: good, labels: { before: 'Measured', after: `With ${displayName(compareTo)}` } };
  const drawn = PS.draw(ctx2d, W, H, { grid: v('--line', '#2A2F37'), text: v('--text-3', '#868D98'), ref: v('--text-3', '#868D98'), accent: v('--accent', '#F5A524') }, model, colour);
  Object.assign(cv.dataset, { kind: view, traces: String(drawn.traces), side: shownSide, query: afterUrl || beforeUrl });
  legend.textContent = '';
  for (const e of PS.legend(model, colour)) {
    const li = document.createElement('li');
    const i = document.createElement('i');
    i.style.borderTopColor = e.color === 'ideal' ? v('--text-3', '#868D98') : e.color;
    i.style.borderTopWidth = `${Math.max(1, e.width)}px`;
    if (e.dash) i.className = 'dashed';
    li.append(i, e.label);
    legend.append(li);
  }
  renderCompareNote(after);
}

let drawing = Promise.resolve();
function draw() {
  const mag = view === 'mag';
  $('#plot').toggleAttribute('hidden', !mag); // an <svg> has no .hidden property, so set the attribute
  cv.hidden = mag;
  drawing = drawing.then(() => (mag ? drawMag() : drawDetail())).catch((e) => fail(e.message));
  return drawing;
}

function setView(v) {
  view = v;
  for (const b of $$('#view-seg button')) b.setAttribute('aria-pressed', String(b.dataset.view === v));
  renderAll();
}

function setSide(s) {
  shownSide = s;
  for (const b of $$('#side-seg button')) b.setAttribute('aria-pressed', String(b.dataset.side === s));
  renderAll();
}

function renderAll() {
  renderGate();
  renderBlocks();
  renderAudition();
  draw();
}

// ---- comparing with an installed profile ------------------------------------------------------------------------

function renderCompareOptions() {
  const sel = $('#corr-compare');
  const opts = PS.suggestedProfiles(state && !state.blind ? state.profiles : [], state && state.profile, prefsNow()?.favourites?.profile);
  const key = JSON.stringify(opts);
  if (sel.dataset.key === key) return;
  sel.dataset.key = key;
  sel.textContent = '';
  sel.append(new Option('None', ''));
  for (const o of opts) sel.append(new Option(`${displayName(o.name)}${o.note ? ` (${o.note})` : ''}`, o.name));
  // Default: what the unit plays now, unless it is a factory profile (nothing to compare with).
  if (compareTo === null && opts.length) {
    const active = state.profiles.find((p) => p.name === state.profile);
    compareTo = active && !active.builtIn ? active.name : '';
  }
  if (compareTo && !opts.some((o) => o.name === compareTo)) compareTo = '';
  sel.value = compareTo || '';
  draw();
}

// ---- install ----------------------------------------------------------------------------------------------------

const profileNames = () => (state && state.profiles ? state.profiles.map((p) => p.name) : []);
const taken = (name) => profileNames().find((n) => n.toLowerCase() === name.toLowerCase() || displayName(n).toLowerCase() === displayName(name).toLowerCase());

/**
 * A name for the new profile, never one taken: in the room room_correction_N; for the speaker the active profile's
 * next version (maple_v3_micstand → maple_v4_micstand).
 */
function suggestName() {
  const inp = $('#corr-name');
  if (inp.dataset.touched || !state || !state.profiles?.length) return;
  if (mode === 'room') {
    for (let n = 1; n < 100; n++) if (!taken(`room_correction_${n}`)) { inp.value = `room_correction_${n}`; return; }
    inp.value = '';
    return;
  }
  const active = state.blind ? '' : state.profile || '';
  const builtIn = state.profiles.find((p) => p.name === active)?.builtIn;
  let base = !active || builtIn ? 'speaker_correction' : active;
  const ver = /^(.*?v)(\d+)(.*)$/i.exec(base);
  const candidates = [];
  if (ver) for (let n = Number(ver[2]) + 1; n < Number(ver[2]) + 50; n++) candidates.push(`${ver[1]}${n}${ver[3]}`);
  else {
    base = base.replace(/_\d+$/, '');
    for (let n = 2; n < 50; n++) candidates.push(`${base}_${n}`);
  }
  inp.value = candidates.find((c) => !taken(c)) || '';
}

function renderBlocks() {
  // Preview: needs a measurement and a usable engine.
  const anyMeas = $('#corr-left').value || (!both() && $('#corr-right').value);
  setBlocked($('#corr-preview'), $('#corr-preview-why'), anyMeas ? null : 'Pick a speaker measurement to design from.', anyMeas ? null : { label: 'Measure a speaker', onClick: () => { location.href = 'measure.html?subject=speaker'; } });
  // Review: needs a preview, a free name and no blind test.
  const name = $('#corr-name').value.trim();
  let why = null, fix = null;
  if (state && state.blind) { why = 'A blind test is in progress: installing would give it away.'; fix = { label: 'Open the test', onClick: () => { location.href = 'compare.html'; } }; }
  else if (!correction) { why = 'Preview the design first: installing sends what the preview shows.'; fix = anyMeas ? { label: 'Preview', onClick: preview } : null; }
  else if (!name) why = 'Name the new profile.';
  else if (taken(name)) why = `The unit already has a profile called “${displayName(taken(name))}”. Pick another name; installing never replaces a profile.`;
  else if (installing) why = 'Installing…';
  else if (auditionRunning()) why = 'An audition is running: stop listening first (the unit plays its bypass meanwhile).';
  setBlocked($('#corr-review'), $('#corr-review-why'), why, fix);
  $('#imp-fir-go').disabled = firBusy || auditionRunning();
  if (why) $('#corr-confirm').hidden = true;
}

function review() {
  const name = $('#corr-name').value.trim();
  const n = profileNames().length;
  const eq = eqStatus(state, sets);
  const active = state && state.profile;
  const ul = $('#confirm-list');
  ul.textContent = '';
  const add = (kind, html) => {
    const li = document.createElement('li');
    li.dataset.kind = kind;
    li.innerHTML = `<span>${html}</span>`;
    ul.append(li);
  };
  const esc = (s) => String(s).replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);
  const req = correction.request;
  const sideTxt = req.left && req.right && req.left === req.right ? 'one design on both sides' : req.left && req.right ? 'a design per side' : req.left ? 'the left side only' : 'the right side only';
  const what = req.engine === 'room' ? 'an in-room correction, ' : '';
  add('added', `Add profile <b>${esc(displayName(name))}</b> to the unit (${n} profile${n === 1 ? '' : 's'} → ${n + 1}): ${what}${sideTxt}, on outputs ${req.outputs.left} and ${req.outputs.right}, the others silent.`);
  if (req.engine === 'room') {
    for (const note of new Set((correction.sides || []).flatMap((sd) => sd.notes || []))) add('note', esc(note));
  }
  add('changed', `With “Install and switch”, make it active. <b>${esc(displayName(active))}</b> stays installed for one-tap undo.`);
  const eqTxt = eq.kind === 'set' ? `Room EQ <b>${esc(eq.name)}</b>` : eq.kind === 'custom' ? `The room EQ (${eq.bands} band${eq.bands === 1 ? '' : 's'})` : null;
  add('note', eqTxt
    ? `${eqTxt} stays with ${esc(displayName(active))}: the unit keeps EQ per profile and a new one starts with none. Send it again from Room EQ to use it with the new profile.`
    : 'No room EQ is in use; the new profile starts without one.');
  $('#corr-confirm').hidden = false;
  $('#corr-install-switch').focus();
}

async function install(andSwitch) {
  const name = $('#corr-name').value.trim();
  const body = { ...correction.request, name };
  installing = true;
  renderBlocks();
  for (const b of $$('#corr-confirm button')) b.disabled = true;
  $('#install-status').textContent = 'Installing on the unit…';
  const r = await request('POST', '/api/correct/install', body);
  for (const b of $$('#corr-confirm button')) b.disabled = false;
  installing = false;
  if (r.error) {
    $('#install-status').textContent = '';
    fail(`Not installed: ${r.error}`);
    renderBlocks();
    return;
  }
  $('#corr-confirm').hidden = true;
  if (!andSwitch) {
    $('#install-status').textContent = `Installed as “${displayName(name)}”. Switch to it on Listen when you want to hear it.`;
  } else {
    $('#install-status').textContent = `Installed as “${displayName(name)}”. Switching to it…`;
    const s = await request('POST', '/api/profile', { name, bypass: false });
    $('#install-status').textContent = s.error
      ? `Installed as “${displayName(name)}”, but the switch failed: ${s.error}`
      : `Installed as “${displayName(name)}” and playing it now. Undo goes back to the profile before.`;
  }
  $('#corr-name').dataset.touched = '';
  renderBlocks();
}

// ---- listen before installing (the filter audition) ------------------------------------------------------------

let audSeq = 0; // numbers the reads of the audition: only the newest answer is taken
async function loadAudition() {
  const seq = ++audSeq;
  const r = await request('GET', '/api/audition');
  if (seq !== audSeq) return; // a newer read (or a write's answer) came since this one set out
  aud = r.error ? null : r.data;
  renderAudition();
}

/** Takes the audition state a write answered with: newer than any read still on its way. */
function takeAudition(data) {
  audSeq++;
  aud = data;
}

const auditionRunning = () => Boolean(aud && aud.state && aud.state !== 'off') || audBusy;
let firBusy = false;

const fmtDb = (db) => `${db < 0 ? '−' : db > 0 ? '+' : ''}${Math.abs(db).toFixed(1)} dB`;

/** What the level line says: the shared attenuation and why, and where the room EQ runs. */
function levelText(a) {
  const parts = [];
  if (a.gainDb !== undefined && a.gainDb < 0) {
    const boost = Math.max(a.peaks?.installedDb ?? 0, a.peaks?.candidateDb ?? 0);
    parts.push(`Both play ${Math.abs(a.gainDb).toFixed(1)} dB down, so the larger boost (${fmtDb(boost)}) cannot clip; A and B stay level with each other.`);
  } else {
    parts.push('Neither filter boosts, so both play at their own level; nothing is raised to match.');
  }
  const bands = `${a.eqBands} band${a.eqBands === 1 ? '' : 's'}`;
  if (a.eq === 'gateway') parts.push(`The profile's room EQ (${bands}) runs in the gateway for both.`);
  else if (a.eq === 'unit') parts.push(`The profile's room EQ (${bands}) stays on the unit for both.`);
  return parts.join(' ');
}

/** Why the audition cannot start now, with a fix where there is one; null when it can. */
function auditionBlock() {
  if (state && state.blind) return { why: 'A blind test is in progress.', fix: { label: 'Open the test', onClick: () => { location.href = 'compare.html'; } } };
  if (audBusy) return { why: 'Starting: the unit switches to its bypass…' };
  if (!correction) {
    const anyMeas = $('#corr-left').value || (!both() && $('#corr-right').value);
    return { why: 'Preview the design first: the audition plays what the preview shows.', fix: anyMeas ? { label: 'Preview', onClick: preview } : null };
  }
  const req = correction.request;
  if (!req.left || !req.right) {
    return { why: req.engine === 'room'
      ? 'The audition needs a design for both sides (installing one side leaves the other output silent): pick a seat sweep for each.'
      : 'The audition needs a design for both sides (installing one side leaves the other output silent): pick both, or “One design for both sides”.' };
  }
  if (!aud) return { why: 'The gateway did not say whether it can audition now.' };
  if (aud.ready && !aud.ready.ok) {
    const why = aud.ready.why || 'the gateway cannot audition now';
    const fix = /nothing is playing|no output|not on/i.test(why) ? { label: 'Open Play', onClick: () => { location.href = 'play.html'; } } : null;
    return { why: why.charAt(0).toUpperCase() + why.slice(1) + (why.endsWith('.') ? '' : '.'), fix };
  }
  return null;
}

function renderAudition() {
  const running = Boolean(aud && aud.state && aud.state !== 'off');
  $('#aud-idle').hidden = running;
  $('#aud-live').hidden = !running;
  $('#aud-badge').hidden = !running;
  if (running) {
    if (!audSeen && !audBusy) audNote = '';
    audSeen = true;
    $('#aud-profile').textContent = displayName(aud.profile) || '–';
    for (const b of $$('#aud-live [data-play]')) b.setAttribute('aria-pressed', String(b.dataset.play === aud.playing));
    $('#aud-level').textContent = levelText(aud);
    if (aud.state === 'ending') audNote = 'Ending: fading back to the music as it is, then turning the bypass off…';
    keepAuditionAlive(aud.leaseMs);
  } else {
    keepAuditionAlive(0);
    const b = auditionBlock();
    setBlocked($('#aud-start'), $('#aud-start-why'), b ? b.why : null, b ? b.fix : null);
    const last = aud && aud.last;
    if (audSeen && last) {
      audNote = `Ended: ${last.reason}.${last.restored ? ' The unit plays the installed profile again.' : ` ${last.error || ''}`}`;
    } else if (aud && aud.pending) {
      audNote = `“${displayName(aud.pending)}” is still in its bypass from an earlier audition; the gateway puts it back when it can.`;
    }
  }
  $('#aud-status').textContent = audNote;
  renderBlocks(); // installing waits while an audition runs
}

let audLease = 0;
function keepAuditionAlive(leaseMs) {
  if (leaseMs === audLease) return;
  audLease = leaseMs;
  if (audTimer) { clearInterval(audTimer); audTimer = null; }
  if (!leaseMs) return;
  const every = Math.max(1000, Math.min(30000, leaseMs / 4));
  audTimer = setInterval(async () => {
    if (document.visibilityState === 'hidden') return; // a page nobody looks at lets it lapse
    const r = await request('POST', '/api/audition/keepalive', {});
    if (r.error) loadAudition();
  }, every);
}

async function startAudition() {
  if (auditionBlock()) return;
  audBusy = true;
  audNote = 'Switching the unit to its bypass; the gateway takes over the filtering…';
  renderAudition();
  const r = await request('POST', '/api/audition', correction.request);
  audBusy = false;
  if (r.error) {
    audNote = '';
    fail(`Cannot listen to it: ${r.error}`);
    await loadAudition();
    return;
  }
  takeAudition(r.data);
  audSeen = true;
  audNote = 'Playing A, the installed filter, through the gateway.';
  renderAudition();
}

async function playAudition(play) {
  if (!aud || aud.state !== 'running' || aud.playing === play) return;
  aud.playing = play; // at once: the switch is the gateway's, and it answers in a moment
  audNote = play === 'candidate' ? 'Playing B, the new filter.' : 'Playing A, the installed filter.';
  renderAudition();
  const r = await request('POST', '/api/audition/select', { play });
  if (r.error) { fail(`The switch failed: ${r.error}`); await loadAudition(); return; }
  takeAudition(r.data);
  renderAudition();
}

async function stopAudition() {
  $('#aud-stop').disabled = true;
  audNote = 'Fading back and turning the bypass off…';
  renderAudition();
  const r = await request('POST', '/api/audition/stop', {});
  $('#aud-stop').disabled = false;
  if (r.error) fail(`Stopping failed: ${r.error}`);
  await loadAudition();
}

function auditionKeys(e) {
  if (!aud || aud.state !== 'running' || e.metaKey || e.ctrlKey || e.altKey) return;
  const t = e.target;
  if (t && (t.isContentEditable || /^(INPUT|SELECT|TEXTAREA)$/.test(t.tagName))) return;
  const k = e.key.toLowerCase();
  if (k === 'a') playAudition('installed');
  else if (k === 'b') playAudition('candidate');
  else if (k === ' ' && !(t && t.tagName === 'BUTTON')) {
    e.preventDefault();
    playAudition(aud.playing === 'candidate' ? 'installed' : 'candidate');
  }
}

// ---- the speaker at 1 m, or the room at the seat ----------------------------------------------------------------

const SUBS = {
  speaker: ['Speaker correction', 'Flattens each speaker above the frequency its 1 m measurement can resolve, and fixes phase. Room bass is left to Room EQ.'],
  room: ['Room correction', 'Corrects the seat’s response towards a target, through a window that is long in the bass and short in the treble, on top of the speaker correction it was measured through. Nulls are never filled.'],
};

/** The page's head for the mode: title, line, the Tune step it belongs to, and its Back and Next. */
function renderHead() {
  document.body.dataset.mode = mode;
  for (const b of $$('#corr-mode button')) b.setAttribute('aria-pressed', String(b.dataset.mode === mode));
  $('#main h1').textContent = SUBS[mode][0];
  $('#page-sub').textContent = SUBS[mode][1];
  const room = mode === 'room';
  $('#back').href = room ? 'measure.html?job=room' : 'measure.html?subject=speaker';
  $('#next').href = room ? 'validate.html' : 'measure.html?job=room';
  $('#next').textContent = room ? 'Next: Validate →' : 'Next: Room →';
  setTuneStep(room ? 2 : 1);
}

function setMode(m) {
  mode = m;
  renderHead();
  suggestName(); // a name the user typed stays
  // Each mode lists its own sweeps: pick afresh.
  for (const sel of ['#corr-left', '#corr-right']) { $(sel).dataset.touched = ''; $(sel).value = ''; }
  const u = new URL(location.href);
  if (m === 'room') u.searchParams.set('mode', 'room'); else u.searchParams.delete('mode');
  history.replaceState(null, '', u);
  renderPickers();
  view = 'mag';
  for (const b of $$('#view-seg button')) b.setAttribute('aria-pressed', String(b.dataset.view === 'mag'));
  invalidate();
  renderAll();
}

async function loadTargets() {
  const r = await request('GET', '/api/roomeq/targets');
  presets = r.data?.presets || [];
  const sel = $('#room-target');
  const keep = sel.value || 'default';
  sel.textContent = '';
  for (const p of presets) sel.append(new Option(p.name, p.id));
  sel.value = presets.some((p) => p.id === keep) ? keep : presets[0]?.id || '';
}

// ---- a filter from a WAV ----------------------------------------------------------------------------------------

function fileAsBase64(input) {
  const f = input.files && input.files[0];
  if (!f) return Promise.reject(new Error('Choose a WAV file first'));
  return new Promise((resolve, reject) => {
    const r = new FileReader();
    r.onload = () => resolve(String(r.result).split(',')[1]);
    r.onerror = () => reject(new Error('Could not read the file'));
    r.readAsDataURL(f);
  });
}

async function importFilter(ev) {
  ev.preventDefault();
  const name = $('#imp-fir-name').value.trim();
  const st = $('#fir-status');
  if (!name) { st.textContent = 'Give the profile a name.'; $('#imp-fir-name').focus(); return; }
  if (taken(name)) { st.textContent = `The unit already has a profile called “${displayName(taken(name))}”.`; return; }
  const parts = $('#imp-fir-outputs').value.split(',').map((s) => s.trim());
  if (parts.length !== 2 || parts.some((s) => !/^\d+$/.test(s))) { st.textContent = 'Outputs wants two numbers, e.g. 2,3.'; return; }
  let wav;
  try { wav = await fileAsBase64($('#imp-fir-file')); } catch (e) { st.textContent = `${e.message}.`; return; }
  firBusy = true;
  renderBlocks();
  st.textContent = 'Installing the file on the unit…';
  const r = await request('POST', '/api/import/fir', { name, wav, outputs: { left: Number(parts[0]), right: Number(parts[1]) } });
  firBusy = false;
  renderBlocks();
  if (r.error) { st.textContent = ''; fail(`Not installed: ${r.error}`); return; }
  st.textContent = `Installed as “${displayName(name)}”. Switch to it on Listen.`;
  $('#imp-fir-file').value = '';
}

// ---- wiring -----------------------------------------------------------------------------------------------------

function wire() {
  cv = $('#detail');
  for (const sel of ['#corr-left', '#corr-right']) {
    $(sel).addEventListener('change', () => { $(sel).dataset.touched = '1'; invalidate(); renderAll(); });
  }
  $('#corr-both').addEventListener('change', () => { renderPickers(); invalidate(); renderAll(); });
  $('#corr-all').addEventListener('change', () => renderPickers());
  for (const b of $$('#corr-mode button')) b.addEventListener('click', () => { if (b.dataset.mode !== mode) setMode(b.dataset.mode); });
  renderHead();
  for (const id of ['#room-more-left', '#room-more-right', '#room-low', '#room-high', '#room-target', '#room-phase']) $(id).addEventListener('change', invalidate);
  for (const id of ['#corr-gate', '#corr-boost', '#corr-cut', '#corr-max', '#corr-outputs', '#corr-phase']) {
    $(id).addEventListener('change', invalidate);
    $(id).addEventListener('input', () => { if (id === '#corr-gate') renderGate(); });
  }
  for (const b of $$('#corr-smooth button')) {
    b.addEventListener('click', () => {
      for (const o of $$('#corr-smooth button')) o.setAttribute('aria-checked', String(o === b));
      invalidate();
    });
  }
  $('#corr-preview').addEventListener('click', preview);
  $('#corr-form').addEventListener('submit', (e) => { e.preventDefault(); preview(); });
  for (const b of $$('#view-seg button')) b.addEventListener('click', () => setView(b.dataset.view));
  for (const b of $$('#side-seg button')) b.addEventListener('click', () => setSide(b.dataset.side));
  $('#corr-compare').addEventListener('change', () => { compareTo = $('#corr-compare').value; draw(); });
  $('#corr-name').addEventListener('input', () => { $('#corr-name').dataset.touched = '1'; renderBlocks(); });
  $('#corr-review').addEventListener('click', review);
  $('#corr-cancel').addEventListener('click', () => { $('#corr-confirm').hidden = true; $('#corr-review').focus(); });
  $('#corr-install-switch').addEventListener('click', () => install(true));
  $('#corr-install-only').addEventListener('click', () => install(false));
  $('#imp-fir').addEventListener('submit', importFilter);
  $('#aud-start').addEventListener('click', startAudition);
  $('#aud-stop').addEventListener('click', stopAudition);
  for (const b of $$('#aud-live [data-play]')) b.addEventListener('click', () => playAudition(b.dataset.play));
  addEventListener('keydown', auditionKeys);
  let lastW = 0;
  new ResizeObserver(() => {
    const w = Math.round($('.corr-plot').getBoundingClientRect().width);
    if (w !== lastW) { lastW = w; draw(); }
  }).observe($('.corr-plot'));
  watchUnit();
  Promise.all([loadList(), loadSets(), loadTargets(), loadAudition()]).then(() => { document.body.dataset.ready = '1'; });
}

wire();

onPrefs(renderCompareOptions); // the starred profiles are listed before the rest
loadPrefs();
