// Favourites, notes and input names across the pages: headless Chrome against the mock gateway, at phone size.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, baseState, contextMeasurements } from './mockgateway.mjs';

let browser, mock, page, ctx;

before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { mock?.close(); await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); });

async function open(path, initial = {}, opts = {}) {
  mock = await startMock(initial, opts);
  ctx = await browser.newContext({ viewport: { width: 390, height: 844 } });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e));
  await page.goto(mock.url + path);
  await page.waitForSelector('[data-ready]');
}

const writes = (key) => mock.writes.filter((w) => w.key === key);
async function until(fn, what) {
  for (let i = 0; i < 100; i++) {
    if (await fn()) return;
    await page.waitForTimeout(20);
  }
  assert.fail(`timed out waiting for ${what}`);
}
const optionTexts = (sel) => page.locator(`${sel} option`).allInnerTexts();
const note = (at, text, extra = {}) => ({ id: `n-${text.length}-${at}`, text, at, ...extra });

// ---- Listen: input names ----

test('input buttons show each input’s name, and the unit’s own name for one renamed on the unit', async () => {
  await open('');
  assert.equal(await page.locator('[data-source="optical1"] .name').innerText(), 'minidisc');
  assert.match(await page.locator('[data-source="optical1"] .kind').innerText(), /Optical 1/);
  assert.equal(await page.locator('[data-source="optical2"] .name').innerText(), 'Optical 2');
  assert.deepEqual(page.errors, []);
});

// ---- Library › Sound & unit: favourites ----

const favOf = (list, key) => page.locator(`#${list} .row[data-key="${key}"] .fav`);

test('favourite profiles come first, and the active profile can be starred', async () => {
  await open('sound.html', {}, { prefs: { favourites: { profile: ['listening room'], eqset: [] } } });
  await page.waitForFunction(() => document.querySelector('#profile-rows .row')?.dataset.key === 'listening room');
  assert.equal(await favOf('profile-rows', 'listening room').getAttribute('aria-pressed'), 'true');
  assert.equal(await favOf('profile-rows', 'tweeter_protected_allpass').getAttribute('aria-pressed'), 'false');
  await favOf('profile-rows', 'tweeter_protected_allpass').click();
  await until(() => writes('PUT /api/prefs/favourite').length === 1, 'the favourite');
  assert.deepEqual(writes('PUT /api/prefs/favourite')[0].body, { kind: 'profile', name: 'tweeter_protected_allpass', on: true });
  await page.waitForFunction(() => document.querySelector('#profile-rows .row[data-key="tweeter_protected_allpass"] .fav')?.getAttribute('aria-pressed') === 'true');
});

test('favourite EQ sets come first, and a set is starred from its row', async () => {
  await open('sound.html', {}, { prefs: { favourites: { profile: [], eqset: ['flat'] } } });
  await page.waitForFunction(() => document.querySelector('#set-rows .row')?.dataset.key === 'flat');
  const names = await page.locator('#set-rows .row').evaluateAll((rs) => rs.map((r) => r.dataset.key));
  assert.deepEqual(names, ['flat', 'room']);
  await favOf('set-rows', 'room').click();
  await until(() => writes('PUT /api/prefs/favourite').length === 1, 'the favourite');
  assert.deepEqual(writes('PUT /api/prefs/favourite')[0].body, { kind: 'eqset', name: 'room', on: true });
});

// ---- Library › Sound & unit: notes ----

