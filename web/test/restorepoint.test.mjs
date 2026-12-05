// The way back from a measurement run through the gateway's restore point (restore.js, tuneflow.js) in node: a run
// asks the gateway to record what the unit has before its first write, sends its writes with its run id, says it is
// alive between steps, and puts everything back with ONE request (or releases the point when the result is kept).
// restore.test covers the fallback for a gateway without the endpoint; restore-ui.test the pages.
import { test, beforeEach } from 'node:test';
import assert from 'node:assert/strict';

const store = new Map();
Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: {
  getItem: (k) => (store.has(k) ? store.get(k) : null), setItem: (k, v) => { store.set(k, String(v)); }, removeItem: (k) => { store.delete(k); },
} });

const { readRestore, heldPoint, putBackPoint, RUN_HEADER } = await import('../static/restore.js');
const { TuneRun } = await import('../static/tuneflow.js');
const { resetClock } = await import('../static/gwclock.js');

beforeEach(() => { store.clear(); resetClock(); });

const DISTURBED = 'someone changed what the unit plays while this measurement run was at work; the run was stopped and nothing was put back (the notice at the top of the page offers what the unit had before the run)';
const A = [{ Fc: 50, dB: -3, Q: 4 }];
const B = [{ Fc: 80, dB: -2, Q: 3 }];
const same = (x, y) => JSON.stringify(x) === JSON.stringify(y);

/**
 * A gateway in memory with a restore point: the unit's profile, bypass and EQ (kept per profile and bypass version),
 * saved sets; every request logged with the run id it carried.
 */
