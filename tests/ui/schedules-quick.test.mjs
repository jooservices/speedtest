import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const source = readFileSync(new URL('../../ui/assets/js/pages/schedules.js', import.meta.url), 'utf8');
const stale = 'Schedules changed elsewhere. Reload and try again.';

const translate = (text, vars = {}) => text.replace(/\{(\w+)\}/g, (match, key) => String(vars[key]));
const tick = () => new Promise(resolve => setImmediate(resolve));
// Settles promise chains from both realms deterministically, without timers or sleeps.
const flush = async (rounds = 12) => { for (let i = 0; i < rounds; i++) await tick(); };
const bandwidthSource = readFileSync(new URL('../../ui/assets/js/pages/bandwidth.js', import.meta.url), 'utf8');

function deferred() {
  let resolve, reject;
  const promise = new Promise((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
}

function element(tag, attrs, children = []) {
  const el = {
    tag, attrs: { ...(attrs || {}) }, children: [], textContent: '',
    appendChild(child) { el.children.push(child); return child; },
    setAttribute(key, value) { el.attrs[key] = value; },
    getAttribute(key) { return key in el.attrs ? el.attrs[key] : null; },
    matches: selector => selector === tag,
    querySelector: () => null
  };
  [children].flat(Number.POSITIVE_INFINITY).forEach(child => { if (child != null && child !== false) el.children.push(child); });
  return el;
}
const h = (tag, attrs, ...children) => element(tag, attrs, children);

function texts(node, out = []) {
  if (node == null || node === false) return out;
  if (Array.isArray(node)) { node.forEach(child => texts(child, out)); return out; }
  if (typeof node !== 'object') { out.push(String(node)); return out; }
  if (node.textContent) out.push(node.textContent);
  (node.children || []).forEach(child => texts(child, out));
  return out;
}
const bodyText = dialog => texts(dialog.body).join(' ');
// Reads one review row rendered as <div><dt>label</dt><dd>Now: … · After: …</dd></div>.
function pair(dialog, label) {
  const queue = [dialog.body];
  while (queue.length) {
    const node = queue.shift();
    if (Array.isArray(node)) { queue.push(...node); continue; }
    if (!node || typeof node !== 'object' || !Array.isArray(node.children)) continue;
    const [dt, dd] = node.children;
    if (dt && dt.tag === 'dt' && texts(dt).join('') === label) return texts(dd).join('');
    queue.push(...node.children);
  }
  return null;
}

function find(nodes, label) {
  const queue = [...nodes];
  while (queue.length) {
    const node = queue.shift();
    if (!node || typeof node !== 'object' || !Array.isArray(node.children)) continue;
    if (node.attrs['aria-label'] === label) return node;
    queue.push(...node.children);
  }
  return null;
}

function renderPage({ demo = false, node, rows, measurements = [] }) {
  const toasts = [], tables = [], saves = [], writes = [], updates = [], modals = [], requests = [];
  let saveGate = null, saveFailures = 0;
  const info = { rules: { stagger: false, maxConcurrent: 1, quiet: { quietStart: '', quietEnd: '' } }, nodes: rows, clashes: [] };
  const snapshot = n => JSON.stringify([n.primaryEngine, info.nodes.filter(x => x.nodeId === n.id).map(x => [x.engine, x.config])]);
  const base = {
    h, pageHead: () => element('header'),
    btn(label, options) { const el = element('button', options); el.label = String(label); el.textContent = String(label); return el; },
    card: (title, hint, body, actions) => element('section', null, [body, actions]),
    empty: () => element('div'), toggle: () => element('toggle'), callout: () => element('div'), dot: () => element('span'),
    select(options, value, onChange) { const el = element('select'); el.value = value; el.onChange = onChange; return el; },
    input(value, onInput, attrs = {}) { const el = element('input', attrs); el.value = value; return el; },
    table(spec) { tables.push(spec); return element('table'); },
    toast: (message, kind) => toasts.push({ message, kind }),
    // Mirrors U.modal: actions receive the layer, and close() runs onClose once (Close, Escape, backdrop).
    modal(spec) {
      const layer = {
        spec, title: spec.title, body: spec.body, closed: false,
        close() { if (layer.closed) return; layer.closed = true; if (typeof spec.onClose === 'function') spec.onClose(); }
      };
      layer.buttons = [typeof spec.actions === 'function' ? spec.actions(layer) : spec.actions].flat(Number.POSITIVE_INFINITY).filter(Boolean);
      layer.labels = layer.buttons.map(button => button.label);
      layer.press = label => {
        const button = layer.buttons.find(candidate => candidate.label === label);
        assert.ok(button, 'the dialog offers ' + label);
        button.attrs.onClick();
      };
      modals.push(layer);
      return layer;
    }
  };
  const U = base;
  const fmt = { bytes: bytes => bytes + ' B' };
  // The center transport, shaped like ST.api.request(path) -> Promise<{ data }>: every request waits until the test answers it, so reply order is explicit.
  const api = {
    request(path, options) {
      const reply = deferred();
      requests.push({ method: String((options && options.method) || 'GET').toUpperCase(), path: String(path), body: options && options.body, reply, settled: false });
      return reply.promise.then(data => ({ data }));
    }
  };
  // Mirrors ST.saveSchedule: a reviewed snapshot that no longer matches the persisted schedules is refused before any write.
  const saveSchedule = (id, input, reviewed) => {
    saves.push({ id, input, reviewed });
    return Promise.resolve(saveGate && saveGate.promise).then(() => {
      if (typeof reviewed === 'string' && reviewed !== snapshot(node)) throw Object.assign(new Error('Precondition failed'), { status: 412 });
      if (saveFailures > 0) { saveFailures--; throw Object.assign(new Error('Server error'), { status: 500 }); }
      writes.push({ id, input });
      return {};
    });
  };
  const ST = {
    demo, pages: {}, ui: U, h, i18n: { t: translate }, can: { write: () => true },
    nodes: () => [node], node: id => id === node.id ? node : undefined,
    settings: () => ({ stagger: false, maxConcurrent: 1, quietStart: '', quietEnd: '' }),
    scheduleInfo: () => info, engineScheduleSnapshot: snapshot, saveSchedule,
    updateNode: (id, patch) => updates.push({ id, patch }), nodeResults: () => [], emit() {}, on() {}, persist() {},
    // Saved engine schedules of a node: its rows from the schedule info, or its own primary schedule when none are listed (demo).
    engineSchedules: n => {
      const own = info.nodes.filter(x => x.nodeId === n.id);
      return own.length ? own.map(x => ({ engine: x.engine, ...x.config }))
        : [{ engine: n.primaryEngine, interval: n.interval, offset: n.offset || 0, enabled: n.enabled }];
    },
    // Demo measurements for the queried node and engine; empty when the test supplies none.
    results: query => measurements.filter(r => (query.nodeIds || []).includes(r.nodeId) && (!query.engine || r.engine === query.engine)),
    stats: { mean: values => values.reduce((sum, value) => sum + value, 0) / values.length },
    fmt, api, demoBandwidthBudgets: () => []
  };
  // The real bandwidth.js supplies ST.bandwidth, so the review, guard and commit logic under test is never replaced.
  const context = vm.createContext({ ST, U, h, console, setInterval: () => 0, clearInterval() {},
    setTimeout: (fn, ms, ...args) => setImmediate(fn, ...args), clearTimeout: handle => clearImmediate(handle) });
  context.window = context;
  vm.runInContext(bandwidthSource, context, { filename: 'bandwidth.js' });
  // Only the unrelated advice panel is made inert, so its passive requests never mix with review previews.
  assert.equal(typeof ST.bandwidth.advicePanel, 'function', 'the real advice panel is loaded before it is replaced');
  ST.bandwidth.advicePanel = () => element('div');
  vm.runInContext(source, context, { filename: 'schedules.js' });
  assert.equal(typeof ST.bandwidth.reviewScheduleChange, 'function', 'the real schedule review is loaded');
  const cleanup = ST.pages.schedules(element('main'));
  if (typeof cleanup === 'function') cleanup();
  const table = tables.find(spec => (spec.rows || []).some(row => row.n === node));
  const quick = ['iv', 'off'].map(key => table.columns.find(column => column.key === key));
  assert.ok(quick.every(Boolean), 'interval and offset columns exist');
  const row = table.rows.find(candidate => candidate.n === node);
  const cells = quick.flatMap(column => Object.values(column).filter(value => typeof value === 'function').map(render => render(row, 0)));
  const interval = find(cells, 'How often for ' + node.name), offset = find(cells, 'Offset in minutes for ' + node.name);
  assert.ok(interval && offset, 'both quick edits are rendered');
  const adviceRequests = () => requests.filter(request => /advice/i.test(request.path));
  const settle = (request, outcome) => { request.settled = true; outcome(); };
  return {
    node, info, toasts, saves, writes, updates, snapshot, interval, offset, modals, requests, adviceRequests,
    dialogs: () => modals.filter(layer => !layer.closed),
    pendingAdvice: () => adviceRequests().filter(request => !request.settled),
    answer: (request, data) => settle(request, () => request.reply.resolve(data)),
    failAdvice: request => settle(request, () => request.reply.reject(Object.assign(new Error('Network down'), { status: 503 }))),
    holdSaves() { const gate = saveGate = deferred(); return () => { if (saveGate === gate) saveGate = null; gate.resolve(); }; },
    failNextSave() { saveFailures++; }
  };
}

const baseNode = () => ({ id: 'n1', name: 'Main', label: 'Home', interval: 30, offset: 5, enabled: true, primaryEngine: 'ookla' });
const scheduleRow = (engine, config) => ({ nodeId: 'n1', engine, config, upcoming: [], bytesPerDay: 0, nextRun: null });
const messages = page => page.toasts.map(toast => [toast.message, toast.kind]);
// Center advice (Go Advice wire names) for 1 MB per test: 48 tests/day * 30 days = 1.44 GB now, 288 tests/day = 8.64 GB after 30 -> 5 minutes.
// 3 GB remains in the shared budget: 1.44 GB stays within it, 8.64 GB crosses it.
const knownAdvice = () => ({ nodeId: 'n1', engine: 'ookla', intervalMinutes: 5,
  averageBytesPerTest: 1000000, estimatedBytesPerDay: 288000000, estimatedBytesPerMonth: 8640000000,
  budgetBytes: 5000000000, remainingBudgetBytes: 3000000000,
  measurementAvailable: true, sharedMeasurementsAvailable: true,
  sampleCount: 40, incompleteSampleCount: 2,
  currentIntervalMinutes: 30, currentEstimatedBytesPerMonth: 1440000000, projectedMonthlyBytesChange: 7200000000,
  currentBudgetStatus: 'within', proposedBudgetStatus: 'crossing' });
const missingAdvice = () => ({ nodeId: 'n1', engine: 'ookla', intervalMinutes: 5,
  averageBytesPerTest: null, estimatedBytesPerDay: null, estimatedBytesPerMonth: null,
  budgetBytes: 5000000000, remainingBudgetBytes: 3000000000,
  measurementAvailable: false, sharedMeasurementsAvailable: false,
  sampleCount: 0, incompleteSampleCount: 3,
  currentIntervalMinutes: 30, currentEstimatedBytesPerMonth: null, projectedMonthlyBytesChange: null,
  currentBudgetStatus: 'measurementsMissing', proposedBudgetStatus: 'measurementsMissing' });
const offHint = 'This schedule is off, so no tests run until it is turned on.';

async function chooseInterval(page, value) { page.interval.value = value; page.interval.onChange(value); await flush(); }
async function answerAll(page, data) { page.pendingAdvice().forEach(request => page.answer(request, data)); await flush(); }
async function press(dialog, label) { dialog.press(label); await flush(); }
function openDialog(page) {
  const open = page.dialogs();
  assert.equal(open.length, 1, 'exactly one review dialog is open');
  return open[0];
}

test('interval quick edits save the displayed primary schedule with the render-time snapshot after review; offsets save at once', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: false })] });
  const reviewed = page.snapshot(page.node);
  await chooseInterval(page, '60');
  assert.equal(page.adviceRequests().length, 1, 'the interval change asks for advice');
  assert.equal(page.modals.length, 0, 'the dialog waits for the advice');
  await answerAll(page, knownAdvice());
  const dialog = openDialog(page);
  assert.equal(dialog.title, 'Review schedule change for Main');
  assert.deepEqual(dialog.labels, ['Cancel', 'Confirm schedule change']);
  assert.ok(bodyText(dialog).includes(offHint), 'a disabled schedule is reviewed as off');
  assert.equal(page.saves.length, 0, 'nothing is written before the confirmation');
  await press(dialog, 'Confirm schedule change');
  page.offset.attrs.onChange({ target: { value: '99' } });
  await flush();
  assert.equal(page.modals.length, 1, 'an offset change alone opens no review');
  assert.equal(page.adviceRequests().length, 1, 'an offset change alone asks for no advice');
  assert.deepEqual(page.saves.map(save => ({ ...save.input })), [{ interval: 60, offset: 5, enabled: false }, { interval: 30, offset: 29, enabled: false }]);
  assert.ok(page.saves.every(save => save.id === 'n1' && save.reviewed === reviewed));
  assert.equal(page.writes.length, 2);
  assert.deepEqual(messages(page), [['Main: every hour', undefined], ['Main starts at minute 29', undefined]]);
});

