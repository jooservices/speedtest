import { test } from 'node:test';
import assert from 'node:assert/strict';
import { runtime } from './runtime.mjs';
import { startServer, envelope } from '../ui-fixtures/server.mjs';

async function setup(t) {
  const server = await startServer(); t.after(server.close);
  return { ...server, ...runtime(server.origin, { apiOnly: true }) };
}
test('JSON, session cookie policy, CSRF, ETag and stable idempotency key', async t => {
  const { ST, control } = await setup(t);
  const response = await ST.api.request('/api/settings');
  assert.equal(response.data.decimals, 1); assert.equal(response.etag, '"fixture-v1"');
  const key = ST.api.key();
  await ST.api.request('/api/nodes', { method: 'POST', body: { name: 'test', expectedDown: 100, expectedUp: 50 }, idempotencyKey: key, ifMatch: '"v1"' });
  const req = control.requests.at(-1);
  assert.equal(req.headers['x-csrf-token'], 'fixture-csrf');
  assert.equal(req.headers['idempotency-key'], key); assert.equal(req.headers['if-match'], '"v1"');
  assert.deepEqual(req.body, { name: 'test', expectedDown: 100, expectedUp: 50 });
  assert.equal(control.requests.at(-2).path, '/api/auth/me');
});
test('AC1 delivery history client sends status, channel and paging through the same-origin session transport', async () => {
  const requests = [];
  const pagination = { current_page: 2, per_page: 5, total: 8, last_page: 2 };
  const ST = runtime('http://center.test', { apiOnly: true, fetch: async (url, init) => {
    requests.push({ url: new URL(url), init });
    return Response.json(envelope([], { pagination }));
  } }).ST;

  const result = await ST.api.deliveries.list({ page: 2, size: 5, status: 'failed', channel: 'telegram' });

  assert.deepEqual(result.meta.pagination, pagination);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url.pathname, '/api/notifications/deliveries');
  assert.deepEqual(Object.fromEntries(requests[0].url.searchParams), {
    page: '2', size: '5', status: 'failed', channel: 'telegram'
  });
  assert.equal(requests[0].init.credentials, 'same-origin');
  assert.equal(requests[0].init.headers.get('accept'), 'application/json');
});
test('AC1 delivery history client defaults paging and rejects invalid filters or pagination', async () => {
  const requests = [];
  const ST = runtime('http://center.test', { apiOnly: true, fetch: async (url, init) => {
    requests.push({ url: new URL(url), init });
    return Response.json(envelope([], { pagination: { current_page: 1, per_page: 10, total: 0, last_page: 1 } }));
  } }).ST;

  await ST.api.deliveries.list();
  assert.deepEqual(Object.fromEntries(requests[0].url.searchParams), { page: '1', size: '10' });
  for (const filters of [
    { page: 0 }, { page: 1000001 }, { page: 1.5 }, { size: 0 }, { size: 101 }, { size: 2.5 },
    { status: 'all' }, { channel: 'sms' }
  ]) {
    await assert.rejects(ST.api.deliveries.list(filters), /Invalid delivery history/);
  }
  assert.equal(requests.length, 1, 'invalid filters are rejected before a request is sent');

  const invalidPages = [
    envelope({}, { pagination: { current_page: 1, per_page: 10, total: 0, last_page: 1 } }),
    envelope([], {}),
    envelope([], { pagination: { current_page: 2, per_page: 10, total: 1, last_page: 1 } }),
    envelope([], { pagination: { current_page: 1, per_page: 9, total: 0, last_page: 1 } }),
    envelope([], { pagination: { current_page: 1, per_page: 10, total: 0.5, last_page: 1 } }),
    envelope([], { pagination: { current_page: 1, per_page: 10, total: -1, last_page: 1 } }),
    envelope([], { pagination: { current_page: 1, per_page: 10, total: 0, last_page: 1.5 } }),
    envelope([], { pagination: { current_page: 1, per_page: 10, total: 0, last_page: 0 } })
  ];
  for (const body of invalidPages) {
    const malformed = runtime('http://center.test', { apiOnly: true, fetch: async () => Response.json(body) }).ST;
    await assert.rejects(malformed.api.deliveries.list({ page: 1 }), /Invalid delivery history pagination/);
  }
});
test('shared Telegram receipt states are accepted as delivery filters', async () => {
  const seen = [];
  const ST = runtime('http://center.test', { apiOnly: true, fetch: async url => {
    seen.push(new URL(url).searchParams.get('status'));
    return Response.json(envelope([], { pagination: { current_page: 1, per_page: 10, total: 0, last_page: 1 } }));
  } }).ST;
  await ST.api.deliveries.list({ status: 'submitted' });
  await ST.api.deliveries.list({ status: 'uncertain' });
  assert.deepEqual(seen, ['submitted', 'uncertain']);
});
test('errors preserve RFC problem status, fields and rate limit without replaying writes', async t => {
  const { ST, control } = await setup(t);
  await ST.api.session();
  for (const status of [403, 429, 422, 500, 401]) {
    control.status = status;
    await assert.rejects(ST.api.request('/api/settings'), error => error.status === status && error.type === `/problems/test-${status}` &&
      (status !== 429 || error.retryAfter === '2'));
  }
});
test('401 redirects to sign-in and clears cache and CSRF', async t => {
  const { ST, control, context } = await setup(t);
  await ST.api.request('/api/settings', { cacheMs: 5000 });
  control.status = 401;
  await assert.rejects(ST.api.request('/api/results'));
  assert.equal(context.location.hash, '#/signin');
  control.status = 0;
  await ST.api.request('/api/settings', { cacheMs: 5000 });
  assert.equal(control.requests.filter(r => r.path === '/api/settings').length, 2);
});
test('a wrong current password (401 from the password endpoint) does not look like an expired session', async t => {
  const { ST, control, context } = await setup(t);
  context.location.hash = '#/settings';
  await ST.api.session(); // the CSRF token comes from a valid session
  control.status = 401;
  await assert.rejects(ST.api.request('/api/auth/password', { method: 'POST', body: { currentPassword: 'x', newPassword: 'y' } }), error => error.status === 401);
  assert.equal(context.location.hash, '#/settings', 'the owner stays where they are');
});
test('short bounded cache is opt-in, isolated and invalidated by writes', async t => {
  const { ST, control } = await setup(t);
  const first = await ST.api.request('/api/settings', { cacheMs: 5000 });
  first.data.decimals = 99;
  assert.equal((await ST.api.request('/api/settings', { cacheMs: 5000 })).data.decimals, 1);
  assert.equal(control.requests.length, 1);
  await ST.api.request('/api/settings', { method: 'PUT', body: {}, ifMatch: '"fixture-v1"' });
  await ST.api.request('/api/settings', { cacheMs: 5000 });
  assert.equal(control.requests.filter(r => r.path === '/api/settings' && r.method === 'GET').length, 2);
  await ST.api.session(); await ST.api.session();
  assert.equal(control.requests.filter(r => r.path === '/api/auth/me').length, 3);
});
test('cancel requests and reject an already aborted cached read', async t => {
  const { ST, control } = await setup(t);
  await ST.api.request('/api/settings', { cacheMs: 5000 });
  const controller = new AbortController(); controller.abort();
  await assert.rejects(ST.api.request('/api/settings', { signal: controller.signal, cacheMs: 5000 }), { name: 'AbortError' });
  control.delay = 100;
  const second = new AbortController();
  const request = ST.api.request('/api/results', { signal: second.signal }); second.abort();
  await assert.rejects(request, { name: 'AbortError' });
});
test('transport failures, bad JSON, envelopes, no-content and unsafe paths', async () => {
  for (const path of ['https://evil.example/api/settings', '//evil.example/api/x', '/other', '/api/\\evil', '/api/x#fragment']) {
    await assert.rejects(runtime('http://localhost', { apiOnly: true }).ST.api.request(path), /Invalid API path/);
  }
  for (const [fetcher, message] of [
    [() => Promise.reject(new Error('private transport details')), /Cannot reach/],
    [() => new Response('broken', { status: 200 }), /invalid JSON/],
    [() => Response.json({ data: [] }), /invalid response/]
  ]) {
    await assert.rejects(runtime('http://localhost', { apiOnly: true, fetch: fetcher }).ST.api.request('/api/test'), message);
  }
  const { ST } = runtime('http://localhost', { apiOnly: true, fetch: () => new Response(null, { status: 204 }) });
  assert.equal((await ST.api.request('/api/test')).data, null);
});
test('collections follow all pages with cancellation, reject invalid or unbounded pagination', async () => {
  const calls = [];
  const { ST } = runtime('http://localhost', { apiOnly: true, fetch: url => {
    const page = Number(url.searchParams.get('page')); calls.push(page);
    return Response.json(envelope([page], { pagination: { current_page: page, last_page: 2 } }));
  } });
  assert.deepEqual(Array.from(await ST.api.list('/api/results?range=7d')), [1, 2]);
  assert.deepEqual(calls, [1, 2]);
  for (const pagination of [null, { current_page: 9, last_page: 1 }, { current_page: 1, last_page: 1001 }]) {
    const { ST } = runtime('http://localhost', { apiOnly: true, fetch: () => Response.json(envelope([], { pagination })) });
    await assert.rejects(ST.api.list('/api/results'), /pagination|Too much/);
  }
});
test('cache expiry, eviction and clearing during an in-flight GET cannot reuse stale data', async () => {
  let calls = 0, release;
  const { ST } = runtime('http://localhost', { apiOnly: true, fetch: async url => {
    calls++;
    if (url.pathname === '/api/delayed') await new Promise(resolve => { release = resolve; });
    return Response.json(envelope({ calls }));
  } });
  await ST.api.request('/api/expiring', { cacheMs: 1 });
  await new Promise(resolve => setTimeout(resolve, 5));
  await ST.api.request('/api/expiring', { cacheMs: 1 }); assert.equal(calls, 2);
  for (let i = 0; i < 101; i++) await ST.api.request('/api/item' + i, { cacheMs: 99999 });
  const before = calls;
  await ST.api.request('/api/item0', { cacheMs: 99999 }); assert.equal(calls, before + 1);
  const delayed = ST.api.request('/api/delayed', { cacheMs: 5000 });
  ST.api.clear(); release(); await delayed;
  const pending = ST.api.request('/api/delayed', { cacheMs: 5000 }); release(); await pending;
  assert.equal(calls, before + 3);
});
test('no-content writes clear cache, preserve fetch security options and support custom media types', async () => {
  const calls = [];
  const { ST } = runtime('http://localhost', { apiOnly: true, fetch: (url, options) => {
    calls.push(options);
    if (url.pathname === '/api/auth/me') return Response.json(envelope({ csrfToken: 'test' }));
    if (options.method === 'DELETE') return new Response(null, { status: 204 });
    return Response.json(envelope({}));
  } });
  await ST.api.request('/api/item', { cacheMs: 5000 });
  await ST.api.request('/api/item', { method: 'DELETE' });
  await ST.api.request('/api/item', { cacheMs: 5000 });
  assert.equal(calls.length, 4);
  await ST.api.request('/api/item', { method: 'POST' });
  assert.equal(calls.length, 6);
  assert.ok(calls.every(options => options.credentials === 'same-origin' && options.cache === 'no-store'));
});
test('problem bodies may be missing details; 403 refreshes CSRF before the next write', async t => {
  for (const [body, message] of [[{ title: 'Forbidden' }, 'Forbidden'], [null, 'Request failed. Please retry.']]) {
    const { ST } = runtime('http://localhost', { apiOnly: true, fetch: () => Response.json(body, { status: 403 }) });
    await assert.rejects(ST.api.request('/api/item'), error => error.message === message);
  }
  const { ST, control } = await setup(t);
  await ST.api.session(); control.status = 403;
  await assert.rejects(ST.api.request('/api/settings', { method: 'PUT', body: {} }));
  control.status = 0;
  await ST.api.request('/api/settings', { method: 'PUT', body: {}, ifMatch: '"fixture-v1"' });
  assert.equal(control.requests.filter(r => r.path === '/api/auth/me').length, 2);
});

