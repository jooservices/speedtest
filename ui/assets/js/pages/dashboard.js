/* Dashboard: fleet summary, node cards, comparison chart, recent results and alerts. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt, S = ST.stats;
  var tr = ST.i18n.t;
  var state = { metric: 'down', mode: 'abs', hidden: {} };
  var dashboardComparisons = {}, dashboardRequests = {}, dashboardRevision = 0, activeComparisonDisplay = null;

  ST.on('settings', function () { dashboardComparisons = {}; dashboardRequests = {}; dashboardRevision++; });
  window.addEventListener('hashchange', function () { dashboardRequests = {}; dashboardRevision++; activeComparisonDisplay = null; });

  function dashboardIsActive() {
    var path = (location.hash || '#/').slice(1).split('?')[0] || '/';
    return path === '/' && !ST.demo;
  }

  function rateLimitedText(cur) {
    var noEligible = cur.rateLimited > 0 && cur.count - cur.rateLimited === 0;
    var limitedKey = cur.rateLimited === 1
      ? (noEligible ? '{count} rate-limited test excluded from success rate · no eligible tests' : '{count} rate-limited test excluded from success rate')
      : (noEligible ? '{count} rate-limited tests excluded from success rate · no eligible tests' : '{count} rate-limited tests excluded from success rate');
    return tr(limitedKey, { count: F.num(cur.rateLimited || 0) });
  }

  function displayComparison(key, data, error) {
    var display = activeComparisonDisplay;
    if (!dashboardIsActive() || !display || display.key !== key) return;
    Object.keys(display.fields).forEach(function (name) {
      var field = display.fields[name];
      var nextDelta = error ? h('span', { class: 'delta flat', title: tr('Refresh the page to retry') }, tr('Comparison unavailable')) : null;
      if (!error) {
        var current = data.current[name], previous = data.previous[name];
        field.value.textContent = field.format(current);
        if (name === 'success' && field.detail) field.detail.textContent = rateLimitedText(data.current);
        nextDelta = U.deltaTag(current, previous, field.goodHigh);
      }
      field.delta.replaceWith(nextDelta);
      field.delta = nextDelta;
    });
  }

  function comparison(range) {
    if (ST.demo) return null;
    var key = range + '|' + ST.selectedEngine;
    if (dashboardComparisons[key]) return Object.assign({ key: key }, dashboardComparisons[key]);
    if (dashboardRequests[key] || ST.remote.status !== 'ready') return { key: key, pending: true };
    var revision = dashboardRevision;
    var request = {};
    dashboardRequests[key] = request;
    ST.api.request('/api/dashboard?range=' + encodeURIComponent(range) + ST.engineQuery()).then(function (response) {
      if (dashboardRequests[key] !== request || revision !== dashboardRevision || !dashboardIsActive()) return;
      delete dashboardRequests[key];
      dashboardComparisons[key] = { data: response.data };
      displayComparison(key, response.data, null);
    }, function (error) {
      if (dashboardRequests[key] !== request || revision !== dashboardRevision || !dashboardIsActive()) return;
      delete dashboardRequests[key];
      dashboardComparisons[key] = { error: error };
      displayComparison(key, null, error);
    });
    return { key: key, pending: true };
  }

  // The newer of the center's latest result and the loaded range, only for the engine on display.
  function freshest(n, snapshot, local) {
    var remote = snapshot && (snapshot.engine || 'ookla') === (ST.selectedEngine || n.primaryEngine || 'ookla') ? snapshot : null;
    return !remote ? local || null : !local || remote.ts >= local.ts ? remote : local;
  }

  // A series as a percentage of the denominator it is labelled with; null when either input is missing.
  function seriesPct(value, denominator) {
    return Number.isFinite(value) && Number.isFinite(denominator) && denominator > 0 ? value * 100 / denominator : null;
  }

  // true: an enabled floor for this node and engine is crossed (equality follows its operator); false: none is;
  // null: none applies, or one has an unclear scope, operator, value or missing input.
  function floorCrossed(n, r, metric, pct) {
    var crossed = null, unclear = false;
    ST.rules().forEach(function (rule) {
      if (!rule || !rule.enabled || rule.metric !== metric || (rule.engine && rule.engine !== (r.engine || 'ookla'))) return;
      if (rule.nodes !== 'all' && !Array.isArray(rule.nodes)) { unclear = true; return; }
      if ((rule.nodes !== 'all' && rule.nodes.indexOf(n.id) < 0) || rule.op === '>' || rule.op === '>=' || rule.op === '=') return;
      if ((rule.op !== '<' && rule.op !== '<=') || !Number.isFinite(rule.value) || rule.value <= 0 || rule.value > 100 || pct == null) { unclear = true; return; }
      crossed = crossed || (rule.op === '<' ? pct < rule.value : pct <= rule.value);
    });
    return unclear ? null : crossed;
  }

  // Billed only when the assigned plan belongs to the ISP the result was measured on and advertises this exact denominator.
  function billedSeries(n, r, expectedKey, advertisedKey) {
    var plan = r && ST.nodePlan ? ST.nodePlan(n) : null;
    return !!(plan && ST.resultISP(r) === n.isp.id && plan[advertisedKey] === n[expectedKey]);
  }

  // Each displayed series as a percentage of the denominator it is labelled with: 'plan' when billed, otherwise 'expected'.
  function readings(n, r) {
    return [['down', 'expectedDown', 'advertisedDown'], ['up', 'expectedUp', 'advertisedUp']].map(function (s) {
      return { key: s[0], pct: r ? seriesPct(r[s[0]], n[s[1]]) : null, ref: billedSeries(n, r, s[1], s[2]) ? 'plan' : 'expected' };
    });
  }

  function belowText(x) {
    if (x.key === 'down') return x.ref === 'plan' ? tr('Download below your plan') : tr('Download below expected speed');
    return x.ref === 'plan' ? tr('Upload below your plan') : tr('Upload below expected speed');
  }

  function pctText(x) {
    var values = { percent: F.num(x.pct, 0) };
    if (x.key === 'down') return x.ref === 'plan' ? tr('Download {percent}% of your plan', values) : tr('Download {percent}% of expected', values);
    return x.ref === 'plan' ? tr('Upload {percent}% of your plan', values) : tr('Upload {percent}% of expected', values);
  }

  // One chip per series whose applicable floor is crossed, naming the series and its reference; none means no claim.
  function belowChips(n, r, list) {
    return list.filter(function (x) { return floorCrossed(n, r, x.key + '_pct', x.pct) === true; })
      .map(function (x) { return U.chip(belowText(x), 'warn', 'alert'); });
  }

  // Every percentage states its series and reference; No data when neither series has one.
  function pctCaption(list) {
    var parts = list.filter(function (x) { return x.pct != null; }).map(pctText);
    return parts.length ? parts.join(' · ') : tr('No data');
  }

  // The failure time and the age of older figures are separate facts; each is stated when it applies.
  function figuresAge(last, ok) {
    var parts = [];
    if (last && last.status === 'failed') parts.push(tr('Failed {time}', { time: F.rel(last.ts) }));
    if (ok && last && (ok.id !== last.id || ok.ts !== last.ts)) parts.push(tr('Last good result, {time}', { time: F.rel(ok.ts) }));
    return parts.length ? h('div', { class: 'hint' }, parts.join(' · ')) : null;
  }

  // Paused and offline from the center override every test outcome. Shared with the Nodes list.
  function connectivityChip(n, last) {
    if (!n.enabled || n.status === 'paused') return U.chip(tr('Paused'), '', 'pause');
    if (n.status === 'offline') return U.chip(tr('Not reporting'), 'warn', 'alert');
    if (last && last.status === 'failed') return U.chip(tr('Last test failed'), 'crit', 'x');
    if (last && last.status === 'degraded') return U.chip(tr('Degraded'), 'warn', 'alert');
    return U.chip(tr('Online'), 'good', 'check');
  }
  ST.connectivityChip = connectivityChip;
  // Shared with the Nodes list so both show the same latest test for the selected engine.
  ST.freshestResult = freshest;

  ST.sevInfo = function (sev) {
    return { crit: { cls: 'crit', icon: 'alert', label: tr('Critical') }, warn: { cls: 'warn', icon: 'alert', label: tr('Warning') }, info: { cls: 'info', icon: 'info', label: tr('Info') } }[sev] || { cls: 'info', icon: 'info', label: sev };
  };

  ST.pages.dashboard = function (root) {
    var s = ST.settings(), P = ST.ranges[s.range], now = Date.now(), from = now - P, prevFrom = now - 2 * P;
    var nodes = ST.nodes();
    root.appendChild(ST.engineSelector());
    root.appendChild(U.pageHead(tr('Dashboard'), tr('How every connection is performing — {range}.', { range: ST.rangeLabels[s.range].toLowerCase() })));

    if (!nodes.length) {
      root.appendChild(U.card(null, null, U.empty(tr('No nodes yet'), tr('Add your first node to start measuring a connection.'), ST.can.write() ? h('a', { class: 'btn primary', href: '#/nodes' }, tr('Add a node')) : null)));
      return;
    }

    /* ---- fleet tiles ---- */
    function fleet(a, b) {
      var sums = nodes.map(function (n) { return S.nodeSummary(n.id, a, b); });
      var pcts = sums.map(function (x) { return x.downPct; }).filter(function (v) { return v != null; });
      var upc = sums.map(function (x) { return x.upPct; }).filter(function (v) { return v != null; });
      var allOk = S.sum(sums.map(function (x) { return x.ok; })), allN = S.sum(sums.map(function (x) { return x.count; }));
      var rateLimited = S.sum(sums.map(function (x) { return x.rateLimited || 0; }));
      var eligible = allN - rateLimited;
      var pings = ST.results({ from: a, to: b, status: 'ok' }).map(function (r) { return r.ping; });
      var ips = S.sum(nodes.map(function (n) { return ST.ipHistory(n.id).changes.filter(function (c) { return c.ts >= a && c.ts <= b && !(n.ipModel && n.ipModel.kind === 'mix'); }).length; }));
      return { down: S.mean(pcts), up: S.mean(upc), ping: S.summary(pings).median, success: eligible ? allOk / eligible * 100 : null, rateLimited: rateLimited, ips: ips, count: allN };
    }
    var cur = fleet(from, now), prev = fleet(prevFrom, from), comparisonState = comparison(s.range);
    if (comparisonState && comparisonState.data) {
      cur = comparisonState.data.current;
      prev = comparisonState.data.previous;
    }
    function delta(value, previous, goodHigh) {
      if (comparisonState && comparisonState.pending) return h('span', { class: 'delta flat', role: 'status' }, tr('Loading comparison…'));
      if (comparisonState && comparisonState.error) return h('span', { class: 'delta flat', title: tr('Refresh the page to retry') }, tr('Comparison unavailable'));
      return U.deltaTag(value, previous, goodHigh);
    }
    var tiles = h('div', { class: 'grid cols-5 mb' });
    var comparisonDisplay = { key: comparisonState && comparisonState.key, fields: {} };
    activeComparisonDisplay = comparisonDisplay;
    function tile(label, icon, value, unit, delta, hint, field, format, goodHigh, detail) {
      var valueText = h('span', null, value), deltaContent = delta || h('span', { class: 'delta flat' }, ' ');
      var deltaValue = deltaContent.classList && deltaContent.classList.contains('delta') ? deltaContent : deltaContent.querySelector('.delta');
      var detailElement = detail ? h('div', { class: 'stat-hint' }, detail) : null;
      if (field && comparisonDisplay.key) comparisonDisplay.fields[field] = { value: valueText, delta: deltaValue, format: format, goodHigh: goodHigh, detail: detailElement };
      return h('div', { class: 'card stat', title: hint }, h('div', { class: 'stat-label' }, U.icon(icon, 15), label),
        h('div', { class: 'stat-value tabnum' }, valueText, unit ? h('small', null, unit) : null), h('div', { style: 'margin-top:2px' }, deltaContent),
        detailElement);
    }
    tiles.appendChild(tile(tr('Download vs. expected'), 'down', cur.down == null ? '—' : F.num(cur.down, 0), '%', delta(cur.down, prev.down, true), tr('Average of each node’s download compared with the speed you expect from it'), 'down', function (v) { return v == null ? '—' : F.num(v, 0); }, true));
    tiles.appendChild(tile(tr('Upload vs. expected'), 'up', cur.up == null ? '—' : F.num(cur.up, 0), '%', delta(cur.up, prev.up, true), tr('Average of each node’s upload compared with the speed you expect from it'), 'up', function (v) { return v == null ? '—' : F.num(v, 0); }, true));
    tiles.appendChild(tile(tr('Median latency'), 'activity', cur.ping == null ? '—' : F.num(cur.ping, 1), 'ms', delta(cur.ping, prev.ping, false), null, 'ping', function (v) { return v == null ? '—' : F.num(v, 1); }, false, tr('Lower is better')));
    tiles.appendChild(tile(tr('Tests succeeded'), 'check', cur.success == null ? '—' : F.num(cur.success, 1), '%', delta(cur.success, prev.success, true), tr('{count} tests in this range', { count: F.num(cur.count) }), 'success', function (v) { return v == null ? '—' : F.num(v, 1); }, true, rateLimitedText(cur)));
    tiles.appendChild(tile(tr('IP changes'), 'swap', F.count(cur.ips), cur.ips === 1 ? tr('change') : tr('changes'),
      h('span', { class: 'row wrap', style: 'gap:8px' }, delta(cur.ips, prev.ips, false), h('a', { href: '#/network', class: 'hint' }, tr('See history'))), null, 'ips', F.count, false));
    root.appendChild(tiles);
    root.appendChild(h('p', { class: 'hint' }, tr('The tiles above and each card’s Avg are for the selected period. Card speeds and percentages come from the latest successful test, its address and time from the latest test, and its sparkline from the last 24 hours.')));

    /* ---- node cards ---- */
    var cards = h('div', { class: 'grid cols-3 mb' });
    // Stable per-node keys let the app's refresh restore focus to the same card or Run button after a data redraw.
    var focusMark = function (el, key) { el.setAttribute('data-dashboard-focus', key); return el; };
    nodes.forEach(function (n) {
      var last = freshest(n, n.latest, ST.latest(n.id)), ok = freshest(n, n.latestGood, ST.latestOk(n.id)), sum = S.nodeSummary(n.id, from, now), color = ST.nodeColor(n);
      var down24 = ST.results({ nodeIds: [n.id], from: now - 24 * ST.HOUR }).map(function (r) { return r.down; });
      var geo = last ? ST.geo(last.ip) : null;
      var seriesList = readings(n, ok);
      var isCurrent = !!(ok && last && ok.id === last.id && ok.ts === last.ts) && n.enabled && n.status !== 'paused' && n.status !== 'offline';
      var statusChip = connectivityChip(n, last), speedChips = isCurrent ? belowChips(n, ok, seriesList) : [];
      var card = h('article', { class: 'card node-card', tabindex: 0, role: 'link', 'data-dashboard-focus': 'card:' + n.id, onClick: function (e) { if (e.target.closest('button')) return; location.hash = '#/nodes/' + n.id; },
        onKeydown: function (e) { if (e.key === 'Enter' && e.target === e.currentTarget) location.hash = '#/nodes/' + n.id; } },
        h('div', { class: 'node-top' },
          h('div', null, h('div', { class: 'node-name' }, U.dot(color), n.name, h('span', { style: 'font-weight:500' }, n.label)), h('div', { class: 'node-meta' }, tr('Expected {down} down · {up} up', { down: F.speed(n.expectedDown), up: F.speed(n.expectedUp) }))),
          h('div', { class: 'row wrap', style: 'gap:6px' }, statusChip, speedChips)),
        figuresAge(last, ok),
        h('div', { class: 'speeds' },
          h('div', null, h('div', { class: 'speed-big tabnum' }, F.speedParts(ok && ok.down).v, h('small', null, F.speedParts(ok && ok.down).u)), h('div', { class: 'speed-cap' }, U.icon('down', 12), tr('Download'))),
          h('div', null, h('div', { class: 'speed-big tabnum' }, F.speedParts(ok && ok.up).v, h('small', null, F.speedParts(ok && ok.up).u)), h('div', { class: 'speed-cap' }, U.icon('up', 12), tr('Upload'))),
          h('div', null, h('div', { class: 'speed-big tabnum' }, ok ? F.num(ok.ping, 0) : '—', h('small', null, 'ms')), h('div', { class: 'speed-cap' }, tr('Ping')))),
        h('div', null, U.meter(ok && ok.down, n.expectedDown, color),
          h('div', { class: 'meter-cap' }, h('span', null, pctCaption(seriesList)), h('span', null, tr('Avg {speed}', { speed: F.speed(sum.down.mean) })))),
        C_spark(down24, color),
        h('div', { class: 'node-foot' },
          h('span', { class: 'row', style: 'gap:5px;min-width:0' }, U.icon('pin', 13), h('span', { class: 'mono', style: 'overflow:hidden;text-overflow:ellipsis' }, last ? last.ip : '—'), geo ? h('span', { class: 'muted' }, geo.city) : null),
          h('span', { class: 'row', style: 'gap:6px' }, h('span', { class: 'muted' }, last ? F.rel(last.ts) : tr('never')),
            ST.can.write() ? focusMark(U.btn('', { icon: 'play', size: 'sm', title: tr('Run a test on {name}', { name: n.name }), onClick: function () { U.runTestDialog([n.id]); } }), 'run:' + n.id) : null)));
      cards.appendChild(card);
    });
    if (ST.can.write()) cards.appendChild(h('a', { class: 'card node-card', href: '#/nodes', style: 'place-items:center;align-content:center;text-align:center;color:var(--text-2);text-decoration:none;min-height:220px;border-style:dashed' },
      h('div', { class: 'ev-ico info', style: 'width:38px;height:38px;margin:0 auto 8px' }, U.icon('plus', 20)), h('b', null, tr('Add a node')), h('span', { class: 'muted' }, tr('Measure another connection'))));
    root.appendChild(cards);
    // One credit for the node-card city; the speed-test server's city is unrelated to it.
    var cityCredit = nodes.map(function (n) { var l = ST.latest(n.id); return l ? U.dbipCredit(ST.geo(l.ip), ['city']) : null; }).filter(Boolean)[0];
    if (cityCredit) root.appendChild(h('p', { class: 'hint' }, cityCredit));

    /* ---- comparison chart ---- */
    var chartHost = h('div'), sparseHost = h('div'), legendHost = h('div'), tableMode = false;
    var metricSeg = U.seg([{ value: 'down', label: tr('Download') }, { value: 'up', label: tr('Upload') }, { value: 'ping', label: tr('Latency') }, { value: 'jitter', label: tr('Jitter') }, { value: 'loss', label: tr('Loss') }], state.metric, function (v) { state.metric = v; drawChart(); modeHost.style.display = (v === 'down' || v === 'up') ? '' : 'none'; });
    var modeHost = h('div', { style: (state.metric === 'down' || state.metric === 'up') ? '' : 'display:none' }, U.seg([{ value: 'abs', label: tr('Speed') }, { value: 'pct', label: tr('% of expected') }], state.mode, function (v) { state.mode = v; drawChart(); }));
    var viewSeg = U.seg([{ value: 'chart', label: tr('Chart') }, { value: 'table', label: tr('Table') }], 'chart', function (v) { tableMode = v === 'table'; drawChart(); });
    function drawChart() {
      var m = state.metric, pctMode = state.mode === 'pct' && (m === 'down' || m === 'up');
      var series = nodes.map(function (n) {
        var pts = ST.results({ nodeIds: [n.id], from: from }).map(function (r) {
          var v = r.status === 'failed' ? null : pctMode ? S.metricValue(r, m + '_pct') : S.metricValue(r, m);
          return [r.ts, v];
        });
        return { id: n.id, name: n.name + ' · ' + n.label, color: ST.nodeColor(n), points: pts, hidden: !!state.hidden[n.id] };
      });
      U.clear(legendHost); legendHost.appendChild(U.legend(series, state.hidden, function (id) { state.hidden[id] = !state.hidden[id]; drawChart(); }));
      U.clear(sparseHost);
      U.clear(chartHost);
      if (tableMode) {
        var rows = series.filter(function (x) { return !x.hidden; }).map(function (x) {
          var v = x.points.map(function (p) { return p[1]; }).filter(function (q) { return q != null; }), sm = S.summary(v);
          return { name: x.name, color: x.color, sm: sm };
        });
        var fmt = function (v) { return v == null ? '—' : pctMode ? F.num(v, 0) + '%' : F.metric(m, v); };
        chartHost.appendChild(U.table({ columns: [
          { key: 'name', label: tr('Node'), render: function (r) { return h('span', { class: 'row' }, U.dot(r.color), r.name); } },
          { key: 'n', label: tr('Tests'), num: true, render: function (r) { return r.sm.n; } },
          { key: 'mean', label: tr('Average'), num: true, render: function (r) { return fmt(r.sm.mean); } },
          { key: 'min', label: tr('Lowest'), num: true, render: function (r) { return fmt(r.sm.min); } },
          { key: 'max', label: tr('Highest'), num: true, render: function (r) { return fmt(r.sm.max); } }], rows: rows }));
        return;
      }
      var sparse = series.filter(function (x) { return !x.hidden; }).map(function (x) {
        return { name: x.name, count: x.points.filter(function (p) { return p[1] != null; }).length };
      }).filter(function (x) { return x.count < 3; });
      if (sparse.length) sparseHost.appendChild(U.callout(tr('Not enough data yet. A {metric} trend needs at least three valid measurements. {details}.', { metric: ST.metrics[m].label.toLowerCase(), details: sparse.map(function (x) { return x.name + ': ' + x.count; }).join('; ') }), 'info', 'info'));
      var host = h('div'); chartHost.appendChild(host);
      var yfmt = pctMode ? function (v) { return F.num(v, 0) + '%'; } : (ST.metrics[m].unit === 'speed' ? F.axisSpeed : function (v) { return F.num(v, m === 'loss' ? 1 : 0); });
      ST.charts.line(host, {
        series: series, x: { type: 'time', min: from, max: now }, y: { format: yfmt, min: 0, unit: pctMode ? tr('% of expected') : (ST.metrics[m].unit === 'speed' ? F.axisUnit() : ST.metrics[m].unit === 'ms' ? 'ms' : '%') }, height: 320, label: tr('{metric} over time', { metric: ST.metrics[m].label }),
        refLines: pctMode ? [{ v: 100, label: tr('Expected'), color: 'var(--text-2)' }] : null,
        tipValue: function (sr, v) { return pctMode ? tr('{percent}% of expected', { percent: F.num(v, 1) }) : F.metric(m, v); }
      });
    }
    var chartCard = U.card(tr('Compare connections'), tr('Hover for exact values. Click a node to hide or show it. Use “% of expected” to compare nodes with different plans fairly.'), h('div', null, h('div', { class: 'row wrap between mb' }, legendHost), sparseHost, chartHost),
      [metricSeg, modeHost, viewSeg]);
    root.appendChild(chartCard);
    drawChart();

    /* ---- recent results + alerts ---- */
    var recent = ST.results({}).slice(-9).reverse();
    var resTable = U.table({
      columns: [
        { key: 'ts', label: tr('Time'), render: function (r) { return F.date(r.ts); } },
        { key: 'node', label: tr('Node'), render: function (r) { var n = ST.node(r.nodeId); return h('span', { class: 'row' }, U.dot(ST.nodeColor(n)), n.name); } },
        { key: 'down', label: tr('Down'), num: true, render: function (r) { return F.speed(r.down); } },
        { key: 'up', label: tr('Up'), num: true, render: function (r) { return F.speed(r.up); } },
        { key: 'ping', label: tr('Ping'), num: true, render: function (r) { return F.ms(r.ping); } },
        { key: 'st', label: tr('Status'), render: U.resultStatus }],
      rows: recent, onRow: function (r) { ST.openResult(r); }, rowAction: {
        column: 'ts', label: function (r) { var n = ST.node(r.nodeId); return n ? tr('Open result details for {name} at {time}', { name: n.name, time: F.date(r.ts) }) : tr('Open result details for unknown node at {time}', { time: F.date(r.ts) }); },
        onClick: function (r) { ST.openResult(r); }
      }
    });
    var evs = ST.events().filter(function (e) { return !e.acked; }).slice(0, 6);
    var evList = h('div');
    if (!evs.length) evList.appendChild(U.empty(tr('All clear'), tr('No open alerts right now.')));
    evs.forEach(function (e) {
      var si = ST.sevInfo(e.severity), n = ST.node(e.nodeId), when = F.rel(e.ts);
      var meta = n
        ? tr(e.resolvedAt ? '{name} · {time} · resolved' : '{name} · {time}', { name: n.name, time: when })
        : tr(e.resolvedAt ? ' · {time} · resolved' : ' · {time}', { time: when });
      evList.appendChild(h('div', { class: 'list-row' }, h('div', { class: 'ev-ico ' + si.cls }, U.icon(si.icon, 15)),
        h('div', { class: 'grow' }, h('div', { style: 'font-weight:600' }, e.title), h('div', { class: 'muted' }, meta)),
        ST.can.write() ? U.btn('', { icon: 'check', size: 'sm', title: tr('Acknowledge'), onClick: function () { ST.ack(e.id); U.toast(tr('Alert acknowledged')); } }) : null));
    });
    root.appendChild(h('div', { class: 'grid cols-main mt' },
      U.card(tr('Latest results'), null, h('div', { style: 'margin:-8px -18px -18px' }, resTable), [h('a', { class: 'btn sm', href: '#/history' }, tr('All results'))]),
      U.card(tr('Open alerts'), null, evList, [h('a', { class: 'btn sm', href: '#/alerts' }, tr('Manage'))])));

    // The usage ledger stays on the dashboard, after the comparison chart and latest results.
    ST.bandwidth.panel(root);
  };

  function C_spark(values, color) { return h('div', { 'aria-hidden': 'true' }, ST.charts.spark(values, color)); }

  function locationCredit(geo) {
    var link = U.dbipCredit(geo, ['city', 'country', 'isp', 'asn']);
    return link ? h('div', { class: 'hint' }, link) : null;
  }

  /* Result detail drawer, shared with the Results page. */
  ST.openResult = function (r) {
    var n = ST.node(r.nodeId), srv = r.server || ST.server(r.serverId), geo = ST.geo(r.ip);
    var usedServerID = r.serverId == null && r.server ? r.server.id : r.serverId;
    var differsFromPin = r.pinnedServerId != null && usedServerID != null && Number(r.pinnedServerId) !== Number(usedServerID);
    var json = JSON.stringify({ id: r.id, time: new Date(r.ts).toISOString(), node: n && n.name, status: r.status, download_mbps: r.down, upload_mbps: r.up, ping_ms: r.ping, jitter_ms: r.jitter, packet_loss_pct: r.loss, bytes_down: r.bytesDown, bytes_up: r.bytesUp, bytes_total: F.bytesTotal(r.bytesDown, r.bytesUp), loaded_latency_download_ms: r.dLat, loaded_latency_upload_ms: r.uLat, server: srv.name + ' - ' + srv.city, public_ip: r.ip, threads: r.threads }, null, 2);
    var body = h('div', { class: 'stack' },
      h('div', { class: 'row between' }, h('span', { class: 'row' }, U.dot(ST.nodeColor(n)), h('b', null, ST.nodeTitle(n))), U.statusChip(r.status)),
      r.status === 'failed' ? U.callout(r.error || tr('The test could not finish.'), 'crit', 'alert') : null,
      r.warnings && r.warnings.length ? U.callout(r.warnings.join(' '), 'warn', 'alert') : null,
      differsFromPin ? U.callout(tr('This result used server #{used} instead of pinned server #{pinned}.', { used: usedServerID, pinned: r.pinnedServerId }), 'warn', 'alert') : null,
      r.status !== 'failed' ? h('div', { class: 'grid cols-3' },
        h('div', { class: 'card card-pad' }, h('div', { class: 'muted' }, tr('Download')), h('div', { class: 'speed-big tabnum' }, F.speedParts(r.down).v, h('small', null, F.speedParts(r.down).u)), h('div', { class: 'hint' }, tr('{percent}% of expected', { percent: F.num(r.down / n.expectedDown * 100, 0) }))),
        h('div', { class: 'card card-pad' }, h('div', { class: 'muted' }, tr('Upload')), h('div', { class: 'speed-big tabnum' }, F.speedParts(r.up).v, h('small', null, F.speedParts(r.up).u)), h('div', { class: 'hint' }, tr('{percent}% of expected', { percent: F.num(r.up / n.expectedUp * 100, 0) }))),
        h('div', { class: 'card card-pad' }, h('div', { class: 'muted' }, tr('Ping')), h('div', { class: 'speed-big tabnum' }, F.num(r.ping, 1), h('small', null, 'ms')), h('div', { class: 'hint' }, tr('Jitter {value}', { value: F.ms(r.jitter) })))) : null,
      U.kv([
        [tr('Time'), F.date(r.ts, 'full')], [tr('Packet loss'), r.status === 'failed' ? '—' : F.num(r.loss, 1) + '%'],
        [tr('Latency under load'), r.status === 'failed' ? '—' : tr('Down {down} · Up {up}', { down: F.ms(r.dLat), up: F.ms(r.uLat) })],
        [tr('Data used'), tr('{down} down · {up} up · {total} total', { down: F.bytes(r.bytesDown), up: F.bytes(r.bytesUp), total: F.bytes(F.bytesTotal(r.bytesDown, r.bytesUp)) })], [tr('Duration'), F.num(r.duration, 0) + ' s'], [tr('Connections'), r.threads],
        [tr('Test server'), srv.name + ', ' + srv.city + ' (#' + srv.id + ')'], [tr('Public IP'), h('span', { class: 'mono' }, r.ip)],
        [tr('Location'), geo ? h('div', null, geo.city + ', ' + geo.country + ' · ' + geo.isp + ' (AS' + geo.asn + ')', locationCredit(geo)) : tr('Unknown')], [tr('Started by'), r.manual ? tr('You (manual test)') : tr('Schedule')]]),
      h('details', { class: 'raw-result' }, h('summary', { class: 'label', style: 'margin-bottom:6px;cursor:pointer' }, tr('Raw result')), U.code(json)));
    U.drawer({ title: tr('Result details'), body: body });
  };
})();
