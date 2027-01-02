import { test } from 'node:test';
import assert from 'node:assert/strict';
import { runtime } from './runtime.mjs';
import { startServer, envelope, problem } from '../ui-fixtures/server.mjs';

async function setup(t) {
  const server = await startServer(); t.after(server.close);
  return { ...server, ...runtime(server.origin) };
}
test('real store loads contract data, RFC timestamps, server details and null/zero measurements', async t => {
  const { ST, data, storage } = await setup(t);
  assert.equal(ST.demo, false); assert.equal(ST.nodes().length, 0); assert.equal(ST.rules().length, 0);
  assert.equal(ST.geo('203.0.113.9'), null);
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.node(data.node.id).createdAt, Date.parse(data.node.createdAt));
  const result = ST.results()[0];
  assert.equal(result.ts, Date.parse(data.result.ts)); assert.equal(result.ping, 0); assert.equal(result.jitter, null);
  assert.equal(ST.latest(data.node.id).id, data.result.id);
  assert.equal(ST.server(1).name, 'Fixture server');
  assert.equal(ST.ipHistory(data.node.id).ips[0].first, result.ts);
  assert.equal(ST.events().length, 0); ST.recomputeEvents();
  assert.equal(ST.settings().geoKey, ''); assert.equal(ST.settings().enrollToken, '');
  ST.persist(); ST.resetDemo(); assert.equal(storage.size, 0);
});
test('empty responses produce a ready empty store; failures expose retry state without demo fallback', async t => {
  const { ST, control } = await setup(t);
  control.status = 500;
  await ST.load(); assert.equal(ST.remote.status, 'error'); assert.equal(ST.nodes().length, 0);
  control.status = 0; control.empty = true;
  await ST.load(); assert.equal(ST.remote.status, 'ready'); assert.equal(ST.results().length, 0);
});
test('anonymous sessions redirect without querying protected data', async t => {
  const { ST, context, control } = await setup(t); control.session = false;
  await ST.load();
  assert.equal(context.location.hash, '#/signin'); assert.equal(ST.remote.status, 'error');
  assert.equal(control.requests.length, 1);
});
test('superseded and cancelled loads cannot overwrite the current snapshot', async t => {
  const { ST, control } = await setup(t);
  control.delay = 50;
  const first = ST.load(); const second = ST.load(); await Promise.all([first, second]);
  assert.equal(ST.remote.status, 'ready');
  const third = ST.load(); ST.cancelLoad(); await third;
  assert.equal(ST.remote.status, 'idle');
});
test('ISP plans resolve the assigned plan once per ISP and a failed plan read falls back to no plan', async t => {
  const { ST, data, control } = await setup(t);
  const ispId = data.isp.id, plansPath = `/api/isps/${ispId}/plans`;
  assert.equal(ST.nodePlan(null), null);
  data.node.ispPlanId = 'plan-a'; data.node.isp = { id: ispId, name: data.isp.name };
  assert.equal(ST.nodePlan(data.node), null);
  const plans = [{ id: 'plan-b', ispId, name: 'Other plan' }, { id: 'plan-a', ispId: 'other-isp', name: 'Foreign plan' }, { id: 'plan-a', ispId: null, name: 'Fixture plan' }];
  const request = ST.api.request;
  ST.api.request = (path, options) => request.call(ST.api, path, options).then(response => path === plansPath ? { ...response, data: plans } : response);
  const list = ST.api.list;
  ST.api.list = (path, options) => list.call(ST.api, path, options).then(rows => path === '/api/nodes'
    ? [...rows, { ...rows[0], id: 'node-same-isp', ispPlanId: 'plan-b' }, { ...rows[0], id: 'node-unassigned', ispPlanId: null }] : rows);
  assert.equal(JSON.stringify(await ST.listISPPlans(ispId)), JSON.stringify(plans));
  const planReads = () => control.requests.filter(r => r.path === plansPath).length;
  assert.equal(planReads(), 1);
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(planReads(), 2, 'one plan read per ISP per snapshot');
  assert.equal(ST.nodePlan(ST.node(data.node.id)).name, 'Fixture plan');
  assert.equal(ST.nodePlan(ST.node('node-same-isp')).id, 'plan-b');
  assert.equal(ST.nodePlan(ST.node('node-unassigned')), null);
  assert.equal(ST.nodePlan({ ...ST.node(data.node.id), isp: null }), null);
  control.failPaths.add(plansPath);
  await assert.rejects(ST.listISPPlans(ispId), error => error.status === 500);
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.nodes().length, 3);
  assert.equal(ST.nodePlan(ST.node(data.node.id)), null);
  assert.equal(ST.nodePlan(ST.node('node-same-isp')), null);
  assert.ok(control.responses.some(r => r.path === plansPath && r.status === 500));
  control.failPaths.delete(plansPath);
  await ST.load();
  assert.equal(ST.nodePlan(ST.node(data.node.id)).name, 'Fixture plan');
});
test('a stale plan read cannot override the plans of a later refresh', async t => {
  const { ST, data, control } = await setup(t);
  const ispId = data.isp.id, plansPath = `/api/isps/${ispId}/plans`;
  data.node.ispPlanId = 'plan-a'; data.node.isp = { id: ispId, name: data.isp.name };
  const stale = [{ id: 'plan-a', ispId, name: 'Stale plan' }], fresh = [{ id: 'plan-a', ispId, name: 'Fresh plan' }];
  let release, reached, calls = 0;
  const held = new Promise(resolve => { release = resolve; }), started = new Promise(resolve => { reached = resolve; });
  const request = ST.api.request;
  ST.api.request = (path, options) => {
    if (path !== plansPath) return request.call(ST.api, path, options);
    calls++;
    if (calls === 1) { reached(); return held.then(() => ({ data: stale })); }
    return request.call(ST.api, path, options).then(response => ({ ...response, data: fresh }));
  };
  const first = ST.load(); await started;
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.nodePlan(ST.node(data.node.id)).name, 'Fresh plan');
  release(); await first;
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.nodePlan(ST.node(data.node.id)).name, 'Fresh plan');
  assert.equal(calls, 2);
  assert.equal(control.requests.filter(r => r.path === plansPath).length, 1);
});
test('demo mode seeds and persists locally without making API calls', () => {
  const { ST, storage } = runtime('http://localhost', { demo: true, fetch: () => { throw Error('demo fetched API'); } });
  assert.equal(ST.nodes().length, 5); assert.ok(ST.results().length > 5000);
  ST.updateNode('n1', { name: 'Local demo' });
  assert.equal(ST.node('n1').name, 'Local demo'); assert.ok(storage.has('st.demo.v1'));
});
test('demo informational alerts resolve and acknowledge on record and can be reopened', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const seededInfo = ST.events().find(event => event.severity === 'info');
  assert.ok(seededInfo);
  assert.equal(seededInfo.resolvedAt, seededInfo.ts); assert.equal(seededInfo.acked, true);
  const reopenedID = seededInfo.id;
  ST.ack(reopenedID, false); ST.recomputeEvents();
  assert.equal(ST.events().find(event => event.id === reopenedID).acked, false, 'the Reopen action overrides the informational default');
});
test('demo bandwidth budgets survive reload and reset with the rest of demo state', () => {
  const first = runtime('http://localhost', { demo: true });
  const budget = { scopeKey: 'global', monthlyBytes: 4096, action: 'pause', widenMultiplier: 2 };
  first.ST.setDemoBandwidthBudgets([budget]);
  assert.equal(JSON.stringify(first.ST.demoBandwidthBudgets()), JSON.stringify([budget]));
  const reloaded = runtime('http://localhost', { demo: true, storage: first.storage });
  assert.equal(JSON.stringify(reloaded.ST.demoBandwidthBudgets()), JSON.stringify([budget]));
  reloaded.ST.resetDemo();
  const reset = runtime('http://localhost', { demo: true, storage: first.storage });
  assert.equal(JSON.stringify(reset.ST.demoBandwidthBudgets()), '[]');
});
test('percentiles and week changes use interpolated values and preserve undefined cases', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const summary = ST.stats.summary([10, 20, 30, 40, 50]);
  assert.equal(summary.p50, 30); assert.equal(summary.median, summary.p50);
  assert.equal(summary.p95, 48); assert.equal(summary.p99, 49.6);
  assert.equal(ST.stats.summary([]).p50, null); assert.equal(ST.stats.summary([]).p99, null);
  assert.equal(ST.stats.summary([7]).p50, 7); assert.equal(ST.stats.summary([7]).p99, 7);
  assert.equal(ST.stats.weekChange(120, 100), 20);
  assert.equal(ST.stats.weekChange(100, 0), null); assert.equal(ST.stats.weekChange(null, 100), null);
});
test('effective ISP prefers the trimmed engine value and falls back to cached IP organisation', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  assert.equal(ST.stats.effectiveISP({ engineISP: '  Engine ISP  ', ip: '203.0.113.9' }), 'Engine ISP');
  assert.equal(ST.stats.effectiveISP({ engineISP: ' ', ip: '203.0.113.9' }), 'Viettel Group');
  assert.equal(ST.stats.effectiveISP({ ip: '192.0.2.99' }), 'VNPT Corp');
  assert.equal(ST.stats.effectiveISP({ status: 'failed', failureClass: 'rate_limited', ip: null }), null);
  assert.equal(ST.stats.effectiveISP({ ip: '203.0.114.9' }), null);
  const filtered = ST.results({ nodeIds: ['n1'], isp: 'viettel group' });
  assert.ok(filtered.length > 0);
  assert.ok(filtered.every(result => ST.stats.effectiveISP(result).toLowerCase() === 'viettel group'));
  assert.equal(ST.results({ nodeIds: ['n1'], isp: 'unknown isp' }).length, 0);
});
test('demo IP marks compare known results within one engine across nulls and range edges', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const interleaved = [
    { id: 'a', ts: 1, engine: 'ookla', ip: '203.0.113.1' },
    { id: 'b', ts: 2, engine: 'librespeed', ip: '203.0.113.2' },
    { id: 'c', ts: 3, engine: 'ookla', ip: '203.0.113.1' },
    { id: 'd', ts: 4, engine: 'ookla', ip: '203.0.113.1' },
    { id: 'e', ts: 5, engine: 'librespeed', ip: '203.0.113.2' },
    { id: 'f', ts: 6, engine: 'ookla', ip: '203.0.113.2' },
  ];
  const interleavedChanges = Array.from(ST.stats.ipChanges(interleaved, 'ookla', 0, 7), change => [change.from, change.result.ip]);
  assert.equal(JSON.stringify(interleavedChanges), JSON.stringify([['203.0.113.1', '203.0.113.2']]));
  const boundaryAndNull = [
    { id: 'before', ts: 0, engine: 'ookla', ip: '203.0.113.3' },
    { id: 'start', ts: 1, engine: 'ookla', ip: '203.0.113.4' },
    { id: 'null', ts: 2, engine: 'ookla', ip: null },
    { id: 'after-null', ts: 3, engine: 'ookla', ip: '203.0.113.5' },
    { id: 'end', ts: 5, engine: 'ookla', ip: '203.0.113.6' },
  ];
  const boundaryChanges = Array.from(ST.stats.ipChanges(boundaryAndNull, 'ookla', 1, 5), change => [change.result.id, change.from, change.result.ip]);
  assert.equal(JSON.stringify(boundaryChanges), JSON.stringify([
    ['start', '203.0.113.3', '203.0.113.4'],
    ['after-null', '203.0.113.4', '203.0.113.5'],
  ]));
});
test('engine selector updates the selected engine and refreshes demo data', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  let refreshes = 0;
  ST.ui = { field: (label, control) => ({ label, control }), select: (options, value, onChange) => ({ options, value, onChange }) };
  ST.refresh = () => { refreshes++; };
  const field = ST.engineSelector();
  field.control.onChange('librespeed');
  assert.equal(field.label, 'Engine');
  assert.equal(field.control.options.map(e => e.value + '/' + e.label).join(','), '/Primary engine,ookla/Ookla,librespeed/LibreSpeed');
  assert.equal(ST.selectedEngine, 'librespeed');
  assert.equal(ST.engineQuery(), '&engine=librespeed');
  assert.equal(refreshes, 1);
});
test('engine schedules use the primary engine for legacy nodes', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const [schedule] = ST.engineSchedules({ interval: 60, enabled: true });
  assert.equal(schedule.engine, 'ookla'); assert.equal(schedule.interval, 60);
  assert.equal(schedule.offset, 0); assert.equal(schedule.enabled, true);
});
test('AC1 switching to LibreSpeed refreshes the primary engine and only submits the selected row', async t => {
  const { ST, data, control } = await setup(t);
  data.node.primaryEngine = 'ookla';
  await ST.load();
  data.node.primaryEngine = 'librespeed';
  data.schedules.nodes[0].engine = 'librespeed';
  const row = { engine: 'librespeed', interval: 30, offset: 0, enabled: true };
  await ST.saveEngineSchedules(data.node.id, [row]);
  const request = control.requests.find(r => r.method === 'PUT');
  assert.deepEqual(request.body, { engines: [row] });
  assert.equal(ST.node(data.node.id).primaryEngine, 'librespeed');
  assert.equal(ST.engineSchedules(data.node)[0].engine, 'librespeed');
});
test('remote engine schedules are filtered by node and include the default engine', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const [schedule] = ST.engineSchedules({ id: data.node.id });
  assert.equal(schedule.engine, 'ookla'); assert.equal(schedule.interval, 30);
  assert.equal(ST.engineSchedules({ id: 'missing' }).length, 0);
});
test('demo activity pages the whole history at one asOf instant and narrows by every filter', async () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const event = ST.events().find(e => e.severity !== 'info');
  assert.ok(event);
  const all = await ST.listEvents({}, 1, 10);
  assert.equal(all.asOf, null, 'an unpinned demo read is unbounded like the center, never pinned to the browser clock');
  assert.equal(all.items.length, Math.min(10, all.total)); assert.equal(all.lastPage, Math.max(1, Math.ceil(all.total / 10)));
  const asOf = new Date(event.ts).toISOString();
  const narrowed = await ST.listEvents({ asOf, severity: event.severity, node: event.nodeId, ongoing: !event.resolvedAt, unacked: !event.acked }, 1, 500);
  assert.equal(narrowed.asOf, asOf); assert.ok(narrowed.items.some(e => e.id === event.id));
  assert.ok(narrowed.items.every(e => e.ts <= event.ts && e.severity === event.severity && e.nodeId === event.nodeId));
  const empty = await ST.listEvents({ node: 'missing', isp: 'missing' }, 1, 10);
  assert.equal(empty.items.length, 0); assert.equal(empty.total, 0); assert.equal(empty.lastPage, 1);
});
test('demo activity cursor reaches every alert once when an earlier row is acknowledged between pages', async () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const all = await ST.listEvents({ unacked: true }, 1, 500);
  assert.ok(all.total >= 11 && all.total <= 500, 'the fixture needs more than two pages of unacknowledged alerts');
  const filter = { unacked: true, asOf: all.asOf };
  const first = await ST.listEvents(filter, 1, 5);
  assert.equal(JSON.stringify(first.next), JSON.stringify({ ts: all.items[4].ts, id: all.items[4].id }));
  ST.ack(first.items[2].id);
  const offset = await ST.listEvents(filter, 2, 5);
  assert.equal(offset.items[0].id, all.items[6].id, 'an offset over the live set skips a row');
  const second = await ST.listEvents({ ...filter, cursor: first.next }, 2, 5);
  assert.equal(JSON.stringify(second.items.map(e => e.id)), JSON.stringify(all.items.slice(5, 10).map(e => e.id)));
  assert.equal(second.total, all.total, 'the numerator counts the rows shown before plus the rows after the cursor');
  assert.equal(second.lastPage, Math.ceil(all.total / 5)); assert.equal(second.asOf, all.asOf);
});
test('demo selective acknowledgement previews the unacknowledged scope, confirms it once and ignores replays', async () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const target = ST.events().find(e => e.severity !== 'info');
  ST.ack(target.id, false);
  const scope = { severity: target.severity, node: target.nodeId };
  const preview = await ST.previewAck(scope);
  assert.ok(preview.ids.includes(target.id)); assert.ok(preview.ids.length <= 500);
  assert.equal(preview.truncated, preview.total > 500); assert.ok(!Number.isNaN(Date.parse(preview.asOf)));
  const confirmed = await ST.ackSelected({ ...scope, asOf: preview.asOf }, [target.id]);
  assert.equal(JSON.stringify(confirmed), JSON.stringify({ acknowledged: 1, requested: 1 }));
  assert.equal(ST.events().find(e => e.id === target.id).acked, true);
  const replay = await ST.ackSelected({ ...scope, asOf: preview.asOf }, [target.id]);
  assert.equal(JSON.stringify(replay), JSON.stringify({ acknowledged: 0, requested: 1 }));
  const empty = await ST.previewAck({ node: 'missing' });
  assert.equal(empty.total, 0); assert.equal(empty.ids.length, 0); assert.equal(empty.truncated, false);
});
test('demo preview pins 502 tied alerts ahead of the browser clock to the newest one while unpinned reads stay unbounded', async () => {
  const { ST } = runtime('http://localhost', { demo: true });
  // One fixed instant a day ahead of the browser clock, tied across every synthetic alert (demo ts are numeric ms).
  const future = Date.now() + 864e5, base = ST.events()[0];
  assert.ok(base);
  const skewed = Array.from({ length: 502 }, (_, i) => ({ ...base, id: `skew-${String(i).padStart(3, '0')}`, severity: 'warn', nodeId: 'skew-node', ispId: null,
    ts: future, resolvedAt: null, acked: false }));
  ST.events().push(...skewed);
  const newest = skewed.map(e => e.id).reverse(), scope = { node: 'skew-node' };
  const preview = await ST.previewAck(scope);
  assert.equal(preview.total, 502); assert.equal(preview.truncated, true); assert.equal(preview.ids.length, 500, '500 are selected');
  assert.equal(JSON.stringify(preview.ids), JSON.stringify(newest.slice(0, 500)), 'the newest 500 with ties by ID, highest first');
  assert.equal(preview.ids[0], 'skew-501'); assert.equal(preview.ids.at(-1), 'skew-002');
  assert.equal(preview.asOf, new Date(future).toISOString(), 'pinned to the newest matching alert, not the earlier browser clock');
  assert.equal(preview.total - preview.ids.length, 2, 'two alerts remain for the next round');
  assert.equal(JSON.stringify(newest.slice(500)), JSON.stringify(['skew-001', 'skew-000']));
  const unbounded = await ST.listEvents(scope, 1, 500);
  assert.equal(unbounded.asOf, null); assert.equal(unbounded.total, 502, 'an unpinned read includes alerts stamped after the browser clock');
  assert.equal(JSON.stringify(unbounded.items.map(e => e.id)), JSON.stringify(preview.ids));
  const pinned = await ST.listEvents({ ...scope, asOf: preview.asOf }, 1, 500);
  assert.equal(pinned.asOf, preview.asOf); assert.equal(pinned.total, 502);
  const earlier = new Date(future - 1).toISOString();
  const bounded = await ST.listEvents({ ...scope, asOf: earlier }, 1, 500);
  assert.equal(bounded.asOf, earlier); assert.equal(bounded.total, 0, 'an explicit asOf excludes later alerts'); assert.equal(bounded.items.length, 0);
});
test('remote activity queries the whole history with empty and populated filters and validates pagination', async t => {
  const { ST, data, control } = await setup(t);
  await ST.load();
  const empty = await ST.listEvents({}, 1, 25);
  assert.equal(empty.items.length, 0); assert.equal(empty.total, 0); assert.equal(empty.lastPage, 1);
  let query = control.requests.filter(r => r.path === '/api/alerts/events').at(-1).query;
  assert.equal(query.get('state'), 'all'); assert.equal(query.get('page'), '1'); assert.equal(query.get('size'), '25');
  assert.equal(query.get('asOf'), empty.asOf); assert.equal(query.has('severity'), false); assert.equal(query.has('unacked'), false);
  assert.equal(empty.asOf, null, 'an unpinned read is unbounded, never bounded by the browser clock'); assert.equal(empty.next, null);
  assert.equal(query.has('cursorTs'), false); assert.equal(query.has('cursorId'), false);
  const request = ST.api.request;
  t.after(() => { ST.api.request = request; });
  let override = response => ({ ...response, data: [data.event], meta: { pagination: { ...response.meta.pagination, total: 1 } } });
  ST.api.request = async (path, options) => {
    const response = await request.call(ST.api, path, options);
    return path.startsWith('/api/alerts/events?') ? override(response) : response;
  };
  const asOf = data.event.ts;
  const populated = await ST.listEvents({ asOf, severity: 'warn', node: data.node.id, isp: data.isp.id, ongoing: false, unacked: true }, 1, 10);
  query = control.requests.filter(r => r.path === '/api/alerts/events').at(-1).query;
  assert.equal(query.get('severity'), 'warn'); assert.equal(query.get('node'), data.node.id); assert.equal(query.get('isp'), data.isp.id);
  assert.equal(query.get('ongoing'), 'false'); assert.equal(query.get('unacked'), 'true'); assert.equal(query.get('asOf'), asOf);
  assert.equal(populated.total, 1); assert.equal(populated.lastPage, 1); assert.equal(populated.asOf, asOf);
  assert.equal(populated.items[0].id, data.event.id); assert.equal(populated.items[0].ts, Date.parse(data.event.ts));
  override = response => ({ ...response, meta: { pagination: { ...response.meta.pagination, current_page: 2 } } });
  await assert.rejects(ST.listEvents({}, 1, 10), /pagination/);
  ST.api.request = request; control.status = 500;
  await assert.rejects(ST.listEvents({}, 1, 10));
});
test('remote activity continues after the raw cursor without a browser asOf and takes counts from the center', async t => {
  const { ST, data, control } = await setup(t);
  await ST.load();
  const request = ST.api.request;
  t.after(() => { ST.api.request = request; });
  ST.api.request = async (path, options) => {
    const response = await request.call(ST.api, path, options);
    return path.startsWith('/api/alerts/events?')
      ? { ...response, data: [data.event], meta: { pagination: { ...response.meta.pagination, current_page: 2, total: 26, last_page: 2 } } } : response;
  };
  const cursor = { ts: '2026-01-02T03:04:05.123456789Z', id: data.event.id };
  const page = await ST.listEvents({ unacked: true, cursor }, 2, 25);
  const query = control.requests.filter(r => r.path === '/api/alerts/events').at(-1).query;
  assert.equal(query.get('cursorTs'), cursor.ts, 'the cursor keeps nanosecond precision'); assert.equal(query.get('cursorId'), cursor.id);
  assert.equal(query.get('page'), '2'); assert.equal(query.has('asOf'), false); assert.equal(page.asOf, null);
  assert.equal(page.total, 26); assert.equal(page.lastPage, 2);
  assert.equal(JSON.stringify(page.next), JSON.stringify({ ts: data.event.ts, id: data.event.id }), 'next carries the raw center timestamp');
  assert.equal(page.items[0].ts, Date.parse(data.event.ts));
});
test('remote acknowledgement previews on its own route without a key and confirms IDs on the selection route with fresh keys', async t => {
  const { ST, data, control } = await setup(t);
  await ST.load();
  const acks = () => control.requests.filter(r => r.path.startsWith('/api/alerts/acknowledgements'));
  const on = route => acks().filter(r => r.path === `/api/alerts/acknowledgements/${route}`);
  const scope = { severity: 'warn', node: data.node.id, isp: data.isp.id, ongoing: false, unacked: true, asOf: data.event.ts };
  const fresh = await ST.previewAck({});
  assert.deepEqual(fresh.ids, [data.event.id]); assert.equal(fresh.truncated, false);
  assert.equal(acks().length, 1); assert.equal(on('preview').length, 1); assert.equal(on('preview')[0].method, 'POST'); assert.deepEqual(on('preview')[0].body, { preview: true });
  assert.equal(on('preview')[0].headers['idempotency-key'], undefined, 'a preview changes nothing and carries no idempotency key');
  const request = ST.api.request;
  t.after(() => { ST.api.request = request; });
  let preview = { total: 1, ids: [data.event.id], truncated: false, asOf: data.event.ts };
  const bodies = [], paths = [];
  ST.api.request = (path, options) => options && options.body && options.body.preview
    ? (bodies.push(options.body), paths.push(path), Promise.resolve({ data: preview })) : request.call(ST.api, path, options);
  const previewed = await ST.previewAck(scope);
  assert.equal(JSON.stringify(previewed), JSON.stringify(preview));
  assert.equal(JSON.stringify(bodies[0]), JSON.stringify({ severity: 'warn', node: data.node.id, isp: data.isp.id, ongoing: false, asOf: data.event.ts, preview: true }));
  assert.deepEqual(paths, ['/api/alerts/acknowledgements/preview']);
  preview = { total: 1 };
  await assert.rejects(ST.previewAck(scope), /invalid response/);
  assert.equal(acks().length, 1, 'a preview sends no acknowledgement');
  ST.api.request = request;
  assert.equal(JSON.stringify(await ST.ackSelected({ ...scope, asOf: previewed.asOf }, previewed.ids)), JSON.stringify({ acknowledged: 1, requested: 1 }));
  assert.equal(JSON.stringify(await ST.ackSelected({}, [])), JSON.stringify({ acknowledged: 0, requested: 0 }));
  const confirms = on('selection');
  assert.equal(confirms.length, 2); assert.equal(acks().filter(r => r.body && r.body.ids).length, 2, 'IDs go only to the selection route');
  assert.deepEqual(confirms[0].body, { severity: 'warn', node: data.node.id, isp: data.isp.id, ongoing: false, asOf: data.event.ts, ids: [data.event.id] });
  assert.deepEqual(confirms[1].body, { ids: [] });
  assert.equal(confirms[0].headers['x-csrf-token'], 'fixture-csrf');
  assert.ok(confirms[0].headers['idempotency-key']); assert.ok(confirms[1].headers['idempotency-key']);
  assert.notEqual(confirms[0].headers['idempotency-key'], confirms[1].headers['idempotency-key']);
  for (const reply of [{ requested: 1 }, { acknowledged: 2, requested: 1 }, { acknowledged: '1', requested: 1 }, { acknowledged: -1, requested: 1 }]) {
    control.selectionReply = reply;
    assert.equal(JSON.stringify(await ST.ackSelected(scope, [data.event.id])), JSON.stringify({ acknowledged: null, requested: 1 }), 'a wrong or missing count is not reported as acknowledged');
  }
  delete control.selectionReply;
  control.failWrites = 1; control.failWriteStatus = 409;
  await assert.rejects(ST.ackSelected(scope, [data.event.id]));
  // An older center without the new routes fails; the client never falls back to the legacy acknowledge-everything route.
  control.failWrites = 1; control.failWriteStatus = 404;
  await assert.rejects(ST.ackSelected(scope, [data.event.id]));
  paths.length = 0;
  ST.api.request = path => (paths.push(path), Promise.reject(Object.assign(new Error('Not Found'), { status: 404 })));
  await assert.rejects(ST.previewAck(scope));
  ST.api.request = request;
  assert.deepEqual(paths, ['/api/alerts/acknowledgements/preview']);
  assert.equal(control.requests.filter(r => r.path === '/api/alerts/acknowledgements').length, 0, 'the legacy route is never called');
});

