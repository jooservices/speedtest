// ISP page, filters and plans (JOOST-74).
import { vi } from '../../lib/vi.mjs';

// The fixture month (two months back, no other samples) bounds the seeded fixture history.
const monthStart = month => `'${month}-01T00:00Z'::timestamptz`;
const monthEnd = month => `('${month}-01T00:00Z'::timestamptz + interval '1 month')`;
const IPV4 = /\b\d{1,3}(?:\.\d{1,3}){3}\b/;

// Fixture history is one closed version per fixture node or plan covering exactly the fixture month, copied from the current
// row. Existing history is never moved or rewritten; if any of it already starts before the month ends, the seed aborts
// instead of overlapping it.
function monthHistoryGuard(table, column, ids, month) {
  return `DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ${table} WHERE ${column} IN (${ids}) AND valid_from < ${monthEnd(month)}) THEN
      RAISE EXCEPTION '${table}: fixture month overlaps existing history';
    END IF;
  END $$;`;
}

function seedMonthPlanVersion(planId, month) {
  return `${monthHistoryGuard('isp_plan_versions', 'plan_id', `'${planId}'`, month)}
  INSERT INTO isp_plan_versions(plan_id,isp_id,name,advertised_down_mbps,advertised_up_mbps,valid_from,valid_to,change_kind,closed_by)
  SELECT id,isp_id,name,advertised_down_mbps,advertised_up_mbps,${monthStart(month)},${monthEnd(month)},'insert','update'
  FROM isp_plans WHERE id='${planId}';`;
}

function seedMonthAssignments(ids, month) {
  return `${monthHistoryGuard('node_plan_assignments', 'node_id', ids, month)}
  INSERT INTO node_plan_assignments(node_id,isp_plan_id,expected_down_mbps,expected_up_mbps,expected_down_isp_default,expected_up_isp_default,valid_from,valid_to,change_kind,closed_by)
  SELECT id,isp_plan_id,expected_down_mbps,expected_up_mbps,expected_down_isp_default,expected_up_isp_default,${monthStart(month)},${monthEnd(month)},'insert','update'
  FROM nodes WHERE id IN (${ids});`;
}

const near = (actual, expected) => typeof actual === 'number' && Math.abs(actual - expected) < 0.01;
const escapeRegExp = text => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

// Download and upload delivery are both compared with the billed plan (unknown without one) and with the node target.
function assertTargetVsPlan(assert, p) {
  for (const dir of ['Down', 'Up']) {
    const avg = p[`avg${dir}Mbps`], plan = p[`plan${dir}Mbps`], target = p[`expected${dir}Mbps`];
    const label = dir === 'Down' ? 'download' : 'upload';
    assert.ok(plan === null ? p[`plan${dir}Percent`] === null : near(p[`plan${dir}Percent`], avg / plan * 100), `${label} delivery is compared with the billed plan`);
    assert.ok(near(p[`expected${dir}Percent`], avg / target * 100), `${label} delivery is compared with the node target`);
  }
}

// Every fixture sample of the planned node falls inside the fixture plan version that was in effect at sample time.
function assertHistoricalCoverage(T, data) {
  const { assert } = T;
  assert.ok(data.planHistory, 'the monthly report carries plan history');
  const row = data.rows.find(r => r.node === 'VM1');
  assert.ok(row && Array.isArray(row.planPeriods) && row.planPeriods.length > 0, 'the planned node has plan periods');
  assert.equal(row.unmatchedPlanTests, 0, 'every fixture sample matches the plan version in effect at sample time');
  for (const p of row.planPeriods) {
    assert.equal(p.quality, 'matched', 'the fixture period is matched to a plan version');
    assert.ok(p.planVersion !== null && p.assignmentVersion !== null, 'the period names its plan and assignment versions');
    assert.ok(p.plan.startsWith('PLAN-START') && p.planDownMbps === 500 && p.planUpMbps === 100, 'the version at sample time is the fixture plan');
    assert.ok(Date.parse(p.effectiveFrom) <= Date.parse(p.firstSampleAt), 'the plan version starts before the first sample');
    assert.ok(p.effectiveTo === null || Date.parse(p.effectiveTo) > Date.parse(p.lastSampleAt), 'the plan version is in effect at the last sample');
    assert.ok(p.downSamples > 0 && p.upSamples > 0, 'the period has download and upload samples');
    assertUtcPeriod(assert, p);
    assertTargetVsPlan(assert, p);
  }
}

// JOOST-252: period timestamps are serialized in UTC; nullable effective bounds are null or UTC.
function assertUtcPeriod(assert, p) {
  const utc = value => typeof value === 'string' && value.endsWith('Z') && !Number.isNaN(Date.parse(value));
  assert.ok(utc(p.firstSampleAt) && utc(p.lastSampleAt), 'the period sample times are UTC');
  assert.ok(p.effectiveFrom === null || utc(p.effectiveFrom), 'the period effectiveFrom is null or UTC');
  assert.ok(p.effectiveTo === null || utc(p.effectiveTo), 'the period effectiveTo is null or UTC');
}

