// Run on the host. The fake server and browser use only a disposable loopback port.
import { chromium } from 'playwright';
import assert from 'node:assert/strict';
import { mkdir } from 'node:fs/promises';
import { startServer } from '../ui-fixtures/server.mjs';
import { trackCoverage } from '../lib/v8cov.mjs';

const server = await startServer();
let browser;
try {
  browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ?
    await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT) :
    await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ?
      { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
} catch (error) { await server.close(); throw error; }
const routes = ['/', '/nodes', '/nodes/node-contract', '/history', '/stats', '/network', '/isps', '/schedules', '/alerts', '/settings'];
const diagnostics = [];
const page = await browser.newPage();
const coverage = await trackCoverage(page);
page.on('pageerror', error => diagnostics.push(error.message));
page.on('console', message => { if (['error', 'warning'].includes(message.type())) diagnostics.push(message.text()); });
const goto = async (route, demo = false) => {
  await page.goto(`${server.origin}/${demo ? '?demo=1' : ''}#${route}`);
  if (!demo) await page.waitForFunction(() => ST.remote.status === 'ready');
  await page.locator('#view h1').waitFor();
  assert.equal(await page.getByText('Something went wrong', { exact: true }).count(), 0);
};
try {
  await mkdir('.tmp/ui-smoke', { recursive: true });
  for (let run = 1; run <= 3; run++) {
    for (const demo of [true, false]) {
      for (const route of routes) {
        const path = demo && route === '/nodes/node-contract' ? '/nodes/n1' : route;
        await goto(path, demo);
        const text = await page.locator('#view').innerText();
        assert.ok(text.trim().length > 20, `empty ${path}`);
      }
      for (const width of [390, 768, 1440]) {
        await page.setViewportSize({ width, height: 900 });
        for (const theme of ['dark', 'light']) {
          for (const route of routes) {
            await goto(demo && route === '/nodes/node-contract' ? '/nodes/n1' : route, demo);
            await page.evaluate(theme => { ST.state.settings.theme = theme; ST.emit('settings'); }, theme);
            assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false,
              `overflow ${route} ${width} ${theme} demo=${demo}`);
            assert.equal(await page.locator('.menu-btn').isVisible(), width <= 900);
            if (route === '/') {
              assert.ok(await page.locator('.chart .axis text').evaluateAll(labels => labels.filter(label => label.textContent === 'Mbps (G = Gbps)').every(label => label.getBBox().x >= 0)));
            }
            if (run === 1) await page.screenshot({ animations: 'disabled', path: `.tmp/ui-smoke/${demo ? 'demo' : 'api'}-${route.replaceAll('/', '_') || 'dashboard'}-${width}-${theme}.png` });
          }
        }
      }
    }
    console.log(`PASS smoke run ${run}: all 10 routes, demo/API, dark/light, 390/768/1440px`);
  }
  await goto('/isps', true);
  await page.getByRole('button', { name: /^Show trend for .* \(AS\d+\)$/ }).first().click();
  await page.locator('#view .grid-2 svg[role="img"]').waitFor();

  await goto('/isps', false);
  const ispSelect = () => page.getByRole('button', { name: 'Show trend for Fixture ISP (AS64500)' });
  await ispSelect().waitFor();
  server.control.empty = true;
  await ispSelect().click();
  await page.getByText('No samples').waitFor();
  server.control.empty = false;
  await ispSelect().click();
  await page.locator('#view .grid-2 svg[aria-label="Fixture ISP download trend"]').waitFor();
  const trendPath = `/api/isps/${server.data.isp.id}/trend`;
  server.control.failPaths.add(trendPath);
  await ispSelect().click();
  await page.getByText('Could not load trend').waitFor();
  server.control.failPaths.delete(trendPath);
  await ispSelect().click();
  await page.locator('#view .grid-2 svg[aria-label="Fixture ISP download trend"]').waitFor();

  server.control.failPaths.add('/api/isps');
  await page.getByRole('link', { name: 'Nodes', exact: true }).click();
  await page.waitForURL('**/#/nodes');
  await page.getByRole('link', { name: 'ISPs', exact: true }).click();
  await page.waitForURL('**/#/isps');
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await page.getByText('Could not load ISPs').waitFor();
  server.control.failPaths.delete('/api/isps');
  await page.getByRole('button', { name: 'Retry', exact: true }).click();
  await ispSelect().waitFor();

  // Mounts an isolated ST.ui.seg and records class|aria-selected per tab after each restore scenario.
  const recordSegRestoreStates = () => page.evaluate(() => {
    const host = document.body.appendChild(document.createElement('div'));
    try {
      const restores = [];
      const control = host.appendChild(ST.ui.seg(['a', 'b', 'c'], 'a', (value, restore) => restores.push(restore)));
      const tabs = [...control.querySelectorAll('[role="tab"]')];
      const snapshot = () => tabs.map(tab => `${tab.className}|${tab.getAttribute('aria-selected')}`).join(',');
      const states = [snapshot()];
      tabs[1].click();
      states.push(snapshot());
      restores[0]('a');
      states.push(snapshot());
      tabs[1].click();
      tabs[2].click();
      restores[1]('a');
      states.push(snapshot());
      host.remove();
      restores[2]('a');
      states.push(snapshot());
      return states;
    } finally {
      host.remove();
    }
  });
  assert.deepEqual(await recordSegRestoreStates(), [
    'on|true,|false,|false',
    '|false,on|true,|false',
    'on|true,|false,|false',
    '|false,|false,on|true',
    '|false,|false,on|true'
  ]);

  for (const route of routes) {
    // Delay each bootstrap so loading is observable on every route.
    server.control.delay = 50;
    await page.goto(`${server.origin}/?loading=${encodeURIComponent(route)}#${route}`);
    await page.locator('[data-load-state="loading"]').waitFor();
    await page.waitForFunction(() => ST.remote.status === 'ready');
    server.control.delay = 0;
    server.control.status = 500;
    await page.reload();
    await page.getByText('Could not load data', { exact: true }).waitFor();
    server.control.status = 0;
    const retry = page.getByRole('button', { name: 'Retry', exact: true });
    await retry.focus();
    assert.equal(await retry.evaluate(el => getComputedStyle(el).outlineStyle), 'solid');
    await page.keyboard.press('Enter');
    await page.waitForFunction(() => ST.remote.status === 'ready');
    await page.locator('#view h1').waitFor();
    server.control.empty = true;
    await page.reload();
    await page.waitForFunction(() => ST.remote.status === 'ready');
    assert.equal(await page.getByText('Something went wrong', { exact: true }).count(), 0);
    server.control.empty = false;
  }
  // JOOST-219: slot coverage export on the live fixture UI. Only /api/results/slots is intercepted (loopback page.route).
  await goto('/history', false);
  const isSlotUrl = url => url.pathname === '/api/results/slots';
  const slotCsv = 'node,engine,slot,status\nnode-contract,librespeed,2026-01-01T00:00:00Z,ok\n';
  const slotRequests = [];
  let slotMode = 'fail';
  await page.route(isSlotUrl, async route => {
    slotRequests.push({ method: route.request().method(), url: new URL(route.request().url()) });
    if (typeof slotMode === 'function') return slotMode(route);
    if (slotMode === 'fail') { slotMode = 'ok'; return route.fulfill({ status: 500, contentType: 'text/plain', body: 'fixture failure' }); }
    return route.fulfill({ status: 200, contentType: 'text/csv', body: slotCsv });
  });
  const nowMs = await page.evaluate(() => Math.floor(Date.now() / 60000) * 60000);
  const utc = ms => new Date(ms).toISOString().slice(0, 16);
  const day = 86400000;
  const openSlotButton = page.getByRole('button', { name: 'Export slot coverage', exact: true });
  const slotDialog = page.getByRole('dialog');
  const slotFrom = slotDialog.getByLabel('From (UTC)', { exact: true });
  const slotTo = slotDialog.getByLabel('To (UTC)', { exact: true });
  const slotSubmit = slotDialog.getByRole('button', { name: 'Download CSV', exact: true });
  const slotAlert = slotDialog.getByRole('alert');
  const slotAlertText = async () => { const text = (await slotAlert.innerText()).trim(); assert.equal(await slotAlert.count(), 1); return text; };
  await openSlotButton.click();
  await slotDialog.waitFor();
  await slotDialog.getByLabel('Coverage node', { exact: true }).selectOption(server.data.node.id);
  await slotDialog.getByLabel('Coverage engine', { exact: true }).selectOption('librespeed');
  for (const [start, end, message] of [
    ['', utc(nowMs - day), 'Enter both UTC times.'],
    [utc(nowMs - day), utc(nowMs - day), 'The end must be after the start.'],
    [utc(nowMs - 40 * day), utc(nowMs - day), 'The range can be at most 31 days.'],
    [utc(nowMs - day), utc(nowMs + 2 * day), 'The end cannot be in the future.']
  ]) {
    await slotFrom.fill(start);
    await slotTo.fill(end);
    await slotSubmit.click();
    assert.equal(await slotAlertText(), message);
    assert.equal(slotRequests.length, 0, `request sent for invalid window: ${message}`);
  }
  const slotStart = utc(nowMs - 2 * day), slotEnd = utc(nowMs - day);
  const slotExpected = [['node', server.data.node.id], ['engine', 'librespeed'], ['from', `${slotStart}:00.000Z`], ['to', `${slotEnd}:00.000Z`]];
  await slotFrom.fill(slotStart);
  await slotTo.fill(slotEnd);
  await slotSubmit.click();
  assert.equal(await slotAlertText(), 'Could not export slot coverage. Please retry.');
  assert.equal(slotRequests.length, 1, 'invalid windows must not have sent requests');
  assert.equal(slotRequests[0].method, 'GET');
  assert.deepEqual([...slotRequests[0].url.searchParams], slotExpected);
  assert.equal(await slotSubmit.isEnabled(), true);
  const [slotFile] = await Promise.all([page.waitForEvent('download'), slotSubmit.click()]);
  assert.equal(slotFile.suggestedFilename(), `speedtest-slot-coverage-librespeed-${slotStart.slice(0, 10)}.csv`);
  const slotChunks = [];
  for await (const chunk of await slotFile.createReadStream()) slotChunks.push(chunk);
  assert.equal(Buffer.concat(slotChunks).toString('utf8'), slotCsv);
  await slotDialog.waitFor({ state: 'hidden' });
  assert.equal(slotRequests.length, 2);
  assert.deepEqual([...slotRequests[1].url.searchParams], slotExpected);
  // Closing while a request is pending aborts it and leaves no error behind.
  const slotHeld = new Promise(resolve => { slotMode = resolve; });
  await openSlotButton.click();
  await slotDialog.waitFor();
  await slotFrom.fill(slotStart);
  await slotTo.fill(slotEnd);
  const slotAborted = page.waitForEvent('requestfailed', request => isSlotUrl(new URL(request.url())));
  await slotSubmit.click();
  const heldRoute = await slotHeld;
  assert.equal(await slotSubmit.isDisabled(), true);
  await slotDialog.getByRole('button', { name: 'Cancel', exact: true }).click();
  await slotDialog.waitFor({ state: 'hidden' });
  await slotAborted;
  await heldRoute.abort().catch(() => {});
  await page.unroute(isSlotUrl);
  assert.equal(slotRequests.length, 3);
  assert.equal(await page.getByText('Could not export slot coverage. Please retry.', { exact: true }).count(), 0);
  // HTTP errors deliberately emit browser resource errors; those are expected only in the error scenarios above.
  const unexpected = diagnostics.filter(message => !message.includes('Failed to load resource: the server responded with a status of 500'));
  assert.deepEqual(unexpected, []);
  server.control.status = 401;
  await page.reload();
  await page.waitForURL('**/#/signin');
  await page.getByRole('heading', { name: 'Sign in', exact: true }).waitFor();
  await coverage.finish('smoke');
  console.log('PASS loading/error/retry/empty on all routes; 401 redirects to sign-in; no unexpected console warnings/errors');
} finally {
  await browser.close(); await server.close();
}
