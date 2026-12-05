// Library › Measurements (board 08): every stored measurement, grouped by session, filtered by what it measured,
// searchable, with the Klippel/REW-style views the gateway computes (/api/measure/{id}/…): waterfall, spectrogram,
// overlay, phase & step (plots/phasestep.js), decay per band and, for sweeps that kept them, harmonic distortion.
// Management of the measurements themselves lives here too: rename, archive, delete, bulk export. The analysis
// views never write to the unit; a simulated EQ is applied by the gateway to the impulse.

import { $, request, toast, confirmDialog, overflowMenu } from './ds.js';
import { loadPrefs, onPrefs, prefsNow, watchRev, favFirst, starred, notesPanel, notesOf, sourceName } from './prefs.js';
import { displayName, fmtWhen, plural, runLabel, runDetails, measurementLabel } from './format.js';
import {
  subjectOf, sideOf, sideClass, isNoisy, canRetake, takeNumbers, labelOf, matches, sessionsOf, retakeParams, playedText,
} from './measlib.js';
import { zipStore, uniqueNames } from './zip.js';
import * as PS from './plots/phasestep.js';

const minus = (s) => String(s).replace(/-/g, '−');
const enc = encodeURIComponent;
const MAX_OVERLAY = 6;
const VIEWS = ['waterfall', 'spectrogram', 'overlay', 'detail', 'distortion'];
const phone = () => matchMedia('(max-width: 64rem)').matches;

let unit = null; // last /api/state snapshot
let list = []; // stored measurements, newest first (archived included)
let maxSweepDb = -20;
let measureGroups = []; // GET /api/measure-groups
let runs = []; // GET /api/runs (without scores): the list's groups
const runOf = new Map(); // measurement id -> its run
let sets = []; // saved EQ sets, {name, bands}
let selected = null; // id of the measurement the views show
let view = 'waterfall';
let range = 'room';
let detailKind = 'phase';
let eq = ''; // '' off, 'unit', or a set name
let corr = ''; // the phase & step view's correction: '' none, or a profile name
let fraction = 1;
let subject = ''; // list filter: '' all, or seat / speaker / driver
let query = '';
const checked = new Set(); // ids ticked for a bulk action
const gates = new Map(); // id -> window ms chosen by hand
let overlay = []; // ids overlaid
const overlayData = new Map(); // `${id}|${gate}|${eq}|${eqVersion()}` -> response
let plot = null; // what the screen shows: {view, data}
let hover = null; // the hovered point, for the readout and the highlight
const tokens = { plot: 0, decay: 0 };
let measurementNotes = null; // the notes panel on the shown measurement
let decayShown = null; // decayKey() of the decay table on screen (or being fetched)

function notice(msg) { toast(msg, { key: 'library', timeout: 7000 }); }

async function api(path) {
  const r = await request('GET', path);
  if (r.error) throw new Error(r.error);
  return r.data;
}

function watchUnit() {
  const es = new EventSource('/api/events');
  es.addEventListener('state', (e) => {
    const before = unit ? JSON.stringify(unit.peq) : null;
    unit = JSON.parse(e.data);
    watchRev(unit);
    if (selected) renderHead(); // the context names the input by its current name
    renderEQ();
    renderCorr();
    if (eq === 'unit' && before !== null && before !== JSON.stringify(unit.peq)) reload(); // the unit's EQ changed
  });
}

// ---- measurements and their sessions ----------------------------------------------------------------------------

const byId = (id) => list.find((m) => m.id === id);
const dayOf = (m) => new Date(m.at).toDateString();

/** A measurement as the list and the head name it: by what plus when within its run, else its stored name. */
const shownLabel = (m, takes) => (runOf.has(m.id) ? measurementLabel(m, runOf.get(m.id), { subject: subjectOf(m) }) : labelOf(m, takes));

/** Search: measlib's (name, ID, output, tag…), or every word in the readable label. */
function found(m) {
  if (matches(m, query)) return true;
  const words = String(query || '').toLowerCase().split(/\s+/).filter(Boolean);
  const label = shownLabel(m, new Map()).toLowerCase();
  return words.every((w) => label.includes(w));
}

/** The rows the list shows: the filter, the search, noisy and archived takes as asked. */
function visible() {
  const hideNoisy = $('#hide-noisy').checked;
  const showArchived = $('#show-archived').checked;
  return list.filter((m) => (!subject || subjectOf(m) === subject) && found(m)
    && !(hideNoisy && isNoisy(m)) && (showArchived || !m.archived));
}

const swapWords = (s) => (s || '').replace(/\b(left|right|L|R)\b/gi, (w) => {
  const map = { left: 'right', right: 'left', l: 'r', r: 'l' };
  const t = map[w.toLowerCase()];
  return w === w.toUpperCase() ? t.toUpperCase() : w[0] === w[0].toUpperCase() ? t[0].toUpperCase() + t.slice(1) : t;
});

// counterpart is the same measurement of the other side: same subject and day, the name with left and right swapped
// if there is one, otherwise the nearest in time. Both speakers together (LR) has no other side, and is no side's.
function counterpart(m) {
  if (!m || sideOf(m) === 'LR') return null;
  const cands = list.filter((x) => x.id !== m.id && subjectOf(x) === subjectOf(m) && dayOf(x) === dayOf(m) && sideOf(x) !== sideOf(m) && sideOf(x) !== 'LR' && !isNoisy(x) && !x.archived);
  const named = cands.find((x) => x.name === swapWords(m.name));
  if (named) return named;
  const t = new Date(m.at).getTime();
  return cands.sort((a, b) => Math.abs(new Date(a.at) - t) - Math.abs(new Date(b.at) - t))[0] || null;
}

// defaultGate: a speaker at 1 m stops before its first reflection; near-field and seat sweeps use the whole record
// ("max", which the gateway resolves to the record's length after the peak).
function defaultGate(m) {
  if (subjectOf(m) === 'speaker') return m.analysis.gateMs > 0 ? m.analysis.gateMs : 5;
  return 'max';
}
const gateFor = (id) => gates.get(id) ?? defaultGate(byId(id));

async function loadList() {
  let st;
  try {
    st = await api('/api/measure');
  } catch (e) {
    showMsg(`Measurements unavailable: ${e.message}`);
    return;
  }
  list = st.measurements || [];
  if (Number.isFinite(st.maxSweepDb)) maxSweepDb = st.maxSweepDb;
  try { measureGroups = (await api('/api/measure-groups')).groups || []; } catch { measureGroups = []; }
  // The runs group the list (a gateway without them: sessions, as before).
  try { runs = (await api('/api/runs?scores=0')).runs || []; } catch { runs = []; }
  runOf.clear();
  for (const r of runs) for (const s of r.sweeps || []) runOf.set(s.id, r);
  const q = new URLSearchParams(location.search);
  if (!list.length) {
    showMsg('No measurements stored yet. Take one on the Measure page.');
    $('#an-title').textContent = 'No measurements yet';
    $('#an-sub').innerHTML = '<a href="measure.html">Measure</a> a speaker, a driver or your seat to start.';
    renderList();
    return;
  }
  // ?id= opens that measurement (other pages link here); otherwise the left seat sweep, or the cleanest one.
  const asked = byId(q.get('id'));
  const live = list.filter((m) => !m.archived);
  const first = asked || live.find((m) => m.channel === -1 && !isNoisy(m)) || live.find((m) => !isNoisy(m)) || live[0] || list[0];
  if (asked && phone()) setListOpen(false);
  select(first.id, false);
}

function select(id, keepRange) {
  selected = id;
  const m = byId(id);
  if (!keepRange) range = subjectOf(m) === 'speaker' ? 'speaker' : 'room';
  if (view === 'distortion' && m.origin === 'import') view = 'waterfall';
  cancelRename();
  renderHead();
  renderList();
  renderControls();
  saveURL();
  reload();
}

function saveURL() {
  const q = new URLSearchParams(location.search);
  if (selected) q.set('id', selected); else q.delete('id');
  if (view !== 'waterfall') q.set('view', view); else q.delete('view');
  if (eq) q.set('eq', eq); else q.delete('eq');
  const s = q.toString();
  history.replaceState(null, '', `${location.pathname}${s ? `?${s}` : ''}`);
}

// ---- rendering: head, list, controls ----------------------------------------------------------------------------

