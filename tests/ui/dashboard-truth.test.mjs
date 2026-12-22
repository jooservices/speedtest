import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import { startServer, envelope, problem } from '../ui-fixtures/server.mjs';

let server;
let browser;

before(async () => {
  server = await startServer();
  browser = process.env.PW_TEST_CONNECT_WS_ENDPOINT ? await chromium.connect(process.env.PW_TEST_CONNECT_WS_ENDPOINT)
    : await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE ?
      { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE } : {}) });
});

after(async () => {
  await browser?.close();
  await server?.close();
});

function node(id, name, expectedDown) {
  return {
    id, name, label: '500 Mbps plan', expectedDown, expectedUp: 100, enabled: true, colorSlot: 1,
    primaryEngine: 'ookla', interval: 30, offset: 0, threads: 4, server: 'auto', agent: 'test', host: id
  };
}

function result(id, nodeId, ts, status, down, up = 40) {
  return {
    id, nodeId, ts, status, down, up: status === 'failed' ? null : up, ping: status === 'failed' ? null : 12,
    jitter: 1, loss: 0, ip: '203.0.113.50', engine: 'ookla', serverId: 1001, bytesDown: 1000, bytesUp: 500, duration: 10,
    error: status === 'failed' ? 'The test server did not answer in time' : null
  };
}

function rules(downloadValue) {
  return [
    { id: 'r1', name: 'Download far below expected', metric: 'down_pct', op: '<', value: downloadValue, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true },
    { id: 'r65', name: 'Stricter download floor', metric: 'down_pct', op: '<', value: 65, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true },
    { id: 'r90', name: 'Disabled download floor', metric: 'down_pct', op: '<', value: 90, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: false },
    { id: 'rlibre', name: 'LibreSpeed download floor', metric: 'down_pct', op: '<', value: 99, forTests: 3, nodes: 'all', engine: 'librespeed', severity: 'warn', channels: ['email'], enabled: true },
    { id: 'rup', name: 'Upload far below expected', metric: 'up_pct', op: '<', value: 30, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true },
    { id: 'rping', name: 'High latency', metric: 'ping', op: '>', value: 10, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true }
  ];
}

function demoState(nodes, extra, downloadValue) {
  return {
    nodes, extra, rules: rules(downloadValue), acked: {}, bandwidthBudgets: [],
    settings: { language: 'en', range: '7d', units: 'Mbps', decimals: 0, theme: 'dark' }
  };
}

async function openDemo(t, state, hash) {
  const page = await browser.newPage();
  t.after(() => page.close());
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  if (state) await page.addInitScript(saved => localStorage.setItem('st.demo.v1', JSON.stringify(saved)), state);
  await page.goto(`${server.origin}/?demo=1${hash}`);
  await page.locator('#view h1').waitFor();
  assert.equal(await page.getByText('Something went wrong', { exact: true }).count(), 0, errors.join('\n'));
  assert.deepEqual(errors, []);
  return page;
}

async function chipOf(page, name) {
  const card = page.locator('article.node-card').filter({ hasText: name }).first();
  await card.waitFor();
  const [status, ...speeds] = await card.locator('.node-top .chip').evaluateAll(chips => chips.map(chip => ({
    text: chip.innerText.replace(/\s+/g, ' ').trim(), classes: chip.className.split(/\s+/)
  })));
  return { ...status, speed: speeds.length ? speeds.map(chip => chip.text).join(' | ') : null, speedClasses: speeds.flatMap(chip => chip.classes) };
}

function speedChip(page, name, text) {
  return page.locator('article.node-card').filter({ hasText: name }).locator('.node-top .chip', { hasText: text });
}

