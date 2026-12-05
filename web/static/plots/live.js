// The live transfer function's plot and its readings (live.html), pure so node tests it: the log-frequency scale,
// runs of trusted and untrusted points (coherence), level alignment for overlays, the state timeline and the status
// line. The page draws what plotSVG returns into its <svg>.

export const LO_HZ = 20;
export const HI_HZ = 20000;
export const PAD = { l: 44, r: 12, t: 12, b: 24 };
/** Below this trust (coherence, 0–1) a reading is drawn faint and dashed: noise, reverberation or silence. */
export const TRUST = 0.5;
/** Colours for states laid over each other, in order; the sides keep their own (left amber, right blue). */
export const STATE_COLOURS = ['#ECEEF1', '#46D39A', '#C8A2FF', '#FF8FB1', '#7FD6E8', '#D9E36B'];

export const minus = (s) => String(s).replace(/-/g, '−');
export const fmtHz = (f) => (f >= 1000 ? `${+(f / 1000).toFixed(f >= 10000 ? 0 : 1)}k` : `${Math.round(f)}`);

/** One side of the gateway's curves ({hz, sides: [{name, db, deg, coh}]}) as a flat curve, by name or index. */
export function side(curves, which = 0) {
  if (!curves || !curves.sides) return null;
  const s = typeof which === 'number' ? curves.sides[which] : curves.sides.find((x) => x.name === which);
  return s ? { hz: curves.hz, name: s.name, db: s.db, deg: s.deg, coh: s.coh } : null;
}

export const xOf = (hz, W) => PAD.l + ((Math.log10(hz) - Math.log10(LO_HZ)) / (Math.log10(HI_HZ) - Math.log10(LO_HZ))) * (W - PAD.l - PAD.r);
export const hzAt = (x, W) => 10 ** (Math.log10(LO_HZ) + ((x - PAD.l) / (W - PAD.l - PAD.r)) * (Math.log10(HI_HZ) - Math.log10(LO_HZ)));

/** The median level of a curve between lo and hi Hz (trusted points only when there are any), or 0. */
export function bandLevel(c, lo = 300, hi = 600) {
  const pick = (needTrust) => c.hz.map((f, i) => (f >= lo && f <= hi && (!needTrust || c.coh[i] >= TRUST) ? c.db[i] : null)).filter((v) => v !== null && v > -119);
  let v = pick(true);
  if (!v.length) v = pick(false);
  if (!v.length) return 0;
  v.sort((a, b) => a - b);
  return v[Math.floor(v.length / 2)];
}

/** The curve moved so its 300–600 Hz median is 0 dB: overlays then compare shape, not the Master each state had. */
export function aligned(c) {
  const off = bandLevel(c);
  return { ...c, db: c.db.map((d) => d - off), offset: off };
}

/**
 * Contiguous runs of trusted and untrusted points, [{trusted, idx: [i…]}], each run sharing its first point with the
 * previous one's last so the line has no gaps. Points the gateway had no signal for (−120 dB) end a run.
 */
export function runs(c, key = 'coh') {
  const out = [];
  let cur = null;
  c.hz.forEach((_, i) => {
    if (c.db[i] <= -119) { cur = null; return; }
    const t = c[key][i] >= TRUST;
    if (!cur || cur.trusted !== t) {
      const prev = cur;
      cur = { trusted: t, idx: prev ? [prev.idx[prev.idx.length - 1]] : [] };
      out.push(cur);
    }
    cur.idx.push(i);
  });
  return out.filter((r) => r.idx.length > 1);
}

/** A dB range covering the curves' trusted points, in 6 dB steps, at least 30 dB tall. */
export function dbRange(curves) {
  const vals = curves.flatMap((c) => c.db.filter((d, i) => d > -119 && c.coh[i] >= TRUST));
  if (!vals.length) return { lo: -30, hi: 6, step: 6 };
  let lo = Math.floor((Math.min(...vals) - 3) / 6) * 6;
  let hi = Math.ceil((Math.max(...vals) + 3) / 6) * 6;
  if (hi - lo < 30) { const mid = (hi + lo) / 2; lo = Math.floor((mid - 15) / 6) * 6; hi = lo + 36; }
  return { lo, hi, step: hi - lo > 60 ? 12 : 6 };
}

