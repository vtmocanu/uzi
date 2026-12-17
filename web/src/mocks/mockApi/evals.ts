// The in-memory eval server (PRD #4814): a faithful model of api/internal/evalsvc and its
// handlers, used by the mock build and by page tests. It keeps the server's refusal order and
// reason codes (see lib/evalReasons.ts for the strings pages render), so a page that passes here
// is wired to the real contract rather than to a convenient fake.
//
// What it models: owner scoping (a foreign eval answers every owner route the same 404 as an
// unknown id), create validation and idempotency, publication resolution, confirm admission in the
// server's order, serial trial admission, cancel and delete, the holdout bundle/verify lifecycle
// with instance and image policy generations, per-repo publication policy, and the admin image
// allowlist, and the owner's extension of a running eval's trial time limit (issue #5142: the server's
// refusal order, the idempotent replay, the ledger and per-trial delivery states). What it leaves out: forge reads (an issue is open unless a control closes it), real
// cost estimates, grading runs (an eval goes running -> completed) and holdout execution.
//
// Time does not advance on its own. The seeded running eval stays running until a test drives it
// with `evalMockControls`, so polling assertions are deterministic. The controls are NOT part of
// `evalsApi`: the mock/real surface-parity test requires the two to carry the same method keys.

import type {
  EvalAdmissionSummary,
  EvalConfirmRequest,
  EvalComparison,
  EvalComparisonSelector,
  EvalWeights,
  EvalCreateRequest,
  EvalExtendRequest,
  EvalExtensionDelivery,
  EvalHoldoutMetadata,
  EvalListItem,
  EvalListPage,
  EvalPublicationCleanupVerification,
  EvalPublicationDisclosure,
  EvalPublicationPolicy,
  EvalPublicationPolicyInput,
  EvalReport,
  EvalReportCandidate,
  EvalReviewer,
  EvalStatus,
  EvalTrial,
  EvalTrialTimeLimit,
  EvalView,
  EvalExpectedCheck,
  HoldoutImageList,
  ProviderDTO,
} from "../../lib/apiTypes";
import type { Harness, Run, RunStatus } from "../../lib/api";
import { ApiError } from "../../lib/apiError";
import {
  MOCK_EVAL_CAPACITY_NOTICE,
  MOCK_EVAL_DEFAULT_BASE,
  MOCK_EVAL_PAIRED_CAPACITY_SENTENCE,
  MOCK_EVAL_PATCH,
  MOCK_EVAL_TARGET_REF,
  mockCompletedEvalEvidence,
  mockEvalPolicySeeds,
  mockEvalSeeds,
  mockHoldoutImageSeeds,
  type MockEvalSeed,
  type MockTrialSeed,
} from "../data/evals";
import { mockRuns } from "../data";
import { mockComparison, mockComparisonFingerprint } from "../data/evalComparison";
import { deriveMockProgress } from "../runProgress";
import { patchRun, state } from "../store";
import { repos } from "./forge";
import { providersApi } from "./providers";
import { delay, requireAdmin, requireSession } from "./shared";

// ── Model ─────────────────────────────────────────────────────────────────────

interface MockTrial extends MockTrialSeed {
  id: string;
}

interface MockVersion {
  version: number;
  bundleDigest: string;
  imageDigest: string;
  baseSha: string;
  /** false once a base move dropped the encrypted bundle: the owner must upload it again. */
  hasBundle: boolean;
  verificationAttempts: number;
}

interface MockAttempt {
  id: string;
  version: number;
  state: "pending" | "active" | "finished" | "revoked";
  verdict?: "red" | "green" | "ungradable";
  reason?: string;
  elapsedMs?: number;
  /** The policy generations the attempt was requested under; a receipt is only good while both still hold. */
  instanceGen: number;
  imageGen: number;
  ordinal: number;
}

/** One entry of an eval's extension ledger. */
interface MockExtension {
  id: string;
  key: string;
  seconds: number;
  createdAt: string;
  /** The eval's effective trial wall once it counted. */
  wallSecondsAfter: number;
  /** One row per trial that was running when it was recorded. */
  deliveries: { trialId: string; state: EvalExtensionDelivery }[];
}

interface MockEval {
  id: string;
  owned: boolean;
  repoId: string;
  issueIid: number;
  comparisonFixture?: boolean;
  /** The issue text the eval froze at create; every trial run shows it. */
  issueTitle: string;
  issueBody: string;
  /** false until a confirm admitted the draft: a cancelled draft is not a confirmed eval. */
  confirmed: boolean;
  createdAt: string;
  status: EvalStatus;
  revision: number;
  failureReason?: string;
  finishedAt?: string;
  summary: EvalAdmissionSummary;
  trials: MockTrial[];
  evidence?: Partial<EvalReport>;
  verifiedCleanupId?: string;
  baseSha: string;
  implicitBase: boolean;
  idempotencyKey?: string;
  requestDigest?: string;
  requestedPublication: string;
  /** What the forge would report for the draft-PR target now; differs from the frozen value after a control moved it. */
  liveTargetRef?: string;
  liveRepository?: string;
  /** The head of the target branch the forge reports; the server reads it only after a retarget. */
  liveTargetHead?: string;
  teardownPending: boolean;
  versions: MockVersion[];
  attempts: MockAttempt[];
  extensions: MockExtension[];
}

const TERMINAL: ReadonlySet<EvalStatus> = new Set(["completed", "cancelled", "failed"]);
const isTerminal = (status: EvalStatus) => TERMINAL.has(status);

const PAGE_SIZE = 50;
const MAX_NON_TERMINAL = 2;
const MAX_CHECKS = 16;
const MAX_BUNDLE_BYTES = 2 * 1024 * 1024;
const MAX_VERIFICATION_ATTEMPTS = 3;
const IMAGE_DIGEST = /^sha256:[0-9a-f]{64}$/;
const FULL_SHA = /^[0-9a-f]{40}([0-9a-f]{24})?$/;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const ENDPOINTS: Record<string, string> = {
  claude: "https://api.anthropic.com",
  codex: "https://api.openai.com",
};
const PROVIDER_ENDPOINT = "https://llm.example.com/v1";

let evals: MockEval[] = [];
let policies = new Map<string, { revision: number; draft_pr_enabled: boolean; expected_checks: EvalExpectedCheck[] }>();
let images = new Set<string>();
let imageGen = new Map<string, number>();
let instanceGen = 0;
let holdoutsEnabled = false;
let hostingEnabled = true;
let closedIssues = new Set<string>();
let cancelConflictNext = false;
let pairedAdmissionEnabled = true;
// The owner's extend of a trial time limit (issue #5142): the rollout flag, the per-request cap
// (run_extension_cap_seconds' default), the instance wall ceiling (RUN_WALL_CEILING's default), whether
// every worker holding a trial can acknowledge an extension, and the near-limit threshold
// (health_near_timeout_pct's default). MOCK_TIMER_MAX_WALL_SECONDS is the longest a worker can time.
const MOCK_TIMER_MAX_WALL_SECONDS = 2_073_600;
let wallExtendEnabled = true;
let extendCapSeconds = 57_600;
let wallCeilingSeconds = 86_400;
let extendWorkersSupported = true;
let nearLimitPercent = 85;
type ExtendFault = "network" | "network_after_record" | "contended" | "unauthorized" | "server_error";
let extendFaults: ExtendFault[] = [];
let counter = 0;
const savedWeightsByOwner = new Map<string, EvalWeights>();

const clone = <T>(value: T): T => JSON.parse(JSON.stringify(value)) as T;
// Key-order-independent JSON, so two disclosures compare by content.
const stable = (value: unknown): string =>
  JSON.stringify(value, (_key, v: unknown) =>
    v && typeof v === "object" && !Array.isArray(v)
      ? Object.fromEntries(Object.entries(v as Record<string, unknown>).sort(([a], [b]) => (a < b ? -1 : 1)))
      : v,
  );
const nowIso = () => new Date().toISOString();

// A UUID-shaped id: the real routes validate path and query ids as UUIDs, so created ids look like them.
function mockUuid(kind: number): string {
  counter += 1;
  return `${kind.toString(16).padStart(8, "0")}-0000-4000-8000-${counter.toString(16).padStart(12, "0")}`;
}

// A stable 64-hex stand-in for a digest. Not cryptographic: the mock only needs equal text to give
// equal digests and different text to give different ones (crypto.subtle is async and needs a secure context).
function fakeDigest(text: string): string {
  let out = "";
  for (let seed = 0; out.length < 64; seed++) {
    let h = 0x811c9dc5 ^ (seed * 0x9e3779b1);
    for (let i = 0; i < text.length; i++) h = Math.imul(h ^ text.charCodeAt(i), 0x01000193);
    out += (h >>> 0).toString(16).padStart(8, "0");
  }
  return out.slice(0, 64);
}

function refuse(status: number, reason: string, message: string): ApiError {
  return new ApiError(status, message, { error: message, reason });
}

const notFound = () => refuse(404, "eval_resource_not_found", "eval resource not found");
const invalid = (detail?: string) =>
  refuse(400, "invalid_eval_request", detail ? `invalid_eval_request: ${detail}` : "invalid_eval_request");
