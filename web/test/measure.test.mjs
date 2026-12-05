// Tune 1 · Measure: what (speaker, driver, seat) then how (the DEQX mic in setup mode, or any mic through normal
// playback), against the mock gateway. Ports setup.test (sweeps), average.test (positions) and record.test (any mic),
// with getUserMedia replaced by a fake microphone (an oscillator whose level the test controls).
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, sampleMeasurement, analysisMeasurements } from './mockgateway.mjs';
import { retakeParams } from '../static/measlib.js';

let browser, mock, page, ctx;

before(async () => {
  browser = await chromium.launch({ channel: 'chrome', headless: true, args: ['--autoplay-policy=no-user-gesture-required'] });
});
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

const DEVICES = [
  { kind: 'audioinput', id: 'builtin', label: 'MacBook Pro Microphone (Built-in)' },
  { kind: 'audioinput', id: 'umik', label: 'Umik-1  Gain: 18dB (2752:0007)' },
  { kind: 'audiooutput', id: 'default', label: 'Default' },
  { kind: 'audiooutput', id: 'spk', label: 'MacBook Pro Speakers (Built-in)' },
];
const CALS = [
  { id: '7012345-0', name: '7012345.txt', angle: 0, serial: '7012345', sensFactorDb: -1.378, points: 613, lowHz: 10, highHz: 20000 },
  { id: '7012345-90', name: '7012345_90deg.txt', angle: 90, serial: '7012345', sensFactorDb: -1.378, points: 613, lowHz: 10, highHz: 20000 },
];

async function open({ setup = true, state = {}, query = '', width = 1280, secure = true, amplitude = 0.3, storage, ...opts } = {}) {
  // No mic on the gateway's computer: these tests record in the browser (measure-auto.test covers the gateway's).
  mock = await startMock(state, { capture: { host: 'Studio Mac', devices: [], want: 'umik', problem: 'no input devices' }, ...opts });
  mock.setup = setup;
  mock.sweepMs = 20;
  if (setup) mock.push({ source: 'setup' });
  ctx = await browser.newContext({ viewport: { width, height: 1000 } });
  await ctx.addInitScript(({ secure, amplitude, devices, storage }) => {
    if (storage && !sessionStorage.getItem('seeded')) { sessionStorage.setItem('seeded', '1'); for (const [k, v] of Object.entries(storage)) localStorage.setItem(k, v); }
    if (!secure) Object.defineProperty(window, 'isSecureContext', { value: false });
    window.__gum = [];
    window.__granted = false;
    const md = navigator.mediaDevices;
    if (!md) return;
    md.enumerateDevices = async () => devices.map((d) => ({ kind: d.kind, deviceId: d.id, groupId: 'g', label: window.__granted ? d.label : '' }));
    md.getUserMedia = async (c) => {
      window.__gum.push(JSON.parse(JSON.stringify(c)));
      window.__granted = true;
      const ac = new AudioContext({ sampleRate: 48000 });
      const osc = ac.createOscillator();
      osc.frequency.value = 997;
      const g = ac.createGain();
      g.gain.value = amplitude;
      window.__fakeGain = g;
      const dst = ac.createMediaStreamDestination();
      osc.connect(g).connect(dst);
      osc.start();
      const track = dst.stream.getAudioTracks()[0];
      const id = (c.audio.deviceId && c.audio.deviceId.exact) || devices[0].id;
      track.getSettings = () => ({ deviceId: id, sampleRate: 48000, channelCount: 1 });
      return dst.stream;
    };
  }, { secure, amplitude, devices: DEVICES, storage });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + 'measure.html' + query);
  await page.waitForSelector('body[data-ready]');
  if (await page.isVisible('[data-screen="choose"]')) await pick('room', 'manual'); // a deep link lands in Manual by itself
}

// The wizard's screens: a control is reached by going to its screen first.
async function at(screen) {
  if (!(await page.isVisible(`[data-screen="${screen}"]`))) await page.click(`#wiz [data-go="${screen}"]`);
}

// Tune's two choices: what to correct (speaker or room), then Auto or Manual.
async function pick(job, mode) { await page.click(`#pick-${job}`); await page.click(`#pick-${mode}`); }
const writes = (key) => mock.writes.filter((w) => w.key === key);
// The sweeps' bodies less their run identity (context.run), which runs() returns and one test checks.
const sweeps = () => writes('POST /api/measure/sweep').map((w) => { const { run, ...b } = w.body; return b; });
const runs = () => writes('POST /api/measure/sweep').map((w) => w.body.run);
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
async function sweepPosition(n) {
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  const before = sweeps().length;
  await at('run');
  await page.click('#run');
  await until(() => sweeps().length === before + 2, `the two sweeps of position ${n}`);
  await page.waitForFunction((n) => document.querySelector(`#steps li:nth-child(${n})`).dataset.state === 'done', n);
}
// Opens the browser's microphone and plays through this browser (the streamer path is measure-auto.test's).
async function allowMic() {
  await at('mic');
  if ((await page.getAttribute('#mic-ext', 'aria-checked')) !== 'true') await page.click('#mic-ext');
  await page.click('#allow');
  await page.waitForFunction(() => document.body.dataset.live === 'true' && document.querySelector('#allow').hidden);
  await at('how');
  await page.check('input[name="play"][value="browser"]');
}
const stored = () => page.waitForFunction(() => /Stored as/.test(document.querySelector('#stage').textContent), null, { timeout: 20000 });

// ---- the DEQX mic, setup mode ---------------------------------------------------------------------------------------

test('without setup mode the sweep says why, inline, and its fix turns setup mode on', async () => {
  await open({ setup: false });
  await at('how');
  assert.equal(await page.locator('#subjects [aria-checked="true"]').getAttribute('data-subject'), 'seat', 'the seat is the default subject');
  assert.equal(await page.getAttribute('#mic-deqx', 'aria-checked'), 'true', 'the DEQX mic by default');
  await at('run');
  assert.equal(await page.locator('#run').isDisabled(), true);
  const why = page.locator('#why');
  assert.match(await why.innerText(), /Needs setup mode/);
  await why.getByRole('button', { name: 'Turn on setup mode' }).click();
  await until(() => writes('POST /api/setup').length === 1, 'setup on');
  assert.deepEqual(writes('POST /api/setup')[0].body, { on: true });
  await page.waitForFunction(() => !document.querySelector('#run').disabled, null, { timeout: 6000 });
  assert.equal(await why.isVisible(), false);
  await at('mic');
  assert.match(await page.locator('#mode-text').innerText(), /Setup mode is on/);
  assert.deepEqual(page.errors, []);
});

