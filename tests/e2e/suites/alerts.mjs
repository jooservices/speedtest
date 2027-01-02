import { alertRuleSteps } from '../steps/alert-rules.mjs';
import { alertAcknowledgementSteps, withLateAlertActivity } from '../steps/alert-selection.mjs';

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
      const { stage } = await import('../diagnostics.mjs');
      await T.open('#/alerts', 'Alerts');
      await T.tab(/Activity/);
      const activity = alertAcknowledgementSteps(T);
      const before = await activity.baseline('verify-acknowledgement-stored');
      assert.ok([...before.values()].filter(acked => acked === 'false').length >= 2);
      const firstOpenAlert = page.getByRole('button', { name: 'Acknowledge', exact: true }).first();
      const alertTitle = await firstOpenAlert.locator('xpath=..').locator('b').innerText();
      const [acknowledged] = await stage('acknowledge-one', () => Promise.all([activity.waitForWrite(), firstOpenAlert.click()]));
      assert.equal(acknowledged.status(), 200);
      const id = (await acknowledged.json()).data.id.toLowerCase();
      assert.equal(before.get(id), 'false');
      await stage('wait-for-acknowledgement', () => T.toast('Alert acknowledged').waitFor());
      await activity.verify('verify-acknowledgement-stored', before, new Map([[id, 'true']]));
      await T.choose(T.selectWith('Acknowledged or not'), '');
      await T.settled();
      const alertRow = page.locator('.list-row').filter({ hasText: alertTitle }).first();
      const beforeReopen = await activity.baseline('verify-reopen-stored');
      assert.equal(beforeReopen.get(id), 'true');
      const [reopened] = await stage('reopen-one', () => Promise.all([activity.waitForWrite(), T.press('Reopen', alertRow)]));
      assert.equal(reopened.status(), 200);
      assert.equal((await reopened.json()).data.id.toLowerCase(), id);
      await activity.verify('verify-reopen-stored', beforeReopen, new Map([[id, 'false']]));
      await alertRow.getByRole('button', { name: 'Acknowledge', exact: true }).waitFor();
      await T.choose(T.selectWith('Any importance'), 'crit');
      await T.expectNoLoadError();
      await T.choose(T.selectWith('Any importance'), 'all');
      const scoped = (await T.api('/api/alerts/events?state=all&size=100&unacked=true')).body.data.find(event => event.id.toLowerCase() === id);
      assert.ok(scoped, 'the reopened alert is unacknowledged again');
      // Preview and selection have their own routes; Activity never calls the legacy acknowledge-everything route.
      const legacy = [], watchLegacy = request => { if (new URL(request.url()).pathname === '/api/alerts/acknowledgements') legacy.push(request.method()); };
      page.on('request', watchLegacy);
      const acknowledgements = kind => page.waitForResponse(response => {
        const request = response.request();
        if (request.method() !== 'POST' || new URL(response.url()).pathname !== `/api/alerts/acknowledgements/${kind === 'preview' ? 'preview' : 'selection'}`) return false;
        const body = request.postDataJSON();
        return kind === 'preview' ? body?.preview === true : Array.isArray(body?.ids);
      });
      const matching = async (severity, asOf) => {
        const { body } = await T.api(`/api/alerts/events?state=all&size=100&unacked=true&asOf=${encodeURIComponent(asOf)}` + (severity ? `&severity=${severity}` : ''));
        assert.equal(body.meta.pagination.total, body.data.length, 'the scope fits one page of 100');
        return body.data.map(event => event.id.toLowerCase()).sort();
      };
      const previewScope = async severity => {
        const [response] = await stage('wait-for-preview', () => Promise.all([acknowledgements('preview'), T.press('Acknowledge all')]));
        const preview = (await response.json()).data;
        assert.equal(response.request().headers()['idempotency-key'], undefined, 'a preview carries no idempotency key');
        assert.equal(preview.truncated, false);
        assert.equal(preview.total, preview.ids.length);
        await stage('verify-preview-scope', async () => assert.deepEqual(preview.ids.map(id => id.toLowerCase()).sort(), await matching(severity, preview.asOf)));
        const confirm = T.dialog('Acknowledge matching alerts?');
        await stage('verify-preview-dialog', () => T.see(preview.ids.length === 1 ? '1 unacknowledged alert matches these filters and will be acknowledged.' : `${preview.ids.length} unacknowledged alerts match these filters and will be acknowledged.`, confirm));
        return { preview, confirm };
      };
      const confirmScope = async (severity, { preview, confirm }, previous) => {
        const [response] = await stage('wait-for-selection', () => Promise.all([acknowledgements('confirm'), T.press(`Acknowledge ${preview.ids.length}`, confirm)]));
        const sent = response.request().postDataJSON();
        assert.deepEqual(sent.ids, preview.ids);
        assert.equal(sent.asOf, preview.asOf);
        assert.equal(sent.severity, severity);
        assert.equal(response.status(), 202);
        assert.ok(response.request().headers()['idempotency-key'], 'the selection carries an idempotency key');
        assert.equal((await response.json()).data.acknowledged, preview.ids.length);
        await stage('wait-for-confirm-toast', () => T.toast(preview.ids.length === 1 ? '1 alert acknowledged' : `${preview.ids.length} alerts acknowledged`).waitFor());
        const changes = new Map(preview.ids.map(id => [id.toLowerCase(), 'true']));
        for (const id of changes.keys()) assert.equal(previous.get(id), 'false');
        await activity.verify('verify-selection-scope', previous, changes);
      };
      await T.choose(T.selectWith('Acknowledged or not'), 'true');
      await T.choose(T.selectWith('Any importance'), scoped.severity);
      await T.expectNoLoadError();
      const outside = (await T.api('/api/alerts/events?state=all&size=100&unacked=true')).body.data.filter(event => event.severity !== scoped.severity);
      assert.ok(outside.length >= 1, 'the fixture keeps unacknowledged alerts outside the scoped importance');
      const unchanged = await activity.baseline('verify-cancel-scope');
      const cancelled = await previewScope(scoped.severity);
      assert.ok(cancelled.preview.ids.map(id => id.toLowerCase()).includes(id));
      await withLateAlertActivity(T, cancelled.preview.asOf, async () => {
        await stage('cancel-preview', async () => {
          await T.press('Cancel', cancelled.confirm);
          await cancelled.confirm.waitFor({ state: 'hidden' });
        });
        await T.settled();
        await activity.verify('verify-cancel-scope', unchanged);
      });
      const filtered = await previewScope(scoped.severity);
      await confirmScope(scoped.severity, filtered, await activity.baseline('verify-selection-scope'));
      page.off('request', watchLegacy);
      assert.deepEqual(legacy, [], 'Activity never calls the legacy acknowledgement route');
      await T.choose(T.selectWith('Any importance'), 'all');
      await T.settled();
      const unfiltered = await previewScope(undefined);
      const previous = await activity.baseline('verify-final-state');
      await withLateAlertActivity(T, unfiltered.preview.asOf, async lateId => {
        await confirmScope(undefined, unfiltered, previous);
        await activity.verifyFinal(previous, [...filtered.preview.ids, ...unfiltered.preview.ids], lateId);
      });
    },
  };
}
