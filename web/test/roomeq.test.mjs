// Tune 3 · Room EQ (roomeq.html): headless Chrome against the mock gateway. Ports the EQ designer's tests (eq.html),
// the setup page's Room EQ panel and the averaging session's group proposal, onto the one Room EQ page.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { chromium } from 'playwright-core';
import { startMock, analysisMeasurements, sampleMeasurement } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

async function open({ width = 1280, height = 900, query = '', touch = false, state = {}, opts = {}, drawn = 'L' } = {}) {
  mock = await startMock(state, { measurements: analysisMeasurements(), ...opts });
  ctx = await browser.newContext({ viewport: { width, height }, timezoneId: 'Europe/London', hasTouch: touch, isMobile: touch, acceptDownloads: true });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e));
  await page.goto(mock.url + 'roomeq.html' + query);
  await page.waitForSelector('body[data-ready]');
  if (drawn) await page.waitForFunction((d) => document.querySelector('#screen').dataset.drawn === d, drawn);
}

const handles = () => page.evaluate(() => JSON.parse(document.querySelector('#screen').dataset.handles || '[]'));
const probe = () => page.evaluate(() => JSON.parse(document.querySelector('#screen').dataset.probe || '{}'));
const rows = () => page.locator('#bands tr');
const field = (row, name) => rows().nth(row).locator(`[data-field="${name}"]`);
const writes = (key) => mock.writes.filter((w) => w.key === key);
const toastSays = (re) => page.locator('.toast', { hasText: re }).waitFor();
const dialog = () => page.locator('dialog.dlg[open]');
async function until(cond, what) {
  for (let i = 0; i < 200 && !cond(); i++) await page.waitForTimeout(20);
  assert.ok(cond(), `timed out waiting for ${what}: ${JSON.stringify(mock.writes.map((w) => w.key))}`);
}

test('opens on the newest seat sweeps with the unit’s bands, the target and the predicted curve', async () => {
  await open();
  assert.equal(await page.locator('#meas-mode [data-mode="single"]').getAttribute('aria-pressed'), 'true');
  assert.match(await page.locator('#meas-L option:checked').innerText(), /seat left \(micstand\)/);
  assert.match(await page.locator('#meas-R option:checked').innerText(), /seat right \(micstand\)/);
  // Only seat sweeps of the side are offered.
  const opts = await page.locator('#meas-L option').allInnerTexts();
  assert.ok(opts.every((o) => o === 'None' || /seat/.test(o)), opts.join('|'));
  assert.ok(!opts.some((o) => /seat right/.test(o)));
  assert.ok(mock.gets.some((g) => /\/api\/measure\/seatL\/response\?gate=max&smooth=0\.1666/.test(g)), JSON.stringify(mock.gets));
  assert.equal(await page.locator('[data-smooth="6"]').getAttribute('aria-pressed'), 'true');
  assert.equal(await rows().count(), 1);
  assert.equal(await field(0, 'Fc').inputValue(), '120');
  assert.equal(await field(0, 'dB').inputValue(), '-3');
  // The unit's bands are the saved set "room": the page says it edits a copy of it.
  assert.match(await page.locator('#page-sub').innerText(), /Editing a copy of room\. Nothing reaches the unit until you send it\./);
  assert.equal(await page.inputValue('#source'), 'unit');
  const p = await probe();
  assert.ok(Math.abs(p.L.predicted[1] - (p.L.measured[1] - 3)) < 0.05, JSON.stringify(p));
  assert.ok(Math.abs(p.L.target[0] - 4) < 1e-9, 'room gain below the corner');
  assert.equal(await page.locator('#next').getAttribute('href'), 'validate.html');
  assert.deepEqual(page.errors, []);
});