const stateConflict = () => refuse(409, "eval_state_conflict", "eval operation conflicts with its current state");
const teardownPending = () => refuse(409, "holdout_teardown_pending", "holdout cleanup is pending");
const revisionConflict = () => refuse(409, "eval_revision_conflict", "eval revision no longer matches");
const reuploadRequired = () => refuse(409, "holdout_reupload_required", "upload the holdout manifest again");
// The holdout routes answer a disabled policy 503 and a denied image 409; confirm answers both 409.
const holdoutsDisabled503 = () =>
  refuse(503, "holdouts_disabled", "holdout verification is unavailable");
const imageDenied409 = () =>
  refuse(409, "holdout_image_not_allowed", "holdout policy prevents this operation");

function throwIfAborted(signal?: AbortSignal) {
  if (signal?.aborted) throw new DOMException("The operation was aborted.", "AbortError");
}

// Reads resolve after a short jittered delay and honour an abort that lands while they wait.
async function respond<T>(value: T, signal?: AbortSignal): Promise<T> {
  throwIfAborted(signal);
  const out = await delay(value, 20);
  throwIfAborted(signal);
  return out;
}

function policyOf(repoId: string): EvalPublicationPolicy {
  const stored = policies.get(repoId);
  return {
    repo_id: repoId,
    revision: stored?.revision ?? 0,
    draft_pr_enabled: stored?.draft_pr_enabled ?? true,
    expected_checks: clone(stored?.expected_checks ?? []),
  };
}

function repoOrNotFound(repoId: string) {
  const repo = repos.find((r) => r.id === repoId);
  if (!repo) throw notFound();
  return repo;
}

function findEval(id: string): MockEval {
  const found = evals.find((e) => e.id === id && e.owned);
  if (!found) throw notFound();
  return found;
}

const orderTrials = (trials: MockTrial[]) =>
  [...trials].sort((a, b) => a.ordinal - b.ordinal || a.candidate.localeCompare(b.candidate));

// The wire row: the model's serial-gate and wall bookkeeping never leaves the mock.
function wireTrial(t: MockTrial): EvalTrial {
  const wire: Partial<MockTrial> = { ...t };
  delete wire.runTerminal;
  delete wire.usageFinalized;
  delete wire.wallStartedAt;
  delete wire.wallElapsedSeconds;
  return clone(wire) as EvalTrial;
}

// The limit a trial that starts now is stamped with: the frozen base plus every extension.
const effectiveWall = (e: MockEval): number => e.summary.trial_wall_seconds + e.extensions.reduce((n, x) => n + x.seconds, 0);

// evalsvc/wall_view.go extensionDelivery: pending while a trial that still runs has not acknowledged it;
// otherwise failed when a row failed or can no longer be acknowledged, else applied.
function extensionDelivery(e: MockEval, x: MockExtension): EvalExtensionDelivery {
  let failed = false;
  for (const d of x.deliveries) {
    if (d.state === "pending") {
      if (e.status === "running" && e.trials.find((t) => t.id === d.trialId)?.status === "running") return "pending";
      failed = true;
    } else if (d.state === "failed") {
      failed = true;
    }
  }
  return failed ? "failed" : "applied";
}

// The state of the newest extension that targeted this trial.
function trialDelivery(e: MockEval, t: MockTrial): EvalExtensionDelivery | undefined {
  let newest: EvalExtensionDelivery | undefined;
  for (const x of e.extensions) newest = x.deliveries.find((d) => d.trialId === t.id)?.state ?? newest;
  return newest;
}

// wall_view.go trialTimeLimit, with the mock's clock: a running trial's elapsed seconds are the control's
// value, because mock time never advances on its own.
function timeLimitOf(e: MockEval, t: MockTrial): EvalTrialTimeLimit | undefined {
  if (t.status !== "running" || t.wallStartedAt === undefined) return undefined;
  const wall = effectiveWall(e);
  const elapsed = Math.min(Math.max(t.wallElapsedSeconds ?? 0, 0), wall);
  const used = Math.floor((100 * elapsed) / wall);
  const delivery = trialDelivery(e, t);
  return {
    started_at: t.wallStartedAt,
    deadline_at: new Date(Date.parse(t.wallStartedAt) + wall * 1000).toISOString(),
    wall_seconds: wall,
    used_percent: used,
    near_limit: nearLimitPercent > 0 && used >= nearLimitPercent,
    ...(delivery ? { extension_delivery: delivery } : {}),
  };
}

function trialView(e: MockEval, t: MockTrial): EvalTrial {
  const limit = timeLimitOf(e, t);
  return { ...wireTrial(t), ...(limit ? { time_limit: limit } : {}) };
}

function viewOf(e: MockEval): EvalView {
  return clone<EvalView>({
    id: e.id,
    repo_id: e.repoId,
    issue_iid: e.issueIid,
    revision: e.revision,
    status: e.status,
    ...(e.failureReason ? { failure_reason: e.failureReason } : {}),
    ...(e.finishedAt ? { finished_at: e.finishedAt } : {}),
    admission_summary: e.summary,
    trials: orderTrials(e.trials).map((t) => trialView(e, t)),
    wall_extensions: e.extensions.map((x) => ({
      id: x.id,
      seconds: x.seconds,
      created_at: x.createdAt,
      wall_seconds_after: x.wallSecondsAfter,
      delivery: extensionDelivery(e, x),
    })),
    effective_trial_wall_seconds: effectiveWall(e),
    near_limit_percent: nearLimitPercent,
  });
}

function reportOf(e: MockEval): EvalReport {
  const view = viewOf(e);
  const grading = e.summary.grading !== undefined;
  const counts = (e.summary.candidates ?? []).map(({ label }) => {
    const count: EvalReportCandidate = { label, passes: 0, denominator: 0, infrastructure_failures: 0 };
    for (const trial of e.trials) {
      if (trial.candidate !== label) continue;
      if (trial.status === "infra_failure") count.infrastructure_failures += 1;
      else if (grading && (trial.status === "running" || (trial.status === "not_started" && !trial.failure_reason))) {
        count.pending = (count.pending ?? 0) + 1;
      } else if (grading && trial.status === "completed" && (trial.patch_size ?? 0) > 0) {
        count.ungraded = (count.ungraded ?? 0) + 1;
      } else if (grading || trial.status === "failed" || trial.status === "completed") {
        count.denominator += 1;
        if (!grading && trial.status === "completed" && (trial.patch_size ?? 0) > 0) count.passes += 1;
      }
    }
    if (grading) {
      count.all_trials_passed = count.passes < count.denominator ? "no"
        : count.pending || count.ungraded || !count.denominator ? "unavailable" : "yes";
    }
    return count;
  });
  return clone({
    ...view,
    candidate_counts: counts,
    cost_notice: "Only metered costs count toward the soft spend threshold. Subscription and unreported costs are unknown.",
    timing_notice: "Active time includes any usage-limit waits.",
    ...e.evidence,
  });
}

function toRecord(seed: MockEvalSeed): MockEval {
  const summary = clone(seed.summary);
  const trials = seed.trials.map((t) => ({ ...clone(t), id: mockUuid(1) }));
  return {
    id: seed.id,
    owned: seed.owned,
    repoId: seed.repo_id,
    issueIid: seed.issue_iid,
    issueTitle: seed.issue_title,
    issueBody: seed.issue_body,
    confirmed: seed.status !== "draft",
    createdAt: seed.created_at,
    status: seed.status,
    revision: seed.revision,
    failureReason: seed.failure_reason,
    finishedAt: seed.finished_at,
    summary,
    trials,
    comparisonFixture: seed.comparison_fixture,
    ...(seed.comparison_fixture ? { evidence: mockCompletedEvalEvidence(seed.id, trials.map(wireTrial), mockUuid(0xb)) } : {}),
    baseSha: summary.base_sha,
    implicitBase: summary.publication?.implicit_base ?? true,
    requestedPublication: summary.publication?.reason === "local_requested" ? "local" : "",
    teardownPending: false,
    versions: [],
    attempts: [],
    extensions: [],
  };
}

// ── Trial runs in the mock runs store ─────────────────────────────────────────

// Run ids of trials admitted or cloned after load. Seeded owned trials use fixed suffixes (data/evals.ts);
// this counter starts above them and is never reset, so a run id is never reused after a fixtures reset
// (a discarded recovery archive is keyed by run id).
let runIdSeq = 0x100;
const nextTrialRunId = () => `e7a1000a-0000-4000-8000-${(++runIdSeq).toString(16).padStart(12, "0")}`;
// The run ids this module put into the shared runs store, so a reset removes exactly those.
const registeredRunIds = new Set<string>();