function gateway({ profile = 'p', bypassed = false, peq = A, peqOff = false, stash = null, sets = [], own = {}, failStep = null } = {}) {
  const key = (name, byp) => `${name}${byp ? '|bypass' : ''}`;
  const g = {
    state: { connected: true, profile, bypassed, peq, peqOff }, stash, sets: [...sets], own: { ...own }, calls: [], point: null, failStep, seq: 0, undo: false,
    fail: {},
  };
  const eqNow = () => ({ eqOff: g.state.peqOff, bands: g.state.peqOff ? g.stash : g.state.peq });
  const park = () => { g.own[key(g.state.profile, g.state.bypassed)] = { peq: g.state.peq, peqOff: g.state.peqOff, stash: g.stash }; };
  const select = (name, byp) => {
    park();
    const o = g.own[key(name, byp)] || { peq: [], peqOff: false, stash: null };
    g.state = { ...g.state, profile: name, bypassed: byp, peq: o.peq, peqOff: o.peqOff };
    g.stash = o.stash || null;
  };
  const setEQ = (eq) => { g.stash = eq.eqOff ? eq.bands : null; g.state = { ...g.state, peq: eq.eqOff ? [] : eq.bands, peqOff: eq.eqOff }; };
  const err = (status, message) => Object.assign(new Error(message), { status });
  g.api = async (method, path, body, opts) => {
    const k = `${method} ${path}`;
    const run = opts && opts.headers && opts.headers[RUN_HEADER];
    if (k !== 'GET /api/state') g.calls.push({ key: k, body, run, unit: { ...g.state } });
    if (g.fail[k]) throw err(502, g.fail[k]);
    const s = g.state;
    const mine = g.point && run && run === g.point.run;
    // The gateway records another variant's EQ before the run's own write changes it.
    const guard = () => { if (mine && key(s.profile, s.bypassed) !== g.point.at && !g.point.others[key(s.profile, s.bypassed)]) g.point.others[key(s.profile, s.bypassed)] = { profile: s.profile, bypassed: s.bypassed, ...eqNow() }; };
    if (k === 'GET /api/state') return { ...s };
    if (k === 'GET /api/peq/sets') return { sets: g.sets };
    if (k === 'POST /api/restore-point') {
      if (g.point && g.point.run !== body.run) throw err(409, `restore point ${g.point.id} of run ${g.point.run} is pending: put it back or release it first`);
      if (!g.point) g.point = { id: `rp${++g.seq}`, reason: body.reason, run: body.run, at: key(s.profile, s.bypassed), base: { profile: s.profile, bypassed: s.bypassed, ...eqNow() }, others: {}, touches: 0 };
      const set = g.sets.find((x) => same(x.bands, g.point.base.bands));
      return { id: g.point.id, reason: g.point.reason, run: g.point.run, ...g.point.base, eqSet: set ? set.name : '', matches: true, live: true };
    }
    if (k === 'GET /api/restore-point') {
      if (!g.point) return null;
      const b = g.point.base;
      return { id: g.point.id, reason: g.point.reason, run: g.point.run, ...b, matches: s.profile === b.profile && s.bypassed === b.bypassed && same(eqNow(), { eqOff: b.eqOff, bands: b.bands }), live: !g.orphan };
    }
    if (k === 'POST /api/restore-point/touch') {
      if (!g.point || (body.id && body.id !== g.point.id)) throw err(409, 'this run\'s restore point is not pending any more: what the unit had was put back or released meanwhile (the run was not heard from for too long, or it was done from another page)');
      if (g.point.disturbed) throw err(409, DISTURBED);
      g.point.touches++;
      return { id: g.point.id, live: true };
    }
    if (k === 'POST /api/restore-point/release') {
      const had = Boolean(g.point);
      g.point = null;
      g.undo = false;
      return { released: had };
    }
    if (k === 'POST /api/restore-point/restore') {
      if (!g.point) return { restored: false, pending: false, steps: [] };
      // The run's own end does not put back over somebody else's choice; a person's request (no run) does.
      if (g.point.disturbed && body.run === g.point.run) return { restored: false, pending: true, disturbed: true, steps: [{ what: 'nothing was put back', ok: false, error: DISTURBED }] };
      const steps = [];
      const step = (what, fn) => { if (g.failStep && g.failStep.test(what)) { steps.push({ what, ok: false, error: 'unit: write refused' }); return false; } fn(); steps.push({ what, ok: true }); return true; };
      for (const o of Object.values(g.point.others)) {
        if (!(s.profile === o.profile && g.state.bypassed === o.bypassed) && !step(`profile "${o.profile}"${o.bypassed ? ' (bypassed)' : ''}`, () => select(o.profile, o.bypassed))) continue;
        if (!same(eqNow(), { eqOff: o.eqOff, bands: o.bands })) step(`${o.bands.length} EQ band(s) on "${o.profile}"${o.bypassed ? ' (bypassed)' : ''}`, () => setEQ(o));
      }
      const b = g.point.base;
      if ((g.state.profile === b.profile && g.state.bypassed === b.bypassed) || step(`profile "${b.profile}"${b.bypassed ? ' (bypassed)' : ''}`, () => select(b.profile, b.bypassed))) {
        if (!same(eqNow(), { eqOff: b.eqOff, bands: b.bands })) step(`${b.bands.length} EQ band(s) on "${b.profile}"`, () => setEQ(b));
      }
      const restored = steps.every((x) => x.ok);
      if (restored) { g.point = null; g.undo = false; }
      return { restored, pending: !restored, steps };
    }
    if (k === 'POST /api/peq/off') { guard(); if (!s.peqOff) { g.stash = s.peq; g.state = { ...s, peq: [], peqOff: true }; } g.undo = true; return { off: true, bands: [] }; }
    if (k === 'POST /api/peq/on') { guard(); g.state = { ...s, peq: g.stash, peqOff: false }; g.stash = null; g.undo = true; return { off: false, bands: g.state.peq }; }
    if (k === 'PUT /api/peq') { guard(); g.state = { ...s, peq: body.bands, peqOff: false }; g.stash = null; g.undo = true; return {}; }
    if (k === 'POST /api/undo/drop') { const was = g.undo; g.undo = false; return { dropped: was }; }
    if (k === 'POST /api/profile') { select(body.name, Boolean(body.bypass)); g.undo = true; return { ...g.state }; }
    if (k === 'POST /api/profile/bypass') { select(s.profile, Boolean(body.on)); g.undo = true; return { ...g.state }; }
    let m;
    if ((m = path.match(/^\/api\/peq\/sets\/([^/]+)(\/apply)?$/))) {
      const name = decodeURIComponent(m[1]);
      if (m[2]) { guard(); g.state = { ...s, peq: g.sets.find((x) => x.name === name).bands, peqOff: false }; g.stash = null; g.undo = true; return {}; }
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
  g.request = async (m, p, b, o) => { try { return { data: await g.api(m, p, b, o) }; } catch (e) { return { error: e.message, status: e.status || 0 }; } };
  g.keys = () => g.calls.map((c) => c.key);
  g.count = (k) => g.calls.filter((c) => c.key === k).length;
  return g;
}

function runOn(g, { onTake } = {}) {
  let n = 0;
  const events = [];
  const run = new TuneRun({
    api: (m, p, b, o) => g.api(m, p, b, o), request: (m, p, b, o) => g.request(m, p, b, o), sleep: async () => {}, unit: () => g.state, maxSweep: () => -20, emit: (e) => events.push(e),
    take: async (side, name) => { if (onTake) await onTake(name, run); return { id: `m${++n}`, micPeakDbfs: -30, recording: { noiseDb: -60 } }; },
  });
  return { run, events };
}
const AUTO = { repeats: 2, eqCheck: true, match: true, target: { id: 'harman2013', name: 'Harman' } };
const VAL = { group: 'g', positions: 1, levelDb: -30, nameFor: (s) => s, waitForMic: async () => {} };
const unitWrite = (k) => /^(PUT \/api\/peq$|POST \/api\/peq\/(off|on)$|POST \/api\/peq\/sets\/.*\/apply$|POST \/api\/profile)/.test(k);

// ---- Auto -----------------------------------------------------------------------------------------------------------

test('Auto: the gateway records what the unit has before the run\'s first EQ write, and the run\'s writes carry its id', async () => {
  const g = gateway({ sets: [{ name: 'other', bands: B }] });
  const { run, events } = runOn(g);
  const report = await run.everything(AUTO);
  const taken = g.calls.findIndex((c) => c.key === 'POST /api/restore-point');
  const first = g.calls.findIndex((c) => unitWrite(c.key));
  assert.ok(taken >= 0 && taken < first, `the point before the first write: ${g.keys()}`);
  assert.deepEqual(g.calls[taken].body, { reason: 'auto', run: report.run.id });
  assert.deepEqual(g.calls[taken].unit.peq, A, 'taken while the unit still holds the EQ from before');
  // A custom EQ is still saved as a set, before the first write, bands only.
  const before = g.calls.find((c) => /^PUT \/api\/peq\/sets\/before%20/.test(c.key));
  assert.ok(before && g.calls.indexOf(before) < first, `saved first: ${g.keys()}`);
  assert.deepEqual(before.body, { bands: A });
  assert.ok(events.some((e) => e.kind === 'note' && /saved as "before /.test(e.text)));
  assert.equal(report.prevSet, decodeURIComponent(before.key.split('/').pop()));
  // Every write to the unit after it is the run's own, by its id.
  for (const c of g.calls.slice(taken).filter((x) => unitWrite(x.key))) assert.equal(c.run, report.run.id, `${c.key} carries the run id`);
  // No record in the page's storage: the gateway holds it.
  assert.equal(readRestore(), null);
});

test('Auto, kept: nothing is put back; the point is released with one request and the page writes no put-back of its own', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  const { run } = runOn(g);
  const report = await run.everything(AUTO);
  assert.equal(report.target.kept, true);
  assert.equal(g.count('POST /api/restore-point/release'), 1);
  assert.equal(g.count('POST /api/restore-point/restore'), 0);
  assert.equal(g.count('POST /api/undo/drop'), 0, 'the gateway drops the undo step with the point');
  assert.equal(g.point, null);
  assert.equal(g.undo, false);
  assert.equal(heldPoint(), null);
  assert.deepEqual(report.restoreFailed, []);
});

test('Auto stopped in a target round: ONE request puts the EQ from before back', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  const { run } = runOn(g, { onTake: (name, r) => { if (/target 1 R/.test(name)) r.stop(); } });
  await assert.rejects(() => run.everything(AUTO), (e) => e.stopped === true && !e.restoreFailed);
  assert.deepEqual(g.state.peq, A);
  const at = g.calls.findIndex((c) => c.key === 'POST /api/restore-point/restore');
  assert.ok(at >= 0, `${g.keys()}`);
  assert.deepEqual(g.calls[at].body, { id: 'rp1', run: run.run.id }, 'the run says it is the one asking: the gateway then checks nobody else changed the unit');
  assert.deepEqual(g.calls.slice(at + 1).map((c) => c.key), [], 'nothing after it: no page-side writes, no undo drop, no release');
  assert.equal(g.count('POST /api/restore-point/restore'), 1);
  assert.equal(g.point, null);
  assert.equal(heldPoint(), null);
});

test('Auto: steps the gateway could not put back are the run\'s result, each with its reason; the point stays with the gateway', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }], failStep: /EQ band/ });
  const { run, events } = runOn(g, { onTake: (name, r) => { if (/target 1 R/.test(name)) r.stop(); } });
  await assert.rejects(() => run.everything(AUTO), (e) => e.stopped === true && e.restoreFailed.length === 1 && /1 EQ band\(s\) on "p": write refused/.test(e.restoreFailed[0]));
  assert.notEqual(g.point, null, 'kept for another try');
  assert.equal(g.count('POST /api/restore-point/release'), 0);
  assert.equal(heldPoint(), null, 'this page no longer keeps it alive: every page offers it');
  assert.ok(events.some((e) => e.kind === 'phase-fail' && /write refused/.test(e.text)), 'the run log shows it');
});

