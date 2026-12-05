// The shell on every page: the five destinations (Listen, Play, Compare, Tune with its steps, Library with its sections),
// the status strip (input, profile, EQ, volume, connection) that turns red with a way out while setup mode mutes the
// unit, and the Undo toast after any EQ or profile write. It replaces the page's own header.bar, keeping the page's
// #conn (its script writes there) as the connection chip.

import { $, cleanError, request, toast } from './ds.js';
import { displayName, eqStatus, fmtDb, fmtWhen, sourceName } from './format.js';
import { STEPS, SESSION_KEY, stepStatus } from './measlib.js';
import { noteSnapshot } from './gwclock.js';
import { guardWrites, offClasses, summary } from './writes.js';
import { RESTORE_KEY, clearRestore, heldPoint, isLive, putBack, putBackPoint, readRestore, releasePoint, restoreText, unitMatches } from './restore.js';

const ICONS = {
  listen: '<path d="M11 5L6 9H3v6h3l5 4z"/><path d="M15.5 8.5a5 5 0 0 1 0 7M18.5 5.5a9 9 0 0 1 0 13"/>',
  play: '<circle cx="12" cy="12" r="9"/><path d="M10 8.5v7l5.5-3.5z"/>',
  compare: '<path d="M7 4v16M17 4v16M4 8h6M14 14h6"/>',
  tune: '<path d="M3 12h3l3-7 4 14 3-7h5"/>',
  library: '<path d="M4 5h6v14H4zM14 5h6v14h-6z"/>',
};
const DESTS = [
  { id: 'listen', label: 'Listen', href: './', elId: 'listen-link' },
  { id: 'play', label: 'Play', href: 'play.html', elId: 'play-link' }, // the gateway as a network player
  { id: 'compare', label: 'Compare', href: 'compare.html', elId: 'compare-link' },
  { id: 'tune', label: 'Tune', href: 'measure.html', elId: 'tune-link' },
  { id: 'library', label: 'Library', href: 'library.html', elId: 'library-link' },
];
// Library: what was done (Runs), what was measured, and what shapes the sound and is stored (Sound & unit, which
// replaced System and Manage).
const SECTIONS = [
  { id: 'runs', label: 'Runs', href: 'runs.html' },
  { id: 'measurements', label: 'Measurements', href: 'library.html' },
  { id: 'sound', label: 'Sound & unit', href: 'sound.html' },
];

/** Where this page sits in the new layout: {dest, step?, section?}. */
export function placeOf(loc = location) {
  const file = loc.pathname.split('/').pop() || 'index.html';
  switch (file) {
    case 'index.html': case 'live.html': return { dest: 'listen' };
    case 'play.html': return { dest: 'play' };
    case 'compare.html': return { dest: 'compare' };
    // The wizard is Speaker or Room once that is chosen (?job=, then setTuneStep as the viewer chooses).
    case 'measure.html': return { dest: 'tune', step: { speaker: 1, room: 2 }[new URLSearchParams(loc.search).get('job')] };
    // The correction editor corrects the room at the seat with ?mode=room: step 2, as Room EQ.
    case 'correction.html': return { dest: 'tune', step: new URLSearchParams(loc.search).get('mode') === 'room' ? 2 : 1 };
    case 'roomeq.html': return { dest: 'tune', step: 2 };
    case 'validate.html': return { dest: 'tune', step: 3 };
    case 'library.html': return { dest: 'library', section: 'measurements' };
    case 'runs.html': case 'sessions.html': return { dest: 'library', section: 'runs' };
    case 'sound.html': case 'system.html': case 'manage.html': return { dest: 'library', section: 'sound' };
    default: return { dest: '' };
  }
}

let state = null;
let sets = [];
let measured = null; // GET /api/measure on Tune pages
let session = null; // the Measure page's session in progress (localStorage SESSION_KEY), for the Room step
let volumeKnown = false; // the snapshot carries a zero volume until the gateway has read the unit
let stepsDrawn = ''; // the step metadata last drawn, to bring the current step into view when it changes
const setsListeners = new Set();

