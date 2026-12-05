// Tune's measuring engine, shared by Auto and Manual: the whole seat measurement in sequence (the level, both speakers
// several times with a retake of any outlier or noisy take, the room EQ off and on, a saved group, and target
// matching), with either microphone path. It touches no DOM: what happens goes out as progress events, which the run
// view (tunerun.js) draws, and the page supplies the one thing that differs between paths, how a take is made.
//
// Events: {kind: 'phase', id, text} a step begins · {kind: 'phase-done'|'phase-fail', id, text} it ended ·
// {kind: 'sweep', side, text} a sweep plays on side · {kind: 'idle'} nothing plays · {kind: 'note', text}.

import { fmtDb, minus, sameBands } from './format.js';
import { eqCurve } from './eqmath.js';
import { isNoisy } from './measlib.js';
import { gatewayParts, noteSnapshot } from './gwclock.js';
import { RUN_HEADER, beginRestore, dropPoint, endRestore, holdPoint, pointRefusal, putBack, putBackPoint, releasePoint, takePoint, touchPoint, touchRestore, updateRestore } from './restore.js';

export const AUTO_LEVELS = [-40, -34, -28, -24, -20]; // dB Master, quiet first; those above the sweep cap are skipped
export const AUTO_PEAK_MIN = -45; // dBFS at the mic: loud enough (a UMIK-1 reads about 70 dB SPL here)
export const AUTO_PEAK_MAX = -6; // dBFS: too close to clipping
export const AUTO_BANDS = [[60, 120], [120, 250], [250, 500], [500, 1000], [1000, 2000], [2000, 5000], [5000, 10000]];
export const AUTO_SPREAD_DB = 1; // a take further than this from the others' median in any band is retaken once
export const AUTO_LOW_BAND = [30, 60]; // checked for agreement too (a passing car rumbles here), after AUTO_BANDS
export const AUTO_NOISE_DB = 6; // a take whose noise before the arrival is this far above its side's quietest is retaken
export const TARGET_TOP_HZ = 500; // target matching designs room EQ up to here
export const TARGET_DONE_DB = 1.5; // RMS error from the target (25–500 Hz, both sides) at which matching stops
export const TARGET_ROUNDS = 3;
export const TARGET_GAIN_DB = 0.2; // a new EQ must come this much closer than yours to replace it
export const TARGET_BANDS = 6; // per side: each round designs the whole set again
export const UNIT_LEVEL_DB = -32; // the DEQX mic's sweep level: −32 dB measured well at the seat
export const UNIT_OUTPUTS = [2, 3]; // the measurement filter goes on each side's bass / main

const SIDES = ['L', 'R'];
const sideWord = (s) => (s === 'L' ? 'left' : 'right');

export function median(xs) {
  if (!xs.length) return 0;
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.floor(s.length / 2)];
}

/** RMS distance of a proposal side's curve (key 'before' or 'after') from its target, 25 Hz to the design range's top. */
export function targetError(side, key = 'before') {
  const pts = (side[key] || []).filter((p) => p.hz >= 25 && p.hz <= TARGET_TOP_HZ);
  if (!pts.length) return NaN;
  return Math.sqrt(pts.reduce((a, p) => a + (p.db - p.target) ** 2, 0) / pts.length);
}

/** The same distance for the measured response ('before') with bands added by their model. */
export function errorWith(side, bands, fs = 48000) {
  const pts = (side.before || []).filter((p) => p.hz >= 25 && p.hz <= TARGET_TOP_HZ);
  if (!pts.length) return NaN;
  const g = eqCurve(bands, side.channel, fs, pts.map((p) => p.hz));
  return Math.sqrt(pts.reduce((a, p, i) => a + (p.db + g[i] - p.target) ** 2, 0) / pts.length);
}

export const sideOfProposal = (prop, ch) => (prop.sides || []).find((x) => x.channel === ch);
/** The worse side's error: what a round is judged by. */
export const worst = (prop, key = 'before') => Math.max(...SIDES.map((ch) => { const sd = sideOfProposal(prop, ch); return sd ? targetError(sd, key) : 0; }));
export const worstWith = (prop, bands) => Math.max(...SIDES.map((ch) => { const sd = sideOfProposal(prop, ch); return sd ? errorWith(sd, bands) : 0; }));
/** A proposal's bands as one list, each naming its side. */
export const flatBands = (prop) => (prop.sides || []).flatMap((sd) => sd.bands.map((b) => ({ ...b, channel: sd.channel })));

/** The largest distance of each take's bands from the per-band median of all of them. */
export function deviations(levels) {
  const med = AUTO_BANDS.map((_, b) => median(levels.map((l) => l[b])));
  return levels.map((l) => Math.max(...l.map((v, b) => Math.abs(v - med[b]))));
}

/** A take's noise before the arrival (dB re its peak), or NaN. */
export const noiseOf = (m) => (m && m.recording && Number.isFinite(m.recording.noiseDb) ? m.recording.noiseDb : NaN);

export const stoppedError = () => Object.assign(new Error('Stopped.'), { stopped: true });

/**
 * Now as "2026-11-11 21:04": what names of groups, EQ sets and profiles carry. The gateway reads these stamps back in
 * its own zone, so they are written in the gateway's zone and by its clock (gwclock.js); the browser's until those
 * are known.
 */
