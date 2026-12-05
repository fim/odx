// Listen › Live response against the mock gateway: picking a track, starting, the live curve and its trust, states
// laid over each other, stopping, a blind comparison, both speakers, and a phone's width.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, liveSession, liveCurves, liveVerdict } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

const CALS = [
  { id: '7012345-0', name: '7012345.txt', angle: 0, serial: '7012345', points: 613, lowHz: 10, highHz: 20000 },
  { id: '7012345-90', name: '7012345_90deg.txt', angle: 90, serial: '7012345', points: 613, lowHz: 10, highHz: 20000 },
];

async function open({ state = {}, width = 1280, ...opts } = {}) {
  mock = await startMock(state, { cals: CALS, ...opts });
  ctx = await browser.newContext({ viewport: { width, height: 1000 } });
  page = await ctx.newPage();
  await page.goto(mock.url + 'live.html');
  await page.waitForSelector('body[data-ready="1"]');
}

const writes = (key) => mock.writes.filter((w) => w.key === key);

test('picking a track and starting plays it and draws the live curve', async () => {
  await open();
  assert.match(await page.textContent('#start-why'), /Pick a track/);
  assert.equal(await page.isDisabled('#lv-start'), true);
  await page.click('#music button:has-text("Kind of Blue")');
  await page.click('#music button:has-text("01 So What")');
  assert.equal(await page.getAttribute('#music button:has-text("01 So What")', 'aria-pressed'), 'true');
  assert.match(await page.textContent('#crumbs'), /Music\/Kind of Blue/);
  await page.click('[data-play="L"]');
  await page.fill('#volume', '-35');
  assert.equal(await page.inputValue('#cal'), '7012345-90', 'the 90° file is picked for the seat');
  await page.click('#lv-start');
  await page.waitForFunction(() => document.querySelector('#lv-stop') && !document.querySelector('#lv-stop').hidden);
  assert.deepEqual(writes('POST /api/live')[0].body, { path: 'Kind of Blue/01 So What.flac', side: 'L', volumeDb: -35, cal: '7012345-90', device: 'Umik-1  Gain: 18dB' });
  assert.match(await page.textContent('#lv-status'), /Locked, 43 s into 01 So What\. Clock drift \+23\.4 ppm/);
  assert.equal(await page.isHidden('#start-card'), true);
  // The live curve, solid where the coherence holds and faint where it does not.
  assert.ok(await page.locator('#plot path.c-live:not(.faint)').count() > 0);
  assert.ok(await page.locator('#plot path.c-live.faint').count() > 0);
  assert.equal(await page.isHidden('#plot-empty'), true);
  assert.equal(await page.locator('#timeline rect').count(), 2);
});

test('states follow the session, and a state can be laid over the live curve', async () => {
  await open({ live: liveSession() });
  assert.deepEqual(await page.$$eval('#states .label', (els) => els.map((e) => e.textContent)), ['tweeter_protected_allpass · EQ room', 'listening room · EQ room']);
  assert.equal(await page.getAttribute('#states li[data-key="listening room|false|room"]', 'data-current'), 'true');
  assert.equal(await page.locator('#plot path.c-state').count(), 0);
  mock.snapshotCurves['tweeter_protected_allpass|false|room'] = liveCurves(-12);
  await page.click('#states li[data-key="tweeter_protected_allpass|false|room"] .overlay');
  await page.waitForFunction(() => document.querySelectorAll('#plot path.c-state').length > 0);
  assert.equal(await page.getAttribute('#states li[data-key="tweeter_protected_allpass|false|room"] .overlay', 'aria-pressed'), 'true');
  // A change pushed by the gateway: the state just left stays on the plot.
  mock.pushLive(liveSession({
    current: 'flat|false|off',
    states: [...liveSession().states.map((s) => ({ ...s, current: false })), { key: 'flat|false|off', label: 'flat · EQ off', seconds: 2, current: true }],
  }));
  await page.waitForFunction(() => document.querySelectorAll('#states li').length === 3);
  assert.equal(await page.getAttribute('#states li[data-key="listening room|false|room"] .overlay', 'aria-pressed'), 'true');
  // The phase view and the readout under the pointer.
  await page.click('#view-phase');
  assert.match(await page.innerHTML('#plot'), />180°</);
  const box = await page.locator('#plot').boundingBox();
  await page.mouse.move(box.x + box.width * 0.55, box.y + box.height / 2);
  assert.match(await page.textContent('#lv-readout'), /Hz.*°/);
});

