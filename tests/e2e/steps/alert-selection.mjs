import { randomUUID } from 'node:crypto';
import { markAlertAckFailure, stage } from '../diagnostics.mjs';

function countAckedChanges(counters, scope, expected, actual) {
  counters[`${scope}ExpectedAcked`] += Number(expected === 'true');
  counters[`${scope}ActualAcked`] += Number(actual === 'true');
  counters[`${scope}Mismatches`] += Number(actual !== expected);
}

// At the final checkpoint a new ID outside the previews and the designated late fixture is never valid, open or acknowledged.
function isExtraNew(expected, selected, id, onlyOpenId) {
  return onlyOpenId !== undefined && !expected.has(id) && !selected.has(id) && id !== onlyOpenId;
}

// At the final checkpoint a baseline-open row outside the previews can satisfy neither invariant: keeping it open
// leaves a second open ID, and acknowledging it changes a nonselected row. It is always one mismatch.
function isUnsatisfiableOpen(selected, id, acked, onlyOpenId) {
  return onlyOpenId !== undefined && !selected.has(id) && acked === 'false';
}

// A previewed new ID carries its stored acknowledgement; any other new ID stays open.
function freshAcknowledgement(selected, id) {
  if (!selected.has(id)) return 'false';
  const value = typeof selected.get === 'function' ? selected.get(id) : undefined;
  return value === 'false' ? 'false' : 'true';
}

function scopeCounts(expected, actual, selected, onlyOpenId) {
  const counters = {
    selectedExpectedAcked: 0, selectedActualAcked: 0, selectedMismatches: 0,
    nonselectedExpectedAcked: 0, nonselectedActualAcked: 0, nonselectedMismatches: 0,
    added: 0, removed: 0,
  };
  for (const [id, acked] of expected) {
    if (isUnsatisfiableOpen(selected, id, acked, onlyOpenId)) {
      counters.nonselectedActualAcked += Number(actual.get(id) === 'true');
      counters.nonselectedMismatches += 1;
    } else {
      countAckedChanges(counters, selected.has(id) ? 'selected' : 'nonselected', acked, actual.get(id));
    }
    counters.removed += Number(!actual.has(id));
  }
  for (const [id, acked] of actual) {
    if (expected.has(id)) continue;
    counters.added += 1;
    if (isExtraNew(expected, selected, id, onlyOpenId)) {
      counters.nonselectedActualAcked += Number(acked === 'true');
      counters.nonselectedMismatches += 1;
      continue;
    }
    countAckedChanges(counters, selected.has(id) ? 'selected' : 'nonselected', freshAcknowledgement(selected, id), acked);
  }
  // A previewed ID absent from the baseline was not removed from that baseline.
  for (const id of selected.keys()) {
    if (expected.has(id) || actual.has(id)) continue;
    countAckedChanges(counters, 'selected', freshAcknowledgement(selected, id), undefined);
  }
  if (onlyOpenId !== undefined && !expected.has(onlyOpenId) && !actual.has(onlyOpenId)) {
    countAckedChanges(counters, 'nonselected', 'false', undefined);
  }
  return counters;
}

function snapshotMatches(expected, actual, selected, onlyOpenId) {
  for (const [id, acked] of expected) {
    if (isUnsatisfiableOpen(selected, id, acked, onlyOpenId) || actual.get(id) !== acked) return false;
  }
  for (const [id, acked] of actual) {
    if (isExtraNew(expected, selected, id, onlyOpenId)) return false;
    if (!expected.has(id) && acked !== freshAcknowledgement(selected, id)) return false;
  }
  for (const id of selected.keys()) {
    if (!expected.has(id) && !actual.has(id)) return false;
  }
  if (onlyOpenId !== undefined && !actual.has(onlyOpenId)) return false;
  return true;
}

// Compare every baseline and previewed ID; the caller supplies the one permitted open ID at the final checkpoint.
export async function verifyAlertAckStates(eventually, read, expected, selected, onlyOpenId) {
  let actual;
  let readErrors = 0;
  try {
    await eventually(() => {
      try {
        actual = read();
      } catch (error) {
        readErrors++;
        actual = undefined;
        throw error;
      }
      return snapshotMatches(expected, actual, selected, onlyOpenId);
    }, 'the expected alert acknowledgements are stored');
  } catch (error) {
    const counters = actual ? scopeCounts(expected, actual, selected, onlyOpenId) : {};
    markAlertAckFailure(error, { ...counters, readErrors });
    throw error;
  }
}


export function alertAcknowledgementSteps(T) {
  const read = () => new Map(T.db("select coalesce(string_agg(id::text || '=' || acked::text, ',' order by id), '') from alert_events")
    .split(',').filter(Boolean).map(pair => pair.split('=')));
  const verify = (checkpoint, before, changes = new Map()) => {
    const expected = new Map([...before].map(([id, acked]) => [id, changes.get(id) ?? acked]));
    return stage(checkpoint, () => verifyAlertAckStates(T.eventually, read, expected, changes));
  };
  return {
    baseline(checkpoint) {
      return stage(checkpoint, () => {
        try {
          return read();
        } catch (error) {
          markAlertAckFailure(error, { readErrors: 1 });
          throw error;
        }
      });
    },
    waitForWrite() {
      return T.page.waitForResponse(response => response.request().method() === 'PUT'
        && /^\/api\/alerts\/events\/[^/]+\/ack$/.test(new URL(response.url()).pathname));
    },
    verify,
    verifyFinal(before, previewedIds, lateId) {
      if (typeof lateId !== 'string' || !lateId) throw new TypeError('late fixture ID required');
      const selected = new Map([...previewedIds].map(id => [String(id).toLowerCase(), 'true']));
      const expected = new Map([...before].map(([id, acked]) => [id, selected.has(id) ? 'true' : acked]));
      return stage('verify-final-state', () => verifyAlertAckStates(T.eventually, read, expected, selected, lateId));
    },
  };
}

async function expectUnpreviewedOpen(checkpoint, id, readState) {
  const expected = new Map([[id, 'false']]);
  const read = () => {
    const value = readState();
    return value === 'true' || value === 'false' ? new Map([[id, value]]) : new Map();
  };
  const once = async check => { if (!check()) throw new Error('unpreviewed late activity'); };
  await stage(checkpoint, () => verifyAlertAckStates(once, read, expected, new Set()));
}

// An alert that arrives after preview can still carry an earlier event time.
// Within the preview cutoff, the exact ID list is what protects its open state.
export async function withLateAlertActivity(T, asOf, confirm) {
  const id = randomUUID();
  const instant = new Date(asOf).toISOString();
  const state = () => T.db(`SELECT acked::text FROM alert_events WHERE id='${id}'`);
  T.db(`INSERT INTO alert_events(id,node_id,event_key,severity,ts,title,detail,acked)
    SELECT '${id}',id,'test.overdue','warn','${instant}','Late activity fixture','E2E overdue activity',false
    FROM nodes WHERE name='VM1'`);
  const remove = () => { T.db(`DELETE FROM alert_events WHERE id='${id}'`); };
  const cleanup = () => T.evidence?.cleanup(remove) ?? remove();
  const expectOpen = checkpoint => expectUnpreviewedOpen(checkpoint, id, state);
  try {
    await expectOpen('verify-late-activity-open');
    await confirm(id);
    await expectOpen('verify-late-activity-unchanged');
  } catch (error) {
    try { await T.evidence?.captureFailure(T.page); } catch { /* The runner reports capture errors separately. */ }
    await Promise.resolve().then(cleanup).catch(() => {});
    throw error;
  }
  await cleanup();
}
