import { readFileSync } from 'node:fs';
import vm from 'node:vm';

// The Vietnamese words of the UI, read from the dictionary file the browser loads, so a test names a control in the
// language of the page without spelling the translation twice.
const entries = {};
const source = readFileSync(new URL('../../ui/assets/js/i18n-vi.js', import.meta.url), 'utf8');
vm.runInContext(source, vm.createContext({ window: { ST: { i18n: { add: (_language, values) => Object.assign(entries, values) } } } }));

// vi returns the Vietnamese text of an English UI text, with its {placeholders} filled; a text without an entry is returned as is.
export function vi(key, values = {}) {
  return (entries[key] ?? key).replace(/\{([A-Za-z][A-Za-z0-9_]*)\}/g, (placeholder, name) => (name in values ? String(values[name]) : placeholder));
}

// viEntries returns the English text and the Vietnamese text of every dictionary entry, for a check that no English is left on a page.
export function viEntries() { return Object.entries(entries); }