// Mirrors an owned eval's trial into the shared runs store as an `eval_trial` run, so the run page and the
// recovery section resolve it. Reads `state.runs` on every call: a test may reassign the Map.
function syncTrialRun(e: MockEval, t: MockTrial, seededAt?: string) {
  if (!e.owned || !t.run_id) return;
  const cand = e.summary.candidates?.find((c) => c.label === t.candidate);
  if (!cand) return;
  const id = t.run_id;
  // A trial that is not terminal is running; a terminal one is completed or cancelled, anything else failed.
  const status: RunStatus = !t.runTerminal ? "running" : t.status === "completed" || t.status === "cancelled" ? t.status : "failed";
  const terminal = status !== "running";
  const existing = state.runs.get(id);
  if (!existing) {
    const at = seededAt ?? nowIso();
    const row: Run = {
      ...mockRuns[0],
      id,
      kind: "eval_trial",
      repo_id: e.repoId,
      status,
      issue_iid: null,
      issue_web_url: null,
      issue_title: e.issueTitle,
      issue_description: e.issueBody,
      report_only: true,
      auto_approve: true,
      wait_on_limit: true,
      harness: cand.harness as Harness,
      model: cand.model,
      effort: cand.effort ?? null,
      model_source: null,
      title: null,
      usage: t.usageFinalized ? {
        input_tokens: 18_500, output_tokens: 1_940, cache_read_tokens: 2_500, cache_creation_tokens: 0,
        cost_status: t.cost_status === "metered" ? "metered" : "unreported",
        cost_usd: t.cost_usd ?? 0,
      } : null,
      created_at: at,
      updated_at: at,
      status_since: at,
      ...(terminal ? { finished_at: at } : {}),
    };
    state.runs.set(id, { ...row, progress: deriveMockProgress(row) });
    if (!state.messages.has(id)) state.messages.set(id, []);
    registeredRunIds.add(id);
    return;
  }
  if (existing.status !== status) {
    patchRun(id, { status, ...(terminal ? { finished_at: nowIso() } : {}) });
  }
}

function loadFixtures(seed: "fixtures" | "empty") {
  counter = 0;
  savedWeightsByOwner.clear();
  for (const id of registeredRunIds) {
    state.runs.delete(id);
    state.messages.delete(id);
  }
  registeredRunIds.clear();
  evals = mockEvalSeeds.filter((s) => seed === "fixtures" || !s.owned).map(toRecord);
  for (const e of evals) for (const t of e.trials) syncTrialRun(e, t, e.createdAt);
  policies = new Map(Object.entries(mockEvalPolicySeeds).map(([repo, p]) => [repo, clone(p)]));
  images = new Set(mockHoldoutImageSeeds);
  imageGen = new Map();
  instanceGen = 0;
  holdoutsEnabled = false;
  hostingEnabled = true;
  closedIssues = new Set();
  cancelConflictNext = false;
  pairedAdmissionEnabled = true;
  wallExtendEnabled = true;
  extendCapSeconds = 57_600;
  wallCeilingSeconds = 86_400;
  extendWorkersSupported = true;
  nearLimitPercent = 85;
  extendFaults = [];
}
loadFixtures("fixtures");

// ── Publication resolution (publication_policy.go: observePublication / resolvePublication) ──

function resolvePublication(
  e: MockEval,
  requested: string,
  baseSha: string,
  targetRef: string,
  repository = repoOrNotFound(e.repoId).path_with_namespace,
): EvalPublicationDisclosure {
  const policy = policyOf(e.repoId);
  const reason =
    requested === "local" ? "local_requested" : requested === "" && !policy.draft_pr_enabled ? "repository_opted_out" : "";
  if (reason) {
    return {
      mode: "local",
      reason,
      repo_id: e.repoId,
      repository,
      policy_revision: policy.revision,
      implicit_base: e.implicitBase,
      max_drafts: 0,
    };
  }
  return {
    mode: "draft_pr",
    repo_id: e.repoId,
    repository,
    policy_revision: policy.revision,
    audience: "private",
    target_ref: targetRef,
    implicit_base: e.implicitBase,
    base_sha: baseSha,
    max_drafts: e.summary.max_trials,
    automation_notice:
      "Draft pull requests expose trial changes to the repository audience and trigger CI and installed apps and bots.",
    review_lifetime_seconds: 7 * 24 * 60 * 60,
    ...(policy.expected_checks.length > 0 ? { expected_check_pairs: policy.expected_checks } : {}),
  };
}

// ── Create ────────────────────────────────────────────────────────────────────

function normalizeReviewer(reviewer: EvalReviewer, field: string): EvalReviewer {
  if (
    (reviewer.harness !== "claude" && reviewer.harness !== "codex") ||
    !reviewer.model ||
    reviewer.model === "inherit"
  ) {
    throw invalid(`${field} requires a valid harness and explicit model`);
  }
  return { harness: reviewer.harness, model: reviewer.model, effort: reviewer.effort || "high", ...(reviewer.provider ? { provider: reviewer.provider } : {}) };
}

function normalizeCreate(body: EvalCreateRequest): EvalCreateRequest {
  const key = body.idempotency_key;
  if (!body.repo_id || !Number.isInteger(body.issue_iid) || body.issue_iid <= 0 || typeof key !== "string" ||
    key.trim() === "" || key.length > 256) {
    throw invalid();
  }
  if (body.publish !== undefined && body.publish !== "local" && body.publish !== "draft-pr") {
    throw invalid("expected local or draft-pr publication");
  }
  const base = body.base_sha?.toLowerCase();
  if (base && !FULL_SHA.test(base)) throw invalid("expected a full base SHA");
  const threshold = body.spend_threshold_usd;
  if (threshold !== undefined && (!Number.isFinite(threshold) || threshold < 0)) {
    throw invalid("expected a finite non-negative spend threshold");
  }
  const candidates = body.candidates ?? [];
  if (candidates.length !== 2 && !(candidates.length === 1 && candidates[0].trials === 1)) {
    throw invalid("expected two candidates, or one legacy candidate with one trial");
  }
  const normalized = candidates.map((c) => {
    if ((c.label !== "a" && c.label !== "b") || !Number.isInteger(c.trials) || c.trials < 1 || c.trials > 3) {
      throw invalid("invalid candidate label, trials or provider");
    }
    if ((c.harness !== "claude" && c.harness !== "codex") || !c.model) throw invalid("invalid candidate harness or model");
    return { label: c.label, harness: c.harness, model: c.model, effort: c.effort || "high", ...(c.provider_id ? { provider_id: c.provider_id } : {}), trials: c.trials };
  });
  if (normalized.length === 2) {
    if (normalized[0].label === normalized[1].label) throw invalid("candidate labels must be unique");
    normalized.sort((x, y) => x.label.localeCompare(y.label));
  }
  const lead = body.lead_reviewer ? normalizeReviewer(body.lead_reviewer, "lead_reviewer") : undefined;
  let cross: EvalReviewer | undefined;
  if (body.cross_reviewer) {
    if (!lead) throw invalid("cross_reviewer requires lead_reviewer");
    const opposite = lead.harness === "claude" ? "codex" : "claude";
    if (body.cross_reviewer.harness && body.cross_reviewer.harness !== opposite) {
      throw invalid("cross_reviewer must use the opposite harness");
    }
    cross = normalizeReviewer({ ...body.cross_reviewer, harness: opposite }, "cross_reviewer");
  }
  return {
    ...(body.publish ? { publish: body.publish } : {}),
    repo_id: body.repo_id,
    issue_iid: body.issue_iid,
    ...(base ? { base_sha: base } : {}),
    idempotency_key: key,
    ...(threshold !== undefined ? { spend_threshold_usd: threshold } : {}),
    candidates: normalized,
    ...(lead ? { lead_reviewer: lead } : {}),
    ...(cross ? { cross_reviewer: cross } : {}),
    ...(body.paired ? { paired: true } : {}),
    // null or absent is omitted; an explicit value (even the 7200 default) stays so the digest differs.
    ...(typeof body.trial_wall_seconds === "number" ? { trial_wall_seconds: body.trial_wall_seconds } : {}),
  };
}

// A rough estimate: unknown (null, never zero) when any candidate runs on an organization-funded provider.
function estimateSpend(req: EvalCreateRequest): number | null {
  let total = 0;
  for (const c of req.candidates) {
    if (c.provider_id) return null;
    total += c.trials * (c.harness === "claude" ? 1.85 : 1.2);
  }
  return Math.round(total * 100) / 100;
}

const MOCK_DEFAULT_TRIAL_WALL_SECONDS = 7200;
const MOCK_MIN_TRIAL_WALL_SECONDS = 1800;
const MOCK_MAX_TRIAL_WALL_SECONDS = 21600;

// The server decodes trial_wall_seconds into *int64 before the idempotency replay, so a fraction,
// a string or an out-of-int64 value is a plain 400 and never a replay conflict. This approximates
// that strict decoding on already parsed JS values: JSON tokens like 1800.0 cannot be told apart
// from 1800 here.
function checkTrialWallDecode(body: EvalCreateRequest): void {
  const v = (body as { trial_wall_seconds?: unknown }).trial_wall_seconds;
  if (v === undefined || v === null) return;
  if (typeof v !== "number" || !Number.isFinite(v) || !Number.isInteger(v) || Math.abs(v) >= 2 ** 63) {
    throw new ApiError(400, "invalid eval request body", { error: "invalid eval request body" });
  }
}

