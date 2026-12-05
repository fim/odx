// Tune › Speaker's result: the correction designed from the 1 m takes (POST /api/correct/preview: each side as
// measured, as corrected, and the filter's gain), how flat each comes out, and the decision. The correction is a new
// profile, never one that exists: Auto installs it straight away, Manual when asked. Either way it is not switched
// to silently: Compare plays it against the profile before (level-matched), Keep switches to it, Go back to the one
// before. A choice left open is remembered (tuneresult.js DECISION_KEY, kind "profile") so Tune asks again.

import { request } from './ds.js';
import { displayName } from './format.js';
import { drawCurves, writeDecision } from './tuneresult.js';

async function api(method, path, body) {
  const r = await request(method, path, body);
  if (r.error) throw new Error(r.error);
  return r.data;
}

/** RMS deviation of a curve from its own mean between lo and hi Hz: how flat it is there. */
export function flatness(pts, lo, hi) {
  const v = (pts || []).filter((p) => p.hz >= lo && p.hz <= hi && Number.isFinite(p.db)).map((p) => p.db);
  if (!v.length) return NaN;
  const mean = v.reduce((a, b) => a + b, 0) / v.length;
  return Math.sqrt(v.reduce((a, b) => a + (b - mean) ** 2, 0) / v.length);
}

const db1 = (v) => (Number.isFinite(v) ? `±${v.toFixed(1)} dB` : '–');
const kHz = (hz) => (hz >= 1000 ? `${+(hz / 1000).toFixed(1)} kHz` : `${Math.round(hz)} Hz`);

/**
 * The speaker result screen, on fixed elements of measure.html (#sres-…). show(r) with r: {preview (the design),
 * request (what designed it, and what Install sends), installed (the new profile's name, or ''), name (the name to
 * suggest), prev: {profile, bypassed}, note}.
 */
export class SpeakerResult {
  constructor($) {
    this.$ = $;
    this.r = null;
    this.side = 'L';
    this.busy = false;
    $('#sres-side-L').addEventListener('click', () => { this.side = 'L'; this.render(); });
    $('#sres-side-R').addEventListener('click', () => { this.side = 'R'; this.render(); });
    $('#sres-install').addEventListener('click', () => this.act(() => this.install()));
    $('#sres-keep').addEventListener('click', () => this.act(() => this.keep()));
    $('#sres-back').addEventListener('click', () => this.act(() => this.goBack()));
    $('#sres-compare').addEventListener('click', () => this.act(() => this.compare()));
  }

  show(r) {
    const outs = r.request.outputs || { left: 2, right: 3 };
    const sides = (r.preview.sides || []).map((sd) => ({ ...sd, side: sd.output === outs.right && sd.output !== outs.left ? 'R' : 'L' }));
    this.r = { ...r, sides, decided: '' };
    this.side = sides.some((s) => s.side === 'L') ? 'L' : 'R';
    this.$('#sres-name').value = r.installed || r.name || '';
    this.$('#sres-note').textContent = r.note || '';
    this.$('#sres-note').hidden = !r.note;
    this.$('#sres-msg').hidden = true;
    if (r.installed) this.remember();
    this.render();
  }

  sideData(s) { return this.r.sides.find((x) => x.side === s); }

  render() {
    const $ = this.$, r = this.r;
    for (const s of ['L', 'R']) {
      $(`#sres-side-${s}`).setAttribute('aria-pressed', String(s === this.side));
      $(`#sres-side-${s}`).hidden = !this.sideData(s);
    }
    const sd = this.sideData(this.side);
    const maxHz = (r.request.params && r.request.params.maxHz) || 20000;
    if (sd) {
      const ch = this.side === 'L' ? 'l' : 'r';
      drawCurves($('#sres-plot'), [{ pts: sd.measured, cls: `before ${ch}` }, { pts: sd.corrected, cls: `after ${ch}` }, { pts: sd.gain, cls: 'target' }],
        { fLo: 20, fHi: 20000, mark: sd.lowHz, label: `${this.side === 'L' ? 'Left' : 'Right'} speaker: as measured, corrected, and the correction's gain` });
      $('#sres-legend').innerHTML = `<li><i class="sw before ${ch}"></i>As measured, 1 m</li><li><i class="sw ${ch}"></i>Corrected</li><li><i class="sw target"></i>The correction's gain</li>`;
    }
    const tile = (label, v, how) => `<div class="stat"><span class="lbl">${label}</span><b>${db1(v)}</b><small>${how}</small></div>`;
    $('#sres-stats').innerHTML = r.sides.map((s) => {
      const name = s.side === 'L' ? 'Left' : 'Right';
      return tile(`${name}, as measured`, flatness(s.measured, s.lowHz, maxHz), 'flatness') + tile(`${name}, corrected`, flatness(s.corrected, s.lowHz, maxHz), 'flatness');
    }).join('');
    const lows = r.sides.map((s) => s.lowHz).filter(Number.isFinite);
    $('#sres-stats-note').textContent = `How far each strays from its own mean, ${lows.length ? kHz(Math.min(...lows)) : 'the gate\'s limit'}–${kHz(maxHz)}: where the correction works (below, the time gate lets the room in, and the room is Tune › Room's).`;
    this.renderPlaying();
  }

