// Library › Sound & unit (sound.html): one inventory of what shapes the sound and what is stored, replacing System and
// Manage. Every Play goes through a review of what changes before anything is written, then the shell's Undo; every
// destructive action asks first; the lists follow; the page fits a phone. Headless Chrome against the mock gateway.
import { test, before, after, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, analysisMeasurements } from './mockgateway.mjs';

let browser, mock, ctx, page;
before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); });
after(async () => { await browser?.close(); });
afterEach(async () => { await ctx?.close(); mock?.close(); });

const note = (id, text) => ({ id, text, at: '2026-11-10T20:00:00Z' });
const harman = { name: 'target Harman-like 2026-11-11 18:21', bands: [{ Fc: 50, dB: -4, Q: 3, channel: 'L' }, { Fc: 120, dB: -3, Q: 2 }], target: { id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)' } };

async function open(initial = {}, opts = {}, viewport = { width: 1280, height: 900 }) {
  const ms = analysisMeasurements().map((m) => (m.id === 'oldSpkL' ? { ...m, archived: true } : m));
  mock = await startMock(initial, {
    measurements: ms,
    sets: [{ name: 'room', bands: [{ Fc: 120, dB: -3, Q: 2 }] }, { name: 'flat', bands: [] }, harman],
    groups: [
      { name: 'seat', left: ['seatL'], right: ['seatR'], at: '2026-11-09T22:55:00Z', missing: [] },
      { name: 'old', left: ['gone'], right: [], at: '2026-11-08T18:00:00Z', missing: ['gone'] },
    ],
    cals: [
      { id: '7012345-0', name: '7012345_0deg.txt', angle: 0, serial: '7012345', sensFactorDb: -1.2, points: 600, lowHz: 10, highHz: 20000 },
      { id: '7012345-90', name: '7012345_90deg.txt', angle: 90, serial: '7012345', sensFactorDb: -1.2, points: 600, lowHz: 10, highHz: 20000 },
    ],
    prefs: {
      favourites: { profile: ['listening room'], eqset: [] },
      notes: { profile: { 'listening room': [note('n1', 'warmer than the micstand')] }, eqset: { room: [note('n2', 'tames 40 Hz')] }, compare: {}, measurement: { seatL: [note('n3', 'mic 10 cm low')] } },
      orphans: [{ id: 'o1', kind: 'profile', name: 'maple_old', favourite: true, notes: [note('n9', 'too bright')], removed: '2026-11-10T19:00:00Z', reason: 'profile gone from the unit' }],
      sourceLabels: {},
    },
    ...opts,
  });
  ctx = await browser.newContext({ viewport, isMobile: viewport.width < 600, hasTouch: viewport.width < 600 });
  page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(mock.url + 'sound.html');
  await page.waitForSelector('body[data-ready="1"]');
  await page.locator('#profile-rows .row').first().waitFor();
}

const writes = (key) => mock.writes.filter((w) => w.key === key);
// What would change what plays: every write to the unit (prefs, sets and groups are the gateway's own).
const UNIT = /^(POST \/api\/(profile|profile\/bypass|peq\/off|peq\/on|undo|trim|delay)|PUT \/api\/peq|POST \/api\/peq\/sets\/[^/]+\/apply|POST \/api\/peq\/import)$/;
const unitWrites = () => mock.writes.filter((w) => UNIT.test(w.key) && !(w.key === 'POST /api/peq/import' && w.body?.dryRun));
const rowOf = (list, key) => page.locator(`#${list} .row[data-key="${key}"]`);
async function menu(list, key, item) {
  await rowOf(list, key).locator('.more').click();
  await page.locator('.menu [role="menuitem"]', { hasText: item }).click();
}
async function dialog(answer) {
  const d = page.locator('dialog.dlg');
  await d.waitFor();
  const text = await d.innerText();
  await d.locator(answer ? 'button[data-confirm]' : 'button:not([data-confirm])').click();
  await page.waitForFunction(() => !document.querySelector('dialog.dlg'));
  return text;
}
async function until(fn, what) {
  for (let i = 0; i < 150; i++) {
    if (await fn()) return;
    await page.waitForTimeout(20);
  }
  assert.fail(`timed out waiting for ${what}`);
}

// ---- the inventory ------------------------------------------------------------------------------------------------

test('profiles: what each is (factory or ours), its notes, the outputs it drives, favourites first', async () => {
  await open();
  assert.deepEqual(await page.locator('#profile-rows .row-title').allInnerTexts(), ['listening room', 'headphones', 'tweeter protected allpass']);
  const active = rowOf('profile-rows', 'tweeter_protected_allpass');
  assert.match(await active.innerText(), /Playing/);
  assert.match(await active.innerText(), /Factory/);
  const lr = rowOf('profile-rows', 'listening room');
  assert.match(await lr.innerText(), /Ours/);
  assert.match(await lr.innerText(), /1 note/);
  assert.match(await lr.innerText(), /has a bypass version/);
  await until(async () => /drives Bass \/ main left, Bass \/ main right/.test(await lr.innerText()), 'the outputs it drives');
  assert.equal(await lr.locator('.fav').getAttribute('aria-pressed'), 'true');
  assert.equal(await lr.locator('a', { hasText: 'Export' }).getAttribute('href'), '/api/profile/export?name=listening%20room');
  assert.deepEqual(page.errors, []);
});

test('EQ sets: named by what plus when, the stored name and target on a details line, the one on the unit marked', async () => {
  await open();
  const h = rowOf('set-rows', harman.name);
  assert.equal(await h.locator('.row-title').innerText(), 'Harman · 11 Nov 18:21');
  const meta = await h.locator('.row-meta').innerText();
  assert.match(meta, /target Harman-like 2026-11-11 18:21/);
  assert.match(meta, /Harman \(Olive, Welti & McMullin 2013\)/);
  assert.match(meta, /2 bands/);
  assert.match(await rowOf('set-rows', 'room').innerText(), /On the unit/);
  assert.match(await rowOf('set-rows', 'flat').innerText(), /no bands/);
  assert.equal(await h.locator('a', { hasText: 'Edit in Room EQ' }).getAttribute('href'), `roomeq.html?set=${encodeURIComponent(harman.name)}`);
});

// ---- Play: a review, then the write, then Undo ------------------------------------------------------------------

test('Play a profile: the review says what changes, Cancel sends nothing, Play switches and the shell offers Undo', async () => {
  await open();
  await rowOf('profile-rows', 'listening room').locator('button', { hasText: 'Play' }).click();
  const text = await dialog(false);
  assert.match(text, /tweeter protected allpass → listening room/);
  assert.match(text, /its own stored EQ bands/);
  assert.match(text, /Bass \/ main left/);
  assert.deepEqual(unitWrites(), [], 'the review sends nothing');
  await rowOf('profile-rows', 'listening room').locator('button', { hasText: 'Play' }).click();
  await dialog(true);
  await until(() => writes('POST /api/profile').length === 1, 'the switch');
  assert.deepEqual(writes('POST /api/profile')[0].body, { name: 'listening room', bypass: false });
  await page.waitForFunction(() => /Playing/.test(document.querySelector('#profile-rows .row[data-key="listening room"]').innerText));
  const toast = page.locator('.toast', { hasText: 'Selected listening room' });
  await toast.waitFor();
  await toast.locator('button', { hasText: 'Undo' }).click();
  await until(() => writes('POST /api/undo').length === 1, 'the undo');
  await page.waitForFunction(() => /Playing/.test(document.querySelector('#profile-rows .row[data-key="tweeter_protected_allpass"]').innerText));
});

test('the correction of the profile playing is bypassed and put back through a review', async () => {
  await open({ profile: 'listening room' });
  const row = rowOf('profile-rows', 'listening room');
  await row.locator('button', { hasText: 'Bypass' }).click();
  assert.match(await dialog(true), /uncorrected/);
  await until(() => writes('POST /api/profile/bypass').length === 1, 'the bypass');
  assert.deepEqual(writes('POST /api/profile/bypass')[0].body, { on: true });
  await page.waitForFunction(() => /Playing, bypassed/.test(document.querySelector('#profile-rows .row[data-key="listening room"]').innerText));
  await row.locator('button', { hasText: 'Correction on' }).click();
  await dialog(true);
  await until(() => writes('POST /api/profile/bypass').length === 2, 'back on');
  assert.deepEqual(writes('POST /api/profile/bypass')[1].body, { on: false });
  // A profile without a bypass version offers none.
  assert.equal(await rowOf('profile-rows', 'headphones').locator('button', { hasText: 'Bypass' }).count(), 0);
});

test('Play an EQ set: the bands that change against the unit\'s, then apply; the marker moves', async () => {
  await open();
  await rowOf('set-rows', harman.name).locator('button', { hasText: 'Play' }).click();
  const text = await dialog(false);
  assert.match(text, /Play Harman · 11 Nov 18:21\?/);
  assert.match(text, /Left 50 Hz −4\.0 dB, Q 3\.00/);
  assert.match(text, /Written to tweeter protected allpass/);
  assert.deepEqual(unitWrites(), []);
  await rowOf('set-rows', 'flat').locator('button', { hasText: 'Play' }).click();
  assert.match(await dialog(true), /Both 120 Hz −3\.0 dB, Q 2\.00/);
  await until(() => writes('POST /api/peq/sets/flat/apply').length === 1, 'the apply');
  await page.waitForFunction(() => /On the unit/.test(document.querySelector('#set-rows .row[data-key="flat"]').innerText));
  await page.locator('.toast', { hasText: 'EQ set "flat" applied' }).locator('button', { hasText: 'Undo' }).waitFor();
});

test('the EQ is turned off and back on through a review', async () => {
  await open();
  await page.click('#eq-power');
  assert.match(await dialog(true), /bands are kept aside/);
  await until(() => writes('POST /api/peq/off').length === 1, 'off');
  await page.waitForFunction(() => /EQ off/.test(document.querySelector('#eq-state').innerText));
  assert.doesNotMatch(await rowOf('set-rows', 'room').innerText(), /On the unit/);
  await page.click('#eq-power');
  assert.match(await dialog(true), /The bands the gateway kept aside when the EQ was turned off come back on tweeter protected allpass/);
  await until(() => writes('POST /api/peq/on').length === 1, 'on');
  await page.waitForFunction(() => /On the unit/.test(document.querySelector('#set-rows .row[data-key="room"]').innerText));
});

test('nothing writes to the unit in one click: every Play and switch on the page asks first', async () => {
  await open({ profile: 'listening room' });
  const buttons = page.locator('#main button[data-play], #eq-power');
  const n = await buttons.count();
  assert.ok(n >= 6, `${n} play buttons`);
  for (let i = 0; i < n; i++) {
    const b = buttons.nth(i);
    if (await b.isDisabled()) continue;
    await b.click();
    await dialog(false);
  }
  assert.deepEqual(unitWrites(), []);
});

// ---- the bands on the unit: a draft, reviewed, then sent ---------------------------------------------------------

test('editing the bands is a draft until reviewed and sent; Discard drops it', async () => {
  await open();
  assert.match(await page.locator('#bands-table').innerText(), /120 Hz[\s\S]*−3\.0 dB[\s\S]*2\.00[\s\S]*Both/);
  await page.click('#edit-bands');
  await page.locator('#bands-table button', { hasText: 'Remove' }).first().click();
  await page.fill('#band-add [name="fc"]', '40');
  await page.fill('#band-add [name="db"]', '-6');
  await page.fill('#band-add [name="q"]', '4');
  await page.selectOption('#band-add [name="ch"]', 'L');
  await page.click('#band-add button[type="submit"]');
  assert.match(await page.locator('#bands-changes').innerText(), /2 changes/);
  assert.deepEqual(unitWrites(), [], 'a draft sends nothing');
  await page.click('#bands-review');
  const text = await dialog(true);
  assert.match(text, /Both 120 Hz −3\.0 dB, Q 2\.00/);
  assert.match(text, /Left 40 Hz −6\.0 dB, Q 4\.00/);
  await until(() => writes('PUT /api/peq').length === 1, 'the send');
  assert.deepEqual(writes('PUT /api/peq')[0].body, { bands: [{ Fc: 40, dB: -6, Q: 4, channel: 'L' }] });
  await page.waitForFunction(() => /40 Hz/.test(document.querySelector('#bands-table').innerText));
  // A second draft, discarded: nothing sent.
  await page.click('#edit-bands');
  await page.locator('#bands-table button', { hasText: 'Remove' }).first().click();
  await page.click('#bands-discard');
  assert.match(await page.locator('#bands-table').innerText(), /40 Hz/);
  assert.equal(writes('PUT /api/peq').length, 1);
});

test('a REW or Equalizer APO file is read by a preview (no write), reviewed, then sent', async () => {
  await open();
  await page.click('#edit-bands');
  const text = 'Filter  1: ON  PK  Fc 41.5 Hz  Gain -9.2 dB  Q 5\n';
  await page.selectOption('#rew-channel', 'L');
  await page.setInputFiles('#rew-file', { name: 'left.txt', mimeType: 'text/plain', buffer: Buffer.from(text) });
  await until(() => writes('POST /api/peq/import/preview').length === 1, 'the preview');
  assert.deepEqual(writes('POST /api/peq/import/preview')[0].body, { text, channel: 'L' });
  await page.waitForFunction(() => /1 change/.test(document.querySelector('#bands-changes').innerText));
  assert.deepEqual(unitWrites(), []);
  await page.click('#bands-review');
  assert.match(await dialog(true), /Left 42 Hz −9\.2 dB, Q 5\.00/); // fmtHz rounds below 1 kHz
  await until(() => writes('PUT /api/peq').length === 1, 'the send');
  assert.deepEqual(writes('PUT /api/peq')[0].body.bands, [{ Fc: 120, dB: -3, Q: 2 }, { Fc: 41.5, dB: -9.2, Q: 5, channel: 'L' }]);
});

test('save the EQ on the unit as a set', async () => {
  await open();
  await page.locator('#set-save-box summary').click();
  await page.fill('#set-save-name', '  Late night ');
  await page.click('#set-save-go');
  await until(() => writes('PUT /api/peq/sets/Late%20night').length === 1, 'the save');
  assert.deepEqual(writes('PUT /api/peq/sets/Late%20night')[0].body, {});
  await rowOf('set-rows', 'Late night').waitFor();
  assert.match(await rowOf('set-rows', 'Late night').innerText(), /On the unit/);
});

test('saving the unit\'s EQ under an existing set\'s name asks first, with what changes and what the set loses', async () => {
  await open();
  await page.locator('#set-save-box summary').click();
  await page.fill('#set-save-name', harman.name);
  await page.click('#set-save-go');
  const text = await dialog(false);
  assert.match(text, /Replace the saved set “target Harman-like 2026-11-11 18:21”\?/);
  assert.match(text, /It has 2 bands; the unit's 1 takes? their place/);
  assert.match(text, /Left 50 Hz −4\.0 dB, Q 3\.00/, 'the band that goes');
  assert.match(text, /Its target \(designed to Harman[^\n]*\) and its link to the run that made it are replaced/);
  assert.equal(mock.writes.filter((w) => w.key.startsWith('PUT /api/peq/sets/')).length, 0, 'cancelled: nothing saved');
  assert.equal(mock.sets.find((s) => s.name === harman.name).bands.length, 2);
  await page.click('#set-save-go');
  await dialog(true);
  await until(() => mock.writes.some((w) => w.key.startsWith('PUT /api/peq/sets/')), 'the save');
  assert.deepEqual(mock.sets.find((s) => s.name === harman.name).bands, [{ Fc: 120, dB: -3, Q: 2 }]);
});

test('a review that is open follows the unit: what it would do is recomputed, marked, and must be confirmed again', async () => {
  await open();
  await rowOf('set-rows', harman.name).locator('button', { hasText: 'Play' }).click();
  const d = page.locator('dialog.dlg');
  await d.waitFor();
  assert.match(await d.innerText(), /Written to tweeter protected allpass/);
  assert.doesNotMatch(await d.innerText(), /The unit changed/);
  // Someone else switches the profile and edits the EQ while the dialog sits open.
  mock.push({ profile: 'listening room', peq: [{ Fc: 50, dB: -4, Q: 3, channel: 'L' }] });
  await page.waitForFunction(() => /The unit changed: review again/.test(document.querySelector('dialog.dlg').innerText));
  const text = await d.innerText();
  assert.match(text, /Written to listening room/);
  assert.match(text, /Both 120 Hz −3\.0 dB, Q 2\.00/, 'now only the band the unit lacks');
  assert.doesNotMatch(text, /Left 50 Hz/);
  assert.equal(await d.locator('button[data-confirm]').isDisabled(), true, 'a tap under way does not confirm text nobody read');
  await page.waitForFunction(() => !document.querySelector('dialog.dlg button[data-confirm]').disabled);
  // The unit comes to hold the set's bands: nothing is left to review.
  mock.push({ peq: harman.bands });
  await page.waitForFunction(() => !document.querySelector('dialog.dlg'));
  assert.deepEqual(unitWrites(), []);
});

test('Turn the EQ on does not list bands this page cannot vouch for', async () => {
  await open();
  await page.click('#eq-power');
  await dialog(true);
  await until(() => writes('POST /api/peq/off').length === 1, 'off');
  await page.waitForFunction(() => /EQ off/.test(document.querySelector('#eq-state').innerText));
  // Meanwhile the bands kept aside are not the ones this page last saw (another client, another profile's stash).
  mock.stash = [{ Fc: 63, dB: -2, Q: 5 }];
  await page.click('#eq-power');
  const text = await dialog(false);
  assert.match(text, /Turn the EQ on\?/);
  assert.match(text, /The bands the gateway kept aside[^\n]*come back/);
  assert.match(text, /does not say which they are/);
  assert.doesNotMatch(text, /120 Hz/, 'no band the gateway did not vouch for');
});

test('a set a comparison uses is not deleted: the gateway\'s reason is shown and the row stays', async () => {
  await open();
  await fetch(mock.url + 'api/compare', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ mode: 'ab', contenders: [{ profile: 'listening room', eq: 'room' }, { profile: 'listening room', eq: 'flat' }] }) });
  await menu('set-rows', 'flat', 'Delete');
  await dialog(true);
  await page.locator('.toast', { hasText: /not deleted: the EQ set "flat" is used by the comparison c1/ }).waitFor();
  assert.equal(await rowOf('set-rows', 'flat').count(), 1);
  assert.ok(mock.sets.some((s) => s.name === 'flat'));
});

