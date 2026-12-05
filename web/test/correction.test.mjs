// Tune 2 · Speaker correction (correction.html): headless Chrome against the mock gateway. Ported from the setup
// page's correction and FIR import cases, plus the phase 2 additions.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, sampleMeasurement, analysisMeasurements, baseState } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

const pair = () => [{ ...sampleMeasurement(), id: 'm1', name: 'right speaker 1 m', channel: 3 }, sampleMeasurement()];

async function open({ initial = {}, opts = { measurements: pair() }, viewport = { width: 1280, height: 1000 }, query = '' } = {}) {
  mock = await startMock(initial, opts);
  ctx = await browser.newContext({ viewport, isMobile: viewport.width < 600, hasTouch: viewport.width < 600 });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + 'correction.html' + query);
  await page.waitForSelector('body[data-ready]');
  return page;
}

const writes = (key) => mock.writes.filter((x) => x.key === key);
async function waitWrite(key, n = 1) {
  for (let i = 0; i < 200 && writes(key).length < n; i++) await page.waitForTimeout(20);
  assert.ok(writes(key).length >= n, `expected ${n}× ${key}, got ${JSON.stringify(mock.writes.map((w) => w.key))}`);
  return writes(key).at(-1);
}
const optionValues = (sel) => page.locator(`${sel} option`).evaluateAll((os) => os.map((o) => o.value));

test('a preview draws measured and corrected curves; install needs a name, then a review', async () => {
  await open();
  assert.equal(await page.inputValue('#corr-left'), 'm0', 'the newest left-side speaker sweep is preselected');
  assert.equal(await page.inputValue('#corr-right'), 'm1');
  assert.equal(await page.locator('#corr-review').isDisabled(), true);
  assert.match(await page.locator('#corr-review-why').innerText(), /Preview the design first/);
  await page.fill('#corr-gate', '3.2');
  await page.dispatchEvent('#corr-gate', 'change');
  assert.match(await page.locator('#gate-readout').innerText(), /corrects above 313 Hz/);
  await page.click('#corr-preview');
  await page.waitForFunction(() => document.querySelector('#plot').dataset.traces === '3');
  const w = writes('POST /api/correct/preview')[0];
  assert.deepEqual(w.body, { left: 'm0', right: 'm1', params: { gateMs: 3.2, maxHz: 20000, boostDb: 3, cutDb: 20, smoothOctaves: 1 / 12, linearPhase: false }, outputs: { left: 2, right: 3 } });
  assert.equal(await page.locator('#plot polyline.trace.measured').count(), 1);
  assert.equal(await page.locator('#plot polyline.trace.l').count(), 1, 'the left side in amber');
  assert.match(await page.locator('#plot .low-label').textContent(), /corrected above 313 Hz/);
  assert.match(await page.locator('#legend').innerText(), /Predicted with the new filter/);
  assert.equal(await page.locator('#plot polyline.trace.target').count(), 1, 'the target the design aims for');
  assert.match(await page.locator('#legend').innerText(), /Target/);
  assert.match(await page.locator('#corr-status').innerText(), /313 Hz \/ 313 Hz/);
  // The right side is one tap away.
  await page.click('#side-seg button[data-side="R"]');
  await page.waitForFunction(() => document.querySelector('#plot').dataset.side === 'R');
  assert.equal(await page.locator('#plot polyline.trace.r').count(), 1);

  // The suggested name is free; emptying it blocks the review with the reason.
  assert.ok((await page.inputValue('#corr-name')).length > 0);
  await page.fill('#corr-name', '');
  assert.equal(await page.locator('#corr-review').isDisabled(), true);
  assert.match(await page.locator('#corr-review-why').innerText(), /Name the new profile/);
  await page.fill('#corr-name', 'maple ours');
  assert.equal(await page.locator('#corr-review').isDisabled(), false);
  await page.click('#corr-review');
  assert.equal(writes('POST /api/correct/install').length, 0, 'the review sends nothing');
  await page.click('#corr-install-only');
  await page.waitForFunction(() => /Installed as/.test(document.querySelector('#install-status').textContent));
  const inst = writes('POST /api/correct/install')[0];
  assert.equal(inst.body.name, 'maple ours');
  assert.equal(inst.body.left, 'm0');
  assert.equal(writes('POST /api/profile').length, 0, 'Install only switches nothing');
  assert.deepEqual(page.errors, []);
});

