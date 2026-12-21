const HOUR = 60 * 60 * 1000;
const WINDOWS = [['6h', 6 * HOUR], ['24h', 24 * HOUR], ['7d', 168 * HOUR], ['30d', 720 * HOUR]];

export async function verifyBandwidthRanges(T) {
  const { page, assert } = T;
  const rangeSelect = page.locator('#topbar select').first();
  const initial = await rangeSelect.inputValue();
  const bandwidth = T.bandwidthCard();
  const groupSelect = bandwidth.getByLabel('Bandwidth period', { exact: true });
  const initialGroup = await groupSelect.inputValue();

  async function selectRange(range, duration) {
    const responsePromise = page.waitForResponse(response => {
      const url = new URL(response.url());
      const from = url.searchParams.get('from'), to = url.searchParams.get('to');
      return url.pathname === '/api/usage' && from && to && Date.parse(to) - Date.parse(from) === duration;
    });
    const [response] = await Promise.all([responsePromise, T.choose(rangeSelect, range)]);
    assert.ok(response.ok(), range + ' usage request succeeds');
    const url = new URL(response.url());
    const { data } = await response.json();
    const from = new Date(Date.parse(url.searchParams.get('from'))).toISOString();
    const to = new Date(Date.parse(url.searchParams.get('to'))).toISOString();
    assert.equal(new Date(data.from).toISOString(), from, range + ' retains its inclusive start');
    assert.equal(new Date(data.to).toISOString(), to, range + ' retains its exclusive end');
    const engine = url.searchParams.get('engine');
    assert.ok(!engine || ['ookla', 'librespeed'].includes(engine), 'usage query uses a supported engine');
    assert.equal(url.searchParams.get('isp'), null, 'the ordered bandwidth fixture has no ISP filter');
    const engineFilter = engine ? ` AND engine = '${engine}'` : '';
    const fixtureTotal = Number(T.db(`SELECT COALESCE(SUM(COALESCE(bytes_down, 0) + COALESCE(bytes_up, 0)), 0)
      FROM results WHERE ts >= '${from}'::timestamptz AND ts < '${to}'::timestamptz${engineFilter}`));
    assert.equal(data.totals.totalBytes, fixtureTotal, range + ' usage matches the seeded byte counters');
    const figures = await page.evaluate(values => values.map(value => ST.fmt.bytes(value)), [
      data.totals.totalBytes, data.monthToDate.totalBytes, data.projectedMonthEnd.totalBytes, data.previousMonth.totalBytes,
    ]);
    await T.eventually(async () => {
      const actual = await bandwidth.locator('.stat-value').allInnerTexts();
      return actual.length === figures.length && figures.every((figure, index) => actual[index] === figure);
    }, range + ' selected and calendar usage match their separate API totals');
    const buckets = new Set(data.series.map(item => [item.start, item.nodeId, item.engine, item.ispId || ''].join('|')));
    const rows = bandwidth.locator('table').last().locator('tbody tr');
    assert.equal(await rows.count(), buckets.size, range + ' only renders the requested daily bandwidth buckets');
  }

  await runWithRestores(
    async () => {
      if (initialGroup !== 'day') await T.choose(groupSelect, 'day');
      // Starting with a different value ensures all four windows exercise a fresh request.
      const windows = initial === WINDOWS[0][0] ? [...WINDOWS.slice(1), WINDOWS[0]] : WINDOWS;
      for (const [range, duration] of windows) await selectRange(range, duration);
    },
    async () => {
      if (await rangeSelect.inputValue() !== initial) {
        await selectRange(initial, WINDOWS.find(([range]) => range === initial)[1]);
      }
    },
    async () => {
      if (await groupSelect.inputValue() !== initialGroup) await T.choose(groupSelect, initialGroup);
    },
  );
}

