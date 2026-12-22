import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const source = readFileSync(new URL('../../ui/assets/js/pages/nodes.js', import.meta.url), 'utf8');
const translate = text => text;
const tick = () => new Promise(resolve => setImmediate(resolve));
const plain = value => JSON.parse(JSON.stringify(value));

// Absorbs page wiring the engine review never touches, so the real file loads outside a browser.
function loose() {
  return new Proxy(function () {}, {
    get: (target, key) => (key === 'then' || typeof key === 'symbol' ? undefined : loose()),
    apply: () => loose(),
    construct: () => loose()
  });
}
const backed = values => new Proxy(values, { get: (target, key) => (key in target ? target[key] : loose()) });

// The real nodes.js closure, instrumented by the test only so it can call the page's own review.
function load() {
  const end = source.lastIndexOf('})();');
  assert.ok(end > 0, 'nodes.js keeps its closure');
  const instrumented = source.slice(0, end) + 'globalThis.__engineReview = { reviewEngineChanges: reviewEngineChanges, engineScheduleDraft: engineScheduleDraft, discardEngineDraft: discardEngineDraft }; ' + source.slice(end);
  let saved = [{ engine: 'ookla', interval: 30, offset: 0, enabled: true }];
  const writes = [], sent = [], reviews = [];
  const ST = backed({
    demo: false,
    ui: backed({ h: loose(), toast() {} }),
    fmt: loose(), stats: loose(), i18n: { t: translate },
    fleetEngines: [{ value: 'ookla', label: 'Ookla' }],
    engineSchedules: () => saved.map(row => ({ ...row })),
    engineScheduleSnapshot: () => JSON.stringify(saved),
    saveEngineSchedules(id, engines) { sent.push(engines); writes.push(plain(engines)); saved = plain(engines); return Promise.resolve(); },
    bandwidth: backed({
      staleScheduleError() { const error = new Error('stale'); error.status = 412; return error; },
      draftGuard() { let latest = 0; return { committing: false, stage: () => ++latest, isLatest: ticket => ticket === latest, retire() { latest++; } }; },
      clearDrafts() {},
      // Stands in for the review modal: the test answers it, and a confirmation runs the page's own commit once.
      reviewScheduleChange(guard, ticket, node, changes, commit) {
        return new Promise(answer => reviews.push({ changes: plain(changes), answer }))
          .then(confirmed => (confirmed ? Promise.resolve().then(commit).then(() => 'saved') : 'cancelled'));
      }
    })
  });
  const sandbox = { ST, console, setTimeout, clearTimeout, document: loose(), navigator: loose(), localStorage: loose(), location: loose() };
  sandbox.window = sandbox;
  vm.createContext(sandbox);
  vm.runInContext(instrumented, sandbox, { filename: 'nodes.js' });
  return { api: sandbox.__engineReview, ST, writes, sent, reviews };
}

const node = { id: 'n1', name: 'Edge', enabled: true };
const planned = () => [{ engine: 'ookla', interval: 5, offset: 0, enabled: true }];
const edited = error => error.edited === true;

test('an interval changed while the review is open is not written', async () => {
  const { api, ST, writes, reviews } = load();
  const selected = planned();
  const outcome = api.reviewEngineChanges(node, selected, ST.engineScheduleSnapshot(node));
  await tick();
  assert.deepEqual(reviews.map(review => review.changes), [[{ engine: 'ookla', from: 30, to: 5, wasOn: true, isOn: true }]]);
  selected[0].interval = 60;
  await tick();
  reviews[0].answer(true);
  await assert.rejects(outcome, edited);
  assert.deepEqual(writes, []);
});

test('an engine toggled while the review is open is not written', async () => {
  const { api, ST, writes, reviews } = load();
  const selected = planned();
  const outcome = api.reviewEngineChanges(node, selected, ST.engineScheduleSnapshot(node));
  await tick();
  selected[0].enabled = false;
  reviews[0].answer(true);
  await assert.rejects(outcome, edited);
  assert.deepEqual(writes, []);
});

test('a confirmed review writes the reviewed rows exactly once and later edits do not reach them', async () => {
  const { api, ST, writes, sent, reviews } = load();
  const selected = planned();
  const outcome = api.reviewEngineChanges(node, selected, ST.engineScheduleSnapshot(node));
  await tick();
  reviews[0].answer(true);
  assert.equal(await outcome, 'saved');
  selected[0].interval = 60;
  await tick();
  assert.deepEqual(writes, [[{ engine: 'ookla', interval: 5, offset: 0, enabled: true }]]);
  assert.notEqual(sent[0][0], selected[0]);
  assert.equal(sent[0][0].interval, 5);
});

test('a draft discarded or replaced during the review is not written', async () => {
  const { api, ST, writes, reviews } = load();
  const draft = api.engineScheduleDraft(node);
  draft[0].interval = 5;
  const outcome = api.reviewEngineChanges(node, draft, ST.engineScheduleSnapshot(node));
  await tick();
  api.discardEngineDraft(node.id);
  api.engineScheduleDraft(node)[0].interval = 5;
  reviews[0].answer(true);
  await assert.rejects(outcome, edited);
  assert.deepEqual(writes, []);
});

test('discarding another node during the review does not block this save', async () => {
  const { api, ST, writes, reviews } = load();
  const outcome = api.reviewEngineChanges(node, planned(), ST.engineScheduleSnapshot(node));
  await tick();
  api.discardEngineDraft('n2');
  reviews[0].answer(true);
  assert.equal(await outcome, 'saved');
  assert.equal(writes.length, 1);
});
