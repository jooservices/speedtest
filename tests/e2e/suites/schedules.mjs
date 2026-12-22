export function schedulesSuite(T) {
  const { page, assert } = T;
  return {
    async intervalStaggerQuietHours() {
      await T.open('#/schedules', 'Schedules');
      assert.equal(T.db("select interval_minutes from schedules s join nodes n on n.id=s.node_id where n.name='VM1'"), '30', 'seeded 30-minute schedules stay configured at 30');
      const estimates = interval => {
        const average = Number(T.db(`SELECT avg(COALESCE(bytes_down,0)+COALESCE(bytes_up,0)) FROM (
        SELECT r.bytes_down,r.bytes_up FROM results r JOIN nodes n ON n.id=r.node_id
        WHERE n.name='VM1' AND r.engine='ookla' AND r.status<>'failed'
        ORDER BY r.ts DESC,r.id DESC LIMIT 200) recent`));
        return page.evaluate(([bytes, minutes]) => [0, 1].map(extra => {
          const perDay = bytes * (1440 / minutes + extra);
          return [ST.fmt.bytes(perDay), ST.fmt.bytes(perDay * 30)];
        }), [average, interval]);
      };
      const matchesEstimate = (text, expected) => expected.some(([daily, monthly]) => text.includes(daily) && text.includes(monthly));
      const usageRow = () => page.locator('.content table.data').nth(1).locator('tbody tr').filter({ hasText: 'VM1' });
      const select = () => T.row('VM1').locator('select');
      const stored = () => T.db("select interval_minutes from schedules s join nodes n on n.id=s.node_id where n.name='VM1'");
      const review = T.dialog('Review schedule change for VM1');
      const vm1Path = '/api/schedules/' + T.db("select id from nodes where name='VM1'");
      const savedIntervals = [];
      // Waits for the confirmed write itself, so the next change never races a save in flight.
      const confirmInterval = async value => {
        const writes = [];
        const onRequest = req => { if (new URL(req.url()).pathname === vm1Path && req.method() !== 'GET') writes.push(req.method()); };
        page.on('request', onRequest);
        try {
          await T.choose(select(), value);
          await review.waitFor();
          const [response] = await Promise.all([
            page.waitForResponse(res => res.request().method() !== 'GET' && new URL(res.url()).pathname === vm1Path),
            T.press('Confirm schedule change', review),
          ]);
          assert.equal(response.status(), 200);
          await review.waitFor({ state: 'detached' });
          assert.equal(writes.length, 1, 'one confirmation writes once');
        } finally {
          page.off('request', onRequest);
        }
        assert.equal(stored(), value, `the ${value}-minute interval is stored once confirmed`);
        savedIntervals.push(stored());
      };
      let rowText = await usageRow().innerText();
      assert.ok(matchesEstimate(rowText, await estimates(30)), `30-minute estimate matches its fixture: ${rowText}`);
      // AC1: choosing 5 minutes previews the change with the real labels; AC2: Cancel writes nothing.
      const cancelWrites = [];
      const onCancelRequest = req => { if (new URL(req.url()).pathname === vm1Path && req.method() !== 'GET') cancelWrites.push(req.method()); };
      page.on('request', onCancelRequest);
      try {
        await T.choose(select(), '5');
        await review.waitFor();
        await review.getByText('Tests per continuous day', { exact: true }).waitFor();
        await review.getByText('Now: 48 · After: 288', { exact: true }).waitFor();
        await review.getByRole('button', { name: 'Confirm schedule change', exact: true }).waitFor();
        await T.press('Cancel', review);
        await review.waitFor({ state: 'detached' });
        await T.eventually(async () => await select().inputValue() === '30', 'Cancel restores the shown interval');
      } finally {
        page.off('request', onCancelRequest);
      }
      assert.deepEqual(cancelWrites, [], 'Cancel writes nothing');
      assert.equal(stored(), '30', 'the stored interval is unchanged after Cancel');
      // AC3: one confirmation writes the change once.
      await confirmInterval('5');
      await T.toast('5 minutes').waitFor();
      await T.eventually(() => T.db("select interval_minutes from schedules s join nodes n on n.id=s.node_id where n.name='VM1'") === '5', 'the 5-minute interval is stored before the page is reloaded');
      await page.reload();
      await T.heading('Schedules').waitFor();
      assert.equal(await T.row('VM1').locator('select').inputValue(), '5', 'the 5-minute minimum persists after reload');
      rowText = await usageRow().innerText();
      assert.ok(matchesEstimate(rowText, await estimates(5)), `5-minute estimate matches its fixture: ${rowText}`);
      // The confirmation waits for its own write, so reloading never sends the next change with a stale version (412).
      await confirmInterval('30');
      await T.eventually(() => T.db("select interval_minutes from schedules s join nodes n on n.id=s.node_id where n.name='VM1'") === '30', 'the 30-minute interval is stored before the page is reloaded');
      await page.reload();
      await T.heading('Schedules').waitFor();
      await confirmInterval('60');
      await T.toast('hour').waitFor();
      await T.eventually(() => T.db("select interval_minutes from schedules s join nodes n on n.id=s.node_id where n.name='VM1'") === '60', 'the 60-minute interval is stored before the page is reloaded');
      await page.reload();
      await T.heading('Schedules').waitFor();
      assert.equal(await T.row('VM1').locator('select').inputValue(), '60', 'the interval is stored on the center');
      assert.equal(T.db("select interval_minutes from schedules s join nodes n on n.id=s.node_id where n.name='VM1'"), '60');
      assert.deepEqual(savedIntervals, ['5', '30', '60'], 'confirmed changes were written one at a time, in order');
      await T.press('Spread out evenly');
      await T.toast('Start times spread out').waitFor();
      assert.ok(Number(T.db('select count(distinct offset_minutes) from schedules')) > 1, 'staggering gives different start minutes');
      await T.settled(); // the spread-out request redraws the page; type only after that has settled
      await T.fillAndLeave('Pause from', '23:00');
      await T.fillAndLeave('Pause until', '05:00');
      await T.toast('Saved').waitFor();
      assert.equal(T.db("select value #>> '{}' from settings where key='quietStart'"), '23:00');
      // A half-typed pause window is not saved: both ends or neither.
      await T.fillAndLeave('Pause until', '');
      await T.settled();
      assert.equal(T.db("select value #>> '{}' from settings where key='quietEnd'"), '05:00', 'one empty end changes nothing');
    },

    // Start minute, the Active switch, the overlap rule and the concurrency limit, per node.
    async perNodeControls() {
      await T.open('#/schedules', 'Schedules');
      await T.settled();
      const row = T.row('VM2');
      const offset = row.getByRole('spinbutton').first();
      await offset.fill('7');
      await offset.blur();
      await T.toast('starts at minute 7').waitFor();
      assert.equal(await T.dialog('Review schedule change for VM2').count(), 0, 'changing only the start minute opens no review');
      assert.equal(T.db("select offset_minutes from schedules s join nodes n on n.id=s.node_id where n.name='VM2'"), '7');
      await T.settled();
      await T.row('VM2').locator('.switch').click();
      await T.toast('paused').waitFor();
      await T.settled();
      await T.eventually(async () => await T.row('VM2').getByRole('button', { name: 'Run now' }).isDisabled(), 'a paused node cannot run now');
      await T.row('VM2').locator('.switch').click();
      await T.toast('resumed').waitFor();
      await T.settled();
      await T.press('Run now', T.row('VM3'));
      await T.dialog('Running speed test').waitFor();
      await T.dismiss();
      const rule = page.locator('.setting').filter({ hasText: 'Keep tests from overlapping' }).locator('.switch');
      await rule.click();
      await T.toast('Tests may overlap').waitFor();
      await T.settled();
      await T.choose(page.locator('.setting').filter({ hasText: 'Maximum tests at the same time' }).locator('select'), '3');
      await T.settled();
      await T.eventually(() => T.db("select value #>> '{}' from settings where key='maxConcurrent'") === '3', 'the concurrency limit is stored')
      await page.locator('.setting').filter({ hasText: 'Keep tests from overlapping' }).locator('.switch').click();
      await T.toast('spread out').waitFor();
      await T.see('Coming up');
      await T.see('Data used by tests');
    },
  };
}