test('a sets file the gateway cannot read is reported where the sets would be', async () => {
  await open({}, { setsError: undefined });
  mock.setsError = 'EQ sets file /x/eq-sets.json could not be read (bad json); fix or remove it';
  await page.reload();
  await page.waitForFunction(() => document.querySelector('#set-rows')?.innerText.includes('could not be read'));
  assert.equal(await page.locator('#set-rows .row').count(), 0);
});

// ---- outputs: locked until unlocked ------------------------------------------------------------------------------

test('outputs are locked until unlocked; a cleared field writes nothing and a refused value goes back', async () => {
  await open();
  assert.equal(await page.locator('[data-trim-mute="0"]').isDisabled(), true);
  await page.click('#edit-outputs');
  await page.click('[data-trim-mute="0"]');
  await until(() => writes('POST /api/trim').length === 1, 'the trim');
  assert.deepEqual(writes('POST /api/trim')[0].body, { channel: 0, muted: true });
  const delay = page.locator('[data-delay="1"]');
  assert.equal(await delay.inputValue(), '48');
  await delay.fill('');
  await delay.blur();
  await page.waitForTimeout(100);
  assert.equal(writes('POST /api/delay').length, 0);
  assert.equal(await delay.inputValue(), '48');
  mock.replies['POST /api/delay'] = { status: 400, body: { error: 'unit: invalid request: delay 60000 outside 0..48000 samples' } };
  await delay.fill('60000');
  await delay.blur();
  await until(() => writes('POST /api/delay').length === 1, 'the delay');
  await page.waitForFunction(() => document.querySelector('[data-delay="1"]').value === '48');
  await page.locator('.toast', { hasText: /outside 0\.\.48000/ }).waitFor();
});