export const stamp = (d = new Date()) => {
  const p = (n) => String(n).padStart(2, '0');
  const t = gatewayParts(d);
  return `${t.y}-${p(t.mo)}-${p(t.d)} ${p(t.h)}:${p(t.mi)}`;
};

/**
 * A run's identity, as every measurement it makes records it (context.run): its kind and its start to the second, in
 * the gateway's zone like stamp: "auto-20261112-090507". Kinds: auto (Tune's Auto at the seat), validate, speaker
 * (1 m), manual, loop.
 */
export const runId = (kind, d = new Date()) => {
  const p = (n) => String(n).padStart(2, '0');
  const t = gatewayParts(d);
  return `${kind}-${t.y}${p(t.mo)}${p(t.d)}-${p(t.h)}${p(t.mi)}${p(t.s)}`;
};

const enc = encodeURIComponent;
const copyBands = (bands) => (bands || []).map((b) => ({ ...b }));

/** The EQ set a kept design is saved as: "target Harman 2026-11-11 21:04". */
export const setNameFor = (targetName) => `target ${String(targetName).replace(/ \(.*\)$/, '')} ${stamp()}`;

/**
 * One run. deps: api(method, path, body) → data or throws; request(method, path, body) → {data, error};
 * take(side, name, opts) → the stored measurement, null when cancelled, throws when it failed; unit() → the latest
 * snapshot; maxSweep() → the sweep ceiling in dB; emit(event); sleep(ms).
 */
export class TuneRun {
  constructor(deps) {
    this.d = deps;
    this.stopped = false;
    this.eqOff = false; // the run turned the room EQ off and has not turned it back on
    this.eqChanged = false; // the run put a trial EQ on that is not settled yet
    this.seq = 0;
    this.run = null; // {id, kind}: set as a run starts (begin)
    this.pos = 1; // the seat position the next take is at (0 for a speaker at 1 m)
    this.takes = new Map(); // `${pos}|${side}` → takes made there so far
    this.point = null; // the gateway's restore point for this run (restore.js), from just before its first write
    this.rec = null; // without one (an older gateway): the page's own record of what the unit had
  }

  // The run's requests. Once the gateway holds the run's restore point they carry the run's id, so the gateway knows
  // the run's writes from anybody else's: it records another profile's EQ before the run changes it, and never puts
  // the point back by itself over something the run did not write.
  get tag() { return this.point && this.run ? { headers: { [RUN_HEADER]: this.run.id } } : undefined; }
  api(method, path, body) { return this.d.api(method, path, body, this.tag); }
  req(method, path, body) { return this.d.request(method, path, body, this.tag); }

  /** Whether what the unit had is recorded (by the gateway, or in the page), so the run may write. */
  get guarded() { return !!(this.point || this.rec); }

  stop() { this.stopped = true; }

  /** The unit as the gateway holds it now: what is put back is never taken from a snapshot that may lag a write. */
  async fresh() {
    const r = await this.req('GET', '/api/state');
    if (r.error) throw new Error(r.error);
    return r.data || {};
  }

  /**
   * Before a run's first write: the gateway records what the unit has (its restore point: it outlives the page, is
   * put back with one request, and by the gateway itself when the run is not heard from). Returns the point. A
   * gateway without restore points returns null: what the unit has (state: a fresh read) is then recorded in the
   * page's storage (restore.js) and kept fresh while the run lives, except for a speaker run, which puts back from
   * its own memory.
   */
  async guard(kind, state, base = {}) {
    const point = await takePoint(this.d.request, kind, this.run.id);
    if (point) {
      this.point = point;
      holdPoint(point, this.d.request, () => this.stop());
      return point;
    }
    if (kind === 'speaker') return null;
    this.rec = {
      run: this.run.id, kind, at: new Date().toISOString(),
      base: { profile: state.profile, bypassed: !!state.bypassed, eqOff: !!state.peqOff, bands: state.peqOff ? null : copyBands(state.peq), set: '', ...base },
    };
    beginRestore(this.rec, { unit: this.d.unit, stop: () => this.stop() });
    return null;
  }

  /**
   * Puts back what the unit had: one request to the gateway, which does every step itself and says which failed;
   * or, without a restore point, the page's own plan (restore.js). Returns the failures as texts. After a failure
   * the gateway keeps the point and every page offers it.
   */
  async giveBack() {
    if (this.point) {
      const id = this.point.id;
      this.point = null;
      const r = await putBackPoint(this.d.request, id);
      dropPoint();
      return r.failed;
    }
    if (!this.rec) return [];
    try {
      await putBack(this.rec, this.d.request);
      return [];
    } catch (e) {
      return [e.message];
    }
  }

  /**
   * The run's writes are over. failed: what could not be put back (the record then stays, for the next page to offer
   * it). With all of it back, or the result kept, the record goes and so does the gateway's one undo step: it holds
   * an EQ the run tried, which the strip's Undo must not bring back.
   */
  async settle(failed) {
    if (this.point) { // nothing was left to put back, or the result is kept: the gateway forgets the point, and the undo step with it
      const id = this.point.id;
      this.point = null;
      const r = await releasePoint(this.d.request, id);
      dropPoint();
      if (r.error) this.note(`The restore point could not be released: ${r.error}`);
      return;
    }
    if (!this.rec) return;
    this.rec = null;
    endRestore({ clear: !failed.length });
    if (failed.length) return;
    const r = await this.req('POST', '/api/undo/drop', {});
    if (r.error) this.note(`The Undo step the run left could not be cleared: ${r.error}`);
  }

