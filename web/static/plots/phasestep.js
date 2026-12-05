// Phase, group delay and step response of one measurement, alone or before/after a correction or an EQ, drawn on a
// canvas. Pure drawing and reading: no DOM queries, no fetching, so any page (the Measurements page now, the Library
// later) can use it with the gateway's /api/measure/{id}/detail answers.
//
// A model is { kind: 'phase' | 'gd' | 'step', before, after?, wrapped?, excess?, colour, labels? }: before is the
// measurement as measured, after (optional) the same through a correction or EQ. With after, before is drawn thin and
// after bold; alone, before is drawn bold.

export const PAD = { l: 52, r: 14, t: 14, b: 26 };
const F_LO = 20, F_HI = 20000;
const GRID_F = [20, 30, 50, 100, 200, 300, 500, 1000, 2000, 5000, 10000, 20000];

export const minus = (s) => String(s).replace(/-/g, '−');
export const fmtHz = (f) => (f >= 1000 ? `${+(f / 1000).toFixed(f >= 10000 ? 1 : 2)} kHz` : `${f >= 100 ? Math.round(f) : +f.toFixed(1)} Hz`);
const fLabel = (f) => (f >= 1000 ? `${f / 1000}k` : String(f));
const clamp = (v, lo, hi) => Math.max(lo, Math.min(hi, v));

/** wrapDeg folds a phase into (−180°, 180°]. */
export function wrapDeg(deg) {
  const w = ((((deg + 180) % 360) + 360) % 360) - 180;
  return w === -180 ? 180 : w;
}

/** niceStep rounds a raw tick spacing up to 1, 2 or 5 times a power of ten. */
export function niceStep(raw) {
  const mag = Math.pow(10, Math.floor(Math.log10(raw)));
  return [1, 2, 5, 10].map((m) => m * mag).find((v) => v >= raw);
}

/** ticks are the multiples of step from lo to hi inclusive. */
export function ticks({ lo, hi, step }) {
  const out = [];
  for (let v = Math.ceil(lo / step - 1e-6) * step; v <= hi + step * 1e-6; v += step) out.push(Math.round(v * 1e6) / 1e6 + 0);
  return out;
}

/**
 * phaseScale is the y axis for phase values (the trusted ones): wrapped, ±180° in 90° steps; unwrapped, a range that
 * always holds 0° (the reference line) in steps of 90° or a multiple of 180° chosen for at most eight intervals.
 */
export function phaseScale(values, wrapped) {
  if (wrapped) return { lo: -180, hi: 180, step: 90 };
  const vs = values.filter(Number.isFinite);
  let lo = Math.min(0, ...vs), hi = Math.max(0, ...vs);
  const pad = Math.max(15, (hi - lo) * 0.06);
  lo -= pad; hi += pad;
  const step = [90, 180, 360, 720, 1440, 2880].find((s) => (hi - lo) / s <= 8) || 5760;
  return { lo: Math.floor(lo / step) * step + 0, hi: Math.ceil(hi / step) * step + 0, step }; // + 0: never −0
}

/** gdScale is the y axis for group delay (ms): the middle 94 % of the trusted values, at least ±1 ms, holding 0. */
export function gdScale(values) {
  const vs = values.filter(Number.isFinite).sort((a, b) => a - b);
  if (!vs.length) return { lo: -1, hi: 1, step: 0.5 };
  let lo = Math.min(-1, vs[Math.floor(vs.length * 0.03)]), hi = Math.max(1, vs[Math.floor(vs.length * 0.97)]);
  const span = hi - lo;
  const step = niceStep(span / 5);
  return { lo: Math.floor((lo - span * 0.05) / step) * step, hi: Math.ceil((hi + span * 0.05) / step) * step, step };
}

/** stepScale holds every normalised step value (they lie within ±1) with a little room. */
export function stepScale(values) {
  const lo = Math.min(0, ...values.filter(Number.isFinite));
  return { lo: lo < -0.05 ? -1.1 : -0.3, hi: 1.1, step: 0.5 };
}