test('somebody else changed the unit under the run: the touch stops it with the gateway\'s reason, and it puts nothing back', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  let after = 0;
  const { run } = runOn(g, { onTake: (name) => {
    if (g.point && g.point.disturbed) after++;
    if (/EQ off L/.test(name)) { g.state = { ...g.state, peq: B, peqOff: false }; g.point.disturbed = true; } // the listener, from their phone
  } });
  await assert.rejects(() => run.everything(AUTO), (e) => /someone changed what the unit plays/.test(e.message) && /nothing was put back/.test(e.message) && !e.stopped);
  assert.equal(after, 0, 'no sweep after the unit was somebody else\'s');
  assert.equal(g.count('POST /api/restore-point/restore'), 0, 'not this run\'s to put back');
  assert.deepEqual(g.state.peq, B, 'the listener\'s choice stays');
  assert.notEqual(g.point, null, 'the gateway keeps the point: the banner offers it');
  assert.equal(heldPoint(), null);
});

test('the run\'s own end on a unit somebody else changed: the gateway puts nothing back, and the run says so', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  const { run } = runOn(g, { onTake: (name, r) => {
    if (/target 1 R/.test(name)) { g.state = { ...g.state, peq: B, peqOff: false }; g.point.disturbed = true; r.stop(); } // changed, then Stop before any touch
  } });
  await assert.rejects(() => run.everything(AUTO), (e) => e.stopped === true && e.restoreFailed.length === 1 && /nothing was put back: someone changed what the unit plays/.test(e.restoreFailed[0]));
  assert.deepEqual(g.state.peq, B, 'the listener\'s choice stays');
  assert.notEqual(g.point, null);
  // Asked for by a person (the banner: no run named), it is put back.
  const r = await putBackPoint(g.request, g.point.id);
  assert.equal(r.restored, true);
  assert.deepEqual(g.calls.at(-1).body, { id: 'rp1' }, 'the banner names no run');
  assert.deepEqual(g.state.peq, A);
});

