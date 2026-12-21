// AC3: independently verifies ONE saved, complete `make e2e` run from its plain captured console log.
// It executes no scenario itself; it only reads the log and compares it with the real scenario registry.
//
// Single invocation (the log path is the only argument):
//   node tests/e2e/acceptance/dashboard-coverage.mjs <path-to-captured-e2e-log>
//
// The log must hold exactly one full run (E2E_ONLY unset). Raw log content is never printed.
//
// Capture (the shell, not the E2E script, appends the sentinel only after the child exits with code 0;
// stdout+stderr of the whole group go to the file, no pipeline hides the status):
//   { make e2e && printf '\nSPEEDTEST_E2E_EXIT=0\n'; } > e2e.log 2>&1
// The sentinel must occur exactly once and be the final line; a truncated or failed run never has it.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { scenarios } from '../scenarios/index.mjs';

// The registry only needs ids and titles, so every suite/step reference can be a harmless stand-in.
const stub = new Proxy(function () {}, { get: () => stub });
const registry = scenarios({ T: stub, S: stub });

const escape = text => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
const count = (lines, re) => lines.filter(line => re.test(line)).length;

test('AC3 a saved full E2E run passed every registry scenario, with a clean API contract and all 11 evidence views', () => {
  const path = process.argv[2];
  assert.ok(path, 'usage: node dashboard-coverage.mjs <log-path>');
  const raw = readFileSync(path, 'utf8');
  const sentinel = '\nSPEEDTEST_E2E_EXIT=0\n';
  assert.ok(raw.split('SPEEDTEST_E2E_EXIT').length === 2 && raw.endsWith(sentinel),
    'exactly one final SPEEDTEST_E2E_EXIT=0 sentinel (the run did not complete with exit code 0)');
  const lines = raw.slice(0, -sentinel.length).split(/\r?\n/);
  const total = registry.length;

  // Every registry scenario passed exactly once, with its registered title; no other PASS line exists.
  const wrong = registry.filter(({ id, title }) =>
    count(lines, new RegExp(`^PASS ${escape(id)} ${escape(title)} \\(\\d+(\\.\\d+)?s\\)$`)) !== 1).map(s => s.id);
  assert.ok(registry.some(s => s.id === 'SC-DASH-07'), 'registry lists SC-DASH-07');
  assert.deepEqual(wrong, [], 'scenarios not passed exactly once with the registered title (ids listed above)');
  assert.ok(count(lines, /^PASS /) === total, 'PASS line count equals the registry size (no repeated or unknown scenarios)');

  // One summary line that counts the whole registry as passed.
  const summary = lines.filter(line => /^scenarios: /.test(line));
  assert.ok(summary.length === 1, 'exactly one scenario summary line (one run)');
  assert.ok(summary[0] === `scenarios: ${total}/${total} passed`, 'scenario summary equals the full registry size, all passed');

  // One contract line: responses were checked and none violated.
  const contract = lines.filter(line => /^contract: /.test(line));
  assert.ok(contract.length === 1, 'exactly one contract summary line');
  const match = /^contract: (\d+) responses checked against docs\/openapi\.yaml, (\d+) violations$/.exec(contract[0]);
  assert.ok(match, 'contract summary has the expected form');
  assert.ok(Number(match[1]) > 0, 'API contract responses checked is nonzero');
  assert.ok(Number(match[2]) === 0, 'API contract violations is zero');

  // One evidence line: full coverage, PASS, all 11 required views.
  const evidence = lines.filter(line => /^evidence: /.test(line));
  assert.ok(evidence.length === 1, 'exactly one evidence summary line');
  assert.ok(/^evidence: full PASS images=11\/11 bytes=\d+ overhead=\d+\.\d{3}s \S.*$/.test(evidence[0]),
    'evidence is full, PASS, 11/11 views with bytes, overhead and location');

  // Any failure, skip or teardown marker disqualifies the run.
  const bad = /^(FAIL |INFRASTRUCTURE |UNEXECUTED |CLEANUP |CONTRACT |EVIDENCE |TEARDOWN |E2E interrupted)/;
  assert.ok(count(lines, bad) === 0, 'no failure, skip, cleanup, contract or evidence problem lines');
});
