// Tune › Measure as a wizard: one choice first (Speaker | Room), then Auto | Manual, then one decision per screen, the
// shared run view (the room drawing with the playing side lit and a log of what happens), and the result: for the
// room the EQ and its error, for the speaker the correction as a new profile; either way Compare with the one before,
// Keep or Go back. Against the mock gateway; the gateway's own mic records.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

async function open({ state = {}, query = '', storage, ...opts } = {}) {
  mock = await startMock({ peq: [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }], ...state }, opts);
  ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  if (storage) await ctx.addInitScript((s) => { if (!sessionStorage.getItem('seeded')) { sessionStorage.setItem('seeded', '1'); for (const [k, v] of Object.entries(s)) localStorage.setItem(k, v); } }, storage);
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + 'measure.html' + query);
  await page.waitForSelector('body[data-ready]');
}

// Tune's two choices: what to correct (speaker or room), then Auto or Manual.
async function pick(job, mode) { await page.click(`#pick-${job}`); await page.click(`#pick-${mode}`); }
const writes = (key) => mock.writes.filter((w) => w.key === key);
const keys = () => mock.writes.map((w) => w.key);
const shown = (screen) => page.isVisible(`[data-screen="${screen}"]`);
async function until(cond, what, n = 500) {
  for (let i = 0; i < n && !cond(); i++) await page.waitForTimeout(20);
  assert.ok(cond(), `timed out waiting for ${what}: ${JSON.stringify(keys())}`);
}
// Takes per speaker sit under "Takes and boost", closed by default.
async function repeats(n) {
  await page.evaluate(() => { document.querySelector('#auto-more').open = true; });
  await page.selectOption('#auto-repeats', String(n));
}
const result = () => page.waitForSelector('[data-screen="result"]:not([hidden])', { timeout: 60000 });

test('the page opens on one choice, Speaker or Room (Speaker first), then Auto or Manual, the last one remembered', async () => {
  await open(); // a factory profile plays: no correction of ours yet
  assert.equal(await shown('choose'), true);
  assert.equal(await page.isVisible('#pick-speaker'), true);
  assert.equal(await page.isVisible('#pick-room'), true);
  assert.equal(await page.locator('#next').count(), 0, 'no "Next: Speaker correction" beside the choice: Speaker is one of the two');
  assert.match(await page.textContent('#pick-speaker'), /Start here/);
  assert.match(await page.textContent('#pick-speaker'), /1 m/);
  assert.match(await page.textContent('#pick-room'), /After the speaker/);
  for (const s of ['mode', 'mic', 'target', 'how', 'run', 'result', 'sresult']) assert.equal(await shown(s), false, `${s} is not shown yet`);
  assert.equal(await page.isVisible('#wiz'), false, 'no step bar before a choice');
  await page.click('#pick-room');
  assert.equal(await shown('mode'), true);
  await page.click('#pick-manual');
  assert.equal(await shown('mic'), true);
  assert.match(await page.textContent('#wiz'), /Room/);
  assert.match(await page.textContent('#wiz'), /Manual/);
  assert.equal(await page.evaluate(() => localStorage.getItem('odx.tune.mode.room')), 'manual');
  await page.reload();
  await page.waitForSelector('body[data-ready]');
  assert.equal(await shown('choose'), true);
  await page.click('#pick-room');
  assert.equal(await page.getAttribute('#pick-manual', 'aria-checked'), 'true', 'the last choice is marked');
  assert.equal(await page.getAttribute('#pick-auto', 'aria-checked'), 'false');
  assert.deepEqual(page.errors, []);
});

test('the Tune steps are Speaker, Room, Validate: none is marked on the first choice, then the job chosen, and each opens its job', async () => {
  await open();
  const cur = () => page.locator('.tune-tab[aria-current="page"]').evaluateAll((as) => as.map((a) => a.dataset.tab));
  assert.deepEqual(await cur(), []);
  await page.click('#pick-room');
  assert.deepEqual(await cur(), ['2']);
  await page.goto(mock.url + 'measure.html?job=speaker');
  await page.waitForSelector('body[data-ready]');
  assert.equal(await shown('mode'), true, 'the Speaker step opens on Auto or Manual for the speaker');
  assert.deepEqual(await cur(), ['1']);
  await page.click('#wiz-back');
  assert.equal(await shown('choose'), true);
  assert.deepEqual(await cur(), []);
  assert.deepEqual(page.errors, []);
});