export const shellState = () => state;
export const shellSets = () => sets;
export function onSets(fn) { setsListeners.add(fn); fn(sets); return () => setsListeners.delete(fn); }
export async function reloadSets() {
  const { data } = await request('GET', '/api/peq/sets');
  sets = data?.sets || [];
  for (const fn of setsListeners) fn(sets);
  render();
}

function el(tag, attrs = {}, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else if (k === 'html') e.innerHTML = v;
    else e.setAttribute(k, v === true ? '' : v);
  }
  e.append(...kids.filter(Boolean));
  return e;
}
const icon = (paths, size = 22) => `<svg width="${size}" height="${size}" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true">${paths}</svg>`;

function chip(cls, label) {
  const c = el('span', { class: `chip ${cls}` });
  if (label) c.append(label + ' ');
  c.append(el('strong'));
  return c;
}

let ownConn = false;

function build() {
  if (document.querySelector('header.shell')) return;
  const place = placeOf();
  const old = document.querySelector('header.bar');
  let conn = document.getElementById('conn');
  if (!conn) {
    ownConn = true;
    conn = el('p', { id: 'conn' }, el('span', { id: 'conn-text', text: 'Connecting' }));
  }
  conn.classList.remove('conn');
  conn.classList.add('chip', 'conn');
  conn.prepend(el('span', { class: 'conn-dot', 'aria-hidden': 'true' }));

  const nav = el('nav', { class: 'main-nav', 'aria-label': 'Main' });
  for (const d of DESTS) {
    const a = el('a', { href: d.href, id: d.elId, 'data-dest': d.id, 'aria-current': d.id === place.dest ? 'page' : undefined, html: icon(ICONS[d.id]) });
    a.append(d.label);
    nav.append(a);
  }
  const strip = el('div', { class: 'status-strip', role: 'group', 'aria-label': 'What the unit is doing' },
    chip('src', 'In'), chip('prof', 'Profile'), chip('eq', 'EQ'), el('span', { class: 'chip vol' }), el('span', { class: 'chip writes', hidden: true }), conn);
  const row = el('div', { class: 'shell-row' },
    el('a', { class: 'brand', href: './', html: '<b>odx</b>' }), nav, strip);
  const header = el('header', { class: 'shell', 'data-setup': 'false' }, row);

  const banner = el('div', { class: 'setup-banner', role: 'status', hidden: true },
    el('div', { class: 'shell-row' },
      el('span', { html: '<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="var(--danger-text)" stroke-width="2" aria-hidden="true"><path d="M11 5L6 9H3v6h3l5 4z"/><path d="M16 9l5 6M21 9l-5 6"/></svg>' }),
      el('p', { html: '<strong>Setup mode is on.</strong> Music is muted and the unit plays test sweeps only.' }),
      el('button', { type: 'button', class: 'btn danger small', id: 'setup-off', 'data-writes': 'measure', text: 'Turn off setup mode' })));
  header.append(banner);

  if (place.dest === 'tune') {
    // Tabs, like Library's sections: each is a page of its own. Order says what to do first; nothing else does.
    const ol = el('div', { class: 'tune-tabs' });
    for (const s of STEPS) {
      ol.append(el('a', { class: 'tune-tab', href: s.href, 'data-tab': String(s.n), 'aria-current': s.n === place.step ? 'page' : undefined },
        el('span', { class: 'tab-label', text: s.label }), el('span', { class: 'tab-meta' })));
    }
    header.append(el('nav', { class: 'subnav', 'aria-label': 'Tune' }, el('div', { class: 'shell-row' }, ol)));
  } else if (place.dest === 'library') {
    const secs = el('div', { class: 'sections' });
    for (const s of SECTIONS) secs.append(el('a', { href: s.href, 'data-section': s.id, 'aria-current': s.id === place.section ? 'page' : undefined, text: s.label }));
    header.append(el('nav', { class: 'subnav', 'aria-label': 'Library' }, el('div', { class: 'shell-row' }, secs)));
  }

  if (old) old.replaceWith(header);
  else document.body.prepend(header);
  showCurrentStep(header);
  document.fonts?.ready.then(() => showCurrentStep(header)); // the row's width changes once Inter has loaded
  $('#setup-off').addEventListener('click', turnOffSetup);
}

