// Tune 3 · Room EQ (board 06): the unit's parametric bands drawn over the response at the seat, from one sweep per
// side or a group of positions averaged with their spread, in the manner of REW's EQ window. The EQ, the prediction
// (measurement + EQ) and the target are computed here with eqmath.js, the same formulas as internal/analysis and
// internal/roomeq. Auto-fit asks /api/roomeq/preview for cuts; they show as dashed handles until used or discarded.
// Nothing reaches the unit except by "Send to unit…", after a review of what changes; the shell offers Undo after.
import { $, request, toast, confirmDialog, setBlocked } from './ds.js';
import { bandDiff, displayName, fmtDb, fmtWhen, plural, setLabel } from './format.js';
import { pick, subjectOf, sideOf, isNoisy, takeNumbers, labelOf, latestDesignGroup } from './measlib.js';
import { loadPrefs, onPrefs, watchRev, favFirst, starred, notesPanel } from './prefs.js';
import { peakingDB, eqCurve, bandsFor, simulable, target, TARGET_DEFAULTS, validateBands, exportText, maxBoost, logGrid } from './eqmath.js';

const minus = (s) => String(s).replace(/-/g, '−');
const enc = encodeURIComponent;
const fmtHz = (f) => (f >= 1000 ? `${+(f / 1000).toFixed(f >= 10000 ? 1 : 2)} kHz` : `${f >= 100 ? Math.round(f) : +f.toFixed(1)} Hz`);
const signed = (v, d = 1) => (Math.abs(v) < 0.5 * 10 ** -d ? (0).toFixed(d) : `${v > 0 ? '+' : ''}${minus(v.toFixed(d))}`);
const SIDE_NAME = { L: 'Left', R: 'Right' };
const PROBE_HZ = [40, 120, 1000];
const Y_LO = -30, Y_HI = 24; // the graph's dB range; the unit allows ±24 dB per band
const F_LO = 20, F_HI = 20000;
const GRID = logGrid(F_LO, F_HI, 600); // 60 points per octave: a Q 30 band still has a shape

let unit = null; // last /api/state snapshot
let list = []; // stored measurements, newest first
let takes = new Map();
let groups = []; // stored measurement groups
let sets = []; // saved EQ sets, {name, bands}
let limits = null; // GET /api/peq/limits
let bands = []; // {id, Fc, dB, Q, channel, on}
let start = []; // the bands as loaded or last saved or sent (wire form): what the change summary compares with
let proposal = null; // {mode, sides: [{channel, bands, skipped}]} from auto-fit, not yet used
let nextId = 1;
let selId = null;
let view = 'L'; // 'L', 'R' or 'B' (both)
let mode = 'single'; // 'single': one sweep per side; 'group': a group's positions averaged
let groupName = '';
let groupView = null; // last GET /api/measure-groups/{name}/average
const meas = { L: null, R: null }; // measurement ids
const resp = { L: null, R: null }; // {fs, freqs, rel, lo?, hi?, gateMs}
let token = 0;
let smoothN = 6;
let gate = null; // ms, or null for each measurement's own
const tgt = { ...TARGET_DEFAULTS }; // the parametric target's fields as typed, and the range top
let presets = []; // GET /api/roomeq/targets
let curveId = 'default'; // a preset's id, or 'house' for the imported curve
let house = null; // {name, points}: a house curve read by the gateway's parser
let origin = 'no bands'; // where the bands came from, for the subtitle
let setName = ''; // the saved set the bands came from or were saved as
let hover = null;
let handleList = []; // the handles as last drawn: {n, id, x, y, r, proposed?} in CSS pixels
let setNotes = null;

const say = (msg, timeout = 6000) => toast(msg, { key: 'req', timeout });

// ---- gateway ----------------------------------------------------------------------------------------------------

async function api(path, method = 'GET', body) {
  const r = await request(method, path, body);
  if (r.error) throw new Error(r.error);
  return r.data;
}

let resolveFirstState;
const firstState = new Promise((r) => (resolveFirstState = r));
function watchUnit() {
  const es = new EventSource('/api/events');
  es.addEventListener('state', (e) => {
    unit = JSON.parse(e.data);
    watchRev(unit);
    renderSources();
    renderChecks();
    resolveFirstState();
  });
}

// ---- the target -------------------------------------------------------------------------------------------------

const preset = (id) => presets.find((p) => p.id === id);

// targetParams is what eqmath's target draws, as roomeq.Target reads the same choice: the parametric target for
// default (its fields) and flat (no room gain), else the curve. The tilt and the range top apply to all.
function targetParams() {
  const curve = curveId === 'house' ? house && house.points : preset(curveId)?.points;
  if (curve && curve.length) return { ...tgt, curve };
  return curveId === 'default' ? { ...tgt } : { ...tgt, roomGainDb: preset(curveId)?.roomGainDb ?? 0 };
}

// targetBody is the target part of a /api/roomeq request: the parametric fields for default, else the curve's name
// or points (room gain and corner are then the curve's, and the gateway refuses them alongside).
function targetBody() {
  if (curveId === 'default') return { roomGainDb: tgt.roomGainDb, kneeHz: tgt.kneeHz, tiltDbPerOct: tgt.tiltDbPerOct };
  return { target: curveId === 'house' ? { points: house.points } : { id: curveId }, tiltDbPerOct: tgt.tiltDbPerOct };
}

// setTargetOf is the target a saved set records (PUT /api/peq/sets/{name}): what Validate checks the set against.
function setTargetOf(id, t, houseCurve) {
  const out = id === 'house' ? { id: 'custom', name: houseCurve.name, points: houseCurve.points } : { id };
  if (id === 'default') Object.assign(out, { roomGainDb: t.roomGainDb, kneeHz: t.kneeHz, highHz: t.highHz });
  if (t.tiltDbPerOct) out.tiltDbPerOct = t.tiltDbPerOct;
  return out;
}

// targetFrom is the set whose recorded target is shown ({label, inferred}); null once the target is changed by hand.
let targetFrom = null;

// applySetTarget puts the target a set was designed to into the Target card (GET /api/peq/sets gives it, saved with
// the set or read from its name): editing a Harman set shows Harman, not the default. A set without one leaves the
// target as it is.
function applySetTarget(set) {
  const t = set && set.target;
  if (!t) return;
  if (t.id === 'custom' && t.points && t.points.length) {
    house = { name: t.name || setLabel(set), points: t.points };
    curveId = 'house';
  } else if (preset(t.id) || t.id === 'default') curveId = t.id;
  else return;
  if (t.id === 'default') {
    if (Number.isFinite(t.roomGainDb)) tgt.roomGainDb = t.roomGainDb;
    if (Number.isFinite(t.kneeHz)) tgt.kneeHz = t.kneeHz;
  }
  if (Number.isFinite(t.highHz) && [...$('#t-top').options].some((o) => Number(o.value) === t.highHz)) { tgt.highHz = t.highHz; $('#t-top').value = String(t.highHz); }
  tgt.tiltDbPerOct = Number.isFinite(t.tiltDbPerOct) ? t.tiltDbPerOct : 0;
  $('#t-gain').value = String(tgt.roomGainDb);
  $('#t-knee').value = String(tgt.kneeHz);
  $('#t-tilt').value = String(tgt.tiltDbPerOct);
  targetFrom = { label: setLabel(set), inferred: !!t.inferred };
  renderCurves();
}

async function loadTargets() {
  try {
    presets = (await api('/api/roomeq/targets')).presets || [];
  } catch (e) {
    presets = [];
    say(`Target curves unavailable: ${e.message}`);
  }
  renderCurves();
}

function renderCurves() {
  const s = $('#t-curve');
  s.textContent = '';
  const list = presets.length ? presets : [{ id: 'default', name: 'Default room gain' }];
  for (const p of list) s.append(new Option(p.name, p.id));
  if (house) s.append(new Option(`House curve: ${house.name}`, 'house'));
  s.append(new Option('Import a house curve…', 'import'));
  if (![...s.options].some((o) => o.value === curveId)) curveId = 'default';
  s.value = curveId;
  renderTarget();
}

// renderTarget shows the chosen target: the fields that apply to it, what it is, and the line on the graph.
function renderTarget() {
  const parametric = curveId === 'default';
  $('#t-gain').disabled = !parametric;
  $('#t-knee').disabled = !parametric;
  const top = tgt.highHz >= 1000 ? '1 kHz' : `${tgt.highHz} Hz`;
  const from = targetFrom ? `What “${targetFrom.label}” was designed to${targetFrom.inferred ? ' (read from its name)' : ''}. ` : '';
  $('#t-note').textContent = from + (parametric ? `Room gain tapers to zero by ${top}. A negative tilt lets the bass sit higher.`
    : curveId === 'house' ? `${plural(house.points.length, 'point')} from ${house.name}, levelled to 0 dB over 300–600 Hz; the tilt adds to it.`
      : preset(curveId)?.description || '');
  draw();
  renderFitBlock();
}