/** peakAbs is the largest magnitude in xs (1 when there is none, so dividing by it is safe). */
export function peakAbs(xs) {
  let m = 0;
  for (const v of xs) if (Number.isFinite(v)) m = Math.max(m, Math.abs(v));
  return m || 1;
}

/** trustedFlags is d.trusted, or derived from trustedFromHz for an answer without it. */
export function trustedFlags(d) {
  if (Array.isArray(d.trusted) && d.trusted.length === d.freqs.length) return d.trusted;
  const from = d.trustedFromHz ?? (d.gateMs ? 1000 / d.gateMs : 0);
  return d.freqs.map((f) => f >= from);
}

/**
 * series is what one answer contributes to a view: xs (Hz or ms), ys, trusted flags, and for the step its ideal.
 * Steps are divided by their own largest value, so before and after compare in shape.
 */
export function series(d, kind, { wrapped = false } = {}) {
  if (kind === 'step') {
    const norm = peakAbs(d.step);
    return {
      xs: d.stepTimes, ys: d.step.map((v) => v / norm), trusted: d.step.map(() => true),
      ideal: Array.isArray(d.stepMinPhase) ? d.stepMinPhase.map((v) => v / norm) : null,
    };
  }
  const ys = kind === 'phase' ? (wrapped ? d.phaseDeg.map(wrapDeg) : d.phaseDeg) : d.groupDelayMs;
  return { xs: d.freqs, ys, trusted: trustedFlags(d) };
}

/** traces lists the drawn series: before thin and after bold, or before alone and bold. */
export function traces(model) {
  const opts = { wrapped: !!model.wrapped };
  const labels = model.labels || {};
  const out = [];
  if (model.before) out.push({ role: model.after ? 'before' : 'only', label: labels.before || 'Measured', ...series(model.before, model.kind, opts), d: model.before });
  if (model.after) out.push({ role: 'after', label: labels.after || 'After', ...series(model.after, model.kind, opts), d: model.after });
  return out;
}

/** scaleFor is the y axis of a model's view, from the trusted values of every trace. */
export function scaleFor(model) {
  const ts = traces(model);
  const vals = ts.flatMap((t) => t.ys.filter((_, i) => t.trusted[i]));
  if (model.kind === 'phase') return phaseScale(vals, !!model.wrapped);
  if (model.kind === 'gd') return gdScale(vals);
  return stepScale([...vals, ...ts.flatMap((t) => t.ideal || [])]);
}

/** segments splits indices into runs of equal trust: [{from, to, trusted}], to inclusive, runs overlapping by one. */
export function segments(trusted) {
  const out = [];
  let start = 0;
  for (let i = 1; i <= trusted.length; i++) {
    if (i === trusted.length || trusted[i] !== trusted[start]) {
      out.push({ from: Math.max(0, start - (start > 0 ? 1 : 0)), to: i - 1, trusted: trusted[start] });
      start = i;
    }
  }
  return out;
}

/** geometry maps values to the canvas for a model's view. */
export function geometry(model, W, H) {
  const sc = scaleFor(model);
  const fy = (v) => PAD.t + (1 - (v - sc.lo) / (sc.hi - sc.lo)) * (H - PAD.t - PAD.b);
  let fx, t0 = 0, t1 = 1;
  if (model.kind === 'step') {
    const all = traces(model).flatMap((t) => t.xs);
    t0 = Math.min(...all); t1 = Math.max(...all);
    fx = (t) => PAD.l + ((t - t0) / (t1 - t0 || 1)) * (W - PAD.l - PAD.r);
  } else {
    fx = (f) => PAD.l + (Math.log(f / F_LO) / Math.log(F_HI / F_LO)) * (W - PAD.l - PAD.r);
  }
  return { sc, fx, fy, t0, t1, W, H };
}

// rgba turns '#RRGGBB' and an alpha into a CSS colour.
function rgba(hex, a) {
  const h = String(hex).trim().replace('#', '');
  if (h.length !== 6) return hex;
  const [r, g, b] = [0, 2, 4].map((i) => parseInt(h.slice(i, i + 2), 16));
  return `rgba(${r},${g},${b},${a})`;
}