test('unit details are read when opened', async () => {
  await open();
  await page.locator('#unit-info summary').click();
  await page.waitForFunction(() => !/Loading/.test(document.querySelector('#info').innerText));
  assert.ok((await page.locator('#info dt').count()) >= 1);
});

// ---- profiles: rename, duplicate, delete, import ------------------------------------------------------------------

test('profiles: rename, duplicate and a refused rename says why in place', async () => {
  await open();
  await menu('profile-rows', 'listening room', 'Rename');
  const input = page.locator('#profile-rows .rename input');
  await input.fill('lounge');
  await page.locator('#profile-rows .rename button[type=submit]').click();
  await rowOf('profile-rows', 'lounge').waitFor();
  assert.deepEqual(writes('POST /api/profile/rename').at(-1).body, { from: 'listening room', to: 'lounge' });
  await page.waitForFunction(() => document.querySelector('#profile-rows .row[data-key="lounge"] .fav')?.getAttribute('aria-pressed') === 'true');
  await menu('profile-rows', 'lounge', 'Duplicate');
  await rowOf('profile-rows', 'lounge_2').waitFor();
  assert.deepEqual(writes('POST /api/profile/duplicate').at(-1).body, { name: 'lounge' });
  await menu('profile-rows', 'lounge_2', 'Rename');
  await input.fill('lounge');
  await page.locator('#profile-rows .rename button[type=submit]').click();
  await page.locator('#profile-rows .rename .row-error', { hasText: /exists/ }).waitFor();
  await page.locator('#profile-rows .rename button', { hasText: 'Cancel' }).click();
  assert.equal(await page.locator('#profile-rows .rename').count(), 0);
  assert.deepEqual(page.errors, []);
});

