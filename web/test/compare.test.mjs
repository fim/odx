// Comparison page: headless Chrome against the mock gateway, at phone size.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, baseState, binomialP } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); });

const seat = (id, name, channel, at) => ({ id, name, channel, at, fs: 48000, levelDb: -32, filter: 'flat', analysis: {} });
const profiles = [
  ...baseState().profiles,
  { name: 'maple_a1_room', hasBypass: true, builtIn: false },
  { name: 'maple_v3_nov8', hasBypass: true, builtIn: false },
  { name: 'maple_v3_micstand', hasBypass: true, builtIn: false },
];

// The listener's stars: two corrections and the room EQ made for them. The first rows of a comparison come from these.
const stars = { favourites: { profile: ['maple_a1_room', 'maple_v3_micstand'], eqset: ['micstand 9 Nov'] } };

async function open({ state = {}, compares, width = 390, sets, prefs = stars } = {}) {
  mock = await startMock({ profiles, profile: 'maple_a1_room', volumeDb: -30, ...state }, {
    prefs,
    sets: sets || [{ name: 'room', bands: [] }, { name: 'micstand 9 Nov', bands: [{ Fc: 39, dB: -8, Q: 4.3, channel: 'L' }] }],
    measurements: [
      seat('seatL', 'seat left (micstand)', -1, '2026-11-09T22:53:54Z'), seat('seatR', 'seat right (micstand)', -2, '2026-11-09T22:54:17Z'),
      seat('oldL', 'seat left (8 Nov)', -1, '2026-11-08T18:40:13Z'), seat('oldR', 'seat right (8 Nov)', -2, '2026-11-08T18:40:13Z'),
      seat('spk', 'speaker left 1 m', 2, '2026-11-10T10:00:00Z'),
    ],
    compares,
  });
  ctx = await browser.newContext({ viewport: { width, height: 844 }, hasTouch: true, isMobile: true });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e));
  await page.goto(mock.url + 'compare.html');
  await page.waitForSelector('body[data-ready]');
}

const writes = (key) => mock.writes.filter((w) => w.key === key);
async function waitFor(fn, what) {
  for (let i = 0; i < 100; i++) {
    if (await fn()) return;
    await page.waitForTimeout(20);
  }
  assert.fail(`timed out waiting for ${what}`);
}

test('setup proposes the starred profiles with the starred EQ and the newest seat sweeps', async () => {
  await open();
  assert.equal(await page.locator('#setup').isVisible(), true);
  assert.equal(await page.locator('#session').isVisible(), false);
  const rows = page.locator('#rows > li');
  assert.equal(await rows.count(), 2);
  assert.equal(await rows.nth(0).locator('[data-field="profile"]').inputValue(), 'maple_a1_room');
  assert.equal(await rows.nth(1).locator('[data-field="profile"]').inputValue(), 'maple_v3_micstand');
  for (const i of [0, 1]) assert.equal(await rows.nth(i).locator('[data-field="eq"]').inputValue(), 'set:micstand 9 Nov');
  assert.equal(await page.locator('#seat-left').inputValue(), 'seatL');
  assert.equal(await page.locator('#seat-right').inputValue(), 'seatR');
  // The seat lists offer whole-side sweeps only.
  assert.deepEqual(await page.locator('#seat-left option').evaluateAll((os) => os.map((o) => o.value)), ['seatL', 'oldL']);
  assert.deepEqual(page.errors, []);
});

test('with nothing starred, setup proposes the unit\'s first two profiles of the user\'s, each with its own EQ', async () => {
  await open({ prefs: {} });
  const rows = page.locator('#rows > li');
  assert.equal(await rows.count(), 2);
  assert.equal(await rows.nth(0).locator('[data-field="profile"]').inputValue(), 'listening room');
  assert.equal(await rows.nth(1).locator('[data-field="profile"]').inputValue(), 'maple_a1_room');
  for (const i of [0, 1]) assert.equal(await rows.nth(i).locator('[data-field="eq"]').inputValue(), 'stored');
  assert.deepEqual(page.errors, []);
});