test('AC1 a node at 200 of 500 Mbps shows Below expected speed without a billed plan and one at its expected speed stays Online', async t => {
  const now = Date.now();
  const page = await openDemo(t, demoState([
    node('plan-low', 'Plan low', 500),
    node('plan-sixty', 'Plan sixty', 500),
    node('plan-margin', 'Plan margin', 500),
    node('plan-full', 'Plan full', 500),
    Object.assign(node('plan-linked', 'Unlisted plan', 500), { ispPlanId: 'plan-unlisted', isp: { id: 'isp-unlisted' } }),
    node('plan-upload', 'Upload short', 500)
  ], [
    result('res-low', 'plan-low', now - 60000, 'ok', 200),
    result('res-sixty', 'plan-sixty', now - 60000, 'ok', 300),
    result('res-margin', 'plan-margin', now - 60000, 'ok', 400),
    result('res-full', 'plan-full', now - 60000, 'ok', 500),
    result('res-linked', 'plan-linked', now - 60000, 'ok', 200),
    result('res-upload', 'plan-upload', now - 60000, 'ok', 500, 20)
  ], 60), '#/');

  const low = await chipOf(page, 'Plan low');
  assert.equal(low.speed, 'Download below expected speed', '200 of 500 Mbps is beyond the stored download margin of a target-only node');
  assert.ok(low.speedClasses.includes('warn'), 'the Below expected speed chip uses the warning colour');
  assert.equal(low.speedClasses.includes('good'), false, 'the Below expected speed chip is not the good colour');
  assert.equal(low.text, 'Online', 'connectivity is shown independently of speed');
  assert.match(await page.locator('article.node-card').filter({ hasText: 'Plan low' }).innerText(), /40% of expected/);

  const sixty = await chipOf(page, 'Plan sixty');
  assert.equal(sixty.speed, 'Download below expected speed', '60 percent is under the stricter enabled floor of 65');
  assert.equal(sixty.speedClasses.includes('good'), false);

  const margin = await chipOf(page, 'Plan margin');
  assert.equal(margin.text, 'Online', '400 of 500 Mbps stays inside the stored margin');
  assert.ok(margin.classes.includes('good'), 'a node inside the margin keeps the good colour');
  assert.equal(margin.speed, null, 'no speed claim inside the margin');

  const full = await chipOf(page, 'Plan full');
  assert.equal(full.text, 'Online', 'a node at its expected speed stays Online');
  assert.ok(full.classes.includes('good'));
  assert.equal(full.speed, null);

  const linked = await chipOf(page, 'Unlisted plan');
  assert.equal(linked.speed, 'Download below expected speed', 'a plan id not listed for the active ISP is not a billed plan');
  const linkedText = await page.locator('article.node-card').filter({ hasText: 'Unlisted plan' }).innerText();
  assert.match(linkedText, /40% of expected/);
  assert.doesNotMatch(linkedText, /of your plan/);

  const upload = await chipOf(page, 'Upload short');
  assert.equal(upload.speed, 'Upload below expected speed', 'upload 20 of 100 Mbps is judged against the expected upload and named as upload');
  assert.equal(upload.text, 'Online');
  assert.match((await page.locator('article.node-card').filter({ hasText: 'Upload short' }).innerText()).replace(/\s+/g, ' '), /Download 100% of expected · Upload 20% of expected/);

  await page.evaluate(() => {
    const rule = ST.rules().find(item => item.id === 'r65');
    ST.saveRule(Object.assign({}, rule, { enabled: false }));
  });
  await speedChip(page, 'Plan sixty', 'Below expected speed').waitFor({ state: 'detached' });
  const equal = await chipOf(page, 'Plan sixty');
  assert.equal(equal.speed, null, 'at exactly 60 percent the < 60 floor is not crossed');
  assert.equal(equal.text, 'Online');
  assert.equal((await chipOf(page, 'Plan low')).speed, 'Download below expected speed', '40 percent stays under the remaining floor of 60');

  await page.evaluate(() => {
    const rule = ST.rules().find(item => item.id === 'r1');
    ST.saveRule(Object.assign({}, rule, { op: '<=' }));
  });
  await speedChip(page, 'Plan sixty', 'Below expected speed').waitFor();

  await page.evaluate(() => {
    const rule = ST.rules().find(item => item.id === 'r1');
    ST.saveRule(Object.assign({}, rule, { value: 30 }));
  });
  await speedChip(page, 'Plan low', 'Below expected speed').waitFor({ state: 'detached' });
  assert.equal((await chipOf(page, 'Plan sixty')).speed, null);
  assert.equal((await chipOf(page, 'Plan full')).text, 'Online');
  assert.ok((await chipOf(page, 'Plan full')).classes.includes('good'));

  await page.evaluate(() => {
    const rule = ST.rules().find(item => item.id === 'r65');
    ST.saveRule(Object.assign({}, rule, { enabled: true }));
  });
  await speedChip(page, 'Plan low', 'Below expected speed').waitFor();
  await page.evaluate(() => {
    const rule = ST.rules().find(item => item.id === 'r1');
    ST.saveRule(Object.assign({}, rule, { value: 150 }));
  });
  await speedChip(page, 'Plan low', 'Below expected speed').waitFor({ state: 'detached' });
  assert.equal((await chipOf(page, 'Plan sixty')).speed, null, 'an unclear floor makes no below claim even when another floor is crossed');
  assert.equal((await chipOf(page, 'Plan margin')).speed, null);
  assert.equal((await chipOf(page, 'Upload short')).speed, 'Upload below expected speed', 'the upload floor is judged on its own');
  const stillFull = await chipOf(page, 'Plan full');
  assert.equal(stillFull.text, 'Online', 'connectivity stays Online when the stored floor is above 100');
  assert.equal(stillFull.speed, null);
  assert.ok(stillFull.classes.includes('good'));
});