function create(body: EvalCreateRequest, providers: ProviderDTO[]): EvalView {
  checkTrialWallDecode(body);
  const req = normalizeCreate(body);
  const digest = stable(req);
  const replay = evals.find((e) => e.owned && e.idempotencyKey === req.idempotency_key);
  if (replay) {
    if (replay.requestDigest !== digest) {
      throw refuse(409, "eval_idempotency_conflict", "idempotency key was already used for a different request");
    }
    return viewOf(replay);
  }
  // admission.go: with the rollout flag off, a paired create that is not a replay is refused.
  if (req.paired && !pairedAdmissionEnabled) {
    throw refuse(409, "paired_admission_disabled", "paired admission is not enabled on this instance");
  }
  // The bounds are checked after the replay and the paired-disabled refusal. The mock's instance
  // maximum is fixed at 21600 (6 hours); the real one is min(RUN_TIMEOUT, 24 days).
  if (
    req.trial_wall_seconds !== undefined &&
    (req.trial_wall_seconds < MOCK_MIN_TRIAL_WALL_SECONDS || req.trial_wall_seconds > MOCK_MAX_TRIAL_WALL_SECONDS)
  ) {
    throw invalid(
      `trial_wall_seconds must be from ${MOCK_MIN_TRIAL_WALL_SECONDS} to ${MOCK_MAX_TRIAL_WALL_SECONDS} seconds`,
    );
  }
  // The server reads the forge before it takes the owner lock, so a missing repo or a closed issue
  // answers before the request-shape checks that need the lock.
  if (req.lead_reviewer && req.candidates.length === 2) {
    repoOrNotFound(req.repo_id);
    if (closedIssues.has(`${req.repo_id}#${req.issue_iid}`)) throw refuse(409, "issue_not_open", "issue is not open");
  }
  if (!req.lead_reviewer) throw invalid("new evals require lead_reviewer");
  if (req.candidates.length !== 2) throw invalid("new evals require candidates a and b");
  if (evals.filter((e) => e.owned && !isTerminal(e.status)).length >= MAX_NON_TERMINAL) {
    throw invalid("owner already has two non-terminal evals");
  }
  repoOrNotFound(req.repo_id);
  for (const candidate of req.candidates) {
    const provider = providers.find((option) => option.id === candidate.provider_id);
    if (provider && provider.engine !== candidate.harness) {
      if (provider.credential_mode === "operator_key") throw notFound();
      throw invalid("provider and candidate harness differ");
    }
  }

  const maxTrials = req.candidates.reduce((n, c) => n + c.trials, 0);
  const baseSha = req.base_sha ?? MOCK_EVAL_DEFAULT_BASE;
  const id = mockUuid(0xe);
  const lead = req.lead_reviewer;
  const cross = req.cross_reviewer;
  const endpointOf = (r: EvalReviewer) => (r.provider ? PROVIDER_ENDPOINT : ENDPOINTS[r.harness]);
  const pairwise = 2 * Math.min(req.candidates[0].trials, req.candidates[1].trials) * (cross ? 2 : 1);
  const record: MockEval = {
    id,
    owned: true,
    repoId: req.repo_id,
    issueIid: req.issue_iid,
    issueTitle:
      state.boards.get(req.repo_id)?.cards.find((c) => c.iid === req.issue_iid)?.title ?? `Issue #${req.issue_iid}`,
    issueBody: "The issue description frozen when this eval was created.",
    confirmed: false,
    createdAt: nowIso(),
    status: "draft",
    revision: 1,
    summary: {
      issue_digest: fakeDigest(`${req.repo_id}#${req.issue_iid}`),
      base_sha: baseSha,
      max_trials: maxTrials,
      trial_wall_seconds: req.trial_wall_seconds ?? MOCK_DEFAULT_TRIAL_WALL_SECONDS,
      estimated_spend_usd: estimateSpend(req),
      ...(req.spend_threshold_usd !== undefined ? { spend_threshold_usd: req.spend_threshold_usd } : {}),
      // loadView appends the paired sentence to the stored notice; the mock stores the answered text.
      capacity_notice: req.paired
        ? `${MOCK_EVAL_CAPACITY_NOTICE} ${MOCK_EVAL_PAIRED_CAPACITY_SENTENCE}`
        : MOCK_EVAL_CAPACITY_NOTICE,
      paired: req.paired === true,
      spend_notice:
        "Only metered costs from prior trials and grades count. Subscription and unreported costs are unknown. The threshold provides no hard cost ceiling.",
      has_repo_env: false,
      max_iterations: 40,
      plan_max_revisions: 3,
      repo_devbox_opt_in: true,
      tool_packages: [],
      candidates: req.candidates.map((c) => ({ ...c })),
      grading: {
        lead_reviewer: lead,
        endpoint: endpointOf(lead),
        ...(cross ? { cross_reviewer: cross, cross_endpoint: endpointOf(cross) } : {}),
        rubric_version: 1,
        admission_notice:
          "If grade admission is disabled, trials can incur charges while their grades remain pending until admission opens. Pairwise grading requires an M3-capable API and worker fleet. Keep older binaries out of service while pairwise drafts or evals are active.",
        max_pairwise_runs: pairwise,
        max_runs: maxTrials * (cross ? 2 : 1),
      },
    },
    trials: [],
    baseSha,
    implicitBase: !req.base_sha,
    idempotencyKey: req.idempotency_key,
    requestDigest: digest,
    requestedPublication: req.publish === "draft-pr" ? "draft_pr" : (req.publish ?? ""),
    teardownPending: false,
    versions: [],
    attempts: [],
    extensions: [],
  };
  record.summary.publication = resolvePublication(record, record.requestedPublication, baseSha, MOCK_EVAL_TARGET_REF);
  // Every trial row exists from the start, not_started and without a run.
  for (let ordinal = 1; ordinal <= 3; ordinal++) {
    for (const c of req.candidates) {
      if (ordinal <= c.trials) record.trials.push({ id: mockUuid(1), candidate: c.label, ordinal, status: "not_started" });
    }
  }
  evals.push(record);
  return viewOf(record);
}

// ── Holdout helpers ───────────────────────────────────────────────────────────

const latestVersion = (e: MockEval): MockVersion | undefined => e.versions[e.versions.length - 1];

function attemptsOf(e: MockEval, version: number): MockAttempt[] {
  return e.attempts.filter((a) => a.version === version).sort((a, b) => a.ordinal - b.ordinal);
}

const verificationOf = (a: MockAttempt | undefined): EvalHoldoutMetadata["verification"] =>
  a ? (a.verdict ?? (a.state === "finished" ? "ungradable" : a.state)) : "unverified";

function holdoutMeta(e: MockEval, v: MockVersion, a: MockAttempt | undefined): EvalHoldoutMetadata {
  return clone<EvalHoldoutMetadata>({
    ...(a ? { attempt_id: a.id } : {}),
    version: v.version,
    revision: e.revision,
    bundle_digest: v.bundleDigest,
    image_digest: v.imageDigest,
    base_sha: v.baseSha,
    verification: verificationOf(a),
    ...(a?.reason ? { reason: a.reason } : {}),
    ...(a?.elapsedMs !== undefined ? { elapsed_ms: a.elapsedMs } : {}),
  });
}

const imageGenOf = (digest: string) => imageGen.get(digest) ?? 0;

function revokeOpenAttempts(e: MockEval) {
  for (const a of e.attempts) if (a.state === "pending" || a.state === "active") a.state = "revoked";
}

// The gate every draft-only holdout route passes (lockHoldoutParent): state, teardown, then the instance switch.
function holdoutDraft(id: string): MockEval {
  const e = findEval(id);
  if (e.status !== "draft") throw stateConflict();
  if (e.teardownPending) throw teardownPending();
  if (!holdoutsEnabled) throw holdoutsDisabled503();
  return e;
}

async function readFileText(file: File): Promise<string> {
  if (typeof file.text === "function") return file.text();
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result));
    reader.onerror = () => reject(reader.error);
    reader.readAsText(file);
  });
}

// Stores a new bundle version for a draft (the successful half of PutHoldout).
function attachBundle(e: MockEval, bundleText: string, imageDigest: string) {
  revokeOpenAttempts(e);
  const version: MockVersion = {
    version: (latestVersion(e)?.version ?? 0) + 1,
    bundleDigest: fakeDigest(bundleText),
    imageDigest,
    baseSha: e.baseSha,
    hasBundle: true,
    verificationAttempts: 0,
  };
  e.versions.push(version);
  e.revision += 1;
  return version;
}

// ── Confirm and serial or paired admission ────────────────────────────────────

// NextPendingEvalTrial (store/queries/evals.sql): the next not_started trial by ordinal then label,
// only while no earlier trial is running, has a non-terminal run, or has unfinalized usage. A paired
// eval admits that trial's whole ordinal round together (A and B, or one trial in a later round of
// an uneven eval) behind the same gate, so a round opens only after the previous round settled.
function nextPendingTrials(e: MockEval): MockTrial[] {
  const blocked = e.trials.some(
    (t) => t.status === "running" || (t.run_id !== undefined && (!t.usageFinalized || !t.runTerminal)),
  );
  if (blocked) return [];
  const pending = orderTrials(e.trials).filter((t) => t.status === "not_started" && !t.failure_reason && t.run_id === undefined);
  const first = pending[0];
  if (!first) return [];
  return e.summary.paired ? pending.filter((t) => t.ordinal === first.ordinal) : [first];
}

