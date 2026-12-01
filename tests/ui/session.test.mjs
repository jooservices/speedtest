import { test } from 'node:test';
import assert from 'node:assert/strict';
import { runtime } from './runtime.mjs';
import { startServer, envelope } from '../ui-fixtures/server.mjs';

test('a missing, unknown or absent role is a viewer and only an owner can write', () => {
  const { ST } = runtime('http://center.test', { apiOnly: true });
  assert.equal(ST.session.user(), null);
  assert.equal(ST.can.write(), false);
  assert.equal(ST.session.label(), 'Role: Viewer');

  ST.session.apply({ id: 'user-1', email: 'plain@example.test' });
  assert.deepEqual(JSON.parse(JSON.stringify(ST.session.user())), { id: 'user-1', email: 'plain@example.test', role: 'viewer' });
  assert.equal(ST.can.write(), false);

  ST.session.apply({ id: 'user-1', email: 'plain@example.test', role: 'admin' });
  assert.equal(ST.session.user().role, 'viewer');
  assert.equal(ST.session.label(), 'Role: Viewer');

  ST.session.apply({ id: 'owner-1', email: 'owner@example.test', role: 'owner' });
  assert.equal(ST.session.user().role, 'owner');
  assert.equal(ST.can.write(), true);
  assert.equal(ST.session.label(), 'Role: Owner');

  ST.session.clear();
  assert.equal(ST.session.user(), null);
  assert.equal(ST.can.write(), false);
  assert.equal(ST.session.label(), 'Role: Viewer');
});

test('demo mode is an owner even when the account would be a viewer', () => {
  const { ST } = runtime('http://center.test', { demo: true, fetch: () => { throw new Error('demo fetched the API'); } });
  assert.equal(ST.demo, true);
  assert.equal(ST.session.user(), null);
  assert.equal(ST.can.write(), true);
  assert.equal(ST.session.label(), 'Role: Owner');
  ST.session.apply({ id: 'viewer-1', email: 'viewer@example.test', role: 'viewer' });
  assert.equal(ST.session.user().role, 'owner');
  assert.equal(ST.can.write(), true);
  assert.equal(ST.session.label(), 'Role: Owner');
});

test('the role label follows the interface language', () => {
  const { ST } = runtime('http://center.test', { apiOnly: true });
  ST.i18n.setLanguage('vi');
  assert.equal(ST.session.label(), 'Vai trò: Người xem');
  ST.session.apply({ id: 'owner-1', email: 'owner@example.test', role: 'owner' });
  assert.equal(ST.session.label(), 'Vai trò: Chủ sở hữu');
  ST.i18n.setLanguage('en');
  assert.equal(ST.session.label(), 'Role: Owner');
});

test('loading the session applies the role returned by auth/me', async (t) => {
  const server = await startServer();
  t.after(() => server.close());
  const { ST } = runtime(server.origin);
  await ST.load();
  assert.equal(ST.remote.status, 'ready');
  assert.deepEqual(JSON.parse(JSON.stringify(ST.session.user())), { id: 'owner', email: 'owner@example.com', role: 'owner' });
  assert.equal(ST.can.write(), true);
  assert.equal(ST.session.label(), 'Role: Owner');
});

test('viewer accounts are listed, created and removed through /api/viewers', async () => {
  const viewer = { id: 'viewer-1', email: 'viewer@example.test', createdAt: '2026-01-02T03:04:05Z' };
  const seen = [];
  const { ST } = runtime('http://center.test', { fetch: async (url, init) => {
    const path = new URL(url).pathname;
    const method = ((init && init.method) || 'GET').toUpperCase();
    seen.push({ path, method, body: init && init.body });
    if (path === '/api/auth/me') return Response.json(envelope({ csrfToken: 'csrf-token' }));
    if (path === '/api/viewers' && method === 'GET') return Response.json(envelope([viewer], { pagination: { current_page: 1, last_page: 1 } }));
    if (path === '/api/viewers' && method === 'POST') return Response.json(envelope(viewer, {}, 201), { status: 201 });
    if (path === '/api/viewers/viewer-1' && method === 'DELETE') return new Response(null, { status: 204 });
    throw new Error(`unexpected ${method} ${path}`);
  } });

  assert.deepEqual(JSON.parse(JSON.stringify(await ST.viewers.list())), [viewer]);
  assert.deepEqual(JSON.parse(JSON.stringify(await ST.viewers.create('viewer@example.test', 'viewer passphrase 120'))), viewer);
  await ST.viewers.remove(viewer.id);

  assert.equal(seen.some(call => call.method === 'GET' && call.path === '/api/viewers'), true);
  const created = seen.find(call => call.method === 'POST');
  assert.equal(created.path, '/api/viewers');
  assert.deepEqual(JSON.parse(created.body), { email: 'viewer@example.test', password: 'viewer passphrase 120' });
  assert.equal(seen.some(call => call.method === 'DELETE' && call.path === '/api/viewers/viewer-1'), true);
});
