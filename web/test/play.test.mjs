// Play (play.html): the gateway as a network player. Headless Chrome against the mock gateway's scripted streamer
// (GET /api/streamer and its writes, docs/STREAMER.md). Run: npm test (in web/).
import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, baseStreamer, streamerSession } from './mockgateway.mjs';

let browser;
before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { await browser?.close(); });

const DESKTOP = { width: 1280, height: 900 };
const PHONE = { width: 390, height: 844 };

/** Opens play.html on a fresh mock; t.after closes both. Console errors and page errors collect in page.errors. */
async function open(t, { streamer, initial, viewport = DESKTOP, replies } = {}) {
  const mock = await startMock(initial || {}, { streamer });
  Object.assign(mock.replies, replies || {});
  const ctx = await browser.newContext({ viewport, isMobile: viewport.width < 600, hasTouch: viewport.width < 600 });
  const page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  page.on('console', (m) => { if (m.type() === 'error') page.errors.push(m.text()); });
  t.after(async () => { await ctx.close(); mock.close(); });
  await page.goto(mock.url + 'play.html');
  await page.waitForSelector('body[data-ready]');
  return { mock, page };
}

const writesTo = (mock, key) => mock.writes.filter((w) => w.key === key);
// Up to 5 s: with the whole suite running at once a page can take seconds to act (a 2 s wait failed the seek test
// now and then under load, never alone).
async function waitWrite(page, mock, key, n = 1) {
  for (let i = 0; i < 250 && writesTo(mock, key).length < n; i++) await page.waitForTimeout(20);
  assert.ok(writesTo(mock, key).length >= n, `expected ${n} × ${key}, got ${JSON.stringify(mock.writes)}`);
  return writesTo(mock, key).at(-1).body;
}

test('Play is a destination of its own, between Listen and Compare', async (t) => {
  const { page } = await open(t);
  assert.equal(await page.locator('nav.main-nav a[aria-current="page"]').getAttribute('data-dest'), 'play');
  assert.equal(await page.title(), 'Play · odx');
  assert.deepEqual(page.errors, []);
});

