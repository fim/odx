// Validate's pure parts, tested in node (web/test/validlib.test.mjs): past validations as runs (from each
// measurement's recorded context), the report query that reopens one, the target a choice of EQ set defaults to, the
// scores of a report, the names a validation run gives its measurements, and the tolerance presets.

import { displayName, setLabel } from './format.js';
import { BOTH, playsNow, purposeOf, subjectOf } from './measlib.js';

/** The scored range's tolerance presets: the room EQ's range, 25–500 Hz (Tune designs room EQ up to 500 Hz). */
export const TOL_PRESETS = [
  { value: '25-500:3', text: '±3 dB' },
  { value: '25-500:2', text: '±2 dB' },
  { value: '25-500:4', text: '±4 dB' },
];
export const DEFAULT_TOL = TOL_PRESETS[0].value;
/** The tolerance a query asks for: as given, else the default. */
export const tolFor = (q) => q || DEFAULT_TOL;

const GAP_MS = 30 * 60e3; // validation takes further apart than this, untagged and ungrouped, are separate runs

/**
 * Past validations, newest first: whole-side seat measurements taken for validation (archived ones left out), one
 * run per tag, else per stored group holding them, else per stretch without a 30-minute pause in one playback
 * context. Each: {id, at, from, tag, group, left, right, both, profile, bypassed, eqSet, bands, target}, the context
 * from the run's newest measurement; target is what the run recorded it was checked against (null for older runs).
 * both holds the measurements of both speakers together (a live session's sum), which the report checks apart.
 */
export function validationRuns(list, groups = []) {
  const ms = list.filter((m) => !m.archived && m.channel < 0 && purposeOf(m) === 'validation' && subjectOf(m) === 'seat')
    .sort((a, b) => (a.at < b.at ? 1 : a.at > b.at ? -1 : 0));
  const groupOf = (id) => groups.find((g) => [...g.left, ...g.right].includes(id));
  const ctxKey = (m) => { const c = m.context || {}; return [c.profile, c.bypassed, c.eqSet].join('|'); };
  const runs = [];
  for (const m of ms) {
    const c = m.context || {};
    const g = groupOf(m.id);
    const key = c.tag ? `tag:${c.tag}|${ctxKey(m)}` : g ? `group:${g.name}` : null; // one tag, several contexts (an A/B): one run each
    let run = key ? runs.find((r) => r.key === key) : null;
    if (!run && !key) {
      const last = runs[runs.length - 1];
      if (last && !last.key && ctxKey(last.newest) === ctxKey(m) && new Date(last.from) - new Date(m.at) <= GAP_MS) run = last;
    }
    if (!run) {
      run = { key, newest: m, id: `run-${m.id}`, at: m.at, from: m.at, tag: c.tag || '', group: g ? g.name : '', left: [], right: [], both: [],
        profile: c.profile || '', bypassed: !!c.bypassed, eqSet: c.eqSet || '', bands: (c.bands || []).length, target: c.target || null };
      runs.push(run);
    }
    run.from = m.at;
    (m.channel === BOTH ? run.both : m.channel === -1 ? run.left : run.right).unshift(m.id);
    if (!run.target && c.target) run.target = c.target;
  }
  // A group is named only when it holds exactly the run's measurements: then the report can open by its name.
  return runs.map(({ key, newest, ...r }) => {
    const g = r.group && groups.find((x) => x.name === r.group);
    const same = g && !r.both.length && [...g.left].sort().join() === [...r.left].sort().join() && [...g.right].sort().join() === [...r.right].sort().join();
    return { ...r, group: same ? r.group : '' };
  });
}

/**
 * The report query that reopens a run: its group (or its sweeps), and its target: the one it recorded (by its EQ
 * set while that set exists, else the preset), else the target of the EQ set it played, else none (the default).
 */
export function runQuery(run, sets = []) {
  const q = new URLSearchParams();
  if (run.group) q.set('group', run.group);
  else {
    if (run.left.length) q.set('left', run.left.join(','));
    if (run.right.length) q.set('right', run.right.join(','));
    if ((run.both || []).length) q.set('both', run.both.join(','));
  }
  const has = (name) => name && sets.some((s) => s.name === name);
  const t = run.target;
  if (t && has(t.set)) q.set('targetSet', t.set);
  else if (t && t.id && t.id !== 'custom') q.set('target', t.id);
  else if (!t && has(run.eqSet)) q.set('targetSet', run.eqSet);
  return q;
}

