// The DEQX's volume as Listen and Play send it: an absolute target from what the listener sees, clamped to the
// ceiling. At most one request is in flight; a newer target replaces any queued one, so nothing is lost or summed
// twice.

/**
 * Returns set(db). post(path, body) resolves to the gateway's answer or null (having said why); clamp(db) keeps a
 * target within the range; onLocal(db) shows a level at once, and onLocal(null) goes back to the pushed one when a
 * write gave no level.
 */
export function volumeSender({ post, clamp, onLocal }) {
  let busy = false;
  let next = null;
  return async function set(db) {
    db = clamp(db);
    onLocal(db);
    if (busy) { next = db; return; }
    busy = true;
    const res = await post('/api/volume', { db });
    busy = false;
    if (next !== null) { const queued = next; next = null; set(queued); return; }
    onLocal(res && typeof res.volumeDb === 'number' ? res.volumeDb : null);
  };
}
