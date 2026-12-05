// measlib.js: what each measurement measured, noisy takes, repeat takes, sessions, pickers, Retake and the Tune
// steps' status. Pure, so run in node against the mock gateway's fixtures.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  subjectOf, sideOf, isNoisy, takeNumbers, labelOf, pick, matches, sessionsOf, retakeParams, latestValidationGroup,
  latestDesignGroup, stepStatus, nextStep, playedText, purposeOf, subjectGuessed,
} from '../static/measlib.js';
import { analysisMeasurements, contextMeasurements } from './mockgateway.mjs';

const tz = { timeZone: 'UTC' };
const all = analysisMeasurements();
const byId = (id) => all.find((m) => m.id === id);

test('subject: said in the context, else read from the name, the output and the level', () => {
  assert.equal(subjectOf(byId('seatL')), 'seat');
  assert.equal(subjectOf(byId('spkL')), 'speaker');
  assert.equal(subjectOf(byId('nfLuw')), 'driver');
  assert.equal(subjectOf(byId('oldSeatR')), 'seat');
  assert.equal(subjectOf(byId('oldSpkL')), 'speaker');
  assert.equal(subjectOf({ id: 'x', name: 'L 3', channel: 2, levelDb: -56 }), 'driver', 'near-field level');
  assert.equal(subjectOf({ id: 'x', name: 'L 3', channel: 2, levelDb: -32 }), 'speaker');
  assert.equal(subjectOf({ id: 'x', name: 'whatever', channel: -1 }), 'seat');
  // What the page said wins over the name.
  assert.equal(subjectOf({ id: 'x', name: 'woofer seat test', channel: 2, context: { subject: 'speaker' } }), 'speaker');
});

test('side, purpose, noisy and how it was played', () => {
  assert.equal(sideOf(byId('seatL')), 'L');
  assert.equal(sideOf(byId('seatR')), 'R');
  assert.equal(sideOf(byId('spkR')), 'R');
  assert.equal(sideOf({ channel: 4 }), 'L');
  assert.equal(isNoisy(byId('nfLbad')), true);
  assert.equal(isNoisy(byId('nfLuw')), false);
  assert.equal(purposeOf({ context: { purpose: 'validation' } }), 'validation');
  assert.equal(purposeOf({}), 'design');
  assert.equal(playedText(byId('seatL')), 'Left side, flat filter');
  assert.equal(playedText(byId('spkR')), 'Bass / main right (4)');
  assert.equal(playedText(byId('oldSeatL')), 'Left side · imported file');
});

test('repeat takes are numbered by time, oldest first, only where a name repeats', () => {
  const takes = takeNumbers(all);
  assert.equal(takes.get('nfLbad'), 1);
  assert.equal(takes.get('nfLuw'), 2);
  assert.equal(takes.has('seatL'), false);
  assert.equal(labelOf(byId('nfLuw'), takes), 'L upper woofer near-field · take 2');
  assert.equal(labelOf(byId('seatL'), takes), 'seat left (micstand)');
});

test('pickers: by subject and side, newest first, noisy and archived hidden unless asked, a kept choice stays', () => {
  const ids = (xs) => xs.map((m) => m.id);
  assert.deepEqual(ids(pick(all, { subject: 'speaker', side: 'L' })), ['spkL', 'oldSpkL']);
  assert.deepEqual(ids(pick(all, { subject: 'seat', side: 'R' })), ['seatR', 'oldSeatR']);
  assert.deepEqual(ids(pick(all, { subject: 'driver', side: 'L' })), ['nfLlw', 'nfLuw', 'nfLt', 'nfLm']);
  assert.ok(ids(pick(all, { subject: 'driver', side: 'L', noisy: true })).includes('nfLbad'));
  const archived = all.map((m) => (m.id === 'spkL' ? { ...m, archived: true } : m));
  assert.deepEqual(ids(pick(archived, { subject: 'speaker', side: 'L' })), ['oldSpkL']);
  assert.deepEqual(ids(pick(archived, { subject: 'speaker', side: 'L', keep: 'spkL' })), ['spkL', 'oldSpkL']);
  assert.deepEqual(ids(pick(archived, { subject: 'speaker', side: 'L', archived: true })), ['spkL', 'oldSpkL']);
});

test('a whole-side sweep with nothing to say what it was is a guess: listed as seat, and as speaker when asked loosely', () => {
  const plain = { id: 'w', name: 'L', channel: -1, at: '2026-11-08T10:00:00Z', filter: 'flat' };
  assert.equal(subjectOf(plain), 'seat');
  assert.equal(subjectGuessed(plain), true);
  assert.equal(subjectGuessed(byId('seatL')), false, 'named seat');
  assert.equal(subjectGuessed({ ...plain, context: { subject: 'seat' } }), false, 'said');
  assert.deepEqual(pick([plain], { subject: 'speaker', side: 'L' }).map((m) => m.id), []);
  assert.deepEqual(pick([plain], { subject: 'speaker', side: 'L', loose: true }).map((m) => m.id), ['w']);
  assert.deepEqual(pick([byId('seatL')], { subject: 'speaker', side: 'L', loose: true }), [], 'a named seat sweep is no speaker');
});

