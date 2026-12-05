// Level meters from /api/levels, for any element marked data-meter="in-N" or "out-N" (role=meter) with an optional
// data-meter-value="…" readout. The stream is open only while the page is visible, so the gateway holds its
// connection to the unit only while someone is looking. A meter that receives no frame for STALE_MS, or the same
// frame for FROZEN_MS (the unit repeats its last block when a digital source stops), shows silence and is marked
// stale (data-stale on .input-meters and [data-meters]): it never passes a frozen value off as live.

import { minus } from './format.js';

export const METER_FLOOR = -80;
const STALE_MS = 2000;
const FROZEN_MS = 2000;

let source = null;
let lastFrameAt = 0;
let lastKey = '';
let changedAt = 0;
let staleTimer = null;

function silent() {
  const n = (sel) => document.querySelectorAll(sel).length;
  return { in: Array(n('[data-meter^="in-"]')).fill(-120), out: Array(n('[data-meter^="out-"]')).fill(-120) };
}

function setStale(stale) {
  for (const el of document.querySelectorAll('.input-meters, [data-meters]')) el.setAttribute('data-stale', String(stale));
}

/** Draws one frame of levels (dBFS per input and output). */
export function showLevels(l) {
  const set = (key, db) => {
    for (const el of document.querySelectorAll(`[data-meter="${key}"]`)) {
      el.setAttribute('aria-valuenow', String(Math.round(db)));
      el.style.setProperty('--level', String(Math.max(0, (Math.max(db, METER_FLOOR) - METER_FLOOR) / -METER_FLOOR)));
      el.dataset.clip = String(db > -1);
    }
    for (const v of document.querySelectorAll(`[data-meter-value="${key}"]`)) {
      v.textContent = db <= -120 ? '–' : db < METER_FLOOR ? `<${minus(METER_FLOOR)}` : minus(db.toFixed(0));
    }
  };
  (l.in || []).forEach((db, i) => set(`in-${i}`, db));
  (l.out || []).forEach((db, i) => set(`out-${i}`, db));
}

function onFrame(l) {
  const now = performance.now();
  const key = JSON.stringify(l);
  if (key !== lastKey) { lastKey = key; changedAt = now; }
  lastFrameAt = now;
  const frozen = now - changedAt >= FROZEN_MS;
  setStale(frozen);
  showLevels(frozen ? silent() : l);
}

function checkStale() {
  if (performance.now() - lastFrameAt >= STALE_MS) {
    setStale(true);
    showLevels(silent());
  }
}

function sync() {
  const visible = document.visibilityState === 'visible';
  if (visible && !source) {
    source = new EventSource('/api/levels');
    source.addEventListener('levels', (e) => onFrame(JSON.parse(e.data)));
    lastFrameAt = performance.now();
    staleTimer = setInterval(checkStale, 500);
  } else if (!visible && source) {
    source.close();
    source = null;
    clearInterval(staleTimer);
  }
}

/** Starts the meters for this page. */
export function startMeters() {
  sync();
  document.addEventListener('visibilitychange', sync);
}