// The gap node has no plan but an assignment covering its samples: a real no-plan period, not unknown coverage.
function assertNoPlanPeriods(T, row) {
  const { assert } = T;
  assert.ok(row && row.ispId === VIETTEL_ISP && Array.isArray(row.planPeriods) && row.planPeriods.length > 0, 'the node without a plan has attributed history periods');
  for (const p of row.planPeriods) {
    assert.ok(p.quality === 'no_plan' && p.plan === null && p.planVersion === null, 'the period is real no-plan coverage');
    assert.ok(p.downSamples > 0 && p.upSamples > 0, 'the no-plan period has download and upload samples');
    assert.ok(p.assignmentVersion !== null && p.expectedDownMbps === 500 && p.expectedUpMbps === 100 && p.expectedDownPlanDefault === false, 'the period uses the node target in effect at sample time');
    assertUtcPeriod(assert, p);
    assertTargetVsPlan(assert, p);
  }
}

// Samples without an ISP are unknown_isp coverage, never no_plan; missing rates stay unknown instead of 0%.
function assertUnknownIspPeriods(T, row) {
  const { assert } = T;
  assert.ok(row && row.ispId === null && Array.isArray(row.planPeriods) && row.planPeriods.length > 0, 'the unknown ISP row has history periods');
  for (const p of row.planPeriods) {
    assert.equal(p.quality, 'unknown_isp', 'samples without an ISP are unknown_isp, not no_plan');
    assert.ok(p.plan === null && p.planDownPercent === null && p.planUpPercent === null, 'unknown ISP periods have no plan percentages');
    for (const dir of ['Down', 'Up']) {
      if (p[`avg${dir}Mbps`] === null) assert.equal(p[`expected${dir}Percent`], null, 'a missing rate is unknown, not 0%');
    }
  }
}

async function assertSharedEvidence(T, month, node) {
  const { page, assert } = T;
  const href = await page.getAttribute('[data-report-download="evidence.csv"]', 'href');
  assert.ok(href.includes(`month=${month}`) && href.includes('format=evidence.csv'), 'the evidence download link points at the shareable report');
  const shared = await T.download(() => page.click('[data-report-download="evidence.csv"]'));
  for (const marker of ['PLAN-START', 'PLAN-END', E2E_PLAN, 'NODE-START', 'NODE-END', 'VM1', 'Gap fixture', '10000000-0000-4000-8000-000000000001', '10000000-0000-4000-8000-000000000079', node]) assert.ok(!shared.includes(marker), `the shareable evidence CSV omits ${marker}`);
  assert.doesNotMatch(shared, IPV4, 'the shareable evidence CSV omits IP addresses');
}

// The owner's setup link for the node without a plan, the plan-versus-target evidence and the shareable evidence download, on
// the desktop and the mobile layout. The viewport is restored so later scenarios keep their layout.
async function checkPlanSetupLink(T, month, node, language) {
  const { page, assert } = T;
  const word = text => language === 'vi' ? vi(text) : text;
  const prefix = text => escapeRegExp(word(text).split('{')[0]);
  const history = summary => page.locator('[data-report-preview] details').filter({ has: page.locator('summary', { hasText: summary }) });
  const original = page.viewportSize();
  try {
    for (const size of [original || { width: 1280, height: 800 }, { width: 390, height: 844 }]) {
      await page.setViewportSize(size);
      await T.open('#/isps', word('ISPs'));
      await T.choose(page.locator('select.report-month'), month);
      await T.settled();
      const planned = history('· VM1 ·');
      await planned.locator('summary').click();
      const plannedText = await planned.innerText();
      assert.ok(plannedText.includes('PLAN-START'), `the ${size.width}px plan history names the plan in effect at sample time`);
      assert.match(plannedText, new RegExp(prefix('Delivered vs billed plan: {down} down / {up} up. Delivered vs expected: {expDown} down / {expUp} up.') + '\\s*70'), `the ${size.width}px plan history shows delivery against the billed plan`);
      assert.match(plannedText, new RegExp(prefix('Expected: {down} down ({downSource}) / {up} up ({upSource})')), `the ${size.width}px plan history shows the node target`);
      const missing = history('· Gap fixture ·').filter({ has: page.locator('summary', { hasText: 'Viettel Việt Nam' }) });
      await missing.locator('summary').click();
      assert.ok((await missing.innerText()).includes(word('No ISP plan')), `the ${size.width}px plan history shows the no-plan period`);
      const link = missing.locator(`a[href="#/nodes/${node}"]`);
      assert.equal((await link.innerText()).trim(), word('Assign an ISP plan in {node} settings').replace('{node}', 'Gap fixture'), `the ${size.width}px owner setup link names the node`);
      const box = await link.boundingBox();
      assert.ok(box && box.x >= 0 && box.x + box.width <= size.width + 1, `the owner setup link fits the ${size.width}px layout`);
      await assertSharedEvidence(T, month, node);
      await link.click();
      await T.eventually(() => new URL(page.url()).hash === `#/nodes/${node}`, 'the owner setup link opens the node page');
    }
  } finally {
    if (original) await page.setViewportSize(original);
  }
}

const VIETTEL_ISP = '22000000-0000-4000-8000-000000000001';
const VNPT_ISP = '22000000-0000-4000-8000-000000000002';
const E2E_PLAN = '23000000-0000-4000-8000-000000000001';