// importCurve reads a house curve file through the gateway's parser (roomeq.ParseCurve), so the line drawn is the
// one the proposal aims at, and offers it as the target; a file it refuses leaves the target as it was.
async function importCurve() {
  const input = $('#t-file');
  const f = input.files && input.files[0];
  if (!f) return;
  try {
    if (f.size > 512 * 1024) throw new Error('the file is over 512 kB; a house curve is a few kB of text');
    const r = await api('/api/roomeq/targets/import', 'POST', { text: await f.text() });
    house = { name: f.name, points: r.points };
    curveId = 'house';
    renderCurves();
    say(`House curve: ${plural(r.points.length, 'point')} from ${f.name}.`);
  } catch (e) {
    say(`House curve ${f.name}: ${e.message}`);
  } finally {
    input.value = ''; // the same file again is a new choice
  }
}

// ---- measurements -----------------------------------------------------------------------------------------------

const byId = (id) => list.find((m) => m.id === id);

// The newest seat sweep of the side, else the newest clean measurement of it.
function defaultFor(side) {
  const live = list.filter((m) => !m.archived && !isNoisy(m));
  const m = pick(live, { subject: 'seat', side })[0] || live.find((x) => sideOf(x) === side);
  return m ? m.id : null;
}

// A speaker at 1 m stops before its first reflection; near-field and seat sweeps use the whole record.
function gateFor(m) {
  if (gate) return gate;
  if (subjectOf(m) === 'speaker') return m.analysis && m.analysis.gateMs > 0 ? m.analysis.gateMs : 5;
  return 'max';
}

function median(xs) {
  if (!xs.length) return 0;
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.floor(s.length / 2)];
}
const refLevel = (freqs, db) => {
  const ref = db.filter((_, i) => freqs[i] >= 300 && freqs[i] <= 600);
  return median(ref.length ? ref : db);
};

async function loadSingle(side, t) {
  const m = byId(meas[side]);
  if (!m) { resp[side] = null; return; }
  try {
    const r = await api(`/api/measure/${enc(m.id)}/response?gate=${gateFor(m)}&smooth=${1 / smoothN}&points=200`);
    if (t !== token) return;
    // Levels relative to the 300–600 Hz median: where roomeq reads its 0 dB, so the target lines up with it.
    const level = refLevel(r.freqs, r.db);
    resp[side] = { fs: m.fs || 48000, freqs: r.freqs, rel: r.db.map((v) => v - level), gateMs: r.gateMs };
  } catch (e) {
    if (t !== token) return;
    resp[side] = null;
    say(`${SIDE_NAME[side]} measurement: ${e.message}`);
  }
}

async function loadGroup(t) {
  groupView = null;
  resp.L = resp.R = null;
  if (!groupName) return;
  try {
    const g = await api(`/api/measure-groups/${enc(groupName)}/average?smooth=${1 / smoothN}`);
    if (t !== token) return;
    groupView = g;
    for (const sd of g.sides || []) {
      const level = refLevel(sd.hz, sd.db);
      const sigma = sd.std || sd.db.map(() => 0);
      resp[sd.channel] = { fs: 48000, freqs: sd.hz, rel: sd.db.map((v) => v - level), lo: sd.db.map((v, i) => v - level - sigma[i]), hi: sd.db.map((v, i) => v - level + sigma[i]), members: sd.members };
    }
  } catch (e) {
    if (t !== token) return;
    say(`Group “${groupName}”: ${e.message}`);
  }
}

async function loadResponses() {
  const t = ++token;
  if (mode === 'group') await loadGroup(t);
  else await Promise.all([loadSingle('L', t), loadSingle('R', t)]);
  if (t !== token) return;
  renderMeasInfo();
  renderSub();
  renderChecks();
  draw();
}

// interp reads a series at f, linearly in log frequency; outside its range, the nearest end.
function interp(r, f, key = 'rel') {
  const fr = r.freqs, v = r[key];
  if (f <= fr[0]) return v[0];
  if (f >= fr[fr.length - 1]) return v[fr.length - 1];
  let lo = 0, hi = fr.length - 1;
  while (hi - lo > 1) { const mid = (lo + hi) >> 1; if (fr[mid] <= f) lo = mid; else hi = mid; }
  const u = Math.log(f / fr[lo]) / Math.log(fr[hi] / fr[lo]);
  return v[lo] + u * (v[hi] - v[lo]);
}

const fsOf = (side) => (resp[side] ? resp[side].fs : resp.L ? resp.L.fs : resp.R ? resp.R.fs : 48000);
const shownSides = () => (view === 'B' ? ['L', 'R'] : [view]);
const hasMeasurement = (side) => (mode === 'group' ? Boolean(groupName && groupFor(groupName)?.[side === 'L' ? 'left' : 'right'].length) : Boolean(meas[side]));
const groupFor = (name) => groups.find((g) => g.name === name);

function renderMeasSelects() {
  for (const side of ['L', 'R']) {
    const s = $(`#meas-${side}`);
    s.textContent = '';
    s.append(new Option('None', ''));
    for (const m of pick(list, { subject: 'seat', side, keep: meas[side] })) {
      const o = new Option(`${labelOf(m, takes)} · ${fmtWhen(m.at)}${isNoisy(m) ? ' · mostly noise' : ''}`, m.id);
      o.selected = m.id === meas[side];
      s.append(o);
    }
  }
  const g = $('#group');
  g.textContent = '';
  g.append(new Option(groups.length ? 'Choose a group' : 'No groups yet', ''));
  for (const x of groups) {
    const o = new Option(`${x.name} (${x.left.length} + ${x.right.length} positions)${x.missing && x.missing.length ? ', sweeps missing' : ''}`, x.name);
    o.selected = x.name === groupName;
    g.append(o);
  }
}

function renderMode() {
  for (const b of document.querySelectorAll('#meas-mode button')) b.setAttribute('aria-pressed', String(b.dataset.mode === mode));
  $('#group-fields').hidden = mode !== 'group';
  $('#single-fields').hidden = mode !== 'single';
}

function renderMeasInfo() {
  const info = $('#group-info');
  if (mode !== 'group' || !groupName) { info.textContent = ''; return; }
  const g = groupFor(groupName);
  const parts = [];
  if (g) parts.push(`${plural(g.left.length, 'position')} left, ${g.right.length} right, centre first.`);
  if (g && g.missing && g.missing.length) parts.push(`${plural(g.missing.length, 'sweep')} since deleted: redefine the group to average it.`);
  if (groupView) parts.push('The shaded band is the spread across positions (±1 standard deviation).');
  info.textContent = parts.join(' ');
}

function renderSub() {
  const what = setName && origin.startsWith('set') ? `Editing a copy of ${setName}.` : `Editing ${origin}.`;
  $('#page-sub').textContent = `${what} Nothing reaches the unit until you send it.`;
  const msg = $('#screen-msg');
  if (!list.length && !groups.length) msg.textContent = 'No measurements stored yet. Measure your seat first; the bands still work without one.';
  else if (!resp.L && !resp.R) msg.textContent = (mode === 'group' ? groupName : meas.L || meas.R) ? 'Loading measurements…' : mode === 'group' ? 'Pick a group of positions.' : 'Pick a seat sweep for a side.';
  msg.hidden = Boolean(resp.L || resp.R);
}

// ---- bands ------------------------------------------------------------------------------------------------------

const band = (id) => bands.find((b) => b.id === id);
const selBand = () => band(selId);
const enabled = (bs = bands) => bs.filter((b) => b.on !== false);
const wire = (b) => ({ Fc: b.Fc, dB: b.dB, Q: b.Q, ...(b.channel ? { channel: b.channel } : {}) });
const visible = (b) => view === 'B' || !b.channel || b.channel === view;
const changes = () => bandDiff(start, enabled().map(wire).filter((b) => [b.Fc, b.dB, b.Q].every(Number.isFinite)));
const isDirty = () => changes().length > 0;

function setBands(src, from) {
  bands = src.map((b) => ({ id: nextId++, Fc: b.Fc, dB: b.dB, Q: b.Q, channel: b.channel || '', on: true }));
  start = bands.map(wire);
  selId = null;
  proposal = null;
  origin = from;
  changed(true);
}