function renderHead() {
  const m = byId(selected);
  if (!m) return;
  const takes = takeNumbers(list);
  const run = runOf.get(m.id);
  $('#an-title').textContent = shownLabel(m, takes);
  const refl = m.analysis && m.analysis.reflectionMs ? ` · first reflection ${m.analysis.reflectionMs.toFixed(2)} ms` : '';
  // Read by what plus when, the stored name (what Rename changes) leads the line under it.
  $('#an-sub').textContent = `${run ? `${labelOf(m, takes)} · ` : ''}${playedText(m)} · ${fmtWhen(m.at)}${refl}${isNoisy(m) ? ' · mostly noise' : ''}`;
  $('#an-archived').hidden = !m.archived;
  // The playback context it was taken in, and a way to everything measured in the same one.
  const c = m.context;
  const ctxEl = $('#an-ctx');
  ctxEl.hidden = !c;
  if (c) {
    const parts = [c.purpose === 'validation' ? 'Validation' : 'Design'];
    if (c.hidden) parts.push('taken during a blind test (what played is hidden until it ends)');
    else if (c.offline) parts.push('unit offline');
    else {
      if (c.profile) parts.push(`profile ${displayName(c.profile)}${c.bypassed ? ' (bypassed)' : ''}`);
      if (c.eqSet) parts.push(c.eqSet === 'off' ? 'no EQ' : c.eqSet === 'unknown' ? 'EQ not known (the unit could not be read)' : c.eqSet === 'custom' ? `custom EQ (${plural((c.bands || []).length, 'band')})` : `EQ set ${c.eqSet}`);
      if (c.volumeDb !== undefined && c.volumeDb !== null) parts.push(`Master ${minus(c.volumeDb.toFixed(1))} dB`);
    }
    if (c.source) parts.push(`input ${sourceName(unit, c.source)}`);
    if (c.chain === 'profile-fir') parts.push(`setup sweep through ${displayName(c.filterProfile)}'s filter, EQ unverified`);
    else if (c.chain === 'flat' || c.chain === 'driver') parts.push('setup sweep without the correction');
    if (c.tag) parts.push(`tag ${c.tag}`);
    const q = new URLSearchParams();
    if (c.tag) q.set('tag', c.tag);
    else if (c.profile) q.set('profile', c.profile);
    ctxEl.textContent = `${parts.join(', ')}. `;
    const a = document.createElement('a');
    a.id = 'an-sessions';
    a.href = run ? `runs.html?${new URLSearchParams({ run: run.id })}` : `runs.html${q.toString() ? `?${q}` : ''}`;
    a.textContent = run ? 'Open its run' : 'Measured in the same context';
    ctxEl.append(a);
  }
  measurementNotes.update();
  const other = counterpart(m);
  const b = $('#swap-side');
  b.hidden = !other;
  if (other) {
    b.textContent = sideOf(m) === 'L' ? 'Right side' : 'Left side';
    b.dataset.target = other.id;
  }
  const exp = $('#export');
  exp.hidden = false;
  exp.href = `/api/measure/${enc(m.id)}/wav`;
  exp.download = uniqueNames([m.name || m.id])[0];
  const retake = $('#retake');
  retake.hidden = !canRetake(m);
  retake.href = `measure.html?${retakeParams(m, { maxSweepDb })}`;
  $('#rename').disabled = false;
  $('#more').disabled = false;
  $('#tab-distortion').hidden = m.origin === 'import';
}

const COLORS = ['--trace-l', '--trace-r', '--trace-3', '--trace-4', '--trace-5', '--trace-6'];

function renderList() {
  const host = $('#groups');
  host.textContent = '';
  const ov = view === 'overlay';
  const pm = $('#pick-mode');
  pm.hidden = !ov;
  pm.textContent = ov ? `Overlay: pick up to ${MAX_OVERLAY} measurements to draw together.` : '';
  const rows = visible();
  const takes = takeNumbers(list);
  // Counts for the switches: what each would bring back.
  const base = list.filter((m) => (!subject || subjectOf(m) === subject) && found(m));
  const noisyN = base.filter((m) => isNoisy(m) && (!m.archived || $('#show-archived').checked)).length;
  $('#noisy-count').textContent = `(${noisyN})`;
  const archivedN = list.filter((m) => m.archived).length;
  $('#archived-field').hidden = archivedN === 0 && !$('#show-archived').checked;
  $('#archived-count').textContent = `(${archivedN})`;
  $('#list-count').textContent = String(list.filter((m) => !m.archived).length);
  // A bulk action acts on what is ticked and shown: a tick the filter, search or archive switch now hides is dropped.
  const shownIds = new Set(rows.map((m) => m.id));
  for (const id of [...checked]) if (!shownIds.has(id)) checked.delete(id);
  const empty = $('#list-empty');
  empty.hidden = rows.length > 0;
  if (!rows.length) empty.textContent = list.length ? 'Nothing matches. Clear the search or pick All.' : 'No measurements stored yet.';
  // By run, newest first, each in the run's order (positions, then steps); what no run holds, by session.
  const byIdShown = new Map(rows.map((m) => [m.id, m]));
  const groups = [];
  for (const r of runs) {
    const items = (r.sweeps || []).map((s) => byIdShown.get(s.id)).filter(Boolean);
    if (items.length) groups.push({ run: r, title: runLabel(r), details: runDetails(r), items });
  }
  const loose = rows.filter((m) => !runOf.has(m.id));
  for (const s of sessionsOf(loose, { groups: measureGroups })) groups.push({ session: s.id, title: s.title, items: s.items });
  const at = (g) => (g.run ? g.run.at : g.items[g.items.length - 1].at);
  if (runs.length) groups.sort((a, b) => (at(a) < at(b) ? 1 : at(a) > at(b) ? -1 : 0));
  for (const g of groups) {
    const sec = document.createElement('section');
    sec.className = 'group';
    if (g.run) sec.dataset.run = g.run.id; else sec.dataset.session = g.session;
    const h = document.createElement('h3');
    const t = document.createElement('span');
    t.className = 'g-title';
    t.textContent = g.title;
    const n = document.createElement('span');
    n.className = 'g-meta';
    n.textContent = `${g.items.length} shown`;
    h.append(t, n);
    sec.append(h);
    if (g.details) {
      const d = document.createElement('p');
      d.className = 'g-details';
      d.textContent = g.details;
      sec.append(d);
    }
    const ul = document.createElement('ul');
    for (const m of g.items) ul.append(row(m, takes, ov));
    sec.append(ul);
    host.append(sec);
  }
  const sa = $('#select-all');
  sa.checked = rows.length > 0 && rows.every((m) => checked.has(m.id));
  sa.indeterminate = !sa.checked && rows.some((m) => checked.has(m.id));
  renderBulk();
}

function row(m, takes, ov) {
  const li = document.createElement('li');
  li.className = 'row';
  li.dataset.id = m.id;
  const box = document.createElement('input');
  box.type = 'checkbox';
  box.className = 'sel-box';
  box.checked = checked.has(m.id);
  const name = shownLabel(m, takes);
  box.setAttribute('aria-label', `Select ${name}`);
  box.addEventListener('change', () => { if (box.checked) checked.add(m.id); else checked.delete(m.id); renderList(); });
  const slot = overlay.indexOf(m.id);
  const on = ov ? slot >= 0 : m.id === selected;
  const b = document.createElement('button');
  b.type = 'button';
  b.className = `pick${isNoisy(m) ? ' noisy' : ''}${m.archived ? ' archived' : ''}`;
  b.dataset.id = m.id;
  b.setAttribute('aria-pressed', String(on));
  const sd = sideOf(m);
  const mark = document.createElement('span');
  mark.className = `side ${sideClass(sd)}`;
  mark.textContent = sd === 'LR' ? 'L+R' : sd;
  mark.setAttribute('aria-label', sd === 'L' ? 'Left' : sd === 'LR' ? 'Both speakers together' : 'Right');
  if (ov && slot >= 0) mark.style.setProperty('--ring', `var(${COLORS[slot]})`);
  const label = document.createElement('span');
  label.className = 'label';
  label.textContent = name;
  const sub = document.createElement('span');
  sub.className = 'sub';
  const flags = [isNoisy(m) && 'mostly noise', m.context && m.context.purpose === 'validation' && 'validation', m.context && m.context.tag, m.archived && 'archived'].filter(Boolean);
  // In a run the label says what and when; the stored name leads the details instead.
  sub.textContent = (runOf.has(m.id) ? [labelOf(m, takes), playedText(m), ...flags] : [playedText(m), fmtWhen(m.at), ...flags]).join(' · ');
  b.append(mark, label, sub);
  b.addEventListener('click', () => pick(m.id));
  li.append(box, b);
  if (canRetake(m)) {
    const a = document.createElement('a');
    a.className = 'btn small retake-row';
    a.href = `measure.html?${retakeParams(m, { maxSweepDb })}`;
    a.textContent = 'Retake';
    a.setAttribute('aria-label', `Retake ${name}`);
    li.append(a);
  }
  return li;
}

