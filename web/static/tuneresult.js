// Tune's result, shared by Auto and Manual: the new room EQ drawn over the seat (without EQ, with the new EQ as
// measured or as predicted, and the target), how far each comes from the target, the bands (editable in Manual, with
// the prediction following every edit), and the decision: compare with the previous EQ in Compare (level-matched),
// keep the new one, or go back. Nothing is kept silently: until a choice is made the page says which EQ plays, and a
// choice still open is remembered (DECISION_KEY) so Tune asks again after Compare.

import { request } from './ds.js';
import { minus, plural, sameBands } from './format.js';
import { eqCurve, validateBands } from './eqmath.js';
import { svgEl } from './tunerun.js';
import { errorWith, stamp, targetError, TARGET_TOP_HZ } from './tuneflow.js';

export const DECISION_KEY = 'odx.tune.decision';

export function readDecision() {
  try { return JSON.parse(localStorage.getItem(DECISION_KEY) || 'null'); } catch { return null; }
}
export function writeDecision(d) {
  try { if (d) localStorage.setItem(DECISION_KEY, JSON.stringify(d)); else localStorage.removeItem(DECISION_KEY); } catch { /* no storage: the page still says it */ }
}

async function api(method, path, body) {
  const r = await request(method, path, body);
  if (r.error) throw new Error(r.error);
  return r.data;
}

const enc = encodeURIComponent;
const wire = (b) => ({ Fc: b.Fc, dB: b.dB, Q: b.Q, ...(b.channel ? { channel: b.channel } : {}) });
const db1 = (v) => (Number.isFinite(v) ? `${v.toFixed(1)} dB` : '–');

/** Applies an EQ: its set when it has one, else its bands. */
export async function applyEQ({ set, bands }) {
  if (set) await api('POST', `/api/peq/sets/${enc(set)}/apply`, {});
  else await api('PUT', '/api/peq', { bands });
}

/** The saved set holding exactly these bands, or ''. */
export async function setFor(bands) {
  const r = await request('GET', '/api/peq/sets');
  const s = ((r.data && r.data.sets) || []).find((x) => sameBands(x.bands, bands));
  return s ? s.name : '';
}

// ---- the graph -------------------------------------------------------------------------------------------------

const W = 720, H = 300, PAD = { l: 44, r: 10, t: 10, b: 24 };

/**
 * Draws curves ([{pts: [{hz, db}], cls}]) on a log-frequency grid from fLo to fHi, the dB range fitted to them; mark
 * is a frequency drawn as a dashed line (the top of a design's range), label the plot's accessible name.
 */
export function drawCurves(svg, curves, { fLo = 20, fHi = 1000, mark, label = '' } = {}) {
  svg.textContent = '';
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
  const fx = (hz) => PAD.l + (Math.log(hz / fLo) / Math.log(fHi / fLo)) * (W - PAD.l - PAD.r);
  const inside = (q) => q.hz >= fLo && q.hz <= fHi && Number.isFinite(q.db);
  const all = curves.flatMap((c) => c.pts.filter(inside).map((q) => q.db));
  if (!all.length) return;
  const hi = Math.ceil((Math.max(...all) + 2) / 5) * 5, lo = Math.floor((Math.min(...all) - 2) / 5) * 5;
  const step = hi - lo > 40 ? 10 : 5;
  const fy = (db) => PAD.t + (1 - (db - lo) / (hi - lo)) * (H - PAD.t - PAD.b);
  const g = svgEl('g', { class: 'grid' });
  for (const f of [20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 20000].filter((f) => f >= fLo && f <= fHi)) {
    g.append(svgEl('line', { x1: fx(f), x2: fx(f), y1: PAD.t, y2: H - PAD.b }));
    g.append(svgEl('text', { x: fx(f), y: H - 7, 'text-anchor': 'middle' }, f >= 1000 ? `${f / 1000}k` : String(f)));
  }
  for (let d = Math.ceil(lo / step) * step; d <= hi; d += step) {
    g.append(svgEl('line', { x1: PAD.l, x2: W - PAD.r, y1: fy(d), y2: fy(d) }));
    g.append(svgEl('text', { x: PAD.l - 6, y: fy(d) + 4, 'text-anchor': 'end' }, minus(String(d))));
  }
  if (mark) g.append(svgEl('line', { class: 'top', x1: fx(mark), x2: fx(mark), y1: PAD.t, y2: H - PAD.b }));
  svg.append(g);
  for (const c of curves) {
    const p = c.pts.filter(inside).map((q) => `${fx(q.hz).toFixed(1)},${fy(q.db).toFixed(1)}`);
    if (p.length > 1) svg.append(svgEl('polyline', { class: c.cls, points: p.join(' ') }));
  }
  svg.setAttribute('aria-label', label);
}