test('stopping stores the states and lays them over each other', async () => {
  await open({ live: liveSession() });
  await page.click('#lv-stop');
  await page.waitForFunction(() => /Ended/.test(document.querySelector('#lv-status').textContent));
  assert.equal(writes('POST /api/live/stop').length, 1);
  assert.equal(await page.isHidden('#lv-stop'), true);
  assert.equal(await page.isVisible('#start-card'), true);
  assert.deepEqual(await page.$$eval('#states .meta a', (as) => as.map((a) => a.getAttribute('href'))), ['library.html?id=live1', 'library.html?id=live2']);
  await page.waitForFunction(() => document.querySelectorAll('#plot path.c-state').length > 0);
  assert.equal(await page.locator('#plot path.c-live').count(), 0, 'no live curve once ended');
});

test('during a blind comparison the session is for the comparison and leaves the volume to it', async () => {
  await open({ state: { compare: { id: 'c9', mode: 'blind', current: 'A', baseDb: -30 }, blind: true } });
  assert.equal(await page.isVisible('#compare-row'), true);
  assert.equal(await page.isChecked('#for-compare'), true);
  assert.equal(await page.isDisabled('#for-compare'), true);
  assert.equal(await page.isDisabled('#volume'), true);
  await page.click('#music button:has-text("test tone")');
  await page.click('#lv-start');
  await page.waitForFunction(() => !document.querySelector('#lv-stop').hidden);
  const b = writes('POST /api/live')[0].body;
  assert.equal(b.compare, 'c9');
  assert.equal(b.volumeDb, undefined);
  assert.equal(b.side, 'both');
});

test('both speakers: it opens on both together (what music measures best), with left and right a click away', async () => {
  await open({ live: liveSession({ inputs: 2, side: 'LR', live: liveCurves(-6, ['L', 'R', 'sum']) }) });
  assert.equal(await page.isVisible('#side-seg'), true);
  assert.equal(await page.getAttribute('#side-seg [data-side="sum"]', 'aria-checked'), 'true');
  assert.equal(await page.getAttribute('#plot path.c-live >> nth=0', 'stroke'), 'var(--both)', 'both together: the colour Library and Validate give it');
  await page.click('#side-seg [data-side="L"]');
  assert.equal(await page.getAttribute('#plot path.c-live >> nth=0', 'stroke'), 'var(--left)');
  await page.click('#side-seg [data-side="R"]');
  assert.equal(await page.getAttribute('#plot path.c-live >> nth=0', 'stroke'), 'var(--right)');
});

test('a gateway that cannot record says why before anything starts', async () => {
  await open();
  await page.click('#music button:has-text("test tone")');
  mock.replies['POST /api/live'] = { status: 503, body: { error: 'unavailable: capture: no such input device matches "umik" (is it plugged in?)' } };
  await page.click('#lv-start');
  await page.waitForFunction(() => /plugged in/.test(document.querySelector('#lv-status').textContent));
  assert.equal(await page.isVisible('#start-card'), true);
});

test('a push from the gateway updates the states in place: the focused overlay button keeps its focus', async () => {
  await open({ live: liveSession() });
  const sel = '#states li[data-key="tweeter_protected_allpass|false|room"] .overlay';
  await page.focus(sel);
  const before = await page.$(sel);
  mock.pushLive(liveSession({ states: liveSession().states.map((s) => ({ ...s, seconds: s.seconds + 1 })) }));
  await page.waitForFunction(() => /23 s/.test(document.querySelector('#states').textContent));
  assert.equal(await before.evaluate((el) => el.isConnected), true, 'the row was rebuilt');
  assert.equal(await page.evaluate(() => document.activeElement?.closest('li')?.dataset.key), 'tweeter_protected_allpass|false|room');
  // A new state is added; one gone is removed.
  mock.pushLive(liveSession({ states: [liveSession().states[1], { key: 'flat|false|off', label: 'flat · EQ off', seconds: 3, current: true }] }));
  await page.waitForFunction(() => document.querySelectorAll('#states li').length === 2 && document.querySelector('#states li[data-key="flat|false|off"]'));
  assert.equal(await page.locator('#states li[data-key="tweeter_protected_allpass|false|room"]').count(), 0);
});

