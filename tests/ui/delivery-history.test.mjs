import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { chromium } from 'playwright';
import { startServer } from '../ui-fixtures/server.mjs';
import { runtime } from './runtime.mjs';

function deliveryView() {
  const page = runtime('http://localhost', { demo: true });
  page.ST.setSettings({ timezone: 'UTC' });
  vm.runInContext(readFileSync('ui/assets/js/pages/delivery-history.js', 'utf8'), page.context);
  return page.ST.deliveryHistory.rowView;
}

test('AC1 delivery history row view formats sent and failed metadata without unrelated fields', () => {
  const rowView = deliveryView();
  const failed = rowView({
    channel: 'telegram', status: 'failed', attempts: 2, createdAt: '2026-11-17T09:08:07Z', error: 'notification attempt failed',
    eventId: 'private-event', message: 'private message', providerResponse: 'private response', credential: 'private secret'
  });

  assert.match(failed.when, /2026/);
  assert.equal(failed.channel, 'Telegram');
  assert.equal(failed.statusLabel, 'Failed');
  assert.equal(failed.statusKind, 'crit');
  assert.equal(failed.attempts, '2');
  assert.equal(failed.detail, 'notification attempt failed');
  assert.deepEqual(Object.keys(failed).sort(), ['attempts', 'channel', 'detail', 'statusKind', 'statusLabel', 'when']);

  const sent = rowView({ channel: 'email', status: 'sent', attempts: 1, createdAt: '2026-11-17T10:00:00Z', error: 'message body is not a failure detail' });
  assert.equal(sent.statusLabel, 'Sent');
  assert.equal(sent.statusKind, 'good');
  assert.equal(sent.detail, '—');
});

test('AC2 delivery history row view handles unknown or malformed metadata and bounds failure text', () => {
  const rowView = deliveryView();
  const unknown = rowView({ channel: 'constructor', status: 'toString', attempts: -1, createdAt: 'invalid', error: 'ignored' });
  assert.deepEqual({ when: unknown.when, channel: unknown.channel, statusLabel: unknown.statusLabel, attempts: unknown.attempts, detail: unknown.detail }, {
    when: '—', channel: 'Other', statusLabel: 'Unknown', attempts: '—', detail: '—'
  });
  assert.equal(rowView(null).detail, '—');
  const failed = rowView({ status: 'failed', error: '  ', attempts: 0 });
  assert.equal(failed.detail, 'No safe failure detail available.');
  assert.equal(failed.attempts, '0');
  const long = rowView({ status: 'failed', error: '<img>' + 'x'.repeat(300) });
  assert.equal(long.detail.length, 240);
  assert.ok(long.detail.startsWith('<img>'));
});

test('AC3 shared Telegram service states never claim accepted is sent', () => {
  const rowView = deliveryView();
  const submitted = rowView({ channel: 'telegram', status: 'submitted', attempts: 1 });
  assert.equal(submitted.statusLabel, 'Submitted to service');
  assert.equal(submitted.statusKind, 'warn');
  assert.equal(submitted.detail, 'Awaiting delivery receipt');
  const uncertain = rowView({ channel: 'telegram', status: 'uncertain', error: 'shared notification delivery outcome uncertain' });
  assert.equal(uncertain.statusLabel, 'Delivery not confirmed');
  assert.equal(uncertain.detail, 'shared notification delivery outcome uncertain');
});

