import assert from 'node:assert/strict';
import test from 'node:test';
import { chromium } from 'playwright';
import { DEFAULT_VIEWPORT, runScenarios } from './runner.mjs';

function fakePage({ breakAfter = Infinity } = {}) {
  const page = {
    viewport: { ...DEFAULT_VIEWPORT }, calls: 0,
    async setViewportSize(size) {
      if (page.calls++ >= breakAfter) throw new Error('browser is gone');
      page.viewport = { ...size };
    },
    async evaluate() { return undefined; },
  };
  return page;
}

const scenario = (id, run) => ({ id, title: `title of ${id}`, area: 'area', run });

function run(scenarios, page, extra = {}) {
  const lines = [];
  const captures = [];
  const evidence = extra.evidence || {
    setScenario(id) { this.scenario = id; },
    async captureFailure(target) {
      const viewport = target.viewportSize ? target.viewportSize() : target.viewport;
      captures.push({ scenario: this.scenario, viewport: viewport && { ...viewport } });
      if (extra.captureFails) return { diagnostic: 'screenshot-failed' };
      return { file: `/evidence/failures/${this.scenario}.png` };
    },
  };
  const options = { ...extra };
  delete options.evidence;
  delete options.captureFails;
  return runScenarios({ scenarios, page, problems: [], evidence, log: line => lines.push(line), ...options })
    .then(result => ({ ...result, lines, captures }));
}

test('AC1 AC2 a failed narrow scenario leaves the next one at 1440x900 with one failure record', async () => {
  const page = fakePage();
  let seen;
  const { results, failed, lines, captures } = await run([
    scenario('SC-A', async () => { await page.setViewportSize({ width: 390, height: 900 }); throw new Error('detached locator'); }),
    scenario('SC-B', async () => { seen = { ...page.viewport }; }),
  ], page);
  assert.deepEqual(seen, DEFAULT_VIEWPORT);
  assert.equal(failed, 1);
  assert.deepEqual(results.map(item => [item.id, item.ok]), [['SC-A', false], ['SC-B', true]]);
  assert.equal(results[0].error.message, 'detached locator');
  assert.equal(lines.filter(line => line.startsWith('FAIL')).length, 1);
  assert.equal(lines[0], 'FAIL SC-A title of SC-A: Error image=/evidence/failures/SC-A.png');
  assert.deepEqual(captures, [{ scenario: 'SC-A', viewport: { width: 390, height: 900 } }]);
});

test('AC1 the failure recorder sees the browser before the viewport is restored', async () => {
  const page = fakePage();
  let viewportAtCapture;
  const evidence = {
    setScenario() {},
    async captureFailure(target) { viewportAtCapture = { ...target.viewport }; return { file: '/evidence/failure.png' }; },
  };
  await run([scenario('SC-A', async () => { await page.setViewportSize({ width: 390, height: 900 }); throw new Error('boom'); })], page, { evidence });
  assert.deepEqual(viewportAtCapture, { width: 390, height: 900 });
});

test('AC2 a capture diagnostic does not replace the original scenario failure or prevent restoration', async () => {
  const page = fakePage();
  const { lines, failed, results } = await run([
    scenario('SC-A', async () => { await page.setViewportSize({ width: 390, height: 900 }); throw new Error('original'); }),
  ], page, { captureFails: true });
  assert.equal(failed, 1);
  assert.equal(results[0].error.message, 'original');
  assert.deepEqual(lines, [
    'FAIL SC-A title of SC-A: Error',
    'EVIDENCE SC-A capture screenshot-failed',
  ]);
  assert.deepEqual(page.viewport, DEFAULT_VIEWPORT);
});

test('AC2 a failure and a failed restoration are reported separately and fail the run', async () => {
  const page = fakePage({ breakAfter: 1 });
  const { lines, failed, unexecuted } = await run([
    scenario('SC-A', async () => { throw new Error('original'); }),
    scenario('SC-B', async () => {}),
  ], page);
  assert.deepEqual(lines.slice(0, 2), [
    'FAIL SC-A title of SC-A: Error image=/evidence/failures/SC-A.png',
    'CLEANUP SC-A could not restore the default viewport: Error',
  ]);
  assert.equal(failed, 3);
  assert.deepEqual(unexecuted, ['SC-B']);
});

test('AC1 a scenario never starts when boundary reset fails; remaining scenarios are unexecuted', async () => {
  const page = fakePage({ breakAfter: 0 });
  const executed = [];
  const { lines, failed, results, unexecuted } = await run([
    scenario('SC-A', async () => { executed.push('SC-A'); }),
    scenario('SC-B', async () => { executed.push('SC-B'); }),
  ], page);
  assert.deepEqual(executed, []);
  assert.deepEqual(results, []);
  assert.equal(failed, 1);
  assert.deepEqual(unexecuted, ['SC-A', 'SC-B']);
  assert.equal(lines[0], 'INFRASTRUCTURE the viewport could not be reset before SC-A: Error');
  assert.deepEqual(lines.slice(1), ['UNEXECUTED SC-A title of SC-A', 'UNEXECUTED SC-B title of SC-B']);
});

test('AC2 a console problem still fails a scenario that finished without throwing', async () => {
  const page = fakePage();
  const problems = [];
  const { lines, failed, results } = await run([scenario('SC-A', async () => { problems.push('error: Failed to load resource'); })], page, { problems });
  assert.equal(failed, 1);
  assert.equal(results[0].error.message, 'console problems: error: Failed to load resource');
  assert.equal(lines[0], 'FAIL SC-A title of SC-A: Error image=/evidence/failures/SC-A.png');
});

test('AC1 only the selected scenarios run, and a passing one is reported with its duration', async () => {
  const page = fakePage();
  const times = [1000, 3500];
  const { lines, results } = await run([scenario('SC-A', async () => {}), scenario('SC-B', async () => {})], page, {
    selected: item => item.id === 'SC-B', now: () => times.shift(),
  });
  assert.deepEqual(results.map(item => item.id), ['SC-B']);
  assert.deepEqual(lines, ['PASS SC-B title of SC-B (2.5s)']);
});

test('AC1 AC2 the real browser is restored after a responsive scenario fails', async t => {
  const browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
    : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
  t.after(() => browser.close());
  const page = await (await browser.newContext({ viewport: DEFAULT_VIEWPORT })).newPage();
  let next;
  const { failed, results, captures } = await run([
    scenario('SC-RESPONSIVE', async () => { await page.setViewportSize({ width: 390, height: 700 }); throw new Error('responsive failure'); }),
    scenario('SC-AUTH', async () => { next = page.viewportSize(); }),
  ], page);
  assert.deepEqual(next, DEFAULT_VIEWPORT);
  assert.equal(failed, 1);
  assert.deepEqual(results.map(item => item.ok), [false, true]);
  assert.deepEqual(captures[0].viewport, { width: 390, height: 700 });
});