test('install sends the previewed design, and a changed form needs a new preview', async () => {
  await open();
  await page.selectOption('#corr-right', '');
  await page.waitForTimeout(300);
  assert.equal(await page.inputValue('#corr-right'), '', 'a cleared side stays cleared');
  await page.fill('#corr-outputs', '2,');
  await page.click('#corr-preview');
  await page.locator('.toast', { hasText: /two numbers/ }).waitFor();
  await page.fill('#corr-outputs', '2,3');
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#corr-review').disabled);
  await page.fill('#corr-boost', '12');
  await page.dispatchEvent('#corr-boost', 'change');
  assert.equal(await page.locator('#corr-review').isDisabled(), true);
  assert.match(await page.locator('#corr-status').innerText(), /Preview again/);
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#corr-review').disabled);
  assert.equal(await page.getAttribute('#corr-smooth [aria-checked="true"]', 'data-oct'), '12', '1/12 octave is the default, as DEQX’s cloud smooths');
  await page.click('#corr-smooth button[data-oct="3"]');
  assert.equal(await page.locator('#corr-review').isDisabled(), true, 'a new smoothing needs a new preview');
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#corr-review').disabled);
  assert.equal(await page.isChecked('#corr-phase'), true, 'phase correction is on by default, as the cloud does it');
  await page.uncheck('#corr-phase');
  assert.equal(await page.locator('#corr-review').isDisabled(), true, 'turning phase correction off needs a new preview');
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#corr-review').disabled);
  await page.fill('#corr-name', 'left only');
  await page.click('#corr-review');
  await page.click('#corr-install-only');
  await page.waitForFunction(() => /Installed as/.test(document.querySelector('#install-status').textContent));
  assert.deepEqual(writes('POST /api/correct/install')[0].body, { left: 'm0', right: '', params: { gateMs: 0, maxHz: 20000, boostDb: 12, cutDb: 20, smoothOctaves: 1 / 3, linearPhase: true }, outputs: { left: 2, right: 3 }, name: 'left only' });
});

test('pickers list only 1 m speaker sweeps of their side, newest first, noisy and archived ones hidden', async () => {
  const ms = analysisMeasurements();
  ms.push({ ...ms.find((m) => m.id === 'spkL'), id: 'spkLnoisy', name: 'speaker left 1 m (micstand)', at: '2026-11-09T22:24:00Z', analysis: { ...ms[0].analysis, noiseDb: -12 } });
  ms.push({ ...ms.find((m) => m.id === 'spkL'), id: 'spkLarch', name: 'speaker left 1 m (old)', at: '2026-11-09T22:30:00Z', archived: true });
  await open({ opts: { measurements: ms } });
  assert.deepEqual(await optionValues('#corr-left'), ['', 'spkL', 'oldSpkL']);
  assert.deepEqual(await optionValues('#corr-right'), ['', 'spkR']);
  assert.equal(await page.inputValue('#corr-left'), 'spkL');
  assert.match(await page.locator('#corr-left option[value="spkL"]').innerText(), /speaker left 1 m \(micstand\) · take 1 · 9 Nov, \d\d:23/, 'repeat takes numbered, en-GB dates');
  assert.equal(await page.getAttribute('#take-new', 'href'), 'measure.html?subject=speaker');
});

