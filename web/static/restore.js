// The way back from a measurement run. A run that writes the unit's EQ or profile (Tune's Auto, Validate's "Pick
// another", Speaker Auto) first has the GATEWAY record what the unit has: its restore point (the last part of this
// file; docs/DESIGN.md, "The restore point"). The gateway puts all of it back in one request, which is also all a
// page can send as it goes away, and by itself when the run is not heard from any more; every page's banner
// (shell.js) is drawn from the snapshot's restorePoint.
//
// What follows first is the fallback for a gateway that does not offer restore points (it answers 404): the page
// records what the unit had itself, in localStorage: page memory dies with the tab, a reload or a phone
// that sleeps, and the trial EQ would stay on the unit. The record is cleared only once the unit holds what it had
// again, or the listener chose to keep what plays. While the run lives it keeps the record fresh (beat); as the page
// goes away mid-run the restore is sent with keepalive; and any Tune or Listen page that finds a record no run keeps
// fresh offers "Put it back" (shell.js), through the same plan, with its errors shown.
//
// The record: {run, kind: auto|validate, at, beat, base: {profile, bypassed, eqOff, bands|null, set}, picked?:
// {profile, eqOff, bands|null}}. base is what the unit had; picked is the other profile a validation switched to, with
// that profile's own EQ (the unit keeps EQ per profile, so it is put back before the profile is). bands is null for an
// EQ that was off and whose bands were never seen.

import { cleanError } from './ds.js';
import { displayName, plural, sameBands } from './format.js';

let leaving = null; // the keepalive writes of a page that went away mid-run, while they are under way

export const RESTORE_KEY = 'odx.tune.restore';
export const BEAT_MS = 2000; // how often a living run refreshes its record
// A record older than this has no run behind it. A browser slows a hidden tab's timers to one a minute, and a run
// with the gateway's mic goes on in a hidden tab, so the window is longer than that; a page that goes away or a run
// that ends without its put-back zeroes the beat, and is offered at once.
export const STALE_MS = 90000;

export function readRestore() {
  try { return JSON.parse(globalThis.localStorage?.getItem(RESTORE_KEY) || 'null'); } catch { return null; }
}
export function writeRestore(rec) {
  try { globalThis.localStorage?.setItem(RESTORE_KEY, JSON.stringify(rec)); } catch { /* no storage: the run still puts back at its end */ }
}
export function clearRestore() {
  try { globalThis.localStorage?.removeItem(RESTORE_KEY); } catch { /* no storage */ }
}

/** Whether a run still keeps the record fresh (it is not interrupted). */
export const isLive = (rec, now = Date.now()) => !!(rec && rec.beat && now - rec.beat < STALE_MS);

const copy = (bands) => (bands || []).map((b) => ({ ...b }));

/** The writes that bring a profile's EQ from what the snapshot shows to want ({eqOff, bands|null}). */
function eqPlan(want, state, force) {
  const on = !state.peqOff;
  const put = { method: 'PUT', path: '/api/peq', body: { bands: copy(want.bands) }, text: plural((want.bands || []).length, 'EQ band') };
  if (want.eqOff) {
    if (!on) return [];
    const known = Array.isArray(want.bands);
    return [...(known && (force || !sameBands(state.peq || [], want.bands)) ? [put] : []), { method: 'POST', path: '/api/peq/off', body: {}, text: 'the EQ off' }];
  }
  if (force) return [put];
  // Off: its bands are kept aside by the gateway and come back with "on"; the next read says whether they are the ones.
  if (!on) return [{ method: 'POST', path: '/api/peq/on', body: {}, text: 'the EQ on' }];
  return sameBands(state.peq || [], want.bands || []) ? [] : [put];
}

/**
 * The writes, in order, that take the unit from what the snapshot shows back to the record: [{method, path, body,
 * text}], empty when it is there already. force writes the EQ whatever the snapshot says (the page is going away, or
 * the gateway could not re-read the unit's EQ).
 */