function listed(rows) {
  return envelope(rows, { pagination: { current_page: 1, per_page: Math.max(25, rows.length), total: rows.length, last_page: 1 } });
}

async function openRemote(t, responses) {
  const context = await browser.newContext();
  t.after(() => context.close());
  const page = await context.newPage();
  const errors = [], served = [];
  page.on('pageerror', error => errors.push(error.message));
  const origin = new URL(server.origin).origin;
  await page.route(url => url.origin === origin && Object.hasOwn(responses, url.pathname), route => {
    const request = route.request(), path = new URL(request.url()).pathname;
    if (request.method() !== 'GET') return route.fallback();
    const [status, body] = responses[path];
    served.push(path);
    return route.fulfill({ status, headers: { 'Cache-Control': 'no-store' },
      contentType: status >= 400 ? 'application/problem+json' : 'application/json', body: JSON.stringify(body) });
  });
  await page.goto(`${server.origin}/#/`);
  return { page, errors, served };
}

test('AC1 remote mode says Below your plan only for a billed plan of the measured ISP with an applicable floor', async t => {
  const ts = new Date(Date.now() - 60000).toISOString(), isp = server.data.isp;
  const linked = { id: isp.id, asn: isp.asn, name: isp.name, organisation: isp.organisation };
  const plansPath = `/api/isps/${isp.id}/plans`, brokenPath = '/api/isps/isp-broken/plans';
  const assigned = { ispPlanId: 'plan-match', isp: linked };
  const entries = [
    ['billed-slow', 'Billed slow', 500, assigned, 200, 40, isp.id],
    ['billed-full', 'Billed full', 500, assigned, 500, 100, isp.id],
    ['billed-upload', 'Billed upload', 500, assigned, 500, 20, isp.id],
    ['download-only', 'Download-only plan', 500, { ispPlanId: 'plan-down', isp: linked }, 500, 20, isp.id],
    ['manual-override', 'Manual override', 400, assigned, 200, 40, isp.id],
    ['mixed-reference', 'Mixed reference', 400, assigned, 200, 20, isp.id],
    ['target-only', 'Target only', 500, { isp: linked }, 200, 40, isp.id],
    ['other-network', 'Other network', 500, assigned, 200, 40, 'isp-elsewhere'],
    ['foreign-plan', 'Foreign plan', 500, { ispPlanId: 'plan-foreign', isp: linked }, 200, 40, isp.id],
    ['missing-plan', 'Missing plan', 500, { ispPlanId: 'plan-gone', isp: linked }, 200, 40, isp.id],
    ['plans-unreadable', 'Plans unreadable', 500, { ispPlanId: 'plan-match', isp: { id: 'isp-broken' } }, 200, 40, 'isp-broken'],
    ['no-isp', 'No ISP link', 500, { ispPlanId: 'plan-match' }, 200, 40, isp.id]
  ];
  const results = [];
  const nodes = entries.map(([id, name, expectedDown, extra, down, up, ispId], index) => {
    const latest = { ...server.data.result, id: `res-${id}`, nodeId: id, ts, status: 'ok', down, up, ispId, engine: 'ookla' };
    results.push(latest);
    return { ...server.data.node, id, name, expectedDown, expectedUp: 100, primaryEngine: 'ookla', colorSlot: index % 8 + 1,
      status: 'online', enabled: true, ispPlanId: null, isp: null, ...extra, latest, latestGood: latest };
  });
  const { page, errors, served } = await openRemote(t, {
    '/api/nodes': [200, listed(nodes)],
    '/api/results': [200, listed(results)],
    '/api/alerts/rules': [200, listed(rules(60))],
    [plansPath]: [200, envelope([
      { id: 'plan-match', ispId: isp.id, name: 'Fixture 500/100', advertisedDown: 500, advertisedUp: 100 },
      { id: 'plan-down', ispId: isp.id, name: 'Fixture 500/50', advertisedDown: 500, advertisedUp: 50 },
      { id: 'plan-foreign', ispId: 'isp-elsewhere', name: 'Elsewhere 500/100', advertisedDown: 500, advertisedUp: 100 }
    ])],
    [brokenPath]: [500, problem(500)]
  });
  const cardText = async name => (await page.locator('article.node-card').filter({ hasText: name }).innerText()).replace(/\s+/g, ' ');

  const billed = await chipOf(page, 'Billed slow');
  assert.equal(billed.speed, 'Download below your plan', 'a listed plan of the measured ISP advertising the expected download is billed');
  assert.ok(billed.speedClasses.includes('warn'));
  assert.equal(billed.text, 'Online', 'connectivity is shown independently of speed');
  assert.match(await cardText('Billed slow'), /40% of your plan/);

  const full = await chipOf(page, 'Billed full');
  assert.equal(full.text, 'Online');
  assert.ok(full.classes.includes('good'));
  assert.equal(full.speed, null, 'a billed node at its plan makes no below claim');
  assert.match(await cardText('Billed full'), /100% of your plan/);

  assert.equal((await chipOf(page, 'Billed upload')).speed, 'Upload below your plan', 'the billed upload series crosses its own floor');
  assert.match(await cardText('Billed upload'), /Download 100% of your plan · Upload 20% of your plan/);

  const downloadOnly = await chipOf(page, 'Download-only plan');
  assert.equal(downloadOnly.speed, 'Upload below expected speed', 'the upload is crossed but its advertised speed is not the expected upload');
  assert.match(await cardText('Download-only plan'), /Download 100% of your plan · Upload 20% of expected/);

  const manual = await chipOf(page, 'Manual override');
  assert.equal(manual.speed, 'Download below expected speed', 'a manual expected speed that differs from the plan is not billed');
  const manualText = await cardText('Manual override');
  assert.match(manualText, /Download 50% of expected · Upload 40% of your plan/);
  assert.doesNotMatch(manualText, /Download \d+% of your plan/);

  const mixed = await chipOf(page, 'Mixed reference');
  assert.equal(mixed.speed, 'Download below expected speed | Upload below your plan', 'each crossed series names its own reference');
  assert.equal(mixed.text, 'Online');
  assert.match(await cardText('Mixed reference'), /Download 50% of expected · Upload 20% of your plan/);

  for (const name of ['Target only', 'Other network', 'Foreign plan', 'Missing plan', 'Plans unreadable', 'No ISP link']) {
    const chip = await chipOf(page, name);
    assert.equal(chip.speed, 'Download below expected speed', name);
    assert.equal(chip.text, 'Online', name);
    const text = await cardText(name);
    assert.match(text, /40% of expected/, name);
    assert.doesNotMatch(text, /of your plan/, name);
  }

  assert.ok(served.includes(plansPath), 'the plans of the linked ISP were read');
  assert.ok(served.includes(brokenPath), 'the failing plans read was attempted');
  assert.equal(await page.getByText('Something went wrong', { exact: true }).count(), 0, errors.join('\n'));
  assert.deepEqual(errors, []);
});

