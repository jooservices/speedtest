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

  function setupKey() { return account ? 'speedtest.node-setup.' + account.id : ''; }
  function getSetup() {
    var key = setupKey();
    if (!key) return null;
    try {
      var value = JSON.parse(sessionStorage.getItem(key));
      if (!value || typeof value.nodeId !== 'string' || !value.nodeId || !Number.isFinite(value.startedAt) ||
          Date.now() - value.startedAt > 24 * 60 * 60 * 1000) return null;
      if (value.commandId && !/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(value.commandId)) return null;
      return value;
    } catch (_) { return null; }
  }
  function saveSetup(value) {
    var key = setupKey();
    if (!key) return;
    try {
      if (value) sessionStorage.setItem(key, JSON.stringify({
        nodeId: value.nodeId, commandId: value.commandId || '', startedAt: value.startedAt
      }));
      else sessionStorage.removeItem(key);
    } catch (_) {}
  }

  ST.session = {
    nodeSetup: getSetup,
    saveNodeSetup: saveSetup,
    apply: function (user) { account = { id: user.id, email: user.email, role: roleOf(user) }; },
    clear: function () { saveSetup(null); account = null; },
    user: function () { return account; },
    label: function () { return roleOf(account) === 'owner' ? tr('Role: Owner') : tr('Role: Viewer'); }
  };
  ST.can = {
    write: function () { return roleOf(account) === 'owner'; }
  };
})();
