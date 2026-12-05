// Tune 1 · Measure, Any mic with the default playback, the DEQX streamer (once "Automatic"). The gateway plays the
// sweep through the DEQX's streamer and the mic picked records it: one on the gateway's computer (POST /api/measure/auto) or one on this device, recorded in the
// browser while the gateway plays (POST /api/play, then /api/measure/recording). Against the mock gateway, with
// getUserMedia replaced by a fake microphone.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

const CALS = [
  { id: '7012345-0', name: '7012345.txt', angle: 0, serial: '7012345', sensFactorDb: -1.378, points: 613, lowHz: 10, highHz: 20000 },
  { id: '7012345-90', name: '7012345_90deg.txt', angle: 90, serial: '7012345', sensFactorDb: -1.378, points: 613, lowHz: 10, highHz: 20000 },
];

const DEVICES = [
  { kind: 'audioinput', id: 'builtin', label: 'MacBook Air Microphone (Built-in)' },
  { kind: 'audioinput', id: 'umik', label: 'Umik-1  Gain: 18dB (2752:0007)' },
];

// BYPASS: a profile with a bypass plays, so a speaker can be measured uncorrected through the normal chain.
const BYPASS = { profile: 'listening room' };
async function open({ setup = false, query = '', state = {}, ...opts } = {}) {
  mock = await startMock(state, { cals: CALS, ...opts });
  mock.setup = setup;
  if (setup) mock.push({ source: 'setup' });
  ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  await ctx.addInitScript((devices) => {
    window.__granted = false;
    const md = navigator.mediaDevices;
    if (!md) return;
    md.enumerateDevices = async () => devices.map((d) => ({ kind: d.kind, deviceId: d.id, groupId: 'g', label: window.__granted ? d.label : '' }));
    md.getUserMedia = async (c) => {
      window.__granted = true;
      const ac = new AudioContext({ sampleRate: 48000 });
      const osc = ac.createOscillator();
      const g = ac.createGain();
      g.gain.value = 0.3;
      const dst = ac.createMediaStreamDestination();
      osc.connect(g).connect(dst);
      osc.start();
      const track = dst.stream.getAudioTracks()[0];
      const id = (c.audio.deviceId && c.audio.deviceId.exact) || devices[0].id;
      track.getSettings = () => ({ deviceId: id, sampleRate: 48000, channelCount: 1 });
      return dst.stream;
    };
  }, DEVICES);
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + 'measure.html' + query);
  await page.waitForSelector('body[data-ready]');
  if (!query) await pick('room', 'manual'); // a deep link lands in Manual by itself
}

// The wizard's screens: a control is reached by going to its screen first.
async function at(screen) {
  if (!(await page.isVisible(`[data-screen="${screen}"]`))) await page.click(`#wiz [data-go="${screen}"]`);
}

// Tune's two choices: what to correct (speaker or room), then Auto or Manual.
async function pick(job, mode) { await page.click(`#pick-${job}`); await page.click(`#pick-${mode}`); }
const writes = (key) => mock.writes.filter((w) => w.key === key);
const autos = () => writes('POST /api/measure/auto').map((w) => w.body);
const plays = () => writes('POST /api/play').map((w) => w.body);
const recs = () => writes('POST /api/measure/recording').map((w) => w.body);
async function until(cond, what) {
  for (let i = 0; i < 300 && !cond(); i++) await page.waitForTimeout(20);
  assert.ok(cond(), `timed out waiting for ${what}: ${JSON.stringify(mock.writes.map((w) => w.key))}`);
}
// The job answered what is measured (Room: the seat); another subject is one link away.
const subject = async (s) => {
  await at('how');
  if (!(await page.isVisible(`#subjects [data-subject="${s}"]`))) await page.click('#what-change');
  await page.click(`#subjects [data-subject="${s}"]`);
};
// How to measure is the Microphone screen: 'unit' picks the DEQX's own mic (setup mode), 'mic' an external one: a mic
// on the gateway's computer if one is listed, else this device's (the fake mic).
async function method(m) {
  await at('mic');
  if (m === 'unit') return page.click('#mic-deqx');
  await page.click('#mic-ext');
  const opts = await page.$$eval('#device option:not([disabled])', (os) => os.map((o) => o.value));
  const pick = opts.find((v) => v.startsWith('gw:')) || opts.find((v) => v.startsWith('br:') && v.length > 3) || 'br:';
  await page.selectOption('#device', pick);
  if (pick.startsWith('br:')) await page.waitForFunction(() => document.body.dataset.live === 'true');
}