// The bands with the proposal used as its mode says: what the graph predicts and what "Use these cuts" keeps.
function withProposal() {
  if (!proposal) return bands;
  let out = proposal.mode === 'scratch' ? [] : [...bands];
  for (const sd of proposal.sides) {
    if (proposal.mode === 'replace') out = out.filter((b) => b.channel !== sd.channel);
    for (const b of sd.bands) out.push({ id: `p${sd.channel}${b.Fc}`, Fc: b.Fc, dB: b.dB, Q: b.Q, channel: sd.channel, on: true, proposed: true });
  }
  return out;
}

// changed redraws everything that depends on the bands; structural changes rebuild the table.
function changed(structural) {
  if (structural) renderTable();
  else bands.forEach(updateRow);
  renderChecks();
  renderChange();
  renderSub();
  setNotes?.update();
  draw();
}

function edit(b, patch) {
  Object.assign(b, patch);
  changed(false);
}

function addBand(at = {}) {
  const b = { id: nextId++, Fc: 1000, dB: 0, Q: 1, channel: view === 'B' ? '' : view, on: true, ...at };
  bands.push(b);
  selId = b.id;
  changed(true);
  return b;
}

function deleteBand(id) {
  bands = bands.filter((b) => b.id !== id);
  if (selId === id) selId = null;
  changed(true);
}

function select(id) {
  if (selId === id) return;
  selId = id;
  for (const tr of $('#bands').children) tr.classList.toggle('selected', Number(tr.dataset.id) === id);
  draw();
}

// Dragging rounds to steps a hand can aim at: finer in the bass, where room modes are narrow.
const roundFc = (f) => (f < 100 ? Math.round(f * 2) / 2 : f < 1000 ? Math.round(f) : f < 10000 ? Math.round(f / 10) * 10 : Math.round(f / 50) * 50);
const roundQ = (q) => (q < 10 ? Math.round(q * 100) / 100 : Math.round(q * 10) / 10);
const fieldText = { Fc: (b) => String(+b.Fc.toFixed(2)), dB: (b) => String(+b.dB.toFixed(2)), Q: (b) => String(+b.Q.toFixed(3)) };

function renderTable() {
  const tb = $('#bands');
  tb.textContent = '';
  bands.forEach((b, i) => {
    const n = i + 1;
    const tr = document.createElement('tr');
    tr.dataset.id = b.id;
    tr.innerHTML = `<td><button class="num" type="button" aria-label="Select band ${n}">${n}</button></td>`
      + `<td><input type="checkbox" class="chk" data-field="on" aria-label="Band ${n} on"></td>`
      + `<td><select class="sel" data-field="channel" aria-label="Band ${n} channel"><option value="">Both</option><option value="L">Left</option><option value="R">Right</option></select></td>`
      + `<td><span class="cell"><input class="inp" type="number" data-field="Fc" step="any" inputmode="decimal" aria-label="Band ${n} frequency in Hz"><span class="unit">Hz</span></span></td>`
      + `<td><span class="cell"><input class="inp" type="number" data-field="dB" step="0.1" inputmode="decimal" aria-label="Band ${n} gain in dB"><span class="unit">dB</span></span></td>`
      + `<td><input class="inp" type="number" data-field="Q" step="0.01" inputmode="decimal" aria-label="Band ${n} Q"></td>`
      + `<td><button class="del" type="button" aria-label="Delete band ${n}">×</button></td>`;
    tr.querySelector('.num').addEventListener('click', () => select(b.id));
    tr.querySelector('.del').addEventListener('click', () => deleteBand(b.id));
    tr.querySelector('[data-field="on"]').addEventListener('change', (e) => edit(b, { on: e.target.checked }));
    tr.querySelector('[data-field="channel"]').addEventListener('change', (e) => edit(b, { channel: e.target.value }));
    for (const f of ['Fc', 'dB', 'Q']) {
      const inp = tr.querySelector(`[data-field="${f}"]`);
      inp.addEventListener('input', () => {
        const v = inp.value.trim() === '' ? NaN : Number(inp.value);
        if (Number.isFinite(v) || inp.value.trim() === '') edit(b, { [f]: v });
      });
      inp.addEventListener('change', () => updateRow(b)); // tidy the text once the edit is over
    }
    tr.addEventListener('focusin', () => select(b.id));
    tb.appendChild(tr);
    updateRow(b);
  });
  $('#no-bands').hidden = bands.length > 0;
}

function updateRow(b) {
  const tr = $('#bands').querySelector(`tr[data-id="${b.id}"]`);
  if (!tr) return;
  tr.className = `ch-${b.channel || 'both'}${b.on === false ? ' off' : ''}${b.id === selId ? ' selected' : ''}`;
  tr.querySelector('[data-field="on"]').checked = b.on !== false;
  tr.querySelector('[data-field="channel"]').value = b.channel || '';
  for (const f of ['Fc', 'dB', 'Q']) {
    const inp = tr.querySelector(`[data-field="${f}"]`);
    if (inp !== document.activeElement && Number.isFinite(b[f])) inp.value = fieldText[f](b);
  }
}

// ---- checks: the unit's limits, headroom, what the measurement can show, what may be sent -----------------------

// lowerTo is the Master that keeps a boost's headroom: the unit's now less the boost, down to the next 0.5 dB; null
// when the unit's Master is not known (offline, or hidden in a blind test).
function lowerTo(boostDb) {
  if (!unit || !unit.connected || unit.blind || !Number.isFinite(unit.volumeDb)) return null;
  return Math.floor((unit.volumeDb - boostDb) * 2) / 2;
}

// lowerMaster turns Master down to db (POST /api/volume: the gateway holds every write under its ceiling, and this
// one only lowers), with a notice that puts it back.
async function lowerMaster(db) {
  const was = unit.volumeDb;
  try {
    await api('/api/volume', 'POST', { db });
  } catch (e) {
    say(`Master not changed: ${e.message}`);
    return;
  }
  toast(`Master lowered to ${fmtDb(db)} dB (was ${fmtDb(was)} dB).`, {
    key: 'req-vol', timeout: 12000, action: 'Put it back', actionWrites: 'level',
    onAction: async () => { try { await api('/api/volume', 'POST', { db: was }); } catch (e) { say(`Master not put back: ${e.message}`); } },
  });
}

let issues = [];
function renderChecks() {
  issues = limits ? validateBands(bands, limits) : [];
  const ul = $('#warnings');
  ul.textContent = '';
  const li = (cls, text) => {
    const x = document.createElement('li');
    if (cls) x.className = cls;
    x.textContent = text;
    ul.appendChild(x);
  };
  for (const is of issues) li('limit', `${minus(is.message)}: the unit refuses it.`);
  for (const side of ['L', 'R']) {
    const m = maxBoost(bands, side, fsOf(side));
    if (m.db < 0.05) continue;
    li('warn', `${SIDE_NAME[side]} boosts up to +${m.db.toFixed(1)} dB at ${fmtHz(m.hz)}: that much less headroom. Lower Master to match, or cut instead.`);
    const to = lowerTo(m.db);
    if (to !== null) {
      const b = document.createElement('button');
      b.type = 'button';
      b.className = 'btn small';
      b.textContent = `Lower Master to ${fmtDb(to)} dB`;
      b.dataset.writes = 'level';
      b.addEventListener('click', () => lowerMaster(to));
      ul.lastChild.append(' ', b);
    }
  }
  bands.forEach((b, i) => {
    const fs = fsOf(b.channel || 'L');
    if (b.on !== false && Number.isFinite(b.Fc) && !simulable(b, fs)) li('info', `Band ${i + 1} at ${fmtHz(b.Fc)} is above what a ${fs / 1000} kHz measurement can show, so it is left out of the prediction.`);
  });
  if (!limits) li('info', 'The unit’s band limits could not be read; the gateway still checks them when you save or send.');
  for (const tr of $('#bands').children) for (const inp of tr.querySelectorAll('[data-field]')) inp.removeAttribute('aria-invalid');
  for (const is of issues) {
    const tr = $('#bands').children[is.index];
    const inp = tr && tr.querySelector(`[data-field="${is.field}"]`);
    if (inp) inp.setAttribute('aria-invalid', 'true');
  }
  renderTotals();
  const blocking = issues.find((is) => bands[is.index].on !== false);
  const online = Boolean(unit && unit.connected);
  const sendWhy = !online ? 'The unit is not connected, so nothing can be sent.'
    : unit.blind ? 'A blind test is running: the EQ stays as it is until it ends.'
      : blocking ? `Fix band ${blocking.index + 1} first: the unit would refuse it.` : null;
  setBlocked($('#send'), $('#bar-why'), sendWhy, !online || unit.blind ? null : undefined);
  $('#save').disabled = Boolean(blocking);
  $('#save').title = blocking ? 'Fix the bands the unit would refuse first' : '';
  $('#export').disabled = issues.length > 0; // the file carries switched-off bands too
  $('#export').title = issues.length ? 'Fix the bands the unit would refuse first' : '';
  renderFitBlock();
}