export function restorePlan(rec, state, { force = false } = {}) {
  const base = rec.base;
  const picked = rec.picked;
  const s = state || {};
  if (s.profile === base.profile && !!s.bypassed === !!base.bypassed) {
    // Back on the profile from before, but the picked one still holds the EQ the run put on it: over to it first
    // (the next read then plans its EQ and the way back here).
    if (picked && picked.changed) return [{ method: 'POST', path: '/api/profile', body: { name: picked.profile, bypass: false }, text: `profile ${picked.profile}, to put its own EQ back` }];
    return eqPlan(base, s, force);
  }
  const steps = [];
  const onPicked = picked && s.profile === picked.profile && !s.bypassed;
  if (onPicked) steps.push(...eqPlan(picked, s, force));
  steps.push({ method: 'POST', path: '/api/profile', body: { name: base.profile, bypass: !!base.bypassed }, text: `profile ${base.profile}`, settles: onPicked });
  return steps;
}

/** Whether the snapshot shows the unit holding what the record says. False when that cannot be told. */
export function unitMatches(rec, state) {
  if (!rec || !rec.base || !state || state.blind || state.peqStale) return false;
  return restorePlan(rec, state).length === 0;
}

/**
 * Puts the unit back as the record says: reads the unit, writes the plan, and reads again until nothing is left (a
 * profile brings its own EQ, an EQ turned on brings the bands kept aside: only the next read says what they are).
 * request(method, path, body) → {data} or {error}. Throws with the step and the gateway's reason; on success the
 * record is forgotten.
 */
export async function putBack(rec, request) {
  // A page that went away mid-run and lives on: its keepalive writes are let through first, so that no write here
  // lands between them (bands meant for one profile must never reach another).
  if (leaving) { await leaving; leaving = null; }
  for (let pass = 0; pass < 6; pass++) {
    const r = await request('GET', '/api/state');
    if (r.error) throw new Error(r.error);
    const s = r.data || {};
    if (s.blind) throw new Error('a blind comparison is running: end it first, then put the EQ back');
    const steps = restorePlan(rec, s, { force: !!s.peqStale });
    if (!steps.length) {
      const now = readRestore();
      if (now && now.run === rec.run) clearRestore();
      return;
    }
    for (const st of steps) {
      const w = await request(st.method, st.path, st.body);
      if (w.error) throw new Error(`${st.text}: ${w.error}`);
      if (st.settles && rec.picked && rec.picked.changed) { // the picked profile was left with its own EQ
        rec.picked.changed = false;
        const now = readRestore();
        if (now && now.run === rec.run) writeRestore({ ...now, picked: rec.picked });
      }
    }
  }
  throw new Error('the unit still does not hold what it had after writing it');
}

/** What the record says the unit had, in words. */
export function restoreText(rec) {
  const b = rec.base;
  const eq = b.eqOff ? 'its EQ off' : b.set ? `the EQ set "${b.set}"` : plural((b.bands || []).length, 'EQ band');
  return `${displayName(b.profile)}${b.bypassed ? ' (bypassed)' : ''} with ${eq}`;
}

// ---- the run in this page ------------------------------------------------------------------------------------------

let active = null; // {rec, unit(), stop(), timer}

function beat() {
  if (!active) return;
  active.rec.beat = Date.now();
  writeRestore(active.rec);
}

/** A run is about to write: keeps rec, refreshes it while the run lives, and arms the restore for a page going away. */
export function beginRestore(rec, { unit, stop } = {}) {
  endRestore({ clear: false });
  active = { rec, unit, stop, timer: null };
  beat();
  if (typeof window === 'undefined') return;
  active.timer = setInterval(beat, BEAT_MS);
  window.addEventListener('pagehide', onPageHide);
}

/** The run in this page is alive (it just began a step or a sweep): its record is fresh, whatever the timers do. */
export function touchRestore() { beat(); }