test('nothing playing: says how to play to it, each front end with its status and how to reach it', async (t) => {
  const st = baseStreamer();
  st.frontends[3] = { id: 'spotify', name: 'Spotify Connect', on: true, status: { state: 'error', detail: 'go-librespot is not installed: brew install go-librespot' } };
  const { page } = await open(t, { streamer: st });
  assert.equal(await page.locator('#now').isVisible(), false);
  assert.match(await page.locator('#idle').innerText(), /Nothing is playing/);
  assert.match(await page.locator('#idle').innerText(), /“odx”/);
  const rows = page.locator('#frontends [data-fe]');
  assert.deepEqual(await rows.evaluateAll((els) => els.map((e) => e.dataset.fe)), ['slimproto', 'upnp', 'airplay', 'spotify']);
  const text = async (id) => (await page.locator(`[data-fe="${id}"]`).innerText()).replace(/\s+/g, ' ');
  assert.match(await text('slimproto'), /Roon and Lyrion \(Squeezebox\)/);
  assert.match(await text('slimproto'), /Visible to Roon as “odx”/);
  assert.match(await text('slimproto'), /Roon: Settings › Setup › Enable Squeezebox support, then enable “odx” under Audio/);
  assert.match(await text('slimproto'), /Lyrion: /);
  assert.match(await text('upnp'), /pick “odx” as the renderer in BubbleUPnP or mconnect/);
  assert.match(await text('airplay'), /pick “odx” in the AirPlay menu/);
  assert.match(await text('spotify'), /pick “odx” in Spotify's device list/);
  // Status: a dot by state, and the detail; an error shows what the gateway said (the install hint).
  assert.equal(await page.locator('[data-fe="slimproto"]').getAttribute('data-state'), 'ready');
  assert.equal(await page.locator('[data-fe="spotify"]').getAttribute('data-state'), 'error');
  assert.match(await text('spotify'), /go-librespot is not installed: brew install go-librespot/);
  assert.equal(await page.locator('[data-fe="airplay"] .fe-detail').innerText(), 'Ready');
  assert.equal(await page.locator('[data-fe="slimproto"] .switch').getAttribute('aria-checked'), 'true');
  assert.deepEqual(page.errors, []);
});

test('a front end is switched off and on from its row', async (t) => {
  const { mock, page } = await open(t);
  const sw = page.locator('[data-fe="spotify"] .switch');
  assert.equal(await sw.getAttribute('aria-checked'), 'false');
  assert.equal(await page.locator('[data-fe="spotify"]').getAttribute('data-state'), 'off');
  assert.equal(await page.locator('[data-fe="spotify"] .fe-detail').innerText(), 'Off');
  await sw.click();
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/frontend'), { id: 'spotify', on: true });
  await page.waitForFunction(() => document.querySelector('[data-fe="spotify"] .switch').getAttribute('aria-checked') === 'true');
  assert.equal(await page.locator('[data-fe="spotify"]').getAttribute('data-state'), 'starting');
  await page.locator('[data-fe="airplay"] .switch').click();
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/frontend', 2), { id: 'airplay', on: false });
  await page.waitForFunction(() => document.querySelector('[data-fe="airplay"]').dataset.state === 'off');
  assert.deepEqual(page.errors, []);
});

test('a refused front end switch says why and shows what the gateway has', async (t) => {
  const { page } = await open(t, { replies: { 'POST /api/streamer/frontend': { status: 502, body: { error: 'spotify: go-librespot is not installed' } } } });
  await page.locator('[data-fe="spotify"] .switch').click();
  await page.locator('.toast', { hasText: 'go-librespot is not installed' }).waitFor();
  assert.equal(await page.locator('[data-fe="spotify"] .switch').getAttribute('aria-checked'), 'false');
});

test('a session shows artwork, title, artist, album, where it comes from, its format and progress', async (t) => {
  const { mock, page } = await open(t, { streamer: { session: streamerSession() } });
  assert.equal(await page.locator('#idle').isVisible(), false);
  assert.equal(await page.locator('#title').innerText(), 'So What');
  assert.equal(await page.locator('#artist').innerText(), 'Miles Davis');
  assert.equal(await page.locator('#album').innerText(), 'Kind of Blue');
  assert.equal(await page.locator('#from').innerText(), 'from Roon / Squeezebox · controlled by Roon');
  assert.equal((await page.locator('#format').innerText()).replace(/\s+/g, ' '), '44.1 kHz · 16 bit · bit-perfect');
  // The artwork comes through the gateway's proxy, never from the controller's own address.
  const art = page.locator('#art');
  await page.waitForFunction(() => { const i = document.querySelector('#art'); return i && !i.hidden && i.complete && i.naturalWidth > 0; });
  assert.match(await art.getAttribute('src'), /^\/api\/streamer\/art\?v=/);
  assert.equal(await page.locator('#art-none').isVisible(), false);
  assert.ok(mock.gets.some((g) => g.startsWith('/api/streamer/art')));
  // Progress: where the gateway said, ticking on by itself.
  assert.equal(await page.locator('#duration').innerText(), '9:22');
  const first = await page.locator('#elapsed').innerText();
  assert.match(first, /^1:0[1-3]$/);
  await page.waitForFunction((was) => document.querySelector('#elapsed').textContent !== was, first, { timeout: 4000 });
  const pos = Number(await page.locator('#seek').getAttribute('aria-valuenow'));
  assert.ok(pos > 61000 && pos < 70000, `position ${pos}`);
  assert.deepEqual(page.errors, []);
});

test('the format says bit-perfect only when the gateway does; the source is named for each front end', async (t) => {
  const { mock, page } = await open(t, { streamer: { session: streamerSession({ source: 'airplay', controller: 'Alex’s iPhone', bitPerfect: false, format: { rate: 48000, channels: 2, bits: 24 } }) } });
  assert.equal(await page.locator('#format').innerText(), '48 kHz · 24 bit');
  assert.equal(await page.locator('#from').innerText(), 'from AirPlay · controlled by Alex’s iPhone');
  mock.setStreamer({ session: streamerSession({ source: 'upnp', controller: '' }) });
  await page.waitForFunction(() => document.querySelector('#from').textContent === 'from UPnP');
  mock.setStreamer({ session: streamerSession({ source: 'spotify', controller: 'MacBook' }) });
  await page.waitForFunction(() => document.querySelector('#from').textContent === 'from Spotify · controlled by MacBook');
});

test('no artwork: a placeholder, and nothing asked of the proxy', async (t) => {
  const { mock, page } = await open(t, { streamer: { session: streamerSession({ meta: { title: 'Radio Paradise', durationMs: 0 } }) } });
  assert.equal(await page.locator('#art-none').isVisible(), true);
  assert.equal(await page.locator('#art').isVisible(), false);
  assert.ok(!mock.gets.some((g) => g.startsWith('/api/streamer/art')));
  // A stream with no length: elapsed time only, nothing to seek in.
  assert.equal(await page.locator('#seek').isVisible(), false);
  assert.equal(await page.locator('#duration').innerText(), '');
  assert.deepEqual(page.errors, []);
});

test('only the controls the source offers are shown, and each sends its action', async (t) => {
  const { mock, page } = await open(t, { streamer: { session: streamerSession() } });
  const shown = () => page.locator('#transport [data-control]:visible').evaluateAll((bs) => bs.map((b) => b.dataset.control));
  assert.deepEqual(await shown(), ['prev', 'toggle', 'next', 'stop']);
  assert.equal(await page.locator('[data-control="toggle"]').getAttribute('aria-label'), 'Pause');
  await page.click('[data-control="next"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/control'), { action: 'next' });
  await page.click('[data-control="prev"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/control', 2), { action: 'prev' });
  await page.click('[data-control="toggle"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/control', 3), { action: 'pause' });
  await page.waitForFunction(() => document.querySelector('[data-control="toggle"]').getAttribute('aria-label') === 'Play');
  assert.match(await page.locator('#now-state').innerText(), /paused/i);
  // Paused: the clock stands still.
  const at = await page.locator('#elapsed').innerText();
  await page.waitForTimeout(1300);
  assert.equal(await page.locator('#elapsed').innerText(), at);
  await page.click('[data-control="toggle"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/control', 4), { action: 'play' });
  await page.click('[data-control="stop"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/control', 5), { action: 'stop' });
  await page.waitForFunction(() => document.querySelector('#now').hidden);
  assert.deepEqual(page.errors, []);
});

