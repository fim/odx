// Library › Sound & unit: one inventory of what shapes the sound and what is stored, on the unit and on this gateway
// (it replaced System and Manage) — correction profiles, EQ sets, the bands on the unit, the outputs, input names,
// measurement groups, microphone calibrations, favourites and notes (orphans included), archived measurements, the
// unit's details and where the gateway keeps it all.
//
// Nothing changes what plays in one click: every Play, the bypass and the EQ switch show a review of what changes
// (the profile it goes to, the bands that change against the unit's, bandDiff) and write only when confirmed; band
// edits are a draft until reviewed and sent; the outputs stay locked until unlocked. The shell's Undo toast follows
// every EQ or profile write. Destructive actions ask first (confirmDialog).

import { $, request, toast, confirmDialog, overflowMenu } from './ds.js';
import { bandDiff, displayName, eqStatus, fmtDb, fmtHz, fmtWhen, sameBands, setDetails, setLabel, setWhen, SOURCES, plural } from './format.js';
import { loadPrefs, onPrefs, watchRev, isFav, setFav, renameSource, prefsNow, prefsError, notesOf, notesPanel } from './prefs.js';
import { onSets, reloadSets } from './shell.js';
import { pick, labelOf, takeNumbers, sideName, OUTPUTS } from './measlib.js';
import { startMeters } from './meters.js';

let snap = null; // the last /api/state snapshot
let sets = [];
let setsError = ''; // why the gateway could not list the sets
let groups = null; // GET /api/measure-groups
let measurements = null; // GET /api/measure
let cals = null; // GET /api/mic/cal
let info = null; // GET /api/info
let tls = null; // GET /api/tls
let editing = null; // {kind, name}: the row being renamed inline, or a group whose members are open
let draft = null; // the group editor's {left, right} while open
const outputsOf = new Map(); // profile name → the outputs its filter drives ([…]), or {error}
let notesFor = { profile: null, eqset: null }; // the item each notes panel shows; null: what plays
let bandsDraft = null; // the bands being edited, while Edit bands is on
let editOutputs = false;
let busy = false; // one write at a time: a double tap must not send two

// ---- small DOM helpers ------------------------------------------------------------------------------------------

function el(tag, attrs = {}, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? '' : v);
  }
  e.append(...kids.filter((k) => k !== null && k !== undefined && k !== false));
  return e;
}
const badge = (cls, text) => el('span', { class: `badge ${cls}`, text });
const btn = (text, onclick, cls = 'btn small', attrs = {}) => el('button', { type: 'button', class: cls, text, onclick, ...attrs });

/** A row: the item's name and what is known about it, then its actions. */
function row({ key, name, meta = [], badges = [], actions = [], fav }) {
  const head = el('div', { class: 'row-name' });
  if (fav) head.append(fav);
  head.append(el('span', { class: 'row-title', text: name }), ...badges);
  return el('li', { class: 'row', 'data-key': key },
    el('div', { class: 'row-main' }, head, meta.length ? el('p', { class: 'row-meta', text: meta.filter(Boolean).join(' · ') }) : null),
    el('div', { class: 'row-actions' }, ...actions));
}

/** The favourite toggle: a star with aria-pressed. */
function favButton(kind, name, label) {
  const on = isFav(kind, name);
  return el('button', {
    type: 'button', class: 'fav', 'aria-pressed': String(on), 'aria-label': `Favourite ${label}`, title: on ? 'Favourite: listed first everywhere' : 'Mark as a favourite', text: '★',
    onclick: async () => { const err = await setFav(kind, name, !on); if (err) toast(err); },
  });
}

/** An overflow ("More") button with its menu. */
function more(label, items) {
  const b = el('button', { type: 'button', class: 'btn quiet small more', 'aria-label': `More for ${label}`, text: '⋯' });
  overflowMenu(b, items);
  return el('span', { class: 'menu-wrap' }, b);
}

/** An inline rename: a field and Save/Cancel in place of the row's actions. Resolves via save(name) → error|''. */
function renameForm(current, label, save) {
  const input = el('input', { class: 'inp', type: 'text', value: current, 'aria-label': `New name for ${label}`, autocomplete: 'off', spellcheck: 'false' });
  const status = el('p', { class: 'row-error', role: 'alert', hidden: true });
  const form = el('form', { class: 'rename', novalidate: true },
    input, el('button', { type: 'submit', class: 'btn primary small', text: 'Save' }),
    btn('Cancel', () => { editing = null; renderAll(); }, 'btn quiet small'), status);
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const to = input.value.trim();
    if (!to) { status.hidden = false; status.textContent = 'Give it a name.'; return; }
    if (to === current) { editing = null; renderAll(); return; }
    form.querySelector('button[type=submit]').disabled = true;
    const err = await save(to);
    if (err) {
      status.hidden = false;
      status.textContent = err;
      form.querySelector('button[type=submit]').disabled = false;
      return;
    }
    editing = null;
    renderAll();
  });
  queueMicrotask(() => { input.focus(); input.select(); });
  return form;
}
const isEditing = (kind, name) => editing && editing.kind === kind && editing.name === name;

async function fail(r, what) {
  if (r.error) toast(`${what}: ${r.error}`, { key: 'sound' });
  return r.error || '';
}

// ---- loading ----------------------------------------------------------------------------------------------------

async function loadGroups() { const r = await request('GET', '/api/measure-groups'); groups = r.data ? r.data.groups || [] : groups; return r; }
async function loadMeasurements() { const r = await request('GET', '/api/measure'); measurements = r.data ? r.data.measurements || [] : measurements; }
async function loadCals() { const r = await request('GET', '/api/mic/cal'); cals = r.data ? r.data.cals || [] : cals; }
async function loadInfo() {
  const [a, b] = await Promise.all([request('GET', '/api/info'), request('GET', '/api/tls')]);
  info = a.data || null;
  tls = b.data || null;
}

// ---- reviews: what a write will change, asked before it is sent ------------------------------------------------

const REVIEW_PAUSE_MS = 800;
let openReview = null; // the review dialog on screen: {refresh()}

/**
 * Asks in a dialog, listing what changes ({kind: changed|removed|added|note, text}); resolves true to go ahead.
 * compute() returns that list from what the page knows now, or null when nothing is left to confirm. The dialog can
 * sit open while the unit changes, so it is computed again on every snapshot and every change to the sets
 * (refreshReview): when what it would do changed, the text is replaced and marked and the confirming button waits a
 * moment (a tap under way must not confirm what nobody read); when nothing is left, it closes unconfirmed.
 */
function review(title, compute, confirm = 'Play') {
  const first = compute();
  if (!first) return Promise.resolve(false);
  const list = el('ul');
  const draw = (items, changed) => list.replaceChildren(...(changed ? [{ kind: 'stale', text: 'The unit changed: review again' }, ...items] : items)
    .map((it) => el('li', { 'data-kind': it.kind, text: it.text })));
  draw(first, false);
  let sig = JSON.stringify(first);
  const answer = confirmDialog({ title, body: el('div', { class: 'review' }, list), confirm });
  const dlg = list.closest('dialog');
  openReview = {
    refresh() {
      const now = compute();
      if (now && JSON.stringify(now) === sig) return;
      if (!now) {
        dlg.querySelector('.dlg-actions button:not([data-confirm])').click();
        toast('The unit changed while that was open: nothing was left to confirm.', { key: 'sound' });
        return;
      }
      sig = JSON.stringify(now);
      draw(now, true);
      const yes = dlg.querySelector('[data-confirm]');
      yes.disabled = true;
      setTimeout(() => { yes.disabled = false; }, REVIEW_PAUSE_MS);
    },
  };
  return answer.finally(() => { openReview = null; });
}
const refreshReview = () => openReview?.refresh();

