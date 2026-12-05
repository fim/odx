// The way back from a measurement run (restore.js, tuneflow.js) in node, against a gateway that offers NO restore
// point (it answers 404; restorepoint.test covers the gateway's): what the unit had is recorded by the page before a
// run's first write, put back through one plan, and never lost with the page; and the gateway's clock names runs
// (gwclock.js).
import { test, beforeEach } from 'node:test';
import assert from 'node:assert/strict';

// localStorage, as a page has it.
const store = new Map();
Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: {
  getItem: (k) => (store.has(k) ? store.get(k) : null), setItem: (k, v) => { store.set(k, String(v)); }, removeItem: (k) => { store.delete(k); },
} });

const { restorePlan, unitMatches, putBack, readRestore, writeRestore, isLive } = await import('../static/restore.js');
const { TuneRun, runId, stamp } = await import('../static/tuneflow.js');
const { noteSnapshot, noteDate, resetClock } = await import('../static/gwclock.js');

beforeEach(() => { store.clear(); resetClock(); });

const A = [{ Fc: 50, dB: -3, Q: 4 }];
const B = [{ Fc: 80, dB: -2, Q: 3 }];
const keys = (steps) => steps.map((s) => `${s.method} ${s.path}`);

/**
 * A gateway in memory, of before the restore point (POST /api/restore-point answers 404): the unit's profile and EQ
 * (kept per profile), saved sets, the undo slot; every write logged.
 */
function gateway({ profile = 'p', peq = A, peqOff = false, sets = [], own = {}, fail = {}, stale = false, missing = 404 } = {}) {
  const g = { state: { connected: true, profile, bypassed: false, peq, peqOff }, stash: null, sets: [...sets], own: { ...own }, writes: [], fail, undo: false, stale, seen: [], asked: [] };
  g.api = async (method, path, body) => {
    const key = `${method} ${path}`;
    if (path.startsWith('/api/restore-point')) { g.asked.push(key); throw Object.assign(new Error(`The gateway answered ${missing}.`), { status: missing }); }
    if (method !== 'GET') { g.writes.push({ key, body }); g.seen.push({ key, rec: readRestore() }); }
    if (g.fail[key]) throw new Error(g.fail[key]);
    const s = g.state;
    if (key === 'GET /api/state') return { ...s, ...(g.stale ? { peqStale: true } : {}) };
    if (key === 'GET /api/peq/sets') return { sets: g.sets };
    if (key === 'POST /api/peq/off') { g.stash = s.peq; g.state = { ...s, peq: [], peqOff: true }; g.undo = true; return { off: true, bands: [] }; }
    if (key === 'POST /api/peq/on') { g.state = { ...s, peq: g.stash, peqOff: false }; g.undo = true; return { off: false, bands: g.stash }; }
    if (key === 'PUT /api/peq') { g.state = { ...s, peq: body.bands, peqOff: false }; g.undo = true; return {}; }
    if (key === 'POST /api/undo/drop') { const was = g.undo; g.undo = false; return { dropped: was }; }
    if (key === 'POST /api/profile') {
      g.own[s.profile] = { peq: s.peq, peqOff: s.peqOff, stash: g.stash };
      const o = g.own[body.name] || { peq: [], peqOff: false };
      g.state = { ...s, profile: body.name, bypassed: !!body.bypass, peq: o.peq, peqOff: o.peqOff };
      g.stash = o.stash || null;
      g.undo = true;
      return { ...g.state, peq: g.answerPeq || g.state.peq }; // answerPeq: a POST answer that holds the wrong bands
    }
    let m;
    if ((m = path.match(/^\/api\/peq\/sets\/([^/]+)(\/apply)?$/))) {
      const name = decodeURIComponent(m[1]);
      if (m[2]) { g.state = { ...s, peq: g.sets.find((x) => x.name === name).bands, peqOff: false }; g.undo = true; return {}; }
      g.sets = [...g.sets.filter((x) => x.name !== name), { name, ...body }];
      return { name, ...body };
    }
    if (path.startsWith('/api/measure/') && method === 'GET') return { response: [{ hz: 100, db: -30 }], context: {} };
    if (path === '/api/roomeq/preview') {
      const db = body.group ? 3 : 1; // the EQ from before is further from the target than any round
      return { sides: ['L', 'R'].map((channel) => ({ channel, bands: [{ Fc: 60, dB: -2, Q: 3 }], before: [{ hz: 50, db, target: 0 }], after: [{ hz: 50, db: 0, target: 0 }] })) };
    }
    return {};
  };
  g.request = async (m, p, b) => { try { return { data: await g.api(m, p, b) }; } catch (e) { return { error: e.message, status: e.status || 0 }; } };
  return g;
}

