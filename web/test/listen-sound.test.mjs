// Listen: the sound switches and pickers (a review before every EQ or profile write, Undo after it), input names,
// favourites and notes, the outputs summary, and the layout at phone and desktop width.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); });

async function open({ state = {}, opts = {}, width = 390 } = {}) {
  mock = await startMock(state, opts);
  ctx = await browser.newContext({ viewport: { width, height: 844 } });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url);
  await page.waitForSelector('[data-ready]');
  if (!state.blind) await page.waitForFunction(() => document.querySelector('#eq-pick option'));
}
const writes = (key) => mock.writes.filter((w) => w.key === key);
async function waitFor(fn, what) {
  for (let i = 0; i < 100; i++) {
    if (await fn()) return;
    await page.waitForTimeout(20);
  }
  assert.fail(`timed out waiting for ${what}`);
}

test('picking an EQ set shows what will change, and nothing is sent until Apply', async () => {
  await open();
  await page.selectOption('#eq-pick', 'flat');
  const review = page.locator('#eq-review');
  await review.waitFor();
  assert.match(await review.innerText(), /Both 120 Hz −3\.0 dB/);
  assert.match(await review.innerText(), /tweeter protected allpass/);
  assert.equal(await review.locator('li[data-kind="removed"]').count(), 1);
  await page.waitForTimeout(100);
  assert.equal(mock.writes.length, 0, 'a pick alone wrote to the unit');
  await review.getByRole('button', { name: 'Cancel' }).click();
  assert.equal(await review.isVisible(), false);
  assert.equal(await page.locator('#eq-pick').inputValue(), 'room');
  assert.equal(mock.writes.length, 0);
  await page.selectOption('#eq-pick', 'flat');
  await page.click('#eq-apply');
  await waitFor(() => writes('POST /api/peq/sets/flat/apply').length === 1, 'apply');
  await waitFor(async () => (await page.locator('#eq-pick').inputValue()) === 'flat', 'flat shown');
  assert.deepEqual(page.errors, []);
});

test('an open review follows the unit: recomputed and marked when what it would do changes, closed when nothing is left to do', async () => {
  await open({ opts: { sets: [{ name: 'room', bands: [{ Fc: 120, dB: -3, Q: 2 }] }, { name: 'flat', bands: [] }, { name: 'two', bands: [{ Fc: 120, dB: -3, Q: 2 }, { Fc: 60, dB: -2, Q: 4 }] }] } });
  await page.selectOption('#eq-pick', 'two');
  const review = page.locator('#eq-review');
  await review.waitFor();
  assert.match(await review.innerText(), /Both 60 Hz −2\.0 dB/);
  assert.match(await review.innerText(), /Written to tweeter protected allpass\./);
  assert.doesNotMatch(await review.innerText(), /The unit changed/);
  // It sits open while the unit changes: another profile plays, with other bands.
  mock.push({ profile: 'listening room', peq: [{ Fc: 60, dB: -2, Q: 4 }] });
  await page.waitForFunction(() => /The unit changed: review again/.test(document.querySelector('#eq-review').innerText));
  const text = await review.innerText();
  assert.match(text, /Written to listening room\./, 'the profile it would now be written to');
  assert.match(text, /Both 120 Hz −3\.0 dB/, 'the band the unit now lacks');
  assert.doesNotMatch(text, /60 Hz/, 'no longer a change');
  assert.equal(await page.locator('#eq-apply').isDisabled(), true, 'a tap under way does not confirm text nobody read');
  assert.equal(mock.writes.length, 0);
  await page.waitForFunction(() => !document.querySelector('#eq-apply').disabled);
  // The unit comes to hold the set itself: nothing is left to apply, the review closes.
  mock.push({ peq: [{ Fc: 120, dB: -3, Q: 2 }, { Fc: 60, dB: -2, Q: 4 }] });
  await page.waitForFunction(() => document.querySelector('#eq-review').hidden);
  assert.equal(await page.locator('#eq-pick').inputValue(), 'two');
  // The profile review likewise: the profile it names as playing follows the unit, and it closes once that profile plays.
  await page.selectOption('#profile-pick', 'headphones');
  await page.locator('#profile-review').waitFor();
  assert.match(await page.locator('#profile-review').innerText(), /listening room → headphones/);
  mock.push({ profile: 'tweeter_protected_allpass' });
  await page.waitForFunction(() => /The unit changed: review again/.test(document.querySelector('#profile-review').innerText));
  assert.match(await page.locator('#profile-review').innerText(), /tweeter protected allpass → headphones/);
  mock.push({ profile: 'headphones' });
  await page.waitForFunction(() => document.querySelector('#profile-review').hidden);
  assert.equal(mock.writes.length, 0);
  assert.deepEqual(page.errors, []);
});