test('a typed volume survives ticking "for the comparison" and every refresh', async () => {
  await open({ state: { compare: { id: 'c3', mode: 'ab', current: 'A', baseDb: -30 }, blind: false } });
  await page.uncheck('#for-compare');
  await page.fill('#volume', '-33');
  await page.check('#for-compare');
  assert.equal(await page.isDisabled('#volume'), true);
  mock.pushLive(null); // a refresh of the page's state while ticked
  await page.waitForTimeout(150);
  await page.uncheck('#for-compare');
  assert.equal(await page.inputValue('#volume'), '-33', 'the typed volume was wiped');
  assert.equal(await page.isDisabled('#volume'), false);
  // Ticked, the volume is not sent: the comparison sets it.
  await page.check('#for-compare');
  await page.click('#music button:has-text("test tone")');
  await page.click('#lv-start');
  await page.waitForFunction(() => !document.querySelector('#lv-stop').hidden);
  const b = mock.writes.find((w) => w.key === 'POST /api/live').body;
  assert.equal(b.volumeDb, undefined);
  assert.equal(b.compare, 'c3');
});

test('fits a phone', async () => {
  await open({ width: 390, live: liveSession() });
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow <= 0, `scrolls sideways by ${overflow}px`);
});

test('live.html?source=streamer measures what a network player is playing, with no track, side or volume', async () => {
  mock = await startMock({ streamer: { source: 'squeezebox', state: 'playing', title: 'So What', artist: 'Miles Davis' } }, { cals: CALS });
  ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  page = await ctx.newPage();
  await page.goto(mock.url + 'live.html?source=streamer');
  await page.waitForSelector('body[data-ready="1"]');
  assert.equal(await page.textContent('#start-h'), 'Measure what is playing');
  for (const sel of ['#music', '#crumbs', '[data-play="L"]', '#volume']) assert.equal(await page.isHidden(sel), true, `${sel} is hidden`);
  assert.equal(await page.isVisible('#stream-note'), true);
  assert.equal(await page.isDisabled('#lv-start'), false, await page.textContent('#start-why'));
  await page.click('#lv-start');
  await page.waitForFunction(() => document.querySelector('#lv-stop') && !document.querySelector('#lv-stop').hidden);
  assert.deepEqual(writes('POST /api/live')[0].body, { source: 'streamer', cal: '7012345-90', device: 'Umik-1  Gain: 18dB' });
});

test('live.html?source=streamer says so when nothing is playing to the gateway', async () => {
  mock = await startMock({}, { cals: CALS });
  ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  page = await ctx.newPage();
  await page.goto(mock.url + 'live.html?source=streamer');
  await page.waitForSelector('body[data-ready="1"]');
  assert.equal(await page.isDisabled('#lv-start'), true);
  assert.match(await page.textContent('#start-why'), /Nothing is playing to the gateway/);
});

test('the verdict says how good the measurement is, how far from the target, and what changed between states', async () => {
  await open({ live: liveSession({ inputs: 2, side: 'LR', live: liveCurves(-6, ['L', 'R', 'sum']) }) });
  await page.waitForSelector('#verdict:not([hidden])');
  // Measurement quality: the state playing, its grade, where it reads, how much music, the lock.
  assert.equal(await page.inputValue('#verdict-state'), 'listening room|false|room');
  assert.equal(await page.textContent('#vq-grade'), 'Fair');
  assert.match(await page.textContent('#vq-summary'), /Readable from 40 Hz to 14 kHz/);
  assert.match(await page.textContent('#v-quality'), /14 s of music/);
  assert.match(await page.textContent('#v-quality'), /Steady lock: clock drift \+23\.4 ppm/);
  assert.match(await page.textContent('#v-quality'), /Left alone reads only from 150 Hz/);
  // Against the target, on both speakers together: the verdict, the worst band, the RMS, the target and why.
  assert.equal(await page.textContent('#vt-grade'), 'Fail');
  assert.match(await page.textContent('#vt-summary'), /biggest miss \+4\.2 dB at 63 Hz/);
  assert.match(await page.textContent('#v-target'), /Harman/);
  assert.match(await page.textContent('#v-target'), /“room” was designed to/);
  // The target and its ±3 dB band are on the plot while Both is shown.
  assert.equal(await page.locator('#plot path.tgt').count(), 1);
  assert.equal(await page.locator('#plot path.tgt-band').count(), 1);
  // Per side: no target on the plot, and the bass needs a sweep (Validate).
  await page.click('#side-seg [data-side="L"]');
  assert.equal(await page.locator('#plot path.tgt').count(), 0);
  assert.equal(await page.textContent('#vt-grade'), 'Needs a sweep');
  assert.match(await page.textContent('#vt-summary'), /Per-side bass needs a sweep/);
  assert.equal(await page.getAttribute('#vt-sweep', 'href'), 'validate.html');
  await page.click('#side-seg [data-side="sum"]');
  // What changed: two profiles, so measured only.
  assert.match(await page.textContent('#v-effect'), /tweeter_protected_allpass · EQ room → listening room · EQ room/);
  assert.match(await page.textContent('#v-effect'), /No prediction: the profile changed too/);
  // Another state's verdict.
  await page.selectOption('#verdict-state', 'tweeter_protected_allpass|false|room');
  assert.equal(await page.textContent('#vq-grade'), 'Good');
  assert.match(await page.textContent('#v-quality'), /22 s of music/);
});

