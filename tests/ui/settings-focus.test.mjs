import assert from 'node:assert/strict';
import test, { after } from 'node:test';
import { setTimeout as sleep } from 'node:timers/promises';
import { chromium } from 'playwright';
import { startServer } from '../ui-fixtures/server.mjs';

const locales = {
  en: { general: 'General', speed: 'Speed test', location: 'Location', speedHeading: 'Speed test program', light: 'Light', dark: 'Dark', units: 'Speed units', decimals: 'Decimal places', nodes: 'Nodes', last: 'Delivery history' },
  vi: { general: 'Chung', speed: 'Kiểm tra tốc độ', location: 'Vị trí', speedHeading: 'Chương trình kiểm tra tốc độ', light: 'Sáng', dark: 'Tối', units: 'Đơn vị tốc độ', decimals: 'Số chữ số thập phân', nodes: 'Node', last: 'Lịch sử gửi' },
};

async function openBrowser() {
  if (process.env.PW_TEST_CONNECT_WS_ENDPOINT) return chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT);
  const executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE;
  return chromium.launch({ headless: true, ...(executablePath ? { executablePath } : {}) });
}

// One bounded browser launch is shared by the file; each group test owns its own server and context.
let browserPromise;
const sharedBrowser = () => browserPromise ??= openBrowser();
after(async () => {
  const browser = await browserPromise?.catch(() => null);
  await browser?.close();
}, { timeout: 30_000 });

// Opt-in only: SETTINGS_FOCUS_DELAY=await-response:<ms>|await-commit:<ms> delays the first held write of EN theme writes.
const injected = process.env.SETTINGS_FOCUS_DELAY ?? '';
const injectedMatch = /^(await-response|await-commit):([1-9]\d{0,4})$/.exec(injected);
if (injected && !injectedMatch) throw new Error('SETTINGS_FOCUS_DELAY must be await-response:<ms> or await-commit:<ms>');

// Phase lines go straight to stderr so that a cancelled or killed case still shows the phase it was in.
function phaseLog(sub, language, behaviour) {
  const began = performance.now();
  let current, since, finished = false;
  const write = (state, detail = '') => process.stderr.write(`[settings-focus] locale=${language} behaviour=${behaviour} ` +
    `state=${state}${detail} at=${Math.round(performance.now() - began)}ms\n`);
  const close = state => {
    if (current) write(state, ` phase=${current} duration=${Math.round(performance.now() - since)}ms` +
      (state === 'ok' ? '' : ' naturalCause=unknown'));
    current = undefined;
  };
  const finish = state => {
    if (finished) return;
    close(state);
    finished = true;
  };
  sub.signal.addEventListener('abort', () => finish('cancelled'), { once: true });
  return {
    enter(phase) {
      if (finished) return;
      close('ok');
      current = phase;
      since = performance.now();
      write('start', ` phase=${phase}`);
    },
    note: (state, detail) => write(state, detail),
    pass: () => finish('ok'),
    fail: () => finish('failed'),
  };
}

const focused = control => control.evaluate(element => element === document.activeElement);
const selected = control => control.getAttribute('aria-selected');
// Outline extent (offset + width past the border box) of the focused control versus the clipping box of its scroll strip.
const focusRing = (control, strip) => control.evaluate((element, selector) => {
  const style = getComputedStyle(element), frame = element.closest(selector);
  const width = parseFloat(style.outlineWidth), extent = parseFloat(style.outlineOffset) + width;
  const item = element.getBoundingClientRect(), box = frame.getBoundingClientRect();
  const left = box.left + frame.clientLeft, top = box.top + frame.clientTop;
  return {
    ring: element.matches(':focus-visible') && style.outlineStyle === 'solid' && width >= 2,
    inside: item.left - extent >= left - 0.5 && item.top - extent >= top - 0.5 &&
      item.right + extent <= left + frame.clientWidth + 0.5 && item.bottom + extent <= top + frame.clientHeight + 0.5,
    extent, underline: parseFloat(style.borderBottomWidth),
  };
}, strip);