  /** Starts a run of kind: one id for every take it makes. */
  begin(kind) {
    noteSnapshot(this.d.unit && this.d.unit());
    this.run = { id: runId(kind), kind };
    this.takes.clear();
    this.pos = kind === 'speaker' ? 0 : 1;
  }

  /**
   * The run's identity for the next take on side: {id, kind, pos, take, step?}, the take numbered per position, side
   * and step. step names an Auto run's extra sweeps (the gateway's contract: [a-z0-9-]{1,32}): "level" for the level
   * probes, "eq-off" for the pair without the room EQ, "target-N" for target round N; the plain takes have none.
   */
  nextTake(side, step = '') {
    if (!this.run) this.begin('manual');
    const k = `${this.pos}|${side}|${step}`;
    const take = (this.takes.get(k) || 0) + 1;
    this.takes.set(k, take);
    return { ...this.run, pos: this.pos, take, ...(step ? { step } : {}) };
  }

  phase(text) {
    const id = ++this.seq;
    this.d.emit({ kind: 'phase', id, text });
    return {
      done: (more) => this.d.emit({ kind: 'phase-done', id, text: more ? `${text}: ${more}` : text }),
      fail: (more) => this.d.emit({ kind: 'phase-fail', id, text: `${text}: ${more}` }),
    };
  }

  note(text) { this.d.emit({ kind: 'note', text }); }

  /** One take on side, announced as label; throws when stopped or failed. */
  async sweep(side, name, opts, label) {
    if (this.stopped) throw stoppedError();
    if (this.rec) touchRestore(); // the run lives: its record of what to put back stays fresh (a hidden tab's timers are slow)
    // The same to the gateway, which answers no in two cases, with the reason (pointRefusal). The point is gone: it
    // was put back or released meanwhile, and the unit no longer plays what the run set up. Or somebody else changed
    // what the unit plays: they are using it. Either way nothing more is measured, and the run puts nothing back
    // (the point is not its own any more; the gateway keeps a disturbed one for the banner).
    if (this.point && !(await touchPoint())) {
      dropPoint();
      this.point = null;
      throw new Error(`${pointRefusal() || 'the gateway no longer holds this run\'s restore point'}. Start the run again`);
    }
    this.d.emit({ kind: 'sweep', side, text: label });
    let m;
    try {
      const { step, ...rest } = opts;
      m = await this.d.take(side, name, { ...rest, run: this.nextTake(side, step) });
    } catch (e) {
      throw this.stopped ? stoppedError() : e; // a take cut short by Stop is a stop, not a failure
    } finally {
      this.d.emit({ kind: 'idle' });
    }
    if (this.stopped || !m) throw stoppedError();
    return m;
  }

  async del(id) { await this.req('DELETE', `/api/measure/${encodeURIComponent(id)}`); }

  /** The level of each of AUTO_BANDS, then AUTO_LOW_BAND, in dB re Master (the response less the Master it was taken at). */
  async bandLevels(id) {
    const m = await this.api('GET', `/api/measure/${encodeURIComponent(id)}?gate=500`);
    const vol = (m.context && m.context.volumeDb) || 0;
    return [...AUTO_BANDS, AUTO_LOW_BAND].map(([lo, hi]) => {
      const v = (m.response || []).filter((p) => p.hz >= lo && p.hz < hi).map((p) => 10 ** ((p.db - vol) / 10));
      return v.length ? 10 * Math.log10(v.reduce((a, b) => a + b, 0) / v.length) : NaN;
    });
  }

  /** A take with no siblings to agree with (the EQ-off pair, a target round): retaken once if it heard noise. */
  async quietTake(side, name, opts, report, label) {
    const m = await this.sweep(side, name, opts, label);
    const quiet = report.quiet && report.quiet[side];
    if (!(noiseOf(m) > quiet + AUTO_NOISE_DB)) return m;
    report.noisy++; report.retakes++;
    this.note(`Retaking the ${sideWord(side)} take: noise during the sweep`);
    const again = await this.sweep(side, `${name} retake`, opts, `Retake · ${sideWord(side)}`);
    await this.del(m.id);
    return again;
  }