test('AC4 pending and submitted rows distinguish quiet hold, waiting, retry and receipt with next check time', () => {
  const rowView = deliveryView();
  const next = '2026-12-22T22:00:00Z';
  const held = rowView({ channel: 'telegram', status: 'pending', holdReason: 'quiet_hours', nextAttemptAt: next, attempts: 0 });
  assert.equal(held.statusLabel, 'Pending');
  assert.equal(held.statusKind, 'warn');
  assert.match(held.detail, /^Held for quiet hours · Next check .*2026/);
  assert.deepEqual(Object.keys(held).sort(), ['attempts', 'channel', 'detail', 'statusKind', 'statusLabel', 'when']);

  const waiting = rowView({ status: 'pending', holdReason: null, nextAttemptAt: next });
  assert.match(waiting.detail, /^Waiting to send · Next check .*2026/);

  const retry = rowView({ status: 'pending', error: 'POST https://api.telegram.org/bot123:secret failed', nextAttemptAt: next, attempts: 2 });
  assert.match(retry.detail, /^Retrying after a failed attempt · Next check .*2026/);
  assert.ok(!/telegram|https|secret|POST/i.test(retry.detail));

  const heldAfterFailure = rowView({ status: 'pending', holdReason: 'quiet_hours', error: 'provider timeout', nextAttemptAt: next });
  assert.match(heldAfterFailure.detail, /^Held for quiet hours after a failed attempt · Next check .*2026/);
  assert.ok(!/provider|timeout/i.test(heldAfterFailure.detail));
  assert.equal(heldAfterFailure.statusLabel, 'Pending');
  assert.equal(heldAfterFailure.statusKind, 'warn');
  assert.notEqual(heldAfterFailure.detail, held.detail);
  assert.equal(rowView({ status: 'pending', holdReason: 'quiet_hours', error: 'secret POST https://api.telegram.org failed' }).detail, 'Held for quiet hours after a failed attempt');

  const submitted = rowView({ status: 'submitted', nextAttemptAt: next, holdReason: 'quiet_hours' });
  assert.match(submitted.detail, /^Awaiting delivery receipt · Next check .*2026/);
});

test('AC4 quiet hold is never inferred and invalid timestamps or unknown reasons are safe', () => {
  const rowView = deliveryView();
  assert.equal(rowView({ status: 'pending', holdReason: 'maintenance', nextAttemptAt: '2026-12-22T23:30:00Z' }).detail.startsWith('Waiting to send · Next check '), true);
  assert.equal(rowView({ status: 'pending', error: 'held for quiet hours' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'pending', nextAttemptAt: '2026-12-22T23:30:00Z' }).detail.startsWith('Waiting to send'), true);
  assert.equal(rowView({ status: 'pending', holdReason: 'quiet_hours', nextAttemptAt: 'invalid' }).detail, 'Held for quiet hours');
  assert.equal(rowView({ status: 'pending', holdReason: 'quiet_hours', error: '   ' }).detail, 'Held for quiet hours');
  assert.equal(rowView({ status: 'pending', holdReason: 'maintenance', error: 'quiet hours' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'pending', nextAttemptAt: null }).detail, 'Waiting to send');
  assert.equal(rowView({ status: 'pending', nextAttemptAt: 12345 }).detail, 'Waiting to send');
  assert.equal(rowView({ status: 'submitted' }).detail, 'Awaiting delivery receipt');
});

