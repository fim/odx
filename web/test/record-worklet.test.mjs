// The recording worklet keeps the recording's timeline whole. Seen live (2026-11-14, a UMIK in Chrome): now and then
// a 128-frame render quantum arrived with no input (or the audio thread skipped one), and the worklet recorded
// nothing for it. Each such quantum shifted the recording 2.7 ms against the music, the live measurement could not
// fit a clock to the steps and lost its lock. A missing quantum is recorded as silence of its own length.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

function load() {
  const ctx = { sampleRate: 48000, currentFrame: 0, registered: null };
  ctx.AudioWorkletProcessor = class { constructor() { this.port = { onmessage: null, sent: [], postMessage(m) { this.sent.push(m); } }; } };
  ctx.registerProcessor = (name, cls) => { ctx.registered = cls; };
  vm.createContext(ctx);
  vm.runInContext(readFileSync(new URL('../static/record-worklet.js', import.meta.url), 'utf8'), ctx);
  const p = new ctx.registered();
  return { ctx, p };
}

const quantum = (v) => [[new Float32Array(128).fill(v)]];
const recorded = (p) => p.port.sent.filter((m) => m.type === 'data').flatMap((m) => Array.from(m.samples));

test('a quantum that arrives with no input is recorded as 128 frames of silence', () => {
  const { ctx, p } = load();
  p.port.onmessage({ data: 'start' });
  ctx.currentFrame = 0; p.process(quantum(0.5));
  ctx.currentFrame = 128; p.process([[]]); // no channel this time
  ctx.currentFrame = 256; p.process(quantum(0.25));
  p.port.onmessage({ data: 'stop' });
  const s = recorded(p);
  assert.equal(s.length, 384);
  assert.equal(s[127], 0.5);
  assert.equal(s[128], 0);
  assert.equal(s[255], 0);
  assert.equal(s[256], 0.25);
});

test('a quantum the audio thread skipped (the frame counter jumps) is recorded as silence too', () => {
  const { ctx, p } = load();
  p.port.onmessage({ data: 'start' });
  ctx.currentFrame = 1000; p.process(quantum(0.5));
  ctx.currentFrame = 1384; p.process(quantum(0.25)); // 256 frames went by unseen
  p.port.onmessage({ data: 'stop' });
  const s = recorded(p);
  assert.equal(s.length, 128 + 256 + 128);
  assert.equal(s[128], 0);
  assert.equal(s[384], 0.25);
});

test('an ordinary recording is passed through unchanged', () => {
  const { ctx, p } = load();
  p.port.onmessage({ data: 'start' });
  for (let i = 0; i < 100; i++) { ctx.currentFrame = 5000 + 128 * i; p.process(quantum(i / 100)); }
  p.port.onmessage({ data: 'stop' });
  const s = recorded(p);
  assert.equal(s.length, 12800);
  assert.equal(s[128 * 99], Math.fround(0.99));
});
