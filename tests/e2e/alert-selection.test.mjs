import assert from 'node:assert/strict';
import test from 'node:test';
import { describeFailure, stage } from './diagnostics.mjs';
import { verifyAlertAckStates, withLateAlertActivity } from './steps/alert-selection.mjs';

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
  const T = {
    assert,
    db(sql) {
      diagnostics.push(sql.split(' ')[0]);
      return 'false';
    },
  };
  await withLateAlertActivity(T, '2026-01-01T00:00:00Z', async () => {});
  assert.deepEqual(diagnostics, ['INSERT', 'SELECT', 'SELECT', 'DELETE']);
});