test('AC1 percentages at an exact floor follow the operator for download and upload', async t => {
  const now = Date.now(), up500 = n => Object.assign(n, { expectedUp: 500 });
  const state = demoState([
    up500(node('at-floor', 'At floor', 500)), up500(node('under-floor', 'Under floor', 500)), up500(node('over-floor', 'Over floor', 500))
  ], [
    result('res-at', 'at-floor', now - 60000, 'ok', 290, 290),
    result('res-under', 'under-floor', now - 60000, 'ok', 289.999, 289.999),
    result('res-over', 'over-floor', now - 60000, 'ok', 290.001, 290.001)
  ], 58);
  const base = { op: '<', value: 58, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true };
  state.rules = [{ ...base, id: 'd58', name: 'Down 58', metric: 'down_pct' }, { ...base, id: 'u58', name: 'Up 58', metric: 'up_pct' }];
  const page = await openDemo(t, state, '#/');

  const at = await chipOf(page, 'At floor');
  assert.equal(at.speed, null, 'exactly 58 percent does not cross < 58');
  assert.equal(at.text, 'Online');
  assert.match((await page.locator('article.node-card').filter({ hasText: 'At floor' }).innerText()).replace(/\s+/g, ' '), /Download 58% of expected · Upload 58% of expected/);
  assert.equal((await chipOf(page, 'Under floor')).speed, 'Download below expected speed | Upload below expected speed', 'just below 58 crosses < 58');
  assert.equal((await chipOf(page, 'Over floor')).speed, null, 'just above 58 does not cross');

  await page.evaluate(() => { for (const id of ['d58', 'u58']) ST.saveRule(Object.assign({}, ST.rules().find(r => r.id === id), { op: '<=' })); });
  await speedChip(page, 'At floor', 'Upload below expected speed').waitFor();
  assert.equal((await chipOf(page, 'At floor')).speed, 'Download below expected speed | Upload below expected speed', 'exactly 58 percent crosses <= 58');
  assert.equal((await chipOf(page, 'Over floor')).speed, null, 'just above 58 does not cross <= 58');
});

