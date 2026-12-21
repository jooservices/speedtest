import { runWithRestores } from '../e2e/steps/bandwidth-range.mjs';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { runInNewContext } from 'node:vm';

const source = readFileSync(new URL('../../ui/assets/js/pages/bandwidth.js', import.meta.url), 'utf8');
const hour = 3600000;
const day = 24 * hour;
const gib = 1024 ** 3;
const now = Date.parse('2026-12-04T12:00:00Z');
const ranges = { '6h': 6 * hour, '24h': day, '7d': 7 * day, '30d': 30 * day };

function fixture({ demo = true, samples = [] } = {}) {
  let range = '6h', refreshes = 0;
  const requests = [], node = { id: 'vm', name: 'VM' };
  const h = (tag, attrs, ...children) => ({
    tag, attrs, children, appendChild(child) { children.push(child); }, setAttribute() {},
  });
  const ST = {
    demo, ranges, selectedEngine: 'ookla', settings: () => ({ range }),
    resultISP: row => row.isp || 'isp-a', ispOptions: () => [], isps: () => [],
    engineQuery: () => '&engine=' + ST.selectedEngine,
    i18n: { t: text => text }, fmt: { bytes: Number, num: Number },
    nodes: () => [node], node: () => node, nodeColor: () => '', demoBandwidthBudgets: () => [],
    results: ({ from, to, engine }) => samples.filter(row => row.ts >= from && row.ts <= to && row.engine === engine),
    charts: { line() {} },
    refresh() { refreshes++; },
    ui: {
      h, card: (title, _description, ...children) => h('section', { title }, ...children),
      table: ({ rows }) => h('table', { rows }), dot: () => h('i'), empty: title => h('p', {}, title),
      select: (_options, _value, change) => Object.assign(h('select'), { change }),
    },
    api: { request: path => new Promise((resolve, reject) => {
      requests.push({ url: new URL(path, 'https://test.invalid'), resolve, reject });
    }) },
  };
  class Clock extends Date { static now() { return now; } }
  runInNewContext(source, { window: { ST }, Date: Clock });
  function render() {
    const root = h('main');
    ST.bandwidth.panel(root);
    const [panel] = root.children;
    const [content, [group, isp]] = panel.children;
    const [first] = content.children;
    const cards = first.attrs.class === 'grid cols-4' ? Object.fromEntries(
      first.children.map(card => card.children.map(child => child.children[0])),
    ) : {};
    const buckets = content.children.findLast(child => child.tag === 'table')?.attrs.rows || [];
    return { cards, isp, group, buckets };
  }
  return { ST, render, requests, range: value => { range = value; }, refreshes: () => refreshes };
}

function row(ts, bytes, engine = 'ookla', isp = 'isp-a') {
  return { ts, bytesDown: bytes, nodeId: 'vm', engine, isp };
}

test('AC1 demo shows 1 GiB in 6h and 3 GiB in 30d', () => {
  const app = fixture({ samples: [row(now - hour, gib), row(now - 7 * day - hour, 2 * gib)] });
  assert.equal(app.render().cards['Selected range'], gib);
  app.range('30d');
  assert.equal(app.render().cards['Selected range'], 3 * gib);
});

test('demo uses half-open UTC windows and leaves calendar measures independent', () => {
  const samples = [
    row(now - 30 * day - 1, 100),
    row(now - 7 * day - 1, 2),
    row(Date.parse('2026-12-01T00:00:00Z'), 4),
    row(now - 6 * hour, 1),
    row(now - 6 * hour - 1, 8),
    row(now, 100),
    row(now - hour, 16, 'librespeed', 'isp-b'),
    row(now - hour, 32, 'ookla', 'isp-b'),
    row(now - hour, null),
  ];
  const app = fixture({ samples });
  app.render().isp.change('isp-a');
  for (const [range, total] of Object.entries({ '6h': 1, '24h': 9, '7d': 13, '30d': 15 })) {
    app.range(range);
    const { cards } = app.render();
    assert.equal(cards['Selected range'], total, range);
    assert.equal(cards['Month to date'], 13);
    assert.equal(cards['Previous month'], 102);
    assert.equal(cards['Projected month end'], 115);
  }
  app.range('6h');
  app.ST.selectedEngine = 'librespeed';
  assert.equal(app.render().cards['Selected range'], 0);
  app.render().isp.change('isp-b');
  assert.equal(app.render().cards['Selected range'], 16);
});

test('day, week and month group the selected bytes without changing the range total', () => {
  const app = fixture({ samples: [row(now - hour, 1), row(now - day, 2), row(now - 7 * day, 4)] });
  app.range('30d');
  for (const [group, expected] of [['day', [1, 2, 4]], ['week', [3, 4]], ['month', [3, 4]]]) {
    app.render().group.change(group);
    const { buckets, cards } = app.render();
    assert.deepEqual(Array.from(buckets, row => row.totalBytes).sort((a, b) => a - b), expected);
    assert.equal(cards['Selected range'], 7);
  }
});

function usage(total) {
  return { data: {
    totals: { totalBytes: total }, monthToDate: { totalBytes: 13 },
    previousMonth: { totalBytes: 102 }, projectedMonthEnd: { totalBytes: 115 },
    comparison: { changePercent: null }, series: [],
  } };
}