// What stops auto-fit, said beside the button with the way out.
function renderFitBlock() {
  const sides = shownSides().filter(hasMeasurement);
  const keepBands = $('#fit-mode').value === 'add' ? enabled() : enabled().filter((b) => !b.channel);
  const bad = issues.find((is) => keepBands.includes(bands[is.index]));
  let reason = null, fix = null;
  if (!sides.length) {
    reason = mode === 'group' ? 'Pick a group of positions first.' : `Pick a seat sweep for the ${view === 'B' ? 'sides' : SIDE_NAME[view].toLowerCase() + ' side'} first.`;
    fix = { label: 'Measure the seat', onClick: () => { location.href = 'measure.html?subject=seat'; } };
  } else if (bad) reason = `Fix band ${bad.index + 1} first: ${minus(bad.message)}.`;
  else if (numIn('#fit-bands') === null) reason = 'Say how many bands per side auto-fit may use.';
  else if (numIn('#fit-cut') === null) reason = 'Say how deep auto-fit may cut.';
  else if (boostIn() === null) reason = 'Set a boost of 0–6 dB at most (0 cuts only).';
  else if (curveId === 'house' && !house) reason = 'Import a house curve first.';
  setBlocked($('#fit'), $('#fit-why'), reason, fix);
  if (!$('#fit').dataset.busy) $('#fit').textContent = fitLabel();
}

// boostIn is the most boost auto-fit may use, 0–6 dB (roomeq.MaxBoostDB); null when the field says otherwise.
function boostIn() {
  const v = numIn('#t-boost');
  return v !== null && v >= 0 && v <= 6 ? v : null;
}

const fitLabel = () => `Propose ${boostIn() > 0 ? 'cuts and boosts' : 'cuts'} (20–${tgt.highHz} Hz)`;

function renderTotals() {
  if (!bands.length) { $('#totals').textContent = ''; return; }
  const parts = ['L', 'R'].map((side) => {
    const fs = fsOf(side);
    const freqs = [...GRID, ...bandsFor(bands, side).map((b) => b.Fc).filter((f) => f >= F_LO && f <= F_HI)];
    const g = eqCurve(bands, side, fs, freqs);
    let lo = 0, loHz = null;
    g.forEach((v, i) => { if (v < lo) { lo = v; loHz = freqs[i]; } });
    const hi = maxBoost(bands, side, fs);
    const cut = loHz ? `deepest ${signed(lo)} dB at ${fmtHz(loHz)}` : 'no cut';
    const boost = hi.hz ? `boost +${hi.db.toFixed(1)} dB at ${fmtHz(hi.hz)}` : 'no boost';
    return `${SIDE_NAME[side]} ${cut}, ${boost}`;
  });
  $('#totals').textContent = parts.join(' · ');
}

// The bar's change summary: how the enabled bands differ from where they started.
function renderChange() {
  const d = changes();
  const el = $('#dirty');
  if (!d.length) { el.textContent = ''; el.title = ''; el.dataset.dirty = 'false'; return; }
  el.textContent = '';
  const b = document.createElement('strong');
  b.textContent = plural(d.length, 'change');
  el.append(b, ` · ${d[0].text}${d.length > 1 ? `, and ${d.length - 1} more` : ''}`);
  el.title = d.map((x) => x.text).join('\n');
  el.dataset.dirty = 'true';
}

// ---- sources: where the bands start from ------------------------------------------------------------------------

let sourceValue = '';
function renderSources() {
  const s = $('#source');
  const keep = s.value || sourceValue;
  s.textContent = '';
  const n = unit && unit.peq ? unit.peq.length : 0;
  const label = !unit || !unit.connected ? 'The unit’s EQ (not connected)' : unit.blind ? 'The unit’s EQ (hidden: blind test)'
    : unit.peqOff ? 'The unit’s EQ (switched off)' : `The unit’s EQ now (${plural(n, 'band')})`;
  const o = new Option(label, 'unit');
  o.disabled = !(unit && unit.connected) || Boolean(unit.blind);
  s.append(o);
  for (const x of favFirst(sets, 'eqset', (y) => y.name)) s.append(new Option(starred('eqset', x.name, `Set: ${setLabel(x)} (${plural(x.bands.length, 'band')})`), `set:${x.name}`));
  s.append(new Option('Auto-fit proposal', 'fit'));
  s.append(new Option('No bands', 'empty'));
  if ([...s.options].some((x) => x.value === keep)) s.value = keep;
}

async function loadSets() {
  try {
    const r = await api('/api/peq/sets');
    sets = (r.sets || []).map((x) => ({ name: x.name, bands: x.bands || [], target: x.target || null, created: x.created }));
  } catch (e) {
    sets = [];
    say(`EQ sets unavailable: ${e.message}`);
  }
  renderSources();
}

async function loadFrom(v) {
  if (isDirty() && bands.length) {
    const ok = await confirmDialog({
      title: 'Replace the bands you are editing?',
      body: `${plural(bands.length, 'band')} with unsaved changes will be replaced.`,
      confirm: 'Replace',
    });
    if (!ok) { $('#source').value = sourceValue; return; }
  }
  if (v === 'unit') {
    if (!unit || !unit.connected) { say('The unit is not connected'); return; }
    setBands(unit.peq || [], unit.peqOff ? 'the unit’s EQ (switched off, so no bands)' : 'the unit’s EQ');
    setName = '';
    $('#set-name').value = '';
  } else if (v.startsWith('set:')) {
    const name = v.slice(4);
    const s = sets.find((x) => x.name === name);
    if (!s) { say(`No EQ set named “${name}”`); return; }
    setBands(s.bands, `set “${name}”`);
    setName = name;
    $('#set-name').value = name;
    applySetTarget(s);
  } else if (v === 'fit') {
    if (!(await autoFit('scratch'))) { $('#source').value = sourceValue; return; } // the bands stay until a proposal is back
  } else {
    setBands([], 'no bands');
    setName = '';
  }
  sourceValue = v;
  $('#source').value = v;
  setNotes?.update();
}

// ---- auto-fit, save, send, export -------------------------------------------------------------------------------

// numIn reads a number field; an empty or unreadable one is null, never 0.
function numIn(sel) {
  const t = $(sel).value.trim();
  return t !== '' && Number.isFinite(Number(t)) ? Number(t) : null;
}

// autoFit asks roomeq for cuts on the side(s) shown. mode: 'replace' the side's own bands, 'add' to all of them, or
// 'scratch' (Start from: auto-fit) to replace every band at once. Replace and add come back as a proposal (dashed
// handles) to use or discard; scratch puts them in straight away. Returns whether a proposal came back.
async function autoFit(fitMode) {
  const how = fitMode || $('#fit-mode').value;
  const sides = shownSides().filter(hasMeasurement);
  if (!sides.length) { say('Pick a measurement for the side shown first'); return false; }
  const maxBands = numIn('#fit-bands'), maxCutDb = numIn('#fit-cut');
  if (maxBands === null || maxCutDb === null) { say('Say how many bands per side and how deep auto-fit may cut'); return false; }
  const maxBoostDb = boostIn();
  if (maxBoostDb === null) { say('Set a boost of 0–6 dB at most (0 cuts only)'); return false; }
  if (curveId === 'house' && !house) { say('Import a house curve first'); return false; }
  // The proposal is fitted on top of the bands that stay: those for both channels when replacing, all when adding.
  const keep = how === 'scratch' ? [] : enabled().filter((b) => how === 'add' || !b.channel);
  const bad = issues.find((is) => keep.includes(bands[is.index]));
  if (bad) { say(`Fix band ${bad.index + 1} first: ${minus(bad.message)}`); return false; }
  const body = {};
  if (mode === 'group') body.group = groupName;
  else {
    if (sides.includes('L')) body.left = meas.L;
    if (sides.includes('R')) body.right = meas.R;
  }
  // Only what differs from roomeq's defaults beyond the target: no boosts, a 300 Hz top.
  Object.assign(body, targetBody(), maxBoostDb > 0 ? { maxBoostDb } : {}, tgt.highHz !== 300 ? { highHz: tgt.highHz } : {}, { maxBands, maxCutDb });
  body.bands = keep.map(wire);
  const btn = $('#fit');
  btn.disabled = true;
  btn.dataset.busy = '1';
  btn.textContent = 'Proposing…';
  try {
    const r = await api('/api/roomeq/preview', 'POST', body);
    const shown = r.sides.filter((sd) => sides.includes(sd.channel));
    if (how === 'scratch') {
      setBands(shown.flatMap((sd) => sd.bands.map((b) => ({ ...b, channel: sd.channel }))), 'an auto-fit proposal');
      start = [];
      setName = '';
      changed(false);
      say(`Auto-fit: ${shown.map((sd) => `${SIDE_NAME[sd.channel]} ${sd.bands.length ? bandsText(sd.bands) : 'nothing to change'}`).join(', ')}.`);
    } else {
      proposal = { mode: how, sides: shown.map((sd) => ({ channel: sd.channel, bands: sd.bands, skipped: sd.skipped || [], extensionHz: sd.extensionHz })) };
      renderProposal();
      draw();
    }
    return true;
  } catch (e) {
    say(`Auto-fit failed: ${e.message}`);
    return false;
  } finally {
    delete btn.dataset.busy;
    renderFitBlock();
  }
}

