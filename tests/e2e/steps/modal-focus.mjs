import { vi } from '../../lib/vi.mjs';

export function modalFocusSteps(T) {
  const { page, assert } = T;
  const writes = [];
  const recordWrite = request => {
    if (/^(POST|PUT|PATCH|DELETE)$/.test(request.method()) && new URL(request.url()).pathname.startsWith('/api/alerts/rules')) {
      writes.push(request.method());
    }
  };
  const snapshot = () => T.db('SELECT jsonb_agg(to_jsonb(r) ORDER BY id) FROM alert_rules r');
  const button = (scope, name) => scope.getByRole('button', { name, exact: true });
  let tr, before, originalTheme, originalViewport;
  const dialog = () => T.dialog(tr('Edit alert rule'));
  const metric = () => dialog().getByLabel(tr('Alert me when'), { exact: true });
  const name = () => dialog().getByLabel(tr('Name'), { exact: true });
  const edit = title => button(page.locator('.list-row').filter({ has: page.getByText(title, { exact: true }) }), tr('Edit'));

  async function visibleFocus(locator, message) {
    assert.ok(await locator.evaluate(el => {
      const box = el.getBoundingClientRect();
      return document.activeElement === el && el.matches(':focus-visible') && getComputedStyle(el).outlineStyle !== 'none' &&
        el.contains(document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2));
    }), message);
  }

  async function boundaries(layer, lastLabel) {
    const first = button(layer, tr('Close')), last = button(layer, lastLabel);
    await last.press('Tab');
    await visibleFocus(first, 'Tab wraps to Close');
    await page.keyboard.press('Shift+Tab');
    await visibleFocus(last, 'Shift+Tab wraps to the last action');
  }

  async function language(lang) {
    tr = lang === 'vi' ? vi : key => key;
    await T.open('#/alerts', tr('Alerts'));
    await T.tab(tr('Rules'));
    await T.settled();
    assert.equal(await T.documentLanguage(), lang);
  }

  async function open(title) {
    const opener = edit(title);
    await opener.scrollIntoViewIfNeeded();
    await opener.press('Enter');
    await dialog().waitFor();
    assert.equal(await name().inputValue(), title);
    await visibleFocus(name(), 'opening focuses Name');
  }

  return {
    async start() {
      originalTheme = await page.locator('html').getAttribute('data-theme');
      originalViewport = page.viewportSize();
      before = snapshot();
      const list = await T.api('/api/alerts/rules?size=100');
      assert.equal(list.status, 200);
      assert.ok(list.body.data.some(rule => rule.metric === 'ip_changed' && rule.name === 'Public IP changed'));
      page.on('request', recordWrite);
    },
    language,
    async setView(theme, width) {
      await page.setViewportSize({ width, height: 900 });
      await page.evaluate(t => document.documentElement.setAttribute('data-theme', t), theme);
    },
    async checkEditor(title) {
      await open(title);
      const offersOffline = await metric().locator('option[value="offline"]').count() === 1;
      await page.keyboard.press('End');
      await page.keyboard.press('x');
      assert.equal(await name().inputValue(), title + 'x');
      await boundaries(dialog(), tr('Save rule'));
      await T.dismiss();
      await dialog().waitFor({ state: 'detached' });
      await visibleFocus(edit(title), 'Escape returns to the initiating Edit button');
      return offersOffline;
    },
    async redrawAndConfirm() {
      const title = 'Public IP changed';
      await open(title);
      await page.keyboard.press('Tab');
      await visibleFocus(metric(), 'Tab reaches the condition');
      assert.equal(await metric().inputValue(), 'ip_changed');
      await page.keyboard.press('Home');
      assert.equal(await metric().inputValue(), 'down_pct');
      await visibleFocus(metric(), 'the replacement selector keeps focus after redraw');
      await page.keyboard.press('Tab');
      const threshold = dialog().getByLabel(tr('Threshold'), { exact: true });
      await visibleFocus(threshold, 'Tab reaches the new threshold');
      // Open the application confirmation on top of an actual edited form.
      await page.evaluate(() => { void window.ST.ui.confirm({ title: 'Discard draft?', text: 'Discard the pending edit?' }); });
      const confirmation = T.dialog('Discard draft?');
      await boundaries(confirmation, tr('Confirm'));
      await T.dismiss();
      await visibleFocus(threshold, 'closing the confirmation returns to its parent field');
      await button(dialog(), tr('Cancel')).press('Enter');
      await visibleFocus(edit(title), 'Cancel returns to Edit');
      await open(title);
      assert.equal(await metric().inputValue(), 'ip_changed');
      await button(dialog(), tr('Close')).press('Enter');
      await visibleFocus(edit(title), 'Close returns to Edit');
      await open(title);
      await page.mouse.click(5, 5);
      await dialog().waitFor({ state: 'detached' });
      assert.ok(await edit(title).evaluate(el => document.activeElement === el), 'backdrop returns to Edit');
    },
    async renameAndCheckFocus() {
      await language('en');
      // A per-run marker makes the temporary rule unambiguously test-owned.
      const marker = Date.now().toString(36);
      const original = `Focus before edit ${marker}`, renamed = `Focus after edit ${marker}`;
      const ownedId = async ruleName => {
        const list = await T.api('/api/alerts/rules?size=100');
        const ids = list.status === 200 ? list.body.data.filter(rule => rule.name === ruleName).map(rule => String(rule.id)) : [];
        return ids.length === 1 ? ids[0] : '';
      };
      let id = '', passed = false;
      try {
        const newRule = page.locator('#new-rule');
        await newRule.focus();
        await newRule.press('Enter');
        const create = T.dialog('New alert rule');
        await T.fill('Name', original, create, true);
        await button(create, 'Create rule').press('Enter');
        await T.toast('Rule created').waitFor();
        await T.clearToasts();
        id = await ownedId(original);
        assert.ok(id, 'the created rule is found by its test-owned name');
        await visibleFocus(newRule, 'Create returns focus to the page-head New rule after the redraw');
        await open(original);
        await name().fill(renamed);
        await button(dialog(), 'Save rule').press('Enter');
        await T.toast('Rule saved').waitFor();
        await T.clearToasts();
        await visibleFocus(edit(renamed), 'Save focuses Edit on the renamed row after the reload');
        assert.equal(await ownedId(renamed), id);
        await T.press('Delete ' + renamed);
        await T.press('Delete rule', page.getByRole('dialog'));
        await T.toast('Rule deleted').waitFor();
        passed = true;
      } finally {
        // After a failure, only this run's rule is removed, by an ID validated before it reaches SQL; the success
        // path already deleted it through the UI. A cleanup error never hides the original failure.
        if (!passed) {
          try {
            id ||= (await ownedId(renamed)) || (await ownedId(original));
            if (/^[0-9a-f-]+$/i.test(id)) T.db(`DELETE FROM alert_rules WHERE id='${id}'`);
          } catch (cleanupError) {
            console.error('modal focus cleanup failed after an earlier failure:', cleanupError.message);
          }
        }
      }
    },
    async finish() {
      page.off('request', recordWrite);
      await page.setViewportSize(originalViewport);
      await page.evaluate(t => document.documentElement.setAttribute('data-theme', t), originalTheme);
      assert.deepEqual(writes, [], 'no rule mutation requests');
      assert.equal(snapshot(), before, 'all persisted rules and revisions are unchanged');
    },
  };
}
