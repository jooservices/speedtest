// Steps: the smallest user actions and checks. Everything above (suites, scenarios) is built from these, so a UI
// change is fixed in one place.
import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { join } from 'node:path';
import { vi, viEntries } from '../../lib/vi.mjs';

export const OWNER = { email: 'jooservices@gmail.com', password: 'password' };

// The node whose detail page the traversal opens; its name is owner data, so it reads the same in both languages.
export const SEEDED_NODE = { id: '10000000-0000-4000-8000-000000000001', name: 'VM1' };

// Every page of the dashboard, with the node detail tabs and the settings tabs: [hash, English title, tab].
// Node detail is its own page (app.js routes nodes/<id> to nodeDetail), so a defect confined to it has to be
// reachable here or "every page" is not what the traversal checks.
export const PAGES = [['#/', 'Dashboard'], ['#/nodes', 'Nodes'],
  ...['Overview', 'Settings'].map(tab => [`#/nodes/${SEEDED_NODE.id}`, SEEDED_NODE.name, tab]),
  ['#/history', 'Results'], ['#/stats', 'Statistics'], ['#/network', 'IP & location'], ['#/isps', 'ISPs'], ['#/schedules', 'Schedules'], ['#/alerts', 'Alerts'],
  ...['General', 'Speed test', 'Location', 'Notifications', 'Data', 'Bandwidth', 'Access', 'Activity log', 'Delivery history'].map(tab => ['#/settings', 'Settings', tab])];

// Names and words that are owner data, proper nouns or units: they stay as they are in Vietnamese, so a check for left-over English skips them.
export const ENGLISH_ALLOWED = ['Speedtest', 'Ookla', 'LibreSpeed', 'Telegram', 'Slack', 'Webhook', 'Mbps', 'Gbps', 'Kbps', 'ms', 'KB', 'MB', 'GB', 'TB', 'UTC'];