/** Sends one unit write at a time; a refusal is said in a toast. Resolves true when it went through. */
async function write(method, path, body, what) {
  if (busy) return false;
  busy = true;
  const r = await request(method, path, body);
  busy = false;
  if (r.error) toast(`${what}: ${r.error}`, { key: 'sound' });
  return !r.error;
}

const playingText = () => `${displayName(snap.profile)}${snap.bypassed ? ' (bypassed)' : ''}`;
const blindNow = () => Boolean(snap && snap.blind);

// ---- profiles ---------------------------------------------------------------------------------------------------

/** The outputs a profile drives, in words: "Bass / main left, Bass / main right", or "all eight outputs". */
function outputNames(outs) {
  if (outs.length === OUTPUTS.length) return 'all eight outputs';
  return outs.map((i) => OUTPUTS[i] || `output ${i + 1}`).join(', ');
}

function outputsText(name) {
  const o = outputsOf.get(name);
  if (!o) return '';
  if (o.error) return `outputs not read: ${o.error}`;
  return o.length ? `drives ${outputNames(o)}` : 'drives no output';
}

// The outputs each profile drives are read one profile at a time (the gateway reads each export once and keeps it),
// so a page full of profiles never sends the unit a burst of exports.
let outputsLoading = false;
async function loadOutputs() {
  if (outputsLoading) return;
  outputsLoading = true;
  try {
    for (;;) {
      if (!snap || blindNow() || !snap.connected) return;
      const next = (snap.profiles || []).find((p) => !outputsOf.has(p.name));
      if (!next) return;
      const r = await request('GET', `/api/profile/outputs?name=${encodeURIComponent(next.name)}`);
      outputsOf.set(next.name, r.error ? { error: r.error } : r.data.outputs || []);
      renderAll();
    }
  } finally {
    outputsLoading = false;
  }
}

function renderProfiles() {
  const ul = $('#profile-rows');
  ul.textContent = '';
  const blind = blindNow();
  $('#profiles-blind').hidden = !blind;
  $('#profile-import-box').hidden = blind;
  if (!snap || blind) return;
  const list = [...(snap.profiles || [])].sort((a, b) => Number(isFav('profile', b.name)) - Number(isFav('profile', a.name)) || a.name.localeCompare(b.name));
  if (!list.length) { ul.append(el('li', { class: 'empty', text: snap.connected ? 'The unit lists no profiles.' : 'The unit is not connected: its profiles are not known yet.' })); return; }
  for (const p of list) {
    const label = displayName(p.name);
    const active = p.name === snap.profile;
    const notes = notesOf('profile', p.name).length;
    const badges = [];
    if (active) badges.push(badge('ok', snap.bypassed ? 'Playing, bypassed' : 'Playing'));
    badges.push(badge('muted', p.builtIn ? 'Factory' : 'Ours'));
    const meta = [p.hasBypass ? 'has a bypass version' : 'no bypass version', notes ? plural(notes, 'note') : '', outputsText(p.name)];
    if (isEditing('profile', p.name)) {
      ul.append(el('li', { class: 'row', 'data-key': p.name }, renameForm(p.name, label, async (to) => {
        const r = await request('POST', '/api/profile/rename', { from: p.name, to });
        return r.error || '';
      })));
      continue;
    }
    const play = active
      ? (p.hasBypass ? btn(snap.bypassed ? 'Correction on…' : 'Bypass…', () => reviewBypass(!snap.bypassed), 'btn small', { 'data-play': `bypass:${p.name}`, 'data-writes': 'profile', disabled: !snap.connected }) : null)
      : btn('Play', () => reviewProfile(p), 'btn primary small', { 'data-play': p.name, 'data-writes': 'profile', disabled: !snap.connected, 'aria-label': `Play ${label}` });
    ul.append(row({
      key: p.name, name: label, badges, meta, fav: favButton('profile', p.name, label),
      actions: [
        play,
        el('a', { class: 'btn quiet small', href: `/api/profile/export?name=${encodeURIComponent(p.name)}`, download: `${p.name}.deqx-profile.json`, text: 'Export' }),
        more(label, () => [
          { label: 'Notes', onSelect: () => showNotes('profile', p.name) },
          { label: 'Rename', writes: 'profile', onSelect: () => { editing = { kind: 'profile', name: p.name }; renderAll(); } },
          { label: 'Duplicate', writes: 'profile', onSelect: () => duplicateProfile(p) },
          { label: active ? 'Delete (switch to another first)' : 'Delete…', writes: 'profile', danger: true, onSelect: () => deleteProfile(p) },
        ]),
      ],
    }));
  }
}

async function reviewProfile(p) {
  const name = displayName(p.name);
  const compute = () => {
    // Nothing left once it plays (unbypassed), is gone from the unit, or a blind test hides what plays.
    if (!snap || blindNow() || !(snap.profiles || []).some((x) => x.name === p.name) || (snap.profile === p.name && !snap.bypassed)) return null;
    const outs = outputsOf.get(p.name);
    const items = [
      { kind: 'changed', text: `${playingText()} → ${name}` },
      { kind: 'note', text: `${name} brings its own stored EQ bands, so the room EQ may change too.` },
    ];
    if (Array.isArray(outs) && outs.length) items.push({ kind: 'note', text: `It drives ${outputNames(outs)}.` });
    if (p.builtIn) items.push({ kind: 'note', text: 'It is a factory profile.' });
    return items;
  };
  if (!(await review(`Play ${name}?`, compute))) return;
  await write('POST', '/api/profile', { name: p.name, bypass: false }, `Not switched to ${name}`);
}

async function reviewBypass(on) {
  const compute = () => {
    if (!snap || blindNow() || !!snap.bypassed === on) return null; // already so
    const name = displayName(snap.profile);
    return on
      ? [{ kind: 'changed', text: `${name} → ${name} (bypassed)` }, { kind: 'note', text: 'The speakers play uncorrected: the bypass version passes the signal through. The room EQ stays as it is.' }]
      : [{ kind: 'changed', text: `${name} (bypassed) → ${name}` }, { kind: 'note', text: 'The correction filter plays again.' }];
  };
  if (!(await review(on ? 'Bypass the speaker correction?' : 'Turn the speaker correction back on?', compute, on ? 'Bypass' : 'Turn it on'))) return;
  await write('POST', '/api/profile/bypass', { on }, on ? 'Not bypassed' : 'Not turned back on');
}

async function duplicateProfile(p) {
  const r = await request('POST', '/api/profile/duplicate', { name: p.name });
  if (!(await fail(r, `${displayName(p.name)} not duplicated`))) toast(`Duplicated ${displayName(p.name)}.`, { key: 'sound' });
}

async function deleteProfile(p) {
  const label = displayName(p.name);
  if (p.name === snap.profile) {
    toast(`${label} is the active profile: switch to another before deleting it.`, { key: 'sound' });
    return;
  }
  const notes = notesOf('profile', p.name).length;
  const ok = await confirmDialog({
    title: `Delete ${label} from the unit?`,
    body: ['This cannot be undone: export it first if you may want it back.', notes ? `Its ${plural(notes, 'note')} will be kept under Orphaned notes.` : 'It has no notes.'],
    confirm: 'Delete profile', danger: true,
  });
  if (!ok) return;
  const r = await request('POST', '/api/profile/delete', { name: p.name });
  if (!(await fail(r, `${label} not deleted`))) { toast(`Deleted ${label}.`, { key: 'sound' }); loadPrefs(); }
}