test('profiles: delete asks first (cancel sends nothing), says the notes are kept, and the active one is refused', async () => {
  await open();
  await menu('profile-rows', 'listening room', 'Delete');
  const text = await dialog(false);
  assert.match(text, /cannot be undone/);
  assert.match(text, /1 note will be kept under Orphaned notes/);
  assert.equal(writes('POST /api/profile/delete').length, 0);
  await menu('profile-rows', 'listening room', 'Delete');
  await dialog(true);
  await page.waitForFunction(() => !document.querySelector('#profile-rows .row[data-key="listening room"]'));
  assert.deepEqual(writes('POST /api/profile/delete').at(-1).body, { name: 'listening room' });
  await page.locator('#orphan-rows .row', { hasText: 'listening room' }).waitFor();
  await menu('profile-rows', 'tweeter_protected_allpass', 'Delete');
  await page.locator('.toast', { hasText: /switch to another before deleting/ }).waitFor();
  assert.equal(writes('POST /api/profile/delete').length, 1);
});

test('profiles: import a file under a name', async () => {
  await open();
  await page.locator('#profile-import-box summary').click();
  await page.setInputFiles('#profile-file', { name: 'maple.deqx-profile.json', mimeType: 'application/json', buffer: Buffer.from(JSON.stringify({ profileName: 'maple_v4', outputs: [] })) });
  await page.waitForFunction(() => document.querySelector('#profile-import-name').value === 'maple_v4');
  await page.fill('#profile-import-name', 'maple v4');
  await page.click('#profile-import-go');
  await rowOf('profile-rows', 'maple v4').waitFor();
  assert.deepEqual(writes('POST /api/profile/import').at(-1).body, { profile: { profileName: 'maple_v4', outputs: [] }, name: 'maple v4' });
});

