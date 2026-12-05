// Tune 3 · Validate: did the fix land? Top to bottom: what is validated (what plays now, or a profile and EQ set
// picked, switched to for the measurement and put back after), the target (the curve that EQ set was designed to,
// else any preset) with its tolerance, Measure now (the seat, both speakers through the streamer, with the Tune
// wizard's microphone list and its measuring engine: micrec.js, tuneflow.js TuneRun.validation, tunerun.js), the
// result in plain words per side against that target, "More detail" (the full report: overlays, every band, decay,
// pre-ringing), past validations as cards, and the earlier way in, picking stored measurements. Every report is
// GET /api/validate; the address carries its query, and every key verify.html took still works.

import { $, $$, request, toast, setBlocked } from './ds.js';
import { displayName, eqStatus, fmtWhen, minus, plural, setLabel, targetShort } from './format.js';
import { pick, optionText, takeNumbers, purposeOf, latestValidationGroup, latestDesignGroup, labelOf, playsNow, storeVerdict, sideClass } from './measlib.js';
import { loadPrefs, favFirst, starred } from './prefs.js';
import { refreshSteps } from './shell.js';
import { TuneRun, stamp, stoppedError } from './tuneflow.js';
import { RunView, POSITIONS } from './tunerun.js';
import { Recorder, SWEEP, canRecord, encodeWAV, base64, recordFromStreamer, autoMeasureBody, MicPicker } from './micrec.js';
import { DEFAULT_TOL, validationRuns, runQuery, scoreOf, takeName, playText, targetFor, freshness, eqOfContext } from './validlib.js';

const LEVEL_KEY = 'odx.validate.level'; // the last level a validation measured well at: {db, at}
const signed = (v, d = 1) => { const s = v.toFixed(d); return Number(s) === 0 ? (0).toFixed(d) : (v > 0 ? '+' : '') + minus(s); };
const esc = (s) => String(s ?? '').replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);
const hzText = (hz) => (hz >= 1000 ? `${+(hz / 1000).toFixed(2)} kHz` : `${+hz.toFixed(1)} Hz`);
const fLabel = (f) => (f >= 1000 ? `${+(f / 1000).toFixed(2)}k` : String(Math.round(f * 10) / 10));
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
// A report's parts: each side, and LR, both speakers together (a live measurement's sum), checked apart.
const PARTS = ['L', 'R', 'LR'];
const PART_WORD = { L: 'Left', R: 'Right', LR: 'Both speakers' };
const partWord = (ch) => PART_WORD[ch] || ch;
/** Every validation measurement a report checked, whichever part. */
const reportIds = (r) => [...(r.validation.left || []), ...(r.validation.right || []), ...(r.validation.both || [])];

async function api(method, path, body, opts) {
  const r = await request(method, path, body, opts);
  if (r.error) throw new Error(r.error);
  return r.data;
}

let report = null; // the last /api/validate answer
let side = 'L';
let tab = 'target';
let state = null; // the snapshot, kept current by /api/events
let groups = [];
let sets = [];
let measurements = [];
let presets = []; // GET /api/roomeq/targets
let cals = [];
let maxSweepDb = -20;
let takes = new Map();
let runs = []; // past validations (validlib.validationRuns)
const scores = new Map(); // run id → scoreOf(its report)
const extra = new Map(); // query parameters the form has no field for (smooth, bypassed, preRingGuardMs), kept as given

// What is validated: null = what plays now, else {profile, eq: 'set:<name>' | 'off'}.
let play = null;
let targetTouched = false; // the target was picked by hand: a new choice of EQ set leaves it alone

// ---- loading ----------------------------------------------------------------------------------------------------

async function loadMeta() {
  const [st, gr, es, ms, tg, cl] = await Promise.all([
    request('GET', '/api/state'), request('GET', '/api/measure-groups'), request('GET', '/api/peq/sets'), request('GET', '/api/measure'),
    request('GET', '/api/roomeq/targets'), request('GET', '/api/mic/cal'), loadPrefs(),
  ]);
  state = st.data || state;
  groups = gr.data?.groups || [];
  sets = es.data?.sets || [];
  measurements = ms.data?.measurements || [];
  if (ms.data && Number.isFinite(ms.data.maxSweepDb)) maxSweepDb = ms.data.maxSweepDb;
  presets = tg.data?.presets || presets;
  cals = cl.data?.cals || [];
  takes = takeNumbers(measurements);
  runs = validationRuns(measurements, groups);
  if (ms.error) toast(`The measurements could not be read: ${ms.error}`);
}

const byId = (id) => measurements.find((m) => m.id === id);
const groupPurpose = (g) => {
  const ps = [...g.left, ...g.right].map((id) => byId(id)).filter(Boolean).map(purposeOf);
  if (!ps.length) return '';
  return ps.every((p) => p === 'validation') ? 'validation' : ps.every((p) => p === 'design') ? 'design' : 'mixed';
};
const groupAt = (g) => g.at || [...g.left, ...g.right].map((id) => byId(id)?.at).filter(Boolean).sort().pop() || '';
const groupText = (g, kind) => {
  const n = Math.max(g.left.length, g.right.length);
  const when = groupAt(g) ? ` · ${fmtWhen(groupAt(g))}` : '';
  const missing = g.missing?.length ? ' · sweeps missing' : '';
  return `${kind ? `${kind} · ` : ''}${g.name} · ${plural(n, 'position')}${when}${missing}`;
};

function option(sel, value, text) {
  const o = new Option(text, value);
  sel.append(o);
  return o;
}

function fillGroups(sel, primary, primaryKind, none) {
  sel.textContent = '';
  if (none) option(sel, '', none);
  const sorted = [...groups].sort((a, b) => (groupAt(a) < groupAt(b) ? 1 : -1));
  const main = sorted.filter((g) => groupPurpose(g) === primary);
  const rest = sorted.filter((g) => groupPurpose(g) !== primary);
  for (const g of main) option(sel, `g:${g.name}`, groupText(g, primaryKind));
  if (rest.length) {
    const og = document.createElement('optgroup');
    og.label = 'Other groups';
    for (const g of rest) og.append(new Option(groupText(g), `g:${g.name}`));
    sel.append(og);
  }
  option(sel, 'pick', 'Pick sweeps…');
}

function fillSweeps(sel, list, none) {
  sel.textContent = '';
  option(sel, '', none);
  for (const m of list) option(sel, m.id, optionText(m, takes));
}

/** Selects value in sel, adding an option for it (an ID list or a name no list offers) when it has none. */
function ensure(sel, value, text) {
  if (value === null || value === undefined) return;
  if (![...sel.options].some((o) => o.value === value)) option(sel, value, text || value);
  sel.value = value;
}

const idsText = (ids) => {
  const list = ids.split(',').filter(Boolean);
  if (list.length === 1) return byId(list[0]) ? optionText(byId(list[0]), takes) : list[0];
  return `${list.length} sweeps: ${list.map((id) => (byId(id) ? labelOf(byId(id), takes) : id)).join(', ')}`;
};

function buildForm() {
  fillGroups($('#vf-after'), 'validation', 'Validation', null);
  fillGroups($('#vf-design'), 'design', '', 'None: no prediction, no before');
  for (const [sel, s] of [['#vf-left', 'L'], ['#vf-right', 'R'], ['#vf-both', 'LR']]) fillSweeps($(sel), pick(measurements, { subject: 'seat', side: s, purpose: 'validation' }), 'None');
  for (const [sel, s] of [['#vf-dleft', 'L'], ['#vf-dright', 'R']]) fillSweeps($(sel), pick(measurements, { subject: 'seat', side: s, purpose: 'design' }), 'None');
  for (const [sel, s] of [['#vf-spkl', 'L'], ['#vf-spkr', 'R']]) fillSweeps($(sel), pick(measurements, { subject: 'speaker', side: s }), 'None');
  const profiles = favFirst(((state && state.profiles) || []).map((p) => p.name), 'profile');
  for (const p of profiles) option($('#vf-profile'), p, starred('profile', p, displayName(p)));
  for (const s of favFirst(sets, 'eqset', (x) => x.name)) option($('#vf-eq'), s.name, starred('eqset', s.name, `Set: ${setLabel(s)}`));
}

