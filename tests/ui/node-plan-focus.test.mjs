import assert from 'node:assert/strict';
import test from 'node:test';
import { chromium } from 'playwright';
import { startServer } from '../ui-fixtures/server.mjs';

const plan = { id: 'plan-fixture', name: 'Fixture 100', advertisedDown: 100, advertisedUp: 50 };

async function openBrowser() {
  if (process.env.PW_TEST_CONNECT_WS_ENDPOINT) return chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT);
  const executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE;
  return chromium.launch({ headless: true, ...(executablePath ? { executablePath } : {}) });
}

// Opens node Settings from History through ST.openNodePlan while ST.listISPPlans is held open.
async function openHeldSettings(browser, t) {
  const server = await startServer();
  t.after(server.close);
  const { node, isp } = server.data;
  server.data.settings.language = 'en';
  node.isp = { id: isp.id, name: isp.name };
  node.ispPlanId = plan.id;
  const context = await browser.newContext({ serviceWorkers: 'block' });
  t.after(() => context.close());
  await context.route('**/*', route => new URL(route.request().url()).origin === server.origin
    ? route.continue() : route.abort('blockedbyclient'));
  const page = await context.newPage();
  page.setDefaultTimeout(5000);
  await page.goto(`${server.origin}/#/history`);
  await page.waitForFunction(() => window.ST?.remote.status === 'ready');
  await page.evaluate(id => {
    const held = Object.assign(Promise.withResolvers(), { calls: [] });
    window.heldPlans = held;
    window.ST.listISPPlans = ispId => { held.calls.push(ispId); return held.promise; };
    window.ST.openNodePlan(id);
    location.hash = `#/nodes/${id}`;
  }, node.id);
  await page.waitForFunction(() => window.heldPlans.calls.length > 0);
  assert.deepEqual(await page.evaluate(() => window.heldPlans.calls), [isp.id]);
  const select = page.getByRole('combobox', { name: 'ISP plan', exact: true });
  assert.equal(await select.count(), 0, 'the plan select waits for the held response');
  const release = () => page.evaluate(plans => window.heldPlans.resolve(plans), [plan]);
  return { page, release, select };
}

const isFocused = locator => locator.evaluate(element => element === document.activeElement);

test('JOOST-252 held ISP plans focus the plan field only when nothing else holds focus', { timeout: 30_000 }, async t => {
  const browser = await openBrowser();
  t.after(() => browser.close());

  await t.test('Notes focused while plans load keeps focus and value', async sub => {
    const { page, release, select } = await openHeldSettings(browser, sub);
    const notes = page.getByRole('textbox', { name: 'Notes', exact: true });
    await notes.focus();
    await page.keyboard.type('first');
    await release();
    await select.waitFor();
    await page.keyboard.type(' second');
    assert.equal(await isFocused(notes), true, 'Notes keeps focus after plans render');
    assert.equal(await notes.inputValue(), 'first second');
    assert.equal(await select.inputValue(), plan.id, 'typing never reached the ISP plan select');
  });

  await t.test('without an active control the plan select takes focus', async sub => {
    const { release, select } = await openHeldSettings(browser, sub);
    await release();
    await select.waitFor();
    assert.equal(await isFocused(select), true);
  });
});
