import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const source = readFileSync('ui/assets/js/pages/history.js', 'utf8');
function view(demo, nodeCount = 1, requestOverride) {
  const controls = {}, tables = [], downloads = [], requests = [], elements = [], modals = [], slotCalls = [];
  const nodes = Array.from({ length: nodeCount }, (_, i) => ({ id: String(i + 1), name: 'VM' + (i + 1) }));
  const node = nodes[0];
  const rows = Array.from({ length: 26 }, (_, i) => ({ nodeId: '1', ts: Date.now() - (i === 25 ? 8 * 86400000 : i * 1000), status: 'failed', failureClass: 'timeout', down: i, error: 'fixture ' + i }));
  rows.push({ nodeId: '1', ts: Date.now(), status: 'ok', failureClass: null, down: 1, error: 'ok row' });
  function el(tag, attrs, ...children) {
    const e = { tag, attrs: attrs || {}, children, style: {}, classList: { toggle() {}, remove() {} }, setAttribute() {}, appendChild(c) { this.children.push(c); }, querySelectorAll() { return [{ firstChild: { style: {} } }, {}]; } };
    elements.push(e);
    return e;
  }
  const ui = { h: el, clear: e => { e.children = []; }, table: opts => { tables.push(opts); return el('table'); },
    btn: (name, opts) => { controls[opts.title || name] = opts.onClick; return el('button'); },
    select: (opts, value, onChange) => { controls['select ' + opts[0]?.value] = onChange; if (opts[0]?.value === 'all') controls.status = onChange; if (opts.some(o => o.value === 'rate_limited')) controls.failureClass = onChange; return el('select'); },
    input: (value, onChange, attrs) => { controls[attrs['aria-label']] = onChange; return el('input'); },
    rangeSelect: (v, change) => { controls.range = change; return el('select'); },
    field: (a, b) => b, suffix: a => a, dot: () => el('i'), pageHead: () => el('header'),
    empty: (...args) => el('empty', {}, ...args), download: (...args) => downloads.push(args), toast() {}, failureClassLabel: x => x,
    modal: o => { const layer = { open: true, close() { if (!layer.open) return; layer.open = false; if (o.onClose) o.onClose(); } }; layer.foot = o.actions(layer); layer.body = o.body; modals.push(layer); return layer; } };
  const ST = { demo, ui, pages: {}, fmt: { num: String, count: String }, i18n: { t: (s, v) => v ? s.replace(/\{(\w+)\}/g, (_, k) => v[k]) : s },
    nodes: () => nodes, node: id => nodes.find(n => n.id === id), nodeColor: () => '', settings: () => ({ range: '7d' }), ranges: { '7d': 604800000, '30d': 2592000000 },
    results: ({ from }) => rows.filter(r => r.ts >= from), server: () => ({}), geo: () => ({}), ispOptions: () => [], engineSelector: () => el('engine'), can: { write: () => false }, csv: rs => rs.map(r => r.error).join('\n'),
    api: { request: async path => { requests.push(path); const p = new URL(path, 'http://localhost').searchParams; const from = Date.now() - (p.get('range') === '30d' ? 2592000000 : 604800000); const filtered = rows.filter(r => r.ts >= from && r.error.includes(p.get('q') || '')); const page = +p.get('page'), size = +p.get('size'); const response = { data: filtered.slice((page - 1) * size, page * size).map(r => ({ ...r, ts: new Date(r.ts).toISOString() })), meta: { pagination: { current_page: page, per_page: size, total: filtered.length, last_page: Math.max(1, Math.ceil(filtered.length / size)) } } }; return requestOverride ? requestOverride(path, response) : response; }, resultsCSV: async q => { requests.push(q); return 'csv'; },
      slotsCSV: (q, opts) => new Promise((resolve, reject) => { slotCalls.push({ query: new URLSearchParams(String(q)), signal: opts.signal, resolve, reject }); }) } };
  vm.runInNewContext(source, { window: { ST }, URLSearchParams, AbortController, Date });
  const root = el('root');
  const cleanup = ST.pages.history(root);
  return { controls, tables, downloads, requests, elements, root, modals, slotCalls, cleanup };
}
const flush = () => new Promise(resolve => setImmediate(resolve));
const mounted = (node, predicate) => node && typeof node === 'object' &&
  (predicate(node) || (node.children || []).some(child => mounted(child, predicate)));