function drawPlot(svg, side, after, afterLabel) {
  const pts = (side.before || []).filter((p) => p.hz >= 20 && p.hz <= 1000);
  const ch = side.channel === 'L' ? 'l' : 'r';
  // The design range's top is marked: above it the EQ does nothing on purpose.
  drawCurves(svg, [{ pts: pts.map((p) => ({ hz: p.hz, db: p.target })), cls: 'target' }, { pts, cls: `before ${ch}` }, { pts: after, cls: `after ${ch}` }],
    { mark: TARGET_TOP_HZ, label: `${side.channel === 'L' ? 'Left' : 'Right'} side: without EQ, ${afterLabel}, and the target` });
}

// ---- the view --------------------------------------------------------------------------------------------------

/**
 * The result screen, on fixed elements of measure.html (#res-…, #eq-plot). show(r) with r: {sides: [{channel,
 * before: [{hz, db, target}], after?}], bands, measured (r.sides' after was measured with the EQ on), editable, prev
 * (the bands that played before), newSet (saved name, or ''), playing ('new' | 'prev'), targetName, targetId (the
 * preset, saved with the set), run (the id of the run that measured this: every save of the new set names it, so the
 * set stays linked to its run), errors: {prev?: {db, measured}}, note, profile (for Compare), seat ({left, right}
 * measurement ids for Compare's level match)}.
 */
export class ResultView {
  constructor($) {
    this.$ = $;
    this.r = null;
    this.side = 'L';
    this.limits = null;
    this.busy = false;
    $('#res-side-L').addEventListener('click', () => this.pickSide('L'));
    $('#res-side-R').addEventListener('click', () => this.pickSide('R'));
    $('#res-play').addEventListener('click', () => this.act(() => this.play()));
    $('#res-keep').addEventListener('click', () => this.act(() => this.keep()));
    $('#res-back').addEventListener('click', () => this.act(() => this.goBack()));
    $('#res-compare').addEventListener('click', () => this.act(() => this.compare()));
  }

  async show(r) {
    this.r = { ...r, bands: r.bands.map((b) => ({ ...wire(b) })), dirty: false, decided: '' };
    this.side = r.sides.some((s) => s.channel === 'L') ? 'L' : 'R';
    if (r.editable && !this.limits) this.limits = (await request('GET', '/api/peq/limits')).data || null;
    this.r.prevSet = await setFor(r.prev || []);
    this.$('#res-title').textContent = r.targetName ? `Room EQ for ${r.targetName.replace(/ \(.*\)$/, '')}` : 'Room EQ';
    this.$('#res-note').textContent = r.note || '';
    this.$('#res-note').hidden = !r.note;
    this.$('#res-msg').hidden = true;
    if (this.r.playing === 'new' && this.r.newSet) this.remember();
    this.renderBands();
    this.render();
  }

  pickSide(s) { this.side = s; this.render(); }

  sideData(ch) { return this.r.sides.find((s) => s.channel === ch); }

  /** The new EQ's curve for a side: measured when it was and nothing changed since, else the prediction. */
  afterOf(side) {
    const measured = this.r.measured && !this.r.dirty && side.after;
    if (measured) return { pts: side.after, measured: true };
    const freqs = side.before.map((p) => p.hz);
    const g = eqCurve(this.r.bands, side.channel, 48000, freqs);
    return { pts: side.before.map((p, i) => ({ hz: p.hz, db: p.db + g[i] })), measured: false };
  }

