/* Settings: general, speed test engine, location service, notifications, data, access. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt;
  var tr = ST.i18n.t;
  var tab = 'general';

  // An SMTP relay accepting a message does not prove it reached the inbox, so a sent email test claims only acceptance.
  function sentTestMessage(channel, text) {
    return channel === 'email' ? tr('Test email accepted by the mail server. Delivery to the inbox is not confirmed.') : text;
  }

  function row(title, desc, ctl) {
    var control = h('div', { class: 's-ctl' }, ctl);
    Array.prototype.forEach.call(control.querySelectorAll('select'), function (select, index) {
      select.setAttribute('aria-label', index ? tr('{title} {index}', { title: title, index: index + 1 }) : title);
    });
    return h('div', { class: 'setting' }, h('div', null, h('div', { style: 'font-weight:600' }, title), desc ? h('div', { class: 'hint' }, desc) : null), control);
  }
  function markFocusChoices(control, group, choices) {
    choices.forEach(function (choice, index) {
      control.children[index].setAttribute('data-settings-focus', group + ':' + choice.value);
    });
    return control;
  }
  // Stable, locale-independent focus key for a single field, so a late redraw can return focus to its replacement.
  function markFocusField(control, key) {
    control.setAttribute('data-settings-focus', 'field:' + key);
    return control;
  }
  function watchTabsOverflow(frame, tabs) {
    var observer = typeof ResizeObserver === 'function' ? new ResizeObserver(update) : null;
    function update() {
      var remaining = tabs.scrollWidth - tabs.clientWidth - tabs.scrollLeft;
      frame.classList.toggle('has-overflow-start', tabs.scrollLeft > 1);
      frame.classList.toggle('has-overflow-end', remaining > 1);
    }
    tabs.addEventListener('scroll', update, { passive: true });
    window.addEventListener('resize', update);
    if (observer) {
      observer.observe(tabs);
      Array.prototype.forEach.call(tabs.children, function (button) { observer.observe(button); });
    }
    update();
    return function () {
      tabs.removeEventListener('scroll', update);
      window.removeEventListener('resize', update);
      if (observer) observer.disconnect();
    };
  }
  var real = !ST.demo, pending = {};
  function saved() { if (!real) U.toast(tr('Saved')); }
  function saveLanguage(select, language) {
    if (!real) {
      ST.setSettings({ language: language });
      // Literal: setLanguage already ran, and the language test waits for English "Saved".
      U.toast(tr('Saved'));
      return;
    }
    ST.saveLanguage(language).then(function (result) {
      // Literal: the new language is already applied, and the language test waits for English "Saved".
      if (!result.stale) U.toast(tr('Saved'));
    }, function () {
      select.value = ST.settings().language || 'en';
      U.toast(tr('Could not save language'), 'error');
    });
  }
  function fail(error) {
    U.toast(error.status === 412 ? tr('Settings were changed elsewhere. Reload the page and try again.') : error.status === 422 ? invalidMessage(error) : error.message, 'error');
  }
  // Edition names come from the API: keep short printable text only (the DOM insert is textContent-safe anyway).
  function editionName(value) {
    if (typeof value !== 'string') return '';
    return value.replace(/[\u0000-\u001f\u007f-\u009f]/g, '').trim().slice(0, 80);
  }
  function offlineDatabasesView(meta) {
    var databases = meta && typeof meta === 'object' && meta.offlineDatabases && typeof meta.offlineDatabases === 'object' && !Array.isArray(meta.offlineDatabases) ? meta.offlineDatabases : null;
    if (!databases) return null;
    var city = editionName(databases.city), asn = editionName(databases.asn);
    if (!city && !asn) return null;
    var dbip = /^db-?ip(?![a-z0-9])/i;
    var pairs = [city ? [tr('City database'), city] : null, asn ? [tr('ASN database'), asn] : null];
    var credit = dbip.test(city) || dbip.test(asn) ? U.dbipLink() : null;
    return h('div', { class: 'stack' }, h('b', null, tr('Active offline databases')), U.kv(pairs), credit ? h('p', { class: 'hint' }, credit) : null);
  }
  function geoProvidersView() {
    var panel = h('div', { class: 'stack', 'aria-live': 'polite' }, h('p', { role: 'status' }, tr('Loading provider status…')));
    if (!real) {
      U.clear(panel);
      panel.appendChild(U.kv([[tr('Providers'), tr('Demo data')], [tr('Daily usage'), tr('Available on a connected command center')] ]));
      return panel;
    }
    ST.api.request('/api/ip/providers?include=offlineDatabases').then(function (result) {
      U.clear(panel);
      (result.data || []).forEach(function (provider) {
        var labels = { 'ip-api': tr('ip-api.com'), 'ipinfo-lite': tr('IPinfo Lite'), ipwho: tr('ipwho.is'), freeipapi: tr('freeipapi.com'), geojs: tr('GeoJS'), 'ipapi-co': tr('ipapi.co'), ipgeolocation: tr('ipgeolocation.io'), ripestat: tr('RIPEstat') };
        var needsKey = provider.name === 'ipinfo-lite' || provider.name === 'ipgeolocation';
        var count = F.num(provider.requestsToday);
        var budget = F.num(provider.dailyBudget);
        var hint = needsKey && provider.keyConfigured && provider.dailyBudget === 0 ? tr('Key configured · {count} requests today · no local daily cap', { count: count })
          : needsKey && provider.keyConfigured ? tr('Key configured · {count} / {budget} requests today', { count: count, budget: budget })
          : needsKey && provider.dailyBudget === 0 ? tr('Key not set · {count} requests today · no local daily cap', { count: count })
          : needsKey ? tr('Key not set · {count} / {budget} requests today', { count: count, budget: budget })
          : provider.dailyBudget === 0 ? tr('No key required · {count} requests today · no local daily cap', { count: count })
          : tr('No key required · {count} / {budget} requests today', { count: count, budget: budget });
        panel.appendChild(h('div', { class: 'row between wrap' },
          h('div', { class: 'stack' }, h('b', null, Object.prototype.hasOwnProperty.call(labels, provider.name) ? labels[provider.name] : provider.name), h('span', { class: 'hint' }, hint)),
          U.chip(provider.enabled ? tr('On') : tr('Off'), provider.enabled ? 'good' : 'warn')));
      });
      if (!(result.data || []).length) panel.appendChild(U.empty(tr('No providers configured'), tr('Check the command center environment configuration.')));
      var offline = offlineDatabasesView(result.meta);
      if (offline) panel.appendChild(offline);
    }, function () {
      U.clear(panel); panel.appendChild(U.callout(tr('Provider status is unavailable. Retry after the command center database is reachable.'), 'warn', 'info'));
    });
    return panel;
  }
  function invalidMessage(error) {
    var fields = error.errors && typeof error.errors === 'object' ? Object.keys(error.errors) : [];
    return fields.length ? tr('Check these fields: {fields}.', { fields: fields.join(', ') }) : tr('Some values are not valid. Check them and try again.');
  }
  // Demo mode keeps its instant local edits. With a real center nothing is saved until the owner finishes typing (the
  // change event) or picks a value, because every save is a request that the center validates.
  var activityFilter = '';
  function set(patch, silent) {
    if (!real) return ST.setSettings(patch, silent);
    Object.assign(pending, patch);
    if (silent) return Promise.resolve();
    return flush();
  }
  function flush() {
    var patch = pending; pending = {};
    if (!Object.keys(patch).length) return Promise.resolve();
    return Promise.resolve(ST.setSettings(patch)).then(function () { U.toast(tr('Saved')); }, function (error) { fail(error); return false; });
  }

  ST.pages.settings = function (root) {
    if (!ST.can.write()) return viewerSettings(root);
    var s = ST.settings();
    root.appendChild(U.pageHead(tr('Settings'), tr('Preferences for this dashboard and for every node.')));
    var sections = [
      { value: 'general', label: tr('General') }, { value: 'engine', label: tr('Speed test') }, { value: 'geo', label: tr('Location') },
      { value: 'notify', label: tr('Notifications') }, { value: 'data', label: tr('Data') }, { value: 'bandwidth', label: tr('Bandwidth') }, { value: 'access', label: tr('Access') }].concat(real ? [
      { value: 'activity', label: tr('Activity log') }, { value: 'delivery-history', label: tr('Delivery history') }
    ] : []);
    var settingsTabs = markFocusChoices(U.tabs(sections, tab, function (v) { tab = v; ST.refresh(); }), 'tab', sections);
    var tabsFrame = h('div', { class: 'tabs-scroll' }, settingsTabs);
    root.appendChild(tabsFrame);
    var body = h('div', { class: 'card card-pad', style: 'max-width:860px' });
    if (real) body.addEventListener('change', function () { flush(); });
    root.appendChild(body);

    // ---- Real-mode tabs: secrets are write-only, tests go through the center, exports are downloads of the API. ----
    function realNotify() {
      var channels = [
        { key: 'email', name: 'Email', to: 'Address', toHint: 'ops@example.com', secret: 'SMTP password', secretHint: 'Only if your mail server asks for one', needsTo: true },
        { key: 'telegram', name: 'Telegram', to: 'Chat ID', toHint: '-1001234567890', secret: 'Bot token', secretHint: 'From @BotFather', needsTo: true },
        { key: 'slack', name: 'Slack', secret: 'Webhook URL', secretHint: 'https://hooks.slack.com/services/…' },
        { key: 'webhook', name: 'Webhook', secret: 'URL', secretHint: 'https://example.com/hook' }];
      // Quiet hours for messages: both ends or neither, so a half-typed window is kept here and saved when complete.
      var qh = { start: s.notifyQuietStart || '', end: s.notifyQuietEnd || '' };
      function saveQuiet() {
        if (!!qh.start !== !!qh.end) return;
        set({ notifyQuietStart: qh.start, notifyQuietEnd: qh.end, notifyQuietTimezone: ST.timezone() });
      }
      body.appendChild(row(tr('Quiet hours'), tr('Alert messages wait until the quiet hours end. Test messages are always sent.'), h('div', { class: 'stack', style: 'gap:8px' },
        h('div', { class: 'row' },
          U.input(qh.start, function (v) { qh.start = v; }, { type: 'time', 'aria-label': tr('Hold messages from'), onChange: saveQuiet }), h('span', { class: 'muted' }, tr('to')),
          U.input(qh.end, function (v) { qh.end = v; }, { type: 'time', 'aria-label': tr('Hold messages until'), onChange: saveQuiet })),
        h('label', { class: 'check' }, h('input', { type: 'checkbox', checked: s.notifyQuietCritical !== false, 'aria-label': tr('Critical alerts are still delivered'), onChange: function (e) { set({ notifyQuietCritical: e.target.checked }); } }), tr('Critical alerts are still delivered')))));
      channels.forEach(function (c) {
        var cfg = s.notify[c.key] || { on: false, to: '', configured: false };
        var channelLabel = tr(c.name);
        var controls = [h('div', { style: 'text-align:right' }, U.toggle(cfg.on, function (v) {
          set({ notify: withChannel(c.key, { on: v }) });
        }, tr('Enable {name}', { name: channelLabel })))];
        if (c.needsTo) controls.push(U.input(cfg.to, function (v) { set({ notify: withChannel(c.key, { to: v }) }, true); }, { placeholder: c.toHint, 'aria-label': tr('{field} for {name}', { field: tr(c.to), name: channelLabel }) }));
        controls.push(U.input('', function (v) { set({ notify: withChannel(c.key, { secret: v }) }, true); },
          { type: 'password', autocomplete: 'off', placeholder: cfg.configured ? tr('Saved — type to replace') : (c.secretHint.indexOf('://') > 0 ? c.secretHint : tr(c.secretHint)), 'aria-label': tr('{field} for {name}', { field: tr(c.secret), name: channelLabel }) }));
        controls.push(h('div', { class: 'row', style: 'justify-content:flex-end;gap:8px' },
          cfg.configured || cfg.to ? h('span', { class: 'hint' }, cfg.configured ? U.icon('check', 12) : null, cfg.configured ? tr(' Credentials saved') : '') : null,
          U.btn(tr('Send a test'), { size: 'sm', onClick: function () { sendTest(c); } })));
        body.appendChild(row(channelLabel, null, h('div', { class: 'stack', style: 'gap:8px' }, controls)));
      });
      body.appendChild(h('p', { class: 'hint', style: 'margin-top:12px' }, tr('Secrets are stored encrypted and are never shown again. Leave a secret empty to keep the saved one.')));
      body.appendChild(h('h3', { style: 'margin:24px 0 8px;font-size:1rem' }, tr('Events and message templates')));
      body.appendChild(h('p', { class: 'hint', style: 'margin:0 0 12px' }, tr('Turn events on or off, then edit the wording per channel. Select a channel and load its template before editing. Placeholders use curly braces, for example {node} and {download}.')));
      var catalog = h('div', { class: 'stack', style: 'gap:12px', 'aria-busy': 'true' }, h('p', { class: 'hint' }, tr('Loading events…')));
      body.appendChild(catalog);
      ST.notificationEvents().then(function (events) {
        U.clear(catalog); catalog.removeAttribute('aria-busy');
        // The center names and describes its events in English; the card shows and labels each one in the language of the page.
        events.forEach(function (ev) { catalog.appendChild(eventCard(Object.assign({}, ev, { title: tr(ev.title) }))); });
      }, function (error) {
        U.clear(catalog); catalog.removeAttribute('aria-busy');
        catalog.appendChild(U.callout(error.message || tr('Could not load notification events.'), 'crit', 'alert'));
      });
    }
    function eventCard(ev) {
      var channel = 'telegram';
      var description = ev.key === 'test.overdue' ? tr('No scheduled test result within the grace minutes after it was due.') : ev.key === 'test.on_schedule' ? tr('A result arrived after an overdue alert.') : '';
      var loadSequence = 0, previewSequence = 0, previewTimer = 0;
      var nodeSelect, nodeInput, nodeHint, nodeRequest = 0, nodeLoading = false, nodeLoaded = false;
      var editor = h('textarea', { class: 'input', rows: 6, style: 'width:100%;font-family:var(--mono,monospace)', 'aria-label': tr('Template for {title}', { title: ev.title }), placeholder: tr('Load a template to edit it.'), disabled: true, value: '' });
      var preview = h('pre', { class: 'hint', style: 'white-space:pre-wrap;margin:0;min-height:4em', role: 'status', 'aria-live': 'polite' }, tr('Preview appears here.'));
      var loadButton = U.btn(tr('Load'), { size: 'sm', onClick: loadTemplate });
      var previewButton = U.btn(tr('Preview now'), { size: 'sm', disabled: true, onClick: function () { previewTemplate(0); } });
      var saveButton = U.btn(tr('Save template'), { size: 'sm', variant: 'primary', disabled: true, onClick: function () {
        var requestedChannel = channel, request = loadSequence;
        saveButton.disabled = true;
        ST.saveNotificationTemplate(ev.key, requestedChannel, editor.value).then(function () {
          if (request === loadSequence && requestedChannel === channel) U.toast(tr('Template saved'));
        }, fail).finally(function () { if (request === loadSequence) saveButton.disabled = false; });
      } });
      var resetButton = U.btn(tr('Reset to default'), { size: 'sm', disabled: true, onClick: function () {
        var requestedChannel = channel, request = loadSequence;
        resetButton.disabled = true;
        ST.resetNotificationTemplate(ev.key, requestedChannel).then(function (t) {
          if (request !== loadSequence || requestedChannel !== channel) return;
          editor.value = t.body; preview.textContent = tr('Preview appears here.'); U.toast(tr('Template reset')); previewTemplate(450);
        }, fail).finally(function () { if (request === loadSequence) resetButton.disabled = false; });
      } });
      var testButton = U.btn(tr('Send test'), { size: 'sm', disabled: true, onClick: function () {
        var requestedChannel = channel, request = loadSequence;
        testButton.disabled = true;
        ST.sendEventTemplateTest(ev.key, requestedChannel).then(function (delivery) {
          if (request !== loadSequence || requestedChannel !== channel) return;
          U.toast(delivery.status === 'sent' ? sentTestMessage(requestedChannel, tr('Test message delivered')) : delivery.status === 'submitted' ? tr('Test submitted to service. Check Delivery history for the final result.') : delivery.status === 'uncertain' ? tr('Test outcome uncertain. Check Delivery history before retrying.') : delivery.status === 'pending' ? tr('Test is still pending. Check Delivery history.') : delivery.error || tr('Test message failed'), delivery.status === 'sent' ? null : delivery.status === 'submitted' || delivery.status === 'uncertain' || delivery.status === 'pending' ? 'warn' : 'error');
        }, fail).finally(function () { ST.deliveryHistory.refresh(); if (request === loadSequence) testButton.disabled = false; });
      } });
      function syncNodeToggle() {
        if (!nodeInput) return;
        nodeInput.disabled = nodeLoading || !nodeLoaded || !ev.enabled;
        nodeHint.textContent = ev.enabled ? tr('This node follows the global event setting unless you turn it off here.') : tr('Turn on the event above before changing its node settings.');
      }
      function loadNodeSetting() {
        if (!nodeSelect || !ev.enabled) return;
        var nodeID = nodeSelect.value, request = ++nodeRequest;
        nodeLoading = true; nodeLoaded = false; nodeInput.checked = false; syncNodeToggle();
        ST.notificationNodeEnabled(ev.key, nodeID).then(function (enabled) {
          if (request !== nodeRequest) return;
          nodeInput.checked = enabled; nodeLoading = false; nodeLoaded = true; syncNodeToggle();
        }, function (error) {
          if (request !== nodeRequest) return;
          nodeLoading = false; nodeLoaded = false; syncNodeToggle(); fail(error);
        });
      }
      function saveNodeSetting(enabled) {
        if (!nodeSelect || !ev.enabled) return;
        var nodeID = nodeSelect.value, request = ++nodeRequest;
        nodeLoading = true; syncNodeToggle();
        ST.setNotificationNodeEnabled(ev.key, nodeID, enabled).then(function () {
          if (request !== nodeRequest) return;
          nodeInput.checked = enabled; nodeLoading = false; nodeLoaded = true; syncNodeToggle(); U.toast(tr('Saved'));
        }, function (error) {
          if (request !== nodeRequest) return;
          nodeInput.checked = !enabled; nodeLoading = false; nodeLoaded = true; syncNodeToggle(); fail(error);
        });
      }
      function nodeOverrides() {
        if (!ev.nodeScoped) return null;
        var nodes = ST.nodes();
        if (!nodes.length) return U.callout(tr('Add a node before setting per-node event preferences.'), null, 'info');
        nodeSelect = U.select(nodes.map(function (node) { return { value: node.id, label: node.name }; }), nodes[0].id, loadNodeSetting);
        nodeInput = U.toggle(false, saveNodeSetting, tr('Enable {title} for {name}', { title: ev.title, name: nodes[0].name })).querySelector('input');
        nodeHint = h('p', { class: 'hint' }, tr('Loading this node setting…'));
        var toggle = h('span', { class: 'switch' }, nodeInput, h('i'));
        nodeSelect.addEventListener('change', function () {
          var node = nodes.find(function (item) { return item.id === nodeSelect.value; });
          nodeInput.setAttribute('aria-label', node ? tr('Enable {title} for {name}', { title: ev.title, name: node.name }) : tr('Enable {title} for selected node', { title: ev.title }));
        });
        var section = h('div', { class: 'stack', 'data-node-event-key': ev.key },
          U.field(tr('Node'), nodeSelect), row(tr('Send for this node'), tr('The event must also be enabled globally.'), toggle), nodeHint);
        if (ev.enabled) loadNodeSetting(); else syncNodeToggle();
        return section;
      }
      var severitySelect = U.select([{ value: 'info', label: tr('info') }, { value: 'warn', label: tr('warn') }, { value: 'crit', label: tr('crit') }], ev.severity);
      severitySelect.setAttribute('aria-label', tr('Severity for {title}', { title: ev.title }));
      var channelToggles = ['telegram', 'email', 'slack', 'webhook'].map(function (name) {
        var control = h('input', { type: 'checkbox', checked: ev.channels.indexOf(name) >= 0, 'aria-label': tr('Route {title} to {channel}', { title: ev.title, channel: name }) });
        return { name: name, control: control, label: h('label', { class: 'check' }, control, tr(name.charAt(0).toUpperCase() + name.slice(1))) };
      });
      var thresholdInputs = {}, thresholdRules = {};
      function thresholdRule(name) {
        var words = name.replaceAll('_', ' ');
        // Whole-number thresholds name their own range and wording; every other threshold keeps the numeric default.
        var rules = {
          for_tests: { min: 1, max: 100, step: 1 },
          grace_minutes: { min: 1, max: 1440, step: 1, label: tr('Grace minutes'), ariaLabel: tr('Grace minutes for {title}', { title: ev.title }), error: tr('Enter whole grace minutes from 1 to 1440.') }
        };
        return Object.assign({ min: 0, max: name.indexOf('_pct') >= 0 ? 100 : null, step: 'any', label: tr('Threshold {name}', { name: words }), ariaLabel: tr('Threshold {name} for {title}', { name: words, title: ev.title }), error: tr('Enter a valid value for every threshold.') }, rules[name]);
      }
      var thresholdFields = Object.keys(ev.thresholds || {}).map(function (name) {
        var rule = thresholdRules[name] = thresholdRule(name);
        var input = U.input(ev.thresholds[name], null, { type: 'number', min: rule.min, max: rule.max, step: rule.step, 'aria-label': rule.ariaLabel });
        thresholdInputs[name] = input;
        return U.field(rule.label, input);
      });
      var cooldownInput = U.input(ev.cooldownSeconds || 0, null, { type: 'number', min: 0, max: 604800, step: 1, 'aria-label': tr('Cooldown seconds for {title}', { title: ev.title }) });
      var repeatInput = U.input(ev.repeatSeconds || 0, null, { type: 'number', min: 0, max: 604800, step: 1, 'aria-label': tr('Repeat interval seconds for {title}', { title: ev.title }) });
      var maintenanceStart = U.input(ev.maintenanceStart || '', null, { type: 'time', 'aria-label': tr('Maintenance starts for {title}', { title: ev.title }) });
      var maintenanceEnd = U.input(ev.maintenanceEnd || '', null, { type: 'time', 'aria-label': tr('Maintenance ends for {title}', { title: ev.title }) });
      var maintenanceTimezone = U.input(ev.maintenanceTimezone || 'UTC', null, { 'aria-label': tr('Maintenance time zone for {title}', { title: ev.title }), placeholder: 'Asia/Bangkok' });
      var ispScope = U.input((ev.ispScopes || []).join(', '), null, { 'aria-label': tr('ISP scope for {title}', { title: ev.title }), placeholder: tr('Leave empty for every ISP') });
      var saveEventButton = U.btn(tr('Save event settings'), { size: 'sm', variant: 'primary', onClick: saveEventSettings });
      function saveEventSettings() {
        var selected = channelToggles.filter(function (item) { return item.control.checked; }).map(function (item) { return item.name; });
        if (!selected.length) { U.toast(tr('Select at least one delivery channel.'), 'error'); return; }
        var thresholds = {};
        var invalidThreshold = Object.keys(thresholdInputs).map(function (name) {
          var rule = thresholdRules[name], raw = String(thresholdInputs[name].value).trim();
          thresholds[name] = Number(raw);
          var valid = raw !== '' && Number.isFinite(thresholds[name]) && thresholds[name] >= rule.min && (rule.max === null || thresholds[name] <= rule.max) && (rule.step !== 1 || Number.isInteger(thresholds[name]));
          return valid ? '' : rule.error;
        }).filter(Boolean)[0];
        if (invalidThreshold) { U.toast(invalidThreshold, 'error'); return; }
        var body = {
          severity: severitySelect.value, channels: selected, thresholds: thresholds,
          cooldownSeconds: Number(cooldownInput.value), repeatSeconds: Number(repeatInput.value),
          maintenanceStart: maintenanceStart.value, maintenanceEnd: maintenanceEnd.value,
          maintenanceTimezone: maintenanceTimezone.value.trim(),
          ispScopes: ispScope.value.split(',').map(function (value) { return value.trim(); }).filter(Boolean)
        };
        saveEventButton.disabled = true;
        ST.updateNotificationEvent(ev.key, body).then(function (updated) {
          ev.severity = updated.severity; ev.channels = updated.channels; ev.thresholds = updated.thresholds;
          ev.cooldownSeconds = updated.cooldownSeconds; ev.repeatSeconds = updated.repeatSeconds;
          ev.maintenanceStart = updated.maintenanceStart; ev.maintenanceEnd = updated.maintenanceEnd;
          ev.maintenanceTimezone = updated.maintenanceTimezone; ev.ispScopes = updated.ispScopes;
          U.toast(tr('Event settings saved'));
        }, fail).finally(function () { saveEventButton.disabled = false; });
      }
      var channelSelect = U.select([{ value: 'telegram', label: tr('Telegram') }, { value: 'email', label: tr('Email') }, { value: 'slack', label: tr('Slack') }, { value: 'webhook', label: tr('Webhook') }], channel, function (value) { channel = value; loadTemplate(); });
      channelSelect.setAttribute('aria-label', tr('Template channel for {title}', { title: ev.title }));
      var templateActions = h('div', { class: 'row', style: 'gap:8px;flex-wrap:wrap' }, loadButton, previewButton, saveButton, resetButton, testButton);
      var editorFields = h('details', { class: 'stack', style: 'gap:8px' }, h('summary', null, tr('Severity, delivery and rule settings')),
        U.field(tr('Severity'), severitySelect), h('div', { class: 'stack', 'aria-label': tr('Delivery channels for {title}', { title: ev.title }) }, channelToggles.map(function (item) { return item.label; })),
        thresholdFields, U.field(tr('Cooldown (seconds)'), cooldownInput), U.field(tr('Repeat interval (seconds)'), repeatInput),
        h('div', { class: 'row', style: 'gap:8px;flex-wrap:wrap' }, U.field(tr('Maintenance starts'), maintenanceStart), U.field(tr('Maintenance ends'), maintenanceEnd)),
        U.field(tr('Maintenance time zone'), maintenanceTimezone), U.field(tr('ISP scopes'), ispScope, tr('Comma-separated ISP names; leave empty to match every ISP.')), saveEventButton);
      var globalToggle = U.toggle(ev.enabled, function (v) {
        ST.updateNotificationEvent(ev.key, { enabled: v }).then(function (updated) {
          ev.enabled = updated.enabled;
          if (ev.enabled) loadNodeSetting(); else { nodeRequest++; nodeLoading = false; nodeLoaded = false; if (nodeInput) nodeInput.checked = false; syncNodeToggle(); }
          U.toast(tr('Saved'));
        }, function (error) { globalToggle.querySelector('input').checked = ev.enabled; fail(error); });
      }, tr('Enable {title}', { title: ev.title }));
      var box = h('div', { class: 'stack', style: 'gap:8px;padding-top:8px;border-top:1px solid var(--border)', 'data-event-key': ev.key },
        h('div', { class: 'row', style: 'justify-content:space-between;gap:12px;align-items:center' },
          h('div', null, h('div', { style: 'font-weight:600' }, ev.title), description ? h('div', { class: 'hint' }, description) : null, h('div', { class: 'hint' }, ev.key + ' · ' + ev.category)),
          globalToggle), nodeOverrides(),
        editorFields, U.field(tr('Template channel'), channelSelect), templateActions, editor, preview);
      editor.addEventListener('input', function () { previewTemplate(450); });

      function loadTemplate() {
        var requestedChannel = channel, request = ++loadSequence;
        previewSequence++;
        if (previewTimer) clearTimeout(previewTimer);
        loadButton.disabled = true;
        editor.disabled = true;
        previewButton.disabled = true;
        saveButton.disabled = true;
        resetButton.disabled = true;
        editor.value = '';
        preview.textContent = tr('Preview appears here.');
        ST.notificationTemplate(ev.key, requestedChannel).then(function (t) {
          if (request !== loadSequence) return;
          editor.value = t.body;
          editor.disabled = false;
          previewButton.disabled = false;
          saveButton.disabled = false;
          resetButton.disabled = false;
          testButton.disabled = false;
          previewTemplate(300);
        }, function (error) {
          if (request === loadSequence) fail(error);
        }).finally(function () {
          if (request !== loadSequence) return;
          loadButton.disabled = false;
        });
      }
      function previewTemplate(delay) {
        var request = ++previewSequence, requestedChannel = channel, body = editor.value;
        if (previewTimer) clearTimeout(previewTimer);
        previewTimer = setTimeout(function () {
          preview.textContent = tr('Updating preview…');
          ST.previewNotificationTemplate(ev.key, requestedChannel, body).then(function (result) {
            if (request !== previewSequence || requestedChannel !== channel || body !== editor.value) return;
            preview.textContent = result.body;
          }, function (error) {
            if (request === previewSequence && requestedChannel === channel && body === editor.value) {
              preview.textContent = error.message || tr('Preview could not be updated.');
            }
          });
        }, delay);
      }
      return box;
    }
    function withChannel(key, patch) {
      var notify = Object.assign({}, pending.notify);
      notify[key] = Object.assign({}, notify[key], patch);
      return notify;
    }
    function sendTest(c) {
      return flush().then(function () { return ST.testNotification(c.key); }).then(function (delivery) {
        if (delivery.status === 'sent') U.toast(sentTestMessage(c.key, tr('Test message sent to {name}', { name: tr(c.name) })));
        else if (delivery.status === 'submitted') U.toast(tr('Test submitted to service. Check Delivery history for the final result.'), 'warn');
        else if (delivery.status === 'uncertain') U.toast(tr('Test outcome uncertain. Check Delivery history before retrying.'), 'warn');
        else if (delivery.status === 'pending') U.toast(tr('Test is still pending. Check Delivery history.'), 'warn');
        else U.toast(delivery.error ? tr('The test to {name} did not go through: {error}', { name: tr(c.name), error: delivery.error }) : tr('The test to {name} did not go through.', { name: tr(c.name) }), 'error');
      }, function (error) {
        U.toast(error.status === 422 ? tr('{name} is not set up yet. Turn it on and fill in its details first.', { name: tr(c.name) }) : error.message, 'error');
      }).finally(function () { ST.deliveryHistory.refresh(); });
    }
    function realData() {
      body.appendChild(row(tr('Keep results for'), tr('Older results are removed automatically every night.'), U.select([{ value: 30, label: tr('30 days') }, { value: 90, label: tr('90 days') }, { value: 365, label: tr('1 year') }, { value: 1095, label: tr('3 years') }, { value: 0, label: tr('Forever') }], s.retentionDays, function (v) { set({ retentionDays: +v }); })));
      function download(path, name) { var a = h('a', { href: path, download: name }); document.body.appendChild(a); a.click(); a.remove(); }
      body.appendChild(row(tr('Export all results'), tr('Everything in one file, for spreadsheets or backups.'), h('div', { class: 'row', style: 'justify-content:flex-end' },
        U.btn(tr('CSV'), { icon: 'download', onClick: function () { download('/api/export/results.csv', 'speedtest-all.csv'); } }),
        U.btn(tr('JSON'), { icon: 'download', onClick: function () { download('/api/export/results.json', 'speedtest-all.json'); } }))));
    }
    // A viewer may change only the password of the signed-in account. Every other settings control writes data.
    function viewerSettings(host) {
      host.appendChild(U.pageHead(tr('Settings')));
      var card = h('div', { class: 'card card-pad', style: 'max-width:860px' });
      host.appendChild(card);
      card.appendChild(row(tr('Password'), tr('Change the password you sign in with. Other sessions are signed out.'), U.btn(tr('Change password…'), { size: 'sm', onClick: passwordDialog })));
    }
    function passwordDialog() {
      var cur = '', next = '', again = '', box = h('div'), layer;
      function problem(msg) { U.clear(box); if (msg) box.appendChild(U.callout(msg, 'crit', 'alert')); }
      layer = U.modal({ title: tr('Change password'),
        body: h('div', { class: 'stack' },
          U.field(tr('Current password'), U.input('', function (v) { cur = v; }, { type: 'password', autocomplete: 'current-password' })),
          U.field(tr('New password'), U.input('', function (v) { next = v; }, { type: 'password', autocomplete: 'new-password' }), tr('Use a long, unique passphrase (at least 12 characters).')),
          U.field(tr('New password again'), U.input('', function (v) { again = v; }, { type: 'password', autocomplete: 'new-password' })), box),
        actions: function (l) {
          return [U.btn(tr('Cancel'), { onClick: l.close }), U.btn(tr('Change password'), { variant: 'primary', onClick: function (e) {
            if (!cur) return problem(tr('Enter your current password.'));
            if (next.length < 12) return problem(tr('The new password needs at least 12 characters.'));
            if (next !== again) return problem(tr('The two new passwords are not the same.'));
            var button = e.currentTarget; button.disabled = true; problem(null);
            ST.changePassword(cur, next).then(function () { l.close(); U.toast(tr('Password changed')); }, function (error) {
              button.disabled = false;
              problem(error.status === 401 || error.status === 403 ? tr('The current password is not right.') : error.status === 422 ? tr('That password is not allowed. Choose a longer or less common one.') : error.message);
            });
          } })];
        } });
    }
    // Two-factor sign-in: an authenticator app makes a 6-digit code at sign-in; ten one-time recovery codes are the way back in.
    function twoFactorBox() {
      var box = h('div');
      var latest = 0;
      function reload(restore) {
        var url = document.URL, call = ++latest;
        // Redraw the section. Its main element takes focus only if focus was in the section (clearing it leaves focus on body),
        // the page did not change and no dialog is open. A late, superseded response never redraws or moves focus.
        function show(nodes, main) {
          U.clear(box);
          nodes.forEach(function (node) { box.appendChild(node); });
          if (restore && document.URL === url && document.activeElement === document.body && !document.querySelector('[role="dialog"]')) main.focus();
        }
        function message(text) { var hint = h('div', { class: 'hint', tabindex: '-1' }, text); show([hint], hint); }
        ST.twoFactorStatus().then(function (status) {
          if (call !== latest) return;
          if (!status.available) return message(tr('Not available: the center needs an APP_KEY to protect the secret.'));
          var toggle = U.btn(status.enabled ? tr('Turn off…') : tr('Turn on…'), { id: 'two-factor-toggle', size: 'sm', onClick: status.enabled ? turnOffDialog : turnOnDialog });
          show([h('div', { class: 'hint', style: 'margin-bottom:6px' }, status.enabled ? tr('On. Recovery codes left: {count}.', { count: status.recoveryRemaining }) : tr('Off.')), toggle], toggle);
        }, function (error) { if (call === latest) message(tr('Could not read the status: {message}', { message: error.message })); });
      }
      // The code was definitively refused and nothing was committed: only these statuses let the user try again.
      var REFUSED = [400, 401, 403, 422, 429];
      function explainTwoFactor(error, subject) {
        if (error.status === 429) return tr('Too many attempts. Wait a minute and try again.');
        if (error.status === 401 || error.status === 403) return subject === 'code' ? tr('That code is not right, or it was already used.') : tr('The current password is not right.');
        if (error.status === 409) return tr('Two-factor sign-in is already in that state. Close this window and look again.');
        return error.message;
      }
      function turnOnDialog() {
        var pw = '', code = '', note = h('div'), layer;
        function problem(msg) { U.clear(note); if (msg) note.appendChild(U.callout(msg, 'crit', 'alert')); }
        function step(content, buttons) { U.clear(layer.body); layer.body.appendChild(content); layer.setFoot(buttons); }
        function recovery(codes) {
          var text = codes.join('\n');
          step(h('div', { class: 'stack' },
            U.callout(tr('Two-factor sign-in is on. Save these recovery codes now: each works once if you lose your phone, and they are not shown again.'), 'warn'),
            h('pre', { id: 'two-factor-recovery-codes', class: 'recovery-codes', tabindex: '-1', role: 'group', 'aria-label': tr('Recovery codes'), style: 'font-family:var(--mono,monospace);user-select:all;margin:0' }, text)),
          [U.btn(tr('Copy codes'), { icon: 'copy', onClick: function () { if (navigator.clipboard) navigator.clipboard.writeText(text).then(function () { U.toast(tr('Codes copied')); }); } }),
            U.btn(tr('I saved them'), { variant: 'primary', onClick: function () { layer.close(); } })]);
          // Turn on was just removed: focus the static code block now, so focus never lands on the acknowledgment by itself.
          var codesBlock = document.getElementById('two-factor-recovery-codes');
          if (codesBlock) codesBlock.focus();
        }
        // Until the server answers, no ordinary dismissal can discard the one-time recovery codes, and a late reply is never
        // dropped. After 30 s the user may deliberately leave. Only a definite refusal re-enables Turn on; any other outcome
        // (5xx including gateways, 409, network, invalid reply) may have committed, so it is never retried and the status is reloaded.
        function enable(button) {
          layer.busy = true;
          var slow = setTimeout(function () {
            problem(tr('Still waiting for the command center. If you leave now and two-factor sign-in turns on, its recovery codes cannot be shown again.'));
            note.appendChild(U.btn(tr('Leave without the codes'), { variant: 'danger', onClick: function () { layer.busy = false; layer.close(); } }));
          }, 30000);
          function settle() { clearTimeout(slow); layer.busy = false; return layer.el.isConnected; }
          function uncertain(status) {
            if (settle()) problem(status === 409 ? tr('Two-factor sign-in is already in that state. Close this window and look again.') : tr('No answer from the command center in time. Two-factor sign-in may already be on: close this window and check its status before trying again.'));
            reload(true);
          }
          ST.twoFactorEnable(code.trim()).then(function (codes) {
            var valid = Array.isArray(codes) && codes.length > 0 && codes.every(function (c) { return typeof c === 'string' && c !== ''; });
            if (!valid) return uncertain(null);
            if (settle()) return recovery(codes);
            U.toast(tr('Two-factor sign-in is on, but its recovery codes were not shown. Turn it off and on again to get new codes.'), 'warn');
            reload(true);
          }, function (error) {
            var status = error && error.status;
            if (!REFUSED.includes(status)) return uncertain(status);
            if (settle()) { button.disabled = false; problem(explainTwoFactor(error, 'code')); }
          });
        }
        function confirmCode(setup) {
          step(h('div', { class: 'stack' },
            h('p', { class: 'muted', style: 'margin:0' }, tr('Scan this code with an authenticator app (Google Authenticator, Authy, 1Password…), or enter the key by hand.')),
            h('img', { src: setup.qr, alt: tr('QR code for the authenticator app'), width: 180, height: 180, style: 'background:#fff;padding:6px;border-radius:6px;align-self:flex-start' }),
            h('div', { class: 'hint' }, tr('Key: '), h('code', { 'data-testid': 'two-factor-key', style: 'user-select:all' }, setup.secret)),
            h('a', { href: setup.uri, class: 'hint' }, tr('Open in an authenticator app on this device')),
            U.field(tr('Code from the app'), U.input('', function (v) { code = v; }, { type: 'text', inputmode: 'numeric', autocomplete: 'one-time-code', maxlength: 8 }), tr('Six digits.')), note),
          [U.btn(tr('Cancel'), { onClick: layer.close }), U.btn(tr('Turn on'), { variant: 'primary', onClick: function (e) {
            if (!code.trim()) return problem(tr('Enter the 6-digit code from the app.'));
            var button = e.currentTarget; button.disabled = true; problem(null);
            enable(button);
          } })]);
        }
        layer = U.modal({ title: tr('Turn on two-factor sign-in'), body: h('div'), onClose: function () { reload(true); }, actions: function () { return []; } });
        step(h('div', { class: 'stack' },
          h('p', { class: 'muted', style: 'margin:0' }, tr('Confirm it is you first.')),
          U.field(tr('Current password'), U.input('', function (v) { pw = v; }, { type: 'password', autocomplete: 'current-password' })), note),
        [U.btn(tr('Cancel'), { onClick: layer.close }), U.btn(tr('Continue'), { variant: 'primary', onClick: function (e) {
          if (!pw) return problem(tr('Enter your current password.'));
          var button = e.currentTarget; button.disabled = true; problem(null);
          ST.twoFactorSetup(pw).then(confirmCode, function (error) { button.disabled = false; problem(explainTwoFactor(error, 'password')); });
        } })]);
      }
      function turnOffDialog() {
        var pw = '', code = '', note = h('div'), layer;
        function problem(msg) { U.clear(note); if (msg) note.appendChild(U.callout(msg, 'crit', 'alert')); }
        layer = U.modal({ title: tr('Turn off two-factor sign-in'),
          body: h('div', { class: 'stack' },
            U.field(tr('Current password'), U.input('', function (v) { pw = v; }, { type: 'password', autocomplete: 'current-password' })),
            U.field(tr('Code from the app, or a recovery code'), U.input('', function (v) { code = v; }, { type: 'text', autocomplete: 'one-time-code', maxlength: 32 })), note),
          actions: function (l) {
            return [U.btn(tr('Cancel'), { onClick: l.close }), U.btn(tr('Turn off'), { variant: 'danger solid', onClick: function (e) {
              if (!pw || !code.trim()) return problem(tr('Enter your password and a code.'));
              var button = e.currentTarget; button.disabled = true; problem(null);
              ST.twoFactorDisable(pw, code.trim()).then(function () { l.close(); U.toast(tr('Two-factor sign-in is off')); reload(true); }, function (error) {
                button.disabled = false; problem(explainTwoFactor(error, error.status === 401 && /code/i.test(error.message) ? 'code' : 'password'));
              });
            } })];
          } });
      }
      reload();
      return box;
    }
    function realAccess() {
      var keyBox = h('div');
      body.appendChild(row(tr('Password'), tr('Change the password you sign in with. Other sessions are signed out.'), U.btn(tr('Change password…'), { size: 'sm', onClick: passwordDialog })));
      body.appendChild(row(tr('Two-factor sign-in'), tr('Ask for a code from an authenticator app after the password.'), twoFactorBox()));
      body.appendChild(row(tr('Dashboard address'), tr('Nodes report to this address.'), U.input(s.centerUrl, function (v) { set({ centerUrl: v }, true); }, { 'aria-label': tr('Dashboard address'), placeholder: location.origin })));
      body.appendChild(h('div', { class: 'setting', style: 'align-items:flex-start' }, h('div', null, h('div', { style: 'font-weight:600' }, tr('Enrolment key')),
        h('div', { class: 'hint' }, tr('A new key is shown once, here. Treat it like a password. Machines that already joined are not affected.'))),
        h('div', { class: 's-ctl' }, keyBox, h('div', { class: 'hint', style: 'margin-bottom:6px' }, s.enrollKeyConfigured ? tr('A key is set.') : tr('No key has been generated yet.')),
          h('div', { style: 'margin-top:8px' }, U.btn(tr('Generate a new key'), { size: 'sm', icon: 'refresh', onClick: function () {
            U.confirm({ title: tr('Generate a new enrolment key?'), text: tr('The old key stops working for new machines. Nodes that already joined are not affected.'), confirm: tr('Generate') }).then(function (ok) {
              if (!ok) return;
              ST.rotateEnrollmentKey().then(function (issued) {
                U.clear(keyBox); keyBox.appendChild(U.code(issued.enrollToken)); keyBox.appendChild(h('p', { class: 'hint' }, tr('Copy it now. It will not be shown again.')));
              }, fail);
            });
          } })))));
      accessTokens();
      viewersSection();
    }
    function viewersSection() {
      var emailInput = U.input('', null, { type: 'email', autocomplete: 'off', name: 'viewer-email' });
      var password = '';
      var passwordInput = U.input('', function (value) { password = value; }, { type: 'password', autocomplete: 'new-password', name: 'viewer-password' });
      var note = h('div');
      var list = h('div', { 'aria-live': 'polite' });
      var addButton, adding = false;
      function showError(message) {
        U.clear(note);
        if (message) note.appendChild(U.callout(message, 'crit', 'alert'));
      }
      function loadViewers() {
        U.clear(list);
        list.appendChild(h('p', { class: 'hint', role: 'status' }, tr('Loading viewers…')));
        ST.viewers.list().then(drawViewers, function (error) {
          U.clear(list);
          list.appendChild(U.callout(tr('Could not load viewers: {message}', { message: error.message }), 'crit', 'alert'));
          list.appendChild(U.btn(tr('Try again'), { size: 'sm', onClick: loadViewers }));
        });
      }
      function drawViewers(viewers) {
        U.clear(list);
        if (!viewers.length) {
          list.appendChild(U.empty(tr('No viewers yet'), tr('A viewer can sign in and read the dashboard, but cannot change it.')));
          return;
        }
        list.appendChild(U.table({ columns: [
          { key: 'email', label: tr('Email') },
          { key: 'createdAt', label: tr('Created'), render: function (viewer) { return F.date(Date.parse(viewer.createdAt), 'full'); } },
          { key: 'actions', label: '', render: function (viewer) { return U.btn(tr('Remove'), { size: 'sm', variant: 'danger', onClick: function () { removeViewer(viewer); } }); } }
        ], rows: viewers }));
      }
      function removeViewer(viewer) {
        U.confirm({ title: tr('Remove this viewer?'), text: tr('{email} will be signed out everywhere and can no longer open the dashboard.', { email: viewer.email }), confirm: tr('Remove'), danger: true }).then(function (ok) {
          if (!ok) return;
          ST.viewers.remove(viewer.id).then(function () { U.toast(tr('Viewer removed')); loadViewers(); }, function (error) { showError(error.message); });
        });
      }
      function addViewer() {
        if (adding) return;
        var email = emailInput.value.trim();
        if (!email) return showError(tr('Enter an e-mail address.'));
        if (password.length < 12) return showError(tr('The new password needs at least 12 characters.'));
        adding = true;
        addButton.disabled = true;
        showError(null);
        ST.viewers.create(email, password).then(function () {
          password = '';
          emailInput.value = '';
          passwordInput.value = '';
          U.toast(tr('Viewer added'));
          loadViewers();
        }, function (error) { showError(error.message); }).finally(function () { adding = false; addButton.disabled = false; });
      }
      body.appendChild(h('section', { class: 'setting', style: 'align-items:flex-start' },
        h('div', null, h('div', { style: 'font-weight:600' }, tr('Viewers')),
          h('div', { class: 'hint' }, tr('A viewer can sign in and read the dashboard, but cannot change it.'))),
        h('div', { class: 's-ctl', style: 'width:min(100%,680px)' },
          h('div', { class: 'stack', style: 'gap:8px' },
            U.field(tr('Email'), emailInput),
            U.field(tr('Initial password'), passwordInput, tr('Use a long, unique passphrase (at least 12 characters).')),
            note,
            (addButton = U.btn(tr('Add viewer'), { variant: 'primary', onClick: addViewer })),
            list))));
      loadViewers();
    }
    function accessTokens() {
      var name = U.input('', null, { maxlength: 80, autocomplete: 'off', 'aria-label': tr('Token name'), placeholder: tr('e.g. monitoring') });
      var scope = U.select([{ value: 'read', label: tr('Read only') }, { value: 'read-write', label: tr('Read and write') }, { value: 'full', label: tr('Full access') }], 'read', null, { 'aria-label': tr('Token scope') });
      var expiry = U.input('', null, { type: 'datetime-local', 'aria-label': tr('Optional expiry') });
      var list = h('div', { 'aria-live': 'polite' }), disclosures = h('div', { class: 'stack', 'aria-live': 'polite' });
      function displayToken(raw) {
	      var disclosure = h('section', { class: 'stack token-disclosure', 'aria-label': tr('New API token') });
	      disclosure.appendChild(U.callout(tr('Copy this token now. It will not be shown again after you leave this page.'), 'warn'));
	      disclosure.appendChild(h('pre', { class: 'recovery-codes', style: 'overflow-wrap:anywhere;white-space:pre-wrap;user-select:all' }, raw));
	      disclosure.appendChild(U.btn(tr('Copy token'), { size: 'sm', icon: 'copy', onClick: function () {
          if (!navigator.clipboard) return U.toast(tr('Clipboard access is unavailable. Select and copy the token.'), 'error');
          navigator.clipboard.writeText(raw).then(function () { U.toast(tr('Token copied')); }, function () { U.toast(tr('Could not copy the token. Select it and copy manually.'), 'error'); });
        } }));
	      disclosure.appendChild(U.btn(tr('I saved this token'), { size: 'sm', onClick: function () { disclosure.remove(); } }));
	      disclosures.appendChild(disclosure);
      }
      function loadTokens() {
        U.clear(list); list.appendChild(h('p', { class: 'hint' }, tr('Loading access tokens…')));
        ST.api.list('/api/access-tokens').then(drawTokens, function (error) {
          U.clear(list); list.appendChild(U.callout(tr('Could not load access tokens: {message}', { message: error.message }), 'crit', 'alert'));
          list.appendChild(U.btn(tr('Try again'), { size: 'sm', onClick: loadTokens }));
        });
      }
      function drawTokens(tokens) {
        U.clear(list);
        if (!tokens.length) { list.appendChild(U.empty(tr('No API tokens'), tr('Create a named token for a script or MCP client.'))); return; }
        list.appendChild(U.table({ columns: [
          { key: 'name', label: tr('Name'), render: function (token) { return h('div', null,
            h('div', null, token.name), h('span', { class: 'hint mono access-token-id', 'aria-label': tr('Token ID {id}', { id: token.id }) }, token.id.slice(0, 8))); } },
          { key: 'scope', label: tr('Access') },
          { key: 'createdAt', label: tr('Created'), render: function (token) { return F.date(Date.parse(token.createdAt), 'full'); } },
          { key: 'expiresAt', label: tr('Expires'), render: function (token) { return token.expiresAt ? F.date(Date.parse(token.expiresAt), 'full') : tr('Never'); } },
          { key: 'lastUsedAt', label: tr('Last used'), render: function (token) { return token.lastUsedAt ? F.date(Date.parse(token.lastUsedAt), 'full') : tr('Never'); } },
          { key: 'state', label: tr('State'), render: function (token) { return tokenState(token); } },
          { key: 'actions', label: '', render: function (token) { return token.revokedAt ? '—' : U.btn(tr('Revoke'), { size: 'sm', variant: 'danger', onClick: function () { revokeToken(token); } }); } }
        ], rows: tokens }));
      }
      function tokenState(token) {
        if (token.revokedAt) return tr('Revoked');
        if (token.expiresAt && Date.parse(token.expiresAt) <= Date.now()) return tr('Expired');
        return tr('Active');
      }
      var createButton, creating = false;
      function createToken() {
	      if (creating) return;
        var tokenName = name.value.trim(), scopeValue = scope.value, expiration = null;
        if (!tokenName) return U.toast(tr('Enter a name for this token.'), 'error');
        if (expiry.value) {
          var instant = Date.parse(expiry.value);
          if (!Number.isFinite(instant) || instant <= Date.now()) return U.toast(tr('Choose an expiry date and time in the future.'), 'error');
          expiration = new Date(instant).toISOString();
        }
        creating = true; createButton.disabled = true;
        ST.api.request('/api/access-tokens', { method: 'POST', body: { name: tokenName, scope: scopeValue, expiresAt: expiration } }).then(function (reply) {
          displayToken(reply.data.token); name.value = ''; expiry.value = ''; U.toast(tr('API token created')); loadTokens();
        }, fail).finally(function () { creating = false; createButton.disabled = false; });
      }
      function revokeToken(token) {
        U.confirm({ title: tr('Revoke “{name}”?', { name: token.name }), text: tr('Any request using this token will stop working immediately.'), confirm: tr('Revoke'), danger: true }).then(function (ok) {
          if (!ok) return;
          ST.api.request('/api/access-tokens/' + encodeURIComponent(token.id), { method: 'DELETE' }).then(function () { U.toast(tr('API token revoked')); loadTokens(); }, fail);
        });
      }
      body.appendChild(h('section', { class: 'setting', style: 'align-items:flex-start' },
        h('div', null, h('div', { style: 'font-weight:600' }, tr('API access tokens')),
          h('div', { class: 'hint' }, tr('Bearer tokens are shown once. Read only permits queries; read and write excludes destructive actions; full access includes all documented owner operations. Use HTTPS when connecting remotely.'))),
        h('div', { class: 's-ctl', style: 'width:min(100%,680px)' },
          h('div', { class: 'stack', style: 'gap:8px' }, U.field(tr('Name'), name), U.field(tr('Scope'), scope), U.field(tr('Expiry (optional)'), expiry),
            (createButton = U.btn(tr('Create API token'), { variant: 'primary', onClick: createToken })), disclosures, list))));
      loadTokens();
    }

    if (tab === 'general') {
      var tzs = [{ value: 'browser', label: tr('This device ({zone})', { zone: Intl.DateTimeFormat().resolvedOptions().timeZone }) }, { value: 'UTC', label: 'UTC' }, { value: 'Asia/Ho_Chi_Minh', label: tr('Ho Chi Minh City') }, { value: 'Asia/Singapore', label: tr('Singapore') }, { value: 'Europe/London', label: tr('London') }, { value: 'America/New_York', label: tr('New York') }];
      var languageSelect = U.select([{ value: 'en', label: tr('English') }, { value: 'vi', label: tr('Tiếng Việt') }], s.language || 'en', function (value) { saveLanguage(languageSelect, value); });
      body.appendChild(row(tr('Language'), tr('Choose the language for the whole interface, including dates and numbers.'), markFocusField(languageSelect, 'language')));
      var themes = [{ value: 'dark', label: tr('Dark') }, { value: 'light', label: tr('Light') }];
      var theme = U.seg(themes, s.theme === 'light' ? 'light' : 'dark', function (v, restore) { Promise.resolve(set({ theme: v })).then(function (saved) { if (saved === false) restore(ST.settings().theme === 'light' ? 'light' : 'dark'); }); });
      body.appendChild(row(tr('Theme'), tr('Dark is the default. You can also use the sun/moon button at the top.'), markFocusChoices(theme, 'theme', themes)));
      var speedUnits = U.select([{ value: 'auto', label: tr('Automatic (Mbps / Gbps)') }, { value: 'Mbps', label: tr('Always Mbps') }, { value: 'Gbps', label: tr('Always Gbps') }, { value: 'MBps', label: tr('Megabytes per second (MB/s)') }], s.units, function (v) { set({ units: v }); saved(); });
      body.appendChild(row(tr('Speed units'), tr('How speeds are shown everywhere.'), markFocusField(speedUnits, 'units')));
      body.appendChild(row(tr('Decimal places'), null, markFocusField(U.select([0, 1, 2].map(function (x) { return { value: x, label: String(x) }; }), s.decimals, function (v) { set({ decimals: +v }); saved(); }), 'decimals')));
      body.appendChild(row(tr('Time zone'), tr('Used for charts, tables and the week heatmap.'), markFocusField(U.select(tzs, s.timezone, function (v) { set({ timezone: v }); saved(); }), 'timezone')));
      body.appendChild(row(tr('12-hour clock'), null, U.toggle(s.hour12, function (v) { set({ hour12: v }); saved(); }, tr('12-hour clock'))));
      body.appendChild(row(tr('Default time range'), tr('What the dashboard shows when you open it.'), U.rangeSelect(s.range, function (v) { set({ range: v }); saved(); })));
    }

    if (tab === 'engine') {
      body.appendChild(row(tr('Speed test program'), tr('The tool each node runs to measure speed.'), U.select([{ value: 'ookla', label: tr('Ookla Speedtest') }, { value: 'librespeed', label: tr('LibreSpeed (self-hosted servers)') }, { value: 'cloudflare', label: tr('Cloudflare speed test') }], s.engine, function (v) { set({ engine: v }, true); saved(); })));
      body.appendChild(row(tr('Server choice'), tr('Automatic picks the closest server for each test.'), U.select([{ value: 'auto', label: tr('Closest automatically') }, { value: 'pinned', label: tr('Use the server set on each node') }], s.serverMode, function (v) { set({ serverMode: v }, true); saved(); })));
      body.appendChild(row(tr('Parallel connections'), tr('More connections fill very fast links. Applies to new nodes.'), U.select([1, 2, 4, 6, 8, 16].map(function (x) { return { value: x, label: String(x) }; }), s.defaultThreads, function (v) { set({ defaultThreads: +v }, true); saved(); })));
      body.appendChild(U.callout(tr('Tests use real bandwidth. On a connection with a data cap, lengthen the interval on the Schedules page.'), null, 'info'));
    }

    if (tab === 'geo') {
      body.appendChild(row(tr('Location database'), tr('Looks up addresses on the server itself — free, private and fast.'), U.select([{ value: 'geolite2', label: tr('MaxMind GeoLite2 (recommended)') }, { value: 'ipinfo', label: tr('IPinfo Lite') }, { value: 'ip-api', label: tr('ip-api.com') }], s.geoProvider, function (v) { set({ geoProvider: v }, true); saved(); })));
      body.appendChild(row(tr('Backup service'), tr('Used when the database has no answer.'), U.select([{ value: 'none', label: tr('None') }, { value: 'ip-api', label: tr('ip-api.com (free)') }, { value: 'ipinfo', label: tr('IPinfo (free tier)') }], s.geoFallback, function (v) { set({ geoFallback: v }, true); saved(); })));
      body.appendChild(row(tr('MaxMind license key'), tr('Free to get from maxmind.com. Needed to download database updates.'), U.input(s.geoKey, function (v) { set({ geoKey: v }, true); }, { type: 'password', placeholder: tr('Paste key'), autocomplete: 'off', 'aria-label': tr('MaxMind license key') })));
      body.appendChild(row(tr('Update the database weekly'), null, U.toggle(s.geoAutoUpdate, function (v) { set({ geoAutoUpdate: v }, true); saved(); }, tr('Weekly update'))));
      body.appendChild(row(tr('Provider budgets'), tr('Shows which online sources are enabled and their persisted UTC-day usage. Keys are never returned.'), geoProvidersView()));
    }

    if (tab === 'notify' && real) realNotify();
    else if (tab === 'notify') {
      var ch = [['email', 'Email', 'Address', 'ops@example.com'], ['telegram', 'Telegram', 'Chat ID', '-1001234567890'], ['slack', 'Slack', 'Webhook URL', 'https://hooks.slack.com/…'], ['webhook', 'Webhook', 'URL', 'https://example.com/hook']];
      ch.forEach(function (c) {
        var cfg = s.notify[c[0]];
        body.appendChild(row(tr(c[1]), null, h('div', { class: 'stack', style: 'gap:8px' }, h('div', { style: 'text-align:right' }, U.toggle(cfg.on, function (v) { cfg.on = v; set({ notify: s.notify }, true); saved(); }, tr('Enable {name}', { name: tr(c[1]) }))),
          U.input(cfg.to, function (v) { cfg.to = v; set({ notify: s.notify }, true); }, { placeholder: c[3], 'aria-label': tr('{field} for {name}', { field: tr(c[2]), name: tr(c[1]) }) }),
          U.btn(tr('Send a test'), { size: 'sm', onClick: function () { if (!cfg.to.trim()) { U.toast(c[2] === 'Address' ? tr('Enter the address first') : c[2] === 'Chat ID' ? tr('Enter the chat id first') : c[2] === 'Webhook URL' ? tr('Enter the webhook url first') : tr('Enter the url first'), 'error'); return; } U.toast(tr('Test message sent to {name}', { name: tr(c[1]) })); } }))));
      });
    }

    if (tab === 'data' && real) realData();
    else if (tab === 'data') {
      body.appendChild(row(tr('Keep results for'), tr('Older results are removed automatically.'), U.select([{ value: 30, label: tr('30 days') }, { value: 90, label: tr('90 days') }, { value: 365, label: tr('1 year') }, { value: 1095, label: tr('3 years') }, { value: 0, label: tr('Forever') }], s.retentionDays, function (v) { set({ retentionDays: +v }, true); saved(); })));
      body.appendChild(row(tr('Export all results'), tr('Everything in one file, for spreadsheets or backups.'), h('div', { class: 'row', style: 'justify-content:flex-end' },
        U.btn(tr('CSV'), { icon: 'download', onClick: function () { U.download('speedtest-all.csv', ST.csv(ST.results({})), 'text/csv'); U.toast(tr('Exported')); } }),
        U.btn(tr('JSON'), { icon: 'download', onClick: function () { U.download('speedtest-all.json', JSON.stringify(ST.results({}), null, 1), 'application/json'); U.toast(tr('Exported')); } }))));
      body.appendChild(row(tr('Reset the demo'), tr('Clears everything you changed in this preview.'), U.btn(tr('Reset demo data'), { variant: 'danger', icon: 'refresh', onClick: function () {
        U.confirm({ title: tr('Reset demo data?'), text: tr('Nodes, rules, budgets, settings and manual tests you created here are cleared and the sample data returns.'), confirm: tr('Reset'), danger: true }).then(function (ok) { if (ok) ST.resetDemo(); });
      } })));
    }

    // The log of owner changes: who changed what and when, newest first, with a filter and "Show more".
    function realActivity() {
      var kinds = [{ value: '', label: tr('Everything') }, { value: 'node.', label: tr('Nodes') }, { value: 'schedule.', label: tr('Schedules') }, { value: 'alert.', label: tr('Alerts') },
        { value: 'settings.', label: tr('Settings') }, { value: 'notification.', label: tr('Notifications') }, { value: 'auth.', label: tr('Password') }];
      var host = h('div'), more = h('div', { class: 'mt' }), rows = [], page = 0, total = 0, loading = false;
      function draw() {
        U.clear(host); U.clear(more);
        host.appendChild(U.table({ columns: [
          { key: 'ts', label: tr('When'), render: function (r) { return F.date(Date.parse(r.ts), 'full'); } },
          { key: 'actor', label: tr('Who'), render: function (r) {
            var identity = h('div', null, h('div', null, r.actor));
            var methodLabel = r.authMethod === 'bearer' ? tr('Bearer token') : tr('Session');
            var source = h('span', { class: 'hint audit-auth', 'aria-label': r.credentialId ? tr('{method} {id}', { method: methodLabel, id: r.credentialId }) : methodLabel }, methodLabel);
            if (r.credentialId) source.appendChild(h('span', { class: 'mono', 'aria-hidden': 'true' }, ' · ' + r.credentialId.slice(0, 8)));
            identity.appendChild(source); return identity;
          } },
          { key: 'summary', label: tr('What'), render: function (r) { return r.summary; } },
          { key: 'target', label: tr('Item'), render: function (r) { return h('span', { class: 'mono', title: r.targetId || '' }, r.targetId ? r.targetId.slice(0, 8) : '—'); } },
          { key: 'remote', label: tr('From'), render: function (r) { return h('span', { class: 'mono' }, r.remote || '—'); } }],
          rows: rows, empty: U.empty(tr('No changes recorded yet'), tr('Changes you make from now on appear here.')) }));
        if (rows.length < total) more.appendChild(U.btn(tr('Show more'), { size: 'sm', onClick: function () { load(); } }));
        else if (rows.length) more.appendChild(h('p', { class: 'hint' }, tr('{count} changes shown.', { count: F.count(rows.length) })));
      }
      function load() {
        if (loading) return; loading = true; page++;
        ST.api.request('/api/audit?page=' + page + '&size=50' + (activityFilter ? '&action=' + encodeURIComponent(activityFilter) : '')).then(function (res) {
          rows = rows.concat(res.data); total = res.meta.pagination.total; loading = false; draw();
        }, function (error) { loading = false; page--; U.toast(error.message, 'error'); });
      }
      body.appendChild(row(tr('Show'), tr('Every change made from this dashboard, newest first. Passwords, keys and message contents are never recorded.'),
        U.select(kinds, activityFilter, function (v) { activityFilter = v; ST.refresh(); })));
      body.appendChild(host); body.appendChild(more);
      draw(); load();
    }
    if (tab === 'bandwidth') ST.bandwidth.budgets(body);
    if (tab === 'activity' && real) realActivity();
    if (tab === 'delivery-history' && real) ST.deliveryHistory.mount(body);
    if (tab === 'access' && real) realAccess();
    else if (tab === 'access') {
      var tokenBox = h('div');
      function drawToken() { U.clear(tokenBox); tokenBox.appendChild(U.code(ST.settings().enrollToken)); }
      body.appendChild(row(tr('Dashboard address'), tr('Nodes report to this address.'), U.input(s.centerUrl, function (v) { set({ centerUrl: v }, true); }, { 'aria-label': tr('Dashboard address') })));
      body.appendChild(h('div', { class: 'setting', style: 'align-items:flex-start' }, h('div', null, h('div', { style: 'font-weight:600' }, tr('Enrolment key')), h('div', { class: 'hint' }, tr('Lets a new machine join. Treat it like a password. Changing it does not disconnect existing nodes.'))),
        h('div', { class: 's-ctl' }, tokenBox, h('div', { style: 'margin-top:8px' }, U.btn(tr('Generate a new key'), { size: 'sm', icon: 'refresh', onClick: function () {
          U.confirm({ title: tr('Generate a new enrolment key?'), text: tr('The old key stops working for new machines. Nodes that already joined are not affected.'), confirm: tr('Generate') }).then(function (ok) { if (!ok) return; set({ enrollToken: 'st_enroll_' + Math.random().toString(36).slice(2, 10) + Math.random().toString(36).slice(2, 10) }, true); drawToken(); U.toast(tr('New key created')); });
        } })))));
      drawToken();
      body.appendChild(U.callout(tr('Sign-in and user accounts arrive with the real application. This preview has no login.'), null, 'info'));
    }
    return watchTabsOverflow(tabsFrame, settingsTabs);
  };
})();