function renderBulk() {
  const n = checked.size;
  $('#bulk').hidden = n === 0;
  $('#bulk-count').textContent = plural(n, 'measurement');
  const allArchived = n > 0 && [...checked].every((id) => byId(id)?.archived);
  $('#bulk-archive').textContent = allArchived ? 'Restore' : 'Archive';
}

function pick(id) {
  if (view !== 'overlay') {
    select(id, false);
    if (phone()) { setListOpen(false); $('.an-card').scrollIntoView({ block: 'start' }); }
    return;
  }
  const i = overlay.indexOf(id);
  if (i >= 0) overlay.splice(i, 1);
  else if (overlay.length >= MAX_OVERLAY) { notice(`Up to ${MAX_OVERLAY} measurements at once. Remove one first.`); return; }
  else overlay.push(id);
  renderList();
  reload();
}

function setListOpen(open) {
  $('#list-toggle').setAttribute('aria-expanded', String(open));
  $('#list-body').classList.toggle('closed', !open);
}

function renderEQ() {
  const sel = $('#eq');
  const opts = [['', 'Off'], ...favFirst(sets, 'eqset', (s) => s.name).map((s) => [s.name, starred('eqset', s.name)]), ['unit', 'On the unit']];
  const key = opts.map((o) => o.join('|')).join('\n') + (unit && unit.connected);
  if (sel.dataset.key !== key) {
    sel.dataset.key = key;
    sel.textContent = '';
    for (const [value, label] of opts) {
      const o = new Option(label, value);
      if (value === 'unit') o.disabled = !(unit && unit.connected);
      sel.append(o);
    }
  }
  if (eq && ![...sel.options].some((o) => o.value === eq)) sel.append(new Option(eq, eq)); // a set from the URL, not listed yet
  sel.value = eq;
}

function renderControls() {
  for (const t of VIEWS) {
    $(`#tab-${t}`).setAttribute('aria-selected', String(view === t));
    $(`#tab-${t}`).setAttribute('aria-pressed', String(view === t));
  }
  $('#range-field').hidden = !(view === 'waterfall' || view === 'spectrogram');
  for (const b of $('#range-group').querySelectorAll('button')) b.setAttribute('aria-pressed', String(b.dataset.range === range));
  $('#sub-detail').hidden = view !== 'detail';
  for (const b of $('#sub-detail').querySelectorAll('button')) b.setAttribute('aria-pressed', String(b.dataset.detail === detailKind));
  $('#unwrap-field').hidden = !(view === 'detail' && detailKind === 'phase');
  $('#excess-field').hidden = !(view === 'detail' && detailKind === 'phase');
  $('#corr-field').hidden = view !== 'detail';
  $('#detail-tools').hidden = view !== 'detail';
  $('#gate-field').hidden = view !== 'detail';
  $('#overlay-tools').hidden = view !== 'overlay';
  $('#dist-legend').hidden = view !== 'distortion';
  $('#eq-field').hidden = view === 'distortion';
  for (const b of document.querySelectorAll('[data-fraction]')) b.setAttribute('aria-pressed', String(Number(b.dataset.fraction) === fraction));
}

function setView(v) {
  view = v;
  if (v === 'overlay' && !overlay.length && selected) {
    overlay = [selected];
    const other = counterpart(byId(selected));
    if (other) overlay.push(other.id);
  }
  hover = null;
  setReadout();
  renderControls();
  renderList();
  saveURL();
  reload();
}

// ---- loading ----------------------------------------------------------------------------------------------------

const eqParam = () => (eq ? `&eq=${enc(eq)}` : '');

// eqVersion is the content of the EQ chosen: the unit's bands, or the set's as last listed. A cached result is only
// good for the version it was computed with, so a PEQ edit or an overwritten set never leaves a stale curve.
function eqVersion() {
  if (eq === 'unit') return JSON.stringify(unit ? unit.peq : null);
  if (!eq) return '';
  const s = sets.find((x) => x.name === eq);
  return JSON.stringify(s ? s.bands : null);
}
const decayKey = () => `${selected}|${fraction}|${eq}|${eqVersion()}`;

// reload redraws the plot, and the decay table only when what it depends on changed (not the view).
function reload() {
  loadPlot();
  if (decayKey() !== decayShown) loadDecay();
}

function showMsg(text) {
  const msg = $('#screen-msg');
  msg.textContent = text;
  msg.hidden = !text;
}

async function loadPlot() {
  if (!selected) return;
  const t = ++tokens.plot;
  showMsg('Working it out…');
  try {
    let data;
    if (view === 'waterfall' || view === 'spectrogram') {
      data = await api(`/api/measure/${enc(selected)}/${view}?preset=${range}${eqParam()}`);
    } else if (view === 'detail') {
      data = await loadDetail();
    } else if (view === 'distortion') {
      data = { id: selected, ...(await api(`/api/measure/${enc(selected)}/distortion`)) };
    } else {
      data = await Promise.all(overlay.map(loadResponse));
    }
    if (t !== tokens.plot) return;
    plot = { view, data };
    showMsg('');
    if (view === 'detail') $('#gate').value = data.before.gateMs;
    if (view === 'overlay' && !overlay.length) showMsg('Pick measurements in the list to overlay them.');
    showEQNote(view === 'overlay' || view === 'distortion' ? null : view === 'detail' ? data.after && data.after.eq : data.eq);
    renderOverlayLegend();
    renderDistLegend();
    draw();
  } catch (e) {
    if (t !== tokens.plot) return;
    plot = null;
    draw();
    showMsg(view === 'distortion' && /no raw sweep|has none|not found/.test(e.message)
      ? `No distortion for this measurement: ${e.message}` : e.message);
  }
}

async function loadResponse(id) {
  const m = byId(id);
  const gate = gateFor(id);
  const key = `${id}|${gate}|${eq}|${eqVersion()}`;
  if (!overlayData.has(key)) {
    const smooth = subjectOf(m) === 'seat' ? 1 / 6 : 1 / 12;
    overlayData.set(key, await api(`/api/measure/${enc(id)}/response?gate=${gate}&smooth=${smooth.toFixed(5)}${eqParam()}`));
  }
  return { id, ...overlayData.get(key) };
}

// loadDetail fetches the phase & step view: the measurement as measured and, with a correction or an EQ, the same
// through them. A refused "after" (a multi-way profile, the unit offline) leaves the measurement drawn and says why.
async function loadDetail() {
  const id = selected;
  // Excess phase changes time zero (fitted to the excess phase), so it is asked for in the phase view only.
  const base = { gate: gateFor(id), excess: detailKind === 'phase' && $('#excess').checked };
  const beforeQ = PS.detailQuery(base);
  const afterQ = eq || corr ? PS.detailQuery({ ...base, eq, profile: corr }) : null;
  const url = (q) => `/api/measure/${enc(id)}/detail?${q}`;
  const eqName = eq === 'unit' ? 'on the unit' : eq;
  const afterLabel = corr && eq ? `With ${displayName(corr)} and EQ ${eqName}` : corr ? `With ${displayName(corr)}` : `With EQ ${eqName}`;
  const [before, after] = await Promise.all([
    api(url(beforeQ)),
    afterQ ? api(url(afterQ)).catch((e) => ({ error: e.message })) : null,
  ]);
  const failed = after && after.error;
  return {
    id, before, after: failed ? null : after, afterLabel, query: afterQ || beforeQ,
    afterError: failed ? after.error : null, afterWhat: corr ? 'With correction' : 'With EQ',
  };
}

// renderCorr lists the unit's profiles for "With correction": the active one first, then the starred ones.
function renderCorr() {
  const sel = $('#corr');
  const opts = PS.suggestedProfiles(unit && unit.profiles, unit && unit.profile, prefsNow()?.favourites?.profile);
  const key = JSON.stringify(opts);
  if (sel.dataset.key === key) return;
  sel.dataset.key = key;
  sel.textContent = '';
  sel.appendChild(new Option('None', ''));
  for (const o of opts) sel.appendChild(new Option(`${displayName(o.name)}${o.note ? ` (${o.note})` : ''}`, o.name));
  if (corr && opts.length && !opts.some((o) => o.name === corr)) { // an empty list is the unit not read yet
    corr = ''; // the profile is gone
    if (view === 'detail') loadPlot();
  }
  sel.value = corr;
}

