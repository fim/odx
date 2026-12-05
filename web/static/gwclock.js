// The gateway's clock and zone. Run ids ("auto-20261112-090507") and the stamps in names ("before 2026-11-12 09:05")
// are read back by the gateway in its own zone, so they are written in it: the zone comes from the snapshot's
// updatedAt (the gateway stamps it with its local offset), the clock from the Date header of its answers. Until either
// is known the browser's own are used. Touches no DOM.

let offsetMin = null; // the gateway's zone as minutes east of UTC; null: not known, the browser's zone is used
let skewMs = 0; // the gateway's clock less the browser's

/** Takes the gateway's zone from a snapshot (its updatedAt: RFC 3339 with the gateway's offset). */
export function noteSnapshot(s) {
  const m = /T\d{2}:\d{2}:\d{2}(?:\.\d+)?(Z|[+-]\d{2}:\d{2})$/.exec((s && s.updatedAt) || '');
  if (!m) return;
  if (m[1] === 'Z') { offsetMin = 0; return; }
  const [h, min] = m[1].slice(1).split(':').map(Number);
  offsetMin = (m[1][0] === '-' ? -1 : 1) * (h * 60 + min);
}

/** Takes the gateway's clock from an answer's Date header, received at now (ms). The header counts whole seconds. */
export function noteDate(header, now = Date.now()) {
  const t = Date.parse(header || '');
  if (!Number.isFinite(t)) return;
  const d = t - now;
  skewMs = Math.abs(d) < 2000 ? 0 : d;
}

/** Forgets both (tests). */
export function resetClock() { offsetMin = null; skewMs = 0; }

/** d (the browser's clock) as the gateway's wall time: {y, mo, d, h, mi, s}. */
export function gatewayParts(d = new Date()) {
  if (offsetMin === null && !skewMs) return { y: d.getFullYear(), mo: d.getMonth() + 1, d: d.getDate(), h: d.getHours(), mi: d.getMinutes(), s: d.getSeconds() };
  const t = new Date(d.getTime() + skewMs);
  if (offsetMin === null) return { y: t.getFullYear(), mo: t.getMonth() + 1, d: t.getDate(), h: t.getHours(), mi: t.getMinutes(), s: t.getSeconds() };
  const z = new Date(t.getTime() + offsetMin * 60000);
  return { y: z.getUTCFullYear(), mo: z.getUTCMonth() + 1, d: z.getUTCDate(), h: z.getUTCHours(), mi: z.getUTCMinutes(), s: z.getUTCSeconds() };
}
