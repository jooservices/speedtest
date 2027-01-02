import { modalFocusSteps } from '../steps/modal-focus.mjs';
import { checkSidebarStatus } from '../steps/sidebar.mjs';
import { stage } from '../diagnostics.mjs';

const ROUTES = [['#/', 'Dashboard'], ['#/nodes', 'Nodes'], ['#/history', 'Results'], ['#/stats', 'Statistics'], ['#/network', 'IP & location'], ['#/isps', 'ISPs'], ['#/schedules', 'Schedules'], ['#/alerts', 'Alerts'], ['#/settings', 'Settings']];

export function qualitySuite(T) {
  const { page, assert } = T;
  return {
    async everyPageDraws() {
      for (const [hash, title] of ROUTES) {
        await T.open(hash, title);
        await page.waitForLoadState('networkidle');
        await T.expectNoLoadError();
        await T.evidence?.capturePage(page);
      }
      await T.open('#/nodes/10000000-0000-4000-8000-000000000001', /VM1/);
      await page.waitForLoadState('networkidle');
      await T.expectNoLoadError();
      await T.evidence?.capturePage(page);
    },

    // Every page, both themes, phone/tablet/desktop width: nothing overflows the viewport or leaves a console error.
    async layoutHolds() {
      const original = page.viewportSize();
      const originalTheme = await page.evaluate(() => document.documentElement.getAttribute('data-theme'));
      try {
        for (const theme of ['dark', 'light']) {
          await page.evaluate(t => document.documentElement.setAttribute('data-theme', t), theme);
          for (const width of [390, 768, 1440]) {
            await page.setViewportSize({ width, height: 900 });
            for (const [hash, title] of ROUTES) {
              await T.open(hash, title);
              await page.evaluate(t => document.documentElement.setAttribute('data-theme', t), theme);
              await page.evaluate(() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done))));
              if (process.env.E2E_SHOTS) await T.evidence?.captureOptional(page);
              const overflow = await page.evaluate(() => {
                const wide = [];
                for (const el of document.querySelectorAll('.content *')) {
                  const box = el.getBoundingClientRect();
                  if (box.width && box.right > document.documentElement.clientWidth + 1 && !el.closest('.table-wrap, .tabs, .seg, pre, .legend, .leaflet-container')) wide.push(el.tagName + '.' + el.className);
                }
                return { page: document.documentElement.scrollWidth - document.documentElement.clientWidth, wide: wide.slice(0, 3) };
              });
              assert.ok(overflow.page <= 1, `${title} overflows the page by ${overflow.page}px at ${width}px (${theme}): ${overflow.wide.join(', ')}`);
              assert.deepEqual(overflow.wide, [], `${title} has elements outside the viewport at ${width}px (${theme})`);
            }
          }
        }
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => {
          await page.setViewportSize(original);
          await page.evaluate(theme => document.documentElement.setAttribute('data-theme', theme), originalTheme);
        });
      }
    },

    async sidebarStatus() {
      await checkSidebarStatus(T, 'en');
      await T.inVietnamese(() => checkSidebarStatus(T, 'vi'));
    },

    // On a phone the top bar stays one row and the menu carries status, theme and account actions.
    async phoneTopBar() {
      const original = page.viewportSize();
      const originalTheme = await page.evaluate(() => document.documentElement.getAttribute('data-theme'));
      try {
        await page.setViewportSize({ width: 390, height: 844 });
        await T.open('#/', 'Dashboard');
        const box = await page.locator('#topbar').boundingBox();
        assert.ok(box.height <= 64, `the top bar must fit on one row on a phone (was ${box.height}px)`);
        assert.ok(await page.getByRole('button', { name: 'Open menu' }).isVisible(), 'the menu stays in the top bar');
        assert.ok(await page.getByLabel('Time range').isVisible(), 'the time range stays in the top bar');
        assert.ok(await page.getByRole('button', { name: 'Run all tests' }).isVisible(), 'Run all tests must stay visible on a phone');
        const sideways = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
        assert.ok(sideways <= 1, `the page scrolls sideways by ${sideways}px on a phone`);
        const topbar = page.locator('#topbar');
        assert.equal(await topbar.getByRole('button', { name: 'Sign out' }).count(), 0, 'sign out is moved out of the top bar');
        assert.equal(await topbar.getByRole('button', { name: /^(Light|Dark) theme$/ }).count(), 0, 'theme is moved out of the top bar');
        assert.equal(await topbar.getByText(/5 of 5 nodes active/).count(), 0, 'the active-node status is moved out of the top bar');
        await page.getByRole('button', { name: 'Open menu' }).click();
        const menu = page.locator('.sidebar.open'), actions = menu.locator('.sidebar-actions');
        await actions.getByRole('status').getByText('5 of 5 nodes active').waitFor();
        await actions.getByRole('button', { name: 'Sign out' }).waitFor();
        const theme = actions.getByRole('button', { name: /^(Light|Dark) theme$/ });
        const before = await page.evaluate(() => document.documentElement.getAttribute('data-theme'));
        await theme.click();
        await page.waitForFunction(value => document.documentElement.getAttribute('data-theme') !== value, before);
        await actions.getByRole('button', { name: /^(Light|Dark) theme$/ }).click();
        await page.waitForFunction(value => document.documentElement.getAttribute('data-theme') === value, before);
        await T.open('#/history', 'Results');
        const path = await page.getByRole('button', { name: 'Export CSV' }).locator('svg path').first().getAttribute('d');
        assert.ok(path.startsWith('M12 3v12'), `Export CSV must use the download icon (path was ${path})`);
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => {
          await page.setViewportSize(original);
          await page.evaluate(theme => document.documentElement.setAttribute('data-theme', theme), originalTheme);
        });
      }
    },

    // The top-bar button flips the theme and the choice survives a reload (stored on the center).
    async themeSwitch() {
      await T.open('#/', 'Dashboard');
      const theme = () => page.evaluate(() => document.documentElement.getAttribute('data-theme'));
      const start = await theme();
      await page.locator('.sidebar-actions').getByRole('button', { name: /^(Light|Dark) theme$/ }).click();
      await page.waitForFunction(t => document.documentElement.getAttribute('data-theme') !== t, start);
      const flipped = await theme();
      assert.notEqual(flipped, start);
      await T.settled();
      await page.reload();
      await T.heading('Dashboard').waitFor();
      assert.equal(await theme(), flipped, 'the theme survives a reload');
      await page.locator('.sidebar-actions').getByRole('button', { name: /^(Light|Dark) theme$/ }).click();
      await page.waitForFunction(t => document.documentElement.getAttribute('data-theme') !== t, flipped);
      await T.settled();
    },

    // Keyboard and screen-reader basics: controls have names, the keyboard reaches them, exactly one h1.
    async accessibility() {
      for (const [hash, title, tab] of ROUTES.concat([['#/settings', 'Settings', 'Bandwidth']])) {
        await T.open(hash, title);
        if (tab) await T.tab(tab);
        await page.waitForLoadState('networkidle');
        await stage('scan-axe', async () => {
          const violations = await T.axeViolations();
          assert.deepEqual(violations, [], `${title}: axe WCAG 2.2 AA violations`);
        });
        await stage('scan-accessible-names', async () => {
          // Retry only while the measured transient loading panel shows; any other state is audited at once.
          let found;
          await T.eventually(async () => {
            const audit = await page.evaluate(() => {
              if (document.querySelector('#view [data-load-state="loading"]')) return 'loading';
              const out = [];
              const name = el => (el.getAttribute('aria-label') || el.getAttribute('aria-labelledby') || el.getAttribute('title') || el.textContent || '').trim()
                || (el.labels && el.labels.length ? 'label' : '') || (el.querySelector && el.querySelector('img[alt]:not([alt=""])') ? 'img' : '');
              for (const el of document.querySelectorAll('button, a[href], input:not([type=hidden]), select, textarea, [role=button], [role=tab]')) {
                if (el.closest('.leaflet-control-container, [hidden]')) continue;
                if (!name(el)) out.push(`${el.tagName.toLowerCase()}.${el.className} has no accessible name`);
              }
              if (document.querySelectorAll('h1').length !== 1) out.push(`${document.querySelectorAll('h1').length} h1 elements`);
              if (!document.documentElement.lang) out.push('html has no lang');
              return out;
            });
            if (audit === 'loading') return audit;
            found = audit;
            return true;
          }, `${title}: the page is still loading its data`);
          assert.deepEqual(found, [], `${title}: ${found.join('; ')}`);
        });
        await stage('verify-focus', async () => {
          await page.keyboard.press('Tab'); await page.keyboard.press('Tab'); await page.keyboard.press('Tab');
          const focused = await page.evaluate(() => ({ tag: document.activeElement && document.activeElement.tagName,
            visible: !!document.activeElement && document.activeElement.matches(':focus-visible'), outline: getComputedStyle(document.activeElement).outlineStyle }));
          assert.ok(focused.tag && focused.tag !== 'BODY', `${title}: Tab does not move focus into the page`);
          assert.ok(focused.visible && focused.outline !== 'none', `${title}: keyboard focus is not visible`);
        });
      }
    },

    async modalKeyboardFocus() {
      const focus = modalFocusSteps(T);
      async function matrix(lang) {
        await focus.language(lang);
        for (const theme of ['dark', 'light']) {
          for (const width of [390, 768, 1440]) {
            await focus.setView(theme, width);
            // Older editors offer IP changes and thresholds but lack an offline option.
            const offline = await focus.checkEditor('Public IP changed');
            await focus.checkEditor(offline ? 'Node offline' : 'Download below expected');
          }
        }
      }
      await focus.start();
      try {
        await matrix('en');
        await focus.redrawAndConfirm();
        await T.inVietnamese(() => matrix('vi'));
      } finally {
        await focus.finish();
      }
      await focus.renameAndCheckFocus();
    },

    async sharedUiActionsAreOperable() {
      await T.open('#/', 'Dashboard');
      await page.evaluate(() => {
        const view = document.getElementById('view'), data = ST.ui.h('div', { dataset: { coverageProbe: 'true' } });
        if (data.dataset.coverageProbe !== 'true') throw new Error('data attributes are not applied');
        view.appendChild(data);
        view.appendChild(ST.ui.nodeTag(ST.nodes()[0]));
        view.appendChild(ST.ui.code('Coverage copy sample'));
        Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
      });
      try {
        await page.getByRole('button', { name: 'Copy', exact: true }).last().click();
        await T.toast('Copied to clipboard').waitFor();
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => {
          await page.evaluate(() => { delete navigator.clipboard; });
        });
      }
      await page.evaluate(() => ST.ui.modal({ title: 'Coverage modal', body: 'Close this modal with its named control.' }));
      await page.getByRole('dialog', { name: 'Coverage modal' }).getByRole('button', { name: 'Close' }).click();
      await page.evaluate(() => ST.ui.drawer({ title: 'Coverage drawer', body: 'Close this drawer with its named control.' }));
      await page.getByRole('dialog', { name: 'Coverage drawer' }).getByRole('button', { name: 'Close' }).click();
      await T.expectNoLoadError();
    },
  };
}
