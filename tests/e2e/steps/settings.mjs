// All Settings groups use the same page and live receiver from main.mjs.
export function settingsFixture(T, ctx) {
  const { page, assert } = T;
  const { receiver } = ctx;
  if (!receiver?.url || !Array.isArray(receiver.bodies)) throw new Error('Settings requires the webhook receiver from main.mjs');
  const setting = title => page.locator('.setting').filter({ hasText: title });
  return { T, ctx, page, assert, receiver, setting };
}