test('dragging a band’s handle moves it, changes the prediction and the bar says what changed', async () => {
  await open();
  const [h] = await handles();
  const box = await page.locator('#screen').boundingBox();
  const before = await probe();
  assert.equal(await page.locator('#dirty').innerText(), '');
  await page.mouse.move(box.x + h.x, box.y + h.y);
  await page.mouse.down();
  await page.mouse.move(box.x + h.x - 60, box.y + h.y + 40, { steps: 6 });
  await page.mouse.up();
  const fc = Number(await field(0, 'Fc').inputValue());
  const db = Number(await field(0, 'dB').inputValue());
  assert.ok(fc < 110 && fc > 40, `Fc ${fc}`);
  assert.ok(db < -4, `gain ${db}`);
  const after = await probe();
  assert.ok(Math.abs(after.L.predicted[0] - before.L.predicted[0]) > 0.5, 'the prediction at 40 Hz moved');
  assert.ok(after.L.eq[1] > before.L.eq[1], 'less cut left at 120 Hz');
  assert.match(await page.locator('#dirty').innerText(), /^2 changes · /, 'the band moved: one removed, one added');
  // The wheel over the handle changes Q.
  const [h2] = await handles();
  const q0 = Number(await field(0, 'Q').inputValue());
  await page.mouse.move(box.x + h2.x, box.y + h2.y);
  await page.mouse.wheel(0, -100);
  await page.waitForFunction((q) => Number(document.querySelector('#bands tr [data-field="Q"]').value) > q, q0);
  // Keys move the selected band; [ and ] change Q.
  await page.focus('#screen');
  const f0 = Number(await field(0, 'Fc').inputValue());
  await page.keyboard.press('ArrowRight');
  assert.ok(Number(await field(0, 'Fc').inputValue()) > f0);
  const q1 = Number(await field(0, 'Q').inputValue());
  await page.keyboard.press('[');
  assert.ok(Number(await field(0, 'Q').inputValue()) < q1);
});

test('the change summary names a gain edit in the board’s words', async () => {
  await open();
  await field(0, 'dB').fill('-2');
  await field(0, 'dB').dispatchEvent('input');
  assert.equal(await page.locator('#dirty').innerText(), '1 change · Both 120 Hz: −3.0 → −2.0 dB');
  await field(0, 'dB').fill('-3');
  await field(0, 'dB').dispatchEvent('input');
  assert.equal(await page.locator('#dirty').innerText(), '', 'back where it started: nothing changed');
});

