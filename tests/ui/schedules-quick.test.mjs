import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const source = readFileSync(new URL('../../ui/assets/js/pages/schedules.js', import.meta.url), 'utf8');
const stale = 'Schedules changed elsewhere. Reload and try again.';

const translate = (text, vars = {}) => text.replace(/\{(\w+)\}/g, (match, key) => String(vars[key]));
const tick = () => new Promise(resolve => setImmediate(resolve));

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

function renderPage({ demo = false, node, rows }) {
  const toasts = [], tables = [], saves = [], writes = [], updates = [];
  const info = { rules: { stagger: false, maxConcurrent: 1, quiet: { quietStart: '', quietEnd: '' } }, nodes: rows, clashes: [] };
  const snapshot = n => JSON.stringify([n.primaryEngine, info.nodes.filter(x => x.nodeId === n.id).map(x => [x.engine, x.config])]);
  const U = {
    h, pageHead: () => element('header'), btn: (label, options) => element('button', options),
    card: (title, hint, body, actions) => element('section', null, [body, actions]),
    empty: () => element('div'), toggle: () => element('toggle'), callout: () => element('div'), dot: () => element('span'),
    select(options, value, onChange) { const el = element('select'); el.value = value; el.onChange = onChange; return el; },
    input(value, onInput, attrs = {}) { const el = element('input', attrs); el.value = value; return el; },
    table(spec) { tables.push(spec); return element('table'); },
    toast: (message, kind) => toasts.push({ message, kind })
  };
  // Mirrors ST.saveSchedule: a reviewed snapshot that no longer matches the persisted schedules is refused before any write.
  const saveSchedule = (id, input, reviewed) => {
    saves.push({ id, input, reviewed });
    if (typeof reviewed === 'string' && reviewed !== snapshot(node)) return Promise.reject(Object.assign(new Error('Precondition failed'), { status: 412 }));
    writes.push({ id, input });
    return Promise.resolve({});
  };
  const ST = {
    demo, pages: {}, ui: U, h, i18n: { t: translate }, can: { write: () => true },
    nodes: () => [node], node: id => id === node.id ? node : undefined,
    settings: () => ({ stagger: false, maxConcurrent: 1, quietStart: '', quietEnd: '' }),
    scheduleInfo: () => info, engineScheduleSnapshot: snapshot, saveSchedule,
    updateNode: (id, patch) => updates.push({ id, patch }), nodeResults: () => [], emit() {}, on() {}, persist() {},
    bandwidth: { advicePanel() {} }
  };
  const context = vm.createContext({ ST, U, h, setInterval: () => 0, clearInterval() {}, console });
  context.window = context;
  vm.runInContext(source, context);
  const cleanup = ST.pages.schedules(element('main'));
  if (typeof cleanup === 'function') cleanup();
  const table = tables.find(spec => spec.rows.some(row => row.n === node));
  const quick = ['iv', 'off'].map(key => table.columns.find(column => column.key === key));
  assert.ok(quick.every(Boolean), 'interval and offset columns exist');
  const row = table.rows.find(candidate => candidate.n === node);
  const cells = quick.flatMap(column => Object.values(column).filter(value => typeof value === 'function').map(render => render(row, 0)));
  const interval = find(cells, 'How often for ' + node.name), offset = find(cells, 'Offset in minutes for ' + node.name);
  assert.ok(interval && offset, 'both quick edits are rendered');
  return { node, info, toasts, saves, writes, updates, snapshot, interval, offset };
}

const baseNode = () => ({ id: 'n1', name: 'Main', label: 'Home', interval: 30, offset: 5, enabled: true, primaryEngine: 'ookla' });
const scheduleRow = (engine, config) => ({ nodeId: 'n1', engine, config, upcoming: [], bytesPerDay: 0, nextRun: null });
const messages = page => page.toasts.map(toast => [toast.message, toast.kind]);

test('interval and offset quick edits save the displayed primary schedule with the render-time snapshot', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 30, offset: 5, enabled: false })] });
  const reviewed = page.snapshot(page.node);
  page.interval.onChange('60');
  page.offset.attrs.onChange({ target: { value: '99' } });
  await tick();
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
  page.interval.onChange('15');
  page.offset.attrs.onChange({ target: { value: '3' } });
  await tick();
  assert.equal(page.saves.length, 2);
  assert.ok(page.saves.every(save => save.reviewed === reviewed), 'the snapshot bound at render time is sent, not the current one');
  assert.equal(page.writes.length, 0);
  assert.deepEqual(messages(page), [[stale, 'error'], [stale, 'error']]);
});

test('a node without a displayed primary schedule is never saved from a quick edit', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('librespeed', { interval: 60, offset: 0, enabled: true })] });
  page.interval.onChange('60');
  page.offset.attrs.onChange({ target: { value: '3' } });
  await tick();
  assert.equal(page.saves.length, 0);
  assert.deepEqual(messages(page), [[stale, 'error'], [stale, 'error']]);
});

test('real quick edits display and save the primary row when the cached node values differ', async () => {
  const node = baseNode();
  const page = renderPage({ node, rows: [scheduleRow('ookla', { interval: 60, offset: 10, enabled: true })] });
  const reviewed = page.snapshot(node);
  assert.equal(page.interval.value, 60);
  assert.equal(page.offset.value, 10);
  assert.equal(page.offset.attrs.max, 59);
  page.interval.onChange('120');
  page.offset.attrs.onChange({ target: { value: '99' } });
  await tick();
  assert.deepEqual(page.saves.map(save => ({ ...save.input })), [{ interval: 120, offset: 10, enabled: true }, { interval: 60, offset: 59, enabled: true }]);
  assert.ok(page.saves.every(save => save.id === 'n1' && save.reviewed === reviewed));
  assert.equal(page.writes.length, 2);
  assert.deepEqual(messages(page), [['Main: every 2 hours', undefined], ['Main starts at minute 59', undefined]]);
  assert.deepEqual({ interval: node.interval, offset: node.offset }, { interval: 30, offset: 5 }, 'the shared node is not mutated');
});

test('differing cached values still refuse a save once the displayed primary row changed', async () => {
  const page = renderPage({ node: baseNode(), rows: [scheduleRow('ookla', { interval: 60, offset: 10, enabled: true })] });
  page.info.nodes[0].config = { interval: 15, offset: 0, enabled: true };
  page.interval.onChange('120');
  page.offset.attrs.onChange({ target: { value: '3' } });
  await tick();
  assert.equal(page.saves.length, 2);
  assert.equal(page.writes.length, 0);
  assert.deepEqual(messages(page), [[stale, 'error'], [stale, 'error']]);
});

test('demo quick edits keep updating the local node', () => {
  // Disabled so the demo upcoming list stays empty and needs no formatter stubs.
  const page = renderPage({ demo: true, node: { ...baseNode(), enabled: false }, rows: [] });
  page.interval.onChange('60');
  assert.deepEqual(page.updates.map(update => ({ id: update.id, ...update.patch })), [{ id: 'n1', interval: 60, offset: 5 }]);
  assert.equal(page.saves.length, 0);
});