/** More is known about what to put back (the picked profile's own EQ, bands that came back with "on"). */
export function updateRestore(change) {
  if (!active) return;
  change(active.rec);
  beat();
}

/** The run ended. clear: the unit holds what it had (or the run's result is the listener's to decide). */
export function endRestore({ clear }) {
  if (!active) return;
  clearInterval(active.timer);
  if (typeof window !== 'undefined') window.removeEventListener('pagehide', onPageHide);
  if (clear) clearRestore();
  else { active.rec.beat = 0; writeRestore(active.rec); } // nobody keeps it fresh: the next page offers it at once
  active = null;
}

/** The record of the run in this page, if one is mid-way. */
export const activeRestore = () => (active ? active.rec : null);

// The page goes away mid-run: the run is stopped and the restore sent with keepalive, each step after the one before
// it was answered. A browser lets the first outlive the page; the later ones go only if the page lives on (hidden, not
// closed), since nothing here can wait for an answer once it is gone. Auto's way back is one write. The record
// stays, no longer fresh: the next page reads the unit, forgets the record if all of it is back (and drops the undo
// step the run left), and offers what is left if not.
function onPageHide() {
  if (!active) return;
  const { rec, unit, stop } = active;
  clearInterval(active.timer);
  rec.beat = 0;
  writeRestore(rec);
  try { stop?.(); } catch { /* the run is going away anyway */ }
  const steps = restorePlan(rec, (unit && unit()) || {}, { force: true });
  let chain = Promise.resolve(true);
  for (const st of steps) {
    chain = chain.then((ok) => ok && fetch(st.path, {
      method: st.method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(st.body), keepalive: true,
    }).then((res) => res.ok, () => false));
  }
  leaving = chain;
}

// ---- the gateway's restore point ------------------------------------------------------------------------------------

/** The header a run's requests carry its id in, once the gateway holds its restore point. */
export const RUN_HEADER = 'X-Odx-Run';
/** How often a living run tells the gateway so, whatever it is waiting for (the gateway's idle limit is minutes). */
export const TOUCH_MS = 20000;

let held = null; // the restore point of the run in this page: {id, run, request, stop, timer, restoring}
let refusal = ''; // why the gateway refused the last touch (touchPoint)

/** The restore point the run in this page holds, if one is mid-way: {id, run}. */
export const heldPoint = () => (held ? { id: held.id, run: held.run } : null);

/**
 * Asks the gateway to record what the unit has, for run (reason: auto | validate | speaker), before the run's first
 * write. Returns the point ({id, profile, bypassed, eqOff, bands, eqSet, …}); null when the gateway offers no restore
 * points (404: the caller falls back to the page's own record). Throws with the gateway's reason otherwise. A point
 * an earlier run left that the unit already matches holds nothing to put back: it is released and the run takes its
 * own; one that is not back is the listener's to decide (the banner), and stops this run.
 */
export async function takePoint(request, reason, run) {
  const ask = () => request('POST', '/api/restore-point', { reason, run });
  let r = await ask();
  if (r.error && r.status === 409) {
    const cur = await request('GET', '/api/restore-point');
    const old = (!cur.error && cur.data) || null;
    if (old && old.id && !old.live) {
      if (!old.matches) throw new Error('an earlier measurement run was interrupted and what the unit had is not back: put it back or keep what plays first (the notice at the top of the page)');
      const rel = await request('POST', '/api/restore-point/release', { id: old.id });
      if (!rel.error) r = await ask();
    } else if (old && old.id) {
      throw new Error('another measurement run is at work on the unit (in another tab or on another device): wait for it to end');
    }
  }
  if (r.error) {
    // No such route: 404, or 405 from a gateway whose only match for the path is the pages' "GET /".
    if (r.status === 404 || r.status === 405) return null;
    throw new Error(r.error);
  }
  return r.data && r.data.id ? r.data : null;
}

