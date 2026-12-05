// Formatting shared by every page: one display name per profile, en-GB 24-hour dates, dB with a real minus sign,
// which EQ set is on the unit, input names, and the band diff a page shows before it writes. Pure: no DOM, so it is
// tested in node (web/test/format.test.mjs).

export const MIN_DB = -127.5;

/** The inputs, with their default names and kind, in the order the Listen page groups them. */
export const SOURCES = [
  { id: 'optical1', name: 'Optical 1', kind: 'Digital' },
  { id: 'optical2', name: 'Optical 2', kind: 'Digital' },
  { id: 'coax', name: 'Coax', kind: 'Digital' },
  { id: 'aes', name: 'AES', kind: 'Digital' },
  { id: 'usb', name: 'USB', kind: 'Digital' },
  { id: 'rca', name: 'RCA', kind: 'Analogue' },
  { id: 'xlr', name: 'XLR', kind: 'Analogue' },
  { id: 'phono', name: 'Phono', kind: 'Analogue' },
  { id: 'streaming', name: 'Streaming', kind: 'Network' },
];

export const minus = (s) => String(s).replace(/-/g, '−');

/** One display name per profile: "maple_v3_micstand" → "maple v3 micstand". */
export function displayName(name) {
  return String(name ?? '').replace(/_+/g, ' ').replace(/\s+/g, ' ').trim();
}

/**
 * A moment as "9 Nov, 22:53" (en-GB, 24-hour), with the year when it is not the current one. Options: seconds,
 * timeZone (tests), now (tests).
 */
export function fmtWhen(t, { seconds = false, timeZone, now = new Date() } = {}) {
  const d = t instanceof Date ? t : new Date(t);
  if (Number.isNaN(d.getTime())) return '';
  const tz = timeZone ? { timeZone } : {};
  const year = (x) => new Intl.DateTimeFormat('en-GB', { year: 'numeric', ...tz }).format(x);
  const date = new Intl.DateTimeFormat('en-GB', { day: 'numeric', month: 'short', ...(year(d) !== year(now) ? { year: 'numeric' } : {}), ...tz }).format(d);
  const time = new Intl.DateTimeFormat('en-GB', { hour: '2-digit', minute: '2-digit', ...(seconds ? { second: '2-digit' } : {}), hourCycle: 'h23', ...tz }).format(d);
  return `${date}, ${time}`;
}

// ---- names: what plus when --------------------------------------------------------------------------------------

const TARGET_SHORT = { harman2013: 'Harman', bk1974: 'B&K', 'dolby-music': 'Dolby', default: 'Default', flat: 'Flat' };

/** A target curve's short name, for labels: "Harman", "B&K"; a custom target by its own name. */
export function targetShort(t) {
  if (!t) return '';
  return TARGET_SHORT[t.id] || t.name || t.id || '';
}

// A stamp in a name, as the gateway and the Tune runs write them: "2026-11-11 18:21", local time.
const STAMP = /\s*(\d{4})-(\d{2})-(\d{2})[ T](\d{2}):(\d{2})\s*$/;

/** When a set was made: its stored creation time, else the stamp at the end of its name; null when neither. */
export function setWhen(set) {
  if (set?.created) {
    const d = new Date(set.created);
    if (!Number.isNaN(d.getTime())) return d;
  }
  const m = STAMP.exec(set?.name || '');
  return m ? new Date(+m[1], +m[2] - 1, +m[3], +m[4], +m[5]) : null;
}

/** "11 Nov 18:21" (the year when not this one): fmtWhen without its comma, for "what · when" labels. */
const whenShort = (d, opts) => fmtWhen(d, opts).replace(', ', ' ');

/**
 * An EQ set as people read it: what it is plus when it was made ("Harman · 11 Nov 18:21"); a set with no target
 * reads as its name less the stamp plus when ("auto · 10 Nov 21:04"); one with neither, as its name. The stored name
 * stays the set's identity and goes in setDetails.
 */
export function setLabel(set, opts = {}) {
  if (!set) return '';
  const when = setWhen(set);
  const what = targetShort(set.target) || displayName(String(set.name || '').replace(STAMP, '').replace(/^target\s+/i, ''));
  return when ? `${what || displayName(set.name)} · ${whenShort(when, opts)}` : displayName(set.name);
}

/** The details line under a set's label: its stored name, and where its target came from when it was guessed. */
export function setDetails(set) {
  if (!set) return '';
  return [set.name, set.target?.inferred ? 'target read from the name' : ''].filter(Boolean).join(' · ');
}

/** dB to one decimal with a real minus sign; −∞ at the unit's floor. sign: a + on positive values. */
export function fmtDb(db, { sign = false, digits = 1 } = {}) {
  if (db <= MIN_DB) return '−∞';
  const v = Math.abs(db) < 0.5 * 10 ** -digits ? 0 : db;
  return (sign && v > 0 ? '+' : '') + minus(v.toFixed(digits));
}

