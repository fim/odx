// Where the pages that have been replaced live now. Their old URLs (bookmarks, links from the CLI's
// hints and other clients) still work: each old page is a stub that sends the browser here with its query kept.
// Pure, tested in node (web/test/routes.test.mjs).

/**
 * The new address for an old page: file is the old page's name, search and hash its query string and fragment.
 * Returns a relative URL, or null for a page that has not moved.
 */
export function redirectTarget(file, search = '', hash = '') {
  const q = new URLSearchParams(search);
  const out = (page, params = q, frag = hash) => {
    const s = params.toString();
    return page + (s ? `?${s}` : '') + (frag || '');
  };
  switch (file) {
    case 'setup.html':
      // The setup page held four steps; its fragments named them.
      if (hash === '#correction') return out('correction.html', q, '');
      if (hash === '#roomeq') return out('roomeq.html', q, '');
      if (!q.has('method')) q.set('method', 'unit');
      return out('measure.html');
    case 'record.html':
      if (!q.has('method')) q.set('method', 'mic');
      return out('measure.html');
    case 'eq.html':
      return out('roomeq.html');
    case 'analysis.html':
      return out('library.html');
    case 'verify.html': {
      // The sessions view (and the A/B page's "review measurements", ?tag=) went to Library › Runs (it was Sessions);
      // the report to Tune › Validate.
      const sessions = q.get('view') === 'sessions' || (q.has('tag') && !q.has('group') && !q.has('left') && !q.has('right'));
      q.delete('view');
      return out(sessions ? 'runs.html' : 'validate.html');
    }
    case 'system.html': {
      // System and Manage became Library › Sound & unit. System's fragments named its panels; Manage's sections keep
      // their ids there.
      const frag = { '#outputs-panel': '#outputs', '#eq': '#sets', '#unit-info': '#unit' }[hash] ?? hash;
      return out('sound.html', q, frag);
    }
    case 'manage.html':
      return out('sound.html');
    case 'sessions.html':
      // Library › Sessions became Library › Runs, which reads the same filters (tag, profile, eqSet, purpose…).
      return out('runs.html');
    default:
      return null;
  }
}

/** Sends the browser on from an old page (called by each stub). */
export function redirect(loc = location) {
  const file = loc.pathname.split('/').pop();
  const to = redirectTarget(file, loc.search, loc.hash);
  if (to) loc.replace(to);
}
