import { test } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import axe from 'axe-core';
import { runtime } from './runtime.mjs';
import { envelope, startServer } from '../ui-fixtures/server.mjs';
import { fileURLToPath } from 'node:url';
import { scanSources, scanUiDirectory } from '../lib/dictionary-coverage.mjs';

// registerCleanup(fn) is the explicit teardown hook. It defaults to t.after, so existing callers and options are unchanged.
async function openBrowserPage(t, options = {}, registerCleanup = cleanup => t.after(cleanup)) {
  const browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
    : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ?
      { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
  registerCleanup(browserCloseTask(() => browser.close()));
  const context = await browser.newContext(options);
  registerCleanup(() => context.close());
  return context.newPage();
}

// Playwright waits for the launched process and profile cleanup. A clean exit took 5,983 ms on .100 (JOOST-327).
function browserCloseTask(close, timeoutMs = 10_000) {
  return Object.assign(close, { label: 'browser close', timeoutMs });
}

function deferred() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return { promise, resolve };
}

function withDeadline(promise, ms, label) {
  let timer;
  const deadline = new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(`${label} exceeded ${ms}ms`)), ms); });
  return Promise.race([promise, deadline]).finally(() => clearTimeout(timer));
}

// Attempts every task in order. A failure never skips a later task and no earlier error is lost.
async function runCleanups(tasks, { timeoutMs } = {}) {
  const errors = [];
  for (const [index, task] of tasks.entries()) {
    try {
      const limitMs = task.timeoutMs ?? timeoutMs;
      await (limitMs === undefined ? task()
        : withDeadline((async () => task())(), limitMs, task.label ?? `cleanup task ${index + 1}`));
    } catch (error) { errors.push(error); }
  }
  if (errors.length === 1) throw errors[0];
  if (errors.length) throw new AggregateError(errors, `${errors.length} cleanup tasks failed`);
}

// Drain routes while the server still answers, then close context and browser (reverse registration), then the server.
// The browser process has its own bounded close; route drain, context and server use taskMs.
function teardownBrowserTest({ page, browserCleanups, server, taskMs = 5_000 }) {
  const drain = Object.assign(() => page?.unrouteAll({ behavior: 'wait' }), { label: 'route drain' });
  return runCleanups([drain, ...[...browserCleanups].reverse(), () => server.close()], { timeoutMs: taskMs });
}

// The language selector is labelled in the language of the page.
const languageField = page => page.getByLabel(/^(Language|Ngôn ngữ)$/);

async function fulfillListPage(route, rows) {
  const response = await route.fetch();
  const payload = await response.json();
  const url = new URL(route.request().url());
  const page = Number(url.searchParams.get('page') || 1);
  const size = Number(url.searchParams.get('size') || 100);
  payload.data = rows.slice((page - 1) * size, page * size);
  payload.meta.pagination = { current_page: page, per_page: size, total: rows.length, last_page: Math.max(1, Math.ceil(rows.length / size)) };
  await route.fulfill({ response, body: JSON.stringify(payload) });
}

test('AC2 localize keeps English date and number formatting and applies vi-VN formatting', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const timestamp = Date.parse('2026-11-17T09:08:07Z');
  const dateOptions = { timeZone: 'UTC', hour12: false, day: '2-digit', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit' };
  ST.setSettings({ timezone: 'UTC', units: 'Mbps' });

  assert.equal(ST.i18n.lang(), 'en');
  assert.equal(ST.fmt.num(12345.6, 1), '12,345.6');
  assert.equal(ST.fmt.date(timestamp, 'full'), new Intl.DateTimeFormat('en-GB', dateOptions).format(timestamp));

  ST.i18n.setLanguage('vi');
  assert.equal(ST.fmt.num(12345.6, 1), '12.345,6');
  assert.equal(ST.fmt.date(timestamp, 'full'), new Intl.DateTimeFormat('vi-VN', dateOptions).format(timestamp));
  assert.equal(ST.i18n.localize(64500, { type: 'identifier' }), '64500');
  assert.equal(ST.fmt.speed(1234.5), '1.234,5 Mbps');
});

test('AC1 demo language preference is applied and survives a reload', () => {
  const storage = new Map();
  const first = runtime('http://localhost', { demo: true, storage });
  first.ST.setSettings({ language: 'vi' });
  assert.equal(first.ST.i18n.lang(), 'vi');

  const reloaded = runtime('http://localhost', { demo: true, storage });
  assert.equal(reloaded.ST.settings().language, 'vi');
  assert.equal(reloaded.ST.i18n.lang(), 'vi');
});

test('AC1 remote language save uses settings API and applies only a successful response', async t => {
  const server = await startServer();
  t.after(server.close);
  const { ST } = runtime(server.origin);
  await ST.load();

  await ST.saveLanguage('vi');
  const write = server.control.requests.find(request => request.method === 'PUT' && request.path === '/api/settings');
  assert.equal(write.body.language, 'vi');
  assert.equal(ST.settings().language, 'vi');
  assert.equal(ST.i18n.lang(), 'vi');

  server.control.failWrites = 1;
  server.control.failWriteStatus = 500;
  await assert.rejects(ST.saveLanguage('en'), { status: 500 });
  assert.equal(ST.settings().language, 'vi');
  assert.equal(ST.i18n.lang(), 'vi');
});

test('JOOST-212 the Language description names the whole interface in English and Vietnamese', async t => {
  const server = await startServer();
  t.after(server.close);
  const page = await openBrowserPage(t);
  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');

  const englishRow = page.locator('.setting').filter({ hasText: 'Language' }).first();
  assert.equal(await englishRow.locator('.hint').textContent(), 'Choose the language for the whole interface, including dates and numbers.');

  await languageField(page).selectOption('vi');
  await page.getByText('Đã lưu', { exact: true }).waitFor();
  await page.waitForFunction(() => document.documentElement.lang === 'vi');
  const vietnameseRow = page.locator('.setting').filter({ hasText: 'Ngôn ngữ' }).first();
  assert.equal(await vietnameseRow.locator('.hint').textContent(), 'Chọn ngôn ngữ cho toàn bộ giao diện, bao gồm ngày tháng và số.');
});

test('JOOST-212 Settings tabs show the fade only at an overflowing edge', async t => {
  const server = await startServer();
  t.after(server.close);
  const page = await openBrowserPage(t, { viewport: { width: 390, height: 844 } });
  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');

  async function measureTabs() {
    return page.evaluate(() => {
      const frame = document.querySelector('.tabs-scroll');
      const tabs = frame.querySelector('.tabs');
      return {
        scrollWidth: tabs.scrollWidth,
        clientWidth: tabs.clientWidth,
        startFade: getComputedStyle(frame, '::before').display,
        endFade: getComputedStyle(frame, '::after').display,
        hasMoreAtStart: frame.classList.contains('has-overflow-start'),
        hasMoreAtEnd: frame.classList.contains('has-overflow-end'),
      };
    });
  }

  for (const language of ['en', 'vi']) {
    if (language === 'vi') {
      await languageField(page).selectOption('vi');
      await page.getByText('Đã lưu', { exact: true }).waitFor();
      await page.waitForFunction(() => document.documentElement.lang === 'vi');
    }
    for (const theme of ['dark', 'light']) {
      await page.evaluate(value => document.documentElement.setAttribute('data-theme', value), theme);
      await page.setViewportSize({ width: 390, height: 844 });
      await page.waitForFunction(() => document.querySelector('.tabs-scroll')?.classList.contains('has-overflow-end'));
      const narrow = await measureTabs();
      assert.ok(narrow.scrollWidth > narrow.clientWidth, `${language}/${theme} tabs overflow at 390px`);
      assert.equal(narrow.endFade, 'block', `${language}/${theme} shows a fade where more tabs remain`);
      assert.equal(narrow.hasMoreAtEnd, true);

      await page.setViewportSize({ width: 1440, height: 900 });
      await page.waitForFunction(() => !document.querySelector('.tabs-scroll')?.classList.contains('has-overflow-end'));
      const wide = await measureTabs();
      assert.ok(wide.scrollWidth <= wide.clientWidth, `${language}/${theme} tabs fit at 1440px`);
      assert.equal(wide.endFade, 'none', `${language}/${theme} hides the fade when every tab fits`);
      assert.equal(wide.startFade, 'none');
    }
  }
});