test('acknowledgement previews reject malformed ID batches and keep valid zero, partial and full replies', async t => {
  const { ST } = await setup(t);
  await ST.load();
  const request = ST.api.request;
  t.after(() => { ST.api.request = request; });
  const asOf = '2026-01-01T00:00:00.000Z';
  const uuid = '0f8fad5b-d9cb-469f-a165-70867728950e';
  const many = Array.from({ length: 501 }, (_, i) => i + 1);
  let preview;
  ST.api.request = () => Promise.resolve({ data: preview });
  const malformed = [
    ['matches without IDs', { total: 2, ids: [], truncated: true }],
    ['matches without IDs or flag', { total: 2, ids: [] }],
    ['duplicate integers', { total: 2, ids: [7, 7] }],
    ['duplicate strings', { total: 2, ids: ['a', 'a'] }],
    ['string and integer duplicates', { total: 2, ids: [7, '7'] }],
    ['case-insensitive UUID duplicates', { total: 2, ids: [uuid, uuid.toUpperCase()] }],
    ['empty ID', { total: 1, ids: [''] }],
    ['blank ID', { total: 1, ids: ['  '] }],
    ['negative ID', { total: 1, ids: [-1] }],
    ['fractional ID', { total: 1, ids: [1.5] }],
    ['null ID', { total: 1, ids: [null] }],
    ['batch above 500', { total: 501, ids: many }],
    ['truncated batch above 500', { total: 600, ids: many, truncated: true }],
  ];
  for (const [label, bad] of malformed) {
    preview = { ...bad, asOf };
    await assert.rejects(ST.previewAck({}), /invalid response/, label);
  }
  const valid = [
    { total: 0, ids: [], truncated: false },
    { total: 0, ids: [] },
    { total: 3, ids: [1, '2'], truncated: true },
    { total: 2, ids: [uuid, 'evt-1'], truncated: false },
    { total: 2, ids: ['Evt-1', 'evt-1'], truncated: false },
    { total: 500, ids: many.slice(0, 500), truncated: false },
    { total: 900, ids: many.slice(0, 500), truncated: true },
  ];
  for (const good of valid) {
    preview = { ...good, asOf };
    assert.deepEqual(structuredClone(await ST.previewAck({})), { total: good.total, ids: good.ids, truncated: good.ids.length < good.total, asOf });
  }
});
test('duration formatting includes days', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  assert.equal(ST.fmt.dur(90_000_000), '1d 1h');
});
test('new demo nodes use a 60-minute interval and zero offset', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const node = ST.addNode({ name: 'New demo node', expectedDown: 100, expectedUp: 50 });
  assert.equal(node.interval, 60);
  assert.equal(node.offset, 0);
});
test('settings writes use CSRF and ETag and never echo configured flags or blank secrets', async t => {
  const { ST, control } = await setup(t);
  await ST.load();
  await ST.setSettings({ theme: 'light' });
  const req = control.requests.find(r => r.method === 'PUT');
  assert.equal(req.headers['if-match'], '"fixture-v1"'); assert.equal(req.body.theme, 'light');
  assert.equal('geoKeyConfigured' in req.body, false); assert.equal('geoKey' in req.body, false);
  assert.equal('configured' in req.body.notify.email, false);
});
test('remote public mutation methods call the API instead of modifying seeded data', async t => {
  const { ST, control, data } = await setup(t);
  await ST.load();
  await ST.updateNode('opaque/id', { name: 'Remote' });
  await ST.addNode({ name: 'New', expectedDown: 100, expectedUp: 50 });
  await ST.removeNode('opaque/id');
  await ST.saveRule({ ...data.rule, id: '', name: 'New rule' }); await ST.saveRule({ ...data.rule, id: 'rule/id', name: 'Rule' });
  await ST.deleteRule('rule/id'); await ST.ack('event/id'); await ST.ack('event/id', false);
  await ST.ackAll(); await ST.runTest('opaque/id');
  const mutations = control.requests.filter(r => r.method !== 'GET');
  assert.equal(mutations.length, 10);
  assert.ok(mutations.some(r => r.path === '/api/nodes/opaque%2Fid' && r.method === 'PATCH' &&
    r.headers['content-type'] === 'application/merge-patch+json' && r.headers['if-match'] === '"fixture-v1"'));
  assert.ok(mutations.find(r => r.path === '/api/alerts/acknowledgements').headers['idempotency-key']);
  assert.equal(ST.node('node-contract').name, 'Contract node');
});
test('remote snapshots use server events, IP changes and geolocation without recomputing demo rules', async t => {
  const { ST, data } = await setup(t);
  const list = ST.api.list;
  const request = ST.api.request;
  const ts = data.result.ts;
  const geo = { ip: data.result.ip, version: 4, source: 'fixture', city: 'Fixture city' };
  ST.api.list = async (path, options) => {
    const rows = await list(path, options);
    if (path === '/api/nodes') return [Object.assign({}, data.node, { geo, latest: null, latestGood: null, lastSeen: null })];
    if (path.startsWith('/api/results')) return [Object.assign({}, data.result, { geo }), data.result];
    if (path === '/api/ip/addresses') return rows.map(row => ({ ...row, geo }));
    if (path === '/api/ip/history') return [{ nodeId: data.node.id, ts, from: '203.0.113.8', to: data.result.ip }];
    return rows;
  };
  ST.api.request = async (path, options) => path === '/api/alerts/summary'
    ? envelope({ events: [{ id: 'event', nodeId: data.node.id, severity: 'warn', ts, resolvedAt: null, acked: false }], openCount: 4, badgeCount: 1 })
    : request.call(ST.api, path, options);
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.events()[0].ts, Date.parse(ts)); assert.equal(ST.events()[0].resolvedAt, null);
  assert.equal(ST.openAlertTotal(), 4); assert.equal(ST.openEventCount(), 1);
  ST.recomputeEvents(); assert.equal(ST.events().length, 1);
  assert.equal(ST.geo(data.result.ip).city, 'Fixture city');
  assert.equal(ST.ipHistory(data.node.id).changes[0].ts, Date.parse(ts));
  assert.equal(ST.ipHistory('missing').changes.length, 0);
  assert.equal(ST.node(data.node.id).lastSeen, null);
});
test('a stale alert summary cannot replace a newer bootstrap', async t => {
  const { ST, control } = await setup(t);
  const request = ST.api.request;
  t.after(() => { ST.api.request = request; });
  const row = (id, ts) => ({ id, nodeId: 'node-contract', severity: 'warn', ts, resolvedAt: null, acked: false, title: id, detail: '' });
  const stale = { events: [row('stale', '2020-01-01T00:00:00Z')], openCount: 100005, badgeCount: 100005 };
  const fresh = { events: [row('fresh', '2026-06-01T00:00:00Z')], openCount: 145, badgeCount: 12 };
  let release, summaries = 0;
  const held = new Promise(resolve => { release = resolve; });
  ST.api.request = (path, options) => {
    if (path !== '/api/alerts/summary') return request.call(ST.api, path, options);
    summaries++;
    return summaries === 1 ? held.then(() => envelope(stale)) : Promise.resolve(envelope(fresh));
  };
  const first = ST.load();
  const started = Date.now();
  while (!control.responses.some(r => r.path === '/api/schedules')) {
    if (Date.now() - started > 2000) throw new Error('timed out waiting for the first snapshot');
    await new Promise(resolve => setTimeout(resolve, 5));
  }
  await new Promise(resolve => setTimeout(resolve, 30));
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.events()[0].id, 'fresh');
  assert.equal(ST.openAlertTotal(), 145);
  assert.equal(ST.openEventCount(), 12);
  release();
  await first;
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.events()[0].id, 'fresh');
  assert.equal(ST.openAlertTotal(), 145);
  assert.equal(ST.openEventCount(), 12);
  assert.equal(summaries, 2);
});
test('old activity bootstrap fails at last_page 1001 while the summary load stays ready and an explicit page remains readable', async t => {
  const { ST } = await setup(t);
  const request = ST.api.request;
  t.after(() => { ST.api.request = request; });
  const calls = [];
  const event = { id: 'event-fixture', nodeId: 'node-contract', severity: 'warn', ts: '2026-06-01T00:00:00Z', resolvedAt: null, acked: false, title: 'Slow', detail: '' };
  ST.api.request = async (path, options) => {
    calls.push(path);
    const url = new URL(path, 'http://fixture.test');
    if (url.pathname === '/api/alerts/events') {
      const page = Number(url.searchParams.get('page') || 1);
      const size = Number(url.searchParams.get('size') || 25);
      return envelope([], { pagination: { current_page: page, per_page: size, total: 100005, last_page: 1001 } });
    }
    if (url.pathname === '/api/alerts/summary') return envelope({ events: [event], openCount: 145, badgeCount: 12 });
    return request.call(ST.api, path, options);
  };
  await assert.rejects(ST.api.list('/api/alerts/events?state=all&range=7d'), /Too much/);
  assert.deepEqual(calls.filter(path => path.startsWith('/api/alerts/events')), ['/api/alerts/events?state=all&range=7d&page=1&size=100']);
  calls.length = 0;
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(calls.some(path => path.startsWith('/api/alerts/events')), false);
  assert.equal(calls.includes('/api/alerts/summary'), true);
  assert.ok(calls.some(path => path.startsWith('/api/results?range=')));
  assert.equal(ST.events().length, 1);
  assert.equal(ST.events()[0].ts, Date.parse(event.ts));
  assert.equal(ST.openAlertTotal(), 145);
  assert.equal(ST.openEventCount(), 12);
  const page = await ST.listEvents({}, 1001, 25);
  assert.equal(page.total, 100005);
  assert.equal(page.lastPage, 1001);
  assert.equal(page.asOf, null);
  const activity = calls.filter(path => path.startsWith('/api/alerts/events'));
  assert.deepEqual(activity, ['/api/alerts/events?state=all&page=1001&size=25']);
});
test('out-of-order snapshots are ignored even when a transport does not honor abort', async t => {
  const { ST } = await setup(t);
  const list = ST.api.list;
  let release;
  let delayed = false;
  ST.api.list = async (path, options) => {
    if (path === '/api/nodes' && !delayed) {
      delayed = true;
      await new Promise(resolve => { release = resolve; });
      return [{ id: 'stale' }];
    }
    return list(path, options);
  };
  const first = ST.load();
  while (!release) await new Promise(resolve => setTimeout(resolve, 2));
  await ST.load(); release(); await first;
  assert.equal(ST.nodes()[0].id, 'node-contract');
});
test('demo public queries, statistics, formatting and mutations retain their behavior', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  ST.setSettings({ timezone: 'UTC', hour12: false });
  assert.equal(ST.stats.mean([1, 3]), 2); assert.equal(ST.stats.mean([]), null);
  assert.equal(ST.stats.sum([1, 3]), 4); assert.equal(ST.stats.pct([], .5), null);
  assert.equal(ST.stats.pct([1, 3], .5), 2); assert.equal(ST.stats.std([1, 3]), 1);
  assert.equal(ST.stats.std([]), 0); assert.equal(ST.stats.summary([]).mean, null);
  assert.equal(ST.stats.summary([1, null, 3]).median, 2);
  const sample = { nodeId: 'n1', status: 'ok', down: 150, up: 75, ping: 0, jitter: null, loss: 0 };
  for (const metric of ['down', 'up', 'ping', 'jitter', 'loss', 'down_pct', 'up_pct', 'unknown']) ST.stats.metricValue(sample, metric);
  assert.equal(ST.stats.metricValue(sample, 'down_pct'), 50);
  assert.equal(ST.stats.metricValue({ ...sample, status: 'failed' }, 'down'), null);
  assert.equal(ST.stats.metricValue({ ...sample, nodeId: 'missing' }, 'down_pct'), null);
  assert.equal(ST.stats.metricValue({ ...sample, nodeId: 'missing' }, 'up_pct'), null);
  assert.ok(ST.stats.nodeSummary('n1', 0, Date.now()).count > 0);
  assert.equal(ST.stats.nodeSummary('missing', 0, 0).count, 0);
  assert.ok(ST.nodeResults('n1').length); assert.equal(ST.nodeResults('missing').length, 0);
  assert.equal(ST.latest('missing'), null); assert.equal(ST.latestOk('missing'), null);
  assert.ok(ST.latestOk('n1')); assert.ok(ST.rangeFrom('6h') < ST.now());
  assert.ok(ST.results({ nodeIds: ['n1'], from: 0, to: 1 }).length === 0);
  assert.ok(ST.results({ nodeIds: ['n1'], status: 'failed' }).every(r => r.status === 'failed'));
  assert.ok(ST.ipHistory('n1').ips.length); assert.ok(ST.openEventCount() >= 0);
  ST.ack(ST.events()[0].id); ST.ack(ST.events()[0].id, false); ST.ackAll();
  const rule = { name: 'Temporary', metric: 'ping', op: '>', value: 0, forTests: 1, nodes: ['n1'], severity: 'info', enabled: true };
  ST.saveRule(rule); assert.ok(rule.id); ST.saveRule({ ...rule, enabled: false }); ST.deleteRule(rule.id);
  for (const metric of ['failed', 'ip_changed', 'ping']) assert.equal(typeof ST.ruleText({ ...rule, metric }), 'string');
  ST.updateNode('missing', {});
  const node = ST.addNode({ name: 'Extra', expectedDown: 100, expectedUp: 100 });
  assert.equal(ST.node(node.id).name, 'Extra'); assert.ok(ST.nodeColor(node).startsWith('var('));
  assert.ok(ST.nodeTitle(node).startsWith('Extra')); ST.removeNode(node.id); assert.equal(ST.node(node.id), undefined);
  const F = ST.fmt;
  for (const kind of ['day', 'time', 'full', 'dayfull', undefined]) assert.equal(typeof F.date(Date.now(), kind), 'string');
  assert.equal(F.date(null), '—'); assert.equal(F.parts(Date.parse('2026-11-02T00:00:00Z')).wd, 0);
  assert.equal(F.rel(null), '—');
  for (const delta of [-100000, 0, 100000, 4000000, 100000000]) assert.equal(typeof F.rel(Date.now() - delta), 'string');
  for (const duration of [1000, 100000, 10000000, 100000000]) assert.equal(typeof F.dur(duration), 'string');
  assert.equal(F.num(null), '—'); assert.equal(F.num(1.5, 1), '1.5');
  for (const units of ['auto', 'Mbps', 'MBps', 'Gbps']) {
    ST.setSettings({ units }, true);
    for (const value of [null, 8, 9, 999, 1000, 1100]) { F.speedParts(value); F.speed(value); F.axisSpeed(value || 0); }
    assert.ok(F.axisUnit());
  }
  assert.equal(F.ms(null), '—'); assert.equal(F.ms(0), '0.0 ms'); assert.equal(F.pct(null), '—'); F.pct(1, 2);
  assert.equal(F.bytes(null), '—'); assert.equal(F.bytes(0), '0 B'); F.bytes(1); F.bytes(4096);
  assert.equal(F.bytesTotal(null, 10), null); assert.equal(F.bytesTotal(20, 10), 30);
  for (const metric of ['down', 'ping', 'loss', 'unknown']) { F.metric(metric, 1); F.metric(metric, null); }
  const csv = ST.csv([{ ...ST.results()[0], bytesDown: 100, bytesUp: 50, error: 'quoted,"value"\nnext' }]);
  assert.ok(csv.startsWith('time,node,status,download_mbps,upload_mbps,ping_ms,jitter_ms,packet_loss_pct,bytes_down,bytes_up,bytes_total'));
  assert.ok(csv.includes(',100,50,150,'));
  const missingBytes = ST.csv([{ ...ST.results()[0], bytesDown: null, bytesUp: null }]).split('\n')[1].split(',');
  assert.deepEqual(missingBytes.slice(8, 11), ['', '', ''], 'missing counters keep the total empty');
  assert.ok(csv.includes('"quoted,""value""\nnext"'));
  assert.ok(ST.csv([{ ...ST.results()[0], nodeId: 'missing', serverId: -1 }]).includes('missing'));
});
test('demo manual test reports progress and inserts a result without network access', async () => {
  const { ST, context } = runtime('http://localhost', { demo: true });
  const { default: vm } = await import('node:vm');
  vm.runInContext('var testClock = Date.now(); Date.now = function () { return testClock; };', context);
  context.setTimeout = fn => { context.testClock += 1000; fn(); };
  const before = ST.results().length;
  const progress = [];
  const result = await ST.runTest('n1', value => progress.push(value));
  assert.equal(ST.results().length, before + 1); assert.equal(result.manual, true);
  assert.ok(progress.some(value => value.phase === 'Testing download'));
  assert.equal(ST.latest('n1').id, result.id);
});

