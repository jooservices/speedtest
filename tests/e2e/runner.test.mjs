import assert from 'node:assert/strict';
import test from 'node:test';
import { chromium } from 'playwright';
import { checkpointOf, stage } from './diagnostics.mjs';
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
    directory: '/evidence',
    setScenario(id) { this.scenario = id; },
    async captureFailure(target) {
      const viewport = target.viewportSize ? target.viewportSize() : target.viewport;
      captures.push({ scenario: this.scenario, viewport: viewport && { ...viewport } });
      if (extra.captureFails) return { diagnostic: 'screenshot-failed' };
      return { status: 'saved', file: `/evidence/failures/${this.scenario}-1.png` };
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
  assert.equal(lines[0], 'FAIL SC-A title of SC-A: Error detail=unclassified image=failures/SC-A-1.png');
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
    'FAIL SC-A title of SC-A: Error detail=unclassified',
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
    'FAIL SC-A title of SC-A: Error detail=unclassified image=failures/SC-A-1.png',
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
  assert.equal(lines[0], 'FAIL SC-A title of SC-A: Error detail=unclassified image=failures/SC-A-1.png');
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

const SENSITIVE = ['inert-label', '203.0.113.77', 'customer.example', '/home/joos/private'];
const assertNoLeak = lines => {
  for (const line of lines) {
    for (const fragment of SENSITIVE) assert.ok(!line.includes(fragment), `a log line leaked a sensitive fragment of ${fragment.length} characters`);
  }
};
const hostile = () => Object.create(null, {
  name: { get() { throw new Error('inert-label'); } },
  message: { get() { throw new Error('203.0.113.77'); } },
  stack: { get() { throw new Error('/home/joos/private'); } },
});

test('AC1 a captured image reference never echoes an arbitrary evidence root path', async () => {
  const evidence = {
    directory: '/private/path-token',
    setScenario() {},
    async captureFailure() { return { status: 'saved', file: '/private/path-token/failures/SC-A-1.png' }; },
  };
  const { lines, failed } = await run([
    scenario('SC-A', async () => { throw new Error('original'); }),
  ], fakePage(), { evidence });
  assert.equal(failed, 1);
  assert.deepEqual(lines, ['FAIL SC-A title of SC-A: Error detail=unclassified image=failures/SC-A-1.png']);
  assert.ok(!lines.join(' ').includes('path-token'));
});

test('AC1 an image outside the recorder root or a throwing image getter cannot replace the primary failure', async () => {
  const original = new Error('original');
  const outside = {
    directory: '/safe/evidence',
    setScenario() {},
    async captureFailure() { return { status: 'saved', file: '/other/path-token/failures/SC-A-1.png' }; },
  };
  const first = await run([scenario('SC-A', async () => { throw original; })], fakePage(), { evidence: outside });
  assert.equal(first.results[0].error, original);
  assert.deepEqual(first.lines, ['FAIL SC-A title of SC-A: Error detail=unclassified']);
  const hostile = {
    directory: '/safe/evidence',
    setScenario() {},
    async captureFailure() { return Object.defineProperty({}, 'file', { get() { throw new Error('path-token'); } }); },
  };
  const second = await run([scenario('SC-A', async () => { throw original; })], fakePage(), { evidence: hostile });
  assert.equal(second.results[0].error, original);
  assert.deepEqual(second.lines, ['FAIL SC-A title of SC-A: Error detail=unclassified']);
});

test('AC1 a failed screenshot does not advertise an image that was never written', async () => {
  const evidence = {
    directory: '/safe/evidence',
    setScenario() {},
    async captureFailure() {
      return { status: 'failed', file: '/safe/evidence/failures/SC-A-1.png', diagnostic: 'screenshot-failed' };
    },
  };
  const original = new Error('original');
  const result = await run([scenario('SC-A', async () => { throw original; })], fakePage(), { evidence });
  assert.equal(result.results[0].error, original);
  assert.deepEqual(result.lines, [
    'FAIL SC-A title of SC-A: Error detail=unclassified',
    'EVIDENCE SC-A capture screenshot-failed',
  ]);
});

test('AC1 a saved image keeps its reference when manifest indexing fails', async () => {
  const evidence = {
    directory: '/evidence',
    setScenario() {},
    async captureFailure() {
      return { status: 'saved-unindexed', file: '/evidence/failures/SC-A-1.png', diagnostic: 'manifest-write-failed' };
    },
  };
  const result = await run([scenario('SC-A', async () => { throw new Error('original'); })], fakePage(), { evidence });
  assert.deepEqual(result.lines, [
    'FAIL SC-A title of SC-A: Error detail=unclassified image=failures/SC-A-1.png',
    'EVIDENCE SC-A capture manifest-write-failed',
  ]);
});

test('AC1 an unverified capture status cannot advertise an image', async () => {
  for (const status of [undefined, 'pending']) {
    const evidence = {
      directory: '/evidence',
      setScenario() {},
      async captureFailure() { return { status, file: '/evidence/failures/SC-A-1.png' }; },
    };
    const result = await run([scenario('SC-A', async () => { throw new Error('original'); })], fakePage(), { evidence });
    assert.deepEqual(result.lines, ['FAIL SC-A title of SC-A: Error detail=unclassified']);
  }
});

test('AC1 arbitrary or throwing capture diagnostics cannot leak or replace the primary failure', async () => {
  const original = new Error('original');
  const hostile = [
    { diagnostic: '/home/joos/private?token=hidden 203.0.113.77' },
    Object.defineProperty({}, 'diagnostic', { get() { throw new Error('private'); } }),
  ];
  for (const result of hostile) {
    const evidence = { setScenario() {}, async captureFailure() { return result; } };
    const outcome = await run([scenario('SC-A', async () => { throw original; })], fakePage(), { evidence });
    assert.equal(outcome.results[0].error, original);
    assert.deepEqual(outcome.lines, [
      'FAIL SC-A title of SC-A: Error detail=unclassified',
      'EVIDENCE SC-A capture capture-diagnostic-unavailable',
    ]);
  }
});

test('AC1 a checkpoint and a timeout stay visible while live data never reaches the log', async () => {
  const timeout = Object.assign(new Error('locator.waitFor: Timeout 30000ms exceeded at https://customer.example/api?token=inert-label from 203.0.113.77 in /home/joos/private'), { name: 'TimeoutError' });
  const { lines, results, failed, captures } = await run([
    scenario('SC-A', () => stage('wait-for-acknowledgement', async () => { throw timeout; })),
    scenario('SC-B', async () => { throw new Error('plain inert-label'); }),
  ], fakePage());
  assert.equal(failed, 2);
  assert.equal(results[0].error, timeout);
  assert.deepEqual(lines, [
    'FAIL SC-A title of SC-A: TimeoutError stage=wait-for-acknowledgement image=failures/SC-A-1.png',
    'FAIL SC-B title of SC-B: Error detail=unclassified image=failures/SC-B-1.png',
  ]);
  assert.equal(captures.length, 2);
  assertNoLeak(lines);
});

test('AC1 assertion failures expose only reviewed fixed messages, never actual or expected values', async () => {
  const { lines, failed } = await run([
    scenario('SC-A', async () => { assert.equal('inert-label', '203.0.113.77', 'a preview carries no idempotency key'); }),
    scenario('SC-B', async () => { assert.deepEqual({ url: 'https://customer.example/x' }, { ip: '203.0.113.77' }); }),
    scenario('SC-C', async () => { assert.equal(1, 2, 'inert-label is not a reviewed message'); }),
  ], fakePage());
  assert.equal(failed, 3);
  assert.deepEqual(lines, [
    `FAIL SC-A title of SC-A: AssertionError reason='a preview carries no idempotency key' image=failures/SC-A-1.png`,
    'FAIL SC-B title of SC-B: AssertionError detail=unclassified image=failures/SC-B-1.png',
    'FAIL SC-C title of SC-C: AssertionError detail=unclassified image=failures/SC-C-1.png',
  ]);
  assertNoLeak(lines);
});

test('AC1 a real multiline assertion message yields only the reviewed text, never the actual or expected values', async () => {
  const diff = (first) => `${first}\n\n+ actual - expected\n\n+ 'inert-label'\n- '203.0.113.77'\n+ https://customer.example/x\n- /qa/redacted-fixture\n`;
  const assertion = first => Object.assign(new Error(diff(first)), { name: 'AssertionError' });
  const { lines, failed } = await run([
    scenario('SC-A', async () => { throw assertion('a preview carries no idempotency key'); }),
    scenario('SC-B', async () => { throw new Error(diff('a preview carries no idempotency key')); }),
    scenario('SC-C', async () => { throw assertion('a preview carries no idempotency key inert-label'); }),
    scenario('SC-D', async () => { throw Object.assign(new Error('locator.waitFor: Timeout 30000ms exceeded at 203.0.113.77'), { name: 'TimeoutError' }); }),
  ], fakePage());
  assert.equal(failed, 4);
  assert.deepEqual(lines, [
    `FAIL SC-A title of SC-A: AssertionError reason='a preview carries no idempotency key' image=failures/SC-A-1.png`,
    'FAIL SC-B title of SC-B: Error detail=unclassified image=failures/SC-B-1.png',
    'FAIL SC-C title of SC-C: AssertionError detail=unclassified image=failures/SC-C-1.png',
    'FAIL SC-D title of SC-D: TimeoutError detail=timeout image=failures/SC-D-1.png',
  ]);
  assertNoLeak(lines);
});

test('AC1 a failure site is a reviewed project basename and line, never a local path', async () => {
  const at = frame => Object.assign(new Error('x'), {
    stack: `Error: x\n    at step (${frame})\n    at async run (file:///repo/tests/e2e/runner.mjs:10:5)`,
  });
  const names = ['alerts', 'dashboard', 'results', 'nodes', 'settings'];
  const scenarios = names.map((name, index) => scenario(`SC-${index}`, async () => {
    throw at(`file:///qa/redacted-fixture/${name}.mjs:${40 + index}:7`);
  }));
  scenarios.push(scenario('SC-X', async () => { throw at('file:///qa/redacted-fixture/other.mjs:3:1'); }));
  const { lines } = await run(scenarios, fakePage());
  assert.deepEqual(lines, [
    ...names.map((name, index) => `FAIL SC-${index} title of SC-${index}: Error site=${name}.mjs:${40 + index} image=failures/SC-${index}-1.png`),
    'FAIL SC-X title of SC-X: Error detail=unclassified image=failures/SC-X-1.png',
  ]);
  assertNoLeak(lines);
});

test('AC1 a hostile exception gets the bounded fallback and a throwing cleanup never replaces the primary failure', async () => {
  const strange = Object.assign(new Error('m'), { name: 'inert-labelError' });
  const { lines, failed, results } = await run([
    scenario('SC-A', async () => { throw hostile(); }),
    scenario('SC-B', async () => { throw 'inert-label at https://customer.example/x'; }),
    scenario('SC-C', async () => { throw strange; }),
  ], fakePage());
  assert.equal(failed, 3);
  assert.deepEqual(results.map(item => item.ok), [false, false, false]);
  assert.deepEqual(lines, ['SC-A', 'SC-B', 'SC-C'].map(id => `FAIL ${id} title of ${id}: ScenarioError detail=unclassified image=failures/${id}-1.png`));
  assertNoLeak(lines);

  const page = fakePage();
  page.setViewportSize = async () => { if (page.calls++ >= 1) throw hostile(); };
  const cleanup = await run([scenario('SC-D', async () => { throw new Error('original'); })], page);
  assert.equal(cleanup.failed, 2);
  assert.deepEqual(cleanup.lines, [
    'FAIL SC-D title of SC-D: Error detail=unclassified image=failures/SC-D-1.png',
    'CLEANUP SC-D could not restore the default viewport: ScenarioError',
  ]);
  assert.equal(cleanup.results[0].error.message, 'original');
  assertNoLeak(cleanup.lines);
});

test('AC2 a throwing recorder keeps the checkpoint of the primary failure', async () => {
  const evidence = { setScenario() {}, async captureFailure() { throw new Error('inert-label'); } };
  const { lines, failed } = await run([
    scenario('SC-A', () => stage('verify-preview-scope', async () => { throw new Error('actual 203.0.113.77'); })),
  ], fakePage(), { evidence });
  assert.equal(failed, 1);
  assert.deepEqual(lines, [
    'FAIL SC-A title of SC-A: Error stage=verify-preview-scope',
    'EVIDENCE SC-A capture recorder-failed',
  ]);
  assertNoLeak(lines);
});

test('AC1 the innermost checkpoint wins, results pass through and an unreviewed code is refused', async () => {
  assert.equal(await stage('acknowledge-one', async () => 'ok'), 'ok');
  const inner = new Error('x');
  await assert.rejects(
    stage('verify-final-state', () => stage('verify-preview-scope', async () => { throw inner; })),
    error => error === inner,
  );
  assert.equal(checkpointOf(inner), 'verify-preview-scope');
  assert.equal(checkpointOf(new Error('other')), undefined);
  await assert.rejects(stage('inert-label', async () => {}), TypeError);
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
