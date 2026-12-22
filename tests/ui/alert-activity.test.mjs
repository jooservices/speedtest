import { test, before, after, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import { startServer } from '../ui-fixtures/server.mjs';

// JOOST-225: Activity pages the whole alert history after a cursor, bounded by the center clock; only alert reads, acknowledgements and the session are routed.
const tied = new Date(Date.now() - 3600e3).toISOString(), resolved = new Date(Date.now() - 1800e3).toISOString();
const events = Array.from({ length: 120 }, (_, i) => ({ id: `tied-${String(i).padStart(3, '0')}`, ruleId: 'rule-fixture', nodeId: 'node-contract', ispId: null,
  severity: 'warn', ts: tied, resolvedAt: i % 2 ? resolved : null, title: `Tied alert ${String(i).padStart(3, '0')}`, detail: 'Fixture alert', acked: false }));
events.push({ ...events[0], id: 'older-ongoing', ts: new Date(Date.now() - 30 * 864e5).toISOString(), title: 'Older ongoing alert', acked: true });
const openIds = events.filter(e => !e.acked).map(e => e.id);
// The center orders newest first with ties by ID, and its clock runs five minutes ahead of the browser.
const newestFirst = (a, b) => Date.parse(b.ts) - Date.parse(a.ts) || (a.id < b.id ? 1 : a.id > b.id ? -1 : 0);
const serverNow = () => new Date(Date.now() + 5 * 60e3).toISOString();
const envelope = (data, meta = {}, code = 200) => ({ success: true, code, data, meta, errors: null });
const json = (route, status, body) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });

let server, browser, context, page, pinned;
before(async () => { server = await startServer(); browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
  : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) }); });
after(async () => { await browser?.close(); await server?.close(); });
beforeEach(async () => { context = await browser.newContext({ serviceWorkers: 'block' }); page = await context.newPage(); });
afterEach(() => context.close());

async function open(role, source = events) {
  const origin = server.origin, sent = [];
  pinned = [];
  await context.route('**/*', route => new URL(route.request().url()).origin === origin ? route.fallback() : route.abort());
  await page.route(url => url.origin === origin && url.pathname === '/api/auth/me', route => json(route, 200, envelope({ user: { id: role, email: 'user@fixture.test', role },
    csrfToken: 'fixture-csrf', expiresAt: new Date(Date.now() + 600000).toISOString() })));
  await page.route(url => url.origin === origin && url.pathname === '/api/alerts/events', route => {
    if (route.request().method() !== 'GET') return route.fallback();
    const query = new URL(route.request().url()).searchParams, flag = key => query.has(key) ? query.get(key) === 'true' : null;
    const rows = source.filter(e => (!query.has('asOf') || Date.parse(e.ts) <= Date.parse(query.get('asOf'))) && (flag('ongoing') ?? !e.resolvedAt) === !e.resolvedAt && (flag('unacked') ?? !e.acked) === !e.acked).sort(newestFirst);
    const current = Number(query.get('page')), size = Number(query.get('size'));
    // Like the center: a cursor continues after the last alert shown and counts the earlier pages as full.
    const cursor = query.has('cursorTs') ? { ts: Date.parse(query.get('cursorTs')), id: query.get('cursorId') } : null;
    const rest = cursor ? rows.filter(e => Date.parse(e.ts) < cursor.ts || (Date.parse(e.ts) === cursor.ts && e.id < cursor.id)) : rows.slice((current - 1) * size);
    const total = cursor ? (current - 1) * size + rest.length : rows.length;
    return json(route, 200, envelope(rest.slice(0, size),
      { pagination: { current_page: current, per_page: size, total, last_page: Math.max(1, Math.ceil(total / size)) } }));
  });
  await page.route(url => url.origin === origin && url.pathname === '/api/alerts/acknowledgements', route => {
    const body = route.request().postDataJSON() ?? {};
    sent.push(body);
    // Like the center: an unset asOf is pinned to the center clock and returned with the preview.
    const asOf = body.asOf ?? serverNow();
    const ids = source.filter(e => !e.acked && Date.parse(e.ts) <= Date.parse(asOf)).map(e => e.id);
    if (body.preview) {
      pinned.push(asOf);
      return json(route, 200, envelope({ total: ids.length, ids, truncated: false, asOf }));
    }
    return json(route, 409, { type: 'about:blank', title: 'Conflict', status: 409, detail: 'Changed elsewhere' });
  });
  await page.goto(`${server.origin}/#/alerts`);
  return sent;
}