// Runs the exercise and then always attempts both restores, each independently.
// Restore failures are collected and never thrown inside finally, so a failed exercise
// propagates its identical thrown value. Restore failures surface only after a passing exercise.
export async function runWithRestores(exercise, restoreRange, restoreGroup) {
  const cleanupErrors = [];
  try {
    await exercise();
  } finally {
    for (const restore of [restoreRange, restoreGroup]) {
      try {
        await restore();
      } catch (error) {
        cleanupErrors.push(error);
      }
    }
  }
  if (cleanupErrors.length === 1) throw cleanupErrors[0];
  if (cleanupErrors.length > 1) throw new AggregateError(cleanupErrors, 'bandwidth range cleanup failed');
}

// One disposable fixture covers the Dashboard and Statistics bandwidth panels.
const ISP_ID = '22000000-0000-4000-8000-000000000220';
const GIB = 1024 ** 3;
const ROUTE = '**/api/usage?**';

function fixtureUsage(response, duration) {
  const u = new URL(response.url());
  return response.ok() && u.pathname === '/api/usage' && u.searchParams.get('isp') === ISP_ID
    && Date.parse(u.searchParams.get('to')) - Date.parse(u.searchParams.get('from')) === duration;
}

export async function verifySeededBandwidthSwitch(T) {
  const { page, assert } = T;
  const range = page.locator('#topbar select').first();
  const originalRange = await range.inputValue();
  const bandwidth = T.bandwidthCard();
  const isp = bandwidth.getByLabel('Bandwidth ISP', { exact: true });
  const selectWindow = (value, duration) => Promise.all([
    page.waitForResponse(response => fixtureUsage(response, duration)),
    T.choose(range, value),
  ]).then(([response]) => response.json().then(body => body.data));

  async function verifyTotal(data, total, buckets) {
    assert.equal(data.totals.totalBytes, total);
    assert.deepEqual(data.series.map(bucket => bucket.totalBytes).sort((a, b) => a - b), buckets);
    const displayed = await page.evaluate(value => ST.fmt.bytes(value), total);
    await T.eventually(async () => await T.bandwidthRangeNumber() === displayed, 'the selected seeded bandwidth is displayed');
    const bucketSums = await page.evaluate(values => values.map(value => ST.fmt.bytes(value)).sort(), buckets);
    const table = bandwidth.locator('table').last();
    assert.deepEqual((await table.locator('tbody tr td:last-child').allInnerTexts()).sort(), bucketSums);
  }

  let step = 'insert the two successful bandwidth results';
  let seeded = false;
  try {
    T.db(`INSERT INTO isps(id,asn,organisation,name) VALUES ('${ISP_ID}', 4200000220, 'JOOST-220 test ISP', 'JOOST-220 test ISP');
    INSERT INTO results(id,node_id,ts,status,engine,threads,bytes_down,bytes_up,duration_seconds,isp_id,down_mbps,up_mbps,ping_ms,server_id,server,ip)
      SELECT fixture.id,n.id,now()-fixture.age,'ok','ookla',4,fixture.bytes,0,1,'${ISP_ID}',100,50,10,9,'{"id":9,"name":"JOOST-220 fixture"}'::jsonb,'203.0.113.11'
      FROM nodes n CROSS JOIN (VALUES
        ('22000000-0000-4000-8000-000000000221'::uuid,interval '1 hour',${GIB}::bigint),
        ('22000000-0000-4000-8000-000000000222'::uuid,interval '7 days 1 hour',${2 * GIB}::bigint)
      ) AS fixture(id,age,bytes) WHERE n.name='VM1';`);
    seeded = true;
    step = 'reload the ISP list after fixture setup';
    await page.reload();
    await page.waitForFunction(() => ST.remote.status === 'ready');
    for (const [hash, heading] of [['#/', 'Dashboard'], ['#/stats', 'Statistics']]) {
      step = heading + ' open and select the six-hour fixture';
      await T.open(hash, heading);
      if (await range.inputValue() !== '6h') {
        await T.choose(range, '6h');
        await page.waitForFunction(() => ST.settings().range === '6h' && ST.remote.status === 'ready');
      }
      const [initial] = await Promise.all([
        page.waitForResponse(response => fixtureUsage(response, 6 * HOUR)),
        T.choose(isp, ISP_ID),
      ]);
      await verifyTotal((await initial.json()).data, GIB, [GIB]);
      step = heading + ' verify the 30-day total and daily buckets';
      await verifyTotal(await selectWindow('30d', 720 * HOUR), 3 * GIB, [GIB, 2 * GIB]);
      await verifyTotal(await selectWindow('6h', 6 * HOUR), GIB, [GIB]);

      step = heading + ' hold the 30-day reply and verify the six-hour total';
      let release;
      const gate = new Promise(resolve => { release = resolve; });
      let held = false;
      // Queue a microtask after API settlement to observe the app's registered usage callback.
      await page.evaluate(() => {
        const original = ST.api.request;
        window.joost220RestoreRequest = () => { ST.api.request = original; };
        window.joost220LateSettled = 0;
        ST.api.request = function (path, options) {
          const promise = original(path, options);
          const u = new URL(path, location.origin);
          if (u.pathname === '/api/usage'
              && u.searchParams.get('isp') === '22000000-0000-4000-8000-000000000220'
              && Date.parse(u.searchParams.get('to')) - Date.parse(u.searchParams.get('from')) === 30 * 86400000) {
            promise.then(() => queueMicrotask(() => window.joost220LateSettled++), () => {});
          }
          return promise;
        };
      });
      const delay = async route => {
        const u = new URL(route.request().url());
        if (u.searchParams.get('isp') !== ISP_ID
            || Date.parse(u.searchParams.get('to')) - Date.parse(u.searchParams.get('from')) !== 720 * HOUR) {
          await route.continue();
          return;
        }
        held = true;
        await gate;
        await route.continue();
      };
      await page.route(ROUTE, delay);
      try {
        await T.choose(range, '30d');
        // Playwright waits are bounded and provide a diagnostic for a missing delayed request.
        await T.eventually(() => held, 'the 30-day fixture request is held');
        const selected = await selectWindow('6h', 6 * HOUR);
        await verifyTotal(selected, GIB, [GIB]);
        step = heading + ' AC3 receive and discard the late 30-day reply';
        const late = page.waitForResponse(response => fixtureUsage(response, 720 * HOUR));
        release();
        assert.equal((await (await late).json()).data.totals.totalBytes, 3 * GIB);
        await page.waitForFunction(() => window.joost220LateSettled > 0);
        const displayed = await page.evaluate(value => ST.fmt.bytes(value), GIB);
        assert.equal(await range.inputValue(), '6h', heading + ' keeps the most recent range selection');
        assert.equal(await T.bandwidthRangeNumber(), displayed, heading + ' ignores the late 30-day usage');
        await verifyTotal(selected, GIB, [GIB]);
      } finally {
        release();
        await page.unroute(ROUTE, delay);
        await page.evaluate(() => {
          window.joost220RestoreRequest();
          delete window.joost220RestoreRequest;
          delete window.joost220LateSettled;
        });
      }
      step = heading + ' restore the default bandwidth filter';
      await T.choose(isp, '');
      await T.eventually(async () => await isp.inputValue() === '' && await bandwidth.locator('.stat-value').count() === 4,
        'the default bandwidth view is restored');
    }
  } catch (error) {
    console.error(`SC-STAT-01 JOOST-220 seeded bandwidth failed during: ${step}`);
    throw error;
  } finally {
    if (seeded) T.db(`DELETE FROM results WHERE isp_id='${ISP_ID}'; DELETE FROM isps WHERE id='${ISP_ID}';`);
    await T.open('#/stats', 'Statistics');
    if (await range.inputValue() !== originalRange) await T.choose(range, originalRange);
    await page.waitForFunction(value => ST.settings().range === value && ST.remote.status === 'ready', originalRange);
    await page.reload();
    await page.waitForFunction(value => ST.settings().range === value && ST.remote.status === 'ready', originalRange);
    await bandwidth.locator('.stat-value').first().waitFor();
  }
}
