import assert from 'node:assert/strict';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { scenarios } from './scenarios/index.mjs';
import { resultsSuite } from './suites/results.mjs';

const phrase = 'JOOST-73 failure class fixture';
const base = 'https://center.example.test';
const resultsURL = `${base}/api/results?${new URLSearchParams({ status: 'failed', q: phrase })}`;
const fixtures = ['rate_limited', 'no_network', 'server_unreachable', 'engine_missing', 'timeout', 'other'].map(
  (failureClass, i) => ({ id: `73000000-0000-4000-8000-00000000010${i + 1}`, failureClass }));
const labels = ['Rate limited', 'No network', 'Server unreachable', 'Engine missing', 'Timeout', 'Other'];

function pageWithResponses({ code = 200, wrongChip, triggerError, invalidData } = {}) {
  const log = [];
  const found = Promise.withResolvers();
  const painted = Promise.withResolvers();
  let matches, signal, responseLoop, visibleLabels = [];
  function response(url, method = 'GET', status = code, aborted = false) {
    return {
      url: () => url,
      request: () => ({ method: () => method }),
      status: () => status,
      finished: async () => {
        log.push(aborted ? 'matching request aborted' : 'matching response completed');
        return aborted ? new Error('aborted') : null;
      },
      json: async () => ({ data: invalidData ? fixtures.toReversed() : fixtures }),
    };
  }
  const search = {
    async fill(value) {
      if (value !== phrase) return;
      if (triggerError) throw new Error('private tab state');
      responseLoop = (async () => {
        // Give the already-idle page an exact canceled request and unrelated
        // responses before completing the real fixture response.
        const unrelated = [
          response(resultsURL.replace(base, 'https://unrelated.test')),
          response(resultsURL.replace('/api/results?', '/api/results/export.csv?')),
          response(resultsURL + '&status=failed'),
          response(resultsURL + '&q=again'),
          response(resultsURL.replace('status=failed', 'status=all')),
          response(resultsURL, 'POST'),
        ];
        for (const item of unrelated) assert.equal(await matches(item), false);
        assert.equal(await matches(response(resultsURL, 'GET', code, true)), false);
        await setImmediate();
        const success = response(resultsURL);
        assert.equal(await matches(success), true);
        found.resolve(success);
        await setImmediate();
        if (code === 200) {
          visibleLabels = labels.slice();
          if (wrongChip) visibleLabels[1] = wrongChip;
          log.push('rendered rows');
          painted.resolve();
        }
      })().catch(error => {
          // Mark both handled so an un-awaited one cannot raise an unhandled rejection.
          found.promise.catch(() => {});
          painted.promise.catch(() => {});
          found.reject(error);
          painted.reject(error);
        });
    },
  };
  return {
    log,
    async checkCleaned() {
      await responseLoop;
      assert.ok(signal?.aborted);
      assert.ok(log.includes('removed fixtures'));
    },
    T: {
      assert,
      url: fragment => `${base}/${fragment}`,
      page: {
        async reload() {},
        getByRole: () => search,
        getByText(text, opts) {
          assert.equal(text, '6 results');
          assert.equal(opts.exact, true);
          return { waitFor: () => painted.promise };
        },
        waitForResponse(predicate, options) {
          matches = predicate;
          signal = options.signal;
          signal.addEventListener('abort', () => found.reject(new Error('canceled')), { once: true });
          return found.promise;
        },
        locator: () => ({
          count: async () => visibleLabels.length,
          nth: index => ({ locator: () => ({ allTextContents: async () => ['Failed', visibleLabels[index]] }) }),
        }),
      },
      db: sql => {
        if (sql.startsWith('SELECT count')) return '6';
        if (sql.startsWith('DELETE') && !sql.includes('INSERT')) log.push('removed fixtures');
        return '';
      },
      eventually: async probe => assert.ok(await probe()),
      async open() {},
      async settled() {},
      selectWith: () => ({ async selectOption() {} }),
      evidence: { async captureFailure() {}, async cleanup(fn) { await fn(); } },
    },
  };
}

test('AC1 SC-RES-03 waits for the completed exact request and subsequent paint under a deterministic delay', async () => {
  const stub = pageWithResponses();
  await resultsSuite(stub.T).failureClassChip();
  await stub.checkCleaned();
  assert.deepEqual(stub.log, ['matching request aborted', 'matching response completed', 'rendered rows', 'removed fixtures']);
});

for (const [options, detail] of [
  [{ code: 500 }, 'the filtered Results request succeeds'],
  [{ invalidData: true }, 'the Results response has the exact ordered failure fixtures'],
  [{ wrongChip: 'Other' }, 'failureClass no_network maps to the exact Results chip'],
  [{ triggerError: true }, 'private tab state'],
]) {
  test(`AC2 SC-RES-03 cleans up after ${Object.keys(options)[0]}`, async () => {
    const stub = pageWithResponses(options);
    await assert.rejects(resultsSuite(stub.T).failureClassChip(), error => error.message.startsWith(detail));
    await stub.checkCleaned();
  });
}

test('AC3 full registry includes the filtered check exactly once and runs it', async () => {
  const stub = pageWithResponses();
  const factory = resultsSuite(stub.T);
  const S = new Proxy({}, { get: (_, prop) => (prop === 'results' ? factory : {}) });

  const registry = scenarios({ T: stub.T, S });
  const matches = registry.filter((check) => check.id === 'SC-RES-03');

  assert.equal(matches.length, 1);
  assert.strictEqual(matches[0].run, factory.failureClassChip);

  await matches[0].run();
  await stub.checkCleaned();
});
