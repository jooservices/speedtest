import { createHmac } from 'node:crypto';
import { OWNER } from '../steps/core.mjs';
import { stage } from '../diagnostics.mjs';

// RFC 6238 code (SHA-1, 6 digits, 30 s) from the base32 key shown in Settings.
function authenticatorCode(secret, at = Date.now()) {
  const alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567';
  let bits = '';
  for (const ch of secret.replace(/[\s=]/g, '').toUpperCase()) bits += alphabet.indexOf(ch).toString(2).padStart(5, '0');
  const key = Buffer.from(bits.match(/.{8}/g).map(b => parseInt(b, 2)));
  const counter = Buffer.alloc(8); counter.writeBigUInt64BE(BigInt(Math.floor(at / 30000)));
  const mac = createHmac('sha1', key).update(counter).digest();
  const offset = mac[mac.length - 1] & 0x0f;
  return String((mac.readUInt32BE(offset) & 0x7fffffff) % 1_000_000).padStart(6, '0');
}

export function authSuite(T) {
  const { page, assert } = T;
  return {
    // Signing in: empty form, wrong password, right password; the menu stays hidden until then.
    async signInRules() {
      await page.goto(T.url('#/signin'));
      await T.heading('Sign in').waitFor();
      await T.evidence?.capturePage(page, 'sign-in');
      assert.equal(await page.locator('.sidebar').isVisible(), false, 'the menu must be hidden before sign-in');
      await T.press('Sign in');
      await T.see('Enter your email and password.');
      await stage('sign-in-invalid', async () => {
        await T.signIn(OWNER.email, 'not the password');
        await T.see('The email or password is not right');
        T.expectRefusal(401);
        assert.equal(await page.getByLabel('Password').inputValue(), '', 'a failed attempt clears the password');
      });
      await stage('sign-in-valid', () => T.signIn());
      await stage('wait-for-dashboard', () => T.heading('Dashboard').waitFor({ timeout: 15000 }));
      await stage('wait-for-navigation', () => page.getByRole('link', { name: 'Nodes' }).first().waitFor());
    },

    async signOutEndsSession() {
      await page.setViewportSize({ width: 390, height: 844 });
      await page.getByRole('button', { name: 'Open menu' }).click();
      await page.locator('.sidebar.open').getByRole('button', { name: 'Sign out' }).click();
      await T.heading('Sign in').waitFor();
      await page.goto(T.url('#/nodes'));
      await T.heading('Sign in').waitFor({ timeout: 15000 });
      assert.equal((await T.api('/api/nodes')).status, 401, 'the API refuses a signed-out visitor');
    },

    // Change password from Settings > Access: every refusal is explained, the change takes effect, other sessions end.
    async changePassword(newPassword) {
      await T.open('#/settings', 'Settings');
      await T.tab('Access');
      await T.press('Change password…');
      const dialog = T.dialog('Change password');
      await T.press('Change password', dialog);
      await T.see('Enter your current password.', dialog);
      await T.fill('Current password', OWNER.password, dialog);
      await T.fill('New password', 'short', dialog, true);
      await T.press('Change password', dialog);
      await T.see('at least 12 characters', dialog);
      await T.fill('New password', newPassword, dialog, true);
      await T.fill('New password again', newPassword + 'x', dialog);
      await T.press('Change password', dialog);
      await T.see('not the same', dialog);
      await T.fill('New password again', newPassword, dialog);
      await T.fill('Current password', 'wrong password entirely', dialog);
      await T.press('Change password', dialog);
      await T.see('current password is not right', dialog);
      T.expectRefusal(401); T.expectRefusal(403);
      await T.fill('Current password', OWNER.password, dialog);
      await T.press('Change password', dialog);
      await T.toast('Password changed').waitFor();
      // The old password no longer works; the new one does.
      await T.signOut();
      await T.signIn(OWNER.email, OWNER.password);
      await T.see('The email or password is not right');
      T.expectRefusal(401);
      await T.signIn(OWNER.email, newPassword);
      await T.heading('Dashboard').waitFor({ timeout: 15000 });
    },

    // Two-factor sign-in from Settings > Access: every refusal is explained, sign-in then asks for the code, a recovery
    // code works once, and turning it off needs the password and a code.
    async twoFactor(password = OWNER.password) {
      await T.open('#/settings', 'Settings');
      await T.tab('Access');
      // Cancelling the setup refreshes the status asynchronously; focus moves to the redrawn toggle, found by its stable id.
      const toggle = page.locator('#two-factor-toggle');
      const firstToggle = await toggle.elementHandle();
      await toggle.focus();
      await toggle.press('Enter');
      await T.dialog('Turn on two-factor sign-in').getByRole('button', { name: 'Cancel', exact: true }).press('Enter');
      await page.waitForFunction(el => !el.isConnected, firstToggle);
      await page.waitForFunction(() => document.activeElement?.id === 'two-factor-toggle');
      await firstToggle.dispose();
      // A failed status refresh replaces the toggle with its message, and focus moves to that message, never to body.
      const statusURL = url => url.pathname === '/api/auth/2fa';
      const failStatus = route => (route.request().method() === 'GET'
        ? route.fulfill({ status: 500, contentType: 'application/problem+json', body: JSON.stringify({ type: '/problems/internal', title: 'Internal Server Error', status: 500, detail: 'Temporary two-factor status failure.' }) })
        : route.fallback());
      await toggle.press('Enter');
      await page.route(statusURL, failStatus);
      try {
        await T.dialog('Turn on two-factor sign-in').getByRole('button', { name: 'Cancel', exact: true }).press('Enter');
        await page.waitForFunction(() => document.activeElement?.textContent?.startsWith('Could not read the status'));
      } finally {
        await page.unroute(statusURL, failStatus);
      }
      T.expectRefusal(500);
      await T.open('#/', 'Dashboard');
      await T.open('#/settings', 'Settings');
      await T.tab('Access');
      await T.press('Turn on…');
      const setup = T.dialog('Turn on two-factor sign-in');
      await T.press('Continue', setup);
      await T.see('Enter your current password.', setup);
      await T.fill('Current password', 'not the password at all', setup);
      await T.press('Continue', setup);
      await T.see('current password is not right', setup);
      T.expectRefusal(401);
      await T.fill('Current password', password, setup);
      await T.press('Continue', setup);
      const key = await setup.locator('[data-testid="two-factor-key"]').innerText();
      assert.ok(/^[A-Z2-7]{32}$/.test(key), 'the setup shows the base32 key');
      assert.equal(await setup.getByRole('img', { name: /QR code/ }).isVisible(), true, 'the QR code is shown');
      await T.press('Turn on', setup);
      await T.see('Enter the 6-digit code', setup);
      await T.fill('Code from the app', '000000', setup);
      await T.press('Turn on', setup);
      await T.see('not right', setup);
      T.expectRefusal(401);
      await T.fill('Code from the app', authenticatorCode(key), setup);
      // SC-AUTH-04: while the real enable request is pending, no dismissal can discard the one-time recovery codes.
      // The POST is held before it reaches the server and forwarded only after the checks (always, in finally), so nothing hangs.
      let release;
      const gate = new Promise(resolve => { release = resolve; });
      const enableURL = url => url.pathname === '/api/auth/2fa/enable';
      const holdEnable = async route => {
        if (route.request().method() !== 'POST') return route.fallback();
        await gate;
        return route.continue();
      };
      await page.route(enableURL, holdEnable);
      try {
        const sent = page.waitForRequest(request => request.method() === 'POST' && enableURL(new URL(request.url())), { timeout: 10000 });
        sent.catch(() => {}); // awaited below; this only prevents an unhandled rejection if the key press fails first
        await setup.getByRole('button', { name: 'Turn on', exact: true }).press('Enter');
        await sent;
        await page.keyboard.press('Escape');
        assert.equal(await setup.isVisible(), true, 'Escape cannot dismiss the dialog while the enable request is pending');
        assert.equal(await setup.getByRole('button', { name: 'Turn on', exact: true }).isDisabled(), true, 'Turn on stays disabled while pending');
      } finally {
        release();
        await page.unroute(enableURL, holdEnable);
      }
      await T.see('Save these recovery codes', setup);
      // Focus moves to the static code block, never to the acknowledgment, so a second Enter cannot dismiss the codes.
      assert.equal(await page.evaluate(() => document.activeElement?.id), 'two-factor-recovery-codes', 'enrollment success focuses the recovery-code block');
      await page.keyboard.press('Enter');
      await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
      await T.see('Save these recovery codes', setup);
      assert.equal(await setup.getByRole('button', { name: 'I saved them' }).isVisible(), true, 'a single Enter does not dismiss the codes');
      const codes = (await setup.locator('.recovery-codes').innerText()).trim().split(/\s+/);
      assert.equal(codes.length, 10, 'ten recovery codes are shown once');
      // Tab reaches the deliberate acknowledgment (Copy codes, then I saved them) and Enter on it acknowledges.
      await page.keyboard.press('Tab');
      await page.keyboard.press('Tab');
      assert.equal(await page.evaluate(() => document.activeElement?.textContent?.trim()), 'I saved them', 'Tab reaches I saved them');
      await page.keyboard.press('Enter');
      await T.see('Recovery codes left: 10.');
      await page.waitForFunction(() => document.activeElement?.id === 'two-factor-toggle');

      // Sign-in now asks for the code.
      await T.signOut();
      await T.signIn(OWNER.email, password);
      await T.see('Enter the code from your authenticator app to finish signing in.');
      T.expectRefusal(401);
      await page.getByRole('button', { name: 'Sign in' }).click();
      await T.see('Enter the code from your authenticator app.');
      await page.getByLabel('Authentication code').fill('000000');
      await page.getByRole('button', { name: 'Sign in' }).click();
      await T.see('That code is not right');
      T.expectRefusal(401);
      await page.getByLabel('Authentication code').fill(codes[0]);
      await page.getByRole('button', { name: 'Sign in' }).click();
      await T.heading('Dashboard').waitFor({ timeout: 15000 });

      // The same recovery code does not work twice.
      await T.signOut();
      await T.signIn(OWNER.email, password);
      await T.see('to finish signing in');
      T.expectRefusal(401);
      await page.getByLabel('Authentication code').fill(codes[0]);
      await page.getByRole('button', { name: 'Sign in' }).click();
      await T.see('That code is not right');
      T.expectRefusal(401);
      await page.getByLabel('Authentication code').fill(codes[1]);
      await page.getByRole('button', { name: 'Sign in' }).click();
      await T.heading('Dashboard').waitFor({ timeout: 15000 });

      // Turn it off again: needs the password and a code.
      await T.open('#/settings', 'Settings');
      await T.tab('Access');
      await T.see('Recovery codes left: 8.');
      // Cancelling the turn-off dialog returns focus to the toggle.
      await T.press('Turn off…');
      await T.press('Cancel', T.dialog('Turn off two-factor sign-in'));
      await page.waitForFunction(() => document.activeElement?.id === 'two-factor-toggle');
      await T.press('Turn off…');
      const off = T.dialog('Turn off two-factor sign-in');
      await T.press('Turn off', off);
      await T.see('Enter your password and a code.', off);
      await T.fill('Current password', password, off);
      await T.fill('Code from the app, or a recovery code', '123456', off);
      await T.press('Turn off', off);
      await T.see('not right', off);
      T.expectRefusal(401);
      await T.fill('Code from the app, or a recovery code', codes[2], off);
      await T.press('Turn off', off);
      await T.toast('Two-factor sign-in is off').waitFor();
      await T.see('Off.');
      await page.waitForFunction(() => document.activeElement?.id === 'two-factor-toggle');

      // An indeterminate 502 from enable may have committed: Turn on is never offered again in that dialog, and closing it
      // reloads the real status and returns focus. Setup and enable are stubbed at the UI boundary: no password or secret is sent.
      await page.evaluate(() => {
        const ST = window.ST;
        window.qaTwoFactor = { setup: ST.twoFactorSetup, enable: ST.twoFactorEnable };
        ST.twoFactorSetup = () => Promise.resolve({ qr: 'data:,', secret: 'A'.repeat(32), uri: 'otpauth://totp/qa' });
        ST.twoFactorEnable = () => Promise.reject(Object.assign(new Error('Bad Gateway'), { status: 502 }));
      });
      try {
        await T.press('Turn on…');
        const retry = T.dialog('Turn on two-factor sign-in');
        await T.fill('Current password', 'synthetic-not-sent', retry);
        await T.press('Continue', retry);
        await T.fill('Code from the app', '123456', retry);
        const turnOn = retry.getByRole('button', { name: 'Turn on', exact: true });
        await turnOn.press('Enter');
        await T.see('Two-factor sign-in may already be on', retry);
        assert.equal(await turnOn.isDisabled(), true, 'an indeterminate 502 never re-enables Turn on');
        await page.keyboard.press('Escape');
        await retry.waitFor({ state: 'detached' });
        await page.waitForFunction(() => document.activeElement?.id === 'two-factor-toggle');
        await T.see('Off.');
      } finally {
        await page.evaluate(() => {
          Object.assign(window.ST, { twoFactorSetup: window.qaTwoFactor.setup, twoFactorEnable: window.qaTwoFactor.enable });
          delete window.qaTwoFactor;
        });
      }
    },
  };
}