test('a seat position is both sides in one playback, with the calibration and the session\'s names', async () => {
  await open();
  await method('mic');
  await at('how');
  assert.equal(await page.isVisible('#mic-panel'), true);
  assert.equal(await page.isHidden('#unit-panel'), true);
  assert.match(await page.textContent('#mic-where'), /Recording on Studio Mac: Umik-1/);
  assert.equal(await page.inputValue('#cal'), '7012345-90', 'the seat picks the 90° file');
  await page.fill('#auto-level', '-28');
  assert.match(await page.textContent('#run'), /position 1/);
  const session = await page.inputValue('#group-name'); // "seat", or "check <date>" once the EQ makes it a check
  await at('run');
  await page.click('#run');
  await until(() => autos().length === 1, 'the automatic measurement');
  const b = autos()[0];
  assert.equal(b.side, 'both');
  assert.equal(b.levelDb, -28);
  assert.equal(b.cal, '7012345-90');
  assert.equal(b.subject, 'seat');
  assert.equal(b.name, `${session} pos 1`);
  assert.equal(b.sweep.seconds, 5);
  assert.match(b.run.id, /^manual-\d{8}-\d{6}$/, 'a Manual take carries its run');
  assert.deepEqual([b.run.kind, b.run.pos, b.run.take], ['manual', 1, 1]);
  await page.waitForFunction(() => /Position 1 done/.test(document.querySelector('#stage').textContent));
  assert.equal(writes('POST /api/measure/sweep').length + writes('POST /api/measure/recording').length, 0, 'neither the unit sweep nor a browser recording ran');
  assert.deepEqual(page.errors, []);
});

test('a speaker take measures its side, named as the page names it', async () => {
  await open({ state: BYPASS });
  await method('mic');
  await subject('speaker');
  await at('how');
  await page.click('#side-row [data-side="R"]');
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  assert.match(await page.textContent('#run'), /Measure through the streamer/);
  await at('run');
  await page.click('#run');
  await until(() => autos().length === 1, 'the automatic measurement');
  assert.equal(autos()[0].side, 'R');
  assert.equal(autos()[0].subject, 'speaker');
  assert.match(autos()[0].name, /speaker right/);
  await page.waitForFunction(() => /Stored as/.test(document.querySelector('#stage').textContent));
});

test('no microphone, setup mode, a driver or a level above the cap each say why, with a fix', async () => {
  await open({ setup: true, query: '?method=mic', capture: { host: 'Studio Mac', devices: [{ index: 0, name: 'USB Audio Device' }], want: 'umik', problem: 'no such input device matches "umik" (is it plugged in?)' } });
  assert.match(await page.textContent('#why'), /Setup mode mutes the streamer/);
  await at('run');
  await page.click('#why button:has-text("Turn off setup mode")');
  await until(() => writes('POST /api/setup').some((w) => w.body.on === false), 'setup off');
  await page.waitForFunction(() => /Pick the microphone/.test(document.querySelector('#why').textContent));
  assert.equal(await page.isDisabled('#run'), true);
  assert.match(await page.textContent('#mic-where'), /No measurement mic found on Studio Mac/);
  assert.doesNotMatch(await page.textContent('#mic-where'), /umik/, 'not the gateway\'s search word');
  mock.capture = { host: 'Studio Mac', devices: [{ index: 1, name: 'Umik-1' }], device: { index: 1, name: 'Umik-1' }, want: 'umik' };
  await at('mic');
  await page.click('#rescan');
  await page.waitForFunction(() => /Recording on Studio Mac: Umik-1/.test(document.querySelector('#mic-where').textContent));
  await at('how');
  await page.fill('#auto-level', '-12');
  assert.match(await page.textContent('#why'), /limited to −20 dB/);
  await at('run');
  await page.click('#why button:has-text("Use −20 dB")');
  assert.equal(await page.inputValue('#auto-level'), '-20');
  await subject('driver');
  assert.match(await page.textContent('#why'), /needs the DEQX mic/);
  assert.equal(autos().length, 0);
});

test('when the right side fails after the left was stored, the retry measures only the right', async () => {
  await open();
  await method('mic');
  mock.replies['POST /api/measure/auto'] = { status: 422, body: { error: 'unprocessable: right side: the recording clipped (peak -0.1 dBFS) (kept: autoL1)' } };
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => /not finished/.test(document.querySelector('#stage').textContent));
  delete mock.replies['POST /api/measure/auto'];
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  assert.match(await page.textContent('#run'), /position 1, right/);
  await at('run');
  await page.click('#run');
  await until(() => autos().length === 2, 'the retry');
  assert.equal(autos()[1].side, 'R', 'only the right is measured again');
  await page.waitForFunction(() => /Position 1 done/.test(document.querySelector('#stage').textContent));
});

test('?method=auto opens it, and the gateway\'s refusal is shown', async () => {
  await open({ query: '?method=auto' });
  assert.notEqual(await page.inputValue('#device'), 'dq:', 'Automatic is a mic through normal playback now');
  assert.equal(await page.isChecked('input[name="play"][value="streamer"]'), true);
  mock.replies['POST /api/measure/auto'] = { status: 422, body: { error: 'unprocessable: no sweep found in the recording: is the microphone near the speakers?' } };
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => /no sweep found/.test(document.body.textContent));
});