test('AC4 configuration holds are holds, not failed attempts, and never show their text', () => {
  const rowView = deliveryView();
  const next = '2026-12-22T22:00:00Z';
  const opts = { now: Date.parse(next) - 60000 };
  const disabled = rowView({ channel: 'telegram', status: 'pending', attempts: 0, holdReason: null, error: 'Telegram channel is disabled', nextAttemptAt: next }, opts);
  assert.equal(disabled.statusLabel, 'Pending');
  assert.equal(disabled.statusKind, 'warn');
  assert.equal(disabled.attempts, '0');
  assert.match(disabled.detail, /^Held until the channel is enabled · Next check .*2026/);

  const disabledAfterAttempts = rowView({ channel: 'telegram', status: 'pending', attempts: 3, lastAttempt: '2026-12-22T20:00:00Z', holdReason: null, error: 'Telegram channel is disabled', nextAttemptAt: next }, opts);
  assert.match(disabledAfterAttempts.detail, /^Held until the channel is enabled · Next check .*2026/);
  assert.equal(disabledAfterAttempts.attempts, '3');

  const preparing = rowView({ channel: 'telegram', status: 'pending', attempts: 1, holdReason: null, error: 'notification preparation unavailable', nextAttemptAt: next }, opts);
  assert.match(preparing.detail, /^Held until notification preparation is available · Next check .*2026/);
  assert.equal(rowView({ status: 'pending', error: '  notification preparation unavailable  ' }).detail, 'Held until notification preparation is available');

  for (const view of [disabled, disabledAfterAttempts, preparing]) {
    assert.ok(!/failed attempt|Retrying|Overdue/i.test(view.detail), view.detail);
    assert.ok(!view.detail.includes('Telegram channel is disabled'));
    assert.ok(!view.detail.includes('notification preparation unavailable'));
    assert.deepEqual(Object.keys(view).sort(), ['attempts', 'channel', 'detail', 'statusKind', 'statusLabel', 'when']);
  }

  // An explicit quiet hold wins, and a configuration text is not a failed attempt there either.
  assert.equal(rowView({ status: 'pending', holdReason: 'quiet_hours', error: 'Telegram channel is disabled' }).detail, 'Held for quiet hours');
  // Configuration text never implies quiet hours.
  assert.ok(!/quiet/i.test(disabled.detail));

  // True failures and older unknown texts keep their meaning.
  assert.equal(rowView({ status: 'pending', error: 'notification attempt failed' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'pending', error: 'shared notification service unavailable' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'pending', error: 'Telegram channel is disabled by provider' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'submitted', error: 'Telegram channel is disabled' }).detail, 'Awaiting delivery receipt');
});