function renderPick() {
  $('#vf-pick').hidden = $('#vf-after').value !== 'pick';
  $('#vf-dpick').hidden = $('#vf-design').value !== 'pick';
  $('#vf-tolrow').hidden = $('#vf-tolpick').value !== 'custom';
}

// ---- 1. what is validated --------------------------------------------------------------------------------------

const setNamed = (name) => sets.find((s) => s.name === name) || null;

/** What a measurement would play: {profile, bypassed, eq: eqStatus-like}. */
function chosenPlay() {
  if (!play) return { profile: state && state.profile, bypassed: !!(state && state.bypassed), eq: eqStatus(state, sets) };
  return { profile: play.profile, bypassed: false, eq: play.eq === 'off' ? { kind: 'off', bands: 0, text: 'Off' } : { kind: 'set', name: play.eq.slice(4), text: play.eq.slice(4) } };
}

/** What is validated, as freshness() compares it: {profile, bypassed, peq, eq}. */
function validatedNow() {
  const p = chosenPlay();
  const peq = !play ? (state && state.peq) || [] : p.eq.kind === 'set' ? (setNamed(p.eq.name) || {}).bands || [] : [];
  return { profile: p.profile, bypassed: p.bypassed, peq, eq: p.eq };
}

/** The target chosen, by its id (a set's own target by that target's id). */
function chosenTargetId() {
  const v = $('#vf-target').value;
  if (v.startsWith('set:')) { const s = setNamed(v.slice(4)); return (s && s.target && s.target.id) || 'default'; }
  return v || 'default';
}

/** The EQ set validated (the one picked, or the one the unit's bands match), or null. */
function chosenSet() {
  const e = chosenPlay().eq;
  return e.kind === 'set' ? setNamed(e.name) : null;
}

function renderWhat() {
  const p = chosenPlay();
  const chip = (lbl, val) => `<span class="chip"><span>${esc(lbl)}</span><strong>${esc(val)}</strong></span>`;
  const eqText = p.eq.kind === 'set' ? setLabel(setNamed(p.eq.name)) || p.eq.name : p.eq.kind === 'off' || p.eq.kind === 'none' ? 'EQ off' : p.eq.text;
  $('#vf-what-chips').innerHTML = !state || !state.connected ? chip('Unit', 'not connected')
    : chip('Profile', `${displayName(p.profile || '') || '–'}${p.bypassed ? ' (bypassed)' : ''}`) + chip('EQ', eqText);
  $('#vf-what-note').textContent = play ? 'Picked: measuring switches to these and puts back what plays now afterwards.'
    : p.eq.kind === 'hidden' ? 'A blind comparison is running: what plays stays hidden until it ends.' : 'What plays now.';
  $('#vf-pick-other').hidden = !!play;
  $('#vf-other').hidden = !play;
  $('#vf-pick-other').setAttribute('aria-expanded', String(!!play));
}

function fillPlayPickers() {
  const prof = $('#vf-play-profile');
  prof.textContent = '';
  for (const p of favFirst(((state && state.profiles) || []).map((x) => x.name), 'profile')) option(prof, p, starred('profile', p, displayName(p)));
  const eq = $('#vf-play-eq');
  eq.textContent = '';
  for (const s of favFirst(sets, 'eqset', (x) => x.name)) option(eq, `set:${s.name}`, starred('eqset', s.name, setLabel(s)));
  option(eq, 'off', 'EQ off');
  if (play) { prof.value = play.profile; eq.value = play.eq; }
}

function pickOther() {
  const p = chosenPlay();
  const eq = p.eq.kind === 'set' ? `set:${p.eq.name}` : sets.length ? `set:${sets[0].name}` : 'off';
  play = { profile: p.profile || ((state && state.profiles) || [])[0]?.name || '', eq: p.eq.kind === 'off' || p.eq.kind === 'none' ? 'off' : eq };
  fillPlayPickers();
  whatChanged();
}

function whatChanged() {
  renderWhat();
  if (!targetTouched) selectDefaultTarget();
  renderGo();
  renderFreshness();
}

// ---- 2. target -------------------------------------------------------------------------------------------------

const presetName = (id) => (presets.find((p) => p.id === id) || { name: id }).name;

/** The target list: the validated set's own target first (when it has one), then every preset. */
function fillTargets(extraSet) {
  const sel = $('#vf-target');
  const keep = sel.value;
  sel.textContent = '';
  const own = [chosenSet(), extraSet && setNamed(extraSet)].filter((s, i, a) => s && s.target && a.indexOf(s) === i);
  for (const s of own) option(sel, `set:${s.name}`, `${s.target.name}: what “${setLabel(s)}” was designed to${s.target.inferred ? ' (from its name)' : ''}`);
  for (const p of presets) option(sel, p.id, p.name);
  if (![...sel.options].some((o) => o.value === 'default')) option(sel, 'default', 'Default room gain');
  if ([...sel.options].some((o) => o.value === keep)) sel.value = keep;
}

function selectDefaultTarget() {
  fillTargets();
  const t = targetFor(chosenSet());
  $('#vf-target').value = t.value === 'set' ? `set:${chosenSet().name}` : 'default';
  renderTargetWhy();
}

function renderTargetWhy() {
  const v = $('#vf-target').value;
  let text;
  if (v.startsWith('set:')) text = `${targetFor(setNamed(v.slice(4))).why[0].toUpperCase()}${targetFor(setNamed(v.slice(4))).why.slice(1)}.`;
  else if (targetTouched) text = 'Picked by you.';
  else text = `The default: ${targetFor(chosenSet()).why}.`;
  $('#vf-target-why').textContent = text;
}

/** The target part of a report query. */
function targetQuery() {
  const v = $('#vf-target').value;
  if (v.startsWith('set:')) return [['targetSet', v.slice(4)]];
  if (v && v !== 'default') return [['target', v]];
  return [];
}

/** The target a measurement records in its context: {id, name, set?}. */
function targetContext() {
  const v = $('#vf-target').value;
  if (v.startsWith('set:')) {
    const s = setNamed(v.slice(4));
    return s && s.target ? { id: s.target.id, ...(s.target.id === 'custom' ? { name: s.target.name } : {}), set: s.name } : { id: 'default' };
  }
  return { id: v || 'default' };
}

/** Selects the target a report query names (target=, targetSet=, else the default). */
function selectTargetFrom(q, touch = true) {
  if (q.get('targetSet')) {
    fillTargets(q.get('targetSet'));
    ensure($('#vf-target'), `set:${q.get('targetSet')}`, `What “${q.get('targetSet')}” was designed to`);
  } else {
    fillTargets();
    ensure($('#vf-target'), q.get('target') || 'default', presetName(q.get('target') || 'default'));
  }
  if (touch) targetTouched = true;
  renderTargetWhy();
}

// ---- the address carries the state --------------------------------------------------------------------------------

const FIELDS = [['speakerLeft', '#vf-spkl'], ['speakerRight', '#vf-spkr']];
const NUMS = [['roomGainDb', '#vf-gain'], ['kneeHz', '#vf-knee'], ['tiltDbPerOct', '#vf-tilt']];

