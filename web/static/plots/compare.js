// What a comparison's options will sound like (compare.html), pure so node tests it: each option's predicted response
// (the gateway's compare.CurvesOf, level-matched), each other option minus a reference (A unless the listener picks
// another), a plain-language summary by band, and the SVG.
// The log-frequency scale, padding, colours and grid classes are the live plot's (plots/live.js), so the two read
// alike.

import { xOf, fmtHz, minus, PAD, STATE_COLOURS } from './live.js';

/** Each label's colour, in label order (A, B, C, D or 1–4): the live plot's state colours. */
export const COLOURS = STATE_COLOURS;

/** The bands the summary reads, split where a target's bass shelf and its treble tilt are. */
export const BANDS = [
  { key: 'bass', lo: 0, hi: 120, words: 'bass (below 120 Hz)' },
  { key: 'midrange', lo: 120, hi: 3000, words: 'midrange' },
  { key: 'treble', lo: 3000, hi: Infinity, words: 'treble (above 3 kHz)' },
];

/** Below this (rounded to 0.1 dB) a band's difference reads as "the same". */
const SAME_DB = 0.25;

const pick = (c, view) => (view === 'filter' ? c.filter : c.atSeat).both;

/** Each option's L+R curve, at the seat ('seat') or its filter alone ('filter'): [{label, name, colour, db}]. */
export function series(curves, view) {
  return curves.contenders.map((c, i) => ({ label: c.label, name: c.name, colour: COLOURS[i % COLOURS.length], db: pick(c, view), hz: curves.hz }));
}

/** Every option but the reference (by index, A by default) minus the reference, in its own colour: [{label, colour, db}]. */
export function deltas(curves, view, refIdx = 0) {
  const ref = pick(curves.contenders[refIdx], view);
  return curves.contenders.flatMap((c, i) => (i === refIdx ? [] : [{
    label: c.label, name: c.name, colour: COLOURS[i % COLOURS.length], hz: curves.hz, db: pick(c, view).map((v, k) => v - ref[k]),
  }]));
}

/** The mean of db over each band's grid points: {bass, midrange, treble}. */
export function bandMeans(hz, db) {
  const out = {};
  for (const b of BANDS) {
    const v = db.filter((_, i) => hz[i] >= b.lo && hz[i] < b.hi);
    out[b.key] = v.length ? v.reduce((s, x) => s + x, 0) / v.length : 0;
  }
  return out;
}

const join = (parts) => (parts.length < 2 ? parts.join('') : `${parts.slice(0, -1).join(', ')} and ${parts.at(-1)}`);

/** One sentence per option but the reference: how much more or less bass, midrange and treble it has, as heard. */
export function summary(curves, view, refIdx = 0) {
  const a = curves.contenders[refIdx].label;
  return deltas(curves, view, refIdx).map((d) => {
    const m = bandMeans(curves.hz, d.db);
    if (BANDS.every((b) => Math.abs(m[b.key]) < SAME_DB)) return `${d.label} and ${a} are within 0.2 dB of each other in the bass, midrange and treble, at matched loudness.`;
    const parts = BANDS.map((b) => {
      const v = m[b.key];
      if (Math.abs(v) < SAME_DB) return `the same ${b.words}`;
      return `${Math.abs(v).toFixed(1)} dB ${v > 0 ? 'more' : 'less'} ${b.words}`;
    });
    return `${d.label} has ${join(parts)} than ${a}, at matched loudness.`;
  });
}

/** A dB range over the curves in 6 dB steps, at least 24 dB tall. */
export function levelRange(list) {
  const vals = list.flatMap((s) => s.db).filter(Number.isFinite);
  if (!vals.length) return { lo: -12, hi: 12, step: 6 };
  let lo = Math.floor((Math.min(...vals) - 2) / 6) * 6;
  let hi = Math.ceil((Math.max(...vals) + 2) / 6) * 6;
  if (hi - lo < 24) { const mid = Math.round((hi + lo) / 12) * 6; lo = mid - 12; hi = mid + 12; }
  return { lo, hi, step: hi - lo > 48 ? 12 : 6 };
}

/** The delta panel's range: symmetric about 0, at least ±3 dB, in 1, 2 or 3 dB steps. */
export function deltaRange(list) {
  const peak = Math.max(0, ...list.flatMap((s) => s.db).filter(Number.isFinite).map(Math.abs));
  const step = peak <= 3 ? 1 : peak <= 6 ? 2 : 3;
  const hi = Math.max(3, Math.ceil(peak / step) * step);
  return { lo: -hi, hi, step };
}

const esc = (s) => String(s ?? '').replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);

/**
 * The chart as SVG markup for a W×H viewBox: the live plot's grid (octaves faint, decades bold, value lines), one path
 * per series in its colour. delta: the range is deltaRange's, its 0 dB line stands out and positive values are signed.
 */
export function chartSVG(list, W, H, { delta = false } = {}) {
  const r = delta ? deltaRange(list) : levelRange(list);
  const yOf = (v) => PAD.t + ((r.hi - Math.max(r.lo, Math.min(r.hi, v))) / (r.hi - r.lo)) * (H - PAD.t - PAD.b);
  const out = [];
  for (const f of [31.5, 63, 125, 250, 500, 1000, 2000, 4000, 8000, 16000]) out.push(`<line class="g-oct" x1="${xOf(f, W).toFixed(1)}" x2="${xOf(f, W).toFixed(1)}" y1="${PAD.t}" y2="${H - PAD.b}"/>`);
  for (const f of [100, 1000, 10000]) out.push(`<line class="g-dec" x1="${xOf(f, W).toFixed(1)}" x2="${xOf(f, W).toFixed(1)}" y1="${PAD.t}" y2="${H - PAD.b}"/>`);
  for (const f of W < 560 ? [20, 100, 1000, 10000, 20000] : [20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 20000]) {
    out.push(`<text class="t-x" x="${xOf(f, W).toFixed(1)}" y="${H - 6}">${fmtHz(f)}</text>`);
  }
  // A short panel (the delta) labels every other value line.
  const every = (H - PAD.t - PAD.b) / ((r.hi - r.lo) / r.step) < 16 ? 2 : 1;
  for (let v = r.lo, n = 0; v <= r.hi; v += r.step, n++) {
    const y = yOf(v).toFixed(1);
    out.push(`<line class="${v === 0 ? 'g-zero' : 'g-val'}" x1="${PAD.l}" x2="${W - PAD.r}" y1="${y}" y2="${y}"/>`);
    if ((r.hi - v) / r.step % every === 0) out.push(`<text class="t-y" x="${PAD.l - 6}" y="${(yOf(v) + 4).toFixed(1)}">${delta && v > 0 ? '+' : ''}${minus(v)}</text>`);
  }
  for (const s of list) {
    const d = s.db.map((v, i) => `${i ? 'L' : 'M'}${xOf(s.hz[i], W).toFixed(1)},${yOf(v).toFixed(1)}`).join('');
    out.push(`<path class="c-cmp" d="${d}" stroke="${esc(s.colour)}" data-series="${esc(s.label)}"/>`);
  }
  return { svg: out.join(''), range: r };
}
