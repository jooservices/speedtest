import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import test, { after } from 'node:test';
import * as fs from 'node:fs/promises';
import { join } from 'node:path';
import { chromium } from 'playwright';
import { coreSteps } from './steps/core.mjs';
import { runScenarios } from './runner.mjs';
import { createEvidence, EVIDENCE_LIMITS, PAGE_TYPES, SENSITIVE_SELECTOR } from './evidence.mjs';

const sourceCommit = 'a'.repeat(40);
const roots = [];

async function fixtureRoot() {
  // A clean checkout has no .tmp directory, so mkdtemp inside it fails with ENOENT; the UI coverage
  // runner creates it the same way (tests/ui/coverage.mjs).
  await fs.mkdir(join(process.cwd(), '.tmp'), { recursive: true });
  const root = await fs.mkdtemp(join(process.cwd(), '.tmp', 'joost-140-evidence-'));
  roots.push(root);
  return root;
}

// Timers and rounded performance.now() samples can land a few milliseconds under the requested timeout
// (19 ms was observed for 20 ms), so the lower bound allows that tolerance; the upper bound stays finite.
const TIMER_TOLERANCE_MS = 5;
const ELAPSED_UPPER_BOUND_MS = 1000;

function assertElapsedWithinTimeout(elapsedMs, timeoutMs) {
  assert.ok(Number.isFinite(elapsedMs), `elapsedMs must be finite: ${elapsedMs}`);
  assert.ok(elapsedMs >= timeoutMs - TIMER_TOLERANCE_MS, `elapsedMs ${elapsedMs} is below ${timeoutMs} ms minus tolerance`);
  assert.ok(elapsedMs < ELAPSED_UPPER_BOUND_MS, `elapsedMs ${elapsedMs} is not finite-bounded`);
}

function fakePage({
  url = 'http://example.test/#/', theme = 'dark', viewport = { width: 1440, height: 900 },
  image = Buffer.from('masked-image'), screenshot, closed = false, evaluate,
} = {}) {
  const calls = [];
  return {
    calls,
    url() { if (closed) throw new Error('closed'); return url; },
    isClosed() { return closed; },
    viewportSize() { if (closed) throw new Error('closed'); return viewport; },
    async evaluate() { if (closed) throw new Error('closed'); if (evaluate) return evaluate(); return theme; },
    locator(selector) { return { selector }; },
    async screenshot(options) {
      calls.push(options);
      if (screenshot) return screenshot(options);
      return image;
    },
    async goto(nextUrl) { url = nextUrl; },
    async waitForLoadState() {},
    getByRole() { return { waitFor: async () => {} }; },
    async setViewportSize(next) { viewport = { ...next }; },
  };
}

async function rows(directory) {
  const source = await fs.readFile(join(directory, 'manifest.jsonl'), 'utf8');
  return source.trim().split('\n').map(line => JSON.parse(line));
}

after(async () => {
  await Promise.all(roots.map(root => fs.rm(root, { recursive: true, force: true })));
});

test('AC1 the inventory has eleven page types and parallel recorders keep separate files', async () => {
  assert.deepEqual(PAGE_TYPES.map(item => item.page), [
    'Sign in', 'Dashboard', 'Nodes', 'Node detail', 'Results', 'Statistics', 'IP & location', 'ISPs', 'Schedules', 'Alerts', 'Settings',
  ]);
  assert.deepEqual(EVIDENCE_LIMITS, { captureMs: 5000, statisticsCaptureMs: 12000,
    imageBytes: 8 * 1024 * 1024, runBytes: 256 * 1024 * 1024, overheadMs: 60000 });
  const root = await fixtureRoot();
  const [first, second] = await Promise.all([
    createEvidence({ root, sourceCommit, partial: true }),
    createEvidence({ root, sourceCommit, partial: true }),
  ]);
  const page = fakePage();
  const [a, b] = await Promise.all([first.captureOptional(page), second.captureOptional(page)]);
  const [firstResult, secondResult] = await Promise.all([first.finish(), second.finish()]);
  assert.notEqual(first.runId, second.runId);
  assert.notEqual(first.workerId, second.workerId);
  assert.notEqual(a.file, b.file);
  assert.equal(firstResult.ok, true);
  assert.equal(secondResult.ok, true);
  assert.equal((await fs.readFile(a.file)).toString(), 'masked-image');
  assert.equal((await fs.readFile(b.file)).toString(), 'masked-image');
});

