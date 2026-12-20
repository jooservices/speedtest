export function resultsSuite(T) {
  const { page, assert } = T;
  return {
    async filterOpenExport() {
      await T.open('#/history', 'Results');
      await T.see('1,680 results');
      await page.getByRole('columnheader', { name: 'Data used' }).waitFor();
      const status = T.selectWith('Any status');
      await status.selectOption('failed');
      const reason = page.locator('.result-reason').first();
      await reason.waitFor();
      const reasonText = await reason.innerText();
      assert.ok(reasonText.length > 0 && reasonText.length <= 32, 'failed rows show a short reason chip: ' + reasonText);
      const failed = await page.locator('text=/\\d[\\d,]* results?/').first().innerText();
      assert.ok(/^(\d+) results?$/.test(failed.replace(/,/g, '')) && Number.parseInt(failed, 10) < 1680, `status filter: ${failed}`);
      await page.getByRole('row').nth(1).click();
      await T.see('— down · — up · — total', page);
      await T.dismiss();
      await status.selectOption('all');
      await T.fill('Search results', 'VM3');
      await T.see('336 results');
      await T.fill('Minimum download', '100000');
      await T.see('0 results');
      await T.fill('Minimum download', '');
      await T.fill('Search results', '');
      await T.see('1,680 results');
      assert.equal(await page.getByRole('table').count(), 1, 'the results list keeps table semantics');
      const firstResult = page.getByRole('row').nth(1), openResult = firstResult.getByRole('button', { name: /Open result details for/ });
      assert.equal(await openResult.count(), 1, 'the result row exposes its primary action in the accessibility tree');
      await openResult.focus();
      await page.keyboard.press('Enter');
      await page.getByRole('dialog').or(page.locator('.drawer')).first().waitFor();
      await T.see('Data used');
      await T.dismiss();
      const text = await T.download(() => T.press('Export CSV'));
      assert.ok(text.startsWith('time,node,status,download_mbps'), 'CSV header');
      assert.ok(text.startsWith('time,node,status,download_mbps,upload_mbps,ping_ms,jitter_ms,packet_loss_pct,bytes_down,bytes_up,bytes_total'), 'byte usage columns');
      assert.ok(text.split('\n').length > 1000, 'the export holds the rows');
    },

    async AC1_AC2_AC3_AC4_pagedHistory() {
      const ids = "id::text LIKE '18600000-0000-4000-8000-%'";
      T.db(`DELETE FROM results WHERE ${ids};
        INSERT INTO results(id,node_id,ts,status,threads,error,engine,failure_class,bytes_down,bytes_up,duration_seconds)
        SELECT ('18600000-0000-4000-8000-' || lpad(i::text,12,'0'))::uuid, n.id,
          CASE WHEN i=26 THEN now()-interval '8 days' ELSE now()-i*interval '1 minute' END,
          'failed',4,'JOOST-186 fixture ' || i,'ookla','timeout',0,0,0
        FROM nodes n CROSS JOIN generate_series(1,26) i WHERE n.name='VM1'`);
      try {
        await T.open('#/history', 'Results');
        await page.locator('#view').getByLabel('Time range').selectOption('30d');
        const search = page.getByRole('searchbox', { name: 'Search results' });
        await search.fill('JOOST-186 fixture');
        await T.see('26 results');
        await page.getByRole('button', { name: 'Next page' }).click();
        await T.see('Page 2 of 2');
        const csv = await T.download(() => T.press('Export CSV'));
        const lines = csv.trim().split('\n');
        assert.equal(lines.length, 27);
        assert.match(lines[26], /JOOST-186 fixture 26/);
        await search.fill('JOOST-186 fixture 26');
        await T.see('1 results');
        await T.see('Page 1 of 1');
        const refuse = route => route.fulfill({ status: 500, body: 'failure' });
        await page.route('**/api/results/export.csv**', refuse);
        let downloads = 0;
        const onDownload = () => downloads++;
        page.on('download', onDownload);
        await T.press('Export CSV');
        await T.see('Could not export results. Please retry.');
        assert.equal(downloads, 0);
        page.off('download', onDownload);
        T.expectRefusal(500);
        await page.unroute('**/api/results/export.csv**', refuse);
        assert.match(await T.download(() => T.press('Export CSV')), /JOOST-186 fixture 26/);
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => { T.db(`DELETE FROM results WHERE ${ids}`); });
      }
    },

    async AC3_staleResults() {
      for (const status of [200, 500]) {
        await T.open('#/history', 'Results');
        await T.settled();
        let release;
        const gate = new Promise(resolve => { release = resolve; });
        let intercepted;
        const arrived = new Promise(resolve => { intercepted = resolve; });
        const delayed = async route => {
          if (new URL(route.request().url()).searchParams.get('q') !== 'old-response') return route.continue();
          intercepted();
          await gate;
          await route.fulfill({ status, contentType: 'application/json', body: JSON.stringify({ success: true, code: 200, data: [], errors: null, meta: { pagination: { current_page: 1, per_page: 25, total: 0, last_page: 1 } } }) }).catch(() => {});
        };
        await page.route('**/api/results?**', delayed);
        const search = page.getByRole('searchbox', { name: 'Search results' });
        await search.fill('old-response');
        await arrived;
        await search.fill('no-such-result-186');
        await T.see('No results match');
        await search.focus();
        release();
        await T.settled();
        assert.equal(await page.evaluate(() => document.activeElement.getAttribute('aria-label')), 'Search results');
        assert.equal(await page.getByText('Could not load results').count(), 0);
        await page.unroute('**/api/results?**', delayed);
      }
      const fail = route => route.fulfill({ status: 500, body: 'failure' });
      await page.route('**/api/results?**', fail);
      await page.getByRole('searchbox', { name: 'Search results' }).fill('retry-186');
      await T.see('Could not load results');
      T.expectRefusal(500);
      await page.unroute('**/api/results?**', fail);
      const retry = page.getByRole('button', { name: 'Retry' });
      await retry.focus();
      await page.keyboard.press('Enter');
      await T.see('No results match');
      for (const width of [390, 768, 1440]) {
        await page.setViewportSize({ width, height: 900 });
        assert.equal(await page.getByRole('button', { name: 'Clear filters' }).isVisible(), true);
      }
      await page.setViewportSize({ width: 1440, height: 900 });
    },

    async AC3_lateAfterNavigation() {
      for (const status of [200, 500]) {
        await T.open('#/history', 'Results');
        let release, arrived;
        const gate = new Promise(resolve => { release = resolve; });
        const pending = new Promise(resolve => { arrived = resolve; });
        const delayed = async route => {
          if (new URL(route.request().url()).searchParams.get('q') !== 'navigation-delay-186') return route.continue();
          arrived();
          await gate;
          await route.fulfill({ status, contentType: 'application/json', body: JSON.stringify({ success: true, code: 200, data: [], errors: null, meta: { pagination: { current_page: 1, per_page: 25, total: 0, last_page: 1 } } }) }).catch(() => {});
        };
        await page.route('**/api/results?**', delayed);
        await page.getByRole('searchbox', { name: 'Search results' }).fill('navigation-delay-186');
        await pending;
        await T.open('#/nodes', 'Nodes');
        const heading = T.heading('Nodes');
        await heading.waitFor();
        release();
        await T.settled();
        assert.equal(await heading.isVisible(), true);
        assert.equal(await page.getByText('Could not load results').count(), 0);
        await page.unroute('**/api/results?**', delayed);
      }
    },

    async AC4_demoParity() {
      const previousDemo = await page.evaluate(() => localStorage.getItem('st.demo.v1'));
      try {
        await page.goto(T.url('?demo=1#/history'));
        await T.heading('Results').waitFor();
        await T.fill('Search results', 'VM3');
        await T.see('336 results');
        await page.getByRole('button', { name: 'Next page' }).click();
        await T.see('Page 2 of');
        const csv = await T.download(() => T.press('Export CSV'));
        assert.equal(csv.trim().split('\n').length, 337);
        for (const width of [390, 768, 1440]) {
          await page.setViewportSize({ width, height: 900 });
          assert.equal(await page.getByRole('searchbox', { name: 'Search results' }).isVisible(), true);
        }
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => {
          await page.setViewportSize({ width: 1440, height: 900 });
          await page.evaluate(value => { if (value == null) localStorage.removeItem('st.demo.v1'); else localStorage.setItem('st.demo.v1', value); }, previousDemo);
          await page.goto(T.url('#/'));
          await T.heading('Dashboard').waitFor();
        });
      }
    },

    // Column sorting, paging, the node chips and the maximum download filter.
    async sortPageAndChips() {
      await T.open('#/history', 'Results');
      await T.settled();
      const firstCell = () => page.getByRole('row').nth(1).innerText();
      const newest = await firstCell();
      await page.getByRole('columnheader', { name: /Time/ }).click();
      assert.notEqual(await firstCell(), newest, 'sorting by time flips the order');
      await page.getByRole('columnheader', { name: /Download/ }).click();
      await T.expectNoLoadError();
      await page.getByRole('button', { name: /Next|›|»/ }).first().click();
      await T.expectNoLoadError();
      await page.getByRole('button', { name: /Previous|‹|«/ }).first().click();
      const chip = page.locator('.legend button', { hasText: 'VM1' });
      await chip.click();
      assert.ok([null, 'false'].includes(await chip.getAttribute('aria-pressed')), 'a node chip hides that node');
      await chip.click();
      assert.notEqual(await chip.getAttribute('aria-pressed'), 'false');
      await T.fill('Maximum download', '1');
      await T.see('0 results');
      await T.fill('Maximum download', '');
    },

    // Failed rows show a short failure-class reason chip next to Failed.
    async failureClassChip() {
      const fixtures = [
        ['73000000-0000-4000-8000-000000000101', 'rate_limited', 'Rate limited'],
        ['73000000-0000-4000-8000-000000000102', 'no_network', 'No network'],
        ['73000000-0000-4000-8000-000000000103', 'server_unreachable', 'Server unreachable'],
        ['73000000-0000-4000-8000-000000000104', 'engine_missing', 'Engine missing'],
        ['73000000-0000-4000-8000-000000000105', 'timeout', 'Timeout'],
        ['73000000-0000-4000-8000-000000000106', 'other', 'Other'],
      ];
      const ids = fixtures.map(([id]) => `'${id}'`).join(',');
      const status = T.selectWith('Any status');
      const search = page.getByRole('searchbox', { name: 'Search results' });
      const request = new AbortController();
      try {
        T.db(`DELETE FROM results WHERE id IN (${ids});
          INSERT INTO results(id,node_id,ts,status,threads,error,engine,failure_class,bytes_down,bytes_up,duration_seconds)
          SELECT fixture.id,n.id,now()-fixture.age,'failed',4,'JOOST-73 failure class fixture '||fixture.failure_class,
            'ookla',fixture.failure_class,0,0,0
          FROM nodes n CROSS JOIN (VALUES
            ('${fixtures[0][0]}'::uuid,interval '1 minute','${fixtures[0][1]}'),
            ('${fixtures[1][0]}'::uuid,interval '2 minutes','${fixtures[1][1]}'),
            ('${fixtures[2][0]}'::uuid,interval '3 minutes','${fixtures[2][1]}'),
            ('${fixtures[3][0]}'::uuid,interval '4 minutes','${fixtures[3][1]}'),
            ('${fixtures[4][0]}'::uuid,interval '5 minutes','${fixtures[4][1]}'),
            ('${fixtures[5][0]}'::uuid,interval '6 minutes','${fixtures[5][1]}')
          ) fixture(id,age,failure_class) WHERE n.name='VM1'`);
        await T.eventually(() => T.db(`SELECT count(*) FROM results WHERE id IN (${ids})`) === String(fixtures.length), 'all failure-class fixtures are stored');
        await page.reload();
        await T.open('#/history', 'Results');
        await T.settled();
        await status.selectOption('failed');
        const phrase = 'JOOST-73 failure class fixture';
        const target = new URL('/api/results', T.url('#/history'));
        const [response] = await Promise.all([
          page.waitForResponse(async response => {
            const url = new URL(response.url());
            const query = url.searchParams;
            return response.request().method() === 'GET' && url.origin === target.origin && url.pathname === target.pathname
              && query.getAll('status').length === 1 && query.get('status') === 'failed'
              && query.getAll('q').length === 1 && query.get('q') === phrase
              && !(await response.finished());
          }, { signal: request.signal }),
          search.fill(phrase),
        ]);
        assert.equal(response.status(), 200, 'the filtered Results request succeeds');
        const { data } = await response.json();
        assert.deepEqual(Array.isArray(data) ? data.map(({ id, failureClass }) => [id, failureClass]) : [],
          fixtures.map(([id, failureClass]) => [id, failureClass]), 'the Results response has the exact ordered failure fixtures');
        await page.getByText(`${fixtures.length} results`, { exact: true }).waitFor();
        const rows = page.locator('table.data tbody tr');
        assert.equal(await rows.count(), fixtures.length, 'the Results filter shows only the deterministic class fixtures');
        for (let index = 0; index < fixtures.length; index++) {
          const chips = rows.nth(index).locator('.chip');
          const labels = (await chips.allTextContents()).map(label => label.trim());
          assert.deepEqual(labels, ['Failed', fixtures[index][2]], `failureClass ${fixtures[index][1]} maps to the exact Results chip`);
        }
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        request.abort();
        await T.evidence?.cleanup(async () => {
          T.db(`DELETE FROM results WHERE id IN (${ids})`);
          await search.fill('').catch(() => {});
          await status.selectOption('all').catch(() => {});
        });
      }
    },
  };
}
