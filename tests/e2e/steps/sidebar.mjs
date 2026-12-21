import { vi } from '../../lib/vi.mjs';

// A fixed-height flex item can spill text above and below without any scroll overflow.
// statusGeometry runs in the page and returns the measured rectangles as plain objects.
function statusGeometry(status) {
  const rect = r => ({ left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height });
  const range = document.createRange();
  range.selectNodeContents(status.lastChild);
  return {
    box: rect(status.getBoundingClientRect()),
    icon: rect(status.querySelector('svg').getBoundingClientRect()),
    lines: [...range.getClientRects()].map(rect),
    textHeight: range.getBoundingClientRect().height,
    actions: [...status.parentElement.children].map(el => rect(el.getBoundingClientRect())),
    viewport: { width: innerWidth, height: innerHeight },
  };
}

// statusBounds judges measured status geometry: every text line and the icon stay inside the status box within 1 px,
// text starts after the icon, and the actions stay inside the viewport stacked without overlapping each other.
export function statusBounds({ box, icon, lines, textHeight, actions, viewport }) {
  const inside = rect => rect.left >= box.left - 1 && rect.right <= box.right + 1 &&
    rect.top >= box.top - 1 && rect.bottom <= box.bottom + 1;
  return {
    height: box.height,
    lines: lines.length,
    textHeight,
    textFits: lines.every(line => inside(line) && line.left >= icon.right),
    iconFits: inside(icon) && icon.width > 0 && icon.height > 0,
    actionsFit: actions.every((rect, i) => rect.left >= 0 && rect.right <= viewport.width &&
      rect.top >= (i ? actions[i - 1].bottom : 0) && rect.bottom <= viewport.height),
  };
}

export async function checkSidebarStatus(T, language) {
  const { page, assert } = T;
  const word = key => language === 'vi' ? vi(key) : key;
  const expected = language === 'vi' ? vi('{active} of {total} nodes active', { active: 5, total: 5 }) : '5 of 5 nodes active';
  const sidebar = page.locator('#sidebar');
  const actions = sidebar.locator('.sidebar-actions');
  const status = actions.locator('.chip.good[role="status"]');
  const currentTheme = () => page.locator('html').getAttribute('data-theme');
  const viewport = page.viewportSize();
  await T.open('#/alerts', word('Alerts'));
  await T.settled();
  const original = await currentTheme();

  async function switchTheme(theme) {
    await actions.getByRole('button', { name: word(theme === 'dark' ? 'Dark theme' : 'Light theme') }).click();
    await page.waitForFunction(value => document.documentElement.dataset.theme === value, theme);
    await T.settled();
  }

  async function verifyLayout(context) {
    assert.equal(await status.textContent(), expected, context);
    const geometry = statusBounds(await status.evaluate(statusGeometry));
    assert.ok(geometry.lines > 0 && geometry.textFits && geometry.iconFits && geometry.actionsFit,
      context + ' ' + JSON.stringify(geometry));
    if (geometry.lines === 1) assert.equal(geometry.height, 22, context);
    if (process.env.E2E_SHOTS) await T.evidence?.captureOptional(page);
  }

  async function verifyActions(theme, context, mobile) {
    const settings = sidebar.getByRole('link', { name: word('Settings'), exact: true });
    await settings.focus();
    for (const label of [theme === 'dark' ? 'Light theme' : 'Dark theme', 'Sign out']) {
      await page.keyboard.press('Tab');
      const button = actions.getByRole('button', { name: word(label), exact: true });
      assert.ok(await button.evaluate(el => el.matches(':focus-visible')), context + ' ' + label);
    }
    if (mobile) {
      await settings.press('Enter');
      await T.heading(word('Settings')).waitFor();
      await page.waitForFunction(() => document.getElementById('sidebar').getBoundingClientRect().right <= 1);
      await T.open('#/alerts', word('Alerts'));
    }
  }

  try {
    for (const theme of [original, original === 'light' ? 'dark' : 'light']) {
      if (theme !== original) await switchTheme(theme);
      for (const width of [390, 768, 1440]) {
        const context = language + ' ' + theme + ' ' + width + 'px';
        await page.setViewportSize({ width, height: 900 });
        if (width <= 900) {
          await page.getByRole('button', { name: word('Open menu') }).press('Enter');
          await page.waitForFunction(() => document.querySelector('#sidebar.open')?.getBoundingClientRect().left >= 0);
        }
        await verifyLayout(context);
        await verifyActions(theme, context, width <= 900);
      }
    }
  } catch (error) {
    await T.evidence?.captureFailure(page);
    throw error;
  } finally {
    await page.setViewportSize(viewport);
    if (await currentTheme() !== original) await switchTheme(original);
  }
}