test('demo rate-limited results preserve failed and numeric alert streaks', async () => {
  const { ST, context } = runtime('http://localhost', { demo: true });
  const { default: vm } = await import('node:vm');
  vm.runInContext('var testClock = Date.now(); Date.now = function () { return testClock; };', context);
  context.setTimeout = fn => { context.testClock += 1000; fn(); };
  ST.util.rng = () => () => 0.99;
  const node = ST.addNode({ name: 'Rate-limit fixture', expectedDown: 100, expectedUp: 50 });
  const failedRule = { id: 'demo-rate-failed', name: 'Failed streak', metric: 'failed', op: '>=', value: 1, forTests: 2, nodes: [node.id], severity: 'warn', enabled: true };
  const pingRule = { id: 'demo-rate-ping', name: 'Ping streak', metric: 'ping', op: '>', value: 50, forTests: 2, nodes: [node.id], severity: 'warn', enabled: true };
  ST.saveRule(failedRule); ST.saveRule(pingRule);
  let nextSample;
  ST.genSample = (selected, ts) => ({ ...nextSample, nodeId: selected.id, ts });
  const run = async sample => { nextSample = sample; return ST.runTest(node.id); };
  const ping = { status: 'ok', failureClass: 'other', serverId: ST.servers[0].id, ip: '203.0.113.73', down: 100, up: 50, ping: 100, jitter: 1, dLat: 5, uLat: 5, loss: 0, bytesDown: 100, bytesUp: 50, duration: 1 };
  const limited = { status: 'failed', failureClass: 'rate_limited', error: 'Too many requests', serverId: ST.servers[0].id, ip: '', down: null, up: null, ping: null, jitter: null, dLat: null, uLat: null, loss: null, bytesDown: 0, bytesUp: 0, duration: 1 };
  const failure = { ...limited, failureClass: 'other', error: 'fixture failure' };
  await run(ping); await run(limited); await run(ping); await run(limited);
  assert.ok(ST.events().some(event => event.ruleId === pingRule.id && !event.resolvedAt), 'rate limit between and after high ping results preserves the numeric alert');
  await run(failure); await run(ping);
  assert.ok(ST.events().some(event => event.ruleId === pingRule.id && !event.resolvedAt), 'a failed measurement does not recover a numeric alert');
  await run(failure); await run(limited); await run(failure); await run(limited);
  assert.ok(ST.events().some(event => event.ruleId === failedRule.id && !event.resolvedAt), 'rate limit between and after failures preserves the failed-test alert');
});

