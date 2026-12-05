// Tune 1 · Measure (board 04), a wizard: first one choice, Speaker or Room (Speaker first), then Auto or Manual for
// it (remembered per viewer), then one decision per screen. Room: the seat, ending in a room EQ. Auto: the microphone
// (the DEQX's own in setup mode, or an external one), the target curve, then the whole seat measurement runs on its
// own (tuneflow.js). Manual: the microphone, what and how, then the takes one by one; the session ends in a room EQ
// to fine-tune. Speaker: both speakers at 1 m, measured uncorrected (setup mode's flat filter, or the profile's
// bypass with the room EQ off), ending in a correction installed as a new profile (Auto) or when asked (Manual, which
// also takes one driver near-field). All share the run view (tunerun.js: the room with the playing side lit, and a
// log) and a result with Compare, Keep or Go back (tuneresult.js for the EQ, tunespeaker.js for the profile). Every
// take records what it measured (subject), why (purpose) and any tag. Disabled actions say why, with the fix.

import { $, request, toast, setBlocked, confirmDialog } from './ds.js';
import { displayName, eqStatus, fmtDb, fmtWhen, minus, plural, sameBands, setLabel } from './format.js';
import {
  OUTPUTS, SUBJECTS, SESSION_KEY, isNoisy, labelOf, playedText, retakeParams, sessionsOf, sideOf, sideClass, subjectOf, takeNumbers,
} from './measlib.js';
import { refreshSteps, setTuneStep } from './shell.js';
import { TuneRun, TARGET_TOP_HZ, TARGET_BANDS, UNIT_OUTPUTS, UNIT_LEVEL_DB, SPEAKER_DEFAULTS, flatBands, newProfileName, runId, stamp, stoppedError } from './tuneflow.js';
import { RunView, POSITIONS, svgEl } from './tunerun.js';
import { noteSnapshot } from './gwclock.js';
import { ResultView, readDecision, writeDecision, decisionText, applyEQ } from './tuneresult.js';
import { SpeakerResult, profileDecisionText } from './tunespeaker.js';
import {
  Recorder, CLIP, SWEEP, UMIK, canRecord, encodeWAV, base64, recordFromStreamer, autoMeasureBody, keptOf, MicPicker,
} from './micrec.js';

const esc = (s) => String(s).replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);

const MODE_KEY = 'odx.tune.mode.'; // + the job: the viewer's last choice for it, 'auto' or 'manual'
const TARGET_KEY = 'odx.tune.target'; // the target Auto last matched to (a preset's id)
// Each job's screens per mode, in order, and their names in the step bar.
const FLOWS = {
  room: { auto: ['mic', 'target', 'run', 'result'], manual: ['mic', 'how', 'run', 'result'] },
  speaker: { auto: ['mic', 'place', 'run', 'sresult'], manual: ['mic', 'how', 'run', 'sresult'] },
};
const SCREEN_NAMES = { mic: 'Microphone', target: 'Target', place: 'Mic placement', how: 'What and how', run: 'Measure', result: 'Room EQ', sresult: 'Correction' };
const JOB_NAMES = { room: 'Room', speaker: 'Speaker' };
// What Auto and Manual do, for each job.
const MODE_TEXT = {
  room: {
    auto: 'Pick the microphone and a target curve. It finds the level, sweeps both speakers at your seat, retakes what disagrees and ends with a room EQ matched to the target. About five minutes in a quiet room.',
    manual: 'Every setting yours: the seat at several mic positions, the level, the sweep and how it plays, the target. A seat session ends with a room EQ you fine-tune.',
  },
  speaker: {
    auto: 'Put the mic 1 m in front of each speaker in turn. Both are swept uncorrected, the correction is designed with the usual settings and installed as a new profile for you to compare.',
    manual: 'Every setting yours: the time gate, smoothing, boost and cut, one design for both sides, the sweep. One speaker at a time, or one driver near-field; you install the correction when you like it.',
  },
};
const DRIVER_NAMES = ['sub', 'bass / main', 'mid']; // outputs 0/1, 2/3, 4/5
const LEVEL_DEFAULT = { speaker: -32, driver: -56, seat: -32 };

// Microphone recording (from the record page): rates the gateway generates sweeps at, the UMIK found by its label.
const RATES = [44100, 48000, 88200, 96000];
const LATENCY_S = 1.0;
const WIRELESS_EXTRA_S = 4; // AirPlay buffers ~2 s, Bluetooth and network streamers similar or more
const SELF_MARGIN_S = 8;
const COUNTDOWN = 3;
const UMIK_DBFS_AT_94 = -18;

// ---- page state ----------------------------------------------------------------------------------------------------

const page = {
  subject: 'seat',
  side: 'L',
  method: 'unit',
  purposeTouched: false,
  nameTouched: false,
  tagFromUrl: '',
  retake: null, // {id, label, channel, level?, filter, outputs, name, noisy}
  job: null, // 'speaker' | 'room' once chosen
  mode: null, // 'auto' | 'manual' once chosen
  spk: {}, // Manual speaker: this session's 1 m takes, {L, R} measurement ids
  screen: 'choose',
  target: 'harman2013', // the target curve's preset id (Auto's tiles and Manual's list share it)
  groupEq: [], // the EQ that played while this session's seat takes were recorded (normal playback only)
};
let presets = []; // GET /api/roomeq/targets
let hasResult = false; // the result screen has something to show
let hasSResult = false; // the speaker result screen has something to show
let speakerResult = null;
let micPrompt = null; // the run waiting for the mic to be moved: {resolve, reject}
let runView = null;
let resultView = null;
let unit = null; // the latest snapshot
let status = null; // GET /api/measure
let groups = [];
let pollTimer = null;
let busy = false; // a take or position is in progress (either method)
let made = 0; // takes stored from this page since it opened
let showNoisy = false;

// The seat session: one entry per position, {state: pending|done|skipped, L, R, partialL}.
let steps = [];
let groupBuilt = false;
let savedGroup = ''; // the group this session saved, which a later redo updates
let renderedKey = '';

// Microphone.
let cals = [];
const recorder = new Recorder(); // this device's microphone, open or not (shared by Any mic and Automatic)
let peakHold = { db: -Infinity, at: 0 };
let run = null; // the recording in progress: {cancelled, source, onStopped}
let secureURL = '';

// Any mic: the gateway computer's microphones (GET /api/capture/devices: {host, devices, device, problem} or {error}),
// this browser's (known once allowed), and the one picked to record: {where: 'gateway', name} or {where: 'browser',
// deviceId, label}; null until one is. A mic on the gateway records only what the streamer plays.
// The model is micrec.js's MicPicker, shared with Validate: the last mic picked on either page is the one both start with.
const mic = new MicPicker({
  request, recorder, open: (id) => openMic(id), close: () => stopMic(), fail: (t) => fail(t),
  onOpened: (settings, outputs) => { renderDevices(); showInput(settings); if (outputs) fillSinks(outputs); },
  onChange: () => render(),
});

// Result.
let shown = null; // full measurement (with h and response)
let previous = null; // the take before it, drawn faint
let distortion = null;
let view = 'response';
let gateOverride = null;

// ---- gateway -------------------------------------------------------------------------------------------------------

async function api(method, path, body, opts) {
  const r = await request(method, path, body, opts);
  if (r.error) throw new Error(r.error);
  return r.data;
}
const fail = (msg) => toast(msg, { key: 'measure', timeout: 9000 });

async function refreshStatus() {
  const r = await request('GET', '/api/measure');
  status = r.error ? null : r.data;
  if (r.error) $('#mode-text').textContent = `Measurements unavailable: ${r.error}`;
  if (status && status.running && !pollTimer) pollTimer = setInterval(refreshStatus, 1000);
  if (status && !status.running && pollTimer && !busy) { clearInterval(pollTimer); pollTimer = null; }
  render();
}

async function refreshGroups() {
  const r = await request('GET', '/api/measure-groups');
  groups = r.error ? [] : r.data.groups || [];
}

function watchUnit() {
  const es = new EventSource('/api/events');
  es.addEventListener('state', (e) => {
    const was = unit && unit.source;
    unit = JSON.parse(e.data);
    noteSnapshot(unit); // the gateway's zone, for the stamps in names and run ids
    if (was !== undefined && unit.source !== was) refreshStatus(); // setup mode engaged or ended
    if (unit.setupUrl) $('#vendor-link').href = unit.setupUrl;
    renderContext();
    render();
  });
}

const maxSweep = () => (status ? status.maxSweepDb : -20);
const measurements = () => (status && status.measurements) || [];

// ---- what ----------------------------------------------------------------------------------------------------------

function buildSubjects() {
  const host = $('#subjects');
  for (const s of SUBJECTS) {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'tile subject';
    b.setAttribute('role', 'radio');
    b.dataset.subject = s.id;
    b.innerHTML = `<span class="tile-name"><span class="radio-dot" aria-hidden="true"></span>${esc(s.name)}</span><span class="tile-sub">${esc(s.desc)}</span>`;
    b.addEventListener('click', () => setSubject(s.id));
    host.append(b);
  }
}

function setSubject(id, { keepLevel = false } = {}) {
  const changed = page.subject !== id;
  page.subject = id;
  if (page.mode === 'manual' && page.job) page.job = id === 'seat' ? 'room' : 'speaker'; // what is measured is the job
  if (changed && !keepLevel) $('#level').value = String(LEVEL_DEFAULT[id]);
  if (changed) clearRetake();
  fillOutputs({ reset: changed });
  if (id === 'seat' && !steps.length) resizeSteps();
  render();
}

function setSide(s) {
  page.side = s;
  fillOutputs();
  render();
}

// The outputs a speaker or driver take can play through, for the chosen side (tweeters 6 and 7 are never swept).
function fillOutputs({ reset = false } = {}) {
  const sel = $('#output');
  // The same driver on the other side when the side changes; the subject's default when the subject does.
  const was = sel.value === '' ? NaN : Number(sel.value);
  const keep = reset || Number.isNaN(was) ? '' : String(was < 0 ? (page.side === 'L' ? -1 : -2) : was - (was % 2) + (page.side === 'L' ? 0 : 1));
  sel.textContent = '';
  const base = page.side === 'L' ? 0 : 1;
  if (page.subject === 'speaker') sel.append(new Option(`Whole ${page.side === 'L' ? 'left' : 'right'} speaker`, String(page.side === 'L' ? -1 : -2)));
  for (let o = base; o <= 5; o += 2) sel.append(new Option(`${OUTPUTS[o]} (${o + 1})`, String(o)));
  sel.append(Object.assign(new Option(`${OUTPUTS[base + 6]} (${base + 7}) · never swept`, String(base + 6)), { disabled: true }));
  const vals = [...sel.options].filter((o) => !o.disabled).map((o) => o.value);
  sel.value = vals.includes(keep) ? keep : page.subject === 'driver' ? String(base + 4) : vals[0];
  // The outputs a whole-side sweep's measurement filter goes on: the side's bass / main by default.
  if (page.method === 'unit' && !$('#outputs').dataset.touched) $('#outputs').value = page.subject === 'seat' ? '2,3' : page.side === 'L' ? '2' : '3';
}

const takeChannel = () => Number($('#output').value);

/** The name a take gets unless the user wrote one. */
function autoName(channel = takeChannel(), pos) {
  const sideWord = sideOf({ channel }) === 'L' ? 'left' : 'right';
  if (page.subject === 'seat') return `${groupName()} pos ${pos} ${sideOf({ channel })}`;
  if (page.subject === 'speaker') return `speaker ${sideWord} 1 m${channel >= 0 ? ` (output ${channel + 1})` : ''}`;
  return `${sideOf({ channel })} ${DRIVER_NAMES[Math.floor(channel / 2)] || 'driver'} near-field`;
}

function groupName() {
  return $('#group-name').value.trim() || 'seat';
}

// ---- purpose -------------------------------------------------------------------------------------------------------

/** Validation when asked (URL or a tag), or a seat measured through normal playback while a fix is in place. */
function inferredPurpose() {
  if (page.tagFromUrl || $('#tag').value.trim()) return { purpose: 'validation', why: 'a tag names what is being checked' };
  if (page.subject === 'seat' && page.method !== 'unit' && unit && unit.connected) {
    const active = (unit.profiles || []).find((p) => p.name === unit.profile);
    const correction = active && !active.builtIn && !unit.bypassed;
    const eq = !unit.peqOff && (unit.peq || []).length > 0;
    if (correction || eq) {
      const what = [correction && displayName(unit.profile), eq && plural(unit.peq.length, 'EQ band')].filter(Boolean).join(' and ');
      return { purpose: 'validation', why: `the seat through normal playback while ${what} play` };
    }
  }
  return { purpose: 'design', why: page.method === 'unit' ? 'setup mode measures without the correction' : 'nothing is corrected yet' };
}

function renderPurpose() {
  const inf = inferredPurpose();
  if (!page.purposeTouched) $('#purpose').value = inf.purpose;
  const chosen = $('#purpose').value;
  $('#purpose-note').textContent = page.purposeTouched && chosen !== inf.purpose
    ? `Set by you. The page would have said ${inf.purpose}: ${inf.why}.`
    : `${chosen === 'validation' ? 'Validation' : 'Design'}, because ${inf.why}. Change it if that is wrong.`;
}

// ---- seat positions ------------------------------------------------------------------------------------------------

const currentStep = () => steps.findIndex((s) => s.state === 'pending');
const doneSteps = () => steps.filter((s) => s.state === 'done');

function resizeSteps() {
  const n = Number($('#positions').value);
  steps = Array.from({ length: n }, (_, i) => steps[i] || { state: 'pending' });
  saveSession();
  render();
}

function saveSession() {
  try {
    // A position half done (the left swept, the right failed) is a session in progress too.
    if (page.subject !== 'seat' || groupBuilt || !(doneSteps().length || steps.some((s) => s.partialL))) { localStorage.removeItem(SESSION_KEY); return; }
    localStorage.setItem(SESSION_KEY, JSON.stringify({
      name: groupName(), total: steps.filter((s) => s.state !== 'skipped').length, done: doneSteps().length,
      steps, method: page.method, purpose: $('#purpose').value, positions: steps.length,
      // The run's identity and how far each position's takes have counted: a reloaded session is the same run.
      run: manual.run, takes: [...manual.takes],
    }));
  } catch { /* no storage: the stepper falls back to the sweep count */ }
}

// A session in progress survives a reload: its positions come back, without sweeps that were deleted since.
function restoreSession() {
  let s;
  try { s = JSON.parse(localStorage.getItem(SESSION_KEY) || 'null'); } catch { s = null; }
  if (!s || !Array.isArray(s.steps)) return false;
  const have = new Set(measurements().map((m) => m.id));
  page.subject = 'seat';
  $('#group-name').value = s.name || 'seat';
  $('#positions').value = String(s.steps.length);
  steps = s.steps.map((st) => {
    if (st.state === 'done' && (!have.has(st.L) || !have.has(st.R))) return { state: 'pending', partialL: have.has(st.L) ? st.L : undefined };
    if (st.partialL && !have.has(st.partialL)) return { state: st.state };
    return st;
  });
  if (s.method) { setMethod(s.method, { quiet: true }); page.methodChosen = true; }
  if (s.purpose) { $('#purpose').value = s.purpose; page.purposeTouched = true; }
  // The session's run goes on: the same id, the takes counted on (a retry after a reload is not take 1 again).
  if (s.run && typeof s.run.id === 'string' && s.run.kind === 'manual') {
    manual.run = { id: s.run.id, kind: 'manual' };
    manual.takes = new Map(Array.isArray(s.takes) ? s.takes.filter((e) => Array.isArray(e) && Number.isInteger(e[1])) : []);
  }
  return true;
}