test('what the EQ does: the measured change against the designed one, band by band, and a switch to make the two states', async () => {
  const off = { key: 'listening room|false|off', label: 'listening room · EQ off', seconds: 20, context: { profile: 'listening room', eqSet: 'off' }, verdict: liveVerdict() };
  const on = { key: 'listening room|false|room', label: 'listening room · EQ room', seconds: 18, current: true, context: { profile: 'listening room', eqSet: 'room' }, verdict: liveVerdict() };
  const effect = {
    from: off.key, to: on.key, fromLabel: off.label, toLabel: on.label, curve: 'H', levelDb: 0, predicted: true, grade: 'partly', rmsErrorDb: 1.9,
    bands: [{ hz: 45, designedDb: -6, measuredDb: -2.1, verdict: 'off' }, { hz: 91, designedDb: -6, measuredDb: -5.2, verdict: 'ok' }, { hz: 160, designedDb: 3, measuredDb: null, verdict: 'unread' }],
    summary: 'The EQ partly did what it was designed to: 1 of 2 bands within 1.5 dB of the design; the 45 Hz cut measured −2.1 dB, designed −6.0 dB. 1 band did not read.',
  };
  await open({ live: liveSession({ states: [off, on], current: on.key, effects: [effect] }) });
  await page.waitForSelector('#verdict:not([hidden])');
  assert.match(await page.textContent('#v-effect'), /listening room · EQ off → listening room · EQ room/);
  assert.equal(await page.textContent('#v-effect .badge'), 'Partly');
  assert.match(await page.textContent('#v-effect'), /the 45 Hz cut measured −2\.1 dB, designed −6\.0 dB/);
  assert.deepEqual(await page.$$eval('#v-effect tbody tr', (rows) => rows.map((r) => [...r.cells].map((c) => c.textContent))),
    [['45 Hz', '−6.0', '−2.1', 'Did not'], ['91 Hz', '−6.0', '−5.2', 'Did it'], ['160 Hz', '+3.0', '—', 'Did not read']]);
  // The switch: the EQ off, then back on, through the unit's own EQ switch.
  assert.equal(await page.textContent('#ve-eq'), 'Switch the EQ off');
  await page.click('#ve-eq');
  await page.waitForFunction(() => /back on/.test(document.querySelector('#ve-eq').textContent));
  assert.equal(writes('POST /api/peq/off').length, 1);
  await page.click('#ve-eq');
  await page.waitForFunction(() => /off$/.test(document.querySelector('#ve-eq').textContent));
  assert.equal(writes('POST /api/peq/on').length, 1);
});

test('before any state has a verdict the panel waits; the EQ switch is not offered once the session ends', async () => {
  await open({ live: liveSession({ states: liveSession().states.map(({ verdict, ...s }) => s), effects: [] }) });
  assert.equal(await page.isHidden('#verdict'), true);
  mock.pushLive(liveSession({ effects: [] }));
  await page.waitForSelector('#verdict:not([hidden])');
  assert.match(await page.textContent('#v-effect'), /Switch the EQ off and on while the music plays/);
  assert.equal(await page.isVisible('#ve-eq'), true);
  mock.pushLive(liveSession({ running: false, effects: [] }));
  await page.waitForFunction(() => document.querySelector('#ve-eq').hidden);
});

test('during a blind comparison the EQ switch is not offered', async () => {
  await open({ state: { compare: { id: 'c9', mode: 'blind', current: 'A', baseDb: -30 }, blind: true }, live: liveSession({ effects: [] }) });
  await page.waitForSelector('#verdict:not([hidden])');
  assert.equal(await page.isHidden('#ve-eq'), true);
});
