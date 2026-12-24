import assert from 'node:assert/strict';
import test from 'node:test';
import { settingsSuite } from './suites/settings.mjs';

test('Settings rejects a missing webhook receiver before any scenario changes shared state', () => {
  assert.throws(() => settingsSuite({}, {}), /Settings requires the webhook receiver/);
});
