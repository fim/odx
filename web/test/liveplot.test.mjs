// The live plot module (web/static/plots/live.js): trust runs, level alignment, ranges, timeline, status, SVG.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { side, runs, aligned, bandLevel, dbRange, timeline, statusText, plotSVG, readout, xOf, hzAt, PAD } from '../static/plots/live.js';
import { liveCurves, liveSession } from './mockgateway.mjs';

const curve = (db, coh) => ({ hz: db.map((_, i) => 100 * 2 ** i), db, deg: db.map(() => 0), coh });

test('runs split at the trust threshold and share their boundary point', () => {
  const r = runs(curve([0, 1, 2, 3, 4, 5], [0.9, 0.9, 0.2, 0.2, 0.9, 0.9]));
  assert.deepEqual(r.map((x) => [x.trusted, x.idx]), [[true, [0, 1]], [false, [1, 2, 3]], [true, [3, 4, 5]]]);
  // A band with no signal ends the line instead of drawing a cliff to −120 dB.
  const gap = runs(curve([0, 1, -120, 3, 4], [0.9, 0.9, 0, 0.9, 0.9]));
  assert.deepEqual(gap.map((x) => x.idx), [[0, 1], [3, 4]]);
});

test('alignment puts the 300–600 Hz median at 0 dB, from trusted points', () => {
  const c = side(liveCurves(-17));
  const a = aligned(c);
  assert.ok(Math.abs(bandLevel(a)) < 1e-9);
  assert.ok(Math.abs(a.offset - bandLevel(c)) < 1e-9);
  assert.ok(Math.abs(a.offset + 17) < 1, `offset ${a.offset}`);
});

test('the dB range covers trusted points only and stays at least 30 dB tall', () => {
  const c = curve([-6, -5, -80, -4], [0.9, 0.9, 0.1, 0.9]);
  const r = dbRange([c]);
  assert.ok(r.lo <= -6 && r.hi >= -4 && r.hi - r.lo >= 30, JSON.stringify(r));
  assert.ok(r.lo > -80, 'an untrusted −80 dB reading stretched the range');
});

test('the timeline has a segment per state and the volume marks', () => {
  const s = liveSession();
  const t = timeline(s.events, 44);
  assert.equal(t.segs.length, 2);
  assert.deepEqual([t.segs[0].from, t.segs[0].to, t.segs[1].to], [1.2, 26.5, 44]);
  assert.equal(t.marks.length, 1);
  assert.equal(t.end, 44);
});

test('the status line says what is happening', () => {
  assert.match(statusText(null), /Pick a track/);
  assert.match(statusText(liveSession()), /Locked, 43 s into So What\. Clock drift \+23\.4 ppm/);
  assert.match(statusText(liveSession({ status: { locked: false }, stage: 'measuring' })), /Listening for the music/);
  assert.match(statusText(liveSession({ running: false, stored: ['a', 'b'] })), /2 measurements were stored/);
  assert.match(statusText(liveSession({ running: false, stored: [] })), /enough music/);
  assert.match(statusText(liveSession({ running: false, error: 'the microphone delivers digital silence' })), /^Ended: the microphone/);
});

test('the SVG draws the live curve bold over states, faint where untrusted', () => {
  const live = { ...side(liveCurves(-6)), role: 'live', colour: '#F5A524', name: 'Live' };
  const st = { ...side(liveCurves(-9)), role: 'state', colour: '#46D39A', name: 'flat' };
  const { svg } = plotSVG({ curves: [live, st] }, 960, 360);
  const paths = svg.match(/<path [^>]*>/g);
  const liveIdx = paths.findIndex((p) => p.includes('c-live'));
  assert.ok(liveIdx > paths.findLastIndex((p) => p.includes('c-state')), 'the live curve is drawn last');
  assert.ok(paths.some((p) => p.includes('c-live faint')), 'the untrusted ends are faint');
  assert.ok(paths.some((p) => /class="c-live"/.test(p)), 'the trusted middle is solid');
  assert.match(svg, />1k</);
  const phase = plotSVG({ curves: [live], phase: true }, 960, 360);
  assert.match(phase.svg, />180°</);
});

test('the scale and the readout agree', () => {
  assert.ok(Math.abs(hzAt(xOf(1000, 960), 960) - 1000) < 1e-6);
  assert.equal(xOf(20, 960), PAD.l);
  const live = { ...side(liveCurves(-6)), role: 'live', colour: '#F5A524', name: 'Live' };
  const r = readout({ curves: [live] }, 960, xOf(1000, 960));
  assert.ok(Math.abs(r.hz - 1000) < 1);
  assert.equal(r.rows[0].trusted, true);
  assert.match(r.rows[0].text, /dB$/);
  assert.equal(readout({ curves: [live] }, 960, 5), null);
});

test('the verdict is for the state picked, else the one playing, else the one with the most music', async () => {
  const { focusState } = await import('../static/plots/live.js');
  const s = liveSession();
  assert.equal(focusState(s, ''), 'listening room|false|room', 'the one playing');
  assert.equal(focusState(s, 'tweeter_protected_allpass|false|room'), 'tweeter_protected_allpass|false|room');
  assert.equal(focusState(s, 'gone'), 'listening room|false|room', 'a pick that is gone falls back');
  assert.equal(focusState({ ...s, running: false }, ''), 'tweeter_protected_allpass|false|room', 'ended: the most music');
  assert.equal(focusState({ ...s, states: s.states.map(({ verdict, ...x }) => x) }, ''), '', 'no verdict yet');
  assert.equal(focusState(null, ''), '');
});

test('the target overlay is the verdict target, at the curve level unless the curves are lined up', async () => {
  const { targetOverlay } = await import('../static/plots/live.js');
  const v = liveSession().states[1].verdict;
  const { hz } = liveCurves();
  const t = targetOverlay(v, 'H', true, hz);
  assert.equal(t.hz.length, v.target.db.length);
  assert.deepEqual(t.db, v.target.db);
  assert.deepEqual([t.lo, t.hi, t.tol], [25, 500, 3]);
  const raw = targetOverlay(v, 'H', false, hz);
  assert.ok(Math.abs(raw.db[0] - (v.target.db[0] + v.checks.H.levelDb)) < 1e-9);
  // From the speakers' roll-off up, as the check scored it.
  const ro = targetOverlay({ ...v, checks: { H: { ...v.checks.H, tolerances: [{ lowHz: 50, highHz: 500, db: 3 }] } } }, 'H', true, hz);
  assert.equal(ro.lo, 50);
  assert.equal(targetOverlay(v, 'L', true, hz), null, 'per side: no overlay');
  assert.equal(targetOverlay(null, 'H', true, hz), null);
});

test('the SVG draws the target and its tolerance band under the curves', () => {
  const live = { ...side(liveCurves(-6)), role: 'live', colour: '#F5A524', name: 'Live' };
  const v = liveSession().states[1].verdict;
  const target = { hz: liveCurves().hz, db: v.target.db, lo: 25, hi: 500, tol: 3 };
  const { svg } = plotSVG({ curves: [live], target }, 960, 360);
  const tgt = svg.indexOf('class="tgt"'), band = svg.indexOf('class="tgt-band"'), curve = svg.indexOf('c-live');
  assert.ok(band > 0 && tgt > band && curve > tgt, 'band, then target, then curves');
  assert.equal(plotSVG({ curves: [live], target, phase: true }, 960, 360).svg.includes('tgt'), false, 'no target on the phase view');
});