test('the seat plan shows the chosen positions, the first current', async () => {
  await open();
  await at('run');
  assert.equal(await page.locator('#plan-map .pos').count(), 5, 'five positions by default');
  await at('how');
  await page.selectOption('#positions', '3');
  await at('run');
  assert.equal(await page.locator('#plan-map .pos').count(), 3);
  assert.equal(await page.locator('#steps li').count(), 3);
  assert.match(await page.locator('#plan-map .pos').first().getAttribute('class'), /current/);
  assert.match(await page.locator('#steps li').first().innerText(), /Centre/);
  await at('how');
  await page.selectOption('#positions', '9');
  await at('run');
  assert.equal(await page.locator('#plan-map .pos').count(), 9);
  assert.match(await page.locator('#steps').innerText(), /15 cm higher/);
});

test('each seat position sweeps left then right with its subject; the group is built and leads to Room EQ', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await page.fill('#group-name', 'seat');
  await at('run');
  assert.equal(await page.locator('#run').innerText(), 'Sweep position 1 (L then R)');
  await sweepPosition(1);
  assert.deepEqual(sweeps(), [
    { channel: -1, levelDb: -32, name: 'seat pos 1 L', filter: 'flat', filterChannels: [2], purpose: 'design', subject: 'seat' },
    { channel: -2, levelDb: -32, name: 'seat pos 1 R', filter: 'flat', filterChannels: [3], purpose: 'design', subject: 'seat' },
  ]);
  await at('run');
  assert.equal(await page.locator('#run').innerText(), 'Sweep position 2 (L then R)');
  assert.match(await page.locator('#plan-map .pos').nth(1).getAttribute('class'), /current/);
  assert.match(await page.locator('#plan-map .pos').first().getAttribute('class'), /done/);
  assert.match(await page.locator('#run-count').innerText(), /1 of 3 done/);
  // The session in progress is kept for the stepper, which shows it.
  const session = JSON.parse(await page.evaluate(() => localStorage.getItem('odx.measure.session')));
  assert.deepEqual([session.name, session.total, session.done], ['seat', 3, 1]);
  await page.waitForFunction(() => document.querySelector('.tune-tab[data-tab="2"] .tab-meta')?.textContent === '1 of 3 positions');
  assert.match(await page.locator('#page-sub').innerText(), /Session seat · 2 sweeps so far/);
  await sweepPosition(2);
  await sweepPosition(3);
  await until(() => writes('PUT /api/measure-groups/seat').length === 1, 'the group');
  assert.deepEqual(writes('PUT /api/measure-groups/seat')[0].body, { left: ['m1', 'm3', 'm5'], right: ['m2', 'm4', 'm6'] });
  await page.waitForSelector('#done:not([hidden])');
  assert.equal(await page.getAttribute('#done-link', 'href'), 'roomeq.html?group=seat');
  assert.equal(await page.evaluate(() => localStorage.getItem('odx.measure.session')), null, 'a finished session is no longer in progress');
  await at('run');
  assert.match(await page.locator('#why').innerText(), /Every position is done/);
  assert.deepEqual(page.errors, []);
});

test('a session in progress survives a reload', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await sweepPosition(1);
  await page.reload();
  await page.waitForSelector('body[data-ready]');
  await at('run');
  assert.equal(await page.locator('#steps li').count(), 3);
  assert.equal(await page.locator('#steps li').first().getAttribute('data-state'), 'done');
  assert.equal(await page.locator('#run').innerText(), 'Sweep position 2 (L then R)');
});

test('a reloaded session continues the same run: one id, the takes counted on from where they were', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await sweepPosition(1);
  await page.reload();
  await page.waitForSelector('body[data-ready]');
  await sweepPosition(2);
  await page.locator('#steps li').nth(0).getByRole('button', { name: 'Redo' }).click();
  await until(() => sweeps().length === 6, 'the redo sweeps');
  const r = runs();
  assert.equal(new Set(r.map((x) => x.id)).size, 1, `one run across the reload: ${r.map((x) => x.id)}`);
  assert.deepEqual(r.map((x) => [x.pos, x.take]), [[1, 1], [1, 1], [2, 1], [2, 1], [1, 2], [1, 2]]);
});

test('a reload after the left was swept and the right failed: the retry is the right\'s second take, in the same run', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  mock.sweepFail = (b) => (b.channel === -2 ? { status: 502, error: 'the unit failed the sweep' } : null);
  await at('run');
  await page.click('#run');
  await until(() => sweeps().length === 2, 'the left and the failed right sweep');
  await page.waitForFunction(() => /left swept/.test(document.querySelector('#steps li').textContent));
  mock.sweepFail = null;
  await page.reload();
  await page.waitForSelector('body[data-ready]');
  await at('run');
  assert.equal(await page.locator('#run').innerText(), 'Sweep position 1, right', 'the left sweep is kept across the reload');
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  await page.click('#run');
  await until(() => sweeps().length === 3, 'the retry');
  const [l, r1, r2] = runs();
  assert.ok(r1.id === l.id && r2.id === l.id, `one run: ${[l.id, r1.id, r2.id]}`);
  assert.deepEqual([r2.pos, r2.take], [1, 2]);
  assert.equal(sweeps()[2].channel, -2);
});

test('a position can be redone, replacing its sweeps, or skipped', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await sweepPosition(1);
  await at('run');
  await page.locator('#steps li').nth(0).getByRole('button', { name: 'Redo' }).click();
  await until(() => sweeps().length === 4, 'the redo sweeps');
  await until(() => writes('DELETE /api/measure/m1').length === 1 && writes('DELETE /api/measure/m2').length === 1, 'the replaced sweeps deleted');
  await page.locator('#steps li').nth(1).getByRole('button', { name: 'Skip' }).click();
  assert.equal(await page.locator('#steps li').nth(1).getAttribute('data-state'), 'skipped');
  assert.match(await page.locator('#plan-map .pos').nth(1).getAttribute('class'), /skipped/);
  assert.equal(await page.locator('#run').innerText(), 'Sweep position 3 (L then R)');
  await sweepPosition(3);
  await until(() => writes('PUT /api/measure-groups/seat').length === 1, 'the group');
  assert.deepEqual(writes('PUT /api/measure-groups/seat')[0].body, { left: ['m3', 'm5'], right: ['m4', 'm6'] });
});

