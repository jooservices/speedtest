// Selects a top-bar time range and proves the change was saved and then applied. The listeners are registered before
// the change, match only this page's own PUT /api/settings carrying that range, report a rejected or undelivered write
// at once, and are always removed. The first 412 is ignored because the app retries a stale ETag once with the same range; a second
// one is the app's final answer and is reported.
export const SETTINGS_PATH = '/api/settings';

function isRangeWrite(request, origin, range) {
  const url = new URL(request.url());
  if (url.origin !== origin || url.pathname !== SETTINGS_PATH || request.method() !== 'PUT') return false;
  let body;
  try { body = request.postDataJSON(); } catch { return false; } // a body that is not JSON is not a settings write
  return body?.range === range;
}

export function watchRangeSave(page, { origin, range, timeout = 30000 }) {
  let dispose = () => {};
  const saved = new Promise((resolve, reject) => {
    const settle = (action, value) => { dispose(); action(value); };
    let stale = 0;
    const onResponse = response => {
      if (!isRangeWrite(response.request(), origin, range)) return;
      if (response.status() === 412 && ++stale === 1) return;
      if (response.ok()) settle(resolve);
      else settle(reject, new Error(`saving the ${range} range failed with HTTP ${response.status()}`));
    };
    const onFailed = request => {
      if (isRangeWrite(request, origin, range)) settle(reject, new Error(`saving the ${range} range was not delivered`));
    };
    const timer = setTimeout(() => settle(reject, new Error(`no ${range} range save within ${timeout} ms`)), timeout);
    dispose = () => {
      clearTimeout(timer);
      page.off('response', onResponse);
      page.off('requestfailed', onFailed);
    };
    page.on('response', onResponse);
    page.on('requestfailed', onFailed);
  });
  return { saved, dispose: () => dispose() };
}

// The range already shown sends no write. Either way the step ends once the page state holds the range.
export async function chooseSavedRange(T, range) {
  const { page } = T;
  const select = page.locator('#topbar select').first();
  if (await select.inputValue() !== range) {
    const watch = watchRangeSave(page, { origin: new URL(page.url()).origin, range });
    try {
      await Promise.all([watch.saved, T.choose(select, range)]);
    } finally {
      watch.dispose();
    }
  }
  await page.waitForFunction(value => ST.settings().range === value, range);
}
