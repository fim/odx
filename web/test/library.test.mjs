// Library › Measurements (library.html): headless Chrome against the mock gateway. The analysis views ported from the
// old Measurements page (analysis.html), and managing the measurements: sessions, filters, rename, archive, delete,
// bulk export, Retake.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { execFileSync } from 'node:child_process';
import { chromium } from 'playwright-core';
import { startMock, analysisMeasurements, contextMeasurements, runsFixture } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); ctx = null; mock = null; });

async function open({ width = 1200, height = 900, measurements = analysisMeasurements(), colorScheme = 'dark', query = '', state = {}, opts = {} } = {}) {
  mock = await startMock(state, { measurements, ...opts });
  ctx = await browser.newContext({ viewport: { width, height }, timezoneId: 'Europe/London', colorScheme, acceptDownloads: true });
  page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', (e) => errors.push(e));
  page.errors = errors;
  await page.goto(mock.url + 'library.html' + query);
  await page.waitForSelector('body[data-ready]');
}

const plotted = (view, rows) => page.waitForFunction(([v, r]) => {
  const c = document.querySelector('#screen');
  return c.dataset.view === v && (r === undefined || c.dataset.rows === String(r)) && document.querySelector('#screen-msg').hidden;
}, [view, rows]);
const lastGet = (re) => [...mock.gets].reverse().find((g) => re.test(g));
const count = (re) => mock.gets.filter((g) => re.test(g)).length;
const settle = () => page.waitForTimeout(150);
const title = () => page.locator('#an-title').innerText();
const listIds = () => page.locator('#groups .pick').evaluateAll((bs) => bs.map((b) => b.dataset.id));

// ---- the analysis views (ported from analysis.test.mjs) ---------------------------------------------------------

test('?id= opens that measurement; an unknown one falls back to the left seat sweep', async () => {
  await open({ query: '?id=spkR' });
  await page.waitForFunction(() => document.querySelector('#an-title').textContent === 'speaker right 1 m (micstand)');
  await ctx.close(); mock.close();
  await open({ query: '?id=gone' });
  await page.waitForFunction(() => document.querySelector('#an-title').textContent === 'seat left (micstand)');
});

test('a measurement shows the playback context it was taken in, with a link to the sessions in it', async () => {
  await open({ measurements: contextMeasurements(), query: '?id=vA-L' });
  await page.waitForFunction(() => !document.querySelector('#an-ctx').hidden);
  assert.match(await page.locator('#an-ctx').innerText(), /Validation, profile maple v3, EQ set room, Master −32\.0 dB, tag cmp-7/);
  assert.equal(await page.getAttribute('#an-sessions', 'href'), 'runs.html?tag=cmp-7');
  assert.match(await page.locator('#groups').innerText(), /validation · cmp-7/);
  await page.click('button.pick[data-id="old"]');
  await page.waitForFunction(() => document.querySelector('#an-ctx').hidden, null, { timeout: 3000 });
  assert.deepEqual(page.errors, []);
});

test('opens on the left seat sweep as a waterfall, with its decay per band', async () => {
  await open();
  await plotted('waterfall', 41);
  assert.equal(await title(), 'seat left (micstand)');
  assert.match(await page.locator('#an-sub').innerText(), /Left side, flat filter · 9 Nov, 22:53 · first reflection 3\.25 ms/);
  assert.ok(lastGet(/\/api\/measure\/seatL\/waterfall\?preset=room$/), JSON.stringify(mock.gets));
  await page.waitForFunction(() => document.querySelectorAll('#decay-rows tr').length === 9);
  assert.match(await page.locator('#decay-rows tr').nth(5).innerText(), /1 kHz[\s\S]*0\.45 s[\s\S]*0\.42 s/);
  assert.match(await page.locator('#decay-limit').textContent(), /330 ms/);
  assert.equal(await page.locator('#decay-rows tr.has-note').count(), 2, 'bands with a reliability note can be asked why');
  assert.equal(await page.locator('#export').getAttribute('href'), '/api/measure/seatL/wav');
  assert.deepEqual(page.errors, []);
});

test('the side switch goes to the other seat sweep', async () => {
  await open();
  await plotted('waterfall');
  assert.equal(await page.locator('#swap-side').innerText(), 'Right side');
  await page.click('#swap-side');
  await page.waitForFunction(() => document.querySelector('#an-title').textContent === 'seat right (micstand)');
  await plotted('waterfall', 41);
  assert.ok(lastGet(/seatR\/waterfall/));
  assert.equal(await page.locator('#swap-side').innerText(), 'Left side');
});

// A live measurement of music stores each side and both speakers together (channel -3): the list marks it L+R,
// it has no other side to swap to, and its overlay preset draws the session's left, right and both (measlib's
// canRetake keeps a measurement of music from being offered a Retake).
test('both speakers together: marked L+R, overlaid with its session\'s sides', async () => {
  const base = analysisMeasurements();
  const seat = base.find((m) => m.id === 'seatL');
  const live = (id, channel, name) => ({ ...seat, id, name, channel, origin: 'live', at: '2026-11-14T18:48:09Z',
    context: { purpose: 'validation', subject: 'seat', tag: 'live:s1' }, live: { session: 's1', state: 'x', inputs: 2 } });
  const ms = [...base, live('lv-L', -1, 'tune L'), live('lv-R', -2, 'tune R'), live('lv-LR', -3, 'tune Both')];
  await open({ measurements: ms, query: '?id=lv-LR' });
  await plotted('waterfall');
  const mark = page.locator('.pick[data-id="lv-LR"] .side');
  assert.equal(await mark.innerText(), 'L+R');
  assert.equal(await mark.getAttribute('class'), 'side lr');
  assert.match(await page.locator('#an-sub').innerText(), /Both speakers together \(L\+R\)/);
  assert.equal(await page.locator('#swap-side').isHidden(), true, 'both together has no other side');
  await page.click('#tab-overlay');
  await page.click('#ov-lr');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '3');
  for (const id of ['lv-L', 'lv-R', 'lv-LR']) assert.ok(lastGet(new RegExp(`${id}/response`)), id);
  // A side of the session swaps to the other side, not to both together.
  await page.click('#tab-waterfall');
  await page.click('.pick[data-id="lv-L"]');
  await page.waitForFunction(() => document.querySelector('#an-title').textContent.includes('tune L'));
  assert.equal(await page.locator('#swap-side').getAttribute('data-target'), 'lv-R');
  assert.deepEqual(page.errors, []);
});