function runOn(g, { onTake } = {}) {
  let n = 0;
  const events = [];
  const run = new TuneRun({
    api: (m, p, b) => g.api(m, p, b), request: (m, p, b) => g.request(m, p, b), sleep: async () => {}, unit: () => g.state, maxSweep: () => -20, emit: (e) => events.push(e),
    take: async (side, name) => { if (onTake) onTake(name, run); return { id: `m${++n}`, micPeakDbfs: -30, recording: { noiseDb: -60 } }; },
  });
  return { run, events };
}
const AUTO = { repeats: 2, eqCheck: true, match: true, target: { id: 'harman2013', name: 'Harman' } };

// ---- the plan -------------------------------------------------------------------------------------------------------

test('the plan from a record: nothing when the unit holds it, the bands when it does not, the EQ on when it is off', () => {
  const rec = { base: { profile: 'p', bypassed: false, eqOff: false, bands: A } };
  assert.deepEqual(restorePlan(rec, { profile: 'p', peq: A, peqOff: false }), []);
  assert.equal(unitMatches(rec, { profile: 'p', peq: A, peqOff: false }), true);
  assert.deepEqual(restorePlan(rec, { profile: 'p', peq: B, peqOff: false }).map((s) => [s.method, s.path, s.body]), [['PUT', '/api/peq', { bands: A }]]);
  assert.deepEqual(keys(restorePlan(rec, { profile: 'p', peq: [], peqOff: true })), ['POST /api/peq/on']);
  assert.equal(unitMatches(rec, { profile: 'p', peq: B, peqOff: false }), false);
  // What cannot be told is not a match: a blind test hides it, a stale read does not vouch for it.
  assert.equal(unitMatches(rec, { blind: true, profile: '', peq: [] }), false);
  assert.equal(unitMatches(rec, { profile: 'p', peq: A, peqOff: false, peqStale: true }), false);
  // Forced (the page is going away, or the read is stale): the bands are written whatever the page last saw.
  assert.deepEqual(keys(restorePlan(rec, { profile: 'p', peq: A, peqOff: false }, { force: true })), ['PUT /api/peq']);
});

test('the plan after another profile was picked: that profile\'s own EQ first, then the profile', () => {
  const rec = { base: { profile: 'mine', bypassed: false, eqOff: false, bands: A }, picked: { profile: 'theirs', eqOff: true, bands: B } };
  const steps = restorePlan(rec, { profile: 'theirs', bypassed: false, peq: [{ Fc: 1, dB: 1, Q: 1 }], peqOff: false });
  assert.deepEqual(steps.map((s) => [s.method, s.path, s.body]), [
    ['PUT', '/api/peq', { bands: B }], ['POST', '/api/peq/off', {}], ['POST', '/api/profile', { name: 'mine', bypass: false }],
  ]);
  // Back on the profile from before with its EQ: nothing left.
  assert.deepEqual(restorePlan(rec, { profile: 'mine', bypassed: false, peq: A, peqOff: false }), []);
  // An EQ that was off, its bands never seen: off again is all that can be asked.
  const off = { base: { profile: 'mine', bypassed: false, eqOff: true, bands: null } };
  assert.deepEqual(keys(restorePlan(off, { profile: 'mine', peq: B, peqOff: false })), ['POST /api/peq/off']);
  assert.deepEqual(restorePlan(off, { profile: 'mine', peq: [], peqOff: true }), []);
});

