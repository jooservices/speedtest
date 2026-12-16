import { vi } from '../../lib/vi.mjs';

const VM4 = '10000000-0000-4000-8000-000000000004';

// Strings of the owner's own data (node names, labels, plans, ISPs): they are never translated.
function strings(value, into = new Set()) {
  if (typeof value === 'string') into.add(value);
  else if (value && typeof value === 'object') Object.values(value).forEach(item => strings(item, into));
  return into;
}

export function i18nSuite(T) {
  const { page, assert } = T;
  return {
    // With Vietnamese saved, every page and every settings tab has no visible English left.
    async noEnglishLeft() {
      await T.inVietnamese(async () => {
        const owner = new Set();
        // Alert events keep the English text the center wrote when they happened, so their titles and details are data like node names.
        for (const path of ['/api/nodes', '/api/isps', '/api/alerts/events?state=all']) strings((await T.api(path)).body).forEach(item => owner.add(item));
        await T.eachPage('vi', async label => {
          const left = await T.leftOverEnglish([...owner].filter(item => item.length > 1));
          assert.deepEqual(left, [], `${label}: English is left on the page`);
          await T.expectNoLoadError();
        });
      });
    },

    // axe finds nothing on any page or settings tab, with the dashboard in English and then in Vietnamese.
    async axeInBothLanguages() {
      const check = language => T.eachPage(language, async label => assert.deepEqual(await T.axeViolations(), [], `${label}: axe WCAG 2.2 AA violations`));
      await check('en');
      await T.inVietnamese(() => check('vi'));
    },

    // A node whose name and label are English words that the dictionary knows stays exactly as the owner typed it, on the page and in the center.
    async ownerDataUnchanged() {
      const name = 'Dashboard Results', label = 'Settings Alerts';
      for (const word of ['Dashboard', 'Results', 'Settings', 'Alerts']) assert.notEqual(vi(word), word, `${word} must have a Vietnamese entry for this check to mean anything`);
      const original = T.db(`SELECT name || '|' || label FROM nodes WHERE id='${VM4}'`).split('|');
      const before = (await T.api('/api/nodes')).body.data.find(node => node.id === VM4);
      T.db(`UPDATE nodes SET name='${name}', label='${label}' WHERE id='${VM4}'`);
      try {
        const stored = (await T.api('/api/nodes')).body.data.find(node => node.id === VM4);
        assert.deepEqual([stored.name, stored.label], [name, label]);
        await T.inVietnamese(async () => {
          for (const [hash, title] of [['#/nodes', vi('Nodes')], ['#/', vi('Dashboard')], ['#/history', vi('Results')], ['#/schedules', vi('Schedules')]]) {
            await T.open(hash, title);
            await T.settled();
            assert.ok(await page.getByText(name, { exact: false }).first().isVisible(), `${hash}: the node name stays in English`);
          }
          await T.open('#/nodes', vi('Nodes'));
          await T.settled();
          assert.ok(await page.getByText(label, { exact: false }).first().isVisible(), 'the node label stays in English');
          const shown = (await T.api('/api/nodes')).body.data.find(node => node.id === VM4);
          assert.deepEqual([shown.name, shown.label], [name, label], 'the center still holds the owner text');
          assert.equal(T.db(`SELECT name || '|' || label FROM nodes WHERE id='${VM4}'`), `${name}|${label}`);
        });
      } finally {
        T.db(`UPDATE nodes SET name='${original[0]}', label='${original[1]}' WHERE id='${VM4}'`);
      }
      const after = (await T.api('/api/nodes')).body.data.find(node => node.id === VM4);
      assert.deepEqual(after, before, 'the node is back as it was');
    },
  };
}
