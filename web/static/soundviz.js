// Listen's two Sound graphs: what the speaker correction and the room EQ do, shown on the measurements they act on.
// Speaker correction: the newest uncorrected 1 m sweep of each side, as measured and through the profile playing
// (GET /api/measure/{id}/detail?profile=). Room EQ: the newest seat sweep of each side taken with the EQ off, as
// measured and through the unit's EQ (?eq=unit). Nothing here writes to the unit.
import { pick } from './measlib.js';

const SVG = 'http://www.w3.org/2000/svg';
const W = 600, H = 180, PAD = { l: 34, r: 8, t: 8, b: 22 };
const LO = 20, HI = 20000, DB = 15; // ±DB about the reference level
const TICKS_X = [[20, '20'], [100, '100'], [1000, '1k'], [10000, '10k']];

const enc = encodeURIComponent;
const x = (f) => PAD.l + ((Math.log10(f) - Math.log10(LO)) / (Math.log10(HI) - Math.log10(LO))) * (W - PAD.l - PAD.r);
const y = (db) => PAD.t + ((DB - Math.max(-DB, Math.min(DB, db))) / (2 * DB)) * (H - PAD.t - PAD.b);

/** The sweeps each graph is drawn from: {L, R} for the speaker and the seat, either side null when none. */
export function sweepsFor(list) {
  const newest = (subject, side, prefer) => {
    const all = pick(list, { subject, side });
    return all.find(prefer) || all[0] || null;
  };
  // A speaker measured through the setup mode's flat filter is the uncorrected one; a seat sweep with the EQ off is
  // the room as it is.
  const flat = (m) => (m.context || {}).chain === 'flat';
  const eqOff = (m) => (m.context || {}).eqSet === 'off';
  return {
    speaker: { L: newest('speaker', 'L', flat), R: newest('speaker', 'R', flat) },
    seat: { L: newest('seat', 'L', eqOff), R: newest('seat', 'R', eqOff) },
  };
}

/** The mean of db over [lo, hi] Hz: where both curves of a side are put at 0 dB. */
function levelOf(freqs, db, lo, hi) {
  const v = db.filter((_, i) => freqs[i] >= lo && freqs[i] <= hi);
  return v.length ? v.reduce((a, b) => a + b, 0) / v.length : 0;
}

/** Draws the empty frame: grid, 0 dB line and axes. */
export function frame(svg) {
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
  svg.replaceChildren();
  const g = (cls) => { const e = document.createElementNS(SVG, 'g'); e.setAttribute('class', cls); svg.append(e); return e; };
  const line = (p, x1, y1, x2, y2, cls) => {
    const l = document.createElementNS(SVG, 'line');
    for (const [k, v] of Object.entries({ x1, y1, x2, y2 })) l.setAttribute(k, v.toFixed(1));
    if (cls) l.setAttribute('class', cls);
    p.append(l);
  };
  const text = (p, tx, ty, s, anchor) => {
    const t = document.createElementNS(SVG, 'text');
    t.setAttribute('x', tx.toFixed(1)); t.setAttribute('y', ty.toFixed(1)); t.setAttribute('text-anchor', anchor);
    t.textContent = s;
    p.append(t);
  };
  const grid = g('grid');
  for (const f of [50, 200, 500, 2000, 5000]) line(grid, x(f), PAD.t, x(f), H - PAD.b, 'minor');
  const ax = g('ax-x');
  for (const [f, s] of TICKS_X) {
    line(grid, x(f), PAD.t, x(f), H - PAD.b);
    text(ax, x(f), H - 6, s, f === LO ? 'start' : 'middle');
  }
  const ay = g('ax-y');
  for (const d of [-10, 0, 10]) {
    line(grid, PAD.l, y(d), W - PAD.r, y(d), d === 0 ? 'zero' : '');
    text(ay, PAD.l - 6, y(d) + 4, d === 0 ? '0' : `${d > 0 ? '+' : '−'}${Math.abs(d)}`, 'end');
  }
  return g('traces');
}

function path(parent, freqs, db, ref, cls) {
  const p = document.createElementNS(SVG, 'path');
  const pts = freqs.map((f, i) => [f, db[i]]).filter(([f, d]) => f >= LO && f <= HI && Number.isFinite(d));
  p.setAttribute('d', 'M' + pts.map(([f, d]) => `${x(f).toFixed(1)},${y(d - ref).toFixed(1)}`).join(' L'));
  p.setAttribute('class', cls);
  parent.append(p);
}

/**
 * A graph's state, so a snapshot that changes nothing it shows fetches nothing: draw(sweeps, through, version)
 * fetches each side's sweep as measured and with `through` (a query fragment such as "profile=x"; "" for measured
 * only) and draws them; it resolves to the sides drawn.
 */
export function graph(svg, { smooth, refHz, request }) {
  const cache = new Map(); // url -> detail
  let drawn = '';
  const get = async (url, version) => {
    const k = `${url}#${version}`;
    if (!cache.has(k)) cache.set(k, request('GET', url).then((r) => (r && r.data ? r.data : null)));
    return cache.get(k);
  };
  // version names what `through` stands for when its URL does not ("eq=unit" is whatever bands the unit has).
  return async function draw(sweeps, through, version = '') {
    const key = JSON.stringify([sweeps.L?.id, sweeps.R?.id, through, version]);
    if (key === drawn) return null;
    drawn = key;
    const traces = frame(svg);
    const sides = [];
    for (const [side, m] of Object.entries(sweeps)) {
      if (!m) continue;
      const base = `/api/measure/${enc(m.id)}/detail?points=200&smooth=${smooth.toFixed(5)}`;
      const [mea, wit] = await Promise.all([get(base, ''), through ? get(`${base}&${through}`, version) : null]);
      if (key !== drawn) return null; // a newer draw took over
      if (!mea) continue;
      const ref = levelOf(mea.freqs, mea.magDb, refHz[0], refHz[1]);
      path(traces, mea.freqs, mea.magDb, ref, `${side.toLowerCase()} measured`);
      if (wit) path(traces, wit.freqs, wit.magDb, ref, `${side.toLowerCase()} with`);
      sides.push({ side, m, corrected: Boolean(wit) });
    }
    svg.dataset.sides = String(sides.length);
    return sides;
  };
}
