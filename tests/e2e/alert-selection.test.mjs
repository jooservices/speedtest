import assert from 'node:assert/strict';
import test from 'node:test';
import { ALERT_ACK_CHECKPOINTS, describeFailure, stage } from './diagnostics.mjs';
import { alertsSuite } from './suites/alerts.mjs';
import { alertAcknowledgementSteps, verifyAlertAckStates, withLateAlertActivity } from './steps/alert-selection.mjs';

const selectedId = 'private-selected';
const outsideId = 'private-outside';
const removedId = 'private-removed';
const addedId = 'private-added';
const expected = new Map([[selectedId, 'true'], [outsideId, 'false'], [removedId, 'true']]);
const selected = new Set([selectedId]);
const fail = new Error('private database or timeout description');
const verify = (eventually, read) => stage('verify-selection-scope',
  () => verifyAlertAckStates(eventually, read, expected, selected));
const singlePoll = async check => { if (!check()) throw fail; };

test('JOOST-318 AC1 reports selected and nonselected acknowledgement changes, additions and deletions without identifiers', async () => {
  const actual = new Map([[selectedId, 'false'], [outsideId, 'true'], [addedId, 'false']]);
  await assert.rejects(verify(singlePoll, () => actual), error => error === fail);
  assert.match(describeFailure(fail), /^Error stage=verify-selection-scope selectedExpectedAcked=1 selectedActualAcked=0 selectedMismatches=1 nonselectedExpectedAcked=1 nonselectedActualAcked=1 nonselectedMismatches=2 added=1 removed=1 readErrors=0(?: |$)/);
  assert.doesNotMatch(describeFailure(fail), /private/);
});

test('JOOST-318 AC1 reports a database exception before the first snapshot without fabricated counts', async () => {
  const readError = new Error('private database or timeout description');
  await assert.rejects(verify(singlePoll, () => { throw readError; }), error => error === readError);
  assert.match(describeFailure(readError), /^Error stage=verify-selection-scope readErrors=1(?: |$)/);
  assert.doesNotMatch(describeFailure(readError), /private|[Aa]cked/);
});

test('JOOST-318 AC1 records no diagnostics on a successful retry', async () => {
  const actual = new Map(expected);
  let reads = 0;
  await verify(async check => {
    assert.equal(check(), false);
    assert.equal(check(), true);
  }, () => {
    reads++;
    if (reads === 1) return new Map();
    return actual;
  });
  assert.equal(reads, 2);
});

test('JOOST-318 AC1 accepts an independently added alert and keeps verifying every baseline ID', async () => {
  const withLateActivity = new Map([...expected, [addedId, 'false']]);
  await verify(singlePoll, () => withLateActivity);
  const missingBaseline = new Map(withLateActivity);
  missingBaseline.delete(outsideId);
  const failure = new Error('private information');
  const poll = async check => { if (!check()) throw failure; };
  await assert.rejects(verify(poll, () => missingBaseline), error => error === failure);
  assert.match(describeFailure(failure), /nonselectedMismatches=1 added=1 removed=1 readErrors=0/);
});


test('JOOST-318 AC1 the late fixture keeps the primary failure when capture rejects and still removes its own row', async () => {
  const diagnostics = [];
  const primary = new Error('original scope failure');
  const T = {
    assert,
    db(sql) {
      diagnostics.push(sql.split(' ')[0]);
      return 'false';
    },
    evidence: {
      async captureFailure() { throw new Error('capture failed'); },
      async cleanup(action) { await action(); },
    },
  };
  await assert.rejects(withLateAlertActivity(T, '2026-01-01T00:00:00Z', async () => { throw primary; }), error => error === primary);
  assert.deepEqual(diagnostics, ['INSERT', 'SELECT', 'DELETE']);
});