test('after a write the Undo toast puts it back', async () => {
  await open();
  await page.selectOption('#eq-pick', 'flat');
  await page.click('#eq-apply');
  const toast = page.locator('.toast', { hasText: 'EQ set "flat" applied' });
  await toast.waitFor();
  await toast.getByRole('button', { name: 'Undo' }).click();
  await waitFor(() => writes('POST /api/undo').length === 1, 'undo');
  await waitFor(async () => (await page.locator('#eq-pick').inputValue()) === 'room', 'room back');
  await page.locator('.toast', { hasText: /Undone: back to tweeter protected allpass with 1 EQ band/ }).waitFor();
});

test('an undo the gateway refuses says why', async () => {
  await open();
  mock.replies['POST /api/undo'] = { status: 409, body: { error: 'conflict: a blind comparison is in progress; end or abandon it first' } };
  await page.click('#eq-switch');
  const toast = page.locator('.toast', { hasText: 'EQ turned off' });
  await toast.getByRole('button', { name: 'Undo' }).click();
  await page.locator('.toast', { hasText: /Not undone: a blind comparison is in progress/ }).waitFor();
});

test('switching the correction profile is reviewed first', async () => {
  await open();
  await page.selectOption('#profile-pick', 'listening room');
  const review = page.locator('#profile-review');
  await review.waitFor();
  assert.match(await review.innerText(), /tweeter protected allpass → listening room/);
  assert.match(await review.innerText(), /own stored EQ/);
  assert.equal(mock.writes.length, 0);
  await page.click('#profile-apply');
  await waitFor(() => writes('POST /api/profile').length === 1, 'profile write');
  assert.deepEqual(writes('POST /api/profile')[0].body, { name: 'listening room', bypass: false });
  await page.locator('.toast', { hasText: 'Selected listening room' }).waitFor();
});

test('correction and room EQ are real switches', async () => {
  await open();
  const corr = page.locator('#corr-switch');
  assert.equal(await corr.getAttribute('role'), 'switch');
  assert.equal(await corr.isDisabled(), true, 'a profile without a bypass version cannot be bypassed');
  mock.push({ profile: 'listening room' });
  await waitFor(async () => !(await corr.isDisabled()), 'switch enabled');
  await corr.click();
  await waitFor(() => writes('POST /api/profile/bypass').length === 1, 'bypass');
  assert.deepEqual(writes('POST /api/profile/bypass')[0].body, { on: true });
  await waitFor(async () => (await corr.getAttribute('aria-checked')) === 'false', 'correction off');
  assert.match(await page.locator('#corr-note').innerText(), /Bypassed/);
  const eq = page.locator('#eq-switch');
  await eq.click();
  await waitFor(() => writes('POST /api/peq/off').length === 1, 'eq off');
  await waitFor(async () => (await eq.getAttribute('aria-checked')) === 'false', 'eq off shown');
  assert.equal(await page.locator('#eq-curve').getAttribute('data-off'), 'true');
  await eq.click();
  await waitFor(() => writes('POST /api/peq/on').length === 1, 'eq on');
});