test('the editors are one click from Tune: both on the choice screen, and the job\'s own beside Auto | Manual', async () => {
  await open();
  const hrefs = () => page.locator('[data-screen]:not([hidden]) a.editor-link').evaluateAll((as) => as.map((a) => a.getAttribute('href')));
  assert.deepEqual(await hrefs(), ['correction.html', 'roomeq.html']);
  assert.equal(await page.locator('[data-screen="choose"] a.tile.editor-link').count(), 2, 'tiles like Speaker and Room, not small print');
  assert.equal((await page.textContent('[data-screen="choose"] h2.sec-h')).trim(), 'Editor');
  await page.click('#pick-room');
  assert.deepEqual(await hrefs(), ['roomeq.html']);
  // Not a line of small print: a tile like Auto and Manual, under a heading saying what it skips.
  assert.equal(await page.locator('[data-screen="mode"] a.tile.editor-link').count(), 1);
  assert.match(await page.textContent('#skip-lbl'), /Skip measuring and check the existing EQ/);
  // Its own section under a heading, like the page's "Measure" over Auto and Manual.
  assert.deepEqual((await page.locator('[data-screen="mode"] h2.sec-h').allTextContents()).map((t) => t.trim()), ['Or step by step', 'Editor']);
  assert.match(await page.textContent('[data-screen="mode"] a.editor-link .choice-name'), /^Room EQ editor$/);
  await page.click('#wiz-back');
  await page.click('#pick-speaker');
  assert.deepEqual(await hrefs(), ['correction.html']);
  assert.match(await page.textContent('#skip-lbl'), /Skip measuring and check the existing correction/);
  assert.match(await page.textContent('[data-screen="mode"] a.editor-link .choice-name'), /^Speaker correction editor$/);
  assert.deepEqual(page.errors, []);
});

test('with a correction of ours playing, Speaker is no longer marked to start with', async () => {
  await open({ state: { profile: 'listening room' } });
  assert.doesNotMatch(await page.textContent('#pick-speaker'), /Start here/);
});

// ---- Speaker --------------------------------------------------------------------------------------------------

const sresult = () => page.waitForSelector('[data-screen="sresult"]:not([hidden])', { timeout: 60000 });

test('Speaker Auto with the DEQX mic: where the mic goes, the left, a pause to move the mic, the right, then a new profile', async () => {
  await open();
  mock.sweepMs = 20;
  await pick('speaker', 'auto');
  assert.equal(await page.getAttribute('#mic-deqx', 'aria-checked'), 'true', 'uncorrected: the DEQX mic by default');
  await page.click('#wiz-next');
  assert.equal(await shown('place'), true);
  assert.match(await page.textContent('[data-screen="place"]'), /1 m/);
  assert.match(await page.textContent('[data-screen="place"]'), /tweeter/);
  await page.click('#spk-run');
  assert.equal(await shown('run'), true);
  await page.waitForSelector('#run-continue:not([hidden])', { timeout: 20000 });
  assert.match(await page.textContent('#run-prompt'), /right speaker/);
  assert.equal(await page.getAttribute('#plan-map .mic', 'data-at'), 'R', 'the drawing puts the mic at the right speaker');
  assert.equal(writes('POST /api/measure/sweep').length, 1, 'only the left so far');
  await page.click('#run-continue');
  await sresult();
  const sw = writes('POST /api/measure/sweep').map((w) => w.body);
  assert.deepEqual(sw.map((b) => [b.channel, b.filter, b.filterChannels, b.subject]), [[-1, 'flat', [2], 'speaker'], [-2, 'flat', [3], 'speaker']]);
  assert.deepEqual(writes('POST /api/setup').map((w) => w.body.on), [true, false]);
  const [pv] = writes('POST /api/correct/preview');
  assert.deepEqual(pv.body.params, { gateMs: 0, maxHz: 20000, boostDb: 3, cutDb: 20, smoothOctaves: 1 / 12, linearPhase: false });
  assert.deepEqual(pv.body.outputs, { left: 2, right: 3 });
  const [inst] = writes('POST /api/correct/install');
  assert.equal(inst.body.name, 'speaker_correction_2', 'a new name, never the active profile');
  assert.equal(writes('POST /api/profile').length, 0, 'installed, not switched to');
  assert.match(await page.textContent('#sres-playing'), /tweeter protected allpass/i);
  assert.ok(await page.locator('#sres-plot polyline').count() >= 2);
  await page.click('#sres-compare');
  await page.waitForURL(/compare\.html/);
  const [cmp] = writes('POST /api/compare');
  assert.deepEqual(cmp.body.contenders, [{ profile: 'tweeter_protected_allpass', bypass: false }, { profile: 'speaker_correction_2', bypass: false }]);
  assert.deepEqual(page.errors, []);
});