export function ispsSuite(T) {
  const { page, assert } = T;
  return {
    async lateListResponseCannotReplaceRefreshedPage() {
      await T.open('#/nodes', 'Nodes');
      const fresh = (await T.api('/api/isps?range=30d')).body;
      assert.ok(fresh.data.length > 0, 'seeded ISP data is available for the refreshed page');
      const first = fresh.data[0];
      const currentRow = page.getByRole('button', { name: `Show trend for ${first.name} (AS${first.asn})` });
      for (const status of [200, 503]) {
        let release, firstRouted;
        const held = new Promise(resolve => { release = resolve; });
        const routed = new Promise(resolve => { firstRouted = resolve; });
        let requests = 0;
        const intercept = async route => {
          if (++requests > 1) {
            await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(fresh) });
            return;
          }
          firstRouted();
          await held;
          const body = status === 200 ? { ...fresh, data: [] } : { type: 'about:blank', title: 'Temporary failure', status, detail: 'Retry later.' };
          try {
            await route.fulfill({ status, contentType: status === 200 ? 'application/json' : 'application/problem+json', body: JSON.stringify(body) });
          } catch (error) {
            if (!route.request().failure()) throw error;
          }
        };
        await page.route('**/api/isps?*', intercept);
        try {
          await page.goto(T.url('#/isps'));
          await routed;
          await page.evaluate(() => window.ST.refresh());
          await currentRow.waitFor();
          release();
          await T.settled();
          assert.equal(await currentRow.count(), 1, `late ISP ${status} response cannot replace refreshed data`);
          assert.equal(await page.getByText('Could not load ISPs').count(), 0, `late ISP ${status} response cannot show stale error`);
          if (status === 503) T.expectRefusal(status);
        } finally {
          release();
          await page.unroute('**/api/isps?*', intercept);
        }
        await T.open('#/nodes', 'Nodes');
      }
    },
    async lateListResponseCannotReplaceNewPage() {
      for (const status of [200, 503]) {
        await T.open('#/nodes', 'Nodes');
        let release;
        const held = new Promise(resolve => { release = resolve; });
        const intercept = async route => {
          await held;
          const body = status === 200 ? { success: true, code: 200, message: 'ISPs loaded', data: [], meta: {}, errors: null } : { type: 'about:blank', title: 'Temporary failure', status, detail: 'Retry later.' };
          try {
            await route.fulfill({ status, contentType: status === 200 ? 'application/json' : 'application/problem+json', body: JSON.stringify(body) });
          } catch (error) {
            if (!route.request().failure()) throw error;
          }
        };
        await page.route('**/api/isps?*', intercept);
        try {
          const requestSeen = page.waitForRequest('**/api/isps?*', { timeout: 10000 });
          await page.goto(T.url('#/isps'));
          await requestSeen;
          await page.locator('#sidebar a[href="#/nodes"]').click();
          await T.heading('Nodes').waitFor();
          release();
          await T.settled();
          assert.equal(await T.heading('Nodes').count(), 1, `late ISP ${status} response cannot replace Nodes`);
          assert.equal(await T.heading('ISPs').count(), 0, `late ISP ${status} response cannot restore ISPs`);
          if (status === 503) T.expectRefusal(status);
        } finally {
          release();
          await page.unroute('**/api/isps?*', intercept);
        }
      }
    },
    async listAndCompare() {
      await T.open('#/isps', 'ISPs');
      await T.see('Providers inferred from ASN');
      const list = await T.api('/api/isps?range=30d');
      T.assert(list.status === 200, 'ISP list returns 200');
      T.assert(Array.isArray(list.body.data) && list.body.data.length >= 2, 'deterministic fixtures provide multiple ISP rows');
      const first = list.body.data[0];
      T.assert(first.asn && first.name, 'ISP row has ASN and name');
      await T.choose(page.locator('#topbar select').first(), '6h');
      await T.settled();
      const uiTrend = page.waitForResponse(response => response.url().includes(`/api/isps/${first.id}/trend`));
      await page.getByRole('button', { name: `Show trend for ${first.name} (AS${first.asn})` }).click();
      T.assert((await uiTrend).status() === 200, 'selecting an ISP loads its trend through the UI');
      await T.settled();
      const trend = await T.api(`/api/isps/${first.id}/trend?range=6h`);
      T.assert(trend.status === 200 && trend.body.data.length > 1, 'six-hour trend has hourly buckets');
      const started = Date.now();
      T.assert(trend.body.data.every(point => Date.parse(point.ts) >= started - 6 * 60 * 60 * 1000 - 10000 && Date.parse(point.ts) <= Date.now()), 'six-hour trend timestamps stay inside the rolling window');
      const chart = page.locator(`#view svg[aria-label="${first.name} download trend"]`);
      await chart.waitFor();
      const positions = await chart.evaluate(svg => ({
        width: Number(svg.getAttribute('viewBox').split(' ')[2]),
        x: [...svg.querySelectorAll('circle')].map(circle => Number(circle.getAttribute('cx')))
      }));
      assert.ok(positions.x.length > 1 && positions.x.every(x => x >= 52 && x <= positions.width - 14), 'every trend marker is plotted inside the chart window');
      await page.getByRole('checkbox', { name: `Compare ${first.name}` }).check();
      const second = list.body.data.find(row => row.id !== first.id);
      await page.getByRole('checkbox', { name: `Compare ${second.name}` }).check();
      const comparison = page.locator('#view .grid-2').getByRole('table');
      await comparison.getByRole('cell', { name: `${first.name} (AS${first.asn})`, exact: true }).waitFor();
      await comparison.getByRole('cell', { name: `${second.name} (AS${second.asn})`, exact: true }).waitFor();
      const ids = [first.id, second.id].join(',');
      const cmp = await T.api(`/api/isps/compare?range=30d&isps=${ids}`);
      T.assert(cmp.status === 200 && cmp.body.data.length === 2, 'ISP comparison returns both requested providers');
      const filtered = await T.api(`/api/results?isps=${first.id}&range=30d`);
      T.assert(filtered.status === 200 && filtered.body.data.length > 0 && filtered.body.data.every(row => row.ispId === first.id), 'results ISP predicate returns matching rows');
    },

    async filtersStayPageScopedAndClear() {
      const { data: isps } = (await T.api('/api/isps?range=7d')).body;
      const viettel = isps.find(row => row.id === VIETTEL_ISP);
      const vnpt = isps.find(row => row.id === VNPT_ISP);
      assert.ok(viettel && vnpt, 'fixtures contain Viettel and VNPT');
      await T.open('#/history', 'Results');
      await T.settled();
      const resultISP = page.getByLabel('ISP', { exact: true });
      await resultISP.selectOption(viettel.id);
      const rows = page.locator('#view tbody tr');
      await rows.first().waitFor();
      const resultRows = await rows.allInnerTexts();
      assert.ok(resultRows.length > 0 && resultRows.every(text => !/VM3|VM4/.test(text)), 'Results shows only matching ISP nodes');
      await assertFullExportKeepsAllISPs(T, assert);
      await T.open('#/', 'Dashboard');
      await T.settled();
      assert.equal(await page.locator('#view .node-card').count(), 6, 'dashboard still shows all five nodes and the add-node card');
      assert.ok(await page.evaluate(() => new Set(ST.state.results.map(row => row.ispId).filter(Boolean)).size) >= 3, 'shared results remain unfiltered for dashboard charts');
      await T.open('#/network', 'IP & location');
      await T.settled();
      assert.ok(await page.locator('#view .map-pin-wrap').count() >= 3, 'the map keeps locations across the seeded ISPs');
      await T.open('#/settings', 'Settings');
      await T.tab('Data');
      await assertFullExportKeepsAllISPs(T, assert);

      await T.open('#/history', 'Results');
      await resultISP.selectOption(viettel.id);
      await page.locator('.legend button', { hasText: 'VM1' }).click();
      await page.locator('.legend button', { hasText: 'VM2' }).click();
      await T.see('0 results');
      await T.press('Clear filters');
      assert.equal(await page.getByLabel('ISP', { exact: true }).inputValue(), '', 'Clear filters resets the remote ISP selection');
      await rows.first().waitFor();
      assert.ok(await rows.count() > 0, 'Clear filters restores results from every ISP');

      await T.open('#/stats', 'Statistics');
      const filteredSummary = page.waitForResponse(response => {
        const url = new URL(response.url());
        return url.pathname === '/api/stats/summary' && url.searchParams.get('isps') === vnpt.id;
      });
      await page.getByLabel('ISP', { exact: true }).selectOption(vnpt.id);
      const summary = (await (await filteredSummary).json()).data;
      const vm1 = summary.find(row => row.nodeId === '10000000-0000-4000-8000-000000000001');
      const vm3 = summary.find(row => row.nodeId === '10000000-0000-4000-8000-000000000003');
      assert.equal(vm1.current.count, 0, 'Statistics excludes the nonmatching ISP');
      assert.ok(vm3.current.count > 0, 'Statistics includes matching ISP results');

      await T.open('#/alerts', 'Alerts');
      const alertISP = page.getByLabel('ISP', { exact: true });
      await alertISP.selectOption(viettel.id);
      await T.see('All clear');
      await alertISP.selectOption(vnpt.id);
      await T.see('VM3 download is slow');
      assert.equal(await page.getByText('VM4 tests are failing').count(), 1, 'Alerts shows both events for the selected ISP');
      await alertISP.selectOption(viettel.id);
      await T.see('All clear');
      assert.equal(await page.evaluate(() => ST.events().filter(event => !event.acked).length), 2, 'the app-wide alert snapshot remains complete');
      await T.open('#/', 'Dashboard');
      await T.see('VM3 download is slow');
      await T.see('VM4 tests are failing');
      await assertFullExportKeepsAllISPs(T, assert);
    },

    async planDefaultsPreserveOverrides() {
      await T.open('#/nodes', 'Nodes');
      await T.row('VM1').click();
      await page.getByRole('heading', { name: /VM1/ }).waitFor();
      await T.tab('Settings');
      await page.getByLabel('ISP plan', { exact: true }).selectOption(E2E_PLAN);
      await T.press('Save changes');
      await T.toast('Settings saved').waitFor();
      assert.equal(T.db(`select expected_down_mbps::int||'/'||expected_up_mbps::int||':'||expected_down_isp_default||':'||expected_up_isp_default from nodes where id='10000000-0000-4000-8000-000000000001'`), '500/100:true:true', 'plan assignment saves both values as defaults through the node API');

      await updatePlan(page, E2E_PLAN, 600, 120);
      await page.reload();
      await page.getByRole('heading', { name: /VM1/ }).waitFor();
      await T.tab('Settings');
      assert.equal(await page.getByLabel('Expected download').inputValue(), '600');
      assert.equal(await page.getByLabel('Expected upload').inputValue(), '120');
      await page.getByLabel('Expected download').fill('600');
      await page.getByLabel('Expected upload').fill('80');
      await T.press('Save changes');
      await T.toast('Settings saved').waitFor();
      assert.equal(T.db(`select expected_down_mbps::int||'/'||expected_up_mbps::int||':'||expected_down_isp_default||':'||expected_up_isp_default from nodes where id='10000000-0000-4000-8000-000000000001'`), '600/80:false:false', 'equal and different explicit speeds both become overrides');

      await updatePlan(page, E2E_PLAN, 700, 140);
      const preserved = T.db(`select expected_down_mbps::int||'/'||expected_up_mbps::int from nodes where id='10000000-0000-4000-8000-000000000001'`);
      assert.equal(preserved, '600/80', 'plan edit preserves explicit values equal to or different from the previous advertised speeds');

      await updatePlan(page, E2E_PLAN, 500, 100);
      await page.reload();
      await page.getByRole('heading', { name: /VM1/ }).waitFor();
      await T.tab('Settings');
      await page.getByLabel('ISP plan', { exact: true }).selectOption('');
      await page.getByLabel('Expected download').fill('500');
      await page.getByLabel('Expected upload').fill('100');
      await T.press('Save changes');
      await T.toast('Settings saved').waitFor();
      assert.equal(T.db(`select expected_down_mbps::int||'/'||expected_up_mbps::int||':'||COALESCE(isp_plan_id::text,'none') from nodes where id='10000000-0000-4000-8000-000000000001'`), '500/100:none', 'plan scenario restores the seeded node state');
    },
    async monthlyReport() {
      // The base seed holds the last seven days of results, so in the first week of a month it reaches into the previous
      // month. The fixture month is two months back, which no seeded result touches, and the picker is set to it.
      const month = new Date(Date.UTC(new Date().getUTCFullYear(), new Date().getUTCMonth() - 2, 1)).toISOString().slice(0, 7);
      await seedMonthlyReport(T, month);
      await T.open('#/isps', 'ISPs');
      const report = page.getByRole('heading', { name: 'Monthly report', exact: true });
      await page.getByRole('button', { name: 'Monthly report', exact: true }).press('Enter');
      await report.waitFor();
      assert.equal(await report.evaluate(heading => heading === document.activeElement), true, 'monthly report navigation focuses its heading');
      await T.settled();
      await T.choose(T.page.locator('select.report-month'), month);
      await T.settled();
      const json = await T.api(`/api/reports/monthly?month=${month}`);
      T.assert(json.status === 200 && json.body.data.rows.length === 2, 'the known monthly fixture returns one row for each node');
      T.assert(json.body.data.month === month && json.body.data.partial === false, 'report covers the requested whole month');
      assertHistoricalCoverage(T, json.body.data);
      const csv = await T.api(`/api/reports/monthly?month=${month}&format=csv`);
      T.assert(csv.status === 200 && csv.text.startsWith('month,isp,asn,node,plan') && csv.text.includes('Viettel Việt Nam'), 'report CSV contains its header and known Vietnamese row');
      const pdf = await T.api(`/api/reports/monthly?month=${month}&format=pdf`);
      T.assert(pdf.status === 200 && pdf.text.startsWith('%PDF-') && pdf.text.includes('/ToUnicode'), 'report PDF embeds a Unicode text map');
      await assertMonthlyPreview(page, assert);
      for (const bad of ['month=2999-01', 'month=2026-13', `month=${month}&format=xml`, `month=${month}&engine=nope`]) {
        const res = await T.api(`/api/reports/monthly?${bad}`);
        T.assert(res.status === 422, `report rejects ${bad}`);
        T.expectRefusal(422);
      }
      const csvLink = await T.page.getAttribute('[data-report-download="csv"]', 'href');
      const pdfLink = await T.page.getAttribute('[data-report-download="pdf"]', 'href');
      T.assert(csvLink.includes('format=csv') && pdfLink.includes('format=pdf'), 'download links point at the report API');
      const file = await T.download(() => T.page.click('[data-report-download="csv"]'));
      T.assert(file.includes('Viettel Việt Nam') && file.includes('350.00'), 'the UI CSV download keeps the populated metrics');
      const pdfFile = await T.downloadBytes(() => T.page.click('[data-report-download="pdf"]'));
      assertDownloadedPDF(assert, pdfFile);
      const oldest = await T.page.locator('select.report-month option').last().getAttribute('value');
      await T.choose(T.page.locator('select.report-month'), oldest);
      await T.see('No data for this month');
      await assertMonthRace(page, T, month, assert);
      await assertMeasurementEvidence(T, month);
    },
  };
}