test('quick edits refuse to overwrite a successor primary that replaced the displayed one', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  const reviewed = page.snapshot(page.node);
  page.node.primaryEngine = 'librespeed';
  page.info.nodes.push(scheduleRow('librespeed', { interval: 60, offset: 0, enabled: true }));
  await chooseInterval(page, '15');
  await answerAll(page, knownAdvice());
  await press(openDialog(page), 'Confirm schedule change');
  page.offset.attrs.onChange({ target: { value: '3' } });
  await flush();
  assert.equal(page.saves.length, 2);
  assert.ok(page.saves.every(save => save.reviewed === reviewed), 'the snapshot bound at render time is sent, not the current one');
  assert.equal(page.writes.length, 0);
  assert.deepEqual(messages(page), [[stale, 'error'], [stale, 'error']]);
});

test('a node without a displayed primary schedule is never saved from a quick edit and opens no review', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('librespeed', { interval: 60, offset: 0, enabled: true })] });
  await chooseInterval(page, '60');
  page.offset.attrs.onChange({ target: { value: '3' } });
  await flush();
  assert.equal(page.saves.length, 0);
  assert.equal(page.modals.length, 0, 'no spurious dialog for a schedule that cannot be saved');
  assert.equal(page.adviceRequests().length, 0);
  assert.deepEqual(messages(page), [[stale, 'error'], [stale, 'error']]);
});