test('a run says it is alive before every sweep; a point that is gone stops the run instead of measuring something else', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  let touched = null;
  let after = 0;
  const { run } = runOn(g, { onTake: (name) => {
    if (g.gone) after++;
    if (/EQ off L/.test(name)) { touched = g.point.touches; g.point = null; g.gone = true; } // the watchdog put it back, or another page did
  } });
  await assert.rejects(() => run.everything(AUTO), (e) => /put back|released/.test(e.message) && !e.stopped);
  assert.ok(touched >= 1, 'touched before the sweep');
  assert.equal(after, 0, 'no sweep after the point was gone');
  assert.equal(g.count('POST /api/restore-point/restore'), 0, 'not this run\'s to put back any more');
  assert.equal(heldPoint(), null);
});

test('an earlier run\'s point that the unit already matches is released and the run takes its own; one that is not back stops the run', async () => {
  const g = gateway({ sets: [{ name: 'room', bands: A }] });
  g.point = { id: 'old', reason: 'auto', run: 'auto-20261112-090507', at: 'p', base: { profile: 'p', bypassed: false, eqOff: false, bands: A }, others: {}, touches: 0 };
  g.orphan = true;
  g.seq = 1;
  const { run } = runOn(g);
  await run.everything(AUTO);
  const rel = g.calls.find((c) => c.key === 'POST /api/restore-point/release');
  assert.deepEqual(rel.body, { id: 'old' });
  assert.equal(g.count('POST /api/restore-point'), 2);

  const g2 = gateway({ peq: B, sets: [{ name: 'room', bands: A }] }); // the old run's trial EQ still plays
  g2.point = { id: 'old', reason: 'auto', run: 'auto-20261112-090507', at: 'p', base: { profile: 'p', bypassed: false, eqOff: false, bands: A }, others: {}, touches: 0 };
  g2.orphan = true;
  await assert.rejects(() => runOn(g2).run.everything(AUTO), /interrupted/);
  assert.equal(g2.point.id, 'old', 'left for the listener to decide');
  assert.ok(!g2.calls.some((c) => unitWrite(c.key)), 'nothing written');
});

