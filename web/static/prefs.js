// Favourites, notes and input names, shared by every page. The gateway keeps them (GET /api/prefs); a page loads
// them once, again whenever the snapshot's prefsRev moves (another phone, the CLI or MCP changed them), and after its
// own writes. Nothing here says what a blind comparison plays.

const listeners = new Set();
let data = null; // the last /api/prefs answer
let error = ''; // why it could not be read, from the gateway
let rev = null; // the prefsRev the data was loaded at
let loading = 0; // counts reads

export const KINDS = { profile: 'profile', eqset: 'eqset', compare: 'compare', measurement: 'measurement' };
export const MAX_NOTE = 500; // internal/prefs.MaxNoteLen
export const MAX_LABEL = 32; // internal/prefs.MaxLabelLen

const cleanError = (e) => String(e).replace(/^(unit: )?(invalid request: )?/, '').replace(/^(bad request|not found|conflict|storage): /, '');

async function request(method, path, body) {
  try {
    const res = await fetch(path, {
      method,
      headers: method === 'GET' ? {} : { 'Content-Type': 'application/json' }, // the gateway takes only JSON writes, a bare DELETE too
      body: method === 'GET' ? undefined : JSON.stringify(body ?? {}),
    });
    const out = await res.json().catch(() => ({}));
    return res.ok ? { data: out } : { error: cleanError(out.error || `The gateway answered ${res.status}.`) };
  } catch {
    return { error: 'The gateway is not responding.' };
  }
}

/** Reads the preferences now; every subscriber is told. */
export async function loadPrefs() {
  const n = ++loading; // only the newest answer is applied: a read started before a write must not undo it
  const r = await request('GET', '/api/prefs');
  if (n !== loading) return data;
  data = r.data || null;
  error = r.error || '';
  for (const fn of listeners) fn(data, error);
  return data;
}

/** Calls fn(data, error) now if loaded and after every load. Returns the unsubscribe function. */
export function onPrefs(fn) {
  listeners.add(fn);
  if (data || error) fn(data, error);
  return () => listeners.delete(fn);
}

/** Reloads when a snapshot says the preferences changed since they were read. */
export function watchRev(state) {
  if (!state || state.prefsRev === undefined || state.prefsRev === rev) return;
  const first = rev === null;
  rev = state.prefsRev;
  if (!first || !data) loadPrefs();
}

export const prefsNow = () => data;
export const prefsError = () => error;

export function isFav(kind, name) {
  return Boolean(data?.favourites?.[kind]?.includes(name));
}

/** Items with the favourites first, each group in its own order. */
export function favFirst(items, kind, nameOf = (x) => x) {
  return [...items.filter((x) => isFav(kind, nameOf(x))), ...items.filter((x) => !isFav(kind, nameOf(x)))];
}

/** A picker option's text: starred when it is a favourite. */
export const starred = (kind, name, text = name) => (isFav(kind, name) ? `★ ${text}` : text);

/** Marks or unmarks a favourite; returns an error message or ''. */
export async function setFav(kind, name, on) {
  const r = await request('PUT', '/api/prefs/favourite', { kind, name, on });
  await loadPrefs();
  return r.error || '';
}

export function notesOf(kind, name) {
  return data?.notes?.[kind]?.[name] || [];
}

/** The shown name of an input from a snapshot: local, the unit's own, or the default (one rule: format.js). */
export { sourceName } from './format.js';

/** Sets (label) or clears (null) an input's local name; returns an error message or ''. */
export async function renameSource(source, label) {
  const r = await request('PUT', '/api/prefs/source-label', { source, label });
  await loadPrefs();
  return r.error || '';
}

// ---- the device a note was written on ----------------------------------------------------------------------------

/** A short name for this device, remembered per browser; derived from the platform until the user sets one. */
export function deviceLabel() {
  try {
    const saved = localStorage.getItem('odx-device');
    if (saved) return saved;
  } catch { /* storage blocked: fall through */ }
  const ua = navigator.userAgent;
  if (/iPhone/.test(ua)) return 'iPhone';
  if (/iPad/.test(ua)) return 'iPad';
  if (/Android/.test(ua)) return 'Android';
  if (/Macintosh/.test(ua)) return 'Mac';
  if (/Windows/.test(ua)) return 'Windows';
  return '';
}

// ---- notes ------------------------------------------------------------------------------------------------------

const when = (iso) => new Date(iso).toLocaleString(undefined, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });

/**
 * A notes log for one item, as a disclosure: the notes oldest first, each editable and deletable, and a field to add
 * one. `target()` returns {kind, name, title} or null (nothing to note on now: the panel hides). Call the returned
 * `update()` when the target may have changed, and `close()` when the panel is thrown away.
 */