test('AC4 shared service holds keep pending or submitted status, never claim sent or failed, and never show their text', () => {
  const rowView = deliveryView();
  const next = '2026-12-22T22:00:00Z';
  const opts = { now: Date.parse(next) - 60000 };
  const unconfigured = 'shared notification service configuration unavailable';
  const changed = 'shared notification service identity changed; restore original configuration';

  const pendingUnconfigured = rowView({ channel: 'telegram', status: 'pending', attempts: 0, holdReason: null, error: unconfigured, nextAttemptAt: next }, opts);
  assert.equal(pendingUnconfigured.statusLabel, 'Pending');
  assert.equal(pendingUnconfigured.statusKind, 'warn');
  assert.equal(pendingUnconfigured.attempts, '0');
  assert.match(pendingUnconfigured.detail, /^Held until the notification service is configured · Next check .*2026/);

  const submittedUnconfigured = rowView({ channel: 'telegram', status: 'submitted', attempts: 1, holdReason: null, error: unconfigured, nextAttemptAt: next }, opts);
  assert.equal(submittedUnconfigured.statusLabel, 'Submitted to service');
  assert.equal(submittedUnconfigured.statusKind, 'warn');
  assert.equal(submittedUnconfigured.attempts, '1');
  assert.match(submittedUnconfigured.detail, /^Held until the notification service is configured · A delivery receipt may still be outstanding · Next check .*2026/);

  const pendingChanged = rowView({ channel: 'telegram', status: 'pending', attempts: 2, lastAttempt: '2026-12-22T20:00:00Z', holdReason: null, error: changed, nextAttemptAt: next }, opts);
  assert.equal(pendingChanged.statusLabel, 'Pending');
  assert.equal(pendingChanged.attempts, '2');
  assert.match(pendingChanged.detail, /^Held until the original notification service configuration is restored · Next check .*2026/);

  const submittedChanged = rowView({ channel: 'telegram', status: 'submitted', attempts: 1, holdReason: null, error: changed, nextAttemptAt: next }, opts);
  assert.equal(submittedChanged.statusLabel, 'Submitted to service');
  assert.equal(submittedChanged.statusKind, 'warn');
  assert.match(submittedChanged.detail, /^Held until the original notification service configuration is restored · A delivery receipt may still be outstanding · Next check .*2026/);

  assert.equal(rowView({ status: 'pending', error: '  ' + changed + '  ' }).detail, 'Held until the original notification service configuration is restored');
  assert.equal(rowView({ status: 'submitted', error: '  ' + unconfigured + '  ' }).detail, 'Held until the notification service is configured · A delivery receipt may still be outstanding');

  for (const view of [pendingUnconfigured, submittedUnconfigured, pendingChanged, submittedChanged]) {
    assert.ok(!/failed|Retrying|Overdue|Sent|quiet|Awaiting/i.test(view.detail), view.detail);
    assert.ok(!view.detail.includes(unconfigured));
    assert.ok(!view.detail.includes(changed));
    assert.ok(!view.detail.includes('shared notification service'));
    assert.notEqual(view.statusLabel, 'Sent');
    assert.notEqual(view.statusLabel, 'Failed');
    assert.deepEqual(Object.keys(view).sort(), ['attempts', 'channel', 'detail', 'statusKind', 'statusLabel', 'when']);
  }
  assert.notEqual(pendingUnconfigured.statusLabel, submittedUnconfigured.statusLabel);
  assert.notEqual(pendingUnconfigured.detail, pendingChanged.detail);
  assert.notEqual(submittedUnconfigured.detail, submittedChanged.detail);
  assert.notEqual(pendingChanged.detail, submittedChanged.detail);

  // An explicit quiet hold still wins for pending rows.
  assert.equal(rowView({ status: 'pending', holdReason: 'quiet_hours', error: unconfigured }).detail, 'Held for quiet hours');

  // Time calculations are unchanged: overdue only beyond 600 seconds after the next check.
  const due = Date.parse(next);
  const overdue = rowView({ status: 'submitted', error: changed, nextAttemptAt: next }, { now: due + 600001 });
  assert.ok(overdue.detail.startsWith('Held until the original notification service configuration is restored · A delivery receipt may still be outstanding · Next check '), overdue.detail);
  assert.ok(overdue.detail.endsWith(' · Overdue: next check passed over 10 minutes ago (device clock)'), overdue.detail);
  assert.ok(!rowView({ status: 'pending', error: unconfigured, nextAttemptAt: next }, { now: due + 600000 }).detail.includes('Overdue'));

  // Arbitrary or near-miss texts are never hold labels.
  assert.equal(rowView({ status: 'pending', error: unconfigured + '!' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'pending', error: 'shared notification service identity changed' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'pending', error: 'shared notification service binding is missing' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'submitted', error: 'shared notification service identity changed' }).detail, 'Awaiting delivery receipt');
  assert.equal(rowView({ status: 'submitted', error: 'notification preparation unavailable' }).detail, 'Awaiting delivery receipt');
  assert.equal(rowView({ status: 'submitted', error: 'constructor' }).detail, 'Awaiting delivery receipt');
  assert.equal(rowView({ status: 'pending', error: '__proto__' }).detail, 'Retrying after a failed attempt');
});

test('AC4 submitted rows distinguish a failed receipt check from normal waiting and service holds', () => {
  const rowView = deliveryView();
  const next = '2026-12-22T22:00:00Z';
  const opts = { now: Date.parse(next) - 60000 };
  const failedCheck = rowView({ status: 'submitted', attempts: 2, error: 'shared notification service unavailable', nextAttemptAt: next }, opts);
  assert.match(failedCheck.detail, /^Awaiting delivery receipt after a failed receipt check · Next check .*2026/);
  assert.ok(!/unavailable|shared/i.test(failedCheck.detail));
  assert.equal(failedCheck.statusLabel, 'Submitted to service');
  assert.equal(failedCheck.statusKind, 'warn');

  const waiting = rowView({ status: 'submitted', attempts: 1, nextAttemptAt: next }, opts);
  assert.match(waiting.detail, /^Awaiting delivery receipt · Next check .*2026/);
  assert.notEqual(waiting.detail, failedCheck.detail);

  const held = rowView({ status: 'submitted', error: 'shared notification service configuration unavailable', nextAttemptAt: next }, opts);
  assert.ok(held.detail.startsWith('Held until the notification service is configured · A delivery receipt may still be outstanding · Next check '), held.detail);
  assert.ok(!held.detail.includes('failed receipt check'));

  assert.equal(rowView({ status: 'submitted', error: 'shared notification service unavailable!' }).detail, 'Awaiting delivery receipt');
  assert.equal(rowView({ status: 'pending', error: 'shared notification service unavailable' }).detail, 'Retrying after a failed attempt');
  assert.equal(rowView({ status: 'sent', error: 'shared notification service unavailable' }).detail, '—');
});

