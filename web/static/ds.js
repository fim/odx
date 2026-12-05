// DOM helpers shared by the redesigned pages: requests that never hide a failure, and toasts (with an action, e.g.
// Undo). The shell (shell.js) and the pages import this one copy.

import { noteDate } from './gwclock.js';

export const $ = (sel, root = document) => root.querySelector(sel);
export const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

/** The gateway's error without its plumbing prefixes. */
export const cleanError = (e) => String(e)
  .replace(/^unit: /, '')
  .replace(/^(invalid request|refused by the unit|bad request|conflict|not found): (compare: )?/, '');

/**
 * Sends a request; resolves to {data} or {error} (the gateway's message), never throws. opts.headers are sent too (a
 * measurement run's id: restore.js); opts.keepalive lets the request outlive the page (the one that puts back what a
 * run changed).
 */
export async function request(method, path, body, opts) {
  try {
    const res = await fetch(path, {
      method,
      headers: { ...(method === 'GET' ? {} : { 'Content-Type': 'application/json' }), ...((opts && opts.headers) || {}) }, // the gateway takes only JSON writes, a bare DELETE too
      body: method === 'GET' ? undefined : JSON.stringify(body ?? {}),
      ...(opts && opts.keepalive ? { keepalive: true } : {}),
    });
    noteDate(res.headers.get('Date')); // the gateway's clock, for the stamps in names and run ids
    const data = await res.json().catch(() => ({}));
    return res.ok ? { data } : { error: cleanError(data.error || `The gateway answered ${res.status}.`), status: res.status };
  } catch {
    return { error: 'The gateway is not responding. Check that odx serve is running.', status: 0 };
  }
}

function toastHost() {
  let host = document.getElementById('toasts');
  if (!host) {
    host = document.createElement('div');
    host.id = 'toasts';
    host.className = 'toasts';
    host.setAttribute('role', 'status');
    host.setAttribute('aria-live', 'polite');
    document.body.append(host);
  }
  return host;
}

/**
 * Shows a toast. With action and onAction it carries a button (the toast closes when it is pressed); actionWrites
 * names the write classes that button needs (writes.js), so it is disabled while one is off. Returns
 * {el, close}. key replaces an earlier toast with the same key.
 */
export function toast(text, { action, onAction, actionWrites, timeout = 8000, key } = {}) {
  const host = toastHost();
  if (key) for (const old of host.querySelectorAll(`[data-key="${CSS.escape(key)}"]`)) old.remove();
  const el = document.createElement('div');
  el.className = 'toast';
  if (key) el.dataset.key = key;
  const span = document.createElement('span');
  span.textContent = text;
  el.append(span);
  let timer;
  const close = () => { clearTimeout(timer); el.remove(); };
  if (action) {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'btn small';
    b.textContent = action;
    if (actionWrites) b.dataset.writes = actionWrites; // the write classes it needs (writes.js)
    b.addEventListener('click', async () => { close(); await onAction?.(); });
    el.append(b);
  }
  const x = document.createElement('button');
  x.type = 'button';
  x.className = 'btn quiet small';
  x.setAttribute('aria-label', 'Dismiss');
  x.textContent = '×';
  x.addEventListener('click', close);
  el.append(x);
  host.append(el);
  if (timeout) timer = setTimeout(close, timeout);
  return { el, close };
}

/** A check mark for selected tiles (selection is a ring plus this, never colour alone). */
export function checkIcon() {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('class', 'ico-check');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '2.4');
  svg.style.color = 'var(--accent)';
  const p = document.createElementNS(ns, 'path');
  p.setAttribute('d', 'M5 12l5 5 9-10');
  svg.append(p);
  return svg;
}

/**
 * Asks before a destructive or unit-changing action, in an in-page dialog: title, body (text, a Node, or a list of
 * lines shown as bullets), the confirming button's label, danger (red) or not. Resolves true when confirmed.
 */
