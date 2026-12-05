// Listen › Live response with the microphone on this device: the Microphone list (this device's inputs, then the
// gateway computer's), and a browser mic streamed to the gateway over GET /api/live/mic. Against the mock gateway,
// with getUserMedia replaced by a fake microphone (a tone).
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, liveSession } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

const DEVICES = [
  { kind: 'audioinput', id: 'builtin', label: 'MacBook Air Microphone (Built-in)' },
  { kind: 'audioinput', id: 'umik', label: 'Umik-1  Gain: 18dB (2752:0007)' },
];

/** rate: what an AudioContext asked for 48 kHz really runs at (a browser that cannot follow the request). */
async function open({ rate = 48000, ...opts } = {}) {
  mock = await startMock({}, opts);
  ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  await ctx.addInitScript(({ devices, rate }) => {
    window.__granted = false;
    window.__live = 0; // tracks open
    window.__asked = [];
    const md = navigator.mediaDevices;
    if (!md) return;
    const Real = window.AudioContext;
    if (rate !== 48000) window.AudioContext = class extends Real { constructor() { super({ sampleRate: rate }); } };
    md.enumerateDevices = async () => devices.map((d) => ({ kind: d.kind, deviceId: d.id, groupId: 'g', label: window.__granted ? d.label : '' }));
    md.getUserMedia = async (c) => {
      window.__granted = true;
      window.__asked.push(c.audio);
      const ac = new Real({ sampleRate: 48000 });
      const osc = ac.createOscillator();
      const g = ac.createGain();
      g.gain.value = 0.3;
      const dst = ac.createMediaStreamDestination();
      osc.connect(g).connect(dst);
      osc.start();
      const track = dst.stream.getAudioTracks()[0];
      const id = (c.audio.deviceId && c.audio.deviceId.exact) || devices[0].id;
      track.getSettings = () => ({ deviceId: id, sampleRate: 48000, channelCount: 1 });
      window.__live++;
      const stop = track.stop.bind(track);
      track.stop = () => { if (track.readyState !== 'ended') window.__live--; stop(); };
      return dst.stream;
    };
  }, { devices: DEVICES, rate });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + 'live.html');
  await page.waitForSelector('body[data-ready="1"]');
}

const writes = (key) => mock.writes.filter((w) => w.key === key);
async function until(cond, what) {
  for (let i = 0; i < 300 && !(await cond()); i++) await page.waitForTimeout(20);
  assert.ok(await cond(), `timed out waiting for ${what}`);
}
const pickTrack = () => page.click('#music button:has-text("test tone")');

test('the gateway computer\'s measurement mic is the default, and is named in the request', async () => {
  await open();
  assert.equal(await page.inputValue('#mic'), 'gw:Umik-1  Gain: 18dB');
  assert.deepEqual(await page.$$eval('#mic optgroup', (gs) => gs.map((g) => g.label)), ['On this device', 'On Studio Mac (the gateway)']);
  assert.match(await page.textContent('#mic-where'), /Records on Studio Mac: Umik-1/);
  await pickTrack();
  await page.click('#lv-start');
  await page.waitForFunction(() => !document.querySelector('#lv-stop').hidden);
  const b = writes('POST /api/live')[0].body;
  assert.equal(b.device, 'Umik-1  Gain: 18dB');
  assert.equal(b.mic, undefined);
  assert.equal(await page.evaluate(() => window.__asked.length), 0, 'the browser\'s microphone was not opened');
});

test('a mic on this device: allowed once, the UMIK preferred, streamed to the gateway at 48 kHz', async () => {
  await open();
  await page.selectOption('#mic', 'br:');
  await page.waitForFunction(() => document.querySelector('#mic').value === 'br:umik');
  assert.match(await page.textContent('#mic-where'), /Records in this browser: Umik-1/);
  assert.equal(await page.evaluate(() => window.__live), 0, 'the mic stays closed until the measurement starts');
  await pickTrack();
  await page.click('#lv-start');
  await page.waitForFunction(() => !document.querySelector('#lv-stop').hidden);
  const b = writes('POST /api/live')[0].body;
  assert.equal(b.mic, 'browser');
  assert.equal(b.device, 'Umik-1  Gain: 18dB (2752:0007)');
  const asked = await page.evaluate(() => window.__asked.at(-1));
  assert.deepEqual([asked.deviceId.exact, asked.echoCancellation, asked.noiseSuppression, asked.autoGainControl], ['umik', false, false, false]);
  await until(() => mock.mic.bytes >= 4 * 48000 * 0.5, 'half a second of samples');
  assert.equal(mock.mic.odd, 0, 'every message is whole float32 samples');
  assert.ok(mock.mic.peak > 0.2 && mock.mic.peak < 0.4, `the tone at 0.3, got peak ${mock.mic.peak}`);
  assert.deepEqual(mock.mic.refused, []);
  // Stopping ends the session; the gateway closes the socket and the page lets go of the mic.
  await page.click('#lv-stop');
  await page.waitForFunction(() => /Ended/.test(document.querySelector('#lv-status').textContent));
  await until(() => page.evaluate(() => window.__live === 0), 'the mic to close');
  assert.deepEqual(page.errors, []);
});

/** Whether leaving the page now would ask first (a beforeunload handler cancels the event). */
const asksBeforeLeaving = () => page.evaluate(() => {
  const e = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(e);
  return e.defaultPrevented;
});