export const fmtHz = (hz) => (hz >= 1000 ? `${+(hz / 1000).toFixed(2)} kHz` : `${Math.round(hz)} Hz`);

const bandKey = (x) => `${x.channel || ''}|${x.Fc.toFixed(1)}|${x.dB.toFixed(2)}|${x.Q.toFixed(3)}`;

/** Band lists equal regardless of order, to the precision the unit keeps. */
export function sameBands(a = [], b = []) {
  return a.length === b.length && a.map(bandKey).sort().join(';') === b.map(bandKey).sort().join(';');
}

const plural = (n, one) => `${n} ${one}${n === 1 ? '' : 's'}`;

/**
 * What EQ the unit has, from a snapshot and the saved sets: {kind: set|custom|off|none|hidden, name?, bands, text}.
 */
export function eqStatus(state, sets = []) {
  if (!state || state.blind) return { kind: 'hidden', bands: 0, text: 'Hidden' };
  if (state.peqOff) return { kind: 'off', bands: 0, text: 'Off' };
  const peq = state.peq || [];
  const set = sets.find((s) => sameBands(s.bands, peq));
  if (set) return { kind: 'set', name: set.name, bands: peq.length, text: setLabel(set), details: setDetails(set) };
  if (!peq.length) return { kind: 'none', bands: 0, text: 'No bands' };
  return { kind: 'custom', bands: peq.length, text: `Custom, ${plural(peq.length, 'band')}` };
}

/** An input's shown name: the gateway's label (local or the unit's own) when it has one, else the default. */
export function sourceName(state, id) {
  const label = state?.sourceLabels?.[id]?.label;
  if (label) return label;
  if (id === 'setup') return 'Setup mode';
  return SOURCES.find((s) => s.id === id)?.name || id || '–';
}

const chName = (c) => (c === 'L' ? 'Left' : c === 'R' ? 'Right' : 'Both');

/** What changes from one band list to another, for the review before a write: changed, removed, added. */
export function bandDiff(from = [], to = []) {
  const left = [...to];
  const changed = [];
  const removed = [];
  for (const a of from) {
    const exact = left.findIndex((b) => bandKey(b) === bandKey(a));
    if (exact >= 0) { left.splice(exact, 1); continue; }
    const near = left.findIndex((b) => (b.channel || '') === (a.channel || '') && Math.abs(b.Fc - a.Fc) < 0.5);
    if (near >= 0) {
      const b = left.splice(near, 1)[0];
      const q = Math.abs(a.Q - b.Q) >= 0.005 ? `, Q ${a.Q.toFixed(2)} → ${b.Q.toFixed(2)}` : '';
      changed.push({ kind: 'changed', band: b, text: `${chName(a.channel)} ${fmtHz(a.Fc)}: ${fmtDb(a.dB)} → ${fmtDb(b.dB)} dB${q}` });
    } else {
      removed.push({ kind: 'removed', band: a, text: `${chName(a.channel)} ${fmtHz(a.Fc)} ${fmtDb(a.dB)} dB, Q ${a.Q.toFixed(2)}` });
    }
  }
  const added = left.map((b) => ({ kind: 'added', band: b, text: `${chName(b.channel)} ${fmtHz(b.Fc)} ${fmtDb(b.dB)} dB, Q ${b.Q.toFixed(2)}` }));
  return [...changed, ...removed, ...added];
}

/** The deepest cut in a band list, or null. */
export function deepestCut(bands = []) {
  return bands.reduce((m, b) => (b.dB < 0 && (!m || b.dB < m.dB) ? b : m), null);
}

export { plural };

// ---- runs and measurements: what plus when (GET /api/runs; docs/DESIGN.md "Runs") ------------------------------

/** What each kind of run is called. */
export const RUN_KINDS = {
  auto: 'Auto run', validate: 'Validation', speaker: 'Speaker run', manual: 'Manual run', loop: 'Seat loop',
  compare: 'During a comparison', live: 'Live music', import: 'Imported',
};

/** A run as people read it: "Auto run · 11 Nov 18:28". */
export function runLabel(run, opts = {}) {
  if (!run) return '';
  return `${RUN_KINDS[run.kind] || 'Run'} · ${whenShort(run.at, opts)}`;
}

/** What a run did: "14 sweeps · 3 positions · made Harman · 11 Nov 18:35 · scored 92%". */
export function runSummary(run, opts = {}) {
  if (!run) return '';
  const parts = [plural(run.count || 0, 'sweep')];
  if (run.positions > 0) parts.push(plural(run.positions, 'position'));
  if (run.set) parts.push(`made ${setLabel(run.set, opts)}`);
  if (run.score && Number.isFinite(run.score.pct)) parts.push(`scored ${run.score.pct}%`);
  return parts.join(' · ');
}