function wireImport() {
  let doc = null;
  $('#profile-file').addEventListener('change', async (e) => {
    doc = null;
    const f = e.target.files[0];
    if (!f) return;
    try { doc = JSON.parse(await f.text()); } catch { toast(`${f.name} is not a profile file (not JSON).`, { key: 'sound' }); return; }
    if (!$('#profile-import-name').value) $('#profile-import-name').value = doc.profileName || doc.name || f.name.replace(/\.deqx-profile\.json$|\.json$/, '');
  });
  $('#profile-import').addEventListener('submit', async (e) => {
    e.preventDefault();
    if (!doc) { toast('Choose a .deqx-profile.json file first.', { key: 'sound' }); return; }
    const name = $('#profile-import-name').value.trim();
    if (!name) { toast('Give the profile a name.', { key: 'sound' }); return; }
    const go = $('#profile-import-go');
    go.disabled = true;
    go.textContent = 'Importing…';
    const r = await request('POST', '/api/profile/import', { profile: doc, name });
    go.disabled = false;
    go.textContent = 'Import';
    if (await fail(r, 'Not imported')) return;
    toast(`Imported ${displayName(name)}.`, { key: 'sound' });
    doc = null;
    $('#profile-import').reset();
    $('#profile-import-box').open = false;
  });
}

// ---- notes on a profile or a set --------------------------------------------------------------------------------

let profileNotes = null;
let setNotes = null;

/** The set whose bands are on the unit now, if any. */
function setOnUnit() {
  const e = eqStatus(snap, sets);
  return e.kind === 'set' ? sets.find((s) => s.name === e.name) : null;
}

function wireNotes() {
  profileNotes = notesPanel($('#profile-notes'), () => {
    if (!snap || blindNow()) return null;
    const name = notesFor.profile && (snap.profiles || []).some((p) => p.name === notesFor.profile) ? notesFor.profile : snap.profile;
    return name ? { kind: 'profile', name, title: `Notes on ${displayName(name)}${name === snap.profile ? ', playing' : ''}` } : null;
  });
  setNotes = notesPanel($('#set-notes'), () => {
    if (!snap || blindNow()) return null;
    const s = (notesFor.eqset && sets.find((x) => x.name === notesFor.eqset)) || setOnUnit();
    return s ? { kind: 'eqset', name: s.name, title: `Notes on ${setLabel(s)}` } : null;
  });
}

/** Opens the notes of one profile or set (from its row's menu) in its section's panel. */
function showNotes(kind, name) {
  notesFor = { ...notesFor, [kind]: name };
  const panel = kind === 'profile' ? profileNotes : setNotes;
  panel.update();
  panel.element.open = true;
  panel.element.scrollIntoView({ block: 'nearest' });
  panel.element.querySelector('textarea')?.focus({ preventScroll: true });
}

// ---- EQ sets ----------------------------------------------------------------------------------------------------

function renderSets() {
  const ul = $('#set-rows');
  ul.textContent = '';
  const blind = blindNow();
  if (!sets.length) {
    ul.append(setsError
      ? el('li', { class: 'empty', text: `EQ sets unavailable: ${setsError}` })
      : el('li', { class: 'empty' }, 'No saved sets yet. ', el('a', { href: 'roomeq.html', text: 'Design one in Room EQ' }), ', or save the EQ on the unit below.'));
    return;
  }
  const when = (s) => setWhen(s)?.getTime() ?? -Infinity; // newest first; sets with no time after, by name
  const list = [...sets].sort((a, b) => Number(isFav('eqset', b.name)) - Number(isFav('eqset', a.name)) || when(b) - when(a) || a.name.localeCompare(b.name));
  for (const s of list) {
    const label = setLabel(s);
    if (isEditing('eqset', s.name)) {
      ul.append(el('li', { class: 'row', 'data-key': s.name }, renameForm(s.name, label, async (to) => {
        const r = await request('POST', `/api/peq/sets/${encodeURIComponent(s.name)}/rename`, { to });
        if (!r.error) await reloadSets();
        return r.error || '';
      })));
      continue;
    }
    const onUnit = snap && !blind && !snap.peqOff && sameBands(s.bands, snap.peq || []);
    const notes = notesOf('eqset', s.name).length;
    ul.append(row({
      key: s.name, name: label, fav: favButton('eqset', s.name, label),
      badges: onUnit ? [badge('ok', 'On the unit')] : [],
      // The stored name (the set's identity) only where the label does not already read as it.
      meta: [label === displayName(s.name) && !s.target?.inferred ? '' : setDetails(s), s.target?.name ? `designed to ${s.target.name}` : '', s.bands.length ? plural(s.bands.length, 'band') : 'no bands (EQ flat)', notes ? plural(notes, 'note') : ''],
      actions: [
        btn('Play', () => reviewSet(s), 'btn primary small', {
          'data-play': `set:${s.name}`, 'data-writes': 'tone', 'aria-label': `Play ${label}`, disabled: blind || onUnit || !snap?.connected,
          title: blind ? 'Not during a blind test' : onUnit ? 'On the unit now' : undefined,
        }),
        el('a', { class: 'btn quiet small', href: `roomeq.html?set=${encodeURIComponent(s.name)}`, text: 'Edit in Room EQ' }),
        more(label, [
          { label: 'Notes', disabled: blind, onSelect: () => showNotes('eqset', s.name) },
          { label: 'Rename', disabled: blind, onSelect: () => { editing = { kind: 'eqset', name: s.name }; renderAll(); } },
          { label: 'Delete…', danger: true, onSelect: () => deleteSet(s) },
        ]),
      ],
    }));
  }
}

// What a set's Play changes, as Listen's review says it: the bands against the unit's, an EQ that is off turned on.
async function reviewSet(s) {
  const compute = () => {
    const set = sets.find((x) => x.name === s.name); // as stored now: it may have been edited, or deleted
    if (!snap || blindNow() || !set) return null;
    const diff = bandDiff(unitBands(), set.bands);
    if (!diff.length && !snap.peqOff) return null; // the unit holds it already
    const items = diff.length ? diff : [{ kind: 'note', text: 'The bands are the same as now.' }];
    if (snap.peqOff) items.push({ kind: 'note', text: 'The EQ is off: playing the set turns it on with these bands.' });
    items.push({ kind: 'note', text: `Written to ${playingText()}.` });
    return items;
  };
  if (!(await review(`Play ${setLabel(s)}?`, compute))) return;
  if (await write('POST', `/api/peq/sets/${encodeURIComponent(s.name)}/apply`, {}, `${setLabel(s)} not played`)) reloadSets();
}

function renderEQState() {
  const st = $('#eq-state');
  const power = $('#eq-power');
  power.disabled = !snap || blindNow() || !snap.connected;
  if (!snap || blindNow()) { st.textContent = 'Hidden while the blind test runs.'; return; }
  const e = eqStatus(snap, sets);
  st.textContent = '';
  if (snap.peqOff) {
    st.append('EQ off: its bands are kept aside on ', el('strong', { text: playingText() }), '.');
  } else {
    st.append('EQ on: ', el('strong', { text: e.kind === 'set' ? e.text : e.kind === 'none' ? 'no bands' : e.text }), ` on ${playingText()}.`);
  }
  power.textContent = snap.peqOff ? 'Turn the EQ on…' : 'Turn the EQ off…';
}