function renderSteps(canSweep) {
  const cur = currentStep();
  // Rebuilt only when it changes: a status update every second must not take the focus off a button.
  const key = JSON.stringify({ steps, cur, canSweep, busy });
  if (key === renderedKey) return;
  renderedKey = key;
  const ol = $('#steps');
  const focused = ol.contains(document.activeElement) ? document.activeElement.getAttribute('aria-label') : null;
  ol.textContent = '';
  steps.forEach((s, i) => {
    const li = document.createElement('li');
    li.dataset.state = i === cur ? 'current' : s.state;
    let note = { done: 'L + R done', skipped: 'skipped', current: 'next', pending: '' }[li.dataset.state];
    if (s.partialL) note = s.state === 'done' ? 'left redone, right still to do' : 'left swept, right still to do';
    const mark = s.state === 'done' ? '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M5 12l5 5 9-10"/></svg>' : String(i + 1);
    li.innerHTML = `<span class="pos-n">${mark}</span><span class="pos-label">${esc(POSITIONS[i].label)}</span><span class="pos-note">${note}</span>`;
    const act = document.createElement('span');
    act.className = 'pos-act';
    const button = (text, disabled, fn) => {
      const b = document.createElement('button');
      b.type = 'button';
      b.className = 'btn quiet small';
      b.textContent = text;
      b.disabled = disabled;
      b.setAttribute('aria-label', `${text} position ${i + 1}`);
      b.addEventListener('click', fn);
      act.append(b);
    };
    if (s.state === 'done') button('Redo', !canSweep, () => sweepPosition(i));
    if (s.state === 'pending') button('Skip', busy, () => {
      // As the main Skip: a position whose left side is in is finished by sweeping the right, not skipped.
      if (s.partialL) { fail('The left side of this position is in: sweep the right to finish it.'); return; }
      s.state = 'skipped'; setStage(nextHint()); saveSession(); render(); maybeFinish();
    });
    if (s.state === 'skipped') button('Undo skip', busy, () => { s.state = 'pending'; setStage(nextHint()); saveSession(); render(); });
    li.append(act);
    ol.append(li);
  });
  if (focused) [...ol.querySelectorAll('button')].find((b) => b.getAttribute('aria-label') === focused)?.focus();
}

/**
 * The run view's drawing: a Manual seat session's positions around the head; for the speaker, the mic 1 m in front of
 * the one measured; else the speakers and the seat.
 */
function drawPlan() {
  const seatPlan = page.mode === 'manual' && page.subject === 'seat' && !page.retake;
  const micAt = page.job !== 'speaker' ? '' : page.mode === 'auto' ? page.micAt || 'L' : page.side;
  runView.setPlan(seatPlan ? { steps: steps.map((s) => ({ state: s.state })), cur: currentStep() } : { steps: [], cur: -1, micAt });
}

/** The EQ playing now, as bands ([] when it is off). */
const playingEq = () => (unit && !unit.peqOff ? (unit.peq || []).map((b) => ({ ...b })) : []);

function nextHint() {
  const next = currentStep();
  return next >= 0 ? `Move the mic to position ${next + 1}: ${POSITIONS[next].label.toLowerCase()}.` : '';
}

/** Runs one take with its side lit in the run view and a line in its log. */
async function announced(side, text, fn) {
  runView.handle({ kind: 'sweep', side, text });
  try {
    return await fn();
  } finally {
    runView.handle({ kind: 'idle' });
  }
}

/** Sweeps one position: left then right; a left kept from a try whose right failed is used as it is. */
async function sweepPosition(i) {
  const block = runBlocker({ redo: steps[i].state === 'done' });
  if (block) { fail(block.reason); return; }
  const outs = seatOutputs();
  if (page.method === 'unit' && !outs) return;
  busy = true;
  render();
  const step = steps[i];
  const ids = step.partialL ? { L: step.partialL } : {};
  // Through normal playback the takes hold the EQ that plays: noted at the session's first take, for the design to
  // take it back out by its model.
  if (!doneSteps().length && !steps.some((s) => s.partialL)) page.groupEq = page.method !== 'unit' ? playingEq() : [];
  try {
    if (viaStreamer() && !ids.L) {
      // Both sides in one playback, so the unit stays on the streamer between them.
      setStage(`Position ${i + 1}: measuring the left side, then the right, through the streamer. Stay quiet.`, true);
      let ms;
      try {
        const ctxFields = { purpose: $('#purpose').value, subject: page.subject, run: manualRun('L', i + 1) };
        manualRun('R', i + 1); // both sides in one playback: the right's take is numbered alike
        ms = await announced('L', `Position ${i + 1} · left, then right`, () => autoTake({ side: 'both', name: `${groupName()} pos ${i + 1}`, ctxFields }));
      } catch (e) {
        // The left side may be stored already: keep it, so a retry measures only the right.
        if (e.kept && e.kept.length) { ids.L = step.partialL = e.kept[0]; saveSession(); }
        if (!e.stopped) throw e;
        ms = null;
      }
      if (!ms) { setStage(`Position ${i + 1} was not finished.`); return; }
      ids.L = ms[0].id;
      ids.R = ms[1].id;
    }
    for (const [side, channel] of [['L', -1], ['R', -2]]) {
      if (ids[side]) continue;
      setStage(`Position ${i + 1}: ${page.method === 'unit' ? 'sweeping' : 'measuring'} the ${side === 'L' ? 'left' : 'right'} side. Stay quiet.`, true);
      const m = await announced(side, `Position ${i + 1} · ${side === 'L' ? 'left' : 'right'}`, () => takeOne({ channel, name: autoName(channel, i + 1), outputs: outs ? [side === 'L' ? outs[0] : outs[1]] : [], pos: i + 1 }));
      if (!m) { setStage(`Position ${i + 1} was not finished.`); return; } // cancelled
      ids[side] = m.id;
      if (side === 'L') step.partialL = m.id;
    }
    const old = step.state === 'done' ? [step.L, step.R] : [];
    steps[i] = { state: 'done', L: ids.L, R: ids.R };
    saveSession();
    refreshSteps();
    // A redo after the group was saved updates that group first, so the sweeps it replaced are no longer in use.
    if (groupBuilt && savedGroup) await putGroup(savedGroup);
    const kept = await removeReplaced(old);
    setStage(`Position ${i + 1} done. ${kept}${nextHint()}`);
  } catch (e) {
    setStage(`Position ${i + 1} was not finished: ${e.message}`);
    fail(e.message);
  } finally {
    busy = false;
    saveSession();
    await refreshStatus();
  }
  maybeFinish();
}

// The sweeps a redo replaced are deleted, unless a stored group still uses them.
async function removeReplaced(ids) {
  ids = ids.filter(Boolean);
  if (!ids.length) return '';
  let stored;
  try {
    stored = (await api('GET', '/api/measure-groups')).groups || [];
  } catch (e) {
    return `Its earlier sweeps were kept: the stored groups could not be checked (${e.message}). `;
  }
  const users = stored.filter((g) => ids.some((id) => g.left.includes(id) || g.right.includes(id))).map((g) => `"${g.name}"`);
  if (users.length) return `Its earlier sweeps were kept: group ${users.join(', ')} still uses them. `;
  for (const id of ids) {
    const r = await request('DELETE', `/api/measure/${encodeURIComponent(id)}`);
    if (r.error) fail(r.error);
  }
  return '';
}

const minPositions = () => ($('#purpose').value === 'validation' ? 1 : 2); // an average needs two

function maybeFinish() {
  if (!busy && currentStep() < 0 && doneSteps().length >= minPositions() && !groupBuilt) buildGroup();
}

/** Stores the done positions under name, centre first (throws when the gateway refuses). */
async function putGroup(name) {
  const done = doneSteps();
  await api('PUT', `/api/measure-groups/${encodeURIComponent(name)}`, { left: done.map((s) => s.L), right: done.map((s) => s.R) });
}

/** Stores the done positions as a measurement group, centre first, and says where to go with it. */
async function buildGroup() {
  const done = doneSteps();
  if (done.length < minPositions()) return;
  const name = [...groupName()].slice(0, 64).join(''); // by character, never splitting a surrogate pair
  if (name.includes('/')) { fail('The session name cannot contain "/".'); return; }
  await refreshGroups();
  const mine = new Set(done.flatMap((s) => [s.L, s.R]));
  const other = name !== savedGroup && groups.find((g) => g.name === name && ![...g.left, ...g.right].every((id) => mine.has(id)));
  if (other && !(await confirmDialog({ title: `Replace the group "${name}"?`, body: `A group with that name already holds ${plural(other.left.length + other.right.length, 'measurement')}. Its sweeps stay stored; only the group is replaced.`, confirm: 'Replace it', danger: true }))) return;
  busy = true;
  render();
  try {
    await putGroup(name);
    groupBuilt = true;
    savedGroup = name;
    saveSession();
    manual.run = null; // the session is over: the next takes are another run
    manual.takes.clear();
    const validation = $('#purpose').value === 'validation';
    $('#done-text').textContent = `Saved ${plural(done.length, 'position')} per side as the group "${name}".`;
    const link = $('#done-link');
    link.href = validation ? `validate.html?group=${encodeURIComponent(name)}` : `roomeq.html?group=${encodeURIComponent(name)}`;
    link.textContent = validation ? 'Check it in Validate' : 'Open it in Room EQ';
    $('#done-eq').hidden = validation;
    $('#done').hidden = false;
    runView.handle({ kind: 'note', text: `Saved the group "${name}"` });
    setStage(page.method === 'unit' ? 'Setup mode is still on: turn it off from the red bar to bring the music back.' : '');
    refreshSteps();
  } catch (e) {
    fail(`Group not saved: ${e.message}`);
  } finally {
    busy = false;
    render();
  }
}

/** The left and right outputs a seat sweep's measurement filter goes on (setup mode), or null after saying why. */
function seatOutputs() {
  if (page.method !== 'unit') return null;
  const outs = $('#outputs').value.split(',').map((s) => s.trim());
  if (outs.length !== 2 || outs.some((s) => !/^\d+$/.test(s))) return null;
  return outs.map(Number);
}

// ---- one take, either method ---------------------------------------------------------------------------------------

// Manual's run identity (context.run): one id per seat session or page visit, each take numbered per position and side.
// A seat session keeps both with it (saveSession), so a reload continues the run instead of starting another.
const manual = { run: null, takes: new Map() };

/** The run identity of Manual's next take on side at pos (seat position 1..n, 0 for a speaker or a driver). */
function manualRun(side, pos) {
  if (!manual.run) manual.run = { id: runId('manual'), kind: 'manual' };
  const k = `${pos}|${side}`;
  const take = (manual.takes.get(k) || 0) + 1;
  manual.takes.set(k, take);
  return { ...manual.run, pos, take };
}

/** The seat position a Manual take is at: the current one for the seat, 0 otherwise. */
const manualPos = () => (page.subject === 'seat' && !page.retake ? Math.max(1, currentStep() + 1) : 0);

/**
 * Takes one measurement of channel: a unit sweep or a recording. Returns the stored measurement, null when it was
 * cancelled; throws when it failed.
 */
async function takeOne({ channel, name, outputs = [], level, filter, pos = manualPos() }) {
  const ctxFields = { purpose: $('#purpose').value, subject: page.retake ? page.retake.subject : page.subject, run: manualRun(sideOf({ channel }), pos) };
  const tag = $('#tag').value.trim();
  if (tag) ctxFields.tag = tag;
  let m;
  if (page.method === 'unit') {
    const body = { channel, levelDb: level ?? Number($('#level').value), name, filter: '', filterChannels: [] };
    if (channel < 0) {
      body.filter = filter || ($('#filter').value === 'profile' ? 'profile' : 'flat');
      body.filterChannels = outputs;
    }
    Object.assign(body, ctxFields);
    if (!pollTimer) pollTimer = setInterval(refreshStatus, 1000);
    m = await api('POST', '/api/measure/sweep', body);
  } else {
    // A speaker measured for a correction must be measured uncorrected: the profile bypassed, the room EQ off. The
    // gateway records what the unit has first and puts it back in one request (TuneRun.uncorrect: its restore point).
    let restore = null;
    if (needsUncorrected()) {
      const flow = new TuneRun({ api, request, sleep, unit: () => unit, maxSweep, take: null, emit: () => {} });
      flow.run = { id: ctxFields.run.id, kind: 'manual' };
      restore = await flow.uncorrect();
    }
    try {
      if (viaStreamer()) {
        const ms = await autoTake({ side: sideOf({ channel }), name, ctxFields });
        m = ms && ms[0];
      } else m = await capture({ channel, name, ...ctxFields });
    } finally {
      if (restore) {
        const failed = await restore();
        if (failed.length) fail(`What played before could not all be put back: ${failed.join('; ')}.`);
      }
    }
    if (!m) return null;
  }
  made++;
  await refreshStatus();
  refreshSteps();
  await showTake(m.id);
  if (m.micPeakDbfs > -3) fail('The mic nearly clipped. Lower the level and take it again.');
  return m;
}

/** The single take (speaker, driver, or a retake) with the form's settings. */
async function takeSingle() {
  const block = runBlocker();
  if (block) { fail(block.reason); return; }
  const r = page.retake;
  const channel = r ? r.channel : takeChannel();
  let outputs = [];
  if (page.method === 'unit' && channel < 0) {
    outputs = r && r.outputs.length ? r.outputs : parseOutputs();
    if (!outputs) return;
  }
  const name = $('#name').value.trim() || autoName(channel);
  busy = true;
  render();
  setStage(page.method === 'unit' ? 'Starting…' : '', page.method === 'unit');
  try {
    const m = await announced(sideOf({ channel }), name, () => takeOne({ channel, name, outputs, filter: r ? r.filter : undefined }));
    if (m) {
      if (page.subject === 'speaker' && channel < 0 && $('#purpose').value === 'design' && !r) { page.spk[sideOf({ channel })] = m.id; renderCorrReady(); }
      setStage(`Stored as ${m.name || m.id}: mic peak ${fmtDb(m.micPeakDbfs)} dBFS` + (m.analysis && m.analysis.reflectionMs ? `, first reflection ${m.analysis.reflectionMs.toFixed(2)} ms.` : '.'));
      if (r) clearRetake();
    }
  } catch (e) {
    setStage('');
    fail(e.message);
  } finally {
    busy = false;
    await refreshStatus();
  }
}

function parseOutputs() {
  const chs = $('#outputs').value.split(',').map((s) => s.trim()).filter(Boolean);
  if (!chs.length || chs.some((s) => !/^\d+$/.test(s))) return null;
  return chs.map(Number);
}

// ---- the speaker, uncorrected ----------------------------------------------------------------------------------------

/** A speaker take for a correction through normal playback: it must be measured without the correction. */
const needsUncorrected = () => page.method === 'mic' && (page.retake ? page.retake.subject : page.subject) === 'speaker' && $('#purpose').value === 'design';

/** True when the playing correction can be taken out for a sweep: the active profile has a bypass (or is bypassed). */
function canUncorrect() {
  if (!unit || !unit.profile) return false;
  const p = (unit.profiles || []).find((x) => x.name === unit.profile);
  return !!(unit.bypassed || (p && p.hasBypass));
}

const uncorrectedWhy = () => `${unit && unit.profile ? `"${displayName(unit.profile)}"` : 'The active profile'} has no bypass, so through the normal chain the speaker would be measured with its correction. Use the DEQX's own mic (setup mode), or switch to a profile with a bypass.`;