test('Speaker result: Keep switches to the new profile, Go back to the one before', async () => {
  await open();
  mock.sweepMs = 20;
  await pick('speaker', 'auto');
  await page.click('#wiz-next');
  await page.click('#spk-run');
  await page.waitForSelector('#run-continue:not([hidden])', { timeout: 20000 });
  await page.click('#run-continue');
  await sresult();
  await page.click('#sres-keep');
  await until(() => writes('POST /api/profile').length === 1, 'the switch');
  assert.deepEqual(writes('POST /api/profile')[0].body, { name: 'speaker_correction_2', bypass: false });
  await page.waitForFunction(() => /Kept/.test(document.querySelector('#sres-playing').textContent));
  await page.click('#sres-back');
  await until(() => writes('POST /api/profile').length === 2, 'the switch back');
  assert.deepEqual(writes('POST /api/profile')[1].body, { name: 'tweeter_protected_allpass', bypass: false });
});

test('an external mic for the speaker needs a profile with a bypass; with one, each sweep bypasses it and the room EQ, and the gateway puts them back in one request', async () => {
  await open(); // the factory profile has no bypass
  await pick('speaker', 'manual');
  assert.equal(await page.isDisabled('#mic-ext'), true);
  assert.match(await page.textContent('#mic-ext-why'), /no bypass/);
  await ctx.close();
  mock.close();
  await open({ state: { profile: 'listening room' } });
  await pick('speaker', 'manual');
  await page.click('#mic-ext');
  await page.click('#wiz-next');
  assert.equal(await page.getAttribute('#subjects [data-subject="speaker"]', 'aria-checked'), 'true');
  await page.click('#wiz-next');
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  await page.click('#run');
  await until(() => writes('POST /api/measure/auto').length === 1 && writes('POST /api/restore-point/restore').length === 1, 'the take and the restore');
  const order = keys().filter((k) => /bypass|peq\/(off|on)|measure\/auto|restore-point(\/restore|\/release)?$/.test(k));
  assert.deepEqual(order, ['POST /api/restore-point', 'POST /api/profile/bypass', 'POST /api/peq/off', 'POST /api/measure/auto', 'POST /api/restore-point/restore']);
  assert.equal(writes('POST /api/restore-point')[0].body.reason, 'speaker');
  assert.match(writes('POST /api/restore-point')[0].body.run, /^manual-\d{8}-\d{6}$/, 'the take\'s own run');
  assert.equal(writes('POST /api/measure/auto')[0].body.run.id, writes('POST /api/restore-point')[0].body.run);
  await until(() => mock.restorePoint === null && mock.unit.bypassed === false && mock.unit.peqOff === false, 'the bypass off and the room EQ on again');
});