test('AC4 overdue hint appears only beyond 600 seconds after the next check, using the injected time', () => {
  const rowView = deliveryView();
  const next = '2026-12-22T22:00:00Z';
  const due = Date.parse(next);
  const hint = 'Overdue: next check passed over 10 minutes ago (device clock)';
  const detail = (now, extra) => rowView({ status: 'pending', nextAttemptAt: next, ...extra }, { now }).detail;

  assert.ok(!detail(due + 599000).includes(hint));
  assert.ok(!detail(due + 600000).includes(hint));
  assert.ok(detail(due + 601000).endsWith(' · ' + hint));
  assert.match(detail(due + 601000), /^Waiting to send · Next check .*2026.* · Overdue/);
  assert.ok(!detail(due - 3600000).includes(hint));
  assert.ok(!detail(due).includes(hint));

  const heldLate = detail(due + 601000, { holdReason: 'quiet_hours' });
  assert.ok(heldLate.startsWith('Held for quiet hours · Next check '));
  assert.ok(heldLate.endsWith(' · ' + hint));
  const disabledLate = detail(due + 601000, { error: 'Telegram channel is disabled' });
  assert.ok(disabledLate.startsWith('Held until the channel is enabled · Next check '));
  assert.ok(disabledLate.endsWith(' · ' + hint));
  assert.ok(!disabledLate.includes('Telegram channel is disabled'));
  const retryLate = detail(due + 601000, { error: 'notification attempt failed' });
  assert.ok(retryLate.startsWith('Retrying after a failed attempt · Next check '));
  assert.ok(!retryLate.includes('notification attempt failed'));

  const submitted = rowView({ status: 'submitted', nextAttemptAt: next }, { now: due + 601000 });
  assert.ok(submitted.detail.startsWith('Awaiting delivery receipt · Next check '));
  assert.ok(submitted.detail.endsWith(' · ' + hint));
  assert.deepEqual(Object.keys(submitted).sort(), ['attempts', 'channel', 'detail', 'statusKind', 'statusLabel', 'when']);

  // Unknown or invalid timestamps and unknown comparison times never show the hint.
  assert.equal(rowView({ status: 'pending', nextAttemptAt: 'invalid' }, { now: due + 601000 }).detail, 'Waiting to send');
  assert.equal(rowView({ status: 'pending', nextAttemptAt: null }, { now: due + 601000 }).detail, 'Waiting to send');
  assert.equal(rowView({ status: 'pending', nextAttemptAt: due - 601000 }, { now: due }).detail, 'Waiting to send');
  assert.equal(rowView({ status: 'pending' }, { now: due + 601000 }).detail, 'Waiting to send');
  assert.ok(!detail(Number.NaN).includes(hint));
  assert.ok(!detail('later').includes(hint));
  assert.ok(!detail(undefined).includes(hint));

  // Terminal rows never show the hint.
  for (const status of ['sent', 'failed', 'uncertain']) {
    assert.ok(!rowView({ status, nextAttemptAt: next, error: 'notification attempt failed' }, { now: due + 601000 }).detail.includes('Overdue'));
  }
  // A map index is not an injected time.
  assert.ok(!rowView({ status: 'pending', nextAttemptAt: '2999-01-01T00:00:00Z' }, 5).detail.includes(hint));
});