test('real quick edits display and save the primary row when the cached node values differ', async () => {
  const node = baseNode();
  const page = renderPage({ node, rows: [scheduleRow('ookla', { interval: 60, offset: 10, enabled: true })] });
  const reviewed = page.snapshot(node);
  assert.equal(page.interval.value, 60);
  assert.equal(page.offset.value, 10);
  assert.equal(page.offset.attrs.max, 59);
  await chooseInterval(page, '120');
  await answerAll(page, knownAdvice());
  const dialog = openDialog(page);
  assert.equal(pair(dialog, 'Tests per continuous day'), 'Now: 24 · After: 12', 'the review starts from the displayed row, not the cached node');
  await press(dialog, 'Confirm schedule change');
  page.offset.attrs.onChange({ target: { value: '99' } });
  await flush();
  assert.deepEqual(page.saves.map(save => ({ ...save.input })), [{ interval: 120, offset: 10, enabled: true }, { interval: 60, offset: 59, enabled: true }]);
  assert.ok(page.saves.every(save => save.id === 'n1' && save.reviewed === reviewed));
  assert.equal(page.writes.length, 2);
  assert.deepEqual(messages(page), [['Main: every 2 hours', undefined], ['Main starts at minute 59', undefined]]);
  assert.deepEqual({ interval: node.interval, offset: node.offset }, { interval: 30, offset: 5 }, 'the shared node is not mutated');
});

