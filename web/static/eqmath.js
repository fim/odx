// EQ maths shared by the EQ designer and its tests: the unit's peaking band as the gateway simulates it
// (internal/analysis.Peaking, the RBJ cookbook biquad), roomeq's target, unit.ValidateBands, and the Equalizer APO
// export that internal/rew reads back. web/test/eqmath.test.mjs checks it against numbers computed by the Go code.
// A band here is {Fc, dB, Q, channel: '' | 'L' | 'R', on}.

/** RBJ peaking biquad coefficients, normalised to a0 = 1 (internal/analysis.Peaking). */
export function peakingCoeffs(fs, fc, gainDb, q) {
  const a = 10 ** (gainDb / 40);
  const w0 = (2 * Math.PI * fc) / fs;
  const alpha = Math.sin(w0) / (2 * q);
  const a0 = 1 + alpha / a;
  const c = -2 * Math.cos(w0) / a0;
  return { b0: (1 + alpha * a) / a0, b1: c, b2: (1 - alpha * a) / a0, a1: c, a2: (1 - alpha / a) / a0 };
}

/** The gain in dB at f Hz of a peaking band at sample rate fs (Biquad.MagnitudeDB). */
export function peakingDB(fs, fc, gainDb, q, f) {
  const k = peakingCoeffs(fs, fc, gainDb, q);
  const w = (2 * Math.PI * f) / fs;
  const c1 = Math.cos(w), s1 = -Math.sin(w), c2 = Math.cos(2 * w), s2 = -Math.sin(2 * w); // z^-1, z^-2
  const num = Math.hypot(k.b0 + k.b1 * c1 + k.b2 * c2, k.b1 * s1 + k.b2 * s2);
  const den = Math.hypot(1 + k.a1 * c1 + k.a2 * c2, k.a1 * s1 + k.a2 * s2);
  return 20 * Math.log10(num / den);
}

/** The enabled bands acting on side 'L' or 'R': that side's and those for both channels (analysis.BandsFor). */
export const bandsFor = (bands, side) => bands.filter((b) => b.on !== false && (!b.channel || b.channel === side));

/** True when the band can be simulated at fs: like analysis.ApplyEQ, a band at or above half the rate is skipped. */
export const simulable = (b, fs) => b.Fc < fs / 2;

/** The side's total EQ in dB at each frequency. */
export function eqCurve(bands, side, fs, freqs) {
  const own = bandsFor(bands, side).filter((b) => simulable(b, fs));
  return freqs.map((f) => own.reduce((s, b) => s + peakingDB(fs, b.Fc, b.dB, b.Q, f), 0));
}

/** n frequencies spaced evenly in log frequency from lo to hi, both included. */
export const logGrid = (lo, hi, n) => Array.from({ length: n }, (_, i) => lo * (hi / lo) ** (i / (n - 1)));

/**
 * The side's largest boost over 20 Hz–20 kHz, {db, hz}: db is 0 (hz null) when the EQ only cuts. The grid is 1/48
 * octave plus every band's centre, so a narrow boost is not missed.
 */
export function maxBoost(bands, side, fs) {
  const own = bandsFor(bands, side).filter((b) => simulable(b, fs));
  const freqs = [...logGrid(20, 20000, 481), ...own.map((b) => b.Fc).filter((f) => f >= 20 && f <= 20000)];
  const g = eqCurve(bands, side, fs, freqs);
  let best = { db: 0, hz: null };
  g.forEach((v, i) => { if (v > best.db) best = { db: v, hz: freqs[i] }; });
  return best;
}

// A curve [{hz, db}] read at hz: linear in log frequency between its points, held flat past its ends.
function curveAt(c, hz) {
  if (hz <= c[0].hz) return c[0].db;
  if (hz >= c[c.length - 1].hz) return c[c.length - 1].db;
  let lo = 0, hi = c.length - 1;
  while (hi - lo > 1) { const mid = (lo + hi) >> 1; if (c[mid].hz < hz) lo = mid; else hi = mid; }
  const t = Math.log(hz / c[lo].hz) / Math.log(c[hi].hz / c[lo].hz);
  return c[lo].db * (1 - t) + c[hi].db * t;
}

// The curve's mean over the reference band in log frequency (exact: the curve is straight between its points), worked
// out once per curve and band.
const curveMeans = new WeakMap();
function curveMean(c, lo, hi) {
  const key = `${lo}:${hi}`;
  const memo = curveMeans.get(c);
  if (memo && memo.key === key) return memo.mean;
  const knots = [lo, ...c.map((pt) => pt.hz).filter((f) => f > lo && f < hi), hi];
  let area = 0;
  for (let k = 1; k < knots.length; k++) area += ((curveAt(c, knots[k - 1]) + curveAt(c, knots[k])) / 2) * Math.log2(knots[k] / knots[k - 1]);
  const mean = area / Math.log2(hi / lo);
  curveMeans.set(c, { key, mean });
  return mean;
}