test('notes on any profile or set open from its row; the panel defaults to what plays', async () => {
  await open();
  const pn = page.locator('.notes[data-kind="profile"]');
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="profile"]')?.dataset.name === 'tweeter_protected_allpass');
  await menu('profile-rows', 'listening room', 'Notes');
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="profile"]').dataset.name === 'listening room');
  assert.equal(await pn.evaluate((d) => d.open), true);
  assert.match(await pn.innerText(), /warmer than the micstand/);
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="eqset"]')?.dataset.name === 'room');
  await menu('set-rows', 'flat', 'Notes');
  await page.waitForFunction(() => document.querySelector('.notes[data-kind="eqset"]').dataset.name === 'flat');
});

// ---- EQ sets: rename, delete -------------------------------------------------------------------------------------

test('EQ sets: rename in place, delete after asking (cancel sends nothing)', async () => {
  await open();
  await menu('set-rows', 'room', 'Rename');
  await page.fill('#set-rows .rename input', 'room 9 Nov');
  await page.locator('#set-rows .rename button[type=submit]').click();
  await rowOf('set-rows', 'room 9 Nov').waitFor();
  assert.deepEqual(writes('POST /api/peq/sets/room/rename').at(-1).body, { to: 'room 9 Nov' });
  await menu('set-rows', 'room 9 Nov', 'Delete');
  await dialog(false);
  assert.equal(writes('DELETE /api/peq/sets/room%209%20Nov').length, 0);
  await menu('set-rows', 'room 9 Nov', 'Delete');
  assert.match(await dialog(true), /1 note will be kept/);
  await page.waitForFunction(() => !document.querySelector('#set-rows .row[data-key="room 9 Nov"]'));
  assert.equal(writes('DELETE /api/peq/sets/room%209%20Nov').length, 1);
});

