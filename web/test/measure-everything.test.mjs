// Tune 1 · Measure, Auto with an external mic (once "Measure everything"): Start runs the whole seat measurement in
// sequence (level, both speakers several times with a retake of any outlier, the room EQ off and on again, a saved
// group, target matching and a report) and puts the unit back. Against the mock gateway, with the gateway's own mic
// (POST /api/measure/auto). tune.test covers the wizard, the run view and the result around it.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

async function open({ setup = false, state = {}, ...opts } = {}) {
  mock = await startMock({ peq: [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }], ...state }, opts);
  mock.setup = setup;
  if (setup) mock.push({ source: 'setup' });
  ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + 'measure.html');
  await page.waitForSelector('body[data-ready]');
  // Auto, the external mic the page picks (the gateway computer's), then the target screen with Start.
  await pick('room', 'auto');
  await page.click('#wiz-next');
  await page.waitForSelector('#targets [data-target="harman2013"]');
}

async function repeats(n) {
  await page.evaluate(() => { document.querySelector('#auto-more').open = true; });
  await page.selectOption('#auto-repeats', String(n));
}

// Tune's two choices: what to correct (speaker or room), then Auto or Manual.
async function pick(job, mode) { await page.click(`#pick-${job}`); await page.click(`#pick-${mode}`); }
const writes = (key) => mock.writes.filter((w) => w.key === key);
const autos = () => writes('POST /api/measure/auto').map((w) => w.body);
const keys = () => mock.writes.map((w) => w.key);
const reported = () => page.waitForFunction(() => !document.querySelector('#auto-report').hidden, null, { timeout: 30000 });

test('one button: level, both speakers repeated, the EQ off and back on, a group and a report', async () => {
  await open();
  assert.equal(await page.isVisible('[data-screen="target"]'), true);
  assert.match(await page.textContent('#auto-mic'), /Umik-1/, 'the microphone it will use is named');
  await repeats(2);
  await page.click('#auto-run');
  await reported();
  const a = autos();
  // The level is found first with a short left sweep, quiet before loud; that probe is not kept.
  assert.equal(a[0].side, 'L');
  assert.equal(a[0].levelDb, -40);
  assert.equal(a[0].sweep.seconds, 2);
  const deleted = keys().filter((k) => k.startsWith('DELETE /api/measure/')).map((k) => k.split('/').pop());
  assert.equal(deleted.length, 1, `the level probe is deleted: ${keys()}`);
  // Then both sides, twice, at the level found, on the seat.
  const seat = a.slice(1, 5);
  assert.deepEqual(seat.map((b) => b.side), ['L', 'R', 'L', 'R']);
  assert.ok(seat.every((b) => b.levelDb === -40 && b.subject === 'seat' && b.sweep.seconds === 5), JSON.stringify(seat));
  // The EQ off for one pair, then back on.
  const off = keys().indexOf('POST /api/peq/off');
  const on = keys().indexOf('POST /api/peq/on');
  assert.ok(off > 0 && on > off, `EQ off then on: ${keys()}`);
  const eqOff = a.slice(5, 7);
  assert.deepEqual(eqOff.map((b) => b.side), ['L', 'R']);
  assert.ok(eqOff.every((b) => /EQ off/.test(b.name)), JSON.stringify(eqOff));
  // Every take carries the run's identity: one id, kind auto, the seat as position 1, takes counted per side.
  assert.equal(new Set(a.map((x) => x.run && x.run.id)).size, 1, JSON.stringify(a.map((x) => x.run)));
  assert.match(a[0].run.id, /^auto-\d{8}-\d{6}$/);
  assert.ok(a.every((x) => x.run.kind === 'auto' && x.run.pos === 1), JSON.stringify(a.map((x) => x.run)));
  const right = a.filter((x) => x.side === 'R' && !x.run.step).map((x) => x.run.take);
  assert.deepEqual(right, right.map((_, i) => i + 1), 'the right side\'s plain takes count from 1');
  assert.equal(a[0].run.step, 'level', 'the level probe is named by its step');
  assert.deepEqual(eqOff.map((x) => [x.run.step, x.run.take]), [['eq-off', 1], ['eq-off', 1]]);
  assert.deepEqual(seat.map((x) => x.run.take), [1, 1, 2, 2]);
  // The repeated takes are saved as one group for Room EQ and Validate.
  const [g] = mock.writes.filter((w) => w.key.startsWith('PUT /api/measure-groups/'));
  assert.equal(g.body.left.length, 2);
  assert.equal(g.body.right.length, 2);
  assert.ok(![...g.body.left, ...g.body.right].includes(deleted[0]), 'the probe is not in the group');
  const report = await page.textContent('#auto-report');
  assert.match(report, /−40 dB/);
  assert.match(report, /repeat/i);
  assert.match(report, /EQ/);
  const links = await page.$$eval('#auto-report a', (as) => as.map((x) => x.getAttribute('href')));
  assert.ok(links.some((h) => /^roomeq\.html\?group=/.test(h)) && links.some((h) => /^validate\.html\?group=/.test(h)), links.join(' '));
  assert.deepEqual(page.errors, []);
});

