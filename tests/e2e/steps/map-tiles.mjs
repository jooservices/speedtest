// Map tile opt-in positive control. Only counts and sanitized booleans are kept from tile requests: never the raw URL,
// Cookie or Authorization values, so a failing assertion cannot print a secret.
export const TILE_HOST = /^https?:\/\/([^/]+\.)?tile\.openstreetmap\.org\//;
const EXPECTED_HOST = 'tile.openstreetmap.org';
// A 1x1 PNG, so the opt-in control never needs the real tile server.
const PNG = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=', 'base64');
const TILES_ON = JSON.stringify({ tiles: `https://${EXPECTED_HOST}/{z}/{x}/{y}.png` });
// Leaflet tiles use crossOrigin=anonymous, so the local fulfil must send the CORS header the real tile server sends.
const TILE_HEADERS = { 'access-control-allow-origin': '*', 'cache-control': 'no-store' };

function sanitize(request, headers, origin) {
  const url = new URL(request.url());
  return {
    host: url.protocol === 'https:' && url.hostname === EXPECTED_HOST,
    shape: /^\/\d+\/\d+\/\d+\.png$/.test(url.pathname) && !url.search && !url.hash,
    referrer: headers.referer === `${origin}/`,
    noAuthorization: headers.authorization === undefined,
    noCookie: headers.cookie === undefined,
  };
}

function summarize(flags) {
  const count = key => flags.filter(f => !f[key]).length;
  return { total: flags.length, badHost: count('host'), badShape: count('shape'), badReferrer: count('referrer'), withAuthorization: count('noAuthorization'), withCookie: count('noCookie') };
}

// Every Leaflet tile image currently in the DOM has finished loading (so the CORS fulfil header was accepted).
async function allTilesLoaded(page) {
  await page.waitForFunction(() => {
    const imgs = [...document.querySelectorAll('img.leaflet-tile')];
    return imgs.length > 0 && imgs.every(img => img.complete && img.naturalWidth > 0);
  });
}

async function installRoutes(page, flags, origin) {
  const config = route => route.fulfill({ status: 200, contentType: 'application/json', headers: { 'cache-control': 'no-store' }, body: TILES_ON });
  const tile = async route => {
    const request = route.request();
    flags.push(sanitize(request, await request.allHeaders(), origin));
    await route.fulfill({ status: 200, contentType: 'image/png', headers: TILE_HEADERS, body: PNG });
  };
  await page.route('**/map-tiles.json', config);
  await page.route(TILE_HOST, tile);
  return async () => {
    await page.unroute('**/map-tiles.json', config);
    await page.unroute(TILE_HOST, tile);
  };
}

async function assertOptedIn(T, ctx, flags, blocked) {
  const { page, assert } = T;
  await page.locator('.leaflet-marker-icon').first().waitFor();
  await page.getByRole('link', { name: 'OpenStreetMap' }).first().waitFor({ state: 'visible' });
  await allTilesLoaded(page);
  await T.settled();
  const s = summarize(flags);
  assert.ok(s.total > 0, 'AC2: the opt-in control makes nonzero tile requests');
  assert.ok(s.badHost === 0, 'AC2: every tile request goes to the expected https tile host');
  assert.ok(s.badShape === 0, 'AC2: every tile request path is a plain tile address');
  assert.ok(s.badReferrer === 0, 'AC2: Referer is the origin only, no path, query or fragment');
  assert.ok(s.withAuthorization === 0, 'AC2: tile requests carry no Authorization');
  assert.ok(s.withCookie === 0, 'AC2: tile requests carry no cookies');
  assert.ok(await page.locator('img.leaflet-tile-loaded').count() > 0, 'AC2: tile images loaded with the CORS header');
  assert.equal(ctx.tileRequests.length, blocked, 'AC2: no tile request escaped the local fulfil');
  assert.ok(await page.getByRole('link', { name: 'OpenStreetMap' }).first().isVisible(), 'AC2: the OpenStreetMap attribution is visible');
  await page.locator('.map-note').first().waitFor({ state: 'hidden' });
  assert.equal(await page.locator('.map-note').filter({ visible: true }).count(), 0, 'AC2: the offline map note is not visible when opted in');
  assert.equal(await page.locator('.pin-name').filter({ visible: true }).count(), 0, 'AC2: no pin name labels are visible when opted in');
}

// Offline labels: only booleans and counts leave the page.
function inspectLabels() {
  const canvas = document.querySelector('.map-canvas');
  const c = canvas ? canvas.getBoundingClientRect() : null;
  const labels = [...document.querySelectorAll('.map-offline .pin-name[data-side]')].filter(el => {
    const r = el.getBoundingClientRect();
    const s = getComputedStyle(el);
    return r.width > 0 && r.height > 0 && s.visibility === 'visible' && s.display !== 'none';
  });
  const rects = labels.map(el => el.getBoundingClientRect());
  const texts = labels.map(el => el.textContent.trim());
  let overlap = false;
  for (let i = 0; i < rects.length; i++) {
    for (let j = i + 1; j < rects.length; j++) {
      const a = rects[i], b = rects[j];
      if (a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom) overlap = true;
    }
  }
  return {
    count: labels.length,
    nonEmpty: texts.every(t => t.length > 0),
    distinct: new Set(texts).size === texts.length,
    inside: !!c && rects.every(r => r.left >= c.left && r.right <= c.right && r.top >= c.top && r.bottom <= c.bottom),
    overlap,
  };
}

