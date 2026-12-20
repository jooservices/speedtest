// Capture the real primary response before the fixture adds its two recent IP changes.
export async function primePrimaryDashboard(T) {
  const warm = await T.api('/api/dashboard?range=6h');
  T.assert.equal(warm.status, 200, 'the primary snapshot is available before seeding');
  const { current, previous } = warm.body.data;
  T.assert.deepEqual([current.ips, previous.ips], [0, 0], 'the primary snapshot starts without IP changes');
  return warm.body;
}

export async function selectKpiEngine(T, range) {
  const engine = T.page.getByLabel('Engine', { exact: true });
  const [response] = await Promise.all([
    T.page.waitForResponse(item => {
      const url = new URL(item.url());
      return url.pathname === '/api/dashboard' && url.searchParams.get('range') === range &&
        url.searchParams.get('engine') === 'librespeed' && item.request().method() === 'GET' && item.status() === 200;
    }),
    T.choose(engine, 'librespeed'),
  ]);
  const { data } = await response.json();
  await T.settled();
  T.assert.equal(await engine.inputValue(), 'librespeed', 'the KPI cards use the fixture engine');
  return data;
}

// Only the range persists. Check it before selecting the engine again so the
// selection cannot conceal a failed settings save. The optional replay is
// restricted to the unfiltered 6h request during this reload.
export async function reloadKpiDashboard(T, range, stalePrimary) {
  const { page, assert } = T;
  const primary = url => url.pathname === '/api/dashboard' && url.searchParams.get('range') === '6h' && !url.searchParams.has('engine');
  let replayed = false;
  const replay = async route => {
    await route.fulfill({ status: 200, json: stalePrimary });
    replayed = true;
  };
  if (stalePrimary) await page.route(primary, replay);
  try {
    await page.reload();
    await T.heading('Dashboard').waitFor();
    await T.settled();
    assert.equal(await page.locator('#topbar select').first().inputValue(), range, 'the saved range survives reload');
    if (stalePrimary) assert.ok(replayed, 'the reload consumed the pre-fixture primary snapshot');
  } finally {
    if (stalePrimary) await page.unroute(primary, replay);
  }
  return selectKpiEngine(T, range);
}