// ---- what Manage held ----------------------------------------------------------------------------------------------

test('input names: origin shown, rename and reset to the unit\'s own name', async () => {
  await open();
  const opt1 = rowOf('input-rows', 'optical1');
  assert.match(await opt1.innerText(), /minidisc[\s\S]*named on the unit \(default Optical 1\)/);
  assert.match(await rowOf('input-rows', 'coax').innerText(), /the default name/);
  await opt1.locator('button', { hasText: 'Rename' }).click();
  await page.fill('#input-rows .rename input', 'MiniDisc Pro');
  await page.locator('#input-rows .rename button[type=submit]').click();
  await page.waitForFunction(() => /MiniDisc Pro[\s\S]*your name; the unit calls it minidisc/.test(document.querySelector('#input-rows .row[data-key="optical1"]').innerText));
  assert.deepEqual(writes('PUT /api/prefs/source-label').at(-1).body, { source: 'optical1', label: 'MiniDisc Pro' });
  await page.locator('#input-rows .row[data-key="optical1"] button', { hasText: 'Use “minidisc”' }).click();
  await page.waitForFunction(() => /named on the unit/.test(document.querySelector('#input-rows .row[data-key="optical1"]').innerText));
  assert.deepEqual(writes('PUT /api/prefs/source-label').at(-1).body, { source: 'optical1', label: null });
});

test('measurement groups: missing members flagged, rename, edit members, delete', async () => {
  await open();
  assert.match(await rowOf('group-rows', 'old').innerText(), /1 missing/);
  assert.equal(await rowOf('group-rows', 'seat').locator('a').getAttribute('href'), 'roomeq.html?group=seat');
  await menu('group-rows', 'seat', 'Rename');
  await page.fill('#group-rows .rename input', 'seat 9 Nov');
  await page.locator('#group-rows .rename button[type=submit]').click();
  await rowOf('group-rows', 'seat 9 Nov').waitFor();
  assert.deepEqual(writes('POST /api/measure-groups/seat/rename').at(-1).body, { to: 'seat 9 Nov' });
  await menu('group-rows', 'seat 9 Nov', 'Edit members');
  const ed = page.locator('.members');
  await ed.waitFor();
  assert.match(await ed.innerText(), /seat left \(micstand\)[\s\S]*centre/);
  const addL = ed.locator('select[aria-label="Add a left seat sweep"]');
  assert.equal((await addL.locator('option').allInnerTexts()).length, 2);
  await addL.selectOption('oldSeatL');
  await ed.locator('button[aria-label="Make seat left (8 Nov) the centre"]').click();
  await ed.locator('button[aria-label="Remove seat right (micstand)"]').click();
  await ed.locator('button', { hasText: 'Save members' }).click();
  await page.waitForFunction(() => !document.querySelector('.members'));
  assert.deepEqual(writes('PUT /api/measure-groups/seat%209%20Nov').at(-1).body, { left: ['oldSeatL', 'seatL'], right: [] });
  assert.match(await rowOf('group-rows', 'seat 9 Nov').innerText(), /2 left positions, 0 right/);
  await menu('group-rows', 'old', 'Delete');
  assert.match(await dialog(true), /sweeps stay in the Library/);
  await page.waitForFunction(() => !document.querySelector('#group-rows .row[data-key="old"]'));
  assert.equal(writes('DELETE /api/measure-groups/old').length, 1);
});