test('AC2 JOOST-329 a full run indexes every page with source commit, phase events and image digests', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit });
  evidence.setScenario('SC-QUALITY-01');
  const paths = [];
  for (const item of PAGE_TYPES) {
    const route = item.id === 'node-detail' ? '#/nodes/private-node-id?token=private-query' : `${item.route}?token=private-query`;
    const page = fakePage({ url: `https://example.test/?query-secret=private${route}`, theme: 'light' });
    paths.push((await evidence.capturePage(page)).file);
    if (item.id === 'settings') assert.equal((await evidence.capturePage(page)).status, 'duplicate');
  }
  const result = await evidence.finish();
  const entries = (await rows(evidence.directory)).filter(row => row.kind === 'baseline');
  assert.equal(result.ok, true);
  assert.deepEqual(entries.map(row => row.page), PAGE_TYPES.map(item => item.page));
  assert.deepEqual(entries.map(row => row.route), PAGE_TYPES.map(item => item.route));
  assert.deepEqual(entries.map(row => row.scenario), PAGE_TYPES.map(() => 'SC-QUALITY-01'));
  assert.ok(entries.every(row => row.sourceCommit === sourceCommit && row.run === evidence.runId && row.worker === evidence.workerId));
  assert.ok(entries.every(row => row.theme === 'light' && row.viewport.width === 1440 && row.viewport.height === 900));
  assert.ok(entries.every(row => Number.isFinite(Date.parse(row.timestamp)) && !row.file.startsWith('/')));
  for (const row of entries) {
    const image = await fs.readFile(join(evidence.directory, row.file));
    assert.equal(row.sha256, createHash('sha256').update(image).digest('hex'));
    assert.equal(row.deadlineMs, row.page === 'Statistics' ? 12000 : 5000);
    assert.ok(Number.isInteger(row.themeMs) && row.themeMs >= 0);
    assert.ok(Number.isInteger(row.screenshotMs) && row.screenshotMs >= 0);
    assert.deepEqual(row.phaseEvents.map(event => [event.phase, event.outcome]),
      [['theme', 'completed'], ['screenshot', 'completed']]);
    assert.ok(row.phaseEvents.every(event => Number.isInteger(event.startMs) && Number.isInteger(event.endMs)
      && event.startMs >= 0 && event.endMs >= event.startMs));
    assert.ok(row.phaseEvents[0].endMs <= row.phaseEvents[1].startMs);
  }
  assert.equal(new Set(paths).size, PAGE_TYPES.length);
  const manifest = await fs.readFile(join(evidence.directory, 'manifest.jsonl'), 'utf8');
  for (const secret of ['private-node-id', 'private-query', 'query-secret']) assert.equal(manifest.includes(secret), false);
  assert.equal(result.missing.length, 0);
  assert.equal(result.totalBytes, result.imageBytes + result.manifestBytes);
});

test('AC1 JOOST-329 a six-second Statistics capture fails under five seconds and saves under twelve', async () => {
  const root = await fixtureRoot();
  const oldEvidence = await createEvidence({ root, sourceCommit, partial: true,
    limits: { statisticsCaptureMs: 5000 } });
  const oldPage = fakePage({ url: 'https://example.test/#/stats', screenshot: async () => {
    await new Promise(resolve => setTimeout(resolve, 6000));
    return Buffer.from('masked-statistics-control');
  } });
  const oldCapture = await oldEvidence.capturePage(oldPage);
  const oldSummary = await oldEvidence.finish();
  const [oldRow] = (await rows(oldEvidence.directory)).filter(entry => entry.kind === 'baseline');
  assert.equal(oldCapture.status, 'failed');
  assert.equal(oldCapture.diagnostic, 'capture-timeout');
  assert.equal(oldSummary.ok, false);
  assert.equal(oldPage.calls[0].timeout, 5000);
  assert.equal(oldRow.deadlineMs, 5000);
  assert.equal(oldRow.sha256, undefined);

  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  const payload = Buffer.from('masked-statistics-control');
  const page = fakePage({ url: 'https://example.test/#/stats', screenshot: async () => {
    await new Promise(resolve => setTimeout(resolve, 6000));
    return payload;
  } });
  const captured = await evidence.capturePage(page);
  const summary = await evidence.finish();
  const [row] = (await rows(evidence.directory)).filter(entry => entry.kind === 'baseline');
  assert.equal(captured.status, 'saved');
  assert.equal(summary.ok, true);
  assert.equal(page.calls[0].timeout, EVIDENCE_LIMITS.statisticsCaptureMs);
  assert.equal(row.deadlineMs, 12000);
  assert.equal(row.sha256, createHash('sha256').update(payload).digest('hex'));
  assert.deepEqual(row.phaseEvents.map(event => [event.phase, event.outcome]),
    [['theme', 'completed'], ['screenshot', 'completed']]);
  assert.ok(row.phaseEvents[1].endMs - row.phaseEvents[1].startMs >= 5900);
  assert.deepEqual(await fs.readFile(captured.file), payload);
});