test('a source with fewer controls: the others are not there, and what it cannot do is said', async (t) => {
  // AirPlay 1 as the hub sees it here: skip from the phone only, no seeking, and it can be paused but not started.
  const { mock, page } = await open(t, { streamer: { session: streamerSession({ source: 'airplay', controller: 'iPhone', controls: ['pause'], state: 'paused' }) } });
  assert.deepEqual(await page.locator('#transport [data-control]:visible').evaluateAll((bs) => bs.map((b) => b.dataset.control)), ['toggle']);
  const toggle = page.locator('[data-control="toggle"]');
  assert.equal(await toggle.isDisabled(), true);
  assert.match(await page.locator('#transport-why').innerText(), /AirPlay cannot be started from here: use iPhone/);
  // Not seekable: the bar shows progress and takes no clicks.
  assert.equal(await page.locator('#seek').getAttribute('aria-disabled'), 'true');
  const bar = await page.locator('#seek').boundingBox();
  await page.mouse.click(bar.x + bar.width / 2, bar.y + bar.height / 2);
  await page.waitForTimeout(150);
  assert.equal(writesTo(mock, 'POST /api/streamer/control').length, 0);
  // No controls at all: no buttons, one line saying where to control it.
  mock.setStreamer({ session: streamerSession({ source: 'spotify', controller: 'MacBook', controls: [] }) });
  await page.waitForFunction(() => document.querySelector('#transport-why').textContent.includes('Spotify'));
  assert.equal(await page.locator('#transport [data-control]:visible').count(), 0);
  assert.match(await page.locator('#transport-why').innerText(), /Spotify is controlled from MacBook/);
  assert.deepEqual(page.errors, []);
});

test('a control the source refuses (409) says why', async (t) => {
  const { page } = await open(t, { streamer: { session: streamerSession() }, replies: { 'POST /api/streamer/control': { status: 409, body: { error: 'conflict: squeezebox cannot next' } } } });
  await page.click('[data-control="next"]');
  await page.locator('.toast', { hasText: 'squeezebox cannot next' }).waitFor();
});

