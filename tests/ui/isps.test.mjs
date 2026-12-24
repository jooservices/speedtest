import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = readFileSync(new URL('../../ui/assets/js/pages/isps.js', import.meta.url), 'utf8');

function pendingISPPage() {
  let resolve, reject, signal;
  const pending = new Promise((yes, no) => { resolve = yes; reject = no; });
  const root = { children: [], appendChild(child) { this.children.push(child); } };
  const ui = {
    h: (tag, attrs, ...children) => ({ tag, attrs, children }),
    pageHead: title => title,
    empty: title => title,
    btn: title => title,
    clear: target => { target.children = []; },
  };
  const ST = {
    demo: false, pages: {}, ui, fmt: {}, settings: () => ({ range: '6h' }), engineQuery: () => '', i18n: { t: key => key },
    api: { request(_path, options) { signal = options?.signal; return pending; } },
  };
  vm.runInNewContext(source, { window: { ST }, AbortController });
  const cleanup = ST.pages.isps(root);
  return { root, cleanup, resolve, reject, signal: () => signal };
}

// Element-like node: isps.js appends to hosts created by h() and sets link hrefs.
function element(tag, attrs, children) {
  return {
    tag, attrs, children, isConnected: true, style: {},
    appendChild(child) { this.children.push(child); return child; },
    setAttribute(name, value) { this.attrs = { ...this.attrs, [name]: String(value) }; },
    getAttribute(name) { return this.attrs && Object.prototype.hasOwnProperty.call(this.attrs, name) ? this.attrs[name] : null; },
    hasAttribute(name) { return !!this.attrs && Object.prototype.hasOwnProperty.call(this.attrs, name); },
    removeAttribute(name) {
      if (!this.attrs || !Object.prototype.hasOwnProperty.call(this.attrs, name)) return;
      const { [name]: _removed, ...rest } = this.attrs;
      this.attrs = rest;
    },
  };
}

// The page reads ST.can.write() while building the report card; owners are the representative role for these tests.
function creditPage(responses, engineQuery = '&engine=e1', role = 'owner') {
  const paths = [];
  const renderErrors = [];
  const root = element('main', null, []);
  const ui = {
    h: (tag, attrs, ...children) => element(tag, attrs, children),
    pageHead: title => title,
    // Error states built by the page's catch handlers must not be swallowed silently.
    empty: (title, message) => {
      if (/^Could not/.test(title)) renderErrors.push(`${title}: ${message}`);
      return title;
    },
    btn: title => title,
    clear: target => { target.children = []; },
    table: () => ({ tag: 'table' }),
    select: () => ({ tag: 'select' }),
    field: () => ({ tag: 'field' }),
    dbipLink: () => ({ tag: 'a', attrs: { class: 'dbip-credit' }, children: ['IP Geolocation by DB-IP'] }),
  };
  const ST = {
    demo: false, pages: {}, ui, fmt: {}, settings: () => ({ range: '6h' }), engineQuery: () => engineQuery,
    engineSelector: () => 'engine', i18n: { t: key => key, lang: () => 'en' }, ranges: { '6h': 1 },
    can: { write: () => role === 'owner' },
    api: {
      request(path) {
        paths.push(path);
        if (path.startsWith('/api/isps?')) return Promise.resolve(responses.shift());
        return Promise.resolve({ data: { rows: [] } });
      },
    },
  };
  vm.runInNewContext(source, { window: { ST }, AbortController, Date });
  const load = async () => {
    ST.pages.isps(root);
    await new Promise(resolve => setImmediate(resolve));
    assert.deepEqual(renderErrors, [], 'ISP page render must not fall into an error state');
  };
  return { root, paths, load };
}

function creditLinks(node) {
  if (!node || typeof node !== 'object') return 0;
  const own = node.tag === 'a' && node.attrs?.class === 'dbip-credit' ? 1 : 0;
  return own + (node.children || []).reduce((sum, child) => sum + creditLinks(child), 0);
}

const ispRow = extra => ({ id: 'i1', asn: 1, name: 'A', organisation: 'A', nodeCount: 1, ...extra });

test('ISP list request adds include=attribution after existing filters', async () => {
  const page = creditPage([{ data: [] }]);
  await page.load();
  assert.equal(page.paths[0], '/api/isps?range=6h&engine=e1&include=attribution');
});

test('one DB-IP credit is shown when any ISP row is credited', async () => {
  const page = creditPage([{ data: [ispRow({ dbipCredit: true }), ispRow({ id: 'i2', dbipCredit: true }), ispRow({ id: 'i3' })] }]);
  await page.load();
  assert.equal(creditLinks(page.root), 1);
});

test('no DB-IP credit without a credited row', async () => {
  const page = creditPage([{ data: [ispRow(), ispRow({ id: 'i2', dbipCredit: false }), ispRow({ id: 'i3', dbipCredit: 'true' })] }]);
  await page.load();
  assert.equal(creditLinks(page.root), 0);
});

test('stale DB-IP credit is removed when a later list has no credited row', async () => {
  const page = creditPage([{ data: [ispRow({ dbipCredit: true })] }, { data: [ispRow()] }]);
  await page.load();
  assert.equal(creditLinks(page.root), 1);
  await page.load();
  assert.equal(creditLinks(page.root), 0);
});

for (const outcome of ['success', 'failure']) {
  test(`late ISP list ${outcome} cannot replace another page`, async () => {
    const page = pendingISPPage();
    page.root.children = ['Nodes page'];
    page.cleanup?.();
    if (outcome === 'success') page.resolve({ data: [] });
    else page.reject(new Error('late ISP error'));
    await Promise.resolve();
    await Promise.resolve();
    assert.deepEqual(page.root.children, ['Nodes page']);
    assert.equal(page.signal()?.aborted, true);
  });
}
