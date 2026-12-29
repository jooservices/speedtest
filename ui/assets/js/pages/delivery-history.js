/* Owner-facing, secret-free notification delivery history. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, F = ST.fmt;
  var tr = ST.i18n.t;
  var PAGE_SIZE = 10;
  var CHANNELS = { email: 'Email', telegram: 'Telegram', slack: 'Slack', webhook: 'Webhook' };
  var STATUSES = {
    pending: { label: 'Pending', kind: 'warn' },
    submitted: { label: 'Submitted to service', kind: 'warn' },
    sent: { label: 'Sent', kind: 'good' },
    failed: { label: 'Failed', kind: 'crit' },
    uncertain: { label: 'Delivery not confirmed', kind: 'warn' }
  };

  // The selection lives outside mount(): the settings page is redrawn on every data refresh, and the owner's filters and page must survive that.
  // Every load takes a new request number, so a response that is not the newest request is ignored.
  var state = { page: 1, status: '', channel: '', rows: [], pagination: { current_page: 1, per_page: PAGE_SIZE, total: 0, last_page: 1 }, loading: false, error: false };
  var requestNumber = 0;
  var activeView = null;

  function deliveryTime(value) {
    var timestamp = typeof value === 'string' ? Date.parse(value) : NaN;
    return Number.isFinite(timestamp) ? F.date(timestamp, 'full') : '—';
  }
  function channelName(value) { return Object.prototype.hasOwnProperty.call(CHANNELS, value) ? tr(CHANNELS[value]) : tr('Other'); }
  function attemptCount(value) { return Number.isInteger(value) && value >= 0 ? F.num(value) : '—'; }
  function failureDetail(delivery) {
    if (!delivery || (delivery.status !== 'failed' && delivery.status !== 'uncertain')) return '—';
    return typeof delivery.error === 'string' && delivery.error.trim() ? delivery.error.trim().slice(0, 240) : tr('No safe failure detail available.');
  }
  // The worker's operational threshold: a next check more than 600 seconds in the past is overdue.
  // This is measured from nextAttemptAt, never from the row's age.
  var OVERDUE_MS = 600 * 1000;

  // A hold stores one of these exact fixed texts with holdReason null. It is a hold, not a failed transport
  // attempt, even when earlier attempts exist. Configuration and preparation holds apply to pending rows only.
  // Shared-service holds (service_unconfigured, identity_changed) keep the row pending or submitted, so a receipt
  // may still be outstanding. Only exact known texts match, and the text itself is never shown.
  var HOLD_TEXTS = {
    'Telegram channel is disabled': 'channel_disabled',
    'notification preparation unavailable': 'preparation_unavailable',
    'shared notification service configuration unavailable': 'service_unconfigured',
    'shared notification service identity changed; restore original configuration': 'identity_changed'
  };
  var SERVICE_HOLDS = { service_unconfigured: true, identity_changed: true };
  function configurationHold(delivery) {
    if ((delivery.status !== 'pending' && delivery.status !== 'submitted') || typeof delivery.error !== 'string') return '';
    var text = delivery.error.trim();
    var hold = Object.prototype.hasOwnProperty.call(HOLD_TEXTS, text) ? HOLD_TEXTS[text] : '';
    if (delivery.status === 'submitted' && !Object.prototype.hasOwnProperty.call(SERVICE_HOLDS, hold)) return '';
    return hold;
  }
  // A shared-service hold never claims sent or failed; it only names what the owner must restore.
  function serviceHoldState(hold) {
    if (hold === 'service_unconfigured') return tr('Held until the notification service is configured');
    if (hold === 'identity_changed') return tr('Held until the original notification service configuration is restored');
    return '';
  }
  // Only an explicit holdReason marks a quiet hold; it is never inferred from time or error text.
  // Only a non-blank error that is not a known configuration hold counts as a previous failure.
  // The error text itself is never shown for pending rows.
  function hadFailure(delivery) { return typeof delivery.error === 'string' && delivery.error.trim() !== '' && !configurationHold(delivery); }
  // Only the exact transient receipt-check text marks a submitted row; the text itself is never shown.
  var RECEIPT_RETRY_TEXT = 'shared notification service unavailable';
  function receiptCheckFailed(delivery) { return delivery.status === 'submitted' && hadFailure(delivery) && delivery.error.trim() === RECEIPT_RETRY_TEXT; }
  function pendingState(delivery) {
    var hold = configurationHold(delivery);
    var serviceHold = serviceHoldState(hold);
    if (delivery.status === 'submitted') {
      if (serviceHold) return serviceHold + ' · ' + tr('A delivery receipt may still be outstanding');
      return receiptCheckFailed(delivery) ? tr('Awaiting delivery receipt after a failed receipt check') : tr('Awaiting delivery receipt');
    }
    if (delivery.holdReason === 'quiet_hours') return hadFailure(delivery) ? tr('Held for quiet hours after a failed attempt') : tr('Held for quiet hours');
    if (hold === 'channel_disabled') return tr('Held until the channel is enabled');
    if (hold === 'preparation_unavailable') return tr('Held until notification preparation is available');
    if (serviceHold) return serviceHold;
    if (hadFailure(delivery)) return tr('Retrying after a failed attempt');
    return tr('Waiting to send');
  }
  function nextCheck(value) {
    var time = deliveryTime(value);
    return time === '—' ? '' : ' · ' + tr('Next check') + ' ' + time;
  }
  // Supplementary hint only. The comparison time comes from the caller (this device's clock by default),
  // and the label says so. Exactly 600 s, a future time, an invalid timestamp or an unknown now show nothing.
  function overdueHint(value, now) {
    var due = typeof value === 'string' ? Date.parse(value) : Number.NaN;
    if (!Number.isFinite(due) || typeof now !== 'number' || !Number.isFinite(now)) return '';
    return now - due > OVERDUE_MS ? ' · ' + tr('Overdue: next check passed over 10 minutes ago (device clock)') : '';
  }
  function deliveryDetail(delivery, now) {
    if (delivery.status === 'pending' || delivery.status === 'submitted') return pendingState(delivery) + nextCheck(delivery.nextAttemptAt) + overdueHint(delivery.nextAttemptAt, now);
    return failureDetail(delivery);
  }
  // options.now (epoch milliseconds) injects the comparison time for deterministic rendering and tests.
  // A non-object second argument, such as an array index from map(), is ignored.
  function rowView(delivery, options) {
    var injected = options !== null && typeof options === 'object' && Object.prototype.hasOwnProperty.call(options, 'now');
    var now = injected ? options.now : Date.now();
    delivery = delivery || {};
    var known = Object.prototype.hasOwnProperty.call(STATUSES, delivery.status);
    var status = known ? STATUSES[delivery.status] : { kind: 'warn' };
    return {
      when: deliveryTime(delivery.createdAt),
      channel: channelName(delivery.channel),
      statusLabel: known ? tr(status.label) : tr('Unknown'),
      statusKind: status.kind,
      attempts: attemptCount(delivery.attempts),
      detail: deliveryDetail(delivery, now)
    };
  }

  function mount(root) {
    var U = ST.ui, h = U.h;
    var results = h('div', { id: 'delivery-history-results', 'aria-busy': 'true', 'data-testid': 'delivery-history-results' });
    var pageStatus = h('span', { class: 'hint', role: 'status', 'aria-live': 'polite', 'aria-atomic': 'true' });
    var previous = U.btn(tr('Previous'), { size: 'sm', aria: tr('Previous delivery history page'), onClick: function () { changePage(state.page - 1, previous); } });
    var next = U.btn(tr('Next'), { size: 'sm', aria: tr('Next delivery history page'), onClick: function () { changePage(state.page + 1, next); } });
    var pagination = h('nav', { class: 'row between wrap', 'aria-label': tr('Delivery history pagination') }, previous, pageStatus, next);
    var statusSelect = U.select([
      { value: '', label: tr('All statuses') }, { value: 'pending', label: tr('Pending') },
      { value: 'submitted', label: tr('Submitted to service') },
      { value: 'sent', label: tr('Sent') }, { value: 'failed', label: tr('Failed') },
      { value: 'uncertain', label: tr('Delivery not confirmed') }
    ], state.status, changeStatus);
    var channelSelect = U.select([
      { value: '', label: tr('All channels') }, { value: 'email', label: tr('Email') },
      { value: 'telegram', label: tr('Telegram') }, { value: 'slack', label: tr('Slack') },
      { value: 'webhook', label: tr('Webhook') }
    ], state.channel, changeChannel);
    statusSelect.setAttribute('aria-controls', results.id);
    channelSelect.setAttribute('aria-controls', results.id);

    root.appendChild(h('div', { class: 'stack', 'data-testid': 'delivery-history' },
      h('div', null, h('h3', { style: 'margin:0 0 4px;font-size:1rem' }, tr('Delivery history')),
        h('p', { class: 'hint', style: 'margin:0' }, tr('Newest deliveries first. Messages, provider responses and destination credentials are never shown.'))),
      h('div', { class: 'row wrap', style: 'gap:12px' },
        U.field(tr('Status'), statusSelect), U.field(tr('Channel'), channelSelect)),
      h('div', { class: 'stack', style: 'gap:8px' }, results),
      pagination));

    function render() {
      U.clear(results);
      results.setAttribute('aria-busy', state.loading ? 'true' : 'false');
      previous.disabled = state.page <= 1;
      next.disabled = state.page >= state.pagination.last_page;
      pagination.hidden = state.error;
      pagination.style.display = pagination.hidden ? 'none' : '';
      pageStatus.textContent = state.error ? '' : state.loading
        ? tr('Loading page {page}…', { page: F.count(state.page) })
        : tr('Page {page} of {pages} · {count} deliveries', { page: F.count(state.page), pages: F.count(state.pagination.last_page), count: F.count(state.pagination.total) });
      if (state.loading) {
        results.appendChild(h('p', { class: 'hint', role: 'status', 'aria-live': 'polite' }, tr('Loading delivery history…')));
        return;
      }
      if (state.error) {
        var retryButton = U.btn(tr('Retry'), { size: 'sm', icon: 'refresh', onClick: function () {
          var restoreFocus = document.activeElement === retryButton;
          return load().then(function () {
            if (!restoreFocus || !root.isConnected || document.activeElement !== document.body) return;
            var target = state.error ? results.querySelector('button')
              : !next.disabled ? next : !previous.disabled ? previous : statusSelect;
            if (target) target.focus();
          });
        } });
        results.appendChild(h('div', { class: 'stack', role: 'alert' },
          U.callout(tr('Could not load delivery history. Check your connection and try again.'), 'warn', 'info'),
          retryButton));
        return;
      }
      if (!state.rows.length) {
        if (state.page > 1) {
          results.appendChild(U.empty(tr('No deliveries on this page'), tr('Choose Previous to see the remaining deliveries.')));
          return;
        }
        var filtered = Boolean(state.status || state.channel);
        results.appendChild(U.empty(
          filtered ? tr('No deliveries match these filters') : tr('No deliveries recorded yet'),
          filtered ? tr('Change or clear the filters to see other deliveries.') : tr('Notification deliveries will appear here after the next attempt.'),
          filtered ? U.btn(tr('Clear filters'), { size: 'sm', onClick: clearFilters }) : null));
        return;
      }
      var table = U.table({
        cards: true,
        columns: [
          { key: 'when', label: tr('When') }, { key: 'channel', label: tr('Channel') },
          { key: 'statusLabel', label: tr('Status'), render: function (delivery) { return U.chip(delivery.statusLabel, delivery.statusKind); } },
          { key: 'attempts', label: tr('Attempts'), num: true }, { key: 'detail', label: tr('Failure detail') }
        ],
        rows: state.rows.map(rowView),
        empty: U.empty(tr('No deliveries on this page'), tr('Choose another page to see more deliveries.'))
      });
      table.setAttribute('role', 'region');
      table.setAttribute('aria-label', tr('Delivery history table'));
      table.setAttribute('tabindex', '0');
      results.appendChild(table);
    }
    // Resolves true when this request was the newest one and drew its result, false when a newer request replaced it.
    function load() {
      var number = ++requestNumber;
      var query = { page: state.page, size: PAGE_SIZE, status: state.status, channel: state.channel };
      state.loading = true;
      state.error = false;
      render();
      return ST.api.deliveries.list(query).then(function (response) {
        if (number !== requestNumber) return false;
        if (query.page > response.meta.pagination.last_page) {
          state.page = response.meta.pagination.last_page;
          return load();
        }
        state.rows = response.data;
        state.pagination = response.meta.pagination;
        state.loading = false;
        render();
        return true;
      }, function () {
        if (number !== requestNumber) return false;
        state.error = true;
        state.loading = false;
        render();
        return true;
      });
    }
    function changePage(page, activatedButton) {
      if (page < 1 || page > state.pagination.last_page) return;
      var restoreFocus = document.activeElement === activatedButton;
      state.page = page;
      return load().then(function (isCurrent) {
        if (!isCurrent || !restoreFocus || !root.isConnected ||
            (document.activeElement !== document.body && document.activeElement !== activatedButton)) return;
        if (state.error) {
          results.querySelector('button').focus();
          return;
        }
        var focusTarget = activatedButton.disabled
          ? (activatedButton === previous ? next : previous)
          : activatedButton;
        if (focusTarget.disabled) focusTarget = statusSelect;
        focusTarget.focus();
      });
    }
    function changeStatus(value) {
      state.status = value;
      state.page = 1;
      load();
    }
    function changeChannel(value) {
      state.channel = value;
      state.page = 1;
      load();
    }
    function clearFilters() {
      state.status = '';
      state.channel = '';
      state.page = 1;
      statusSelect.value = '';
      channelSelect.value = '';
      statusSelect.focus();
      load();
    }

    activeView = { root: root, load: load };
    load();
    return { refresh: load };
  }

  // Reloads the view that is on screen with its current filters and page; nothing happens while the history is not open.
  function refresh() {
    if (!activeView || !activeView.root.isConnected) return Promise.resolve(false);
    return activeView.load();
  }

  ST.deliveryHistory = { mount: mount, rowView: rowView, refresh: refresh };
})();
