import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';
import { runtime } from './runtime.mjs';

const load = name => readFileSync(new URL(`../../ui/assets/js/${name}`, import.meta.url), 'utf8');
const CREDIT = 'IP Geolocation by DB-IP';

class FakeNode {
  constructor(tag) { this.tag = tag; this.children = []; this.attrs = {}; this.style = {}; this.listeners = {}; }
  setAttribute(name, value) { this.attrs[name] = String(value); }
  appendChild(child) { this.children.push(child); return child; }
  addEventListener(event, callback) { this.listeners[event] = callback; }
  querySelectorAll() { return []; }
  get classList() { return { toggle() {}, add() {}, remove() {}, contains: () => false }; }
  get firstChild() { return this.children[0]; }
  removeChild(child) { this.children.splice(this.children.indexOf(child), 1); }
  get textContent() { return this.children.map(child => child.textContent ?? '').join(''); }
  find(predicate, found = []) {
    if (predicate(this)) found.push(this);
    this.children.forEach(child => child instanceof FakeNode && child.find(predicate, found));
    return found;
  }
}
class FakeText { constructor(text) { this.textContent = text; } }

function browser({ demo = false, lang = 'en', request } = {}) {
  const { ST, context } = runtime('http://localhost', { demo, fetch() { throw new Error('Unexpected network request'); } });
  Object.assign(context, { Node: FakeNode, navigator: {}, addEventListener() {}, removeEventListener() {} });
  context.document = { body: new FakeNode('body'), createElement: tag => new FakeNode(tag), createTextNode: text => new FakeText(text),
    createElementNS: (ns, tag) => new FakeNode(tag), addEventListener() {}, removeEventListener() {} };
  Object.defineProperty(FakeNode.prototype, 'className', { configurable: true, get() { return this.attrs.class; }, set(v) { this.attrs.class = v; } });
  Object.defineProperty(FakeNode.prototype, 'dataset', { configurable: true, get() { return {}; } });
  Object.defineProperty(FakeNode.prototype, 'isConnected', { configurable: true, get() { return true; } });
  ST.i18n.setLanguage(lang);
  vm.runInContext(load('ui.js'), context);
  if (request) ST.api.request = request;
  return { ST, context };
}
const links = node => node.find(n => n.tag === 'a');
const geo = (fieldSources, extra = {}) => ({ ip: '203.0.113.9', city: 'Hanoi', country: 'VN', countryCode: 'VN', region: 'HN', lat: 21, lon: 105,
  isp: 'Example Net', asnOrg: 'Example Net', asn: 64500, fieldSources, ...extra });

test('AC1 DB-IP credit is a fixed, safe, keyboard-reachable external link for a displayed DB-IP field', () => {
  const { ST } = browser();
  const link = ST.ui.dbipCredit(geo({ city: 'db-ip' }), ['city']);
  assert.equal(link.tag, 'a');
  assert.equal(link.attrs.href, 'https://db-ip.com/');
  assert.equal(link.attrs.target, '_blank');
  assert.equal(link.attrs.rel, 'noopener noreferrer');
  assert.equal(link.textContent, CREDIT);
  assert.match(link.attrs['aria-label'], /^IP Geolocation by DB-IP \(opens in a new tab\)$/);
  assert.equal(link.attrs.tabindex, undefined, 'a native anchor is focusable without a tabindex hack');
});

test('AC2 the credit is conditional per displayed field, using the real view.go source keys', () => {
  const { ST } = browser();
  const cases = [['city', 'city'], ['region', 'region'], ['country', 'country'], ['countryCode', 'country'], ['lat', 'coordinates'], ['lon', 'coordinates'],
    ['timezone', 'time_zone'], ['radiusKm', 'accuracy_radius'], ['asn', 'asn'], ['isp', 'organisation'], ['asnOrg', 'organisation']];
  for (const [field, key] of cases) {
    const g = geo({ [key]: 'db-ip' }, { timezone: 'Asia/Ho_Chi_Minh', radiusKm: 5 });
    assert.ok(ST.ui.dbipCredit(g, [field]), `${field} is attributed through ${key}`);
    assert.equal(ST.ui.dbipCredit(g, cases.map(c => c[0]).filter(x => x !== field && cases.find(c => c[0] === x)[1] !== key)), null, `${key} does not credit unrelated fields`);
  }
});