/** Puts the address's report query into the form and the target; returns whether it asks for a report. */
function applyURL(touch = true) {
  const q = new URLSearchParams(location.search);
  if (q.get('group')) ensure($('#vf-after'), `g:${q.get('group')}`, q.get('group'));
  else if (q.get('left') || q.get('right') || q.get('both')) {
    $('#vf-after').value = 'pick';
    ensure($('#vf-left'), q.get('left') || '', q.get('left') ? idsText(q.get('left')) : 'None');
    ensure($('#vf-right'), q.get('right') || '', q.get('right') ? idsText(q.get('right')) : 'None');
  }
  ensure($('#vf-both'), q.get('both') || '', q.get('both') ? idsText(q.get('both')) : 'None');
  const asksReport = Boolean(q.get('group') || q.get('left') || q.get('right') || q.get('both'));
  if (q.get('designGroup')) ensure($('#vf-design'), `g:${q.get('designGroup')}`, q.get('designGroup'));
  else if (q.get('designLeft') || q.get('designRight')) {
    $('#vf-design').value = 'pick';
    if (q.get('designLeft')) ensure($('#vf-dleft'), q.get('designLeft'), idsText(q.get('designLeft')));
    if (q.get('designRight')) ensure($('#vf-dright'), q.get('designRight'), idsText(q.get('designRight')));
  } else $('#vf-design').value = '';
  for (const [k, sel] of FIELDS) { if (q.get(k)) ensure($(sel), q.get(k), idsText(q.get(k))); else $(sel).value = ''; }
  for (const [k, sel] of NUMS) $(sel).value = q.get(k) ?? '';
  if (q.get('profile') !== null) ensure($('#vf-profile'), q.get('profile'), displayName(q.get('profile')));
  else $('#vf-profile').value = '';
  if (q.get('eq') !== null) ensure($('#vf-eq'), q.get('eq'), `Set: ${q.get('eq')}`);
  else $('#vf-eq').value = 'context';
  $('#vf-simulate').checked = q.get('simulateEq') === 'true';
  $('#vf-prering').value = q.get('preRingLimitDb') ?? '-25';
  const tol = q.get('tol') || DEFAULT_TOL;
  if ([...$('#vf-tolpick').options].some((o) => o.value === tol)) $('#vf-tolpick').value = tol;
  else { $('#vf-tolpick').value = 'custom'; $('#vf-tol').value = tol; }
  extra.clear();
  for (const k of ['smooth', 'bypassed', 'preRingGuardMs', 'fullTol']) if (q.get(k) !== null) extra.set(k, q.get(k));
  if (q.get('target') || q.get('targetSet')) selectTargetFrom(q, touch);
  const detailed = FIELDS.some(([k]) => q.get(k)) || NUMS.some(([k]) => q.get(k) !== null) || q.get('eq') || q.get('simulateEq') || q.get('preRingLimitDb');
  if (detailed) $('#vf-more').open = true;
  if (detailed || q.get('designGroup') || q.get('designLeft') || q.get('designRight') || q.get('profile')) $('#vf-earlier').open = true;
  return asksReport;
}

/** Without a request in the address: the newest validation group (else the newest validation sweeps), and the
 *  newest design group, read against the target that run recorded. Returns whether there is anything to check. */
function prefill() {
  const dg = latestDesignGroup(groups, measurements);
  if (dg) $('#vf-design').value = `g:${dg.name}`;
  // The newest validation of what plays now; else the newest of any, which the result then says is out of date.
  const now = validatedNow();
  const mine = runs.find((r) => playsNow(newestCtx(r), { profile: now.profile, bypassed: now.bypassed, peq: now.peq }, now.eq));
  if (mine) {
    const q = runQuery(mine, sets);
    if (q.get('group')) $('#vf-after').value = `g:${q.get('group')}`;
    else {
      $('#vf-after').value = 'pick';
      ensure($('#vf-left'), q.get('left') || '', q.get('left') ? idsText(q.get('left')) : 'None');
      ensure($('#vf-right'), q.get('right') || '', q.get('right') ? idsText(q.get('right')) : 'None');
      ensure($('#vf-both'), q.get('both') || '', q.get('both') ? idsText(q.get('both')) : 'None');
    }
    if (q.get('target') || q.get('targetSet')) selectTargetFrom(q, false);
    return true;
  }
  const vg = latestValidationGroup(groups, measurements);
  let run = null;
  if (vg) {
    $('#vf-after').value = `g:${vg.name}`;
    run = runs.find((r) => r.group === vg.name || [...vg.left, ...vg.right].some((id) => r.left.includes(id) || r.right.includes(id)));
  } else {
    const l = pick(measurements, { subject: 'seat', side: 'L', purpose: 'validation' })[0];
    const r = pick(measurements, { subject: 'seat', side: 'R', purpose: 'validation' })[0];
    if (!l && !r) return false;
    $('#vf-after').value = 'pick';
    if (l) $('#vf-left').value = l.id;
    if (r) $('#vf-right').value = r.id;
    run = runs.find((x) => (l && x.left.includes(l.id)) || (r && x.right.includes(r.id)));
  }
  if (run) {
    const q = runQuery(run, sets);
    if (q.get('target') || q.get('targetSet')) selectTargetFrom(q, false);
  }
  return true;
}

/** The context a run's newest measurement recorded. */
function newestCtx(run) {
  return [...run.left, ...run.right, ...(run.both || [])].map(byId).filter(Boolean).sort((a, b) => (a.at < b.at ? 1 : -1))[0]?.context || null;
}

function syncURL(q) {
  const s = new URLSearchParams(q).toString();
  history.replaceState(null, '', `${location.pathname}${s ? `?${s}` : ''}`);
}

function reportQuery() {
  const q = [];
  const add = (k, v) => { if (v !== undefined && v !== null && String(v).trim() !== '') q.push([k, String(v).trim()]); };
  const after = $('#vf-after').value;
  if (after.startsWith('g:')) add('group', after.slice(2));
  else if (after === 'pick') { add('left', $('#vf-left').value); add('right', $('#vf-right').value); add('both', $('#vf-both').value); }
  const design = $('#vf-design').value;
  if (design.startsWith('g:')) add('designGroup', design.slice(2));
  else if (design === 'pick') { add('designLeft', $('#vf-dleft').value); add('designRight', $('#vf-dright').value); }
  add('profile', $('#vf-profile').value);
  if ($('#vf-eq').value !== 'context') add('eq', $('#vf-eq').value);
  if ($('#vf-simulate').checked) add('simulateEq', 'true');
  const tol = $('#vf-tolpick').value === 'custom' ? $('#vf-tol').value.replace(/\s+/g, '') : $('#vf-tolpick').value;
  if (tol && tol !== DEFAULT_TOL) add('tol', tol);
  for (const [k, v] of targetQuery()) add(k, v);
  for (const [k, sel] of FIELDS) add(k, $(sel).value);
  for (const [k, sel] of NUMS) add(k, $(sel).value);
  if ($('#vf-prering').value !== '' && Number($('#vf-prering').value) !== -25) add('preRingLimitDb', $('#vf-prering').value);
  for (const [k, v] of extra) add(k, v);
  return q;
}

/** Opens a report by its query (a past validation, a run just measured): the address, the form, then the report. */
async function openReport(q) {
  syncURL(q);
  targetTouched = false;
  applyURL(false);
  if (!q.get('target') && !q.get('targetSet')) { fillTargets(); $('#vf-target').value = 'default'; renderTargetWhy(); }
  renderPick();
  await runReport();
}

// ---- report -----------------------------------------------------------------------------------------------------

let runToken = 0;

async function runReport(ev) {
  if (ev) ev.preventDefault();
  const q = reportQuery();
  if (!q.some(([k]) => k === 'group' || k === 'left' || k === 'right' || k === 'both')) {
    toast('Choose the measurements taken after the fix: a group, or a sweep per side (or both together).', { key: 'vf' });
    return;
  }
  syncURL(q);
  const token = ++runToken;
  $('#vf-stage').textContent = 'Checking…';
  $('#vf-run').disabled = true;
  const qs = new URLSearchParams(q).toString();
  document.body.dataset.report = qs; // the query of the report shown, for whoever reads the page
  const r = await request('GET', `/api/validate?${qs}`);
  if (token !== runToken) return;
  $('#vf-run').disabled = false;
  $('#vf-stage').textContent = '';
  if (r.error) {
    $('#vf-stage').textContent = `Not checked: ${r.error}`;
    toast(`Not checked: ${r.error}`, { key: 'vf' });
    return;
  }
  report = r.data;
  side = report.sides.some((s) => s.channel === side) ? side : report.sides[0].channel;
  render();
}

