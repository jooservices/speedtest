import test from 'node:test';
import assert from 'node:assert/strict';
import { scenarios as buildScenarios } from './scenarios/index.mjs';
import { SHUFFLE_BOUNDS, SHUFFLE_GROUPS, orderScenarios, resolveShuffleSeed } from './scenario-order.mjs';

// Recursive stub: any property is a callable no-op, so the real manifest builds without suites.
const stub = () => new Proxy(() => {}, {
  get: (_target, key) => (typeof key === 'symbol' || key === 'then' ? undefined : stub()),
  apply: () => undefined,
});

const manifest = buildScenarios({ T: stub(), S: stub() });
const baseIds = manifest.map(scenario => scenario.id);
const { resultsStatistics, ip } = SHUFFLE_GROUPS;
const block = [...resultsStatistics, ...ip];
const start = baseIds.indexOf(SHUFFLE_BOUNDS.before) + 1;
const end = start + block.length;

test('real manifest contains the fixed anchors and the contiguous block', () => {
  assert.ok(start > 0);
  assert.deepEqual(baseIds.slice(start, end), block);
  assert.equal(baseIds[end], SHUFFLE_BOUNDS.after);
});

for (const [variant, seeds] of [['original', [0, 2, 4294967294]], ['swapped', [1, 3, 4294967295]]]) {
  for (const seed of seeds) {
    test(`seed ${seed} gives the ${variant} order and keeps every real id once`, () => {
      const ordered = orderScenarios(manifest, seed);
      assert.equal(ordered.variant, variant);
      assert.equal(ordered.scenarios.length, manifest.length);
      assert.deepEqual([...ordered.order].sort(), [...baseIds].sort());
      assert.equal(new Set(ordered.order).size, ordered.order.length);
      assert.ok(ordered.scenarios.every(scenario => manifest.includes(scenario)));
      assert.deepEqual(ordered.order.slice(0, start), baseIds.slice(0, start));
      assert.deepEqual(ordered.order.slice(end), baseIds.slice(end));
      assert.deepEqual(ordered.order.slice(start, end), variant === 'original' ? block : [...ip, ...resultsStatistics]);
      const window = ordered.order.slice(start, end);
      assert.ok(window.indexOf('SC-RES-03') < window.indexOf('SC-STAT-01'));
      assert.deepEqual(window.filter(id => resultsStatistics.includes(id)), resultsStatistics);
      if (variant === 'original') assert.deepEqual(ordered.order, baseIds);
    });
  }
}

test('orderScenarios rejects a broken block or missing anchor', () => {
  const broken = [...manifest];
  [broken[start], broken[start + 1]] = [broken[start + 1], broken[start]];
  assert.throws(() => orderScenarios(broken, 1), /contiguous/);
  assert.throws(() => orderScenarios(manifest.filter(scenario => scenario.id !== SHUFFLE_BOUNDS.after), 1), /missing anchor/);
  assert.throws(() => orderScenarios(manifest.filter(scenario => scenario.id !== SHUFFLE_BOUNDS.before), 1), /missing anchor/);
});

test('resolveShuffleSeed accepts only canonical unsigned 32-bit decimals', () => {
  assert.equal(resolveShuffleSeed({}), null);
  assert.equal(resolveShuffleSeed({ E2E_ONLY: 'auth' }), null);
  for (const [raw, value] of [['0', 0], ['7', 7], ['4294967295', 4294967295]]) {
    assert.equal(resolveShuffleSeed({ E2E_SHUFFLE_SEED: raw }), value);
  }
  assert.equal(resolveShuffleSeed({ E2E_SHUFFLE_SEED: '3', E2E_ONLY: '' }), 3);
  const messages = new Set();
  for (const raw of ['', ' 1', '1 ', '01', '+1', '-0', '-1', '1.0', '1e3', '0x1', '4294967296', 'abc', 'NaN', 'Infinity']) {
    assert.throws(() => resolveShuffleSeed({ E2E_SHUFFLE_SEED: raw }), error => { messages.add(error.message); return true; });
  }
  assert.equal(messages.size, 1, 'rejection message must not depend on the raw value');
});

test('resolveShuffleSeed rejects filtered mode without echoing E2E_ONLY', () => {
  assert.throws(
    () => resolveShuffleSeed({ E2E_SHUFFLE_SEED: '1', E2E_ONLY: 'secret-filter' }),
    error => /cannot be combined/.test(error.message) && !error.message.includes('secret-filter'),
  );
});
