import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { runtime } from './runtime.mjs';

const KEY = 'Fixture value for a node creation request';
const EXPECTED = createHash('sha256').update(KEY).digest('hex');

function envelope(data, status = 200) {
  return new Response(JSON.stringify({ success: true, code: status, data, meta: {}, errors: null }), {
    status,
    headers: { 'Content-Type': 'application/json', ETag: '"receipt-1"' }
  });
}

function setup(respond) {
  const calls = [];
  const stub = async (url, init) => {
    calls.push({ url, init });
    return respond(url, init);
  };
  const rt = runtime('http://localhost', { apiOnly: true, fetch: stub });
  rt.context.TextEncoder = TextEncoder;
  return { ...rt, calls };
}

test('creation fingerprint is a deterministic SHA-256 hex digest', async () => {
  const { ST } = setup(() => envelope(null));
  const first = await ST.api.creationFingerprint(KEY);
  const second = await ST.api.creationFingerprint(KEY);
  assert.equal(first, EXPECTED);
  assert.equal(second, first);
  assert.match(first, /^[0-9a-f]{64}$/);
  assert.notEqual(await ST.api.creationFingerprint(KEY + 'x'), first);
});

test('creation fingerprint returns null for an empty key', async () => {
  const { ST } = setup(() => envelope(null));
  assert.equal(await ST.api.creationFingerprint(''), null);
  assert.equal(await ST.api.creationFingerprint(undefined), null);
});

test('creation fingerprint returns null when the browser lacks subtle crypto', async () => {
  const { ST, context } = setup(() => envelope(null));
  context.crypto = {};
  assert.equal(await ST.api.creationFingerprint(KEY), null);
});

test('receipt lookup sends only the fingerprint in a credentialed same-origin GET header', async () => {
  const payload = { nodeId: 'node-synthetic' };
  const { ST, calls } = setup(() => envelope(payload));
  const fingerprint = await ST.api.creationFingerprint(KEY);
  const result = await ST.api.creationReceipt(fingerprint);

  assert.equal(calls.length, 1);
  const { url, init } = calls[0];
  assert.equal(url.origin, 'http://localhost');
  assert.equal(url.pathname, '/api/nodes/creation-receipt');
  assert.equal(url.search, '');
  assert.equal(url.hash, '');
  assert.equal(init.method, 'GET');
  assert.equal(init.credentials, 'same-origin');
  assert.equal(init.cache, 'no-store');
  assert.equal(init.body, undefined);
  assert.equal(init.headers.get('X-Node-Creation-Receipt'), EXPECTED);
  assert.equal(init.headers.get('Accept'), 'application/json');
  assert.equal(init.headers.get('Idempotency-Key'), null);

  const serialized = JSON.stringify([url.href, String(init.body), [...init.headers.entries()]]);
  assert.ok(!serialized.includes(KEY), 'raw key must never be sent');

  assert.deepEqual(JSON.parse(JSON.stringify(result)), {
    data: payload,
    meta: {},
    etag: '"receipt-1"',
    status: 200
  });
});

test('missing receipt surfaces a safe 404 problem without leaking the key', async () => {
  const { ST, calls } = setup(() => new Response(JSON.stringify({
    type: 'not_found', title: 'Not Found', detail: 'No receipt.', trace_id: 'trace-1'
  }), { status: 404, headers: { 'Content-Type': 'application/json' } }));
  const fingerprint = await ST.api.creationFingerprint(KEY);

  await assert.rejects(ST.api.creationReceipt(fingerprint), error => {
    assert.equal(error.status, 404);
    assert.equal(error.message, 'No receipt.');
    assert.equal(error.type, 'not_found');
    assert.equal(error.traceId, 'trace-1');
    assert.ok(!error.message.includes(KEY));
    return true;
  });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url.search, '');
});