export function notesPanel(mount, target, { open = false } = {}) {
  const box = document.createElement('details');
  box.className = 'notes';
  box.open = open;
  box.innerHTML = `<summary><span class="notes-title"></span><span class="notes-count"></span></summary>
    <ol class="notes-log"></ol>
    <p class="notes-error" role="alert" hidden></p>
    <form class="note-add">
      <label class="sr-only">New note</label>
      <textarea rows="2" maxlength="${MAX_NOTE}" placeholder="What did you hear?"></textarea>
      <button type="submit" class="key small">Add note</button>
    </form>`;
  mount.append(box);
  const form = box.querySelector('.note-add');
  const field = form.querySelector('textarea');
  const fail = (msg) => {
    const p = box.querySelector('.notes-error');
    p.textContent = msg;
    p.hidden = !msg;
  };
  let editing = ''; // the note being edited, by ID
  let confirming = ''; // the note whose delete waits for a second tap
  let shown = null;
  let drawn = ''; // what the log was last drawn from

  function row(n) {
    const li = document.createElement('li');
    li.className = 'note';
    li.dataset.noteId = n.id;
    const t = document.createElement('time');
    t.dateTime = n.at;
    t.textContent = when(n.at);
    const by = [n.author, n.edited ? `edited ${when(n.edited)}` : ''].filter(Boolean).join(', ');
    if (editing === n.id) {
      const f = document.createElement('form');
      f.className = 'note-edit';
      const ta = document.createElement('textarea');
      ta.rows = 2;
      ta.maxLength = MAX_NOTE;
      ta.value = n.text;
      ta.setAttribute('aria-label', 'Note text');
      const save = document.createElement('button');
      save.type = 'submit';
      save.className = 'key small';
      save.textContent = 'Save note';
      const cancel = document.createElement('button');
      cancel.type = 'button';
      cancel.className = 'text-action';
      cancel.textContent = 'Cancel';
      cancel.addEventListener('click', () => { editing = ''; render(); });
      f.addEventListener('submit', async (e) => {
        e.preventDefault();
        const r = await request('PUT', `/api/prefs/notes/${encodeURIComponent(n.id)}`, { text: ta.value });
        fail(r.error || '');
        if (!r.error) { editing = ''; await loadPrefs(); }
      });
      f.append(ta, save, cancel);
      li.append(t, f);
      queueMicrotask(() => ta.focus());
      return li;
    }
    const p = document.createElement('p');
    p.className = 'note-text';
    p.textContent = n.text;
    const meta = document.createElement('span');
    meta.className = 'note-by';
    meta.textContent = by;
    const actions = document.createElement('span');
    actions.className = 'note-actions';
    const edit = document.createElement('button');
    edit.type = 'button';
    edit.className = 'text-action';
    edit.dataset.noteEdit = n.id;
    edit.textContent = 'Edit';
    edit.addEventListener('click', () => { editing = n.id; confirming = ''; render(); });
    const del = document.createElement('button');
    del.type = 'button';
    del.className = 'text-action note-delete';
    del.dataset.noteDelete = n.id;
    del.textContent = confirming === n.id ? 'Delete this note' : 'Delete';
    del.dataset.confirm = String(confirming === n.id);
    del.addEventListener('click', async () => {
      if (confirming !== n.id) { confirming = n.id; render(); return; }
      confirming = '';
      const r = await request('DELETE', `/api/prefs/notes/${encodeURIComponent(n.id)}`);
      fail(r.error || '');
      await loadPrefs();
    });
    actions.append(edit, del);
    li.append(t, p, meta, actions);
    return li;
  }

  function render() {
    const tg = target();
    box.hidden = !tg;
    if (!tg) return;
    if (shown && (shown.kind !== tg.kind || shown.name !== tg.name)) { editing = ''; confirming = ''; field.value = ''; fail(''); }
    shown = tg;
    const notes = notesOf(tg.kind, tg.name);
    // Pages call this on every snapshot (several a second while the volume moves): redraw only what changed, so a
    // note being edited keeps what has been typed.
    const sig = JSON.stringify([tg, notes, editing, confirming, prefsError()]);
    if (sig === drawn) return;
    drawn = sig;
    box.dataset.kind = tg.kind;
    box.dataset.name = tg.name;
    box.querySelector('.notes-title').textContent = tg.title || 'Notes';
    box.querySelector('.notes-count').textContent = notes.length ? String(notes.length) : '';
    const log = box.querySelector('.notes-log');
    log.replaceChildren(...notes.map(row));
    log.hidden = !notes.length;
    if (prefsError()) fail(`Notes are unavailable: ${prefsError()}`);
  }

  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const tg = target();
    const text = field.value.trim();
    if (!tg || !text) return;
    const body = { kind: tg.kind, name: tg.name, text };
    const author = deviceLabel();
    if (author) body.author = author;
    const r = await request('POST', '/api/prefs/notes', body);
    fail(r.error || '');
    if (!r.error) field.value = '';
    await loadPrefs();
  });
  const stop = onPrefs(render);
  render();
  return { update: render, element: box, close: () => { stop(); box.remove(); } };
}
