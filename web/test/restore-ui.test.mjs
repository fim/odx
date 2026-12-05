// A measurement run that was interrupted (the tab closed, reloaded, the phone slept): the gateway holds what the unit
// had (its restore point), puts it back on ONE request as the page goes away, and every Tune or Listen page offers
// what is still not back, from the snapshot alone. A gateway without restore points falls back to the page's own
// record. Headless Chrome against the mock gateway. restorepoint.test and restore.test cover the engine in node.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

const KEY = 'odx.tune.restore';
const MINE = [{ Fc: 40, dB: -5, Q: 4, channel: 'L' }]; // a custom EQ: no saved set holds it
const TRIAL = [{ Fc: 63, dB: -4, Q: 3 }];
const BEFORE = { name: 'before 2026-11-12 09:05', bands: MINE };
const record = (over = {}) => ({
  run: 'auto-20261112-090507', kind: 'auto', at: '2026-11-12T09:05:07.000Z', beat: 0,
  base: { profile: 'tweeter_protected_allpass', bypassed: false, eqOff: false, bands: MINE, set: 'before 2026-11-12 09:05' }, ...over,
});

async function open(file, { state = {}, storage, point, ...opts } = {}) {
  mock = await startMock({ peq: MINE, ...state }, opts);
  if (point) mock.seedPoint(point);
  ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  if (storage) await ctx.addInitScript((s) => { if (!sessionStorage.getItem('seeded')) { sessionStorage.setItem('seeded', '1'); for (const [k, v] of Object.entries(s)) localStorage.setItem(k, v); } }, storage);
  // Every request the page sends with keepalive (the ones a browser lets outlive it), kept where the next page of
  // the tab can read them.
  await ctx.addInitScript(() => {
    const send = window.fetch;
    window.fetch = (url, init) => {
      if (init && init.keepalive) {
        try { sessionStorage.setItem('keepalives', JSON.stringify([...JSON.parse(sessionStorage.getItem('keepalives') || '[]'), `${init.method} ${url}`])); } catch { /* no storage */ }
      }
      return send(url, init);
    };
  });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + file);
  await page.waitForSelector('header.shell');
}
/** A page opened on a unit that still plays a dead run's trial EQ, the gateway holding what it had. */
const interrupted = (file, opts = {}) => open(file, { state: { peq: TRIAL }, sets: [BEFORE], point: { profile: 'tweeter_protected_allpass', bands: MINE }, ...opts });
/** The same on a gateway without restore points: the page's own record. */
const interruptedOld = (file, opts = {}) => open(file, { state: { peq: TRIAL }, storage: { [KEY]: JSON.stringify(record(opts.record)) }, restorePoint: false, ...opts });
const stored = () => page.evaluate((k) => JSON.parse(localStorage.getItem(k) || 'null'), KEY);
const keepalives = () => page.evaluate(() => JSON.parse(sessionStorage.getItem('keepalives') || '[]'));
const writes = (key) => mock.writes.filter((w) => w.key === key);
const keys = () => mock.writes.map((w) => w.key);
/** The writes that change what the unit plays, or settle a run: what a put-back is made of. */
const unitKeys = (from = 0) => keys().slice(from).filter((k) => /^(PUT \/api\/peq$|POST \/api\/peq\/(on|off)$|POST \/api\/profile|POST \/api\/undo|POST \/api\/restore-point\/(restore|release)$)/.test(k));
async function until(cond, what, n = 600) {
  for (let i = 0; i < n && !(await cond()); i++) await page.waitForTimeout(20);
  assert.ok(await cond(), `timed out waiting for ${what}: ${JSON.stringify(keys())}`);
}
async function startAuto() {
  await page.waitForSelector('body[data-ready]');
  await page.click('#pick-room');
  await page.click('#pick-auto');
  await page.click('#wiz-next');
  await page.waitForSelector('#targets [data-target="harman2013"]');
  await page.evaluate(() => { document.querySelector('#auto-more').open = true; });
  await page.selectOption('#auto-repeats', '2');
  await page.click('#auto-run');
}

// ---- the banner, from the snapshot ------------------------------------------------------------------------------------

// Put it back needs the write classes of what it sends (writes.js): the gateway's restore point is one measure
// request; a gateway without points gets the page's own EQ and profile writes.
test('Put it back needs measure for the gateway\'s point, tone and profile for the page\'s own record', async () => {
  await interrupted('index.html');
  await page.waitForSelector('#restore-banner:not([hidden])');
  assert.equal(await page.getAttribute('#restore-put', 'data-writes'), 'measure');
  await ctx.close();
  mock.close();
  await interruptedOld('index.html');
  await page.waitForSelector('#restore-banner:not([hidden])');
  assert.equal(await page.getAttribute('#restore-put', 'data-writes'), 'tone profile');
});