async function reviewPower() {
  if (!snap) return;
  if (!snap.peqOff) {
    // The bands listed are the snapshot's: the ones the gateway takes off.
    const compute = () => (!snap || blindNow() || snap.peqOff ? null
      : [{ kind: 'note', text: 'The bands are kept aside and come back when it is turned on.' }, ...(snap.peq || []).map((b) => ({ kind: 'removed', text: bandText(b) }))]);
    if (!(await review('Turn the EQ off?', compute, 'Turn it off'))) return;
    await write('POST', '/api/peq/off', {}, 'The EQ is still on');
    return;
  }
  // Which bands come back is the gateway's to know: it keeps them aside per profile, and the snapshot of an EQ that
  // is off carries neither them nor their number. Listing the ones this page last saw would vouch for bands that
  // another client, or another profile's switch, may have replaced since.
  const compute = () => (!snap || blindNow() || !snap.peqOff ? null : [
    { kind: 'note', text: `The bands the gateway kept aside when the EQ was turned off come back on ${playingText()}.` },
    { kind: 'note', text: 'The gateway does not say which they are, or how many, while the EQ is off: they show under EQ bands once it is on, and Undo takes them off again.' },
  ]);
  if (!(await review('Turn the EQ on?', compute, 'Turn it on'))) return;
  await write('POST', '/api/peq/on', {}, 'The EQ is still off');
}

async function deleteSet(s) {
  const notes = notesOf('eqset', s.name).length;
  const ok = await confirmDialog({
    title: `Delete the EQ set “${setLabel(s)}”?`,
    body: [`Stored as “${s.name}”. The unit keeps whatever EQ it has now; only the saved set goes.`, notes ? `Its ${plural(notes, 'note')} will be kept under Orphaned notes.` : 'It has no notes.'],
    confirm: 'Delete set', danger: true,
  });
  if (!ok) return;
  const r = await request('DELETE', `/api/peq/sets/${encodeURIComponent(s.name)}`);
  if (!(await fail(r, `${setLabel(s)} not deleted`))) { await reloadSets(); loadPrefs(); }
}

function wireSave() {
  $('#set-save').addEventListener('submit', async (e) => {
    e.preventDefault();
    const name = $('#set-save-name').value.trim();
    if (!name) { toast('Give the set a name.', { key: 'sound' }); return; }
    // A set of that name is replaced, with what it was designed to and the run that made it: asked first, with the
    // bands that change, as Room EQ's save asks.
    if (sets.some((s) => s.name === name)) {
      const compute = () => {
        const existing = sets.find((s) => s.name === name);
        if (!existing) return [{ kind: 'note', text: 'The set of that name is gone: this saves a new one.' }];
        const mine = unitBands();
        const diff = bandDiff(existing.bands, mine);
        const items = [{ kind: 'note', text: `It has ${plural(existing.bands.length, 'band')}; the unit's ${mine.length} take${mine.length === 1 ? 's' : ''} their place.` }];
        if (snap && snap.peqOff) items.push({ kind: 'note', text: 'The EQ is off, so the unit holds no bands now.' });
        items.push(...(diff.length ? diff : [{ kind: 'note', text: 'The bands are the same.' }]));
        items.push({ kind: 'note', text: `Its target${existing.target?.name ? ` (designed to ${existing.target.name})` : ''} and its link to the run that made it are replaced by this save, which carries neither.` });
        return items;
      };
      if (!(await review(`Replace the saved set “${name}”?`, compute, 'Replace set'))) return;
    }
    // No bands in the body: the gateway saves what is on the unit now, not what this page last saw.
    const r = await request('PUT', `/api/peq/sets/${encodeURIComponent(name)}`, {});
    if (await fail(r, 'Not saved')) return;
    toast(`Saved the EQ on the unit as “${r.data.name || name}”.`, { key: 'sound' });
    $('#set-save').reset();
    $('#set-save-box').open = false;
    await reloadSets();
  });
}

// ---- the bands on the unit: a draft, reviewed, then sent ---------------------------------------------------------

const chName = (c) => (c === 'L' ? 'Left' : c === 'R' ? 'Right' : 'Both');
const bandText = (b) => `${chName(b.channel)} ${fmtHz(b.Fc)} ${fmtDb(b.dB)} dB, Q ${b.Q.toFixed(2)}`;
const unitBands = () => (snap && !snap.peqOff ? snap.peq || [] : []);

function renderBands() {
  const body = $('#bands-body');
  if (!snap || blindNow()) { body.textContent = ''; return; }
  const editingNow = bandsDraft !== null;
  const shown = editingNow ? bandsDraft : unitBands();
  const before = unitBands();
  const rows = shown.map((b, i) => {
    const added = editingNow && !before.some((x) => sameBands([x], [b]));
    const tr = el('tr', { 'data-draft': added ? 'added' : undefined },
      el('td', { class: 'num', text: fmtHz(b.Fc) }),
      el('td', { class: 'num', text: `${fmtDb(b.dB, { sign: true })} dB` }),
      el('td', { class: 'num', text: b.Q.toFixed(2) }),
      el('td', { text: chName(b.channel) }),
      el('td', {}, editingNow ? btn('Remove', () => { bandsDraft.splice(i, 1); renderBands(); }, 'btn quiet small', { 'aria-label': `Remove ${bandText(b)}` }) : null));
    return tr;
  });
  if (!rows.length) {
    const text = snap.peqOff && !editingNow ? 'The EQ is off: its bands are kept aside (EQ sets, above, turns it on).' : 'No EQ bands on this profile.';
    rows.push(el('tr', {}, el('td', { colspan: '5', class: 'empty', text })));
  }
  body.replaceChildren(...rows);
  $('#bands-edit').hidden = !editingNow;
  $('#edit-bands').hidden = editingNow;
  $('#edit-bands').disabled = !snap.connected;
  if (!editingNow) return;
  const diff = bandDiff(before, bandsDraft);
  $('#bands-changes').textContent = diff.length ? `${plural(diff.length, 'change')} against the unit's bands, not sent yet.` : 'No changes yet.';
  $('#bands-review').disabled = !diff.length || !snap.connected;
  $('#bands-discard').textContent = diff.length ? 'Discard' : 'Close';
}

async function reviewBands() {
  const compute = () => {
    if (!snap || blindNow() || !bandsDraft) return null;
    const diff = bandDiff(unitBands(), bandsDraft);
    if (!diff.length && !snap.peqOff) return null; // the unit came to hold the draft
    const items = [...diff];
    if (snap.peqOff) items.push({ kind: 'note', text: 'The EQ is off: sending turns it on with these bands.' });
    items.push({ kind: 'note', text: `Written to ${playingText()}.` });
    return items;
  };
  if (!(await review('Send these bands to the unit?', compute, 'Send to the unit'))) return;
  if (await write('PUT', '/api/peq', { bands: bandsDraft }, 'Not sent')) { bandsDraft = null; renderBands(); }
}

