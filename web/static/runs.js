// Library › Runs: the run is the thing browsed (GET /api/runs). Each run reads as what plus when, with what it did;
// opened, its sweeps by position (left and right takes, each a link into Library › Measurements), the EQ set it made
// (into the Room EQ editor) and its validation score (into Validate). IDs, tags and groups stay in a details line.
// Read-only.

import { $, request } from './ds.js';
import { fmtWhen, runLabel, runSummary, runDetails, measurementLabel, setLabel, setDetails, RUN_KINDS } from './format.js';

/** The filter chips, in order; runs of other kinds (comparison, live, imports) show under All. */
const CHIPS = [['', 'All'], ['auto', 'Auto'], ['validate', 'Validate'], ['speaker', 'Speaker'], ['loop', 'Loop'], ['manual', 'Manual']];
/** Filters older addresses carry (Sessions, the A/B page's "review measurements"); the gateway applies them. */
const SERVER_FILTERS = ['tag', 'profile', 'eqSet', 'purpose', 'since', 'until'];
const FILTER_WORDS = { tag: 'tag', profile: 'profile', eqSet: 'EQ set', purpose: 'purpose', since: 'from', until: 'until' };

let runs = [];
let kind = '';

/** A DOM element: h('a', {href, class}, child…); strings become text. */
function h(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'text') e.textContent = v;
    else e.setAttribute(k, v === true ? '' : v);
  }
  for (const c of children.flat()) if (c !== null && c !== undefined && c !== false) e.append(c);
  return e;
}

const day = (iso) => fmtWhen(iso).split(',')[0];

function stepName(step, pos) {
  if (!step) return pos > 0 ? `Pos ${pos}` : 'Takes';
  const t = /^target-(\d+)$/.exec(step);
  const name = step === 'eq-off' ? 'EQ off' : step === 'level' ? 'Level probes' : t ? `Target round ${t[1]}` : step.replace(/-/g, ' ');
  return pos > 1 ? `${name} · pos ${pos}` : name;
}

/**
 * The sweeps as rows: one per position and step, in the run's order, each with its left and right takes, and those
 * of both speakers together (side LR: a live run's sum).
 */
function positionRows(run) {
  const rows = [];
  for (const s of run.sweeps || []) {
    const key = `${s.pos}|${s.step || ''}`;
    let row = rows.find((r) => r.key === key);
    if (!row) rows.push(row = { key, name: stepName(s.step, s.pos), L: [], R: [], LR: [] });
    row[s.side === 'L' ? 'L' : s.side === 'LR' ? 'LR' : 'R'].push(s);
  }
  return rows;
}

function pips(run, side, sweeps) {
  return h('div', { class: `pips ${side.toLowerCase()}` },
    h('span', { class: 'pips-side', 'aria-hidden': 'true', text: side === 'LR' ? 'L+R' : side }),
    sweeps.map((s) => h('a', {
      class: `pip${s.archived ? ' archived' : ''}`, href: `library.html?id=${encodeURIComponent(s.id)}`,
      title: measurementLabel(s, run), 'aria-label': measurementLabel(s, run), text: String(s.take || 1),
    })));
}

function positionsSection(run) {
  const rows = positionRows(run);
  if (!rows.length) return null;
  const both = rows.some((r) => r.LR.length); // a third column, for the run that has takes of both together
  return h('section', { class: `run-pos${both ? ' with-both' : ''}`, 'aria-label': 'Sweeps' },
    rows.map((r) => h('div', { class: 'pos-row' },
      h('span', { class: 'pos-name', text: r.name }),
      r.L.length ? pips(run, 'L', r.L) : h('span', { class: 'pips none' }),
      r.R.length ? pips(run, 'R', r.R) : h('span', { class: 'pips none' }),
      both ? (r.LR.length ? pips(run, 'LR', r.LR) : h('span', { class: 'pips none' })) : null)));
}

function setSection(run) {
  const set = run.set;
  if (!set) return null;
  const details = [setDetails(set), set.inferred ? 'matched by time: made just after this run' : ''].filter(Boolean).join(' · ');
  return h('section', { class: 'run-set' },
    h('p', { class: 'run-sec-line' }, 'Made ', h('strong', { text: setLabel(set) })),
    h('p', { class: 'run-details', text: details }),
    h('a', { class: 'btn small open-set', href: `roomeq.html?${new URLSearchParams({ set: set.name })}`, text: 'Open in Room EQ' }));
}

function scoreSection(run) {
  const sc = run.score;
  if (!sc) return null;
  const side = (name, s) => (s ? `${name} ${s.pct}% (${s.within} of ${s.of})` : '');
  const from = sc.run && sc.run !== run.id ? runs.find((r) => r.id === sc.run) : null;
  return h('section', { class: 'run-scored', 'data-pass': String(!!sc.pass) },
    h('p', { class: 'run-sec-line' }, h('strong', { class: 'score-big', text: `${sc.pct}%` }),
      ` of third octaves within ${sc.tolerance || 'tolerance'} of ${sc.target?.name || 'the target'}`),
    h('p', { class: 'run-sides', text: [side('Left', sc.left), side('Right', sc.right), side('Both (L+R)', sc.both)].filter(Boolean).join(' · ') }),
    from || (sc.run && sc.run !== run.id) ? h('p', { class: 'run-details', text: `Scored by ${from ? runLabel(from) : sc.run}, which checked the set this run made` }) : null,
    h('a', { class: 'btn small open-validate', href: `validate.html?${sc.query}`, text: 'Open in Validate' }));
}