function showEQNote(applied) {
  const note = $('#eq-note');
  if (!eq || view === 'overlay' || view === 'distortion') {
    note.textContent = eq && view === 'overlay' ? 'Each trace with its own side’s bands.' : '';
    return;
  }
  if (!applied) { note.textContent = ''; return; }
  const bands = applied.bands || [];
  const skipped = applied.skipped || [];
  note.textContent = (bands.length
    ? `Simulated: ${bands.map((b) => `${Math.round(b.Fc)} Hz ${minus(b.dB.toFixed(1))} dB Q ${b.Q}`).join(', ')}`
    : skipped.length ? 'No band of this EQ could be simulated on this side.' : 'No band of this EQ acts on this side.')
    + (skipped.length ? ` Left out, above half the sample rate: ${skipped.map((b) => `${Math.round(b.Fc)} Hz`).join(', ')}.` : '');
}

async function loadDecay() {
  if (!selected) return;
  const t = ++tokens.decay;
  decayShown = decayKey();
  try {
    const d = await api(`/api/measure/${enc(selected)}/decay?fraction=${fraction}${eqParam()}`);
    if (t === tokens.decay) renderDecay(d);
  } catch (e) {
    if (t !== tokens.decay) return;
    decayShown = null; // try again on the next reload
    $('#decay-rows').textContent = '';
    $('#decay-limit').textContent = e.message;
    $('#decay-key').textContent = e.message;
  }
}

// loadSets lists the saved sets; when the chosen set's bands changed since the last listing (saved over from another
// page), the views are recomputed with the new ones.
async function loadSets() {
  const before = eqVersion();
  try {
    const s = await api('/api/peq/sets');
    sets = (s.sets || []).map((x) => ({ name: x.name, bands: x.bands || [] }));
  } catch {
    sets = [];
  }
  renderEQ();
  if (eq && eq !== 'unit' && eqVersion() !== before) reload();
}

// ---- decay table ------------------------------------------------------------------------------------------------

const fmtHz = PS.fmtHz;

function renderDecay(d) {
  const rows = $('#decay-rows');
  rows.textContent = '';
  const series = [d.decay, d.after].filter(Boolean);
  let scale = 0.3;
  for (const s of series) for (const b of s.bands) for (const v of [b.edtS, b.t20S]) if (v != null) scale = Math.max(scale, Math.min(v, 2));
  d.decay.bands.forEach((b, i) => {
    const tr = document.createElement('tr');
    const notes = series.map((s, j) => s.bands[i].note && `${j ? 'With EQ' : 'Measured'}: ${s.bands[i].note}`).filter(Boolean).join('\n');
    if (notes) { tr.className = 'has-note'; tr.title = notes; tr.addEventListener('click', () => notice(notes)); }
    const band = document.createElement('td');
    band.className = 'band mono';
    band.textContent = fmtHz(b.hz);
    tr.append(band);
    for (const [key, okKey, cls] of [['edtS', 'edtReliable', 'edt'], ['t20S', 't20Reliable', 't20']]) {
      const td = document.createElement('td');
      td.className = `val ${cls}`;
      series.forEach((s, j) => {
        const v = s.bands[i][key];
        const ok = s.bands[i][okKey];
        const w = v == null ? 0 : Math.min(100, (v / scale) * 100);
        const div = document.createElement('div');
        div.className = `dval${j ? ' after' : ''}${ok ? '' : ' shaky'}`;
        const track = document.createElement('div');
        track.className = 'dtrack';
        const bar = document.createElement('div');
        bar.className = 'dbar';
        bar.style.width = `${w.toFixed(1)}%`;
        track.append(bar);
        const num = document.createElement('span');
        num.className = 'num mono';
        num.textContent = v == null ? '—' : `${v.toFixed(2)} s`;
        div.append(track, num);
        td.append(div);
      });
      tr.append(td);
    }
    rows.appendChild(tr);
  });
  const key = $('#decay-key');
  key.innerHTML = '<span class="k edt"></span>EDT <span class="k t20"></span>T20';
  if (d.after) key.insertAdjacentHTML('beforeend', ' <span class="k after"></span>');
  if (d.after) key.append(`with EQ ${eq === 'unit' ? 'on the unit' : eq}`);
  key.insertAdjacentHTML('beforeend', ' <span class="k shaky"></span>unreliable');
  $('#decay-limit').textContent = d.decay.limitation;
}

// ---- drawing ----------------------------------------------------------------------------------------------------

const cv = $('#screen');
let W = 0, H = 0, ctx = null;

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
  const cs = getComputedStyle(cv);
  const v = (n) => cs.getPropertyValue(n).trim();
  return { bg: v('--screen'), grid: v('--screen-grid'), text: v('--screen-text'), fade: v('--screen-fade'), traces: COLORS.map(v), both: v('--both') || '#ECEEF1' };
}

function rgb(hex) {
  const h = hex.replace('#', '');
  return [0, 2, 4].map((i) => parseInt(h.slice(i, i + 2), 16));
}
const mixA = (a, b, u) => a.map((x, i) => Math.round(x + (b[i] - x) * u));
const css = (c) => `rgb(${c.join(',')})`;
const mix = (a, b, u) => css(mixA(a, b, u));
const logPos = (f, lo, hi) => Math.log(f / lo) / Math.log(hi / lo);
const clamp = (v, lo, hi) => Math.max(lo, Math.min(hi, v));
const fLabel = (f) => (f >= 1000 ? `${f / 1000}k` : String(f));
const GRID_F = [10, 20, 30, 50, 100, 200, 300, 500, 1000, 2000, 5000, 10000, 20000];

function draw() {
  fitCanvas();
  const p = palette();
  ctx.clearRect(0, 0, W, H);
  ctx.fillStyle = p.bg;
  ctx.fillRect(0, 0, W, H);
  ctx.font = '500 11px Inter, system-ui, sans-serif';
  lastLabelX = -Infinity;
  cv.dataset.view = plot ? plot.view : '';
  delete cv.dataset.rows;
  delete cv.dataset.traces;
  if (!plot || plot.view !== view) return;
  if (view === 'waterfall') drawWaterfall(p, plot.data);
  else if (view === 'spectrogram') drawSpectrogram(p, plot.data);
  else if (view === 'overlay') drawOverlay(p, plot.data);
  else if (view === 'distortion') drawDistortion(p, plot.data);
  else drawDetail(p, plot.data);
}

function text(p, s, x, y, align = 'center') {
  ctx.fillStyle = p.text;
  ctx.textAlign = align;
  ctx.fillText(s, x, y);
}

// freqLabel writes a frequency under the plot unless it would run into the previous one (a phone's narrow screen).
let lastLabelX = -Infinity;
function freqLabel(p, f, x) {
  const w = ctx.measureText(fLabel(f)).width;
  if (x - w / 2 < lastLabelX + 6) return;
  lastLabelX = x + w / 2;
  text(p, fLabel(f), x, H - 8);
}

function line(x1, y1, x2, y2) {
  ctx.beginPath();
  ctx.moveTo(x1, y1);
  ctx.lineTo(x2, y2);
  ctx.stroke();
}

// Waterfall: slice t0 at the back (top right), later slices stepping forward and down-left, each filled with the
// screen colour so it hides what lies behind it. The first slice burns in the side's colour (Left amber, Right
// blue); later ones cool towards grey as the sound dies away.
function waterfallGeometry(d) {
  const pad = { l: 40, r: 52, t: 12, b: 26 };
  const N = d.times.length;
  const depthX = (W - pad.l - pad.r) * (W < 500 ? 0.18 : 0.22);
  const depthY = (H - pad.t - pad.b) * 0.42;
  const plotW = W - pad.l - pad.r - depthX;
  const sliceH = H - pad.t - pad.b - depthY;
  let top = 0;
  for (const row of d.db) for (const v of row) top = Math.max(top, v);
  top = Math.ceil(top / 5) * 5;
  const floor = top - (range === 'room' ? 50 : 40);
  const lo = d.freqs[0], hi = d.freqs[d.freqs.length - 1];
  const back = (k) => (N > 1 ? 1 - k / (N - 1) : 0);
  const ox = (k) => depthX * back(k);
  const base = (k) => H - pad.b - depthY * back(k);
  const x = (k, f) => pad.l + ox(k) + logPos(f, lo, hi) * plotW;
  const y = (k, v) => base(k) - ((clamp(v, floor, top) - floor) / (top - floor)) * sliceH;
  return { pad, N, depthX, depthY, plotW, sliceH, top, floor, lo, hi, ox, base, x, y };
}