// ---- what blocks the main action, with its fix ---------------------------------------------------------------------

// redo: the take redoes a done position, which stays possible once every position is done (and the group saved).
function runBlocker({ redo = false } = {}) {
  if (busy || run) return { reason: 'A measurement is in progress.' };
  if (page.subject === 'seat' && !page.retake && !redo && currentStep() < 0) return { reason: groupBuilt ? 'Every position is done and the group is saved.' : 'Every position is done or skipped.' };
  if (page.method === 'unit') {
    if (!unit || !unit.connected) return { reason: 'The unit is not connected, so it cannot sweep.' };
    if (!status) return { reason: 'The measurement state could not be read.' };
    if (!status.setup) return { reason: 'Needs setup mode: the unit mutes the music while it sweeps.', fix: { label: 'Turn on setup mode', writes: 'measure', onClick: turnOnSetup } };
    if (status.running) return { reason: 'A sweep is already running.' };
    const level = Number($('#level').value);
    if ($('#level').value.trim() === '' || !Number.isFinite(level)) return { reason: 'Give the sweep level in dB.' };
    if (level > status.maxSweepDb) return { reason: `Sweeps are limited to ${minus(status.maxSweepDb)} dB; this one asks for ${minus(level)} dB.`, fix: { label: `Use ${minus(status.maxSweepDb)} dB`, onClick: () => { $('#level').value = String(status.maxSweepDb); render(); } } };
    const whole = page.retake ? page.retake.channel < 0 && !page.retake.outputs.length : page.subject !== 'seat' && takeChannel() < 0;
    if (page.subject === 'seat' && !page.retake && !seatOutputs()) return { reason: 'Outputs wants the left and right outputs, e.g. 2,3.' };
    if (whole && !parseOutputs()) return { reason: 'Say which outputs the whole-side sweep plays through, e.g. 2.' };
    return null;
  }
  if (needsUncorrected() && !canUncorrect()) return { reason: uncorrectedWhy(), fix: { label: 'Use the DEQX\'s own mic', onClick: () => { page.methodChosen = true; setMethod('unit'); } } };
  if (viaStreamer()) return streamerBlocker();
  if (mic.choice && mic.choice.where === 'gateway') return { reason: `A mic on ${mic.host} records only what the streamer plays.`, fix: { label: 'Play through the DEQX streamer', onClick: () => { $('input[name="play"][value="streamer"]').checked = true; renderPlay(); render(); } } };
  if (!canRecord()) {
    return secureURL ? { reason: 'Browsers allow the microphone only on a secure page.', fix: { label: 'Open the secure page', onClick: () => { location.href = secureURL; } } }
      : { reason: 'Browsers allow the microphone only on a secure page (see above).' };
  }
  if (!recorder.open) return { reason: 'Allow the microphone first.', fix: { label: 'Use the microphone', onClick: allow } };
  return null;
}


/**
 * One automatic measurement through the streamer: side L, R or both. Returns the stored measurements (left first),
 * null when it was stopped; throws when it failed. Takes and the shown result follow, as for the other methods.
 */
async function autoTake({ side, name, ctxFields, seconds, levelDb }) {
  ctxFields = ctxFields || { purpose: $('#purpose').value, subject: page.subject };
  const tag = $('#tag').value.trim();
  if (tag && !ctxFields.tag) ctxFields.tag = tag;
  if (mic.choice && mic.choice.where === 'browser') return autoTakeHere({ side, name, ctxFields, seconds, levelDb });
  const body = autoMeasureBody({
    side, name, levelDb: levelDb ?? Number($('#auto-level').value), fields: ctxFields, cal: $('#cal').value,
    device: mic.choice && mic.choice.where === 'gateway' ? mic.choice.name : '',
    sweep: { ...SWEEP, from: Number($('#from').value), to: Number($('#to').value), seconds: seconds ?? Number($('#seconds').value), levelDb: Number($('#mic-level').value) },
  });
  if (side !== 'both') setStage(`Playing the ${side === 'L' ? 'left' : 'right'} sweep through the streamer and recording. Stay quiet.`, true);
  const r = await request('POST', '/api/measure/auto', body);
  if (r.error) {
    // A run that fails or is stopped after one side keeps that side; the gateway names it ("kept: ID").
    const kept = keptOf(r.error);
    if (kept.length) {
      made += kept.length;
      await refreshStatus();
      refreshSteps();
    }
    const stopped = /stopped/.test(r.error);
    if (stopped && !kept.length) return null;
    throw Object.assign(new Error(r.error), { kept, stopped });
  }
  const ms = r.data.measurements || [];
  if (side === 'both') {
    made += ms.length;
    await refreshStatus();
    refreshSteps();
    if (ms.length) await showTake(ms[ms.length - 1].id);
  }
  return ms;
}

/**
 * Automatic with a mic on this device: per side, the gateway plays the sweep on the streamer while this browser
 * records, as autoTake's gateway run does in one. Same results: the stored measurements, null when cancelled, and a
 * failure after the left side names it as kept, so a retry measures only the right.
 */
async function autoTakeHere({ side, name, ctxFields, seconds, levelDb }) {
  const sides = side === 'both' ? ['L', 'R'] : [side];
  levelDb = levelDb ?? Number($('#auto-level').value);
  const q = sweepQuery(48000);
  if (seconds) q.set('seconds', String(seconds));
  q.set('marker', 'true'); // the streamer starts when it starts: the marker finds the sweep
  const r = { cancelled: false };
  run = r;
  render();
  const out = [];
  try {
    const desc = await api('GET', `/api/sweep?${q}`);
    for (const sd of sides) {
      const label = !name ? `auto ${sd}` : sides.length > 1 ? `${name} ${sd}` : name;
      const m = await captureFromStreamer(r, desc, sd, { name: label, channel: sd === 'L' ? -1 : -2, cal: $('#cal').value, ...ctxFields }, levelDb);
      if (!m) break;
      out.push(m);
    }
  } catch (e) {
    await keptTakes(out);
    throw Object.assign(e, { kept: out.map((m) => m.id), stopped: false });
  } finally {
    if (r.play) { r.play = null; request('POST', '/api/play/stop', {}); }
    recorder.discard();
    if (run === r) run = null;
    render();
  }
  if (out.length < sides.length) {
    if (!out.length) return null;
    await keptTakes(out);
    throw Object.assign(new Error('Stopped.'), { kept: out.map((m) => m.id), stopped: true });
  }
  if (side === 'both') {
    made += out.length;
    await refreshStatus();
    refreshSteps();
    await showTake(out[out.length - 1].id);
  }
  return out;
}

/** Counts and lists takes stored before a run stopped short, as the gateway path does for its kept sides. */
async function keptTakes(ms) {
  if (!ms.length) return;
  made += ms.length;
  await refreshStatus();
  refreshSteps();
}

/** Why the gateway cannot play the sweep on the streamer (and have it recorded) now, or null. */
function streamerBlocker() {
  if (!unit || !unit.connected) return { reason: 'The unit is not connected.' };
  if (unit.source === 'setup') return { reason: 'Setup mode mutes the streamer.', fix: { label: 'Turn off setup mode', writes: 'measure', onClick: () => request('POST', '/api/setup', { on: false }) } };
  if (page.subject === 'driver' && !page.retake) return { reason: 'Normal playback plays the whole speaker: one driver alone needs the DEQX mic.', fix: { label: 'Use the DEQX mic', onClick: () => setMethod('unit') } };
  if (!mic.autoMic && !mic.choice) return { reason: 'Looking for the microphone…' };
  if (!mic.choice) return canRecord() ? { reason: 'Pick the microphone that records.', fix: { label: 'Use a mic on this device', onClick: allow } } : { reason: 'Pick the microphone that records.' };
  // A mic on this device picked before (here or in Validate) opens with the click that starts the take.
  if (unit.activity) return { reason: `The gateway is busy: ${unit.activity.title || unit.activity.kind} (${unit.activity.stage}).` };
  const level = Number($('#auto-level').value);
  const max = status ? status.maxSweepDb : -20;
  if ($('#auto-level').value.trim() === '' || !Number.isFinite(level)) return { reason: 'Give the sweep level in dB.' };
  if (level > max) return { reason: `Sweeps are limited to ${minus(max)} dB; this one asks for ${minus(level)} dB.`, fix: { label: `Use ${minus(max)} dB`, onClick: () => { $('#auto-level').value = String(max); render(); } } };
  return null;
}

/** Looks for the gateway's microphones again; one there is the page's default way to measure unless one was chosen. */
async function refreshAutoMic() {
  await mic.refresh();
  followMic();
}

/** A mic picked (or remembered) for the page: measuring goes through it unless the DEQX's own was chosen. */
function followMic() {
  if (mic.choice && page.method === 'unit' && !page.methodChosen) setMethod('mic', { quiet: true });
  render();
}

/** Opens this device's microphones (the browser asks once): the UMIK if there is one, else the browser's default. */
async function allow() {
  $('#allow').disabled = true;
  await mic.allow();
  $('#allow').disabled = false;
  render();
}

/** The Microphone list changed: a mic on this device opens in the browser; one on the gateway's computer is named. */
async function pickDevice(v = $('#device').value) {
  page.methodChosen = true;
  if (v === 'deqx') { setMethod('unit'); return; } // the quick start's list offers the DEQX's own mic too
  if (page.method !== 'mic') setMethod('mic');
  await mic.pick(v);
}

/** Before a take with an external mic: a mic on this device picked earlier opens now (from the click); false if not. */
const micReady = () => (page.method === 'mic' ? mic.open() : Promise.resolve(true));

/**
 * The Microphone list, the page's one choice of how to measure: this device's inputs (or the way to allow them), the
 * gateway computer's, and the DEQX's own mic input (setup mode: the unit plays its own sweep).
 */
function renderDevices() {
  return mic.render($('#device'));
}

function renderMic() {
  const where = renderDevices();
  const t = $('#mic-where');
  if (page.method === 'unit') t.textContent = 'The DEQX plays its own sweep into the mic plugged into it. Setup mode mutes the music until you turn it off.';
  else t.textContent = where;
  t.dataset.on = String(page.method === 'unit' || !!mic.choice);
  const here = mic.isOpen();
  $('#allow').hidden = !!mic.browserInputs || !canRecord();
  $('#meter-block').hidden = !here; // the level of a mic on the gateway is not seen here
  if (!here) { $('#input-facts').hidden = true; $('#umik-note').hidden = true; }
  $('#device').disabled = $('#rescan').disabled = !!(run || busy); // the recorder must not change mid-take
  if (status) {
    $('#auto-level').max = status.maxSweepDb;
    $('#auto-level-hint').textContent = `Up to ${minus(status.maxSweepDb)} dB. Start low and go up until the sweep reaches 75–85 dB SPL at the mic (a UMIK-1 shows about −37 to −27 dBFS there).`;
  }
}

async function turnOnSetup(ev) {
  if (ev && ev.target) ev.target.disabled = true;
  setStage('Entering setup mode…');
  const r = await request('POST', '/api/setup', { on: true });
  if (r.error) { fail(r.error); setStage(''); return; }
  setTimeout(refreshStatus, 4000); // normally the unit's own push arrives first
}

// ---- render --------------------------------------------------------------------------------------------------------

function render() {
  const seat = page.subject === 'seat';
  for (const b of document.querySelectorAll('#subjects .tile')) b.setAttribute('aria-checked', String(b.dataset.subject === page.subject));
  // The job said what is measured: Room is the seat; Speaker a speaker at 1 m or one driver. One link opens the rest.
  const said = page.mode === 'manual' && !page.retake && !page.whatOpen && !!page.job;
  $('#subjects').hidden = said && page.job === 'room';
  for (const b of document.querySelectorAll('#subjects .tile')) b.hidden = said && page.job === 'speaker' && b.dataset.subject === 'seat';
  $('#what-said').hidden = !said;
  if (said) {
    $('#what-said span').textContent = page.job === 'room' ? 'Your listening seat, both speakers.' : 'A speaker, or one driver of it.';
    $('#what-change').textContent = page.job === 'room' ? 'Measure a speaker instead' : 'Measure the seat instead';
  }
  for (const b of document.querySelectorAll('#side-row [data-side]')) b.setAttribute('aria-checked', String(b.dataset.side === page.side));
  $('#mic-deqx').setAttribute('aria-checked', String(page.method === 'unit'));
  $('#mic-ext').setAttribute('aria-checked', String(page.method === 'mic'));
  $('#deqx-panel').hidden = page.method !== 'unit';
  $('#ext-panel').hidden = page.method !== 'mic';
  // An external mic hears the speaker through the correction: for the speaker, only with a bypass to take it out.
  const extBlocked = page.job === 'speaker' && $('#purpose').value === 'design' && !canUncorrect();
  $('#mic-ext').disabled = extBlocked && page.method !== 'mic';
  $('#mic-ext-why').hidden = !extBlocked;
  $('#mic-ext-why').textContent = extBlocked ? uncorrectedWhy() : '';
  $('#target-card').hidden = !seat || $('#purpose').value === 'validation';
  $('#corr-card').hidden = page.subject !== 'speaker' || $('#purpose').value === 'validation';
  $('#run-side').hidden = page.mode !== 'manual' || page.subject === 'seat' || !!page.retake;
  for (const b of document.querySelectorAll('#run-side [data-side]')) b.setAttribute('aria-checked', String(b.dataset.side === page.side));
  $('#side-row').hidden = seat;
  $('#output-row').hidden = seat;
  $('#positions-row').hidden = !seat;
  $('#group-row').hidden = !seat;
  $('#name-row').hidden = seat && !page.retake;
  if (!page.nameTouched && !$('#name-row').hidden) $('#name').value = page.retake ? page.retake.name : autoName();
  $('#name').placeholder = autoName();
  $('#unit-panel').hidden = page.method !== 'unit';
  $('#mic-panel').hidden = page.method !== 'mic';
  renderMic();
  renderEverything();
  renderPurpose();

  // Setup-mode panel.
  const on = !!(status && status.setup);
  $('#mode-text').textContent = !status ? $('#mode-text').textContent
    : on ? (status.connected ? 'Setup mode is on: the unit is muted and ready to sweep.' : 'Setup mode is on. Connecting to the measurement engine…') : 'Setup mode is off: music plays.';
  $('#mode-text').dataset.on = String(on);
  if (status) {
    $('#level-hint').textContent = `Up to ${minus(status.maxSweepDb)} dB. ${page.subject === 'driver' ? '−56 dB suits a mic a few cm from a driver.' : '−32 dB measured well.'}`;
    $('#level').max = status.maxSweepDb;
  }
  const wholeSide = seat || (page.retake ? page.retake.channel < 0 : takeChannel() < 0);
  $('#outputs-row').hidden = !wholeSide;
  $('#outputs-lbl').textContent = seat ? 'Outputs, left and right' : 'Outputs of that side';
  $('#filter-row').hidden = !wholeSide;
  $('#filter-hint').hidden = !wholeSide || $('#filter').value !== 'profile';

  // Run card.
  const running = !!(status && status.running);
  const manual = page.mode !== 'auto';
  $('#steps').hidden = !manual || !seat || !!page.retake;
  $('#manual-run').hidden = !manual;
  $('#run-details').hidden = !manual;
  $('#auto-run-row').hidden = manual;
  drawPlan();
  $('#skip').hidden = !seat || !!page.retake || currentStep() < 0;
  $('#finish').hidden = !seat || !!page.retake || groupBuilt;
  $('#finish').disabled = busy || doneSteps().length < minPositions();
  $('#finish').textContent = $('#purpose').value === 'validation' ? `Save ${plural(doneSteps().length, 'position')} now` : 'Average now';
  $('#run-title').textContent = !manual ? 'Measuring your seat' : page.retake ? 'Retake' : seat ? 'Sweep each position' : page.method === 'unit' ? 'Sweep' : 'Record';
  const cur = currentStep();
  if (page.retake) $('#run').textContent = `Retake ${page.retake.label}`;
  else if (seat) $('#run').textContent = cur < 0 ? 'Every position is done' : steps[cur].partialL ? `${page.method === 'unit' ? 'Sweep' : 'Measure'} position ${cur + 1}, right` : `${page.method === 'unit' ? 'Sweep' : 'Measure'} position ${cur + 1} (L then R)`;
  else $('#run').textContent = page.method === 'unit' ? 'Run sweep' : viaStreamer() ? 'Measure through the streamer' : playMode() === 'self' ? 'Count down and record' : 'Play and record';
  $('#run-count').textContent = manual && seat && !page.retake ? `${doneSteps().length} of ${steps.filter((s) => s.state !== 'skipped').length} done · both sides per position` : '';
  const block = runBlocker();
  // The writes a take makes (writes.js; docs/DESIGN.md, "Write classes"): the unit's engine sweeps at its Master
  // (measure, level); a sweep through the DEQX's streamer, recorded by this browser (POST /api/play) or by a mic on the
  // gateway's computer (POST /api/measure/auto), is measure, stream and level; one the listener plays makes none.
  const needs = page.method === 'unit' ? 'measure level' : viaStreamer() ? 'measure stream level' : '';
  if (needs) $('#run').dataset.writes = needs; else delete $('#run').dataset.writes;
  setBlocked($('#run'), $('#why'), block && !busy && !run ? block.reason : null, block && block.fix);
  if (busy || run) $('#run').disabled = true;
  $('#stop').hidden = !(page.method === 'unit' ? running : viaStreamer() ? busy : !!run);
  $('#stop').textContent = page.method === 'unit' ? 'Stop sweep' : 'Cancel';
  if (page.method === 'unit' && running) {
    const st = { level: 'Setting the level…', prepare: 'Preparing the unit…', play: 'Sweep playing: stay quiet', compute: 'Working out the impulse response…' }[status.stage];
    if (st) setStage(st, status.stage === 'play');
  }
  if (seat) renderSteps(page.method === 'unit' ? on && !running && !busy : viaStreamer() ? !busy && !streamerBlocker() : recorder.open && !busy && !run);

  // Head.
  const n = made;
  if (page.mode === 'manual') $('#page-sub').textContent = seat ? `Session ${groupName()} · ${plural(n, 'sweep')} so far` : n ? `${plural(n, 'sweep')} so far` : 'Pick what you measure, then how. Purpose and names follow from that.';
  else if (page.mode === 'auto') $('#page-sub').textContent = page.job === 'speaker' ? 'Auto: both speakers at 1 m, uncorrected, and a correction installed as a new profile.' : 'Auto: your seat, both speakers, a room EQ matched to the target.';
  renderTakes();
  renderWizard();
  renderQuick();
}