/**
 * The target a choice of EQ set defaults to: {value: 'set' (the set's own) | 'default', id, name, why}.
 */
export function targetFor(set) {
  if (set && set.target) {
    const why = set.target.inferred ? `read from the name of “${set.name}”` : `the target “${set.name}” was designed to`;
    return { value: 'set', id: set.target.id, name: set.target.name, why };
  }
  return { value: 'default', id: 'default', name: 'Default room gain', why: set ? `“${set.name}” does not say which target it was designed to` : 'no EQ set says otherwise' };
}

/** A side's bands as a score: {pct, pass, n, worst: {hz, dev}} (worst: furthest past, or nearest to, its limit). */
function score(bands) {
  if (!bands || !bands.length) return null;
  const pass = bands.filter((b) => b.pass).length;
  const w = bands.reduce((a, b) => (Math.abs(b.deviationDb) - b.toleranceDb > Math.abs(a.deviationDb) - a.toleranceDb ? b : a), bands[0]);
  return { pct: Math.round((100 * pass) / bands.length), pass, n: bands.length, worst: { hz: w.hz, dev: w.deviationDb } };
}

/**
 * A report's scores: per side the scored range (L, R, and LR for both speakers together) and the full range (full.L,
 * full.R, full.LR); null for a part not measured.
 */
export function scoreOf(report) {
  const side = (ch) => report.sides.find((s) => s.channel === ch);
  const out = { full: {} };
  for (const ch of ['L', 'R', 'LR']) {
    const s = side(ch);
    out[ch] = s ? score(s.bands) : null;
    out.full[ch] = s ? score(s.fullBands) : null;
  }
  return out;
}

/**
 * What plays, in a few words: "Harman · 11 Nov 18:21 · maple v3", "EQ off · maple v3", "custom 3 bands · maple
 * v3". play: {profile, eq: eqStatus}; sets: the saved sets, so a set reads as what plus when (format.setLabel), else
 * by its stored name.
 */
export function playText({ profile, eq }, sets = null) {
  const set = sets && eq && eq.kind === 'set' ? sets.find((s) => s.name === eq.name) : null;
  const e = !eq ? 'EQ ?' : eq.kind === 'set' ? (set ? setLabel(set) : eq.name) : eq.kind === 'off' || eq.kind === 'none' ? 'EQ off' : eq.kind === 'custom' ? `custom ${eq.bands} band${eq.bands === 1 ? '' : 's'}` : 'EQ hidden';
  return `${e} · ${displayName(profile || '') || 'no profile'}`;
}

/**
 * Whether a result is of what is validated now: context is what its measurements recorded (the newest one's), target
 * the report's target ({id}), now what is validated ({profile, bypassed, peq, eq: eqStatus-like}) and targetId the
 * target chosen. Returns {current, reasons}: "another profile plays", "another EQ plays", "checked against another
 * target"; a result without a context is never current (nothing says what played).
 */
export function freshness(context, target, now, targetId) {
  if (!context) return { current: false, reasons: ['what played is not recorded'] };
  const reasons = [];
  const state = { profile: now.profile, bypassed: now.bypassed, peq: now.peq || [] };
  if (context.profile !== now.profile || !!context.bypassed !== !!now.bypassed) reasons.push('another profile plays');
  else if (!playsNow(context, state, now.eq)) reasons.push('another EQ plays');
  if ((target && target.id) !== targetId) reasons.push('checked against another target');
  return { current: reasons.length === 0, reasons };
}

/** A validation take's name: "Validate · room · maple v3 · L", with the position when there are several. */
export const takeName = (play, side, i, positions) => `Validate · ${playText(play)} · ${side}${positions > 1 ? ` · pos ${i + 1}` : ''}`;

/**
 * The EQ a measurement or a run was taken with, from its recorded context ({eqSet, bands}): {kind: 'off'},
 * {kind: 'custom', bands: n}, {kind: 'set', name}, or null when it is not known. "unknown" is what the gateway
 * records when it could not read the unit's EQ at the time (peqStale): not a set of that name.
 */
export function eqOfContext(c) {
  const set = c && c.eqSet;
  if (!set || set === 'unknown') return null;
  if (set === 'off') return { kind: 'off' };
  if (set === 'custom') return { kind: 'custom', bands: Array.isArray(c.bands) ? c.bands.length : c.bands || 0 };
  return { kind: 'set', name: set };
}