function wireBands() {
  $('#edit-bands').addEventListener('click', () => { bandsDraft = unitBands().map((b) => ({ ...b })); renderBands(); });
  $('#bands-discard').addEventListener('click', () => { bandsDraft = null; renderBands(); });
  $('#bands-review').addEventListener('click', reviewBands);
  $('#band-add').addEventListener('submit', (e) => {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    const band = { Fc: Number(f.get('fc')), dB: Number(f.get('db')), Q: Number(f.get('q')) };
    if (![band.Fc, band.dB, band.Q].every(Number.isFinite) || band.Fc <= 0 || band.Q <= 0) { toast('Give the band a frequency, a gain and a Q.', { key: 'sound' }); return; }
    if (f.get('ch')) band.channel = f.get('ch');
    bandsDraft.push(band);
    renderBands();
  });
  // A REW "Export filter settings as text" or Equalizer APO file: the gateway reads it in a dry run (as the import
  // would, scoped to the chosen side) and the bands it would leave become the draft, reviewed before anything is sent.
  $('#rew-file').addEventListener('change', async (e) => {
    const file = e.target.files[0];
    if (!file) return;
    const r = await request('POST', '/api/peq/import/preview', { text: await file.text(), channel: $('#rew-channel').value }); // writes nothing: no class
    e.target.value = '';
    if (await fail(r, `${file.name} not read`)) return;
    bandsDraft = r.data.bands || [];
    renderBands();
    const preamp = r.data.preampDb ? ` It also asks for a ${fmtDb(r.data.preampDb)} dB preamp, which the unit's EQ has no place for: allow for it on the volume.` : '';
    toast(`Read ${plural(r.data.imported, 'band')} from ${file.name}: review them, then send.${preamp}`, { key: 'sound' });
  });
}

// ---- outputs: locked until unlocked ------------------------------------------------------------------------------

function buildOutputs() {
  $('#outputs-body').replaceChildren(...OUTPUTS.map((label, i) => {
    const toggle = (attr, text, alarm) => el('button', { type: 'button', class: 'toggle-chip', [attr]: String(i), 'aria-pressed': 'false', 'data-alarm': alarm || undefined, 'aria-label': `${text} ${label}`, text });
    return el('tr', { class: i % 2 === 0 ? 'pair-start' : undefined },
      el('td', { text: label }),
      el('td', {}, el('input', { class: 'inp', type: 'number', step: '0.5', min: '-12', max: '12', 'data-trim': String(i), 'aria-label': `${label} trim in dB` }), ' dB'),
      el('td', {}, toggle('data-trim-mute', 'Mute', true)),
      el('td', {}, toggle('data-trim-invert', 'Invert')),
      el('td', {}, el('input', { class: 'inp', type: 'number', step: '1', min: '0', max: '48000', 'data-delay': String(i), 'aria-label': `${label} delay in samples` }), el('span', { class: 'ms', 'data-ms': String(i) })),
      el('td', {}, el('div', { class: `lvl${i % 2 ? ' r' : ''}`, role: 'meter', 'data-meter': `out-${i}`, 'aria-label': `${label} level`, 'aria-valuemin': '-80', 'aria-valuemax': '0', 'aria-valuenow': '-120' }, el('i'))));
  }));
  const post = (body, what) => write('POST', body.samples !== undefined ? '/api/delay' : '/api/trim', body, what);
  for (const f of document.querySelectorAll('[data-trim]')) {
    f.addEventListener('change', () => commitField(f, Number.isFinite, (v) => post({ channel: Number(f.dataset.trim), db: v }, 'Trim not changed')));
  }
  for (const b of document.querySelectorAll('[data-trim-mute]')) {
    b.addEventListener('click', () => post({ channel: Number(b.dataset.trimMute), muted: b.getAttribute('aria-pressed') !== 'true' }, 'Mute not changed'));
  }
  for (const b of document.querySelectorAll('[data-trim-invert]')) {
    b.addEventListener('click', () => post({ channel: Number(b.dataset.trimInvert), inverted: b.getAttribute('aria-pressed') !== 'true' }, 'Polarity not changed'));
  }
  for (const f of document.querySelectorAll('[data-delay]')) {
    f.addEventListener('change', () => commitField(f, Number.isInteger, (v) => post({ channel: Number(f.dataset.delay), samples: v }, 'Delay not changed')));
  }
  $('#edit-outputs').addEventListener('click', (e) => {
    editOutputs = !editOutputs;
    e.currentTarget.setAttribute('aria-pressed', String(editOutputs));
    e.currentTarget.textContent = editOutputs ? 'Lock' : 'Unlock to edit';
    renderOutputs();
  });
}

// commitField sends a typed value. An empty or malformed field, or one the gateway refuses, goes back to the unit's
// value: clearing a field must never write 0 to a speaker output.
async function commitField(f, valid, send) {
  const raw = f.value.trim();
  const v = Number(raw);
  if (raw === '' || !valid(v) || !(await send(v))) {
    f.blur();
    renderOutputs({ force: true });
  }
}

function renderOutputs({ force = false } = {}) {
  if (!snap || blindNow() || !snap.trims) return;
  const live = snap.connected && editOutputs;
  const field = (f, v) => { if (force || document.activeElement !== f) f.value = v; }; // never what is being typed
  snap.trims.forEach((t, i) => {
    field($(`[data-trim="${i}"]`), t.db);
    $(`[data-trim-mute="${i}"]`).setAttribute('aria-pressed', String(Boolean(t.muted)));
    $(`[data-trim-invert="${i}"]`).setAttribute('aria-pressed', String(Boolean(t.inverted)));
  });
  (snap.delays || []).forEach((d, i) => {
    field($(`[data-delay="${i}"]`), d);
    $(`[data-ms="${i}"]`).textContent = `${(d / 48).toFixed(2)} ms`;
  });
  for (const c of document.querySelectorAll('[data-trim], [data-trim-mute], [data-trim-invert], [data-delay]')) c.disabled = !live;
}

// ---- the unit -----------------------------------------------------------------------------------------------------

async function loadUnit() {
  const r = await request('GET', '/api/status');
  const s = r.data;
  const rows = s ? [
    ['Model', `${s.model}, software ${s.osRevision}, firmware ${s.fwRevision}`],
    ['Address', s.ip],
    ['Output', `${s.sampleRateKHz} kHz, DAC filter ${s.dacFilter}`],
    ['Fan', `${Math.round(s.fanRpm)} rpm`],
    ['Storage', `${s.diskUsedPct}% used`],
    ['Digital board', Object.entries(s.digitalBoard || {}).map(([k, v]) => `${k} ${v}`).join(', ')],
    ['Analogue board', Object.entries(s.analogueBoard || {}).map(([k, v]) => `${k} ${v}`).join(', ')],
    ...(s.errors?.length ? [['Not read', s.errors.join('; ')]] : []),
  ] : [['Unavailable', r.error]];
  $('#info').replaceChildren(...rows.map(([k, v]) => el('div', { class: 'kv-row' }, el('dt', { text: k }), el('dd', { text: v ?? '' }))));
}

// ---- input names ------------------------------------------------------------------------------------------------

function renderInputs() {
  const ul = $('#input-rows');
  ul.textContent = '';
  if (!snap) return;
  for (const s of SOURCES) {
    const l = (snap.sourceLabels || {})[s.id] || { label: s.name, origin: 'default' };
    const fallback = l.unit || s.name; // what a reset shows
    if (isEditing('input', s.id)) {
      ul.append(el('li', { class: 'row', 'data-key': s.id }, renameForm(l.label, l.label, async (to) => renameSource(s.id, to))));
      continue;
    }
    const origin = l.origin === 'local' ? `your name; the unit calls it ${fallback}` : l.origin === 'unit' ? `named on the unit (default ${s.name})` : 'the default name';
    ul.append(row({
      key: s.id, name: l.label, meta: [s.kind, origin],
      badges: l.origin === 'local' ? [badge('warn', 'Yours')] : l.origin === 'unit' ? [badge('muted', 'Unit')] : [],
      actions: [
        btn('Rename', () => { editing = { kind: 'input', name: s.id }; renderAll(); }, 'btn small', { 'aria-label': `Rename ${l.label}` }),
        l.origin === 'local' ? btn(l.unit ? `Use “${l.unit}”` : `Use “${s.name}”`, async () => { const err = await renameSource(s.id, null); if (err) toast(err, { key: 'sound' }); }, 'btn quiet small', { 'aria-label': `Reset ${l.label}` }) : null,
      ],
    }));
  }
}