// The author's library on 12 Nov: 26 takes a side offered, 24 of them the seat-loop validation's (subject speaker, purpose
// validation, tagged seat-loop-1111). The pickers offer design takes only; "Show all measurements" offers the rest.
test('pickers leave out validation takes and seat-loop runs, and "Show all measurements" brings them back', async () => {
  const ms = analysisMeasurements();
  const base = ms.find((m) => m.id === 'spkL');
  for (let i = 1; i <= 24; i++) {
    for (const [side, channel] of [['L', -1], ['R', -2]]) {
      const at = `2026-11-11T2${Math.floor(i / 10)}:${String((i * 2) % 60).padStart(2, '0')}:00Z`;
      ms.push({ ...base, id: `loop${side}${i}`, name: `seat loop ${side} ${i}`, channel, at, context: { subject: 'speaker', purpose: 'validation', tag: 'seat-loop-1111', profile: 'maple_v3_micstand', eqSet: 'room' } });
    }
  }
  // A design take from a seat loop is still a seat loop's, not a 1 m sweep to design from.
  ms.push({ ...base, id: 'loopDesign', name: 'seat loop L design', channel: -1, at: '2026-11-11T23:00:00Z', context: { subject: 'speaker', purpose: 'design', tag: 'seat-loop-1111' } });
  ms.push({ ...base, id: 'spkLval', name: 'speaker left 1 m check', at: '2026-11-11T23:10:00Z', context: { subject: 'speaker', purpose: 'validation' } });
  await open({ opts: { measurements: ms } });
  assert.deepEqual(await optionValues('#corr-left'), ['', 'spkL', 'oldSpkL']);
  assert.deepEqual(await optionValues('#corr-right'), ['', 'spkR']);
  assert.equal(await page.inputValue('#corr-left'), 'spkL');
  assert.match(await page.locator('#corr-pick-hint').innerText(), /taken to design from/);
  assert.match(await page.locator('#corr-pick-hint').innerText(), /\d+ others? hidden/);

  await page.check('#corr-all');
  const lefts = await optionValues('#corr-left');
  assert.ok(lefts.includes('loopL24') && lefts.includes('loopDesign') && lefts.includes('spkLval') && lefts.includes('seatL'), lefts.join(','));
  assert.ok(!lefts.includes('loopR3'), 'still one side per picker');
  assert.equal(await page.inputValue('#corr-left'), 'spkL', 'the choice made stays');
  await page.selectOption('#corr-left', 'loopL3');
  // Back to design takes only: the chosen take stays listed, so it never vanishes from under the user.
  await page.uncheck('#corr-all');
  assert.deepEqual((await optionValues('#corr-left')).sort(), ['', 'loopL3', 'oldSpkL', 'spkL']);
  assert.equal(await page.inputValue('#corr-left'), 'loopL3');
  assert.deepEqual(page.errors, []);
});

test('one design for both sides sends the same measurement for both outputs', async () => {
  await open({ opts: { measurements: analysisMeasurements() } });
  await page.check('#corr-both');
  assert.equal(await page.locator('#right-field').isVisible(), false);
  assert.match(await page.locator('#left-label').innerText(), /both sides/);
  // Either side's speaker may be chosen for both.
  assert.deepEqual(await optionValues('#corr-left'), ['', 'spkR', 'spkL', 'oldSpkL']);
  await page.selectOption('#corr-left', 'spkL');
  await page.click('#corr-preview');
  await page.waitForFunction(() => /up\./.test(document.querySelector('#corr-status').textContent));
  const w = writes('POST /api/correct/preview')[0];
  assert.equal(w.body.left, 'spkL');
  assert.equal(w.body.right, 'spkL');
  assert.deepEqual(w.body.outputs, { left: 2, right: 3 });
  await page.click('#corr-review');
  assert.match(await page.locator('#confirm-list').innerText(), /one design on both sides, on outputs 2 and 3/);
});

test('the review says what installing does, and Install and switch installs, then selects it', async () => {
  const state = { profile: 'maple_v3_micstand', profiles: [...baseState().profiles, { name: 'maple_v3_micstand', hasBypass: true, builtIn: false }] };
  await open({ initial: state, opts: { measurements: analysisMeasurements(), sets: [{ name: 'room', bands: [{ Fc: 120, dB: -3, Q: 2 }] }] } });
  assert.equal(await page.inputValue('#corr-name'), 'maple_v4_micstand', 'the next version of the active profile');
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#corr-review').disabled);
  await page.click('#corr-review');
  const text = await page.locator('#confirm-list').innerText();
  assert.match(text, /Add profile maple v4 micstand to the unit \(4 profiles → 5\)/);
  assert.match(text, /maple v3 micstand stays installed for one-tap undo/);
  assert.match(text, /Room EQ room stays with maple v3 micstand/);
  await page.click('#corr-install-switch');
  await waitWrite('POST /api/profile');
  const keys = mock.writes.map((x) => x.key).filter((k) => k === 'POST /api/correct/install' || k === 'POST /api/profile');
  assert.deepEqual(keys, ['POST /api/correct/install', 'POST /api/profile'], 'install first, then the switch');
  assert.deepEqual(writes('POST /api/profile')[0].body, { name: 'maple_v4_micstand', bypass: false });
  await page.waitForFunction(() => /playing it now/.test(document.querySelector('#install-status').textContent));
  // The shell offers Undo for the switch.
  await page.locator('.toast', { hasText: /Selected maple_v4_micstand/ }).waitFor();
});

