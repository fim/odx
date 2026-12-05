// Write classes (docs/DESIGN.md, "Write classes"): the gateway makes only the writes its serve --writes allows and says
// which in the snapshot's `writes`. The pages disable every control of a class that is off, with why, rather than let
// the listener meet the gateway's 403; the mock gateway refuses as the gateway does. Run: npm test (in web/).
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright-core';
import { startMock, WRITE_ROUTES } from './mockgateway.mjs';
import { CLASSES, DESCRIBE, refusal, offClasses, whyOff } from '../static/writes.js';

const repo = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const goSource = (p) => fs.readFileSync(path.join(repo, p), 'utf8');

const inOrder = (cs) => CLASSES.filter((c) => cs.includes(c));

test('the mock classes the same routes as the gateway', () => {
  const go = {};
  const src = goSource('internal/gateway/writes.go');
  // A route's classes: needLevel and the like, or a literal {writes.Measure, writes.Level}; nil is none.
  for (const [, route, v] of src.matchAll(/^\s*"((?:POST|PUT|DELETE|PATCH) [^"]+)":\s*(need\w+|\{[^}]*\}|nil),/gm)) {
    const cs = v === 'nil' ? [] : v.startsWith('need') ? [v.slice(4).toLowerCase()] : [...v.matchAll(/writes\.(\w+)/g)].map((m) => m[1].toLowerCase());
    if (cs.length) go[route] = inOrder(cs);
  }
  assert.ok(Object.keys(go).length > 30, 'the Go table was not found');
  const mock = Object.fromEntries(Object.entries(WRITE_ROUTES).map(([r, cs]) => [r, inOrder(cs)]));
  assert.deepEqual(mock, go);
});

test('the classes, their words and the refusal are the gateway\'s', () => {
  const src = goSource('internal/writes/writes.go');
  const go = {};
  for (const [, c, text] of src.matchAll(/^\s*(Level|Stream|Tone|Profile|Measure):\s*"([^"]+)",$/gm)) go[c.toLowerCase()] = text;
  assert.deepEqual(DESCRIBE, go);
  assert.deepEqual(CLASSES, ['level', 'stream', 'tone', 'profile', 'measure']);
  // As internal/writes' tests have them.
  assert.equal(refusal('tone'), 'writes of class tone (EQ, trims, delays, room EQ and undo) are off on this gateway: start odx serve with --writes tone (or all; env ODX_WRITES) to allow them');
  assert.equal(refusal(['measure', 'level', 'stream']), 'writes of classes level (volume, mute and input), stream (playback through the streamer and the network player) and ' +
    'measure (setup mode, sweeps, test signals, live measurement and comparisons) are off on this gateway: start odx serve with ' +
    '--writes level,stream,measure (or all; env ODX_WRITES) to allow them');
});

test('the mock reads a playback\'s body as the gateway does: a test signal is measure, its Master level', async () => {
  mock = await startMock({ writes: ['stream'] });
  const post = (p, body) => fetch(mock.url + p.slice(1), { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  const r = await post('/api/play', { kind: 'sweep', side: 'L', levelDb: -40 });
  assert.equal(r.status, 403);
  assert.deepEqual(await r.json(), { error: refusal(['level', 'measure']), class: 'level', classes: ['level', 'measure'] });
  assert.equal((await post('/api/measure/auto', { side: 'L' })).status, 403);
  assert.deepEqual(mock.writes, []);
  mock.close();
  mock = null;
});

test('what is off, and why', () => {
  assert.deepEqual(offClasses({}), [], 'a gateway from before write classes makes every write');
  assert.deepEqual(offClasses({ writes: [] }), CLASSES);
  assert.deepEqual(offClasses({ writes: ['level', 'tone'] }), ['stream', 'profile', 'measure']);
  assert.equal(whyOff(['tone'], ['level']), '');
  assert.match(whyOff(['tone', 'profile'], ['measure', 'tone', 'profile']), /no tone or profile writes .*--writes tone,profile/);
});

let browser, mock, ctx;
before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); mock = null; });

async function open(file, writes, wait = '[data-ready]', opts = {}) {
  mock = await startMock({ writes }, opts);
  ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  const page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + file);
  await page.waitForSelector(wait);
  return page;
}