for (const demo of [true, false]) {
  test(`AC4 Results ${demo ? 'demo' : 'remote'} filters and exports the matching subset`, async () => {
    const p = view(demo); await flush();
    assert.equal(p.tables.at(-1).rows.length, 25);
    p.controls.range('30d'); await flush();
    p.controls['Search results']('fixture 25'); await flush();
    assert.equal(p.tables.at(-1).rows.length, 1);
    assert.equal(p.tables.at(-1).rows[0].error, 'fixture 25');
    p.controls['Export CSV'](); await flush();
    assert.equal(p.downloads.length, 1);
    if (demo) assert.equal(p.downloads[0][1], 'fixture 25');
    else { const query = new URLSearchParams(p.requests.at(-1)); assert.equal(query.get('q'), 'fixture 25'); assert.equal(query.has('page'), false); }
  });
}

const utcMinute = ms => new Date(ms).toISOString().slice(0, 16);
const alertText = layer => { const found = []; const walk = n => { if (n && typeof n === 'object') { if (n.attrs?.role === 'alert') found.push(n.children.join('')); (n.children || []).forEach(walk); } }; walk(layer.body); return found; };

test('JOOST-219 slot coverage export is not offered in demo mode', () => {
  const p = view(true, 2);
  assert.equal(p.controls['Export slot coverage'], undefined);
});

test('JOOST-219 slot coverage sends one node, engine and a default 7-day UTC window, ignoring result filters', async () => {
  const p = view(false, 2); await flush();
  p.controls['Search results']('fixture'); p.controls.status('failed'); await flush();
  p.controls['Export slot coverage'](); p.controls['Export slot coverage']();
  assert.equal(p.modals.length, 1);
  p.controls['select 1']('2'); p.controls['select ookla']('librespeed');
  p.controls['Download CSV'](); p.controls['Download CSV']();
  assert.equal(p.slotCalls.length, 1);
  const query = p.slotCalls[0].query;
  assert.deepEqual([...query.keys()], ['node', 'engine', 'from', 'to']);
  assert.equal(query.get('node'), '2');
  assert.equal(query.get('engine'), 'librespeed');
  assert.match(query.get('from'), /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:00\.000Z$/);
  assert.match(query.get('to'), /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:00\.000Z$/);
  assert.equal(Date.parse(query.get('to')) - Date.parse(query.get('from')), 7 * 86400000);
  assert.ok(Date.parse(query.get('to')) <= Date.now());
  assert.equal(p.modals[0].foot[1].disabled, true);
  p.controls['select ookla']('ookla');
  p.controls['From (UTC)'](utcMinute(Date.parse(query.get('from')) - 86400000));
  p.slotCalls[0].resolve('slots'); await flush();
  assert.deepEqual(p.downloads, [[`speedtest-slot-coverage-librespeed-${query.get('from').slice(0, 10)}.csv`, 'slots', 'text/csv']]);
  assert.equal(p.modals[0].open, false);
});

test('JOOST-219 slot coverage validates the UTC window before any request', () => {
  const p = view(false);
  p.controls['Export slot coverage']();
  const layer = p.modals[0], now = Date.now(), day = 86400000;
  const cases = [
    ['', utcMinute(now - day), 'Enter both UTC times.'],
    [utcMinute(now - day), utcMinute(now - 2 * day), 'The end must be after the start.'],
    [utcMinute(now - 33 * day), utcMinute(now - day), 'The range can be at most 31 days.'],
    [utcMinute(now - day), utcMinute(now + 2 * 3600000), 'The end cannot be in the future.']];
  for (const [from, to, message] of cases) {
    p.controls['From (UTC)'](from); p.controls['To (UTC)'](to);
    p.controls['Download CSV']();
    assert.deepEqual(alertText(layer), [message]);
  }
  assert.equal(p.slotCalls.length, 0);
});