test('a click on the progress bar seeks there, when the source can seek', async (t) => {
  const { mock, page } = await open(t, { streamer: { session: streamerSession({ state: 'paused' }) } });
  assert.equal(await page.locator('#seek').getAttribute('aria-disabled'), 'false');
  const bar = await page.locator('#seek .groove').boundingBox();
  await page.mouse.click(bar.x + bar.width / 2, bar.y + bar.height / 2);
  const body = await waitWrite(page, mock, 'POST /api/streamer/control');
  assert.equal(body.action, 'seek');
  assert.ok(Math.abs(body.positionMs - 281000) < 6000, `seek to ${body.positionMs}`);
  await page.waitForFunction(() => /^4:[34]\d$/.test(document.querySelector('#elapsed').textContent));
  // The keyboard moves 10 s at a time.
  await page.locator('#seek').focus();
  await page.keyboard.press('ArrowRight');
  const next = await waitWrite(page, mock, 'POST /api/streamer/control', 2);
  assert.equal(next.positionMs, body.positionMs + 10000);
  assert.deepEqual(page.errors, []);
});

test('the output switch: Wired or Wireless, with the wired device picked from the gateway’s list', async (t) => {
  const { mock, page } = await open(t, { streamer: { session: streamerSession() } });
  const checked = (id) => page.locator(`[data-output="${id}"]`).getAttribute('aria-checked');
  assert.deepEqual([await checked('wired'), await checked('wireless')], ['false', 'true']);
  assert.equal(await page.locator('#wired').isVisible(), false);
  await page.click('[data-output="wired"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/output'), { output: 'wired' });
  await page.waitForFunction(() => document.querySelector('[data-output="wired"]').getAttribute('aria-checked') === 'true');
  // No device yet: it says so, and offers the gateway computer's outputs.
  assert.match(await page.locator('#wired-state').innerText(), /No output chosen/);
  assert.deepEqual(await page.locator('#wired-device option').allInnerTexts(), ['No output chosen', 'DEQX USB Audio', 'Mac mini Speakers']);
  await page.selectOption('#wired-device', 'DEQX USB Audio');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/output', 2), { output: 'wired', device: 'DEQX USB Audio' });
  await page.waitForFunction(() => document.querySelector('#wired-state').textContent.includes('DEQX USB Audio'));
  assert.equal(await page.locator('#wired-device').inputValue(), 'DEQX USB Audio');
  assert.doesNotMatch(await page.locator('#wired-state').innerText(), /No output chosen/);
  await page.click('[data-output="wireless"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/output', 3), { output: 'wireless' });
  await page.waitForFunction(() => !document.querySelector('#wireless').hidden);
  assert.deepEqual(page.errors, []);
});