test('AC1 AC2 JOOST-329 Statistics hangs fail within a finite bound with phase diagnostics', async () => {
  const root = await fixtureRoot();
  const limits = { captureMs: 10, statisticsCaptureMs: 20 };
  const statistics = await createEvidence({ root, sourceCommit, partial: true, limits });
  const statsPage = fakePage({ url: 'https://example.test/#/stats', screenshot: () => new Promise(() => {}) });
  const statsResult = await statistics.capturePage(statsPage);
  assert.equal(statsResult.status, 'failed');
  assert.equal(statsResult.diagnostic, 'capture-timeout');
  assert.equal(statsPage.calls[0].timeout, 20);
  const statsRow = (await rows(statistics.directory)).find(row => row.kind === 'baseline');
  assert.equal(statsRow.phase, 'screenshot');
  assert.equal(statsRow.deadlineMs, 20);
  assertElapsedWithinTimeout(statsRow.elapsedMs, 20);
  assert.deepEqual(statsRow.phaseEvents.map(event => [event.phase, event.outcome]),
    [['theme', 'completed'], ['screenshot', 'timeout']]);
  assert.ok(statsRow.phaseEvents[1].endMs - statsRow.phaseEvents[1].startMs >= 15);
  assert.equal(statsRow.sha256, undefined);
  await statistics.finish();

  const dashboard = await createEvidence({ root, sourceCommit, partial: true, limits });
  const dashboardPage = fakePage({ url: 'https://example.test/#/', screenshot: () => new Promise(() => {}) });
  const dashboardResult = await dashboard.capturePage(dashboardPage);
  assert.equal(dashboardResult.diagnostic, 'capture-timeout');
  assert.equal(dashboardPage.calls[0].timeout, 10);
  const dashboardRow = (await rows(dashboard.directory)).find(row => row.kind === 'baseline');
  assert.equal(dashboardRow.deadlineMs, 10);
  assert.equal(dashboardRow.phaseEvents[1].outcome, 'timeout');
  await dashboard.finish();

  const theme = await createEvidence({ root, sourceCommit, partial: true, limits });
  const themePage = fakePage({ url: 'https://example.test/#/stats', evaluate: () => new Promise(() => {}) });
  const themeResult = await theme.capturePage(themePage);
  assert.equal(themeResult.diagnostic, 'capture-timeout');
  const themeRow = (await rows(theme.directory)).find(row => row.kind === 'baseline');
  assert.equal(themeRow.phase, 'theme');
  assert.deepEqual(themeRow.phaseEvents.map(event => [event.phase, event.outcome]), [['theme', 'timeout']]);
  await theme.finish();
});

test('AC1 JOOST-329 elapsed timeout assertion tolerates timer rounding but keeps both bounds', () => {
  assert.doesNotThrow(() => assertElapsedWithinTimeout(19, 20));
  assert.doesNotThrow(() => assertElapsedWithinTimeout(15, 20));
  assert.doesNotThrow(() => assertElapsedWithinTimeout(999, 20));
  assert.throws(() => assertElapsedWithinTimeout(14, 20), /below 20 ms/);
  assert.throws(() => assertElapsedWithinTimeout(1000, 20), /not finite-bounded/);
  assert.throws(() => assertElapsedWithinTimeout(Infinity, 20), /finite/);
  assert.throws(() => assertElapsedWithinTimeout(undefined, 20), /finite/);
});