const INFERRED_FROM = { name: 'grouped by the names', tag: 'grouped by the tag', group: 'grouped by the group', time: 'grouped by time' };

/** The details line under a run: its ID, tags and groups, and how it was put together when it was not recorded. */
export function runDetails(run) {
  if (!run) return '';
  const tags = run.tags || [];
  const groups = (run.groups || []).filter((g) => !tags.includes(g));
  return [run.id, ...tags.map((t) => `tag ${t}`), ...groups.map((g) => `group ${g}`), run.inferred ? INFERRED_FROM[run.inferredFrom] || 'inferred' : '']
    .filter(Boolean).join(' · ');
}

const SUBJECT_WORDS = { seat: 'Seat', speaker: 'Speaker 1 m', driver: 'Near-field' };

const stepWords = (step) => {
  if (!step) return '';
  if (step === 'eq-off') return 'EQ off';
  if (step === 'level') return 'level probe';
  const t = /^target-(\d+)$/.exec(step);
  return t ? `target round ${t[1]}` : step.replace(/-/g, ' ');
};

/**
 * A measurement as people read it: what it measured, the seat position, side, step or take, and when ("Seat · pos 2 ·
 * L · take 1 · 11 Nov 18:29", "Speaker 1 m · L · 11 Nov 15:00"). The run (GET /api/runs) places it; without one, the
 * run stored in its context does. opts: subject (what the page read it as), and fmtWhen's.
 */
export function measurementLabel(m, run, opts = {}) {
  if (!m) return '';
  const sweep = (run && (run.sweeps || []).find((s) => s.id === m.id)) || (m.context && m.context.run) || null;
  const subject = (sweep && sweep.subject) || opts.subject || (m.context && m.context.subject) || (m.channel < 0 ? 'seat' : 'speaker');
  // −3 is both speakers together (measlib BOTH), which a run's sweep calls LR.
  const side = (sweep && sweep.side) || (m.channel === -3 ? 'LR' : m.channel === -1 || (m.channel >= 0 && m.channel % 2 === 0) ? 'L' : 'R');
  const parts = [SUBJECT_WORDS[subject] || subject];
  if (sweep && subject === 'seat' && sweep.pos > 0) parts.push(`pos ${sweep.pos}`);
  parts.push(side === 'LR' ? 'L+R' : side);
  if (sweep) {
    const step = stepWords(sweep.step);
    if (step) parts.push(step);
    if (sweep.take > 0 && (!step || sweep.take > 1)) parts.push(`take ${sweep.take}`);
  }
  parts.push(whenShort(m.at, opts));
  return parts.join(' · ');
}

/** The details line under a measurement: its stored name, its ID and its tag. */
export function measurementDetails(m) {
  if (!m) return '';
  const tag = m.context && m.context.tag;
  return [m.name, m.id, tag ? `tag ${tag}` : ''].filter(Boolean).join(' · ');
}

// ---- the gateway as a player (play.html, Listen's now-playing widget) ------------------------------------------------

const STREAM_SOURCES = { squeezebox: 'Roon / Squeezebox', upnp: 'UPnP', airplay: 'AirPlay', spotify: 'Spotify' };

/** A streamer session's source as shown: "squeezebox" → "Roon / Squeezebox"; an unknown one by its own id. */
export const streamSource = (id) => STREAM_SOURCES[id] || id || '';

/** A sample rate as "44.1 kHz", "48 kHz", "176.4 kHz". */
export const fmtRate = (hz) => `${Number((hz / 1000).toFixed(1))} kHz`;

/** A session's format line: "44.1 kHz · 16 bit", with the codec in front when the gateway names one. */
export function fmtFormat(f, codec) {
  if (!f || !f.rate) return '';
  const rate = [codec ? String(codec).toUpperCase() : '', fmtRate(f.rate)].filter(Boolean).join(' ');
  return [rate, f.bits ? `${f.bits} bit` : ''].filter(Boolean).join(' · ');
}

/** A position in a track as "1:01", "1:02:03". */
export function fmtClock(ms) {
  const s = Math.max(0, Math.floor((ms || 0) / 1000));
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), sec = String(s % 60).padStart(2, '0');
  return h ? `${h}:${String(m).padStart(2, '0')}:${sec}` : `${m}:${sec}`;
}

/** How far the wireless output runs behind the controller: "about 3 s behind"; empty when not known. */
export function fmtDelay(ms) {
  if (!(ms > 0)) return '';
  return ms < 950 ? 'under a second behind' : `about ${Math.round(ms / 1000)} s behind`;
}
