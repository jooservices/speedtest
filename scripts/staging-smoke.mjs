// Proof that a deployed staging center runs the project: it answers, the owner can sign in and one measurement completes.
// Usage: SMOKE_URL=http://127.0.0.1:18090 SMOKE_EMAIL=... SMOKE_PASSWORD=... node scripts/staging-smoke.mjs
// Exit 0 only when every check passed. The password is read from the environment and is never printed.
import { randomUUID } from 'node:crypto';
import { pathToFileURL } from 'node:url';

const API = '/api/v1';
const POLL_MS = 3000;
const UUID = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;
// A result's ts is an RFC 3339 UTC Timestamp (openapi Timestamp, pattern Z$), with up to nanosecond fractions.
const TIMESTAMP = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?Z$/;

// Epoch milliseconds truncated to whole milliseconds, so the value is >= started exactly when ts is; NaN when invalid.
function resultTime(ts) {
  const match = typeof ts === 'string' ? TIMESTAMP.exec(ts) : null;
  if (!match) return Number.NaN;
  const ms = Date.parse(`${match[1]}.${(match[2] ?? '').padEnd(3, '0').slice(0, 3)}Z`);
  return Number.isFinite(ms) && new Date(ms).toISOString().startsWith(match[1]) ? ms : Number.NaN;
}

export class SmokeError extends Error {}

function jarOf(response, jar) {
  for (const line of response.headers.getSetCookie?.() ?? []) {
    const [name, value] = line.split(';')[0].split('=');
    jar.set(name, value);
  }
}

const cookieHeader = (jar) => [...jar].map(([k, v]) => `${k}=${v}`).join('; ');

async function expect(response, ok, what) {
  if (!ok.includes(response.status)) throw new SmokeError(`${what}: HTTP ${response.status}`);
  return response;
}

async function pollMeasurement({ call, nodeId, commandId, started, timeoutMs, now, sleep }) {
  const commandPath = `${API}/nodes/${encodeURIComponent(nodeId)}/commands/${encodeURIComponent(commandId)}`;
  let polls = 0;
  let delivered = false;
  let measuring = false;
  const failure = (reason) => new SmokeError(`measurement: ${reason} (command ${commandId}, ${polls} ${polls === 1 ? 'poll' : 'polls'}, ${now() - started} ms)`);

  while (now() - started < timeoutMs) {
    polls++;
    const response = await expect(await call(commandPath), [200], 'command progress');
    const command = (await response.json()).data;
    if (command?.id !== commandId || command.nodeId !== nodeId || command.type !== 'run_now') {
      throw failure('command did not match the accepted run');
    }

    if (command.status === 'succeeded' || command.status === 'failed') {
      return terminalMeasurement(call, command, failure, started);
    }
    if (command.status === 'running') {
      delivered = true;
      // The agent sets 20% on entering testing and 80% while reporting its result.
      measuring ||= command.pct >= 20;
    } else if (command.status !== 'pending') {
      throw failure('unknown command status');
    }
    await sleepBeforeNextPoll(sleep, timeoutMs - (now() - started));
  }

  if (!delivered) throw failure('command delivery was not acknowledged before the deadline');
  if (!measuring) throw failure('measurement did not start before the deadline');
  throw failure('measurement did not complete before the deadline');
}

// The last sleep ends exactly at the deadline, and a response that arrives after it adds no sleep and no poll.
async function sleepBeforeNextPoll(sleep, remainingMs) {
  if (remainingMs > 0) await sleep(Math.min(POLL_MS, remainingMs));
}

async function terminalMeasurement(call, command, failure, started) {
  if (command.status === 'failed') {
    // A terminal ack carries the normalized engine error, or the agent's backoff phase.
    if (command.phase === 'rate limited' || command.error === 'speedtest: rate_limited') {
      throw failure('provider rate limited');
    }
    if (command.error === 'result rejected by center') throw failure('result rejected by center');
    throw failure('measurement failed');
  }
  if (!command.resultId) throw failure('completed command has no result ID');
  if (typeof command.resultId !== 'string' || !UUID.test(command.resultId)) {
    throw failure('completed command has an invalid result ID');
  }

  const response = await call(`${API}/results/${encodeURIComponent(command.resultId)}`);
  if (response.status !== 200) throw failure(`result lookup returned HTTP ${response.status}`);
  const result = (await response.json()).data;
  if (result?.id !== command.resultId || result.nodeId !== command.nodeId || result.manual !== true) {
    throw failure('result did not match the accepted manual command');
  }
  // The linked ID alone does not prove freshness: an earlier manual result could carry it, so it must not predate the run.
  const measuredAt = resultTime(result.ts);
  if (Number.isNaN(measuredAt)) throw failure('result has no valid timestamp');
  if (measuredAt < started) throw failure('result predates the accepted command');
  if (result.status !== 'ok') throw failure('result did not complete successfully');
  return { node: command.nodeId, result: result.id };
}

