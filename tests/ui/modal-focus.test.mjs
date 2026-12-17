import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import vm from 'node:vm';

// A deterministic focus/clock probe. The real browser suite owns CSS, tab order and redraw checks.
function probe() {
  const timers = [], focus = [], handlers = {};
  class Element {
    constructor(tag) { this.tagName = tag.toUpperCase(); this.children = []; this.tabIndex = 0; }
    appendChild(node) { this.children.push(node); node.parentNode = this; }
    remove() { this.parentNode.children = this.parentNode.children.filter(c => c !== this); this.parentNode = null; }
    get isConnected() { return this === document.body || !!this.parentNode?.isConnected; }
    contains(node) { return this === node || this.children.some(c => c.contains(node)); }
    addEventListener() {}
    setAttribute(key, value) { if (key === 'id') this.id = value; }
    closest() { return null; }
    matches(selector) { return selector === ':disabled' ? this.disabled : selector.split(',').includes(this.tagName.toLowerCase()); }
    getClientRects() { return this.isConnected ? [{}] : []; }
    querySelectorAll() { return this.children.flatMap(c => [c, ...c.querySelectorAll()]).filter(c => c.matches('input,button')); }
    querySelector() { return this.querySelectorAll().find(c => c.matches('input')); }
    focus() { focus.push(this); document.activeElement = this; }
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
    MutationObserver: class { observe() {} disconnect() {} }, setTimeout: fn => timers.push(fn),
  });
  const trigger = ST.ui.btn('Edit', { id: 'edit-rule-1' });
  document.body.appendChild(trigger);
  trigger.focus();
  return { trigger, focus, open: onClose => ST.ui.modal({ title: 'Test', body: ST.ui.h('input'), onClose }),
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
