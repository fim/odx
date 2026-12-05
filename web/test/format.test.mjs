// The shared formatting helpers (web/static/format.js): one display name per profile, en-GB 24-hour dates, dB with a
// real minus sign, EQ set recognition and the band diff shown before a write.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  setLabel, setDetails, targetShort, displayName, fmtWhen, fmtDb, fmtHz, sameBands, eqStatus, sourceName, bandDiff, SOURCES,
} from '../static/format.js';

test('one display name per profile', () => {
  assert.equal(displayName('maple_v3_micstand'), 'maple v3 micstand');
  assert.equal(displayName('listening room'), 'listening room');
  assert.equal(displayName('  a__b  '), 'a b');
  assert.equal(displayName(''), '');
  assert.equal(displayName(undefined), '');
});

test('dates are en-GB, 24-hour, with the year only when it is not this one', () => {
  const opts = { timeZone: 'UTC', now: new Date('2026-11-10T12:00:00Z') };
  assert.equal(fmtWhen('2026-11-09T22:53:54Z', opts), '9 Nov, 22:53');
  assert.equal(fmtWhen('2026-11-09T09:05:00Z', opts), '9 Nov, 09:05');
  assert.equal(fmtWhen('2025-12-31T23:59:00Z', opts), '31 Dec 2025, 23:59');
  assert.equal(fmtWhen('2026-11-09T22:53:54Z', { ...opts, seconds: true }), '9 Nov, 22:53:54');
  assert.equal(fmtWhen('not a date', opts), '');
});

test('decibels carry a real minus sign and −∞ below the unit floor', () => {
  assert.equal(fmtDb(-32.5), '−32.5');
  assert.equal(fmtDb(0), '0.0');
  assert.equal(fmtDb(-0.02), '0.0');
  assert.equal(fmtDb(3, { sign: true }), '+3.0');
  assert.equal(fmtDb(-127.5), '−∞');
  assert.equal(fmtHz(39), '39 Hz');
  assert.equal(fmtHz(1250), '1.25 kHz');
});

test('band lists compare regardless of order, to the precision the unit keeps', () => {
  const a = [{ Fc: 120, dB: -3, Q: 2 }, { Fc: 39, dB: -8, Q: 4.3, channel: 'L' }];
  const b = [{ Fc: 39.0001, dB: -8, Q: 4.3, channel: 'L' }, { Fc: 120, dB: -3, Q: 2 }];
  assert.ok(sameBands(a, b));
  assert.ok(!sameBands(a, [a[0]]));
  assert.ok(!sameBands(a, [{ ...a[0], channel: 'R' }, a[1]]));
});

test('the EQ status names the set on the unit, custom bands, off, or hidden', () => {
  const sets = [{ name: 'room', bands: [{ Fc: 120, dB: -3, Q: 2 }] }, { name: 'flat', bands: [] }];
  assert.deepEqual(eqStatus({ peq: [{ Fc: 120, dB: -3, Q: 2 }] }, sets), { kind: 'set', name: 'room', bands: 1, text: 'room', details: 'room' });
  assert.equal(eqStatus({ peq: [{ Fc: 90, dB: -3, Q: 2 }] }, sets).kind, 'custom');
  assert.equal(eqStatus({ peq: [{ Fc: 90, dB: -3, Q: 2 }] }, sets).text, 'Custom, 1 band');
  assert.equal(eqStatus({ peq: [], peqOff: true }, sets).text, 'Off');
  assert.equal(eqStatus({ peq: [] }, sets).text, 'flat'); // an empty set matches no bands
  assert.equal(eqStatus({ peq: [] }, []).text, 'No bands');
  assert.equal(eqStatus({ blind: true, peq: [] }, sets).kind, 'hidden');
});

test('input names come from the gateway when it has them, else the defaults', () => {
  assert.equal(sourceName({}, 'optical1'), 'Optical 1');
  assert.equal(sourceName({ sourceLabels: { optical1: { label: 'TV', origin: 'local' } } }, 'optical1'), 'TV');
  assert.equal(sourceName({ sourceLabels: { optical1: { label: '' } } }, 'optical1'), 'Optical 1');
  assert.equal(sourceName(null, 'setup'), 'Setup mode');
  assert.equal(SOURCES.length, 9);
});