// bandsText counts bands as cuts and boosts: "2 cuts", "2 cuts and 1 boost".
function bandsText(bs) {
  const up = bs.filter((b) => b.dB > 0).length;
  return [bs.length - up && plural(bs.length - up, 'cut'), up && plural(up, 'boost')].filter(Boolean).join(' and ');
}

// skippedText says why a peak or dip was left alone (roomeq.Skipped's reason).
function skippedText(side, k, extensionHz) {
  const at = `${SIDE_NAME[side]} ${Math.round(k.hz)} Hz`;
  const by = `${k.excessDb > 0 ? '+' : ''}${fmtDbS(k.excessDb)} dB`;
  if (k.excessDb > 0) return `${at} left alone: ${by} on average, but the positions disagree by ±${k.spreadDb.toFixed(1)} dB`;
  switch (k.reason) {
    case 'narrow': return `${at} dip left alone: ${by} but narrow, a cancellation a boost would not fill`;
    case 'rolloff': return `${at} dip left alone: ${by} below the speaker’s bass extension${extensionHz ? ` (${Math.round(extensionHz)} Hz)` : ''}`;
    case 'headroom': return `${at} dip left alone: ${by}, with no boost left under the limit there`;
    default: return `${at} dip left alone: ${by} on average, but the positions disagree by ±${k.spreadDb.toFixed(1)} dB`;
  }
}

function renderProposal() {
  const box = $('#proposal');
  box.hidden = !proposal;
  if (!proposal) return;
  const ul = $('#proposal-list');
  ul.textContent = '';
  const li = (kind, text) => { const x = document.createElement('li'); x.dataset.kind = kind; x.textContent = text; ul.append(x); };
  const all = proposal.sides.flatMap((sd) => sd.bands);
  for (const sd of proposal.sides) {
    if (!sd.bands.length) li('note', `${SIDE_NAME[sd.channel]}: nothing sticks out from the target`);
    for (const b of sd.bands) li('added', `${SIDE_NAME[sd.channel]} ${Math.round(b.Fc)} Hz ${b.dB > 0 ? '+' : ''}${fmtDbS(b.dB)} dB · Q ${b.Q.toFixed(1)}`);
    for (const k of sd.skipped) li('note', skippedText(sd.channel, k, sd.extensionHz));
  }
  $('#proposal-h').textContent = all.length ? `${bandsText(all)} proposed, ${proposal.mode === 'add' ? 'added to the bands' : 'replacing the side’s own bands'}` : 'No changes needed';
  $('#accept').textContent = all.some((b) => b.dB > 0) ? 'Use these bands' : 'Use these cuts';
  $('#accept').disabled = all.length === 0 && proposal.mode === 'add';
}
const fmtDbS = (v) => minus(v.toFixed(1));

function useProposal() {
  if (!proposal) return;
  const next = withProposal().map((b) => ({ ...b, id: nextId++, proposed: undefined }));
  const added = proposal.sides.flatMap((sd) => sd.bands);
  bands = next;
  proposal = null;
  selId = null;
  renderProposal();
  changed(true);
  say(`Auto-fit: ${added.length ? bandsText(added) : 'nothing'} in the bands.`);
}

function discardProposal() {
  proposal = null;
  renderProposal();
  draw();
}

function boostLines() {
  return ['L', 'R'].map((side) => [side, maxBoost(bands, side, fsOf(side))]).filter(([, m]) => m.db >= 0.05)
    .map(([side, m]) => `${SIDE_NAME[side]} boosts up to +${m.db.toFixed(1)} dB at ${fmtHz(m.hz)}: lower Master by as much to keep the headroom.`);
}

function offLine() {
  const n = bands.length - enabled().length;
  return n ? `${plural(n, 'switched-off band')} ${n === 1 ? 'is' : 'are'} left out.` : '';
}

function reviewBody(paras, diff) {
  const box = document.createElement('div');
  box.className = 'req-review';
  if (diff) {
    const ul = document.createElement('ul');
    ul.className = 'req-diff';
    if (!diff.length) { const x = document.createElement('li'); x.dataset.kind = 'note'; x.textContent = 'The same bands as on the unit now.'; ul.append(x); }
    for (const d of diff) { const x = document.createElement('li'); x.dataset.kind = d.kind; x.textContent = d.text; ul.append(x); }
    box.append(ul);
  }
  for (const t of paras.filter(Boolean)) {
    const p = document.createElement('p');
    p.textContent = t;
    if (/boosts/.test(t)) p.className = 'warn';
    box.append(p);
  }
  return box;
}

// sourceRun is the run the shown measurements were taken in (their context.run's id), which a set saved from them
// links (PUT /api/peq/sets {run: id}); null when they do not say. A save without it drops the link.
function sourceRun() {
  const ids = mode === 'group' ? (() => { const g = groupFor(groupName); return g ? [...g.left, ...g.right] : []; })() : [meas.L, meas.R];
  const r = ids.map((id) => id && byId(id)).find((m) => m && m.context && m.context.run && m.context.run.id);
  return r ? r.context.run.id : null;
}

async function save() {
  const name = $('#set-name').value.trim();
  if (!name) { say('Name the set first'); $('#set-name').focus(); return; }
  const out = enabled().map(wire);
  const existing = sets.find((s) => s.name === name);
  if (existing) {
    const ok = await confirmDialog({
      title: `Replace the saved set “${name}”?`,
      body: reviewBody([`It has ${plural(existing.bands.length, 'band')}; these ${out.length} take its place.`, offLine()], bandDiff(existing.bands, out)),
      confirm: 'Replace set',
    });
    if (!ok) return;
  }
  try {
    const run = sourceRun();
    await api(`/api/peq/sets/${enc(name)}`, 'PUT', { bands: out, target: setTargetOf(curveId, tgt, house), ...(run ? { run } : {}) });
  } catch (e) {
    say(`Not saved: ${e.message}`);
    return;
  }
  const off = bands.length - out.length;
  say(`Saved set “${name}” (${plural(out.length, 'band')}${off ? `; ${off} switched off left out` : ''}).`);
  origin = `set “${name}”`;
  setName = name;
  start = out;
  changed(false);
  await loadSets();
  setNotes?.update();
}

async function send() {
  if (!unit || !unit.connected) return;
  const out = enabled().map(wire);
  const now = unit.peq ? unit.peq.length : 0;
  const ok = await confirmDialog({
    title: `Replace the EQ on ${displayName(unit.profile) || 'the active profile'}${unit.bypassed ? ' (bypass)' : ''}?`,
    body: reviewBody([
      `${plural(out.length, 'band')} replace${out.length === 1 ? 's' : ''} the ${now} on the unit, on this profile only.`,
      offLine(), ...boostLines(),
      unit.peqOff ? 'The EQ is switched off on the unit: this turns it on with these bands, and the bands it kept aside are dropped.' : '',
      'You can undo it from the notice that follows.',
    ], bandDiff(unit.peqOff ? [] : unit.peq || [], out)),
    confirm: 'Send to unit',
  });
  if (!ok) return;
  try {
    await api('/api/peq', 'PUT', { bands: out });
  } catch (e) {
    say(`Not sent: ${e.message}`);
    return;
  }
  say(`Sent ${plural(out.length, 'band')} to the unit.`);
  start = out;
  changed(false);
}