// ---- measurement groups -----------------------------------------------------------------------------------------

function nameOf(id) {
  const m = (measurements || []).find((x) => x.id === id);
  return m ? labelOf(m, takeNumbers(measurements)) : id;
}

function renderGroups() {
  const ul = $('#group-rows');
  ul.textContent = '';
  if (groups === null) { ul.append(el('li', { class: 'empty', text: 'Loading…' })); return; }
  if (!groups.length) { ul.append(el('li', { class: 'empty' }, 'No groups yet. ', el('a', { href: 'measure.html?subject=seat', text: 'Measure several seat positions' }), ' to make one.')); return; }
  for (const g of groups) {
    if (isEditing('group', g.name)) {
      ul.append(el('li', { class: 'row', 'data-key': g.name }, renameForm(g.name, g.name, async (to) => {
        const r = await request('POST', `/api/measure-groups/${encodeURIComponent(g.name)}/rename`, { to });
        if (!r.error) await loadGroups();
        return r.error || '';
      })));
      continue;
    }
    const missing = (g.missing || []).length;
    const li = row({
      key: g.name, name: g.name,
      badges: missing ? [badge('bad', `${missing} missing`)] : [],
      meta: [`${plural(g.left.length, 'left position')}, ${g.right.length} right`, g.at ? fmtWhen(g.at) : ''],
      actions: [
        el('a', { class: 'btn small', href: `roomeq.html?group=${encodeURIComponent(g.name)}`, text: 'Average & room EQ' }),
        more(g.name, [
          { label: 'Rename', onSelect: () => { editing = { kind: 'group', name: g.name }; renderAll(); } },
          { label: 'Edit members', onSelect: () => { editing = { kind: 'members', name: g.name }; draft = { left: [...g.left], right: [...g.right] }; renderAll(); } },
          { label: 'Delete…', danger: true, onSelect: () => deleteGroup(g) },
        ]),
      ],
    });
    if (isEditing('members', g.name)) li.append(memberEditor(g));
    ul.append(li);
  }
}

function memberEditor(g) {
  const box = el('div', { class: 'members', role: 'group', 'aria-label': `Members of ${g.name}` });
  for (const [key, side] of [['left', 'L'], ['right', 'R']]) {
    const ids = draft[key];
    const col = el('div', { class: `mem-col ${side === 'L' ? 'l' : 'r'}` }, el('h4', { text: `${sideName(side)} (${ids.length})` }));
    const ol = el('ol');
    ids.forEach((id, i) => {
      const missing = (g.missing || []).includes(id) || !(measurements || []).some((m) => m.id === id);
      ol.append(el('li', {},
        el('span', { class: 'mem-name', text: nameOf(id) }),
        i === 0 ? badge('muted', 'centre') : btn('Make centre', () => { ids.splice(i, 1); ids.unshift(id); renderAll(); }, 'btn quiet small', { 'aria-label': `Make ${nameOf(id)} the centre` }),
        missing ? badge('bad', 'deleted') : null,
        btn('Remove', () => { ids.splice(i, 1); renderAll(); }, 'btn quiet small', { 'aria-label': `Remove ${nameOf(id)}` })));
    });
    col.append(ol);
    const choices = pick(measurements || [], { subject: 'seat', side }).filter((m) => !ids.includes(m.id));
    const takes = takeNumbers(measurements || []);
    const sel = el('select', { class: 'sel', 'aria-label': `Add a ${sideName(side).toLowerCase()} seat sweep` },
      el('option', { value: '', text: choices.length ? 'Add a seat sweep…' : 'No other seat sweeps' }),
      ...choices.map((m) => el('option', { value: m.id, text: `${labelOf(m, takes)} · ${fmtWhen(m.at)}` })));
    sel.disabled = !choices.length;
    sel.addEventListener('change', () => { if (sel.value) { ids.push(sel.value); renderAll({ force: true }); } });
    col.append(sel);
    box.append(col);
  }
  const status = el('p', { class: 'row-error', role: 'alert', hidden: true });
  box.append(el('div', { class: 'mem-actions' },
    btn('Save members', async () => {
      if (!draft.left.length && !draft.right.length) { status.hidden = false; status.textContent = 'A group needs at least one sweep.'; return; }
      const r = await request('PUT', `/api/measure-groups/${encodeURIComponent(g.name)}`, { left: draft.left, right: draft.right });
      if (r.error) { status.hidden = false; status.textContent = r.error; return; }
      editing = null; draft = null;
      await loadGroups();
      renderAll();
    }, 'btn primary small'),
    btn('Cancel', () => { editing = null; draft = null; renderAll(); }, 'btn quiet small'), status));
  return box;
}

async function deleteGroup(g) {
  const ok = await confirmDialog({
    title: `Delete the group "${g.name}"?`,
    body: ['Its sweeps stay in the Library; only the grouping goes.'],
    confirm: 'Delete group', danger: true,
  });
  if (!ok) return;
  const r = await request('DELETE', `/api/measure-groups/${encodeURIComponent(g.name)}`);
  if (!(await fail(r, `${g.name} not deleted`))) { await loadGroups(); renderAll(); }
}

// ---- microphone calibrations ------------------------------------------------------------------------------------

function renderCals() {
  const ul = $('#cal-rows');
  ul.textContent = '';
  if (cals === null) return;
  if (!cals.length) { ul.append(el('li', { class: 'empty', text: 'No calibration files. A UMIK-1 comes with a 0° and a 90° file; add them below.' })); return; }
  for (const c of cals) {
    const sens = c.sensFactorDb !== undefined && c.sensFactorDb !== null ? `sens factor ${String(c.sensFactorDb).replace('-', '−')} dB` : '';
    ul.append(row({
      key: c.id, name: c.name || c.id,
      badges: [badge('muted', `${c.angle}°`)],
      meta: [c.serial ? `serial ${c.serial}` : '', sens, c.lowHz && c.highHz ? `${Math.round(c.lowHz)} Hz – ${+(c.highHz / 1000).toFixed(1)} kHz` : '', c.points ? plural(c.points, 'point') : ''],
      actions: [btn('Delete…', () => deleteCal(c), 'btn quiet small', { 'aria-label': `Delete ${c.name || c.id}` })],
    }));
  }
}

async function deleteCal(c) {
  const ok = await confirmDialog({
    title: `Delete the calibration ${c.name || c.id}?`,
    body: ['Measurements already made with it keep their correction; new ones cannot use it until the file is added again.'],
    confirm: 'Delete calibration', danger: true,
  });
  if (!ok) return;
  const r = await request('DELETE', `/api/mic/cal/${encodeURIComponent(c.id)}`);
  if (!(await fail(r, 'Not deleted'))) { await loadCals(); renderAll(); }
}

function wireCalAdd() {
  $('#cal-add').addEventListener('submit', async (e) => {
    e.preventDefault();
    const f = $('#cal-file').files[0];
    if (!f) { toast('Choose a calibration file first.', { key: 'sound' }); return; }
    const body = { text: await f.text(), fileName: f.name };
    if ($('#cal-angle').value !== '') body.angle = Number($('#cal-angle').value);
    const r = await request('POST', '/api/mic/cal', body);
    if (await fail(r, `${f.name} not added`)) return;
    $('#cal-add').reset();
    await loadCals();
    renderAll();
    toast(`Added ${r.data.name || r.data.id} (${r.data.angle}°).`, { key: 'sound' });
  });
}