test('a speaker opens in the speaker range', async () => {
  await open();
  await plotted('waterfall');
  await page.click('.pick[data-id="spkL"]');
  await plotted('waterfall', 31);
  assert.ok(lastGet(/spkL\/waterfall\?preset=speaker$/));
  assert.equal(await page.locator('[data-range="speaker"]').getAttribute('aria-pressed'), 'true');
});

test('Preview with EQ redraws with a saved set or the unit’s bands, and the decay shows before and after', async () => {
  await open();
  await plotted('waterfall');
  assert.deepEqual(await page.locator('#eq option').allInnerTexts(), ['Off', 'flat', 'room', 'On the unit']);
  await page.selectOption('#eq', 'room');
  await page.waitForFunction(() => /Simulated: 120 Hz −3\.0 dB/.test(document.querySelector('#eq-note').textContent));
  assert.ok(lastGet(/seatL\/waterfall\?preset=room&eq=room$/));
  assert.ok(lastGet(/seatL\/decay\?fraction=1&eq=room$/));
  await page.waitForFunction(() => document.querySelectorAll('#decay-rows .dval.after').length === 18);
  assert.match(await page.locator('#decay-key').innerText(), /with EQ room/);
  assert.match(page.url(), /[?&]eq=room/, 'the EQ is in the address');
  await page.selectOption('#eq', 'unit');
  await plotted('waterfall');
  for (let i = 0; i < 50 && !lastGet(/seatL\/waterfall\?preset=room&eq=unit$/); i++) await page.waitForTimeout(20);
  assert.ok(lastGet(/seatL\/waterfall\?preset=room&eq=unit$/));
  await page.selectOption('#eq', '');
  await page.waitForFunction(() => document.querySelectorAll('#decay-rows .dval.after').length === 0);
  assert.equal(await page.locator('#eq-note').innerText(), '');
  // Nothing in the analysis views writes.
  assert.deepEqual(mock.writes, []);
});

test('the address carries the view and the EQ, so a link reopens them', async () => {
  await open({ query: '?id=seatR&view=spectrogram&eq=room' });
  await plotted('spectrogram', 60);
  assert.ok(lastGet(/seatR\/spectrogram\?preset=room&eq=room$/));
  assert.equal(await page.inputValue('#eq'), 'room');
  assert.equal(await page.locator('#tab-spectrogram').getAttribute('aria-selected'), 'true');
});

test('the spectrogram is the other view of the same sweep, and thirds refine the decay', async () => {
  await open();
  await plotted('waterfall');
  await page.click('#tab-spectrogram');
  await plotted('spectrogram', 60);
  assert.ok(lastGet(/seatL\/spectrogram\?preset=room$/));
  await page.click('[data-fraction="3"]');
  await page.waitForFunction(() => document.querySelectorAll('#decay-rows tr').length === 11);
  assert.ok(lastGet(/decay\?fraction=3$/));
});

test('hovering the plot reads out frequency, time and level', async () => {
  await open();
  await plotted('waterfall');
  const box = await page.locator('#screen').boundingBox();
  let text = '';
  for (let y = box.height - 30; y > 10 && !/dB/.test(text); y -= 6) {
    await page.mouse.move(box.x + box.width * 0.35, box.y + y);
    text = await page.locator('#readout').innerText();
  }
  assert.match(text, /^\d+(\.\d)? Hz · \d+(\.\d+)? ms · −?\d+\.\d dB$/);
  await page.click('#tab-spectrogram');
  await plotted('spectrogram');
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  assert.match(await page.locator('#readout').innerText(), /Hz · \d+(\.\d)? ms · −?\d+\.\d dB/);
});

test('overlay: left and right by default, presets, per-measurement windows and level matching', async () => {
  await open();
  await plotted('waterfall');
  await page.click('#tab-overlay');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2');
  assert.ok(lastGet(/seatL\/response\?gate=max&smooth=0\.16667$/), 'a seat sweep overlays over its whole record');
  assert.ok(lastGet(/seatR\/response\?gate=max/));
  assert.equal(await page.locator('#ov-legend li').count(), 2);
  assert.equal(await page.locator('#ov-legend input').first().inputValue(), '330.2');
  assert.match(await page.locator('#pick-mode').innerText(), /Overlay: pick up to 6/);
  await page.click('#ov-days');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2' && /8 Nov/.test(document.querySelector('#ov-legend').textContent));
  await page.click('.pick[data-id="spkL"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '3');
  assert.ok(lastGet(/spkL\/response\?gate=3\.15&smooth=0\.08333$/));
  const n = mock.gets.length;
  await page.locator('#ov-legend input').nth(2).fill('2.5');
  await page.locator('#ov-legend input').nth(2).dispatchEvent('change');
  for (let i = 0; i < 50 && !lastGet(/spkL\/response\?gate=2\.5&/); i++) await page.waitForTimeout(20);
  assert.ok(lastGet(/spkL\/response\?gate=2\.5&/));
  assert.equal(mock.gets.slice(n).filter((g) => /response/.test(g)).length, 1);
  // This side's drivers: one per name, the noisy duplicate left out.
  await page.click('#ov-drivers');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '4');
  assert.doesNotMatch(await page.locator('#ov-legend').innerText(), /seat/);
  await page.selectOption('#ov-norm', 'peak');
  await page.click('#ov-clear');
  await page.waitForFunction(() => !document.querySelector('#screen-msg').hidden && /Pick measurements/.test(document.querySelector('#screen-msg').textContent));
});