function exportFile() {
  const title = $('#set-name').value.trim();
  const text = exportText(bands, { title, fs: fsOf('L') });
  const a = document.createElement('a');
  a.href = URL.createObjectURL(new Blob([text], { type: 'text/plain' }));
  a.download = `${(title || 'odx-eq').replace(/[^\w .-]+/g, '_')}.txt`;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
}

// ---- drawing ----------------------------------------------------------------------------------------------------

const cv = $('#screen');
let W = 0, H = 0, ctx = null;
const LP = { l: 40, r: 10, t: 10, b: 24 };
const GRID_F = [20, 30, 50, 100, 200, 300, 500, 1000, 2000, 5000, 10000, 20000];
const fLabel = (f) => (f >= 1000 ? `${f / 1000}k` : String(f));
const clamp = (v, lo, hi) => Math.max(lo, Math.min(hi, v));
const fx = (f) => LP.l + (Math.log(f / F_LO) / Math.log(F_HI / F_LO)) * (W - LP.l - LP.r);
const xf = (x) => F_LO * (F_HI / F_LO) ** ((x - LP.l) / (W - LP.l - LP.r));
const fy = (v) => LP.t + (1 - (v - Y_LO) / (Y_HI - Y_LO)) * (H - LP.t - LP.b);
const ydb = (y) => Y_LO + (1 - (y - LP.t) / (H - LP.t - LP.b)) * (Y_HI - Y_LO);
const coarse = window.matchMedia('(pointer: coarse)');
const handleR = () => (coarse.matches || W < 500 ? 15 : 10);

function fitCanvas() {
  const r = cv.getBoundingClientRect();
  const dpr = window.devicePixelRatio || 1;
  W = Math.max(50, Math.round(r.width));
  H = Math.max(50, Math.round(r.height));
  if (cv.width !== Math.round(W * dpr) || cv.height !== Math.round(H * dpr)) {
    cv.width = Math.round(W * dpr);
    cv.height = Math.round(H * dpr);
  }
  ctx = cv.getContext('2d');
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
}

function palette() {
  const cs = getComputedStyle(document.documentElement);
  const v = (n) => cs.getPropertyValue(n).trim();
  return { bg: v('--bg-bar'), grid: v('--line-soft'), text: v('--text-3'), ink: v('--text-2'), L: v('--left'), R: v('--right'), lamp: v('--accent'), alarm: v('--danger') };
}

function line(x1, y1, x2, y2) {
  ctx.beginPath();
  ctx.moveTo(x1, y1);
  ctx.lineTo(x2, y2);
  ctx.stroke();
}

function curve(freqs, ys, color, width, { dash = [], alpha = 1 } = {}) {
  ctx.save();
  ctx.globalAlpha = alpha;
  ctx.strokeStyle = color;
  ctx.lineWidth = width;
  ctx.lineJoin = 'round';
  ctx.setLineDash(dash);
  ctx.beginPath();
  freqs.forEach((f, i) => ctx[i ? 'lineTo' : 'moveTo'](fx(f), clamp(fy(ys[i]), LP.t, H - LP.b)));
  ctx.stroke();
  ctx.restore();
}

function band2(freqs, lo, hi, color, alpha) {
  ctx.save();
  ctx.globalAlpha = alpha;
  ctx.fillStyle = color;
  ctx.beginPath();
  freqs.forEach((f, i) => ctx[i ? 'lineTo' : 'moveTo'](fx(f), clamp(fy(hi[i]), LP.t, H - LP.b)));
  for (let i = freqs.length - 1; i >= 0; i--) ctx.lineTo(fx(freqs[i]), clamp(fy(lo[i]), LP.t, H - LP.b));
  ctx.closePath();
  ctx.fill();
  ctx.restore();
}

// series is what the graph shows for a side: the measurement, the EQ (with any proposal), their sum.
function series(side) {
  const fs = fsOf(side);
  const eq = eqCurve(withProposal(), side, fs, GRID);
  const r = resp[side];
  const measured = r ? GRID.map((f) => interp(r, f)) : null;
  return { eq, measured, predicted: measured && measured.map((v, i) => v + eq[i]) };
}

function draw() {
  if (!cv.isConnected) return;
  fitCanvas();
  const p = palette();
  ctx.fillStyle = p.bg;
  ctx.fillRect(0, 0, W, H);
  ctx.font = '500 11px Inter, system-ui, sans-serif';
  ctx.strokeStyle = p.grid;
  ctx.lineWidth = 1;
  ctx.fillStyle = p.text;
  let lastX = -Infinity;
  for (const f of GRID_F) {
    const x = fx(f);
    line(x, LP.t, x, H - LP.b);
    const w = ctx.measureText(fLabel(f)).width;
    if (x - w / 2 > lastX + 6) { ctx.textAlign = 'center'; ctx.fillText(fLabel(f), x, H - 8); lastX = x + w / 2; }
  }
  for (let v = -30; v <= 20; v += 10) {
    ctx.strokeStyle = v === 0 ? p.ink : p.grid;
    ctx.globalAlpha = v === 0 ? 0.35 : 1;
    line(LP.l, fy(v), W - LP.r, fy(v));
    ctx.globalAlpha = 1;
    ctx.textAlign = 'right';
    ctx.fillText(v === 0 ? '0 dB' : minus(v), LP.l - 6, fy(v) + 4);
  }
  const sides = shownSides();
  const spread = [];
  const tp = targetParams();
  // The positions' spread first, under everything.
  for (const side of sides) {
    const r = resp[side];
    if (r && r.lo) { band2(r.freqs, r.lo, r.hi, p[side], 0.14); spread.push(side); }
  }
  curve(GRID, GRID.map((f) => target(tp, f)), p.ink, 1.2, { dash: [1, 3] });
  const probe = {};
  const shownBands = withProposal();
  for (const side of sides) {
    const s = series(side);
    if (s.measured) curve(GRID, s.measured, p[side], 1.2, { alpha: 0.4 });
    curve(GRID, s.eq, p[side], 1.2, { dash: [5, 3], alpha: 0.85 });
    if (s.predicted) curve(GRID, s.predicted, p[side], 2);
    if (resp[side]) {
      const eqAt = eqCurve(shownBands, side, fsOf(side), PROBE_HZ);
      const m = PROBE_HZ.map((f) => interp(resp[side], f));
      probe[side] = { freqs: PROBE_HZ, measured: m, eq: eqAt, predicted: m.map((v, i) => v + eqAt[i]), target: PROBE_HZ.map((f) => target(tp, f)) };
    }
  }
  // The selected band's own curve, shaded down to 0 dB.
  const sb = selBand();
  if (sb && visible(sb) && sb.on !== false && Number.isFinite(sb.Fc + sb.dB + sb.Q) && sb.Q > 0 && simulable(sb, fsOf(sb.channel || sides[0]))) {
    const fs = fsOf(sb.channel || sides[0]);
    const g = GRID.map((f) => peakingDB(fs, sb.Fc, sb.dB, sb.Q, f));
    ctx.save();
    ctx.globalAlpha = 0.16;
    ctx.fillStyle = p.lamp;
    ctx.beginPath();
    ctx.moveTo(fx(GRID[0]), fy(0));
    GRID.forEach((f, i) => ctx.lineTo(fx(f), clamp(fy(g[i]), LP.t, H - LP.b)));
    ctx.lineTo(fx(GRID[GRID.length - 1]), fy(0));
    ctx.fill();
    ctx.restore();
    curve(GRID, g, p.lamp, 1.2, { alpha: 0.8 });
  }
  if (hover && hover.x != null) {
    ctx.strokeStyle = 'rgba(255,255,255,0.35)';
    ctx.lineWidth = 1;
    line(hover.x, LP.t, hover.x, H - LP.b);
  }
  // Handles last, so they stay on top: a numbered cap per band, ringed in its channel's colour; proposals dashed.
  const r = handleR();
  const bad = new Set(issues.map((is) => bands[is.index] && bands[is.index].id));
  const hs = [];
  const cap = (b, label, { proposed = false } = {}) => {
    if (!visible(b) || !Number.isFinite(b.Fc) || !Number.isFinite(b.dB)) return;
    const x = clamp(fx(clamp(b.Fc, F_LO, F_HI)), LP.l, W - LP.r);
    const y = clamp(fy(b.dB), LP.t, H - LP.b);
    const on = b.on !== false;
    const sel = !proposed && b.id === selId;
    const ring = bad.has(b.id) ? p.alarm : b.channel ? p[b.channel] : p.ink;
    ctx.save();
    ctx.globalAlpha = on ? 1 : 0.55;
    ctx.beginPath();
    ctx.arc(x, y, r, 0, 2 * Math.PI);
    if (sel) { ctx.shadowColor = ring; ctx.shadowBlur = 10; }
    ctx.fillStyle = sel ? ring : p.bg;
    ctx.fill();
    ctx.shadowBlur = 0;
    ctx.lineWidth = 2;
    ctx.setLineDash(proposed ? [3, 3] : on ? [] : [3, 2]);
    ctx.strokeStyle = ring;
    ctx.stroke();
    ctx.fillStyle = sel ? p.bg : ring;
    ctx.textAlign = 'center';
    ctx.font = `600 ${r >= 14 ? 12 : 10}px Inter, system-ui, sans-serif`;
    ctx.fillText(label, x, y + (r >= 14 ? 4 : 3.5));
    ctx.restore();
    hs.push({ n: proposed ? 0 : Number(label), id: b.id, x: Math.round(x * 10) / 10, y: Math.round(y * 10) / 10, r, ...(proposed ? { proposed: true } : {}) });
  };
  if (proposal) for (const b of shownBands.filter((x) => x.proposed)) cap(b, '+', { proposed: true });
  bands.forEach((b, i) => cap(b, String(i + 1)));
  handleList = hs.filter((h) => !h.proposed);
  cv.dataset.handles = JSON.stringify(handleList); // for the tests
  cv.dataset.proposed = String(hs.length - handleList.length);
  cv.dataset.probe = JSON.stringify(probe);
  cv.dataset.spread = spread.join('');
  cv.dataset.drawn = sides.filter((s) => resp[s]).join('');
  renderLegend();
}