test('differing cached values still refuse a save once the displayed primary row changed', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 60, offset: 10, enabled: true })] });
  page.info.nodes[0].config = { interval: 15, offset: 0, enabled: true };
  await chooseInterval(page, '120');
  await answerAll(page, knownAdvice());
  await press(openDialog(page), 'Confirm schedule change');
  page.offset.attrs.onChange({ target: { value: '3' } });
  await flush();
  assert.equal(page.saves.length, 2);
  assert.equal(page.writes.length, 0);
  assert.deepEqual(messages(page), [[stale, 'error'], [stale, 'error']]);
});

test('demo quick edits review first, then keep updating the local node only after confirmation', async () => {
  // Disabled so the demo upcoming list stays empty.
  const page = renderPage({ demo: true, node: { ...baseNode(), enabled: false }, rows: [] });
  await chooseInterval(page, '60');
  assert.equal(page.adviceRequests().length, 0, 'demo advice is computed locally from ST.results');
  const cancelled = openDialog(page);
  assert.equal(cancelled.title, 'Review schedule change for Main');
  assert.deepEqual(cancelled.labels, ['Cancel', 'Confirm schedule change']);
  await press(cancelled, 'Cancel');
  assert.deepEqual(page.updates, [], 'Cancel leaves the demo node alone');
  await chooseInterval(page, '60');
  await press(openDialog(page), 'Confirm schedule change');
  assert.deepEqual(page.updates.map(update => ({ id: update.id, ...update.patch })), [{ id: 'n1', interval: 60, offset: 5 }]);
  assert.equal(page.saves.length, 0);
});