test('AC4 new owner strings have Vietnamese translations', () => {
  const vi = readFileSync('ui/assets/js/i18n-vi.js', 'utf8');
  for (const key of ['Held until the channel is enabled', 'Held until notification preparation is available', 'Overdue: next check passed over 10 minutes ago (device clock)', 'Awaiting delivery receipt after a failed receipt check']) {
    assert.ok(vi.includes(`'${key}':`), key);
  }
});

test('AC4 sent, failed and uncertain rows ignore hold metadata', () => {
  const rowView = deliveryView();
  const extra = { holdReason: 'quiet_hours', nextAttemptAt: '2026-12-22T22:00:00Z' };
  assert.equal(rowView({ status: 'sent', ...extra }).detail, '—');
  assert.equal(rowView({ status: 'failed', error: 'notification attempt failed', ...extra }).detail, 'notification attempt failed');
  assert.equal(rowView({ status: 'uncertain', ...extra }).detail, 'No safe failure detail available.');
  assert.equal(rowView({ status: 'toString', ...extra }).detail, '—');
});

// Browser tests: the delivery list is answered by a router whose responses can be held and released in any order.
const deliveryRows = Array.from({ length: 12 }, (_, index) => {
  const number = index + 1;
  const status = ['pending', 'sent', 'failed'][index % 3];
  return { id: `delivery-${number}`, channel: ['email', 'telegram', 'slack', 'webhook'][number % 4], status, attempts: number,
    createdAt: `2026-11-18T00:${String(number).padStart(2, '0')}:00Z`, error: status === 'failed' ? `failure-${number}` : null };
});

async function deliveryPage(t, rows) {
  const server = await startServer();
  server.data.settings.notify.webhook = { on: true, to: 'http://127.0.0.1/fake-webhook', configured: true };
  t.after(server.close);
  const browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
    : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ?
      { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
  t.after(() => browser.close());
  const page = await browser.newPage();
  const holds = [];
  await page.route('**/api/notifications/deliveries?**', async route => {
    const url = new URL(route.request().url());
    const query = { page: Number(url.searchParams.get('page')), status: url.searchParams.get('status') || '', channel: url.searchParams.get('channel') || '' };
    const hold = holds.find(item => !item.used && Object.keys(item.match).every(key => item.match[key] === query[key]));
    if (hold) { hold.used = true; hold.begin(); await hold.released; }
    const matching = rows().filter(row => (!query.status || row.status === query.status) && (!query.channel || row.channel === query.channel)).reverse();
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ success: true, code: 200, message: 'OK',
      data: matching.slice((query.page - 1) * 10, query.page * 10),
      meta: { pagination: { current_page: query.page, per_page: 10, total: matching.length, last_page: Math.max(1, Math.ceil(matching.length / 10)) } }, errors: null }) });
  });
  const router = {
    // Holds the first request that matches; started resolves when it reaches the router, release answers it.
    hold(match) {
      const item = { match, used: false };
      item.released = new Promise(resolve => { item.release = resolve; });
      item.started = new Promise(resolve => { item.begin = resolve; });
      holds.push(item);
      return item;
    }
  };
  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  // A list call counts as settled once the page has run every handler of its response (a macrotask after the promise resolves).
  await page.evaluate(() => {
    window.settledLists = 0;
    const list = ST.api.deliveries.list;
    ST.api.deliveries.list = function (query) {
      return list.call(this, query).finally(() => setTimeout(() => { window.settledLists++; }, 0));
    };
  });
  const settle = async action => {
    const before = await page.evaluate(() => window.settledLists);
    await action();
    await page.waitForFunction(count => window.settledLists > count, before);
  };
  const status = () => page.getByRole('status').filter({ hasText: /^Page \d+ of / });
  const results = page.getByTestId('delivery-history-results');
  await page.getByRole('tab', { name: 'Delivery history' }).click();
  await results.getByRole('row').nth(1).waitFor();
  return { page, router, settle, status, results };
}