test('output states: wireless playing with its delay, an unavailable output with the gateway’s reason', async (t) => {
  const st = baseStreamer();
  st.session = streamerSession();
  st.output.wireless.playing = true;
  const { mock, page } = await open(t, { streamer: st });
  assert.match(await page.locator('#wireless-state').innerText(), /Playing on the DEQX's streamer/);
  assert.match(await page.locator('#wireless-state').innerText(), /about 3 s behind/);
  mock.setStreamer({ output: { ...st.output, wireless: { ...st.output.wireless, available: false, playing: false, error: 'the DEQX’s streamer does not answer (192.0.2.139)' } } });
  await page.waitForFunction(() => document.querySelector('#wireless-state').textContent.includes('does not answer'));
  assert.equal(await page.locator('#wireless-state').getAttribute('data-bad'), 'true');
  mock.setStreamer({ output: { ...st.output, selected: 'wired', wired: { available: false, devices: [], device: 'DEQX USB Audio', error: 'DEQX USB Audio is not connected to this Mac' } } });
  await page.waitForFunction(() => document.querySelector('#wired-state')?.textContent.includes('not connected'));
  assert.equal(await page.locator('#wired-state').getAttribute('data-bad'), 'true');
  assert.equal(await page.locator('#wired-device').inputValue(), 'DEQX USB Audio', 'the chosen device stays named while it is away');
  // Neither chosen yet.
  mock.setStreamer({ output: { ...st.output, selected: '' } });
  await page.waitForFunction(() => !document.querySelector('#output-none').hidden);
  assert.match(await page.locator('#output-none').innerText(), /No output chosen/);
  assert.deepEqual(page.errors, []);
});

test('the DEQX on another input: a notice with one button that switches it, never by itself', async (t) => {
  const st = { session: streamerSession(), deqxInput: { current: 'optical1', wanted: 'streaming', matches: false } };
  const { mock, page } = await open(t, { streamer: st });
  const notice = page.locator('#input-notice');
  assert.equal(await notice.isVisible(), true);
  assert.equal((await notice.innerText()).replace(/\s+/g, ' ').trim(), 'The DEQX is on minidisc: Switch to Streaming');
  await page.waitForTimeout(300);
  assert.equal(writesTo(mock, 'POST /api/source').length, 0, 'never switched without the tap');
  await page.click('#input-switch');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/source'), { source: 'streaming' });
  await page.waitForFunction(() => document.querySelector('#input-notice').hidden);
  // Wired wants USB.
  mock.setStreamer({ deqxInput: { current: 'streaming', wanted: 'usb', matches: false } });
  await page.waitForFunction(() => !document.querySelector('#input-notice').hidden);
  assert.match(await notice.innerText(), /The DEQX is on Streaming:\s*Switch to USB/);
  assert.deepEqual(page.errors, []);
});

test('controller volume: ignored by default, or followed downward only', async (t) => {
  const { mock, page } = await open(t);
  const checked = (m) => page.locator(`[data-mode="${m}"]`).getAttribute('aria-checked');
  assert.deepEqual([await checked('fixed'), await checked('down')], ['true', 'false']);
  assert.match(await page.locator('[data-mode="fixed"]').innerText(), /Ignored \(recommended\)/);
  assert.match(await page.locator('[data-mode="down"]').innerText(), /Follow downward only/);
  assert.match(await page.locator('.vol-card').innerText(), /Volume stays on the DEQX/i);
  const why = await page.locator('#mode-why').innerText();
  await page.click('[data-mode="down"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/volume-mode'), { mode: 'down' });
  await page.waitForFunction(() => document.querySelector('[data-mode="down"]').getAttribute('aria-checked') === 'true');
  assert.notEqual(await page.locator('#mode-why').innerText(), why);
  assert.match(await page.locator('#mode-why').innerText(), /never louder/);
  await page.click('[data-mode="fixed"]');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/streamer/volume-mode', 2), { mode: 'fixed' });
});

test('the DEQX’s volume: the level and 1 dB steps as absolute targets, never past the ceiling', async (t) => {
  const { mock, page } = await open(t);
  assert.equal(await page.locator('#vol-readout').innerText(), '−32.5 dB');
  await page.click('#vol-up');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/volume'), { db: -31.5 });
  await page.waitForFunction(() => document.querySelector('#vol-readout').textContent === '−31.5 dB');
  await page.click('#vol-down');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/volume', 2), { db: -32.5 });
  mock.push({ volumeDb: -10.5 });
  await page.waitForFunction(() => document.querySelector('#vol-readout').textContent === '−10.5 dB', null, { timeout: 4000 });
  await page.click('#vol-up');
  assert.deepEqual(await waitWrite(page, mock, 'POST /api/volume', 3), { db: -10 });
  mock.push({ connected: false });
  await page.waitForFunction(() => document.querySelector('#vol-up').disabled);
  assert.equal(await page.locator('.vol-card a[href="./"]').isVisible(), true);
});

test('“Measure while this plays” opens the live response on this stream', async (t) => {
  const { page } = await open(t, { streamer: { session: streamerSession() } });
  const link = page.locator('#measure-live');
  assert.equal(await link.getAttribute('href'), 'live.html?source=streamer');
  assert.match(await link.innerText(), /Measure while this plays/);
});

test('the page follows the snapshot: a session starting, changing track and ending, without a reload', async (t) => {
  const { mock, page } = await open(t);
  assert.equal(await page.locator('#idle').isVisible(), true);
  await page.evaluate(() => { window.__mark = 1; });
  mock.setStreamer({ session: streamerSession() });
  await page.waitForFunction(() => document.querySelector('#title').textContent === 'So What');
  assert.equal(await page.locator('#idle').isVisible(), false);
  mock.setStreamer({ session: streamerSession({ meta: { title: 'Blue in Green', artist: 'Miles Davis', album: 'Kind of Blue', artUrl: 'http://roon.local:9330/art/1.jpg', durationMs: 337000 }, positionMs: 0 }) });
  await page.waitForFunction(() => document.querySelector('#title').textContent === 'Blue in Green');
  assert.equal(await page.locator('#duration').innerText(), '5:37');
  mock.setStreamer({ session: null });
  await page.waitForFunction(() => document.querySelector('#now').hidden);
  assert.equal(await page.locator('#idle').isVisible(), true);
  assert.equal(await page.evaluate(() => window.__mark), 1, 'the page was not reloaded');
  assert.deepEqual(page.errors, []);
});