test('a labelled comparison: offsets shown, one tap switches, the base volume and trims work', async () => {
  await open();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  const [create] = writes('POST /api/compare');
  assert.deepEqual(create.body, {
    mode: 'ab', seat: { left: 'seatL', right: 'seatR' },
    contenders: [{ profile: 'maple_a1_room', eq: 'micstand 9 Nov' }, { profile: 'maple_v3_micstand', eq: 'micstand 9 Nov' }],
  });
  const keyA = page.locator('[data-label="A"] .cmp-key');
  const keyB = page.locator('[data-label="B"] .cmp-key');
  assert.match(await keyA.innerText(), /maple a1 room/);
  assert.match(await page.locator('[data-label="A"]').innerText(), /−0\.6 dB/);
  assert.match(await page.locator('[data-label="B"]').innerText(), /0\.0 dB/);
  await keyB.tap();
  await waitFor(async () => (await keyB.getAttribute('aria-pressed')) === 'true', 'B lit');
  assert.deepEqual(writes('POST /api/compare/c1/select').at(-1).body, { label: 'B' });
  assert.equal(await keyA.getAttribute('aria-pressed'), 'false');
  assert.match(await page.locator('#now').innerText(), /B/);
  // Base volume: the listener's level, kept across switches.
  assert.match(await page.locator('#base').innerText(), /−30\.0/);
  await page.locator('#base-up').tap();
  await waitFor(async () => /−29\.0/.test(await page.locator('#base').innerText()), 'base −29');
  assert.deepEqual(writes('POST /api/volume').at(-1).body, { delta: 1 });
  // A manual trim on A.
  await page.locator('[data-label="A"] [data-trim="-0.5"]').tap();
  await waitFor(async () => writes('POST /api/compare/c1/trim').length === 1, 'trim');
  assert.deepEqual(writes('POST /api/compare/c1/trim')[0].body, { label: 'A', db: -0.5 });
  await waitFor(async () => /−1\.1 dB/.test(await page.locator('[data-label="A"]').innerText()), 'A offset with trim');
  assert.deepEqual(page.errors, []);
});

test('blind: neutral numbers and nothing that tells them apart until the reveal', async () => {
  await open();
  await page.locator('[data-mode="blind"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  assert.equal(writes('POST /api/compare')[0].body.mode, 'blind');
  const text = await page.locator('#session').innerText();
  assert.doesNotMatch(text, /maple|micstand|offset|−0\.6/i);
  assert.deepEqual(await page.locator('.cmp-key .cmp-label').allInnerTexts(), ['1', '2']);
  assert.equal(await page.locator('#end').innerText(), 'End and reveal');
  await page.locator('[data-label="1"] .cmp-key').tap();
  await waitFor(async () => (await page.locator('[data-label="1"] .cmp-key').getAttribute('aria-pressed')) === 'true', '1 lit');
  await page.locator('[data-label="2"] [data-rate="4"]').tap();
  await waitFor(async () => writes('POST /api/compare/c1/rate').length === 1, 'rating');
  assert.deepEqual(writes('POST /api/compare/c1/rate')[0].body, { label: '2', rating: 4 });
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').tap();
  await page.waitForSelector('#results:not([hidden])');
  // The mock's blind order is reversed: 1 was ours, 2 theirs.
  const reveal = await page.locator('#results').innerText();
  assert.match(reveal, /1[\s\S]*maple v3 micstand[\s\S]*2[\s\S]*maple a1 room/);
  assert.match(reveal, /4 of 5|rated 4|★★★★/);
  assert.deepEqual(page.errors, []);
});

test('ABX: trials with free switching, answers, then the score with its p-value and every trial', async () => {
  await open();
  await page.locator('[data-mode="abx"]').click();
  await page.locator('#trials').fill('5');
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  assert.equal(writes('POST /api/compare')[0].body.trials, 5);
  assert.deepEqual(await page.locator('.cmp-key .cmp-label').allInnerTexts(), ['A', 'B', 'X']);
  assert.equal(await page.locator('.pip').count(), 5);
  assert.match(await page.locator('#trial').innerText(), /Trial 1 of 5/);
  const answers = ['A', 'B', 'A', 'A', 'B']; // the mock's X: A B B A B, so trial 3 is wrong
  for (const [n, a] of answers.entries()) {
    await page.locator('[data-label="X"] .cmp-key').tap();
    await waitFor(async () => writes('POST /api/compare/c1/select').length === n + 1, 'X selected');
    await page.locator(`[data-answer="${a}"]`).tap();
    await waitFor(async () => writes('POST /api/compare/c1/answer').length === n + 1, `answer ${n + 1}`);
  }
  await page.waitForSelector('#results:not([hidden])');
  const res = await page.locator('#results').innerText();
  assert.match(res, /4 of 5/);
  assert.match(res, new RegExp(`p = ${binomialP(4, 5).toFixed(3)}`));
  assert.equal(await page.locator('#results .trial').count(), 5);
  assert.deepEqual(page.errors, []);
});

test('a comparison already running is resumed, and a refused switch says why', async () => {
  await open({ compares: [] });
  // Start one from outside the page (the CLI), then reload.
  await page.evaluate(() => fetch('/api/compare', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ mode: 'ab', contenders: [{ profile: 'maple_a1_room' }, { profile: 'maple_v3_nov8' }] }) }));
  await page.reload();
  await page.waitForSelector('body[data-ready]');
  assert.equal(await page.locator('#session').isVisible(), true);
  mock.replies['POST /api/compare/c1/select'] = { status: 422, body: { error: 'unit: volume above the configured ceiling: this match needs Master at -8.0 dB, above the ceiling of -10.0 dB; turn the volume down by 2.0 dB and switch again' } };
  await page.locator('[data-label="A"] .cmp-key').tap();
  await page.waitForSelector('#notice:not([hidden])');
  assert.match(await page.locator('#notice').innerText(), /turn the volume down by 2\.0 dB/);
  assert.equal(await page.locator('[data-label="A"] .cmp-key').getAttribute('aria-pressed'), 'false');
  // Abandon goes back to setup.
  page.once('dialog', (d) => d.accept());
  await page.locator('#abandon').tap();
  await page.waitForSelector('#setup:not([hidden])');
  assert.equal(writes('DELETE /api/compare/c1').length, 1);
});