test('AC3 a late 30d reply never replaces the selected 6h total', async () => {
  const app = fixture({ demo: false });
  app.range('30d'); app.render();
  app.range('6h'); app.render();
  assert.equal(app.requests.length, 2);
  const [late, selected] = app.requests;

  selected.resolve(usage(gib));
  await Promise.resolve();
  assert.equal(app.render().cards['Selected range'], gib);
  const refreshes = app.refreshes();
  late.resolve(usage(3 * gib));
  await Promise.resolve();

  assert.equal(app.render().cards['Selected range'], gib);
  assert.equal(app.refreshes(), refreshes);
});

test('remote uses the same bounds and discards stale replies after A → B → A', async () => {
  const app = fixture({ demo: false });
  app.range('30d'); app.render();
  app.range('6h'); app.render();
  assert.equal(app.requests.length, 2, 'each range must request its own snapshot');
  const [oldA, b] = app.requests;
  for (const [request, range] of [[oldA, '30d'], [b, '6h']]) {
    assert.equal(request.url.searchParams.get('from'), new Date(now - ranges[range]).toISOString());
    assert.equal(request.url.searchParams.get('to'), new Date(now).toISOString());
  }
  b.resolve(usage(1));
  await Promise.resolve();
  assert.equal(app.render().cards['Selected range'], 1);
  app.range('30d'); app.render();
  assert.equal(app.requests.length, 3);
  assert.notEqual(app.requests[2], oldA);
  assert.equal(app.requests[2].url.href, oldA.url.href, 'two distinct requests for identical A bounds in the same minute');
  app.requests[2].resolve(usage(3));
  await Promise.resolve();
  assert.equal(app.render().cards['Selected range'], 3);
  const refreshes = app.refreshes();
  oldA.resolve(usage(99));
  await Promise.resolve();
  assert.equal(app.refreshes(), refreshes);
  assert.equal(app.render().cards['Selected range'], 3);

  app.render().isp.change('isp-b');
  app.render();
  assert.equal(app.requests[3].url.searchParams.get('isp'), 'isp-b');
  app.ST.selectedEngine = 'librespeed';
  app.render();
  assert.equal(app.requests[4].url.searchParams.get('engine'), 'librespeed');
  app.render().group.change('week');
  app.render();
  assert.equal(app.requests.length, 6);
  app.requests[5].resolve(usage(0));
  app.requests[4].reject(new Error('superseded'));
  await Promise.resolve();
  const { cards } = app.render();
  assert.equal(app.refreshes(), refreshes + 3, 'only the latest reply refreshed in addition to the two filter events');
  assert.equal(cards['Selected range'], 0);
  assert.equal(cards['Projected month end'], 115);
});


function rangeAndGroup(calls, fail = {}) {
  const state = { range: '7d', group: 'week' };
  return {
    state,
    restoreRange: async () => { calls.push('range'); if (fail.range) throw fail.range; state.range = '7d'; },
    restoreGroup: async () => { calls.push('group'); if (fail.group) throw fail.group; state.group = 'week'; },
  };
}

test('runWithRestores restores the 7d range and week group after a passing exercise', async () => {
  const calls = [];
  const { state, restoreRange, restoreGroup } = rangeAndGroup(calls);
  await runWithRestores(async () => { calls.push('exercise'); state.range = '30d'; state.group = 'day'; }, restoreRange, restoreGroup);
  assert.deepEqual(calls, ['exercise', 'range', 'group']);
  assert.deepEqual(state, { range: '7d', group: 'week' });
});

test('runWithRestores reports a single cleanup failure and still restores the group', async () => {
  const calls = [];
  const rangeError = new Error('range restore failed');
  const { state, restoreRange, restoreGroup } = rangeAndGroup(calls, { range: rangeError });
  await assert.rejects(runWithRestores(async () => { calls.push('exercise'); state.group = 'day'; }, restoreRange, restoreGroup), error => error === rangeError);
  assert.deepEqual(calls, ['exercise', 'range', 'group']);
  assert.equal(state.group, 'week');
});

test('runWithRestores aggregates both cleanup failures after a passing exercise', async () => {
  const calls = [];
  const rangeError = new Error('range restore failed');
  const groupError = new Error('group restore failed');
  const { restoreRange, restoreGroup } = rangeAndGroup(calls, { range: rangeError, group: groupError });
  await assert.rejects(runWithRestores(async () => { calls.push('exercise'); }, restoreRange, restoreGroup),
    error => error instanceof AggregateError && error.errors.length === 2 && error.errors[0] === rangeError && error.errors[1] === groupError);
  assert.deepEqual(calls, ['exercise', 'range', 'group']);
});

test('runWithRestores rethrows the original exercise error when both restores fail', async () => {
  const calls = [];
  const original = new Error('7d week assertion failed');
  const { restoreRange, restoreGroup } = rangeAndGroup(calls, { range: new Error('range'), group: new Error('group') });
  await assert.rejects(runWithRestores(async () => { calls.push('exercise'); throw original; }, restoreRange, restoreGroup), error => error === original);
  assert.deepEqual(calls, ['exercise', 'range', 'group']);
});
