import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { existsSync, mkdirSync, readdirSync, statSync, writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { Worker } from 'node:worker_threads';
import { chromium } from 'playwright';
import { coreSteps } from '../steps/core.mjs';
import { parseEnv, root, query, sql, startAgent, startStack, stopAll, submitFailedResult, submitScheduledResult } from '../lib.mjs';

const MODES = ['single', 'reciprocal-A', 'reciprocal-B'];
const LOOPBACK = new Set(['127.0.0.1', 'localhost', '::1']);
const target = { down: 200, up: 50 };

const FIXTURE_COMMENT = 'speedtest-fixture:joost-247:v1';
const DB_KEYS = ['SPEEDTEST_DB_HOST', 'SPEEDTEST_DB_PORT', 'SPEEDTEST_DB_NAME', 'SPEEDTEST_DB_USER', 'SPEEDTEST_DB_PASSWORD'];
const TARGET_OVERRIDES = ['PGHOSTADDR', 'PGSERVICE', 'PGSERVICEFILE'];
const IDENTIFIER = /^[A-Za-z0-9_]+$/;
const IDENTITY_SQL = `SELECT current_database() || '|' || current_user || '|' || pg_get_userbyid(d.datdba) || '|' || COALESCE(shobj_description(d.oid,'pg_database'),'')
  FROM pg_database d WHERE d.datname = current_database()`;

// Pure settings check, no connection. Names setting keys only, never values.
// Generic lock: the fixture knows only APP_ENV, the SPEEDTEST_DB_* connection settings and its own opt-in comment.
export function checkSettings(cfg) {
  const appEnv = (cfg.APP_ENV || '').trim().toLowerCase();
  if (appEnv !== 'local' && appEnv !== 'test') throw new Error('refusing to run: APP_ENV must be set to local or test');
  if (cfg.E2E_BROWSER_ORIGIN !== undefined) {
    throw new Error('refusing to run: E2E_BROWSER_ORIGIN is set; this fixture posts only to the in-process loopback stack');
  }
  const overrides = TARGET_OVERRIDES.filter(key => cfg[key] !== undefined);
  if (overrides.length) {
    throw new Error('refusing to run: libpq target override set (' + overrides.join(', ') + '); unset it so only the SPEEDTEST_DB_* loopback settings select the target');
  }
  const missing = DB_KEYS.filter(key => !cfg[key]);
  if (missing.length) throw new Error('refusing to run: setting missing: ' + missing.join(', '));
  if (!LOOPBACK.has(cfg.SPEEDTEST_DB_HOST)) throw new Error('refusing to run: SPEEDTEST_DB_HOST is not loopback');
  if (!/^\d+$/.test(cfg.SPEEDTEST_DB_PORT) || Number(cfg.SPEEDTEST_DB_PORT) < 1 || Number(cfg.SPEEDTEST_DB_PORT) > 65535) {
    throw new Error('refusing to run: SPEEDTEST_DB_PORT is not a valid port');
  }
  if (!IDENTIFIER.test(cfg.SPEEDTEST_DB_NAME) || !IDENTIFIER.test(cfg.SPEEDTEST_DB_USER)) {
    throw new Error('refusing to run: SPEEDTEST_DB_NAME and SPEEDTEST_DB_USER must contain only letters, digits and underscores');
  }
}

// The connected database must be exactly the configured one, owned by the configured user, and carry the fixture opt-in comment.
export function checkIdentity(row, cfg) {
  const expected = [cfg.SPEEDTEST_DB_NAME, cfg.SPEEDTEST_DB_USER, cfg.SPEEDTEST_DB_USER, FIXTURE_COMMENT].join('|');
  if (row !== expected) {
    throw new Error('refusing to run: connected database, user, owner or fixture comment does not match SPEEDTEST_DB_NAME/SPEEDTEST_DB_USER and the fixture opt-in comment');
  }
}

// Runs before startStack, which resets the database. cfg and read are injectable for tests.
// Same precedence as startStack: .env first, process environment wins.
export function preflight(cfg = { ...parseEnv(join(root, '.env')), ...process.env }, read = query) {
  checkSettings(cfg);
  const db = { pg: { ...process.env, PGHOST: cfg.SPEEDTEST_DB_HOST, PGPORT: cfg.SPEEDTEST_DB_PORT, PGUSER: cfg.SPEEDTEST_DB_USER,
    PGPASSWORD: cfg.SPEEDTEST_DB_PASSWORD, PGDATABASE: cfg.SPEEDTEST_DB_NAME, PGOPTIONS: '-c default_transaction_read_only=on' } };
  let row;
  try { row = read(db, IDENTITY_SQL); } catch {
    throw new Error('refusing to run: read-only identity check failed using the SPEEDTEST_DB_* settings');
  }
  checkIdentity(row, cfg);
  return { name: cfg.SPEEDTEST_DB_NAME, secrets: [cfg.SPEEDTEST_DB_PASSWORD] };
}


function prepareOutput(dir) {
  const path = resolve(dir);
  if (existsSync(path)) {
    if (!statSync(path).isDirectory() || readdirSync(path).length) throw new Error('output directory must be new or empty: ' + path);
  } else mkdirSync(path, { recursive: true });
  return path;
}

async function enrol({ page, stack, secrets }, link) {
  const created = await page.evaluate(input => ST.api.request('/api/nodes', {
    method: 'POST', idempotencyKey: ST.api.key(), body: input,
  }).then(r => ({ id: r.data.node.id, token: r.data.token })), {
    name: link.name, label: link.label, expectedDown: target.down, expectedUp: target.up, enabled: false,
  });
  assert.match(created.id, /^[a-f0-9-]{36}$/);
  secrets.push(created.token);
  const agent = await startAgent(stack, { name: link.name, token: created.token });
  await agent.stop();
  sql(stack.db, `UPDATE nodes SET enabled=true WHERE id='${created.id}'`);
  return created.id;
}

async function single(ctx) {
  const { stack } = ctx;
  const name = 'Fixture-Link-A';
  const id = await enrol(ctx, { name, label: 'Synthetic link A' });
  assert.equal(query(stack.db, "SELECT count(*) FROM alert_rules WHERE enabled AND metric='down_pct' AND node_ids IS NULL AND engine IS NULL"), '1');
  sql(stack.db, "UPDATE alert_rules SET name='Synthetic slow control', value=50, for_tests=3, updated_at=clock_timestamp() WHERE enabled AND metric='down_pct' AND node_ids IS NULL AND engine IS NULL");
  assert.equal(query(stack.db, "SELECT count(*) FROM results WHERE node_id='" + id + "'"), '0');

  const alertCount = key => Number(query(stack.db, "SELECT count(*) FROM alert_events WHERE node_id='" + id + "' AND event_key='" + key + "'"));
  const clock = Date.now() - 20000;
  const ledger = [];
  for (const [i, down] of [40, 40, 40, 180].entries()) {
    const ts = new Date(clock + i * 3000).toISOString();
    const resultID = await submitScheduledResult(stack, { name, down, ts, ip: '203.0.113.10' });
    ledger.push({ resultID, down, ts });
    assert.equal(alertCount('quality.download_low'), i >= 2 ? 1 : 0);
    assert.equal(alertCount('quality.recovered'), i === 3 ? 1 : 0);
  }
  const stored = JSON.parse(query(stack.db, "SELECT json_agg(json_build_object('resultID',id::text,'down',down_mbps) ORDER BY ts) FROM results WHERE node_id='" + id + "' AND NOT manual"));
  assert.deepEqual(stored, ledger.map(({ resultID, down }) => ({ resultID, down })));
  assert.equal(query(stack.db, "SELECT trigger_result_id::text FROM alert_events WHERE node_id='" + id + "' AND event_key='quality.download_low'"), ledger[2].resultID);
  const summary = { name, nodeId: id, engine: 'synthetic Ookla schema', targetMbps: target.down,
    attempts: ledger, overdueClaims: 0, slowAlerts: 1, recoveries: 1 };
  ctx.emit('ledger.json', JSON.stringify(summary, null, 2) + '\n');
  return summary;
}

async function reciprocal(ctx, direction) {
  const { stack, page, T, secrets } = ctx;
  const slotMs = 30 * 60 * 1000;
  const now = new Date();
  const previousDay = Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() - 1, 12);
  const schedule = { intervalMinutes: 30, offsetMinutes: 0, mode: 'accelerated HTTP replay of fixture schedule' };
  const links = ['A', 'B'].map((suffix, i) => ({
    name: 'Fixture-Link-' + suffix, label: 'private-fixture-label-' + suffix, suffix,
    ip: '203.0.113.' + (10 + i), isp: 'private-fixture-provider-' + suffix, ispID: randomUUID(), asn: 64512 + i,
    affected: suffix === direction, attempts: [],
  }));
  const expectedEvents = ['quality.download_low', 'quality.recovered', 'test.failed'];
  const expectedTitles = ['Download below limit', 'Speed recovered', 'Test failed'];
  const receiverBodies = [];

  ctx.worker = new Worker(new URL('../receiver-worker.mjs', import.meta.url));
  const port = await new Promise((resolvePort, reject) => {
    ctx.worker.once('error', reject);
    ctx.worker.on('message', message => {
      if (message.port) resolvePort(message.port);
      if (message.body) receiverBodies.push(message.body);
    });
  });
  await T.open('#/settings', 'Settings');
  await T.tab('Notifications');
  await T.fillAndLeave('URL for Webhook', 'http://127.0.0.1:' + port + '/hook');
  await T.toast('Saved').waitFor();
  await page.getByLabel('Enable Webhook').check({ force: true });
  await T.eventually(async () => {
    const webhook = (await T.api('/api/settings')).body.data.notify.webhook;
    return webhook.on && webhook.configured;
  }, 'loopback webhook configured');

  // Production holds noncritical alerts 23:00-07:00 Asia/Bangkok. Clear both ends through the authenticated settings API so the
  // run proves delivery at any wall-clock time, then read the persisted empty window back before any alert input exists.
  await page.evaluate(() => ST.setSettings({ notifyQuietStart: '', notifyQuietEnd: '' }));
  const quiet = await T.api('/api/settings');
  assert.equal(quiet.status, 200);
  assert.equal(quiet.body.data.notifyQuietStart, '');
  assert.equal(quiet.body.data.notifyQuietEnd, '');
  // Read-only count: absent rows, SQL NULL, JSON null and nonempty values all fail, because dispatch falls back to a nonempty default.
  assert.equal(query(stack.db, `SELECT count(*) FROM settings WHERE key IN ('notifyQuietStart','notifyQuietEnd') AND value = '""'::jsonb`), '2',
    'both quiet-hours rows persisted as the empty JSON string');

  sql(stack.db, `UPDATE alert_rules SET value=50, for_tests=3, channels=ARRAY['webhook'], updated_at=clock_timestamp() WHERE metric='down_pct';
    UPDATE alert_rules SET for_tests=1, channels=ARRAY['webhook'], updated_at=clock_timestamp() WHERE metric='failed';
    UPDATE notification_event_settings SET channels=ARRAY['webhook'] WHERE event_key IN ('quality.download_low','quality.recovered','test.failed');
    INSERT INTO notification_event_settings(event_key,enabled,severity,channels)
    VALUES ('quality.recovered',true,'info',ARRAY['webhook']) ON CONFLICT(event_key) DO NOTHING;`);
  for (const link of links) {
    link.id = await enrol(ctx, link);
    sql(stack.db, `UPDATE schedules SET interval_minutes=30, offset_minutes=0 WHERE node_id='${link.id}';
      INSERT INTO isps(id,asn,organisation,name) VALUES ('${link.ispID}',${link.asn},'${link.isp}','${link.isp}');
      INSERT INTO ip_addresses(ip,isp_id) VALUES ('${link.ip}','${link.ispID}');`);
    assert.equal(query(stack.db, `SELECT n.primary_engine || ':' || s.interval_minutes || ':' || s.offset_minutes
        FROM nodes n JOIN schedules s ON s.node_id=n.id WHERE n.id='${link.id}'`), 'ookla:30:0');
  }

  const readEvents = () => JSON.parse(query(stack.db, `SELECT COALESCE(json_agg(json_build_object('event',event_key,'node',node_id,'id',id,'trigger',trigger_result_id) ORDER BY ts),'[]')
     FROM alert_events WHERE event_key IN ('quality.download_low','quality.recovered','test.failed','node.offline')`));
  for (const [i, impaired] of [40, 40, 40, 180, null].entries()) {
    const ts = new Date(previousDay + i * slotMs).toISOString();
    for (const link of links) {
      const down = link.affected ? impaired : 180;
      const input = { name: link.name, ip: link.ip, ts };
      const resultID = down === null ? await submitFailedResult(stack, input) : await submitScheduledResult(stack, { ...input, down });
      link.attempts.push({ ts, resultID, down, status: down === null ? 'failed' : 'ok' });
    }
    assert.deepEqual(readEvents().map(e => e.event), expectedEvents.slice(0, Math.max(0, i - 1)));
  }
  const events = readEvents();
  const affected = links.find(link => link.affected);
  assert.ok(events.every(e => e.node === affected.id));
  assert.equal(events[0].trigger, affected.attempts[2].resultID);
  assert.equal(events[2].trigger, affected.attempts[4].resultID);
  await T.eventually(() => receiverBodies.length >= 3, 'all three notifications received by the loopback webhook', 25000);
  assert.deepEqual(receiverBodies.map(body => body.event).sort(), expectedTitles.slice().sort());
  assert.ok(receiverBodies.every(body => body.node.startsWith(affected.name)));
  await T.eventually(() => query(stack.db, `SELECT count(*) FROM notification_deliveries d JOIN alert_events e ON e.id=d.event_id
       WHERE e.event_key IN ('quality.download_low','quality.recovered','test.failed') AND d.channel='webhook' AND d.status='sent'`) === '3',
    'center and receiver agree on three sent notifications');

  const privateMarkers = [
    ...secrets,
    ...links.flatMap(link => [link.name, link.label, link.ip, link.asn.toString(), link.isp, link.ispID, link.id,
      ...link.attempts.flatMap(sample => [sample.resultID, sample.ts.slice(0, -5)])]),
  ];
  for (const link of links) {
    const from = link.attempts[0].ts;
    const to = new Date(previousDay + 5 * slotMs).toISOString();
    const filter = new URLSearchParams({ nodes: link.id, from, to, engine: 'ookla', sort: 'ts', dir: 'asc' });
    const history = await T.api('/api/results?' + filter);
    assert.equal(history.status, 200);
    const actual = history.body.data.map(row => ({
      resultID: row.id, node: row.nodeId, down: row.down, status: row.status,
      ts: new Date(row.ts).toISOString(), engine: row.engine, manual: row.manual,
    }));
    const wanted = link.attempts.map(row => ({ ...row, node: link.id, engine: 'ookla', manual: false }));
    assert.deepEqual(actual, wanted);
    const scopedCSV = await T.api('/api/results/export.csv?' + filter);
    assert.equal(scopedCSV.status, 200);
    const scopedRows = scopedCSV.text.trimEnd().split(/\r?\n/).slice(1);
    assert.equal(scopedRows.length, 5);
    assert.ok(scopedRows.every(row => row.includes(link.name) && !row.includes(links.find(other => other !== link).name)));

    const reportParams = new URLSearchParams({ month: from.slice(0, 7), engine: 'ookla', isp: link.ispID, format: 'evidence.csv' });
    const report = await T.api('/api/reports/monthly?' + reportParams);
    assert.equal(report.status, 200);
    const [header, ...rows] = report.text.trimEnd().split(/\r?\n/);
    const columns = header.split(',');
    const groups = rows.map(row => row.split(',')).filter(row => row[columns.indexOf('scope')] === 'group');
    assert.equal(groups.length, 1, 'one report group for the requested synthetic ISP');
    assert.equal(Number(groups[0][columns.indexOf('tests')]), 5);
    assert.equal(Number(groups[0][columns.indexOf('failures')]), link.affected ? 1 : 0);
    const avgDown = Number(groups[0][columns.indexOf('avg_down_mbps')]);
    assert.equal(avgDown, link.affected ? 75 : 180);
    assert.ok(privateMarkers.every(marker => !report.text.includes(marker)), 'shareable evidence included a private fixture marker');
    ctx.emit('shareable-link-' + link.suffix + '.csv', report.text);
    link.observed = { history: actual, scopedRows: scopedRows.length, reportGroups: groups.length,
      reportTests: Number(groups[0][columns.indexOf('tests')]), reportFailures: Number(groups[0][columns.indexOf('failures')]),
      reportAvgDown: avgDown };
  }
  const proof = { direction, engine: 'Ookla synthetic response schema; no live provider', schedule, target, links, events,
    receipts: receiverBodies.map(({ event, node }) => ({ event, node })), wrongLinkRows: 0, privateMarkersInEvidence: 0 };
  ctx.emit('ledger.json', JSON.stringify(proof, null, 2) + '\n');
  ctx.emit('receipts.json', JSON.stringify(receiverBodies, null, 2) + '\n');
  ctx.emit('counts.json', JSON.stringify(Object.fromEntries(links.map(link => [link.suffix, {
    affected: link.affected, results: link.attempts.length, scopedRows: link.observed.scopedRows,
    reportGroups: link.observed.reportGroups, reportTests: link.observed.reportTests,
    reportFailures: link.observed.reportFailures, reportAvgDown: link.observed.reportAvgDown,
  }])), null, 2) + '\n');
  return { direction, results: 10, deliveryReceipts: 3, scopedReports: 2, wrongLinkRows: 0, privateMarkersInEvidence: 0 };
}