const screenData = () => page.evaluate(() => ({ ...document.querySelector('#screen').dataset }));

async function openDetail(id = 'spkL', opts = {}) {
  await open(opts);
  await plotted('waterfall');
  await page.click(`.pick[data-id="${id}"]`);
  await plotted('waterfall');
  await page.click('#tab-detail');
  await plotted('detail');
}

test('phase, group delay and step response of the selected measurement', async () => {
  await openDetail();
  assert.ok(lastGet(/spkL\/detail\?gate=3\.15&points=200$/));
  assert.equal(await page.locator('#gate').inputValue(), '3.15');
  assert.equal(await page.locator('#range-group').isVisible(), false);
  assert.equal(await page.locator('#unwrap-field').isVisible(), true);
  for (const k of ['gd', 'step', 'phase']) {
    await page.click(`[data-detail="${k}"]`);
    await page.waitForFunction((kind) => document.querySelector('#screen').dataset.kind === kind, k);
  }
  const box = await page.locator('#screen').boundingBox();
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  assert.match(await page.locator('#readout').innerText(), /Hz · −?\d+°/);
  await page.fill('#gate', '2');
  await page.locator('#gate').dispatchEvent('change');
  for (let i = 0; i < 50 && !lastGet(/spkL\/detail\?gate=2&/); i++) await page.waitForTimeout(20);
  assert.ok(lastGet(/spkL\/detail\?gate=2&/));
  assert.deepEqual(page.errors, []);
});

test('phase reads unwrapped by default on a 90°/180° scale through 0°, faded where the window cannot resolve it', async () => {
  await openDetail();
  assert.equal(await page.isChecked('#unwrap'), true);
  const d = await screenData();
  const ticks = d.ticks.split(',').map(Number);
  assert.ok(ticks.includes(0), d.ticks);
  assert.ok(ticks.every((v) => v % 90 === 0), d.ticks);
  assert.ok(ticks[ticks.length - 1] - ticks[0] <= 720, `the untrusted climb below 317 Hz set the scale: ${d.ticks}`);
  assert.equal(d.faded, '1');
  assert.equal(Math.round(Number(d.trustedFrom)), 317);
  assert.equal(d.traces, '1');
  assert.equal(d.side, 'L');
  assert.match(await page.locator('#detail-note').innerText(), /polarity/i);
  await page.uncheck('#unwrap');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.ticks === '-180,-90,0,90,180');
  await page.check('#excess');
  await page.waitForFunction(() => document.querySelector('#screen-msg').hidden && /phase=excess/.test(document.querySelector('#screen').dataset.query || ''));
  assert.ok(lastGet(/spkL\/detail\?gate=3\.15&points=200&phase=excess$/));
  await page.click('[data-detail="step"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.kind === 'step' && !/excess/.test(document.querySelector('#screen').dataset.query));
  await page.click('[data-detail="phase"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.kind === 'phase' && /excess/.test(document.querySelector('#screen').dataset.query));
  await page.click('.pick[data-id="spkR"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.side === 'R' && document.querySelector('#screen-msg').hidden);
  assert.deepEqual(page.errors, []);
});

test('the step shows the ideal and where the room comes in; each view says how to read it', async () => {
  await openDetail();
  const how = page.locator('#how-read');
  assert.equal(await how.isVisible(), true);
  await how.locator('summary').click();
  assert.match(await page.locator('#how-read-body').innerText(), /three-way[\s\S]*DEQX/);
  assert.match(await page.locator('#how-read-body').innerText(), /inverted polarity/);
  await page.click('[data-detail="step"]');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.kind === 'step');
  const d = await screenData();
  assert.equal(d.ideal, '1');
  assert.equal(Number(d.reflection), 3.226);
  assert.match(await page.locator('#how-read-body').innerText(), /ideal[\s\S]*first reflection/);
  assert.match(await page.locator('#detail-legend').innerText(), /Ideal/);
  await page.click('[data-detail="gd"]');
  await page.waitForFunction(() => /Group delay/.test(document.querySelector('#how-read-body').textContent));
  await page.click('#tab-waterfall');
  await plotted('waterfall');
  assert.equal(await how.isVisible(), false);
});

test('with correction: the measurement before (thin) and through a profile (bold), for phase, group delay and step', async () => {
  const profiles = ['headphones', 'listening room', 'maple_a1_flat', 'maple_a1_room', 'maple multi'].map((name) => ({ name, hasBypass: true, builtIn: false }));
  await openDetail('spkL', { state: { profile: 'maple_a1_room', profiles }, opts: { prefs: { favourites: { profile: ['maple multi', 'maple_a1_flat'], eqset: [] } } } });
  const opts = await page.locator('#corr option').allInnerTexts();
  assert.deepEqual(opts.slice(0, 4), ['None', 'maple a1 room (active)', 'maple a1 flat', 'maple multi']);
  assert.equal(await page.inputValue('#corr'), '');
  await page.selectOption('#corr', 'maple_a1_room');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2' && document.querySelector('#screen-msg').hidden);
  assert.ok(lastGet(/spkL\/detail\?gate=3\.15&points=200&profile=maple_a1_room$/));
  assert.ok(mock.gets.some((g) => /spkL\/detail\?gate=3\.15&points=200$/.test(g)));
  assert.deepEqual(await page.locator('#detail-legend li').allInnerTexts(), ['Measured', 'With maple a1 room']);
  for (const k of ['gd', 'step']) {
    await page.click(`[data-detail="${k}"]`);
    await page.waitForFunction((kind) => document.querySelector('#screen').dataset.kind === kind && document.querySelector('#screen').dataset.traces === '2', k);
  }
  await page.selectOption('#eq', 'room');
  await page.waitForFunction(() => /eq=room&profile=maple_a1_room/.test(document.querySelector('#screen').dataset.query || ''));
  assert.ok(lastGet(/spkL\/detail\?gate=3\.15&points=200&eq=room&profile=maple_a1_room$/));
  assert.match(await page.locator('#detail-legend').innerText(), /With maple a1 room and EQ room/);
  await page.selectOption('#corr', 'maple multi');
  await page.waitForFunction(() => /different filters/.test(document.querySelector('#detail-note').textContent));
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '1');
  await page.selectOption('#corr', '');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2' && /With EQ room/.test(document.querySelector('#detail-legend').textContent));
  await page.selectOption('#eq', '');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '1');
  assert.deepEqual(mock.writes, []);
  assert.deepEqual(page.errors, []);
});

