async function checkLocationSettingsLayout(T) {
	const { page, assert } = T;
	const originalTheme = await page.evaluate(() => document.documentElement.getAttribute('data-theme') || 'dark');
	const originalViewport = page.viewportSize();
	if (process.env.E2E_SHOTS) {
		await page.waitForFunction(() => document.querySelectorAll('.toast').length === 0, null, { timeout: 10000 });
	}
	try {
		for (const theme of ['dark', 'light']) {
			for (const width of [390, 768, 1440]) {
				await page.setViewportSize({ width, height: 900 });
				if (width <= 900) {
					await page.locator('#sidebar').evaluate(sidebar => sidebar.classList.remove('open'));
					await page.waitForFunction(() => document.getElementById('sidebar').getBoundingClientRect().right <= 1);
				}
				await page.evaluate(t => document.documentElement.setAttribute('data-theme', t), theme);
				await page.evaluate(() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done))));
				const overflow = await page.evaluate(() => {
					const sidebar = document.getElementById('sidebar').getBoundingClientRect();
					const sidebarStyle = getComputedStyle(document.getElementById('sidebar'));
					const wide = [...document.querySelectorAll('.content *')].filter(el => {
						const box = el.getBoundingClientRect();
						return box.width && box.right > document.documentElement.clientWidth + 1 && !el.closest('.tabs, .seg, pre');
					}).slice(0, 3).map(el => el.tagName + '.' + el.className);
					return { page: document.documentElement.scrollWidth - document.documentElement.clientWidth, sidebarRight: sidebar.right,
						sidebarClass: document.getElementById('sidebar').className, transform: sidebarStyle.transform, innerWidth, clientWidth: document.documentElement.clientWidth,
						mobile: matchMedia('(max-width: 900px)').matches, wide };
				});
				assert.ok(overflow.page <= 1, `Location settings overflow by ${overflow.page}px at ${width}px (${theme})`);
				assert.ok(width > 900 || overflow.sidebarRight <= 1, `Location settings menu covers the page at ${width}px (${theme}): ${JSON.stringify(overflow)}`);
				assert.deepEqual(overflow.wide, [], `Location settings elements overflow at ${width}px (${theme}): ${overflow.wide.join(', ')}`);
				if (process.env.E2E_SHOTS) {
					await T.evidence?.captureOptional(page);
				}
			}
		}
	} catch (error) {
		await T.evidence?.captureFailure(page);
		throw error;
	} finally {
		await T.evidence?.cleanup(async () => {
			await page.setViewportSize(originalViewport);
			await page.evaluate(t => document.documentElement.setAttribute('data-theme', t), originalTheme);
		});
	}
}

export function locationSettings({ T, page, assert, setting }) {
  return {
    // The speed-test tab offers only the supported engines and keeps its choice; retired settings stay gone; the licence key is write-only.
    async engineAndLocation() {
      const retired = ['geoProvider', 'geoFallback', 'defaultThreads', 'serverMode'];
      const before = (await T.api('/api/settings')).body.data;
      assert.deepEqual(retired.filter(key => Object.hasOwn(before, key)), [], 'the settings API no longer returns retired settings');
      const priorEngine = before.engine;
      assert.ok(['ookla', 'librespeed'].includes(priorEngine), 'the stored engine is a supported choice');
      await T.open('#/settings', 'Settings');
      await T.tab('Speed test');
      assert.equal(await setting('Parallel connections').count(), 0, 'the parallel connections control is retired');
      assert.equal(await setting('Server choice').count(), 0, 'the server choice control is retired');
      const engine = setting('Speed test program').locator('select');
      assert.deepEqual(await engine.locator('option').evaluateAll(options => options.map(o => o.value)), ['ookla', 'librespeed'], 'only the supported engines are offered');
      assert.equal(await engine.inputValue(), priorEngine, 'the stored engine is selected');
      await T.choose(engine, 'librespeed');
      await T.eventually(async () => (await T.api('/api/settings')).body.data.engine === 'librespeed', 'the default engine is stored');
      await T.tab('Location');
      await T.see('Provider budgets');
      await setting('Provider budgets').getByText('IPinfo Lite', { exact: true }).waitFor();
		await page.locator('#sidebar').evaluate(sidebar => sidebar.classList.add('open'));
		await checkLocationSettingsLayout(T);
      const providers = await T.api('/api/ip/providers');
      assert.ok(Array.isArray(providers.body.data) && providers.body.data.some(p => p.name === 'ipwho' && Number.isInteger(p.requestsToday)), 'provider switches and persisted usage are visible');
      assert.ok(!providers.text.toLowerCase().includes('token'), 'provider status never returns a credential');
      await T.fillAndLeave('MaxMind license key', 'e2e-licence-key-123');
      await T.settled();
      await setting('Update the database weekly').locator('.switch').click();
      await T.settled();
      const read = (await T.api('/api/settings')).text;
      assert.ok(!read.includes('e2e-licence-key-123'), 'the licence key is never returned');
      await page.reload();
      await T.tab('Speed test');
      assert.equal(await setting('Speed test program').locator('select').inputValue(), 'librespeed', 'the default engine survives a reload');
      assert.equal(await setting('Parallel connections').count(), 0, 'parallel connections stay retired after a reload');
      assert.equal(await setting('Server choice').count(), 0, 'server choice stays retired after a reload');
      const after = (await T.api('/api/settings')).body.data;
      assert.deepEqual(retired.filter(key => Object.hasOwn(after, key)), [], 'saving does not bring back retired settings');
      await T.choose(setting('Speed test program').locator('select'), priorEngine);
      await T.eventually(async () => (await T.api('/api/settings')).body.data.engine === priorEngine, 'the prior default engine is restored');
    },
  };
}