test('AC1 AC2 AC3 Settings tabs and theme remain selected through native activation and redraw in English and Vietnamese', async t => {
  const locales = {
    en: {
      tabs: ['General', 'Speed test', 'Location', 'Notifications', 'Data', 'Bandwidth', 'Access', 'Activity log', 'Delivery history'],
      theme: ['Dark', 'Light'], speed: 'Speed test program',
    },
    vi: {
      tabs: ['Chung', 'Kiểm tra tốc độ', 'Vị trí', 'Thông báo', 'Dữ liệu', 'Băng thông', 'Truy cập', 'Nhật ký hoạt động', 'Lịch sử gửi'],
      theme: ['Tối', 'Sáng'], speed: 'Chương trình kiểm tra tốc độ',
    },
  };
  for (const [language, labels] of Object.entries(locales)) {
    await t.test(language, async sub => {
      const server = await startServer();
      sub.after(server.close);
      server.data.settings.language = language;
      const page = await openBrowserPage(sub, { serviceWorkers: 'block' });
      await page.context().route('**/*', route =>
        new URL(route.request().url()).origin === server.origin ? route.continue() : route.abort('blockedbyclient'));
      await page.context().addInitScript({ content: axe.source });
      const errors = [];
      page.on('console', message => { if (message.type() === 'error') errors.push(message.text()); });
      page.on('pageerror', error => errors.push(error.message));
      const tabs = page.locator('#view .tabs');
      const theme = page.locator('#view .seg');
      const ready = () => page.waitForFunction(code =>
        window.ST?.remote.status === 'ready' && document.documentElement.lang === code, language);

      async function checkSelection(group, expectedLabels, selected) {
        const buttons = group.getByRole('tab');
        await buttons.last().waitFor();
        assert.deepEqual(await buttons.allTextContents(), expectedLabels);
        assert.deepEqual(await buttons.evaluateAll(elements => elements.map(button => ({
          selected: button.getAttribute('aria-selected'), active: button.classList.contains('on'),
        }))), expectedLabels.map((_, index) => ({ selected: String(index === selected), active: index === selected })));
        assert.equal(await group.getByRole('tab', { selected: true }).count(), 1);
      }

      async function checkAccessibility() {
        const violations = await page.evaluate(async () => {
          const result = await window.axe.run(document.querySelector('#view'), {
            runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa'] },
          });
          return result.violations.map(violation => violation.id);
        });
        assert.deepEqual(violations, []);
      }

      async function changeTheme(button, action, value) {
        const previous = await button.elementHandle();
        await action();
        await page.waitForFunction(({ element, theme }) =>
          !element.isConnected && window.ST.settings().theme === theme, { element: previous, theme: value });
        assert.equal(server.data.settings.theme, value);
      }

      await page.goto(`${server.origin}/#/settings`);
      await ready();
      await checkSelection(tabs, labels.tabs, 0);
      await checkSelection(theme, labels.theme, 0);
      await checkAccessibility();

      const speed = tabs.getByRole('tab', { name: labels.tabs[1], exact: true });
      await speed.focus();
      assert.equal(await speed.evaluate(button => document.activeElement === button), true);
      await speed.press('Enter');
      await page.getByText(labels.speed, { exact: true }).waitFor();
      await checkSelection(tabs, labels.tabs, 1);
      await checkAccessibility();

      await tabs.getByRole('tab', { name: labels.tabs[0], exact: true }).click();
      await checkSelection(tabs, labels.tabs, 0);
      const light = theme.getByRole('tab', { name: labels.theme[1], exact: true });
      await light.focus();
      assert.equal(await light.evaluate(button => document.activeElement === button), true);
      await changeTheme(light, () => light.press('Space'), 'light');
      await checkSelection(theme, labels.theme, 1);
      const dark = theme.getByRole('tab', { name: labels.theme[0], exact: true });
      await changeTheme(dark, () => dark.click(), 'dark');
      await checkSelection(theme, labels.theme, 0);

      const rejectedLight = theme.getByRole('tab', { name: labels.theme[1], exact: true });
      const rejectedButton = await rejectedLight.elementHandle();
      await page.evaluate(() => {
        const write = window.ST.setSettings;
        window.ST.setSettings = patch => {
          if (JSON.stringify(patch) !== '{"theme":"light"}') return write(patch);
          window.ST.setSettings = write;
          window.themeWriteRejected = true;
          return Promise.reject(Object.assign(new Error('Settings write rejected'), { status: 500 }));
        };
      });
      await rejectedLight.click();
      await page.waitForFunction(() => window.themeWriteRejected === true);
      await page.getByText('Settings write rejected', { exact: true }).waitFor();
      await page.evaluate(() => { delete window.themeWriteRejected; });
      assert.equal(await rejectedButton.evaluate(element => element.isConnected), true);
      await checkSelection(theme, labels.theme, 0);
      assert.equal(await page.evaluate(() => window.ST.settings().theme), 'dark');
      assert.equal(server.data.settings.theme, 'dark');

      await page.reload();
      await ready();
      await checkSelection(tabs, labels.tabs, 0);
      await checkSelection(theme, labels.theme, 0);
      await checkAccessibility();
      assert.deepEqual(errors, []);
    });
  }
});

test('AC3 a successful language write falls back to its saved value when reconciliation read fails', async t => {
  const server = await startServer();
  t.after(server.close);
  let failSettingsRead = false;
  const fetch = async (url, init) => {
    const path = new URL(url).pathname;
    const method = (init && init.method || 'GET').toUpperCase();
    if (path === '/api/settings' && method === 'GET' && failSettingsRead) {
      failSettingsRead = false;
      return new Response(JSON.stringify({ type: 'about:blank', title: 'Temporary failure', status: 503,
        detail: 'The settings read failed.' }), { status: 503, headers: { 'content-type': 'application/problem+json' } });
    }
    const response = await globalThis.fetch(url, init);
    if (path === '/api/settings' && method === 'PUT' && response.ok) failSettingsRead = true;
    return response;
  };
  const { ST } = runtime(server.origin, { fetch });
  await ST.load();

  const outcome = await ST.saveLanguage('vi');

  assert.equal(outcome.stale, false);
  assert.equal(server.data.settings.language, 'vi');
  assert.equal(ST.settings().language, 'vi');
  assert.equal(ST.i18n.lang(), 'vi');
});

test('AC3 the newest server language read wins when responses arrive out of order', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  const earlierRead = ST.i18n.beginLanguageRead();
  const latestRead = ST.i18n.beginLanguageRead();

  assert.equal(ST.i18n.applyLanguageRead('en', latestRead), true);
  assert.equal(ST.i18n.applyLanguageRead('vi', earlierRead), false);
  assert.equal(ST.i18n.lang(), 'en');
});

test('AC3 reversed language save responses leave the UI at the last saved server language', async () => {
  const { ST } = runtime('http://localhost', { demo: true });
  let serverLanguage = 'en';
  const writes = [];
  const persist = language => new Promise(resolve => writes.push({ language, resolve: () => resolve({ language }) }));
  const readLanguage = () => {
    const read = ST.i18n.beginLanguageRead();
    return Promise.resolve(ST.i18n.applyLanguageRead(serverLanguage, read));
  };

  const earlierSave = ST.i18n.saveLanguage('vi', persist, readLanguage);
  const laterSave = ST.i18n.saveLanguage('en', persist, readLanguage);
  await Promise.resolve();
  assert.deepEqual(writes.map(write => write.language), ['vi', 'en']);

  serverLanguage = 'en';
  writes[1].resolve();
  await laterSave;
  writes[0].resolve();
  await earlierSave;

  assert.equal(ST.i18n.lang(), 'en');
});