const cur = () => report && report.sides.find((s) => s.channel === side);
const eqLabel = (src) => ({ context: 'as measured', unit: "the unit's now", off: 'none' })[src] || `set ${src}`;

function render() {
  const r = report;
  storeVerdict(reportIds(r), r.pass); // Tune's step 3 reads it
  refreshSteps();
  document.body.dataset.empty = 'false';
  $('#vf-none').hidden = true;
  $('#vf-verdict').dataset.pass = String(r.pass);
  $('#vf-verdict').textContent = r.summary[0];
  const prof = r.profile.name ? `profile ${displayName(r.profile.name)}${r.profile.applied ? '' : ' (its filter is not in the prediction)'}` : 'no profile filter';
  $('#res-h').textContent = r.validation.group ? `Validation of “${r.validation.group}”` : 'Result';
  $('#vf-lines').innerHTML = r.summary.slice(1).map((l) => `<li>${esc(l)}</li>`).join('') + `<li>Checked against ${esc(prof)} and ${plural(r.eq.bands.length, 'EQ band')} (${esc(eqLabel(r.eq.source))}).</li>`;
  $('#vf-notes').innerHTML = (r.notes || []).map((n) => `<li>${esc(n)}</li>`).join('');
  $('#vf-side').hidden = r.sides.length < 2;
  for (const b of $$('#vf-side button')) {
    b.hidden = !r.sides.some((s) => s.channel === b.dataset.side);
    b.setAttribute('aria-pressed', String(b.dataset.side === side));
  }
  const lrPair = ['L', 'R'].every((ch) => r.sides.some((s) => s.channel === ch)); // left against right needs both sides
  $('#tab-lr').disabled = !lrPair;
  const s = cur();
  $('#tab-predicted').disabled = !s.predicted;
  $('#tab-before').disabled = !s.before;
  if ((tab === 'predicted' && !s.predicted) || (tab === 'before' && !s.before) || (tab === 'lr' && !lrPair)) tab = 'target';
  renderAnswer();
  renderTiles();
  renderTabs();
  draw();
  renderLamps();
  renderBands();
  renderDecay();
  renderStep();
}

// ---- the answer, plain language first ---------------------------------------------------------------------------

/** The members' playback context, in words: what played when the validation measurements were taken. */
function playedOf(r) {
  const c = reportCtx(r);
  if (!c) return '';
  const eq = eqOfContext(c);
  return playText({ profile: c.profile, eq }, sets);
}

/** The context the report's newest validation measurement recorded, or null. */
const reportCtx = (r) => reportIds(r).map(byId).filter((m) => m && m.context)
  .sort((a, b) => (a.at < b.at ? 1 : -1))[0]?.context || null;

/** When the report's measurements were taken (the newest), or ''. */
const reportWhen = (r) => reportIds(r).map((id) => byId(id)?.at).filter(Boolean).sort().pop() || '';

/** The report's target in a word or two: "Harman", "Default". */
const targetWord = (t) => (t && (targetShort(t) || t.name)) || 'Default';

/**
 * Whether the result shown is of what is validated now (profile, EQ, target): if not, it says what it was for and
 * when, with Measure now; the verdict is greyed.
 */
function renderFreshness() {
  const r = report;
  if (!r) return;
  const f = freshness(reportCtx(r), r.target, validatedNow(), chosenTargetId());
  $('#vf-stale').hidden = f.current;
  $('#vf-answer-verdict').dataset.stale = String(!f.current);
  if (f.current) return;
  const played = playedOf(r);
  const when = reportWhen(r);
  const why = f.reasons.map((x) => x.replace(/ plays$/, ' plays now')).join('; ');
  $('#vf-stale-text').textContent = `Out of date: this result is for ${played || 'measurements that do not say what played'}, against ${targetWord(r.target)}${when ? `, ${fmtWhen(when)}` : ''}. ${why[0].toUpperCase()}${why.slice(1)}.`;
}

/** The scored range in words, and where it starts when that is the speakers' roll-off. */
function scoredText(r) {
  const ts = r.tolerances;
  const range = ts.length === 1 ? `${ts[0].lowHz}–${ts[0].highHz} Hz at ±${ts[0].db} dB` : 'over the ranges asked for';
  const ro = r.rollOff && r.rollOff.fromHz ? `, from where the speakers roll off (${Math.round(r.rollOff.hz)} Hz)` : '';
  return `Scored ${range} per third octave${ro}.`;
}

function renderAnswer() {
  const r = report;
  $('#vf-answer').hidden = false;
  const when = reportWhen(r);
  $('#answer-h').textContent = `Result${when ? ` · ${fmtWhen(when)}` : ''}`;
  const played = playedOf(r);
  const tgt = r.target && r.target.name ? `${r.target.name}${r.target.inferred ? ' (read from the set\'s name)' : ''}` : 'Default room gain';
  $('#vf-answer-context').textContent = `${played ? `Played: ${played}. ` : ''}Target: ${tgt}. ${scoredText(r)}`;
  $('#vf-lg-below').hidden = !(r.belowTolerances && r.belowTolerances.length);
  renderFreshness();
  $('#vf-answer-verdict').dataset.pass = String(r.pass);
  $('#vf-answer-verdict').textContent = r.summary[0];
  for (const ch of PARTS) {
    const s = r.sides.find((x) => x.channel === ch);
    $(`#vf-fig-${ch}`).hidden = !s;
    if (!s) continue;
    const word = partWord(ch);
    $(`#vf-score-${ch}`).textContent = r.summary.find((l) => l.startsWith(`${word}: `)) || '';
    $(`#vf-score-${ch}`).dataset.pass = String(s.pass);
    $(`#vf-full-${ch}`).textContent = r.summary.find((l) => l.startsWith(`${word}, full range`)) || '';
    const below = r.summary.find((l) => l.startsWith(`${word}, below the speakers' range`)) || '';
    $(`#vf-below-${ch}`).textContent = below;
    $(`#vf-below-${ch}`).hidden = !below;
    drawSide($(`#vf-res-${ch}`), s, r);
  }
}

// ---- the four tiles ----------------------------------------------------------------------------------------------

/** The tiles: share of bands within tolerance per side (and both together), the worst miss, the prediction error. */
export function tiles(r) {
  const out = {};
  for (const ch of PARTS) {
    const s = r.sides.find((x) => x.channel === ch);
    if (!s || !s.bands.length) { out[ch] = null; continue; }
    const pass = s.bands.filter((b) => b.pass).length;
    out[ch] = { pct: Math.round((100 * pass) / s.bands.length), pass, n: s.bands.length };
  }
  let worst = null;
  for (const s of r.sides) {
    for (const b of s.bands) {
      const over = Math.abs(b.deviationDb) - b.toleranceDb;
      if (!worst || over > worst.over) worst = { over, dev: b.deviationDb, hz: b.hz, side: s.channel, pass: b.pass };
    }
  }
  out.worst = worst;
  const errs = r.sides.flatMap((s) => (s.fullBands || s.bands).map((b) => b.errorDb)).filter((e) => Number.isFinite(e));
  out.rms = errs.length ? Math.sqrt(errs.reduce((a, e) => a + e * e, 0) / errs.length) : null;
  return out;
}

function setTile(id, big, small, st = '') {
  const t = $(id);
  t.querySelector('b').textContent = big;
  t.querySelector('small').textContent = small;
  t.dataset.state = st;
}

