// tuneflow.js in node: every take a run makes carries the run's identity (context.run: {id, kind, pos, take}), the
// contract the gateway keeps with each measurement, and the EQ sets a run saves name the run they came from.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { TuneRun, runId } from '../static/tuneflow.js';

test('a run id is its kind and its local start time to the second', () => {
  assert.equal(runId('auto', new Date(2026, 10, 12, 9, 5, 7)), 'auto-20261112-090507');
  assert.equal(runId('validate', new Date(2026, 0, 2, 23, 59, 0)), 'validate-20260102-235900');
});

/** A TuneRun whose takes are recorded, with a unit that plays EQ bands. */
function fake({ unit = { connected: true, profile: 'p', peq: [{ Fc: 50, dB: -3, Q: 4 }] } } = {}) {
  const takes = [];
  const writes = [];
  let n = 0;
  const api = async (method, path, body) => {
    writes.push({ method, path, body });
    if (path.startsWith('/api/measure/') && method === 'GET') return { response: [{ hz: 100, db: -30 }], context: {} };
    if (path === '/api/roomeq/preview') {
      const db = body.group ? 3 : 1; // the EQ you had is further from the target than any round
      return { sides: ['L', 'R'].map((channel) => ({ channel, bands: [{ Fc: 60, dB: -2, Q: 3 }], before: [{ hz: 50, db, target: 0 }], after: [{ hz: 50, db: 0, target: 0 }] })) };
    }
    return {};
  };
  const run = new TuneRun({
    api, request: async (m, p, b) => ({ data: await api(m, p, b) }), sleep: async () => {}, unit: () => unit, maxSweep: () => -20,
    emit: () => {},
    take: async (side, name, opts) => { takes.push({ side, name, ...opts }); return { id: `m${++n}`, micPeakDbfs: -30, recording: { noiseDb: -60 } }; },
  });
  return { run, takes, writes };
}

test('a validation run: one id for the run, kind validate, each position\'s takes numbered per side', async () => {
  const { run, takes } = fake();
  await run.validation({ group: 'g', positions: 2, levelDb: -30, nameFor: (s, i) => `${s}${i}`, waitForMic: async () => {} });
  const ids = new Set(takes.map((t) => t.run.id));
  assert.equal(ids.size, 1);
  assert.match([...ids][0], /^validate-\d{8}-\d{6}$/);
  assert.deepEqual(takes.map((t) => [t.side, t.run.kind, t.run.pos, t.run.take]), [['L', 'validate', 1, 1], ['R', 'validate', 1, 1], ['L', 'validate', 2, 1], ['R', 'validate', 2, 1]]);
});

test('an Auto run: the seat takes are takes of position 1, its extra sweeps named by step; a target match saves its set with the run', async () => {
  const { run, takes, writes } = fake();
  await run.everything({ repeats: 2, eqCheck: false, match: true, target: { id: 'harman2013', name: 'Harman' } });
  assert.ok(takes.every((t) => t.run.kind === 'auto' && t.run.pos === 1 && /^auto-\d{8}-\d{6}$/.test(t.run.id)));
  assert.equal(new Set(takes.map((t) => t.run.id)).size, 1);
  // Per side the takes count up: no two takes of a side share a number.
  for (const side of ['L', 'R']) {
    const nums = takes.filter((t) => t.side === side && !t.run.step).map((t) => t.run.take);
    assert.deepEqual(nums, nums.map((_, i) => i + 1), side);
  }
  const set = writes.find((w) => w.method === 'PUT' && w.path.startsWith('/api/peq/sets/'));
  assert.ok(set, 'the kept match is saved as a set');
  assert.equal(set.body.run, takes[0].run.id, 'a set links its run by id');
  // The extra sweeps are named by their step: the level probes, each target round.
  assert.ok(takes.filter((t) => t.seconds === 2).every((t) => t.run.step === 'level'));
  assert.ok(takes.some((t) => t.run.step === 'target-1'));
  assert.ok(takes.every((t) => !t.run.step || /^[a-z0-9-]{1,32}$/.test(t.run.step)));
  assert.deepEqual(set.body.target, { id: 'harman2013' });
});

test('a speaker run is position 0', async () => {
  const { run, takes } = fake();
  await run.speaker({ name: 'spk', levelDb: -40, waitForMic: async () => {}, design: {} });
  assert.deepEqual(takes.map((t) => [t.side, t.run.kind, t.run.pos, t.run.take]), [['L', 'speaker', 0, 1], ['R', 'speaker', 0, 1]]);
});