async function seedMonthlyReport(T, month) {
  const ispName = 'Viettel Việt Nam - Internet băng thông rộng doanh nghiệp';
  const planName = 'PLAN-START Fiber plan for enterprise broadband connections PLAN-END';
  const nodeName = 'NODE-START Long report node name for a Vietnamese household NODE-END';
  const day = date => `${month}-${date}T`;
  T.db(`UPDATE isps SET name='${ispName}' WHERE id='${VIETTEL_ISP}'`);
  T.db(`UPDATE isp_plans SET name='${planName}',advertised_down_mbps=500,advertised_up_mbps=100 WHERE id='${E2E_PLAN}'`);
  T.db(`UPDATE nodes SET isp_plan_id='${E2E_PLAN}',expected_down_mbps=500,expected_up_mbps=100 WHERE id='10000000-0000-4000-8000-000000000001'`);
  T.db(`INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,isp_plan_id) VALUES ('10000000-0000-4000-8000-000000000079','${nodeName}',500,100,'${E2E_PLAN}')`);
  // These edits open versions at the current time, after the samples. The fixture month gets closed versions copied from the
  // edited plan and nodes, so the version in effect at sample time is the fixture plan and assignment.
  T.db(`BEGIN;
  ${seedMonthPlanVersion(E2E_PLAN, month)}
  ${seedMonthAssignments(`'10000000-0000-4000-8000-000000000001','10000000-0000-4000-8000-000000000079'`, month)}
  COMMIT;`);
  T.db(`INSERT INTO node_ip_history(id,node_id,ts,from_ip,to_ip,from_isp_id,to_isp_id) VALUES
    (gen_random_uuid(),'10000000-0000-4000-8000-000000000001','${day('01')}00:00:00Z',NULL,'203.0.113.12',NULL,'${VIETTEL_ISP}'),
    (gen_random_uuid(),'10000000-0000-4000-8000-000000000001','${day('06')}00:00:00Z','203.0.113.12','203.0.113.11','${VIETTEL_ISP}','${VIETTEL_ISP}'),
    (gen_random_uuid(),'10000000-0000-4000-8000-000000000079','${day('01')}00:00:00Z',NULL,'203.0.113.12',NULL,'${VIETTEL_ISP}')`);
  T.db(`INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,server,ip,threads,engine,isp_id,error) VALUES
    (gen_random_uuid(),'10000000-0000-4000-8000-000000000001','${day('05')}03:10:00Z','ok',300,60,10,9,'{"id":9,"name":"report fixture","city":"Hanoi"}'::jsonb,'203.0.113.12',4,'ookla','${VIETTEL_ISP}',NULL),
    (gen_random_uuid(),'10000000-0000-4000-8000-000000000001','${day('07')}09:00:00Z','failed',NULL,NULL,NULL,NULL,NULL,NULL,4,'ookla',NULL,'timeout'),
    (gen_random_uuid(),'10000000-0000-4000-8000-000000000001','${day('07')}10:00:00Z','ok',400,80,10,9,'{"id":9,"name":"report fixture","city":"Hanoi"}'::jsonb,'203.0.113.11',4,'ookla','${VIETTEL_ISP}',NULL),
    (gen_random_uuid(),'10000000-0000-4000-8000-000000000079','${day('12')}04:00:00Z','ok',480,90,10,9,'{"id":9,"name":"report fixture","city":"Hanoi"}'::jsonb,'203.0.113.12',4,'ookla','${VIETTEL_ISP}',NULL)`);
}

