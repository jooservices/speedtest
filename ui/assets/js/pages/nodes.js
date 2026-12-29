/* Nodes: list, add-node wizard (guided install), node detail with settings and agent controls. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt, S = ST.stats;
  var tr = ST.i18n.t;
  var detailTab = {}, planFocus = {}, nodeSettingDrafts = {}, engineScheduleDrafts = {}, engineScheduleBases = {}, engineScheduleEdited = {};
  /* One-shot request from the monthly report: open Settings and focus the ISP plan field once. Role checks still apply. */
  ST.openNodePlan = function (id) { detailTab[id] = 'settings'; planFocus[id] = true; };
  /* Plans load asynchronously. If the user has meanwhile focused another control, such as notes or a dialog,
     neither scroll nor steal focus. Proceed only when nothing, the body, the route root main#view (which app.js
     focuses during route transitions), or the plan field itself holds focus. */
  function focusPlanField(field) {
    var active = document.activeElement;
    var viewRoot = document.getElementById('view');
    if (active && active !== document.body && active !== document.documentElement && active !== viewRoot && !field.contains(active)) return;
    var control = field.querySelector('select, input, button');
    if (!control) return;
    if (field.scrollIntoView) field.scrollIntoView({ block: 'center' });
    control.focus();
  }
  // An engine draft keeps the persisted schedules it started from. A save is rejected when they changed since then.
  // A draft without user edits is rebuilt when the persisted schedules change, so redraws never show a stale copy.
  function engineScheduleSnapshot(n) { return ST.engineScheduleSnapshot ? ST.engineScheduleSnapshot(n) : undefined; }
  var engineGuards = {};
  function engineGuard(id) { return engineGuards[id] || (engineGuards[id] = ST.bandwidth.draftGuard()); }
  // Changes that alter how often an engine measures; offsets, servers and unavailable-but-off engines keep the direct save.
  function engineTrafficChanges(n, selected) {
    var saved = ST.engineSchedules(n), on = n.enabled !== false;
    var find = function (list, engine) { return list.filter(function (e) { return e.engine === engine; })[0]; };
    return ST.fleetEngines.map(function (choice) {
      var before = find(saved, choice.value), after = find(selected, choice.value);
      return { engine: choice.value, from: before ? +before.interval : null, to: after ? +after.interval : null, wasOn: on && !!(before && before.enabled), isOn: on && !!(after && after.enabled) };
    }).filter(function (c) { return c.wasOn !== c.isOn || (c.isOn && c.from !== c.to); });
  }
  function engineEdited(id) { engineScheduleEdited[id] = true; if (engineGuards[id]) engineGuards[id].retire(); }
  // Save captures the planned rows as text. The write sends that copy, and only while the same draft still holds
  // the same rows; edits, discards or replacements in the meantime need a new review instead of a write.
  function engineIntent(n, rows) {
    var draft = engineScheduleDrafts[n.id], planned = JSON.stringify(rows);
    var read = function () { return JSON.stringify([n.enabled !== false, rows]); }, captured = read();
    return {
      payload: function () { return JSON.parse(planned); },
      current: function () { return engineScheduleDrafts[n.id] === draft && read() === captured; }
    };
  }
  function editedDuringReviewError() {
    var error = /** @type {any} */ (new Error(tr('Engine schedules were edited during the review. Review them again.')));
    error.edited = true;
    return error;
  }
  // A stale or edited draft is refused before the preview; the write runs once, only after the confirmation.
  function reviewEngineChanges(n, selected, reviewed, intent) {
    intent = intent || engineIntent(n, selected);
    if (!intent.current()) return Promise.reject(editedDuringReviewError());
    if (reviewed !== engineScheduleSnapshot(n)) return Promise.reject(ST.bandwidth.staleScheduleError());
    var used = false, commit = function () {
      if (used || !intent.current()) return Promise.reject(editedDuringReviewError());
      if (reviewed !== engineScheduleSnapshot(n)) return Promise.reject(ST.bandwidth.staleScheduleError());
      used = true;
      return ST.saveEngineSchedules(n.id, intent.payload(), reviewed);
    };
    var changes = engineTrafficChanges(n, intent.payload()), guard = engineGuard(n.id);
    if (!changes.length) return commit().then(function () { return 'saved'; });
    return ST.bandwidth.reviewScheduleChange(guard, guard.stage(), n, changes, commit);
  }
  function engineScheduleDraft(n) {
    if (engineScheduleDrafts[n.id] && !engineScheduleEdited[n.id] && engineScheduleBases[n.id] !== engineScheduleSnapshot(n)) discardEngineDraft(n.id);
    if (!engineScheduleDrafts[n.id]) {
      engineScheduleDrafts[n.id] = ST.engineSchedules(n).map(function (e) { return Object.assign({}, e); });
      engineScheduleBases[n.id] = engineScheduleSnapshot(n);
    }
    return engineScheduleDrafts[n.id];
  }
  function discardEngineDraft(id) { if (engineGuards[id]) engineGuards[id].retire(); delete engineScheduleDrafts[id]; delete engineScheduleBases[id]; delete engineScheduleEdited[id]; if (ST.bandwidth) ST.bandwidth.clearDrafts(id); }
  // Keeps a variable bold inside one translated sentence.
  function boldHost(text, host) {
    var at = host ? text.indexOf(host) : -1;
    if (at < 0) return text;
    return [text.slice(0, at), h('b', null, host), text.slice(at + host.length)];
  }

  /* ---------- List ---------- */
  ST.pages.nodes = function (root) {
    var nodes = ST.nodes(), now = Date.now();
    var write = ST.can.write();
    root.appendChild(U.pageHead(tr('Nodes'), tr('A node is a machine that measures one internet connection. Add as many as you need.'),
      write ? [U.btn(tr('Add a node'), { icon: 'plus', variant: 'primary', onClick: function () { openWizard(); } })] : null));
    if (!nodes.length) {
      root.appendChild(U.card(null, null, U.empty(tr('No nodes yet'), tr('Add a node and the app installs a small program on that machine for you.'), write ? U.btn(tr('Add your first node'), { icon: 'plus', variant: 'primary', onClick: openWizard }) : null)));
      return;
    }
    var rows = nodes.map(function (n) { var last = ST.freshestResult(n, n.latest, ST.latest(n.id)); return { n: n, last: last, sum: S.nodeSummary(n.id, now - ST.ranges[ST.settings().range], now) }; });
    root.appendChild(h('div', { class: 'card' }, U.table({
      columns: [
        { key: 'name', label: tr('Node'), render: function (r) { return h('div', null, h('div', { class: 'row', style: 'font-weight:650' }, U.dot(ST.nodeColor(r.n)), r.n.name), h('div', { class: 'muted' }, r.n.label)); } },
        { key: 'status', label: tr('Status'), render: function (r) { return ST.connectivityChip(r.n, r.last); } },
        { key: 'exp', label: tr('Expected'), num: true, render: function (r) { return F.speed(r.n.expectedDown) + ' / ' + F.speed(r.n.expectedUp); } },
        { key: 'avg', label: tr('Average {range}', { range: ST.settings().range }), num: true, render: function (r) { return r.sum.down.mean == null ? '—' : tr('{speed} ({percent}% of expected)', { speed: F.speed(r.sum.down.mean), percent: F.num(r.sum.downPct, 0) }); } },
        { key: 'avgup', label: tr('Upload {range}', { range: ST.settings().range }), num: true, render: function (r) { return r.sum.up.mean == null ? '—' : tr('{speed} ({percent}% of expected)', { speed: F.speed(r.sum.up.mean), percent: F.num(r.sum.upPct, 0) }); } },
        { key: 'ping', label: tr('Latency'), num: true, render: function (r) { return F.ms(r.sum.ping.median); } },
        { key: 'ip', label: tr('Public IP'), render: function (r) { return h('span', { class: 'mono' }, r.last ? r.last.ip : '—'); } },
        { key: 'seen', label: tr('Last test'), render: function (r) { return r.last ? F.rel(r.last.ts) : tr('Never'); } },
        { key: 'agent', label: tr('Agent'), render: function (r) { return h('span', { class: 'mono' }, r.n.agent ? 'v' + r.n.agent : '—'); } }].concat(write ? [
        { key: 'act', label: '', render: function (r) { return h('span', { class: 'row', style: 'justify-content:flex-end' }, U.btn('', { icon: 'play', size: 'sm', title: tr('Run a test on {name}', { name: r.n.name }), onClick: function (e) { e.stopPropagation(); U.runTestDialog([r.n.id]); } })); } }] : []),
      rows: rows, cards: true, onRow: function (r) { location.hash = '#/nodes/' + r.n.id; }, rowAction: {
        column: 'name', href: function (r) { return '#/nodes/' + r.n.id; }
      }
    })));
    root.appendChild(h('div', { class: 'mt' }, U.callout(tr('Each node works on its own. It only needs to know how fast its connection should be; it does not need to know what kind of connection it is attached to.'), null, 'info')));
  };

  /* ---------- Add-node wizard ---------- */
  function validIp(v) { return /^(\d{1,3}\.){3}\d{1,3}$/.test(v) && v.split('.').every(function (p) { return +p <= 255; }); }
  function validHost(v) { return validIp(v) || /^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$/i.test(v); }

  function shellArgument(value) {
    return "'" + String(value).replace(/'/g, "'\\''") + "'";
  }

  // Same syntax as the SSH form's install command.
  function installCommand(token, name) {
    var center = ST.settings().centerUrl || location.origin;
    return 'curl -fsSL -- ' + shellArgument(center + '/install.sh') + ' | sudo sh -s -- \\\n  --token '
      + shellArgument(token) + ' \\\n  --name ' + shellArgument(name);
  }

  function openWizard() {
    var d = { name: '', label: '', down: '', up: '', method: 'ssh', host: '', port: '22', user: '', auth: 'password', secret: '', sudoSecret: '', iface: '', createKey: null, createSig: null };
    var step = 0, body = h('div'), steps = h('div', { class: 'steps', 'aria-hidden': 'true' }, [0, 1, 2, 3].map(function () { return h('span'); }));
    var errBox = h('div');
    var timers = [], layer;
    var token = ST.settings().enrollToken, real = !ST.demo, enrolled = null;
    var startedAt = Date.now(), resumedCommand = '', resumedWait = false;
    var pending = real && ST.session.pendingNodeSetup(), resuming = false;
    var recovering = real && ST.session.nodeSetup();
    function rememberSetup(commandID, notification, activating) {
      if (!real) return;
      if (notification === undefined) {
        var saved = ST.session.nodeSetup();
        notification = saved && saved.nodeId === created.id ? saved.notification : null;
      }
      var setup = { nodeId: created.id, commandId: commandID, startedAt: startedAt };
      if (notification) setup.notification = { channel: notification.channel, id: notification.id };
      if (activating) setup.activating = true;
      ST.session.saveNodeSetup(setup);
    }
    function adoptSetup(setup, fromReceipt) {
      created = { id: setup.nodeId };
      startedAt = setup.startedAt;
      resumedCommand = setup.commandId;
      resumedWait = !setup.commandId && !setup.notification;
      if (fromReceipt) rememberSetup(setup.commandId, setup.notification || null);
      step = 3; render();
    }
    function discardPendingSetup() {
      if (pending) ST.session.clearPendingNodeSetup(pending);
      pending = ST.session.pendingNodeSetup();
      render();
    }
    function resumeSetup(event) {
      if (resuming) return;
      if (!pending) {
        if (recovering) adoptSetup(recovering, false);
        return;
      }
      var attempt = pending, ownerID = ST.session.user()?.id;
      var button = event.currentTarget;
      resuming = true; button.disabled = true; error(null);
      ST.api.creationReceipt(attempt.fingerprint).then(function (reply) {
        if (!body.isConnected || ST.session.user()?.id !== ownerID) return;
        resuming = false; button.disabled = false;
        var id = reply.data?.nodeId;
        if (!id) {
          error(tr('The command center returned an invalid response. Please retry.'));
          return;
        }
        if (!ST.session.clearPendingNodeSetup(attempt)) { render(); return; }
        pending = null;
        var saved = ST.session.nodeSetup();
        if (saved && saved.nodeId === id) adoptSetup(saved, false);
        else adoptSetup({ nodeId: id, commandId: '', startedAt: attempt.startedAt }, true);
      }, function (failure) {
        if (!body.isConnected || ST.session.user()?.id !== ownerID) return;
        resuming = false; button.disabled = false;
        error(failure.status === 404 ? tr('No record of the previous setup was found. It may still be finishing, or its record may have expired, so a node may already exist. Look again, check the node list, and discard only if you accept starting over.') : failure.message);
      });
    }
    function forgetSavedSetup(nodeID) {
      var saved = ST.session.nodeSetup();
      if (saved && saved.nodeId === nodeID) ST.session.saveNodeSetup(null);
      if (recovering && recovering.nodeId === nodeID) recovering = null;
    }
    function clearMissingNode() {
      forgetSavedSetup(created.id);
      created = null; enrolled = null; resumedCommand = ''; resumedWait = false;
      d.createSig = null; d.createKey = null;
      token = ST.settings().enrollToken;
      startedAt = Date.now();
      step = 0; render(); error(tr('Node not found'));
    }

    function setSteps() { Array.prototype.forEach.call(steps.children, function (s, i) { s.className = i <= step ? 'done' : ''; }); }
    function error(msg) { U.clear(errBox); if (msg) errBox.appendChild(U.callout(msg, 'crit', 'alert')); }

    function s0() {
      var name = U.input(d.name, function (v) { d.name = v; }, { placeholder: tr('e.g. VM6'), maxlength: 40, 'aria-label': tr('Node name') });
      var label = U.input(d.label, function (v) { d.label = v; }, { placeholder: tr('e.g. Home fiber 500'), maxlength: 60, 'aria-label': tr('What it measures') });
      var down = U.input(d.down, function (v) { d.down = v; }, { type: 'number', min: 1, placeholder: '1000', inputmode: 'decimal', 'aria-label': tr('Expected download') });
      var up = U.input(d.up, function (v) { d.up = v; }, { type: 'number', min: 1, placeholder: '1000', inputmode: 'decimal', 'aria-label': tr('Expected upload') });
      return h('div', { class: 'stack' },
        recovering || pending ? U.btn(tr('Resume existing setup'), { onClick: resumeSetup }) : null,
        pending ? U.btn(tr('Discard previous setup'), { onClick: discardPendingSetup }) : null,
        U.field(tr('Node name'), name, tr('A short name you will recognise.')),
        U.field(tr('What does it measure?'), label, tr('Optional. For example the provider and plan, or “All connections”.')),
        h('div', { class: 'field-row' }, U.field(tr('Expected download'), U.suffix(down, 'Mbps')), U.field(tr('Expected upload'), U.suffix(up, 'Mbps'))),
        h('span', { class: 'hint' }, tr('Enter the download and upload speeds on your bill if you know them. Otherwise enter your own target; it is shown as expected speed, not as a contracted plan.')));
    }
    var probe = null, installation = null;
    function confirmView() {
      var host = d.host.trim() + ':' + d.port;
      return h('div', { class: 'stack' },
        h('p', null, boldHost(tr('The machine {host} introduced itself with this fingerprint. Continue only if it is the machine you meant.', { host: host }), host)),
        U.code(probe.fingerprint),
        h('span', { class: 'hint' }, tr('Nothing has been sent to it yet except this introduction. The installer stops if the machine ever shows a different fingerprint. If you can, compare it with the output of ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub on the machine.')));
    }
    function s1() {
      if (real && d.method === 'ssh' && probe) return confirmView();
      var wrap = h('div', { class: 'stack' });
      var sshForm = h('div', { class: 'stack' });
      function drawForm() {
        U.clear(sshForm);
        if (d.method === 'ssh') {
          sshForm.appendChild(h('div', { class: 'field-row' },
            U.field(tr('Machine address'), U.input(d.host, function (v) { d.host = v; }, { placeholder: '192.168.10.36', 'aria-label': tr('Machine address') }), tr('IP address or host name of the machine.')),
            U.field(tr('Port'), U.input(d.port, function (v) { d.port = v; }, { type: 'number', 'aria-label': tr('Port') }))));
          sshForm.appendChild(U.field(tr('User name'), U.input(d.user, function (v) { d.user = v; }, { placeholder: 'ubuntu', autocomplete: 'off', 'aria-label': tr('User name') }), tr('Needs permission to install a service (sudo).')));
          sshForm.appendChild(U.field(tr('Sign in with'), U.seg([{ value: 'password', label: tr('Password') }, { value: 'key', label: tr('Private key') }], d.auth, function (v) { d.auth = v; d.secret = ''; drawForm(); })));
          sshForm.appendChild(d.auth === 'password' ? U.field(tr('Password'), U.input(d.secret, function (v) { d.secret = v; }, { type: 'password', autocomplete: 'new-password', 'aria-label': tr('Password') }), tr('Used once for the installation and never stored.'))
            : U.field(tr('Private key'), h('textarea', { class: 'input', rows: 4, placeholder: '-----BEGIN OPENSSH PRIVATE KEY-----', 'aria-label': tr('Private key'), onInput: function (e) { d.secret = e.target.value; } }), tr('Used once for the installation and never stored.')));
        } else {
          var center = ST.settings().centerUrl || location.origin;
          var name = created ? created.name : d.name.trim() || 'node';
          var cmd = 'curl -fsSL -- ' + shellArgument(center + '/install.sh') + ' | sudo sh -s -- \\\n  --token '
            + shellArgument(token) + ' \\\n  --name ' + shellArgument(name);
          sshForm.appendChild(h('p', null, tr('Open a terminal on the machine and paste this single command. The node appears here by itself when it finishes.')));
          sshForm.appendChild(U.code(cmd));
          sshForm.appendChild(h('span', { class: 'hint' }, tr('The command contains a one-time enrolment key. Do not share it.')));
        }
        if (d.method === 'ssh' && real) sshForm.appendChild(U.field(tr('Sudo password (only if it differs)'), U.input(d.sudoSecret, function (v) { d.sudoSecret = v; }, { type: 'password', autocomplete: 'new-password', 'aria-label': tr('Sudo password') }), tr('Leave empty to use the sign-in password, or when sudo needs none. Never stored.')));
        sshForm.appendChild(h('details', null, h('summary', { style: 'cursor:pointer;font-weight:600' }, tr('Advanced')),
          h('div', { style: 'margin-top:10px' }, U.field(tr('Network interface'), U.input(d.iface, function (v) { d.iface = v; }, { placeholder: tr('Automatic'), 'aria-label': tr('Network interface') }), tr('Leave empty unless the machine has more than one network connection and the test must use a specific one.')))));
      }
      wrap.appendChild(h('div', { class: 'grid cols-2' },
        h('button', { type: 'button', class: 'choice ' + (d.method === 'ssh' ? 'on' : ''), onClick: function (e) { d.method = 'ssh'; var btns = wrap.querySelectorAll('.choice'); btns[0].classList.add('on'); btns[1].classList.remove('on'); drawForm(); if (layer) layer.setFoot(footer()); } }, h('b', null, U.icon('terminal', 16), tr('Install for me')), h('span', { class: 'muted' }, tr('We connect to the machine and set everything up.'))),
        h('button', { type: 'button', class: 'choice ' + (d.method === 'manual' ? 'on' : ''), onClick: function () { d.method = 'manual'; var btns = wrap.querySelectorAll('.choice'); btns[1].classList.add('on'); btns[0].classList.remove('on'); drawForm(); if (layer) layer.setFoot(footer()); } }, h('b', null, U.icon('copy', 16), tr('I will run a command')), h('span', { class: 'muted' }, tr('Copy one line and paste it on the machine.')))));
      wrap.appendChild(sshForm); drawForm();
      return wrap;
    }
    var checklist, resultBox;
    var tasks = [tr('Connecting to the machine'), tr('Checking the system'), tr('Downloading the speed test program'), tr('Installing it as a background service'), tr('Registering with this dashboard'), tr('Running the first speed test')];
    function s2() {
      checklist = h('ul', { class: 'checklist' });
      (real ? [tr('Waiting for the machine to check in')] : tasks).forEach(function (t, i) { if (d.method === 'manual' && i === 0) t = tr('Waiting for the machine to check in'); checklist.appendChild(h('li', { id: 'ck' + i }, h('span', { style: 'width:16px;display:inline-grid' }, U.icon('clock', 14)), t)); });
      resultBox = h('div', { style: 'margin-top:14px' });
      return h('div', null, h('p', { class: 'muted', style: 'margin-bottom:12px' }, tr('This usually takes under a minute. You can leave this window open.')), checklist, resultBox);
    }
    function waitForCheckIn() {
      var started = Date.now(), li = checklist.children[0];
      li.className = 'run'; U.clear(li.firstChild); li.firstChild.appendChild(h('span', { class: 'spinner' }));
      (function poll() {
        ST.api.request('/api/nodes/' + encodeURIComponent(created.id)).then(function (response) {
          if (response.data.lastSeen) {
            li.className = 'ok'; U.clear(li.firstChild); li.firstChild.appendChild(U.icon('check', 14));
            ST.load().then(function () { step = 3; render(); });
            return;
          }
          if (Date.now() - started > 10 * 60 * 1000) {
            U.clear(resultBox); resultBox.appendChild(U.callout(tr('The machine has not checked in yet. Make sure the command finished without errors, then close this window: the node appears in the list by itself when it connects.'), 'warn', 'alert'));
            return;
          }
          timers.push(setTimeout(poll, 3000));
        }, function () { timers.push(setTimeout(poll, 5000)); });
      })();
    }
    function watchInstall() {
      var bar = h('div', { class: 'progress', style: 'margin:10px 0' }, h('i', { style: 'width:0%' }));
      var log = h('ul', { class: 'checklist' });
      U.clear(checklist.parentNode); checklist = log;
      resultBox = h('div', { style: 'margin-top:14px' });
      var host = body.querySelector('.install-host') || body;
      var wrap = h('div', { class: 'install-host' }, h('p', { class: 'muted', style: 'margin-bottom:12px' }, tr('Installing on {host}. This usually takes under a minute. You can leave this window open.', { host: d.host.trim() })), bar, log, resultBox);
      U.clear(body); body.appendChild(steps); body.appendChild(h('h3', { style: 'margin-bottom:10px' }, tr('Setting things up'))); body.appendChild(wrap); body.appendChild(errBox);
      var shown = {}, finished = false, source;
      function line(event) {
        bar.firstChild.style.width = Math.max(0, Math.min(100, event.pct || 0)) + '%';
        if (shown[event.id] || event.status === 'failed') return; shown[event.id] = true; // a failure is explained once, below the list
        var last = log.lastChild; if (last && last.className === 'run') { last.className = 'ok'; U.clear(last.firstChild); last.firstChild.appendChild(U.icon('check', 14)); }
        var li = h('li', { class: event.status === 'failed' ? 'bad' : event.status === 'succeeded' ? 'ok' : 'run' }, h('span', { style: 'width:16px;display:inline-grid' }, event.status === 'failed' ? U.icon('x', 14) : event.status === 'succeeded' ? U.icon('check', 14) : h('span', { class: 'spinner' })), event.message);
        log.appendChild(li);
      }
      function done(event) {
        if (finished) return; finished = true;
        if (event.status === 'succeeded') { ST.load().then(function () { step = 3; render(); }); return; }
        U.clear(resultBox);
        resultBox.appendChild(U.callout(event.message || tr('The installation did not finish.'), 'crit', 'alert'));
        resultBox.appendChild(h('p', { class: 'hint', style: 'margin-top:8px' }, tr('Nothing was left half-installed. Go back, fix the problem and try again.')));
        layer.setFoot([U.btn(tr('Back'), { onClick: function () { probe = null; installation = null; step = 1; render(); } })]);
      }
      source = ST.followInstallation(installation.id, function (event) { line(event); if (event.status === 'succeeded' || event.status === 'failed') done(event); });
      timers.push(function () { if (source) source.close(); });
    }
    function runInstall() {
      if (real && d.method === 'ssh') { watchInstall(); return; }
      if (real) { waitForCheckIn(); return; }
      var i = 0;
      (function next() {
        if (i > 0) { var prev = checklist.children[i - 1]; prev.className = 'ok'; U.clear(prev.firstChild); prev.firstChild.appendChild(U.icon('check', 14)); }
        if (i >= tasks.length) { finish(); return; }
        var li = checklist.children[i]; li.className = 'run'; U.clear(li.firstChild); li.firstChild.appendChild(h('span', { class: 'spinner' }));
        i++; timers.push(setTimeout(next, i === 6 ? 2600 : 650 + Math.random() * 700));
      })();
    }
    var created = null;
    function finish() {
      created = ST.addNode({ name: d.name.trim(), label: d.label.trim() || tr('Unnamed connection'), provider: '', plan: '', expectedDown: +d.down, expectedUp: +d.up, host: d.host || '192.168.10.' + (40 + ST.nodes().length) });
      // Give the new node a first result immediately.
      var byId = {}; ST.nodes().forEach(function (n) { byId[n.id] = n; });
      ST.runTest(created.id).then(function (res) {
        step = 3; render();
      });
      // runTest emits data events that refresh the page behind the dialog; keep the dialog as-is until the result is in.
    }
    function firstResult(res) {
      return res && res.status !== 'failed' ? tr('First result: {down} down, {up} up, {ping} ping.', { down: F.speed(res.down), up: F.speed(res.up), ping: F.ms(res.ping) }) : null;
    }
    function resultMessage(result) {
      return firstResult(result) || (result.error
        ? tr('The first test did not finish: {error}. You can run it again from the node page.', { error: result.error })
        : tr('The first test did not finish. You can run it again from the node page.'));
    }
    // Optional test notification after the first valid result. Only the channel key and delivery UUID are saved,
    // so a lost response can be re-read later; a resend happens only on a click after the read returns 404.
    function notifyView(commandID, pending) {
      var CHANNELS = ['email', 'telegram', 'slack', 'webhook'];
      var notify = ST.settings().notify || {};
      var keys = CHANNELS.filter(function (k) { return notify[k] && notify[k].on; });
      if (!pending && !keys.length) return null;
      var section = h('div', { class: 'stack', 'aria-live': 'polite' });
      var controller = null;
      function abortRun() { if (controller) controller.abort(); controller = null; }
      timers.push(abortRun);
      function live(signal) { return section.isConnected && !signal.aborted; }
      // Settings channel names; literal keys so the static translation check can see them.
      function channelName(k) {
        switch (k) {
          case 'email': return tr('Email');
          case 'telegram': return tr('Telegram');
          case 'slack': return tr('Slack');
          case 'webhook': return tr('Webhook');
          default: return k; // unknown channel: show the raw key
        }
      }
      function finish() { abortRun(); ST.session.saveNodeSetup(null); section.remove(); }
      function view(text, extra) {
        U.clear(section);
        section.appendChild(h('p', { class: 'text-2' }, text));
        (extra || []).forEach(function (el) { section.appendChild(el); });
        section.appendChild(U.btn(tr('Done'), { onClick: finish }));
      }
      function picker(message, withSettings) {
        U.clear(section);
        if (message) section.appendChild(U.callout(message, 'crit', 'alert'));
        if (withSettings) section.appendChild(settingsBtn());
        section.appendChild(h('p', { class: 'hint' }, tr('Optional: send a test notification.')));
        keys.forEach(function (k) {
          section.appendChild(U.btn(tr('Send test via {name}', { name: channelName(k) }), {
            onClick: function () { send(k, ST.api.key()); }
          }));
        });
        section.appendChild(U.btn(tr('Skip'), { onClick: finish }));
      }
      function settingsBtn() {
        return U.btn(tr('Settings'), { onClick: function () { finish(); layer.close(); location.hash = '#/settings'; } });
      }
      function refreshBtn(channel, id) { return U.btn(tr('Refresh'), { onClick: function () { read(channel, id); } }); }
      function uncertain(channel, id) { view(tr('Test outcome uncertain. Check Delivery history before retrying.'), [refreshBtn(channel, id)]); }
      function outcome(channel, id, d) {
        var n = { name: channelName(channel) };
        if (d.status === 'sent') view(channel === 'email' ? tr('Test email accepted by the mail server. Delivery to the inbox is not confirmed.') : tr('Test message sent to {name}', n));
        else if (d.status === 'submitted') view(tr('Test submitted to service. Check Delivery history for the final result.'), [refreshBtn(channel, id)]);
        else if (d.status === 'uncertain') uncertain(channel, id);
        else if (d.status === 'pending' && d.attemptFailed) view(tr('The last attempt to {name} did not go through, but the center may retry it. This is not a final failure. Check Settings or Delivery history.', n), [settingsBtn(), refreshBtn(channel, id)]);
        else if (d.status === 'pending') view(tr('Test is still pending. Check Delivery history.'), [refreshBtn(channel, id)]);
        else view(d.error ? tr('The test to {name} did not go through: {error}', { name: n.name, error: d.error }) : tr('The test to {name} did not go through.', n), [settingsBtn()]);
      }
      function follow(channel, id, signal) {
        view(tr('Test is still pending. Check Delivery history.'));
        return ST.followNotificationTest(id, signal).then(function (d) {
          if (live(signal)) outcome(channel, id, d);
        }, function (failure) {
          if (!live(signal)) return;
          if (failure && failure.status === 404) {
            view(tr('The test to {name} did not go through.', { name: channelName(channel) }), [
              U.btn(tr('Retry test via {name}', { name: channelName(channel) }), { onClick: function () { send(channel, id); } })
            ]);
          } else uncertain(channel, id);
        });
      }
      function read(channel, id) { // read-only GET: never resubmits
        abortRun(); controller = new AbortController();
        follow(channel, id, controller.signal);
      }
      function send(channel, id) { // explicit click only; UUID is saved before the request can lose its response
        abortRun(); controller = new AbortController();
        var signal = controller.signal;
        rememberSetup(commandID, { channel: channel, id: id });
        view(tr('Test is still pending. Check Delivery history.'));
        ST.queueTestNotification(channel, id, signal).then(function (reply) {
          if (!live(signal)) return;
          if (!reply || reply !== id) { // known success but unexpected ID: no resend for the expected UUID, no second POST
            ST.session.saveNodeSetup(null);
            view(tr('Test outcome uncertain. Check Delivery history before retrying.'));
            return;
          }
          return follow(channel, id, signal);
        }, function (failure) {
          if (!live(signal)) return;
          var status = failure && failure.status;
          if (!status || status >= 500) { uncertain(channel, id); return; } // lost response: re-read the expected UUID only
          ST.session.saveNodeSetup(null); // server rejected it (incl. invalid channel); nothing was queued
          if (status === 422) picker(tr('{name} is not set up yet. Turn it on and fill in its details first.', { name: channelName(channel) }), true);
          else picker(tr('The test to {name} did not go through.', { name: channelName(channel) }));
        });
      }
      if (pending) Promise.resolve().then(function () { if (section.isConnected) read(pending.channel, pending.id); });
      else picker();
      return section;
    }
    function activationView() {
      var panel = h('div', { class: 'stack' });
      var heading = h('h2');
      var content = h('div', { class: 'stack', 'aria-live': 'polite' });
      panel.appendChild(heading); panel.appendChild(content);
      var waitUntil = Date.now() + 60000, nextCheck, uncertain = false;
      // Memory/DOM only. The box lives on `panel`, not `content`, so refresh() polling doesn't wipe the command.
      var reissue = { gen: 0, key: null, busy: false, controller: null, box: null, note: null, output: null, button: null };
      timers.push(function () { if (reissue.controller) reissue.controller.abort(); });
      function dropReissue() {
        reissue.gen++;
        if (reissue.controller) reissue.controller.abort();
        if (reissue.box) reissue.box.remove();
        reissue.key = null; reissue.busy = false; reissue.controller = null; reissue.box = null;
        reissue.note = reissue.output = reissue.button = null;
      }
      function showReissue() {
        if (reissue.box) return;
        reissue.note = h('div', { role: 'alert', 'aria-live': 'assertive', 'aria-atomic': 'true' });
        reissue.output = h('div', { class: 'stack' });
        reissue.button = U.btn(tr('Get a new install command'), { onClick: requestInstallToken });
        reissue.box = h('div', { class: 'stack' }, reissue.note, reissue.output, reissue.button);
        panel.appendChild(reissue.box);
      }
      function requestInstallToken() {
        if (reissue.busy || !reissue.box || !panel.isConnected) return;
        var gen = reissue.gen;
        if (!reissue.key) reissue.key = ST.api.key(); // kept across retryable failures
        reissue.busy = true; reissue.button.disabled = true;
        reissue.controller = new AbortController();
        U.clear(reissue.note);
        U.clear(reissue.output); // the server may revoke the old command even if this response is lost
        ST.api.request('/api/v1/nodes/' + encodeURIComponent(created.id) + '/install-token',
          { method: 'POST', idempotencyKey: reissue.key, signal: reissue.controller.signal })
          .then(function (reply) {
            var data = reply && reply.data;
            if (!data || !data.token || String(data.nodeId) !== String(created.id)) throw new Error('Unexpected install-token reply');
            return data;
          })
          .then(function (data) {
            if (gen !== reissue.gen || !panel.isConnected) return;
            reissue.busy = false; reissue.controller = null; reissue.button.disabled = false;
            reissue.key = null; // a later deliberate click is a new request
            created.name = data.name || created.name;
            U.clear(reissue.output);
            reissue.output.appendChild(h('p', null, tr('Open a terminal on the machine and paste this single command. The node appears here by itself when it finishes.')));
            reissue.output.appendChild(U.code(installCommand(data.token, created.name)));
            reissue.output.appendChild(h('span', { class: 'hint' }, tr('The command contains a one-time enrolment key. Do not share it.')));
            waitUntil = Math.max(waitUntil, Date.now() + 300000); // keep polling so enrollment removes the command
            refresh();
          }, function (failure) {
            if (gen !== reissue.gen || !panel.isConnected) return;
            reissue.busy = false; reissue.controller = null; reissue.button.disabled = false;
            var status = failure && failure.status;
            // code 0, 5xx, or a 201 whose body could not be parsed: the server may have issued a token, so retry with the same key
            if (!status || status >= 500 || status === 201) {
              reissue.note.appendChild(U.callout(tr('The request did not complete. Try again; it reuses the same request, so no extra command is issued.'), 'crit', 'alert'));
              return;
            }
            reissue.key = null;
            U.clear(reissue.output); // anything shown earlier is no longer trustworthy
            if (status === 409) {
              reissue.note.appendChild(U.callout(tr('This node is already enrolled or an SSH install is running, so no new command was issued. Check again in a moment.'), 'crit', 'alert'));
              refresh(); // if it has enrolled, refresh() drops this box
            } else {
              reissue.note.appendChild(U.callout(tr('Could not get a new install command.'), 'crit', 'alert'));
            }
          });
      }
      function refresh() {
        clearTimeout(nextCheck);
        if (Date.now() >= waitUntil) waitUntil = Date.now() + 60000;
        U.clear(content); error(null);
        content.appendChild(h('p', null, tr('Checking the node and its installed engines…')));
        ST.api.request('/api/nodes/' + encodeURIComponent(created.id)).then(function (reply) {
          if (!panel.isConnected) return;
          var node = reply.data;
          if (node.lastSeen || node.enabled) dropReissue();
          created.name = node.name || created.name;
          heading.textContent = node.lastSeen ? tr('{name} is online', { name: created.name }) : '';
          var saved = ST.session.nodeSetup();
          var activating = !!(resumedCommand && saved && saved.nodeId === created.id && saved.activating);
          // Enablement not visible yet: the PUT may still commit later, so keep the UUID and let the owner read again or retry with it.
          uncertain = !!(resumedCommand && activating && !node.enabled);
          if (resumedCommand && !uncertain) {
            // Enablement was confirmed after a lost reply or reload: replay the run with the same UUID (idempotent).
            showRun(resumedCommand, activating);
            return;
          }
          if (node.enabled) {
            forgetSavedSetup(created.id);
            U.clear(content);
            content.appendChild(h('p', null, tr('Speed tests are already enabled. Open the node to see its results.')));
            return;
          }
          var engines = ST.fleetEngines.filter(function (entry) { return (node.engines || []).indexOf(entry.value) !== -1; });
          if (!node.lastSeen || !engines.length) {
            showRetry(tr('The node is paused. Check again after the agent reports an installed test engine.'));
            if (resumedWait && !node.lastSeen) showReissue();
            if (Date.now() + 3000 < waitUntil) {
              nextCheck = setTimeout(refresh, 3000);
              timers.push(nextCheck);
            }
            return;
          }
          ST.reviewNodeSchedule(created.id).then(function (schedule) {
            if (panel.isConnected) showChoice(engines, schedule, uncertain);
          }, showFailure);
        }, function (failure) {
          if (!panel.isConnected) return;
          if (failure.status === 404) clearMissingNode();
          else showFailure();
        });
      }
      function showRetry(message) {
        U.clear(content);
        content.appendChild(h('p', null, message));
        content.appendChild(U.btn(tr('Refresh'), { onClick: refresh }));
      }
      function showFailure() {
        if (panel.isConnected) showRetry(tr('Check the node and its schedules before trying again.'));
      }
      function showRun(commandID, queue) {
        U.clear(content);
        rememberSetup(commandID, undefined, queue);
        var controller = new AbortController();
        timers.push(function () { controller.abort(); });
        var status = h('p', null, tr('Checking the first speed test…'));
        content.appendChild(status);
        function queued() { // the center confirmed the run: a reload must not replay it (a lost reply keeps the flag)
          var saved = ST.session.nodeSetup();
          if (saved && saved.nodeId === created.id) rememberSetup(commandID);
        }
        var ready = queue ? ST.queueTest(created.id, commandID).then(function (command) {
          commandID = command.id;
          queued();
          return commandID;
        }) : Promise.resolve(commandID);
        ready.catch(function () { return commandID; }).then(function (id) {
          if (!panel.isConnected) return;
          return ST.followTest(created.id, id, function (progress) { queued(); status.textContent = progress.phase; }, controller.signal);
        }).then(function (result) {
          if (!result || !panel.isConnected) return;
          status.textContent = resultMessage(result);
          if (firstResult(result)) {
            var saved = ST.session.nodeSetup();
            var pending = saved && saved.nodeId === created.id ? saved.notification : null;
            var notifySection = notifyView(commandID, pending);
            if (notifySection) content.appendChild(notifySection);
            else ST.session.saveNodeSetup(null);
          }
        }, function (failure) {
          if (!panel.isConnected) return;
          status.textContent = tr('Check the node page for updates on the first test.');
          if (failure.status === 404) {
            content.appendChild(U.btn(tr('Retry the first test'), { onClick: function () { showRun(commandID, true); } }));
          } else {
            content.appendChild(U.btn(tr('Refresh'), { onClick: function () { showRun(commandID, false); } }));
          }
        });
      }
      function showChoice(engines, schedule, wasUncertain) {
        U.clear(content);
        var chosen = engines.length === 1 ? engines[0].value : '';
        var choices = [{ value: '', label: tr('Choose a test engine') }].concat(engines);
        var picker = U.select(choices, chosen, function (value) { chosen = value; consent.checked = false; sync(); });
        var consent = h('input', { type: 'checkbox', 'aria-describedby': 'setup-traffic-hint', onChange: sync });
        var hint = h('p', { class: 'hint', id: 'setup-traffic-hint' },
          tr('The first test and scheduled tests use network data.'),
          ' ', tr('The current interval is {count} minutes.', { count: schedule.config.interval }));
        var activate = U.btn(tr('Enable tests and run the first test'), { variant: 'primary', onClick: activateNode });
        function sync() { activate.disabled = !chosen || !consent.checked; }
        function activateNode() {
          if (!chosen || !consent.checked || activate.disabled) return;
          activate.disabled = true; picker.disabled = true; consent.disabled = true;
          var commandID = wasUncertain ? resumedCommand : ST.api.key(); // a retry reuses the saved UUID: either write queues at most one run
          resumedCommand = commandID; // same-dialog Refresh must see the pending run before any reload
          rememberSetup(commandID, undefined, true); // saved before the PUT so a lost reply or reload still replays this exact run
          var requested = { engine: chosen, interval: schedule.config.interval, offset: schedule.config.offset || 0, enabled: true };
          ST.saveSchedule(created.id, { engines: [requested], activate: true }, schedule.reviewed).then(function () {
            if (!panel.isConnected) return;
            showRun(commandID, true);
          }, showFailure);
        }
        if (wasUncertain) {
          content.appendChild(U.callout(tr('Enabling tests was not confirmed. Refresh to read the current state, or enable again; the first test will run only once.'), 'warn', 'alert'));
          content.appendChild(U.btn(tr('Refresh'), { onClick: refresh }));
        }
        content.appendChild(h('p', null, tr('The node stays paused until you enable tests.')));
        content.appendChild(U.field(tr('Test engine'), picker));
        content.appendChild(h('label', { class: 'row' }, consent, h('span', null, tr('Allow speed tests from this node'))));
        content.appendChild(hint);
        content.appendChild(activate);
        sync();
      }
      refresh();
      return panel;
    }
    function s3() {
      if (real) return activationView();
      var res = ST.latest(created.id);
      return h('div', { class: 'stack', style: 'text-align:center;padding:6px 0' },
        h('div', { class: 'ev-ico good', style: 'width:48px;height:48px;margin:0 auto;border-radius:14px' }, U.icon('check', 26)),
        h('h2', null, tr('{name} is online', { name: created.name })),
        h('p', { class: 'text-2' }, res ? resultMessage(res) : tr('The first test is pending.')),
        h('p', { class: 'hint' }, tr('It will now test every {count} minutes. You can change that under Schedules.', { count: (ST.node(created.id) || created).interval })));
    }

    function validate() {
      if (step === 0) {
        if (!d.name.trim()) return tr('Give the node a name.');
        if (ST.nodes().some(function (n) { return n.name.toLowerCase() === d.name.trim().toLowerCase(); })) return tr('A node with this name already exists. Choose another name.');
        if (!(+d.down > 0) || !(+d.up > 0)) return tr('Enter the expected download and upload speed in Mbps.');
      }
      if (step === 1 && d.method === 'ssh') {
        if (!validHost(d.host.trim())) return tr('Enter a valid IP address or host name for the machine.');
        if (!(+d.port >= 1 && +d.port <= 65535)) return tr('The port must be between 1 and 65535.');
        if (!d.user.trim()) return tr('Enter the user name to sign in with.');
        if (!d.secret.trim()) return d.auth === 'password' ? tr('Enter the password.') : tr('Paste the private key.');
      }
      return null;
    }
    function holdForPending() {
      if (!ST.session.pendingNodeSetup()) return false;
      render();
      error(tr('The previous setup is not resolved yet. Look it up again or discard it before creating another node.'));
      return true;
    }
    // In real mode the node is created on the center as soon as it is described: that is what issues its one-time enrolment key.
    async function createNode(button) {
      if (holdForPending()) return;
      button.disabled = true; error(null);
      var payload = { name: d.name.trim(), label: d.label.trim(), expectedDown: +d.down, expectedUp: +d.up, enabled: false }, sig = JSON.stringify(payload);
      // Same description, same key: a retry after a lost reply replays the one created node instead of making another. Memory only, never persisted.
      if (d.createSig !== sig) { d.createSig = sig; d.createKey = ST.api && typeof ST.api.key === 'function' ? ST.api.key() : null; }
      var key = d.createKey, ownerID = ST.session.user()?.id;
      var fingerprint = await ST.api.creationFingerprint(key).catch(function () { return null; });
      if (!body.isConnected || ST.session.user()?.id !== ownerID) return;
      if (holdForPending()) return;
      var attempt = fingerprint ? { fingerprint: fingerprint, startedAt: startedAt } : null;
      if (attempt) {
        pending = attempt;
        ST.session.savePendingNodeSetup(attempt);
      }
      ST.addNode(payload, key || undefined).then(function (data) {
        if (ST.session.user()?.id !== ownerID) return;
        enrolled = data; created = data.node; token = data.token;
        if (!attempt || ST.session.clearPendingNodeSetup(attempt)) {
          pending = null;
          rememberSetup('');
        }
        if (body.isConnected) { step++; render(); }
      }, function (failure) {
        if (ST.session.user()?.id !== ownerID) return;
        var status = failure.status;
        if (attempt && status >= 400 && status < 500 && status !== 408 && status !== 429 && ST.session.clearPendingNodeSetup(attempt)) pending = null;
        if (body.isConnected) {
          if (ST.session.pendingNodeSetup()) render(); else button.disabled = false;
          error(status === 409 ? tr('A node with this name already exists. Choose another name.') : failure.message);
        }
      });
    }
    var back, next;
    function render() {
      if (real) pending = ST.session.pendingNodeSetup();
      U.clear(body); setSteps(); error(null);
      body.appendChild(steps);
      var titles = [tr('Describe the node'), tr('Connect to the machine'), tr('Setting things up'), tr('Done')];
      body.appendChild(h('h3', { style: 'margin-bottom:10px' }, titles[step]));
      body.appendChild([s0, s1, s2, s3][step]());
      body.appendChild(errBox);
      if (layer) {
        layer.setFoot(footer());
      }
      if (step === 2) runInstall();
    }
    function checkMachine(button) {
      button.disabled = true; error(null);
      ST.probeMachine(d.host.trim(), +d.port).then(function (reply) { probe = reply; render(); }, function (failure) {
        button.disabled = false;
        error(failure.status === 0 ? failure.message : tr('The dashboard could not reach {address} over SSH. Check the address and that SSH is running there.', { address: d.host.trim() + ':' + d.port }));
      });
    }
    function startInstall(button) {
      button.disabled = true; error(null);
      var ssh = { host: d.host.trim(), port: +d.port, user: d.user.trim(), auth: d.auth, secret: d.secret };
      if (d.sudoSecret) ssh.sudoPassword = d.sudoSecret;
      ST.startInstallation(created.id, 'installations', probe, ssh).then(function (reply) {
        d.secret = ''; d.sudoSecret = ''; installation = reply; step = 2; render();
      }, function (failure) {
        button.disabled = false;
        error(failure.status === 409 ? tr('An installation is already running on this node, or the confirmation expired. Go back and check the machine again.') : failure.message);
      });
    }
    function footer() {
      if (step === 2) return [U.btn(tr('Cancel'), { onClick: function () { layer.close(); } })];
      if (real && step === 1 && d.method === 'ssh') {
        return [U.btn(tr('Back'), { onClick: function () { if (probe) { probe = null; render(); } else { step--; render(); } } }),
          probe ? U.btn(tr('Trust it and install'), { variant: 'primary', onClick: function (event) { startInstall(event.currentTarget); } })
            : U.btn(tr('Check the machine'), { variant: 'primary', onClick: function (event) { var e = validate(); if (e) { error(e); return; } checkMachine(event.currentTarget); } })];
      }
      if (step === 3) return [U.btn(tr('Add another'), { onClick: function () { layer.close(); setTimeout(openWizard, 50); } }), U.btn(tr('Open node'), { variant: 'primary', onClick: function () { layer.close(); location.hash = '#/nodes/' + created.id; } })];
      var primary = U.btn(step === 1 ? (d.method === 'ssh' ? tr('Install') : tr('I ran the command')) : tr('Continue'), { variant: 'primary', onClick: function (event) {
        var e = validate(); if (e) { error(e); return; }
        if (real && step === 0 && !enrolled) { createNode(event.currentTarget); return; }
        step++; render();
      } });
      primary.disabled = Boolean(real && step === 0 && !enrolled && pending);
      return [step > 0 ? U.btn(tr('Back'), { onClick: function () { step--; render(); } }) : U.btn(tr('Cancel'), { onClick: function () { layer.close(); } }), primary];
    }
    layer = U.modal({ title: tr('Add a node'), body: body, sticky: true, onClose: function () { timers.forEach(function (t) { if (typeof t === 'function') t(); else clearTimeout(t); }); }, actions: function () { return footer(); } });
    render();
  }
  ST.openAddNode = openWizard;

  /* ---------- Remove a node (real mode): optionally uninstall the program from the machine first ---------- */
  var UNINSTALL_COMMAND = 'sudo speedtest-agent uninstall --all';
  function removeNodeDialog(n) {
    var d = { method: 'machine', host: n.host || '', port: '22', user: '', auth: 'password', secret: '', sudo: '' };
    var probe = null, jobId = null, follow = null;
    var body = h('div', { class: 'stack' }), errBox = h('div'), layer;
    function error(msg) { U.clear(errBox); if (msg) errBox.appendChild(U.callout(msg, 'crit', 'alert')); }
    function deleteNode(done) {
      Promise.resolve(ST.removeNode(n.id)).then(function () { layer.close(); location.hash = '#/nodes'; U.toast(tr('{name} removed', { name: n.name })); if (done) done(); }, function (failure) {
        error(failure.status === 412 ? tr('This node was changed elsewhere. Reload the page and try again.') : failure.message);
      });
    }
    function field(label, control, hint) { return U.field(label, control, hint); }
    function draw() {
      U.clear(body); error(null);
      body.appendChild(h('p', null, tr('This deletes {name} and all of its {count} results from the dashboard. It cannot be undone.', { name: n.name, count: ST.nodeResults(n.id).length })));
      body.appendChild(h('div', { class: 'grid cols-2' },
        h('button', { type: 'button', class: 'choice ' + (d.method === 'machine' ? 'on' : ''), onClick: function () { d.method = 'machine'; probe = null; draw(); layer.setFoot(footer()); } }, h('b', null, U.icon('terminal', 16), tr('Also remove the program')), h('span', { class: 'muted' }, tr('We connect to the machine and remove it for you.'))),
        h('button', { type: 'button', class: 'choice ' + (d.method === 'dashboard' ? 'on' : ''), onClick: function () { d.method = 'dashboard'; probe = null; draw(); layer.setFoot(footer()); } }, h('b', null, U.icon('copy', 16), tr('Only remove from the dashboard')), h('span', { class: 'muted' }, tr('The program stays on the machine until you remove it.')))));
      if (d.method === 'dashboard') {
        body.appendChild(h('p', null, tr('To remove the program from the machine yourself, run this one line there:')));
        body.appendChild(U.code(UNINSTALL_COMMAND));
        body.appendChild(h('span', { class: 'hint' }, tr('It stops the service and deletes the program, its settings and its saved results from that machine. Nothing else is touched.')));
      } else if (probe) {
        var host = d.host.trim() + ':' + d.port;
        body.appendChild(h('p', null, boldHost(tr('The machine {host} introduced itself with this fingerprint. Continue only if it is the machine you meant.', { host: host }), host)));
        body.appendChild(U.code(probe.fingerprint));
        body.appendChild(h('span', { class: 'hint' }, tr('The removal stops if the machine ever shows a different fingerprint.')));
      } else {
        body.appendChild(h('div', { class: 'field-row' },
          field(tr('Machine address'), U.input(d.host, function (v) { d.host = v; }, { placeholder: '192.168.10.36', 'aria-label': tr('Machine address') })),
          field(tr('Port'), U.input(d.port, function (v) { d.port = v; }, { type: 'number', 'aria-label': tr('Port') }))));
        body.appendChild(field(tr('User name'), U.input(d.user, function (v) { d.user = v; }, { placeholder: 'ubuntu', autocomplete: 'off', 'aria-label': tr('User name') }), tr('Needs permission to use sudo.')));
        body.appendChild(field(tr('Sign in with'), U.seg([{ value: 'password', label: tr('Password') }, { value: 'key', label: tr('Private key') }], d.auth, function (v) { d.auth = v; d.secret = ''; draw(); })));
        body.appendChild(d.auth === 'password' ? field(tr('Password'), U.input(d.secret, function (v) { d.secret = v; }, { type: 'password', autocomplete: 'new-password', 'aria-label': tr('Password') }), tr('Used once and never stored.'))
          : field(tr('Private key'), h('textarea', { class: 'input', rows: 4, placeholder: '-----BEGIN OPENSSH PRIVATE KEY-----', 'aria-label': tr('Private key'), onInput: function (e) { d.secret = e.target.value; } }), tr('Used once and never stored.')));
        body.appendChild(field(tr('Sudo password (only if it differs)'), U.input(d.sudo, function (v) { d.sudo = v; }, { type: 'password', autocomplete: 'new-password', 'aria-label': tr('Sudo password') })));
      }
      body.appendChild(errBox);
    }
    function validate() {
      if (!validHost(d.host.trim())) return tr('Enter a valid IP address or host name for the machine.');
      if (!(+d.port >= 1 && +d.port <= 65535)) return tr('The port must be between 1 and 65535.');
      if (!d.user.trim()) return tr('Enter the user name to sign in with.');
      if (!d.secret.trim()) return d.auth === 'password' ? tr('Enter the password.') : tr('Paste the private key.');
      return null;
    }
    function progress() {
      U.clear(body); error(null);
      var bar = h('div', { class: 'progress', style: 'margin:10px 0' }, h('i', { style: 'width:0%' })), log = h('ul', { class: 'checklist' }), result = h('div');
      body.appendChild(h('p', { class: 'muted' }, tr('Removing the program from {host}. This usually takes a few seconds.', { host: d.host.trim() }))); body.appendChild(bar); body.appendChild(log); body.appendChild(result); body.appendChild(errBox);
      layer.setFoot([U.btn(tr('Cancel'), { onClick: function () { if (follow) follow.close(); layer.close(); } })]);
      var shown = {};
      follow = ST.followInstallation(jobId, function (event) {
        bar.firstChild.style.width = Math.max(0, Math.min(100, event.pct || 0)) + '%';
        if (event.status === 'failed') {
          result.appendChild(U.callout(event.message || tr('The program could not be removed.'), 'crit', 'alert'));
          result.appendChild(h('p', { class: 'hint', style: 'margin-top:8px' }, tr('You can try again, or remove the node from the dashboard and run {command} on the machine yourself.', { command: UNINSTALL_COMMAND })));
          layer.setFoot([U.btn(tr('Try again'), { onClick: function () { probe = null; jobId = null; draw(); layer.setFoot(footer()); } }),
            U.btn(tr('Remove from the dashboard anyway'), { variant: 'danger', onClick: function () { deleteNode(); } })]);
          return;
        }
        if (!shown[event.id]) { shown[event.id] = true; log.appendChild(h('li', { class: event.status === 'succeeded' ? 'ok' : 'run' }, h('span', { style: 'width:16px;display:inline-grid' }, U.icon('check', 14)), event.message)); }
        if (event.status === 'succeeded') deleteNode();
      });
    }
    function footer() {
      if (d.method === 'dashboard') {
        return [U.btn(tr('Cancel'), { onClick: function () { layer.close(); } }), U.btn(tr('Remove {name}', { name: n.name }), { variant: 'danger', icon: 'trash', onClick: function (e) { e.currentTarget.disabled = true; deleteNode(); } })];
      }
      if (probe) {
        return [U.btn(tr('Back'), { onClick: function () { probe = null; draw(); layer.setFoot(footer()); } }),
          U.btn(tr('Trust it and remove'), { variant: 'danger', onClick: function (e) {
            var button = e.currentTarget; button.disabled = true; error(null);
            var ssh = { host: d.host.trim(), port: +d.port, user: d.user.trim(), auth: d.auth, secret: d.secret };
            if (d.sudo) ssh.sudoPassword = d.sudo;
            ST.startInstallation(n.id, 'uninstallations', probe, ssh).then(function (job) { d.secret = ''; d.sudo = ''; jobId = job.id; progress(); }, function (failure) {
              button.disabled = false; error(failure.status === 409 ? tr('A job is already running on this node, or the confirmation expired. Go back and check the machine again.') : failure.message);
            });
          } })];
      }
      return [U.btn(tr('Cancel'), { onClick: function () { layer.close(); } }), U.btn(tr('Check the machine'), { variant: 'primary', onClick: function (e) {
        var problem = validate(); if (problem) { error(problem); return; }
        var button = e.currentTarget; button.disabled = true; error(null);
        ST.probeMachine(d.host.trim(), +d.port).then(function (found) { probe = found; draw(); layer.setFoot(footer()); }, function (failure) {
          button.disabled = false; error(failure.status === 0 ? failure.message : tr('The dashboard could not reach {address} over SSH. Check the address and that SSH is running there.', { address: d.host.trim() + ':' + d.port }));
        });
      } })];
    }
    layer = U.modal({ title: tr('Remove {name}', { name: n.name }), body: body, sticky: true, onClose: function () { if (follow) follow.close(); }, actions: function () { return footer(); } });
    draw();
  }

  /* ---------- Detail ---------- */
  ST.pages.nodeDetail = function (root, params) {
    var n = ST.node(params.id);
    if (!n) { root.appendChild(U.empty(tr('Node not found'), tr('This node does not exist or was removed.'), h('a', { class: 'btn', href: '#/nodes' }, tr('Back to nodes')))); return; }
    var write = ST.can.write(), requested = detailTab[n.id] || 'overview', focusPlan = write && planFocus[n.id] === true;
    delete planFocus[n.id];
    var tab = write || requested !== 'settings' ? requested : 'overview';
    var now = Date.now(), from = now - ST.ranges[ST.settings().range];
    var last = ST.latest(n.id);
    root.appendChild(U.pageHead(n.name + ' · ' + n.label, tr('Expected {down} down / {up} up', { down: F.speed(n.expectedDown), up: F.speed(n.expectedUp) }),
      write ? [U.btn(tr(n.enabled ? 'Pause' : 'Resume'), { icon: n.enabled ? 'pause' : 'play', onClick: function () { ST.updateNode(n.id, { enabled: !n.enabled }); U.toast(tr(n.enabled ? '{name} paused' : '{name} resumed', { name: n.name })); } }),
        U.btn(tr('Run test'), { icon: 'play', variant: 'primary', disabled: !n.enabled, title: n.enabled ? null : tr('Resume the node first'), onClick: function () { U.runTestDialog([n.id]); } })] : null,
      h('div', { class: 'crumb' }, h('a', { href: '#/nodes' }, tr('Nodes')), ' / ', n.name)));
    if (ST.missingPrimary(n)) {
      var remedy = write && n.engines.length ? tr('The primary engine is missing. In Settings, enable an installed engine and save engine schedules.') : tr('The primary engine is missing. Ask the administrator to check the agent installation.');
      root.appendChild(U.callout(remedy, 'warn', 'alert'));
    }
    var detailTabs = [{ value: 'overview', label: tr('Overview') }];
    if (write) detailTabs.push({ value: 'settings', label: tr('Settings') });
    detailTabs.push({ value: 'agent', label: tr('Agent') });
    root.appendChild(U.tabs(detailTabs, tab, function (v) { detailTab[n.id] = v; ST.refresh(); }));

    if (tab === 'overview') {
      var sum = S.nodeSummary(n.id, from, now), prev = S.nodeSummary(n.id, from - (now - from), from);
      var tiles = h('div', { class: 'grid cols-5 mb' });
      [[tr('Average download'), F.speed(sum.down.mean), U.deltaTag(sum.down.mean, prev.down.mean, true), tr('{percent}% of expected', { percent: F.num(sum.downPct, 0) })],
        [tr('Average upload'), F.speed(sum.up.mean), U.deltaTag(sum.up.mean, prev.up.mean, true), tr('{percent}% of expected', { percent: F.num(sum.upPct, 0) })],
        [tr('Median latency'), F.ms(sum.ping.median), U.deltaTag(sum.ping.median, prev.ping.median, false), tr('Jitter {value}', { value: F.ms(sum.jitter.mean) })],
        [tr('Success rate'), F.pct(sum.successRate, 1), U.deltaTag(sum.successRate, prev.successRate, true), tr('{failed} failed; {excluded} rate-limited excluded of {total}', { failed: F.count(sum.failed), excluded: F.count(sum.rateLimited), total: F.count(sum.count) })],
        [tr('Stability'), sum.stability == null ? '—' : F.num(sum.stability, 0) + '/100', null, tr('Steadiness of download speed')]].forEach(function (t) {
        tiles.appendChild(h('div', { class: 'card stat' }, h('div', { class: 'stat-label' }, t[0]), h('div', { class: 'stat-value tabnum', style: 'font-size:22px' }, t[1]), h('div', { class: 'row', style: 'gap:6px' }, t[2], h('span', { class: 'hint' }, t[3]))));
      });
      root.appendChild(tiles);
      var chartHost = h('div');
      var rs = ST.results({ nodeIds: [n.id], from: from });
      var chartResults = rs.filter(function (r) { return r.status !== 'failed' && (r.down != null || r.up != null); });
      var chartBody = h('div');
      if (chartResults.length < 3) chartBody.appendChild(U.callout(tr('Not enough data yet. A trend needs at least three completed tests.'), 'info', 'info'));
      chartBody.appendChild(chartHost);
      root.appendChild(U.card(tr('Speed over time'), ST.rangeLabels[ST.settings().range], chartBody));
      var expectedLines = [{ v: n.expectedDown, label: tr('Expected download'), color: 'var(--text-2)' }];
      if (n.expectedUp !== n.expectedDown) expectedLines.push({ v: n.expectedUp, label: tr('Expected upload'), color: 'var(--text-2)' });
      else expectedLines[0].label = tr('Expected download and upload');
      ST.charts.line(chartHost, {
        series: [{ id: 'd', name: tr('Download'), color: 'var(--s1)', points: rs.map(function (r) { return [r.ts, r.status === 'failed' ? null : r.down]; }) },
          { id: 'u', name: tr('Upload'), color: 'var(--s2)', points: rs.map(function (r) { return [r.ts, r.status === 'failed' ? null : r.up]; }) }],
        x: { type: 'time', min: from, max: now }, y: { min: 0, format: F.axisSpeed, unit: F.axisUnit() }, height: 280, label: tr('Download and upload for {name}', { name: n.name }),
        refLines: expectedLines, tipValue: function (s, v) { return F.speed(v); }
      });
      var recent = rs.slice(-12).reverse();
      root.appendChild(h('div', { class: 'mt' }, U.card(tr('Latest results'), null, h('div', { style: 'margin:-8px -18px -18px' }, U.table({
        columns: [
          { key: 'ts', label: tr('Time'), render: function (r) { return F.date(r.ts); } },
          { key: 'down', label: tr('Download'), num: true, render: function (r) { return F.speed(r.down); } },
          { key: 'up', label: tr('Upload'), num: true, render: function (r) { return F.speed(r.up); } },
          { key: 'ping', label: tr('Ping'), num: true, render: function (r) { return F.ms(r.ping); } },
          { key: 'ip', label: tr('Public IP'), render: function (r) { return h('span', { class: 'mono' }, r.ip); } },
          { key: 'st', label: tr('Status'), render: U.resultStatus }],
        rows: recent, onRow: function (r) { ST.openResult(r); }, rowAction: {
          column: 'ts', label: function (r) { return tr('Open result details for {name} at {time}', { name: n.name, time: F.date(r.ts) }); }, onClick: function (r) { ST.openResult(r); }
        } })),
      [h('a', { class: 'btn sm', href: '#/history' }, tr('All results'))])));
    }

    if (tab === 'settings') {
      var d = nodeSettingDrafts[n.id] || (nodeSettingDrafts[n.id] = { name: n.name, label: n.label, down: n.expectedDown, up: n.expectedUp, threads: n.threads, server: n.server, note: n.note || '', ispPlanId: n.ispPlanId || '', downTouched: false, upTouched: false });
      var serverOpts = [{ value: 'auto', label: tr('Choose the closest automatically') }].concat(ST.servers.map(function (s) { return { value: String(s.id), label: s.name + ' — ' + s.city }; }));
      var downInput = U.input(d.down, function (v) { d.down = v; d.downTouched = true; }, { type: 'number', min: 1 });
      var upInput = U.input(d.up, function (v) { d.up = v; d.upTouched = true; }, { type: 'number', min: 1 });
      var planField = h('div', { id: 'node-isp-plan' });
      function renderPlanField(plans) {
        var options = [{ value: '', label: tr('No ISP plan') }].concat(plans.map(function (p) { return { value: p.id, label: p.name + ' — ' + F.speed(p.advertisedDown) + ' / ' + F.speed(p.advertisedUp) }; }));
        U.clear(planField);
        planField.appendChild(U.field(tr('ISP plan'), U.select(options, d.ispPlanId, function (value) {
          d.ispPlanId = value;
          var selectedPlan = plans.filter(function (p) { return p.id === value; })[0];
          if (selectedPlan) {
            if (!d.downTouched) { d.down = selectedPlan.advertisedDown; downInput.value = d.down; }
            if (!d.upTouched) { d.up = selectedPlan.advertisedUp; upInput.value = d.up; }
          }
        }, 'auto'), n.isp ? tr('Choose a plan for {name}. Advertised speeds fill expected speeds unless you override them.', { name: n.isp.name }) : tr('A plan can be assigned after this node reports an ISP.')));
        if (focusPlan) focusPlanField(planField);
      }
      if (n.isp && n.isp.id && !ST.demo && ST.listISPPlans) {
        planField.appendChild(h('div', { role: 'status', class: 'hint' }, tr('Loading ISP plans…')));
        ST.listISPPlans(n.isp.id).then(function (plans) { if (planField.isConnected) renderPlanField(plans); }, function (error) {
          if (planField.isConnected) { U.clear(planField); planField.appendChild(U.callout(tr('Could not load ISP plans: {message}', { message: error.message }), 'warn', 'alert')); }
        });
      }
      var form = h('div', { class: 'stack', style: 'max-width:640px' },
        h('div', { class: 'field-row' }, U.field(tr('Node name'), U.input(d.name, function (v) { d.name = v; })), U.field(tr('What does it measure?'), U.input(d.label, function (v) { d.label = v; }))),
        n.isp && n.isp.id && !ST.demo ? planField : null,
        h('div', { class: 'field-row' }, U.field(tr('Expected download'), U.suffix(downInput, 'Mbps')), U.field(tr('Expected upload'), U.suffix(upInput, 'Mbps'))),
        h('span', { class: 'hint' }, tr('Use the speeds on your bill when known. Otherwise these are your own target and are shown as expected speed, not as a contracted plan.')),
        h('div', { class: 'field-row' }, ST.demo ? U.field(tr('Test server'), U.select(serverOpts, d.server, function (v) { d.server = v; }), tr('Which speed test server this node talks to.')) : null,
          U.field(tr('Parallel connections'), U.select([1, 2, 4, 6, 8, 12, 16, 32].map(function (x) { return { value: x, label: String(x) }; }), d.threads, function (v) { d.threads = +v; }), tr('Number of simultaneous download connections.'))),
        U.field(tr('Notes'), h('textarea', { class: 'input', rows: 3, onInput: function (e) { d.note = e.target.value; } }, d.note)),
        h('div', { class: 'row' }, U.btn(tr('Save changes'), { variant: 'primary', onClick: function () {
          if (!d.name.trim()) { U.toast(tr('Node name cannot be empty'), 'error'); return; }
          if (!(+d.down > 0) || !(+d.up > 0)) { U.toast(tr('Expected speeds must be above zero'), 'error'); return; }
          var patch = { name: d.name.trim(), label: d.label.trim(), ispPlanId: d.ispPlanId || null, expectedDown: +d.down, expectedUp: +d.up, threads: d.threads, note: d.note };
          if (!d.downTouched) delete patch.expectedDown;
          if (!d.upTouched) delete patch.expectedUp;
          if (ST.demo) patch.server = d.server;
          Promise.resolve(ST.updateNode(n.id, patch)).then(function () { delete nodeSettingDrafts[n.id]; U.toast(tr('Settings saved')); ST.refresh(); }, function (error) {
            U.toast(error.status === 409 ? tr('Another node already has this name.') : error.status === 412 ? tr('This node was changed elsewhere. Reload and try again.') : error.message, 'error');
          });
        } }), U.btn(tr('Discard'), { onClick: function () { delete nodeSettingDrafts[n.id]; discardEngineDraft(n.id); ST.refresh(); } })));
      root.appendChild(U.card(tr('Node settings'), null, form));
      var available = n.engines || ST.fleetEngines.map(function (e) { return e.value; }), engineRows = engineScheduleDraft(n);
      var engineForm = h('div', { class: 'stack', style: 'max-width:640px' });
      var adviceHost = h('div');
      var refreshAdvice = function () { U.clear(adviceHost); ST.bandwidth.advicePanel(adviceHost, n.id, engineRows); };
      ST.fleetEngines.forEach(function (choice) {
        var name = choice.value;
        var current = engineRows.filter(function (e) { return e.engine === name; })[0];
        var installed = available.indexOf(name) !== -1;
        var draft = Object.assign({ engine: name, interval: 60, offset: 0, enabled: false }, current || {});
        if (ST.bandwidth) draft.interval = ST.bandwidth.draftInterval(n.id, name, draft.interval);
        if (!current && installed) engineRows.push(draft); else if (current) { current.interval = draft.interval; draft = current; }
        var label = choice.label;
        engineForm.appendChild(h('div', { class: 'setting engine-setting' },
          h('div', null, h('strong', null, label), h('p', { class: 'hint' }, installed ? tr('Installed on this node') : tr('Not installed. Repair the agent installation, then wait for its heartbeat.'))),
            installed ? h('div', { class: 'row wrap' }, U.field(tr('{engine} interval', { engine: label }), U.input(draft.interval, function (v) { draft.interval = +v; engineEdited(n.id); if (ST.bandwidth) ST.bandwidth.setDraftInterval(n.id, name, +v); }, { type: 'number', min: 5, max: 1440, 'aria-label': tr('{engine} interval', { engine: label }), onBlur: function () { if (ST.bandwidth) { ST.bandwidth.setDraftInterval(n.id, name, draft.interval); refreshAdvice(); } } }), tr('minutes')),
            U.toggle(draft.enabled, function (v) { draft.enabled = v; engineEdited(n.id); }, tr('{engine} enabled', { engine: label }))) : null,
          installed && !ST.demo ? serverPicker(n.id, name, label) : null));
      });
      var selected = engineRows.filter(function (e) { return available.indexOf(e.engine) !== -1; });
      var replaceMissing = selected.length !== engineRows.length;
      var saveEngines = U.btn(tr('Save engine schedules'), { variant: 'primary', onClick: async function () {
        var reviewed = engineScheduleBases[n.id], intent = engineIntent(n, selected), planned = intent.payload();
        if (planned.some(function (e) { return !Number.isInteger(+e.interval) || +e.interval < 5 || +e.interval > 1440; })) { U.toast(tr('Intervals must be whole minutes between 5 and 1440.'), 'error'); return; }
        if (replaceMissing && !await U.confirm({ title: tr('Replace unavailable engine schedules?'), text: tr('Only installed engines will keep schedules. History and saved server selections will be preserved.'), confirm: tr('Save engine schedules') })) return;
        if (!intent.current()) { U.toast(editedDuringReviewError().message); return; }
        saveEngines.disabled = true;
        reviewEngineChanges(n, selected, reviewed, intent).then(function (outcome) { if (outcome === 'superseded' && !intent.current()) U.toast(editedDuringReviewError().message); if (outcome !== 'saved') return; if (intent.current()) discardEngineDraft(n.id); else engineScheduleBases[n.id] = engineScheduleSnapshot(n); U.toast(tr('Engine schedules saved')); ST.refresh(); }, function (error) { if (error.edited) { U.toast(error.message); return; } if (error.status === 412) { discardEngineDraft(n.id); ST.refresh(); } U.toast(error.status === 412 ? tr('Schedules changed elsewhere. Reload and try again.') : error.message, 'error'); }).finally(function () { saveEngines.disabled = false; });
      } });
      engineForm.appendChild(h('p', { class: 'hint' }, tr('Engines run one at a time. When nodes share a public IP, use a longer Ookla interval to avoid its rate limit.')));
      saveEngines.disabled = !selected.length;
      engineForm.appendChild(saveEngines);
      root.appendChild(U.card(tr('Test engines'), tr('Each engine has its own schedule. Results remain separate.'), engineForm));
      refreshAdvice();
      root.appendChild(adviceHost);
      root.appendChild(h('div', { class: 'mt' }, U.card(tr('Remove this node'), tr('Stops testing and removes the program from the machine.'), h('div', null,
        h('p', { class: 'text-2', style: 'margin-bottom:10px' }, tr('The results already collected for this node are deleted from the dashboard.')),
        U.btn(tr('Remove {name}', { name: n.name }), { variant: 'danger', icon: 'trash', onClick: function () {
          if (!ST.demo) { removeNodeDialog(n); return; }
          U.confirm({ title: tr('Remove {name}?', { name: n.name }), text: ST.demo ? tr('This deletes {count} results and uninstalls the program from the machine. This cannot be undone.', { count: ST.nodeResults(n.id).length }) : tr('This deletes the node and all of its results from the dashboard. This cannot be undone. The program on the machine stops reporting; remove it there as well if you no longer need it.'), confirm: tr('Remove node'), danger: true }).then(function (ok) {
            if (!ok) return;
            Promise.resolve(ST.removeNode(n.id)).then(function () { location.hash = '#/nodes'; U.toast(tr('{name} removed', { name: n.name })); }, function (error) { U.toast(error.status === 412 ? tr('This node was changed elsewhere. Reload and try again.') : error.message, 'error'); });
          });
        } })))));
    }

    if (tab === 'agent' && !ST.demo) {
      var stateChip = !n.enabled ? U.chip(tr('Paused'), '', 'pause') : n.status === 'offline' ? U.chip(tr('Not reporting'), 'warn', 'alert') : U.chip(tr('Running'), 'good', 'check');
      root.appendChild(U.card(tr('Program on the machine'), null, h('div', { class: 'stack' },
        U.kv([[tr('Machine'), h('span', { class: 'mono' }, n.host || '—')], [tr('Program version'), n.agent ? 'v' + n.agent : '—'], [tr('Last check-in'), n.lastSeen ? F.rel(n.lastSeen) : tr('Never')], [tr('Status'), stateChip]]),
        write && n.updateVersion ? h('div', { class: 'row wrap' }, U.btn(tr('Update to v{version}', { version: n.updateVersion }), { icon: 'refresh', onClick: function () {
          Promise.resolve(ST.updateAgent(n.id, n.updateVersion)).then(function () { U.toast(tr('Update queued: the program restarts when it is installed')); }, function (error) { U.toast(error.message, 'error'); });
        } })) : (n.updateVersion ? null : h('p', { class: 'hint' }, tr('The program is up to date.'))))));
    } else if (tab === 'agent') {
      var logs = [tr('info  agent started (v{version})', { version: n.agent }), tr('info  connected to {url}', { url: ST.settings().centerUrl }), tr('info  schedule received: every {interval} min, offset +{offset} min', { interval: n.interval, offset: n.offset }), last ? (last.status === 'failed' ? tr('info  last test failed: {error}', { error: last.error }) : tr('info  last test finished: {down} down, {up} up', { down: F.speed(last.down), up: F.speed(last.up) })) : tr('info  waiting for first test'), tr('info  heartbeat ok')];
      var logBox = h('pre', { class: 'code', style: 'min-height:120px' }, logs.join('\n'));
      var appendLog = function (line) { logBox.textContent += '\n' + line; logBox.scrollTop = logBox.scrollHeight; };
      root.appendChild(U.card(tr('Program on the machine'), null, h('div', { class: 'stack' },
        U.kv([[tr('Machine'), h('span', { class: 'mono' }, n.host || '—')], [tr('Program version'), tr(n.agent !== '1.4.2' ? 'v{version} (update available: v1.4.2)' : 'v{version} (latest)', { version: n.agent })], [tr('Last check-in'), last ? F.rel(last.ts) : tr('Never')], [tr('Status'), n.enabled ? U.chip(tr('Running'), 'good', 'check') : U.chip(tr('Paused'), '', 'pause')]]),
        h('div', { class: 'row wrap' },
          U.btn(tr('Update program'), { icon: 'refresh', disabled: n.agent === '1.4.2', onClick: function () { appendLog(tr('info  downloading v1.4.2 …')); setTimeout(function () { appendLog(tr('info  restarting')); }, 700); setTimeout(function () { ST.updateNode(n.id, { agent: '1.4.2' }); U.toast(tr('Program updated to v1.4.2')); }, 1500); } }),
          U.btn(tr('Restart'), { icon: 'refresh', onClick: function () { appendLog(tr('info  restart requested')); setTimeout(function () { appendLog(tr('info  agent started (v{version})', { version: n.agent })); U.toast(tr('Restarted')); }, 800); } }),
          U.btn(tr('Reinstall'), { onClick: function () { appendLog(tr('info  reinstalling …')); setTimeout(function () { appendLog(tr('info  done')); U.toast(tr('Reinstalled')); }, 1200); } })),
        h('div', null, h('div', { class: 'label', style: 'margin-bottom:6px' }, tr('Recent activity')), logBox))));
    }
  };

  function serverPicker(nodeId, engineName, label) {
    var query = '', catalog = null, error = '', busy = false;
    var list = h('div'), status = h('span', { class: 'hint' }, tr('Loading server list…'));
    var search = U.input('', function (value) { query = value.toLowerCase().trim(); drawRows(); }, { type: 'search', placeholder: tr('Search name, city or ISP'), 'aria-label': tr('Search {engine} servers', { engine: label }) });
    var refresh = U.btn(tr('Refresh server list'), { icon: 'refresh', onClick: refreshList });
    var automatic = U.btn(tr('Use automatic selection'), { onClick: function () { select('auto'); } });
    var controls = h('div', { class: 'row wrap' }, refresh, automatic, status);
    var root = h('div', { class: 'stack server-picker', style: 'width:100%' }, U.field(tr('Search {engine} servers', { engine: label }), search, tr('Search by server name, city or ISP.')), controls, list);

    function refreshList() {
      if (busy) return;
      busy = true; error = ''; refresh.disabled = true; refresh.textContent = tr('Finding servers…');
      ST.refreshServerCatalog(nodeId, engineName).then(function (found) { catalog = found; })
        .catch(function (failure) { error = failure.message; })
        .finally(function () { busy = false; refresh.disabled = false; refresh.textContent = tr('Refresh server list'); drawRows(); });
    }
    function select(serverId) {
      if (!catalog || busy) return;
      busy = true; automatic.disabled = true; error = '';
      ST.selectServer(nodeId, engineName, serverId, catalog.etag).then(function (selection) { catalog = selection; U.toast(tr('{engine} server selection saved', { engine: label })); })
        .catch(function (failure) { error = failure.status === 412 ? tr('Node settings changed elsewhere. Reload this page and try again.') : failure.message; U.toast(error, 'error'); })
        .finally(function () { busy = false; automatic.disabled = false; drawRows(); });
    }
    function drawRows() {
      U.clear(list);
      if (error) { status.textContent = tr('Server list unavailable'); list.appendChild(U.callout(tr('{message} Try refreshing the list.', { message: error }), 'warn', 'alert')); return; }
      if (!catalog) { status.textContent = tr('Loading server list…'); return; }
      var rows = (catalog.servers || []).filter(function (server) {
        return [server.name, server.city, server.isp, server.distanceKm].join(' ').toLowerCase().indexOf(query) >= 0;
      });
      if (engineName === 'ookla') rows.sort(function (a, b) { return (a.distanceKm == null ? Infinity : a.distanceKm) - (b.distanceKm == null ? Infinity : b.distanceKm) || a.name.localeCompare(b.name); });
      status.textContent = catalog.refreshedAt ? tr('{count} servers · updated {time}', { count: rows.length, time: F.rel(Date.parse(catalog.refreshedAt)) }) : tr('{count} servers · not refreshed yet', { count: rows.length });
      if (!rows.length) { list.appendChild(U.empty(catalog.servers.length ? tr('No servers match') : tr('No server list yet'), catalog.servers.length ? tr('Try a shorter search.') : tr('Refresh the list from the node first.'))); return; }
      var columns = [
        { key: 'name', label: tr('Server'), render: function (server) { return tr('{name} (#{id})', { name: server.name, id: server.id }); } },
        { key: 'city', label: tr('City'), render: function (server) { return server.city || '—'; } },
        { key: 'isp', label: tr('ISP'), render: function (server) { return server.isp || '—'; } }
      ];
      if (engineName === 'ookla') columns.push({ key: 'distance', label: tr('Distance'), num: true, render: function (server) { return server.distanceKm == null ? '—' : F.num(server.distanceKm, 1) + ' km'; } });
      columns.push({ key: 'select', label: '', render: function (server) { return U.btn(Number(catalog.serverId) === server.id ? tr('Pinned') : tr('Pin'), { size: 'sm', disabled: busy || Number(catalog.serverId) === server.id, onClick: function () { select(server.id); } }); } });
      list.appendChild(U.table({ columns: columns, rows: rows, cards: true }));
    }
    ST.serverCatalog(nodeId, engineName).then(function (found) { catalog = found; drawRows(); })
      .catch(function (failure) { error = failure.message; drawRows(); });
    return root;
  }
})();