/**
 * The run in this page holds point: the gateway is told the run lives every TOUCH_MS, and as the page goes away the
 * run is stopped (stop) and the restore sent with keepalive: one request, the gateway does the rest.
 */
export function holdPoint(point, request, stop) {
  dropPoint();
  held = { id: point.id, run: point.run, request, stop, timer: null };
  if (typeof window === 'undefined') return;
  held.timer = setInterval(() => { if (held) held.request('POST', '/api/restore-point/touch', { id: held.id }); }, TOUCH_MS);
  window.addEventListener('pagehide', onPointHide);
}

/** The run in this page no longer holds a point (it was put back, released, or is the gateway's to offer now). */
export function dropPoint() {
  if (!held) return;
  clearInterval(held.timer);
  if (typeof window !== 'undefined') window.removeEventListener('pagehide', onPointHide);
  held = null;
}

/**
 * Tells the gateway the run lives. False when the run must stop: its point is gone (put back by the gateway or
 * another page, or released), or the gateway found the unit changed by somebody else (the point is then disturbed:
 * the gateway keeps it and puts nothing back by itself). pointRefusal() has the gateway's reason.
 */
export async function touchPoint() {
  refusal = '';
  if (!held) return true;
  const r = await held.request('POST', '/api/restore-point/touch', { id: held.id });
  if (!(r.error && r.status === 409)) return true;
  refusal = r.error;
  return false;
}

/** Why the gateway refused the last touch, in its words; '' when it did not. */
export const pointRefusal = () => refusal;

/**
 * Has the gateway put the point back: ONE request; the gateway selects the profile, sets the bypass and writes each
 * EQ itself, and reports every step. Returns {restored, gone, failed}: failed lists what could not be put back
 * ("step: reason"; the gateway then keeps the point), gone says no such point was pending any more.
 *
 * When the run in this page asks for its own point (its end, or its page going away) the request names the run:
 * nobody asked for that by hand, so the gateway first checks that the unit still holds what the run left, and puts
 * nothing back over somebody else's choice (failed then says so, and the banner offers the point). A person's
 * request (the banner) names no run and is done whatever plays.
 */
export function putBackPoint(request, id) {
  // The run in this page and the page going away may both ask (a stop, then the tab closing; a take cut off by the
  // unload, then pagehide): the request is sent once, and both get its answer.
  if (held && held.id === id) {
    if (!held.restoring) held.restoring = sendRestore(request, id, held.run);
    return held.restoring;
  }
  return sendRestore(request, id);
}

// Sent with keepalive, always: whenever the page goes, before or after this, the request outlives it. The gateway
// finishes the restore whether or not anyone hears the answer.
async function sendRestore(request, id, run) {
  const r = await request('POST', '/api/restore-point/restore', { ...(id ? { id } : {}), ...(run ? { run } : {}) }, { keepalive: true });
  if (r.error) return { restored: false, gone: false, failed: [r.error] };
  const d = r.data || {};
  const failed = (d.steps || []).filter((st) => !st.ok).map((st) => `${st.what}: ${cleanError(st.error || 'not done')}`);
  if (!d.restored && d.pending && !failed.length) failed.push('not all of it could be put back');
  return { restored: !!d.restored, gone: !d.restored && !d.pending, failed };
}

/** Has the gateway forget the point without a write: the listener keeps what plays. → {data} or {error}. */
export const releasePoint = (request, id) => request('POST', '/api/restore-point/release', id ? { id } : {});

function onPointHide() {
  if (!held) return;
  const { id, stop, request } = held;
  clearInterval(held.timer);
  // The one request a browser lets outlive the page (unless the run's own put-back is on its way already). Should
  // the page live on after all, the run it stopped gets this answer as its put-back's. The gateway's watchdog is
  // the net under it.
  putBackPoint(request, id);
  try { stop?.(); } catch { /* the run is going away anyway */ }
}