function admitTrial(e: MockEval, trial: MockTrial) {
  trial.run_id = nextTrialRunId();
  trial.status = "running";
  trial.runTerminal = false;
  trial.usageFinalized = false;
  trial.queue_ms = 2_000;
  trial.limit_wait_count = 0;
  trial.wallStartedAt = nowIso();
  trial.wallElapsedSeconds = 0;
  syncTrialRun(e, trial);
}

function holdoutAdmission(e: MockEval) {
  const v = latestVersion(e);
  if (!v) return;
  if (!holdoutsEnabled) throw refuse(409, "holdouts_disabled", "holdout policy prevents confirmation");
  if (!images.has(v.imageDigest)) throw refuse(409, "holdout_image_not_allowed", "holdout policy prevents confirmation");
  if (!v.hasBundle || v.baseSha !== e.baseSha) throw reuploadRequired();
  // The eval_holdout_admission view reads only the attempt at the version's current verification
  // ordinal (its latest). An earlier red does not count while a newer attempt is open or not red.
  const latest = attemptsOf(e, v.version).find((a) => a.ordinal === v.verificationAttempts);
  if (
    !latest ||
    latest.state !== "finished" ||
    latest.verdict !== "red" ||
    latest.instanceGen !== instanceGen ||
    latest.imageGen !== imageGenOf(v.imageDigest)
  ) {
    throw refuse(409, "holdout_verification_required", "verify that the attached holdout fails on the pinned base before confirming");
  }
}

// refreshPublicationAdmission: when what the forge reports now (or the repo's policy) no longer
// matches the disclosure the owner saw, the draft is rewritten at a new revision and the confirm
// answers 409 with the refreshed draft as its body.
function refreshPublication(e: MockEval): EvalView | null {
  const old = e.summary.publication;
  if (!old) return null;
  const targetRef = e.liveTargetRef ?? old.target_ref ?? MOCK_EVAL_TARGET_REF;
  const repository = e.liveRepository ?? repoOrNotFound(e.repoId).path_with_namespace;
  let next = resolvePublication(e, e.requestedPublication, e.baseSha, targetRef, repository);
  // admission.go reads the target head only for an implicit-base draft whose target ref or
  // repository path changed; a head advance on the same target leaves the frozen base alone.
  const retargeted = old.target_ref !== targetRef || old.repository !== repository;
  const head = e.liveTargetHead;
  if (next.mode === "draft_pr" && e.implicitBase && retargeted && head !== undefined && head !== e.baseSha) {
    next = resolvePublication(e, e.requestedPublication, head, targetRef, repository);
  }
  const moved = next.mode === "draft_pr" && next.base_sha !== e.baseSha;
  const baseSha = moved ? (next.base_sha as string) : e.baseSha;
  if (stable(next) === stable(old)) return null;
  e.summary.publication = next;
  e.revision += 1;
  if (moved) {
    e.baseSha = baseSha;
    e.summary.base_sha = baseSha;
    revokeOpenAttempts(e);
    const v = latestVersion(e);
    if (v) v.hasBundle = false;
  }
  return viewOf(e);
}

function confirm(id: string, body: EvalConfirmRequest): EvalView {
  // Service.Confirm refuses a non-positive revision before it looks the eval up.
  if (!Number.isInteger(body.revision) || body.revision <= 0) throw invalid();
  const e = findEval(id);
  if (e.revision !== body.revision) throw revisionConflict();
  if (e.status === "draft") {
    if (e.teardownPending) throw teardownPending();
    if (closedIssues.has(`${e.repoId}#${e.issueIid}`)) throw refuse(409, "issue_not_open", "issue is not open");
  }
  const grading = e.summary.grading;
  if (grading) {
    if (!body.confirm_grading) throw invalid("confirm_grading is required for this revision");
    if (grading.cross_reviewer && !body.confirm_cross_grading) {
      throw invalid("confirm_cross_grading is required for this revision; use an updated CLI to review both destinations");
    }
    if ((grading.max_pairwise_runs ?? 0) > 0 && !body.confirm_pairwise_grading) {
      throw invalid("confirm_pairwise_grading is required for this revision; use an updated CLI to review the pairwise run maximum");
    }
  }
  if (e.status !== "draft") {
    if (e.confirmed) return viewOf(e);
    throw revisionConflict();
  }

  const refreshed = refreshPublication(e);
  if (refreshed) {
    const message = "publication admission changed. Review the refreshed summary before confirming its revision";
    throw new ApiError(409, message, { ...refreshed, error: message });
  }
  holdoutAdmission(e);
  e.status = "running";
  e.confirmed = true;
  // admission.go: with the spend threshold already reached (a zero threshold at confirm), the
  // server confirms but admits no trial. Every unstarted trial records spend_threshold; a graded
  // eval moves to grading (stopGradedEvalAtSpendThreshold), any other completes (StopEvalAdmission).
  if (spendThresholdReached(e)) {
    stopTrialAdmission(e);
    return viewOf(e);
  }
  for (const trial of nextPendingTrials(e)) admitTrial(e, trial);
  return viewOf(e);
}

// EvalSpendThresholdReached: finalized trial costs (the mock has no grading costs) at or above the threshold.
function spendThresholdReached(e: MockEval): boolean {
  const threshold = e.summary.spend_threshold_usd;
  if (threshold === undefined) return false;
  const spent = e.trials.reduce((sum, t) => sum + (t.usageFinalized ? (t.cost_usd ?? 0) : 0), 0);
  return spent >= threshold;
}

function stopTrialAdmission(e: MockEval): void {
  for (const trial of e.trials) {
    if (trial.status === "not_started" && !trial.failure_reason && trial.run_id === undefined) {
      trial.failure_reason = "spend_threshold";
    }
  }
  if (e.trials.some((trial) => trial.run_id !== undefined && (!trial.runTerminal || !trial.usageFinalized))) return;
  const graded = e.summary.grading !== undefined || latestVersion(e) !== undefined;
  e.status = graded ? "grading" : "completed";
  if (!graded) e.finishedAt = nowIso();
}

// ── Public surface ────────────────────────────────────────────────────────────

const toListItem = (e: MockEval): EvalListItem => ({
  id: e.id,
  repo_id: e.repoId,
  issue_iid: e.issueIid,
  created_at: e.createdAt,
  status: e.status,
  revision: e.revision,
  ...(e.failureReason ? { failure_reason: e.failureReason } : {}),
});