test('AC2 no credit for stock sources, missing or older fieldSources, undisplayed fields or empty values', () => {
  const { ST } = browser();
  assert.equal(ST.ui.dbipCredit(geo({ city: 'geolite2', country: 'ip-api' }), ['city', 'country']), null);
  assert.equal(ST.ui.dbipCredit(geo(undefined), ['city']), null);
  assert.equal(ST.ui.dbipCredit(geo(null), ['city']), null);
  assert.equal(ST.ui.dbipCredit(geo(['db-ip']), ['city']), null);
  assert.equal(ST.ui.dbipCredit(null, ['city']), null);
  assert.equal(ST.ui.dbipCredit(geo({ asn: 'db-ip' }), ['city']), null, 'city is shown but only ASN is DB-IP');
  assert.equal(ST.ui.dbipCredit(geo({ city: 'db-ip' }, { city: '' }), ['city']), null, 'an empty city is not displayed');
  assert.equal(ST.ui.dbipCredit(geo({ city: 'DB-IP ' }), ['city']), null, 'only the exact source value counts');
  assert.equal(ST.ui.dbipCredit(geo({ city: 'db-ip' }), undefined), null);
  assert.equal(ST.ui.dbipCredit(geo({ city: 'db-ip' }), ['server', 'constructor', '__proto__']), null);
});

test('AC2 hostile data cannot supply the URL, label or inherited source keys', () => {
  const { ST, context } = browser();
  const hostile = geo({ city: 'db-ip' }, { url: 'https://evil.example/', href: 'javascript:alert(1)', source: 'https://evil.example/' });
  const link = ST.ui.dbipCredit(hostile, ['city']);
  assert.equal(link.attrs.href, 'https://db-ip.com/');
  assert.doesNotMatch(JSON.stringify(link.attrs), /evil|javascript/);
  const inherited = vm.runInContext('Object.create({ city: "db-ip" })', context);
  const g = Object.assign(inherited, { city: 'Hanoi', fieldSources: Object.create({ city: 'db-ip' }) });
  assert.equal(ST.ui.dbipCredit(g, ['city']), null, 'inherited fieldSources entries are ignored');
});

test('AC3 Vietnamese keeps the DB-IP credit text and localizes the accessible hint', () => {
  const { ST } = browser({ lang: 'vi' });
  const link = ST.ui.dbipCredit(geo({ city: 'db-ip' }), ['city']);
  assert.equal(link.textContent, CREDIT);
  assert.equal(ST.i18n.lang(), 'vi');
  assert.match(link.attrs['aria-label'], /mở trong tab mới/);
});

test('AC3 creating the credit performs no request', () => {
  const { ST } = browser({ request() { throw new Error('request before click'); } });
  assert.ok(ST.ui.dbipCredit(geo({ city: 'db-ip' }), ['city']));
});

// ---- Views: result detail (shared by the dashboard and history) and the Dashboard node card ----
function resultDrawer(g) {
  const { ST, context } = browser();
  let body;
  const U = ST.ui;
  U.drawer = o => { body = o.body; };
  U.statusChip = () => new FakeNode('span');
  U.code = () => new FakeNode('pre');
  const node = { id: 'n1', name: 'Node', label: 'A', expectedDown: 100, expectedUp: 50 };
  Object.assign(ST, { node: () => node, nodeTitle: () => 'Node', nodeColor: () => '#000', geo: () => g, server: () => ({ id: 1, name: 'Speed server', city: 'Singapore' }),
    fmt: { speedParts: () => ({ v: '1', u: 'M' }), num: String, ms: String, date: String, bytes: String, bytesTotal: () => 0, speed: String },
    stats: {}, on() {}, can: { write: () => false } });
  context.window.addEventListener = () => {};
  vm.runInContext(load('pages/dashboard.js'), context);
  ST.openResult({ id: 'r1', nodeId: 'n1', ts: 0, ip: '203.0.113.9', status: 'ok', down: 1, up: 1, ping: 1, jitter: 1, loss: 0, threads: 1, duration: 1, serverId: 1 });
  return body;
}