test('search matches every word against name, output, subject, side and tag', () => {
  assert.equal(matches(byId('nfRw'), 'R woofer'), true);
  assert.equal(matches(byId('nfRw'), 'near-field right'), true);
  assert.equal(matches(byId('nfRw'), 'tweeter'), false);
  assert.equal(matches(byId('seatL'), ''), true);
  assert.equal(matches(byId('spkL'), 'main left'), true);
});

test('sessions: runs without a long pause, imports apart, titled by group, tag or the name in brackets', () => {
  const s = sessionsOf(all, { gapMin: 60 });
  assert.deepEqual(s.map((x) => [x.kind, x.items.length]), [['session', 10], ['import', 3]]);
  assert.match(s[0].title, /^micstand · 9 Nov$/);
  assert.match(s[1].title, /^Imported 8 Nov$/);
  assert.equal(s[0].items[0].id, 'seatR', 'newest first');
  const g = sessionsOf(all, { groups: [{ name: 'seat avg', left: ['seatL'], right: ['seatR'] }] });
  assert.match(g[0].title, /^seat avg · 9 Nov$/);
  const tagged = sessionsOf(contextMeasurements());
  assert.match(tagged[0].title, /^cmp-7 · 10 Nov$/);
});

test('Retake: same output, filter and name; a noisy take 6 dB louder within the ceiling; a recording by mic again', () => {
  const p = retakeParams(byId('nfLbad'), { maxSweepDb: -20 });
  assert.equal(p.get('retake'), 'nfLbad');
  assert.equal(p.get('subject'), 'driver');
  assert.equal(p.get('method'), 'unit');
  assert.equal(p.get('channel'), '2');
  assert.equal(p.get('level'), '-50');
  assert.equal(p.get('name'), 'L upper woofer near-field');
  const loud = retakeParams({ ...byId('nfLbad'), levelDb: -23 }, { maxSweepDb: -20 });
  assert.equal(loud.get('level'), '-20', 'capped at the sweep ceiling');
  const clean = retakeParams(byId('seatL'));
  assert.equal(clean.get('level'), '-32', 'a clean take keeps its level');
  assert.equal(clean.get('filter'), 'flat');
  const rec = retakeParams({ id: 'r1', name: 'seat L', channel: -1, origin: 'recording', context: { purpose: 'validation', tag: 'cmp-7', outputs: [] } });
  assert.equal(rec.get('method'), 'mic');
  assert.equal(rec.get('purpose'), 'validation');
  assert.equal(rec.get('tag'), 'cmp-7');
  assert.equal(rec.has('level'), false);
});

test('latest validation and design groups', () => {
  const ms = contextMeasurements();
  const groups = [
    { name: 'design', left: ['dL'], right: ['dR'], at: '2026-11-10T19:02:00Z' },
    { name: 'val A', left: ['vA-L'], right: ['vA-R'], at: '2026-11-10T21:03:00Z' },
    { name: 'val B', left: ['vB-L'], right: ['vB-R'], at: '2026-11-10T21:13:00Z' },
    { name: 'mixed', left: ['dL'], right: ['vB-R'], at: '2026-11-10T22:00:00Z' },
  ];
  assert.equal(latestValidationGroup(groups, ms).name, 'val B');
  assert.equal(latestDesignGroup(groups, ms).name, 'design');
  assert.equal(latestValidationGroup([], ms), null);
});

test('Tune steps: the speaker (the profile), the room (the EQ, or the seat positions in progress), the last validation', () => {
  const state = { profile: 'maple_v3_micstand', bypassed: false, profiles: [{ name: 'maple_v3_micstand', builtIn: false }] };
  const [s1, s2, s3] = stepStatus({ measurements: all, state, eq: { kind: 'set', bands: 9 } });
  assert.deepEqual(s1, { text: 'maple v3 micstand', done: true });
  assert.deepEqual(s2, { text: '9 bands', done: true });
  assert.deepEqual(s3, { text: 'not run', done: false });
  assert.equal(stepStatus({}).length, 3);
  // Seat positions in progress are the room being measured.
  assert.deepEqual(stepStatus({ measurements: all, state, eq: { kind: 'set', bands: 9 }, session: { name: 'seat', total: 5, done: 2 } })[1], { text: '2 of 5 positions', done: false });
  assert.deepEqual(stepStatus({ eq: { kind: 'set', bands: 9 }, session: { total: 5, done: 5 } })[1], { text: '9 bands', done: true });
  const later = stepStatus({ measurements: contextMeasurements(), state: { ...state, bypassed: true }, eq: { kind: 'off', bands: 0 } });
  assert.deepEqual(later[0], { text: 'maple v3 micstand, bypassed', done: false });
  assert.deepEqual(later[1], { text: 'EQ off', done: false });
  // The newest validation played "theirs" with the set "room": against a bypassed profile and the EQ off, out of date.
  assert.deepEqual(later[2], { text: 'out of date', done: false });
  assert.equal(stepStatus({ state: { blind: true } })[0].text, 'hidden');
});