test('Speaker Manual: the correction options, both sides measured, the design shown, installed only when asked', async () => {
  await open();
  mock.sweepMs = 20;
  await pick('speaker', 'manual');
  await page.click('#wiz-next');
  assert.equal(await page.isVisible('#corr-card'), true);
  await page.fill('#sp-boost', '6');
  await page.click('#sp-both');
  await page.click('#wiz-next');
  await page.click('#why button:has-text("Turn on setup mode")');
  await page.waitForFunction(() => !document.querySelector('#run').disabled, null, { timeout: 8000 });
  await page.click('#run');
  await page.waitForFunction(() => /Stored as/.test(document.querySelector('#stage').textContent));
  await page.click('#run-side [data-side="R"]');
  await page.waitForFunction(() => !document.querySelector('#run').disabled);
  await page.click('#run');
  await until(() => writes('POST /api/measure/sweep').length === 2, 'the right');
  await page.waitForSelector('#done-corr:not([hidden])');
  await page.click('#done-corr');
  await sresult();
  const [pv] = writes('POST /api/correct/preview');
  assert.equal(pv.body.params.boostDb, 6);
  assert.equal(pv.body.left, pv.body.right, 'one design for both sides');
  assert.equal(writes('POST /api/correct/install').length, 0, 'nothing installed yet');
  assert.equal(await page.inputValue('#sres-name'), 'speaker_correction_2');
  await page.click('#sres-install');
  await until(() => writes('POST /api/correct/install').length === 1, 'the install');
  assert.equal(writes('POST /api/correct/install')[0].body.name, 'speaker_correction_2');
  await page.waitForSelector('#sres-compare:not([hidden])');
  assert.deepEqual(page.errors, []);
});

test('a speaker deep link lands in Speaker, Manual', async () => {
  await open({ query: '?subject=speaker' });
  assert.match(await page.textContent('#wiz'), /Speaker/);
  assert.match(await page.textContent('#wiz'), /Manual/);
});

// ---- from review: "Measure asks three questions before anything happens" ---------------------------

test('Room starts Auto in one click: the mic and the target are filled in and can be changed where they are', async () => {
  const harman = { name: 'target Harman 2026-11-11 18:21', bands: [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }], target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)' } };
  await open({ sets: [harman] });
  await page.click('#pick-room');
  assert.equal(await shown('mode'), true);
  assert.equal(await page.isVisible('#quick'), true);
  assert.equal(await page.inputValue('#quick-mic'), 'gw:Umik-1  Gain: 18dB', 'the mic it measured with: the gateway\'s here');
  assert.equal(await page.inputValue('#quick-target'), 'harman2013');
  assert.match(await page.textContent('#quick-target-why'), /What “Harman · 11 Nov 18:21”, playing now, was designed to/);
  await page.selectOption('#quick-target', 'bk1974');
  await page.click('#quick-run');
  assert.equal(await shown('run'), true, 'straight to the run');
  await result();
  const design = writes('POST /api/roomeq/preview').map((w) => w.body).find((b) => b.left);
  assert.deepEqual(design.target, { id: 'bk1974' });
  assert.equal(writes('POST /api/measure/auto')[0].body.device, 'Umik-1  Gain: 18dB');
  assert.deepEqual(page.errors, []);
});

test('the quick start remembers the target used last when no set says otherwise, and offers the DEQX\'s own mic', async () => {
  await open({ storage: { 'odx.tune.target': 'dolby-music' } });
  await page.click('#pick-room');
  assert.equal(await page.inputValue('#quick-target'), 'dolby-music');
  assert.match(await page.textContent('#quick-target-why'), /used last/);
  await page.selectOption('#quick-mic', 'deqx');
  assert.equal(await page.getAttribute('#mic-deqx', 'aria-checked'), 'true', 'the same choice as the Microphone screen');
  // Speaker: no target, the placement said where the button is.
  await page.click('#wiz-back');
  await page.click('#pick-speaker');
  assert.equal(await page.isVisible('#quick-target'), false);
  assert.match(await page.textContent('#quick-place'), /1 m in front of the left speaker/);
  assert.match(await page.textContent('#quick-run'), /Start/);
});

test('Manual for the room does not ask again what is measured; one link measures a speaker instead', async () => {
  await open();
  await pick('room', 'manual');
  await page.click('#wiz-next');
  assert.equal(await shown('how'), true);
  assert.equal(await page.isVisible('#subjects'), false, 'Room was the answer');
  assert.match(await page.textContent('#what-said'), /Your listening seat/);
  await page.click('#what-change');
  assert.equal(await page.isVisible('#subjects'), true);
  await page.click('#subjects [data-subject="speaker"]');
  assert.match(await page.textContent('#wiz-mode'), /Speaker/, 'what is measured is the job');
});