test('AC3 a successful Vietnamese save stays successful when its follow-up read fails', async t => {
  const server = await startServer();
  t.after(server.close);
  const page = await openBrowserPage(t);
  let failFollowUpRead = false;

  await page.route('**/api/settings', async route => {
    const request = route.request();
    if (request.method() === 'GET' && failFollowUpRead) {
      failFollowUpRead = false;
      return route.fulfill({ status: 503, contentType: 'application/problem+json', body: JSON.stringify({
        type: 'about:blank', title: 'Temporary failure', status: 503, detail: 'The settings read failed.'
      }) });
    }
    if (request.method() === 'PUT' && request.postDataJSON().language === 'vi') {
      const response = await route.fetch();
      failFollowUpRead = true;
      return route.fulfill({ response });
    }
    return route.continue();
  });

  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await languageField(page).selectOption('vi');
  await page.getByText('Đã lưu', { exact: true }).waitFor();

  assert.equal(server.data.settings.language, 'vi');
  assert.equal(await page.evaluate(() => ST.settings().language), 'vi');
  assert.equal(await page.evaluate(() => ST.i18n.lang()), 'vi');
  assert.equal(await languageField(page).inputValue(), 'vi');
  assert.equal(await page.locator('#toasts .toast.error').count(), 0);
  assert.equal(await page.getByText('Could not save language', { exact: true }).count(), 0);
  assert.equal(await page.getByText('Không thể lưu ngôn ngữ', { exact: true }).count(), 0);
});

test('AC3 an earlier save failure is silent after a later language save succeeds', async () => {
  const { ST } = runtime('http://localhost', { demo: true });
  let serverLanguage = 'en';
  let delayFirstRead = true;
  let releaseFirstRead;
  const firstReadGate = new Promise(resolve => { releaseFirstRead = resolve; });
  let firstReadStarted;
  const firstReadReady = new Promise(resolve => { firstReadStarted = resolve; });
  const readLanguage = () => {
    const read = ST.i18n.beginLanguageRead();
    if (delayFirstRead) {
      delayFirstRead = false;
      firstReadStarted();
      return firstReadGate.then(() => ST.i18n.applyLanguageRead(serverLanguage, read));
    }
    return Promise.resolve(ST.i18n.applyLanguageRead(serverLanguage, read));
  };
  const events = [];
  const firstSave = ST.i18n.saveLanguage('vi', () => Promise.reject(new Error('offline')), readLanguage)
    .then(result => { if (!result.stale) events.push('first saved'); }, () => events.push('first error'));
  await firstReadReady;

  const secondSave = ST.i18n.saveLanguage('en', () => {
    serverLanguage = 'en';
    return Promise.resolve({ language: 'en' });
  }, readLanguage).then(result => { if (!result.stale) events.push('second saved'); }, () => events.push('second error'));
  await secondSave;
  releaseFirstRead();
  await firstSave;

  assert.deepEqual(events, ['second saved']);
  assert.equal(ST.i18n.lang(), 'en');
});

test('AC3 a failed English save rereads and keeps the successful Vietnamese server value', async t => {
  const server = await startServer();
  t.after(server.close);
  const page = await openBrowserPage(t);
  let firstWritePersisted;
  const firstPersisted = new Promise(resolve => { firstWritePersisted = resolve; });
  let releaseFirstWrite;
  const firstWriteGate = new Promise(resolve => { releaseFirstWrite = resolve; });
  t.after(() => releaseFirstWrite());

  await page.route('**/api/settings', async route => {
    const request = route.request();
    if (request.method() !== 'PUT') return route.continue();
    const language = request.postDataJSON().language;
    if (language === 'vi') {
      const response = await route.fetch();
      firstWritePersisted();
      await firstWriteGate;
      return route.fulfill({ response });
    }
    if (language === 'en' && server.data.settings.language === 'vi') {
      return route.fulfill({ status: 503, contentType: 'application/problem+json', body: JSON.stringify({
        type: 'about:blank', title: 'Temporary failure', status: 503, detail: 'Retry the settings save.'
      }) });
    }
    return route.continue();
  });

  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  const selector = languageField(page);
  await selector.selectOption('vi');
  await firstPersisted;
  assert.equal(server.data.settings.language, 'vi');
  await languageField(page).selectOption('en');
  releaseFirstWrite();

  await page.getByText('Không thể lưu ngôn ngữ', { exact: true }).waitFor();
  assert.equal(server.data.settings.language, 'vi');
  assert.equal(await page.evaluate(() => ST.settings().language), 'vi');
  assert.equal(await page.evaluate(() => ST.i18n.lang()), 'vi');
  assert.equal(await page.locator('html').getAttribute('lang'), 'vi');
  assert.equal(await languageField(page).inputValue(), 'vi');
});

test('AC3 R1 a Vietnamese save applies after an English load when the held PUT succeeds', async t => {
  const server = await startServer();
  t.after(server.close);
  const page = await openBrowserPage(t);
  let releasePut;
  const putGate = new Promise(resolve => { releasePut = resolve; });
  let heldPut;
  const putHeld = new Promise(resolve => { heldPut = resolve; });
  t.after(() => releasePut());

  await page.route('**/api/settings', async route => {
    const request = route.request();
    if (request.method() !== 'PUT' || request.postDataJSON().language !== 'vi') return route.continue();
    heldPut();
    await putGate;
    return route.continue();
  });
  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await languageField(page).selectOption('vi');
  await putHeld;

  assert.equal(server.data.settings.language, 'en');
  await page.evaluate(() => ST.load());
  assert.equal(await page.evaluate(() => ST.settings().language), 'en');
  releasePut();
  await page.getByText('Đã lưu', { exact: true }).waitFor();

  assert.equal(server.data.settings.language, 'vi');
  assert.equal(await page.evaluate(() => ST.settings().language), 'vi');
  assert.equal(await page.evaluate(() => ST.i18n.lang()), 'vi');
  assert.equal(await page.locator('html').getAttribute('lang'), 'vi');
  assert.equal(await languageField(page).inputValue(), 'vi');
});

test('AC3 R2 a failed language save during an English load restores Vietnamese and shows the translated error', async t => {
  const server = await startServer();
  t.after(server.close);
  server.data.settings.language = 'vi';
  const page = await openBrowserPage(t);
  let releasePut;
  const putGate = new Promise(resolve => { releasePut = resolve; });
  let heldPut;
  const putHeld = new Promise(resolve => { heldPut = resolve; });
  t.after(() => releasePut());

  await page.route('**/api/settings', async route => {
    const request = route.request();
    if (request.method() !== 'PUT' || request.postDataJSON().language !== 'en') return route.continue();
    heldPut();
    await putGate;
    return route.fulfill({ status: 500, contentType: 'application/problem+json', body: JSON.stringify({
      type: 'about:blank', title: 'Temporary failure', status: 500, detail: 'Retry the settings save.'
    }) });
  });
  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await languageField(page).selectOption('en');
  await putHeld;

  await page.evaluate(() => ST.load());
  assert.equal(await page.evaluate(() => ST.settings().language), 'vi');
  releasePut();
  await page.getByText('Không thể lưu ngôn ngữ', { exact: true }).waitFor();

  assert.equal(server.data.settings.language, 'vi');
  assert.equal(await page.evaluate(() => ST.settings().language), 'vi');
  assert.equal(await page.evaluate(() => ST.i18n.lang()), 'vi');
  assert.equal(await page.locator('html').getAttribute('lang'), 'vi');
  assert.equal(await languageField(page).inputValue(), 'vi');
});

