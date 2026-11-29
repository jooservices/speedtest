import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import test from 'node:test';

// The gate reads .tmp/coverage/*.json from its working directory and imports its helpers by file URL, so each case
// runs it in a temporary directory that holds only the fixture it needs.
const gate = resolve('scripts/ui-coverage.mjs');
const file = 'ui/assets/js/sample.js';

function run(files, { min = 85 } = {}) {
  const directory = mkdtempSync(join(tmpdir(), 'speedtest-ui-gate-'));
  try {
    mkdirSync(join(directory, '.tmp', 'coverage'), { recursive: true });
    for (const [name, content] of Object.entries(files)) writeFileSync(join(directory, '.tmp', 'coverage', `${name}.json`), JSON.stringify(content));
    const env = { ...process.env };
    delete env.NODE_V8_COVERAGE;
    return spawnSync(process.execPath, [gate, '--min', String(min)], { cwd: directory, env, encoding: 'utf8' });
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

const lines = count => Array.from({ length: count }, (_, index) => index + 1);
const coverage = (total, covered, name = file, functions = []) => ({ [name]: { lines: lines(total), covered: lines(covered), functions } });

test('AC2 coverage at or above 85 percent exits 0', () => {
  const result = run({ e2e: coverage(100, 90) });
  assert.equal(result.status, 0, result.stdout);
  assert.match(result.stdout, /0 below 85%/);
});

test('AC2 a file at exactly 85 percent passes and one just below fails', () => {
  assert.equal(run({ e2e: coverage(100, 85) }).status, 0);
  const below = run({ e2e: coverage(1000, 849) });
  assert.equal(below.status, 1);
  assert.match(below.stdout, /<-- below 85/);
});

test('AC2 a file below 85 percent of lines exits 1 and is flagged', () => {
  const result = run({ e2e: coverage(100, 50) });
  assert.equal(result.status, 1);
  assert.match(result.stdout, /50\.0%.*sample\.js <-- below 85/);
  assert.match(result.stdout, /1 below 85%/);
});

test('AC2 an uncovered function in a reviewed file exits 1', () => {
  const reviewed = 'ui/assets/js/pages/dashboard.js';
  const result = run({ e2e: coverage(10, 10, reviewed, [{ id: '0:1', name: 'never', line: 3, covered: false }]) });
  assert.equal(result.status, 1);
  assert.match(result.stdout, /every function must be covered/);
  assert.match(result.stdout, /uncovered never at line 3/);
});
