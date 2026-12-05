// Library › Runs (runs.html): the run is the thing browsed — the run, its sweeps by position, the set it made, its
// score (GET /api/runs). Headless Chrome against the mock gateway, with the author's 11 Nov runs (runsFixture).
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, runsFixture } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); ctx = null; mock = null; });

async function open(query = '', { width = 1280, fixture = runsFixture() } = {}) {
  mock = await startMock({}, { measurements: fixture.measurements, runs: fixture.runs, groups: fixture.groups, sets: fixture.sets });
  ctx = await browser.newContext({ viewport: { width, height: 1000 }, timezoneId: 'Europe/London' });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e));
  await page.goto(mock.url + 'runs.html' + query);
  await page.waitForSelector('body[data-ready]');
}

const cards = () => page.locator('#runs .run');
const card = (id) => page.locator(`#runs .run[data-id="${id}"]`);

test('runs are cards, newest first, named by what plus when; IDs and tags only in the details line', async () => {
  await open();
  assert.equal(await cards().count(), 5);
  const labels = await page.locator('#runs .run-label').allInnerTexts();
  assert.deepEqual(labels, ['Seat loop · 11 Nov 19:00', 'Validation · 11 Nov 18:50', 'Auto run · 11 Nov 18:28', 'Speaker run · 11 Nov 14:00', 'Manual run · 10 Nov 21:00']);
  const auto = card('auto-20261111-182810');
  assert.equal(await auto.locator('.run-sum').innerText(), '14 sweeps · 1 position · made B&K · 11 Nov 18:35 · scored 93%');
  assert.match(await auto.locator('summary .run-details').innerText(), /auto-20261111-182810 · tag b6fda34d · group auto 2026-11-11 18:28 · grouped by the names/);
  // The machine names stay out of the label and the summary.
  assert.doesNotMatch(await auto.locator('.run-label').innerText() + await auto.locator('.run-sum').innerText(), /auto 2026|b6fda34d|target B&K 1974 2026/);
  assert.equal(await auto.locator('.run-score').innerText(), '93%');
  // Days head the list.
  assert.deepEqual(await page.locator('#runs .run-day').allInnerTexts(), ['11 Nov', '10 Nov']);
  assert.ok(mock.gets.includes('/api/runs'), JSON.stringify(mock.gets));
  assert.deepEqual(page.errors, []);
});

// A live run stores each side and both speakers together (side LR): its takes show in a column of their own,
// marked L+R, and its score names both beside the sides.
test('both speakers together has its own column of takes and its own score', async () => {
  const fx = runsFixture();
  const at = '2026-11-14T18:48:09Z';
  const sweeps = [['lv-L', 'L', -1], ['lv-R', 'R', -2], ['lv-LR', 'LR', -3]].map(([id, side, channel]) => ({ id, name: id, side, channel, at, purpose: 'validation', subject: 'seat', pos: 1, take: 1, step: '' }));
  fx.measurements.push(...sweeps.map((s) => ({ ...fx.measurements[0], id: s.id, name: s.id, channel: s.channel, at, origin: 'live', context: { purpose: 'validation', subject: 'seat', tag: 'live:s1' } })));
  fx.runs.unshift({ id: 'live-20261114-184809', kind: 'live', label: 'Live music · 14 Nov 18:48', at, end: at, count: 3, positions: 1, inferred: true, inferredFrom: 'time',
    tags: ['live:s1'], groups: [], sweeps, notes: [],
    score: { pct: 80, pass: false, left: { pct: 70, within: 7, of: 10 }, both: { pct: 90, within: 9, of: 10 }, target: { id: 'default', name: 'Default room gain' }, tolerance: '±3 dB 25–500 Hz', run: 'live-20261114-184809', query: 'left=lv-L&right=lv-R&both=lv-LR' } });
  await open('', { fixture: fx });
  const run = card('live-20261114-184809');
  await run.locator('summary').click();
  const row = run.locator('.pos-row').first();
  assert.equal(await row.locator('.pips.lr a').count(), 1);
  assert.equal(await row.locator('.pips.lr .pips-side').innerText(), 'L+R');
  assert.equal(await row.locator('.pips.lr a').getAttribute('href'), 'library.html?id=lv-LR');
  assert.equal(await row.locator('.pips.r a').count(), 1, 'both together is not a right take');
  assert.match(await run.locator('.run-sides').innerText(), /Left 70% \(7 of 10\) · Both \(L\+R\) 90% \(9 of 10\)/);
  assert.deepEqual(page.errors, []);
});

