import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { runInNewContext } from 'node:vm';

const source = readFileSync(new URL('../../ui/assets/js/pages/dashboard.js', import.meta.url), 'utf8');
const allLimited = { count: 3, ok: 0, success: null, rateLimited: 3 };
const mixed = { count: 2, ok: 1, success: 100, rateLimited: 1 };
const allLimitedHint = '3 rate-limited tests excluded from success rate · no eligible tests';
const mixedHint = '1 rate-limited test excluded from success rate';

function element(tag, attrs, ...children) {
  const node = {
    tag,
    attrs,
    children: [],
    classList: { contains: name => (attrs?.class || '').split(' ').includes(name) },
    appendChild(child) {
      this.children.push(child);
      if (child && typeof child === 'object') child.parent = this;
    },
    querySelector(selector) {
      return this.children.find(child => child?.classList?.contains(selector.slice(1)));
    },
    replaceWith(value) {
      const index = this.parent.children.indexOf(this);
      this.parent.children[index] = value;
      value.parent = this.parent;
    },
    get textContent() { return this.text ?? this.children.map(child => child?.textContent ?? child ?? '').join(''); },
    set textContent(value) { this.text = value; },
  };
  children.forEach(child => node.appendChild(child));
  return node;
}

function dashboard(fallback = allLimited) {
  const requests = [];
  const settings = { range: '6h' };
  const location = { hash: '#/' };
  const events = new Map();
  const ST = {
    ui: {
      h: element,
      icon() {},
      pageHead() {},
      deltaTag: () => element('span', { class: 'delta' }),
    },
    fmt: { num: (value, decimals = 0) => value.toFixed(decimals), count: String },
    stats: {
      nodeSummary: () => fallback,
      sum: values => values.reduce((sum, value) => sum + value, 0),
      mean: () => null,
      summary: () => ({ median: null }),
    },
    i18n: { t: (message, params) => message.replace('{count}', params?.count ?? '') },
    on: (name, callback) => events.set(name, callback),
    demo: false,
    remote: { status: 'ready' },
    api: { request: path => new Promise((resolve, reject) => requests.push({ path, resolve, reject })) },
    settings: () => settings,
    ranges: { '6h': 21600000, '24h': 86400000 },
    rangeLabels: { '6h': 'Last 6 hours', '24h': 'Last 24 hours' },
    selectedEngine: '',
    engineSelector() {},
    engineQuery: () => ST.selectedEngine ? '&engine=' + ST.selectedEngine : '',
    nodes: () => [{ id: 'VM1' }],
    pages: {},
    results: () => [],
    ipHistory: () => ({ changes: [] }),
  };
  runInNewContext(source, { window: { ST, addEventListener: (name, callback) => events.set(name, callback) }, location });

  function render() {
    // This harness renders the production cards. The unrelated charts and lists need a browser.
    const rendered = Symbol('dashboard cards rendered');
    let tiles;
    try {
      ST.pages.dashboard({ appendChild(node) {
        if (node?.attrs?.class !== 'grid cols-5 mb') return;
        tiles = node;
        throw rendered;
      } });
    } catch (error) {
      if (error !== rendered) throw error;
    }
    return tiles.children.find(tile => tile.children[0].textContent.includes('Tests succeeded'));
  }

  return {
    render,
    requests,
    changeRange(range) { settings.range = range; events.get('settings')(); },
    selectEngine(engine) { ST.selectedEngine = engine; },
    leaveDashboard() { location.hash = '#/stats'; events.get('hashchange')(); },
  };
}

function assertCard(card, value, hint) {
  assert.equal(card.querySelector('.stat-value').textContent, value);
  assert.equal(card.querySelector('.stat-hint').textContent, hint);
}

async function apply(request, current) {
  request.resolve({ data: { current, previous: {} } });
  await Promise.resolve();
}

test('AC1 a mixed comparison updates the success percentage and rate-limit hint on the same card', async () => {
  const app = dashboard();
  const card = app.render();
  assertCard(card, '—%', allLimitedHint);
  await apply(app.requests[0], mixed);
  assertCard(card, '100.0%', mixedHint);
});

test('AC2 an all-rate-limited comparison updates both parts of a previously mixed card', async () => {
  const app = dashboard(mixed);
  const card = app.render();
  assertCard(card, '100.0%', mixedHint);
  await apply(app.requests[0], allLimited);
  assertCard(card, '—%', allLimitedHint);
});

test('AC3 a late range response cannot change the newly rendered card', async () => {
  const app = dashboard();
  app.render();
  app.changeRange('24h');
  const current = app.render();
  assert.deepEqual(app.requests.map(request => request.path), ['/api/dashboard?range=6h', '/api/dashboard?range=24h']);
  await apply(app.requests[1], mixed);
  await apply(app.requests[0], allLimited);
  assertCard(current, '100.0%', mixedHint);
});

test('AC3 a late engine response cannot change the current engine card', async () => {
  const app = dashboard();
  app.render();
  app.selectEngine('librespeed');
  const current = app.render();
  assert.equal(app.requests[1].path, '/api/dashboard?range=6h&engine=librespeed');
  await apply(app.requests[1], mixed);
  await apply(app.requests[0], allLimited);
  assertCard(current, '100.0%', mixedHint);
});

test('AC3 a reply after navigation leaves the detached Dashboard card alone', async () => {
  const app = dashboard();
  const detached = app.render();
  app.leaveDashboard();
  await apply(app.requests[0], mixed);
  assertCard(detached, '—%', allLimitedHint);
});

test('AC3 an active comparison error retains both fallback details and shows comparison unavailable', async () => {
  const app = dashboard(mixed);
  const card = app.render();
  app.requests[0].reject(new Error('fixture comparison error'));
  await Promise.resolve();
  assertCard(card, '100.0%', mixedHint);
  assert.match(card.textContent, /Comparison unavailable/);
});

test('AC3 an obsolete comparison error cannot replace the active comparison state', async () => {
  const app = dashboard();
  app.render();
  app.changeRange('24h');
  const current = app.render();
  await apply(app.requests[1], mixed);
  app.requests[0].reject(new Error('obsolete comparison error'));
  await Promise.resolve();
  assertCard(current, '100.0%', mixedHint);
  assert.doesNotMatch(current.textContent, /Comparison unavailable/);
});
