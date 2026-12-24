import assert from 'node:assert/strict';
import { chromium } from 'playwright';

import { trackCoverage } from '../lib/v8cov.mjs';
import { startServer } from '../ui-fixtures/server.mjs';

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
