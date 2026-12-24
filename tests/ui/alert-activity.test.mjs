import { test, before, after, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import { startServer } from '../ui-fixtures/server.mjs';

// JOOST-225: Activity pages the whole alert history after a cursor, unbounded unless asOf is passed; only alert reads, acknowledgements and the session are routed.
const tied = new Date(Date.now() - 3600e3).toISOString(), resolved = new Date(Date.now() - 1800e3).toISOString();
const events = Array.from({ length: 120 }, (_, i) => ({ id: `tied-${String(i).padStart(3, '0')}`, ruleId: 'rule-fixture', nodeId: 'node-contract', ispId: null,
  severity: 'warn', ts: tied, resolvedAt: i % 2 ? resolved : null, title: `Tied alert ${String(i).padStart(3, '0')}`, detail: 'Fixture alert', acked: false }));
events.push({ ...events[0], id: 'older-ongoing', ts: new Date(Date.now() - 30 * 864e5).toISOString(), title: 'Older ongoing alert', acked: true });
// The center orders newest first with ties by ID, and its clock runs five minutes ahead of the browser.
const newestFirst = (a, b) => Date.parse(b.ts) - Date.parse(a.ts) || (a.id < b.id ? 1 : a.id > b.id ? -1 : 0);
const openIds = events.filter(e => !e.acked).sort(newestFirst).map(e => e.id);
const serverNow = () => new Date(Date.now() + 5 * 60e3).toISOString();
const envelope = (data, meta = {}, code = 200) => ({ success: true, code, data, meta, errors: null });
const json = (route, status, body) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });

let server, browser, context, page, pinned, calls = [], replies = [];
const PREVIEW = '/api/alerts/acknowledgements/preview', SELECTION = '/api/alerts/acknowledgements/selection';
before(async () => { server = await startServer(); browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
  : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) }); });