test('JOOST-318 AC1 the late fixture verifies and removes its row without a recorder', async () => {
  const diagnostics = [];
  const rows = new Map();
  let fixtureId;
  const T = {
    assert,
    db(sql) {
      diagnostics.push(sql.split(' ')[0]);
      const id = sql.startsWith('INSERT') ? /SELECT '([^']+)'/.exec(sql)?.[1] : /id='([^']+)'/.exec(sql)?.[1];
      if (sql.startsWith('INSERT')) rows.set(id, 'false');
      if (sql.startsWith('DELETE')) rows.delete(id);
      return sql.startsWith('SELECT') ? rows.get(id) ?? '' : '';
    },
  };
  await withLateAlertActivity(T, '2026-01-01T00:00:00Z', async id => {
    fixtureId = id;
    assert.equal(rows.get(id), 'false', 'the exact late fixture is open at confirmation');
    assert.equal(rows.size, 1);
  });
  assert.equal(rows.has(fixtureId), false, 'scoped cleanup removes the exact fixture');
  assert.deepEqual(diagnostics, ['INSERT', 'SELECT', 'SELECT', 'DELETE']);
});

const otherId = 'private-other';
const changedId = 'private-changed';
const lateId = 'private-late';

function activityFor(rows, failure) {
  return alertAcknowledgementSteps({
    db(sql) {
      if (!sql.startsWith('select coalesce')) throw new Error('unexpected query');
      return [...rows].map(([id, acked]) => `${id}=${acked}`).join(',');
    },
    async eventually(check) { if (!check()) throw failure; },
  });
}

function lateHarness(stateFor) {
  const seen = [];
  return {
    seen,
    T: {
      assert,
      db(sql) {
        const id = /id='([^']+)'/.exec(sql)?.[1];
        if (id) seen.push(id);
        if (sql.startsWith('INSERT') || sql.startsWith('DELETE')) return '';
        return stateFor();
      },
    },
  };
}

async function rejectionOf(action) {
  try {
    await (typeof action === 'function' ? action() : action);
  } catch (error) {
    return error;
  }
  throw new Error('expected failure');
}

test('JOOST-318 AC1 an error without a counted snapshot stays unclassified', () => {
  assert.equal(describeFailure(new Error('private historical failure')), 'Error detail=unclassified');
});

test('JOOST-318 AC1 final checkpoint counts one late row when a selected acknowledgement mismatches', async () => {
  const before = new Map([[selectedId, 'false'], [otherId, 'true']]);
  const actual = new Map([[selectedId, 'false'], [otherId, 'true'], [lateId, 'false']]);
  const failure = new Error('private database or timeout description');
  await assert.rejects(() => activityFor(actual, failure).verifyFinal(before, [selectedId], lateId), error => error === failure);
  const line = describeFailure(failure);
  assert.equal(line, 'Error stage=verify-final-state selectedExpectedAcked=1 selectedActualAcked=0 selectedMismatches=1 nonselectedExpectedAcked=1 nonselectedActualAcked=1 nonselectedMismatches=0 added=1 removed=0 readErrors=0');
  assert.doesNotMatch(line, /private/);
});

test('JOOST-318 AC1 final checkpoint rejects an older open alert absent from both previews', async () => {
  const before = new Map([[selectedId, 'false'], [otherId, 'false']]);
  const actual = new Map([[selectedId, 'true'], [otherId, 'false'], [lateId, 'false']]);
  const failure = new Error('private database or timeout description');
  await assert.rejects(() => activityFor(actual, failure).verifyFinal(before, [selectedId], lateId), error => error === failure);
  const line = describeFailure(failure);
  assert.equal(line, 'Error stage=verify-final-state selectedExpectedAcked=1 selectedActualAcked=1 selectedMismatches=0 nonselectedExpectedAcked=0 nonselectedActualAcked=0 nonselectedMismatches=1 added=1 removed=0 readErrors=0');
  assert.doesNotMatch(line, /private/);
});

test('JOOST-318 AC1 final checkpoint rejects an older open alert acknowledged outside both previews', async () => {
  const before = new Map([[selectedId, 'false'], [otherId, 'false']]);
  const actual = new Map([[selectedId, 'true'], [otherId, 'true'], [lateId, 'false']]);
  const failure = new Error('private database or timeout description');
  await assert.rejects(() => activityFor(actual, failure).verifyFinal(before, [selectedId], lateId), error => error === failure);
  const line = describeFailure(failure);
  assert.equal(line, 'Error stage=verify-final-state selectedExpectedAcked=1 selectedActualAcked=1 selectedMismatches=0 nonselectedExpectedAcked=0 nonselectedActualAcked=1 nonselectedMismatches=1 added=1 removed=0 readErrors=0');
  assert.doesNotMatch(line, /private/);
});