test('putting back reads the unit, writes the plan, reads again, and only then forgets the record', async () => {
  const g = gateway({ peq: B });
  const rec = { run: 'auto-1', base: { profile: 'p', bypassed: false, eqOff: false, bands: A } };
  writeRestore(rec);
  await putBack(rec, g.request);
  assert.deepEqual(g.writes.map((w) => w.key), ['PUT /api/peq']);
  assert.deepEqual(g.state.peq, A);
  assert.equal(readRestore(), null);
});

test('a put-back the unit refuses says which step and why, and the record stays', async () => {
  const g = gateway({ peq: B, fail: { 'PUT /api/peq': 'unit refused' } });
  const rec = { run: 'auto-1', base: { profile: 'p', bypassed: false, eqOff: false, bands: A } };
  writeRestore(rec);
  await assert.rejects(() => putBack(rec, g.request), /1 EQ band: unit refused/);
  assert.equal(readRestore().run, 'auto-1');
  // During a blind test nothing can be told or written.
  const blind = gateway();
  blind.state = { ...blind.state, blind: true };
  await assert.rejects(() => putBack(rec, blind.request), /blind comparison/);
  assert.deepEqual(blind.writes, []);
});

test('a picked profile left with the run\'s EQ is not forgotten once the profile from before plays again', async () => {
  // The listener switched back by hand: "theirs" still holds the set the run put on it.
  const g = gateway({ profile: 'mine', own: { theirs: { peq: [], peqOff: false } } });
  const rec = { run: 'validate-1', base: { profile: 'mine', bypassed: false, eqOff: false, bands: A }, picked: { profile: 'theirs', eqOff: false, bands: B, changed: true } };
  writeRestore(rec);
  assert.equal(unitMatches(rec, g.state), false);
  await putBack(rec, g.request);
  assert.deepEqual(g.writes.map((w) => [w.key, w.body.name || w.body.bands]), [['POST /api/profile', 'theirs'], ['PUT /api/peq', B], ['POST /api/profile', 'mine']]);
  assert.deepEqual(g.own.theirs.peq, B);
  assert.deepEqual([g.state.profile, g.state.peq], ['mine', A]);
  assert.equal(readRestore(), null);
});

test('a record is live while its run keeps it fresh', () => {
  assert.equal(isLive({ beat: 1000 }, 3000), true);
  // A hidden tab's timers are slowed to one a minute: a record that old is still a living run's.
  assert.equal(isLive({ beat: 1000 }, 62000), true);
  assert.equal(isLive({ beat: 1000 }, 200000), false);
  assert.equal(isLive({ beat: 0 }, 1000), false);
});

// ---- Auto -----------------------------------------------------------------------------------------------------------