function drawWaterfall(p, d) {
  const g = waterfallGeometry(d);
  const { N, x, y, base, top, floor, lo, hi } = g;
  cv.dataset.rows = String(N);
  ctx.lineWidth = 1;
  ctx.strokeStyle = p.grid;
  for (let v = top; v >= floor; v -= 10) {
    line(x(0, lo), y(0, v), x(0, hi), y(0, v));
    if (v > floor) text(p, v === 0 ? '0 dB' : minus(v), x(0, hi) + 6, y(0, v) + 4, 'left');
  }
  for (const f of GRID_F) {
    if (f < lo * 0.999 || f > hi * 1.001) continue;
    line(x(0, f), base(0), x(N - 1, f), base(N - 1));
    line(x(0, f), base(0), x(0, f), y(0, top));
    freqLabel(p, f, x(N - 1, f));
  }
  const every = Math.max(1, Math.round(N / 5));
  for (let k = 0; k < N; k += every) text(p, `${+d.times[k].toFixed(2)} ms`, x(k, hi) + 6, base(k) + 4, 'left');
  const sel = sideOf(byId(selected) || { channel: -1 });
  const sideCol = rgb(sel === 'LR' ? p.both : p.traces[sel === 'L' ? 0 : 1]);
  const cool = rgb(p.fade), bg = rgb(p.bg);
  for (let k = 0; k < N; k++) {
    const u = N > 1 ? k / (N - 1) : 0;
    const row = d.db[k];
    ctx.beginPath();
    ctx.moveTo(x(k, d.freqs[0]), base(k));
    for (let i = 0; i < row.length; i++) ctx.lineTo(x(k, d.freqs[i]), y(k, row[i]));
    ctx.lineTo(x(k, d.freqs[row.length - 1]), base(k));
    ctx.closePath();
    const col = mixA(sideCol, cool, u * 0.85);
    ctx.fillStyle = mix(bg, col, 0.06);
    ctx.fill();
    ctx.beginPath();
    for (let i = 0; i < row.length; i++) ctx[i ? 'lineTo' : 'moveTo'](x(k, d.freqs[i]), y(k, row[i]));
    const hot = hover && hover.k === k;
    ctx.strokeStyle = hot ? '#FFFFFF' : css(col);
    ctx.lineWidth = hot ? 2 : k === 0 ? 1.6 : 1.1;
    ctx.stroke();
  }
  if (hover && hover.k != null) {
    ctx.fillStyle = '#FFFFFF';
    ctx.beginPath();
    ctx.arc(x(hover.k, d.freqs[hover.i]), y(hover.k, d.db[hover.k][hover.i]), 3, 0, 2 * Math.PI);
    ctx.fill();
  }
}

function hoverWaterfall(mx, my, d) {
  const g = waterfallGeometry(d);
  let best = null;
  for (let k = 0; k < g.N; k++) {
    const u = (mx - g.pad.l - g.ox(k)) / g.plotW;
    if (u < 0 || u > 1) continue;
    const f = g.lo * Math.pow(g.hi / g.lo, u);
    const i = nearestIndex(d.freqs, f);
    const dist = Math.abs(my - g.y(k, d.db[k][i]));
    if (!best || dist < best.dist) best = { k, i, dist };
  }
  if (!best || best.dist > 24) return null;
  return { k: best.k, i: best.i, text: `${fmtHz(d.freqs[best.i])} · ${+d.times[best.k].toFixed(2)} ms · ${minus(d.db[best.k][best.i].toFixed(1))} dB` };
}

function nearestIndex(freqs, f) {
  let best = 0;
  for (let i = 1; i < freqs.length; i++) if (Math.abs(Math.log(freqs[i] / f)) < Math.abs(Math.log(freqs[best] / f))) best = i;
  return best;
}

// Spectrogram: frequency across, time down (the waterfall seen from above), dB as an amber glow.
const RAMP = [[0, '#16191E'], [0.25, '#24160A'], [0.5, '#6B3A07'], [0.75, '#D4860B'], [0.92, '#F5B02E'], [1, '#FFF1CC']].map(([u, c]) => [u, rgb(c)]);
function ramp(u) {
  u = clamp(u, 0, 1);
  for (let i = 1; i < RAMP.length; i++) {
    if (u <= RAMP[i][0]) {
      const [u0, c0] = RAMP[i - 1], [u1, c1] = RAMP[i];
      return mix(c0, c1, (u - u0) / (u1 - u0));
    }
  }
  return css(RAMP[RAMP.length - 1][1]);
}

function specGeometry(d) {
  const pad = { l: 52, r: 12, t: 22, b: 26 };
  const lo = d.freqs[0], hi = d.freqs[d.freqs.length - 1];
  const T = d.times.length;
  const x = (f) => pad.l + logPos(f, lo, hi) * (W - pad.l - pad.r);
  const rowH = (H - pad.t - pad.b) / T;
  const floor = range === 'room' ? -45 : -40;
  const t0 = d.times[0], t1 = d.times[T - 1];
  const ty = (t) => pad.t + ((t - t0) / (t1 - t0) * (T - 1) + 0.5) * rowH;
  return { pad, lo, hi, T, x, rowH, floor, t0, t1, ty };
}

function drawSpectrogram(p, d) {
  const g = specGeometry(d);
  cv.dataset.rows = String(g.T);
  const F = d.freqs.length;
  const edges = d.freqs.map((f, i) => (i === 0 ? g.x(f) : g.x(Math.sqrt(f * d.freqs[i - 1]))));
  edges.push(g.x(d.freqs[F - 1]));
  for (let k = 0; k < g.T; k++) {
    const y0 = g.pad.t + k * g.rowH;
    for (let i = 0; i < F; i++) {
      ctx.fillStyle = ramp((d.db[k][i] - g.floor) / -g.floor);
      ctx.fillRect(edges[i], y0, Math.max(1, edges[i + 1] - edges[i] + 0.5), g.rowH + 0.5);
    }
  }
  ctx.strokeStyle = 'rgba(255,255,255,0.12)';
  ctx.lineWidth = 1;
  for (const f of GRID_F) {
    if (f < g.lo * 0.999 || f > g.hi * 1.001) continue;
    line(g.x(f), g.pad.t, g.x(f), H - g.pad.b);
    freqLabel(p, f, g.x(f));
  }
  const tstep = PS.niceStep((g.t1 - g.t0) / 6);
  for (let t = Math.ceil(g.t0 / tstep) * tstep; t <= g.t1 + 1e-9; t += tstep) text(p, `${+t.toFixed(2)} ms`, g.pad.l - 6, g.ty(t) + 4, 'right');
  const kw = Math.min(120, W / 4), kx = W - g.pad.r - kw;
  for (let i = 0; i < kw; i++) {
    ctx.fillStyle = ramp(i / kw);
    ctx.fillRect(kx + i, 6, 1.5, 8);
  }
  text(p, `${minus(g.floor)} dB`, kx - 4, 14, 'right');
  text(p, '0', kx + kw + 2, 14, 'left');
  if (hover && hover.k != null) {
    ctx.strokeStyle = '#FFFFFF';
    ctx.strokeRect(edges[hover.i], g.pad.t + hover.k * g.rowH, Math.max(2, edges[hover.i + 1] - edges[hover.i]), g.rowH);
  }
}

function hoverSpectrogram(mx, my, d) {
  const g = specGeometry(d);
  const u = (mx - g.pad.l) / (W - g.pad.l - g.pad.r);
  const k = Math.floor((my - g.pad.t) / g.rowH);
  if (u < 0 || u > 1 || k < 0 || k >= g.T) return null;
  const i = nearestIndex(d.freqs, g.lo * Math.pow(g.hi / g.lo, u));
  return { k, i, text: `${fmtHz(d.freqs[i])} · ${+d.times[k].toFixed(1)} ms · ${minus(d.db[k][i].toFixed(1))} dB` };
}

// Line plots (overlay, distortion): log frequency across 20 Hz–20 kHz.
const LP = { l: 48, r: 12, t: 12, b: 26 };
const lx = (f) => LP.l + logPos(f, 20, 20000) * (W - LP.l - LP.r);
function yAxis(lo, hi) { return (v) => LP.t + (1 - (v - lo) / (hi - lo)) * (H - LP.t - LP.b); }

function freqGrid(p, fy, ticks, unitLabel) {
  ctx.strokeStyle = p.grid;
  ctx.lineWidth = 1;
  for (const f of GRID_F) {
    if (f < 20 || f > 20000) continue;
    line(lx(f), LP.t, lx(f), H - LP.b);
    freqLabel(p, f, lx(f));
  }
  for (const v of ticks) {
    line(LP.l, fy(v), W - LP.r, fy(v));
    text(p, v === 0 && !unitLabel ? '0 dB' : `${minus(+v.toFixed(2))}${unitLabel}`, LP.l - 6, fy(v) + 4, 'right');
  }
}