  render() {
    const $ = this.$, r = this.r;
    for (const s of ['L', 'R']) {
      $(`#res-side-${s}`).setAttribute('aria-pressed', String(s === this.side));
      $(`#res-side-${s}`).hidden = !this.sideData(s);
    }
    const side = this.sideData(this.side);
    if (side) {
      const a = this.afterOf(side);
      drawPlot($('#eq-plot'), side, a.pts, a.measured ? 'with the new EQ as measured' : 'with the new EQ as predicted');
      const ch = this.side === 'L' ? 'l' : 'r';
      $('#eq-legend').innerHTML = `<li><i class="sw before ${ch}"></i>Without EQ</li><li><i class="sw ${ch}"></i>With the new EQ, ${a.measured ? 'measured' : 'predicted'}</li><li><i class="sw target"></i>Target</li>`;
    }
    // How far each comes from the target: the worse side, 25 Hz to the top of the design range.
    const worstOf = (fn) => Math.max(...r.sides.map(fn));
    const off = worstOf((s) => targetError(s, 'before'));
    const measuredAfter = r.measured && !r.dirty;
    const now = measuredAfter ? worstOf((s) => targetError({ before: s.after || [] })) : worstOf((s) => errorWith(s, r.bands));
    const prev = r.errors && r.errors.prev ? r.errors.prev : { db: worstOf((s) => errorWith(s, r.prev || [])), measured: false };
    const tile = (label, v, how) => `<div class="stat"><span class="lbl">${label}</span><b>${db1(v)}</b><small>from the target, ${how}</small></div>`;
    $('#res-errors').innerHTML = tile('Your previous EQ', prev.db, prev.measured ? 'measured' : 'predicted')
      + tile('No EQ', off, 'measured') + tile('The new EQ', now, measuredAfter ? 'measured' : 'predicted');
    $('#res-errors-note').textContent = `RMS distance from the target, 25–${TARGET_TOP_HZ} Hz, on the worse side. Narrow dips and bass below the speaker's reach stay: EQ cannot fill them.`;
    this.renderPlaying();
  }

  renderBands() {
    const $ = this.$, r = this.r;
    const tb = $('#res-bands tbody');
    tb.textContent = '';
    r.bands.forEach((b, i) => {
      const tr = document.createElement('tr');
      const ch = b.channel === 'R' ? 'r' : 'l';
      tr.innerHTML = `<td><span class="side-chip ${ch}" aria-label="${b.channel === 'R' ? 'Right' : b.channel === 'L' ? 'Left' : 'Both'}">${b.channel || 'L+R'}</span></td>`;
      for (const [f, unit, step] of [['Fc', 'Hz', '1'], ['dB', 'dB', '0.1'], ['Q', '', '0.01']]) {
        const td = document.createElement('td');
        if (r.editable) {
          const inp = Object.assign(document.createElement('input'), { type: 'number', className: 'inp mono', step, value: String(+b[f].toFixed(f === 'Q' ? 2 : 1)) });
          inp.dataset.field = f;
          inp.setAttribute('aria-label', `Band ${i + 1} ${f}`);
          inp.addEventListener('input', () => { b[f] = Number(inp.value); r.dirty = true; this.render(); });
          td.append(inp);
        } else td.textContent = f === 'Q' ? b.Q.toFixed(2) : `${minus(b[f].toFixed(1))} ${unit}`;
        tr.append(td);
      }
      if (r.editable) {
        const td = document.createElement('td');
        const x = Object.assign(document.createElement('button'), { type: 'button', className: 'btn quiet small', textContent: 'Remove' });
        x.setAttribute('aria-label', `Remove band ${i + 1}`);
        x.addEventListener('click', () => { r.bands.splice(i, 1); r.dirty = true; this.renderBands(); this.render(); });
        td.append(x);
        tr.append(td);
      }
      tb.append(tr);
    });
    $('#res-bands').dataset.editable = String(!!r.editable);
    $('#res-bands-empty').hidden = r.bands.length > 0;
  }

  invalid() {
    if (!this.limits) return null;
    const bad = validateBands(this.r.bands, this.limits);
    return bad.length ? bad[0].message : null;
  }