test('AC3 R2 an in-flight English settings snapshot cannot revert a saved Vietnamese language', async t => {
  const server = await startServer();
  t.after(server.close);
  let releaseNodes;
  const nodesGate = new Promise(resolve => { releaseNodes = resolve; });
  let nodesRead;
  const nodesReadReady = new Promise(resolve => { nodesRead = resolve; });
  t.after(() => releaseNodes());
  const fetch = async (url, init) => {
    const response = await globalThis.fetch(url, init);
    if (new URL(url).pathname === '/api/nodes') {
      nodesRead();
      await nodesGate;
    }
    return response;
  };
  const { ST } = runtime(server.origin, { fetch });

  const loading = ST.load();
  await nodesReadReady;
  await ST.saveLanguage('vi');
  releaseNodes();
  await loading;

  assert.equal(server.data.settings.language, 'vi');
  assert.equal(ST.settings().language, 'vi');
  assert.equal(ST.i18n.lang(), 'vi');
});

test('AC3 a delayed Vietnamese response rereads English after a newer server save', async t => {
  const server = await startServer();
  t.after(server.close);
  const page = await openBrowserPage(t);
  let firstWritePersisted;
  const firstPersisted = new Promise(resolve => { firstWritePersisted = resolve; });
  let releaseFirstWrite;
  const firstWriteGate = new Promise(resolve => { releaseFirstWrite = resolve; });
  t.after(() => releaseFirstWrite());

  await page.route('**/api/settings', async route => {
    if (route.request().method() !== 'PUT' || route.request().postDataJSON().language !== 'vi') return route.continue();
    const response = await route.fetch();
    firstWritePersisted();
    await firstWriteGate;
    return route.fulfill({ response });
  });
  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await page.evaluate(() => {
    const save = ST.saveLanguage;
    ST.saveLanguage = language => save(language).finally(() => { window.languageSaveFinished = true; });
  });
  await languageField(page).selectOption('vi');
  await firstPersisted;
  assert.equal(server.data.settings.language, 'vi');

  const otherClient = runtime(server.origin);
  await otherClient.ST.load();
  await otherClient.ST.saveLanguage('en');
  assert.equal(server.data.settings.language, 'en');

  await page.evaluate(() => ST.load());
  assert.equal(await page.evaluate(() => ST.settings().language), 'en');
  releaseFirstWrite();
  await page.waitForFunction(() => window.languageSaveFinished === true);

  assert.equal(server.data.settings.language, 'en');
  assert.equal(await page.evaluate(() => ST.settings().language), 'en');
  assert.equal(await page.evaluate(() => ST.i18n.lang()), 'en');
  assert.equal(await page.locator('html').getAttribute('lang'), 'en');
  assert.equal(await languageField(page).inputValue(), 'en');
});

test('AC3 an English snapshot read before a Vietnamese save cannot revert its later server read', async t => {
  const server = await startServer();
  t.after(server.close);
  const page = await openBrowserPage(t);
  let releasePut;
  const putGate = new Promise(resolve => { releasePut = resolve; });
  let heldPut;
  const putHeld = new Promise(resolve => { heldPut = resolve; });
  let releaseNodes;
  const nodesGate = new Promise(resolve => { releaseNodes = resolve; });
  let heldNodes;
  const nodesHeld = new Promise(resolve => { heldNodes = resolve; });
  let captureSnapshotSettings = false;
  let snapshotSettingsRead;
  const snapshotSettingsReady = new Promise(resolve => { snapshotSettingsRead = resolve; });
  let holdSnapshotNodes = false;
  t.after(() => { releasePut(); releaseNodes(); });

  await page.route('**/api/settings', async route => {
    const request = route.request();
    if (request.method() === 'PUT' && request.postDataJSON().language === 'vi') {
      heldPut();
      await putGate;
      return route.continue();
    }
    if (request.method() === 'GET' && captureSnapshotSettings) {
      captureSnapshotSettings = false;
      const response = await route.fetch();
      const payload = await response.json();
      snapshotSettingsRead(payload.data.language);
      return route.fulfill({ response, body: JSON.stringify(payload) });
    }
    return route.continue();
  });
  await page.route('**/api/nodes**', async route => {
    if (!holdSnapshotNodes) return route.continue();
    heldNodes();
    await nodesGate;
    return route.continue();
  });

  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  await languageField(page).selectOption('vi');
  await putHeld;

  captureSnapshotSettings = true;
  holdSnapshotNodes = true;
  await page.evaluate(() => { window.pendingSnapshotLoad = ST.load(); });
  assert.equal(await snapshotSettingsReady, 'en');
  await nodesHeld;

  releasePut();
  await page.getByText('Đã lưu', { exact: true }).waitFor();
  assert.equal(server.data.settings.language, 'vi');
  releaseNodes();
  await page.evaluate(() => window.pendingSnapshotLoad);

  assert.equal(await page.evaluate(() => ST.settings().language), 'vi');
  assert.equal(await page.evaluate(() => ST.i18n.lang()), 'vi');
  assert.equal(await page.locator('html').getAttribute('lang'), 'vi');
  assert.equal(await languageField(page).inputValue(), 'vi');
});

test('AC2 R3 Vietnamese pages localize UTC bandwidth dates, fractional locations, and monthly counts without changing ASN identifiers', async t => {
  const server = await startServer();
  t.after(server.close);
  server.data.settings.language = 'vi';
  server.data.settings.timezone = 'Asia/Ho_Chi_Minh';
  const page = await openBrowserPage(t, { timezoneId: 'Asia/Ho_Chi_Minh' });

  await page.route('**/api/usage**', async route => {
    if (new URL(route.request().url()).pathname !== '/api/usage') return route.continue();
    const response = await route.fetch();
    const payload = await response.json();
    payload.data.totals.totalBytes = 1536;
    payload.data.series[0].start = '2026-11-17T23:30:00.000Z';
    await route.fulfill({ response, body: JSON.stringify(payload) });
  });
  await page.route('**/api/ip/addresses**', async route => {
    const response = await route.fetch();
    const payload = await response.json();
    payload.data[0].geo = { lat: 1e-7, lon: 106.9876, radiusKm: 1000.5, qualityScore: 75.5, city: 'Ho Chi Minh City',
      region: 'Ho Chi Minh', country: 'Vietnam', countryCode: 'VN', timezone: 'Asia/Ho_Chi_Minh', isp: 'Fixture ISP',
      asn: 64500, asnOrg: 'Fixture Network', source: 'fixture' };
    await route.fulfill({ response, body: JSON.stringify(payload) });
  });
  await page.route('**/api/reports/monthly**', async route => {
    const response = await route.fetch();
    const payload = await response.json();
    delete payload.data.evidence; // Legacy report responses had no evidence metadata.
    payload.data.rows = [{ isp: 'Fixture ISP', asn: 64500, node: 'Contract node', plan: 'Fiber', avgDownMbps: 10,
      p95DownMbps: 20, deliveredPercent: 90, worstHoursUtc: [], failures: 1234, downtimeMinutes: 5678, ipChanges: 9012 }];
    await route.fulfill({ response, body: JSON.stringify(payload) });
  });

  await page.goto(`${server.origin}/#/`);
  await page.waitForFunction(() => ST.remote.status === 'ready');
  const bandwidth = page.locator('section.card').filter({ has: page.getByRole('heading', { name: 'Băng thông', exact: true }) });
  await bandwidth.getByRole('cell', { name: '17/11/2026 UTC', exact: true }).waitFor();
  assert.equal(await bandwidth.locator('.stat-value').first().innerText(), '1,5 KB');

  await page.goto(`${server.origin}/#/network`);
  await page.getByRole('row').filter({ hasText: '203.0.113.9' }).click();
  const location = await page.getByRole('dialog').innerText();
  assert.ok(location.includes('0,0000001, 106,9876'));
  assert.ok(location.includes('Khoảng 1.000,5 km'));
  assert.ok(location.includes('75,5 / 100'));
  assert.ok(location.includes('AS64500'));
  assert.ok(!location.includes('AS64.500'));

  await page.keyboard.press('Escape');
  await page.goto(`${server.origin}/#/isps`);
  const monthPicker = page.locator('select.report-month');
  await monthPicker.waitFor();
  const vietnameseMonths = await monthPicker.locator('option').evaluateAll(options => options.map(option => ({ value: option.value, label: option.label })));
  const viMonth = vietnameseMonths[0];
  assert.match(viMonth.value, /^\d{4}-\d{2}$/);
  assert.equal(viMonth.label, new Intl.DateTimeFormat('vi-VN', { timeZone: 'Asia/Ho_Chi_Minh', year: 'numeric', month: 'long' }).format(Date.parse(`${viMonth.value}-15T12:00:00Z`)));
  const viMonthRequest = page.waitForRequest(request => {
    const url = new URL(request.url());
    return url.pathname === '/api/reports/monthly' && url.searchParams.get('month') === viMonth.value;
  });
  await monthPicker.selectOption(viMonth.value);
  const viRequest = await viMonthRequest;
  assert.equal(new URL(viRequest.url()).searchParams.get('month'), viMonth.value);
  const report = page.locator('[data-report-preview]');
  await report.getByRole('cell', { name: '1.234', exact: true }).waitFor();
  assert.equal(await report.getByRole('cell', { name: '5.678', exact: true }).innerText(), '5.678');
  assert.equal(await report.getByRole('cell', { name: '9.012', exact: true }).innerText(), '9.012');
  assert.match(await report.innerText(), /Thiếu thông tin đo/);
  assert.doesNotMatch(await report.innerText(), /1440|Số lần mất kết nối đã xác nhận/);
  assert.ok((await report.innerText()).includes('AS64500'));
  assert.ok(!(await report.innerText()).includes('AS64.500'));

  await page.goto(`${server.origin}/#/settings`);
  await languageField(page).selectOption('en');
  await page.getByText('Saved', { exact: true }).waitFor();
  await page.goto(`${server.origin}/#/isps`);
  const englishMonthPicker = page.locator('select.report-month');
  await englishMonthPicker.waitFor();
  const englishMonths = await englishMonthPicker.locator('option').evaluateAll(options => options.map(option => ({ value: option.value, label: option.label })));
  assert.ok(englishMonths.every(option => /^\d{4}-\d{2}$/.test(option.value) && option.label === option.value));
  const enMonth = englishMonths[0].value;
  const enMonthRequest = page.waitForRequest(request => {
    const url = new URL(request.url());
    return url.pathname === '/api/reports/monthly' && url.searchParams.get('month') === enMonth;
  });
  await englishMonthPicker.selectOption(enMonth);
  const enRequest = await enMonthRequest;
  assert.equal(new URL(enRequest.url()).searchParams.get('month'), enMonth);
  await report.getByText('Measurement details unavailable. A gap alone cannot confirm an outage.').waitFor();
  assert.doesNotMatch(await report.innerText(), /1440|Confirmed outage intervals/);
  await page.goto(`${server.origin}/#/network`);
  await page.getByRole('row').filter({ hasText: '203.0.113.9' }).click();
  const englishLocation = await page.getByRole('dialog').innerText();
  assert.ok(englishLocation.includes('1e-7, 106.9876'));
  assert.ok(englishLocation.includes('About 1000.5 km'));
  assert.ok(!englishLocation.includes('1,000.5 km'));
});