test('the table edits, adds, disables and deletes bands; limits and headroom are checked and block sending', async () => {
  await open();
  await field(0, 'Q').fill('40');
  await field(0, 'Q').dispatchEvent('input');
  assert.equal(await field(0, 'Q').getAttribute('aria-invalid'), 'true');
  assert.match(await page.locator('#warnings').innerText(), /Band 1: Q 40 is outside 0\.1–30/);
  assert.ok(await page.locator('#send').isDisabled());
  assert.match(await page.locator('#bar-why').innerText(), /Fix band 1 first/, 'the reason is said beside the action');
  await field(0, 'Q').fill('2');
  await field(0, 'Q').dispatchEvent('input');
  assert.ok(!(await page.locator('#send').isDisabled()));
  assert.equal(await page.locator('#bar-why').isVisible(), false);
  await page.click('#add');
  assert.equal(await rows().count(), 2);
  await field(1, 'Fc').fill('2000');
  await field(1, 'dB').fill('3');
  await field(1, 'dB').dispatchEvent('input');
  assert.equal(await field(1, 'channel').inputValue(), 'L', 'a new band goes on the side shown');
  assert.match(await page.locator('#warnings').innerText(), /Left boosts up to \+3\.0 dB at 2(\.\d+)? kHz/);
  assert.match(await page.locator('#totals').innerText(), /Left[\s\S]*\+3\.0 dB/);
  await rows().nth(1).locator('[data-field="on"]').uncheck();
  assert.doesNotMatch(await page.locator('#warnings').innerText(), /boosts/);
  await rows().nth(1).locator('.del').click();
  assert.equal(await rows().count(), 1);
  // A right-only band is hidden in the left view and shown in the right one.
  await page.click('#add');
  await field(1, 'channel').selectOption('R');
  assert.equal((await handles()).length, 1);
  await page.click('[data-side="R"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.drawn === 'R');
  assert.equal((await handles()).length, 2);
  await page.click('[data-side="B"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.drawn === 'LR');
  // Double-clicking the graph adds a band there.
  const box = await page.locator('#screen').boundingBox();
  await page.mouse.dblclick(box.x + box.width * 0.3, box.y + box.height * 0.6);
  assert.equal(await rows().count(), 3);
  assert.deepEqual(page.errors, []);
});

test('save as set writes the enabled bands, asking before it replaces a set', async () => {
  await open();
  await page.click('#add');
  await field(1, 'Fc').fill('60');
  await field(1, 'Fc').dispatchEvent('input');
  await page.click('#add');
  await rows().nth(2).locator('[data-field="on"]').uncheck();
  await page.fill('#set-name', 'room v2');
  await page.click('#save');
  await toastSays(/Saved set “room v2”/);
  const [w] = writes('PUT /api/peq/sets/room%20v2');
  // The set records the target it was designed to, for Validate: here the default with its parameters.
  assert.deepEqual(w.body, { bands: [{ Fc: 120, dB: -3, Q: 2 }, { Fc: 60, dB: 0, Q: 1, channel: 'L' }], target: { id: 'default', roomGainDb: 4, kneeHz: 60, highHz: 300 } });
  assert.equal(await page.locator('#dirty').innerText(), '', 'saved: nothing unsaved');
  // "room" exists: saving under it asks first, showing what changes; cancelling writes nothing.
  await page.fill('#set-name', 'room');
  await page.click('#save');
  await dialog().waitFor();
  assert.match(await dialog().innerText(), /Replace the saved set “room”\?[\s\S]*60 Hz/);
  await dialog().locator('button', { hasText: 'Cancel' }).click();
  assert.equal(writes('PUT /api/peq/sets/room').length, 0);
  await page.click('#save');
  await dialog().locator('[data-confirm]').click();
  await toastSays(/Saved set “room”/);
  assert.equal(writes('PUT /api/peq/sets/room').length, 1);
});

test('send to unit reviews what changes in the page, writes the bands, and the shell offers Undo', async () => {
  await open();
  let dialogs = 0;
  page.on('dialog', (d) => { dialogs++; d.dismiss(); });
  await page.click('#add');
  await field(1, 'dB').fill('2');
  await field(1, 'dB').dispatchEvent('input');
  await page.click('#send');
  await dialog().waitFor();
  const text = await dialog().innerText();
  assert.match(text, /Replace the EQ on tweeter protected allpass\?/);
  assert.deepEqual(await dialog().locator('.req-diff li').evaluateAll((ls) => ls.map((l) => `${l.dataset.kind}: ${l.textContent}`)), ['added: Left 1 kHz 2.0 dB, Q 1.00'], 'the added band is listed');
  assert.match(text, /2 bands replace the 1 on the unit/);
  assert.match(text, /boosts up to \+2\.0 dB/);
  await dialog().locator('button', { hasText: 'Cancel' }).click();
  assert.equal(writes('PUT /api/peq').length, 0);
  await page.click('#send');
  await dialog().locator('[data-confirm]').click();
  await toastSays(/Sent 2 bands to the unit/);
  assert.deepEqual(writes('PUT /api/peq')[0].body, { bands: [{ Fc: 120, dB: -3, Q: 2 }, { Fc: 1000, dB: 2, Q: 1, channel: 'L' }] });
  assert.equal(dialogs, 0, 'no browser dialog');
  assert.equal(await page.locator('#dirty').innerText(), '');
  // The gateway took an undo snapshot: the shell offers it, and Undo puts the old bands back.
  await toastSays(/EQ edited/);
  await page.locator('.toast', { hasText: /EQ edited/ }).locator('button', { hasText: 'Undo' }).click();
  await until(() => writes('POST /api/undo').length === 1, 'the undo');
});

test('an EQ that is off is said to be turned on by the send; offline the send says why it is not offered', async () => {
  await open({ state: { peqOff: true, peq: [] } });
  await page.click('#add');
  await page.click('#send');
  await dialog().waitFor();
  assert.match(await dialog().innerText(), /switched off on the unit: this turns it on/);
  await dialog().locator('button', { hasText: 'Cancel' }).click();
  mock.push({ connected: false });
  await page.waitForFunction(() => document.querySelector('#send').disabled);
  assert.match(await page.locator('#bar-why').innerText(), /not connected/);
});

test('export downloads Equalizer APO text that the REW import reads', async () => {
  await open();
  await page.fill('#set-name', 'seat');
  const [dl] = await Promise.all([page.waitForEvent('download'), page.click('#export')]);
  assert.equal(dl.suggestedFilename(), 'seat.txt');
  const text = fs.readFileSync(await dl.path(), 'utf8');
  assert.match(text, /^# odx EQ designer: seat$/m);
  assert.match(text, /^Filter 1: ON PK Fc 120 Hz Gain -3\.0 dB Q 2\.000$/m);
});

test('auto-fit asks roomeq with the target settings and proposes dashed cuts, used to replace or add', async () => {
  await open();
  await page.fill('#t-gain', '5');
  await page.fill('#t-knee', '80');
  await page.fill('#t-tilt', '-0.5');
  await page.locator('#t-tilt').dispatchEvent('change');
  const p = await probe();
  assert.ok(Math.abs(p.L.target[0] - (5 - 0.5 * Math.log2(40 / Math.sqrt(300 * 600)))) < 1e-9, JSON.stringify(p.L.target));
  await page.click('#fit');
  await page.locator('#proposal').waitFor();
  const [w] = writes('POST /api/roomeq/preview');
  assert.deepEqual(w.body, { left: 'seatL', roomGainDb: 5, kneeHz: 80, tiltDbPerOct: -0.5, maxBands: 4, maxCutDb: 8, bands: [{ Fc: 120, dB: -3, Q: 2 }] });
  // Proposed: drawn dashed, listed, in the prediction, not yet in the bands.
  assert.equal(await page.locator('#screen').getAttribute('data-proposed'), '2');
  assert.match(await page.locator('#proposal').innerText(), /2 cuts proposed[\s\S]*Left 39 Hz −5\.5 dB · Q 4\.3/);
  assert.equal(await rows().count(), 1);
  await page.click('#discard');
  assert.equal(await page.locator('#screen').getAttribute('data-proposed'), '0');
  await page.click('#fit');
  await page.click('#accept');
  assert.deepEqual(await page.$$eval('#bands [data-field="Fc"]', (xs) => xs.map((x) => x.value)), ['120', '39', '90']);
  await toastSays(/Auto-fit: 2 cuts/);
  // Again in "replace": the left cuts are replaced, not stacked.
  await page.click('#fit');
  await page.click('#accept');
  assert.equal(await rows().count(), 3);
  await page.selectOption('#fit-mode', 'add');
  await page.click('#fit');
  await page.click('#accept');
  assert.equal(await rows().count(), 5);
  assert.equal(writes('POST /api/roomeq/preview').at(-1).body.bands.length, 3, 'adds on top of every enabled band');
});

// The target curves: roomeq's presets (GET /api/roomeq/targets) or a house curve read by the gateway's parser.
test('the target offers the presets and an imported house curve, and the drawn target follows it', async () => {
  await open();
  assert.ok(mock.gets.includes('/api/roomeq/targets'), JSON.stringify(mock.gets));
  const names = await page.locator('#t-curve option').allInnerTexts();
  assert.deepEqual(names, ['Default room gain', 'Flat', 'Harman (Olive, Welti & McMullin 2013)', 'B&K 1974', 'Dolby Atmos music room', 'Import a house curve…']);
  assert.equal(await page.inputValue('#t-curve'), 'default');
  assert.match(await page.locator('#t-note').innerText(), /tapers to zero by 300 Hz/);
  // A curve preset: drawn as the curve (Harman 2013 is about +6.2 dB at 40 Hz against the reference band); room gain
  // and its corner are the curve's, so their fields are off; the note says what the curve is built from.
  await page.selectOption('#t-curve', 'harman2013');
  let p = await probe();
  assert.ok(Math.abs(p.L.target[0] - 6.2) < 0.2, JSON.stringify(p.L.target));
  assert.equal(await page.locator('#t-gain').isDisabled(), true);
  assert.equal(await page.locator('#t-knee').isDisabled(), true);
  assert.equal(await page.locator('#t-tilt').isDisabled(), false);
  assert.match(await page.locator('#t-note').innerText(), /Built from/);
  await page.selectOption('#t-curve', 'flat');
  p = await probe();
  assert.equal(p.L.target[0], 0);
  // A house curve file: parsed by the gateway, offered by its file name, drawn shifted to the reference band.
  await page.locator('#t-file').setInputFiles({ name: 'mine.txt', mimeType: 'text/plain', buffer: Buffer.from('* mine\nFreq dB\n20 8\n200 0\n20000 0\n') });
  await page.waitForFunction(() => document.querySelector('#t-curve').value === 'house');
  assert.match(await page.locator('#t-curve option:checked').innerText(), /House curve: mine\.txt/);
  assert.deepEqual(writes('POST /api/roomeq/targets/import').map((w) => w.body.text.split('\n')[2]), ['20 8']);
  p = await probe();
  assert.ok(Math.abs(p.L.target[0] - 8 * (1 - Math.log(2) / Math.log(10))) < 1e-9, JSON.stringify(p.L.target));
  assert.match(await page.locator('#t-note').innerText(), /3 points from mine\.txt/);
  // A file the parser refuses says which line, and the curve in use stays.
  await page.locator('#t-file').setInputFiles({ name: 'bad.txt', mimeType: 'text/plain', buffer: Buffer.from('20 0\n10 1\n') });
  await toastSays(/line 2/);
  assert.equal(await page.inputValue('#t-curve'), 'house');
  assert.match(await page.locator('#t-curve option:checked').innerText(), /mine\.txt/);
  assert.deepEqual(page.errors, []);
});

test('auto-fit sends the target, the boost limit and the range top, and lists boosts and the dips left alone', async () => {
  await open();
  assert.equal(await page.locator('#fit').innerText(), 'Propose cuts (20–300 Hz)');
  await page.selectOption('#t-curve', 'harman2013');
  await page.fill('#t-boost', '3');
  await page.selectOption('#t-top', '1000');
  assert.equal(await page.locator('#fit').innerText(), 'Propose cuts and boosts (20–1000 Hz)');
  await page.click('#fit');
  await page.locator('#proposal').waitFor();
  const [w] = writes('POST /api/roomeq/preview');
  assert.deepEqual(w.body, { left: 'seatL', target: { id: 'harman2013' }, tiltDbPerOct: 0, maxBoostDb: 3, highHz: 1000, maxBands: 4, maxCutDb: 8, bands: [{ Fc: 120, dB: -3, Q: 2 }] });
  const text = await page.locator('#proposal').innerText();
  assert.match(text, /2 cuts and 1 boost proposed/);
  assert.match(text, /Left 120 Hz \+2\.5 dB · Q 2\.0/);
  assert.match(text, /Left 50 Hz dip left alone: −8\.5 dB but narrow/);
  assert.match(text, /Left 30 Hz dip left alone: −9\.0 dB below the speaker’s bass extension \(36 Hz\)/);
  await page.click('#discard');
  // The range top also ends the default target's room-gain taper, as in roomeq.
  await page.selectOption('#t-curve', 'default');
  const p = await probe();
  assert.ok(Math.abs(p.L.target[1] - 4 * (1 - Math.log2(120 / 60) / Math.log2(1000 / 60))) < 1e-9, JSON.stringify(p.L.target));
  // An imported curve goes as its points.
  await page.locator('#t-file').setInputFiles({ name: 'mine.txt', mimeType: 'text/plain', buffer: Buffer.from('20 8\n200 0\n20000 0\n') });
  await page.waitForFunction(() => document.querySelector('#t-curve').value === 'house');
  await page.click('#fit');
  await page.locator('#proposal').waitFor();
  assert.deepEqual(writes('POST /api/roomeq/preview').at(-1).body.target, { points: [{ hz: 20, db: 8 }, { hz: 200, db: 0 }, { hz: 20000, db: 0 }] });
  // A boost limit outside 0–6 dB blocks the fit with the reason.
  await page.fill('#t-boost', '7');
  await page.locator('#t-boost').dispatchEvent('change');
  assert.equal(await page.locator('#fit').isDisabled(), true);
  assert.match(await page.locator('#fit-why').innerText(), /boost of 0–6 dB/);
  assert.deepEqual(page.errors, []);
});

test('bands load from a saved set (?set=), asking before they replace unsaved edits; set notes follow the set', async () => {
  await open({ query: '?set=flat' });
  assert.equal(await rows().count(), 0);
  assert.equal(await page.inputValue('#source'), 'set:flat');
  assert.equal(await page.inputValue('#set-name'), 'flat');
  assert.match(await page.locator('#set-notes .notes-title').innerText(), /flat/);
  await page.click('#add');
  await page.selectOption('#source', 'set:room');
  await dialog().waitFor();
  await dialog().locator('[data-confirm]').click();
  await page.waitForFunction(() => document.querySelector('#bands [data-field="Fc"]')?.value === '120');
  assert.equal(await rows().count(), 1);
  assert.equal(await page.inputValue('#set-name'), 'room');
  assert.match(await page.locator('#set-notes .notes-title').innerText(), /room/);
  // Cancelling keeps the bands and the choice.
  await page.click('#add');
  await page.selectOption('#source', 'empty');
  await dialog().locator('button', { hasText: 'Cancel' }).click();
  await page.waitForFunction(() => document.querySelector('#source').value === 'set:room');
  assert.equal(await rows().count(), 2);
});

test('bands the unit would refuse block export and auto-fit with the reason; a failed fit keeps the bands', async () => {
  await open();
  await field(0, 'Fc').fill('5');
  await field(0, 'Fc').dispatchEvent('input');
  assert.ok(await page.locator('#export').isDisabled(), 'export with a refused band');
  assert.ok(await page.locator('#fit').isDisabled());
  assert.match(await page.locator('#fit-why').innerText(), /Fix band 1 first/);
  await field(0, 'Fc').fill('120');
  await field(0, 'Fc').dispatchEvent('input');
  assert.ok(!(await page.locator('#export').isDisabled()));
  // An emptied setting is not read as 0.
  await page.fill('#fit-bands', '');
  assert.ok(await page.locator('#fit').isDisabled());
  assert.match(await page.locator('#fit-why').innerText(), /bands per side/);
  await page.fill('#fit-bands', '4');
  assert.ok(!(await page.locator('#fit').isDisabled()));
  // Starting from an auto-fit that fails leaves the bands as they were.
  mock.replies['POST /api/roomeq/preview'] = { status: 400 };
  await page.click('#add');
  await page.selectOption('#source', 'fit');
  await dialog().locator('[data-confirm]').click();
  await toastSays(/Auto-fit failed/);
  assert.equal(await rows().count(), 2);
  assert.notEqual(await page.locator('#dirty').innerText(), '');
  assert.equal(await page.inputValue('#source'), 'unit');
});

test('with no seat sweep for the side, auto-fit says so and offers to measure', async () => {
  await open({ opts: { measurements: [sampleMeasurement()] }, drawn: '' });
  await page.selectOption('#meas-L', '');
  assert.ok(await page.locator('#fit').isDisabled());
  assert.match(await page.locator('#fit-why').innerText(), /Pick a seat sweep for the left side first/);
  assert.equal(await page.locator('#fit-why button', { hasText: 'Measure the seat' }).count(), 1);
});

// The setup page's Room EQ panel: single sweeps per side, "Apply" is now auto-fit plus Send to unit.
test('room EQ from the room sweeps: speaker sweeps are not offered, the proposal goes to the unit through the review', async () => {
  const roomL = { ...sampleMeasurement(), id: 'r0', name: 'seat left', channel: -1, filter: 'flat', at: '2026-11-09T22:00:00Z' };
  const roomR = { ...sampleMeasurement(), id: 'r1', name: 'seat right', channel: -2, filter: 'flat', at: '2026-11-09T22:01:00Z' };
  await open({ opts: { measurements: [roomR, roomL, sampleMeasurement()] } });
  assert.equal(await page.inputValue('#meas-L'), 'r0', 'whole-side sweeps are offered, by side');
  assert.equal(await page.inputValue('#meas-R'), 'r1');
  assert.equal(await page.locator('#meas-L option').count(), 2, 'speaker sweeps are not room sweeps');
  await page.click('[data-side="B"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.drawn === 'LR');
  await page.click('#fit');
  await page.locator('#proposal').waitFor();
  const w = writes('POST /api/roomeq/preview')[0];
  assert.equal(w.body.left, 'r0');
  assert.equal(w.body.right, 'r1');
  assert.match(await page.locator('#proposal').innerText(), /4 cuts proposed/);
  await page.click('#accept');
  assert.equal(await rows().count(), 5);
  await page.click('#send');
  await dialog().locator('[data-confirm]').click();
  await until(() => writes('PUT /api/peq').length === 1, 'the send');
  assert.equal(writes('PUT /api/peq')[0].body.bands.length, 5);
});

// The averaging session's result: a stored group is the default "measured at", drawn with its spread.
test('the newest design group is the default, with its spread band, and auto-fit proposes from the group', async () => {
  const groups = [{ name: 'micstand 9 Nov', left: ['seatL'], right: ['seatR'], at: '2026-11-09T23:00:00Z', missing: [] }];
  await open({ opts: { groups } });
  assert.equal(await page.locator('#meas-mode [data-mode="group"]').getAttribute('aria-pressed'), 'true');
  assert.equal(await page.inputValue('#group'), 'micstand 9 Nov');
  assert.ok(mock.gets.some((g) => g.startsWith('/api/measure-groups/micstand%209%20Nov/average?smooth=0.1666')), JSON.stringify(mock.gets));
  assert.equal(await page.locator('#screen').getAttribute('data-spread'), 'L');
  assert.match(await page.locator('#legend').innerText(), /spread across positions/);
  assert.match(await page.locator('#group-info').innerText(), /±1 standard deviation/);
  await page.click('#fit');
  await page.locator('#proposal').waitFor();
  const body = writes('POST /api/roomeq/preview')[0].body;
  assert.equal(body.group, 'micstand 9 Nov');
  assert.equal(body.left, undefined);
  assert.match(await page.locator('#proposal').innerText(), /141 Hz left alone/, 'the peak the positions disagree on is named');
  // Switching to single sweeps reads the seat sweeps instead.
  await page.click('#meas-mode [data-mode="single"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.spread === '');
  assert.equal(await page.locator('#group-fields').isVisible(), false);
});

test('a group named in the address, and a group whose sweeps were deleted says so', async () => {
  const groups = [
    { name: 'a', left: ['seatL'], right: ['seatR'], at: '2026-11-09T23:00:00Z', missing: [] },
    { name: 'old seat', left: ['x', 'y'], right: ['z'], at: '2026-11-01T23:00:00Z', missing: ['y'] },
  ];
  await open({ query: '?group=old%20seat', opts: { groups } });
  assert.equal(await page.inputValue('#group'), 'old seat');
  assert.match(await page.locator('#group option:checked').innerText(), /old seat \(2 \+ 1 positions\), sweeps missing/);
  assert.match(await page.locator('#group-info').innerText(), /1 sweep since deleted/);
});

test('?left= and ?right= pick the sweeps (old eq.html links) and ?smooth= the smoothing', async () => {
  await open({ query: '?left=oldSeatL&right=oldSeatR&smooth=12' });
  assert.equal(await page.inputValue('#meas-L'), 'oldSeatL');
  assert.equal(await page.inputValue('#meas-R'), 'oldSeatR');
  assert.equal(await page.locator('[data-smooth="12"]').getAttribute('aria-pressed'), 'true');
});

test('favourite sets come first and starred in Start from', async () => {
  await open({ opts: { prefs: { favourites: { profile: [], eqset: ['room'] } } } });
  await page.waitForFunction(() => [...document.querySelectorAll('#source option')].some((o) => o.textContent.includes('★')));
  const opts = await page.locator('#source option').allInnerTexts();
  assert.match(opts.filter((o) => o.includes('Set:'))[0], /^★ Set: room/);
});

for (const width of [390, 1024]) {
  test(`fits ${width} px: no sideways scroll, the bar above the tab bar${width < 600 ? ', big handles, touch drags' : ''}`, async () => {
    const touch = width < 600;
    await open({ width, height: 844, touch });
    await page.click('#add');
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= width, 'page scrolls sideways');
    for (const sel of ['#screen', '#send', '#save', '#export', '#fit', '#meas-L', '#source', '#next', '.band-wrap']) {
      await page.locator(sel).scrollIntoViewIfNeeded();
      const b = await page.locator(sel).boundingBox();
      assert.ok(b.x >= 0 && b.x + b.width <= width + 0.5, `${sel} sticks out: ${JSON.stringify(b)}`);
    }
    const bar = await page.locator('.req-bar').boundingBox();
    const tabs = await page.locator('nav.main-nav').boundingBox();
    if (touch) assert.ok(bar.y + bar.height <= tabs.y + 1, `bar ${bar.y}+${bar.height} over the tab bar at ${tabs.y}`);
    if (!touch) return;
    const [h] = await handles();
    assert.ok(h.r >= 14, `handle radius ${h.r}`);
    await page.locator('#screen').scrollIntoViewIfNeeded();
    const box = await page.locator('#screen').boundingBox();
    const cdp = await ctx.newCDPSession(page);
    const pt = (x, y) => [{ x: box.x + x, y: box.y + y }];
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: pt(h.x, h.y) });
    for (let i = 1; i <= 5; i++) await cdp.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: pt(h.x + i * 8, h.y - i * 6) });
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
    assert.ok(Number(await field(0, 'Fc').inputValue()) > 125, 'touch drag moved the band');
    assert.deepEqual(page.errors, []);
  });
}