async function assertMonthlyPreview(page, assert) {
  const row = page.locator('[data-report-preview] tbody tr').filter({ hasText: 'VM1' }).first();
  await row.waitFor();
  const cells = await row.locator('td').allTextContents();
  assert.equal(cells.length, 12, 'the preview shows all monthly metric columns');
  assert.ok(cells[0].includes('Viettel Việt Nam') && cells[1] === 'VM1' && cells[2].includes('PLAN-START'), 'the preview identifies the ISP, node and advertised plan');
  assert.ok(cells[3].includes('350') && cells[4].includes('395') && cells[5].includes('70'), 'the preview shows average, p95 and delivered speed');
  assert.ok(cells[6].includes('3') && cells[6].includes('10') && cells[7] === '1' && cells[8] === '60' && cells[9] === '1', 'the preview shows worst hours, failure, measurement gap and IP change');
}

async function assertMeasurementEvidence(T, month) {
  const node = '10000000-0000-4000-8000-000000000251';
  const path = '/api/reports/monthly?month=' + month;
  const current = new Date().toISOString().slice(0, 7);
  const partial = (await T.api('/api/reports/monthly?month=' + current)).body.data;
  T.assert(partial.partial && partial.evidence.through === partial.generatedAt, 'the current month ends at generation time');
  T.db(`INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ('${node}','Gap fixture',500,100)`);
  try {
    // The new node's only assignment opens now, after the samples; the fixture month gets a closed copy of it.
    T.db(`BEGIN;
    ${seedMonthAssignments(`'${node}'`, month)}
    COMMIT;`);
    T.db(`INSERT INTO results(id,node_id,ts,status,threads,engine,error)
      VALUES (gen_random_uuid(),'${node}','${month}-01T00:00Z','failed',4,'ookla','timeout')`);
    const reportRow = async () => (await T.api(path)).body.data.rows.find(row => row.nodeId === node && row.ispId === null);
    const capped = await reportRow();
    T.assert(capped.ispId === null && capped.measurementGapMinutes === 1440, 'the unknown ISP row stops at the 24-hour cap');
    assertUnknownIspPeriods(T, capped);
    T.db(`INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,server,ip,threads,engine)
      VALUES (gen_random_uuid(),'${node}','${month}-01T01:00Z','ok',100,50,10,9,'{"id":9,"name":"report fixture","city":"Hanoi"}'::jsonb,'203.0.113.12',4,'ookla')`);
    const late = await reportRow();
    T.assert(late.measurementGapMinutes === 60 && late.downtimeMinutes === 60 && late.failures === 1, 'a late result reduces both fields to 60 minutes');
    assertUnknownIspPeriods(T, late);
    T.assert.deepEqual(await reportRow(), late, 'repeated reports before the different ISP result preserve the same measurement evidence');
    // A usable download and upload sample attributed to the ISP is real no-plan coverage in its own row.
    T.db(`INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,server,ip,threads,engine,isp_id)
      VALUES (gen_random_uuid(),'${node}','${month}-01T01:01Z','ok',120,60,10,9,'{"id":9,"name":"report fixture","city":"Hanoi"}'::jsonb,'203.0.113.12',4,'ookla','${VIETTEL_ISP}')`);
    assertNoPlanPeriods(T, (await T.api(path)).body.data.rows.find(row => row.nodeId === node && row.ispId === VIETTEL_ISP));
    // The different ISP result closes the unknown ISP run at its exact timestamp and changes nothing else
    const closedAt = `${month}-01T01:01:00Z`;
    const switched = structuredClone(late);
    T.assert(switched.planPeriods[0].effectiveTo !== closedAt, 'the unknown ISP period ran past the different ISP result before it was inserted');
    switched.planPeriods[0].effectiveTo = closedAt;
    T.assert.deepEqual(await reportRow(), switched, 'the different ISP result closes only the unknown ISP period end at its exact timestamp');
    await checkEvidenceDownloads(T, month, 'en');
    await checkPlanSetupLink(T, month, node, 'en');
    T.assert.deepEqual(await reportRow(), switched, 'English downloads preserve the same measurement evidence');
    await T.inVietnamese(async () => {
      await checkEvidenceDownloads(T, month, 'vi');
      await checkPlanSetupLink(T, month, node, 'vi');
      T.assert.deepEqual(await reportRow(), switched, 'Vietnamese downloads preserve the same measurement evidence');
    });
    T.assert.deepEqual(await reportRow(), switched, 'repeated reports preserve the same measurement evidence');
  } finally {
    T.db(`DELETE FROM nodes WHERE id='${node}'`);
  }
}

