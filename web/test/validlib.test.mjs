// validlib.js: Validate's pure parts (past validations as runs, what a run is checked against, the scores, the names
// a run gives its measurements). Run in node.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { validationRuns, runQuery, scoreOf, takeName, playText, targetFor, TOL_PRESETS, tolFor, freshness, eqOfContext } from '../static/validlib.js';
import { contextMeasurements, validationReport } from './mockgateway.mjs';

const ctx = (over) => ({ purpose: 'validation', subject: 'seat', profile: 'maple_v3', eqSet: 'room', bands: [{ Fc: 40, dB: -6, Q: 4 }], volumeDb: -30, chain: 'profile', eq: 'applied', ...over });
const m = (id, channel, at, c, extra = {}) => ({ id, name: id, channel, at, context: c, ...extra });

test('past validations: grouped by their tag, else their group, else by time and what played; newest first', () => {
  const list = [
    m('t2R', -2, '2026-11-11T21:05:00Z', ctx({ tag: 'validate 2026-11-11 21:04', target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)', set: 'room' } })),
    m('t2L', -1, '2026-11-11T21:04:30Z', ctx({ tag: 'validate 2026-11-11 21:04', target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)', set: 'room' } })),
    m('oR', -2, '2026-11-10T20:01:00Z', ctx({ eqSet: 'off', bands: [] })),
    m('oL', -1, '2026-11-10T20:00:00Z', ctx({ eqSet: 'off', bands: [] })),
    m('design', -1, '2026-11-10T19:00:00Z', ctx({ purpose: 'design' })), // not a validation
    m('spk', 2, '2026-11-10T19:30:00Z', ctx({})), // a speaker at 1 m: not the seat
    m('gone', -1, '2026-11-09T19:30:00Z', ctx({}), { archived: true }),
    m('gR', -2, '2026-11-08T20:01:00Z', ctx({ profile: 'theirs' })),
    m('gL', -1, '2026-11-08T20:00:00Z', ctx({ profile: 'theirs' })),
  ];
  const runs = validationRuns(list, [{ name: 'after B', left: ['gL'], right: ['gR'] }]);
  assert.deepEqual(runs.map((r) => [r.left, r.right]), [[['t2L'], ['t2R']], [['oL'], ['oR']], [['gL'], ['gR']]]);
  assert.equal(runs[0].tag, 'validate 2026-11-11 21:04');
  assert.equal(runs[0].at, '2026-11-11T21:05:00Z');
  assert.equal(runs[0].target.id, 'harman2013');
  assert.equal(runs[1].eqSet, 'off');
  assert.equal(runs[1].target, null, 'an older run has no recorded target');
  assert.equal(runs[2].group, 'after B');
  assert.equal(runs[2].profile, 'theirs');
  // The old fixtures: validation sweeps around an A/B tag are one run per playback context.
  const old = validationRuns(contextMeasurements(), []);
  assert.deepEqual(old.map((r) => r.profile), ['theirs', 'maple_v3']);
});

test('a run reopens with its group or its sweeps, and against the target it recorded, else its EQ set\'s', () => {
  const sets = [{ name: 'room', bands: [], target: { id: 'bk1974', name: 'B&K 1974' } }];
  const q = (r) => Object.fromEntries(runQuery(r, sets));
  assert.deepEqual(q({ group: 'g', left: ['a'], right: ['b'], target: { id: 'harman2013', set: 'room' }, eqSet: 'room' }), { group: 'g', targetSet: 'room' });
  assert.deepEqual(q({ group: '', left: ['a', 'c'], right: ['b'], target: { id: 'harman2013' }, eqSet: 'room' }), { left: 'a,c', right: 'b', target: 'harman2013' });
  assert.deepEqual(q({ group: '', left: ['a'], right: [], target: null, eqSet: 'room' }), { left: 'a', targetSet: 'room' }, 'old: the set\'s target');
  assert.deepEqual(q({ group: '', left: ['a'], right: [], target: null, eqSet: 'off' }), { left: 'a' }, 'nothing to go on: the default');
  assert.deepEqual(q({ group: '', left: ['a'], right: [], target: { id: 'harman2013', set: 'deleted' }, eqSet: 'room' }), { left: 'a', target: 'harman2013' }, 'a set since deleted: its preset');
});

test('the target a choice defaults to: the set\'s own, saved or read from its name, else the default', () => {
  assert.deepEqual(targetFor({ name: 'room', target: { id: 'bk1974', name: 'B&K 1974' } }), { value: 'set', id: 'bk1974', name: 'B&K 1974', why: 'the target “room” was designed to' });
  assert.match(targetFor({ name: 'target Harman x', target: { id: 'harman2013', name: 'Harman', inferred: true } }).why, /read from the name of “target Harman x”/);
  assert.deepEqual(targetFor(null), { value: 'default', id: 'default', name: 'Default room gain', why: 'no EQ set says otherwise' });
  assert.deepEqual(targetFor({ name: 'plain', bands: [] }), { value: 'default', id: 'default', name: 'Default room gain', why: '“plain” does not say which target it was designed to' });
});

test('scores per side, scored and full range, from a report', () => {
  const r = validationReport(['a'], ['b'], new URLSearchParams());
  const s = scoreOf(r);
  assert.deepEqual(s.L, { pct: 93, pass: 13, n: 14, worst: { hz: 40, dev: 4.37 } });
  assert.equal(s.R.pct, 100);
  assert.equal(s.full.R.n, 30);
  assert.ok(s.full.R.pct < 100, 'the reflection notch shows in the full range only');
});

test('a validation take\'s name says what played and the side', () => {
  assert.equal(playText({ profile: 'maple_v3', eq: { kind: 'set', name: 'room' } }), 'room · maple v3');
  assert.equal(playText({ profile: 'maple_v3', eq: { kind: 'off' } }), 'EQ off · maple v3');
  assert.equal(playText({ profile: 'maple_v3', eq: { kind: 'custom', bands: 3 } }), 'custom 3 bands · maple v3');
  assert.equal(takeName({ profile: 'maple_v3', eq: { kind: 'set', name: 'room' } }, 'L', 0, 1), 'Validate · room · maple v3 · L');
  assert.equal(takeName({ profile: 'maple_v3', eq: { kind: 'off' } }, 'R', 2, 3), 'Validate · EQ off · maple v3 · R · pos 3');
});

test('tolerance presets: ±3 dB over the room EQ\'s range by default; others kept as given', () => {
  assert.deepEqual(TOL_PRESETS.map((p) => p.value), ['25-500:3', '25-500:2', '25-500:4']);
  assert.equal(tolFor(''), '25-500:3');
  assert.equal(tolFor('30-200:3,200-10000:2'), '30-200:3,200-10000:2');
});

test('a result is current only for what is validated now and the target chosen; else it says why not', () => {
  const c = ctx({ eqSet: 'room', target: { id: 'harman2013', set: 'room' } });
  const now = { profile: 'maple_v3', bypassed: false, peq: [{ Fc: 40, dB: -6, Q: 4 }], eq: { kind: 'set', name: 'room' } };
  assert.deepEqual(freshness(c, { id: 'harman2013' }, now, 'harman2013'), { current: true, reasons: [] });
  // Another profile, another EQ set, the EQ off, the profile bypassed: each named.
  assert.deepEqual(freshness(c, { id: 'harman2013' }, { ...now, profile: 'theirs' }, 'harman2013').reasons, ['another profile plays']);
  assert.deepEqual(freshness(c, { id: 'harman2013' }, { ...now, peq: [], eq: { kind: 'set', name: 'flat' } }, 'harman2013').reasons, ['another EQ plays']);
  // The bands decide, the set's name is a label: the set edited under its name is another EQ; the same bands saved
  // under another name are the same EQ.
  assert.deepEqual(freshness(c, { id: 'harman2013' }, { ...now, peq: [{ Fc: 40, dB: -4, Q: 4 }] }, 'harman2013').reasons, ['another EQ plays']);
  assert.deepEqual(freshness(c, { id: 'harman2013' }, { ...now, eq: { kind: 'set', name: 'room copy' } }, 'harman2013'), { current: true, reasons: [] });
  assert.deepEqual(freshness(c, { id: 'harman2013' }, { ...now, eq: { kind: 'off' } }, 'harman2013').reasons, ['another EQ plays']);
  assert.deepEqual(freshness(c, { id: 'harman2013' }, { ...now, bypassed: true }, 'harman2013').reasons, ['another profile plays']);
  // Checked against another target than the one chosen.
  assert.deepEqual(freshness(c, { id: 'default' }, now, 'harman2013'), { current: false, reasons: ['checked against another target'] });
  // No context (an import, an older sweep): not known to be current.
  assert.equal(freshness(null, { id: 'default' }, now, 'default').current, false);
});

test('what played, in a few words, names an EQ set by what plus when', () => {
  const sets = [{ name: 'target Harman 2026-11-11 18:21', target: { id: 'harman2013', name: 'Harman' } }];
  assert.equal(playText({ profile: 'maple_v3', eq: { kind: 'set', name: 'target Harman 2026-11-11 18:21' } }, sets), 'Harman · 11 Nov 18:21 · maple v3');
  assert.equal(playText({ profile: 'maple_v3', eq: { kind: 'set', name: 'gone' } }, sets), 'gone · maple v3', 'a set no longer stored: its name');
});

test('a measurement whose EQ the gateway could not read is not shown as a set called "unknown"', () => {
  assert.equal(eqOfContext({ eqSet: 'unknown' }), null);
  assert.deepEqual(eqOfContext({ eqSet: 'off' }), { kind: 'off' });
  assert.deepEqual(eqOfContext({ eqSet: 'custom', bands: [{}, {}] }), { kind: 'custom', bands: 2 });
  assert.deepEqual(eqOfContext({ eqSet: 'custom', bands: 3 }), { kind: 'custom', bands: 3 });
  assert.deepEqual(eqOfContext({ eqSet: 'room' }), { kind: 'set', name: 'room' });
  assert.equal(eqOfContext({}), null);
});