function renderTiles() {
  const t = tiles(report);
  $('#tile-lr').hidden = !report.sides.some((s) => s.channel === 'LR');
  for (const [ch, id] of [['L', '#tile-l'], ['R', '#tile-r'], ['LR', '#tile-lr']]) {
    const v = t[ch];
    if (!v) setTile(id, '–', 'not measured');
    else setTile(id, `${v.pct}%`, `${v.pass} of ${v.n} third-octave bands`, v.pass === v.n ? 'pass' : 'fail');
  }
  const w = t.worst;
  if (w) setTile('#tile-worst', `${signed(w.dev)} dB`, `at ${hzText(w.hz)}, ${partWord(w.side).toLowerCase()}${w.pass ? ', within tolerance' : ''}`, w.pass ? 'pass' : 'fail');
  else setTile('#tile-worst', '–', 'no bands checked');
  if (t.rms === null) setTile('#tile-pred', '–', 'needs the measurements the fix was designed from');
  else setTile('#tile-pred', `${t.rms.toFixed(1)} dB rms`, 'measured against predicted');
}

// ---- plots -----------------------------------------------------------------------------------------------------

let W = 960, H = 360;
const PAD = { l: 44, r: 12, t: 10, b: 24 };
const svgNS = 'http://www.w3.org/2000/svg';
const el = (name, attrs = {}, text) => {
  const e = document.createElementNS(svgNS, name);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  if (text !== undefined) e.textContent = text;
  return e;
};
const LO = 20, HI = 20000;
const fx = (hz) => PAD.l + ((Math.log10(hz) - Math.log10(LO)) / (Math.log10(HI) - Math.log10(LO))) * (W - PAD.l - PAD.r);
const gridFreqs = [20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 20000];

function fit(svg) {
  const r = svg.getBoundingClientRect();
  if (r.width < 50 || r.height < 50) return;
  W = Math.round(r.width); H = Math.round(r.height);
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
}

function axes(svg, fy, dbs, freqs = gridFreqs) {
  const g = el('g', { class: 'grid' });
  for (const f of freqs) {
    g.append(el('line', { x1: fx(f), x2: fx(f), y1: PAD.t, y2: H - PAD.b }));
    g.append(el('text', { x: fx(f), y: H - 6, 'text-anchor': 'middle' }, fLabel(f)));
  }
  for (const d of dbs) {
    g.append(el('line', { x1: PAD.l, x2: W - PAD.r, y1: fy(d), y2: fy(d), class: d === 0 ? 'zero' : '' }));
    g.append(el('text', { x: PAD.l - 6, y: fy(d) + 4, 'text-anchor': 'end' }, d === 0 ? '0 dB' : signed(d, 0)));
  }
  svg.append(g);
}

function line(svg, hz, db, cls, fy, shift = 0) {
  const pts = [];
  hz.forEach((f, i) => { if (Number.isFinite(db[i])) pts.push(`${fx(f).toFixed(1)},${Math.max(PAD.t, Math.min(H - PAD.b, fy(db[i] + shift))).toFixed(1)}`); });
  if (pts.length > 1) svg.append(el('polyline', { class: cls, points: pts.join(' ') }));
}

function area(svg, hz, lo, hi, cls, fy) {
  const top = hz.map((f, i) => `${fx(f).toFixed(1)},${Math.max(PAD.t, fy(hi[i])).toFixed(1)}`);
  const bot = hz.map((f, i) => `${fx(f).toFixed(1)},${Math.min(H - PAD.b, fy(lo[i])).toFixed(1)}`).reverse();
  svg.append(el('polygon', { class: cls, points: [...top, ...bot].join(' ') }));
}

// The tolerance for a frequency by ranges; null outside them.
function tolIn(ts, hz) {
  for (let i = 0; i < ts.length; i++) {
    const last = i === ts.length - 1;
    if (hz >= ts[i].lowHz && (hz < ts[i].highHz || (last && hz <= ts[i].highHz))) return ts[i].db;
  }
  return null;
}
const tolAt = (hz) => tolIn(report.tolerances, hz);

function corridorOf(svg, s, ts, cls, fy) {
  const idx = s.hz.map((f, i) => i).filter((i) => tolIn(ts, s.hz[i]) !== null);
  if (!idx.length) return;
  const hz = idx.map((i) => s.hz[i]);
  area(svg, hz, idx.map((i) => s.target[i] - tolIn(ts, s.hz[i])), idx.map((i) => s.target[i] + tolIn(ts, s.hz[i])), cls, fy);
}

/** The frequencies under the speakers' roll-off, shaded: shown, not scored. */
function belowRange(svg, r) {
  const from = r.rollOff && r.rollOff.fromHz;
  if (!from) return;
  const x1 = fx(from * 2 ** (-1 / 6));
  svg.append(el('rect', { class: 'below-range', x: PAD.l, y: PAD.t, width: Math.max(0, x1 - PAD.l), height: H - PAD.t - PAD.b }));
}

/** One side's answer: the measured curve against the target, the scored range's corridor strong, the rest faint. */
function drawSide(svg, s, r) {
  svg.textContent = '';
  fit(svg);
  const span = 15;
  const fy = (db) => PAD.t + (1 - (db + span) / (2 * span)) * (H - PAD.t - PAD.b);
  axes(svg, fy, [-10, 0, 10], [20, 100, 500, 2000, 10000]);
  belowRange(svg, r);
  if (r.fullTolerances) corridorOf(svg, s, r.fullTolerances, 'corridor full', fy);
  corridorOf(svg, s, r.tolerances, 'corridor', fy);
  line(svg, s.hz, s.target, 'target', fy);
  line(svg, s.hz, s.measured, `trace ${sideClass(s.channel)}`, fy);
  for (const b of s.bands.filter((x) => !x.pass)) svg.append(el('circle', { class: 'fail-mark', cx: fx(b.hz), cy: Math.max(PAD.t + 4, Math.min(H - PAD.b - 4, fy(b.measuredDb))), r: 3.5 }));
}

function draw() {
  const svg = $('#vf-screen');
  svg.textContent = '';
  $('#vf-empty').hidden = Boolean(report);
  if (!report) return;
  fit(svg);
  const s = cur();
  const span = 18;
  const fy = (db) => PAD.t + (1 - (db + span) / (2 * span)) * (H - PAD.t - PAD.b);
  axes(svg, fy, [-15, -10, -5, 0, 5, 10, 15]);
  const legend = [];
  const corridor = () => {
    const idx = s.hz.map((f, i) => i).filter((i) => tolAt(s.hz[i]) !== null);
    if (idx.length) {
      const hz = idx.map((i) => s.hz[i]);
      area(svg, hz, idx.map((i) => s.target[i] - tolAt(s.hz[i])), idx.map((i) => s.target[i] + tolAt(s.hz[i])), 'corridor', fy);
    }
    line(svg, s.hz, s.target, 'target', fy);
  };
  const sw = sideClass(s.channel);
  const own = `trace ${sw}`;
  if (tab === 'target') {
    corridor();
    line(svg, s.hz, s.measured, own, fy);
    for (const b of s.bands.filter((x) => !x.pass)) svg.append(el('circle', { class: 'fail-mark', cx: fx(b.hz), cy: Math.max(PAD.t + 4, Math.min(H - PAD.b - 4, fy(b.measuredDb))), r: 3.5 }));
    legend.push([sw, `${partWord(s.channel)}, after: ${plural(s.members.length, 'position')}${s.simulated ? ', EQ simulated' : ''}`], ['corr', 'Target ± tolerance']);
  } else if (tab === 'predicted') {
    corridor();
    line(svg, s.hz, s.predicted, 'trace pred', fy);
    line(svg, s.hz, s.measured, own, fy);
    legend.push([sw, 'Measured'], ['pred', 'Predicted from the design measurements']);
  } else if (tab === 'before') {
    line(svg, s.hz, s.target, 'target', fy);
    line(svg, s.hz, s.before, 'trace before', fy);
    line(svg, s.hz, s.measured, own, fy);
    legend.push(['before', 'Before the fix (design measurements)'], [sw, 'After']);
  } else if (tab === 'lr') {
    const l = report.sides.find((x) => x.channel === 'L');
    const r = report.sides.find((x) => x.channel === 'R');
    line(svg, l.hz, l.measured, 'trace l', fy);
    line(svg, r.hz, r.measured, 'trace r', fy, r.levelDb - l.levelDb); // on the left side's scale: the balance shows
    legend.push(['l', 'Left'], ['r', `Right (${signed(r.levelDb - l.levelDb)} dB against left)`]);
  } else {
    area(svg, s.hz, s.min, s.max, `band ${sw}`, fy);
    for (const p of s.positions) line(svg, s.hz, p.db, `trace pos ${sw}`, fy);
    line(svg, s.hz, s.measured, own, fy);
    legend.push([sw, `Average of ${plural(s.positions.length, 'position')}; shaded: lowest to highest`]);
  }
  $('#vf-legend').innerHTML = legend.map(([c, t]) => `<li class="lg-${c}"><i></i>${esc(t)}</li>`).join('');
}