// ---- favourites, notes, orphans ---------------------------------------------------------------------------------

const KIND_NAMES = { profile: 'Profile', eqset: 'EQ set', compare: 'Comparison', measurement: 'Measurement' };

function itemName(kind, name) {
  if (kind === 'profile') return displayName(name);
  if (kind === 'measurement') return nameOf(name);
  return name;
}

function itemLink(kind, name) {
  if (kind === 'measurement') return `library.html?id=${encodeURIComponent(name)}`;
  if (kind === 'eqset') return `roomeq.html?set=${encodeURIComponent(name)}`;
  if (kind === 'compare') return 'compare.html';
  return 'sound.html#profiles';
}

/** The existing items an orphan of this kind could be restored onto. */
function candidates(kind) {
  if (kind === 'profile') return (snap && !snap.blind ? snap.profiles || [] : []).map((p) => [p.name, displayName(p.name)]);
  if (kind === 'eqset') return sets.map((s) => [s.name, s.name]);
  if (kind === 'measurement') return (measurements || []).map((m) => [m.id, `${nameOf(m.id)} · ${fmtWhen(m.at)}`]);
  return [];
}

function renderNotes(p, err) {
  $('#prefs-error').hidden = !err;
  $('#prefs-error').textContent = err ? `The favourites and notes file cannot be read: ${err}` : '';
  const orphans = (p && p.orphans) || [];
  const ul = $('#orphan-rows');
  ul.textContent = '';
  $('#orphans-empty').hidden = orphans.length > 0;
  $('#orphans-clear').hidden = orphans.length === 0;
  for (const o of orphans) {
    const opts = candidates(o.kind);
    // Onto the same name when it exists again; otherwise the user picks, never a silent first choice.
    const sel = el('select', { class: 'sel small', 'aria-label': `Restore the notes of ${o.name} onto` },
      el('option', { value: '', text: 'Restore onto…' }), ...opts.map(([v, t]) => el('option', { value: v, text: t })));
    if (opts.some(([v]) => v === o.name)) sel.value = o.name;
    const notes = o.notes || [];
    ul.append(row({
      key: o.id, name: `${KIND_NAMES[o.kind] || o.kind} ${itemName(o.kind, o.name)}`,
      badges: o.favourite ? [badge('warn', 'was a favourite')] : [],
      meta: [plural(notes.length, 'note'), o.reason, o.removed ? fmtWhen(o.removed) : '', notes[0] ? `“${notes[notes.length - 1].text.slice(0, 80)}”` : ''],
      actions: [
        opts.length ? sel : el('span', { class: 'hint small', text: `No ${(KIND_NAMES[o.kind] || o.kind).toLowerCase()} to restore onto` }),
        btn('Restore', async () => {
          if (!sel.value) { toast(`Choose the ${(KIND_NAMES[o.kind] || o.kind).toLowerCase()} to put these notes on.`, { key: 'sound' }); sel.focus(); return; }
          const body = sel.value !== o.name ? { name: sel.value } : {};
          const r = await request('POST', `/api/prefs/orphans/${encodeURIComponent(o.id)}/restore`, body);
          if (!(await fail(r, 'Not restored'))) loadPrefs();
        }, 'btn small', { disabled: !opts.length, 'aria-label': `Restore notes of ${o.name}` }),
        btn('Clear…', async () => {
          const ok = await confirmDialog({ title: `Clear the orphaned notes of ${o.name}?`, body: [`${plural(notes.length, 'note')} will be gone for good.`], confirm: 'Clear', danger: true });
          if (!ok) return;
          const r = await request('DELETE', `/api/prefs/orphans/${encodeURIComponent(o.id)}`);
          if (!(await fail(r, 'Not cleared'))) loadPrefs();
        }, 'btn quiet small', { 'aria-label': `Clear notes of ${o.name}` }),
      ],
    }));
  }
  const fav = (p && p.favourites) || {};
  const favParts = [];
  if ((fav.profile || []).length) favParts.push(`Profiles: ${fav.profile.map(displayName).join(', ')}`);
  if ((fav.eqset || []).length) favParts.push(`EQ sets: ${fav.eqset.join(', ')}`);
  $('#favs').textContent = favParts.length ? favParts.join('. ') + '.' : 'None yet. Mark profiles and sets with ★ above; favourites are listed first everywhere.';
  const nl = $('#note-rows');
  nl.textContent = '';
  const items = [];
  for (const [kind, byName] of Object.entries((p && p.notes) || {})) {
    for (const [name, list] of Object.entries(byName || {})) if (list.length) items.push({ kind, name, list, latest: list[list.length - 1] });
  }
  items.sort((a, b) => ((a.latest.edited || a.latest.at) < (b.latest.edited || b.latest.at) ? 1 : -1));
  if (!items.length) nl.append(el('li', { class: 'empty', text: 'No notes yet. Notes are added on the item itself: a profile, a set, a measurement or a comparison.' }));
  for (const it of items) {
    nl.append(row({
      key: `${it.kind}:${it.name}`, name: `${KIND_NAMES[it.kind] || it.kind} ${itemName(it.kind, it.name)}`,
      meta: [plural(it.list.length, 'note'), `latest ${fmtWhen(it.latest.edited || it.latest.at)}`, `“${it.latest.text.slice(0, 80)}${it.latest.text.length > 80 ? '…' : ''}”`],
      actions: [el('a', { class: 'btn quiet small', href: itemLink(it.kind, it.name), text: 'Open' })],
    }));
  }
}

function wireOrphansClear() {
  $('#orphans-clear').addEventListener('click', async () => {
    const n = (prefsNow()?.orphans || []).length;
    const ok = await confirmDialog({ title: 'Clear every orphaned note?', body: [`The notes of ${plural(n, 'removed item')} will be gone for good.`], confirm: 'Clear all', danger: true });
    if (!ok) return;
    const r = await request('DELETE', '/api/prefs/orphans', {});
    if (!(await fail(r, 'Not cleared'))) loadPrefs();
  });
}

// ---- archived, data ---------------------------------------------------------------------------------------------

function renderArchived() {
  const p = $('#archived-text');
  p.textContent = '';
  if (measurements === null) return;
  const n = measurements.filter((m) => m.archived).length;
  if (!n) { p.append('No archived measurements. Archive a take from its menu in the '); p.append(el('a', { href: 'library.html', text: 'Library' }), '.'); return; }
  p.append(`${plural(n, 'measurement')} archived. `, el('a', { href: 'library.html?archived=1', text: 'Show them in the Library' }), ' to restore or delete them.');
}

function copyButton(text, label) {
  return btn('Copy', async () => {
    try { await navigator.clipboard.writeText(text); toast(`${label} copied.`, { key: 'sound', timeout: 3000 }); } catch { toast(`Copy it by hand: ${text}`, { key: 'sound' }); }
  }, 'btn quiet small', { 'aria-label': `Copy ${label}` });
}