test('JOOST-318 AC1 final checkpoint rejects an open and a removed pre-existing nonselected row', async () => {
  const before = new Map([[selectedId, 'false'], [changedId, 'false'], [removedId, 'true']]);
  const actual = new Map([[selectedId, 'true'], [changedId, 'false'], [lateId, 'false']]);
  const failure = new Error('private database or timeout description');
  await assert.rejects(() => activityFor(actual, failure).verifyFinal(before, [selectedId], lateId), error => error === failure);
  const line = describeFailure(failure);
  assert.equal(line, 'Error stage=verify-final-state selectedExpectedAcked=1 selectedActualAcked=1 selectedMismatches=0 nonselectedExpectedAcked=1 nonselectedActualAcked=0 nonselectedMismatches=2 added=1 removed=1 readErrors=0');
  assert.doesNotMatch(line, /private/);
});

test('JOOST-318 AC1 final checkpoint accepts one open unpreviewed row and rejects acknowledging it', async () => {
  const before = new Map([[selectedId, 'false'], [otherId, 'false']]);
  const scoped = new Map([[selectedId, 'true'], [otherId, 'false'], [lateId, 'false']]);
  await activityFor(scoped, new Error('private unused')).verify('verify-selection-scope', before, new Map([[selectedId, 'true']]));
  const open = new Map([[selectedId, 'true'], [otherId, 'true'], [lateId, 'false']]);
  await activityFor(open, new Error('private unused')).verifyFinal(before, ['PRIVATE-SELECTED', otherId], lateId);
  const cancelled = new Map([[selectedId, 'false'], [otherId, 'false'], [lateId, 'false']]);
  await activityFor(cancelled, new Error('private unused')).verify('verify-cancel-scope', before);
  const failure = new Error('private database or timeout description');
  const acknowledged = new Map([[selectedId, 'true'], [otherId, 'true'], [lateId, 'true']]);
  await assert.rejects(() => activityFor(acknowledged, failure).verifyFinal(before, [selectedId, otherId], lateId), error => error === failure);
  const line = describeFailure(failure);
  assert.equal(line, 'Error stage=verify-final-state selectedExpectedAcked=2 selectedActualAcked=2 selectedMismatches=0 nonselectedExpectedAcked=0 nonselectedActualAcked=1 nonselectedMismatches=1 added=1 removed=0 readErrors=0');
  assert.doesNotMatch(line, /private/);
});

const finalBefore = () => new Map([[selectedId, 'false'], [otherId, 'false']]);

async function expectFinalRejection(actual, counters) {
  const failure = new Error('private database or timeout description');
  await assert.rejects(() => activityFor(actual, failure).verifyFinal(finalBefore(), [selectedId, otherId], lateId), error => error === failure);
  const line = describeFailure(failure);
  assert.equal(line, `Error stage=verify-final-state selectedExpectedAcked=2 selectedActualAcked=2 selectedMismatches=0 ${counters}`);
  assert.doesNotMatch(line, /private/);
}

test('JOOST-318 AC1 final checkpoint rejects a missing late ID', async () => {
  await expectFinalRejection(new Map([[selectedId, 'true'], [otherId, 'true']]),
    'nonselectedExpectedAcked=0 nonselectedActualAcked=0 nonselectedMismatches=1 added=0 removed=0 readErrors=0');
});

test('JOOST-318 AC1 final checkpoint rejects an extra open unpreviewed ID', async () => {
  await expectFinalRejection(new Map([[selectedId, 'true'], [otherId, 'true'], [lateId, 'false'], [addedId, 'false']]),
    'nonselectedExpectedAcked=0 nonselectedActualAcked=0 nonselectedMismatches=1 added=2 removed=0 readErrors=0');
});

test('JOOST-318 AC1 final checkpoint rejects an extra acknowledged unpreviewed ID and reports its actual state', async () => {
  await expectFinalRejection(new Map([[selectedId, 'true'], [otherId, 'true'], [lateId, 'false'], [addedId, 'true']]),
    'nonselectedExpectedAcked=0 nonselectedActualAcked=1 nonselectedMismatches=1 added=2 removed=0 readErrors=0');
});