test('AC1: changing 30 -> 5 minutes previews exact tests, known bytes and the budget crossing before any write', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  await chooseInterval(page, '5');
  assert.equal(page.pendingAdvice().length, 1);
  assert.match(page.pendingAdvice()[0].path, /[?&]node=n1(&|$)/, 'the preview asks for the node');
  assert.match(page.pendingAdvice()[0].path, /[?&]interval=5(&|$)/, 'the preview asks for the chosen interval');
  assert.equal(page.modals.length, 0, 'no dialog before the advice arrives');
  await answerAll(page, knownAdvice());
  const dialog = openDialog(page);
  assert.equal(dialog.title, 'Review schedule change for Main');
  assert.deepEqual(dialog.labels, ['Cancel', 'Confirm schedule change']);
  assert.equal(pair(dialog, 'Tests per continuous day'), 'Now: 48 · After: 288');
  assert.equal(pair(dialog, 'Estimated test data per month'), 'Now: 1440000000 B · After: 8640000000 B');
  assert.ok(pair(dialog, 'Change in test data per month').includes('7200000000 B'));
  assert.equal(pair(dialog, 'Shared budget check'), 'Now: Within the shared budget · After: Crosses the shared budget');
  assert.ok(bodyText(dialog).includes('Based on 40 complete tests in the last 30 days. 2 failed or incomplete tests are not counted.'));
  assert.ok(!bodyText(dialog).includes(offHint));
  assert.equal(page.saves.length, 0, 'the preview writes nothing');
  await press(dialog, 'Confirm schedule change');
  assert.deepEqual(page.writes.map(write => ({ id: write.id, ...write.input })), [{ id: 'n1', interval: 5, offset: 4, enabled: true }]);
  assert.ok(page.toasts.some(toast => toast.message.startsWith('Main: ') && toast.message.includes('5 minutes') && toast.kind === undefined));
});

