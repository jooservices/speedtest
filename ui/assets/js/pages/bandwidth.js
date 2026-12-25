/* Shared bandwidth summaries, budgets and interval cost advice. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt;
  var tr = ST.i18n.t;
  var usageCache = {}, adviceCache = {}, adviceDrafts = {}, budgets = { items: null, etag: null, pending: null, error: null }, demoBudgets = ST.demo ? ST.demoBandwidthBudgets() : [], usageGroup = 'day', usageISP = '';
  var engines = ['ookla', 'librespeed'];

  function utcMonth(now, offset) {
    var d = new Date(now);
    return Date.UTC(d.getUTCFullYear(), d.getUTCMonth() + offset, 1);
  }
  function bucketStart(ts, group) {
    var d = new Date(ts), start;
    if (group === 'month') return Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), 1);
    if (group === 'week') {
      start = Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), d.getUTCDate());
      return start - ((d.getUTCDay() + 6) % 7) * 86400000;
    }
    return Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), d.getUTCDate());
  }
  function utcBucketLabel(ts, group) {
    var d = new Date(ts), year = String(d.getUTCFullYear()), month = String(d.getUTCMonth() + 1).padStart(2, '0');
    if (ST.i18n.lang() === 'vi') {
      var kind = group === 'month' ? 'yearMonth' : 'calendarDate';
      return ST.i18n.localize(ts, { type: 'date', kind: kind, timeZone: 'UTC' }) + ' UTC';
    }
    return group === 'month' ? year + '-' + month + ' UTC' : year + '-' + month + '-' + String(d.getUTCDate()).padStart(2, '0') + ' UTC';
  }
  function ispName(id) {
    var matches = ST.isps().filter(function (isp) { return isp.id === id; });
    return matches.length ? matches[0].name : id || tr('Unassigned');
  }
  function emptyBytes() { return { bytesDown: 0, bytesUp: 0, totalBytes: 0 }; }
  function addBytes(target, down, up) {
    target.bytesDown += Number(down) || 0;
    target.bytesUp += Number(up) || 0;
    target.totalBytes = target.bytesDown + target.bytesUp;
  }
  function localUsage(from, now) {
    var month = utcMonth(now, 0), previous = utcMonth(now, -1);
    var totals = emptyBytes(), mtd = emptyBytes(), prior = emptyBytes(), budgetMtd = emptyBytes(), by = {}, mtdByNode = {}, series = {}, results = [];
    ST.nodes().forEach(function (node) {
      (ST.selectedEngine ? [ST.selectedEngine] : engines).forEach(function (engine) {
        results = results.concat(ST.results({ nodeIds: [node.id], engine: engine, from: Math.min(from, previous), to: now }));
      });
    });
    results.forEach(function (r) {
      var resultISP = ST.resultISP(r) || '';
      if (r.ts >= now || (r.bytesDown == null && r.bytesUp == null)) return;
      var down = r.bytesDown || 0, up = r.bytesUp || 0, engine = r.engine || 'ookla', key = r.nodeId + '|' + engine + '|' + resultISP;
      if (r.ts >= month) {
        addBytes(budgetMtd, down, up);
        mtdByNode[r.nodeId] = mtdByNode[r.nodeId] || emptyBytes();
        addBytes(mtdByNode[r.nodeId], down, up);
      }
      if (usageISP && resultISP !== usageISP) return;
      by[key] = by[key] || { nodeId: r.nodeId, nodeName: (ST.node(r.nodeId) || {}).name || r.nodeId, engine: r.engine || 'ookla', bytesDown: 0, bytesUp: 0, totalBytes: 0,
        ispId: resultISP, ispName: ispName(resultISP), monthToDate: emptyBytes(), projectedMonthEnd: emptyBytes(), previousMonth: emptyBytes() };
      if (r.ts >= month) {
        addBytes(mtd, down, up);
        addBytes(by[key].monthToDate, down, up);
      }
      else if (r.ts >= previous && r.ts < month) { addBytes(prior, down, up); addBytes(by[key].previousMonth, down, up); }
      if (r.ts < from) return;
      addBytes(totals, down, up);
      addBytes(by[key], down, up);
      var start = bucketStart(r.ts, 'day'), skey = key + '|' + start;
      series[skey] = series[skey] || { nodeId: r.nodeId, engine: engine, ispId: resultISP, ispName: ispName(resultISP), start: new Date(start).toISOString(), bytesDown: 0, bytesUp: 0, totalBytes: 0 };
      addBytes(series[skey], down, up);
    });
    var elapsed = Math.max(now - month, 1), monthDays = (utcMonth(now, 1) - month) / 86400000;
    function projected(value) { return Math.round(value * monthDays * 86400000 / elapsed); }
    Object.keys(by).forEach(function (key) {
      by[key].projectedMonthEnd = { bytesDown: projected(by[key].monthToDate.bytesDown), bytesUp: projected(by[key].monthToDate.bytesUp), totalBytes: projected(by[key].monthToDate.totalBytes) };
    });
    var statuses = demoBudgets.map(function (b) {
      var used = b.scopeKey === 'global' ? budgetMtd.totalBytes : (mtdByNode[b.scopeKey] || emptyBytes()).totalBytes;
      var ratio = used / b.monthlyBytes;
      return { scopeKey: b.scopeKey, monthlyBytes: b.monthlyBytes, usedBytes: used, ratio: ratio, alert: ratio >= 0.8, action: b.action, atMaximumInterval: false };
    });
    return { totals: totals, monthToDate: mtd, projectedMonthEnd: { bytesDown: projected(mtd.bytesDown), bytesUp: projected(mtd.bytesUp), totalBytes: projected(mtd.totalBytes) }, previousMonth: prior,
      comparison: { currentMonthToDateBytes: mtd.totalBytes, previousMonthBytes: prior.totalBytes, projectedMonthEndBytes: projected(mtd.totalBytes), changePercent: prior.totalBytes ? (projected(mtd.totalBytes) - prior.totalBytes) / prior.totalBytes * 100 : null },
      byNodeEngine: Object.keys(by).map(function (k) { return by[k]; }), series: Object.keys(series).map(function (k) { return series[k]; }), budgets: statuses };
  }
  function usage(group) {
    var now = Date.now(), range = ST.settings().range, from = now - ST.ranges[range];
    if (ST.demo) return { data: localUsage(from, now), from: from, to: now };
    // Keep one snapshot per selection until its existing minute-based expiry.
    var key = [range, ST.selectedEngine, usageISP, group, Math.floor(now / 60000)].join('|');
    Object.keys(usageCache).forEach(function (cached) { if (cached !== key) delete usageCache[cached]; });
    if (usageCache[key]) return usageCache[key];
    var result = usageCache[key] = /** @type {any} */ ({ loading: true, from: from, to: now });
    var path = '/api/usage?from=' + encodeURIComponent(new Date(from).toISOString()) + '&to=' + encodeURIComponent(new Date(now).toISOString()) + '&group=day' + ST.engineQuery();
    if (usageISP) path += '&isp=' + encodeURIComponent(usageISP);
    ST.api.request(path)
      .then(function (response) {
        if (usageCache[key] !== result) return;
        result.loading = false; result.data = response.data; ST.refresh();
      }, function (error) {
        if (usageCache[key] !== result) return;
        result.loading = false; result.error = error; ST.refresh();
      });
    return result;
  }
  function moneylessComparison(value) { return value == null ? tr('No previous month data') : tr('{change}% vs. previous month', { change: (value > 0 ? '+' : '') + F.num(value, 1) }); }
  function nodeName(id) { var n = ST.node(id); return n ? n.name : id || tr('All nodes'); }
  function seriesLabel(nodeId, engine, ispName) { return tr('{node} · {engine} · {isp}', { node: nodeName(nodeId), engine: engine, isp: ispName || tr('Unassigned') }); }

  function groupedSeries(series, group) {
    var buckets = {};
    (series || []).forEach(function (item) {
      var start = bucketStart(Date.parse(item.start), group), key = item.nodeId + '|' + item.engine + '|' + (item.ispId || '') + '|' + start;
      buckets[key] = buckets[key] || { nodeId: item.nodeId, engine: item.engine, ispId: item.ispId || '', ispName: item.ispName || tr('Unassigned'), start: new Date(start).toISOString(), bytesDown: 0, bytesUp: 0, totalBytes: 0 };
      addBytes(buckets[key], item.bytesDown, item.bytesUp);
    });
    return Object.keys(buckets).map(function (key) { return buckets[key]; }).sort(function (a, b) { return b.start.localeCompare(a.start) || a.nodeId.localeCompare(b.nodeId) || a.engine.localeCompare(b.engine) || a.ispId.localeCompare(b.ispId); });
  }

  function dailyChart(host, series, from, to) {
    var grouped = {};
    (series || []).forEach(function (item) {
      var key = item.nodeId + '|' + item.engine + '|' + (item.ispId || ''), node = ST.node(item.nodeId);
      grouped[key] = grouped[key] || { name: seriesLabel(item.nodeId, item.engine, item.ispName), color: node ? ST.nodeColor(node) : 'var(--accent)', dashed: item.engine === 'librespeed', points: [] };
      grouped[key].points.push([Date.parse(item.start), item.totalBytes]);
    });
    var lines = Object.keys(grouped).sort().map(function (key) { return grouped[key]; });
    ST.charts.line(host, { series: lines, x: { type: 'time', min: bucketStart(from, 'day'), max: to }, y: { min: 0, format: F.bytes, unit: tr('bytes per day') },
      height: 300, label: tr('Daily bandwidth usage by node and engine'), tipValue: function (_, value) { return F.bytes(value); } });
  }

  function adviceDraft(nodeId, engine, interval) {
    var key = nodeId + '|' + engine;
    if (!adviceDrafts[key]) adviceDrafts[key] = { interval: interval, budgetGiB: '', touched: false };
    else if (!adviceDrafts[key].touched) adviceDrafts[key].interval = interval;
    return adviceDrafts[key];
  }

  function recommendInDemo(avg, budget) {
    if (!(avg >= 0) || !(budget > 0)) return { interval: null, status: 'unavailable' };
    var needed = Math.ceil(avg * 30 * 24 * 60 / budget);
    return needed > 1440 ? { interval: null, status: 'infeasible' } : { interval: Math.max(5, needed), status: 'feasible' };
  }

  function adviceKey(nodeId, engine, interval, budgetBytes) { return [nodeId, engine, interval, budgetBytes || 0].join('|'); }
  // Wakes the panel refresh and every preview waiting for the same advice request.
  function settleAdvice(result) {
    result.loading = false;
    if (result.refresh) result.refresh();
    (result.waiters || []).splice(0).forEach(function (wake) { wake(result); });
  }
  function adviceSettled(state) {
    return new Promise(function (resolve) {
      if (!state.loading) resolve(state);
      else (state.waiters = state.waiters || []).push(resolve);
    });
  }
  function completeSample(r) { return (r.status === 'ok' || r.status === 'degraded') && r.bytesDown != null && r.bytesUp != null; }
  function demoIncompleteCount(node, engine) {
    return ST.results({ nodeIds: [node.id], engine: engine, from: Date.now() - 30 * 86400000 }).filter(function (r) { return !completeSample(r); }).length;
  }
  function demoCurrentInterval(node, engine) {
    if (node.enabled === false) return null;
    var saved = (ST.engineSchedules ? ST.engineSchedules(node) : []).filter(function (e) { return e.engine === engine; })[0];
    if (saved) return saved.enabled ? +saved.interval : null;
    return engine === (node.primaryEngine || 'ookla') ? +node.interval || null : null;
  }
  function demoBudgetStatus(monthly, state) {
    if (!(state.budget > 0)) return 'noBudget';
    if (monthly == null) return 'measurementsMissing';
    if (!state.complete) return 'peerMeasurementsMissing';
    if (state.remaining <= 0) return 'exhausted';
    return monthly > state.remaining ? 'crossing' : 'within';
  }
  // Demo advice mirrors the additive center fields: sample counts, the saved interval and budget projections.
  function demoProjection(node, engine, interval, values, state) {
    var current = demoCurrentInterval(node, engine), avg = values.length ? ST.stats.mean(values) : null;
    var proposed = avg == null ? null : avg * 43200 / interval, saved = avg == null || current == null ? null : avg * 43200 / current;
    return { sampleCount: values.length, incompleteSampleCount: demoIncompleteCount(node, engine), currentIntervalMinutes: current, currentEstimatedBytesPerMonth: saved,
      projectedMonthlyBytesChange: proposed == null || saved == null ? null : proposed - saved, proposedBudgetStatus: demoBudgetStatus(proposed, state),
      currentBudgetStatus: current == null ? 'notScheduled' : demoBudgetStatus(saved, state) };
  }

  // Schedule change review. A change is { engine, from, to, wasOn, isOn }. Each review consults current advice in its own
  // short-lived cache, so it never reuses figures from an earlier, cancelled or superseded review, and the advice panel
  // entries stay untouched. The persisted schedule state (basis) guards the write against changes made elsewhere.
  function scheduleBasis(node) {
    var current = ST.node(node.id) || node;
    if (!ST.demo && ST.engineScheduleSnapshot) return ST.engineScheduleSnapshot(current);
    return JSON.stringify([current.interval, current.offset || 0, current.enabled, ST.engineSchedules ? ST.engineSchedules(current) : null]);
  }
  function quietWindow() {
    var info = !ST.demo && ST.scheduleInfo ? ST.scheduleInfo() : null;
    var quiet = info && info.rules ? info.rules.quiet : ST.settings();
    return quiet && quiet.quietStart && quiet.quietEnd && quiet.quietStart !== quiet.quietEnd ? quiet : null;
  }
  function staleScheduleError() {
    var error = /** @type {any} */ (new Error(tr('Schedules changed elsewhere. Reload and try again.')));
    error.status = 412;
    return error;
  }
  // Changes within one review share a request per interval; a new review always asks again.
  function previewAdvice(node, change, requests) {
    var interval = change.isOn ? change.to : (change.from || change.to);
    return adviceSettled(ST.bandwidth.advice(node, change.engine, interval, 0, requests));
  }
  function prepareScheduleReview(node, changes) {
    var basis = scheduleBasis(node), requests = {};
    return Promise.all(changes.map(function (change) { return previewAdvice(node, change, requests); })).then(function (states) {
      return { node: node, basis: basis, items: changes.map(function (change, i) { return { change: change, state: states[i] }; }) };
    });
  }
  function dailySlots(on, interval) { return on ? Math.floor(1440 / interval) : 0; }
  // Off schedules run no tests, so they are a measured zero; a missing average stays unknown.
  function monthlyBytes(avg, on, interval) { return !on ? 0 : avg == null ? null : avg * 43200 / interval; }
  function reviewBudget(item, proposed) {
    var c = item.change, d = item.state.data;
    if (!(proposed ? c.isOn : c.wasOn)) return 'notScheduled';
    if (!d) return null;
    return proposed || !c.isOn ? d.proposedBudgetStatus : d.currentBudgetStatus;
  }
  function reviewProjection(item) {
    var c = item.change, d = item.state.data, avg = d && d.measurementAvailable ? d.averageBytesPerTest : null;
    var current = monthlyBytes(avg, c.wasOn, c.from), proposed = monthlyBytes(avg, c.isOn, c.to);
    return { current: current, proposed: proposed, delta: current == null || proposed == null ? null : proposed - current, currentBudget: reviewBudget(item, false), proposedBudget: reviewBudget(item, true) };
  }
  function combinedDelta(projections) {
    return projections.reduce(function (sum, p) { return sum == null || p.delta == null ? null : sum + p.delta; }, 0);
  }
  function knownBytes(value) { return value == null ? tr('Unknown estimate') : F.bytes(value); }
  function signedBytes(value) {
    if (value == null) return tr('Unknown estimate');
    return value === 0 ? F.bytes(0) : (value > 0 ? '+' : '−') + F.bytes(Math.abs(value));
  }
  function intervalText(on, interval) {
    if (!interval) return tr('Schedule off');
    return on ? tr('Every {count} minutes', { count: interval }) : tr('Schedule off · every {count} minutes', { count: interval });
  }
  function budgetText(status) {
    switch (status) {
      case 'noBudget': return tr('No shared budget configured');
      case 'within': return tr('Within the shared budget');
      case 'crossing': return tr('Crosses the shared budget');
      case 'exhausted': return tr('Shared budget already used up');
      case 'peerMeasurementsMissing': return tr('Unknown — another schedule in the budget has no measurements');
      case 'measurementsMissing': return tr('Unknown — no measurements for this engine');
      case 'notScheduled': return tr('No scheduled tests');
      default: return tr('Budget check unavailable');
    }
  }
  function evidenceText(state) {
    var d = state.data;
    if (state.error || !d) return tr('Advice is unavailable, so estimates are unknown. Check the connection before confirming.');
    if (!(d.sampleCount > 0)) return tr('No complete measurements in the last 30 days. Estimates are unknown, not zero.');
    return tr('Based on {complete} complete tests in the last 30 days. {incomplete} failed or incomplete tests are not counted.', { complete: d.sampleCount, incomplete: d.incompleteSampleCount == null ? '—' : d.incompleteSampleCount });
  }
  function reviewPair(label, current, proposed) {
    return h('div', null, h('dt', null, label), h('dd', null, tr('Now: {current} · After: {proposed}', { current: current, proposed: proposed })));
  }
  function reviewItem(node, item, projection) {
    var c = item.change;
    return h('section', { class: 'card stack' },
      h('h3', null, tr('{name} · {engine}', { name: node.name, engine: c.engine })),
      h('dl', { class: 'stack' },
        reviewPair(tr('How often'), intervalText(c.wasOn, c.from), intervalText(c.isOn, c.to)),
        reviewPair(tr('Tests per continuous day'), String(dailySlots(c.wasOn, c.from)), String(dailySlots(c.isOn, c.to))),
        reviewPair(tr('Estimated test data per month'), knownBytes(projection.current), knownBytes(projection.proposed)),
        h('div', null, h('dt', null, tr('Change in test data per month')), h('dd', null, signedBytes(projection.delta))),
        reviewPair(tr('Shared budget check'), budgetText(projection.currentBudget), budgetText(projection.proposedBudget))),
      h('p', { class: 'hint' }, evidenceText(item.state)),
      !c.wasOn && !c.isOn ? h('p', { class: 'hint' }, tr('This schedule is off, so no tests run until it is turned on.')) : null);
  }
  // Budget checks come per engine from the center; with several changes the combined delta is shown without a combined verdict.
  function reviewBody(review) {
    var quiet = quietWindow(), several = review.items.length > 1, projections = review.items.map(reviewProjection);
    return h('div', { class: 'stack' },
      review.items.map(function (item, i) { return reviewItem(review.node, item, projections[i]); }),
      several ? h('p', null, h('b', null, tr('Combined change in test data per month: {delta}', { delta: signedBytes(combinedDelta(projections)) }))) : null,
      several ? h('p', { class: 'hint' }, tr('Each budget check assumes the other engines keep their saved schedules. Together, these changes can use more of the shared budget than any single check shows.')) : null,
      quiet ? h('p', { class: 'hint' }, tr('Pause hours ({start}–{end}) skip tests, so fewer tests may run than shown. Estimates assume a continuous day.', { start: quiet.quietStart, end: quiet.quietEnd })) : null,
      h('p', { class: 'hint' }, tr('Estimates come from test traffic measured by this dashboard. They are not your provider’s charges; your provider may count data differently.')));
  }
  // Resolves true only for an explicit confirmation; Cancel, Close, Escape and the backdrop resolve false once.
  function confirmScheduleReview(review) {
    return new Promise(function (resolve) {
      var answered = false;
      function answer(layer, value) { if (answered) return; answered = true; layer.close(); resolve(value); }
      U.modal({ title: tr('Review schedule change for {name}', { name: review.node.name }), body: reviewBody(review),
        onClose: function () { if (!answered) { answered = true; resolve(false); } },
        actions: function (l) { return [U.btn(tr('Cancel'), { onClick: function () { answer(l, false); } }), U.btn(tr('Confirm schedule change'), { variant: 'primary', onClick: function () { answer(l, true); } })]; } });
    });
  }
  // The ticket is retired before the write, so a failed or repeated confirmation cannot replay it.
  function commitReview(guard, ticket, review, commit) {
    if (!guard.isLatest(ticket) || guard.committing) return Promise.resolve('superseded');
    if (scheduleBasis(review.node) !== review.basis) return Promise.reject(staleScheduleError());
    guard.retire(); guard.committing = true;
    return Promise.resolve().then(commit).then(function () { return 'saved'; }).finally(function () { guard.committing = false; });
  }

  ST.bandwidth = {};
  ST.bandwidth.staleScheduleError = staleScheduleError;
  // One guard per editor: only the newest staged draft may open the preview, and only once may it write.
  ST.bandwidth.draftGuard = function () {
    var latest = 0, guard = { committing: false };
    guard.stage = function () { return ++latest; };
    guard.isLatest = function (ticket) { return ticket === latest; };
    guard.retire = function () { latest++; };
    return guard;
  };
  // Resolves 'saved', 'cancelled', 'superseded' or 'busy'; nothing is written before the confirmation.
  ST.bandwidth.reviewScheduleChange = function (guard, ticket, node, changes, commit) {
    if (guard.committing) return Promise.resolve('busy');
    return prepareScheduleReview(node, changes).then(function (review) {
      if (!guard.isLatest(ticket) || guard.committing) return 'superseded';
      return confirmScheduleReview(review).then(function (confirmed) { return confirmed ? commitReview(guard, ticket, review, commit) : 'cancelled'; });
    });
  };
  ST.bandwidth.draftInterval = function (nodeId, engine, fallback) { return adviceDraft(nodeId, engine, fallback).interval; };
  ST.bandwidth.setDraftInterval = function (nodeId, engine, interval) {
    var draft = adviceDraft(nodeId, engine, interval);
    draft.interval = interval; draft.touched = true;
  };
  ST.bandwidth.clearDrafts = function (nodeId) {
    Object.keys(adviceDrafts).forEach(function (key) { if (key.indexOf(nodeId + '|') === 0) delete adviceDrafts[key]; });
    adviceCache = {};
  };
  ST.bandwidth.panel = function (root) {
    var group = usageGroup, state = usage(group), host = h('div', { class: 'stack' });
    if (state.loading) host.appendChild(h('div', { role: 'status', class: 'empty' }, tr('Loading bandwidth usage…')));
    else if (state.error) host.appendChild(U.empty(tr('Bandwidth usage is unavailable'), state.error.message || tr('Retry the page to reload usage.')));
    else {
      var data = state.data, cards = h('div', { class: 'grid cols-4' });
      [ [tr('Selected range'), data.totals.totalBytes], [tr('Month to date'), data.monthToDate.totalBytes], [tr('Projected month end'), data.projectedMonthEnd.totalBytes], [tr('Previous month'), data.previousMonth.totalBytes] ].forEach(function (x) {
        cards.appendChild(h('div', { class: 'card stat' }, h('div', { class: 'stat-label' }, x[0]), h('div', { class: 'stat-value tabnum' }, F.bytes(x[1]))));
      });
      host.appendChild(cards);
      host.appendChild(h('div', { class: 'hint' }, moneylessComparison(data.comparison.changePercent)));
      (data.budgets || []).filter(function (b) { return b.alert; }).forEach(function (b) {
        var atLimit = b.ratio >= 1;
        var scope = b.scopeKey === 'global' ? tr('Global') : nodeName(b.nodeId || b.scopeKey);
        var values = { scope: scope, used: F.bytes(b.usedBytes), limit: F.bytes(b.monthlyBytes) };
        var notice = !atLimit ? tr('Monthly bandwidth budget is at least 80% used · {scope}: {used} of {limit}. The configured schedule policy applies when the budget is reached.', values)
          : b.action === 'pause' ? tr('Monthly bandwidth budget reached · {scope}: {used} of {limit}. Tests are paused until the budget resets.', values)
          : b.atMaximumInterval ? tr('Monthly bandwidth budget reached · {scope}: {used} of {limit}. Schedules already at 24 hours are paused; shorter schedules are widened.', values)
          : tr('Monthly bandwidth budget reached · {scope}: {used} of {limit}. The test interval is widened until the budget resets.', values);
        host.appendChild(U.callout(notice, atLimit ? 'crit' : 'warn', 'alert'));
      });
      var rows = data.byNodeEngine || [];
      host.appendChild(U.table({ columns: [
        { key: 'node', label: tr('Node'), render: function (r) { return nodeName(r.nodeId); } },
        { key: 'engine', label: tr('Engine') },
        { key: 'isp', label: tr('ISP'), render: function (r) { return r.ispName || tr('Unassigned'); } },
        { key: 'down', label: tr('Download'), num: true, render: function (r) { return F.bytes(r.bytesDown); } },
        { key: 'up', label: tr('Upload'), num: true, render: function (r) { return F.bytes(r.bytesUp); } },
        { key: 'total', label: tr('Range total'), num: true, render: function (r) { return F.bytes(r.totalBytes); } },
        { key: 'mtd', label: tr('Month to date'), num: true, render: function (r) { return F.bytes(r.monthToDate.totalBytes); } },
        { key: 'projected', label: tr('Projected month end'), num: true, render: function (r) { return F.bytes(r.projectedMonthEnd.totalBytes); } },
        { key: 'previous', label: tr('Previous month'), num: true, render: function (r) { return F.bytes(r.previousMonth.totalBytes); } }], rows: rows }));
      var chartHost = h('div'), legend = h('div', { class: 'row wrap gap-sm mb' });
      (data.series || []).reduce(function (seen, item) {
        var key = item.nodeId + '|' + item.engine + '|' + (item.ispId || '');
        if (seen[key]) return seen;
        seen[key] = true;
        var node = ST.node(item.nodeId);
        legend.appendChild(h('span', { class: 'row gap-sm' }, U.dot(node ? ST.nodeColor(node) : 'var(--accent)'), h('span', null, seriesLabel(item.nodeId, item.engine, item.ispName))));
        return seen;
      }, {});
      host.appendChild(U.card(tr('Daily usage'), tr('Download and upload bytes summed per day for each node and engine. Hover or touch the chart for exact values.'), h('div', null, legend, chartHost)));
      dailyChart(chartHost, data.series || [], state.from, state.to);
      var series = groupedSeries(data.series || [], group);
      host.appendChild(U.table({ columns: [
        { key: 'start', label: group === 'month' ? tr('Month (UTC)') : group === 'week' ? tr('Week starting (UTC)') : tr('Day (UTC)'), render: function (r) { return utcBucketLabel(Date.parse(r.start), group); } },
        { key: 'node', label: tr('Node'), render: function (r) { return nodeName(r.nodeId); } }, { key: 'engine', label: tr('Engine') }, { key: 'isp', label: tr('ISP'), render: function (r) { return r.ispName || tr('Unassigned'); } },
        { key: 'down', label: tr('Down'), num: true, render: function (r) { return F.bytes(r.bytesDown); } },
        { key: 'up', label: tr('Up'), num: true, render: function (r) { return F.bytes(r.bytesUp); } },
        { key: 'total', label: tr('Total'), num: true, render: function (r) { return F.bytes(r.totalBytes); } }], rows: series }));
    }
    var groupSelect = U.select([{ value: 'day', label: tr('By day') }, { value: 'week', label: tr('By week') }, { value: 'month', label: tr('By month') }], group, function (v) { usageGroup = v; ST.refresh(); });
    var ispSelect = U.select([{ value: '', label: tr('Any ISP') }].concat(ST.ispOptions()), usageISP, function (value) { usageISP = value; usageCache = {}; ST.refresh(); });
    groupSelect.setAttribute('aria-label', tr('Bandwidth period'));
    ispSelect.setAttribute('aria-label', tr('Bandwidth ISP'));
    root.appendChild(U.card(tr('Bandwidth'), tr('Measured download and upload bytes remain separate by node, engine and recorded ISP. Calendar buckets use UTC.'), host, [groupSelect, ispSelect]));
  };

  function readBudgets(done) {
    if (ST.demo) { done(demoBudgets, null); return; }
    if (budgets.error) return;
    if (budgets.items) { done(budgets.items, budgets.etag); return; }
    if (budgets.pending) return;
    budgets.pending = ST.api.request('/api/usage/budgets');
    budgets.pending.then(function (response) {
      budgets.items = response.data; budgets.etag = response.etag; budgets.pending = null; budgets.error = null; ST.refresh();
    }, function (error) { budgets.error = error; budgets.pending = null; ST.refresh(); });
  }
  function retryBudgets() {
    budgets.error = null; budgets.items = null; budgets.etag = null; budgets.pending = null;
    readBudgets(); ST.refresh();
  }
  function budgetAction(scope, method, body) {
    var current = ST.demo ? Promise.resolve({ data: demoBudgets, etag: 'demo' }) : ST.api.request('/api/usage/budgets/' + encodeURIComponent(scope), { method: method, body: body, ifMatch: budgets.etag });
    current.then(function (response) {
      if (ST.demo) {
        if (method === 'DELETE') demoBudgets = demoBudgets.filter(function (b) { return b.scopeKey !== scope; });
        else { demoBudgets = demoBudgets.filter(function (b) { return b.scopeKey !== scope; }); demoBudgets.push(Object.assign({}, body, { scopeKey: scope, nodeId: scope === 'global' ? '' : scope, revision: 1 })); }
        ST.setDemoBandwidthBudgets(demoBudgets);
      } else if (method === 'DELETE') { budgets.items = null; budgets.etag = null; }
      else { budgets.items = response.data || budgets.items; budgets.etag = response.etag || budgets.etag; }
      usageCache = {}; adviceCache = {};
      U.toast(method === 'DELETE' ? tr('Budget removed') : tr('Bandwidth budget saved')); ST.refresh();
    }, function (error) { U.toast(error.status === 412 ? tr('Budgets changed elsewhere. Reload and try again.') : error.message, 'error'); });
  }
  ST.bandwidth.budgets = function (root) {
    var host = h('div', { class: 'stack' });
    root.appendChild(U.card(tr('Monthly bandwidth budgets'), tr('Set an optional global or per-node cap. At 80% the dashboard shows a warning; at 100% the selected schedule policy is applied until next month.'), host));
    readBudgets(function () {});
    if (budgets.error) { host.appendChild(U.empty(tr('Budgets are unavailable'), budgets.error.message || tr('Check the connection, then retry.'), U.btn(tr('Retry budgets'), { onClick: retryBudgets }))); return; }
    var items = ST.demo ? demoBudgets : budgets.items;
    if (!items) { host.appendChild(h('div', { role: 'status', class: 'empty' }, tr('Loading budgets…'))); return; }
    var target = U.select([{ value: 'global', label: tr('Global') }].concat(ST.nodes().map(function (n) { return { value: n.id, label: n.name }; })), 'global', function () {});
    var amount = U.input('', function () {}, { type: 'number', min: '0.001', step: '0.001', required: true, 'aria-label': tr('Monthly budget (GiB)') });
    var action = U.select([{ value: 'widen', label: tr('Widen test interval') }, { value: 'pause', label: tr('Pause tests') }], 'widen', function () {});
    var multiplier = U.input('2', function () {}, { type: 'number', min: 2, max: 10, step: 1, 'aria-label': tr('Interval multiplier') });
    var form = h('form', { class: 'row wrap' }, U.field(tr('Scope'), target), U.field(tr('Monthly budget (GiB)'), amount), U.field(tr('At 100%'), action), U.field(tr('Widen by'), multiplier), h('button', { type: 'submit', class: 'btn primary' }, tr('Save budget')));
    form.addEventListener('submit', function (event) {
      event.preventDefault(); var bytes = Math.round(Number(amount.value) * 1024 * 1024 * 1024), scope = target.value, kind = action.value;
      if (!(bytes > 0) || kind === 'widen' && (+multiplier.value < 2 || +multiplier.value > 10)) { U.toast(tr('Enter a valid monthly budget and interval multiplier.'), 'error'); return; }
      budgetAction(scope, 'PUT', { monthlyBytes: bytes, action: kind, widenMultiplier: kind === 'widen' ? +multiplier.value : 2 });
    });
    host.appendChild(form);
    if (!items.length) host.appendChild(U.empty(tr('No budgets configured'), tr('Budgets are optional and do not change test schedules until a limit is reached.')));
    items.forEach(function (b) {
      var label = b.scopeKey === 'global' ? tr('Global') : nodeName(b.nodeId || b.scopeKey);
      var summary = b.action === 'pause' ? tr('{amount} per month · pause at limit', { amount: F.bytes(b.monthlyBytes) }) : tr('{amount} per month · widen ×{multiplier}', { amount: F.bytes(b.monthlyBytes), multiplier: b.widenMultiplier });
      host.appendChild(h('div', { class: 'list-row' }, h('div', { class: 'grow' }, h('b', null, label), h('div', { class: 'muted' }, summary)),
        U.btn(tr('Remove'), { size: 'sm', variant: 'ghost', onClick: function () { budgetAction(b.scopeKey, 'DELETE'); } })));
    });
  };
  function configuredBudget(nodeId) {
    var items = ST.demo ? demoBudgets : budgets.items || [], scoped = items.filter(function (b) { return b.scopeKey === nodeId; })[0];
    if (scoped) return Number(scoped.monthlyBytes) || 0;
    var global = items.filter(function (b) { return b.scopeKey === 'global'; })[0];
    return global ? Number(global.monthlyBytes) || 0 : 0;
  }
  // Demo mode: a node budget is shared by the engines of that node, the global budget by every node and engine. The advice for one engine gets the
  // budget minus what the OTHER engines and nodes of the shared scope already consume at their current interval (as the center does).
  function sharedReserve(node, engine) {
    var items = demoBudgets, nodeBudget = items.filter(function (b) { return b.scopeKey === node.id; })[0];
    var scope = nodeBudget ? [node] : ST.nodes(), since = Date.now() - 30 * 86400000, reserved = 0, complete = true;
    scope.forEach(function (other) {
      ['ookla', 'librespeed'].forEach(function (name) {
        if (other.id === node.id && name === engine) return;
        var values = ST.results({ nodeIds: [other.id], engine: name, from: since }).filter(function (r) {
          return (r.status === 'ok' || r.status === 'degraded') && r.bytesDown != null && r.bytesUp != null;
        }).map(function (r) { return r.bytesDown + r.bytesUp; });
        if (!values.length) { if (other.primaryEngine === name) complete = false; return; }
        reserved += ST.stats.mean(values) * 30 * 1440 / (other.interval || 60);
      });
    });
    return { bytes: reserved, complete: complete };
  }
  // The advice panel shares adviceCache; a schedule review passes its own cache so its figures stay current.
  ST.bandwidth.advice = function (node, engine, interval, budgetBytes, cache) {
    var key = adviceKey(node.id, engine, interval, budgetBytes), store = cache || adviceCache;
    if (store[key]) return store[key];
    var result = store[key] = /** @type {any} */ ({ loading: true });
    if (ST.demo) {
      var since = Date.now() - 30 * 86400000, values = ST.results({ nodeIds: [node.id], engine: engine, from: since }).filter(function (r) {
        return (r.status === 'ok' || r.status === 'degraded') && r.bytesDown != null && r.bytesUp != null;
      }).map(function (r) { return r.bytesDown + r.bytesUp; });
      var shared = sharedReserve(node, engine), total = budgetBytes || configuredBudget(node.id), budget = total > 0 ? Math.max(0, total - shared.bytes) : 0;
      var available = values.length > 0, avg = available ? ST.stats.mean(values) : null;
      var perDay = available ? avg * 1440 / interval : null, perMonth = available ? perDay * 30 : null;
      var recommendation = available ? recommendInDemo(avg, budget) : { interval: null, status: 'unavailable' };
      result.loading = false; result.data = { averageBytesPerTest: avg, estimatedBytesPerDay: perDay, estimatedBytesPerMonth: perMonth, budgetBytes: total,
        measurementAvailable: available, sharedMeasurementsAvailable: shared.complete, sharedReservedBytes: shared.bytes, recommendedIntervalMinutes: recommendation.interval, recommendationStatus: recommendation.status };
      Object.assign(result.data, demoProjection(node, engine, interval, values, { budget: total, remaining: total - shared.bytes, complete: shared.complete }));
    } else {
      var path = '/api/usage/advice?node=' + encodeURIComponent(node.id) + '&engine=' + engine + '&interval=' + interval;
      if (budgetBytes > 0) path += '&budgetBytes=' + encodeURIComponent(budgetBytes);
      ST.api.request(path)
        .then(function (response) { result.data = response.data; settleAdvice(result); }, function (error) { result.error = error; settleAdvice(result); });
    }
    return result;
  };
  ST.bandwidth.advicePanel = function (root, onlyNodeId, scheduleDrafts) {
    var nodes = onlyNodeId ? [ST.node(onlyNodeId)].filter(Boolean) : ST.nodes(), rows = [];
    nodes.forEach(function (node) {
      var scheduled = scheduleDrafts || ST.engineSchedules(node), enginesForNode = onlyNodeId ? scheduled.map(function (x) { return x.engine; }) : [ST.selectedEngine || node.primaryEngine || 'ookla'];
      enginesForNode.forEach(function (engine) {
        var schedule = scheduled.filter(function (x) { return x.engine === engine; })[0];
        var interval = schedule ? schedule.interval : node.interval || 60, draft = adviceDraft(node.id, engine, interval);
        rows.push({ node: node, engine: engine, draft: draft });
      });
    });
    root.appendChild(U.card(tr('Bandwidth cost advice'), tr('Estimated from recent measurements for the chosen engine and interval.'), h('div', { class: 'stack' },
      rows.map(function (r) {
        return adviceRow(r.node, r.engine, r.draft);
      })
    )));
  };

  function adviceRow(node, engine, draft) {
    var row = h('div', { class: 'card stack' }), detail = h('p', { class: 'hint' }), recommendation = h('div');
    var intervalInput = U.input(draft.interval, function (value) { draft.interval = value; }, { type: 'number', min: 5, max: 1440, step: 1, 'aria-label': tr('{name} {engine} proposed interval in minutes', { name: node.name, engine: engine }), onBlur: function () { ST.bandwidth.setDraftInterval(node.id, engine, intervalInput.value); refreshEstimate(); } });
    var budgetInput = U.input(draft.budgetGiB, function (value) { draft.budgetGiB = value; }, { type: 'number', min: 0.001, step: 0.001, 'aria-label': tr('{name} {engine} proposed monthly budget in GiB', { name: node.name, engine: engine }), onBlur: refreshEstimate });
    var controls = h('div', { class: 'row wrap' }, U.field(tr('Interval (minutes)'), intervalInput), U.field(tr('Budget (GiB per month)'), budgetInput));
    function refreshEstimate() {
      var interval = Math.max(5, Math.min(1440, Math.round(Number(draft.interval) || 60)));
      var budget = Math.max(0, Math.round(Number(draft.budgetGiB) * 1024 * 1024 * 1024) || 0);
      var state = ST.bandwidth.advice(node, engine, interval, budget);
      var text = state.loading ? tr('Estimate for every {interval} minutes: Calculating estimate…', { interval: interval })
        : state.error ? tr('Estimate for every {interval} minutes: Advice is unavailable. Check the connection and try again.', { interval: interval })
        : !state.data.measurementAvailable ? tr('Estimate for every {interval} minutes: Unavailable — no complete byte measurements.', { interval: interval })
        : tr('Estimate for every {interval} minutes: {perDay} per day · {perMonth} per month', { interval: interval, perDay: F.bytes(state.data.estimatedBytesPerDay), perMonth: F.bytes(state.data.estimatedBytesPerMonth) });
      detail.textContent = text;
      U.clear(recommendation);
      var message = adviceRecommendation(state);
      if (message) recommendation.appendChild(h('p', { class: 'hint', role: 'status' }, message));
      state.refresh = refreshEstimate;
    }
    row.appendChild(h('div', { class: 'row gap-sm' }, U.dot(ST.nodeColor(node)), h('b', null, tr('{name} · {engine}', { name: node.name, engine: engine }))));
    row.appendChild(controls);
    row.appendChild(detail);
    row.appendChild(recommendation);
    refreshEstimate();
    return row;
  }

  function adviceRecommendation(state) {
    if (state.loading || state.error || !state.data) return '';
    if (!state.data.measurementAvailable) return state.data.budgetBytes > 0 ? tr('A budget is set, but there are no complete byte measurements yet. Run tests that report both download and upload byte counters.') : tr('Run tests with both byte counters to get estimates and interval advice.');
    if (!state.data.sharedMeasurementsAvailable) return tr('Some enabled schedules sharing this budget lack complete byte measurements, so interval advice is unavailable.');
    if (state.data.recommendationStatus === 'feasible' && state.data.recommendedIntervalMinutes) return tr('Recommended minimum interval for this budget: {minutes} minutes.', { minutes: state.data.recommendedIntervalMinutes });
    if (state.data.recommendationStatus === 'infeasible') return tr('This budget cannot be met even at a 24-hour interval. Increase the budget or reduce test volume.');
    return tr('Enter a monthly budget to get an interval recommendation.');
  }
})();