test('JOOST-318 AC1 final read errors report no invented row counters', async () => {
  const failure = new Error('private database read failure');
  const activity = alertAcknowledgementSteps({
    db() { throw failure; },
    async eventually(check) { check(); },
  });
  await assert.rejects(() => activity.verifyFinal(new Map([[selectedId, 'false']]), [selectedId], lateId), error => error === failure);
  assert.equal(describeFailure(failure), 'Error stage=verify-final-state readErrors=1');
});

test('JOOST-318 AC1 an unpreviewed late row that is acknowledged or missing fails with a nonselected mismatch', async () => {
  const cases = [
    ['acknowledged', 'true', 'nonselectedExpectedAcked=0 nonselectedActualAcked=1 nonselectedMismatches=1 added=0 removed=0 readErrors=0'],
    ['missing', '', 'nonselectedExpectedAcked=0 nonselectedActualAcked=0 nonselectedMismatches=1 added=0 removed=1 readErrors=0'],
  ];
  for (const [label, value, counters] of cases) {
    let phase = 'open';
    const { T, seen } = lateHarness(() => (phase === 'check' ? value : 'false'));
    const error = await rejectionOf(withLateAlertActivity(T, '2026-01-01T00:00:00Z', async () => { phase = 'check'; }));
    const line = describeFailure(error);
    assert.equal(line, `Error stage=verify-late-activity-unchanged selectedExpectedAcked=0 selectedActualAcked=0 selectedMismatches=0 ${counters}`, label);
    assert.ok(seen.length > 0, label);
    assert.equal(seen.every(id => !line.includes(id)), true, label);
    assert.doesNotMatch(line, /private|unpreviewed/);
  }
});

test('JOOST-318 AC1 late verification reports one read error at each named late checkpoint', async () => {
  const lateCheckpoints = ['verify-late-activity-open', 'verify-late-activity-unchanged'];
  for (const checkpoint of lateCheckpoints) {
    const secret = `private-${checkpoint}`;
    let reads = 0;
    const { T, seen } = lateHarness(() => {
      reads += 1;
      const failedOpen = checkpoint === 'verify-late-activity-open' && reads === 1;
      const failedLater = checkpoint === 'verify-late-activity-unchanged' && reads === 2;
      if (failedOpen || failedLater) throw new Error(`${secret} database timeout`);
      return 'false';
    });
    const error = await rejectionOf(withLateAlertActivity(T, '2026-01-01T00:00:00Z', async () => {}));
    const line = describeFailure(error);
    assert.equal(line, `Error stage=${checkpoint} readErrors=1`, checkpoint);
    assert.equal(line.includes(secret), false, checkpoint);
    assert.ok(seen.length > 0, checkpoint);
    assert.equal(seen.every(id => !line.includes(id)), true, checkpoint);
  }
});

test('JOOST-318 AC1 a polling read failure drops the earlier snapshot', async () => {
  const readError = new Error('private database or timeout description');
  let reads = 0;
  await assert.rejects(verify(async check => {
    assert.equal(check(), false);
    check();
  }, () => {
    reads += 1;
    if (reads === 1) return new Map([[selectedId, 'false'], [outsideId, 'false'], [removedId, 'false']]);
    throw readError;
  }), error => error === readError);
  assert.equal(describeFailure(readError), 'Error stage=verify-selection-scope readErrors=1');
  assert.doesNotMatch(describeFailure(readError), /private|Acked|added|removed/);
});