// ---- from review -------------------------------------------------------------------------------------

const HARMAN_SET = { name: 'target Harman 2026-11-11 18:21', bands: [{ Fc: 50, dB: -4, Q: 3 }], target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)' } };

test('a set opened for editing brings the target it was designed to, named by what plus when', async () => {
  await open({ query: `?set=${encodeURIComponent(HARMAN_SET.name)}`, opts: { sets: [HARMAN_SET, { name: 'flat', bands: [] }] } });
  assert.equal(await page.inputValue('#t-curve'), 'harman2013', 'not the default room gain');
  assert.match(await page.locator('#t-note').innerText(), /^What “Harman · 11 Nov 18:21” was designed to\./);
  assert.match(await page.locator('#source option:checked').innerText(), /Harman · 11 Nov 18:21/);
  // A set named after its target before sets kept one: read from the name (GET /api/peq/sets says it was inferred).
  await page.selectOption('#source', 'set:flat');
  await page.waitForFunction(() => document.querySelector('#source').value === 'set:flat');
  assert.equal(await page.inputValue('#t-curve'), 'harman2013', 'a set without a target leaves the target alone');
  assert.deepEqual(page.errors, []);
});

test('the unit playing a set opens on that set\'s target too, and an inferred one says so', async () => {
  const inferred = { name: 'target B&K 1974 2026-11-01 20:00', bands: [{ Fc: 120, dB: -3, Q: 2 }] }; // the mock's starting bands
  await open({ opts: { sets: [inferred] } });
  assert.equal(await page.inputValue('#t-curve'), 'bk1974');
  assert.match(await page.locator('#t-note').innerText(), /^What “B&K · 1 Nov 20:00” was designed to \(read from its name\)\./);
});

