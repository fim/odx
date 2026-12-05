// What the Tune and Library pages need to know about stored measurements, in one place: what each one measured
// (speaker at 1 m, one driver near-field, the seat), its side, whether it is mostly noise, repeat takes numbered,
// sessions, the pickers' filtering, the "Retake" request, and the Tune steps' status. Pure: no DOM, tested in node
// (web/test/measlib.test.mjs).

import { displayName, fmtWhen, plural, sameBands } from './format.js';

/** The unit's eight outputs (0-based), as the pages name them. 6 and 7 are the tweeters, never swept. */
export const OUTPUTS = ['Sub left', 'Sub right', 'Bass / main left', 'Bass / main right', 'Mid left', 'Mid right', 'High left', 'High right'];

/** What a measurement can be of, in the order the Measure page asks. */
export const SUBJECTS = [
  { id: 'speaker', name: 'A speaker at 1 m', short: 'Speaker 1 m', desc: 'Mic between midrange and tweeter, pointing at it. Feeds speaker correction.' },
  { id: 'driver', name: 'One driver, near-field', short: 'Near-field', desc: 'Mic a few cm from one driver, one output at a time. For crossover checks.' },
  { id: 'seat', name: 'Your listening seat', short: 'Seat', desc: 'Both sides at several spots around your head, averaged. Feeds room EQ.' },
];

/** A noise floor this close to the impulse's peak (dB) means the take is mostly noise (analysis.noiseDb). */
export const NOISY_DB = -20;

/** How much louder a Retake of a noisy take plays, in dB (always within the sweep ceiling). */
export const RETAKE_STEP_DB = 6;

/**
 * The channel of a measurement of both speakers together (the gateway's analysis.Both): a live measurement of music
 * with both playing stores one per state, the sum, which reads where the music's mono bass leaves each side
 * unreadable. It is neither side: pickers for a side never offer it, and Room EQ, groups and Validate's left/right
 * take one side only.
 */
export const BOTH = -3;

/** 'L' for outputs 0, 2, 4, 6 and the whole left side (−1); 'LR' for both speakers together (BOTH); 'R' otherwise. */
export const sideOf = (m) => (m.channel === BOTH ? 'LR' : m.channel === -1 || (m.channel >= 0 && m.channel % 2 === 0) ? 'L' : 'R');

/** The side's name. */
export const sideName = (s) => (s === 'L' ? 'Left' : s === 'LR' ? 'Both (L+R)' : 'Right');

/** The CSS class a side's colour goes by: l, r, or lr for both together. */
export const sideClass = (s) => (s === 'L' ? 'l' : s === 'LR' ? 'lr' : 'r');

const DRIVER_WORDS = /near[- ]?field|\bnf\b|woofer|tweeter|midrange|\bmid\b|driver/i;
const SEAT_WORDS = /\bseat\b|\bpos(ition)?\s*\d|listening|\bmmm\b/i;
const SPEAKER_WORDS = /\b1\s?m\b|\bspeaker\b/i;

/**
 * What a measurement measured: its context's subject when the page that took it said, else read from its name, its
 * output and its level (near-field takes run some 20 dB quieter than speaker takes).
 */
export function subjectOf(m) {
  const said = m.context && m.context.subject;
  if (said === 'speaker' || said === 'driver' || said === 'seat') return said;
  const name = m.name || '';
  if (DRIVER_WORDS.test(name)) return 'driver';
  if (SEAT_WORDS.test(name)) return 'seat';
  if (SPEAKER_WORDS.test(name)) return 'speaker';
  if (m.channel < 0) return 'seat';
  if (m.origin !== 'import' && m.origin !== 'recording' && Number.isFinite(m.levelDb) && m.levelDb <= -50) return 'driver';
  return 'speaker';
}

/**
 * True when subjectOf only guessed: a whole-side sweep whose context does not say and whose name gives no clue is
 * taken for the seat, but may as well be a speaker swept from 1 m through a flat filter (as the old setup page did).
 */
export function subjectGuessed(m) {
  if (m.context && m.context.subject) return false;
  const name = m.name || '';
  return m.channel < 0 && !DRIVER_WORDS.test(name) && !SEAT_WORDS.test(name) && !SPEAKER_WORDS.test(name);
}

export const subjectName =(s) => (SUBJECTS.find((x) => x.id === s) || {}).short || s;