async function assertNeighbors(page, current, next, previous) {
  assert.equal(await focused(current), true);
  await page.keyboard.press('Tab');
  assert.equal(await focused(next), true, 'Tab goes to the next rendered control');
  await page.keyboard.press('Shift+Tab');
  assert.equal(await focused(current), true, 'Shift+Tab returns to the restored control');
  await page.keyboard.press('Shift+Tab');
  assert.equal(await focused(previous), true, 'Shift+Tab reaches the preceding control');
}

async function holdThemeResponse(fx, value, action, whilePending, afterCommit) {
  const { page, log } = fx;
  const delay = fx.delay;
  fx.delay = null;
  const held = new AbortController();
  const stop = AbortSignal.any([held.signal, fx.signal]);
  const stalled = async at => {
    if (delay?.at !== at) return false;
    log.note('injected', ` phase=delayed-response:${value}:${at} delay=${delay.ms}ms`);
    return sleep(delay.ms, false, { signal: stop }).catch(() => true);
  };
  const observed = Promise.withResolvers();
  const release = Promise.withResolvers();
  const path = '**/api/settings';
  const handler = async route => {
    const request = route.request();
    if (request.method() !== 'PUT' || request.postDataJSON().theme !== value) {
      await route.fallback();
      return;
    }
    const response = await route.fetch();
    if (await stalled('await-response')) return;
    observed.resolve(response.ok());
    await release.promise;
    if (await stalled('await-commit')) return;
    await route.fulfill({ response });
  };
  await page.route(path, handler);
  try {
    log.enter(`delayed-response:${value}:await-response`);
    await action();
    assert.equal(await observed.promise, true, 'fixture accepted the held theme write');
    log.enter(`delayed-response:${value}:while-pending`);
    await whilePending();
    release.resolve();
    log.enter(`delayed-response:${value}:await-commit`);
    await page.waitForFunction(theme => window.ST.settings().theme === theme, value);
    log.enter(`delayed-response:${value}:after-commit`);
    await afterCommit();
  } finally {
    held.abort();
    release.resolve();
    await page.unroute(path, handler);
  }
}

// Holds only the post-write ST.load GET /api/nodes (any query string) so the interim loading state stays on screen.
// Every other request, including the settings ETag GET and the PUT, passes through untouched.
async function holdReload(fx, action, whileLoading) {
  const { page, log } = fx;
  const requested = Promise.withResolvers();
  const release = Promise.withResolvers();
  const matches = url => url.pathname === '/api/nodes';
  const handler = async route => {
    const request = route.request();
    if (request.method() === 'GET') {
      requested.resolve(request);
      await release.promise;
    }
    await route.fallback();
  };
  await page.route(matches, handler);
  try {
    log.enter('delayed-response:reload:await-request');
    await action();
    const request = await requested.promise;
    assert.equal(request.method(), 'GET', 'fixture entered the held GET /api/nodes handler');
    assert.equal(new URL(request.url()).pathname, '/api/nodes');
    await page.waitForFunction(() => window.ST.remote?.status === 'loading');
    log.enter('delayed-response:reload:while-loading');
    await whileLoading();
    release.resolve();
    log.enter('delayed-response:reload:await-ready');
    await page.waitForFunction(() => window.ST.remote?.status === 'ready');
  } finally {
    release.resolve();
    await page.unroute(matches, handler);
  }
}