function trace(xs, ys, fy, color, width = 1.6, dash = null) {
  ctx.strokeStyle = color;
  ctx.lineWidth = width;
  ctx.lineJoin = 'round';
  ctx.setLineDash(dash || []);
  ctx.beginPath();
  let pen = false;
  for (let i = 0; i < xs.length; i++) {
    if (ys[i] == null || !Number.isFinite(ys[i])) { pen = false; continue; }
    ctx[pen ? 'lineTo' : 'moveTo'](xs[i], clamp(fy(ys[i]), LP.t, H - LP.b));
    pen = true;
  }
  ctx.stroke();
  ctx.setLineDash([]);
}

function median(xs) {
  if (!xs.length) return 0;
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.floor(s.length / 2)];
}

function normalised(r) {
  const how = $('#ov-norm').value;
  let shift = 0;
  if (how === 'mid') shift = -median(r.db.filter((_, i) => r.freqs[i] >= 300 && r.freqs[i] <= 3000));
  if (how === 'peak') shift = -Math.max(...r.db);
  return r.db.map((v) => v + shift);
}

function drawOverlay(p, rs) {
  cv.dataset.traces = String(rs.length);
  if (!rs.length) return;
  const all = rs.flatMap((r) => normalised(r));
  const top = Math.ceil((Math.max(...all) + 3) / 10) * 10;
  const bottom = top - 60;
  const fy = yAxis(bottom, top);
  const ticks = [];
  for (let v = bottom; v <= top; v += 10) ticks.push(v);
  freqGrid(p, fy, ticks, '');
  rs.forEach((r) => trace(r.freqs.map(lx), normalised(r), fy, p.traces[overlay.indexOf(r.id)] || p.text));
  if (hover && hover.x != null) {
    ctx.strokeStyle = 'rgba(255,255,255,0.4)';
    line(hover.x, LP.t, hover.x, H - LP.b);
  }
}

function hoverOverlay(mx, rs) {
  if (!rs.length || mx < LP.l || mx > W - LP.r) return null;
  const f = 20 * Math.pow(1000, (mx - LP.l) / (W - LP.l - LP.r));
  const takes = takeNumbers(list);
  const parts = rs.map((r) => {
    const i = nearestIndex(r.freqs, f);
    const m = byId(r.id);
    return `${m ? labelOf(m, takes) : r.id} ${minus(normalised(r)[i].toFixed(1))}`;
  });
  return { x: lx(f), text: `${fmtHz(f)} · ${parts.join(' · ')} dB` };
}

// Distortion: each harmonic in dB under the fundamental, across the excitation frequency; the noise in the same
// window dashed in grey (a harmonic near it is not resolved).
function distScale(d) {
  let lo = 0;
  for (const pt of d.points) for (const v of [...pt.h, ...(pt.noise || [])]) if (v != null && Number.isFinite(v)) lo = Math.min(lo, v);
  const bottom = Math.max(-140, Math.floor((lo - 5) / 20) * 20);
  return { bottom, top: 0 };
}

function drawDistortion(p, d) {
  const { bottom, top } = distScale(d);
  const fy = yAxis(bottom, top);
  const ticks = [];
  for (let v = bottom; v <= top; v += 20) ticks.push(v);
  freqGrid(p, fy, ticks, '');
  const xs = d.points.map((pt) => lx(pt.hz));
  if (d.points.some((pt) => pt.noise && pt.noise[0] != null)) trace(xs, d.points.map((pt) => pt.noise[0]), fy, p.text, 1, [4, 4]);
  d.orders.forEach((_, j) => trace(xs, d.points.map((pt) => pt.h[j]), fy, p.traces[(j + 2) % p.traces.length] || p.text, j === 0 ? 1.8 : 1.3));
  cv.dataset.traces = String(d.orders.length);
  if (hover && hover.x != null) {
    ctx.strokeStyle = 'rgba(255,255,255,0.4)';
    line(hover.x, LP.t, hover.x, H - LP.b);
  }
}

function hoverDistortion(mx, d) {
  if (!d.points.length || mx < LP.l || mx > W - LP.r) return null;
  const f = 20 * Math.pow(1000, (mx - LP.l) / (W - LP.l - LP.r));
  const i = nearestIndex(d.points.map((pt) => pt.hz), f);
  const pt = d.points[i];
  const hs = d.orders.map((o, j) => (pt.h[j] == null ? null : `H${o} ${minus(pt.h[j].toFixed(1))}`)).filter(Boolean);
  // THD is null where no harmonic is within the sweep: say so rather than a number.
  const thd = pt.thdPct == null ? '–' : `${pt.thdPct.toFixed(pt.thdPct < 1 ? 2 : 1)} %`;
  return { x: lx(pt.hz), text: `${fmtHz(pt.hz)} · THD ${thd}${hs.length ? ` · ${hs.join(' · ')} dB` : ''}` };
}

function renderDistLegend() {
  const ul = $('#dist-legend');
  ul.textContent = '';
  if (!plot || plot.view !== 'distortion') return;
  const cs = getComputedStyle(cv);
  plot.data.orders.forEach((o, j) => {
    const li = document.createElement('li');
    const sw = document.createElement('i');
    sw.style.color = cs.getPropertyValue(COLORS[(j + 2) % COLORS.length]).trim();
    li.append(sw, `H${o}`);
    ul.append(li);
  });
  const li = document.createElement('li');
  const sw = document.createElement('i');
  sw.style.borderTopStyle = 'dashed';
  sw.style.color = cs.getPropertyValue('--screen-text').trim();
  li.append(sw, 'Noise in the same window');
  ul.append(li);
}

// Phase & step: drawn by plots/phasestep.js. The measurement alone, or before (thin) and after (bold) a correction
// and/or an EQ, in the side's colour (ds.css: L amber, R blue); references in the design's grey, the first reflection
// in its accent.
function detailModel(data) {
  return { kind: detailKind, before: data.before, after: data.after, wrapped: !$('#unwrap').checked, labels: { before: 'Measured', after: data.afterLabel } };
}

function detailColours() {
  const cs = getComputedStyle(document.documentElement);
  const v = (n, fb) => cs.getPropertyValue(n).trim() || fb;
  return { L: v('--left', '#F5A524'), R: v('--right', '#6CB4FF'), LR: v('--both', '#ECEEF1'), ref: v('--text-3', '#868D98'), accent: v('--accent', '#F5A524') };
}

function drawDetail(p, data) {
  const c = detailColours();
  const sd = sideOf(byId(data.id) || { channel: -1 });
  const model = detailModel(data);
  const colour = c[sd];
  const drawn = PS.draw(ctx, W, H, { ...p, ref: c.ref, accent: c.accent }, model, colour, hover && hover.i);
  Object.assign(cv.dataset, {
    kind: detailKind, traces: String(drawn.traces), ticks: drawn.ticks.join(','), faded: drawn.faded ? '1' : '0',
    ideal: drawn.ideal ? '1' : '0', side: sd, query: data.query, trustedFrom: String(drawn.trustedFromHz ?? ''),
    reflection: drawn.reflectionMs == null ? '' : String(drawn.reflectionMs),
  });
  renderDetailKey(data, model, colour, c.ref);
}

// renderDetailKey fills the legend, the notes and "How to read this" when what they say changes.
function renderDetailKey(data, model, colour, ref) {
  const entries = PS.legend(model, colour);
  const notes = [];
  if (data.before.polarityFlipped) notes.push('The measurement’s polarity is inverted: it is drawn flipped.');
  if (data.after && data.after.polarityFlipped && data.after.correction) notes.push('Through the correction it is still inverted, and drawn flipped too.');
  if (data.after && data.after.correction) for (const n of data.after.correction.notes || []) notes.push(n);
  if (data.afterError) notes.push(`${data.afterWhat}: ${data.afterError}`);
  const how = PS.howToRead(detailKind, { flipped: data.before.polarityFlipped, trustedFromHz: data.before.trustedFromHz });
  const key = JSON.stringify([entries, notes, how, colour]);
  const host = $('#detail-tools');
  if (host.dataset.key === key) return;
  host.dataset.key = key;
  const ul = $('#detail-legend');
  ul.textContent = '';
  for (const e of entries) {
    const li = document.createElement('li');
    const sw = document.createElement('i');
    sw.style.color = e.color === 'ideal' ? ref : e.color;
    sw.style.borderTopWidth = `${Math.max(1, Math.round(e.width))}px`;
    sw.style.borderTopStyle = e.dash ? 'dashed' : 'solid';
    li.append(sw, document.createTextNode(e.label));
    ul.appendChild(li);
  }
  ul.hidden = entries.length < 2;
  $('#detail-note').textContent = notes.join(' ');
  const body = $('#how-read-body');
  body.textContent = '';
  for (const t of how) {
    const para = document.createElement('p');
    para.textContent = t;
    body.appendChild(para);
  }
}

