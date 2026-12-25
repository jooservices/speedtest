// Maps every operation of docs/openapi.yaml to executable test evidence and fails when one has none.
// Evidence is a call to an observed request helper outside comments and skipped tests whose own arguments carry the
// route: fetch/api.request (default GET), verb-named helpers (get, put, dashboardGet, postJSON, ...) and helpers taking
// the verb as an argument (do, call, owner, request, http.NewRequest, ...), which prove nothing without a literal verb.
// Its verb plus the literal-first resolved path give
// method + operationId. A bare identifier argument stands for its nearest string binding (x := "...", const x = '...')
// in the same top-level func/function/test; range variables, fields and parameters are never resolved.
// Comments, string contents, response matchers and unused fixture URLs prove nothing. Only the route-position argument
// counts, with its query cut: the one right after a literal verb; for fetch/api.request and receiver calls the first;
// for bare verb-named helpers the first after leading harness arguments (unbound identifiers, identifiers bound to
// route-free strings, empty literals), which after a skip must be route-shaped or bound to a route. When it does not
// resolve, a route in a body or option argument proves nothing. fetch/api.request options must be one inline object
// literal without top-level spread, computed or accessor keys, or a repeated method key, else the verb is unknown.
// Residual: a bare helper whose unresolved target is followed by a path-shaped string body credits that path. A binding ends at its value; a plain literal reassignment
// (x = '...') rebinds it, compound (+=), multi-name or non-literal assignment drop it, and a parameter of the same name
// shadows it only inside that function's block or expression body (a newline ends one only where JS would insert a
// semicolon, never at a comma inside a regex literal). A call in the route argument or its binding (stub('/x'), '/x/' + f()) is opaque and proves nothing,
// except fmt.Sprintf, a Go segment formatter (strconv.Itoa/FormatInt/FormatUint, url.PathEscape) filling one whole
// segment after a literal ending in '/' ("/x/" + strconv.Itoa(id)), or any call after a literal '?' (query, cut anyway);
// an allowed call's own arguments must be route-free (fmt.Sprintf: after its format). A bare identifier or binding
// after '/' is assumed to fill one segment, unchecked. const/let collection receivers (x = new Map()) are scoped to
// their whole block from its opening brace (TDZ: a helper defined before the declaration sees them); bare-assigned or
// var ones to the whole file.
// Braces scope bindings: a block's own declarations and any write inside a nested function body end with that block;
// other writes inside a block (an if/loop body may not run) drop the binding after the block.
// A const/let declared later at the own level of a block still open at the call site shadows (TDZ) an outer binding of
// that name across the whole block, closures included (var/function/class hoisting is not modelled; an inner rebinding is dropped too).
// Skips: .skip/.todo/.fixme, {skip|todo: true|'reason'}, Go tests starting with t.Skip. Not proven (needs reachability):
// that a helper is called, that a conditional skip is not taken, that a request is served, or its status.
// Verb-named methods count only on a request/api/client receiver: nock(...).get, http.get, router.get and mock.get
// register mocks or routes. A fetch/api.request target built with a nested Request(...) leaves the verb unknown.
// A user-defined non-HTTP get/post/put/patch method on those receivers remains a residual risk.
// Usage: node scripts/test-matrix.mjs [--write] [--missing] [--root dir]
//   --write regenerates docs/test-matrix.md; --missing lists non-evidence mentions of each missing operation.
import { readFileSync, writeFileSync, readdirSync, statSync, existsSync } from 'node:fs';
import { join, relative } from 'node:path';
import { pathToFileURL } from 'node:url';
import YAML from 'yaml';

const METHODS = ['get', 'post', 'put', 'patch', 'delete'];
export const loadOps = root => Object.entries(YAML.parse(readFileSync(join(root, 'docs/openapi.yaml'), 'utf8')).paths)
  .flatMap(([path, item]) => METHODS.filter(m => item[m]).map(m => ({ method: m.toUpperCase(), path, id: item[m].operationId })));