let legendKey = '';
function renderLegend() {
  const sides = shownSides();
  const spread = sides.some((s) => resp[s] && resp[s].lo);
  const key = sides.join('') + spread + Boolean(proposal);
  if (key === legendKey) return;
  legendKey = key;
  const ul = $('#legend');
  ul.textContent = '';
  const item = (cls, side, text) => {
    const li = document.createElement('li');
    li.className = `${cls} ${side ? `ch-${side.toLowerCase()}` : ''}`;
    li.append(document.createElement('i'), text);
    ul.append(li);
  };
  for (const s of sides) {
    const name = sides.length > 1 ? `${SIDE_NAME[s]} ` : '';
    item('lg-pred', s, `${name}predicted`);
    item('lg-meas', s, `${name}measured`);
    item('lg-eq', s, proposal ? `${name}EQ with proposal` : `${name}EQ`);
    if (spread) item('lg-spread', s, `${name}spread across positions`);
  }
  item('lg-target', '', 'target');
}

// ---- pointer, wheel and keys on the graph -----------------------------------------------------------------------

function hitTest(x, y) {
  let best = null, bestD = Infinity;
  for (const h of handleList) {
    const d = Math.hypot(h.x - x, h.y - y);
    if (d <= h.r + 8 && d < bestD) { best = h; bestD = d; }
  }
  return best;
}

const pos = (e) => { const r = cv.getBoundingClientRect(); return { x: e.clientX - r.left, y: e.clientY - r.top }; };
const pointers = new Map();
let drag = null, pinch = null;

// lim is the unit's band limits, or the gateway's own values until they have been read.
const lim = () => limits || { fcMinHz: 10, fcMaxHz: 24000, gainMinDb: -24, gainMaxDb: 24, qMin: 0.1, qMax: 30 };

function moveBand(b, x, y) {
  const fc = roundFc(clamp(xf(x), Math.max(F_LO, lim().fcMinHz), Math.min(F_HI, lim().fcMaxHz)));
  const db = Math.round(clamp(ydb(y), Math.max(Y_LO, lim().gainMinDb), Math.min(Y_HI, lim().gainMaxDb)) * 10) / 10;
  edit(b, { Fc: fc, dB: db });
}

function setQ(b, q) {
  edit(b, { Q: roundQ(clamp(q, lim().qMin, lim().qMax)) });
}

function readout(x, y) {
  const h = hitTest(x, y);
  if (h) {
    const b = band(h.id);
    hover = null;
    return `Band ${h.n}${b.channel ? ` (${SIDE_NAME[b.channel]})` : ''}: ${fmtHz(b.Fc)}, ${signed(b.dB)} dB, Q ${+b.Q.toFixed(2)}${b.on === false ? ', off' : ''}`;
  }
  if (x < LP.l || x > W - LP.r) { hover = null; return ''; }
  const f = xf(x);
  hover = { x };
  const parts = shownSides().map((side) => {
    const e = eqCurve(withProposal(), side, fsOf(side), [f])[0];
    const r = resp[side];
    const tag = view === 'B' ? `${side} ` : '';
    const sd = r && r.lo ? ` (±${((interp(r, f, 'hi') - interp(r, f, 'lo')) / 2).toFixed(1)})` : '';
    return r ? `${tag}measured ${signed(interp(r, f))}${sd}, EQ ${signed(e)}, predicted ${signed(interp(r, f) + e)}` : `${tag}EQ ${signed(e)}`;
  });
  return `${fmtHz(f)}: ${parts.join('; ')}; target ${signed(target(targetParams(), f))} dB`;
}

function setReadout(t) { $('#readout').value = t || 'Point at the graph for a reading.'; }

function onDown(e) {
  const p = pos(e);
  pointers.set(e.pointerId, p);
  if (pointers.size === 2 && selBand()) {
    const [a, b] = [...pointers.values()];
    drag = null;
    pinch = { d0: Math.max(10, Math.hypot(a.x - b.x, a.y - b.y)), q0: selBand().Q };
    return;
  }
  const h = hitTest(p.x, p.y);
  if (!h) return;
  e.preventDefault();
  select(h.id);
  drag = { id: h.id, pointerId: e.pointerId, dx: p.x - h.x, dy: p.y - h.y };
  cv.setPointerCapture(e.pointerId);
  cv.classList.add('dragging');
}

function onMove(e) {
  const p = pos(e);
  if (pointers.has(e.pointerId)) pointers.set(e.pointerId, p);
  if (pinch && pointers.size === 2) {
    const [a, b] = [...pointers.values()];
    const sb = selBand();
    if (sb) setQ(sb, pinch.q0 * (pinch.d0 / Math.max(10, Math.hypot(a.x - b.x, a.y - b.y)))); // spread: wider
    return;
  }
  if (drag && e.pointerId === drag.pointerId) {
    const b = band(drag.id);
    if (b) moveBand(b, p.x - drag.dx, p.y - drag.dy);
    setReadout(readout(p.x - drag.dx, p.y - drag.dy));
    return;
  }
  cv.classList.toggle('grab', Boolean(hitTest(p.x, p.y)));
  setReadout(readout(p.x, p.y));
  drawSoon();
}

// drawSoon redraws once per frame however many pointer moves arrive; edits still draw at once.
let frame = 0;
function drawSoon() {
  if (!frame) frame = requestAnimationFrame(() => { frame = 0; draw(); });
}

function onUp(e) {
  pointers.delete(e.pointerId);
  if (pointers.size < 2) pinch = null;
  if (drag && e.pointerId === drag.pointerId) {
    drag = null;
    cv.classList.remove('dragging');
  }
}

function onWheel(e) {
  const p = pos(e);
  const h = hitTest(p.x, p.y);
  const b = h ? band(h.id) : e.ctrlKey ? selBand() : null; // ctrl+wheel is a trackpad pinch
  if (!b) return;
  e.preventDefault();
  select(b.id);
  const up = e.deltaY < 0;
  const narrower = e.ctrlKey ? !up : up; // wheel up narrows; a pinch outwards widens, as on a touch screen
  setQ(b, b.Q * 2 ** ((narrower ? 1 : -1) / 8));
  setReadout(readout(p.x, p.y));
}

function onKey(e) {
  const b = selBand();
  if (!b) return;
  const big = e.shiftKey;
  const k = e.key;
  if (k === 'ArrowLeft' || k === 'ArrowRight') {
    const fc = roundFc(b.Fc * 2 ** ((k === 'ArrowRight' ? 1 : -1) / (big ? 6 : 24)));
    edit(b, { Fc: clamp(fc, lim().fcMinHz, lim().fcMaxHz) });
  } else if (k === 'ArrowUp' || k === 'ArrowDown') {
    edit(b, { dB: Math.round(clamp(b.dB + (k === 'ArrowUp' ? 1 : -1) * (big ? 2 : 0.5), lim().gainMinDb, lim().gainMaxDb) * 10) / 10 });
  } else if (k === '[' || k === ']') {
    setQ(b, b.Q * 2 ** ((k === ']' ? 1 : -1) / 8));
  } else if (k === 'Delete' || k === 'Backspace') {
    deleteBand(b.id);
  } else return;
  e.preventDefault();
}

