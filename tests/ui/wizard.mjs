// The add-node wizard against the contract fixture: SSH install with host-key confirmation, live progress and failure.
import { chromium } from 'playwright';
import assert from 'node:assert/strict';
import { startServer } from '../ui-fixtures/server.mjs';
import { trackCoverage } from '../lib/v8cov.mjs';

const server = await startServer();
const browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
  : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
const page = await browser.newPage();
const coverage = await trackCoverage(page);
const problems = [];
const EMAIL_ACCEPTED_TEXT = 'Test email accepted by the mail server. Delivery to the inbox is not confirmed.';
let activated = false, queuedID, resumeReady = false, delayedResult = false;
await page.route('**/api/nodes/node-contract/run', async route => {
  const response = await route.fetch();
  assert.equal(response.status(), 202);
  queuedID = route.request().headers()['idempotency-key'];
  await route.abort();
});
await page.route('**/api/nodes/node-contract/commands/*', async route => {
  const response = await route.fetch();
  const json = await response.json();
  assert.equal(new URL(route.request().url()).pathname.split('/').at(-1), queuedID);
  json.data.id = queuedID;
  if (!resumeReady) {
    json.data.status = 'pending';
    json.data.resultId = null;
  } else if (!delayedResult) {
    json.data.status = 'succeeded';
    json.data.resultId = null;
    delayedResult = true;
  }
  await route.fulfill({ response, json });
});
await page.route('**/api/nodes/node-contract', async route => {
  const response = await route.fetch();
  if (route.request().method() !== 'GET') return route.fulfill({ response });
  const json = await response.json();
  const created = server.control.requests.findLast(r => r.method === 'POST' && r.path === '/api/nodes');
  Object.assign(json.data, { name: created?.body.name || json.data.name, enabled: activated, engines: ['ookla', 'librespeed'] });
  await route.fulfill({ response, json });
});
await page.route('**/api/schedules/node-contract', async route => {
  const response = await route.fetch();
  if (route.request().method() !== 'PUT' || !route.request().postDataJSON().activate) return route.fulfill({ response });
  const request = route.request().postDataJSON();
  activated = true;
  const json = await response.json();
  const choice = request.engines[0];
  Object.assign(json.data, { engine: choice.engine, config: choice });
  await route.fulfill({ response, json });
});
page.on('pageerror', e => problems.push(e.message));

// JOOST-250: only email is enabled; other existing channel settings are kept but switched off.
const existingNotify = server.data.settings.notify ?? {};
server.data.settings.notify = Object.fromEntries(Object.entries(existingNotify).map(([channel, cfg]) =>
  [channel, channel === 'email' || !cfg || typeof cfg !== 'object' ? cfg : { ...cfg, on: false }]));
server.data.settings.notify.email = { ...existingNotify.email, on: true };

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
const notifyTestURL = server.origin + '/api/notifications/test/email';
let notifyTestID, notifyRoutePosts = 0;
await page.route(notifyTestURL, async route => {
  if (route.request().method() !== 'POST') return route.continue();
  notifyRoutePosts++;
  if (notifyRoutePosts > 1) return route.continue(); // a retry reaches the fixture, so the one-POST assertion fails
  const response = await route.fetch();
  assert.equal(response.status(), 202);
  notifyTestID = route.request().headers()['idempotency-key'];
  assert.match(notifyTestID ?? '', UUID);
  await route.abort();
});
const deliveryLookups = [];
page.on('request', r => {
  const { pathname } = new URL(r.url());
  if (r.method() === 'GET' && pathname.startsWith('/api/notifications/deliveries/')) deliveryLookups.push(pathname.split('/').at(-1));
});

let expectedDroppedResponse = 0, expectedDroppedNotify = 0;
page.on('console', m => {
  const dropped = m.type() === 'error' && m.text() === 'Failed to load resource: net::ERR_FAILED';
  if (dropped && m.location().url === server.origin + '/api/nodes/node-contract/run') expectedDroppedResponse++;
  else if (dropped && m.location().url === notifyTestURL) expectedDroppedNotify++;
  else if (['error', 'warning'].includes(m.type())) problems.push(m.text());
});