test('two positions are enough to average early', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '5');
  await at('run');
  assert.equal(await page.locator('#finish').isDisabled(), true);
  await sweepPosition(1);
  await at('run');
  assert.equal(await page.locator('#finish').isDisabled(), true, 'one position is not an average');
  await sweepPosition(2);
  await at('run');
  await page.click('#finish');
  await until(() => writes('PUT /api/measure-groups/seat').length === 1, 'the group');
  assert.deepEqual(writes('PUT /api/measure-groups/seat')[0].body, { left: ['m1', 'm3'], right: ['m2', 'm4'] });
});

test('a level above the ceiling or a bad outputs pair blocks the sweep inline, with a fix', async () => {
  await open();
  await at('how');
  await page.fill('#level', '-10');
  await page.waitForFunction(() => document.querySelector('#run').disabled);
  await at('run');
  assert.match(await page.locator('#why').innerText(), /limited to −20 dB/);
  await page.locator('#why').getByRole('button', { name: 'Use −20 dB' }).click();
  assert.equal(await page.inputValue('#level'), '-20');
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  await at('how');
  await page.fill('#outputs', '2');
  await page.waitForFunction(() => document.querySelector('#run').disabled);
  await at('run');
  assert.match(await page.locator('#why').innerText(), /left and right outputs/);
  assert.equal(sweeps().length, 0);
});

test('a sweep the unit refuses leaves the position to run again', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  mock.setup = false; // the unit left setup mode: the mock refuses with 409
  await at('run');
  await page.click('#run');
  await until(() => sweeps().length === 1, 'the refused sweep');
  await page.locator('.toast', { hasText: /setup mode/ }).waitFor();
  assert.equal(await page.locator('#steps li').first().getAttribute('data-state'), 'current');
  assert.equal(writes('PUT /api/measure-groups/seat').length, 0);
});

test('a redo keeps the old sweeps when another stored group still uses them', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await sweepPosition(1);
  mock.groups.push({ name: 'earlier seat', left: ['m1'], right: ['m2'], missing: [] });
  await at('run');
  await page.locator('#steps li').nth(0).getByRole('button', { name: 'Redo' }).click();
  await until(() => sweeps().length === 4, 'the redo sweeps');
  await page.waitForFunction(() => /earlier seat/.test(document.querySelector('#stage').textContent));
  assert.match(await page.locator('#stage').innerText(), /kept/);
  assert.equal(mock.writes.filter((w) => w.key.startsWith('DELETE /api/measure/')).length, 0);
});

test('a focused Redo button keeps its focus across status updates', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await sweepPosition(1);
  await page.waitForTimeout(1200);
  await page.evaluate(() => {
    const b = document.querySelector('#steps li button');
    b.dataset.marker = 'same node';
    b.focus();
  });
  mock.push({ volumeDb: -40 });
  await page.evaluate(() => fetch('/api/state'));
  await page.waitForTimeout(300);
  const focused = await page.evaluate(() => ({ label: document.activeElement.getAttribute('aria-label'), marker: document.activeElement.dataset.marker }));
  assert.deepEqual(focused, { label: 'Redo position 1', marker: 'same node' });
});

test('when the left sweep succeeds and the right fails, the retry sweeps only the right', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  mock.sweepFail = (b) => (b.channel === -2 ? { status: 502, error: 'the unit failed the sweep' } : null);
  await at('run');
  await page.click('#run');
  await until(() => sweeps().length === 2, 'the left and the failed right sweep');
  await page.waitForFunction(() => /left swept/.test(document.querySelector('#steps li').textContent));
  await at('run');
  assert.equal(await page.locator('#steps li').first().getAttribute('data-state'), 'current');
  assert.equal(await page.locator('#run').innerText(), 'Sweep position 1, right');
  mock.sweepFail = null;
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  await page.click('#run');
  await until(() => sweeps().length === 3, 'the retry');
  assert.deepEqual(sweeps()[2], { channel: -2, levelDb: -32, name: 'seat pos 1 R', filter: 'flat', filterChannels: [3], purpose: 'design', subject: 'seat' });
  // The retry is the right side's second take at position 1, in the same Manual run.
  const [l, r1, r2] = runs();
  assert.match(l.id, /^manual-\d{8}-\d{6}$/);
  assert.ok(r1.id === l.id && r2.id === l.id, 'one run');
  assert.deepEqual([l, r1, r2].map((x) => [x.kind, x.pos, x.take]), [['manual', 1, 1], ['manual', 1, 1], ['manual', 1, 2]]);
  await page.waitForFunction(() => document.querySelector('#steps li').dataset.state === 'done');
  assert.deepEqual(mock.measurements.map((m) => m.id).sort(), ['m1', 'm2'], 'no orphan left sweep');
  assert.equal(mock.writes.filter((w) => w.key.startsWith('DELETE')).length, 0);
});

test('Redo is disabled while setup mode is off or a sweep is running, and Stop stops it', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await sweepPosition(1);
  await at('run');
  const redo = page.locator('#steps li').nth(0).getByRole('button', { name: 'Redo' });
  assert.equal(await redo.isDisabled(), false);
  mock.setup = false;
  mock.push({ source: 'optical1' });
  await page.waitForFunction(() => document.querySelector('#steps li button').disabled);
  mock.setup = true;
  mock.running = true;
  mock.stage = 'play';
  mock.push({ source: 'setup' });
  await page.waitForFunction(() => /Sweep playing/.test(document.querySelector('#stage').textContent));
  assert.equal(await redo.isDisabled(), true, 'a sweep is running');
  await at('run');
  assert.equal(await page.locator('#steps li').nth(1).getByRole('button', { name: 'Skip' }).isDisabled(), false, 'skipping sweeps nothing');
  await page.click('#stop');
  await until(() => writes('POST /api/measure/stop').length === 1, 'stop');
});

