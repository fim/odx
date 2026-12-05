// The shell (shell.js) on every page: five destinations with the current one marked, the Tune steps or the Library
// sections, the status strip (red with a way out while setup mode mutes the unit), sticky on scroll, a bottom tab
// bar on a phone, and no sideways scroll.
import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock } from './mockgateway.mjs';

let browser, mock;
before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); mock = await startMock(); });
after(async () => { mock?.close(); await browser?.close(); });

// Every page, old URL included, with where it sits in the new layout.
const pages = {
  '': { dest: 'listen' },
  'index.html': { dest: 'listen' },
  'play.html': { dest: 'play' },
  'compare.html': { dest: 'compare' },
  'measure.html': { dest: 'tune', step: 'none' }, // the first choice: Speaker or Room, neither marked yet
  'measure.html?job=room': { dest: 'tune', step: '2' },
  'correction.html': { dest: 'tune', step: '1' },
  'correction.html?mode=room': { dest: 'tune', step: '2' }, // the in-room correction belongs with the room
  'roomeq.html': { dest: 'tune', step: '2' },
  'validate.html': { dest: 'tune', step: '3' },
  'library.html': { dest: 'library', section: 'measurements' },
  'runs.html': { dest: 'library', section: 'runs' },
  'sessions.html': { dest: 'library', section: 'runs' }, // Library › Runs took the sessions in (runs.html)
  'sound.html': { dest: 'library', section: 'sound' },
  'system.html': { dest: 'library', section: 'sound' }, // a stub that lands on Sound & unit
  'manage.html': { dest: 'library', section: 'sound' },
};

async function openAt(m, path, viewport) {
  const ctx = await browser.newContext({ viewport, isMobile: viewport.width < 600, hasTouch: viewport.width < 600 });
  const page = await ctx.newPage();
  page.errors = [];
  page.on('pageerror', (e) => page.errors.push(e.message));
  await page.goto(m.url + path);
  await page.waitForSelector('header.shell nav.main-nav a');
  await page.waitForFunction(() => document.querySelector('header.shell .chip.vol')?.textContent.includes('dB'));
  return { ctx, page };
}

for (const [path, where] of Object.entries(pages)) {
  test(`${path || 'index'}: the five destinations, ${where.dest} marked, status strip, sticky, phone tab bar`, async () => {
    const { ctx, page } = await openAt(mock, path, { width: 390, height: 700 });
    const hrefs = await page.locator('nav.main-nav a').evaluateAll((as) => as.map((a) => a.getAttribute('href')));
    assert.deepEqual(hrefs, ['./', 'play.html', 'compare.html', 'measure.html', 'library.html']);
    assert.deepEqual(await page.locator('nav.main-nav a').allInnerTexts(), ['Listen', 'Play', 'Compare', 'Tune', 'Library']);
    // The product's name is odx: the brand, and the end of every page's title. The unit's maker is not our name.
    assert.equal(await page.locator('header.shell a.brand').innerText(), 'odx');
    assert.match(await page.title(), / · odx$/);
    assert.equal(await page.locator('nav.main-nav a[aria-current="page"]').getAttribute('data-dest'), where.dest);
    if (where.step === 'none') assert.deepEqual([await page.locator('.tune-tabs').count(), await page.locator('.tune-tab[aria-current="page"]').count()], [1, 0]);
    else if (where.step) assert.equal(await page.locator('.tune-tab[aria-current="page"]').getAttribute('data-tab'), where.step);
    else assert.equal(await page.locator('.tune-tabs').count(), 0);
    if (where.section) {
      assert.equal(await page.locator('.sections a[aria-current="page"]').getAttribute('data-section'), where.section);
      assert.deepEqual(await page.locator('.sections a').allInnerTexts(), ['Runs', 'Measurements', 'Sound & unit']);
      assert.deepEqual(await page.locator('.sections a').evaluateAll((as) => as.map((a) => a.getAttribute('href'))), ['runs.html', 'library.html', 'sound.html']);
    }
    // The status strip: input, profile, EQ, volume, connection.
    const strip = await page.locator('.status-strip').innerText();
    assert.match(strip, /In\s+minidisc/);
    assert.match(strip, /Profile\s+tweeter protected allpass/);
    assert.match(strip, /EQ\s+room/);
    assert.match(strip, /−32\.5 dB/);
    assert.match(strip, /Connected/);
    assert.equal(await page.locator('header.shell').getAttribute('data-setup'), 'false');
    assert.equal(await page.locator('.setup-banner').isVisible(), false);
    // On a phone the destinations are a tab bar at the bottom of the screen.
    const bar = await page.locator('nav.main-nav').boundingBox();
    assert.ok(Math.abs(bar.y + bar.height - 700) <= 1, `tab bar at y=${bar.y}+${bar.height}`);
    // Sticky header, no sideways scroll.
    await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight));
    await page.waitForTimeout(50);
    const box = await page.locator('header.shell').boundingBox();
    assert.ok(box && box.y <= 1 && box.y > -1, `header at y=${box?.y} after scrolling`);
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    assert.ok(overflow <= 0, `page scrolls sideways by ${overflow}px`);
    assert.deepEqual(page.errors, []);
    await ctx.close();
  });
}

