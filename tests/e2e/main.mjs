// Browser end-to-end scenarios against a real command center, real agents and a seeded database.
// Run with `make e2e` (needs a worktree .env, psql, Go and a Chromium; see docs/e2e.md).
import { chromium } from 'playwright';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { isAbsolute, join } from 'node:path';
import { Worker } from 'node:worker_threads';
import { startStack, startAgent, fetchAgentConfig, submitScheduledResult, submitFailedResult, sendAgentHeartbeat, stopAll, query, root } from './lib.mjs';
import { coreSteps } from './steps/core.mjs';
import { TILE_HOST } from './steps/map-tiles.mjs';
import { enginesSuite } from './suites/engines.mjs';
import { authSuite } from './suites/auth.mjs';
import { dashboardSuite } from './suites/dashboard.mjs';
import { nodesSuite } from './suites/nodes.mjs';
import { resultsSuite } from './suites/results.mjs';
import { statisticsSuite } from './suites/statistics.mjs';
import { networkSuite } from './suites/network.mjs';
import { ispsSuite } from './suites/isps.mjs';
import { schedulesSuite } from './suites/schedules.mjs';
import { alertsSuite } from './suites/alerts.mjs';
import { settingsSuite } from './suites/settings.mjs';
import { viewersSuite } from './suites/viewers.mjs';
import { qualitySuite } from './suites/quality.mjs';
import { i18nSuite } from './suites/i18n.mjs';
import { scenarios as buildScenarios } from './scenarios/index.mjs';
import { recordContract } from './contract.mjs';
import { trackCoverage } from '../lib/v8cov.mjs';
import { DEFAULT_VIEWPORT, runScenarios } from './runner.mjs';
import { createEvidence } from './evidence.mjs';
import { orderScenarios, resolveShuffleSeed } from './scenario-order.mjs';

const only = process.env.E2E_ONLY;
let shuffleSeed = null;
try { shuffleSeed = resolveShuffleSeed(process.env); }
catch (error) { console.error(`E2E shuffle configuration rejected: ${error.message}`); process.exit(2); }
let browser;
let interrupted = false;
const evidenceRoot = process.env.E2E_EVIDENCE_ROOT || join(root, '.tmp', 'e2e', 'evidence');
if (!isAbsolute(evidenceRoot)) {
  console.error('E2E evidence root must be an absolute path');
  process.exit(2);
}
const evidence = await createEvidence({
  root: evidenceRoot,
  sourceCommit: execFileSync('git', ['rev-parse', 'HEAD'], { cwd: root, encoding: 'utf8' }).trim(),
  partial: Boolean(only),
});
const handleInterrupt = signal => {
  if (interrupted) return;
  interrupted = true;
  void evidence.interrupt(signal);
  void browser?.close().catch(() => {});
};
process.on('SIGINT', handleInterrupt);
process.on('SIGTERM', handleInterrupt);
const axeSource = readFileSync(join(root, 'node_modules', 'axe-core', 'axe.min.js'), 'utf8');
const stack = await startStack();
browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
  : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
const context = await browser.newContext({ viewport: DEFAULT_VIEWPORT, acceptDownloads: true });
const page = await context.newPage();
await page.route('**/__e2e_axe.js', route => route.fulfill({ status: 200, contentType: 'text/javascript', headers: { 'cache-control': 'public, max-age=3600' }, body: axeSource }));
const coverage = await trackCoverage(page);
const problems = [];
// Map tiles are opt-in and off by default, so the suite must make zero tile requests. Any attempt is recorded and
// aborted (never answered), and the network suite asserts the list is empty.
const tileRequests = [];
// Only a sanitized count is kept (one `true` per blocked request), never the raw URL.
await context.route(TILE_HOST, route => { tileRequests.push(true); return route.abort(); });
const contractRecorder = recordContract(page, stack.browserOrigin);
page.on('console', m => { if (m.type() === 'error' || m.type() === 'warning') problems.push(`${m.type()}: ${m.text()}`); });
page.on('pageerror', e => problems.push(`pageerror: ${e.message}`));