test('a name the unit already has is refused inline, case and underscores ignored', async () => {
  await open();
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#corr-review').disabled);
  await page.fill('#corr-name', 'Listening_Room');
  assert.equal(await page.locator('#corr-review').isDisabled(), true);
  assert.match(await page.locator('#corr-review-why').innerText(), /already has a profile called “listening room”/);
  assert.equal(writes('POST /api/correct/install').length, 0);
});

test('nothing to design from says so, with the way to measure', async () => {
  await open({ opts: { measurements: [] } });
  assert.equal(await page.locator('#corr-preview').isDisabled(), true);
  assert.match(await page.locator('#corr-preview-why').innerText(), /Pick a speaker measurement/);
  assert.equal(await page.locator('#corr-preview-why button').innerText(), 'Measure a speaker');
});

test('during a blind test the install is blocked, with the way to the test', async () => {
  await open({ initial: { blind: true, profile: '', compare: { id: 'c1', mode: 'blind' } } });
  await page.click('#corr-preview');
  await page.waitForFunction(() => /up\./.test(document.querySelector('#corr-status').textContent));
  assert.equal(await page.locator('#corr-review').isDisabled(), true);
  assert.match(await page.locator('#corr-review-why').innerText(), /blind test is in progress/);
});

test('compare with an installed profile: the response through it, and phase and step with correction', async () => {
  const state = { profile: 'maple_a1_room', profiles: [...baseState().profiles, { name: 'maple_a1_room', hasBypass: true, builtIn: false }, { name: 'maple_multi', builtIn: false }] };
  await open({ initial: state, opts: { measurements: analysisMeasurements(), prefs: { favourites: { profile: ['maple_multi'], eqset: [] } } } });
  // The active correction is compared by default, and listed first; the starred ones follow.
  await page.waitForFunction(() => document.querySelector('#corr-compare').value === 'maple_a1_room');
  assert.deepEqual((await optionValues('#corr-compare')).slice(0, 3), ['', 'maple_a1_room', 'maple_multi']);
  await page.waitForFunction(() => document.querySelector('#plot').dataset.traces === '2');
  assert.equal(await page.locator('#plot polyline.trace.compare').count(), 1);
  assert.ok(mock.gets.some((g) => /\/api\/measure\/spkL\/detail\?.*profile=maple_a1_room/.test(g)));
  await page.click('#view-seg button[data-view="phase"]');
  await page.waitForFunction(() => document.querySelector('#detail').dataset.kind === 'phase' && document.querySelector('#detail').dataset.traces === '2');
  assert.match(await page.getAttribute('#detail', 'data-query'), /profile=maple_a1_room/);
  // One chart at a time, inside its card: the response chart gives way to the phase one (an <svg> has no .hidden).
  assert.equal(await page.locator('#plot').isVisible(), false, 'the response chart stays drawn under the phase chart');
  const card = await page.locator('#plot').evaluate((e) => e.closest('section, .card').getBoundingClientRect().toJSON());
  const cv = await page.locator('#detail').boundingBox();
  assert.ok(cv.y >= card.y && cv.y + cv.height <= card.y + card.height + 1, `phase chart ${JSON.stringify(cv)} spills out of its card ${JSON.stringify(card)}`);
  assert.match(await page.locator('#legend').innerText(), /Measured[\s\S]*With maple a1 room/);
  await page.click('#view-seg button[data-view="step"]');
  await page.waitForFunction(() => document.querySelector('#detail').dataset.kind === 'step');
  assert.equal(await page.locator('#plot').isVisible(), false);
  assert.match(await page.locator('#legend').innerText(), /Ideal: minimum-phase version/);
  // A multi-way profile cannot be applied to a whole-speaker sweep: the measurement stays drawn and the page says why.
  await page.selectOption('#corr-compare', 'maple_multi');
  await page.waitForFunction(() => /multi-way speaker/.test(document.querySelector('#compare-note').textContent));
  assert.equal(await page.getAttribute('#detail', 'data-traces'), '1');
  assert.deepEqual(page.errors, []);
});