test('remote schedules, rules, stagger, key rotation, agent update, manual tests and notification tests use the API', async t => {
  const { ST, control, data } = await setup(t);
  await ST.load();
  assert.equal(ST.scheduleInfo().rules.maxConcurrent, 1);
  assert.equal(ST.scheduleInfo().nodes[0].nodeId, data.node.id);
  control.requests.length = 0;
  assert.equal(JSON.stringify(ST.engineSchedules(data.node)), JSON.stringify([{ engine: 'ookla', interval: 30, offset: 0, enabled: true }]));
  assert.equal(ST.engineSchedules({ id: 'unconfigured' }).length, 0);
  await ST.saveSchedule(data.node.id, { interval: 60, offset: 5, enabled: true });
  const put = control.requests.find(r => r.method === 'PUT' && r.path === '/api/schedules/' + data.node.id);
  assert.deepEqual(put.body, { interval: 60, offset: 5, enabled: true }); assert.equal(put.headers['if-match'], '"fixture-v1"');
  assert.equal(control.requests.filter(r => r.path === '/api/schedules').length, 1, 'refreshes schedule data after save');
  assert.equal(control.requests.some(r => r.path.startsWith('/api/results')), false, 'does not reload result history for a schedule edit');
  await ST.saveScheduleRules({ maxConcurrent: 3, quietStart: '23:00', quietEnd: '05:00' });
  const rules = control.requests.find(r => r.path === '/api/schedules/rules' && r.method === 'PUT').body;
  assert.equal(rules.maxConcurrent, 3); assert.equal(rules.stagger, true); assert.equal(rules.quiet.quietStart, '23:00');
  assert.match(rules.quiet.timezone, /^[A-Za-z_]+(\/[A-Za-z_+-]+)*$/, 'the quiet-hours zone is always an IANA name');
  await ST.saveScheduleRules({ stagger: false });
  assert.equal(control.requests.filter(r => r.path === '/api/schedules/rules').at(-1).body.stagger, false);
  await ST.staggerSchedules();
  assert.equal(control.requests.find(r => r.path === '/api/schedules/stagger').method, 'POST');
  assert.equal(await ST.updateAgent(data.node.id, '2.0.0').then(c => c.version), '2.0.0');
  assert.deepEqual(control.requests.find(r => r.path.endsWith('/commands')).body, { type: 'update_agent', version: '2.0.0' });
  assert.equal((await ST.rotateEnrollmentKey()).enrollToken, 'st_enroll_fixture_once');
  assert.equal(ST.settings().enrollKeyConfigured, true);
  assert.equal((await ST.testNotification('webhook')).status, 'sent');
  control.deliveryFails = true;
  assert.equal((await ST.testNotification('webhook')).status, 'failed');
});

