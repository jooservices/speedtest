import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { runInNewContext } from 'node:vm';

class Element {
  constructor(tag) {
    this.tag = tag;
    this.children = [];
    this.attributes = new Map();
    this.events = new Map();
    this.className = '';
    this.style = {};
    this.classList = {
      contains: name => this.className.split(' ').includes(name),
      add: name => { if (!this.classList.contains(name)) this.className += ' ' + name; },
      remove: name => { this.className = this.className.split(' ').filter(value => value !== name).join(' '); },
      toggle() {},
    };
  }

  appendChild(child) { this.children.push(child); return child; }
  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  getAttribute(name) { return this.attributes.get(name) ?? null; }
  addEventListener(name, handler) { this.events.set(name, handler); }
  removeEventListener(name) { this.events.delete(name); }
  click() { this.events.get('click')?.(); }
  querySelectorAll(tag) {
    return this.children.flatMap(child => [...(child.tag === tag ? [child] : []), ...child.querySelectorAll(tag)]);
  }

  get textContent() { return this.text ?? this.children.map(child => child.textContent).join(''); }
}

function settingsPage(language) {
  const settings = { language, theme: 'dark', range: '6h' };
  let root;
  let dispose;
  const ST = {
    can: { write: () => true },
    settings: () => settings,
    setSettings: patch => { Object.assign(settings, patch); return Promise.resolve(); },
    ranges: { '6h': 21600000 },
    rangeLabels: { '6h': 'Last 6 hours' },
    refresh() {
      dispose?.();
      root = new Element('main');
      dispose = ST.pages.settings(root);
    },
  };
  const document = {
    createElement: tag => new Element(tag),
    createElementNS: (_, tag) => new Element(tag),
    createTextNode: text => Object.assign(new Element('#text'), { text }),
    addEventListener() {},
    getElementById() { return null; },
  };
  const browser = { document, Node: Element, window: { ST, addEventListener() {}, removeEventListener() {} } };
  const files = ['i18n', 'i18n-vi', 'ui', 'pages/settings'];
  // Run the real renderers with a small DOM shim and no network or browser process.
  const source = files.map(file => readFileSync(new URL(`../../ui/assets/js/${file}.js`, import.meta.url), 'utf8')).join('\n');
  runInNewContext(source, browser);
  ST.ui.toast = () => {};
  ST.i18n.setLanguage(language);
  ST.refresh();
  return { ST, settings, get root() { return root; } };
}

function checkSelection(group, active) {
  assert.equal(group.getAttribute('role'), 'tablist');
  group.children.forEach((button, index) => {
    assert.equal(button.tag, 'button');
    assert.equal(button.getAttribute('type'), 'button');
    assert.equal(button.getAttribute('role'), 'tab');
    assert.equal(button.getAttribute('aria-selected'), index === active ? 'true' : 'false');
    assert.equal(button.classList.contains('on'), index === active);
  });
}

const en = ['General', 'Speed test', 'Location', 'Notifications', 'Data', 'Bandwidth', 'Access', 'Activity log', 'Delivery history'];
const vi = ['Chung', 'Kiểm tra tốc độ', 'Vị trí', 'Thông báo', 'Dữ liệu', 'Băng thông', 'Truy cập', 'Nhật ký hoạt động', 'Lịch sử gửi'];
for (const [language, labels, theme] of [['en', en, ['Dark', 'Light']], ['vi', vi, ['Tối', 'Sáng']]]) {
  test(`AC1 AC2 Settings tabs expose exactly one selected tab on mount, activation and redraw (${language})`, () => {
    const page = settingsPage(language);
    const tabs = () => page.root.children[1].children[0];
    assert.deepEqual(tabs().children.map(button => button.textContent), labels);
    checkSelection(tabs(), 0);

    const before = page.root;
    tabs().children[1].click();
    assert.notEqual(page.root, before);
    assert.ok(page.root.textContent.includes(page.ST.i18n.t('Speed test program')));
    checkSelection(tabs(), 1);
    page.ST.refresh();
    checkSelection(tabs(), 1);
  });

  test(`AC1 AC2 Settings theme exposes exactly one selected option on mount, activation and redraw (${language})`, () => {
    const page = settingsPage(language);
    const segment = () => page.root.querySelectorAll('div').find(element => element.classList.contains('seg'));
    assert.deepEqual(segment().children.map(button => button.textContent), theme);
    checkSelection(segment(), 0);

    segment().children[1].click();
    assert.equal(page.settings.theme, 'light');
    checkSelection(segment(), 1);
    page.ST.refresh();
    checkSelection(segment(), 1);
  });
}