// Each group gets its own sandbox context and isolated fixture server. Only the baseline language is seeded.
async function openGroup(sub, language, labels, log) {
  log.enter('setup:browser');
  const browser = await sharedBrowser();
  log.enter('setup:fixture-server');
  const server = await startServer();
  sub.after(async () => {
    await server.close();
    log.note('cleanup', ' resource=fixture-server closed');
  });
  server.data.settings.language = language;
  log.enter('setup:context');
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, serviceWorkers: 'block' });
  sub.after(async () => {
    await context.close();
    log.note('cleanup', ' resource=browser-context closed');
  });
  await context.route('**/*', route => new URL(route.request().url()).origin === server.origin
    ? route.continue() : route.abort('blockedbyclient'));
  const page = await context.newPage();
  page.setDefaultTimeout(5000);
  // The isolated fixture has no delivery list endpoint: answer only that GET with an empty history.
  await page.route(url => url.pathname === '/api/notifications/deliveries', route => route.request().method() !== 'GET' ? route.fallback()
    : route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ success: true, code: 200, message: 'OK', data: [],
      meta: { pagination: { current_page: 1, per_page: 10, total: 0, last_page: 1 } }, errors: null }) }));
  log.enter('setup:navigation');
  await page.goto(`${server.origin}/#/settings`);
  await page.waitForFunction(code => window.ST?.remote.status === 'ready' && document.documentElement.lang === code, language);
  const tab = name => page.locator('#view .tabs').getByRole('tab', { name, exact: true });
  const theme = name => page.locator('#view .seg').getByRole('tab', { name, exact: true });
  return {
    page, server, log, signal: sub.signal,
    speed: tab(labels.speed), general: tab(labels.general), locationTab: tab(labels.location), last: tab(labels.last),
    dark: theme(labels.dark), light: theme(labels.light),
    units: page.getByRole('combobox', { name: labels.units, exact: true }),
    decimals: page.getByRole('combobox', { name: labels.decimals, exact: true }),
    view: page.locator('#view'),
  };
}

// Group A: tab strip focus restore on the wide strip, then the narrow-viewport strip.
async function tabStripGroup(fx, labels) {
  const { page, speed, general, locationTab, last, units, log } = fx;
  log.enter('behaviour:wide-strip-restore');
  const originalTab = await speed.elementHandle();
  await speed.focus();
  await speed.press('Enter');
  await page.getByText(labels.speedHeading, { exact: true }).waitFor();
  assert.equal(await originalTab.evaluate(element => element.isConnected), false);
  assert.equal(await selected(speed), 'true');
  const tabRing = await focusRing(speed, '.tabs');
  assert.equal(tabRing.ring, true, 'the restored tab shows a solid 2px :focus-visible outline');
  assert.equal(tabRing.inside, true, 'the tab outline is not clipped by the scrolling tab strip');
  assert.equal(tabRing.underline, 2, 'the selected tab keeps its 2px underline');
  assert.ok(tabRing.extent <= -tabRing.underline - 1, 'the tab outline stays clear of the selected underline');
  await assertNeighbors(page, speed, locationTab, general);

  await general.click();
  await units.waitFor();

  log.enter('behaviour:narrow-strip-restore');
  await page.setViewportSize({ width: 390, height: 844 });
  const previousLast = await last.elementHandle();
  await last.focus();
  await last.press('Enter');
  await page.waitForFunction(element => !element.isConnected, previousLast);
  assert.equal(await focused(last), true);
  assert.equal(await selected(last), 'true');
  assert.equal(await last.evaluate(button => {
    const frame = button.closest('.tabs'), item = button.getBoundingClientRect(), strip = frame.getBoundingClientRect();
    return frame.scrollWidth > frame.clientWidth && item.left >= Math.max(0, strip.left) - 1 &&
      item.right <= Math.min(innerWidth, strip.right) + 1;
  }), true, 'the restored tab is visible inside the viewport and scroll strip');
  await general.click();
  await units.waitFor();
  await page.setViewportSize({ width: 1440, height: 900 });
}