test('favourites come first and starred in the pickers; notes on the profile and the set', async () => {
  await open({ opts: { prefs: { favourites: { profile: ['listening room'], eqset: ['flat'] } } } });
  await waitFor(async () => /★/.test(await page.locator('#profile-pick option').first().innerText()), 'star');
  assert.equal(await page.locator('#profile-pick option').first().getAttribute('value'), 'listening room');
  assert.equal(await page.locator('#profile-pick').inputValue(), 'tweeter_protected_allpass', 'the active profile stays selected');
  assert.match(await page.locator('#eq-pick option').first().innerText(), /★ flat/);
  // Notes sit behind an (i) button each, in an overlay, not in the card.
  assert.equal(await page.locator('#profile-notes .notes').isVisible(), false);
  await page.click('#profile-notes-btn');
  assert.equal(await page.locator('#profile-notes .notes[data-kind="profile"]').isVisible(), true);
  await page.keyboard.press('Escape');
  assert.equal(await page.locator('#profile-notes .notes').isVisible(), false);
  await page.click('#set-notes-btn');
  assert.equal(await page.locator('#set-notes .notes[data-kind="eqset"]').getAttribute('data-name'), 'room');
  assert.equal(await page.locator('#set-notes .notes').isVisible(), true);
});

const SWEEPS = [
  { id: 'spkL', name: 'speaker left 1 m', channel: 2, at: '2026-11-11T15:00:00Z', fs: 48000, context: { subject: 'speaker', chain: 'flat' }, analysis: { noiseDb: -60 } },
  { id: 'spkR', name: 'speaker right 1 m', channel: 3, at: '2026-11-11T15:02:00Z', fs: 48000, context: { subject: 'speaker', chain: 'flat' }, analysis: { noiseDb: -60 } },
  { id: 'seatL', name: 'seat L', channel: -1, at: '2026-11-11T15:10:00Z', fs: 48000, context: { subject: 'seat', eqSet: 'off' }, analysis: { noiseDb: -60 } },
  { id: 'seatR', name: 'seat R', channel: -2, at: '2026-11-11T15:11:00Z', fs: 48000, context: { subject: 'seat', eqSet: 'off' }, analysis: { noiseDb: -60 } },
];

test('on a wide screen Sound spans the page: speaker correction beside room EQ, each showing what it does to a measurement', async () => {
  await open({ width: 1440, opts: { measurements: SWEEPS } });
  const snd = await page.locator('.snd-card').boundingBox();
  const out = await page.locator('.out-card').boundingBox();
  assert.ok(Math.abs(snd.width - out.width) < 2, `sound ${snd.width} px wide, outputs ${out.width}`);
  const [a, b] = await page.locator('.snd').evaluateAll((els) => els.map((e) => e.getBoundingClientRect().toJSON()));
  assert.ok(Math.abs(a.y - b.y) < 2 && b.x > a.x + a.width - 1, 'side by side');
  assert.match(await page.locator('#corr-what').innerText(), /speakers themselves/);
  assert.match(await page.locator('#eq-what').innerText(), /room at your seat/);
  // The speaker at 1 m, measured and through the profile playing; the seat, measured and through the unit's EQ.
  await waitFor(async () => (await page.locator('#corr-curve path.with').count()) === 2 && (await page.locator('#eq-curve path.with').count()) === 2, 'curves');
  for (const id of ['#corr-curve', '#eq-curve']) {
    for (const k of ['l.measured', 'r.measured', 'l.with', 'r.with']) assert.ok((await page.locator(`${id} path.${k}`).getAttribute('d')).length > 20, `${id} ${k}`);
    assert.deepEqual(await page.locator(`${id} .ax-x text`).allTextContents(), ['20', '100', '1k', '10k']);
    assert.ok((await page.locator(id).boundingBox()).height >= 140, `${id} tall enough to read`);
  }
  assert.ok(mock.gets.some((g) => /\/api\/measure\/spkL\/detail\?.*profile=tweeter_protected_allpass/.test(g)), 'speaker through the active profile');
  assert.ok(mock.gets.some((g) => /\/api\/measure\/seatR\/detail\?.*eq=unit/.test(g)), 'seat through the unit\'s EQ');
  assert.match(await page.locator('#corr-legend').innerText(), /speaker left 1 m|1 m/);
  assert.equal(writes('POST /api/profile').length + writes('PUT /api/peq').length, 0, 'drawing writes nothing');
  assert.deepEqual(page.errors, []);
});