test('a speaker at 1 m: the whole side through its outputs, named for it, then the result', async () => {
  await open();
  await subject('speaker');
  await at('run');
  assert.equal(await page.locator('#steps').isVisible(), false, 'no mic positions for a speaker');
  assert.equal(await page.inputValue('#output'), '-1');
  assert.equal(await page.inputValue('#name'), 'speaker left 1 m');
  assert.equal(await page.inputValue('#outputs'), '2');
  await at('how');
  assert.equal(await page.locator('#output option[value="6"]').evaluate((o) => o.disabled), true, 'the tweeter is never swept');
  await at('run');
  await page.click('#run');
  await until(() => sweeps().length === 1, 'the sweep');
  assert.deepEqual(sweeps()[0], { channel: -1, levelDb: -32, name: 'speaker left 1 m', filter: 'flat', filterChannels: [2], purpose: 'design', subject: 'speaker' });
  await page.waitForFunction(() => /Stored as/.test(document.querySelector('#stage').textContent));
  assert.match(await page.locator('#stage').innerText(), /mic peak −8\.4 dBFS, first reflection 3\.25 ms/);
  await at('run');
  assert.equal(await page.locator('#scope polyline.trace.l').count(), 1);
  assert.match(await page.locator('#badge').innerText(), /Good take · peak −8\.4 dBFS/);
  assert.equal(await page.getAttribute('#open-library', 'href'), 'library.html?id=m1');
  assert.match(await page.locator('#legend').innerText(), /First reflection 3\.25 ms/);
  assert.equal(await page.locator('#takes li').count(), 1);
  // Right side, one output: no measurement filter.
  await at('how');
  await page.click('#side-R');
  await at('how');
  await page.selectOption('#output', '3');
  assert.equal(await page.inputValue('#name'), 'speaker right 1 m (output 4)');
  await at('run');
  await page.click('#run');
  await until(() => sweeps().length === 2, 'the second sweep');
  assert.deepEqual(sweeps()[1], { channel: 3, levelDb: -32, name: 'speaker right 1 m (output 4)', filter: '', filterChannels: [], purpose: 'design', subject: 'speaker' });
  await page.waitForFunction(() => document.querySelectorAll('#scope polyline.prev').length === 0 && document.querySelectorAll('#scope polyline.trace.r').length === 1);
  assert.deepEqual(page.errors, []);
});

test('a driver near-field: quieter by default, named for the driver', async () => {
  await open();
  await subject('driver');
  assert.equal(await page.inputValue('#level'), '-56');
  assert.equal(await page.inputValue('#output'), '4');
  assert.equal(await page.inputValue('#name'), 'L mid near-field');
  await at('how');
  await page.click('#side-R');
  await at('how');
  await page.selectOption('#output', '1');
  assert.equal(await page.inputValue('#name'), 'R sub near-field');
  await page.fill('#name', 'R lower woofer');
  await at('run');
  await page.click('#run');
  await until(() => sweeps().length === 1, 'the sweep');
  assert.deepEqual(sweeps()[0], { channel: 1, levelDb: -56, name: 'R lower woofer', filter: '', filterChannels: [], purpose: 'design', subject: 'driver' });
});

test('a whole side through the active profile\'s filter, as a tagged validation measurement', async () => {
  await open();
  await subject('speaker');
  await at('how');
  assert.equal(await page.locator('#filter-hint').isVisible(), false);
  await page.selectOption('#filter', 'profile');
  assert.match(await page.locator('#filter-hint').innerText(), /EQ in setup mode is unverified/);
  await page.fill('#tag', 'cmp-7');
  // A tag means checking something: the purpose follows unless chosen.
  await page.waitForFunction(() => document.querySelector('#purpose').value === 'validation');
  assert.match(await page.locator('#purpose-note').innerText(), /tag/);
  await at('run');
  await page.click('#run');
  await until(() => sweeps().length === 1, 'the sweep');
  assert.deepEqual(sweeps()[0], { channel: -1, levelDb: -32, name: 'speaker left 1 m', filter: 'profile', filterChannels: [2], purpose: 'validation', subject: 'speaker', tag: 'cmp-7' });
});

test('purpose: inferred from what and how, and overridable', async () => {
  await open();
  assert.equal(await page.inputValue('#purpose'), 'design', 'setup mode measures without the correction');
  await method('mic');
  // The mock unit plays one EQ band: the seat through normal playback checks the fix.
  await page.waitForFunction(() => document.querySelector('#purpose').value === 'validation');
  await at('how');
  assert.match(await page.locator('#purpose-note').innerText(), /seat through normal playback while 1 EQ band play/);
  await page.selectOption('#purpose', 'design');
  assert.match(await page.locator('#purpose-note').innerText(), /Set by you/);
  await method('unit');
  assert.equal(await page.inputValue('#purpose'), 'design');
  await method('mic');
  assert.equal(await page.inputValue('#purpose'), 'design', 'the choice stays');
});

test('noisy takes are hidden with a count, repeat takes numbered, and Retake re-runs one 6 dB louder', async () => {
  await open({ measurements: analysisMeasurements() });
  await at('run');
  const names = await page.locator('#takes .take-name').allInnerTexts();
  assert.ok(names.includes('L upper woofer near-field · take 2'), names.join(' | '));
  assert.ok(!names.some((n) => /take 1$/.test(n)), 'the noisy take 1 is hidden');
  assert.equal(await page.locator('#noisy-label').innerText(), 'Show noisy takes (1)');
  await at('run');
  await page.check('#show-noisy');
  const noisy = page.locator('#takes li[data-id="nfLbad"]');
  assert.match(await noisy.innerText(), /mostly noise/);
  await noisy.getByRole('button', { name: /^Retake/ }).click();
  assert.equal(await page.locator('#retake').isVisible(), true);
  assert.match(await page.locator('#retake-text').innerText(), /L upper woofer near-field[\s\S]*−50 dB \(6 dB louder: it was mostly noise\)/);
  assert.equal(await page.inputValue('#level'), '-50');
  assert.equal(await page.locator('#run').innerText(), 'Retake L upper woofer near-field');
  await page.click('#run');
  await until(() => sweeps().length === 1, 'the retake');
  assert.deepEqual(sweeps()[0], { channel: 2, levelDb: -50, name: 'L upper woofer near-field', filter: '', filterChannels: [], purpose: 'design', subject: 'driver' });
  await page.waitForFunction(() => document.querySelector('#retake').hidden);
  // The new take is the third of that name.
  await page.waitForFunction(() => [...document.querySelectorAll('#takes .take-name')].some((n) => n.textContent === 'L upper woofer near-field · take 3'));
});