test('JOOST-128 AC1 an older slow delivery history response cannot replace a newer filter or page', async t => {
  const { page, router, settle, status, results } = await deliveryPage(t, () => deliveryRows);
  const statusSelect = page.getByLabel('Status', { exact: true });

  const slowFilter = router.hold({ status: 'failed', page: 1 });
  await statusSelect.selectOption('failed');
  await slowFilter.started;
  await statusSelect.selectOption('sent');
  await results.getByRole('row').nth(1).getByText('Sent', { exact: true }).waitFor();
  await settle(async () => slowFilter.release());
  assert.equal(await statusSelect.inputValue(), 'sent', 'the latest status stays selected');
  assert.ok((await results.getByRole('row').allInnerTexts()).slice(1).every(row => row.includes('Sent')), 'rows still match the latest filter');

  await statusSelect.selectOption('');
  await status().waitFor();
  const slowPage = router.hold({ page: 2, status: '', channel: '' });
  await page.getByRole('button', { name: 'Next delivery history page' }).click();
  await slowPage.started;
  await page.getByRole('button', { name: 'Previous delivery history page' }).click();
  await results.getByText('failure-12', { exact: true }).waitFor();
  await settle(async () => slowPage.release());
  assert.match(await status().innerText(), /^Page 1 of 2/);
  assert.equal(await results.getByText('failure-12', { exact: true }).count(), 1, 'the newer first page keeps its rows');
});

test('JOOST-128 AC2 a test send completing while the history is open refreshes it and keeps the selection', async t => {
  let tests = 0;
  const { page, status, results } = await deliveryPage(t, () => deliveryRows.concat(Array.from({ length: tests }, (_, index) => ({
    id: `test-${index}`, channel: 'webhook', status: 'sent', attempts: 90 + index, createdAt: `2026-11-19T00:0${index}:00Z`, error: null }))));
  const statusSelect = page.getByLabel('Status', { exact: true });
  const channelSelect = page.getByLabel('Channel', { exact: true });
  // The test message is only accepted once the owner has moved on to the history, so its outcome arrives while the history is open.
  const heldSends = [];
  await page.route('**/api/notifications/test/webhook', async route => {
    const send = heldSends.shift();
    send.posted();
    await send.released;
    tests++;
    await route.continue();
  });
  const startHeldSend = async () => {
    const send = {};
    send.postedPromise = new Promise(resolve => { send.posted = resolve; });
    send.released = new Promise(resolve => { send.release = resolve; });
    heldSends.push(send);
    await page.getByRole('tab', { name: 'Notifications' }).click();
    await page.locator('.setting').filter({ hasText: 'Webhook' }).getByRole('button', { name: 'Send a test' }).click();
    await send.postedPromise;
    await page.getByRole('tab', { name: 'Delivery history' }).click();
    return send;
  };

  const first = await startHeldSend();
  await statusSelect.selectOption('sent');
  await channelSelect.selectOption('webhook');
  await status().waitFor();
  assert.equal(await results.getByText('90', { exact: true }).count(), 0, 'the test delivery does not exist before the send is accepted');
  first.release();
  await results.getByText('90', { exact: true }).waitFor();
  assert.equal(await statusSelect.inputValue(), 'sent', 'the selected status survives the refresh');
  assert.equal(await channelSelect.inputValue(), 'webhook', 'the selected channel survives the refresh');

  const second = await startHeldSend();
  await statusSelect.selectOption('');
  await channelSelect.selectOption('');
  await page.getByRole('button', { name: 'Next delivery history page' }).click();
  await page.getByRole('status').filter({ hasText: /^Page 2 of 2 · 13 deliveries/ }).waitFor();
  second.release();
  await page.getByRole('status').filter({ hasText: /^Page 2 of 2 · 14 deliveries/ }).waitFor();
  assert.equal(await statusSelect.inputValue(), '', 'all statuses stay selected');
  assert.equal(await channelSelect.inputValue(), '', 'all channels stay selected');
});
