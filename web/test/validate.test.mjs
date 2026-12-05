// Tune 3 · Validate (validate.html): what is validated, the target, Measure now (the seat through the streamer, with
// the wizard's microphone list and engine), the answer per side, past validations, and the report (GET /api/validate)
// from picked groups or sweeps, never typed IDs. Headless Chrome against the mock gateway.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, contextMeasurements } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); });

const PROFILES = [{ name: 'maple_v3' }, { name: 'theirs' }, { name: 'tweeter_protected_allpass' }];
const GROUPS = [
  { name: 'seat', left: ['dL'], right: ['dR'], missing: [] },
  { name: 'after A', left: ['vA-L'], right: ['vA-R'], missing: [] },
  { name: 'after B', left: ['vB-L'], right: ['vB-R'], missing: [] },
];
const ROOM = [{ Fc: 120, dB: -3, Q: 2 }]; // the mock's starting bands

async function open(query = '', { width = 1280, groups = [], measurements = contextMeasurements(), prefs, state = {}, sets, media = null, ...opts } = {}) {
  mock = await startMock({ profiles: PROFILES, ...state }, { measurements, groups, prefs, sets, ...opts });
  ctx = await browser.newContext({ viewport: { width, height: 1000 } });
  if (media) await fakeMedia(ctx, media);
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e));
  await page.goto(mock.url + 'validate.html' + query);
  await page.waitForSelector('body[data-ready]');
}

// This device's microphones, faked: {granted (the browser allowed them before: labels show), remembered (the last
// pick, as Measure keeps it under odx.mic)}. getUserMedia records a quiet tone and is logged in window.__gum.
const DEVICES = [{ id: 'builtin', label: 'MacBook Air Microphone (Built-in)' }, { id: 'umik', label: 'Umik-1  Gain: 18dB (2752:0007)' }];
async function fakeMedia(c, { granted = false, remembered = null }) {
  await c.addInitScript(([devices, granted0, remembered0]) => {
    if (remembered0 && !sessionStorage.getItem('seeded')) { localStorage.setItem('odx.mic', JSON.stringify(remembered0)); sessionStorage.setItem('seeded', '1'); }
    window.__granted = granted0 || sessionStorage.getItem('granted') === '1'; // a grant lasts, as the browser keeps it
    window.__gum = [];
    const md = navigator.mediaDevices;
    if (!md) return;
    md.enumerateDevices = async () => devices.map((d) => ({ kind: 'audioinput', deviceId: d.id, groupId: 'g', label: window.__granted ? d.label : '' }));
    md.getUserMedia = async (cs) => {
      window.__granted = true;
      sessionStorage.setItem('granted', '1');
      window.__gum.push(cs);
      const ac = new AudioContext({ sampleRate: 48000 });
      const osc = ac.createOscillator();
      const g = ac.createGain();
      g.gain.value = 0.1;
      const dst = ac.createMediaStreamDestination();
      osc.connect(g).connect(dst);
      osc.start();
      const track = dst.stream.getAudioTracks()[0];
      const id = (cs.audio.deviceId && cs.audio.deviceId.exact) || devices[0].id;
      track.getSettings = () => ({ deviceId: id, sampleRate: 48000, channelCount: 1 });
      return dst.stream;
    };
  }, [DEVICES, granted, remembered]);
}

const validateGets = () => mock.gets.filter((g) => g.startsWith('/api/validate?')).map((g) => new URLSearchParams(g.split('?')[1]));
// The query of the report the page shows (past validations' scores are read with reports of their own).
const shownQuery = async () => new URLSearchParams(await page.evaluate(() => document.body.dataset.report));
const reported = () => page.waitForFunction(() => document.querySelector('#vf-verdict').dataset.pass !== '');
const writes = (key) => mock.writes.filter((w) => w.key === key);
const keys = () => mock.writes.map((w) => w.key);
const detail = () => page.evaluate(() => { document.querySelector('#vf-detail').open = true; });
const earlier = () => page.evaluate(() => { document.querySelector('#vf-earlier').open = true; });

// ---- what is validated, the target --------------------------------------------------------------------------------