// A local receiver for webhook test messages.
const receiver = { bodies: [], url: '' };
const receiverWorker = new Worker(new URL('./receiver-worker.mjs', import.meta.url));
await new Promise(resolve => receiverWorker.on('message', function onMessage(message) {
  if (message.body) { receiver.bodies.push(message.body); return; }
  receiver.url = `http://127.0.0.1:${message.port}/hook`;
  resolve();
}));
const ctx = { page, stack, startAgent, fetchAgentConfig, submitScheduledResult, submitFailedResult, sendAgentHeartbeat, query, problems, receiver, browser, tileRequests };
const T = coreSteps(ctx);
const S = { engines: enginesSuite(T, ctx), auth: authSuite(T, ctx), dashboard: dashboardSuite(T, ctx), nodes: nodesSuite(T, ctx), results: resultsSuite(T, ctx), statistics: statisticsSuite(T, ctx),
  network: networkSuite(T, ctx), isps: ispsSuite(T), schedules: schedulesSuite(T, ctx), alerts: alertsSuite(T, ctx), settings: settingsSuite(T, ctx), viewers: viewersSuite(T), quality: qualitySuite(T, ctx), i18n: i18nSuite(T) };
T.evidence = evidence;
const manifest = buildScenarios({ T, S });
let scenarios = manifest;
let orderError = null;
if (shuffleSeed !== null) {
  try {
    const ordered = orderScenarios(manifest, shuffleSeed);
    scenarios = ordered.scenarios;
    console.log(`e2e shuffle: seed=${ordered.seed} variant=${ordered.variant} groups=${ordered.groupOrder.join(' > ')}`);
    console.log(`e2e shuffle order: ${ordered.order.join(' ')}`);
  } catch (error) {
    orderError = error;
    console.error(`e2e shuffle order rejected: ${error.message}`);
  }
}
if (process.env.E2E_TRACE) page.on('response', r => {
  if (r.url().includes('/api/') && r.request().method() !== 'GET') console.log('  ', r.request().method(), new URL(r.url()).pathname, r.status());
});
// E2E_ONLY filters by scenario id, area or words of the title (comma separated); sign-in always runs first.
const wanted = only ? only.split(',').map(x => x.trim().toLowerCase()) : null;
const selected = sc => !wanted || sc.id === 'SC-AUTH-01' || wanted.some(w => sc.id.toLowerCase() === w || sc.area === w || sc.title.toLowerCase().includes(w));
const { results, failed: scenarioFailures } = interrupted || orderError
  ? { results: [], failed: 0 }
  : await runScenarios({ scenarios, page, problems, evidence, selected });
if (interrupted && !results.length) console.error('E2E interrupted before scenario execution');
let failed = scenarioFailures + (orderError ? 1 : 0);
console.log(`scenarios: ${results.filter(r => r.ok).length}/${results.length} passed`);
try { await coverage.finish('e2e'); }
catch { failed++; console.error('TEARDOWN coverage failed'); }
const contractResult = contractRecorder.check();
console.log(`contract: ${contractResult.responses} responses checked against docs/openapi.yaml, ${contractResult.violations.length} violations`);
for (const v of contractResult.violations) console.log('  CONTRACT ' + v);
if (contractResult.violations.length && !only) failed++;
const evidenceResult = await evidence.finish();
console.log(`evidence: ${evidenceResult.coverage} ${evidenceResult.ok ? 'PASS' : 'FAIL'} images=${evidenceResult.pages.length}/${evidenceResult.coverage === 'full' ? 11 : 'visited'} bytes=${evidenceResult.totalBytes} overhead=${(evidenceResult.overheadMs / 1000).toFixed(3)}s ${evidence.directory}`);
for (const issue of evidenceResult.failures) console.error(`EVIDENCE FAILURE ${issue}`);
failed += evidenceResult.ok ? 0 : 1;
try { await browser.close(); }
catch { failed++; console.error('TEARDOWN browser close failed'); }
process.off('SIGINT', handleInterrupt);
process.off('SIGTERM', handleInterrupt);
receiverWorker.postMessage('close');
stopAll();
void query;
process.exit(failed ? 1 : 0);