test('AC3 cleanup runs every task in order and keeps every failure', async () => {
  const order = [];
  const first = new Error('first');
  const second = new Error('second');
  await assert.rejects(runCleanups([
    async () => { order.push('drain'); throw first; },
    async () => { order.push('context'); throw second; },
    async () => { order.push('server'); },
  ]), error => error instanceof AggregateError && error.errors[0] === first && error.errors[1] === second);
  assert.deepEqual(order, ['drain', 'context', 'server']);
  await assert.rejects(runCleanups([async () => { throw first; }, async () => {}]), error => error === first);
  await runCleanups([]);
});

test('AC3 teardown surfaces a stuck drain deadline and still runs every cleanup step', async () => {
  const order = [];
  const closeFailure = new Error('context close failed');
  const page = { unrouteAll: async () => { order.push('drain'); await new Promise(() => {}); } };
  const browserCleanups = [() => { order.push('browser'); }, () => { order.push('context'); throw closeFailure; }];
  const server = { close: async () => { order.push('server'); } };
  await assert.rejects(teardownBrowserTest({ page, browserCleanups, server, taskMs: 20 }),
    error => error instanceof AggregateError && error.errors.length === 2
      && /^route drain exceeded 20ms$/.test(error.errors[0].message) && error.errors[1] === closeFailure);
  assert.deepEqual(order, ['drain', 'context', 'browser', 'server']);
});

test('AC3 a graceful browser close can outlast the other cleanup deadlines', async () => {
  const order = [];
  const page = { unrouteAll: () => { order.push('drain'); } };
  const server = { close: () => { order.push('server'); } };
  const close = browserCloseTask(async () => {
    await new Promise(resolve => setTimeout(resolve, 40));
    order.push('browser');
  }, 1_000);
  const browserCleanups = [close, () => { order.push('context'); }];
  await teardownBrowserTest({ page, browserCleanups, server, taskMs: 20 });
  assert.deepEqual(order, ['drain', 'context', 'browser', 'server']);
});

test('AC3 a stalled browser close reports its deadline and still closes the server', async () => {
  const pending = deferred();
  const order = [];
  const page = { unrouteAll: () => { order.push('drain'); } };
  const server = { close: () => { order.push('server'); } };
  const close = browserCloseTask(() => {
    order.push('browser');
    return pending.promise;
  }, 20);
  const browserCleanups = [close, () => { order.push('context'); }];
  try {
    await assert.rejects(teardownBrowserTest({ page, browserCleanups, server, taskMs: 1_000 }),
      { message: 'browser close exceeded 20ms' });
    assert.deepEqual(order, ['drain', 'context', 'browser', 'server']);
  } finally {
    pending.resolve();
  }
});

test('AC3 teardown keeps an injected cleanup failure and still closes browser and server', async t => {
  const server = await startServer();
  const browserCleanups = [];
  const injected = new Error('injected cleanup failure');
  let page;
  let teardown;
  const teardownOnce = () => teardown ??= teardownBrowserTest({ page, browserCleanups, server });
  t.after(() => teardownOnce().catch(error => { if (error !== injected) throw error; }));
  page = await openBrowserPage(t, {}, cleanup => browserCleanups.push(cleanup));
  browserCleanups.push(() => { throw injected; });
  await assert.rejects(teardownOnce(), error => error === injected);
  assert.equal(page.isClosed(), true);
  assert.equal(page.context().browser().isConnected(), false);
  await assert.rejects(fetch(server.origin));
});

test('AC2 teardown drains a parked route.fetch before closing the context', async t => {
  const server = await startServer();
  const browserCleanups = [];
  const entered = deferred();
  const drainEntered = deferred();
  const gate = deferred();
  const outcome = {};
  const events = [];
  let page;
  let teardown;
  const teardownOnce = () => teardown ??= teardownBrowserTest({ page, browserCleanups, server });
  // Runs after pass or fail: release the route, then the bounded shared teardown closes everything and keeps every error.
  t.after(() => { gate.resolve(); return teardownOnce(); });
  page = await openBrowserPage(t, {}, cleanup => browserCleanups.push(cleanup));
  // Record milestones on the real objects; each wrapper delegates to the original method, so behavior is unchanged.
  const trace = (target, name, label, onStart) => {
    const original = target[name].bind(target);
    target[name] = async (...args) => {
      events.push(`${label}:start`);
      onStart?.();
      try { return await original(...args); } finally { events.push(`${label}:end`); }
    };
  };
  const context = page.context();
  trace(page, 'unrouteAll', 'drain', () => drainEntered.resolve());
  trace(context, 'close', 'context-close');
  trace(context.browser(), 'close', 'browser-close');
  await page.route('**/api/dashboard**', async route => {
    try {
      events.push('handler:parked');
      entered.resolve();
      await gate.promise;
      events.push('handler:resumed');
      const response = await route.fetch();
      await route.fulfill({ response });
      outcome.status = response.status();
      outcome.closedAfter = page.isClosed();
      events.push('handler:done');
    } catch (error) {
      outcome.error = error;
      throw error;
    }
  });
  await page.goto(`${server.origin}/#/`, { waitUntil: 'commit' });
  await withDeadline(entered.promise, 10_000, 'parked route');
  const draining = teardownOnce();
  await withDeadline(drainEntered.promise, 10_000, 'teardown drain');
  // Flush event-loop turns (no timers). A teardown that skipped the await would reach context close within these,
  // while the handler is still blocked on the gate, so nothing but the drain start may be recorded yet.
  for (let turn = 0; turn < 5; turn += 1) await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(events, ['handler:parked', 'drain:start']);
  assert.equal(page.isClosed(), false);
  gate.resolve();
  await withDeadline(draining, 30_000, 'teardown');
  assert.ifError(outcome.error);
  assert.equal(outcome.status, 200);
  assert.equal(outcome.closedAfter, false);
  assert.deepEqual(events, [
    'handler:parked', 'drain:start', 'handler:resumed', 'handler:done', 'drain:end',
    'context-close:start', 'context-close:end', 'browser-close:start', 'browser-close:end'
  ]);
  assert.equal(page.isClosed(), true);
  assert.equal(page.context().browser().isConnected(), false);
  await assert.rejects(fetch(server.origin));
});