test('it validates what plays now, against the target that EQ set was designed to', async () => {
  await open('', { state: { profile: 'maple_v3' }, sets: [{ name: 'room', bands: ROOM, target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)' } }, { name: 'flat', bands: [] }] });
  assert.match(await page.locator('#vf-what-chips').innerText(), /Profile\s*maple v3[\s\S]*EQ\s*room/);
  assert.match(await page.locator('#vf-what-note').innerText(), /What plays now/);
  assert.equal(await page.locator('#vf-target').inputValue(), 'set:room');
  assert.match(await page.locator('#vf-target option:checked').innerText(), /^Harman .* what “room” was designed to/);
  assert.match(await page.locator('#vf-target-why').innerText(), /designed to/);
  assert.equal(await page.locator('#vf-tolpick').inputValue(), '25-500:3', '±3 dB over the room EQ\'s range');
  // Another EQ set without a target: the default, saying why.
  await page.click('#vf-pick-other');
  await page.selectOption('#vf-play-eq', 'set:flat');
  assert.equal(await page.locator('#vf-target').inputValue(), 'default');
  assert.match(await page.locator('#vf-target-why').innerText(), /“flat” does not say which target/);
  // An older set named after its target: read from the name.
  await page.click('#vf-use-now');
  assert.equal(await page.locator('#vf-target').inputValue(), 'set:room');
  assert.deepEqual(page.errors, []);
});

test('an EQ set saved before sets kept their target has it read from its name', async () => {
  await open('', { state: { profile: 'maple_v3', peq: [{ Fc: 50, dB: -4, Q: 3 }] }, sets: [{ name: 'target B&K 1974 2026-11-01 20:00', bands: [{ Fc: 50, dB: -4, Q: 3 }] }] });
  assert.equal(await page.locator('#vf-target').inputValue(), 'set:target B&K 1974 2026-11-01 20:00');
  assert.match(await page.locator('#vf-target-why').innerText(), /Read from the name of “target B&K 1974/);
});

// ---- Measure now -------------------------------------------------------------------------------------------------

const HARMAN_ROOM = [{ name: 'room', bands: ROOM, target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)' } }, { name: 'flat', bands: [] }];

test('Measure now: the level, then left and right at the seat as validation, a group, and the verdict per side', async () => {
  await open('', { state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, measurements: [] });
  assert.equal(await page.locator('#vf-device').inputValue(), 'gw:Umik-1  Gain: 18dB', 'the gateway\'s measurement mic, as the wizard picks it');
  assert.match(await page.locator('#vf-mic-where').innerText(), /Recording on Studio Mac/);
  assert.equal(await page.locator('#vf-level').inputValue(), 'find', 'no level measured well yet: find it');
  await page.click('#vf-go');
  await page.waitForFunction(() => !document.querySelector('#vf-answer').hidden && /Left:/.test(document.querySelector('#vf-score-L').textContent), null, { timeout: 20000 });
  const auto = writes('POST /api/measure/auto').map((w) => w.body);
  // One level probe (deleted), then the left and right takes, each with what it is for and the target.
  assert.equal(auto.length, 3);
  assert.equal(auto[0].sweep.seconds, 2);
  assert.ok(writes(`DELETE /api/measure/${'auto1'}`).length + keys().filter((k) => k.startsWith('DELETE /api/measure/')).length >= 1, 'the probe is deleted');
  const [l, r] = auto.slice(1);
  assert.deepEqual([l.side, r.side], ['L', 'R']);
  assert.equal(l.name, 'Validate · room · maple v3 · L');
  assert.equal(r.name, 'Validate · room · maple v3 · R');
  for (const b of [l, r]) {
    assert.equal(b.purpose, 'validation');
    assert.equal(b.subject, 'seat');
    assert.match(b.tag, /^validate \d{4}-\d\d-\d\d \d\d:\d\d$/);
    assert.deepEqual(b.target, { id: 'harman2013', set: 'room' });
    assert.equal(b.levelDb, -40);
    assert.equal(b.device, 'Umik-1  Gain: 18dB');
    assert.match(b.run.id, /^validate-\d{8}-\d{6}$/);
    assert.deepEqual([b.run.kind, b.run.pos, b.run.take], ['validate', 1, 1]);
  }
  assert.equal(l.run.id, r.run.id, 'one run');
  const [g] = mock.writes.filter((w) => w.key.startsWith('PUT /api/measure-groups/validate'));
  assert.deepEqual(Object.keys(g.body), ['left', 'right']);
  // The report: that group, against the set's target; nothing was switched, so nothing put back.
  const q = await shownQuery();
  assert.equal(q.get('group'), l.tag);
  assert.equal(q.get('targetSet'), 'room');
  assert.equal(writes('POST /api/profile').length + writes('PUT /api/peq').length, 0);
  // Plain words first: per side, the score over the range the room EQ changes, the full range beside it.
  assert.match(await page.locator('#vf-score-L').innerText(), /^Left: 93% of third-octave bands 25–500 Hz within ±3 dB \(13 of 14\); biggest miss \+4\.4 dB at 40 Hz/);
  assert.match(await page.locator('#vf-score-R').innerText(), /^Right: all 14 third-octave bands 25–500 Hz within ±3 dB/);
  assert.match(await page.locator('#vf-full-R').innerText(), /full range 20 Hz–20 kHz \(not what the room EQ changes\)[\s\S]*3\.15 kHz/);
  assert.match(await page.locator('#vf-answer-verdict').innerText(), /scored: third octaves 25–500 Hz within ±3 dB/);
  assert.match(await page.locator('#vf-answer-context').innerText(), /Played: room · maple v3[\s\S]*Target: Harman/);
  assert.equal(await page.locator('#vf-res-L polygon.corridor').count(), 2, 'the scored corridor and the full range\'s');
  assert.equal(await page.locator('#vf-res-L polyline.trace.l').count(), 1);
  assert.equal(await page.locator('#vf-res-R polyline.trace.r').count(), 1);
  // The level is remembered, the run is a card of its own.
  assert.match(await page.locator('#vf-level option:checked').innerText(), /−40 dB Master, the last good level/);
  await page.waitForFunction(() => document.querySelectorAll('#vf-history-list .vf-run-card').length === 1);
  assert.match(await page.locator('.vf-run-card').innerText(), /93%[\s\S]*100%[\s\S]*room · maple v3[\s\S]*Target: Harman/, 'scored by the report just read');
  assert.match(page.url(), /group=validate/);
  assert.deepEqual(page.errors, []);
});

test('three positions averaged: the run asks for the mic to move between them', async () => {
  await open('', { state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, measurements: [] });
  await page.click('#vf-positions [data-n="3"]');
  await page.click('#vf-go');
  await page.locator('#run-prompt', { hasText: /position 2: 30 cm left/ }).waitFor();
  await page.click('#run-continue');
  await page.locator('#run-prompt', { hasText: /position 3: 30 cm right/ }).waitFor();
  await page.click('#run-continue');
  await page.waitForFunction(() => !document.querySelector('#vf-answer').hidden, null, { timeout: 20000 });
  const names = writes('POST /api/measure/auto').map((w) => w.body.name).slice(1);
  assert.deepEqual(names, ['L', 'R', 'L', 'R', 'L', 'R'].map((s, i) => `Validate · room · maple v3 · ${s} · pos ${Math.floor(i / 2) + 1}`));
  const [g] = mock.writes.filter((w) => w.key.startsWith('PUT /api/measure-groups/validate'));
  assert.equal(g.body.left.length, 3);
});

test('pick another: it switches to that profile and EQ for the measurement, then puts back what played', async () => {
  await open('', { state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, measurements: [] });
  await page.click('#vf-pick-other');
  await page.selectOption('#vf-play-profile', 'theirs');
  await page.selectOption('#vf-play-eq', 'off');
  assert.match(await page.locator('#vf-what-chips').innerText(), /theirs[\s\S]*EQ off/);
  await page.click('#vf-go');
  await page.waitForFunction(() => !document.querySelector('#vf-answer').hidden, null, { timeout: 20000 });
  // What the unit has is recorded by the gateway, then it is switched and measured, then one request puts it back.
  const seq = keys().filter((k) => ['POST /api/restore-point', 'POST /api/restore-point/restore', 'POST /api/profile', 'POST /api/peq/off', 'POST /api/peq/on', 'POST /api/measure/auto'].includes(k));
  assert.deepEqual(seq, ['POST /api/restore-point', 'POST /api/profile', 'POST /api/peq/off', 'POST /api/measure/auto', 'POST /api/measure/auto', 'POST /api/measure/auto', 'POST /api/restore-point/restore']);
  assert.deepEqual(writes('POST /api/profile').map((w) => w.body), [{ name: 'theirs', bypass: false }]);
  assert.deepEqual([mock.unit.profile, mock.unit.peqOff, mock.unit.peq], ['maple_v3', false, ROOM], 'what played is back');
  assert.equal(writes('POST /api/measure/auto')[1].body.name, 'Validate · EQ off · theirs · L');
  // The run's target: "EQ off" has no set, so the default.
  assert.deepEqual(writes('POST /api/measure/auto')[1].body.target, { id: 'default' });
  assert.match(await page.locator('#vf-what-chips').innerText(), /theirs[\s\S]*EQ off/, 'the choice stays for another run');
  assert.deepEqual(page.errors, []);
});

test('Stop puts back what played: the EQ set picked comes off and the bands that played return', async () => {
  await open('', { state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, measurements: [], });
  mock.autoMs = 1500;
  await page.click('#vf-pick-other');
  await page.selectOption('#vf-play-profile', 'maple_v3');
  await page.selectOption('#vf-play-eq', 'set:flat');
  await page.click('#vf-go');
  await page.waitForFunction(() => !document.querySelector('#vf-stop').hidden);
  await page.waitForFunction(() => /Level probe|Sweep/.test(document.querySelector('#run-log').textContent));
  await page.click('#vf-stop');
  await page.locator('#vf-run-status', { hasText: /Stopped\. What played before is back\./ }).waitFor({ timeout: 10000 });
  assert.equal(writes('POST /api/peq/sets/flat/apply').length, 1);
  assert.equal(writes('POST /api/restore-point/restore').length, 1, 'one request: the gateway puts it back');
  assert.equal(writes('PUT /api/peq').length, 0, 'the page writes no put-back of its own');
  assert.deepEqual(mock.unit.peq, ROOM);
  assert.equal(mock.restorePoint, null);
  assert.equal(writes('POST /api/profile').length, 0, 'the profile already played');
  assert.ok(writes('POST /api/play/stop').length >= 1, 'the streamer is stopped');
  assert.equal(await page.locator('#vf-go').isVisible(), true);
  assert.deepEqual(page.errors, []);
});

test('a switch that fails puts back what did switch and says so', async () => {
  await open('', { state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, measurements: [] });
  mock.replies['POST /api/peq/off'] = { status: 502, body: { error: 'unit refused' } };
  await page.click('#vf-pick-other');
  await page.selectOption('#vf-play-profile', 'theirs');
  await page.selectOption('#vf-play-eq', 'off');
  await page.click('#vf-go');
  await page.locator('#vf-run-status', { hasText: /Not finished: unit refused/ }).waitFor();
  assert.deepEqual(writes('POST /api/profile').map((w) => w.body.name), ['theirs']);
  assert.equal(writes('POST /api/restore-point/restore').length, 1);
  assert.equal(mock.unit.profile, 'maple_v3', 'the gateway put the profile back');
  assert.equal(writes('POST /api/measure/auto').length, 0, 'nothing measured');
});

test('pick another: the profile, its bypass and both profiles\' EQ all come back from one call; the run leaves no Undo', async () => {
  const THEIRS = [{ Fc: 200, dB: -2, Q: 1.4 }];
  const profiles = [{ name: 'maple_v3', hasBypass: true }, { name: 'theirs' }, { name: 'tweeter_protected_allpass' }];
  await open('', { state: { profiles, profile: 'maple_v3', bypassed: true }, sets: HARMAN_ROOM, measurements: [], profileEQ: { theirs: { peq: THEIRS, peqOff: false, stash: null } } });
  await page.click('#vf-pick-other');
  await page.selectOption('#vf-play-profile', 'theirs');
  await page.selectOption('#vf-play-eq', 'set:flat');
  await page.click('#vf-go');
  await page.waitForFunction(() => !document.querySelector('#vf-answer').hidden, null, { timeout: 20000 });
  const point = writes('POST /api/restore-point');
  assert.equal(point.length, 1);
  assert.equal(point[0].body.reason, 'validate');
  assert.ok(keys().indexOf('POST /api/restore-point') < keys().indexOf('POST /api/profile'), `recorded before the first write: ${keys()}`);
  for (const k of ['POST /api/profile', 'POST /api/peq/sets/flat/apply']) assert.ok(mock.tagged.includes(`${k} ${point[0].body.run}`), `${k} is the run's own: ${mock.tagged}`);
  assert.deepEqual(writes('POST /api/restore-point/restore').map((w) => w.body), [{ id: 'rp1', run: point[0].body.run }], 'one call, naming the run');
  assert.equal(keys().at(-1), 'POST /api/restore-point/restore', 'and nothing after it: no write of the page\'s own');
  assert.equal(writes('PUT /api/peq').length + writes('POST /api/undo/drop').length, 0);
  assert.deepEqual(writes('POST /api/profile').map((w) => w.body), [{ name: 'theirs', bypass: false }]);
  assert.deepEqual([mock.unit.profile, mock.unit.bypassed, mock.unit.peqOff], ['maple_v3', true, false], 'the profile and its bypass');
  assert.deepEqual(mock.unit.peq, ROOM, 'its EQ');
  assert.deepEqual(mock.profileEQ.theirs.peq, THEIRS, 'theirs keeps its own bands');
  assert.equal(mock.undoSnap, null, 'the undo step held the validated set: dropped by the gateway');
  assert.equal(mock.restorePoint, null);
  assert.equal(await page.evaluate(() => localStorage.getItem('odx.tune.restore')), null);
  assert.equal(await page.isVisible('#restore-banner'), false);
});

test('pick another: when the unit\'s EQ could not be read after the switch, the gateway refuses the run\'s write to it, nothing is measured and the profile goes back', async () => {
  await open('', { state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, measurements: [] });
  mock.staleAfter = ['theirs'];
  await page.click('#vf-pick-other');
  await page.selectOption('#vf-play-profile', 'theirs');
  await page.selectOption('#vf-play-eq', 'set:flat');
  await page.click('#vf-go');
  await page.locator('#vf-run-status', { hasText: /Not finished: the EQ of "theirs" could not be recorded before this run's write, so it could not be put back afterwards/ }).waitFor();
  assert.deepEqual(writes('POST /api/profile').map((w) => w.body.name), ['theirs']);
  assert.equal(writes('POST /api/restore-point/restore').length, 1);
  assert.equal(mock.unit.profile, 'maple_v3');
  assert.deepEqual(mock.unit.peq, ROOM);
  assert.equal(writes('PUT /api/peq').length + writes('POST /api/measure/auto').length, 0);
});

test('pick another: the page going away mid-run sends the one restore, and the next page finds the profile and both EQs back', async () => {
  const THEIRS = [{ Fc: 200, dB: -2, Q: 1.4 }];
  await open('', { state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, measurements: [], profileEQ: { theirs: { peq: THEIRS, peqOff: false, stash: null }, maple_v3: { peq: ROOM, peqOff: false, stash: null } } });
  mock.autoMs = 1500;
  await page.click('#vf-pick-other');
  await page.selectOption('#vf-play-profile', 'theirs');
  await page.selectOption('#vf-play-eq', 'set:flat');
  await page.click('#vf-go');
  await page.waitForFunction(() => /Level probe|Sweep/.test(document.querySelector('#run-log').textContent));
  assert.equal(await page.evaluate(() => localStorage.getItem('odx.tune.restore')), null, 'the gateway holds the record');
  assert.equal(mock.restorePoint.reason, 'validate');
  assert.equal(mock.unit.profile, 'theirs');
  const n = mock.writes.length;
  await page.goto('about:blank');
  for (let i = 0; i < 300 && mock.restorePoint; i++) await page.waitForTimeout(20);
  await page.waitForTimeout(200);
  const after = mock.writes.slice(n).map((w) => w.key).filter((k) => /^(PUT \/api\/peq$|POST \/api\/peq\/|POST \/api\/profile|POST \/api\/undo|POST \/api\/restore-point\/(restore|release)$)/.test(k));
  assert.deepEqual(after, ['POST /api/restore-point/restore'], 'one request as the page went: the profile is not left for the next page');
  assert.equal(mock.unit.profile, 'maple_v3');
  assert.deepEqual(mock.unit.peq, ROOM);
  assert.deepEqual(mock.profileEQ.theirs.peq, THEIRS);
  await page.goto(mock.url + 'validate.html');
  await page.waitForSelector('body[data-ready]');
  assert.equal(await page.isVisible('#restore-banner'), false);
});

test('Measure now waits for a microphone, and says why', async () => {
  await open('', { state: { profile: 'maple_v3' }, capture: { host: 'Studio Mac', devices: [], want: 'umik', problem: 'no input devices' } });
  await page.waitForFunction(() => document.querySelector('#vf-mic-where').textContent !== 'Looking for microphones…');
  assert.equal(await page.locator('#vf-go').isDisabled(), true);
  assert.match(await page.locator('#vf-go-why').innerText(), /Pick the microphone/);
});

// The microphone is Measure's: one model (micrec.js MicPicker) and the last pick kept (odx.mic). On Alex's setup the
// gateway's computer has no measurement mic (its one input is a USB audio interface) and the measurement mic is on the laptop in hand:
// Validate used to say "No measurement mic found" there even after Measure had recorded with the laptop's UMIK, since
// each page kept its own choice and neither remembered it.
const MINI = { host: 'Studio Mac', devices: [{ index: 0, name: 'USB Audio Device' }], want: 'umik', problem: 'no input device matches "umik"' };

test('the mic picked in Measure on this device is the one Validate starts with, opened on Measure now', async () => {
  await open('', { state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, measurements: [], capture: MINI, media: { granted: true, remembered: { where: 'browser', deviceId: 'umik', label: 'Umik-1  Gain: 18dB (2752:0007)' } } });
  await page.waitForFunction(() => document.querySelector('#vf-device').value === 'br:umik');
  assert.match(await page.locator('#vf-mic-where').innerText(), /Recording in this browser: Umik-1/);
  assert.equal(await page.locator('#vf-go').isDisabled(), false, 'nothing to allow again');
  assert.deepEqual(await page.evaluate(() => window.__gum), [], 'not opened on load');
  await page.click('#vf-go');
  await page.waitForFunction(() => window.__gum.length > 0);
  const gum = await page.evaluate(() => window.__gum);
  assert.deepEqual(gum[0].audio.deviceId, { exact: 'umik' }, 'the remembered mic opens with the click');
  await page.waitForFunction(() => document.querySelectorAll('#run-log li').length > 0);
  await page.click('#vf-stop');
  assert.deepEqual(page.errors, []);
});

test('without a mic on the gateway and none picked before, Validate says where to find one; picking one is remembered', async () => {
  await open('', { state: { profile: 'maple_v3' }, measurements: [], capture: MINI, media: { granted: false } });
  await page.waitForFunction(() => document.querySelector('#vf-mic-where').textContent !== 'Looking for microphones…');
  assert.match(await page.locator('#vf-mic-where').innerText(), /No measurement mic found on Studio Mac \(its inputs: USB Audio Device\)\. Pick one, or use a mic on this device\./);
  await page.click('#vf-allow');
  await page.waitForFunction(() => document.querySelector('#vf-device').value === 'br:umik');
  assert.deepEqual(JSON.parse(await page.evaluate(() => localStorage.getItem('odx.mic'))), { where: 'browser', deviceId: 'umik', label: 'Umik-1  Gain: 18dB (2752:0007)' });
  // Measure, next, starts with it too.
  await page.goto(mock.url + 'measure.html?job=room');
  await page.waitForSelector('body[data-ready]');
  await page.waitForFunction(() => document.querySelector('#device').value === 'br:umik');
  assert.deepEqual(page.errors, []);
});

// ---- the result is of what plays (from review) ---------------------------------------------------------

test('without an address it opens on the newest validation of what plays now, named by what plus when', async () => {
  await open('', { groups: GROUPS, state: { profile: 'maple_v3' }, sets: HARMAN_ROOM });
  await reported();
  assert.equal((await shownQuery()).get('group'), 'after A', 'maple v3 with "room" plays: its validation, not the newer one of "theirs"');
  assert.equal(await page.locator('#vf-stale').isHidden(), true);
  assert.match(await page.locator('#vf-answer-context').innerText(), /Played: room · maple v3[\s\S]*Target: Harman/);
  // The verdict read is kept for Tune's step 3, with the measurements it is of.
  const v = JSON.parse(await page.evaluate(() => localStorage.getItem('odx.validate.verdict')));
  assert.deepEqual(v.ids.sort(), ['vA-L', 'vA-R']);
  assert.equal(typeof v.pass, 'boolean');
  assert.deepEqual(page.errors, []);
});

test('a result of something else is labelled out of date, says what it was for, and offers Measure now', async () => {
  await open('', { groups: GROUPS, state: { profile: 'tweeter_protected_allpass' }, sets: HARMAN_ROOM });
  await reported();
  assert.equal(await page.locator('#vf-stale').isVisible(), true);
  assert.match(await page.locator('#vf-stale').innerText(), /Out of date: this result is for room · theirs, against Harman, \d+ Nov, \d\d:\d\d\. Another profile plays now\./);
  assert.equal(await page.locator('#vf-answer-verdict').getAttribute('data-stale'), 'true');
  await page.click('#vf-stale button');
  await page.waitForFunction(() => { const r = document.querySelector('#vf-measure').getBoundingClientRect(); return r.top >= -1 && r.top < innerHeight / 2; });
  // Once that setup plays, it is current again.
  mock.push({ profile: 'theirs' });
  await page.waitForFunction(() => document.querySelector('#vf-stale').hidden);
  assert.equal(await page.locator('#vf-answer-verdict').getAttribute('data-stale'), 'false');
  // A target picked by hand that the result was not checked against: out of date too.
  await page.selectOption('#vf-target', 'flat');
  await page.waitForFunction(() => !document.querySelector('#vf-stale').hidden);
  assert.match(await page.locator('#vf-stale').innerText(), /Checked against another target/);
});

test('the bands below the speakers\' roll-off are shown apart and do not decide the verdict', async () => {
  await open('?group=after A&targetSet=room', { groups: GROUPS, state: { profile: 'maple_v3' }, sets: HARMAN_ROOM, rollOffHz: 37 });
  await reported();
  assert.match(await page.locator('#vf-answer-context').innerText(), /Scored 40–500 Hz at ±3 dB per third octave, from where the speakers roll off \(37 Hz\)/);
  assert.match(await page.locator('#vf-score-L').innerText(), /40–500 Hz/);
  assert.match(await page.locator('#vf-below-L').innerText(), /below the speakers' range \(they roll off at 37 Hz; not scored\): 25–31\.5 Hz/);
  assert.equal(await page.locator('#vf-res-L rect.below-range').count(), 1, 'the range below is shaded on the plot');
  await detail();
  assert.equal(await page.locator('#vf-band-rows tr[data-below="true"]').count(), 2, '25 and 31.5 Hz are marked below the range');
  assert.deepEqual(page.errors, []);
});

// ---- past validations -----------------------------------------------------------------------------------------------

test('past validations are cards: when, what played, the target used, the score; one opens its result', async () => {
  const ms = contextMeasurements();
  for (const m of ms) if (m.id.startsWith('vB')) m.context.target = { id: 'bk1974', name: 'B&K 1974' };
  await open('', { measurements: ms, sets: [{ name: 'room', bands: ROOM }] });
  await page.waitForSelector('body[data-history-scored]');
  const cards = page.locator('.vf-run-card');
  assert.equal(await cards.count(), 2, 'one run per playback context around the A/B');
  assert.match(await cards.nth(0).innerText(), /10 Nov, \d\d:\d\d[\s\S]*93%[\s\S]*100%[\s\S]*room · theirs[\s\S]*Target: B&K 1974 · 1 position/);
  assert.match(await cards.nth(1).innerText(), /room · maple v3[\s\S]*Target: —/, 'an older run recorded no target');
  await cards.nth(1).click();
  await page.waitForFunction(() => /vA-L/.test(location.search));
  const q = await shownQuery();
  assert.equal(q.get('left'), 'vA-L');
  assert.equal(q.get('right'), 'vA-R');
  assert.equal(q.get('targetSet'), 'room', 'an older run: the target of the set it played');
  await cards.nth(0).click();
  await page.waitForFunction(() => /vB-L/.test(location.search));
  assert.equal((await shownQuery()).get('target'), 'bk1974');
  assert.equal(await page.locator('#vf-target').inputValue(), 'bk1974');
  assert.deepEqual(page.errors, []);
});

// ---- the report, More detail and the earlier way in ----------------------------------------------------------------

test('a deep link (verify.html\'s address) runs the report: the answer, then tiles, curves, lamps and tables in More detail', async () => {
  await open('?left=vA-L&right=vA-R&designLeft=dL&designRight=dR&speakerLeft=spkL');
  await page.waitForFunction(() => document.querySelector('#vf-verdict').dataset.pass === 'false');
  const q = await shownQuery();
  assert.equal(q.get('left'), 'vA-L');
  assert.equal(q.get('designRight'), 'dR');
  assert.equal(q.get('speakerLeft'), 'spkL', 'an ID no picker offers is kept');
  // The pickers show the sweeps by name, not as typed IDs.
  assert.equal(await page.locator('#vf-after').inputValue(), 'pick');
  assert.match(await page.locator('#vf-left option:checked').innerText(), /^A pos 1 L · 10 Nov/);
  assert.equal(await page.locator('#vf-earlier').getAttribute('open'), '', 'design measurements: the earlier way in is open');
  assert.match(await page.locator('#vf-answer-verdict').innerText(), /Not yet/);
  await detail();
  // Tiles: share of the scored bands within tolerance per side, the worst miss, the prediction error.
  assert.equal(await page.locator('#tile-l b').innerText(), '93%');
  assert.match(await page.locator('#tile-l small').innerText(), /13 of 14/);
  assert.equal(await page.locator('#tile-r b').innerText(), '100%');
  assert.equal(await page.locator('#tile-worst b').innerText(), '+4.4 dB');
  assert.match(await page.locator('#tile-worst small').innerText(), /at 40 Hz, left/);
  assert.equal(await page.locator('#tile-pred b').innerText(), '1.0 dB rms');
  // The target with its corridor and the measured curve; failing bands marked on the plot and as red lamps.
  assert.equal(await page.locator('#vf-screen polygon.corridor').count(), 1);
  assert.equal(await page.locator('#vf-screen polyline.trace').count(), 1);
  assert.ok(await page.locator('#vf-screen circle.fail-mark').count() >= 1);
  assert.equal(await page.locator('#vf-lamps li').count(), 30, 'every third octave, 25 Hz–20 kHz');
  assert.ok(await page.locator('#vf-lamps li[data-pass="false"]').count() >= 1);
  assert.equal(await page.locator('#vf-band-rows tr').count(), 30);
  assert.match(await page.locator('#vf-band-rows tr[data-pass="false"]').first().innerText(), /40 Hz/);
  // Summary, decay before → after, pre-ringing with its step response.
  assert.match(await page.locator('#vf-lines').innerText(), /Left: 93% of third-octave bands 25–500 Hz/);
  assert.match(await page.locator('#vf-decay-rows').innerText(), /0\.80 s\s+0\.50 s/);
  assert.equal(await page.locator('#vf-step-screen polyline.step').count(), 1);
  assert.match(await page.locator('#vf-prering-text').innerText(), /−37\.5 dB[\s\S]*within the limit/);
  // The address stays linkable; the head links measuring by hand and listening.
  assert.match(page.url(), /left=vA-L/);
  assert.equal(await page.locator('#measure-after').getAttribute('href'), 'measure.html?subject=seat&purpose=validation&method=mic');
  assert.equal(await page.locator('#next').getAttribute('href'), 'compare.html');
  assert.deepEqual(page.errors, []);
});

test('each overlay draws what it says, and the side switch changes the side', async () => {
  await open('?left=vA-L&right=vA-R&designLeft=dL&designRight=dR');
  await reported();
  await detail();
  await page.click('#tab-predicted');
  assert.equal(await page.locator('#vf-screen polyline.pred').count(), 1);
  assert.match(await page.locator('#vf-legend').innerText(), /Predicted/);
  await page.click('#tab-before');
  assert.equal(await page.locator('#vf-screen polyline.before').count(), 1);
  assert.match(await page.locator('#vf-legend').innerText(), /Before the fix/);
  await page.click('#tab-lr');
  assert.equal(await page.locator('#vf-screen polyline.trace.l').count(), 1);
  assert.equal(await page.locator('#vf-screen polyline.trace.r').count(), 1);
  assert.match(await page.locator('#vf-legend').innerText(), /Right \(−0\.4 dB against left\)/);
  await page.click('#tab-spread');
  assert.equal(await page.locator('#vf-screen polyline.pos').count(), 1);
  assert.equal(await page.locator('#vf-screen polygon.band').count(), 1);
  await page.click('#vf-side button[data-side="R"]');
  assert.match(await page.locator('#vf-bands-side').innerText(), /Right side/);
  assert.equal(await page.locator('#vf-band-rows tr[data-pass="false"]').count(), 1, 'the right side misses only at the reflection notch, outside the scored range');
  assert.deepEqual(page.errors, []);
});

// A live measurement stores both speakers together (channel -3): Validate checks it as a part of its own, shown
// whole width as "Both speakers (L+R)", with its own tile and side button; left against right stays the two sides.
test('both speakers together is a part of its own: its answer, tile, side and sweep picker', async () => {
  const base = contextMeasurements();
  const vL = base.find((m) => m.id === 'vA-L');
  const both = { ...vL, id: 'vA-LR', name: 'A live Both', channel: -3, origin: 'live', at: '2026-11-10T21:03:00Z' };
  await open('?left=vA-L&right=vA-R&both=vA-LR', { measurements: [...base, both] });
  await reported();
  assert.equal((await shownQuery()).get('both'), 'vA-LR');
  assert.equal(await page.locator('#vf-fig-LR').isVisible(), true);
  assert.match(await page.locator('#vf-fig-LR figcaption').innerText(), /Both speakers \(L\+R\)/);
  assert.match(await page.locator('#vf-score-LR').innerText(), /^Both speakers: /);
  assert.equal(await page.locator('#vf-res-LR polyline.trace.lr').count(), 1);
  assert.equal(await page.locator('#vf-both').inputValue(), 'vA-LR', 'the picker offers it, apart from the sides');
  assert.equal(await page.locator('#vf-left option[value="vA-LR"]').count(), 0);
  await detail();
  assert.equal(await page.locator('#tile-lr').isVisible(), true);
  assert.match(await page.locator('#tile-lr b').innerText(), /%$/);
  await page.click('#vf-side button[data-side="LR"]');
  assert.match(await page.locator('#vf-bands-side').innerText(), /^Both speakers \(L\+R\)/);
  assert.match(await page.locator('#vf-legend').innerText(), /Both speakers, after/);
  assert.equal(await page.locator('#tab-lr').isDisabled(), false, 'left and right are both there');
  // Both alone: one part, no side switch and no left against right.
  await page.goto(mock.url + 'validate.html?both=vA-LR');
  await reported();
  assert.equal(await page.locator('#vf-fig-L').isVisible(), false);
  assert.equal(await page.locator('#vf-fig-LR').isVisible(), true);
  await detail();
  assert.equal(await page.locator('#tab-lr').isDisabled(), true);
  assert.equal(await page.locator('#tile-l b').innerText(), '–');
  assert.deepEqual(page.errors || [], []);
});

test('without an address it opens on the newest validation group and the newest design group, and runs', async () => {
  await open('', { groups: GROUPS });
  await reported();
  await earlier();
  assert.equal(await page.locator('#vf-after').inputValue(), 'g:after B');
  assert.match(await page.locator('#vf-after option:checked').innerText(), /^Validation · after B · 1 position/);
  assert.equal(await page.locator('#vf-design').inputValue(), 'g:seat');
  const q = await shownQuery();
  assert.equal(q.get('group'), 'after B');
  assert.equal(q.get('designGroup'), 'seat');
  assert.equal(await page.locator('#vf-none').isVisible(), false);
  // Design groups are not offered first for "after", and validation groups not first for "designed from".
  const after = await page.locator('#vf-after > option').allInnerTexts();
  assert.deepEqual(after.map((t) => t.split(' · ')[1] || t), ['after B', 'after A', 'Pick sweeps…']);
  assert.match(await page.locator('#vf-after optgroup').getAttribute('label'), /Other groups/);
  assert.match(page.url(), /group=after\+B/);
});

test('sweeps picked one per side, newest validation sweeps by default when there is no group', async () => {
  await open('');
  await reported();
  await earlier();
  assert.equal(await page.locator('#vf-after').inputValue(), 'pick');
  assert.equal(await page.locator('#vf-pick').isVisible(), true);
  assert.equal(await page.locator('#vf-left').inputValue(), 'vB-L');
  // Only validation seat sweeps of the side are offered.
  const left = await page.locator('#vf-left option').evaluateAll((os) => os.map((o) => o.value));
  assert.deepEqual(left, ['', 'vB-L', 'vA-L']);
  await page.selectOption('#vf-left', 'vA-L');
  await page.selectOption('#vf-right', 'vA-R');
  await page.selectOption('#vf-design', 'pick');
  await page.selectOption('#vf-dleft', 'dL');
  const designLeft = await page.locator('#vf-dleft option').evaluateAll((os) => os.map((o) => o.value));
  assert.deepEqual(designLeft, ['', 'dL', 'old']);
  await page.click('#vf-run');
  await page.waitForFunction(() => /left=vA-L/.test(location.search));
  const q = await shownQuery();
  assert.equal(q.get('left'), 'vA-L');
  assert.equal(q.get('right'), 'vA-R');
  assert.equal(q.get('designLeft'), 'dL');
  assert.equal(q.has('designRight'), false);
  assert.deepEqual(page.errors, []);
});

test('the form builds the query: group, EQ simulation, tolerance, target; without design no prediction', async () => {
  await open('?group=after%20A', {
    groups: GROUPS,
    prefs: { favourites: { profile: ['theirs'], eqset: [] } },
  });
  await reported();
  await earlier();
  await detail();
  assert.equal(await page.locator('#vf-pick').isVisible(), false, 'a group replaces the sweep pickers');
  assert.equal(await page.locator('#vf-design').inputValue(), '', 'an address without a design asks for none');
  assert.equal(await page.locator('#tab-predicted').isDisabled(), true, 'no design measurements: nothing predicted');
  assert.equal(await page.locator('#tile-pred b').innerText(), '–');
  assert.match(await page.locator('#vf-notes').innerText(), /No design measurements/);
  // Favourite profiles first and starred in "The fix".
  assert.deepEqual((await page.locator('#vf-profile option').allInnerTexts()).slice(0, 3), ['As measured', 'No profile filter', '★ theirs']);
  await page.click('#vf-more summary');
  await page.check('#vf-simulate');
  await page.fill('#vf-gain', '6');
  await page.selectOption('#vf-tolpick', 'custom');
  await page.fill('#vf-tol', '30-200:4,200-10000:2');
  await page.selectOption('#vf-target', 'dolby-music');
  await page.selectOption('#vf-profile', 'theirs');
  await page.click('#vf-run');
  await page.waitForFunction(() => /simulateEq/.test(location.search));
  let q = await shownQuery();
  assert.equal(q.get('group'), 'after A');
  assert.equal(q.get('simulateEq'), 'true');
  assert.equal(q.get('tol'), '30-200:4,200-10000:2');
  assert.equal(q.get('target'), 'dolby-music');
  assert.equal(q.get('roomGainDb'), '6');
  assert.equal(q.get('profile'), 'theirs');
  assert.equal(q.has('left'), false);
  await page.waitForFunction(() => /simulated/.test(document.querySelector('#vf-lines').textContent));
  assert.match(await page.locator('.vf-unverified').innerText(), /unverified/);
  await page.selectOption('#vf-design', 'g:seat');
  await page.click('#vf-run');
  await page.waitForFunction(() => !document.querySelector('#tab-predicted').disabled);
  q = await shownQuery();
  assert.equal(q.get('designGroup'), 'seat');
  // A preset tolerance is the default's (left out) or named; a refusal is shown, not swallowed.
  await page.selectOption('#vf-tolpick', '25-500:3');
  await page.click('#vf-run');
  await page.waitForFunction(() => !/tol=/.test(location.search));
  await page.selectOption('#vf-tolpick', '20-20000:3');
  mock.replies['GET /api/validate'] = { status: 404, body: { error: 'not found: no measurement "zz"' } };
  await page.click('#vf-run');
  await page.locator('.toast', { hasText: /no measurement "zz"/ }).waitFor();
  assert.equal(validateGets().at(-1).get('tol'), '20-20000:3');
  assert.deepEqual(page.errors, []);
});

test('the address keeps every report parameter verify.html took, and the new target ones', async () => {
  await open('?group=after%20A&designGroup=seat&profile=none&eq=off&simulateEq=true&tol=20-20000:3&speakerRight=spkR&preRingLimitDb=-30&kneeHz=80&tiltDbPerOct=-0.5&smooth=0.333&target=bk1974&fullTol=20-20000:5', { groups: GROUPS });
  await reported();
  const q = await shownQuery();
  for (const [k, v] of [['group', 'after A'], ['designGroup', 'seat'], ['profile', 'none'], ['eq', 'off'], ['simulateEq', 'true'], ['tol', '20-20000:3'], ['speakerRight', 'spkR'], ['preRingLimitDb', '-30'], ['kneeHz', '80'], ['tiltDbPerOct', '-0.5'], ['smooth', '0.333'], ['target', 'bk1974'], ['fullTol', '20-20000:5']]) {
    assert.equal(q.get(k), v, k);
  }
  assert.equal(await page.locator('#vf-tolpick').inputValue(), '20-20000:3');
  assert.equal(await page.locator('#vf-target').inputValue(), 'bk1974');
  assert.equal(await page.locator('#vf-more').getAttribute('open'), '');
});

test('nothing measured after a fix yet: says so and offers to measure, without asking for a report', async () => {
  const design = contextMeasurements().filter((m) => !m.context || m.context.purpose === 'design');
  await open('', { measurements: design, groups: [GROUPS[0]] });
  assert.equal(await page.locator('#vf-none').isVisible(), true);
  assert.match(await page.locator('#vf-none').innerText(), /Nothing measured after a fix/);
  assert.equal(await page.locator('#vf-none a').getAttribute('href'), 'measure.html?subject=seat&purpose=validation&method=mic');
  assert.equal(await page.locator('#vf-answer').isVisible(), false);
  assert.equal(await page.locator('#vf-go').isVisible(), true, 'Measure now is right there');
  assert.equal(await page.locator('#vf-history-empty').isVisible(), true);
  assert.equal(validateGets().length, 0);
});

test('fits a phone', async () => {
  await open('?left=vA-L&right=vA-R&designLeft=dL&designRight=dR&speakerLeft=spkL', { width: 390 });
  await reported();
  await detail();
  await earlier();
  await page.click('#vf-more summary');
  await page.click('#vf-pick-other');
  await page.waitForSelector('body[data-history-scored]');
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow <= 0, `page scrolls sideways by ${overflow}px`);
  assert.deepEqual(page.errors, []);
});