test('Auto: an EQ that is not a saved set is saved as "before …" (bands only, no run) and the record is kept before the first EQ write', async () => {
  const g = gateway({ sets: [{ name: 'other', bands: B }] });
  const { run, events } = runOn(g);
  const report = await run.everything(AUTO);
  const before = g.writes.find((w) => /^PUT \/api\/peq\/sets\/before%20/.test(w.key));
  assert.ok(before, `saved first: ${g.writes.map((w) => w.key)}`);
  assert.deepEqual(before.body, { bands: A }, 'bands only: no target, no run');
  assert.ok(events.some((e) => e.kind === 'note' && /saved as "before /.test(e.text)), 'the run log says so');
  // At the first write to the unit's EQ the record is already kept: what the unit had, and which run.
  const first = g.seen.find((w) => ['POST /api/peq/off', 'PUT /api/peq'].includes(w.key));
  assert.equal(first.key, 'POST /api/peq/off');
  assert.deepEqual(g.asked, ['POST /api/restore-point'], 'the gateway was asked first, once, and nothing more of what it does not offer');
  assert.equal(first.rec.run, report.run.id);
  assert.equal(first.rec.kind, 'auto');
  assert.deepEqual(first.rec.base, { profile: 'p', bypassed: false, eqOff: false, bands: A, set: decodeURIComponent(before.key.split('/').pop()) });
  assert.ok(g.writes.indexOf(before) < g.writes.findIndex((w) => w.key === 'POST /api/peq/off'));
  // The new set is saved with its run; the "before" set never is.
  const made = g.writes.find((w) => /^PUT \/api\/peq\/sets\/target/.test(w.key));
  assert.equal(made.body.run, report.run.id);
  // Kept: nothing to put back, the record is gone, and the strip's Undo cannot bring a trial EQ back.
  assert.equal(readRestore(), null);
  assert.equal(g.writes.at(-1).key, 'POST /api/undo/drop');
  assert.deepEqual(report.restoreFailed, []);
});

test('Auto: an EQ that is a saved set is not saved again; a second "before" of the same minute does not replace the first', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  await runOn(g).run.everything(AUTO);
  assert.ok(!g.writes.some((w) => /sets\/before/.test(w.key)));
  const taken = `before ${stamp()}`;
  const g2 = gateway({ sets: [{ name: taken, bands: B }] });
  await runOn(g2).run.everything(AUTO);
  const names = g2.sets.map((s) => s.name).filter((n) => n.startsWith('before '));
  assert.equal(names.length, 2, `${names}`);
  assert.deepEqual(g2.sets.find((s) => s.name === taken).bands, B, 'the earlier one is untouched');
});

test('Auto stopped in a target round: the EQ from before is put back, the record cleared, the undo dropped', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  const { run } = runOn(g, { onTake: (name, r) => { if (/target 1 R/.test(name)) r.stop(); } });
  await assert.rejects(() => run.everything(AUTO), (e) => e.stopped === true && !e.restoreFailed);
  assert.deepEqual(g.state.peq, A);
  assert.equal(readRestore(), null);
  assert.equal(g.writes.at(-1).key, 'POST /api/undo/drop');
  assert.equal(g.undo, false);
});

test('Auto: a put-back that fails is reported with the failure, the record stays, and the undo is not dropped', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  let puts = 0;
  const api = g.api;
  g.api = async (m, p, b) => { if (m === 'PUT' && p === '/api/peq' && ++puts > 1) { g.writes.push({ key: 'PUT /api/peq', body: b }); throw new Error('unit gone'); } return api(m, p, b); };
  const { run, events } = runOn(g, { onTake: (name, r) => { if (/target 1 R/.test(name)) r.stop(); } });
  await assert.rejects(() => run.everything(AUTO), (e) => e.stopped === true && e.restoreFailed.length === 1 && /unit gone/.test(e.restoreFailed[0]));
  assert.equal(readRestore().kind, 'auto');
  assert.ok(!g.writes.some((w) => w.key === 'POST /api/undo/drop'));
  assert.ok(events.some((e) => e.kind === 'phase-fail' && /unit gone/.test(e.text)), 'the run log shows it');
});

test('a gateway that serves the pages answers an unknown POST with 405, not 404: the fallback is the same', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }], missing: 405 });
  const report = await runOn(g).run.everything(AUTO);
  assert.deepEqual(report.restoreFailed, []);
  assert.deepEqual(g.asked, ['POST /api/restore-point']);
  assert.equal(g.writes.at(-1).key, 'POST /api/undo/drop');
});

// ---- Validate: pick another -----------------------------------------------------------------------------------------

const VAL = { group: 'g', positions: 1, levelDb: -30, nameFor: (s) => s, waitForMic: async () => {} };

test('Validate, pick another: the picked profile\'s own bands come from a fresh read after the switch, not from the switch\'s answer', async () => {
  const g = gateway({ profile: 'mine', sets: [{ name: 'flat', bands: [] }], own: { theirs: { peq: B, peqOff: false } } });
  g.answerPeq = A; // the answer to the switch still holds the old profile's bands
  const { run } = runOn(g);
  const rep = await run.validation({ ...VAL, play: { profile: 'theirs', set: 'flat' } });
  assert.deepEqual(rep.restoreFailed, []);
  const put = g.writes.find((w) => w.key === 'PUT /api/peq');
  assert.deepEqual(put.body, { bands: B }, 'theirs gets its own bands back');
  assert.deepEqual(g.own.theirs.peq, B);
  assert.equal(g.state.profile, 'mine');
  assert.deepEqual(g.state.peq, A);
  // The record: kept from the first write, naming both, gone once all is back; then the undo is dropped.
  const first = g.seen.find((w) => w.key === 'POST /api/profile');
  assert.deepEqual(first.rec.base, { profile: 'mine', bypassed: false, eqOff: false, bands: A, set: '' });
  const apply = g.seen.find((w) => /apply$/.test(w.key));
  assert.deepEqual(apply.rec.picked, { profile: 'theirs', eqOff: false, bands: B, changed: true });
  assert.equal(readRestore(), null);
  assert.equal(g.writes.at(-1).key, 'POST /api/undo/drop');
});