test('Auto: the mic, then the target with its description, then Start; Back goes one screen back', async () => {
  await open();
  await pick('room', 'auto');
  assert.equal(await shown('mic'), true);
  assert.equal(await page.getAttribute('#mic-ext', 'aria-checked'), 'true', 'the gateway computer has a measurement mic: external');
  assert.equal(await page.isVisible('#device'), true);
  assert.equal(await page.isVisible('#subjects'), false, 'Auto never asks what to measure');
  await page.click('#wiz-next');
  assert.equal(await shown('target'), true);
  await page.waitForSelector('#targets [data-target="harman2013"]');
  assert.equal(await page.getAttribute('#targets [data-target="harman2013"]', 'aria-checked'), 'true', 'Harman by default');
  assert.match(await page.textContent('#targets [data-target="harman2013"]'), /preferred in-room response/);
  await page.click('#targets [data-target="bk1974"]');
  assert.equal(await page.getAttribute('#targets [data-target="bk1974"]', 'aria-checked'), 'true');
  assert.match(await page.textContent('#auto-mic'), /Umik-1/, 'Start says which mic records');
  await page.click('#wiz-back');
  assert.equal(await shown('mic'), true);
  await page.click('#wiz-next');
  await repeats(2);
  await page.click('#auto-run');
  assert.equal(await shown('run'), true);
  await result();
  const design = writes('POST /api/roomeq/preview').map((w) => w.body).find((b) => b.left);
  assert.deepEqual(design.target, { id: 'bk1974' });
  assert.deepEqual(page.errors, []);
});

test('the run view lights the side that plays and logs each step and sweep', async () => {
  await open({ state: { peq: [] } });
  mock.autoMs = 250;
  await pick('room', 'auto');
  await page.click('#wiz-next');
  await repeats(2);
  await page.evaluate(() => {
    window.__playing = [];
    new MutationObserver(() => {
      const v = document.querySelector('#plan-map').dataset.playing || '';
      if (window.__playing.at(-1) !== v) window.__playing.push(v);
    }).observe(document.querySelector('#plan-map'), { attributes: true, attributeFilter: ['data-playing'] });
  });
  await page.click('#auto-run');
  // While the second seat sweep plays: the log says so, the right speaker is lit and the left one dims.
  await page.waitForFunction(() => /Sweep 2 of 4 · right/.test(document.querySelector('#run-log').textContent)
    && /playing/.test(document.querySelector('#plan-map .speaker.r').getAttribute('class'))
    && /idle/.test(document.querySelector('#plan-map .speaker.l').getAttribute('class')), null, { timeout: 30000 });
  assert.match(await page.textContent('#run-log'), /Finding the level/);
  await result();
  const seen = await page.evaluate(() => window.__playing);
  assert.ok(seen.includes('L') && seen.includes('R'), `both sides lit in turn: ${seen}`);
  assert.equal(await page.getAttribute('#plan-map', 'data-playing'), '', 'nothing lit once it is done');
  assert.deepEqual(page.errors, []);
});