test('a reviewed engine schedule save fails on 412 without refreshing the ETag or retrying', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const node = ST.node(data.node.id), path = '/api/schedules/' + data.node.id;
  const row = ST.scheduleInfo().nodes.find(x => x.nodeId === data.node.id);
  const reviewed = ST.engineScheduleSnapshot(node);
  const request = ST.api.request, calls = [];
  ST.api.request = async (p, options = {}) => {
    if (p !== path) return request(p, options);
    calls.push((options.method || 'GET') + ' ' + (options.ifMatch || ''));
    if (!options.method) return { data: { ...row, engine: node.primaryEngine, engines: [row] }, etag: '"v1"' };
    throw Object.assign(new Error('Precondition failed'), { status: 412 });
  };
  await assert.rejects(ST.saveEngineSchedules(data.node.id, [{ engine: 'ookla', interval: 60, offset: 0, enabled: true }], reviewed), error => error.status === 412);
  assert.deepEqual(calls, ['GET ', 'PUT "v1"'], 'one read, one write, no retry with a refreshed ETag');
});

test('a reviewed engine schedule save is rejected before PUT when persisted schedules changed concurrently', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const node = ST.node(data.node.id), path = '/api/schedules/' + data.node.id;
  const row = ST.scheduleInfo().nodes.find(x => x.nodeId === data.node.id);
  const reviewed = ST.engineScheduleSnapshot(node);
  const otherPrimary = node.primaryEngine === 'librespeed' ? 'ookla' : 'librespeed';
  const cases = [
    { primary: node.primaryEngine, engines: [{ ...row, config: { ...row.config, interval: row.config.interval + 15 } }] },
    { primary: node.primaryEngine, engines: [row, { nodeId: data.node.id, engine: 'librespeed', config: { interval: 60, offset: 0, enabled: true } }] },
    { primary: otherPrimary, engines: [row] }
  ];
  const request = ST.api.request, calls = [];
  let persisted;
  ST.api.request = async (p, options = {}) => {
    if (p !== path) return request(p, options);
    calls.push(options.method || 'GET');
    if (!options.method) return { data: { ...persisted.engines[0], engine: persisted.primary, engines: persisted.engines }, etag: '"v2"' };
    return { data: { ...row, engine: node.primaryEngine } };
  };
  for (const current of cases) {
    persisted = current; calls.length = 0;
    await assert.rejects(ST.saveEngineSchedules(data.node.id, [{ engine: 'ookla', interval: 60, offset: 0, enabled: true }], reviewed), error => error.status === 412);
    assert.deepEqual(calls, ['GET'], 'the stale replacement is never sent');
  }
});

test('a same-primary LibreSpeed schedule save updates cached node fields without reloading result history', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const id = data.node.id, path = '/api/schedules/' + id, rules = ST.scheduleInfo().rules;
  ST.node(id).primaryEngine = 'librespeed';
  let live = [{ nodeId: id, engine: 'librespeed', config: { interval: 60, offset: 0, enabled: true } }];
  const request = ST.api.request, calls = [];
  ST.api.request = async (p, options = {}) => {
    calls.push((options.method || 'GET') + ' ' + p);
    if (p === '/api/schedules') return { data: { rules, nodes: live, clashes: [] }, etag: '"list"' };
    if (p !== path) return request(p, options);
    if (!options.method) return { data: { ...live[0], engines: live }, etag: '"v' + calls.length + '"' };
    live = options.body.engines.map(e => ({ nodeId: id, engine: e.engine, config: { interval: e.interval, offset: e.offset, enabled: e.enabled } }));
    return { data: live[0], etag: '"saved"' };
  };
  const rows = interval => [{ engine: 'librespeed', interval, offset: 0, enabled: true }];
  await ST.saveEngineSchedules(id, rows(60));
  assert.equal(ST.node(id).interval, 60);
  await ST.saveEngineSchedules(id, rows(120), ST.engineScheduleSnapshot(ST.node(id)));
  assert.equal(ST.node(id).interval, 120, 'the node no longer holds the interval cached before the save');
  assert.equal(ST.node(id).offset, 0); assert.equal(ST.node(id).enabled, true);
  assert.equal(ST.node(id).primaryEngine, 'librespeed');
  assert.equal(ST.engineSchedules(ST.node(id))[0].interval, 120);
  assert.equal(calls.some(c => c.includes('/api/results')), false, 'does not reload result history');
});

test('a same-primary engine save keeps the saved schedule when the schedule list refresh fails', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const id = data.node.id, path = '/api/schedules/' + id;
  ST.node(id).primaryEngine = 'librespeed';
  const view = interval => ({ nodeId: id, engine: 'librespeed', config: { interval, offset: 0, enabled: true }, nextRun: null, upcoming: [], bytesPerDay: 0, bytesPerMonth: 0 });
  let live = [view(60)];
  const request = ST.api.request, calls = [];
  ST.api.request = async (p, options = {}) => {
    calls.push((options.method || 'GET') + ' ' + p);
    if (p === '/api/schedules') throw Object.assign(new Error('list failed'), { status: 503 });
    if (p !== path) return request(p, options);
    if (options.method) live = options.body.engines ? options.body.engines.map(e => view(e.interval)) : [view(options.body.interval)];
    return { data: { ...live[0], engines: live }, etag: '"v' + calls.length + '"' };
  };
  const rows = interval => [{ engine: 'librespeed', interval, offset: 0, enabled: true }];
  await ST.saveEngineSchedules(id, rows(60));
  assert.equal(ST.node(id).interval, 60);
  const before = ST.engineScheduleSnapshot(ST.node(id));
  await ST.saveEngineSchedules(id, rows(120), before);
  assert.equal(ST.remote.status, 'error', 'the failed refresh is reported');
  assert.equal(ST.node(id).interval, 120, 'the node takes the interval from the successful PUT');
  assert.equal(ST.node(id).offset, 0); assert.equal(ST.node(id).enabled, true);
  assert.deepEqual(JSON.parse(JSON.stringify(ST.engineSchedules(ST.node(id)))), [{ engine: 'librespeed', interval: 120, offset: 0, enabled: true }], 'the engine list takes the rows from the successful PUT');
  assert.equal(calls.some(c => c.includes('/api/results')), false, 'does not reload result history');
  calls.length = 0;
  await assert.rejects(ST.saveEngineSchedules(id, rows(60), before), error => error.status === 412);
  assert.deepEqual(calls, ['GET ' + path], 'a draft reviewed before the save never overwrites it');
  assert.equal(ST.engineSchedules(ST.node(id))[0].interval, 120);
  ST.remote = null;
  const saved = await ST.saveSchedule(id, { interval: 90, offset: 0, enabled: true });
  assert.equal(saved.config.interval, 90, 'a basic save still resolves with the PUT response');
  assert.equal(ST.remote.status, 'error');
  assert.equal(ST.engineSchedules(ST.node(id))[0].interval, 120, 'a basic save keeps the cached list when the refresh fails');
});

test('schedule saves keep the cached node pause state when the schedule list refreshes', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const id = data.node.id, path = '/api/schedules/' + id, rules = ST.scheduleInfo().rules;
  ST.node(id).primaryEngine = 'librespeed';
  ST.node(id).enabled = false;
  const row = (interval, enabled) => ({ nodeId: id, engine: 'librespeed', config: { interval, offset: 0, enabled } });
  let live = [row(60, true)];
  const request = ST.api.request;
  ST.api.request = async (p, options = {}) => {
    if (p === '/api/schedules') return { data: { rules, nodes: live, clashes: [] }, etag: '"list"' };
    if (p !== path) return request(p, options);
    if (options.method) live = options.body.engines ? options.body.engines.map(e => row(e.interval, e.enabled)) : [row(options.body.interval, options.body.enabled)];
    return { data: { ...live[0], engines: live }, etag: '"v1"' };
  };
  await ST.saveEngineSchedules(id, [{ engine: 'librespeed', interval: 120, offset: 0, enabled: true }]);
  assert.equal(ST.node(id).interval, 120, 'the same-primary engine save updates the interval');
  assert.equal(ST.node(id).enabled, false, 'the same-primary engine save keeps the node paused');
  await ST.saveSchedule(id, { interval: 90, offset: 0, enabled: true });
  assert.equal(ST.node(id).interval, 90, 'the basic save updates the interval');
  assert.equal(ST.node(id).enabled, false, 'the basic save keeps the node paused');
});

test('an engine save keeps the cached node pause state when the schedule list refresh fails', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const id = data.node.id, path = '/api/schedules/' + id;
  ST.node(id).primaryEngine = 'librespeed';
  ST.node(id).enabled = false;
  const view = interval => ({ nodeId: id, engine: 'librespeed', config: { interval, offset: 0, enabled: true }, nextRun: null, upcoming: [], bytesPerDay: 0, bytesPerMonth: 0 });
  let live = [view(60)];
  const request = ST.api.request;
  ST.api.request = async (p, options = {}) => {
    if (p === '/api/schedules') throw Object.assign(new Error('list failed'), { status: 503 });
    if (p !== path) return request(p, options);
    if (options.method) live = options.body.engines.map(e => view(e.interval));
    return { data: { ...live[0], engines: live }, etag: '"v1"' };
  };
  await ST.saveEngineSchedules(id, [{ engine: 'librespeed', interval: 120, offset: 0, enabled: true }]);
  assert.equal(ST.remote.status, 'error', 'the failed refresh is reported');
  assert.equal(ST.node(id).interval, 120, 'the node takes the interval from the successful PUT');
  assert.equal(ST.node(id).enabled, false, 'the node stays paused');
});

