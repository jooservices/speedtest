import { relative } from 'node:path';
import { describeFailure, kindOf } from './diagnostics.mjs';

// The evidence root may be supplied by the caller. Report only a recorder-owned relative image key.
function failureImageReference(evidence, capture, scenarioId) {
  try {
    const directory = evidence?.directory;
    const file = capture?.file;
    const status = capture?.status;
    if (status !== 'saved' && status !== 'saved-unindexed') return null;
    if (typeof directory !== 'string' || typeof file !== 'string') return null;
    if (!/^SC-[A-Z0-9]+(?:-\d{2})?$/.test(scenarioId)) return null;
    const reference = relative(directory, file);
    const prefix = `failures/${scenarioId}-`;
    return reference.startsWith(prefix) && /^[1-9]\d*\.png$/.test(reference.slice(prefix.length)) ? reference : null;
  } catch {
    return null;
  }
}

const CAPTURE_DIAGNOSTICS = new Set([
  'capture-timeout', 'page-closed', 'page-state-unavailable', 'page-not-in-inventory',
  'image-size-limit', 'run-size-limit', 'image-write-failed', 'screenshot-failed',
  'manifest-write-failed', 'recorder-failed',
]);

function captureDiagnostic(capture) {
  try {
    const value = capture?.diagnostic;
    if (!value) return null;
    return typeof value === 'string' && CAPTURE_DIAGNOSTICS.has(value) ? value : 'capture-diagnostic-unavailable';
  } catch {
    return 'capture-diagnostic-unavailable';
  }
}

// The documented default viewport: the browser context is created with it and every scenario boundary restores it.
export const DEFAULT_VIEWPORT = { width: 1440, height: 900 };

const removeOverlays = () => document.querySelectorAll('.overlay, .drawer-wrap').forEach(element => element.remove());

// Brings the shared page to a known state before a scenario: the default viewport and no dialog left open.
async function resetBoundary(page) {
  await page.setViewportSize(DEFAULT_VIEWPORT);
  await page.evaluate(removeOverlays).catch(() => {});
}

// Runs the selected scenarios one after another on one shared page. A failed scenario is recorded exactly once; its
// screenshot is taken before the viewport is restored, and a screenshot error never replaces the failure. A restoration
// error is a failure of its own, reported separately. A scenario never starts under a viewport that could not be reset:
// the run stops with an infrastructure failure and lists the scenarios it did not execute.
export async function runScenarios({ scenarios, page, problems, evidence, selected = () => true, log = console.log, now = Date.now }) {
  const queue = scenarios.filter(selected);
  const results = [];
  let failed = 0;
  for (const [index, scenario] of queue.entries()) {
    problems.length = 0;
    try {
      await resetBoundary(page);
    } catch (error) {
      failed++;
      log(`INFRASTRUCTURE the viewport could not be reset before ${scenario.id}: ${kindOf(error)}`);
      for (const skipped of queue.slice(index)) log(`UNEXECUTED ${skipped.id} ${skipped.title}`);
      return { results, failed, unexecuted: queue.slice(index).map(item => item.id) };
    }
    const started = now();
    evidence?.setScenario(scenario.id);
    try {
      await scenario.run();
      if (problems.length) throw new Error('console problems: ' + problems.join(' | '));
      log(`PASS ${scenario.id} ${scenario.title} (${((now() - started) / 1000).toFixed(1)}s)`);
      results.push({ ...scenario, ok: true });
    } catch (error) {
      failed++;
      let capture;
      try { capture = await evidence?.captureFailure(page); }
      catch { capture = { diagnostic: 'recorder-failed' }; }
      // Never throws and never echoes live data: accepted kind, reviewed checkpoint, project assertion site, fixed message.
      const described = describeFailure(error);
      const image = failureImageReference(evidence, capture, scenario.id);
      log(`FAIL ${scenario.id} ${scenario.title}: ${described}${image ? ` image=${image}` : ''}`);
      const diagnostic = captureDiagnostic(capture);
      if (diagnostic) log(`EVIDENCE ${scenario.id} capture ${diagnostic}`);
      results.push({ ...scenario, ok: false, error });
    } finally {
      try {
        await page.setViewportSize(DEFAULT_VIEWPORT);
      } catch (error) {
        failed++;
        log(`CLEANUP ${scenario.id} could not restore the default viewport: ${kindOf(error)}`);
      }
    }
  }
  return { results, failed, unexecuted: [] };
}