test('AC2 results CSV uses the authenticated same-origin transport and rejects HTTP failures', async () => {
  const requests = [];
  let status = 200;
  const { ST, context } = runtime('http://center.test', { apiOnly: true, fetch: async (url, init) => {
    requests.push({ url, init });
    return new Response(status === 200 ? 'time,node\n' : 'failure', { status, headers: { 'Content-Type': status === 200 ? 'text/csv' : 'text/plain' } });
  } });
  context.Blob = Blob;
  const csv = await ST.api.resultsCSV('range=30d&sort=ts&dir=desc');
  assert.equal(await csv.text(), 'time,node\n');
  assert.equal(requests[0].url.pathname, '/api/results/export.csv');
  assert.equal(requests[0].init.credentials, 'same-origin');
  status = 500;
  await assert.rejects(ST.api.resultsCSV('range=30d'));
});

function quietConsole(t) {
  const seen = [];
  const warn = console.warn, error = console.error;
  console.warn = (...args) => { seen.push(args.map(String).join(' ')); warn.apply(console, args); };
  console.error = (...args) => { seen.push(args.map(String).join(' ')); error.apply(console, args); };
  t.after(() => { console.warn = warn; console.error = error; });
  return seen;
}

test('an aborted request keeps its link when Chromium has no response status', async t => {
  const seen = quietConsole(t);
  const controller = new AbortController();
  let wireID = '';
  let fetches = 0;
  const records = [];
  const { ST } = runtime('http://center.test', {
    apiOnly: true,
    getRandomValues(bytes) {
      for (let i = 0; i < bytes.length; i++) bytes[i] = i + 1;
    },
    fetch: (_url, init) => new Promise((_resolve, reject) => {
      fetches++;
      wireID = init.headers.get('X-Request-ID') || '';
      const fail = () => reject(Object.assign(new Error('aborted'), { name: 'AbortError' }));
      if (init.signal.aborted) fail();
      else init.signal.addEventListener('abort', fail, { once: true });
    })
  });
  const pending = ST.api.request('/api/results?range=7d&token=secret-query', {
    signal: controller.signal, operation: 'Results', diagnose: record => records.push(record)
  });
  controller.abort();
  await assert.rejects(pending, { name: 'AbortError' });
  assert.equal(records.length, 1);
  assert.equal(records[0].operation, 'Results');
  assert.equal(records[0].reason, 'canceled');
  assert.equal(records[0].status, null);
  assert.equal(records[0].id, '0102030405060708090a0b0c0d0e0f10');
  assert.equal(wireID, records[0].id);
  assert.equal(records[0].id.includes('-'), false);
  assert.equal(Object.hasOwn(records[0], 'error'), false);
  assert.equal(JSON.stringify(records).includes('secret'), false);
  assert.equal(JSON.stringify(records).includes('range'), false);
  const early = new AbortController();
  early.abort();
  await assert.rejects(ST.api.request('/api/results?token=secret-query', {
    signal: early.signal, operation: 'Results', diagnose: record => records.push(record)
  }), { name: 'AbortError' });
  assert.equal(fetches, 1);
  assert.equal(records.length, 1);
  assert.equal(ST.api.trackedRequests, undefined);
  assert.equal(ST.api.retainFailure, undefined);
  assert.deepEqual(seen, []);
});

