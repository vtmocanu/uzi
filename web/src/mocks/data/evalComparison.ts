import type { EvalComparison, EvalComparisonCandidate, EvalComparisonMetric, EvalWeights } from "../../lib/apiTypes";

export const mockComparisonFingerprint = "b9".repeat(32);
const mockDefaultWeights: Readonly<EvalWeights> = { quality: 100, cost: 100, active_time: 100 };

const unpaired: EvalComparisonMetric = { n: 0, mean: null, interval: null, status: "insufficient data" };

const candidate = (label: string, fingerprint: string): EvalComparisonCandidate => ({
  label,
  fingerprint,
  passes: 0,
  n: 0,
  ungraded: 0,
  pending: 0,
  pass_rate: null,
  pass_interval: null,
  infrastructure_failures: [],
  stopped_trials: [],
  quality_excluded_trials: [],
  estimates: {
    quality: { value: null, n: 0 },
    cost_usd: { value: null, n: 0 },
    active_ms: { value: null, n: 0 },
  },
});

// Recorded examples for the demo's repeated configuration. Reusing the examples
// keeps the mock independent of the server's Wilson, bootstrap and grading rules.
const cohorts = [
  { n: 1, intervalA: { lower: 0.20655, upper: 1 }, intervalB: { lower: 0.09453, upper: 0.90547 } },
  { n: 2, intervalA: { lower: 0.34238, upper: 1 }, intervalB: { lower: 0.15004, upper: 0.84996 } },
  { n: 3, intervalA: { lower: 0.4385, upper: 1 }, intervalB: { lower: 0.18762, upper: 0.81238 } },
];

export function mockComparison(
  ids: string[],
  excluded: EvalComparison["excluded_evals"],
  distinctIssues: number,
  saved: EvalWeights | undefined,
): EvalComparison {
  const weights = saved ?? mockDefaultWeights;
  const a = candidate("", "");
  const b = candidate("", "");
  const result: EvalComparison = {
    fingerprint: "",
    eval_ids: ids,
    excluded_evals: excluded,
    candidates: [a, b],
    pass_rate_difference_status: "insufficient data",
    quality: unpaired,
    cost_usd: unpaired,
    active_ms: unpaired,
    trade_off: { descriptive: true, non_dominated: [], unknown_cost: [], unavailable_quality: [] },
    composite: {
      descriptive: true,
      status: "unavailable",
      weight_source: saved ? "saved" : "default",
      weights,
      effective_weights: { quality: 0, cost: 0, active_time: 0 },
      dropped_terms: ["quality", "cost", "active_time"],
      scores: [null, null],
    },
  };
  if (!distinctIssues) return result;

  const { n, intervalA, intervalB } = cohorts[Math.min(distinctIssues, cohorts.length) - 1];
  result.fingerprint = mockComparisonFingerprint;
  result.pass_rate_difference_status = n === 3 ? "not assessed" : "insufficient data";
  result.candidates = [
    {
      ...candidate("a", "1a".repeat(32)),
      passes: n, n, ungraded: n, pass_rate: 1, pass_interval: intervalA,
      estimates: { quality: { value: 4.5, n }, cost_usd: { value: null, n: 0 }, active_ms: { value: 360_000, n } },
    },
    {
      ...candidate("b", "2b".repeat(32)),
      passes: n, n: n * 2, pass_rate: 0.5, pass_interval: intervalB,
      estimates: { quality: { value: 4, n }, cost_usd: { value: 1.84, n }, active_ms: { value: 180_000, n } },
    },
  ];
  result.quality = n === 3
    ? { n, mean: 0.5, interval: { lower: 0.25, upper: 0.75 }, status: "separated", better_candidate: "a" }
    : { ...unpaired, n, mean: 0.5 };
  result.active_ms = n === 3
    ? { n, mean: 180_000, interval: { lower: 160_000, upper: 200_000 }, status: "separated", better_candidate: "b" }
    : { ...unpaired, n, mean: 180_000 };
  result.trade_off.non_dominated = ["b"];
  result.trade_off.unknown_cost = ["a"];
  result.composite.dropped_terms = ["cost"];

  // Blend fixed fixture scores so the demo responds to any valid owner weight.
  const retained = weights.quality + weights.active_time;
  if (retained) {
    const quality = weights.quality / retained;
    const time = weights.active_time / retained;
    result.composite.status = "available";
    result.composite.effective_weights = { quality, cost: 0, active_time: time };
    result.composite.scores = [0.875 * quality + 0.5 * time, 0.75 * quality + time];
  }
  return result;
}