test('the band diff says what a write will change', () => {
  const from = [{ Fc: 120, dB: -3, Q: 2 }, { Fc: 39, dB: -8, Q: 4.3, channel: 'L' }];
  const to = [{ Fc: 39, dB: -6, Q: 4.3, channel: 'L' }, { Fc: 250, dB: -2, Q: 3, channel: 'R' }];
  const d = bandDiff(from, to);
  assert.deepEqual(d.map((x) => x.kind), ['changed', 'removed', 'added']);
  assert.match(d[0].text, /Left 39 Hz: −8\.0 → −6\.0 dB/);
  assert.match(d[1].text, /Both 120 Hz −3\.0 dB/);
  assert.match(d[2].text, /Right 250 Hz −2\.0 dB/);
  assert.deepEqual(bandDiff(from, from), []);
});

test('EQ sets are named by what plus when, the stored name kept for details', () => {
  const now = new Date('2026-11-12T10:00:00Z');
  const tz = 'Europe/London';
  const harman = { name: 'target Harman 2026-11-11 18:21', target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)', inferred: true } };
  assert.equal(setLabel(harman, { now, timeZone: tz }), 'Harman · 11 Nov 18:21');
  assert.equal(setLabel({ name: 'target B&K 1974 2026-11-11 18:35', target: { id: 'bk1974', name: 'B&K 1974' } }, { now, timeZone: tz }), 'B&K · 11 Nov 18:35');
  // A stored creation time wins over the name's stamp.
  assert.equal(setLabel({ name: 'x', created: '2026-11-12T08:05:00Z', target: { id: 'dolby-music' } }, { now, timeZone: tz }), 'Dolby · 12 Nov 08:05');
  // No target: the name, less its stamp, plus when.
  assert.equal(setLabel({ name: 'auto 2026-11-10 21:04' }, { now, timeZone: tz }), 'auto · 10 Nov 21:04');
  // Neither: the name as written, tidied.
  assert.equal(setLabel({ name: 'micstand + mid dip' }, { now, timeZone: tz }), 'micstand + mid dip');
  assert.equal(setLabel({ name: 'hand_made' }, { now, timeZone: tz }), 'hand made');
  // Another year shows it.
  assert.equal(setLabel({ name: 'target Flat 2025-12-01 09:00', target: { id: 'flat' } }, { now, timeZone: tz }), 'Flat · 1 Dec 2025 09:00');
  assert.equal(targetShort({ id: 'default' }), 'Default');
  assert.equal(targetShort({ id: 'custom-1', name: 'My curve' }), 'My curve');
  assert.equal(setDetails(harman), 'target Harman 2026-11-11 18:21 · target read from the name');
  assert.equal(setDetails({ name: 'micstand + mid dip' }), 'micstand + mid dip');
});

// ---- runs and measurements by what plus when (workstream A) ------------------------------------------------------
import { runLabel, runSummary, runDetails, measurementLabel, measurementDetails } from '../static/format.js';

const fmtOpts = { now: new Date('2026-11-12T10:00:00Z'), timeZone: 'Europe/London' };
const autoRun = {
  id: 'auto-20261111-182810', kind: 'auto', at: '2026-11-11T18:28:10Z', end: '2026-11-11T18:34:40Z', count: 14, positions: 1,
  inferred: true, inferredFrom: 'name', tags: ['b6fda34d'], groups: ['auto 2026-11-11 18:28'],
  set: { name: 'target Harman 2026-11-11 18:35', target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)', inferred: true }, inferred: true },
  score: { pct: 92 },
  sweeps: [
    { id: 'a1', side: 'L', pos: 1, take: 1, step: '', subject: 'seat' },
    { id: 'a9', side: 'R', pos: 1, take: 1, step: 'eq-off', subject: 'seat' },
    { id: 'a12', side: 'L', pos: 1, take: 1, step: 'target-2', subject: 'seat' },
  ],
};

