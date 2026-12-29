/* Same-origin JSON transport. Session secrets and cached responses stay in memory. */
(function () {
  'use strict';
  var ST = (/** @type {any} */ (window)).ST = (/** @type {any} */ (window)).ST || {};
  // This file loads before i18n.js, so resolve t when a message is built.
  var tr = function (key, values) { return ST.i18n.t(key, values); };
  var cache = new Map(), csrf = null, generation = 0;
  var API = /** @type {any} */ (ST.api = {});

  function problem(status, detail, fields) {
    var error = new Error(detail);
    /** @type {any} */ (error).status = status;
    return Object.assign(error, fields || {});
  }
  API.signIn = function () {
    csrf = null;
    API.clear();
    if (ST.session) ST.session.clear();
    if (location.hash !== '#/signin') location.hash = '#/signin';
  };
  API.clear = function () { generation++; cache.clear(); };
  API.key = function () { return crypto.randomUUID(); };
  API.creationFingerprint = async function (key) {
    if (!key || !crypto.subtle) return null;
    var digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(key));
    return Array.from(new Uint8Array(digest), function (value) { return value.toString(16).padStart(2, '0'); }).join('');
  };
  API.creationReceipt = function (fingerprint) {
    return API.request('/api/nodes/creation-receipt', { headers: { 'X-Node-Creation-Receipt': fingerprint } });
  };

  API.request = async function (path, options) {
    options = options || {};
    // Accept only API paths on this origin, including when callers supply user input.
    if (!/^\/api\//.test(path) || /[\\\r\n#]/.test(path) || new URL(path, location.href).origin !== location.origin) {
      throw problem(0, tr('Invalid API path.'));
    }
    var method = (options.method || 'GET').toUpperCase();
    var read = method === 'GET', auth = path.indexOf('/api/auth/') === 0;
    var ttl = read && !auth ? Math.min(Math.max(options.cacheMs || 0, 0), 5000) : 0;
    var cached = cache.get(path), version = generation;
    if (options.signal) options.signal.throwIfAborted();
    if (ttl && cached && cached.until > Date.now()) return structuredClone(cached.value);
    var headers = new Headers(options.headers);
    headers.set('Accept', 'application/json');
    if (!read && method !== 'HEAD') {
      if (!csrf) await API.session({ signal: options.signal });
      headers.set('X-CSRF-Token', csrf);
    }
    if (options.idempotencyKey) headers.set('Idempotency-Key', options.idempotencyKey);
    if (options.ifMatch) headers.set('If-Match', options.ifMatch);
    var body;
    if (options.body !== undefined) {
      headers.set('Content-Type', options.contentType || 'application/json');
      body = JSON.stringify(options.body);
    }
    var response;
    try {
      response = await fetch(path, { method: method, headers: headers, body: body,
        credentials: 'same-origin', cache: 'no-store', signal: options.signal });
    } catch (error) {
      if (error.name === 'AbortError' || (options.signal && options.signal.aborted)) throw error;
      throw problem(0, tr('Cannot reach the command center. Check your connection and retry.'));
    }
    if (options.signal) options.signal.throwIfAborted();
    // A wrong current password or code also answers 401 here, which is not an expired session: stay on the page.
    if (response.status === 401 && !/^\/api\/auth\/(password|2fa)/.test(path)) API.signIn();
    if (response.status === 204 || response.status === 304) {
      if (!read) { csrf = null; API.clear(); }
      return { data: null, meta: {}, etag: response.headers.get('ETag'), status: response.status };
    }
    var json;
    try { json = await response.json(); }
    catch (error) {
      throw problem(response.status, tr('The command center returned invalid JSON. Retry or contact the operator.'));
    }
    if (!response.ok) {
      if (response.status === 403) csrf = null;
      json = json || {};
      throw problem(response.status, json.detail || json.title || tr('Request failed. Please retry.'), {
        type: json.type, errors: json.errors, traceId: json.trace_id,
        retryAfter: response.headers.get('Retry-After')
      });
    }
    if (!json || json.success !== true || json.code !== response.status || !('data' in json) || !json.meta || json.errors !== null) {
      throw problem(response.status, tr('The command center returned an invalid response. Please retry.'));
    }
    var result = { data: json.data, meta: json.meta, etag: response.headers.get('ETag'), status: response.status };
    if (auth && result.data && result.data.csrfToken) csrf = result.data.csrfToken;
    if (!read) API.clear();
    if (ttl && version === generation) {
      if (cache.size >= 100) cache.delete(cache.keys().next().value);
      cache.set(path, { until: Date.now() + ttl, value: structuredClone(result) });
    }
    return result;
  };
  // Shared CSV download for fixed same-origin export paths; callers pass only a validated query, never a URL.
  var csvBlob = async function (path, query, options, message) {
    var response;
    try {
      response = await fetch(path + '?' + query, { credentials: 'same-origin', cache: 'no-store', signal: options && options.signal });
      if (response.status === 401) API.signIn();
      if (!response.ok || !/^text\/csv(?:;|$)/i.test(response.headers.get('Content-Type') || '')) throw new Error('Invalid CSV response');
      return await response.blob();
    } catch (error) {
      if (error.name === 'AbortError') throw error;
      throw problem(0, message);
    }
  };
  API.resultsCSV = function (query, options) { return csvBlob('/api/results/export.csv', query, options, tr('Could not export results. Please retry.')); };
  API.slotsCSV = function (query, options) { return csvBlob('/api/results/slots', query, options, tr('Could not export slot coverage. Please retry.')); };
  API.session = function (options) { return API.request('/api/auth/me', options); };
  API.list = async function (path, options) {
    var rows = [], page = 1, last = 1;
    do {
      var url = new URL(path, location.href);
      // @ts-expect-error URLSearchParams stringifies the numeric page counter.
      url.searchParams.set('page', page);
      // @ts-expect-error URLSearchParams stringifies the numeric page size.
      url.searchParams.set('size', 100);
      var result = await API.request(url.pathname + url.search, options);
      var pagination = result.meta.pagination;
      if (!Array.isArray(result.data) || !pagination || pagination.current_page !== page ||
          !Number.isInteger(pagination.last_page) || pagination.last_page < 1) {
        throw problem(0, tr('Invalid pagination from the command center. Please retry.'));
      }
      last = pagination.last_page;
      // Never silently display partial data or allow a malformed server to exhaust the browser.
      if (last > 1000) throw problem(0, tr('Too much data for this view. Choose a shorter time range and retry.'));
      rows = rows.concat(result.data);
      page++;
    } while (page <= last);
    return rows;
  };
  API.deliveries = {
    list: async function (filters, options) {
      filters = filters || {};
      var page = filters.page == null ? 1 : Number(filters.page);
      var size = filters.size == null ? 10 : Number(filters.size);
      if (!Number.isInteger(page) || page < 1 || page > 1000000 || !Number.isInteger(size) || size < 1 || size > 100) {
        throw problem(0, tr('Invalid delivery history pagination.'));
      }
      var query = new URLSearchParams({ page: String(page), size: String(size) });
      if (filters.status) {
        if (!['pending', 'submitted', 'sent', 'failed', 'uncertain'].includes(filters.status)) throw problem(0, tr('Invalid delivery history status filter.'));
        query.set('status', filters.status);
      }
      if (filters.channel) {
        if (!['email', 'telegram', 'slack', 'webhook'].includes(filters.channel)) throw problem(0, tr('Invalid delivery history channel filter.'));
        query.set('channel', filters.channel);
      }
      var result = await API.request('/api/notifications/deliveries?' + query.toString(), options);
      var pagination = result.meta && result.meta.pagination;
      if (!Array.isArray(result.data) || !pagination || pagination.current_page !== page || pagination.per_page !== size ||
          !Number.isInteger(pagination.total) || pagination.total < 0 || !Number.isInteger(pagination.last_page) || pagination.last_page < 1) {
        throw problem(0, tr('Invalid delivery history pagination returned by the command center. Retry.'));
      }
      return result;
    }
  };
})();