test('a filter WAV is installed as a profile', async () => {
  await open();
  const fakeWav = Buffer.from('RIFF....WAVEfmt ....');
  await page.click('#fir summary');
  await page.setInputFiles('#imp-fir-file', { name: 'rephase.wav', mimeType: 'audio/wav', buffer: fakeWav });
  await page.fill('#imp-fir-name', 'rephase v3');
  await page.fill('#imp-fir-outputs', '2,3');
  await page.click('#imp-fir-go');
  await page.waitForFunction(() => /Installed as/.test(document.querySelector('#fir-status').textContent));
  assert.deepEqual(writes('POST /api/import/fir')[0].body, { name: 'rephase v3', wav: fakeWav.toString('base64'), outputs: { left: 2, right: 3 } });
});

test('on a phone the page fits 390 px with no sideways scroll', async () => {
  await open({ viewport: { width: 390, height: 800 }, opts: { measurements: analysisMeasurements() } });
  await page.click('#corr-preview');
  await page.waitForFunction(() => document.querySelector('#plot').dataset.traces === '3');
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow <= 0, `page scrolls sideways by ${overflow}px`);
  const box = await page.locator('.corr-plot').boundingBox();
  assert.ok(box.width <= 390 && box.height >= 200, `plot ${box.width}×${box.height}`);
  assert.deepEqual(page.errors, []);
});

test('the speaker correction has one designer: the page offers no engine choice', async () => {
  await open({ opts: { measurements: pair() } });
  assert.equal(await page.locator('#corr-engine, input[name="engine"]').count(), 0);
  assert.equal(await page.locator('#corr-smooth button').first().isDisabled(), false);
  assert.equal(await page.locator('#corr-phase').isDisabled(), false);
});

// ---- in-room correction (engine "room") ------------------------------------------------------------------------

const seats = () => {
  const seat = (id, name, channel, at) => ({ ...sampleMeasurement(), id, name, channel, at, context: { subject: 'seat', purpose: 'design', chain: 'profile', profile: 'maple_a1_room', eq: 'applied', eqSet: 'off' } });
  return [...pair(), seat('s1', 'seat L', -1, '2026-11-08T10:05:00Z'), seat('s2', 'seat R', -2, '2026-11-08T10:06:00Z'), seat('s3', 'seat L 2', -1, '2026-11-08T10:04:00Z')];
};