// ---- the wizard ----------------------------------------------------------------------------------------------------

const flow = () => (FLOWS[page.job] || {})[page.mode] || [];

/** Shows one screen (the two choices, or a screen of the current job and mode). */
function go(screen) {
  page.screen = screen;
  for (const s of document.querySelectorAll('[data-screen]')) s.hidden = s.dataset.screen !== screen;
  if (screen === 'mic' && page.mode === 'auto') {
    // Auto measures the seat for the room, both speakers at 1 m for the speaker.
    const want = page.job === 'speaker' ? 'speaker' : 'seat';
    if (page.subject !== want) setSubject(want, { keepLevel: true });
  }
  setTuneStep(screen === 'choose' ? 0 : page.job === 'speaker' ? 1 : 2); // the Tune step is the job, once chosen
  render();
  window.scrollTo({ top: 0 });
}

/** Tune's first choice: what to correct. */
function chooseJob(job) {
  page.job = job;
  page.whatOpen = false;
  go('mode');
}

/** The second: Auto or Manual, for that job. */
function chooseMode(mode) {
  page.mode = mode;
  try { localStorage.setItem(MODE_KEY + page.job, mode); } catch { /* no storage: asked again next time */ }
  // The room is the seat; the speaker is a speaker at 1 m (or, in Manual, one driver near-field).
  if (page.job === 'room' ? page.subject !== 'seat' : page.subject === 'seat') setSubject(page.job === 'room' ? 'seat' : 'speaker', { keepLevel: true });
  // The speaker is measured uncorrected: the DEQX's own mic unless one was chosen.
  if (page.job === 'speaker' && !page.methodChosen) setMethod('unit', { quiet: true });
  go('mic');
}

// ---- Auto in one click (the mode screen) ----------------------------------------------------------------------------

let sets = []; // GET /api/peq/sets: which target the playing set was designed to

/**
 * The target Auto matches to unless one is picked: the one the playing EQ set was designed to, else the one used
 * last, else Harman 2013. Returns {id, why}.
 */
function defaultTarget() {
  const eq = eqStatus(unit, sets);
  const set = eq.kind === 'set' ? sets.find((x) => x.name === eq.name) : null;
  if (set && set.target && presetOf(set.target.id)) return { id: set.target.id, why: `What “${setLabel(set)}”, playing now, was designed to${set.target.inferred ? ' (read from its name)' : ''}.` };
  let last = null;
  try { last = localStorage.getItem(TARGET_KEY); } catch { /* none */ }
  if (last && presetOf(last)) return { id: last, why: 'The target you used last.' };
  return { id: 'harman2013', why: 'Harman 2013: the in-room response listeners preferred in Harman\'s study.' };
}

/** The quick start: Auto with the mic and (for the room) the target filled in, each changed where it is shown. */
function renderQuick() {
  if (page.screen !== 'mode' || !page.job) return;
  const room = page.job === 'room';
  $('#quick-h').textContent = room ? 'Measure your seat and match the target' : 'Measure both speakers and correct them';
  $('#quick-sub').textContent = room ? 'Finds the level, sweeps both speakers at your seat, retakes what disagrees and ends with a room EQ matched to the target. About five minutes in a quiet room.'
    : 'Both speakers at 1 m, uncorrected; the correction is designed with the usual settings and installed as a new profile for you to compare.';
  // The microphone: the same list (and choice) as the Microphone screen, plus the DEQX's own.
  const sel = $('#quick-mic');
  mic.render(sel);
  if (!sel.querySelector('option[value="deqx"]')) {
    const g = document.createElement('optgroup');
    g.label = 'On the DEQX';
    g.append(new Option('Its own mic input (setup mode)', 'deqx'));
    sel.append(g);
  }
  const c = mic.choice;
  sel.value = page.method === 'unit' ? 'deqx' : !c ? '' : c.where === 'gateway' ? `gw:${c.name}` : `br:${c.deviceId}`;
  sel.disabled = !!everything;
  // The target (the room only).
  $('#quick-target-fld').hidden = !room;
  $('#quick-target-why').hidden = !room;
  const ts = $('#quick-target');
  if (ts.options.length !== presets.length) { ts.textContent = ''; for (const p of presets) ts.append(new Option(p.name, p.id)); }
  if (room && presets.length) {
    const d = defaultTarget();
    if (!page.targetTouched && page.target !== d.id) { page.target = d.id; renderTargets(); }
    ts.value = page.target;
    $('#quick-target-why').textContent = page.targetTouched ? 'Picked by you.' : d.why;
  }
  $('#quick-place').hidden = room;
  $('#quick-run').textContent = room ? 'Start measuring' : 'Start: the mic is at the left speaker';
  const why = everything ? null : autoBlocker();
  $('#quick-why').textContent = why || '';
  $('#quick-why').hidden = !why;
  $('#quick-run').disabled = !!why || !!everything;
}

/** Starts Auto for the job straight from the quick start. */
async function quickStart() {
  page.mode = 'auto';
  try { localStorage.setItem(MODE_KEY + page.job, 'auto'); } catch { /* no storage */ }
  if (page.job === 'room') await runAuto();
  else await runSpeakerAuto();
}

/** True when a correction of ours plays (a profile not from the factory, not bypassed): the speaker is done. */
const speakerDone = () => {
  const p = unit && (unit.profiles || []).find((x) => x.name === unit.profile);
  return !!(p && !p.builtIn && !unit.bypassed);
};

function renderWizard() {
  const choosing = page.screen === 'choose' || page.screen === 'mode';
  $('#wiz').hidden = choosing;
  $('#wiz-foot').hidden = page.screen === 'choose';
  if (page.screen === 'choose') {
    $('#speaker-hint').textContent = speakerDone() ? '' : 'Start here';
    $('#room-hint').textContent = speakerDone() ? 'Next' : 'After the speaker';
    for (const b of document.querySelectorAll('.choice[data-job]')) b.setAttribute('aria-checked', 'false');
    renderPending();
    return;
  }
  if (page.screen === 'mode') {
    let last = null;
    try { last = localStorage.getItem(MODE_KEY + page.job); } catch { /* none */ }
    for (const b of document.querySelectorAll('.choice[data-mode]')) b.setAttribute('aria-checked', String(b.dataset.mode === last));
    $('#auto-sub').textContent = MODE_TEXT[page.job].auto;
    $('#manual-sub').textContent = MODE_TEXT[page.job].manual;
    const [href, what, name, sub] = page.job === 'room'
      ? ['roomeq.html', 'EQ', 'Room EQ editor', 'The room EQ playing now and your saved sets: see the bands and the curve, edit them, or design a new set from seat measurements you already have.']
      : ['correction.html', 'correction', 'Speaker correction editor', 'The correction profile playing now: see its filters, or design a new one from 1 m measurements you already have.'];
    $('#skip-lbl').textContent = `Skip measuring and check the existing ${what}:`;
    $('#mode-editor').href = href;
    $('#mode-editor-name').textContent = name;
    $('#mode-editor-sub').textContent = sub;
    $('#wiz-back').textContent = 'Back';
    $('#wiz-back').disabled = false;
    $('#wiz-next').hidden = true;
    return;
  }
  const locked = !!everything; // a run in progress keeps its screen
  $('#wiz-mode').textContent = `${JOB_NAMES[page.job]} · ${page.mode === 'auto' ? 'Auto' : 'Manual'}`;
  $('#wiz-change').disabled = locked;
  const ol = $('#wiz-steps');
  const key = JSON.stringify([page.job, page.mode, page.screen, locked, hasResult, hasSResult]);
  if (ol.dataset.key !== key) {
    ol.dataset.key = key;
    ol.textContent = '';
    flow().forEach((s, i) => {
      const b = document.createElement('button');
      b.type = 'button';
      b.dataset.go = s;
      b.innerHTML = `<span class="wiz-n">${i + 1}</span>${esc(SCREEN_NAMES[s])}`;
      if (s === page.screen) b.setAttribute('aria-current', 'step');
      b.disabled = locked || (s === 'result' && !hasResult) || (s === 'sresult' && !hasSResult);
      b.addEventListener('click', () => go(s));
      const li = document.createElement('li');
      li.append(b);
      ol.append(li);
    });
  }
  const i = flow().indexOf(page.screen);
  $('#wiz-back').disabled = locked;
  $('#wiz-back').textContent = i === 0 ? 'Back to Auto or Manual' : 'Back';
  const next = flow()[i + 1];
  // The target and placement screens start the run with their own button; the run and the result end the flow.
  $('#wiz-next').hidden = !next || ['target', 'place', 'run'].includes(page.screen);
  $('#wiz-next').textContent = page.screen === 'how' ? 'Measure' : 'Next';
}

function wizBack() {
  if (page.screen === 'mode') { go('choose'); return; }
  const i = flow().indexOf(page.screen);
  go(i <= 0 ? 'mode' : flow()[i - 1]);
}

function wizNext() {
  const i = flow().indexOf(page.screen);
  if (i >= 0 && flow()[i + 1]) go(flow()[i + 1]);
}

/** A new EQ or profile left undecided (the result's Compare, or a closed page): asked again on the chooser. */
function renderPending() {
  const d = readDecision();
  const profile = !!(d && d.kind === 'profile' && d.next && d.next.profile);
  const eq = !!(d && d.kind !== 'profile' && d.next && d.next.set);
  $('#pending').hidden = !profile && !eq;
  // Keeping or going back switches the profile, or writes the EQ (writes.js).
  for (const b of [$('#pending-keep'), $('#pending-back')]) b.dataset.writes = profile ? 'profile' : 'tone';
  if (profile) {
    $('#pending-h').textContent = 'Your new speaker correction is waiting for a decision';
    $('#pending-text').textContent = profileDecisionText(d, unit);
  } else if (eq) {
    $('#pending-h').textContent = 'Your new room EQ is waiting for a decision';
    $('#pending-text').textContent = decisionText(d, unit);
  }
}

async function settlePending(which) {
  const d = readDecision();
  if (!d) return;
  const want = d[which];
  try {
    if (d.kind === 'profile') {
      const bypass = which === 'prev' && !!want.bypassed;
      if (!unit || unit.profile !== want.profile || !!unit.bypassed !== bypass) await api('POST', '/api/profile', { name: want.profile, bypass });
      toast(which === 'next' ? `Kept: "${displayName(want.profile)}" plays.` : `Back to "${displayName(want.profile)}".`, { key: 'measure' });
    } else {
      const peq = unit && !unit.peqOff ? unit.peq || [] : [];
      if (!sameBands(peq, want.bands)) await applyEQ(want);
      toast(which === 'next' ? `Kept: "${d.next.set}" plays.` : 'Back to your previous EQ.', { key: 'measure' });
    }
    writeDecision(null);
  } catch (e) {
    fail(e.message);
  }
  renderPending();
}

function setStage(text, live = false) {
  $('#stage').textContent = text;
  $('#stage').classList.toggle('live', live);
}


// ---- takes list ----------------------------------------------------------------------------------------------------

function sessionTakes() {
  const list = measurements().filter((m) => !m.archived && m.origin !== 'import');
  const s = sessionsOf(list, { groups })[0];
  return s ? s.items : [];
}

function renderTakes() {
  const all = sessionTakes();
  const takes = takeNumbers(measurements());
  const noisy = all.filter(isNoisy);
  const shownList = showNoisy ? all : all.filter((m) => !isNoisy(m));
  $('#noisy-row').hidden = noisy.length === 0;
  $('#noisy-label').textContent = `Show noisy takes (${noisy.length})`;
  $('#takes-empty').hidden = all.length > 0;
  $('#takes-empty').textContent = all.length ? '' : 'Nothing measured yet.';
  const key = JSON.stringify([shownList.map((m) => [m.id, m.name]), [...takes], shown && shown.id, busy]);
  const ul = $('#takes');
  if (ul.dataset.key === key) return;
  ul.dataset.key = key;
  ul.textContent = '';
  for (const m of shownList) {
    const li = document.createElement('li');
    li.dataset.id = m.id;
    li.className = `take${isNoisy(m) ? ' noisy' : ''}${shown && shown.id === m.id ? ' current' : ''}`;
    const side = sideOf(m);
    li.innerHTML = `<span class="side-chip ${side === 'L' ? 'l' : 'r'}" aria-hidden="true">${side}</span>
      <span class="take-main"><span class="take-name">${esc(labelOf(m, takes))}</span><span class="take-sub">${esc(playedText(m))} · ${esc(fmtWhen(m.at))}${isNoisy(m) ? ' · <span class="noisy-word">mostly noise</span>' : ''}</span></span>
      <span class="take-act"></span>`;
    const act = li.querySelector('.take-act');
    const showB = document.createElement('button');
    showB.type = 'button';
    showB.className = 'btn quiet small';
    showB.textContent = 'Show';
    showB.setAttribute('aria-label', `Show ${labelOf(m, takes)}`);
    showB.addEventListener('click', () => showTake(m.id));
    act.append(showB);
    if (isNoisy(m) && m.origin !== 'import') {
      const rb = document.createElement('button');
      rb.type = 'button';
      rb.className = 'btn small retake-btn';
      rb.textContent = 'Retake';
      rb.disabled = busy;
      rb.setAttribute('aria-label', `Retake ${labelOf(m, takes)}`);
      rb.addEventListener('click', () => applyParams(retakeParams(m, { maxSweepDb: maxSweep() })));
      act.append(rb);
    }
    ul.append(li);
  }
}