// ---- wiring -----------------------------------------------------------------------------------------------------

function renderSmooth() {
  for (const x of document.querySelectorAll('#smooth-group button')) x.setAttribute('aria-pressed', String(Number(x.dataset.smooth) === smoothN));
}

function setMode(m) {
  if (m === mode) return;
  mode = m;
  proposal = null;
  renderProposal();
  renderMode();
  if (mode === 'group' && !groupName) {
    const g = latestDesignGroup(groups, list) || groups[0];
    groupName = g ? g.name : '';
    renderMeasSelects();
  }
  loadResponses();
}

function wireUp() {
  for (const b of document.querySelectorAll('#side-group button')) {
    b.addEventListener('click', () => {
      view = b.dataset.side;
      for (const x of document.querySelectorAll('#side-group button')) x.setAttribute('aria-pressed', String(x === b));
      if (selBand() && !visible(selBand())) selId = null;
      changed(false);
    });
  }
  for (const b of document.querySelectorAll('#meas-mode button')) b.addEventListener('click', () => setMode(b.dataset.mode));
  for (const b of document.querySelectorAll('#smooth-group button')) {
    b.addEventListener('click', () => { smoothN = Number(b.dataset.smooth); renderSmooth(); loadResponses(); });
  }
  for (const side of ['L', 'R']) $(`#meas-${side}`).addEventListener('change', (e) => { meas[side] = e.target.value || null; proposal = null; renderProposal(); renderSub(); loadResponses(); });
  $('#group').addEventListener('change', (e) => { groupName = e.target.value; proposal = null; renderProposal(); loadResponses(); });
  $('#gate').addEventListener('change', () => {
    const v = Number($('#gate').value);
    if ($('#gate').value.trim() !== '' && !(v > 0)) { say('The window wants a positive number of milliseconds, or nothing for auto'); return; }
    gate = $('#gate').value.trim() === '' ? null : v;
    loadResponses();
  });
  for (const [sel, key] of [['#t-gain', 'roomGainDb'], ['#t-knee', 'kneeHz'], ['#t-tilt', 'tiltDbPerOct']]) {
    const read = () => { const v = Number($(sel).value); if ($(sel).value.trim() !== '' && Number.isFinite(v)) { tgt[key] = v; draw(); } };
    $(sel).addEventListener('input', read);
    $(sel).addEventListener('change', read);
  }
  for (const sel of ['#fit-bands', '#fit-cut', '#fit-mode', '#t-boost']) { $(sel).addEventListener('input', renderFitBlock); $(sel).addEventListener('change', renderFitBlock); }
  $('#t-top').addEventListener('change', () => { tgt.highHz = Number($('#t-top').value); renderTarget(); });
  $('#t-curve').addEventListener('change', () => {
    const v = $('#t-curve').value;
    if (v === 'import') { // the target stays as it is until a file is read
      $('#t-curve').value = curveId;
      $('#t-file').click();
      return;
    }
    curveId = v;
    targetFrom = null;
    renderTarget();
  });
  $('#t-file').addEventListener('change', importCurve);
  $('#add').addEventListener('click', () => addBand());
  $('#source').addEventListener('change', () => loadFrom($('#source').value));
  $('#fit').addEventListener('click', () => autoFit());
  $('#accept').addEventListener('click', useProposal);
  $('#discard').addEventListener('click', discardProposal);
  $('#save').addEventListener('click', save);
  $('#send').addEventListener('click', send);
  $('#export').addEventListener('click', exportFile);
  cv.addEventListener('pointerdown', onDown);
  cv.addEventListener('pointermove', onMove);
  cv.addEventListener('pointerup', onUp);
  cv.addEventListener('pointercancel', onUp);
  cv.addEventListener('pointerleave', () => { if (!drag && hover) { hover = null; setReadout(); draw(); } });
  cv.addEventListener('wheel', onWheel, { passive: false });
  cv.addEventListener('keydown', onKey);
  cv.addEventListener('dblclick', (e) => {
    const p = pos(e);
    if (hitTest(p.x, p.y) || p.x < LP.l || p.x > W - LP.r) return;
    addBand({ Fc: roundFc(clamp(xf(p.x), lim().fcMinHz, lim().fcMaxHz)), dB: Math.round(clamp(ydb(p.y), lim().gainMinDb, lim().gainMaxDb) * 10) / 10 });
  });
  new ResizeObserver(() => draw()).observe(cv);
  // Toasts and the page's end clear the bar along the bottom, whatever height it wraps to.
  new ResizeObserver(([e]) => document.documentElement.style.setProperty('--req-bar-h', `${Math.ceil(e.target.getBoundingClientRect().height)}px`)).observe($('.req-bar'));
  window.addEventListener('beforeunload', (e) => { if (isDirty()) e.preventDefault(); });
}

async function init() {
  wireUp();
  onPrefs(() => { renderSources(); setNotes?.update(); });
  loadPrefs();
  watchUnit();
  setNotes = notesPanel($('#set-notes'), () => (setName && sets.some((s) => s.name === setName) ? { kind: 'eqset', name: setName, title: `Notes on “${setName}”` } : null));
  const q = new URLSearchParams(location.search);
  const [st, gs] = await Promise.all([
    api('/api/measure').catch((e) => { say(`Measurements unavailable: ${e.message}`); return { measurements: [] }; }),
    api('/api/measure-groups').catch(() => ({ groups: [] })),
    loadSets(),
    loadTargets(),
    api('/api/peq/limits').then((l) => { limits = l; }).catch((e) => say(`Band limits unavailable: ${e.message}`)),
  ]);
  list = st.measurements || [];
  takes = takeNumbers(list);
  groups = gs.groups || [];
  // What the response is read from: a group in the address, single sweeps named in it, else the newest design
  // group, else the newest seat sweeps.
  const qL = q.get('left'), qR = q.get('right'), qG = q.get('group');
  for (const side of ['L', 'R']) {
    const id = side === 'L' ? qL : qR;
    meas[side] = (id && byId(id) ? id : null) || defaultFor(side);
  }
  const named = qG && groupFor(qG);
  const latest = latestDesignGroup(groups, list);
  if (named || (!qL && !qR && latest)) { mode = 'group'; groupName = (named || latest).name; }
  const first = mode === 'group' ? null : byId(meas.L) || byId(meas.R);
  smoothN = [3, 6, 12, 24].includes(Number(q.get('smooth'))) ? Number(q.get('smooth')) : first && subjectOf(first) !== 'seat' ? 12 : 6;
  renderSmooth();
  renderMode();
  renderMeasSelects();
  // The bands: a set named in the address, else the unit's (once it has said what they are), else none.
  const named2 = q.get('set');
  if (named2 && sets.some((s) => s.name === named2)) {
    setBands(sets.find((x) => x.name === named2).bands, `set “${named2}”`);
    setName = named2;
    $('#set-name').value = named2;
    sourceValue = `set:${named2}`;
    applySetTarget(sets.find((x) => x.name === named2));
  } else {
    if (named2) say(`No EQ set named “${named2}”`);
    await Promise.race([firstState, new Promise((r) => setTimeout(r, 3000))]);
    if (unit && unit.connected && !unit.blind) {
      setBands(unit.peqOff ? [] : unit.peq || [], unit.peqOff ? 'the unit’s EQ (switched off, so no bands)' : 'the unit’s EQ');
      const match = !unit.peqOff && sets.find((s) => bandDiff(s.bands, unit.peq || []).length === 0 && s.bands.length === (unit.peq || []).length);
      if (match) { setName = match.name; $('#set-name').value = `${match.name} v2`; origin = `set “${match.name}” (on the unit)`; applySetTarget(match); }
      sourceValue = 'unit';
    } else {
      setBands([], unit && unit.blind ? 'no bands (the unit’s EQ is hidden during a blind test)' : 'no bands (the unit is not connected)');
      sourceValue = 'empty';
    }
  }
  renderSources();
  $('#source').value = sourceValue;
  setNotes.update();
  renderSub();
  document.body.dataset.ready = '1';
  loadResponses();
}

init();