test('a tracked request without getRandomValues sends no id', async t => {
  const seen = quietConsole(t);
  let header = 'missing';
  const records = [];
  const { ST } = runtime('http://center.test', {
    apiOnly: true,
    crypto: { randomUUID: () => 'aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee' },
    fetch: (_url, init) => {
      header = init.headers.has('X-Request-ID') ? init.headers.get('X-Request-ID') : '';
      return Promise.reject(Object.assign(new Error('aborted'), { name: 'AbortError' }));
    }
  });
  await assert.rejects(ST.api.request('/api/results?token=secret-query', {
    operation: 'Results', diagnose: record => records.push(record)
  }), { name: 'AbortError' });
  assert.equal(header, '');
  assert.deepEqual(records, []);
  assert.equal(JSON.stringify(records).includes('secret'), false);
  assert.deepEqual(seen, []);
});

test('an ordinary request is not tracked', async t => {
  const seen = quietConsole(t);
  let header = 'missing';
  let draws = 0;
  let diagnosed = 0;
  const { ST } = runtime('http://center.test', {
    apiOnly: true,
    getRandomValues(bytes) { draws++; bytes.fill(9); },
    fetch: (_url, init) => {
      header = init.headers.has('X-Request-ID') ? init.headers.get('X-Request-ID') : '';
      return Response.json(envelope({}));
    }
  });
  await ST.api.request('/api/nodes');
  assert.equal(header, '');
  assert.equal(draws, 0);
  assert.equal(diagnosed, 0);
  await ST.api.request('/api/nodes', { operation: 'NotABootstrap', diagnose: () => { diagnosed++; } });
  await ST.api.request('/api/nodes', { diagnose: () => { diagnosed++; } });
  await ST.api.request('/api/nodes', { operation: 'toString', diagnose: () => { diagnosed++; } });
  await ST.api.request('/api/nodes', { operation: 'constructor', diagnose: () => { diagnosed++; } });
  assert.equal(header, '');
  assert.equal(draws, 0);
  assert.equal(diagnosed, 0);
  assert.deepEqual(seen, []);
});