test('remote server catalogs poll discovery, preserve errors, and pin with the catalog ETag', async t => {
  const { ST, context, data, control } = await setup(t);
  await ST.load();
  assert.deepEqual(JSON.parse(JSON.stringify(ST.engineSchedules(data.node))),
    [{ engine: 'ookla', interval: 30, offset: 0, enabled: true }]);
  await ST.saveEngineSchedules(data.node.id, [{ engine: 'librespeed', interval: 60, offset: 2, enabled: true }]);
  let commandStatus = 'running';
  let commandError = '';
  let holdCommand = false;
  let commandPolls = 0;
  const request = ST.api.request;
  const calls = [];
  ST.api.request = async (path, options = {}) => {
    calls.push({ path, options });
    if (path.includes('/servers?engine=') && options.method === 'POST') return { data: { id: 'command/id' } };
    if (path.includes('/servers?engine=')) return { data: { servers: [], pinnedServerId: 'auto' }, etag: '"catalog-v1"' };
    if (path.endsWith('/commands/command%2Fid')) {
      if (commandStatus === 'running' && !holdCommand && ++commandPolls > 1) commandStatus = 'succeeded';
      return { data: { status: commandStatus, error: commandError } };
    }
    if (path.endsWith('/server-selection')) return { data: { engine: 'librespeed', serverId: calls.filter(call => call.path.endsWith('/server-selection')).length === 1 ? 17 : 'auto' }, etag: calls.filter(call => call.path.endsWith('/server-selection')).length === 1 ? '"catalog-v2"' : '"catalog-v3"' };
    return request(path, options);
  };
  context.setTimeout = fn => { fn(); return 0; };
  const catalog = await ST.serverCatalog('node/contract', 'libre speed');
  assert.equal(catalog.etag, '"catalog-v1"');
  await ST.refreshServerCatalog('node/contract', 'libre speed');
  assert.ok(calls.some(call => call.path === '/api/nodes/node%2Fcontract/commands/command%2Fid'));
  const selected = await ST.selectServer(data.node.id, 'librespeed', 17, '"catalog-v1"');
  assert.equal(selected.serverId, 17);
  assert.equal(selected.etag, '"catalog-v2"');
  const automatic = await ST.selectServer(data.node.id, 'librespeed', 'auto', selected.etag);
  assert.equal(automatic.serverId, 'auto');
  assert.equal(automatic.etag, '"catalog-v3"');
  assert.deepEqual(JSON.parse(JSON.stringify(calls.find(call => call.path.endsWith('/server-selection')).options.body)),
    { engine: 'librespeed', serverId: 17 });
  commandStatus = 'failed';
  await assert.rejects(ST.refreshServerCatalog(data.node.id, 'librespeed'), /could not retrieve its server list/);
  commandError = 'server list unavailable';
  await assert.rejects(ST.refreshServerCatalog(data.node.id, 'librespeed'), /server list unavailable/);
  commandStatus = 'running'; commandError = ''; holdCommand = true; commandPolls = 0;
  const vm = await import('node:vm');
  vm.runInContext('var serverClock = 0; Date.now = function () { serverClock += 200000; return serverClock; };', context);
  await assert.rejects(ST.refreshServerCatalog(data.node.id, 'librespeed'), /discovery is still running/);
});

test('remote engine schedule queries select the node and default legacy entries to Ookla', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const rows = ST.engineSchedules(ST.node(data.node.id));
  assert.equal(rows.length, 1);
  assert.equal(rows[0].engine, 'ookla'); assert.equal(rows[0].interval, 30);
  assert.equal(rows[0].offset, 0); assert.equal(rows[0].enabled, true);
  assert.equal(ST.engineSchedules({ id: 'missing' }).length, 0);
});

test('notification catalog and template methods use their REST endpoints', async t => {
  const { ST, control } = await setup(t);
  await ST.load();
  const events = await ST.notificationEvents();
  assert.equal(events[0].key, 'test.success');
  await ST.updateNotificationEvent('test.success', { enabled: false, severity: 'warn', channels: ['webhook'] });
  assert.equal(await ST.notificationNodeEnabled('test.success', 'node/contract'), true);
  assert.equal((await ST.setNotificationNodeEnabled('test.success', 'node/contract', false)).enabled, false);
  await ST.notificationTemplate('test.success', 'telegram');
  await ST.saveNotificationTemplate('test.success', 'telegram', 'Hello {node}');
  const preview = await ST.previewNotificationTemplate('test.success', 'telegram', 'Hello {node}');
  assert.equal(preview.body, 'Hello Viettel Fast 50');
  const reset = await ST.resetNotificationTemplate('test.success', 'telegram');
  assert.equal(reset.body, 'Hello {node}');
  const calls = control.requests.filter(r => r.path.startsWith('/api/notifications/'));
  assert.deepEqual(calls.map(r => `${r.method} ${r.path}`), [
    'GET /api/notifications/events',
    'PATCH /api/notifications/events/test.success',
    'GET /api/notifications/events/test.success/nodes/node%2Fcontract',
    'PUT /api/notifications/events/test.success/nodes/node%2Fcontract',
    'GET /api/notifications/templates/test.success/telegram',
    'PUT /api/notifications/templates/test.success/telegram',
    'POST /api/notifications/templates/test.success/telegram/previews',
    'POST /api/notifications/templates/test.success/telegram/resets',
  ]);
  assert.deepEqual(calls[3].body, { enabled: false });
  assert.deepEqual(calls[5].body, { body: 'Hello {node}' });
  assert.deepEqual(calls[6].body, { body: 'Hello {node}' });
  assert.equal(calls[1].headers['x-csrf-token'], 'fixture-csrf');
});

test('a manual test follows the command to its result and reports a failed command plainly', async t => {
  const { ST, control, data } = await setup(t);
  await ST.load();
  const progress = [];
  const result = await ST.runTest(data.node.id, p => progress.push(p));
  assert.equal(result.id, data.result.id); assert.equal(result.ts, Date.parse(data.result.ts));
  assert.equal(progress.at(-1).pct, 100); assert.equal(progress.at(-1).phase, 'done');
  control.commandFails = true;
  const failed = await ST.runTest(data.node.id);
  assert.deepEqual({ status: failed.status, error: failed.error }, { status: 'failed', error: 'speedtest: network is down' });
});

test('polling waits for pending commands and deliveries and gives up after its time limit', async t => {
  const { ST, control, context, data } = await setup(t);
  await ST.load();
  const real = context.setTimeout; context.setTimeout = fn => real(fn, 1);
  control.pending = 2;
  const seen = [];
  const result = await ST.runTest(data.node.id, p => seen.push(p.phase));
  assert.equal(result.id, data.result.id); assert.ok(seen.includes('Testing download'));
  control.pending = 2;
  assert.equal((await ST.testNotification('webhook')).status, 'sent');
  const vm = await import('node:vm');
  vm.runInContext('var clockNow = 1000000; Date.now = function () { clockNow += 400000; return clockNow; };', context);
  control.pending = 99;
  assert.match((await ST.runTest(data.node.id)).error, /did not answer in time/);
  control.pending = 99;
  const waiting = await ST.testNotification('webhook');
  assert.equal(waiting.status, 'pending');
  assert.match(waiting.error, /still pending/);
});

test('the idle refresh reloads only when nothing is being typed, no dialog is open and the tab is visible', async t => {
  const { ST, context, control } = await setup(t);
  await ST.load();
  const reloads = () => control.requests.filter(r => r.path === '/api/settings').length;
  const set = state => { context.document = { body: true, visibilityState: 'visible', activeElement: null, querySelector: () => null, ...state }; };
  let before = reloads();
  set({}); await ST.refreshWhenIdle(); assert.equal(reloads(), before + 1, 'idle page reloads');
  before = reloads();
  set({ activeElement: { tagName: 'INPUT' } }); assert.equal(ST.refreshWhenIdle(), null); assert.equal(reloads(), before, 'typing');
  set({ querySelector: () => ({}) }); assert.equal(ST.refreshWhenIdle(), null); assert.equal(reloads(), before, 'dialog open');
  set({ visibilityState: 'hidden' }); assert.equal(ST.refreshWhenIdle(), null); assert.equal(reloads(), before, 'hidden tab');
});

test('installation helpers probe, start, follow progress and fall back to the final state when the stream drops', async t => {
  const { ST, control, context, data } = await setup(t);
  await ST.load();
  const probe = await ST.probeMachine('192.0.2.7', 22);
  assert.equal(probe.fingerprint, 'SHA256:fixtureFingerprint0123456789');
  assert.deepEqual(control.requests.find(r => r.path === '/api/installer/probes').body, { host: '192.0.2.7', port: 22 });
  const job = await ST.startInstallation(data.node.id, 'uninstallations', probe, { host: '192.0.2.7', port: 22, user: 'u', auth: 'password', secret: 's' });
  assert.equal(job.status, 'pending');
  assert.ok(control.requests.some(r => r.path.endsWith('/uninstallations') && r.headers['idempotency-key']));

  const sources = [];
  context.EventSource = class { constructor(url) { this.url = url; this.listeners = {}; sources.push(this); } addEventListener(name, fn) { this.listeners[name] = fn; } close() { this.closed = true; } };
  const seen = [];
  const follow = ST.followInstallation(job.id, event => seen.push(event));
  const source = sources[0];
  assert.equal(source.url, '/api/installations/' + job.id + '/events');
  source.listeners.progress({ data: 'not json' });
  source.listeners.progress({ data: JSON.stringify({ id: '1', status: 'running', message: 'Working', pct: 20 }) });
  source.listeners.progress({ data: JSON.stringify({ id: '2', status: 'succeeded', message: 'Done', pct: 100 }) });
  assert.deepEqual(seen.map(e => e.id), ['1', '2']); assert.equal(source.closed, true);
  source.onerror(); // after the end the error handler stays quiet
  await new Promise(r => setTimeout(r, 20));
  assert.equal(seen.length, 2);
  follow.close();

  // A dropped stream: the final state is read from the job instead.
  const dropped = [];
  ST.followInstallation(job.id, event => dropped.push(event));
  sources[1].onerror();
  await new Promise(r => setTimeout(r, 50));
  assert.equal(dropped[0].status, 'succeeded'); assert.equal(dropped[0].id, 'final'); assert.equal(sources[1].closed, true);
  control.installFails = true;
  const failed = [];
  ST.followInstallation(job.id, event => failed.push(event));
  sources[2].onerror();
  await new Promise(r => setTimeout(r, 50));
  assert.equal(failed[0].status, 'failed'); assert.match(failed[0].message, /Sudo is not allowed/);
  // A job that is still running leaves the stream to reconnect by itself.
  control.status = 500;
  const quiet = [];
  ST.followInstallation(job.id, event => quiet.push(event));
  sources[3].onerror();
  await new Promise(r => setTimeout(r, 50));
  assert.equal(quiet.length, 0);
});

test('quick successive writes to one resource run one after the other, each with a fresh ETag', async t => {
  const { ST, control } = await setup(t);
  await ST.load();
  control.requests.length = 0;
  await Promise.all([ST.setSettings({ range: '24h' }), ST.setSettings({ range: '30d' }), ST.setSettings({ range: '7d' })]);
  const steps = control.requests.filter(r => r.path === '/api/settings').map(r => r.method);
  assert.equal(steps.filter(m => m === 'PUT').length, 3);
  // Every write is preceded by its own read of the ETag and the next read only starts after the previous write.
  assert.equal(steps[0], 'GET');
  for (let i = 0; i < steps.length; i++) if (steps[i] === 'PUT') assert.equal(steps[i - 1], 'GET', 'a write directly follows its own ETag read: ' + steps.join(','));
});

test('a write refused with 412 is retried once with a fresh ETag, and a second refusal is reported', async t => {
  const { ST, control } = await setup(t);
  await ST.load();
  control.requests.length = 0; control.failWrites = 1;
  await ST.setSettings({ range: '30d' });
  assert.equal(control.requests.filter(r => r.path === '/api/settings' && r.method === 'PUT').length, 2, 'one refused write and one retry');
  control.failWrites = 2;
  await assert.rejects(ST.setSettings({ range: '24h' }), error => error.status === 412);
  control.failWrites = 1; control.failWriteStatus = 409;
  await assert.rejects(ST.setSettings({ range: '7d' }), error => error.status === 409, 'only 412 is retried');
});

