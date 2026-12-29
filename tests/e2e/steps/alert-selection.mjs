import { randomUUID } from 'node:crypto';
import { markAlertAckFailure, stage } from '../diagnostics.mjs';

function countAckedChanges(counters, scope, expected, actual) {
  counters[`${scope}ExpectedAcked`] += Number(expected === 'true');
  counters[`${scope}ActualAcked`] += Number(actual === 'true');
  counters[`${scope}Mismatches`] += Number(actual !== expected);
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
  for (const id of actual.keys()) counters.added += Number(!expected.has(id));
  return counters;
}

// Selected and other preexisting rows must match their expected acknowledgement states. New
// activity has its own writer and does not change what the confirmation did to this snapshot.
export async function verifyAlertAckStates(eventually, read, expected, selected) {
  const baseline = [...expected];
  let actual;
  let readErrors = 0;
  try {
    await eventually(() => {
      try {
        actual = read();
      } catch (error) {
        readErrors++;
        throw error;
      }
      return baseline.every(([id, acked]) => actual.get(id) === acked);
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
  return {
    read,
    waitForWrite() {
      return T.page.waitForResponse(response => response.request().method() === 'PUT'
        && /^\/api\/alerts\/events\/[^/]+\/ack$/.test(new URL(response.url()).pathname));
    },
    verify(checkpoint, before, changes = new Map()) {
      const expected = new Map([...before].map(([id, acked]) => [id, changes.get(id) ?? acked]));
      return stage(checkpoint, () => verifyAlertAckStates(T.eventually, read, expected, changes));
    },
  };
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
  try {
    await stage('verify-late-activity-open', async () => T.assert.equal(state(), 'false'));
    await confirm();
    await stage('verify-late-activity-unchanged', async () => T.assert.equal(state(), 'false'));
  } catch (error) {
    try { await T.evidence?.captureFailure(T.page); } catch { /* The runner reports capture errors separately. */ }
    await Promise.resolve().then(cleanup).catch(() => {});
    throw error;
  }
  await cleanup();
}