test('AC3 live fixture response error stays visible while page and context are open', async t => {
  const server = await startServer();
  const browserCleanups = [];
  const captured = deferred();
  const outcome = {};
  let page;
  let teardown;
  const teardownOnce = () => teardown ??= teardownBrowserTest({ page, browserCleanups, server });
  t.after(() => teardownOnce());
  page = await openBrowserPage(t, {}, cleanup => browserCleanups.push(cleanup));
  await page.route(url => url.pathname === '/api/results' && url.searchParams.get('probe') === 'ac3', async route => {
    try {
      // A real loopback response that is not JSON (the served HTML shell), so fulfillListPage's own response.json() fails.
      const invalid = {
        fetch: () => route.fetch({ url: `${server.origin}/` }),
        request: () => route.request(),
        fulfill: options => route.fulfill(options)
      };
      try {
        await fulfillListPage(invalid, [{ id: 1 }]);
        outcome.error = new Error('fulfillListPage unexpectedly accepted a non-JSON response');
      } catch (error) {
        outcome.error = error;
      }
      outcome.pageOpen = !page.isClosed();
      outcome.browserConnected = page.context().browser().isConnected();
    } catch (error) {
      outcome.handlerError = error;
    } finally {
      // Always settle the intercepted request and release the signal, even if the checks above threw.
      try { await route.abort('failed'); } catch (error) { outcome.abortError = error; } finally { captured.resolve(); }
    }
  });
  await page.goto(`${server.origin}/`, { waitUntil: 'domcontentloaded' });
  const evaluating = page.evaluate(url => fetch(url).then(() => 'fulfilled', () => 'rejected'),
    `${server.origin}/api/results?probe=ac3&page=1&size=10`);
  const [settled] = await Promise.all([
    withDeadline(evaluating, 10_000, 'in-page fetch'),
    withDeadline(captured.promise, 10_000, 'invalid fixture response')
  ]);
  // The original parsing error is still visible, and page, context and browser are still open.
  assert.equal(settled, 'rejected');
  assert.ok(outcome.error instanceof SyntaxError, `expected the original SyntaxError, got ${outcome.error}`);
  assert.ifError(outcome.handlerError);
  assert.ifError(outcome.abortError);
  assert.equal(outcome.pageOpen, true);
  assert.equal(outcome.browserConnected, true);
  assert.equal(page.isClosed(), false);
  await withDeadline(teardownOnce(), 30_000, 'teardown');
  assert.equal(page.isClosed(), true);
  await assert.rejects(fetch(server.origin));
});