/**
 * roomeq.Target: the response aimed for at hz in dB re the reference level. Without p.curve: room gain up to the
 * knee, a straight line in log frequency to 0 dB at highHz, flat above. With p.curve ([{hz, db}], ascending): the
 * curve, held flat past its ends, less its mean over the reference band; room gain and knee do not apply. Either
 * way plus the tilt about the middle of the reference band.
 */
export function target(p, hz) {
  let t;
  if (p.curve && p.curve.length) t = curveAt(p.curve, hz) - curveMean(p.curve, p.refLowHz, p.refHighHz);
  else if (hz <= p.kneeHz) t = p.roomGainDb;
  else if (hz >= p.highHz) t = 0;
  else t = p.roomGainDb * (1 - Math.log2(hz / p.kneeHz) / Math.log2(p.highHz / p.kneeHz));
  if (p.tiltDbPerOct) t += p.tiltDbPerOct * Math.log2(hz / Math.sqrt(p.refLowHz * p.refHighHz));
  return t;
}

/** roomeq.Defaults' target settings. */
export const TARGET_DEFAULTS = Object.freeze({ roomGainDb: 4, kneeHz: 60, highHz: 300, refLowHz: 300, refHighHz: 600, tiltDbPerOct: 0 });

const num = (x, d) => String(Number(x.toFixed(d)));

/**
 * unit.ValidateBands, band by band: the first limit each band breaks, as {index, field, message}. limits is
 * GET /api/peq/limits. A NaN fails like any value outside the range (the gateway refuses it the same way).
 */
export function validateBands(bands, limits) {
  const out = [];
  bands.forEach((b, i) => {
    const n = `Band ${i + 1}`;
    const inside = (v, lo, hi) => v >= lo && v <= hi;
    if (!inside(b.Fc, limits.fcMinHz, limits.fcMaxHz)) {
      out.push({ index: i, field: 'Fc', message: Number.isFinite(b.Fc) ? `${n}: ${num(b.Fc, 2)} Hz is outside ${limits.fcMinHz}–${limits.fcMaxHz} Hz` : `${n}: the frequency is not a number` });
    } else if (!inside(b.dB, limits.gainMinDb, limits.gainMaxDb)) {
      out.push({ index: i, field: 'dB', message: Number.isFinite(b.dB) ? `${n}: ${num(b.dB, 2)} dB is outside ${limits.gainMinDb}–${limits.gainMaxDb} dB` : `${n}: the gain is not a number` });
    } else if (!inside(b.Q, limits.qMin, limits.qMax)) {
      out.push({ index: i, field: 'Q', message: Number.isFinite(b.Q) ? `${n}: Q ${num(b.Q, 3)} is outside ${limits.qMin}–${limits.qMax}` : `${n}: Q is not a number` });
    } else if (!limits.channels.includes(b.channel || '')) {
      out.push({ index: i, field: 'channel', message: `${n}: channel "${b.channel}" must be L, R or both` });
    }
  });
  return out;
}

/** The gain as written in filter text: one decimal, two when the value needs them. */
function gainText(db) {
  const v = Number(db.toFixed(2));
  return Number(v.toFixed(1)) === v ? v.toFixed(1) : v.toFixed(2);
}

/**
 * The bands as Equalizer APO / AutoEQ parametric text, which REW and internal/rew (the main page's import) read:
 * "Filter N: ON PK Fc … Hz Gain … dB Q …", disabled bands as OFF, "Channel:" lines where the scope changes, and a
 * "Preamp:" line for the largest boost on either side, rounded up to 0.1 dB, when there is one.
 */
export function exportText(bands, { title = '', fs = 48000 } = {}) {
  const lines = [`# odx EQ designer${title ? `: ${title}` : ''}`, '# Equalizer APO / AutoEQ parametric format; REW and the odx main page (Import from REW) read it back.'];
  const boost = Math.max(maxBoost(bands, 'L', fs).db, maxBoost(bands, 'R', fs).db);
  if (boost > 0) {
    lines.push('# Preamp is headroom for the boosts: the DEQX has no preamp, so lower Master by as much instead.');
    lines.push(`Preamp: -${(Math.ceil(boost * 10 - 1e-9) / 10).toFixed(1)} dB`);
  }
  let scope = '';
  bands.forEach((b, i) => {
    const ch = b.channel || '';
    if (ch !== scope) {
      lines.push(`Channel: ${ch || 'all'}`);
      scope = ch;
    }
    lines.push(`Filter ${i + 1}: ${b.on === false ? 'OFF' : 'ON'} PK Fc ${num(b.Fc, 2)} Hz Gain ${gainText(b.dB)} dB Q ${b.Q.toFixed(3)}`);
  });
  return lines.join('\n') + '\n';
}