  /** Both speakers repeats times at level; an outlier or a noisy take is retaken once. Fills report, returns the takes. */
  async seatTakes(group, repeats, level, report) {
    const takes = { L: [], R: [] };
    const st = this.phase('Seat sweeps');
    let n = 0;
    for (let i = 1; i <= repeats; i++) {
      for (const side of SIDES) takes[side].push(await this.sweep(side, `${group} ${side} ${i}`, { levelDb: level }, `Sweep ${++n} of ${repeats * 2} · ${sideWord(side)}`));
    }
    st.done();
    const c = this.phase('Checking that the takes agree');
    report.spread = {}; report.retakes = 0; report.noisy = 0; report.quiet = {};
    for (const side of SIDES) {
      const lv = await Promise.all(takes[side].map((m) => this.bandLevels(m.id)));
      let dev = deviations(lv);
      report.quiet[side] = Math.min(...takes[side].map(noiseOf).filter(Number.isFinite));
      for (let k = 0; k < takes[side].length; k++) {
        const noisy = noiseOf(takes[side][k]) > report.quiet[side] + AUTO_NOISE_DB;
        if (!noisy && !(takes[side].length >= 3 && dev[k] > AUTO_SPREAD_DB)) continue;
        if (noisy) report.noisy++;
        this.note(`Retaking ${sideWord(side)} ${k + 1}: ${noisy ? 'noise during the sweep' : `${dev[k].toFixed(1)} dB off the others`}`);
        const m = await this.sweep(side, `${group} ${side} ${k + 1} retake`, { levelDb: level }, `Retake · ${sideWord(side)} ${k + 1}`);
        await this.del(takes[side][k].id);
        takes[side][k] = m;
        lv[k] = await this.bandLevels(m.id);
        dev = deviations(lv);
        report.retakes++;
      }
      report.spread[side] = Math.max(...dev);
      report[`bands${side}`] = AUTO_BANDS.map((_, b) => median(lv.map((l) => l[b])));
    }
    c.done(`left within ${report.spread.L.toFixed(1)} dB, right within ${report.spread.R.toFixed(1)} dB${report.retakes ? `, ${report.retakes} retaken${report.noisy ? ` (${report.noisy} for noise)` : ''}` : ''}`);
    await this.api('PUT', `/api/measure-groups/${encodeURIComponent(group)}`, { left: takes.L.map((m) => m.id), right: takes.R.map((m) => m.id) });
    return takes;
  }

  /**
   * The sweep level for the seat: short sweeps on the left from quiet up (AUTO_LEVELS, those over the sweep cap left
   * out), until the mic hears enough without nearing clipping. The probes are deleted. Returns {level, peak}.
   */
  async findLevel(group) {
    const st = this.phase('Finding the level');
    const cap = this.d.maxSweep();
    const levels = AUTO_LEVELS.filter((l) => l <= cap);
    if (!levels.includes(cap) && cap > levels[levels.length - 1]) levels.push(cap);
    let level = null, peak = null;
    for (const l of levels) {
      const m = await this.sweep('L', `${group} level ${l}`, { levelDb: l, seconds: 2, step: 'level' }, `Level probe at ${minus(l)} dB · left`);
      await this.del(m.id);
      if (m.micPeakDbfs > AUTO_PEAK_MAX) {
        if (level === null) throw new Error(`the mic is close to clipping (${fmtDb(m.micPeakDbfs)} dBFS) at ${minus(l)} dB: move it away or lower the gain`);
        break;
      }
      level = l; peak = m.micPeakDbfs;
      if (m.micPeakDbfs >= AUTO_PEAK_MIN) break;
    }
    st.done(`${minus(level)} dB (mic peak ${fmtDb(peak)} dBFS)`);
    return { level, peak };
  }

  /**
   * Plays what is to be validated: the profile (its normal form) and the EQ (a saved set, or off), each only when it
   * is not what plays already. Before its first write it records what the unit has (guard), and what the picked
   * profile's own EQ is once that is read after the switch. Returns how to put back what played before (restore).
   * Nothing touches the tweeter outputs; these are the gateway's ordinary profile and EQ writes.
   */
  async switchTo({ profile = '', set = '', off = false }) {
    const u0 = await this.fresh();
    const what = [profile && profile !== u0.profile ? `profile ${profile}` : '', set ? `EQ set "${set}"` : off ? 'EQ off' : ''].filter(Boolean).join(', ');
    const st = this.phase(`Switching to ${what || 'what to validate'}`);
    // The gateway could not re-read the unit's EQ: bands taken from it now could not be vouched for when put back.
    const vouched = (u, where) => {
      if (u.peqStale && (set || off)) throw new Error(`the unit's EQ could not be read${where}, so it could not be put back afterwards. Try again once the unit answers`);
    };
    try {
      vouched(u0, '');
      let u = u0;
      const switches = profile && (profile !== u0.profile || u0.bypassed);
      // What the unit has, kept where it outlives the page, before the first write.
      if (switches || set || (off && !u0.peqOff)) await this.guard('validate', u0);
      if (switches) {
        await this.api('POST', '/api/profile', { name: profile, bypass: false });
        // The profile brings its own EQ. What is put back on it is read from the unit after the switch was
        // acknowledged: the switch's own answer, or a pushed snapshot, may still hold the bands from before.
        u = await this.fresh();
        if (u.profile !== profile) {
          await this.waitFor(() => (this.d.unit() || {}).profile === profile, 10000);
          u = await this.fresh();
        }
        if (u.profile !== profile) throw new Error(`the unit did not switch to ${profile}`);
        // The gateway records the picked profile's own EQ itself, before the run's first write to it (or refuses
        // the write); only the page's own record needs it read and vouched for here.
        if (!this.point) vouched(u, ` after the switch to ${profile}`);
        updateRestore((rec) => { rec.picked = { profile, eqOff: !!u.peqOff, bands: u.peqOff ? null : copyBands(u.peq) }; });
      }
      // From here the picked profile's own EQ is written: until it is back, switching away does not end the matter.
      if (switches && ((off && !u.peqOff) || set)) updateRestore((rec) => { rec.picked.changed = true; });
      if (off && !u.peqOff) await this.api('POST', '/api/peq/off', {});
      if (set) {
        if (u.peqOff && !this.point) { // its bands are kept aside: bring them back, so they can be put back, then off again (the gateway knows them)
          const bands = (await this.api('POST', '/api/peq/on', {})).bands || [];
          updateRestore((rec) => { (rec.picked || rec.base).bands = copyBands(bands); });
        }
        await this.api('POST', `/api/peq/sets/${enc(set)}/apply`, {});
      }
      st.done();
    } catch (e) {
      st.fail(e.message);
      const failed = await this.restore(); // what did switch goes back
      if (failed.length) e.restoreFailed = failed;
      throw e;
    }
    return () => this.restore();
  }