test('AC2 a failed latest test names the age of the speeds and the failure', async t => {
  const now = Date.now();
  const page = await openDemo(t, demoState([
    node('plan-failed', 'Plan failed', 500)
  ], [
    result('res-good', 'plan-failed', now - (3 * 3600 + 30) * 1000, 'ok', 200),
    result('res-bad', 'plan-failed', now - 8 * 60 * 1000, 'failed', null)
  ], 60), '#/');
  const card = page.locator('article.node-card').filter({ hasText: 'Plan failed' });
  await card.waitFor();
  const text = (await card.innerText()).replace(/\s+/g, ' ');
  assert.match(text, /Last test failed/);
  assert.match(text, /Last good result, 3 h ago/);
  assert.match(text, /Failed 8 min ago/);
  assert.match(text, /200/);
  const chip = await chipOf(page, 'Plan failed');
  assert.equal(chip.text, 'Last test failed');
  assert.ok(chip.classes.includes('crit'));
  assert.equal(chip.speed, null, 'older figures are not judged as the current speed');
});

test('AC5 offline and paused override test outcomes and a never-tested node shows no data', async t => {
  const now = Date.now();
  const page = await openDemo(t, demoState([
    Object.assign(node('node-offline', 'Node offline', 500), { status: 'offline' }),
    Object.assign(node('node-disabled', 'Node disabled', 500), { enabled: false }),
    Object.assign(node('node-paused', 'Node paused', 500), { status: 'paused' }),
    node('node-new', 'Node new', 500)
  ], [
    result('res-offline', 'node-offline', now - 60000, 'ok', 200),
    result('res-disabled', 'node-disabled', now - 60000, 'ok', 200),
    result('res-paused', 'node-paused', now - 60000, 'ok', 200)
  ], 60), '#/');
  const offline = await chipOf(page, 'Node offline');
  assert.equal(offline.text, 'Not reporting');
  assert.equal(offline.classes.includes('good'), false);
  assert.equal(offline.speed, null);
  for (const name of ['Node disabled', 'Node paused']) {
    const paused = await chipOf(page, name);
    assert.equal(paused.text, 'Paused', name);
    assert.equal(paused.speed, null, name);
  }
  assert.equal((await chipOf(page, 'Node new')).speed, null);
  const fresh = (await page.locator('article.node-card').filter({ hasText: 'Node new' }).innerText()).replace(/\s+/g, ' ');
  assert.match(fresh, /No data/);
  assert.match(fresh, /never/);
  assert.doesNotMatch(fresh, /% of/);

  await page.evaluate(() => { location.hash = '#/nodes'; });
  await page.locator('#view h1', { hasText: 'Nodes' }).waitFor();
  for (const [name, status] of [['Node offline', 'Not reporting'], ['Node disabled', 'Paused'], ['Node paused', 'Paused']]) {
    const listChip = page.getByRole('row').filter({ hasText: name }).locator('.chip');
    assert.equal((await listChip.innerText()).replace(/\s+/g, ' ').trim(), status, `${name} in the Nodes list`);
  }
});