test('the decay table is fetched only when the measurement, the bands or the EQ change, not the view', async () => {
  await open();
  await plotted('waterfall');
  await page.waitForFunction(() => document.querySelectorAll('#decay-rows tr').length === 9);
  const decays = () => count(/\/decay\?/);
  assert.equal(decays(), 1);
  for (const v of ['spectrogram', 'detail', 'overlay', 'waterfall']) {
    await page.click(`#tab-${v}`);
    if (v === 'overlay') await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2');
    else await plotted(v);
  }
  await page.click('[data-range="speaker"]');
  await plotted('waterfall', 31);
  await settle();
  assert.equal(decays(), 1, JSON.stringify(mock.gets.filter((g) => /decay/.test(g))));
  await page.click('[data-fraction="3"]');
  await page.waitForFunction(() => document.querySelectorAll('#decay-rows tr').length === 11);
  await page.selectOption('#eq', 'room');
  await page.waitForFunction(() => document.querySelectorAll('#decay-rows .dval.after').length === 22);
  await page.click('.pick[data-id="seatR"]');
  await page.waitForFunction(() => document.querySelector('#an-title').textContent === 'seat right (micstand)');
  await settle();
  assert.equal(decays(), 4);
});

test('a simulated overlay is refetched when the unit’s bands change', async () => {
  await open();
  await plotted('waterfall');
  await page.selectOption('#eq', 'unit');
  await plotted('waterfall');
  await page.click('#tab-overlay');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2');
  const seatL = () => count(/seatL\/response\?.*eq=unit/);
  assert.equal(seatL(), 1);
  mock.push({ peq: [{ Fc: 50, dB: -6, Q: 4 }] });
  for (let i = 0; i < 50 && seatL() < 2; i++) await page.waitForTimeout(20);
  assert.equal(seatL(), 2, 'the cached curve outlived a PEQ edit');
  await page.click('#tab-waterfall');
  await plotted('waterfall');
  await page.click('#tab-overlay');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2');
  await settle();
  assert.equal(seatL(), 2);
});

test('an overwritten EQ set is picked up when the page comes back into view', async () => {
  await open();
  await plotted('waterfall');
  await page.selectOption('#eq', 'room');
  await page.waitForFunction(() => /Simulated: 120 Hz/.test(document.querySelector('#eq-note').textContent));
  await page.click('#tab-overlay');
  await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2');
  const seatL = () => count(/seatL\/response\?.*eq=room/);
  const decays = () => count(/seatL\/decay\?.*eq=room/);
  assert.equal(seatL(), 1);
  const d0 = decays();
  mock.sets = [...mock.sets.filter((s) => s.name !== 'room'), { name: 'room', bands: [{ Fc: 45, dB: -5, Q: 3 }] }];
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  for (let i = 0; i < 50 && seatL() < 2; i++) await page.waitForTimeout(20);
  assert.equal(seatL(), 2, 'the cached curve outlived an overwritten set');
  for (let i = 0; i < 50 && decays() === d0; i++) await page.waitForTimeout(20);
  assert.equal(decays(), d0 + 1, 'the decay with the old set was kept');
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await settle();
  assert.equal(seatL(), 2);
});

test('a band the measurement cannot carry is named as left out of the simulation', async () => {
  await open();
  await plotted('waterfall');
  mock.sets.push({ name: 'air', bands: [{ Fc: 24000, dB: -3, Q: 1 }, { Fc: 40, dB: -6, Q: 4 }] });
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await page.waitForSelector('#eq option[value="air"]', { state: 'attached' });
  await page.selectOption('#eq', 'air');
  await page.waitForFunction(() => /Simulated: 40 Hz.*Left out, above half the sample rate: 24000 Hz/.test(document.querySelector('#eq-note').textContent));
});

