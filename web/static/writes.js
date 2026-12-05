// Write classes (docs/DESIGN.md, "Write classes"). The gateway makes only the writes its `odx serve --writes` allows
// and says which in the snapshot's `writes`; anything else it refuses (403). A control that would make a write is
// tagged data-writes="<class> [<class>…]" (all the classes it needs): while one of them is off, the shell keeps it
// disabled, whatever the page does, with why in its title, rather than letting the listener meet the refusal.
// Imported by the shell and by the mock gateway (web/test), which refuses the same way.

/** The classes, in the order they are listed everywhere (internal/writes). */
export const CLASSES = ['level', 'stream', 'tone', 'profile', 'measure'];

/** What each class changes, as internal/writes says it. */
export const DESCRIBE = {
  level: 'volume, mute and input',
  stream: 'playback through the streamer and the network player',
  tone: 'EQ, trims, delays, room EQ and undo',
  profile: 'profile selection, bypass and the profiles on the unit',
  measure: 'setup mode, sweeps, test signals, live measurement and comparisons',
};

/** The gateway's reason for a refused write needing class c, or the classes in a list (writes.Set.Refusal). */
export function refusal(cs) {
  const l = CLASSES.filter((c) => (Array.isArray(cs) ? cs : [cs]).includes(c));
  const parts = l.map((c) => `${c} (${DESCRIBE[c]})`);
  const what = parts.length > 1 ? `classes ${parts.slice(0, -1).join(', ')} and ${parts.at(-1)}` : `class ${parts[0]}`;
  return `writes of ${what} are off on this gateway: start odx serve with --writes ${l.join(',')} (or all; env ODX_WRITES) to allow them`;
}

/**
 * The classes that are off for a snapshot. A gateway from before write classes sends no `writes` and makes every
 * write, so nothing is off.
 */
export function offClasses(state) {
  if (!state || !Array.isArray(state.writes)) return [];
  return CLASSES.filter((c) => !state.writes.includes(c));
}

/** Why a control needing classes is off, for its title; '' when all of them are allowed. */
export function whyOff(off, classes) {
  const missing = classes.filter((c) => off.includes(c));
  if (!missing.length) return '';
  const what = missing.map((c) => DESCRIBE[c]).join('; ');
  return `Off on this gateway: it makes no ${missing.join(' or ')} writes (${what}). Start odx serve with --writes ${missing.join(',')} to allow them.`;
}

/** The shell's one-line summary for the status strip: null when everything is allowed. */
export function summary(off) {
  if (!off.length) return null;
  if (off.length === CLASSES.length) return { text: 'Read-only', title: 'This gateway makes no writes to the unit or its streamer. Start odx serve with --writes (all, or some of level,stream,tone,profile,measure) to allow them.' };
  return { text: `Off: ${off.join(', ')}`, title: `This gateway makes no ${off.join(', ')} writes. Start odx serve with --writes listing the classes to allow (or all).` };
}

let off = [];
let observer = null;
const FORM = 'button, input, select, textarea';

const classesOf = (el) => (el.dataset.writes || '').split(/\s+/).filter(Boolean);

/** Whether the page has the control off: disabled, or aria-disabled for one that is not a form element. */
const pageOff = (el, form) => (form ? el.disabled : el.getAttribute('aria-disabled') === 'true');

// The guard's own changes of disabled / aria-disabled not yet seen by the observer, per element: any other change is
// the page's, and says what the page wants once the class is allowed again.
const own = new WeakMap();

/** Sets the control off or on as the guard, counting the change so the observer does not take it for the page's. */
function setOff(el, form, value) {
  if (pageOff(el, form) === value) return;
  own.set(el, (own.get(el) || 0) + 1);
  if (form) el.disabled = value;
  else el.setAttribute('aria-disabled', String(value));
}

/** Brings one tagged element in line with what is off. */
function apply(el) {
  const why = whyOff(off, classesOf(el));
  const form = el.matches(FORM);
  if (why) {
    if (!el.hasAttribute('data-writes-off')) el.setAttribute('data-writes-off', pageOff(el, form) ? 'was-off' : 'was-on');
    const title = el.getAttribute('title');
    if (title !== why) { // the page's own title (set now, or before) is kept for when the class is allowed again
      if (title === null) delete el.dataset.writesTitle;
      else el.dataset.writesTitle = title;
      el.setAttribute('title', why);
    }
    setOff(el, form, true);
  } else if (el.hasAttribute('data-writes-off')) {
    const was = el.getAttribute('data-writes-off') === 'was-off';
    el.removeAttribute('data-writes-off');
    setOff(el, form, was);
    if ('writesTitle' in el.dataset) { el.setAttribute('title', el.dataset.writesTitle); delete el.dataset.writesTitle; } else el.removeAttribute('title');
  }
}

/** One attribute record: a change of disabled / aria-disabled the guard did not make is the page's intent. */
function observed(r) {
  const el = r.target;
  if (!el.matches?.('[data-writes], [data-writes-off]')) return;
  if (r.attributeName === 'disabled' || r.attributeName === 'aria-disabled') {
    const n = own.get(el) || 0;
    if (n > 0) own.set(el, n - 1);
    else if (el.hasAttribute('data-writes-off')) el.setAttribute('data-writes-off', pageOff(el, el.matches(FORM)) ? 'was-off' : 'was-on');
  }
  apply(el);
}

function applyAll(root = document) {
  if (root.matches?.('[data-writes]')) apply(root);
  for (const el of root.querySelectorAll?.('[data-writes]') || []) apply(el);
}

/**
 * Keeps every control tagged data-writes in line with the snapshot: disabled (or aria-disabled) with why while a
 * class it needs is off, and as the page last wanted it once all are allowed again. Pages re-enable controls as they
 * render: a tagged control re-enabled while off is disabled again at once (the page's wish is kept for later), and a
 * click on anything tagged and off goes nowhere.
 */
export function guardWrites(state) {
  off = offClasses(state);
  document.documentElement.dataset.writesOff = off.join(' ');
  if (!observer) {
    observer = new MutationObserver((records) => {
      for (const r of records) {
        if (r.type === 'attributes') { observed(r); continue; }
        for (const n of r.addedNodes) if (n.nodeType === 1) applyAll(n);
      }
    });
    observer.observe(document.documentElement, { subtree: true, childList: true, attributes: true, attributeFilter: ['disabled', 'aria-disabled', 'title', 'data-writes'] });
    // Controls that are not form elements (the volume fader) take pointers, keys and the wheel; Tab still moves on.
    for (const type of ['click', 'change', 'input', 'submit', 'pointerdown', 'wheel', 'keydown']) {
      document.addEventListener(type, (e) => {
        if (type === 'keydown' && e.key === 'Tab') return;
        const el = e.target.closest?.('[data-writes]');
        if (el && whyOff(off, classesOf(el))) { e.preventDefault(); e.stopImmediatePropagation(); }
      }, { capture: true, passive: false });
    }
  }
  applyAll();
}
