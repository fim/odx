// A measurement of both speakers together (channel -3, BOTH: a live measurement of music stores one per state, the
// sum, which reads where music's mono bass leaves each side unreadable): the pure parts that place it, label it as
// "L+R" / "Both", keep it out of what needs one side, and carry it into Validate. Run in node.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { BOTH, sideOf, sideName, playedText, pick, subjectOf, canRetake, matches } from '../static/measlib.js';
import { measurementLabel } from '../static/format.js';
import { validationRuns, runQuery, scoreOf } from '../static/validlib.js';

const at = '2026-11-14T18:48:09Z';
const ctx = { purpose: 'validation', subject: 'seat', tag: 'live:s1', profile: 'maple_v3', eqSet: 'room', bands: [], chain: 'profile', eq: 'applied' };
const live = (id, channel) => ({ id, name: `t x ${id}`, channel, at, origin: 'live', context: ctx, live: { session: 's1', state: 'x', inputs: 2 }, analysis: { noiseDb: -40 } });
const both = live('20261114-184809-chLR', BOTH);
const left = live('20261114-184809-chL', -1);
const right = live('20261114-184809-chR', -2);

test('both together is neither side: its side is LR, named Both, played by both speakers', () => {
  assert.equal(BOTH, -3);
  assert.equal(sideOf(both), 'LR');
  assert.equal(sideOf(left), 'L');
  assert.equal(sideOf(right), 'R');
  assert.equal(sideName('LR'), 'Both (L+R)');
  assert.equal(playedText(both), 'Both speakers together (L+R)');
  assert.equal(subjectOf(both), 'seat');
  assert.ok(matches(both, 'both'));
  assert.ok(matches(both, 'L+R'));
});

test('pickers for a side never offer both together; asking for LR does', () => {
  const list = [both, left, right];
  assert.deepEqual(pick(list, { subject: 'seat', side: 'L' }).map((m) => m.id), [left.id]);
  assert.deepEqual(pick(list, { subject: 'seat', side: 'R' }).map((m) => m.id), [right.id]);
  assert.deepEqual(pick(list, { subject: 'seat', side: 'LR' }).map((m) => m.id), [both.id]);
});

test('a measurement from music cannot be retaken as a sweep', () => {
  const noisy = (m) => ({ ...m, analysis: { noiseDb: -5 } });
  assert.equal(canRetake(noisy(both)), false);
  assert.equal(canRetake(noisy(left)), false);
  assert.equal(canRetake(noisy({ id: 's', channel: -1, at })), true);
  assert.equal(canRetake(noisy({ id: 'i', channel: -1, at, origin: 'import' })), false);
  assert.equal(canRetake({ id: 's', channel: -1, at, analysis: { noiseDb: -40 } }), false, 'not noisy: nothing to retake');
});

test('a measurement label says L+R', () => {
  const opts = { timeZone: 'UTC' };
  assert.equal(measurementLabel(both, null, opts), 'Seat · L+R · 14 Nov 18:48');
  assert.equal(measurementLabel(both, { sweeps: [{ id: both.id, side: 'LR', pos: 1, take: 1, subject: 'seat' }] }, opts), 'Seat · pos 1 · L+R · take 1 · 14 Nov 18:48');
});

test('a validation run keeps both together apart from its sides, and reopens with it', () => {
  const runs = validationRuns([both, right, left]);
  assert.equal(runs.length, 1);
  assert.deepEqual([runs[0].left, runs[0].right, runs[0].both], [[left.id], [right.id], [both.id]]);
  assert.deepEqual(Object.fromEntries(runQuery(runs[0])), { left: left.id, right: right.id, both: both.id });
  // Both alone: a run of its own, reopened by it.
  const alone = validationRuns([both]);
  assert.deepEqual([alone[0].left, alone[0].right, alone[0].both], [[], [], [both.id]]);
  assert.deepEqual(Object.fromEntries(runQuery(alone[0])), { both: both.id });
});

test('a report\'s scores have both together beside the sides', () => {
  const band = (pass) => ({ hz: 40, deviationDb: pass ? 1 : 4, toleranceDb: 3, pass });
  const r = { sides: [{ channel: 'L', bands: [band(true)], fullBands: [] }, { channel: 'LR', bands: [band(true), band(false)], fullBands: [band(true)] }] };
  const s = scoreOf(r);
  assert.equal(s.L.pct, 100);
  assert.equal(s.R, null);
  assert.deepEqual([s.LR.pct, s.LR.n], [50, 2]);
  assert.equal(s.full.LR.n, 1);
});