// ---- Validate: pick another -----------------------------------------------------------------------------------------

test('Validate, pick another: the profile, its bypass and both EQs come back from one request', async () => {
  const g = gateway({ profile: 'mine', bypassed: true, sets: [{ name: 'flat', bands: [] }], own: { theirs: { peq: B, peqOff: false } } });
  const { run } = runOn(g);
  const rep = await run.validation({ ...VAL, play: { profile: 'theirs', set: 'flat' } });
  assert.deepEqual(rep.restoreFailed, []);
  const keys = g.keys().filter((k) => unitWrite(k) || /restore-point(\/restore|\/release)?$/.test(k));
  assert.deepEqual(keys, ['POST /api/restore-point', 'POST /api/profile', 'POST /api/peq/sets/flat/apply', 'POST /api/restore-point/restore']);
  assert.deepEqual(g.calls.find((c) => c.key === 'POST /api/restore-point').body, { reason: 'validate', run: rep.run.id });
  for (const k of ['POST /api/profile', 'POST /api/peq/sets/flat/apply']) assert.equal(g.calls.find((c) => c.key === k).run, rep.run.id);
  assert.equal(g.state.profile, 'mine');
  assert.equal(g.state.bypassed, true);
  assert.deepEqual(g.state.peq, A);
  assert.deepEqual(g.own.theirs.peq, B, 'theirs has its own bands again');
  assert.equal(g.point, null);
  assert.equal(readRestore(), null);
});

test('Validate: an EQ that is off is not turned on just to learn its bands (the gateway knows them)', async () => {
  const g = gateway({ profile: 'mine', peq: [], peqOff: true, stash: A, sets: [{ name: 'flat', bands: [] }] });
  const { run } = runOn(g);
  await run.validation({ ...VAL, play: { profile: 'mine', set: 'flat' } });
  assert.equal(g.count('POST /api/peq/on'), 0);
  assert.equal(g.state.peqOff, true);
  assert.deepEqual(g.stash, A);
});