/** The phase range: ±180° steps of 90. */
export const degRange = () => ({ lo: -180, hi: 180, step: 90 });

/**
 * The timeline under the plot: one segment per state (from its change to the next, or to now), and the volume
 * marks. Times are seconds of recording.
 */
export function timeline(events = [], now = 0) {
  const changes = events.filter((e) => e.kind === 'state');
  const segs = changes.map((e, i) => ({ key: e.key || '', label: e.label || '', from: e.at, to: i + 1 < changes.length ? changes[i + 1].at : Math.max(now, e.at) }));
  return { segs, marks: events.filter((e) => e.kind === 'volume').map((e) => ({ at: e.at, label: e.label })), end: Math.max(now, ...segs.map((s) => s.to), 1) };
}

/** What the session is doing, in a line. */
export function statusText(s) {
  if (!s) return 'Pick a track and start: the room is measured while it plays.';
  if (s.error) return s.running ? s.error : `Ended: ${s.error}`;
  const st = s.status || {};
  if (!s.running) return `Ended. ${s.stored && s.stored.length ? `${s.stored.length === 1 ? 'One state was' : `${s.stored.length} measurements were`} stored.` : 'No state had enough music to store (10 s).'}`;
  if (!st.locked) return s.stage && s.stage !== 'measuring' ? `${s.stage[0].toUpperCase()}${s.stage.slice(1)}…` : 'Listening for the music in the recording…';
  const drift = `${st.driftPpm >= 0 ? '+' : '−'}${Math.abs(st.driftPpm).toFixed(1)} ppm`;
  return `Locked, ${Math.round(st.position)} s into ${s.title}. Clock drift ${drift}.`;
}

const esc = (s) => String(s ?? '').replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);

/**
 * The plot as SVG markup for a W×H viewBox. model: {curves: [{hz, db, deg, coh, colour, role: 'live'|'state', name}],
 * phase: bool}. The live curve is drawn bold, states thin; untrusted runs faint and dashed.
 */
export function plotSVG(model, W, H) {
  const phase = !!model.phase;
  const curves = model.curves.filter(Boolean);
  const r = phase ? degRange() : dbRange(curves);
  const val = (c) => (phase ? c.deg : c.db);
  const yOf = (v) => PAD.t + ((r.hi - Math.max(r.lo, Math.min(r.hi, v))) / (r.hi - r.lo)) * (H - PAD.t - PAD.b);
  const out = [];
  // Grid: decades bold, octaves faint, value lines every step.
  for (const f of [31.5, 63, 125, 250, 500, 1000, 2000, 4000, 8000, 16000]) {
    out.push(`<line class="g-oct" x1="${xOf(f, W).toFixed(1)}" x2="${xOf(f, W).toFixed(1)}" y1="${PAD.t}" y2="${H - PAD.b}"/>`);
  }
  for (const f of [100, 1000, 10000]) {
    out.push(`<line class="g-dec" x1="${xOf(f, W).toFixed(1)}" x2="${xOf(f, W).toFixed(1)}" y1="${PAD.t}" y2="${H - PAD.b}"/>`);
  }
  // A narrow plot (a phone) labels the decades only.
  for (const f of W < 560 ? [20, 100, 1000, 10000, 20000] : [20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 20000]) {
    out.push(`<text class="t-x" x="${xOf(f, W).toFixed(1)}" y="${H - 6}">${fmtHz(f)}</text>`);
  }
  for (let v = r.lo; v <= r.hi; v += r.step) {
    out.push(`<line class="${v === 0 ? 'g-zero' : 'g-val'}" x1="${PAD.l}" x2="${W - PAD.r}" y1="${yOf(v).toFixed(1)}" y2="${yOf(v).toFixed(1)}"/>`);
    out.push(`<text class="t-y" x="${PAD.l - 6}" y="${(yOf(v) + 4).toFixed(1)}">${minus(v)}${phase ? '°' : ''}</text>`);
  }
  // The target and its tolerance band (the scored range, ±tol) under the curves; the level view only.
  const t = model.target;
  if (t && !phase) {
    const pts = (off, lo, hi) => t.hz.map((f, i) => [f, t.db[i] + off]).filter(([f]) => f >= lo && f <= hi);
    const line = (p) => p.map(([f, v], k) => `${k ? 'L' : 'M'}${xOf(f, W).toFixed(1)},${yOf(v).toFixed(1)}`).join('');
    const up = pts(t.tol, t.lo, t.hi), down = pts(-t.tol, t.lo, t.hi).reverse();
    if (up.length > 1) out.push(`<path class="tgt-band" d="${line(up)}${line(down).replace(/^M/, 'L')}Z"/>`);
    out.push(`<path class="tgt" d="${line(pts(0, LO_HZ, HI_HZ))}"/>`);
  }
  // States first, the live curve on top.
  const order =[...curves.filter((c) => c.role !== 'live'), ...curves.filter((c) => c.role === 'live')];
  for (const c of order) {
    for (const run of runs(c)) {
      const d = run.idx.map((i, k) => `${k ? 'L' : 'M'}${xOf(c.hz[i], W).toFixed(1)},${yOf(val(c)[i]).toFixed(1)}`).join('');
      const cls = `${c.role === 'live' ? 'c-live' : 'c-state'}${run.trusted ? '' : ' faint'}`;
      out.push(`<path class="${cls}" d="${d}" stroke="${esc(c.colour)}" data-name="${esc(c.name || '')}"/>`);
    }
  }
  return { svg: out.join(''), range: r };
}