// ---- URL and Retake prefill ----------------------------------------------------------------------------------------

/** Applies measure.html's query: subject, method, channel, level, filter, outputs, name, purpose, tag, retake. */
function applyParams(q) {
  const subject = q.get('subject');
  const tag = q.get('tag');
  const purpose = q.get('purpose');
  let method = q.get('method');
  if (!method && (tag || purpose === 'validation')) method = 'mic'; // checking a fix: through the normal chain
  if (method === 'unit' || method === 'mic' || method === 'auto') { setMethod(method, { quiet: true }); page.methodChosen = true; }
  if (q.get('play') && document.querySelector(`input[name="play"][value="${q.get('play')}"]`)) { document.querySelector(`input[name="play"][value="${q.get('play')}"]`).checked = true; renderPlay(); }
  if (subject && SUBJECTS.some((s) => s.id === subject)) setSubject(subject, { keepLevel: true });
  else if (tag || purpose === 'validation') setSubject('seat', { keepLevel: true });
  if (q.has('channel') && !q.has('retake')) {
    const ch = Number(q.get('channel'));
    page.side = sideOf({ channel: ch });
    fillOutputs();
    if ([...$('#output').options].some((o) => o.value === String(ch) && !o.disabled)) $('#output').value = String(ch);
  }
  if (q.has('level')) $('#level').value = q.get('level');
  if (q.has('outputs')) { $('#outputs').value = q.get('outputs'); $('#outputs').dataset.touched = '1'; }
  if (q.has('filter') && ['flat', 'profile'].includes(q.get('filter'))) $('#filter').value = q.get('filter');
  if (tag !== null) { $('#tag').value = tag; page.tagFromUrl = tag; }
  if (purpose === 'design' || purpose === 'validation') { $('#purpose').value = purpose; page.purposeTouched = true; }
  if (tag && page.subject === 'seat') $('#group-name').value = `check ${tag}`.slice(0, 64);
  if (q.has('retake')) {
    const id = q.get('retake');
    const m = measurements().find((x) => x.id === id);
    const ch = Number(q.get('channel'));
    page.retake = {
      id, subject: subject || (m ? subjectOf(m) : page.subject), channel: ch, name: q.get('name') || (m && m.name) || id,
      label: q.get('name') || (m && m.name) || id, filter: q.get('filter') || '', level: q.has('level') ? Number(q.get('level')) : undefined,
      outputs: (q.get('outputs') || '').split(',').filter(Boolean).map(Number), noisy: m ? isNoisy(m) : false,
    };
    if (q.has('name')) { $('#name').value = q.get('name'); page.nameTouched = true; }
    const was = m && Number.isFinite(m.levelDb) && m.origin !== 'recording' && m.origin !== 'import' ? m.levelDb : null;
    const louder = was !== null && page.retake.level !== undefined && page.retake.level > was;
    $('#retake-text').textContent = `Retaking "${page.retake.label}": ${playedText({ channel: ch, filter: page.retake.filter })}`
      + (page.method === 'unit' && page.retake.level !== undefined ? `, ${minus(page.retake.level)} dB${louder ? ` (${minus(page.retake.level - was)} dB louder: it was mostly noise)` : ''}` : '') + '. The other take stays stored.';
    $('#retake').hidden = false;
    document.querySelector('#run').scrollIntoView({ block: 'nearest' });
  }
  render();
}

function clearRetake() {
  if (!page.retake) return;
  page.retake = null;
  page.nameTouched = false;
  $('#retake').hidden = true;
  render();
}

function setMethod(m, { quiet = false } = {}) {
  if (m === 'auto') { // Automatic merged into Any mic: the streamer plays
    m = 'mic';
    $('input[name="play"][value="streamer"]').checked = true;
    renderPlay();
  }
  page.method = m;
  if (m === 'mic' && canRecord() === false && !quiet) secureLink();
  fillOutputs();
  render();
}

// ---- microphone (record page) --------------------------------------------------------------------------------------

// The recorder itself (open, record, stop) is micrec.js's, shared with Validate; the meter and the sink are this page's.
async function openMic(deviceId) {
  const settings = await recorder.openDevice(deviceId);
  if (mic.choice && mic.choice.where === 'browser' && mic.choice.deviceId !== recorder.deviceId) mic.choice = null; // Any mic switched it
  await applySink();
  document.body.dataset.live = 'true';
  return settings;
}

function stopMic() {
  recorder.close();
  document.body.dataset.live = 'false';
}

function showInput(settings) {
  const label = $('#device').selectedOptions[0]?.textContent || '';
  const umik = UMIK.test(label);
  $('#umik-note').hidden = !umik;
  const rate = recorder.ctx ? recorder.ctx.sampleRate : settings.sampleRate;
  const facts = [`Recording at ${rate / 1000} kHz`, 'mono, 32-bit float', 'echo cancellation, noise suppression and automatic gain off'];
  if (umik) facts.splice(1, 0, 'the UMIK-1 delivers 24-bit at 48 kHz');
  $('#input-facts').textContent = facts.join('; ') + '.';
  $('#input-facts').hidden = false;
}

function fillSinks(outputs) {
  const supported = typeof AudioContext.prototype.setSinkId === 'function';
  const sel = $('#sink');
  sel.textContent = '';
  sel.append(new Option('System default', ''));
  for (const d of outputs) if (d.deviceId && d.deviceId !== 'default') sel.append(new Option(d.label || 'Output', d.deviceId));
  $('#sink-row').dataset.supported = String(supported && outputs.length > 0);
  renderPlay();
}

async function applySink() {
  const ctx = recorder.ctx;
  if (!ctx || typeof ctx.setSinkId !== 'function') return;
  try {
    await ctx.setSinkId($('#sink').value || '');
  } catch (e) {
    fail(`Output: ${e.message}`);
  }
}

const dbfs = (x) => (x > 0 ? 20 * Math.log10(x) : -Infinity);
const fmtDB = (d) => (Number.isFinite(d) ? minus(d.toFixed(1)) : '−∞');

/** The meter, from the recorder's level reports. */
function onLevel(m) {
  const now = performance.now();
  const pk = dbfs(m.peak);
  if (pk >= peakHold.db || now - peakHold.at > 1500) peakHold = { db: pk, at: now };
  if (m.peak >= CLIP) {
    document.body.dataset.clipped = 'true';
    $('#clip-text').textContent = 'Clipping: turn the playback down';
  }
  const frac = (d) => Math.max(0, Math.min(1, (d + 60) / 60));
  const f = frac(dbfs(m.rms) + 3); // a sine's RMS sits 3 dB under its peak: the bar reads peak-equivalent
  $('#meter-rms').style.width = `${(f * 100).toFixed(1)}%`;
  $('#meter-peak').style.left = `calc(${(frac(peakHold.db) * 100).toFixed(1)}% - 1px)`;
  $('#meter').setAttribute('aria-valuenow', Number.isFinite(pk) ? pk.toFixed(0) : '-60');
  document.body.dataset.hot = String(pk > -3);
  $('#level-db').textContent = fmtDB(peakHold.db);
  const fs = fullScaleSPL();
  $('#level-spl').hidden = fs === null || !Number.isFinite(dbfs(m.rms));
  if (fs !== null) $('#spl-db').textContent = (dbfs(m.rms) + fs).toFixed(0);
}

function resetClip() {
  document.body.dataset.clipped = 'false';
  $('#clip-text').textContent = 'No clipping';
}

function fullScaleSPL() {
  const c = cals.find((x) => x.id === $('#cal').value);
  if (!c || c.sensFactorDb === undefined || c.sensFactorDb === null) return null;
  return 94 - (UMIK_DBFS_AT_94 + c.sensFactorDb);
}

// The calibration angle for what is measured: 90° (aimed at the ceiling) at the seat, 0° (at the speaker) otherwise.
const wantAngle = () => (page.subject === 'seat' ? 90 : 0);
let calTouched = false;

async function loadCals(select) {
  const r = await request('GET', '/api/mic/cal');
  cals = r.error ? [] : r.data.cals || [];
  if (r.error) fail(`Calibration files unavailable: ${r.error}`);
  const sel = $('#cal');
  const keep = select ?? sel.value;
  sel.textContent = '';
  sel.append(new Option('None', ''));
  for (const c of cals) {
    const sens = c.sensFactorDb !== undefined && c.sensFactorDb !== null ? `, sens ${minus(c.sensFactorDb)} dB` : '';
    sel.append(new Option(`${c.serial || c.name} ${c.angle}°${sens}`, c.id));
  }
  const pick = cals.find((c) => c.id === keep) || autoCal();
  sel.value = pick ? pick.id : '';
}


function autoCal() {
  const cur = cals.find((c) => c.id === $('#cal').value);
  const serial = cur && cur.serial;
  return cals.find((c) => c.angle === wantAngle() && (!serial || c.serial === serial)) || cals.find((c) => c.angle === wantAngle()) || cals[0];
}

function pickCalForSubject() {
  if (calTouched || !cals.length) return;
  const c = autoCal();
  if (c && $('#cal').value !== c.id) $('#cal').value = c.id;
}

async function addCal() {
  const input = $('#cal-file');
  const file = input.files && input.files[0];
  if (!file) return;
  try {
    const c = await api('POST', '/api/mic/cal', { text: await file.text(), fileName: file.name });
    calTouched = true;
    await loadCals(c.id);
    toast(`Stored ${c.serial || c.name} (${c.angle}°).`, { key: 'cal' });
  } catch (e) {
    fail(`Calibration: ${e.message}`);
  }
  input.value = '';
}

const playMode = () => document.querySelector('input[name="play"]:checked').value;
/** The gateway plays the sweep on the DEQX's streamer (and records it too, with a mic on its computer). */
const viaStreamer = () => page.method === 'mic' && playMode() === 'streamer';
const pathExtra = () => ($('#path').value === 'wireless' ? WIRELESS_EXTRA_S : 0);

function sweepQuery(fs) {
  return new URLSearchParams({
    fs: String(fs), from: $('#from').value, to: $('#to').value, seconds: $('#seconds').value, level: $('#mic-level').value,
    marker: String(playMode() === 'self'), // a hand-started recording needs the marker to find the sweep
  });
}

const fileRate = () => (recorder.ctx && RATES.includes(recorder.ctx.sampleRate) ? recorder.ctx.sampleRate : 48000);

