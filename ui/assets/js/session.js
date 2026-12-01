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

  ST.session = {
    apply: function (user) { account = { id: user.id, email: user.email, role: roleOf(user) }; },
    clear: function () { account = null; },
    user: function () { return account; },
    label: function () { return roleOf(account) === 'owner' ? tr('Role: Owner') : tr('Role: Viewer'); }
  };
  ST.can = {
    write: function () { return roleOf(account) === 'owner'; }
  };
})();