/**
 * The state the verdict panel is about (its key, or '' when no state has a verdict yet): the one picked while it
 * still has one, else the one playing while the session runs, else the one with the most music.
 */
export function focusState(session, picked) {
  const states = ((session && session.states) || []).filter((s) => s.verdict);
  if (!states.length) return '';
  if (picked && states.some((s) => s.key === picked)) return picked;
  const now = session.running && states.find((s) => s.current);
  if (now) return now.key;
  return states.reduce((a, b) => (b.seconds > a.seconds ? b : a)).key;
}

/**
 * The target to draw under curve name from a state's verdict ({hz, db, lo, hi, tol}: the scored range and its
 * tolerance), or null: per side (L, R) there is none, the music's bass not separating. With the curves lined up at
 * the reference band the target sits at 0 dB there; else at the curve's level (the check's levelDb). hz is the
 * session's grid (any of its curves' hz), which the target is read on.
 */
export function targetOverlay(verdict, name, lined, hz) {
  if (!verdict || !verdict.target || !hz || hz.length !== verdict.target.db.length || name === 'L' || name === 'R') return null;
  const chk = verdict.checks && verdict.checks[name];
  const tol = (chk && chk.tolerances) || [{ lowHz: 25, highHz: 500, db: 3 }];
  const off = lined || !chk || chk.levelDb == null ? 0 : chk.levelDb;
  return { hz, db: verdict.target.db.map((v) => v + off), lo: tol[0].lowHz, hi: tol[tol.length - 1].highHz, tol: tol[0].db };
}

/** The reading under the pointer at x: frequency and, per curve, value and trust. */
export function readout(model, W, x) {
  if (x < PAD.l || x > W - PAD.r) return null;
  const hz = hzAt(x, W);
  const rows = model.curves.filter(Boolean).map((c) => {
    let best = 0;
    c.hz.forEach((f, i) => { if (Math.abs(Math.log(f / hz)) < Math.abs(Math.log(c.hz[best] / hz))) best = i; });
    const v = model.phase ? c.deg[best] : c.db[best];
    return { name: c.name, colour: c.colour, text: c.db[best] <= -119 ? 'no signal' : `${minus(v.toFixed(1))}${model.phase ? '°' : ' dB'}`, trusted: c.coh[best] >= TRUST };
  });
  return { hz, rows };
}