test('an initiating HTTP failure is not replaced by a later abort', async t => {
  const seen = quietConsole(t);
  const controller = new AbortController();
  let release;
  const gate = new Promise(resolve => { release = resolve; });
  let wireID = '';
  let draws = 0;
  const records = [];
  const aborted = runtime('http://center.test', {
    apiOnly: true,
    getRandomValues(bytes) { draws++; bytes.fill(draws); },
    fetch: async (_url, init) => {
      wireID = init.headers.get('X-Request-ID') || '';
      await gate;
      controller.abort();
      return Response.json({ title: 'HTTP 500', status: 500, detail: 'token=secret' }, { status: 500 });
    }
  });
  const pending = aborted.ST.api.request('/api/nodes?token=secret', {
    signal: controller.signal, operation: 'Nodes', diagnose: record => records.push(record)
  });
  release();
  const canceled = await pending.then(() => { throw new Error('resolved'); }, caught => caught);
  assert.equal(canceled.name, 'AbortError');
  assert.equal(records.length, 1);
  assert.equal(records[0].operation, 'Nodes');
  assert.equal(records[0].reason, 'canceled');
  assert.equal(records[0].status, 500);
  assert.equal(records[0].id, wireID);
  assert.match(records[0].id, /^[0-9a-f]{32}$/);
  assert.notEqual(aborted.context.location.hash, '#/signin');

  const plainController = new AbortController();
  let plainRelease;
  const plainGate = new Promise(resolve => { plainRelease = resolve; });
  let plainHeader = 'missing';
  let plainDraws = 0;
  const plainRecords = [];
  const plain = runtime('http://center.test', {
    apiOnly: true,
    getRandomValues(bytes) { plainDraws++; bytes.fill(3); },
    fetch: async (_url, init) => {
      plainHeader = init.headers.has('X-Request-ID') ? init.headers.get('X-Request-ID') : '';
      await plainGate;
      plainController.abort();
      return Response.json({ title: 'HTTP 500', status: 500, detail: 'token=secret' }, { status: 500 });
    }
  });
  const plainPending = plain.ST.api.request('/api/nodes?token=secret', {
    signal: plainController.signal, diagnose: record => plainRecords.push(record)
  });
  plainRelease();
  const plainError = await plainPending.then(() => { throw new Error('resolved'); }, caught => caught);
  assert.equal(plainError.name, 'AbortError');
  assert.equal(plainHeader, '');
  assert.equal(plainDraws, 0);
  assert.deepEqual(plainRecords, []);
  assert.notEqual(plain.context.location.hash, '#/signin');

  const liveController = new AbortController();
  let liveWire = '';
  let liveAborted = false;
  const liveRecords = [];
  const live = runtime('http://center.test', {
    apiOnly: true,
    getRandomValues(bytes) { bytes.fill(4); },
    fetch: async (_url, init) => {
      liveWire = init.headers.get('X-Request-ID') || '';
      liveAborted = !!(init.signal && init.signal.aborted);
      return Response.json({ title: 'HTTP 500', status: 500, detail: 'token=secret' }, { status: 500 });
    }
  });
  const liveError = await live.ST.api.request('/api/nodes?token=secret', {
    signal: liveController.signal, operation: 'Nodes', diagnose: record => liveRecords.push(record)
  }).then(() => { throw new Error('resolved'); }, caught => caught);
  liveController.abort();
  assert.equal(liveAborted, false);
  assert.equal(liveError.status, 500);
  assert.notEqual(liveError.name, 'AbortError');
  assert.equal(liveRecords.length, 1);
  assert.equal(liveRecords[0].reason, 'http');
  assert.equal(liveRecords[0].status, 500);
  assert.equal(liveRecords[0].operation, 'Nodes');
  assert.equal(liveRecords[0].id, liveWire);
  assert.equal(draws, 1);
  assert.equal(JSON.stringify(records).includes('secret'), false);
  assert.equal(JSON.stringify(liveRecords).includes('secret'), false);
  assert.equal(Object.hasOwn(records[0], 'error'), false);
  assert.deepEqual(seen, []);
});