test('an analysis the gateway refuses says why on the screen', async () => {
  await open();
  await plotted('waterfall');
  mock.sets = mock.sets.filter((s) => s.name !== 'room');
  await page.selectOption('#eq', 'room');
  await page.waitForFunction(() => /no EQ set named/.test(document.querySelector('#screen-msg').textContent) && !document.querySelector('#screen-msg').hidden);
});

test('with nothing stored, the page points to the Measure page', async () => {
  await open({ measurements: [] });
  await page.waitForFunction(() => /Measure page/.test(document.querySelector('#screen-msg').textContent));
  assert.equal(await page.locator('#an-sub a').getAttribute('href'), 'measure.html');
  assert.equal(await page.locator('#rename').isDisabled(), true);
});

test('distortion: harmonics of a recording under the fundamental; a sweep without them says so', async () => {
  const ms = analysisMeasurements();
  const points = [];
  for (let f = 20; f <= 10000; f *= 2 ** (1 / 12)) points.push({ hz: f, fundDb: -30, h: [-50, -62, null, null], noise: [-90, -90, null, null], thdPct: 0.32, thdNoisePct: 0.01 });
  ms.unshift({ ...ms[0], id: 'rec1', name: 'seat L (UMIK)', origin: 'recording', at: '2026-11-09T23:10:00Z', distortion: { fs: 48000, orders: [2, 3, 4, 5], harmonics: [], points } });
  await open({ measurements: ms, query: '?id=rec1&view=distortion' });
  await page.waitForFunction(() => document.querySelector('#screen').dataset.view === 'distortion' && document.querySelector('#screen-msg').hidden);
  assert.equal((await screenData()).traces, '4');
  assert.deepEqual(await page.locator('#dist-legend li').allInnerTexts(), ['H2', 'H3', 'H4', 'H5', 'Noise in the same window']);
  const box = await page.locator('#screen').boundingBox();
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  assert.match(await page.locator('#readout').innerText(), /THD 0\.32 % · H2 −50\.0 · H3 −62\.0 dB/);
  await page.click('.pick[data-id="seatL"]');
  await page.waitForFunction(() => /No distortion for this measurement/.test(document.querySelector('#screen-msg').textContent));
  // An imported impulse has no sweep behind it: no tab.
  await page.click('.pick[data-id="oldSeatL"]');
  await plotted('waterfall');
  assert.equal(await page.locator('#tab-distortion').isVisible(), false);
});

// ---- the list: sessions, filters, search, noisy and archived ----------------------------------------------------

test('the list groups by session, newest first, with sides marked and repeat takes numbered', async () => {
  await open({ opts: { groups: [{ name: 'micstand seat', left: ['seatL'], right: ['seatR'], missing: [] }] } });
  await plotted('waterfall');
  const heads = await page.locator('#groups h3').allInnerTexts();
  assert.equal(heads.length, 2);
  assert.match(heads[0], /micstand seat · 9 Nov\s+9 shown/);
  assert.match(heads[1], /Imported 8 Nov\s+3 shown/);
  assert.equal((await listIds())[0], 'seatR');
  assert.equal(await page.locator('.pick[data-id="seatR"] .side').innerText(), 'R');
  assert.equal(await page.locator('.pick[data-id="seatR"] .side').getAttribute('class'), 'side r');
  assert.match(await page.locator('.pick[data-id="nfLuw"]').innerText(), /L upper woofer near-field · take 2/);
  assert.equal(await page.locator('#list-count').innerText(), '13');
});

test('filters by what was measured, search, and noisy takes hidden by default with a Retake', async () => {
  await open();
  await plotted('waterfall');
  assert.ok(!(await listIds()).includes('nfLbad'), 'the noisy take is hidden');
  assert.equal(await page.locator('#noisy-count').innerText(), '(1)');
  await page.click('#filters [data-subject="speaker"]');
  assert.deepEqual(await listIds(), ['spkR', 'spkL', 'oldSpkL']);
  await page.click('#filters [data-subject="driver"]');
  assert.deepEqual(await listIds(), ['nfRw', 'nfLlw', 'nfLuw', 'nfLt', 'nfLm']);
  await page.uncheck('#hide-noisy');
  assert.ok((await listIds()).includes('nfLbad'));
  const retake = page.locator('.row[data-id="nfLbad"] .retake-row');
  const href = await retake.getAttribute('href');
  const q = new URLSearchParams(href.split('?')[1]);
  assert.equal(href.split('?')[0], 'measure.html');
  assert.deepEqual(Object.fromEntries(q), { retake: 'nfLbad', subject: 'driver', method: 'unit', channel: '2', level: '-50', name: 'L upper woofer near-field' });
  // The take itself: "mostly noise" in its head, and the same Retake.
  await page.click('.pick[data-id="nfLbad"]');
  await page.waitForFunction(() => /mostly noise/.test(document.querySelector('#an-sub').textContent));
  assert.equal(await page.locator('#retake').isVisible(), true);
  assert.equal(await page.locator('#retake').getAttribute('href'), href);
  await page.click('#filters [data-subject=""]');
  await page.fill('#search', 'woofer right');
  assert.deepEqual(await listIds(), ['nfRw']);
  await page.fill('#search', 'zzz');
  assert.match(await page.locator('#list-empty').innerText(), /Nothing matches/);
});

// ---- managing: rename, archive, delete ---------------------------------------------------------------------------