/** styleOf is how a trace is stroked. */
export function styleOf(role, colour) {
  if (role === 'before') return { color: rgba(colour, 0.6), width: 1.25, weight: 'thin' };
  return { color: colour, width: role === 'after' ? 2.4 : 1.8, weight: 'bold' };
}

/** legend is the key for a model's traces (and the step's ideal), for the page to render. */
export function legend(model, colour) {
  const out = traces(model).map((t) => ({ label: t.label, ...styleOf(t.role, colour), role: t.role }));
  if (model.kind === 'step') out.push({ label: 'Ideal: minimum-phase version', color: 'ideal', width: 1, dash: true, role: 'ideal' });
  return out;
}

function line(ctx, x1, y1, x2, y2) {
  ctx.beginPath();
  ctx.moveTo(x1, y1);
  ctx.lineTo(x2, y2);
  ctx.stroke();
}

function label(ctx, pal, s, x, y, align = 'center') {
  ctx.fillStyle = pal.text;
  ctx.textAlign = align;
  ctx.fillText(s, x, y);
}

function stroke(ctx, g, xs, ys, idx, style, breakAt) {
  ctx.strokeStyle = style.color;
  ctx.lineWidth = style.width;
  ctx.lineJoin = 'round';
  ctx.setLineDash(style.dash || []);
  ctx.beginPath();
  let first = true;
  for (const i of idx) {
    const brk = first || Math.abs(ys[i] - ys[i - 1]) > breakAt;
    const y = clamp(g.fy(ys[i]), PAD.t, g.H - PAD.b);
    ctx[brk ? 'moveTo' : 'lineTo'](g.fx(xs[i]), y);
    first = false;
  }
  ctx.stroke();
  ctx.setLineDash([]);
}

const range = (a, b) => Array.from({ length: b - a + 1 }, (_, k) => a + k);

/**
 * draw renders a model on a 2D context of W×H CSS pixels with pal {bg, grid, text, ref?, accent?} (ref: the 0 line and
 * the ideal, the design's grey; accent: the first reflection), the traces in colour (the side's: L amber, R blue). It
 * returns what it drew, for tests and readouts: {traces, ticks, faded, ideal, reflectionMs, trustedFromHz}.
 */