test('the result shows the new EQ, which one plays, and hands the comparison to Compare', async () => {
  await open();
  mock.residualDb = 1;
  await pick('room', 'auto');
  await page.click('#wiz-next');
  await repeats(2);
  await page.click('#auto-run');
  await result();
  assert.match(await page.textContent('#res-playing'), /new EQ/i);
  assert.ok(await page.locator('#res-bands tbody tr').count() > 0, 'the bands are listed');
  assert.match(await page.textContent('#res-errors'), /from the target/);
  assert.ok(await page.locator('#eq-plot polyline').count() >= 3, 'before, after and the target');
  const newSet = decodeURIComponent(mock.writes.find((w) => w.key.startsWith('PUT /api/peq/sets/target')).key.split('/').pop());
  await page.click('#res-compare');
  await page.waitForURL(/compare\.html/);
  // The previous bands were no saved set: the run saved them before it wrote any EQ, so Compare can play them.
  const saved = mock.writes.filter((w) => w.key.startsWith('PUT /api/peq/sets/')).map((w) => decodeURIComponent(w.key.split('/').pop()));
  const prev = saved.find((n) => /^before /.test(n));
  assert.ok(prev, `the previous EQ saved as a set: ${saved}`);
  assert.deepEqual(mock.sets.find((s) => s.name === prev).bands, [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }]);
  const [cmp] = writes('POST /api/compare');
  assert.deepEqual(cmp.body.contenders.map((c) => c.eq), [prev, newSet]);
  assert.ok(cmp.body.contenders.every((c) => c.profile === 'tweeter_protected_allpass'), 'the profile that plays');
  // Back in Tune, the choice is still open until it is made.
  await page.goto(mock.url + 'measure.html');
  await page.waitForSelector('body[data-ready]');
  assert.equal(await page.isVisible('#pending'), true);
  await page.click('#pending-keep');
  assert.equal(await page.isVisible('#pending'), false);
  assert.equal(await page.evaluate(() => localStorage.getItem('odx.tune.decision')), null);
});

test('Go back to my previous EQ applies the set it was; Keep leaves the new one playing', async () => {
  await open({ state: { peq: [{ Fc: 120, dB: -3, Q: 2 }] } }); // the mock's set "room"
  mock.residualDb = 1;
  await pick('room', 'auto');
  await page.click('#wiz-next');
  await repeats(2);
  await page.click('#auto-run');
  await result();
  await page.click('#res-back');
  await until(() => writes('POST /api/peq/sets/room/apply').length === 1, 'the previous set applied');
  await page.waitForFunction(() => /previous EQ/i.test(document.querySelector('#res-playing').textContent));
  await page.click('#res-keep');
  await until(() => keys().some((k) => /^POST \/api\/peq\/sets\/target .*\/apply$/.test(decodeURIComponent(k))), 'the new set applied again');
  await page.waitForFunction(() => /Kept/i.test(document.querySelector('#res-playing').textContent));
  assert.equal(await page.evaluate(() => localStorage.getItem('odx.tune.decision')), null, 'nothing left to decide');
  assert.deepEqual(page.errors, []);
});

test('Auto with the DEQX mic: setup mode on, the unit sweeps, the EQ is designed, setup mode off, and the result says it is a prediction', async () => {
  await open();
  mock.sweepMs = 20;
  await pick('room', 'auto');
  await page.click('#mic-deqx');
  assert.equal(await page.isVisible('#device'), false, 'no mic list for the DEQX mic');
  await page.click('#wiz-next');
  await repeats(2);
  await page.click('#auto-run');
  await result();
  const sweeps = writes('POST /api/measure/sweep').map((w) => w.body);
  assert.deepEqual(sweeps.slice(0, 4).map((b) => b.channel), [-1, -2, -1, -2]);
  assert.ok(sweeps.every((b) => b.subject === 'seat' && b.filter === 'flat'), JSON.stringify(sweeps[0]));
  const setup = writes('POST /api/setup').map((w) => w.body.on);
  assert.deepEqual(setup, [true, false], 'setup mode on for the sweeps, off again for the music');
  const [g] = mock.writes.filter((w) => w.key.startsWith('PUT /api/measure-groups/'));
  const design = writes('POST /api/roomeq/preview').map((w) => w.body).find((b) => b.group);
  assert.equal(design.group, decodeURIComponent(g.key.split('/').pop()));
  // Never measured with the EQ on, so it is offered, not applied.
  assert.equal(writes('PUT /api/peq').length, 0, 'nothing applied yet');
  assert.match(await page.textContent('#res-playing'), /previous EQ/);
  assert.match(await page.textContent('#res-note'), /setup mode/i);
  assert.match(await page.textContent('#res-note'), /predict/i);
  await page.click('#res-play');
  await until(() => writes('PUT /api/peq').length === 1, 'the design played');
  await page.waitForFunction(() => /new EQ/.test(document.querySelector('#res-playing').textContent));
  assert.deepEqual(page.errors, []);
});

