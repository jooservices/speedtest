import { alertRuleSteps } from '../steps/alert-rules.mjs';

export function alertsSuite(T) {
  const { page, assert } = T;
  const rules = alertRuleSteps(T);
  return {
    async ruleLifecycle() {
      await T.open('#/alerts', 'Alerts');
      await T.tab(/Rules/);
      await T.press('New rule');
      const dialog = T.dialog('New alert rule');
      await dialog.getByPlaceholder('e.g. Evening slowdown').fill('E2E slow evening');
      const threshold = dialog.getByLabel('Threshold');
      await threshold.fill('');
      await T.press('Create rule', dialog);
      await T.see('Enter a threshold.', dialog);
      await threshold.fill('0');
      const streak = dialog.getByLabel('For this many tests in a row');
      await streak.fill('1001');
      await T.press('Create rule', dialog);
      await T.see('Enter a whole number of tests from 1 to 1000.', dialog);
      await streak.fill('1000');
      await T.press('Create rule', dialog);
      await T.toast('Rule created').waitFor();
      await T.see('E2E slow evening');
      assert.equal(T.db("select count(*) from alert_rules where name='E2E slow evening'"), '1');
      const { row } = rules;
      await T.press('Edit', row('E2E slow evening'));
      const edit = T.dialog('Edit alert rule');
      await edit.getByPlaceholder('e.g. Evening slowdown').fill('E2E renamed rule');
      await T.press('Save rule', edit);
      await T.toast('Rule saved').waitFor();
      await T.see('E2E renamed rule');
      assert.equal(T.db("select value || '/' || for_tests from alert_rules where name='E2E renamed rule'"), '0/1000');
      await row('E2E renamed rule').locator('.switch').click();
      await T.toast('turned off').waitFor();
      assert.equal(T.db("select enabled from alert_rules where name='E2E renamed rule'"), 'f');
      await T.press(/Delete/, row('E2E renamed rule'));
      await T.press('Delete rule', page.getByRole('dialog'));
      await T.toast('Rule deleted').waitFor();
      assert.equal(T.db("select count(*) from alert_rules where name like 'E2E%'"), '0');
    },

    // Every rule type can be chosen and saved; a nameless rule is refused in plain language and nothing is stored.
    async ruleValidationAndTypes() {
      await T.open('#/alerts', 'Alerts');
      await T.tab(/Rules/);
      await T.press('New rule');
      await T.press('Create rule', page.getByRole('dialog'));
      await T.see('Give the rule a name.');
      assert.equal(T.db("select count(*) from alert_rules where name=''"), '0');
      const dialog = T.dialog('New alert rule');
      const metric = dialog.locator('select').first();
      const defaults = await rules.baseline();
      const options = await metric.locator('option').evaluateAll(items => items.map(item => item.value));
      assert.deepEqual(options.sort(), defaults.map(rule => rule.metric).sort());
      await T.fill('Name', 'E2E address', dialog);
      await metric.selectOption('loss');
      await dialog.getByLabel('Threshold').fill('101');
      await T.press('Create rule', dialog);
      await T.see('Packet loss cannot exceed 100%.', dialog);
      await metric.selectOption('ip_changed');
      await T.press('Create rule', dialog);
      await T.toast('Rule created').waitFor();
      assert.equal(T.db("select op || '/' || value || '/' || for_tests from alert_rules where name='E2E address' and metric='ip_changed'"), '=/1/1');
      await T.press(/Delete/, rules.row('E2E address'));
      await T.press('Delete rule', page.getByRole('dialog'));
      await T.toast('Rule deleted').waitFor();
      await T.see('No heartbeat for three scheduled intervals');
      await rules.verifyPhoneRows();
      for (const rule of defaults) await rules.editAndRestore(rule);
      const address = defaults.find(rule => rule.metric === 'ip_changed');
      await rules.rejectedSwitch(address, false);
      await rules.rejectedSwitch(address, true);
      await page.reload();
      await T.tab(/Rules/);
      assert.deepEqual(await rules.baseline(), defaults);
      for (const rule of defaults) assert.equal(await rules.row(rule.name).locator('.switch input').isChecked(), rule.enabled);
      await T.inVietnamese(rules.verifyVietnamese);
    },

    // Acknowledge one, acknowledge all, switch between open and all, filter by importance.
    async activityAcknowledge() {
      await T.open('#/alerts', 'Alerts');
      await T.tab(/Activity/);
      const before = Number(T.db('select count(*) from alert_events where not acked'));
      const openCount = async () => (await T.api('/api/alerts/events?state=all&size=100')).body.data.filter(event => !event.acked).length;
      assert.ok(before >= 2);
      const firstOpenAlert = page.getByRole('button', { name: 'Acknowledge', exact: true }).first();
      const alertTitle = await firstOpenAlert.locator('xpath=..').locator('b').innerText();
      await firstOpenAlert.click();
      await T.toast('Alert acknowledged').waitFor();
      await T.eventually(async () => await openCount() === before - 1, 'the alert acknowledgement is stored');
      await page.getByRole('tab', { name: 'All', exact: true }).click();
      await T.settled();
      const alertRow = page.locator('.list-row').filter({ hasText: alertTitle }).first();
      await T.press('Reopen', alertRow);
      await T.eventually(async () => await openCount() === before, 'Reopen puts the alert back');
      await alertRow.getByRole('button', { name: 'Acknowledge', exact: true }).waitFor();
      await T.choose(T.selectWith('Any importance'), 'crit');
      await T.expectNoLoadError();
      await T.choose(T.selectWith('Any importance'), 'all');
      await page.getByRole('tab', { name: 'Open' }).click();
      await T.press('Acknowledge all');
      await T.toast('All alerts acknowledged').waitFor();
      assert.equal(T.db('select count(*) from alert_events where not acked'), '0');
    },
  };
}