after(async () => { await browser?.close(); await server?.close(); });
beforeEach(async () => { calls = []; replies = []; context = await browser.newContext({ serviceWorkers: 'block' }); page = await context.newPage(); });
afterEach(async () => {
  try {
    assert.deepEqual(calls.filter(c => c.path !== PREVIEW && c.path !== SELECTION), [], 'nothing reaches the legacy acknowledgement route');
    for (const c of calls) assert.equal(c.key !== null, c.path === SELECTION, 'only the selection carries an idempotency key');
  } finally { await context.close(); }
});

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
  await page.route(url => url.origin === origin && url.pathname.startsWith('/api/alerts/acknowledgements'), route => {
    const request = route.request(), path = new URL(request.url()).pathname;
    calls.push({ path, key: request.headers()['idempotency-key'] ?? null });
    // The legacy acknowledge-everything route is refused; afterEach asserts it is never called.
    if (path !== PREVIEW && path !== SELECTION) return route.abort();
    const body = request.postDataJSON() ?? {};
    sent.push(body);
    // Like the center: an unset asOf is pinned to the later of the center clock and the newest matching alert and returned with
    // the preview, newest first and capped at 500.
    const asOf = body.asOf ?? new Date(Math.max(Date.parse(serverNow()), ...source.filter(e => !e.acked).map(e => Date.parse(e.ts)))).toISOString();
    const ids = source.filter(e => !e.acked && Date.parse(e.ts) <= Date.parse(asOf)).sort(newestFirst).map(e => e.id);
    if (path === PREVIEW) {
      pinned.push(asOf);
      return json(route, 200, envelope({ total: ids.length, ids: ids.slice(0, 500), truncated: ids.length > 500, asOf }));
    }
    const reply = replies.shift();
    if (reply) return json(route, 202, envelope(reply, {}, 202));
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

// JOOST-219: overdue and back-on-schedule alerts with valid schedule metadata show engine, due date and age; anything else keeps its stored text.
test('JOOST-219 schedule alerts show engine, due date and age in English and Vietnamese', async () => {
  const base = Date.now(), H = 3600e3, iso = ms => new Date(ms).toISOString();
  const due = { first: base - 3.5 * H - 10e3, resolved: base - 6 * H, back: base - 4 * H - 15 * 60e3, ahead: base + 5 * 60e3 };
  const row = (id, ts, extra) => ({ id, ruleId: 'rule-fixture', nodeId: 'node-contract', ispId: null, severity: 'warn', ts: iso(ts), resolvedAt: null,
    title: 'Stored title', detail: 'Stored detail', acked: false, ...extra });
  const schedule = (event, engine, kind, dueAt) => ({ schedule: { event, engine, kind, dueAt } });
  const source = [
    // Due five minutes ahead of the browser clock, like the center: the age is clamped to zero.
    row('sched-ahead', base - 60e3, schedule('test.overdue', 'librespeed', 'late', iso(due.ahead))),
    row('sched-first', base - H, schedule('test.overdue', 'ookla', 'never_measured', iso(due.first))),
    row('sched-back', base - 3 * H, { severity: 'info', ...schedule('test.on_schedule', 'ookla', 'late', iso(due.back)) }),
    row('sched-resolved', base - 4.5 * H, { resolvedAt: iso(due.resolved + 2 * H), ...schedule('test.overdue', 'librespeed', 'never_measured', iso(due.resolved)) }),
    row('sched-bad-due', base - 5 * H, { title: '<img src=x onerror="window.__injected = 1">', detail: 'Kept <b>as text</b>', ...schedule('test.overdue', 'ookla', 'late', '2026-12-01T10:00:00+07:00') }),
    row('other-event', base - 6 * H, { title: 'Download slow', detail: 'Below 50 Mbps', ...schedule('speed.low', 'ookla', 'late', iso(base - 7 * H)) }),
  ];
  const sent = await open('viewer', source);
  const rows = () => page.locator('.list-row').evaluateAll(list => list.map(r => `${r.querySelector('.grow b').textContent} | ${r.querySelector('.text-2').textContent}`));
  // Expected dates and durations come from the page's own formatters in the active language; rendering happens well within the minute.
  const formats = () => page.evaluate(d => {
    const F = window.ST.fmt;
    return { first: F.date(d.first, 'full'), resolved: F.date(d.resolved, 'full'), back: F.date(d.back, 'full'), ahead: F.date(d.ahead, 'full'),
      firstAge: F.dur(3.5 * 3600e3 + 10e3), resolvedAge: F.dur(2 * 3600e3), backAge: F.dur(75 * 60e3), aheadAge: F.dur(0) };
  }, due);

  await page.getByText('Ookla test overdue', { exact: true }).waitFor();
  let f = await formats();
  assert.deepEqual([f.firstAge, f.resolvedAge, f.backAge, f.aheadAge], ['3h 30m', '2h 0m', '1h 15m', '0s']);
  assert.deepEqual(await rows(), [
    `LibreSpeed test overdue | The next LibreSpeed test was due ${f.ahead}. The incident remains open (0s since due).`,
    `Ookla test overdue | The first Ookla test was due ${f.first}. The incident remains open (3h 30m since due).`,
    `Ookla tests back on schedule | The Ookla schedule resumed after 1h 15m overdue. The affected slot was due ${f.back}.`,
    `LibreSpeed test overdue | The LibreSpeed test was due ${f.resolved}.`,
    '<img src=x onerror="window.__injected = 1"> | Kept <b>as text</b>',
    'Download slow | Below 50 Mbps',
  ]);
  assert.equal(await page.locator('.list-row img').count(), 0, 'stored text is never parsed as HTML');
  assert.equal(await page.evaluate(() => window.__injected), undefined);

  await page.evaluate(() => { window.ST.i18n.setLanguage('vi'); window.ST.refresh(); });
  await page.getByText('Kiểm tra Ookla quá hạn', { exact: true }).waitFor();
  f = await formats();
  assert.deepEqual(await rows(), [
    `Kiểm tra LibreSpeed quá hạn | Lần kiểm tra LibreSpeed tiếp theo đến hạn lúc ${f.ahead}. Cảnh báo vẫn mở (đã qua ${f.aheadAge} kể từ lúc đến hạn).`,
    `Kiểm tra Ookla quá hạn | Lần kiểm tra Ookla đầu tiên đến hạn lúc ${f.first}. Cảnh báo vẫn mở (đã qua ${f.firstAge} kể từ lúc đến hạn).`,
    `Kiểm tra Ookla đã đúng lịch trở lại | Lịch kiểm tra Ookla đã tiếp tục sau khi quá hạn ${f.backAge}. Mốc đến hạn của lượt bị ảnh hưởng là ${f.back}.`,
    `Kiểm tra LibreSpeed quá hạn | Lần kiểm tra LibreSpeed đến hạn lúc ${f.resolved}.`,
    '<img src=x onerror="window.__injected = 1"> | Kept <b>as text</b>',
    'Download slow | Below 50 Mbps',
  ]);
  assert.equal(await page.locator('.list-row img').count(), 0);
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
  assert.equal(sent[0].asOf, undefined, 'the preview leaves the instant to the center, never the browser clock');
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

test('JOOST-225 the preview offers the newest 500 tied alerts and the confirmation sends only those', async () => {
  const many = Array.from({ length: 501 }, (_, i) => ({ ...events[0], id: `many-${String(i).padStart(3, '0')}`, title: `Many alert ${i}` }));
  many.push({ ...events.at(-1), acked: false });
  const sent = await open('owner', many);
  await status('Page 1 of 21 · 502 alerts');
  replies.push({ acknowledged: 500, requested: 500 });
  const dialog = page.getByRole('dialog', { name: 'Acknowledge matching alerts?' });
  await page.getByRole('button', { name: 'Acknowledge all' }).click();
  await dialog.getByText('502 unacknowledged alerts match these filters. The first 500 are acknowledged now; repeat to acknowledge the rest.').waitFor();
  await dialog.getByRole('button', { name: 'Acknowledge 500' }).click();
  await page.getByText('500 alerts acknowledged').waitFor();
  const ids = sent.at(-1).ids;
  assert.deepEqual(ids, [...many].sort(newestFirst).slice(0, 500).map(e => e.id));
  assert.equal(ids[0], 'many-500', 'ties are ordered by ID, highest first');
  assert.ok(!ids.includes('many-000') && !ids.includes('older-ongoing'), 'the lowest tied ID and the older alert are left for the next round');
  assert.equal(sent.at(-1).asOf, pinned.at(-1));
});

test('JOOST-225 a single acknowledgement is singular and a wrong or missing count is never shown as success', async () => {
  // Stamped by the center clock, five minutes ahead of the browser, and still inside the preview.
  const sent = await open('owner', [{ ...events[0], id: 'skewed', ts: serverNow(), title: 'Skewed alert' }]);
  await status(/^Page 1 of 1 · 1 alerts?$/);
  const dialog = page.getByRole('dialog', { name: 'Acknowledge matching alerts?' });
  const confirmOne = async reply => {
    replies.push(reply);
    await page.getByRole('button', { name: 'Acknowledge all' }).click();
    await dialog.getByText('1 unacknowledged alert matches these filters and will be acknowledged.').waitFor();
    await Promise.all([page.waitForResponse(r => new URL(r.url()).pathname === SELECTION), dialog.getByRole('button', { name: 'Acknowledge 1' }).click()]);
    await dialog.waitFor({ state: 'hidden' });
  };
  const unreported = page.getByText('The acknowledgement was sent, but the command center did not report how many alerts changed. The list shows the current state.');
  for (const reply of [{ requested: 1 }, { acknowledged: 2, requested: 1 }, { acknowledged: '1', requested: 1 }, { acknowledged: -1, requested: 1 }]) {
    await confirmOne(reply);
    await unreported.first().waitFor();
  }
  assert.equal(await page.getByText(/alerts? acknowledged/).count(), 0, 'a wrong or missing count is not reported as acknowledged');
  await confirmOne({ acknowledged: 0, requested: 1 });
  await page.getByText('The alert was not acknowledged. It changed elsewhere.').waitFor();
  await confirmOne({ acknowledged: 1, requested: 1 });
  await page.getByText('1 alert acknowledged').waitFor();
  const confirms = sent.filter(body => body.ids);
  assert.equal(confirms.length, 6);
  assert.ok(confirms.every(body => JSON.stringify(body.ids) === '["skewed"]'));
  assert.ok(sent.filter(body => body.preview).every(body => body.asOf === undefined), 'previews leave the instant to the center clock');
});

test('JOOST-225 Acknowledge all is off for acknowledged-only and a late preview opens nothing after the view moves on', async () => {
  const sent = await open('owner');
  await status('Page 1 of 5 · 120 alerts');
  const all = page.getByRole('button', { name: 'Acknowledge all' });
  const dialog = page.getByRole('dialog', { name: 'Acknowledge matching alerts?' });
  await choose('Acknowledged or not', 'false');
  await status(/^Page 1 of 1 · 1 alerts?$/);
  assert.equal(await all.isDisabled(), true, 'acknowledged alerts offer no bulk acknowledgement');
  await choose('Acknowledged or not', 'true');
  await status('Page 1 of 5 · 120 alerts');
  // Each preview resolves only when the test releases it; release flushes the page's callbacks before returning.
  await page.evaluate(() => {
    const preview = window.ST.previewAck;
    window.ST.previewAck = filter => {
      const result = preview(filter);
      return new Promise(resolve => { window.releasePreview = async () => { resolve(result); await result.catch(() => {}); await new Promise(done => setTimeout(done)); }; });
    };
  });
  const release = () => page.evaluate(() => window.releasePreview());
  await all.click();
  await choose('Ongoing or ended', 'true');
  await status('Page 1 of 3 · 60 alerts');
  await release();
  assert.equal(await dialog.count(), 0, 'a preview for the previous filter opens no confirmation');
  await all.click();
  await page.getByRole('tab', { name: /^Rules/ }).or(page.getByRole('button', { name: /^Rules/ })).first().click();
  await page.locator('#new-rule').waitFor();
  await release();
  assert.equal(await dialog.count(), 0, 'a preview resolving after leaving Activity opens no confirmation');
  assert.equal(sent.filter(body => body.preview).length, 2, 'both previews reached the center');
  assert.deepEqual(sent.filter(body => body.ids), [], 'a late preview writes nothing');
});