function setReadout(t) {
  $('#readout').value = t || 'Point at the plot for a reading.';
}

function onPointer(e) {
  if (!plot || plot.view !== view) return;
  const r = cv.getBoundingClientRect();
  const mx = e.clientX - r.left, my = e.clientY - r.top;
  const d = plot.data;
  hover = view === 'waterfall' ? hoverWaterfall(mx, my, d)
    : view === 'spectrogram' ? hoverSpectrogram(mx, my, d)
      : view === 'overlay' ? hoverOverlay(mx, d)
        : view === 'distortion' ? hoverDistortion(mx, d)
          : PS.readout(detailModel(d), W, H, mx);
  setReadout(hover && hover.text);
  draw();
}

// ---- overlay legend ---------------------------------------------------------------------------------------------

function renderOverlayLegend() {
  const ul = $('#ov-legend');
  ul.textContent = '';
  const takes = takeNumbers(list);
  for (const id of overlay) {
    const m = byId(id);
    if (!m) continue;
    const li = document.createElement('li');
    const sw = document.createElement('i');
    sw.style.color = `var(${COLORS[overlay.indexOf(id)]})`;
    const name = document.createElement('span');
    name.className = 'name';
    name.textContent = labelOf(m, takes);
    const lab = document.createElement('label');
    lab.className = 'field';
    const inp = document.createElement('input');
    inp.type = 'number';
    inp.className = 'inp num';
    inp.step = '0.5'; inp.min = '0.5'; inp.max = '330';
    inp.value = shownGate(id);
    inp.setAttribute('aria-label', `Window for ${labelOf(m, takes)} in ms`);
    inp.addEventListener('change', () => {
      const v = Number(inp.value);
      if (!(v > 0)) { notice('The window wants a positive number of milliseconds'); return; }
      gates.set(id, v);
      loadPlot();
    });
    const span = document.createElement('span');
    span.className = 'lbl';
    span.textContent = 'ms';
    lab.append(inp, span);
    const rm = document.createElement('button');
    rm.type = 'button';
    rm.className = 'btn small quiet';
    rm.textContent = 'Remove';
    rm.addEventListener('click', () => pick(id));
    li.append(sw, name, lab, rm);
    ul.appendChild(li);
  }
}

// shownGate is the window a trace was drawn with, as the gateway resolved it.
function shownGate(id) {
  const r = plot && plot.view === 'overlay' && plot.data.find((x) => x.id === id);
  return r ? r.gateMs : '';
}

function overlayPreset(which) {
  const m = byId(selected);
  if (!m) return;
  let ids = [m.id];
  const usable = (x) => !isNoisy(x) && !x.archived;
  if (which === 'lr') {
    // A measurement of music: its session's state as stored, left, right and both together; else the other side.
    const same = m.live ? list.filter((x) => x.id !== m.id && x.live && x.live.session === m.live.session && x.live.state === m.live.state && !x.archived) : [];
    const order = ['L', 'R', 'LR'];
    if (same.length) ids = [...same, m].sort((a, b) => order.indexOf(sideOf(a)) - order.indexOf(sideOf(b))).map((x) => x.id);
    else {
      const o = counterpart(m);
      if (o) ids.push(o.id);
    }
  } else if (which === 'days') {
    const others = list.filter((x) => dayOf(x) !== dayOf(m) && subjectOf(x) === subjectOf(m) && sideOf(x) === sideOf(m) && usable(x));
    if (!others.length) { notice('No measurement like this one from another day'); return; }
    ids.push(others[0].id);
  } else if (which === 'drivers') {
    const drivers = list.filter((x) => subjectOf(x) === 'driver' && sideOf(x) === sideOf(m) && usable(x));
    const newest = drivers.length ? dayOf(drivers[0]) : '';
    const seen = new Set();
    ids = drivers.filter((x) => dayOf(x) === newest && !seen.has(x.name) && seen.add(x.name)).slice(0, MAX_OVERLAY).map((x) => x.id);
    if (!ids.length) { notice('No near-field driver measurements for this side'); return; }
  } else {
    ids = [];
  }
  overlay = ids;
  renderList();
  loadPlot();
}

// ---- managing measurements: rename, archive, delete, bulk export ------------------------------------------------

function startRename() {
  const m = byId(selected);
  if (!m) return;
  $('#an-title').hidden = true;
  $('#rename-form').hidden = false;
  $('#rename').disabled = true;
  const inp = $('#rename-input');
  inp.value = m.name || '';
  inp.focus();
  inp.select();
}

function cancelRename() {
  $('#an-title').hidden = false;
  $('#rename-form').hidden = true;
  $('#rename-error').hidden = true;
  $('#rename').disabled = !selected;
}

async function saveRename(e) {
  e.preventDefault();
  const id = selected;
  const name = $('#rename-input').value.trim();
  const m = byId(id);
  if (!m) return;
  if (name === (m.name || '')) { cancelRename(); return; }
  const r = await request('PATCH', `/api/measure/${enc(id)}`, { name });
  if (r.error) {
    $('#rename-error').textContent = `Not renamed: ${r.error}`;
    $('#rename-error').hidden = false;
    return;
  }
  replace(r.data);
  cancelRename();
  renderHead();
  renderList();
  renderOverlayLegend();
  toast(`Renamed to “${r.data.name}”.`, { key: 'library', timeout: 4000 });
}

/** Puts a measurement the gateway returned in place of the listed one (its summary, without the impulse). */
function replace(m) {
  const i = list.findIndex((x) => x.id === m.id);
  if (i >= 0) list[i] = { ...list[i], ...m, archived: m.archived || undefined };
}

async function setArchived(ids, on) {
  const failed = [];
  for (const id of ids) {
    const r = await request('PATCH', `/api/measure/${enc(id)}`, { archived: on });
    if (r.error) failed.push(`${byId(id)?.name || id}: ${r.error}`);
    else replace(r.data);
  }
  checked.clear();
  renderHead();
  renderList();
  if (failed.length) notice(`Not ${on ? 'archived' : 'restored'}: ${failed.join('; ')}`);
  else {
    const what = ids.length === 1 ? `“${byId(ids[0])?.name || ids[0]}”` : plural(ids.length, 'measurement');
    toast(on ? `Archived ${what}. Show archived brings it back.` : `Restored ${what}.`, {
      key: 'library', timeout: 8000, action: 'Undo', onAction: () => setArchived(ids, !on),
    });
  }
}

/** What deleting these measurements does besides removing them: the groups that use them, notes that orphan. */
function deleteConsequences(ids) {
  const lines = [];
  for (const g of measureGroups) {
    const hit = ids.filter((id) => g.left.includes(id) || g.right.includes(id));
    if (hit.length) lines.push(`Group “${g.name}” uses ${hit.length === 1 ? 'it' : `${hit.length} of them`}: the group will list ${hit.length === 1 ? 'it' : 'them'} as missing and its average refuses until it is redefined.`);
  }
  const noted = ids.map((id) => ({ id, n: notesOf('measurement', id).length })).filter((x) => x.n);
  if (noted.length) {
    const n = noted.reduce((a, x) => a + x.n, 0);
    lines.push(`${plural(n, 'note')} on ${ids.length === 1 ? 'it' : 'them'} will be kept as orphans in Library › Manage, where they can be restored onto another measurement or cleared.`);
  }
  lines.push('Archive instead keeps it out of the lists and pickers without losing anything.');
  return lines;
}