async function checkEvidenceDownloads(T, month, language) {
  const { page, assert } = T;
  const word = text => language === 'vi' ? vi(text) : text;
  await T.open('#/isps', word('ISPs'));
  await T.choose(page.locator('select.report-month'), month);
  const preview = page.locator('[data-report-preview]');
  const row = preview.locator('tbody tr').filter({ hasText: 'Gap fixture' }).filter({ hasText: word('Unknown ISP') });
  await row.waitFor();
  assert.equal(await row.locator('td').nth(8).innerText(), '60');
  assert.equal(await row.locator('td').first().innerText(), word('Unknown ISP'));
  const text = await preview.innerText();
  assert.ok(text.includes(word('Measurement gap (min)')) && !text.includes('Downtime'));
  assert.ok(text.includes(language === 'vi' ? 'Chưa xác định khả năng kết nối' : 'Availability unknown'));
  assert.ok(text.includes(language === 'vi' ? 'Không cộng giữa các bộ đo' : 'Do not sum across engines'));
  const csv = await T.download(() => page.click('[data-report-download="csv"]'));
  assert.ok(csv.includes('downtime_minutes,ip_changes,measurement_gap_minutes') && csv.includes('Deprecated downtime_minutes'));
  assert.ok(csv.includes('Gap fixture,,,,2,1,100.00,100.00,50.00,50.00,,01,60,0,60,,,unknown,0,'));
  const pdf = await T.downloadBytes(() => page.click('[data-report-download="pdf"]'));
  for (const phrase of ['Availability unknown', 'Chưa xác định khả năng kết nối', 'Do not sum across engines', 'Gap fixture', '60']) {
    assert.ok(pdfHasText(pdf, phrase), 'PDF evidence: ' + phrase);
  }
  assert.ok(!pdfHasText(pdf, 'Downtime'));
}

