// Passive capture of the stock UI: load page, record HTTP + WS frames + console for N seconds. No clicks.
// CAPTURE_PROXY (e.g. http://127.0.0.1:8899) sends the browser through an HTTP proxy, for when Chrome itself cannot
// reach the unit.
import { chromium } from 'playwright-core';
import fs from 'node:fs';
const [url, out, secs='60', shot] = process.argv.slice(2);
const browser = await chromium.launch({ channel: 'chrome', headless: true,
  proxy: process.env.CAPTURE_PROXY ? { server: process.env.CAPTURE_PROXY } : undefined, args: ['--ignore-certificate-errors'] });
const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 }, ignoreHTTPSErrors: true });
const page = await ctx.newPage();
const cdp = await ctx.newCDPSession(page);
await cdp.send('Network.enable');
const t0 = Date.now(); const t = () => Date.now() - t0;
const log = { url, startedAt: new Date().toISOString(), http: [], ws: [], wsFrames: [], console: [] };
const reqs = new Map();
cdp.on('Network.requestWillBeSent', e => reqs.set(e.requestId, { t: t(), method: e.request.method, url: e.request.url, post: e.request.postData }));
cdp.on('Network.responseReceived', e => { const r = reqs.get(e.requestId); if (r) { r.status = e.response.status; r.mime = e.response.mimeType; } });
cdp.on('Network.loadingFinished', e => { const r = reqs.get(e.requestId); if (r) { r.ms = t() - r.t; r.bytes = e.encodedDataLength; log.http.push(r); reqs.delete(e.requestId); } });
cdp.on('Network.loadingFailed', e => { const r = reqs.get(e.requestId); if (r) { r.failed = e.errorText; r.ms = t() - r.t; log.http.push(r); reqs.delete(e.requestId); } });
cdp.on('Network.webSocketCreated', e => log.ws.push({ t: t(), id: e.requestId, url: e.url, ev: 'created' }));
cdp.on('Network.webSocketClosed', e => log.ws.push({ t: t(), id: e.requestId, ev: 'closed' }));
const wsUrl = id => (log.ws.find(w => w.id === id) || {}).url;
cdp.on('Network.webSocketFrameSent', e => log.wsFrames.push({ t: t(), url: wsUrl(e.requestId), dir: 'out', op: e.response.opcode, data: e.response.payloadData }));
cdp.on('Network.webSocketFrameReceived', e => log.wsFrames.push({ t: t(), url: wsUrl(e.requestId), dir: 'in', op: e.response.opcode, data: e.response.opcode === 1 ? e.response.payloadData : `[binary b64 ${e.response.payloadData.length}] ` + e.response.payloadData.slice(0, 200) }));
page.on('console', m => log.console.push({ t: t(), type: m.type(), text: m.text().slice(0, 500) }));
page.on('pageerror', e => log.console.push({ t: t(), type: 'pageerror', text: String(e).slice(0, 500) }));
await page.goto(url, { waitUntil: 'commit' });
await page.waitForTimeout(Number(secs) * 1000);
try { log.cpu = await page.evaluate(() => new Promise(r => { let n = 0; const s = performance.now(); const f = () => { n++; if (performance.now() - s < 2000) requestAnimationFrame(f); else r({ fps2s: n / 2 }); }; requestAnimationFrame(f); })); } catch (e) { log.cpu = String(e); }
const m = await cdp.send('Performance.enable').then(() => cdp.send('Performance.getMetrics')).catch(e => ({ e: String(e) })); log.metrics = m.metrics ? Object.fromEntries(m.metrics.map(x => [x.name, x.value])) : m;
if (shot) await page.screenshot({ path: shot, timeout: 10000 }).catch(e => log.console.push({ t: t(), type: 'capture', text: 'screenshot failed: ' + e.message.slice(0, 100) }));
for (const r of reqs.values()) { r.pending = true; log.http.push(r); }
fs.writeFileSync(out, JSON.stringify(log, null, 1));
await browser.close();
console.log('http', log.http.length, 'ws', log.ws.length, 'frames', log.wsFrames.length, 'console', log.console.length);