test('runs read as what plus when, with what they made and scored', () => {
  assert.equal(runLabel(autoRun, fmtOpts), 'Auto run · 11 Nov 18:28');
  assert.equal(runLabel({ kind: 'loop', at: '2026-11-11T19:00:00Z' }, fmtOpts), 'Seat loop · 11 Nov 19:00');
  assert.equal(runLabel({ kind: 'validate', at: '2025-10-01T09:00:00Z' }, fmtOpts), 'Validation · 1 Oct 2025 10:00');
  assert.equal(runSummary(autoRun, fmtOpts), '14 sweeps · 1 position · made Harman · 11 Nov 18:35 · scored 92%');
  assert.equal(runSummary({ kind: 'speaker', count: 2, positions: 0 }, fmtOpts), '2 sweeps');
  // The machine's names go in the details line.
  assert.equal(runDetails(autoRun), 'auto-20261111-182810 · tag b6fda34d · group auto 2026-11-11 18:28 · grouped by the names');
  assert.equal(runDetails({ id: 'validate-20261111-214000', tags: ['validate 2026-11-11 21:40'], groups: ['validate 2026-11-11 21:40'], inferred: false }), 'validate-20261111-214000 · tag validate 2026-11-11 21:40');
});

test('measurements read as what, where, which side and take, plus when; the stored name in the details', () => {
  const at = '2026-11-11T18:29:00Z';
  const m = (id, extra = {}) => ({ id, name: `auto 2026-11-11 18:28 ${id}`, channel: -1, at, context: { subject: 'seat', tag: 'b6fda34d' }, ...extra });
  assert.equal(measurementLabel(m('a1'), autoRun, fmtOpts), 'Seat · pos 1 · L · take 1 · 11 Nov 18:29');
  assert.equal(measurementLabel(m('a9', { channel: -2 }), autoRun, fmtOpts), 'Seat · pos 1 · R · EQ off · 11 Nov 18:29');
  assert.equal(measurementLabel(m('a12'), autoRun, fmtOpts), 'Seat · pos 1 · L · target round 2 · 11 Nov 18:29');
  // The run stored with the measurement, when no run is given.
  assert.equal(measurementLabel({ id: 'v', channel: -2, at, context: { subject: 'seat', run: { id: 'validate-20261111-182900', kind: 'validate', pos: 2, take: 1 } } }, null, fmtOpts), 'Seat · pos 2 · R · take 1 · 11 Nov 18:29');
  // No run: what it measured, its side and when.
  assert.equal(measurementLabel({ id: 's', name: 'speaker left 1 m', channel: 2, at: '2026-11-11T15:00:00Z', context: { subject: 'speaker' } }, null, fmtOpts), 'Speaker 1 m · L · 11 Nov 15:00');
  assert.equal(measurementLabel({ id: 'n', name: 'L woofer nf', channel: 2, at: '2026-11-11T15:00:00Z' }, null, { ...fmtOpts, subject: 'driver' }), 'Near-field · L · 11 Nov 15:00');
  // A seat loop take stored as a speaker sweep reads as the seat when its run says so.
  const loop = { sweeps: [{ id: 'l5', side: 'R', pos: 1, take: 5, step: '', subject: 'seat' }] };
  assert.equal(measurementLabel({ id: 'l5', channel: -2, at, context: { subject: 'speaker' } }, loop, fmtOpts), 'Seat · pos 1 · R · take 5 · 11 Nov 18:29');
  assert.equal(measurementDetails(m('a1')), 'auto 2026-11-11 18:28 a1 · a1 · tag b6fda34d');
  assert.equal(measurementDetails({ id: 'x', name: '' }), 'x');
});

test('the streamer: source names, format line, clock and delay', async () => {
  const { streamSource, fmtRate, fmtFormat, fmtClock, fmtDelay } = await import('../static/format.js');
  assert.deepEqual(['squeezebox', 'upnp', 'airplay', 'spotify', 'tidal', undefined].map(streamSource), ['Roon / Squeezebox', 'UPnP', 'AirPlay', 'Spotify', 'tidal', '']);
  assert.deepEqual([44100, 48000, 88200, 176400, 192000].map(fmtRate), ['44.1 kHz', '48 kHz', '88.2 kHz', '176.4 kHz', '192 kHz']);
  assert.equal(fmtFormat({ rate: 44100, channels: 2, bits: 16 }), '44.1 kHz · 16 bit');
  assert.equal(fmtFormat({ rate: 96000, channels: 2, bits: 24 }, 'flac'), 'FLAC 96 kHz · 24 bit');
  assert.equal(fmtFormat(null), '');
  assert.deepEqual([0, 61000, 599999, 3723000, -5].map(fmtClock), ['0:00', '1:01', '9:59', '1:02:03', '0:00']);
  assert.deepEqual([0, 400, 3200, 2600].map(fmtDelay), ['', 'under a second behind', 'about 3 s behind', 'about 3 s behind']);
});