test('AC2 JOOST-329 saved and failed captures expose the canonical page id', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true, limits: { statisticsCaptureMs: 20 } });
  evidence.setScenario('SC-QUALITY-01');

  const saved = await evidence.capturePage(fakePage({
    url: 'https://example.test/?query-secret=private#/nodes/private-node-id?token=private-query',
  }));
  assert.equal(saved.status, 'saved');

  // Theme evaluation is the phase before an image path exists. The statistics id is already known.
  const themeFailed = await evidence.capturePage(fakePage({
    url: 'https://example.test/#/stats', evaluate: () => new Promise(() => {}),
  }));
  assert.equal(themeFailed.status, 'failed');
  assert.equal(themeFailed.diagnostic, 'capture-timeout');
  assert.equal(themeFailed.file, null);

  const unknown = await evidence.capturePage(fakePage({ url: 'https://example.test/#/private-route?token=hidden' }));
  assert.equal(unknown.status, 'failed');
  assert.equal(unknown.diagnostic, 'page-not-in-inventory');

  const optional = await evidence.captureOptional(fakePage({ url: 'https://example.test/#/not-a-page?token=optional-secret' }));
  assert.equal(optional.status, 'saved');

  const entries = await rows(evidence.directory);
  const captures = entries.filter(row => row.kind === 'baseline' || row.kind === 'optional');
  const allowed = new Set([...PAGE_TYPES.map(item => item.id), 'unknown']);
  assert.ok(captures.every(row => allowed.has(row.pageId)));

  const savedRow = captures.find(row => row.status === 'saved' && row.kind === 'baseline');
  assert.equal(savedRow.pageId, 'node-detail');
  assert.equal(savedRow.page, 'Node detail');
  assert.equal(savedRow.route, '#/nodes/:id');
  assert.equal(savedRow.deadlineMs, EVIDENCE_LIMITS.captureMs);
  assert.equal(savedRow.sha256, createHash('sha256').update(Buffer.from('masked-image')).digest('hex'));

  const themeRow = captures.find(row => row.phase === 'theme');
  assert.equal(themeRow.pageId, 'statistics');
  assert.equal(themeRow.page, 'Statistics');
  assert.equal(themeRow.route, '#/stats');
  assert.equal(themeRow.status, 'failed');
  assert.equal(themeRow.diagnostic, 'capture-timeout');
  assert.equal(themeRow.file, null);
  assert.equal(themeRow.sha256, undefined);
  assert.equal(themeRow.deadlineMs, 20);
  assert.deepEqual(themeRow.phaseEvents.map(event => [event.phase, event.outcome]), [['theme', 'timeout']]);

  const unknownRow = captures.find(row => row.diagnostic === 'page-not-in-inventory');
  assert.equal(unknownRow.pageId, 'unknown');
  assert.equal(unknownRow.page, 'Unknown');
  assert.equal(unknownRow.route, 'unknown');
  assert.equal(unknownRow.file, null);

  const optionalRow = captures.find(row => row.kind === 'optional');
  assert.equal(optionalRow.pageId, 'unknown');
  assert.equal(optionalRow.page, 'Unknown');
  assert.equal(optionalRow.route, 'unknown');
  assert.equal(optionalRow.status, 'saved');
  assert.ok(optionalRow.sha256);

  const manifest = await fs.readFile(join(evidence.directory, 'manifest.jsonl'), 'utf8');
  for (const secret of ['private-node-id', 'private-query', 'query-secret', 'hidden', 'private-route', 'not-a-page', 'optional-secret']) {
    assert.equal(manifest.includes(secret), false);
  }
  await evidence.finish();
});

test('AC1 filtered navigation records visited pages and declares partial coverage', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  const page = fakePage();
  const T = coreSteps({ page, stack: { browserOrigin: 'https://example.test' }, query: () => {}, problems: [] });
  T.evidence = evidence;
  evidence.setScenario('SC-NODE-03');
  await T.open('#/nodes', 'Nodes');
  await T.open('#/nodes', 'Nodes');
  await T.open('#/settings', 'Settings');
  const result = await evidence.finish();
  const entries = (await rows(evidence.directory)).filter(row => row.kind === 'baseline');
  assert.equal(result.ok, true);
  assert.equal(result.coverage, 'partial');
  assert.deepEqual(entries.map(row => row.page), ['Nodes', 'Settings']);
  assert.equal(result.missing.length, 9);
});

test('AC1 captures explicit page IDs and records a route that becomes unrecognized during capture', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  const explicit = await evidence.capturePage(fakePage({ url: 'https://example.test/#/nodes' }), 'nodes');
  assert.equal(explicit.status, 'saved');

  let urlCalls = 0;
  const changingPage = fakePage();
  changingPage.url = () => {
    urlCalls++;
    if (urlCalls === 1) throw new Error('transient url');
    return 'https://example.test/#/private-route';
  };
  const unknown = await evidence.capturePage(changingPage);
  const result = await evidence.finish();
  const entries = await rows(evidence.directory);
  assert.equal(unknown.diagnostic, 'page-not-in-inventory');
  assert.equal(entries.some(row => row.kind === 'baseline' && row.diagnostic === 'page-not-in-inventory'), true);
  assert.equal(result.failures.includes('page-not-in-inventory'), true);
});

