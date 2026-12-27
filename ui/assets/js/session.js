/* Signed-in role. Only this file compares role strings. A missing or unknown role is a viewer. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST = (/** @type {any} */ (window)).ST || {};
  var tr = function (key, values) { return ST.i18n.t(key, values); };
  var account = null;

  // Demo is an owner even before a session exists. Anything else that is not exactly "owner" is a viewer.
  function roleOf(user) {
    if (ST.demo) return 'owner';
    if (user && user.role === 'owner') return 'owner';
    return 'viewer';
  }

  var SETUP_UUID = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;
  var SETUP_CHANNELS = ['email', 'telegram', 'slack', 'webhook'];
  function setupKey() { return account ? 'speedtest.node-setup.' + account.id : ''; }
  function pendingSetupKey() { return account ? 'speedtest.node-create.' + account.id : ''; }
  function readSetup(key) {
    if (!key) return null;
    try {
      var value = JSON.parse(sessionStorage.getItem(key));
      return value && Number.isFinite(value.startedAt) && Date.now() - value.startedAt <= 24 * 60 * 60 * 1000 ? value : null;
    } catch (_) { return null; }
  }
  function writeSetup(key, value) {
    if (!key) return;
    try {
      if (value) sessionStorage.setItem(key, JSON.stringify(value));
      else sessionStorage.removeItem(key);
    } catch (_) {}
  }
  function setupNotification(n) {
    return n && typeof n === 'object' && typeof n.channel === 'string' &&
      SETUP_CHANNELS.indexOf(n.channel) !== -1 && typeof n.id === 'string' && SETUP_UUID.test(n.id)
      ? { channel: n.channel, id: n.id } : null;
  }
  function setupRecord(value) {
    var record = { nodeId: value.nodeId, commandId: value.commandId || '', startedAt: value.startedAt };
    var notification = setupNotification(value.notification);
    if (notification) record.notification = notification;
    if (value.activating === true && record.commandId) record.activating = true; // enablement was requested; the first run is not queued yet
    return record;
  }
  function getSetup() {
    var value = readSetup(setupKey());
    if (!value || typeof value.nodeId !== 'string' || !value.nodeId ||
        value.commandId && !SETUP_UUID.test(value.commandId)) return null;
    return setupRecord(value);
  }
  function saveSetup(value) { writeSetup(setupKey(), value ? setupRecord(value) : null); }

  var CREATION_FINGERPRINT = /^[0-9a-f]{64}$/;
  function pendingSetup() {
    var value = readSetup(pendingSetupKey());
    if (!value || typeof value.fingerprint !== 'string' || !CREATION_FINGERPRINT.test(value.fingerprint)) return null;
    return { fingerprint: value.fingerprint, startedAt: value.startedAt };
  }
  function savePendingSetup(value) {
    writeSetup(pendingSetupKey(), value ? { fingerprint: value.fingerprint, startedAt: value.startedAt } : null);
  }
  function clearPendingSetup(attempt) {
    var pending = pendingSetup();
    if (!pending || pending.fingerprint !== attempt.fingerprint || pending.startedAt !== attempt.startedAt) return false;
    savePendingSetup(null);
    return true;
  }

  ST.session = {
    nodeSetup: getSetup,
    saveNodeSetup: saveSetup,
    pendingNodeSetup: pendingSetup,
    savePendingNodeSetup: savePendingSetup,
    clearPendingNodeSetup: clearPendingSetup,
    apply: function (user) { account = { id: user.id, email: user.email, role: roleOf(user) }; },
    clear: function () { saveSetup(null); savePendingSetup(null); account = null; },
    user: function () { return account; },
    label: function () { return roleOf(account) === 'owner' ? tr('Role: Owner') : tr('Role: Viewer'); }
  };
  ST.can = {
    write: function () { return roleOf(account) === 'owner'; }
  };
})();