test('Validate: a switch that fails half-way is put back by the same one request, and what could not be is said', async () => {
  const g = gateway({ profile: 'mine', sets: [{ name: 'flat', bands: [] }], own: { theirs: { peq: B, peqOff: false } }, failStep: /profile "mine"/ });
  g.fail['POST /api/peq/sets/flat/apply'] = 'unit gone';
  const { run } = runOn(g);
  let takes = 0;
  run.d.take = async () => { takes++; return { id: 'x', micPeakDbfs: -30 }; };
  await assert.rejects(() => run.validation({ ...VAL, play: { profile: 'theirs', set: 'flat' } }), (e) => /unit gone/.test(e.message) && e.restoreFailed.length === 1 && /profile "mine": write refused/.test(e.restoreFailed[0]));
  assert.equal(takes, 0, 'nothing measured');
  assert.equal(g.count('POST /api/restore-point/restore'), 1);
});

// ---- Speaker Auto ---------------------------------------------------------------------------------------------------

const SPK = { name: 'speaker', levelDb: -30, waitForMic: async () => {}, design: { params: {}, outputs: { left: 2, right: 3 } } };

test('Speaker Auto: the bypass and the room EQ it turned off come back through the gateway, in one request', async () => {
  const g = gateway({ profile: 'mine', own: { 'mine|bypass': { peq: B, peqOff: false } } });
  const { run } = runOn(g);
  let during = null;
  run.d.take = async () => { during = { ...g.state }; return { id: 'x', micPeakDbfs: -30 }; };
  const rep = await run.speaker({ ...SPK, before: () => run.uncorrect() });
  assert.equal(during.bypassed, true, 'measured with the correction bypassed');
  assert.equal(during.peqOff, true, 'and the room EQ off');
  const keys = g.keys().filter((k) => unitWrite(k) || /restore-point(\/restore|\/release)?$/.test(k));
  assert.deepEqual(keys, ['POST /api/restore-point', 'POST /api/profile/bypass', 'POST /api/peq/off', 'POST /api/restore-point/restore']);
  assert.deepEqual(g.calls.find((c) => c.key === 'POST /api/restore-point').body, { reason: 'speaker', run: rep.run.id });
  for (const k of ['POST /api/profile/bypass', 'POST /api/peq/off']) assert.equal(g.calls.find((c) => c.key === k).run, rep.run.id);
  assert.equal(g.state.bypassed, false);
  assert.deepEqual(g.state.peq, A);
  assert.deepEqual(g.own['mine|bypass'], { peq: B, peqOff: false, stash: null }, 'the bypass version has its EQ on again');
  assert.deepEqual(rep.restoreFailed, []);
  // The design is asked only after everything is back.
  assert.ok(g.keys().indexOf('POST /api/restore-point/restore') < g.keys().indexOf('POST /api/correct/preview'));
});

test('Speaker Auto: a put-back that fails is part of the result, on a stop too', async () => {
  const g = gateway({ profile: 'mine', failStep: /profile "mine"/ });
  const { run } = runOn(g);
  run.d.take = async () => { run.stop(); return { id: 'x', micPeakDbfs: -30 }; };
  await assert.rejects(() => run.speaker({ ...SPK, before: () => run.uncorrect() }), (e) => e.stopped === true && e.restoreFailed.length === 1);
  assert.notEqual(g.point, null);
});

test('Speaker Auto: nothing to take out, nothing recorded or written', async () => {
  const g = gateway({ profile: 'mine', bypassed: true, peq: [] });
  const { run } = runOn(g);
  await run.speaker({ ...SPK, before: () => run.uncorrect() });
  assert.equal(g.count('POST /api/restore-point'), 0);
  assert.ok(!g.calls.some((c) => unitWrite(c.key)));
});