  /**
   * Puts back what switchTo changed, by the record and a fresh read of the unit (restore.js: the same way the next
   * page would, were this one gone), and settles the record. Returns the failures.
   */
  async restore() {
    if (!this.guarded) return [];
    const st = this.phase('Putting back what played before');
    const failed = await this.giveBack();
    if (failed.length) st.fail(failed.join('; '));
    else st.done();
    await this.settle(failed);
    return failed;
  }

  /**
   * A validation at the seat: what is to be validated switched in (switchTo, put back afterwards, on a stop or a
   * failure too), the level found unless given, then each mic position's left and right take, and the positions saved
   * as a group. opts: {group, positions, levelDb, play: {profile, set, off} or null, nameFor(side, i), waitForMic(i)}.
   * Returns {group, level, peak, takes: {L, R}, restoreFailed: [texts]}.
   */
  async validation({ group, positions = 1, levelDb = null, play = null, nameFor, waitForMic }) {
    const report = { group, positions, level: levelDb, peak: null, takes: { L: [], R: [] }, restoreFailed: [] };
    this.begin('validate');
    report.run = this.run;
    let undo = null;
    let failure = null;
    try {
      if (this.d.unit() && this.d.unit().source === 'setup') {
        const st = this.phase('Turning setup mode off');
        await this.api('POST', '/api/setup', { on: false });
        await this.waitFor(() => !this.d.unit() || this.d.unit().source !== 'setup', 10000);
        st.done();
      }
      if (play) undo = await this.switchTo(play);
      if (report.level === null) Object.assign(report, await this.findLevel(group));
      const st = this.phase(`Measuring the seat${positions > 1 ? `, ${positions} positions` : ''}`);
      let n = 0;
      for (let i = 0; i < positions; i++) {
        if (i > 0 && waitForMic) await waitForMic(i);
        this.pos = i + 1;
        for (const side of SIDES) {
          const where = positions > 1 ? `position ${i + 1} · ` : '';
          report.takes[side].push(await this.sweep(side, nameFor(side, i), { levelDb: report.level }, `Sweep ${++n} of ${positions * 2} · ${where}${sideWord(side)}`));
        }
      }
      st.done();
      await this.api('PUT', `/api/measure-groups/${encodeURIComponent(group)}`, { left: report.takes.L.map((m) => m.id), right: report.takes.R.map((m) => m.id) });
      return report;
    } catch (e) {
      failure = e;
      throw e;
    } finally {
      if (undo) {
        report.restoreFailed = await undo();
        if (failure && report.restoreFailed.length) failure.restoreFailed = report.restoreFailed;
      }
      this.d.emit({ kind: 'idle' });
    }
  }

  /** Waits (up to ms) until cond() holds. */
  async waitFor(cond, ms) {
    for (let t = 0; t < ms && !cond(); t += 250) await this.d.sleep(250);
  }

