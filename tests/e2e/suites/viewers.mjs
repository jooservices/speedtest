import { OWNER } from '../steps/core.mjs';
import { checkDbipCredit } from '../steps/dbip.mjs';

const EMAIL = 'viewer-joost-120@example.test';
const PASSWORD = 'viewer passphrase 120';
const VM1 = '10000000-0000-4000-8000-000000000001';

const WRITE_BUTTONS = [
  'Add a node', 'Add your first node', 'Run all tests', 'Run tests', 'Run test', 'Run now', 'Run all now',
  'Pause', 'Resume', 'New rule', 'Acknowledge', 'Acknowledge all', 'Reopen', 'Spread out evenly',
  'Add viewer', 'Save budget', 'Save changes', 'Generate a new key', 'Create API token', 'Edit'
];

export function viewersSuite(T) {
  const { page, assert } = T;

  function viewerCount() {
    return T.db(`select count(*) from users where lower(email)='${EMAIL}'`);
  }
  function deleteViewer() {
    T.db(`delete from users where lower(email)='${EMAIL}'`);
  }
  async function restoreOwner() {
    try {
      await page.setViewportSize({ width: 1440, height: 900 });
      const me = await T.api('/api/auth/me');
      const email = me.body && me.body.data && me.body.data.user && me.body.data.user.email;
      // Login answers 409 while any account is still signed in, so a viewer signs out first.
      if (email && email !== OWNER.email) {
        const signOut = page.getByRole('button', { name: 'Sign out' });
        if (await signOut.count()) await signOut.first().click();
        else await page.evaluate(() => window.ST && window.ST.signOut && window.ST.signOut());
        await T.heading('Sign in').waitFor({ timeout: 15000 });
      }
      if (email !== OWNER.email) {
        await T.signIn();
        await T.heading('Dashboard').waitFor({ timeout: 15000 });
      }
    } finally {
      deleteViewer();
    }
  }
  async function readOnlyChrome() {
    await T.see('Role: Viewer');
    // Results keeps a local range filter with the same label. Only the top bar writes the saved range.
    assert.equal(await page.locator('#topbar select').count(), 0, 'the time range control changes settings');
    assert.equal(await page.getByRole('button', { name: /theme/i }).count(), 0, 'the theme control changes settings');
    for (const name of WRITE_BUTTONS) assert.equal(await page.getByRole('button', { name, exact: true }).count(), 0, `a viewer must not see ${name}`);
    assert.equal(await page.getByRole('link', { name: 'Add a node', exact: true }).count(), 0, 'a viewer must not see Add a node');
    assert.equal(await page.getByRole('button', { name: /Run a test on/ }).count(), 0, 'a viewer must not run a test');
    assert.equal(await page.getByRole('button', { name: /Delete/ }).count(), 0, 'a viewer must not delete');
    assert.equal(await page.getByRole('button', { name: 'Remove', exact: true }).count(), 0, 'a viewer must not remove');
    assert.equal(await page.getByText(/Could not load/).count(), 0, 'a page failed to load its data');
    await T.expectNoLoadError();
  }

  return {
    // Settings > Access: validate, create, show the duplicate-email error, then remove. The database is the proof.
    async ownerManagesViewers() {
      deleteViewer();
      try {
        await T.open('#/settings', 'Settings');
        await T.see('Role: Owner');
        await T.tab('Access');
        await T.see('Viewers');
        await T.see('No viewers yet');
        await T.press('Add viewer');
        await T.see('Enter an e-mail address.');
        await T.fill('Email', EMAIL);
        await T.fill('Initial password', 'too short');
        await T.press('Add viewer');
        await T.see('at least 12 characters');
        await T.fill('Initial password', PASSWORD);
        await T.press('Add viewer');
        await T.eventually(() => viewerCount() === '1', 'the viewer account is stored');
        await T.row(EMAIL).waitFor();

        await T.fill('Email', EMAIL);
        await T.fill('Initial password', PASSWORD);
        await T.press('Add viewer');
        await T.see('An account with this e-mail address already exists.');
        T.expectRefusal(409);
        assert.equal(await page.getByLabel('Email').inputValue(), EMAIL, 'a duplicate keeps the typed e-mail');
        assert.equal(await page.getByLabel('Initial password').inputValue(), PASSWORD, 'a duplicate keeps the typed password');
        assert.equal(viewerCount(), '1', 'a duplicate does not add a second account');

        await T.press('Remove', T.row(EMAIL));
        const dialog = T.dialog('Remove this viewer?');
        await T.see(EMAIL, dialog);
        await T.press('Remove', dialog);
        await T.eventually(() => viewerCount() === '0', 'the viewer account is removed');
        await T.see('No viewers yet');
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => { await restoreOwner(); });
      }
    },

    // A viewer session reads every main page and is offered nothing that would change data.
    async viewerReadsWithoutWriting() {
      deleteViewer();
      try {
        await page.evaluate(async account => { await window.ST.viewers.create(account.email, account.password); }, { email: EMAIL, password: PASSWORD });
        await T.eventually(() => viewerCount() === '1', 'the viewer account exists before sign-in');
        await T.signOut();
        await T.signIn(EMAIL, PASSWORD);
        await T.heading('Dashboard').waitFor({ timeout: 15000 });

        await T.see('VM1');
        await readOnlyChrome();
        await T.open('#/nodes', 'Nodes');
        await T.see('VM1');
        await readOnlyChrome();
        await T.open(`#/nodes/${VM1}`, 'VM1 · Viettel Fast 50');
        await readOnlyChrome();
        assert.equal(await page.getByRole('tab', { name: 'Settings', exact: true }).count(), 0, 'node settings change the node');
        await T.see('Overview');
        await T.tab('Agent');
        await T.see('Program on the machine');
        assert.equal(await page.getByRole('button', { name: /Update|Restart|Reinstall/ }).count(), 0, 'agent actions change the machine');

        await T.open('#/history', 'Results');
        await T.see('VM1');
        await readOnlyChrome();
        assert.equal(await page.getByRole('button', { name: 'Export CSV', exact: true }).count(), 1, 'a client-side results export stays available');

        await T.open('#/stats', 'Statistics');
        await T.see('VM1');
        await readOnlyChrome();
        await T.open('#/network', 'IP & location');
        await T.see('203.0.113');
        await readOnlyChrome();
        await checkDbipCredit(T); // AC2: a real viewer sees the same conditional credit
        await T.open('#/network', 'IP & location');
        await readOnlyChrome();
        await T.open('#/isps', 'ISPs');
        await T.see('Viettel');
        await readOnlyChrome();
        await T.open('#/schedules', 'Schedules');
        await T.see('VM1');
        await T.see('Every 30 minutes');
        await readOnlyChrome();
        assert.equal(await page.locator('input[type="time"], input[type="number"]').count(), 0, 'schedule edits are inputs');

        await T.open('#/alerts', 'Alerts');
        await readOnlyChrome();
        await T.tab('Rules');
        await T.see('Download below 50% of expected');
        await T.see('Test failed twice in a row');
        await readOnlyChrome();
        assert.equal(await page.locator('input[type="checkbox"]').count(), 0, 'rule switches change alert rules');

        await T.open('#/settings', 'Settings');
        await T.see('Change password');
        await readOnlyChrome();
        assert.equal(await page.getByRole('tab').count(), 0, 'a viewer has no settings tabs');
        assert.equal(await page.getByText('Two-factor sign-in').count(), 0, 'two-factor controls stay hidden');
        assert.equal(await page.getByText('API access tokens').count(), 0, 'token controls stay hidden');
        await T.press('Change password…');
        const dialog = T.dialog('Change password');
        await T.see('Current password', dialog);
        await T.press('Cancel', dialog);

        await page.setViewportSize({ width: 1440, height: 900 });
        const wide = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
        assert.ok(wide <= 1, `settings scrolls sideways by ${wide}px at 1440`);
        await page.setViewportSize({ width: 390, height: 844 });
        await T.open('#/', 'Dashboard');
        const bar = await page.locator('#topbar').boundingBox();
        assert.ok(bar && bar.height <= 64, `the top bar must fit on one row on a phone (was ${bar && bar.height}px)`);
        const narrow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
        assert.ok(narrow <= 1, `the dashboard scrolls sideways by ${narrow}px at 390`);
        await page.getByRole('button', { name: 'Open menu' }).click();
        await page.locator('.sidebar.open').getByText('Role: Viewer').waitFor();
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => { await restoreOwner(); });
      }
    }
  };
}