const status = text => page.getByRole('navigation', { name: 'Alert pages' }).getByText(text, { exact: true }).waitFor();
const titles = () => page.locator('.list-row .grow b').allTextContents();
const choose = (option, value) => page.locator(`select:has(option:text-is("${option}"))`).selectOption(value);
async function pageThrough(pages, total) {
  const seen = [];
  for (let n = 1; n <= pages; n++) {
    await status(`Page ${n} of ${pages} · ${total} alerts`);
    seen.push(...await titles());
    if (n < pages) await page.getByRole('button', { name: 'Next page' }).click();
  }
  assert.equal(seen.length, total);
  assert.equal(new Set(seen).size, total, 'no alert repeats across pages');
  assert.ok(seen.includes('Older ongoing alert'), 'history beyond the dashboard range is listed');
  return seen;
}

test('JOOST-225 viewer pages tied history without duplicates and filters ongoing', async () => {
  const sent = await open('viewer');
  await choose('Acknowledged or not', '');
  await pageThrough(5, 121);
  await choose('Ongoing or ended', 'true');
  await pageThrough(3, 61);
  assert.equal(await page.locator('.list-row', { hasText: 'Resolved' }).count(), 0);
  assert.equal(await page.getByRole('button', { name: /Acknowledge|Reopen/ }).count(), 0, 'a viewer gets no acknowledgement actions');
  assert.deepEqual(sent, []);
});

test('JOOST-225 cancelled and refused bulk acknowledgement leave history unchanged', async () => {
  const sent = await open('owner');
  await status('Page 1 of 5 · 120 alerts');
  const shown = await titles();
  const dialog = page.getByRole('dialog', { name: 'Acknowledge matching alerts?' });
  await page.getByRole('button', { name: 'Acknowledge all' }).click();
  await dialog.getByText('120 unacknowledged alerts match these filters and will be acknowledged.').waitFor();
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await dialog.waitFor({ state: 'hidden' });
  assert.deepEqual(sent.map(body => body.preview), [true], 'cancel sends no acknowledgement');
  await page.getByRole('button', { name: 'Acknowledge all' }).click();
  await dialog.getByRole('button', { name: 'Acknowledge 120' }).click();
  await page.getByText('This conflicts with the current state. Reload the page and try again.').waitFor();
  assert.deepEqual(sent.at(-1).ids, openIds);
  assert.equal(sent.at(-2).asOf, undefined, 'the preview leaves the instant to the center clock');
  assert.equal(sent.at(-1).asOf, pinned.at(-1), 'the confirmation repeats the instant the center pinned for the preview');
  await status('Page 1 of 5 · 120 alerts');
  assert.deepEqual(await titles(), shown);
});

test('JOOST-225 a normal refresh after an empty Activity shows a later alert and enables acknowledgement', async () => {
  const later = [];
  const sent = await open('owner', later);
  await page.getByText('All clear', { exact: true }).waitFor();
  const all = page.getByRole('button', { name: 'Acknowledge all' });
  assert.equal(await all.isDisabled(), true, 'nothing to acknowledge while Activity is empty');
  // The center stamps the alert with its own clock, five minutes ahead of the browser.
  const ts = serverNow();
  later.push({ ...events[0], id: 'later-ongoing', ts, resolvedAt: null, title: 'Later alert', acked: false });
  await page.evaluate(() => window.ST.refresh());
  await page.getByRole('navigation', { name: 'Alert pages' }).getByText(/^Page 1 of 1 · 1 alerts?$/).waitFor();
  assert.deepEqual(await titles(), ['Later alert']);
  assert.equal(await all.isEnabled(), true, 'the open count includes the later alert');
  const dialog = page.getByRole('dialog', { name: 'Acknowledge matching alerts?' });
  await all.click();
  await dialog.getByRole('button', { name: 'Acknowledge 1' }).waitFor();
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await dialog.waitFor({ state: 'hidden' });
  assert.deepEqual(sent.map(body => body.preview), [true], 'cancel sends no acknowledgement');
  assert.equal(sent[0].asOf, undefined, 'the preview is bounded by the center clock, not the browser clock');
});

test('JOOST-225 an alert acknowledged elsewhere mid-paging hides no later alert', async () => {
  const source = events.map(e => ({ ...e }));
  await open('owner', source);
  await status('Page 1 of 5 · 120 alerts');
  const seen = await titles();
  // Another session acknowledges the third alert of the page being read.
  source.find(e => e.title === seen[2]).acked = true;
  for (let n = 2; n <= 5; n++) {
    await page.getByRole('button', { name: 'Next page' }).click();
    await status(`Page ${n} of 5 · 120 alerts`);
    seen.push(...await titles());
  }
  const expected = events.filter(e => !e.acked).map(e => e.title);
  assert.equal(seen.length, expected.length, 'every page is full');
  assert.deepEqual([...new Set(seen)].sort(), expected.sort(), 'every open alert is listed exactly once');
});