test('Listen: an interrupted run is said from the gateway\'s snapshot, with nothing in the page\'s storage; Put it back is one request', async () => {
  await interrupted('index.html');
  await page.waitForSelector('#restore-banner:not([hidden])');
  assert.match(await page.textContent('#restore-banner'), /A measurement run was interrupted: what the unit played before is not back\./);
  await page.waitForFunction(() => /before 2026-11-12 09:05/.test(document.querySelector('#restore-text').textContent));
  assert.match(await page.textContent('#restore-text'), /The unit had tweeter protected allpass with the EQ set "before 2026-11-12 09:05"; now: .*Custom, 1 band/i);
  assert.equal(await stored(), null);
  assert.deepEqual(keys(), [], 'nothing is written until asked');
  await page.click('#restore-put');
  await page.waitForSelector('#restore-banner', { state: 'hidden' });
  assert.deepEqual(mock.writes, [{ key: 'POST /api/restore-point/restore', body: { id: 'rp0' } }], 'one request: the gateway does the rest, the undo step included');
  assert.deepEqual(mock.unit.peq, MINE);
  assert.equal(mock.restorePoint, null);
  await page.locator('#toasts', { hasText: /What the unit played before is back\./ }).waitFor();
  assert.deepEqual(page.errors, []);
});

test('steps the gateway could not put back are shown where it was asked, each with its reason, and the offer stays; Keep what plays releases the point without a write to the unit', async () => {
  await interrupted('index.html');
  mock.restoreFail = /EQ band/;
  await page.waitForSelector('#restore-banner:not([hidden])');
  await page.click('#restore-put');
  await page.waitForSelector('#restore-error:not([hidden])');
  assert.match(await page.textContent('#restore-error'), /Not put back: 1 EQ band on "tweeter_protected_allpass": no answer/);
  assert.equal(await page.isVisible('#restore-banner'), true);
  assert.notEqual(mock.restorePoint, null);
  await page.click('#restore-keep');
  await page.waitForSelector('#restore-banner', { state: 'hidden' });
  assert.deepEqual(mock.writes.at(-1), { key: 'POST /api/restore-point/release', body: { id: 'rp0' } });
  assert.deepEqual(unitKeys(), ['POST /api/restore-point/restore', 'POST /api/restore-point/release']);
  assert.deepEqual(mock.unit.peq, TRIAL, 'what plays is kept');
  assert.equal(mock.restorePoint, null);
});

test('no offer while the unit holds what the point says, nor while its run is heard from; it appears the moment the gateway says the run went silent', async () => {
  await open('index.html', { point: { profile: 'tweeter_protected_allpass', bands: MINE } }); // the unit plays MINE
  await page.waitForSelector('body[data-ready]');
  await page.waitForTimeout(300);
  assert.equal(await page.isVisible('#restore-banner'), false);
  mock.push({ peq: TRIAL }); // somebody's write: no longer what the point says
  await page.waitForSelector('#restore-banner:not([hidden])');
  mock.push({ peq: MINE });
  await page.waitForSelector('#restore-banner', { state: 'hidden' });
  await ctx.close();
  mock.close();
  await interrupted('index.html', { point: { profile: 'tweeter_protected_allpass', bands: MINE, live: true } }); // a run in another tab, mid-way
  await page.waitForSelector('body[data-ready]');
  await page.waitForTimeout(300);
  assert.equal(await page.isVisible('#restore-banner'), false);
  mock.orphanPoint();
  await page.waitForSelector('#restore-banner:not([hidden])');
  assert.deepEqual(keys(), []);
});

for (const file of ['measure.html', 'validate.html', 'roomeq.html']) {
  test(`${file} offers it too`, async () => {
    await interrupted(file);
    await page.waitForSelector('#restore-banner:not([hidden])');
    assert.match(await page.textContent('#restore-banner'), /Put it back[\s\S]*Keep what plays/);
  });
}

