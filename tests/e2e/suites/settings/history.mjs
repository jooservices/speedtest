import { deliveryHistorySteps } from '../../steps/delivery-history.mjs';

export function historySettings({ T, page, assert }) {
  const deliveryHistory = deliveryHistorySteps(T);
  return {
    // The activity log lists the changes made earlier in the run, filters by kind and never shows secrets.
    async activityLog() {
      await T.open('#/settings', 'Settings');
      await T.tab('Activity log');
      await T.see('Changed settings');
      await T.see('Added a node');
      await T.see('Removed a node');
      assert.ok(await page.getByRole('row').count() > 5, 'the earlier changes are listed');
      assert.ok(!(await page.content()).includes('e2e-secret-path'), 'no secret value appears in the log');
      await T.choose(T.selectWith('Nodes'), 'node.');
      await T.settled();
      assert.equal(await page.getByText('Changed settings').count(), 0, 'the node filter hides settings changes');
      await T.see('Added a node');
      const entries = (await T.api('/api/audit?size=100')).body.data;
      assert.ok(entries.some(e => e.actor === 'system:usage-budget' && e.action === 'usage_budget.tests_paused'), 'automatic budget actions are attributed to the system');
      assert.ok(entries.every(e => ['jooservices@gmail.com', 'system:usage-budget'].includes(e.actor) && e.summary && !/secret|password/i.test(JSON.stringify(e).replace('Changed the password', ''))), 'entries name the owner or system and hold no secrets');
      assert.ok(Number(T.db('select count(*) from audit_log')) >= entries.length, 'the entries are stored on the center');
      const refused = await T.api('/api/audit?action=' + 'a'.repeat(61));
      assert.equal(refused.status, 422);
      T.expectRefusal(422);
    },

    // Delivery history reads the authenticated list endpoint and exposes only safe delivery metadata.
    async deliveryHistory() {
      deliveryHistory.seed();
      let loadingGate, removeFailure, injectedMarkup, emptyLaterHandler, clampHandler;
      const originalTheme = await page.evaluate(() => document.documentElement.getAttribute('data-theme') || 'dark');
      try {
        removeFailure = await deliveryHistory.failNextList();
        await deliveryHistory.open();
        await page.getByRole('alert').waitFor();
        const initialError = await page.getByRole('alert').innerText();
        assert.match(initialError, /Could not load delivery history/);
        assert.equal(await deliveryHistory.pageStatus().count(), 0, 'SC-SET-12 initial failure has no default page count');
        assert.equal(await page.getByRole('navigation', { name: 'Delivery history pagination' }).isVisible(), false, 'SC-SET-12 initial failure hides pagination');
        assert.equal(await deliveryHistory.rows().count(), 0, 'SC-SET-12 initial failure has no rows presented as current data');
        for (const secret of ['provider response canary', 'message body canary', 'destination-secret-canary']) {
          assert.ok(!initialError.includes(secret), `the request-error state hides ${secret}`);
        }
        T.expectRefusal(500);
        await removeFailure();
        removeFailure = null;
        loadingGate = await deliveryHistory.blockNextList();
        const retryRequest = page.waitForRequest(request => new URL(request.url()).pathname === '/api/notifications/deliveries', { timeout: 10000 });
        await Promise.all([deliveryHistory.retry(), retryRequest]);
        await deliveryHistory.loadingState().waitFor();
        assert.match(await deliveryHistory.loadingState().innerText(), /Loading delivery history/);
        assert.equal(await deliveryHistory.results().getAttribute('aria-busy'), 'true', 'the results expose their loading state accessibly');
        assert.equal(await deliveryHistory.pageStatus().count(), 0, 'SC-SET-12 loading state does not present stale page counts');
        await loadingGate.release();
        await page.getByText('safe failure detail 12', { exact: true }).waitFor();
        assert.equal(await deliveryHistory.results().getAttribute('aria-busy'), 'false', 'the results are no longer busy after loading');
        await deliveryHistory.waitForPage(1);
        assert.equal(await deliveryHistory.rows().count(), 11, 'page one shows ten deliveries plus its header');
        assert.match(await deliveryHistory.rows().nth(1).innerText(), /safe failure detail 12/, 'newest delivery appears first');
        assert.match(await deliveryHistory.rows().nth(2).innerText(), /safe failure detail 11/, 'the next newest delivery follows');
        await loadingGate.remove();
        loadingGate = null;

        await deliveryHistory.focusStatus();
        await deliveryHistory.tabKey();
        assert.equal(await deliveryHistory.activeName(), 'Channel', 'Tab moves from Status to Channel');
        await deliveryHistory.tabKey();
        assert.equal(await deliveryHistory.activeName(), 'Delivery history table', 'Tab reaches the named, scrollable table region');
        await deliveryHistory.tabKey();
        assert.equal(await deliveryHistory.activeName(), 'Next delivery history page', 'Tab reaches pagination');
        await deliveryHistory.enterKey();
        await deliveryHistory.waitForPage(2);
        const nextPage = page.getByRole('button', { name: 'Next delivery history page' });
        const afterNext = await nextPage.isDisabled() ? 'Previous delivery history page' : 'Next delivery history page';
        await deliveryHistory.waitForPaginationFocus(afterNext, 'keyboard Next');
        assert.equal(await deliveryHistory.activePaginationName(), afterNext, 'SC-SET-12 keyboard Next keeps focus on an available pagination direction');
        assert.ok(await deliveryHistory.rows().count() >= 3, 'page two contains the remaining fixtures and its header');
        assert.match(await deliveryHistory.rows().nth(1).innerText(), /Telegram/, 'older page starts with its newest remaining delivery');
        assert.match(await deliveryHistory.rows().nth(2).innerText(), /Slack/);

        let lastPage = 2;
        while (!(await nextPage.isDisabled())) {
          assert.ok(lastPage < 20, 'SC-SET-12 pagination reaches a bounded last page');
          await deliveryHistory.focusNext();
          await deliveryHistory.enterKey();
          lastPage += 1;
          await deliveryHistory.waitForPage(lastPage);
          await deliveryHistory.waitForPaginationFocus(await nextPage.isDisabled() ? 'Previous delivery history page' : 'Next delivery history page', 'advance to last page');
        }
        await deliveryHistory.waitForPaginationFocus('Previous delivery history page', 'last page');
        assert.equal(await deliveryHistory.activePaginationName(), 'Previous delivery history page', 'SC-SET-12 last-page keyboard Next moves focus to Previous');
        while (lastPage > 2) {
          await deliveryHistory.previous();
          lastPage -= 1;
          await deliveryHistory.waitForPage(lastPage);
        }
        await page.getByRole('button', { name: 'Previous delivery history page' }).focus();
        await deliveryHistory.enterKey();
        await deliveryHistory.waitForPage(1);
        await deliveryHistory.waitForPaginationFocus('Next delivery history page', 'keyboard Previous');
        assert.equal(await deliveryHistory.activePaginationName(), 'Next delivery history page', 'SC-SET-12 keyboard Previous restores focus to the available direction at the first page');

        await deliveryHistory.focusNext();
        loadingGate = await deliveryHistory.blockNextList();
        await Promise.all([deliveryHistory.enterKey(), loadingGate.waitForStart()]);
        await page.getByLabel('Channel', { exact: true }).focus();
        await loadingGate.release();
        await deliveryHistory.waitForPage(2);
        assert.equal(await deliveryHistory.activeName(), 'Channel', 'SC-SET-12 pagination does not steal focus the owner moved during loading');
        await loadingGate.remove();
        loadingGate = null;
        await deliveryHistory.previous();
        await deliveryHistory.waitForPage(1);

        loadingGate = await deliveryHistory.blockNextList();
        await assert.rejects(loadingGate.waitForStart(50), /request did not start/i, 'SC-SET-12 a missing pagination request times out and lets the scenario clean up its route');
        await loadingGate.remove();
        loadingGate = null;

        emptyLaterHandler = async route => {
          const response = await route.fetch();
          const body = await response.json();
          if (new URL(route.request().url()).searchParams.get('page') === '2') body.data = [];
          await route.fulfill({ response, body: JSON.stringify(body) });
        };
        await page.route('**/api/notifications/deliveries**', emptyLaterHandler);
        await deliveryHistory.focusNext();
        await deliveryHistory.enterKey();
        await page.getByText('No deliveries on this page', { exact: true }).waitFor();
        assert.equal(await page.getByText('No deliveries match these filters', { exact: true }).count(), 0, 'SC-SET-12 a count/row race does not claim that all filtered deliveries disappeared');
        await deliveryHistory.previous();
        await deliveryHistory.waitForPage(1);
        await page.unroute('**/api/notifications/deliveries**', emptyLaterHandler);
        emptyLaterHandler = null;

        await deliveryHistory.status('failed');
        await page.getByText('safe failure detail 12', { exact: true }).waitFor();
        assert.equal(await deliveryHistory.rows().count(), 7, 'the failed filter shows all six failures');
        await deliveryHistory.channel('email');
        await page.getByText('safe failure detail 11', { exact: true }).waitFor();
        assert.equal(await deliveryHistory.rows().count(), 3, 'status and channel filters combine');
        await deliveryHistory.status('pending');
        await deliveryHistory.waitForPage(1);
        await deliveryHistory.channel('email');
        await page.getByText('No deliveries match these filters', { exact: true }).waitFor();
        assert.equal(await page.getByTestId('delivery-history-results').getByRole('table').count(), 0, 'an empty filter result has no stale table');
        await deliveryHistory.clearFilters();
        await page.getByText('safe failure detail 12', { exact: true }).waitFor();

        removeFailure = await deliveryHistory.failNextList();
        await deliveryHistory.status('failed');
        const requestError = await page.getByRole('alert').innerText();
        const failedFilterRequests = removeFailure.requests;
        assert.match(requestError, /Could not load delivery history/);
        assert.equal(await deliveryHistory.pageStatus().count(), 0, 'SC-SET-12 filter failure hides stale pagination counts');
        assert.equal(await page.getByRole('navigation', { name: 'Delivery history pagination' }).isVisible(), false, 'SC-SET-12 filter failure hides pagination');
        assert.equal(await page.getByLabel('Status', { exact: true }).inputValue(), 'failed', 'SC-SET-12 failure retains the selected status filter');
        assert.equal(await deliveryHistory.rows().count(), 0, 'SC-SET-12 filter failure clears stale rows');
        for (const secret of ['provider response canary', 'message body canary', 'destination-secret-canary']) {
          assert.ok(!requestError.includes(secret), `the request-error state hides ${secret}`);
        }
        T.expectRefusal(500);
        await removeFailure();
        assert.equal(failedFilterRequests.at(-1).searchParams.get('status'), 'failed', 'SC-SET-12 failed request used the selected status filter');
        removeFailure = null;
        await deliveryHistory.retry();
        await deliveryHistory.waitForPage(1);
        assert.equal(await deliveryHistory.rows().count(), 7, 'retry restores the six failed deliveries');
        assert.equal(await page.getByLabel('Status', { exact: true }).inputValue(), 'failed', 'SC-SET-12 Retry retains the selected status filter');

        await deliveryHistory.status('');
        await deliveryHistory.waitForPage(1);
        await deliveryHistory.channel('');
        await deliveryHistory.waitForPage(1);
        await page.getByText('safe failure detail 12', { exact: true }).waitFor();
        removeFailure = await deliveryHistory.failNextList();
        await deliveryHistory.focusNext();
        await deliveryHistory.enterKey();
        await page.getByRole('alert').waitFor();
        assert.equal(await deliveryHistory.pageStatus().count(), 0, 'SC-SET-12 page failure hides old totals and page labels');
        assert.equal(await deliveryHistory.rows().count(), 0, 'SC-SET-12 page failure clears previous page rows');
        assert.equal(await deliveryHistory.retryFocused(), true, 'SC-SET-12 failed pagination moves focus to Retry');
        T.expectRefusal(500);
        await removeFailure();
        const failedPageRequests = removeFailure.requests;
        removeFailure = null;
        const pageRetryRequest = page.waitForRequest(request => new URL(request.url()).pathname === '/api/notifications/deliveries', { timeout: 10000 });
        const [, retriedRequest] = await Promise.all([deliveryHistory.retry(), pageRetryRequest]);
        const retryURL = new URL(retriedRequest.url());
        await deliveryHistory.waitForPage(2);
        assert.equal(failedPageRequests.at(-1).searchParams.get('page'), '2', 'SC-SET-12 failed page request used page two');
        assert.equal(retryURL.searchParams.get('page'), '2', 'SC-SET-12 Retry requests the selected page');
        const afterRetry = await nextPage.isDisabled() ? 'Previous delivery history page' : 'Next delivery history page';
        await deliveryHistory.waitForPaginationFocus(afterRetry, 'Retry after page failure');
        assert.equal(await deliveryHistory.activePaginationName(), afterRetry, 'SC-SET-12 Retry restores focus to an enabled pagination control');
        assert.ok(await deliveryHistory.rows().count() >= 3, 'SC-SET-12 retry restores data for the selected page');
        await deliveryHistory.previous();
        await deliveryHistory.waitForPage(1);

        injectedMarkup = await deliveryHistory.injectMarkupIntoNextFailure();
        await deliveryHistory.channel('email');
        await page.getByText(injectedMarkup.markup, { exact: true }).waitFor();
        assert.equal(await page.locator('img[data-delivery-injected="true"]').count(), 0, 'failure detail is rendered as text, not markup');
        await injectedMarkup.remove();
        injectedMarkup = null;
        await deliveryHistory.status('');
        await deliveryHistory.channel('');
        await page.getByText('safe failure detail 12', { exact: true }).waitFor();

        for (const theme of ['dark', 'light']) {
          await page.evaluate(value => document.documentElement.setAttribute('data-theme', value), theme);
          for (const width of [390, 768]) {
            await deliveryHistory.setViewport(width);
            await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
            const layout = await deliveryHistory.layout();
            assert.ok(layout.pageOverflow <= 1, `${theme} layout overflows the ${width}px viewport by ${layout.pageOverflow}px`);
            assert.deepEqual(layout.overflow, [], `${theme} delivery history content overflows at ${width}px`);
            if (width === 390) assert.equal(layout.tableDisplay, 'block', 'the table becomes stacked cards on a phone');
          }
        }
        await deliveryHistory.restoreViewport();
        clampHandler = async route => {
          const response = await route.fetch();
          const body = await response.json();
          const requestedPage = new URL(route.request().url()).searchParams.get('page');
          if (requestedPage === '2') body.data = [];
          else body.data = body.data.slice(0, 8);
          body.meta.pagination.total = 8;
          body.meta.pagination.last_page = 1;
          await route.fulfill({ response, body: JSON.stringify(body) });
        };
        await page.route('**/api/notifications/deliveries**', clampHandler);
        await deliveryHistory.focusNext();
        const outOfRangeRequest = page.waitForRequest(request => {
          const url = new URL(request.url());
          return url.pathname === '/api/notifications/deliveries' && url.searchParams.get('page') === '2';
        }, { timeout: 10000 });
        const clampedRequest = page.waitForRequest(request => {
          const url = new URL(request.url());
          return url.pathname === '/api/notifications/deliveries' && url.searchParams.get('page') === '1';
        }, { timeout: 10000 });
        await Promise.all([deliveryHistory.enterKey(), outOfRangeRequest, clampedRequest]);
        await deliveryHistory.waitForPage(1);
        assert.equal(await deliveryHistory.rows().count(), 9, 'a page beyond the new last page reloads eight deliveries plus the table header');
        assert.equal(await deliveryHistory.activeName(), 'Status', 'clamping to one page restores focus to an enabled filter');
        await page.unroute('**/api/notifications/deliveries**', clampHandler);
        clampHandler = null;
			T.db(`INSERT INTO notification_deliveries(id,channel,status,service_route,service_may_have_posted,attempts,created_at,next_attempt_at,service_text,service_receipt_id,service_destination_id,service_binding_hash,error)
			  VALUES ('d1260000-0000-4000-8000-000000000013','telegram','submitted',true,true,1,now()+interval '2 hours',now()+interval '2 hours','private message canary','20000000-0000-4000-8000-000000000013','10000000-0000-4000-8000-000000000001',decode(repeat('00',32),'hex'),NULL),
			         ('d1260000-0000-4000-8000-000000000014','telegram','uncertain',true,true,2,now()+interval '2 hours',now()+interval '2 hours','private message canary','20000000-0000-4000-8000-000000000014','10000000-0000-4000-8000-000000000001',decode(repeat('00',32),'hex'),'shared notification delivery outcome uncertain')`);
			const submittedAPI = await T.api('/api/notifications/deliveries?status=submitted');
			assert.equal(submittedAPI.status, 200, `submitted delivery API refused: ${submittedAPI.text}`);
			assert.equal(submittedAPI.body.data.length, 1, 'submitted delivery is filterable in the real API');
			await deliveryHistory.status('submitted');
			await deliveryHistory.results().getByText('Submitted to service', { exact: true }).waitFor();
			assert.equal(await deliveryHistory.rows().count(), 2, 'accepted receipt is shown as submitted, not sent');
			await deliveryHistory.status('uncertain');
			await deliveryHistory.results().getByText('Delivery not confirmed', { exact: true }).waitFor();
			assert.equal(await deliveryHistory.rows().count(), 2, 'uncertain outcome has a separate filter');
			assert.ok(!(await page.content()).includes('private message canary'), 'service payload remains absent from the delivery UI');
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => {
          if (loadingGate) await loadingGate.remove();
          if (removeFailure) await removeFailure();
          if (injectedMarkup) await injectedMarkup.remove();
          if (emptyLaterHandler) await page.unroute('**/api/notifications/deliveries**', emptyLaterHandler);
          if (clampHandler) await page.unroute('**/api/notifications/deliveries**', clampHandler);
          await deliveryHistory.restoreViewport();
          await page.evaluate(value => document.documentElement.setAttribute('data-theme', value), originalTheme);
          deliveryHistory.cleanup();
        });
      }
    },
  };
}