for (const how of ['close', 'navigation']) {
  test(`JOOST-219 slot coverage download is dropped after ${how}`, async () => {
    const p = view(false);
    p.controls['Export slot coverage']();
    p.controls['Download CSV']();
    const call = p.slotCalls[0];
    if (how === 'close') p.modals[0].close(); else p.cleanup();
    assert.equal(call.signal.aborted, true);
    assert.equal(p.modals[0].open, false);
    call.resolve('late'); await flush();
    assert.equal(p.downloads.length, 0);
  });
}

test('JOOST-219 slot coverage failure shows a safe retryable error', async () => {
  const p = view(false);
  p.controls['Export slot coverage']();
  p.controls['Download CSV']();
  p.slotCalls[0].reject(new Error('<b>server detail</b>')); await flush();
  assert.deepEqual(alertText(p.modals[0]), ['Could not export slot coverage. Please retry.']);
  assert.equal(p.modals[0].foot[1].disabled, false);
  assert.equal(p.downloads.length, 0);
  p.controls['Download CSV']();
  assert.equal(p.slotCalls.length, 2);
});

test('AC1 default all-node selection omits the backend 100-ID filter', async () => {
  const p = view(false, 101); await flush();
  const query = new URL(p.requests[0], 'http://localhost').searchParams;
  assert.equal(query.has('nodes'), false);
});

test('AC4 demo other-failure filter excludes successful rows', () => {
  const p = view(true);
  p.controls.failureClass('other');
  assert.equal(p.tables.at(-1).rows.length, 0);
});

for (const lateError of [false, true]) {
  test(`AC3 stale remote ${lateError ? 'failure' : 'success'} cannot replace current filtered rows`, async () => {
    let finishOld;
    const p = view(false, 1, (path, response) => {
      if (new URL(path, 'http://localhost').searchParams.get('q') !== 'old') return response;
      return new Promise((resolve, reject) => { finishOld = lateError ? () => reject(new Error('late failure')) : () => resolve(response); });
    });
    await flush();
    p.controls.range('30d');
    await flush();
    p.controls['Search results']('old');
    await flush();
    assert.equal(typeof finishOld, 'function');
    p.controls['Search results']('fixture 25');
    await flush();
    const latest = p.tables.at(-1);
    assert.equal(latest.rows.length, 1);
    assert.equal(latest.rows[0].error, 'fixture 25');
    finishOld();
    await flush();
    assert.equal(p.tables.at(-1), latest);
    assert.ok(mounted(p.root, element => element.tag === 'table'), 'the latest table remains mounted');
    assert.equal(mounted(p.root, element => element.attrs?.role === 'alert'), false, 'a stale failure cannot mount an error alert');
  });
}

test('AC1 concurrent ingestion on the last page keeps valid rows and updates the count', async () => {
  const p = view(false, 1, (path, response) => {
    if (new URL(path, 'http://localhost').searchParams.get('page') !== '2') return response;
    return { ...response, data: [...response.data, response.data[0]] };
  });
  await flush();
  p.controls['Next page']();
  await flush();
  assert.equal(p.tables.at(-1).rows.length, 2);
  assert.ok(p.elements.some(element => element.textContent === '27 results'));
});

test('AC1 concurrent deletion of the last page returns to the remaining page', async () => {
  let deleted = false;
  const p = view(false, 1, (path, response) => {
    const page = new URL(path, 'http://localhost').searchParams.get('page');
    if (page === '2') { deleted = true; return { ...response, data: [] }; }
    if (deleted) return { ...response, meta: { pagination: { ...response.meta.pagination, total: 25, last_page: 1 } } };
    return response;
  });
  await flush();
  p.controls['Next page']();
  await flush();
  assert.equal(p.tables.at(-1).rows.length, 25);
  assert.ok(p.elements.some(element => element.textContent === '25 results'));
  assert.equal(new URL(p.requests.at(-1), 'http://localhost').searchParams.get('page'), '1');
});
