/* App shell: sidebar, top bar, hash router, theme. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt;
  var tr = ST.i18n.t;
  ST.pages = ST.pages || {};

  var NAV = [
    { path: '/', label: 'Dashboard', icon: 'dashboard' },
    { path: '/nodes', label: 'Nodes', icon: 'server' },
    { path: '/history', label: 'Results', icon: 'list' },
    { path: '/stats', label: 'Statistics', icon: 'chart' },
    { path: '/network', label: 'IP & location', icon: 'globe' },
    { path: '/isps', label: 'ISPs', icon: 'globe' },
    { path: '/schedules', label: 'Schedules', icon: 'clock' },
    { path: '/alerts', label: 'Alerts', icon: 'bell', badge: true },
    { path: '/settings', label: 'Settings', icon: 'settings' }
  ];

  function applyTheme() {
    ST.i18n.setLanguage(ST.settings().language || 'en');
    var t = ST.settings().theme === 'light' ? 'light' : 'dark';
    document.documentElement.setAttribute('data-theme', t);
  }
  function savePreferences(patch) {
    Promise.resolve(ST.setSettings(patch)).catch(function (error) { U.toast(error.message, 'error'); });
  }
  ST.toggleTheme = function () { savePreferences({ theme: ST.settings().theme === 'light' ? 'dark' : 'light' }); };
  function roleChip(extra) {
    if (!ST.demo && !ST.session.user()) return null;
    return h('span', { class: 'chip' + (extra ? ' ' + extra : ''), role: 'status' }, ST.session.label());
  }

  function route() {
    var raw = (location.hash || '#/').slice(1).split('?')[0] || '/';
    var parts = raw.split('/').filter(Boolean);
    if (!parts.length) return { page: 'dashboard', path: '/', params: {} };
    switch (parts[0]) {
      case 'signin': return { page: 'signin', path: '/signin', params: {} };
      case 'nodes': return parts[1] ? { page: 'nodeDetail', path: '/nodes', params: { id: parts[1] } } : { page: 'nodes', path: '/nodes', params: {} };
      case 'history': return { page: 'history', path: '/history', params: {} };
      case 'stats': return { page: 'stats', path: '/stats', params: {} };
      case 'network': return { page: 'network', path: '/network', params: {} };
      case 'isps': return { page: 'isps', path: '/isps', params: {} };
      case 'schedules': return { page: 'schedules', path: '/schedules', params: {} };
      case 'alerts': return { page: 'alerts', path: '/alerts', params: {} };
      case 'settings': return { page: 'settings', path: '/settings', params: {} };
    }
    return { page: 'notFound', path: '', params: {} };
  }

  var cleanup = null, current = null;

  function renderSidebar() {
    var sb = document.getElementById('sidebar'); U.clear(sb);
    var open = ST.openEventCount(), settings = ST.settings(), nodes = ST.nodes();
    sb.appendChild(h('div', { class: 'brand' },
      h('div', { class: 'brand-mark' }, U.icon('gauge', 18)),
      h('div', null, h('div', { class: 'brand-name' }, tr('Speedtest')), h('div', { class: 'brand-sub' }, tr('Network monitor')))));
    var nav = h('nav', { class: 'nav' });
    NAV.forEach(function (n) {
      var active = current && (current.path === n.path);
      nav.appendChild(h('a', { href: '#' + n.path, class: active ? 'active' : '', 'aria-current': active ? 'page' : null, onClick: closeMenu },
        U.icon(n.icon, 18), tr(n.label), n.badge && open ? h('span', { class: 'badge', 'aria-label': tr('{count} open alerts', { count: F.count(open) }) }, F.count(open)) : null));
    });
    sb.appendChild(nav);
    if (ST.demo) sb.appendChild(h('div', { class: 'sidebar-foot' },
      h('div', { class: 'demo-note' }, h('b', null, tr('Interface preview. ')), tr('All data on screen is sample data generated in your browser; nothing is measured yet.')),
      h('button', { class: 'btn sm', type: 'button', onClick: function () {
        U.confirm({ title: tr('Reset demo data?'), text: tr('This clears everything you changed in this preview (nodes, rules, settings, manual tests) and restores the sample data.'), confirm: tr('Reset'), danger: true }).then(function (ok) { if (ok) ST.resetDemo(); });
      } }, U.icon('refresh', 14), tr('Reset demo data'))));
    var actions = h('div', { class: 'sidebar-actions' }), dark = settings.theme !== 'light';
    actions.appendChild(h('div', { class: 'chip good', role: 'status', title: tr('Nodes reporting') }, U.icon('activity', 12), tr('{active} of {total} nodes active', { active: F.count(nodes.filter(function (n) { return n.enabled; }).length), total: F.count(nodes.length) })));
    var signedIn = roleChip('');
    if (signedIn) actions.appendChild(signedIn);
    if (ST.can.write()) actions.appendChild(U.btn(dark ? tr('Light theme') : tr('Dark theme'), { icon: dark ? 'sun' : 'moon', variant: 'ghost sidebar-action', title: dark ? tr('Switch to light theme') : tr('Switch to dark theme'), onClick: ST.toggleTheme }));
    if (!ST.demo) actions.appendChild(U.btn(tr('Sign out'), { icon: 'logout', variant: 'ghost sidebar-action', onClick: function () { ST.signOut(); } }));
    sb.appendChild(actions);
  }

  function renderTopbar() {
    var tb = document.getElementById('topbar'); U.clear(tb);
    var s = ST.settings(), nodes = ST.nodes(), write = ST.can.write();
    tb.appendChild(U.btn('', { icon: 'menu', variant: 'ghost menu-btn', title: tr('Open menu'), onClick: function () { document.getElementById('sidebar').classList.toggle('open'); } }));
    tb.appendChild(h('span', { class: 'row muted', style: 'gap:6px' }, U.icon('clock', 15), h('span', { class: 'hide-phone' }, tr('Time range'))));
    if (write) tb.appendChild(U.rangeSelect(s.range, function (v) { savePreferences({ range: v }); }));
    else tb.appendChild(h('span', { class: 'muted' }, tr(ST.rangeLabels[s.range])));
    tb.appendChild(h('div', { class: 'spacer' }));
    var signedIn = roleChip('hide-phone');
    if (signedIn) tb.appendChild(signedIn);
    if (write) tb.appendChild(U.btn(tr('Run all tests'), { icon: 'play', variant: 'primary', onClick: function () {
      var ids = nodes.filter(function (n) { return n.enabled; }).map(function (n) { return n.id; });
      if (!ids.length) { U.toast(tr('No active nodes to test'), 'error'); return; }
      U.runTestDialog(ids);
    } }));
  }
  function closeMenu() { document.getElementById('sidebar').classList.remove('open'); }

  function renderPage() {
    current = route();
    var view = document.getElementById('view');
    var shell = view.closest('.app');
    if (shell) shell.classList.toggle('signed-out', !ST.demo && current.page === 'signin');
    if (cleanup) { try { cleanup(); } catch (e) {} cleanup = null; }
    var scroll = window.scrollY;
    U.clear(view);
    var fn = ST.pages[current.page];
    var remote = ST.remote;
    var blocked = !ST.demo && current.page !== 'notFound' && current.page !== 'signin' && remote.status !== 'ready';
    try {
      if (!ST.demo && current.page === 'signin') {
        cleanup = ST.pages.signin(view);
      } else if (blocked) {
        var failed = remote.status === 'error';
        view.appendChild(h('div', { role: failed ? 'alert' : 'status', 'aria-live': 'polite', 'data-load-state': remote.status },
          U.empty(failed ? tr('Could not load data') : tr('Loading data'),
            failed ? remote.error.message : tr('Loading this view from the command center…'),
            failed ? U.btn(tr('Retry'), { icon: 'refresh', onClick: function () { ST.load(); } }) : null)));
      } else cleanup = fn ? fn(view, current.params) : null;
    } catch (e) {
      console.error(e);
      view.appendChild(U.empty(tr('Something went wrong'), tr('This view could not be drawn: {message}', { message: e.message })));
    }
    if (!fn && current.page !== 'signin') view.appendChild(U.empty(tr('Page not found'), tr('There is no page at this address.'), h('a', { class: 'btn', href: '#/' }, tr('Back to the dashboard'))));
    document.title = (current.page === 'dashboard' ? tr('Dashboard') : tr(current.page.replace(/([A-Z])/g, ' $1').replace(/^./, function (c) { return c.toUpperCase(); }))) + ' · ' + tr('Speedtest');
    renderSidebar(); renderTopbar();
    return scroll;
  }

  // Per-page focus markers. Marker values are compared as strings and never built into selectors.
  var FOCUS_MARKS = {
    settings: { attr: 'data-settings-focus', controls: 'button, select' },
    dashboard: { attr: 'data-dashboard-focus', controls: '.node-card, button' }
  };

  function focusTarget(mark, focusKey) {
    return Array.from(document.getElementById('view').querySelectorAll(mark.controls)).find(function (control) {
      return control.getAttribute(mark.attr) === focusKey;
    });
  }

  function revealInTabs(target) {
    var tabs = target?.closest('.tabs');
    if (!tabs) return;
    var item = target.getBoundingClientRect(), frame = tabs.getBoundingClientRect();
    tabs.scrollLeft += item.left < frame.left ? item.left - frame.left : Math.max(0, item.right - frame.right);
  }

  function restoreFocus(mark, focusKey) {
    if (!mark || !focusKey || document.activeElement !== document.body) return;
    var target = focusTarget(mark, focusKey);
    if (target instanceof HTMLElement) target.focus({ preventScroll: true });
    revealInTabs(target);
  }

  var lastPageKey = '';
  // Focus key carried across interim loading placeholders, which lack the marked controls; tied to its page's marker.
  var pendingFocus = null;
  // Any actual focus entry is newer than the carried key, even if focus later falls back to body.
  window.addEventListener('focusin', function () { pendingFocus = null; }, true);

  // Same page only: read the marked control that owns focus, or resume a carried key while nothing newer owns focus.
  function pageFocusKey(mark) {
    if (!mark) return null;
    var active = document.activeElement;
    var focused = active?.closest('#view [' + mark.attr + ']');
    var key = focused?.getAttribute(mark.attr);
    if (!key && active === document.body && pendingFocus?.mark === mark) key = pendingFocus.key;
    return key || null;
  }

  // Carry the key across a loading placeholder; ST.remote is undefined in demo mode.
  function carryFocus(mark, focusKey) {
    pendingFocus = mark && focusKey && ST.remote?.status === 'loading' && document.activeElement === document.body ? { mark: mark, key: focusKey } : null;
  }

  function refresh(keepScroll) {
    var r = route(), key = r.page + JSON.stringify(r.params);
    var y = window.scrollY;
    var sameKey = keepScroll && key === lastPageKey;
    // Read focus immediately before redraw so a late save cannot restore an earlier target.
    var mark = sameKey && Object.prototype.hasOwnProperty.call(FOCUS_MARKS, r.page) ? FOCUS_MARKS[r.page] : null;
    var focusKey = pageFocusKey(mark);
    renderPage();
    restoreFocus(mark, focusKey);
    carryFocus(mark, focusKey);
    if (sameKey) window.scrollTo(0, y); else window.scrollTo(0, 0);
    lastPageKey = key;
  }

  window.addEventListener('hashchange', function () {
    if (!ST.demo && route().page === 'signin' && ST.remote.status === 'loading') ST.cancelLoad();
    closeMenu(); refresh(false); document.getElementById('view').focus({ preventScroll: true });
    if (!ST.demo && route().page !== 'signin' && ST.remote.status === 'idle') ST.load();
  });
  ST.on('settings', function () { applyTheme(); refresh(true); });
  ST.on('data', function () { refresh(true); });
  ST.on('remote', function () { refresh(true); });
  ST.refresh = function () { refresh(true); };

  applyTheme();
  refresh(false);
  if (!ST.demo && route().page !== 'signin') ST.load();
})();