// Holds a CSRF token and a cached read, so a test can show the failed request touched neither.
async function primed(respond) {
  const calls = [];
  const { ST, context } = runtime('http://center.test', {
    apiOnly: true,
    getRandomValues(bytes) { bytes.fill(5); },
    fetch: async (url, init) => {
      calls.push({ path: url.pathname, csrf: init.headers.get('X-CSRF-Token') });
      if (url.pathname === '/api/auth/me') return Response.json(envelope({ csrfToken: 'kept' }));
      if (url.pathname === '/api/target') return respond();
      return Response.json(envelope({}));
    }
  });
  await ST.api.session();
  await ST.api.request('/api/kept', { cacheMs: 5000 });
  context.location.hash = '#/nodes';
  return { ST, context, calls };
}

async function failure(ST, options) {
  const records = [];
  const error = await ST.api.request('/api/target', {
    ...options, operation: 'Nodes', diagnose: record => records.push(record)
  }).then(() => { throw new Error('resolved'); }, caught => caught);
  return { error, records };
}

async function assertStateKept({ ST, context, calls }) {
  assert.equal(context.location.hash, '#/nodes');
  const before = calls.length;
  await ST.api.request('/api/kept', { cacheMs: 5000 });
  assert.equal(calls.length, before, 'the cached read survives');
  await ST.api.request('/api/probe', { method: 'POST' });
  assert.equal(calls.length, before + 1, 'the CSRF token is not fetched again');
  assert.equal(calls.at(-1).csrf, 'kept');
}

