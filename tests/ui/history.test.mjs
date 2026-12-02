import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const source = readFileSync('ui/assets/js/pages/history.js', 'utf8');
function view(demo, nodeCount = 1, requestOverride) {
  const controls = {}, tables = [], downloads = [], requests = [], elements = [];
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
    select: (opts, value, onChange) => { if (opts[0]?.value === 'all') controls.status = onChange; if (opts.some(o => o.value === 'rate_limited')) controls.failureClass = onChange; return el('select'); },
    input: (value, onChange, attrs) => { controls[attrs['aria-label']] = onChange; return el('input'); },
    rangeSelect: (v, change) => { controls.range = change; return el('select'); },
    field: (a, b) => b, suffix: a => a, dot: () => el('i'), pageHead: () => el('header'),
    empty: (...args) => el('empty', {}, ...args), download: (...args) => downloads.push(args), toast() {}, failureClassLabel: x => x };
  const ST = { demo, ui, pages: {}, fmt: { num: String, count: String }, i18n: { t: (s, v) => v ? s.replace(/\{(\w+)\}/g, (_, k) => v[k]) : s },
    nodes: () => nodes, node: id => nodes.find(n => n.id === id), nodeColor: () => '', settings: () => ({ range: '7d' }), ranges: { '7d': 604800000, '30d': 2592000000 },
    results: ({ from }) => rows.filter(r => r.ts >= from), server: () => ({}), geo: () => ({}), ispOptions: () => [], engineSelector: () => el('engine'), can: { write: () => false }, csv: rs => rs.map(r => r.error).join('\n'),
    api: { request: async path => { requests.push(path); const p = new URL(path, 'http://localhost').searchParams; const from = Date.now() - (p.get('range') === '30d' ? 2592000000 : 604800000); const filtered = rows.filter(r => r.ts >= from && r.error.includes(p.get('q') || '')); const page = +p.get('page'), size = +p.get('size'); const response = { data: filtered.slice((page - 1) * size, page * size).map(r => ({ ...r, ts: new Date(r.ts).toISOString() })), meta: { pagination: { current_page: page, per_page: size, total: filtered.length, last_page: Math.max(1, Math.ceil(filtered.length / size)) } } }; return requestOverride ? requestOverride(path, response) : response; }, resultsCSV: async q => { requests.push(q); return 'csv'; } } };
  vm.runInNewContext(source, { window: { ST }, URLSearchParams, AbortController, Date });
  const root = el('root');
  ST.pages.history(root);
  return { controls, tables, downloads, requests, elements, root };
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