test('microphone calibrations: listed, added from a file, deleted after asking', async () => {
  await open();
  assert.match(await rowOf('cal-rows', '7012345-90').innerText(), /90°[\s\S]*serial 7012345[\s\S]*sens factor −1.2 dB[\s\S]*10 Hz – 20 kHz/);
  await page.locator('#cal-add').evaluate((f) => { f.closest('details').open = true; });
  await page.setInputFiles('#cal-file', { name: '7099999_90deg.txt', mimeType: 'text/plain', buffer: Buffer.from('"Sens Factor =-0.8dB, SERNO: 7099999"\n20 -1.0\n1000 0\n') });
  await page.click('#cal-go');
  await rowOf('cal-rows', '7099999-90').waitFor();
  const w = writes('POST /api/mic/cal').at(-1).body;
  assert.equal(w.fileName, '7099999_90deg.txt');
  assert.equal(w.angle, undefined, 'the angle comes from the file name unless chosen');
  await rowOf('cal-rows', '7012345-0').locator('button', { hasText: 'Delete' }).click();
  await dialog(false);
  assert.equal(writes('DELETE /api/mic/cal/7012345-0').length, 0);
  await rowOf('cal-rows', '7012345-0').locator('button', { hasText: 'Delete' }).click();
  await dialog(true);
  await page.waitForFunction(() => !document.querySelector('#cal-rows .row[data-key="7012345-0"]'));
});

test('notes and orphans: every note by item, orphans restored onto a chosen item or cleared', async () => {
  await open();
  const notes = await page.locator('#note-rows .row').allInnerTexts();
  assert.equal(notes.length, 3);
  assert.ok(notes.some((t) => /Measurement seat left \(micstand\)[\s\S]*mic 10 cm low/.test(t)));
  assert.match(await page.locator('#favs').innerText(), /Profiles: listening room/);
  assert.equal(await page.locator('#note-rows .row[data-key="measurement:seatL"] a').getAttribute('href'), 'library.html?id=seatL');
  assert.equal(await page.locator('#note-rows .row[data-key="profile:listening room"] a').getAttribute('href'), 'sound.html#profiles');
  const orphan = rowOf('orphan-rows', 'o1');
  assert.match(await orphan.innerText(), /Profile maple old[\s\S]*was a favourite[\s\S]*profile gone from the unit[\s\S]*too bright/);
  await orphan.locator('select').selectOption('listening room');
  await orphan.locator('button', { hasText: 'Restore' }).click();
  await page.waitForFunction(() => !document.querySelector('#orphan-rows .row'));
  assert.deepEqual(writes('POST /api/prefs/orphans/o1/restore').at(-1).body, { name: 'listening room' });
  await page.waitForFunction(() => /2 notes/.test(document.querySelector('#note-rows .row[data-key="profile:listening room"]')?.innerText || ''));
});

test('orphans: clear one and clear all, each after asking', async () => {
  await open({}, {
    prefs: {
      favourites: { profile: [], eqset: [] }, notes: { profile: {}, eqset: {}, compare: {}, measurement: {} }, sourceLabels: {},
      orphans: [
        { id: 'o1', kind: 'eqset', name: 'gone', favourite: false, notes: [note('a', 'x')], removed: '2026-11-10T19:00:00Z', reason: 'EQ set deleted' },
        { id: 'o2', kind: 'measurement', name: 'm9', favourite: false, notes: [note('b', 'y')], removed: '2026-11-10T19:00:00Z', reason: 'measurement deleted' },
        { id: 'o3', kind: 'compare', name: 'c3', favourite: false, notes: [note('c', 'z')], removed: '2026-11-10T19:00:00Z', reason: 'comparison abandoned' },
      ],
    },
  });
  assert.match(await page.locator('.inv-index a[data-sec="notes"]').innerText(), /3 orphans/);
  await rowOf('orphan-rows', 'o1').locator('button', { hasText: 'Clear' }).click();
  await dialog(true);
  await page.waitForFunction(() => document.querySelectorAll('#orphan-rows .row').length === 2);
  await page.click('#orphans-clear');
  await dialog(false);
  assert.equal(writes('DELETE /api/prefs/orphans').length, 0);
  await page.click('#orphans-clear');
  assert.match(await dialog(true), /2 removed items/);
  await page.waitForFunction(() => !document.querySelector('#orphan-rows .row'));
});