/** The bands the detail shows: the full range when the report has it, else the scored ones. */
const detailBands = (s) => (s.fullBands && s.fullBands.length ? s.fullBands : s.bands);

function renderLamps() {
  const s = cur();
  const w = $('#vf-screen').getBoundingClientRect().width || 960;
  const x = (hz) => PAD.l + ((Math.log10(hz) - Math.log10(LO)) / 3) * (w - PAD.l - PAD.r);
  $('#vf-lamps').innerHTML = detailBands(s).map((b) => `<li data-pass="${b.pass}" style="left:${((x(b.hz) / w) * 100).toFixed(2)}%" title="${esc(`${hzText(b.hz)}: ${signed(b.deviationDb)} dB against ±${b.toleranceDb}`)}"><span class="lamp"></span><span class="hz">${esc(fLabel(b.hz))}</span></li>`).join('');
}

function renderTabs() {
  for (const [id, t] of [['#tab-target', 'target'], ['#tab-predicted', 'predicted'], ['#tab-before', 'before'], ['#tab-lr', 'lr'], ['#tab-spread', 'spread']]) $(id).setAttribute('aria-selected', String(tab === t));
}

function renderBands() {
  const s = cur();
  const lr = new Map((report.lr || []).map((b) => [b.hz, b]));
  $('#vf-bands-side').textContent = `${s.channel === 'LR' ? 'Both speakers (L+R)' : `${partWord(s.channel)} side`}, relative to its level over ${report.target.refLowHz}–${report.target.refHighHz} Hz`;
  $('#vf-band-rows').innerHTML = detailBands(s).map((b) => {
    const d = lr.get(b.hz);
    const pred = b.predictedDb === undefined || b.predictedDb === null ? '<td class="na">–</td>' : `<td>${signed(b.predictedDb)}</td>`;
    const lrc = d ? `<td class="lr" data-pass="${d.pass}">${signed(d.diffDb)}</td>` : '<td class="na">–</td>';
    const under = !!(report.rollOff && report.rollOff.fromHz && b.hz < report.rollOff.fromHz);
    return `<tr data-pass="${b.pass}" data-below="${under}"${under ? ' title="Below the speakers\' range: shown, not scored"' : ''}><td>${esc(hzText(b.hz))}</td><td>${signed(b.measuredDb)}</td><td>${signed(b.targetDb)}</td><td class="dev">${signed(b.deviationDb)}</td><td>±${b.toleranceDb}</td>${pred}${lrc}</tr>`;
  }).join('');
}

function renderDecay() {
  const s = cur();
  $('#vf-decay-side').textContent = `(${s.channel === 'LR' ? 'both speakers' : s.channel === 'L' ? 'left' : 'right'} at the seat)`;
  const before = new Map(((s.decay.before && s.decay.before.bands) || []).map((b) => [b.hz, b]));
  const after = (s.decay.after && s.decay.after.bands) || [];
  const t = (b, k, rel) => (b && b[k] !== null && b[k] !== undefined ? `${b[k].toFixed(2)} s${b[rel] ? '' : ' *'}` : '–');
  $('#vf-decay-rows').innerHTML = after.map((a) => {
    const b = before.get(a.hz);
    return `<tr><td>${esc(hzText(a.hz))}</td><td>${t(b, 'edtS', 'edtReliable')}</td><td>${t(a, 'edtS', 'edtReliable')}</td><td>${t(b, 't20S', 't20Reliable')}</td><td>${t(a, 't20S', 't20Reliable')}</td></tr>`;
  }).join('') || '<tr><td colspan="5" class="na">No decay could be measured.</td></tr>';
}

function renderStep() {
  const svg = $('#vf-step-screen');
  svg.textContent = '';
  const p = cur().preRing;
  svg.closest('.plot').hidden = !p;
  if (!p) {
    $('#vf-prering-text').textContent = 'Choose a 1 m speaker sweep under Use earlier measurements › EQ, target parameters and pre-ringing to check the corrected speaker for ringing before the main impulse.';
    return;
  }
  const r = svg.getBoundingClientRect();
  const w = Math.round(r.width) || 480, h = Math.round(r.height) || 200;
  svg.setAttribute('viewBox', `0 0 ${w} ${h}`);
  const t0 = p.stepTimes[0], t1 = p.stepTimes[p.stepTimes.length - 1];
  const x = (t) => 36 + ((t - t0) / (t1 - t0)) * (w - 44);
  const y = (v) => 8 + (1 - (v + 1) / 2) * (h - 26);
  const g = el('g', { class: 'grid' });
  for (const v of [-1, 0, 1]) {
    g.append(el('line', { x1: 36, x2: w - 8, y1: y(v), y2: y(v), class: v === 0 ? 'zero' : '' }));
    g.append(el('text', { x: 30, y: y(v) + 4, 'text-anchor': 'end' }, minus(String(v))));
  }
  for (let t = Math.ceil(t0 / 5) * 5; t <= t1; t += 5) {
    g.append(el('line', { x1: x(t), x2: x(t), y1: 8, y2: h - 18 }));
    g.append(el('text', { x: x(t), y: h - 4, 'text-anchor': 'middle' }, `${minus(String(t))} ms`));
  }
  svg.append(g);
  svg.append(el('rect', { class: 'prewin', x: x(t0), y: 8, width: Math.max(0, x(-p.guardMs) - x(t0)), height: h - 26 }));
  svg.append(el('polyline', { class: `trace step ${side === 'L' ? 'l' : 'r'}`, points: p.stepTimes.map((t, i) => `${x(t).toFixed(1)},${y(p.step[i]).toFixed(1)}`).join(' ') }));
  const name = byId(p.id) ? labelOf(byId(p.id), takes) : p.id;
  const src = p.source === 'predicted' ? `Predicted: ${name} through the profile's filter` : `Measured: ${name}`;
  $('#vf-prering-text').textContent = `${src}. Energy before the peak ${signed(p.preEnergyDb, 1)} dB against the direct sound (limit ${minus(p.limitDb)} dB): ${p.pass ? 'within the limit' : 'over the limit'}. Largest excursion ahead ${signed(p.prePeakDb, 1)} dB, ${p.prePeakMs.toFixed(1)} ms before the peak. The shaded stretch is what counts as pre-ringing.`;
}

// ---- past validations -----------------------------------------------------------------------------------------------

const HISTORY_SHOWN = 12;
const HISTORY_SCORED = 6; // the newest ones get their score read (one report each)

function runPlayText(run) {
  const eq = eqOfContext(run);
  return playText({ profile: run.profile, eq }, sets);
}

