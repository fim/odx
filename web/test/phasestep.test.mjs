// The phase/step plotting module (web/static/plots/phasestep.js): scales, trust, series, queries and drawing, without
// a browser (a recording stand-in for the canvas context).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  wrapDeg, phaseScale, gdScale, stepScale, ticks, segments, series, traces, scaleFor, trustedFlags, detailQuery,
  suggestedProfiles, howToRead, draw, readout, legend,
} from '../static/plots/phasestep.js';

const logGrid = (lo, hi, n) => Array.from({ length: n }, (_, i) => lo * (hi / lo) ** (i / (n - 1)));

// A passive three-way after the gateway's fit: 0° at the fit band's low end, about −360° by 5 kHz; untrusted below
// 317 Hz (a 3.15 ms window).
function threeWay(over = {}) {
  const freqs = logGrid(20, 20000, 200);
  return {
    gateMs: 3.15, trustedFromHz: 317.5, freqs,
    phaseDeg: freqs.map((f) => (f < 317.5 ? 400 * Math.log10(317.5 / f) : -360 * Math.min(1, Math.log10(f / 317.5) / Math.log10(5000 / 317.5)))),
    groupDelayMs: freqs.map((f) => 1 / (1 + f / 400)),
    trusted: freqs.map((f) => f >= 317.5),
    stepTimes: Array.from({ length: 300 }, (_, i) => -0.5 + i * 0.0183),
    step: Array.from({ length: 300 }, (_, i) => (i < 27 ? 0 : -0.4 * Math.exp(-(i - 27) / 30))),
    stepMinPhase: Array.from({ length: 300 }, (_, i) => (i < 27 ? 0 : -0.3 * Math.exp(-(i - 27) / 60))),
    reflectionMs: 3.22,
    ...over,
  };
}

test('wrapped phase folds into (−180°, 180°]', () => {
  assert.deepEqual([0, 179, 181, -181, 360, -540, 540].map(wrapDeg), [0, 179, -179, 179, 0, 180, 180]);
});

test('the unwrapped phase scale holds 0° and ticks in multiples of 90° or 180°', () => {
  assert.deepEqual(phaseScale([], true), { lo: -180, hi: 180, step: 90 });
  for (const vals of [[-358, 2], [-20, 15], [-1200, 300], [100, 500]]) {
    const s = phaseScale(vals, false);
    assert.ok(s.lo <= Math.min(0, ...vals) && s.hi >= Math.max(0, ...vals), JSON.stringify([vals, s]));
    assert.ok(s.step % 90 === 0 && (s.step === 90 || s.step % 180 === 0), `step ${s.step}`);
    assert.ok(s.lo % s.step === 0, `lo ${s.lo} off the ticks`);
    assert.ok((s.hi - s.lo) / s.step <= 9, `${(s.hi - s.lo) / s.step} intervals`);
    assert.ok(ticks(s).includes(0));
  }
  assert.equal(phaseScale([-358, 2], false).step, 90);
});

test('group delay and step scales', () => {
  const g = gdScale([0.1, 0.2, 5, 0.3]);
  assert.ok(g.lo <= -1 && g.hi >= 1);
  assert.deepEqual(stepScale([0, 0.5, 1]), { lo: -0.3, hi: 1.1, step: 0.5 });
  assert.equal(stepScale([-0.5, 1]).lo, -1.1);
  // Ticks fall on multiples of the step, so the step's axis reads 0 and 1.
  assert.deepEqual(ticks(stepScale([0, 1])), [0, 0.5, 1]);
  assert.deepEqual(ticks(stepScale([-1, 1])), [-1, -0.5, 0, 0.5, 1]);
});

test('segments split a trace where trust changes, overlapping so the line stays joined', () => {
  assert.deepEqual(segments([false, false, true, true, true]), [{ from: 0, to: 1, trusted: false }, { from: 1, to: 4, trusted: true }]);
  assert.deepEqual(segments([true, true]), [{ from: 0, to: 1, trusted: true }]);
});

test('trust comes from the answer, or from its window for an older one', () => {
  const d = threeWay();
  assert.deepEqual(trustedFlags(d), d.trusted);
  const old = { ...d, trusted: undefined, trustedFromHz: undefined };
  assert.deepEqual(trustedFlags(old), d.freqs.map((f) => f >= 1000 / 3.15));
});

test('steps are normalised to their own peak, the ideal with the same factor', () => {
  const s = series(threeWay(), 'step');
  assert.equal(Math.min(...s.ys), -1);
  assert.ok(Math.abs(Math.min(...s.ideal) + 0.75) < 1e-9);
  const w = series(threeWay(), 'phase', { wrapped: true });
  assert.ok(w.ys.every((v) => v > -180 && v <= 180));
});