test('Validate, pick another: an EQ the unit could not re-read after the switch stops the run, and the profile goes back', async () => {
  const g = gateway({ profile: 'mine', sets: [{ name: 'flat', bands: [] }], own: { theirs: { peq: B, peqOff: false } } });
  const api = g.api;
  g.api = async (m, p, b) => { const out = await api(m, p, b); if (m === 'POST' && p === '/api/profile') g.stale = b.name === 'theirs'; return out; };
  const { run } = runOn(g);
  let takes = 0;
  run.d.take = async () => { takes++; return { id: 'x', micPeakDbfs: -30 }; };
  await assert.rejects(() => run.validation({ ...VAL, play: { profile: 'theirs', set: 'flat' } }), /could not be read/);
  assert.equal(takes, 0, 'nothing measured');
  assert.ok(!g.writes.some((w) => /apply$/.test(w.key) || w.key === 'PUT /api/peq'), 'no EQ written on bands it cannot vouch for');
  assert.deepEqual(g.writes.filter((w) => w.key === 'POST /api/profile').map((w) => w.body.name), ['theirs', 'mine']);
  assert.equal(readRestore(), null);
});

test('Validate: a put-back that fails leaves the record for the next page to offer', async () => {
  const g = gateway({ profile: 'mine', sets: [{ name: 'flat', bands: [] }] });
  const { run } = runOn(g);
  g.fail['PUT /api/peq'] = 'unit gone';
  const rep = await run.validation({ ...VAL, play: { profile: 'mine', set: 'flat' } });
  assert.equal(rep.restoreFailed.length, 1);
  assert.equal(readRestore().kind, 'validate');
  assert.ok(!g.writes.some((w) => w.key === 'POST /api/undo/drop'));
});

// ---- the gateway's clock --------------------------------------------------------------------------------------------

test('stamps and run ids are in the gateway\'s zone and by its clock, whatever the browser\'s', () => {
  const at = new Date(Date.UTC(2026, 10, 12, 3, 35, 7));
  noteSnapshot({ updatedAt: '2026-11-12T09:00:00.123456+05:30' });
  assert.equal(runId('auto', at), 'auto-20261112-090507');
  assert.equal(stamp(at), '2026-11-12 09:05');
  noteSnapshot({ updatedAt: '2026-11-11T20:00:00-08:00' });
  assert.equal(runId('validate', at), 'validate-20261111-193507');
  noteSnapshot({ updatedAt: '2026-11-12T03:00:00Z' });
  assert.equal(stamp(at), '2026-11-12 03:35');
  // The gateway's clock, from a response's Date header: a browser 10 minutes slow is corrected.
  noteDate('Thu, 12 Nov 2026 03:45:07 GMT', at.getTime());
  assert.equal(stamp(at), '2026-11-12 03:45');
  // A second's difference is the header's resolution, not a skew.
  noteDate('Thu, 12 Nov 2026 03:35:08 GMT', at.getTime());
  assert.equal(runId('auto', at), 'auto-20261112-033507');
});

test('without a snapshot the stamp is the browser\'s local time, as before', () => {
  assert.equal(runId('auto', new Date(2026, 10, 12, 9, 5, 7)), 'auto-20261112-090507');
  noteSnapshot({ updatedAt: 'nonsense' });
  assert.equal(stamp(new Date(2026, 0, 2, 23, 59, 0)), '2026-01-02 23:59');
});
