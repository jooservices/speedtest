/* State, persistence (localStorage), formatting, queries, statistics, alert evaluation. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST;
  var tr = ST.i18n.t;
  var KEY = 'st.demo.v1';
  ST.demo = new URLSearchParams(location.search).get('demo') === '1';
  var MIN = 60000, HOUR = 3600000, DAY = 86400000;
  ST.MIN = MIN; ST.HOUR = HOUR; ST.DAY = DAY;
  ST.ranges = { '6h': 6 * HOUR, '24h': DAY, '7d': 7 * DAY, '30d': 30 * DAY };
  ST.rangeLabels = {
    get '6h'() { return tr('Last 6 hours'); },
    get '24h'() { return tr('Last 24 hours'); },
    get '7d'() { return tr('Last 7 days'); },
    get '30d'() { return tr('Last 30 days'); }
  };
  ST.palette = [null, 's1', 's2', 's3', 's4', 's5', 's6', 's7', 's8'];

  /* ---------- Tiny event bus ---------- */
  var handlers = {};
  ST.on = function (ev, fn) { (handlers[ev] = handlers[ev] || []).push(fn); return function () { handlers[ev] = handlers[ev].filter(function (f) { return f !== fn; }); }; };
  ST.emit = function (ev, data) { (handlers[ev] || []).slice().forEach(function (f) { try { f(data); } catch (e) { console.error(e); } }); };

  /* ---------- Settings ---------- */
  var defaultSettings = function () {
    return {
      theme: 'dark', language: 'en', range: '7d', units: 'auto', timezone: 'browser', hour12: false, decimals: 1,
      retentionDays: 365, geoKey: '', geoAutoUpdate: true,
      engine: 'ookla', maxConcurrent: 1, stagger: true, quietStart: '', quietEnd: '', notifyQuietStart: '', notifyQuietEnd: '', notifyQuietTimezone: 'UTC', notifyQuietCritical: true,
      notify: { email: { on: true, to: 'ops@example.com' }, telegram: { on: false, to: '' }, slack: { on: false, to: '' }, webhook: { on: false, to: '' } },
      enrollToken: 'st_enroll_' + Math.random().toString(36).slice(2, 10) + Math.random().toString(36).slice(2, 10),
      centerUrl: 'https://speedtest.example.com'
    };
  };

  var defaultRules = function () {
    return [
      { id: 'r1', name: 'Download far below expected', metric: 'down_pct', op: '<', value: 60, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true },
      { id: 'r2', name: 'Tests are failing', metric: 'failed', op: '>=', value: 1, forTests: 3, nodes: 'all', severity: 'crit', channels: ['email'], enabled: true },
      { id: 'r3', name: 'High latency', metric: 'ping', op: '>', value: 60, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true },
      { id: 'r4', name: 'Packet loss', metric: 'loss', op: '>', value: 2, forTests: 2, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true },
      { id: 'r5', name: 'Public IP address changed', metric: 'ip_changed', op: '=', value: 1, forTests: 1, nodes: ['n1', 'n2', 'n3', 'n4'], severity: 'info', channels: ['email'], enabled: true }
    ];
  };

  var state = /** @type {any} */ (ST.state = { nodes: [], results: [], isps: [], settings: defaultSettings(), rules: defaultRules(), acked: {}, events: [], bandwidthBudgets: [], now: Date.now() });

  function load() {
    var saved = {};
    try { saved = JSON.parse(localStorage.getItem(KEY) || '{}'); } catch (e) { saved = {}; }
    state.now = Date.now();
    state.nodes = saved.nodes || ST.seedNodes();
    state.settings = Object.assign(defaultSettings(), saved.settings || {});
    state.settings.notify = Object.assign(defaultSettings().notify, (saved.settings || {}).notify || {});
    ST.i18n.setLanguage(state.settings.language);
    state.rules = saved.rules || defaultRules();
    state.acked = saved.acked || {};
    state.bandwidthBudgets = saved.bandwidthBudgets || [];
    state.extra = saved.extra || [];
    var seedNodes = ST.seedNodes();
    var seeded = ST.buildSeedResults(seedNodes, state.now);
    var alive = {}; state.nodes.forEach(function (n) { alive[n.id] = 1; });
    state.results = seeded.filter(function (r) { return alive[r.nodeId]; }).concat(state.extra.filter(function (r) { return alive[r.nodeId]; }));
    state.results.sort(function (a, b) { return a.ts - b.ts; });
    reindex();
    ST.recomputeEvents();
  }
  function persist() {
    if (!ST.demo) return;
    try {
      localStorage.setItem(KEY, JSON.stringify({ nodes: state.nodes, settings: state.settings, rules: state.rules, acked: state.acked, bandwidthBudgets: state.bandwidthBudgets, extra: state.extra }));
    } catch (e) { /* storage full or disabled: demo keeps working in memory */ }
  }
  ST.persist = persist;
  ST.resetDemo = function () { if (!ST.demo) return; try { localStorage.removeItem(KEY); } catch (e) {} location.reload(); };
  ST.demoBandwidthBudgets = function () { return state.bandwidthBudgets.map(function (budget) { return Object.assign({}, budget); }); };
  ST.setDemoBandwidthBudgets = function (items) { state.bandwidthBudgets = items.map(function (budget) { return Object.assign({}, budget); }); persist(); ST.emit('data'); };

  var byNode = {};
  function reindex() {
    byNode = {};
    state.nodes.forEach(function (n) { byNode[n.id] = []; });
    state.results.forEach(function (r) { if (byNode[r.nodeId]) byNode[r.nodeId].push(r); });
  }

  /* ---------- Settings / nodes API ---------- */
  ST.settings = function () { return state.settings; };
  ST.timezone = function () {
    var zone = state.settings.timezone;
    return zone && zone !== 'browser' ? zone : (Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC');
  };
  ST.setSettings = function (patch, silent) {
    if (Object.prototype.hasOwnProperty.call(patch, 'language')) ST.i18n.setLanguage(patch.language);
    Object.assign(state.settings, patch); persist(); if (!silent) ST.emit('settings');
  };
  ST.nodes = function () { return state.nodes; };
  ST.isps = function () {
    if (!ST.demo) return state.isps || [];
    var byASN = {};
    state.results.forEach(function (r) {
      if (!r.ip) return; // failed tests (for example rate-limited ones) have no public address
      var geo = ST.geo(r.ip), asn = geo && +geo.asn;
      if (!asn) return;
      var id = 'as' + asn;
      byASN[id] = byASN[id] || { id: id, asn: asn, name: geo.isp || geo.asnOrg || id.toUpperCase(), organisation: geo.asnOrg || geo.isp || '' };
    });
    return Object.keys(byASN).map(function (id) { return byASN[id]; }).sort(function (a, b) { return a.name.localeCompare(b.name); });
  };
  ST.ispOptions = function () { return ST.isps().map(function (isp) { return { value: isp.id, label: tr('{name} (AS{asn})', { name: isp.name, asn: isp.asn }) }; }); };
  ST.resultISP = function (result) {
    if (result && result.ispId) return result.ispId;
    var geo = result && result.ip ? ST.geo(result.ip) : null;
    return geo && geo.asn ? 'as' + geo.asn : null;
  };
  ST.node = function (id) { return state.nodes.filter(function (n) { return n.id === id; })[0]; };
  ST.nodeColor = function (node) { return 'var(--' + ST.palette[((node.colorSlot - 1) % 8) + 1] + ')'; };
  ST.nodeTitle = function (n) { return n.name + ' · ' + n.label; };
  ST.updateNode = function (id, patch) { var n = ST.node(id); if (!n) return; Object.assign(n, patch); persist(); ST.emit('data'); };
  ST.addNode = function (n) {
    var used = state.nodes.map(function (x) { return x.colorSlot; });
    var slot = 1; while (used.indexOf(slot) >= 0) slot++;
    var id = 'n' + (Math.max.apply(null, state.nodes.map(function (x) { return +x.id.slice(1); }).concat([0])) + 1);
    var node = Object.assign({
      id: id, colorSlot: slot, interval: 60, offset: 0, threads: 4, server: 'auto', enabled: true,
      agent: '1.4.2', note: '', createdAt: Date.now(), pref: [1001, 2001],
      profile: { effD: .88, effU: .86, cong: .15, ping: 13, jit: 2, loss: .05 },
      ipModel: { kind: 'dynamic', prefix: '198.51.100', segSlots: 7 * 48, off: 3 + state.nodes.length * 17 }
    }, n, { id: id, colorSlot: slot });
    state.nodes.push(node); byNode[id] = []; persist(); ST.emit('data'); return node;
  };
  ST.removeNode = function (id) {
    state.nodes = state.nodes.filter(function (n) { return n.id !== id; });
    state.results = state.results.filter(function (r) { return r.nodeId !== id; });
    state.extra = state.extra.filter(function (r) { return r.nodeId !== id; });
    reindex(); ST.recomputeEvents(); persist(); ST.emit('data');
  };
  ST.rules = function () { return state.rules; };
  ST.saveRule = function (rule) {
    var i = state.rules.findIndex(function (r) { return r.id === rule.id; });
    if (i < 0) { rule.id = 'r' + Date.now().toString(36); state.rules.push(rule); } else state.rules[i] = rule;
    persist(); ST.recomputeEvents(); ST.emit('data');
  };
  ST.setRuleEnabled = function (rule, enabled) { return ST.saveRule(Object.assign({}, rule, { enabled: enabled })); };
  ST.deleteRule = function (rule) { var id = typeof rule === 'object' ? rule.id : rule; state.rules = state.rules.filter(function (r) { return r.id !== id; }); persist(); ST.recomputeEvents(); ST.emit('data'); };

  ST.selectedEngine = '';
  ST.engineQuery = function () { return ST.selectedEngine ? '&engine=' + encodeURIComponent(ST.selectedEngine) : ''; };
  ST.fleetEngines = [{ value: 'ookla', label: 'Ookla' }, { value: 'librespeed', label: 'LibreSpeed' }];
  ST.missingPrimary = function (node) {
    return Array.isArray(node.engines) && node.engines.indexOf(node.primaryEngine || 'ookla') === -1;
  };
  ST.engineSelector = function () {
    return ST.ui.field(tr('Engine'), ST.ui.select([{ value: '', label: tr('Primary engine') }].concat(ST.fleetEngines), ST.selectedEngine, function (value) {
      ST.selectedEngine = value;
      if (ST.demo) ST.refresh(); else ST.load();
    }));
  };
  ST.engineSchedules = function (node) { return node.engineSchedules || [{ engine: node.primaryEngine || 'ookla', interval: node.interval, offset: node.offset || 0, enabled: node.enabled }]; };
  ST.saveEngineSchedules = function (id, engines) { var n = ST.node(id); n.engineSchedules = engines; persist(); ST.emit('data'); return Promise.resolve(); };

  /* ---------- Queries ---------- */
  ST.now = function () { return Date.now(); };
  ST.nodeResults = function (id) { return ST.results({nodeIds:[id]}); };
  function effectiveISP(result) {
    var value = String(result.engineISP || '').trim();
    var geo = result.geo || (result.ip && ST.geo && ST.geo(result.ip)) || {};
    if (!value) value = String(geo.organisation || geo.asnOrg || geo.isp || '').trim();
    return value || null;
  }
  ST.results = function (o) {
    o = o || {};
    var ids = o.nodeIds || state.nodes.map(function (n) { return n.id; });
    var from = o.from == null ? 0 : o.from, to = o.to == null ? Infinity : o.to, out = [];
    ids.forEach(function (id) {
      var arr = byNode[id] || [];
      for (var i = 0; i < arr.length; i++) {
        var r = arr[i];
        if (r.ts < from || r.ts > to) continue;
        if ((r.engine || 'ookla') !== (o.engine || ST.selectedEngine || (ST.node(id) || {}).primaryEngine || 'ookla')) continue;
        if (o.isp && (!effectiveISP(r) || effectiveISP(r).toLowerCase() !== o.isp.toLowerCase())) continue;
        if (o.status && o.status !== 'all' && r.status !== o.status) continue;
        if (o.ispId && ST.resultISP(r) !== o.ispId) continue;
        out.push(r);
      }
    });
    out.sort(function (a, b) { return a.ts - b.ts; });
    return out;
  };
  ST.rangeFrom = function (key) { return Date.now() - ST.ranges[key || state.settings.range]; };
  ST.latest = function (id) { var a = ST.nodeResults(id); for (var i = a.length - 1; i >= 0; i--) return a[i]; return null; };
  ST.latestOk = function (id) { var a = ST.nodeResults(id); for (var i = a.length - 1; i >= 0; i--) if (a[i].status !== 'failed') return a[i]; return null; };
  ST.server = function (id) { return ST.servers.filter(function (s) { return s.id === id; })[0] || { id: id, name: tr('Unknown server'), city: '', sponsor: '' }; };

  /* ---------- Statistics ---------- */
  var S = /** @type {any} */ (ST.stats = {});
  S.mean = function (a) { return a.length ? a.reduce(function (x, y) { return x + y; }, 0) / a.length : null; };
  S.sum = function (a) { return a.reduce(function (x, y) { return x + y; }, 0); };
  S.pct = function (sorted, p) {
    if (!sorted.length) return null;
    var i = (sorted.length - 1) * p, lo = Math.floor(i), hi = Math.ceil(i);
    return sorted[lo] + (sorted[hi] - sorted[lo]) * (i - lo);
  };
  S.effectiveISP = effectiveISP;
  S.ipChanges = function (results, engine, from, to) {
    var previous = null, changes = [];
    results.filter(function (result) { return (result.engine || 'ookla') === engine && result.ip != null; })
      .slice().sort(function (a, b) { return a.ts - b.ts || String(a.id).localeCompare(String(b.id)); })
      .forEach(function (result) {
        if (previous && result.ts >= from && result.ts < to && previous.ip !== result.ip) changes.push({ result: result, from: previous.ip });
        previous = result;
      });
    return changes;
  };
  S.weekChange = function (current, previous) {
    return current == null || previous == null || previous === 0 ? null : (current - previous) / previous * 100;
  };
  S.std = function (a) { if (a.length < 2) return 0; var m = S.mean(a); return Math.sqrt(S.mean(a.map(function (x) { return (x - m) * (x - m); }))); };
  S.summary = function (values) {
    var v = values.filter(function (x) { return x != null; }).sort(function (a, b) { return a - b; });
    if (!v.length) return { n: 0, mean: null, median: null, min: null, max: null, p5: null, p50: null, p95: null, p99: null, std: null };
    var p50 = S.pct(v, .5);
    return { n: v.length, mean: S.mean(v), median: p50, min: v[0], max: v[v.length - 1], p5: S.pct(v, .05), p50: p50, p95: S.pct(v, .95), p99: S.pct(v, .99), std: S.std(v) };
  };
  S.metricValue = function (r, m) {
    if (r.status === 'failed') return null;
    var n = ST.node(r.nodeId);
    switch (m) {
      case 'down': return r.down; case 'up': return r.up; case 'ping': return r.ping; case 'jitter': return r.jitter; case 'loss': return r.loss;
      case 'down_pct': return n ? r.down / n.expectedDown * 100 : null;
      case 'up_pct': return n ? r.up / n.expectedUp * 100 : null;
    }
    return null;
  };
  ST.metrics = {
    down: { get label() { return tr('Download'); }, get short() { return tr('Down'); }, unit: 'speed', good: 'high' },
    up: { get label() { return tr('Upload'); }, get short() { return tr('Up'); }, unit: 'speed', good: 'high' },
    ping: { get label() { return tr('Latency'); }, get short() { return tr('Ping'); }, unit: 'ms', good: 'low' },
    jitter: { get label() { return tr('Jitter'); }, get short() { return tr('Jitter'); }, unit: 'ms', good: 'low' },
    loss: { get label() { return tr('Packet loss'); }, get short() { return tr('Loss'); }, unit: '%', good: 'low' }
  };
  S.nodeSummary = function (id, from, to, isp, ispId) {
    var rs = ST.results({ nodeIds: [id], from: from, to: to, isp: isp || null, ispId: ispId || null }), ok = rs.filter(function (r) { return r.status !== 'failed'; }), n = ST.node(id);
    var rateLimited = rs.filter(function (r) { return r.status === 'failed' && r.failureClass === 'rate_limited'; }).length;
    var eligible = rs.length - rateLimited;
    var ips = {}; rs.forEach(function (r) { ips[r.ip] = 1; });
    var sum = {
      count: rs.length, ok: ok.length, failed: rs.length - ok.length, rateLimited: rateLimited,
      successRate: eligible ? ok.length / eligible * 100 : null,
      down: S.summary(ok.map(function (r) { return r.down; })), up: S.summary(ok.map(function (r) { return r.up; })),
      ping: S.summary(ok.map(function (r) { return r.ping; })), jitter: S.summary(ok.map(function (r) { return r.jitter; })),
      loss: S.summary(ok.map(function (r) { return r.loss; })), ipCount: Object.keys(ips).length
    };
    sum.downPct = n && sum.down.mean != null ? sum.down.mean / n.expectedDown * 100 : null;
    sum.upPct = n && sum.up.mean != null ? sum.up.mean / n.expectedUp * 100 : null;
    // Stability: coefficient of variation of download, mapped to 0-100 (lower variation = more stable).
    sum.stability = sum.down.mean ? Math.max(0, Math.min(100, 100 - (sum.down.std / sum.down.mean) * 220)) : null;
    return sum;
  };

  /* ---------- IP history ---------- */
  ST.ipHistory = function (id) {
    var rs = ST.nodeResults(id), map = {}, order = [], changes = [], prev = null;
    rs.forEach(function (r) {
      var e = map[r.ip];
      if (!e) { e = map[r.ip] = { ip: r.ip, first: r.ts, last: r.ts, tests: 0, down: [], up: [] }; order.push(e); }
      e.last = r.ts; e.tests++;
      if (r.status !== 'failed') { e.down.push(r.down); e.up.push(r.up); }
      if (prev && prev !== r.ip) changes.push({ ts: r.ts, from: prev, to: r.ip });
      prev = r.ip;
    });
    order.forEach(function (e) { e.avgDown = S.mean(e.down); e.avgUp = S.mean(e.up); e.geo = ST.geo(e.ip); });
    return { ips: order, changes: changes };
  };

  /* ---------- Alert evaluation ---------- */
  // Same text as the center's alert event (internal/center/alerts ipChangeDetail): the old and the new address, then the city when known.
  function ipChangeText(from, to) {
    var geo = ST.geo(to);
    if (from && geo) return tr('Changed from {from} to {to} ({city})', { from: from, to: to, city: geo.city });
    if (from) return tr('Changed from {from} to {to}', { from: from, to: to });
    if (geo) return tr('Now {to} ({city})', { to: to, city: geo.city });
    return tr('Now {to}', { to: to });
  }

  function ruleMatch(rule, r, node, prevIp) {
    switch (rule.metric) {
      case 'failed': return r.status === 'failed' && r.failureClass !== 'rate_limited';
      case 'ip_changed': return prevIp != null && prevIp !== r.ip;
      default:
        if (r.status === 'failed') return false;
        var v = S.metricValue(r, rule.metric);
        if (v == null) return false;
        return rule.op === '<' ? v < rule.value : rule.op === '>' ? v > rule.value : rule.op === '>=' ? v >= rule.value : rule.op === '<=' ? v <= rule.value : v === rule.value;
    }
  }
  ST.ruleText = function (rule) {
    if (rule.metric === 'offline') return tr('No heartbeat for three scheduled intervals');
    if (rule.metric === 'ip_changed') return tr('Public IP address changes');
    if (rule.metric === 'failed') return tr('{count} failed tests in a row', { count: rule.forTests });
    if (rule.metric === 'down_pct') return tr('Download {op} {value}% of expected for {count} tests in a row', { op: rule.op, value: rule.value, count: rule.forTests });
    if (rule.metric === 'up_pct') return tr('Upload {op} {value}% of expected for {count} tests in a row', { op: rule.op, value: rule.value, count: rule.forTests });
    if (rule.metric === 'ping') return tr('Latency {op} {value} ms for {count} tests in a row', { op: rule.op, value: rule.value, count: rule.forTests });
    if (rule.metric === 'jitter') return tr('Jitter {op} {value} ms for {count} tests in a row', { op: rule.op, value: rule.value, count: rule.forTests });
    if (rule.metric === 'loss') return tr('Packet loss {op} {value}% for {count} tests in a row', { op: rule.op, value: rule.value, count: rule.forTests });
    return rule.metric;
  };
  ST.recomputeEvents = function () {
    var events = [];
    state.rules.forEach(function (rule) {
      if (!rule.enabled) return;
      state.nodes.forEach(function (node) {
        if (rule.nodes !== 'all' && rule.nodes.indexOf(node.id) < 0) return;
        var streak = 0, open = null, prevIp = null;
        (byNode[node.id] || []).forEach(function (r) {
          if (r.status === 'failed' && (r.failureClass === 'rate_limited' || rule.metric !== 'failed')) return;
          var before = prevIp, hit = ruleMatch(rule, r, node, prevIp);
          prevIp = r.ip;
          if (hit) {
            streak++;
            if (streak === rule.forTests) {
              open = {
                id: rule.id + ':' + node.id + ':' + r.ts, ruleId: rule.id, nodeId: node.id, ispId: ST.resultISP(r), severity: rule.severity, ts: r.ts, resolvedAt: rule.severity === 'info' ? r.ts : null,
                title: rule.name,
                detail: rule.metric === 'ip_changed' ? ipChangeText(before, r.ip) : ST.ruleText(rule),
                triggerResultId: r.id,
                engine: r.engine || node.primaryEngine || 'ookla'
              };
              events.push(open);
            }
          } else {
            if (open && rule.metric !== 'ip_changed' && open.resolvedAt == null) { open.resolvedAt = r.ts; }
            if (rule.metric === 'ip_changed') { /* one-shot */ }
            streak = 0; open = null;
          }
          if (rule.metric === 'ip_changed' && hit) { open = null; streak = 0; }
        });
      });
    });
    events.sort(function (a, b) { return b.ts - a.ts; });
    events.forEach(function (e) {
      var hasAckOverride = Object.prototype.hasOwnProperty.call(state.acked, e.id);
      e.acked = hasAckOverride ? !!state.acked[e.id] : e.severity === 'info';
    });
    state.events = events;
  };
  ST.events = function () { return state.events; };
  ST.openEventCount = function () { return state.events.filter(function (e) { return !e.acked && e.severity !== 'info' && (!e.resolvedAt || Date.now() - e.resolvedAt < 3 * DAY); }).length; };
  ST.openAlertTotal = function () { return state.events.filter(function (e) { return !e.acked; }).length; };
  ST.ack = function (id, on) { if (on === false) state.acked[id] = false; else state.acked[id] = 1; persist(); ST.recomputeEvents(); ST.emit('data'); };
  ST.ackAll = function () { state.events.forEach(function (e) { state.acked[e.id] = 1; }); persist(); ST.recomputeEvents(); ST.emit('data'); };
  // Activity paging and selective acknowledgement over the whole history, as the center does: filters at one asOf instant.
  function eventMatches(e, f) {
    return (!f.asOf || e.ts <= Date.parse(f.asOf)) && (!f.severity || e.severity === f.severity) && (!f.node || e.nodeId === f.node) &&
      (!f.isp || e.ispId === f.isp) && (f.ongoing == null || !e.resolvedAt === f.ongoing) && (f.unacked == null || !e.acked === f.unacked);
  }
  // Newest first with ties by ID, and a cursor continues after the last alert shown, as the center pages.
  function newestFirst(a, b) { return b.ts - a.ts || (a.id < b.id ? 1 : a.id > b.id ? -1 : 0); }
  function afterCursor(e, c) { return e.ts < c.ts || (e.ts === c.ts && e.id < c.id); }
  // Like the center, no clock bound unless the caller passes asOf.
  ST.listEvents = function (filter, page, size) {
    var c = filter.cursor;
    var rows = state.events.filter(function (e) { return eventMatches(e, filter); }).sort(newestFirst);
    var rest = c ? rows.filter(function (e) { return afterCursor(e, c); }) : rows.slice((page - 1) * size);
    var total = c ? (page - 1) * size + rest.length : rows.length, items = rest.slice(0, size), last = items[items.length - 1];
    return Promise.resolve({ items: items, total: total, lastPage: Math.max(1, Math.ceil(total / size)), asOf: filter.asOf || null, next: last ? { ts: last.ts, id: last.id } : null });
  };
  // Unbounded like the center; the captured asOf is never earlier than the newest matching alert, so confirming keeps all
  // previewed IDs in scope. Sorted as pages are before the 500 cap.
  ST.previewAck = function (filter) {
    var scope = Object.assign({}, filter, { unacked: true });
    var rows = state.events.filter(function (e) { return eventMatches(e, scope); }).sort(newestFirst);
    var asOf = filter.asOf || new Date(Math.max(Date.now(), rows.length ? rows[0].ts : 0)).toISOString();
    var ids = rows.map(function (e) { return e.id; });
    return Promise.resolve({ total: ids.length, ids: ids.slice(0, 500), truncated: ids.length > 500, asOf: asOf });
  };
  ST.ackSelected = function (filter, ids) {
    var scope = Object.assign({}, filter, { unacked: true }), acknowledged = 0;
    state.events.forEach(function (e) { if (ids.indexOf(e.id) >= 0 && eventMatches(e, scope)) { state.acked[e.id] = 1; acknowledged++; } });
    persist(); ST.recomputeEvents(); ST.emit('data');
    return Promise.resolve({ acknowledged: acknowledged, requested: ids.length });
  };

  /* ---------- Formatting ---------- */
  var F = /** @type {any} */ (ST.fmt = {});
  function tz() { var t = state.settings.timezone; return t === 'browser' ? undefined : t; }
  F.date = function (ts, kind) {
    if (ts == null) return '—';
    return ST.i18n.localize(ts, { type: 'date', kind: kind, timeZone: tz(), hour12: state.settings.hour12 });
  };
  var partsFmt = {};
  F.parts = function (ts) {
    var k = state.settings.timezone;
    var f = partsFmt[k] || (partsFmt[k] = new Intl.DateTimeFormat('en-US', { timeZone: tz(), hour: 'numeric', hourCycle: 'h23', weekday: 'short', year: 'numeric', month: '2-digit', day: '2-digit' }));
    var o = {}; f.formatToParts(ts).forEach(function (p) { o[p.type] = p.value; });
    var wd = { Mon: 0, Tue: 1, Wed: 2, Thu: 3, Fri: 4, Sat: 5, Sun: 6 }[o.weekday];
    return { hour: +o.hour % 24, wd: wd, key: o.year + '-' + o.month + '-' + o.day };
  };
  F.rel = function (ts) {
    if (ts == null) return '—';
    var s = Math.round((Date.now() - ts) / 1000);
    if (s < 0) { s = -s; return tr('in {duration}', { duration: F.dur(s * 1000) }); }
    if (s < 45) return tr('just now');
    if (s < 3600) return tr('{count} min ago', { count: Math.round(s / 60) });
    if (s < 86400) return tr('{count} h ago', { count: Math.round(s / 3600) });
    return tr('{count} d ago', { count: Math.round(s / 86400) });
  };
  F.dur = function (ms) {
    var s = Math.round(ms / 1000);
    if (s < 60) return tr('{count}s', { count: s });
    if (s < 3600) {
      var minutes = Math.floor(s / 60), seconds = s % 60;
      return seconds ? tr('{minutes}m {seconds}s', { minutes: minutes, seconds: seconds }) : tr('{minutes}m ', { minutes: minutes });
    }
    if (s < 86400) return tr('{hours}h {minutes}m', { hours: Math.floor(s / 3600), minutes: Math.floor((s % 3600) / 60) });
    return tr('{days}d {hours}h', { days: Math.floor(s / 86400), hours: Math.floor((s % 86400) / 3600) });
  };
  F.num = function (v, d) { return ST.i18n.localize(v, { type: 'number', minimumFractionDigits: d == null ? 0 : d, maximumFractionDigits: d == null ? 0 : d }); };
  F.count = function (v) { return ST.i18n.lang() === 'vi' ? F.num(v) : String(v); };
  F.speedParts = function (mbps) {
    if (mbps == null) return { v: '—', u: '' };
    var u = state.settings.units, d = state.settings.decimals;
    var whole = function (x) { return Math.abs(x - Math.round(x)) < 1e-9; };
    if (u === 'MBps') return { v: F.num(mbps / 8, whole(mbps / 8) ? 0 : d), u: 'MB/s' };
    if (u === 'Gbps' || (u === 'auto' && mbps >= 1000)) return { v: F.num(mbps / 1000, whole(mbps / 1000) ? 0 : 2), u: 'Gbps' };
    return { v: F.num(mbps, whole(mbps) ? 0 : d), u: 'Mbps' };
  };
  F.axisSpeed = function (mbps) {
    var u = state.settings.units;
    if (u === 'MBps') return F.num(mbps / 8, mbps / 8 >= 100 ? 0 : 1);
    if (u === 'Gbps') return F.num(mbps / 1000, 1);
    if (mbps >= 1000) return F.num(mbps / 1000, mbps % 1000 ? 1 : 0) + 'G';
    return F.num(mbps, 0);
  };
  F.axisUnit = function () { var u = ST.settings().units; return u === 'MBps' ? 'MB/s' : u === 'Gbps' ? 'Gbps' : u === 'Mbps' ? 'Mbps' : tr('Mbps (G = Gbps)'); };
  F.speed = function (mbps) { var p = F.speedParts(mbps); return mbps == null ? '—' : p.v + ' ' + p.u; };
  F.ms = function (v) { return v == null ? '—' : F.num(v, 1) + ' ms'; };
  F.pct = function (v, d) { return v == null ? '—' : F.num(v, d == null ? 0 : d) + '%'; };
  F.bytes = function (b) { if (b == null || !Number.isFinite(b) || b < 0) return '—'; var u = ['B', 'KB', 'MB', 'GB']; var i = 0; while (b >= 1024 && i < 3) { b /= 1024; i++; } return F.num(b, i ? 1 : 0) + ' ' + u[i]; };
  F.bytesTotal = function (down, up) { return down == null || up == null ? null : down + up; };
  F.metric = function (m, v) {
    if (v == null) return '—';
    var info = ST.metrics[m]; if (!info) return F.num(v, 1);
    return info.unit === 'speed' ? F.speed(v) : info.unit === 'ms' ? F.ms(v) : F.num(v, 1) + '%';
  };

  /* ---------- Running a test (simulated) ---------- */
  ST.runTest = function (nodeId, onProgress) {
    var node = ST.node(nodeId);
    return new Promise(function (resolve) {
      var byId = {}; state.nodes.forEach(function (n) { byId[n.id] = n; });
      var now = Date.now(), slot = Math.floor(now / ST.util.SLOT);
      var rnd = ST.util.rng(nodeId + ':manual:' + now);
      var res = ST.genSample(node, now, rnd, -1, byId, slot);
      if (res.status === 'failed' && rnd() < 0.8) { res.status = 'ok'; res = ST.genSample(Object.assign({}, node), now, function () { return 0.5 + (rnd() - .5) * .3; }, -1, byId, slot); }
      res.id = 'rm_' + now + '_' + nodeId; res.manual = true;
      var srv = ST.server(res.serverId);
      var phases = [
        { name: tr('Finding the best server'), ms: 900 },
        { name: tr('Measuring latency'), ms: 1100, value: res.ping, unit: 'ms' },
        { name: tr('Testing download'), ms: 3200, value: res.down, unit: 'speed' },
        { name: tr('Testing upload'), ms: 2800, value: res.up, unit: 'speed' },
        { name: tr('Saving result'), ms: 500 }
      ];
      var total = phases.reduce(function (a, p) { return a + p.ms; }, 0), elapsed = 0, i = 0;
      (function step() {
        if (i >= phases.length) {
          state.extra.push(res); state.results.push(res); state.results.sort(function (a, b) { return a.ts - b.ts; });
          reindex(); ST.recomputeEvents(); persist(); ST.emit('data'); resolve(res); return;
        }
        var p = phases[i], t0 = Date.now();
        (function tick() {
          var f = Math.min(1, (Date.now() - t0) / p.ms);
          var val = p.value != null ? p.value * (p.unit === 'ms' ? (1.8 - .8 * f) : (0.35 + 0.65 * f) * (1 + (Math.random() - .5) * .08)) : null;
          if (onProgress) onProgress({ phase: p.name, index: i, count: phases.length, value: val, unit: p.unit, pct: (elapsed + p.ms * f) / total * 100, server: srv });
          if (f < 1 && document.body) setTimeout(tick, 90); else { elapsed += p.ms; i++; step(); }
        })();
      })();
    });
  };

  ST.csv = function (rows) {
    var head = ['time', 'node', 'status', 'download_mbps', 'upload_mbps', 'ping_ms', 'jitter_ms', 'packet_loss_pct', 'bytes_down', 'bytes_up', 'bytes_total', 'loaded_latency_down_ms', 'loaded_latency_up_ms', 'server', 'public_ip', 'error', 'failure_class', 'engine'];
    var esc = function (v) { v = v == null ? '' : String(v); return /[",\n]/.test(v) ? '"' + v.replace(/"/g, '""') + '"' : v; };
    return [head.join(',')].concat(rows.map(function (r) {
      var n = ST.node(r.nodeId), s = ST.server(r.serverId);
      return [new Date(r.ts).toISOString(), n ? n.name + ' ' + n.label : r.nodeId, r.status, r.down, r.up, r.ping, r.jitter, r.loss, r.bytesDown, r.bytesUp, F.bytesTotal(r.bytesDown, r.bytesUp), r.dLat, r.uLat, s.name + ' - ' + s.city, r.ip, r.error, r.failureClass || 'other', r.engine || 'ookla'].map(esc).join(',');
    })).join('\n');
  };

  /* API-backed snapshot; reads retain the preview API for existing page renderers.
     Server-specific page queries and workflows are composed by JOOST-38/39/40/41. */
  function initRemote() {
    state.rules = []; state.extra = [];
    state.settings.geoKey = ''; state.settings.enrollToken = '';
    state.settings.centerUrl = location.origin;
    state.settings.notify = { email: { on: false, to: '' }, telegram: { on: false, to: '' },
      slack: { on: false, to: '' }, webhook: { on: false, to: '' } };
    ST.servers = [];
    var geos = {}, addresses = [], changes = [], schedules = { rules: {}, nodes: [], clashes: [] }, controller, revision = 0, ispPlans = {};
    var activeHistory = [];
    var alertOpen = 0, alertBadge = 0;
    var API = ST.api;
    // Real attention counts come from the summary. Demo keeps the calculations above.
    ST.openEventCount = function () { return alertBadge; };
    ST.openAlertTotal = function () { return alertOpen; };
    ST.remote = { status: 'idle', error: null };
    ST.geo = function (ip) { return geos[ip] || null; };
    ST.recomputeEvents = function () {}; // Events are evaluated by the center.
    ST.ipHistory = function (id) {
      return { ips: addresses.filter(function (a) { return a.nodeId === id; }),
        changes: changes.filter(function (c) { return c.nodeId === id; }) };
    };
    function timestamp(value) { return value == null ? null : Date.parse(value); }
    function result(r) { return Object.assign({}, r, { ts: timestamp(r.ts) }); }
    function readSettings(options) {
      var languageRead = ST.i18n.beginLanguageRead();
      return API.request('/api/settings', options).then(function (settings) {
        if (ST.i18n.applyLanguageRead(settings.data.language, languageRead)) {
          state.settings.language = settings.data.language;
          ST.emit('settings');
        }
        return settings;
      });
    }
    function remember(r) {
      if (r.server && !ST.servers.some(function (s) { return s.id === r.server.id; })) ST.servers.push(r.server);
      if (r.geo) geos[r.ip] = r.geo;
    }
    // The summary contract is {events, openCount, badgeCount}. Counts are totals, not the length of the six events.
    function readAlertSummary(response) {
      var data = response && response.data;
      if (!data || !Array.isArray(data.events) || !Number.isInteger(data.openCount) || data.openCount < 0 ||
          !Number.isInteger(data.badgeCount) || data.badgeCount < 0) {
        throw new Error(tr('The command center returned an invalid response. Please retry.'));
      }
      return data;
    }
    // Copies of the active load only. cancelLoad drops the exposed generation; a newer ST.load replaces the list.
    ST.loadDiagnostics = function () {
      return activeHistory.map(function (record) {
        return { operation: record.operation, id: record.id, status: record.status, reason: record.reason };
      });
    };
    ST.cancelLoad = function () {
      revision++;
      if (controller) controller.abort();
      activeHistory = [];
      ST.remote.status = 'idle';
    };
    ST.load = async function () {
      ST.cancelLoad();
      var current = revision;
      var loadController = new AbortController();
      var signal = loadController.signal;
      controller = loadController;
      var history = [];
      activeHistory = history;
      function diagnose(operation) {
        return function (outcome) {
          if (current !== revision || history.length >= 32 || !outcome) return;
          var id = typeof outcome.id === 'string' ? outcome.id : '';
          var reason = typeof outcome.reason === 'string' ? outcome.reason : '';
          if (!id || !reason) return;
          history.push({ operation: operation, id: id, status: typeof outcome.status === 'number' ? outcome.status : null, reason: reason });
        };
      }
      function call(operation) {
        return { signal: signal, operation: operation, diagnose: diagnose(operation) };
      }
      ST.remote = { status: 'loading', error: null };
      ST.emit('remote');
      try {
        var session = await API.session(call('Session'));
        if (current !== revision) return;
        if (!session.data.user) { API.signIn(); throw new Error(tr('Sign in to view your nodes.')); }
        ST.session.apply(session.data.user);
        var settings = await readSettings(call('Settings'));
        if (current !== revision) return;
        var range = settings.data.range;
        var snapshot = await Promise.all([
          API.list('/api/nodes', call('Nodes')),
          API.list('/api/results?range=' + encodeURIComponent(range) + ST.engineQuery(), call('Results')),
          API.list('/api/alerts/rules', call('Rules')),
          // Bounded bootstrap. Activity pages the whole history itself. The results read keeps the statistics range.
          API.request('/api/alerts/summary', call('Summary')),
          API.request('/api/isps?range=' + encodeURIComponent(range) + ST.engineQuery(), call('ISPs')),
          API.list('/api/ip/addresses', call('Addresses')),
          API.list('/api/ip/history', call('History')),
          API.request('/api/schedules', call('Schedules'))
        ]);
        if (current !== revision) return;
        var plans = await loadPlans(snapshot[0], { signal: signal });
        if (current !== revision) return;
        var summary = readAlertSummary(snapshot[3]);
        geos = {}; ST.servers = [];
        var loadedSettings = Object.assign({}, state.settings, settings.data, { geoKey: '', enrollToken: '' });
        loadedSettings.language = state.settings.language;
        state.settings = loadedSettings;
        state.nodes = snapshot[0].map(function (n) {
          if (n.geo && n.currentIp) geos[n.currentIp] = n.geo;
          return Object.assign({}, n, { agent: String(n.agent || '').replace(/^speedtest-agent\//, ''), createdAt: timestamp(n.createdAt), lastSeen: timestamp(n.lastSeen),
            latest: n.latest && result(n.latest), latestGood: n.latestGood && result(n.latestGood) });
        });
        ispPlans = plans;
        state.results = snapshot[1].map(result).sort(function (a, b) { return a.ts - b.ts; });
        state.results.forEach(remember);
        state.rules = snapshot[2];
        state.events = summary.events.map(function (e) { return Object.assign({}, e, { ts: timestamp(e.ts), resolvedAt: timestamp(e.resolvedAt) }); });
        alertOpen = summary.openCount;
        alertBadge = summary.badgeCount;
        state.isps = snapshot[4].data;
        addresses = snapshot[5].map(function (a) {
          if (a.geo) geos[a.ip] = a.geo;
          return Object.assign({}, a, { first: timestamp(a.first), last: timestamp(a.last) });
        });
        changes = snapshot[6].map(function (c) { return Object.assign({}, c, { ts: timestamp(c.ts) }); });
        schedules = snapshot[7].data;
        reindex();
        ST.remote = { status: 'ready', error: null };
        ST.emit('settings');
      } catch (error) {
        if (current !== revision) return;
        loadController.abort();
        if (current !== revision) return;
        // Promise.all already rejected with the first failure. Sibling aborts stay on this generation's history.
        ST.remote = { status: 'error', error: error };
      }
      if (current === revision) ST.emit('remote');
    };
    // These methods must never mutate a local simulation in real mode. Return
    // promises so page workflow tickets can await server confirmation.
    function mutation(path, method, body, extra) {
      return API.request(path, Object.assign({ method: method, body: body }, extra)).then(async function (response) {
        await ST.load();
        return response.data;
      });
    }
    // Read the current ETag, write with it, and try once more with a fresh one when the center says the
    // resource changed in between (for example by the owner's own previous change still being applied).
    var writeChains = {};
    function conditional(path, send, retry) {
      // retry === false: a 412 goes straight back to the caller. A reviewed replacement is never re-sent with a fresh ETag.
      function attempt(again) {
        return API.request(path).then(send).catch(function (error) {
          if (again && error && error.status === 412) return attempt(false);
          throw error;
        });
      }
      // Writes to one resource go one after the other: two quick changes (a select changed twice) must not use the
      // same ETag, which would make the second one fail with 412.
      var turn = (writeChains[path] || Promise.resolve()).catch(function () {}).then(function () { return attempt(retry !== false); });
      writeChains[path] = turn;
      return turn;
    }
    function settingsInput(response, patch) {
      var input = Object.assign({}, response.data, patch);
      delete input.geoKeyConfigured; delete input.enrollKeyConfigured;
      delete input.enrollToken;
      if (!input.geoKey) delete input.geoKey;
      input.notify = Object.assign({}, response.data.notify);
      Object.keys(input.notify).forEach(function (key) {
        input.notify[key] = Object.assign({}, input.notify[key], patch.notify && patch.notify[key]);
        delete input.notify[key].configured;
        if (input.notify[key].secret === '') delete input.notify[key].secret;
      });
      return input;
    }
    function editable(path, method, body, contentType) {
      return conditional(path, function (response) {
        return mutation(path, method, body, { ifMatch: response.etag, contentType: contentType });
      });
    }
    ST.updateNode = function (id, patch) {
      return editable('/api/nodes/' + encodeURIComponent(id), 'PATCH', patch, 'application/merge-patch+json');
    };
    ST.listISPPlans = function (id, options) {
      if (!id) return Promise.resolve([]);
      return API.request('/api/isps/' + encodeURIComponent(id) + '/plans', options).then(function (r) { return r.data; });
    };
    // Plans of each active ISP with an assigned plan, read once per snapshot. A failed read leaves that ISP without plans.
    function loadPlans(nodes, options) {
      var ids = {};
      nodes.forEach(function (n) { if (n.ispPlanId != null && n.isp && n.isp.id) ids[n.isp.id] = 1; });
      return Promise.all(Object.keys(ids).map(function (id) {
        return ST.listISPPlans(id, options).then(function (plans) { return [id, plans]; }, function () { return [id, null]; });
      })).then(function (pairs) {
        var out = {}; pairs.forEach(function (p) { if (Array.isArray(p[1])) out[p[0]] = p[1]; }); return out;
      });
    }
    // The billed plan only when the node's assigned plan is listed for its active ISP in this snapshot.
    ST.nodePlan = function (n) {
      var ispId = n && n.ispPlanId != null && n.isp && n.isp.id, plans = ispId ? ispPlans[ispId] : null;
      return (plans || []).filter(function (p) { return p.id === n.ispPlanId && (p.ispId == null || p.ispId === ispId); })[0] || null;
    };
    ST.addNode = function (node, key) { return mutation('/api/nodes', 'POST', node, { idempotencyKey: key || API.key() }); };
    ST.removeNode = function (id) {
      var path = '/api/nodes/' + encodeURIComponent(id);
      return API.request(path).then(function (response) {
        return mutation(path + '?confirm=true', 'DELETE', undefined, { ifMatch: response.etag });
      });
    };
    // A rule is changed or deleted only as the user saw it. A fresh read, including the re-read after a 412, that differs
    // in any field is a conflict, so a retry never lands on a new scope.
    function sameRule(seen, current) {
      return Object.keys(Object.assign({}, seen, current)).every(function (key) {
        return JSON.stringify(seen[key]) === JSON.stringify(current[key]);
      });
    }
    function conflict() { return Object.assign(new Error(), { status: 409 }); }
    function replaceRule(id, build) {
      var path = '/api/alerts/rules/' + encodeURIComponent(id);
      return conditional(path, function (response) {
        var input = build(response.data);
        delete input.id;
        return mutation(path, 'PUT', input, { ifMatch: response.etag });
      });
    }
    ST.setRuleEnabled = function (rule, enabled) {
      return replaceRule(rule.id, function (current) {
        // Only the switch itself may differ from what the user saw; anything else is a conflict, never an overlay.
        if (!sameRule(Object.assign({}, rule, { enabled: current.enabled }), current)) throw conflict();
        return Object.assign({}, current, { enabled: enabled });
      });
    };
    ST.saveRule = function (rule, original) {
      var input = structuredClone(rule);
      if (rule.id) return replaceRule(rule.id, function (current) {
        // A new ETag only protects the interval since the GET, not the time spent in the editor.
        if (original && !sameRule(original, current)) throw conflict();
        return input;
      });
      delete input.id;
      return mutation('/api/alerts/rules', 'POST', input, { idempotencyKey: API.key() });
    };
    // Given the rule as shown, delete it only if it is unchanged. A bare ID keeps the previous unchecked call working.
    ST.deleteRule = function (rule) {
      var seen = typeof rule === 'object' ? rule : null;
      var path = '/api/alerts/rules/' + encodeURIComponent(seen ? seen.id : rule);
      return conditional(path, function (response) {
        if (seen && !sameRule(seen, response.data)) throw conflict();
        return mutation(path, 'DELETE', undefined, { ifMatch: response.etag });
      });
    };
    ST.ack = function (id, on) {
      var path = '/api/alerts/events/' + encodeURIComponent(id);
      return conditional(path, function (response) {
        return mutation(path + '/ack', 'PUT', { acked: on !== false }, { ifMatch: response.etag });
      });
    };
    ST.ackAll = function () { return mutation('/api/alerts/acknowledgements', 'POST', undefined, { idempotencyKey: API.key() }); };
    // Activity reads the whole history page by page, independent of the dashboard range. The browser clock never bounds
    // it: a later page continues after the cursor (the raw ts and ID of the last alert shown) and the center's clock
    // bounds the rest, so clock skew cannot hide alerts or shift pages.
    ST.listEvents = function (filter, page, size, options) {
      var query = new URLSearchParams({ state: 'all', page: String(page), size: String(size) });
      if (filter.asOf) query.set('asOf', filter.asOf);
      if (filter.cursor) { query.set('cursorTs', filter.cursor.ts); query.set('cursorId', filter.cursor.id); }
      if (filter.severity) query.set('severity', filter.severity);
      if (filter.node) query.set('node', filter.node);
      if (filter.isp) query.set('isp', filter.isp);
      if (filter.ongoing != null) query.set('ongoing', String(filter.ongoing));
      if (filter.unacked != null) query.set('unacked', String(filter.unacked));
      return API.request('/api/alerts/events?' + query.toString(), options).then(function (response) {
        var pagination = response.meta && response.meta.pagination;
        if (!Array.isArray(response.data) || !pagination || pagination.current_page !== page || !Number.isInteger(pagination.total) || pagination.total < 0 ||
            !Number.isInteger(pagination.last_page) || pagination.last_page < 1) {
          throw new Error(tr('Invalid alert history pagination returned by the command center. Retry.'));
        }
        var last = response.data[response.data.length - 1];
        return { items: response.data.map(function (e) { return Object.assign({}, e, { ts: timestamp(e.ts), resolvedAt: timestamp(e.resolvedAt) }); }),
          total: pagination.total, lastPage: pagination.last_page, next: last ? { ts: last.ts, id: last.id } : null,
          // The snapshot this read was bounded by: the caller's asOf, or null when the read is unbounded.
          asOf: filter.asOf || null };
      });
    };
    function ackSelection(filter, extra) {
      var body = {};
      if (filter.severity) body.severity = filter.severity;
      if (filter.node) body.node = filter.node;
      if (filter.isp) body.isp = filter.isp;
      if (filter.ongoing != null) body.ongoing = filter.ongoing;
      if (filter.asOf) body.asOf = filter.asOf;
      return Object.assign(body, extra);
    }
    var MAX_PREVIEW_IDS = 500;
    var UUID_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
    // Identity of a preview ID: 7 and '7' are the same alert, and UUIDs compare case-insensitively. '' means invalid.
    function previewIdKey(id) {
      if (typeof id === 'string') return id.trim() && (UUID_ID.test(id) ? id.toLowerCase() : id);
      return Number.isSafeInteger(id) && id >= 0 ? String(id) : '';
    }
    function validPreviewIds(ids) {
      var seen = new Set();
      return ids.length <= MAX_PREVIEW_IDS && ids.every(function (id) {
        var key = previewIdKey(id);
        if (!key || seen.has(key)) return false;
        seen.add(key);
        return true;
      });
    }
    function validPreview(data) {
      if (!data || !Number.isInteger(data.total) || data.total < 0 || !Array.isArray(data.ids) || data.ids.length > data.total) return false;
      // A non-empty match must list at least one ID, and an empty one none, so the UI never claims zero or overcounts.
      if ((data.ids.length === 0) !== (data.total === 0) || !validPreviewIds(data.ids)) return false;
      if (!data.ids.every(function (id) { return typeof id === 'string' || Number.isInteger(id); })) return false;
      if (typeof data.asOf !== 'string' || isNaN(Date.parse(data.asOf))) return false;
      return data.truncated == null || data.truncated === (data.ids.length < data.total);
    }
    // A preview changes nothing, so it has its own route without an idempotency key; the body keeps {preview: true}.
    ST.previewAck = function (filter, options) {
      var request = Object.assign({ method: 'POST', body: ackSelection(filter, { preview: true }) }, options && options.signal ? { signal: options.signal } : {});
      return API.request('/api/alerts/acknowledgements/preview', request).then(function (response) {
        var data = response && response.data;
        if (!validPreview(data)) throw new Error(tr('The command center returned an invalid response. Please retry.'));
        return { total: data.total, ids: data.ids.slice(), truncated: data.ids.length < data.total, asOf: data.asOf };
      });
    };
    // Only the confirmed IDs, with the preview's filter and asOf. acknowledged is null when the center did not report a
    // valid count; callers must not assume one. ackAll stays only for legacy acknowledge-everything requests.
    ST.ackSelected = function (filter, ids) {
      return mutation('/api/alerts/acknowledgements/selection', 'POST', ackSelection(filter, { ids: ids }), { idempotencyKey: API.key() }).then(function (result) {
        var data = result && typeof result === 'object' && 'data' in result ? result.data : result;
        var done = data && Number.isInteger(data.acknowledged) && data.acknowledged >= 0 && data.acknowledged <= ids.length ? data.acknowledged : null;
        return { acknowledged: done, requested: ids.length };
      });
    };
    ST.setSettings = function (patch) {
      return conditional('/api/settings', function (response) {
        return mutation('/api/settings', 'PUT', settingsInput(response, patch), { ifMatch: response.etag });
      });
    };
    ST.saveLanguage = function (language) {
      return ST.i18n.saveLanguage(language, function (requested) {
        return conditional('/api/settings', function (response) {
          return API.request('/api/settings', { method: 'PUT', body: settingsInput(response, { language: requested }), ifMatch: response.etag })
            .then(function (saved) { return saved.data; });
        });
      }, function () {
        return readSettings().then(function (settings) { return settings.data; });
      }, function (savedLanguage) {
        state.settings.language = savedLanguage;
        ST.emit('settings');
      });
    };
    // Schedules are computed by the center: next runs, data usage and clashes come from /api/schedules.
    ST.scheduleInfo = function () { return schedules; };
    ST.engineSchedules = function (node) {
      return schedules.nodes.filter(function (x) { return x.nodeId === node.id; }).map(function (x) { return Object.assign({ engine: x.engine || 'ookla' }, x.config); });
    };
    ST.engineScheduleSnapshot = function (node) {
      return scheduleKey(node.primaryEngine, schedules.nodes.filter(function (x) { return x.nodeId === node.id; }));
    };
    ST.reviewNodeSchedule = function (id) {
      return API.request('/api/schedules/' + encodeURIComponent(id)).then(function (response) {
        var data = response.data;
        return { config: data.config, reviewed: scheduleKey(data.engine, data.engines || [data]) };
      });
    };
    // reviewed: the snapshot the editor started from. The save is rejected when the persisted schedules differ from it.
    ST.saveEngineSchedules = function (id, engines, reviewed) {
      return ST.saveSchedule(id, { engines: engines }, reviewed).then(function (saved) {
        if (saved.engine !== ST.node(id).primaryEngine) return ST.load();
        return saved;
      });
    };
    ST.serverCatalog = function (id, engine) {
      var path = '/api/nodes/' + encodeURIComponent(id) + '/servers?engine=' + encodeURIComponent(engine);
      return API.request(path).then(function (response) { return Object.assign({}, response.data, { etag: response.etag }); });
    };
    ST.refreshServerCatalog = function (id, engine) {
      var path = '/api/nodes/' + encodeURIComponent(id) + '/servers?engine=' + encodeURIComponent(engine);
      return API.request(path, { method: 'POST' }).then(function (response) {
        return waitForServerCommand(id, response.data.id, Date.now() + 120000).then(function () { return ST.serverCatalog(id, engine); });
      });
    };
    function waitForServerCommand(id, commandId, deadline) {
      var path = '/api/nodes/' + encodeURIComponent(id) + '/commands/' + encodeURIComponent(commandId);
      return API.request(path).then(function (response) {
        var command = response.data;
        if (command.status === 'succeeded') return command;
        if (command.status === 'failed') throw new Error(command.error || tr('The agent could not retrieve its server list.'));
        if (Date.now() >= deadline) throw new Error(tr('Server discovery is still running. Retry the server list refresh.'));
        return new Promise(function (resolve) { setTimeout(resolve, 500); }).then(function () { return waitForServerCommand(id, commandId, deadline); });
      });
    }
    ST.selectServer = function (id, engine, serverId, etag) {
      var path = '/api/nodes/' + encodeURIComponent(id) + '/server-selection';
      return API.request(path, { method: 'PUT', ifMatch: etag, body: { engine: engine, serverId: serverId } }).then(function (response) {
        return ST.load().then(function () { return Object.assign({}, response.data, { etag: response.etag }); });
      });
    };
    function quietZone() {
      var zone = state.settings.timezone;
      if (zone && zone !== 'browser') return zone;
      return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
    }
    ST.timezone = quietZone;
    // Two-factor sign-in (authenticator app): status, start setup, confirm, turn off.
    ST.twoFactorStatus = function () { return API.request('/api/auth/2fa').then(function (r) { return r.data; }); };
    ST.twoFactorSetup = function (currentPassword) { return API.request('/api/auth/2fa/setup', { method: 'POST', body: { currentPassword: currentPassword } }).then(function (r) { return r.data; }); };
    ST.twoFactorEnable = function (code) { return API.request('/api/auth/2fa/enable', { method: 'POST', body: { code: code } }).then(function (r) { return r.data.recoveryCodes; }); };
    ST.twoFactorDisable = function (currentPassword, code) { return API.request('/api/auth/2fa/disable', { method: 'POST', body: { currentPassword: currentPassword, code: code } }); };
    // Changes the signed-in account's password; the center rotates this session, so the user stays signed in.
    ST.changePassword = function (currentPassword, newPassword) {
      return API.request('/api/auth/password', { method: 'POST', body: { currentPassword: currentPassword, newPassword: newPassword } });
    };
    ST.viewers = {
      list: function () { return API.list('/api/viewers'); },
      create: function (email, password) {
        return API.request('/api/viewers', { method: 'POST', body: { email: email, password: password } }).then(function (response) { return response.data; });
      },
      remove: function (id) { return API.request('/api/viewers/' + encodeURIComponent(id), { method: 'DELETE' }); }
    };
    // Canonical form of what an editor reviews: the primary engine and every engine row, including engines the editor omits.
    function scheduleKey(primary, rows) {
      return JSON.stringify({ primary: primary || 'ookla', engines: rows.map(function (x) {
        var c = x.config || {};
        return [x.engine || 'ookla', +c.interval, +(c.offset || 0), !!c.enabled];
      }).sort() });
    }
    function staleSchedule() {
      return Object.assign(new Error(tr('Schedules changed elsewhere. Reload and try again.')), { status: 412 });
    }
    // Node fields mirror the primary engine's schedule. An engine save sets them from the refreshed rows, so later
    // edits never start from the interval that was cached before the save.
    function savedNodeFields(id, input, saved) {
      /** @type {{ interval?: *, offset?: *, enabled?: boolean }} */
      var fields = {};
      var primary = (saved || {}).engine || 'ookla';
      if (input.engines) {
        var row = schedules.nodes.filter(function (x) { return x.nodeId === id && (x.engine || 'ookla') === primary; })[0];
        if (row && row.config) fields = scheduleFields(row.config);
        if (input.activate) fields.enabled = true;
        return fields;
      }
      ['interval', 'offset'].forEach(function (key) { if (Object.prototype.hasOwnProperty.call(input, key)) fields[key] = input[key]; });
      return fields;
    }
    // Schedule state is separate from the node pause state. Only an explicit activation changes both.
    function scheduleFields(config) {
      return { interval: config.interval, offset: config.offset || 0 };
    }
    // Without a refreshed list, an engine save keeps the engine rows and primary config returned by the successful PUT.
    function keepSavedEngines(id, input, saved) {
      if (!input.engines || !saved) return;
      if (Array.isArray(saved.engines)) schedules.nodes = schedules.nodes.filter(function (x) { return x.nodeId !== id; }).concat(saved.engines);
      var node = state.nodes.filter(function (item) { return item.id === id; })[0];
      if (node && saved.config) Object.assign(node, scheduleFields(saved.config));
      if (node && input.activate) node.enabled = true;
    }
    ST.saveSchedule = function (id, input, reviewed) {
      var path = '/api/schedules/' + encodeURIComponent(id);
      var checked = typeof reviewed === 'string';
      return conditional(path, function (response) {
        if (checked && scheduleKey(response.data.engine, response.data.engines || [response.data]) !== reviewed) throw staleSchedule();
        return API.request(path, { method: 'PUT', body: input, ifMatch: response.etag });
      }, !checked).then(function (saved) {
        return API.request('/api/schedules').then(function (response) {
          schedules = response.data;
          var node = state.nodes.filter(function (item) { return item.id === id; })[0];
          if (node) Object.assign(node, savedNodeFields(id, input, saved.data));
          ST.emit('data');
          return saved.data;
        }, function (error) {
          keepSavedEngines(id, input, saved.data);
          ST.remote = { status: 'error', error: error };
          ST.emit('remote');
          return saved.data;
        });
      });
    };
    ST.saveScheduleRules = function (patch) {
      return conditional('/api/schedules', function (response) {
        // Start from the rules this ETag belongs to, so a stale local copy can never overwrite newer values.
        var current = response.data.rules;
        var rules = Object.assign({ stagger: current.stagger, maxConcurrent: current.maxConcurrent,
          quietStart: current.quiet.quietStart, quietEnd: current.quiet.quietEnd }, patch);
        return mutation('/api/schedules/rules', 'PUT', { stagger: !!rules.stagger, maxConcurrent: +rules.maxConcurrent,
          quiet: { quietStart: rules.quietStart || '', quietEnd: rules.quietEnd || '', timezone: ST.timezone() } }, { ifMatch: response.etag });
      });
    };
    ST.staggerSchedules = function () {
      return conditional('/api/schedules', function (response) { return mutation('/api/schedules/stagger', 'POST', undefined, { ifMatch: response.etag }); });
    };
    ST.rotateEnrollmentKey = function () {
      // No reload here: the page shows the new key once, and a reload would redraw the page and discard it.
      return API.request('/api/settings/enrolment-key', { method: 'POST' }).then(function (response) { state.settings.enrollKeyConfigured = true; return response.data; });
    };
    // A test message is a delivery the center sends; wait until it is sent or has failed.
    ST.followNotificationTest = async function (id, signal) {
      var started = Date.now(), path = '/api/notifications/deliveries/' + encodeURIComponent(id);
      for (;;) {
        signal?.throwIfAborted();
        var d = (await API.request(path, { signal: signal })).data;
        signal?.throwIfAborted();
        if (d.status === 'sent' || d.status === 'failed' || d.status === 'uncertain') return d;
        // An attempt already failed and the center will retry: report it now instead of waiting out the poll.
        if (d.status === 'pending' && d.attempts > 0 && d.error) return { status: 'pending', error: d.error, attemptFailed: true };
        if (Date.now() - started > 30000) {
          return d.status === 'submitted' ? { status: 'submitted', error: tr('Shared service is still processing. Check Delivery history.') }
            : d.status === 'pending' ? { status: 'pending', error: tr('Delivery is still pending. Check Delivery history.') }
            : { status: 'uncertain', error: tr('no answer from the center in time') };
        }
        await new Promise(function (resolve) { setTimeout(resolve, 1000); });
      }
    };
    ST.queueTestNotification = async function (channel, id, signal) {
      signal?.throwIfAborted();
      var queued = await API.request('/api/notifications/test/' + encodeURIComponent(channel), { method: 'POST', idempotencyKey: id || API.key(), signal: signal });
      signal?.throwIfAborted();
      return queued.data.id;
    };
    ST.testNotification = async function (channel, signal) {
      return ST.followNotificationTest(await ST.queueTestNotification(channel, undefined, signal), signal);
    };
    ST.notificationEvents = function () { return API.request('/api/notifications/events').then(function (r) { return r.data; }); };
    ST.sendEventTemplateTest = async function (key, channel, signal) {
      var path = '/api/notifications/events/' + encodeURIComponent(key) + '/tests/' + encodeURIComponent(channel);
      signal?.throwIfAborted();
      var queued = await API.request(path, { method: 'POST', idempotencyKey: API.key(), signal: signal });
      signal?.throwIfAborted();
      return ST.followNotificationTest(queued.data.id, signal);
    };
    ST.updateNotificationEvent = function (key, patch) {
      return API.request('/api/notifications/events/' + encodeURIComponent(key), { method: 'PATCH', body: patch }).then(function (r) { return r.data; });
    };
    ST.notificationNodeEnabled = function (key, node) {
      var path = '/api/notifications/events/' + encodeURIComponent(key) + '/nodes/' + encodeURIComponent(node);
      return API.request(path).then(function (r) { return r.data.enabled; });
    };
    ST.setNotificationNodeEnabled = function (key, node, enabled) {
      var path = '/api/notifications/events/' + encodeURIComponent(key) + '/nodes/' + encodeURIComponent(node);
      return API.request(path, { method: 'PUT', body: { enabled: !!enabled } }).then(function (r) { return r.data; });
    };
    ST.notificationTemplate = function (key, channel) {
      return API.request('/api/notifications/templates/' + encodeURIComponent(key) + '/' + encodeURIComponent(channel)).then(function (r) { return r.data; });
    };
    ST.saveNotificationTemplate = function (key, channel, body) {
      return API.request('/api/notifications/templates/' + encodeURIComponent(key) + '/' + encodeURIComponent(channel), { method: 'PUT', body: { body: body } }).then(function (r) { return r.data; });
    };
    ST.previewNotificationTemplate = function (key, channel, body) {
      return API.request('/api/notifications/templates/' + encodeURIComponent(key) + '/' + encodeURIComponent(channel) + '/previews', { method: 'POST', body: { body: body } }).then(function (r) { return r.data; });
    };
    ST.resetNotificationTemplate = function (key, channel) {
      return API.request('/api/notifications/templates/' + encodeURIComponent(key) + '/' + encodeURIComponent(channel) + '/resets', { method: 'POST' }).then(function (r) { return r.data; });
    };
    // Follows an installation or removal job. Progress arrives as server-sent events; if the stream drops after the job has
    // ended, its final state is read instead. onEvent receives {id, message, pct, status}; the last call has a terminal status.
    ST.followInstallation = function (id, onEvent) {
      var finished = false, source;
      function finish() { finished = true; if (source) source.close(); }
      function handle(raw) {
        var event; try { event = JSON.parse(raw); } catch (e) { return; }
        onEvent(event);
        if (event.status === 'succeeded' || event.status === 'failed') finish();
      }
      source = new EventSource('/api/installations/' + encodeURIComponent(id) + '/events');
      source.addEventListener('progress', function (e) { handle(e.data); });
      source.onerror = function () {
        if (finished) return;
        API.request('/api/installations/' + encodeURIComponent(id)).then(function (reply) {
          var job = reply.data;
          if (!finished && (job.status === 'succeeded' || job.status === 'failed')) {
            onEvent({ id: 'final', status: job.status, message: job.error || (job.status === 'succeeded' ? tr('Done.') : tr('It did not finish.')), pct: 100 });
            finish();
          }
        }, function () {});
      };
      return { close: finish };
    };
    // Probes the machine (no credential is sent), then returns the fingerprint to confirm.
    ST.probeMachine = function (host, port) {
      return API.request('/api/installer/probes', { method: 'POST', idempotencyKey: API.key(), body: { host: host, port: port } }).then(function (reply) { return reply.data; });
    };
    ST.startInstallation = function (nodeId, kind, probe, ssh) {
      return API.request('/api/nodes/' + encodeURIComponent(nodeId) + '/' + kind, { method: 'POST', idempotencyKey: API.key(), body: { probeId: probe.id, fingerprint: probe.fingerprint, ssh: ssh } }).then(function (reply) { return reply.data; });
    };
    ST.updateAgent = function (id, version) {
      return mutation('/api/nodes/' + encodeURIComponent(id) + '/commands', 'POST', { type: 'update_agent', version: version }, { idempotencyKey: API.key() });
    };
    ST.queueTest = function (id, commandID) {
      return API.request('/api/nodes/' + encodeURIComponent(id) + '/run', {
        method: 'POST', idempotencyKey: commandID
      }).then(function (reply) { return reply.data; });
    };
    // The command can be followed after the initiating dialog has closed.
    ST.followTest = function (id, commandID, onProgress, signal) {
      var base = '/api/nodes/' + encodeURIComponent(id), started = Date.now();
      return new Promise(function (resolve, reject) {
        function wait(message) {
          if (Date.now() - started > 5 * 60 * 1000) {
            if (message) { reject(new Error(message)); return; }
            resolve({ status: 'failed', error: tr('The node did not answer in time. Check that it is online.') });
            return;
          }
          setTimeout(poll, 1500);
        }
        function poll() {
          if (signal && signal.aborted) { reject(new Error('Test progress observation ended')); return; }
          API.request(base + '/commands/' + encodeURIComponent(commandID), { signal: signal }).then(function (reply) {
            var command = reply.data;
            if (onProgress) onProgress({ phase: command.phase || (command.status === 'pending' ? tr('Waiting for the node to pick this up') : tr('Running the test')), pct: command.pct || 0, value: null, unit: 'speed', index: 0 });
            if (command.status === 'failed') {
              ST.load();
              resolve({ status: 'failed', error: command.error || tr('The test did not finish.') });
            } else if (command.status === 'succeeded') {
              if (!command.resultId) { wait(tr('The result has not arrived yet. Check the node page.')); return; }
              API.request('/api/results/' + encodeURIComponent(command.resultId), { signal: signal }).then(function (response) {
                ST.load(); resolve(result(response.data));
              }, function (failure) {
                if (failure.status === 404) wait(tr('The result has not arrived yet. Check the node page.'));
                else reject(failure);
              });
            } else wait();
          }, reject);
        }
        poll();
      });
    };
    ST.runTest = function (id, onProgress) {
      return ST.queueTest(id, API.key()).then(function (command) { return ST.followTest(id, command.id, onProgress); });
    };
  }

  if (ST.demo) load();
  else {
    initRemote();
    // Keep the numbers fresh without disturbing the owner: only while the tab is visible, nothing is being typed and no dialog is open.
    ST.refreshWhenIdle = function () {
      var active = document.activeElement, typing = active && /^(INPUT|TEXTAREA|SELECT)$/.test(active.tagName);
      if (document.visibilityState === 'visible' && ST.remote.status === 'ready' && !typing && !document.querySelector('.overlay, .drawer-wrap')) return ST.load();
      return null;
    };
    if (typeof setInterval === 'function') setInterval(ST.refreshWhenIdle, 60000);
  }
})();