// Group B: theme segment restore and late theme writes versus newer focus targets.
async function themeWriteGroup(fx) {
  const { page, server, dark, light, units, decimals, log } = fx;
  log.enter('behaviour:theme-restore');
  await units.waitFor();
  const originalTheme = await light.elementHandle();
  await light.focus();
  await light.press('Space');
  await page.waitForFunction(element => !element.isConnected && window.ST.settings().theme === 'light', originalTheme);
  assert.equal(server.data.settings.theme, 'light');
  assert.equal(await selected(light), 'true');
  const segRing = await focusRing(light, '.seg');
  assert.equal(segRing.ring, true, 'the restored theme segment shows a solid 2px :focus-visible outline');
  assert.equal(segRing.inside, true, 'the theme segment outline is not clipped by the scrolling segment control');
  await assertNeighbors(page, light, units, dark);

  log.enter('behaviour:newer-theme-focus');
  // The user moves from the activating Dark button to Light while the response is pending.
  await dark.focus();
  await holdThemeResponse(fx, 'dark', () => dark.press('Space'), async () => {
    await page.keyboard.press('Tab');
    assert.equal(await focused(light), true);
  }, async () => {
    assert.equal(await selected(dark), 'true');
    assert.equal(await focused(light), true, 'redraw preserves the newer theme-button focus');
  });

  log.enter('behaviour:late-write-units-focus');
  // A late theme write must preserve focus on the unrelated Speed units replacement.
  await light.focus();
  await holdThemeResponse(fx, 'light', () => light.press('Space'), async () => {
    await page.keyboard.press('Tab');
    assert.equal(await focused(units), true);
  }, async () => {
    assert.equal(await selected(light), 'true');
    assert.equal(await focused(units), true, 'late theme response preserves the newer Speed units focus');
    await page.keyboard.press('Shift+Tab');
    assert.equal(await focused(light), true);
    await page.keyboard.press('Tab');
    assert.equal(await focused(units), true);
  });

  // Late Dark replies keep focus on the select reached by keyboard: 2 Tabs to Speed units, 3 Tabs to Decimal places.
  for (const [field, tabs, previous] of [[units, 2, light], [decimals, 3, units]]) {
    let replaced;
    log.enter(`behaviour:late-dark-${tabs}-tabs`);
    await dark.focus();
    await holdThemeResponse(fx, 'dark', () => dark.press('Space'), async () => {
      for (let stepIndex = 0; stepIndex < tabs; stepIndex += 1) await page.keyboard.press('Tab');
      assert.equal(await focused(field), true);
      replaced = await field.elementHandle();
    }, async () => {
      await page.waitForFunction(element => !element.isConnected, replaced);
      assert.equal(await selected(dark), 'true');
      assert.equal(await focused(field), true, `late Dark response preserves select focus after ${tabs} Tabs`);
      await page.keyboard.press('Shift+Tab');
      assert.equal(await focused(previous), true);
      await page.keyboard.press('Tab');
      assert.equal(await focused(field), true);
    });
    log.enter(`behaviour:reset-light-after-${tabs}-tabs`);
    await light.click();
    await page.waitForFunction(() => window.ST.settings().theme === 'light');
  }
}

