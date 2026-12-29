// Deterministic two-group reordering of the E2E scenario manifest (JOOST-216).
// results-statistics stays ONE block: SC-STAT-05 leaves demo data that SC-RES-01 expects pristine.
// Runtime independence of the two blocks is NOT claimed until both full orders pass.
const SHUFFLE_SEED_MAX = 0xFFFFFFFF;
export const SHUFFLE_BOUNDS = Object.freeze({ before: 'SC-NODE-04', after: 'SC-ISP-01' });
export const SHUFFLE_GROUPS = Object.freeze({
  resultsStatistics: Object.freeze([
    'SC-RES-01', 'SC-RES-02', 'SC-RES-03',
    'SC-STAT-01', 'SC-STAT-02', 'SC-STAT-03', 'SC-STAT-04', 'SC-STAT-05', 'SC-STAT-06',
  ]),
  ip: Object.freeze(['SC-IP-01', 'SC-IP-02']),
});

const SEED_ERROR = 'E2E_SHUFFLE_SEED must be a canonical unsigned 32-bit decimal integer';
const isSeed = value => Number.isInteger(value) && value >= 0 && value <= SHUFFLE_SEED_MAX;

// Returns null when unseeded (behavior unchanged). Error messages never include raw env values.
export function resolveShuffleSeed(env) {
  const raw = env.E2E_SHUFFLE_SEED;
  if (raw === undefined) return null;
  const value = Number(raw);
  if (!isSeed(value) || String(value) !== raw) throw new Error(SEED_ERROR);
  if (env.E2E_ONLY) throw new Error('E2E_SHUFFLE_SEED cannot be combined with E2E_ONLY');
  return value;
}

// Even seed keeps the original order, odd seed swaps the two groups. Everything else is fixed.
export function orderScenarios(manifest, seed) {
  if (!isSeed(seed)) throw new Error(SEED_ERROR);
  const { resultsStatistics, ip } = SHUFFLE_GROUPS;
  const { before, after } = SHUFFLE_BOUNDS;
  const ids = manifest.map(scenario => scenario.id);
  if (new Set(ids).size !== ids.length) throw new Error('scenario ids must be unique');
  const block = [...resultsStatistics, ...ip];
  const start = ids.indexOf(before) + 1;
  if (start === 0) throw new Error(`missing anchor ${before}`);
  const end = start + block.length;
  if (ids[end] !== after) throw new Error(`missing anchor ${after} directly after the shuffle block`);
  if (block.some((id, index) => ids[start + index] !== id)) {
    throw new Error(`shuffle block must be contiguous after ${before}: ${block.join(' ')}`);
  }
  const swapped = seed % 2 === 1;
  const byId = new Map(manifest.map(scenario => [scenario.id, scenario]));
  const blockIds = swapped ? [...ip, ...resultsStatistics] : block;
  const scenarios = [...manifest.slice(0, start), ...blockIds.map(id => byId.get(id)), ...manifest.slice(end)];
  return {
    seed,
    variant: swapped ? 'swapped' : 'original',
    groupOrder: swapped ? ['ip', 'resultsStatistics'] : ['resultsStatistics', 'ip'],
    scenarios,
    order: scenarios.map(scenario => scenario.id),
  };
}