test('changing the password posts both passwords to the center', async t => {
  const { ST, control } = await setup(t);
  await ST.load();
  await ST.changePassword('current one', 'a much longer new passphrase');
  const call = control.requests.filter(r => r.path === '/api/auth/password' && r.method === 'POST').at(-1);
  assert.deepEqual(call.body, { currentPassword: 'current one', newPassword: 'a much longer new passphrase' });
});
test('a reviewed quick schedule edit rejects a changed primary and a 412 after the read, without retrying', async t => {
  const { ST, data } = await setup(t);
  await ST.load();
  const node = ST.node(data.node.id), path = '/api/schedules/' + data.node.id;
  const row = ST.scheduleInfo().nodes.find(x => x.nodeId === data.node.id);
  const reviewed = ST.engineScheduleSnapshot(node);
  const request = ST.api.request, calls = [];
  let primary = node.primaryEngine === 'librespeed' ? 'ookla' : 'librespeed';
  ST.api.request = async (p, options = {}) => {
    if (p !== path) return request(p, options);
    calls.push((options.method || 'GET') + ' ' + (options.ifMatch || ''));
    if (!options.method) return { data: { ...row, engine: primary, engines: [row] }, etag: '"v1"' };
    throw Object.assign(new Error('Precondition failed'), { status: 412 });
  };
  const tuple = { interval: 60, offset: 0, enabled: true };
  await assert.rejects(ST.saveSchedule(data.node.id, tuple, reviewed), error => error.status === 412);
  assert.deepEqual(calls, ['GET '], 'a successor primary is never overwritten');
  primary = node.primaryEngine; calls.length = 0;
  await assert.rejects(ST.saveSchedule(data.node.id, tuple, reviewed), error => error.status === 412);
  assert.deepEqual(calls, ['GET ', 'PUT "v1"'], 'a change between read and write fails once without a refreshed retry');
});
test('ISP plans are requested for a known ISP and never requested without one', async t => {
  const { ST, control, data } = await setup(t);
  await ST.load();
  assert.equal((await ST.listISPPlans('')).length, 0); assert.equal((await ST.listISPPlans(undefined)).length, 0);
  assert.equal(control.requests.some(r => r.path.endsWith('/plans')), false);
  const plans = await ST.listISPPlans(data.isp.id);
  assert.equal(control.requests.at(-1).path, '/api/isps/' + encodeURIComponent(data.isp.id) + '/plans');
  assert.equal(plans.id, data.isp.id);
});
test('a schedule save still resolves when the schedule list cannot refresh, and reports the remote error', async t => {
  const { ST, control, data } = await setup(t);
  await ST.load();
  const seen = [];
  ST.on('remote', () => seen.push(ST.remote));
  control.failPaths.add('/api/schedules');
  const saved = await ST.saveSchedule(data.node.id, { interval: 45, offset: 1, enabled: true });
  assert.equal(saved.config.interval, 45);
  assert.equal(control.requests.some(r => r.method === 'PUT' && r.path === '/api/schedules/' + data.node.id), true);
  assert.equal(ST.remote.status, 'error'); assert.equal(ST.remote.error.status, 500);
  assert.equal(seen.length, 1); assert.equal(seen[0].status, 'error');
});
// A fake command center for the event-template test flow: the test is accepted, then each poll gets the next status.
function templateTestCenter(pollStatuses) {
  const requests = [];
  const fetch = async (url, init = {}) => {
    const method = init.method || 'GET', headers = new Headers(init.headers);
    requests.push({ method, path: url.pathname, idempotencyKey: headers.get('Idempotency-Key'), csrf: headers.get('X-CSRF-Token') });
    if (url.pathname === '/api/auth/me') return Response.json(envelope({ user: { id: 'owner' }, csrfToken: 'fake-csrf', expiresAt: null }));
    if (method === 'POST') return Response.json(envelope({ id: 'delivery-1', eventId: null, channel: 'webhook', status: 'pending', attempts: 0, createdAt: null, lastAttempt: null, error: null }, {}, 202), { status: 202 });
    if (!pollStatuses.length) throw new Error('unexpected extra poll');
    const next = pollStatuses.shift();
    if (next === 'error') return Response.json(problem(500), { status: 500 });
    return Response.json(envelope({ id: 'delivery-1', eventId: null, channel: 'webhook', status: next, attempts: 1, createdAt: null, lastAttempt: null, error: next === 'failed' ? 'the receiver answered 500' : null }));
  };
  return { fetch, requests };
}
test('an event template test is queued, then polled one second apart until the delivery is sent', async () => {
  const center = templateTestCenter(['pending', 'sent']);
  const { ST, context } = runtime('http://localhost', { fetch: center.fetch });
  const waits = [];
  context.setTimeout = (fn, ms) => { waits.push(ms); fn(); return 0; };
  const delivery = await ST.sendEventTemplateTest('test.success', 'telegram');
  assert.equal(delivery.status, 'sent');
  const queued = center.requests.find(r => r.method === 'POST');
  assert.equal(queued.path, '/api/notifications/events/test.success/tests/telegram');
  assert.equal(queued.csrf, 'fake-csrf'); assert.ok(queued.idempotencyKey);
  assert.deepEqual(center.requests.filter(r => r.path.startsWith('/api/notifications/deliveries/')).map(r => r.path),
    ['/api/notifications/deliveries/delivery-1', '/api/notifications/deliveries/delivery-1']);
  assert.deepEqual(waits, [1000]);
});
test('an event template test resolves with a failed delivery and rejects when a poll fails', async () => {
  const failing = templateTestCenter(['failed']);
  const failed = runtime('http://localhost', { fetch: failing.fetch });
  failed.context.setTimeout = fn => { fn(); return 0; };
  const delivery = await failed.ST.sendEventTemplateTest('test.success', 'webhook');
  assert.deepEqual({ status: delivery.status, error: delivery.error }, { status: 'failed', error: 'the receiver answered 500' });
  const broken = templateTestCenter(['error']);
  const { ST, context } = runtime('http://localhost', { fetch: broken.fetch });
  context.setTimeout = fn => { fn(); return 0; };
  await assert.rejects(ST.sendEventTemplateTest('test.success', 'webhook'), error => error.status === 500);
});
test('an event template test still pending after 30 seconds stays pending without waiting in real time', async () => {
  const center = templateTestCenter(['pending', 'pending']);
  const { ST, context } = runtime('http://localhost', { fetch: center.fetch });
  const vm = await import('node:vm');
  const waits = [];
  context.setTimeout = (fn, ms) => { waits.push(ms); fn(); return 0; };
  vm.runInContext('var templateClock = 0; Date.now = function () { templateClock += 16000; return templateClock; };', context);
  const delivery = await ST.sendEventTemplateTest('test.success', 'webhook');
  assert.deepEqual({ status: delivery.status, error: delivery.error }, { status: 'pending', error: 'Delivery is still pending. Check Delivery history.' });
  assert.equal(center.requests.filter(r => r.path.startsWith('/api/notifications/deliveries/')).length, 2);
  assert.deepEqual(waits, [1000]);
});

test('shared Telegram test polling preserves submitted and uncertain outcomes', async () => {
  const uncertainCenter = templateTestCenter(['submitted', 'uncertain']);
  const uncertain = runtime('http://localhost', { fetch: uncertainCenter.fetch });
  uncertain.context.setTimeout = fn => { fn(); return 0; };
  assert.equal((await uncertain.ST.sendEventTemplateTest('test.success', 'telegram')).status, 'uncertain');

  const submittedCenter = templateTestCenter(['submitted', 'submitted']);
  const submitted = runtime('http://localhost', { fetch: submittedCenter.fetch });
  submitted.context.setTimeout = fn => { fn(); return 0; };
  const vm = await import('node:vm');
  vm.runInContext('var submittedClock = 0; Date.now = function () { submittedClock += 16000; return submittedClock; };', submitted.context);
  const outcome = await submitted.ST.testNotification('telegram');
  assert.equal(outcome.status, 'submitted');
  assert.match(outcome.error, /still processing/);

  const pendingCenter = templateTestCenter(['pending', 'pending']);
  const pending = runtime('http://localhost', { fetch: pendingCenter.fetch });
  pending.context.setTimeout = fn => { fn(); return 0; };
  vm.runInContext('var pendingClock = 0; Date.now = function () { pendingClock += 16000; return pendingClock; };', pending.context);
  const waiting = await pending.ST.testNotification('telegram');
  assert.equal(waiting.status, 'pending', 'a recoverable delivery must not become a false failure');
  assert.match(waiting.error, /still pending/);
});

test('AC4 node details flag a missing primary only after explicit capabilities', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const node = { primaryEngine: 'ookla' };
  assert.equal(ST.missingPrimary(node), false);
  node.engines = ['librespeed'];
  assert.equal(ST.missingPrimary(node), true);
  node.primaryEngine = 'librespeed';
  assert.equal(ST.missingPrimary(node), false);
  node.engines = [];
  assert.equal(ST.missingPrimary(node), true);
});

test('offline summaries explain the heartbeat policy for legacy and current rules', () => {
  const { ST } = runtime('http://localhost');
  for (const threshold of [{ op: '>', value: 3 }, { op: '=', value: 1 }]) {
    const rule = { metric: 'offline', ...threshold, forTests: 1 };
    ST.i18n.setLanguage('en');
    assert.equal(ST.ruleText(rule), 'No heartbeat for three scheduled intervals');
    ST.i18n.setLanguage('vi');
    assert.equal(ST.ruleText(rule), 'Không nhận được tín hiệu từ node trong ba chu kỳ theo lịch');
  }
});

test('a stale editor cannot overwrite another edit with a fresh ETag', async t => {
  const { ST, data, control } = await setup(t);
  const opened = { ...data.rule };
  data.rule.name = 'Renamed elsewhere';
  await assert.rejects(ST.saveRule({ ...opened, value: 20 }, opened), { status: 409 });
  assert.equal(control.requests.filter(r => r.method === 'PUT').length, 0);
});

test('AC3 a switch updates only enabled and keeps the rule as read, including its engine', async t => {
  const { ST, data, control } = await setup(t);
  data.rule.engine = 'librespeed';
  await ST.setRuleEnabled({ ...data.rule }, false);
  const put = control.requests.find(r => r.method === 'PUT');
  assert.equal(put.headers['if-match'], '"fixture-v1"');
  const { id, ...current } = data.rule;
  assert.deepEqual(put.body, { ...current, enabled: false });
});

test('demo switches persist a new snapshot and unrecognized local rule names stay legible', () => {
  const { ST, storage } = runtime('http://localhost', { demo: true });
  const rule = ST.rules()[0];
  ST.setRuleEnabled(rule, false);
  assert.equal(rule.enabled, true, 'the original object was not mutated');
  const reload = runtime('http://localhost', { demo: true, storage });
  assert.equal(reload.ST.rules().find(r => r.id === rule.id).enabled, false);
  assert.equal(ST.ruleText({ metric: 'custom_metric' }), 'custom_metric');
});

test('AC3 demo deletion accepts the rule as shown or its ID', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const [first, second] = ST.rules();
  ST.deleteRule(first);
  ST.deleteRule(second.id);
  assert.ok(!ST.rules().some(r => r.id === first.id || r.id === second.id));
});