test('In the room: seat sweeps, the room settings, the target drawn, and install sends the room design', async () => {
  await open({ opts: { measurements: seats() } });
  await page.click('#corr-mode button[data-mode="room"]');
  await page.waitForFunction(() => document.querySelector('#corr-left').value === 's1');
  assert.deepEqual(await optionValues('#corr-left'), ['', 's1', 's3'], 'seat sweeps of the left side, newest first');
  assert.equal(await page.inputValue('#corr-right'), 's2');
  assert.equal(await page.locator('#corr-gate').isVisible(), false, 'the window is the speaker correction’s');
  assert.equal(await page.locator('#room-fields').isVisible(), true);
  await page.selectOption('#room-more-left', ['s3']);
  await page.click('#corr-preview');
  await page.waitForFunction(() => document.querySelector('#plot').dataset.traces === '3');
  const w = writes('POST /api/correct/preview').at(-1);
  assert.deepEqual(w.body, { engine: 'room', left: 's1', right: 's2', outputs: { left: 2, right: 3 },
    room: { lowHz: 20, highHz: 500, boostDb: 3, cutDb: 20, target: { id: 'default' }, positions: { left: ['s3'] } } });
  assert.equal(await page.locator('#plot polyline.trace.target').count(), 1);
  assert.match(await page.locator('#plot .low-label').textContent(), /20 Hz–500 Hz/);
  assert.match(await page.locator('#legend').innerText(), /Target/);
  assert.match(await page.locator('#corr-status').innerText(), /Stacked on profile/);
  assert.match(await page.locator('#room-info').innerText(), /2 positions[\s\S]*123 Hz/);

  // The excess-phase correction, on request, reports what it did.
  await page.check('#room-phase');
  assert.equal(await page.locator('#corr-review').isDisabled(), true, 'a changed setting needs a new preview');
  await page.click('#corr-preview');
  await page.waitForFunction(() => /strength 0\.79/.test(document.querySelector('#room-info').textContent));
  assert.deepEqual(writes('POST /api/correct/preview').at(-1).body.room.phase, { on: true });
  assert.match(await page.locator('#room-info').innerText(), /1\.91 → 1\.01 ms[\s\S]*at the seat −40\.0 dB, the filter alone −28\.0 dB/);

  await page.fill('#corr-name', 'maple room');
  await page.click('#corr-review');
  assert.match(await page.locator('#confirm-list').innerText(), /in-room correction/);
  await page.click('#corr-install-only');
  await page.waitForFunction(() => /Installed as/.test(document.querySelector('#install-status').textContent));
  const inst = writes('POST /api/correct/install')[0].body;
  assert.equal(inst.engine, 'room');
  assert.equal(inst.params, undefined);
  assert.equal(inst.room.phase.on, true);

  // Back to the speaker: its own pickers and settings again.
  await page.click('#corr-mode button[data-mode="speaker"]');
  await page.waitForFunction(() => document.querySelector('#corr-left').value === 'm0');
  assert.equal(await page.locator('#room-fields').isVisible(), false);
  assert.equal(await page.locator('#corr-gate').isVisible(), true);
  assert.deepEqual(page.errors, []);
});

test('In the room: the audition plays the room design, and the name suggested is a room correction’s', async () => {
  await open({ query: '?mode=room', opts: { measurements: seats() } });
  assert.match(await page.inputValue('#corr-name'), /^room_correction_\d+$/);
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#aud-start').disabled);
  await page.click('#aud-start');
  const start = await waitWrite('POST /api/audition');
  assert.equal(start.body.engine, 'room');
  assert.deepEqual(start.body, writes('POST /api/correct/preview').at(-1).body, 'the audition plays the design the preview shows');
  // One side only: the reason names what to pick, not the speaker's "one design for both".
  await page.click('#aud-stop');
  await waitWrite('POST /api/audition/stop');
  await page.selectOption('#corr-right', '');
  await page.click('#corr-preview');
  await page.waitForFunction(() => /both sides/.test(document.querySelector('#aud-start-why').textContent));
  assert.doesNotMatch(await page.locator('#aud-start-why').innerText(), /One design for both/);
  assert.deepEqual(page.errors, []);
});

test('?mode=room opens on the room, and it fits a phone', async () => {
  await open({ query: '?mode=room', viewport: { width: 390, height: 800 }, opts: { measurements: seats() } });
  assert.equal(await page.getAttribute('#corr-mode button[data-mode="room"]', 'aria-pressed'), 'true');
  await page.click('#corr-preview');
  await page.waitForFunction(() => document.querySelector('#plot').dataset.traces === '3');
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow <= 0, `page scrolls sideways by ${overflow}px`);
  assert.deepEqual(page.errors, []);
});


// ---- listen before installing (the filter audition) ----------------------------------------------------------------

const pressed = (play) => page.getAttribute(`#aud-live [data-play="${play}"]`, 'aria-pressed');

