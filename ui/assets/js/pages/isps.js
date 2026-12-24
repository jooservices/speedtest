/* ISP list, comparison and trend. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt;
  var tr = ST.i18n.t;
  var state = { selected: null, compare: [], remote: null, trendRevision: 0, trendController: null };

  function mean(a) { return a.length ? a.reduce(function (s, v) { return s + v; }, 0) / a.length : null; }
  function p95(a) {
    if (!a.length) return null;
    var s = a.slice().sort(function (x, y) { return x - y; });
    return ST.stats.pct(s, 0.95);
  }

  function ispsFromResults() {
    var map = {}, list = [];
    ST.results({ status: 'all', from: Date.now() - ST.ranges[ST.settings().range] }).forEach(function (r) {
      var g = ST.geo(r.ip);
      if (!g || !g.asn) return;
      var key = 'as' + g.asn;
      var row = map[key];
      if (!row) {
        row = map[key] = {
          id: key, asn: g.asn, name: g.isp || g.asnOrg || ('AS' + g.asn), organisation: g.asnOrg || g.isp || '',
          nodes: {}, downs: [], pings: [], ok: 0, total: 0, expected: []
        };
        list.push(row);
      }
      row.total++;
      if (r.status === 'ok' || r.status === 'degraded') {
        row.ok++;
        if (r.down != null) row.downs.push(r.down);
        if (r.ping != null) row.pings.push(r.ping);
        var n = ST.node(r.nodeId);
        if (n) {
          row.nodes[n.id] = true;
          if (n.expectedDown > 0 && r.down != null) row.expected.push(r.down / n.expectedDown * 100);
        }
      }
    });
    return list.map(function (row) {
      return {
        id: row.id, asn: row.asn, name: row.name, organisation: row.organisation,
        nodeCount: Object.keys(row.nodes).length, avgDown: mean(row.downs), p95Down: p95(row.downs),
        pctExpected: mean(row.expected), successRate: row.total ? row.ok / row.total : null, avgPing: mean(row.pings)
      };
    }).sort(function (a, b) { return (b.nodeCount - a.nodeCount) || a.name.localeCompare(b.name); });
  }

  function drawTrend(host, row) {
    state.trendRevision++;
    var revision = state.trendRevision;
    if (state.trendController) state.trendController.abort();
    state.trendController = null;
    U.clear(host);
    if (!row) {
      host.appendChild(U.empty(tr('Select an ISP'), tr('Choose a row to see its download trend for the current range.')));
      return;
    }
    function paint(points) {
      if (revision !== state.trendRevision || !host.isConnected || !state.selected || state.selected.id !== row.id) return;
      if (!points.length) {
        host.appendChild(U.empty(tr('No samples'), tr('No successful tests for this ISP in the selected range.')));
        return;
      }
      ST.charts.line(host, {
        series: [{ name: row.name, color: 'var(--accent)', points: points }],
        x: { type: 'time', min: Date.now() - ST.ranges[ST.settings().range], max: Date.now() },
        y: { min: 0, format: F.axisSpeed, unit: F.axisUnit() }, height: 220, label: tr('{name} download trend', { name: row.name })
      });
    }
    if (!ST.demo && row.id.indexOf('as') !== 0) {
      var trendPath = '/api/isps/' + encodeURIComponent(row.id) + '/trend?range=' + encodeURIComponent(ST.settings().range) + ST.engineQuery();
      state.trendController = new AbortController();
      ST.api.request(trendPath, { signal: state.trendController.signal }).then(function (res) {
        if (revision !== state.trendRevision || !host.isConnected || !state.selected || state.selected.id !== row.id) return;
        U.clear(host);
        paint((res.data || []).filter(function (p) { return p.down != null; }).map(function (p) { return [Date.parse(p.ts), p.down]; }));
      }).catch(function (err) {
        if (revision !== state.trendRevision || err.name === 'AbortError' || !host.isConnected) return;
        U.clear(host);
        host.appendChild(U.empty(tr('Could not load trend'), err.message || tr('Try again.')));
      });
      host.appendChild(h('div', { class: 'muted' }, tr('Loading trend…')));
      return;
    }
    var from = Date.now() - ST.ranges[ST.settings().range];
    var buckets = {}, order = [], hourly = ST.ranges[ST.settings().range] <= 24 * ST.HOUR;
    ST.results({ from: from, status: 'all' }).forEach(function (r) {
      var g = ST.geo(r.ip);
      if (!g || g.asn !== row.asn || r.status === 'failed' || r.down == null) return;
      var key = hourly ? Math.floor(r.ts / ST.HOUR) : F.parts(r.ts).key;
      if (!buckets[key]) { buckets[key] = { t: 0, n: 0, v: 0 }; order.push(key); }
      buckets[key].t += r.ts; buckets[key].n++; buckets[key].v += r.down;
    });
    paint(order.map(function (k) { return [buckets[k].t / buckets[k].n, buckets[k].v / buckets[k].n]; }));
  }

  function render(root, list) {
    var trendHost = h('div', { class: 'card card-pad' });
    var selectedStatus = h('div', { role: 'status', 'aria-live': 'polite', class: 'muted mb' });
    var compareHost = h('div', { class: 'card card-pad' });
    state.selected = list.filter(function (row) { return state.selected && row.id === state.selected.id; })[0] || null;
    function selectISP(row) { state.selected = row; selectedStatus.textContent = tr('Selected ISP: {name} (AS{asn})', { name: row.name, asn: row.asn }); drawTrend(trendHost, row); }
    function redrawCompare() {
      U.clear(compareHost);
      var rows = list.filter(function (r) { return state.compare.indexOf(r.id) >= 0; });
      if (rows.length < 2) {
        compareHost.appendChild(U.empty(tr('Compare ISPs'), tr('Tick at least two ISPs in the list to compare averages in this period.')));
        return;
      }
      compareHost.appendChild(U.table({
        columns: [
          { key: 'name', label: tr('ISP'), render: function (r) { return tr('{name} (AS{asn})', { name: r.name, asn: r.asn }); } },
          { key: 'nodeCount', label: tr('Nodes'), num: true },
          { key: 'avgDown', label: tr('Avg down'), num: true, render: function (r) { return F.speed(r.avgDown); } },
          { key: 'p95Down', label: tr('p95'), num: true, render: function (r) { return F.speed(r.p95Down); } },
          { key: 'pctExpected', label: tr('% expected'), num: true, render: function (r) { return r.pctExpected == null ? '—' : F.num(r.pctExpected, 0) + '%'; } },
          { key: 'successRate', label: tr('Success'), num: true, render: function (r) { return r.successRate == null ? '—' : F.num(r.successRate * 100, 0) + '%'; } },
          { key: 'avgPing', label: tr('Latency'), num: true, render: function (r) { return F.ms(r.avgPing); } }
        ],
        rows: rows
      }));
    }
    U.clear(root);
    root.appendChild(ST.engineSelector());
    var reportHeading = ST.demo ? null : h('h2', { class: 'section-title', tabindex: '-1' }, tr('Monthly report'));
    var reportJump = reportHeading && U.btn(tr('Monthly report'), { size: 'sm', onClick: function () {
      reportHeading.scrollIntoView({ block: 'start' });
      reportHeading.focus({ preventScroll: true });
    } });
    root.appendChild(U.pageHead(tr('ISPs'), tr('Providers inferred from ASN data, with speed and reliability in the selected range.'), reportJump));
    root.appendChild(h('div', { class: 'card' }, U.table({
      columns: [
        { key: 'pick', label: tr('Compare'), render: function (r) {
          var on = state.compare.indexOf(r.id) >= 0;
          return h('input', { type: 'checkbox', checked: on || null, 'aria-label': tr('Compare {name}', { name: r.name }), onChange: function (e) {
            if (e.target.checked) state.compare.push(r.id); else state.compare = state.compare.filter(function (id) { return id !== r.id; });
            redrawCompare();
          } });
        } },
        { key: 'name', label: tr('ISP'), render: function (r) { return h('button', { type: 'button', class: 'btn sm', 'aria-label': tr('Show trend for {name} (AS{asn})', { name: r.name, asn: r.asn }), 'aria-pressed': !!(state.selected && state.selected.id === r.id), onClick: function () { selectISP(r); } }, tr('{name} (AS{asn})', { name: r.name, asn: r.asn })); } },
        { key: 'nodeCount', label: tr('Nodes'), num: true },
        { key: 'avgDown', label: tr('Average'), num: true, render: function (r) { return F.speed(r.avgDown); } },
        { key: 'p95Down', label: tr('p95'), num: true, render: function (r) { return F.speed(r.p95Down); } },
        { key: 'pctExpected', label: tr('% of expected'), num: true, render: function (r) { return r.pctExpected == null ? '—' : F.num(r.pctExpected, 0) + '%'; } },
        { key: 'successRate', label: tr('Success'), num: true, render: function (r) { return r.successRate == null ? '—' : F.num(r.successRate * 100, 0) + '%'; } },
        { key: 'avgPing', label: tr('Latency'), num: true, render: function (r) { return F.ms(r.avgPing); } }
      ],
      rows: list,
      empty: U.empty(tr('No ISP data yet'), tr('Run tests so public IPs get ASN lookups; ISPs appear automatically.'))
    })));
    if (list.some(function (r) { return r.dbipCredit === true; })) root.appendChild(h('p', { class: 'muted' }, U.dbipLink()));
    root.appendChild(h('div', { class: 'grid-2', style: 'margin-top:16px' },
      h('div', null, h('h2', { class: 'section-title' }, tr('Trend')), selectedStatus, trendHost),
      h('div', null, h('h2', { class: 'section-title' }, tr('Comparison')), compareHost)));
    if (state.selected) selectedStatus.textContent = tr('Selected ISP: {name} (AS{asn})', { name: state.selected.name, asn: state.selected.asn });
    drawTrend(trendHost, state.selected);
    redrawCompare();
    if (reportHeading) root.appendChild(reportCard(reportHeading));
  }


  /* ---------- Monthly report (JOOST-79) ---------- */
  function lastMonths(count) {
    var out = [], d = new Date(), y = d.getUTCFullYear(), m = d.getUTCMonth();
    for (var i = 0; i < count; i++) {
      out.push(y + '-' + (m + 1 < 10 ? '0' : '') + (m + 1));
      m -= 1;
      if (m < 0) { m = 11; y -= 1; }
    }
    return out;
  }

  function reportColumns() {
    function reportCount(value) {
      if (value == null) return '—';
      return ST.i18n.localize(value, { type: 'number', useGrouping: ST.i18n.lang() === 'vi', maximumFractionDigits: 0 });
    }
    return [
      { key: 'isp', label: tr('ISP'), render: function (r) {
        if (r.ispId === null) return tr('Unknown ISP');
        return h('span', null, r.isp, h('span', { class: 'muted' }, tr(' AS{asn}', { asn: r.asn })));
      } },
      { key: 'node', label: tr('Node') },
      { key: 'plan', label: tr('Plan'), render: function (r) { return r.plan || '—'; } },
      { key: 'avgDownMbps', label: tr('Avg down'), num: true, render: function (r) { return F.speed(r.avgDownMbps); } },
      { key: 'p95DownMbps', label: tr('p95'), num: true, render: function (r) { return F.speed(r.p95DownMbps); } },
      { key: 'deliveredPercent', label: tr('Delivered'), num: true, render: function (r) { return r.deliveredPercent == null ? '—' : F.num(r.deliveredPercent, 0) + '%'; } },
      { key: 'worstHoursUtc', label: tr('Worst hours (UTC)'), render: function (r) { return r.worstHoursUtc.length ? r.worstHoursUtc.join(', ') : '—'; } },
      { key: 'failures', label: tr('Failures'), num: true, render: function (r) { return reportCount(r.failures); } },
      { key: 'measurementGapMinutes', label: tr('Measurement gap (min)'), num: true, render: function (r) {
        // Older centers only sent downtimeMinutes, including zero for rows without tests.
        if (r.tests === 0) return '—';
        return reportCount(r.measurementGapMinutes === undefined ? r.downtimeMinutes : r.measurementGapMinutes);
      } },
      { key: 'ipChanges', label: tr('IP changes'), num: true, render: function (r) { return reportCount(r.ipChanges); } },
      { key: 'estimatedEmptySlots', label: tr('Est. empty slots'), num: true, render: function (r) { return reportCount(r.estimatedEmptySlots); } },
      { key: 'heartbeatAlerts', label: tr('Heartbeat alerts'), num: true, render: function (r) { return reportCount(r.heartbeatAlerts); } }
    ];
  }

  function formatBoundary(value) {
    var m = /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z$/.exec(value);
    var base = m && m[1] + 'Z';
    if (!m || isNaN(new Date(base).getTime())) { return '\u2014'; }
    var text = ST.i18n.localize(base, { type: 'date', kind: 'full', timeZone: 'UTC' });
    var sep = ST.i18n.lang() === 'vi' ? ',' : '.';
    return m[2] ? text.replace(/\d{2}:\d{2}:\d{2}/, function (t) { return t + sep + m[2]; }) : text;
  }

  function reportEvidence(data) {
    var evidence = data.evidence;
    if (!evidence || !evidence.through || !Number.isInteger(evidence.capMinutes) || !Number.isInteger(evidence.confirmedOutageIntervals)) {
      return h('p', { class: 'muted' }, tr('Measurement details unavailable. A gap alone cannot confirm an outage.'));
    }
    var windowText = tr('UTC [{from}, {through}) · {engine}', {
      from: formatBoundary(data.from), through: formatBoundary(evidence.through), engine: data.engine || tr('Primary engine')
    });
    return h('div', { class: 'muted', style: 'overflow-wrap:anywhere' },
      h('p', null, tr('Availability unknown. Confirmed outage intervals: {count}.', { count: evidence.confirmedOutageIntervals }), ' ', windowText),
      h('p', null, tr('Measurement gap: failed test to next test on the same node and engine or cutoff. Cap {cap} min per failure. Round each ISP/node total to the nearest minute.', { cap: evidence.capMinutes })),
      h('p', null, tr('Speed tests and heartbeats cannot prove Internet availability. Assign gaps to the ISP at failure. Estimated empty slots and alerts add no minutes. A dash means unknown.')),
      h('p', null, tr('Heartbeat alerts apply to the node across all engines. Do not sum across engines. Use IP history at alert opening, then the recorded ISP only if history is absent.')));
  }

  /* ---------- Plan history evidence (JOOST-252) ---------- */
  // Shows API figures as sent. Missing values stay unknown and are never recomputed.
  function unknownOr(value, format) { return value == null ? tr('Unknown') : format(value); }
  function planSpeed(value) { return unknownOr(value, F.speed); }
  function planPercent(value) { return unknownOr(value, function (v) { return F.num(v, 0) + '%'; }); }
  function planBoundary(value, fallback) { return value ? formatBoundary(value) : fallback; }
  function periodEnd(p) { return planBoundary(p.effectiveTo, p.effectiveFrom ? tr('no end recorded') : tr('Unknown')); }

  function expectedSource(fromPlan) {
    if (fromPlan === true) return tr('plan default');
    if (fromPlan === false) return tr('personal target');
    return tr('source unknown');
  }

  function qualityText(quality) {
    switch (quality) {
      case 'matched': return tr('Matched the plan in effect when these tests ran.');
      case 'no_plan': return tr('No ISP plan was assigned when these tests ran.');
      case 'isp_mismatch': return tr('The assigned plan belonged to a different ISP than these tests.');
      case 'unknown_history': return tr('Plan history is unknown for these tests.');
      case 'unknown_isp': return tr('The ISP is unknown for these tests.');
      default: return tr('Unknown');
    }
  }

  function periodLines(p) {
    return [
      tr('Plan in effect (UTC): {from} to {to}. Samples (UTC): {first} to {last}.', {
        from: planBoundary(p.effectiveFrom, tr('Unknown')), to: periodEnd(p),
        first: planBoundary(p.firstSampleAt, tr('Unknown')), last: planBoundary(p.lastSampleAt, tr('Unknown'))
      }),
      tr('Assignment version {assignment} · plan version {plan}', { assignment: unknownOr(p.assignmentVersion, String), plan: unknownOr(p.planVersion, String) }),
      tr('Billed plan: {down} down / {up} up', { down: planSpeed(p.planDownMbps), up: planSpeed(p.planUpMbps) }),
      tr('Expected: {down} down ({downSource}) / {up} up ({upSource})', {
        down: planSpeed(p.expectedDownMbps), downSource: expectedSource(p.expectedDownPlanDefault),
        up: planSpeed(p.expectedUpMbps), upSource: expectedSource(p.expectedUpPlanDefault)
      }),
      tr('Tests {tests} · failed {failures} · download samples {down} · upload samples {up} · distinct servers {servers}', {
        tests: p.tests, failures: p.failures, down: p.downSamples, up: p.upSamples, servers: p.distinctServers
      }),
      tr('Download avg {avg} · p95 {p95}. Upload avg {avgUp} · p95 {p95Up}.', {
        avg: planSpeed(p.avgDownMbps), p95: planSpeed(p.p95DownMbps), avgUp: planSpeed(p.avgUpMbps), p95Up: planSpeed(p.p95UpMbps)
      }),
      tr('Delivered vs billed plan: {down} down / {up} up. Delivered vs expected: {expDown} down / {expUp} up.', {
        down: planPercent(p.planDownPercent), up: planPercent(p.planUpPercent),
        expDown: planPercent(p.expectedDownPercent), expUp: planPercent(p.expectedUpPercent)
      })
    ];
  }

  function periodItem(p, engine) {
    var item = h('li', { style: 'margin-bottom:8px' },
      h('p', null, h('strong', null, p.plan || tr('No ISP plan')), ' · ', tr('Engine'), ': ', p.engine || engine, ' · ', qualityText(p.quality)));
    periodLines(p).forEach(function (line) { item.appendChild(h('p', null, line)); });
    return item;
  }

  function needsPlan(row) {
    var periods = Array.isArray(row.planPeriods) ? row.planPeriods : [];
    return row.unmatchedPlanTests > 0 || periods.some(function (p) { return p.quality !== 'matched'; });
  }

  function plainClick(e) { return e.button === 0 && !(e.metaKey || e.ctrlKey || e.shiftKey || e.altKey); }

  // Owners get a real link (new tabs keep working); a plain click also asks the node page to open Settings once.
  function planFixAction(row) {
    if (!ST.can.write() || !row.nodeId) return h('p', null, tr('Ask the owner to assign an ISP plan in node settings.'));
    var link = h('a', { href: '#/nodes/' + row.nodeId }, tr('Assign an ISP plan in {node} settings', { node: row.node }));
    link.addEventListener('click', function (e) { if (plainClick(e) && ST.openNodePlan) ST.openNodePlan(row.nodeId); });
    return h('p', null, link, ' ', tr('Assigning a plan now applies from now on and does not change past periods.'));
  }

  function coverageText(row) {
    return tr('Plan coverage: {coverage} · tests without a matching plan: {count}', {
      coverage: row.planCoverage || tr('Unknown'),
      count: Number.isInteger(row.unmatchedPlanTests) ? row.unmatchedPlanTests : tr('Unknown')
    });
  }

  function rowPlanHistory(row, engine) {
    var title = (row.ispId === null ? tr('Unknown ISP') : row.isp) + ' · ' + row.node;
    var details = h('details', { style: 'margin-top:8px' }, h('summary', null, title + ' · ' + coverageText(row)));
    if (!Array.isArray(row.planPeriods)) {
      details.appendChild(h('p', { class: 'muted' }, tr('Plan history unavailable for this row. Per-period percentages are unknown.')));
      return details;
    }
    var list = h('ul', { style: 'padding-left:16px' });
    row.planPeriods.forEach(function (p) { list.appendChild(periodItem(p, engine)); });
    details.appendChild(list);
    if (needsPlan(row)) {
      details.appendChild(h('p', null, tr('Some tests have no matching plan, so their plan percentages are unknown.')));
      details.appendChild(planFixAction(row));
    }
    return details;
  }

  function planHistoryNote(data) {
    if (!data.planHistory) return tr('This report has no plan history. Per-period percentages are unknown.');
    return tr('Plan history: {mode}. Time zone: {timezone}. Each period uses the plan in effect when its tests ran; later plan changes do not rewrite past periods. ISP and node totals above are not split by period.', {
      mode: data.planHistory, timezone: data.timezone || 'UTC'
    });
  }

  function planHistorySection(data) {
    var engine = data.engine || tr('Primary engine');
    var section = h('section', { style: 'margin-top:12px;overflow-wrap:anywhere' },
      h('h3', null, tr('Plan history evidence')),
      h('p', { class: 'muted' }, planHistoryNote(data)));
    var legacy = !data.planHistory && !data.rows.some(function (row) { return Array.isArray(row.planPeriods); });
    if (legacy) return section;
    data.rows.forEach(function (row) { section.appendChild(rowPlanHistory(row, engine)); });
    return section;
  }

  function reportCard(heading) {
    var months = lastMonths(12), month = months[1], host = h('div', { 'data-report-preview': '' });
    var csv = h('a', { class: 'btn', download: '', 'data-report-download': 'csv' }, tr('Download CSV'));
    var pdf = h('a', { class: 'btn', download: '', 'data-report-download': 'pdf' }, tr('Download PDF'));
    var evidenceCsv = h('a', { class: 'btn', download: '', 'data-report-download': 'evidence.csv' }, tr('Download evidence CSV (shareable)'));
    var periodsCsv = ST.can.write() ? h('a', { class: 'btn', download: '', 'data-report-download': 'periods.csv' }, tr('Download plan periods CSV (private)')) : null;
    var requestGeneration = 0, controller = null;
    function path(format) { return '/api/reports/monthly?month=' + encodeURIComponent(month) + '&format=' + format + ST.engineQuery(); }
    function load() {
      var generation = ++requestGeneration;
      if (controller) controller.abort();
      controller = new AbortController();
      csv.setAttribute('href', path('csv'));
      pdf.setAttribute('href', path('pdf'));
      evidenceCsv.removeAttribute('href');
      evidenceCsv.style.display = 'none';
      if (periodsCsv) { periodsCsv.removeAttribute('href'); periodsCsv.style.display = 'none'; }
      U.clear(host);
      host.appendChild(h('div', { class: 'muted' }, tr('Loading report…')));
      ST.api.request(path('json'), { signal: controller.signal }).then(function (res) {
        if (generation !== requestGeneration) return;
        var data = res.data || { rows: [] };
        if (data.evidence) { evidenceCsv.setAttribute('href', path('evidence.csv')); evidenceCsv.style.display = ''; }
        if (periodsCsv && data.planHistory) { periodsCsv.setAttribute('href', path('periods.csv')); periodsCsv.style.display = ''; }
        U.clear(host);
        if (data.partial) host.appendChild(h('p', { class: 'muted' }, tr('This month is not over yet; figures cover the days so far.')));
        host.appendChild(reportEvidence(data));
        host.appendChild(U.table({ columns: reportColumns(), rows: data.rows, empty: U.empty(tr('No data for this month'), tr('Pick another month, or wait for more results.')) }));
        if (Array.isArray(data.rows) && data.rows.length) host.appendChild(planHistorySection(data));
      }).catch(function (err) {
        if (generation !== requestGeneration || err.name === 'AbortError') return;
        U.clear(host);
        host.appendChild(U.empty(tr('Could not load the report'), err.message || tr('Retry later.'), U.btn(tr('Retry'), { onClick: load })));
      });
    }
    var monthOptions = months.map(function (value) {
      return { value: value, label: ST.i18n.lang() === 'vi' ? F.date(Date.parse(value + '-15T12:00:00Z'), 'yearMonth') : value };
    });
    var picker = U.select(monthOptions, month, function (v) { month = v; load(); }, 'report-month');
    load();
    return h('div', { class: 'card', style: 'margin-top:16px' },
      heading,
      h('p', { class: 'muted' }, tr('Compare speeds against the plan and review failed tests, measurement gaps and IP changes by ISP and node.')),
      h('div', { class: 'row', style: 'gap:8px;align-items:center;flex-wrap:wrap;margin-bottom:12px' }, U.field(tr('Month'), picker), csv, pdf, evidenceCsv, periodsCsv),
      h('p', { class: 'muted', style: 'overflow-wrap:anywhere' }, tr('Evidence CSV is redacted to an allowlist and can be shared. Plan periods CSV contains private plan and target details; do not share it.')),
      host);
  }

  ST.pages.isps = function (root) {
    if (ST.demo) {
      render(root, ispsFromResults());
      return;
    }
    root.appendChild(U.pageHead(tr('ISPs'), tr('Providers inferred from ASN data, with speed and reliability in the selected range.')));
    root.appendChild(h('div', { class: 'muted' }, tr('Loading ISPs…')));
    var listPath = '/api/isps?range=' + encodeURIComponent(ST.settings().range) + ST.engineQuery() + '&include=attribution';
    var controller = new AbortController(), active = true;
    ST.api.request(listPath, { signal: controller.signal }).then(function (res) {
      if (!active) return;
      render(root, res.data || []);
    }).catch(function (err) {
      if (!active || err.name === 'AbortError') return;
      U.clear(root);
      root.appendChild(U.pageHead(tr('ISPs'), tr('Providers inferred from ASN data, with speed and reliability in the selected range.')));
      root.appendChild(U.empty(tr('Could not load ISPs'), err.message || tr('Retry from the menu.'), U.btn(tr('Retry'), { onClick: function () { ST.refresh(); } })));
    });
    return function () { active = false; controller.abort(); };
  };
})();