// mode: 'single' | 'reciprocal-A' | 'reciprocal-B'. `output` is required except for the legacy single wrapper, which writes no files.
export async function runFixture247({ mode, output } = {}) {
  assert.ok(MODES.includes(mode), 'mode must be one of ' + MODES.join(', '));
  if (mode !== 'single') assert.ok(output, 'an explicit new output directory is required');
  const { name, secrets } = preflight();
  const outDir = output === undefined ? null : prepareOutput(output);
  const ctx = { secrets, worker: null };
  ctx.emit = (file, text) => {
    assert.ok(secrets.filter(Boolean).every(secret => !text.includes(secret)), file + ' would contain a credential');
    if (outDir) writeFileSync(join(outDir, file), text);
  };
  let browser, summary;
  try {
    ctx.stack = await startStack({ seed: false });
    assert.equal(ctx.stack.db.name, name);
    browser = await chromium.launch({ headless: true, executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE });
    ctx.page = await browser.newPage();
    ctx.T = coreSteps({ page: ctx.page, stack: ctx.stack, query, problems: [] });
    await ctx.T.signIn();
    await ctx.T.heading('Dashboard').waitFor({ timeout: 15000 });
    summary = mode === 'single' ? await single(ctx) : await reciprocal(ctx, mode.slice(-1));
  } finally {
    try { await browser?.close(); } finally {
      if (ctx.worker) await ctx.worker.terminate();
      stopAll();
    }
  }
  // Last write of a successful run. Absent means incomplete: do not consume.
  ctx.emit('COMPLETE.json', JSON.stringify({ fixture: 'JOOST-247', mode, status: 'complete' }) + '\n');
  console.log(JSON.stringify(summary));
  return summary;
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  try {
    await runFixture247({ mode: process.argv[2], output: process.argv[3] });
    if (!process.argv[3]) console.error('note: no output directory given, no files written');
  } catch (error) {
    console.error('JOOST-247 fixture failed: ' + error.message);
    process.exitCode = 1;
  }
}
