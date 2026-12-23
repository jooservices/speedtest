export function notificationsSettings({ T, page, assert, receiver, setting }) {
  return {
    // Secrets are write-only and stored encrypted.
    async notificationSecrets() {
      let templateReads = 0;
      const countTemplateRead = response => {
        if (response.request().method() === 'GET' && response.url().includes('/api/notifications/templates/')) templateReads++;
      };
      page.on('response', countTemplateRead);
      try {
        await T.open('#/settings', 'Settings');
        await T.tab('Notifications');
        await T.settled();
        assert.equal(templateReads, 0, 'opening the notification catalog does not fetch every template');
        await T.fillAndLeave('URL for Webhook', 'https://hooks.example.com/e2e-secret-path');
        await T.toast('Saved').waitFor();
        await T.settled();
        await T.fillAndLeave('Address for Email', 'ops@example.com');
        await T.settled();
        await page.getByLabel('Enable Email').check({ force: true });
        await T.settled();
        assert.equal(templateReads, 0, 'saving channel settings does not refetch event templates');
        await T.eventually(async () => (await T.api('/api/settings')).text.includes('"configured":true'), 'the read model says a secret is configured');
        const read = (await T.api('/api/settings')).text;
        assert.ok(!read.includes('e2e-secret-path'), 'secrets are never returned');
        assert.ok(Number(T.db('select count(*) from settings where secret_ciphertext is not null')) >= 1, 'the secret is stored encrypted');
      } catch (error) {
        await T.evidence?.captureFailure(page);
        throw error;
      } finally {
        await T.evidence?.cleanup(async () => { page.off('response', countTemplateRead); });
      }
    },

    // The center sends a test message and the owner sees the outcome; an unset channel is refused in plain words.
    async notificationTest() {
      await T.open('#/settings', 'Settings');
      await T.tab('Notifications');
      await T.fillAndLeave('URL for Webhook', receiver.url);
      await T.toast('Saved').waitFor();
      await T.settled();
      await page.getByLabel('Enable Webhook').check({ force: true });
      await T.eventually(async () => {
        const settings = (await T.api('/api/settings')).body.data;
        return settings.notify.webhook.on && settings.notify.webhook.configured;
      }, 'the webhook is enabled and configured');
      await T.press('Send a test', setting('Webhook'));
      await T.toast('Test message sent to Webhook').waitFor({ timeout: 30000 });
      assert.ok(receiver.bodies.length >= 1, 'the receiver got the message');
      assert.ok(!JSON.stringify(receiver.bodies[0]).includes('secret'), 'no secret in the message');
      await T.press('Send a test', setting('Telegram'));
      await T.toast('Telegram is not set up yet').waitFor();
      T.expectRefusal(422);
			const telegramBefore = (await T.api('/api/settings')).body.data.notify.telegram;
			assert.equal(telegramBefore.on, false, 'Telegram starts disabled for this E2E scenario');
			assert.equal(telegramBefore.configured, false, 'Telegram starts without a saved token');
			let intercept, testID;
			try {
				await T.fillAndLeave('Chat ID for Telegram', '-1001234567890');
				await T.eventually(async () => (await T.api('/api/settings')).body.data.notify.telegram.to === '-1001234567890', 'Telegram chat ID is saved');
				await T.fillAndLeave('Bot token for Telegram', 'test-only-bot-token');
				await T.eventually(async () => (await T.api('/api/settings')).body.data.notify.telegram.configured, 'Telegram test token is saved');
				await page.getByLabel('Enable Telegram').check({ force: true });
				await T.eventually(async () => {
					const channel = (await T.api('/api/settings')).body.data.notify.telegram;
					return channel.on && channel.configured && channel.to === '-1001234567890' ? true : channel;
				}, 'Telegram test channel is enabled');
				intercept = async route => {
					const response = await route.fetch();
					const body = await response.json();
					assert.match(body.data.id, /^[0-9a-f-]{36}$/i);
					testID = body.data.id;
					T.db(`UPDATE notification_deliveries SET status='uncertain',error='shared notification delivery outcome uncertain' WHERE id='${body.data.id}'`);
					await route.fulfill({ response });
				};
				await page.route('**/api/notifications/test/telegram', intercept);
				await T.press('Send a test', setting('Telegram'));
				await T.toast('Test outcome uncertain. Check Delivery history before retrying.').waitFor();
				assert.equal(T.db(`SELECT status FROM notification_deliveries WHERE id='${testID}'`), 'uncertain', 'the real center stores the uncertain result');
			} catch (error) {
				await T.evidence?.captureFailure(page);
				throw error;
			} finally {
				await T.evidence?.cleanup(async () => {
					if (intercept) await page.unroute('**/api/notifications/test/telegram', intercept);
					await page.getByLabel('Enable Telegram').uncheck({ force: true });
					await T.eventually(async () => !(await T.api('/api/settings')).body.data.notify.telegram.on, 'Telegram test channel is disabled');
					await T.fillAndLeave('Chat ID for Telegram', '');
					await T.eventually(async () => (await T.api('/api/settings')).body.data.notify.telegram.to === '', 'Telegram test chat ID is cleared');
					T.db("DELETE FROM settings WHERE key='notify.telegram.secret'");
					await page.reload();
				});
			}
    },

    // Event catalog: edit, preview, deliver, and reset the exact event template.
    async notificationEventCatalog() {
      await T.open('#/settings', 'Settings');
      await T.tab('Notifications');
      console.log(`PHASE SC-SET-09 webhook-config t=${Date.now()}`);
      // Each save redraws the page before its toast appears, so waiting for this save's own toast (toasts cleared first) means no redraw is pending.
      await T.clearToasts();
      await T.fillAndLeave('URL for Webhook', receiver.url);
      await T.toast('Saved').waitFor();
      await T.clearToasts();
      await page.getByLabel('Enable Webhook').check({ force: true });
      await T.toast('Saved').waitFor();
      await T.eventually(async () => (await T.api('/api/settings')).body.data.notify.webhook.on, 'the webhook channel is stored as enabled');
      console.log(`PHASE SC-SET-09 quality-threshold t=${Date.now()}`);
      await T.see('Events and message templates');
      const quality = page.locator('[data-event-key="quality.ping_high"]');
      await quality.waitFor();
      await quality.locator('details > summary').click();
      const consecutive = quality.getByLabel('Threshold for tests for Ping above limit');
      await consecutive.fill('3');
      await T.press('Save event settings', quality);
      await T.toast('Event settings saved').waitFor();
      assert.equal(T.db("select thresholds->>'for_tests' from notification_event_settings where event_key='quality.ping_high'"), '3', 'quality alerts expose a configurable integer streak');
      await consecutive.fill('2');
      await T.press('Save event settings', quality);
      await T.toast('Event settings saved').waitFor();

      console.log(`PHASE SC-SET-09 template-load t=${Date.now()}`);
      const card = page.locator('[data-event-key="test.success"]');
      await card.waitFor();
      const editor = card.locator('textarea');
      await editor.waitFor();
      assert.equal(await editor.isDisabled(), true, 'template content is loaded on request');
      await T.press('Load', card);
      await T.eventually(async () => (await editor.inputValue()).includes('{node}'), 'the default template loads');
      const original = await editor.inputValue();
      assert.ok(original.includes('{node}'), 'the default template loads');
      console.log(`PHASE SC-SET-09 route-save t=${Date.now()}`);
      await card.locator('details > summary').click();
      await card.getByLabel('Route Test success to webhook').check({ force: true });
      await T.press('Save event settings', card);
      await T.toast('Event settings saved').waitFor();
      assert.equal(T.db("select enabled::text from notification_event_settings where event_key='test.success'"), 'true', 'saving channels preserves the event default');
      console.log(`PHASE SC-SET-09 template-edit-preview-save t=${Date.now()}`);
      await card.getByLabel('Template channel for Test success').selectOption('webhook');
      await T.eventually(async () => (await editor.inputValue()).includes('{node}'), 'the webhook template loads');
      await editor.fill('{"event":"{event}","text":"E2E preview for {node} download {download}"}');
      await T.eventually(async () => (await card.locator('pre').innerText()) === '{"event":"Test success","text":"E2E preview for Viettel Fast 50 download 180 Mbps"}', 'the live preview exactly renders sample data');
      await T.press('Save template', card);
      await T.toast('Template saved').waitFor();
      assert.ok(T.db("select body from notification_templates where event_key='test.success' and channel='webhook'").includes('E2E preview'), 'custom webhook template is stored');
      console.log(`PHASE SC-SET-09 send-test t=${Date.now()}`);
      const deliveredBefore = receiver.bodies.length;
      await T.press('Send test', card);
      await T.eventually(() => {
        const state = T.db("select d.status||':'||d.attempts||':'||coalesce(d.error,'') from notification_deliveries d join alert_events e on e.id=d.event_id where e.event_key='test.success' and e.detail='Template test' and d.channel='webhook' order by d.created_at desc limit 1");
        if (state.startsWith('failed:')) throw new Error('template test delivery failed: ' + state);
        return state.startsWith('sent:') ? true : state || 'no template test delivery';
      }, 'the template test delivery reaches the configured webhook', 30000);
      await T.toast('Test message delivered').waitFor({ timeout: 30000 });
      await T.eventually(() => receiver.bodies.slice(deliveredBefore).some(body => body.text === 'E2E preview for Viettel Fast 50 download 180 Mbps'), 'the configured webhook receives the exact edited event template');
      console.log(`PHASE SC-SET-09 activity t=${Date.now()}`);
      const activity = await T.api('/api/alerts/events?state=all');
      const sampleEvent = activity.body.data.find(event => event.title === 'Test success');
      assert.ok(sampleEvent, 'the template test is recorded in alert activity');
      assert.equal(sampleEvent.nodeId, null, 'system template tests have no node relationship');
      console.log(`PHASE SC-SET-09 reset t=${Date.now()}`);
      await T.press('Reset to default', card);
      await T.toast('Template reset').waitFor();
      assert.equal(Number(T.db("select count(*) from notification_templates where event_key='test.success' and channel='webhook'")), 0, 'reset removes the override');
      console.log(`PHASE SC-SET-09 unroute t=${Date.now()}`);
      await card.getByLabel('Route Test success to webhook').uncheck({ force: true });
      await T.press('Save event settings', card);
      await T.toast('Event settings saved').waitFor();
      console.log(`PHASE SC-SET-09 global-toggle t=${Date.now()}`);
      const globalToggle = card.getByRole('checkbox', { name: 'Enable Test success', exact: true });
      await globalToggle.evaluate(input => input.scrollIntoView({ block: 'center' }));
      assert.equal(await globalToggle.isChecked(), true, 'test success is enabled by default');
      // 'Saved' also matches 'Event settings saved', so clear the toasts before each toggle and wait for that toggle's own toast.
      await T.clearToasts();
      await globalToggle.uncheck();
      await T.toast('Saved').waitFor();
      await T.eventually(() => T.db("select enabled::text from notification_event_settings where event_key='test.success'") === 'false', 'event toggle is stored');
      await T.clearToasts();
      await globalToggle.check();
      await T.toast('Saved').waitFor();
      await T.eventually(() => T.db("select enabled::text from notification_event_settings where event_key='test.success'") === 'true', 'event toggle is restored');
      console.log(`PHASE SC-SET-09 node-toggle t=${Date.now()}`);
      // The page keeps the per-node toggle disabled while it loads the stored value, and a disabled box ignores a click.
      const nodeToggle = card.getByLabel('Enable Test success for VM1');
      await nodeToggle.waitFor();
      await T.eventually(() => nodeToggle.isEnabled(), 'the per-node setting has loaded');
      await T.clearToasts();
      await nodeToggle.uncheck({ force: true });
      await T.toast('Saved').waitFor();
      await T.eventually(() => T.db("select ns.enabled::text from notification_event_node_settings ns join nodes n on n.id=ns.node_id where ns.event_key='test.success' and n.name='VM1'") === 'false', 'per-node event setting is stored');
      console.log(`PHASE SC-SET-09 reload t=${Date.now()}`);
      // Reload while the per-node setting is disabled, so the reloaded UI proves the stored state.
      await page.reload();
      await T.tab('Notifications');
      await card.waitFor();
      await card.locator('details > summary').click();
      await nodeToggle.waitFor();
      await T.eventually(() => nodeToggle.isEnabled(), 'the per-node setting has loaded after reload');
      console.log(`PHASE SC-SET-09 reload-checks t=${Date.now()}`);
      assert.equal(await nodeToggle.isChecked(), false, 'the disabled per-node setting survives a reload');
      assert.equal(T.db("select ns.enabled::text from notification_event_node_settings ns join nodes n on n.id=ns.node_id where ns.event_key='test.success' and n.name='VM1'"), 'false', 'the reload did not rewrite the per-node setting');
      await T.clearToasts();
      await nodeToggle.check({ force: true });
      await T.toast('Saved').waitFor();
      await T.eventually(() => T.db("select ns.enabled::text from notification_event_node_settings ns join nodes n on n.id=ns.node_id where ns.event_key='test.success' and n.name='VM1'") === 'true', 'per-node event setting can be restored');
    },

    // Quiet hours for messages: both ends or neither; the critical exemption; stored with the owner's time zone.
    async notificationQuietHours() {
      await T.open('#/settings', 'Settings');
      await T.tab('Notifications');
      // Migrations seed the normal quiet window, so clear it before testing an incomplete edit.
      await T.clearToasts();
      await T.fillAndLeave('Hold messages from', '');
      await T.fillAndLeave('Hold messages until', '');
      await T.toast('Saved').waitFor();
      await T.eventually(() => T.db("select value #>> '{}' from settings where key='notifyQuietStart'") === '' &&
        T.db("select value #>> '{}' from settings where key='notifyQuietEnd'") === '', 'the old quiet window is cleared');
      await T.settled();
      await T.fillAndLeave('Hold messages from', '22:00');
      await T.settled();
      assert.notEqual(T.db("select value #>> '{}' from settings where key='notifyQuietStart'"), '22:00', 'a half-typed window is not saved');
      await T.clearToasts();
      await T.fillAndLeave('Hold messages until', '07:00');
      await T.toast('Saved').waitFor();
      await T.eventually(() => T.db("select value #>> '{}' from settings where key='notifyQuietStart'") === '22:00', 'the quiet window is stored');
      assert.equal(T.db("select value #>> '{}' from settings where key='notifyQuietEnd'"), '07:00');
      assert.ok(T.db("select value #>> '{}' from settings where key='notifyQuietTimezone'").length > 2, 'the owner time zone is stored with it');
      await page.getByLabel('Critical alerts are still delivered').uncheck();
      await T.eventually(() => T.db("select value #>> '{}' from settings where key='notifyQuietCritical'") === 'false', 'the critical exemption is stored');
      await page.reload();
      await T.tab('Notifications');
      assert.equal(await page.getByLabel('Hold messages from').inputValue(), '22:00', 'the window survives a reload');
      // Put the migration defaults back: quiet hours enabled, critical alerts delivered.
      await T.fillAndLeave('Hold messages from', '23:00'); await T.settled();
      await T.fillAndLeave('Hold messages until', '07:00'); await T.settled();
      await page.getByLabel('Critical alerts are still delivered').check(); await T.settled();
    },
  };
}
