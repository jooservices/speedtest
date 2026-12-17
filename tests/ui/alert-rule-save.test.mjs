import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { resolve } from 'node:path';
import vm from 'node:vm';
import { runtime } from './runtime.mjs';

// Drive the real editor and store. Hold the HTTP result until another click or a dismissal.
function editor(edit) {
  const { ST, context } = runtime('http://localhost');
  const rule = { id: 'r1', metric: 'ping', name: 'Original', nodes: 'all', severity: 'crit',
    channels: ['telegram'], forTests: 2, op: '>', value: 42, enabled: true, engine: 'librespeed' };
  const buttons = {}, toasts = [], writes = [];
  let tab, dialog, name, error, focus;
  function element(tag, attrs) {
    const el = { appendChild() {}, setAttribute(key, value) { this[key] = value; },
      querySelector() { return el; }, focus() { focus = el; } };
    if (attrs?.role === 'alert') error = el;
    return el;
  }
  ST.ui = {
    h: element, empty: element, field: element, pageHead: element, toggle: element, chip: element, suffix: element,
    select: element, seg: element, callout: text => text, clear: el => { el.message = ''; },
    input(value, change) { if (typeof value === 'string') name = change; return element(); },
    tabs(items, value, change) { tab = change; },
    btn(label, opts) { buttons[label] = Object.assign(element(), { click: opts.onClick }); return buttons[label]; },
    toast(message) { toasts.push(message); },
    modal(opts) {
      dialog = { body: opts.body, el: { isConnected: true }, close() { dialog.el.isConnected = false; } };
      opts.actions(dialog);
      if (error) error.appendChild = message => { error.message = message; };
    },
  };
  ST.session.apply({ role: 'owner' });
  ST.pages = {};
  ST.sevInfo = element;
  ST.refresh = () => {};
  ST.rules = () => [rule];
  ST.load = async () => {};
  ST.api.request = async (path, options) => {
    if (!options?.method) return { data: structuredClone(rule), etag: '1' };
    const { promise, resolve, reject } = Promise.withResolvers();
    writes.push({ ...options, resolve, reject });
    return promise;
  };
  const filename = resolve('ui/assets/js/pages/alerts.js');
  vm.runInContext(readFileSync(filename, 'utf8'), context, { filename });
  ST.pages.alerts(element());
  tab('rules');
  ST.pages.alerts(element());
  buttons[edit ? 'Edit' : 'New rule'].click();
  name('My draft');
  return { dialog, error, toasts, writes, focus: () => focus, submit: buttons[edit ? 'Save rule' : 'Create rule'] };
}

const tick = () => new Promise(resolve => setImmediate(resolve));

async function verifyRetry(method) {
  const { dialog, error, writes, submit, focus, toasts } = editor(method === 'PUT');
  submit.click();
  submit.click();
  await tick();
  assert.equal(writes.length, 1);
  assert.equal(writes[0].method, method);
  const busy = [dialog.body.inert, submit['aria-disabled'], submit.textContent];
  writes[0].reject({ status: 422 });
  await tick();
  assert.equal(writes.length, 1);
  assert.deepEqual(busy, [true, 'true', 'Saving rule…']);
  assert.equal(dialog.el.isConnected, true);
  assert.equal(dialog.body.inert, false);
  assert.equal(submit['aria-disabled'], 'false');
  assert.equal(focus(), submit);
  assert.match(error.message, /not valid/);
  submit.click();
  await tick();
  assert.equal(writes.length, 2);
  assert.equal(writes[1].body.name, 'My draft');
  assert.deepEqual(writes[1].body, writes[0].body);
  if (method === 'PUT') assert.equal(writes[1].body.engine, 'librespeed');
  writes[1].resolve({ data: writes[1].body });
  await tick();
  assert.equal(dialog.el.isConnected, false);
  assert.deepEqual(toasts, [method === 'PUT' ? 'Rule saved' : 'Rule created']);
}

test('AC3 double Create posts once and restores the draft for retry on rejection', () => verifyRetry('POST'));
test('AC3 double Save updates once and restores the draft for retry on rejection', () => verifyRetry('PUT'));

test('AC3 a refusal after dismissal is visible without refocusing the detached editor', async () => {
  const { dialog, writes, submit, toasts } = editor(true);
  submit.click();
  await tick();
  dialog.close();
  submit.focus = () => assert.fail('stole focus after dismissal');
  writes[0].reject({ status: 409 });
  await tick();
  assert.equal(dialog.el.isConnected, false);
  assert.deepEqual(toasts, ['This conflicts with the current state. Reload the page and try again.']);
});