test('rename: inline, sent as a PATCH, the list follows and the ID (and the address) stay', async () => {
  await open({ query: '?id=seatL' });
  await plotted('waterfall');
  await page.click('#rename');
  assert.equal(await page.inputValue('#rename-input'), 'seat left (micstand)');
  await page.fill('#rename-input', '   ');
  await page.click('#rename-form button[type="submit"]');
  await page.waitForFunction(() => !document.querySelector('#rename-error').hidden);
  assert.match(await page.locator('#rename-error').innerText(), /Not renamed: give the measurement a name/);
  await page.fill('#rename-input', 'seat left, centre');
  await page.press('#rename-input', 'Enter');
  await page.waitForFunction(() => document.querySelector('#an-title').textContent === 'seat left, centre' && !document.querySelector('#an-title').hidden);
  assert.deepEqual(mock.writes.at(-1), { key: 'PATCH /api/measure/seatL', body: { name: 'seat left, centre' } });
  assert.match(await page.locator('.pick[data-id="seatL"]').innerText(), /seat left, centre/);
  assert.match(page.url(), /[?&]id=seatL(&|$)/);
  assert.equal(mock.measurements.find((m) => m.id === 'seatL').name, 'seat left, centre');
  // Escape cancels without a write.
  const n = mock.writes.length;
  await page.click('#rename');
  await page.fill('#rename-input', 'nope');
  await page.press('#rename-input', 'Escape');
  assert.equal(await title(), 'seat left, centre');
  assert.equal(mock.writes.length, n);
});

test('archive from the overflow menu hides the take, Show archived brings it back, Restore undoes it', async () => {
  await open({ query: '?id=spkR' });
  await plotted('waterfall');
  await page.click('#more');
  assert.deepEqual(await page.locator('.menu [role="menuitem"]').allInnerTexts(), ['Archive', 'Delete…']);
  await page.click('.menu [role="menuitem"]:has-text("Archive")');
  await page.waitForFunction(() => !document.querySelector('#an-archived').hidden);
  assert.deepEqual(mock.writes.at(-1), { key: 'PATCH /api/measure/spkR', body: { archived: true } });
  assert.ok(!(await listIds()).includes('spkR'));
  assert.equal(await page.locator('#archived-count').innerText(), '(1)');
  await page.check('#show-archived');
  assert.ok((await listIds()).includes('spkR'));
  assert.match(await page.locator('.pick[data-id="spkR"]').innerText(), /archived/);
  await page.click('#more');
  await page.click('.menu [role="menuitem"]:has-text("Restore")');
  await page.waitForFunction(() => document.querySelector('#an-archived').hidden);
  assert.deepEqual(mock.writes.at(-1), { key: 'PATCH /api/measure/spkR', body: { archived: false } });
  assert.equal(mock.measurements.find((m) => m.id === 'spkR').archived, undefined);
});

const note = (at, text) => ({ id: `n-${at}`, text, at });

test('delete asks first, naming the group that uses it and the notes that become orphans; cancel keeps it', async () => {
  await open({
    query: '?id=seatL',
    opts: {
      groups: [{ name: 'micstand seat', left: ['seatL'], right: ['seatR'], missing: [] }],
      prefs: { favourites: { profile: [], eqset: [] }, notes: { profile: {}, eqset: {}, compare: {}, measurement: { seatL: [note('2026-11-10T21:05:00Z', 'mic 10 cm low')] } }, orphans: [], sourceLabels: {} },
    },
  });
  await plotted('waterfall');
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="measurement"] .notes-count')?.textContent === '1');
  await page.click('#more');
  await page.click('.menu [role="menuitem"]:has-text("Delete")');
  const dlg = page.locator('dialog.dlg');
  await dlg.waitFor();
  const text = await dlg.innerText();
  assert.match(text, /Delete this measurement\?/);
  assert.match(text, /“seat left \(micstand\)” \(seatL\) is deleted from the gateway for good/);
  assert.match(text, /Group “micstand seat” uses it: the group will list it as missing/);
  assert.match(text, /1 note on it will be kept as orphans in Library › Manage/);
  await dlg.locator('button:has-text("Cancel")').click();
  await dlg.waitFor({ state: 'detached' });
  assert.ok(!mock.writes.some((w) => w.key.startsWith('DELETE')));
  // Confirmed: gone from the list, and the next measurement is shown.
  await page.click('#more');
  await page.click('.menu [role="menuitem"]:has-text("Delete")');
  await dlg.locator('button[data-confirm]').click();
  await page.waitForFunction(() => !document.querySelector('.pick[data-id="seatL"]') && document.querySelector('#an-title').textContent !== 'seat left (micstand)');
  assert.ok(mock.writes.some((w) => w.key === 'DELETE /api/measure/seatL'));
  assert.ok(!mock.measurements.some((m) => m.id === 'seatL'));
  assert.deepEqual(page.errors, []);
});

// ---- multi-select and bulk actions --------------------------------------------------------------------------------