test('the microphone\'s socket dropping mid-session lets go of the mic, says the measurement waits, and resumes it', async () => {
  await open();
  await page.selectOption('#mic', 'br:');
  await page.waitForFunction(() => document.querySelector('#mic').value === 'br:umik');
  await pickTrack();
  await page.click('#lv-start');
  await until(() => mock.mic.messages > 0, 'samples');
  mock.closeMic(1011);
  await until(() => page.evaluate(() => window.__live === 0), 'the mic to close');
  await page.waitForSelector('#mic-away:not([hidden])');
  assert.match(await page.textContent('#mic-away-text'), /This device's microphone lost its connection to the gateway: the measurement waits 1[12]\d s for it\./);
  assert.doesNotMatch(await page.textContent('#lv-status'), /stops/);
  assert.equal(await asksBeforeLeaving(), false, 'nothing streams: leaving loses nothing more');
  const before = mock.mic.messages;
  await page.click('#mic-resume');
  await until(() => mock.mic.messages > before, 'samples from the resumed microphone');
  assert.equal(writes('POST /api/live/mic/resume').length, 1);
  assert.equal((await page.evaluate(() => window.__asked.at(-1))).deviceId.exact, 'umik', 'the same microphone again');
  await page.waitForSelector('#mic-away', { state: 'hidden' });
  assert.equal(await asksBeforeLeaving(), true);
  assert.deepEqual(page.errors, []);
});

test('while this page streams the microphone, leaving it asks first; once the session ends it does not', async () => {
  await open();
  await page.selectOption('#mic', 'br:');
  await page.waitForFunction(() => document.querySelector('#mic').value === 'br:umik');
  assert.equal(await asksBeforeLeaving(), false);
  await pickTrack();
  await page.click('#lv-start');
  await until(() => mock.mic.messages > 0, 'samples');
  assert.equal(await asksBeforeLeaving(), true);
  await page.click('#lv-stop');
  await until(() => page.evaluate(() => window.__live === 0), 'the mic to close');
  assert.equal(await asksBeforeLeaving(), false);
});

test('a page opened while the measurement\'s microphone is away offers to resume it, with the time left', async () => {
  const away = new Date(Date.now() - 30000).toISOString();
  await open({ live: liveSession({ mic: 'browser', device: 'browser: Umik-1  Gain: 18dB (2752:0007)', micAway: away, micGraceSeconds: 120, status: { locked: false, captured: 60 } }) });
  await page.waitForSelector('#mic-away:not([hidden])');
  assert.match(await page.textContent('#mic-away-text'), /microphone is away: the measurement waits (8\d|90) s for it\./);
  assert.equal(await page.isVisible('#mic-resume'), true);
  await page.click('#mic-resume');
  await until(() => mock.mic.messages > 0, 'samples from the resumed microphone');
  assert.equal(writes('POST /api/live/mic/resume').length, 1);
  assert.equal(writes('POST /api/live').length, 0, 'the same session, not a new one');
  await page.waitForSelector('#mic-away', { state: 'hidden' });
  assert.equal(await page.isVisible('#lv-stop'), true);
  assert.deepEqual(page.errors, []);
});

test('a resume the gateway refuses lets go of the mic and says why', async () => {
  const away = new Date(Date.now() - 5000).toISOString();
  await open({ live: liveSession({ mic: 'browser', micAway: away, micGraceSeconds: 120 }) });
  mock.replies['POST /api/live/mic/resume'] = { status: 409, body: { error: 'conflict: a microphone is connected to this live measurement (on another page or device?)' } };
  await page.click('#mic-resume');
  await page.waitForFunction(() => /another page or device/.test(document.querySelector('#mic-away-text').textContent));
  await until(() => page.evaluate(() => window.__live === 0), 'the mic to close');
  assert.equal(mock.mic.messages, 0);
});

test('a page opened while another page holds the measurement\'s microphone says so and offers nothing', async () => {
  await open({ live: liveSession({ mic: 'browser', micGraceSeconds: 120 }) });
  await page.waitForSelector('#mic-away:not([hidden])');
  assert.match(await page.textContent('#mic-away-text'), /The measurement's microphone is on another page/);
  assert.equal(await page.isVisible('#mic-resume'), false);
  assert.equal(await asksBeforeLeaving(), false);
});

test('a browser that cannot record at 48 kHz is told so, and nothing starts', async () => {
  await open({ rate: 44100 });
  await page.selectOption('#mic', 'br:');
  await page.waitForFunction(() => document.querySelector('#mic').value === 'br:umik');
  await pickTrack();
  await page.click('#lv-start');
  await page.waitForFunction(() => /48 kHz/.test(document.querySelector('#lv-status').textContent));
  assert.equal(writes('POST /api/live').length, 0);
  assert.equal(await page.evaluate(() => window.__live), 0);
  assert.equal(await page.isVisible('#start-card'), true);
});

test('a gateway that cannot record still measures with this device\'s mic', async () => {
  await open({ capture: { error: 'unavailable: capture is not configured: ffmpeg is not installed' } });
  assert.equal(await page.inputValue('#mic'), '');
  assert.match(await page.textContent('#mic-where'), /cannot record/);
  await pickTrack();
  assert.match(await page.textContent('#start-why'), /microphone/i);
  await page.selectOption('#mic', 'br:');
  await page.waitForFunction(() => document.querySelector('#mic').value === 'br:umik');
  assert.equal(await page.isDisabled('#lv-start'), false);
  await page.click('#lv-start');
  await page.waitForFunction(() => !document.querySelector('#lv-stop').hidden);
  assert.equal(writes('POST /api/live')[0].body.mic, 'browser');
  await until(() => mock.mic.messages > 0, 'samples');
});