function renderPlay() {
  const mode = playMode();
  const self = mode === 'self';
  $('#self-help').hidden = !self;
  $('#streamer-help').hidden = mode !== 'streamer';
  $('#browser-help').hidden = mode !== 'browser';
  $('#sink-row').hidden = mode !== 'browser' || $('#sink-row').dataset.supported !== 'true';
  const q = sweepQuery(48000);
  const ch = page.retake ? page.retake.channel : page.subject === 'seat' ? (currentStep() >= 0 && steps[currentStep()].partialL ? -2 : -1) : takeChannel();
  q.set('ch', sideOf({ channel: ch }));
  $('#download').href = `/api/sweep.wav?${q}`;
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

/** Plays (or counts down for) one sweep on the channel's side, records it and has the gateway analyse it. */
async function capture(opts) {
  if (!recorder.open || run) return null;
  const self = playMode() === 'self';
  const sweepSide = sideOf({ channel: opts.channel });
  const fs = self ? 48000 : fileRate();
  run = { cancelled: false };
  const r = run;
  render();
  try {
    const desc = await api('GET', `/api/sweep?${sweepQuery(fs)}`);
    let audio = null;
    if (!self) {
      const q = sweepQuery(fs);
      q.set('ch', sweepSide);
      const res = await fetch(`/api/sweep.wav?${q}`);
      if (!res.ok) throw new Error(`sweep file: HTTP ${res.status}`);
      audio = await recorder.ctx.decodeAudioData(await res.arrayBuffer());
    } else {
      for (let n = COUNTDOWN; n > 0; n--) {
        setStage(`Start playback of the ${sweepSide === 'L' ? 'left' : 'right'} sweep in ${n}…`, true);
        await sleep(1000);
        if (r.cancelled) return null;
      }
    }
    if (r.cancelled) return null;
    resetClip();
    recorder.start();
    const seconds = self ? desc.total + SELF_MARGIN_S : Math.max(desc.total, audio.duration) + LATENCY_S + pathExtra() + 0.3;
    if (!self) {
      await sleep(300); // a moment of room noise before the sweep
      r.source = recorder.ctx.createBufferSource();
      r.source.buffer = audio;
      r.source.connect(recorder.ctx.destination);
      r.source.start();
    }
    const end = performance.now() + (self ? seconds : seconds - 0.3) * 1000;
    while (performance.now() < end) {
      if (r.cancelled) return null;
      const left = Math.ceil((end - performance.now()) / 1000);
      setStage(self ? `Recording: play the sweep now (${left} s)` : `Playing and recording (${left} s)`, true);
      await sleep(200);
    }
    const samples = await recorder.stop();
    if (r.cancelled) return null;
    if (recorder.clipped) throw new Error('The recording clipped. Turn the playback down and record again.');
    return await sendRecording(encodeWAV(samples, recorder.ctx.sampleRate), desc.params, null, { ...opts, recordedHere: true });
  } finally {
    if (r.source) try { r.source.stop(); } catch { /* already ended */ }
    if (r.play) { r.play = null; request('POST', '/api/play/stop', {}); } // a failed or cancelled streamer take
    recorder.discard();
    if (run === r) run = null;
    render();
  }
}

/**
 * Records in this browser while the gateway plays the sweep on the DEQX's streamer, until that playback ends. The
 * streamer starts when it starts, so the sweep carries a marker that the analysis finds first (micrec.js, shared with
 * Validate).
 */
async function captureFromStreamer(r, desc, sweepSide, opts, levelDb) {
  resetClip();
  const got = await recordFromStreamer(recorder, r, { desc, side: sweepSide, levelDb }, {
    api, request,
    stage: (text) => setStage(text, true),
    playing: (side) => runView.setPlaying(side), // both sides in one run: the drawing follows the side recorded now
  });
  if (!got) return null;
  return await sendRecording(encodeWAV(got.samples, got.rate), desc.params, null, { ...opts, play: got.play, recordedHere: true });
}

function cancelRecording() {
  if (!run) return;
  run.cancelled = true;
  if (run.source) try { run.source.stop(); } catch { /* not started */ }
  if (run.play) { run.play = null; request('POST', '/api/play/stop', {}); }
  recorder.halt();
  setStage('Cancelled.');
}

/** Sends a recording; returns the stored measurement or throws the gateway's reason. */
async function sendRecording(wavBytes, sweep, fileChannel, opts) {
  setStage('Analysing…', true);
  const body = { name: opts.name, channel: opts.channel, wav: base64(wavBytes), sweep, purpose: opts.purpose || 'design', subject: opts.subject };
  if (opts.tag) body.tag = opts.tag;
  if (opts.run) body.run = opts.run;
  if ($('#cal').value) body.cal = $('#cal').value;
  if (fileChannel !== null) body.fileChannel = fileChannel;
  if (opts.cal !== undefined) { if (opts.cal) body.cal = opts.cal; else delete body.cal; }
  if (opts.play) body.play = opts.play; // the gateway's playback: its context, and refused if cut short
  if (opts.recordedHere && mic.choice && mic.choice.where === 'browser') body.device = mic.choice.label; // which mic made it
  const m = await api('POST', '/api/measure/recording', body);
  setStage(`Stored as ${m.name || m.id}.`);
  return m;
}

async function upload(ev) {
  ev.preventDefault();
  const file = $('#rec-file').files && $('#rec-file').files[0];
  if (!file) { fail('Choose the WAV recording first.'); return; }
  const fc = $('#rec-file-channel').value === '' ? null : Number($('#rec-file-channel').value);
  const channel = page.retake ? page.retake.channel : page.subject === 'seat' ? (currentStep() >= 0 && steps[currentStep()].partialL ? -2 : -1) : takeChannel();
  busy = true;
  render();
  try {
    const desc = await api('GET', `/api/sweep?${sweepQuery(48000)}`);
    const tag = $('#tag').value.trim();
    const m = await sendRecording(new Uint8Array(await file.arrayBuffer()), desc.params, fc,
      { channel, name: $('#name').value.trim() || autoName(channel, currentStep() + 1), purpose: $('#purpose').value, subject: page.retake ? page.retake.subject : page.subject, run: manualRun(sideOf({ channel }), manualPos()), ...(tag ? { tag } : {}) });
    made++;
    // At the seat an uploaded take is that position's side, as a recorded one is: left first, then the right.
    const pos = currentStep();
    if (page.subject === 'seat' && !page.retake && pos >= 0) {
      const st = steps[pos];
      if (channel === -1) st.partialL = m.id;
      else if (st.partialL) steps[pos] = { state: 'done', L: st.partialL, R: m.id };
      saveSession();
    }
    await refreshStatus();
    refreshSteps();
    await showTake(m.id);
  } catch (e) {
    setStage(e.message);
  } finally {
    busy = false;
    render();
  }
  maybeFinish();
}

// HTTPS: the notice links the gateway's own secure listener on this host, when it has one.
async function secureLink() {
  try {
    const r = await fetch('/api/tls');
    if (!r.ok) return;
    const t = await r.json();
    if (!t.enabled || !t.port) return;
    secureURL = `https://${location.hostname}:${t.port}/measure.html?method=mic`;
    $('#secure-url').textContent = $('#secure-url').href = secureURL;
    $('#ca-url').href = t.ca;
    render();
  } catch { /* the notice keeps its default link */ }
}

function renderContext() {
  const s = unit;
  const el = $('#context');
  if (!s || !s.connected) { el.textContent = 'The unit is not connected: the measurements will not know which profile and EQ played.'; return; }
  if (s.blind) { el.textContent = 'A blind comparison is running: what plays is recorded with each take and shown after it ends.'; return; }
  const eq = s.peqOff || !(s.peq || []).length ? 'no EQ' : plural(s.peq.length, 'EQ band');
  el.textContent = `Now playing through ${displayName(s.profile)}${s.bypassed ? ' (bypassed)' : ''}, ${eq}, Master ${fmtDb(s.volumeDb)} dB. That is what gets measured: play the sweep through the unit (the streamer or one of its inputs).`;
}

// ---- result plot ---------------------------------------------------------------------------------------------------

let W = 960, H = 320;
const PAD = { l: 48, r: 12, t: 12, b: 24 };
function fitScreen() {
  const r = $('#scope').getBoundingClientRect();
  if (r.width < 50 || r.height < 50) return false;
  const w = Math.round(r.width), h = Math.round(r.height);
  if (w === W && h === H) return false;
  W = w; H = h;
  $('#scope').setAttribute('viewBox', `0 0 ${W} ${H}`);
  return true;
}
const fx = (hz) => PAD.l + ((Math.log10(hz) - Math.log10(20)) / 3) * (W - PAD.l - PAD.r);
const gridFreqs = [20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 20000];
const fLabel = (f) => (f >= 1000 ? `${f / 1000}k` : String(f));

function grid(svg, dbs, fy, label) {
  const g = svgEl('g', { class: 'grid' });
  for (const f of gridFreqs) {
    g.append(svgEl('line', { x1: fx(f), x2: fx(f), y1: PAD.t, y2: H - PAD.b }));
    g.append(svgEl('text', { x: fx(f), y: H - 7, 'text-anchor': 'middle' }, fLabel(f)));
  }
  for (const d of dbs) {
    g.append(svgEl('line', { x1: PAD.l, x2: W - PAD.r, y1: fy(d), y2: fy(d) }));
    g.append(svgEl('text', { x: PAD.l - 6, y: fy(d) + 4, 'text-anchor': 'end' }, label(d)));
  }
  svg.append(g);
}

function polyline(svg, pts, cls, fy) {
  const p = pts.filter((q) => q.hz >= 20 && q.hz <= 20000 && Number.isFinite(q.db))
    .map((q) => `${fx(q.hz).toFixed(1)},${Math.max(PAD.t, Math.min(H - PAD.b, fy(q.db))).toFixed(1)}`);
  if (p.length > 1) svg.append(svgEl('polyline', { class: cls, points: p.join(' ') }));
}

function legend(items) {
  $('#legend').innerHTML = items.map(([cls, text]) => `<li>${cls === null ? '' : `<i class="sw ${cls}"></i>`}${esc(text)}</li>`).join('');
}

function median(xs) {
  if (!xs.length) return 0;
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.floor(s.length / 2)];
}

const sideCls = (m) => sideClass(sideOf(m));

/** Shows a stored take: its response (with the previous take of the same side faint), badge, facts. */
async function showTake(id, gate) {
  const r = await request('GET', `/api/measure/${encodeURIComponent(id)}` + (gate !== undefined ? `?gate=${gate}` : ''));
  if (r.error) { fail(r.error); return; }
  const m = r.data;
  if (!shown || shown.id !== m.id) {
    const before = measurements().filter((x) => x.id !== m.id && sideOf(x) === sideOf(m) && subjectOf(x) === subjectOf(m) && x.at <= m.at && !x.archived)
      .sort((a, b) => (a.at < b.at ? 1 : -1))[0];
    previous = null;
    if (before) {
      const p = await request('GET', `/api/measure/${encodeURIComponent(before.id)}?h=0`);
      if (!p.error) previous = p.data;
    }
    gateOverride = null;
  }
  shown = m;
  distortion = null;
  if (m.origin === 'recording' || view === 'distortion') await loadDistortion();
  showFacts();
  draw();
  renderTakes();
}

async function loadDistortion() {
  if (!shown) return;
  const r = await request('GET', `/api/measure/${encodeURIComponent(shown.id)}/distortion`);
  distortion = r.error ? null : r.data;
}

function showFacts() {
  const m = shown;
  const badge = $('#badge');
  badge.hidden = false;
  if (isNoisy(m)) { badge.className = 'badge bad'; badge.textContent = `Mostly noise · noise ${Math.round(-m.analysis.noiseDb)} dB below the peak`; }
  else if (m.micPeakDbfs > -3) { badge.className = 'badge warn'; badge.textContent = `Nearly clipped · peak ${fmtDb(m.micPeakDbfs)} dBFS`; }
  else { badge.className = 'badge ok'; badge.textContent = `Good take · peak ${fmtDb(m.micPeakDbfs)} dBFS`; }
  $('#res-h').textContent = `Last sweep · ${labelOf(m, takeNumbers(measurements()))}`;
  const rec = m.recording;
  const facts = [
    ['Played', playedText(m)],
    ['Microphone peak', `${fmtDB(m.micPeakDbfs)} dBFS`],
    ['Noise', `${Math.round(-m.analysis.noiseDb)} dB below the peak`],
    ['First reflection', m.analysis.reflectionMs > 0 ? `${m.analysis.reflectionMs.toFixed(2)} ms` : 'none found'],
  ];
  if (rec) {
    facts.splice(1, 0, ['Sweep found', `${rec.sweepAt.toFixed(3)} s into the recording`]);
    facts.push(['Calibration', rec.cal ? (rec.calName || rec.cal) : 'none'], ['Recorded at', `${rec.sampleRate / 1000} kHz${rec.float ? ', float' : `, ${rec.bits}-bit`}`]);
  }
  const at1k = ((distortion && distortion.points) || []).filter((p) => p.thdPct !== null)
    .reduce((best, p) => (!best || Math.abs(Math.log(p.hz / 1000)) < Math.abs(Math.log(best.hz / 1000)) ? p : best), null);
  if (at1k) facts.push(['THD at 1 kHz', `${at1k.thdPct.toFixed(2)} %`]);
  $('#facts').innerHTML = facts.map(([k, v]) => `<div><dt>${esc(k)}</dt><dd>${esc(v)}</dd></div>`).join('');
  $('#facts').hidden = false;
  const link = $('#open-library');
  link.href = `library.html?id=${encodeURIComponent(m.id)}`;
  link.hidden = false;
}

const IMPULSE_MS = 30;
const currentGate = (m) => gateOverride ?? m.gateMs ?? (m.analysis.gateMs || 5);

function draw() {
  const svg = $('#scope');
  fitScreen();
  svg.textContent = '';
  $('#scope-empty').hidden = !!shown;
  $('#gate-readout').hidden = view !== 'impulse' || !shown;
  if (!shown) { legend([]); return; }
  const m = shown;
  const cls = sideCls(m);
  if (view === 'response') {
    const off = m.recording && m.recording.splOffsetDb;
    const ref = median(m.response.filter((p) => p.hz >= 300 && p.hz <= 3000).map((p) => p.db));
    const span = 30;
    const fy = (db) => PAD.t + (1 - (db - ref + span) / (2 * span)) * (H - PAD.t - PAD.b);
    if (off !== undefined && off !== null) {
      const spl = [];
      for (let v = Math.ceil((ref + off - span) / 10) * 10; v <= ref + off + span; v += 10) spl.push(v);
      grid(svg, spl, (v) => fy(v - off), (v) => String(v));
    } else {
      grid(svg, [-30, -20, -10, 0, 10, 20, 30], (d) => fy(ref + d), (d) => (d === 0 ? '0 dB' : minus(String(d))));
    }
    if (previous && previous.response) polyline(svg, previous.response, 'prev', fy);
    polyline(svg, m.response, `trace ${cls}`, fy);
    const items = [[cls, `${m.name || m.id}${off !== undefined && off !== null ? ', dB SPL (approximate)' : ''}`]];
    if (previous) items.push(['prev', previous.name || previous.id]);
    items.push([null, `First reflection ${m.analysis.reflectionMs > 0 ? `${m.analysis.reflectionMs.toFixed(2)} ms` : 'none found'} · window ${m.gateMs.toFixed(2)} ms`]);
    legend(items);
    return;
  }
  if (view === 'impulse') { drawImpulse(svg, m); return; }
  const fy = (db) => PAD.t + (1 - (db + 100) / 100) * (H - PAD.t - PAD.b);
  grid(svg, [-100, -80, -60, -40, -20, 0], fy, (v) => (v === 0 ? '0 dB' : minus(String(v))));
  if (!distortion) { legend([[null, 'No distortion data for this measurement.']]); return; }
  const pts = distortion.points || [];
  const pctDB = (pct) => (pct > 0 ? 20 * Math.log10(pct / 100) : -Infinity);
  const order = (k) => {
    const j = (distortion.orders || []).indexOf(k);
    return pts.filter((p) => j >= 0 && p.h[j] !== null && p.h[j] !== undefined).map((p) => ({ hz: p.hz, db: p.h[j] }));
  };
  polyline(svg, pts.filter((p) => p.thdNoisePct !== null).map((p) => ({ hz: p.hz, db: pctDB(p.thdNoisePct) })), 'target', fy);
  polyline(svg, pts.filter((p) => p.thdPct !== null).map((p) => ({ hz: p.hz, db: pctDB(p.thdPct) })), 'trace l', fy);
  polyline(svg, order(2), 'trace r', fy);
  polyline(svg, order(3), 'trace h3', fy);
  legend([['l', 'THD'], ['r', '2nd harmonic'], ['h3', '3rd harmonic'], [null, 'dotted: what THD reads from noise alone; relative to the fundamental, by the frequency played']]);
}

function drawImpulse(svg, m) {
  const fs = m.fs;
  const pre = 2;
  const tx = (t) => PAD.l + ((t + pre) / (IMPULSE_MS + pre)) * (W - PAD.l - PAD.r);
  const g = svgEl('g', { class: 'grid' });
  for (let t = 0; t <= IMPULSE_MS; t += 5) {
    g.append(svgEl('line', { x1: tx(t), x2: tx(t), y1: PAD.t, y2: H - PAD.b }));
    g.append(svgEl('text', { x: tx(t), y: H - 7, 'text-anchor': 'middle' }, `${t} ms`));
  }
  const mid = PAD.t + (H - PAD.t - PAD.b) / 2;
  g.append(svgEl('line', { x1: PAD.l, x2: W - PAD.r, y1: mid, y2: mid }));
  svg.append(g);
  const h = m.h || [];
  const pk = m.analysis.peakIndex;
  const amp = h.reduce((a, v) => Math.max(a, Math.abs(v)), 0) || 1;
  const from = Math.max(0, pk - Math.round((pre * fs) / 1000));
  const to = Math.min(h.length, pk + Math.round((IMPULSE_MS * fs) / 1000));
  const pts = [];
  for (let k = from; k < to; k++) pts.push(`${tx(((k - pk) * 1000) / fs).toFixed(1)},${(mid - (h[k] / amp) * (H - PAD.t - PAD.b) * 0.46).toFixed(1)}`);
  svg.append(svgEl('polyline', { class: `trace ${sideCls(m)}`, points: pts.join(' ') }));
  const gate = currentGate(m);
  const gx = tx(gate);
  svg.append(svgEl('line', { class: 'gate', x1: gx, x2: gx, y1: PAD.t, y2: H - PAD.b }));
  const grab = svgEl('rect', { class: 'gate-grab', x: gx - 10, y: PAD.t, width: 20, height: H - PAD.t - PAD.b });
  svg.append(grab);
  $('#gate-ms').value = gate.toFixed(2);
  $('#gate-hz').value = Math.round(1000 / gate);
  legend([[sideCls(m), `${m.name || m.id}, the impulse; the red line is where the window ends`]]);
  wireGateDrag(svg, grab, m, tx);
}

function wireGateDrag(svg, grab, m, tx) {
  const toMs = (clientX) => {
    const r = svg.getBoundingClientRect();
    const x = ((clientX - r.left) / r.width) * W;
    const t = ((x - PAD.l) / (W - PAD.l - PAD.r)) * (IMPULSE_MS + 2) - 2;
    return Math.max(0.5, Math.min(IMPULSE_MS, Math.round(t * 20) / 20));
  };
  let dragging = false;
  let moved = false; // a plain click leaves the window where it is: nothing to re-read
  grab.addEventListener('pointerdown', (e) => { dragging = true; moved = false; grab.setPointerCapture(e.pointerId); });
  grab.addEventListener('pointermove', (e) => {
    if (!dragging) return;
    const ms = toMs(e.clientX);
    moved = true;
    gateOverride = ms;
    const gx = tx(ms);
    const line = svg.querySelector('.gate');
    line.setAttribute('x1', gx); line.setAttribute('x2', gx);
    grab.setAttribute('x', gx - 10);
    $('#gate-ms').value = ms.toFixed(2);
    $('#gate-hz').value = Math.round(1000 / ms);
  });
  const end = async () => {
    if (!dragging) return;
    dragging = false;
    if (!moved || gateOverride == null) return;
    // Re-windowing fetches only the new response, not the impulse again.
    const r = await request('GET', `/api/measure/${encodeURIComponent(m.id)}?gate=${gateOverride}&h=0`);
    if (r.error) { fail(r.error); return; }
    Object.assign(shown, { gateMs: r.data.gateMs, response: r.data.response });
  };
  grab.addEventListener('pointerup', end);
  grab.addEventListener('pointercancel', end);
}

