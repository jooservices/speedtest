import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import test from 'node:test';

// The gate reads .tmp/coverage/*.json from its working directory and imports its helpers by file URL, so each case
// runs it in a temporary directory that holds only the fixture it needs.
const gate = resolve('scripts/ui-coverage.mjs');
const file = 'ui/assets/js/sample.js';

// The gate judges the SOURCE TREE and requires every coverage input to exist, so the fixture creates both:
// the files the coverage mentions (plus any extra the case asks for) and an empty document for each input
// the case does not supply. A case that wants a missing input passes `inputs`.
const allInputs = ['e2e', 'smoke', 'wizard', 'pre-enrollment-resume', 'unit'];

function run(files, { min = 85, sources = null, inputs = allInputs } = {}) {
  const directory = mkdtempSync(join(tmpdir(), 'speedtest-ui-gate-'));
  try {
    mkdirSync(join(directory, '.tmp', 'coverage'), { recursive: true });
    for (const name of inputs) {
      const content = files[name] ?? {};
      writeFileSync(join(directory, '.tmp', 'coverage', `${name}.json`), JSON.stringify(content));
    }
    const mentioned = new Set(Object.values(files).flatMap(document => Object.keys(document)));
    for (const path of sources ?? [...mentioned]) {
      mkdirSync(join(directory, dirname(path)), { recursive: true });
      writeFileSync(join(directory, path), '// fixture\n');
    }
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

test('AC1 JOOST-208 a UI file that no test loads is reported at zero per cent and fails', () => {
  const result = run({ e2e: coverage(10, 10) }, { sources: [file, 'ui/assets/js/pages/never-loaded.js'] });
  assert.equal(result.status, 1, result.stdout);
  assert.match(result.stdout, /0\.0%\s+0\/0\s+ui\/assets\/js\/pages\/never-loaded\.js <-- below 85/);
});

test('AC1 JOOST-208 every exclusion is printed with its reason', () => {
  const result = run({ e2e: coverage(10, 10) }, { sources: [file, 'ui/assets/js/i18n-vi.js'] });
  assert.match(result.stdout, /excluded ui\/assets\/js\/i18n-vi\.js: a generated dictionary/);
  assert.doesNotMatch(result.stdout, /\sui\/assets\/js\/i18n-vi\.js <-- below/);
});

test('AC2 JOOST-208 a run whose inputs are missing fails and names each one', () => {
  const result = run({ e2e: coverage(10, 10) }, { inputs: ['e2e'] });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /coverage inputs missing: .*smoke\.json.*wizard\.json.*pre-enrollment-resume\.json.*unit\.json/);
});

test('AC2 the pre-enrollment resume input is required on its own', () => {
  const result = run({ e2e: coverage(10, 10) }, { inputs: allInputs.filter(name => name !== 'pre-enrollment-resume') });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /coverage inputs missing: \.tmp\/coverage\/pre-enrollment-resume\.json$/m);
});

test('AC2 unique lines from the pre-enrollment resume run lift a low score over the threshold', () => {
  const base = { lines: lines(100), covered: lines(50), functions: [] };
  const low = run({ e2e: { [file]: base } });
  assert.equal(low.status, 1, low.stdout);
  const resume = { [file]: { lines: lines(100), covered: lines(100).slice(50, 90), functions: [] } };
  const union = run({ e2e: { [file]: base }, 'pre-enrollment-resume': resume });
  assert.equal(union.status, 0, union.stdout);
  assert.match(union.stdout, /90\.0%\s+90\/100\s+ui\/assets\/js\/sample\.js/);
});

test('AC2 JOOST-208 a run with no source file at all fails instead of reporting success', () => {
  const result = run({}, { sources: [] });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /no UI source file was found/);
});

test('AC3 JOOST-208 a file whose line set is empty is not counted as covered', () => {
  const result = run({ e2e: { [file]: { lines: [], covered: [], functions: [] } } }, { sources: [file] });
  assert.equal(result.status, 1, result.stdout);
  assert.match(result.stdout, /0\.0%\s+0\/0\s+ui\/assets\/js\/sample\.js <-- below 85/);
});

test('AC4 JOOST-208 the pull-request check names the narrower scope it judges', () => {
  const workflow = readFileSync(resolve('.github/workflows/ui-tests.yml'), 'utf8');
  const gateJob = readFileSync(resolve('.github/workflows/develop-gate.yml'), 'utf8');
  assert.match(gateJob, /make ui-coverage/, 'the full gate runs in the Develop gate');
  assert.doesNotMatch(workflow, /make ui-coverage/, 'the pull-request workflow runs the narrower Node coverage');
  assert.match(workflow, /name: UI unit tests and Node coverage/, 'its name states the narrower scope');
});

test('AC1 JOOST-208 every exclusion names a file of this repository', () => {
  const source = readFileSync(resolve('scripts/ui-coverage.mjs'), 'utf8');
  const entries = [...source.matchAll(/\['(ui\/assets\/js\/[^']+)',\s*'([^']+)'\]/g)];
  assert.ok(entries.length > 0, 'the exclusion list moved; this test reads it from the gate');
  for (const [, file, reason] of entries) {
    assert.ok(existsSync(resolve(file)), `excluded file does not exist: ${file}`);
    assert.ok(reason.length > 20, `the exclusion of ${file} has no reason`);
  }
});
