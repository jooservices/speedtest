import { test } from 'node:test';
import assert from 'node:assert/strict';
import { byLength, englishMatcher, findLeftOverEnglish } from '../lib/left-over-english.mjs';
import { viEntries } from '../lib/vi.mjs';

const UNITS = ['Speedtest', 'Ookla', 'LibreSpeed', 'Telegram', 'Slack', 'Webhook', 'Mbps', 'Gbps', 'Kbps', 'ms', 'KB', 'MB', 'GB', 'TB', 'UTC'];

// The owner strings the scenario really collects: node names, labels, plans, ISPs and the words inside
// alert events. "offline" appears on its own, which is what made the phrase "Node offline" dangerous.
const OWNER = ['VM1', 'VM2', 'Viettel', 'VNPT', 'Viettel Fast 50', 'offline', 'online', 'failed', 'ookla'];

function matcher(phrases, owner = OWNER) {
  return englishMatcher(phrases, { allowed: byLength([...owner, ...UNITS]), units: byLength(UNITS) });
}

test('a phrase that contains a unit is still matched: cutting only the candidate hid it', () => {
  const english = matcher(['Day (UTC)', 'Always Mbps', 'Calendar buckets use UTC.']);
  assert.equal(english('Day (UTC)'), true);
  assert.equal(english('Always Mbps'), true);
  assert.equal(english('Calendar buckets use UTC.'), true);
  assert.equal(english('Ngày (UTC)'), false, 'the Vietnamese text is not English');
});

test('an owner string cannot chop a phrase into a fragment that matches anything', () => {
  const english = matcher(['Node offline', 'Node back online']);
  assert.equal(english('Node'), false, '"Node" is the dashboard\'s own word, not left-over English');
  // The price of protecting the owner's data, stated here so nobody reads more into the scenario than it
  // proves: "offline" is one of the owner's own strings, so it is cut out of the text before the
  // comparison, and a phrase built around it can no longer be matched. Keeping it matchable would mean
  // not cutting owner data, which is what reported the dashboard's own "Node" as English.
  assert.equal(english('Node offline'), false, 'a phrase containing an owner string is out of reach, by design');
});

test('a phrase whose own words are owner data is out of reach, and that is the stated limit', () => {
  const english = matcher(['Download below limit'], ['Download']);
  assert.equal(english('Download below limit'), false, 'the owner string is cut out of the text first');
  assert.equal(matcher(['Download below limit'], [])('Download below limit'), true, 'with no such owner string it is reported');
});

test('owner data is never reported, whole or in part', () => {
  const english = matcher(['Nodes', 'Download below limit']);
  for (const value of ['VM1', 'Viettel Fast 50', 'VNPT', 'VM1 · Viettel']) assert.equal(english(value), false, value);
});

test('a single English word must be the whole text, a longer phrase may sit inside one', () => {
  const english = matcher(['Nodes', 'Download below limit']);
  assert.equal(english('Nodes'), true);
  assert.equal(english('Nodes of the fleet'), false, 'a single word does not match inside a longer text');
  assert.equal(english('Alert: Download below limit on VM1'), true, 'a phrase is found inside a longer text');
});

test('a phrase with placeholders counts only with two literal words beside them', () => {
  const english = matcher(['{name} was turned on', '{count} {unit}']);
  assert.equal(english('The alert was turned on'), true, 'the placeholder stands for the text before it');
  assert.equal(english('5 nodes'), false, 'a phrase whose literal part is too short is not a rule');
  // Product names are cut like units, so a value that is one of them leaves nothing for the placeholder.
  assert.equal(english('Webhook was turned on'), false, 'the cut leaves "was turned on", which the pattern needs a value before');
});

test('empty, blank and unit-only texts are never reported', () => {
  const english = matcher(['Nodes']);
  for (const value of ['', '   ', 'Mbps', 'UTC', 'ms']) assert.equal(english(value), false, JSON.stringify(value));
});

test('findLeftOverEnglish reports each candidate once, with its kind, and keeps the raw text', () => {
  const candidates = [
    { kind: 'text', value: '  Nodes  ' },
    { kind: 'text', value: 'Nodes' },
    { kind: 'aria-label', value: 'Nodes' },
    { kind: 'placeholder', value: 'Ngày (UTC)' },
    { kind: 'title', value: '' },
  ];
  assert.deepEqual(findLeftOverEnglish(candidates, ['Nodes', 'Day (UTC)'], { allowed: byLength([...OWNER, ...UNITS]), units: byLength(UNITS) }),
    ['text "Nodes"', 'aria-label "Nodes"']);
});

test('byLength removes blanks and duplicates and puts the longest first', () => {
  assert.deepEqual(byLength(['ms', '', 'Mbps', 'ms', null, 'Gbps']), ['Mbps', 'Gbps', 'ms']);
});

test('against the whole real dictionary: unit-bearing phrases are reported and the dashboard word is not', () => {
  const phrases = viEntries().filter(([english, vietnamese]) => english.trim() && english !== vietnamese).map(([english]) => english);
  const withUnit = phrases.filter(phrase => UNITS.some(unit => phrase.includes(unit)));
  assert.ok(withUnit.length >= 10, `expected several dictionary phrases to contain a unit, found ${withUnit.length}`);
  const english = matcher(phrases);
  assert.equal(english('Node'), false, 'the dashboard word stays unreported against the whole real dictionary');
  // Only the phrases that hold no owner string can be reported; the rest are the stated limit above.
  const reachable = withUnit.filter(phrase => !OWNER.some(owner => phrase.includes(owner)));
  assert.ok(reachable.length >= 10, `expected reachable unit-bearing phrases, found ${reachable.length}`);
  for (const phrase of reachable) assert.equal(english(phrase), true, `the English phrase ${JSON.stringify(phrase)} must be reported`);
});