test('a Retake link prefills the page, its level capped at the sweep ceiling', async () => {
  const ms = analysisMeasurements().map((m) => (m.id === 'nfLbad' ? { ...m, levelDb: -23 } : m));
  const q = retakeParams(ms.find((m) => m.id === 'nfLbad'), { maxSweepDb: -20 });
  await open({ measurements: ms, query: `?${q}` });
  await at('how');
  assert.equal(await page.locator('#subjects [aria-checked="true"]').getAttribute('data-subject'), 'driver');
  assert.equal(await page.inputValue('#level'), '-20');
  await at('run');
  assert.equal(await page.locator('#retake').isVisible(), true);
  await page.click('#run');
  await until(() => sweeps().length === 1, 'the retake');
  assert.equal(sweeps()[0].levelDb, -20);
  assert.equal(sweeps()[0].channel, 2);
});

test('the impulse view shows the window, and dragging it re-reads only the response', async () => {
  await open();
  await subject('speaker');
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => /Stored as/.test(document.querySelector('#stage').textContent));
  await at('run');
  await page.click('#tab-impulse');
  await page.waitForSelector('#scope .gate', { state: 'attached' });
  assert.equal(await page.locator('#gate-ms').innerText(), '3.15');
  assert.equal(await page.locator('#gate-hz').innerText(), '317');
  await page.locator('#scope .gate-grab').scrollIntoViewIfNeeded(); // the last sweep sits below the run view
  const box = await page.locator('#scope .gate-grab').boundingBox();
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();
  await page.mouse.move(box.x + 120, box.y + box.height / 2, { steps: 4 });
  await page.mouse.up();
  await page.waitForFunction(() => document.querySelector('#gate-ms').textContent !== '3.15');
  for (let i = 0; i < 50 && !mock.gets.some((g) => g.includes('gate=')); i++) await page.waitForTimeout(20);
  assert.ok(mock.gets.some((g) => /\/api\/measure\/m1\?gate=\d[\d.]*&h=0$/.test(g)), `re-windowing must not refetch the impulse: ${mock.gets}`);
});

test('an impulse WAV can be imported as a measurement', async () => {
  await open();
  const fakeWav = Buffer.from('RIFF....WAVEfmt ....');
  await at('how');
  await page.click('#import-box summary');
  await page.setInputFiles('#imp-meas-file', { name: 'left.wav', mimeType: 'audio/wav', buffer: fakeWav });
  await page.fill('#imp-meas-name', 'REW left');
  await page.selectOption('#imp-meas-channel', '3');
  await page.click('#imp-meas-go');
  await until(() => writes('POST /api/import/measurement').length === 1, 'the import');
  assert.deepEqual(writes('POST /api/import/measurement')[0].body, { name: 'REW left', channel: 3, wav: fakeWav.toString('base64') });
  await page.waitForFunction(() => document.querySelectorAll('#scope polyline.trace').length === 1);
  assert.equal(await page.locator('#import-box').getAttribute('open'), null);
});

test('Compare\'s "Measure this" (tag and validation) opens the seat with any mic, as a validation session', async () => {
  await open({ setup: false, query: '?tag=cmp-7&purpose=validation' });
  await at('how');
  assert.equal(await page.locator('#subjects [aria-checked="true"]').getAttribute('data-subject'), 'seat');
  assert.notEqual(await page.inputValue('#device'), 'dq:', 'a mic through normal playback');
  assert.equal(await page.inputValue('#purpose'), 'validation');
  assert.equal(await page.inputValue('#tag'), 'cmp-7');
  assert.equal(await page.inputValue('#group-name'), 'check cmp-7');
  await at('run');
  assert.match(await page.locator('#why').innerText(), /Pick the microphone[\s\S]*Use a mic on this device/, 'through the streamer, once a mic is picked');
  assert.equal(await page.isChecked('input[name="play"][value="streamer"]'), true);
  // record.html?tag= arrives here with method=mic.
  await page.goto(mock.url + 'measure.html?tag=cmp-9&method=mic');
  await page.waitForSelector('body[data-ready]');
  assert.equal(await page.inputValue('#tag'), 'cmp-9');
  assert.equal(await page.inputValue('#purpose'), 'validation');
});

test('fits a phone, with the plan and the steps', async () => {
  await open({ width: 390, measurements: analysisMeasurements() });
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow <= 0, `page scrolls sideways by ${overflow}px`);
  await method('mic');
  await subject('speaker');
  const overflow2 = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow2 <= 0, `mic panel scrolls sideways by ${overflow2}px`);
  assert.deepEqual(page.errors, []);
});

// ---- any microphone, normal playback (record.test) -------------------------------------------------------------------

test('over plain http the page says the mic cannot be used here, and still offers the upload', async () => {
  await open({ secure: false, query: '?method=mic&play=browser' });
  await at('mic');
  assert.equal(await page.locator('#insecure').isVisible(), true);
  assert.match(await page.locator('#insecure').innerText(), /localhost/);
  await page.waitForFunction(() => document.querySelector('#secure-url').textContent.includes(':7342/measure.html'));
  assert.equal(await page.locator('#allow').isDisabled(), true);
  await at('run');
  assert.equal(await page.locator('#run').isDisabled(), true);
  assert.match(await page.locator('#why').innerText(), /secure page/);
  assert.equal(await page.locator('#why').getByRole('button', { name: 'Open the secure page' }).count(), 1);
  await at('how');
  await page.click('#upload-box summary');
  assert.equal(await page.locator('#upload').isVisible(), true);
  assert.deepEqual(page.errors, []);
});

