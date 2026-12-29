// Per-file line coverage plus function coverage for reviewed UI files, merged across browser and Node runs.
// Usage: node scripts/ui-coverage.mjs [--min 85]. Run `make e2e`, `npm run test:ui` and `npm run test:coverage` first.
import { existsSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import { merge } from '../tests/lib/v8cov.mjs';

const min = Number(process.argv[process.argv.indexOf('--min') + 1]) || 85;
const functionTargets = new Set([
  'ui/assets/js/pages/dashboard.js', 'ui/assets/js/pages/stats.js', 'ui/assets/js/ui.js'
]);
const sourceRoot = 'ui/assets/js';
// A file is judged unless it is listed here WITH ITS REASON, and the list is printed on every run, so an
// exclusion cannot hide quietly. An entry whose file no longer exists fails the run.
const excluded = new Map([
  ['ui/assets/js/i18n-vi.js', 'a generated dictionary: every entry is covered by the i18n guard, which compares it with the scanned keys'],
]);
const inputs = ['.tmp/coverage/e2e.json', '.tmp/coverage/smoke.json', '.tmp/coverage/wizard.json',
  '.tmp/coverage/pre-enrollment-resume.json', '.tmp/coverage/unit.json'];

// A run whose inputs are absent has measured nothing, and a gate that passes on nothing is worse than no
// gate: it reports success for a suite that never ran.
const missingInputs = inputs.filter(path => !existsSync(path));
if (missingInputs.length) {
  console.error(`coverage inputs missing: ${missingInputs.join(', ')}`);
  console.error('run `make ui-coverage`, which produces each of them, instead of this gate alone');
  process.exit(1);
}

// The rows come from the SOURCE TREE, not from the coverage data, so a file no test ever loads is reported
// at zero per cent instead of being invisible.
function sourceFiles(directory) {
  const found = [];
  for (const entry of readdirSync(directory, { withFileTypes: true })) {
    const path = join(directory, entry.name);
    if (entry.isDirectory()) found.push(...sourceFiles(path));
    else if (entry.name.endsWith('.js')) found.push(path);
  }
  return found.sort();
}

const all = merge(inputs);
if (!existsSync(sourceRoot)) {
  console.error(`no UI source file was found under ${sourceRoot}: the directory does not exist, so the gate would have measured nothing`);
  process.exit(1);
}
const everyFile = sourceFiles(sourceRoot);
// Only the exclusions that apply to this tree are printed. A stale entry is not the gate's business -
// it judges whatever tree it is run in, including a fixture - so the repository's own list is checked by
// the test "every exclusion names a file of this repository".
for (const [file, reason] of excluded) if (everyFile.includes(file)) console.log(`excluded ${file}: ${reason}`);
const judged = everyFile.filter(file => !excluded.has(file));
if (judged.length === 0) {
  console.error(`no UI source file was found under ${sourceRoot}; the gate would have measured nothing`);
  process.exit(1);
}
const empty = { lines: new Set(), covered: new Set(), functions: new Map() };
for (const file of judged) all[file] ??= empty;
// An empty line set is NOT full coverage: it means nothing was measured for that file.
const rows = judged.map(file => {
  const v = all[file];
  return { file, total: v.lines.size, covered: v.covered.size, pct: v.lines.size ? v.covered.size / v.lines.size * 100 : 0 };
}).sort((a, b) => a.pct - b.pct);
const detail = process.argv.includes('--detail') ? process.argv[process.argv.indexOf('--detail') + 1] : null;
if (detail) {
  const v = all[detail];
  const src = (await import('node:fs')).readFileSync(detail, 'utf8').split('\n');
  for (const l of [...v.lines].sort((a, b) => a - b)) if (!v.covered.has(l)) console.log(String(l).padStart(4), src[l - 1].slice(0, 150));
  process.exit(0);
}
let failed = 0, functionFailures = 0;
for (const r of rows) {
  const flag = r.pct < min ? ' <-- below ' + min : '';
  if (r.pct < min) failed++;
  const functions = [...all[r.file].functions.values()], called = functions.filter(fn => fn.covered).length;
  const enforceFunctions = functionTargets.has(r.file), fnFailed = enforceFunctions && (functions.length === 0 || called !== functions.length);
  if (fnFailed) functionFailures++;
  const fnSummary = enforceFunctions ? `; functions ${called}/${functions.length}${fnFailed ? ' <-- every function must be covered' : ''}` : '';
  console.log(`${r.pct.toFixed(1).padStart(6)}%  ${String(r.covered).padStart(4)}/${String(r.total).padEnd(4)} ${r.file}${fnSummary}${flag}`);
  if (fnFailed) for (const fn of functions.filter(item => !item.covered)) console.log(`         uncovered ${fn.name} at line ${fn.line}`);
}
const t = rows.reduce((a, r) => [a[0] + r.covered, a[1] + r.total], [0, 0]);
console.log(`total ${t[1] ? (t[0] / t[1] * 100).toFixed(1) : '0.0'}% of ${t[1]} lines in ${rows.length} files; ${failed} below ${min}%; ${functionFailures} reviewed files with uncovered functions`);
process.exit(failed || functionFailures ? 1 : 0);
