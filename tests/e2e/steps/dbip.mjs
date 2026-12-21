// AC2: the DB-IP credit shows only when a stored field really came from DB-IP.
// Uses the synthetic row 203.0.113.11. The fixture must start without field_sources, so it is restored by removing
// that one key, and only when this check actually changed it.
const IP = '203.0.113.11';

// Exact host match: db-ip.com or one of its subdomains, never a look-alike such as db-ip.com.example.
function isPublisherHost(hostname) {
  return hostname === 'db-ip.com' || hostname.endsWith('.db-ip.com');
}

export async function checkDbipCredit(T) {
  const { page, assert } = T;
  const credit = scope => scope.locator('a.dbip-credit');
  const addressesCard = () => page.locator('.card').filter({ has: page.getByRole('heading', { name: 'Every address seen' }) });
  const original = T.db(`select geo::text from ip_addresses where ip='${IP}'`);
  assert.ok(original && !original.includes('field_sources'), 'AC2: the fixture row starts without field sources');
  const viewport = page.viewportSize() || { width: 1440, height: 900 };
  let publisherRequests = 0; // only a count: publisher URLs are never recorded
  const onRequest = r => {
    let hostname = '';
    try { hostname = new URL(r.url()).hostname; } catch { return; }
    if (isPublisherHost(hostname)) publisherRequests++;
  };
  page.on('request', onRequest);
  let modified = false;

  // Always a fresh page load: the address field and the last answer are kept in page state, so reusing the page
  // (for example after a resize) could show a stale lookup instead of a new one.
  async function lookup() {
    await T.open('#/network', 'IP & location');
    await page.reload();
    await T.heading('IP & location').waitFor({ timeout: 45000 });
    await T.settled();
    await T.fill('IP address to look up', IP);
    const answer = page.waitForResponse(r => r.url().includes(`/api/ip/lookup?ip=${IP}`) && r.status() === 200);
    await T.press('Look up');
    const body = await (await answer).json();
    const card = page.locator('.card').filter({ hasText: 'Look up an address' });
    await card.getByText('Looking up…').waitFor({ state: 'hidden' });
    await card.getByText('Hanoi').first().waitFor();
    await T.settled();
    return { body, card };
  }

  try {
    // Stock data: no DB-IP source, so no credit anywhere.
    let seen = await lookup();
    assert.equal(await credit(page).count(), 0, 'AC2: no DB-IP credit without a DB-IP field source');

    const changed = T.db(`with u as (update ip_addresses set geo=jsonb_set(geo,'{field_sources}',jsonb_build_object('city','db-ip','asn','db-ip'),true) where ip='${IP}' returning 1) select count(*) from u`);
    modified = changed !== '0';
    assert.equal(changed, '1', 'AC2: exactly one fixture row got DB-IP field sources');
    seen = await lookup();
    assert.equal(seen.body.data.fieldSources.city, 'db-ip', 'AC2: the real lookup reports DB-IP as a source');
    const link = credit(seen.card).first();
    await link.waitFor({ state: 'visible' });
    assert.equal(await link.getAttribute('href'), 'https://db-ip.com/', 'AC2: the credit links to DB-IP');
    assert.ok((await link.innerText()).trim().length > 0 || await link.getAttribute('aria-label'), 'AC2: the credit link has an accessible name');

    // The page credit belongs to the "Every address seen" card, as a sibling that follows the table, not inside the table or the map.
    const list = addressesCard();
    await list.waitFor();
    const pageCredit = credit(list).first();
    await pageCredit.waitFor({ state: 'visible' });
    assert.equal(await credit(list.locator('table, .leaflet-container')).count(), 0, 'AC2: the credit is not inside the table or the map');
    const placement = await list.evaluate(card => {
      const table = card.querySelector('table');
      const anchor = card.querySelector('a.dbip-credit');
      if (!table || !anchor) return 'missing';
      if (table.contains(anchor)) return 'inside the table';
      return table.compareDocumentPosition(anchor) & Node.DOCUMENT_POSITION_FOLLOWING ? 'after the table' : 'before the table';
    });
    assert.equal(placement, 'after the table', 'AC2: the credit follows the table of every address seen');

    let reached = false;
    for (let i = 0; i < 80 && !reached; i++) {
      await page.keyboard.press('Tab');
      reached = await page.evaluate(() => document.activeElement && document.activeElement.matches('a.dbip-credit'));
    }
    assert.ok(reached, 'AC2: the credit is reachable by keyboard');

    await page.getByRole('cell', { name: IP }).first().click();
    const drawer = page.locator('.drawer');
    await drawer.getByRole('heading', { name: 'IP address details' }).waitFor();
    await credit(drawer).first().waitFor({ state: 'visible' });
    assert.equal(await credit(drawer).first().getAttribute('href'), 'https://db-ip.com/', 'AC2: the drawer credits DB-IP');
    await T.dismiss();

    await page.setViewportSize({ width: 390, height: 844 });
    seen = await lookup(); // a full reload at the new size, then a new lookup
    const phone = credit(seen.card).first();
    await phone.waitFor({ state: 'visible' });
    const box = await phone.boundingBox();
    assert.ok(box && box.x >= 0 && box.x + box.width <= 390, 'AC2: the credit fits a 390px screen');
    const over = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    assert.ok(over <= 1, `AC2: IP & location scrolls sideways by ${over}px at 390`);

    assert.equal(publisherRequests, 0, 'AC2: nothing is requested from the publisher before a click');
  } finally {
    page.off('request', onRequest);
    try {
      await page.setViewportSize(viewport);
    } finally {
      try {
        if (modified) {
          const restored = T.db(`with u as (update ip_addresses set geo=geo - 'field_sources' where ip='${IP}' returning 1) select count(*) from u`);
          assert.equal(restored, '1', 'AC2: exactly one fixture row was restored');
          assert.equal(T.db(`select geo::text from ip_addresses where ip='${IP}'`), original, 'AC2: the fixture geo is restored exactly');
        }
      } finally {
        await page.reload(); // a failed reload is reported, not swallowed
      }
    }
  }
}
