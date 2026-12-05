// Takes the README's screenshots from the mock gateway (no unit, no real data): node test/screenshots.mjs [OUTDIR]
import { chromium } from 'playwright-core';
import { startMock, analysisMeasurements } from './mockgateway.mjs';

const out = process.argv[2] || '../docs/img';
const mock = await startMock({
  profile: 'maple_a1_room',
  profiles: [
    { name: 'maple_a1_room', hasBypass: true, builtIn: false },
    { name: 'maple_a1_speaker', hasBypass: true, builtIn: false },
    { name: 'tweeter_protected_allpass', hasBypass: false, builtIn: true },
  ],
}, { measurements: analysisMeasurements() });
const browser = await chromium.launch({ channel: 'chrome', headless: true });
const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 }, deviceScaleFactor: 2 });
for (const [name, path] of [['listen', '/'], ['room-eq', '/roomeq.html'], ['compare', '/compare.html'], ['play', '/play.html'], ['library', '/library.html'], ['correction', '/correction.html']]) {
  const page = await ctx.newPage();
  await page.goto(new URL(path, mock.url).href);
  await page.waitForTimeout(1500);
  await page.screenshot({ path: `${out}/${name}.png` });
  await page.close();
}
await browser.close();
process.exit(0);
