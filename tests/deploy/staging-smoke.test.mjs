import test from 'node:test';
import assert from 'node:assert/strict';
import { smoke, SmokeError } from '../../scripts/staging-smoke.mjs';

const commandId = '00000000-0000-4000-8000-000000000001';
const resultId = '00000000-0000-4000-8000-000000000002';
const startTime = 1_000_000;
const iso = (ms) => new Date(ms).toISOString();
const freshResult = { id: resultId, ts: iso(startTime + 1), status: 'ok', manual: true };

function server({ progress = () => ({ status: 'succeeded', resultId }), result = freshResult, listStatus = 'ok', health = 204, csrf = 'c1', nodes = [{ id: 7, status: 'online' }], loginStatus = 200, runStatus = () => 202 } = {}) {
  let time = startTime;
  let commandPolls = 0;
  let nodeId;
  const seen = [];
  let signedIn = false;
  const reply = (status, body = {}, cookies = []) => ({ status, headers: { getSetCookie: () => cookies }, json: async () => body });
  const fetchImpl = async (url, init = {}) => {
    const path = new URL(url).pathname + new URL(url).search;
    seen.push({ path, method: init.method ?? 'GET', headers: init.headers });
    if (path === '/healthz') return reply(health);
    if (path === '/readyz') return reply(204);
    if (path === '/api/v1/auth/me') {
      const signed = signedIn;
      return reply(signed ? 200 : 401, { data: csrf ? { csrfToken: signed ? 'c2' : csrf } : {} }, signed ? [] : ['sid=abc; Path=/']);
    }
    if (path === '/api/v1/auth/login') { signedIn = loginStatus === 200; return reply(loginStatus, {}, ['sid=def; Path=/']); }
    if (path.startsWith('/api/v1/nodes?')) return reply(200, { data: nodes });
    if (path.endsWith('/run')) {
      const status = runStatus(path);
      if (status === 202) {
        nodeId = Number(path.split('/')[4]);
        return reply(status, { data: { id: commandId, nodeId, type: 'run_now', status: 'pending' } });
      }
      return reply(status);
    }
    if (path === `/api/v1/nodes/${nodeId}/commands/${commandId}`) {
      return reply(200, { data: { id: commandId, nodeId, type: 'run_now', ...progress(++commandPolls) } });
    }
    if (path === `/api/v1/results/${resultId}`) return reply(200, { data: { nodeId, ...result } });
    if (path.startsWith('/api/v1/results?')) {
      // A newer successful result for the same node belongs to an unrelated measurement.
      return reply(200, { data: [{ id: 'unrelated', ts: new Date(time + 1).toISOString(), status: listStatus }] });
    }
    return reply(404);
  };
  return { fetchImpl, seen, now: () => time, polls: () => commandPolls, sleep: async (ms) => { time += ms; } };
}
const base = { baseUrl: 'http://x', email: 'o@x', password: 'secret', timeoutMs: 10_000 };

test('AC3 a healthy center with a completing measurement passes and the sign-in carries the CSRF token and the origin', async () => {
  const s = server();
  const out = await smoke({ ...base, ...s });
  assert.deepEqual(out, { node: 7, result: resultId });
  const login = s.seen.find((x) => x.path === '/api/v1/auth/login');
  assert.equal(login.headers['x-csrf-token'], 'c1');
  assert.equal(login.headers.origin, 'http://x');
  assert.match(login.headers.cookie, /sid=abc/);
  const run = s.seen.find((x) => x.path.endsWith('/run'));
  assert.equal(run.headers['x-csrf-token'], 'c2', 'the run uses the CSRF token of the signed-in session');
});

test('a busy node is skipped and the first node that accepts the run is measured', async () => {
  const s = server({ nodes: [{ id: 1, status: 'online' }, { id: 2, status: 'online' }], runStatus: (path) => (path.includes('/nodes/1/') ? 409 : 202) });
  const out = await smoke({ ...base, ...s });
  assert.equal(out.node, 2);
  assert.ok(s.seen.some((x) => x.path === `/api/v1/nodes/2/commands/${commandId}`));
  assert.ok(s.seen.some((x) => x.path === `/api/v1/results/${resultId}`));
  assert.ok(!s.seen.some((x) => x.path.startsWith('/api/v1/results?')));
});

test('when every node is busy the smoke fails', async () => {
  await assert.rejects(smoke({ ...base, ...server({ runStatus: () => 409 }) }), /every node is busy/);
});

test('a refused run that is not a conflict fails the smoke', async () => {
  await assert.rejects(smoke({ ...base, ...server({ runStatus: () => 500 }) }), /run: HTTP 500/);
});