function renderHistory() {
  const list = $('#vf-history-list');
  list.textContent = '';
  $('#vf-history-empty').hidden = runs.length > 0;
  for (const run of runs.slice(0, HISTORY_SHOWN)) {
    const li = document.createElement('li');
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'vf-run-card';
    b.dataset.run = run.id;
    const sc = scores.get(run.id);
    const pct = (x) => (x ? `${x.pct}%` : '–');
    const ok = (x) => (x ? x.pct === 100 : true);
    const lr = sc && sc.LR ? ` <i class="ch-dot lr"></i> ${pct(sc.LR)}` : '';
    const score = sc ? `<span class="vf-run-score" data-pass="${ok(sc.L) && ok(sc.R) && ok(sc.LR)}"><i class="ch-dot l"></i> ${pct(sc.L)} <i class="ch-dot r"></i> ${pct(sc.R)}${lr}</span>` : '<span class="vf-run-score hint small">Open to score</span>';
    const positions = Math.max(run.left.length, run.right.length, (run.both || []).length);
    b.innerHTML = `<span class="vf-run-when">${esc(fmtWhen(run.at))}</span>${score}`
      + `<span class="vf-run-what">${esc(runPlayText(run))}${run.bypassed ? ' (bypassed)' : ''}</span>`
      + `<span class="vf-run-meta">Target: ${esc(run.target ? run.target.name || presetName(run.target.id) : '—')} · ${plural(positions, 'position')}</span>`;
    b.addEventListener('click', () => openRun(run));
    li.append(b);
    list.append(li);
  }
}

async function openRun(run) {
  await openReport(runQuery(run, sets));
  if (report) scores.set(run.id, scoreOf(report));
  renderHistory();
  $('#vf-answer').scrollIntoView?.({ block: 'start', behavior: 'smooth' });
}

/** Reads the score of the newest past validations, one report at a time, after the page is up. */
async function scoreHistory() {
  for (const run of runs.slice(0, HISTORY_SCORED)) {
    if (scores.has(run.id)) continue;
    const r = await request('GET', `/api/validate?${runQuery(run, sets)}`);
    if (!r.error) scores.set(run.id, scoreOf(r.data));
  }
  renderHistory();
  document.body.dataset.historyScored = '1';
}

// ---- 3. measure now ---------------------------------------------------------------------------------------------

const recorder = new Recorder();
// The microphone: the one model Measure uses too (micrec.js MicPicker), so the last mic picked there is the one here.
const mic = new MicPicker({ request, recorder, onChange: () => renderMic(), fail: (t) => toast(t, { key: 'vf' }) });
let runner = null; // the TuneRun in progress
let browserTake = null; // the take recording in this browser: {cancelled, play}
let runGroup = '';
let micPrompt = null;
let runView = null;
let positions = 1;

function renderMic() {
  $('#vf-mic-where').textContent = mic.render($('#vf-device'));
  $('#vf-allow').hidden = !!mic.browserInputs || !canRecord();
  $('#vf-device').disabled = $('#vf-rescan').disabled = !!runner;
  renderGo();
}

function fillCals() {
  const sel = $('#vf-cal');
  const keep = sel.value;
  sel.textContent = '';
  option(sel, '', 'None');
  for (const c of cals) {
    const sens = c.sensFactorDb !== undefined && c.sensFactorDb !== null ? `, sens ${minus(c.sensFactorDb)} dB` : '';
    option(sel, c.id, `${c.serial || c.name} ${c.angle}°${sens}`);
  }
  // At the seat the mic points at the ceiling: its 90° file.
  const want = cals.find((c) => c.id === keep) || cals.find((c) => c.angle === 90) || cals[0];
  sel.value = want ? want.id : '';
}

function lastLevel() {
  try {
    const v = JSON.parse(localStorage.getItem(LEVEL_KEY) || 'null');
    return v && Number.isFinite(v.db) && v.db <= maxSweepDb ? v : null;
  } catch { return null; }
}

function fillLevels() {
  const sel = $('#vf-level');
  const keep = sel.value;
  sel.textContent = '';
  const last = lastLevel();
  if (last) option(sel, String(last.db), `${minus(last.db)} dB Master, the last good level (${fmtWhen(last.at).split(',')[0]})`);
  option(sel, 'find', 'Find it with short sweeps first');
  // After a run, the level it measured well at (a level found once need not be found again).
  sel.value = keep !== 'find' && [...sel.options].some((o) => o.value === keep) ? keep : sel.options[0].value;
}

/** Why Measure now cannot start, or null: {reason, fix?}. */
function goBlocker() {
  if (runner) return { reason: 'A measurement is running.' };
  if (!state || !state.connected) return { reason: 'The unit is not connected.' };
  if (state.blind) return { reason: 'A blind comparison is running: what plays stays hidden until it ends.' };
  if (state.activity) return { reason: `The gateway is busy: ${state.activity.title || state.activity.kind} (${state.activity.stage}).` };
  if (play && !play.profile) return { reason: 'Pick the profile to validate.' };
  // A mic on this device picked before opens with the click on Measure now; none picked: say how.
  if (!mic.choice) return canRecord() ? { reason: 'Pick the microphone that records.', fix: { label: 'Use this device\'s mic', onClick: () => mic.allow() } } : { reason: 'Pick the microphone that records.' };
  return null;
}

function renderGo() {
  const why = goBlocker();
  setBlocked($('#vf-go'), $('#vf-go-why'), runner ? null : why && why.reason, why && why.fix);
  $('#vf-go').disabled = !!why;
  $('#vf-go').hidden = !!runner;
  $('#vf-stop').hidden = !runner;
  for (const b of $$('#vf-positions button')) { b.setAttribute('aria-checked', String(Number(b.dataset.n) === positions)); b.disabled = !!runner; }
  for (const s of ['#vf-pick-other', '#vf-play-profile', '#vf-play-eq', '#vf-target', '#vf-level', '#vf-cal']) $(s).disabled = !!runner;
}

/** One take for the run: the gateway records it (a mic on its computer), or this browser does while the streamer plays. */
async function take(sideNow, name, { levelDb, seconds, run }) {
  const fields = { purpose: 'validation', subject: 'seat', tag: runGroup, target: targetContext(), run };
  const sweep = { ...SWEEP, seconds: seconds || SWEEP.seconds };
  if (mic.choice.where === 'browser') {
    const q = new URLSearchParams({ fs: '48000', from: String(sweep.from), to: String(sweep.to), seconds: String(sweep.seconds), level: String(sweep.levelDb), marker: 'true' });
    const desc = await api('GET', `/api/sweep?${q}`);
    const h = { cancelled: false };
    browserTake = h;
    try {
      const got = await recordFromStreamer(recorder, h, { desc, side: sideNow, levelDb }, { api, request, playing: (s) => runView.setPlaying(s) });
      if (!got) return null;
      const body = { name, channel: sideNow === 'L' ? -1 : -2, wav: base64(encodeWAV(got.samples, got.rate)), sweep: desc.params, play: got.play, device: mic.choice.label, ...fields };
      if ($('#vf-cal').value) body.cal = $('#vf-cal').value;
      return await api('POST', '/api/measure/recording', body);
    } finally {
      if (h.play) { h.play = null; request('POST', '/api/play/stop', {}); }
      recorder.discard();
      if (browserTake === h) browserTake = null;
    }
  }
  const body = autoMeasureBody({ side: sideNow, name, levelDb, sweep, cal: $('#vf-cal').value, device: mic.choice.name, fields });
  const r = await request('POST', '/api/measure/auto', body);
  if (r.error) {
    if (/stopped/.test(r.error)) return null;
    throw new Error(r.error);
  }
  return (r.data.measurements || [])[0] || null;
}