test('the mic list offers the gateway computer\'s inputs and this device\'s; a mic here records in the browser while the streamer plays', async () => {
  await open({ state: BYPASS, query: '?method=auto&subject=speaker', capture: { host: 'Studio Mac', devices: [{ index: 0, name: 'USB Audio Device' }], want: 'umik', problem: 'no such input device matches "umik"' } });
  const groups = await page.$$eval('#device optgroup', (gs) => gs.map((g) => ({ label: g.label, options: [...g.children].map((o) => o.textContent) })));
  assert.equal(groups[0].label, 'On this device');
  assert.match(groups[0].options[0], /Allow this device's microphones/);
  assert.deepEqual(groups[1], { label: 'On Studio Mac (the gateway)', options: ['USB Audio Device'] });
  await at('run');
  await page.click('#why button:has-text("Use a mic on this device")');
  await page.waitForFunction(() => /Recording in this browser: Umik-1/.test(document.querySelector('#mic-where').textContent));
  const here = await page.$$eval('#device optgroup:nth-of-type(1) option', (os) => os.map((o) => o.textContent));
  assert.deepEqual(here, ['MacBook Air Microphone (Built-in)', 'Umik-1  Gain: 18dB (2752:0007)'], 'the UMIK is picked, the others offered');
  await at('how');
  await page.selectOption('#seconds', '2');
  await page.fill('#auto-level', '-38');
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => /Stored as/.test(document.querySelector('#stage').textContent), null, { timeout: 20000 });
  assert.equal(autos().length, 0, 'the gateway does not record');
  const [p] = plays();
  assert.equal(p.kind, 'sweep');
  assert.equal(p.side, 'L');
  assert.equal(p.levelDb, -38);
  assert.equal(p.sweep.marker, true, 'the streamer starts when it starts: the marker finds the sweep');
  assert.equal(p.sweep.seconds, 2);
  assert.equal(p.hold, true, 'the gateway holds the streamer until the recording stopped');
  assert.equal(writes('POST /api/play/stop').length, 1, 'then the page releases it');
  const [r] = recs();
  assert.match(r.play || '', /^p\d+$/, 'the recording names its playback: its context, and refused if cut short');
  assert.deepEqual(r.sweep, p.sweep, 'analysed against the sweep that was played');
  assert.equal(r.channel, -1);
  assert.equal(r.cal, '7012345-0');
  assert.equal(r.subject, 'speaker');
  // The gateway's own input stays one pick away, and records there.
  await at('mic');
  await page.selectOption('#device', 'gw:USB Audio Device');
  assert.match(await page.textContent('#mic-where'), /Recording on Studio Mac: USB Audio Device/);
  await at('run');
  await page.click('#run');
  await until(() => autos().length === 1, 'the gateway recording');
  assert.equal(autos()[0].device, 'USB Audio Device');
  assert.deepEqual(page.errors, []);
});

test('a seat position with a mic on this device: left then right through the streamer, and Cancel stops the playback', async () => {
  await open({ query: '?method=auto', capture: { host: 'Studio Mac', devices: [], want: 'umik', problem: 'no input devices' } });
  await at('mic');
  await page.selectOption('#device', 'br:');
  await page.waitForFunction(() => /Recording in this browser: Umik-1/.test(document.querySelector('#mic-where').textContent));
  await at('how');
  await page.selectOption('#seconds', '2');
  mock.playMs = 300;
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => /Position 1 done/.test(document.querySelector('#stage').textContent), null, { timeout: 20000 });
  assert.deepEqual(plays().map((p) => p.side), ['L', 'R']);
  assert.deepEqual(recs().map((r) => r.channel), [-1, -2]);
  assert.equal(recs()[0].cal, '7012345-90');
  mock.playMs = 10000;
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  await at('run');
  await page.click('#run');
  await until(() => plays().length === 3, 'the next playback');
  await page.click('#stop');
  await until(() => writes('POST /api/play/stop').length === 3, 'the stop (after the two takes\' releases)');
  await page.waitForFunction(() => /not finished/.test(document.querySelector('#stage').textContent));
  assert.equal(recs().length, 2);
});

test('playback through this browser or by hand stays one choice away; a mic on the gateway only goes with the streamer', async () => {
  await open({ state: BYPASS, query: '?method=mic&subject=speaker' });
  assert.equal(await page.isChecked('input[name="play"][value="streamer"]'), true, 'the streamer by default');
  await at('how');
  assert.equal(await page.isVisible('#streamer-help'), true);
  assert.match(await page.textContent('#mic-where'), /Recording on Studio Mac: Umik-1/);
  await page.check('input[name="play"][value="browser"]');
  assert.equal(await page.isVisible('#browser-help'), true);
  assert.equal(await page.isVisible('#streamer-help'), false);
  assert.match(await page.textContent('#why'), /records only what the streamer plays/);
  await at('run');
  await page.click('#why button:has-text("Play through the DEQX streamer")');
  assert.equal(await page.isChecked('input[name="play"][value="streamer"]'), true);
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  assert.deepEqual(page.errors, []);
});