function assertOneRecord(records, reason, status) {
  assert.deepEqual(records.map(record => [record.reason, record.status]), [[reason, status]]);
}

for (const status of [204, 304]) {
  test(`an abort while a ${status} write response is handled cancels it without state changes`, async () => {
    const controller = new AbortController();
    // No await separates the two abort checks, so the status read is the only place to abort between them.
    const app = await primed(() => ({
      headers: new Headers(),
      get status() { controller.abort(); return status; }
    }));

    const { error, records } = await failure(app.ST, { method: 'DELETE', signal: controller.signal });

    assert.equal(error, controller.signal.reason);
    assert.equal(error.name, 'AbortError');
    assertOneRecord(records, 'canceled', status);
    await assertStateKept(app);
  });
}

test('an abort during response.json() rethrows the signal reason without state changes', async () => {
  const controller = new AbortController();
  const reason = new Error('left the page');
  const app = await primed(() => ({
    status: 200, ok: true, headers: new Headers(),
    json: async () => { controller.abort(reason); throw new SyntaxError('truncated'); }
  }));

  const { error, records } = await failure(app.ST, { method: 'DELETE', signal: controller.signal });

  assert.equal(error, reason);
  assertOneRecord(records, 'canceled', 200);
  await assertStateKept(app);
});

test('an AbortError from response.json() without an aborted signal is rethrown unchanged', async () => {
  const original = Object.assign(new Error('body stream aborted'), { name: 'AbortError' });
  const app = await primed(() => ({
    status: 200, ok: true, headers: new Headers(),
    json: async () => { throw original; }
  }));

  const { error, records } = await failure(app.ST, { method: 'DELETE' });

  assert.equal(error, original);
  assertOneRecord(records, 'canceled', 200);
  await assertStateKept(app);
});

test('malformed JSON on an HTTP error keeps the status and is classified as an HTTP failure', async () => {
  const app = await primed(() => new Response('broken', { status: 502 }));

  const { error, records } = await failure(app.ST, { method: 'DELETE' });

  assert.equal(error.status, 502);
  assert.notEqual(error.name, 'AbortError');
  assert.match(error.message, /invalid JSON/);
  assertOneRecord(records, 'http', 502);
  await assertStateKept(app);
});

test('an abort after JSON is parsed cancels the write without state changes', async () => {
  const controller = new AbortController();
  const app = await primed(() => ({
    status: 200, ok: true, headers: new Headers(),
    json: async () => { controller.abort(); return envelope({}); }
  }));

  const { error, records } = await failure(app.ST, { method: 'DELETE', signal: controller.signal });

  assert.equal(error, controller.signal.reason);
  assert.equal(error.name, 'AbortError');
  assertOneRecord(records, 'canceled', 200);
  await assertStateKept(app);
});
