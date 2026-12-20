import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { resolve } from 'node:path';
import vm from 'node:vm';
import { runtime } from './runtime.mjs';
import { startServer } from '../ui-fixtures/server.mjs';

// Drive the real editor and store. Hold the HTTP result until another click or a dismissal.
function editor(edit, { demo = false, metric = 'ping' } = {}) {
  const { ST, context } = runtime('http://localhost', { demo });
  const rule = { id: 'r1', metric, name: 'Original', nodes: 'all', severity: 'crit',
    channels: ['telegram'], forTests: 2, op: '>', value: 42, enabled: true, engine: 'librespeed' };
  const buttons = {}, toasts = [], writes = [], selects = [];
  let tab, dialog, name, error, focus, flip, served = rule, loads = 0;
  function element(tag, attrs) {
    const el = { appendChild() {}, setAttribute(key, value) { this[key] = value; },
      querySelector() { return el; }, focus() { focus = el; } };
    if (attrs?.role === 'alert') error = el;
    return el;
  }
  ST.ui = {
    h: element, empty: element, field: element, pageHead: element, chip: element, suffix: element, seg: element, icon: element,
    toggle(value, change) { flip = change; return element(); },
    select(options, value) { selects.push({ options, value }); return element(); }, callout: text => text, clear: el => { el.message = ''; },
    input(value, change) { if (typeof value === 'string') name = change; return element(); },
    tabs(items, value, change) { tab = change; },
    btn(label, opts) { buttons[label] = Object.assign(element(), { click: opts.onClick }); return buttons[label]; },
    toast(message) { toasts.push(message); },
    confirm: async () => true,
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
  ST.load = async () => { loads++; };
  ST.api.request = async (path, options) => {
    if (!options?.method) return { data: structuredClone(served), etag: '1' };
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
  return { dialog, error, toasts, writes, focus: () => focus, submit: buttons[edit ? 'Save rule' : 'Create rule'],
    flip: value => flip(value), remove: () => buttons[''].click(), serve: fields => { served = { ...rule, ...fields }; },
    loads: () => loads, metrics: () => selects.find(s => s.options.some(o => o.value === 'down_pct')) };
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

test('AC1 the demo has no heartbeat and offers no offline rule, the app offers all eight, and a demo offline rule stays legible', () => {
  const app = Array.from(editor(false).metrics().options, o => o.value);
  const demo = Array.from(editor(false, { demo: true }).metrics().options, o => o.value);
  assert.equal(app.length, 8);
  assert.deepEqual(demo, app.filter(value => value !== 'offline'));
  const legacy = editor(true, { demo: true, metric: 'offline' }).metrics();
  assert.equal(legacy.value, 'offline');
  assert.ok(legacy.options.some(o => o.value === 'offline'));
});

test('AC3 a stale switch or delete writes nothing, loads the newest rule and explains the conflict', async () => {
  for (const action of ['flip', 'remove']) {
    const ui = editor(true);
    ui.serve({ nodes: ['node-b'] });
    if (action === 'flip') ui.flip(false); else ui.remove();
    await tick();
    assert.equal(ui.writes.length, 0, action + ' wrote to a changed rule');
    assert.equal(ui.loads(), 1, action + ' did not load the newest rule');
    assert.deepEqual(ui.toasts, ['This conflicts with the current state. Reload the page and try again.']);
  }
});

test('AC3 a stale switch or delete is refused when the rule changed since the user saw it', async t => {
  for (const action of ['switch', 'delete']) {
    const { origin, data, control, close } = await startServer();
    t.after(close);
    const { ST } = runtime(origin);
    const seen = { ...data.rule };
    Object.assign(data.rule, { engine: 'librespeed', nodes: ['node-contract'], value: 42, forTests: 1000 });
    await assert.rejects(action === 'switch' ? ST.setRuleEnabled(seen, false) : ST.deleteRule(seen), { status: 409 });
    assert.deepEqual(control.requests.map(r => [r.method, r.path]), [['GET', '/api/alerts/rules/' + encodeURIComponent(seen.id)]],
      action + ' may only read the rule it was given');
  }
});

test('AC3 after a 412 an unchanged rule is retried, and a rule changed meanwhile is refused for a switch, an edit and a delete', async t => {
  for (const [action, changed] of [['switch', false], ['switch', true], ['edit', true], ['delete', true]]) {
    const { origin, data, control, close } = await startServer();
    t.after(close);
    const original = structuredClone(data.rule);
    control.failWrites = 1;
    const { ST } = runtime(origin, { fetch: async (url, options) => {
      const response = await fetch(url, options);
      if (changed && response.status === 412) Object.assign(data.rule, { engine: 'ookla', value: 43 });
      return response;
    } });
    const run = {
      switch: () => ST.setRuleEnabled(original, false),
      edit: () => ST.saveRule({ ...original, value: 15 }, original),
      delete: () => ST.deleteRule(original),
    }[action]();
    if (changed) await assert.rejects(run, { status: 409 });
    else await run;
    const rule = '/api/alerts/rules/' + encodeURIComponent(original.id);
    assert.ok(control.requests.every(request => request.method === 'GET' || request.path === rule), 'nothing but the rule is written');
    const writes = control.requests.filter(request => request.path === rule && request.method !== 'GET');
    assert.ok(writes.every(request => request.method === (action === 'delete' ? 'DELETE' : 'PUT')), action + ' used the wrong method');
    assert.equal(writes.length, changed ? 1 : 2, 'a changed rule is never written on the retry');
    if (action !== 'delete') assert.equal(writes[0].body.value, action === 'switch' ? original.value : 15);
    if (!changed) assert.deepEqual(writes[1].body, { ...writes[0].body, enabled: false });
  }
});