test('AC3 masks password, token, recovery, two-factor and enrolment fixtures without an unmasked fallback', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  evidence.setScenario('SC-SET-10');
  const fixtures = [
    ['input', 'password-fixture-value'], ['.token-disclosure', 'token-fixture-value'],
    ['.recovery-codes', 'recovery-fixture-value'], ['[data-testid="two-factor-key"]', 'two-factor-fixture-value'],
    ['pre', 'enrolment-fixture-value'], ['code', 'secret-command-fixture-value'],
    ['img[alt="QR code for the authenticator app"]', 'qr-fixture-value'],
  ];
  const maskSelectors = new Set(SENSITIVE_SELECTOR.split(',').map(selector => selector.trim()));
  assert.ok(fixtures.every(([selector]) => maskSelectors.has(selector)));
  const maskedPage = fakePage({ screenshot: async options => {
    assert.equal(options.fullPage, false);
    assert.equal(options.timeout, EVIDENCE_LIMITS.captureMs);
    assert.equal(options.mask.length, 1);
    assert.equal(options.mask[0].selector, SENSITIVE_SELECTOR);
    return Buffer.from('opaque-mask-applied');
  } });
  const saved = await evidence.captureFailure(maskedPage);
  const image = await fs.readFile(saved.file, 'utf8');
  const manifest = await fs.readFile(join(evidence.directory, 'manifest.jsonl'), 'utf8');
  assert.equal(saved.status, 'saved');
  for (const [, secret] of fixtures) {
    assert.equal(image.includes(secret), false);
    assert.equal(manifest.includes(secret), false);
  }

  let attempts = 0;
  const failingMaskPage = fakePage({ screenshot: async () => { attempts++; throw new Error('mask fixture failed'); } });
  evidence.setScenario('SC-SET-11');
  const failed = await evidence.captureFailure(failingMaskPage);
  const finish = await evidence.finish();
  assert.equal(attempts, 1);
  assert.equal(failed.status, 'failed');
  assert.equal(failed.diagnostic, 'screenshot-failed');
  assert.equal(await fs.stat(failed.file).then(() => true, () => false), false);
  assert.equal(finish.ok, false);
  const completeManifest = await fs.readFile(join(evidence.directory, 'manifest.jsonl'), 'utf8');
  assert.equal(completeManifest.includes('mask fixture failed'), false);
});

test('AC3 Chromium saves a masked image while the unmasked comparison stays in memory', async t => {
  const browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
    : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
  t.after(() => browser.close());
  const page = await (await browser.newContext({ viewport: { width: 900, height: 700 } })).newPage();
  await page.setContent(`<main style="font:24px sans-serif;padding:24px">
    <input value="MASK_TEST_PASSWORD_SENTINEL">
    <div class="token-disclosure">MASK_TEST_TOKEN_SENTINEL</div>
    <div class="recovery-codes">MASK_TEST_RECOVERY_SENTINEL</div>
    <div data-testid="two-factor-key">MASK_TEST_TOTP_SENTINEL</div>
    <pre><code>MASK_TEST_ENROLMENT_SENTINEL</code></pre>
    <img alt="QR code for the authenticator app" src="data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==">
  </main>`);
  const unmaskedComparison = await page.screenshot({ fullPage: false });
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  evidence.setScenario('SC-SET-10');
  const saved = await evidence.captureFailure(page);
  const maskedImage = await fs.readFile(saved.file);
  const result = await evidence.finish();
  assert.equal(saved.status, 'saved');
  assert.equal(maskedImage.equals(unmaskedComparison), false, 'the recorder output has the Playwright mask overlay');
  assert.equal(result.ok, true);
  assert.deepEqual((await fs.readdir(evidence.directory)).sort(), ['failures', 'manifest.jsonl']);
  assert.deepEqual(await fs.readdir(join(evidence.directory, 'failures')), ['SC-SET-10-1.png']);
});

test('AC2 the failure image is saved before runner viewport cleanup and the original error stays the product failure', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  let visibleState = 'initial';
  const page = fakePage({
    url: 'https://example.test/#/history?query-secret=never-record',
    screenshot: async () => Buffer.from(visibleState),
  });
  const original = new Error('forced scenario failure');
  const lines = [];
  const result = await runScenarios({
    scenarios: [{ id: 'SC-TEST-01', title: 'forced failure', run: async () => {
      await page.setViewportSize({ width: 390, height: 844 });
      visibleState = 'failing-browser-state';
      throw original;
    } }],
    page,
    problems: [],
    evidence,
    log: line => lines.push(line),
  });
  const evidenceResult = await evidence.finish();
  const failure = (await rows(evidence.directory)).find(row => row.kind === 'failure');
  assert.equal(result.failed, 1);
  assert.equal(result.results[0].error, original);
  assert.deepEqual(page.viewportSize(), { width: 1440, height: 900 });
  assert.equal((await fs.readFile(join(evidence.directory, failure.file))).toString(), 'failing-browser-state');
  assert.equal(failure.scenario, 'SC-TEST-01');
  assert.deepEqual(failure.viewport, { width: 390, height: 844 });
  assert.equal(lines.some(line => line.includes('forced scenario failure')), false);
  assert.equal(lines[0], `FAIL SC-TEST-01 forced failure: Error detail=unclassified image=${failure.file}`);
  assert.equal(lines[0].includes(root), false);
  assert.equal(evidenceResult.ok, true);
});

