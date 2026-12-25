const replacementId = '71000000-0000-4000-8000-000000000226';

function seedReplacement(T) {
  // A node now reports only LibreSpeed. Leave the original primary, pin and history intact.
  T.db(`INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,installed_engines,server_id,last_seen_at,color_slot)
    VALUES ('${replacementId}','Engine change fixture',100,50,ARRAY['librespeed'],731,now(),8);
    INSERT INTO schedules(node_id,interval_minutes) VALUES ('${replacementId}',60);
    INSERT INTO engine_schedules(node_id,engine) VALUES ('${replacementId}','ookla');
    INSERT INTO results(id,node_id,ts,status,threads,error,engine,duration_seconds)
    VALUES ('${replacementId}','${replacementId}',now()-interval '1 day','failed',4,'old result','ookla',1);`);
}

function replacementSnapshot(T) {
  return JSON.parse(T.db(`SELECT json_build_object('primary',n.primary_engine,'pin',n.server_id,
    'schedules',(SELECT json_agg(json_build_array(e.engine,e.interval_minutes,e.enabled) ORDER BY e.engine)
                 FROM engine_schedules e WHERE e.node_id=n.id),
    'savedPin',(SELECT pinned_server_id FROM node_engine_servers WHERE node_id=n.id AND engine='ookla'),
    'history',(SELECT count(*) FROM results WHERE node_id=n.id AND engine='ookla' AND error='old result'))
    FROM nodes n WHERE n.id='${replacementId}'`));
}

async function checkReplacement(T) {
  const { page, assert } = T;
  const save = 'Save engine schedules';
  const dialog = T.dialog('Replace unavailable engine schedules?');
  const path = '/api/schedules/' + replacementId;
  const before = replacementSnapshot(T);
  assert.equal(before.history, 1);
  const writes = [];
  const onRequest = req => {
    if (new URL(req.url()).pathname === path && req.method() !== 'GET') writes.push(req.method());
  };
  page.on('request', onRequest);
  try {
    const review = T.dialog('Review schedule change for Engine change fixture');
    await T.press(save);
    await T.press('Cancel', dialog);
    await dialog.waitFor({ state: 'detached' });
    assert.deepEqual(writes, [], 'cancel must not submit the replacement');
    assert.equal(await review.count(), 0, 'cancelling the replacement opens no schedule review');
    assert.deepEqual(replacementSnapshot(T), before);

    // Accepting the replacement still previews it; cancelling that review writes nothing either.
    await T.press(save);
    await T.press(save, dialog);
    await review.waitFor();
    await review.getByText('Tests per continuous day', { exact: true }).first().waitFor();
    await T.press('Cancel', review);
    await review.waitFor({ state: 'detached' });
    assert.deepEqual(writes, [], 'cancelling the review must not submit the replacement');
    assert.deepEqual(replacementSnapshot(T), before);

    await T.press(save);
    await T.press(save, dialog);
    await review.waitFor();
    const [response] = await Promise.all([
      page.waitForResponse(res => res.request().method() === 'PUT' && new URL(res.url()).pathname === path),
      T.press('Confirm schedule change', review),
    ]);
    assert.equal(response.status(), 200);
    await T.toast('Engine schedules saved').waitFor();
    const saved = replacementSnapshot(T);
    assert.deepEqual(saved, { primary: 'librespeed', pin: null, schedules: [['librespeed', 75, true]], savedPin: 731, history: 1 });
    await page.reload();
    await T.heading(/Engine change fixture/).waitFor();
    await T.tab('Settings');
    await T.settled();
    assert.equal(await page.getByLabel('LibreSpeed interval', { exact: true }).inputValue(), '75');
    assert.equal(await page.getByRole('checkbox', { name: 'LibreSpeed enabled' }).isChecked(), true);
    assert.deepEqual(replacementSnapshot(T), saved);
    assert.deepEqual(writes, ['PUT']);
  } finally {
    page.off('request', onRequest);
  }
}