function assertDownloadedPDF(assert, pdf) {
  assert.ok(pdf.subarray(0, 5).toString('ascii') === '%PDF-' && pdf.includes(Buffer.from('/ToUnicode')) && pdf.includes(Buffer.from('/FontFile2')), 'the UI downloads a PDF with an embedded Unicode font');
  assert.ok(pdfHasText(pdf, 'Việt Nam') && pdfHasText(pdf, 'NODE-START') && pdfHasText(pdf, 'NODE-END') && pdfHasText(pdf, 'PLAN-START') && pdfHasText(pdf, 'PLAN-END'), 'the downloaded PDF text keeps Vietnamese and wrapped name boundaries');
}

async function assertMonthRace(page, T, month, assert) {
  const newer = month;
  const older = new Date(Date.UTC(Number(month.slice(0, 4)), Number(month.slice(5, 7)) - 2, 1)).toISOString().slice(0, 7);
  let notifyOld, releaseOld;
  const oldStarted = new Promise(resolve => { notifyOld = resolve; });
  const oldRelease = new Promise(resolve => { releaseOld = resolve; });
  await page.evaluate(() => {
    window.__reportNativeAbort = window.AbortController;
    window.AbortController = function () { const controller = new window.__reportNativeAbort(); this.signal = controller.signal; this.abort = function () {}; };
  });
  await page.route('**/api/reports/monthly*', async route => {
    const url = new URL(route.request().url());
    if (url.searchParams.get('format') !== 'json') return route.continue();
    const selected = url.searchParams.get('month');
    if (selected === older) {
      notifyOld();
      await oldRelease;
      return route.fulfill({ json: reportEnvelope(older, 'Older month response') }).catch(() => {});
    }
    if (selected === newer) return route.fulfill({ json: reportEnvelope(newer, 'Selected month response') });
    return route.continue();
  });
  await page.locator('select.report-month').selectOption(older);
  await oldStarted;
  const olderResponse = page.waitForResponse(response => new URL(response.url()).searchParams.get('month') === older);
  await page.locator('select.report-month').selectOption(newer);
  await T.see('Selected month response');
  releaseOld();
  await olderResponse;
  await T.settled();
  assert.equal(await page.locator('[data-report-preview] table').getByText('Selected month response').count(), 1, 'an older response cannot replace the selected month preview');
  assert.equal(await page.locator('[data-report-preview] details summary').getByText('Selected month response').count(), 1, 'the selected month row is repeated once in plan history');
  assert.equal(await page.locator('[data-report-preview]').getByText('Older month response').count(), 0, 'the superseded month stays out of the preview');
  await page.unroute('**/api/reports/monthly*');
  await page.evaluate(() => { window.AbortController = window.__reportNativeAbort; delete window.__reportNativeAbort; });
}