  renderPlaying() {
    const $ = this.$, r = this.r;
    const prev = `"${displayName(r.prev.profile)}"${r.prev.bypassed ? ' (bypassed)' : ''}`;
    const neu = `"${displayName(r.installed)}"`;
    let text;
    if (r.decided === 'keep') text = `Kept: the new profile ${neu} plays.`;
    else if (r.decided === 'back') text = `Back to ${prev}: it plays.`;
    else if (r.installed) text = `Playing now: your profile ${prev}. The new profile ${neu} is installed but not playing until you choose.`;
    else text = `Playing now: your profile ${prev}. This correction is a design: install it to hear it.`;
    $('#sres-playing').textContent = text;
    $('#sres-playing').dataset.playing = r.decided === 'keep' ? 'new' : 'prev';
    $('#sres-install-row').hidden = !!r.installed;
    for (const id of ['#sres-compare', '#sres-keep', '#sres-back']) $(id).hidden = !r.installed;
    if (r.installed) {
      $('#sres-keep').hidden = r.decided === 'keep';
      $('#sres-back').hidden = r.decided === 'back';
    }
    for (const id of ['#sres-install', '#sres-compare', '#sres-keep', '#sres-back']) $(id).disabled = this.busy;
  }

  async act(fn) {
    if (this.busy) return;
    this.busy = true;
    this.renderPlaying();
    try {
      await fn();
      this.$('#sres-msg').hidden = true;
    } catch (e) {
      this.$('#sres-msg').textContent = `Not done: ${e.message}`;
      this.$('#sres-msg').hidden = false;
    } finally {
      this.busy = false;
      this.renderPlaying();
    }
  }

  async install() {
    const name = this.$('#sres-name').value.trim();
    if (!name) throw new Error('give the new profile a name');
    await api('POST', '/api/correct/install', { ...this.r.request, name });
    this.r.installed = name;
    this.remember();
    this.render();
  }

  async keep() {
    await api('POST', '/api/profile', { name: this.r.installed, bypass: false });
    this.r.decided = 'keep';
    writeDecision(null);
  }

  async goBack() {
    await api('POST', '/api/profile', { name: this.r.prev.profile, bypass: !!this.r.prev.bypassed });
    this.r.decided = 'back';
    writeDecision(null);
  }

  /** Starts a level-matched A/B in Compare between the profile before and the new one, then opens Compare. */
  async compare() {
    const r = this.r;
    this.remember();
    await api('POST', '/api/compare', { mode: 'ab', contenders: [{ profile: r.prev.profile, bypass: !!r.prev.bypassed }, { profile: r.installed, bypass: false }] });
    location.href = 'compare.html';
  }

  remember() {
    const r = this.r;
    writeDecision({ kind: 'profile', prev: { ...r.prev }, next: { profile: r.installed }, at: new Date().toISOString() });
  }
}

/** A profile choice left open: which plays, for the chooser's reminder. */
export function profileDecisionText(d, unit) {
  const now = unit && unit.profile;
  const playing = now === d.next.profile ? `the new profile "${displayName(d.next.profile)}"` : now === d.prev.profile ? `your profile "${displayName(d.prev.profile)}"` : `"${displayName(now || '–')}"`;
  return `Your new speaker correction "${displayName(d.next.profile)}" is waiting for a decision. Playing now: ${playing}.`;
}

