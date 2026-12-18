/* IP & location: public IP history per node, geolocation, map and lookup. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST, U = ST.ui, h = U.h, F = ST.fmt, S = ST.stats;
  var tr = ST.i18n.t;
  var q = { more: false, node: 'all', lookup: '', lookupRes: null };

  function geoLine(g) { return (g && [g.city, g.country].filter(Boolean).join(', ')) || tr('Unknown location'); }
  function validIp(v) {
    if (/^(\d{1,3}\.){3}\d{1,3}$/.test(v)) return v.split('.').every(function (p) { return +p <= 255; });
    return v.indexOf(':') >= 0 && /^[0-9a-fA-F:.]{2,45}$/.test(v) && (v.match(/::/g) || []).length <= 1; // the center makes the final decision
  }
  function has(v) { return v != null && v !== ''; }
  function finite(v) { return v != null && v !== '' && Number.isFinite(+v); }
  function row(label, v) { return has(v) ? [label, v] : null; }
  function rows(list) { return list.filter(Boolean); }
  function localizedNumber(value) {
    if (ST.i18n.lang() !== 'vi') return String(value);
    return ST.i18n.localize(value, { type: 'number', maximumFractionDigits: 20, useGrouping: true });
  }
  // One DB-IP credit per view: the first geo object that shows a DB-IP field (null when none does).
  // Each surface lists only the fields it really renders, so a hidden DB-IP field (for example region or time zone in the
  // lookup card) never produces a credit. Keep these lists in step with the markup below.
  function coordinatesShown(g) { return finite(g.lat) && finite(g.lon); }
  // Address details drawer: everything it renders. The country code only appears beside a country, the organisation only beside an ASN.
  function drawerFields(g) {
    var f = ['city', 'region', 'country', 'timezone', 'isp', 'asn'];
    if (has(g.country)) f.push('countryCode');
    if (coordinatesShown(g)) f.push('lat', 'lon');
    if (finite(g.radiusKm)) f.push('radiusKm');
    if (has(g.asn)) f.push('asnOrg');
    return f;
  }
  // Lookup result card: location line (city, country), coordinates, provider (isp, asn) and accuracy.
  function lookupFields(g) {
    var f = ['city', 'country', 'isp', 'asn'];
    if (coordinatesShown(g)) f.push('lat', 'lon');
    if (finite(g.radiusKm)) f.push('radiusKm');
    return f;
  }
  // "Every address seen" table: location column (city, country) and provider column (isp, asn).
  function tableFields() { return ['city', 'country', 'isp', 'asn']; }
  // Map pin: labelled with the city, else the country, and placed by coordinates.
  function mapFields(g) { return [has(g.city) ? 'city' : 'country', 'lat', 'lon']; }
  // items: [{ geo, fields }]. A missing geo shows nothing.
  function credit(items) {
    for (var i = 0; i < items.length; i++) {
      var item = items[i]; if (!item.geo) continue;
      var link = U.dbipCredit(item.geo, item.fields(item.geo)); if (link) return h('p', { class: 'hint' }, link);
    }
    return null;
  }
  function coordinates(geo) { return localizedNumber(geo.lat) + ', ' + localizedNumber(geo.lon); }

  function openIp(entry, node) {
    var g = entry.geo;
    U.drawer({ title: tr('IP address details'), body: h('div', { class: 'stack' },
      h('div', { class: 'row between' }, h('span', { class: 'mono', style: 'font-size:18px;font-weight:650' }, entry.ip), U.btn(tr('Copy'), { size: 'sm', icon: 'copy', onClick: function () { U.copy(entry.ip, tr('IP copied')); } })),
      h('div', { class: 'row' }, U.dot(ST.nodeColor(node)), node.name + ' · ' + node.label),
      U.kv([[tr('First seen'), F.date(entry.first, 'full')], [tr('Last seen'), F.date(entry.last, 'full')], [tr('Held for'), F.dur(entry.last - entry.first)], [tr('Tests on this address'), F.num(entry.tests)],
        [tr('Average download'), F.speed(entry.avgDown)], [tr('Average upload'), F.speed(entry.avgUp)]]),
      g ? h('div', null, h('h3', { style: 'margin:6px 0' }, tr('Location')), U.kv(rows([row(tr('City'), g.city), row(tr('Region'), g.region), row(tr('Country'), has(g.country) ? g.country + (has(g.countryCode) ? ' (' + g.countryCode + ')' : '') : null),
        finite(g.lat) && finite(g.lon) ? [tr('Coordinates'), coordinates(g)] : null, finite(g.radiusKm) ? [tr('Accuracy'), tr('About {radius} km', { radius: localizedNumber(g.radiusKm) })] : null, row(tr('Time zone'), g.timezone), row(tr('Provider'), g.isp),
        has(g.asn) ? [tr('Network'), 'AS' + g.asn + (has(g.asnOrg) ? ' · ' + g.asnOrg : '')] : null, row(tr('Connection'), g.connection), row(tr('Looked up with'), g.source), finite(g.qualityScore) ? [tr('Quality score'), localizedNumber(g.qualityScore) + ' / 100'] : null])), credit([{ geo: g, fields: drawerFields }]))
        : U.callout(tr('No location data is available for this address.'), 'warn', 'alert')) });
  }

  ST.pages.network = function (root) {
    var nodes = ST.nodes();
    root.appendChild(U.pageHead(tr('IP & location'), tr('Which public address each node uses, where it is, and how it changes over time.')));
    if (!nodes.length) { root.appendChild(U.card(null, null, U.empty(tr('No data yet'), tr('Add a node to track its public IP address.')))); return; }
    if (q.node !== 'all' && !ST.node(q.node)) q.node = 'all';
    var sel = q.node === 'all' ? nodes : [ST.node(q.node)];
    var nodeFilter = U.select([{ value: 'all', label: tr('All nodes') }].concat(nodes.map(function (n) { return { value: n.id, label: ST.nodeTitle(n) }; })), q.node, function (v) { q.node = v; ST.refresh(); }, 'auto');
    nodeFilter.setAttribute('aria-label', tr('Show nodes'));
    root.appendChild(h('div', { class: 'row wrap mb' }, h('span', { class: 'muted' }, tr('Show')), nodeFilter));

    var hist = {}, entries = [], changes = [];
    sel.forEach(function (n) {
      hist[n.id] = ST.ipHistory(n.id);
      hist[n.id].ips.forEach(function (e) { entries.push({ e: e, n: n }); });
      if (!(n.ipModel && n.ipModel.kind === 'mix')) hist[n.id].changes.forEach(function (c) { changes.push({ c: c, n: n }); });
    });
    changes.sort(function (a, b) { return b.c.ts - a.c.ts; });

    /* ---- map + timeline ---- */
    var mapHost = h('div');
    var cities = {};
    sel.forEach(function (n) {
      var cur = ST.latest(n.id); if (!cur) return;
      var g = ST.geo(cur.ip); if (!g || !finite(g.lat) || !finite(g.lon)) return;
      var place = g.city || g.country;
      var key = place || 'Unknown location';
      var c = cities[key] || (cities[key] = { geo: g, lat: +g.lat, lon: +g.lon, label: place || tr('Unknown location'), colors: [], nodes: [], ips: [] });
      c.colors.push(ST.nodeColor(n)); c.nodes.push(n.name); c.ips.push(cur.ip);
    });
    var pins = Object.keys(cities).map(function (k) { var c = cities[k]; return { lat: c.lat, lon: c.lon, label: c.label, colors: c.colors, names: c.nodes.join(', '), tip: c.nodes.map(function (nm, i) { return { label: nm, value: c.ips[i], color: c.colors[i] }; }) }; });

    var tl = h('div', { class: 'timeline' }), shown = q.more ? 60 : 8;
    changes.slice(0, shown).forEach(function (x) {
      var g1 = ST.geo(x.c.from), g2 = ST.geo(x.c.to), when = F.date(x.c.ts, 'full');
      var where = g2 && g1 && g1.city !== g2.city
        ? tr('{time} · now in {city} (was {previous})', { time: when, city: g2.city, previous: g1.city })
        : g2 ? tr('{time} · now in {city}', { time: when, city: g2.city }) : when;
      tl.appendChild(h('div', { class: 'tl-item' }, h('span', { class: 'tl-dot', style: { background: ST.nodeColor(x.n) } }),
        h('div', null, h('div', { class: 'tl-title' }, tr('{name} changed address', { name: x.n.name })), h('div', { class: 'mono' }, x.c.from + ' → ' + x.c.to),
          h('div', { class: 'muted' }, where))));
    });
    if (!changes.length) tl.appendChild(U.empty(tr('No address changes'), tr('Every node kept the same public IP over the whole period.')));
    if (changes.length > shown) tl.appendChild(U.btn(tr('Show {count} more', { count: changes.length - shown }), { size: 'sm', onClick: function () { q.more = true; ST.refresh(); } }));
    var mixNote = sel.some(function (n) { return n.ipModel && n.ipModel.kind === 'mix'; });
    root.appendChild(h('div', { class: 'grid cols-main', style: 'align-items:start' },
      U.card(tr('Where the connections are'), tr('Current location of each node.'), mapHost),
      U.card(tr('Address changes'), tr('{count} changes recorded', { count: changes.length }), h('div', null, tl, mixNote ? h('p', { class: 'hint' }, tr('Nodes behind a load balancer switch address constantly, so they are listed in the table below instead.')) : null))));
    ST.charts.map(mapHost, { pins: pins });
    if (!pins.length) mapHost.appendChild(h('div', { style: 'position:absolute;inset:0;display:grid;place-items:center' }, U.empty(tr('No location data'), tr('Run a test to see where this node is.'))));

    /* ---- IP table ---- */
    entries.sort(function (a, b) { return b.e.last - a.e.last; });
    var pageCredit = credit(entries.map(function (x) { return { geo: x.e.geo, fields: tableFields }; })
      .concat(Object.keys(cities).map(function (k) { return { geo: cities[k].geo, fields: mapFields }; })));
    root.appendChild(h('div', { class: 'mt' }, U.card(tr('Every address seen'), tr('Click a row for the full location record.'), h('div', null, h('div', { style: 'margin:-8px -18px -18px' }, U.table({
      columns: [
        { key: 'ip', label: tr('Address'), render: function (r) { return h('span', { class: 'mono' }, r.e.ip); } },
        { key: 'node', label: tr('Node'), render: function (r) { return h('span', { class: 'row' }, U.dot(ST.nodeColor(r.n)), r.n.name); } },
        { key: 'loc', label: tr('Location'), render: function (r) { return h('div', null, geoLine(r.e.geo), r.e.geo && finite(r.e.geo.qualityScore) ? h('div', { class: 'hint' }, r.e.geo.source ? tr('Quality {score} / 100 · {source}', { score: localizedNumber(r.e.geo.qualityScore), source: r.e.geo.source }) : tr('Quality {score} / 100 · unknown source', { score: localizedNumber(r.e.geo.qualityScore) })) : null); } },
        { key: 'isp', label: tr('Provider'), render: function (r) { return r.e.geo ? r.e.geo.isp + ' · AS' + r.e.geo.asn : '—'; } },
        { key: 'first', label: tr('First seen'), render: function (r) { return F.date(r.e.first); } },
        { key: 'last', label: tr('Last seen'), render: function (r) { return F.rel(r.e.last); } },
        { key: 'tests', label: tr('Tests'), num: true, render: function (r) { return F.num(r.e.tests); } },
        { key: 'avg', label: tr('Avg download'), num: true, render: function (r) { return F.speed(r.e.avgDown); } }],
      rows: entries, onRow: function (r) { openIp(r.e, r.n); } })), pageCredit && h('div', { style: 'margin-top:26px' }, pageCredit)))));

    /* ---- lookup + provider ---- */
    var resBox = h('div', { class: 'mt' });
    function showGeo(g) {
      resBox.appendChild(g ? h('div', { class: 'card card-pad' }, h('div', { class: 'row between' }, h('b', { class: 'mono' }, g.ip), U.chip(g.source || tr('database'), 'info')),
        U.kv(rows([[tr('Location'), geoLine(g) + (finite(g.lat) && finite(g.lon) ? ' (' + coordinates(g) + ')' : '')], has(g.isp) || has(g.asn) ? [tr('Provider'), [g.isp, has(g.asn) ? 'AS' + g.asn : ''].filter(Boolean).join(' · ')] : null, finite(g.radiusKm) ? [tr('Accuracy'), tr('About {radius} km', { radius: localizedNumber(g.radiusKm) })] : null, finite(g.qualityScore) ? [tr('Quality score'), localizedNumber(g.qualityScore) + ' / 100'] : null])), credit([{ geo: g, fields: lookupFields }]))
        : U.callout(ST.demo ? tr('This preview only knows the sample addresses used by the demo nodes. The real service looks up any public address.') : tr('No location is known for this address.'), 'warn', 'info'));
    }
    function doLookup(v) {
      U.clear(resBox);
      v = v.trim();
      if (!validIp(v)) { resBox.appendChild(U.callout(tr('Enter a valid IP address, for example 203.0.113.57 or 2001:db8::1.'), 'crit', 'alert')); return; }
      if (ST.demo) { showGeo(ST.geo(v)); return; }
      var asked = v;
      resBox.appendChild(h('p', { class: 'hint', role: 'status' }, tr('Looking up…')));
      ST.api.request('/api/ip/lookup?ip=' + encodeURIComponent(v)).then(function (res) {
        if (q.lookup.trim() !== asked) return;
        U.clear(resBox); showGeo(res.data);
      }, function (err) {
        if (q.lookup.trim() !== asked) return;
        U.clear(resBox); resBox.appendChild(U.callout(err.message || tr('The lookup failed. Try again.'), 'crit', 'alert'));
      });
    }
    var inp = U.input(q.lookup, function (v) { q.lookup = v; }, { placeholder: '203.0.113.57', 'aria-label': tr('IP address to look up'), onKeydown: function (e) { if (e.key === 'Enter') doLookup(q.lookup); } });
    var known = {}; nodes.forEach(function (n) { hist[n.id] = hist[n.id] || ST.ipHistory(n.id); hist[n.id].ips.forEach(function (e) { known[e.ip] = 1; }); });
    var lookupBox = h('div', null, h('div', { class: 'label', style: 'margin-bottom:6px' }, tr('Look up an address')), h('div', { class: 'row' }, inp, U.btn(tr('Look up'), { icon: 'search', onClick: function () { doLookup(q.lookup); } })), resBox);
    var providerCard = ST.demo ? U.card(tr('Location service'), tr('Addresses are looked up once, then remembered, so a repeated address never costs another lookup.'), h('div', { class: 'stack' },
      U.kv([[tr('Primary'), tr('MaxMind GeoLite2 City + ASN (offline database)')], [tr('Database updated'), tr('28 Oct 2026')], [tr('Fallback'), tr('ip-api.com (used when the database has no answer)')], [tr('Addresses remembered'), F.num(Object.keys(known).length)]]),
      h('div', { class: 'row wrap' },
        U.btn(tr('Update database'), { icon: 'refresh', onClick: function (e) { var b = e.currentTarget; b.disabled = true; setTimeout(function () { b.disabled = false; U.toast(tr('Location database is up to date')); }, 1100); } }),
        U.btn(tr('Refresh all locations'), { onClick: function (e) { var b = e.currentTarget; b.disabled = true; setTimeout(function () { b.disabled = false; U.toast(tr('Re-checked {count} addresses', { count: Object.keys(known).length })); }, 1300); } })),
      lookupBox))
      : U.card(tr('Look up an address'), tr('Addresses are looked up once, then remembered ({count} so far), so a repeated address never costs another lookup.', { count: F.num(Object.keys(known).length) }), lookupBox);
    root.appendChild(h('div', { class: 'mt' }, providerCard));
    if (q.lookup) doLookup(q.lookup);
  };
})();