function walk(root, dir = root, out = []) {
  for (const name of readdirSync(dir)) {
    if (['node_modules', '.git', '.tmp', 'vendor'].includes(name)) continue;
    const full = join(dir, name), st = statSync(full);
    if (st.isDirectory()) walk(root, full, out);
    else if (/_test\.go$/.test(name) || /^tests\/.*\.(mjs|sql)$/.test(relative(root, full))) out.push(full);
  }
  return out;
}
const QUOTES = '\'"`';
// Request helpers observed executing in the test tree; response(), waitForResponse and asserts are not requests.
const CALL = /\b(fetch|api\.request|request|do|call|owner|withTestOwner|serveAuthTestRequest|ingestRequest|http\.NewRequest(?:WithContext)?|httptest\.NewRequest|dashboardGet|getProvidersAt|postJSON|get|post|put|patch|delete)\s*\(/gi;
const FIXED = { get: 'GET', dashboardget: 'GET', getprovidersat: 'GET', post: 'POST', postjson: 'POST', put: 'PUT', patch: 'PATCH', delete: 'DELETE' };
const DEFAULT_GET = new Set(['fetch', 'api.request']);
// Receivers of verb-named methods that issue requests; others (nock(...).get, http.get, router.get, mock.get) register mocks.
const CLIENT = /^(?:request|api|client)$/i;
const VERB_ARG = /^(?:http\.Method([A-Za-z]+)|["'`](GET|POST|PUT|PATCH|DELETE)["'`])$/;
// Not requests: the delete operator/builtin and get-style calls on collections, headers and query params.
const NON_HTTP = /(?:^|[^\w.])delete\s*\($|\bnew\s+(?:Map|Set|WeakMap|WeakSet|URLSearchParams|Headers|FormData)\s*\([^()]*\)\s*\.\s*\w+\s*\($|\b(?:searchParams|headers|params)\s*\.\s*\w+\s*\($/;
const COLLECTION = /(\b(?:const|let)\s+)?\b(\w+)\s*=\s*new\s+(?:Map|Set|WeakMap|WeakSet|URLSearchParams|Headers|FormData)\b/g;
const SKIPPED = /\b(?:test|it|describe)(?:\.describe)?\.(?:skip|todo|fixme)\s*\(|\b(?:test|it|describe)\s*\((?=[^(){}]*,\s*\{[^{}]*\b(?:skip|todo)\s*:\s*(?:true\b|["'`]))|\bfunc\s+Test\w*\s*\(\s*\w+\s+\*testing\.T\s*\)\s*\{(?=\s*\w+\.Skip(?:f|Now)?\s*\()/;
// ${expr}, "a/"+id+"/b", "a/"+id and %s/%d/%v each stand for one path segment.
const PLACEHOLDER = /\$\{[^}]*\}|["'`]\s*\+\s*[\w.[\]()]+\s*\+\s*["'`]|["'`]\s*\+\s*[\w.[\]()]+|%[sdv]/g;
const ROUTE = /\/[\w.{}%~-]+(?:\/[\w.{}%~-]+)*/g;

// Go test files: backtick strings are raw and there are no regex literals. Set by evidence() for one scan.
let rawBackticks = false;

// Index after the string or template opening at i. A template's ${...} expression is scanned as code, so a nested
// string or template inside it never ends the outer one. Iterative, linear in the text, no recursion.
// A Go backtick string is raw: it ends at the next backtick. holes, when given, receives [start, end] of each
// top-level ${...} of a template (end is missing when unterminated), so request search can read its code.
function skipString(text, i, holes) {
  if (rawBackticks && text[i] === '`') {
    const close = text.indexOf('`', i + 1);
    return close < 0 ? text.length : close + 1;
  }
  const open = [text[i]];
  let j = i + 1, code = '';
  while (j < text.length && open.length) {
    const top = open.at(-1), c = text[j];
    if (top === '{') {
      // Comments and regex literals in interpolation code can hide braces and quotes; code is the bounded recent source of this interpolation.
      const skip = commentEnd(text, j), re = skip < 0 ? regexEnd(text, j, code) : -1;
      if (skip >= 0 || re >= 0) { if (re >= 0) code = (code + '/').slice(-1000); j = skip >= 0 ? skip : re; continue; }
      if (c === '{' || QUOTES.includes(c)) open.push(c);
      else if (c === '}') { open.pop(); if (holes && open.length === 1) holes.at(-1).push(j); }
      code = (code + c).slice(-1000);
      j++;
    } else if (c === top) { open.pop(); j++; }
    else if (c === '\\') j += 2;
    else if (top === '`' && c === '$' && text[j + 1] === '{') { open.push('{'); j += 2; code = ''; if (holes && open.length === 2) holes.push([j]); }
    else j++;
  }
  return j;
}
function commentEnd(text, i) {
  const two = text.slice(i, i + 2);
  if (two === '//') { const nl = text.indexOf('\n', i); return nl < 0 ? text.length : nl; }
  if (two === '/*') { const end = text.indexOf('*/', i + 2); return end < 0 ? text.length : end + 2; }
  return -1;
}
// After a postfix ++/-- (a run of exactly two) a '/' divides; after the ')' closing an if/while/for head it opens a regex.
const POSTFIX = /(?<!\+)\+\+$|(?<!-)--$/;
const CONTROL_HEAD = /(?<![\w$.])(?:if|while|for(?:\s+await)?)\s*$/;
// Scans back at most 1000 chars from the ')' ending text to its '(' and tests the keyword before it; callers pass text whose strings and regex bodies are already blanked.
function closesControlHead(text) {
  for (let k = text.length - 1, depth = 0; k >= 0 && text.length - k <= 1000; k--) {
    if (text[k] === ')') depth++;
    else if (text[k] === '(' && --depth === 0) {
      const start = Math.max(0, k - 200);
      const head = CONTROL_HEAD.exec(text.slice(start, k));
      if (!head) return false;
      let previous = start + head.index - 1;
      while (previous >= 0 && /\s/.test(text[previous])) previous--;
      return text[previous] !== '.' && text[previous] !== '#';
    }
  }
  return false;
}
// A keyword right after '.' or '#' (whitespace allowed between) is a member name, not a keyword: `value . return / 2` divides.
const MEMBER_KEYWORD = /[.#]\s*(?:await|new|typeof|void|delete|in|instanceof|return|yield|case)\s*$/;
function operandPosition(before) {
  const tail = before.trimEnd().slice(-200);
  if (POSTFIX.test(tail) || MEMBER_KEYWORD.test(tail)) return false;
  return OPERAND_NEXT.test(tail) || (tail.endsWith(')') && closesControlHead(before.trimEnd()));
}
// Index after a regex literal opening at i in operand position (judged from the text scanned so far, strings blanked), else -1.
function regexEnd(text, i, before) {
  if (rawBackticks || text[i] !== '/' || !operandPosition(before)) return -1;
  REGEX_LITERAL.lastIndex = i;
  return REGEX_LITERAL.test(text) ? REGEX_LITERAL.lastIndex : -1;
}
export function stripComments(text) {
  // blank mirrors out with string contents and regex bodies blanked (as mask does), so paren scans never see them.
  let out = '', blank = '', i = 0;
  while (i < text.length) {
    const quoted = QUOTES.includes(text[i]);
    const end = quoted ? -1 : commentEnd(text, i);
    const re = end < 0 && !quoted ? regexEnd(text, i, blank) : -1;
    const next = quoted ? skipString(text, i) : end >= 0 ? end : re >= 0 ? re : i + 1;
    const chunk = text.slice(i, next);
    out += end >= 0 ? ' ' : chunk;
    blank += end >= 0 ? ' ' : quoted ? chunk[0] + ' '.repeat(Math.max(0, chunk.length - 2)) + (chunk.length > 1 ? chunk.at(-1) : '') : re >= 0 ? '/' + ' '.repeat(chunk.length - 1) : chunk;
    i = next;
  }
  return out;
}
function callArgs(text, start, open = '(', close = ')') {
  let depth = 1, i = start;
  while (i < text.length && depth > 0) {
    if (QUOTES.includes(text[i])) { i = skipString(text, i); continue; }
    depth += text[i] === open ? 1 : text[i] === close ? -1 : 0;
    i++;
  }
  return text.slice(start, depth ? i : i - 1);
}
function dropSkipped(code) {
  let out = code, masked = mask(code);
  for (let m = SKIPPED.exec(masked); m; m = SKIPPED.exec(masked)) {
    const start = m.index + m[0].length, open = m[0].at(-1);
    const end = start + callArgs(masked, start, open, open === '{' ? '}' : ')').length + 1;
    out = out.slice(0, m.index) + out.slice(end);
    masked = masked.slice(0, m.index) + masked.slice(end);
  }
  return out;
}
// Same-length copy with string contents blanked, so names inside strings never match as calls. With search set (request
// search only), the code of a template's ${...} interpolations stays visible with its comments blanked and its own
// strings, templates and regex bodies blanked, so a call executed there is found; argument parsers use the default.
function mask(code, search = false) {
  let out = '', i = 0;
  while (i < code.length) {
    const comment = search && code[i] === '/' ? commentEnd(code, i) : -1;
    if (comment >= 0) { out += code.slice(i, comment).replace(/[^\n]/g, ' '); i = comment; continue; }
    const re = regexEnd(code, i, out);
    if (re >= 0) { out += '/' + ' '.repeat(re - i - 1); i = re; continue; }
    if (!QUOTES.includes(code[i])) { out += code[i++]; continue; }
    const holes = [], j = Math.min(skipString(code, i, search ? holes : undefined), code.length);
    out += holes.length ? maskTemplate(code, i, j, holes) : code[i] + ' '.repeat(Math.max(0, j - i - 2)) + (j - i > 1 ? code[j - 1] : '');
    i = j;
  }
  return out;
}
// A template whose ${...} code stays visible: text blanked, each interpolation masked as code in search mode.
function maskTemplate(code, i, j, holes) {
  let out = code[i], k = i + 1;
  for (const [a, b] of holes) {
    const end = b ?? j;
    out += ' '.repeat(Math.max(0, a - 2 - k)) + '${' + mask(code.slice(a, end), true);
    k = end;
    if (b !== undefined) { out += '}'; k = b + 1; }
  }
  return k < j ? out + ' '.repeat(Math.max(0, j - 1 - k)) + code[j - 1] : out;
}
function splitArgs(args, separator = ',') {
  const masked = mask(args), out = [];
  let depth = 0, from = 0, i = 0;
  while (i < masked.length) {
    if (QUOTES.includes(masked[i])) { i = skipString(masked, i); continue; }
    if ('([{'.includes(masked[i])) depth++;
    else if (')]}'.includes(masked[i])) depth--;
    else if (masked[i] === separator && !depth) { out.push(args.slice(from, i).trim()); from = i + 1; }
    i++;
  }
  return [...out, args.slice(from).trim()];
}
const ROUTE_ARG = /^(?:[\w.]+\s*\+\s*)?(["'`])(?:\$\{[^{}]*\})?(?:\/|\w+:\/\/)/;
function routeArg(parts, bound) {
  const at = parts.findIndex(p => !/^(["'`])\1$/.test(p) && !(/^\w+$/.test(p) && !routesIn(bound.get(p) ?? '').length));
  return at === 0 || ROUTE_ARG.test(parts[at] ?? '') || bound.has(parts[at]) ? parts.slice(at, at + 1) : [];
}
// fetch/api.request verb: GET unless a top-level method option exists; unknown (null) when the target is a nested
// Request(...) (own init, which outer options may override), or options are not one inline object literal, have a
// top-level spread, or carry a non-literal method.
function defaultVerb(parts) {
  const opts = parts.slice(1).filter(Boolean);
  if (/\bRequest\s*\(/.test(parts[0]) || opts.length > 1 || opts.some(o => !/^\{[\s\S]*\}$/.test(o))) return null;
  const props = opts.length ? splitArgs(opts[0].slice(1, -1)) : [];
  const ms = props.filter(p => /^["'`]?method["'`]?\s*(?::|$)/.test(p)), m = ms[0];
  const lit = m && /^["'`]?method["'`]?\s*:\s*["'`]([A-Za-z]+)["'`]$/.exec(m);
  // Spread, computed, accessor or repeated keys could set the effective method: unknown.
  if (ms.length > 1 || props.some(p => /^(?:\.\.\.|\[|(?:get|set|async)\s)/.test(p)) || (m && !lit)) return null;
  return lit ? lit[1].toUpperCase() : 'GET';
}
// [verb, [route-position argument]] per the header rules; no other argument is consulted.
function request(name, args, bare, bound) {
  const key = name.toLowerCase(), parts = splitArgs(args);
  if (FIXED[key]) return [FIXED[key], bare ? routeArg(parts, bound) : parts.slice(0, 1)];
  if (DEFAULT_GET.has(key)) { const verb = defaultVerb(parts); return verb && [verb, parts.slice(0, 1)]; }
  const at = parts.findIndex(p => VERB_ARG.test(p)), v = VERB_ARG.exec(parts[at] ?? '');
  return v ? [(v[1] || v[2]).toUpperCase(), parts.slice(at + 1, at + 2)] : null;
}
export const routesIn = text => text.replace(/\b\w+:\/\/[^/\s"'`]+/g, '').replace(PLACEHOLDER, '{}').replace(/\?[^"'`\s]*/g, '').match(ROUTE) ?? [];
function routeScore(tpl, segs) {
  if (tpl.length !== segs.length) return -1;
  let score = 0;
  for (let i = 0; i < tpl.length; i++) {
    if (tpl[i] === segs[i]) score++;
    else if (!/^\{[^}]+\}$/.test(tpl[i]) || !segs[i]) return -1;
  }
  return score;
}
// Literal segments outrank template parameters; equal best scores are ambiguous and resolve to nothing.
export function resolveRoute(ops, route) {
  const head = route.split(/[?#]/)[0];
  let cut = head.length;
  while (cut > 0 && head[cut - 1] === '/') cut--;
  const segs = head.slice(0, cut).split('/');
  let best = null, top = -1, tie = false;
  for (const path of new Set(ops.map(o => o.path))) {
    const score = routeScore(path.split('/'), segs);
    if (score > top) [best, top, tie] = [path, score, false];
    else if (score === top && score >= 0) tie = true;
  }
  return top >= 0 && !tie ? best : null;
}
const SCOPE = /\n(?:func\b|(?:export\s+)?(?:async\s+)?function\b|test\s*\()/g;
const BINDING = /(?:\b(?:const|let|var)\s+(\w+)\s*=|\b(?<![\w,.])(\w+)\s*(?::=|=(?![=>])))\s*((?=["'`])(?:"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|`(?:\\.|[^`\\])*`|[^,;\n"'`])+)/dg;
// BINDING matches whose bare name (m[2]) follows a word, comma or dot across spaces/tabs; a rejected match resumes one char later, as a lookbehind failure would.
function* bindingMatches(text) {
  const re = new RegExp(BINDING);
  for (let m; (m = re.exec(text));) {
    if (m[2] !== undefined) {
      let i = m.index;
      while (i > 0 && (text[i - 1] === ' ' || text[i - 1] === '\t')) i--;
      if (i < m.index && i > 0 && /[\w,.]/.test(text[i - 1])) { re.lastIndex = m.index + 1; continue; }
    }
    yield m;
  }
}
// True when the func/function/arrow body after a parameter list ending at i is still open at the end of text (the
// call site), so its parameters shadow outer bindings only there. Expression bodies end at a top-level , or ; or a
// closing bracket, or a newline where JS would insert a semicolon (see asiEnds).
const BLOCK_BODY = /\s*\{/y;
// A newline at j ends the expression body started at i only after some body text not ending in an operator and before
// a line not opening with an operator, '.', '(', '[', '`', in or instanceof; doubtful cases keep the body open.
// A trailing prefix keyword (await, new, typeof, void, delete) or in/instanceof also continues the line.
const CONTINUED = /(?:[-+*\/%&|^!~=<>?:.]|(?<![\w$.])(?:await|new|typeof|void|delete|in|instanceof))\s*$/, CONTINUES = /\s*(?:[-+*\/%&|^=<>?:.([`]|(?:in|instanceof)\b)/y;
function asiEnds(text, i, j) {
  const body = text.slice(i, j);
  CONTINUES.lastIndex = j + 1;
  const continued = !MEMBER_KEYWORD.test(body) && CONTINUED.test(body);
  return body.trim() !== '' && !continued && !CONTINUES.test(text);
}
// A '/' in operand position (body start, after an operator, opening bracket or prefix keyword) opens a regex literal,
// which never spans lines; its commas and brackets are skipped. A misread division only keeps the body open longer.
const REGEX_LITERAL = /\/(?:\\.|\[(?:\\.|[^\]\\\n])*\]|[^\/\\\n\[])+\/[A-Za-z]*/y;
const OPERAND_NEXT = /(?:^|[-+*%&|^!~=<>?:,;(\[{]|(?<![\w$.])(?:await|new|typeof|void|delete|in|instanceof|return|yield|case))\s*$/;
// Index after the string or regex literal opening at j inside the expression body started at i, else -1.
function literalEnd(text, i, j) {
  if (QUOTES.includes(text[j])) return skipString(text, j);
  return text[j] === '/' ? regexEnd(text, j, text.slice(i, j)) : -1;
}
function openBody(text, i, arrow) {
  BLOCK_BODY.lastIndex = i;
  const brace = !arrow || BLOCK_BODY.test(text) ? text.indexOf('{', i) : -1;
  if (brace >= 0) return brace + 1 + callArgs(text, brace + 1, '{', '}').length >= text.length;
  if (!arrow) return true;
  let depth = 0, j = i;
  while (j < text.length) {
    const c = text[j], skip = literalEnd(text, i, j);
    if (skip >= 0) { j = skip; continue; }
    if ('([{'.includes(c)) depth++;
    else if (')]}'.includes(c) && --depth < 0) return false;
    else if (!depth && (c === ',' || c === ';' || (c === '\n' && asiEnds(text, i, j)))) return false;
    j++;
  }
  return true;
}
// Compound (+=), multi-name or non-literal reassignment and func/function/arrow parameters (while their body is open,
// see openBody) drop a binding.
const REBIND = /(?<![\w.])(\w+)\s*(?:(?::=|=(?![=>]))(?!\s*["'`])|(?:\*\*|<<|>>>?|&\^|\?\?|&&|\|\||[-+*\/%&|^])=)|(?<![\w.])(\w+(?:\s*,\s*\w+)+)\s*:?=(?![=>])|\bfunc\s*(?:\([^)]*\)\s*)?(?:\w+\s*)?\(([^)]*)\)|\bfunction\b\s*(?:\*\s*)?(?:\w+\s*)?\(([^)]*)\)|\(([^()]*)\)\s*=>|\b(\w+)\s*=>/g;
// Stack of brace frames over the masked text; each frame saves the prior binding ([value] or null) of names it changes.
function bindings(code, masked, at, loops) {
  let from = 0;
  for (const m of masked.slice(0, at).matchAll(SCOPE)) from = m.index;
  const text = masked.slice(from, at), out = new Map(), stack = [];
  const touch = n => { const f = stack.at(-1); if (f && !f.saved.has(n)) f.saved.set(n, out.has(n) ? [out.get(n)] : null); };
  const events = [...bindingMatches(text), ...text.matchAll(REBIND), ...text.matchAll(/[{}]/g)];
  for (const loop of loops) {
    if (from <= loop.start && loop.start < at && at < loop.end) {
      events.push({ index: loop.start - from, loopNames: loop.names });
    }
  }
  events.sort((a, b) => a.index - b.index || Number(Boolean(b.loopNames)) - Number(Boolean(a.loopNames)));
  for (const m of events) {
    if (m.loopNames) {
      for (const name of m.loopNames) { touch(name); out.delete(name); }
    } else if (m[0] === '{') {
      const head = text.slice(Math.max(...[';', '{', '}', '\n'].map(c => text.lastIndexOf(c, m.index - 1))) + 1, m.index);
      stack.push({ fn: /=>\s*$|\bfunc(?:tion)?\b/.test(head), saved: new Map(), decl: new Set() });
    } else if (m[0] === '}') {
      const f = stack.pop();
      for (const [n, prior] of f?.saved ?? []) {
        if (f.fn || f.decl.has(n)) { if (prior) out.set(n, prior[0]); else out.delete(n); continue; }
        // Ambiguous write: the enclosing frame inherits this frame's prior so it can still restore it.
        const up = stack.at(-1);
        if (up && !up.saved.has(n)) up.saved.set(n, prior);
        out.delete(n);
      }
    } else if (m.indices) {
      const n = m[1] || m[2];
      if (outsideLoopBinding(loops, from + m.index, at, n)) continue;
      touch(n);
      if (m[1] || /^\w+\s*:=/.test(m[0])) stack.at(-1)?.decl.add(n);
      // Fold what is known now: a later write to a name this value used must not change the binding.
      const raw = code.slice(from + m.indices[3][0], from + m.indices[3][1]);
      out.set(n, literalValue(raw, out) ?? raw);
    } else {
      // Parameters (groups 3-6) shadow only while their function body is open at the call site.
      const p = m.slice(3).findIndex(g => g !== undefined);
      if (p >= 0 && !openBody(text, m.index + m[0].length, p >= 2)) continue;
      for (const n of m.slice(1).find(g => g !== undefined)?.match(/\w+/g) ?? []) {
        if (outsideLoopBinding(loops, from + m.index, at, n)) continue;
        touch(n); out.delete(n);
      }
    }
  }
  for (const n of lateLexical(masked, at, loops)) out.delete(n);
  return out;
}
// A const/let declared after the call at the own level of an enclosing block shadows (TDZ) outer bindings of that
// name across the whole block, closures included; hoisted var, function and class declarations are not modelled.
const LEXICAL = /(?<![\w$.])(?:const|let)\s+(\w+)/y;
function declNames(masked, from, stop = masked.length) {
  const names = [], word = /[A-Za-z_$][\w$]*/y;
  let depth = 0, start = true;
  for (let i = from; i < stop; i++) {
    const c = masked[i];
    if (start && /[A-Za-z_$]/.test(c)) {
      word.lastIndex = i;
      const name = word.exec(masked)[0];
      names.push(name);
      i += name.length - 1;
      start = false;
    }
    else if ('([{'.includes(c)) { depth++; start = false; }
    else if (')]}'.includes(c)) { if (--depth < 0) break; }
    else if (depth) continue;
    else if (c === ';') break;
    else if (c === ',') start = true;
    else if (c === '\n' && !start && !/[=,+\-*\/?:&|.]\s*$/.test(masked.slice(from, i)) && !/^\s*[,.?:&|=+*\/]/.test(masked.slice(i))) break;
  }
  return names;
}
// Lexical declarations in a for head belong to the loop, including a single statement body.
const FOR_HEAD = /\bfor\s*(?:await\s*)?\(/g;
function loopScopes(masked) {
  const scopes = [];
  for (const m of masked.matchAll(FOR_HEAD)) {
    if (/[.#]$/.test(masked.slice(0, m.index).trimEnd())) continue;
    const start = m.index + m[0].length;
    const close = start + callArgs(masked, start).length;
    const lexical = /^\s*(?:const|let)\s+/.exec(masked.slice(start, close));
    if (!lexical) continue;
    // A simple identifier before in/of is the only name declared: `for (const k in o, url)` leaves url alone.
    const head = start + lexical[0].length, simple = /^([A-Za-z_$][\w$]*)\s+(?:in|of)(?![\w$])/.exec(masked.slice(head, close));
    const names = simple ? [simple[1]] : declNames(masked, head, close);
    let body = close + 1;
    while (/\s/.test(masked[body] ?? '')) body++;
    const end = loopStatementEnd(masked, body);
    scopes.push({ start, close, end, names });
  }
  return scopes;
}
// End of the statement at start: a block, an if / else-if / else chain, or a simple statement ended by ';' or ASI.
const IF_HEAD = /if\s*\(/y, ELSE = /else(?![\w$])/y;
function loopStatementEnd(masked, start) {
  if (masked[start] === '{') return start + 2 + callArgs(masked, start + 1, '{', '}').length;
  IF_HEAD.lastIndex = start;
  if (IF_HEAD.test(masked)) {
    const open = IF_HEAD.lastIndex;
    let body = open + callArgs(masked, open).length + 1;
    while (/\s/.test(masked[body] ?? '')) body++;
    const end = loopStatementEnd(masked, body);
    let next = end;
    while (/\s/.test(masked[next] ?? '')) next++;
    ELSE.lastIndex = next;
    if (!ELSE.test(masked)) return end;
    next = ELSE.lastIndex;
    while (/\s/.test(masked[next] ?? '')) next++;
    return loopStatementEnd(masked, next);
  }
  for (let i = start, depth = 0; i < masked.length; i++) {
    const c = masked[i];
    if ('([{'.includes(c)) depth++;
    else if (')]}'.includes(c) && --depth < 0) return i;
    else if (!depth && (c === ';' || (c === '\n' && asiEnds(masked, start, i)))) return i + 1;
  }
  return masked.length;
}
const loopAtHead = (loops, at) => loops.findLast(loop => loop.start <= at && at < loop.close);
function outsideLoopBinding(loops, position, at, name) {
  const loop = loops.findLast(scope => scope.start <= position && position < scope.end && scope.names.includes(name));
  return loop && at >= loop.end;
}
function lateLexical(masked, at, loops) {
  const names = new Set();
  for (let open = blockStart(masked, at), prev = at; masked[open] === '{' && open < prev; prev = open, open = blockStart(masked, open)) {
    const end = open + 1 + callArgs(masked, open + 1, '{', '}').length;
    for (let i = open + 1, depth = 0; i < end; i++) {
      if (masked[i] === '{') depth++;
      else if (masked[i] === '}') depth--;
      else if (!depth && i > at) {
        LEXICAL.lastIndex = i;
        const d = LEXICAL.exec(masked);
        // For-head declarations shadow only within their loop.
        if (d && !loopAtHead(loops, i)) for (const n of declNames(masked, i + d[0].length - d[1].length)) names.add(n);
      }
    }
  }
  return names;
}
// A call in a route argument or binding value is opaque (its result may be any route) unless it is fmt.Sprintf, a
// SEGMENT_CALL filling one whole segment (after a literal ending in '/', before the end or a literal starting with
// '/', '?' or '#'), or follows a literal '?' (query, cut by routesIn). Allowed calls must have route-free arguments
// (fmt.Sprintf: after its format), so no route nested in them is credited.
const SEGMENT_CALL = /^(?:strconv\.(?:Itoa|FormatInt|FormatUint)|url\.PathEscape)$/;
function opaqueCall(arg) {
  const masked = mask(arg), re = /(?<![\w.])([\w.]+)\s*\(/g;
  const query = arg.split('').findIndex((ch, k) => ch === '?' && masked[k] !== '?');
  for (let c; (c = re.exec(masked));) {
    const inner = arg.slice(re.lastIndex, re.lastIndex + callArgs(masked, re.lastIndex).length);
    const close = re.lastIndex + inner.length + 1, sprintf = c[1] === 'fmt.Sprintf';
    const segment = SEGMENT_CALL.test(c[1]) && /\/["'`]\s*\+$/.test(arg.slice(0, c.index).trimEnd())
      && /^(?:$|\+\s*["'`][\/?#])/.test(arg.slice(close).trimStart());
    if (!(sprintf || segment || (query >= 0 && c.index > query))) return true;
    if (routesIn(sprintf ? splitArgs(inner).slice(1).join(',') : inner).length) return true;
    re.lastIndex = close;
  }
  return false;
}
// Resolve a bound prefix only as a literal path or as an explicit protocol plus a host binding.
function inlinePrefix(arg, bound) {
  const lead = /^([A-Za-z_]\w*)\s*\+/.exec(arg);
  if (!lead || !bound.has(lead[1])) return arg;
  const value = bound.get(lead[1]), tail = arg.slice(lead[0].length);
  if (/^(["'`])https?:\/\/\1\s*\+\s*[A-Za-z_]\w*$/.test(value)) return tail;
  const prefix = literalValue(value, NONE);
  if (!prefix) return '';
  return (prefix + arg.slice(lead[1].length)).replace(/(["'`])\s*\+\s*(["'`])/g, '');
}
const LITERAL = /^(["'`])(?:\\.|(?!\1)[^\\])*\1$/;
// A binding is evaluated once, when recorded; names inside a captured value are never resolved again.
const NONE = new Map();
// One merged literal when expr is only top-level '+' of literals and bound names whose captured value is a literal, else null.
function literalValue(expr, bound) {
  const parts = splitArgs(expr.trim(), '+').map(p => {
    if (LITERAL.test(p)) return p;
    const v = /^[A-Za-z_]\w*$/.test(p) && bound.get(p);
    return typeof v === 'string' ? literalValue(v, NONE) : null;
  });
  return parts.every(Boolean) ? parts.reduce((a, b) => a.slice(0, -1) + b.slice(1, -1) + a[0]) : null;
}
// The whole argument is resolved, never its identifier substrings: a fully known concatenation becomes one path (an
// empty segment such as '//' is rejected), a lone bound name stands for its value, anything else is read as written.
function argRoutes(bound, candidates) {
  for (const args of candidates) {
    if (opaqueCall(args)) continue;
    const known = literalValue(args, bound);
    if (known) {
      const path = known.replace(/\b\w+:\/\//, '').split(/[?#]/, 1)[0];
      if (path.includes('//')) continue;
      const hit = routesIn(known);
      if (hit.length) return hit;
      continue;
    }
    const lone = /^[A-Za-z_]\w*$/.test(args.trim()) && bound.get(args.trim());
    const text = typeof lone === 'string' && !opaqueCall(lone) ? lone : inlinePrefix(args, bound);
    const found = routesIn(text);
    if (found.length) return found;
  }
  return [];
}
// Opening brace of the block enclosing at (0 at top level): a const/let binding is visible from there (TDZ).
function blockStart(masked, at) {
  let depth = 0, i = at;
  while (i > 0 && depth >= 0) {
    i--;
    depth += masked[i] === '}' ? 1 : masked[i] === '{' ? -1 : 0;
  }
  return depth < 0 ? i : 0;
}
// Collection names with their visible span [name, from, to]: a const/let declaration over the whole of its enclosing
// block, so a collection in one test never hides a same-named request receiver in another; a bare assignment or var
// (which may outlive its block) covers the whole file.
function collections(masked, loops) {
  return [...masked.matchAll(COLLECTION)].map(c => {
    if (!c[1]) return [c[2], 0, masked.length];
    const f = loopAtHead(loops, c.index);
    if (f) return [c[2], f.start, f.end];
    let depth = 0, i = c.index;
    for (; i < masked.length && depth >= 0; i++) depth += masked[i] === '{' ? 1 : masked[i] === '}' ? -1 : 0;
    return [c[2], blockStart(masked, c.index), i];
  });
}
// Operation IDs with executable request evidence in one test source.
// lang is 'go' for Go files (raw backtick strings, no regex literals) and 'js' otherwise.
export function evidence(ops, text, lang = 'js') {
  const prior = rawBackticks;
  rawBackticks = lang === 'go';
  try { return scanEvidence(ops, text); } finally { rawBackticks = prior; }
}
function scanEvidence(ops, text) {
  const code = dropSkipped(stripComments(text)), masked = mask(code), search = mask(code, true), ids = new Set();
  const loops = loopScopes(masked), cols = collections(masked, loops);
  // Calls are found in the request-search mask (interpolation code visible); scopes and bindings read masked.
  for (const m of search.matchAll(CALL)) {
    const end = m.index + m[0].length, before = search.slice(Math.max(0, m.index - 120), end);
    const recv = /\b(\w+)\s*\.\s*\w+\s*\($/.exec(before), bare = !/\.\s*\w+\s*\($/.test(before);
    if (NON_HTTP.test(before) || (recv && cols.some(([n, from, to]) => n === recv[1] && from < m.index && m.index < to))) continue;
    if (!bare && METHODS.includes(m[1].toLowerCase()) && !CLIENT.test(recv?.[1] ?? '')) continue;
    const bound = bindings(code, masked, m.index, loops);
    const argsEnd = end + callArgs(search, end).length;
    const req = request(m[1], code.slice(end, argsEnd), bare, bound);
    if (!req) continue;
    for (const path of argRoutes(bound, req[1]).map(r => resolveRoute(ops, r))) {
      const op = ops.find(o => o.path === path && o.method === req[0]);
      if (op) ids.add(op.id);
    }
  }
  return ids;
}
// Built-in controls, checked on every run, so a regression in helper recognition fails the gate.
const CONTROL_OPS = [{ method: 'GET', path: '/api/a/{id}', id: 'getA' }, { method: 'GET', path: '/api/a/export.csv', id: 'exportA' }, { method: 'POST', path: '/api/a', id: 'createA' }, { method: 'DELETE', path: '/api/b/{id}', id: 'deleteB' }, { method: 'GET', path: '/api/a', id: 'listA' }];
const CONTROLS = [
  ["func TestX(t *testing.T) { _ = `${`\n do(h, http.MethodGet, \"/api/a/export.csv\", \"\", nil)\n }", "exportA", "go"],
  ["`${await fetch('/api/a/export.csv')}`;", "exportA"],
  ["`${`${await fetch('/api/a/export.csv')}`}`;", "exportA"],
  ["`${`${\"fetch('/api/a/export.csv')\"}`}`;", ""],
  ["`${/* fetch('/api/a/export.csv') */ 'status'}`;", ""],
  ["const url = '/api/a/1'; const empty = {}; for (const key in empty, url) { await fetch(url); break; }", "getA"],
  ["const url = '/api/a/1'; const items = []; for (const key of (items, url)) { await fetch(url); break; }", "getA"],
  ["for (const request = new Map(); true;) if (false) break; else { request.get('/api/a/1'); break; }", ""],
  ["for (const request = new Map(); true;) if (false) break; else { request.get('/api/a/1'); break; } await request.get('/api/a/export.csv');", "exportA"],
  ["let leaf = '/health'; const url = '/api' + leaf; leaf = '/a/export.csv'; await fetch(url);", ""],
  ["let leaf = '/a/export.csv'; const url = '/api' + leaf; leaf = '/health'; await fetch(url);", "exportA"],
  ["const note = \"test.skip(\"; await fetch('/api/a/1');", "getA"],
  ["value . return / Number('/') / 2;\nconsole.log('retry get(/api/a/1)');", ""],
  ["const url = '/api/a/1';\nconst hit = url => value . typeof\nawait fetch(url);", "getA"],
  ["const url = '/api/a/1';\ntest('x', async () => {\n  {\n    await fetch(url);\n    let x = 1, url = '/api/health';\n  }\n});", ""],
  ["test('x', async () => {\n  const url = '/api/a/1';\n  await fetch(url);\n  for (let url of ['/api/health']) {}\n});", "getA"],
  ["test('x', async ({request}) => { await request.get('/api/a/1'); for (const request = new Map(); false;) {} });", "getA"],
  ["await fetch('/api/a/1', { body: s.replace(/\\)/g, '') });", "getA"],
  ["await fetch('/api/a', { body: s.replace(/'/g, ''), method: 'POST' });", "createA"],
  ["test('x',async()=>{const url='/api/a/1';for(let url='/api/health';false;){} await fetch(url);});", "getA"],
  ["test('x',async()=>{const url='/api/a/1';for(let url of ['/api/health']){url='/api/health';} await fetch(url);});", "getA"],
  ["test('x',async()=>{for(let url='/api/a/1';true;){await fetch(url); break;}});", "getA"],
  ["test('x',async()=>{const url='/api/a/1';for(let url of ['/api/health']){await fetch(url);}});", ""],
  ["test('x',{skip:'later'},async()=>{await fetch('/api/a/1');});", ""],
  ["test.skip('x',async()=>{await fetch('/api/a/1');});", ""],
  ['c.do(http.MethodGet, "/api/a/export.csv", "")', 'exportA'],
  ['do(h, http.MethodGet, "/api/a/"+id, "", nil)', 'getA'],
  ['f.owner("POST", "/api/a", body, tag)', 'createA'],
  ['request(store, "/api/a", data, nil)', ''],
  ['do(h, tc.method, "/api/a/"+id, "", nil)', ''],
  ['// c.do(http.MethodPost, "/api/a", "")', ''],
  ['assert.ok(response("/api/a/export.csv"))', ''],
  ['path := "/api/a/" + id\ndo(h, http.MethodGet, path, "", nil)', 'getA'],
  ['path := "/api/a/" + id\ndo(h, http.MethodDelete, path, "", nil)', ''],
  ['path := "/api/unmatched/" + id + "/a"\ndo(h, http.MethodPost, path, "", nil)', ''],
  ['x := "/api/a"\nfunc f(x string) {\n\tdo(h, http.MethodPost, x, "", nil)\n}', ''],
  ['for _, p := range []string{"/api/a"} {\n\tdo(h, http.MethodPost, p, "", nil)\n}', ''],
  ['const p = \'/api/a/export.csv\';\nawait fetch(p);', 'exportA'],
  ['console.log("retry get(/api/a/export.csv)");', ''],
  ["new Map().get('/api/a/1');", ''],
  ["const seen = new Map();\nseen.get('/api/a/1');", ''],
  ['delete(seen, "/api/b/1")', ''],
  ['await request.delete("/api/b/1");', 'deleteB'],
  ["await fetch('/api/health', { headers: { 'x-ref': '/api/a/export.csv' } });", ''],
  ["await fetch('/api/login?next=/api/a/export.csv');", ''],
  ['await fetch(`${base}/api/a/export.csv?x=1`);', 'exportA'],
  ["const u = '/api/health', spare = '/api/a/export.csv';\nawait fetch(u);", ''],
  ["const url = '/api/a/1';\nconst hit = async url => fetch(url);", ''],
  ["const method = 'POST';\nawait fetch('/api/a', { method });", ''],
  ["await fetch('/api/a', { method: 'POST' });", 'createA'],
  ['do(h, tc.method, "/api/a/1", `["GET","PUT"]`, nil)', ''],
  ["test('x', { skip: true }, async () => { await fetch('/api/a/1'); });", ''],
  ["test.fixme('x', async () => { await fetch('/api/a/1'); });", ''],
  ['func TestX(t *testing.T) {\n\tt.Skip("later")\n\t_ = httptest.NewRequest("GET", "/api/a/1", nil)\n}', ''],
  ['func TestX(t *testing.T) {\n\tu := srv.URL\n\tdo(h, http.MethodPost, u, `{"next":"/api/a"}`, nil)\n}', ''],
  ["await postJSON(target, { next: '/api/a' });", ''],
  ["const opts = { method: 'DELETE' };\nawait fetch('/api/a/1', opts);", ''],
  ["await fetch('/api/a/1', { ...init });", ''],
  ["await fetch('/api/a', { method: 'POST', headers: { ...h } });", 'createA'],
  ['postJSON(t, c.URL+"/api/a", "", body)', 'createA'],
  ['dashboardGet(handler, "", "/api/a/1?x=1")', 'getA'],
  ['session := "s1"\ndashboardGet(handler, session, "/api/a/export.csv")', 'exportA'],
  ["await get('/api/a/1');", 'getA'],
  ['postJSON(t, target, `{"next":"/api/a"}`)', ''],
  ["await postJSON(t, opts, { ...body, next: '/api/a' });", ''],
  ['store.get(ctx, "/api/a/1")', ''],
  ["await fetch('/api/a/export.csv', { method: 'GET', method: 'POST' });", ''],
  ["await fetch('/api/a/export.csv', { ['method']: 'POST' });", ''],
  ['p := "/api/a/1"\np = "/api/a/export.csv"\ndo(h, http.MethodGet, p, "", nil)', 'exportA'],
  ['p := "/api/a"\np += "/1"\ndo(h, http.MethodPost, p, "", nil)', ''],
  ["let u='/api/a/1'; u='/api/a/export.csv'; await fetch(u);", 'exportA'],
  ["let u = '/api/a';\nu += '/1';\nawait fetch(u, { method: 'POST' });", ''],
  ['p := "/api/a/1"\np, q = "/api/a/export.csv", ""\ndo(h, http.MethodGet, p, "", nil)', ''],
  ['p := "/api/a/1"\np = base + "/api/a"\ndo(h, http.MethodGet, p, "", nil)', ''],
  ['p := "/api/a/1"\nif p == "/api/a/export.csv" {\n\tdo(h, http.MethodGet, p, "", nil)\n}', 'getA'],
  ["let u = '/api/a/1';\nif (u === '/api/a/export.csv') await fetch(u);", 'getA'],
  ["let u = '/api/a/1';\nu = '/api/a/export.csv';\nconst hit = async u => fetch(u);", ''],
  ["let u = '/api/a/1';\nconst later = () => { u = '/api/a/export.csv'; };\nawait fetch(u);", 'getA'],
  ['u := "/api/a/1"\ndefer func() { u = "/api/a/export.csv" }()\ndo(h, http.MethodGet, u, "", nil)', 'getA'],
  ['p := "/api/a/1"\nif ok {\n p := "/api/a/export.csv"\n _ = p\n}\ndo(h, http.MethodGet, p, "", nil)', 'getA'],
  ["let u = '/api/a/1';\nif (ok) { u = '/api/a/export.csv'; }\nawait fetch(u);", ''],
  ['p := "/api/a/1"\nif ok {\n\tp = "/api/a/export.csv"\n}\ndo(h, http.MethodGet, p, "", nil)', ''],
  ["nock('http://x').get('/api/a/1').reply(200, {});", ''],
  ["http.get('/api/a/1', handler);", ''],
  ["router.get('/api/a/1', handler);", ''],
  ["mock.get('/api/a/1', handler);", ''],
  ["await fetch(new Request('/api/a/1', { method: 'DELETE' }));", ''],
  ["const m = 'DELETE';\nawait fetch(new Request('/api/a/1', { method: m }));", ''],
  ["await fetch(new Request('/api/a/1'), { method: 'DELETE' });", ''],
  ["test('x', async () => { const u = '/api/a/export.csv'; const id = u => u; await fetch(u); });", 'exportA'],
  ["const u = '/api/a/export.csv';\nconst id = u => { return u; };\nconst g = function (u) { return u; };\nawait fetch(u);", 'exportA'],
  ["await fetch(stub('/api/a/1'));", ''],
  ["let u = '/api/a/1' + stub();\nawait fetch(u);", ''],
  ['do(h, http.MethodGet, "/api/a/" + strconv.Itoa(id), "", nil)', 'getA'],
  ['do(h, http.MethodGet, fmt.Sprintf("/api/a/%d", id), "", nil)', 'getA'],
  ["test('a', () => { const request = new Map(); request.get('/api/a/1'); });\ntest('b', async () => { await request.get('/api/a/export.csv'); });", 'exportA'],
  ["await request.get('/api/a/1');", 'getA'],
  ["await fetch('/api/a/1');", 'getA'],
  ["const url = '/api/a/1';\nconst hit = (url) =>\n  request\n    .get(url);\nawait hit('/api/health');", ''],
  ["const u = '/api/a/1';\nconst id = u => u\nawait fetch(u);", 'getA'],
  ['do(h, http.MethodGet, "/api/a/1?x="+url.QueryEscape(v), "", nil)', 'getA'],
  ['do(h, http.MethodDelete, "/api/a?x="+f("/api/b/1"), "", nil)', ''],
  ["await fetch('/api/a/' + stub());", ''],
  ['do(h, http.MethodGet, "/api/a/" + strconv.Itoa(id) + "x", "", nil)', ''],
  ['do(h, http.MethodGet, "/api/b/" + strconv.Itoa(n("/api/a/1")), "", nil)', ''],
  ["let request;\nbeforeEach(() => { request = new Map(); });\ntest('x', () => { request.get('/api/a/1'); });", ''],
  ["const url = '/api/a/1';\nconst hit = async (url) =>\n  await\n    fetch(url);\nawait hit('/api/health');", ''],
  ["const url = '/api/a/1';\nconst hit = url => /a,b/.test(url) && fetch(url);\nawait hit('/api/health');", ''],
  ["const u = '/api/a/1';\nconst ok = u => /a,b/.test(u);\nawait fetch(u);", 'getA'],
  ["test('x', async () => {\n  const go = () => request.get('/api/a/1');\n  const request = new Map();\n  go();\n});", ''],
  ["const url = '/api/a/1';\nconst hit = url => /health|,/.test(url) && fetch(url);\nawait hit('/api/health');", ''],
  ["const url = '/api/a/1';\nconst run = async () => {\n  const go = () => fetch(url);\n  const url = '/api/health';\n  await go();\n};", ''],
  ["const url = '/api/a/1';\nconst run = async () => {\n  await fetch(url);\n  const other = '/api/health';\n};", 'getA'],
  ["const re = /'/;\nconst m = 'x';\nconsole.log('retry get(/api/a/1)');", ''],
  ["const re = /'/;\nawait fetch('/api/a/1');", 'getA'],
  ["const re = /'/, mock = /fetch\\('\\/api\\/a\\/1'\\)/;\nconsole.log('x');", ''],
  ["const value = 10" + ' '.repeat(256) + "/ fetch('/api/a/1') / 2;", 'getA'],
  ["let n=1; n++ / fetch('/api/a/1') / 2;", 'getA'],
  ["let n=1; n-- / fetch('/api/a/1') / 2;", 'getA'],
  ["if (true) /'/.test('');\nawait fetch('/api/a/1');", 'getA'],
  ["if (true) /'/.test('');\nconsole.log('retry get(/api/a/1)');", ''],
  ["const v = (n) / fetch('/api/a/1') / 2;", 'getA'],
  ["for (const k of ks) /'/.test(k);\nawait fetch('/api/a/1');", 'getA'],
  ["if (s.includes(')')) /'/.test(s);\nawait fetch('/api/a/1');", 'getA'],
  ["x.if(a) / fetch('/api/a/1') / 2;", 'getA'],
  ["x . if(a) / fetch('/api/a/1') / 2;", 'getA'],
  ["const base = '/api/a';\nawait fetch(base + '/export.csv');", 'exportA'],
  ["const base = '/api/a';\nawait fetch(base + stub());", ''],
  ["await fetch(base + '/export.csv');", ''],
  ["const label = `${ok ? `fetch('/api/a/1')` : ''}`;", ''],
  ["const label = `${ok ? `fetch('/api/a/1')` : ''}`;\nawait fetch('/api/a/export.csv');", 'exportA'],
  ["const label = `${ok ? /* } */ `fetch('/api/a/1')` : ''}`;", ''],
  ["const label = `${/}/.test(s) ? `fetch('/api/a/1')` : ''}`;", ''],
  ["const label = `${ok ? /* } */ `fetch('/api/a/export.csv')` : ''}`;\nawait fetch('/api/a/1');", 'getA'],
  ["const sfx = '/api/a';\nawait fetch('/api/a/' + sfx);", ''],
  ["const a = '/api/a';\nconst b = '/export.csv';\nawait fetch(a + b);", 'exportA'],
  ['base := "http://" + address\nhttp.NewRequest(http.MethodGet, base+"/api/a/export.csv", nil)', 'exportA'],
  ['base := "/some/" + unknown\nhttp.NewRequest(http.MethodGet, base+"/api/a/export.csv", nil)', ''],

];
export const controlFailures = () => CONTROLS.filter(([src, want, lang]) => [...evidence(CONTROL_OPS, src, lang)].join() !== want).map(([src]) => src);
export function renderMarkdown(rows) {
  const missing = rows.filter(r => r.hits.length === 0);
  return ['# API test matrix', '', 'Generated by `node scripts/test-matrix.mjs --write`; `make ci` fails when an operation has no executable request evidence (a request call with that verb and literal-first resolved route outside comments and skipped tests).', '',
  `Operations: ${rows.length}. Without a test: ${missing.length}.`, '', '| Operation | Method | Path | Tests |', '|---|---|---|---|',
  ...rows.map(r => `| ${r.id} | ${r.method} | \`${r.path}\` | ${r.hits.length ? r.hits.slice(0, 4).map(h => `\`${h}\``).join('<br>') + (r.hits.length > 4 ? `<br>+${r.hits.length - 4} more` : '') : '**none**'} |`), ''].join('\n');
}
function mentionNote(ops, files, op) {
  const seen = files.filter(([, text]) => routesIn(text).some(r => resolveRoute(ops, r) === op.path)).map(([f]) => f);
  return seen.length ? ` mentioned without request evidence in ${seen.join(', ')}` : '';
}
export function main(argv) {
  const at = argv.indexOf('--root'), inspect = argv.includes('--missing');
  const root = at >= 0 ? argv[at + 1] : new URL('..', import.meta.url).pathname;
  const broken = controlFailures();
  if (broken.length) { console.error(`request evidence controls failed: ${broken.join(' | ')}`); return 1; }
  const ops = loadOps(root);
  const files = walk(root).sort((a, b) => (a < b ? -1 : a > b ? 1 : 0)).map(f => [relative(root, f), readFileSync(f, 'utf8')]);
  const proven = files.map(([f, text]) => [f, evidence(ops, text, f.endsWith('.go') ? 'go' : 'js')]);
  const rows = ops.map(op => ({ ...op, hits: proven.filter(([, ids]) => ids.has(op.id)).map(([f]) => f) }));
  const md = renderMarkdown(rows), doc = join(root, 'docs/test-matrix.md');
  if (argv.includes('--write')) writeFileSync(doc, md);
  else if (!inspect && (!existsSync(doc) || readFileSync(doc, 'utf8') !== md)) { console.error('docs/test-matrix.md is stale: run node scripts/test-matrix.mjs --write'); return 1; }
  const missing = rows.filter(r => r.hits.length === 0);
  console.log(`operations ${rows.length}, without a test ${missing.length}`);
  for (const m of missing) console.log(`  MISSING ${m.method} ${m.path} (${m.id})${inspect ? mentionNote(ops, files, m) : ''}`);
  return missing.length ? 1 : 0;
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) process.exit(main(process.argv));