async function deleteMeasurements(ids) {
  // The groups may have changed since the page loaded (another page, or an earlier delete): warn from what is stored.
  try { measureGroups = (await api('/api/measure-groups')).groups || []; } catch { /* keep the last known */ }
  const takes = takeNumbers(list);
  const names = ids.map((id) => (byId(id) ? labelOf(byId(id), takes) : id));
  const body = document.createElement('div');
  const p = document.createElement('p');
  p.textContent = ids.length === 1
    ? `“${names[0]}” (${ids[0]}) is deleted from the gateway for good, with its impulse. Export it first if you may want it again.`
    : `These ${ids.length} measurements are deleted from the gateway for good, with their impulses: ${names.join(', ')}.`;
  const ul = document.createElement('ul');
  for (const line of deleteConsequences(ids)) { const li = document.createElement('li'); li.textContent = line; ul.append(li); }
  body.append(p, ul);
  const ok = await confirmDialog({ title: ids.length === 1 ? 'Delete this measurement?' : `Delete ${ids.length} measurements?`, body, confirm: ids.length === 1 ? 'Delete' : `Delete ${ids.length}`, danger: true });
  if (!ok) return;
  const failed = [];
  for (const id of ids) {
    const r = await request('DELETE', `/api/measure/${enc(id)}`);
    if (r.error) { failed.push(`${byId(id)?.name || id}: ${r.error}`); continue; }
    list = list.filter((m) => m.id !== id);
    overlay = overlay.filter((x) => x !== id);
    checked.delete(id);
  }
  loadPrefs(); // the notes moved to the orphans
  if (failed.length) notice(`Not deleted: ${failed.join('; ')}`);
  else toast(ids.length === 1 ? `Deleted “${names[0]}”.` : `Deleted ${ids.length} measurements.`, { key: 'library', timeout: 5000 });
  if (!byId(selected)) {
    selected = null;
    const live = list.filter((m) => !m.archived);
    const next = live.find((m) => !isNoisy(m)) || live[0] || list[0];
    if (next) select(next.id, false);
    else { plot = null; draw(); showMsg('No measurements stored yet. Take one on the Measure page.'); $('#an-title').textContent = 'No measurements yet'; renderList(); }
  } else renderList();
}

function download(blob, name) {
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = name;
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(a.href), 30000);
}

async function exportZip(ids) {
  const btn = $('#bulk-zip');
  btn.disabled = true;
  const label = btn.textContent;
  const takes = takeNumbers(list);
  const ms = ids.map(byId).filter(Boolean);
  const names = uniqueNames(ms.map((m) => labelOf(m, takes)));
  const files = [];
  try {
    for (let i = 0; i < ms.length; i++) {
      btn.textContent = `Fetching ${i + 1} of ${ms.length}…`;
      const res = await fetch(`/api/measure/${enc(ms[i].id)}/wav`);
      if (!res.ok) throw new Error(`${ms[i].name || ms[i].id}: the gateway answered ${res.status}`);
      files.push({ name: names[i], data: new Uint8Array(await res.arrayBuffer()), date: new Date(ms[i].at) });
    }
    const stamp = new Date().toISOString().slice(0, 10);
    download(new Blob([zipStore(files)], { type: 'application/zip' }), `odx-measurements-${stamp}.zip`);
  } catch (e) {
    notice(`Export failed: ${e.message || e}`);
  } finally {
    btn.disabled = false;
    btn.textContent = label;
  }
}

async function downloadEach(ids) {
  const takes = takeNumbers(list);
  const ms = ids.map(byId).filter(Boolean);
  const names = uniqueNames(ms.map((m) => labelOf(m, takes)));
  for (let i = 0; i < ms.length; i++) {
    const a = document.createElement('a');
    a.href = `/api/measure/${enc(ms[i].id)}/wav`;
    a.download = names[i];
    document.body.append(a);
    a.click();
    a.remove();
    await new Promise((r) => setTimeout(r, 250)); // browsers drop downloads started in the same instant
  }
}

// ---- wiring -----------------------------------------------------------------------------------------------------

function wire() {
  const q = new URLSearchParams(location.search);
  if (VIEWS.includes(q.get('view'))) view = q.get('view');
  if (q.get('eq')) eq = q.get('eq');
  if (q.get('archived') === '1') $('#show-archived').checked = true; // Manage's "archived measurements" link
  for (const t of VIEWS) $(`#tab-${t}`).addEventListener('click', () => setView(t));
  for (const b of $('#range-group').querySelectorAll('button')) b.addEventListener('click', () => { range = b.dataset.range; renderControls(); loadPlot(); });
  for (const b of $('#sub-detail').querySelectorAll('button')) b.addEventListener('click', () => {
    const refetch = $('#excess').checked && (detailKind === 'phase') !== (b.dataset.detail === 'phase'); // excess applies to phase only
    detailKind = b.dataset.detail; hover = null; setReadout(); renderControls();
    if (refetch) loadPlot(); else draw();
  });
  for (const b of document.querySelectorAll('[data-fraction]')) b.addEventListener('click', () => { fraction = Number(b.dataset.fraction); renderControls(); loadDecay(); });
  $('#eq').addEventListener('change', () => { eq = $('#eq').value; saveURL(); reload(); });
  $('#unwrap').addEventListener('change', draw);
  $('#excess').addEventListener('change', loadPlot);
  $('#corr').addEventListener('change', () => { corr = $('#corr').value; loadPlot(); });
  $('#gate').addEventListener('change', () => {
    const v = Number($('#gate').value);
    if (!(v > 0)) { notice('The window wants a positive number of milliseconds'); return; }
    gates.set(selected, v);
    loadPlot();
  });
  $('#swap-side').addEventListener('click', () => {
    const target = $('#swap-side').dataset.target;
    if (target) select(target, true);
  });
  $('#ov-lr').addEventListener('click', () => overlayPreset('lr'));
  $('#ov-days').addEventListener('click', () => overlayPreset('days'));
  $('#ov-drivers').addEventListener('click', () => overlayPreset('drivers'));
  $('#ov-clear').addEventListener('click', () => overlayPreset('clear'));
  $('#ov-norm').addEventListener('change', draw);
  // The list: filter, search, noisy and archived takes, selection for bulk actions.
  for (const b of $('#filters').querySelectorAll('button')) b.addEventListener('click', () => {
    subject = b.dataset.subject;
    for (const x of $('#filters').querySelectorAll('button')) x.setAttribute('aria-pressed', String(x === b));
    renderList();
  });
  $('#search').addEventListener('input', () => { query = $('#search').value; renderList(); });
  $('#hide-noisy').addEventListener('change', renderList);
  $('#show-archived').addEventListener('change', renderList);
  $('#select-all').addEventListener('change', () => {
    const rows = visible();
    if ($('#select-all').checked) for (const m of rows) checked.add(m.id);
    else for (const m of rows) checked.delete(m.id);
    renderList();
  });
  $('#bulk-clear').addEventListener('click', () => { checked.clear(); renderList(); });
  $('#bulk-zip').addEventListener('click', () => exportZip([...checked]));
  $('#bulk-each').addEventListener('click', () => downloadEach([...checked]));
  $('#bulk-archive').addEventListener('click', () => {
    const ids = [...checked];
    setArchived(ids, !ids.every((id) => byId(id)?.archived));
  });
  $('#bulk-delete').addEventListener('click', () => deleteMeasurements([...checked]));
  $('#list-toggle').addEventListener('click', () => setListOpen($('#list-toggle').getAttribute('aria-expanded') !== 'true'));
  // The shown measurement: rename inline, export, and the overflow menu.
  $('#rename').addEventListener('click', startRename);
  $('#rename-cancel').addEventListener('click', cancelRename);
  $('#rename-form').addEventListener('submit', saveRename);
  $('#rename-input').addEventListener('keydown', (e) => { if (e.key === 'Escape') cancelRename(); });
  overflowMenu($('#more'), () => {
    const m = byId(selected);
    if (!m) return [];
    return [
      m.archived
        ? { label: 'Restore from the archive', onSelect: () => setArchived([m.id], false) }
        : { label: 'Archive', onSelect: () => setArchived([m.id], true) },
      { label: 'Delete…', danger: true, onSelect: () => deleteMeasurements([m.id]) },
    ];
  });
  cv.addEventListener('pointermove', onPointer);
  cv.addEventListener('pointerdown', onPointer);
  cv.addEventListener('pointerleave', () => { if (hover) { hover = null; setReadout(); draw(); } });
  new ResizeObserver(() => draw()).observe(cv);
  // Sets are saved on other pages; coming back here re-lists them, so an overwritten set is not simulated stale.
  window.addEventListener('focus', loadSets);
  document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'visible') loadSets(); });
  measurementNotes = notesPanel($('#an-notes'), () => (selected ? { kind: 'measurement', name: selected, title: 'Notes on this measurement' } : null));
  onPrefs(() => { renderEQ(); renderCorr(); });
  loadPrefs();
  renderEQ();
  renderControls();
  watchUnit();
  loadSets();
  loadList().then(() => { document.body.dataset.ready = '1'; });
}

wire();