test('Stop ends the run and turns the EQ back on if the run had turned it off', async () => {
  await open();
  mock.autoMs = 400;
  await repeats(2);
  await page.click('#auto-run');
  for (let i = 0; i < 300 && !keys().includes('POST /api/peq/off'); i++) await page.waitForTimeout(20);
  assert.ok(keys().includes('POST /api/peq/off'), `the run reached the EQ check: ${keys()}`);
  assert.equal(mock.unit.peqOff, true);
  await page.click('#auto-stop');
  for (let i = 0; i < 300 && !keys().includes('POST /api/restore-point/restore'); i++) await page.waitForTimeout(20);
  assert.ok(keys().includes('POST /api/restore-point/restore'), `the gateway is asked to put back what the unit had: ${keys()}`);
  await page.waitForFunction(() => /Stopped/.test(document.querySelector('#run-status').textContent));
  assert.equal(mock.unit.peqOff, false, 'the EQ is back on');
  assert.deepEqual(mock.unit.peq, [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }]);
  await page.click('#run-again');
  assert.equal(await page.isDisabled('#auto-run'), false);
});

test('without EQ bands the EQ is not turned off; setup mode is turned off first', async () => {
  await open({ setup: true, state: { peq: [] } });
  await repeats(2);
  await page.click('#auto-run');
  await reported();
  assert.ok(writes('POST /api/setup').some((w) => w.body.on === false), 'setup mode is turned off without asking');
  assert.ok(!keys().includes('POST /api/peq/off'), 'no EQ change');
  assert.deepEqual(page.errors, []);
});

test('without a microphone Start says why', async () => {
  await open({ capture: { host: 'Studio Mac', devices: [], want: 'umik', problem: 'no input devices' } });
  // No mic on the gateway's computer: the DEQX's own is the default, so ask for an external one and pick none.
  await page.click('#wiz [data-go="mic"]');
  await page.click('#mic-ext');
  await page.click('#wiz-next');
  assert.equal(await page.isDisabled('#auto-run'), true);
  assert.match(await page.textContent('#auto-why'), /Pick the microphone/);
});