// Synthetic fixture: a detached-then-mounted sized div, one grouped pin per size. Measured and removed synchronously, so
// the async /map-tiles.json grant finds a disconnected map and requests nothing.
function measurePins() {
  const out = {};
  for (const n of [3, 4]) {
    const host = document.createElement('div');
    host.style.cssText = 'position:fixed;left:0;top:0;width:400px;height:300px';
    document.body.appendChild(host);
    const colors = Array.from({ length: n }, (_, i) => `rgb(${i * 40},100,200)`);
    const map = window.ST.charts.map(host, { pins: [{ lat: 16, lon: 106, label: `P${n}`, names: `P${n}`, colors, tip: [] }] });
    const wrap = host.querySelector('.leaflet-marker-icon').getBoundingClientRect();
    const pin = host.querySelector('.map-pin').getBoundingClientRect();
    out[n] = { dw: Math.abs(wrap.width - pin.width), dc: Math.abs((wrap.left + wrap.width / 2) - (pin.left + pin.width / 2)), w: pin.width };
    map.remove(); host._map = null; host.remove();
  }
  return out;
}

async function assertPinBounds(T) {
  const { page, assert } = T;
  const r = await page.evaluate(measurePins);
  for (const n of [3, 4]) {
    assert.ok(r[n].w > 0, `grouped pin (${n} dots) is rendered`);
    assert.ok(r[n].dw <= 0.5, `grouped pin (${n} dots): marker wrapper width matches the visible pin`);
    assert.ok(r[n].dc <= 0.5, `grouped pin (${n} dots): pin is centered on its anchor`);
  }
}

// First tileerror on the mounted tile layer: tiles are detached, offline labels appear, zoom requests nothing more.
async function assertTileErrorFallback(T, ctx, flags, blocked) {
  const { page, assert } = T;
  await page.evaluate(() => {
    const map = document.querySelector('.map-canvas').parentElement._map, L = window.L;
    map.eachLayer(l => { if (l instanceof L.TileLayer) l.fire('tileerror', { tile: document.querySelector('img.leaflet-tile'), coords: { x: 0, y: 0, z: map.getZoom() } }); });
  });
  await page.waitForFunction(() => !document.querySelector('img.leaflet-tile') && document.querySelector('.map-offline .map-note:not([hidden])'));
  const before = flags.length;
  const z = await page.evaluate(() => { const m = document.querySelector('.map-canvas').parentElement._map, z = m.getZoom() + 1; m.setZoom(z, { animate: false }); return z; });
  await page.waitForFunction(zoom => document.querySelector('.map-canvas').parentElement._map.getZoom() === zoom, z);
  await T.settled();
  assert.equal(await page.evaluate(() => { const m = document.querySelector('.map-canvas').parentElement._map; let n = 0; m.eachLayer(l => { if (l instanceof window.L.TileLayer) n++; }); return n; }), 0, 'tileerror: the tile layer is detached');
  assert.equal(await page.locator('.leaflet-tile').count(), 0, 'tileerror: no tile images remain');
  assert.equal(flags.length, before, 'tileerror: zoom after fallback makes no tile request');
  assert.equal(ctx.tileRequests.length, blocked, 'tileerror: no tile request escaped');
}

// AC3: restored to off. The server-wide Referrer-Policy stays no-referrer; only the opted-in tile images send an origin.
async function assertOffAgain(T, ctx, blocked) {
  const { page, assert } = T;
  const config = page.waitForResponse(r => new URL(r.url()).pathname.endsWith('/map-tiles.json') && r.status() === 200);
  const response = await page.reload();
  const noReferrer = response !== null && response.headers()['referrer-policy'] === 'no-referrer';
  await config;
  await page.locator('.leaflet-marker-icon').first().waitFor();
  await page.locator('.map-note').first().waitFor({ state: 'visible' });
  await page.locator('.map-offline .pin-name[data-side]').first().waitFor({ state: 'visible' });
  await T.settled();
  assert.ok(noReferrer, 'AC3: the main document is served with Referrer-Policy no-referrer');
  assert.ok(await page.locator('.map-note').first().isVisible(), 'AC3: the offline map note is visible');
  const labels = await page.evaluate(inspectLabels);
  assert.equal(labels.count, 3, 'AC3: three offline pin labels are visible');
  assert.ok(labels.nonEmpty, 'AC3: every offline pin label has text');
  assert.ok(labels.distinct, 'AC3: offline pin labels are distinct');
  assert.ok(labels.inside, 'AC3: offline pin labels stay within the map canvas');
  assert.ok(!labels.overlap, 'AC3: offline pin labels do not overlap each other');
  assert.equal(ctx.tileRequests.length, blocked, 'AC3: zero new blocked tile requests after restoring off');
  assert.equal(await page.locator('.leaflet-tile').count(), 0, 'AC3: no tile images after restoring off');
  assert.equal(await page.getByRole('link', { name: 'OpenStreetMap' }).count(), 0, 'AC3: no attribution after restoring off');
}

// Positive detector control: proves the zero-request assertions can fail. Only /map-tiles.json is overridden and tile
// images are fulfilled locally, so the real network stays blocked (the context route aborts anything not fulfilled here).
export async function tileOptInControl(T, ctx) {
  const { page } = T;
  const flags = [];
  const blocked = ctx.tileRequests.length;
  const origin = new URL(ctx.stack.browserOrigin).origin;
  const cleanup = await installRoutes(page, flags, origin);
  try {
    await page.reload();
    await assertOptedIn(T, ctx, flags, blocked);
    await assertPinBounds(T);
    await assertTileErrorFallback(T, ctx, flags, blocked);
  } finally {
    await cleanup();
  }
  await assertOffAgain(T, ctx, blocked);
}
