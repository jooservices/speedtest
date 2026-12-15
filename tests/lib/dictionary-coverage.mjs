import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import vm from 'node:vm';

// Finds the translation calls in the browser UI sources and checks their literal keys against the Vietnamese
// dictionary. One pass reads comments, strings and calls in source order, so a comment or a string that only
// mentions tr( is consumed as a whole and never scanned. A call whose first argument is not one plain literal is
// reported as dynamic, so the test can pin that list.
const TOKEN = new RegExp([
  '//[^\\n]*|/\\*[\\s\\S]*?\\*/', // comment
  "'(?:\\\\.|[^'\\\\\\n])*'|\"(?:\\\\.|[^\"\\\\\\n])*\"|`(?:\\\\.|[^`\\\\])*`", // string
  '(?<![\\w$.])(?:tr|translate|ST\\.i18n\\.t)\\s*\\(\\s*' // call and its opening
].join('|'), 'g');
const LITERAL = /('(?:\\.|[^'\\\n])*'|"(?:\\.|[^"\\\n])*"|`(?:\\.|[^`\\$]|\$(?!\{))*`)\s*[,)]/y;
// No call argument in the UI sources contains an escape today, so only the simple ones are decoded.
const decode = body => body.replace(/\\(.)/g, (_, char) => (char === 'n' ? '\n' : char === 't' ? '\t' : char));

// scanSources checks sources ({ name, text }) against a dictionary (English key to any value).
export function scanSources(sources, dictionary) {
  const report = { calls: 0, missing: [], dynamic: [], message: '' };
  for (const { name, text } of sources) {
    for (const match of text.matchAll(TOKEN)) {
      if (!/^(tr|translate|ST)/.test(match[0])) continue;
      const start = match.index + match[0].length;
      const line = text.slice(0, match.index).split('\n').length;
      LITERAL.lastIndex = start;
      const literal = LITERAL.exec(text);
      report.calls++;
      if (!literal) { report.dynamic.push({ file: name, line, snippet: text.slice(start, start + 40).split('\n')[0].trim() }); continue; }
      const key = decode(literal[1].slice(1, -1));
      if (!Object.hasOwn(dictionary, key)) report.missing.push({ file: name, line, key });
    }
  }
  report.message = report.missing.map(item => `Missing Vietnamese entry ${JSON.stringify(item.key)} (${item.file}:${item.line}).`).join('\n');
  return report;
}

// loadVietnameseDictionary runs the real i18n-vi.js and keeps the entries it hands to ST.i18n.add, the same object ST.i18n holds.
export function loadVietnameseDictionary(source) {
  const entries = Object.create(null);
  const add = (_language, values) => Object.assign(entries, values);
  vm.runInContext(source, vm.createContext({ window: { ST: { i18n: { add } } } }));
  return entries;
}

function* jsFiles(directory, prefix = '') {
  for (const entry of readdirSync(directory, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
    if (entry.isDirectory()) yield* jsFiles(join(directory, entry.name), `${prefix}${entry.name}/`);
    else if (entry.name.endsWith('.js') && entry.name !== 'i18n-vi.js') yield `${prefix}${entry.name}`;
  }
}

// scanUiDirectory scans every script under the UI js directory except the dictionary itself.
export function scanUiDirectory(jsDirectory) {
  const dictionary = loadVietnameseDictionary(readFileSync(join(jsDirectory, 'i18n-vi.js'), 'utf8'));
  const sources = [...jsFiles(jsDirectory)].map(name => ({ name, text: readFileSync(join(jsDirectory, name), 'utf8') }));
  return { ...scanSources(sources, dictionary), files: sources.length };
}
