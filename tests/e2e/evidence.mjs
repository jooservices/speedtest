import { createHash, randomUUID } from 'node:crypto';
import * as fs from 'node:fs/promises';
import { join } from 'node:path';
import { threadId } from 'node:worker_threads';

const MEBIBYTE = 1024 * 1024;
const SUMMARY_RESERVE = 4096;
// A measured Statistics baseline exceeded the original capture deadline.
// Keep its extra wait finite and leave every other capture at five seconds.
export const EVIDENCE_LIMITS = Object.freeze({ captureMs: 5000, statisticsCaptureMs: 12000,
  imageBytes: 8 * MEBIBYTE, runBytes: 256 * MEBIBYTE, overheadMs: 60000 });

export const PAGE_TYPES = Object.freeze([
  { id: 'sign-in', page: 'Sign in', route: '#/signin' },
  { id: 'dashboard', page: 'Dashboard', route: '#/' },
  { id: 'nodes', page: 'Nodes', route: '#/nodes' },
  { id: 'node-detail', page: 'Node detail', route: '#/nodes/:id' },
  { id: 'results', page: 'Results', route: '#/history' },
  { id: 'statistics', page: 'Statistics', route: '#/stats' },
  { id: 'ip-location', page: 'IP & location', route: '#/network' },
  { id: 'isps', page: 'ISPs', route: '#/isps' },
  { id: 'schedules', page: 'Schedules', route: '#/schedules' },
  { id: 'alerts', page: 'Alerts', route: '#/alerts' },
  { id: 'settings', page: 'Settings', route: '#/settings' },
]);

export const SENSITIVE_SELECTOR = 'input, textarea, pre, code, .token-disclosure, .recovery-codes, [data-testid="two-factor-key"], canvas, img[alt="QR code for the authenticator app"]';

function limitsWithOverrides(overrides) {
  const limits = { ...EVIDENCE_LIMITS, ...overrides };
  for (const key of Object.keys(EVIDENCE_LIMITS)) {
    if (!Number.isFinite(limits[key]) || limits[key] <= 0 || limits[key] > EVIDENCE_LIMITS[key]) {
      throw new Error(`invalid evidence limit: ${key}`);
    }
  }
  return limits;
}