test('multi-select: export the ticked measurements as one zip of WAVs', async () => {
  await open();
  await plotted('waterfall');
  await page.check('.row[data-id="seatL"] .sel-box');
  await page.check('.row[data-id="seatR"] .sel-box');
  await page.check('.row[data-id="spkL"] .sel-box');
  assert.equal(await page.locator('#bulk').isVisible(), true);
  assert.equal(await page.locator('#bulk-count').innerText(), '3 measurements');
  const [dl] = await Promise.all([page.waitForEvent('download'), page.click('#bulk-zip')]);
  assert.match(dl.suggestedFilename(), /^odx-measurements-\d{4}-\d\d-\d\d\.zip$/);
  const file = await dl.path();
  const bytes = fs.readFileSync(file);
  assert.equal(bytes.readUInt32LE(0), 0x04034b50, 'a zip');
  assert.equal(bytes.readUInt16LE(bytes.length - 22 + 10), 3, 'three entries');
  assert.ok(bytes.includes(Buffer.from('RIFF....WAVEfmt ')), 'the gateway’s WAV inside');
  try {
    const listing = execFileSync('unzip', ['-l', file], { encoding: 'utf8' });
    for (const n of ['seat left (micstand).wav', 'seat right (micstand).wav', 'speaker left 1 m (micstand).wav']) assert.ok(listing.includes(n), listing);
  } catch (e) { if (e.code !== 'ENOENT') throw e; }
});

test('multi-select: select all shown, download each, archive them in one go, clear', async () => {
  await open();
  await plotted('waterfall');
  await page.click('#filters [data-subject="seat"]');
  await page.check('#select-all');
  assert.equal(await page.locator('#bulk-count').innerText(), '4 measurements');
  const downloads = [];
  page.on('download', (d) => downloads.push(d.suggestedFilename()));
  await page.click('#bulk-each');
  for (let i = 0; i < 100 && downloads.length < 4; i++) await page.waitForTimeout(30);
  assert.deepEqual(downloads.sort(), ['seat left (8 Nov).wav', 'seat left (micstand).wav', 'seat right (8 Nov).wav', 'seat right (micstand).wav']);
  await page.click('#bulk-archive');
  await page.waitForFunction(() => document.querySelector('#bulk').hidden);
  assert.equal(mock.writes.filter((w) => w.key.startsWith('PATCH') && w.body.archived === true).length, 4);
  assert.deepEqual(await listIds(), []);
  assert.match(await page.locator('#list-empty').innerText(), /Nothing matches/);
  // The toast's Undo restores them all.
  await page.locator('.toast button:has-text("Undo")').click();
  await page.waitForFunction(() => document.querySelectorAll('#groups .pick').length === 4);
  assert.equal(mock.measurements.filter((m) => m.archived).length, 0);
});

test('bulk delete: one confirmation listing them all', async () => {
  await open();
  await plotted('waterfall');
  await page.check('.row[data-id="oldSeatL"] .sel-box');
  await page.check('.row[data-id="oldSeatR"] .sel-box');
  await page.click('#bulk-delete');
  const dlg = page.locator('dialog.dlg');
  await dlg.waitFor();
  assert.match(await dlg.innerText(), /Delete 2 measurements\?[\s\S]*seat left \(8 Nov\), seat right \(8 Nov\)/);
  await dlg.locator('button[data-confirm]').click();
  await page.waitForFunction(() => !document.querySelector('.pick[data-id="oldSeatL"]') && !document.querySelector('.pick[data-id="oldSeatR"]'));
  assert.deepEqual(mock.writes.filter((w) => w.key.startsWith('DELETE')).map((w) => w.key), ['DELETE /api/measure/oldSeatL', 'DELETE /api/measure/oldSeatR']);
  assert.equal(await page.locator('#bulk').isVisible(), false);
});

// ---- notes, phone, links -------------------------------------------------------------------------------------------

test('notes on the shown measurement, the input by name, favourite sets first', async () => {
  const ms = contextMeasurements().map((m) => (m.id === 'vA-L' ? { ...m, context: { ...m.context, source: 'optical1' } } : m));
  await open({
    width: 390, height: 844, measurements: ms, query: '?id=vA-L',
    opts: { prefs: { favourites: { profile: [], eqset: ['room'] }, notes: { profile: {}, eqset: {}, compare: {}, measurement: { 'vA-L': [note('2026-11-10T21:05:00Z', 'mic 10 cm low')] } }, orphans: [], sourceLabels: {} } },
  });
  assert.match(await page.locator('#an-ctx').innerText(), /input minidisc/);
  const panel = page.locator('.notes[data-kind="measurement"]');
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="measurement"] .notes-count')?.textContent === '1');
  assert.equal(await panel.getAttribute('data-name'), 'vA-L');
  await panel.locator('summary').click();
  assert.match(await panel.innerText(), /mic 10 cm low/);
  await panel.locator('.note-add textarea').fill('redo with the mic higher');
  await panel.locator('.note-add button').click();
  for (let i = 0; i < 100 && !mock.writes.some((w) => w.key === 'POST /api/prefs/notes'); i++) await page.waitForTimeout(20);
  assert.equal(mock.writes.find((w) => w.key === 'POST /api/prefs/notes').body.name, 'vA-L');
  const opts = await page.locator('#eq option').allInnerTexts();
  assert.deepEqual(opts.slice(0, 2), ['Off', '★ room']);
});

test('fits a phone without sideways scrolling, in light and dark; picking a measurement folds the list away', async () => {
  for (const colorScheme of ['light', 'dark']) {
    await open({ width: 390, height: 844, colorScheme });
    await plotted('waterfall', 41);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= 390);
    await page.click('#tab-overlay');
    await page.waitForFunction(() => document.querySelector('#screen').dataset.traces === '2');
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= 390);
    const box = await page.locator('#screen').boundingBox();
    assert.ok(box.width > 300 && box.height > 300, `screen ${box.width}×${box.height}`);
    await page.click('#tab-waterfall');
    assert.equal(await page.locator('#list-toggle').getAttribute('aria-expanded'), 'true');
    await page.click('.pick[data-id="spkL"]');
    await page.waitForFunction(() => document.querySelector('#list-toggle').getAttribute('aria-expanded') === 'false');
    assert.equal(await page.locator('#groups').isVisible(), false);
    await page.click('#list-toggle');
    assert.equal(await page.locator('#groups').isVisible(), true);
    await page.check('.row[data-id="seatR"] .sel-box');
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth) <= 390, 'the bulk bar fits');
    await ctx.close();
    mock.close();
  }
  ctx = null;
  mock = null;
});

