/* Results: filter, sort, paginate, export. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt;
  var tr = ST.i18n.t;
  var q = { nodes: null, allNodes: true, status: 'all', failureClass: '', ispId: '', text: '', minDown: '', maxDown: '', range: null, sort: 'ts', dir: 'desc', page: 1, size: 25 };

  var previousEngine = ST.selectedEngine;
  ST.pages.history = function (root) {
    if (previousEngine !== ST.selectedEngine) { q.page = 1; previousEngine = ST.selectedEngine; }
    var nodes = ST.nodes();
    // Until the owner picks nodes by hand every node is shown, including nodes added after this page was first opened.
    if (!q.nodes || q.allNodes) q.nodes = nodes.map(function (n) { return n.id; });
    q.nodes = q.nodes.filter(function (id) { return ST.node(id); });
    var rangeKey = q.range || ST.settings().range;
    var listHost = h('div'), countHost = h('span', { class: 'muted' });
    var statusSelect, classSelect, ispSelect, minDownInput, maxDownInput, searchInput;
    var controller, revision = 0, active = true;
    function params(paged) {
      var p = new URLSearchParams({ range: q.range || ST.settings().range, sort: q.sort, dir: q.dir });
      if (!q.allNodes && q.nodes.length !== nodes.length) p.set('nodes', q.nodes.join(','));
      if (ST.selectedEngine) p.set('engine', ST.selectedEngine);
      if (q.ispId) p.set('isps', q.ispId);
      if (q.status !== 'all') p.set('status', q.status);
      if (q.failureClass) p.set('failureClass', q.failureClass);
      if (q.text.trim()) p.set('q', q.text.trim());
      if (q.minDown !== '') p.set('minDown', q.minDown);
      if (q.maxDown !== '') p.set('maxDown', q.maxDown);
      if (paged) { p.set('page', String(q.page)); p.set('size', String(q.size)); }
      return p.toString();
    }
    function draw() {
      if (ST.demo) { var rows = filtered(); render(rows.slice((q.page - 1) * q.size, q.page * q.size), rows.length); return; }
      if (controller) controller.abort();
      controller = new AbortController();
      var current = ++revision, page = q.page, size = q.size;
      countHost.textContent = '';
      U.clear(listHost);
      listHost.appendChild(h('div', { role: 'status', 'aria-live': 'polite', class: 'card-pad' }, tr('Loading results…')));
      ST.api.request('/api/results?' + params(true), { signal: controller.signal }).then(function (response) {
        if (!active || current !== revision) return;
        var meta = response.meta && response.meta.pagination;
        if (!Array.isArray(response.data) || !meta || meta.current_page !== page || meta.per_page !== size ||
            !Number.isInteger(meta.total) || meta.total < 0 || meta.last_page !== Math.max(1, Math.ceil(meta.total / size)) ||
            response.data.length > size) throw new Error(tr('Invalid pagination from the command center. Please retry.'));
        // Count and rows are separate server reads. An agent can add or delete results between them.
        var expected = Math.max(0, Math.min(size, meta.total - (page - 1) * size));
        var total = meta.total;
        if (response.data.length !== expected) {
          total = response.data.length < size ? (page - 1) * size + response.data.length : Math.max(total, page * size);
        }
        var pages = Math.max(1, Math.ceil(total / size));
        if (page > pages) { q.page = pages; draw(); return; }
        render(response.data.map(function (r) { return Object.assign({}, r, { ts: Date.parse(r.ts) }); }), total);
      }).catch(function (error) {
        if (!active || current !== revision || error.name === 'AbortError') return;
        countHost.textContent = '';
        U.clear(listHost);
        listHost.appendChild(h('div', { role: 'alert', class: 'card-pad' }, U.empty(tr('Could not load results'), error.message, U.btn(tr('Retry'), { onClick: draw }))));
      });
    }

    function filtered() {
      var from = Date.now() - ST.ranges[rangeKey];
      var rows = ST.results({ nodeIds: q.nodes, from: from, status: q.status, ispId: q.ispId });
      var text = q.text.trim().toLowerCase(), minD = q.minDown === '' ? null : +q.minDown, maxD = q.maxDown === '' ? null : +q.maxDown;
      rows = rows.filter(function (r) {
        if (q.failureClass && (r.status !== 'failed' || (r.failureClass || 'other') !== q.failureClass)) return false;
        if (minD != null && (r.down == null || r.down < minD)) return false;
        if (maxD != null && (r.down == null || r.down > maxD)) return false;
        if (text) {
          var s = ST.server(r.serverId), g = ST.geo(r.ip), n = ST.node(r.nodeId);
          var hay = [r.ip, s.name, s.city, g && g.city, g && g.isp, n.name, n.label, r.error].join(' ').toLowerCase();
          if (hay.indexOf(text) < 0) return false;
        }
        return true;
      });
      var dir = q.dir === 'asc' ? 1 : -1, key = q.sort;
      rows.sort(function (a, b) {
        var av, bv;
        if (key === 'node') { av = ST.node(a.nodeId).name; bv = ST.node(b.nodeId).name; }
        else if (key === 'server') { av = ST.server(a.serverId).city; bv = ST.server(b.serverId).city; }
        else { av = a[key]; bv = b[key]; }
        if (av == null && bv == null) return 0; if (av == null) return 1; if (bv == null) return -1;
        return (av < bv ? -1 : av > bv ? 1 : 0) * dir;
      });
      return rows;
    }

    function render(slice, total) {
      var pages = Math.max(1, Math.ceil(total / q.size));
      if (q.page > pages) { q.page = pages; draw(); return; }
      countHost.textContent = tr('{count} results', { count: F.num(total) });
      U.clear(listHost);
      listHost.appendChild(U.table({
        columns: [
          { key: 'ts', label: tr('Time'), sort: true, render: function (r) { return F.date(r.ts); } },
          { key: 'node', label: tr('Node'), sort: true, render: function (r) { var n = ST.node(r.nodeId); return h('span', { class: 'row' }, U.dot(ST.nodeColor(n)), n.name); } },
          { key: 'down', label: tr('Download'), sort: true, num: true, render: function (r) { return F.speed(r.down); } },
          { key: 'up', label: tr('Upload'), sort: true, num: true, render: function (r) { return F.speed(r.up); } },
          { key: 'bytesTotal', label: tr('Data used'), sort: false, render: function (r) { return tr('{down} down · {up} up · {total} total', { down: F.bytes(r.bytesDown), up: F.bytes(r.bytesUp), total: F.bytes(F.bytesTotal(r.bytesDown, r.bytesUp)) }); } },
          { key: 'ping', label: tr('Ping'), sort: true, num: true, render: function (r) { return F.ms(r.ping); } },
          { key: 'jitter', label: tr('Jitter'), sort: true, num: true, render: function (r) { return F.ms(r.jitter); } },
          { key: 'loss', label: tr('Loss'), sort: true, num: true, render: function (r) { return r.loss == null ? '—' : F.num(r.loss, 1) + '%'; } },
          { key: 'server', label: tr('Server'), sort: true, render: function (r) {
            if (r.serverId == null && !r.server) return '—';
            var s = r.server || ST.server(r.serverId), used = r.serverId == null && r.server ? r.server.id : r.serverId;
            var differs = r.pinnedServerId != null && used != null && Number(r.pinnedServerId) !== Number(used);
            return h('span', { class: 'row wrap' }, s.name + (s.city ? ', ' + s.city : ''), differs ? U.chip(tr('Different from pinned'), 'warn', 'alert') : null);
          } },
          { key: 'ip', label: tr('Public IP'), sort: true, render: function (r) { return h('span', { class: 'mono' }, r.ip); } },
          { key: 'status', label: tr('Status'), sort: true, render: U.resultStatus }],
        rows: slice, sortKey: q.sort, sortDir: q.dir, onSort: function (k) { if (q.sort === k) q.dir = q.dir === 'asc' ? 'desc' : 'asc'; else { q.sort = k; q.dir = k === 'ts' ? 'desc' : 'asc'; } q.page = 1; draw(); },
        onRow: function (r) { ST.openResult(r); }, rowAction: {
          column: 'ts', label: function (r) { var n = ST.node(r.nodeId); return n ? tr('Open result details for {name} at {time}', { name: n.name, time: F.date(r.ts) }) : tr('Open result details for unknown node at {time}', { time: F.date(r.ts) }); },
          onClick: function (r) { ST.openResult(r); }
        },
        empty: U.empty(tr('No results match'), tr('Try a wider time range or clear some filters.'), U.btn(tr('Clear filters'), { onClick: function () {
          q.allNodes = true; q.nodes = nodes.map(function (n) { return n.id; }); q.status = 'all'; q.failureClass = ''; q.ispId = ''; q.text = ''; q.minDown = ''; q.maxDown = ''; q.page = 1;
          if (statusSelect) statusSelect.value = 'all';
          if (classSelect) classSelect.value = '';
          if (ispSelect) ispSelect.value = '';
          if (minDownInput) minDownInput.value = '';
          if (maxDownInput) maxDownInput.value = '';
          if (searchInput) searchInput.value = '';
          Array.prototype.forEach.call(nodeBox.querySelectorAll('button'), function (button) { button.classList.remove('off'); button.setAttribute('aria-pressed', 'true'); });
          draw();
        } }))
      }));
      var pageSize = U.select([10, 25, 50, 100], q.size, function (v) { q.size = +v; q.page = 1; draw(); }, 'auto');
      pageSize.setAttribute('aria-label', tr('Rows per page'));
      var pager = h('div', { class: 'pager' },
        h('span', { class: 'row' }, tr('Rows per page'), pageSize),
        h('span', { class: 'muted tabnum' }, total ? tr('{start}–{end} of {total}', { start: F.count((q.page - 1) * q.size + 1), end: F.count(Math.min(total, q.page * q.size)), total: F.num(total) }) : tr('0 of 0')),
        h('span', { class: 'row' },
          U.btn('', { icon: 'chevron', size: 'sm', title: tr('Previous page'), disabled: q.page <= 1, onClick: function () { q.page--; draw(); } }),
          h('span', { class: 'tabnum' }, tr('Page {page} of {pages}', { page: F.count(q.page), pages: F.count(pages) })),
          U.btn('', { icon: 'chevron', size: 'sm', title: tr('Next page'), disabled: q.page >= pages, onClick: function () { q.page++; draw(); } })));
      pager.querySelectorAll('button')[0].firstChild.style.transform = 'rotate(180deg)';
      listHost.appendChild(pager);
    }

    var slotLayer = null, slotController = null;
    function utcValue(ms) { return new Date(ms).toISOString().slice(0, 16); }
    function utcTime(value) { return /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(value || '') ? Date.parse(value + ':00Z') : Number.NaN; }
    // Slot coverage is a separate export: one node, one engine and an explicit UTC window, independent of the result filters.
    function openSlots() {
      if (slotLayer) return;
      var now = Math.floor(Date.now() / 60000) * 60000, submit, errorHost = h('div');
      var s = { node: ST.node(q.nodes[0]) ? q.nodes[0] : nodes[0].id, engine: ST.selectedEngine === 'librespeed' ? 'librespeed' : 'ookla', from: utcValue(now - 7 * 86400000), to: utcValue(now) };
      function fail(message) { U.clear(errorHost); errorHost.appendChild(h('div', { role: 'alert' }, message)); }
      function timeField(label, key) {
        return U.field(label, U.input(s[key], function (v) { s[key] = v; }, { type: 'datetime-local', step: 60, 'aria-label': label }));
      }
      function send(layer) {
        if (slotController) return;
        var from = utcTime(s.from), to = utcTime(s.to);
        U.clear(errorHost);
        if (isNaN(from) || isNaN(to)) return fail(tr('Enter both UTC times.'));
        if (to <= from) return fail(tr('The end must be after the start.'));
        if (to - from > 31 * 86400000) return fail(tr('The range can be at most 31 days.'));
        if (to > Date.now()) return fail(tr('The end cannot be in the future.'));
        var current = slotController = new AbortController();
        submit.disabled = true;
        var query = new URLSearchParams({ node: s.node, engine: s.engine, from: new Date(from).toISOString(), to: new Date(to).toISOString() });
        var filename = 'speedtest-slot-coverage-' + s.engine + '-' + s.from.slice(0, 10) + '.csv';
        ST.api.slotsCSV(query, { signal: current.signal }).then(function (blob) {
          if (slotController !== current) return;
          slotController = null;
          U.download(filename, blob, 'text/csv');
          layer.close();
        }, function () {
          if (slotController !== current) return;
          slotController = null; submit.disabled = false;
          fail(tr('Could not export slot coverage. Please retry.'));
        });
      }
      slotLayer = U.modal({
        title: tr('Export slot coverage'),
        onClose: function () { if (slotController) slotController.abort(); slotController = null; slotLayer = null; },
        body: h('div', { class: 'stack' },
          h('p', { class: 'muted' }, tr('One node and one engine over an explicit UTC window of at most 31 days. The result filters on this page do not apply.')),
          U.field(tr('Coverage node'), U.select(nodes.map(function (n) { return { value: n.id, label: n.name }; }), s.node, function (v) { s.node = v; })),
          U.field(tr('Coverage engine'), U.select([{ value: 'ookla', label: 'Ookla' }, { value: 'librespeed', label: 'LibreSpeed' }], s.engine, function (v) { s.engine = v; })),
          timeField(tr('From (UTC)'), 'from'), timeField(tr('To (UTC)'), 'to'), errorHost),
        actions: function (layer) {
          submit = U.btn(tr('Download CSV'), { icon: 'download', variant: 'primary', onClick: function () { send(layer); } });
          return [U.btn(tr('Cancel'), { onClick: function () { layer.close(); } }), submit];
        }
      });
    }

    root.appendChild(ST.engineSelector());
    var headActions = [U.btn(tr('Export CSV'), { icon: 'download', onClick: function () {
      var name = 'speedtest-results-' + new Date().toISOString().slice(0, 10) + '.csv';
      if (ST.demo) { var rows = filtered(); U.download(name, ST.csv(rows), 'text/csv'); U.toast(tr('Exported {count} results', { count: rows.length })); return; }
      U.clear(exportError);
      ST.api.resultsCSV(params(false)).then(function (blob) { if (active) U.download(name, blob, 'text/csv'); }).catch(function () {
        if (!active) return;
        U.clear(exportError);
        exportError.appendChild(h('div', { role: 'alert' }, tr('Could not export results. Please retry.')));
      });
    } })];
    var exportError = h('div');
    if (!ST.demo && nodes.length) headActions.push(U.btn(tr('Export slot coverage'), { icon: 'download', onClick: function () { openSlots(); } }));
    if (ST.can.write()) headActions.push(U.btn(tr('Run tests'), { icon: 'play', variant: 'primary', onClick: function () { U.runTestDialog(nodes.filter(function (n) { return n.enabled; }).map(function (n) { return n.id; })); } }));
    root.appendChild(U.pageHead(tr('Results'), tr('Every speed test, newest first. Click a row for all the details.'), headActions));

    root.appendChild(exportError);
    /* filter bar */
    var nodeBox = h('div', { class: 'legend' });
    nodes.forEach(function (n) {
      var on = q.nodes.indexOf(n.id) >= 0;
      var b = h('button', { type: 'button', class: on ? '' : 'off', 'aria-pressed': on, onClick: function () {
        q.allNodes = false; var i = q.nodes.indexOf(n.id); if (i >= 0) q.nodes.splice(i, 1); else q.nodes.push(n.id);
        b.classList.toggle('off', q.nodes.indexOf(n.id) < 0); b.setAttribute('aria-pressed', q.nodes.indexOf(n.id) >= 0); q.page = 1; draw();
      } }, U.dot(ST.nodeColor(n)), n.name);
      nodeBox.appendChild(b);
    });
    var filters = h('div', { class: 'card card-pad mb stack' },
      h('div', { class: 'row wrap between' },
        h('div', { class: 'row wrap' },
          U.rangeSelect(rangeKey, function (v) { q.range = v; rangeKey = v; q.page = 1; draw(); }),
          (statusSelect = U.select([{ value: 'all', label: tr('Any status') }, { value: 'ok', label: tr('OK') }, { value: 'degraded', label: tr('Degraded') }, { value: 'failed', label: tr('Failed') }], q.status, function (v) { q.status = v; q.page = 1; draw(); }, 'auto')),
          (classSelect = U.select([{ value: '', label: tr('Any failure class') }].concat(['rate_limited', 'no_network', 'server_unreachable', 'engine_missing', 'timeout', 'other'].map(function (value) { return { value: value, label: U.failureClassLabel(value) }; })), q.failureClass, function (v) { q.failureClass = v; q.page = 1; draw(); }, 'auto')),
          h('div', { style: 'min-width:190px' }, U.field(tr('ISP'), (ispSelect = U.select([{ value: '', label: tr('Any ISP') }].concat(ST.ispOptions()), q.ispId, function (v) {
            q.ispId = v; q.page = 1; draw();
          }, 'auto')))),
          h('div', { style: 'width:190px' }, U.suffix((minDownInput = U.input(q.minDown, function (v) { q.minDown = v; q.page = 1; draw(); }, { type: 'number', min: 0, placeholder: tr('Min download'), 'aria-label': tr('Minimum download') })), 'Mbps')),
          h('div', { style: 'width:190px' }, U.suffix((maxDownInput = U.input(q.maxDown, function (v) { q.maxDown = v; q.page = 1; draw(); }, { type: 'number', min: 0, placeholder: tr('Max download'), 'aria-label': tr('Maximum download') })), 'Mbps')),
          h('div', { style: 'width:280px;position:relative' }, (searchInput = U.input(q.text, function (v) { q.text = v; q.page = 1; draw(); }, { type: 'search', placeholder: tr('Search IP, server, city, error'), 'aria-label': tr('Search results') })))),
        countHost),
      nodeBox);
    statusSelect.setAttribute('aria-label', tr('Result status'));
    classSelect.setAttribute('aria-label', tr('Failure class'));
    root.appendChild(filters);
    root.appendChild(h('div', { class: 'card' }, listHost));
    draw();
    return function () { active = false; revision++; if (controller) controller.abort(); if (slotLayer) slotLayer.close(); };
  };
})();