async function describeNode(name) {
  await page.goto(`${server.origin}/#/nodes`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await page.getByRole('button', { name: 'Add a node' }).first().click();
  const dialog = page.getByRole('dialog', { name: 'Add a node' });
  await dialog.getByLabel('Node name').fill(name);
  await dialog.getByLabel('Expected download').fill('100');
  await dialog.getByLabel('Expected upload').fill('50');
  await dialog.getByRole('button', { name: 'Continue' }).click();
  await dialog.getByLabel('Machine address').fill('192.0.2.7');
  await dialog.getByLabel('User name').fill('ubuntu');
  await dialog.getByLabel('Password', { exact: true }).fill('correct horse battery');
  return dialog;
}

try {
  // Happy path: probe, explicit fingerprint confirmation, installation with live progress, node online.
  let dialog = await describeNode('Wizard 1');
  await dialog.getByRole('button', { name: 'Check the machine' }).click();
  await dialog.getByText('SHA256:fixtureFingerprint0123456789').waitFor();
  assert.equal(server.control.requests.some(r => r.path.endsWith('/installations')), false, 'no credential may be sent before the fingerprint is confirmed');
  const probeCall = server.control.requests.find(r => r.path === '/api/installer/probes');
  assert.deepEqual(probeCall.body, { host: '192.0.2.7', port: 22 }, 'the probe carries no credential');
  assert.ok(probeCall.headers['idempotency-key']);
  assert.equal(server.control.requests.find(r => r.method === 'POST' && r.path === '/api/nodes').body.enabled, false);
  await dialog.getByRole('button', { name: 'Trust it and install' }).click();
  await dialog.getByText('Downloading the program').waitFor();
  await dialog.getByText('Wizard 1 is online').waitFor({ timeout: 10000 });
  const measurementConsent = dialog.getByRole('checkbox', { name: 'Allow speed tests from this node' });
  const startFirst = dialog.getByRole('button', { name: 'Enable tests and run the first test' });
  await startFirst.waitFor();
  assert.equal(await startFirst.isDisabled(), true);
  assert.equal(server.control.requests.some(r => r.path.endsWith('/run') || r.body?.activate), false);
  await dialog.getByLabel('Test engine').selectOption('librespeed');
  await measurementConsent.focus();
  await page.keyboard.press('Space');
  assert.equal(await measurementConsent.isChecked(), true);
  const observing = page.waitForResponse(r => r.url().includes('/api/nodes/node-contract/commands/') && r.request().method() === 'GET');
  await startFirst.click();
  await observing;
  const snapshot = await page.evaluate(() => {
    const key = Object.keys(sessionStorage).find(k => k.startsWith('speedtest.node-setup.'));
    return key && JSON.parse(sessionStorage.getItem(key));
  });
  assert.deepEqual(Object.keys(snapshot).sort(), ['commandId', 'nodeId', 'startedAt']);
  assert.equal(snapshot.commandId, queuedID);
  assert.equal(snapshot.nodeId, 'node-contract');
  assert.equal(typeof snapshot.startedAt, 'number');
  const activation = server.control.requests.find(r => r.method === 'PUT' && r.body?.activate);
  const run = server.control.requests.find(r => r.path.endsWith('/run'));
  assert.deepEqual(activation.body.engines, [{ engine: 'librespeed', interval: 30, offset: 0, enabled: true }]);
  assert.ok(activation.headers['if-match']);
  assert.ok(server.control.requests.indexOf(run) > server.control.requests.indexOf(activation));
  const install = server.control.lastInstall;
  assert.equal(install.fingerprint, 'SHA256:fixtureFingerprint0123456789');
  assert.equal(install.probeId, 'c0ffee00-0000-4000-8000-000000000001');
  assert.deepEqual({ ...install.ssh, secret: '(hidden)' }, { host: '192.0.2.7', port: 22, user: 'ubuntu', auth: 'password', secret: '(hidden)' });
  assert.ok(!(await page.content()).includes('correct horse battery'), 'the password never stays in the page');

  const trackedWrites = () => server.control.requests.filter(r =>
    r.path.endsWith('/run') || r.path.endsWith('/installations') || r.body?.activate || (r.method === 'POST' && r.path === '/api/nodes'));
  assert.equal(trackedWrites().length, 4);
  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'hidden' });
  await page.reload();
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await page.getByRole('button', { name: 'Add a node' }).first().click();
  dialog = page.getByRole('dialog', { name: 'Add a node' });
  resumeReady = true;
  await dialog.getByRole('button', { name: 'Resume existing setup' }).click();
  await dialog.getByText(/First result:/).waitFor();
  assert.equal(delayedResult, true, 'verified result can arrive after the command succeeds');
  assert.equal(trackedWrites().length, 4, 'resuming does not create, install, activate or run again');

  // JOOST-250: test email is only sent on request; a dropped 202 is recovered by lookup, not by resending.
  const notifyPosts = () => server.control.requests.filter(r => r.method === 'POST' && r.path === '/api/notifications/test/email');
  const setupState = () => page.evaluate(() => {
    const key = Object.keys(sessionStorage).find(k => k.startsWith('speedtest.node-setup.'));
    return key ? JSON.parse(sessionStorage.getItem(key)) : null;
  });
  assert.equal(notifyPosts().length, 0, 'no test notification before the user asks');
  assert.equal(notifyRoutePosts, 0);
  const notifyDropped = page.waitForEvent('requestfailed', r => r.url() === notifyTestURL);
  await dialog.getByRole('button', { name: 'Send test via Email' }).click();
  await notifyDropped;
  assert.equal(notifyPosts().length, 1, 'the fixture accepted exactly one test send');
  assert.deepEqual((await setupState())?.notification, { channel: 'email', id: notifyTestID },
    'only channel and id are stored for the pending notification');

  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'hidden' });
  await page.reload();
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await page.getByRole('button', { name: 'Add a node' }).first().click();
  dialog = page.getByRole('dialog', { name: 'Add a node' });
  const deliveryLookup = page.waitForResponse(r => r.request().method() === 'GET' &&
    r.url() === `${server.origin}/api/notifications/deliveries/${notifyTestID}`);
  await dialog.getByRole('button', { name: 'Resume existing setup' }).click();
  assert.equal((await deliveryLookup).status(), 200);
  await dialog.getByText(EMAIL_ACCEPTED_TEXT, { exact: true }).waitFor();
  assert.ok(deliveryLookups.length >= 1 && deliveryLookups.every(id => id === notifyTestID), 'lookups use the stored UUID only');
  assert.equal(notifyPosts().length, 1, 'resume looks the send up instead of sending again');
  assert.equal(notifyRoutePosts, 1);
  assert.equal(trackedWrites().length, 4, 'no new node, install, activation or test writes');

  await dialog.getByRole('button', { name: 'Done' }).click();
  await page.waitForFunction(() => !Object.keys(sessionStorage).some(k => k.startsWith('speedtest.node-setup.')));
  await dialog.getByRole('button', { name: 'Open node' }).click();

  // Rejected delivery: resume shows the receiver's refusal, offers Settings, and never resends.
  const rejectedNotifyID = '3f6c2a9e-8b14-4d7a-9e05-6a1c7d2b4f80';
  await page.evaluate(s => ST.session.saveNodeSetup(s),
    { ...snapshot, notification: { channel: 'email', id: rejectedNotifyID } });
  server.control.deliveryFails = true;
  await page.evaluate(() => { location.hash = '#/nodes'; });
  await page.waitForFunction(() => location.hash === '#/nodes' && ST.remote.status === 'ready');
  await page.getByRole('button', { name: 'Add a node' }).first().click();
  dialog = page.getByRole('dialog', { name: 'Add a node' });
  const rejectedLookup = page.waitForResponse(r => r.request().method() === 'GET' &&
    r.url() === `${server.origin}/api/notifications/deliveries/${rejectedNotifyID}`);
  await dialog.getByRole('button', { name: 'Resume existing setup' }).click();
  assert.equal((await rejectedLookup).status(), 200);
  await dialog.getByText('the receiver answered 500').waitFor();
  await dialog.getByRole('button', { name: 'Settings' }).click();
  await dialog.waitFor({ state: 'hidden' });
  assert.equal(await page.evaluate(() => location.hash), '#/settings');
  assert.equal(notifyPosts().length, 1, 'a rejected delivery is not sent again');
  assert.equal(notifyRoutePosts, 1);
  assert.equal(trackedWrites().length, 4, 'the rejection path writes nothing');
  server.control.deliveryFails = false;

  // Failure path: a plain-language reason, nothing left half installed, and a way back.
  server.control.installFails = true;
  dialog = await describeNode('Wizard 2');
  await dialog.getByRole('button', { name: 'Check the machine' }).click();
  await dialog.getByRole('button', { name: 'Trust it and install' }).click();
  await dialog.getByText('Sudo is not allowed for this account.').waitFor();
  await dialog.getByText('Nothing was left half-installed.').waitFor();
  await dialog.getByRole('button', { name: 'Back' }).click();
  await dialog.getByLabel('Machine address').waitFor();

  // Missing details are refused before anything is sent.
  await dialog.getByLabel('Machine address').fill('not a host!');
  await dialog.getByRole('button', { name: 'Check the machine' }).click();
  await dialog.getByText('Enter a valid IP address or host name for the machine.').waitFor();
  await page.keyboard.press('Escape');

  // Manual installation preserves the server's canonical name as one literal shell argument.
  const manualName = `Hà Nội's "Lab"`;
  dialog = await describeNode(' ' + manualName + ' ');
  await dialog.getByRole('button', { name: /I will run a command/ }).click();
  const installCommand = dialog.locator('pre').filter({ hasText: 'curl -fsSL' });
  await installCommand.waitFor();
  const command = await installCommand.textContent();
  assert.equal(command.split(' --name ')[1], `'Hà Nội'\\''s "Lab"'`, 'the canonical label is a literal shell word');
  await page.keyboard.press('Escape');

  // Removing a node: uninstall the program first, then delete the node, only after the machine confirms.
  server.control.installFails = false;
  const deletes = () => server.control.requests.filter(r => r.method === 'DELETE' && r.path.startsWith('/api/nodes/'));
  async function openRemoval() {
    await page.goto(`${server.origin}/#/nodes/node-contract`);
    await page.waitForFunction(() => ST.remote.status === 'ready');
    await page.getByRole('tab', { name: 'Settings' }).click();
    await page.getByRole('button', { name: /^Remove / }).click();
    return page.getByRole('dialog', { name: /^Remove / });
  }
  let removal = await openRemoval();
  await removal.getByLabel('Machine address').fill('192.0.2.7');
  await removal.getByLabel('User name').fill('ubuntu');
  await removal.getByLabel('Password', { exact: true }).fill('correct horse battery');
  await removal.getByRole('button', { name: 'Check the machine' }).click();
  await removal.getByText('SHA256:fixtureFingerprint0123456789').waitFor();
  assert.equal(deletes().length, 0, 'nothing is deleted before the machine is clean');
  await removal.getByRole('button', { name: 'Trust it and remove' }).click();
  await page.waitForFunction(() => location.hash === '#/nodes', null, { timeout: 10000 });
  assert.equal(server.control.lastInstallKind, 'uninstall');
  assert.equal(deletes().length, 1, 'the node is deleted once the removal succeeded');
  assert.ok(deletes()[0].query.get('confirm') === 'true');
  assert.ok(!(await page.content()).includes('correct horse battery'));

  // A removal that fails keeps the node and says how to finish by hand.
  server.control.installFails = true;
  removal = await openRemoval();
  await removal.getByLabel('Machine address').fill('192.0.2.7');
  await removal.getByLabel('User name').fill('ubuntu');
  await removal.getByLabel('Password', { exact: true }).fill('x');
  await removal.getByRole('button', { name: 'Check the machine' }).click();
  await removal.getByRole('button', { name: 'Trust it and remove' }).click();
  await removal.getByText('Sudo is not allowed for this account.').waitFor();
  await removal.getByText(/sudo speedtest-agent uninstall --all/).waitFor();
  assert.equal(deletes().length, 1, 'a failed removal must not delete the node');
  await removal.getByRole('button', { name: 'Remove from the dashboard anyway' }).click();
  await page.waitForFunction(() => location.hash === '#/nodes');
  assert.equal(deletes().length, 2);

  // Dashboard only: the one-line command is shown instead of any SSH step.
  server.control.installFails = false;
  removal = await openRemoval();
  await removal.getByRole('button', { name: /Only remove from the dashboard/ }).click();
  await removal.getByText('sudo speedtest-agent uninstall --all').waitFor();
  await removal.getByRole('button', { name: /^Remove Contract node/ }).click();
  await page.waitForFunction(() => location.hash === '#/nodes');
  assert.equal(deletes().length, 3);
  assert.equal(expectedDroppedResponse, 1, 'the requested fixture abort was observed');
  assert.equal(expectedDroppedNotify, 1, 'exactly one dropped test-email response was observed');
  assert.equal(notifyPosts().length, 1, 'only one test email POST over the whole run');
  assert.deepEqual(problems, [], 'no console problems');
  console.log('PASS wizard: SSH install with confirmation, live progress, failure and validation; node removal with uninstall');
} finally {
  await coverage.finish('wizard');
  await browser.close();
  await server.close();
}