test('AC2 result detail shows one DB-IP credit inside Location and not beside the test server', () => {
  const body = resultDrawer(geo({ city: 'db-ip', asn: 'db-ip' }));
  assert.equal(links(body).length, 1);
  const dds = body.find(n => n.tag === 'dd');
  const location = dds.find(dd => links(dd).length);
  assert.match(location.textContent, /Hanoi, VN/);
  assert.doesNotMatch(dds.find(dd => /Singapore/.test(dd.textContent)).textContent, /DB-IP/);
});

test('AC2 result detail has no link for stock-only data or an unknown location', () => {
  assert.equal(links(resultDrawer(geo({ city: 'geolite2', asn: 'geolite2' }))).length, 0);
  assert.equal(links(resultDrawer(null)).length, 0);
});

// ---- Settings: active offline editions ----
function settings(response, { lang = 'en' } = {}) {
  const { ST, context } = browser({ lang, request: async path => { assert.equal(path, '/api/ip/providers?include=offlineDatabases'); return response(); } });
  const U = ST.ui;
  let select;
  const realTabs = U.tabs;
  U.tabs = (items, active, onChange) => { select = onChange; return realTabs.call(U, items, active, onChange); };
  U.pageHead = () => new FakeNode('div');
  Object.assign(ST, { settings: () => ({ language: 'en', geoProvider: 'geolite2', geoFallback: 'none' }), refresh() {}, can: { write: () => true },
    setSettings: async () => {}, fmt: { num: String }, timezone: () => 'UTC', session: ST.session });
  vm.runInContext(load('pages/settings.js'), context);
  const root = new FakeNode('main');
  ST.pages.settings(root);
  select('geo');
  const again = new FakeNode('main');
  ST.pages.settings(again);
  return new Promise(resolve => setTimeout(() => resolve(again), 0));
}

test('AC2 settings keeps providers and lists active offline editions with a DB-IP credit', async () => {
  const page = await settings(() => ({ data: [{ name: 'ip-api', enabled: true, requestsToday: 2, dailyBudget: 10 }],
    meta: { offlineDatabases: { city: 'DBIP-City-Lite', asn: 'DBIP-ASN-Lite' } } }));
  const text = page.textContent;
  assert.match(text, /ip-api\.com/);
  assert.match(text, /City databaseDBIP-City-Lite/);
  assert.match(text, /ASN databaseDBIP-ASN-Lite/);
  assert.equal(links(page).length, 1);
});

test('AC2 settings credits DB-IP when only one edition is DB-IP, and not for MaxMind editions', async () => {
  const mixed = await settings(() => ({ data: [], meta: { offlineDatabases: { city: 'GeoIP2-City', asn: 'DBIP-ASN-Lite' } } }));
  assert.equal(links(mixed).length, 1);
  const stock = await settings(() => ({ data: [], meta: { offlineDatabases: { city: 'GeoIP2-City', asn: 'GeoLite2-ASN' } } }));
  assert.match(stock.textContent, /GeoIP2-City/);
  assert.equal(links(stock).length, 0);
});

