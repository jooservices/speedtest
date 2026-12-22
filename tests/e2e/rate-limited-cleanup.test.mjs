import { test } from 'node:test';
import assert from 'node:assert/strict';
import { verifyRateLimitedAgent } from './suites/nodes.mjs';

const diagnosticMarker = 'simulated cleanup details';

function makeHarness({ evidence, failDbRestore }) {
  const state = { forTests: 2, webhook: true, checked: [], restoreAttempts: 0, webhookAtFailure: null, captured: [], cleanups: 0 };
  const page = { getByLabel: label => ({ setChecked: async enabled => { assert.equal(label, 'Enable Webhook'); state.checked.push(enabled); state.webhook = enabled; } }) };
  const T = {
    assert, page,
    open: async () => {}, tab: async () => {}, settled: async () => {}, eventually: async () => {},
    db(sql) {
      if (sql.includes('for_tests=1')) { state.forTests = 1; return ''; }
      if (sql.includes('for_tests=2')) {
        state.restoreAttempts++;
        if (failDbRestore) throw new Error(`db restore failed: ${diagnosticMarker}`);
        state.forTests = 2;
        return '';
      }
      if (sql.includes('count(*)')) return '0';
      return '2026-01-01 00:00:00+00';
    },
  };
  if (evidence) T.evidence = {
    captureFailure: async p => { state.captured.push(p); },
    cleanup: async fn => { state.cleanups++; await fn(); },
  };
  const original = new Error('agent restart failed');
  const agent = { restart: async () => { state.webhookAtFailure = state.webhook; throw original; } };
  return { T, page, state, original, agent, receiver: { bodies: [] } };
}

for (const evidence of [false, true]) for (const failDbRestore of [false, true]) {
  test(`rate-limited cleanup after first failure (evidence=${evidence}, dbRestoreThrows=${failDbRestore})`, async t => {
    const errors = t.mock.method(console, 'error', () => {});
    const h = makeHarness({ evidence, failDbRestore });
    await assert.rejects(verifyRateLimitedAgent(h.T, h.agent, 'E2E-1', h.receiver), e => e === h.original, 'the original failure propagates unchanged');
    assert.equal(h.state.webhookAtFailure, false, 'the first failure happens after the webhook was disabled');
    assert.equal(h.state.restoreAttempts, 1, 'the alert-rule restore is attempted once');
    assert.equal(h.state.forTests, failDbRestore ? 1 : 2, 'the alert-rule flag is restored unless the DB throws');
    assert.deepEqual(h.state.checked, [false, true], 'the webhook is restored independently of the DB restore');
    assert.equal(h.state.webhook, true);
    if (evidence) {
      assert.deepEqual(h.state.captured, [h.page], 'evidence captured once for the failing page');
      assert.equal(h.state.cleanups, 1, 'webhook restore runs through the evidence collector');
    }
    const logged = errors.mock.calls.map(c => String(c.arguments[0]));
    assert.deepEqual(logged, failDbRestore ? ['verifyRateLimitedAgent cleanup failed: alert-rule restore'] : [], 'cleanup failures are logged by step, never thrown');
    assert.ok(errors.mock.calls.every(c => c.arguments.every(a => !String(a?.stack ?? a).includes(diagnosticMarker))), 'no raw cleanup error text is logged');
  });
}