test('Tune step 3 is done only for a current, passing validation', () => {
  const ms = contextMeasurements(); // the newest validation: vB-L/vB-R, "theirs" with the set "room"
  const ROOM = [{ Fc: 120, dB: -3, Q: 2 }]; // the set's bands, as the validation recorded them
  const state = { profile: 'theirs', bypassed: false, profiles: [{ name: 'theirs' }], peq: ROOM };
  const room = { kind: 'set', name: 'room', bands: 1 };
  // What a result is of is told by the bands it recorded, the set's name being only a label. The set edited under
  // the same name: out of date. The same bands under another name, or matching no saved set: current.
  const ok = { ids: ['vB-L', 'vB-R'], pass: true };
  const edited = { ...state, peq: [{ Fc: 120, dB: -5, Q: 2 }] };
  assert.deepEqual(stepStatus({ measurements: ms, state: edited, eq: room, verdict: ok })[2], { text: 'out of date', done: false });
  assert.equal(stepStatus({ measurements: ms, state, eq: { kind: 'set', name: 'room renamed', bands: 1 }, verdict: ok })[2].done, true);
  assert.equal(stepStatus({ measurements: ms, state, eq: { kind: 'custom', bands: 1 }, verdict: ok })[2].done, true);
  const at = (x) => x[2];
  // Current, no verdict read yet: when, not done.
  assert.match(at(stepStatus({ measurements: ms, state, eq: room, verdict: null })).text, /^last 10 Nov, \d\d:12$/);
  assert.equal(at(stepStatus({ measurements: ms, state, eq: room, verdict: null })).done, false);
  // Current and passing: done.
  const passed = stepStatus({ measurements: ms, state, eq: room, verdict: { ids: ['vB-L', 'vB-R'], pass: true } });
  assert.match(at(passed).text, /^passed 10 Nov, \d\d:12$/);
  assert.equal(at(passed).done, true);
  // Current but failing: "not yet", not done.
  const failed = stepStatus({ measurements: ms, state, eq: room, verdict: { ids: ['vB-L', 'vB-R'], pass: false } });
  assert.match(at(failed).text, /^not yet · 10 Nov, \d\d:12$/);
  assert.equal(at(failed).done, false);
  // A verdict for an older run says nothing about the newest.
  assert.equal(at(stepStatus({ measurements: ms, state, eq: room, verdict: { ids: ['vA-L'], pass: true } })).done, false);
  // Passing, but another profile or EQ set plays now: out of date, never green.
  for (const [st, eq] of [[{ ...state, profile: 'maple_v3' }, room], [{ ...state, peq: [] }, { kind: 'set', name: 'flat', bands: 0 }], [state, { kind: 'off', bands: 0 }], [{ ...state, bypassed: true }, room]]) {
    assert.deepEqual(at(stepStatus({ measurements: ms, state: st, eq, verdict: { ids: ['vB-L'], pass: true } })), { text: 'out of date', done: false });
  }
  // Custom bands: current only while the same bands play.
  const custom = ms.map((m) => (m.id.startsWith('vB') ? { ...m, context: { ...m.context, eqSet: 'custom', bands: [{ Fc: 50, dB: -3, Q: 4 }] } } : m));
  const v = { ids: ['vB-R'], pass: true };
  assert.equal(at(stepStatus({ measurements: custom, state: { ...state, peq: [{ Fc: 50, dB: -3, Q: 4 }] }, eq: { kind: 'custom', bands: 1 }, verdict: v })).done, true);
  assert.equal(at(stepStatus({ measurements: custom, state: { ...state, peq: [{ Fc: 60, dB: -3, Q: 4 }] }, eq: { kind: 'custom', bands: 1 }, verdict: v })).done, false);
  assert.deepEqual(at(stepStatus({ measurements: [], state, eq: room })), { text: 'not run', done: false });
});

test('Next action from each step', () => {
  assert.deepEqual(nextStep(1), { label: 'Next: Room', href: 'measure.html?job=room' });
  assert.deepEqual(nextStep(2), { label: 'Next: Validate', href: 'validate.html' });
  assert.deepEqual(nextStep(3), { label: 'Listen: compare before / after', href: 'compare.html' });
});

void tz;
