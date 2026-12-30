import { randomUUID } from 'node:crypto';
import { markAlertAckFailure, stage } from '../diagnostics.mjs';

function countAckedChanges(counters, scope, expected, actual) {
  counters[`${scope}ExpectedAcked`] += Number(expected === 'true');
  counters[`${scope}ActualAcked`] += Number(actual === 'true');
  counters[`${scope}Mismatches`] += Number(actual !== expected);
}

// A previewed new ID carries the acknowledgement stored for that selection. Every other new ID stays open.
function freshAcknowledgement(selected, id) {
  if (!selected.has(id)) return 'false';
  const value = typeof selected.get === 'function' ? selected.get(id) : undefined;
  return value === 'false' ? 'false' : 'true';
}

function scopeCounts(expected, actual, selected) {
  const counters = {
    selectedExpectedAcked: 0, selectedActualAcked: 0, selectedMismatches: 0,
    nonselectedExpectedAcked: 0, nonselectedActualAcked: 0, nonselectedMismatches: 0,
    added: 0, removed: 0,
  };
  for (const [id, acked] of expected) {
    countAckedChanges(counters, selected.has(id) ? 'selected' : 'nonselected', acked, actual.get(id));
    counters.removed += Number(!actual.has(id));
  }
  for (const [id, acked] of actual) {
    if (expected.has(id)) continue;
    counters.added += 1;
    countAckedChanges(counters, selected.has(id) ? 'selected' : 'nonselected', freshAcknowledgement(selected, id), acked);
  }
  // A previewed ID absent from the baseline was not removed from that baseline.
  for (const id of selected.keys()) {
    if (expected.has(id) || actual.has(id)) continue;
    countAckedChanges(counters, 'selected', freshAcknowledgement(selected, id), undefined);
  }
  return counters;
}

function snapshotMatches(expected, actual, selected) {
  for (const [id, acked] of expected) {
    if (actual.get(id) !== acked) return false;
  }
  for (const [id, acked] of actual) {
    if (!expected.has(id) && acked !== freshAcknowledgement(selected, id)) return false;
  }
  for (const id of selected.keys()) {
    if (!expected.has(id) && !actual.has(id)) return false;
  }
  return true;
}

// Every pre-existing row keeps its expected acknowledgement. A new row is acknowledged only when its ID was previewed.
export async function verifyAlertAckStates(eventually, read, expected, selected) {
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
      return snapshotMatches(expected, actual, selected);
    }, 'the expected alert acknowledgements are stored');
  } catch (error) {
    const counters = actual ? scopeCounts(expected, actual, selected) : {};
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
    verifyFinal(before, previewedIds) {
      const selected = new Map([...previewedIds].map(id => [String(id).toLowerCase(), 'true']));
      return verify('verify-final-state', before, selected);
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
    await confirm();
    await expectOpen('verify-late-activity-unchanged');
  } catch (error) {
    try { await T.evidence?.captureFailure(T.page); } catch { /* The runner reports capture errors separately. */ }
    await Promise.resolve().then(cleanup).catch(() => {});
    throw error;
  }
  await cleanup();
}
