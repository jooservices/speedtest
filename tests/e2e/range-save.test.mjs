import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import test from 'node:test';
import { chooseSavedRange, watchRangeSave, SETTINGS_PATH } from './steps/range-save.mjs';

const ORIGIN = 'http://127.0.0.1:18485';
const request = (range, { method = 'PUT', origin = ORIGIN, path = SETTINGS_PATH } = {}) => ({
  method: () => method, url: () => `${origin}${path}`, postDataJSON: () => ({ range, language: 'en' }),
});
const response = (req, status) => ({ request: () => req, url: () => req.url(), status: () => status, ok: () => status >= 200 && status < 300 });
const listeners = page => page.listenerCount('response') + page.listenerCount('requestfailed');

function fakeT(shown, choose) {
  const page = new EventEmitter();
  const calls = { choose: 0, waited: [] };
  const select = { inputValue: async () => shown };
  page.url = () => `${ORIGIN}/#/`;
  page.locator = () => ({ first: () => select });
  page.waitForFunction = async (_check, value) => { calls.waited.push(value); };
  const T = { page, choose: async (_select, value) => { calls.choose++; await choose?.(page, value); } };
  return { T, page, calls };
}
const answer = status => (page, value) => setImmediate(() => page.emit('response', response(request(value), status)));

test('a slow save resolves only on its own successful write and leaves no listener', async () => {
  const page = new EventEmitter();
  const watch = watchRangeSave(page, { origin: ORIGIN, range: '6h' });
  let saved = false;
  watch.saved.then(() => { saved = true; });
  page.emit('response', response(request('7d'), 200));
  page.emit('response', response(request('6h', { method: 'GET' }), 200));
  page.emit('response', response(request('6h', { origin: 'http://127.0.0.2:18485' }), 200));
  page.emit('response', response(request('6h', { path: '/api/settingsx' }), 200));
  page.emit('response', response(request('6h'), 412));
  await new Promise(setImmediate);
  assert.equal(saved, false);
  page.emit('response', response(request('6h'), 200));
  await watch.saved;
  assert.equal(listeners(page), 0);
});

test('a second consecutive 412 is reported as HTTP 412 and cleans up', async () => {
  const page = new EventEmitter();
  const watch = watchRangeSave(page, { origin: ORIGIN, range: '6h' });
  page.emit('response', response(request('6h', { origin: 'http://127.0.0.2:18485' }), 412));
  page.emit('response', response(request('7d'), 412));
  page.emit('response', response(request('6h'), 412));
  assert.equal(listeners(page), 2, 'other origins, other ranges and the first 412 keep waiting');
  page.emit('response', response(request('6h'), 412));
  await assert.rejects(watch.saved, /saving the 6h range failed with HTTP 412/);
  assert.equal(listeners(page), 0);
});

test('a rejected or undelivered save is reported at once and cleans up', async () => {
  for (const fail of [page => page.emit('response', response(request('6h'), 500)), page => page.emit('requestfailed', request('6h'))]) {
    const page = new EventEmitter();
    const watch = watchRangeSave(page, { origin: ORIGIN, range: '6h' });
    fail(page);
    await assert.rejects(watch.saved, /saving the 6h range/);
    assert.equal(listeners(page), 0);
  }
});

test('a missing save times out with its own message and dispose removes the listeners', async () => {
  const page = new EventEmitter();
  await assert.rejects(watchRangeSave(page, { origin: ORIGIN, range: '6h', timeout: 5 }).saved, /no 6h range save within 5 ms/);
  assert.equal(listeners(page), 0);
  watchRangeSave(page, { origin: ORIGIN, range: '6h' }).dispose();
  assert.equal(listeners(page), 0);
});

test('the range already shown sends no write but still waits for the applied range', async () => {
  const { T, page, calls } = fakeT('7d');
  await chooseSavedRange(T, '7d');
  assert.deepEqual([calls.choose, calls.waited, listeners(page)], [0, ['7d'], 0]);
});

test('a change waits for its save and then the applied range', async () => {
  const { T, page, calls } = fakeT('7d', answer(200));
  await chooseSavedRange(T, '6h');
  assert.deepEqual([calls.choose, calls.waited, listeners(page)], [1, ['6h'], 0]);
});

test('a rejected save fails the step without waiting for page state', async () => {
  const { T, page, calls } = fakeT('7d', answer(503));
  await assert.rejects(chooseSavedRange(T, '6h'), /saving the 6h range failed with HTTP 503/);
  assert.deepEqual([calls.waited, listeners(page)], [[], 0]);
});

test('a failing selection surfaces its own error and removes the listeners', async () => {
  const { T, page } = fakeT('7d', () => { throw new Error('select detached'); });
  await assert.rejects(chooseSavedRange(T, '6h'), /select detached/);
  assert.equal(listeners(page), 0);
});