test('AC2: Cancel, Close and a late click on a closed dialog write nothing and restore the shown interval', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  await chooseInterval(page, '5');
  await answerAll(page, knownAdvice());
  const cancelled = openDialog(page);
  await press(cancelled, 'Cancel');
  assert.equal(cancelled.closed, true);
  assert.equal(String(page.interval.value), '30', 'Cancel restores the shown interval');
  await chooseInterval(page, '5');
  await answerAll(page, knownAdvice());
  const closed = openDialog(page);
  closed.close(); // Close button, Escape or backdrop
  await flush();
  assert.equal(String(page.interval.value), '30', 'Close restores the shown interval');
  await press(cancelled, 'Confirm schedule change');
  await press(closed, 'Confirm schedule change');
  assert.equal(page.dialogs().length, 0);
  assert.equal(page.saves.length, 0, 'no write on cancel');
  assert.equal(page.writes.length, 0);
  assert.deepEqual(messages(page), []);
});

test('AC3: missing measurements are shown as unknown, not zero, and one confirmation still writes once', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  await chooseInterval(page, '5');
  await answerAll(page, missingAdvice());
  const dialog = openDialog(page);
  assert.equal(pair(dialog, 'Tests per continuous day'), 'Now: 48 · After: 288');
  assert.ok(bodyText(dialog).includes('No complete measurements in the last 30 days. Estimates are unknown, not zero.'));
  assert.equal(pair(dialog, 'Shared budget check'), 'Now: Unknown — no measurements for this engine · After: Unknown — no measurements for this engine');
  assert.ok(!bodyText(dialog).includes('0 B'), 'unknown bytes are never shown as zero');
  await press(dialog, 'Confirm schedule change');
  assert.deepEqual(page.writes.map(write => ({ ...write.input })), [{ interval: 5, offset: 4, enabled: true }]);
});

test('a repeated choice after Cancel consults current shared budget advice and writes nothing', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  // A peer reserves 2 GB of a 12 GB budget: 8.64 GB after the change fits in the 10 GB left.
  await chooseInterval(page, '5');
  assert.equal(page.adviceRequests().length, 1);
  await answerAll(page, { ...knownAdvice(), budgetBytes: 12000000000, remainingBudgetBytes: 10000000000, sharedReservedBytes: 2000000000, proposedBudgetStatus: 'within' });
  const before = openDialog(page);
  assert.equal(pair(before, 'Shared budget check'), 'Now: Within the shared budget · After: Within the shared budget');
  await press(before, 'Cancel');
  // The peer now reserves 9 GB: the identical choice crosses the 3 GB left.
  await chooseInterval(page, '5');
  assert.equal(page.adviceRequests().length, 2, 'the new review asks for current advice instead of reusing the cancelled one');
  assert.equal(page.dialogs().length, 0, 'the dialog waits for the current advice');
  await answerAll(page, { ...knownAdvice(), budgetBytes: 12000000000, remainingBudgetBytes: 3000000000, sharedReservedBytes: 9000000000, proposedBudgetStatus: 'crossing' });
  const after = openDialog(page);
  assert.notEqual(after, before, 'a fresh review is shown');
  assert.equal(pair(after, 'Shared budget check'), 'Now: Within the shared budget · After: Crosses the shared budget');
  assert.equal(page.adviceRequests().length, 2);
  assert.equal(page.saves.length, 0, 'nothing is written before confirmation');
  assert.equal(page.writes.length, 0);
});