test('finds the UMIK-1, opens it with every voice processing stage off, and notes its fixed gain', async () => {
  await open({ query: '?method=mic&play=browser', capture: { host: 'Studio Mac', devices: [], want: 'umik', problem: 'no input devices' } });
  await at('run');
  assert.match(await page.locator('#why').innerText(), /Allow the microphone/);
  await page.locator('#why').getByRole('button', { name: 'Use the microphone' }).click();
  await page.waitForFunction(() => document.body.dataset.live === 'true' && document.querySelector('#device').value === 'br:umik');
  assert.deepEqual(await page.$$eval('#device optgroup:first-of-type option', (os) => os.map((o) => o.value)), ['br:builtin', 'br:umik']);
  const gum = await page.evaluate(() => window.__gum);
  const last = gum[gum.length - 1].audio;
  assert.deepEqual(last.deviceId, { exact: 'umik' });
  assert.equal(last.echoCancellation, false);
  assert.equal(last.noiseSuppression, false);
  assert.equal(last.autoGainControl, false);
  await at('mic');
  assert.equal(await page.locator('#umik-note').isVisible(), true);
  assert.match(await page.locator('#umik-note').innerText(), /fixed gain[\s\S]*playback volume/);
  assert.match(await page.locator('#input-facts').innerText(), /48 kHz/);
  await at('run');
  assert.equal(await page.locator('#run').isDisabled(), false);
  await at('mic');
  await page.selectOption('#device', 'br:builtin');
  await page.waitForFunction(() => document.querySelector('#umik-note').hidden);
  assert.deepEqual(page.errors, []);
});

test('the meter shows the input level, and clipping latches a warning', async () => {
  await open({ query: '?method=mic', amplitude: 0.3 });
  await allowMic();
  await page.waitForFunction(() => Math.abs(parseFloat(document.querySelector('#level-db').textContent.replace('−', '-')) + 10.5) < 0.6);
  await at('mic');
  assert.equal(await page.locator('#clip-text').innerText(), 'No clipping');
  await page.evaluate(() => { window.__fakeGain.gain.value = 1.5; });
  await page.waitForFunction(() => document.body.dataset.clipped === 'true');
  assert.match(await page.locator('#clip-text').innerText(), /Clipping/);
  await page.evaluate(() => { window.__fakeGain.gain.value = 0.1; });
  await page.waitForTimeout(300);
  assert.equal(await page.evaluate(() => document.body.dataset.clipped), 'true');
  await page.click('#clip');
  assert.equal(await page.evaluate(() => document.body.dataset.clipped), 'false');
});

test('calibration: picked by the mic\'s aim (90° at the seat, 0° at a speaker), SPL from its sensitivity, a file can be added', async () => {
  await open({ query: '?method=mic', cals: CALS });
  assert.equal(await page.inputValue('#cal'), '7012345-90', 'the seat: mic aimed at the ceiling');
  await subject('speaker');
  assert.equal(await page.inputValue('#cal'), '7012345-0');
  await allowMic();
  await page.waitForFunction(() => !document.querySelector('#level-spl').hidden && document.querySelector('#spl-db').textContent === '100');
  await at('mic');
  await page.selectOption('#cal', '');
  await page.waitForFunction(() => document.querySelector('#level-spl').hidden);
  await page.setInputFiles('#cal-file', { name: '8000123_90deg.txt', mimeType: 'text/plain', buffer: Buffer.from('"Sens Factor =-0.5dB, SERNO: 8000123"\n20 0\n20000 1\n') });
  await page.waitForFunction(() => document.querySelector('#cal').value === '8000123-90');
  const w = writes('POST /api/mic/cal');
  assert.equal(w.length, 1);
  assert.equal(w[0].body.fileName, '8000123_90deg.txt');
  assert.match(w[0].body.text, /SERNO: 8000123/);
});

test('plays the sweep in the browser, records it and shows the measurement with its distortion', async () => {
  await open({ state: { profile: 'listening room' }, query: '?method=mic&subject=speaker', cals: CALS }); // a profile with a bypass: the speaker is measured uncorrected
  await allowMic();
  await at('how');
  await page.selectOption('#seconds', '2');
  await page.fill('#name', 'left speaker umik');
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => /Playing and recording/.test(document.querySelector('#stage').textContent));
  await stored();
  assert.ok(mock.gets.some((g) => g.startsWith('/api/sweep.wav?') && /ch=L/.test(g) && /seconds=2/.test(g) && /fs=48000/.test(g)), JSON.stringify(mock.gets));
  const [w] = recs();
  assert.equal(w.channel, -1);
  assert.equal(w.name, 'left speaker umik');
  assert.equal(w.cal, '7012345-0');
  assert.equal(w.subject, 'speaker');
  assert.equal(w.purpose, 'design', 'a speaker is not a check of the room fix');
  assert.equal(w.sweep.seconds, 2);
  assert.equal(w.sweep.marker, false);
  assert.equal(w.fileChannel, undefined);
  const wav = Buffer.from(w.wav, 'base64');
  assert.equal(wav.toString('ascii', 0, 4), 'RIFF');
  assert.equal(wav.readUInt16LE(20), 3);
  assert.equal(wav.readUInt16LE(22), 1);
  assert.equal(wav.readUInt32LE(24), 48000);
  const frames = wav.readUInt32LE(40) / 4;
  const total = 0.5 + 2 + 1;
  assert.ok(frames >= (total + 1) * 48000 * 0.97 && frames <= (total + 2) * 48000, `${frames} frames`);
  let peak = 0;
  for (let i = 0; i < frames; i += 7) peak = Math.max(peak, Math.abs(wav.readFloatLE(44 + 4 * i)));
  assert.ok(peak > 0.2, `recorded peak ${peak}`);
  await page.waitForFunction(() => document.querySelectorAll('#scope polyline.trace').length === 1);
  await at('run');
  assert.match(await page.locator('#facts').innerText(), /1\.234 s into the recording[\s\S]*7012345\.txt/);
  assert.match(await page.locator('#legend').innerText(), /dB SPL/);
  assert.equal(await page.getAttribute('#open-library', 'href'), 'library.html?id=rec1');
  assert.ok(mock.gets.includes('/api/measure/rec1/distortion'));
  assert.match(await page.locator('#facts').innerText(), /THD at 1 kHz\s+0\.33 %/);
  await page.click('#tab-distortion');
  assert.equal(await page.locator('#scope polyline.trace').count(), 3);
  assert.equal(await page.locator('#scope polyline.target').count(), 1, 'the noise floor');
  assert.match(await page.locator('#legend').innerText(), /THD[\s\S]*2nd harmonic[\s\S]*3rd harmonic/);
  assert.deepEqual(page.errors, []);
});