// Independent schedules and engine selection reuse the shared browser steps.
export function enginesSuite(T) {
  const { page, assert } = T;
  return {
    async enableSecondEngine() {
      const review = T.dialog('Review schedule change for VM1');
      const librespeed = () => T.db("select s.interval_minutes||':'||s.enabled from engine_schedules s join nodes n on n.id=s.node_id where n.name='VM1' and s.engine='librespeed'");
      // Each save previews first: Cancel writes nothing, then one confirmation writes once.
      const saveWithReview = async slots => {
        const path = '/api/schedules/' + T.db("select id from nodes where name='VM1'");
        const writes = [];
        const onRequest = req => { if (new URL(req.url()).pathname === path && req.method() !== 'GET') writes.push(req.method()); };
        page.on('request', onRequest);
        try {
          const before = librespeed();
          await T.press('Save engine schedules');
          await review.waitFor();
          await review.getByText('Tests per continuous day', { exact: true }).first().waitFor();
          if (slots) await review.getByText(slots, { exact: true }).waitFor();
          await T.press('Cancel', review);
          await review.waitFor({ state: 'detached' });
          assert.deepEqual(writes, [], 'Cancel writes nothing');
          assert.equal(librespeed(), before, 'the engine schedule is unchanged after Cancel');
          await T.press('Save engine schedules');
          await review.waitFor();
          const [response] = await Promise.all([
            page.waitForResponse(res => res.request().method() !== 'GET' && new URL(res.url()).pathname === path),
            T.press('Confirm schedule change', review),
          ]);
          assert.equal(response.status(), 200);
          await T.toast('Engine schedules saved').waitFor();
          assert.equal(writes.length, 1, 'one confirmation writes once');
        } finally {
          page.off('request', onRequest);
        }
      };
      // Seeded fleet nodes have no live agent process; set installed engines the way a heartbeat would.
      T.db("update nodes set installed_engines=ARRAY['ookla','librespeed']::text[] where name='VM1'");
      assert.equal(T.db("select array_to_string(installed_engines,',') from nodes where name='VM1'"), 'ookla,librespeed');
      // Reload so the SPA drops its cached GET /api/nodes from before the capability change.
      await page.reload();
      await T.open('#/nodes', 'Nodes');
      await T.settled();
      await T.row('VM1').click();
      await T.tab('Settings');
      await T.settled();
      await page.getByLabel('LibreSpeed interval', { exact: true }).waitFor();
      assert.equal(await page.getByLabel('LibreSpeed interval', { exact: true }).inputValue(), '60');
      await page.getByRole('checkbox', { name: 'LibreSpeed enabled' }).click();
      // Enabling an engine is reviewed.
      await saveWithReview(null);
      assert.equal(T.db("select s.interval_minutes||':'||s.enabled from engine_schedules s join nodes n on n.id=s.node_id where n.name='VM1' and s.engine='librespeed'"), '60:true');
      await page.reload();
      await T.heading(/VM1/).waitFor();
      await T.tab('Settings');
      await T.settled();
      await page.getByText('LibreSpeed', { exact: true }).scrollIntoViewIfNeeded();
      await page.getByLabel('LibreSpeed interval', { exact: true }).waitFor();
      assert.equal(await page.getByLabel('LibreSpeed interval', { exact: true }).inputValue(), '60', 'new engine schedule default survives reload');
      await T.fill('LibreSpeed interval', '90', page, true);
      await T.settled();
      // Changing an enabled interval is reviewed with exact test counts.
      await saveWithReview('Now: 24 · After: 16');
      assert.equal(T.db("select s.interval_minutes||':'||s.enabled from engine_schedules s join nodes n on n.id=s.node_id where n.name='VM1' and s.engine='librespeed'"), '90:true');
      await page.reload();
      await T.heading(/VM1/).waitFor();
      await T.tab('Settings');
      await T.settled();
      await page.getByLabel('LibreSpeed interval', { exact: true }).waitFor();
      assert.equal(await page.getByLabel('LibreSpeed interval', { exact: true }).inputValue(), '90');
      assert.equal(await page.getByRole('checkbox', { name: 'LibreSpeed enabled' }).isChecked(), true);
      await page.getByRole('checkbox', { name: 'LibreSpeed enabled' }).click();
      // Disabling an engine is reviewed.
      await saveWithReview(null);
      assert.equal(T.db("select s.enabled from engine_schedules s join nodes n on n.id=s.node_id where n.name='VM1' and s.engine='librespeed'"), 'f');
    },
    async selectEngine() {
      T.db("insert into ip_addresses(ip) values ('203.0.113.71') on conflict do nothing");
      T.db("insert into results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,threads,engine,ip,server,bytes_down,bytes_up,duration_seconds) select '71000000-0000-4000-8000-000000000071',id,now()-interval '1 minute','ok',9,3,4,4,'librespeed','203.0.113.71',jsonb_build_object('name','Libre fixture'),1000,500,1.5 from nodes where name='VM1'");
      for (const [hash, title, path] of [['#/', 'Dashboard', '/api/results'], ['#/history', 'Results', '/api/results'], ['#/stats', 'Statistics', '/api/stats/summary']]) {
        await T.open(hash, title);
        await T.settled();
        const response = page.waitForResponse(r => r.url().includes(path + '?') && new URL(r.url()).searchParams.get('engine') === 'librespeed');
        await T.choose(page.getByLabel('Engine', { exact: true }), 'librespeed');
        const filtered = await response;
        assert.equal(filtered.status(), 200);
        if (path === '/api/results') {
          const body = await filtered.json();
          assert.equal(body.data.length, 1, 'the second engine has one separate result');
          assert.equal(body.data[0].engine, 'librespeed');
          assert.equal(body.data[0].down, 9, 'the result does not contain an Ookla average');
        }
        await T.settled();
        await T.expectNoLoadError();
        assert.equal(await page.getByLabel('Engine', { exact: true }).inputValue(), 'librespeed');
        await T.choose(page.getByLabel('Engine', { exact: true }), '');
        await T.settled();
      }
      T.db("delete from results where id='71000000-0000-4000-8000-000000000071'");
    },
    async replaceUnavailableEngine() {
      seedReplacement(T);
      try {
        await page.reload();
        await T.open('#/nodes', 'Nodes');
        await T.settled();
        await T.row('Engine change fixture').click();
        await T.tab('Settings');
        await T.settled();
        await T.see('Not installed. Repair the agent installation, then wait for its heartbeat.');
        assert.equal(await page.getByLabel('Ookla interval', { exact: true }).count(), 0);
        await T.fill('LibreSpeed interval', '75', page, true);
        await page.getByRole('checkbox', { name: 'LibreSpeed enabled' }).click();
        await checkReplacement(T);
      } finally {
        await T.open('#/nodes', 'Nodes');
        T.db(`DELETE FROM nodes WHERE id='${replacementId}'`);
        await page.reload();
        await T.settled();
      }
    },
  };
}