test('notes on the active profile: add, edit, delete', async () => {
  await open('sound.html', {}, { prefs: { notes: { profile: { tweeter_protected_allpass: [note('2026-11-10T19:00:00Z', 'factory sound', { author: 'Mac' })] }, eqset: {}, compare: {}, measurement: {} } } });
  const panel = page.locator('.notes[data-kind="profile"]');
  await panel.locator('summary').click();
  assert.match(await panel.locator('.note').first().innerText(), /factory sound/);
  assert.match(await panel.locator('.note').first().innerText(), /Mac/);
  await panel.locator('.note-add textarea').fill('bass is lean');
  await panel.locator('.note-add button').click();
  await until(() => writes('POST /api/prefs/notes').length === 1, 'the note');
  const body = writes('POST /api/prefs/notes')[0].body;
  assert.equal(body.kind, 'profile');
  assert.equal(body.name, 'tweeter_protected_allpass');
  assert.equal(body.text, 'bass is lean');
  await page.waitForFunction(() => document.querySelectorAll('.notes[data-kind="profile"] .note').length === 2);
  // Edit the new one.
  await panel.locator('.note').nth(1).locator('[data-note-edit]').click();
  await panel.locator('.note-edit textarea').fill('bass is lean below 40 Hz');
  await panel.locator('.note-edit button[type="submit"]').click();
  await until(() => writes('PUT /api/prefs/notes/n1').length === 1, 'the edit');
  assert.deepEqual(writes('PUT /api/prefs/notes/n1')[0].body, { text: 'bass is lean below 40 Hz' });
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="profile"] .note:nth-child(2) .note-text')?.textContent === 'bass is lean below 40 Hz');
  // Delete asks for a second tap.
  await panel.locator('.note').nth(1).locator('[data-note-delete]').click();
  assert.equal(writes('DELETE /api/prefs/notes/n1').length, 0, 'one tap does not delete');
  await panel.locator('.note').nth(1).locator('[data-note-delete]').click();
  await until(() => writes('DELETE /api/prefs/notes/n1').length === 1, 'the delete');
  await page.waitForFunction(() => document.querySelectorAll('.notes[data-kind="profile"] .note').length === 1);
});

test('a note being edited keeps what was typed while the snapshot keeps arriving (Listen, where the volume moves)', async () => {
  await open('', {}, { prefs: { notes: { profile: { tweeter_protected_allpass: [note('2026-11-10T19:00:00Z', 'factory sound')] }, eqset: {}, compare: {}, measurement: {} } } });
  const panel = page.locator('.notes[data-kind="profile"]');
  await page.click('#profile-notes-btn'); // on Listen the notes open in an overlay from the (i) by the name
  await panel.locator('[data-note-edit]').click();
  await panel.locator('.note-edit textarea').fill('half typed');
  mock.push({ volumeDb: -31 });
  mock.push({ volumeDb: -30 });
  await page.waitForFunction(() => document.querySelector('#vol-readout').innerText.includes('30.0'));
  assert.equal(await panel.locator('.note-edit textarea').inputValue(), 'half typed');
});

test('notes on the EQ set that is on, and none while no saved set matches', async () => {
  await open('sound.html');
  const panel = page.locator('.notes[data-kind="eqset"]');
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="eqset"]')?.dataset.name === 'room');
  await panel.locator('summary').click();
  await panel.locator('.note-add textarea').fill('tight');
  await panel.locator('.note-add button').click();
  await until(() => writes('POST /api/prefs/notes').length === 1, 'the note');
  assert.equal(writes('POST /api/prefs/notes')[0].body.name, 'room');
  mock.push({ peq: [{ Fc: 50, dB: -1, Q: 1 }] });
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="eqset"]').hidden);
});

test('a change made elsewhere shows up when the snapshot says the notes changed', async () => {
  await open('sound.html');
  await page.locator('.notes[data-kind="profile"] summary').click();
  mock.prefs.notes.profile.tweeter_protected_allpass = [note('2026-11-10T20:00:00Z', 'from the CLI')];
  mock.push({ prefsRev: 5 });
  await page.waitForFunction(() => /from the CLI/.test(document.querySelector('.notes[data-kind="profile"]').textContent));
});

test('during a blind test the profile and EQ notes are hidden', async () => {
  await open('sound.html');
  mock.push({ blind: true, profile: '', peq: [], masked: ['profile'] });
  await page.waitForFunction(() => document.body.dataset.blind === 'true');
  assert.equal(await page.locator('.notes[data-kind="profile"]').isVisible(), false);
  assert.equal(await page.locator('.notes[data-kind="eqset"]').isVisible(), false);
  assert.equal(await page.locator('#profile-rows .fav').count(), 0);
});

test('a preferences file the gateway cannot read is reported where the notes are', async () => {
  mock = null;
  await open('sound.html', {}, {});
  mock.prefsError = 'storage: the preferences file /x/prefs.json could not be read';
  mock.push({ prefsRev: 9 });
  await page.locator('.notes[data-kind="profile"] summary').click();
  await page.waitForFunction(() => /could not be read/.test(document.querySelector('.notes[data-kind="profile"] .notes-error').textContent));
});

// ---- compare page ----