test('match a target: designed from the EQ-off pair, applied, re-measured, saved as a set, error reported', async () => {
  await open();
  mock.residualDb = 1; // the matched room reads 1 dB from the target: done in one round
  await page.click('#targets [data-target="harman2013"]');
  await repeats(2);
  await page.click('#auto-run');
  await page.waitForFunction(() => !document.querySelector('#auto-report').hidden, null, { timeout: 60000 });
  const previews = writes('POST /api/roomeq/preview').map((w) => w.body);
  assert.ok(previews.length >= 2, `designed, then checked: ${keys()}`);
  const first = previews.find((p) => p.left); // the design (the first preview checks the EQ you had, on the group)
  assert.deepEqual(first.target, { id: 'harman2013' });
  assert.equal(first.maxBoostDb, 3);
  assert.equal(first.highHz, 500);
  const offIds = autos().filter((b) => /EQ off/.test(b.name));
  assert.equal(offIds.length, 2, 'the design starts from the EQ-off pair');
  const puts = writes('PUT /api/peq');
  assert.ok(puts.length >= 1 && puts[0].body.bands.length > 0, `the design is applied: ${keys()}`);
  const verify = autos().filter((b) => /target \d [LR]$/.test(b.name));
  assert.ok(verify.length >= 2 && verify.length <= 6, `re-measured, at most 3 rounds: ${verify.map((b) => b.name)}`);
  const set = mock.writes.find((w) => w.key.startsWith('PUT /api/peq/sets/target'));
  assert.ok(set, `saved as a set: ${keys()}`);
  assert.deepEqual(set.body.target, { id: 'harman2013' }, 'the set records the target it was matched to, for Validate');
  assert.equal(set.body.run, autos()[0].run.id, 'and the run that made it');
  // The EQ that played was no saved set: saved as "before …" ahead of the first EQ write, bands only.
  const beforeAt = mock.writes.findIndex((w) => w.key.startsWith('PUT /api/peq/sets/before'));
  assert.ok(beforeAt >= 0 && beforeAt < keys().indexOf('POST /api/peq/off'), `saved first: ${keys()}`);
  assert.deepEqual(mock.writes[beforeAt].body, { bands: [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }] });
  assert.match(await page.textContent('#run-log'), /Your EQ was not a saved set: saved as "before /);
  const report = await page.textContent('#auto-report');
  assert.match(report, /Harman/);
  assert.match(report, /from the target/);
  assert.deepEqual(page.errors, []);
});

test('Stop while matching a target puts the previous EQ back', async () => {
  await open();
  await repeats(2);
  mock.autoMs = 300;
  await page.click('#auto-run');
  for (let i = 0; i < 1500 && !writes('PUT /api/peq').length; i++) await page.waitForTimeout(20);
  assert.ok(writes('PUT /api/peq').length, `the target EQ was applied: ${keys()}`);
  await page.click('#auto-stop');
  await page.waitForFunction(() => /Stopped/.test(document.querySelector('#run-status').textContent), null, { timeout: 30000 });
  assert.equal(writes('POST /api/restore-point/restore').length, 1, 'one request to the gateway');
  assert.deepEqual(mock.unit.peq, [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }], 'the EQ from before the run is back');
  assert.equal(mock.restorePoint, null);
});

test('a run\'s id and the stamps in its names are in the gateway\'s zone, not the browser\'s', async () => {
  // The gateway says its zone in the snapshot's updatedAt: here 13 hours east of UTC, the browser wherever it is.
  await open({ state: { updatedAt: '2026-11-14T23:00:00.5+13:00' } });
  mock.autoMs = 300;
  await repeats(2);
  const wall = () => new Date(Date.now() + 13 * 3600e3).toISOString(); // the gateway's wall clock, read as if UTC
  const from = wall();
  await page.click('#auto-run');
  for (let i = 0; i < 300 && !autos().length; i++) await page.waitForTimeout(20);
  const to = wall();
  const id = autos()[0].run.id;
  const idOf = (iso) => `auto-${iso.slice(0, 10).replace(/-/g, '')}-${iso.slice(11, 19).replace(/:/g, '')}`;
  assert.ok(id >= idOf(from) && id <= idOf(to), `${id} is between ${idOf(from)} and ${idOf(to)}`);
  assert.ok(autos()[0].name.startsWith(`auto ${from.slice(0, 10)} ${from.slice(11, 13)}:`) || autos()[0].name.startsWith(`auto ${to.slice(0, 10)} ${to.slice(11, 13)}:`), autos()[0].name);
  await page.click('#auto-stop');
  await page.waitForFunction(() => /Stopped/.test(document.querySelector('#run-status').textContent), null, { timeout: 30000 });
});

const compare = (mode) => fetch(mock.url + 'api/compare', {
  method: 'POST', headers: { 'content-type': 'application/json' },
  body: JSON.stringify({ mode, contenders: [{ profile: 'tweeter_protected_allpass', eq: 'room' }, { profile: 'tweeter_protected_allpass', eq: 'flat' }] }),
});

test('during a blind comparison Auto does not start: no probe, no sweep, and it says why', async () => {
  await open();
  await compare('blind');
  await page.waitForFunction(() => document.querySelector('#auto-run').disabled);
  assert.match(await page.textContent('#auto-why'), /A blind comparison is running: what plays stays hidden until it ends\./);
  await page.evaluate(() => { const b = document.querySelector('#auto-run'); b.disabled = false; b.click(); }); // even if pressed
  await page.waitForTimeout(300);
  assert.equal(autos().length, 0, `nothing measured: ${keys()}`);
  assert.equal(writes('PUT /api/peq').length + writes('POST /api/peq/off').length, 0);
});