// Group C: reload loading-state focus, stale focus key, and hash navigation. Light is reached by a real click/PUT.
async function reloadGroup(fx, labels) {
  const { page, dark, light, view, log } = fx;
  log.enter('behaviour:reload-baseline');
  await light.click();
  await page.waitForFunction(() => window.ST.settings().theme === 'light');

  // Ordinary refresh leaves the existing main view focus alone when no marked control owns focus.
  await view.focus();
  await page.evaluate(() => window.ST.refresh());
  assert.equal(await focused(view), true);

  log.enter('behaviour:loading-theme-focus');
  // Theme save reloads data: the interim loading placeholder must not lose the theme button focus.
  assert.equal(await selected(light), 'true', 'precondition: Light is the saved theme');
  await dark.focus();
  await holdReload(fx, () => dark.press('Space'), async () => {
    assert.equal(await page.evaluate(() => document.activeElement === document.body), true);
  });
  await page.waitForFunction(() => window.ST.settings().theme === 'dark');
  assert.equal(await selected(dark), 'true');
  assert.equal(await focused(dark), true, 'theme focus survives the interim loading redraw');
  await page.keyboard.press('Tab');
  assert.equal(await focused(light), true, 'Tab order continues from the restored theme button');
  await page.keyboard.press('Shift+Tab');
  assert.equal(await focused(dark), true);

  log.enter('behaviour:loading-main-focus');
  // Sidebar links are remounted on every render, so the newer target during loading is the persistent main#view.
  const viewHandle = await view.elementHandle();
  assert.equal(await view.evaluate(element => element.tagName === 'MAIN' && element.getAttribute('tabindex') === '-1'), true);
  assert.equal(await selected(dark), 'true', 'precondition: Dark is the saved theme');
  await light.focus();
  await holdReload(fx, () => light.press('Space'), async () => {
    await view.focus();
    assert.equal(await focused(view), true);
  });
  await page.waitForFunction(() => window.ST.settings().theme === 'light');
  assert.equal(await selected(light), 'true');
  assert.equal(new URL(page.url()).hash, '#/settings');
  assert.equal(await viewHandle.evaluate(element => element.isConnected && element === document.activeElement), true,
    'ready redraw keeps focus on the persistent main view');

  log.enter('behaviour:stale-focus-key');
  // A sidebar link takes real focus during the held reload, then a .brand click drops focus to body; the carried key is stale.
  assert.equal(await selected(light), 'true', 'precondition: Light is the saved theme');
  const nodesLink = page.getByRole('link', { name: labels.nodes, exact: true });
  await dark.focus();
  await holdReload(fx, () => dark.press('Space'), async () => {
    await nodesLink.focus();
    assert.equal(await focused(nodesLink), true, 'the attached sidebar link takes real focus after the held request starts');
    await page.locator('#sidebar .brand').click();
    assert.equal(await page.evaluate(() => document.activeElement === document.body), true);
  });
  await page.waitForFunction(() => window.ST.settings().theme === 'dark');
  assert.equal(await selected(dark), 'true');
  assert.equal(await focused(dark), false, 'ready redraw does not return focus to the stale theme key');
  assert.equal(await page.evaluate(() => document.activeElement === document.body), true);
  log.enter('behaviour:stale-key-light-reload');
  await holdReload(fx, () => light.click(), async () => {
    assert.equal(await page.evaluate(() => window.ST.remote.status), 'loading', 'Light save is held in the interim loading state');
  });
  await page.waitForFunction(() => window.ST.settings().theme === 'light');
  assert.equal(await selected(light), 'true', 'precondition: Light is the saved theme');

  log.enter('behaviour:hash-navigation');
  await dark.focus();
  await holdThemeResponse(fx, 'dark', () => dark.press('Space'), async () => {
    await page.getByRole('link', { name: labels.nodes, exact: true }).click();
    await page.waitForFunction(() => location.hash === '#/nodes' && document.activeElement?.id === 'view');
    assert.equal(await focused(view), true);
  }, async () => {
    assert.equal(new URL(page.url()).hash, '#/nodes');
    assert.equal(await focused(view), true, 'late settings redraw preserves focus established by hash navigation');
  });
}

const behaviours = new Map([[tabStripGroup, 'tab-strip'], [themeWriteGroup, 'theme-writes'], [reloadGroup, 'reload-navigation']]);

function focusCase(language, run) {
  return async sub => {
    const labels = locales[language];
    const behaviour = behaviours.get(run);
    const log = phaseLog(sub, language, behaviour);
    try {
      const fixture = await openGroup(sub, language, labels, log);
      if (injectedMatch && language === 'en' && behaviour === 'theme-writes') {
        fixture.delay = { at: injectedMatch[1], ms: Number(injectedMatch[2]) };
      }
      await run(fixture, labels);
      log.pass();
    } catch (error) {
      log.fail();
      throw error;
    }
  };
}

const deadline = { timeout: 30_000 };
test('AC1 tab strip focus restore (en)', deadline, focusCase('en', tabStripGroup));
test('AC1 AC2 theme writes keep keyboard focus and respect a newer focus target (en)', deadline, focusCase('en', themeWriteGroup));
test('AC1 AC2 AC3 reload and navigation keep or release focus correctly (en)', deadline, focusCase('en', reloadGroup));
test('AC1 tab strip focus restore (vi)', deadline, focusCase('vi', tabStripGroup));
test('AC1 AC2 theme writes keep keyboard focus and respect a newer focus target (vi)', deadline, focusCase('vi', themeWriteGroup));
test('AC1 AC2 AC3 reload and navigation keep or release focus correctly (vi)', deadline, focusCase('vi', reloadGroup));