  renderPlaying() {
    const $ = this.$, r = this.r;
    const name = r.newSet ? `"${r.newSet}"` : '';
    let text;
    if (r.decided === 'keep') text = `Kept: the new EQ ${name} plays.`;
    else if (r.decided === 'back') text = 'Back to your previous EQ: it plays.';
    else if (r.playing === 'new') text = `Playing now: the new EQ ${name}${r.dirty ? ' (without your latest edits)' : ''}. Your previous EQ is one tap away until you choose.`;
    else text = `Playing now: your previous EQ. The new one ${r.newSet ? 'is saved but not playing' : 'is not playing yet'}.`;
    $('#res-playing').textContent = text;
    $('#res-playing').dataset.playing = r.playing;
    const bad = this.invalid();
    const needPlay = r.playing !== 'new' || r.dirty;
    $('#res-play').hidden = !needPlay;
    $('#res-play').textContent = r.dirty && r.playing === 'new' ? 'Play the edited EQ' : 'Play the new EQ';
    $('#res-why').textContent = bad || '';
    $('#res-why').hidden = !bad;
    for (const id of ['#res-play', '#res-keep', '#res-compare']) $(id).disabled = this.busy || !!bad || !r.bands.length;
    $('#res-back').disabled = this.busy;
    $('#res-keep').hidden = r.decided === 'keep';
    $('#res-back').hidden = r.decided === 'back';
  }

  async act(fn) {
    if (this.busy) return;
    this.busy = true;
    this.renderPlaying();
    try {
      await fn();
      this.$('#res-msg').hidden = true;
    } catch (e) {
      this.$('#res-msg').textContent = `Not done: ${e.message}`;
      this.$('#res-msg').hidden = false;
    } finally {
      this.busy = false;
      this.renderPlaying();
    }
  }

  /** Saves the new bands as its set (named once, then updated). */
  async saveNew() {
    const r = this.r;
    if (!r.newSet) r.newSet = `${r.targetName ? `target ${r.targetName.replace(/ \(.*\)$/, '')}` : 'room EQ'} ${stamp()}`;
    // What it was designed to, for Validate, and the run it came from: a save without either drops it from the set.
    await api('PUT', `/api/peq/sets/${enc(r.newSet)}`, { bands: r.bands.map(wire), ...(r.targetId ? { target: { id: r.targetId } } : {}), ...(r.run ? { run: r.run } : {}) });
  }

  async play() {
    const r = this.r;
    await api('PUT', '/api/peq', { bands: r.bands.map(wire) });
    await this.saveNew();
    r.playing = 'new';
    r.dirty = false;
    r.decided = '';
    this.remember();
    this.render();
  }

  async keep() {
    const r = this.r;
    if (r.dirty || !r.newSet) await this.play();
    else if (r.playing !== 'new') await applyEQ({ set: r.newSet, bands: r.bands });
    r.playing = 'new';
    r.decided = 'keep';
    writeDecision(null);
    this.render();
  }

  async goBack() {
    const r = this.r;
    await applyEQ({ set: r.prevSet, bands: r.prev || [] });
    r.playing = 'prev';
    r.decided = 'back';
    writeDecision(null);
    this.render();
  }

  /** Starts a level-matched A/B in Compare between the previous EQ and the new one, then opens Compare. */
  async compare() {
    const r = this.r;
    if (r.dirty || !r.newSet) await this.saveNew();
    if (!r.prevSet) {
      r.prevSet = `before ${stamp()}`;
      await api('PUT', `/api/peq/sets/${enc(r.prevSet)}`, { bands: (r.prev || []).map(wire) }); // bands only: no run made the EQ from before
    }
    const body = { mode: 'ab', contenders: [{ profile: r.profile, eq: r.prevSet }, { profile: r.profile, eq: r.newSet }] };
    if (r.seat) body.seat = r.seat;
    this.remember();
    await api('POST', '/api/compare', body);
    location.href = 'compare.html';
  }

  remember() {
    const r = this.r;
    writeDecision({ prev: { set: r.prevSet || '', bands: (r.prev || []).map(wire) }, next: { set: r.newSet, bands: r.bands.map(wire) }, at: new Date().toISOString() });
  }
}

/** A choice left open: which of the two plays, for the chooser's reminder. */
export function decisionText(d, unit) {
  const peq = unit && !unit.peqOff ? unit.peq || [] : [];
  const playing = sameBands(peq, d.next.bands) ? `the new EQ "${d.next.set}"` : sameBands(peq, d.prev.bands) ? 'your previous EQ' : `neither (${plural(peq.length, 'band')} play)`;
  return `Your new room EQ "${d.next.set}" is waiting for a decision. Playing now: ${playing}.`;
}