test('AC2 a duplicate failure hook saves one image for the scenario', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  evidence.setScenario('SC-TEST-02');
  const page = fakePage();
  const first = await evidence.captureFailure(page);
  const second = await evidence.captureFailure(page);
  await evidence.finish();
  assert.equal(first.file, second.file);
  assert.equal(page.calls.length, 1);
});

test('AC4 enforces the exact 8 MiB image bound', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  evidence.setScenario('SC-TEST-03');
  const accepted = await evidence.captureOptional(fakePage({ image: Buffer.alloc(EVIDENCE_LIMITS.imageBytes) }));
  const rejected = await evidence.captureOptional(fakePage({ image: Buffer.alloc(EVIDENCE_LIMITS.imageBytes + 1) }));
  const result = await evidence.finish();
  assert.equal(accepted.status, 'saved');
  assert.equal(rejected.diagnostic, 'image-size-limit');
  assert.equal(await fs.stat(rejected.file).then(() => true, () => false), false);
  assert.equal(result.ok, false);
  assert.equal(result.failures.includes('image-size-limit'), true);
});

test('AC4 manifest reservations enforce the run bound and a full run lists all missing pages', async () => {
  const root = await fixtureRoot();
  const bounded = await createEvidence({ root, sourceCommit, partial: true, limits: { runBytes: 5000 } });
  for (let index = 0; index < 30; index++) {
    bounded.setScenario(`SC-TEST-${String(index).padStart(2, '0')}`);
    await bounded.captureFailure(fakePage({ screenshot: async () => { throw new Error('capture fixture'); } }));
  }
  const boundedResult = await bounded.finish();
  assert.ok(boundedResult.failures.includes('run-size-limit'));
  assert.equal(boundedResult.ok, false);
  assert.ok(boundedResult.totalBytes <= 5000);

  const full = await createEvidence({ root, sourceCommit });
  const missingResult = await full.finish();
  assert.equal(missingResult.ok, false);
  assert.equal(missingResult.failures.includes('missing-required-pages'), true);
  assert.deepEqual(missingResult.missing, PAGE_TYPES.map(item => item.id));
});

test('AC4 a page-state read that never answers times out instead of holding the capture chain', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true, limits: { captureMs: 10 } });
  // The renderer stops answering: evaluate never settles. The capture must still resolve, because the
  // runner awaits it before it logs the failure and restores the viewport, and finish() waits for the chain.
  const page = fakePage({ evaluate: () => new Promise(() => {}) });
  const pending = evidence.captureFailure(page);
  await new Promise(resolve => setImmediate(resolve));
  t.mock.timers.tick(10);
  const result = await pending;
  assert.equal(result.diagnostic, 'capture-timeout');
  assert.equal(page.calls.length, 0, 'no screenshot is attempted once the page state could not be read');
  const summary = await evidence.finish();
  assert.equal(summary.ok, false);
});

test('AC4 a run that exceeds its overhead only during finalization persists the corrected result', async () => {
  const root = await fixtureRoot();
  // A clock that advances 60 ms on every read. Initialization and the capture spend 120 ms, so the run is
  // INSIDE its 150 ms budget when the summary is serialized, and the 60 ms that finalization itself costs
  // takes it to 180 ms and over. Only the correction can make the record on disk agree with the result, so
  // the test fails against an implementation that writes the summary and stops.
  let tick = 0;
  const evidence = await createEvidence({ root, sourceCommit, partial: true, limits: { overheadMs: 150 }, now: () => (tick += 60) });
  await evidence.capturePage(fakePage());
  const summary = await evidence.finish();
  assert.equal(summary.ok, false);
  assert.ok(summary.failures.includes('run-overhead-limit'));
  const terminal = (await rows(evidence.directory)).filter(row => row.scenario === 'run');
  assert.equal(terminal.length, 2, 'the first summary was written while the run was still inside its budget');
  assert.equal(terminal[0].ok, true, 'the first summary records the state as it was when it was serialized');
  assert.equal(terminal.at(-1).ok, false, 'the last terminal record on disk agrees with the returned result');
  assert.ok(terminal.at(-1).failures.includes('run-overhead-limit'));
});