export function coreSteps(ctx) {
  const { page, stack, query, problems } = ctx;
  const T = {
    page,
    assert,
    url: hash => `${stack.browserOrigin}/${hash}`,
    heading: name => page.getByRole('heading', { name, level: 1 }),
    bandwidthCard: (language = 'en') => page.locator('section.card').filter({ has: page.getByRole('heading', { name: language === 'vi' ? vi('Bandwidth') : 'Bandwidth', exact: true }) }),
    bandwidthBucketDate: (language = 'en') => T.bandwidthCard(language).locator('table').last().locator('tbody tr').first().locator('td').first().innerText(),
    bandwidthRangeNumber: (language = 'en') => T.bandwidthCard(language).locator('.stat-value').first().innerText(),
    toast: text => page.locator('#toasts').getByText(text).first(),
    // The selector is labelled in the language of the page.
    languageSelector: () => page.getByLabel(new RegExp(`^(Language|${vi('Language')})$`)),
    savedLanguage: () => query(stack.db, "select value->>'language' from settings where key='display'"),
    async chooseLanguage(language) { await T.choose(T.languageSelector(), language); },
    async reloadSettings(language = 'en') { await page.reload(); await T.heading(language === 'vi' ? vi('Settings') : 'Settings').waitFor(); },
    async documentLanguage() { return page.locator('html').getAttribute('lang'); },
    async failNextLanguageSave(language) {
      let refused = false;
      await page.route('**/api/settings', async route => {
        const request = route.request();
        if (!refused && request.method() === 'PUT' && request.postDataJSON().language === language) {
          refused = true;
          await route.fulfill({ status: 500, contentType: 'application/problem+json', body: JSON.stringify({
            type: 'about:blank', title: 'Temporary failure', status: 500, detail: 'Retry the settings save.'
          }) });
          return;
        }
        await route.continue();
      });
    },
    async allowLanguageSaves() { await page.unroute('**/api/settings'); },

    // ---- navigation and session ----
    async open(hash, title) {
      await page.goto(T.url(hash));
      await T.heading(title).waitFor({ timeout: 45000 }); // a loaded machine can take far longer than 15 s to draw a page
    },
    async signIn(email = OWNER.email, password = OWNER.password) {
      await page.goto(T.url('#/signin'));
      await page.getByLabel('Email').fill(email);
      await page.getByLabel('Password').fill(password);
      await page.getByRole('button', { name: 'Sign in' }).click();
    },
    async signOut() { await page.getByRole('button', { name: 'Sign out' }).click(); await T.heading('Sign in').waitFor(); },

    // ---- languages and pages ----
    // Runs a check with the interface in Vietnamese: the language is chosen in Settings, stored and read back after a reload.
    // The language is set back to English (in the database and on the page) even when the check fails.
    async inVietnamese(check) {
      try {
        await T.open('#/settings', 'Settings');
        await T.tab('General');
        await T.chooseLanguage('vi');
        await T.eventually(() => T.savedLanguage() === 'vi', 'Vietnamese language is stored');
        await T.reloadSettings('vi');
        assert.equal(await T.documentLanguage(), 'vi', 'the document language follows the saved setting');
        await check();
      } finally {
        T.db(`UPDATE settings SET value = jsonb_set(value, '{language}', '"en"') WHERE key='display'`);
        await page.reload();
        await T.settled();
      }
    },
    // Visits every page, and every settings tab, in the given language and calls visit(label) once the page is drawn.
    async eachPage(language, visit) {
      const word = text => language === 'vi' ? vi(text) : text;
      for (const [hash, title, tab] of PAGES) {
        await T.open(hash, word(title));
        if (tab) await T.tab(word(tab));
        await T.settled();
        await visit(`${title}${tab ? ' / ' + tab : ''} (${language})`);
      }
    },
    // The WCAG 2.2 A and AA violations axe finds on the page that is open.
    async axeViolations() {
      await page.addScriptTag({ url: new URL('/__e2e_axe.js', page.url()).href });
      return page.evaluate(async () => {
        const result = await window.axe.run(document, { runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa'] } });
        return result.violations.map(rule => ({ id: rule.id, help: rule.help, targets: rule.nodes.map(node => ({ target: node.target, summary: node.failureSummary })) }));
      });
    },
    // The visible texts, aria-labels, titles and placeholders of the page that still read as English: each one is, or contains, an English text
    // that has a different Vietnamese entry in the dictionary. A text is cut at the owner data (names the owner typed, fetched from the center)
    // and at ENGLISH_ALLOWED before it is compared; single words must match the whole text, longer phrases may sit inside a longer text, and a phrase with {placeholders} needs two literal words to count.
    async leftOverEnglish(ownerData = []) {
      const phrases = viEntries().filter(([english, vietnamese]) => english.trim() && english !== vietnamese).map(([english]) => english);
      return page.evaluate(({ phrases, allowed }) => {
        const escape = text => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
        // The same cut is applied to the dictionary phrases and to the candidate text. Cutting only one side made a
        // phrase that contains an allowed term (17 entries do, for example "Day (UTC)") impossible to match, so an
        // untranslated sentence of that shape was never reported.
        const cut = text => allowed.reduce((rest, item) => rest.split(item).join(' '), text).replace(/\s+/g, ' ').trim();
        const exact = new Set(), inside = [];
        for (const phrase of phrases) {
          const text = cut(phrase.trim().replace(/\s+/g, ' '));
          if (!text) continue;
          if (/\{[A-Za-z]/.test(text)) {
            if ((text.replace(/\{[^}]*\}/g, ' ').match(/[A-Za-z]{2,}/g) || []).length >= 2) exact.add(new RegExp('^' + escape(text).replace(/\\\{[A-Za-z][A-Za-z0-9_]*\\\}/g, '.+?') + '$'));
          } else if (text.includes(' ') && /[A-Za-z]{3}/.test(text)) {
            inside.push(text); exact.add(text);
          } else exact.add(text);
        }
        const english = raw => {
          const text = cut(raw);
          if (!text) return false;
          for (const item of exact) if (typeof item === 'string' ? item === text : item.test(text)) return true;
          return inside.some(item => text.includes(item));
        };
        const shown = element => element.checkVisibility({ visibilityProperty: true }) && !element.closest('.leaflet-container, script, style, noscript');
        const found = [];
        const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        for (let node = walker.nextNode(); node; node = walker.nextNode()) {
          const element = node.parentElement;
          if (element && node.textContent.trim() && shown(element) && english(node.textContent)) found.push(`text "${node.textContent.trim()}"`);
        }
        for (const element of document.body.querySelectorAll('[aria-label], [title], [placeholder]')) {
          if (!shown(element)) continue;
          for (const name of ['aria-label', 'title', 'placeholder']) {
            const value = element.getAttribute(name);
            if (value && english(value)) found.push(`${name} "${value}"`);
          }
        }
        return [...new Set(found)];
      }, { phrases, allowed: [...ownerData, ...ENGLISH_ALLOWED].filter(Boolean).sort((a, b) => b.length - a.length) });
    },

    // ---- waiting ----
    // Every request has finished and the page has redrawn twice: use before typing into a page that just reloaded data.
    async settled() {
      await page.waitForLoadState('networkidle');
      await page.evaluate(() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done))));
    },

    // ---- actions ----
    // Toasts stay on screen for seconds, so a toast of an earlier save with the same text would satisfy a wait for this save before it finished.
    // Clearing them before the click makes a toast seen after a press always the answer to that press.
    async clearToasts() { await page.evaluate(() => document.querySelectorAll('#toasts .toast').forEach(toast => toast.remove())); },
    async press(name, scope = page, options = {}) { await T.clearToasts(); await scope.getByRole('button', { name, ...options }).first().click(); },
    async tab(name) { await page.getByRole('tab', { name }).first().click(); },
    async fill(label, value, scope = page, exact = false) { await scope.getByLabel(label, { exact }).fill(value); },
    async fillAndLeave(label, value, scope = page) { const f = scope.getByLabel(label); await f.fill(value); await f.blur(); },
    async choose(select, value) { await select.selectOption(value); },
    selectWith: option => page.locator('select', { has: page.locator('option', { hasText: option }) }),
    row: text => page.getByRole('row').filter({ hasText: text }).first(),
    summaryRow: text => page.locator('.card').filter({ hasText: 'Summary by node' }).getByRole('row').filter({ hasText: text }).first(),
    dialog: name => page.getByRole('dialog', { name }),
    async dismiss() { await page.keyboard.press('Escape'); },
    async see(text, scope = page, timeout) { await scope.getByText(text).first().waitFor(timeout ? { timeout } : undefined); },
    async download(trigger) { return (await T.savedDownload(trigger)).toString('utf8'); },
    async downloadBytes(trigger) { return T.savedDownload(trigger); },
    // Saves what the page offers for download and returns its bytes. U.download revokes its object URL 500 ms after the
    // click, so the page is given 600 ms before the next step can navigate: the revoke callback then always runs and the
    // UI coverage run records it, whatever the speed of the machine.
    async savedDownload(trigger) {
      const [file] = await Promise.all([page.waitForEvent('download'), trigger()]);
      const directory = mkdtempSync(join(process.cwd(), '.tmp', 'e2e-download-'));
      const path = join(directory, file.suggestedFilename());
      try { await file.saveAs(path); return readFileSync(path); }
      finally { rmSync(directory, { recursive: true, force: true }); await page.waitForTimeout(600); }
    },

    // Polls a condition (a stored value, a file) for up to 20 seconds: for results that are saved a moment after the click. A passing check returns at once, so the long limit costs nothing; it only absorbs a slow or loaded machine.
    async eventually(check, message, timeout = 20000) {
      const end = Date.now() + timeout; let last;
      while (Date.now() < end) { last = await check(); if (last === true) return; await page.evaluate(() => new Promise(r => setTimeout(r, 150))); }
      throw new Error(`${message} (last value: ${JSON.stringify(last)})`);
    },

    // ---- checks ----
    async expectNoLoadError() {
      assert.equal(await page.getByText('Could not load data').count(), 0, 'the page reports a load error');
      assert.equal(await page.getByText('Something went wrong').count(), 0, 'the page failed to draw');
    },
    async expectCount(locator, expected, message) { assert.equal(await locator.count(), expected, message); },

    // ---- the center, for checking what was really stored ----
    db: sql => query(stack.db, sql),
    async api(path) { const res = await page.request.get(stack.browserOrigin + path); return { status: res.status(), body: res.status() < 300 && /json/.test(res.headers()['content-type'] || '') ? await res.json() : null, text: await res.text() }; },

    // The browser logs a refused request itself; where refusing is the expected outcome, drop that log line.
    expectRefusal(status) { for (let i = problems.length - 1; i >= 0; i--) if (new RegExp(`status of ${status}`).test(problems[i])) problems.splice(i, 1); },
  };
  return T;
}
