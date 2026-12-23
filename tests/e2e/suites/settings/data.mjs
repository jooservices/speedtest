export function dataSettings({ T, page, assert, ctx, setting }) {
  return {
    // Data: the retention period and the full exports.
    async dataRetentionAndExport() {
      await T.open('#/settings', 'Settings');
      await T.tab('Data');
      await T.choose(setting('Keep results for').locator('select'), '90');
      await T.eventually(async () => (await T.api('/api/settings')).body.data.retentionDays === 90, 'retention period is stored');
      await T.toast('Saved').waitFor();
      await T.settled();
      await T.eventually(() => T.db("select value #>> '{}' from settings where key='retentionDays'") === '90', 'retention period is saved');
      assert.equal(T.db("select value #>> '{}' from settings where key='retentionDays'"), '90');
      const csv = await T.download(() => T.press('CSV', setting('Export all results')));
      assert.ok(csv.startsWith('time,node,status,download_mbps'), 'the CSV export has its header');
      const json = await T.download(() => T.press('JSON', setting('Export all results')));
      assert.ok(Array.isArray(JSON.parse(json)) || JSON.parse(json).data, 'the JSON export parses');
      await T.choose(setting('Keep results for').locator('select'), '365');
      await T.eventually(async () => (await T.api('/api/settings')).body.data.retentionDays === 365, 'default retention is restored');
      await T.settled();
      await T.eventually(() => T.db("select value #>> '{}' from settings where key='retentionDays'") === '365', 'the default retention period is restored');
      await T.toast('Saved').waitFor();
      await T.settled();
      await T.eventually(() => T.db("select value #>> '{}' from settings where key='retentionDays'") === '365', 'default retention period is restored');
    },

    async bandwidthBudgets() {
      await budgetReadFailureRetries(T);
      await T.open('#/settings', 'Settings');
      await T.tab('Bandwidth');
      await page.getByRole('heading', { name: 'Monthly bandwidth budgets' }).waitFor();
      const usage = (await T.api('/api/usage')).body.data;
      assert.ok(usage.monthToDate.totalBytes > 0, 'the seeded results have measured traffic');
      const amountGiB = Math.max(0.1, Math.floor((usage.monthToDate.totalBytes / 1073741824 / 0.9) * 10) / 10);
      const form = page.locator('form');
      await T.choose(form.getByLabel('Scope'), 'global');
      await T.fill('Monthly budget (GiB)', String(amountGiB), form);
      await T.choose(form.getByLabel('At 100%'), 'pause');
      await T.press('Save budget', form);
      await T.toast('Bandwidth budget saved').waitFor();
      await T.eventually(() => T.db("select count(*) from usage_budgets where scope_key='global'") === '1', 'the global budget is stored');
      assert.equal(T.db("select action from usage_budgets where scope_key='global'"), 'pause');
      const vm1 = usage.byNodeEngine.filter(row => row.nodeName === 'VM1').reduce((sum, row) => sum + row.monthToDate.totalBytes, 0);
      const nodeBudgetGiB = Math.max(0.1, Math.floor((vm1 / 1073741824 / 0.9) * 10) / 10);
      const nodeForm = page.locator('form');
      await T.choose(nodeForm.getByLabel('Scope'), '10000000-0000-4000-8000-000000000001');
      await T.fill('Monthly budget (GiB)', String(nodeBudgetGiB), nodeForm);
      await T.choose(nodeForm.getByLabel('At 100%'), 'widen');
      await T.press('Save budget', nodeForm);
      await T.toast('Bandwidth budget saved').waitFor();
      await T.eventually(() => T.db('select count(*) from usage_budgets') === '2', 'the node budget is stored alongside the global budget');
      assert.equal(T.db("select count(*) from usage_budgets"), '2');
      await T.open('#/settings', 'Settings');
      await T.tab('Bandwidth');
      const adviceBudgetForm = page.locator('form');
      await adviceBudgetForm.getByLabel('Scope').selectOption('global');
      await adviceBudgetForm.getByLabel('Monthly budget (GiB)').fill('1000000');
      await adviceBudgetForm.getByLabel('At 100%').selectOption('pause');
      await T.press('Save budget', adviceBudgetForm);
      await T.toast('Bandwidth budget saved').waitFor();
      await T.eventually(() => T.db("select monthly_bytes from usage_budgets where scope_key='global'") === '1073741824000000', 'the large global budget is stored');
      await adviceBudgetForm.getByLabel('Scope').selectOption('10000000-0000-4000-8000-000000000001');
      await adviceBudgetForm.getByLabel('Monthly budget (GiB)').fill('1000000');
      await adviceBudgetForm.getByLabel('At 100%').selectOption('widen');
      await T.press('Save budget', adviceBudgetForm);
      await T.toast('Bandwidth budget saved').waitFor();
      await T.eventually(() => T.db("select monthly_bytes from usage_budgets where scope_key='10000000-0000-4000-8000-000000000001'") === '1073741824000000', 'the large node budget is stored');
      await T.open('#/nodes/10000000-0000-4000-8000-000000000001', /VM1/);
      await T.tab('Settings');
      await T.see('Recommended minimum interval', page);
      await T.fillAndLeave('VM1 Ookla proposed interval in minutes', '120', page);
      await T.see('Estimate for every 120 minutes', page);
      await T.fillAndLeave('VM1 Ookla proposed monthly budget in GiB', '0.001', page);
      await T.see('This budget cannot be met even at a 24-hour interval.', page);
      await T.fillAndLeave('VM1 Ookla proposed monthly budget in GiB', '1000', page);
      await T.see('Recommended minimum interval', page);
      if (process.env.E2E_SHOTS) await T.evidence?.captureOptional(page);
      await T.open('#/settings', 'Settings');
      await T.tab('Bandwidth');
      const warningForm = page.locator('form');
      await warningForm.getByLabel('Scope').selectOption('global');
      await warningForm.getByLabel('Monthly budget (GiB)').fill(String(amountGiB));
      await warningForm.getByLabel('At 100%').selectOption('pause');
      await T.press('Save budget', warningForm);
      await T.toast('Bandwidth budget saved').waitFor();
      await T.open('#/', 'Dashboard');
      await T.see('Monthly bandwidth budget is at least 80% used', page.locator('#view'));
      await T.see('The configured schedule policy applies when the budget is reached.', page.locator('#view'));
      if (process.env.E2E_SHOTS) await T.evidence?.captureOptional(page);
      await T.open('#/settings', 'Settings');
      await T.tab('Bandwidth');
      const limitForm = page.locator('form');
      const exhaustedGiB = Math.max(0.001, Number((usage.monthToDate.totalBytes / 1073741824 * 0.5).toFixed(3)));
      await T.choose(limitForm.getByLabel('Scope'), 'global');
      await T.fill('Monthly budget (GiB)', String(exhaustedGiB), limitForm);
      await T.choose(limitForm.getByLabel('At 100%'), 'pause');
      await T.press('Save budget', limitForm);
      await T.toast('Bandwidth budget saved').waitFor();
      await T.eventually(() => T.db('select count(*) from engine_schedules where enabled') === '0', 'the global policy pauses every schedule at 100%');
      await T.open('#/', 'Dashboard');
      await T.see('Monthly bandwidth budget reached', page.locator('#view'));
      await T.see('Tests are paused until the budget resets.', page.locator('#view'));
      if (process.env.E2E_SHOTS) await T.evidence?.captureOptional(page);
      assert.ok(Number(T.db("select count(*) from audit_log where action='usage_budget.tests_paused'")) > 0, 'the automatic pause is audited');
      await T.open('#/settings', 'Settings');
      await T.tab('Bandwidth');
      await page.locator('.list-row').filter({ hasText: 'Global' }).getByRole('button', { name: 'Remove' }).click();
      await T.toast('Budget removed').waitFor();
      await T.eventually(() => T.db("select count(*) from usage_budgets where scope_key='global'") === '0', 'the global budget is removed');
      assert.equal(T.db("select count(*) from usage_budgets where scope_key='global'"), '0');
      T.db("update engine_schedules set interval_minutes=1440,offset_minutes=0,enabled=true,revision=revision+1 where node_id='10000000-0000-4000-8000-000000000001' and engine='ookla'");
      const maxForm = page.locator('form');
      await maxForm.getByLabel('Scope').selectOption('global');
      await maxForm.getByLabel('Monthly budget (GiB)').fill(String(exhaustedGiB));
      await maxForm.getByLabel('At 100%').selectOption('widen');
      await T.press('Save budget', maxForm);
      await T.toast('Bandwidth budget saved').waitFor();
      await T.eventually(() => T.db("select count(*) from engine_schedules where node_id='10000000-0000-4000-8000-000000000001' and engine='ookla' and interval_minutes=1440 and not enabled") === '1', 'a maximal schedule is paused when widening cannot increase it');
      await T.open('#/', 'Dashboard');
      await T.see('Schedules already at 24 hours are paused; shorter schedules are widened.', page.locator('#view'));
      await T.open('#/settings', 'Settings');
      await T.tab('Bandwidth');
      await page.locator('.list-row').filter({ hasText: 'Global' }).getByRole('button', { name: 'Remove' }).click();
      await T.toast('Budget removed').waitFor();
      await T.eventually(() => T.db("select count(*) from engine_schedules where node_id='10000000-0000-4000-8000-000000000001' and engine='ookla' and interval_minutes=1440 and enabled") === '1', 'removing the global budget restores the original maximal schedule');
      await page.locator('.list-row').filter({ hasText: 'VM1' }).getByRole('button', { name: 'Remove' }).click();
      await T.toast('Budget removed').waitFor();
      await T.eventually(() => T.db('select count(*) from usage_budgets') === '0', 'all budgets are removed');
      assert.equal(T.db('select count(*) from usage_budgets'), '0');
    },

    async demoBandwidthPersistenceAndUTC() {
      const demoContext = await ctx.browser.newContext({ timezoneId: 'America/Los_Angeles', viewport: { width: 1440, height: 900 } });
      const demoPage = await demoContext.newPage();
      try {
        await demoPage.goto(`${ctx.stack.origin}/?demo=1#/stats`);
        await demoPage.getByRole('heading', { name: 'Statistics', level: 1 }).waitFor();
        assert.equal(await demoPage.evaluate(() => new Date('2026-11-02T00:00:00Z').getTimezoneOffset()), 480, 'the browser context is eight hours behind UTC');
        const latest = await demoPage.evaluate(() => ST.results({ nodeIds: ['n1'], engine: 'ookla' }).slice(-1)[0].ts);
        const utcDay = new Date(latest).toISOString().slice(0, 10) + ' UTC';
        const daily = demoPage.locator('#view table').filter({ hasText: 'Day (UTC)' });
        await daily.getByText(utcDay, { exact: true }).first().waitFor();

        await demoPage.goto(`${ctx.stack.origin}/?demo=1#/settings`);
        await demoPage.getByRole('heading', { name: 'Settings', level: 1 }).waitFor();
        await demoPage.getByRole('tab', { name: 'Bandwidth' }).click();
        const form = demoPage.locator('form');
        await form.getByLabel('Scope').selectOption('global');
        await form.getByLabel('Monthly budget (GiB)').fill('1');
        await form.getByLabel('At 100%').selectOption('pause');
        await form.getByRole('button', { name: 'Save budget' }).click();
        await demoPage.locator('#toasts').getByText('Bandwidth budget saved').waitFor();
        await demoPage.reload();
        await demoPage.getByRole('tab', { name: 'Bandwidth' }).click();
        await demoPage.locator('.list-row').filter({ hasText: 'Global' }).waitFor();
        await demoPage.locator('.list-row').filter({ hasText: 'Global' }).getByRole('button', { name: 'Remove' }).click();
        await demoPage.locator('#toasts').getByText('Budget removed').waitFor();
        await demoPage.reload();
        await demoPage.getByRole('tab', { name: 'Bandwidth' }).click();
        assert.equal(await demoPage.locator('.list-row').filter({ hasText: 'Global' }).count(), 0, 'removal persists after reload');

        await demoPage.locator('form').getByLabel('Monthly budget (GiB)').fill('1');
        await demoPage.locator('form').getByRole('button', { name: 'Save budget' }).click();
        await demoPage.locator('#toasts').getByText('Bandwidth budget saved').waitFor();
        // The global budget is shared: the advice for one node and engine reserves what the other nodes and engines consume (as the center does).
        const advice = await demoPage.evaluate(() => ST.bandwidth.advice(ST.node('n1'), 'ookla', 60, 0).data);
        assert.ok(advice.sharedReservedBytes > 0, 'the other nodes and engines reserve part of the shared global budget');
        assert.equal(advice.budgetBytes, 1073741824, 'the budget shown is the configured total');
        await demoPage.getByRole('tab', { name: 'Data' }).click();
        await demoPage.locator('#view').getByRole('button', { name: 'Reset demo data' }).click();
        await demoPage.getByRole('dialog', { name: 'Reset demo data?' }).getByRole('button', { name: 'Reset' }).click();
        await demoPage.getByRole('heading', { name: 'Settings', level: 1 }).waitFor();
        assert.equal(await demoPage.evaluate(() => localStorage.getItem('st.demo.v1')), null, 'reset clears saved demo budgets with the rest of demo state');
      } catch (error) {
        await T.evidence?.captureFailure(demoPage);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => { await demoContext.close(); });
      }
    },
  };
}

