import assert from 'node:assert/strict';
import { chromium } from 'playwright';

import { trackCoverage } from '../lib/v8cov.mjs';
import { envelope, startServer } from '../ui-fixtures/server.mjs';

const server = await startServer();
let browser;
let releaseHeld;
let coverage;
try {
  browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT
    ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
    : await chromium.launch({
      headless: true,
      ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE
        ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}),
    });
  const page = await browser.newPage();
  coverage = await trackCoverage(page);
  const pageErrors = [];
  page.on('pageerror', error => pageErrors.push(error.message));

  const nodeId = 'node-contract';
  const oldToken = 'fixture-token-before-retry';
  const newToken = 'fixture-token-after-retry';
  const path = '/api/v1/nodes/' + nodeId + '/install-token';
  const keys = [];
  let enrolled = false;
  let observedHeld;
  const held = new Promise(resolve => { releaseHeld = resolve; });
  const observed = new Promise(resolve => { observedHeld = resolve; });

  await page.route('**/api/nodes/' + nodeId, async route => {
    if (route.request().method() !== 'GET') return route.fallback();
    const response = await route.fetch();
    const json = await response.json();
    Object.assign(json.data, {
      enabled: enrolled,
      engines: [],
      lastSeen: enrolled ? new Date().toISOString() : null,
    });
    await route.fulfill({ response, json });
  });
  await page.route('**' + path, async route => {
    assert.equal(route.request().method(), 'POST');
    keys.push(route.request().headers()['idempotency-key']);
    if (keys.length === 2) {
      observedHeld();
      await held;
      return route.fulfill({
        status: 503,
        contentType: 'application/problem+json',
        json: { title: 'Unavailable', status: 503, detail: 'Fixture retry required' },
      });
    }
    await route.fulfill({
      status: 201,
      json: {
        success: true, code: 201, message: 'Created',
        data: { nodeId, token: keys.length === 1 ? oldToken : newToken, name: "contract's node" },
        meta: {}, errors: null,
      },
    });
  });
  await page.goto(new URL('/#/nodes', server.origin).href);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await page.evaluate(id => ST.session.saveNodeSetup({ nodeId: id, commandId: '', startedAt: Date.now() }), nodeId);
  await page.getByRole('button', { name: 'Add a node' }).first().click();
  const dialog = page.getByRole('dialog', { name: 'Add a node' });
  await dialog.getByRole('button', { name: 'Resume existing setup' }).click();
  const issue = dialog.getByRole('button', { name: 'Get a new install command' });
  await issue.waitFor();
  assert.deepEqual(keys, [], 'opening and resuming the wizard do not issue tokens');

  await issue.click();
  await dialog.getByText(oldToken).first().waitFor();
  const command = await dialog.getByText(oldToken).first().innerText();
  assert.ok(command.includes("--name 'contract'\\''s node'"), 'the command safely quotes the node name');
  await issue.click();
  await observed;
  assert.equal(await dialog.getByText(oldToken).count(), 0, 'the old command is gone before the next reply');
  releaseHeld();

  await dialog.getByRole('alert').filter({ hasText: 'The request did not complete' }).waitFor();
  await issue.click();
  await dialog.getByText(newToken).first().waitFor();
  assert.equal(keys.length, 3);
  assert.ok(keys[0] && keys[1]);
  assert.notEqual(keys[0], keys[1]);
  assert.equal(keys[1], keys[2], 'the retry preserves its request key');
  const stored = await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }]));
  for (const secret of [oldToken, newToken, ...keys]) {
    assert.ok(!stored.includes(secret), 'temporary tokens and keys stay out of browser storage');
  }

  enrolled = true;
  await dialog.getByText(newToken).waitFor({ state: 'detached' });
  await issue.waitFor({ state: 'detached' });
  assert.equal(keys.length, 3);
  // A committed create whose response was lost must resume without another mutation.
  await page.evaluate(() => ST.session.saveNodeSetup(null));
  const createURL = server.origin + '/api/nodes';
  const recoveredID = 'node-recovered-create';
  const recoveredName = 'Test lost create';
  let acceptedNode;
  let acceptedCreates = 0;
  await page.route(url => url.origin === server.origin && url.pathname === '/api/nodes', async route => {
    if (route.request().method() === 'POST') {
      const response = await route.fetch();
      assert.equal(response.status(), 201);
      const { node } = (await response.json()).data;
      acceptedNode = { ...node, id: recoveredID, enabled: false, engines: [], lastSeen: null, latest: null, latestGood: null };
      acceptedCreates++;
      return route.abort();
    }
    if (!acceptedNode) return route.continue();
    const response = await route.fetch();
    const json = await response.json();
    json.data.push(acceptedNode);
    return route.fulfill({ response, json });
  });
  await page.route(createURL + '/' + recoveredID, route =>
    route.fulfill({ json: envelope(acceptedNode) }));
  const openWizard = async () => {
    await page.getByRole('button', { name: 'Add a node' }).first().click();
    return page.getByRole('dialog', { name: 'Add a node' });
  };

  await page.reload();
  await page.waitForFunction(() => ST.remote.status === 'ready');
  let create = await openWizard();
  await create.getByLabel('Node name').fill(recoveredName);
  await create.getByLabel('Expected download').fill('100');
  await create.getByLabel('Expected upload').fill('50');
  const dropped = page.waitForEvent('requestfailed', request => request.url() === createURL && request.method() === 'POST');
  await create.getByRole('button', { name: 'Continue' }).click();
  const lostRequest = await dropped;
  assert.equal(acceptedCreates, 1);
  const pending = await page.evaluate(() => JSON.parse(sessionStorage.getItem('speedtest.node-create.' + ST.session.user().id)));
  assert.deepEqual(Object.keys(pending).sort(), ['name', 'startedAt']);
  assert.equal(pending.name, recoveredName);
  const createKey = lostRequest.headers()['idempotency-key'];
  assert.ok(createKey);
  const browserStorage = await page.evaluate(() => JSON.stringify({ ...sessionStorage, ...localStorage }));
  assert.ok(!browserStorage.includes(createKey));
  assert.ok(!browserStorage.includes('fixture-issuance-only'));

  const requestsAfterCreate = server.control.requests.length;
  await page.reload();
  await page.waitForFunction(() => ST.remote.status === 'ready');
  create = await openWizard();
  const observedExisting = page.waitForResponse(response => response.url() === createURL + '/' + recoveredID);
  await create.getByRole('button', { name: 'Resume existing setup' }).click();
  assert.equal((await observedExisting).status(), 200);
  await create.getByRole('button', { name: 'Get a new install command' }).waitFor();
  assert.equal(await page.evaluate(() => ST.session.nodeSetup()?.nodeId), recoveredID);
  assert.equal(await page.evaluate(() => ST.session.pendingNodeSetup()), null);
  assert.equal(acceptedCreates, 1);
  assert.ok(server.control.requests.slice(requestsAfterCreate).every(request => request.method === 'GET'),
    'resume sends no second create, install, notification, or test request');

  await page.evaluate(() => {
    ST.session.saveNodeSetup(null);
    ST.session.savePendingNodeSetup({ name: 'Node that did not commit', startedAt: Date.now() });
  });
  await page.reload();
  await page.waitForFunction(() => ST.remote.status === 'ready');
  create = await openWizard();
  await create.getByLabel('Node name').waitFor();
  assert.equal(await create.getByRole('button', { name: 'Resume existing setup' }).count(), 0,
    'an unmatched pending name leaves the new node form available');
  assert.equal(acceptedCreates, 1);

  assert.deepEqual(pageErrors, []);
  console.log('PASS pre-enrollment resume: explicit issuance, safe command, same-key retry and removal after enrollment');
} finally {
  releaseHeld?.();
  try {
    await coverage?.finish('pre-enrollment-resume');
  } finally {
    try { await browser?.close(); } finally { await server.close(); }
  }
}