test('JOOST-250: a queued webhook test returns its delivery ID and following it stops polling once aborted', async () => {
  const center = templateTestCenter(['pending', 'sent']);
  const { ST, context } = runtime('http://localhost', { fetch: center.fetch });
  const timers = [];
  let timerScheduled;
  const scheduled = new Promise(resolve => { timerScheduled = resolve; });
  context.setTimeout = (fn, ms) => { timers.push({ fn, ms }); timerScheduled(); return timers.length; };
  context.clearTimeout = () => {};

  const requestId = globalThis.crypto.randomUUID();
  const returnedId = await ST.queueTestNotification('webhook', requestId);
  assert.equal(returnedId, 'delivery-1');
  const posts = center.requests.filter(r => r.method === 'POST');
  assert.equal(posts.length, 1);
  assert.equal(posts[0].idempotencyKey, requestId);
  assert.equal(posts[0].csrf, 'fake-csrf');

  const controller = new AbortController();
  const outcome = ST.followNotificationTest(returnedId, controller.signal).then(
    () => { throw new Error('followNotificationTest resolved after abort'); },
    error => error,
  );
  await scheduled;
  const deliveryPath = '/api/notifications/deliveries/delivery-1';
  assert.equal(center.requests.filter(r => r.method === 'GET' && r.path === deliveryPath).length, 1);

  controller.abort();
  timers[0].fn();
  const error = await outcome;
  assert.equal(error.name, 'AbortError');
  assert.equal(controller.signal.aborted, true);

  assert.equal(center.requests.filter(r => r.method === 'POST').length, 1);
  assert.equal(center.requests.filter(r => r.method === 'GET' && r.path === deliveryPath).length, 1);
});

test('JOOST-250 the setup wizard reviews the effective schedule before enabling measurements', async () => {
  const { ST } = runtime('http://localhost');
  const config = { interval: 45, offset: 10, enabled: false };
  ST.api.request = async path => {
    assert.equal(path, '/api/schedules/node%2Ffixture');
    return {
      data: {
        engine: 'librespeed',
        config,
        engines: [
          { engine: 'librespeed', config },
          { engine: 'ookla', config: { interval: 60, offset: 0, enabled: true } },
        ],
      },
    };
  };
  const review = await ST.reviewNodeSchedule('node/fixture');
  assert.deepEqual(review.config, config);
  assert.deepEqual(JSON.parse(review.reviewed), {
    primary: 'librespeed',
    engines: [
      ['librespeed', 45, 10, false],
      ['ookla', 60, 0, true],
    ],
  });
});

test('JOOST-250 first-result observation retries a missing result and surfaces other errors', async () => {
  const { ST, context } = runtime('http://localhost');
  const missing = Object.assign(new Error('not indexed yet'), { status: 404 });
  const unavailable = Object.assign(new Error('analysis unavailable'), { status: 503 });
  const replies = [missing, { id: 'result/one', ts: '2026-12-24T03:00:00Z', status: 'ok' }, unavailable];
  const requests = [];
  const waits = [];
  let refreshes = 0;
  ST.load = async () => { refreshes++; };
  context.setTimeout = (fn, ms) => {
    waits.push(ms);
    queueMicrotask(fn);
    return 1;
  };
  ST.api.request = async path => {
    requests.push(path);
    if (path === '/api/nodes/node%2Ffixture/commands/command%2Fone') {
      return { data: { status: 'succeeded', resultId: 'result/one' } };
    }
    assert.equal(path, '/api/results/result%2Fone');
    const reply = replies.shift();
    if (reply instanceof Error) throw reply;
    return { data: reply };
  };
  const result = await ST.followTest('node/fixture', 'command/one');
  assert.equal(result.id, 'result/one');
  assert.equal(result.ts, Date.parse('2026-12-24T03:00:00Z'));
  assert.deepEqual(waits, [1500]);
  assert.equal(refreshes, 1);
  await assert.rejects(ST.followTest('node/fixture', 'command/one'), error => error === unavailable);
  assert.deepEqual(waits, [1500], 'a non-404 response does not schedule another poll');
  assert.equal(requests.filter(path => path === '/api/results/result%2Fone').length, 3);
  assert.equal(replies.length, 0);
});

function quietConsole(t) {
  const seen = [];
  const warn = console.warn, error = console.error;
  console.warn = (...args) => { seen.push(args.map(String).join(' ')); warn.apply(console, args); };
  console.error = (...args) => { seen.push(args.map(String).join(' ')); error.apply(console, args); };
  t.after(() => { console.warn = warn; console.error = error; });
  return seen;
}

function bootstrapRuntime(extra) {
  const calls = [];
  const settings = { language: 'en', range: '7d', theme: 'dark', units: 'auto', timezone: 'browser', hour12: false, decimals: 1,
    retentionDays: 365, geoAutoUpdate: true, engine: 'ookla', maxConcurrent: 1, stagger: true, quietStart: '', quietEnd: '',
    notifyQuietStart: '', notifyQuietEnd: '', notifyQuietTimezone: 'UTC', notifyQuietCritical: true,
    centerUrl: 'http://center.test', geoKeyConfigured: false, enrollKeyConfigured: false, notify: {} };
  const page = rows => envelope(rows, { pagination: { current_page: 1, per_page: 100, total: rows.length, last_page: 1 } });
  const fetch = async (url, init) => {
    const requestID = init && init.headers && typeof init.headers.get === 'function' ? (init.headers.get('X-Request-ID') || '') : '';
    calls.push({ path: url.pathname + url.search, requestID });
    if (extra) {
      const special = await extra(url, init, calls);
      if (special) return special;
    }
    if (url.pathname === '/api/auth/me') {
      return Response.json(envelope({ user: { id: 'owner', email: 'owner@example.test', role: 'owner' }, csrfToken: 'csrf', expiresAt: new Date(Date.now() + 60000).toISOString() }));
    }
    if (url.pathname === '/api/settings') return Response.json(envelope(settings));
    if (url.pathname === '/api/alerts/summary') return Response.json(envelope({ events: [], openCount: 145, badgeCount: 12 }));
    if (url.pathname === '/api/isps') return Response.json(envelope([]));
    if (url.pathname === '/api/schedules') return Response.json(envelope({ rules: {}, nodes: [], clashes: [] }));
    return Response.json(page([]));
  };
  return { ...runtime('http://center.test', { fetch }), calls };
}

test('a sibling abort cannot replace the initiating bootstrap failure', async t => {
  const seen = quietConsole(t);
  const { ST, calls } = bootstrapRuntime(async (url, init) => {
    if (url.pathname === '/api/nodes') {
      return Response.json({ type: '/problems/test-500', title: 'HTTP 500', status: 500, detail: 'token=secret-node' }, { status: 500 });
    }
    if (url.pathname === '/api/results') {
      await new Promise((_resolve, reject) => {
        const abort = () => reject(Object.assign(new Error('aborted'), { name: 'AbortError' }));
        if (init.signal.aborted) abort();
        else init.signal.addEventListener('abort', abort, { once: true });
      });
    }
  });
  await ST.load();
  assert.equal(ST.remote.status, 'error');
  assert.equal(ST.remote.error.status, 500);
  assert.notEqual(ST.remote.error.name, 'AbortError');
  await new Promise(resolve => setImmediate(resolve));
  const history = ST.loadDiagnostics();
  const nodes = history.filter(entry => entry.operation === 'Nodes' && entry.reason === 'http');
  const canceled = history.filter(entry => entry.operation === 'Results' && entry.reason === 'canceled');
  assert.equal(nodes.length, 1);
  assert.equal(nodes[0].status, 500);
  assert.equal(nodes[0].id, calls.find(call => call.path.startsWith('/api/nodes')).requestID);
  assert.match(nodes[0].id, /^[0-9a-f]{32}$/);
  assert.equal(canceled.length, 1);
  assert.equal(canceled[0].status, null);
  assert.equal(canceled[0].id, calls.find(call => call.path.startsWith('/api/results')).requestID);
  assert.equal(JSON.stringify(history).includes('secret'), false);
  assert.equal(JSON.stringify(history).includes('/api/'), false);
  assert.equal(calls.some(call => call.path.startsWith('/api/alerts/events')), false);
  assert.deepEqual(seen, []);
});

test('a late bootstrap failure cannot replace a newer snapshot', async t => {
  const seen = quietConsole(t);
  let release;
  const gate = new Promise(resolve => { release = resolve; });
  let sessions = 0;
  const { ST, calls } = bootstrapRuntime(async url => {
    if (url.pathname === '/api/auth/me') sessions++;
    if (url.pathname === '/api/nodes' && sessions === 1) {
      await gate;
      return Response.json({ type: '/problems/test-500', title: 'HTTP 500', status: 500, detail: 'late token=secret' }, { status: 500 });
    }
  });
  const first = ST.load();
  const started = Date.now();
  while (!calls.some(call => call.path.startsWith('/api/nodes'))) {
    if (Date.now() - started > 2000) throw new Error('timed out waiting for the first list');
    await new Promise(resolve => setTimeout(resolve, 5));
  }
  const staleID = calls.find(call => call.path.startsWith('/api/nodes')).requestID;
  assert.match(staleID, /^[0-9a-f]{32}$/);
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.openAlertTotal(), 145);
  assert.equal(ST.openEventCount(), 12);
  const active = ST.loadDiagnostics().map(entry => entry.id);
  release();
  await first;
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.events().length, 0);
  assert.equal(ST.openAlertTotal(), 145);
  assert.equal(ST.openEventCount(), 12);
  assert.equal(ST.loadDiagnostics().some(entry => entry.id === staleID), false);
  assert.deepEqual(ST.loadDiagnostics().map(entry => entry.id), active);
  assert.equal(calls.some(call => call.path.startsWith('/api/alerts/events')), false);
  assert.ok(calls.some(call => call.path.startsWith('/api/alerts/summary')));
  assert.deepEqual(seen, []);
});

test('a late stale 401 must not sign out the current view', async t => {
  const seen = quietConsole(t);
  let release;
  const gate = new Promise(resolve => { release = resolve; });
  let sessions = 0;
  const { ST, context, calls } = bootstrapRuntime(async url => {
    if (url.pathname === '/api/auth/me') {
      sessions++;
      if (sessions === 1) {
        await gate;
        return Response.json({ title: 'HTTP 401', status: 401, detail: 'expired token=secret' }, { status: 401 });
      }
    }
  });
  const first = ST.load();
  const started = Date.now();
  while (sessions < 1) {
    if (Date.now() - started > 2000) throw new Error('timed out waiting for the first session');
    await new Promise(resolve => setTimeout(resolve, 5));
  }
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.session.user().id, 'owner');
  assert.notEqual(context.location.hash, '#/signin');
  assert.equal(ST.openAlertTotal(), 145);
  assert.equal(ST.openEventCount(), 12);
  const active = ST.loadDiagnostics().map(entry => ({ ...entry }));
  const staleID = calls.find(call => call.path.startsWith('/api/auth/me')).requestID;
  assert.match(staleID, /^[0-9a-f]{32}$/);
  release();
  await first;
  assert.equal(ST.remote.status, 'ready');
  assert.equal(ST.session.user() && ST.session.user().id, 'owner');
  assert.notEqual(context.location.hash, '#/signin');
  assert.equal(ST.openAlertTotal(), 145);
  assert.equal(ST.openEventCount(), 12);
  assert.equal(ST.events().length, 0);
  assert.equal(ST.loadDiagnostics().some(entry => entry.id === staleID), false);
  assert.deepEqual(ST.loadDiagnostics(), active);
  assert.equal(calls.some(call => call.path.startsWith('/api/alerts/events')), false);
  assert.deepEqual(seen, []);
});

test('an invalid alert summary uses the shared invalid response message', async t => {
  const { ST } = await setup(t);
  const request = ST.api.request;
  t.after(() => { ST.api.request = request; });
  ST.api.request = (path, options) => {
    if (path === '/api/alerts/summary') return Promise.resolve(envelope({ events: null, openCount: 1, badgeCount: 1 }));
    return request.call(ST.api, path, options);
  };
  await ST.load();
  assert.equal(ST.remote.status, 'error');
  assert.equal(ST.remote.error.message, 'The command center returned an invalid response. Please retry.');
  assert.equal(ST.i18n.t('The command center returned an invalid response. Please retry.'), 'The command center returned an invalid response. Please retry.');
  ST.i18n.setLanguage('vi');
  assert.equal(ST.i18n.t('The command center returned an invalid response. Please retry.'), 'Trung tâm điều khiển trả về phản hồi không hợp lệ. Vui lòng thử lại.');
});