export function draw(ctx, W, H, pal, model, colour, hoverIndex = null) {
  const g = geometry(model, W, H);
  const ts = traces(model);
  const tk = ticks(g.sc);
  ctx.lineWidth = 1;
  ctx.strokeStyle = pal.grid;
  ctx.font = '500 11px Inter, system-ui, sans-serif';
  const drawn = { traces: ts.length, ticks: tk, faded: false, ideal: false, reflectionMs: null, trustedFromHz: null };
  const unit = model.kind === 'phase' ? '°' : model.kind === 'gd' ? ' ms' : '';
  // x grid
  if (model.kind === 'step') {
    const span = g.t1 - g.t0;
    const st = [0.25, 0.5, 1, 2, 5, 10, 20, 50, 100].find((v) => span / v <= 8) || 100;
    for (let t = Math.ceil(g.t0 / st) * st; t <= g.t1 + 1e-9; t += st) {
      line(ctx, g.fx(t), PAD.t, g.fx(t), H - PAD.b);
      label(ctx, pal, `${+t.toFixed(2)} ms`, g.fx(t), H - 8);
    }
  } else {
    let lastX = -Infinity;
    for (const f of GRID_F) {
      const x = g.fx(f);
      line(ctx, x, PAD.t, x, H - PAD.b);
      const w = ctx.measureText(fLabel(f)).width;
      if (x - w / 2 >= lastX + 6) { label(ctx, pal, fLabel(f), x, H - 8); lastX = x + w / 2; }
    }
  }
  // y grid, and the 0 reference line drawn stronger
  for (const v of tk) {
    line(ctx, PAD.l, g.fy(v), W - PAD.r, g.fy(v));
    label(ctx, pal, `${minus(+v.toFixed(2))}${unit}`, PAD.l - 6, g.fy(v) + 4, 'right');
  }
  if (g.sc.lo <= 0 && g.sc.hi >= 0) {
    ctx.strokeStyle = pal.ref || pal.text;
    ctx.lineWidth = 1.25;
    line(ctx, PAD.l, g.fy(0), W - PAD.r, g.fy(0));
  }
  // what the window cannot resolve: shaded, with a label
  if (model.kind !== 'step') {
    const from = Math.max(...ts.map((t) => t.d.trustedFromHz ?? (t.d.gateMs ? 1000 / t.d.gateMs : 0)));
    drawn.trustedFromHz = from;
    if (from > F_LO) {
      const x = g.fx(Math.min(from, F_HI));
      ctx.fillStyle = 'rgba(0,0,0,0.22)';
      ctx.fillRect(PAD.l, PAD.t, x - PAD.l, H - PAD.t - PAD.b);
      if (from < 12000) label(ctx, pal, `window too short below ${fmtHz(from)}`, x + 6, PAD.t + 12, 'left');
    }
  }
  // step: the first reflection, and the room after it
  if (model.kind === 'step') {
    const main = ts[ts.length - 1];
    const r = main && main.d.reflectionMs;
    if (Number.isFinite(r) && r > g.t0 && r < g.t1) {
      drawn.reflectionMs = r;
      const x = g.fx(r);
      ctx.fillStyle = 'rgba(0,0,0,0.18)';
      ctx.fillRect(x, PAD.t, W - PAD.r - x, H - PAD.t - PAD.b);
      ctx.strokeStyle = pal.accent || pal.text;
      ctx.lineWidth = 1;
      ctx.setLineDash([4, 4]);
      line(ctx, x, PAD.t, x, H - PAD.b);
      ctx.setLineDash([]);
      label(ctx, pal, 'first reflection: room from here', x - 6, PAD.t + 12, 'right');
    }
    if (main && main.ideal) {
      drawn.ideal = true;
      stroke(ctx, g, main.xs, main.ideal, range(0, main.xs.length - 1), { color: pal.ref || rgba(pal.text, 0.45), width: 1.25, dash: [5, 4] }, Infinity);
    }
  }
  // the traces: untrusted runs faded and dashed
  const breakAt = model.kind === 'phase' && model.wrapped ? 180 : Infinity;
  for (const t of ts) {
    const st = styleOf(t.role, colour);
    for (const seg of segments(t.trusted)) {
      const style = seg.trusted ? st : { color: rgba(colour, t.role === 'before' ? 0.25 : 0.35), width: Math.max(1, st.width - 0.5), dash: [3, 4] };
      if (!seg.trusted) drawn.faded = true;
      stroke(ctx, g, t.xs, t.ys, range(seg.from, seg.to), style, breakAt);
    }
  }
  if (hoverIndex != null && ts.length) {
    const t = ts[ts.length - 1];
    if (hoverIndex < t.xs.length) {
      ctx.fillStyle = '#FFFFFF';
      ctx.beginPath();
      ctx.arc(g.fx(t.xs[hoverIndex]), clamp(g.fy(t.ys[hoverIndex]), PAD.t, H - PAD.b), 3, 0, 2 * Math.PI);
      ctx.fill();
    }
  }
  return drawn;
}

/** readout is the hover text at canvas x mx: {i, text}, or null away from the data. */
export function readout(model, W, H, mx) {
  const g = geometry(model, W, H);
  const ts = traces(model);
  if (!ts.length) return null;
  const main = ts[ts.length - 1];
  let best = 0;
  for (let i = 1; i < main.xs.length; i++) if (Math.abs(g.fx(main.xs[i]) - mx) < Math.abs(g.fx(main.xs[best]) - mx)) best = i;
  if (Math.abs(g.fx(main.xs[best]) - mx) > 30) return null;
  const at = model.kind === 'step' ? `${+main.xs[best].toFixed(2)} ms` : fmtHz(main.xs[best]);
  const fmt = (v) => (model.kind === 'step' ? `${minus(v.toFixed(3))} of peak` : `${minus(v.toFixed(model.kind === 'gd' ? 2 : 0))}${model.kind === 'phase' ? '°' : ' ms'}`);
  const vals = ts.map((t) => {
    // the same x in the other trace (same grid for frequency; nearest time for the step)
    let j = best;
    if (t !== main) {
      j = 0;
      for (let k = 1; k < t.xs.length; k++) if (Math.abs(t.xs[k] - main.xs[best]) < Math.abs(t.xs[j] - main.xs[best])) j = k;
    }
    const v = fmt(t.ys[j]);
    return ts.length > 1 ? `${t.label.toLowerCase()} ${v}` : v;
  });
  const untrusted = main.trusted[best] ? '' : ' (window too short here)';
  return { i: best, text: `${at} · ${vals.join(' · ')}${untrusted}` };
}