test('Library › Sound & unit links here and masks itself during a blind test', async () => {
  mock = await startMock({ profile: '', peq: [], blind: true, masked: ['profile', 'peq'], compare: { id: 'c1', mode: 'blind', baseDb: -30 } });
  ctx = await browser.newContext({ viewport: { width: 390, height: 844 } });
  page = await ctx.newPage();
  await page.goto(mock.url + 'sound.html');
  await page.waitForSelector('[data-ready]');
  assert.equal(await page.locator('#compare-link').getAttribute('href'), 'compare.html');
  assert.equal(await page.locator('#blind-banner').isVisible(), true);
  assert.equal(await page.locator('#blind-banner a').getAttribute('href'), 'compare.html');
  assert.equal(await page.locator('#profile-rows .row').count(), 0);
  assert.equal(await page.locator('#bands-h').isVisible(), false);
  assert.equal(await page.locator('#outputs-h').isVisible(), false);
  // The end of the test brings everything back.
  mock.push({ blind: false, masked: undefined, compare: undefined, profile: 'tweeter_protected_allpass', peq: [{ Fc: 120, dB: -3, Q: 2 }] });
  await page.waitForFunction(() => document.querySelector('#blind-banner').hidden);
  assert.equal(await page.locator('#bands-h').isVisible(), true);
  await page.waitForFunction(() => /Playing/.test(document.querySelector('#profile-rows .row[data-key="tweeter_protected_allpass"]')?.innerText || ''));
});