/** Waits for the mic at position i (positions after the first): the run view asks, Continue answers. */
function waitForMic(i) {
  runView.setPlan({ steps: Array.from({ length: positions }, (_, k) => ({ state: k < i ? 'done' : 'pending' })), cur: i });
  return new Promise((resolve, reject) => {
    micPrompt = { resolve, reject };
    $('#run-prompt').textContent = `Move the mic to position ${i + 1}: ${POSITIONS[i].label.toLowerCase()}, still pointing at the ceiling. Then continue.`;
    $('#run-prompt-box').hidden = false;
    runView.handle({ kind: 'note', text: `Waiting for the mic at position ${i + 1}` });
  });
}

function hidePrompt() { $('#run-prompt-box').hidden = true; }

async function measureNow() {
  const why = goBlocker();
  if (why) { toast(why.reason, { key: 'vf' }); return; }
  if (!(await mic.open())) return; // a mic on this device picked earlier opens now, on this click
  const p = chosenPlay();
  const spec = play ? { profile: play.profile, ...(play.eq === 'off' ? { off: true } : { set: play.eq.slice(4) }) } : null;
  runGroup = `validate ${stamp()}`;
  const levelDb = $('#vf-level').value === 'find' ? null : Number($('#vf-level').value);
  const flow = new TuneRun({ api, request, sleep, unit: () => state, maxSweep: () => maxSweepDb, take, emit: (ev) => runView.handle(ev) });
  runner = flow;
  $('#vf-run-view').hidden = false;
  $('#vf-run-status').textContent = '';
  runView.reset();
  runView.setPlan(positions > 1 ? { steps: Array.from({ length: positions }, () => ({ state: 'pending' })), cur: 0 } : { steps: [], cur: -1 });
  renderMic();
  try {
    const rep = await flow.validation({ group: runGroup, positions, levelDb, play: spec, nameFor: (s, i) => takeName(p, s, i, positions), waitForMic });
    try { localStorage.setItem(LEVEL_KEY, JSON.stringify({ db: rep.level, at: new Date().toISOString() })); } catch { /* private window */ }
    const back = rep.restoreFailed.length ? ` What played before could not all be put back: ${rep.restoreFailed.join('; ')}.` : '';
    runView.handle({ kind: 'end', ok: true, text: 'Done.' });
    $('#vf-run-status').textContent = `Measured at ${minus(rep.level)} dB Master.${back}`;
    if (back) toast(back.trim(), { key: 'vf-back', timeout: 15000 });
    const q = new URLSearchParams([['group', runGroup], ...targetQuery()]);
    const tol = $('#vf-tolpick').value === 'custom' ? $('#vf-tol').value.replace(/\s+/g, '') : $('#vf-tolpick').value;
    if (tol && tol !== DEFAULT_TOL) q.set('tol', tol);
    await loadMeta();
    resetForm();
    await openReport(q);
    const mine = runs.find((x) => x.tag === runGroup);
    if (mine && report) scores.set(mine.id, scoreOf(report)); // its card shows the score just read
    renderHistory();
    refreshSteps();
    $('#vf-answer').scrollIntoView?.({ block: 'start', behavior: 'smooth' });
  } catch (e) {
    const back = e.restoreFailed && e.restoreFailed.length ? ` What played before could not all be put back: ${e.restoreFailed.join('; ')}.` : play ? ' What played before is back.' : '';
    const text = `${e.stopped ? 'Stopped.' : `Not finished: ${e.message}`}${back}`;
    runView.handle({ kind: 'end', ok: false, text });
    $('#vf-run-status').textContent = text;
    if (!e.stopped) toast(text, { key: 'vf', timeout: 12000 });
    await loadMeta();
    runs = validationRuns(measurements, groups);
    renderHistory();
  } finally {
    hidePrompt();
    micPrompt = null;
    runner = null;
    fillLevels();
    renderWhat();
    renderMic();
  }
}

async function stopNow() {
  if (!runner) return;
  runner.stop();
  if (micPrompt) { micPrompt.reject(stoppedError()); micPrompt = null; }
  hidePrompt();
  if (browserTake) {
    browserTake.cancelled = true;
    if (browserTake.play) { browserTake.play = null; request('POST', '/api/play/stop', {}); }
    recorder.halt();
  } else await request('POST', '/api/play/stop', {});
}

/** The earlier-measurements form rebuilt from the lists (after a run added a group and measurements). */
function resetForm() {
  for (const s of ['#vf-profile', '#vf-eq']) for (const o of [...$(s).options].slice(s === '#vf-profile' ? 2 : 3)) o.remove();
  buildForm();
}

// ---- wiring -----------------------------------------------------------------------------------------------------

function watchUnit() {
  const es = new EventSource('/api/events');
  es.addEventListener('state', (e) => {
    state = JSON.parse(e.data);
    renderWhat();
    if (!targetTouched && !runner) selectDefaultTarget();
    renderGo();
    renderFreshness();
  });
}

function wire() {
  $('#vf-form').addEventListener('submit', runReport);
  for (const sel of ['#vf-after', '#vf-design', '#vf-tolpick']) $(sel).addEventListener('change', renderPick);
  for (const b of $$('#vf-side button')) b.addEventListener('click', () => { side = b.dataset.side; render(); });
  for (const [id, t] of [['#tab-target', 'target'], ['#tab-predicted', 'predicted'], ['#tab-before', 'before'], ['#tab-lr', 'lr'], ['#tab-spread', 'spread']]) {
    $(id).addEventListener('click', () => { tab = t; renderTabs(); draw(); });
  }
  $('#vf-pick-other').addEventListener('click', pickOther);
  $('#vf-use-now').addEventListener('click', () => { play = null; whatChanged(); });
  $('#vf-play-profile').addEventListener('change', () => { play.profile = $('#vf-play-profile').value; whatChanged(); });
  $('#vf-play-eq').addEventListener('change', () => { play.eq = $('#vf-play-eq').value; whatChanged(); });
  $('#vf-target').addEventListener('change', () => { targetTouched = true; renderTargetWhy(); renderFreshness(); });
  $('#vf-stale button').addEventListener('click', () => { $('#vf-measure').scrollIntoView?.({ block: 'start' }); if (!$('#vf-go').disabled) $('#vf-go').focus(); });
  $('#vf-device').addEventListener('change', () => mic.pick($('#vf-device').value));
  $('#vf-allow').addEventListener('click', () => mic.allow());
  $('#vf-rescan').addEventListener('click', () => mic.refresh());
  for (const b of $$('#vf-positions button')) b.addEventListener('click', () => { positions = Number(b.dataset.n); renderGo(); });
  $('#vf-go').addEventListener('click', measureNow);
  $('#vf-stop').addEventListener('click', stopNow);
  $('#run-continue').addEventListener('click', () => { hidePrompt(); if (micPrompt) { micPrompt.resolve(); micPrompt = null; } });
  $('#vf-detail').addEventListener('toggle', () => { if ($('#vf-detail').open && report) { draw(); renderLamps(); renderStep(); } });
  let t;
  window.addEventListener('resize', () => { clearTimeout(t); t = setTimeout(() => { if (report) { renderAnswer(); draw(); renderLamps(); renderStep(); } }, 100); });
}

async function init() {
  runView = new RunView({ svg: $('#plan-map'), now: $('#run-now'), log: $('#run-log') });
  wire();
  await loadMeta();
  buildForm();
  fillCals();
  fillLevels();
  renderWhat();
  selectDefaultTarget();
  const asked = applyURL();
  const anyValidation = measurements.some((m) => purposeOf(m) === 'validation' && !m.archived);
  let go = asked;
  if (!asked) go = prefill();
  renderPick();
  renderHistory();
  document.body.dataset.empty = String(!asked && !anyValidation);
  $('#vf-none').hidden = asked || anyValidation;
  watchUnit();
  mic.init();
  if (go) await runReport();
  document.body.dataset.ready = '1';
  scoreHistory();
}

init();