test('AC2 settings tolerates a missing, older or malformed offlineDatabases value and renders names as text', async () => {
  for (const meta of [undefined, {}, { offlineDatabases: null }, { offlineDatabases: [] }, { offlineDatabases: 'DBIP' }, { offlineDatabases: { city: 5, asn: {} } }]) {
    const page = await settings(() => ({ data: [{ name: 'geojs', enabled: false, requestsToday: 0, dailyBudget: 0 }], meta }));
    assert.match(page.textContent, /GeoJS/);
    assert.doesNotMatch(page.textContent, /Active offline databases/);
    assert.equal(links(page).length, 0);
  }
  const page = await settings(() => ({ data: [], meta: { offlineDatabases: { city: '<img src=x onerror=alert(1)>\u0007' + 'x'.repeat(200), asn: '' } } }));
  assert.equal(page.find(n => n.tag === 'img').length, 0);
  assert.match(page.textContent, /<img src=x onerror=alert\(1\)>x+/);
  assert.ok(!page.textContent.includes('\u0007'));
  assert.doesNotMatch(page.textContent, /x{60}/, 'edition names are truncated');
  assert.equal(links(page).length, 0);
});

test('AC2 Vietnamese settings labels the offline editions', async () => {
  const page = await settings(() => ({ data: [], meta: { offlineDatabases: { city: 'DBIP-City-Lite' } } }), { lang: 'vi' });
  assert.match(page.textContent, /Cơ sở dữ liệu thành phố/);
  assert.equal(links(page).length, 1);
  assert.match(links(page)[0].attrs['aria-label'], /mở trong tab mới/);
});

// ---- Network (IP & location) view ----
const LOOKUP_IP = '198.51.100.7';
// lookupGeo: what the lookup box finds for LOOKUP_IP (the page itself keeps showing g). Typing and clicking "Look up" is simulated.
function network(g, { lang = 'en', lookupGeo } = {}) {
  const { ST, context } = browser({ lang });
  const U = ST.ui;
  let drawer;
  U.drawer = o => { drawer = o.body; };
  U.pageHead = () => new FakeNode('div');
  U.card = (title, sub, body) => { const c = new FakeNode('section'); c.appendChild(body); return c; };
  const node = { id: 'n1', name: 'Node', label: 'A' };
  const ips = [{ ip: '203.0.113.9', first: 0, last: 1, tests: 1, avgDown: 1, avgUp: 1, geo: g }];
  Object.assign(ST, { demo: true, nodes: () => [node], node: () => node, nodeTitle: () => 'Node', nodeColor: () => '#000', latest: () => ({ ip: '203.0.113.9' }),
    geo: ip => (ip === LOOKUP_IP ? lookupGeo : g), ipHistory: () => ({ ips, changes: [] }), charts: { map() {} }, stats: {}, refresh() {},
    fmt: { num: String, date: String, dur: String, speed: String, rel: String } });
  vm.runInContext(load('pages/network.js'), context);
  const root = new FakeNode('main');
  ST.pages.network(root);
  const row = root.find(n => n.listeners.click && n.tag === 'tr')[0];
  if (row) row.listeners.click();
  if (lookupGeo !== undefined) {
    const input = root.find(n => n.tag === 'input')[0];
    input.value = LOOKUP_IP;
    input.listeners.input();
    root.find(n => n.tag === 'button' && n.textContent === 'Look up')[0].listeners.click();
  }
  return { root, drawer };
}
const plain = geo({});
const hanoi = (fieldSources, extra) => geo(fieldSources, { ip: LOOKUP_IP, ...extra });

test('AC2 network view credits DB-IP once for a displayed DB-IP field and again in the address details', () => {
  const { root, drawer } = network(geo({ city: 'db-ip' }));
  assert.equal(links(root).length, 1);
  assert.equal(links(root)[0].attrs.href, 'https://db-ip.com/');
  assert.equal(links(drawer).length, 1);
});

test('AC2 network view shows no credit for stock sources, missing fieldSources or an unknown location', () => {
  for (const g of [geo({ city: 'geolite2', asn: 'ip-api' }), geo(undefined), geo({ asn: 'db-ip' }, { asn: '', isp: '' }), null]) {
    const { root, drawer } = network(g);
    assert.equal(links(root).length, 0);
    if (drawer) assert.equal(links(drawer).length, 0);
  }
});