test('on a wide screen the destinations sit in the header, with the Tune steps and their status under them', async () => {
  const m = await startMock({}, { measurements: [{ id: 'v1', name: 'val L', channel: -1, at: '2026-11-09T22:53:00Z', fs: 48000, context: { purpose: 'validation', profile: 'tweeter_protected_allpass', eqSet: 'room', bands: [{ Fc: 120, dB: -3, Q: 2 }] } }] }); // of what plays now: the bands it recorded are the unit's
  const { ctx, page } = await openAt(m, 'roomeq.html', { width: 1440, height: 900 });
  const nav = await page.locator('nav.main-nav').boundingBox();
  assert.ok(nav.y < 60, `nav at y=${nav.y}`);
  await page.waitForFunction(() => document.querySelector('.tune-tab[data-tab="3"] .tab-meta')?.textContent.startsWith('last'));
  const steps = await page.locator('.tune-tab').allInnerTexts();
  assert.equal(steps.length, 3, 'Speaker, Room, Validate: measuring is part of each, not a step');
  assert.match(steps[0], /Speaker[\s\S]*tweeter protected allpass/);
  assert.match(steps[1], /Room[\s\S]*1 band/);
  assert.match(steps[2], /Validate[\s\S]*last 9 Nov/);
  // Independent pages, not a path: tabs like Library's, no arrows between them and no step numbers or check circles.
  assert.equal(await page.locator('nav.subnav .step-arrow, nav.subnav svg, nav.subnav ol').count(), 0);
  for (const t of steps) assert.doesNotMatch(t, /^\s*[\d✓]/, `tab "${t}" reads as a numbered step`);
  // Done ones carry a quiet mark; the factory profile does not count as a correction made.
  assert.equal(await page.locator('.tune-tab[data-tab="1"]').getAttribute('data-done'), 'false');
  assert.equal(await page.locator('.tune-tab[data-tab="2"]').getAttribute('data-done'), 'true');
  assert.equal(await page.locator('.tune-tab[aria-current="page"]').getAttribute('data-tab'), '2', 'the EQ designer belongs to Room');
  await ctx.close();
  m.close();
});

test('setup mode turns the strip red on every page, and Turn off brings the music back', async () => {
  const m = await startMock({ source: 'setup' });
  after(() => m.close());
  for (const path of ['', 'compare.html', 'library.html']) {
    const { ctx, page } = await openAt(m, path, { width: 390, height: 700 });
    assert.equal(await page.locator('header.shell').getAttribute('data-setup'), 'true');
    const banner = page.locator('.setup-banner');
    assert.equal(await banner.isVisible(), true);
    assert.match(await banner.innerText(), /Setup mode is on/);
    assert.equal(await banner.evaluate((e) => getComputedStyle(e).backgroundColor), 'rgb(58, 30, 30)');
    assert.match(await page.locator('.status-strip .chip.src').innerText(), /Setup mode/);
    if (path === 'library.html') {
      await page.click('#setup-off');
      await page.waitForFunction(() => document.querySelector('header.shell').dataset.setup === 'false');
      assert.deepEqual(m.writes.filter((w) => w.key === 'POST /api/setup').at(-1).body, { on: false });
      assert.equal(await banner.isVisible(), false);
    }
    await ctx.close();
  }
});

test('a refused Turn off says why and keeps the banner', async () => {
  const m = await startMock({ source: 'setup' });
  m.replies['POST /api/setup'] = { status: 502, body: { error: 'unit: refused by the unit: busy' } };
  const { ctx, page } = await openAt(m, 'measure.html', { width: 1024, height: 700 });
  await page.click('#setup-off');
  await page.locator('.toast', { hasText: /Setup mode is still on: busy/ }).waitFor();
  assert.equal(await page.locator('.setup-banner').isVisible(), true);
  await ctx.close();
  m.close();
});

