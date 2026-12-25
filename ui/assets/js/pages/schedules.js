/* Schedules: per-node interval and offset, avoid-overlap option, upcoming runs, data usage estimate. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt, S = ST.stats;
  var tr = ST.i18n.t;
  var INTERVALS = [5, 10, 15, 30, 60, 120, 240, 360, 720, 1440];
  function ivLabel(m) { return m < 60 ? tr('Every {count} minutes', { count: m }) : m === 60 ? tr('Every hour') : m < 1440 ? tr('Every {count} hours', { count: m / 60 }) : tr('Once a day'); }

  function nextRun(n, from) {
    var iv = n.interval * 60000, off = (n.offset || 0) * 60000;
    return Math.ceil((from - off) / iv) * iv + off;
  }

  // The half-typed pause window survives a redraw (a reload of the data); it resets when the center's values change.
  var quietDraft = null;
  // One quick-edit guard outlives redraws, so only the newest staged interval can open a preview or write.
  var quickGuardState = null;
  function quickGuard() { return quickGuardState || (quickGuardState = ST.bandwidth.draftGuard()); }

  function failed(error) { U.toast(error.message, 'error'); }
  function scheduleFailed(error) { U.toast(error.status === 412 ? tr('Schedules changed elsewhere. Reload and try again.') : error.message, 'error'); }

  ST.pages.schedules = function (root) {
    var nodes = ST.nodes(), s = ST.settings(), real = !ST.demo, info = real ? ST.scheduleInfo() : null;
    if (real) s = Object.assign({}, s, { stagger: info.rules.stagger, maxConcurrent: info.rules.maxConcurrent, quietStart: info.rules.quiet.quietStart, quietEnd: info.rules.quiet.quietEnd });
    if (!quietDraft || quietDraft.serverStart !== s.quietStart || quietDraft.serverEnd !== s.quietEnd) quietDraft = { start: s.quietStart, end: s.quietEnd, serverStart: s.quietStart, serverEnd: s.quietEnd };
    var byNode = {};
    if (real) info.nodes.forEach(function (x) { byNode[x.nodeId] = x; });
    var write = ST.can.write();
    root.appendChild(U.pageHead(tr('Schedules'), tr('Decide how often each node measures its connection.'), write ? [U.btn(tr('Run all now'), { icon: 'play', onClick: function () { U.runTestDialog(nodes.filter(function (n) { return n.enabled; }).map(function (n) { return n.id; })); } })] : null));
    if (!nodes.length) { root.appendChild(U.card(null, null, U.empty(tr('No nodes yet'), tr('Add a node to schedule tests.')))); return; }

    /* ---- global rules ---- */
    function settingRow(title, desc, ctl) {
      var select = ctl && ctl.matches && ctl.matches('select') ? ctl : ctl && ctl.querySelector && ctl.querySelector('select');
      if (select && !select.getAttribute('aria-label')) select.setAttribute('aria-label', title);
      return h('div', { class: 'setting' }, h('div', null, h('div', { style: 'font-weight:600' }, title), h('div', { class: 'hint' }, desc)), h('div', { class: 's-ctl' }, ctl));
    }
    var quietText = s.quietStart && s.quietEnd ? s.quietStart + ' – ' + s.quietEnd : '—';
    root.appendChild(U.card(tr('Rules for all nodes'), null, h('div', null, write ?
      [settingRow(tr('Keep tests from overlapping'), tr('Shifts each node by a few minutes so two tests never compete for the same bandwidth. Recommended when one node measures a combination of the others.'), U.toggle(s.stagger, function (v) {
        if (real) { ST.saveScheduleRules({ stagger: v }).then(function () { U.toast(v ? tr('Tests are now spread out') : tr('Tests may overlap')); }, failed); return; }
        ST.setSettings({ stagger: v }, true);
        if (v) autoStagger(); else ST.emit('data');
        U.toast(v ? tr('Tests are now spread out') : tr('Tests may overlap'));
      }, tr('Keep tests from overlapping'))),
      settingRow(tr('Maximum tests at the same time'), tr('The most nodes that can run a test at the same time when overlapping is allowed.'), U.select([1, 2, 3, 4, 5].map(function (x) { return { value: x, label: String(x) }; }), s.maxConcurrent, function (v) { if (real) { ST.saveScheduleRules({ maxConcurrent: +v }).then(function () { U.toast(tr('Saved')); }, failed); return; } ST.setSettings({ maxConcurrent: +v }, true); U.toast(tr('Saved')); })),
      settingRow(tr('Pause tests during these hours'), tr('Leave empty to test around the clock.'), h('div', { class: 'row' },
        U.input(quietDraft.start, function (v) { if (!real) ST.setSettings({ quietStart: v }, true); }, { type: 'time', 'aria-label': tr('Pause from'), onChange: function (e) { quiet(e.target.value, undefined); } }), h('span', { class: 'muted' }, tr('to')),
        U.input(quietDraft.end, function (v) { if (!real) ST.setSettings({ quietEnd: v }, true); }, { type: 'time', 'aria-label': tr('Pause until'), onChange: function (e) { quiet(undefined, e.target.value); } })))]
      : [settingRow(tr('Keep tests from overlapping'), tr('Shifts each node by a few minutes so two tests never compete for the same bandwidth. Recommended when one node measures a combination of the others.'), h('span', null, s.stagger ? tr('On') : tr('Off'))),
        settingRow(tr('Maximum tests at the same time'), tr('The most nodes that can run a test at the same time when overlapping is allowed.'), h('span', null, String(s.maxConcurrent))),
        settingRow(tr('Pause tests during these hours'), tr('Leave empty to test around the clock.'), h('span', null, quietText))])));
    // Both ends must be empty or both set; the center refuses anything else, so wait until the pair is complete.
    function quiet(start, end) {
      if (!real) return;
      if (start !== undefined) quietDraft.start = start;
      if (end !== undefined) quietDraft.end = end;
      var nextStart = quietDraft.start, nextEnd = quietDraft.end;
      if (!!nextStart !== !!nextEnd) return;
      ST.saveScheduleRules({ quietStart: nextStart, quietEnd: nextEnd }).then(function () { U.toast(tr('Saved')); }, failed);
    }

    function autoStagger() {
      if (real) { ST.staggerSchedules().then(function () { U.toast(tr('Start times spread out')); }, failed); return; }
      var step = Math.max(1, Math.floor(30 / nodes.length));
      nodes.forEach(function (n, i) { n.offset = (i * Math.max(step, 3)) % Math.max(1, n.interval); });
      ST.persist(); ST.emit('data');
    }

    /* ---- per node ---- */
    var countdowns = [];
    // Quick edits use the primary schedule shown at render time and send its reviewed snapshot. The store refuses the save
    // once the persisted schedules differ, even when a failed reload left this page without a redraw.
    function seenSchedule(n) {
      var primary = n.primaryEngine || 'ookla';
      var row = info.nodes.filter(function (x) { return x.nodeId === n.id && (x.engine || 'ookla') === primary; })[0];
      if (!row || !row.config) return null;
      return Object.freeze({ reviewed: ST.engineScheduleSnapshot(n), interval: +row.config.interval, offset: +(row.config.offset || 0), enabled: !!row.config.enabled });
    }
    function saveSeen(r, build) { commitSeen(r, build).then(null, scheduleFailed); }
    function commitSeen(r, build) {
      if (!r.seen) return Promise.reject(Object.assign(new Error(), { status: 412 }));
      var edit = build(r.seen);
      return ST.saveSchedule(r.n.id, edit.input, r.seen.reviewed).then(function () { U.toast(edit.message); });
    }
    var rows = nodes.map(function (n) { return { n: n, seen: real ? seenSchedule(n) : null }; });
    // Real quick edits show the primary row the handlers save, not the possibly stale cached node values.
    function shownInterval(r) { return r.seen ? r.seen.interval : r.n.interval; }
    function shownOffset(r) { return r.seen ? r.seen.offset : r.n.offset || 0; }
    // A quick choice is staged: the newest one opens the preview and the write runs once after confirmation.
    function intervalChange(r, v) {
      var on = r.n.enabled !== false && (!r.seen || r.seen.enabled);
      return { engine: r.n.primaryEngine || 'ookla', from: shownInterval(r), to: v, wasOn: on, isOn: on };
    }
    function commitInterval(r, v) {
      var message = tr('{name}: {interval}', { name: r.n.name, interval: ivLabel(v).toLowerCase() });
      if (real) return commitSeen(r, function (seen) { return { input: { interval: v, offset: Math.min(seen.offset, v - 1), enabled: seen.enabled }, message: message }; });
      ST.updateNode(r.n.id, { interval: v, offset: Math.min(r.n.offset || 0, v - 1) }); U.toast(message);
      return Promise.resolve();
    }
    function reviewInterval(r, select, status, v) {
      var guard = quickGuard(), ticket = r.ticket = guard.stage();
      var restore = function () { if (r.ticket !== ticket) return; status.textContent = ''; select.value = String(shownInterval(r)); };
      if (v === shownInterval(r)) { restore(); return; }
      if (real && !r.seen) { restore(); scheduleFailed({ status: 412 }); return; }
      status.textContent = tr('Preparing the change preview…');
      ST.bandwidth.reviewScheduleChange(guard, ticket, r.n, [intervalChange(r, v)], function () { return commitInterval(r, v); })
        .then(function (outcome) { if (outcome === 'saved') status.textContent = ''; else restore(); }, function (error) { restore(); scheduleFailed(error); });
    }
    function intervalSelect(r) {
      var status = h('p', { class: 'hint', role: 'status', 'aria-live': 'polite' }), select = U.select(INTERVALS.map(function (m) { return { value: m, label: ivLabel(m) }; }), shownInterval(r), function (v) {
        reviewInterval(r, select, status, +v);
      }, 'auto');
      select.setAttribute('aria-label', tr('How often for {name}', { name: r.n.name }));
      return h('div', { class: 'stack' }, select, status);
    }
    var columns = [
      { key: 'n', label: tr('Node'), render: function (r) { return h('div', null, h('div', { class: 'row', style: 'font-weight:650' }, U.dot(ST.nodeColor(r.n)), r.n.name), h('div', { class: 'muted' }, r.n.label)); } },
      { key: 'iv', label: tr('How often'), render: function (r) { return write ? intervalSelect(r) : ivLabel(r.n.interval); } },
      { key: 'off', label: tr('Start offset (minutes)'), render: function (r) {
        if (!write) return String(shownOffset(r));
        return h('div', { style: 'width:90px' }, U.input(shownOffset(r), function (v) { var x = Math.max(0, Math.min(r.n.interval - 1, Math.round(+v) || 0)); if (!real) { r.n.offset = x; ST.persist(); } }, { type: 'number', min: 0, max: shownInterval(r) - 1, 'aria-label': tr('Offset in minutes for {name}', { name: r.n.name }), onChange: function (e) {
          if (!real) { ST.emit('data'); return; }
          var typed = Math.round(+e.target.value) || 0;
          saveSeen(r, function (seen) {
            var x = Math.max(0, Math.min(seen.interval - 1, typed));
            return { input: { interval: seen.interval, offset: x, enabled: seen.enabled }, message: tr('{name} starts at minute {minute}', { name: r.n.name, minute: x }) };
          });
        } }));
      } },
      { key: 'next', label: tr('Next test'), render: function (r) { var span = h('span', { class: 'tabnum' }); countdowns.push({ span: span, node: r.n }); return span; } },
      { key: 'on', label: tr('Active'), render: function (r) { return write ? U.toggle(r.n.enabled, function (v) { ST.updateNode(r.n.id, { enabled: v }); U.toast(tr(v ? '{name} resumed' : '{name} paused', { name: r.n.name })); }, tr('Active: {name}', { name: r.n.name })) : U.chip(r.n.enabled ? tr('On') : tr('Off'), r.n.enabled ? 'good' : ''); } }];
    if (write) columns.push({ key: 'run', label: '', render: function (r) { return U.btn(tr('Run now'), { size: 'sm', icon: 'play', disabled: !r.n.enabled, onClick: function () { U.runTestDialog([r.n.id]); } }); } });
    var table = U.table({ columns: columns, rows: rows });
    root.appendChild(h('div', { class: 'mt' }, U.card(tr('Per node'), write ? tr('Changes apply right away.') : null, h('div', { style: 'margin:-8px -18px -18px' }, table), write ? [U.btn(tr('Spread out evenly'), { size: 'sm', onClick: function () { autoStagger(); U.toast(tr('Start times spread out')); } })] : null)));

    /* ---- overlap check ---- */
    var active = nodes.filter(function (n) { return n.enabled; }), clashes = [];
    if (real) {
      info.clashes.forEach(function (c) { var a = ST.node(c.nodes[0]), b = ST.node(c.nodes[1]); if (a && b) clashes.push(tr('{first} and {second}', { first: a.name, second: b.name })); });
    } else for (var i = 0; i < active.length; i++) for (var j = i + 1; j < active.length; j++) {
      var a = active[i], b = active[j], g = Math.abs(((a.offset || 0) % 60) - ((b.offset || 0) % 60));
      if (g < 3 && (a.interval <= 60 || b.interval <= 60)) clashes.push(tr('{first} and {second}', { first: a.name, second: b.name }));
    }
    if (clashes.length) root.appendChild(h('div', { class: 'mt' }, U.callout(tr('These nodes start within 3 minutes of each other and may measure at the same time: {pairs}. Use “Spread out evenly” to fix it.', { pairs: clashes.join('; ') }), 'warn', 'alert')));

    /* ---- upcoming + data usage ---- */
    var now = Date.now(), up = [];
    if (real) info.nodes.forEach(function (x) { var n = ST.node(x.nodeId); if (n) x.upcoming.forEach(function (t) { up.push({ n: n, t: Date.parse(t) }); }); });
    else active.forEach(function (n) { var t = nextRun(n, now); for (var k = 0; k < 8; k++) { up.push({ n: n, t: t }); t += n.interval * 60000; } });
    up.sort(function (a, b) { return a.t - b.t; });
    var upList = h('div');
    up.slice(0, 10).forEach(function (u) { upList.appendChild(h('div', { class: 'list-row' }, U.dot(ST.nodeColor(u.n)), h('div', { class: 'grow' }, h('b', null, u.n.name), ' ', h('span', { class: 'muted' }, u.n.label)), h('span', { class: 'tabnum' }, F.date(u.t, 'time')), h('span', { class: 'muted', style: 'width:84px;text-align:right' }, F.rel(u.t)))); });
    if (!up.length) upList.appendChild(U.empty(tr('Nothing scheduled'), tr('All nodes are paused.')));

    var usageRows = nodes.map(function (n) {
      if (real) return { n: n, perDay: byNode[n.id] ? byNode[n.id].bytesPerDay : 0 };
      var rs = ST.nodeResults(n.id).filter(function (r) { return r.status !== 'failed'; }).slice(-200);
      var avg = rs.length ? S.mean(rs.map(function (r) { return r.bytesDown + r.bytesUp; })) : 0;
      return { n: n, perDay: n.enabled ? avg * (1440 / n.interval) : 0 };
    });
    var usageTable = U.table({ columns: [
      { key: 'n', label: tr('Node'), render: function (r) { return h('span', { class: 'row' }, U.dot(ST.nodeColor(r.n)), r.n.name); } },
      { key: 'd', label: tr('Per day'), num: true, render: function (r) { return F.bytes(r.perDay); } },
      { key: 'm', label: tr('Per month'), num: true, render: function (r) { return F.bytes(r.perDay * 30); } }], rows: usageRows });
    root.appendChild(h('div', { class: 'grid cols-2 mt' },
      U.card(tr('Coming up'), tr('The next tests across all nodes.'), upList),
      U.card(tr('Data used by tests'), tr('Estimated from recent results. Shorter intervals use more data — check this if your plan has a data cap.'), h('div', { style: 'margin:-8px -18px -18px' }, usageTable))));
    if (write) ST.bandwidth.advicePanel(root);

    function tickCountdowns() {
      var t = Date.now();
      countdowns.forEach(function (c) {
        var next = real ? (byNode[c.node.id] && byNode[c.node.id].nextRun ? Date.parse(byNode[c.node.id].nextRun) : null) : (c.node.enabled ? nextRun(c.node, t) : null);
        c.span.textContent = next == null ? tr('Paused') : next <= t ? tr('Now') : F.date(next, 'time') + ' · ' + F.dur(next - t);
      });
    }
    tickCountdowns();
    var timer = setInterval(tickCountdowns, 1000);
    return function () { clearInterval(timer); };
  };
})();
