// Safe, bounded diagnostics for a failed browser scenario. Live data (assertion actual/expected, URLs, headers, response
// bodies, identifiers, filesystem paths, raw Playwright messages) never reaches the log. Only these fixed pieces do:
// an accepted exception kind, a reviewed checkpoint code, the project file and line of the first assertion site,
// an exact, reviewed fixed message, and the fixed alert acknowledgement counters.

export const ALERT_ACK_CHECKPOINTS = Object.freeze([
  'verify-acknowledgement-stored',
  'verify-reopen-stored',
  'verify-cancel-scope',
  'verify-selection-scope',
  'verify-final-state',
  'verify-late-activity-open',
  'verify-late-activity-unchanged',
]);

// Reviewed stage names. Adding one is a code change that has to be reviewed.
export const CHECKPOINTS = Object.freeze([
  'acknowledge-one',
  'wait-for-acknowledgement',
  'reopen-one',
  ...ALERT_ACK_CHECKPOINTS,
  'wait-for-preview',
  'verify-preview-scope',
  'verify-preview-dialog',
  'cancel-preview',
  'wait-for-selection',
  'wait-for-confirm-toast',
  'sign-in-invalid',
  'sign-in-valid',
  'wait-for-dashboard',
  'wait-for-navigation',
  'scan-axe',
  'scan-accessible-names',
  'verify-focus',
  'save-automatic-server-selection',
]);

const KINDS = new Set([
  'Error', 'TypeError', 'RangeError', 'ReferenceError', 'SyntaxError', 'EvalError', 'URIError', 'AggregateError',
  'AssertionError', 'TimeoutError',
]);

// Project files whose stack frames may be reported as `file:line`.
const SITE_FILES = new Set(['alerts.mjs', 'auth.mjs', 'dashboard.mjs', 'quality.mjs', 'results.mjs', 'nodes.mjs', 'settings.mjs']);

// Messages written by this project itself; an error is only echoed when its whole message is exactly one of these.
export const SAFE_MESSAGES = new Set([
  'the scope fits one page of 100',
  'the reopened alert is unacknowledged again',
  'the fixture keeps unacknowledged alerts outside the scoped importance',
  'Activity never calls the legacy acknowledgement route',
  'a preview carries no idempotency key',
  'the selection carries an idempotency key',
]);

// Keyed by the thrown object itself, so a mark lives and dies with one failure and no run can see another run's state.
const marks = new WeakMap();
const alertAckFailures = new WeakMap();
const ALERT_ACK_COUNTERS = [
  'selectedExpectedAcked', 'selectedActualAcked', 'selectedMismatches',
  'nonselectedExpectedAcked', 'nonselectedActualAcked', 'nonselectedMismatches',
  'added', 'removed', 'readErrors',
];

const isObject = value => (typeof value === 'object' && value !== null) || typeof value === 'function';
const safely = (read, fallback) => { try { return read(); } catch { return fallback; } };

// Runs one step of a scenario. A failure keeps its original object and is tagged with the innermost reviewed stage.
export async function stage(code, action) {
  if (!CHECKPOINTS.includes(code)) throw new TypeError('unreviewed checkpoint');
  try {
    return await action();
  } catch (error) {
    if (isObject(error) && !marks.has(error)) marks.set(error, code);
    throw error;
  }
}

export function checkpointOf(error) {
  return safely(() => (isObject(error) ? marks.get(error) : undefined), undefined);
}

// Only well-known exception kinds are named; anything else (including a hostile `name`) is a generic ScenarioError.
export function kindOf(error) {
  const name = safely(() => error?.name, undefined);
  return typeof name === 'string' && KINDS.has(name) ? name : 'ScenarioError';
}

function siteOf(error) {
  const stack = safely(() => error?.stack, undefined);
  if (typeof stack !== 'string') return undefined;
  for (const line of stack.slice(0, 16384).split('\n').slice(0, 60)) {
    const match = /\/([a-z][a-z0-9-]*\.mjs):(\d{1,5}):\d{1,5}\)?\s*$/.exec(line);
    if (match && SITE_FILES.has(match[1])) return `${match[1]}:${match[2]}`;
  }
  return undefined;
}

// An assertion message carries the reviewed text on its first line and a diff of the live values after it. For an
// AssertionError only that first line is read, and only the canonical reviewed text is returned, never the rest. Any other
// kind has to match a reviewed message in full.
function reviewedMessage(error, kind) {
  const message = safely(() => error?.message, undefined);
  if (typeof message !== 'string') return undefined;
  const text = kind === 'AssertionError' ? message.split(/\r?\n/, 1)[0] : message;
  return SAFE_MESSAGES.has(text) ? text : undefined;
}

// Copy only known counter names and cap their width; neither an exception nor the snapshot is formatted here.
export function markAlertAckFailure(error, counters) {
  if (!isObject(error)) return;
  const fields = ALERT_ACK_COUNTERS.flatMap(key => {
    const value = safely(() => counters[key], undefined);
    return Number.isSafeInteger(value) && value >= 0 ? [`${key}=${Math.min(value, 999999)}`] : [];
  });
  if (fields.length) alertAckFailures.set(error, fields.join(' '));
}

// One bounded line fragment for a failed scenario. It never throws, whatever the thrown value is.
export function describeFailure(error) {
  const kind = kindOf(error);
  const parts = [kind];
  const code = checkpointOf(error);
  if (code) parts.push(`stage=${code}`);
  if (ALERT_ACK_CHECKPOINTS.includes(code)) {
    const scope = alertAckFailures.get(error);
    if (scope) parts.push(scope);
  }
  const site = siteOf(error);
  if (site) parts.push(`site=${site}`);
  const reason = reviewedMessage(error, kind);
  if (reason) parts.push(`reason='${reason}'`);
  if (parts.length === 1) parts.push(kind === 'TimeoutError' ? 'detail=timeout' : 'detail=unclassified');
  return parts.join(' ');
}