test('AC4 records screenshot timeout, closed page and unavailable page diagnostics', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const root = await fixtureRoot();
  const timeoutEvidence = await createEvidence({ root, sourceCommit, partial: true, limits: { captureMs: 10 } });
  const timeoutPage = fakePage({ screenshot: () => new Promise(() => {}) });
  const pending = timeoutEvidence.captureFailure(timeoutPage);
  await new Promise(resolve => setImmediate(resolve));
  t.mock.timers.tick(10);
  const timeout = await pending;
  assert.equal(timeout.diagnostic, 'capture-timeout');
  await timeoutEvidence.finish();

  const closedEvidence = await createEvidence({ root, sourceCommit, partial: true });
  const closed = await closedEvidence.captureFailure(fakePage({ closed: true }));
  assert.equal(closed.diagnostic, 'page-closed');
  await closedEvidence.finish();

  const unavailableEvidence = await createEvidence({ root, sourceCommit, partial: true });
  const unavailablePage = fakePage();
  unavailablePage.url = () => { throw new Error('state unavailable'); };
  const unavailable = await unavailableEvidence.captureFailure(unavailablePage);
  assert.equal(unavailable.diagnostic, 'page-state-unavailable');
  await unavailableEvidence.finish();

  const nullViewportEvidence = await createEvidence({ root, sourceCommit, partial: true });
  const nullViewport = await nullViewportEvidence.captureFailure(fakePage({ viewport: null }));
  assert.equal(nullViewport.diagnostic, 'page-state-unavailable');
  await nullViewportEvidence.finish();

  const namedTimeoutEvidence = await createEvidence({ root, sourceCommit, partial: true });
  const namedTimeout = await namedTimeoutEvidence.captureFailure(fakePage({ screenshot: async () => {
    throw Object.assign(new Error('timeout fixture'), { name: 'TimeoutError' });
  } }));
  assert.equal(namedTimeout.diagnostic, 'capture-timeout');
  await namedTimeoutEvidence.finish();

  const nonBufferEvidence = await createEvidence({ root, sourceCommit, partial: true });
  const nonBuffer = await nonBufferEvidence.captureOptional(fakePage({ screenshot: async () => 'not bytes' }));
  assert.equal(nonBuffer.diagnostic, 'screenshot-failed');
  await nonBufferEvidence.finish();

  const closedDuringCaptureEvidence = await createEvidence({ root, sourceCommit, partial: true });
  const closedDuringCapture = fakePage({ screenshot: async () => {
    closedDuringCapture.isClosed = () => true;
    throw new Error('closed during capture');
  } });
  const closedCapture = await closedDuringCaptureEvidence.captureFailure(closedDuringCapture);
  assert.equal(closedCapture.diagnostic, 'page-closed');
  await closedDuringCaptureEvidence.finish();

  const unknownThemeEvidence = await createEvidence({ root, sourceCommit, partial: true });
  await unknownThemeEvidence.captureOptional(fakePage({ theme: 'unexpected' }));
  const unknownThemeRow = (await rows(unknownThemeEvidence.directory)).find(row => row.kind === 'optional');
  assert.equal(unknownThemeRow.theme, 'unknown');
  await unknownThemeEvidence.finish();
  t.mock.timers.reset();
});

test('AC4 failed image and manifest writes fail the evidence gate without storing exception text', async () => {
  const root = await fixtureRoot();
  const failingImageIO = { ...fs, writeFile: async () => { throw new Error('private write failure'); } };
  const imageEvidence = await createEvidence({ root, sourceCommit, partial: true, io: failingImageIO });
  imageEvidence.setScenario('SC-TEST-04');
  const image = await imageEvidence.captureFailure(fakePage());
  const imageResult = await imageEvidence.finish();
  assert.equal(image.diagnostic, 'image-write-failed');
  assert.equal(imageResult.ok, false);

  let appendCount = 0;
  const failingManifestIO = {
    ...fs,
    appendFile: async (...args) => {
      appendCount++;
      if (appendCount === 2) throw new Error('private manifest failure');
      return fs.appendFile(...args);
    },
  };
  const manifestEvidence = await createEvidence({ root, sourceCommit, partial: true, io: failingManifestIO });
  manifestEvidence.setScenario('SC-TEST-05');
  const manifestCapture = await manifestEvidence.captureFailure(fakePage());
  const manifestResult = await manifestEvidence.finish();
  assert.equal(manifestCapture.status, 'saved-unindexed');
  assert.equal(manifestCapture.diagnostic, 'manifest-write-failed');
  assert.equal(manifestResult.ok, false);
  const manifest = await fs.readFile(join(manifestEvidence.directory, 'manifest.jsonl'), 'utf8');
  assert.equal(manifest.includes('private manifest failure'), false);
});

test('AC4 run size and recorder overhead limits fail without exceeding configured bounds', async () => {
  const root = await fixtureRoot();
  const sizeEvidence = await createEvidence({ root, sourceCommit, partial: true, limits: { runBytes: 8192 } });
  const page = fakePage({ image: Buffer.alloc(1024) });
  let sizeFailure;
  for (let index = 0; index < 10 && !sizeFailure; index++) {
    const captured = await sizeEvidence.captureOptional(page);
    if (captured.status === 'failed') sizeFailure = captured;
  }
  const sizeResult = await sizeEvidence.finish();
  assert.equal(sizeFailure.diagnostic, 'run-size-limit');
  assert.equal(sizeResult.totalBytes <= 8192, true);
  assert.equal(sizeResult.ok, false);

  const ticks = [0, 1, 2, 60003, 60004, 60005];
  const timeEvidence = await createEvidence({
    root, sourceCommit, partial: true, limits: { overheadMs: 60000 }, now: () => ticks.shift() ?? 60005,
  });
  await timeEvidence.captureOptional(fakePage());
  const timeResult = await timeEvidence.finish();
  assert.equal(timeResult.overheadMs > EVIDENCE_LIMITS.overheadMs, true);
  assert.equal(timeResult.failures.includes('run-overhead-limit'), true);
  assert.equal(timeResult.ok, false);
});