// Newest first by (created_at, id), the server's keyset order. The cursor is opaque base64url JSON.
function list(cursor: string | undefined): EvalListPage {
  let cursorAt: { at: string; id: string } | null = null;
  if (cursor) {
    try {
      const parsed = JSON.parse(atob(cursor.replace(/-/g, "+").replace(/_/g, "/"))) as { at?: unknown; id?: unknown };
      if (cursor.length > 256 || typeof parsed.at !== "string" || typeof parsed.id !== "string" || !parsed.id) throw new Error("cursor");
      cursorAt = { at: parsed.at, id: parsed.id };
    } catch {
      throw invalid();
    }
  }
  const last = cursorAt;
  const sorted = evals
    .filter((e) => e.owned)
    .sort((a, b) => (a.createdAt === b.createdAt ? (a.id < b.id ? 1 : -1) : a.createdAt < b.createdAt ? 1 : -1));
  const after = last
    ? sorted.filter((e) => e.createdAt < last.at || (e.createdAt === last.at && e.id < last.id))
    : sorted;
  const page = after.slice(0, PAGE_SIZE);
  const out: EvalListPage = { evals: page.map(toListItem) };
  if (after.length > PAGE_SIZE) {
    const tail = page[page.length - 1];
    out.next_cursor = btoa(JSON.stringify({ at: tail.createdAt, id: tail.id }))
      .replace(/\+/g, "-")
      .replace(/\//g, "_")
      .replace(/=+$/, "");
  }
  return out;
}

// control.go cancel(): a terminal eval is a success that returns the current view unchanged (it
// only revokes publication authority, which the mock does not model). The 409 eval_state_conflict
// arises only from an unknown status or exhausted claim retries; failNextCancelWithConflict stands
// in for that rare case.
function cancel(id: string): EvalView {
  const e = findEval(id);
  if (cancelConflictNext) {
    cancelConflictNext = false;
    throw stateConflict();
  }
  if (isTerminal(e.status)) return viewOf(e);
  revokeOpenAttempts(e);
  e.status = "cancelled";
  e.finishedAt = nowIso();
  for (const t of e.trials) {
    if (t.status === "not_started" && !t.failure_reason) t.failure_reason = "cancelled";
    if (t.status === "running") {
      t.status = "cancelled";
      t.failure_reason = "cancelled";
      t.runTerminal = true;
    }
    syncTrialRun(e, t);
  }
  return viewOf(e);
}

// A refusal that names the limit that refused it and the room it leaves, never below 0 (extend.go limitRefusal).
function limitRefusal(reason: string, message: string, limit: number, used: number): ApiError {
  return new ApiError(409, message, { error: message, reason, limit_seconds: limit, room_seconds: Math.max(limit - used, 0) });
}

// extend.go normalizeExtend: the body is checked before the eval is looked up, so a bad body answers 400
// for a foreign id too.
function normalizeExtend(body: EvalExtendRequest): { seconds: number; key: string } {
  const { seconds, idempotency_key: key } = (body ?? {}) as Partial<EvalExtendRequest>;
  if (typeof seconds !== "number" || !Number.isInteger(seconds) || seconds < 60 || seconds > 2_147_483_647) {
    throw invalid("seconds must be from 60 to 2147483647");
  }
  if (typeof key !== "string" || key === "" || key.includes("\0") || new TextEncoder().encode(key).length > 256) {
    throw invalid("idempotency_key must be from 1 to 256 bytes of text");
  }
  return { seconds, key };
}

// extend.go extendOnce, in its refusal order: body, owner scope, the locked replay (which wins over every
// refusal below it), the rollout flag, the eval's state, a trial that already hit its wall, a running trial
// already past its deadline, a worker that cannot acknowledge, then the cap, the instance ceiling and the
// longest a worker can time.
function extend(id: string, body: EvalExtendRequest): EvalView {
  const { seconds, key } = normalizeExtend(body);
  const e = findEval(id);
  const prior = e.extensions.find((x) => x.key === key);
  if (prior) {
    if (prior.seconds !== seconds) {
      throw refuse(409, "eval_idempotency_conflict", "idempotency key was already used for a different request");
    }
    return viewOf(e);
  }
  if (!wallExtendEnabled) {
    throw refuse(409, "eval_extend_disabled", "extending a running eval's trial time limit is not enabled on this instance");
  }
  if (e.status !== "running") throw stateConflict();
  const current = effectiveWall(e);
  const running = e.trials.filter((t) => t.status === "running");
  if (e.trials.some((t) => t.status === "failed" && t.failure_reason === "wall_exceeded")) {
    throw limitRefusal(
      "eval_extend_wall_exceeded",
      `a trial already failed at its ${current}-second time limit, which can no longer be extended`,
      current,
      current,
    );
  }
  if (running.some((t) => (t.wallElapsedSeconds ?? 0) >= current)) {
    throw limitRefusal(
      "eval_extend_deadline_passed",
      `a running trial is already past its ${current}-second time limit, so the limit can no longer be extended`,
      current,
      current,
    );
  }
  if (running.length > 0 && !extendWorkersSupported) {
    throw refuse(
      409,
      "eval_extend_worker_unsupported",
      "a worker running a trial does not support extending its time limit; wait for the trial to finish on a worker that does, or cancel the eval",
    );
  }
  if (extendCapSeconds <= 0) {
    throw limitRefusal(
      "eval_extend_cap_disabled",
      "extending an eval's trial time limit is turned off: the per-request extension cap is 0",
      0,
      0,
    );
  }
  if (seconds > extendCapSeconds) {
    throw limitRefusal(
      "eval_extend_over_cap",
      `${seconds} seconds is over the per-request extension cap of ${extendCapSeconds} seconds`,
      extendCapSeconds,
      0,
    );
  }
  const after = current + seconds;
  if (after > wallCeilingSeconds) {
    throw limitRefusal(
      "eval_extend_over_ceiling",
      `a ${after}-second time limit is over the instance wall ceiling of ${wallCeilingSeconds} seconds`,
      wallCeilingSeconds,
      current,
    );
  }
  if (after > MOCK_TIMER_MAX_WALL_SECONDS) {
    throw limitRefusal(
      "eval_extend_over_timer_limit",
      `a ${after}-second time limit is over the longest a worker can time, ${MOCK_TIMER_MAX_WALL_SECONDS} seconds`,
      MOCK_TIMER_MAX_WALL_SECONDS,
      current,
    );
  }
  e.extensions.push({
    id: mockUuid(0xd),
    key,
    seconds,
    createdAt: nowIso(),
    wallSecondsAfter: after,
    deliveries: running.map((t) => ({ trialId: t.id, state: "pending" as const })),
  });
  return viewOf(e);
}

function remove(id: string) {
  const e = findEval(id);
  if (e.status === "running" || e.status === "grading") throw stateConflict();
  revokeOpenAttempts(e);
  if (e.teardownPending) throw teardownPending();
  evals = evals.filter((x) => x !== e);
}

function checkPolicyInput(checks: EvalExpectedCheck[]): EvalExpectedCheck[] {
  if (checks.length > MAX_CHECKS) throw invalid();
  const canonical = [...checks].sort((a, b) => a.app_id - b.app_id || (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  canonical.forEach((c, i) => {
    const dup = i > 0 && c.app_id === canonical[i - 1].app_id && c.name === canonical[i - 1].name;
    if (!Number.isInteger(c.app_id) || c.app_id <= 0 || typeof c.name !== "string" || c.name.trim() === "" || c.name.length > 255 || dup) {
      throw invalid();
    }
  });
  return canonical.map((c) => ({ app_id: c.app_id, name: c.name }));
}

export const evalsApi = {
  // The Evals nav badge: the caller's running + grading evals, counted live like the server's
  // owner-scoped count (a foreign eval is excluded).
  evalsInProgressCount: async (): Promise<{ count: number }> => {
    requireSession();
    const count = evals.filter((e) => e.owned && (e.status === "running" || e.status === "grading")).length;
    return respond({ count });
  },
  listEvals: async (cursor?: string, signal?: AbortSignal): Promise<EvalListPage> => {
    requireSession();
    throwIfAborted(signal);
    return respond(list(cursor), signal);
  },

  compareEvals: async (selector: EvalComparisonSelector, signal?: AbortSignal): Promise<EvalComparison> => {
    const owner = requireSession();
    throwIfAborted(signal);
    const invalidSelector = () => {
      const error = "provide up to 50 eval IDs or one SHA-256 fingerprint";
      return new ApiError(400, error, { error });
    };
    if (selector.ids !== undefined && selector.fingerprint !== undefined) throw invalidSelector();
    let selected: MockEval[];
    if (selector.ids) {
      const ids = selector.ids.map((id) => id.toLowerCase());
      if (!ids.length || ids.length > PAGE_SIZE || ids.some((id) =>
        id === "00000000-0000-0000-0000-000000000000" ||
        (!UUID.test(id) && !mockEvalSeeds.some((seed) => seed.id === id)),
      )) throw invalidSelector();
      selected = Array.from(new Set(ids), findEval);
    } else {
      if (!/^[\da-f]{64}$/i.test(selector.fingerprint)) throw invalidSelector();
      if (selector.fingerprint.toLowerCase() !== mockComparisonFingerprint) throw notFound();
      selected = evals.filter((e) => e.owned && e.comparisonFixture);
      if (selected.length > PAGE_SIZE) throw invalid("fingerprint matches more than 50 evals, use explicit eval IDs");
      if (!selected.length) throw notFound();
    }
    const included = selected.filter((e) => e.comparisonFixture);
    const excluded = selected.filter((e) => !e.comparisonFixture).map((e) => ({
      eval_id: e.id,
      reason: e.confirmed && included.length ? "fingerprint_mismatch" : "grading_unavailable",
    }));
    return respond(mockComparison(
      included.map((e) => e.id),
      excluded,
      new Set(included.map((e) => `${e.repoId}/${e.issueIid}`)).size,
      savedWeightsByOwner.get(owner.id),
    ), signal);
  },

  putEvalWeights: async (weights: EvalWeights): Promise<void> => {
    const owner = requireSession();
    const keys = ["quality", "cost", "active_time"] as const;
    if (Object.keys(weights).length !== keys.length || keys.some((key) => {
      const value = weights[key];
      return !Number.isFinite(value) || value < 0 || value > 100 || value !== Number(value.toFixed(2));
    }) || keys.every((key) => weights[key] === 0)) throw invalid();
    savedWeightsByOwner.set(owner.id, clone(weights));
    await respond(undefined);
  },

  getEval: async (id: string, signal?: AbortSignal): Promise<EvalView> => {
    requireSession();
    throwIfAborted(signal);
    return respond(viewOf(findEval(id)), signal);
  },

  getEvalReport: async (id: string, signal?: AbortSignal): Promise<EvalReport> => {
    requireSession();
    throwIfAborted(signal);
    return respond(reportOf(findEval(id)), signal);
  },
  getEvalPatch: async (id: string, trialId: string, signal?: AbortSignal): Promise<Blob> => {
    requireSession();
    throwIfAborted(signal);
    const e = findEval(id);
    const trial = e.trials.find((t) => t.id === trialId);
    const retained = !e.finishedAt || Date.parse(e.finishedAt) > Date.now() - 30 * 24 * 60 * 60 * 1000;
    if (trial?.patch_size === undefined || !retained) throw notFound();
    return respond(new Blob(trial.patch_size === 0 ? [] : [MOCK_EVAL_PATCH], { type: "application/octet-stream" }), signal);
  },
  verifyEvalPublicationCleanup: async (publicationId: string, signal?: AbortSignal): Promise<EvalPublicationCleanupVerification> => {
    requireSession();
    throwIfAborted(signal);
    const released = { publication_id: publicationId, stage: "released" } as const;
    const ownerEvals = evals.filter((e) => e.owned);
    if (ownerEvals.some((e) => e.verifiedCleanupId === publicationId)) return respond(released, signal);
    for (const e of ownerEvals) {
      const publication = e.evidence?.publications?.find((p) => p.rename_cleanup?.publication_id === publicationId);
      if (!publication) continue;
      publication.stage = "released";
      publication.reason = "cleanup_verified";
      delete publication.rename_cleanup;
      e.verifiedCleanupId = publicationId;
      return respond(released, signal);
    }
    throw notFound();
  },

  createEval: async (body: EvalCreateRequest): Promise<EvalView> => {
    requireSession();
    const providers = Array.isArray(body.candidates) && body.candidates.some((candidate) => candidate?.provider_id)
      ? (await providersApi.listProviders()).providers
      : [];
    return delay(create(body, providers), 20);
  },

  confirmEval: async (id: string, body: EvalConfirmRequest): Promise<EvalView> => {
    requireSession();
    return delay(confirm(id, body), 20);
  },

  cancelEval: async (id: string): Promise<EvalView> => {
    requireSession();
    return delay(cancel(id), 20);
  },

  // Issue #5142. A queued fault (evalMockControls.queueExtendFaults) stands in for the network, a busy
  // server or an expired session, consumed one per call: the response to a request that was
  // recorded can be lost ("network_after_record"), and the retry must then replay, not extend again.
  extendEval: async (id: string, body: EvalExtendRequest): Promise<EvalView> => {
    requireSession();
    const fault = extendFaults.shift();
    if (fault === "network") throw new TypeError("Failed to fetch");
    if (fault === "unauthorized") throw new ApiError(401, "request failed (401)", null);
    if (fault === "server_error") throw new ApiError(500, "request failed (500)", null);
    if (fault === "contended") {
      throw refuse(409, "eval_extend_contended", "the eval is busy; retry the extension with the same idempotency key");
    }
    const view = extend(id, body);
    if (fault === "network_after_record") throw new TypeError("Failed to fetch");
    return delay(view, 20);
  },

  deleteEval: async (id: string): Promise<void> => {
    requireSession();
    remove(id);
    return delay(undefined, 20);
  },

  getEvalHoldout: async (id: string, attempt?: string, signal?: AbortSignal): Promise<EvalHoldoutMetadata> => {
    requireSession();
    throwIfAborted(signal);
    if (attempt !== undefined && attempt !== "" && !UUID.test(attempt)) {
      throw new ApiError(400, "invalid holdout attempt identity", { error: "invalid holdout attempt identity" });
    }
    const e = findEval(id);
    const v = latestVersion(e);
    if (!v) throw notFound();
    const attempts = attemptsOf(e, v.version);
    const picked = attempt ? attempts.find((a) => a.id === attempt) : attempts[attempts.length - 1];
    // A named attempt must belong to the latest version; a plain read falls back to "unverified".
    if (attempt && !picked) throw notFound();
    return respond(holdoutMeta(e, v, picked), signal);
  },

  putEvalHoldout: async (id: string, file: File): Promise<EvalHoldoutMetadata> => {
    requireSession();
    if (file.size > MAX_BUNDLE_BYTES) {
      throw refuse(413, "holdout_too_large", "holdout manifest is too large");
    }
    // The server parses the manifest before it looks the eval up. These checks mirror
    // `manifestInput.validate` (api/internal/evalholdout/manifest.go) in order. Server-only, not
    // modelled here: exact/duplicate-key decoding, JSON type and UTF-8 strictness
    // (holdout_invalid_json), identifier safety, argument counts and UTF-8 byte sizes, per-file path
    // and size checks, and the decoded total budget.
    const text = await readFileText(file);
    let manifest: unknown;
    try {
      manifest = JSON.parse(text);
    } catch {
      throw refuse(400, "holdout_invalid_json", "invalid holdout manifest");
    }
    const m = (manifest ?? {}) as Record<string, unknown>;
    const bad = (code: string) => refuse(400, code, "invalid holdout manifest");
    if (m.version !== 1) throw bad("holdout_unsupported_version");
    const imageDigest = m.image_digest;
    if (typeof imageDigest !== "string" || !IMAGE_DIGEST.test(imageDigest)) {
      throw refuse(400, "holdout_invalid_image_digest", "invalid holdout manifest");
    }
    const assertion = typeof m.assertion === "string" ? m.assertion.trim() : "";
    if (assertion.length < 3 || !assertion.slice(1, -1).includes(".")) throw bad("holdout_invalid_assertion");
    const argvOk = (v: unknown): v is string[] =>
      Array.isArray(v) && v.length > 0 && v.every((x) => typeof x === "string") && (v[0] as string).trim() !== "";
    if (!argvOk(m.build_argv) || !argvOk(m.test_argv)) throw bad("holdout_invalid_argv");
    const placeholder = "{UZI_JUNIT_PATH}";
    const junitCount = m.test_argv.slice(1).reduce((n, a) => n + a.split(placeholder).length - 1, 0);
    if (m.test_argv[0].includes(placeholder) || junitCount !== 1) throw bad("holdout_invalid_argv");
    if (!Array.isArray(m.files)) throw bad("holdout_invalid_files");
    const e = holdoutDraft(id);
    if (!images.has(imageDigest)) throw imageDenied409();
    const v = attachBundle(e, text, imageDigest);
    return delay(holdoutMeta(e, v, undefined), 20);
  },

  verifyEvalHoldout: async (id: string): Promise<EvalHoldoutMetadata> => {
    requireSession();
    if (!hostingEnabled) {
      throw refuse(503, "holdout_verifier_unavailable", "holdout verification is unavailable");
    }
    const e = holdoutDraft(id);
    const v = latestVersion(e);
    if (!v) throw notFound();
    if (!v.hasBundle || v.baseSha !== e.baseSha) throw reuploadRequired();
    if (!images.has(v.imageDigest)) throw imageDenied409();
    const open = attemptsOf(e, v.version).find((a) => a.state === "pending" || a.state === "active");
    if (open) return delay(holdoutMeta(e, v, open), 20);
    if (v.verificationAttempts >= MAX_VERIFICATION_ATTEMPTS) {
      throw refuse(409, "holdout_verification_attempts_exhausted", "holdout verification attempt limit reached for this version");
    }
    v.verificationAttempts += 1;
    const attempt: MockAttempt = {
      id: mockUuid(0xb),
      version: v.version,
      state: "pending",
      instanceGen,
      imageGen: imageGenOf(v.imageDigest),
      ordinal: v.verificationAttempts,
    };
    e.attempts.push(attempt);
    return delay(holdoutMeta(e, v, attempt), 20);
  },

  getEvalPublicationPolicy: async (repoId: string): Promise<EvalPublicationPolicy> => {
    requireSession();
    repoOrNotFound(repoId);
    return delay(policyOf(repoId), 20);
  },

  putEvalPublicationPolicy: async (repoId: string, body: EvalPublicationPolicyInput): Promise<EvalPublicationPolicy> => {
    requireSession();
    if (typeof body?.revision !== "number" || typeof body.draft_pr_enabled !== "boolean") throw invalid();
    repoOrNotFound(repoId);
    const current = policyOf(repoId);
    if (body.revision !== current.revision) {
      throw refuse(409, "eval_publication_policy_conflict", "eval publication policy revision no longer matches");
    }
    const checks = body.expected_checks === undefined ? current.expected_checks : checkPolicyInput(body.expected_checks);
    policies.set(repoId, { revision: current.revision + 1, draft_pr_enabled: body.draft_pr_enabled, expected_checks: checks });
    return delay(policyOf(repoId), 20);
  },

  adminListHoldoutImages: async (): Promise<HoldoutImageList> => {
    requireAdmin();
    return delay({ digests: [...images].sort() }, 20);
  },

  adminPutHoldoutImage: async (digest: string): Promise<void> => {
    requireAdmin();
    if (!IMAGE_DIGEST.test(digest)) throw invalid();
    // Adding a digest that is already approved changes nothing; a re-add after a removal is a new image generation.
    if (!images.has(digest)) {
      images.add(digest);
      imageGen.set(digest, imageGenOf(digest) + 1);
    }
    return delay(undefined, 20);
  },

  adminDeleteHoldoutImage: async (digest: string): Promise<void> => {
    requireAdmin();
    if (!IMAGE_DIGEST.test(digest)) throw invalid();
    if (images.delete(digest)) {
      imageGen.set(digest, imageGenOf(digest) + 1);
      for (const e of evals) {
        const v = latestVersion(e);
        if (v?.imageDigest === digest) revokeOpenAttempts(e);
      }
    }
    return delay(undefined, 20);
  },
};

// ── Test controls ─────────────────────────────────────────────────────────────
// Not part of `evalsApi` (mockApi.parity.test.ts requires the mock and real method keys to match).
// They stand in for the controller, the workers and other clients, which the mock has no timers for.

function trialOf(e: MockEval, candidate: string, ordinal: number): MockTrial {
  const t = e.trials.find((x) => x.candidate === candidate && x.ordinal === ordinal);
  if (!t) throw new Error(`mock eval ${e.id} has no trial ${candidate}${ordinal}`);
  return t;
}

const ownedOrThrow = (id: string) => {
  const e = evals.find((x) => x.id === id);
  if (!e) throw new Error(`mock eval ${id} does not exist`);
  return e;
};

export const evalMockControls = {
  /** Restores the seeded fixtures ("empty" keeps only the foreign eval) and the default instance policy. */
  reset: (seed: "fixtures" | "empty" = "fixtures") => loadFixtures(seed),

  setHoldoutsEnabled: (enabled: boolean) => {
    if (enabled === holdoutsEnabled) return;
    holdoutsEnabled = enabled;
    instanceGen += 1;
    if (!enabled) for (const e of evals) revokeOpenAttempts(e);
  },

  /** The instance's paired-admission rollout flag (on by default in the mock so the demo can drive it). */
  setPairedAdmissionEnabled: (enabled: boolean) => {
    pairedAdmissionEnabled = enabled;
  },

  setHostingEnabled: (enabled: boolean) => {
    hostingEnabled = enabled;
  },

  /** The owner's extend rollout flag (UZI_EVAL_WALL_EXTEND_ENABLED); on by default so the demo can drive it. */
  setWallExtendEnabled: (enabled: boolean) => {
    wallExtendEnabled = enabled;
  },

  /** The per-request cap on one extension (run_extension_cap_seconds); 0 turns extending off. */
  setExtendCapSeconds: (seconds: number) => {
    extendCapSeconds = seconds;
  },

  /** The instance's wall ceiling (RUN_WALL_CEILING), in seconds: no trial limit may be extended past it. */
  setWallCeilingSeconds: (seconds: number) => {
    wallCeilingSeconds = seconds;
  },

  /** false: a worker holding a trial lacks the eval_wall_extend_v1 capability. */
  setExtendWorkersSupported: (supported: boolean) => {
    extendWorkersSupported = supported;
  },

  /** The near-limit warning threshold in percent; 0 turns the warning off (health_near_timeout_pct). */
  setNearLimitPercent: (percent: number) => {
    nearLimitPercent = percent;
  },

  /** Faults for the next extend calls, one per call in order; see evalsApi.extendEval. */
  queueExtendFaults: (...faults: ExtendFault[]) => {
    extendFaults.push(...faults);
  },

  /** Seconds of its wall a running trial has used. Mock time never advances on its own. */
  setTrialWallElapsed: (evalId: string, candidate: string, ordinal: number, seconds: number) => {
    trialOf(ownedOrThrow(evalId), candidate, ordinal).wallElapsedSeconds = seconds;
  },

  /** The workers answer every pending delivery of the eval's extensions: acknowledged, or refused. */
  settleExtensionDeliveries: (evalId: string, state: "applied" | "failed") => {
    for (const x of ownedOrThrow(evalId).extensions) {
      for (const d of x.deliveries) if (d.state === "pending") d.state = state;
    }
  },

  /** A running trial fails at its wall, as the worker settles one that reached its deadline. */
  failTrialAtWall: (evalId: string, candidate: string, ordinal: number) => {
    const e = ownedOrThrow(evalId);
    const t = trialOf(e, candidate, ordinal);
    t.runTerminal = true;
    t.status = "failed";
    t.failure_reason = "wall_exceeded";
    syncTrialRun(e, t);
  },

  setIssueClosed: (repoId: string, issueIid: number, closed = true) => {
    const key = `${repoId}#${issueIid}`;
    if (closed) closedIssues.add(key);
    else closedIssues.delete(key);
  },

  /** The next cancel of an owned eval answers 409 eval_state_conflict (the server's exhausted-retry case). */
  failNextCancelWithConflict: () => {
    cancelConflictNext = true;
  },

  setTeardownPending: (evalId: string, pending = true) => {
    ownedOrThrow(evalId).teardownPending = pending;
  },

  /**
   * Moves what the forge reports for a draft-PR eval. A new target ref or repository path makes the
   * next confirm refresh the draft (409 + new revision); for an implicit-base draft that refresh also
   * moves the base to `headSha`. A `headSha` alone is the target branch advancing in place, which
   * the server does not read: the confirm proceeds on the frozen base.
   */
  changeDraftPrTarget: (evalId: string, change: { targetRef?: string; repository?: string; headSha?: string }) => {
    const e = ownedOrThrow(evalId);
    if (change.targetRef !== undefined) e.liveTargetRef = change.targetRef;
    if (change.repository !== undefined) e.liveRepository = change.repository;
    if (change.headSha !== undefined) e.liveTargetHead = change.headSha;
  },

  /** A run reached a terminal state (the trial is done; its usage may still be unsettled). */
  finishTrialRun: (evalId: string, candidate: string, ordinal: number, outcome: "completed" | "failed" = "completed") => {
    const e = ownedOrThrow(evalId);
    const t = trialOf(e, candidate, ordinal);
    t.runTerminal = true;
    t.status = outcome;
    t.elapsed_ms = 262_000;
    t.active_ms = 240_000;
    if (outcome === "completed") t.patch_size = MOCK_EVAL_PATCH.length;
    else t.failure_reason = "eval_trial_failed";
    syncTrialRun(e, t);
  },

  /** The trial's usage settled, which is what lets the next trial be admitted. */
  finalizeUsage: (evalId: string, candidate: string, ordinal: number, usage: { costUsd?: number } = {}) => {
    const t = trialOf(ownedOrThrow(evalId), candidate, ordinal);
    t.usageFinalized = true;
    t.cost_status = "metered";
    t.cost_usd = usage.costUsd ?? 1.5;
  },

  /** The controller's pass: admit the next trial (or paired round) when the gate is clear, else complete a finished eval. */
  tick: (evalId: string) => {
    const e = ownedOrThrow(evalId);
    if (e.status !== "running") return;
    if (spendThresholdReached(e)) {
      stopTrialAdmission(e);
      return;
    }
    const next = nextPendingTrials(e);
    if (next.length > 0) {
      for (const trial of next) admitTrial(e, trial);
      return;
    }
    const pending = e.trials.some((t) => t.status === "not_started" && !t.failure_reason);
    const unsettled = e.trials.some((t) => t.run_id !== undefined && (!t.runTerminal || !t.usageFinalized));
    if (!pending && !unsettled) {
      e.status = "completed";
      e.finishedAt = nowIso();
    }
  },

  /** Finishes the open verification attempt of the latest bundle with a verdict. */
  completeVerification: (evalId: string, verdict: "red" | "green" | "ungradable", reason?: string) => {
    const e = ownedOrThrow(evalId);
    const v = latestVersion(e);
    const open = v && attemptsOf(e, v.version).find((a) => a.state === "pending" || a.state === "active");
    if (!open) throw new Error(`mock eval ${evalId} has no open verification attempt`);
    open.state = "finished";
    open.verdict = verdict;
    open.elapsedMs = 12_000;
    if (reason) open.reason = reason;
  },

  /** Another client uploads a holdout bundle: the draft moves to a new revision under the owner's feet. */
  putHoldoutFromAnotherClient: (evalId: string, imageDigest?: string) => {
    const e = ownedOrThrow(evalId);
    const digest = imageDigest ?? mockHoldoutImageSeeds[0];
    attachBundle(
      e,
      JSON.stringify({
        version: 1,
        image_digest: digest,
        assertion: `pkg.Other_${counter}`,
        build_argv: ["make"],
        test_argv: ["pytest", "--junitxml={UZI_JUNIT_PATH}"],
        files: [],
      }),
      digest,
    );
  },

  /**
   * SYNTHETIC. Deletes a verification attempt row without touching the eval revision, so a read of
   * `?attempt=` answers 404. The real server has no such path (a retired attempt stays readable until
   * a new bundle version supersedes it); this exists only to test the client's defensive handling.
   */
  pruneAttemptSynthetic: (evalId: string, attemptId: string) => {
    const e = ownedOrThrow(evalId);
    e.attempts = e.attempts.filter((a) => a.id !== attemptId);
  },

  /** Adds `count` older completed evals so a test can walk several list pages. */
  seedCompleted: (count: number) => {
    for (let i = 0; i < count; i++) {
      const record = toRecord(mockEvalSeeds.find((s) => s.id === "eval-completed") as MockEvalSeed);
      record.id = mockUuid(0xc);
      record.evidence = undefined;
      record.issueIid += i % 3;
      record.createdAt = new Date(Date.UTC(2020, 0, 1) + i * 60_000).toISOString();
      record.finishedAt = new Date(Date.parse(record.createdAt) + 60_000).toISOString();
      for (const t of record.trials) {
        if (!t.run_id) continue;
        t.run_id = nextTrialRunId();
        syncTrialRun(record, t);
      }
      evals.push(record);
    }
  },
};