/** Mostly noise: the analysis' noise floor within NOISY_DB of the peak. */
export const isNoisy = (m) => Boolean(m.analysis && m.analysis.noiseDb > NOISY_DB);

/** A noisy take that can be taken again as a sweep: not an imported file, not a measurement of music. */
export const canRetake = (m) => isNoisy(m) && m.origin !== 'import' && m.origin !== 'live';

/** Purpose: 'validation' or 'design' (measurements without a context were design sweeps). */
export const purposeOf = (m) => (m.context && m.context.purpose === 'validation' ? 'validation' : 'design');

/** How the sweep was played, in a few words: "Left side, flat filter", "Bass / main left (3)", "Imported file". */
export function playedText(m) {
  const where = m.channel === BOTH ? 'Both speakers together (L+R)' : m.channel === -1 ? 'Left side' : m.channel === -2 ? 'Right side' : `${OUTPUTS[m.channel] || `Output ${m.channel}`} (${m.channel + 1})`;
  if (m.origin === 'import') return `${where} · imported file`;
  if (m.origin === 'recording') return `${where} · microphone recording`;
  const filter = m.filter === 'flat' ? ', flat filter' : m.filter === 'profile' || (m.context && m.context.chain === 'profile-fir') ? `, through ${displayName((m.context && m.context.filterProfile) || 'the profile')}` : '';
  return where + filter;
}

/**
 * Repeat takes: measurements sharing a name are numbered by time, oldest 1. Returns Map id → take number, only for
 * names used more than once.
 */
export function takeNumbers(list) {
  const byName = new Map();
  for (const m of list) {
    const k = (m.name || m.id).trim().toLowerCase();
    if (!byName.has(k)) byName.set(k, []);
    byName.get(k).push(m);
  }
  const out = new Map();
  for (const ms of byName.values()) {
    if (ms.length < 2) continue;
    [...ms].sort((a, b) => (a.at < b.at ? -1 : a.at > b.at ? 1 : a.id < b.id ? -1 : 1)).forEach((m, i) => out.set(m.id, i + 1));
  }
  return out;
}

/** A measurement's shown name: its name (or ID), "· take N" when the name repeats. */
export function labelOf(m, takes = new Map()) {
  const base = m.name || m.id;
  return takes.has(m.id) ? `${base} · take ${takes.get(m.id)}` : base;
}

/** One line for a picker: "speaker left 1 m · 9 Nov, 22:23", with the take number. */
export function optionText(m, takes = new Map(), opts = {}) {
  return `${labelOf(m, takes)} · ${fmtWhen(m.at, opts)}${isNoisy(m) ? ' · mostly noise' : ''}`;
}

/**
 * Measurements for a picker: newest first, of one subject and/or side (either may be omitted), without noisy and
 * archived takes unless asked. `keep` (an ID) stays listed whatever the filters, so a choice made earlier never
 * vanishes from under the user. loose also lists measurements whose subject is only a guess (subjectGuessed).
 */
export function pick(list, { subject, side, purpose, noisy = false, archived = false, keep, loose = false } = {}) {
  return list
    .filter((m) => m.id === keep || (
      (!subject || subjectOf(m) === subject || (loose && subjectGuessed(m)))
      && (!side || sideOf(m) === side)
      && (!purpose || purposeOf(m) === purpose)
      && (noisy || !isNoisy(m))
      && (archived || !m.archived)))
    .sort((a, b) => (a.at < b.at ? 1 : a.at > b.at ? -1 : a.id < b.id ? 1 : -1));
}

/** Search: every word must appear in the name, the ID, how it was played, the subject or the tag. */
export function matches(m, query) {
  const words = String(query || '').toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return true;
  const hay = [m.name, m.id, playedText(m), subjectName(subjectOf(m)), sideName(sideOf(m)), m.context && m.context.tag, m.context && m.context.profile]
    .filter(Boolean).join(' ').toLowerCase();
  return words.every((w) => hay.includes(w));
}

/**
 * Sessions for the Library: runs of measurements with no pause longer than gapMin minutes, newest first; imports
 * are a session of their own per import run. Each: {id, title, kind: 'session'|'import', from, to, items} with
 * items newest first. The title names the run by its most common tag or group-like name prefix, else the date.
 */