function renderData() {
  const dl = $('#data-list');
  dl.textContent = '';
  const add = (term, ...dd) => dl.append(el('div', { class: 'kv-row' }, el('dt', { text: term }), el('dd', {}, ...dd)));
  if (!info) { add('Gateway', 'Could not be read.'); return; }
  const path = (p) => (p ? el('code', { class: 'path', text: p }) : el('span', { class: 'mem', text: 'memory only, lost on restart' }));
  const f = info.files || {};
  add('Measurements', path(f.measurements), el('span', { class: 'hint', text: ` (${plural(info.measurements || 0, 'measurement')})` }));
  add('EQ sets', path(f.eqSets));
  add('Measurement groups', path(f.groups));
  add('Favourites, notes, input names', path(f.prefs));
  add('Microphone calibrations', path(f.micCal));
  add('Ceilings', el('span', { class: 'mono', text: `music ${String(info.maxVolumeDb).replace('-', '−')} dB · sweeps ${String(info.maxSweepDb).replace('-', '−')} dB` }));
  const mcp = `${location.origin}/mcp`;
  add('MCP for AI clients', ...(info.mcp ? [el('code', { class: 'path', id: 'mcp-url', text: mcp }), copyButton(mcp, 'MCP address')] : [el('span', { class: 'mem', text: 'off (odx serve --mcp off)' })]));
  if (tls && tls.enabled) {
    const https = `https://${location.hostname}:${tls.port}/`;
    add('HTTPS (microphone from a phone)', el('a', { href: https, text: https }), ' · ', el('a', { id: 'ca-link', href: tls.ca || '/odx-ca.pem', download: 'odx-ca.pem', text: 'Download the certificate authority' }),
      el('span', { class: 'hint', text: ' to trust on the phone once.' }));
  } else add('HTTPS', el('span', { class: 'mem', text: 'off' }));
  if (info.setupUrl) add("DEQX's own setup app", el('a', { href: info.setupUrl, target: '_blank', rel: 'noopener', text: info.setupUrl }));
}

// ---- index ------------------------------------------------------------------------------------------------------

function counts() {
  const p = prefsNow();
  const noteCount = Object.values((p && p.notes) || {}).reduce((a, byName) => a + Object.values(byName || {}).reduce((b, l) => b + l.length, 0), 0);
  const orphans = ((p && p.orphans) || []).length;
  const renamed = snap ? Object.values(snap.sourceLabels || {}).filter((l) => l.origin === 'local').length : 0;
  return {
    profiles: { n: snap && !snap.blind ? (snap.profiles || []).length : '' },
    sets: { n: sets.length, attention: setsError ? 'unreadable' : '' },
    bands: { n: !snap || snap.blind ? '' : snap.peqOff ? 'off' : (snap.peq || []).length },
    outputs: { n: snap && !snap.blind && snap.trims ? outputsChanged() || '' : '' },
    inputs: { n: renamed ? `${renamed} yours` : '' },
    groups: { n: groups ? groups.length : '', attention: groups && groups.some((g) => (g.missing || []).length) ? 'a member was deleted' : '' },
    cals: { n: cals ? cals.length : '' },
    notes: { n: noteCount, attention: orphans ? `${plural(orphans, 'orphan')}` : '' },
    archived: { n: measurements ? measurements.filter((m) => m.archived).length : '' },
    data: { n: '' },
  };
}

function renderIndex() {
  const ol = $('#index');
  const jump = $('#jump');
  const c = counts();
  if (!ol.children.length) {
    for (const s of document.querySelectorAll('.inv-sec')) {
      ol.append(el('li', {}, el('a', { href: `#${s.id}`, 'data-sec': s.id }, el('span', { class: 'ix-name', text: s.dataset.title }), el('span', { class: 'ix-n' }))));
      jump.append(el('option', { value: s.id, text: s.dataset.title }));
    }
  }
  for (const a of ol.querySelectorAll('a')) {
    const k = c[a.dataset.sec] || {};
    const n = a.querySelector('.ix-n');
    n.textContent = k.attention || (k.n === '' || k.n === undefined ? '' : String(k.n));
    a.dataset.attention = String(Boolean(k.attention));
  }
}

// ---- wiring -----------------------------------------------------------------------------------------------------

// force: the redraw answers the user's own action in the menu or picker (an added member), so it is not put off.
function renderAll({ force = false } = {}) {
  // A row being edited keeps its field: a push that redraws mid-typing would lose what was typed.
  const active = document.activeElement;
  // An open menu or a picker in use would be torn down under the user's hand by an update from elsewhere: wait.
  if (!force && (document.querySelector('#main .menu') || (active && active.tagName === 'SELECT' && active.closest('#main')))) {
    pendingRender = true;
    return;
  }
  pendingRender = false;
  if (editing && active && active.closest && active.closest('.rename') && active.tagName === 'INPUT') {
    renderIndex();
    return;
  }
  document.body.dataset.blind = String(blindNow());
  $('#blind-banner').hidden = !blindNow();
  renderProfiles();
  renderSets();
  renderEQState();
  renderBands();
  renderOutputs();
  profileNotes?.update();
  setNotes?.update();
  renderInputs();
  renderGroups();
  renderCals();
  renderNotes(prefsNow(), prefsError() || '');
  renderArchived();
  renderData();
  renderIndex();
}

let shownKey = '';
let pendingRender = false;

// How many outputs carry a trim, mute, inversion or delay.
function outputsChanged() {
  return snap.trims.filter((t, i) => t.db || t.muted || t.inverted || (snap.delays || [])[i]).length;
}

async function loadSetsError() {
  const r = await request('GET', '/api/peq/sets');
  setsError = r.error || '';
  if (setsError) renderAll();
}

function start() {
  buildOutputs();
  wireNotes();
  wireBands();
  wireSave();
  $('#eq-power').addEventListener('click', reviewPower);
  $('#unit-info').addEventListener('toggle', (e) => { if (e.currentTarget.open) loadUnit(); });
  wireImport();
  wireCalAdd();
  wireOrphansClear();
  $('#jump').addEventListener('change', () => document.getElementById($('#jump').value)?.scrollIntoView({ block: 'start' }));
  const events = new EventSource('/api/events');
  events.addEventListener('state', (e) => {
    snap = JSON.parse(e.data);
    document.body.dataset.online = String(Boolean(snap.connected));
    watchRev(snap);
    refreshReview(); // a review left open says what it would do to the unit as it is now
    // Volume and playback changes arrive here many times a minute; only what this page shows redraws it.
    const key = JSON.stringify([snap.connected, snap.profile, snap.bypassed, snap.blind, snap.profiles, snap.peq, snap.peqOff, snap.sourceLabels, snap.setupUrl, snap.trims, snap.delays]);
    if (key === shownKey && !pendingRender) return;
    // Profiles renamed, added or deleted: what they drive is read again for the new names only.
    for (const name of outputsOf.keys()) if (!(snap.profiles || []).some((p) => p.name === name)) outputsOf.delete(name);
    shownKey = key;
    renderAll();
    loadOutputs();
  });
  // A render put off while a menu or picker was open happens once the user is done with it.
  document.addEventListener('focusout', () => setTimeout(() => { if (pendingRender) renderAll(); }, 0));
  document.addEventListener('pointerup', () => setTimeout(() => { if (pendingRender) renderAll(); }, 0));
  onSets((s) => { sets = s || []; refreshReview(); renderAll(); });
  loadSetsError();
  startMeters();
  onPrefs(() => renderAll()); // notes and their error are drawn by renderAll, under the same guard
  loadPrefs();
  Promise.all([loadGroups(), loadMeasurements(), loadCals(), loadInfo()]).then(() => {
    renderAll();
    document.body.dataset.ready = '1';
  });
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState !== 'visible') return;
    Promise.all([loadGroups(), loadMeasurements(), loadCals()]).then(renderAll);
  });
}

start();