test('without sweeps the graphs say how to get them', async () => {
  await open({ width: 1440 });
  await waitFor(async () => /Tune › Speaker/.test(await page.locator('#corr-empty').innerText()), 'speaker hint');
  assert.match(await page.locator('#eq-empty').innerText(), /Tune › Room/);
});

test('an input can be renamed from Listen, and back to its usual name', async () => {
  await open();
  assert.equal(await page.locator('[data-source="optical1"] .name').innerText(), 'minidisc');
  await page.click('#rename-open');
  assert.equal(await page.locator('#rename-source').inputValue(), 'optical1', 'the input playing is offered first');
  await page.selectOption('#rename-source', 'optical2');
  await page.fill('#rename-label', 'TV');
  await page.click('#rename-save');
  await waitFor(() => writes('PUT /api/prefs/source-label').length === 1, 'rename');
  assert.deepEqual(writes('PUT /api/prefs/source-label')[0].body, { source: 'optical2', label: 'TV' });
  await waitFor(async () => (await page.locator('[data-source="optical2"] .name').innerText()) === 'TV', 'new name');
  assert.match(await page.locator('[data-source="optical2"] .kind').innerText(), /Optical 2/);
  assert.equal(await page.locator('#rename').isVisible(), false);
  await page.click('#rename-open');
  await page.selectOption('#rename-source', 'optical2');
  await page.click('#rename-clear');
  await waitFor(() => writes('PUT /api/prefs/source-label').length === 2, 'clear');
  assert.deepEqual(writes('PUT /api/prefs/source-label')[1].body, { source: 'optical2', label: null });
});

test('the selected input carries a ring and a check, not colour alone', async () => {
  await open();
  const on = page.locator('[data-source="optical1"]');
  assert.equal(await on.locator('.ico-check').evaluate((e) => getComputedStyle(e).visibility), 'visible');
  assert.equal(await page.locator('[data-source="aes"] .ico-check').evaluate((e) => getComputedStyle(e).visibility), 'hidden');
  assert.notEqual(await on.evaluate((e) => getComputedStyle(e).boxShadow), 'none');
});

test('the outputs summary says what is changed and links to the editor', async () => {
  await open();
  assert.match(await page.locator('#out-summary').innerText(), /2 with a trim, mute, inversion or delay/);
  assert.match(await page.locator('[data-out="0"]').innerText(), /R muted, −1\.5 dB, 1\.00 ms/);
  assert.match(await page.locator('[data-out="2"]').innerText(), /L inverted/);
  assert.equal(await page.locator('.out-card a.btn').getAttribute('href'), 'system.html#outputs-panel');
});

test('during a blind test the sound and outputs are hidden', async () => {
  await open({ state: { blind: true, profile: '', peq: [], masked: ['profile', 'peq'], compare: { id: 'c1', mode: 'blind', baseDb: -30 } } });
  assert.equal(await page.locator('#blind-banner').isVisible(), true);
  assert.equal(await page.locator('#snd-hidden').isVisible(), true);
  assert.equal(await page.locator('#profile-pick').isVisible(), false);
  assert.equal(await page.locator('.out-card').isVisible(), false);
  assert.match(await page.locator('header.shell .chip.prof').innerText(), /Hidden/);
});

for (const width of [390, 1440]) {
  test(`no sideways scroll at ${width} px, and everything that was on the old home page is reachable`, async () => {
    await open({ width });
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'page scrolls sideways');
    for (const sel of ['#vol-up', '#mute', '[data-source="optical1"]', '#corr-switch', '#eq-switch']) {
      const b = await page.locator(sel).boundingBox();
      assert.ok(b.height >= 32 && b.x >= 0 && b.x + b.width <= width, `${sel} ${JSON.stringify(b)}`);
    }
    // Full EQ table, output editors, profile files and unit details live in Library › System.
    assert.equal(await page.locator('a[href="system.html"]').count() > 0, true);
    assert.deepEqual(page.errors, []);
  });
}
