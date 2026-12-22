import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import vm from 'node:vm';
import { fixture } from '../ui-fixtures/server.mjs';
import { runtime } from './runtime.mjs';

const settingsSource = new URL('../../ui/assets/js/pages/settings.js', import.meta.url);
const source = readFileSync(settingsSource, 'utf8');
const destination = '-1001234567890';
const webhook = 'https://receiver.example.test/hook';

function notificationSettings() {
  const { ST, context } = runtime('http://localhost', {
    fetch() { throw new Error('Unexpected network request'); },
  });
  let current = fixture().settings;
  let rendered = structuredClone(current);
  const secrets = new Map();
  const writes = [];
  const saves = [];
  const inputs = new Map();
  const toggles = new Map();
  let revision = 1;
  let beforeLoad;
  let beforeWrite;
  let change;
  let chooseTab;
  let chooseChannel;
  const buttons = [];
  const toasts = [];
  const element = () => ({
    classList: { toggle() {} }, appendChild() {}, querySelectorAll: () => [],
    addEventListener() {}, removeEventListener() {}, removeAttribute() {}, setAttribute() {},
  });
  const choiceControl = (items) => ({ ...element(), children: (Array.isArray(items) ? items : []).map(() => element()) });
  context.addEventListener = () => {};
  context.removeEventListener = () => {};
  ST.session.apply({ id: 'owner', role: 'owner' });
  ST.refresh = () => {};
  ST.pages = {};
  ST.ui = {
    h(tag, attrs) {
      const node = element();
      if (attrs?.class === 'card card-pad') node.addEventListener = (event, callback) => { change = callback; };
      return node;
    },
    tabs(items, active, select) { chooseTab = select; return choiceControl(items); },
    seg(items) { return choiceControl(items); },
    input(value, update, attrs) { inputs.set(attrs['aria-label'], update); return element(); },
    toggle(value, update, label) { toggles.set(label, update); return element(); },
    select(options, value, update) {
      if (options.some(option => option.value === 'email')) chooseChannel = update;
      return element();
    },
    btn(label, options) { buttons.push({ label, click: options?.onClick }); return element(); },
    pageHead: element, rangeSelect: element, icon: element, field: element, callout: element,
    clear() {}, toast(message) { toasts.push(message); },
  };
  ST.settings = () => rendered;
  ST.notificationEvents = async () => [];
  ST.load = async () => {
    await beforeLoad?.();
    rendered = structuredClone(current);
  };
  ST.api.request = async (path, options) => {
    assert.equal(path, '/api/settings');
    if (!options) return { data: structuredClone(current), etag: String(revision) };
    assert.equal(options.method, 'PUT');
    const input = structuredClone(options.body);
    writes.push({ input, etag: options.ifMatch });
    beforeWrite?.();
    if (options.ifMatch !== String(revision)) throw Object.assign(new Error('stale settings'), { status: 412 });
    for (const [key, channel] of Object.entries(input.notify)) {
      if (channel.secret !== undefined) {
        if (channel.secret === '') throw Object.assign(new Error('empty credential'), { status: 422 });
        secrets.set(key, channel.secret);
      }
    }
    current = {
      ...input,
      notify: Object.fromEntries(Object.entries(input.notify).map(([key, { on, to }]) => [
        key, { on, to, configured: secrets.has(key) },
      ])),
    };
    revision++;
    return { data: structuredClone(current) };
  };
  const save = ST.setSettings;
  ST.setSettings = patch => {
    const pending = save(patch);
    saves.push(pending);
    return pending;
  };
  vm.runInContext(source, context, { filename: settingsSource.pathname });
  ST.pages.settings(element());
  chooseTab('notify');
  return {
    draw: () => ST.pages.settings(element()),
    input: (label, value) => inputs.get(label)(value),
    toggle: (label, value) => { toggles.get(label)(value); return saves.at(-1); },
    commit: () => { change(); return saves.at(-1); },
    state: () => current,
    writes, secrets, ST, toasts,
    clicks: label => buttons.filter(button => button.label === label).map(button => button.click),
    chooseChannel: value => chooseChannel(value),
    holdReload() {
      const reached = Promise.withResolvers();
      const resume = Promise.withResolvers();
      beforeLoad = () => {
        beforeLoad = undefined;
        reached.resolve();
        return resume.promise;
      };
      return { reached: reached.promise, resume: resume.resolve };
    },
    concurrentChange(change) {
      beforeWrite = () => { beforeWrite = undefined; change(current); revision++; };
    },
  };
}