test('a failing health check fails the smoke', async () => {
  await assert.rejects(smoke({ ...base, ...server({ health: 503 }) }), (e) => e instanceof SmokeError && /health: HTTP 503/.test(e.message));
});

test('a session without a CSRF token fails the smoke', async () => {
  await assert.rejects(smoke({ ...base, ...server({ csrf: '' }) }), /no CSRF token/);
});

test('a refused sign-in fails the smoke and never prints the password', async () => {
  await assert.rejects(smoke({ ...base, ...server({ loginStatus: 401 }) }), (e) => /sign in: HTTP 401/.test(e.message) && !e.message.includes('secret'));
});

test('a center without an online node fails the smoke', async () => {
  await assert.rejects(smoke({ ...base, ...server({ nodes: [] }) }), /none online/);
  await assert.rejects(smoke({ ...base, ...server({ nodes: [{ id: 3, status: 'offline' }] }) }), /none online/);
});

test('an offline node is never asked to run', async () => {
  const s = server({ nodes: [{ id: 1, status: 'offline' }, { id: 2, status: 'online' }] });
  await smoke({ ...base, ...s });
  assert.ok(!s.seen.some((x) => x.path.includes('/nodes/1/run')));
});

test('AC1 provider rate limit exits on the first terminal poll with a matching failed result', async () => {
  let observedAt;
  const s = server({
    listStatus: 'failed',
    progress: (poll) => {
      if (poll === 1) return { status: 'running', phase: 'testing', pct: 20 };
      observedAt = s.now();
      return { status: 'failed', phase: 'done', resultId, error: 'speedtest: rate_limited' };
    },
    result: { id: resultId, ts: iso(startTime + 3000), status: 'failed', failureClass: 'rate_limited', manual: true },
  });
  await assert.rejects(smoke({ ...base, ...s }), /provider rate limited.*2 polls.*3000 ms/);
  assert.equal(s.polls(), 2);
  assert.ok(!s.seen.some((request) => request.path.startsWith('/api/v1/results')));
  assert.equal(observedAt, startTime + 3000);
  assert.equal(s.now(), observedAt);
});

test('AC2 backoff, rejection and other terminal errors have distinct sanitized diagnostics', async () => {
  const cases = [
    [{ phase: 'rate limited' }, /provider rate limited/],
    [{ phase: 'done', error: 'result rejected by center' }, /result rejected by center/],
    [{ phase: 'done', error: 'secret engine output' }, /measurement failed/],
  ];
  for (const [terminal, message] of cases) {
    const s = server({ progress: () => ({ status: 'failed', ...terminal }) });
    await assert.rejects(smoke({ ...base, ...s }), (error) =>
      message.test(error.message) && /1 poll.*0 ms/.test(error.message) && !error.message.includes('secret'));
    assert.equal(s.now(), startTime);
  }
});

test('AC2 undelivered, unstarted and started commands time out independently', async () => {
  const cases = [
    [{ status: 'pending' }, /command delivery was not acknowledged/],
    [{ status: 'running', phase: 'waiting', pct: 0 }, /measurement did not start/],
    [{ status: 'running', phase: 'reporting', pct: 80 }, /measurement did not complete/],
  ];
  for (const [progress, message] of cases) {
    const s = server({ progress: () => progress });
    await assert.rejects(smoke({ ...base, ...s, timeoutMs: 9000 }), (error) =>
      message.test(error.message) && /3 polls.*9000 ms/.test(error.message));
    assert.equal(s.now(), startTime + 9000);
  }
});

test('AC3 a result must match the terminal command and be a successful manual measurement', async () => {
  assert.deepEqual(await smoke({ ...base, ...server() }), { node: 7, result: resultId }, 'the unchanged fixture passes');
  const results = [
    [{ id: 'old' }, /result did not match the accepted manual command/],
    [{ nodeId: 8 }, /result did not match the accepted manual command/],
    [{ manual: false }, /result did not match the accepted manual command/],
    [{ status: 'failed' }, /result did not complete successfully/],
  ];
  for (const [changes, message] of results) {
    await assert.rejects(smoke({ ...base, ...server({ result: { ...freshResult, ...changes } }) }), message);
  }
  const commands = [
    [() => ({ status: 'succeeded' }), /completed command has no result ID/],
    [() => ({ status: 'succeeded', resultId: 'invalid' }), /completed command has an invalid result ID/],
    [() => ({ id: 'unrelated', status: 'succeeded', resultId }), /command did not match the accepted run/],
  ];
  for (const [progress, message] of commands) {
    await assert.rejects(smoke({ ...base, ...server({ progress }) }), message);
  }
});