async function setView(v) {
  view = v;
  for (const t of ['response', 'impulse', 'distortion']) {
    $(`#tab-${t}`).setAttribute('aria-selected', String(v === t));
    $(`#tab-${t}`).setAttribute('aria-pressed', String(v === t));
  }
  if (v === 'distortion' && shown && !distortion) { await loadDistortion(); showFacts(); }
  draw();
}

// ---- impulse import ------------------------------------------------------------------------------------------------

function fileAsBase64(input) {
  const f = input.files && input.files[0];
  if (!f) throw new Error('Choose a WAV file first');
  return new Promise((resolve, reject) => {
    const r = new FileReader();
    r.onload = () => resolve(String(r.result).split(',')[1]);
    r.onerror = () => reject(new Error('Could not read the file'));
    r.readAsDataURL(f);
  });
}

async function importMeasurement(ev) {
  ev.preventDefault();
  const name = $('#imp-meas-name').value.trim();
  if (!name) { fail('Give the measurement a name'); $('#imp-meas-name').focus(); return; }
  try {
    const body = { name, channel: Number($('#imp-meas-channel').value), wav: await fileAsBase64($('#imp-meas-file')) };
    if ($('#imp-meas-fch').value !== '') body.fileChannel = Number($('#imp-meas-fch').value);
    const m = await api('POST', '/api/import/measurement', body);
    $('#import-box').open = false;
    $('#imp-meas-file').value = '';
    await refreshStatus();
    refreshSteps();
    await showTake(m.id);
    toast(`Imported "${m.name}".`, { key: 'measure' });
  } catch (e) {
    fail(e.message);
  }
}

// ---- wiring --------------------------------------------------------------------------------------------------------

// ---- Auto: the whole seat measurement in one go (tuneflow.js) -------------------------------------------------------

// The run in progress (a TuneRun); null when idle.
let everything = null;

const presetOf = (id) => presets.find((p) => p.id === id);
const targetName = () => (presetOf(page.target) || { name: page.target }).name;

/** Fills Auto's target tiles and Manual's target list from GET /api/roomeq/targets. */
async function loadTargets() {
  const r = await request('GET', '/api/roomeq/targets');
  if (r.error || !r.data || !r.data.presets) return;
  presets = r.data.presets;
  if (!presetOf(page.target)) page.target = presetOf('harman2013') ? 'harman2013' : presets[0].id;
  const host = $('#targets');
  host.textContent = '';
  const sel = $('#man-target');
  sel.textContent = '';
  for (const p of presets) {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'tile subject';
    b.setAttribute('role', 'radio');
    b.dataset.target = p.id;
    b.innerHTML = `<span class="tile-name"><span class="radio-dot" aria-hidden="true"></span>${esc(p.name)}</span><span class="tile-sub">${esc(p.description || '')}</span>`;
    b.addEventListener('click', () => { page.target = p.id; page.targetTouched = true; renderTargets(); });
    host.append(b);
    sel.append(new Option(p.name, p.id));
  }
  renderTargets();
}

function renderTargets() {
  for (const b of document.querySelectorAll('#targets [data-target]')) b.setAttribute('aria-checked', String(b.dataset.target === page.target));
  if ([...$('#man-target').options].some((o) => o.value === page.target)) $('#man-target').value = page.target;
  $('#man-target-desc').textContent = (presetOf(page.target) || {}).description || '';
}

/** Why Auto cannot start now, or null. */
function autoBlocker() {
  if (busy && !everything) return 'A measurement is running.';
  if (!unit || !unit.connected) return 'The unit is not connected.';
  // As Validate's Measure now: a blind test hides what plays, and the gateway refuses the run's first EQ write, after
  // the probes and the sweeps were already taken.
  if (unit.blind) return 'A blind comparison is running: what plays stays hidden until it ends.';
  // A room EQ that is off keeps its bands aside; a run that writes an EQ would lose them, and with them the way back.
  if (page.job === 'room' && unit.peqOff) return eqOffWhy;
  if (page.method === 'unit') return status && status.running ? 'A sweep is already running.' : null; // the run turns setup mode on itself
  if (page.job === 'speaker' && !canUncorrect()) return uncorrectedWhy();
  if (!mic.choice) return 'Pick the microphone: Back to Microphone.';
  return null;
}

function renderEverything() {
  const why = everything ? null : autoBlocker();
  $('#auto-why').textContent = why || '';
  $('#auto-why').hidden = !why;
  $('#auto-run').disabled = !!why || !!everything;
  $('#spk-why').textContent = why || '';
  $('#spk-why').hidden = !why;
  $('#spk-run').disabled = !!why || !!everything;
  $('#auto-stop').hidden = !everything;
  renderCorrReady();
  $('#run-again').hidden = !!everything || page.mode !== 'auto';
  if (page.method === 'unit') {
    $('#auto-mic').textContent = 'The DEQX\'s own mic. Setup mode mutes the music during the sweeps and comes off again at the end.';
    $('#auto-mic').dataset.on = 'true';
  } else {
    $('#auto-mic').textContent = $('#mic-where').textContent;
    $('#auto-mic').dataset.on = $('#mic-where').dataset.on || 'false';
  }
}

/** A take for the run: the streamer and an external mic, the gateway's or this browser's. */
async function streamerTake(side, name, opts) {
  const ms = await autoTake({ side, name, ctxFields: { purpose: 'design', subject: 'seat', run: opts.run }, ...opts });
  return ms ? ms[0] : null;
}

/** A take for the run with the DEQX's own mic: the unit sweeps the side through a flat filter on its bass / main. */
const eqOffWhy = 'The room EQ is off. Turn it on first (Listen, or the strip above), so the run knows which EQ to go back to.';

/** The left and right outputs the DEQX mic's flat filter goes on: the form's pair, else each side's bass / main. */
const unitOutputs = () => {
  const outs = $('#outputs').value.split(',').map((x) => x.trim());
  return outs.length === 2 && outs.every((x) => /^\d+$/.test(x)) ? outs.map(Number) : UNIT_OUTPUTS;
};

/** A take for a run with the DEQX's own mic: the unit sweeps the side through a flat filter on outputs. */
function unitTakeFor(subject, outputs) {
  return async (side, name, { levelDb, run }) => {
    const m = await api('POST', '/api/measure/sweep', {
      channel: side === 'L' ? -1 : -2, levelDb, name, filter: 'flat', filterChannels: [outputs[side === 'L' ? 0 : 1]], purpose: 'design', subject, run,
    });
    made++;
    return m;
  };
}

/**
 * A labelled comparison is running: a run changes what it compares, so it is asked first, and ended before the run
 * starts. Resolves false when the listener would rather keep comparing (or it could not be ended).
 */
async function endComparison() {
  const c = unit && unit.compare;
  if (!c) return true;
  const ok = await confirmDialog({
    title: 'A comparison is running: starting ends it',
    body: 'The run changes the profile or the EQ the comparison switches between, so the comparison is ended first. Its ratings so far are kept in Compare.',
    confirm: 'End it and start', cancel: 'Keep comparing',
  });
  if (!ok) return false;
  const r = await request('POST', `/api/compare/${encodeURIComponent(c.id)}/end`, {});
  if (r.error && r.status !== 404 && r.status !== 409) { fail(`The comparison was not ended: ${r.error}`); return false; } // gone or ended already: fine
  return true;
}

async function runAuto() {
  if (everything) return;
  const why = autoBlocker();
  if (why) { fail(why); return; }
  if (!(await endComparison())) return;
  if (!(await micReady())) return;
  if (page.subject !== 'seat') setSubject('seat', { keepLevel: true });
  try { localStorage.setItem(TARGET_KEY, page.target); } catch { /* no storage */ }
  const viaUnit = page.method === 'unit';
  everything = new TuneRun({
    api, request, sleep, unit: () => unit, maxSweep,
    take: viaUnit ? unitTakeFor('seat', unitOutputs()) : streamerTake,
    emit: (ev) => runView.handle(ev),
  });
  busy = true;
  hasResult = false;
  $('#auto-report').hidden = true;
  $('#auto-report').textContent = '';
  $('#run-status').textContent = '';
  if (page.subject !== 'seat') setSubject('seat', { keepLevel: true });
  pickCalForSubject();
  runView.reset();
  go('run');
  const opts = { repeats: Number($('#auto-repeats').value) || 3, target: { id: page.target, name: targetName() }, maxBoostDb: Number($('#auto-boost').value) };
  try {
    const report = viaUnit ? await everything.unitAuto({ ...opts, levelDb: Math.min(UNIT_LEVEL_DB, maxSweep()) }) : await everything.everything({ ...opts, eqCheck: true, match: true });
    runView.handle({ kind: 'end', ok: true, text: 'Done.' });
    $('#run-status').textContent = 'Done.';
    showEverythingReport(report);
    await showAutoResult(report);
  } catch (e) {
    // A stop or a failure puts the EQ from before back; when that failed too it is part of what the run says (the
    // shell then offers "Put it back" on every Tune and Listen page until it is back).
    const back = e.restoreFailed && e.restoreFailed.length ? ` The EQ from before could not be put back: ${e.restoreFailed.join('; ')}.` : '';
    const text = `${e.stopped ? 'Stopped.' : `Not finished: ${e.message}`}${back}`;
    runView.handle({ kind: 'end', ok: false, text });
    $('#run-status').textContent = text;
    if (!e.stopped || back) fail(e.stopped ? back.trim() : `${e.message}${back}`);
  } finally {
    everything = null;
    busy = false;
    await refreshStatus();
    refreshSteps();
    render();
  }
}

/** The result screen for an Auto run. */
async function showAutoResult(report) {
  const t = report.target;
  const notes = [];
  if (report.path === 'unit') notes.push('Designed from the DEQX mic\'s sweeps in setup mode, which cannot measure with the EQ on: the new EQ\'s curve and error are predicted, and it does not play until you choose. Measure again with an external mic, or in Validate, to check it.');
  else if (!t.kept) notes.push(`The new EQ came no closer to the target than yours, so yours still plays and no new set was saved. Play the new one to hear it anyway.`);
  await resultView.show({
    sides: report.result.sides, bands: report.result.bands, measured: report.result.measured, editable: false,
    prev: report.prev, newSet: t.kept ? t.set : '', playing: t.kept ? 'new' : 'prev', targetName: t.name, targetId: page.target,
    run: report.run && report.run.id, // the sets saved from this result stay linked to the run
    errors: report.path === 'unit' ? {} : { prev: { db: t.before, measured: true } },
    note: notes.join(' '), profile: unit && unit.profile, seat: report.seat ? { left: report.seat.L, right: report.seat.R } : undefined,
  });
  hasResult = true;
  go('result');
}

/** Manual: the room EQ designed from the session's group, to fine-tune on the result screen. */
async function designManual() {
  if (unit && unit.peqOff) { fail(eqOffWhy); return; }
  const b = $('#done-eq');
  b.disabled = true;
  try {
    const body = { group: savedGroup, target: { id: page.target }, maxBoostDb: Number($('#man-boost').value), highHz: TARGET_TOP_HZ, maxBands: TARGET_BANDS };
    if (page.groupEq.length) body.bands = page.groupEq.map((x) => ({ ...x, dB: -x.dB })); // the EQ that played, taken back out
    const prop = await api('POST', '/api/roomeq/preview', body);
    const prev = unit && !unit.peqOff ? (unit.peq || []).map((x) => ({ ...x })) : [];
    await resultView.show({
      sides: (prop.sides || []).map((sd) => ({ channel: sd.channel, before: sd.before, after: sd.after })), bands: flatBands(prop),
      measured: false, editable: true, prev, newSet: '', playing: 'prev', targetName: targetName(), targetId: page.target,
      note: page.method === 'unit' ? 'Designed from setup-mode sweeps: the curve and error with the new EQ are predicted.' : '',
      profile: unit && unit.profile, run: manual.run ? manual.run.id : undefined,
    });
    hasResult = true;
    go('result');
  } catch (e) {
    fail(`No room EQ: ${e.message}`);
  } finally {
    b.disabled = false;
  }
}

// ---- Speaker: both speakers at 1 m, uncorrected, and their correction --------------------------------------------

/** The correction's settings: Manual's form (the same fields and defaults as Speaker correction), Auto the defaults. */
function speakerDesign() {
  const parts = $('#sp-outputs').value.split(',').map((x) => x.trim());
  if (parts.length !== 2 || parts.some((x) => !/^\d+$/.test(x))) throw new Error('Outputs wants two numbers, left and right, e.g. 2,3');
  const outputs = { left: Number(parts[0]), right: Number(parts[1]) };
  if (page.mode === 'auto') return { params: { ...SPEAKER_DEFAULTS }, outputs };
  return {
    outputs,
    params: {
      gateMs: Number($('#sp-gate').value) || 0, maxHz: Math.round(Number($('#sp-max').value) * 1000), boostDb: Number($('#sp-boost').value),
      cutDb: Number($('#sp-cut').value), smoothOctaves: 1 / Number($('#sp-smooth').value), linearPhase: !$('#sp-phase').checked,
    },
  };
}

function showPrompt(text) {
  $('#run-prompt').textContent = text;
  $('#run-prompt-box').hidden = false;
  $('#run-continue').hidden = false;
}
function hidePrompt() {
  $('#run-prompt-box').hidden = true;
  $('#run-continue').hidden = true;
}

/** Waits for the mic to be in front of side: the first side was placed before Start; the next one is asked for. */
function waitForMic(side, i) {
  page.micAt = side;
  drawPlan();
  if (i === 0) return Promise.resolve();
  return new Promise((resolve, reject) => {
    micPrompt = { resolve, reject };
    showPrompt(`Move the mic to the ${side === 'L' ? 'left' : 'right'} speaker: 1 m in front of it, on the axis between the midrange and the tweeter, at the same height as before. Then continue.`);
    runView.handle({ kind: 'note', text: `Waiting for the mic at the ${side === 'L' ? 'left' : 'right'} speaker` });
  });
}

