import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import vm from 'node:vm';

// A deterministic focus/clock probe. The real browser suite owns CSS, tab order and redraw checks.
function probe() {
  const timers = [], focus = [], handlers = {}, observers = [];
  class Element {
    constructor(tag) { this.tagName = tag.toUpperCase(); this.children = []; this.tabIndex = 0; }
    appendChild(node) { this.children.push(node); node.parentNode = this; }
    remove() { this.parentNode.children = this.parentNode.children.filter(c => c !== this); this.parentNode = null; }
    get isConnected() { return this === document.body || !!this.parentNode?.isConnected; }
    contains(node) { return this === node || this.children.some(c => c.contains(node)); }
    addEventListener(type, fn) { ((this.listeners ??= {})[type] ??= []).push(fn); }
    setAttribute(key, value) { if (key === 'id') this.id = value; (this.attributes ??= {})[key] = value; }
    getAttribute(key) { return this.attributes?.[key] ?? null; }
    closest() { return null; }
    matches(selector) { return selector === ':disabled' ? this.disabled : selector.split(',').includes(this.tagName.toLowerCase()); }
    getClientRects() { return this.isConnected ? [{}] : []; }
    querySelectorAll(selector = 'input,button') { return this.children.flatMap(c => [c, ...c.querySelectorAll(selector)]).filter(c => c.matches(selector)); }
    querySelector() { return this.querySelectorAll().find(c => c.matches('input')); }
    focus() {
      focus.push(this); document.activeElement = this;
      for (let node = this; node; node = node.parentNode) node.listeners?.focusin?.forEach(fn => fn({ target: this }));
    }
  }
  const document = {
    URL: 'http://localhost/#/alerts',
    getElementById(id) { return this.body.querySelectorAll('button').find(el => el.id === id); },
    body: new Element('body'), addEventListener(type, fn) { handlers[type] = fn; },
    createElement: tag => new Element(tag), createElementNS: (_, tag) => new Element(tag), createTextNode: () => new Element('text'),
  };
  const ST = { i18n: { t: key => key } };
  vm.runInNewContext(readFileSync('ui/assets/js/ui.js', 'utf8'), {
    window: { ST }, document, Node: Element, getComputedStyle: () => ({ visibility: 'visible' }),
    MutationObserver: class {
      constructor(fn) { this.fn = fn; }
      observe() { observers.push(this); }
      disconnect() { const i = observers.indexOf(this); if (i >= 0) observers.splice(i, 1); }
    }, setTimeout: fn => timers.push(fn),
  });
  const trigger = ST.ui.btn('Edit', { id: 'edit-rule-1' });
  document.body.appendChild(trigger);
  trigger.focus();
  return { trigger, focus, document, ui: ST.ui, mutate: () => observers.slice().forEach(o => o.fn()), open: onClose => ST.ui.modal({ title: 'Test', body: ST.ui.h('input'), onClose }),
    replaceOpener() {
      trigger.remove();
      const button = ST.ui.btn('Edit', { id: 'edit-rule-1' });
      document.body.appendChild(button);
      return button;
    },
    navigate() { document.URL = 'http://localhost/#/nodes'; },
    tab(shiftKey) {
      let prevented = false;
      handlers.keydown({ key: 'Tab', shiftKey, preventDefault() { prevented = true; } });
      assert.ok(prevented);
    },
    key: name => handlers.keydown({ key: name, shiftKey: false, preventDefault() {} }),
    flush: () => timers.splice(0).forEach(fn => fn()) };
}

test('AC3 closing before initial focus cannot focus a detached field or steal focus from a new modal', () => {
  const { open, focus, flush } = probe();
  let closed = 0;
  const old = open(() => closed++);
  old.close();
  old.close();
  const current = open();
  const before = focus.length;
  flush();
  assert.equal(closed, 1);
  assert.ok(!focus.slice(before).some(el => old.el.contains(el)));
  assert.equal(focus.at(-1), current.body.querySelector('input'));
});

test('AC2 closing restores the opener only while it is still connected', () => {
  const { open, focus, trigger, flush } = probe();
  const editor = open();
  flush();
  editor.close();
  assert.equal(focus.at(-1), trigger);
  const next = open();
  flush();
  trigger.remove();
  const before = focus.length;
  next.close();
  assert.equal(focus.length, before);
});

test('AC3 closing a lower modal never moves focus away from the top modal', () => {
  const { open, focus, flush } = probe();
  const outer = open();
  const nested = open();
  flush();
  const before = focus.length;
  outer.close();
  nested.close();
  assert.equal(focus.length, before);
});

test('AC1 Tab boundaries follow the top layer and the current enabled controls', () => {
  const { open, focus, tab } = probe();
  const outer = open();
  const inner = open();
  const [close, field] = inner.el.querySelectorAll('input,button');
  field.focus();
  tab(false);
  assert.equal(focus.at(-1), close);
  field.disabled = true;
  tab(true);
  assert.equal(focus.at(-1), close);
  field.disabled = false;
  tab(true);
  assert.equal(focus.at(-1), field);
  inner.close();
  assert.equal(focus.at(-1), outer.body.querySelector('input'));
});