test('archived measurements and where the gateway keeps things: paths, MCP address, the CA for a phone', async () => {
  await open();
  assert.match(await page.locator('#archived-text').innerText(), /1 measurement archived/);
  assert.equal(await page.locator('#archived-text a').getAttribute('href'), 'library.html?archived=1');
  const data = await page.locator('#data-list').innerText();
  assert.match(data, /Measurements\s+\/home\/x\/Library\/Application Support\/odx\/measurements/);
  assert.match(data, /music −10 dB · sweeps −20 dB/);
  assert.equal(await page.locator('#mcp-url').innerText(), mock.url + 'mcp');
  assert.equal(await page.locator('#ca-link').getAttribute('href'), '/odx-ca.pem');
});

// ---- blind test, phone -----------------------------------------------------------------------------------------------

test('during a blind test the profiles, bands and outputs are hidden and nothing can be played', async () => {
  await open();
  mock.push({ blind: true, profile: '', profiles: [], peq: [], masked: ['profile', 'peq'], compare: { id: 'c1', mode: 'blind', baseDb: -30 } });
  await page.locator('#blind-banner').waitFor();
  assert.equal(await page.locator('#profile-rows .row').count(), 0);
  assert.equal(await page.locator('#profile-import-box').isVisible(), false);
  assert.equal(await page.locator('#bands-h').isVisible(), false);
  assert.equal(await page.locator('#outputs-h').isVisible(), false);
  for (const b of await page.locator('#set-rows button[data-play]').all()) assert.equal(await b.isDisabled(), true);
  assert.equal(await page.locator('#eq-power').isDisabled(), true);
  assert.equal(await page.locator('.notes[data-kind="profile"]').isVisible(), false);
  mock.push({ blind: false, masked: undefined, compare: undefined, profile: 'tweeter_protected_allpass', profiles: [{ name: 'headphones', hasBypass: false, builtIn: true }, { name: 'tweeter_protected_allpass', hasBypass: false, builtIn: true }], peq: [{ Fc: 120, dB: -3, Q: 2 }] });
  await page.waitForFunction(() => document.querySelector('#blind-banner').hidden);
  assert.equal(await page.locator('#bands-h').isVisible(), true);
  await rowOf('profile-rows', 'headphones').waitFor();
});

test('a phone: one column, a jump list instead of the index, nothing scrolls sideways; buttons easy to tap', async () => {
  await open({}, {}, { width: 390, height: 800 });
  assert.equal(await page.locator('.inv-index ol').isVisible(), false);
  assert.equal(await page.locator('#jump').isVisible(), true);
  await menu('group-rows', 'seat', 'Edit members');
  await page.locator('.members').waitFor();
  await page.click('#edit-bands');
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  assert.ok(overflow <= 0, `page scrolls sideways by ${overflow}px`);
  for (const sel of ['#eq-power', '#set-rows .row[data-key="flat"] button[data-play]', '#profile-rows .row[data-key="headphones"] button[data-play]']) {
    const b = await page.locator(sel).boundingBox();
    assert.ok(b.height >= 44, `${sel} is ${b.height}px tall`);
    assert.ok(b.x >= 0 && b.x + b.width <= 390, `${sel} sticks out`);
  }
  await page.selectOption('#jump', 'outputs');
  await page.waitForFunction(() => document.querySelector('#outputs').getBoundingClientRect().top < 400);
  assert.deepEqual(page.errors, []);
});

test('the old addresses land on their sections: System\'s outputs, Manage\'s sets', async () => {
  await open();
  await page.goto(mock.url + 'system.html#outputs-panel');
  await page.waitForURL(/sound\.html#outputs$/);
  await page.waitForSelector('body[data-ready="1"]');
  await page.goto(mock.url + 'manage.html?x=1#sets');
  await page.waitForURL(/sound\.html\?x=1#sets$/);
});

// ---- review fixes carried from Manage (2026-11-11) -------------------------------------------------------------------

test('a member added from the picker shows at once, while the picker still has the focus', async () => {
  await open();
  await menu('group-rows', 'seat', 'Edit members');
  const ed = page.locator('.members');
  await ed.waitFor();
  const addL = ed.locator('select[aria-label="Add a left seat sweep"]');
  await addL.focus();
  await addL.selectOption('oldSeatL');
  await page.waitForFunction(() => /seat left \(8 Nov\)/.test(document.querySelector('.members .mem-col.l ol').textContent), null, { timeout: 2000 });
});

test('a prefs change waits while a picker is in use, then shows', async () => {
  await open();
  const sel = rowOf('orphan-rows', 'o1').locator('select');
  await sel.focus();
  await page.evaluate(() => { document.activeElement.dataset.mark = 'same node'; });
  mock.prefs.notes.eqset.room.push(note('n7', 'second take'));
  mock.push({ prefsRev: 9 });
  await page.waitForTimeout(400);
  assert.equal(await page.evaluate(() => document.activeElement?.dataset.mark), 'same node', 'the picker in use is not redrawn');
  await page.evaluate(() => document.activeElement.blur());
  await page.waitForFunction(() => /2 notes/.test(document.querySelector('#note-rows .row[data-key="eqset:room"]')?.innerText || ''));
});