test('AC3 a linked same-node manual ok result must not predate the accepted command', async () => {
  // Every case keeps id, nodeId, manual and status valid, so only the timestamp decides.
  const outcome = (ts) => smoke({ ...base, ...server({ result: { ...freshResult, ts } }) });
  for (const ts of [iso(startTime - 1), '1970-01-01T00:16:39.999999999Z', iso(startTime - 60_000)]) {
    await assert.rejects(outcome(ts), (error) =>
      error.message.includes('result predates the accepted command') && !error.message.includes(ts));
  }
  for (const ts of [undefined, null, startTime, '', 'yesterday', '1970-13-01T00:00:00Z', '1970-02-30T00:00:00Z', '1970-01-01T00:16:40', '1970-01-01T00:16:40+00:00']) {
    await assert.rejects(outcome(ts), (error) =>
      error.message.includes('result has no valid timestamp') && !error.message.includes('yesterday'));
  }
  for (const ts of [iso(startTime), '1970-01-01T00:16:40Z', '1970-01-01T00:16:40.000000001Z', iso(startTime + 1), iso(startTime + 60_000)]) {
    assert.deepEqual(await outcome(ts), { node: 7, result: resultId }, `ts ${ts} is not older than the run`);
  }
});

test('a signed-in session without a CSRF token fails the smoke', async () => {
  const s = server();
  const original = s.fetchImpl;
  s.fetchImpl = async (url, init) => {
    const response = await original(url, init);
    if (new URL(url).pathname === '/api/v1/auth/me' && /sid=def/.test(init.headers.cookie)) response.json = async () => ({ data: {} });
    return response;
  };
  await assert.rejects(smoke({ ...base, ...s }), /signed-in session: no CSRF token/);
});

// Adds a fixed latency to each command progress response and records every sleep.
function timed(s, latencyMs) {
  let lag = 0;
  const sleeps = [];
  return {
    ...s,
    sleeps,
    now: () => s.now() + lag,
    sleep: async (ms) => { sleeps.push(ms); await s.sleep(ms); },
    fetchImpl: async (url, init) => {
      const response = await s.fetchImpl(url, init);
      if (new URL(url).pathname.includes('/commands/')) lag += latencyMs(s.polls());
      return response;
    },
  };
}

test('AC1 a timeout that is not a finite positive number of milliseconds fails with a config diagnostic before any request', async () => {
  for (const timeoutMs of [0, -0, -1, Number.NaN, Number.POSITIVE_INFINITY, Number.NEGATIVE_INFINITY]) {
    const s = server();
    await assert.rejects(smoke({ ...base, ...s, timeoutMs }), (error) =>
      error instanceof SmokeError && error.message === 'config: timeoutMs must be a finite positive number of milliseconds');
    assert.equal(s.seen.length, 0, `timeout ${timeoutMs} made no request`);
  }
});

test('AC2 a pending command at zero latency ends exactly at a 10000 ms deadline after 4 polls', async () => {
  const s = timed(server({ progress: () => ({ status: 'pending' }) }), () => 0);
  await assert.rejects(smoke({ ...base, ...s, timeoutMs: 10_000 }), (error) =>
    /command delivery was not acknowledged.*4 polls.*10000 ms/.test(error.message));
  assert.equal(s.polls(), 4);
  assert.equal(s.now(), startTime + 10_000);
  assert.deepEqual(s.sleeps, [3000, 3000, 3000, 1000]);
});

test('AC2 a pending response that arrives after the deadline adds no sleep and no poll', async () => {
  const s = timed(server({ progress: () => ({ status: 'pending' }) }), (poll) => (poll === 4 ? 1500 : 0));
  await assert.rejects(smoke({ ...base, ...s, timeoutMs: 10_000 }), (error) =>
    /command delivery was not acknowledged.*4 polls.*10500 ms/.test(error.message));
  assert.equal(s.polls(), 4);
  assert.equal(s.now(), startTime + 10_500);
  assert.deepEqual(s.sleeps, [3000, 3000, 3000]);
});

test('AC3 a pending command polls exactly 100 times in 300000 ms at zero and 1 ms latency per pending response', async () => {
  for (const latency of [0, 1]) {
    const s = timed(server({ progress: () => ({ status: 'pending' }) }), () => latency);
    await assert.rejects(smoke({ ...base, ...s, timeoutMs: 300_000 }), (error) =>
      /command delivery was not acknowledged.*100 polls.*300000 ms/.test(error.message));
    assert.equal(s.polls(), 100, `${latency} ms latency`);
    assert.equal(s.now(), startTime + 300_000, `${latency} ms latency`);
  }
});