for (const language of ['en', 'vi']) {
  test(`AC2 displayed counts preserve English and localize Vietnamese (${language})`, async t => {
    const server = await startServer();
    const browserCleanups = [];
    let page;
    t.after(() => teardownBrowserTest({ page, browserCleanups, server }));
    server.data.settings.language = language;
    page = await openBrowserPage(t, {}, cleanup => browserCleanups.push(cleanup));
    const total = 1234;
    const expected = language === 'vi' ? '1.234' : '1234';
    // Words the page shows come from the dictionary of the language under test, so only the numbers are spelled out here.
    const { ST: translation } = runtime('http://localhost');
    translation.i18n.setLanguage(language);
    const tx = (key, values) => translation.i18n.t(key, values);
    const now = Date.now();
    const results = Array.from({ length: total }, (_, index) => ({ ...server.data.result, id: `result-${index}`,
      ts: new Date(now - index * 60000).toISOString(), status: 'failed', failureClass: 'rate_limited', down: null, up: null, ping: null }));
    const changes = Array.from({ length: total }, (_, index) => ({ nodeId: server.data.node.id,
      ts: new Date(now - index * 60000).toISOString(), from: `203.0.113.${index % 250 + 1}`, to: `198.51.100.${index % 250 + 1}` }));
    const events = Array.from({ length: total }, (_, index) => ({ ...server.data.event, id: `event-${index}`,
      ...(index < 7 && { title: `Fixture alert ${index + 1}` }), ...(index === total - 1 && { severity: 'info' }) }));
    const expectedBadge = language === 'vi' ? '1.233' : '1233';
    const audit = Array.from({ length: total }, (_, index) => ({ id: `audit-${index}`, ts: new Date(now - index * 1000).toISOString(),
      actor: 'owner@example.com', action: 'settings.update', authMethod: 'session', targetType: 'settings', targetId: '', summary: 'Changed settings', remote: '127.0.0.1' }));
    let expandedNodes = false;
    const nodes = Array.from({ length: total }, (_, index) => ({ ...server.data.node,
      id: index === 0 ? server.data.node.id : `node-${index}`, name: `Node ${index + 1}` }));

    await page.route('**/api/results**', async route => {
      if (new URL(route.request().url()).pathname !== '/api/results') return route.continue();
      await fulfillListPage(route, results);
    });
    await page.route('**/api/ip/history**', async route => {
      if (new URL(route.request().url()).pathname !== '/api/ip/history') return route.continue();
      await fulfillListPage(route, changes);
    });
    await page.route('**/api/alerts/summary**', async route => {
      if (new URL(route.request().url()).pathname !== '/api/alerts/summary') return route.continue();
      const open = events.filter(event => !event.acked);
      const badge = open.filter(event => event.severity !== 'info' && (event.resolvedAt == null || Date.now() - Date.parse(event.resolvedAt) < 72 * 60 * 60 * 1000));
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(envelope({ events: open.slice(0, 6), openCount: open.length, badgeCount: badge.length })) });
    });
    await page.route('**/api/alerts/events**', async route => {
      if (new URL(route.request().url()).pathname !== '/api/alerts/events') return route.continue();
      await fulfillListPage(route, events);
    });
    await page.route('**/api/nodes**', async route => {
      if (!expandedNodes || new URL(route.request().url()).pathname !== '/api/nodes') return route.continue();
      await fulfillListPage(route, nodes);
    });
    await page.route('**/api/audit**', async route => {
      if (new URL(route.request().url()).pathname !== '/api/audit') return route.continue();
      const response = await route.fetch();
      const payload = await response.json();
      payload.data = audit;
      payload.meta.pagination.total = total;
      await route.fulfill({ response, body: JSON.stringify(payload) });
    });
    await page.route('**/api/dashboard**', async route => {
      const response = await route.fetch();
      const payload = await response.json();
      payload.data.current.ips = total;
      await route.fulfill({ response, body: JSON.stringify(payload) });
    });
    await page.route('**/api/stats/**', async route => {
      const path = new URL(route.request().url()).pathname;
      if (!['/api/stats/summary', '/api/stats/trend', '/api/stats/heatmap', '/api/stats/distribution'].includes(path)) return route.continue();
      const response = await route.fetch();
      const payload = await response.json();
      if (path === '/api/stats/summary') payload.data.forEach(item => { item.current.count = total; });
      if (path === '/api/stats/trend') payload.data.forEach(item => { item.points = [{ ts: new Date(now).toISOString(), value: 90, count: total }]; });
      if (path === '/api/stats/heatmap') {
        payload.data.cells.forEach(cell => { cell.value = null; cell.count = 0; });
        payload.data.cells[0].value = 90;
        payload.data.cells[0].count = total;
      }
      if (path === '/api/stats/distribution') payload.data.forEach(item => {
        item.count = total;
        item.bins = [{ from: 90, to: 91, count: total, percent: 100 }];
      });
      await route.fulfill({ response, body: JSON.stringify(payload) });
    });

    await page.goto(`${server.origin}/#/`);
    await page.waitForFunction(() => ST.remote.status === 'ready');
    const dashboardCount = page.locator('.stat').filter({ hasText: language === 'vi' ? 'Lần đổi IP' : 'IP changes' }).locator('.stat-value');
    await dashboardCount.waitFor();
    assert.equal(await dashboardCount.locator('span').first().innerText(), expected);
    const openAlerts = page.locator('.card').filter({ has: page.getByRole('heading', { name: tx('Open alerts'), exact: true }) });
    assert.deepEqual(await openAlerts.locator('.list-row .grow > div:first-child').allInnerTexts(),
      events.slice(0, 6).map(event => event.title));
    assert.equal(await openAlerts.getByText(events[6].title, { exact: true }).count(), 0);

    await page.goto(`${server.origin}/#/nodes/node-contract`);
    const nodeSummary = tx('{failed} failed; {excluded} rate-limited excluded of {total}', { failed: expected, excluded: expected, total: expected });
    await page.getByText(nodeSummary, { exact: true }).waitFor();

    await page.goto(`${server.origin}/#/history`);
    const history = page.locator('.pager');
    await page.getByText(tx('{count} results', { count: language === 'vi' ? '1.234' : '1,234' }), { exact: true }).waitFor();
    await page.getByLabel(tx('Rows per page')).selectOption('100');
    for (let index = 0; index < 11; index++) await page.getByTitle(tx('Next page')).click();
    const pageRange = language === 'vi' ? tx('{start}–{end} of {total}', { start: '1.101', end: '1.200', total: '1.234' }) : tx('{start}–{end} of {total}', { start: '1101', end: '1200', total: '1,234' });
    await history.getByText(pageRange, { exact: true }).waitFor();

    await page.goto(`${server.origin}/#/stats`);
    await page.getByText(language === 'vi' ? `Contract node: ${expected} mẫu` : `Contract node: ${expected} samples`, { exact: false }).waitFor();
    const distribution = page.locator('.card').filter({ has: page.getByRole('heading', { name: tx('Distribution'), exact: true }) });
    await distribution.getByText(tx('{count} tests', { count: expected }), { exact: true }).waitFor();
    await distribution.locator(`svg[aria-label="${tx('Distribution for {name}', { name: 'Contract node' })}"] rect.hit`).first().hover();
    await distribution.locator('.tooltip.show').getByText(`${expected} (100%)`, { exact: true }).waitFor();
    const heatmap = page.locator('.card').filter({ has: page.getByRole('heading', { name: tx('Week at a glance'), exact: true }) });
    const heatCell = heatmap.getByRole('gridcell').first();
    await heatCell.focus();
    await heatCell.getAttribute('aria-label').then(label => assert.ok(label.includes(tx('{count} tests', { count: expected }))));
    await heatmap.locator('.tooltip.show').getByText(expected, { exact: true }).waitFor();

    await page.goto(`${server.origin}/#/settings`);
    await page.getByRole('tab', { name: tx('Activity log') }).click();
    await page.getByText(tx('{count} changes shown.', { count: expected }), { exact: true }).waitFor();

    await page.goto(`${server.origin}/#/alerts`);
    await page.locator('.nav a[href="#/alerts"] .badge').getByText(expectedBadge, { exact: true }).waitFor();
    await page.getByRole('tab', { name: new RegExp(`${tx('Activity')}\\s*${expected.replace('.', '\\.')}`) }).waitFor();
    expandedNodes = true;
    await page.evaluate(() => ST.load());
    await page.waitForFunction(() => ST.remote.status === 'ready' && ST.nodes().length === 1234);
    const activeNodeCount = page.locator(`.sidebar-actions .chip[title="${tx('Nodes reporting')}"]`);
    await activeNodeCount.getByText(tx('{active} of {total} nodes active', { active: expected, total: expected }), { exact: true }).waitFor();
  });
}

test('AC2 R4 delta percentages preserve English output and use Vietnamese separators without changing rounding', async t => {
  const server = await startServer();
  t.after(server.close);
  const page = await openBrowserPage(t);
  await page.goto(`${server.origin}/?demo=1#/settings`);
  const percentage = (language, current, previous) => page.evaluate(({ language, current, previous }) => {
    ST.i18n.setLanguage(language);
    return ST.ui.deltaTag(current, previous, true).textContent;
  }, { language, current, previous });

  assert.equal(await percentage('en', 10001, 1), '▲ 1000000.0%');
  assert.equal(await percentage('vi', 10001, 1), '▲ 1.000.000,0%');
  assert.equal(await percentage('en', 1011.5, 1000), '▲ 1.1%');
  assert.equal(await percentage('vi', 1011.5, 1000), '▲ 1,1%');
});

test('AC2 the dictionary of a language takes entries with named placeholders and refuses an unknown language', () => {
  const { ST } = runtime('http://localhost', { demo: true });
  ST.i18n.add('vi', { 'Run {node} now': 'Chạy {node} ngay' });
  ST.i18n.setLanguage('vi');
  assert.equal(ST.i18n.t('Run {node} now', { node: 'Hà Nội' }), 'Chạy Hà Nội ngay');
  assert.equal(ST.i18n.t('Could not save language'), 'Không thể lưu ngôn ngữ');
  assert.equal(ST.i18n.t('Not in the dictionary {name}', { name: 'x' }), 'Not in the dictionary x');
  ST.i18n.setLanguage('en');
  assert.equal(ST.i18n.t('Run {node} now', { node: 'VM1' }), 'Run VM1 now');
  assert.throws(() => ST.i18n.add('fr', {}), error => error.name === 'RangeError');
});

// JOOST-101 dictionary coverage guard: every string the UI passes to a translation helper has a Vietnamese entry.
const uiScriptDirectory = fileURLToPath(new URL('../../ui/assets/js', import.meta.url));

test('AC1 AC2 every string passed to a translation helper under ui/assets/js has a Vietnamese entry', () => {
  const report = scanUiDirectory(uiScriptDirectory);
  assert.equal(report.message, '', report.message);
  assert.deepEqual(report.missing, []);
  // A scan that finds almost nothing would pass for the wrong reason, so the scanned volume is bounded from below.
  assert.ok(report.files >= 20, `scanned ${report.files} files`);
  assert.ok(report.calls >= 1500, `scanned ${report.calls} translation calls`);
});