async function budgetReadFailureRetries(T) {
  const { page, assert } = T;
  let reads = 0;
  const countRead = request => {
    const url = new URL(request.url());
    if (request.method() === 'GET' && url.pathname === '/api/usage/budgets') reads++;
  };
  page.on('request', countRead);
  await page.route('**/api/usage/budgets', async route => {
    const url = new URL(route.request().url());
    if (route.request().method() === 'GET' && url.pathname === '/api/usage/budgets' && reads === 1) {
      await route.fulfill({ status: 503, contentType: 'application/problem+json', body: JSON.stringify({ type: 'about:blank', title: 'Temporary failure', status: 503, detail: 'Retry the budget request.' }) });
      return;
    }
    await route.continue();
  });
  await page.reload();
  await T.open('#/settings', 'Settings');
  await T.tab('Bandwidth');
  await page.getByRole('heading', { name: 'Budgets are unavailable' }).waitFor();
  await page.waitForTimeout(150);
  assert.equal(reads, 1, 'a failed budget request does not retry itself');
  T.expectRefusal(503);
  await page.getByRole('button', { name: 'Retry budgets' }).click();
  await page.getByRole('heading', { name: 'Monthly bandwidth budgets' }).waitFor();
  assert.equal(reads, 2, 'the accessible retry makes one new request');
  await page.unroute('**/api/usage/budgets');
  page.off('request', countRead);
}
