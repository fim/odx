// zip.js: a STORE-only zip (no compression: WAVs barely compress) that any unzip reads.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { crc32, zipStore, uniqueNames } from '../static/zip.js';

const enc = (s) => new TextEncoder().encode(s);

test('CRC-32 matches the standard check value', () => {
  assert.equal(crc32(enc('123456789')), 0xCBF43926);
  assert.equal(crc32(new Uint8Array(0)), 0);
});

test('a zip of two files has local headers, a central directory and an end record that unzip reads', () => {
  const at = new Date(2026, 10, 9, 22, 53, 54);
  const z = zipStore([{ name: 'seat left.wav', data: enc('RIFF left') }, { name: 'seat right.wav', data: enc('RIFF right!'), date: at }]);
  const dv = new DataView(z.buffer, z.byteOffset, z.byteLength);
  assert.equal(dv.getUint32(0, true), 0x04034b50, 'local file header');
  assert.equal(dv.getUint16(8, true), 0, 'stored');
  assert.equal(dv.getUint32(14, true), crc32(enc('RIFF left')));
  const end = z.length - 22;
  assert.equal(dv.getUint32(end, true), 0x06054b50, 'end of central directory');
  assert.equal(dv.getUint16(end + 10, true), 2, 'two entries');
  const cd = dv.getUint32(end + 16, true);
  assert.equal(dv.getUint32(cd, true), 0x02014b50, 'central directory header');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'odx-zip-'));
  const file = path.join(dir, 'm.zip');
  fs.writeFileSync(file, z);
  let listing;
  try {
    listing = execFileSync('unzip', ['-l', file], { encoding: 'utf8' });
  } catch (e) {
    if (e.code === 'ENOENT') return; // no unzip here: the byte checks above stand
    throw e;
  }
  assert.match(listing, /seat left\.wav/);
  assert.match(listing, /seat right\.wav/);
  assert.match(listing, /11-09-2026 22:53|2026-11-09 22:53|11-09-26 22:53/, listing); // its own date, not today
  assert.equal(execFileSync('unzip', ['-p', file, 'seat right.wav'], { encoding: 'utf8' }), 'RIFF right!');
  execFileSync('unzip', ['-t', file]);
  fs.rmSync(dir, { recursive: true });
});

test('names are made safe and unique within the archive', () => {
  assert.deepEqual(uniqueNames(['L tweeter', 'L tweeter', 'a/b:c', '', 'L tweeter']), ['L tweeter.wav', 'L tweeter (2).wav', 'a-b-c.wav', 'measurement.wav', 'L tweeter (3).wav']);
  // A name that is literally another's numbered copy never collides with it.
  assert.deepEqual(uniqueNames(['seat', 'seat', 'seat (2)']), ['seat.wav', 'seat (2).wav', 'seat (2) (2).wav']);
  assert.deepEqual(uniqueNames(['seat (2)', 'seat', 'seat']), ['seat (2).wav', 'seat.wav', 'seat (3).wav']);
});