test('a validation that picked another profile, interrupted: profile, bypass and both EQs come back from the one request', async () => {
  const theirs = [{ Fc: 200, dB: -2, Q: 1.4 }];
  await open('validate.html', {
    state: { profile: 'listening room', bypassed: false, peq: [] }, // the picked profile, with the validated (flat) set on it
    profileEQ: { tweeter_protected_allpass: { peq: MINE, peqOff: false, stash: null } },
    point: { reason: 'validate', run: 'validate-20261112-090507', profile: 'tweeter_protected_allpass', bypassed: false, bands: MINE, world: { 'listening room': { eqOff: false, bands: theirs } } },
  });
  await page.waitForSelector('#restore-banner:not([hidden])');
  await page.click('#restore-put');
  await page.waitForSelector('#restore-banner', { state: 'hidden' });
  assert.deepEqual(keys(), ['POST /api/restore-point/restore']);
  assert.equal(mock.unit.profile, 'tweeter_protected_allpass');
  assert.deepEqual(mock.unit.peq, MINE);
  assert.deepEqual(mock.profileEQ['listening room'].peq, theirs);
});

// ---- a run in the page ----------------------------------------------------------------------------------------------

test('Auto: the page going away in a target round sends exactly one keepalive request, the gateway\'s restore; the next page finds everything back', async () => {
  await open('measure.html');
  mock.autoMs = 400;
  await startAuto();
  await until(() => writes('PUT /api/peq').length === 1, 'the trial EQ on the unit');
  assert.equal(await stored(), null, 'the gateway holds the record, not the page');
  const point = mock.restorePoint;
  assert.equal(point.reason, 'auto');
  assert.deepEqual(point.bands, MINE);
  assert.match(mock.sets.find((s) => /^before /.test(s.name)).name, /^before /, 'a custom EQ was saved as a set first');
  assert.equal(await page.isVisible('#restore-banner'), false, 'not offered to the page that runs it');
  const tagged = mock.tagged.filter((t) => /PUT \/api\/peq |POST \/api\/peq\/off /.test(t));
  assert.ok(tagged.length >= 2 && tagged.every((t) => t.endsWith(point.run)), `the run's writes carry its id: ${mock.tagged}`);
  const n = mock.writes.length;
  await page.goto('about:blank'); // the tab is gone mid-run
  await until(() => writes('POST /api/restore-point/restore').length >= 1, 'the restore sent as the page went');
  await page.waitForTimeout(300);
  assert.deepEqual(unitKeys(n), ['POST /api/restore-point/restore'], 'one request, and no write of the page\'s own');
  assert.deepEqual(writes('POST /api/restore-point/restore')[0].body, { id: point.id, run: point.run }, 'the run names itself: the gateway does not put back over somebody else\'s choice');
  assert.deepEqual(mock.unit.peq, MINE);
  assert.equal(mock.restorePoint, null);
  assert.equal(mock.undoSnap, null, 'the undo step the run left went with the point');
  await page.goto(mock.url + 'index.html');
  await page.waitForSelector('body[data-ready]');
  assert.deepEqual(await keepalives(), ['POST /api/restore-point/restore'], 'exactly one keepalive request');
  assert.equal(await page.isVisible('#restore-banner'), false);
});

test('Auto: a reload in a target round whose restore did not all get through is offered on the page that opens', async () => {
  await open('measure.html');
  mock.autoMs = 400;
  await startAuto();
  await until(() => writes('PUT /api/peq').length === 1, 'the trial EQ on the unit');
  mock.restoreFail = /EQ band/;
  await page.reload();
  await page.waitForSelector('#restore-banner:not([hidden])', { timeout: 10000 });
  mock.restoreFail = null;
  await page.click('#restore-put');
  await page.waitForSelector('#restore-banner', { state: 'hidden' });
  assert.deepEqual(mock.unit.peq, MINE);
});

test('Auto: a finished run releases its point; no Undo is left behind, on the gateway or on the strip', async () => {
  await open('measure.html');
  mock.residualDb = 1;
  await startAuto();
  await page.waitForFunction(() => !document.querySelector('#auto-report').hidden, null, { timeout: 60000 });
  await until(() => writes('POST /api/restore-point/release').length === 1, 'the point released');
  assert.equal(writes('POST /api/restore-point/restore').length, 0, 'the result is the listener\'s to decide: nothing put back');
  assert.equal(mock.restorePoint, null);
  assert.equal(mock.undoSnap, null);
  await page.waitForFunction(() => !document.querySelector('#toasts [data-key="undo"]'));
  assert.equal(await page.isVisible('#restore-banner'), false);
  assert.equal(await stored(), null);
});