test('listen before installing: blocked until a preview, then an obvious A/B, the keys, and stop', async () => {
  await open({ opts: { measurements: pair(), audition: { leaseMs: 4000 } } });
  assert.equal(await page.locator('#aud-start').isDisabled(), true);
  assert.match(await page.locator('#aud-start-why').innerText(), /Preview the design first/);
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#aud-start').disabled);
  await page.click('#aud-start');
  const start = await waitWrite('POST /api/audition');
  assert.deepEqual(start.body, writes('POST /api/correct/preview')[0].body, 'the audition plays the design the preview shows');
  await page.locator('#aud-live').waitFor();
  assert.equal(await page.isVisible('#aud-idle'), false);
  assert.equal(await pressed('installed'), 'true');
  assert.equal(await pressed('candidate'), 'false');
  assert.match(await page.locator('#aud-live [data-play="installed"]').innerText(), /Installed/);
  assert.match(await page.locator('#aud-live [data-play="candidate"]').innerText(), /New filter/);
  assert.match(await page.locator('#aud-level').innerText(), /2\.5 dB/);
  assert.match(await page.locator('#aud-level').innerText(), /room EQ/);

  await page.click('#aud-live [data-play="candidate"]');
  assert.deepEqual((await waitWrite('POST /api/audition/select')).body, { play: 'candidate' });
  await page.waitForFunction(() => document.querySelector('#aud-live [data-play="candidate"]').getAttribute('aria-pressed') === 'true');
  assert.equal(await pressed('installed'), 'false');
  await page.keyboard.press('a');
  assert.deepEqual((await waitWrite('POST /api/audition/select', 2)).body, { play: 'installed' });
  await page.keyboard.press('Space');
  assert.deepEqual((await waitWrite('POST /api/audition/select', 3)).body, { play: 'candidate' }, 'Space toggles');
  await page.focus('#corr-name');
  await page.keyboard.press('b');
  await page.waitForTimeout(150);
  assert.equal(writes('POST /api/audition/select').length, 3, 'typing in a field switches nothing');

  await waitWrite('POST /api/audition/keepalive'); // a quarter of the 4 s lease: the page keeps it open
  await page.click('#aud-stop');
  await waitWrite('POST /api/audition/stop');
  await page.locator('#aud-idle').waitFor();
  assert.match(await page.locator('#aud-status').innerText(), /stopped by the listener/);
  assert.deepEqual(page.errors, []);
});

test('listen before installing says why it cannot start, with the way there', async () => {
  await open({ opts: { measurements: pair(), audition: { ready: { ok: false, why: 'nothing is playing to the gateway; play music to it (Roon, AirPlay, Spotify or a UPnP app) and start again' } } } });
  await page.click('#corr-preview');
  await page.waitForFunction(() => /nothing is playing/i.test(document.querySelector('#aud-start-why').textContent));
  assert.equal(await page.locator('#aud-start').isDisabled(), true);
  assert.equal(await page.locator('#aud-start-why a, #aud-start-why button', { hasText: /Play/ }).count(), 1, 'one tap to the Play page');
  // A design for one side only cannot be auditioned: installing it would leave the other output silent.
  mock.audition.ready = { ok: true };
  await page.selectOption('#corr-right', '');
  await page.click('#corr-preview');
  await page.waitForFunction(() => /both sides/.test(document.querySelector('#aud-start-why').textContent));
  assert.equal(await page.locator('#aud-start').isDisabled(), true);
});

test('an audition that ends by itself shows why, and a changed design asks for a new start', async () => {
  await open();
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#aud-start').disabled);
  await page.click('#aud-start');
  await page.locator('#aud-live').waitFor();
  assert.equal(await page.isVisible("#aud-badge"), true, "the card says it is live");
  await page.fill('#corr-boost', '6');
  await page.dispatchEvent('#corr-boost', 'change');
  await page.waitForFunction(() => /changed/.test(document.querySelector('#aud-status').textContent));
  mock.endAudition('the music stopped');
  await page.locator('#aud-idle').waitFor();
  assert.match(await page.locator('#aud-status').innerText(), /the music stopped/);
  assert.deepEqual(page.errors, []);
});

// The page also numbers its reads of the audition and drops an answer older than one it has (correction.js
// loadAudition); the browser queues these requests behind a slow one, so the mock cannot deliver them out of order.
test('while an audition runs, installing waits', async () => {
  await open();
  await page.click('#corr-preview');
  await page.waitForFunction(() => !document.querySelector('#aud-start').disabled);
  await page.click('#aud-start');
  await page.locator('#aud-live').waitFor();
  assert.equal(await page.locator('#corr-review').isDisabled(), true);
  assert.match(await page.locator('#corr-review-why').innerText(), /audition/i);
  assert.equal(await page.locator('#imp-fir-go').isDisabled(), true, 'nor a WAV installed meanwhile');
  await page.click('#aud-stop');
  await page.locator('#aud-idle').waitFor();
  assert.equal(await page.locator('#corr-review').isDisabled(), false);
  assert.equal(await page.locator('#imp-fir-go').isDisabled(), false);
});