test('AC2 closing after a redraw restores the replacement by stable id', () => {
  const { open, replaceOpener, focus } = probe();
  const editor = open();
  const replacement = replaceOpener();
  editor.close();
  assert.equal(focus.at(-1), replacement);
});

test('AC3 a late close after navigation never focuses a replacement on another route', () => {
  const { open, replaceOpener, navigate, focus } = probe();
  const editor = open();
  navigate();
  replaceOpener();
  const before = focus.length;
  editor.close();
  assert.equal(focus.length, before);
});

test('AC2 a removed empty-state New rule returns focus to the page-head New rule only when it exists', () => {
  for (const withHead of [true, false]) {
    const { ui, document, focus, trigger } = probe();
    trigger.remove();
    const empty = ui.btn('New rule', { id: 'new-rule-empty', focusFallback: 'new-rule' });
    document.body.appendChild(empty);
    empty.focus();
    const editor = ui.modal({ title: 'New alert rule', body: ui.h('input') });
    empty.remove();
    const head = ui.btn('New rule', { id: 'new-rule' });
    if (withHead) document.body.appendChild(head);
    const before = focus.length;
    editor.close();
    if (withHead) assert.equal(focus.at(-1), head);
    else assert.equal(focus.length, before, 'nothing detached or unrelated is focused');
  }
});

test('AC1 a removed action button hands focus to the dialog, never to another action, while a replaced field is still recovered', () => {
  const { ui, document, focus, mutate } = probe();
  const turnOn = ui.btn('Turn on', { variant: 'primary' });
  const dialog = ui.modal({ title: 'Turn on two-factor sign-in', body: [ui.h('input'), turnOn] });
  turnOn.focus();
  turnOn.remove();
  dialog.body.appendChild(ui.btn('I saved them', { variant: 'primary' }));
  document.activeElement = document.body;
  mutate();
  assert.equal(focus.at(-1), dialog.el);
  const [field] = dialog.body.querySelectorAll('input');
  field.focus();
  field.remove();
  const replacement = ui.h('input');
  dialog.body.appendChild(replacement);
  document.activeElement = document.body;
  mutate();
  assert.equal(focus.at(-1), replacement);
});

test('AC1 a drawer traps Tab, Escape closes its nested modal first, and closing returns focus', () => {
  const { ui, focus, trigger, tab, key } = probe();
  const drawer = ui.drawer({ title: 'Result', body: ui.h('input') });
  const [close, field] = drawer.el.querySelectorAll('input,button');
  assert.equal(focus.at(-1), field, 'opening focuses inside the drawer');
  tab(false);
  assert.equal(focus.at(-1), close);
  tab(true);
  assert.equal(focus.at(-1), field);
  ui.modal({ title: 'Confirm', body: ui.h('input') });
  key('Escape');
  assert.ok(drawer.el.isConnected, 'Escape closes only the nested modal');
  assert.equal(focus.at(-1), field);
  key('Escape');
  assert.equal(drawer.el.isConnected, false);
  assert.equal(focus.at(-1), trigger);
});

test('AC1 a removed field without an equivalent replacement focuses the dialog, never a primary action', () => {
  const { ui, document, focus, mutate } = probe();
  const dialog = ui.modal({ title: 'Check machine', body: ui.h('input') });
  const [field] = dialog.body.querySelectorAll('input');
  field.focus();
  field.remove();
  const install = ui.btn('Trust it and install', { variant: 'primary' });
  dialog.body.appendChild(install);
  document.activeElement = document.body;
  mutate();
  assert.equal(focus.at(-1), dialog.el);
  assert.notEqual(document.activeElement, install);
});

test('AC3 a busy dialog ignores Escape, Close and the backdrop until it is idle again', () => {
  const { open, key } = probe();
  const dialog = open();
  const overlay = dialog.el.parentNode;
  let prevented = false;
  dialog.busy = true;
  key('Escape');
  dialog.close();
  overlay.listeners.mousedown.forEach(fn => fn({ target: overlay, preventDefault() { prevented = true; } }));
  assert.ok(dialog.el.isConnected, 'user dismissal waits while busy');
  assert.ok(prevented, 'a busy backdrop press still keeps focus');
  dialog.busy = false;
  key('Escape');
  assert.equal(dialog.el.isConnected, false);
});

test('AC3 a drawer backdrop press closes without the default focus loss, and a press inside does not close it', () => {
  const { ui, focus, trigger } = probe();
  const drawer = ui.drawer({ title: 'Result', body: ui.h('input') });
  const wrap = drawer.el.parentNode;
  let inside = false, backdrop = false;
  wrap.listeners.mousedown.forEach(fn => fn({ target: drawer.el, preventDefault() { inside = true; } }));
  assert.ok(drawer.el.isConnected && !inside, 'a press inside the drawer is left alone');
  wrap.listeners.mousedown.forEach(fn => fn({ target: wrap, preventDefault() { backdrop = true; } }));
  assert.ok(backdrop, 'the backdrop press cannot move focus to body');
  assert.equal(drawer.el.isConnected, false);
  assert.equal(focus.at(-1), trigger);
});