export function sessionsOf(list, { gapMin = 60, groups = [] } = {}) {
  const sorted = [...list].sort((a, b) => (a.at < b.at ? 1 : a.at > b.at ? -1 : 0));
  const runs = [];
  for (const m of sorted) {
    const kind = m.origin === 'import' ? 'import' : 'session';
    const last = runs.find((r) => r.kind === kind && r.open);
    if (last && (new Date(last.from) - new Date(m.at)) / 60e3 <= gapMin) {
      last.items.push(m);
      last.from = m.at;
      continue;
    }
    for (const r of runs) if (r.kind === kind) r.open = false;
    runs.push({ kind, open: true, from: m.at, to: m.at, items: [m] });
  }
  return runs.map(({ open, ...r }) => ({ ...r, id: `${r.kind}-${r.items[r.items.length - 1].id}`, title: sessionTitle(r, groups) }));
}

function sessionTitle(r, groups) {
  const date = fmtWhen(r.from).split(',')[0];
  if (r.kind === 'import') return `Imported ${date}`;
  const ids = new Set(r.items.map((m) => m.id));
  const g = groups.find((x) => [...x.left, ...x.right].some((id) => ids.has(id)));
  if (g) return `${g.name} · ${date}`;
  const tags = r.items.map((m) => m.context && m.context.tag).filter(Boolean);
  if (tags.length) {
    const top = mostCommon(tags);
    return `${top} · ${date}`;
  }
  const paren = r.items.map((m) => (/\(([^)]+)\)\s*$/.exec(m.name || '') || [])[1]).filter(Boolean);
  if (paren.length) return `${mostCommon(paren)} · ${date}`;
  return `Session ${fmtWhen(r.to)}`;
}

function mostCommon(xs) {
  const n = new Map();
  for (const x of xs) n.set(x, (n.get(x) || 0) + 1);
  return [...n.entries()].sort((a, b) => b[1] - a[1])[0][0];
}

/**
 * The Measure page's request to take a measurement again: same subject, output, filter and name, the level
 * RETAKE_STEP_DB louder when the take was noisy (never above maxSweepDb), the same method (a recording again by
 * microphone). As URL parameters for measure.html.
 */
export function retakeParams(m, { maxSweepDb = -20 } = {}) {
  const p = new URLSearchParams();
  p.set('retake', m.id);
  p.set('subject', subjectOf(m));
  p.set('method', m.origin === 'recording' ? 'mic' : 'unit');
  p.set('channel', String(m.channel));
  if (m.origin !== 'recording' && m.origin !== 'import' && Number.isFinite(m.levelDb)) {
    const level = isNoisy(m) ? Math.min(m.levelDb + RETAKE_STEP_DB, maxSweepDb) : m.levelDb;
    p.set('level', String(level));
  }
  if (m.filter) p.set('filter', m.filter);
  const outs = (m.context && m.context.outputs) || [];
  if (outs.length) p.set('outputs', outs.join(','));
  if (m.name) p.set('name', m.name);
  if (m.context && m.context.purpose === 'validation') p.set('purpose', 'validation');
  if (m.context && m.context.tag) p.set('tag', m.context.tag);
  return p;
}

/** The newest group whose members are all validation measurements (Validate's default), or null. */
export function latestValidationGroup(groups, list) {
  const byId = new Map(list.map((m) => [m.id, m]));
  const ok = groups.filter((g) => {
    const ids = [...g.left, ...g.right];
    return ids.length && ids.every((id) => byId.has(id) && purposeOf(byId.get(id)) === 'validation');
  });
  const newest = (g) => g.at || [...g.left, ...g.right].map((id) => byId.get(id).at).sort().pop();
  return ok.sort((a, b) => (newest(a) < newest(b) ? 1 : -1))[0] || null;
}

/** The newest group of design (not validation) seat positions, for Room EQ's and Validate's "designed from", or null. */
export function latestDesignGroup(groups, list) {
  const byId = new Map(list.map((m) => [m.id, m]));
  const ok = groups.filter((g) => {
    const ids = [...g.left, ...g.right];
    return ids.length && ids.every((id) => byId.has(id) && purposeOf(byId.get(id)) === 'design');
  });
  const newest = (g) => g.at || [...g.left, ...g.right].map((id) => byId.get(id).at).sort().pop();
  return ok.sort((a, b) => (newest(a) < newest(b) ? 1 : -1))[0] || null;
}

/**
 * The status under each Tune step, from what is stored and what the unit plays: [{text, done}] for 1 Speaker (the
 * active profile: done when it is a correction of ours, not bypassed), 2 Room (the EQ's band count, or the seat
 * positions of a session in progress) and 3 Validate (the last validation, or "not run"). Measuring is part of
 * Speaker and of Room, not a step of its own.
 */