test('AC1 the translation calls whose key is not one plain literal are exactly the reviewed list', () => {
  // A new dynamic call cannot be judged statically: it fails here until its source is reviewed and listed with a reason.
  // Every row is [file, text after the opening parenthesis]; the comment above it says why its keys are covered.
  const reviewed = [
    // The wrapper in api.js passes its own parameter through; its callers are scanned as literals.
    ['api.js', 'key, values); };'],
    // Navigation labels are the literal label: fields of the nav table in app.js.
    ['app.js', "n.label), n.badge && open ? h('span', {"],
    // ST.rangeLabels getters in store.js return tr() of four literals.
    ['app.js', 'ST.rangeLabels[s.range])));'],
    // Page title: the page name capitalised into the literal nav labels.
    ['app.js', "current.page.replace(/([A-Z])/g, ' $1')."],
    // Alert channel names Email, Telegram, Slack and Webhook are literals in a table in the same file.
    ['pages/alerts.js', "{ email: 'Email', telegram: 'Telegram',"],
    // limitedKey is one of four literal strings assigned just above the call.
    ['pages/dashboard.js', 'limitedKey, { count: F.num(cur.rateLimit'],
    // Two ternaries between literal strings.
    ['pages/dashboard.js', "e.resolvedAt ? '{name} · {time} · resolv"],
    ['pages/dashboard.js', "e.resolvedAt ? ' · {time} · resolved' :"],
    // Values of the CHANNELS and STATUSES tables, which hold literal English labels.
    ['pages/delivery-history.js', "CHANNELS[value]) : tr('Other'); }"],
    ['pages/delivery-history.js', "status.label) : tr('Unknown'),"],
    // Ternaries between literal strings.
    ['pages/nodes.js', "n.enabled ? 'Pause' : 'Resume'), { icon:"],
    ['pages/nodes.js', "n.enabled ? '{name} paused' : '{name} re"],
    ['pages/nodes.js', "n.agent !== '1.4.2' ? 'v{version} (updat"],
    ['pages/schedules.js', "v ? '{name} resumed' : '{name} paused',"],
    // c.name, c.to, c.secret and c.secretHint come from the literal channel table in settings.js.
    ['pages/settings.js', 'c.name);'],
    ['pages/settings.js', 'c.to), name: channelLabel }) }));'],
    ['pages/settings.js', "c.secretHint)), 'aria-label': tr('{field"],
    ['pages/settings.js', 'c.secret), name: channelLabel }) }));'],
    // ev.title is the title of a notification event the center offers; every one of the 35 Title values in
    // internal/center/catalog/events.go has an entry in i18n-vi.js, so the key always exists.
    ['pages/settings.js', 'ev.title) }))); });'],
    // The capitalised channel name: telegram, email, slack and webhook become the literal channel names.
    ['pages/settings.js', 'name.charAt(0).toUpperCase() + name.slic'],
    // The next five are c.name from the same literal channel table.
    ['pages/settings.js', 'c.name) })));'],
    ['pages/settings.js', "c.name), error: delivery.error }) : tr('"],
    ['pages/settings.js', "c.name) }), 'error');"],
    ['pages/settings.js', "c.name) }) : error.message, 'error');"],
    // c[1] and c[2] are the literal columns of the demo channel table in settings.js.
    ['pages/settings.js', "c[1]), null, h('div', { class: 'stack',"],
    ['pages/settings.js', 'c[1]) }))),'],
    ['pages/settings.js', 'c[2]), name: tr(c[1]) }) }),'],
    ['pages/settings.js', 'c[1]) }) }),'],
    ['pages/settings.js', 'c[1]) })); } }))));'],
    // Ternaries between literal strings; the argument starts on the next line.
    ['pages/stats.js', 'hourly'],
    ['pages/stats.js', 'hi'],
    ['pages/stats.js', "hourly ? 'Hourly average of {metric}' :"],
    // The event types ip_change, isp_change and alert become the literals "ip change", "isp change" and "alert".
    ['pages/stats.js', "event.type.replace('_', ' ')), eventTS ="],
    // DAYS is the literal list Mon to Sun at the top of the file.
    ['pages/stats.js', 'day); }), cols: Array.apply(null, Array('],
    // The wrapper in session.js passes its own parameter through; its callers are scanned as literals.
    ['session.js', 'key, values); };'],
    // The failure classes are the literal values of the lookup object in the argument.
    ['ui.js', "({ rate_limited: 'Rate limited', no_netw"],
    // A ternary between two literal strings.
    ['ui.js', "d > 0 ? 'Up {percent}% compared with the"]
  ];
  const found = scanUiDirectory(uiScriptDirectory).dynamic.map(call => [call.file, call.snippet]);
  assert.deepEqual(found, reviewed);
});

test('AC2 the scanner names a key that the dictionary lacks, with its file and line', () => {
  const dictionary = { 'Known text': 'Văn bản đã biết', 'Known {name}': 'Đã biết {name}' };
  const source = [
    "var tr = ST.i18n.t;",
    "tr('Known text');",
    "tr('Known {name}', { name: 'x' });",
    "tr('Missing via tr');",
    "ST.i18n.t(\"Missing via namespace\");",
    "translate(`Missing in a template`);",
    "U.btn(tr('Missing inside a button'), onClick);",
    "// tr('Missing in a comment');",
    "/* tr('Missing in a block comment'); */",
    "var note = \"tr('Missing in a string') // not a comment\";",
    "tr('Missing after a string // not a comment');"
  ].join('\n');
  const report = scanSources([{ name: 'fixture.js', text: source }], dictionary);
  assert.deepEqual(report.missing, [
    { file: 'fixture.js', line: 4, key: 'Missing via tr' },
    { file: 'fixture.js', line: 5, key: 'Missing via namespace' },
    { file: 'fixture.js', line: 6, key: 'Missing in a template' },
    { file: 'fixture.js', line: 7, key: 'Missing inside a button' },
    { file: 'fixture.js', line: 11, key: 'Missing after a string // not a comment' }
  ]);
  assert.equal(report.calls, 7);
  assert.match(report.message, /"Missing via tr" \(fixture\.js:4\)/);
  assert.match(report.message, /"Missing inside a button" \(fixture\.js:7\)/);
});

test('AC2 the scanner reports nothing for a fixture whose keys are all in the dictionary', () => {
  const report = scanSources([{ name: 'fixture.js', text: "var tr = ST.i18n.t;\ntr('Known text');\ntr('It\\'s');\n" }],
    { 'Known text': 'x', "It's": 'y' });
  assert.equal(report.calls, 2);
  assert.equal(report.message, '');
  assert.deepEqual(report.missing, []);
  assert.deepEqual(report.dynamic, []);
});

test('AC1 the scanner reports a new call whose key is not one plain literal as dynamic', () => {
  const source = "tr(key);\ntr('a' + b);\ntr(`x ${y}`);\ntr('Known text');\n";
  const report = scanSources([{ name: 'fixture.js', text: source }], { 'Known text': 'x' });
  assert.deepEqual(report.dynamic.map(call => [call.file, call.line]), [['fixture.js', 1], ['fixture.js', 2], ['fixture.js', 3]]);
  assert.deepEqual(report.missing, []);
});

for (const language of ['vi', 'en']) {
  test('AC2 boundaries show localized UTC with fraction (' + language + ')', async (t) => {
    const server = await startServer();
    t.after(server.close);
    server.data.settings.language = language;
    const page = await openBrowserPage(t, { timezoneId: 'Asia/Ho_Chi_Minh' });
    const from = '2026-10-01T00:00:00Z';
    const through = '2026-10-21T23:59:59.123456789Z';
    await page.route('**/api/reports/monthly**', (route) => route.fulfill({
      json: envelope({ from, evidence: { through, capMinutes: 1440, confirmedOutageIntervals: 0 }, rows: [] })
    }));
    await page.goto(server.origin + '/#/isps');
    const box = page.locator('[data-report-preview]').filter({ hasText: '123456789' }).first();
    await box.waitFor({ timeout: 5000 });
    const text = await box.innerText();
    const [start, end] = await page.evaluate(([lang, a, b]) => {
      const f = (iso) => new Intl.DateTimeFormat(lang === 'vi' ? 'vi-VN' : 'en-GB', {
        year: 'numeric', month: 'short', day: '2-digit',
        hour: '2-digit', minute: '2-digit', second: '2-digit', timeZone: 'UTC'
      }).format(new Date(iso));
      const sep = lang === 'vi' ? ',' : '.';
      return [f(a), f(b.replace(/\.\d+Z$/, 'Z')).replace('23:59:59', '23:59:59' + sep + '123456789')];
    }, [language, from, through]);
    assert.ok(text.includes(start), 'start: ' + text);
    assert.ok(text.includes(end), 'through: ' + text);
    assert.match(text, /UTC/);
    assert.ok(!text.includes(from) && !text.includes(through), 'raw ISO leaked');
  });
}