test('AC3: failed advice is reported as unknown and retried on the next change instead of reused', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  await chooseInterval(page, '5');
  page.failAdvice(page.pendingAdvice()[0]);
  await flush();
  const failed = openDialog(page);
  assert.ok(bodyText(failed).includes('Advice is unavailable, so estimates are unknown. Check the connection before confirming.'));
  await press(failed, 'Cancel');
  assert.equal(page.saves.length, 0);
  await chooseInterval(page, '5');
  assert.equal(page.adviceRequests().length, 2, 'the failed preview is asked for again');
  await answerAll(page, knownAdvice());
  assert.ok(bodyText(openDialog(page)).includes('Based on 40 complete tests in the last 30 days.'));
});

test('a delayed reply for an older interval choice cannot open a dialog or win the write', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  await chooseInterval(page, '5');
  await chooseInterval(page, '15');
  assert.equal(page.adviceRequests().length, 2);
  const [older, newer] = page.adviceRequests();
  page.answer(newer, knownAdvice());
  await flush();
  const dialog = openDialog(page);
  assert.equal(pair(dialog, 'Tests per continuous day'), 'Now: 48 · After: 96');
  page.answer(older, knownAdvice());
  await flush();
  assert.equal(page.modals.length, 1, 'the older reply is superseded');
  await press(dialog, 'Confirm schedule change');
  assert.deepEqual(page.writes.map(write => ({ ...write.input })), [{ interval: 15, offset: 5, enabled: true }]);
});

test('a failed write cannot be replayed from the same confirmation', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  page.failNextSave();
  await chooseInterval(page, '5');
  await answerAll(page, knownAdvice());
  const dialog = openDialog(page);
  await press(dialog, 'Confirm schedule change');
  assert.equal(page.saves.length, 1);
  assert.equal(page.writes.length, 0);
  assert.equal(page.toasts.at(-1).kind, 'error');
  await press(dialog, 'Confirm schedule change');
  assert.equal(page.saves.length, 1, 'the retired confirmation does not write again');
  await chooseInterval(page, '5');
  await answerAll(page, knownAdvice());
  const retry = openDialog(page);
  assert.notEqual(retry, dialog, 'a retry needs a fresh review');
  await press(retry, 'Confirm schedule change');
  assert.equal(page.saves.length, 2);
  assert.deepEqual(page.writes.map(write => ({ ...write.input })), [{ interval: 5, offset: 4, enabled: true }]);
});

test('one confirmation writes once, and a change made while it is writing opens no second review', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  const release = page.holdSaves();
  await chooseInterval(page, '5');
  await answerAll(page, knownAdvice());
  const dialog = openDialog(page);
  await press(dialog, 'Confirm schedule change');
  await press(dialog, 'Confirm schedule change');
  assert.equal(page.saves.length, 1, 'a double click is one write');
  const asked = page.adviceRequests().length;
  await chooseInterval(page, '15');
  assert.equal(page.adviceRequests().length, asked, 'a busy editor asks for no advice');
  assert.equal(page.modals.length, 1, 'a busy editor opens no review');
  release();
  await flush();
  assert.equal(page.saves.length, 1);
  assert.deepEqual(page.writes.map(write => ({ ...write.input })), [{ interval: 5, offset: 4, enabled: true }]);
});

test('a schedule changed elsewhere while the review is open is refused before any write', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  await chooseInterval(page, '5');
  await answerAll(page, knownAdvice());
  const dialog = openDialog(page);
  page.info.nodes[0].config = { interval: 30, offset: 20, enabled: true };
  await press(dialog, 'Confirm schedule change');
  assert.equal(page.saves.length, 0);
  assert.equal(page.writes.length, 0);
  assert.deepEqual(messages(page), [[stale, 'error']]);
});

test('re-choosing the shown interval and changing only the offset open no review', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: true })] });
  await chooseInterval(page, '30');
  page.offset.attrs.onChange({ target: { value: '7' } });
  await flush();
  assert.equal(page.modals.length, 0);
  assert.equal(page.adviceRequests().length, 0);
  assert.deepEqual(page.saves.map(save => ({ ...save.input })), [{ interval: 30, offset: 7, enabled: true }]);
});