test('saving a set sends the run its measurements came from', async () => {
  const ms = analysisMeasurements().map((m) => (m.id === 'seatL' || m.id === 'seatR' ? { ...m, context: { purpose: 'design', subject: 'seat', run: { id: 'auto-20261112-090507', kind: 'auto', pos: 1, take: 2 } } } : m));
  await open({ opts: { measurements: ms } });
  await page.fill('#set-name', 'mine');
  await page.click('#save');
  await toastSays(/Saved set “mine”/);
  const [w] = writes('PUT /api/peq/sets/mine');
  assert.equal(w.body.run, 'auto-20261112-090507', 'the set links its run by id');
  assert.ok(w.body.target && w.body.bands);
});

test('a boost warning offers to lower Master by as much, and the notice puts it back', async () => {
  await open({ state: { volumeDb: -30 } });
  await page.click('#add');
  await field(1, 'Fc').fill('2000');
  await field(1, 'dB').fill('3.2');
  await field(1, 'dB').dispatchEvent('input');
  const btn = page.locator('#warnings button', { hasText: 'Lower Master to' });
  assert.equal(await btn.count(), 1);
  assert.equal(await btn.innerText(), 'Lower Master to −33.5 dB');
  await btn.click();
  await until(() => writes('POST /api/volume').length === 1, 'the volume write');
  assert.deepEqual(writes('POST /api/volume')[0].body, { db: -33.5 });
  await toastSays(/Master lowered to −33\.5 dB/);
  await page.locator('.toast button', { hasText: 'Put it back' }).click();
  await until(() => writes('POST /api/volume').length === 2, 'the put back');
  assert.deepEqual(writes('POST /api/volume')[1].body, { db: -30 });
  assert.deepEqual(page.errors, []);
});

test('Listen and Sound & unit link to Room EQ', async () => {
  for (const f of ['index.html', 'sound.html']) {
    assert.match(fs.readFileSync(new URL(`../static/${f}`, import.meta.url), 'utf8'), /href="roomeq\.html"/, f);
  }
});