// ---- Network: the credit follows what each surface actually renders ----
test('AC2 lookup credits DB-IP only for fields its card displays', () => {
  const credited = (sources, extra) => links(network(plain, { lookupGeo: hanoi(sources, extra) }).root).length;
  assert.equal(credited({ city: 'db-ip' }), 1, 'city is in the location line');
  assert.equal(credited({ country: 'db-ip' }), 1, 'country is in the location line');
  assert.equal(credited({ coordinates: 'db-ip' }), 1, 'coordinates are shown');
  assert.equal(credited({ asn: 'db-ip' }), 1, 'ASN is shown in the provider row');
  assert.equal(credited({ organisation: 'db-ip' }), 1, 'ISP is shown in the provider row');
  assert.equal(credited({ accuracy_radius: 'db-ip' }, { radiusKm: 5 }), 1, 'accuracy is shown');
  // Concealed in the lookup card: region, time zone, country code without a country, organisation name, unusable values.
  assert.equal(credited({ region: 'db-ip' }), 0, 'region is not displayed');
  assert.equal(credited({ time_zone: 'db-ip' }, { timezone: 'Asia/Ho_Chi_Minh' }), 0, 'time zone is not displayed');
  assert.equal(credited({ organisation: 'db-ip' }, { isp: '' }), 0, 'only the ASN organisation name is DB-IP and it is not displayed');
  assert.equal(credited({ accuracy_radius: 'db-ip' }, { radiusKm: 'n/a' }), 0, 'an unusable radius is not displayed');
  assert.equal(credited({ coordinates: 'db-ip' }, { lat: 21, lon: '' }), 0, 'coordinates need both values');
  assert.equal(credited({ country: 'db-ip' }, { country: '', city: '' }), 0, 'a country code alone is not displayed');
  assert.equal(credited({ city: 'geolite2', region: 'db-ip', time_zone: 'db-ip' }, { timezone: 'Asia/Ho_Chi_Minh' }), 0);
});

test('AC2 page and map credit only displayed fields while the drawer lists everything it renders', () => {
  const seen = (sources, extra) => { const { root, drawer } = network(geo(sources, extra)); return [links(root).length, links(drawer).length]; };
  assert.deepEqual(seen({ city: 'db-ip' }), [1, 1]);
  assert.deepEqual(seen({ coordinates: 'db-ip' }), [1, 1], 'the map is placed by coordinates');
  assert.deepEqual(seen({ asn: 'db-ip' }), [1, 1], 'the table shows the ASN');
  assert.deepEqual(seen({ region: 'db-ip' }), [0, 1], 'region is only in the drawer');
  assert.deepEqual(seen({ time_zone: 'db-ip' }, { timezone: 'Asia/Ho_Chi_Minh' }), [0, 1], 'time zone is only in the drawer');
  assert.deepEqual(seen({ accuracy_radius: 'db-ip' }, { radiusKm: 5 }), [0, 1], 'accuracy is only in the drawer');
  assert.deepEqual(seen({ organisation: 'db-ip' }, { isp: '' }), [0, 1], 'the ASN organisation name is only in the drawer');
  assert.deepEqual(seen({ coordinates: 'db-ip' }, { lat: '', lon: '' }), [0, 0], 'no coordinates are shown anywhere');
  assert.deepEqual(seen({ country: 'db-ip' }, { country: '', city: '' }), [0, 0], 'a country code alone is not displayed');
  assert.deepEqual(seen({ organisation: 'db-ip' }, { isp: '', asn: '' }), [0, 0], 'no ASN, so no organisation name in the drawer');
});

test('AC2 Vietnamese network view renders the localized accessible hint on the credit', () => {
  const { root } = network(geo({ city: 'db-ip' }), { lang: 'vi' });
  assert.equal(links(root)[0].textContent, CREDIT);
  assert.match(links(root)[0].attrs['aria-label'], /mở trong tab mới/);
});