test('Auto: Stop whose put-back fails says which step in the run\'s result, and the offer appears', async () => {
  await open('measure.html');
  mock.autoMs = 400;
  await startAuto();
  await until(() => writes('PUT /api/peq').length === 1, 'the trial EQ on the unit');
  mock.restoreFail = /EQ band/;
  await page.click('#auto-stop');
  await page.waitForFunction(() => /Stopped\./.test(document.querySelector('#run-status').textContent), null, { timeout: 30000 });
  assert.match(await page.textContent('#run-status'), /The EQ from before could not be put back: 1 EQ band on "tweeter_protected_allpass": no answer/);
  await page.waitForSelector('#restore-banner:not([hidden])', { timeout: 10000 });
  assert.equal(writes('POST /api/restore-point/restore').length, 1);
  assert.equal(writes('PUT /api/peq').length, 1, 'the page wrote no put-back of its own');
});

test('Auto: a point the gateway put back meanwhile stops the run at its next sweep, with the reason', async () => {
  await open('measure.html');
  mock.autoMs = 400;
  await startAuto();
  await until(() => writes('PUT /api/peq').length === 1, 'the trial EQ on the unit');
  mock.dropPoint(); // the watchdog, or another page
  await page.waitForFunction(() => /Not finished/.test(document.querySelector('#run-status').textContent), null, { timeout: 30000 });
  assert.match(await page.textContent('#run-status'), /this run's restore point is not pending any more/);
  assert.equal(writes('POST /api/restore-point/restore').length, 0);
});

test('Speaker Auto through an external mic: the bypass and the EQ it turned off are the gateway\'s to put back, in one request, before the design', async () => {
  await open('measure.html', { state: { profile: 'listening room' } });
  await page.waitForSelector('body[data-ready]');
  await page.click('#pick-speaker');
  await page.click('#pick-auto');
  await page.click('#mic-ext');
  await page.click('#wiz-next');
  await page.click('#spk-run');
  await page.waitForSelector('#run-continue:not([hidden])', { timeout: 20000 });
  const point = mock.restorePoint;
  assert.equal(point.reason, 'speaker');
  assert.deepEqual([point.profile, point.bypassed, point.eqOff, point.bands], ['listening room', false, false, MINE]);
  assert.equal(mock.unit.bypassed, true);
  assert.equal(mock.unit.peqOff, true);
  await page.click('#run-continue');
  await page.waitForSelector('[data-screen="sresult"]:not([hidden])', { timeout: 60000 });
  const order = keys().filter((k) => /bypass|peq\/(off|on)|restore-point(\/restore|\/release)?$|correct\/preview/.test(k));
  assert.ok(writes('POST /api/restore-point/touch').length >= 2, 'the run says it is alive before each sweep');
  assert.deepEqual(order, ['POST /api/restore-point', 'POST /api/profile/bypass', 'POST /api/peq/off', 'POST /api/restore-point/restore', 'POST /api/correct/preview']);
  assert.ok(mock.tagged.includes(`POST /api/profile/bypass ${point.run}`) && mock.tagged.includes(`POST /api/peq/off ${point.run}`), `${mock.tagged}`);
  assert.equal(mock.unit.bypassed, false);
  assert.equal(mock.unit.peqOff, false);
  assert.deepEqual(mock.unit.peq, MINE);
  assert.equal(mock.restorePoint, null);
  assert.deepEqual(page.errors, []);
});

test('Speaker Auto: the page going away between the speakers sends the one restore', async () => {
  await open('measure.html', { state: { profile: 'listening room' } });
  await page.waitForSelector('body[data-ready]');
  await page.click('#pick-speaker');
  await page.click('#pick-auto');
  await page.click('#mic-ext');
  await page.click('#wiz-next');
  await page.click('#spk-run');
  await page.waitForSelector('#run-continue:not([hidden])', { timeout: 20000 });
  const n = mock.writes.length;
  await page.goto('about:blank');
  await until(() => mock.restorePoint === null, 'the restore');
  assert.deepEqual(unitKeys(n), ['POST /api/restore-point/restore']);
  assert.equal(mock.unit.bypassed, false);
  assert.deepEqual(mock.unit.peq, MINE);
});

// ---- a gateway without restore points: the page's own record ----------------------------------------------------------

test('fallback: without the endpoint, an interrupted run is offered from the page\'s record and Put it back writes the EQ itself', async () => {
  await interruptedOld('index.html');
  await page.waitForSelector('#restore-banner:not([hidden])');
  assert.match(await page.textContent('#restore-text'), /before 2026-11-12 09:05/);
  assert.deepEqual(keys(), [], 'nothing is written until asked');
  await page.click('#restore-put');
  await page.waitForSelector('#restore-banner', { state: 'hidden' });
  assert.deepEqual(writes('PUT /api/peq').map((w) => w.body), [{ bands: MINE }]);
  assert.equal(writes('POST /api/undo/drop').length, 1);
  assert.equal(await stored(), null);
  assert.deepEqual(page.errors, []);
});

test('fallback: a put-back the unit refuses is shown, the record stays; Keep what plays forgets it without a write', async () => {
  await interruptedOld('index.html');
  mock.replies['PUT /api/peq'] = { status: 502, body: { error: 'unit: no answer' } };
  await page.waitForSelector('#restore-banner:not([hidden])');
  await page.click('#restore-put');
  await page.waitForSelector('#restore-error:not([hidden])');
  assert.match(await page.textContent('#restore-error'), /Not put back: 1 EQ band: no answer/);
  assert.equal((await stored()).run, 'auto-20261112-090507');
  const n = mock.writes.length;
  await page.click('#restore-keep');
  await page.waitForSelector('#restore-banner', { state: 'hidden' });
  assert.equal(await stored(), null);
  assert.equal(mock.writes.length, n, 'keeping writes nothing');
});

test('fallback: no offer when the unit already holds the EQ from before (the record is forgotten), nor while a run keeps its record fresh', async () => {
  await open('index.html', { storage: { [KEY]: JSON.stringify(record()) }, restorePoint: false }); // the unit plays MINE
  await until(async () => (await stored()) === null, 'the record forgotten');
  assert.equal(await page.isVisible('#restore-banner'), false);
  await ctx.close();
  mock.close();
  await interruptedOld('index.html', { record: { beat: Date.now() + 60000 } }); // a run in another tab, mid-way
  await page.waitForSelector('body[data-ready]');
  await page.waitForTimeout(300);
  assert.equal(await page.isVisible('#restore-banner'), false);
  assert.notEqual(await stored(), null);
});

test('fallback: a validation that picked another profile: its own EQ goes back first, then the profile', async () => {
  const theirs = [{ Fc: 200, dB: -2, Q: 1.4 }];
  await interruptedOld('validate.html', {
    state: { profile: 'listening room', peq: [] },
    profileEQ: { tweeter_protected_allpass: { peq: MINE, peqOff: false, stash: null } },
    record: { kind: 'validate', run: 'validate-20261112-090507', base: { profile: 'tweeter_protected_allpass', bypassed: false, eqOff: false, bands: MINE, set: '' }, picked: { profile: 'listening room', eqOff: false, bands: theirs } },
  });
  await page.waitForSelector('#restore-banner:not([hidden])');
  await page.click('#restore-put');
  await page.waitForSelector('#restore-banner', { state: 'hidden' });
  assert.deepEqual(keys().filter((k) => k !== 'POST /api/undo/drop'), ['PUT /api/peq', 'POST /api/profile']);
  assert.deepEqual(writes('PUT /api/peq')[0].body, { bands: theirs });
  assert.deepEqual(writes('POST /api/profile')[0].body, { name: 'tweeter_protected_allpass', bypass: false });
  assert.deepEqual(mock.profileEQ['listening room'].peq, theirs);
});

test('fallback: Auto on a gateway without the endpoint keeps its own record, and the page going away sends the EQ from before itself', async () => {
  await open('measure.html', { restorePoint: false });
  mock.autoMs = 400;
  await startAuto();
  await until(() => writes('PUT /api/peq').length === 1, 'the trial EQ on the unit');
  assert.deepEqual(mock.notOffered, ['POST /api/restore-point'], 'asked once, and nothing more of what the gateway does not offer');
  const rec = await stored();
  assert.equal(rec.kind, 'auto');
  assert.deepEqual(rec.base.bands, MINE);
  assert.match(rec.base.set, /^before /);
  assert.deepEqual(mock.tagged, [], 'no run id without a point');
  await page.goto('about:blank');
  await until(() => writes('PUT /api/peq').length >= 2, 'the restore sent as the page went');
  assert.deepEqual(writes('PUT /api/peq').at(-1).body, { bands: MINE });
  await page.goto(mock.url + 'index.html');
  await page.waitForSelector('body[data-ready]');
  await until(async () => (await stored()) === null, 'the record forgotten: the unit holds the EQ from before');
  assert.equal(await page.isVisible('#restore-banner'), false);
  await until(() => writes('POST /api/undo/drop').length === 1, 'the undo dropped');
});