test('the mock refuses a write of a class that is off, before anything', async () => {
  mock = await startMock({ writes: ['level'] });
  const post = (p, body) => fetch(mock.url + p.slice(1), { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  const r = await post('/api/trim', { channel: 2, db: -1 });
  assert.equal(r.status, 403);
  assert.deepEqual(await r.json(), { error: refusal('tone'), class: 'tone', classes: ['tone'] });
  assert.equal((await post('/api/volume', { db: -30 })).status, 200);
  assert.deepEqual(mock.forbidden, ['POST /api/trim']);
  assert.deepEqual(mock.writes.map((w) => w.key), ['POST /api/volume']);
  const info = await (await fetch(mock.url + 'api/info')).json();
  assert.deepEqual(info.writes, ['level']);
});

const disabled = (page, sel) => page.locator(sel).first().evaluate((el) => el.disabled || el.getAttribute('aria-disabled') === 'true');
const title = (page, sel) => page.locator(sel).first().getAttribute('title');

test('a read-only gateway: Listen disables every control that writes, says why, and sends nothing', async () => {
  const page = await open('', []);
  for (const sel of ['#vol-up', '#vol-down', '#mute', '#fader', '[data-source="aes"]', '#profile-pick', '#corr-switch', '#eq-pick', '#eq-switch', '[data-stream="next"]']) {
    assert.equal(await disabled(page, sel), true, `${sel} is enabled`);
    assert.match(await title(page, sel), /--writes/, `${sel} does not say why`);
  }
  assert.match(await title(page, '#vol-up'), /no level writes \(volume, mute and input\)/);
  assert.equal(await page.locator('header.shell .chip.writes').innerText(), 'Read-only');
  // Whatever the page renders next, they stay off; and nothing reaches the gateway.
  mock.push({ volumeDb: -30 });
  await page.waitForTimeout(100);
  assert.equal(await disabled(page, '#vol-up'), true);
  await page.locator('#vol-up').dispatchEvent('click');
  await page.locator('#fader').focus();
  await page.keyboard.press('ArrowUp');
  await page.waitForTimeout(150);
  assert.deepEqual(mock.writes, []);
  assert.deepEqual(mock.forbidden, []);
  assert.deepEqual(page.errors, []);
});

test('only the classes that are off: the rest of Listen works', async () => {
  const page = await open('', ['level']);
  assert.equal(await disabled(page, '#vol-up'), false);
  assert.equal(await disabled(page, '[data-source="aes"]'), false);
  assert.equal(await disabled(page, '#eq-switch'), true);
  assert.match(await title(page, '#eq-switch'), /no tone writes .*--writes tone/);
  assert.match(await page.locator('header.shell .chip.writes').innerText(), /Off: stream, tone, profile, measure/);
  await page.click('#vol-up');
  await page.waitForFunction(() => true);
  for (let i = 0; i < 50 && !mock.writes.length; i++) await page.waitForTimeout(20);
  assert.equal(mock.writes[0]?.key, 'POST /api/volume');
});

test('a gateway that starts allowing writes: the controls come back as the page had them', async () => {
  const page = await open('', []);
  assert.equal(await disabled(page, '#vol-up'), true);
  mock.push({ writes: [...CLASSES] });
  await page.waitForFunction(() => !document.querySelector('#vol-up').disabled);
  assert.equal(await page.locator('#vol-up').getAttribute('title'), null);
  assert.equal(await page.locator('header.shell .chip.writes').isHidden(), true);
});

test('Sound & unit: profile actions are off without the profile class, the set\'s Play with tone', async () => {
  const page = await open('sound.html', ['tone'], 'body[data-ready="1"]');
  await page.locator('#profile-rows .row').first().waitFor();
  assert.equal(await disabled(page, '#profile-rows .row[data-key="listening room"] [data-play]'), true);
  assert.match(await title(page, '#profile-rows .row[data-key="listening room"] [data-play]'), /--writes profile/);
  assert.equal(await disabled(page, '#profile-import-go'), true);
  await page.locator('#profile-rows .row[data-key="listening room"] .more').click();
  for (const item of ['Rename', 'Duplicate', 'Delete']) {
    assert.equal(await page.locator('.menu [role="menuitem"]', { hasText: item }).isDisabled(), true, `${item} is enabled`);
  }
  assert.equal(await page.locator('.menu [role="menuitem"]', { hasText: 'Notes' }).isDisabled(), false);
  assert.equal(await disabled(page, '#eq-power'), false);
});

test('Play: the network player\'s controls are off without the stream class, the volume with level', async () => {
  const page = await open('play.html', ['level'], 'body[data-ready]');
  await page.locator('[data-fe="airplay"] .switch').waitFor();
  assert.equal(await disabled(page, '[data-fe="airplay"] .switch'), true);
  assert.equal(await disabled(page, '[data-output="wired"]'), true);
  assert.equal(await disabled(page, '[data-mode="down"]'), true);
  assert.match(await title(page, '[data-output="wired"]'), /--writes stream/);
});

test('Tune: Auto needs every class (it sweeps through the streamer at a level, tries EQs and profiles); with any off its Start is off and says which', async () => {
  const page = await open('measure.html', ['measure', 'tone']);
  await page.click('#pick-room');
  await page.click('#pick-auto');
  await page.click('#wiz-next');
  await page.locator('#auto-run').waitFor();
  assert.equal(await disabled(page, '#auto-run'), true);
  assert.match(await title(page, '#auto-run'), /no level or stream or profile writes .*--writes level,stream,profile/);
  await page.locator('#auto-run').dispatchEvent('click');
  await page.waitForTimeout(150);
  assert.deepEqual(mock.writes.filter((w) => w.key !== 'PUT /api/prefs/favourite'), []);
});

test('the setup-mode banner\'s way out needs the measure class', async () => {
  const page = await open('', ['level']);
  mock.push({ source: 'setup' });
  await page.locator('#setup-off').waitFor();
  assert.equal(await disabled(page, '#setup-off'), true);
  assert.match(await title(page, '#setup-off'), /--writes measure/);
});

// While a class is off the page keeps rendering: what it wants then (here: −/+ off, the unit gone) is what the
// control comes back to, not what it had when the class went off.
test('a control comes back as the page last wanted it, not as it was when its class went off', async () => {
  const page = await open('play.html', [], 'body[data-ready]');
  assert.equal(await disabled(page, '#vol-up'), true);
  mock.push({ connected: false });
  // What the guard keeps for later follows the page (a later render might not come in time to correct it).
  await page.waitForFunction(() => document.querySelector('#vol-up').getAttribute('data-writes-off') === 'was-off');
  mock.push({ connected: true });
  await page.waitForFunction(() => document.querySelector('#vol-up').getAttribute('data-writes-off') === 'was-on');
  assert.equal(await disabled(page, '#vol-up'), true, 'the page re-enabled it while its class is off');
  mock.push({ connected: false });
  await page.waitForFunction(() => document.querySelector('#vol-up').getAttribute('data-writes-off') === 'was-off');
  mock.push({ writes: [...CLASSES] });
  await page.waitForFunction(() => !document.querySelector('#vol-up').hasAttribute('data-writes-off'));
  assert.equal(await disabled(page, '#vol-up'), true, 'enabled although the unit is not connected');
  mock.push({ connected: true });
  await page.waitForFunction(() => !document.querySelector('#vol-up').disabled);
});

test('a pending decision needs the class of what it switches: profile for a correction, tone for a room EQ', async () => {
  for (const [d, want] of [
    [{ kind: 'profile', next: { profile: 'listening room' }, prev: { profile: 'tweeter_protected_allpass' } }, 'profile'],
    [{ kind: 'eq', next: { set: 'new', bands: [] }, prev: { bands: [] } }, 'tone'],
  ]) {
    mock = await startMock({});
    ctx = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
    await ctx.addInitScript((v) => localStorage.setItem('odx.tune.decision', v), JSON.stringify(d));
    const page = await ctx.newPage();
    await page.goto(mock.url + 'measure.html');
    await page.waitForSelector('#pending:not([hidden])');
    assert.equal(await page.getAttribute('#pending-keep', 'data-writes'), want, d.kind);
    assert.equal(await page.getAttribute('#pending-back', 'data-writes'), want, d.kind);
    await ctx.close();
    mock.close();
  }
  ctx = null;
  mock = null;
});

test('Validate\'s Measure now plays a sweep through the streamer at its Master: measure, stream and level', async () => {
  const page = await open('validate.html', ['measure']);
  assert.equal(await page.getAttribute('#vf-go', 'data-writes'), 'measure stream level');
  assert.equal(await disabled(page, '#vf-go'), true);
});

test('Live: playing a track is measure and stream, a volume for it level; listening to the network player measure', async () => {
  const page = await open('live.html', [...CLASSES]);
  assert.equal(await page.getAttribute('#lv-start', 'data-writes'), 'measure stream');
  await page.fill('#volume', '-35');
  await page.waitForFunction(() => document.querySelector('#lv-start').dataset.writes === 'measure stream level');
  await page.goto(mock.url + 'live.html?source=streamer');
  await page.waitForSelector('[data-ready]');
  assert.equal(await page.getAttribute('#lv-start', 'data-writes'), 'measure');
});

test('a read-only gateway still previews a REW import (its own route, no class); sending it is tone', async () => {
  const page = await open('sound.html', [], 'body[data-ready="1"]');
  await page.click('#edit-bands');
  const text = 'Filter  1: ON  PK  Fc 41.5 Hz  Gain -9.2 dB  Q 5\n';
  await page.setInputFiles('#rew-file', { name: 'left.txt', mimeType: 'text/plain', buffer: Buffer.from(text) });
  await page.waitForFunction(() => /against the unit's bands/.test(document.querySelector('#bands-changes').innerText));
  assert.deepEqual(mock.writes.map((w) => w.key), ['POST /api/peq/import/preview']);
  assert.deepEqual(mock.forbidden, []);
  assert.equal(await disabled(page, '#bands-review'), true);
});
