/* Alerts: rules and events. */
(function () {
  'use strict';
  // Real mode returns promises that settle when the center has confirmed the change; demo mode returns nothing.
  function friendly(error) {
    if (error.status === 412) return tr('This was changed elsewhere. Reload the page and try again.');
    if (error.status === 409) return tr('This conflicts with the current state. Reload the page and try again.');
    if (error.status === 422) return tr('Some values are not valid. Check them and try again.');
    return error.message;
  }
  function settle(result, ok, fail) {
    if (result && typeof result.then === 'function') return result.then(ok, fail || function (error) { (/** @type {any} */ (window)).ST.ui.toast(friendly(error), 'error'); });
    return ok(result);
  }
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt;
  var tr = ST.i18n.t;
  // JOOST-219: test.overdue and test.on_schedule alerts may carry schedule metadata; rows without valid metadata keep their stored title and detail.
  var SCHEDULE_ENGINES = { ookla: 'Ookla', librespeed: 'LibreSpeed' }, RFC3339_UTC = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z$/;
  function scheduleMs(v) { return typeof v === 'number' ? v : typeof v === 'string' ? Date.parse(v) : v instanceof Date ? v.getTime() : Number.NaN; }
  function scheduleCopy(e) {
    var s = e && e.schedule;
    if (!s || typeof s !== 'object' || (s.event !== 'test.overdue' && s.event !== 'test.on_schedule') || (e.event != null && e.event !== s.event)) return null;
    if (!Object.prototype.hasOwnProperty.call(SCHEDULE_ENGINES, s.engine) || (s.kind !== 'never_measured' && s.kind !== 'late')) return null;
    var due = typeof s.dueAt === 'string' && RFC3339_UTC.test(s.dueAt) ? Date.parse(s.dueAt) : Number.NaN;
    var back = s.event === 'test.on_schedule', ongoing = !back && !e.resolvedAt;
    // Ongoing counts to now, a resolved overdue to its resolution, a return to schedule to its own time; clock offsets never show as negative.
    var end = ongoing ? Date.now() : scheduleMs(back ? e.ts : e.resolvedAt);
    if (!isFinite(due) || !isFinite(end)) return null;
    var first = s.kind === 'never_measured', v = { engine: SCHEDULE_ENGINES[s.engine], due: F.date(due, 'full'), age: F.dur(Math.max(0, end - due)) };
    var detail;
    if (ongoing) {
      detail = first ? tr('The first {engine} test was due {due}. The incident remains open ({age} since due).', v) : tr('The next {engine} test was due {due}. The incident remains open ({age} since due).', v);
    } else if (back) {
      detail = tr('The {engine} schedule resumed after {age} overdue. The affected slot was due {due}.', v);
    } else {
      detail = tr('The {engine} test was due {due}.', v);
    }
    return { title: back ? tr('{engine} tests back on schedule', v) : tr('{engine} test overdue', v), detail: detail };
  }
  var q = { tab: 'events', ongoing: '', unacked: 'true', sev: 'all', ispId: '', page: 1, cursors: [] };
  // Activity pages newest first; each later page continues after the last alert shown (q.cursors[page]), so alerts that
  // arrive, are acknowledged or resolve elsewhere never shift a page. A newer request discards older answers.
  // bulk is the one pending bulk acknowledgement (preview request and confirmation dialog), or null. renders counts
  // renders of this page so its cleanup can tell a refresh of Activity from leaving it.
  var PAGE = 25, listRun = 0, listController = null, openTotal = null, pagerFocus = null, bulk = null, renders = 0;
  var METRICS = [
    { value: 'down_pct', threshold: 50, get label() { return tr('Download (% of expected)'); }, unit: '%', ops: ['<'] },
    { value: 'up_pct', threshold: 50, get label() { return tr('Upload (% of expected)'); }, unit: '%', ops: ['<'] },
    { value: 'ping', threshold: 60, get label() { return tr('Latency'); }, unit: 'ms', ops: ['>'] },
    { value: 'jitter', threshold: 20, get label() { return tr('Jitter'); }, unit: 'ms', ops: ['>'] },
    { value: 'loss', threshold: 2, get label() { return tr('Packet loss'); }, unit: '%', ops: ['>'] },
    { value: 'failed', threshold: 1, get label() { return tr('Test fails'); }, unit: '', ops: [] },
    { value: 'ip_changed', threshold: 1, get label() { return tr('Public IP changes'); }, unit: '', ops: [] },
    { value: 'offline', threshold: 1, get label() { return tr('Node offline'); }, unit: '', ops: [] }];
  var SEV = [{ value: 'info', get label() { return tr('Info'); } }, { value: 'warn', get label() { return tr('Warning'); } }, { value: 'crit', get label() { return tr('Critical'); } }];

  function metric(name) {
    return METRICS.find(function (item) { return item.value === name; });
  }

  // The demo simulates results but no heartbeats, so it cannot evaluate offline rules. Offer offline only in the real
  // app, but keep an existing demo offline rule legible in its editor.
  function metricOptions(current) {
    return METRICS.filter(function (item) { return !ST.demo || item.value !== 'offline' || item.value === current; });
  }

  // A 409 means the rule changed since the user saw it: load the newest rule instead of keeping the stale view.
  function reloadAfter(error) {
    if (error && error.status === 409 && ST.load) ST.load();
    else ST.refresh();
  }

  function selectMetric(rule, name) {
    var selected = metric(name);
    rule.metric = name;
    rule.op = selected.ops[0] || '=';
    rule.value = selected.threshold;
    rule.forTests = selected.ops.length || name === 'failed' ? 3 : 1;
  }

  // The store reloads confirmed changes. Never change its snapshot while a
  // request is pending, or a rejected toggle would become the next edit's input.
  var pendingToggles = new Map();
  function toggleRule(rule, enabled) {
    var change = Symbol();
    pendingToggles.set(rule.id, change);
    function finish(error) {
      if (pendingToggles.get(rule.id) !== change) return;
      pendingToggles.delete(rule.id);
      if (error) {
        reloadAfter(error);
        U.toast(friendly(error), 'error');
        return;
      }
      U.toast(enabled ? tr('{name} turned on', { name: rule.name }) : tr('{name} turned off', { name: rule.name }));
    }
    settle(ST.setRuleEnabled(rule, enabled), function () { finish(null); }, finish);
  }

  function streakInput(rule) {
    return U.input(rule.forTests, function (v) { rule.forTests = v === '' ? null : +v; }, { type: 'number', min: 1, max: 1000 });
  }

  function validateRule(rule) {
    if (!rule.name.trim()) return tr('Give the rule a name.');
    if (Array.from(rule.name.trim()).length > 200) return tr('Use at most 200 characters for the rule name.');
    if (rule.nodes !== 'all' && !rule.nodes.length) return tr('Choose at least one node.');
    if (!rule.channels.length) return tr('Choose at least one way to be notified.');
    return thresholdProblem(rule);
  }

  function thresholdProblem(rule) {
    if (!Number.isInteger(rule.forTests) || rule.forTests < 1 || rule.forTests > 1000) return tr('Enter a whole number of tests from 1 to 1000.');
    if (!Number.isFinite(rule.value) || rule.value < 0) return tr('Enter a threshold.');
    if (rule.metric === 'loss' && rule.value > 100) return tr('Packet loss cannot exceed 100%.');
    return null;
  }

  function ruleDialog(rule) {
    var isNew = !rule;
    var r = rule ? structuredClone(rule) : { id: '', name: '', metric: 'down_pct', op: '<', value: 50, forTests: 3, nodes: 'all', severity: 'warn', channels: ['email'], enabled: true };
    var body = h('div', { class: 'stack' }), err = h('div', { role: 'alert' });
    function draw() {
      U.clear(body);
      U.clear(err);
      var m = metric(r.metric);
      body.appendChild(U.field(tr('Name'), U.input(r.name, function (v) { r.name = v; }, { placeholder: tr('e.g. Evening slowdown') })));
      body.appendChild(U.field(tr('Alert me when'), U.select(metricOptions(rule && rule.metric), r.metric, function (v) { selectMetric(r, v); draw(); })));
      if (m.ops.length) body.appendChild(h('div', { class: 'field-row' },
        U.field(tr('Threshold'), U.suffix(U.input(r.value, function (v) { r.value = v === '' ? null : +v; }, { type: 'number', min: 0, step: 'any' }), m.unit === '%' ? '%' : 'ms')),
        U.field(tr('For this many tests in a row'), streakInput(r), tr('Avoids alerts from one odd result.'))));
      else if (r.metric === 'failed') body.appendChild(U.field(tr('Number of failed tests in a row'), streakInput(r)));
      else body.appendChild(h('p', { class: 'hint' },
        r.metric === 'ip_changed' ? tr('One alert per public IP change. No threshold required.') : ST.ruleText(r)));
      var all = r.nodes === 'all';
      body.appendChild(U.field(tr('Applies to'), h('div', { class: 'stack', style: 'gap:8px' },
        h('label', { class: 'check' }, h('input', { type: 'radio', name: 'scope', checked: all, onChange: function () { r.nodes = 'all'; draw(); } }), tr('All nodes')),
        h('label', { class: 'check' }, h('input', { type: 'radio', name: 'scope', checked: !all, onChange: function () { r.nodes = ST.nodes().map(function (n) { return n.id; }); draw(); } }), tr('Only some nodes')),
        !all ? h('div', { class: 'legend', style: 'margin-left:24px' }, ST.nodes().map(function (n) {
          var on = r.nodes.indexOf(n.id) >= 0;
          return h('button', { type: 'button', class: on ? '' : 'off', 'aria-pressed': on, onClick: function (e) { var i = r.nodes.indexOf(n.id); if (i >= 0) r.nodes.splice(i, 1); else r.nodes.push(n.id); e.currentTarget.classList.toggle('off', i >= 0); e.currentTarget.setAttribute('aria-pressed', i < 0); } }, U.dot(ST.nodeColor(n)), n.name);
        })) : null)));
      body.appendChild(h('div', { class: 'field-row' },
        U.field(tr('Importance'), U.select(SEV, r.severity, function (v) { r.severity = v; })),
        U.field(tr('Notify by'), h('div', { class: 'row wrap', style: 'gap:12px;min-height:34px' }, ['email', 'telegram', 'slack', 'webhook'].map(function (c) {
          return h('label', { class: 'check' }, h('input', { type: 'checkbox', checked: r.channels.indexOf(c) >= 0, onChange: function (e) { var i = r.channels.indexOf(c); if (e.target.checked && i < 0) r.channels.push(c); if (!e.target.checked && i >= 0) r.channels.splice(i, 1); } }), tr({ email: 'Email', telegram: 'Telegram', slack: 'Slack', webhook: 'Webhook' }[c]));
        })))));
      body.appendChild(err);
    }
    function actions(layer) {
      var label = isNew ? tr('Create rule') : tr('Save rule');
      var submit = U.btn(label, { variant: 'primary', onClick: save });
      function busy(pending) {
        // Keep the action focusable while the draft is locked. Escape and Cancel still dismiss.
        body.inert = pending;
        submit.setAttribute('aria-disabled', String(pending));
        submit.textContent = pending ? tr('Saving rule…') : label;
      }
      async function save() {
        if (body.inert) return;
        U.clear(err);
        var problem = validateRule(r);
        if (problem) { err.appendChild(U.callout(problem, 'crit', 'alert')); return; }
        r.name = r.name.trim();
        submit.focus();
        busy(true);
        try {
          await ST.saveRule(r, rule);
        } catch (error) {
          if (!layer.el.isConnected) { U.toast(friendly(error), 'error'); return; }
          busy(false);
          err.appendChild(U.callout(friendly(error), 'crit', 'alert'));
          return;
        }
        layer.close();
        U.toast(isNew ? tr('Rule created') : tr('Rule saved'));
      }
      return [U.btn(tr('Cancel'), { onClick: layer.close }), submit];
    }
    draw();
    U.modal({ title: isNew ? tr('New alert rule') : tr('Edit alert rule'), wide: true, body: body, actions: actions });
  }

  // A changed filter is a new scope: start at its first page and forget the cursors of the old one.
  function rescope(key, value) {
    cancelBulk();
    q[key] = value;
    q.page = 1;
    q.cursors = [];
    ST.refresh();
  }

  // No asOf: reads are unbounded and the center pins previews to the later of its clock and the newest matching alert, never the browser's.
  function eventFilter() {
    return { severity: q.sev === 'all' ? '' : q.sev, isp: q.ispId, ongoing: q.ongoing === '' ? null : q.ongoing === 'true',
      unacked: q.unacked === '' ? null : q.unacked === 'true', cursor: q.page > 1 ? q.cursors[q.page] || null : null };
  }

  function scopeKey() { return JSON.stringify([q.sev, q.ispId, q.ongoing, q.unacked]); }

  function loadEvents(card, draw) {
    var run = ++listRun, filter = eventFilter();
    if (listController) listController.abort();
    listController = new AbortController();
    var options = { signal: listController.signal };
    var unacked = Object.assign({}, filter, { severity: '', isp: '', ongoing: null, unacked: true, cursor: null });
    Promise.all([ST.listEvents(filter, q.page, PAGE, options), ST.listEvents(unacked, 1, 1, options)]).then(function (pages) {
      if (run !== listRun || !card.isConnected) return;
      var list = pages[0];
      if (q.page > list.lastPage || openTotal !== pages[1].total) {
        q.page = Math.min(q.page, list.lastPage);
        openTotal = pages[1].total;
        ST.refresh();
        return;
      }
      card.removeAttribute('aria-busy');
      U.clear(card);
      draw(list);
      if (pagerFocus) { var target = document.getElementById(pagerFocus); pagerFocus = null; if (target) target.focus(); }
    }, function (error) {
      if (run !== listRun || !card.isConnected || (error && error.name === 'AbortError')) return;
      card.removeAttribute('aria-busy');
      U.clear(card);
      card.appendChild(U.callout(friendly(error), 'crit', 'alert'));
    });
  }

  function pager(list) {
    function step(id, label, page, off, cursor) {
      var button = U.btn(label, { id: id, size: 'sm', onClick: function () {
        if (off) return;
        pagerFocus = id;
        if (cursor) q.cursors[page] = cursor;
        q.page = page;
        ST.refresh();
      } });
      // Stay focusable at either end so keyboard focus is not lost on the first or last page.
      button.setAttribute('aria-disabled', String(off));
      return button;
    }
    var pageVars = countVars(list.total, { page: F.count(q.page), pages: F.count(list.lastPage) });
    return h('nav', { class: 'row wrap', style: 'gap:8px;padding-top:10px;align-items:center', 'aria-label': tr('Alert pages') },
      step('alerts-prev', tr('Previous page'), q.page - 1, q.page <= 1),
      h('span', { class: 'muted', role: 'status' }, list.total === 1 ? tr('Page {page} of {pages} · {count} alert', pageVars) : tr('Page {page} of {pages} · {count} alerts', pageVars)),
      step('alerts-next', tr('Next page'), q.page + 1, q.page >= list.lastPage, list.next));
  }

  // Variables for a localized count message: the given vars plus {count}, with every number formatted.
  // Callers pick the literal singular or plural key themselves so every key stays statically visible.
  function countVars(n, vars) {
    return Object.assign({}, vars, { count: F.count(n) });
  }

  // Ends the pending bulk acknowledgement: aborts its preview request and closes its dialog. Nothing is written and no
  // new preview is requested; the user starts again from the button.
  function cancelBulk() {
    var flow = bulk;
    if (!flow) return;
    bulk = null;
    flow.controller.abort();
    if (flow.layer) flow.layer.close();
  }

  // Bulk acknowledgement: preview what matches the current filters, confirm that exact list, then send only those IDs.
  // Leaving Activity, switching tabs or changing a filter cancels it (see cancelBulk); a refresh of the same view keeps it.
  function ackMatching() {
    cancelBulk();
    var filter = eventFilter(), flow = { scope: scopeKey(), controller: new AbortController(), layer: null };
    bulk = flow;
    function current() { return bulk === flow && q.tab === 'events' && flow.scope === scopeKey(); }
    settle(ST.previewAck(filter, { signal: flow.controller.signal }), function (preview) {
      if (!current()) { if (bulk === flow) cancelBulk(); return; }
      var n = preview.ids.length;
      if (!preview.total || !n) { bulk = null; U.toast(tr('No unacknowledged alerts match these filters.')); return; }
      var text = preview.truncated
        ? tr('{total} unacknowledged alerts match these filters. The first {count} are acknowledged now; repeat to acknowledge the rest.', { total: F.count(preview.total), count: F.count(n) })
        : (n === 1 ? tr('{count} unacknowledged alert matches these filters and will be acknowledged.', countVars(n)) : tr('{count} unacknowledged alerts match these filters and will be acknowledged.', countVars(n)));
      flow.layer = U.modal({
        title: tr('Acknowledge matching alerts?'), body: h('p', null, text),
        onClose: function () { if (bulk === flow) bulk = null; },
        actions: function (layer) {
          return [U.btn(tr('Cancel'), { onClick: layer.close }), U.btn(tr('Acknowledge {count}', { count: F.count(n) }), { variant: 'primary', onClick: function () {
            if (!current()) { layer.close(); return; }
            bulk = null;
            layer.close();
            sendSelection(filter, preview);
          } })];
        }
      });
    }, function (error) {
      if (bulk !== flow || (error && error.name === 'AbortError')) return;
      bulk = null;
      U.toast(friendly(error), 'error');
    });
  }

  // Sends the confirmed IDs with the preview's filter and asOf. Only a count the center reported is shown.
  function sendSelection(filter, preview) {
    var n = preview.ids.length;
    settle(ST.ackSelected(Object.assign({}, filter, { asOf: preview.asOf }), preview.ids), function (job) {
      var done = job && Number.isInteger(job.acknowledged) && job.acknowledged >= 0 && job.acknowledged <= n ? job.acknowledged : null;
      if (done == null) U.toast(tr('The acknowledgement was sent, but the command center did not report how many alerts changed. The list shows the current state.'));
      else if (done === n) U.toast(done === 1 ? tr('{count} alert acknowledged', countVars(done)) : tr('{count} alerts acknowledged', countVars(done)));
      else if (done === 0) U.toast(n === 1 ? tr('The alert was not acknowledged. It changed elsewhere.') : tr('No alerts were acknowledged. They changed elsewhere.'));
      else U.toast(tr('{count} of {total} alerts acknowledged. The others changed elsewhere.', { count: F.count(done), total: F.count(n) }));
    });
  }

  ST.pages.alerts = function (root) {
    var write = ST.can.write(), mine = ++renders;
    // A refresh of the same view keeps a pending acknowledgement; another tab, another scope or lost write access ends it.
    if (bulk && (!write || q.tab !== 'events' || bulk.scope !== scopeKey())) cancelBulk();
    var rules = ST.rules();
    // The summary total is every unacknowledged alert. The list below still pages the filtered history on its own.
    var head = null, openCount = openTotal == null ? ST.openAlertTotal() : openTotal;
    if (write) head = [q.tab === 'rules' ? U.btn(tr('New rule'), { id: 'new-rule', icon: 'plus', variant: 'primary', onClick: function () { ruleDialog(null); } }) : U.btn(tr('Acknowledge all'), { icon: 'check', disabled: !openCount || q.unacked === 'false', onClick: ackMatching })];
    root.appendChild(U.pageHead(tr('Alerts'), tr('Get told when a connection slows down, drops, or changes address.'), head));
    root.appendChild(U.tabs([{ value: 'events', label: tr('Activity'), count: openCount }, { value: 'rules', label: tr('Rules'), count: rules.length }], q.tab, function (v) { if (v !== q.tab) cancelBulk(); q.tab = v; ST.refresh(); }));

    if (q.tab === 'events') {
      var filt = h('div', { class: 'row wrap mb' },
        U.select([{ value: 'all', label: tr('Any importance') }].concat(SEV), q.sev, function (v) { rescope('sev', v); }, 'auto'),
        h('div', { style: 'min-width:170px' }, U.field(tr('Ongoing'), U.select([{ value: '', label: tr('Ongoing or ended') }, { value: 'true', label: tr('Only ongoing') }, { value: 'false', label: tr('Only ended') }], q.ongoing, function (v) { rescope('ongoing', v); }, 'auto'))),
        h('div', { style: 'min-width:190px' }, U.field(tr('Acknowledgement'), U.select([{ value: '', label: tr('Acknowledged or not') }, { value: 'true', label: tr('Only unacknowledged') }, { value: 'false', label: tr('Only acknowledged') }], q.unacked, function (v) { rescope('unacked', v); }, 'auto'))),
        h('div', { style: 'min-width:190px' }, U.field(tr('ISP'), U.select([{ value: '', label: tr('Any ISP') }].concat(ST.ispOptions()), q.ispId, function (v) {
          rescope('ispId', v);
        }, 'auto'))));
      filt.querySelector('select').setAttribute('aria-label', tr('Filter by importance'));
      root.appendChild(filt);
      var card = h('div', { class: 'card card-pad', 'aria-busy': 'true' }, h('p', { class: 'muted' }, tr('Loading alerts…')));
      loadEvents(card, function (list) {
      var unackedOnly = q.unacked === 'true';
      if (!list.items.length) card.appendChild(U.empty(unackedOnly ? tr('All clear') : tr('No alerts'), unackedOnly ? tr('No unacknowledged alerts match. Choose “Acknowledged or not” to see past ones.') : tr('No alerts match these filters.')));
      list.items.forEach(function (e) {
        var si = ST.sevInfo(e.severity), n = ST.node(e.nodeId), sched = scheduleCopy(e);
        card.appendChild(h('div', { class: 'list-row' },
          h('div', { class: 'ev-ico ' + si.cls }, U.icon(si.icon, 15)),
          h('div', { class: 'grow' },
            h('div', { class: 'row wrap', style: 'gap:8px' }, h('b', null, sched ? sched.title : e.title), U.chip(si.label, si.cls), e.resolvedAt ? U.chip(tr('Resolved'), 'good', 'check') : (e.severity !== 'info' ? U.chip(tr('Ongoing'), 'warn') : null)),
            h('div', { class: 'muted' }, (function () { var when = F.date(e.ts, 'full'); if (n && e.resolvedAt) return tr('{name} · {time} · lasted {duration}', { name: n.name, time: when, duration: F.dur(e.resolvedAt - e.ts) }); if (n) return tr('{name} · {time}', { name: n.name, time: when }); if (e.resolvedAt) return tr('{time} · lasted {duration}', { time: when, duration: F.dur(e.resolvedAt - e.ts) }); return when; })()),
            h('div', { class: 'text-2' }, sched ? sched.detail : e.detail)),
          write ? (e.acked ? U.btn(tr('Reopen'), { size: 'sm', onClick: function () { settle(ST.ack(e.id, false), function () {}); } }) : U.btn(tr('Acknowledge'), { size: 'sm', icon: 'check', onClick: function () { settle(ST.ack(e.id), function () { U.toast(tr('Alert acknowledged')); }); } })) : null));
      });
      if (list.total) card.appendChild(pager(list));
      });
      root.appendChild(card);
    } else {
      var rc = h('div', { class: 'card card-pad alert-rules' });
      if (!rules.length) rc.appendChild(U.empty(tr('No rules'), tr('Create a rule to be alerted automatically.'), write ? U.btn(tr('New rule'), { id: 'new-rule-empty', focusFallback: 'new-rule', icon: 'plus', variant: 'primary', onClick: function () { ruleDialog(null); } }) : null));
      rules.forEach(function (r) {
        var si = ST.sevInfo(r.severity), scope = r.nodes === 'all' ? tr('All nodes') : r.nodes.map(function (id) { var n = ST.node(id); return n ? n.name : id; }).join(', ');
        rc.appendChild(h('div', { class: 'list-row' },
          write ? U.toggle(r.enabled, function (v) { toggleRule(r, v); }, tr('Enable {name}', { name: r.name })) : U.chip(r.enabled ? tr('On') : tr('Off'), r.enabled ? 'good' : ''),
          h('div', { class: 'grow' }, h('div', { class: 'row wrap', style: 'gap:8px' }, h('b', null, r.name), U.chip(si.label, si.cls)), h('div', { class: 'text-2' }, ST.ruleText(r)), h('div', { class: 'muted' }, scope + ' · ' + r.channels.join(', '))),
          write ? U.btn(tr('Edit'), { id: 'edit-rule-' + r.id, size: 'sm', icon: 'edit', onClick: function () { ruleDialog(r); } }) : null,
          write ? U.btn('', { size: 'sm', icon: 'trash', title: tr('Delete {name}', { name: r.name }), onClick: function () { U.confirm({ title: tr('Delete this rule?'), text: tr('“{name}” stops alerting. Past alerts from it disappear.', { name: r.name }), confirm: tr('Delete rule'), danger: true }).then(function (ok) { if (ok) settle(ST.deleteRule(r), function () { U.toast(tr('Rule deleted')); }, function (error) { reloadAfter(error); U.toast(friendly(error), 'error'); }); }); } }) : null));
      });
      root.appendChild(rc);
      root.appendChild(h('div', { class: 'mt alert-rules-info' }, U.callout(ST.demo ? tr('Rules are checked against every new result. Alerts in this preview are worked out from the sample data, so editing a rule changes the Activity tab immediately.') : tr('Speed and failure rules use consecutive tests. IP changes trigger once per change. Offline rules use the time since the last heartbeat.'), null, 'info')));
    }
    // app.js runs this before every render. If no render of this page follows, the user left Activity: end the pending
    // acknowledgement and the list request.
    return function () {
      Promise.resolve().then(function () {
        if (renders !== mine) return;
        cancelBulk();
        if (listController) { listController.abort(); listController = null; }
      });
    };
  };
})();