  /**
   * The whole seat measurement through normal playback (the streamer and an external mic). opts: {repeats, eqCheck,
   * match, target: {id, name}, maxBoostDb}. Returns the report; the EQ is never left off or half-matched.
   */
  async everything({ repeats = 3, eqCheck = true, match = false, target, maxBoostDb = 3 }) {
    this.begin('auto');
    const group = `auto ${stamp()}`;
    const report = { group, repeats, prev: [], path: 'streamer', restoreFailed: [] };
    report.run = this.run;
    let failure = null;
    try {
      // 1. The unit ready: out of setup mode (it mutes the streamer).
      if (this.d.unit() && this.d.unit().source === 'setup') {
        const st = this.phase('Turning setup mode off');
        await this.api('POST', '/api/setup', { on: false });
        await this.waitFor(() => !this.d.unit() || this.d.unit().source !== 'setup', 10000);
        st.done();
      }
      // 2. The level: quiet short sweeps on the left, louder until the mic hears enough.
      const { level, peak } = await this.findLevel(group);
      report.level = level; report.peak = peak;
      // 3. Both speakers, repeated; an outlier is retaken once.
      const takes = await this.seatTakes(group, repeats, level, report);
      // 4. The room EQ: one pair with it off, then back on.
      const unit = await this.fresh();
      const hasEQ = (unit.peq || []).length && !unit.peqOff;
      report.prev = hasEQ ? copyBands(unit.peq) : [];
      // From here the run writes the unit's EQ: first make sure the EQ from before can always be put back.
      if (match || (eqCheck && hasEQ)) await this.keepPrevious(unit, report);
      let offIds = null;
      if ((eqCheck || match) && hasEQ) {
        const e = this.phase(match ? 'Measuring without the room EQ' : 'Checking the room EQ');
        await this.api('POST', '/api/peq/off', {});
        this.eqOff = true;
        const off = {};
        offIds = {};
        let k = 0;
        for (const side of SIDES) {
          offIds[side] = (await this.quietTake(side, `${group} EQ off ${side}`, { levelDb: level, step: 'eq-off' }, report, `Sweep ${++k} of 2 · ${sideWord(side)}, EQ off`)).id;
          off[side] = await this.bandLevels(offIds[side]);
        }
        await this.api('POST', '/api/peq/on', {});
        this.eqOff = false;
        report.eq = { L: report.bandsL.map((v, b) => v - off.L[b]), R: report.bandsR.map((v, b) => v - off.R[b]) };
        e.done();
      }
      if (match) {
        if (!offIds) offIds = { L: takes.L[0].id, R: takes.R[0].id }; // no EQ playing: the seat takes are the EQ-off pair
        report.seat = offIds;
        await this.matchTarget(group, level, offIds, report, target, maxBoostDb);
      }
      return report;
    } catch (e) {
      failure = e;
      throw e;
    } finally {
      // Never leave the EQ off, nor half-matched: stopped or failed mid-way, the EQ from before goes back, and a
      // failure to put it back is part of the run's result, never dropped.
      if (this.guarded && (this.eqOff || this.eqChanged)) {
        const st = this.phase('Putting back the EQ from before');
        const failed = await this.giveBack();
        if (failed.length) {
          st.fail(failed.join('; '));
          report.restoreFailed = failed;
          if (failure) failure.restoreFailed = failed;
        } else {
          this.eqOff = false;
          this.eqChanged = false;
          st.done();
        }
      }
      await this.settle(report.restoreFailed);
      this.d.emit({ kind: 'idle' });
    }
  }

  /**
   * Before Auto's first write to the EQ: an EQ that is no saved set is saved as "before <stamp>" (bands only: no
   * target, no run made it), so a custom EQ is never lost; and what the unit has is recorded (guard: the gateway's
   * restore point). Fills report.prevSet (the set holding the EQ from before, '' with no bands).
   */
  async keepPrevious(unit, report) {
    const bands = report.prev;
    let set = '';
    let save = false;
    if (bands.length) {
      const sets = ((await this.api('GET', '/api/peq/sets')) || {}).sets || [];
      set = (sets.find((s) => sameBands(s.bands, bands)) || {}).name || '';
      if (!set) {
        const name = `before ${stamp()}`;
        set = name;
        for (let n = 2; sets.some((s) => s.name === set); n++) set = `${name} (${n})`; // never over another EQ's "before"
        save = true;
      }
    }
    await this.guard('auto', unit, { set });
    if (save) {
      await this.api('PUT', `/api/peq/sets/${enc(set)}`, { bands });
      report.beforeSet = set;
      this.note(`Your EQ was not a saved set: saved as "${set}", so it can always be put back`);
    }
    report.prevSet = set;
  }

  /**
   * Matches the room EQ to the target. Round 1 designs from the EQ-off pair. Each later round measures with the EQ on,
   * takes the EQ back out of that measurement by its model (the same bands, gains negated) and designs the whole set
   * again from what is left: what the room did differently from the model is then corrected, and a side never holds
   * more than TARGET_BANDS. The closest round is kept, saved as an EQ set; the previous EQ comes back if no round beat
   * it (report.prev also restores it on a failure or Stop).
   */
  async matchTarget(group, level, off, report, target, maxBoostDb) {
    const api = (m, p, b) => this.api(m, p, b);
    const opts = { target: { id: target.id }, maxBoostDb, highHz: TARGET_TOP_HZ, maxBands: TARGET_BANDS };
    const before = await api('POST', '/api/roomeq/preview', { group, ...opts, maxBoostDb: 0 }); // the EQ you had
    report.target = { name: target.name, before: worst(before) };
    let design = await api('POST', '/api/roomeq/preview', { left: off.L, right: off.R, ...opts });
    const first = design;
    report.target.off = worst(design);
    let bands = flatBands(design);
    let best = null;
    for (let round = 1; round <= TARGET_ROUNDS; round++) {
      const st = this.phase(`Matching the target, round ${round}`);
      await api('PUT', '/api/peq', { bands });
      this.eqChanged = true;
      const on = {};
      let k = 0;
      for (const side of SIDES) on[side] = (await this.quietTake(side, `${group} target ${round} ${side}`, { levelDb: level, step: `target-${round}` }, report, `Round ${round} · sweep ${++k} of 2 · ${sideWord(side)}`)).id;
      const check = await api('POST', '/api/roomeq/preview', { left: on.L, right: on.R, ...opts, maxBands: 0 });
      const error = worst(check);
      st.done(`${error.toFixed(1)} dB from the target`);
      if (!best || error < best.error) best = { error, bands, round, check };
      if (error <= TARGET_DONE_DB || round === TARGET_ROUNDS || (round > 1 && error >= best.error && best.round !== round)) break;
      // The room as measured with this EQ, less the EQ's model: design the whole set again from it.
      design = await api('POST', '/api/roomeq/preview', { left: on.L, right: on.R, ...opts, bands: bands.map((b) => ({ ...b, dB: -b.dB })) });
      bands = flatBands(design);
    }
    report.target.after = best.error;
    report.target.rounds = best.round;
    // What the result draws: each side without EQ, and as measured with the kept round's EQ.
    report.result = {
      bands: best.bands, measured: true,
      sides: SIDES.map((ch) => {
        const a = sideOfProposal(first, ch), b = sideOfProposal(best.check, ch);
        return a && { channel: ch, before: a.before, after: b ? b.before : null, skipped: a.skipped, extensionHz: a.extensionHz };
      }).filter(Boolean),
    };
    if (!(best.error < report.target.before - TARGET_GAIN_DB)) { // no real gain on the EQ you had: put it back
      await api('PUT', '/api/peq', { bands: report.prev });
      report.target.kept = false;
    } else {
      if (best.bands !== bands) await api('PUT', '/api/peq', { bands: best.bands });
      report.target.set = setNameFor(report.target.name);
      // What it was matched to, for Validate, and the run it came from.
      await api('PUT', `/api/peq/sets/${encodeURIComponent(report.target.set)}`, { bands: best.bands, target: { id: target.id }, ...(this.run ? { run: this.run.id } : {}) });
      report.target.kept = true;
    }
    this.eqChanged = false;
  }

