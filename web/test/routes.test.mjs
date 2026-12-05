// routes.js: every page phase 2 replaced sends its old URL to the new home, query kept.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { redirectTarget } from '../static/routes.js';

test('old pages map to their new homes with the query kept', () => {
  const cases = [
    ['setup.html', '', '', 'measure.html?method=unit'],
    ['setup.html', '', '#correction', 'correction.html'],
    ['setup.html', '', '#roomeq', 'roomeq.html'],
    ['setup.html', '?x=1', '#other', 'measure.html?x=1&method=unit#other'],
    ['record.html', '', '', 'measure.html?method=mic'],
    ['record.html', '?tag=cmp-7&purpose=validation', '', 'measure.html?tag=cmp-7&purpose=validation&method=mic'],
    ['eq.html', '?left=seatL&smooth=12', '', 'roomeq.html?left=seatL&smooth=12'],
    ['analysis.html', '?id=vA-L', '', 'library.html?id=vA-L'],
    ['analysis.html', '?id=a&view=phase&eq=room', '', 'library.html?id=a&view=phase&eq=room'],
    ['verify.html', '', '', 'validate.html'],
    ['verify.html', '?group=G&designGroup=D', '', 'validate.html?group=G&designGroup=D'],
    ['verify.html', '?left=a,b&right=c', '', 'validate.html?left=a%2Cb&right=c'],
    ['verify.html', '?view=sessions&profile=X', '', 'runs.html?profile=X'],
    ['verify.html', '?tag=c1', '', 'runs.html?tag=c1'],
    // Library › Sessions became Library › Runs.
    ['sessions.html', '', '', 'runs.html'],
    ['sessions.html', '?tag=c1', '', 'runs.html?tag=c1'],
    ['sessions.html', '?profile=X&purpose=validation&gap=10', '#x', 'runs.html?profile=X&purpose=validation&gap=10#x'],
    ['verify.html', '?tag=c1&group=G', '', 'validate.html?tag=c1&group=G'],
    // System and Manage became Library › Sound & unit: System's fragments name its sections there.
    ['system.html', '', '', 'sound.html'],
    ['system.html', '', '#outputs-panel', 'sound.html#outputs'],
    ['system.html', '', '#eq', 'sound.html#sets'],
    ['system.html', '', '#unit-info', 'sound.html#unit'],
    ['system.html', '?x=1', '#other', 'sound.html?x=1#other'],
    ['manage.html', '', '', 'sound.html'],
    ['manage.html', '', '#groups', 'sound.html#groups'],
    ['manage.html', '?x=1', '#sets', 'sound.html?x=1#sets'],
  ];
  for (const [file, search, hash, want] of cases) assert.equal(redirectTarget(file, search, hash), want, `${file}${search}${hash}`);
});

test('pages that have not moved stay where they are', () => {
  for (const f of ['index.html', 'compare.html', 'sound.html', 'measure.html', 'library.html']) assert.equal(redirectTarget(f), null);
});
