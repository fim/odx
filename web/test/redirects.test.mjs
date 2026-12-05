// The pages phase 2 replaced: each old address lands on its new home in a browser, query kept (routes.js maps them;
// web/test/routes.test.mjs covers every mapping).
import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { startMock, analysisMeasurements } from './mockgateway.mjs';

let browser, mock;
before(async () => { browser = await chromium.launch({ channel: 'chrome', headless: true }); mock = await startMock({}, { measurements: analysisMeasurements() }); });
after(async () => { mock?.close(); await browser?.close(); });

const cases = [
  ['setup.html', 'measure.html?method=unit'],
  ['setup.html#correction', 'correction.html'],
  ['setup.html#roomeq', 'roomeq.html'],
  ['record.html?tag=cmp-7&purpose=validation', 'measure.html?tag=cmp-7&purpose=validation&method=mic'],
  ['eq.html?left=seatL', 'roomeq.html?left=seatL'],
  ['analysis.html?id=seatL', 'library.html?id=seatL'],
  ['verify.html?group=G', 'validate.html?group=G'],
  ['verify.html?view=sessions&profile=X', 'runs.html?profile=X'],
  ['verify.html?tag=c1', 'runs.html?tag=c1'],
  ['sessions.html?tag=c1', 'runs.html?tag=c1'],
  ['system.html#outputs-panel', 'sound.html'],
  ['manage.html#groups', 'sound.html'],
];

for (const [from, to] of cases) {
  test(`${from} → ${to}`, async () => {
    const page = await browser.newPage();
    await page.goto(mock.url + from);
    await page.waitForURL((u) => !/\/(setup|record|eq|analysis|verify|system|manage|sessions)\.html$/.test(u.pathname));
    const u = new URL(page.url());
    // A page may rewrite its own address once loaded (the state it shows); the landing is what counts here.
    assert.equal(u.pathname.slice(1), to.split('?')[0]);
    await page.waitForSelector('header.shell nav.main-nav a');
    await page.close();
  });
}

test('the redirect keeps the query exactly (checked before the new page runs)', async () => {
  const page = await browser.newPage();
  const seen = [];
  page.on('request', (r) => { if (r.isNavigationRequest()) seen.push(new URL(r.url())); });
  await page.goto(mock.url + 'analysis.html?id=seatL&view=phase&eq=room');
  await page.waitForURL(/library\.html/);
  const landed = seen.find((u) => u.pathname.endsWith('library.html'));
  assert.equal(landed.search, '?id=seatL&view=phase&eq=room');
  await page.close();
});