  /** Setup mode on and the measurement engine ready; returns how to turn it off again (null if it was on already). */
  async setupOn() {
    const u = this.d.unit();
    if (u && u.source === 'setup') return null;
    const st = this.phase('Turning setup mode on');
    await this.api('POST', '/api/setup', { on: true });
    let ready = false;
    for (let t = 0; t < 30000 && !ready && !this.stopped; t += 250) {
      const r = await this.req('GET', '/api/measure');
      ready = !r.error && r.data.setup && r.data.connected;
      if (!ready) await this.d.sleep(250);
    }
    if (this.stopped) { await this.req('POST', '/api/setup', { on: false }); throw stoppedError(); }
    if (!ready) { await this.req('POST', '/api/setup', { on: false }); throw new Error('setup mode did not come on within 30 s'); }
    st.done();
    return async () => {
      const off = this.phase('Turning setup mode off');
      await this.req('POST', '/api/setup', { on: false });
      await this.waitFor(() => !this.d.unit() || this.d.unit().source !== 'setup', 10000);
      off.done('the music plays again');
    };
  }

  /**
   * The whole seat measurement with the DEQX's own mic: setup mode on (it mutes the music), the unit sweeps each side
   * repeats times through a flat measurement filter, the takes are checked and grouped, setup mode goes off again,
   * and room EQ is designed from the group. Setup mode cannot measure with the EQ on, so the design is a prediction,
   * and it is not applied: the result offers it (opts: {repeats, target: {id, name}, maxBoostDb, levelDb}).
   */
  async unitAuto({ repeats = 3, target, maxBoostDb = 3, levelDb = UNIT_LEVEL_DB }) {
    const group = `auto ${stamp()}`;
    const report = { group, repeats, prev: [], path: 'unit', level: levelDb };
    this.begin('auto');
    report.run = this.run;
    const unit0 = this.d.unit();
    report.prev = unit0 && !unit0.peqOff ? (unit0.peq || []).map((b) => ({ ...b })) : [];
    let off = null;
    try {
      off = await this.setupOn();
      await this.seatTakes(group, repeats, levelDb, report);
      if (off) { const f = off; off = null; await f(); }
    } finally {
      if (off) await off(); // stopped or failed: the music comes back
      this.d.emit({ kind: 'idle' });
    }
    const d = this.phase('Designing the room EQ');
    const design = await this.api('POST', '/api/roomeq/preview', { group, target: { id: target.id }, maxBoostDb, highHz: TARGET_TOP_HZ, maxBands: TARGET_BANDS });
    const bands = flatBands(design);
    report.target = { name: target.name, off: worst(design), before: worstWith(design, report.prev), after: worst(design, 'after'), rounds: 1, predicted: true, kept: false };
    report.result = { bands, measured: false, sides: (design.sides || []).map((sd) => ({ channel: sd.channel, before: sd.before, after: sd.after, skipped: sd.skipped, extensionHz: sd.extensionHz })) };
    d.done(`${report.target.after.toFixed(1)} dB from the target, predicted`);
    return report;
  }