test('every set a run makes from its result names the run; the "before" set of the EQ that played does not', async () => {
  await open();
  mock.sweepMs = 20;
  await pick('room', 'auto');
  await page.click('#mic-deqx');
  await page.click('#wiz-next');
  await repeats(2);
  await page.click('#auto-run');
  await result();
  const run = writes('POST /api/measure/sweep')[0].body.run.id;
  assert.match(run, /^auto-\d{8}-\d{6}$/);
  // Play saves the design as its set: with the target and the run that made it.
  await page.click('#res-play');
  await until(() => mock.writes.some((w) => w.key.startsWith('PUT /api/peq/sets/target')), 'the new set saved');
  const made = mock.writes.find((w) => w.key.startsWith('PUT /api/peq/sets/target'));
  assert.equal(made.body.run, run);
  assert.deepEqual(made.body.target, { id: 'harman2013' });
  // Compare saves the EQ that played before as "before …": bands only, no run made it.
  await page.waitForFunction(() => !document.querySelector('#res-compare').disabled);
  await page.click('#res-compare');
  await page.waitForURL(/compare\.html/);
  const prev = mock.writes.find((w) => w.key.startsWith('PUT /api/peq/sets/before'));
  assert.deepEqual(prev.body, { bands: [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }] });
  assert.ok(mock.writes.filter((w) => w.key.startsWith('PUT /api/peq/sets/target')).every((w) => w.body.run === run), 'each save of the new set keeps the link');
  assert.equal(mock.sets.find((s) => s.name.startsWith('target')).run, run);
});

test('Manual: mic, then what and how, then the run view; a finished seat session leads to an EQ to fine-tune', async () => {
  await open({ state: { peq: [] } });
  mock.sweepMs = 20;
  await pick('room', 'manual');
  await page.click('#mic-deqx');
  await page.click('#wiz-next');
  assert.equal(await shown('how'), true);
  assert.equal(await page.isVisible('#subjects'), false, 'Room said what is measured: the seat');
  assert.equal(await page.isVisible('#man-target'), true, 'the target for the seat');
  await page.selectOption('#positions', '3');
  await page.click('#wiz-next');
  assert.equal(await shown('run'), true);
  await page.click('#why button:has-text("Turn on setup mode")');
  for (let n = 1; n <= 3; n++) {
    await page.waitForFunction(() => !document.querySelector('#run').disabled, null, { timeout: 8000 });
    await page.click('#run');
    await page.waitForFunction((n) => document.querySelector(`#steps li:nth-child(${n})`).dataset.state === 'done', n);
  }
  assert.match(await page.textContent('#run-log'), /Position 1 · left/);
  await page.waitForSelector('#done-eq:not([hidden])');
  await page.click('#done-eq');
  await result();
  const design = writes('POST /api/roomeq/preview').map((w) => w.body).at(-1);
  assert.equal(design.group, 'seat');
  assert.deepEqual(design.target, { id: 'harman2013' });
  assert.match(await page.textContent('#res-playing'), /previous EQ/i, 'nothing plays until asked');
  const curve = () => page.getAttribute('#eq-plot polyline.after', 'points');
  const was = await curve();
  await page.fill('#res-bands tbody tr:first-child input[data-field="dB"]', '-9');
  await page.dispatchEvent('#res-bands tbody tr:first-child input[data-field="dB"]', 'input');
  assert.notEqual(await curve(), was, 'the predicted curve follows the edit');
  await page.click('#res-play');
  await until(() => writes('PUT /api/peq').length === 1, 'the EQ played');
  assert.equal(writes('PUT /api/peq')[0].body.bands[0].dB, -9);
  await page.waitForFunction(() => /new EQ/i.test(document.querySelector('#res-playing').textContent));
  assert.deepEqual(page.errors, []);
});

test('a deep link lands in Manual with its fields filled', async () => {
  await open({ query: '?subject=speaker' });
  assert.equal(await shown('choose'), false);
  assert.match(await page.textContent('#wiz'), /Manual/);
  await page.click('#wiz [data-go="how"]');
  assert.equal(await page.getAttribute('#subjects [data-subject="speaker"]', 'aria-checked'), 'true');
});