test('"I\'ll play it myself" offers the file with a marker on the right side, and counts down', async () => {
  await open({ query: '?method=mic&subject=driver' });
  await allowMic();
  await at('how');
  await page.click('#side-R');
  await at('how');
  await page.selectOption('#output', '3');
  await page.check('input[name="play"][value="self"]');
  assert.equal(await page.locator('#self-help').isVisible(), true);
  const href = await page.getAttribute('#download', 'href');
  assert.match(href, /^\/api\/sweep\.wav\?/);
  assert.match(href, /marker=true/);
  assert.match(href, /ch=R/);
  await page.selectOption('#seconds', '10');
  assert.match(await page.getAttribute('#download', 'href'), /seconds=10/);
  await at('run');
  assert.equal(await page.locator('#run').innerText(), 'Count down and record');
  await page.click('#run');
  await page.waitForFunction(() => /Start playback of the right sweep in 3/.test(document.querySelector('#stage').textContent));
  await at('run');
  await page.click('#stop');
  assert.equal(await page.locator('#stage').innerText(), 'Cancelled.');
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  assert.equal(recs().length, 0);
});

test('a recording made elsewhere can be uploaded, and the gateway\'s refusal is shown', async () => {
  await open({ secure: false, query: '?method=mic&subject=speaker' });
  mock.replies['POST /api/measure/recording'] = { status: 400, body: { error: 'bad request: the recording clipped (peak 0.0 dBFS); turn the playback down and measure again' } };
  const file = Buffer.from('RIFF....WAVEfmt fake');
  await at('how');
  await page.click('#side-R');
  await at('how');
  await page.click('#upload-box summary');
  await page.setInputFiles('#rec-file', { name: 'rec.wav', mimeType: 'audio/wav', buffer: file });
  await page.fill('#rec-file-channel', '1');
  await page.click('#upload');
  await page.waitForFunction(() => /clipped/.test(document.querySelector('#stage').textContent));
  assert.match(await page.locator('#stage').innerText(), /^the recording clipped/);
  const [w] = recs();
  assert.equal(w.wav, file.toString('base64'));
  assert.equal(w.fileChannel, 1);
  assert.equal(w.channel, -2);
  assert.equal(w.subject, 'speaker');
  assert.equal(w.sweep.seconds, 5);
});

test('purpose and tag go with a recording', async () => {
  await open({ query: '?method=mic&subject=speaker' });
  await allowMic();
  await at('how');
  await page.selectOption('#seconds', '2');
  await page.selectOption('#purpose', 'validation');
  await page.fill('#tag', 'cmp-3');
  await at('run');
  await page.click('#run');
  await stored();
  const [w] = recs();
  assert.equal(w.purpose, 'validation');
  assert.equal(w.tag, 'cmp-3');
});

test('seat positions with any mic: left then right as validation, a skip, and the group opens in Validate', async () => {
  await open({ setup: false, query: '?tag=cmp-7' });
  await at('how');
  assert.match(await page.locator('#context').innerText(), /tweeter protected allpass, 1 EQ band, Master −32\.5 dB/);
  await at('run');
  assert.equal(await page.locator('#steps li').count(), 5, 'five positions by default');
  assert.equal(await page.locator('#run').isDisabled(), true, 'no measuring before the mic is allowed');
  await allowMic();
  await at('how');
  await page.selectOption('#seconds', '2');
  await page.selectOption('#positions', '3');
  await page.fill('#group-name', 'after A');
  await at('run');
  assert.equal(await page.locator('#run').innerText(), 'Measure position 1 (L then R)');
  await page.click('#run');
  await page.waitForFunction(() => document.querySelector('#steps li').dataset.state === 'done', null, { timeout: 30000 });
  assert.deepEqual(recs().map((w) => [w.channel, w.name, w.purpose, w.tag, w.subject]), [[-1, 'after A pos 1 L', 'validation', 'cmp-7', 'seat'], [-2, 'after A pos 1 R', 'validation', 'cmp-7', 'seat']]);
  assert.match(await page.locator('#run').innerText(), /position 2/);
  await page.click('#skip');
  assert.equal(await page.locator('#steps li').nth(1).getAttribute('data-state'), 'skipped');
  assert.equal(await page.locator('#finish').innerText(), 'Save 1 position now');
  await page.click('#finish');
  await page.waitForSelector('#done:not([hidden])');
  const [g] = writes('PUT /api/measure-groups/after%20A');
  assert.deepEqual(g.body, { left: ['rec1'], right: ['rec2'] });
  assert.equal(await page.getAttribute('#done-link', 'href'), 'validate.html?group=after%20A');
  assert.deepEqual(page.errors, []);
});

test('replacing an existing group asks first', async () => {
  await open({ setup: false, query: '?tag=cmp-7', groups: [{ name: 'check cmp-7', left: ['x'], right: ['y'], missing: [] }] });
  await allowMic();
  await at('how');
  await page.selectOption('#seconds', '2');
  await page.selectOption('#positions', '3');
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => document.querySelector('#steps li').dataset.state === 'done', null, { timeout: 30000 });
  await page.click('#finish');
  await page.locator('dialog.dlg', { hasText: 'Replace the group "check cmp-7"?' }).waitFor();
  await page.getByRole('button', { name: 'Cancel' }).click();
  await page.waitForTimeout(100);
  assert.equal(writes('PUT /api/measure-groups/check%20cmp-7').length, 0);
  await page.click('#finish');
  await page.getByRole('button', { name: 'Replace it' }).click();
  await until(() => writes('PUT /api/measure-groups/check%20cmp-7').length === 1, 'the replaced group');
});