test('Library links here from every page’s navigation', async () => {
  await open();
  for (const p of ['', 'measure.html']) {
    await page.goto(mock.url + p);
    await page.waitForSelector('#library-link');
    assert.equal(await page.locator('#library-link').getAttribute('href'), 'library.html');
  }
});

// ---- review fixes (2026-11-11) ----------------------------------------------------------------------------------------

test('distortion readout: a point without THD (above the sweep) still reads, without throwing', async () => {
  const ms = analysisMeasurements();
  const points = [];
  for (let f = 20; f <= 10000; f *= 2 ** (1 / 12)) points.push({ hz: f, fundDb: -30, h: [-50, null, null, null], noise: [-90, null, null, null], thdPct: null, thdNoisePct: null });
  ms.unshift({ ...ms[0], id: 'rec1', name: 'seat L (UMIK)', origin: 'recording', at: '2026-11-09T23:10:00Z', distortion: { fs: 48000, orders: [2, 3, 4, 5], harmonics: [], points } });
  await open({ measurements: ms, query: '?id=rec1&view=distortion' });
  await page.waitForFunction(() => document.querySelector('#screen').dataset.view === 'distortion' && document.querySelector('#screen-msg').hidden);
  const box = await page.locator('#screen').boundingBox();
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.waitForFunction(() => /THD –/.test(document.querySelector('#readout').textContent));
  assert.match(await page.locator('#readout').innerText(), /THD – · H2 −50\.0 dB/);
  assert.deepEqual(page.errors.map((e) => e.message), []);
});

test('?archived=1 (from Manage) shows the archived measurements', async () => {
  const ms = analysisMeasurements().map((m) => (m.id === 'spkR' ? { ...m, archived: true } : m));
  await open({ measurements: ms, query: '?archived=1' });
  assert.equal(await page.locator('#show-archived').isChecked(), true);
  assert.ok((await listIds()).includes('spkR'), 'the archived measurement is listed');
});

// ---- runs (GET /api/runs): grouped by run, read by what plus when ---------------------------------------------------

test('the list groups by run, its sweeps by position, each read as what plus when with the stored name under it', async () => {
  const f = runsFixture();
  await open({ measurements: f.measurements, opts: { runs: f.runs, groups: f.groups, sets: f.sets }, query: '?id=a00' });
  assert.ok(mock.gets.includes('/api/runs?scores=0'), JSON.stringify(mock.gets));
  const heads = await page.locator('#groups h3 .g-title').allInnerTexts();
  assert.deepEqual(heads, ['Seat loop · 11 Nov 19:00', 'Validation · 11 Nov 18:50', 'Auto run · 11 Nov 18:28', 'Speaker run · 11 Nov 14:00', 'Manual run · 10 Nov 21:00']);
  // The 18:28 run is one group of 14, in the run's order: the takes by position, EQ off, then the target rounds.
  const auto = page.locator('#groups .group[data-run="auto-20261111-182810"]');
  assert.match(await auto.locator('h3').innerText(), /14 shown/);
  assert.match(await auto.locator('.g-details').innerText(), /auto-20261111-182810 · tag b6fda34d/);
  const ids = await auto.locator('.pick').evaluateAll((bs) => bs.map((b) => b.dataset.id));
  assert.deepEqual(ids.slice(0, 8), ['a00', 'a01', 'a02', 'a03', 'a04', 'a05', 'a06', 'a07']);
  assert.equal(await page.locator('.pick[data-id="a00"] .label').innerText(), 'Seat · pos 1 · L · take 1 · 11 Nov 18:28');
  assert.equal(await page.locator('.pick[data-id="a06"] .label').innerText(), 'Seat · pos 1 · L · EQ off · 11 Nov 18:31');
  assert.match(await page.locator('.pick[data-id="a00"] .sub').innerText(), /^auto 2026-11-11 18:28 L 1 · /);
  // The seat loop's takes read as seat takes.
  assert.equal(await page.locator('.pick[data-id="loopR2"] .label').innerText(), 'Seat · pos 1 · R · take 2 · 11 Nov 19:02');
  // The head: the readable name, the stored one first in the line under it, and a way to its run.
  assert.equal(await title(), 'Seat · pos 1 · L · take 1 · 11 Nov 18:28');
  assert.match(await page.locator('#an-sub').innerText(), /^auto 2026-11-11 18:28 L 1 · Left side/);
  assert.equal(await page.getAttribute('#an-sessions', 'href'), 'runs.html?run=auto-20261111-182810');
  assert.equal(await page.locator('#an-sessions').innerText(), 'Open its run');
  // Search finds what the label says.
  await page.fill('#search', 'seat take 3');
  assert.deepEqual(await listIds(), ['a04', 'a05', 'seat-3L', 'seat-3R']); // take 3, and pos 3's take
  assert.deepEqual(page.errors, []);
});

test('without runs (an older gateway) the list falls back to sessions', async () => {
  await open({ opts: { runs: [] } });
  await plotted('waterfall');
  const heads = await page.locator('#groups h3').allInnerTexts();
  assert.equal(heads.length, 2);
  assert.equal(await title(), 'seat left (micstand)');
});
