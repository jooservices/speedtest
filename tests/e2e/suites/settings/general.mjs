import { vi } from '../../../lib/vi.mjs';

function localizedBytes(value) {
  const units = ['B', 'KB', 'MB', 'GB'];
  let amount = Number(value), unit = 0;
  while (amount >= 1024 && unit < units.length - 1) { amount /= 1024; unit++; }
  const digits = unit ? 1 : 0;
  return new Intl.NumberFormat('vi-VN', { minimumFractionDigits: digits, maximumFractionDigits: digits }).format(amount) + ' ' + units[unit];
}

export function generalSettings({ T, page, assert, setting }) {
  return {
    // The strip signals whichever edge still has hidden tabs, in both themes.
    async tabsShowOverflow() {
      const originalTheme = await page.evaluate(() => document.documentElement.getAttribute('data-theme') || 'dark');
      const originalViewport = page.viewportSize();
      try {
        await T.open('#/settings', 'Settings');
        await T.tab('General');
        for (const theme of ['dark', 'light']) {
          await page.evaluate(value => document.documentElement.setAttribute('data-theme', value), theme);
          for (const width of [390, 1440]) {
            await page.setViewportSize({ width, height: 900 });
            if (width <= 900) {
              await page.locator('#sidebar').evaluate(sidebar => sidebar.classList.remove('open'));
              await page.waitForFunction(() => document.getElementById('sidebar').getBoundingClientRect().right <= 1);
            }
            if (width === 390) {
              await page.waitForFunction(() => document.querySelector('.tabs-scroll')?.classList.contains('has-overflow-end'));
            } else {
              await page.waitForFunction(() => {
                const frame = document.querySelector('.tabs-scroll');
                return frame && !frame.classList.contains('has-overflow-start') && !frame.classList.contains('has-overflow-end');
              });
            }
            const overflow = await page.evaluate(() => {
              const frame = document.querySelector('.tabs-scroll');
              const tabs = frame.querySelector('.tabs');
              return { scrollWidth: tabs.scrollWidth, clientWidth: tabs.clientWidth,
                startFade: getComputedStyle(frame, '::before').display,
                endFade: getComputedStyle(frame, '::after').display,
                hasMoreAtStart: frame.classList.contains('has-overflow-start'),
                hasMoreAtEnd: frame.classList.contains('has-overflow-end') };
            });
            if (width === 390) {
              assert.ok(overflow.scrollWidth > overflow.clientWidth, `${theme} Settings tabs overflow at 390px`);
              assert.equal(overflow.endFade, 'block', `${theme} Settings tabs show the continuing edge at 390px`);
              assert.equal(overflow.hasMoreAtEnd, true);
            } else {
              assert.ok(overflow.scrollWidth <= overflow.clientWidth, `${theme} Settings tabs fit at 1440px`);
              assert.equal(overflow.startFade, 'none');
              assert.equal(overflow.endFade, 'none', `${theme} Settings tabs hide the fade at 1440px`);
            }
          }
        }
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => {
          await page.setViewportSize(originalViewport);
          await page.evaluate(theme => document.documentElement.setAttribute('data-theme', theme), originalTheme);
        });
      }
    },

    // Language: the saved preference survives reload and a failed update restores it in the active locale.
    async languagePreference() {
      try {
        await T.open('#/settings', 'Settings');
        await T.tab('General'); // the language selector is on General, and an earlier scenario may have left another tab open
        await T.chooseLanguage('vi');
        await T.toast(vi('Saved')).waitFor();
        await T.eventually(() => T.savedLanguage() === 'vi', 'Vietnamese language is stored');
        await T.reloadSettings('vi');
        assert.equal(await T.languageSelector().inputValue(), 'vi', 'the selected language survives reload');
        assert.equal(await T.documentLanguage(), 'vi', 'the document language follows the saved setting');

        await T.open('#/', vi('Dashboard'));
        const usageRequest = page.waitForRequest(request => new URL(request.url()).pathname === '/api/usage');
        await page.reload();
        await T.heading(vi('Dashboard')).waitFor();
        assert.equal(await T.documentLanguage(), 'vi', 'the document language is restored after a dashboard reload');
        // The body is read again through the page's cookies, not from the response of the reload: a body of a response the
        // reload navigated away from is no longer available.
        const usageURL = (await usageRequest).url();
        const usage = (await (await page.request.get(usageURL)).json()).data;
        const latestBucket = Math.max(...usage.series.map(item => Date.parse(item.start)));
        assert.ok(Number.isFinite(latestBucket), 'the seeded bandwidth series includes a UTC bucket');
        const expectedDate = new Intl.DateTimeFormat('vi-VN', { timeZone: 'UTC', year: 'numeric', month: '2-digit', day: '2-digit' }).format(latestBucket) + ' UTC';
        await T.eventually(async () => await T.bandwidthBucketDate('vi') === expectedDate, 'the latest bandwidth bucket is displayed in vi-VN UTC format');
        const totalBytes = Number(usage.totals.totalBytes);
        assert.ok(totalBytes >= 1024, 'the seeded bandwidth total shows a localized fractional unit');
        const expectedNumber = localizedBytes(totalBytes);
        assert.ok(expectedNumber.includes(','), 'the displayed bandwidth number has a Vietnamese decimal separator');
        await T.eventually(async () => await T.bandwidthRangeNumber('vi') === expectedNumber, 'the bandwidth total is displayed in vi-VN number format');
        await T.open('#/settings', vi('Settings'));

        await T.failNextLanguageSave('en');
        try {
          await T.chooseLanguage('en');
          await T.toast('Không thể lưu ngôn ngữ').waitFor();
          T.expectRefusal(500);
          assert.equal(await T.languageSelector().inputValue(), 'vi', 'a failed save restores the previous language');
          assert.equal(T.savedLanguage(), 'vi', 'a failed save leaves the stored language unchanged');
        } finally {
          await T.evidence?.cleanup(async () => { await T.allowLanguageSaves(); });
        }

        await T.chooseLanguage('en');
        await T.toast('Saved').waitFor();
        await T.eventually(() => T.savedLanguage() === 'en', 'English is restored for later scenarios');
        assert.equal(await T.documentLanguage(), 'en');
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => {
          T.db(`UPDATE settings SET value = jsonb_set(value, '{language}', '"en"') WHERE key='display'`);
          await page.reload();
          await page.waitForFunction(() => document.documentElement.lang === 'en');
        });
      }
    },

    // General: every preference is saved on the center and survives a reload.
    async preferences() {
      await T.open('#/settings', 'Settings');
      await T.choose(setting('Decimal places').locator('select'), '2');
      await T.toast('Saved').waitFor();
      await T.eventually(() => T.db("select value->>'decimals' from settings where key='display'") === '2', 'the decimal preference is stored');
      assert.equal(T.db("select value->>'decimals' from settings where key='display'"), '2');
      await T.settled();
      await T.choose(setting('Speed units').locator('select'), 'Mbps');
      await T.eventually(async () => (await T.api('/api/settings')).body.data.units === 'Mbps', 'speed units are stored');
      await T.choose(setting('Time zone').locator('select'), 'UTC');
      await T.eventually(async () => (await T.api('/api/settings')).body.data.timezone === 'UTC', 'time zone is stored');
      const clock = setting('12-hour clock').locator('input[type=checkbox]');
      if (!(await clock.isChecked())) await setting('12-hour clock').locator('.switch').click();
      await T.eventually(async () => (await T.api('/api/settings')).body.data.hour12 === true, '12-hour clock is enabled');
      await T.choose(setting('Default time range').locator('select'), '24h');
      await T.eventually(async () => (await T.api('/api/settings')).body.data.range === '24h', 'default time range is stored');
      await page.getByRole('radio', { name: 'Light' }).or(page.getByRole('tab', { name: 'Light' })).first().click();
      await T.eventually(async () => (await T.api('/api/settings')).body.data.theme === 'light', 'light theme is stored');
      assert.equal((await T.api('/api/settings')).body.data.hour12, true);
      await page.reload();
      await T.heading('Settings').waitFor();
      assert.equal(await setting('Decimal places').locator('select').inputValue(), '2', 'the preference survives a reload');
      assert.equal(await setting('Time zone').locator('select').inputValue(), 'UTC');
      // Put the defaults back so later scenarios see the usual numbers.
      await T.choose(setting('Decimal places').locator('select'), '1'); await T.settled();
      await T.choose(setting('Speed units').locator('select'), 'auto'); await T.settled();
      await T.choose(setting('Time zone').locator('select'), 'browser'); await T.settled();
      if (await clock.isChecked()) await setting('12-hour clock').locator('.switch').click();
      await T.eventually(async () => (await T.api('/api/settings')).body.data.hour12 === false, '12-hour clock default is restored');
      await T.choose(setting('Default time range').locator('select'), '7d'); await T.settled();
      await page.getByRole('radio', { name: 'Dark' }).or(page.getByRole('tab', { name: 'Dark' })).first().click(); await T.settled();
    },
  };
}