const seat = (id, channel) => ({ id, name: id, channel, at: '2026-11-09T22:53:54Z', fs: 48000, levelDb: -32, filter: 'flat', analysis: {} });
const seats = [seat('seatL', -1), seat('seatR', -2)];
const cmpProfiles = [...baseState().profiles, { name: 'maple_a1_room', hasBypass: true, builtIn: false }, { name: 'maple_v3_micstand', hasBypass: true, builtIn: false }];

test('compare: favourites first and starred in the pickers; what is playing names the input', async () => {
  await open('compare.html', { profiles: cmpProfiles, profile: 'maple_a1_room' }, {
    sets: [{ name: 'room', bands: [] }, { name: 'micstand 9 Nov', bands: [] }], measurements: seats,
    prefs: { favourites: { profile: ['maple_v3_micstand'], eqset: ['micstand 9 Nov'] } },
  });
  await page.waitForSelector('[data-field="profile"] option', { state: 'attached' });
  const prof = await page.locator('[data-field="profile"]').first().locator('option').allInnerTexts();
  assert.equal(prof[0], '★ maple v3 micstand');
  const eqs = await page.locator('[data-field="eq"]').first().locator('option').allInnerTexts();
  assert.equal(eqs[2], '★ micstand 9 Nov', 'after its own EQ and no EQ, the favourite set first');
  assert.match(await page.locator('#unit-now').innerText(), /input minidisc/);
});

test('compare: the results take notes on the comparison', async () => {
  await open('compare.html', { profiles: cmpProfiles, profile: 'maple_a1_room' }, { sets: [{ name: 'room', bands: [] }], measurements: seats });
  await page.click('#start');
  await page.waitForSelector('#session:not([hidden])');
  assert.deepEqual(page.errors, []);
  page.once('dialog', (d) => d.accept());
  await page.click('#end');
  await page.waitForSelector('#results:not([hidden])');
  const panel = page.locator('#results .notes');
  assert.equal(await panel.getAttribute('data-kind'), 'compare');
  assert.equal(await panel.getAttribute('data-name'), 'c1');
  await panel.locator('.note-add textarea').fill('B sounded wider');
  await panel.locator('.note-add button').click();
  await until(() => writes('POST /api/prefs/notes').length === 1, 'the note');
  assert.deepEqual({ ...writes('POST /api/prefs/notes')[0].body, author: undefined }, { kind: 'compare', name: 'c1', text: 'B sounded wider', author: undefined });
  await page.waitForFunction(() => /B sounded wider/.test(document.querySelector('#results .notes .notes-log').textContent));
});

// ---- measurements and validation ----

const withSource = () => contextMeasurements().map((m) => (m.id === 'vA-L' ? { ...m, context: { ...m.context, source: 'optical1' } } : m));

test('library: notes on the shown measurement, the input by name, favourite sets first', async () => {
  await open('library.html?id=vA-L', {}, {
    measurements: withSource(),
    prefs: { favourites: { profile: [], eqset: ['room'] }, notes: { profile: {}, eqset: {}, compare: {}, measurement: { 'vA-L': [note('2026-11-10T21:05:00Z', 'mic 10 cm low')] } } },
  });
  assert.match(await page.locator('#an-ctx').innerText(), /input minidisc/);
  const panel = page.locator('.notes[data-kind="measurement"]');
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="measurement"] .notes-count')?.textContent === '1');
  assert.equal(await panel.getAttribute('data-name'), 'vA-L');
  await panel.locator('summary').click();
  assert.match(await panel.innerText(), /mic 10 cm low/);
  await panel.locator('.note-add textarea').fill('redo with the mic higher');
  await panel.locator('.note-add button').click();
  await until(() => writes('POST /api/prefs/notes').length === 1, 'the note');
  assert.equal(writes('POST /api/prefs/notes')[0].body.name, 'vA-L');
  const eqOptions = await page.locator('#eq option').allInnerTexts();
  assert.deepEqual(eqOptions.slice(0, 2), ['Off', '★ room']);
});

test('room EQ: favourite sets first and starred in the start-from picker', async () => {
  await open('roomeq.html', {}, { prefs: { favourites: { profile: [], eqset: ['room'] } } });
  await page.waitForFunction(() => [...document.querySelectorAll('#source option')].some((o) => o.textContent.includes('★')));
  const opts = await optionTexts('#source');
  const sets = opts.filter((o) => o.includes('Set:'));
  assert.match(sets[0], /^★ Set: room/);
});