test('before is thin and after bold; alone the measurement is bold', () => {
  const d = threeWay();
  assert.deepEqual(traces({ kind: 'phase', before: d }).map((t) => t.role), ['only']);
  const both = traces({ kind: 'phase', before: d, after: d, labels: { before: 'Measured', after: 'With maple_a1_room' } });
  assert.deepEqual(both.map((t) => [t.role, t.label]), [['before', 'Measured'], ['after', 'With maple_a1_room']]);
  const key = legend({ kind: 'step', before: d, after: d, labels: { after: 'With EQ room' } }, '#E89B0C');
  assert.ok(key[0].width < key[1].width, 'before thinner than after');
  assert.equal(key[2].role, 'ideal');
  // The scale ignores what the window cannot resolve (the 400° climb below 317 Hz).
  const sc = scaleFor({ kind: 'phase', before: d });
  assert.ok(sc.hi <= 90, `scale to ${sc.hi}° includes untrusted points`);
});

test('the query carries only what differs from the gateway’s defaults', () => {
  assert.equal(detailQuery({ gate: 3.15 }), 'gate=3.15&points=200');
  assert.equal(detailQuery({ gate: 'max', excess: true, eq: 'room', profile: 'maple a1' }), 'gate=max&points=200&phase=excess&eq=room&profile=maple%20a1');
  assert.equal(detailQuery({ gate: 2, bypass: true }), 'gate=2&points=200', 'bypass alone means nothing');
});

test('the correction picker suggests the active profile, then the starred ones, then the rest', () => {
  const ps = [{ name: 'headphones' }, { name: 'maple_a1_room' }, { name: 'listening room' }, { name: 'Maple v2' }];
  assert.deepEqual(suggestedProfiles(ps, 'listening room', ['Maple v2', 'maple_a1_room', 'gone']).map((p) => p.name + (p.note ? ` (${p.note})` : '')),
    ['listening room (active)', 'maple_a1_room', 'Maple v2', 'headphones']);
  assert.deepEqual(suggestedProfiles(ps, 'listening room').map((p) => p.name),
    ['listening room', 'headphones', 'maple_a1_room', 'Maple v2'], 'nothing starred: the unit\'s own order');
  assert.deepEqual(suggestedProfiles([], ''), []);
});

test('how to read: plain words per view, naming the window and the flip when they apply', () => {
  const p = howToRead('phase', { flipped: true, trustedFromHz: 317.5 }).join(' ');
  assert.match(p, /flat line near 0°/);
  assert.match(p, /318 Hz/);
  assert.match(p, /inverted polarity/);
  assert.match(p, /three-way/);
  assert.match(p, /DEQX/);
  assert.doesNotMatch(howToRead('phase', {}).join(' '), /inverted/);
  assert.match(howToRead('step').join(' '), /ideal/);
  assert.match(howToRead('step').join(' '), /first reflection/);
  assert.match(howToRead('gd').join(' '), /Group delay/);
});

// A canvas context that records what it is asked to do.
function recorder() {
  const calls = [];
  return new Proxy({ calls, measureText: (s) => ({ width: s.length * 6 }) }, {
    get(t, k) { return k in t ? t[k] : (...a) => calls.push([k, ...a]); },
    set(t, k, v) { calls.push(['set', k, v]); return true; },
  });
}

test('drawing reports the faded band, the ideal, the reflection and the ticks', () => {
  const pal = { bg: '#101215', grid: '#2A2E33', text: '#C9CDD2' };
  const d = threeWay();
  const ph = draw(recorder(), 800, 400, pal, { kind: 'phase', before: d }, '#E89B0C');
  assert.equal(ph.traces, 1);
  assert.equal(ph.faded, true);
  assert.equal(ph.trustedFromHz, 317.5);
  assert.ok(ph.ticks.includes(0) && ph.ticks.every((v) => v % 90 === 0));
  const st = draw(recorder(), 800, 400, pal, { kind: 'step', before: d, after: threeWay({ step: d.step.map((v) => -v) }) }, '#5B8DEF');
  assert.equal(st.traces, 2);
  assert.equal(st.ideal, true);
  assert.equal(st.reflectionMs, 3.22);
  const r = readout({ kind: 'phase', before: d, after: d, labels: { after: 'With EQ' } }, 800, 400, 400);
  assert.match(r.text, /Hz · measured −?\d+° · with eq −?\d+°/);
});