/** Auto: both speakers at 1 m with the correction taken out, the correction designed and installed as a new profile. */
async function runSpeakerAuto() {
  if (everything) return;
  const why = autoBlocker();
  if (why) { fail(why); return; }
  if (!(await endComparison())) return;
  if (!(await micReady())) return;
  let design;
  try { design = speakerDesign(); } catch (e) { fail(e.message); return; }
  const viaUnit = page.method === 'unit';
  const prev = { profile: unit.profile, bypassed: !!unit.bypassed }; // before anything is bypassed
  everything = new TuneRun({
    api, request, sleep, unit: () => unit, maxSweep,
    take: viaUnit ? unitTakeFor('speaker', [design.outputs.left, design.outputs.right]) : (side, name, opts) => autoTake({ side, name, ctxFields: { purpose: 'design', subject: 'speaker', run: opts.run }, ...opts }).then((ms) => ms && ms[0]),
    emit: (ev) => runView.handle(ev),
  });
  const flow = everything;
  busy = true;
  hasSResult = false;
  page.micAt = 'L';
  $('#run-status').textContent = '';
  if (page.subject !== 'speaker') setSubject('speaker', { keepLevel: true });
  pickCalForSubject();
  runView.reset();
  hidePrompt();
  go('run');
  try {
    const name = newProfileName(unit);
    const report = await flow.speaker({
      name: `speaker ${stamp()}`,
      levelDb: viaUnit ? Math.min(UNIT_LEVEL_DB, maxSweep()) : Number($('#auto-level').value),
      waitForMic,
      // Setup mode's flat filter, or the profile's bypass with the room EQ off: the speaker as it is.
      // Through normal playback the gateway records what the unit has first (its restore point) and puts it back.
      before: viaUnit ? () => flow.setupOn() : () => flow.uncorrect(),
      design,
      install: name,
    });
    const notBack = report.restoreFailed.length ? `What played before could not all be put back: ${report.restoreFailed.join('; ')}.` : '';
    runView.handle({ kind: 'end', ok: true, text: 'Done.' });
    $('#run-status').textContent = notBack ? `Done. ${notBack}` : 'Done.';
    if (notBack) fail(notBack);
    speakerResult.show({
      preview: report.preview, request: report.request, installed: report.installed, prev,
      note: viaUnit ? '' : notBack || `Measured through the normal chain with "${displayName(prev.profile)}" bypassed and the room EQ off, both put back after.`,
    });
    hasSResult = true;
    go('sresult');
  } catch (e) {
    // A stop or a failure puts the bypass and the room EQ back; when that failed too it is part of what the run says
    // (the shell then offers "Put it back" on every Tune and Listen page until it is back).
    const back = e.restoreFailed && e.restoreFailed.length ? ` What played before could not all be put back: ${e.restoreFailed.join('; ')}.` : '';
    const text = `${e.stopped ? 'Stopped.' : `Not finished: ${e.message}`}${back}`;
    runView.handle({ kind: 'end', ok: false, text });
    $('#run-status').textContent = text;
    if (!e.stopped || back) fail(e.stopped ? back.trim() : `${e.message}${back}`);
  } finally {
    hidePrompt();
    micPrompt = null;
    everything = null;
    busy = false;
    await refreshStatus();
    refreshSteps();
    render();
  }
}

/** Manual: this session's left and right takes are in (or the left, for one design for both): offer the design. */
function renderCorrReady() {
  const both = $('#sp-both').checked;
  const ready = page.job === 'speaker' && page.mode === 'manual' && page.subject === 'speaker' && !!page.spk.L && (both || !!page.spk.R);
  $('#corr-ready').hidden = !ready;
  if (ready) $('#corr-ready-text').textContent = both ? 'The left speaker is in: one design for both sides.' : 'Both speakers are in.';
}

/** Manual: the correction designed from this session's takes, shown with its settings; installed when asked. */
async function designSpeaker() {
  const b = $('#done-corr');
  b.disabled = true;
  try {
    const design = speakerDesign();
    const both = $('#sp-both').checked;
    const req = { left: page.spk.L, right: both ? page.spk.L : page.spk.R, ...design };
    const preview = await api('POST', '/api/correct/preview', req);
    speakerResult.show({ preview, request: req, installed: '', name: newProfileName(unit), prev: { profile: unit.profile, bypassed: !!unit.bypassed } });
    hasSResult = true;
    go('sresult');
  } catch (e) {
    fail(`No correction: ${e.message}`);
  } finally {
    b.disabled = false;
  }
}


function showEverythingReport(r) {
  const box = $('#auto-report');
  box.textContent = '';
  const line = (t) => { const p = document.createElement('p'); p.textContent = t; box.append(p); };
  if (r.path === 'unit') line(`The DEQX mic in setup mode, sweeps at ${minus(r.level)} dB.`);
  else line(`Level: ${minus(r.level)} dB Master, mic peak ${fmtDb(r.peak)} dBFS.`);
  line(`Takes repeat within ${r.spread.L.toFixed(1)} dB on the left and ${r.spread.R.toFixed(1)} dB on the right (30 Hz–10 kHz, ${r.repeats} each${r.retakes ? `, ${r.retakes} retaken` : ''}).`);
  if (r.noisy) line(`${plural(r.noisy, 'take')} heard noise during the sweep (a car, a door, a voice) and ${r.noisy === 1 ? 'was' : 'were'} taken again.`);
  const mid = (b) => (b[2] + b[3] + b[4]) / 3; // 250 Hz–2 kHz
  const bal = mid(r.bandsL) - mid(r.bandsR);
  line(`Balance: the left is ${Math.abs(bal) < 0.25 ? 'level with' : `${Math.abs(bal).toFixed(1)} dB ${bal > 0 ? 'louder than' : 'quieter than'}`} the right (250 Hz–2 kHz).`);
  if (r.eq) {
    const fmt = (v) => `${v > 0 ? '+' : v < 0 ? '−' : ''}${Math.abs(v).toFixed(1)}`;
    line(`Room EQ at the seat: 60–120 Hz ${fmt(r.eq.L[0])} / ${fmt(r.eq.R[0])} dB, 120–250 Hz ${fmt(r.eq.L[1])} / ${fmt(r.eq.R[1])} dB (left / right, EQ on against off).`);
  }
  if (r.target) {
    const t = r.target;
    if (t.predicted) line(`Target ${t.name}: ${t.off.toFixed(1)} dB from the target without EQ, ${t.after.toFixed(1)} dB with the new one (predicted; RMS, 25–${TARGET_TOP_HZ} Hz).`);
    else line(`Target ${t.name}: ${t.before.toFixed(1)} dB from the target with your EQ, ${t.off.toFixed(1)} dB without it, ${t.after.toFixed(1)} dB with the new one (RMS, 25–${TARGET_TOP_HZ} Hz; best of round ${t.rounds}). Narrow dips and bass below the speaker's reach are left alone: EQ cannot fill them.`);
    line(t.kept ? `Now playing the new EQ set "${t.set}"; your previous EQ is one tap away.` : 'The new EQ was no closer than yours, so yours is back and no new set was saved.');
  }
  if (r.beforeSet) line(`The EQ that played before the run was not a saved set: it is kept as "${r.beforeSet}".`);
  const links = document.createElement('p');
  links.className = 'links';
  for (const [href, text] of [[`roomeq.html?group=${encodeURIComponent(r.group)}`, 'Room EQ from these takes'], [`validate.html?group=${encodeURIComponent(r.group)}`, 'Validate'], ['library.html', 'Library']]) {
    const a = document.createElement('a');
    a.href = href;
    a.textContent = text;
    links.append(a);
  }
  box.append(links);
  box.hidden = false;
}

async function stopEverything() {
  if (!everything) return;
  everything.stop();
  if (micPrompt) { micPrompt.reject(stoppedError()); micPrompt = null; } // waiting for the mic to be moved
  hidePrompt();
  if (run) cancelRecording(); // recording in this browser
  else if (page.method === 'unit') await request('POST', '/api/measure/stop', {});
  else await request('POST', '/api/play/stop', {});
}

function wire() {
  buildSubjects();
  for (const b of document.querySelectorAll('#side-row [data-side]')) b.addEventListener('click', () => setSide(b.dataset.side));
  // The wizard.
  $('#pick-auto').addEventListener('click', () => chooseMode('auto'));
  $('#pick-manual').addEventListener('click', () => chooseMode('manual'));
  $('#wiz-change').addEventListener('click', () => go('choose'));
  $('#wiz-back').addEventListener('click', wizBack);
  $('#wiz-next').addEventListener('click', wizNext);
  $('#pending-keep').addEventListener('click', () => settlePending('next'));
  $('#pending-back').addEventListener('click', () => settlePending('prev'));
  $('#mic-deqx').addEventListener('click', () => { page.methodChosen = true; setMethod('unit'); });
  $('#mic-ext').addEventListener('click', () => { page.methodChosen = true; setMethod('mic'); pickCalForSubject(); });
  $('#man-target').addEventListener('change', () => { page.target = $('#man-target').value; page.targetTouched = true; renderTargets(); });
  $('#quick-target').addEventListener('change', () => { page.target = $('#quick-target').value; page.targetTouched = true; renderTargets(); render(); });
  $('#quick-mic').addEventListener('change', () => pickDevice($('#quick-mic').value));
  $('#quick-run').addEventListener('click', quickStart);
  $('#what-change').addEventListener('click', () => { page.whatOpen = true; render(); });
  $('#run-again').addEventListener('click', () => go(page.job === 'speaker' ? 'place' : 'target'));
  $('#pick-speaker').addEventListener('click', () => chooseJob('speaker'));
  $('#pick-room').addEventListener('click', () => chooseJob('room'));
  $('#spk-run').addEventListener('click', runSpeakerAuto);
  $('#run-continue').addEventListener('click', () => { hidePrompt(); if (micPrompt) { micPrompt.resolve(); micPrompt = null; } });
  $('#done-corr').addEventListener('click', designSpeaker);
  for (const b of document.querySelectorAll('#run-side [data-side]')) b.addEventListener('click', () => setSide(b.dataset.side));
  $('#sp-both').addEventListener('change', renderCorrReady);
  $('#done-eq').addEventListener('click', designManual);
  $('#output').addEventListener('change', () => { page.nameTouched = page.nameTouched && $('#name').value !== ''; render(); });
  $('#positions').addEventListener('change', resizeSteps);
  $('#group-name').addEventListener('input', () => { saveSession(); render(); });
  $('#name').addEventListener('input', () => { page.nameTouched = $('#name').value.trim() !== ''; });
  $('#purpose').addEventListener('change', () => { page.purposeTouched = true; saveSession(); render(); });
  $('#tag').addEventListener('input', render);
  $('#level').addEventListener('input', render);
  $('#outputs').addEventListener('input', () => { $('#outputs').dataset.touched = '1'; render(); });
  $('#filter').addEventListener('change', render);
  $('#auto-level').addEventListener('input', render);
  $('#run').addEventListener('click', async () => {
    if (!(await micReady())) return;
    if (page.subject === 'seat' && !page.retake) { const i = currentStep(); if (i >= 0) sweepPosition(i); } else takeSingle();
  });
  $('#stop').addEventListener('click', async () => {
    if (page.method === 'mic' && run) { cancelRecording(); return; } // recording in this browser
    if (viaStreamer()) { const r = await request('POST', '/api/play/stop', {}); if (r.error) fail(r.error); return; } // the gateway's own take
    const r = await request('POST', '/api/measure/stop', {});
    if (r.error) fail(r.error);
    refreshStatus();
  });
  $('#skip').addEventListener('click', () => {
    const i = currentStep();
    if (i < 0) return;
    if (steps[i].partialL) { fail('The left side of this position is in: sweep the right to finish it.'); return; }
    steps[i].state = 'skipped';
    setStage(nextHint());
    saveSession();
    render();
    maybeFinish();
  });
  $('#finish').addEventListener('click', buildGroup);
  $('#new-session').addEventListener('click', () => {
    steps = [];
    groupBuilt = false;
    savedGroup = '';
    page.groupEq = [];
    hasResult = false; // the last session's EQ is not this one's
    $('#done').hidden = true;
    setStage('');
    resizeSteps();
  });
  $('#retake-cancel').addEventListener('click', clearRetake);
  $('#show-noisy').addEventListener('change', () => { showNoisy = $('#show-noisy').checked; renderTakes(); });
  // Microphone.
  $('#allow').addEventListener('click', allow);
  $('#device').addEventListener('change', () => pickDevice());
  $('#sink').addEventListener('change', applySink);
  $('#cal').addEventListener('change', () => { calTouched = true; $('#level-spl').hidden = fullScaleSPL() === null; });
  $('#rescan').addEventListener('click', refreshAutoMic);
  $('#auto-run').addEventListener('click', runAuto);
  $('#auto-stop').addEventListener('click', stopEverything);
  $('#cal-file').addEventListener('change', addCal);
  // Not the Master field: it renders on input, and a render on its change (blur) would replace the fix button the
  // blur came from before its click lands.
  for (const el of document.querySelectorAll('#mic-panel input, #mic-panel select')) if (el.id !== 'auto-level') el.addEventListener('change', () => { renderPlay(); render(); });
  $('#mic-level').addEventListener('input', renderPlay);
  $('#up-form').addEventListener('submit', upload);
  $('#clip').addEventListener('click', resetClip);
  try { const v = localStorage.getItem('odx.record.path'); if (v) $('#path').value = v; } catch { /* no storage */ }
  $('#path').addEventListener('change', () => { try { localStorage.setItem('odx.record.path', $('#path').value); } catch { /* no storage */ } });
  // Result.
  $('#tab-response').addEventListener('click', () => setView('response'));
  $('#tab-impulse').addEventListener('click', () => setView('impulse'));
  $('#tab-distortion').addEventListener('click', () => setView('distortion'));
  new ResizeObserver(() => { if (fitScreen()) draw(); }).observe($('#scope'));
  $('#imp-meas').addEventListener('submit', importMeasurement);
  // Changing the subject re-picks the calibration for the mic's aim.
  for (const b of document.querySelectorAll('#subjects .tile')) b.addEventListener('click', pickCalForSubject);
}

async function init() {
  runView = new RunView({ svg: $('#plan-map'), now: $('#run-now'), log: $('#run-log') });
  resultView = new ResultView($);
  speakerResult = new SpeakerResult($);
  wire();
  resetClip();
  recorder.onLevel = onLevel;
  fillOutputs();
  if (!canRecord()) {
    $('#insecure').hidden = false;
    $('#local-url').textContent = $('#local-url').href = `http://localhost:${location.port || 80}/measure.html?method=mic`;
    $('#allow').disabled = true;
    document.body.dataset.secure = 'false';
    secureLink();
  }
  watchUnit();
  await Promise.all([refreshStatus(), refreshGroups(), loadCals(), mic.init().then(followMic), loadTargets(),
    request('GET', '/api/peq/sets').then((r) => { sets = (r.data && r.data.sets) || []; })]);
  const q = new URLSearchParams(location.search);
  const restored = !q.has('retake') && !q.has('subject') && !q.has('tag') && restoreSession();
  if (!restored) {
    if (!q.has('subject') && !q.has('tag') && q.get('purpose') !== 'validation') setSubject('seat', { keepLevel: true });
    resizeSteps();
  }
  if ([...q.keys()].length) applyParams(q);
  if (page.subject === 'seat' && !q.has('tag') && $('#purpose').value === 'validation' && $('#group-name').value === 'seat') {
    $('#group-name').value = `check ${stamp()}`;
  }
  pickCalForSubject();
  renderPlay();
  renderContext();
  // A deep link (Compare's "Measure this", Library's Retake, Correction's "Take a new one", Validate…) or a seat
  // session in progress lands in Manual for what it measures, filled in; otherwise the one choice comes first.
  // The Tune steps "Speaker" and "Room" open on that job's Auto or Manual (?job=, alone).
  const job = ['speaker', 'room'].includes(q.get('job')) ? q.get('job') : null;
  const deep = restored || [...q.keys()].some((k) => k !== 'job');
  if (job && !deep) chooseJob(job);
  else if (deep) {
    page.mode = 'manual';
    page.job = (page.retake ? page.retake.subject : page.subject) === 'seat' ? 'room' : 'speaker';
    go(restored || q.has('retake') ? 'run' : 'mic');
  } else go('choose');
  document.body.dataset.ready = '1';
}

init();