test('AC2 remote dashboard and Nodes list agree on a failed center snapshot older than the loaded range', async t => {
  const ts = new Date(Date.now() - 30 * 24 * 3600 * 1000).toISOString();
  const latest = { ...server.data.result, id: 'res-old-failed', nodeId: 'old-failed', ts, status: 'failed', down: null, up: null, ping: null,
    ip: '198.51.100.23', engine: 'ookla' };
  const stale = { ...server.data.node, id: 'old-failed', name: 'Old failure', expectedDown: 500, expectedUp: 100, primaryEngine: 'ookla', colorSlot: 1,
    status: 'online', enabled: true, ispPlanId: null, isp: null, latest, latestGood: null };
  const { page, errors } = await openRemote(t, {
    '/api/nodes': [200, listed([stale])],
    '/api/results': [200, listed([])],
    '/api/alerts/rules': [200, listed(rules(60))]
  });

  const chip = await chipOf(page, 'Old failure');
  assert.equal(chip.text, 'Last test failed', 'the dashboard uses the center snapshot when the range is empty');
  const when = await page.evaluate(() => ST.fmt.rel(ST.nodes().find(n => n.id === 'old-failed').latest.ts));
  const card = (await page.locator('article.node-card').filter({ hasText: 'Old failure' }).innerText()).replace(/\s+/g, ' ');
  assert.match(card, /198\.51\.100\.23/);
  assert.ok(card.includes(`Failed ${when}`), card);
  assert.doesNotMatch(card, /never/);

  await page.evaluate(() => { location.hash = '#/nodes'; });
  await page.locator('#view h1', { hasText: 'Nodes' }).waitFor();
  const row = page.getByRole('row').filter({ hasText: 'Old failure' });
  assert.equal((await row.locator('.chip').innerText()).replace(/\s+/g, ' ').trim(), 'Last test failed', 'the Nodes list matches the dashboard');
  const rowText = (await row.innerText()).replace(/\s+/g, ' ');
  assert.match(rowText, /198\.51\.100\.23/, 'the public IP comes from the center snapshot');
  assert.ok(rowText.includes(when), rowText);
  assert.doesNotMatch(rowText, /Never/);
  assert.doesNotMatch(rowText, /Online/);
  assert.equal(await page.getByText('Something went wrong', { exact: true }).count(), 0, errors.join('\n'));
  assert.deepEqual(errors, []);
});

test('AC3 the wizard expected-speed hint names the bill', async t => {
  const page = await openDemo(t, null, '#/nodes');
  await page.getByRole('button', { name: 'Add a node' }).click();
  const dialog = page.getByRole('dialog', { name: 'Add a node' });
  await dialog.waitFor();
  const hint = (await dialog.locator('.stack > span.hint').innerText()).replace(/\s+/g, ' ');
  assert.match(hint, /bill/i);
  assert.match(hint, /expected speed/i);
  assert.match(hint, /not as a contracted plan/i);
  assert.doesNotMatch(hint, /actually get/i);
  assert.doesNotMatch(hint, /not only what the plan promises/i);
});

test('AC4 the latency tile states its direction and the period line is present', async t => {
  const page = await openDemo(t, null, '#/');
  const latency = page.locator('.grid.cols-5 .stat').filter({ hasText: 'Median latency' }).first();
  await latency.waitFor();
  assert.match(await latency.innerText(), /Lower is better/);
  const line = page.locator('p.hint').filter({ hasText: 'selected period' });
  await line.waitFor();
  assert.equal((await line.innerText()).replace(/\s+/g, ' ').trim(),
    'The tiles above and each card’s Avg are for the selected period. Card speeds and percentages come from the latest successful test, its address and time from the latest test, and its sparkline from the last 24 hours.');
});