  /**
   * Takes the correction out for speaker takes through normal playback: the profile's bypass on and, on the bypass
   * version, the room EQ off (each only if needed). What the unit has is recorded first (guard), so the gateway puts
   * both back in one request, and by itself should this page die. Returns how to put them back (→ the failures, as
   * texts). Without a gateway restore point the page puts back what it changed, in reverse order, from its memory.
   */
  async uncorrect() {
    let u = await this.fresh();
    const eqOn = (x) => !x.peqOff && (x.peq || []).length > 0;
    if (u.bypassed && !eqOn(u)) return async () => [];
    const own = []; // what this page changed, for a gateway without restore points
    const back = async () => {
      if (this.guarded) return this.restore();
      const failed = [];
      for (const [method, path, body, text] of own.reverse()) {
        const r = await this.d.request(method, path, body);
        if (r.error) failed.push(`${text}: ${r.error}`);
      }
      own.length = 0;
      return failed;
    };
    const st = this.phase('Taking the correction out');
    try {
      await this.guard('speaker', u);
      if (!u.bypassed) {
        await this.api('POST', '/api/profile/bypass', { on: true });
        own.push(['POST', '/api/profile/bypass', { on: false }, 'the correction back on']);
        // The bypass version has its own EQ: read after the switch was acknowledged.
        u = await this.fresh();
        if (!u.bypassed) {
          await this.waitFor(() => (this.d.unit() || {}).bypassed, 10000);
          u = await this.fresh();
        }
        if (!u.bypassed) throw new Error('the unit did not switch to the bypass');
      }
      if (eqOn(u)) {
        await this.api('POST', '/api/peq/off', {});
        own.push(['POST', '/api/peq/on', {}, 'the room EQ back on']);
      }
      st.done();
    } catch (e) {
      st.fail(e.message);
      const failed = await back();
      if (failed.length) e.restoreFailed = failed;
      throw e;
    }
    return back;
  }

  /**
   * Both speakers at 1 m, uncorrected, then their correction. before() takes the correction out (setup mode with a
   * flat filter, or the profile's bypass with the room EQ off) and returns how to put it back; waitForMic(side, i)
   * resolves once the mic is in front of that speaker. A mostly-noise take is taken once more. The correction is
   * designed from the two takes (design: {params, outputs}, both: one design from the left for both sides) and, given
   * install, installed under that new name. Returns {takes, request, preview, installed?, restoreFailed: [texts]}.
   */
  async speaker({ name, levelDb, waitForMic, before, design, both = false, install }) {
    const report = { takes: {}, restoreFailed: [] };
    this.begin('speaker');
    report.run = this.run;
    let undo = null;
    let failure = null;
    try {
      if (before) undo = await before();
      for (const [i, side] of SIDES.entries()) {
        if (both && side === 'R') break;
        await waitForMic(side, i);
        if (this.stopped) throw stoppedError();
        const st = this.phase(`The ${sideWord(side)} speaker`);
        const label = `Sweep · ${sideWord(side)} speaker, 1 m`;
        let m = await this.sweep(side, `${name} ${sideWord(side)} 1 m`, { levelDb }, label);
        if (isNoisy(m)) {
          this.note(`Retaking the ${sideWord(side)} speaker: mostly noise`);
          m = await this.sweep(side, `${name} ${sideWord(side)} 1 m retake`, { levelDb }, `Retake · ${sideWord(side)} speaker`);
        }
        if (m.micPeakDbfs > -3) this.note(`The ${sideWord(side)} take nearly clipped (${fmtDb(m.micPeakDbfs)} dBFS)`);
        report.takes[side] = m;
        st.done(`mic peak ${fmtDb(m.micPeakDbfs)} dBFS`);
      }
    } catch (e) {
      failure = e;
      throw e;
    } finally {
      if (undo) {
        const failed = await undo();
        if (Array.isArray(failed) && failed.length) {
          report.restoreFailed = failed;
          if (failure) failure.restoreFailed = failed;
        }
      }
      this.d.emit({ kind: 'idle' });
    }
    const d = this.phase('Designing the correction');
    report.request = { left: report.takes.L.id, right: both ? report.takes.L.id : report.takes.R.id, ...design };
    report.preview = await this.api('POST', '/api/correct/preview', report.request);
    d.done();
    if (install) {
      const st = this.phase(`Installing "${install}" as a new profile`);
      await this.api('POST', '/api/correct/install', { ...report.request, name: install });
      report.installed = install;
      st.done();
    }
    return report;
  }
}

/** The correction design's defaults, as Speaker correction (correction.html) starts. */
export const SPEAKER_DEFAULTS = Object.freeze({ gateMs: 0, maxHz: 20000, boostDb: 3, cutDb: 20, smoothOctaves: 1 / 12, linearPhase: false });

/** A free profile name for a new correction, as Speaker correction suggests it: the active one's next version. */
export function newProfileName(unit) {
  const taken = (n) => (unit && unit.profiles ? unit.profiles : []).some((p) => p.name.toLowerCase() === n.toLowerCase());
  const active = unit && !unit.blind ? unit.profile || '' : '';
  const builtIn = unit && (unit.profiles || []).find((p) => p.name === active)?.builtIn;
  let base = !active || builtIn ? 'speaker_correction' : active;
  const ver = /^(.*?v)(\d+)(.*)$/i.exec(base);
  const candidates = [];
  if (ver) for (let n = Number(ver[2]) + 1; n < Number(ver[2]) + 50; n++) candidates.push(`${ver[1]}${n}${ver[3]}`);
  else {
    base = base.replace(/_\d+$/, '');
    for (let n = 2; n < 50; n++) candidates.push(`${base}_${n}`);
  }
  return candidates.find((c) => !taken(c)) || '';
}