export function confirmDialog({ title, body, confirm = 'OK', cancel = 'Cancel', danger = false } = {}) {
  return new Promise((resolve) => {
    const d = document.createElement('dialog');
    d.className = 'dlg';
    d.setAttribute('aria-labelledby', 'dlg-title');
    const h = document.createElement('h2');
    h.id = 'dlg-title';
    h.textContent = title;
    d.append(h);
    if (Array.isArray(body)) {
      const ul = document.createElement('ul');
      for (const line of body) { const li = document.createElement('li'); li.textContent = line; ul.append(li); }
      d.append(ul);
    } else if (body instanceof Node) d.append(body);
    else if (body) { const p = document.createElement('p'); p.textContent = body; d.append(p); }
    const row = document.createElement('div');
    row.className = 'dlg-actions';
    const no = document.createElement('button');
    no.type = 'button'; no.className = 'btn quiet'; no.textContent = cancel;
    const yes = document.createElement('button');
    yes.type = 'button'; yes.className = `btn ${danger ? 'danger' : 'primary'}`; yes.textContent = confirm;
    yes.dataset.confirm = '';
    row.append(no, yes);
    d.append(row);
    let answer = false;
    const done = () => { d.close(); };
    no.addEventListener('click', done);
    yes.addEventListener('click', () => { answer = true; done(); });
    d.addEventListener('close', () => { d.remove(); resolve(answer); });
    document.body.append(d);
    d.showModal();
    (danger ? no : yes).focus();
  });
}

/**
 * An overflow menu ("…") on button: items [{label, danger?, disabled?, writes?, onSelect}] (writes: the classes the
 * item needs, writes.js). Opens below the button, closes on a choice, Escape or a click elsewhere; arrow keys move
 * between items.
 */
export function overflowMenu(button, items) {
  button.setAttribute('aria-haspopup', 'menu');
  button.setAttribute('aria-expanded', 'false');
  let menu = null;
  const close = () => {
    if (!menu) return;
    menu.remove();
    menu = null;
    button.setAttribute('aria-expanded', 'false');
    document.removeEventListener('pointerdown', outside, true);
  };
  const outside = (e) => { if (menu && !menu.contains(e.target) && e.target !== button) close(); };
  button.addEventListener('click', () => {
    if (menu) { close(); return; }
    menu = document.createElement('div');
    menu.className = 'menu';
    menu.setAttribute('role', 'menu');
    const list = typeof items === 'function' ? items() : items;
    for (const it of list) {
      const b = document.createElement('button');
      b.type = 'button';
      b.setAttribute('role', 'menuitem');
      b.className = it.danger ? 'danger' : '';
      b.textContent = it.label;
      b.disabled = Boolean(it.disabled);
      if (it.writes) b.dataset.writes = it.writes; // the write classes the item needs (writes.js)
      b.addEventListener('click', () => { close(); it.onSelect?.(); });
      menu.append(b);
    }
    menu.addEventListener('keydown', (e) => {
      const bs = [...menu.querySelectorAll('button:not(:disabled)')];
      const i = bs.indexOf(document.activeElement);
      if (e.key === 'Escape') { close(); button.focus(); }
      if (e.key === 'ArrowDown') { e.preventDefault(); bs[(i + 1) % bs.length]?.focus(); }
      if (e.key === 'ArrowUp') { e.preventDefault(); bs[(i - 1 + bs.length) % bs.length]?.focus(); }
    });
    button.after(menu);
    button.setAttribute('aria-expanded', 'true');
    menu.querySelector('button:not(:disabled)')?.focus();
    document.addEventListener('pointerdown', outside, true);
  });
  return { close };
}

/**
 * A disabled action that says why, inline, with a one-click fix: reason null enables button and clears why (a
 * <p class="why">); otherwise button is disabled and why reads the reason plus, when fix is given ({label,
 * onClick, writes?}), a button that does it ("Turn on setup mode"), disabled while a write class it needs is off.
 */
export function setBlocked(button, why, reason, fix) {
  button.disabled = Boolean(reason);
  if (!why) return;
  why.textContent = '';
  why.hidden = !reason;
  if (!reason) return;
  const span = document.createElement('span');
  span.textContent = reason;
  why.append(span);
  if (fix) {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'btn small';
    b.textContent = fix.label;
    if (fix.writes) b.dataset.writes = fix.writes; // the write classes the fix needs (writes.js)
    b.addEventListener('click', fix.onClick);
    why.append(' ', b);
  }
}