test('Roon waiting for the extension to be enabled: the page says where, in plain words, playing or not', async (t) => {
  const roon = { state: 'waiting for approval', core: 'Mac mini', detail: 'Enable “odx” in Roon → Settings → Extensions' };
  const { mock, page } = await open(t, { streamer: { roon } });
  const notice = page.locator('#roon-notice');
  assert.equal(await notice.isVisible(), true);
  const text = (await notice.innerText()).replace(/\s+/g, ' ');
  assert.match(text, /titles and artwork/);
  assert.match(text, /Roon → Settings → Extensions/);
  assert.match(text, /“odx”/);
  assert.match(text, /Enable/);
  mock.setStreamer({ session: streamerSession({ meta: {}, controller: 'Roon' }), roon });
  await page.waitForFunction(() => !document.querySelector('#now').hidden);
  assert.equal(await notice.isVisible(), true);
  for (const state of ['connected', 'looking', 'off']) {
    mock.setStreamer({ session: null, roon: { state, core: 'Mac mini' } });
    await page.reload();
    await page.waitForSelector('body[data-ready]');
    assert.equal(await page.locator('#roon-notice').isVisible(), false, `shown while ${state}`);
  }
  assert.deepEqual(page.errors, []);
});

test('a gateway without the streamer says so instead of an empty page', async (t) => {
  const { page } = await open(t, { replies: { 'GET /api/streamer': { status: 404, body: { error: 'not found' } } } });
  assert.match(await page.locator('#idle').innerText(), /not available/);
  assert.equal(await page.locator('#fe-card').isVisible(), false);
  assert.equal(await page.locator('#output-card').isVisible(), false);
});

test('a gateway with no player switched on says so', async (t) => {
  const { page } = await open(t, { streamer: { enabled: false, frontends: [] } });
  assert.match(await page.locator('#idle').innerText(), /No player is switched on/);
});

for (const [name, streamer] of [['nothing playing', {}], ['playing', { session: streamerSession({ meta: { title: 'A very long title that would not fit on one line of a phone: Symphony No. 9 in D minor, Op. 125', artist: 'Berliner Philharmoniker, Herbert von Karajan', album: 'Beethoven: The Nine Symphonies (Remastered)', artUrl: 'x', durationMs: 4000000 } }), deqxInput: { current: 'optical1', wanted: 'streaming', matches: false } }]]) {
  test(`on a phone, ${name}: one column, nothing scrolls sideways`, async (t) => {
    const { page } = await open(t, { streamer, viewport: PHONE });
    await page.evaluate(() => document.fonts.ready);
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    assert.ok(overflow <= 0, `page scrolls sideways by ${overflow}px`);
    const wide = await page.locator('main .card:visible').evaluateAll((cs) => cs.map((c) => c.getBoundingClientRect()).filter((r) => r.left < 0 || r.right > innerWidth + 0.5).length);
    assert.equal(wide, 0, 'a card is wider than the screen');
    // One column: every card starts at the same left edge.
    const lefts = await page.locator('main .card:visible').evaluateAll((cs) => [...new Set(cs.map((c) => Math.round(c.getBoundingClientRect().left)))]);
    assert.equal(lefts.length, 1, `cards at ${lefts}`);
    assert.deepEqual(page.errors, []);
  });
}

test('on a wide screen: two columns, the player on the left with large artwork', async (t) => {
  const { page } = await open(t, { streamer: { session: streamerSession() } });
  const now = await page.locator('#now').boundingBox();
  const out = await page.locator('#output-card').boundingBox();
  assert.ok(out.x >= now.x + now.width, 'the output sits beside the player');
  const art = await page.locator('.art').boundingBox();
  assert.ok(art.width >= 240 && Math.abs(art.width - art.height) <= 1, `artwork ${art.width}×${art.height}`);
});