test('JOOST-318 AC1 the scenario rejects a previewed id removed before the final baseline', async () => {
  const filtered = 'private-filtered';
  const kept = 'private-kept';
  const rows = new Map([[filtered, ['false', 'crit']], [kept, ['false', 'warn']]]);
  const seen = [];
  let waiter;
  let preview;
  let confirms = 0;
  let importance = '';
  let dropFiltered = false;
  const asOf = '2026-01-01T00:00:00.000Z';
  const failure = new Error('stored state diverged');
  const stored = () => [...rows].filter(([, row]) => row[0] === 'false' && row[1] !== 'late');
  const unacked = severity => stored().filter(([, row]) => !severity || row[1] === severity).map(([id]) => id).sort();
  const emit = response => {
    if (!waiter?.predicate(response)) throw new Error('unexpected response');
    waiter.resolve(response);
    waiter = undefined;
  };
  const http = (method, pathname, body, status, data, headers = {}) => ({
    url: () => `http://127.0.0.1${pathname}`,
    request: () => ({ method: () => method, url: () => `http://127.0.0.1${pathname}`, headers: () => headers, postDataJSON: () => body }),
    status: () => status,
    json: async () => ({ data }),
  });
  const button = {
    first: () => button,
    locator: () => button,
    innerText: async () => 'Alpha',
    waitFor: async () => {},
    getByRole: () => button,
    click: async () => {
      rows.get(filtered)[0] = 'true';
      emit(http('PUT', `/api/alerts/events/${filtered}/ack`, undefined, 200, { id: filtered }));
    },
  };
  const page = {
    on() {},
    off() {},
    getByRole: () => button,
    locator: () => ({ filter: () => ({ first: () => button }) }),
    waitForResponse: predicate => new Promise(resolve => { waiter = { predicate, resolve }; }),
  };
  const db = sql => {
    const id = /id='([^']+)'/.exec(sql)?.[1];
    if (id) seen.push(id);
    if (sql.startsWith('INSERT')) { rows.set(/SELECT '([^']+)'/.exec(sql)[1], ['false', 'late']); return ''; }
    if (sql.startsWith('DELETE')) { rows.delete(id); return ''; }
    if (sql.startsWith('SELECT')) return rows.get(id)?.[0] ?? '';
    if (dropFiltered) { dropFiltered = false; rows.delete(filtered); }
    return [...rows].map(([key, row]) => `${key}=${row[0]}`).join(',');
  };
  const press = async name => {
    if (name === 'Reopen') {
      rows.get(filtered)[0] = 'false';
      emit(http('PUT', `/api/alerts/events/${filtered}/ack`, undefined, 200, { id: filtered }));
    } else if (name === 'Acknowledge all') {
      const severity = importance === 'all' ? undefined : importance;
      const ids = unacked(severity);
      preview = { ids, asOf, truncated: false, total: ids.length };
      if (severity === undefined) dropFiltered = true;
      emit(http('POST', '/api/alerts/acknowledgements/preview', { preview: true }, 200, preview));
    } else if (name.startsWith('Acknowledge ')) {
      confirms += 1;
      for (const id of preview.ids) rows.get(id)[0] = 'true';
      const severity = confirms === 1 ? 'crit' : undefined;
      emit(http('POST', '/api/alerts/acknowledgements/selection', { ids: preview.ids, asOf, severity }, 202, { acknowledged: preview.ids.length }, { 'idempotency-key': 'key' }));
    }
  };
  const error = await rejectionOf(alertsSuite({
    page, db, assert, press, eventually: async check => { if (!check()) throw failure; },
    open: async () => {}, tab: async () => {}, settled: async () => {}, expectNoLoadError: async () => {},
    selectWith: label => label,
    choose: async (label, value) => { if (String(label).includes('importance')) importance = value; },
    toast: () => ({ waitFor: async () => {} }),
    dialog: () => button,
    see: async () => {},
    api: async path => {
      const severity = new URL(path, 'http://127.0.0.1').searchParams.get('severity');
      const data = unacked(severity).map(id => ({ id, severity: rows.get(id)[1] }));
      return { body: { data, meta: { pagination: { total: data.length } } } };
    },
  }).activityAcknowledge());
  const line = describeFailure(error);
  assert.equal(line, 'Error stage=verify-final-state selectedExpectedAcked=2 selectedActualAcked=1 selectedMismatches=1 nonselectedExpectedAcked=0 nonselectedActualAcked=0 nonselectedMismatches=0 added=1 removed=0 readErrors=0');
  assert.equal(line.includes(filtered) || line.includes(kept) || seen.some(id => line.includes(id)), false);
});

test('JOOST-318 AC1 a baseline read error at each named checkpoint reports readErrors=1 only', async () => {
  for (const checkpoint of ALERT_ACK_CHECKPOINTS) {
    const secret = `private-${checkpoint}-baseline`;
    const activity = alertAcknowledgementSteps({
      db() { throw new Error(`${secret} database timeout`); },
    });
    const error = await rejectionOf(() => activity.baseline(checkpoint));
    const line = describeFailure(error);
    assert.equal(line, `Error stage=${checkpoint} readErrors=1`, checkpoint);
    assert.equal(line.includes(secret), false, checkpoint);
  }
});
