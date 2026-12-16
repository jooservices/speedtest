// Decides whether a text taken from the page still reads as English. The browser collects the candidate
// texts; this module does the matching, so the rule that an acceptance criterion depends on can be tested
// on its own instead of only through a browser run.
//
// Two different cuts, and they must stay different:
//   - a CANDIDATE is cut at the owner's own data as well as at the units and product names, because the
//     owner's node names, labels, plans and ISPs are not English to translate;
//   - a DICTIONARY PHRASE is cut at the units and product names ONLY. Cutting it at the owner's data as
//     well lets one owner string chop a phrase down to a fragment that then matches anything: with
//     "offline" among the owner strings, the phrase "Node offline" became "Node" and the dashboard's own
//     "Node" was reported as left-over English.
// Cutting neither side was the original defect: 17 dictionary entries contain a unit or a product name,
// for example "Day (UTC)", and none of them could ever match, so an untranslated sentence of that shape
// went unreported.
//
// Single words must match the whole text; a longer phrase may sit inside a longer text; a phrase with
// {placeholders} counts only when two literal words of at least two letters remain beside them.

const escape = text => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

const cutWith = (list, text) => list.reduce((rest, item) => rest.split(item).join(' '), text).replace(/\s+/g, ' ').trim();

// byLength sorts the longest first, so a longer string is cut before one of its own substrings.
export const byLength = list => [...new Set(list.filter(Boolean))].sort((a, b) => b.length - a.length);

// englishMatcher returns a predicate: does this raw text still read as one of the English phrases?
export function englishMatcher(phrases, { allowed = [], units = [] } = {}) {
  const exact = new Set(), inside = [];
  for (const phrase of phrases) {
    const text = cutWith(units, String(phrase).trim().replace(/\s+/g, ' '));
    if (!text) continue;
    if (/\{[A-Za-z]/.test(text)) {
      if ((text.replace(/\{[^}]*\}/g, ' ').match(/[A-Za-z]{2,}/g) || []).length >= 2) {
        exact.add(new RegExp('^' + escape(text).replace(/\\\{[A-Za-z][A-Za-z0-9_]*\\\}/g, '.+?') + '$'));
      }
    } else if (text.includes(' ') && /[A-Za-z]{3}/.test(text)) {
      inside.push(text); exact.add(text);
    } else {
      exact.add(text);
    }
  }
  return raw => {
    const text = cutWith(allowed, String(raw));
    if (!text) return false;
    for (const item of exact) if (typeof item === 'string' ? item === text : item.test(text)) return true;
    return inside.some(item => text.includes(item));
  };
}

// findLeftOverEnglish reports each candidate that still reads as English, as "<kind> \"<value>\"", once.
// A candidate is { kind, value }: kind is 'text', 'aria-label', 'title' or 'placeholder'.
export function findLeftOverEnglish(candidates, phrases, options) {
  const english = englishMatcher(phrases, options);
  const found = [];
  for (const { kind, value } of candidates) {
    if (value && value.trim() && english(value)) found.push(`${kind} "${value.trim()}"`);
  }
  return [...new Set(found)];
}