test('a wireless playback path (AirPlay, Bluetooth) records longer to cover its delay, and is remembered', async () => {
  await open({ state: { profile: 'listening room' }, query: '?method=mic&subject=speaker', cals: CALS }); // a profile with a bypass: the speaker is measured uncorrected
  await allowMic();
  await at('how');
  await page.selectOption('#seconds', '2');
  await page.selectOption('#path', 'wireless');
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => /Playing and recording \((\d+) s\)/.test(document.querySelector('#stage').textContent));
  const shown = Number((await page.locator('#stage').innerText()).match(/\((\d+) s\)/)[1]);
  assert.ok(shown >= 6, `recording only ${shown} s for a 2 s sweep over a wireless path`);
  await stored();
  await page.reload();
  await page.waitForSelector('body[data-ready]');
  assert.equal(await page.inputValue('#path'), 'wireless');
});

test('a stored measurement elsewhere does not break the page (sample with an unknown output)', async () => {
  await open({ measurements: [{ ...sampleMeasurement(), id: 'x1', at: new Date().toISOString() }] });
  await at('run');
  assert.equal(await page.locator('#takes li').count(), 1);
  assert.deepEqual(page.errors, []);
});

// ---- review fixes (2026-11-11) ----------------------------------------------------------------------------------------

test('a position can be redone after the group is saved, and the group follows the redo', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await page.fill('#group-name', 'seat');
  await sweepPosition(1);
  await sweepPosition(2);
  await sweepPosition(3);
  await until(() => writes('PUT /api/measure-groups/seat').length === 1, 'the group');
  await page.waitForSelector('#done:not([hidden])');
  await page.waitForFunction(() => !document.querySelector('#steps li button[aria-label="Redo position 1"]')?.disabled);
  await at('run');
  await page.locator('#steps li').nth(0).getByRole('button', { name: 'Redo' }).click();
  await until(() => sweeps().length === 8, 'the redo sweeps');
  await until(() => writes('PUT /api/measure-groups/seat').length === 2, 'the group updated');
  assert.deepEqual(writes('PUT /api/measure-groups/seat')[1].body, { left: ['m7', 'm3', 'm5'], right: ['m8', 'm4', 'm6'] });
  // The replaced sweeps go once the group no longer uses them.
  await until(() => writes('DELETE /api/measure/m1').length === 1 && writes('DELETE /api/measure/m2').length === 1, 'the replaced sweeps deleted');
  assert.equal(await page.locator('.dlg').count(), 0, 'its own group is updated without asking');
  assert.deepEqual(page.errors, []);
});

test('a plain click on the window line asks for nothing', async () => {
  await open();
  await subject('speaker');
  await at('run');
  await page.click('#run');
  await page.waitForFunction(() => /Stored as/.test(document.querySelector('#stage').textContent));
  await at('run');
  await page.click('#tab-impulse');
  await page.waitForSelector('#scope .gate', { state: 'attached' });
  await page.locator('#scope .gate-grab').scrollIntoViewIfNeeded(); // the last sweep sits below the run view
  const box = await page.locator('#scope .gate-grab').boundingBox();
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();
  await page.mouse.up();
  await page.waitForTimeout(200);
  assert.deepEqual(mock.gets.filter((g) => g.includes('gate=')), [], 'no re-windowing on a click');
  assert.equal(await page.locator('#gate-ms').innerText(), '3.15');
});

test('uploaded recordings at the seat count as the position\'s sides, like recorded ones', async () => {
  await open({ secure: false, query: '?method=mic&subject=seat' });
  await at('how');
  await page.selectOption('#positions', '3');
  await page.fill('#group-name', 'up');
  await page.click('#upload-box summary');
  const up = async () => {
    await at('how');
    const n = recs().length;
    await page.setInputFiles('#rec-file', { name: 'rec.wav', mimeType: 'audio/wav', buffer: Buffer.from('RIFF....WAVEfmt fake') });
    await page.click('#upload');
    await until(() => recs().length === n + 1, 'the upload');
  };
  await up();
  assert.equal(recs()[0].channel, -1);
  await page.waitForFunction(() => /right still to do/.test(document.querySelector('#steps li').textContent));
  // The row's Skip refuses a position whose left side is in, as the main Skip does.
  await at('run');
  const skip = page.locator('#steps li').nth(0).getByRole('button', { name: 'Skip' });
  if (await skip.count()) await skip.click();
  assert.notEqual(await page.locator('#steps li').nth(0).getAttribute('data-state'), 'skipped');
  await up();
  assert.equal(recs()[1].channel, -2);
  await page.waitForFunction(() => document.querySelector('#steps li').dataset.state === 'done');
  const s = JSON.parse(await page.evaluate(() => localStorage.getItem('odx.measure.session')));
  assert.equal(s.steps[0].L, 'rec1');
  assert.equal(s.steps[0].R, 'rec2');
});

test('Undo skip is kept in the session in progress', async () => {
  await open();
  await at('how');
  await page.selectOption('#positions', '3');
  await sweepPosition(1);
  await at('run');
  await page.locator('#steps li').nth(1).getByRole('button', { name: 'Skip' }).click();
  const stateOf = async () => JSON.parse(await page.evaluate(() => localStorage.getItem('odx.measure.session'))).steps[1].state;
  assert.equal(await stateOf(), 'skipped');
  await page.locator('#steps li').nth(1).getByRole('button', { name: 'Undo skip' }).click();
  assert.equal(await stateOf(), 'pending');
});

// docs/DESIGN.md, "Write classes": the unit's engine sweeps at its Master (measure, level); a sweep through the DEQX's
// streamer, recorded here or by a mic on the gateway's computer, is measure, stream and level; a recording the
// listener plays themselves makes no write.
test('a take needs the write classes of the way it is measured', async () => {
  await open({ query: '?method=unit&subject=driver' });
  await at('run');
  assert.equal(await page.getAttribute('#run', 'data-writes'), 'measure level');
  await ctx.close();
  mock.close();
  await open({ query: '?method=mic&subject=driver' });
  await allowMic();
  await at('how');
  await page.check('input[name="play"][value="streamer"]');
  await at('run');
  assert.equal(await page.getAttribute('#run', 'data-writes'), 'measure stream level');
  await at('how');
  await page.check('input[name="play"][value="self"]');
  await at('run');
  assert.equal(await page.getAttribute('#run', 'data-writes'), null);
});