for (const [label, value, channel] of [
  ['Bot token for Telegram', 'local-test-token', 'telegram'],
  ['URL for Webhook', webhook, 'webhook'],
]) {
  test(`AC1/AC2 JOOST-267 preserves the Telegram destination when a pending reload overlaps a ${channel} edit`, { timeout: 2000 }, async () => {
    const settings = notificationSettings();
    settings.draw();
    const reload = settings.holdReload();
    settings.input('Chat ID for Telegram', destination);
    const first = settings.commit();
    try {
      await Promise.race([reload.reached, first.then(() => {
        throw new Error('The first write completed without holding the reload');
      })]);
      assert.equal(settings.state().notify.telegram.to, destination);
      assert.equal(settings.ST.settings().notify.telegram.to, '');
      settings.input(label, value);
    } finally {
      reload.resume();
    }
    const second = settings.commit();
    await Promise.all([first, second]);
    assert.equal(settings.state().notify.telegram.to, destination);
    assert.equal(settings.secrets.get(channel), value);
    assert.equal(settings.state().notify[channel].configured, true);
    assert.equal(Object.hasOwn(settings.state().notify[channel], 'secret'), false);
    assert.equal(Object.hasOwn(settings.writes[1].input.notify[channel], 'configured'), false);
    await settings.toggle('Enable Telegram', true);
    settings.draw();
    assert.equal(settings.state().notify.telegram.on, true);
    assert.equal(settings.ST.settings().notify.telegram.on, true);
    assert.equal(settings.ST.settings().notify.telegram.to, destination);
    assert.equal(settings.ST.settings().notify[channel].configured, true);
  });
}

test('AC3 JOOST-267 retains pending fields, keeps omitted or blank secrets, and allows an empty destination and disabled channel', async () => {
  const settings = notificationSettings();
  settings.draw();
  settings.input('Chat ID for Telegram', destination);
  settings.input('Bot token for Telegram', 'local-original-token');
  settings.input('URL for Webhook', webhook);
  await settings.toggle('Enable Telegram', true);
  assert.equal(settings.state().notify.telegram.to, destination);
  assert.equal(settings.state().notify.telegram.on, true);
  assert.equal(settings.secrets.get('webhook'), webhook);
  assert.equal(settings.secrets.get('telegram'), 'local-original-token');

  settings.draw();
  settings.input('Chat ID for Telegram', '');
  settings.input('Bot token for Telegram', 'local-abandoned-token');
  settings.input('Bot token for Telegram', '');
  await settings.toggle('Enable Telegram', false);
  assert.equal(settings.state().notify.telegram.to, '');
  assert.equal(settings.state().notify.telegram.on, false);
  settings.draw();
  assert.equal(settings.ST.settings().notify.telegram.on, false);
  assert.equal(settings.ST.settings().notify.telegram.to, '');
  assert.equal(settings.ST.settings().notify.telegram.configured, true);
  assert.equal(settings.secrets.get('telegram'), 'local-original-token');
  assert.equal(settings.secrets.get('webhook'), webhook);
  const lastWrite = settings.writes.at(-1).input;
  assert.equal(Object.hasOwn(lastWrite.notify.telegram, 'secret'), false);
  assert.equal(Object.hasOwn(lastWrite.notify.webhook, 'secret'), false);
});

test('AC3 JOOST-267 rebases channel edits on a fresh ETag and preserves unrelated Settings changes', async () => {
  const settings = notificationSettings();
  settings.draw();
  settings.concurrentChange(current => {
    current.range = '30d';
    current.notify.email = { on: true, to: 'owner@example.test', configured: false };
    current.notify.telegram.to = destination;
  });
  settings.input('Bot token for Telegram', 'local-test-token');
  await settings.commit();
  assert.deepEqual(settings.writes.map(write => write.etag), ['1', '2']);
  assert.equal(settings.state().notify.telegram.to, destination);
  assert.equal(settings.state().notify.email.to, 'owner@example.test');
  assert.equal(settings.state().range, '30d');
  await settings.ST.setSettings({ theme: 'light' });
  assert.equal(settings.state().theme, 'light');
  assert.equal(settings.state().notify.telegram.to, destination);
  assert.equal(settings.secrets.get('telegram'), 'local-test-token');
  assert.equal(Object.hasOwn(settings.writes.at(-1).input.notify.telegram, 'secret'), false);
});

test('JOOST-264 a sent email test reports acceptance by the mail server while other channels keep their sent wording', async () => {
  const settings = notificationSettings();
  const { ST, toasts } = settings;
  const settle = () => new Promise(setImmediate);
  const accepted = 'Test email accepted by the mail server. Delivery to the inbox is not confirmed.';
  ST.deliveryHistory = { refresh() {} };
  ST.testNotification = async () => ({ status: 'sent' });
  ST.sendEventTemplateTest = async () => ({ status: 'sent' });
  ST.notificationEvents = async () => [{ key: 'probe', title: 'Probe', enabled: true, severity: 'info', channels: ['email'], thresholds: {} }];
  settings.draw();
  await settle();
  const sent = [];
  for (const click of settings.clicks('Send a test')) {
    click();
    await settle();
    sent.push(toasts.at(-1));
  }
  assert.deepEqual(sent, [accepted, 'Test message sent to Telegram', 'Test message sent to Slack', 'Test message sent to Webhook']);
  const [templateTest] = settings.clicks('Send test');
  templateTest();
  await settle();
  assert.equal(toasts.at(-1), 'Test message delivered');
  settings.chooseChannel('email');
  await settle();
  templateTest();
  await settle();
  assert.equal(toasts.at(-1), accepted);
});

test('settings opts in to offlineDatabases metadata on the providers request', () => {
  assert.match(source, /ST\.api\.request\('\/api\/ip\/providers\?include=offlineDatabases'\)/);
  assert.doesNotMatch(source, /ST\.api\.request\('\/api\/ip\/providers'\)/);
});