test('during a labelled comparison Auto asks first: Cancel leaves it running, Start ends it and measures', async () => {
  await open();
  await compare('ab');
  await page.waitForFunction(() => !document.querySelector('#auto-run').disabled);
  await repeats(2);
  await page.click('#auto-run');
  await page.waitForSelector('dialog.dlg[open]');
  assert.match(await page.textContent('dialog.dlg'), /A comparison is running: starting ends it/);
  await page.click('dialog.dlg .dlg-actions .btn.quiet');
  await page.waitForTimeout(200);
  assert.equal(autos().length, 0, 'cancelled: nothing measured');
  assert.equal(mock.compares[0].active, true);
  await page.click('#auto-run');
  await page.click('dialog.dlg [data-confirm]');
  for (let i = 0; i < 300 && !autos().length; i++) await page.waitForTimeout(20);
  assert.ok(keys().indexOf('POST /api/compare/c1/end') >= 0 && keys().indexOf('POST /api/compare/c1/end') < keys().indexOf('POST /api/measure/auto'), `ended first: ${keys()}`);
  assert.equal(mock.compares[0].active, false);
  await page.click('#auto-stop');
  await page.waitForFunction(() => /Stopped/.test(document.querySelector('#run-status').textContent), null, { timeout: 30000 });
});

test('a target match no closer than the EQ you had puts yours back and saves no new set', async () => {
  await open();
  await repeats(2);
  await page.click('#auto-run');
  await page.waitForFunction(() => !document.querySelector('#auto-report').hidden, null, { timeout: 60000 });
  assert.ok(!mock.writes.some((w) => w.key.startsWith('PUT /api/peq/sets/target')), 'no new set saved');
  assert.equal(keys().at(-1), 'POST /api/restore-point/release', 'the run is over: the gateway forgets its point, and the undo step with it');
  assert.equal(mock.undoSnap, null, 'the strip\'s Undo cannot bring the rejected EQ back');
  assert.deepEqual(writes('PUT /api/peq').at(-1).body.bands, [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }]);
  assert.match(await page.textContent('#auto-report'), /yours is back/);
});

test('short of the goal, the next round designs again from the measurement with the EQ taken back out, and the best round is kept', async () => {
  await open();
  mock.residualDb = 2; // every round reads 2 dB from the target (short of 1.5): round 2 is tried, and is no better
  await repeats(2);
  await page.click('#auto-run');
  await page.waitForFunction(() => !document.querySelector('#auto-report').hidden, null, { timeout: 60000 });
  const applied = writes('PUT /api/peq').map((w) => w.body.bands);
  const redesign = writes('POST /api/roomeq/preview').map((w) => w.body).find((b) => b.bands);
  assert.ok(redesign, `a round-2 design: ${keys()}`);
  assert.deepEqual(redesign.bands, applied[0].map((b) => ({ ...b, dB: -b.dB })), 'round 1\'s EQ is taken out of the measurement by its model');
  assert.equal(autos().filter((b) => /target 2 [LR]$/.test(b.name)).length, 2, 'round 2 was measured');
  assert.deepEqual(applied.at(-1), applied[0], 'round 1 was the best, so it is what plays');
  assert.match(await page.textContent('#auto-report'), /best of round 1/);
});

test('a take with noise during its sweep (a car outside) is retaken, and the report says so', async () => {
  await open();
  mock.noisy = /L 2$/; // the second left take hears a car: its noise before the arrival is 24 dB above the others'
  await repeats(2);
  await page.click('#auto-run');
  await reported();
  const names = autos().map((b) => b.name);
  assert.ok(names.some((n) => /L 2 retake$/.test(n)), `the noisy take is retaken: ${names}`);
  const [g] = mock.writes.filter((w) => w.key.startsWith('PUT /api/measure-groups/'));
  assert.equal(g.body.left.length, 2);
  assert.match(await page.textContent('#auto-report'), /noise/i);
});
