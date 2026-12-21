import { vi } from '../../lib/vi.mjs';

const heartbeat = 'No heartbeat for three scheduled intervals';
const ipCondition = 'Public IP address changes';
const ipHint = 'One alert per public IP change. No threshold required.';
const rulePath = '/api/alerts/rules';

export function alertRuleSteps(T) {
  const { page, assert } = T;
  const row = name => page.locator('.list-row').filter({ has: page.getByText(name, { exact: true }) });
  const toggle = name => row(name).locator('.switch');
  const checked = name => toggle(name).locator('input').isChecked();

  async function read(id) {
    const result = await T.api(rulePath + '/' + id);
    assert.equal(result.status, 200);
    return result.body.data;
  }

  async function baseline() {
    const list = await T.api(rulePath + '?size=100');
    assert.equal(list.status, 200);
    const ids = T.db("select id from alert_rules where id=md5('joost78-default:' || metric)::uuid").split('\n');
    const rules = list.body.data.filter(rule => ids.includes(rule.id));
    assert.equal(rules.length, 8);
    return rules;
  }

  async function switchAndVerify(rule, enabled) {
    await T.clearToasts();
    await toggle(rule.name).click();
    await T.toast(rule.name + (enabled ? ' turned on' : ' turned off')).waitFor();
    assert.equal(await checked(rule.name), enabled);
    assert.deepEqual(await read(rule.id), { ...rule, enabled });
  }

  async function verifyPhoneRows() {
    const original = page.viewportSize();
    try {
      await page.setViewportSize({ width: 390, height: 844 });
      const rows = await page.locator('.alert-rules .list-row').evaluateAll(items => items.map(item => {
        const text = item.querySelector('.grow').getBoundingClientRect();
        const [toggle, edit, remove] = [...item.querySelectorAll('.switch, button')].map(el => el.getBoundingClientRect());
        return {
          fullWidth: text.width >= item.clientWidth - 1,
          fits: item.scrollWidth <= item.clientWidth + 1,
          below: Math.min(toggle.top, edit.top, remove.top) >= text.bottom,
          ordered: toggle.right <= edit.left && edit.right <= remove.left,
        };
      }));
      const icon = await page.locator('.alert-rules-info .callout > svg').boundingBox();
      assert.ok(icon && icon.width === 18 && icon.height === 18, 'the info icon retains its size beside wrapped text');
      assert.ok(rows.length >= 8);
      for (const layout of rows) assert.deepEqual(layout, { fullWidth: true, fits: true, below: true, ordered: true });
    } catch (error) {
      await T.evidence?.captureFailure(page);
      throw error;
    } finally {
      await page.setViewportSize(original);
    }
  }

  async function editAndRestore(rule) {
    const target = row(rule.name);
    assert.doesNotMatch(await target.innerText(), /undefined/);
    assert.deepEqual(await read(rule.id), rule);
    await T.press('Edit', target);
    const dialog = T.dialog('Edit alert rule');
    await dialog.waitFor();
    assert.equal(await page.getByRole('dialog').count(), 1);
    assert.equal(await dialog.getByLabel('Alert me when').inputValue(), rule.metric);
    if (rule.metric === 'offline') await T.see(heartbeat, dialog);
    if (rule.metric === 'ip_changed') {
      await T.see(ipCondition, target);
      await T.see(ipHint, dialog);
    }
    if (['offline', 'ip_changed'].includes(rule.metric)) {
      assert.deepEqual([rule.op, rule.value, rule.forTests], ['=', 1, 1]);
      assert.equal(await dialog.getByRole('spinbutton').count(), 0);
    }
    await T.press('Save rule', dialog);
    await T.toast('Rule saved').waitFor();
    assert.deepEqual(await read(rule.id), rule);
    await switchAndVerify(rule, !rule.enabled);
    await switchAndVerify(rule, rule.enabled);
  }

  async function verifyVietnamese() {
    await T.open('#/alerts', vi('Alerts'));
    await T.tab(vi('Rules'));
    const offline = row('Node offline');
    await T.see(vi(heartbeat), offline);
    await verifyPhoneRows();
    await T.press(vi('Edit'), offline);
    await T.see(vi(heartbeat), T.dialog(vi('Edit alert rule')));
    assert.equal(await page.getByRole('dialog').count(), 1);
    await T.dismiss();
    const ip = row('Public IP changed');
    await T.see(vi(ipCondition), ip);
    await T.press(vi('Edit'), ip);
    await T.see(vi(ipHint), T.dialog(vi('Edit alert rule')));
    await T.dismiss();
  }

  // Writes are serialized by the store. Delay only its first completion at the
  // UI boundary, after the real PUT and reload, so neither write is mocked.
  async function delayToggleCompletion() {
    await page.evaluate(() => {
      const save = window.ST.setRuleEnabled;
      window.ST.setRuleEnabled = function (...args) {
        window.ST.setRuleEnabled = save;
        return save(...args).then(() => new Promise(resolve => { window.releaseRuleSave = resolve; }));
      };
    });
  }

  async function rejectNextToggle(rule) {
    const target = '**' + rulePath + '/' + rule.id;
    const invalid = async route => {
      if (route.request().method() !== 'PUT') return route.continue();
      await route.continue({ postData: JSON.stringify({ ...route.request().postDataJSON(), value: 50 }) });
    };
    await page.route(target, invalid);
    try {
      await T.clearToasts();
      await toggle(rule.name).click();
      await T.toast('Some values are not valid. Check them and try again.').waitFor();
      T.expectRefusal(422);
    } finally {
      await page.unroute(target, invalid);
    }
  }

  async function rejectedSwitch(rule, reverse) {
    if (reverse) {
      await delayToggleCompletion();
      await toggle(rule.name).click();
      await page.waitForFunction(() => typeof window.releaseRuleSave === 'function');
    } else {
      await switchAndVerify(rule, false);
    }
    await rejectNextToggle(rule);
    if (reverse) {
      await page.evaluate(() => { window.releaseRuleSave(); delete window.releaseRuleSave; });
      await T.settled();
      assert.equal(await T.toast(rule.name + ' turned off').count(), 0, 'no stale success');
    }
    assert.equal(await checked(rule.name), false);
    assert.deepEqual(await read(rule.id), { ...rule, enabled: false });
    await switchAndVerify(rule, true);
  }

  return { baseline, verifyPhoneRows, editAndRestore, verifyVietnamese, rejectedSwitch, row };
}