function reportEnvelope(month, node) {
  return { success: true, code: 200, message: 'Success', meta: {}, errors: null, data: {
    month, from: `${month}-01T00:00:00Z`, to: `${month}-02T00:00:00Z`, partial: false, engine: '', generatedAt: new Date().toISOString(), timezone: 'UTC', planHistory: 'versioned_at_sample_time',
    evidence: { through: month + '-02T00:00:00Z', source: 'speed_tests', scope: 'node_engine', measurementIsp: 'failure_time', heartbeatScope: 'node_all_engines', heartbeatIsp: 'ip_history_then_event', capMinutes: 1440, rounding: 'nearest_minute_per_isp_node', availability: 'unknown', confirmedOutageIntervals: 0 },
    rows: [{ ispId: VIETTEL_ISP, isp: 'Test ISP', asn: 7552, nodeId: '10000000-0000-4000-8000-000000000079', node, plan: null,
      advertisedDownMbps: null, advertisedUpMbps: null, tests: 1, failures: 0, avgDownMbps: 200, p95DownMbps: 200, avgUpMbps: 50,
      p95UpMbps: 50, deliveredPercent: null, worstHoursUtc: [], downtimeMinutes: 0, measurementGapMinutes: 0, estimatedEmptySlots: null, heartbeatAlerts: null, ipChanges: 0,
      planPeriods: [], planCoverage: 'complete', unmatchedPlanTests: 0 }]
  } };
}

function pdfHasText(pdf, value) {
  const units = [];
  for (const char of value) {
    const cp = char.codePointAt(0);
    if (cp > 0xffff) { const high = cp - 0x10000; units.push(0xd800 + (high >> 10), 0xdc00 + (high & 0x3ff)); }
    else units.push(cp);
  }
  const needle = Buffer.from(units.flatMap(unit => [unit >> 8, unit & 0xff]));
  let offset = 0;
  while (offset < pdf.length) {
    const start = pdf.indexOf(Buffer.from('stream\n'), offset);
    if (start < 0) return false;
    const content = start + 7, end = pdf.indexOf(Buffer.from('endstream'), content);
    if (end < 0) return false;
    if (pdf.subarray(content, end).includes(needle)) return true;
    offset = end + 9;
  }
  return false;
}

async function assertFullExportKeepsAllISPs(T, assert) {
  await T.open('#/settings', 'Settings');
  await T.tab('Data');
  const body = JSON.parse(await T.download(() => T.press('JSON')));
  const ids = new Set(body.map(row => row.ispId).filter(Boolean));
  assert.ok(ids.size >= 3, 'full JSON export still includes results from all seeded ISPs');
}

async function updatePlan(page, planID, down, up) {
  await page.evaluate(async input => {
    await ST.api.request('/api/isps/22000000-0000-4000-8000-000000000001/plans/' + input.id, {
      method: 'PUT', body: { name: 'E2E Fiber', advertisedDown: input.down, advertisedUp: input.up }
    });
  }, { id: planID, down, up });
}