test('measure a contender: it plays first, then the Measure page opens tagged with the comparison', async () => {
  await open();
  await page.locator('[data-mode="blind"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  const popup = ctx.waitForEvent('page');
  await page.locator('[data-label="2"] [data-measure]').tap();
  const rec = await popup;
  await rec.waitForURL(/measure\.html/);
  const u = new URL(rec.url());
  assert.equal(u.searchParams.get('tag'), 'c1');
  assert.equal(u.searchParams.get('purpose'), 'validation');
  assert.deepEqual(writes('POST /api/compare/c1/select').at(-1).body, { label: '2' });
  assert.equal(await page.locator('[data-label="2"] .cmp-key').getAttribute('aria-pressed'), 'true');
  // Nothing on the page says which contender 2 is.
  assert.doesNotMatch(await page.locator('#session').innerText(), /maple/);
  // After the reveal, the measurements taken during it are one tap away.
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').tap();
  await page.waitForSelector('#results:not([hidden])');
  assert.equal(await page.locator('#review').getAttribute('href'), 'sessions.html?tag=c1');
  assert.deepEqual(page.errors, []);
});

test('a refused switch does not open the microphone page', async () => {
  await open();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  mock.replies['POST /api/compare/c1/select'] = { status: 422, body: { error: 'unit: volume above the configured ceiling: too loud' } };
  const before = ctx.pages().length;
  await page.locator('[data-label="A"] [data-measure]').tap();
  await page.waitForSelector('#notice:not([hidden])');
  await page.waitForTimeout(200);
  assert.equal(ctx.pages().length, before);
});

test('the page names what is playing now: profile, bypass and the EQ set', async () => {
  await open({ state: { profile: 'maple_v3_micstand', bypassed: false, peq: [{ Fc: 39, dB: -8, Q: 4.3, channel: 'L' }] } });
  await waitFor(async () => /maple v3 micstand/.test(await page.locator('#unit-now').innerText()), 'now playing');
  const now = await page.locator('#unit-now').innerText();
  assert.match(now, /maple v3 micstand/); // one display name per profile
  assert.match(now, /micstand 9 Nov/);
  // A change from anywhere (the remote, another phone) shows up live.
  mock.push({ bypassed: true, peq: [{ Fc: 50, dB: -2, Q: 1, channel: 'R' }] });
  await waitFor(async () => /bypass/i.test(await page.locator('#unit-now').innerText()), 'bypass shown');
  assert.match(await page.locator('#unit-now').innerText(), /custom/i);
  mock.push({ bypassed: false, peq: [], peqOff: true });
  await waitFor(async () => /EQ off/i.test(await page.locator('#unit-now').innerText()), 'EQ off shown');
});

test('during a blind test the now-playing line gives nothing away', async () => {
  await open();
  mock.push({ blind: true, profile: '', peq: [], masked: ['profile', 'bypassed', 'peq', 'peqOff'], compare: { id: 'c1', mode: 'blind' } });
  await waitFor(async () => /hidden/i.test(await page.locator('#unit-now').innerText()), 'hidden shown');
  const now = await page.locator('#unit-now').innerText();
  assert.doesNotMatch(now, /maple|micstand|room/i);
});

test('"Add what is playing" adds a contender set to the current profile, bypass and EQ set', async () => {
  await open({ state: { profile: 'maple_v3_micstand', bypassed: true, peq: [{ Fc: 39, dB: -8, Q: 4.3, channel: 'L' }] } });
  await page.click('#add-now');
  const row = page.locator('#rows > li').last();
  assert.equal(await row.locator('[data-field="profile"]').inputValue(), 'maple_v3_micstand');
  assert.equal(await row.locator('[data-field="bypass"]').getAttribute('aria-pressed'), 'true');
  assert.equal(await row.locator('[data-field="eq"]').inputValue(), 'set:micstand 9 Nov');
});

test('the level match and the seat sweeps it comes from are shown before starting', async () => {
  await open();
  // The mock predicts DEQX's room correction 0.6 dB louder than ours: it is turned down, ours is the quietest.
  await waitFor(async () => /−0\.6 dB/.test(await page.locator('#rows > li').nth(0).innerText()), 'A offset');
  assert.match(await page.locator('#rows > li').nth(0).innerText(), /turned down/);
  assert.match(await page.locator('#rows > li').nth(1).innerText(), /0\.0 dB\s*quietest/);
  assert.match(await page.locator('#seat-source').innerText(), /seat left \(micstand\) \/ seat right \(micstand\) · 9 Nov, \d\d:53/);
  const pv = writes('POST /api/compare/preview').at(-1);
  assert.deepEqual(pv.body.seat, { left: 'seatL', right: 'seatR' });
  // Changing the seat sweeps predicts again from them.
  await page.click('#seat-change');
  await page.selectOption('#seat-left', 'oldL');
  await waitFor(() => writes('POST /api/compare/preview').at(-1).body.seat.left === 'oldL', 'preview from the other sweep');
  assert.match(await page.locator('#seat-source').innerText(), /8 Nov/);
  // Nothing is playing or switched by a preview.
  assert.equal(writes('POST /api/compare').length, 0);
  assert.deepEqual(page.errors, []);
});

test('keys switch: A and B, Space back to the one before; blind uses the numbers, ABX adds X', async () => {
  await open({ width: 1280 });
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.keyboard.press('b');
  await waitFor(async () => (await page.locator('[data-label="B"] .cmp-key').getAttribute('aria-pressed')) === 'true', 'B by key');
  await page.keyboard.press('a');
  await waitFor(async () => (await page.locator('[data-label="A"] .cmp-key').getAttribute('aria-pressed')) === 'true', 'A by key');
  await page.keyboard.press(' ');
  await waitFor(async () => (await page.locator('[data-label="B"] .cmp-key').getAttribute('aria-pressed')) === 'true', 'Space back to B');
  assert.deepEqual(writes('POST /api/compare/c1/select').map((w) => w.body.label), ['B', 'A', 'B']);
  assert.equal(await page.locator('[data-label="A"] .cmp-key').getAttribute('aria-keyshortcuts'), 'A');
  // The session log lists what was played.
  assert.match(await page.locator('#runlog').innerText(), /Played B[\s\S]*Played A[\s\S]*Played B/);
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').click();
  await page.waitForSelector('#results:not([hidden])');
  await page.locator('#again').click();
  await page.waitForSelector('#setup:not([hidden])');
  await page.locator('[data-mode="blind"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.keyboard.press('2');
  await waitFor(async () => (await page.locator('[data-label="2"] .cmp-key').getAttribute('aria-pressed')) === 'true', '2 by key');
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').click();
  await page.waitForSelector('#results:not([hidden])');
  await page.locator('#again').click();
  await page.waitForSelector('#setup:not([hidden])');
  await page.locator('[data-mode="abx"]').click();
  await page.locator('#trials').fill('5');
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.keyboard.press('x');
  await waitFor(async () => (await page.locator('[data-label="X"] .cmp-key').getAttribute('aria-pressed')) === 'true', 'X by key');
  assert.deepEqual(page.errors, []);
});

test('the ABX result and earlier results carry the p-value', async () => {
  await open({ width: 1280 });
  await page.locator('[data-mode="abx"]').click();
  await page.locator('#trials').fill('5');
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  for (const [n, a] of ['A', 'B', 'A', 'A', 'B'].entries()) {
    await page.locator(`[data-answer="${a}"]`).click();
    await waitFor(async () => writes('POST /api/compare/c1/answer').length === n + 1, `answer ${n + 1}`);
    if (n < 4) await waitFor(async () => new RegExp(`Trial ${n + 1}: X is ${a}`).test(await page.locator('#runlog').innerText()), `trial ${n + 1} logged`);
  }
  await page.waitForSelector('#results:not([hidden])');
  assert.match(await page.locator('#verdict').innerText(), new RegExp(`p = ${binomialP(4, 5).toFixed(3)}`));
  await page.locator('#again').click();
  await page.waitForSelector('#history:not([hidden])');
  const row = await page.locator('#history-list tr').first().innerText();
  assert.match(row, /ABX test/);
  assert.match(row, new RegExp(`4 of 5, p = ${binomialP(4, 5).toFixed(3)}`));
});

test('a labelled comparison ends with "End comparison": there is nothing to reveal', async () => {
  await open();
  await page.locator('#start').tap();
  await page.waitForSelector('#session:not([hidden])');
  assert.equal(await page.locator('#end').innerText(), 'End comparison');
});

test('a comparison the gateway ended because nobody touched it says so', async () => {
  await open();
  await page.locator('#start').tap();
  await page.waitForSelector('#session:not([hidden])');
  // The gateway ends it by itself (an hour without a switch): the page follows the state and shows the results.
  const c = mock.compares.find((x) => x.active);
  c.active = false;
  c.endedIdle = true;
  mock.push({ compare: undefined });
  await page.waitForSelector('#results:not([hidden])');
  assert.match(await page.locator('#verdict').innerText(), /ended by itself/);
  assert.deepEqual(page.errors, []);
});

test('number keys pick by position in a labelled comparison, letters in a blind one', async () => {
  await open({ width: 1280 });
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.keyboard.press('2');
  await waitFor(async () => (await page.locator('[data-label="B"] .cmp-key').getAttribute('aria-pressed')) === 'true', '2 plays B');
  await page.keyboard.press('1');
  await waitFor(async () => (await page.locator('[data-label="A"] .cmp-key').getAttribute('aria-pressed')) === 'true', '1 plays A');
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').click();
  await page.waitForSelector('#results:not([hidden])');
  await page.locator('#again').click();
  await page.waitForSelector('#setup:not([hidden])');
  await page.locator('[data-mode="blind"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.keyboard.press('b');
  await waitFor(async () => (await page.locator('[data-label="2"] .cmp-key').getAttribute('aria-pressed')) === 'true', 'B plays 2');
});

test('a blind test the gateway lost: the results so far, and starting again with the same options', async () => {
  await open();
  await page.locator('[data-mode="blind"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.locator('[data-label="1"] .cmp-key').tap();
  await waitFor(async () => (await page.locator('[data-label="1"] .cmp-key').getAttribute('aria-pressed')) === 'true', '1 lit');
  await page.locator('[data-label="2"] [data-rate="4"]').tap();
  await waitFor(async () => writes('POST /api/compare/c1/rate').length === 1, 'rating');
  // The gateway restarts without its comparisons; the next tap finds none.
  mock.compares.length = 0;
  await page.locator('[data-label="2"] .cmp-key').tap();
  await page.waitForSelector('#lost:not([hidden])');
  assert.equal(await page.locator('#session').isVisible(), false);
  assert.equal(await page.locator('#notice').isVisible(), false, 'no raw error');
  const text = await page.locator('#lost').innerText();
  assert.match(text, /lost when the gateway restarted; its results so far/);
  assert.match(text, /2: rated 4 of 5/);
  assert.match(text, /which number was which/i);
  assert.match(text, /Played 1/); // the session log
  assert.doesNotMatch(text, /maple|micstand/i, 'the options of a blind test stay unnamed');
  await page.locator('#restart').tap();
  await page.waitForSelector('#session:not([hidden])');
  const [first, again] = writes('POST /api/compare');
  assert.deepEqual(again.body, first.body);
  assert.equal(await page.locator('#lost').isVisible(), false);
  assert.deepEqual(await page.locator('.cmp-key .cmp-label').allInnerTexts(), ['1', '2']);
  assert.equal(await page.locator('#runlog li').count(), 0, 'a new session log');
  assert.deepEqual(page.errors, []);
});

test('an ABX test the gateway lost says how far it got, and starts again with the same trials', async () => {
  await open();
  await page.locator('[data-mode="abx"]').click();
  await page.locator('#trials').fill('5');
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  for (const [n, a] of ['A', 'B'].entries()) {
    await page.locator(`[data-answer="${a}"]`).tap();
    await waitFor(async () => writes('POST /api/compare/c1/answer').length === n + 1, `answer ${n + 1}`);
  }
  await waitFor(async () => /Trial 3 of 5/.test(await page.locator('#trial').innerText()), 'trial 3');
  mock.compares.length = 0;
  await page.locator('[data-answer="A"]').tap();
  await page.waitForSelector('#lost:not([hidden])');
  const text = await page.locator('#lost').innerText();
  assert.match(text, /2 of 5 trials answered/);
  assert.match(text, /Trial 2: X is B/);
  assert.equal(await page.locator('#notice').isVisible(), false);
  await page.locator('#restart').tap();
  await page.waitForSelector('#session:not([hidden])');
  const [first, again] = writes('POST /api/compare');
  assert.deepEqual(again.body, first.body);
  assert.equal(again.body.trials, 5);
  assert.deepEqual(page.errors, []);
});

test('a comparison lost while the page was reloaded or idle: the gateway coming back without it is noticed', async () => {
  await open();
  await page.locator('[data-mode="blind"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.reload();
  await page.waitForSelector('body[data-ready]');
  await page.waitForSelector('#session:not([hidden])');
  mock.restartLosingCompares();
  await page.waitForSelector('#lost:not([hidden])');
  assert.match(await page.locator('#lost').innerText(), /Nothing was rated yet/);
  // The options were kept by the page that started it, so a blind test can be started again after a reload.
  await page.locator('#restart').tap();
  await page.waitForSelector('#session:not([hidden])');
  const [first, again] = writes('POST /api/compare');
  assert.deepEqual(again.body, first.body);
  // Or set up a new one instead.
  mock.restartLosingCompares();
  await page.waitForSelector('#lost:not([hidden])');
  await page.locator('#lost-new').tap();
  await page.waitForSelector('#setup:not([hidden])');
  assert.equal(await page.locator('#lost').isVisible(), false);
  assert.deepEqual(page.errors, []);
});

test('a lost comparison started elsewhere offers a new setup; a labelled one lists its ratings by name', async () => {
  await open({ compares: [] });
  await page.evaluate(() => fetch('/api/compare', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ mode: 'blind', contenders: [{ profile: 'maple_a1_room' }, { profile: 'maple_v3_nov8' }] }) }));
  await page.reload(); // started elsewhere (the CLI): this page never saw a blind test's options
  await page.waitForSelector('#session:not([hidden])');
  mock.compares.length = 0;
  await page.locator('[data-label="1"] .cmp-key').tap();
  await page.waitForSelector('#lost:not([hidden])');
  assert.equal(await page.locator('#restart').isVisible(), false);
  assert.match(await page.locator('#lost').innerText(), /set it up again/i);
  await page.locator('#lost-new').tap();
  await page.waitForSelector('#setup:not([hidden])');

  await page.locator('[data-mode="ab"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.evaluate(() => fetch('/api/compare/c1/rate', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ label: 'B', rating: 5 }) }));
  await page.locator('[data-label="A"] .cmp-key').tap();
  await waitFor(async () => (await page.locator('[data-label="A"] .cmp-key').getAttribute('aria-pressed')) === 'true', 'A lit');
  mock.compares.length = 0;
  await page.locator('[data-label="A"] [data-trim="-0.5"]').tap();
  await page.waitForSelector('#lost:not([hidden])');
  assert.match(await page.locator('#lost').innerText(), /maple v3 micstand.*rated 5 of 5/i);
  assert.equal(await page.locator('#restart').isVisible(), true);
  assert.deepEqual(page.errors, []);
});

// ---- what to expect: the predicted curves ----

const caption = (root = '#expect') => page.locator(`${root} .cmp-expect-caption`).innerText();

test('the preview draws what to expect: each option at the seat, B minus A, and a caption in words', async () => {
  await open();
  await page.waitForSelector('#expect:not([hidden]) svg.cmp-levels path');
  assert.equal(await page.locator('#expect svg.cmp-levels path').count(), 2);
  assert.equal(await page.locator('#expect svg.cmp-delta path').count(), 1);
  assert.match(await page.locator('#expect svg.cmp-delta').innerHTML(), /class="g-zero"/);
  // The mock gives DEQX's room correction (A) +4 dB below 120 Hz and turns it down 0.61 dB to match B.
  assert.equal(await caption(), 'B has 3.4 dB less bass (below 120 Hz), 0.6 dB more midrange and 0.6 dB more treble (above 3 kHz) than A, at matched loudness.');
  assert.match(await page.locator('#expect .plot-legend').innerText(), /A[\s\S]*maple a1 room[\s\S]*B[\s\S]*maple v3 micstand/);
  // A change of option draws again: the same profile twice sounds the same.
  for (const i of [0, 1]) await page.locator('#rows > li').nth(i).locator('[data-field="profile"]').selectOption('maple_v3_nov8');
  await waitFor(async () => /within 0\.2 dB/.test(await caption()), 'the caption after the change');
  // Nothing scrolls sideways at phone width.
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  assert.deepEqual(page.errors, []);
});

test('"The change only" shows the filters without the room; the delta and caption follow', async () => {
  await open();
  await page.waitForSelector('#expect:not([hidden]) svg.cmp-levels path');
  const seatPath = await page.locator('#expect svg.cmp-levels path').first().getAttribute('d');
  const seg = page.locator('#expect [data-view]');
  assert.deepEqual(await seg.allInnerTexts(), ['At the seat', 'The change only']);
  assert.equal(await seg.nth(0).getAttribute('aria-pressed'), 'true');
  await seg.nth(1).click();
  assert.equal(await seg.nth(1).getAttribute('aria-pressed'), 'true');
  assert.equal(await seg.nth(0).getAttribute('aria-pressed'), 'false');
  assert.notEqual(await page.locator('#expect svg.cmp-levels path').first().getAttribute('d'), seatPath);
  assert.match(await caption(), /^B has 3\.4 dB less bass/);
  await seg.nth(0).click();
  assert.equal(await page.locator('#expect svg.cmp-levels path').first().getAttribute('d'), seatPath);
  assert.deepEqual(page.errors, []);
});

test('a labelled comparison shows its curves while it runs and in its results', async () => {
  await open();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.waitForSelector('#session-expect:not([hidden]) svg.cmp-levels path');
  assert.match(await caption('#session-expect'), /^B has 3\.4 dB less bass/);
  // A trim moves B: the curves are drawn again at the new offset (B +0.5 dB, A −0.61 dB).
  await page.locator('[data-label="B"] [data-trim="0.5"]').tap();
  await waitFor(async () => /^B has 2\.9 dB less bass \(below 120 Hz\), 1\.1 dB more midrange/.test(await caption('#session-expect')), 'the caption after the trim');
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').tap();
  await page.waitForSelector('#results-expect:not([hidden]) svg.cmp-levels path');
  assert.deepEqual(page.errors, []);
});

test('three options: all drawn in their colours, each against a reference the listener picks', async () => {
  await open();
  await page.waitForSelector('#expect:not([hidden]) svg.cmp-levels path');
  await page.locator('#add-row').click(); // C: what is playing, DEQX's room correction with its own EQ
  await waitFor(async () => (await page.locator('#expect svg.cmp-levels path').count()) === 3, 'three curves');
  assert.deepEqual(await page.locator('#expect svg.cmp-levels path').evaluateAll((ps) => ps.map((p) => p.getAttribute('data-series'))), ['A', 'B', 'C']);
  assert.equal(new Set(await page.locator('#expect svg.cmp-levels path').evaluateAll((ps) => ps.map((p) => p.getAttribute('stroke')))).size, 3);
  const refs = page.locator('#expect [data-ref]');
  assert.deepEqual(await refs.allInnerTexts(), ['A', 'B', 'C']);
  assert.equal(await refs.nth(0).getAttribute('aria-pressed'), 'true');
  // Against A: B and C, one line each (C is A's profile, 0.02 dB apart once matched).
  assert.deepEqual(await page.locator('#expect svg.cmp-delta path').evaluateAll((ps) => ps.map((p) => p.getAttribute('data-series'))), ['B', 'C']);
  let lines = (await caption()).split('\n');
  assert.equal(lines.length, 2);
  assert.match(lines[0], /^B has 3\.4 dB less bass .* than A/);
  assert.match(lines[1], /^C and A are within 0\.2 dB/);
  // Against B: A and C, each in its own colour.
  await refs.nth(1).click();
  assert.equal(await refs.nth(1).getAttribute('aria-pressed'), 'true');
  assert.deepEqual(await page.locator('#expect svg.cmp-delta path').evaluateAll((ps) => ps.map((p) => p.getAttribute('data-series'))), ['A', 'C']);
  const colourOf = async (sel, s) => page.locator(`${sel} path[data-series="${s}"]`).getAttribute('stroke');
  assert.equal(await colourOf('#expect svg.cmp-delta', 'C'), await colourOf('#expect svg.cmp-levels', 'C'));
  lines = (await caption()).split('\n');
  assert.match(lines[0], /^A has 3\.4 dB more bass \(below 120 Hz\), 0\.6 dB less midrange .* than B/);
  assert.match(lines[1], /^C has 3\.4 dB more bass \(below 120 Hz\), 0\.6 dB less midrange .* than B/);
  assert.match(await page.locator('#expect .cmp-delta-title').innerText(), /− B/);
  assert.deepEqual(page.errors, []);
});

test('a blind test draws no curves until the reveal, then under its numbers', async () => {
  await open();
  await page.waitForSelector('#expect:not([hidden]) svg.cmp-levels path');
  await page.locator('[data-mode="blind"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  await page.waitForTimeout(150);
  assert.equal(await page.locator('#session-expect').isVisible(), false);
  assert.equal(await page.locator('#session svg.cmp-levels path').count(), 0);
  assert.deepEqual(mock.curvesAsked, [], 'the page never asks for a running blind test\'s curves');
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').tap();
  await page.waitForSelector('#results-expect:not([hidden]) svg.cmp-levels path');
  assert.deepEqual(mock.curvesAsked, ['c1']);
  // The mock's blind order is reversed: 1 is ours (B in the setup), 2 is theirs.
  assert.match(await caption('#results-expect'), /^2 has 3\.4 dB more bass \(below 120 Hz\)[\s\S]* than 1/);
  assert.deepEqual(page.errors, []);
});

// ---- the listener's preference, and set names as people read them (2026-11-12) ----

test('a labelled comparison records which option the listener prefers, with optional ratings, in the log, results and history', async () => {
  await open({ width: 1280 });
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  // Ratings are offered in a labelled comparison too, and a preference: one of the options, or none.
  assert.equal(await page.locator('[data-label="A"] [data-rate]').count(), 5);
  const prefs = page.locator('#prefer [data-prefer]');
  assert.deepEqual(await prefs.allInnerTexts(), ['I prefer A', 'I prefer B', 'No preference']);
  await page.locator('#prefer [data-prefer="B"]').click();
  await waitFor(async () => writes('POST /api/compare/c1/prefer').length === 1, 'the preference');
  assert.deepEqual(writes('POST /api/compare/c1/prefer')[0].body, { label: 'B' });
  await waitFor(async () => (await page.locator('#prefer [data-prefer="B"]').getAttribute('aria-pressed')) === 'true', 'B pressed');
  assert.match(await page.locator('#runlog').innerText(), /You prefer B/);
  // A second tap takes it back.
  await page.locator('#prefer [data-prefer="B"]').click();
  await waitFor(async () => writes('POST /api/compare/c1/prefer').length === 2, 'taken back');
  assert.deepEqual(writes('POST /api/compare/c1/prefer')[1].body, { label: '' });
  await page.locator('#prefer [data-prefer="B"]').click();
  await page.locator('[data-label="A"] [data-rate="3"]').click();
  await waitFor(async () => writes('POST /api/compare/c1/rate').length === 1, 'the rating');
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').click();
  await page.waitForSelector('#results:not([hidden])');
  assert.match(await page.locator('#verdict').innerText(), /You preferred B: maple v3 micstand/);
  assert.match(await page.locator('#reveal').innerText(), /rated 3 of 5/);
  await page.locator('#again').click();
  await page.waitForSelector('#history:not([hidden])');
  assert.match(await page.locator('#history-list tr').first().innerText(), /Preferred B \(maple v3 micstand\)/);
  assert.deepEqual(page.errors, []);
});

test('a labelled comparison ended without a preference asks for one in its results, and the history says none', async () => {
  await open();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow <= 0, `the session scrolls sideways by ${overflow}px at 390 px`);
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').click();
  await page.waitForSelector('#results:not([hidden])');
  const box = page.locator('#results-prefer');
  assert.equal(await box.isVisible(), true);
  await box.locator('[data-prefer="none"]').click();
  await waitFor(async () => writes('POST /api/compare/c1/prefer').length === 1, 'the preference');
  assert.deepEqual(writes('POST /api/compare/c1/prefer')[0].body, { label: 'none' });
  await waitFor(async () => /No preference/.test(await page.locator('#verdict').innerText()), 'shown');
  await page.locator('#again').click();
  await page.waitForSelector('#history:not([hidden])');
  assert.match(await page.locator('#history-list tr').first().innerText(), /No preference/);
});

test('a blind comparison offers its ratings but no preference; ABX neither', async () => {
  await open();
  await page.locator('[data-mode="blind"]').click();
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  assert.equal(await page.locator('#prefer').isVisible(), false);
  assert.equal(await page.locator('[data-label="1"] [data-rate]').count(), 5);
});

test('EQ sets are named by what plus when everywhere: the pickers, the pads, the curves and the history', async () => {
  const harman = { name: 'target Harman-like 2026-11-11 18:21', bands: [{ Fc: 50, dB: -4, Q: 3 }], target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)' } };
  await open({ width: 1280, sets: [{ name: 'room', bands: [] }, harman] });
  const eqOpts = await page.locator('#rows > li').first().locator('[data-field="eq"] option').allInnerTexts();
  assert.ok(eqOpts.some((t) => /Harman · 11 Nov 18:21/.test(t)), eqOpts.join(' | '));
  assert.ok(!eqOpts.some((t) => /target Harman-like/.test(t)), 'the stored name is not the label');
  await page.locator('#rows > li').first().locator('[data-field="eq"]').selectOption(`set:${harman.name}`);
  await page.locator('#start').click();
  await page.waitForSelector('#session:not([hidden])');
  assert.match(await page.locator('[data-label="A"] .cmp-key').innerText(), /maple a1 room, Harman · 11 Nov 18:21/);
  page.once('dialog', (d) => d.accept());
  await page.locator('#end').click();
  await page.waitForSelector('#results:not([hidden])');
  await page.locator('#again').click();
  await page.waitForSelector('#history:not([hidden])');
  assert.match(await page.locator('#history-list tr').first().innerText(), /Harman · 11 Nov 18:21/);
  assert.deepEqual(page.errors, []);
});