function pageForRoute(hash) {
  const route = hash.split('?')[0];
  if (/^#\/nodes\/[^/]+$/.test(route)) return PAGE_TYPES.find(item => item.id === 'node-detail');
  return PAGE_TYPES.find(item => item.route === route);
}

// Inventory ids only. An unrecognized route must not copy its hash into the manifest.
function pageIdFor(item) {
  return PAGE_TYPES.find(entry => entry.id === item?.id)?.id || 'unknown';
}

function safeScenario(value) {
  return /^SC-[A-Z0-9]+-\d{2}$/.test(value) ? value : 'unknown-scenario';
}

export async function createEvidence({ root, sourceCommit, partial = false, io = fs, now = () => performance.now(), limits: overrides = {} }) {
  if (!/^[0-9a-f]{40,64}$/.test(sourceCommit)) throw new Error('invalid evidence source commit');
  const limits = limitsWithOverrides(overrides);
  const started = now();
  const runId = randomUUID();
  const workerId = `worker-${randomUUID()}-${process.pid}-${threadId}`;
  const directory = join(root, runId, workerId);
  await io.mkdir(join(root, runId), { recursive: true, mode: 0o700 });
  await io.mkdir(directory, { recursive: false, mode: 0o700 });

  let scenario = 'setup';
  let imageBytes = 0;
  let manifestBytes = 0;
  let sequence = 0;
  let captureMs = 0;
  let failed = false;
  let manifestChain = Promise.resolve();
  let captureChain = Promise.resolve();
  const failures = new Set();
  const pages = new Set();
  const failureCaptures = new Map();

  async function append(entry) {
    const line = `${JSON.stringify(entry)}\n`;
    const lineBytes = Buffer.byteLength(line);
    const reserve = entry.status === 'complete' ? 0 : SUMMARY_RESERVE;
    const task = manifestChain.then(async () => {
      if (imageBytes + manifestBytes + lineBytes + reserve > limits.runBytes) {
        failed = true;
        failures.add('run-size-limit');
        return false;
      }
      try {
        await io.appendFile(join(directory, 'manifest.jsonl'), line, { mode: 0o600 });
        manifestBytes += lineBytes;
        return true;
      } catch {
        failed = true;
        failures.add('manifest-write-failed');
        console.error('EVIDENCE manifest-write-failed');
        return false;
      }
    });
    manifestChain = task.catch(() => false);
    return task;
  }

  function enqueue(action) {
    const task = captureChain.then(action);
    captureChain = task.catch(() => undefined);
    return task;
  }

  // Every read from the page is bounded by the same capture deadline. A renderer that stops answering must
  // not hold the chain: captureFailure is awaited by the runner before it logs the failure and restores the
  // viewport, later captures queue behind it, and finish() waits for the chain to write its summary.
  async function withCaptureDeadline(task, timeoutMs = limits.captureMs) {
    let timer;
    try {
      return await Promise.race([
        task,
        new Promise((_, reject) => {
          timer = setTimeout(() => reject(Object.assign(new Error('capture timeout'), { code: 'CAPTURE_TIMEOUT' })), timeoutMs);
        }),
      ]);
    } finally {
      clearTimeout(timer);
    }
  }

  async function screenshotBuffer(page, timeoutMs = limits.captureMs) {
    return withCaptureDeadline(page.screenshot({
      fullPage: false,
      timeout: timeoutMs,
      mask: [page.locator(SENSITIVE_SELECTOR)],
    }), timeoutMs);
  }

  async function captureSerial(page, kind, explicitPage) {
    const captureStarted = now();
    const wallStarted = performance.now();
    let item = explicitPage;
    let deadlineMs = limits.captureMs;
    let phase = 'page-state';
    let themeMs = null;
    let screenshotMs = null;
    const phaseEvents = [];
    let route = 'unknown';
    let viewport;
    let theme = 'unknown';
    let diagnostic = '';
    let file = '';
    let status = 'failed';

    // Relative milliseconds carry no page content or absolute browser timing.
    async function recordPhase(name, action) {
      const started = performance.now();
      let outcome = 'completed';
      try {
        return await action();
      } catch (error) {
        outcome = error?.code === 'CAPTURE_TIMEOUT' || error?.name === 'TimeoutError' ? 'timeout' : 'error';
        throw error;
      } finally {
        phaseEvents.push({ phase: name, startMs: Math.max(0, Math.round(started - wallStarted)),
          endMs: Math.max(0, Math.round(performance.now() - wallStarted)), outcome });
      }
    }

    try {
      const hash = new URL(page.url()).hash;
      item ||= pageForRoute(hash);
      if (kind === 'baseline' && item?.id === 'statistics') deadlineMs = limits.statisticsCaptureMs;
      if (item) route = item.route;
      const size = page.viewportSize();
      if (!size) throw Object.assign(new Error('viewport unavailable'), { code: 'PAGE_STATE_UNAVAILABLE' });
      viewport = { width: size.width, height: size.height };
      phase = 'theme';
      const themeStarted = performance.now();
      const themeValue = await recordPhase('theme', () => withCaptureDeadline(
        page.evaluate(() => document.documentElement.getAttribute('data-theme')), deadlineMs));
      themeMs = Math.max(0, Math.round(performance.now() - themeStarted));
      if (themeValue === 'dark' || themeValue === 'light') theme = themeValue;
    } catch (error) {
      diagnostic = error?.code === 'CAPTURE_TIMEOUT' || error?.name === 'TimeoutError' ? 'capture-timeout'
        : page.isClosed() ? 'page-closed' : 'page-state-unavailable';
    }

    if (!diagnostic && !item && kind === 'baseline') diagnostic = 'page-not-in-inventory';
    if (!diagnostic) {
      const index = ++sequence;
      const prefix = kind === 'failure' ? `failures/${safeScenario(scenario)}-${index}`
        : kind === 'baseline' ? `pages/${item.id}` : `optional/${String(index).padStart(5, '0')}`;
      file = `${prefix}.png`;
      phase = 'screenshot';
      try {
        const screenshotStarted = performance.now();
        const image = await recordPhase('screenshot', () => screenshotBuffer(page, deadlineMs));
        screenshotMs = Math.max(0, Math.round(performance.now() - screenshotStarted));
        if (!Buffer.isBuffer(image)) throw Object.assign(new Error('invalid screenshot buffer'), { code: 'SCREENSHOT_FAILED' });
        const row = {
          sourceCommit, run: runId, worker: workerId, scenario, route, page: item?.page || 'Unknown', pageId: pageIdFor(item), theme, viewport,
          timestamp: new Date().toISOString(), file, status: 'saved', kind, bytes: image.length,
          sha256: createHash('sha256').update(image).digest('hex'), deadlineMs, themeMs, screenshotMs, phaseEvents,
        };
        const rowBytes = Buffer.byteLength(`${JSON.stringify(row)}\n`);
        if (image.length > limits.imageBytes) throw Object.assign(new Error('image size limit'), { code: 'IMAGE_SIZE_LIMIT' });
        if (imageBytes + manifestBytes + image.length + rowBytes + SUMMARY_RESERVE > limits.runBytes) {
          throw Object.assign(new Error('run size limit'), { code: 'RUN_SIZE_LIMIT' });
        }
        phase = 'image-write';
        await io.mkdir(join(directory, prefix.slice(0, prefix.lastIndexOf('/'))), { recursive: true, mode: 0o700 });
        await io.writeFile(join(directory, file), image, { flag: 'wx', mode: 0o600 });
        imageBytes += image.length;
        const recorded = await append(row);
        if (!recorded) {
          diagnostic = 'manifest-write-failed';
          status = 'saved-unindexed';
        } else {
          status = 'saved';
          if (kind === 'baseline') pages.add(item.id);
        }
      } catch (error) {
        diagnostic = error?.code === 'CAPTURE_TIMEOUT' || error?.name === 'TimeoutError' ? 'capture-timeout'
          : error?.code === 'IMAGE_SIZE_LIMIT' ? 'image-size-limit'
            : error?.code === 'RUN_SIZE_LIMIT' ? 'run-size-limit'
              : page.isClosed() ? 'page-closed'
                : phase === 'image-write' ? 'image-write-failed' : 'screenshot-failed';
      }
    }

    if (status === 'failed') {
      failed = true;
      failures.add(diagnostic);
      const row = {
        sourceCommit, run: runId, worker: workerId, scenario, route, page: item?.page || 'Unknown', pageId: pageIdFor(item), theme, viewport,
        timestamp: new Date().toISOString(), file: file || null, status: 'failed', kind,
        diagnostic, phase, elapsedMs: Math.max(0, Math.round(performance.now() - wallStarted)), deadlineMs, phaseEvents,
      };
      await append(row);
    }
    captureMs += now() - captureStarted;
    const path = file ? join(directory, file) : null;
    if (status !== 'saved') console.error(`EVIDENCE ${kind} ${diagnostic}${path ? ` ${path}` : ''}`);
    return { status, file: path, diagnostic: diagnostic || undefined };
  }

    let initialized = 0;
  const recorder = {
    directory,
    partial,
    runId,
    workerId,
    get scenario() { return scenario; },
    setScenario(value) { scenario = safeScenario(String(value)); },
    capturePage(page, explicitPage) {
      return enqueue(async () => {
        const item = typeof explicitPage === 'string' ? PAGE_TYPES.find(pageType => pageType.id === explicitPage) : explicitPage;
        let routeItem = item;
        try { routeItem ||= pageForRoute(new URL(page.url()).hash); }
        catch { return captureSerial(page, 'baseline', null); }
        if (!routeItem) {
          failed = true;
          failures.add('page-not-in-inventory');
          await append({
            sourceCommit, run: runId, worker: workerId, scenario, route: 'unknown', page: 'Unknown', pageId: pageIdFor(null), theme: 'unknown', viewport: null,
            timestamp: new Date().toISOString(), file: null, status: 'failed', kind: 'baseline', diagnostic: 'page-not-in-inventory',
          });
          return { status: 'failed', file: null, diagnostic: 'page-not-in-inventory' };
        }
        if (pages.has(routeItem.id)) return { status: 'duplicate', file: null };
        return captureSerial(page, 'baseline', routeItem);
      });
    },
    captureOptional(page) { return enqueue(() => captureSerial(page, 'optional')); },
    captureFailure(page) {
      const key = scenario;
      if (!failureCaptures.has(key)) failureCaptures.set(key, enqueue(() => captureSerial(page, 'failure')));
      return failureCaptures.get(key);
    },
    async interrupt(signal) {
      const reason = signal === 'SIGTERM' ? 'SIGTERM' : 'SIGINT';
      failed = true;
      failures.add('run-interrupted');
      await append({
        sourceCommit, run: runId, worker: workerId, scenario: 'run', route: 'unknown', page: 'Unknown', theme: 'unknown', viewport: null,
        timestamp: new Date().toISOString(), file: null, status: 'failed', kind: 'interruption', diagnostic: reason,
      });
    },
    async finish() {
      await captureChain;
      await manifestChain;
      const finalizeStarted = now();
      const missing = PAGE_TYPES.filter(item => !pages.has(item.id)).map(item => item.id);
      const overheadMs = initialized + captureMs;
      if (overheadMs > limits.overheadMs) {
        failed = true;
        failures.add('run-overhead-limit');
      }
      if (missing.length && !partial) {
        failed = true;
        failures.add('missing-required-pages');
      }
      const summaryBase = {
        sourceCommit, run: runId, worker: workerId, scenario: 'run', timestamp: new Date().toISOString(),
        status: 'complete', coverage: partial ? 'partial' : 'full', pages: [...pages].sort(), missing,
        imageBytes, overheadMs,
        failures: [...failures].sort(), ok: !failed,
      };
      let summaryLineBytes = 0;
      let summary = { ...summaryBase, manifestBytes, totalBytes: imageBytes + manifestBytes };
      for (let attempt = 0; attempt < 5; attempt++) {
        summary = {
          ...summaryBase,
          manifestBytes: manifestBytes + summaryLineBytes,
          totalBytes: imageBytes + manifestBytes + summaryLineBytes,
        };
        const nextSize = Buffer.byteLength(`${JSON.stringify(summary)}\n`);
        if (nextSize === summaryLineBytes) break;
        summaryLineBytes = nextSize;
      }
      const summaryRecorded = await append(summary);
      const finalOverheadMs = overheadMs + now() - finalizeStarted;
      if (finalOverheadMs > limits.overheadMs) {
        failed = true;
        failures.add('run-overhead-limit');
        // The summary was serialized before this check, so the line already on disk still says ok. Write a
        // corrected terminal record, otherwise the manifest disagrees with the result the gate returns.
        summary = { ...summary, overheadMs: finalOverheadMs, failures: [...failures].sort(), ok: false };
        if (!await append(summary)) console.error('EVIDENCE summary-correction-write-failed');
      }
      if (!summaryRecorded) console.error('EVIDENCE summary-write-failed');
      return {
        ...summary,
        manifestBytes: summaryRecorded ? manifestBytes : summary.manifestBytes,
        totalBytes: summaryRecorded ? imageBytes + manifestBytes : summary.totalBytes,
        overheadMs: finalOverheadMs,
        failures: [...failures].sort(),
        ok: !failed,
      };
    },
    async cleanup(action) {
      try { await action(); }
      catch {
        failed = true;
        failures.add('suite-cleanup-failed');
        console.error('EVIDENCE suite-cleanup-failed');
      }
    },
  };

  const active = {
    sourceCommit, run: runId, worker: workerId, scenario, timestamp: new Date().toISOString(),
    status: 'active', coverage: partial ? 'partial' : 'full',
  };
  const initializedManifest = await append(active);
  if (!initializedManifest) throw new Error('EVIDENCE manifest initialization failed');
  initialized = now() - started;
  return recorder;
}