test('the shell names the input by its label and follows a change made elsewhere', async () => {
  const m = await startMock();
  const { ctx, page } = await openAt(m, 'validate.html', { width: 1440, height: 900 });
  m.push({ source: 'aes', volumeDb: -40, muted: true, bypassed: true });
  await page.waitForFunction(() => document.querySelector('.status-strip').innerText.includes('AES'));
  const strip = await page.locator('.status-strip').innerText();
  assert.match(strip, /Muted/);
  assert.match(strip, /\(bypassed\)/);
  // A filter audition owns the bypass: the strip says so, and which branch plays.
  m.push({ profile: 'listening room', bypassed: true, audition: { state: 'running', playing: 'candidate', profile: 'listening room' } });
  await page.waitForFunction(() => document.querySelector('.status-strip').innerText.includes('audition'));
  assert.match(await page.locator('.status-strip').innerText(), /listening room · audition, B/);
  m.push({ connected: false });
  await page.waitForFunction(() => document.querySelector('#conn').innerText.includes('Not connected'));
  await ctx.close();
  m.close();
});

test('on a phone the current Tune step is scrolled into view', async () => {
  const { ctx, page } = await openAt(mock, 'validate.html', { width: 390, height: 700 });
  await page.evaluate(() => document.fonts.ready);
  const b = await page.locator('.tune-tab[aria-current="page"]').boundingBox();
  assert.ok(b.x >= 0 && b.x + b.width <= 390, `step 4 at x=${b.x}, width ${b.width}`);
  assert.equal(await page.evaluate(() => window.scrollX), 0);
  await ctx.close();
});

test('Undo is offered for every new snapshot, also after the gateway restarts and counts from 1 again', async () => {
  const m = await startMock({ undo: { id: 3, what: 'EQ edited', at: '2026-11-10T20:00:00Z', profile: 'x', bands: 1 } });
  const { ctx, page } = await openAt(m, 'library.html', { width: 1024, height: 700 });
  await page.waitForTimeout(150);
  assert.equal(await page.locator('.toast').count(), 0, 'the snapshot already there at load is not offered');
  m.push({ undo: { id: 4, what: 'EQ turned off', at: '2026-11-10T20:01:00Z', profile: 'x', bands: 1 } });
  await page.locator('.toast', { hasText: 'EQ turned off' }).waitFor();
  m.push({ undo: { id: 1, what: 'Selected listening room', at: '2026-11-10T20:05:00Z', profile: 'x', bands: 1 } });
  await page.locator('.toast', { hasText: 'Selected listening room' }).waitFor();
  await ctx.close();
  m.close();
});

test('the volume chip says nothing until the unit has been read, then keeps the last level marked while offline', async () => {
  const m = await startMock({ connected: false, volumeDb: 0 });
  const { ctx, page } = await openAt(m, 'roomeq.html', { width: 1024, height: 700 });
  assert.equal(await page.locator('.chip.vol').innerText(), '– dB');
  m.push({ connected: true, volumeDb: -30 });
  await page.waitForFunction(() => document.querySelector('.chip.vol').textContent === '−30.0 dB');
  m.push({ connected: false });
  await page.waitForFunction(() => document.querySelector('.chip.vol').title.startsWith('Last known'));
  await ctx.close();
  m.close();
});

test('the Room step shows the seat positions in progress, kept across pages, and the steps link the wizard', async () => {
  const m = await startMock({}, { measurements: [{ id: 'p1', name: 'seat pos 1 L', channel: -1, at: '2026-11-10T21:00:00Z', fs: 48000 }] });
  const { ctx, page } = await openAt(m, 'correction.html', { width: 1440, height: 900 });
  assert.deepEqual(await page.locator('.tune-tab').evaluateAll((as) => as.map((a) => a.getAttribute('href'))), ['measure.html?job=speaker', 'measure.html?job=room', 'validate.html']);
  assert.equal(await page.locator('.tune-tab[aria-current="page"]').getAttribute('data-tab'), '1', 'the correction designer belongs to Speaker');
  await page.evaluate(() => localStorage.setItem('odx.measure.session', JSON.stringify({ name: 'seat', total: 5, done: 2 })));
  await page.reload();
  await page.waitForFunction(() => document.querySelector('.tune-tab[data-tab="2"] .tab-meta')?.textContent === '2 of 5 positions');
  assert.equal(await page.locator('#next').getAttribute('href'), 'measure.html?job=room');
  assert.match(await page.locator('#next').innerText(), /Next: Room/);
  await ctx.close();
  m.close();
});
