// The comparison curves module (web/static/plots/compare.js): series, deltas against A, the plain-language summary
// and the SVG.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { series, deltas, bandMeans, summary, chartSVG, deltaRange, COLOURS } from '../static/plots/compare.js';

const grid = Array.from({ length: 240 }, (_, k) => 20 * 2 ** (k / 24));
const curve = (fn) => grid.map(fn);
const contender = (label, seat, filter = seat) => ({ label, name: label.toLowerCase(), offsetDb: 0, atSeat: { left: seat, right: seat, both: seat }, filter: { left: filter, right: filter, both: filter } });
const room = curve((f) => 3 * Math.exp(-((Math.log2(f / 60)) ** 2)));
const curves = (...cs) => ({ hz: grid, smoothingOct: 1 / 6, contenders: cs });

test('series picks each contender at the seat or its filter alone, in label colours', () => {
  const flat = curve(() => 0);
  const c = curves(contender('A', room, flat), contender('B', room.map((v) => v + 1), flat.map((v) => v + 1)));
  const s = series(c, 'seat');
  assert.deepEqual(s.map((x) => [x.label, x.colour]), [['A', COLOURS[0]], ['B', COLOURS[1]]]);
  assert.equal(s[1].db[10], room[10] + 1);
  assert.equal(series(c, 'filter')[0].db[10], 0);
});

test('deltas are each contender minus A, in its own colour', () => {
  const c = curves(contender('A', room), contender('B', room.map((v) => v + 2)), contender('C', room.map((v) => v - 1)));
  const d = deltas(c, 'seat');
  assert.deepEqual(d.map((x) => x.label), ['B', 'C']);
  assert.equal(d[0].colour, COLOURS[1]);
  assert.ok(d[0].db.every((v) => Math.abs(v - 2) < 1e-9));
  assert.ok(d[1].db.every((v) => Math.abs(v + 1) < 1e-9));
});

test('any option can be the reference: the others are drawn against it, each in its own colour', () => {
  const c = curves(contender('A', room), contender('B', room.map((v) => v + 2)), contender('C', room.map((v) => v - 1)), contender('D', room));
  const d = deltas(c, 'seat', 1);
  assert.deepEqual(d.map((x) => [x.label, x.colour]), [['A', COLOURS[0]], ['C', COLOURS[2]], ['D', COLOURS[3]]]);
  assert.ok(d[0].db.every((v) => Math.abs(v + 2) < 1e-9));
  assert.ok(d[1].db.every((v) => Math.abs(v + 3) < 1e-9));
  const s = summary(c, 'seat', 1);
  assert.equal(s.length, 3);
  assert.match(s[0], /^A has 2\.0 dB less bass .* than B, at matched loudness\.$/);
  assert.match(s[1], /^C has 3\.0 dB less bass .* than B/);
});

test('band means split at 120 Hz and 3 kHz', () => {
  const m = bandMeans(grid, curve((f) => (f < 120 ? 4 : f < 3000 ? 1 : -2)));
  assert.equal(m.bass, 4);
  assert.equal(m.midrange, 1);
  assert.equal(m.treble, -2);
});

test('the summary says in words what B does against A at matched loudness', () => {
  const b = curve((f) => (f < 120 ? 4.2 : f < 3000 ? 0.1 : -0.3));
  const c = curves(contender('A', room), contender('B', room.map((v, i) => v + b[i])));
  assert.deepEqual(summary(c, 'seat'), ['B has 4.2 dB more bass (below 120 Hz), the same midrange and 0.3 dB less treble (above 3 kHz) than A, at matched loudness.']);
  const same = curves(contender('A', room), contender('B', room.map((v) => v + 0.1)));
  assert.deepEqual(summary(same, 'seat'), ['B and A are within 0.2 dB of each other in the bass, midrange and treble, at matched loudness.']);
  // Blind labels read the same way.
  const blind = curves(contender('1', room), contender('2', room.map((v, i) => v - b[i])));
  assert.match(summary(blind, 'seat')[0], /^2 has 4\.2 dB less bass \(below 120 Hz\), the same midrange and 0\.3 dB more treble \(above 3 kHz\) than 1/);
});

test('the delta range is symmetric about 0 and at least ±3 dB', () => {
  assert.deepEqual(deltaRange([{ db: [0.4, -0.2] }]), { lo: -3, hi: 3, step: 1 });
  assert.deepEqual(deltaRange([{ db: [5.2, -1] }]), { lo: -6, hi: 6, step: 2 });
  assert.deepEqual(deltaRange([{ db: [-11] }]), { lo: -12, hi: 12, step: 3 });
});

test('the SVG draws one path per series in its colour, the 0 dB line, and the log axis', () => {
  const s = series(curves(contender('A', room), contender('B', room.map((v) => v + 1))), 'seat');
  const { svg, range } = chartSVG(s, 340, 200);
  assert.equal((svg.match(/<path /g) || []).length, 2);
  assert.match(svg, new RegExp(`stroke="${COLOURS[1]}"`));
  assert.match(svg, /class="t-x"[^>]*>1k</);
  assert.ok(range.lo < 0 && range.hi > 3);
  const d = chartSVG(deltas(curves(contender('A', room), contender('B', room.map((v) => v + 1))), 'seat'), 340, 120, { delta: true });
  assert.match(d.svg, /class="g-zero"/);
  assert.deepEqual(d.range, { lo: -3, hi: 3, step: 1 });
  assert.match(d.svg, /\+3/); // a delta axis signs its positive values
});