test('a run opens on its positions, then the set it made, then its score', async () => {
  await open();
  const auto = card('auto-20261111-182810');
  await auto.locator('summary').click();
  const rows = auto.locator('.pos-row');
  assert.deepEqual(await auto.locator('.pos-name').allInnerTexts(), ['Pos 1', 'EQ off', 'Target round 1', 'Target round 2', 'Target round 3']);
  // Pos 1: three left takes and three right ones, each a link to that sweep in the Library.
  const first = rows.first();
  assert.equal(await first.locator('.pips.l a').count(), 3);
  assert.equal(await first.locator('.pips.r a').count(), 3);
  assert.equal(await first.locator('.pips.l a').first().getAttribute('href'), 'library.html?id=a00');
  assert.equal(await first.locator('.pips.l a').first().getAttribute('title'), 'Seat · pos 1 · L · take 1 · 11 Nov 18:28');
  // The set: by what plus when, its stored name in the details, opened in the Room EQ editor; linked by time.
  const set = auto.locator('.run-set');
  assert.match(await set.innerText(), /Made B&K · 11 Nov 18:35[\s\S]*target B&K 1974 2026-11-11 18:35[\s\S]*matched by time/);
  assert.equal(await set.locator('a.open-set').getAttribute('href'), 'roomeq.html?set=target+B%26K+1974+2026-11-11+18%3A35');
  // The score: what was checked, per side, and the full report on Validate.
  const sc = auto.locator('.run-scored');
  assert.match(await sc.innerText(), /93% of third octaves within ±3 dB, 25–500 Hz of B&K 1974[\s\S]*Left 93% \(13 of 14\) · Right 93% \(13 of 14\)[\s\S]*Scored by Validation · 11 Nov 18:50/);
  assert.equal(await sc.locator('a.open-validate').getAttribute('href'), 'validate.html?left=vL&right=vR&targetSet=target+B%26K+1974+2026-11-11+18%3A35');
  assert.equal(await auto.locator('a.open-library').getAttribute('href'), 'library.html?id=a00');
  // The address names the run open.
  await page.waitForURL(/run=auto-20261111-182810/);
  assert.deepEqual(page.errors, []);
});

test('speaker runs have no positions: one row of takes per side', async () => {
  await open('?run=speaker-20261111-140000');
  const spk = card('speaker-20261111-140000');
  assert.equal(await spk.locator('details').getAttribute('open'), '');
  assert.deepEqual(await spk.locator('.pos-name').allInnerTexts(), ['Takes']);
  assert.equal(await spk.locator('.run-set').count(), 0);
  assert.equal(await spk.locator('.run-scored').count(), 0);
});

test('the filter chips show one kind, kept in the address; a kind with none says so', async () => {
  await open();
  assert.deepEqual(await page.locator('#kinds button').allInnerTexts(), ['All 5', 'Auto 1', 'Validate 1', 'Speaker 1', 'Loop 1', 'Manual 1']);
  await page.click('#kinds button[data-kind="loop"]');
  await page.waitForFunction(() => document.querySelectorAll('#runs .run:not([hidden])').length === 1);
  assert.equal(await page.locator('#runs .run:not([hidden]) .run-label').innerText(), 'Seat loop · 11 Nov 19:00');
  assert.match(page.url(), /kind=loop/);
  // The loop's takes are seat takes, though stored as speaker sweeps: its note says so.
  await card('loop-20261111-190000').locator('summary').click();
  assert.match(await card('loop-20261111-190000').innerText(), /stored as speaker sweeps/);
  await ctx.close(); mock.close();
  const f = runsFixture();
  f.runs = f.runs.filter((r) => r.kind !== 'manual');
  await open('?kind=manual', { fixture: f });
  assert.equal(await page.locator('#kinds button[aria-pressed="true"]').innerText(), 'Manual 0');
  assert.equal(await page.locator('#runs-empty').isVisible(), true);
});

test('a link from an old Sessions address filters by its tag, with a way back to every run', async () => {
  await open('?tag=b6fda34d');
  assert.ok(mock.gets.includes('/api/runs?tag=b6fda34d'), JSON.stringify(mock.gets));
  assert.equal(await cards().count(), 1);
  assert.match(await page.locator('#runs-filter').innerText(), /tag b6fda34d/);
  await page.click('#runs-filter button');
  await page.waitForFunction(() => document.querySelectorAll('#runs .run').length === 5);
  assert.doesNotMatch(page.url(), /tag=/);
});

test('sessions.html lands here with its query', async () => {
  const f = runsFixture();
  mock = await startMock({}, { measurements: f.measurements, runs: f.runs });
  ctx = await browser.newContext();
  page = await ctx.newPage();
  await page.goto(mock.url + 'sessions.html?tag=b6fda34d');
  await page.waitForURL(/runs\.html\?tag=b6fda34d/);
  await page.waitForSelector('body[data-ready]');
  assert.equal(await cards().count(), 1);
});

test('fits a phone, a run open', async () => {
  await open('?run=auto-20261111-182810', { width: 390 });
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow <= 0, `page scrolls sideways by ${overflow}px`);
  assert.deepEqual(page.errors, []);
});

test('a gateway that cannot list runs says so', async () => {
  mock = await startMock({}, {});
  mock.runsError = 'measurement store unreadable';
  ctx = await browser.newContext();
  page = await ctx.newPage();
  await page.goto(mock.url + 'runs.html');
  await page.waitForSelector('body[data-ready]');
  assert.match(await page.locator('#runs-empty').innerText(), /could not be read: measurement store unreadable/);
});