// On a narrow screen the steps scroll sideways: bring the current one into view (the row only, never the page).
function showCurrentStep(header) {
  const cur = header.querySelector('.tune-tab[aria-current="page"]');
  const row = cur?.closest('.shell-row');
  if (!cur || !row || row.scrollWidth <= row.clientWidth) return;
  row.scrollLeft = Math.max(0, cur.offsetLeft - row.offsetLeft - 16);
}

async function turnOffSetup() {
  const b = $('#setup-off');
  b.disabled = true;
  b.textContent = 'Turning off…';
  const r = await request('POST', '/api/setup', { on: false });
  b.disabled = false;
  b.textContent = 'Turn off setup mode';
  if (r.error) toast(`Setup mode is still on: ${r.error}`, { key: 'setup' });
}

function setChip(sel, text, title) {
  const c = document.querySelector(`header.shell .chip.${sel}`);
  if (!c) return;
  const s = c.querySelector('strong') || c;
  s.textContent = text;
  if (title) c.title = title;
}

function render() {
  const header = document.querySelector('header.shell');
  if (!header || !state) return;
  const online = Boolean(state.connected);
  document.body.dataset.online = String(online);
  if (ownConn) $('#conn-text').textContent = online ? 'Connected' : 'Not connected';
  const setup = state.source === 'setup';
  header.dataset.setup = String(setup);
  header.querySelector('.setup-banner').hidden = !setup;
  setChip('src', sourceName(state, state.source));
  const eq = eqStatus(state, sets);
  if (state.blind) {
    setChip('prof', 'Hidden (blind test)');
    setChip('eq', 'Hidden');
  } else {
    // During a filter audition the unit's bypass is the gateway's: say that, not "bypassed".
    const aud = state.audition;
    const prof = aud && aud.state === 'running' ? ` · audition, ${aud.playing === 'candidate' ? 'B' : 'A'}` : aud ? ' · audition' : state.bypassed ? ' (bypassed)' : '';
    setChip('prof', (displayName(state.profile) || '–') + prof);
    setChip('eq', eq.text, eq.details || eq.text);
  }
  if (online) volumeKnown = true;
  const vol = header.querySelector('.chip.vol');
  vol.textContent = !volumeKnown ? '– dB' : state.muted ? 'Muted' : `${fmtDb(state.volumeDb)} dB`;
  vol.title = online ? '' : 'Last known: the unit is not connected';
  vol.style.opacity = online ? '' : '0.6';
  const w = summary(offClasses(state));
  const wc = header.querySelector('.chip.writes');
  wc.hidden = !w;
  wc.textContent = w ? w.text : '';
  wc.title = w ? w.title : '';
  renderSteps(eq);
}

function renderSteps(eq) {
  if (!document.querySelector('.tune-tabs')) return;
  const status = stepStatus({ measurements: measured?.measurements || [], state, eq, session });
  status.forEach((st, i) => {
    const a = document.querySelector(`.tune-tab[data-tab="${i + 1}"]`);
    if (!a) return;
    a.querySelector('.tab-meta').textContent = st.text;
    a.dataset.done = String(st.done);
  });
  const drawn = document.querySelector('.tune-tabs').textContent;
  if (drawn !== stepsDrawn) { stepsDrawn = drawn; showCurrentStep(document.querySelector('header.shell')); }
}