function card(run) {
  const first = (run.sweeps || [])[0];
  const actions = [first ? h('a', { class: 'btn small quiet open-library', href: `library.html?id=${encodeURIComponent(first.id)}`, text: 'Open in Measurements' }) : null];
  if (run.kind === 'compare' && run.tags?.length) {
    actions.push(h('a', { class: 'btn small quiet', href: `measure.html?${new URLSearchParams({ tag: run.tags[0], purpose: 'validation' })}`, text: 'Measure again with this tag' }));
  }
  const score = run.score && Number.isFinite(run.score.pct) ? h('span', { class: 'run-score', 'data-pass': String(!!run.score.pass), text: `${run.score.pct}%` }) : null;
  const details = h('details', {},
    h('summary', {},
      h('div', { class: 'run-head' }, h('h3', { class: 'run-label', text: runLabel(run) }), score),
      h('p', { class: 'run-sum', text: runSummary(run) }),
      h('p', { class: 'run-details', text: runDetails(run) })),
    h('div', { class: 'run-body' },
      positionsSection(run), setSection(run), scoreSection(run),
      run.notes?.length ? h('ul', { class: 'run-notes' }, run.notes.map((n) => h('li', { text: n }))) : null,
      h('div', { class: 'run-actions' }, actions)));
  details.addEventListener('toggle', () => {
    const q = new URLSearchParams(location.search);
    if (details.open) q.set('run', run.id);
    else if (q.get('run') === run.id) q.delete('run');
    saveURL(q);
  });
  return h('li', { class: 'run card', 'data-id': run.id, 'data-kind': run.kind, 'data-archived': run.archived ? 'true' : undefined }, details);
}

function saveURL(q) {
  const s = q.toString();
  history.replaceState(null, '', `${location.pathname}${s ? `?${s}` : ''}`);
}

function renderChips() {
  const host = $('#kinds');
  host.textContent = '';
  for (const [k, name] of CHIPS) {
    const n = k ? runs.filter((r) => r.kind === k).length : runs.length;
    const b = h('button', { type: 'button', 'data-kind': k, 'aria-pressed': String(k === kind) }, `${name} `, h('span', { class: 'mono', text: String(n) }));
    b.addEventListener('click', () => { kind = k; const q = new URLSearchParams(location.search); if (k) q.set('kind', k); else q.delete('kind'); saveURL(q); renderChips(); applyKind(); });
    host.append(b);
  }
}

function applyKind() {
  let shown = 0;
  for (const li of document.querySelectorAll('#runs .run')) {
    const on = !kind || li.dataset.kind === kind;
    li.hidden = !on;
    if (on) shown++;
  }
  // A day heading shows while any of its runs does.
  for (const d of document.querySelectorAll('#runs .run-day')) {
    let n = d.nextElementSibling;
    let any = false;
    while (n && !n.classList.contains('run-day')) { any = any || !n.hidden; n = n.nextElementSibling; }
    d.hidden = !any;
  }
  const empty = $('#runs-empty');
  empty.hidden = shown > 0;
  if (!shown) {
    empty.textContent = runs.length
      ? `No ${(RUN_KINDS[kind] || 'runs').toLowerCase()}s here. Pick All to see every run.`
      : 'No runs yet. Measure your speakers or your seat on Tune, and each go shows up here.';
  }
}

function renderFilter(q) {
  const on = SERVER_FILTERS.filter((k) => q.get(k));
  const el = $('#runs-filter');
  el.hidden = !on.length;
  el.textContent = '';
  if (!on.length) return;
  const words = on.map((k) => `${FILTER_WORDS[k]} ${/^(since|until)$/.test(k) ? fmtWhen(q.get(k)) : q.get(k)}`).join(', ');
  const all = h('button', { type: 'button', class: 'link-btn', text: 'Show all runs' });
  all.addEventListener('click', () => {
    const next = new URLSearchParams(location.search);
    for (const k of SERVER_FILTERS) next.delete(k);
    saveURL(next);
    load();
  });
  el.append(`Showing runs with ${words}. `, all);
}

async function load() {
  const q = new URLSearchParams(location.search);
  kind = CHIPS.some(([k]) => k && k === q.get('kind')) ? q.get('kind') : '';
  const sq = new URLSearchParams();
  for (const k of SERVER_FILTERS) if (q.get(k)) sq.set(k, q.get(k));
  renderFilter(q);
  const r = await request('GET', `/api/runs${sq.toString() ? `?${sq}` : ''}`);
  const list = $('#runs');
  list.textContent = '';
  if (r.error) {
    runs = [];
    renderChips();
    $('#runs-empty').hidden = false;
    $('#runs-empty').textContent = `Runs could not be read: ${r.error}`;
    return;
  }
  runs = r.data.runs || [];
  let lastDay = '';
  for (const run of runs) {
    const d = day(run.at);
    if (d !== lastDay) {
      list.append(h('li', { class: 'run-day', role: 'presentation' }, h('h2', { text: d })));
      lastDay = d;
    }
    list.append(card(run));
  }
  renderChips();
  applyKind();
  const open = q.get('run') && list.querySelector(`.run[data-id="${CSS.escape(q.get('run'))}"]`);
  if (open) {
    open.hidden = false;
    open.querySelector('details').open = true;
    open.scrollIntoView({ block: 'start' });
  }
}

async function init() {
  await load();
  document.body.dataset.ready = '1';
}

init();