// The deadline must be a finite positive number of milliseconds, checked before any request is made.
function assertTimeout(timeoutMs) {
  if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) {
    throw new SmokeError('config: timeoutMs must be a finite positive number of milliseconds');
  }
}

export async function smoke({ baseUrl, email, password, timeoutMs, fetchImpl = fetch, now = Date.now, sleep = (ms) => new Promise((r) => setTimeout(r, ms)) }) {
  assertTimeout(timeoutMs);
  const jar = new Map();
  const call = async (path, init = {}) => {
    const response = await fetchImpl(baseUrl + path, { ...init, headers: { cookie: cookieHeader(jar), ...(init.headers ?? {}) } });
    jarOf(response, jar);
    return response;
  };
  await expect(await call('/healthz'), [200, 204], 'health');
  await expect(await call('/readyz'), [200, 204], 'ready');
  const me = await expect(await call(`${API}/auth/me`), [200, 401], 'session');
  const csrf = (await me.json()).data?.csrfToken;
  if (!csrf) throw new SmokeError('session: no CSRF token');
  const loginHeaders = { 'content-type': 'application/json', 'x-csrf-token': csrf, origin: baseUrl };
  await expect(await call(`${API}/auth/login`, { method: 'POST', headers: loginHeaders, body: JSON.stringify({ email, password }) }), [200], 'sign in');
  // Signing in rotates the session and the CSRF token, so the token of the signed-in session is read again.
  const signedIn = await expect(await call(`${API}/auth/me`), [200], 'signed-in session');
  const csrfAfter = (await signedIn.json()).data?.csrfToken;
  if (!csrfAfter) throw new SmokeError('signed-in session: no CSRF token');
  const headers = { 'content-type': 'application/json', 'x-csrf-token': csrfAfter, origin: baseUrl };
  const nodes = await (await expect(await call(`${API}/nodes?page=1&size=100`), [200], 'nodes')).json();
  const online = (nodes.data ?? []).filter((n) => n.status === 'online');
  if (!online.length) throw new SmokeError('nodes: none online');
  // A node that is busy answers 409 and its measurement would not be ours, so the first node that accepts the run is used.
  const started = now();
  const requestId = randomUUID();
  for (const candidate of online) {
    const run = await call(`${API}/nodes/${encodeURIComponent(candidate.id)}/run`, {
      method: 'POST', headers: { ...headers, 'idempotency-key': `smoke-${requestId}-${candidate.id}` },
    });
    if (run.status === 409) continue;
    if (run.status !== 202) throw new SmokeError(`run: HTTP ${run.status}`);
    const command = (await run.json()).data;
    if (typeof command?.id !== 'string' || !UUID.test(command.id) ||
        command.nodeId !== candidate.id || command.type !== 'run_now') {
      throw new SmokeError('run: invalid accepted command');
    }
    return pollMeasurement({ call, nodeId: candidate.id, commandId: command.id, started, timeoutMs, now, sleep });
  }
  throw new SmokeError('run: every node is busy');
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? '').href) {
  const { SMOKE_URL, SMOKE_EMAIL, SMOKE_PASSWORD, SMOKE_TIMEOUT_S = '300' } = process.env;
  if (!SMOKE_URL || !SMOKE_EMAIL || !SMOKE_PASSWORD) {
    console.error('smoke: SMOKE_URL, SMOKE_EMAIL and SMOKE_PASSWORD are required');
    process.exit(2);
  }
  smoke({ baseUrl: SMOKE_URL, email: SMOKE_EMAIL, password: SMOKE_PASSWORD, timeoutMs: Number(SMOKE_TIMEOUT_S) * 1000 })
    .then((out) => console.log(`smoke: ok (node ${out.node}, result ${out.result})`))
    .catch((error) => { console.error(`smoke: FAILED: ${error.message}`); process.exit(1); });
}