test('AC4 cleanup diagnostics do not replace an original failure and are reported by the evidence gate', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  const original = new Error('original scenario error');
  await assert.rejects(async () => {
    try { throw original; }
    catch (error) { await evidence.captureFailure(fakePage()); throw error; }
    finally { await evidence.cleanup(async () => { throw new Error('cleanup error'); }); }
  }, error => error === original);
  const result = await evidence.finish();
  assert.equal(result.failures.includes('suite-cleanup-failed'), true);
  assert.equal(result.ok, false);
});

test('AC4 interruptions and unrecognized visited routes are indexed as evidence failures', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  evidence.setScenario('SC-TEST-06');
  const unknown = await evidence.capturePage(fakePage({ url: 'https://example.test/#/private-route?token=hidden' }));
  await evidence.interrupt('SIGTERM');
  const result = await evidence.finish();
  const entries = await rows(evidence.directory);
  assert.equal(unknown.diagnostic, 'page-not-in-inventory');
  assert.equal(result.ok, false);
  assert.ok(result.failures.includes('page-not-in-inventory'));
  assert.ok(result.failures.includes('run-interrupted'));
  assert.equal(entries.some(row => row.kind === 'baseline' && row.diagnostic === 'page-not-in-inventory'), true);
  assert.equal(entries.some(row => row.kind === 'interruption' && row.diagnostic === 'SIGTERM'), true);
  assert.equal(entries.at(-1).scenario, 'run');
});

test('AC4 SIGINT is normalized and a successful cleanup leaves the gate open', async () => {
  const root = await fixtureRoot();
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  await evidence.cleanup(async () => {});
  await evidence.interrupt('untrusted-signal');
  const result = await evidence.finish();
  const interruption = (await rows(evidence.directory)).find(row => row.kind === 'interruption');
  assert.equal(interruption.diagnostic, 'SIGINT');
  assert.equal(result.failures.includes('run-interrupted'), true);
  assert.equal(result.failures.includes('suite-cleanup-failed'), false);
});

test('AC4 recorder initialization and final manifest failures are visible and fail the gate', async () => {
  const root = await fixtureRoot();
  const failedInitializationIO = { ...fs, appendFile: async () => { throw new Error('init write'); } };
  await assert.rejects(createEvidence({ root, sourceCommit, io: failedInitializationIO }), /manifest initialization failed/);

  let appends = 0;
  const failedSummaryIO = {
    ...fs,
    appendFile: async (...args) => {
      appends++;
      if (appends === 3) throw new Error('summary write');
      return fs.appendFile(...args);
    },
  };
  const evidence = await createEvidence({ root, sourceCommit, partial: true, io: failedSummaryIO });
  await evidence.captureOptional(fakePage());
  const result = await evidence.finish();
  assert.equal(result.ok, false);
  assert.equal(result.failures.includes('manifest-write-failed'), true);
  assert.equal((await rows(evidence.directory)).some(row => row.scenario === 'run'), false);
});

test('AC3 metadata allowlists reject secret-bearing identifiers and invalid limits', async () => {
  const root = await fixtureRoot();
  await assert.rejects(createEvidence({ root, sourceCommit: 'secret-source-value' }), /invalid evidence source commit/);
  for (const limits of [
    { captureMs: Number.NaN }, { imageBytes: 0 }, { runBytes: EVIDENCE_LIMITS.runBytes + 1 },
  ]) {
    await assert.rejects(createEvidence({ root, sourceCommit, limits }), /invalid evidence limit/);
  }
  const evidence = await createEvidence({ root, sourceCommit, partial: true });
  evidence.setScenario('private-secret-scenario');
  const outcome = await evidence.captureFailure(fakePage({ url: 'https://example.test/?token=hidden#/unregistered?token=hidden' }));
  await evidence.finish();
  const manifest = await fs.readFile(join(evidence.directory, 'manifest.jsonl'), 'utf8');
  assert.equal(manifest.includes('private-secret-scenario'), false);
  assert.equal(manifest.includes('hidden'), false);
  assert.equal(outcome.file.includes('private-secret-scenario'), false);
});