/** Marks Tune step n as the current one (none for a falsy n): the wizard's job once it is chosen. */
export function setTuneStep(n) {
  for (const a of document.querySelectorAll('.tune-tabs .tune-tab')) {
    if (Number(a.dataset.tab) === n) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
  const header = document.querySelector('header.shell');
  if (header && n) showCurrentStep(header);
}

function readSession() {
  try { session = JSON.parse(localStorage.getItem(SESSION_KEY) || 'null'); } catch { session = null; }
}

/** Reads the stored measurements again for the Tune steps (a page calls it after it stored or removed one). */
export async function refreshSteps() {
  readSession();
  if (placeOf().dest === 'tune') await loadMeasured();
  else render();
}

// An undo snapshot is offered when it differs from the one in the previous snapshot (never the one there when the
// page loaded). Its ID and time together, as a restarted gateway counts IDs from 1 again.
const undoKey = (u) => (u ? `${u.id}@${u.at}` : '');

let undoOffer = null; // the Undo toast on screen

function onState(next) {
  const first = state === null;
  const prev = undoKey(state?.undo);
  state = next;
  noteSnapshot(state);
  guardWrites(state);
  if (!first && state.undo && undoKey(state.undo) !== prev) offerUndo(state.undo);
  // The step is gone (undone elsewhere, or dropped by a run that tried EQs): its offer goes with it.
  if (!state.undo && undoOffer) { undoOffer.close(); undoOffer = null; }
  render();
  renderRestore();
}

// ---- an interrupted measurement run (restore.js) --------------------------------------------------------------------
//
// The gateway holds what the unit had before a run's first write (its restore point), and every snapshot says whether
// one is pending: restorePoint {id, reason, at, matches, live}. One that is not back (matches false) and whose run is
// not heard from (live false) is offered here, on every Tune and Listen page, with no bookkeeping in the page: Put it
// back is one request the gateway carries out, Keep what plays releases the point. Only a gateway without restore
// points leaves the page its own record (localStorage), offered the same way.

const offersRestore = () => ['tune', 'listen'].includes(placeOf().dest);
let restoreBusy = false;
let pointInfo = null; // GET /api/restore-point for the point on offer: what the unit had, in full
let pointAsked = ''; // the id it was asked for

/** The gateway's restore point to offer: pending, not back, its run silent, and not the run in this very page. */
function offeredPoint() {
  const rp = state && !state.blind ? state.restorePoint : null;
  if (!rp || rp.matches || rp.live) return null;
  const mine = heldPoint();
  return mine && mine.id === rp.id ? null : rp;
}

function buildRestore() {
  if (!offersRestore() || document.getElementById('restore-banner')) return;
  // The pending-decision panel's pattern (measure.html #pending): what happened, what plays, the two ways on.
  const box = el('div', { id: 'restore-banner', class: 'review restore-banner', role: 'status', hidden: true },
    el('h3', { text: 'A measurement run was interrupted: what the unit played before is not back.' }),
    el('p', { id: 'restore-text' }),
    el('p', { id: 'restore-error', class: 'error', role: 'alert', hidden: true }),
    el('div', { class: 'review-actions' },
      el('button', { type: 'button', class: 'btn primary', id: 'restore-put', text: 'Put it back' }),
      el('button', { type: 'button', class: 'btn', id: 'restore-keep', text: 'Keep what plays' })));
  const column = document.querySelector('main.page');
  if (column) column.prepend(box);
  else document.querySelector('header.shell').after(box);
  $('#restore-put').addEventListener('click', async () => {
    if (restoreBusy) return;
    const rp = offeredPoint();
    const rec = rp ? null : readRestore();
    if (!rp && !rec) return;
    restoreBusy = true;
    $('#restore-put').disabled = true;
    $('#restore-error').hidden = true;
    try {
      if (rp) {
        // One request: the gateway selects the profile, sets the bypass, writes each EQ, drops the undo step the
        // run left, and says which step failed (it then keeps the point, and this offer stays).
        const r = await putBackPoint(request, rp.id);
        if (r.failed.length) throw new Error(r.failed.join('; '));
        if (r.restored) toast('What the unit played before is back.', { key: 'restore' });
      } else {
        await putBack(rec, request);
        clearRestore();
        const r = await request('POST', '/api/undo/drop', {}); // the step left holds an EQ the run tried
        toast(r.error ? `The EQ from before is back. The Undo step the run left could not be cleared: ${r.error}` : 'The EQ from before is back.', { key: 'restore' });
      }
    } catch (e) {
      $('#restore-error').textContent = `Not put back: ${cleanError(e.message)}`;
      $('#restore-error').hidden = false;
    } finally {
      restoreBusy = false;
      $('#restore-put').disabled = false;
      renderRestore();
    }
  });
  $('#restore-keep').addEventListener('click', async () => {
    const rp = offeredPoint();
    if (rp) {
      const r = await releasePoint(request, rp.id); // nothing is written to the unit
      if (r.error) {
        $('#restore-error').textContent = `Not released: ${r.error}`;
        $('#restore-error').hidden = false;
        return;
      }
    } else clearRestore();
    toast('Kept what plays.', { key: 'restore' });
    renderRestore();
  });
}

/**
 * Offers the way back: while the snapshot shows a restore point that is not back and whose run went silent; or, with
 * a gateway that holds none, while the page's own record says the unit had something else and no run keeps it fresh.
 */
function renderRestore() {
  const box = document.getElementById('restore-banner');
  if (!box || !state || restoreBusy) return;
  const playingNow = () => (state.blind ? 'what plays is hidden by a blind test' : `now: ${displayName(state.profile)}${state.bypassed ? ' (bypassed)' : ''}, EQ ${eqStatus(state, sets).text}`);
  const rp = offeredPoint();
  if (rp) {
    if (pointAsked !== rp.id) { // what it holds, read once per point
      pointAsked = rp.id;
      pointInfo = null;
      $('#restore-error').hidden = true;
      request('GET', '/api/restore-point').then((r) => {
        if (r.error || !r.data || r.data.id !== pointAsked) return;
        pointInfo = r.data;
        renderRestore();
      });
    }
    $('#restore-put').dataset.writes = 'measure'; // one request: the gateway puts its point back
    const had = pointInfo && pointInfo.id === rp.id ? `The unit had ${restoreText({ base: { ...pointInfo, set: pointInfo.eqSet } })}; ` : '';
    const now = playingNow();
    $('#restore-text').textContent = `${had}${had ? now : now[0].toUpperCase() + now.slice(1)}. The run began ${fmtWhen(rp.at)}.`;
    box.hidden = false;
    return;
  }
  if (state.restorePoint || state.blind) { // the gateway holds one that needs no offer now (back already, or its run is at work)
    box.hidden = true;
    $('#restore-error').hidden = true;
    if (!state.restorePoint) pointAsked = '';
    return;
  }
  pointAsked = '';
  const rec = readRestore();
  // A run mid-way (here or in another tab) keeps its record fresh: it is not interrupted.
  let show = !!(rec && rec.base && !isLive(rec));
  if (show && unitMatches(rec, state)) {
    // All of it is back already (sent as the run's page went away, or by hand): the record goes, and with it the
    // undo step the run left, which holds an EQ it tried.
    clearRestore();
    request('POST', '/api/undo/drop', {});
    show = false;
  }
  box.hidden = !show;
  if (!show) { $('#restore-error').hidden = true; return; }
  $('#restore-put').dataset.writes = 'tone profile'; // the page's own record: it writes the EQ and selects the profile
  $('#restore-text').textContent = `The unit had ${restoreText(rec)}; ${playingNow()}. The run began ${fmtWhen(rec.at)}.`;
}

/** The Undo toast for a snapshot the gateway just took. */
function offerUndo(u) {
  undoOffer = toast(`${u.what}.`, {
    key: 'undo', action: 'Undo', actionWrites: 'tone', timeout: 12000,
    onAction: async () => {
      const r = await request('POST', '/api/undo', {});
      if (r.error) { toast(`Not undone: ${r.error}`, { key: 'undo' }); return; }
      const bands = u.eqOff ? 'its EQ off' : `${u.bands} EQ band${u.bands === 1 ? '' : 's'}`;
      toast(`Undone: back to ${displayName(u.profile)}${u.bypassed ? ' (bypassed)' : ''} with ${bands}.`, { key: 'undo', timeout: 6000 });
    },
  });
}

async function loadMeasured() {
  const { data } = await request('GET', '/api/measure');
  measured = data;
  render();
}

function start() {
  build();
  const events = new EventSource('/api/events');
  events.addEventListener('state', (e) => onState(JSON.parse(e.data)));
  events.addEventListener('error', () => {
    if (state) { state = { ...state, connected: false }; render(); }
  });
  reloadSets();
  readSession();
  if (placeOf().dest === 'tune') loadMeasured();
  buildRestore();
  if (offersRestore()) setInterval(renderRestore, 2000); // a record stops being kept fresh without any event
  // The Measure page keeps its session in progress here; another tab's change arrives as a storage event.
  window.addEventListener('storage', (e) => {
    if (e.key === SESSION_KEY) { readSession(); render(); }
    if (e.key === RESTORE_KEY) renderRestore();
  });
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState !== 'visible') return;
    reloadSets();
    readSession();
    if (placeOf().dest === 'tune') loadMeasured();
  });
}

if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', start);
else start();