/** detailQuery is the query for /api/measure/{id}/detail. */
export function detailQuery({ gate, points = 200, excess = false, eq = '', profile = '', bypass = false } = {}) {
  const q = [`gate=${gate}`, `points=${points}`];
  if (excess) q.push('phase=excess');
  if (eq) q.push(`eq=${encodeURIComponent(eq)}`);
  if (profile) q.push(`profile=${encodeURIComponent(profile)}`);
  if (profile && bypass) q.push('bypass=1');
  return q.join('&');
}

/**
 * suggestedProfiles orders a unit's profiles for the "with correction" picker: the active one, then the listener's
 * favourites, then the rest, each group in the unit's order. Each is {name, note}.
 */
export function suggestedProfiles(profiles, active, favourites = []) {
  const names = (profiles || []).map((p) => (typeof p === 'string' ? p : p.name));
  const out = [];
  if (active && names.includes(active)) out.push({ name: active, note: 'active' });
  for (const n of names) if (n !== active && favourites.includes(n)) out.push({ name: n, note: '' });
  for (const n of names) if (!out.some((o) => o.name === n)) out.push({ name: n, note: '' });
  return out;
}

/**
 * howToRead is the plain-language key for a view, as paragraphs. ctx may carry {flipped, trustedFromHz, corrected}.
 */
export function howToRead(kind, ctx = {}) {
  const trust = ctx.trustedFromHz > 25 ? ` Below ${fmtHz(ctx.trustedFromHz)} the line is faded and dashed: the time window that keeps the room's first reflection out is too short to resolve those frequencies, so ignore that part.` : '';
  const flip = ctx.flipped ? ' This measurement came out with inverted polarity (the whole speaker’s output upside down, often just the wiring or the unit’s output); it is drawn flipped so its shape reads the usual way up.' : '';
  if (kind === 'phase') {
    return [
      'Phase says how far each frequency lags or leads, once the time the sound takes to reach the microphone has been taken out (time zero is fitted so the phase is as straight as it can be). A flat line near 0° means every frequency arrives together, so the waveform keeps its shape, not just its tonal balance.' + trust,
      'A passive three-way turns its phase by roughly 360° from the bass to the treble: each crossover filter rotates the phase as one driver hands over to the next, and the woofer’s sound arrives a fraction of a millisecond after the tweeter’s. That is how passive speakers are, not a fault.' + flip,
      '“Excess phase” takes away the part the frequency response alone explains (the minimum phase). What is left is what the crossovers add, which is the part a time-domain correction can remove.',
      'DEQX measures this and builds an FIR filter that undoes the crossover rotation and lines the drivers up in time, so the corrected phase runs close to flat across the band. Pick a profile under “With correction” to see it next to the measurement.',
    ];
  }
  if (kind === 'gd') {
    return [
      'Group delay is how late each frequency arrives after time zero, in milliseconds: the slope of the phase. Flat at 0 means everything arrives together.' + trust,
      'Humps near the crossovers are the drivers handing over; the delay rising towards the bass is normal for any speaker. A correction that aligns the drivers flattens the humps.',
    ];
  }
  return [
    'The step response is the speaker’s answer to a signal that switches on and stays on. An ideal speaker rises at once and then eases back down only as fast as its bass roll-off makes it. The faint dashed line is that ideal for this speaker’s own frequency response: its minimum-phase version.',
    'In a passive three-way the tweeter answers first (the sharp spike at 0 ms), then the midrange and the woofer arrive a little later and make the main hump; the dips between are the drivers not lining up in time. After a DEQX correction the drivers are aligned and the step comes close to the ideal: one clean rise.' + flip,
    'After the marked first reflection the trace includes the room, not just the speaker.',
  ];
}
