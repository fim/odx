// The EQ designer's maths (web/static/eqmath.js) against reference values computed by the Go code
// (internal/analysis/eqref_test.go writes fixtures/eq-reference.json) and the export round trip that internal/rew
// reads back (fixtures/eq-export.*).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { peakingDB, eqCurve, bandsFor, target, validateBands, exportText, maxBoost, logGrid } from '../static/eqmath.js';

const dir = path.join(path.dirname(fileURLToPath(import.meta.url)), 'fixtures');
const ref = JSON.parse(fs.readFileSync(path.join(dir, 'eq-reference.json'), 'utf8'));
const LIMITS = { fcMinHz: 10, fcMaxHz: 24000, gainMinDb: -24, gainMaxDb: 24, qMin: 0.1, qMax: 30, channels: ['', 'L', 'R'] };

test('the RBJ peaking magnitude matches internal/analysis to 1e-9 dB', () => {
  assert.ok(ref.peaking.length >= 5);
  for (const c of ref.peaking) {
    c.freqs.forEach((f, i) => {
      const got = peakingDB(c.fs, c.fc, c.gainDb, c.q, f);
      assert.ok(Math.abs(got - c.db[i]) < 1e-9, `${c.fc} Hz ${c.gainDb} dB Q${c.q} at ${f} Hz: ${got} vs Go ${c.db[i]}`);
    });
  }
});

test('the target matches roomeq.Target to 1e-9 dB', () => {
  for (const c of ref.target) {
    c.freqs.forEach((f, i) => {
      const got = target(c.params, f);
      assert.ok(Math.abs(got - c.db[i]) < 1e-9, `${JSON.stringify(c.params)} at ${f} Hz: ${got} vs Go ${c.db[i]}`);
    });
  }
});

test('the EQ curve sums the enabled bands acting on a side, skipping those at or above half the rate', () => {
  const bands = [
    { Fc: 39, dB: -8, Q: 4.3, channel: 'L', on: true },
    { Fc: 120, dB: -3, Q: 2, channel: '', on: true },
    { Fc: 1000, dB: 6, Q: 1, channel: '', on: false },
    { Fc: 64, dB: -8, Q: 3, channel: 'R', on: true },
    { Fc: 24000, dB: 6, Q: 1, channel: '', on: true },
  ];
  assert.deepEqual(bandsFor(bands, 'L').map((b) => b.Fc), [39, 120, 24000]);
  assert.deepEqual(bandsFor(bands, 'R').map((b) => b.Fc), [120, 64, 24000]);
  const [l, r] = [eqCurve(bands, 'L', 48000, [39, 1000]), eqCurve(bands, 'R', 48000, [64])];
  assert.ok(Math.abs(l[0] - (peakingDB(48000, 39, -8, 4.3, 39) + peakingDB(48000, 120, -3, 2, 39))) < 1e-12);
  assert.ok(Math.abs(l[1] - (peakingDB(48000, 39, -8, 4.3, 1000) + peakingDB(48000, 120, -3, 2, 1000))) < 1e-12, 'the disabled band adds nothing');
  assert.ok(Math.abs(r[0] - (peakingDB(48000, 120, -3, 2, 64) + peakingDB(48000, 64, -8, 3, 64))) < 1e-12);
  const m = maxBoost([{ Fc: 3150, dB: 1.5, Q: 0.707, channel: '', on: true }], 'L', 48000);
  assert.ok(Math.abs(m.db - 1.5) < 1e-9 && m.hz === 3150, JSON.stringify(m));
  assert.equal(maxBoost([{ Fc: 100, dB: -3, Q: 1, channel: '', on: true }], 'L', 48000).db, 0, 'cuts only: no boost');
  const g = logGrid(20, 20000, 4);
  assert.deepEqual(g.map((x) => Math.round(x)), [20, 200, 2000, 20000]);
});

test('band checks mirror unit.ValidateBands, edges included', () => {
  const ok = { Fc: 1000, dB: 0, Q: 1, channel: '', on: true };
  const edges = [
    { ...ok, Fc: 10 }, { ...ok, Fc: 24000 }, { ...ok, dB: -24 }, { ...ok, dB: 24 }, { ...ok, Q: 0.1 }, { ...ok, Q: 30 },
    { ...ok, channel: 'L' }, { ...ok, channel: 'R' },
  ];
  assert.deepEqual(validateBands(edges, LIMITS), []);
  const bad = [
    { ...ok, Fc: 9.9 }, { ...ok, Fc: 24000.1 }, { ...ok, dB: -24.1 }, { ...ok, dB: 24.1 }, { ...ok, Q: 0.09 }, { ...ok, Q: 30.01 },
    { ...ok, channel: 'C' }, { ...ok, Fc: NaN },
  ];
  const issues = validateBands(bad, LIMITS);
  assert.deepEqual(issues.map((x) => x.index), [0, 1, 2, 3, 4, 5, 6, 7]);
  assert.deepEqual(issues.map((x) => x.field), ['Fc', 'Fc', 'dB', 'dB', 'Q', 'Q', 'channel', 'Fc']);
  assert.match(issues[0].message, /Band 1: 9\.9 Hz is outside 10–24000 Hz/);
  assert.match(issues[5].message, /Band 6: Q 30\.01 is outside 0\.1–30/);
});

test('the export is Equalizer APO text that internal/rew reads back (fixtures/eq-export.*)', () => {
  const fx = JSON.parse(fs.readFileSync(path.join(dir, 'eq-export.json'), 'utf8'));
  const want = fs.readFileSync(path.join(dir, 'eq-export.txt'), 'utf8');
  assert.equal(exportText(fx.bands, { title: fx.title, fs: fx.fs }), want);
  // Cuts only: no preamp line; no channel lines when every band acts on both.
  const plain = exportText([{ Fc: 50, dB: -4, Q: 3, channel: '', on: true }], { title: '', fs: 48000 });
  assert.doesNotMatch(plain, /Preamp|Channel/);
  assert.match(plain, /^Filter 1: ON PK Fc 50 Hz Gain -4\.0 dB Q 3\.000$/m);
});
