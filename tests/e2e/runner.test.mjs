import assert from 'node:assert/strict';
import test from 'node:test';
import { chromium } from 'playwright';
import { DEFAULT_VIEWPORT, runScenarios } from './runner.mjs';

// A page that keeps its viewport in memory; `breakAfter` makes setViewportSize fail from that call on.
function fakePage({ breakAfter = Infinity, screenshotFails = false } = {}) {
  const page = {
    viewport: { ...DEFAULT_VIEWPORT }, calls: 0, shots: [],
    async setViewportSize(size) {
      if (page.calls++ >= breakAfter) throw new Error('browser is gone');
      page.viewport = { ...size };
    },
    async evaluate() { return undefined; },
    async screenshot({ path }) { if (screenshotFails) throw new Error('no screenshot'); page.shots.push(path); },
  };
  return page;
}
const scenario = (id, run) => ({ id, title: `title of ${id}`, area: 'area', run });
const run = (scenarios, page, extra = {}) => {
  const lines = [];
  return runScenarios({ scenarios, page, problems: [], shotsDir: 'shots', log: line => lines.push(line), ...extra }).then(result => ({ ...result, lines }));
};

test('AC1 AC2 a scenario that narrows the viewport and throws leaves the next one at 1440x900, with one failure record', async () => {
  const page = fakePage();
  let seen;
  const { results, failed, lines } = await run([
    scenario('SC-A', async () => { await page.setViewportSize({ width: 390, height: 900 }); throw new Error('detached locator'); }),
    scenario('SC-B', async () => { seen = { ...page.viewport }; }),
  ], page);
  assert.deepEqual(seen, DEFAULT_VIEWPORT);
  assert.equal(failed, 1);
  assert.deepEqual(results.map(item => [item.id, item.ok]), [['SC-A', false], ['SC-B', true]]);
  assert.equal(lines.filter(line => line.startsWith('FAIL')).length, 1);
  assert.match(lines.find(line => line.startsWith('FAIL')), /^FAIL SC-A title of SC-A: detached locator$/);
  assert.deepEqual(page.shots, ['shots/FAIL-SC-A.png']);
});

test('AC1 the screenshot of a failure is taken before the viewport is restored', async () => {
  const page = fakePage();
  let viewportAtShot;
  page.screenshot = async () => { viewportAtShot = { ...page.viewport }; };
  await run([scenario('SC-A', async () => { await page.setViewportSize({ width: 390, height: 900 }); throw new Error('boom'); })], page);
  assert.deepEqual(viewportAtShot, { width: 390, height: 900 });
});

test('AC2 a screenshot error neither replaces the failure nor prevents the restoration', async () => {
  const page = fakePage({ screenshotFails: true });
  const { lines, failed } = await run([scenario('SC-A', async () => { await page.setViewportSize({ width: 390, height: 900 }); throw new Error('original'); })], page);
  assert.equal(failed, 1);
  assert.deepEqual(lines, ['FAIL SC-A title of SC-A: original']);
  assert.deepEqual(page.viewport, DEFAULT_VIEWPORT);
});

test('AC2 a failure and a failed restoration are reported as two records and fail the run', async () => {
  const page = fakePage({ breakAfter: 1 });
  const { lines, failed, unexecuted } = await run([
    scenario('SC-A', async () => { throw new Error('original'); }),
    scenario('SC-B', async () => {}),
  ], page);
  assert.deepEqual(lines.slice(0, 2), ['FAIL SC-A title of SC-A: original', 'CLEANUP SC-A could not restore the default viewport: browser is gone']);
  assert.equal(failed, 3);
  assert.deepEqual(unexecuted, ['SC-B']);
});

test('AC1 AC3 a scenario never starts when the boundary reset fails: infrastructure failure and the rest unexecuted', async () => {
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
  assert.match(lines[0], /^INFRASTRUCTURE the viewport could not be reset before SC-A: browser is gone$/);
  assert.deepEqual(lines.slice(1), ['UNEXECUTED SC-A title of SC-A', 'UNEXECUTED SC-B title of SC-B']);
});

test('AC3 a console problem still fails a scenario that finished without throwing', async () => {
  const page = fakePage();
  const problems = [];
  const { lines, failed } = await run([scenario('SC-A', async () => { problems.push('error: Failed to load resource'); })], page, { problems });
  assert.equal(failed, 1);
  assert.equal(lines[0], 'FAIL SC-A title of SC-A: console problems: error: Failed to load resource');
});

test('AC3 only the selected scenarios run, and a passing one is reported with its duration', async () => {
  const page = fakePage();
  const times = [1000, 3500];
  const { lines, results } = await run([scenario('SC-A', async () => {}), scenario('SC-B', async () => {})], page, { selected: item => item.id === 'SC-B', now: () => times.shift() });
  assert.deepEqual(results.map(item => item.id), ['SC-B']);
  assert.deepEqual(lines, ['PASS SC-B title of SC-B (2.5s)']);
});

test('AC1 AC2 in a real browser the viewport is back to 1440x900 after a responsive scenario fails', async t => {
  const browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
    : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
  t.after(() => browser.close());
  const page = await (await browser.newContext({ viewport: DEFAULT_VIEWPORT })).newPage();
  let next;
  const { failed, results } = await run([
    scenario('SC-RESPONSIVE', async () => { await page.setViewportSize({ width: 390, height: 700 }); throw new Error('responsive failure'); }),
    scenario('SC-AUTH', async () => { next = page.viewportSize(); }),
  ], page, { shotsDir: '.tmp' });
  assert.deepEqual(next, DEFAULT_VIEWPORT);
  assert.equal(failed, 1);
  assert.deepEqual(results.map(item => item.ok), [false, true]);
});