export function stepStatus({ measurements = [], state = null, eq = null, session = null, verdict = readVerdict() }) {
  const live = measurements.filter((m) => !m.archived);
  let speaker = { text: '–', done: false };
  if (state) {
    const active = (state.profiles || []).find((p) => p.name === state.profile);
    speaker = state.blind ? { text: 'hidden', done: false }
      : { text: state.bypassed ? `${displayName(state.profile)}, bypassed` : displayName(state.profile) || '–', done: Boolean(active && !active.builtIn && !state.bypassed) };
  }
  const room = session && session.total > 0 && session.done < session.total ? { text: `${session.done} of ${plural(session.total, 'position')}`, done: false }
    : !eq ? { text: '–', done: false } : eq.kind === 'hidden' ? { text: 'hidden', done: false }
      : eq.kind === 'off' ? { text: 'EQ off', done: false } : { text: plural(eq.bands, 'band'), done: eq.bands > 0 };
  return [speaker, room, validationStep(live, state, eq, verdict)];
}

/** The key Validate keeps the verdict of the newest validation it read under (localStorage): {ids, pass, at}. */
export const VERDICT_KEY = 'odx.validate.verdict';

/** The stored verdict, or null (no storage, nothing stored). */
export function readVerdict() {
  try { return JSON.parse(globalThis.localStorage?.getItem(VERDICT_KEY) || 'null'); } catch { return null; }
}

/** Keeps the verdict of a report on validation measurements ids (Validate calls it whenever it reads one). */
export function storeVerdict(ids, pass) {
  try { globalThis.localStorage?.setItem(VERDICT_KEY, JSON.stringify({ ids, pass: !!pass, at: new Date().toISOString() })); } catch { /* private window */ }
}

/**
 * Whether a measurement's recorded context is what plays now: the same profile, bypassed or not, and the same EQ
 * bands. The bands the measurement recorded (context.bands: what the unit held, none for an EQ that was off) are
 * compared with the unit's in every case; the set's name (context.eqSet) is only a label, since a set can be edited
 * under its name, or the same bands saved under another. False when either is unknown or hidden.
 */
export function playsNow(context, state, eq) {
  const c = context;
  if (!c || c.hidden || c.offline || !state || state.blind || !eq || eq.kind === 'hidden') return false;
  if (c.profile !== state.profile || !!c.bypassed !== !!state.bypassed) return false;
  const now = eq.kind === 'off' || eq.kind === 'none' || state.peqOff ? [] : state.peq || [];
  return sameBands(c.bands || [], now);
}


/**
 * Tune step 3: the newest validation, done (green) only while it is of what plays now and its report passed; "out of
 * date" once another profile or EQ plays; "not yet" when it failed; when, until Validate has read its verdict.
 */
function validationStep(live, state, eq, verdict) {
  const val = live.filter((m) => purposeOf(m) === 'validation').reduce((a, m) => (!a || m.at > a.at ? m : a), null);
  if (!val) return { text: 'not run', done: false };
  if (!playsNow(val.context, state, eq)) return { text: 'out of date', done: false };
  const when = fmtWhen(val.at);
  if (!verdict || !(verdict.ids || []).includes(val.id)) return { text: `last ${when}`, done: false };
  return verdict.pass ? { text: `passed ${when}`, done: true } : { text: `not yet · ${when}`, done: false };
}

/**
 * The three Tune steps, in the order the corrections are made: the speaker first (it is the same anywhere in the
 * room), then the room at the seat, then the check. Speaker and Room open the wizard (measure.html) on that job.
 */
export const STEPS = [
  { n: 1, label: 'Speaker', href: 'measure.html?job=speaker' },
  { n: 2, label: 'Room', href: 'measure.html?job=room' },
  { n: 3, label: 'Validate', href: 'validate.html' },
];

/** The Next action after step n: {label, href}; after Validate it is Compare (listen before / after). */
export function nextStep(n) {
  const s = STEPS.find((x) => x.n === n + 1);
  return s ? { label: `Next: ${s.label}`, href: s.href } : { label: 'Listen: compare before / after', href: 'compare.html' };
}

/** The key the Measure page keeps its session in progress under (localStorage), which the shell reads for step 1. */
export const SESSION_KEY = 'odx.measure.session';
