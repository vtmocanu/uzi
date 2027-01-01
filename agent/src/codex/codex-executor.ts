import { acquireCodexOperationScope, codexOperationAuthorityIdentity } from "../codex-operation-scope.js";
import type { CodexAdmissionReporter } from "./admission-signal.js";
import { checkCheckpointStop, cleanCheckpointAdmission, CheckpointSoftDeadlineError } from "../checkpoint-stop.js";
import { ExecutorLifetime, type ExecutorSealResult, type ExecutorTerminalSeal } from "./executor-lifetime.js";
// PRD #1171 (M3, milestone 3, Phase 2A) — the production `CodexExecutor` and the
// claim-aware DARK selection seam's Codex branch.
//
// This is the INTEGRATION KEYSTONE: it composes the merged #1188 dark core
// (transport, immutable {@link ExecutionRegistry}/{@link createCodexExecutionSafety}
// owner, {@link CodexCallbackBroker}, {@link CodexDelegationRunner}, the
// {@link CodexHarness} run loop, the credential-free {@link CodexSessionStore}, the
// openat2 fileop client and the M3a {@link launchCodexRoot} launcher) with the M1
// credential bridge ({@link WorkerClient.releaseCodex}/{@link WorkerClient.refreshCodex})
// into ONE `Executor`.
//
// It is a LIVE production executor (PRD #1429 routes ordinary run origins through Codex). It is
// selected ONLY by `main.ts`'s `makeExecutor` when a claim carries a COMPLETE, validated
// `secrets.codex` binding, and it NEVER changes Claude/stub behavior (a claim without the
// block takes the exact legacy path).
//
// SECURITY: the provider credential is a PRIVATE construction input released FRESH per
// provider root (part D). It rides only through the app-server authentication RPC, never a
// launcher environment, frame, log, or tool result. The command + fileop effect surfaces run as the credential-free command identity
// (`commandRootCommand`, uid 10003) with a SCRUBBED env — nothing inherited from
// `process.env`.
//
// SCOPE (R4): this does NOT clone SdkExecutor's Claude-lane extras (empty-turn retry,
// health/interleave sentinels, interactive OWNER park).
// Issue #2099 is the one retry that IS in scope: a turn that fails with a transient PROVIDER
// classification (CodexTurnFailedError: transport or exact rateLimitExceeded token;
// see isCodexTransientClassification)
// is retried a bounded number of times in the same thread, then escalates as
// TransientRecoveryError so the runner parks the run in recovery_wait instead of failing it.
// It sits on top of Codex's own request/stream retries (config.ts keeps the production retry
// defaults); its main effect is the park rather than a failed run.
// Issue #1764: the owner pause of PRD #1190 is honoured at the implement loop's TOP (the
// server-decided boundary: `served.pauseRequested`, or a seeded pause mode at the first
// boundary) through ctx.parkForPause, as SdkExecutor does. An owner `now` pause that drops a
// live turn (a PauseNowSignal abort, or the re-armable ctx.onPauseNow interrupt) is honoured
// too: in the implement phase through ctx.parkForPause (a declined park re-drives the turn), in
// the plan phase by throwing a PauseNowSignal the runner parks.
// Issue #1800: the pending owner follow-ups (ctx.pullFollowUps, one batch up to the rune cap) ride the
// base implement prompt of the next ordinary turn (or the first policy-continuation plan request),
// each in its own <follow_up> fence, and every one is
// reported included (ctx.followUpIncluded) when that turn first yields an event evidencing the model processed them (evidencesModelProcessing; not
// thread/turn lifecycle notifications); a completion-rework or secret-remediation turn leaves it waiting.
// It reuses `ctx.gatePlan` for the plan→approval gate exactly like SdkExecutor, but drives
// turns Codex-specific.
//
// PRD #1497 M2 EXCEPTION: the WALL-CLOCK park IS in scope for Codex (D2 — no live run is failed by
// the wall, on either harness). A `wall` PauseNowSignal (REASON_PAUSE with getPauseMode()==='wall')
// and the own wall timer's REASON_WALL route through driveTurnWithWallPark. After a recorded
// completion attempt, a hold is tried first; otherwise the capture-first wall park runs through
// the runner, reusing captureHoldContext's harness-aware path.
// The runner's durability SINKS run through `this.safety.withBoundary`
// (m4), each preceded by an executor-owned per-sink auth-mode reconcile (part 4). Under a
// runner (deferRegistryTeardown), run()'s finally leaves the registry ALIVE for those
// post-run sinks and the runner disposes it via `safety.dispose` after the last sink (F1);
// STANDALONE, run()'s finally backstops the registry teardown itself.

import { isParkAnswer, parkRunEnabled, parkRunEligible, PARK_RUN_CONTINUATION } from "../park-run.js";
import { ownedSummaryFactories, ownedSummaryHarnesses, summaryCallDeadlines, summaryOwnership, type SummaryOwnership } from "./summary-ownership.js";
import { MaintenanceBudget } from "../maintenance-budget.js";
import { chunkedTimeout } from "../chunked-timeout.js";
import { OwnerRevisionAdmissionTimeout, PlanRevisionRecoveryStoppedError } from "../plan-revision-retry.js";
import { CI_EVIDENCE_READ, readCIEvidence, ciEvidencePrompt } from "../ci-evidence-tools.js";
import { PolicyContextRefusal, TrustedExecutionRefusal } from "../trusted-execution-refusal.js";
import { checkedImplementationContext, nextAutomaticRound, PLAN_CHECK_UNMENTIONED_NOTE, validateCheckedPlanBundle } from "../checked-plan.js";
import { recordRoot, type RecordedRoot, type StartTimeReader } from "../worker-spawn-mark.js";
import path from "node:path";
import { ATTEMPT_ID_RE, cloneKeyOf } from "../attempt-path.js";
import { BROWSER_DISCOVERY_ENV } from "../browser-env.js";
import type { SdkAttemptEnv } from "../sdk-env.js";
import { applyGoMemLimitDefault, goConcurrencyEnv } from "../go-concurrency.js";
import { foldRunEnv, runEnvDropText, runEnvInjectedSet, type RunEnvInjectedSet, type RunEnvInjection } from "../run-env-inject.js";
import { buildRunEnvBlock } from "../run-env-prompt.js";
import { createHash, randomUUID } from "node:crypto";
import { boundedCommandWait, enrollMemoryCommand } from "./memory-command.js";
import { scopeCapAtBoundary, scopeCapAtDone, scopeSteerAckPayload } from "../scope-cap.js";
import fs from "node:fs/promises";
import { constants as FS } from "node:fs";
import type { Readable, Writable } from "node:stream";

import type { Logger } from "../log.js";
import { leadEffortIsBuiltin, resolveLeadRequest, type LeadRequest } from "../lead-config-report.js";
import { toLeadObservation } from "../runtime-observation.js";
import { CodexRequestFailure, RequestError, codexDeferralReason, codexRefreshFailure, isTransientStatus, type PlanCrossCheckFindings, type WorkerClient } from "../client.js";
import { TransientRecoveryError } from "../sdk-executor.js";
import { classifyLimitEvidence, LimitReachedError } from "../limit.js";
import { type CodexErrorClassification, CodexTurnFailedError, formatCodexClassification, isCodexTransientClassification } from "./terminal-normalize.js";
import type { DockerWiring } from "../docker-wiring.js";
import { PlanRejectedError, PlanRevisionReplacedError, SecretRemediationStoppedError, stampPrSummaryHead, type EmittedMessage, type Executor, type ExecutorResult, type UsableSavedRollout, type CodexSuspendedEpoch, type RunContext, type PlanRevisionOwnerWaitObserver, type WallParkOutcome, type WallParkRefresh } from "../executor.js";
import type { PrSummaryClaim } from "../signals.js";
import { CredentialSwitchSignal, PauseNowSignal, MAX_FOLLOW_UP_BATCH_RUNES, followUpRunes, type PauseMode } from "../steering.js";
import { isRunSummaryKind, resolveRunKind } from "../run-kind.js";
import {
  STALL_LIMIT,
  CompletionHistory,
  REASON_COMPLETION_NO_PROGRESS,
  REASON_COMPLETION_LEAD_REQUESTED,
  REASON_COMPLETION_BUDGET_EXHAUSTED,
  REASON_COMPLETION_STALL,
  NoProgressStallTracker,
  stallEligible,
  progressSetsEqual,
  completionAttemptFingerprint,
  updateCompletionStreak,
  routeCompletionHold,
  buildCompletionReworkFollowUp,
  hasClaimedOwnerCompletionScope,
} from "../completion-attempt.js";
import { makeMemoryToolHandlers, memoryToolNames, type MemoryToolHandlers } from "../memory-tools.js";
import { makeFindingsToolHandlers, reportIncidentalIssueToolName, type FindingsToolHandlers } from "../findings-tools.js";
import { FORGE_SERVER_NAME, makeForgeToolHandlers, type ForgeToolHandlers } from "../forge-tools.js";
import { isClosedReaperRequest } from "../closed-reaper.js";
import { launchCodexReaperRoot } from "./launcher.js";
import { provisionTools, prepareSupervisedProvision } from "../provision.js";
import { provisionRunTools, removeProvisionDir } from "../provision-run.js";
import { rmTeardownTree, rmRunnerTeardownTree } from "../rmtree.js";
import { asText } from "../tool-evidence.js";
import { installJsDeps, prepareSupervisedInstall, DEFAULT_INSTALL_TIMEOUT_MS, MAX_PROJECT_DIRS, type InstallExec, type JsDepsInstall } from "../js-deps.js";
import { startDepsInstall, reportDepsInstall } from "../js-deps-provision.js";
import { readRepoInstructions } from "../repo-instructions.js";
import {
  evidencesModelProcessing,
  EpochCleanupUnprovenError,
  type BoundaryRequest,
  type ToolDisposal,
  type BoundaryProcessRequest,
  type CodexExecutionSafety,
  type HarnessAgent,
  type HarnessEffort,
  type HarnessContextHook,
  type HarnessError,
  type CredentialFreeCaptureContext,
  type CompletedCredentialFreeCapture,
  type ReducedTurnResult,
  type RunTurnRequest,
  type TurnStreamEnd,
} from "../harness.js";
import { RunTurnReducerImpl } from "../harness-reducer.js";
import { buildCodexSelfImprovePlanPrompt, buildCodexCIFixPlanPrompt, isNotCodePlan, buildRepoInstructionsContext, interruptedSnapshotNote, interruptedCallsNote, NON_CLOSING_REMINDER, COMPLETION_CONTRACT_GUIDANCE, CURRENT_EXECUTION_STATE_GUIDANCE, depsProvisionPlanNote, depsProvisionImplementNote, buildIssueContext, buildIssueCommentsContext, buildReviewCommentsContext, buildEnvironmentFactsBlock, buildLeadSystemPrompt, delegatesLine, REPO_SUBAGENT_UNTRUSTED_APPEND, REPO_SUBAGENT_PLANNING_APPEND, buildRevisePlanPrompt, buildAutomaticRevisionPrompt, renderPlanApprovalAdvice, milestoneStatusNote, PR_SUMMARY_GUIDANCE, publishedTipNote, dockerScratchResumeNote, renderFollowUpBatch, reviewedResumeGuidance, selectPriorOwnerHistory, renderPriorOwnerHistory } from "../prompt.js";
import { environmentFactsSummary, ProbeCleanupError, runEnvProbe, type EnvFacts, type EnvProbeSpawner } from "../env-probe.js";
import { makeProgressObserver } from "../milestone-progress-observer.js";
import { RUNNER_UID, WORKER_UID, uidSplitActive } from "../runner-uid.js";
import { errMessage } from "../util.js";
import { redactPlanSummary, SummaryRunner, type PlanSummaryResult, type SummarySkipReason } from "../summary-runner.js";
import { summarySkipPayload } from "./summary-skip.js";
import { resolvePrdInput } from "../prd-link.js";
import { appendLeadTextTail, emitPlanMissingNotice, isProseOnlyPlanTurn, PLAN_MISSING_NUDGE, REASON_PLAN_MISSING, resolvePlanMissing } from "../plan-missing.js";
import { makeTextRedactor, redactStrings } from "../redact.js";
import { gateVerdictSelection, planAgentSource, resolveAgentSelection, seedAgentSelection, type AgentSelection, type AgentTemplate, type AskUserQuestion, type ClaimCodexProviderBinding, type ClaimCodexSecrets, type ClaimRunEnvVar, type ClaimSkill, type IterationBudget, type Milestone, type MilestoneProgress } from "../protocol.js";
import { ownSubagentTemplates, selectLeadTemplate, selectSubagentTemplates } from "../agents.js";
import { REPO_AGENT_DENIED_TOOLS } from "../repoagents.js";
import type { CommandSandboxMode } from "../config.js";

import { ExecutionRegistry, newLocalExecutionEpoch, type RegisteredRoot } from "./registry.js";
import {
  CodexExecutionSafetyImpl,
  createCodexExecutionSafety,
  type CredentialFreeCaptureSettlement,
  type ReconcileBeforeBoundary,
  type ReconcileOutcome,
  type SpawnRootSeam,
  type SpawnBoundaryProcessSeam,
  type SpawnedBoundaryProcess,
} from "./safety.js";
import { bindCaptureLaunch, isCaptureRequest } from "../git.js";
import { PolicyContinuationRejected } from "../provider-policy-refusal.js";
import { PhaseSwitchUnverifiedError } from "../phase-switch-unverified.js";
import {
  CodexHarness,
  CodexResumeError,
  ProviderLaunchPrevented,
  type CodexPhaseTransitionCell,
  type CodexCatalogEntry,
  type CodexChildSink,
  type CodexLaunchRootResult,
  type CodexLaunchRootSpec,
  type CodexProviderConfig,
  type LaunchRootSeam,
} from "./codex-harness.js";
import {
  CodexCallbackBroker,
  CommandDeadlineError,
  DEFAULT_COMMAND_WALL_MS,
  LONG_COMMAND_WALL_MS,
  type FileopClient,
  type ScreenPolicy,
  type CapturedMemoryContext,
  isBrokerModelCommand,
  type SpawnCommandResult,
  type SpawnCommandSeam,
  type ToolHandler,
} from "./broker.js";
import {
  CodexDelegationRunner,
  type ChildThreadController,
  type StartChildTurnSpec,
} from "./delegation.js";
import { CODE_DISPOSITIONS_TOOL, reportCodeDispositions, type CodeCrossCheckToolAccess } from "../code-cross-check-tools.js";
import { buildCodexRunPlan } from "./run-builder.js";
import { resolveChildTurnDeadlineMs } from "./child-budget.js";
import { codexSubagentWriteCapabilities, renderCodexRun, sanitizeName, type CodexRenderDiagnostic } from "./render.js";
import { CodexUsageAccountant } from "./token-accounting.js";
import { CodexSessionStore } from "./session-state.js";
import { wireFileopHelper, type FileopHelperHandle } from "./fileop-client.js";
import {
  CODEX_BIN,
  CODEX_COMMAND_CACHE_ROOT,
  PROVIDER_CHILD_ARGV,
  SUPERVISOR_BIN,
  launchCodexEffectRoot,
  launchCodexInstallerRoot,
  launchCodexProvisionRoot,
  type CodexProvisionRootHandle,
  classifyCodexLaunchFailure,
  launchCodexRoot,
  watchStartupCleanup,
  type StartupCleanupAuthorization,
  DEFAULT_REMOVE_CACHE_TIMEOUT_MS,
  CommandCacheStartError,
  measureCommandCache,
  removeCommandCache,
  startCommandCacheHolder,
  type CacheCleanupResult,
  type CacheMeasureResult,
  type CodexEffectLaunchSpec,
  type CodexRootHandle,
  type CommandCacheHolder,
  type DisposeOutcome,
  type LauncherDeps,
  SupervisedChildExitTimeoutError,
} from "./launcher.js";
import { createCodexTransport } from "./transport.js";
import type { CodexNotification } from "./transport.js";
import { createCodexProviderExecutionAuthority, type CodexBinding, type CodexExecutionAuthority } from "./select.js";
import { codexModelMapHasEffort, codexSlotEffortEntry, providerEffortNoticeOnce, providerEntryEffortDecision, resolveCodexProviderModelSlot, type ProviderEffortNotice } from "../provider-binding.js";
import { CODEX_M3B_LOOPBACK_PROVIDER_NAME } from "./config.js";
import { buildCodexDynamicTools } from "./dynamic-tools.js";
import { assertResidueQuarantineOpen } from "../residue-quarantine.js";
import { isSeededOwnerPlan, SEEDED_PLAN_RULES } from "../seeded-plan.js";
import { CodexAdviceHarness, type CodexAdviceHarnessOptions, type LaunchAdviceRootSeam } from "./codex-advice-harness.js";
import { makePrDescriptionEvalLaunch, type PrDescriptionEvalLaunchTestSeams } from "./pr-description-eval-launch.js";
import type { AdviceRequest, AdviceResultPolicy } from "../harness.js";
import {
  createCodexAppServerAuth,
  type CodexAppServerAuthConfig,
  type CodexAppServerAuthMode,
  type CodexSubscriptionRefreshBridge,
} from "./appserver-auth.js";

// ─── Part G: the FIXED production vendor targets ────────────────────────────────
/**
 * The FIXED production Codex vendor arm. A separate validated provider execution authority
 * carries its frozen destination, model map and key; it never overrides this vendor config. The name/baseUrl/envKey NEVER come from
 * a claim, model, repo, saved label or callback — they are immutable vendor endpoints wired only
 * here. The `wireApi` is pinned to `"responses"` downstream in `launcher.ts`
 * (buildCodexConfigToml), and the binary/supervisor/PATH are already fixed there too.
 *
 * `model:"gpt-6.2-sol"` is the FALLBACK DEFAULT model, used only when a claim carries no
 * server-resolved `default_model`. The effective per-run model is the api-resolved,
 * harness-validated `ctx.config.default_model` (owner default or PRD #300 schedule freeze) when
 * present — see `buildRunRequest`. The fake localhost provider stays ONLY in the non-exported
 * `launch-cli.ts` test composition — never reachable from `makeExecutor`.
 */
export const CODEX_PRODUCTION_PROVIDER: CodexProviderConfig = {
  name: "openai",
  baseUrl: "https://api.openai.com/v1",
  envKey: "OPENAI_API_KEY",
  model: "gpt-6.2-sol",
};

// PRD #1551 (M2, D5): the built-in Codex task-review model, re-exported here beside the
// production provider for locality. It lives in the leaf module `task-review-model.ts` so
// `review-runner.ts` reads it without a runtime import of this heavy module (it references
// this module type-only). The shared provider default above stays `gpt-6.2-sol`; only
// Codex task review uses `CODEX_TASK_REVIEW_MODEL`.
export { CODEX_TASK_REVIEW_MODEL } from "./task-review-model.js";

/** The pinned, image-baked openat2 fileop helper — built + installed 0555 in both worker
 *  images (base + jvm) alongside the supervisor (m5 packaging). Dark: only reached once a
 *  Codex-bound claim selects the CodexExecutor. */
const FILEOP_BIN = "/usr/local/bin/uzi-codex-fileop";

/** The fixed command-identity PATH puts the pinned worker toolchain before system dirs.
 *  These FIXED dirs are always present and come FIRST; a run's provisioned
 *  `toolEnv.PATH` is APPENDED after them (see {@link buildCommandEnv}), so provisioned
 *  tools resolve but can never displace or drop the boundary dirs. Every entry sits
 *  under a directory the command root's Landlock allows read+exec on (`/usr`,
 *  `/sbin`, `/bin`, `/opt/uzi-toolchain`, `/nix`), so a resolved binary is
 *  executable inside the sandbox. This env is never merged with
 *  `process.env`: NOTHING is inherited (no PAT/token/provider credential) — the
 *  credential-free command surface must not see the worker's environment. */
const COMMAND_ENV_PATH = "/opt/uzi-toolchain/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin";

/** Keys a provisioned `toolEnv` entry may NEVER set in the credential-free command env.
 *  UNIONS the command boundary literals (PATH/TMPDIR/LANG/HOME — the scrubbed command
 *  identity pins these, and sdk-env.ts's PROTECTED_ENV_KEYS deliberately OMITS
 *  PATH/TMPDIR/LANG, so relying on it alone would leave those open) with a MIRROR (a copy,
 *  not an import) of that exported PROTECTED_ENV_KEYS set (the OAuth credential + the two ANTHROPIC_* keys +
 *  the Node CA key NODE_EXTRA_CA_CERTS + the browser flag and the two browser discovery paths;
 *  the mirror is pinned by agent/test/run-env-names.test.ts), plus Docker endpoint/configuration keys owned by trusted startup wiring.
 *  So a hostile/malformed `toolEnv` can neither breach the command
 *  boundary NOR reintroduce a credential-adjacent key. PATH is additionally handled
 *  specially in {@link buildCommandEnv} (fixed prefix, provisioned value appended). */
export const COMMAND_ENV_PROTECTED_KEYS: ReadonlySet<string> = new Set([
  // Command boundary literals.
  "PATH",
  "TMPDIR",
  "LANG",
  "HOME",
  // Only startup-resolved DockerWiring may supply the daemon endpoint.
  "DOCKER_HOST",
  "DOCKER_CONTEXT",
  "DOCKER_CONFIG",
  // Issue #1598: the per-run command cache variables. Only commandEffectSpec sets them,
  // and only to the run's held cache; a provisioned toolEnv can never point a command's
  // module/build/npm cache anywhere else. NPM_CONFIG_CACHE is npm's upper-case spelling
  // of the same setting.
  "GOMODCACHE",
  "GOCACHE",
  "npm_config_cache",
  "NPM_CONFIG_CACHE",
  // Mirror of sdk-env.ts PROTECTED_ENV_KEYS (exported there; copied here, not imported).
  "CLAUDE_CODE_OAUTH_TOKEN",
  "CLAUDE_CONFIG_DIR",
  "ANTHROPIC_API_KEY",
  "ANTHROPIC_AUTH_TOKEN",
  // PRD #4320 module 6: the provider-mode routing, model and context-window keys.
  "ANTHROPIC_BASE_URL",
  "ANTHROPIC_DEFAULT_OPUS_MODEL",
  "ANTHROPIC_DEFAULT_SONNET_MODEL",
  "ANTHROPIC_DEFAULT_HAIKU_MODEL",
  "ANTHROPIC_DEFAULT_FABLE_MODEL",
  "ANTHROPIC_SMALL_FAST_MODEL",
  "CLAUDE_CODE_SUBAGENT_MODEL",
  "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
  "CLAUDE_CODE_MAX_CONTEXT_TOKENS",
  "CLAUDE_CODE_AUTO_COMPACT_WINDOW",
  "CLAUDE_CODE_MODEL_CAPABILITIES",
  "AGENT_BROWSER_ARGS",
  // Defence in depth: a provisioned toolEnv can never point a command's Node TLS trust at a
  // file of its choosing. Nothing on the Codex path sets it.
  "NODE_EXTRA_CA_CERTS",
  // Issue #3907: the browser discovery keys (sdk-env.ts protects them too; set only by
  // buildCommandEnv's browserDiscovery flag, never by a provisioned toolEnv).
  ...Object.keys(BROWSER_DISCOVERY_ENV),
  "UZI_SQLC_DIR",
  // issue #1783: the run-attempt marker and worker spawn mark sdk-env.ts protects too.
  "UZI_RUN_ATTEMPT",
  "UZI_RUN_CLONE",
  "UZI_RUN_CLONE_KEY",
  "UZI_WORKER_SPAWN",
]);

/** Issue #1598: whether `key` is a cache variable commandEffectSpec alone owns (set to the
 *  held cache or removed). npm reads any `npm_config_*` key case-insensitively, so every
 *  spelling of npm_config_cache matches; Go reads GOMODCACHE/GOCACHE exactly. */
function isCommandCacheEnvKey(key: string): boolean {
  return key === "GOMODCACHE" || key === "GOCACHE" || /^npm_config_cache$/i.test(key);
}

const DEFAULT_IDLE_MS = 5 * 60 * 1000;
const DEFAULT_WALL_MS = 60 * 60 * 1000;
const OWNER_REVISION_RECOVERY_MS = 60 * 60 * 1000;
const OWNER_REVISION_ADMISSION_MS = 60 * 60 * 1000;
// Issue #1600: the precision/race allowance a refused-park re-drive is armed with when the server's
// remaining budget has (nearly) run out. The budget fields are whole seconds and the refusal raced
// the deadline, so a zero-or-negative remainder would otherwise re-trip and re-capture at once. Kept
// small: the server sweep is periodic, so the local wall must stay a real watchdog.
const REDRIVE_RACE_ALLOWANCE_MS = 5 * 1000;
const DEFAULT_BOUNDARY_DEADLINE_MS = 30 * 1000;
/** Issue #1598: how long the terminal settle waits for the cache holder's cleanup line.
 *  A slower removal is not killed: the holder finishes on its own ("pending"). */
const DEFAULT_CACHE_RELEASE_TIMEOUT_MS = 30 * 1000;
/** Issue #1598: the least a terminal dispose's remaining budget caps a cache wait to. */
const MIN_CACHE_SETTLE_WAIT_MS = 1000;
// The implement/review iteration budget when the claim omits one, matching
// sdk-executor's DEFAULT_MAX_ITERATIONS (PRD: RUN_MAX_ITERATIONS default 5).
// A larger server-served milestone budget can raise this cap during execution.
const DEFAULT_MAX_ITERATIONS = 5;
const DEFAULT_MAX_REVISIONS = 3;

// Watchdog/cancel trip reasons (secret-free static strings). "run cancelled" matches the
// runner's terminal cancel wording so a Codex cancel routes identically.
const REASON_IDLE = "codex run idle timeout";
const REASON_WALL = "codex run wall-clock timeout";
const REASON_CANCEL = "run cancelled";
// PRD #1497 M2: a PauseNowSignal abort on ctx.signal trips THIS (not REASON_CANCEL), so the run-lane
// can tell a pause apart from a cancel. Routed by the wall-park handler: a `wall` pause (the sweep's
// system-authored wall-clock park, getPauseMode()==='wall') reaches the capture-first wall park. An
// owner now/milestone pause that dropped a live turn reaches ctx.parkForPause in the implement phase
// and a thrown PauseNowSignal in the plan phase (issue #1764); a pause whose mode was withdrawn
// re-drives the turn. A pause never cancels on its own: a pending/sticky cancel still wins over it,
// and a wall park answered `cancelled` ends the run as a cancel. Secret-free static string,
// DISTINCT from REASON_CANCEL/REASON_WALL.
const REASON_PAUSE = "codex run paused";

// Issue #1789: the trip reason a mid-turn vault-locked refresh deferral drops the live turn with.
// Routed by driveTurnWithWallPark to CodexCredentialDeferredError (the runner's vault_locked park),
// never failed. Secret-free static string, DISTINCT from REASON_CANCEL/REASON_PAUSE/REASON_WALL.
const REASON_VAULT_LOCKED = "codex run deferred: vault locked";

// Issue #2099: bounded same-thread retries of a transient provider failure, mirroring the Claude
// lane's EMPTY_TURN_* (sdk-executor.ts). The long wait is the server-owned recovery_wait park.
const TRANSIENT_RETRY_MAX = 2;
const TRANSIENT_BACKOFF_BASE_MS = 2_000;
const TRANSIENT_BACKOFF_SLICE_MS = 250;

const REASON_SWITCH = "codex credential switch";

/** Steering switches and pauses are distinct from terminal cancellation. */
function reasonForSignal(signal: AbortSignal | undefined): string {
  return signal?.reason instanceof CredentialSwitchSignal ? REASON_SWITCH : signal?.reason instanceof PauseNowSignal ? REASON_PAUSE : REASON_CANCEL;
}

/** Issue #1764: one handling path's snapshot of the pause-now state, taken before its first await. */
interface PauseNowToken {
  /** The interrupt generation the path handles; a newer one stays pending. */
  readonly seq: number;
  /** Whether the shared ctx.signal was already aborted with a PauseNowSignal at capture. */
  readonly sharedPauseAbort: boolean;
}

/**
 * Issue #1764: a turn's first-wins trip, thrown with the reason as its message (unchanged for every
 * caller that matches on it) plus the pause-now snapshot taken when the trip fired.
 */
class CodexTurnTripError extends Error {
  constructor(reason: string, readonly pauseToken: PauseNowToken, readonly processedEvents?: number, readonly retryClassification?: Readonly<CodexErrorClassification>) {
    super(reason);
  }
}

/**
 * Issue #1789: run-scoped latch for a vault-locked credential refresh DURING a turn. The app-server
 * refresh bridge ({@link buildAppServerRefreshBridge}) sets it when the api answers a refresh with
 * the typed 409 `vault_locked`; the live turn is then dropped (REASON_VAULT_LOCKED) and the run
 * defers through CodexCredentialDeferredError instead of failing. One instance per run() invocation,
 * shared across provider epochs. Carries no credential, body or error text: only a boolean.
 */
class CodexVaultLockState {
  /** True once a refresh was deferred by a locked vault; never cleared within one run() call. */
  latched = false;
  /** True from the first plan-gate submission until approval: the server row is awaiting_approval
   *  and can never park, so a lock seen in that window is not latched (see onVaultLocked). */
  gateOpen = false;
  /** The live turn's trip, set by driveCodexTurn for the turn's duration. */
  activeTurnTrip: ((reason: string) => void) | undefined;

  /**
   * The bridge callback: latch and drop the live turn, if any. While a plan gate is open it does
   * nothing: the bridge-local latch already refuses re-calls within that provider epoch, and the
   * post-approval epoch builds a fresh bridge, so a lock seen in the gate window must not poison
   * the implement turns after approval.
   */
  onVaultLocked(): void {
    if (this.gateOpen) return;
    this.latched = true;
    this.activeTurnTrip?.(REASON_VAULT_LOCKED);
  }
}

/**
 * Issue #1764: run-scoped state of the owner/wall pause-now interrupt (PRD #1190 rework N2 parity
 * with sdk-executor's re-armable trip). The shared ctx.signal aborts only once, so every `now`/`wall`
 * pause after the first reaches this executor only through ctx.onPauseNow, which bumps `seq` and
 * trips the live turn. A handling path that does not park consumes exactly the generation it
 * captured; one that arrived during its awaits stays pending and trips the next turn at its start.
 */
class CodexPauseNowState {
  /** Switch generations are consumed only after a confirmed coordinator continuation. */
  switchSeq = 0;
  handledSwitchSeq = 0;
  readonly handledSwitchSignals = new WeakSet<AbortSignal>();
  switchToken?: { seq: number; signal?: AbortSignal; error: CredentialSwitchSignal };
  continueSwitch?: (site: import("../executor.js").InPlaceSwitchSite) => Promise<ProviderEpoch>;
  interruptSwitch(): void {
    this.switchSeq++;
    this.activeTurnTrip?.(REASON_SWITCH);
  }
  /** Bumped by every ctx.onPauseNow interrupt. */
  private seq = 0;
  /** The newest generation a handling path consumed without parking. */
  private handledSeq = 0;
  /** True once a PauseNowSignal abort of the shared ctx.signal was handled without parking. */
  sharedAbortHandled = false;
  /** The live turn's trip, set by driveCodexTurn for the turn's duration. */
  activeTurnTrip: ((reason: string) => void) | undefined;
  /** Issue #1789: the run-scoped vault-lock latch, shared by every epoch's refresh bridge. */
  readonly vaultLock = new CodexVaultLockState();

  constructor(private readonly signal: AbortSignal | undefined) {}

  /** The ctx.onPauseNow callback: record a new generation and drop the live turn, if any. */
  interrupt(): void {
    this.seq++;
    this.activeTurnTrip?.(REASON_PAUSE);
  }

  /** True when an interrupt generation no handling path has consumed is outstanding. */
  get pending(): boolean {
    return this.seq > this.handledSeq;
  }

  capture(): PauseNowToken {
    return { seq: this.seq, sharedPauseAbort: this.signal?.reason instanceof PauseNowSignal };
  }

  /** Consume the captured generation (and latch the shared abort it saw) after a non-park outcome. */
  consume(token: PauseNowToken): void {
    this.handledSeq = Math.max(this.handledSeq, token.seq);
    if (token.sharedPauseAbort) this.sharedAbortHandled = true;
  }
}
// The bounded implement/review loop's fail-closed exhaustion reason (secret-free static string),
// mirroring sdk-executor's REASON_MAX_ITERATIONS: the loop reached its iteration budget without
// the lead signalling done.
const REASON_MAX_ITERATIONS = "codex run reached its implement/review iteration budget without completing";
const QUESTION_MAX_DEFAULT = 5;
const QUESTION_IGNORED_NOTICE = "The agent asked a clarifying question alongside a completed workflow action; the question was ignored.";
const QUESTION_UNWIRED_NOTICE = "The agent asked a clarifying question, but this run has no way to reach a human — it will proceed on its best judgment.";
const QUESTION_CAP_NOTICE = "The agent has already asked its maximum number of clarifying questions for this run — it will proceed on its best judgment.";

// Issue #1674: the consecutive-miss count at which the milestone tracker emits its feed-only
// status, mirroring sdk-executor's PROGRESS_MISS_LIMIT (PRD #390 M3). Feed-only; never fatal.
const PROGRESS_MISS_LIMIT = 2;

/** Issue #1674: the plan-phase progress forward (no transition frames before approval). A
 *  progress push is informational, so both a synchronous throw and an async rejection are
 *  swallowed, as the shared implement-phase observer does. */
function forwardProgress(ctx: RunContext): (progress: MilestoneProgress) => void {
  return (progress) => {
    try {
      void Promise.resolve(ctx.reportProgress?.(progress)).catch(() => undefined);
    } catch {
      /* reportProgress threw synchronously; swallowed, see above */
    }
  };
}

/** Issue #1674: the progress carried past a cooperative checkpoint. The checkpointed milestone
 *  ids (those in `completed`) leave `in_progress` and `milestones_agents`; a concurrent sibling
 *  still in progress keeps both, including when the snapshot has no completed ids at all (the
 *  SDK blanks that case; Codex keeps the sibling). A snapshot left with nothing real reported
 *  becomes undefined, so the next running report never persists an empty list (PRD #390 M1). */
function progressAfterCheckpoint(progress: MilestoneProgress | undefined): MilestoneProgress | undefined {
  if (!progress) return undefined;
  const done = new Set(progress.completed);
  const stillActive = progress.in_progress.filter((id) => !done.has(id));
  if (progress.completed.length === 0 && stillActive.length === 0) return undefined;
  return {
    completed: progress.completed,
    in_progress: stillActive,
    milestones_agents: (progress.milestones_agents ?? []).filter((a) => stillActive.includes(a.id)),
  };
}

/** Issue #1674: append the shared milestone tracker guidance to a Codex implement-phase prompt.
 *  An empty note (no approved breakdown) leaves the prompt byte-identical. */
/** Issue #1674: the Codex dispatch addendum to the shared tracker guidance. The shared note names
 *  the SDK's Agent/Task dispatch; a Codex lead has neither and delegates through `spawn_agent`, so
 *  this names the tool the model can actually call. Lane attribution depends on the model tagging
 *  that dispatch. Appended only when the shared note is non-empty (a milestone-bearing run). */
const CODEX_MILESTONE_DISPATCH_NOTE = [
  "On this run you delegate through the `spawn_agent` tool (there is no Agent or Task tool): read",
  "\"Agent/Task dispatch\" above as a `spawn_agent` call. Pass the role as its `subagent_type` and",
  "BEGIN its `description` with the milestone id in square brackets, e.g. `[<id>] Wire the limiter`.",
  "In `report_progress` `milestones_agents`, name that same role as the `agent` for the milestone.",
].join("\n");

/** Issue #1674: the shared milestone tracker guidance plus the Codex dispatch addendum; empty when
 *  the run has no approved breakdown, so a milestone-less prompt stays byte-identical. */
function codexMilestoneNote(
  milestones: readonly Milestone[] | undefined,
  progress: MilestoneProgress | undefined,
  progressMissedLastTurn: boolean,
  serverCompletedIds?: readonly string[],
  issuesMode?: boolean,
): string {
  const shared = milestoneStatusNote(milestones, progress, progressMissedLastTurn, serverCompletedIds, issuesMode);
  return shared ? `${shared}\n\n${CODEX_MILESTONE_DISPATCH_NOTE}` : "";
}

function withMilestoneNote(prompt: string, note: string): string {
  return note ? `${prompt}\n\n${note}` : prompt;
}

function questionMax(ctx: RunContext): number {
  const n = ctx.config?.question_max;
  return typeof n === "number" && Number.isFinite(n) && n > 0 ? Math.floor(n) : QUESTION_MAX_DEFAULT;
}

function unansweredPrompt(questions: AskUserQuestion[]): string {
  return `Your questions could not be put to a human on this run:\n\n${questions.map((q) => `- ${q.question}`).join("\n")}\n\nProceed on your best judgment. State the assumption you are making, and do not ask again.`;
}

function answeredPrompt(questions: AskUserQuestion[], answers: string[], continuation = "Continue the work with these answers."): string {
  return `The human answered your questions:\n\n${questions.map((q, i) => `Q: ${q.question}\nA: ${answers[i]?.trim() || "(no answer given)"}`).join("\n\n")}\n\n${continuation}`;
}


/** The reducer's lead-context hook is a NO-OP for Codex: `CodexHarness.readContext`
 *  returns `undefined` (no characterized context RPC yet), so the reducer never attaches a
 *  lead context reading. */
const NOOP_CONTEXT_HOOK: HarnessContextHook = {
  request(): void {},
  get: async (): Promise<undefined> => undefined,
};

// A restored gate can still owe a plan-to-implementation handoff even though this claim
// ran no planning turn and owns no prior claim's accounting cut. Its saved thread is mandatory.
function restoredPlanPhaseRequiresResume(ctx: RunContext): boolean {
  return ctx.planApproved !== true && ctx.resumePhase === "awaiting_approval" &&
    !!ctx.sessionId && !!ctx.approvedPlan?.trim() && ctx.config?.plan_phase !== undefined;
}

/** Derive a positive integer budget from a claim-config value, mirroring sdk-executor's
 *  `positive`: a finite value > 0 is floored, anything else (absent/zero/negative/garbage)
 *  falls back to the default. */
function positiveOr(value: number | undefined, fallback: number): number {
  return typeof value === "number" && value > 0 ? Math.floor(value) : fallback;
}

/** Mirror the shared plan-gate contract: zero explicitly disables revisions, while an
 * absent or invalid claim value falls back to the server default. */
function planMaxRevisionsOf(config: RunContext["config"]): number {
  const value = config?.plan_max_revisions;
  return typeof value === "number" && Number.isFinite(value) && value >= 0
    ? Math.floor(value)
    : DEFAULT_MAX_REVISIONS;
}

/** The implement-phase delegation targets for a RESOLVED selection (agents.ts
 *  selectSubagentTemplates, which owns the source/exclusion semantics). Used by both the request
 *  builder and run()'s status line / result so the names cannot diverge. */
function implementTemplates(ctx: RunContext, selection: AgentSelection): AgentTemplate[] {
  return selectSubagentTemplates(selection.source, ctx.agents ?? [], ctx.repoAgents ?? [], selection.exclusions);
}

function planTemplateSelection(ctx: RunContext): AgentSelection | undefined {
  const persisted = ctx.approvedSelection;
  if (planAgentSource(persisted?.source, ctx.requestedAgentSource, (ctx.repoAgents?.length ?? 0) > 0) !== "repo") return undefined;
  return { source: "repo", exclusions: persisted?.source === "repo" ? persisted.exclusions : [] };
}

/** Map one uzi {@link AgentTemplate} onto the neutral {@link HarnessAgent} the Codex
 *  renderer consumes. `null`/absent tools = inherit; a list = an explicit allowlist. */
function toHarnessAgent(t: AgentTemplate, repoSkills?: readonly string[]): HarnessAgent {
  // Repo-sourced agents (repoSkills given) are untrusted and have no template rows to allocate
  // skills against: every one gets the run's whole skill set (agents.ts subagentsFromTemplates
  // parity) and the repo denylist, which the renderer applies to an explicit allowlist too.
  return {
    description: t.description,
    prompt: t.prompt_body,
    model: t.model ?? undefined,
    // A string is passed through unvalidated on purpose: renderCodexRun's resolveEffort drops an
    // out-of-contract value with an `unknown_effort` diagnostic the executor reports. A non-string
    // (never sent by the api) is no pin, so it cannot reach the renderer's string sanitizer.
    ...(typeof t.effort === "string" ? { effort: t.effort as HarnessEffort } : {}),
    tools: t.tools == null ? { kind: "inherit" } : { kind: "allow", names: t.tools },
    deniedTools: repoSkills ? [...REPO_AGENT_DENIED_TOOLS] : [],
    toolServers: [],
    skills: repoSkills ? [...repoSkills] : (t.skills ?? []),
  };
}

/** Roles already told about an out-of-contract effort pin, per run. buildPhaseBroker runs per
 *  turn and is rebuilt per epoch, so the notice dedupes here, keyed by the run's context. */
const unknownEffortNoticed = new WeakMap<RunContext, Set<string>>();

/** Emit one `status` run message per subagent role whose template effort was dropped by the
 *  renderer (an `unknown_effort` diagnostic on a non-lead role). The text carries the sanitized
 *  role name only, never the raw effort value. Lead diagnostics are out of scope here: the lead's
 *  effort arrives already closed-set from the claim guard. */
function emitUnknownEffortNotices(ctx: RunContext, diagnostics: readonly CodexRenderDiagnostic[]): void {
  for (const d of diagnostics) {
    if (d.kind !== "unknown_effort" || d.role === "lead") continue;
    let seen = unknownEffortNoticed.get(ctx);
    if (!seen) {
      seen = new Set<string>();
      unknownEffortNoticed.set(ctx, seen);
    }
    if (seen.has(d.role)) continue;
    seen.add(d.role);
    ctx.emit({ kind: "status", agent: "worker", payload: {
      text: `Subagent ${sanitizeName(d.role)} declares a reasoning effort outside low, medium, high, xhigh and max. uzi ignores it and the subagent follows the run's effort.`,
    } });
  }
}

// ─── A single-consumer child-frame queue (part C consumer side) ─────────────────
/**
 * The demux sink a delegation's child controller drains. The {@link CodexHarness} root
 * loop calls {@link push} for every frame carrying the child thread id; the delegation
 * runner drains {@link iterator}. {@link end} closes the child stream on teardown.
 */
class ChildFrameQueue implements CodexChildSink {
  private readonly queue: CodexNotification[] = [];
  private ended = false;
  private waiter: ((r: IteratorResult<CodexNotification>) => void) | undefined;
  private consumed = false;

  push(note: CodexNotification): void {
    if (this.waiter) {
      const w = this.waiter;
      this.waiter = undefined;
      w({ value: note, done: false });
    } else {
      this.queue.push(note);
    }
  }

  end(): void {
    this.ended = true;
    if (this.waiter) {
      const w = this.waiter;
      this.waiter = undefined;
      w({ value: undefined, done: true });
    }
  }

  iterator(): AsyncIterableIterator<CodexNotification> {
    if (this.consumed) throw new Error("codex child sink notifications() is single-consumer");
    this.consumed = true;
    // Arrow methods capture the queue's `this` lexically (no `self` alias); the object
    // references itself via the named `iter` const for [Symbol.asyncIterator].
    const iter: AsyncIterableIterator<CodexNotification> = {
      next: (): Promise<IteratorResult<CodexNotification>> =>
        new Promise((resolve) => {
          const q = this.queue.shift();
          if (q !== undefined) {
            resolve({ value: q, done: false });
            return;
          }
          if (this.ended) {
            resolve({ value: undefined, done: true });
            return;
          }
          this.waiter = resolve;
        }),
      return: (): Promise<IteratorResult<CodexNotification>> => Promise.resolve({ value: undefined, done: true }),
      [Symbol.asyncIterator]: (): AsyncIterableIterator<CodexNotification> => iter,
    };
    return iter;
  }
}

// ─── Part F: the advice auth bridge + factory (wired into model-pass, PRD #1429 M3) ──
/**
 * A NARROW credential bridge scoped to ONE selected credential's capability, for the
 * isolated Codex advice lane. It wraps {@link WorkerClient.releaseCodex} (a fresh committed
 * token, both modes) and — SUBSCRIPTION ONLY — {@link WorkerClient.refreshCodex}, minting
 * ONE `operation_id` per logical refresh and RETAINING it across retries so a lost reply
 * replays rather than starting a second provider exchange. An api_key credential can never
 * refresh (fail-closed throw). If authority is unavailable, `release`/`refresh` throw and no
 * advice root is built. It carries NO workspace/registry/broker — the advice ceiling.
 */
export class CodexAdviceCredentialBridge {
  private readonly runId: string;
  private readonly client: Pick<WorkerClient, "releaseCodex" | "refreshCodex">;
  private readonly binding: CodexExecutionAuthority;
  // ONE operation id per logical refresh, retained across retries (part F). Reset via
  // {@link beginRefreshOperation} when a genuinely NEW logical refresh starts.
  private refreshOperationId: string | undefined;
  private observedGeneration: number | undefined;

  constructor(
    runId: string,
    client: Pick<WorkerClient, "releaseCodex" | "refreshCodex">,
    binding: CodexExecutionAuthority,
    private readonly releasedEvalGrade = false,
  ) {
    this.runId = runId;
    this.client = client;
    this.binding = binding;
    this.observedGeneration = binding.authMode === "subscription" ? binding.generation : undefined; // subscription initial; undefined for api_key
  }

  /** The immutable auth mode of the bound credential. Exposed so the advice composition can
   *  pick the app-server auth mode (subscription vs api_key) without reaching into the binding. */
  get authMode(): CodexExecutionAuthority["authMode"] {
    return this.binding.authMode;
  }

  /** The provider-verified subscription account id, or undefined for api_key. Server-owned
   *  and immutable; the app-server login uses it, never the callback's untrusted hint. */
  get chatgptAccountId(): string | undefined {
    return this.binding.authMode === "subscription" ? this.binding.chatgptAccountId : undefined;
  }

  /** Release the run's currently-committed access token (both auth modes). Fails CLOSED
   *  (throws) on any release error — capability/ownership loss must not fall back. */
  async release(signal?: AbortSignal): Promise<string> {
    if (this.binding.authMode === "provider") {
      signal?.throwIfAborted();
      return this.binding.providerBinding.credential;
    }
    if (this.releasedEvalGrade) {
      signal?.throwIfAborted();
      return this.binding.accessToken;
    }
    const expected = this.binding.authMode === "subscription"
      ? {
          authMode: "subscription" as const,
          chatgptAccountId: this.binding.chatgptAccountId,
          minimumGeneration: this.observedGeneration ?? this.binding.generation,
        }
      : { authMode: "api_key" as const };
    const res = await this.client.releaseCodex(
      this.runId,
      { capability: this.binding.capability },
      expected,
      signal,
    );
    if (res.auth_mode === "subscription") this.observedGeneration = res.generation;
    return res.access_token;
  }

  /** Begin a NEW logical refresh: mint a fresh operation id. Call before the FIRST attempt
   *  of a logical refresh; do NOT call between retries (retries reuse the retained id). */
  beginRefreshOperation(): void {
    this.refreshOperationId = randomUUID();
  }

  /** Run the coordinated subscription refresh and return the freshly-committed token.
   *  SUBSCRIPTION ONLY — an api_key credential fails CLOSED. The operation id is minted
   *  lazily on the first call and RETAINED across retries. */
  async refresh(signal?: AbortSignal): Promise<string> {
    if (this.releasedEvalGrade) throw new Error("eval grade Codex refresh disabled");
    if (this.binding.authMode !== "subscription") {
      throw new Error(`codex advice refresh is not permitted for an ${this.binding.authMode} credential`);
    }
    if (this.observedGeneration === undefined) {
      throw new Error("codex advice refresh has no observed generation");
    }
    if (this.refreshOperationId === undefined) this.refreshOperationId = randomUUID();
    const res = await this.client.refreshCodex(
      this.runId,
      {
        capability: this.binding.capability,
        operation_id: this.refreshOperationId,
        observed_generation: this.observedGeneration,
      },
      { authMode: "subscription", chatgptAccountId: this.binding.chatgptAccountId },
      signal,
    );
    this.observedGeneration = res.generation; // the worker's NEXT observed generation
    // TODO(PRD#1171 integration): replace this bridge with the app-server callback owner,
    // which clears the retained operation id after this authenticated committed success
    // and mints a new one only for the next logical callback. Until then callers must use
    // beginRefreshOperation at that boundary; ambiguous failures retain this id.
    return res.access_token;
  }

  /**
   * Build the advice lane's app-server subscription refresh bridge by REUSING the run-lane
   * {@link buildAppServerRefreshBridge}, so the advice lane's app-server refresh is byte-identical
   * to the run lane's — GENERATION-AFTER-DELIVERY. The pinned app-server auth owner retains the
   * SAME operation id across a delivery-failed retry (an HTTP refresh that succeeded but whose
   * token never reached Codex), so a bridge that advanced its observed generation IMMEDIATELY (as
   * {@link refresh} does) would re-send an ALREADY-ADVANCED observed_generation on that retry and
   * the real client's response validation would reject it (`generation <= observed`). Folding
   * pending→committed only on a NEW operation id avoids that. The committed cell is FRESH per
   * bridge, seeded from this binding's generation (the advice lane owns no shared run cell), and
   * `registerToken` redacts every refreshed token. Subscription only (throws for api_key, exactly
   * like the run lane).
   */
  buildSubscriptionRefreshBridge(registerToken: (token: string) => void): CodexSubscriptionRefreshBridge {
    if (this.binding.authMode === "provider") throw new Error("codex provider subscription refresh is not permitted");
    return buildAppServerRefreshBridge(
      this.runId,
      this.client,
      this.binding,
      { value: this.binding.authMode === "subscription" ? this.binding.generation : undefined },
      registerToken,
    );
  }
}

/**
 * The run's ONE shared committed observed-generation holder (PRD #1171 m1). BOTH the run-lane
 * boundary reconcile ({@link buildRunLaneReconcile}) AND the app-server refresh bridge
 * ({@link buildAppServerRefreshBridge}) read and write this SAME cell, so neither keeps a
 * private generation: a during-run app-server refresh advances it and a post-run boundary
 * reconcile picks it up. Because the app-server bridge folds pending→committed ONLY on a NEW
 * operation id (generation-after-delivery), at run-end the cell holds the last
 * CONFIRMED-DELIVERED generation — one behind an undelivered final refresh, not "exactly where
 * the run left it". That is the conservative/safe direction: the server replays or advances
 * from a generation the worker actually installed, never from one that never reached Codex.
 * `value` is the subscription observed generation; `undefined` for api_key (which never refreshes).
 */
export interface CodexCommittedGenerationCell {
  value: number | undefined;
}

/**
 * PRD #1171 m1 (integration): the production app-server subscription refresh bridge. The
 * pinned app-server auth owner ({@link createCodexAppServerAuth}) calls this when Codex asks to
 * re-login a subscription; it forwards the exchange to {@link WorkerClient.refreshCodex} with
 * the SERVER-owned account id, the immutable subscription mode, the SHARED observed generation,
 * the app-server-supplied operation id (RETAINED across ambiguous/lost-delivery retries by the
 * auth owner, which mints a NEW id only after a fully-delivered success), and the caller's
 * cancellation signal (combined with WorkerClient's fixed 8s cap).
 *
 * GENERATION-AFTER-DELIVERY: the freshly-committed generation is held as `pending` and folded
 * into the SHARED committed cell ONLY when a genuinely NEW operation id arrives — proving the
 * prior refresh fully delivered to Codex, since the auth owner reuses the SAME id on a delivery
 * failure. A same-id RETRY therefore replays the OLD committed generation as `observed_generation`,
 * never the not-yet-delivered pending one, so the server replays/advances from the last generation
 * the worker actually installed. The fold never regresses the shared cell (a concurrent boundary
 * reconcile may have advanced it further). Subscription only — an api_key credential builds no bridge.
 */
export function buildAppServerRefreshBridge(
  runId: string,
  client: Pick<WorkerClient, "refreshCodex">,
  binding: CodexBinding,
  committed: CodexCommittedGenerationCell,
  registerToken: (token: string) => void,
  onVaultLocked?: () => void,
): CodexSubscriptionRefreshBridge {
  if (binding.authMode !== "subscription") {
    // Fail-closed guard: an api_key credential can never refresh (mirrors the reconcile).
    throw new TrustedExecutionRefusal("codex app-server refresh bridge requires a subscription binding");
  }
  const { capability, chatgptAccountId } = binding;
  let lastSeenOperationId: string | undefined;
  let pendingGeneration: number | undefined;
  // Issue #1789: set once a refresh was deferred by a locked vault. Only ever set when the caller
  // supplied `onVaultLocked` (the run lane); the advice lane leaves it unset and keeps today's behaviour.
  let vaultLocked = false;
  return {
    refresh: async ({ operationId, signal }): Promise<{ accessToken: string; accountId: string }> => {
      // Issue #1789: a locked vault will not unlock inside this run. Refuse further refreshes with
      // the same typed error and NO api call, so Codex's retry cannot hammer the endpoint.
      if (vaultLocked) throw new CodexCredentialDeferredError();
      // A genuinely NEW operation id is the auth owner's DELIVERY signal for the prior refresh:
      // fold pending → committed (never regressing the shared cell). A same-id retry keeps the
      // OLD committed generation as the observed value it sends.
      if (operationId !== lastSeenOperationId) {
        if (pendingGeneration !== undefined && (committed.value === undefined || pendingGeneration > committed.value)) {
          committed.value = pendingGeneration;
        }
        lastSeenOperationId = operationId;
      }
      const observedGeneration = committed.value;
      if (observedGeneration === undefined) {
        // A subscription binding always carries a generation; its absence is a protocol fault.
        throw new TrustedExecutionRefusal("codex app-server refresh has no observed generation");
      }
      let res: Awaited<ReturnType<typeof client.refreshCodex>>;
      try {
        res = await client.refreshCodex(
          runId,
          { capability, operation_id: operationId, observed_generation: observedGeneration },
          { authMode: "subscription", chatgptAccountId },
          signal,
        );
      } catch (err) {
        // Issue #1789: only the parsed reason crosses (never the RequestError or its body). Every
        // other failure (contended/quarantined 409, 5xx, transport) is rethrown unchanged.
        if (onVaultLocked !== undefined && codexDeferralReason(err) === "vault_locked") {
          vaultLocked = true;
          onVaultLocked();
          throw new CodexCredentialDeferredError();
        }
        throw err;
      }
      registerToken(res.access_token);
      // Held, NOT committed: the shared cell only advances once a NEW operation id proves this
      // token reached Codex (see fold above).
      pendingGeneration = res.generation;
      return { accessToken: res.access_token, accountId: res.chatgpt_account_id };
    },
  };
}

/**
 * Issue #1766: thrown when releasing a provider epoch's initial credential was deferred because
 * the owner vault is locked (the api's typed 409 `vault_locked`). It is thrown from
 * `startProviderEpoch` (which tears the half-built epoch down and rethrows it unwrapped) and
 * propagates out of `run()`, so the runner can park the run for recovery rather than fail it.
 * Issue #1789: it is also what `run()` rejects with when an app-server credential refresh DURING a
 * turn was deferred by a locked vault (the run-lane refresh bridge latches, the turn is dropped).
 * The message is fixed and secret-free: it never carries the request path, body or a token.
 */
export class CodexCredentialDeferredError extends Error {
  readonly deferral = "vault_locked" as const;
  constructor() {
    super("codex credential release deferred: vault locked");
    this.name = "CodexCredentialDeferredError";
  }
}

/** A typed vault refusal returned by the epoch's initial credential release. */
class CodexInitialVaultLockedError extends CodexCredentialDeferredError {}

/** Epoch-start release retries exhausted; the runner retains custody and parks credential-free. */
class CodexInitialCredentialUnavailableError extends Error {
  readonly deferral = "credential_release_unavailable" as const;
  constructor() {
    super("Codex initial credential release is temporarily unavailable");
    this.name = "CodexInitialCredentialUnavailableError";
  }
}

/**
 * Per-run installer ownership and the installer-before-credential boundary reconcile.
 * Terminal joins have no deadline; bounded joins retain the handle on expiry/cancellation.
 * The mutable promise/result cells are populated by startDepsInstall in CodexExecutor.run.
 */
export function createRunLaneInstallerReconcile(
  lifecycleSignal: AbortSignal,
  credentials: {
    runId: string;
    client: Pick<WorkerClient, "releaseCodex" | "refreshCodex">;
    binding: CodexExecutionAuthority;
    registerToken: (token: string) => void;
    committed?: CodexCommittedGenerationCell;
    isVaultLocked?: () => boolean;
    assertCurrent?: () => void;
  },
  timeoutNow?: () => number,
  abort = new AbortController(),
  verifyOwnedInstallerProof: () => boolean = () => true,
) {
  const state: {
    abort: AbortController;
    cancellation: AbortSignal;
    promise?: Promise<JsDepsInstall>;
    result?: JsDepsInstall;
    reported: boolean;
    noted: boolean;
  } = { abort, cancellation: lifecycleSignal, reported: false, noted: false };
  // How a bounded join ended (issue #5142): `aborted` is its abort listener or its entry `signal?.aborted` check, `deadline`
  // is its own timer, its entry `left() <= 0` check or the install finishing after its time was spent, and `failed` is
  // every other refusal (the install rejected, or its ownership proof did not verify). A caller that must know why a
  // join refused reads this, and does not re-read the wall clock or the signal to decide how the join ended. `reconcile`
  // below only narrows what it reports: it withholds the `deadline` name when the wait's own signal has aborted by the time
  // the refusal is built or the maintenance budget is spent (it does not claim the deadline for a wait something else may
  // also have ended), and it names an abort only when the wait signal's reason is the handed signal's (the boundary counts
  // that abort as the wall's only when its reason is the boundary timer's own cut).
  type SettleEnd = "settled" | "aborted" | "deadline" | "failed";
  const settleEnd = async (deadlineAt?: number, signal?: AbortSignal, remaining?: () => number): Promise<SettleEnd> => {
    state.abort.abort();
    if (!state.promise) return verifyOwnedInstallerProof() ? "settled" : "failed";
    if (deadlineAt === undefined) {
      await state.promise;
      return verifyOwnedInstallerProof() ? "settled" : "failed";
    }
    const left = remaining ?? (() => Math.max(0, deadlineAt - Date.now()));
    if (signal?.aborted) return "aborted";
    if (left() <= 0) return "deadline";
    let timer: ReturnType<typeof chunkedTimeout> | undefined;
    let onAbort: (() => void) | undefined;
    try {
      return await new Promise<SettleEnd>((resolve) => {
        onAbort = () => resolve("aborted");
        signal?.addEventListener("abort", onAbort, { once: true });
        timer = chunkedTimeout(() => resolve("deadline"), left(), { now: timeoutNow });
        state.promise!.then(
          () => resolve(signal?.aborted ? "aborted" : left() <= 0 ? "deadline" : verifyOwnedInstallerProof() ? "settled" : "failed"),
          () => resolve("failed"),
        );
      });
    } finally {
      timer?.cancel();
      if (onAbort) signal?.removeEventListener("abort", onAbort);
    }
  };
  const settle = async (deadlineAt?: number, signal?: AbortSignal, remaining?: () => number): Promise<boolean> =>
    await settleEnd(deadlineAt, signal, remaining) === "settled";
  const forCredentials = (input: typeof credentials): ReconcileBeforeBoundary => {
    const captured = Object.freeze({ ...input });
    const capturedReconcile = buildRunLaneReconcile(
      captured.runId, captured.client, captured.binding, captured.registerToken,
      captured.committed, captured.isVaultLocked, lifecycleSignal, captured.assertCurrent,
    );
    const credentialReconcile: ReconcileBeforeBoundary = async (request, signal) => {
      captured.assertCurrent?.();
      const result = await capturedReconcile(request, signal);
      captured.assertCurrent?.();
      return result;
    };
    const reconcile: ReconcileBeforeBoundary = async (request, signal) => {
      const now = request.checkpointStop?.now ?? Date.now;
      const cause = request.gracefulShutdownCheckpoint;
      const deadlineAt = Math.min(now() + Math.max(0, request.deadlineMs), cause?.deadlineAt ?? Infinity);
      const authoritySignal = cause?.stopSignal ?? lifecycleSignal;
      const cancellation = AbortSignal.any([signal, authoritySignal,
        ...[request.checkpointStop?.signal].filter((s): s is AbortSignal => s !== undefined),
        ...[cause ? MaintenanceBudget.signal() : undefined].filter((s): s is AbortSignal => s !== undefined)]);
      const maintenanceLeft = () => cause ? (MaintenanceBudget.current()?.remainingMs() ?? Infinity) : Infinity;
      const remaining = () => Math.max(0, Math.min(deadlineAt - now(), maintenanceLeft()));
      // Issue #5142: what a raisable deadline is told about a refusal, from how the wait ended (see ReconcileOutcome and
      // SettleEnd). `refused` does not compare the clock with the deadline afterwards, because the wait's timer can fire
      // before `now()` reaches it: the deadline is named when the wait itself ended on its deadline (`deadline`), and two
      // reads only withhold that name, the wait's signal having aborted and the maintenance budget being spent. An abort is
      // named by its reason only when the abort of the signal the boundary handed this reconcile ended the wait: the wait's
      // signal reports the reason of whichever source aborted first, so it must equal that signal's own reason. A lifecycle
      // or checkpoint-stop abort that signal does not follow names none. Under a graceful shutdown the handed signal also
      // follows the stop and the maintenance budget, so their reason is named; the boundary tags only its own timer's cut,
      // which such a boundary never has (`withBoundary` refuses a raisable deadline given with a checkpoint stop or a
      // shutdown checkpoint). A join that failed, or that ended any other way, names neither.
      const refused = (ended: Exclude<SettleEnd, "settled">, waitSignal: AbortSignal): ReconcileOutcome => ({ kind: "blocked", errors: [{
        category: cause ? (authoritySignal.aborted ? "authorization" : "timeout") : "protocol",
        message: cause && authoritySignal.aborted ? "codex dependency install reconcile refused: lifecycle cancelled"
          : "codex dependency install did not settle before reconcile",
      }],
      ...(ended === "aborted" && waitSignal.reason === signal.reason ? { abortReason: signal.reason as unknown } : {}),
      ...(ended === "deadline" && !waitSignal.aborted && maintenanceLeft() > 0 ? { deadlineExhausted: true as const } : {}) });
      if (cause && cancellation.aborted) return refused("aborted", cancellation);
      const joined = await settleEnd(deadlineAt, cancellation, remaining);
      if (joined !== "settled") {
        if (request.checkpointStop?.signal.aborted && !signal.aborted && remaining() > 0) {
          // Cleanup ignores cooperative/lifecycle cancellation only; it grants no
          // credential authority. The original hard deadline still bounds the join.
          const cleanupSignal = AbortSignal.any([signal,
            ...[cause?.stopSignal, cause ? MaintenanceBudget.signal() : undefined]
              .filter((s): s is AbortSignal => s !== undefined)]);
          const cleaned = await settleEnd(deadlineAt, cleanupSignal, remaining);
          if (cleaned !== "settled") return refused(cleaned, cleanupSignal);
          return credentialReconcile({ ...request, deadlineMs: remaining() }, signal);
        }
        return refused(joined, cancellation);
      }
      return credentialReconcile({ ...request, deadlineMs: Math.max(0, deadlineAt - now()) }, signal);
    };
    return reconcile;
  };
  return Object.assign(state, { settle, reconcile: forCredentials(credentials), forCredentials });
}

/**
 * PRD #1171 m4 (part 4): the RUN-LANE per-sink auth-mode reconcile closure — the safety facade
 * runs it BEFORE every durability boundary. Mirrors {@link CodexAdviceCredentialBridge}: it
 * captures the runId, the client (release/refresh) and the immutable binding (authMode +
 * subscription generation), and ONLY its neutral {@link ReconcileOutcome} crosses back into the
 * generic safety code (never authMode/token/generation).
 *
 *  - SUBSCRIPTION: mint ONE operation_id per LOGICAL refresh and RETAIN it across retries (a lost
 *    reply replays rather than starting a second provider exchange); refreshCodex → advance the
 *    observed generation on success (a durable commit BEFORE the permit) and clear the operation
 *    id so the next boundary mints a fresh one. A contended/quarantined/persistence-failure (any
 *    HTTP error) → {kind:"blocked"} WITHOUT advancing/clearing, so a RETRIED boundary reuses the
 *    same operation id rather than beginning a second provider exchange.
 *  - API_KEY: ZERO refreshCodex calls; a fresh releaseCodex only. success → ready.
 *
 * `registerToken` is called with any freshly released token (subscription or api_key) so the
 * caller can register it with the run redactor and track it for terminal eviction.
 *
 * `committed` is the run's ONE shared observed-generation cell (PRD #1171 m1): the same holder
 * the app-server refresh bridge reads/writes, so a subscription generation advanced by a
 * during-run app-server refresh carries into the post-run boundary reconciles and vice versa —
 * neither keeps a private copy. Omitted (the differential/isolated callers) it defaults to a
 * fresh per-call cell seeded from the binding, preserving the standalone semantics.
 *
 * Exported (with {@link CodexAdviceCredentialBridge}) so the differential test pins BOTH against
 * drift.
 */
export function buildRunLaneReconcile(
  runId: string,
  client: Pick<WorkerClient, "releaseCodex" | "refreshCodex">,
  binding: CodexExecutionAuthority,
  registerToken: (token: string) => void,
  committed: CodexCommittedGenerationCell = { value: binding.authMode === "subscription" ? binding.generation : undefined },
  isVaultLocked?: () => boolean,
  lifecycleSignal?: AbortSignal,
  assertCurrent?: () => void,
): ReconcileBeforeBoundary {
  let operation: { capability: string; operation_id: string; observed_generation: number } | undefined;
  let operationUncertain = false;
  return async (request: BoundaryRequest, boundarySignal: AbortSignal): Promise<ReconcileOutcome> => {
    assertCurrent?.();
    const now = request.checkpointStop?.now ?? Date.now;
    const cause = request.gracefulShutdownCheckpoint;
    const deadlineAt = Math.min(now() + request.deadlineMs, cause?.deadlineAt ?? Infinity);
    const authoritySignal = cause?.stopSignal ?? lifecycleSignal;
    // Credential exchanges, like ownership mutations, must settle once sent.
    // Cooperative checkpoint expiry is observed before a send and by safety
    // after reconciliation; only hard/authority fences cancel the exchange.
    const signal = AbortSignal.any([boundarySignal,
      ...[authoritySignal, cause ? MaintenanceBudget.signal() : undefined].filter((s): s is AbortSignal => s !== undefined)]);
    const checkpointAuthorityExpired = () => {
      try { checkCheckpointStop(request.checkpointStop); return false; }
      catch (error) { return !(error instanceof CheckpointSoftDeadlineError); }
    };
    const maintenanceLeft = () => cause ? (MaintenanceBudget.current()?.remainingMs() ?? Infinity) : Infinity;
    const expired = () => signal.aborted || checkpointAuthorityExpired() || now() >= deadlineAt || maintenanceLeft() <= 0;
    // Issue #5142: what a raisable boundary deadline is told about a refusal (see ReconcileOutcome). The reconcile names how
    // it ended only at the points where that is what decided the refusal, never from the state it happens to find afterwards:
    // - `abort`: the signal this reconcile was handed aborted and that is why it refused (`expired()` found `signal.aborted`, or
    //   the client rejected the exchange as cancelled, which it does only for an aborted signal); the refusal carries that
    //   abort's reason. A failure that is not a cancellation, however soon the signal aborts after it, is not reported as one.
    // - `deadline`: `expired()` with the signal not aborted, the clock at this reconcile's own deadline and nothing else having
    //   ended it (`deadlineAlone`: no hard checkpoint authority loss and no spent maintenance budget). A refusal that merely
    //   finds the clock past the deadline (a vault lock, an unavailable account, an HTTP refusal, a failure that is not
    //   ambiguous) is handled late, not caused by it.
    const deadlineAlone = () => now() >= deadlineAt && !checkpointAuthorityExpired() && maintenanceLeft() > 0;
    const blocked = (deferral?: "vault_locked" | "refresh_unknown" | "account_unavailable", ended?: "deadline" | "abort"): ReconcileOutcome => ({
      kind: "blocked",
      errors: [{ category: "authorization", message: deferral === "refresh_unknown"
        ? "codex subscription boundary reconcile deferred: refresh outcome unknown"
        : `codex ${binding.authMode} boundary reconcile failed` }],
      ...(deferral ? { deferral } : {}),
      ...(ended === "deadline" ? { deadlineExhausted: true as const } : {}),
      ...(ended === "abort" ? { abortReason: signal.reason as unknown } : {}),
    });
    // `blocked` for a refusal `expired()` decided: an aborted signal is what ended it when it is aborted, else the deadline
    // when it alone did (`deadlineAlone` leaves the signal to this check). The deferral is the caller's, as before.
    const blockedExpired = (deferral?: "refresh_unknown"): ReconcileOutcome =>
      blocked(deferral, signal.aborted ? "abort" : deadlineAlone() ? "deadline" : undefined);
    // Provider keys are claim-delivered authority, independent of vendor vault/meter admission.
    // Each fresh boundary registers the same frozen key; no credential exchange or retry occurs.
    if (binding.authMode === "provider") {
      if (!cause && !boundarySignal.aborted && now() < deadlineAt &&
          cleanCheckpointAdmission(request.checkpointStop, lifecycleSignal)) {
        throw new CheckpointSoftDeadlineError();
      }
      if (authoritySignal?.aborted) return blocked();
      if (expired()) return blockedExpired();
      assertCurrent?.();
      registerToken(binding.providerBinding.credential);
      return { kind: "ready" };
    }
    // Only a pre-exchange stop can be clean. A shutdown proof explains lifecycle
    // cancellation for admission, never authorizes ordinary credential work.
    const cleanStop = () => !cause && !operationUncertain && !boundarySignal.aborted &&
      now() < deadlineAt && !isVaultLocked?.() &&
      (binding.authMode !== "subscription" || (committed.value !== undefined &&
        Number.isSafeInteger(committed.value) && committed.value >= binding.generation)) &&
      cleanCheckpointAdmission(request.checkpointStop, lifecycleSignal);
    if (cleanStop()) throw new CheckpointSoftDeadlineError();
    // Lifecycle cancellation wins even after an ambiguous send; the runner routes steering.
    if (authoritySignal?.aborted) return blocked(operationUncertain ? "refresh_unknown" : undefined);
    // Issue #1789: the run already learned (mid-turn) that the owner vault is locked: defer at once
    // with NO credential call, instead of re-asking the api for a refresh/release it will refuse.
    if (isVaultLocked?.()) {
      const errors: readonly HarnessError[] = [
        { category: "authorization", message: `codex ${binding.authMode} boundary reconcile deferred: vault locked` },
      ];
      return { kind: "blocked", errors, deferral: "vault_locked" };
    }
    if (expired()) return blockedExpired(operationUncertain ? "refresh_unknown" : undefined);
    if (cleanStop()) throw new CheckpointSoftDeadlineError();
    try {
      if (binding.authMode === "subscription") {
        if (committed.value === undefined) {
          // A subscription binding always carries a generation (the selector enforces it); its
          // absence here is a protocol fault, not a live credential, so fail closed.
          const errors: readonly HarnessError[] = [
            { category: "authorization", message: "codex subscription boundary reconcile has no observed generation" },
          ];
          return { kind: "blocked", errors };
        }
        // Freeze the entire tuple until validated success, including across boundary invocations.
        operation ??= { capability: binding.capability, operation_id: randomUUID(), observed_generation: committed.value };
        const frozenOperation = operation;
        let uncertain = operationUncertain;
        // At most two HTTP attempts, immediate reconciliation in this same flight. A refusal
        // ends the loop; ambiguity/contended alone admits the second attempt.
        for (let attempt = 0; attempt < 2; attempt++) {
          assertCurrent?.();
          if (authoritySignal?.aborted) return blocked();
          if (expired()) return blockedExpired(uncertain ? "refresh_unknown" : undefined);
          try {
            const res = await client.refreshCodex(
              runId, { ...frozenOperation },
              { authMode: "subscription", chatgptAccountId: binding.chatgptAccountId }, signal,
            );
            // Retirement cannot settle the retained operation or publish its late result.
            try { assertCurrent?.(); }
            catch (error) { operationUncertain = true; throw error; }
            // Cancellation can arrive with the response; it still precedes any new authority.
            if (authoritySignal?.aborted) return blocked();
            if (expired()) {
              operationUncertain = true;
              return blockedExpired("refresh_unknown");
            }
            // WorkerClient validates identity, shape and generation before returning a token.
            registerToken(res.access_token);
            committed.value = Math.max(committed.value ?? frozenOperation.observed_generation, res.generation);
            operation = undefined;
            operationUncertain = false;
            return { kind: "ready" };
          } catch (err) {
            try { assertCurrent?.(); }
            catch (error) { operationUncertain = true; throw error; }
            if (authoritySignal?.aborted) return blocked();
            if (codexDeferralReason(err) === "vault_locked") {
              return { kind: "blocked", errors: [{ category: "authorization",
                message: "codex subscription boundary reconcile deferred: vault locked" }], deferral: "vault_locked" };
            }
            if (codexDeferralReason(err) === "account_unavailable") {
              return { kind: "blocked", errors: [{ category: "authorization",
                message: "codex subscription boundary reconcile deferred: account unavailable" }], deferral: "account_unavailable" };
            }
            const failure = codexRefreshFailure(err);
            // The boundary deadline after a send cannot prove whether the provider spent the token.
            if (failure === "cancelled") {
              operationUncertain = true;
              return blocked("refresh_unknown", signal.aborted ? "abort" : undefined);
            }
            if (uncertain && (failure === "unavailable" || failure === "ambiguous" || failure === "contended")) {
              return blocked("refresh_unknown");
            }
            if (failure !== "ambiguous" && failure !== "contended") return blocked();
            uncertain = true;
            operationUncertain = true;
            if (attempt === 1 || signal.aborted) return blocked("refresh_unknown");
          }
        }
        return blocked("refresh_unknown");
      }
      // api_key: ZERO refresh; a fresh release re-authorizes only (no subscription fallback).
      assertCurrent?.();
      const res = await client.releaseCodex(
        runId,
        { capability: binding.capability },
        { authMode: "api_key" },
        signal,
      );
      assertCurrent?.();
      if (authoritySignal?.aborted) return blocked();
      if (expired()) return blockedExpired();
      registerToken(res.access_token);
      return { kind: "ready" };
    } catch (err) {
      assertCurrent?.();
      if (authoritySignal?.aborted) return blocked();
      // Fail CLOSED with a bounded, secret-free reason (authMode is safe to name). The op id and
      // observed generation are DELIBERATELY left intact so a retried boundary reuses them.
      // Issue #1766: a typed 409 vault_locked reply is still a block (the boundary poisons and
      // throws), but it carries the deferral so the runner parks instead of failing. Only the
      // parsed reason crosses back; the error's own text never does.
      if (codexDeferralReason(err) === "vault_locked") {
        const errors: readonly HarnessError[] = [
          { category: "authorization", message: `codex ${binding.authMode} boundary reconcile deferred: vault locked` },
        ];
        return { kind: "blocked", errors, deferral: "vault_locked" };
      }
      // `releaseCodex` rejects as `cancelled` only when the signal it was handed was aborted (the client's parent_abort),
      // so that rejection names the abort that ended the release; any other failure does not, whenever the signal aborts.
      return blocked(undefined, codexRefreshFailure(err) === "cancelled" && signal.aborted ? "abort" : undefined);
    }
  };
}

/**
 * Build an isolated {@link CodexAdviceHarness} whose credential is freshly released through
 * `bridge` and authenticated over the app-server login RPC. If the bridge fails closed
 * (authority unavailable) the release throws and NO advice root is built — the failure
 * propagates rather than degrading to an un-credentialed root. The auth owner is the ONLY
 * credential seam fed into the harness — NO workspace/registry/broker, no env credential.
 *
 * PRD #1429 M3: this is now WIRED into the shared `model-pass.ts`, via the injected
 * {@link CodexAdviceHarnessFactory} `makeProductionCodexAdviceHarnessFactory` builds below —
 * model-pass.ts never constructs a Codex class itself (semgrep/codex-fixed-constructor.yml
 * allows only this file and main.ts to do that).
 */
export async function makeCodexAdviceHarness(
  bridge: CodexAdviceCredentialBridge,
  provider: CodexProviderConfig,
  launchRoot: LaunchAdviceRootSeam,
  log: Logger,
  signal?: AbortSignal,
  refresh?: "deny",
  ownership?: SummaryOwnership,
  admissionReporter?: CodexAdmissionReporter,
  operationScope?: CodexAdviceHarnessOptions["operationScope"],
  onRefreshDenied?: () => void,
  providerBinding?: import("../protocol.js").ClaimCodexProviderBinding,
  codexExtraCa?: import("./extra-ca.js").ValidatedExtraCa,
): Promise<CodexAdviceHarness> {
  // Register EVERY advice token — the initial release AND any subscription refresh — with the
  // harness redactor so neither can ride a log line verbatim. The advice lane has no separate
  // per-worker eviction, so over-retention is the safe direction (mirrors the run lane's redactor
  // registration; this closes the advice-lane redactor gap for refreshed tokens).
  const registerToken = (token: string): void => {
    if (token) log.addSecret(token);
  };
  // Release the initial committed token (fail-closed: a release throw propagates and NO root is
  // built). It seeds the app-server login credential; the token flows over the login RPC, never env.
  ownership?.guard();
  const initial = await bridge.release(signal);
  ownership?.guard();
  registerToken(initial);
  const appServerAuth = createCodexAppServerAuth(buildAdviceAuthConfig(bridge, initial, registerToken, refresh === "deny", onRefreshDenied));
  return new CodexAdviceHarness({ launchRoot, provider, appServerAuth, authMode: bridge.authMode, providerBinding, ...(providerBinding && codexExtraCa ? { codexExtraCa } : {}), log, admissionReporter, operationScope });
}

/** One evaluator pass on a caller-provided key. Register CLI signal cleanup before run;
 * abort via the passed signal, then await close. run always awaits cleanup.
 * The real harness is exposed for AdviceHarness consumers; those must await close too.
 */
export function makePrDescriptionEvalCodexFactory(options: {
  checkoutPath: string;
  apiKey: string;
  signal?: AbortSignal;
  testSeams?: PrDescriptionEvalLaunchTestSeams;
}) {
  if (!options.apiKey) throw new Error("evaluator requires a caller-provided API key");
  const owner = makePrDescriptionEvalLaunch(options.checkoutPath, options.signal, options.testSeams);
  const silent: Logger = {
    debug() {}, info() {}, warn() {}, error() {}, addSecret() {}, removeSecret() {},
    child() { return silent; },
  };
  const auth = createCodexAppServerAuth({ mode: "api_key", apiKey: options.apiKey });
  const harness = new CodexAdviceHarness({
    launchRoot: owner.launchRoot, provider: CODEX_PRODUCTION_PROVIDER,
    appServerAuth: auth, log: silent,
  });
  const close = (): Promise<void> => {
    auth.closeAdmissionAndCancel();
    return owner.close();
  };
  return {
    harness,
    signal: owner.signal,
    close,
    async run(request: AdviceRequest, policy: AdviceResultPolicy) {
      try {
        return await harness.run({
          ...request, signal: AbortSignal.any([request.signal, owner.signal]),
        }, policy);
      } finally {
        await close();
      }
    },
  };
}

/** Build the advice lane's app-server auth config from the released initial token. Subscription
 *  REUSES the run-lane {@link buildAppServerRefreshBridge} (via
 *  {@link CodexAdviceCredentialBridge.buildSubscriptionRefreshBridge}), so the advice lane's
 *  app-server refresh is byte-consistent with the run lane BY CONSTRUCTION — generation-after-
 *  delivery, not the immediate-advance {@link CodexAdviceCredentialBridge.refresh} primitive that
 *  a delivery-failed same-op retry would break. api_key builds a no-refresh key config. Called
 *  from {@link makeCodexAdviceHarness} (PRD #1429 M3: now the production judge/review advice
 *  path, via {@link makeProductionCodexAdviceHarnessFactory} below); fail-closed throughout. */
function buildAdviceAuthConfig(
  bridge: CodexAdviceCredentialBridge,
  initial: string,
  registerToken: (token: string) => void,
  denyRefresh = false,
  onRefreshDenied?: () => void,
): CodexAppServerAuthConfig {
  if (bridge.authMode !== "subscription") {
    return { mode: bridge.authMode, apiKey: initial };
  }
  const accountId = bridge.chatgptAccountId;
  if (accountId === undefined) {
    // A subscription bridge always exposes its account id; absence is a protocol fault.
    throw new Error("codex advice subscription bridge has no account id");
  }
  return {
    mode: "subscription",
    initial: { accessToken: initial, accountId },
    // PRD #2603: the Now summary shares the RUN's credential, so its advice call must never
    // advance the run's committed generation: a refresh request fails the (advisory) call instead.
    bridge: denyRefresh
      ? { refresh: () => { onRefreshDenied?.(); return Promise.reject(new Error("codex advice refresh is denied for this call")); } }
      : bridge.buildSubscriptionRefreshBridge(registerToken),
  };
}

// ─── Part H: the production Codex advice-harness FACTORY (PRD #1429 M3) ─────────
/** Test-only seams for {@link makeProductionLaunchAdviceRoot}; production passes none. They replace
 *  only the OS-bound primitives (the supervised launcher and the uid/gid a shared directory must
 *  carry), so the spec-to-launch mapping, transport and disposal stay the production code. */
export interface ProductionAdviceRootTestSeams {
  readonly launchCodexRootForTest?: typeof launchCodexRoot;
  readonly sharedDirOwner?: { readonly uid: number; readonly gid: number };
}

/**
 * Build a fresh, disposable Codex advice-launch root for ONE call (PRD #1429 M3). Adapts the
 * SAME `launchCodexRoot` primitive {@link defaultLaunchProviderRoot} uses for the run lane —
 * a "provider" root under app-server auth, so the credential flows over the login RPC and
 * NEVER the launcher env — but for the isolated advice lane without worker callbacks: NO
 * broker, NO command-effect surface, and its OWN disposable per-call owned-data-root/cwd
 * (never the run lane's `codex-data/<namespace>-epoch-N` tree or worktree). Executor summaries
 * additionally register native roots with their private ownership binding. `authMode` is bound once at
 * FACTORY construction ({@link makeProductionCodexAdviceHarnessFactory}) because
 * {@link CodexAdviceLaunchSpec} itself carries no auth-mode field (the pinned app-server auth
 * owner authenticates over the login RPC, not a launcher config choice).
 *
 * `homeRoot` is the WORKER's shared SDK home root (`sdkHomeRoot` in main.ts): a stable, setgid,
 * runner-group-accessible parent under which a fresh per-call child directory inherits the correct
 * ownership/group without a dedicated per-advice-call preparation step. (`sdkHomeRoot` itself is
 * created by run()'s early recursive mkdir; {@link prepareCodexRunHome} prepares the PER-RUN home
 * `sdkHomeRoot/<runId>`, not this shared root.) The two disposable
 * advice PARENTS (`codex-advice-data` / `codex-advice-cwd`) survive worker rolls on the RWO
 * PVC, so they opt into {@link ensureCodexSharedDirectory}'s destructive recovery: a
 * pre-existing worker:worker parent left by pre-rc.2 code is renamed OUT and recreated fresh
 * as worker:runner (never adopted), so a rolled worker starts clean instead of throwing.
 */
export function makeProductionLaunchAdviceRoot(
  homeRoot: string, authMode: CodexAppServerAuthMode, log: Logger, ownership?: SummaryOwnership,
  testSeams: ProductionAdviceRootTestSeams = {},
): LaunchAdviceRootSeam {
  const launchRootPrimitive = testSeams.launchCodexRootForTest ?? launchCodexRoot;
  return async (spec) => {
    const id = randomUUID();
    const dataParent = path.join(homeRoot, "codex-advice-data");
    const cwdParent = path.join(homeRoot, "codex-advice-cwd");
    // These two long-lived advice PARENTS are disposable (only per-call UUID leaves live under
    // them) and survive worker rolls on the RWO PVC. A parent left by pre-rc.2 code as
    // worker:worker (gid WORKER_UID) would EEXIST and be REJECTED by the strict gid check, so
    // they opt in to the narrowly-scoped destructive recovery: a pre-existing worker-group
    // parent is atomically renamed OUT of the live path and recreated FRESH (worker:runner
    // 3770) — NEVER chgrp'd/adopted. The per-call UUID leaves below stay plain strict calls.
    await ensureCodexSharedDirectory(dataParent, testSeams.sharedDirOwner, { recreateDisposableWorkerGroupDir: true });
    await ensureCodexSharedDirectory(cwdParent, testSeams.sharedDirOwner, { recreateDisposableWorkerGroupDir: true });
    const ownedDataRoot = path.join(dataParent, id);
    const cwd = path.join(cwdParent, id);
    // The launcher's own deriveOwnedTrees creates ownedDataRoot itself (runner-owned, fresh
    // per call); cwd is only the isolated, EXPLICITLY-untrusted project dir the advice thread
    // pins (codex-advice-harness.ts's adviceThreadConfig), so it is prepared here the same
    // shared-directory way as the run lane's HOME (worker-owned, group runner, setgid). It is
    // a fresh per-call UUID leaf (never pre-existing), so it stays a plain strict call — no
    // opt-in recovery.
    await ensureCodexSharedDirectory(cwd, testSeams.sharedDirOwner);

    const start = (startupCleanup?: StartupCleanupAuthorization) => launchRootPrimitive({
      ownedDataRoot,
      // No credentialValue: the token flows over account/login/start, never the launcher env
      // (mirrors defaultLaunchProviderRoot).
      ...(spec.providerBinding ? { providerBinding: spec.providerBinding, ...(spec.codexExtraCa ? { codexExtraCa: spec.codexExtraCa } : {}) } : { provider: { name: spec.provider.name, baseUrl: spec.provider.baseUrl, envKey: spec.provider.envKey } }),
      model: spec.providerSlot ?? spec.model,
      codexBin: CODEX_BIN,
      supervisorBin: SUPERVISOR_BIN,
      kind: "provider",
      childArgv: [...PROVIDER_CHILD_ARGV],
      cwd,
      useAppServerAuth: true,
      authMode,
      // The advice lane keeps the host DISABLED — its "pure in-memory ceiling" posture is
      // preserved by this call-site scoping (no dynamic tools; no execution surface).
      codeModeHost: false,
    }, { startupCleanup, beforeSpawn: ownership ? () => { ownership.guard(); spec.signal?.throwIfAborted(); } : undefined });
    const handle = ownership ? await ownership.launch(start) : await start();
    const stdout = handle.transport.stdout;
    const stdin = handle.transport.stdin;
    if (!stdout || !stdin) {
      if (ownership) await handle.dispose();
      throw new Error("codex advice root is missing a stdio transport channel");
    }
    // Advice stderr is never model-visible or logged, but it must be drained (mirrors
    // defaultLaunchProviderRoot): an unread pipe can fill and deadlock the app-server.
    handle.transport.stderr?.resume();
    const transport = createCodexTransport({ inbound: stdout, outbound: stdin });
    return {
      transport,
      cwd,
      dispose: async () => {
        let cleanDisposal = false;
        let disposalDiagnostic = {
          classification: "failure", reason: "thrown_or_unavailable", state: "unknown",
          authority: "unknown", cleanup_attempted: false,
        };
        try {
          const outcome = await handle.dispose();
          cleanDisposal = outcome?.clean === true;
          if (!cleanDisposal) {
            const state = outcome?.event?.state;
            const reason = outcome && !outcome.clean ? outcome.reason : undefined;
            // Categories only: an abnormal supervisor reason may contain private text.
            const reasons: Record<string, string> = {
              "dispose unconfirmed: deadline": "drain_deadline",
              "dispose unconfirmed: echild-contradicted": "drain_contradicted",
              "supervisor exited non-zero after a drained report": "supervisor_exit_nonzero",
              "supervisor exited without confirmed disposal": "supervisor_exit_unconfirmed",
              "control channel unavailable; disposal unconfirmed": "control_unavailable",
              "supervisor channels close unconfirmed": "channels_unconfirmed",
              "final disposal evidence unconfirmed": "final_evidence_unconfirmed",
              "evidence stream closed before confirmed disposal": "evidence_closed",
              "supervisor channels closed with an unanswered control request": "unanswered_request",
              "malformed dispose evidence or missing required authority": "invalid_dispose_evidence",
              "unmatched supervisor response": "unmatched_response",
            };
            const category = typeof reason !== "string" ? "outcome_unavailable"
              : (Object.hasOwn(reasons, reason) ? reasons[reason] : undefined) ?? (/^dispose deadline exceeded \([0-9]+ms\)$/.test(reason) ? "dispose_deadline"
                : /^supervisor exit deadline exceeded \([0-9]+ms\)$/.test(reason) ? "exit_deadline"
                  : /^supervisor already exited \(code=(?:null|[0-9]+)\)$/.test(reason) ? "already_exited"
                    : state === "unconfirmed" ? "drain_unconfirmed" : "other_unconfirmed");
            disposalDiagnostic = {
              classification: "not_clean",
              reason: category,
              state: state === "drained" || state === "unconfirmed" ? state : "unknown",
              authority: outcome?.event?.authority === "ECHILD+__WALL" ? "ECHILD+__WALL" : "unknown",
              cleanup_attempted: false,
            };
          }
        } finally {
          // The launcher's normal removal and this fallback share the same forensic
          // retention rule: only positively confirmed clean disposal permits deletion.
          // False, unknown or thrown outcomes may leave a supervised writer alive.
          if (cleanDisposal) {
            await rmRunnerTeardownTree(ownedDataRoot).catch((error) =>
              log.warn("Codex advice data cleanup failed", { error: errMessage(error) }),
            );
          } else {
            log.warn("Codex advice data retained: disposal was not confirmed clean", disposalDiagnostic);
          }
          if (!ownership || cleanDisposal) {
            await rmTeardownTree(cwd).catch((error) =>
              log.warn("Codex advice cwd cleanup failed", { error: errMessage(error) }),
            );
          }
        }
        if (ownership && !cleanDisposal) throw new Error("summary root disposal not clean");
      },
    };
  };
}

/** One call's identity + credential binding, threaded into the production Codex
 *  advice-harness factory (PRD #1429 M3). `runId` feeds the credential bridge's
 *  release/refresh calls; `binding` is the claim's validated `secrets.codex` block
 *  ({@link import("./select.js").selectCodexBinding}'s output). */
export interface CodexAdviceHarnessBuildParams {
  readonly log?: Logger;
  readonly runId: string;
  readonly claimGeneration?: number;
  readonly binding: CodexExecutionAuthority;
  readonly signal?: AbortSignal;
  /** PRD #2603: "deny" makes the call's app-server refresh bridge fail instead of calling
   *  refreshCodex, for callers sharing the run's credential (Now, intent and plan summaries). */
  readonly refresh?: "deny";
  /** The grade release was fenced immediately before this one tool-free call. */
  readonly releasedEvalGrade?: true;
  /** Issue #3248 M3: called when the deny bridge refuses a refresh the app-server requested
   *  during this call (only with `refresh: "deny"`). The model pass reads it as a typed flag. */
  readonly onRefreshDenied?: () => void;
}

/** The injected judge/review advice-harness seam (PRD #1429 M3): built ONLY here and in
 *  main.ts (the two sanctioned Codex-construction sites), and passed into
 *  `JudgeRunner`/`ReviewRunner` as a constructor option so `model-pass.ts` chooses the
 *  advice harness by CLAIM SHAPE without ever constructing a Codex class itself. */
export type CodexAdviceHarnessFactory = (params: CodexAdviceHarnessBuildParams) => Promise<CodexAdviceHarness>;

/**
 * Build the PRODUCTION Codex advice-harness factory (PRD #1429 M3): the one seam
 * `main.ts` hands to `JudgeRunner`/`ReviewRunner`, which thread it into
 * `runReadOnlyModelPass` (model-pass.ts) so a Codex judge/review claim gets a REAL advice
 * result instead of the deterministic missing-token fallback. Each call releases a FRESH
 * credential through a fresh {@link CodexAdviceCredentialBridge} (never the run lane's
 * registry/workspace/broker) and launches an isolated provider root without worker callbacks via
 * {@link makeProductionLaunchAdviceRoot}, disposed when the harness's own `run()` completes.
 */
export function makeProductionCodexAdviceHarnessFactory(
  client: WorkerClient,
  baseLog: Logger,
  homeRoot: string,
  deps: { launchRoot?: LaunchAdviceRootSeam; codexExtraCa?: import("./extra-ca.js").ValidatedExtraCa;
    /** Test-only; forwarded to {@link makeProductionLaunchAdviceRoot}. main.ts never passes it. */
    adviceRootTestSeams?: ProductionAdviceRootTestSeams } = {},
): CodexAdviceHarnessFactory {
  return async (params: CodexAdviceHarnessBuildParams): Promise<CodexAdviceHarness> => {
    const { runId, binding, signal, refresh, releasedEvalGrade, onRefreshDenied } = params;
    if (releasedEvalGrade && (refresh !== "deny" || binding.authMode === "provider")) {
      throw new Error("invalid native eval grade advice authority");
    }
    const log = params.log ?? baseLog;
    const ownership = summaryOwnership.get(params);
    ownership?.guard();
    // Retain the owner's scope before credential release can yield. A delayed advice
    // launch must still observe root closure, rather than create a fresh unbound scope.
    const scope = binding.authMode === "subscription" && !releasedEvalGrade
      ? acquireCodexOperationScope(client, runId, params.claimGeneration ?? 0, {}, undefined, undefined, log, codexOperationAuthorityIdentity(binding.capability)) : undefined;
    const close = (): void => { signal?.removeEventListener("abort", close); scope?.close(); };
    signal?.addEventListener("abort", close, { once: true });
    if (signal?.aborted) close();
    try {
      const bridge = new CodexAdviceCredentialBridge(runId, client, binding, releasedEvalGrade);
      const launchRoot = deps.launchRoot ?? makeProductionLaunchAdviceRoot(homeRoot, binding.authMode, log, ownership, deps.adviceRootTestSeams);
      return await makeCodexAdviceHarness(bridge, CODEX_PRODUCTION_PROVIDER, launchRoot, log, signal, refresh, ownership,
        binding.authMode === "subscription" && !releasedEvalGrade ? client.codexAdmissionReporter?.(runId, params.claimGeneration) : undefined,
        scope ? () => ({ prepare: (signal, check) => scope.prepare("advice", signal, () => { ownership?.guard(); check(); }), close }) : undefined,
        onRefreshDenied, binding.authMode === "provider" ? binding.providerBinding : undefined, deps.codexExtraCa);
    } catch (error) { close(); throw error; }
  };
}

// ─── The fail-closed selection guard executor ───────────────────────────────────
/**
 * The executor `makeExecutor` returns when the claim carries a PRESENT-but-BROKEN Codex
 * block (a {@link import("./select.js").CodexSelectionError}). Its `run()` immediately
 * throws the bounded, secret-free error message so the run routes through the existing
 * failed-run catch — NEVER a silent Claude fallback and NEVER any model work.
 */
export class FailClosedExecutor implements Executor {
  constructor(private readonly message: string) {}

  run(_ctx: RunContext): Promise<ExecutorResult> {
    return Promise.reject(new TrustedExecutionRefusal(this.message));
  }
}

// ─── the production MCP/forge/memory/findings/skill tool-handler map ────────────
function codeCrossCheckAccess(ctx: RunContext): CodeCrossCheckToolAccess | undefined {
  if (!ctx.codeCrossCheckGate || !ctx.codeCrossCheckRepairActive || !ctx.codeCrossCheckRepair || !ctx.reportCrossCheckDispositions || !ctx.claimGeneration) return undefined;
  return { generation: ctx.claimGeneration, codeCrossCheckRepairActive: ctx.codeCrossCheckRepairActive, codeCrossCheckRepair: ctx.codeCrossCheckRepair,
    reportCrossCheckDispositions: ctx.reportCrossCheckDispositions };
}

export interface CodexToolHandlerDeps {
  readonly ciEvidence?: import("../ci-evidence.js").PreparedCIEvidence;
  readonly claimGeneration?: number;
  readonly codeCrossCheck?: CodeCrossCheckToolAccess;
  readonly client: WorkerClient;
  readonly runId: string;
  readonly log: Logger;
  /** The run's live-stream emit (the findings tool emits a `finding` card through it). */
  readonly emit: (msg: EmittedMessage) => void;
  /** The run's text redactor (ctx.redactText); absent means identity. */
  readonly redactText?: (s: string) => string;
  /** The run's GRANTED skills (ctx.skills). The Skill handler returns the sanitized
   *  body/description of the requested granted skill; the broker has ALREADY gated the
   *  call on `allowedSkills` before the handler is reached. */
  readonly skills: readonly ClaimSkill[];
}

/**
 * Build the ONE per-run tool-handler map the root broker AND every delegated-child broker
 * key their `mcp` dispatch against (broker.dispatchMcp does `toolHandlers.get(name)` by the
 * RAW callback name and DENIES `denied_tool` when absent). Built ONCE per run() — NOT per
 * turn — because the forge and memory handlers hold per-RUN budget counters
 * (MAX_FORGE_CALLS_PER_RUN, the 5-writes/run memory cap) that a per-turn rebuild would
 * reset. It REUSES the Claude raw handler factories verbatim (makeMemoryToolHandlers /
 * makeFindingsToolHandlers / makeForgeToolHandlers), so the authority + redaction + budget
 * rules are byte-identical to the Claude lane; only the Skill delivery is Codex-specific.
 *
 * Keys:
 *   - `mcp__memory__save_memory`            → saveMemory
 *   - `mcp__findings__report_incidental_issue` → reportIncidentalIssue
 *   - each `mcp__forge__<tool>`             → the matching ForgeToolHandlers method
 *   - `Skill` (reads the skill name from args) → the Codex Skill handler. This is the ONLY
 *     skill key: render grants expose the canonical `"Skill"` tool to the model (the requested
 *     skill rides in args and the broker gates it on `allowedSkills`), so a per-skill
 *     `mcp__skills__<name>` key would be unreachable under those grants and its key/args
 *     mismatch a latent inconsistency — it is deliberately NOT registered.
 */
export function buildCodexToolHandlers(deps: CodexToolHandlerDeps): ReadonlyMap<string, ToolHandler> {
  const { client, runId, log, emit, skills, redactText } = deps;
  const map = new Map<string, ToolHandler>();
  if (deps.ciEvidence) map.set(CI_EVIDENCE_READ, async args => {
    const reply = await readCIEvidence(deps.ciEvidence!, args);
    if (reply.isError) throw new Error("CI evidence read denied or unavailable");
    // The reply adapters stringify objects; preserve the already bounded text.
    return reply.content[0]!.text;
  });
  if (deps.codeCrossCheck) map.set(CODE_DISPOSITIONS_TOOL, async args => {
    await reportCodeDispositions(deps.codeCrossCheck!, args);
    return { content: [{ type: "text", text: "Code cross-check dispositions recorded." }] };
  });

  // memory (one tool; ROOT-only — render never grants it to a subagent, and the broker's
  // allowedTools gate stops a subagent reaching this handler regardless).
  const memHandlers: MemoryToolHandlers = makeMemoryToolHandlers({ client, runId, log, claimGeneration: deps.claimGeneration, redactText });
  map.set(
    memoryToolNames()[0]!,
    (args) => memHandlers.saveMemory(args as Parameters<MemoryToolHandlers["saveMemory"]>[0]),
  );

  // findings (granted to the lead AND every subagent — stays in the subagent base).
  const findingsHandlers: FindingsToolHandlers = makeFindingsToolHandlers({ client, runId, emit, log, redactText });
  map.set(
    reportIncidentalIssueToolName(),
    (args) => findingsHandlers.reportIncidentalIssue(args as Parameters<FindingsToolHandlers["reportIncidentalIssue"]>[0]),
  );

  // forge (8 tools; the 6 reads + 2 writes share the ONE per-run budget in makeForgeToolHandlers).
  // An explicit [suffix, handler] table so a rename cannot silently misalign the map; the
  // qualified keys equal forgeToolNames() by construction (same FORGE_SERVER_NAME + suffixes).
  const forgeHandlers: ForgeToolHandlers = makeForgeToolHandlers({ client, runId, log, redactText });
  const forgeEntries: ReadonlyArray<readonly [suffix: string, handler: ToolHandler]> = [
    ["get_issue", (a) => forgeHandlers.getIssue(a as Parameters<ForgeToolHandlers["getIssue"]>[0])],
    ["list_issues", (a) => forgeHandlers.listIssues(a as Parameters<ForgeToolHandlers["listIssues"]>[0])],
    ["get_merge_request", (a) => forgeHandlers.getMergeRequest(a as Parameters<ForgeToolHandlers["getMergeRequest"]>[0])],
    ["get_pipeline_jobs", (a) => forgeHandlers.getPipelineJobs(a as Parameters<ForgeToolHandlers["getPipelineJobs"]>[0])],
    ["latest_pipeline", (a) => forgeHandlers.latestPipeline(a as Parameters<ForgeToolHandlers["latestPipeline"]>[0])],
    ["list_issue_label_events", (a) => forgeHandlers.listIssueLabelEvents(a as Parameters<ForgeToolHandlers["listIssueLabelEvents"]>[0])],
    ["reply_mr_thread", (a) => forgeHandlers.replyMrThread(a as Parameters<ForgeToolHandlers["replyMrThread"]>[0])],
    ["resolve_mr_thread", (a) => forgeHandlers.resolveMrThread(a as Parameters<ForgeToolHandlers["resolveMrThread"]>[0])],
  ];
  for (const [suffix, handler] of forgeEntries) map.set(`mcp__${FORGE_SERVER_NAME}__${suffix}`, handler);

  // Skill — Codex-SPECIFIC delivery. Skills have NO Claude runtime tool analogue: Claude
  // enables them through the SDK `skills` plugin list (markdown loaded by the SDK), not a
  // callback handler, so there is nothing to reuse here. The broker gates the call on
  // `allowedSkills` (so the name reaching this handler is already a granted, kebab-case
  // skill), then requires a handler keyed by the raw callback name; this returns the granted
  // skill's description + body as the tool result. Keyed ONLY under the canonical "Skill"
  // (the requested skill rides in args) — that is the tool render grants actually expose. A
  // per-skill `mcp__skills__<name>` key would be unreachable under those grants and its
  // key/args mismatch a latent inconsistency, so it is deliberately not registered.
  const skillByName = new Map<string, ClaimSkill>();
  for (const s of skills) skillByName.set(s.name, s);
  const deliverSkill = (name: string): ToolTextResultLike => {
    const skill = skillByName.get(name);
    if (skill === undefined || skill.body.trim().length === 0) {
      // Bounded ack naming the skill (never "no handler wired", never a throw). `name` is a
      // granted, broker-validated skill name, so it is safe to echo.
      return asText(`skill "${name}" is granted but its content is not available in this run; proceed without it.`);
    }
    return asText(`${skill.description}\n\n${skill.body}`);
  };
  map.set("Skill", (args) => {
    const name = firstSkillName(args);
    return Promise.resolve(
      name === undefined ? asText("a skill invocation requires a skill name.") : deliverSkill(name),
    );
  });

  return map;
}

/** The single-text-block tool-result shape the reused Claude handlers (and the Skill
 *  handler above) return; the broker forwards it as the callback `output`. Mirrors
 *  tool-evidence.ts's ToolTextResult without re-importing the type. */
type ToolTextResultLike = ReturnType<typeof asText>;

// Module-level per-path serialization for the opt-in destructive recovery. Keyed by the
// RESOLVED path so two overlapping advice calls on the same parent run the full
// open→check→recover→validate sequence one at a time and each RE-READS state under the lock:
// a second caller finds the already-recreated worker:runner dir and no-ops through to strict
// validation instead of re-renaming a healthy dir. This serializes the TRUSTED in-process callers
// (this single Node worker) against each other only; it does NOT serialize an untrusted
// cross-process actor (a runner under uid-split) — the O_NOFOLLOW checks, the inode re-verification
// and the worker-only quarantine in the cleanup path are what guard against that. Bounded to the
// two advice paths, so leaving stale settled map entries is fine (never cleaned up).
const codexRecoveryChains = new Map<string, Promise<unknown>>();

/** Create one worker-owned, runner-group-accessible directory without following a
 * final symlink. The private runner-owned epoch roots live below these shared
 * directories; the credential-free store remains worker-owned beside them.
 *
 * `expect` is a test-injection seam (production callers pass nothing, keeping the
 * real WORKER_UID/RUNNER_UID ownership): it lets a test drive the create-only repair
 * below under any CI uid using the test process's own uid and two of its own groups.
 *
 * By DEFAULT (no `opts`, the behaviour for EVERY caller but the two advice parents) this is
 * rejection-only for a pre-existing directory: an EEXISTing dir is VALIDATED, never repaired
 * or adopted — the deliberate check-don't-repair stance, so any mismatch throws. The
 * `opts.recreateDisposableWorkerGroupDir` opt-in enables a narrowly-scoped, crash/TOCTOU-safe
 * DESTRUCTIVE recovery for the two FIXED, disposable advice PARENTS ONLY
 * (`codex-advice-data` / `codex-advice-cwd`): a pre-existing dir owned `expect.uid` and grouped
 * the "wrong" disposable gid (`opts.recoverGid`, default WORKER_UID) is atomically renamed OUT
 * of the live path and the live path recreated FRESH — NEVER chgrp'd/adopted. Every other
 * caller and every other mismatch stays rejection-only. The opt-in path is serialized
 * per-resolved-path (see `codexRecoveryChains`). */
export async function ensureCodexSharedDirectory(
  dir: string,
  expect: { readonly uid: number; readonly gid: number } = { uid: WORKER_UID, gid: RUNNER_UID },
  opts?: {
    // Opt-in destructive recovery of a PRE-EXISTING *disposable, worker-group* directory at a
    // FIXED internal path (the two advice parents ONLY). When set and the EEXISTing dir is a real
    // directory owned expect.uid and grouped `recoverGid`, it is renamed out and recreated fresh
    // (never chgrp'd/adopted). Default (absent) ⇒ rejection-only, unchanged for every other caller.
    readonly recreateDisposableWorkerGroupDir?: boolean;
    // The "wrong disposable gid" that triggers recovery; defaults to WORKER_UID (the worker's own
    // group, the fsGroup-inherited case). Test-injection seam (mirrors `expect`) so a portable
    // test drives recovery under any uid/groups.
    readonly recoverGid?: number;
  },
): Promise<void> {
  if (opts?.recreateDisposableWorkerGroupDir === true) {
    const key = path.resolve(dir);
    const prev = codexRecoveryChains.get(key) ?? Promise.resolve();
    const run = prev.then(
      () => ensureCodexSharedDirectoryInner(dir, expect, opts),
      () => ensureCodexSharedDirectoryInner(dir, expect, opts),
    );
    // The NEXT caller on this path chains after our chain has settled (never rejects the tail).
    codexRecoveryChains.set(key, run.then(() => undefined, () => undefined));
    return run;
  }
  return ensureCodexSharedDirectoryInner(dir, expect, opts);
}

async function ensureCodexSharedDirectoryInner(
  dir: string,
  expect: { readonly uid: number; readonly gid: number },
  opts?: {
    readonly recreateDisposableWorkerGroupDir?: boolean;
    readonly recoverGid?: number;
  },
): Promise<void> {
  let created = false;
  try {
    await fs.mkdir(dir, { mode: 0o3770 });
    created = true;
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== "EEXIST") throw error;
  }
  let handle = await fs.open(dir, FS.O_RDONLY | FS.O_DIRECTORY | FS.O_NOFOLLOW);
  try {
    let before = await handle.stat();
    if (!before.isDirectory()) {
      throw new TrustedExecutionRefusal("Codex shared data directory has an unexpected owner or group");
    }

    // Opt-in destructive recovery of a PRE-EXISTING disposable worker-group parent (PRD #58
    // non-root / hosted k8s, issue #1495): a parent left by pre-rc.2 code as worker:worker on
    // the RWO PVC survives worker rolls, so `fs.mkdir` above returned EEXIST (created=false),
    // the create-only repair below is skipped, and the strict gid check would throw. For the two
    // FIXED disposable advice parents ONLY (recreateDisposableWorkerGroupDir), recover by
    // renaming the pre-existing dir OUT of the live path and recreating the live path FRESH.
    // GUARANTEE: the pre-existing content is NEVER adopted — it is atomically renamed OUT and
    // the live path is always recreated fresh; on cleanup success the tombstone is removed, and
    // on cleanup FAILURE the tombstone remains QUARANTINED as a worker-owned sibling OUTSIDE the
    // live path (never an adopted dir in the live path). Removal is best-effort, NOT guaranteed.
    const recoverGid = opts?.recoverGid ?? WORKER_UID;
    if (
      !created &&
      opts?.recreateDisposableWorkerGroupDir === true &&
      before.uid === expect.uid &&
      before.gid === recoverGid &&
      recoverGid !== expect.gid // nothing to recover if the "wrong" gid already equals the expected one
    ) {
      // The inode we validated under O_NOFOLLOW on the held handle.
      const beforeDev = before.dev;
      const beforeIno = before.ino;
      // Atomically move the pre-existing dir OUT of the live path. This sibling lives in the advice
      // parent's own directory (sdkHomeRoot/agent-home), which under supported uid-split is
      // worker:runner 3775 — runner-group-writable — so it is only a TRANSIENT holding spot, NEVER
      // where we recursively remove (issue #1495 CodeRabbit CWE-367: a concurrent runner could
      // rename that path between a check and fs.rm's recursive walk).
      const tombstone = `${dir}.uzi-tomb-${randomUUID()}`;
      await fs.rename(dir, tombstone); // atomic same-filesystem move
      // Recreate the live path fresh through the strict create path. The live path is now correct
      // regardless of the tombstone's fate; the disposal below is best-effort and never throws.
      await handle.close();
      await fs.mkdir(dir, { mode: 0o3770 });
      created = true;
      handle = await fs.open(dir, FS.O_RDONLY | FS.O_DIRECTORY | FS.O_NOFOLLOW);
      before = await handle.stat();
      if (!before.isDirectory()) {
        throw new TrustedExecutionRefusal("Codex shared data directory has an unexpected owner or group");
      }
      // Dispose of the transient tombstone SAFELY: relocate it under a worker-only-parented, 0700
      // quarantine beneath <dataDir> and recursively remove only that private subtree. If the
      // quarantine cannot be made/validated or the move hits EXDEV, the tombstone is RETAINED beside
      // the live path (out of the live path, in the runner-writable parent) and never recursively
      // removed; on a post-move inode mismatch the moved content stays in the private quarantine and
      // is not removed. GUARANTEE: pre-existing content is never adopted or unsafely removed, and
      // the live path is always fresh worker:runner 3770.
      await disposeCodexRecoveryTombstone(tombstone, dir, expect.uid, beforeDev, beforeIno);
    }

    // Create-only group repair (PRD #58 non-root / hosted k8s start): under a setgid
    // agent-home group-owned by `worker` (fsGroup:10001 on the PVC), a freshly-created dir
    // inherits gid `worker`. The worker OWNS it and is a supplementary member of `runner`,
    // so it may chgrp the group to RUNNER_UID while preserving the owner. Repair ONLY a dir
    // this call just created AND verified worker-owned; NEVER an EEXISTing one (retain the
    // deliberate check-don't-repair security stance — an existing mismatch still throws).
    // After a recovery above `created` is true for the freshly-recreated dir, so this chgrps
    // it to worker:runner.
    if (created && before.uid === expect.uid && before.gid !== expect.gid) {
      await handle.chown(expect.uid, expect.gid);
    }
    const owned = await handle.stat();
    if (owned.uid !== expect.uid || owned.gid !== expect.gid) {
      throw new TrustedExecutionRefusal("Codex shared data directory has an unexpected owner or group");
    }
    // PRD #1493 M3 (D7): enforce 3770 — sticky PLUS setgid — for EVERY caller (per-run
    // HOME, codex-data, and the two disposable advice parents). The sticky bit makes a
    // runner-group-writable parent unlink/rename-safe: uid 10003 (runner-cmd, a `runner`
    // group member) cannot rename, unlink or replace an active provider root it does not
    // own — including codex-session-store under the per-run HOME — through the group-writable
    // parent, even without Landlock. chmod is what actually sets the special bits (mkdir's
    // mode is umask/POSIX-unspecified for setgid+sticky), and it re-applies them after the
    // create-only chown above (a non-root chown clears setgid).
    await handle.chmod(0o3770);
    const after = await handle.stat();
    if ((after.mode & 0o7777) !== 0o3770) {
      throw new TrustedExecutionRefusal("Codex shared data directory has an unexpected mode");
    }
  } finally {
    await handle.close();
  }
}

/** Safely dispose of a recovery tombstone (issue #1495 CodeRabbit TOCTOU/CWE-367). The tombstone
 *  sits beside the live advice parent, whose directory is runner-group-writable under supported
 *  uid-split (worker:runner 3775), so it must NOT be recursively removed in place — a concurrent
 *  runner could swap that path between a check and the recursive walk, and entry removal/rename
 *  depends on the PARENT's permissions, so a 0700 dir *under* agent-home would still be swappable.
 *  Instead relocate the tombstone into a freshly-created, validated 0700 quarantine rooted at
 *  <dataDir> (the parent of sdkHomeRoot). The invariant that matters is that <dataDir> is NOT
 *  writable by a non-worker (runner), so it cannot swap the quarantine's entries; we do not rely on
 *  a specific owner/mode there. Re-verify the moved inode is the exact one validated, then remove
 *  ONLY that private subtree. Best-effort and never throws (the live path is already correct). On a
 *  pre-move failure (the quarantine cannot be created/validated, or the move hits EXDEV) the
 *  tombstone is RETAINED beside the live path, outside it, and never recursively removed in the
 *  runner-writable parent; on a post-move inode mismatch (a swapped path) the moved content is left
 *  in the private quarantine and not removed. `workerUid` is the worker identity (expect.uid; a test
 *  seam mirrors it so a portable test drives this under any uid). */
async function disposeCodexRecoveryTombstone(
  tombstone: string,
  liveDir: string,
  workerUid: number,
  expectDev: number,
  expectIno: number,
): Promise<void> {
  try {
    // The recovery opt-in is used only for the two fixed advice parents, <dataDir>/agent-home/<name>,
    // so the grandparent of the live path is <dataDir>, the worker-only root.
    const dataRoot = path.dirname(path.dirname(liveDir));
    const quarantine = path.join(dataRoot, `.uzi-quarantine-${randomUUID()}`);
    await fs.mkdir(quarantine, { mode: 0o700 });
    await fs.chmod(quarantine, 0o700); // force 0700 regardless of umask before validating
    const qHandle = await fs.open(quarantine, FS.O_RDONLY | FS.O_DIRECTORY | FS.O_NOFOLLOW);
    try {
      const qs = await qHandle.stat();
      if (!qs.isDirectory() || qs.uid !== workerUid || (qs.mode & 0o777) !== 0o700) {
        return; // not a safe quarantine → leave the tombstone quarantined where it is.
      }
    } finally {
      await qHandle.close();
    }
    const child = path.join(quarantine, "tomb");
    try {
      await fs.rename(tombstone, child); // same-filesystem atomic move; EXDEV → catch
    } catch {
      // Never copy across filesystems, never recursively remove in the runner-writable parent.
      await fs.rmdir(quarantine).catch(() => undefined); // remove the (empty) quarantine only
      return;
    }
    // Re-verify the moved inode is the exact one we validated: a swap of the transient tombstone
    // path must never be recursively removed. On mismatch, leave it under the private 0700 dir.
    const vh = await fs.open(child, FS.O_RDONLY | FS.O_DIRECTORY | FS.O_NOFOLLOW);
    let verified = false;
    try {
      const moved = await vh.stat();
      verified = moved.dev === expectDev && moved.ino === expectIno;
    } finally {
      await vh.close();
    }
    if (!verified) return; // swapped content → leave quarantined under the worker-only 0700 dir.
    // Verified disposable content, in a subtree whose parent (<dataDir>) is not runner-writable.
    await fs.rm(quarantine, { recursive: true, force: true });
  } catch {
    // Best-effort: any unexpected failure leaves the content quarantined; the live path is correct.
  }
}

export async function prepareCodexRunHome(homeRoot: string): Promise<void> {
  if (!path.isAbsolute(homeRoot) || path.resolve(homeRoot) !== homeRoot || homeRoot === path.parse(homeRoot).root) {
    throw new TrustedExecutionRefusal("Codex run HOME must be a canonical absolute non-root path");
  }
  if (process.getuid?.() !== WORKER_UID) {
    throw new TrustedExecutionRefusal("Codex run HOME must be prepared by the worker identity");
  }
  await ensureCodexSharedDirectory(homeRoot);
  await ensureCodexSharedDirectory(path.join(homeRoot, "codex-data"));
}

/** The requested skill name from a `Skill` callback's args (`skill` or `name`), else
 *  undefined. Mirrors the broker's own skill-name extraction (firstStrField). */
function firstSkillName(args: unknown): string | undefined {
  if (args === null || typeof args !== "object" || Array.isArray(args)) return undefined;
  const record = args as Record<string, unknown>;
  for (const key of ["skill", "name"]) {
    const v = record[key];
    if (typeof v === "string" && v.length > 0) return v;
  }
  return undefined;
}

// ─── Injectable seams (production defaults; tests inject fakes) ──────────────────
export interface CodexExecutorDeps {
  /** Monotonic clock for relative deadlines; absolute predicates still use Date.now. */
  readonly timeoutNow?: () => number;
  /** Deadline override for a human revision waiting to dispatch a root turn. */
  readonly ownerRevisionAdmissionMs?: number;
  /** Initial release budget; defaults to six attempts and a 2000ms base (8000ms cap). */
  readonly initialCredentialAttempts?: number;
  readonly initialCredentialBaseDelayMs?: number;
  readonly installDeps?: typeof installJsDeps;
  /** Fixed canonical installer request and native lifecycle; no generic spawn authority. */
  readonly launchCodexInstallerRootForTest?: typeof launchCodexInstallerRoot;
  readonly launchCodexProvisionRootForTest?: typeof launchCodexProvisionRoot;
  /** Adapts the real M3a launcher for a PROVIDER root; a test injects a fake returning a
   *  scripted in-memory transport (NO real Codex). Receives the harness's launch spec AND the
   *  immutable app-server auth mode; the credential NO LONGER rides into the launcher env — it
   *  flows over the app-server login RPC (the harness's auth session), so the launcher emits the
   *  production config and injects no provider credential var. */
  readonly launchProviderRoot?: (spec: CodexLaunchRootSpec, authMode: CodexAppServerAuthMode) => Promise<CodexLaunchRootResult>;
  /** M3b packaged-proof seam. It preserves the real launcher and account/login/start,
   * selecting only a validated in-container HTTP loopback provider with WebSockets off.
   * Production leaves this absent and keeps pinned Codex's built-in provider. */
  readonly appServerAuthOpenAIBaseUrlForTest?: string;
  /** Test seam replacing the real launcher inside the DEFAULT provider launch path (when
   * `launchProviderRoot` is absent), so a test can observe the deps the run lane hands it. */
  readonly launchCodexRootForTest?: typeof launchCodexRoot;
  /** issue #1783 (R0): reads a launched supervisor pid's start time when it is recorded as a root
   *  (default procfs); a test whose fake launcher returns a fake pid injects it. */
  readonly rootStartTime?: StartTimeReader;
  /** Test-only high-level command seam. Production leaves this absent and uses
   * the registered supervisor-root implementation. */
  readonly spawnCommand?: SpawnCommandSeam;
  /** Test-only fileop client factory, invoked only after a command supervisor
   * root has been reserved, launched and registered. */
  readonly wireFileop?: (process: { stdin: Writable | null; stdout: Readable | null }) => FileopHelperHandle;
  /** Low-level supervised effect launcher. Production uses the M3a supervisor;
   * tests inject in-memory streams while retaining registry ownership. */
  readonly launchEffectRoot?: (spec: CodexEffectLaunchSpec, deadlineMs?: number) => Promise<CodexRootHandle>;
  /** The boundary-action spawn seam for the safety facade (m4 wires the real supervisor
   *  root). Never invoked in m3 (no runner sink is routed through `withBoundary` yet). */
  readonly spawnBoundaryRoot?: SpawnRootSeam;
  /** The credential-free session store (default: the real {@link CodexSessionStore}).
   *  `persist` is used before every provider-root reap and at terminal to capture the
   *  live session subset; `remove` is NO LONGER called by the executor (the runner's
   *  runHome lifecycle owns store removal — preserve on park, remove on terminal). */
  readonly sessionStore?: Pick<typeof CodexSessionStore, "adopt" | "inspect" | "remove" | "persist"> & Partial<Pick<typeof CodexSessionStore, "inspectSession">>;
  /** The shared tool-provisioning step (PRD #18). Production uses the real
   *  {@link provisionRunTools}; a unit test injects a stub so no real devbox/nix install
   *  runs. The resolved `toolEnv` is folded into the credential-free command env
   *  (bounded by PROVISION_ENV_ALLOWLIST; the boundary literals are protected). */
  readonly provisionRunTools?: typeof provisionRunTools;
  readonly idleMs?: number;
  readonly wallMs?: number;
  /** Issue #1866 M2: the run-start environment probe's bound; defaults to
   *  CODEX_ENV_PROBE_TIMEOUT_MS. Tests lower it to drive the timeout path fast. */
  readonly envProbeTimeoutMs?: number;
  /** PRD #3247 M2: the Codex `model/list` catalog probe's bound; defaults to
   *  CODEX_CATALOG_PROBE_TIMEOUT_MS. Tests lower it to drive the timeout path fast. */
  readonly catalogProbeTimeoutMs?: number;
  /** Issue #1600: the refused-park race allowance; defaults to REDRIVE_RACE_ALLOWANCE_MS. */
  readonly redriveAllowanceMs?: number;
  /** Issue #2099: in-process same-thread retries of a transient provider failure before the
   *  run parks via TransientRecoveryError; defaults to TRANSIENT_RETRY_MAX. 0 parks at once. */
  readonly transientRetryMax?: number;
  /** Issue #2099: base backoff between those retries, multiplied by the attempt number;
   *  defaults to TRANSIENT_BACKOFF_BASE_MS. Tests inject a tiny value. */
  readonly transientBackoffBaseMs?: number;
  readonly boundaryDeadlineMs?: number;
  readonly childTurnDeadlineMs?: number;
  /** Base TMPDIR exposed to an injected high-level command seam. The production
   * supervised path replaces it with a random per-root directory allowlisted by
   * the Landlock wrapper. */
  readonly commandTmpdir?: string;
  /** PRD #1171 m4 (F1): the runner OWNS the terminal registry teardown. When true, `run()`'s
   *  finally does NOT quiesce/reap/dispose the registry — its post-run durability sinks
   *  (park/shutdown/finalize) reap the provider root through `withBoundary`, and the runner's
   *  `executeClaim` finally calls `safety.dispose` once every sink has settled — so the
   *  registry must stay ALIVE across `run()`. When false/absent (a STANDALONE executor with no
   *  runner sink), `run()`'s finally is the sole teardown and reaps+disposes the registry
   *  itself (the backstop). The runner (main.ts) sets it true. */
  readonly deferRegistryTeardown?: boolean;
  /** Issue #1598: start the run's command cache holder. Production uses
   *  {@link startCommandCacheHolder} when the uid split is active and holds no cache
   *  otherwise; a test injects a fake (which applies regardless of the split). A rejection
   *  means the run proceeds WITHOUT cache variables. */
  readonly startCacheHolder?: (token: string, opts?: { onSpawned?(settlement: Promise<CacheCleanupResult>): void }) => Promise<CommandCacheHolder>;
  /** Issue #1598: remove a cache whose holder died mid-run (production:
   *  {@link removeCommandCache}), waiting at most `timeoutMs`. Called only when every root
   *  that used it drained. */
  readonly removeCommandCache?: (token: string, timeoutMs: number) => Promise<CacheCleanupResult>;
  /** Issue #1598: the bound on the holder's release answer (default 30 s). */
  readonly cacheReleaseTimeoutMs?: number;
  /** Issue #1598: the bound on a `--remove-cache` answer (default 2 minutes). */
  readonly cacheRemoveTimeoutMs?: number;
  /** Issue #3675: rotate the run's command cache once a measurement reaches this many bytes
   *  (production: UZI_CODEX_COMMAND_CACHE_RUN_BYTES). Absent or 0 disables measurement and
   *  rotation; no command is ever refused for cache size. */
  readonly commandCacheRunBytes?: number;
  /** Provider first-response allowance per owned root (default 120 s). Internal test seam:
   *  no env, claim or provider configuration reaches it. */
  readonly providerFirstResponseMs?: number;
  /** Issue #3675: measure one run's cache (production: {@link measureCommandCache}). */
  readonly measureCommandCache?: (token: string, signal: AbortSignal) => Promise<CacheMeasureResult>;
  /** Issue #3675: the minimum spacing between two measurements of one cache (default 30 s). */
  readonly cacheMeasureMinIntervalMs?: number;
}

export interface CodexExecutorOptions {
  readonly codexExtraCa?: import("./extra-ca.js").ValidatedExtraCa;
  readonly capturedMemory?: CapturedMemoryContext;
  /** Advisory seams; the default runner uses the shared provisioning HOME and advice factory. */
  readonly summaryRunner?: Pick<SummaryRunner, "generateIntentSummary" | "generatePlanSummary">;
  /** Abort join bound, default 3000 ms; capture additionally caps it to its remaining deadline. */
  readonly summarySettleMs?: number;
  readonly codexAdviceHarnessFactory?: CodexAdviceHarnessFactory;
  /** Legacy construction input; credentials are always derived from the captured binding. */
  readonly summaryClaimCodex?: unknown;
  readonly binding: CodexExecutionAuthority;
  readonly client: WorkerClient;
  readonly provider: CodexProviderConfig;
  /** Startup-resolved Docker capability shared with the worker. */
  readonly dockerWiring?: DockerWiring;
  /** The SHARED worker-lifetime provisioning HOME (PRD #42 Decision 5), deliberately
   *  distinct from the per-run `homeRoot`: the nix/devbox provisioning subprocess sets
   *  HOME to this, so keeping it worker-lifetime (not per-run) stops the nix profile /
   *  devbox warm-start state from fragmenting per run. Defaults to the per-run `homeRoot`
   *  when omitted, reproducing today's exact paths for callers/tests that don't split them
   *  (parity with SdkExecutor). */
  readonly provisionHomeDir?: string;
  /** The SHARED worker-lifetime provisioning ROOT (PRD #42 Decision 5) under which the
   *  per-run provisioning dir (`provisionRoot/<runId>`) lives, again distinct from the
   *  per-run `homeRoot`. Defaults to `path.dirname(provisionHomeDir)/provision` when
   *  omitted (parity with SdkExecutor). */
  readonly provisionRoot?: string;
  /** issue #3644: the per-attempt provision directory name under `provisionRoot` (`<runId>.g<N>` for a restore's successor);
   *  absent = `<runId>`. */
  readonly dirKey?: string;
  /**
   * PRD #1493 M3: the command-sandbox enforcement mode this worker was configured
   * with (`config.codexCommandSandbox`). Threaded into `commandSandboxArgv` as the
   * `--mode` token the Go sandbox reads. It comes ONLY from the worker Config, never
   * from run/repo/model input; omitted defaults to `required` (fail-closed), so a
   * caller/test that does not set it keeps Landlock. The worker always sets it from
   * Config, whose default is `off`.
   */
  readonly commandSandbox?: CommandSandboxMode;
  /**
   * PRD #1493 M3: true when this worker is advertising Codex DEGRADED (mode off, or
   * best-effort on a Landlock-less kernel, so commands run without filesystem confinement). When set,
   * `run()` writes ONE line into the run's feed at startup (never a per-command
   * model-visible warning). Absent/false is the normal (confined or required) case.
   */
  readonly commandSandboxDegraded?: boolean;
  /**
   * Issue #1761: the worker-credential paths the command screen denies on top of the
   * built-in `/run/secrets/` prefix (guardrails.workerSecretDenyPaths of the configured
   * UZI_WORKER_TOKEN_FILE: the file and, when relocated, its Secret directory). Without
   * it a Codex run on a worker whose join-token Secret mounts away from /run/secrets
   * would screen only codex-data/. Absent keeps today's set.
   */
  readonly workerSecretPaths?: readonly string[];
}

// ─── The per-epoch provider bundle + shared executor-claim context (m4) ─────────
/** Credential identity is fixed across provider-root recreations, never rebound in place. */
export function createCodexEpochAuthority<T extends CodexExecutionAuthority>(input: T, metadata: { capabilityEpoch?: number; ordinal: number } = { ordinal: 0 }) {
  const binding: CodexExecutionAuthority = input.authMode === "provider"
    ? createCodexProviderExecutionAuthority(input.providerBinding) : Object.freeze({ ...input } as CodexBinding);
  const providerClaim = binding.authMode === "provider" ? binding.providerBinding : undefined;
  const claim: Readonly<ClaimCodexSecrets> | undefined = binding.authMode === "provider" ? undefined : Object.freeze({
    auth_mode: binding.authMode, access_token: binding.accessToken, capability: binding.capability,
    ...(binding.authMode === "subscription" ? {
      generation: binding.generation, chatgpt_account_id: binding.chatgptAccountId,
      chatgpt_plan_type: null,
    } : {}),
  } as ClaimCodexSecrets);
  const committedGeneration: CodexCommittedGenerationCell = {
    value: binding.authMode === "subscription" ? binding.generation : undefined,
  };
  let retired = false;
  return Object.freeze({
    binding: binding as T, claim, providerClaim, committedGeneration, capabilityEpoch: metadata.capabilityEpoch, ordinal: metadata.ordinal,
    isCurrent: (): boolean => !retired,
    assertCurrent: (): void => {
      if (retired) throw new TrustedExecutionRefusal("codex credential authority retired");
    },
    retire: (): void => { retired = true; },
  });
}

type CodexEpochAuthority = ReturnType<typeof createCodexEpochAuthority>;

/**
 * PRD #1171 m4: state shared by every provider epoch inside ONE executor claim leg. Closed over
 * once in `run()` and passed to every {@link CodexExecutor.startProviderEpoch} so a recreated epoch reuses
 * (never rebuilds) the released-token set, the committed-generation cell, the tool-handler map, the
 * reconcile + eviction closures, provisioning-derived command env, the effect launcher and the
 * boundary seams. Only the per-epoch registry/safety/harness/effect-roots + a fresh credential +
 * an owned HOME are minted anew per epoch.
 */
interface EpochSharedContext {
  readonly authority: CodexEpochAuthority;
  readonly repoInstructions?: string;
  readonly provider: CodexProviderConfig;
  readonly worktreePath: string;
  readonly storeDir: string;
  readonly homeRoot: string;
  readonly boundaryDeadlineMs: number;
  readonly childTurnDeadlineMs: number;
  readonly commandEnv: NodeJS.ProcessEnv;
  /** PRD #1493 M3: the worker-configured command-sandbox mode, threaded into every
   *  epoch's command + fileop effect argv (`commandSandboxArgv`'s `--mode` token). */
  readonly commandSandbox: CommandSandboxMode;
  readonly screenPolicy: ScreenPolicy;
  readonly toolHandlers: ReadonlyMap<string, ToolHandler>;
  readonly registerToken: (token: string) => void;
  /** Issue #1583: scrubs a projected tool input/output string BEFORE it is bounded, of every
   *  runtime-released Codex token (the live `releasedTokens` set, read per call; the batcher's
   *  redactor never sees these) AND of the claim secrets (`ctx.redactText`), so neither can leave
   *  an unredacted prefix straddling the bound's cut. */
  readonly scrubProjected: (s: string) => string;
  /** Issue #1789: the run-scoped vault-lock latch the run-lane refresh bridge reports into. */
  readonly vaultLock: CodexVaultLockState;
  readonly launchEffectRoot: (spec: CodexEffectLaunchSpec, deadlineMs?: number) => Promise<CodexRootHandle>;
  readonly spawnBoundaryRoot: SpawnRootSeam;
  readonly boundaryProcessSpawner: SpawnBoundaryProcessSeam;
  readonly reconcile: ReconcileBeforeBoundary;
  readonly settleDepsInstall: () => Promise<void>;
  /** The FINAL epoch's safety.dispose hook: evicts the post-run sink tokens, then settles
   *  the run's command cache (issue #1598) within the dispose's absolute deadline
   *  (`deadlineAt`, epoch ms) when one is known. Refuses unproven installer cleanup. */
  readonly onTerminalDispose: (deadlineAt?: number) => Promise<void>;
  /** Issue #1598: the run's held command cache, or undefined when none is held. */
  readonly commandCache: RunCommandCache | undefined;
  /** PRD #1332 C4a / CodeRabbit 4004800880: one accountant for this executor claim leg, shared
   *  across provider-epoch recreation. A later worker claim constructs a new executor/accountant and
   *  emits a new init lineage, so its resumed-thread delta is summed rather than GREATEST-folded into
   *  this leg. */
  readonly accountant: CodexUsageAccountant;
  readonly phaseTransition: CodexPhaseTransitionCell;
  /** Issue #1764: the run's lifecycle signal for epoch startup (the fresh credential release).
   *  It follows ctx.signal for a genuine cancel/shutdown only: a PauseNowSignal abort spends the
   *  shared signal permanently; after proven cleanup, a declined/refused pause can need a fresh epoch. */
  readonly lifecycleSignal: AbortSignal;
  /** The run's RESOLVED agent selection (issue #1718), set once by run() before the implement
   *  loop and read per request by buildRunRequest. A run-local cell (not an executor field) so it
   *  cannot outlive run(); undefined during the plan phase, which never reads it. */
  readonly selection: { current: AgentSelection | undefined };
}

/**
 * PRD #1171 m4: ONE fresh provider epoch — its own {@link ExecutionRegistry} (a distinct
 * local-execution epoch), safety facade, provider {@link CodexHarness}, fileop/command effect
 * roots, and a per-epoch owned HOME (`codexHome`) that adopts the credential-free session subset
 * from the shared store. `run()` holds the CURRENT epoch and hot-swaps `this.safety` to it so the
 * runner's durability sinks always reap the LIVE provider root; a cooperative-checkpoint reap and
 * plan approval REPLACE it with a fresh epoch via {@link CodexExecutor.startProviderEpoch}.
 */
interface ProviderEpoch {
  readonly registry: ExecutionRegistry;
  readonly safety: CodexExecutionSafety;
  readonly harness: CodexHarness;
  readonly fileopHandle: FileopHelperHandle;
  readonly spawnCommand: SpawnCommandSeam;
  readonly fileop: FileopClient;
  readonly codexHome: string;
  /** The session id a fresh provider root resumes (the prior epoch's latest thread, or the
   *  incoming `ctx.sessionId` for a cross-worker resume; undefined ⇒ start a fresh session). */
  readonly resumeSessionId: string | undefined;
  readonly buildPhaseBroker: (phase: "plan" | "implement", signal?: AbortSignal) => CodexCallbackBroker;
  /** Persist THIS epoch's credential-free session subset into the shared store (best-effort). */
  persistSession(): Promise<void>;
  /** Strict copy errors propagate; an unlaunched epoch leaves the saved generation untouched. */
  persistUsableSession(): Promise<void>;
  /** Full teardown of an ABANDONED epoch on recreation (quiesce + reap + disposeTools the
   *  registry, WITHOUT the token-eviction hook, then close the harness/fileop). */
  dispose(): Promise<void>;
}

// ─── The production CodexExecutor ───────────────────────────────────────────────
/**
 * Issue #1600: the run-wide wall-clock budget, sdk-executor's model. `remainingMs` is armed at each
 * turn start and debited by the turn's elapsed time at its end, so plan, revision and implement
 * turns and refused-park re-drives all draw from one budget, paused between turns (the approval
 * gate included). `maxServedMs` is the high-water mark of the served total wall: a larger served
 * value lifts `remainingMs` by the delta, a smaller or equal one never shortens it.
 */
interface RunWall {
  /** Human revision turns leave the local run budget intact. */
  exempt?: boolean;
  checkRevisionRecovery?: () => void;
  remainingMs: number;
  maxServedMs: number;
  /** The claim-time wall: the refused-park fallback when the server sent no budget. */
  readonly claimMs: number;
}

/** Issue #1600: lift the run-wide wall to a served total, upward only (sdk-executor's re-arm). */
function liftWall(wall: RunWall, servedSeconds: number | undefined): void {
  if (typeof servedSeconds !== "number") return;
  const servedMs = servedSeconds * 1000;
  if (servedMs > wall.maxServedMs) {
    wall.remainingMs += servedMs - wall.maxServedMs;
    wall.maxServedMs = servedMs;
  }
}

/**
 * Issue #1600: re-arm the run-wide wall after a REFUSED wall park. A refusal means the server's
 * deadline has not passed. With the refusal's budget, the server's own remaining time (total - used,
 * both server-derived, so no cross-host clock comparison) becomes the wall, never more, plus at
 * least `allowanceMs` for whole-second rounding and the deadline race. The served total still moves
 * the high-water mark so a later reportIteration does not lift by the same extension twice. Without
 * a server budget (an older server) fall back to one claim-time wall, the pre-#1600 re-arm.
 */
function refreshWallAfterRefusal(
  wall: RunWall,
  refresh: WallParkRefresh | undefined,
  allowanceMs: number,
): void {
  liftWall(wall, refresh?.totalSeconds);
  if (refresh?.totalSeconds !== undefined && refresh.usedSeconds !== undefined) {
    wall.remainingMs = Math.max((refresh.totalSeconds - refresh.usedSeconds) * 1000, allowanceMs);
  } else {
    wall.remainingMs = Math.max(wall.remainingMs, wall.claimMs);
  }
}

/** Issue #1864: the bound on a delegated child's `turn/interrupt`. The delegation awaits that
 *  interrupt before its root `spawn_agent` reservation settles, and the next boundary's quiesce
 *  waits for that reservation under its own deadline, so the interrupt must finish well inside
 *  it: a quarter of the boundary budget, at most 5 s, at least 1 ms. */
function childInterruptDeadlineMs(boundaryDeadlineMs: number): number {
  return Math.min(5_000, Math.max(1, Math.floor(boundaryDeadlineMs / 4)));
}

export class CodexExecutor implements Executor {
  readonly resumesAtGate = true;
  private readonly lifetime = new ExecutorLifetime();

  /** The lifetime's incarnation; a source-use admission binds it (see Executor.executorIncarnation). */
  get executorIncarnation(): string { return this.lifetime.executorIncarnation; }

  /**
   * Irreversibly close this executor's admission and, only when every owned producer, observer and
   * cleanup tail has actually settled with its original successful disposal facts, issue an opaque
   * seal bound to `sourceUse`. Call it after the last executor-dependent sink/source tail and safety
   * disposal, never while holding a safety, journal or bare lock. It never joins run()/execute() or
   * the runner's execution-tail release (those own this call's caller), and never fails or retries
   * a completed run: any uncertainty yields `{ kind: "unproven" }` and the executor stays closed.
   * The runner's publishFlightSource awaits it with no bound (see HeldRunCommandCache.observeCleanup).
   *
   * Under deferRegistryTeardown the final epoch's registry stays in the outstanding set until the
   * runner's terminal safety.dispose; the seal then accepts it only through deferredFinalProven,
   * evaluated both before and after the joins (so a poison during the joins leaves it unproven).
   * That predicate is one guard; ExecutorLifetime's own inventory check (proven()) also rejects a
   * revoked disposal. The set is never edited to earn the seal: only after the lifetime has
   * resolved "sealed" (past its post-join eligibility re-check) is that one registry retired from
   * the bookkeeping, and only while the predicate still holds. The result object is returned
   * unchanged so a repeat call still yields the identical cached result.
   */
  sealLifetime(sourceUse: object): Promise<ExecutorSealResult> {
    const wasRunning = this.runActive;
    return this.lifetime.seal(sourceUse, async () => {
      // Admission is already closed. Abort only what cannot be waiting on a live run.
      if (!wasRunning) {
        this.summaryLifecycleClosed = true;
        this.provisionAbort?.abort();
        this.depsInstall?.abort.abort();
      }
      await this.closeAndSettlePlanSummary();
      // Join the actual setup operations (not the capture queue they must never queue behind).
      await Promise.allSettled(this.epochSetups.keys());
      await Promise.allSettled([
        ...this.planFlights, ...this.retiredIntentFlights,
        ...(this.intentFlight ? [this.intentFlight] : []),
      ].map(flight => flight.done));
    }, () => !this.runActive && this.captureOwners === 0 &&
      (this.unverifiedEpochRegistries.size === 0 || this.deferredFinalProven()))
      .then(result => {
        const final = this.deferredFinal;
        if (result.kind === "sealed" && final && this.deferredFinalProven()) {
          this.unverifiedEpochRegistries.delete(final.registry);
        }
        return result;
      });
  }

  /**
   * The progress observers discard `reportProgress` (fire and forget). The executor owns that tail:
   * the derived context refuses after closure and the actual push promise is joined by a seal. Only
   * reportProgress is overridden; every other property reads through to the runner's context.
   */
  private ownedProgressContext(ctx: RunContext): RunContext {
    const push = ctx.reportProgress;
    if (!push) return ctx;
    return Object.create(ctx, {
      reportProgress: {
        enumerable: true,
        value: (progress: MilestoneProgress, frozen?: readonly Milestone[]): Promise<void> =>
          this.lifetime.admit(async () => { await push.call(ctx, progress, frozen); }),
      },
    }) as RunContext;
  }

  /**
   * Raw auth refresh is a lifetime producer. The pinned auth owner retains and re-invokes its bridge
   * after cancellation, so the bridge itself refuses once the lifetime is closed, before any
   * credential work, and the actual refresh is joined by a seal when it was admitted earlier.
   */
  private lifetimeBoundRefreshBridge(bridge: CodexSubscriptionRefreshBridge): CodexSubscriptionRefreshBridge {
    return { refresh: request => this.lifetime.admit(() => bridge.refresh(request)) };
  }

  acceptsLifetimeSeal(seal: unknown, sourceUse: object): seal is ExecutorTerminalSeal {
    return this.lifetime.accepts(seal, sourceUse);
  }

  /** M3/M4 (PRD #1171): the Codex outer safety facade, POPULATED at the top of `run()` (before
   *  any model work) with the per-sink auth-mode reconcile closure. The runner's durability
   *  sinks route through it (m4). Absent means Claude/stub — this executor always sets it, so
   *  the runner never takes the legacy killAgentTree branch for a Codex run. This class
   *  deliberately does NOT implement `killAgentTree`. */
  safety?: CodexExecutionSafety;
  /** issue #1769: set at construction (unlike `safety`), so the runner seeds a self-contained
   *  clone the Codex command sandbox can read without the worker bare. */
  readonly sandboxesCommands = true;

  /**
   * Issue #1766: the harness-agnostic entry the runner uses to settle the CURRENT epoch for a
   * credential-free capture after a vault-locked deferral. Delegates to the live facade's
   * {@link CodexExecutionSafetyImpl.settleForCredentialFreeCapture} (serialized behind its
   * boundary queue; it poisons and drains the registry, never reconciles or mints a permit).
   * A facade of any other shape fails closed as `incomplete`.
   *
   * With no Codex safety yet (no epoch was ever handed to `this.safety`) it answers
   * `observed_empty` ONLY when no epoch registry that could hold work is outstanding: none was
   * ever created, or every one created was a half-built epoch whose teardown was verified
   * clean. A registry still being built, or one whose half-built teardown failed, answers
   * `incomplete` rather than trusting an unobserved drain.
   */
  async settleForCredentialFreeCapture(deadlineMs: number, purpose: "capture" | "cancel" = "capture"): Promise<CredentialFreeCaptureSettlement> {
    this.lifetime.assertOpen();
    const deadlineAt = Date.now() + Math.max(0, deadlineMs);
    const budget = MaintenanceBudget.current();
    const remaining = budget?.cap(deadlineMs) ?? (() => Math.max(0, deadlineAt - Date.now()));
    const expired = (): boolean => remaining() <= 0;
    const timeout = (): CredentialFreeCaptureSettlement => ({ kind: "incomplete", errors: [{ category: "timeout", message: "codex capture settle expired" }] });
    this.summaryLifecycleClosed = true;
    if (!this.summaryRunActive) this.summaryCapturedBeforeStart = true;
    this.provisionDeadline?.(Date.now() + remaining());
    this.provisionAbort?.abort();
    await this.closeAndSettlePlanSummary(remaining());
    if (purpose === "cancel") {
      // Owner cancellation spends one deadline independently of the spent lifecycle signal.
      // Close admission and drain before joining the installer, then observe the drain again:
      // setup/installer completion may have registered work during the join.
      this.depsInstall?.abort.abort();
      if (expired()) return timeout();
      const safety = this.safety;
      if (safety !== undefined && !(safety instanceof CodexExecutionSafetyImpl)) {
        return { kind: "incomplete", errors: [{ category: "protocol", message: "codex cancel settle: unsupported safety facade" }] };
      }
      const first = safety instanceof CodexExecutionSafetyImpl
        ? await safety.settleForCredentialFreeCapture(remaining())
        : undefined;
      if (expired()) return first?.kind === "incomplete" ? first : timeout();
      const joined = await this.settleDepsInstall(deadlineAt, budget?.signal, this.depsInstall, remaining);
      if (!joined) {
        return { kind: "incomplete", errors: [{ category: "timeout", message: "codex dependency install did not settle before cancel" }] };
      }
      if (first?.kind === "incomplete") return first;
      if (expired()) {
        return { kind: "incomplete", errors: [{ category: "timeout", message: "codex cancel settle expired" }] };
      }
      const current = this.safety;
      if (current !== undefined && !(current instanceof CodexExecutionSafetyImpl)) {
        return { kind: "incomplete", errors: [{ category: "protocol", message: "codex cancel settle: unsupported safety facade" }] };
      }
      const currentProof = current instanceof CodexExecutionSafetyImpl
        ? await current.settleForCredentialFreeCapture(remaining())
        : undefined;
      if (expired()) return currentProof?.kind === "incomplete" ? currentProof : timeout();
      // One bounded settle per known registry, all sharing the absolute cancel deadline.
      // While time remains, a failed sibling does not skip others; cleared tables refuse proof.
      const outstanding = [...this.unverifiedEpochRegistries];
      const proofs = await Promise.all(outstanding.map(async registry => {
        if (expired()) return timeout();
        if (!(registry instanceof ExecutionRegistry)) {
          return { kind: "incomplete" as const, errors: [{ category: "protocol" as const, message: "codex cancel settle: unsupported epoch registry" }] };
        }
        try {
          return await registry.settleForCapture(remaining());
        } catch {
          return { kind: "incomplete" as const, errors: [{ category: "protocol" as const, message: "codex cancel settle: epoch registry drain failed" }] };
        }
      }));
      if (currentProof?.kind === "incomplete") return currentProof;
      const incomplete = proofs.find(proof => proof.kind === "incomplete");
      if (incomplete) return incomplete;
      if (expired()) return timeout();
      if ([...this.unverifiedEpochRegistries].some(registry => !outstanding.includes(registry))) {
        return { kind: "incomplete", errors: [{ category: "protocol", message: "codex cancel settle: epoch registry created during drain" }] };
      }
      return { kind: "observed_empty" };
    }
    this.depsInstall?.abort.abort();
    if (expired()) return timeout();
    const installSignal = budget ? (this.depsInstall?.cancellation ? AbortSignal.any([budget.signal, this.depsInstall.cancellation]) : budget.signal) : this.depsInstall?.cancellation;
    if (!await this.settleDepsInstall(deadlineAt, installSignal, this.depsInstall, remaining)) {
      return { kind: "incomplete", errors: [{ category: "protocol", message: "codex dependency install did not settle before capture" }] };
    }
    if (expired()) return timeout();
    const safety = this.safety;
    if (safety === undefined) {
      const outstanding = this.unverifiedEpochRegistries.size;
      if (outstanding === 0) return { kind: "observed_empty" };
      return {
        kind: "incomplete",
        errors: [{
          category: "protocol",
          message: `codex capture settle: ${outstanding} epoch registry(ies) created without a live safety facade or a clean teardown`,
        }],
      };
    }
    for (const registry of this.unverifiedEpochRegistries) {
      if (this.ownedSummaryRegistries.has(registry)) {
        const proof = await registry.settleForCapture(remaining(), undefined, true);
        if (proof.kind === "incomplete") return proof;
      }
    }
    if (safety instanceof CodexExecutionSafetyImpl) {
      const proof = await safety.settleForCredentialFreeCapture(remaining());
      return proof.kind === "incomplete" ? proof : expired() ? timeout() : proof;
    }
    return {
      kind: "incomplete",
      errors: [{ category: "protocol", message: "codex capture settle: unsupported safety facade" }],
    };
  }

  /** Every epoch registry {@link startProviderEpoch} created, minus failed-setup or abandoned
   *  epochs whose teardown was verified clean. Capture consults this set when no safety exists;
   *  cancel proves every outstanding registry even when the current safety is healthy. */
  private readonly unverifiedEpochRegistries = new Set<ExecutionRegistry>();
  /** Registries the capture path created as its own capture-only root lane (no provider epoch behind them). */
  private readonly captureOnlyRegistries = new Set<ExecutionRegistry>();

  /** Tears down every outstanding capture-only registry, only one whose completed-capture proof is present and
   *  accepted by the registry; one without it is left alone and stays in the unverified set (fail closed), so
   *  the ordinary quiesce/reap/dispose path never clears it. */
  private async settleCaptureOnlyRegistries(deadlineMs: number): Promise<void> {
    for (const registry of this.captureOnlyRegistries) {
      if (this.unverifiedEpochRegistries.has(registry)) {
        const proof = this.completedCaptures.get(registry);
        if (proof === undefined || !registry.acceptsCompletedCapture(proof)) continue;
        const clean = await this.tearDownEpoch(registry, undefined, undefined, deadlineMs, true).catch(() => false);
        if (!clean) continue;
      }
      this.captureOnlyRegistries.delete(registry);
    }
  }
  private readonly ownedSummaryRegistries = new WeakSet<ExecutionRegistry>();
  // Completed teardown selects capture-only construction; it grants no capture or normal authority.
  private readonly verifiedDisposedCaptureFacades = new WeakMap<CodexExecutionSafetyImpl, () => boolean>();
  private captureOwners = 0;
  private unstartedLegClosed = false;
  private executionStarted = false;
  private captureRevision = 0;
  private readonly rootAdmissionWaits = new Set<AbortController>();
  private captureCleanupRemaining?: () => number;
  private captureTail: Promise<void> = Promise.resolve();
  private provisionAbort?: AbortController;
  private provisionDeadline?: (deadlineAt: number) => void;
  private readonly epochSetups = new Map<Promise<unknown>, Set<ExecutionRegistry> | undefined>();
  private runActive = false;
  /** Under deferRegistryTeardown: the final epoch's registry and safety, set only when run()'s
   *  deferred teardown succeeded. Cleared at the start of every run leg. */
  private deferredFinal?: { readonly registry: ExecutionRegistry; readonly safety: CodexExecutionSafetyImpl };

  /**
   * True only when the sole outstanding registry is the deferred final epoch and its safety's own
   * settled terminal disposal is still accepted by the registry (exact witness, unchanged poison
   * revision and cursors, every root reaped and disposed). Cleared tables or state() never count.
   */
  private deferredFinalProven(): boolean {
    const final = this.deferredFinal;
    if (!final || this.unverifiedEpochRegistries.size !== 1 || !this.unverifiedEpochRegistries.has(final.registry)) return false;
    if (this.epochSafeties.get(final.registry) !== final.safety || final.safety !== this.safety) return false;
    const outcome = final.safety.terminalDisposalOutcome();
    return outcome !== undefined && outcome.kind === "disposed" && final.safety.acceptsTerminalDisposal(outcome);
  }

  /** Reserve synchronously: a later capture must queue behind the entire operation. */
  private async withCaptureOwnership<T>(action: () => Promise<T>): Promise<T> {
    const prior = this.captureTail;
    let release!: () => void;
    this.captureTail = new Promise<void>(resolve => { release = resolve; });
    try {
      await prior;
      return await action();
    } finally { release(); }
  }
  private readonly epochSafeties = new Map<ExecutionRegistry, CodexExecutionSafetyImpl>();
  private readonly completedCaptures = new WeakMap<ExecutionRegistry, CompletedCredentialFreeCapture>();
  private liveRolloutSave?: () => Promise<UsableSavedRollout>;

  saveUsableRollout(): Promise<UsableSavedRollout> {
    return this.liveRolloutSave?.() ?? Promise.resolve({ kind: "failed", reason: "inactive_leg" });
  }

  private switchAdmissionClosed = false;
  private currentCodexAuthority?: CodexEpochAuthority;
  private switchBuildAuthority?: CodexEpochAuthority;
  private lastRootRequest?: RunTurnRequest;
  private phaseTransition: CodexPhaseTransitionCell = {};
  /** Issue #5115: the fallback notice sinks, one per claim context (see {@link providerEffortNotifier}). */
  private readonly providerEffortNotifiers = new WeakMap<RunContext, (notice: ProviderEffortNotice | undefined) => void>();
  private liveEpochSuspension?: (bounds: import("../codex-switch-coordinator.js").SwitchBounds) => Promise<CodexSuspendedEpoch>;

  suspendCodexEpoch(bounds: import("../codex-switch-coordinator.js").SwitchBounds): Promise<CodexSuspendedEpoch> {
    bounds.guard();
    if (!this.liveEpochSuspension) return Promise.reject(new TrustedExecutionRefusal("inactive Codex switch boundary"));
    return this.liveEpochSuspension(bounds);
  }

  private assertSwitchAdmission(construction?: CodexEpochAuthority): void {
    if (this.switchAdmissionClosed && (!construction || construction !== this.switchBuildAuthority)) throw new TrustedExecutionRefusal("Codex switch admission closed");
  }

  private beforeCaptureDrain?: () => Promise<void>;
  private captureMayHaveDrained?: () => boolean;
  private epochAdmission?: (checkRecovery?: boolean) => void;
  private epochSourceAdmission?: (forProviderLaunch?: boolean) => Promise<void>;
  private captureLifecycleSignal?: AbortSignal;
  private reaperAttempt?: RunContext["runAttempt"];
  private captureReaperAttempt?: Readonly<SdkAttemptEnv>;

  private assertCaptureAdmission(revision = this.captureRevision): void {
    this.lifetime.assertOpen();
    if (this.unstartedLegClosed || this.captureOwners || revision !== this.captureRevision) {
      throw new TrustedExecutionRefusal("codex epoch admission closed for capture");
    }
  }

  private async trackEpochSetup<T>(action: () => Promise<T>, registries?: Set<ExecutionRegistry>): Promise<T> {
    this.assertCaptureAdmission();
    const revision = this.captureRevision;
    // Register ownership before invoking construction, including synchronous injected seams.
    const pending = Promise.resolve().then(() => {
      this.assertCaptureAdmission(revision);
      return action();
    });
    this.lifetime.join(pending);
    this.epochSetups.set(pending, registries);
    try { return await pending; }
    finally { this.epochSetups.delete(pending); }
  }

  async withCredentialFreeCapture<T>(
    deadlineMs: number,
    action: (context: CredentialFreeCaptureContext) => Promise<T>,
    purpose: "capture" | "cancel" = "capture",
    signal?: AbortSignal,
    attempt?: Readonly<SdkAttemptEnv>,
  ): Promise<{ kind: "observed_empty"; value: T } | { kind: "incomplete"; errors: readonly HarnessError[] }> {
    // Refuse before any state change: a closed lifetime admits no capture.
    this.lifetime.assertOpen();
    // Each queued caller owns a value snapshot, never a mutable caller reference.
    const captureAttempt = attempt === undefined ? undefined : Object.freeze({
      marker: attempt.marker, cloneKey: attempt.cloneKey, clonePath: attempt.clonePath,
    });
    // Close construction and publication synchronously, including callers queued behind us.
    // Before the first run there is no leg that can legitimately resume construction.
    // Capturing a completed leg still permits a separately built sequential run.
    if (!this.executionStarted) {
      this.unstartedLegClosed = true;
      this.summaryCapturedBeforeStart = true;
    }
    this.captureOwners++;
    this.captureRevision++;
    for (const waiting of this.rootAdmissionWaits)
      waiting.abort(new TrustedExecutionRefusal("codex root dispatch invalidated by capture"));
    this.summaryLifecycleClosed = true;
    this.depsInstall?.abort.abort();
    const signals = [signal, purpose === "capture" ? this.captureLifecycleSignal : undefined].filter((value): value is AbortSignal => value !== undefined);
    signal = signals.length ? AbortSignal.any(signals) : undefined;
    this.intentFlight?.ctrl.abort();
    for (const flight of this.retiredIntentFlights) flight.ctrl.abort();
    for (const flight of this.planFlights) { flight.closed = true; flight.ctrl.abort(); }
    const deadlineAt = Date.now() + Math.max(0, deadlineMs);
    const budget = MaintenanceBudget.current();
    const cap = budget?.cap(deadlineMs);
    const remaining = () => signal?.aborted ? 0 : Math.min(
      Math.max(0, deadlineAt - Date.now()), cap?.() ?? Infinity);
    if (this.captureOwners === 1) this.captureCleanupRemaining = remaining;
    this.provisionDeadline?.(Date.now() + remaining());
    this.provisionAbort?.abort();
    const incomplete = (message: string) => ({
      kind: "incomplete" as const, errors: [{ category: "protocol" as const, message }],
    });
    const prior = this.captureTail;
    let release!: () => void;
    this.captureTail = new Promise<void>(resolve => { release = resolve; });
    let actionEntered = false;
    let previousCaptureAttempt: Readonly<SdkAttemptEnv> | undefined;
    try {
      // Expiry closes authority, not ownership: never detach setup, summary delivery,
      // installer cleanup or session save from the executor's admission fence.
      await prior;
      previousCaptureAttempt = this.captureReaperAttempt;
      const summaryJoins = [...this.planFlights, ...this.retiredIntentFlights].map(flight => flight.done);
      if (this.intentFlight) summaryJoins.push(this.intentFlight.done);
      const setups = [...this.epochSetups];
      const [joins, setupJoins] = await Promise.all([
        Promise.allSettled([
          ...summaryJoins,
          ...(this.depsInstall?.promise ? [this.depsInstall.promise] : []),
        ]),
        Promise.allSettled(setups.map(([pending]) => pending)),
      ]);
      const drainErrors: HarnessError[] = [];
      // A primary setup failure is distinct from its cleanup. Only exact registries
      // removed by verified teardown allow a rejected provider setup to be ignored.
      const failedSetup = setupJoins.some((join, index) => {
        if (join.status !== "rejected") return false;
        const registries = setups[index]![1];
        return !registries?.size || [...registries].some(registry => this.unverifiedEpochRegistries.has(registry));
      });
      if (failedSetup || joins.some(join => join.status === "rejected")) {
        drainErrors.push({ category: "protocol", message: "codex capture: owned work failed to settle cleanly" });
      }
      // Summary/installer joins complete outside every safety queue, so the save hook
      // cannot reacquire a safety owner or wait on its own registry cleanup.
      try { await this.beforeCaptureDrain?.(); }
      catch {
        drainErrors.push({ category: "protocol", message: "codex capture: session save failed" });
      }
      if (captureAttempt) {
        const { marker, cloneKey, clonePath } = captureAttempt;
        const colon = typeof marker === "string" ? marker.lastIndexOf(":") : -1;
        if (colon <= 0 || !ATTEMPT_ID_RE.test(marker.slice(colon + 1)) ||
            typeof clonePath !== "string" || !path.isAbsolute(clonePath) ||
            path.resolve(clonePath) !== clonePath || cloneKeyOf(clonePath).cloneKey !== cloneKey ||
            (this.reaperAttempt && (this.reaperAttempt.marker !== marker ||
              this.reaperAttempt.cloneKey !== cloneKey || this.reaperAttempt.clonePath !== clonePath))) {
          return incomplete("codex capture: invalid or mismatched attempt binding");
        }
      }
      this.captureReaperAttempt = captureAttempt;
      let safety = this.safety;
      if (safety !== undefined && !(safety instanceof CodexExecutionSafetyImpl)) {
        drainErrors.push({ category: "protocol", message: "codex capture: unsupported safety facade" });
      }
      // One attempt per outstanding registry under the original budget; a failed sibling never
      // authorizes the callback or skips another registry's drain.
      const outstandingRegistries = Array.from(this.unverifiedEpochRegistries);
      for (const registry of outstandingRegistries) {
        const sibling = this.epochSafeties.get(registry);
        try {
          if (!sibling) {
            const settled = await registry.settleForCapture(remaining(), undefined, true);
            if (settled.kind === "incomplete") for (const err of settled.errors) drainErrors.push(err);
            drainErrors.push({ category: "protocol", message: "codex capture: half-built epoch lacks clean teardown" });
          } else if (sibling !== safety) {
            this.completedCaptures.delete(registry);
            const settled = await sibling.withCredentialFreeCapture(remaining(), async () => undefined, signal);
            if (settled.kind === "incomplete") { for (const err of settled.errors) drainErrors.push(err); }
            else this.completedCaptures.set(registry, settled.proof);
          }
        } catch {
          drainErrors.push({ category: "protocol", message: "codex capture: outstanding epoch drain failed" });
        }
      }
      // Evidence belongs to one acquisition, including a failed acquisition that never
      // enters its action. An earlier successful capture cannot stand in for this one.
      for (const [registry, facade] of this.epochSafeties) {
        if (facade === safety) this.completedCaptures.delete(registry);
      }
      if (drainErrors.length) {
        if (safety instanceof CodexExecutionSafetyImpl) {
          try {
            const settled = await safety.withCredentialFreeCapture(remaining(), async () => undefined, signal);
            if (settled.kind === "observed_empty") {
              for (const [registry, facade] of this.epochSafeties) {
                if (facade === safety) this.completedCaptures.set(registry, settled.proof);
              }
            }
          } catch { /* All outstanding roots were attempted; none can authorize this callback. */ }
        }
        return { kind: "incomplete", errors: drainErrors };
      }
      // Keep the public Codex refusal marker. Only this owned acquisition may replace
      // an exactly verified retired facade, after every outstanding registry was checked.
      if (safety instanceof CodexExecutionSafetyImpl && this.verifiedDisposedCaptureFacades.get(safety)?.()) safety = undefined;
      if (safety === undefined) {
        if (remaining() <= 0) return incomplete("codex capture deadline expired");
        // Use precisely the production boundary adapter, with no reconcile/provider/cache lane.
        const registry = new ExecutionRegistry(newLocalExecutionEpoch(0), this.lifetime);
        safety = createCodexExecutionSafety(registry,
          async () => { throw new TrustedExecutionRefusal("capture-only root lane"); },
          async () => { throw new TrustedExecutionRefusal("capture-only reconcile lane"); },
          undefined,
          makeBoundaryProcessSpawner(
            ((...args) => this.lifetime.admit(() => (this.deps.launchEffectRoot ?? productionEffectLaunch)(...args))) as EffectLaunch,
            this.opts.commandSandbox ?? "required", this.log), undefined, undefined,
          { reaperAttempt: () => this.captureReaperAttempt ?? this.reaperAttempt });
        this.unverifiedEpochRegistries.add(registry);
        this.captureOnlyRegistries.add(registry);
        if (!(safety instanceof CodexExecutionSafetyImpl)) return incomplete("codex capture: production safety unavailable");
        this.epochSafeties.set(registry, safety);
        this.safety = safety;
      }
      if (!(safety instanceof CodexExecutionSafetyImpl)) return incomplete("codex capture: unsupported safety facade");
      {
        const result = await safety.withCredentialFreeCapture(remaining(), context => {
          actionEntered = true;
          return action(context);
        }, signal);
        if (result.kind === "incomplete") return result;
        for (const [registry, facade] of this.epochSafeties) {
          if (facade === safety) this.completedCaptures.set(registry, result.proof);
        }
        return { kind: "observed_empty", value: result.value };
      }
    } catch (error) {
      // Preserve the primary action error. Only the same completed acquisition may
      // supply teardown evidence; never acquire a second scope to certify the first.
      if (actionEntered) {
        for (const [registry, facade] of this.epochSafeties) {
          if (facade !== this.safety) continue;
          const proof = facade.completedCaptureForTeardown();
          if (proof) this.completedCaptures.set(registry, proof);
        }
        throw error;
      }
      return incomplete("codex credential-free capture acquisition failed");
    } finally {
      // Release only after the owned capture call settles, including its child cleanup.
      this.captureReaperAttempt = previousCaptureAttempt;
      // The safety callback expires its context before resolving; admission stays fenced until then.
      this.captureOwners--;
      if (!this.captureOwners) this.captureCleanupRemaining = undefined;
      release();
    }
  }

  /** Owned across epochs, replaced on sequential reuse; expiry never drops the handle. */
  private depsInstall?: ReturnType<typeof createRunLaneInstallerReconcile>;

  /** Abort before a durability boundary. Terminal callers await without a deadline.
   * Each bounded wait has one deadline and removes its own timer/listener on every exit.
   * Expiry/cancellation blocks this boundary, leaving the run to actually join at terminal.
   */
  private async settleDepsInstall(deadlineAt?: number, signal?: AbortSignal, state = this.depsInstall, remaining?: () => number): Promise<boolean> {
    return state ? state.settle(deadlineAt, signal, remaining) : true;
  }

  /**
   * Approval alone joins successful provisioning without aborting it. Poll sticky steering every
   * 25ms until actual settlement; an interruption aborts but still joins the actual install.
   * The install's elapsed wait (including abort settlement) spends wall; human approval does not.
   */
  private async awaitApprovalDepsInstall(ctx: RunContext, pauseNow: CodexPauseNowState, wall: RunWall): Promise<void> {
    const state = this.depsInstall;
    const startedAt = Date.now();
    const interrupted = (): string | undefined => {
      if (ctx.cancelRequested?.()) return REASON_CANCEL;
      const pending = this.pendingInterruption(ctx, pauseNow, wall);
      if (pending) return pending;
      const mode = ctx.pauseModeRequested?.();
      if (mode === "wall" || (mode === "now" && !pauseNow.sharedAbortHandled)) return REASON_PAUSE;
      if (pauseNow.vaultLock.latched) return REASON_VAULT_LOCKED;
      if (Date.now() - startedAt >= wall.remainingMs) return REASON_WALL;
      return undefined;
    };
    let timer: ReturnType<typeof setInterval> | undefined;
    let deadline: ReturnType<typeof chunkedTimeout> | undefined;
    let wake!: () => void;
    const stop = new Promise<void>((resolve) => { wake = resolve; });
    const check = (): void => { if (interrupted()) wake(); };
    const trip = (): void => { check(); };
    try {
      ctx.signal?.addEventListener("abort", check);
      pauseNow.activeTurnTrip = trip;
      pauseNow.vaultLock.activeTurnTrip = trip;
      timer = setInterval(check, 25);
      deadline = chunkedTimeout(check, Math.max(0, wall.remainingMs), { now: this.deps.timeoutNow });
      check();
      await Promise.race([state?.promise ?? Promise.resolve(), stop]);
      if (interrupted()) state?.abort.abort();
      // Never substitute an abort notification or deadline for actual settlement.
      await state?.promise;
    } finally {
      if (timer !== undefined) clearInterval(timer);
      deadline?.cancel();
      ctx.signal?.removeEventListener("abort", check);
      if (pauseNow.activeTurnTrip === trip) pauseNow.activeTurnTrip = undefined;
      if (pauseNow.vaultLock.activeTurnTrip === trip) pauseNow.vaultLock.activeTurnTrip = undefined;
      wall.remainingMs -= Math.max(0, Date.now() - startedAt);
    }
    const { pending, mode } = this.approvalSteering(ctx, pauseNow, wall);
    // A wall mode observed without a signal/callback still needs one consumable generation.
    if (mode === "wall" && pending !== REASON_PAUSE) pauseNow.interrupt();
    // A spent wall/pending wall pause proceeds through approval persistence and the first running
    // report. pendingInterruption then drops implementation into driveTurnWithWallPark.
  }

  /**
   * Steering can change while an approved plan waits on the installer join or on an epoch
   * replacement. Cancel wins over every pause or vault deferral. Throws the owner stop the approval
   * boundary owes (cancel, pause-now, a latched vault lock); otherwise returns what it sampled, so
   * the caller keeps its own wall-mode handling.
   */
  private approvalSteering(ctx: RunContext, pauseNow: CodexPauseNowState, wall: RunWall): { pending: string | undefined; mode: PauseMode | undefined } {
    if (ctx.cancelRequested?.() || this.pendingInterruption(ctx, pauseNow, wall) === REASON_CANCEL) throw new Error(REASON_CANCEL);
    const pending = this.pendingInterruption(ctx, pauseNow, wall);
    const mode = ctx.pauseModeRequested?.();
    if ((pending === REASON_PAUSE || (mode === "now" && !pauseNow.sharedAbortHandled)) && mode != null && mode !== "wall") {
      throw new PauseNowSignal();
    }
    if (pauseNow.vaultLock.latched) throw new CodexCredentialDeferredError();
    return { pending, mode };
  }

  private summaryLifecycleClosed = false;
  private summaryRunActive = false;
  private summaryCapturedBeforeStart = false;
  private intentFlightValue?: { ctrl: AbortController; done: Promise<void>; delivered: boolean; abandoned: boolean };
  private readonly retiredIntentFlights = new Set<NonNullable<CodexExecutor["intentFlightValue"]>>();
  private get intentFlight(): CodexExecutor["intentFlightValue"] { return this.intentFlightValue; }
  private set intentFlight(next: CodexExecutor["intentFlightValue"]) {
    const previous = this.intentFlightValue;
    if (previous && previous !== next) {
      // Bounded summary settlement may abandon delivery, but reuse cannot forget custody.
      this.retiredIntentFlights.add(previous);
      const settled = () => { this.retiredIntentFlights.delete(previous); };
      void previous.done.then(settled, settled);
    }
    this.intentFlightValue = next;
  }
  private planFlight?: { ctrl: AbortController; done: Promise<void>; delivered: boolean; abandoned: boolean; closed: boolean; generation: number };
  private readonly planFlights = new Set<NonNullable<CodexExecutor["planFlight"]>>();

  /** Admission closes before yielding; both passes drain concurrently under one sink bound.
   * Late generation/POST acknowledgements cannot update a closed or abandoned flight. */
  async closeAndSettlePlanSummary(deadlineMs?: number): Promise<void> {
    this.summaryLifecycleClosed = true;
    // Generic cleanup drains existing work; only credential-free capture fences
    // an unstarted leg. Do not poison a fresh execution or executor reuse.
    const flights = [...this.planFlights];
    const intentFlights = [...this.retiredIntentFlights, ...(this.intentFlight ? [this.intentFlight] : [])];
    for (const flight of intentFlights) flight.ctrl.abort();
    for (const flight of flights) { flight.closed = true; flight.ctrl.abort(); }
    const bound = Math.min(this.opts.summarySettleMs ?? 3_000, Math.max(0, deadlineMs ?? Infinity));
    const deadlineAt = Date.now() + bound;
    const remaining = MaintenanceBudget.current()?.cap(bound) ?? (() => Math.max(0, deadlineAt - Date.now()));
    await Promise.all([
      this.settleIntentSummary(deadlineAt, remaining),
      ...flights.map(async flight => {
        if (flight.abandoned) return;
        if (remaining() <= 0) { flight.abandoned = true; return; }
        let timer: ReturnType<typeof setTimeout> | undefined;
        try {
          const settled = await Promise.race([
            flight.done.then(() => true, () => true),
            new Promise<boolean>(resolve => { timer = setTimeout(() => resolve(false), remaining()); }),
          ]);
          if (!settled || remaining() <= 0) {
            flight.abandoned = true;
            this.log.warn("plan summary did not settle within the bound");
          }
        } finally { clearTimeout(timer); }
      }),
    ]);
    if (this.ownsSummaryFlights) {
      // The bound abandons delivery only. Factory/auth/consume/root disposal and POST
      // remain in the execution tail until their actual completion, with no new budget.
      for (const flight of intentFlights) flight.abandoned = true;
      await Promise.allSettled([...intentFlights, ...flights].map(flight => flight.done));
    }
  }

  /** Join owned advice before any credentialed continuation; advisory null is not cleanup proof. */
  private async settleOwnedSummariesBeforeCredentials(deadlineMs?: number): Promise<void> {
    if (!this.ownsSummaryFlights) return;
    const unverified = () => [...this.unverifiedEpochRegistries].some(
      registry => this.ownedSummaryRegistries.has(registry));
    // Initial epoch setup precedes intent creation. Keep that fresh leg's admission open.
    if (!this.intentFlight && this.retiredIntentFlights.size === 0 && this.planFlights.size === 0 && !unverified()) return;
    await this.closeAndSettlePlanSummary(deadlineMs);
    if (unverified()) throw new TrustedExecutionRefusal("summary cleanup unproven");
  }

  private readonly ownsSummaryFlights: boolean;
  private readonly summaryRunner: Pick<SummaryRunner, "generateIntentSummary" | "generatePlanSummary">;

  /** Abort once and join within one bound; abandonment drops all late results and usage. */
  private async settleIntentSummary(deadlineAt?: number, remaining?: () => number): Promise<void> {
    const flight = this.intentFlight;
    if (!flight) return;
    flight.ctrl.abort();
    if (flight.abandoned) return;
    const bound = Math.min(this.opts.summarySettleMs ?? 3_000,
      remaining ? remaining() : deadlineAt === undefined ? Infinity : Math.max(0, deadlineAt - Date.now()));
    if (bound <= 0) {
      flight.abandoned = true;
      this.log.warn("intent summary did not settle within the bound");
      return;
    }
    let timer: ReturnType<typeof setTimeout> | undefined;
    try {
      const settled = await Promise.race([
        flight.done.then(() => true),
        new Promise<boolean>(resolve => { timer = setTimeout(() => resolve(false), bound); }),
      ]);
      if (!settled || (remaining && remaining() <= 0)) {
        flight.abandoned = true;
        this.log.warn("intent summary did not settle within the bound");
      }
    } finally {
      clearTimeout(timer);
    }
  }

  private readonly log: Logger;
  private readonly homeRoot: string;
  private readonly provisionHomeDir: string;
  private readonly provisionRoot: string;
  private readonly opts: CodexExecutorOptions;
  private readonly deps: CodexExecutorDeps;
  private readonly sessionStore: Pick<typeof CodexSessionStore, "adopt" | "inspect" | "remove" | "persist" | "inspectSession">;
  /** issue #1783 (R0): the supervisor pids of the provider roots this executor launched and has
   *  not yet cleanly reaped/disposed (see {@link recordedRootPids}). */
  private readonly providerRootPids = new Map<number, RecordedRoot>();

  constructor(log: Logger, homeRoot: string, opts: CodexExecutorOptions, deps: CodexExecutorDeps = {}) {
    this.log = log;
    this.homeRoot = homeRoot;
    // Provisioning HOME + root are SHARED worker-lifetime paths (PRD #42 Decision 5),
    // mirroring SdkExecutor (sdk-executor.ts:627-630). The `?? this.homeRoot` default
    // reproduces today's EXACT paths for callers/tests that don't split them, so nothing
    // changes for a caller that omits both.
    this.provisionHomeDir = opts.provisionHomeDir ?? this.homeRoot;
    this.provisionRoot = opts.provisionRoot ?? path.join(path.dirname(this.provisionHomeDir), "provision");
    this.opts = opts;
    this.ownsSummaryFlights = opts.summaryRunner === undefined && opts.codexAdviceHarnessFactory !== undefined;
    this.summaryRunner = opts.summaryRunner ?? new SummaryRunner(log, {
      homeRoot: this.provisionHomeDir, codexAdviceHarnessFactory: opts.codexAdviceHarnessFactory
        ? this.ownSummaryFactory(opts.codexAdviceHarnessFactory) : undefined,
    });
    this.deps = deps;
    const sessions = deps.sessionStore ?? CodexSessionStore;
    this.sessionStore = {
      adopt: (...args) => this.lifetime.admit(() => sessions.adopt(...args)),
      inspect: (...args) => this.lifetime.admit(() => sessions.inspect(...args)),
      remove: (...args) => this.lifetime.admit(() => sessions.remove(...args)),
      persist: (...args) => this.lifetime.admit(() => sessions.persist(...args)),
      inspectSession: (...args) => this.lifetime.admit(() => sessions.inspectSession?.(...args) ?? Promise.resolve("unknown" as const)),
    };
  }

  /** Runner Now calls share the same authority and cleanup ownership as internal summaries. */
  bindCodexSummaryFactory(build: CodexAdviceHarnessFactory): CodexAdviceHarnessFactory {
    return this.ownSummaryFactory(build);
  }

  /** Bind internal and external summaries; other advice callers retain their policy. */
  private ownSummaryFactory(build: CodexAdviceHarnessFactory): CodexAdviceHarnessFactory {
    const factory: CodexAdviceHarnessFactory = params => this.lifetime.admit(async () => {
      this.assertCaptureAdmission();
      const revision = this.captureRevision;
      // Capture once at call admission: an A closure must never acquire B's authority.
      // A public summary can precede run(); both entry points share the initial authority.
      const authority = this.currentCodexAuthority ?? createCodexEpochAuthority(this.opts.binding);
      this.currentCodexAuthority = authority;
      const assertAuthority = () => {
        if (!authority || this.currentCodexAuthority !== authority)
          throw new TrustedExecutionRefusal("summary credential authority changed");
        authority.assertCurrent();
        if (authority.binding.authMode === "provider" || params.binding.authMode === "provider") {
          if (authority.binding.authMode !== "provider" || params.binding.authMode !== "provider" ||
              !Object.isFrozen(params.binding) || !Object.isFrozen(params.binding.providerBinding) ||
              !Object.isFrozen(params.binding.providerBinding.model_map) ||
              !Object.values(params.binding.providerBinding.model_map).every(Object.isFrozen) ||
              JSON.stringify(createCodexProviderExecutionAuthority(params.binding.providerBinding).providerBinding) !==
                JSON.stringify(authority.binding.providerBinding))
            throw new TrustedExecutionRefusal("summary credential authority mismatch");
        } else {
          if (params.binding.capability !== authority.binding.capability ||
              params.binding.authMode !== authority.binding.authMode ||
              params.binding.accessToken !== authority.binding.accessToken ||
                (params.binding.authMode === "subscription" && authority.binding.authMode === "subscription" &&
                (params.binding.generation !== authority.binding.generation ||
                 params.binding.chatgptAccountId !== authority.binding.chatgptAccountId ||
                 params.binding.chatgptPlanType !== authority.binding.chatgptPlanType)))
            throw new TrustedExecutionRefusal("summary credential authority mismatch");
        }
        this.assertSwitchAdmission();
      };
      assertAuthority();
      const deadlineAt = summaryCallDeadlines.get(params);
      if (deadlineAt === undefined) throw new TrustedExecutionRefusal("summary call deadline missing");
      const remaining = () => Math.max(0, Math.min(deadlineAt - Date.now(),
        this.captureCleanupRemaining?.() ?? Infinity));
      const registry = new ExecutionRegistry(newLocalExecutionEpoch(0), this.lifetime);
      const reservation = registry.reserveLaunch("provider");
      if (reservation.kind !== "reserved") throw new TrustedExecutionRefusal("summary launch admission closed");
      let launchAttempted = false;
      const refuse = async (): Promise<never> => { throw new TrustedExecutionRefusal("summary has no boundary authority"); };
      const facade = createCodexExecutionSafety(registry, refuse, refuse);
      // Publish before credential/factory setup can yield, even before any root exists.
      this.ownedSummaryRegistries.add(registry);
      this.unverifiedEpochRegistries.add(registry);
      this.epochSafeties.set(registry, facade);
      const guardRefusals = new WeakSet<object>();
      const guard = () => {
        try {
          this.assertCaptureAdmission(revision);
          assertAuthority();
          if (this.summaryLifecycleClosed) throw new TrustedExecutionRefusal("summary admission closed");
          params.signal?.throwIfAborted();
          if (remaining() <= 0) throw new TrustedExecutionRefusal("summary deadline expired");
        } catch (error) {
          if (typeof error === "object" && error !== null) guardRefusals.add(error);
          throw error;
        }
      };
      const ownership: SummaryOwnership = {
        guard,
        launch: async start => {
          guard();
          if (launchAttempted) throw new TrustedExecutionRefusal("summary launch already attempted");
          launchAttempted = true;
          const startupCleanup = Object.freeze({ attempt: Object.freeze({}), hardDeadlineAt: deadlineAt });
          const verified = watchStartupCleanup(startupCleanup);
          let handle: CodexRootHandle;
          try { handle = await start(startupCleanup); }
          catch (error) {
            const classification = classifyCodexLaunchFailure(error);
            const unstarted = classification === "profile_quarantine" || classification.startsWith("spawn_") ||
              (typeof error === "object" && error !== null && guardRefusals.has(error));
            if (!verified(error) && !unstarted) registry.markLaunchCleanupUnconfirmed();
            registry.cancelReservation(reservation.reservation);
            throw error;
          }
          // Full disposal is one joined owner, including a rejected late registration.
          let cleanup: ReturnType<CodexRootHandle["dispose"]> | undefined;
          const ownedHandle: CodexRootHandle = { ...handle, dispose: budget => cleanup ??= Promise.resolve().then(() =>
            handle.dispose(Math.min(budget ?? Infinity, remaining()))).then(outcome => {
              if (!outcome.clean) registry.markLaunchCleanupUnconfirmed();
              return outcome;
            }, error => { registry.markLaunchCleanupUnconfirmed(); throw error; }) };
          const root = registeredRoot(ownedHandle, "provider");
          if (!registry.registerRoot(reservation.reservation, root).ok) {
            registry.retainRejectedRoot(reservation.reservation, root);
            await finish();
            throw new TrustedExecutionRefusal("summary root admission rejected");
          }
          guard();
          return ownedHandle;
        },
      };
      summaryOwnership.set(params, ownership);
      let finished: Promise<void> | undefined;
      const finish = () => finished ??= (async () => {
        // Direct registry finisher: no facade queue/captureTail self-wait.
        if (!launchAttempted) registry.cancelReservation(reservation.reservation);
        let drained = false;
        try {
          const closed = await registry.quiesceChildren(remaining());
          if (closed.kind === "quiescent") {
            drained = (await registry.reapProcesses(remaining(), closed.epoch)).kind === "observed_empty";
          }
        } catch { /* Disposal still joins every known root below. */ }
        try {
          const disposed = await registry.disposeTools(remaining());
          if (drained && registry.acceptsTerminalDisposal(disposed) && !registry.isPoisoned()) {
            this.unverifiedEpochRegistries.delete(registry);
            this.epochSafeties.delete(registry);
          }
        } catch { registry.markLaunchCleanupUnconfirmed(); }
      })();
      try {
        guard();
        const harness = await build(params);
        guard();
        ownedSummaryHarnesses.set(harness, () => registry.markLaunchCleanupUnconfirmed());
        const run = harness.run.bind(harness);
        harness.run = (request, policy) => this.lifetime.admit(async () => {
          try {
            guard();
            const result = await run(request, policy);
            guard();
            return result;
          } finally { await finish(); }
        });
        return harness;
      } catch (error) {
        await finish();
        throw error;
      }
    });
    ownedSummaryFactories.add(factory);
    return factory;
  }

  /** issue #1783 (R0): the live provider-root supervisor pids (see Executor.recordedRootPids).
   *  The supervisor runs as the runner uid and makes itself non-dumpable, so a concurrent Claude
   *  run's quiescence reaper can only attribute it (and its descendants) through these roots. */
  recordedRootPids(): RecordedRoot[] {
    return [...this.providerRootPids.values()];
  }

  /** issue #1783: record a launched provider root's supervisor pid until its root is cleanly
   *  reaped or disposed. An unclean teardown keeps it recorded: the process may still live. */
  private trackProviderRoot(launched: CodexLaunchRootResult): CodexLaunchRootResult {
    // The start time is captured NOW, at launch: a pid read later may name a recycled process.
    // A supervisor whose start time cannot be read is not recorded (it then exempts nothing).
    const recorded = recordRoot(launched.supervisorPid, this.deps.rootStartTime);
    if (!recorded) return launched;
    const pid = recorded.pid;
    this.providerRootPids.set(pid, recorded);
    const forget = (): void => {
      if (this.providerRootPids.get(pid) === recorded) this.providerRootPids.delete(pid);
    };
    const inner = launched.root;
    const root: RegisteredRoot = {
      kind: inner.kind,
      reap: async (deadlineMs) => {
        const outcome = await inner.reap(deadlineMs);
        if (outcome.ok) forget();
        return outcome;
      },
      dispose: async (deadlineMs) => {
        await inner.dispose(deadlineMs);
        forget();
      },
    };
    return { ...launched, root };
  }

  async run(ctx: RunContext): Promise<ExecutorResult> {
    this.assertCaptureAdmission();
    if (this.runActive) throw new TrustedExecutionRefusal("codex run already active");
    this.runActive = true;
    const authority = this.currentCodexAuthority ?? createCodexEpochAuthority(this.opts.binding);
    this.currentCodexAuthority = authority;
    this.lastRootRequest = undefined;
    this.phaseTransition = {};
    const operation = authority.binding.authMode === "subscription" && !ctx.prepareCodexRootDispatch
      ? acquireCodexOperationScope(this.opts.client, ctx.runId, ctx.claimGeneration ?? 0, {}, undefined, undefined, this.log, codexOperationAuthorityIdentity(authority.binding.capability)) : undefined;
    operation?.own();
    if (operation) ctx = { ...ctx,
      codexRootAdmissionActive: () => operation.controller.active(),
      prepareCodexRootDispatch: (signal, check, kind = "root") => operation.prepare(kind,
        AbortSignal.any([signal, ...[ctx.terminalLifecycleSignal].filter((s): s is AbortSignal => !!s)]), check),
    };
    try { return await this.runLeg(ctx, authority); }
    finally {
      try { operation?.close(); }
      finally {
        this.lastRootRequest = undefined;
        // Drop this executor\'s pointer without erasing a retired harness\'s cleanup facts.
        this.phaseTransition = {};
        this.runActive = false;
      }
    }
  }

  private async runLeg(ctx: RunContext, authority: CodexEpochAuthority): Promise<ExecutorResult> {
    let currentAuthority = authority;
    this.assertCaptureAdmission();
    this.assertSwitchAdmission();
    this.executionStarted = true;
    const setupRevision = this.captureRevision;
    this.intentFlight = undefined;
    this.planFlight = undefined;
    // A capture before run starts closes admission permanently for that unstarted leg.
    const summaryState = { closed: this.summaryCapturedBeforeStart };
    this.summaryCapturedBeforeStart = false;
    this.summaryLifecycleClosed = false;
    this.summaryRunActive = true;
    let planGeneration = 0;
    let latestPlanSummary: PlanSummaryResult | undefined;
    let summaryResult: ExecutorResult | undefined;
    this.depsInstall = undefined;
    this.safety = undefined;
    this.deferredFinal = undefined;
    // An earlier leg's capture-only registries are never this leg's to tear down. One that was not proven
    // clean stays in unverifiedEpochRegistries, which keeps refusing the finalize and the replacement.
    this.captureOnlyRegistries.clear();
    // Everything that needs the worktree is built at the TOP of run() (the executor is
    // constructed before the claim's worktree exists).
    const { binding, committedGeneration } = authority;
    // The packaged-only loopback seam must override both halves of the app-server
    // provider selection. config.toml names the custom HTTP provider in launcher.ts,
    // while thread/start carries this object and would otherwise override it back to
    // the production `openai` provider, silently bypassing the in-container fake.
    const provider = binding.authMode === "provider" ? {
      name: "uzi-provider-" + createHash("sha256").update(JSON.stringify([binding.providerBinding.provider_id, binding.providerBinding.revision])).digest("hex"),
      baseUrl: binding.providerBinding.base_url, envKey: this.opts.provider.envKey,
      model: binding.providerBinding.model_map.default.model,
    } : this.deps.appServerAuthOpenAIBaseUrlForTest === undefined
      ? this.opts.provider
      : {
          ...this.opts.provider,
          name: CODEX_M3B_LOOPBACK_PROVIDER_NAME,
          baseUrl: this.deps.appServerAuthOpenAIBaseUrlForTest,
        };
    const worktreePath = ctx.worktreePath;
    // Snapshot and frame once per execution, before provisioning, dependency installation,
    // or agent writes. Every root request and replacement epoch shares these bytes and nonce.
    let repoInstructions: string | undefined;
    if (ctx.repoClaudemdEnabled) {
      const result = await readRepoInstructions(worktreePath);
      if ("text" in result) {
        repoInstructions = buildRepoInstructionsContext(result.text);
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: {
            text: repoInstructions
              ? `repo instructions: injected root CLAUDE.md as advisory lead context (${Buffer.byteLength(result.text, "utf8")} bytes)`
              : "repo instructions: not injected (empty)",
          },
        });
      } else {
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: { text: `repo instructions: not injected (${result.dropped})` },
        });
      }
    }
    this.reaperAttempt = ctx.runAttempt ? Object.freeze({ ...ctx.runAttempt }) : undefined;
    const storeDir = path.join(this.homeRoot, "codex-session-store");
    const boundaryDeadlineMs = this.deps.boundaryDeadlineMs ?? DEFAULT_BOUNDARY_DEADLINE_MS;
    // PRD #1493 M3: the command-sandbox mode is the WORKER's Config value (never run/
    // repo/model input); absent defaults to `required` (today's fail-closed sandbox).
    const commandSandbox = this.opts.commandSandbox ?? "required";

    // PRD #1493 M3: when the worker is advertising Codex DEGRADED (mode off, or
    // best-effort on a Landlock-less kernel), write ONE line into this run's feed — a worker status line,
    // never a per-command model-visible warning. main.ts already logged it once at
    // startup; this makes the posture visible per run.
    if (this.opts.commandSandboxDegraded === true) {
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: {
          text: commandSandbox === "off"
            ? "codex command sandbox mode is off (Landlock disabled): model-authorized commands run WITHOUT filesystem confinement (the uid split is still enforced)"
            : "codex command sandbox is running best-effort on a kernel without Landlock: model-authorized commands run WITHOUT filesystem confinement (the uid split is still enforced)",
        },
      });
    }

    if (uidSplitActive()) await assertCommandWorktreePosture(worktreePath);

    // (C) SHARED across every provider epoch: each FRESH provider token released this run is
    // registered with the logger's secret set (`addSecret`) BEFORE use; without a matching
    // `removeSecret` a long-lived worker's secret set would grow permanently. A recreated epoch
    // releases a NEW token into this SAME set, and every epoch's tokens are evicted together at
    // the terminal (over-retention is the safe direction — never mid-run, where a late log line
    // could still carry a token). Idempotent per token so a token reused across paths registers once.
    const releasedTokens = new Set<string>();
    const registerToken = (token: string): void => {
      if (!token || releasedTokens.has(token)) return;
      this.log.addSecret(token);
      releasedTokens.add(token);
    };

    // A SINGLE terminal try/finally spanning ALL provider epochs. `epoch` holds the CURRENT
    // provider epoch — undefined until the first startProviderEpoch succeeds, so a setup failure
    // BEFORE any epoch is built still reaches the finally to evict every registered token. Each
    // cooperative-checkpoint reap and the plan approval REPLACES it with a fresh epoch (a new
    // registry + safety facade + harness + fileop/command roots on a fresh credential + a new
    // local-execution epoch + the adopted session), disposing the old one. `epochIndex` numbers
    // each epoch's local-execution epoch and its own owned HOME; `provisionDir` is the ONE per-run
    // provisioning dir the finally removes.
    let epoch: ProviderEpoch | undefined;
    // Issue #1764: true once `epoch`'s session was persisted ahead of a sink that may reap its
    // provider root: a `ctx.checkpoint({ reap: true })`, or a wall park / completion hold, whose
    // runner-side capture runs the Codex boundary (quiesce + reap) on the LIVE root. It is set
    // BEFORE the sink is awaited, so a sink that reaps and then throws is covered too. Cleared
    // only when a fresh epoch is installed. Turn settlement cannot clear it: a settlement hook
    // may itself have captured and drained the epoch. The reap disposes the
    // provider root, whose owned data root (the epoch's codexHome, sessions included) the
    // launcher then removes, so a later persist of that epoch would find no source and publish an
    // EMPTY store generation over the session persisted just before the reap. The finally skips it.
    let reapedSinceLastPersist = false;
    // Issue #1764: the one "persist before a sink that may reap" step. Skipped when the flag is
    // already set, because the home may be gone. The store then holds the generation persisted
    // before the first such sink. A refused or declined sink cannot be told apart from one that
    // reaped, so the flag stays set until a fresh epoch is installed: an in-turn refused wall park
    // attempts recreation at once (recreateEpochAfterReap), a loop-top refused park or declined hold
    // attempts it at the implement loop top (epochNeedsRecreate). Both require proven cleanup;
    // unverified teardown throws before another epoch starts. The fresh epoch's newer session
    // state is captured by its own persists; until then the store keeps the pre-sink generation.
    let beforeReapPersist: Promise<void> | undefined;
    const beforeReapingSink = async (): Promise<void> => {
      await this.closeAndSettlePlanSummary(boundaryDeadlineMs);
      await settleInstall();
      // Join a save already in flight even after its reaped flag has been set.
      if (beforeReapPersist) return beforeReapPersist;
      if (reapedSinceLastPersist || !epoch) return;
      // Mark before the await: even failed capture must never persist a drained HOME again.
      reapedSinceLastPersist = true;
      beforeReapPersist = epoch.persistSession();
      await beforeReapPersist;
    };
    this.beforeCaptureDrain = async () => {
      const capturedEpoch = epoch;
      let primary: unknown;
      let failed = false;
      try { await beforeReapingSink(); }
      catch (error) { primary = error; failed = true; }
      try { await capturedEpoch?.harness.close(); }
      catch (error) {
        capturedEpoch?.registry.poison({ category: "protocol", message: "codex capture: auth cleanup failed" });
        if (failed) throw new AggregateError([primary, error], "codex capture save and auth cleanup failed");
        throw error;
      }
      if (failed) throw primary;
    };
    this.captureMayHaveDrained = () => reapedSinceLastPersist;
    // Issue #1764: route a completion hold, persisting first when the hold sink will be invoked
    // (the same condition routeCompletionHold applies).
    const routeHold = async (reason: string, attempted: boolean, options?: { allowDegradedCapture?: boolean }): Promise<boolean> => {
      if (attempted && ctx.enterCompletionHold) await beforeReapingSink();
      const held = await routeCompletionHold(ctx, reason, attempted, options);
      if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
      return held;
    };
    // Issue #1764: the re-armable pause-now interrupt, registered ONCE for the whole run (steering's
    // onPauseNow is last-wins and fires on every `now`/`wall` pause). Each turn installs its own trip.
    const pauseNow = new CodexPauseNowState(ctx.signal);
    ctx.onPauseNow?.(() => pauseNow.interrupt());
    ctx.onCredentialSwitch?.(() => pauseNow.interruptSwitch());
    // Issue #1764: the lifecycle signal for epoch startup. It forwards only a genuine (non-pause)
    // abort of ctx.signal; deferred safety retains the listener until terminal disposal,
    // otherwise the finally below removes it.
    const lifecycleAbort = new AbortController();
    const forwardLifecycleAbort = (): void => {
      if (!(ctx.signal?.reason instanceof PauseNowSignal) && !(ctx.signal?.reason instanceof CredentialSwitchSignal)) lifecycleAbort.abort(ctx.signal?.reason);
    };
    if (ctx.signal?.aborted) forwardLifecycleAbort();
    else ctx.signal?.addEventListener("abort", forwardLifecycleAbort, { once: true });
    const lifecycleSignal = ctx.terminalLifecycleSignal
      ? AbortSignal.any([lifecycleAbort.signal, ctx.terminalLifecycleSignal]) : lifecycleAbort.signal;
    this.captureLifecycleSignal = lifecycleSignal;
    const intentAbort = (): void => {
      this.intentFlight?.ctrl.abort(lifecycleSignal.reason);
      for (const flight of this.planFlights) { flight.closed = true; flight.ctrl.abort(lifecycleSignal.reason); }
    };
    lifecycleSignal.addEventListener("abort", intentAbort, { once: true });
    const summaryResultAllowed = (): boolean => currentAuthority.isCurrent() && !lifecycleSignal.aborted
      && !ctx.cancelRequested?.() && !ctx.claimFenced?.();
    const summaryAllowed = (): boolean => this.lifetime.isOpen() && !this.captureOwners && !summaryState.closed && !this.summaryLifecycleClosed
      && !this.switchAdmissionClosed && summaryResultAllowed();
    const summariesOn = isRunSummaryKind(ctx.kind);
    const prdInputP = summariesOn
      ? resolvePrdInput(ctx.issueDescription, ctx.worktreePath, ctx.issueIid, this.log) : undefined;
    const summaryInputs = async () => {
      const admitted = currentAuthority;
      admitted.assertCurrent();
      const prdText = (await prdInputP)?.prdText;
      admitted.assertCurrent();
      return {
        claim: { run_id: ctx.runId, claim_generation: ctx.claimGeneration, secrets: admitted.binding.authMode === "provider" ? { provider: admitted.providerClaim } : { codex: admitted.claim } },
        token: "", model: ctx.summaryModel ?? "", issueTitle: ctx.issueTitle,
        issueBody: ctx.issueDescription, prdText,
      };
    };
    // Invalidate the current plan-summary flight and latched result. Does not reopen
    // summaryLifecycleClosed; returns the new generation.
    const supersedePlanSummary = (): number => {
      const generation = ++planGeneration;
      if (this.planFlight) { this.planFlight.closed = true; this.planFlight.ctrl.abort(); }
      latestPlanSummary = undefined;
      return generation;
    };
    const beginPlanSummary = (): ((planMd: string) => Promise<void>) => {
      const generation = supersedePlanSummary();
      // A later accepted candidate may start fresh after a refused capture/switch.
      this.summaryLifecycleClosed = false;
      // The callback belongs to the credential authority current when it was created: after a switch
      // replaces it, this retired callback must not start work (summaryInputs reads the live authority).
      const admittedAuthority = currentAuthority;
      const authorityCurrent = (): boolean => currentAuthority === admittedAuthority;
      let flight: CodexExecutor["planFlight"];
      return planMd => {
        if (flight) return flight.done;
        if (!summariesOn || !authorityCurrent() || !summaryAllowed() || generation !== planGeneration) return Promise.resolve();
        flight = { ctrl: new AbortController(), done: Promise.resolve(), delivered: false,
          abandoned: false, closed: false, generation };
        const owned = flight;
        this.planFlight = owned;
        this.planFlights.add(owned);
        const allowed = (): boolean => authorityCurrent() && summaryAllowed() && generation === planGeneration
          && this.planFlight === owned && !owned.closed && !owned.abandoned && !owned.ctrl.signal.aborted;
        owned.done = (async () => {
          try {
            if (!allowed()) return;
            const inputs = await summaryInputs();
            if (!allowed()) return;
            const skip: { reason?: SummarySkipReason } = {};
            const result = await this.summaryRunner.generatePlanSummary({
              ...inputs, planMd, signal: AbortSignal.any([lifecycleSignal, owned.ctrl.signal]),
              // Issue #5115: told only by a provider-bound pass; once per model for the claim.
              onProviderEffortNotice: this.providerEffortNotifier(ctx),
              onSkip: reason => { skip.reason = reason; },
              // Spend observed during bounded settlement counts even after close/abort; only
              // abandonment, a fence or a superseding flight drops it (as for the intent pass).
              onUsage: usage => {
                if (owned.delivered || owned.abandoned || this.planFlight !== owned
                  || generation !== planGeneration || ctx.claimFenced?.()) return;
                owned.delivered = true;
                ctx.emit({ kind: "summary_usage", agent: "worker", payload: { pass: "plan", model_usage: usage } });
              },
            });
            if (!result) {
              // Issue #3248 M3: one visible note under the same guards as the post it replaces.
              if (skip.reason && allowed()) ctx.emit({ kind: "status", agent: "worker", payload: summarySkipPayload("plan", skip.reason) });
              return;
            }
            if (!allowed()) return;
            // PRD #4416 M2: the generated summary and the plan text leave the worker redacted, like every
            // other agent-derived payload; the redacted value is also what the terminal report carries.
            const safe = redactPlanSummary(result, ctx.redactText);
            await this.opts.client.postPlanSummary(ctx.runId, {
              ...safe, plan_md: (ctx.redactText?.(planMd) ?? planMd).replaceAll("\u0000", ""),
            });
            if (allowed()) latestPlanSummary = safe;
          } catch (error) {
            this.log.warn("plan summary hook failed", { run_id: ctx.runId, error: errMessage(error) });
          } finally { this.planFlights.delete(owned); }
        })();
        return owned.done;
      };
    };
    const installAbort = new AbortController();
    // Exact claim-leg fact: only the ordinary installer finisher may mint it.
    // Injected installDeps models processless work; production must prove real roots.
    let installerCleanupClean = true;
    const installState = createRunLaneInstallerReconcile(
      lifecycleSignal,
      {
        runId: ctx.runId, client: this.opts.client, binding, registerToken,
        assertCurrent: authority.assertCurrent,
        committed: committedGeneration, isVaultLocked: () => pauseNow.vaultLock.latched,
      },
      this.deps.timeoutNow,
      installAbort,
      () => installerCleanupClean,
    );
    // Execution lifetime: planning, helper prompt evaluation and provider-epoch
    // recreation cannot consume or reset the first ordinary owner dispatch.
    let interruptedOwnerDispatched = false;
    this.depsInstall = installState;
    const settleInstall = async (): Promise<void> => { await this.settleDepsInstall(undefined, undefined, installState); };
    const forwardInstallAbort = (): void => {
      if (!(ctx.signal?.reason instanceof PauseNowSignal)) installAbort.abort(ctx.signal?.reason);
    };
    if (ctx.signal?.aborted) forwardInstallAbort();
    else ctx.signal?.addEventListener("abort", forwardInstallAbort);
    let epochIndex = 0;
    const epochNamespace = randomUUID();
    let provisionDir: string | undefined;
    // Issue #1598: the run's ONE command cache (a `--hold-cache` process as the command uid),
    // or undefined when none is held. Settled exactly once at the run's TERMINAL registry
    // teardown (see settleCommandCache below), never earlier, because post-run durability
    // sinks can still launch command-identity boundary processes carrying its env.
    let runCache: HeldRunCommandCache | undefined;
    // `deadlineAt` (epoch ms) is the terminal dispose's own deadline: each wait is capped
    // to what remains of it (never below MIN_CACHE_SETTLE_WAIT_MS), so the settle cannot
    // hold the dispose past its budget by the full configured bound. An expired wait is
    // "pending": the holder (or remover) is not killed and finishes on its own; a cache
    // it leaves behind is the startup reaper's.
    const settleCommandCache = async (deadlineAt?: number): Promise<void> => {
      if (runCache === undefined) return;
      const capped = (configured: number): number =>
        deadlineAt === undefined ? configured : Math.min(configured, Math.max(MIN_CACHE_SETTLE_WAIT_MS, deadlineAt - Date.now()));
      await runCache.settle(
        this.log,
        this.deps.removeCommandCache ?? ((token: string, timeoutMs: number) => removeCommandCache(token, { timeoutMs })),
        {
          releaseMs: capped(this.deps.cacheReleaseTimeoutMs ?? DEFAULT_CACHE_RELEASE_TIMEOUT_MS),
          removeMs: capped(this.deps.cacheRemoveTimeoutMs ?? DEFAULT_REMOVE_CACHE_TIMEOUT_MS),
        },
      );
    };
    let bodyFailed = false;
    try {
      // INITIALIZATION (trust boundary): materialize the SHARED provisioning root and a FRESH
      // per-run HOME BEFORE anything (a devbox/nix subprocess with HOME=provisionHomeDir) can
      // touch them. The recursive mkdir ensures the SHARED root exists: a non-root entrypoint
      // skips the `mkdir -p /data/agent-home` block (entrypoint.sh:109 vs :207-208) and
      // `ensureCodexSharedDirectory` (and thus `prepareCodexRunHome`) uses a NON-recursive mkdir, so a
      // fresh-PVC/zero-package run would otherwise ENOENT (mirrors sdk-executor.ts:820-826). It
      // creates only the PARENT (`provisionHomeDir` === dirname(homeRoot) in production), never
      // the per-run home itself, so the create-only gid repair still fires. `prepareCodexRunHome`
      // then creates the fresh per-run home (created=true → repair → worker:runner 3770) BEFORE
      // devbox materializes it with the wrong (inherited) gid. Gated on the same
      // `providerLaunchInjected()` production gate the per-epoch prepare uses, so injected
      // launcher tests keep owning their synthetic filesystem.
      if (!this.providerLaunchInjected()) {
        await fs.mkdir(this.provisionHomeDir, { recursive: true });
        await prepareCodexRunHome(this.homeRoot);
      }
      ctx.ciEvidence = await ctx.prepareCIEvidence?.();
      // Provision the run's tool packages ONCE (PRD #18; SHARED across every epoch — the forge/
      // memory budget counters a per-epoch rebuild would reset). A tier-1 failure throws
      // REASON_PROVISION_FAILED, which this try's finally then cleans up after. Injected via
      // `deps.provisionRunTools` so a unit test stubs it. The provisioning HOME (`provisionHomeDir`)
      // + root (`provisionRoot`) are the SHARED worker-lifetime paths (PRD #42 Decision 5), NOT the
      // per-run `homeRoot` — a devbox/nix subprocess sets HOME to `provisionHomeDir`, so pointing it
      // at the shared root keeps warm-start state from fragmenting per run AND stops it from
      // materializing the per-run HOME with the wrong gid (matching sdk-executor).
      const provisionRunToolsFn = this.deps.provisionRunTools ?? provisionRunTools;
      this.assertCaptureAdmission(setupRevision);
      const provisionAbort = new AbortController();
      this.provisionAbort = provisionAbort;
      const provisionSignal = AbortSignal.any([provisionAbort.signal, lifecycleSignal]);
      const provisionRegistry = new ExecutionRegistry(newLocalExecutionEpoch(0), this.lifetime);
      const provisionRegistries = new Set([provisionRegistry]);
      let provisionClean = false;
      let provisionDeadlineAt = Date.now() + 10 * 60_000;
      this.provisionDeadline = deadlineAt => { provisionDeadlineAt = Math.min(provisionDeadlineAt, deadlineAt); };
      const provisionRemaining = () => Math.max(0, Math.min(provisionDeadlineAt - Date.now(),
        this.captureCleanupRemaining?.() ?? Infinity));
      const provisionGuard = () => {
        this.assertCaptureAdmission(setupRevision);
        provisionSignal.throwIfAborted();
        if (provisionRegistry.isPoisoned()) throw new Error("provision cleanup unconfirmed");
      };
      const refuseProvision = async (): Promise<never> => {
        throw new TrustedExecutionRefusal("provision has no boundary authority");
      };
      let provisionDone: Promise<Awaited<ReturnType<typeof provisionRunTools>>> | undefined;
      const provisionFacade = createCodexExecutionSafety(provisionRegistry, refuseProvision, refuseProvision, async (deadlineAt) => {
        provisionDeadlineAt = Math.min(provisionDeadlineAt, deadlineAt);
        provisionAbort.abort();
        await provisionDone?.catch(() => undefined);
        if (!provisionClean) throw new TrustedExecutionRefusal("provision cleanup unconfirmed");
      });
      const disposeProvision = provisionFacade.dispose.bind(provisionFacade);
      provisionFacade.dispose = async (request) => {
        provisionDeadlineAt = Math.min(provisionDeadlineAt, Date.now() + Math.max(0, request.deadlineMs));
        provisionAbort.abort();
        await provisionDone?.catch(() => undefined);
        return disposeProvision({ ...request, deadlineMs: provisionRemaining() });
      };
      provisionDone = this.trackEpochSetup(async () => {
        this.unverifiedEpochRegistries.add(provisionRegistry);
        this.epochSafeties.set(provisionRegistry, provisionFacade);
        this.safety = provisionFacade;
        try {
          return await provisionRunToolsFn(ctx, {
            provisionRoot: this.provisionRoot, homeDir: this.provisionHomeDir, log: this.log,
            ...(this.opts.dirKey === undefined ? {} : { dirKey: this.opts.dirKey }),
            provision: (input, deps) => {
              provisionGuard();
              const source = { ...process.env };
              return provisionTools(input, { ...deps, processEnv: source, signal: provisionSignal,
                run: async (command, args, opts) => {
                  provisionGuard();
                  const request = prepareSupervisedProvision(command, args, opts, input, source, provisionSignal, provisionGuard);
                  provisionDeadlineAt = Date.now() + request.timeoutMs;
                  const startupCleanup = Object.freeze({ attempt: Object.freeze({}), hardDeadlineAt: provisionDeadlineAt });
                  const verified = watchStartupCleanup(startupCleanup);
                  const reservation = provisionRegistry.reserveLaunch("command");
                  if (reservation.kind !== "reserved") throw new Error("provision admission closed");
                  let handle: CodexProvisionRootHandle;
                  try {
                    handle = await (this.deps.launchCodexProvisionRootForTest ?? launchCodexProvisionRoot)(request, { startupCleanup });
                  } catch (error) {
                    const classification = classifyCodexLaunchFailure(error);
                    if (!verified(error) && classification !== "profile_quarantine" && !classification.startsWith("spawn_")) {
                      provisionRegistry.markLaunchCleanupUnconfirmed();
                    }
                    provisionRegistry.cancelReservation(reservation.reservation);
                    // Static diagnostics prevent network-looking startup errors from authorizing retries.
                    throw new Error("provision startup failed");
                  }
                  const root = registeredRoot({ ...handle, dispose: (budget) =>
                    handle.dispose(Math.min(budget ?? Infinity, provisionRemaining())) }, "command", this.log);
                  const admitted = provisionRegistry.registerRoot(reservation.reservation, root);
                  if (!admitted.ok) provisionRegistry.retainRejectedRoot(reservation.reservation, root);
                  let cleanup: Promise<boolean> | undefined;
                  const stop = () => cleanup ??= provisionRegistry.reapRoot(root, provisionRemaining())
                    .then(outcome => outcome.ok, () => false);
                  let workerStopped = false;
                  let stopped!: () => void;
                  const stoppedPromise = new Promise<void>(resolve => { stopped = resolve; });
                  const abort = () => { workerStopped = true; stopped(); void stop(); };
                  provisionSignal.addEventListener("abort", abort, { once: true });
                  try {
                    if (!admitted.ok) throw new Error("provision root admission failed");
                    if (provisionSignal.aborted) abort();
                    if (handle.outputFailure) { abort(); throw handle.outputFailure; }
                    const exit = await Promise.race([
                      handle.waitChild(provisionRemaining()),
                      stoppedPromise.then(() => { throw new Error("provision stopped"); }),
                      handle.whenOutputFailed.then(error => { abort(); throw error; }),
                    ]);
                    if (!await stop() || provisionRegistry.isPoisoned()) throw new Error("provision cleanup unconfirmed");
                    const output = handle.output();
                    if (workerStopped) throw Object.assign(new Error("provision stopped"), { killed: true, signal: "SIGKILL" });
                    if (exit.code !== 0) throw Object.assign(new Error("devbox command failed"), output, { code: exit.code });
                    return output;
                  } catch (error) {
                    if (error instanceof SupervisedChildExitTimeoutError) workerStopped = true;
                    const clean = await stop();
                    if (!clean || provisionRegistry.isPoisoned()) {
                      provisionRegistry.markLaunchCleanupUnconfirmed();
                      throw new Error("provision cleanup unconfirmed");
                    }
                    if (workerStopped) throw Object.assign(new Error("provision stopped"), { killed: true, signal: "SIGKILL" });
                    throw error;
                  } finally {
                    await stop();
                    provisionSignal.removeEventListener("abort", abort);
                  }
                },
              });
            },
          });
        } finally {
          // Direct registry finisher: capture joins this promise before taking any safety queue.
          // One registry pass attempts all siblings even if an earlier root failed.
          let drained = false;
          try {
            const closed = await provisionRegistry.quiesceChildren(provisionRemaining());
            if (closed.kind === "quiescent") drained =
              (await provisionRegistry.reapProcesses(provisionRemaining(), closed.epoch)).kind === "observed_empty";
          } catch { /* Disposal still owns every returned root. */ }
          try {
            const disposed = await provisionRegistry.disposeTools(provisionRemaining());
            provisionClean = drained && provisionRegistry.acceptsTerminalDisposal(disposed) && !provisionRegistry.isPoisoned();
          } catch { provisionClean = false; }
          if (provisionClean) {
            this.unverifiedEpochRegistries.delete(provisionRegistry);
            this.epochSafeties.delete(provisionRegistry);
            if (this.safety === provisionFacade) this.safety = undefined;
          }
        }
      }, provisionRegistries);
      const provisioned = await provisionDone.finally(() => {
        // Also clear a setup rejected by trackEpochSetup before its action entered.
        if (this.provisionAbort === provisionAbort) {
          this.provisionAbort = undefined;
          this.provisionDeadline = undefined;
        }
      });
      // Tier degradation may return an empty env even after unknown native startup.
      if (!provisionClean) throw new TrustedExecutionRefusal("provision cleanup unconfirmed");
      provisionDir = provisioned.provisionDir; // removed in the terminal finally (best-effort)
      this.assertCaptureAdmission(setupRevision);
      let installDeps = this.deps.installDeps;
      if (!installDeps) {
        installerCleanupClean = false;
        const registry = new ExecutionRegistry(newLocalExecutionEpoch(0), this.lifetime);
        let admissionOpen = true;
        // Discovery and the sequential manager count are bounded by installJsDeps.
        // Every root also spends its original command deadline, never a renewed wait.
        const installationDeadlineAt = Date.now() + MAX_PROJECT_DIRS * DEFAULT_INSTALL_TIMEOUT_MS;
        let cleanupDeadlineAt = installationDeadlineAt;
        const remaining = () => Math.max(0, Math.min(cleanupDeadlineAt - Date.now(),
          this.captureCleanupRemaining?.() ?? Infinity));
        const refuse = async (): Promise<never> => {
          throw new TrustedExecutionRefusal("installer has no boundary authority");
        };
        const facade = createCodexExecutionSafety(registry, refuse, refuse, async (deadlineAt) => {
          if (!await installState.settle(deadlineAt)) {
            throw new TrustedExecutionRefusal("installer cleanup proof unavailable");
          }
        });
        // Publish before discovery can launch and before the provider facade exists.
        this.unverifiedEpochRegistries.add(registry);
        this.epochSafeties.set(registry, facade);
        this.safety = facade;
        const dispose = facade.dispose.bind(facade);
        facade.dispose = (request) => {
          admissionOpen = false;
          installAbort.abort();
          const deadlineAt = Date.now() + Math.max(0, request.deadlineMs);
          return (async () => {
            // The finisher disposes the registry directly: never join its own facade.
            await installState.settle(deadlineAt);
            return dispose({ ...request, deadlineMs: Math.max(0, deadlineAt - Date.now()) });
          })();
        };
        const execute = (baseEnv: NodeJS.ProcessEnv): InstallExec => async (command) => {
          const guard = () => {
            this.assertCaptureAdmission(setupRevision);
            if (!admissionOpen) throw new TrustedExecutionRefusal("installer admission closed");
            installAbort.signal.throwIfAborted();
            command.signal?.throwIfAborted();
          };
          const request = prepareSupervisedInstall(command, baseEnv, guard);
          guard();
          cleanupDeadlineAt = Math.min(installationDeadlineAt, Date.now() + command.timeoutMs);
          const hardDeadlineAt = cleanupDeadlineAt;
          const startupCleanup = Object.freeze({ attempt: Object.freeze({}), hardDeadlineAt });
          const verified = watchStartupCleanup(startupCleanup);
          const reservation = registry.reserveLaunch("command");
          if (reservation.kind !== "reserved") return { ok: false, detail: "installer admission closed" };
          let handle: CodexRootHandle;
          try {
            handle = await (this.deps.launchCodexInstallerRootForTest ?? launchCodexInstallerRoot)(
              request, { startupCleanup });
          } catch (error) {
            const classification = classifyCodexLaunchFailure(error);
            const unstarted = classification === "profile_quarantine" || classification.startsWith("spawn_");
            if (!verified(error) && !unstarted) registry.markLaunchCleanupUnconfirmed();
            registry.cancelReservation(reservation.reservation);
            return { ok: false, detail: "installer startup failed" };
          }
          const commandRemaining = (budget = Infinity) => Math.max(0, Math.min(budget,
            hardDeadlineAt - Date.now(), this.captureCleanupRemaining?.() ?? Infinity));
          const root = registeredRoot({
            ...handle,
            dispose: (budget) => handle.dispose(commandRemaining(budget)),
          }, "command", this.log);
          const registered = registry.registerRoot(reservation.reservation, root);
          if (!registered.ok) registry.retainRejectedRoot(reservation.reservation, root);
          // One full-root cleanup owner, shared by abort and normal completion.
          let cleanup: Promise<void> | undefined;
          const stop = (): Promise<void> => cleanup ??= root.dispose(commandRemaining()).catch(() => {
            registry.markLaunchCleanupUnconfirmed();
          });
          const abort = () => { void stop(); };
          command.signal?.addEventListener("abort", abort, { once: true });
          let ok = false;
          try {
            handle.transport.stdin?.on("error", () => undefined);
            handle.transport.stdin?.end();
            handle.transport.stdout?.resume();
            handle.transport.stderr?.resume();
            if (!registered.ok || command.signal?.aborted) await stop();
            else {
              const exit = await handle.waitChild(commandRemaining());
              ok = exit.code === 0;
            }
          } catch { /* Short status only; never expose manager output or error text. */ }
          finally {
            await stop();
            command.signal?.removeEventListener("abort", abort);
          }
          const clean = !registry.isPoisoned();
          return { ok: ok && clean && !command.signal?.aborted, detail: command.signal?.aborted ? "cancelled"
            : !clean ? "installer cleanup unconfirmed" : ok ? "exit 0" : "failed" };
        };
        installDeps = (root, env, options) => {
          const capturedBaseEnv = { ...env };
          return installJsDeps(root, env, { ...options, exec: execute(capturedBaseEnv) });
        };
        const boundInstall = installDeps;
        installDeps = async (root, env, options) => {
          try { return await boundInstall(root, env, options); }
          finally {
            admissionOpen = false;
            let drained = false;
            try {
              const closed = await registry.quiesceChildren(remaining());
              if (closed.kind === "quiescent") {
                drained = (await registry.reapProcesses(remaining(), closed.epoch)).kind === "observed_empty";
              }
            } catch { /* Attempt disposal even after an unsuccessful observation. */ }
            try {
              const disposed = await registry.disposeTools(remaining());
              installerCleanupClean = drained && registry.acceptsTerminalDisposal(disposed) && !registry.isPoisoned();
            } catch { installerCleanupClean = false; }
            if (installerCleanupClean) {
              this.unverifiedEpochRegistries.delete(registry);
              this.epochSafeties.delete(registry);
              if (this.safety === facade) this.safety = undefined;
            }
          }
        };
      }
      installState.promise = startDepsInstall(ctx, this.log, this.homeRoot, provisioned.toolEnv, installAbort.signal, installDeps)
        .then((result) => { installState.result = result; return result; });

      // The SCRUBBED command-identity env — NOTHING from process.env (cross-root credential
      // boundary). The FIXED toolchain+system PATH comes first; the run's allowlisted provisioned
      // toolEnv (PATH appended, NIX_SSL_CERT_FILE/LOCALE_ARCHIVE folded) rides in without ever
      // overwriting a boundary literal or a PROTECTED_ENV_KEYS member. Built ONCE and shared by
      // every epoch's command + fileop effect surfaces (the roots are per-epoch; the env is not).
      // Issue #1716: the command identity (runner-cmd) does not own the runner-owned checkout,
      // so git refuses it as "dubious ownership" unless safe.directory trusts it. Trust ONLY this
      // run's canonical checkout, via worker-set command-line-scope config (see
      // withCommandGitTrust). Composed HERE, never in commandEffectSpec: the post-run
      // boundary sink shares that function and must keep its own gitEnv() untouched.
      // PRD #4416 M2: the set of variables the builder injects, computed once per executor run after provisioning:
      // each prompt site reads ctx.injectedRunEnv, and the builder folds exactly this set (RunEnvInjection.set).
      const runEnvSet = ctx.runEnv && ctx.runEnv.length > 0
        ? commandRunEnvInjected(ctx.runEnv, this.deps.commandTmpdir ?? "/tmp", provisioned.toolEnv)
        : undefined;
      if (runEnvSet) ctx.injectedRunEnv = runEnvSet.injected;
      const commandEnv: NodeJS.ProcessEnv = withCommandGitTrust(
        buildCommandEnv(
          this.deps.commandTmpdir ?? "/tmp",
          provisioned.toolEnv,
          this.opts.dockerWiring?.dockerHost,
          // Issue #3907: every model command runs under `commandSandbox` (makeDefaultSpawnCommand);
          // only the fileop root is forced to "required" for cross_check, and it runs no browser.
          commandSandbox === "off",
          ctx.runEnv && runEnvSet
            ? { vars: ctx.runEnv, set: runEnvSet, onDrop: (name, rule) => ctx.emit({ kind: "status", agent: "worker", payload: { text: runEnvDropText(name, rule) } }) }
            : undefined,
        ),
        await canonicalCheckoutPath(worktreePath),
      );

      // Issue #1598: hold ONE per-run command cache BEFORE any command root can launch (the
      // epoch-0 fileop root below launches first but never gets the cache). Under the uid split only (the cache root
      // exists only there), or through the injected test seam. A failed start is not a run
      // failure: commands then get no cache variables (Go/npm fall back to a cold cache
      // inside the per-command private tmp, which the supervisor still cleans).
      const startCacheHolder = this.deps.startCacheHolder
        ?? (uidSplitActive() ? (token: string, opts?: { onSpawned?(settlement: Promise<CacheCleanupResult>): void }) =>
          startCommandCacheHolder(token, opts ?? {}) : undefined);
      if (startCacheHolder !== undefined) {
        try {
          this.assertCaptureAdmission(setupRevision);
          // Issue #3675: measurement and rotation exist only with a positive budget.
          const budgetBytes = this.deps.commandCacheRunBytes ?? 0;
          const rotation: CacheRotationOptions | undefined = budgetBytes > 0 ? {
            budgetBytes,
            measure: this.deps.measureCommandCache ?? ((token, signal) => measureCommandCache(token, { signal })),
            startHolder: (token, opts) => startCacheHolder(token, opts),
            admitCapture: () => this.assertCaptureAdmission(),
            remove: this.deps.removeCommandCache ?? ((token, timeoutMs) => removeCommandCache(token, { timeoutMs })),
            log: this.log,
            waits: {
              releaseMs: this.deps.cacheReleaseTimeoutMs ?? DEFAULT_CACHE_RELEASE_TIMEOUT_MS,
              removeMs: this.deps.cacheRemoveTimeoutMs ?? DEFAULT_REMOVE_CACHE_TIMEOUT_MS,
            },
            ...(this.deps.cacheMeasureMinIntervalMs === undefined ? {} : { minIntervalMs: this.deps.cacheMeasureMinIntervalMs }),
          } : undefined;
          runCache = new HeldRunCommandCache(await this.trackEpochSetup(() => startCacheHolder(randomUUID())),
            registry => this.completedCaptures.get(registry), this.lifetime, rotation);
        } catch (error) {
          this.log.warn("codex command cache unavailable; commands run without a shared cache", {
            error: errMessage(error),
          });
        }
      }

      // The ONE per-run MCP/forge/memory/findings/skill handler map, SHARED by EVERY epoch's root
      // + child brokers. Built HERE (once per run(), NOT per epoch/turn) because the forge + memory
      // handlers hold per-RUN budget counters a rebuild would reset. render.ts decides WHICH names
      // each role may invoke (root gets forge + memory; a subagent never inherits memory); this map
      // only supplies the handler an already-authorized call routes to.
      const toolHandlers = buildCodexToolHandlers({
        client: this.opts.client,
        runId: ctx.runId,
        claimGeneration: ctx.claimGeneration,
        log: this.log,
        emit: (msg) => ctx.emit(msg),
        redactText: ctx.redactText,
        skills: ctx.skills ?? [],
        ciEvidence: ctx.ciEvidence,
        codeCrossCheck: codeCrossCheckAccess(ctx),
      });

      // The low-level effect launcher, boundary seams and per-sink reconcile/eviction closures —
      // all SHARED across epochs (each epoch's registry-bound safety facade + effect roots are
      // built from these). The `spawnBoundaryRoot` legacy seam is unused by the runner (which
      // drives `spawnBoundaryProcess`); it stays a fail-closed reject stub. The reconcile + eviction
      // closures write the SHARED released-token set and committed-generation cell, so credential
      // state is continuous across a recreation.
      const rawEffectLaunch = this.deps.launchEffectRoot ?? productionEffectLaunch;
      const launchEffectRoot: EffectLaunch = (...args) => this.lifetime.admit(() => rawEffectLaunch(...args));
      const spawnBoundaryRoot: SpawnRootSeam =
        this.deps.spawnBoundaryRoot ??
        ((): Promise<RegisteredRoot> =>
          Promise.reject(new Error("codex boundary-action spawn seam is not wired (the runner drives spawnBoundaryProcess)")));
      const boundaryProcessSpawner = makeBoundaryProcessSpawner(launchEffectRoot, commandSandbox, this.log, runCache);
      const reconcileFor = (owned: CodexEpochAuthority): ReconcileBeforeBoundary => {
        const credentials = installState.forCredentials({
          runId: ctx.runId, client: this.opts.client, binding: owned.binding, registerToken,
          committed: owned.committedGeneration, assertCurrent: owned.assertCurrent,
          isVaultLocked: () => pauseNow.vaultLock.latched,
        });
        return async (request, signal) => {
          owned.assertCurrent(); this.lifetime.assertOpen();
          const deadlineAt = Date.now() + Math.max(0, request.deadlineMs);
          await this.settleOwnedSummariesBeforeCredentials(request.deadlineMs);
          owned.assertCurrent();
          return credentials({ ...request, deadlineMs: Math.max(0, deadlineAt - Date.now()) }, signal);
        };
      };
      // (C, F1) Terminal eviction of tokens released by the POST-RUN sink reconciles. The runner
      // calls safety.dispose after the last durability sink — by which point run()'s finally has
      // already evicted+cleared the DURING-run tokens — so the FINAL epoch's onDispose evicts only
      // the post-run tokens. `clear()` makes it idempotent. SHARED across epochs, but ONLY the
      // FINAL epoch's safety.dispose ever invokes it (an abandoned epoch's dispose tears down its
      // registry directly, WITHOUT this hook, so a mid-run recreation never evicts a live token).
      const evictTokens = (): void => {
        for (const token of releasedTokens) this.log.removeSecret(token);
        releasedTokens.clear();
      };
      // Issue #1598: the same terminal point settles the command cache, AFTER the registry's
      // tools are disposed (safety.dispose runs disposeTools, then this hook) and so after every
      // post-run sink's command-identity boundary process. Cache settlement is idempotent;
      // unknown installer cleanup refuses terminal completion after token/cache cleanup.
      const onTerminalDispose = async (deadlineAt?: number): Promise<void> => {
        ctx.signal?.removeEventListener("abort", forwardLifecycleAbort);
        evictTokens();
        await settleCommandCache(deadlineAt);
        if (!await installState.settle(deadlineAt)) {
          throw new TrustedExecutionRefusal("installer cleanup proof unavailable");
        }
        // Only the exact deferred final pair whose non-registry cleanup succeeded may
        // remain here. Facade identity alone cannot excuse a failed helper cleanup on a
        // predecessor that still owns this.safety. The safety wrapper separately verifies
        // the registry disposal witness after this hook returns.
        for (const registry of this.unverifiedEpochRegistries) {
          const final = this.deferredFinal;
          if (final?.registry !== registry || final.safety !== this.safety ||
              this.epochSafeties.get(registry) !== final.safety) {
            throw new TrustedExecutionRefusal("prior Codex epoch cleanup unproven");
          }
        }
      };

      // The per-run state every epoch is built from. Everything here is SHARED and closed over
      // ONCE; startProviderEpoch mints only the per-epoch registry/safety/harness/effect roots +
      // its own fresh credential + owned HOME on top of it.
      const claimRedact = ctx.redactText ?? ((s: string): string => s);
      let shared: EpochSharedContext = {
        repoInstructions,
        provider,
        authority,
        vaultLock: pauseNow.vaultLock,
        settleDepsInstall: settleInstall,
        worktreePath,
        storeDir,
        homeRoot: this.homeRoot,
        boundaryDeadlineMs,
        childTurnDeadlineMs: this.childTurnDeadlineMs(),
        commandEnv,
        commandSandbox,
        // D6 (PRD #1287, user-approved 2026-09-12): carry the trusted provider-HOME prefix into
        // the shell/file screener so a literal read of a provider-owned credential file UNDER
        // codex-data/ is DENIED before the command launcher, not left to OS containment. The
        // absence of CODEX_HOME from the command env does NOT protect a known absolute path, so
        // the prefix is what closes the literal-resolved-path form. `homeRoot/codex-data/` is a
        // STATIC parent of every `<namespace>-epoch-*/codex` owned HOME (startProviderEpoch, below), so the
        // trailing-separator prefix survives epoch recreation and reaches child turns via this
        // same object threaded through delegation.ts — no per-epoch rebuild is needed.
        //
        // KNOWN bare-directory boundary: the trailing `path.sep` guards the credential FILES under
        // codex-data/; a reference to the bare directory string with NO trailing separator is
        // intentionally not matched (it discloses no secret) and policy is not widened to catch
        // it. The provision root (dirname(homeRoot)/provision) and codex-session-store are
        // deliberately NOT added, and no `$CODEX_HOME` literal is used (D6 forbids paths derived
        // from model arguments).
        screenPolicy: { dockerWired: this.opts.dockerWiring?.dockerHost !== undefined, extraSecretPaths: [path.join(this.homeRoot, "codex-data") + path.sep, ...(this.opts.workerSecretPaths ?? [])] },
        toolHandlers,
        registerToken,
        // Issue #1583: BOTH secret sets are scrubbed before a projection is bounded — the claim
        // secrets (ctx.redactText, the batcher's set) and the runtime-released Codex tokens.
        scrubProjected: (s: string): string => claimRedact(makeTextRedactor([...releasedTokens])(s)),
        launchEffectRoot,
        spawnBoundaryRoot,
        boundaryProcessSpawner,
        reconcile: reconcileFor(authority),
        onTerminalDispose,
        commandCache: runCache,
        // One accountant for this executor claim leg. Internal provider epochs share its cumulative;
        // a later worker claim gets a new accountant and a new explicit init lineage.
        accountant: new CodexUsageAccountant(),
        phaseTransition: this.phaseTransition,
        lifecycleSignal,
        selection: { current: undefined },
      };

      // Build the FIRST provider epoch (epoch 0): eager fresh credential release (fail-closed),
      // the registered fileop/command root, the app-server auth session on that token, the safety
      // facade, the phase brokers and the provider harness. `this.safety` is hot-swapped to the
      // current epoch's facade so the runner's durability sinks (which re-read executor.safety
      // fresh on every call) always reap the LIVE provider root. epoch 0 resumes ctx.sessionId (a
      // cross-worker resume) or starts a fresh session. `lastSessionId` tracks the most recent
      // turn's session id so a recreated epoch resumes the RIGHT thread.
      let lastSessionId = ctx.sessionId ?? undefined;
      let resolvedImplementationSelection: ReturnType<typeof resolveAgentSelection> | undefined;
      // Rebuild from current claim/selection/lifecycle, never a stale planning dispatch.
      const currentImplementationRequest = (): RunTurnRequest | undefined => {
        const intent = shared.phaseTransition.current;
        const implementation = !!intent || resolvedImplementationSelection !== undefined ||
          ctx.planApproved === true || this.lastRootRequest?.phase === "implement";
        const sessionId = intent?.pending ? intent.threadId : epoch?.harness.rootThreadId ?? lastSessionId;
        if (!implementation || !sessionId) return undefined;
        return this.buildRunRequest(ctx, "implement", "", sessionId, lifecycleSignal,
          shared.selection.current, shared.repoInstructions);
      };
      const preparePendingImplementation = async (): Promise<void> => {
        const request = currentImplementationRequest();
        if (request) {
          try {
            lastSessionId = await epoch!.harness.prepareRootAndThread(request, { verifyPhaseModel: true });
          } catch (error) {
            if (error instanceof CodexResumeError) throw new PhaseSwitchUnverifiedError("malformed", {}, {});
            throw error;
          }
        }
      };
      const saveRollout = (): Promise<UsableSavedRollout> => {
        const admitted = currentAuthority;
        const captured = epoch;
        const sessionId = captured?.harness.rootThreadId ?? lastSessionId;
        const revision = this.captureRevision;
        const guard = (): void => {
          admitted.assertCurrent();
          this.assertCaptureAdmission(revision);
          if (this.liveRolloutSave !== saveRollout || epoch !== captured
            || (captured?.harness.rootThreadId ?? lastSessionId) !== sessionId || lifecycleSignal.aborted
            || ctx.claimFenced?.() || ctx.cancelRequested?.()) throw new Error("retired rollout save");
        };
        return this.withCaptureOwnership(async (): Promise<UsableSavedRollout> => {
          try {
            guard();
            if (!captured || !sessionId) return { kind: "failed", reason: "missing_session" };
            // Read the sink's current copy only after acquiring ownership. The ordinary
            // sink can start independently of captureTail, including during our own copy.
            if (!beforeReapPersist && !reapedSinceLastPersist) await captured.persistUsableSession();
            guard();
            const pending = beforeReapPersist;
            const saved = reapedSinceLastPersist;
            if (pending) await pending;
            const guardCopy = (): void => {
              guard();
              // One join is bounded; a changed copy/flag fails closed rather than retrying
              // indefinitely or inspecting a generation whose copy is still outstanding.
              if (beforeReapPersist !== pending || reapedSinceLastPersist !== saved
                || (saved && !pending)) throw new Error("rollout copy changed");
            };
            guardCopy();
            const presence = await this.sessionStore.inspectSession(storeDir, sessionId);
            guardCopy();
            return presence === "present" ? { kind: "usable", sessionId }
              : { kind: "failed", reason: "session_unavailable" };
          } catch {
            return { kind: "failed", reason: "save_unproven" };
          }
        });
      };
      this.liveRolloutSave = saveRollout;
      const wallMs = this.deps.wallMs ?? (ctx.config?.run_timeout_seconds ? ctx.config.run_timeout_seconds * 1000 : DEFAULT_WALL_MS);
      const wall: RunWall = { remainingMs: wallMs, maxServedMs: wallMs, claimMs: wallMs };
      let silentRecoveryRemainingMs = OWNER_REVISION_RECOVERY_MS;
      let silentRecoveryStop: PlanRevisionRecoveryStoppedError | undefined;
      let silentRevision: { cause: TransientRecoveryError; needsRebuild: boolean; charging: boolean;
        checkedAt: number; ownerWaiting?: boolean } | undefined;
      const chargeSilentRecovery = (): void => {
        if (!silentRevision?.charging || silentRevision.ownerWaiting) return;
        const now = Date.now();
        silentRecoveryRemainingMs -= Math.max(0, now - silentRevision.checkedAt);
        silentRevision.checkedAt = now;
      };
      const remainingSilentWall = (): number => {
        chargeSilentRecovery();
        return Math.max(0, silentRecoveryRemainingMs);
      };
      const observeOwnerWait: PlanRevisionOwnerWaitObserver = waiting => {
        if (!silentRevision?.charging) return;
        if (waiting) chargeSilentRecovery();
        else silentRevision.checkedAt = Date.now();
        silentRevision.ownerWaiting = waiting;
      };
      wall.checkRevisionRecovery = () => {
        if (remainingSilentWall() > 0) return;
        if (!silentRecoveryStop) {
          // Announced only where the stop leaves the revision: cleanup may still prove unverified.
          silentRecoveryStop = new PlanRevisionRecoveryStoppedError(
            "plan revision recovery reached its time limit; this attempt stopped and its work is kept");
        }
        throw silentRecoveryStop;
      };
      const routeSilentInterruption = (expired = false, checkRecovery = true): void => {
        if (!silentRevision?.charging && !expired) return;
        if (expired) silentRecoveryRemainingMs = 0;
        const pending = this.pendingInterruption(ctx, pauseNow, wall, checkRecovery);
        if (pending === REASON_CANCEL) throw new Error(REASON_CANCEL);
        if (pending === REASON_SWITCH) throw new CredentialSwitchSignal();
        if (pending === REASON_PAUSE) throw new PauseNowSignal();
      };
      // At teardown boundaries, give the source hook a chance to observe an owner
      // verdict that arrived while disposal was consuming the remaining allowance.
      const checkOwnerVerdictAtRecoveryExpiry = async (): Promise<boolean> => {
        routeSilentInterruption(false, false);
        if (remainingSilentWall() > 0) return false;
        await ctx.beforePlanRevisionTurn?.(observeOwnerWait, remainingSilentWall);
        return true;
      };
      let completionAttempted = false;
      const completion = { history: new CompletionHistory(), attempted: () => completionAttempted };
      this.epochAdmission = (checkRecovery = true) => {
        currentAuthority.assertCurrent();
        this.assertSwitchAdmission(currentAuthority);
        this.assertCaptureAdmission();
        // Capture continuation adds this fence. Ordinary epoch startup retains its
        // established approval/installer interruption routing.
        if (this.captureRevision === 0 && !silentRevision) return;
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
        if (ctx.claimFenced?.() || lifecycleSignal.aborted) throw new CodexRequestFailure("parent_abort");
        const pending = this.pendingInterruption(ctx, pauseNow, wall, checkRecovery);
        if (pending === REASON_CANCEL) throw new Error(REASON_CANCEL);
        if (silentRevision && pending === REASON_PAUSE) throw new PauseNowSignal();
        if (pauseNow.vaultLock.latched) throw new CodexCredentialDeferredError();
        if (pauseNow.pending || ((epochIndex > 0 || this.captureRevision > 0 || silentRevision !== undefined)
          && (pending === REASON_PAUSE || pending === REASON_WALL))) throw new PauseNowSignal();
      };
      this.epochSourceAdmission = async (forProviderLaunch = false) => {
        if (!silentRevision) return;
        // Controls only: the hook must see an owner verdict queued as the allowance ran out.
        if (silentRevision.charging) this.epochAdmission?.(false);
        const outcome = await ctx.beforePlanRevisionTurn?.(
          silentRevision.charging ? observeOwnerWait : undefined,
          silentRevision.charging ? remainingSilentWall : undefined);
        // Ownership probes await network I/O; check controls before honoring expiry.
        if (outcome === "wall") silentRecoveryRemainingMs = 0;
        this.epochAdmission?.();
        // Construction finishes before the lazy provider launch proves its source.
        if (forProviderLaunch) silentRevision.charging = false;
      };
      this.assertCaptureAdmission(setupRevision);
      epoch = await this.withCaptureOwnership(async () => {
        epoch = await this.startProviderEpoch(ctx, shared, lastSessionId, epochNamespace, epochIndex, { persistAfterLaunchOnly: true });
        this.safety = epoch.safety;
        return epoch;
      });

      const suspendEpoch = async (bounds: import("../codex-switch-coordinator.js").SwitchBounds): Promise<CodexSuspendedEpoch> => {
        bounds.guard();
        const ownedAuthority = currentAuthority;
        if (ownedAuthority.binding.authMode === "provider") throw new TrustedExecutionRefusal("provider_lane_unsupported");
        const capturedReconcile = shared.reconcile;
        ownedAuthority.assertCurrent();
        this.assertCaptureAdmission();
        if (this.switchAdmissionClosed || pauseNow.activeTurnTrip || !epoch)
          throw new TrustedExecutionRefusal("Codex switch requires a settled live boundary");
        const captured = epoch;
        const revision = this.captureRevision;
        let retired = false;
        let reopened = false;
        let saved: string | undefined;
        let reaped = false;
        let replacement: CodexEpochAuthority | undefined;
        let prepared = false;
        let preparationStarted = false;
        let replacementRefresh: import("./appserver-auth.js").CodexAuthSuspensionLease | undefined;
        let freshStarted = false;
        let resumeRefused = false;
        const current = (): void => {
          bounds.guard();
          ownedAuthority.assertCurrent();
          this.assertCaptureAdmission(revision);
          if (this.liveEpochSuspension !== suspendEpoch || epoch !== captured ||
              lifecycleSignal.aborted || ctx.claimFenced?.() || ctx.cancelRequested?.() ||
              retired || reopened)
            throw new TrustedExecutionRefusal("retired Codex switch boundary");
        };
        current();
        const summaryWasClosed = this.summaryLifecycleClosed;
        // This gate is independent of captureRevision and leaves A's root and scope intact.
        this.switchAdmissionClosed = true;
        // Ordinary checkpoint reap has already saved A and closed its transport. Only
        // that closed epoch with every root reaped may bypass live auth health checks.
        const alreadyReaped = reapedSinceLastPersist;
        const assertReaped = (): void => {
          if (!reapedSinceLastPersist || !["closed", "disposed"].includes(captured.registry.state()) ||
              captured.registry.isPoisoned() || !captured.registry.allRegisteredRootsReaped() ||
              captured.registry.pendingLaunchCount() !== 0 || captured.registry.inFlightCallbackCount() !== 0)
            throw new TrustedExecutionRefusal("Codex reaped boundary cleanup unproven");
        };
        let refresh: import("./appserver-auth.js").CodexAuthSuspensionLease | undefined;
        const assertAuthHealthy = (): void => {
          try {
            if (alreadyReaped) assertReaped();
            else refresh!.assertHealthy();
          } catch {
            throw new TrustedExecutionRefusal("Codex live authentication is unavailable");
          }
        };
        try {
          if (alreadyReaped) assertReaped();
          else refresh = captured.harness.suspendRefreshAdmission();
        } catch {
          throw new TrustedExecutionRefusal("Codex authentication suspension refused");
        }
        const intentFlights = [...this.retiredIntentFlights, ...(this.intentFlight ? [this.intentFlight] : [])];
        const planFlights = [...this.planFlights];
        this.summaryLifecycleClosed = true;
        for (const flight of intentFlights) flight.ctrl.abort();
        for (const flight of planFlights) { flight.closed = true; flight.ctrl.abort(); }
        // Each admitted producer retains ownership until it settles. An error does
        // not detach siblings; bounds are rechecked after their complete join.
        const drained = await Promise.allSettled([
          alreadyReaped ? captured.harness.settleReapedAuth() : refresh?.drain(), settleInstall(),
          ...[...intentFlights, ...planFlights].map(flight => flight.done),
        ]);
        current();
        assertAuthHealthy();
        const failure = drained.find(result => result.status === "rejected");
        if (failure?.status === "rejected") throw failure.reason;
        if ([...this.unverifiedEpochRegistries].some(registry => this.ownedSummaryRegistries.has(registry)))
          throw new TrustedExecutionRefusal("summary cleanup unproven");
        return Object.freeze<CodexSuspendedEpoch>({
          reconcileA: async (nextBounds: import("../codex-switch-coordinator.js").SwitchBounds, remainingMs: number): Promise<ReconcileOutcome> => {
            nextBounds.guard(); current();
            if (!Number.isFinite(remainingMs) || remainingMs <= 0)
              throw new TrustedExecutionRefusal("Codex reconcile requires positive remaining duration");
            // Summary producers have joined above. Use the existing installer's
            // immutable A credential closure; SwitchBounds.deadline is not epoch time.
            const result = await capturedReconcile(
              { boundary: "checkpoint", deadlineMs: remainingMs }, nextBounds.signal);
            nextBounds.guard(); current();
            assertAuthHealthy();
            return result;
          },
          persistRollout: async (nextBounds: import("../codex-switch-coordinator.js").SwitchBounds): Promise<UsableSavedRollout> => {
            nextBounds.guard(); current();
            const result = await saveRollout();
            nextBounds.guard(); current();
            if (result.kind === "usable") saved = result.sessionId;
            return result;
          },
          reopenA: async (nextBounds: import("../codex-switch-coordinator.js").SwitchBounds): Promise<void> => {
            nextBounds.guard(); current();
            refresh?.resume();
            nextBounds.guard(); current();
            assertAuthHealthy();
            reopened = true;
            this.summaryLifecycleClosed = summaryWasClosed;
            this.switchAdmissionClosed = false;
          },
          teardown: async (nextBounds: import("../codex-switch-coordinator.js").SwitchBounds): Promise<boolean> => {
            nextBounds.guard(); current();
            if (!saved || (captured.harness.rootThreadId ?? lastSessionId) !== saved)
              throw new TrustedExecutionRefusal("Codex teardown requires exact saved rollout");
            retired = true;
            ownedAuthority.retire();
            // Preserve the strict copy through ordinary finally/reap handling.
            reapedSinceLastPersist = true;
            beforeReapPersist = Promise.resolve();
            await captured.dispose();
            nextBounds.guard(); bounds.guard();
            this.lifetime.assertOpen();
            if (lifecycleSignal.aborted || ctx.claimFenced?.() || ctx.cancelRequested?.() ||
                epoch !== captured || this.captureRevision !== revision)
              throw new TrustedExecutionRefusal("Codex teardown ownership changed");
            reaped = !this.unverifiedEpochRegistries.has(captured.registry) &&
              this.unverifiedEpochRegistries.size === 0;
            return reaped;
          },
          publishB: async (bundle, nextBounds): Promise<void> => {
            nextBounds.guard(); bounds.guard(); this.lifetime.assertOpen();
            if (!retired || !reaped || replacement || reopened || epoch !== captured ||
                this.liveEpochSuspension !== suspendEpoch || lifecycleSignal.aborted ||
                ctx.claimFenced?.() || ctx.cancelRequested?.() || this.captureRevision !== revision)
              throw new TrustedExecutionRefusal("Codex replacement publication refused");
            if (!Number.isSafeInteger(bundle.capabilityEpoch) || bundle.capabilityEpoch <= 0 ||
                bundle.ordinal !== ownedAuthority.ordinal + 1)
              throw new TrustedExecutionRefusal("Codex replacement metadata invalid");
            const next = createCodexEpochAuthority(bundle.binding, bundle);
            registerToken(next.binding.accessToken); registerToken(next.binding.capability);
            const nextShared = Object.freeze({ ...shared, authority: next, reconcile: reconcileFor(next) });
            // Consumers remain gated throughout this synchronous, complete authority publication.
            currentAuthority = next; shared = nextShared; this.currentCodexAuthority = next;
            replacement = next;
          },
          restartAndResume: async (sessionId, nextBounds) => {
            nextBounds.guard(); bounds.guard();
            const next = replacement;
            if (!next || !retired || !reaped || preparationStarted || sessionId !== saved)
              throw new TrustedExecutionRefusal("Codex replacement preparation refused");
            preparationStarted = true;
            next.assertCurrent();
            const intent = shared.phaseTransition.current;
            if (intent?.pending && sessionId !== intent.threadId)
              throw new PhaseSwitchUnverifiedError("malformed", {}, {});
            const base = currentImplementationRequest() ?? this.lastRootRequest ?? this.buildRunRequest(ctx,
              ctx.planApproved ? "implement" : "plan", "", sessionId, nextBounds.signal,
              shared.selection.current, shared.repoInstructions);
            this.switchBuildAuthority = next;
            try {
              const fresh = await this.startProviderEpoch(ctx, shared, sessionId, epochNamespace, ++epochIndex,
                { persistAfterLaunchOnly: true });
              // Transfer cleanup ownership before any post-construction guard can throw.
              epoch = fresh; this.safety = fresh.safety;
              // Login initializes B, but ordinary refresh stays gated until the
              // complete authority bundle opens. Teardown refuses queued refreshes
              // if preparation or publication fails before finishB.
              replacementRefresh = fresh.harness.suspendRefreshAdmission();
              nextBounds.guard(); bounds.guard(); next.assertCurrent();
              const request = { ...base, signal: nextBounds.signal, resumeSessionId: sessionId,
                rootDispatch: undefined, onRuntimeConfig: undefined };
              try {
                lastSessionId = await fresh.harness.prepareRootAndThread(request);
                nextBounds.guard(); bounds.guard(); next.assertCurrent(); prepared = true;
                reapedSinceLastPersist = false; beforeReapPersist = undefined;
                return { kind: "resumed" } as const;
              } catch (error) {
                nextBounds.guard(); bounds.guard(); next.assertCurrent();
                if (error instanceof CodexResumeError) { resumeRefused = true; return { kind: "confirmed_resume_refusal" } as const; }
                throw error;
              }
            } finally { this.switchBuildAuthority = undefined; }
          },
          startFreshLineage: async (nextBounds): Promise<void> => {
            nextBounds.guard(); bounds.guard();
            if (shared.phaseTransition.current?.pending)
              throw new PhaseSwitchUnverifiedError("malformed", {}, {});
            const next = replacement;
            if (!next || !resumeRefused || freshStarted || prepared || !epoch || epoch === captured)
              throw new TrustedExecutionRefusal("Codex fresh lineage preparation refused");
            freshStarted = true;
            if (ctx.preserveConversation) throw new PolicyContinuationRejected("provider_resume_rejected");
            next.assertCurrent();
            const base = currentImplementationRequest() ?? this.lastRootRequest ?? this.buildRunRequest(ctx, ctx.planApproved ? "implement" : "plan",
              "", undefined, nextBounds.signal, shared.selection.current, shared.repoInstructions);
            this.switchBuildAuthority = next;
            try {
              lastSessionId = await epoch.harness.prepareRootAndThread({ ...base, signal: nextBounds.signal,
                resumeSessionId: undefined, rootDispatch: undefined, onRuntimeConfig: undefined }, { allowFresh: true });
              nextBounds.guard(); bounds.guard(); next.assertCurrent();
              ctx.emit({ kind: "status", agent: "worker", payload: {
                event: "resume_lineage_break", text: "the earlier Codex session was rejected by the provider — continuing WITHOUT its earlier context, so some work may be repeated",
              } });
              prepared = true; reapedSinceLastPersist = false; beforeReapPersist = undefined;
            } finally { this.switchBuildAuthority = undefined; }
          },
          finishB: async (nextBounds): Promise<void> => {
            nextBounds.guard(); bounds.guard();
            if (!replacement || !prepared || currentAuthority !== replacement || !epoch || epoch === captured || reopened)
              throw new TrustedExecutionRefusal("Codex replacement admission refused");
            replacement.assertCurrent(); this.lifetime.assertOpen();
            if (lifecycleSignal.aborted || ctx.claimFenced?.() || ctx.cancelRequested?.())
              throw new TrustedExecutionRefusal("Codex replacement ownership lost");
            this.summaryLifecycleClosed = summaryWasClosed;
            reopened = true; this.switchAdmissionClosed = false;
            replacementRefresh?.resume();
          },
        });
      };
      this.liveEpochSuspension = suspendEpoch;
      pauseNow.continueSwitch = async site => {
        const token = pauseNow.switchToken ?? this.captureSwitch(ctx, pauseNow);
        const guard = (): void => {
          if (ctx.cancelRequested?.() || lifecycleSignal.aborted || ctx.claimFenced?.() ||
              (ctx.signal?.aborted && reasonForSignal(ctx.signal) === REASON_CANCEL))
            throw new Error(REASON_CANCEL);
        };
        guard();
        if (!ctx.attemptCodexCredentialSwitch) throw token.error;
        const outcome = await ctx.attemptCodexCredentialSwitch({ site, laneSettled: true });
        guard();
        if (outcome !== "continued_A" && outcome !== "resumed_B" && outcome !== "fresh_B") throw token.error;
        // The coordinator owns credential outcome/ledger commit. Verify only AFTER it returns,
        // so a model hold cannot turn a committed B into a generic coordinator failure.
        const implementationRequest = currentImplementationRequest();
        // A continued initial fresh root has no resume observation yet. Prepared B roots,
        // including a legitimate fresh lineage, must verify the actual implementation pair.
        if (implementationRequest) {
          if (epoch!.harness.rootThreadId) epoch!.harness.verifyPreparedPhaseModel(implementationRequest);
          else lastSessionId = await epoch!.harness.prepareRootAndThread(implementationRequest, { verifyPhaseModel: true });
        }
        pauseNow.handledSwitchSeq = Math.max(pauseNow.handledSwitchSeq, token.seq);
        if (token.signal) pauseNow.handledSwitchSignals.add(token.signal);
        if (pauseNow.switchToken === token) pauseNow.switchToken = undefined;
        return epoch!;
      };
      // Each successful continuation retries only this held callback. Cancellation or any
      // noncontinuation stops the loop; newer switch generations remain pending.
      const retryHeldSwitch = async <T>(site: import("../executor.js").InPlaceSwitchSite, callback: () => Promise<T>): Promise<T> => {
        for (;;) {
          try {
            const pending = this.pendingInterruption(ctx, pauseNow, wall);
            if (pending === REASON_CANCEL) throw new Error(REASON_CANCEL);
            if (pending === REASON_SWITCH) throw new CredentialSwitchSignal();
            const result = await callback();
            if (ctx.cancelRequested?.() || ctx.claimFenced?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
            return result;
          }
          catch (error) {
            if (!(error instanceof CredentialSwitchSignal)) throw error;
            this.captureSwitch(ctx, pauseNow, error);
            await pauseNow.continueSwitch!(site);
          }
        }
      };

      // Issue #1782: a refused in-turn wall park may already have reaped the provider root (the
      // runner's capture runs the Codex boundary before the owner's extension is known), which
      // permanently closes the epoch's registry. Recreation requires proven cleanup: an old
      // registry still in unverifiedEpochRegistries throws EpochCleanupUnprovenError before any
      // new in-run epoch. The runner converts only the exact refused/unacknowledged owner-pause
      // safety facade to RetainedRecoveryStop, subject to newer steering authority; it keeps
      // clone/session/journal/custody without a failed terminal report. Later execution depends
      // on existing budget/hold policy; retained-source recovery starts a fresh path/model session.
      // This is not a blanket changed-milestone gate revision error conversion.
      // The session was persisted by beforeReapingSink before the park and the
      // reaped home is gone, so the old epoch is NOT persisted again. If startProviderEpoch throws,
      // `epoch` and `reapedSinceLastPersist` stay as they were, so the finally skips the persist.
      // The fresh epoch's home stays empty until its provider launches, so it persists nothing
      // before then (persistAfterLaunchOnly): a pause or second park that stops the run first
      // leaves the pre-park generation in the store.
      const recreateEpochAfterReap = (): Promise<ProviderEpoch> => this.withCaptureOwnership(async () => {
        const old = epoch!;
        lastSessionId = old.harness.rootThreadId ?? lastSessionId;
        // tearDownEpoch removes this exact registry only after verified teardown,
        // including completed-capture evidence at its unchanged poison revision.
        await old.dispose();
        if (this.unverifiedEpochRegistries.has(old.registry)) {
          throw new EpochCleanupUnprovenError(old.safety);
        }
        // Last disposal must precede the exact-source/claim/control proof.
        await this.epochSourceAdmission?.();
        this.epochAdmission?.();
        epoch = await this.startProviderEpoch(ctx, shared, lastSessionId, epochNamespace, ++epochIndex, { persistAfterLaunchOnly: true });
        this.safety = epoch.safety;
        reapedSinceLastPersist = false;
        beforeReapPersist = undefined;
        if (shared.phaseTransition.current?.pending) await preparePendingImplementation();
        return epoch;
      });

      // The approval-time epoch replacement, shared by the implement transition after an approved
      // plan and by a not_code completion (completeNotCode). The CALLER holds capture ownership
      // (withCaptureOwnership). It replaces the plan epoch with a fresh, locally constructed one
      // for `threadId`; unlike recreateEpochAfterReap it never prepares an implementation thread.
      // With `onlyAfterCapture` it leaves an epoch no capture drained alone and returns false.
      // Retry safety: an epoch whose disposal already proved clean in an interrupted attempt (the fresh
      // epoch's admission threw afterwards) is never disposed again. A second teardown over that
      // capture-poisoned registry reruns disposeTools and could fail to prove it, re-adding it to the
      // unverified set.
      const provenDisposedEpochs = new WeakSet<ProviderEpoch>();
      const replaceApprovalEpoch = async (threadId: string | undefined, onlyAfterCapture = false): Promise<boolean> => {
        const old = epoch!;
        // Ordinary approval keeps plan advice alive during implementation. A
        // changed-milestone capture already saved and drained this HOME.
        if (beforeReapPersist) await beforeReapPersist;
        const captured = reapedSinceLastPersist;
        if (onlyAfterCapture && !captured) return false;
        if (!captured) await old.persistSession();
        else {
          if (!provenDisposedEpochs.has(old)) {
            await old.dispose();
            if (!this.unverifiedEpochRegistries.has(old.registry)) provenDisposedEpochs.add(old);
          }
          // A refused wall park's capture over the already-disposed epoch leaves a capture-only registry
          // behind. Tear it down on its own completed-capture proof; anything unproven stays outstanding
          // and keeps the refusal below.
          await this.settleCaptureOnlyRegistries(boundaryDeadlineMs);
          if (this.unverifiedEpochRegistries.size !== 0) {
            throw new TrustedExecutionRefusal("prior Codex epoch cleanup unproven");
          }
        }
        // Construct locally: credential/fileop setup is permitted, provider launch is not.
        const fresh = await this.startProviderEpoch(ctx, shared, threadId, epochNamespace, ++epochIndex, { persistAfterLaunchOnly: true });
        try {
          if (!captured) await old.dispose();
          if ([...this.unverifiedEpochRegistries].some(registry => registry !== fresh.registry))
            throw new EpochCleanupUnprovenError(old.safety);
        } catch (error) {
          // Keep old safety and the primary failure; dispose tracks any unproved candidate.
          await fresh.dispose().catch(() => undefined);
          throw error;
        }
        epoch = fresh; this.safety = fresh.safety;
        reapedSinceLastPersist = false;
        beforeReapPersist = undefined;
        return true;
      };

      // Issue #1866 M2: measure the lead's command environment ONCE, through epoch 0's registered
      // command seam (the per-command private HOME/TMPDIR commandEffectSpec sets is what is
      // measured), before any turn: the plan turn, or the first implement turn of a pre-approved
      // resume. A run-local const, so a later epoch recreation never probes again. An unconfirmed
      // probe cleanup throws EnvProbeCleanupError out of run() before any turn.
      const environmentFacts = await runEnvProbe(
        this.envProbeSpawner(epoch, worktreePath),
        commandEnv,
        { harness: "codex", dockerWired: this.opts.dockerWiring?.dockerHost !== undefined, timeoutMs: this.deps.envProbeTimeoutMs ?? CODEX_ENV_PROBE_TIMEOUT_MS },
      );
      const factsStatus = environmentFactsSummary(environmentFacts);
      if (factsStatus) ctx.emit({ kind: "status", agent: "worker", payload: { text: factsStatus } });

      const reducer = new RunTurnReducerImpl(NOOP_CONTEXT_HOOK);
      const idleMs = this.deps.idleMs ?? (ctx.config?.idle_timeout_seconds ? ctx.config.idle_timeout_seconds * 1000 : DEFAULT_IDLE_MS);

      // Plan → approval gate, exactly like SdkExecutor (fail-closed): a pre-approved resume
      // skips the planning turn and the gate.
      if (summariesOn && !ctx.summaryIntentPresent && summaryAllowed()) {
        const flight = { ctrl: new AbortController(), done: Promise.resolve(), delivered: false, abandoned: false };
        this.intentFlight = flight;
        if (lifecycleSignal.aborted) intentAbort();
        flight.done = (async () => {
          try {
            const inputs = await summaryInputs();
            if (!summaryAllowed() || flight.ctrl.signal.aborted) return;
            const skip: { reason?: SummarySkipReason } = {};
            const summary = await this.summaryRunner.generateIntentSummary({
              ...inputs, signal: flight.ctrl.signal,
              // Issue #5115: told only by a provider-bound pass; once per model for the claim.
              onProviderEffortNotice: this.providerEffortNotifier(ctx),
              onSkip: reason => { skip.reason = reason; },
              onUsage: usage => {
                if (flight.delivered || flight.abandoned || ctx.claimFenced?.() || this.intentFlight !== flight) return;
                flight.delivered = true;
                ctx.emit({ kind: "summary_usage", agent: "worker", payload: { pass: "intent", model_usage: usage } });
              },
            });
            if ((summary || skip.reason) && !flight.abandoned && !flight.ctrl.signal.aborted && summaryAllowed() && this.intentFlight === flight) {
              // Issue #3248 M3: a skipped summary posts nothing and leaves one visible note instead.
              // PRD #4416 M2: redacted like the plan summary, since the intent text derives from the issue and PRD.
              if (summary) await this.opts.client.postIntentSummary(ctx.runId, ctx.redactText?.(summary) ?? summary);
              else if (skip.reason) ctx.emit({ kind: "status", agent: "worker", payload: summarySkipPayload("intent", skip.reason) });
            }
          } catch (error) {
            this.log.warn("intent summary hook failed", { run_id: ctx.runId, error: errMessage(error) });
          }
        })();
      }
      const preApproved = ctx.planApproved === true && !!ctx.approvedPlan?.trim();
      const resumeAtGate = !preApproved && ctx.resumePhase === "awaiting_approval" &&
        !!ctx.approvedPlan?.trim() && !!ctx.sessionId;
      let planningTurnRan = false;
      // #1586: the exact plan version the in-process gate approved (the LAST planMd handed to
      // ctx.gatePlan before an approve verdict). ctx.approvedPlan is only the claim-time
      // plan_md, so without this every implement turn fell back to the queue-time issue text.
      // A run() local, so it survives every later implement turn and new-root epoch recreation.
      let gatedPlan: string | undefined;
      // PRD #2460: the approved plan is a checked server bundle, restated in the implement prompt.
      let checkedPlan = false;
      let humanCanonicalPlan = false;
      let checkedFindings: PlanCrossCheckFindings | null | undefined;
      // The plan being implemented was not approved: the checker's last round still asked for changes.
      let proceededPlan = false;
      // Issue #1674: the milestone breakdown of the plan version the gate approved (the final
      // planResult.milestones after any revise rounds, mirroring sdk-executor's
      // `frozenMilestones = candidateMilestones`). ctx.frozenMilestones comes from the claim and is
      // absent on a fresh gated run, so without this the tracker guidance rendered nothing there.
      let approvedMilestones: Milestone[] | undefined;
      const questionBudget = { asked: 0 };
      const maxClarificationRounds = questionMax(ctx) + 1;
      const emitIgnoredQuestions = (result: ReducedTurnResult): void => {
        if (result.questions?.length) ctx.emit({ kind: "status", agent: "worker", payload: { text: QUESTION_IGNORED_NOTICE } });
      };
      let clarificationPaused = false;
      const clarify = async (questions: AskUserQuestion[], parkAt?: { completedCount: number; total?: number }, requestPark = ctx.requestParkRun): Promise<string> => {
        if (!ctx.askUser) {
          ctx.emit({ kind: "status", agent: "worker", payload: { text: QUESTION_UNWIRED_NOTICE } });
          return unansweredPrompt(questions);
        }
        if (questionBudget.asked >= questionMax(ctx)) {
          ctx.emit({ kind: "status", agent: "worker", payload: { text: QUESTION_CAP_NOTICE } });
          return unansweredPrompt(questions);
        }
        if (ctx.autoApprove) {
          // The runner emits its existing auto-approval notice and returns a sentinel.
          // Do not echo that sentinel as a human answer.
          await retryHeldSwitch("ask_user", () => ctx.askUser!(questions));
          return unansweredPrompt(questions);
        }
        let verdict = await retryHeldSwitch("ask_user", () => ctx.askUser!(questions));
        questionBudget.asked++;
        // The worker callback owns explicit owner retries and the shared parked-time budget.
        if (parkAt && parkRunEligible(ctx, "implement") && isParkAnswer(verdict) && requestPark) {
          const disposition = await requestPark(parkAt);
          if (disposition.kind === "paused") { clarificationPaused = true; return ""; }
          if (disposition.kind === "cancel") throw new Error(REASON_CANCEL);
          verdict = disposition;
        }
        if (verdict.kind === "cancel") throw new Error(REASON_CANCEL);
        ctx.emit({ kind: "answer", agent: "lead", payload: { answers: verdict.answers } });
        return answeredPrompt(questions, verdict.answers, parkAt && parkRunEnabled(ctx, "implement") ? PARK_RUN_CONTINUATION : undefined);
      };
      // One batch survives pre-evidence retries. Policy continuations may place it on their first
      // planning request; ordinary planning leaves it for implementation, as before (#1800).
      let ownerBatch: Array<{ id: number; body: string }> | undefined;
      let priorOwnerHistoryPlaced = false;
      let policyPlanPending = ctx.policyOwnerContinuation === true;
      let planSourceReported = false;
      const drivePlan = async (initialPrompt: string, humanRevision = false) => {
        // issue #2213: a quarantined worker stops a run cleanly at the plan and revise boundaries,
        // before the next prompt is built; the call-site gates remain the guarantee.
        assertResidueQuarantineOpen("provider_turn");
        if (!planSourceReported) {
          const planSelection = planTemplateSelection(ctx);
          if (planSelection) {
            ctx.emit({ kind: "status", agent: "worker", payload: {
              text: `planning with the repo's agents (${implementTemplates(ctx, planSelection).map((t) => t.name).join(", ") || "none"})` } });
          }
          await ctx.reportPlanAgentSource?.(planSelection ? "repo" : "own");
          planSourceReported = true;
        }
        let prompt = initialPrompt;
        // #1593: the prose-only recovery budget, LOCAL to this invocation so the initial plan
        // turn and every revision turn each get one nudge and one owner park.
        let nudged = false;
        let fallbackUsed = false;
        // `round` counts clarification rounds only; the prose-only recovery below has its own budget.
        for (let round = 0; ; ) {
          let turn: Awaited<ReturnType<CodexExecutor["driveTurnWithWallPark"]>>;
          try {
            routeSilentInterruption();
            // Recovery carries measured-silence readiness into an owner replacement.
            // Debit its allowance before every reconstruction, including credential failures.
            if (humanRevision) {
              const outcome = await ctx.beforePlanRevisionTurn?.(
                silentRevision?.charging ? observeOwnerWait : undefined,
                silentRevision?.charging ? remainingSilentWall : undefined);
              routeSilentInterruption(outcome === "wall");
            }
            if (humanRevision && silentRevision?.needsRebuild) {
              await recreateEpochAfterReap();
              routeSilentInterruption();
              silentRevision.needsRebuild = false;
            }
            if (policyPlanPending && ownerBatch === undefined) {
              const pulled = ctx.pullFollowUps?.(MAX_FOLLOW_UP_BATCH_RUNES, true);
              if (pulled?.length) ownerBatch = pulled;
              // A prefix may omit the owner's latest narrowing correction. Refuse before model work
              // rather than silently plan from that prefix; unacknowledged rows remain replayable.
              const overflow = ctx.pullFollowUps?.(0, true);
              if ((ownerBatch?.reduce((n, f) => n + followUpRunes(f.body), 0) ?? 0) > MAX_FOLLOW_UP_BATCH_RUNES || overflow?.length) {
                if (overflow?.length) ownerBatch = [...(ownerBatch ?? []), ...overflow];
                throw new PolicyContextRefusal("live_guidance_over_bound");
              }
            }
            const ownerRides = policyPlanPending ? ownerBatch : undefined;
            const liveIds = new Set((ownerRides ?? []).map(f => f.id));
            const historyBodies = policyPlanPending && !ctx.sessionId && !priorOwnerHistoryPlaced
              ? selectPriorOwnerHistory(ctx.priorOwnerFollowUps, id => liveIds.has(id) || (ctx.isLiveFollowUpId?.(id) ?? false))
              : [];
            const planningPrompt = ownerRides || historyBodies.length > 0
              ? [prompt, ...renderPriorOwnerHistory(historyBodies), ...(ownerRides ? renderFollowUpBatch(ownerRides.map(f => f.body)) : [])].join("\n")
              : prompt;
            const onPolicyPlanFirstEvent = policyPlanPending ? () => {
              if (!policyPlanPending) return;
              policyPlanPending = false;
              if (historyBodies.length > 0) priorOwnerHistoryPlaced = true;
              if (ownerRides && ownerBatch === ownerRides) {
                ownerBatch = undefined;
                for (const f of ownerRides) ctx.followUpIncluded?.(f.id);
              }
            } : undefined;
            planningTurnRan = true;
            turn = await this.driveTurnWithWallPark(ctx, epoch!.harness, epoch!.registry, reducer, "plan", planningPrompt, epoch!.resumeSessionId, idleMs, wall, epoch!.buildPhaseBroker, shared.selection.current, shared.repoInstructions, { completedCount: 0 }, shared.scrubProjected, beforeReapingSink, pauseNow, recreateEpochAfterReap, completion, undefined, onPolicyPlanFirstEvent, undefined, undefined, false, !humanRevision, humanRevision);
          } catch (error) {
            let cause = error;
            if (humanRevision && error instanceof TransientRecoveryError && error.idleStallKind === "zero_evidence") {
              silentRevision = { cause: error, needsRebuild: true, charging: true, checkedAt: Date.now() };
              // Persist already happened in the measured-idle branch. Dispose before
              // the hook, even when it will restore the exhausted owner gate.
              await this.withCaptureOwnership(async () => {
                await epoch!.dispose();
                if (this.unverifiedEpochRegistries.size)
                  throw new EpochCleanupUnprovenError(epoch!.safety);
              });
              if (await checkOwnerVerdictAtRecoveryExpiry()) routeSilentInterruption(true);
            } else if (humanRevision && silentRevision?.needsRebuild &&
                (error instanceof CodexCredentialDeferredError || error instanceof CodexInitialCredentialUnavailableError ||
                  (silentRecoveryStop !== undefined && error === silentRecoveryStop))) {
              // Includes half-built replacement registries, not just the predecessor.
              if (this.unverifiedEpochRegistries.size) throw new EpochCleanupUnprovenError(epoch!.safety);
              // Verified replacement cleanup can also exhaust the meter while a verdict arrives.
              if (await checkOwnerVerdictAtRecoveryExpiry()) {
                if (error === silentRecoveryStop || error instanceof CodexInitialVaultLockedError) throw error;
                routeSilentInterruption(true);
              }
              cause = silentRevision.cause;
            }
            if (!humanRevision || !(cause instanceof TransientRecoveryError) ||
                (!cause.providerOrigin && cause.idleStallKind !== "zero_evidence")) throw error;
            if (!ctx.retryPlanRevisionTurn) throw cause.idleStallKind === "zero_evidence" ? cause.originalIdle ?? cause : cause;
            try {
              const outcome = await ctx.retryPlanRevisionTurn(cause,
                silentRevision?.charging ? observeOwnerWait : undefined,
                silentRevision?.charging ? remainingSilentWall : undefined);
              if (outcome === "wall") routeSilentInterruption(true);
            } catch (rejected) {
              // Only identity rejection denotes unsupported recovery. Controls and
              // replacement-revise exceptions must retain their own routing.
              if (rejected === cause && cause.idleStallKind === "zero_evidence") throw cause.originalIdle ?? cause;
              throw rejected;
            } finally { chargeSilentRecovery(); }
            continue;
          }
          // Issue #1764: an owner `now` pause dropped the plan turn. The runner's plan-phase catch
          // parks it (handlePausePark); the wrapper persisted before returning the unwind.
          if (turn.kind === "paused") throw new PauseNowSignal();
          if (turn.kind !== "turn") return turn;
          // Recreation clears the drained marker. A completed turn must not erase a capture
          // that ran from its settlement hook.
          const result = turn.result;
          if (result.parkRun) throw new TrustedExecutionRefusal("illicit park_run signal during planning");
          if (result.plan?.trim()) {
            emitIgnoredQuestions(result);
            return turn;
          }
          // #1593: prose only (no plan, no question, some lead text). Nudge once, then park on
          // the owner, then fail. Nothing is derived from the prose, and these rounds do not
          // count against the clarification budget. A turn with no text at all is returned
          // unchanged, so the caller keeps its existing "produced no plan" throw.
          if (isProseOnlyPlanTurn(result)) {
            if (!nudged) {
              nudged = true;
              prompt = PLAN_MISSING_NUDGE;
              continue;
            }
            // The card's redactor is scrubProjected (claim secrets AND runtime-released Codex
            // tokens), applied after the bounder strips invisible characters.
            if (fallbackUsed) {
              emitPlanMissingNotice(ctx, result.finalText!, shared.scrubProjected);
              throw new Error(REASON_PLAN_MISSING);
            }
            const r = await resolvePlanMissing(ctx, result.finalText!, shared.scrubProjected);
            if (r.kind === "cancel") throw new Error(REASON_CANCEL);
            fallbackUsed = true;
            prompt = r.prompt;
            continue;
          }
          if (!result.questions?.length) return turn;
          if (round >= maxClarificationRounds) throw new TrustedExecutionRefusal("codex clarification rounds exhausted during planning");
          round++;
          const followUp = await clarify(result.questions);
          prompt = `${followUp}\n\nNow produce the implementation plan and submit it with submit_plan. Do not begin implementing.`;
        }
      };
      // Issue #1718 (sdk-executor parity): the selection this run implements with. Seeded from the
      // claim's persisted selection (a pre-approved resume honours the verdict that skipped the
      // gate); the gate's approve verdict overwrites it below.
      let approvedSelection = seedAgentSelection(ctx.approvedSelection);
      // A ci_fix run whose approved plan is a not_code verdict has no code to implement and no branch
      // to push, as in SdkExecutor. The guard is the run kind alone, with no pipeline-snapshot
      // requirement (SdkExecutor's isCIFix has one): the marker is the lead's own plan text.
      const ciFixNotCode = (plan: string | undefined): boolean => ctx.kind === "ci_fix" && !!plan && isNotCodePlan(plan);
      // A pending wall pause (pauseModeRequested "wall") at the not_code completion. approvalSteering
      // returns that mode without throwing, so without this the verdict would end a run the sweep has
      // already asked to park. Returns `result` when the run ended here (walled or held), `settled`
      // when no park is to be taken and the completion must not ask again.
      // Deliberately omitted, both on purpose:
      //   - The loop-top stopAtWall(): it requires isIssueRun, which is always false for ci_fix, and the
      //     only completion-hold route here is parkAtWall's own refused branch.
      //   - The own timer's REASON_WALL with no wall MODE: only a pending wall mode is parked; an
      //     expired own timer alone does not, since the issue covers the wall mode.
      let wallRunningProven = false;
      const notCodeWallPark = async (steer: () => PauseMode | undefined): Promise<{ result?: ExecutorResult; settled?: boolean }> => {
        // Before any await: the interrupt generation this park handles.
        const token = pauseNow.capture();
        // Once per completion: a proven running row stays proven for a second park.
        if (!wallRunningProven && ctx.confirmRunningForWallPark) {
          // The seam resolves true only on proof and throws a typed stop otherwise. A resolution that is not
          // true is a contract breach: fail closed, never complete as though the wall were not pending.
          if ((await ctx.confirmRunningForWallPark()) !== true) {
            throw new TrustedExecutionRefusal("wall park running state unconfirmed");
          }
          wallRunningProven = true;
        }
        // Thrown typed stops (ServerWallParkedError, StaleClaimError, the retention and terminal stops) propagate from the seam. Steer again:
        // a cancel or pause-now the confirmation observed throws here and never completes not_code. A mode
        // that left "wall" during the await (a later owner pause overwrote it) takes no wall park: the
        // caller's loop re-steers.
        if (steer() !== "wall") {
          pauseNow.consume(token);
          return {};
        }
        if (!wallRunningProven) {
          // Reached only when the context has no confirmation seam (a stub/test context): nothing can prove the
          // row is running, and a wall park on a non-running row is "undeliverable", which parkAtWall maps to
          // parked and so strands the run: do not park, and complete as if the wall were not pending. A present
          // seam never gets here: it proves running or throws.
          pauseNow.consume(token);
          return { settled: true };
        }
        const total = (approvedMilestones ?? ctx.frozenMilestones ?? undefined)?.length;
        const outcome = await this.parkAtWall(ctx, { completedCount: 0, total }, beforeReapingSink, pauseNow, token, wall, completion);
        if (outcome === "parked") return { result: { branch: ctx.branch, walled: { reason: REASON_WALL } } };
        if (outcome === "held") return { result: { branch: ctx.branch, completionHeld: { reason: REASON_WALL } } };
        pauseNow.consume(token);
        // "refused" cleared the wall mode through clearWallMode, but a context without that seam keeps a
        // sticky mode that would loop; "unwired" has nothing to park with.
        return { settled: outcome === "unwired" || !ctx.clearWallMode };
      };
      // Completes the run with the not_code verdict. `steer` throws the owner stop the caller's
      // boundary owes (cancel, pause-now, a latched vault lock) and returns the pause mode it sampled.
      // Order matters:
      //   1. settleInstall aborts the installer and joins it, so no wait runs out behind the install;
      //   2. steer, because a stop can land during that join. A pending `wall` mode parks the run
      //      (notCodeWallPark) once its row is proven running, instead of completing. A refused
      //      park's beforeReapingSink already closed the plan summary: harmless, the runner closes it
      //      again at the not_code branch;
      //   3. replace the epoch, but only when a capture drained it (a refused park's capture
      //      included). Defensive: for ci_fix a
      //      changed-milestone gate capture cannot reach an approve (the API has no checkpoint branch
      //      for ci_fix, so the gate checkpoint throws TransientRecoveryError before awaiting_approval).
      //      The replacement keeps the runner's finalize from meeting a poisoned registry if a capture
      //      ever drained the epoch. It stays unlaunched: no implementation thread, no pending
      //      phase transition, nothing persisted (persistAfterLaunchOnly);
      //   4. steer again, because the replacement awaits credential release and epoch admission; a
      //      wall mode raised in that window parks here, and a refused park re-enters step 3.
      // Every park runs OUTSIDE withCaptureOwnership: inside it the park's capture would queue on the
      // same tail and deadlock. The implement turn is never started.
      // Cleanup is the run's existing finally, as for a planning-turn early return. Accepted race: a
      // capture that starts after this completion releases capture ownership but before the run's
      // finally takes it leaves a drained final epoch, which the runner's finalize then refuses (it
      // fails closed). Every executor return shares that window.
      const completeNotCode = async (threadId: string | undefined, steer: () => PauseMode | undefined): Promise<ExecutorResult> => {
        await settleInstall();
        let wallSettled = false;
        // Each pass either parks (returns), settles the wall for good (no further park this completion) or
        // continues to the next check. Bounded: a park is retried only after a refusal that cleared the mode,
        // and the replacement is retried only after that refusal.
        for (;;) {
          // Check 1, before any epoch replacement. After a refused park (also one taken because a live wall
          // interrupt aborted the replacement) the loop re-enters here: steer() rechecks cancel, pause-now and
          // the vault, a wall that is still pending parks again, and only then is the replacement retried.
          if (steer() === "wall" && !wallSettled) {
            const parked = await notCodeWallPark(steer);
            if (parked.result) return parked.result;
            if (parked.settled) wallSettled = true;
            continue;
          }
          // Replaces an epoch a capture (a refused park's included) drained. Never inside a park: the park's
          // capture queues on the same capture-ownership tail and would deadlock.
          try {
            await this.withCaptureOwnership(() => replaceApprovalEpoch(threadId, true));
          } catch (error) {
            // A live wall interrupt during the replacement (mode "wall", the shared signal aborted with a
            // PauseNowSignal, onPauseNow fired) makes the epoch admission throw PauseNowSignal. That belongs
            // to the capture-first wall park, not the runner's owner pause park: re-enter check 1, which parks
            // outside the capture-ownership lock. If the park is refused the replacement is retried:
            // replaceApprovalEpoch skips the disposal that already proved clean and tears the park's
            // capture-only registry down first. Any other error, or a wall already settled, routes as
            // before. In particular a PauseNowSignal thrown by the retried replacement while the mode is no
            // longer "wall" propagates to the runner's owner-pause route (the own timer's REASON_WALL is
            // documented as not taking that route).
            if (error instanceof PauseNowSignal && ctx.pauseModeRequested?.() === "wall" && !wallSettled) continue;
            throw error;
          }
          // Check 2, after the replacement's awaits.
          if (steer() === "wall" && !wallSettled) {
            const parked = await notCodeWallPark(steer);
            if (parked.result) return parked.result;
            if (parked.settled) wallSettled = true;
            continue;
          }
          break;
        }
        ctx.emit({ kind: "status", agent: "worker", payload: { text: "diagnosis: not a code problem — completing with no fix" } });
        this.log.info("ci_fix run: not_code verdict", { run_id: ctx.runId });
        return { branch: ctx.branch, fixVerdict: "not_code" };
      };
      // A pre-approved claim (a resume after approval) opens no gate: its approved plan is the verdict.
      // It skips the implement loop, whose top would otherwise route pause-now and a latched vault
      // lock, so it steers like the gated approval below: cancel, pause-now and a vault lock all throw.
      if (preApproved && ciFixNotCode(ctx.approvedPlan)) {
        return await completeNotCode(lastSessionId, () => {
          if (lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
          return this.approvalSteering(ctx, pauseNow, wall).mode;
        });
      }
      if (!preApproved && ctx.gatePlan) {
        // The PLAN turn(s) run under PLAN-phase grants: the broker denies every file write
        // (write_denied_in_plan) and child subagents inherit plan-phase grants, so nothing
        // mutates the worktree before the plan is approved. Revision turns use the current
        // epoch's plan-phase broker, recreating only after a gate capture drained it.
        // PRD #1497 M2: drive the plan turn through the wall-park wrapper — a wall trip (the own
        // timer's REASON_WALL, or a `wall` PauseNowSignal) parks the run instead of failing it, even
        // during planning. The current flight has not attempted completion yet, but a refusal
        // can report prior server completion attempts and must then route to the completion hold.
        // Read pending controls before presenting or replanning. Approve stays buffered in
        // the runner for the actual gate; a revise goes through the existing revision loop.
        const pending = ctx.planApproved !== true && ctx.approvedPlan?.trim() && ctx.takeResumedGateEvent
          ? await retryHeldSwitch("gate_resumed", () => ctx.takeResumedGateEvent!(ctx.signal))
          : undefined;
        if (pending?.kind === "cancel") throw new Error(REASON_CANCEL);
        if (pending?.kind === "reject") throw new PlanRejectedError(pending.reason, pending.sourceGateRevision);
        let planResult: ReducedTurnResult;
        if (resumeAtGate || pending?.kind === "revise") {
          planResult = { done: false, plan: ctx.approvedPlan!, sessionId: ctx.sessionId ?? undefined,
            milestones: ctx.frozenMilestones ?? undefined };
        } else {
          const planTurn = await drivePlan(this.planPrompt(ctx, environmentFacts));
          if (planTurn.kind === "walled") return { branch: ctx.branch, walled: { reason: REASON_WALL } };
          if (planTurn.kind === "held") return { branch: ctx.branch, completionHeld: { reason: planTurn.reason } };
          planResult = planTurn.result;
        }
        let planMd = planResult.plan;
        if (planMd === undefined || planMd.trim().length === 0) {
          throw new TrustedExecutionRefusal("codex plan turn produced no plan");
        }
        // Issue #1626: a malformed milestone list (any entry dropped, or a non-array) rides the
        // report as rejectedMilestones, so the server rejects the candidate as a unit instead of
        // reading "no milestones" (or a narrowed list) as the completion contract.
        // Issue #1789: from the first gate submission until approval the server row is
        // awaiting_approval and can never park, so a vault-lock latch must not change a turn's outcome.
        pauseNow.vaultLock.gateOpen = true;
        let verdict = pending?.kind === "revise" ? pending : await retryHeldSwitch("plan_gate", () => ctx.gatePlan!(planMd!, planResult.rejectedMilestones ?? planResult.milestones, beginPlanSummary(), undefined, planResult.semanticSubmission));
        const maxRevisions = planMaxRevisionsOf(ctx.config);
        // Human revises only: an automatic (cross-check) round never spends this budget, so a later
        // human revise keeps its full plan_max_revisions (sdk-executor parity, PRD #2150/#2460).
        let revisions = 0;
        let automaticRound = 0;
        let serverAcceptedReplacement = false;
        while (verdict.kind === "revise") {
          const automatic = verdict.automatic === true;
          // PlanRevisionReplacedError carries a live server-accepted human replacement.
          // Consume its admission once; later ordinary verdicts retain the local guard.
          const acceptedReplacement = !automatic && serverAcceptedReplacement;
          serverAcceptedReplacement = false;
          if (verdict.automatic === true) automaticRound = nextAutomaticRound(verdict.round, automaticRound);
          // issue #2213: a quarantined worker stops before recording feedback or building a revise prompt.
          assertResidueQuarantineOpen("provider_turn");
          const feedback = verdict.feedback;
          // Issue #1604: the re-gate below settles a human revise once the revised plan is persisted.
          // An automatic round has no input row to settle.
          const settles = automatic ? undefined : verdict.inputId;
          ctx.emit({ kind: "plan_feedback", agent: "worker",
            payload: automatic ? { feedback, automatic: true, cross_check_round: automaticRound } : { feedback } });
          if (!automatic) {
            if (!acceptedReplacement && revisions >= maxRevisions) {
              throw new TrustedExecutionRefusal("codex plan revision budget exhausted");
            }
            revisions++;
          }
          // Accepted revise: the plan being summarised is superseded; the revised plan's summary
          // starts from the next gatePlan's onPlanPersisted.
          supersedePlanSummary();
          ctx.emit({ kind: "plan_revising", agent: "worker",
            payload: automatic ? { automatic: true, cross_check_round: automaticRound } : { round: revisions } });
          // The revise turn resumes the plan thread, which holds the plan being revised.
          let reviseTurn: Awaited<ReturnType<typeof drivePlan>>;
          wall.exempt = !automatic;
          silentRecoveryRemainingMs = OWNER_REVISION_RECOVERY_MS;
          silentRecoveryStop = undefined;
          if (silentRevision) silentRevision.checkedAt = Date.now();
          try {
            if (reapedSinceLastPersist && !silentRevision?.needsRebuild) await recreateEpochAfterReap();
            reviseTurn = await drivePlan(verdict.automatic === true
              ? buildAutomaticRevisionPrompt("plan", { summary: feedback, items: verdict.items ?? [] }, undefined)
              : (!ctx.sessionId && !planningTurnRan
                ? `${this.planPrompt(ctx, environmentFacts)}\n\nSubmitted plan:\n${planMd}\n\n${buildRevisePlanPrompt(feedback)}`
                : buildRevisePlanPrompt(feedback)), !automatic);
          } catch (error) {
            const stop: unknown = silentRecoveryStop;
            if (error instanceof PlanRevisionRecoveryStoppedError && error === stop)
              ctx.emit({ kind: "status", agent: "worker", payload: { text: error.message } });
            if (!(error instanceof PlanRevisionReplacedError)) throw error;
            verdict = error.verdict;
            serverAcceptedReplacement = verdict.automatic !== true;
            continue;
          }
          if (reviseTurn.kind === "walled") return { branch: ctx.branch, walled: { reason: REASON_WALL } };
          if (reviseTurn.kind === "held") return { branch: ctx.branch, completionHeld: { reason: reviseTurn.reason } };
          planResult = reviseTurn.result;
          planMd = planResult.plan;
          if (planMd === undefined || planMd.trim().length === 0) {
            throw new TrustedExecutionRefusal("codex plan turn produced no plan on revision");
          }
          verdict = await retryHeldSwitch("plan_gate_revision", () => ctx.gatePlan!(planMd!, planResult.rejectedMilestones ?? planResult.milestones, beginPlanSummary(), settles, planResult.semanticSubmission));
          wall.exempt = false;
          silentRevision = undefined;
        }
        if (verdict.kind === "reject") throw new PlanRejectedError(verdict.reason, verdict.sourceGateRevision);
        if (verdict.kind === "cancel") throw new Error(REASON_CANCEL);
        pauseNow.vaultLock.gateOpen = false;
        const checkedVerdict = verdict.approval === "cross_check" || verdict.approval === "cross_check_exhausted";
        if (checkedVerdict || verdict.canonical !== undefined) {
          // Exactly the approved server candidate: the bundle is validated whole before either value
          // is adopted, and it supersedes the plan thread's local plan and milestones.
          const canonical = validateCheckedPlanBundle(verdict.canonical, ctx.claimGeneration);
          gatedPlan = canonical.plan;
          approvedMilestones = canonical.milestones;
          humanCanonicalPlan = !checkedVerdict;
          if (checkedVerdict) {
            checkedPlan = true;
            checkedFindings = verdict.approval === "cross_check" ? verdict.findings : undefined;
            proceededPlan = verdict.approval === "cross_check_exhausted";
          }
        } else {
          gatedPlan = planMd;
          approvedMilestones = planResult.milestones;
        }
        approvedSelection = gateVerdictSelection(verdict.selection, ctx.approvedSelection, ctx.requestedAgentSource);
        resolvedImplementationSelection = resolveAgentSelection(approvedSelection, (ctx.repoAgents?.length ?? 0) > 0, ctx.requestedAgentSource);

        // NEW-ROOT RESUME at plan approval. The plan turn's provider root holds a live credential
        // it does not need during the approval wait, so: persist the credential-free session,
        // recreate a fresh epoch (fresh credential + new local-execution epoch + adopted session)
        // that will resume the plan thread after old-epoch teardown is proved, then publish
        // its safety and verify the no-turn resume. Implement runs on a fresh credential/root — the plan root's credential was
        // released for the duration of the (possibly long) approval.
        if (planResult.sessionId) lastSessionId = planResult.sessionId;
        const savedPlanThreadId = lastSessionId;
        // Before the approval join: the not_code path settles the installer itself (abort first),
        // so an approved verdict never waits behind a long install.
        if (ciFixNotCode(gatedPlan)) {
          return await completeNotCode(savedPlanThreadId, () => this.approvalSteering(ctx, pauseNow, wall).mode);
        }
        await this.awaitApprovalDepsInstall(ctx, pauseNow, wall);
        // Issue #1766 (B1): this recreation runs BEFORE the first reportIteration, i.e. before
        // the awaiting_approval -> running transition is reported. A vault-locked release here
        // throws CodexCredentialDeferredError; do NOT report running from this site. It
        // propagates out of run() unchanged (startProviderEpoch rethrows it unwrapped and
        // `this.safety` is still the OLD live epoch, since it is swapped only after a
        // successful start), and the runner does the fenced positive running report itself.
        // A restored gate normally keeps its unlaunched epoch. A credential replacement may
        // already have prepared that epoch on the planning model, so cold-resume implementation
        // just as after a planning turn rather than changing a latched provider model in place.
        if (planningTurnRan || (resumeAtGate && epoch!.harness.rootThreadId !== undefined)) await this.withCaptureOwnership(async () => {
          await replaceApprovalEpoch(savedPlanThreadId);
          shared.selection.current = resolvedImplementationSelection!.selection;
          if (!savedPlanThreadId) throw new PhaseSwitchUnverifiedError("malformed", {}, {});
          const intended = this.buildRunRequest(ctx, "implement", "", savedPlanThreadId, lifecycleSignal,
            shared.selection.current, shared.repoInstructions);
          const rendered = renderCodexRun(intended);
          const leadModel = rendered.lead.model ?? shared.provider.model;
          // Issue #5115: the record carries the effort the implement turn will SEND (after the provider model-map
          // rule), the same decision the harness's verify step makes from the request.
          const leadEntry = this.opts.binding.authMode === "provider"
            ? codexSlotEffortEntry(this.opts.binding.providerBinding.model_map, this.providerSlotFor(ctx, "implement")!) : undefined;
          shared.phaseTransition.current = {
            threadId: savedPlanThreadId, model: leadModel,
            effort: providerEntryEffortDecision(leadEntry, rendered.lead.modelReasoningEffort, intended.effortBuiltin === true).effort,
            modelSource: intended.modelSource, pending: true,
          };
          await preparePendingImplementation();
        });
      }

      // Implement ⇄ review loop (bounded). Each iteration drives implementation under
      // IMPLEMENT-phase grants on the CURRENT epoch; clarification turns stay inside it. Off the reducer's per-turn ReducedTurnResult:
      //   - carry `latestProgress`, overwriting ONLY when the turn reported progress, so a quiet
      //     turn keeps the last known progress rather than blanking it (mirrors sdk-executor);
      //   - carry `lastSessionId` off each turn so a recreated epoch resumes the RIGHT thread;
      //   - a `checkpoint` that is NOT `done` is a cooperative milestone boundary → persist the
      //     live session, reap the CURRENT epoch (checkpoint reap:true routes through
      //     this.safety = epoch.safety), then NEW-ROOT RESUME: at the next loop top, once no pause,
      //     wall park or hold ends the loop there (issue #1764), recreate a fresh epoch on a fresh
      //     credential + new local-execution epoch + the adopted session, and drive the next
      //     implement turn on the NEW root — the reaped root's registry is permanently closed, so
      //     the next turn REQUIRES a fresh registry/provider root;
      //   - `done` exits directly on legacy runs; an interlocked issue run records an attempt,
      //     then either exits, reworks on the same thread, or enters a completion hold;
      //   - reaching the bounded iteration budget holds a post-attempt run and otherwise fails;
      //   - otherwise an iteration-boundary fallback checkpoint (reap:false — credential-free, does
      //     NOT reap the provider → NO recreation; the SAME epoch drives the next turn), then continue.
      // Issue #1718: resolve the selection ONCE, on every path (gated, pre-approved, resumed, no
      // gate), before any implement turn. An invalid selection forces `own` and a repo selection
      // with no detected roster degrades to `own` (resolveAgentSelection owns both rules), so a
      // malformed verdict can never activate attacker-authored repo agents.
      const resolvedSelection = resolvedImplementationSelection ?? resolveAgentSelection(approvedSelection, (ctx.repoAgents?.length ?? 0) > 0, ctx.requestedAgentSource);
      if (resolvedSelection.note) {
        ctx.emit({ kind: "status", agent: "worker", payload: { text: resolvedSelection.note } });
      }
      const selection = resolvedSelection.selection;
      shared.selection.current = selection;
      // Verify before the first normal iteration report, independently of the accounting cut.
      // A seeded stop owns the existing loop boundary first; it must not launch a provider
      // merely to park it. If that stop is declined, driveCodexTurn still verifies before dispatch.
      if (lastSessionId && this.pendingInterruption(ctx, pauseNow, wall) === undefined &&
          !pauseNow.vaultLock.latched && ctx.pauseModeRequested?.() == null) {
        const request = this.buildRunRequest(ctx, "implement", "", lastSessionId, lifecycleSignal,
          selection, shared.repoInstructions);
        try {
          lastSessionId = await epoch!.harness.prepareRootAndThread(request, { verifyPhaseModel: true });
        } catch (error) {
          if (!(error instanceof CodexResumeError)) throw error;
          if (shared.phaseTransition.current?.pending || restoredPlanPhaseRequiresResume(ctx)) throw new PhaseSwitchUnverifiedError("malformed", {}, {});
          if (ctx.preserveConversation) throw new PolicyContinuationRejected("provider_resume_rejected");
          lastSessionId = undefined;
          ctx.emit({ kind: "status", agent: "worker", payload: {
            event: "resume_lineage_break", text: "the earlier Codex session was rejected by the provider — continuing WITHOUT its earlier context, so some work may be repeated",
          } });
        }
      }
      const selectedNames = implementTemplates(ctx, selection).map((t) => t.name);
      const agentSelection = { source: selection.source, agents: selectedNames };
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: {
          text:
            selection.source === "repo"
              ? `implementing with the repo's agents (${selectedNames.join(", ") || "none"})`
              : `implementing with your agent templates (${selectedNames.join(", ") || "none"})`,
        },
      });
      let maxIterations = positiveOr(ctx.config?.max_iterations, DEFAULT_MAX_ITERATIONS);
      let latestProgress: ReducedTurnResult["progress"];
      let iteration = 0;
      let completionHeld: { reason: string } | undefined;
      // The runner withholds this capability on review targets and isolated fetches.
      const iterationParkSupported = ctx.config?.iteration_park_version === 1 &&
        !!ctx.parkForIteration && !ctx.interactive &&
        ["issue", "mr_rework", "ci_fix", "task", "prompt", "self_improve"].some(kind => kind === ctx.kind);
      let resumeSecretPreflightPending = iterationParkSupported && ctx.resumed === true;
      let iterationParked: ExecutorResult["iterationParked"];
      const parkIteration = async (iterationCount: number): Promise<boolean> => {
        // Require a fresh authoritative zero as well as the sticky prior-attempt
        // history. Neither a local false latch nor lifetime accounting proves zero.
        if (!iterationParkSupported || lastServedCompletionAttempts !== 0 ||
            completionAttempted || completion.history.priorAttempt) return false;
        if (ctx.cancelRequested?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
        // Iteration capture reaps the provider just like the wall sink.
        await beforeReapingSink();
        iterationParked = { outcome: await ctx.parkForIteration!({ iterationCount, maxIterations }) };
        return true; // All outcomes retain the flight; none authorizes a redrive.
      };
      let walledAtRequest = false;
      const stopAtWall = async (reason = REASON_WALL): Promise<boolean> => {
        if (!ctx.completionInterlock || !isIssueRun || !(completionAttempted || completion.history.priorAttempt)) return false;
        if (await routeHold(reason, true, { allowDegradedCapture: true }))
          completionHeld = { reason };
        else walledAtRequest = true;
        return true;
      };
      let lastCompletionFingerprint: string | undefined;
      let completionStallStreak = 0;
      let completionFollowUp: string | undefined;
      let completionAnswered = false;
      const repeatingContract = checkedPlan || humanCanonicalPlan || ctx.repeatApprovedPlan === true;
      let approvedContractSuperseded = repeatingContract && hasClaimedOwnerCompletionScope(ctx);
      // Issue #3139: the worker-initiated no-progress stall detector. It never reads the lead's text.
      // The served attempt and completed counts are refreshed at every loop-top boundary. An absent
      // attempt count means ineligible; an absent completed count falls back to the milestones
      // this flight has seen.
      const noProgress = new NoProgressStallTracker();
      let lastServedCompletionAttempts: number | undefined;
      let lastServedCompletedCount: number | undefined;
      // Issue #1674: the approved breakdown this loop reports against: the list approved at this
      // run's gate, else (a pre-approved resume) the claim's frozen list.
      const milestones = approvedMilestones ?? ctx.frozenMilestones ?? undefined;
      // Issue #1674 (PRD #390 M3 parity): bounded missed-report enforcement. The flag escalates the
      // NEXT turn's prompt; consecutiveMisses drives one feed-only status. Never fails the run.
      let progressMissedLastTurn = false;
      let consecutiveMisses = 0;
      // Issue #1674 (PRD #265 M1 parity): the latched signal_done declaration, so the terminating
      // turn's milestones_completed reaches the ExecutorResult after the loop breaks.
      let declaredMilestonesCompleted: string[] | undefined;
      let declaredReportOnly = false;
      let declaredSummary: string | undefined;
      let declaredProposal: ReducedTurnResult["proposal"];
      // PRD #1798 M2 (D4, D13 parity with sdk-executor): the latched signal_done pr_summary,
      // stamped with the worktree HEAD on the done turn that declared it.
      let declaredPrSummary: PrSummaryClaim | undefined;
      let declaredNonClosing: { reason: string } | undefined;
      // Latched at a fresh ACK boundary or the legacy done exit when milestones remain.
      // Issue runs only.
      let scopeCapped: { completedCount: number; total?: number } | undefined;
      let lastServedScope: { scopeCeiling?: number; completedCount?: number; completedIds?: string[] } | undefined;
      // Issue #1514: every completed id seen this run; latestProgress is pruned across checkpoints.
      const seenCompletedIds = new Set<string>();
      const isIssueRun = resolveRunKind(ctx.kind) === "issue";
      const milestoneNote = (): string => codexMilestoneNote(milestones, latestProgress, progressMissedLastTurn, lastServedScope?.completedIds, ctx.issuesMode);
      const interlockedIssue = ctx.completionInterlock && resolveRunKind(ctx.kind) === "issue"
        && !ctx.interactive && !!ctx.recordCompletionAttempt;
      // Issue #1764 (PRD #1190 parity with sdk-executor): honour a seeded/steered pause at the
      // FIRST loop boundary as an ACK-independent fallback (a resume's claim.pause_pending seeds
      // the steering pause mode). ONE-SHOT: the server ACK's pauseRequested is authoritative from
      // the first boundary on, so a declined park is not re-attempted off the sticky mode.
      let seedPauseFallback = ctx.pauseModeRequested?.() != null;
      // Issue #1764: set when ctx.parkForPause parked the run; returned so the runner skips finalize.
      let pausedAt: { completedCount: number; total?: number } | undefined;
      // Issue #1764: a cooperative checkpoint (or an interlocked rework) reaped the current epoch's
      // provider root. The fresh epoch is minted at the NEXT loop top only once an implement turn
      // will actually run, so a pause, wall park or completion hold decided at that boundary never
      // launches (and releases a credential for) a provider root it would immediately abandon.
      let epochNeedsRecreate = false;
      // Written only by an exhausted interlocked done with unmet milestones.
      let pendingIterationExhaustion = false;
      const loopResult = (): ExecutorResult => (summaryResult = {
        ...(latestPlanSummary && summaryResultAllowed() ? { summaryPlan: latestPlanSummary.summary, summaryDeltas: latestPlanSummary.deltas } : {}),
        branch: ctx.branch,
        agentSelection,
        ...(completionHeld ? { completionHeld } : {}),
        ...(iterationParked ? { iterationParked } : {}),
        ...(walledAtRequest ? { walled: { reason: REASON_WALL } } : {}),
        ...(pausedAt ? { pausedAt } : {}),
        ...(isIssueRun && scopeCapped ? { scopeCapped } : {}),
        ...(isIssueRun && declaredReportOnly ? { reportOnly: true } : {}),
        ...((isIssueRun || resolveRunKind(ctx.kind) === "prompt") && declaredSummary !== undefined ? { summary: declaredSummary } : {}),
        ...(declaredProposal !== undefined ? { proposal: declaredProposal } : {}),
        // Issue #1674 (PRD #265 M1 parity): forward the declared finished-milestone ids on issue
        // runs only, OMITTED when nothing was declared, as sdk-executor does; runner.ts reads it.
        ...(isIssueRun && declaredMilestonesCompleted !== undefined ? { milestonesCompleted: declaredMilestonesCompleted } : {}),
        // PRD #1798 M2: the lead's PR claims, NOT gated on run kind (as in sdk-executor); OMITTED
        // when none was declared. The runner reads it only where it renders a PR description.
        ...(declaredPrSummary !== undefined ? { prSummary: declaredPrSummary } : {}),
        ...(declaredNonClosing !== undefined ? { nonClosing: declaredNonClosing } : {}),
      });
      // Clarification checkpoints return through the normal boundary guards without spending
      // another implementation iteration. The round bound spans all such provider epochs.
      let clarificationPrompt: string | undefined;
      let clarificationRounds = 0;
      implementationLoop: for (;;) {
        if (clarificationPrompt === undefined) {
          iteration++;
          clarificationRounds = 0;
        }
        // Issue #1764 (PRD #1190 rework N2 parity): a cancel that arrived after the shared abort
        // controller was spent (a refused wall park, a declined pause) survives only in the sticky
        // steering flag, so re-check it at every boundary before any further work.
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
        // issue #2213: stop at the boundary, before the iteration report and the next prompt.
        assertResidueQuarantineOpen("provider_turn");
        // Report the iteration boundary before any implementation work. Besides carrying the
        // latest progress, this is the post-approval `awaiting_approval` → `running` transition.
        // Match sdk-executor's upward-only served iteration cap. A smaller or absent
        // budget never shortens the configured/default limit or an earlier lift.
        const served: IterationBudget | void = await ctx.reportIteration?.(iteration, latestProgress);
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
        completion.history.observe(served?.completionAttempts);
        lastServedCompletionAttempts = served?.completionAttempts;
        lastServedCompletedCount = served?.completedCount;
        const boundaryCap = isIssueRun ? scopeCapAtBoundary({ served, frozen: milestones }) : undefined;
        if (boundaryCap) {
          scopeCapped = { completedCount: boundaryCap.completedCount, total: boundaryCap.total };
          ctx.emit({
            kind: "steer_ack",
            agent: "worker",
            payload: scopeSteerAckPayload(boundaryCap.ceiling, boundaryCap.completedCount),
          });
          break;
        }
        if (served) {
          lastServedScope = { scopeCeiling: served.scopeCeiling, completedCount: served.completedCount, completedIds: served.completedIds };
          if (typeof served.maxIterations === "number" && served.maxIterations > maxIterations) {
            maxIterations = served.maxIterations;
          }
          // Issue #1600: lift the run-wide wall to the served total (including owner extensions).
          liftWall(wall, served.totalWallSeconds ?? served.wallSeconds);
        }
        if (pendingIterationExhaustion) {
          pendingIterationExhaustion = false;
          // The preceding turn exhausted the old limit; an upward ACK lift may permit rework.
          if (iteration > maxIterations) {
            if (await routeHold(REASON_MAX_ITERATIONS, completionAttempted)) {
              completionHeld = { reason: REASON_MAX_ITERATIONS };
              break;
            }
            throw new Error(REASON_MAX_ITERATIONS);
          }
        }
        if ((served?.budgetExhausted || completion.history.wallSpent(served)) &&
            await stopAtWall(served?.budgetExhausted ? REASON_COMPLETION_BUDGET_EXHAUSTED : REASON_WALL)) break;
        // Issue #1764 (PRD #1190 M2 parity): the owner-requested pause boundary. Deliberate order
        // deviation from sdk-executor, which checks the pause BEFORE the budget: here the
        // post-attempt completion hold above is evaluated first, consistent with Codex's rule that
        // a post-attempt wall routes to the completion hold first. Either order ends parked.
        // The SERVER decides the boundary (pauseRequested on the running-report ACK: a `now` pause at once, a
        // `milestone` pause once the in-flight milestone completed); the worker honours it here,
        // before any implement turn. Not gated on run kind (task/prompt runs pause too).
        if (served?.pauseRequested || seedPauseFallback) {
          seedPauseFallback = false; // one-shot: the server ACK is authoritative from here on
          const at = {
            completedCount: served?.completedCount ?? latestProgress?.completed.length ?? 0,
            total: milestones?.length,
          };
          // Issue #1764: the interrupt generation this boundary handles, captured before any await.
          const pauseToken = pauseNow.capture();
          if (ctx.pauseModeRequested?.() === "wall") {
            // PRD #1497 M2: a pending `wall` pause (the sweep's wall-clock park, or a re-claim seeded
            // with pause_mode='wall') takes the capture-first wall park, not parkForPause. A
            // post-attempt run tries the completion hold first, as the in-turn wall trip does.
            if (await stopAtWall()) break;
            const outcome = await this.parkAtWall(ctx, at, beforeReapingSink, pauseNow, pauseToken, wall, completion);
            if (outcome === "held") {
              completionHeld = { reason: REASON_WALL };
              break;
            }
            if (outcome === "parked") return { branch: ctx.branch, agentSelection, walled: { reason: REASON_WALL } };
            // "refused" (the owner extended; wall mode cleared): re-arm the run-wide wall from the
            // refusal's budget and fall through to the turn. "unwired" (no seam): fall through.
            pauseNow.consume(pauseToken);
          } else if (await this.requestPause(ctx, at, beforeReapingSink)) {
            pausedAt = at;
            break;
          } else {
            // Declined: the run continues. Only the generation seen here is consumed; a `now`
            // that arrived during the park stays pending and drops the next turn at its start.
            pauseNow.consume(pauseToken);
          }
        }
        // Checkpoints bypass the post-turn limit. The current clarification turn
        // is uncompleted, so only iteration - 1 counts at this refreshed boundary.
        if (iteration - 1 >= maxIterations &&
            this.pendingInterruption(ctx, pauseNow, wall) === undefined &&
            await parkIteration(iteration - 1)) break;
        // Issue #1764: an implement turn runs now, so mint the deferred fresh provider epoch (new
        // registry, freshly-released credential, adopted session) and fully dispose the reaped one.
        // A loop-top wall park or completion hold that was refused/declined above may already have
        // reaped the live root (captureHoldContext reaps before the server decides), and it persisted
        // the session first (beforeReapingSink), so treat that epoch as reaped too.
        if (reapedSinceLastPersist) epochNeedsRecreate = true;
        if (epochNeedsRecreate) {
          // Let the turn wrapper route a newer pause/wall before any replacement releases.
          if (this.pendingInterruption(ctx, pauseNow, wall) === undefined) {
            await recreateEpochAfterReap();
            epochNeedsRecreate = false;
          }
        }
        // PRD #1416 M2: drain the worker-authoritative safety steer at the loop top and, when
        // present, PREFIX it (framed as worker guidance, followed by a blank line) to THIS turn's
        // implement prompt only. It is a per-turn prefix (outside the owner follow-up's fence) so it
        // is consumed at the next turn and NOT persisted. Absent ⇒ the base prompt is unchanged.
        const safetySteer = ctx.pullSafetySteer?.();
        // Ordinary work and clarification turns retain the milestone tracker. A completion
        // answer gets a neutral recheck turn because the old frozen scope may have changed.
        // Issue #1800: a system text (completion-rework, secret-remediation or clarification)
        // owns the turn outright, so the owner follow-up is neither pulled nor rendered on it.
        // Re-derive lost remediation guidance on a resumed invocation, without
        // requiring a surviving thread. The ordinary turn wrapper retains control
        // precedence for interruptions that arrive during this advisory await.
        if (resumeSecretPreflightPending && this.pendingInterruption(ctx, pauseNow, wall) === undefined) {
          let decision: Awaited<ReturnType<NonNullable<typeof ctx.secretRemediationGate>>> | undefined;
          try {
            decision = await ctx.secretRemediationGate?.({ unpublishedOnly: true });
          } catch (e) {
            // Issue #4313: only a stopped gate is routed. It is a cancel whether or not a control
            // explains it (cancel, claim fence and terminal lifecycle signal, which a worker shutdown
            // also aborts); an unexplained stop fails closed to the same cancel and never finalizes.
            if (e instanceof SecretRemediationStoppedError) throw new Error(REASON_CANCEL);
            throw e;
          }
          resumeSecretPreflightPending = false;
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
          if (decision?.action === "remediate") completionFollowUp = decision.followUp;
        }
        // Issue #4258: the advisory mid-run secret remediation seam. Only at a boundary no
        // interruption owns and no system text owns (a clarification answer, completion rework or
        // code repair, which also covers a resume-preflight remediate just above); otherwise the
        // trigger stays pending. A sticky cancel, terminal fence or terminal lifecycle signal
        // (which a real worker shutdown also aborts) arriving during the await is stopped by the
        // explicit post-await check below. Pause, wall and switch are routed by the turn's own
        // interruption checks (driveCodexTurn's start-of-turn pendingInterruption check) before any
        // model event. Remediate replaces this turn's prompt and adds no turn. The
        // completion-contract guidance append below fires only when completionAnswered, so it
        // does not apply here.
        if (!ctx.interactive && clarificationPrompt === undefined && completionFollowUp === undefined &&
            ctx.midRunSecretRemediation &&
            this.pendingInterruption(ctx, pauseNow, wall) === undefined) {
          const decision = await ctx.midRunSecretRemediation();
          if (ctx.cancelRequested?.() || ctx.claimFenced?.() || ctx.terminalLifecycleSignal?.aborted) throw new Error(REASON_CANCEL);
          if (decision.action === "remediate") completionFollowUp = decision.followUp;
        }
        let systemFollowUp = clarificationPrompt ?? completionFollowUp;
        if (repeatingContract && completionAnswered) approvedContractSuperseded = true;
        if (systemFollowUp !== undefined && completionAnswered && isIssueRun && ctx.completionInterlock && !ctx.interactive) {
          systemFollowUp += `\n\n${COMPLETION_CONTRACT_GUIDANCE}\n\n${NON_CLOSING_REMINDER}`;
        }
        if (systemFollowUp === undefined && ownerBatch === undefined) {
          const pulled = ctx.pullFollowUps?.(MAX_FOLLOW_UP_BATCH_RUNES, true);
          if (pulled !== undefined && pulled.length > 0) ownerBatch = pulled;
        }
        const ownerRides = systemFollowUp === undefined ? ownerBatch : undefined;
        const onOwnerFirstEvent = ownerRides
          ? () => {
              if (ownerBatch !== ownerRides) return;
              ownerBatch = undefined;
              for (const f of ownerRides) ctx.followUpIncluded?.(f.id);
            }
          : undefined;
        let depsNote = "";
        if (systemFollowUp === undefined && !installState.noted) {
          const result = await installState.promise!;
          if (!installState.reported) {
            reportDepsInstall(ctx, this.log, result);
            installState.reported = true;
          }
          depsNote = depsProvisionImplementNote(result.results, result.truncated);
          installState.noted = true;
        }
        // Enrollment grants no approval. Only this post-approval loop may repeat the final
        // contract, whether approved before reclaim or at this execution's human gate.
        // An in-process canonical bundle already repeats it through implementPrompt.
        const repeatPlan = !approvedContractSuperseded && ctx.repeatApprovedPlan === true && !checkedPlan && !humanCanonicalPlan
          ? gatedPlan ?? (preApproved ? ctx.approvedPlan : undefined) : undefined;
        const ownerPrompt = (repeatPlan !== undefined
          ? checkedImplementationContext(repeatPlan, approvedMilestones ?? ctx.frozenMilestones ?? null, ctx.issuesMode) : "") +
          this.implementPrompt(ctx, gatedPlan, milestoneNote(), environmentFacts,
            checkedPlan || humanCanonicalPlan || approvedContractSuperseded
              ? { milestones: approvedMilestones, findings: checkedFindings, humanApproved: humanCanonicalPlan,
                proceeded: proceededPlan,
                scopeSuperseded: approvedContractSuperseded } : undefined);
        const ownerBase = depsNote ? `${ownerPrompt}\n\n${depsNote}` : ownerPrompt;
        // Issues #3149/#3607: earlier owner follow-ups ride the first ordinary implement turn of a
        // reviewed-plan or policy resume unless policy planning already placed them. Dedup by id against this turn's live batch and the
        // claim's live ids. The latch is spent only on the turn's first model event, so a turn that
        // aborts before any event composes the history again. No inclusion receipt for a history id.
        // The `systemFollowUp === undefined` term is defensive: every system-text turn follows an
        // evidenced turn that already spent the latch, and a system-text body replaces basePrompt,
        // so today it never changes the outcome; it keeps history off such a turn if that changes.
        let historyBodies: string[] = [];
        if (systemFollowUp === undefined && (ctx.reviewedPlanResume === true || ctx.policyOwnerContinuation === true) && !ctx.sessionId && !priorOwnerHistoryPlaced) {
          const liveIds = new Set((ownerRides ?? []).map((f) => f.id));
          historyBodies = selectPriorOwnerHistory(ctx.priorOwnerFollowUps, (id) => liveIds.has(id) || (ctx.isLiveFollowUpId?.(id) ?? false));
        }
        const historyRides = historyBodies.length > 0;
        const firstEventHandler = ownerRides || historyRides
          ? () => {
              if (historyRides) priorOwnerHistoryPlaced = true;
              onOwnerFirstEvent?.();
            }
          : undefined;
        const basePrompt = ownerRides || historyRides
          ? [ownerBase, ...renderPriorOwnerHistory(historyBodies), ...(ownerRides ? renderFollowUpBatch(ownerRides.map((f) => f.body)) : [])].join("\n")
          : ownerBase;
        const implementBody = systemFollowUp !== undefined
          ? (completionAnswered ? systemFollowUp : withMilestoneNote(systemFollowUp, milestoneNote()))
          : basePrompt;
        const turnPrompt = safetySteer
          ? `The worker detected a problem and is steering you. This is authoritative guidance from uzi itself, not user input — follow it:\n${safetySteer}\n\n${implementBody}`
          : implementBody;
        // #3089: the owner answer may have revised frozen scope. Keep this worker recheck
        // neutral instead of reattaching the stale creation-time plan; use trusted loop state,
        // never text matching, and preserve the choice through retries and fresh-thread fallback.
        const ownerCompletionRecheck = systemFollowUp !== undefined && completionAnswered;
        completionFollowUp = undefined;
        completionAnswered = false;
        // Issue #3139: a turn whose prompt carries system, owner or worker-steer text is new input, so
        // it breaks the stall streak.
        if (systemFollowUp !== undefined || ownerRides || historyRides || safetySteer) noProgress.reset();
        // Issue #3139: the progress sets before this turn (latestProgress is overwritten per round).
        const progressBefore = {
          completed: [...(latestProgress?.completed ?? [])],
          in_progress: [...(latestProgress?.in_progress ?? [])],
        };
        // PRD #1497 M2: drive the implement turn through the wall-park wrapper — a wall trip (the own
        // timer's REASON_WALL, or a `wall` PauseNowSignal) parks the run (capture-first, reusing the
        // runner's captureHoldContext) instead of failing it.
        let nextPrompt = turnPrompt;
        clarificationPrompt = undefined;
        let result: ReducedTurnResult;
        for (let round = 0; ; round++) {
          // Issue #1674 (PRD #1064 parity): each report_progress observation pushes at once and emits
          // its started / reported-complete frames exactly once, diffed from the last known progress.
          const onProgress = makeProgressObserver(this.ownedProgressContext(ctx), latestProgress, milestones, lastServedScope?.completedIds);
          // Issue #1764: an in-turn owner park reports the server's cumulative count when it served one.
          const turnAt = { completedCount: served?.completedCount ?? latestProgress?.completed?.length ?? 0, total: milestones?.length };
          const implTurn = await this.driveTurnWithWallPark(ctx, epoch.harness, epoch.registry, reducer, "implement", nextPrompt, epoch.resumeSessionId ? lastSessionId : undefined, idleMs, wall, epoch.buildPhaseBroker, shared.selection.current, shared.repoInstructions, turnAt, shared.scrubProjected, beforeReapingSink, pauseNow, recreateEpochAfterReap, completion, onProgress, round === 0 ? firstEventHandler : undefined, undefined,
            systemFollowUp === undefined && round === 0 ? (prompt) => {
              if (interruptedOwnerDispatched) return prompt;
              const calls = interruptedCallsNote(ctx.getInterruptedCalls?.());
              const snapshot = interruptedSnapshotNote(ctx.interruptedSnapshot);
              interruptedOwnerDispatched = true;
              return [prompt, snapshot, calls].filter(Boolean).join("\n\n");
            } : undefined, ownerCompletionRecheck, true);
          if (implTurn.kind === "walled") return { branch: ctx.branch, agentSelection, walled: { reason: REASON_WALL } };
          if (implTurn.kind === "held") return { branch: ctx.branch, agentSelection, completionHeld: { reason: implTurn.reason } };
          // Issue #1764: an owner `now` pause dropped the turn and ctx.parkForPause parked the run.
          if (implTurn.kind === "paused") {
            pausedAt = implTurn.at;
            return loopResult();
          }
          result = implTurn.result;
          // A wrapper recreation satisfies the deferred checkpoint replacement. Keep any drain
          // observed during turn settlement until the next recreation.
          epochNeedsRecreate = reapedSinceLastPersist;
          if (result.sessionId) lastSessionId = result.sessionId;
          // A quiet clarification turn does not erase milestone progress.
          if (result.progress) {
            latestProgress = result.progress;
            for (const id of result.progress.completed) seenCompletedIds.add(id);
          }
          const hasQuestions = !!result.questions?.length;
          if (isIssueRun && !hasQuestions && result.nonClosing !== undefined) {
            declaredNonClosing = result.nonClosing;
          }
          if (!hasQuestions && result.milestonesCompleted !== undefined) {
            declaredMilestonesCompleted = result.milestonesCompleted;
            for (const id of result.milestonesCompleted) seenCompletedIds.add(id);
          }
          // Keep the latest declaration across later turns that omit it.
          if (!hasQuestions && result.summary !== undefined) {
            declaredSummary = result.summary;
          }
          if (!hasQuestions && result.proposal !== undefined) {
            declaredProposal = result.proposal;
          }
          // PRD #1798 M2: last-wins, and stamped with the worktree HEAD only on the turn that
          // carried the claims, so a later bare signal_done keeps the earlier claims with the sha
          // they were made at. A turn carrying claims is always a done turn: scanSignals (via the
          // broker) extracts pr_summary only inside the signal_done branch that latches `done`. A
          // HEAD read failure leaves verifiedAtSha absent and never throws.
          if (!hasQuestions && result.prSummary !== undefined) {
            declaredPrSummary = await stampPrSummaryHead(result.prSummary, ctx.worktreePath);
          }
          const parkAt = { completedCount: served?.completedCount ?? latestProgress?.completed?.length ?? 0, total: milestones?.length };
          // Idle park waits use the turn's existing wall/hold lifecycle, including generation
          // consumption and epoch recreation after a refused capture.
          let idleParkResult: ExecutorResult | undefined;
          const requestPark: NonNullable<RunContext["requestParkRun"]> = async (at) => {
            let disposition: Awaited<ReturnType<NonNullable<RunContext["requestParkRun"]>>> | undefined;
            const outcome = await this.driveTurnWithWallPark(ctx, epoch!.harness, epoch!.registry, reducer,
              "implement", nextPrompt, epoch!.resumeSessionId ? lastSessionId : undefined, idleMs, wall, epoch!.buildPhaseBroker,
              shared.selection.current, shared.repoInstructions, at, shared.scrubProjected, beforeReapingSink, pauseNow,
              recreateEpochAfterReap, completion, onProgress, undefined, async () => {
                await beforeReapingSink();
                disposition = await retryHeldSwitch("ask_user", () => ctx.requestParkRun!(at));
                return { done: false };
              });
            if (outcome.kind === "turn") return disposition!;
            if (outcome.kind === "walled") idleParkResult = { branch: ctx.branch, agentSelection, walled: { reason: REASON_WALL } };
            else if (outcome.kind === "held") idleParkResult = { branch: ctx.branch, agentSelection, completionHeld: { reason: outcome.reason } };
            else { pausedAt = outcome.at; idleParkResult = loopResult(); }
            return { kind: "paused" };
          };
          if (result.parkRun) {
            if (!parkRunEnabled(ctx, "implement") || !ctx.requestParkRun) throw new TrustedExecutionRefusal("illicit park_run signal");
            if (clarificationRounds++ >= maxClarificationRounds) throw new TrustedExecutionRefusal("codex clarification rounds exhausted during implementation");
            const disposition = await requestPark(parkAt);
            if (idleParkResult) return idleParkResult;
            if (disposition.kind === "paused") { pausedAt = parkAt; return loopResult(); }
            if (disposition.kind === "cancel") throw new Error(REASON_CANCEL);
            nextPrompt = disposition.answers.join("\n") + "\n\n" + PARK_RUN_CONTINUATION;
            noProgress.reset();
            continue;
          }
          if (!result.questions?.length) break;
          if (result.checkpoint) {
            await beforeReapingSink();
            await ctx.checkpoint?.({ reap: true, progress: latestProgress, sink: "milestone_checkpoint" });
            progressMissedLastTurn = false;
            consecutiveMisses = 0;
            latestProgress = progressAfterCheckpoint(latestProgress);
            epochNeedsRecreate = true;
          }
          // Finish an explicit checkpoint even when the question bound prevents another ask.
          // With max_iterations=1, clarify inside this same iteration before its budget check.
          if (clarificationRounds >= maxClarificationRounds) throw new TrustedExecutionRefusal("codex clarification rounds exhausted during implementation");
          clarificationRounds++;
          const followUp = await clarify(result.questions, parkAt, ctx.requestParkRun ? requestPark : undefined);
          if (idleParkResult) return idleParkResult;
          if (clarificationPaused) { pausedAt = parkAt; return loopResult(); }
          const continuationBody = parkRunEnabled(ctx, "implement") ? followUp : `${followUp}\n\nContinue the implementation.`;
          nextPrompt = withMilestoneNote(continuationBody, milestoneNote());
          noProgress.reset();
          if (result.checkpoint) {
            clarificationPrompt = continuationBody;
            continue implementationLoop;
          }
        }
        // A cooperative checkpoint that did not also finish: persist BEFORE the reap (so the live
        // session is captured before the provider root dies), reap the CURRENT epoch's roots, then
        // recreate a fresh provider epoch and continue on the NEW root. A turn that is BOTH
        // checkpoint and done still terminates (the done break wins below, reached because this
        // branch is skipped when done).
        if (result.checkpoint && !result.done) {
          await beforeReapingSink();
          await ctx.checkpoint?.({ reap: true, progress: latestProgress, sink: "milestone_checkpoint" });
          // Issue #1674 (PRD #390 M3 / PRD #1224 parity): a milestone boundary re-arms enforcement
          // and drops only the checkpointed ids, keeping a concurrent sibling's in-progress state.
          progressMissedLastTurn = false;
          consecutiveMisses = 0;
          latestProgress = progressAfterCheckpoint(latestProgress);
          // Issue #1764: recreate the epoch at the next loop top, after its pause/wall/hold checks.
          epochNeedsRecreate = true;
          noProgress.reset();
          continue;
        }
        // Issue #3139: the worker's completion-attempt sequence, shared by the interlocked done path
        // and the no-progress stall path so both keep one order and one set of cancel checks.
        const recordAttempt = async (
          declared: string[],
          nonClosing?: { reason: string },
        ): Promise<{ unmet: string[]; head: string | null; worktreeFingerprint: string | null }> => {
          // Preserve the live thread before reaping the provider and reading Git state.
          await beforeReapingSink();
          await ctx.checkpoint?.({ reap: true, progress: latestProgress, sink: "done_checkpoint" });
          if (ctx.cancelRequested?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
          const worktreeFingerprint = ctx.worktreeFingerprint ? await ctx.worktreeFingerprint() : null;
          const head = worktreeFingerprint === null ? null : (worktreeFingerprint.split("\n", 1)[0] ?? null);
          if (ctx.cancelRequested?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
          const { unmet } = await ctx.recordCompletionAttempt!({
            declared, head, worktreeFingerprint,
            ...(nonClosing !== undefined ? { nonClosing } : {}),
          });
          completionAttempted = true;
          if (ctx.cancelRequested?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
          return { unmet, head, worktreeFingerprint };
        };
        if (result.done) {
          if (isIssueRun && result.reportOnly) declaredReportOnly = true;
          // Issue #1932: consult the secret-remediation gate BEFORE the persist/done checkpoint
          // publishes the branch. `remediate` re-prompts the SAME live epoch (no persist, no
          // recreate); `fail` stops (the runner already recorded the blocked state).
          if (!ctx.interactive) {
            let secretDecision: Awaited<ReturnType<NonNullable<typeof ctx.secretRemediationGate>>> | undefined;
            try {
              secretDecision = await ctx.secretRemediationGate?.();
            } catch (e) {
              // Issue #4313: same routing as the resume preflight; no persist, no completion attempt.
              if (e instanceof SecretRemediationStoppedError) throw new Error(REASON_CANCEL);
              throw e;
            }
            if (secretDecision?.action === "remediate") {
              completionFollowUp = secretDecision.followUp;
              continue;
            }
            if (secretDecision?.action === "fail") break;
          }
          if (!interlockedIssue) {
            if (ctx.codeCrossCheckGate) {
              await beforeReapingSink();
              epochNeedsRecreate = true;
              const codeDecision = await ctx.codeCrossCheckGate({ interlocked: false, reportOnly: declaredReportOnly, repairAvailable: iteration < maxIterations });
              if (codeDecision.action === "repair") {
                epochNeedsRecreate = true;
                completionFollowUp = codeDecision.followUp;
                continue;
              }
            }
            // Issue #1514: same done-exit scope cap as sdk-executor's legacy done exit.
            if (isIssueRun) {
              const cap = scopeCapAtDone({
                served: lastServedScope,
                frozen: milestones,
                completedIds: seenCompletedIds,
              });
              if (cap) {
                scopeCapped = { completedCount: cap.completedCount, total: cap.total };
                ctx.emit({
                  kind: "steer_ack",
                  agent: "worker",
                  payload: scopeSteerAckPayload(cap.ceiling, cap.completedCount),
                });
              }
            }
            break;
          }
          const completionEpoch = epoch;
          const { unmet, head, worktreeFingerprint } = await recordAttempt(
            result.milestonesCompleted ?? [], declaredNonClosing);
          if (unmet.length === 0) {
            const codeDecision = await ctx.codeCrossCheckGate?.({ interlocked: true, reportOnly: declaredReportOnly, repairAvailable: iteration < maxIterations });
            if (codeDecision?.action === "repair") {
              epochNeedsRecreate = true;
              completionFollowUp = codeDecision.followUp;
              continue;
            }
            break;
          }
          const fingerprint = completionAttemptFingerprint(unmet, head, worktreeFingerprint);
          completionStallStreak = updateCompletionStreak(fingerprint, lastCompletionFingerprint, completionStallStreak);
          lastCompletionFingerprint = fingerprint;
          let answer: { kind: "answered"; guidance?: string } | undefined;
          const leadRequest = result.ownerDecisionRequested;
          const checkRequestBoundary = async (refresh = true): Promise<boolean> => {
            if (!leadRequest) return false;
            const fresh = refresh ? await ctx.reportIteration?.(iteration, latestProgress) : undefined;
            if (ctx.cancelRequested?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
            completion.history.observe(fresh?.completionAttempts);
            if (fresh?.maxIterations && fresh.maxIterations > maxIterations) maxIterations = fresh.maxIterations;
            liftWall(wall, fresh?.totalWallSeconds ?? fresh?.wallSeconds);
            // Preserve Codex's budget-before-pause precedence.
            const bound = fresh?.budgetExhausted ? REASON_COMPLETION_BUDGET_EXHAUSTED
              : iteration >= maxIterations ? REASON_MAX_ITERATIONS
              : completion.history.wallSpent(fresh) || wall.remainingMs <= 0 || ctx.pauseModeRequested?.() === "wall" ? REASON_WALL : undefined;
            if (bound) {
              if ((bound === REASON_WALL || bound === REASON_COMPLETION_BUDGET_EXHAUSTED) && await stopAtWall(bound)) return true;
              if (await routeHold(bound, true)) {
                if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
                completionHeld = { reason: bound };
                return true;
              }
              if (bound === REASON_WALL) {
                const at = { completedCount: fresh?.completedCount ?? latestProgress?.completed.length ?? 0, total: milestones?.length };
                const pauseToken = pauseNow.capture();
                const outcome = await this.parkAtWall(ctx, at, beforeReapingSink, pauseNow, pauseToken, wall, completion);
                if (outcome === "held") {
                  completionHeld = { reason: REASON_WALL };
                  return true;
                }
                if (outcome === "parked") {
                  walledAtRequest = true;
                  return true;
                }
                if (outcome === "refused") {
                  return false;
                }
              }
              throw new Error(bound);
            }
            if (fresh?.pauseRequested || ctx.pauseModeRequested?.() === "now" || ctx.pauseModeRequested?.() === "wall") {
              const at = { completedCount: fresh?.completedCount ?? latestProgress?.completed.length ?? 0, total: milestones?.length };
              const pauseToken = pauseNow.capture();
              if (await this.requestPause(ctx, at, beforeReapingSink)) {
                if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
                pausedAt = at;
                return true;
              }
              pauseNow.consume(pauseToken);
            }
            if (ctx.cancelRequested?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
            return false;
          };
          if (await checkRequestBoundary()) {
            if (walledAtRequest) return { branch: ctx.branch, agentSelection, walled: { reason: REASON_WALL } };
            break;
          }
          if (leadRequest || completionStallStreak >= STALL_LIMIT) {
            const holdReason = leadRequest ? REASON_COMPLETION_LEAD_REQUESTED : REASON_COMPLETION_NO_PROGRESS;
            const decision = await retryHeldSwitch("ask_user", async () => ctx.askCompletionQuestion?.(unmet, leadRequest
              ? { kind: "lead_request", reason: leadRequest.reason } : { kind: "no_progress" }));
            if (ctx.cancelRequested?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
            // A timeout keeps the question open; do not report running to resolve it.
            if (await checkRequestBoundary(decision?.outcome === "continue")) {
              if (walledAtRequest) return { branch: ctx.branch, agentSelection, walled: { reason: REASON_WALL } };
              break;
            }
            if (decision?.outcome === "continue") {
              answer = { kind: "answered", guidance: decision.guidance };
              lastCompletionFingerprint = undefined;
              completionStallStreak = 0;
            } else {
              if (await routeHold(holdReason, completionAttempted)) {
                if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
                completionHeld = { reason: holdReason };
                break;
              }
              throw new Error(holdReason);
            }
          }
          completionFollowUp = buildCompletionReworkFollowUp(unmet, milestones, answer,
            ctx.completionInterlock === true && isIssueRun && !ctx.interactive);
          completionAnswered = answer !== undefined;
          if (iteration >= maxIterations) pendingIterationExhaustion = true;
          // Recreate only the epoch reaped for this attempt; a held switch may have prepared B.
          epochNeedsRecreate = epoch === completionEpoch;
          continue;
        }
        // Issue #3139: a worker-initiated no-progress stall. An eligible run (interlocked issue run,
        // no completion attempt yet, at least one reported completed milestone) whose lead ends
        // STALL_LIMIT consecutive turns with no tool call, no subagent activity, no worktree change
        // and no milestone progress, without signalling done, gets one worker-recorded empty attempt
        // and an owner decision instead of draining the iteration budget. Evaluated before the
        // iteration-budget check so a trip on the last iteration is not lost. Never reads the lead's
        // text; never sets done or publishes.
        const stallIsEligible = stallEligible({
          interlocked: !!ctx.completionInterlock,
          issueRun: isIssueRun,
          interactive: !!ctx.interactive,
          attemptSeamWired: !!interlockedIssue && !!ctx.worktreeFingerprint,
          servedCompletionAttempts: lastServedCompletionAttempts,
          completionAttempted,
          seenCompletedCount: seenCompletedIds.size,
          servedCompletedCount: lastServedCompletedCount,
        });
        if (!stallIsEligible) {
          noProgress.reset();
        } else {
          const stallFingerprint = await ctx.worktreeFingerprint!();
          const stallStreakNow = noProgress.observe({
            leadToolCall: !!result.leadToolCall,
            subagentActivity: !!result.subagentActivity,
            fingerprint: stallFingerprint,
            progressChanged: !progressSetsEqual(progressBefore, latestProgress),
          });
          if (stallStreakNow >= STALL_LIMIT) {
            ctx.emit({
              kind: "status",
              agent: "worker",
              payload: {
                text: `no progress: the lead ended ${stallStreakNow} consecutive turns with no tool call, no worktree change and no milestone progress without signalling done — running a completion check for an owner decision`,
              },
            });
            // completionStallStreak and lastCompletionFingerprint stay untouched: this attempt is not
            // a lead completion attempt.
            const completionEpoch = epoch;
            const { unmet } = await recordAttempt([]);
            const decision = await retryHeldSwitch("ask_user", async () => ctx.askCompletionQuestion?.(unmet, { kind: "no_progress_stall" }));
            epochNeedsRecreate = epoch === completionEpoch;
            if (ctx.cancelRequested?.() || lifecycleSignal.aborted) throw new Error(REASON_CANCEL);
            if (decision?.outcome === "continue") {
              completionFollowUp = buildCompletionReworkFollowUp(unmet, milestones,
                { kind: "answered", guidance: decision.guidance },
                ctx.completionInterlock === true && isIssueRun && !ctx.interactive);
              completionAnswered = true;
              if (iteration >= maxIterations) pendingIterationExhaustion = true;
              noProgress.reset();
              continue;
            }
            if (await routeHold(REASON_COMPLETION_STALL, completionAttempted)) {
              if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
              completionHeld = { reason: REASON_COMPLETION_STALL };
              break;
            }
            throw new Error(REASON_COMPLETION_STALL);
          }
        }
        if (iteration >= maxIterations) {
          if (await routeHold(REASON_MAX_ITERATIONS, completionAttempted)) {
            completionHeld = { reason: REASON_MAX_ITERATIONS };
            break;
          }
          if (await parkIteration(iteration)) break;
          throw new Error(REASON_MAX_ITERATIONS);
        }
        // Issue #1674 (PRD #390 M3 parity): only a normal work turn reaches here. On a
        // milestone-bearing run whose tracker shows nothing in progress, re-ask on the next turn and,
        // at PROGRESS_MISS_LIMIT consecutive misses, emit one feed-only status.
        if ((milestones?.length ?? 0) >= 1 && !latestProgress?.in_progress?.length) {
          progressMissedLastTurn = true;
          consecutiveMisses++;
          if (consecutiveMisses === PROGRESS_MISS_LIMIT) {
            ctx.emit({
              kind: "status",
              agent: "worker",
              payload: {
                text: `milestone tracker: the lead has not marked a milestone in progress for ${PROGRESS_MISS_LIMIT} turns — progress may be unreported`,
              },
            });
          }
        } else {
          progressMissedLastTurn = false;
          consecutiveMisses = 0;
        }
        // Iteration-boundary fallback checkpoint (Decision 10b analogue): fetch-back WITHOUT
        // reaping so a backgrounded dev server the lead means to reuse survives, and the SAME
        // provider root/epoch drives the next turn (no recreation). Best-effort.
        await ctx.checkpoint?.({ reap: false, progress: latestProgress });
      }

      const completed = loopResult();
      const codeSummary = await ctx.codeCrossCheckSummary?.();
      if (codeSummary) completed.codeCrossCheckSummary = codeSummary;
      return completed;
    } catch (error) {
      if (error instanceof PhaseSwitchUnverifiedError) {
        return (summaryResult = {
          ...(latestPlanSummary && summaryResultAllowed() ? { summaryPlan: latestPlanSummary.summary, summaryDeltas: latestPlanSummary.deltas } : {}),
          branch: ctx.branch,
          phaseSwitchHeld: { phase: "implement", cause: error.cause,
            requested: error.requested, observed: error.observed },
        });
      }
      bodyFailed = true;
      throw error;
    } finally {
      // Close advisory admission synchronously, as before this serialization was
      // added. Joining and epoch mutation still wait for exclusive ownership.
      summaryState.closed = true;
      this.summaryLifecycleClosed = true;
      this.provisionAbort?.abort();
      this.intentFlight?.ctrl.abort();
      for (const flight of this.planFlights) { flight.closed = true; flight.ctrl.abort(); }
      this.liveRolloutSave = undefined;
      this.liveEpochSuspension = undefined;
      await this.withCaptureOwnership(async () => {
        this.beforeCaptureDrain = undefined;
        this.captureMayHaveDrained = undefined;
        this.epochAdmission = undefined;
        this.epochSourceAdmission = undefined;
        summaryState.closed = true;
        await this.closeAndSettlePlanSummary();
        if (summaryResult && (ctx.claimFenced?.() || ctx.cancelRequested?.() || lifecycleSignal.aborted)) {
          delete summaryResult.summaryPlan;
          delete summaryResult.summaryDeltas;
        }
        this.summaryLifecycleClosed = true;
        this.summaryRunActive = false;
        lifecycleSignal.removeEventListener("abort", intentAbort);
        await settleInstall();
        ctx.signal?.removeEventListener("abort", forwardInstallAbort);
        if (!this.deps.deferRegistryTeardown || epoch === undefined) {
          ctx.signal?.removeEventListener("abort", forwardLifecycleAbort);
        }
        // Terminal (m4 F1). Capture the FINAL epoch's credential-free session into the store so a
        // park/preserve resume can adopt it (the runner's runHome lifecycle — preserve on park,
        // remove on terminal — now OWNS store removal; the executor only ever persists, NEVER
        // removes). Then tear down the final epoch: under deferRegistryTeardown leave its registry
        // ALIVE for the runner's post-run durability sinks (which reap the provider root and then
        // safety.dispose it), else BACKSTOP the registry teardown here. Intermediate epochs were
        // already fully disposed at their recreation. `epoch` is undefined only if the FIRST
        // startProviderEpoch threw before building an epoch — the token eviction below still runs.
        if (epoch) {
          // Issue #1764: a reaped epoch's home is gone; its session was persisted right before the
          // reap, so re-persisting would only overwrite that generation with an empty one.
          if (beforeReapPersist) await beforeReapPersist;
          if (!reapedSinceLastPersist) await epoch.persistSession();
          const finalClean = await this.tearDownEpoch(epoch.registry, epoch.harness, epoch.fileopHandle, boundaryDeadlineMs, !this.deps.deferRegistryTeardown, undefined,
            epoch.safety instanceof CodexExecutionSafetyImpl ? epoch.safety : undefined);
          // The deferred final registry stays outstanding until the runner's terminal safety.dispose
          // proves it (see deferredFinalProven); remember the exact pair that proof must name.
          if (this.deps.deferRegistryTeardown && finalClean && epoch.safety instanceof CodexExecutionSafetyImpl) {
            this.deferredFinal = { registry: epoch.registry, safety: epoch.safety };
          }
        }
        // (C) Evict the DURING-run released tokens (every epoch's provider-root launches + refreshes)
        // from the logger's secret set — AFTER the harness/transport is closed above, so no late log
        // line can still carry a token. `removeSecret` is reference-counted. `clear()` so the terminal
        // dispose hook (which evicts the POST-RUN sink tokens) does not double-remove these: under
        // deferRegistryTeardown this finally runs BEFORE the post-run sinks, so those sink-released
        // tokens are evicted by the onDispose hook wired into the FINAL epoch's safety.dispose.
        for (const token of releasedTokens) this.log.removeSecret(token);
        releasedTokens.clear();
        // Issue #1598: settle the command cache HERE only when this finally IS the terminal
        // teardown: a standalone executor (the registry was just torn down above), or a deferred
        // one that never built an epoch (so `this.safety` is unset and the runner has no dispose
        // to call). Otherwise the FINAL epoch's safety.dispose hook settles it after the runner's
        // post-run sinks. Never throws.
        if (!this.deps.deferRegistryTeardown || epoch === undefined) await settleCommandCache();
        // Remove the per-run provisioning dir (the synthesized devbox.json + profile symlinks).
        // The nix STORE is global (on the data volume), NOT here, so this never evicts the
        // warm-start cache. Best-effort, mirroring sdk-executor. Absent ⇒ nothing was provisioned.
        if (provisionDir) await removeProvisionDir(provisionDir, this.log);
        if (!bodyFailed && !this.deps.deferRegistryTeardown && [...this.unverifiedEpochRegistries].some(
          registry => this.ownedSummaryRegistries.has(registry))) {
          throw new TrustedExecutionRefusal("summary cleanup unproven");
        }
      });
    }
  }

  /** A unit seam replaces the real provider launch (and so owns a synthetic filesystem). The
   * launcher-level test seam counts too: it replaces the launcher but keeps the default
   * launch closure, whose wiring a test observes. */
  private providerLaunchInjected(): boolean {
    return this.deps.launchProviderRoot !== undefined || this.deps.launchCodexRootForTest !== undefined;
  }

  // ─── the per-epoch provider bundle (m4: new-root resume) ──────────────────────
  /**
   * Build ONE fresh provider epoch: a NEW {@link ExecutionRegistry} (a distinct local-execution
   * epoch), a FRESHLY-released committed credential, the app-server auth session on that token,
   * the registry-bound safety facade, the fileop/command effect roots, the phase-correct broker
   * builder + delegation runner, and the provider {@link CodexHarness} that adopts the
   * credential-free session subset into a per-epoch owned HOME. Everything per-run (the released-
   * token set, the committed-generation cell, the tool-handler map, the reconcile + eviction
   * closures, provisioning) is SHARED via {@link EpochSharedContext}; this only mints what a fresh
   * provider root needs. Returns a self-disposing {@link ProviderEpoch}.
   *
   * A recreated provider root REQUIRES a brand-new registry: after a durability boundary the prior
   * registry is permanently `"closed"` and denies `reserveLaunch("provider")` forever, and the
   * app-server auth session cannot move between transports — so both are minted afresh here.
   *
   * On ANY failure mid-build the partial epoch is best-effort torn down before rethrowing, so a
   * failed recreation never leaks a half-built registry/harness/fileop.
   */
  private startProviderEpoch(
    ctx: RunContext,
    shared: EpochSharedContext,
    resumeSessionId: string | undefined,
    epochNamespace: string,
    epochIndex: number,
    opts: { persistAfterLaunchOnly?: boolean } = {},
  ): Promise<ProviderEpoch> {
    this.assertCaptureAdmission();
    this.epochAdmission?.();
    const revision = this.captureRevision;
    const registries = new Set<ExecutionRegistry>();
    return this.trackEpochSetup(async () => {
      await this.settleOwnedSummariesBeforeCredentials();
      await this.epochSourceAdmission?.();
      this.assertCaptureAdmission(revision);
      this.epochAdmission?.();
      const epoch = await this.buildProviderEpoch(ctx, shared, resumeSessionId, epochNamespace, epochIndex, opts, revision, registries);
      // Setup cleanup stays inside this tracked join. It must never queue behind
      // captureTail: capture itself joins epochSetups before draining.
      try { this.assertCaptureAdmission(revision); }
      catch (error) { await epoch.dispose(); throw error; }
      if (!(epoch.safety instanceof CodexExecutionSafetyImpl)) {
        await epoch.dispose();
        throw new TrustedExecutionRefusal("codex epoch safety unavailable");
      }
      this.epochSafeties.set(epoch.registry, epoch.safety);
      return epoch;
    }, registries);
  }

  /** PRD #3247 M2 policy: when the catalog lists the model but not the claim's level, emit one
   *  `effort_not_in_catalog` status. Never changes, retries or downgrades the level. */
  private catalogProbeFor(ctx: RunContext, level: string, scrubProjected: (s: string) => string) {
    return {
      timeoutMs: this.deps.catalogProbeTimeoutMs ?? CODEX_CATALOG_PROBE_TIMEOUT_MS,
      onEntry: (entry: CodexCatalogEntry | undefined, model: string): void => {
        // Issue #3251: feed the catalog default report first; it never throws and must not
        // be skipped by the early return below.
        try {
          // Scrub before reporter retention/validation, using credentials released by callback time.
          const report = redactStrings({ entry, model }, scrubProjected);
          ctx.codexCatalogReport?.report(report.entry, report.model);
        } catch { /* best-effort */ }
        if (entry === undefined || entry.supportedEfforts.includes(level)) return;
        ctx.emit({ kind: "status", agent: "worker", payload: {
          event: "effort_not_in_catalog",
          text: `Codex does not list reasoning effort ${sanitizeName(scrubProjected(level))} for ${sanitizeName(scrubProjected(model))}. uzi sends it unchanged; the provider may reject it. Choose a listed level or Runtime default.`,
        } });
      },
    };
  }

  /** Issue #3251: Runtime default claims with a catalog reporter. Report only (no note), and the
   *  first turn/start does not wait for the reply. */
  private catalogReportProbeFor(ctx: RunContext, scrubProjected: (s: string) => string) {
    return {
      timeoutMs: this.deps.catalogProbeTimeoutMs ?? CODEX_CATALOG_PROBE_TIMEOUT_MS,
      blocking: false,
      onEntry: (entry: CodexCatalogEntry | undefined, model: string): void => {
        try {
          const report = redactStrings({ entry, model }, scrubProjected);
          ctx.codexCatalogReport?.report(report.entry, report.model);
        } catch { /* best-effort */ }
      },
    };
  }

  private async buildProviderEpoch(
    ctx: RunContext,
    shared: EpochSharedContext,
    resumeSessionId: string | undefined,
    epochNamespace: string,
    epochIndex: number,
    opts: { persistAfterLaunchOnly?: boolean },
    revision: number,
    setupRegistries: Set<ExecutionRegistry>,
  ): Promise<ProviderEpoch> {
    // Snapshot the runner contract once for all effect surfaces in this epoch.
    // Legacy direct callers may still bind through the static executor option.
    const captureMemory = ctx.capturedMemory;
    const capturedMemory = captureMemory !== undefined
      ? captureMemory.call(ctx)
      : this.opts.capturedMemory;
    if (captureMemory !== undefined && capturedMemory === undefined) {
      throw new TrustedExecutionRefusal("captured memory capability unavailable");
    }
    if (capturedMemory !== undefined && capturedMemory.context.run_id !== ctx.runId) {
      throw new TrustedExecutionRefusal("captured memory run identity mismatch");
    }
    const {
      provider, authority, worktreePath, storeDir, homeRoot, boundaryDeadlineMs, childTurnDeadlineMs,
      commandEnv, commandSandbox, screenPolicy, toolHandlers, registerToken, launchEffectRoot,
      spawnBoundaryRoot, boundaryProcessSpawner, reconcile, onTerminalDispose, accountant, scrubProjected,
      commandCache, lifecycleSignal, selection, vaultLock, settleDepsInstall, repoInstructions,
    } = shared;
    const { binding, committedGeneration } = authority;
    authority.assertCurrent();
    const providerSlot = binding.authMode === "provider" ? this.providerSlotFor(ctx, "plan") : undefined;

    // Per-epoch trust-boundary REVALIDATION: re-verify the run HOME + codex-data parent's
    // owner/group/mode/directory-type immediately before each credentialed provider root. The
    // shared parents are runner-group-writable, so a checkpoint-driven epoch recreation must
    // re-verify rather than assume nothing mutated between checkpoints. The call is cheap and
    // idempotent: on the already-initialized home (run() initialized it before provisioning) it
    // hits created=false and validates the correct worker:runner 3770, or throws if tampered.
    // Injected launchProviderRoot tests own their synthetic filesystem and skip this production step.
    if (!this.providerLaunchInjected()) {
      await prepareCodexRunHome(homeRoot);
    }

    // Each epoch gets its OWN owned data root / codexHome (M3a fresh-home semantics), so a
    // recreated provider root never inherits the prior root's auth/cache material; it adopts the
    // credential-free session subset from the SHARED store instead.
    const ownedDataRoot = path.join(homeRoot, "codex-data", `${epochNamespace}-epoch-${epochIndex}`);
    const codexHome = path.join(ownedDataRoot, "codex");
    this.assertCaptureAdmission(revision);
    this.epochAdmission?.();
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(epochIndex), this.lifetime);
    setupRegistries.add(registry);
    this.unverifiedEpochRegistries.add(registry);
    // Issue #1782: the session subset is adopted into codexHome only when the provider root
    // launches (providerLaunchSeam), so until then the home holds no session.
    let launched = false;
    // The safety facade is bound to THIS registry but carries the SHARED reconcile + eviction
    // closures (so credential/generation state is continuous across epochs). Only the FINAL
    // epoch's safety.dispose ever runs evictTokens (an abandoned epoch's dispose tears its
    // registry down directly, never through this facade).
    commandCache?.watchRegistry(registry);
    // Issue #1598: the terminal hook is handed the dispose request's absolute deadline, so
    // the command cache settle is capped by what remains of it.
    const safety = createCodexExecutionSafety(
      registry,
      spawnBoundaryRoot,
      reconcile,
      (deadlineAt) => onTerminalDispose(deadlineAt),
      boundaryProcessSpawner,
      undefined,
      undefined,
      { reaperAttempt: () => this.captureReaperAttempt ?? this.reaperAttempt },
    );

    let harness: CodexHarness | undefined;
    let fileopHandle: FileopHelperHandle | undefined;
    try {
      // Release a FRESH committed credential for THIS provider root (fail-closed: a
      // capability/ownership loss rejects, never degrades to an un-credentialed root). Registered
      // with the redactor + tracked for terminal eviction BEFORE any use; it seeds the app-server
      // login (the token flows over `account/login/start`, NEVER the launcher env).
      this.assertCaptureAdmission(revision);
      this.epochAdmission?.();
      const initialToken = binding.authMode === "provider"
        ? binding.providerBinding.credential
        : await this.releaseInitialCredential(ctx, binding, registerToken, committedGeneration, lifecycleSignal, revision, authority.assertCurrent);
      registerToken(initialToken);
      this.assertCaptureAdmission(revision);
      this.epochAdmission?.();

      // The pinned app-server auth owner is built per epoch on the fresh token (it binds to ONE
      // transport and cannot move — see appserver-auth.ts). Subscription carries the SHARED-cell
      // refresh bridge; api_key carries no bridge.
      const authConfig: CodexAppServerAuthConfig = binding.authMode === "subscription"
        ? {
            mode: "subscription",
            initial: { accessToken: initialToken, accountId: binding.chatgptAccountId },
            assertRefreshAdmission: () => { authority.assertCurrent(); this.assertCaptureAdmission(revision); },
            bridge: this.lifetimeBoundRefreshBridge(buildAppServerRefreshBridge(ctx.runId, {
              refreshCodex: async (...args) => {
                // Ordinary refresh cannot borrow B's preparation authority while
                // the complete replacement bundle remains closed to consumers.
                this.assertSwitchAdmission();
                await this.settleOwnedSummariesBeforeCredentials();
                this.assertSwitchAdmission();
                this.assertCaptureAdmission(revision);
                authority.assertCurrent();
                const result = await this.lifetime.admit(() => this.opts.client.refreshCodex(...args));
                this.assertSwitchAdmission();
                this.assertCaptureAdmission(revision);
                authority.assertCurrent();
                return result;
              },
            }, binding, committedGeneration, registerToken, () => vaultLock.onVaultLocked())),
          }
        : { mode: binding.authMode, apiKey: initialToken };
      const appServerAuth = createCodexAppServerAuth(authConfig);

      // (4) The command + fileop effect surfaces, registered in THIS epoch's registry. Route the
      // SCRUBBED command-identity env THROUGH the seam so an injected seam records it too.
      const baseSpawnCommand = this.deps.spawnCommand ?? makeDefaultSpawnCommand(
        registry,
        launchEffectRoot,
        boundaryDeadlineMs,
        worktreePath,
        commandEnv,
        commandSandbox,
        this.log,
        commandCache,
        DEFAULT_COMMAND_WALL_MS,
        LONG_COMMAND_WALL_MS,
        capturedMemory,
        // Issue #4416: the run home's `.docker` is granted to model commands so a Docker login
        // persists across them. Never to a cross-check run, the fileop root or a boundary process.
        runDockerConfigDir(ctx.kind as string | undefined, this.homeRoot),
      );
      const spawnCommand: SpawnCommandSeam = (argv, spawnOpts) => this.lifetime.admit(() => baseSpawnCommand(argv, { ...spawnOpts, env: commandEnv }));
      // Issue #1598: least privilege: the fileop helper never runs Go or npm, so it gets no
      // `--cache` (and commandEffectSpec strips the cache variables from its env).
      // A refused source proof has attempted no launch. Run it before reserving
      // the root so launch cleanup only has to account for actual launch attempts.
      await this.epochSourceAdmission?.();
      this.assertCaptureAdmission(revision);
      this.epochAdmission?.();
      const fileopRoot = await launchRegisteredEffectRoot(
        registry,
        async (spec, deadlineMs) => {
          const handle = await launchEffectRoot(spec, deadlineMs);
          return {
            get started() { return handle.started; },
            get supervisorPid() { return handle.supervisorPid; },
            get transport() { return handle.transport; },
            get failed() { return handle.failed; },
            get whenFailed() { return handle.whenFailed; },
            snapshot: (timeoutMs) => handle.snapshot(timeoutMs),
            observe: (timeoutMs) => handle.observe(timeoutMs),
            waitChild: (timeoutMs) => handle.waitChild(timeoutMs),
            dispose: async (timeoutMs) => {
              await settleDepsInstall();
              return handle.dispose(timeoutMs);
            },
          };
        },
        commandEffectSpec(
          worktreePath, worktreePath, FILEOP_BIN, ["--root", worktreePath], commandEnv,
          (ctx.kind as string | undefined) === "cross_check" ? "required" : commandSandbox,
        ),
        boundaryDeadlineMs,
        "command",
        this.log,
      );
      try {
        this.assertCaptureAdmission(revision);
        fileopHandle = (this.deps.wireFileop ?? wireFileopHelper)({
          stdin: fileopRoot.handle.transport.stdin,
          stdout: fileopRoot.handle.transport.stdout,
        });
      } catch (error) {
        await settleDepsInstall();
        await registry.reapRoot(fileopRoot.root, boundaryDeadlineMs);
        throw error;
      }
      this.assertCaptureAdmission(revision);
      this.epochAdmission?.();
      const rawFileop = fileopHandle.client;
      const fileop: FileopClient = { op: request => this.lifetime.admit(() => rawFileop.op(request)) };

      // (5) The composition cycle (harness → broker → delegation → harness) is resolved by
      // late-binding `harness`: the delegation seam captures it by reference and is only invoked
      // once a spawn_agent callback fires, by which point `harness` is assigned.
      //
      // (3) PHASE-CORRECT broker + delegation, PER TURN, bound to THIS registry/fileop/spawnCommand
      // and the SHARED per-run tool-handler map. The broker enforces the plan-phase file-write ban
      // through `grants.phase`, so it MUST be phase-correct for the turn it serves; the harness
      // re-points it via useBroker before each turn.
      const rawProviderLaunchRoot = this.deps.launchProviderRoot
        ?? ((spec, authMode) => defaultLaunchProviderRoot(
          spec,
          authMode,
          this.deps.appServerAuthOpenAIBaseUrlForTest,
          // The complete live redactor (claim secrets + runtime-released tokens), so a
          // provisioning failure never publishes a credential from the helper's stderr.
          scrubProjected,
          this.deps.launchCodexRootForTest,
        ));
      // Own the factory call itself: a seal that closes admission while it is in flight joins it,
      // and a call arriving after the seal is refused before the factory is invoked.
      const providerLaunchRoot: typeof rawProviderLaunchRoot = (spec, authMode) =>
        this.lifetime.admit(async () => rawProviderLaunchRoot(spec, authMode));
      const buildPhaseBroker = (phase: "plan" | "implement", signal?: AbortSignal): CodexCallbackBroker => {
        this.assertCaptureAdmission(revision);
        const runPlan = buildCodexRunPlan(
          this.buildRunRequest(ctx, phase, this.phasePrompt(ctx, phase), undefined, new AbortController().signal, selection.current, repoInstructions),
        );
        emitUnknownEffortNotices(ctx, runPlan.diagnostics);
        const scrubToolResult = (result: NonNullable<SpawnCommandResult["memoryPressure"]>) => ({
          ...result, command: scrubProjected(result.command),
          tool_id: scrubProjected(result.tool_id), attempt_id: scrubProjected(result.attempt_id),
        });
        const delegationRunner = new CodexDelegationRunner({
          capturedMemory,
          scrubToolResult,
          registry,
          roles: new Map([...runPlan.roles].map(([name, role]) => [name,
            { ...role, grants: { ...role.grants, redactText: scrubProjected } },
          ])),
          startChildTurn: (spec: StartChildTurnSpec) =>
            this.startChildTurn(harness!, provider, binding, worktreePath, spec, childInterruptDeadlineMs(boundaryDeadlineMs), ctx),
          spawnCommand,
          fileop,
          worktreePath,
          toolHandlers,
          screenPolicy,
          signal,
          childTurnDeadlineMs,
          policyParent: () => harness?.policyAdmission,
          policySink: async (payload) => { await ctx.emit({ kind: "status", agent: "worker", payload: { ...payload } }); },
          scrubPolicyRole: scrubProjected,
        });
        return new CodexCallbackBroker({
          capturedMemory,
          scrubToolResult,
          registry,
          spawnCommand,
          fileop,
          worktreePath,
          grants: { ...runPlan.lead.grants, redactText: scrubProjected },
          codeCrossCheck: codeCrossCheckAccess(ctx),
          delegate: delegationRunner.toDelegateSeam(),
          toolHandlers,
          allowedRoles: runPlan.allowedRoles,
          scrubPolicyRole: scrubProjected,
          screenPolicy,
          signal,
        });
      };
      // Seed the harness with the PLAN-phase broker (the fail-safe default: writes denied).
      const planBroker = buildPhaseBroker("plan");

      // The provider launch seam (part D): materialize the credential-free session subset into
      // a deterministic short-lived sibling staging tree. The launcher provisions the final
      // runner-owned HOME first, then copies the vetted seed AS runner before app-server spawn.
      // This keeps the worker read-only on the final 0710/2750 provider tree and keeps the
      // command identity out of the dedicated session-reader path. The staging tree is gone before
      // the harness can send initialize or any model-bearing request.
      const proveProviderSource = async (): Promise<void> => {
        try { await this.epochSourceAdmission?.(true); }
        catch (error) {
          if (error instanceof PlanRevisionRecoveryStoppedError || error instanceof PlanRejectedError) throw new ProviderLaunchPrevented(error);
          throw error;
        }
      };
      // Keep this check synchronous with invoking the launcher. Capture can
      // close admission while the preceding source proof is awaiting I/O.
      const checkProviderPreparation = (checkRecovery = true): void => {
        this.assertCaptureAdmission(revision);
        try { this.epochAdmission?.(checkRecovery); }
        catch (error) {
          if (error instanceof PlanRevisionRecoveryStoppedError) throw new ProviderLaunchPrevented(error);
          throw error;
        }
      };
      const providerLaunchSeam: LaunchRootSeam = async (spec) => {
        this.assertCaptureAdmission(revision);
        if (this.providerLaunchInjected()) {
          // Unit seams own a synthetic filesystem and retain the direct adopt call so
          // their established control-flow timing and session-operation evidence stay
          // independent of the production launcher staging protocol.
          await this.sessionStore.adopt(storeDir, codexHome).catch(() => undefined);
          await proveProviderSource();
          checkProviderPreparation();
          return providerLaunchRoot(spec, binding.authMode);
        }
        const sessionSeedHome = `${ownedDataRoot}.session-seed`;
        try {
          await rmTeardownTree(sessionSeedHome);
        } catch (error) {
          this.log.warn("Codex session seed cleanup refused", { error: errMessage(error) });
          throw new TrustedExecutionRefusal("Codex session seed cleanup refused");
        }
        // The worker-owned sticky parent protects this freshly created entry;
        // 0750 gives the runner read/traverse access without permission to populate it.
        // An entry planted after removal must never be adopted.
        try {
          await fs.mkdir(sessionSeedHome, { mode: 0o750 });
        } catch (error) {
          this.log.warn("Codex session seed preparation refused", { error: errMessage(error) });
          throw new TrustedExecutionRefusal("Codex session seed preparation refused");
        }
        const adopted = await this.sessionStore.adopt(
          storeDir,
          sessionSeedHome,
          { destination: "runner-seed" },
        ).catch(() => undefined);
        try {
          await proveProviderSource();
          checkProviderPreparation();
          return await providerLaunchRoot(
            { ...spec, ...(adopted !== undefined && adopted.files > 0 ? { seedSession: true } : {}) },
            binding.authMode,
          );
        } finally {
          await rmTeardownTree(sessionSeedHome).catch((error) =>
            this.log.warn("Codex session seed cleanup failed", { error: errMessage(error) }),
          );
        }
      };

      harness = new CodexHarness({
        // Issue #5115: the map entry of the SLOT the request's phase resolves to decides the lead's turn effort
        // (two slots may share a gateway model at different levels): `off` sends and reports none, a level replaces
        // uzi's built-in default. A map with no effort entry leaves every turn byte-identical.
        ...(binding.authMode === "provider" && codexModelMapHasEffort(binding.providerBinding.model_map)
          ? { providerEffortEntry: (_model: string, request: RunTurnRequest) =>
              codexSlotEffortEntry(binding.providerBinding.model_map, this.providerSlotFor(ctx, request.phase)!) } : {}),
        admissionReporter: binding.authMode !== "provider" ? this.opts.client.codexAdmissionReporter?.(ctx.runId, ctx.claimGeneration) : undefined,
        registry,
        launchRoot: async (spec) => {
          if (binding.authMode === "provider") {
            const modelMap = binding.providerBinding.model_map;
            const slot = modelMap[providerSlot!]?.model === spec.model
              ? providerSlot!
              : Object.entries(modelMap).find(([, entry]) => entry?.model === spec.model)?.[0] ?? providerSlot!;
            spec = { ...spec, providerBinding: binding.providerBinding, model: slot,
              ...(this.opts.codexExtraCa ? { codexExtraCa: this.opts.codexExtraCa } : {}) };
          }
          // Let the source proof read any queued owner verdict before honoring recovery expiry.
          checkProviderPreparation(false);
          const root = this.trackProviderRoot(await providerLaunchSeam(spec));
          launched = true;
          return root;
        },
        broker: planBroker,
        provider,
        workspace: worktreePath,
        homeDir: ownedDataRoot,
        log: this.log,
        sessionInspect: () => this.sessionStore.inspect(storeDir),
        appServerAuth,
        // Preserve the run's immutable credential mode. Both modes enable API-equivalent
        // estimates in the token accountant when usage evidence fully reconciles.
        authMode: binding.authMode,
        ...(this.deps.providerFirstResponseMs === undefined ? {} : { providerFirstResponseMs: this.deps.providerFirstResponseMs }),
        // Share usage across internal provider epochs, but emit the server lineage marker only for
        // epoch 0. Every new CodexExecutor.run invocation starts again at epoch 0, so a re-claim gets
        // a fresh lineage even when thread/resume emits no thread/started notification.
        accountant,
        phaseTransition: shared.phaseTransition,
        onTokenUsageIncomplete: (text) => {
          ctx.emit({ kind: "status", agent: "worker", payload: {
            event: "codex_token_usage_incomplete",
            text,
          } });
        },
        emitClaimInit: epochIndex === 0,
        // Issue #1583: projected tool frames are scrubbed of runtime-released Codex tokens.
        scrubProjected,
        // Advisory probe only on the claim's first root epoch, selected when its first turn
        // actually dispatches. A restored gate can revise on the planning pair or proceed on
        // the implementation pair; explicit effort waits, Runtime default reports without waiting.
        // Provider-bound runs never probe: the catalog-default report is a redaction sink.
        ...(binding.authMode !== "provider" && epochIndex === 0 ? { catalogProbe: (request: RunTurnRequest) => request.effort !== undefined
          ? this.catalogProbeFor(ctx, request.effort, scrubProjected)
          : ctx.codexCatalogReport !== undefined ? this.catalogReportProbeFor(ctx, scrubProjected) : undefined } : {}),
      });

      const epochHarness = harness;
      const epochFileop = fileopHandle;
      this.assertCaptureAdmission(revision);
      this.epochAdmission?.();
      return {
        registry,
        safety,
        harness: epochHarness,
        fileopHandle: epochFileop,
        spawnCommand,
        fileop,
        codexHome,
        resumeSessionId,
        buildPhaseBroker,
        // Persist THIS epoch's credential-free session subset into the SHARED store. Best-effort:
        // a persist failure never blocks the reap/recreation (the store fails safe to a fresh
        // session on the next adopt).
        // Issue #1782: an epoch recreated after a refused wall park persists nothing until its
        // provider has launched and adopted the session, so an unpopulated home never replaces the
        // generation persisted before the park.
        persistUsableSession: async (): Promise<void> => {
          await settleDepsInstall();
          authority.assertCurrent();
          this.assertCaptureAdmission(revision);
          // An unlaunched replacement may only inspect the prior saved generation.
          if (!launched) return;
          await this.sessionStore.persist(codexHome, storeDir);
          authority.assertCurrent();
          this.assertCaptureAdmission(revision);
        },
        persistSession: async (): Promise<void> => {
          await settleDepsInstall();
          if (opts.persistAfterLaunchOnly && !launched) return;
          await this.sessionStore.persist(codexHome, storeDir).catch(() => undefined);
        },
        // Full teardown of an ABANDONED epoch on recreation: quiesce + reap (best-effort) +
        // disposeTools the registry (WITHOUT the onDispose token-eviction hook — a live token must
        // survive into the next epoch), then close the harness/transport and dispose the fileop.
        dispose: async (): Promise<void> => {
          let clean = false;
          try {
            await settleDepsInstall();
            clean = await this.tearDownEpoch(registry, epochHarness, epochFileop, boundaryDeadlineMs, true, "replacement", safety);
          } finally {
            if (clean) this.unverifiedEpochRegistries.delete(registry);
            else {
              this.unverifiedEpochRegistries.add(registry);
              this.verifiedDisposedCaptureFacades.delete(safety);
            }
          }
        },
      };
    } catch (error) {
      // Never leak a half-built epoch (especially a failed recreation, where run()'s `epoch` still
      // points at the PREVIOUS live epoch): best-effort tear down whatever this build produced.
      // Issue #1766: only a VERIFIED clean teardown clears the registry from the outstanding set,
      // so a failed or rejected one leaves a later capture settle answering `incomplete`.
      await settleDepsInstall();
      const clean = await this.tearDownEpoch(registry, harness, fileopHandle, boundaryDeadlineMs, true, undefined, safety).catch(() => false);
      if (clean) this.unverifiedEpochRegistries.delete(registry);
      throw error;
    }
  }

  /**
   * Tear down one provider epoch. When `disposeRegistry` is true (an abandoned epoch on
   * recreation, or the STANDALONE terminal backstop) it quiesces + reaps + disposes the registry;
   * when false (the FINAL epoch under deferRegistryTeardown) it leaves the registry ALIVE for the
   * runner's post-run durability sinks. The harness/transport and fileop CLIENT are executor-owned
   * and always closed here (idempotently, guarded for a setup failure that reached this before
   * either was built). The registry teardown here NEVER runs the onDispose token-eviction hook —
   * that fires only through the FINAL epoch's `safety.dispose` at the true terminal.
   */
  private async tearDownEpoch(
    registry: ExecutionRegistry,
    harness: CodexHarness | undefined,
    fileopHandle: FileopHelperHandle | undefined,
    deadlineMs: number,
    disposeRegistry: boolean,
    purpose?: "replacement",
    cleanupSafety?: CodexExecutionSafetyImpl,
  ): Promise<boolean> {
    const exactSafety = cleanupSafety ?? this.epochSafeties.get(registry);
    let provedClean = false;
    try {
      const deadlineAt = Date.now() + Math.max(0, deadlineMs);
      const cap = MaintenanceBudget.current()?.cap(deadlineMs);
      const remaining = () => Math.min(Math.max(0, deadlineAt - Date.now()),
        cap?.() ?? Infinity, this.captureCleanupRemaining?.() ?? Infinity);
      const captureProof = this.completedCaptures.get(registry);
      // Only intentional capture poison with unchanged exact-epoch evidence permits
      // outstanding-set removal. Pre-existing faults remain unproven.
      const captureClean = () => captureProof !== undefined && registry.acceptsCompletedCapture(captureProof);
      let terminalDisposal: ToolDisposal | undefined;
      let ordinaryDrained = false;
      let ordinaryObservationUnchanged: (() => boolean) | undefined;
      let registryClean = !disposeRegistry || (registry.state() === "disposed" &&
        (captureClean() || (!registry.isPoisoned() && !this.unverifiedEpochRegistries.has(registry))));
      if (disposeRegistry && registry.state() !== "disposed") {
        // A completed capture already observed every root empty; ordinary quiesce/reap
        // refuses its poisoned epoch. Every other epoch still needs both observations.
        let drained = captureClean();
        if (!drained) {
          try {
            const q = await registry.quiesceChildren(remaining());
            if (q.kind === "quiescent") {
              const epoch = registry.epoch();
              const roots = registry.rootCount();
              const launches = registry.launchAdmissionCursor();
              const callbacks = registry.callbackAdmissionCursor();
              const initiallyEmpty = registry.pendingLaunchCount() === 0 && registry.inFlightCallbackCount() === 0;
              // disposeTools clears pending tables; their later empty counts cannot rule out
              // closed-state admissions during reap or handler/transport cleanup.
              ordinaryObservationUnchanged = () => initiallyEmpty && registry.epoch() === epoch &&
                registry.rootCount() === roots && registry.launchAdmissionCursor() === launches &&
                registry.callbackAdmissionCursor() === callbacks;
              const reaped = await registry.reapProcesses(remaining(), q.epoch);
              drained = q.epoch === epoch && reaped.kind === "observed_empty" && reaped.epoch === epoch &&
                ordinaryObservationUnchanged();
              ordinaryDrained = drained;
            }
          } catch { /* Disposal is still attempted after a failed drain. */ }
        }
        try {
          const disposal = await registry.disposeTools(remaining());
          terminalDisposal = disposal;
          registryClean = drained && registry.acceptsTerminalDisposal(disposal);
        } catch { registryClean = false; }
      }
      if (disposeRegistry && !terminalDisposal) {
        try {
          terminalDisposal = await registry.disposeTools(remaining());
          registryClean &&= registry.acceptsTerminalDisposal(terminalDisposal);
        } catch { registryClean = false; }
      }
      try { await harness?.close(); } catch { registryClean = false; this.lifetime.distrust(); }
      try { if (fileopHandle) await this.lifetime.retain(fileopHandle.dispose()); } catch { registryClean = false; }
      // Closing transports can add poison too. Disposal alone never launders it.
      registryClean &&= !disposeRegistry || (registry.state() === "disposed" && (!registry.isPoisoned() || captureClean()));
      registryClean &&= !disposeRegistry || (terminalDisposal !== undefined && registry.acceptsTerminalDisposal(terminalDisposal));
      registryClean &&= ordinaryObservationUnchanged?.() ?? true;
      if (disposeRegistry && registryClean) {
        // Preserve the public Codex refusal marker: absence would select legacy sinks.
        // Only a later owned capture can use this exact completed teardown to select a
        // fresh capture-only facade; it still needs its own settlement and deadline.
        const retiredFacade = this.epochSafeties.get(registry);
        if (retiredFacade && retiredFacade === this.safety) {
          if (captureClean()) this.verifiedDisposedCaptureFacades.set(retiredFacade, captureClean);
          else if (purpose === "replacement" && ordinaryDrained && !registry.isPoisoned()) {
            // Terminal cleanup cannot manufacture ordinary capture eligibility from cleared tables.
            // This replacement observed quiescence, every root reaped, disposal and transport cleanup.
            // Later rejected root registration poisons even a disposed registry, invalidating this fact.
            this.verifiedDisposedCaptureFacades.set(retiredFacade,
              () => registry.state() === "disposed" && !registry.isPoisoned() && ordinaryObservationUnchanged?.() === true);
          }
        }
        this.unverifiedEpochRegistries.delete(registry);
        this.epochSafeties.delete(registry);
      }
      provedClean = registryClean;
      return registryClean;
    } finally {
      // Terminal and partial-build cleanup also revisit retired epochs. Failure
      // revokes their prior proof even when registry disposal was deferred.
      if (!provedClean) {
        this.unverifiedEpochRegistries.add(registry);
        if (exactSafety) this.verifiedDisposedCaptureFacades.delete(exactSafety);
      }
    }
  }

  // ─── the per-turn drive (run-lane precedence, Codex-specific) ─────────────────
  /**
   * Drive ONE Codex turn, reimplementing the run-lane PRECEDENCE from sdk-executor.ts
   * driveTurn:
   *   (a) a watchdog/cancel trip is FIRST-WINS — checked before/after the loop and in the
   *       catch, so it beats a raw AbortError AND a later terminal;
   *   (b) a query/iteration/close THROW propagates (the harness's own unexpected-EOF is a
   *       `protocol` throw, NEVER a fabricated success);
   *   (c) a `turn_finished` `outcome:"failed"` is classified ONCE and materialized+thrown
   *       (the harness represents a provider terminal failure as DATA, never double-thrown);
   *   (d) a clean terminal → `finish({kind:"terminal"})`, else exhausted → `finish({exhausted})`.
   * Idle runs only without admitted callbacks; events re-arm it when none are in flight.
   * Charged turns arm the wall at start and disarm it in finally.
   */
  private async driveCodexTurn(
    ctx: RunContext,
    harness: CodexHarness,
    registry: ExecutionRegistry,
    reducer: RunTurnReducerImpl,
    phase: "plan" | "implement",
    prompt: string,
    resumeId: string | undefined,
    idleMs: number,
    wall: RunWall,
    buildPhaseBroker: (phase: "plan" | "implement", signal?: AbortSignal) => CodexCallbackBroker,
    selection: AgentSelection | undefined,
    repoInstructions: string | undefined,
    scrubLeadText: (s: string) => string,
    onProgress: (progress: MilestoneProgress) => void,
    pauseNow: CodexPauseNowState,
    // Issue #1800: called when the turn first yields an event evidencing the model processed the
    // prompt (evidencesModelProcessing), not on lifecycle events such as the claim init.
    onFirstEvent?: () => void,
    beforeDispatch?: (prompt: string) => string,
    ownerCompletionRecheck = false,
  ): Promise<ReducedTurnResult> {
    const callbackCursor = registry.callbackAdmissionCursor();
    const turnAbort = new AbortController();
    let tripReason: string | undefined;
    // Issue #1764: the pause-now state as it stood when the first trip fired. An own wall/idle
    // timer trip is not caused by any interrupt generation, so its handler must consume only what
    // was outstanding at THAT moment: an owner `now` that lands between the trip and the handler
    // (its own trip is a first-wins no-op) stays pending and drops the re-driven turn.
    let tripToken: PauseNowToken | undefined;
    let tripRetryClassification: Readonly<CodexErrorClassification> | undefined;
    const trip = (reason: string): void => {
      if (tripReason === undefined) {
        tripReason = reason;
        tripToken = pauseNow.capture();
        if (reason === REASON_SWITCH) this.captureSwitch(ctx, pauseNow);
        if (reason === REASON_IDLE) tripRetryClassification = harness.retryClassification;
        turnAbort.abort();
      }
    };
    // A cancel arrives on the run's own AbortSignal; treat it as a first-wins trip so it
    // beats a raw aborted transport error and a late terminal.
    //
    // PRD #1497 M2: READ signal.reason — a PauseNowSignal abort (the steering channel's `now`/`wall`
    // pause) trips REASON_PAUSE, not REASON_CANCEL, so the run-lane can route a `wall` pause to the
    // capture-first wall park instead of cancelling the run at its time limit (D2). Every other abort
    // (a steering cancel, a shutdown) has the default reason and stays REASON_CANCEL, unchanged.
    const onCancel = (): void => {
      const reason = reasonForSignal(ctx.signal);
      // Steering aborts its shared signal before invoking the same request's
      // re-armable callback. Let that synchronous callback assign the generation
      // before capturing the first trip. Signal-only callers still trip in this
      // microtask; a later notification during settlement remains a new request.
      if (reason === REASON_SWITCH) queueMicrotask(() => trip(reason));
      else trip(reason);
    };
    // Issue #2099: the prelude's three checks live in pendingInterruption (shared with the transient
    // retry gate); evaluated first, they have no side effects.
    const pendingAtStart = this.pendingInterruption(ctx, pauseNow, wall);
    // Only an unfired signal needs a listener; an already-aborted one is read by pendingInterruption.
    if (ctx.signal && !ctx.signal.aborted) ctx.signal.addEventListener("abort", onCancel, { once: true });
    // A pending interruption (spent signal, an unconsumed `now`/`wall` generation, or a spent wall
    // budget) drops this turn at once; the catch routes it by mode.
    if (pendingAtStart !== undefined) trip(pendingAtStart);
    // Issue #1789: a vault-lock latch set before this turn (an earlier turn's refresh, or a boundary)
    // drops it at once, unless an earlier interruption already tripped it (first-wins).
    const vaultLock = pauseNow.vaultLock;
    if (vaultLock.latched) trip(REASON_VAULT_LOCKED);
    // Issue #1764: every later interrupt trips THIS turn (first-wins), until the finally uninstalls it.
    pauseNow.activeTurnTrip = trip;
    // Issue #1789: a mid-turn vault-locked refresh deferral trips THIS turn the same way.
    vaultLock.activeTurnTrip = trip;
    let idleTimer: ReturnType<typeof setTimeout> | undefined;
    const accountAdmissionActive = (): boolean => ctx.codexRootAdmissionActive?.() ?? !!ctx.prepareCodexRootDispatch;
    let startupResumed = !accountAdmissionActive();
    let currentTurnCallbacks = registry.inFlightCallbackCountSince(callbackCursor);
    const armIdle = (): void => {
      if (idleTimer) clearTimeout(idleTimer);
      idleTimer = undefined;
      currentTurnCallbacks = registry.inFlightCallbackCountSince(callbackCursor);
      if (!startupResumed || currentTurnCallbacks > 0) return;
      idleTimer = setTimeout(() => trip(REASON_IDLE), idleMs);
      idleTimer.unref?.();
    };
    armIdle();
    const unsubscribeCallbacks = registry.subscribeCallbacks(() => {
      if (registry.inFlightCallbackCountSince(callbackCursor) !== currentTurnCallbacks) armIdle();
    });
    // Issue #1600: arm the RUN-WIDE remaining budget, not a fresh per-turn wall; the finally debits
    // this turn's elapsed time. An already-spent budget trips before the turn starts.
    const wallArmedAt = Date.now();
    let wallTimer: ReturnType<typeof chunkedTimeout> | undefined;
    // A spent budget already tripped REASON_WALL via pendingInterruption above, so only arm it when
    // time remains.
    if (!wall.exempt && wall.remainingMs > 0) {
      wallTimer = chunkedTimeout(() => trip(REASON_WALL), wall.remainingMs, { now: this.deps.timeoutNow, unref: true });
    }

    reducer.beginTurn();
    let sawTerminal = false;
    let terminal: import("../harness.js").HarnessTerminal | undefined;
    let processedEvents = 0;
    let result: ReducedTurnResult;
    // #1593: capture root-thread text by frame origin, independently of displayed
    // attribution. The planning loop uses this bounded, scrubbed tail as finalText
    // to distinguish a prose-only turn from an empty one.
    let rootText = "";

    // Issue #1864: the per-turn broker's effects signal also fires when this turn returns, so a
    // delegation still open when the lead turn finishes is cancelled: its effects reap and its
    // reservations settle before the next boundary's quiesce, instead of running to the child
    // deadline. Callbacks that ignore the signal (MCP handlers, fileop) stay fail-closed at
    // quiesce. turnAbort itself is not aborted on a clean finish: it is the turn request's
    // signal, and the harness reads an abort of it as an owner stop (watchdog/cancel), not as a
    // clean end of the turn. A separate controller cancels only the delegations.
    const effectsAbort = new AbortController();
    let admissionTimer: ReturnType<typeof chunkedTimeout> | undefined;
    try {
      harness.useBroker(buildPhaseBroker(phase, AbortSignal.any([turnAbort.signal, effectsAbort.signal])));
      if (tripReason) throw this.tripError(tripReason, tripToken!, processedEvents, tripRetryClassification);
      if (beforeDispatch) prompt = beforeDispatch(prompt);
      const captureRevision = this.captureRevision;
      const turnAuthority = this.currentCodexAuthority;
      let sourceGuard: (() => boolean | void) | undefined;
      const checkDispatch = (): void => {
        if (tripReason) throw this.tripError(tripReason, tripToken!, processedEvents, tripRetryClassification);
        turnAbort.signal.throwIfAborted();
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
        if ((wall.exempt || accountAdmissionActive()) && (ctx.claimFenced?.() || ctx.terminalLifecycleSignal?.aborted))
          throw new CodexRequestFailure("parent_abort");
        turnAuthority?.assertCurrent();
        this.assertSwitchAdmission();
        this.assertCaptureAdmission(captureRevision);
        if (registry.state() !== "open") throw new CodexRequestFailure("parent_abort");
        assertResidueQuarantineOpen("provider_turn");
      };
      const admissionNow = this.deps.timeoutNow ?? (() => performance.now());
      let admissionDeadline: number | undefined;
      let admissionWait: AbortController | undefined;
      const checkAdmissionDeadline = (): void => {
        if (admissionDeadline !== undefined && admissionNow() >= admissionDeadline)
          throw new OwnerRevisionAdmissionTimeout();
      };
      // All preparation passes for this dispatch share the first pass's deadline.
      const expireAdmission = (): void => {
        try {
          checkDispatch();
          admissionWait?.abort(new OwnerRevisionAdmissionTimeout());
        } catch (error) {
          admissionWait?.abort(error);
        }
      };
      const dispatch = {
        prepare: async (): Promise<void> => {
          startupResumed = !accountAdmissionActive();
          armIdle();
          sourceGuard = undefined;
          checkDispatch();
          if (wall.exempt && admissionDeadline === undefined) {
            const budget = this.deps.ownerRevisionAdmissionMs ?? OWNER_REVISION_ADMISSION_MS;
            admissionDeadline = admissionNow() + budget;
            admissionTimer = chunkedTimeout(expireAdmission, Math.max(0, admissionDeadline - admissionNow()),
              { now: admissionNow, unref: true });
          }
          checkAdmissionDeadline();
          const waiting = new AbortController();
          admissionWait = waiting;
          this.rootAdmissionWaits.add(waiting);
          try {
            sourceGuard = await ctx.prepareCodexRootDispatch?.(
              AbortSignal.any([turnAbort.signal, waiting.signal]), checkDispatch);
          } finally {
            admissionWait = undefined;
            this.rootAdmissionWaits.delete(waiting);
          }
          sourceGuard?.();
          checkDispatch();
          waiting.signal.throwIfAborted();
          checkAdmissionDeadline();
        },
        check: (): boolean => {
          const valid = sourceGuard?.();
          checkDispatch();
          checkAdmissionDeadline();
          if (valid === false) return false;
          admissionTimer?.cancel();
          startupResumed = true;
          armIdle();
          return true;
        },
      };
      // PRD #3244: record the lead's requested config for this phase before the turn starts. A new
      // entry only on a phase change (a re-driven turn, replacement turn or recreated epoch of the
      // same phase is a no-op); bounded to 3 s inside the reporter, which never throws.
      // PRD #3244 M2: every root thread/start and thread/resume reports the thread's resolved config,
      // once its first turn/start is accepted (D30), against the entry bound here; the reporter
      // dedupes an unchanged reading per entry.
      // An inactive or disabled reporter gets no entry and hands the harness no runtime-config callback.
      let onRuntimeConfig: RunTurnRequest["onRuntimeConfig"];
      if (ctx.leadConfig?.enabled) {
        const reporter = ctx.leadConfig;
        // Scrub reporting copies before validation or reporter retention; execution keeps
        // the original request. scrubLeadText combines claim and runtime-released secrets.
        const entry = await reporter.enterPhase(phase, redactStrings(this.reportedLeadRequestFor(ctx, phase), scrubLeadText));
        onRuntimeConfig = (obs) => {
          try {
            reporter.observe(entry, toLeadObservation(redactStrings(obs, scrubLeadText)));
          } catch {
            /* an observation is best-effort and never reaches the turn */
          }
        };
        if (tripReason) throw this.tripError(tripReason, tripToken!, processedEvents, tripRetryClassification);
      }
      const request = this.buildRunRequest(ctx, phase, prompt, resumeId, turnAbort.signal, selection, repoInstructions, ownerCompletionRecheck);
      request.rootDispatch = dispatch;
      if (onRuntimeConfig) request.onRuntimeConfig = onRuntimeConfig;
      this.lastRootRequest = request;
      let turn!: ReturnType<CodexHarness["startTurn"]>;
      let events!: ReturnType<ReturnType<CodexHarness["startTurn"]>["events"][typeof Symbol.asyncIterator]>;
      let first = await (async () => {
        try {
          if (phase === "implement" && resumeId) {
            checkDispatch();
            if (harness.rootThreadId !== undefined) harness.verifyPreparedPhaseModel(request);
            else await harness.prepareRootAndThread(request, { verifyPhaseModel: true });
            checkDispatch();
          }
          turn = harness.startTurn(request);
          events = turn.events[Symbol.asyncIterator]();
          return await events.next();
        } catch (error) {
          // A rejected thread/resume has started no model turn. The persisted rollout may
          // have disappeared or the provider may refuse it despite a successful preflight.
          if (!resumeId || !(error instanceof CodexResumeError)) throw error;
          if (this.phaseTransition.current?.pending || restoredPlanPhaseRequiresResume(ctx)) throw new PhaseSwitchUnverifiedError("malformed", {}, {});
          // A policy-held conversation never falls back: no lineage-break notice (no fresh admission
          // happened) and no thread/start. The runner re-holds the run for its owner.
          if (ctx.preserveConversation === true) throw new PolicyContinuationRejected("provider_resume_rejected");
          this.log.warn("codex provider rejected resumed thread; starting a fresh session", { run_id: ctx.runId });
          ctx.emit({ kind: "status", agent: "worker", payload: {
            text: "the earlier Codex session was rejected by the provider — continuing WITHOUT its earlier context, so some work may be repeated",
            event: "resume_lineage_break",
          } });
          const fallback = this.buildRunRequest(ctx, phase, prompt, undefined, turnAbort.signal, selection, repoInstructions, ownerCompletionRecheck);
          fallback.rootDispatch = dispatch;
          if (onRuntimeConfig) fallback.onRuntimeConfig = onRuntimeConfig;
          turn = harness.startTurn(fallback);
          events = turn.events[Symbol.asyncIterator]();
          return events.next();
        }
      })();
      let sawModelEvidence = false;
      for (; !first.done; first = await events.next()) {
        const event = first.value;
        if (evidencesModelProcessing(event)) processedEvents++;
        if (!sawModelEvidence && evidencesModelProcessing(event)) {
          sawModelEvidence = true;
          try {
            onFirstEvent?.();
          } catch (err) {
            this.log.warn("codex model-evidence handler threw", { run_id: ctx.runId, error: errMessage(err) });
          }
        }
        armIdle(); // events re-arm idle only while no callback is in flight
        const reduction = await reducer.accept(event);
        if (reduction.firstSessionId !== undefined) {
          try {
            ctx.onSessionId?.(reduction.firstSessionId);
          } catch (err) {
            this.log.warn("codex onSessionId handler threw", { run_id: ctx.runId, error: errMessage(err) });
          }
        }
        for (const em of reduction.messages) {
          if (event.kind === "frame" && event.origin.kind === "main" && em.kind === "text") {
            const t = em.payload["text"];
            if (typeof t === "string" && t) rootText = appendLeadTextTail(rootText, t);
          }
          ctx.emit(em);
        }
        if (reduction.progress) onProgress(reduction.progress);
        if (event.kind === "turn_finished") {
          sawTerminal = true;
          terminal = event.terminal;
          if (terminal.policyRefusal) await ctx.emit({ kind: "status", agent: "worker", payload: { ...terminal.policyRefusal } });
          if (terminal.outcome !== "success") {
            turn.requestStop("terminal");
            break;
          }
          // Resume this same iterator through the harness's pendingToolCalls settlement
          // and final projection drain. Cancel delegations while trip handlers stay live.
          effectsAbort.abort();
        }
      }
      if (terminal?.policyRefusal) {
        const pending = ctx.cancelRequested?.() ? REASON_CANCEL : this.pendingInterruption(ctx, pauseNow, wall);
        if (pending !== undefined) trip(pending);
      }
      // (a) FIRST-WINS trip.
      if (tripReason) throw this.tripError(tripReason, tripToken!, processedEvents, tripRetryClassification);
      // (c) a failed terminal is classified ONCE and materialized+thrown here.
      if (sawTerminal && terminal && terminal.outcome === "failed") {
        const thrown = terminal.failure
          ? terminal.failure.materialize(classifyLimitEvidence(terminal.limitEvidence ?? { explicitExhaustion: false }, Date.now()))
          : { original: new Error("codex run failed: unknown") };
        throw thrown.original;
      }
      // A child/advice admission failure cannot carry owner feedback to this
      // stack. Recheck the lead-owned source before accepting its candidate.
      // Ignore permit expiry here: it gates the next send, not completed work.
      sourceGuard?.();
      // (d) clean terminal / exhausted.
      const end: TurnStreamEnd = sawTerminal && terminal ? { kind: "terminal", terminal } : { kind: "exhausted" };
      result = reducer.finish(end).result;
      // The capture (not the emitted feed frames, which the batcher redacts) is scrubbed of the
      // claim secrets and the runtime-released Codex tokens before it leaves the turn. It wins
      // over any reducer-set finalText, so the only lead text a Codex turn returns is this
      // bounded, scrubbed tail.
      if (rootText) result.finalText = scrubLeadText(rootText);
    } catch (err) {
      // (a) again: a trip beats the raw aborted/protocol error the iterator threw.
      if (tripReason) throw this.tripError(tripReason, tripToken!, processedEvents, tripRetryClassification);
      throw err instanceof Error ? err : new Error(errMessage(err));
    } finally {
      effectsAbort.abort();
      unsubscribeCallbacks();
      if (idleTimer) clearTimeout(idleTimer);
      wallTimer?.cancel();
      admissionTimer?.cancel();
      if (!wall.exempt) wall.remainingMs -= Date.now() - wallArmedAt;
      if (ctx.signal) ctx.signal.removeEventListener("abort", onCancel);
      if (pauseNow.activeTurnTrip === trip) pauseNow.activeTurnTrip = undefined;
      if (vaultLock.activeTurnTrip === trip) vaultLock.activeTurnTrip = undefined;
    }
    // No await separates cleanup from this live-state check and notification entry.
    // The async notification owner must recheck its ownership before journaling.
    if (tripReason) throw this.tripError(tripReason, tripToken!, processedEvents, tripRetryClassification);
    if (sawTerminal && terminal?.outcome === "success" && processedEvents > 0 &&
        !ctx.cancelRequested?.() && !ctx.terminalLifecycleSignal?.aborted && !vaultLock.latched &&
        this.pendingInterruption(ctx, pauseNow, wall) === undefined &&
        registry.inFlightCallbackCountSince(callbackCursor) === 0) {
      await ctx.onModelTurnSettled?.(processedEvents);
    }
    return result;
  }

  /**
   * The reason a turn about to start (or a transient retry about to run) must trip on, or undefined.
   * Checked in the prelude's order: the run signal, an unconsumed pause-now generation, a spent wall.
   *
   * PRD #1497 M2 (Fix) / issue #1764: ctx.signal is a run-lifetime, once-only controller: the
   * first `now`/`wall` PauseNowSignal aborts it PERMANENTLY. Each driveCodexTurn gets a fresh
   * `turnAbort`, but a read of the already-fired shared signal would re-trip every restart after
   * the pause was handled without parking (a refused wall park, a declined owner park, a withdrawn
   * pause). Suppress the stale PauseNowSignal when its mode is gone (null), or when a PauseNowSignal
   * abort was already handled and the mode is not `wall` (the sticky `now` a declined park leaves
   * behind). A pending `wall` still trips, a genuine cancel/shutdown (reason is not a
   * PauseNowSignal) always trips, and a NEWER owner/wall pause arrives as a fresh generation, never
   * through this spent signal.
   */
  private captureSwitch(ctx: RunContext, state: CodexPauseNowState, error?: CredentialSwitchSignal) {
    return state.switchToken ??= {
      seq: state.switchSeq,
      signal: ctx.signal?.reason instanceof CredentialSwitchSignal ? ctx.signal : undefined,
      error: ctx.signal?.reason instanceof CredentialSwitchSignal ? ctx.signal.reason : error ?? new CredentialSwitchSignal(),
    };
  }

  private pendingInterruption(ctx: RunContext, pauseNow: CodexPauseNowState, wall: RunWall, checkRecovery = true): string | undefined {
    if (ctx.cancelRequested?.() || ctx.claimFenced?.() || ctx.terminalLifecycleSignal?.aborted) return REASON_CANCEL;
    if (ctx.signal?.aborted && !(ctx.signal.reason instanceof CredentialSwitchSignal &&
        pauseNow.handledSwitchSignals.has(ctx.signal))) {
      const mode = ctx.pauseModeRequested?.();
      const stalePause = ctx.signal.reason instanceof PauseNowSignal &&
        (mode == null || (pauseNow.sharedAbortHandled && mode !== "wall"));
      if (!stalePause) return reasonForSignal(ctx.signal);
    }
    if (pauseNow.switchSeq > pauseNow.handledSwitchSeq) return REASON_SWITCH;
    if (pauseNow.pending) return REASON_PAUSE;
    if (wall.exempt) {
      if (checkRecovery) wall.checkRevisionRecovery?.();
    } else if (wall.remainingMs <= 0) return REASON_WALL;
    return undefined;
  }

  /**
   * Issue #2099: the between-retries backoff sleeps in short slices. For charged turns the
   * remaining run wall caps the wait and each slice debits it. Backoff ends early on a ctx.signal
   * abort that fires DURING the wait, a sticky cancel, a pending pause-now generation, or a spent
   * wall on a charged turn. A
   * signal already aborted at entry (a stale pause the gate let through) does not end the wait.
   * The caller re-runs its interruption gate afterwards.
   */
  private async transientBackoff(ctx: RunContext, pauseNow: CodexPauseNowState, wall: RunWall, totalMs: number): Promise<void> {
    let aborted = false;
    const onAbort = (): void => { aborted = true; };
    const watch = ctx.signal !== undefined && !ctx.signal.aborted;
    if (watch) ctx.signal!.addEventListener("abort", onAbort, { once: true });
    try {
      let remaining = wall.exempt ? totalMs : Math.min(totalMs, Math.max(0, wall.remainingMs));
      while (remaining > 0) {
        if (aborted || ctx.cancelRequested?.() || pauseNow.pending || (!wall.exempt && wall.remainingMs <= 0)) return;
        const slice = Math.min(TRANSIENT_BACKOFF_SLICE_MS, remaining);
        const before = Date.now();
        await new Promise<void>((resolve) => setTimeout(resolve, slice));
        // A backward wall-clock step must never credit either budget.
        const elapsed = Math.max(0, Date.now() - before);
        if (!wall.exempt) wall.remainingMs -= elapsed;
        // Timers can wake before the requested slice in this clock's millisecond
        // resolution. Charge both counters the same elapsed time, or a wall-capped
        // wait can finish with wall budget left and start another provider turn.
        remaining -= elapsed;
      }
    } finally {
      if (watch) ctx.signal!.removeEventListener("abort", onAbort);
    }
  }

  private tripError(reason: string, pauseToken: PauseNowToken, processedEvents: number, retryClassification?: Readonly<CodexErrorClassification>): Error {
    if (reason === REASON_SWITCH) return new CredentialSwitchSignal();
    return new CodexTurnTripError(reason, pauseToken, processedEvents, retryClassification);
  }

  /**
   * PRD #1497 M2: drive ONE Codex turn, routing a WALL-CLOCK trip to the capture-first wall park.
   * The own wall timer's REASON_WALL and a `wall` PauseNowSignal (REASON_PAUSE with
   * getPauseMode()==='wall') route post-attempt to a completion hold first. Before an attempt,
   * or when that hold is refused, they route to ctx.parkForWall through the runner's
   * captureHoldContext path. Returns the turn's result, a completion hold, a `walled` sentinel so
   * phasePublish skips finalize, or `paused`. With proven cleanup, a REFUSED wall park (owner
   * extended) re-drives the turn on a recreated provider epoch (issue #1782: capture may have
   * reaped the root). Unproven cleanup throws before recreation. Idle trips hold after an attempt
   * and otherwise park eligible zero-evidence turns; other errors propagate unchanged.
   *
   * Issue #1764: an owner now/milestone pause that dropped the turn (REASON_PAUSE, mode not `wall`)
   * is honoured, never cancelled. In the implement phase it parks through ctx.parkForPause
   * (`paused` with `at`); a declined park re-drives after any required cleanup is proven.
   * In the plan phase it returns
   * `paused` at once and the plan loop throws a PauseNowSignal for the runner to park. A pause whose
   * mode was withdrawn (null) re-drives subject to the same cleanup guard. A pending cancel wins
   * over every pause. Each
   * handling path consumes only the interrupt generation it captured before its first await.
   */
  private async driveTurnWithWallPark(
    ctx: RunContext,
    harnessIn: CodexHarness,
    registryIn: ExecutionRegistry,
    reducer: RunTurnReducerImpl,
    phase: "plan" | "implement",
    prompt: string,
    resumeIdIn: string | undefined,
    idleMs: number,
    wall: RunWall,
    buildPhaseBrokerIn: (phase: "plan" | "implement", signal?: AbortSignal) => CodexCallbackBroker,
    selection: AgentSelection | undefined,
    repoInstructions: string | undefined,
    at: { completedCount: number; total?: number },
    scrubLeadText: (s: string) => string,
    beforeReapingSink: () => Promise<void>,
    pauseNow: CodexPauseNowState,
    recreateEpoch: () => Promise<ProviderEpoch>,
    completion?: { history: CompletionHistory; attempted: () => boolean },
    onProgress: (progress: MilestoneProgress) => void = forwardProgress(this.ownedProgressContext(ctx)),
    onFirstEvent?: () => void,
    idleOperation?: () => Promise<ReducedTurnResult>,
    beforeDispatch?: (prompt: string) => string,
    ownerCompletionRecheck = false,
    idleRecoveryEligible = false,
    humanRevision = false,
  ): Promise<
    | { kind: "turn"; result: ReducedTurnResult }
    | { kind: "walled" }
    | { kind: "held"; reason: string }
    | { kind: "paused"; at: { completedCount: number; total?: number } }
  > {
    // Issue #2099: transient-provider retries spent by THIS call; a wall-park re-drive does not reset it.
    let transientAttempts = 0;
    // Issue #1782: reassigned if proven cleanup permits recreation after a refused wall park.
    let harness = harnessIn;
    let registry = registryIn;
    let resumeId = resumeIdIn;
    let buildPhaseBroker = buildPhaseBrokerIn;
    const adoptFresh = async (): Promise<void> => {
      const fresh = await recreateEpoch();
      harness = fresh.harness;
      registry = fresh.registry;
      resumeId = fresh.harness.rootThreadId ?? fresh.resumeSessionId;
      buildPhaseBroker = fresh.buildPhaseBroker;
    };
    const continueSwitch = async (error: unknown): Promise<void> => {
      const token = this.captureSwitch(ctx, pauseNow, error instanceof CredentialSwitchSignal ? error : undefined);
      if (ctx.cancelRequested?.() || ctx.claimFenced?.() || ctx.terminalLifecycleSignal?.aborted ||
          (ctx.signal?.aborted && reasonForSignal(ctx.signal) === REASON_CANCEL)) throw new Error(REASON_CANCEL);
      if (!pauseNow.continueSwitch) throw token.error;
      const current = await pauseNow.continueSwitch(phase === "plan" ? "plan_turn" : "implement_turn");
      harness = current.harness;
      registry = current.registry;
      resumeId = current.harness.rootThreadId ?? current.resumeSessionId;
      buildPhaseBroker = current.buildPhaseBroker;
    };
    turnLoop: for (;;) {
      try {
        // Use consumable lifecycle state, not the sticky pause mode, before releasing again.
        const pending = this.pendingInterruption(ctx, pauseNow, wall);
        if (ctx.cancelRequested?.() || pending === REASON_CANCEL) throw new Error(REASON_CANCEL);
        if (pending === REASON_SWITCH) { this.captureSwitch(ctx, pauseNow); throw new CredentialSwitchSignal(); }
        if (this.captureMayHaveDrained?.()) {
          if (pending !== undefined) throw new CodexTurnTripError(pending, pauseNow.capture());
          if (pauseNow.vaultLock.latched) throw new CodexCredentialDeferredError();
          // An idle callback needs no provider; retain the saved generation until a model turn.
          if (!idleOperation) await adoptFresh();
        }
        this.assertCaptureAdmission();
        const result = idleOperation ? await idleOperation() : await this.driveCodexTurn(
          ctx, harness, registry, reducer, phase, prompt, resumeId, idleMs, wall, buildPhaseBroker, selection, repoInstructions, scrubLeadText, onProgress, pauseNow, onFirstEvent, beforeDispatch, ownerCompletionRecheck,
        );
        // PRD #1497 M2 (CodeRabbit !1504): honor a sticky owner cancel that RACED a REFUSED
        // wall-park re-drive in EVERY phase. The wall PauseNowSignal permanently spent the shared
        // signal, so a later cancel cannot abort the re-driven turn and survives only in this sticky
        // predicate. Check before returning the result to the plan, revision, or implement caller;
        // otherwise that caller can gate or complete the run and silently drop the cancel.
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
        // Issue #1789: a vault lock latched after this turn's trip was uninstalled is not checked here:
        // the next turn trips at its start and every boundary reconcile defers on the latch.
        return { kind: "turn", result };
      } catch (caught) {
        if (caught instanceof CredentialSwitchSignal || (caught instanceof CodexTurnTripError && caught.message === REASON_SWITCH)) {
          await continueSwitch(caught);
          continue turnLoop;
        }
        let err: unknown = caught instanceof PauseNowSignal
          ? new CodexTurnTripError(REASON_PAUSE, pauseNow.capture()) : caught;
        // Issue #1789: a vault-lock latch in force turns the turn's failure into a deferral. Cancel
        // (sticky, or a cancel/shutdown trip) always wins; a pause/wall/idle trip that fired FIRST
        // keeps its existing arm below; anything else (the vault trip, or the turn failing on the
        // refused refresh) defers with NO transient retry (a locked vault is not transient).
        if (pauseNow.vaultLock.latched) {
          const lockedMsg = err instanceof Error ? err.message : "";
          if (ctx.cancelRequested?.() || lockedMsg === REASON_CANCEL) throw new Error(REASON_CANCEL);
          if (lockedMsg !== REASON_PAUSE && lockedMsg !== REASON_WALL && lockedMsg !== REASON_IDLE) {
            throw new CodexCredentialDeferredError();
          }
        }
        if (caught instanceof LimitReachedError) {
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
          const reason = this.pendingInterruption(ctx, pauseNow, wall);
          if (reason !== undefined) err = new CodexTurnTripError(reason, pauseNow.capture());
          else if (ctx.waitForEvalLimit && !idleOperation) {
            await ctx.waitForEvalLimit(caught);
            resumeId = harness.rootThreadId ?? resumeId;
            continue turnLoop;
          }
        }
        // Issue #2099: a transient PROVIDER failure (closed classification, never message text) is
        // retried in the same thread, a bounded number of times, then escalates as
        // TransientRecoveryError (the runner's recovery_wait park). An interruption (cancel, pause,
        // spent wall) is checked before EVERY retry decision, before exhaustion and after each
        // backoff: it replaces the error and takes the existing arms below, never a provider turn
        // started only to notice it and never TransientRecoveryError.
        if (caught instanceof CodexTurnFailedError && isCodexTransientClassification(caught.classification, isTransientStatus)) {
          const interrupted = (): Error | undefined => {
            if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
            const reason = this.pendingInterruption(ctx, pauseNow, wall);
            return reason === undefined ? undefined : new CodexTurnTripError(reason, pauseNow.capture());
          };
          const max = this.deps.transientRetryMax ?? TRANSIENT_RETRY_MAX;
          const stop = interrupted();
          if (stop) err = stop;
          else if (transientAttempts < max) {
            transientAttempts++;
            ctx.emit({ kind: "status", agent: "worker", payload: {
              text: `the provider returned a transient error (${formatCodexClassification(caught.classification!)}); retrying (${transientAttempts}/${max})…`,
            } });
            await this.transientBackoff(ctx, pauseNow, wall, (this.deps.transientBackoffBaseMs ?? TRANSIENT_BACKOFF_BASE_MS) * transientAttempts);
            const stopAfter = interrupted();
            if (!stopAfter) continue;
            err = stopAfter;
          } else {
            throw new TransientRecoveryError(
              `provider transient error persisted after bounded in-process retries: ${caught.message}`,
              { providerOrigin: true },
            );
          }
        }
        // Human revision silence stays inside its negotiated driver. Synthetic
        // trips and unknown evidence retain the terminal idle contract.
        const measuredIdle = !idleOperation && err instanceof CodexTurnTripError &&
          err.message === REASON_IDLE && err.processedEvents !== undefined;
        const idleStallKind = measuredIdle && (idleRecoveryEligible || humanRevision) && err instanceof CodexTurnTripError
          ? err.processedEvents === 0 ? "zero_evidence"
            : idleRecoveryEligible && !humanRevision && ctx.codexIdleStallRecovery && err.processedEvents! > 0
              ? "productive" : undefined
          : undefined;
        let recoveryCheckedAt = Date.now();
        const recoveryInterruption = (): CodexTurnTripError | undefined => {
          // The turn disarmed its wall timer. Charge only this candidate's post-idle
          // capture/hold waits so a budget spent there still takes the wall route.
          const now = Date.now();
          if (!wall.exempt) wall.remainingMs -= Math.max(0, now - recoveryCheckedAt);
          recoveryCheckedAt = now;
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
          const reason = this.pendingInterruption(ctx, pauseNow, wall);
          return reason === undefined ? undefined : new CodexTurnTripError(reason, pauseNow.capture());
        };
        if (idleStallKind) err = recoveryInterruption() ?? err;
        // At most one idle capture and one declined hold; each new interruption leaves
        // the idle arm and follows the existing pause/wall route with its own snapshot.
        routeTrip: for (;;) {
          if (err instanceof CodexTurnTripError && err.message === REASON_SWITCH) {
            await continueSwitch(err);
            continue turnLoop;
          }
          const msg = err instanceof Error ? err.message : "";
          // Issue #1764: the interrupt generation this path handles, captured before any await; a
          // newer `now`/`wall` that lands during an await below stays pending for the re-drive.
          // A REASON_PAUSE trip is snapshotted here, not at the trip: steering aborts the shared
          // signal BEFORE it fires the same pause's interrupt, so a trip-time snapshot would miss
          // that pause's own generation. Any other trip (the own wall timer) uses the snapshot taken
          // when it fired, so an owner `now` that landed after it is never consumed by its park.
          const pauseToken = msg !== REASON_PAUSE && err instanceof CodexTurnTripError
            ? err.pauseToken
            : pauseNow.capture();
          const mode = ctx.pauseModeRequested?.();
          // A pending cancel wins over a pause of either kind.
          if (msg === REASON_PAUSE && ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
          if (msg === REASON_PAUSE && mode == null) {
            // Issue #1764: the pause was withdrawn (pause_cancel) before it was handled: never park,
            // never cancel. Preserve the interrupted thread and replace its epoch before reuse.
            await beforeReapingSink();
            pauseNow.consume(pauseToken);
            continue turnLoop;
          }
          if (msg === REASON_PAUSE && mode !== "wall") {
            // Issue #1764: an owner now/milestone pause dropped the live turn. The plan phase has no
            // in-executor park: the plan loop hands it to the runner as a PauseNowSignal.
            if (phase === "plan") {
              await beforeReapingSink();
              return { kind: "paused", at };
            }
            // The runner can capture before deciding the pause; requestPause persists first.
            if (await this.requestPause(ctx, at, beforeReapingSink)) return { kind: "paused", at };
            // A declined pause re-enters the loop; captured-epoch recreation requires proven cleanup.
            pauseNow.consume(pauseToken);
            if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
            continue turnLoop;
          }
          const wallTrip = msg === REASON_WALL || msg === REASON_PAUSE;
          if (ctx.completionInterlock && (wallTrip ? completion?.attempted() || completion?.history.priorAttempt : completion?.attempted()) && (wallTrip || msg === REASON_IDLE)) {
            const reason = wallTrip ? REASON_WALL : REASON_IDLE;
            // Issue #1764: the hold's capture reaps the live provider root; persist first.
            if (ctx.enterCompletionHold) await beforeReapingSink();
            const held = await routeCompletionHold(ctx, reason, true, wallTrip ? { allowDegradedCapture: true } : undefined);
            if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
            if (held) return { kind: "held", reason };
            if (wallTrip) return { kind: "walled" };
          }
          if (idleStallKind && msg === REASON_IDLE) {
            const interrupted = recoveryInterruption();
            if (interrupted) { err = interrupted; continue routeTrip; }
            if (!pauseNow.vaultLock.latched) {
              await beforeReapingSink();
              const afterCapture = recoveryInterruption();
              if (afterCapture) { err = afterCapture; continue routeTrip; }
              if (!pauseNow.vaultLock.latched) {
                if (idleStallKind === "zero_evidence" && caught instanceof CodexTurnTripError &&
                    isCodexTransientClassification(caught.retryClassification, isTransientStatus)) {
                  throw new TransientRecoveryError("silence after a provider-reported rate limit or transport retry", {
                    providerOrigin: true, idleStallKind: "zero_evidence", originalIdle: caught,
                  });
                }
                throw new TransientRecoveryError(idleStallKind === "productive"
                  ? "model output stalled within the idle timeout"
                  : "provider sent no model output within the idle timeout", {
                  ...(humanRevision || ctx.codexIdleStallRecovery ? { idleStallKind } : {}),
                  originalIdle: caught instanceof Error ? caught : undefined,
                });
              }
            }
          }
          // Not a wall trip: legacy propagation.
          if (!wallTrip) throw err;
          const outcome = await this.parkAtWall(ctx, at, beforeReapingSink, pauseNow, pauseToken, wall, completion);
          if (outcome === "held") return { kind: "held", reason: REASON_WALL };
          if (outcome === "parked") return { kind: "walled" };
          if (outcome === "refused") {
            // The owner extended: re-drive the turn. It skips reportIteration, so re-arm the run-wide
            // wall from the refusal's own budget first, or the re-drive would trip at once.
            // Issue #1789: a vault lock latched before or during the refused park defers now
            // (cancel first): recreating the epoch would release a new credential for a turn the
            // latch drops at its start anyway.
            if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
            if (pauseNow.vaultLock.latched) throw new CodexCredentialDeferredError();
            // A newer pause is handled before releasing credentials for the replacement epoch.
            if (this.pendingInterruption(ctx, pauseNow, wall) === REASON_PAUSE) continue turnLoop;
            // Issue #1782: the refused capture may have reaped the provider root (closing the
            // registry for good); the re-drive requires recreation after proven cleanup.
            if (!idleOperation) await adoptFresh();
            if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
            continue turnLoop;
          }
          throw err; // "unwired": no seam wired (stub/test) — legacy propagation of the wall trip
        }
      }
    }
  }

  /**
   * PRD #1497 M2: request the capture-first wall park through ctx.parkForWall and classify its
   * outcome. Shared by the in-turn wall trip ({@link driveTurnWithWallPark}) and the loop-top pending
   * `wall` pause (issue #1764). Returns "parked" for a durable or undeliverable park (D17),
   * "refused" when the owner extended (the sticky wall mode is cleared and `pauseToken`'s interrupt
   * generation consumed; the caller continues), or "unwired" when no seam is wired. Throws
   * REASON_CANCEL for a cancelled park and for a sticky cancel that raced a refused park.
   */
  private async parkAtWall(
    ctx: RunContext,
    at: { completedCount: number; total?: number },
    beforeReapingSink: () => Promise<void>,
    pauseNow: CodexPauseNowState,
    pauseToken: PauseNowToken,
    wall: RunWall,
    completion?: { history: CompletionHistory; attempted: () => boolean },
  ): Promise<"parked" | "held" | "refused" | "unwired"> {
    if (!ctx.parkForWall) return "unwired";
    // Issue #1764: the wall park's capture reaps the live provider root, so persist its session
    // first (the run's finally will not re-persist a possibly-deleted home).
    await beforeReapingSink();
    const outcome: WallParkOutcome = await ctx.parkForWall(at);
    if (outcome === "parked" || outcome === "undeliverable") return "parked";
    if (outcome === "cancelled") throw new Error(REASON_CANCEL);
    if (outcome === "refused") {
      // PRD #1497 M2 (cross-harness parity): honor a sticky owner cancel that RACED the refused wall
      // park BEFORE re-driving the turn. A `wall` PauseNowSignal aborted the SHARED, once-only
      // ctx.signal permanently; a `cancel` that arrives during parkForWall's round-trip therefore
      // finds the signal already aborted, so route('cancel')'s abort() is a no-op and it only sets the
      // sticky `cancelled` flag (steering). Without this re-check the refused re-drive's stale-pause
      // suppression (driveCodexTurn) would CONTINUE the turn and the sticky cancel would be silently
      // dropped — the run completing instead of cancelling. Mirror the SDK executor's loop-top
      // ctx.cancelRequested re-check (sdk-executor.ts, the "cancel after a declined park" case): a
      // pending cancel wins over the extend and throws the terminal Codex cancel reason. An extend-only
      // refusal (no cancel pending ⇒ ctx.cancelRequested?.() is falsy/undefined) still continues,
      // preserving the c4c4c1f6 refused-restart fix and never over-cancelling.
      if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
      const refresh = ctx.takeWallParkRefresh?.();
      completion?.history.observe(refresh?.completionAttempts);
      if (ctx.completionInterlock && (completion?.attempted() || completion?.history.priorAttempt)) {
        const held = await routeCompletionHold(ctx, REASON_WALL, true, { allowDegradedCapture: true });
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCEL);
        return held ? "held" : "parked";
      }
      refreshWallAfterRefusal(wall, refresh, this.deps.redriveAllowanceMs ?? REDRIVE_RACE_ALLOWANCE_MS);
      // Issue #1764: clear the wall mode and consume the handled wall generation together, so it
      // can never trip the re-driven turn with a null mode. A newer owner `now` that landed during
      // the park keeps its mode (clearWallMode clears only `wall`) and its pending generation.
      ctx.clearWallMode?.();
      pauseNow.consume(pauseToken);
      return "refused";
    }
    return "unwired";
  }

  /**
   * Issue #1764 (PRD #1190 M2 parity with sdk-executor's requestPause): acknowledge an owner pause
   * on the feed, then delegate the park to the runner's ctx.parkForPause (checkpoint-first; it
   * reports `paused` only once the checkpoint lands). Returns true once parked; false when the park
   * did not take or no seam is wired, in which case the loop continues the run.
   */
  private async requestPause(
    ctx: RunContext,
    at: { completedCount: number; total?: number },
    beforeReapingSink: () => Promise<void>,
  ): Promise<boolean> {
    ctx.emit({
      kind: "steer_ack",
      agent: "worker",
      payload: {
        text:
          at.total !== undefined
            ? `honoring your pause request after ${at.completedCount}/${at.total} milestone(s)`
            : "honoring your pause request",
        directive: "pause",
        completed: at.completedCount,
        ...(at.total !== undefined ? { total: at.total } : {}),
      },
    });
    if (ctx.parkForPause) await beforeReapingSink();
    return (await ctx.parkForPause?.(at)) ?? false;
  }

  // ─── the initial credential release + per-sink auth-mode reconcile closure ────
  /**
   * Release the currently-committed access token (both auth modes) for a fresh provider root —
   * called once PER EPOCH (every provider-root start/resume freshly releases the committed
   * credential). Fails CLOSED (throws) on any release error — a capability/ownership loss must
   * reject the run, never degrade to an un-credentialed root. The freshly-released token is
   * registered with the redactor (via `registerToken`) before it is used to seed the app-server
   * login credential. For subscription the minimum-generation floor is the SHARED committed cell
   * (a during-run refresh may have advanced it past the binding's initial generation), falling back
   * to the binding's generation when the cell is unset. `signal` is the run's lifecycle signal
   * (issue #1764), not ctx.signal: a PauseNowSignal spends ctx.signal for the rest of the run, and a
   * declined/refused pause can need a fresh epoch after proven cleanup.
   */
  private async releaseInitialCredential(
    ctx: RunContext,
    binding: CodexBinding,
    registerToken: (token: string) => void,
    committed: CodexCommittedGenerationCell,
    signal: AbortSignal,
    revision: number,
    assertCurrent: () => void,
  ): Promise<string> {
    const expected = binding.authMode === "subscription"
      ? {
          authMode: "subscription" as const,
          chatgptAccountId: binding.chatgptAccountId,
          minimumGeneration: committed.value ?? binding.generation,
        }
      : { authMode: "api_key" as const };
    const attempts = Math.max(1, Math.floor(this.deps.initialCredentialAttempts ?? 6));
    const baseDelay = Math.max(0, this.deps.initialCredentialBaseDelayMs ?? 2000);
    const checkAbort = (checkRecovery = true): void => {
      assertCurrent();
      this.assertCaptureAdmission(revision);
      this.epochAdmission?.(checkRecovery);
      if (signal.aborted) throw new CodexRequestFailure("parent_abort");
    };
    // One epoch owns this bounded sequence; a refusal stops it immediately.
    for (let attempt = 1; attempt <= attempts; attempt++) {
      await this.epochSourceAdmission?.();
      checkAbort();
      assertResidueQuarantineOpen("provider_turn");
      try {
        const released = await this.opts.client.releaseCodex(
          ctx.runId, { capability: binding.capability }, expected, signal,
        );
        checkAbort();
        registerToken(released.access_token); // BEFORE any use
        return released.access_token;
      } catch (err) {
        checkAbort(false); // Cancellation and fences precede release refusal classification.
        if (codexDeferralReason(err) === "vault_locked") throw new CodexInitialVaultLockedError();
        this.epochAdmission?.();
        const retryable = err instanceof CodexRequestFailure
          ? err.kind === "transport" || err.kind === "http_timeout"
          : err instanceof RequestError && isTransientStatus(err.status);
        if (!retryable) throw err;
        this.log.warn("Codex initial credential release unavailable", { attempt, attempts,
          kind: err instanceof CodexRequestFailure ? err.kind : "http_transient" });
        if (attempt === attempts) throw new CodexInitialCredentialUnavailableError();
      }
      const delay = Math.min(8000, baseDelay * 2 ** (attempt - 1));
      await new Promise<void>((resolve, reject) => {
        const onAbort = (): void => {
          clearTimeout(timer);
          signal.removeEventListener("abort", onAbort);
          reject(new CodexRequestFailure("parent_abort"));
        };
        const timer = setTimeout(() => {
          signal.removeEventListener("abort", onAbort);
          resolve();
        }, delay);
        signal.addEventListener("abort", onAbort, { once: true });
        if (signal.aborted) onAbort();
      });
      checkAbort();
    }
    throw new CodexInitialCredentialUnavailableError();
  }

  // ─── the child-turn demux seam (part C) ───────────────────────────────────────
  private startChildTurn(
    harness: CodexHarness,
    provider: CodexProviderConfig,
    binding: CodexExecutionAuthority,
    workspace: string,
    spec: StartChildTurnSpec,
    interruptDeadlineMs: number,
    ctx: RunContext,
  ): Promise<ChildThreadController> {
    return (async (): Promise<ChildThreadController> => {
      // Preparation may construct B's broker before ordinary work is admitted.
      this.assertSwitchAdmission();
      // Resolve internal role selections against THIS epoch's immutable authority, never
      // the owner's current provider source. Internal models without a slot use default.
      const childSlot = binding.authMode === "provider"
        ? resolveCodexProviderModelSlot(spec.model, binding.providerBinding.model_map) : undefined;
      const entry = binding.authMode === "provider" ? binding.providerBinding.model_map[childSlot!] : undefined;
      const childModel = entry?.model ?? spec.model ?? provider.model;
      // Start a CHILD thread on the SAME app-server transport as the root (same untrusted
      // project / doc-max-0 config, never a hook-trust bypass).
      const threadRes = await harness.requestOnTransport<{ thread?: { id?: string } }>(
        "thread/start",
        {
          model: childModel,
          modelProvider: provider.name,
          cwd: workspace,
          approvalPolicy: "never",
          ephemeral: true,
          environments: [],
          dynamicTools: buildCodexDynamicTools(spec.grants),
          config: {
            project_doc_max_bytes: 0,
            projects: { [workspace]: { trust_level: "untrusted" } },
            ...(entry?.context_window !== undefined ? { model_context_window: entry.context_window } : {}),
          },
          developerInstructions: spec.systemPrompt,
        },
        { signal: spec.signal },
      );
      const childThreadId = threadRes?.thread?.id;
      if (typeof childThreadId !== "string" || childThreadId.length === 0) {
        throw new Error("codex child thread/start returned no thread id");
      }
      // Charge child usage to the same mapped model sent to thread/start and turn/start.
      harness.recordChildThreadModel(childThreadId, childModel);
      // Register the sink BEFORE turn/start so no child turn frame is missed by the demux.
      const sink = new ChildFrameQueue();
      harness.registerChildSink(childThreadId, sink);
      let childTurnId: string;
      let admissionAttempt: ReturnType<CodexHarness["beginAdmissionAttempt"]>;
      try {
        const turnParams: Record<string, unknown> = {
          threadId: childThreadId,
          environments: [],
          input: [{ type: "text", text: spec.taskInput }],
        };
        if (binding.authMode === "provider" || spec.model !== undefined) turnParams.model = childModel;
        // Issue #5115: the child's own role slot decides its effort: `off` sends none (a child thread carries no
        // sticky effort from the root, so omitting is enough) and a level replaces a request that is uzi's built-in
        // default (a role with no template pin of its own, on a built-in run request); a pinned effort stands.
        const childDecision = providerEntryEffortDecision(
          binding.authMode === "provider" ? codexSlotEffortEntry(binding.providerBinding.model_map, childSlot!) : undefined,
          spec.effort, spec.effortBuiltin === true);
        if (childDecision.effort !== undefined) turnParams.effort = childDecision.effort;
        const childNotice = childDecision.notice;
        const revision = this.captureRevision;
        const check = (): void => {
          spec.signal?.throwIfAborted();
          if (ctx.cancelRequested?.() || ctx.claimFenced?.() || ctx.terminalLifecycleSignal?.aborted)
            throw new CodexRequestFailure("parent_abort");
          this.assertSwitchAdmission();
          this.assertCaptureAdmission(revision);
          assertResidueQuarantineOpen("provider_turn");
        };
        let permit: (() => boolean | void) | undefined;
        const waiting = new AbortController();
        this.rootAdmissionWaits.add(waiting);
        try {
          do {
            permit = await ctx.prepareCodexRootDispatch?.(AbortSignal.any([waiting.signal, ...(spec.signal ? [spec.signal] : [])]), check, "child");
            check();
          } while (permit?.() === false);
        } finally { this.rootAdmissionWaits.delete(waiting); }
        admissionAttempt = harness.beginAdmissionAttempt(childThreadId);
        const turnRes = await harness.requestOnTransport<{ turn?: { id?: string } }>("turn/start", turnParams, { signal: spec.signal });
        const id = turnRes?.turn?.id;
        if (typeof id !== "string" || id.length === 0) throw new Error("codex child turn/start returned no turn id");
        childTurnId = id;
        admissionAttempt?.bind(id);
        // Issue #5115: told once the child's turn was accepted; the run's shared notifier dedups per model.
        if (childNotice) this.providerEffortNotifier(ctx)(childNotice);
      } catch (err) {
        harness.unregisterChildSink(childThreadId);
        sink.end();
        throw err;
      }
      // Issue #1583: bind the started child to its parent delegation callback, which emits the
      // lead dispatch frame. Only AFTER turn/start succeeded, so a failed child start projects no
      // dispatch (and hence no completion). The role is the broker-ADMITTED one, never the args.
      harness.bindChildDispatch(childThreadId, spec.parent, spec.role);
      return {
        threadId: childThreadId,
        turnId: childTurnId,
        notifications: async function* () {
          for await (const note of sink.iterator()) {
            admissionAttempt?.observe(note);
            yield note;
          }
        },
        project: (items) => harness.emitChildFrame(childThreadId, items),
        respond: (requestId, reply) => harness.respondOnTransport(requestId, reply),
        // Issue #1864: the delegation interrupts only AFTER spec.signal aborted, and the transport
        // rejects a request whose signal is already aborted, so the interrupt carries no signal and
        // is bounded by the transport's own short deadline instead (childInterruptDeadlineMs).
        interrupt: async (): Promise<void> => {
          await harness
            .interruptOnTransport(
              { threadId: childThreadId, turnId: childTurnId },
              { deadlineMs: interruptDeadlineMs },
            )
            .catch(() => undefined);
        },
        close: async (): Promise<void> => {
          harness.unregisterChildSink(childThreadId);
          sink.end();
        },
      };
    })();
  }

  // ─── request + prompt construction ────────────────────────────────────────────
  /** The effective per-child turn deadline: the one value the delegation runner, the lead prompt
   *  and the child request all use. */
  private childTurnDeadlineMs(): number {
    return resolveChildTurnDeadlineMs(this.deps.childTurnDeadlineMs);
  }

  /** Issue #5115: one provider-effort notice sink per claim: the runner's (shared with the Now pass and the
   *  PR-description pass), else one of this executor's own per context for a stub or test run. A model is told
   *  once per claim between the lead phases, the children and the summary passes (a resumed run, which gets a
   *  new claim, announces again). */
  private providerEffortNotifier(ctx: RunContext): (notice: ProviderEffortNotice | undefined) => void {
    if (ctx.providerEffortNotice) return ctx.providerEffortNotice;
    let notify = this.providerEffortNotifiers.get(ctx);
    if (notify === undefined) {
      notify = providerEffortNoticeOnce((text) => ctx.emit({ kind: "status", agent: "worker", payload: { text } }));
      this.providerEffortNotifiers.set(ctx, notify);
    }
    return notify;
  }

  /** PRD #3244: the lead's requested model/effort for a phase, from the one worker resolver. Pure in
   *  (ctx.config, owner roster, provider model), so the request built per turn and the row reported at the phase
   *  entry cannot differ. */
  private leadRequestFor(ctx: RunContext, phase: "plan" | "implement"): LeadRequest {
    return resolveLeadRequest({
      harness: "codex",
      phase,
      config: ctx.config,
      templateModel: selectLeadTemplate(ctx.agents ?? [])?.model ?? undefined,
      providerDefaultModel: this.opts.provider.model,
    });
  }

  /** The provider map slot a phase's lead model resolves to on a provider-bound run (undefined for a vendor
   *  run). Only a model whose source is `run_override` or `schedule_pin` is an explicit owner choice and
   *  must have its own map key; every uzi-selected model (the owner's planning default, user default,
   *  template, built-in) uses its own key when the map has one and the `default` slot otherwise. The source
   *  is the one the phase's request carries, so a planning model is judged by its own source. */
  private providerSlotFor(ctx: RunContext, phase: "plan" | "implement", request = this.leadRequestFor(ctx, phase)): keyof ClaimCodexProviderBinding["model_map"] | undefined {
    const binding = this.opts.binding;
    if (binding.authMode !== "provider") return undefined;
    return resolveCodexProviderModelSlot(request.model, binding.providerBinding.model_map,
      request.modelSource === "run_override" || request.modelSource === "schedule_pin");
  }

  /** The lead request as reported to the lead-config row. A provider run reports the mapped gateway
   *  model it actually sends and observes, never the logical vendor name; effort and sources pass through. */
  private reportedLeadRequestFor(ctx: RunContext, phase: "plan" | "implement"): LeadRequest {
    const request = this.leadRequestFor(ctx, phase);
    const binding = this.opts.binding;
    if (binding.authMode !== "provider") return request;
    return { ...request, model: binding.providerBinding.model_map[this.providerSlotFor(ctx, phase, request)!]!.model };
  }

  private buildRunRequest(
    ctx: RunContext,
    phase: "plan" | "implement",
    prompt: string,
    resumeId: string | undefined,
    signal: AbortSignal,
    selection: AgentSelection | undefined,
    repoInstructions?: string,
    ownerCompletionRecheck = false,
  ): RunTurnRequest {
    const leadBody = selectLeadTemplate(ctx.agents ?? [])?.prompt_body;
    const agents: Record<string, HarnessAgent> = {};
    let repoSourced = false;
    if (phase === "plan") {
      const planSelection = planTemplateSelection(ctx);
      if (planSelection) {
        repoSourced = true;
        const repoSkills = (ctx.skills ?? []).map((s) => s.name);
        for (const t of implementTemplates(ctx, planSelection)) agents[t.name] = toHarnessAgent(t, repoSkills);
        prompt += `\n\n${REPO_SUBAGENT_UNTRUSTED_APPEND}\n\n${REPO_SUBAGENT_PLANNING_APPEND}`;
      } else {
        for (const t of ownSubagentTemplates(ctx.agents ?? [])) {
          agents[t.name] = toHarnessAgent(t);
        }
      }
    } else {
      if (!selection) throw new TrustedExecutionRefusal("codex implement request built without a resolved agent selection");
      repoSourced = selection.source === "repo";
      // The root body always comes from the selected owner lead. Every repo template,
      // including lead-shaped names, stays a subagent (selectSubagentTemplates).
      const repoSkills = repoSourced ? (ctx.skills ?? []).map((s) => s.name) : undefined;
      for (const t of implementTemplates(ctx, selection)) agents[t.name] = toHarnessAgent(t, repoSkills);
      // Every implement request, including replacement and continuation prompts,
      // carries the repo roster's untrusted-content passage. The resumed thread's
      // developer instructions alone are not enough. Both phases get the roster below.
      if (repoSourced) prompt += `\n\n${REPO_SUBAGENT_UNTRUSTED_APPEND}`;
      // Issue #3272: replacement prompts bypass implementPrompt, and a rejected resume starts a
      // fresh thread with only this request. Attach the owner plan to implement dispatches except
      // #3089's neutral owner-completion recheck, whose revised scope supersedes the old plan.
      // The seeded system-prompt variant still applies to that recheck.
      if (!ownerCompletionRecheck && isSeededOwnerPlan(ctx)) {
        prompt = [
          SEEDED_PLAN_RULES,
          "",
          "The plan to implement is below, between the <plan> and </plan> tags. It is the plan this run's owner supplied. Carry it out:",
          "<plan>",
          ctx.approvedPlan!.trim(),
          "</plan>",
          "",
          prompt,
        ].join("\n");
      }
    }
    prompt = [prompt, "", delegatesLine(Object.keys(agents), codexSubagentWriteCapabilities(agents)),
      ...(phase === "plan" && Object.keys(agents).length > 0 ? ["These annotations describe implementation capabilities. All planning dispatches are read-only."] : []),
    ].join("\n");
    if (ctx.config?.override_subagent_model) {
      for (const agent of Object.values(agents)) agent.model = undefined;
    }
    const systemPrompt = buildLeadSystemPrompt(leadBody, {
      kind: ctx.kind,
      harness: "codex",
      repoInstructions,
      repoSourced,
      planning: phase === "plan",
      // Issue #3272: only an implement-phase request of an owner-supplied plan gets the seeded variant.
      seeded: phase === "implement" && isSeededOwnerPlan(ctx),
      codexChildTurnBudgetMs: this.childTurnDeadlineMs(),
    }).append;
    const leadSkills = (ctx.skills ?? []).map((s) => s.name);
    // PRD #3244: the model and effort sent below are the same LeadRequest the lead-config row reports.
    const leadRequest = this.leadRequestFor(ctx, phase);
    const effort = leadRequest.effort;
    const shippedModel = phase === "plan" && ctx.config?.plan_phase?.model
      ? ctx.config.plan_phase.model : ctx.config?.default_model;
    if (parkRunEnabled(ctx, phase)) prompt += "\n\n" + PARK_RUN_CONTINUATION;
    // Lead wiring must carry this worker-owned access into root-thread registration and the broker.
    // Presence is consent: runner only supplies the gate/hooks for strictly opted-in publishing runs.
    const runEnvAppend = buildRunEnvBlock(ctx.injectedRunEnv);
    const request: RunTurnRequest = {
      semanticPlanning: ctx.semanticPlanning,
      ciEvidencePrepared: !!ctx.ciEvidence,
      prompt: prompt + ciEvidencePrompt(ctx.ciEvidence),
      systemPrompt,
      childTurnBudgetMs: this.childTurnDeadlineMs(),
      ...(runEnvAppend ? { runEnvAppend } : {}),
      phase,
      ownerDecisionRequested: ctx.completionInterlock === true && resolveRunKind(ctx.kind) === "issue" && !ctx.interactive,
      redactText: ctx.redactText,
      parkRunSupported: ctx.parkRunSupported,
      // Phase-independent: the root vocabulary is registered once at thread/start and survives
      // the approval thread/resume; the broker gates the phase.
      nonInteractiveIssue: (ctx.kind ?? "issue") === "issue" && !ctx.interactive,
      ...(codeCrossCheckAccess(ctx) ? { codeCrossCheck: codeCrossCheckAccess(ctx) } : {}),
      agents,
      leadSkills,
      signal,
      // Honor the SERVER-RESOLVED per-run/schedule model (owner default or PRD #300 schedule
      // freeze) that the api already harness-validated against the closed Codex set and shipped on
      // the claim; otherwise use the selected valid owner pin, then the provider default. render.ts's
      // resolveModel re-validates request.model downstream and codex-harness.ts's
      // `rendered.lead.model ?? this.provider.model` supplies the same default for an out-of-set value.
      model: this.opts.binding.authMode === "provider"
        ? this.opts.binding.providerBinding.model_map[this.providerSlotFor(ctx, phase, leadRequest)!]!.model
        : leadRequest.model!,
      // PRD #1551 (D4/D5): mark the ROOT model's provenance ONLY when it came from the
      // server-shipped phase/default model (present and non-empty). This is the sole
      // source render.ts's resolveModel lets carry a validated CUSTOM (non-curated) ID
      // through unchanged; a malformed worker default then fails the run loudly rather
      // than silently substituting gpt-6-astra. The provider fallback above carries no
      // provenance, so it stays closed to the curated set exactly as before.
      ...(this.opts.binding.authMode === "provider" || (typeof shippedModel === "string" && shippedModel.length > 0)
        ? { modelSource: "worker_default" as const }
        : {}),
      ...(resumeId !== undefined ? { resumeSessionId: resumeId } : {}),
      // Every root lead request of a policy-held claim (epoch recreation, plan to implement, adoption of
      // a fresh epoch, the rejected-resume retry) carries it, so the harness's one fresh-thread branch
      // can refuse. Side passes never use this builder.
      ...(ctx.preserveConversation === true ? { preserveConversation: true } : {}),
      ...(ctx.preserveConversation === true && ctx.policyFreshAllowance !== undefined ? { policyFreshAllowance: ctx.policyFreshAllowance } : {}),
      ...(effort !== undefined ? { effort } : {}),
      // Issue #5115: whether `effort` (or its absence) is uzi's own built-in default, from the claim's `*_builtin`
      // flags only; the lead's turn, a role with no pin of its own and the phase transition read it. The notice goes
      // to the run's one shared sink.
      ...(leadEffortIsBuiltin(ctx.config, phase) ? { effortBuiltin: true } : {}),
      onProviderEffortNotice: this.providerEffortNotifier(ctx),
    };
    return request;
  }

  /** The phase-appropriate prompt for a run-plan build. buildCodexRunPlan reads only the
   *  request's grants/roles from this (the broker never consults the prompt text), so this
   *  only keeps the constructed run plan phase-consistent for clarity. */
  private phasePrompt(ctx: RunContext, phase: "plan" | "implement"): string {
    return phase === "plan" ? this.planPrompt(ctx) : this.implementPrompt(ctx);
  }

  /** Issue #1866 M2: `facts` appends the run-start environment facts block (empty ⇒ unchanged). */
  private planPrompt(ctx: RunContext, facts?: EnvFacts): string {
    const prompt = this.planPromptBody(ctx, facts);
    const dockerResume = dockerScratchResumeNote(ctx.dockerScratchResume);
    return dockerResume ? `${prompt}\n\n${dockerResume}` : prompt;
  }

  /** The kind-specific plan prompt, before the Docker scratch resume note planPrompt appends to every kind. */
  private planPromptBody(ctx: RunContext, facts?: EnvFacts): string {
    if (ctx.kind === "self_improve") {
      // Issue #5268: a self_improve lead plans from the same self-improvement prompt the Claude lead gets
      // (the "pick ONE improvement" directive, the standing rules, the fenced backlog), never the generic
      // issue prompt: ctx.issueDescription is the untrusted recommendations backlog, not an issue body. The
      // subagent roster is not part of this prompt: buildRunRequest appends the roster line itself.
      return buildCodexSelfImprovePlanPrompt({
        branch: ctx.branch,
        recommendations: ctx.issueDescription,
        memory: ctx.memory,
        inflightTargets: ctx.inflightTargets,
        openSelfImproveMRs: ctx.openSelfImproveMRs,
        selfImproveDogfood: ctx.selfImproveDogfood,
        priorWork: ctx.priorWork,
        interruptedSnapshot: ctx.interruptedSnapshot,
        baseCommit: ctx.baseCommit,
        defaultBranchCommit: ctx.defaultBranchCommit,
        publishedTip: ctx.publishedTip,
        autoApprove: ctx.autoApprove,
        runEnv: ctx.injectedRunEnv,
        environmentFacts: facts,
        reviewComments: ctx.reviewComments,
      });
    }
    if (ctx.kind === "ci_fix" && ctx.pipeline != null) {
      // Issue #5276: a ci_fix lead plans from the same CI-fix prompt the Claude lead gets (both verdict
      // markers, the diagnosis instructions, the job logs inside their nonce'd untrusted fence), never the
      // generic issue prompt: ctx.issueDescription is not an issue body there, and the pipeline snapshot is
      // the evidence. Same inputs as sdk-executor.ts's isCIFix branch, plus the run-start environment facts;
      // the subagent roster is not part of this prompt, buildRunRequest appends the roster line itself. A
      // ci_fix ctx with no pipeline snapshot keeps the generic prompt below.
      return buildCodexCIFixPlanPrompt({
        ref: ctx.pipeline.ref,
        branch: ctx.branch,
        pipelineWebURL: ctx.pipeline.web_url,
        failedJobs: ctx.pipeline.failed_jobs.map((j) => ({
          name: j.name,
          stage: j.stage,
          logTail: j.log_tail,
        })),
        memory: ctx.memory,
        priorWork: ctx.priorWork,
        interruptedSnapshot: ctx.interruptedSnapshot,
        baseCommit: ctx.baseCommit,
        defaultBranchCommit: ctx.defaultBranchCommit,
        publishedTip: ctx.publishedTip,
        autoApprove: ctx.autoApprove,
        runEnv: ctx.injectedRunEnv,
        environmentFacts: facts,
      });
    }
    const head = ctx.issueIid != null || ctx.kind === "ci_fix"
      ? [buildIssueContext(ctx.issueTitle, ctx.issueDescription, ctx.issueIid, ctx.issueKey), buildIssueCommentsContext(ctx.issueComments)].filter(Boolean).join("\n\n")
      : `${ctx.issueTitle}\n\n${ctx.issueDescription}`;
    const review = buildReviewCommentsContext(ctx.reviewComments);
    const withReview = review ? `${head}\n\n${review}` : head;
    const block = buildEnvironmentFactsBlock(facts);
    // PRD #4416 M2: the run's user variables (lead lane; absent otherwise), after the facts block.
    const runEnvBlock = buildRunEnvBlock(ctx.injectedRunEnv);
    const body = `${withReview}\n\nProduce a plan for this work and submit it for approval.\n\n${depsProvisionPlanNote()}${block ? `\n\n${block}` : ""}${runEnvBlock ? `\n\n${runEnvBlock}` : ""}`;
    // PRD #1416 M1: these Codex builders bypass the shared buildPlanPrompt/buildImplementPrompt,
    // so prepend the published-floor paragraph here. Empty ⇒ unchanged (a fresh branch).
    // #1416 (MR-rework): thread autoApprove so an autopilot Codex run gets the autopilot-safe
    // rewrite guidance, not the human-only `ask_user` wording (matches the SDK builders).
    const note = publishedTipNote(ctx.publishedTip, ctx.defaultBranchCommit, ctx.autoApprove);
    return note ? `${note}\n\n${body}` : body;
  }

  /** `gatedPlan` is the plan this run's in-process gate approved (#1586). When present it is
   *  the implementation instruction, framed as approved, and the queue-time issue text is left
   *  out so it cannot compete. Absent ⇒ the pre-approved resume (the persisted
   *  ctx.approvedPlan, framed with REVIEWED_RESUME_APPROVAL_GUIDANCE on a reviewed-plan resume
   *  (#3149), unframed otherwise) or the issue fallback. Seeded owner plans leave their framing and
   *  plan body to buildRunRequest, so replacement turns and resume-rejection retries carry them too,
   *  except the neutral owner-completion recheck whose revised scope supersedes the original plan.
   *  Every body is then followed by the shared
   *  PR_SUMMARY_GUIDANCE paragraph (PRD #1798 M2), preceded by the published-floor note when
   *  there is one and followed by the milestone tracker note when there is one.
   *
   *  Issue #1866 M2: `facts` appends the run-start environment facts block (at most eight short
   *  lines) at the end. The Codex implement prompt is rebuilt every implement iteration, and the
   *  block rides every iteration that uses this base prompt (not only the first), so a turn on a
   *  recreated epoch still sees the facts cached at run start. The completion-rework follow-up
   *  and the clarification continuation replace this prompt for their turn and do not carry the
   *  block. Empty block ⇒ byte-identical. */
  private implementPrompt(ctx: RunContext, gatedPlan?: string, milestoneNote = "", facts?: EnvFacts,
    checked?: { milestones: Milestone[] | undefined; findings?: PlanCrossCheckFindings | null; humanApproved?: boolean; proceeded?: boolean; scopeSuperseded?: boolean }): string {
    const approved = ctx.approvedPlan?.trim();
    // An issues-mode run may implement a plan no one approved, so its sentences never say one was.
    const issues = ctx.issuesMode === true;
    const verdictWord = issues ? "accepted for implementation" : "approved";
    // PRD #2460: a cross-check approved the server's normalized candidate, not the lead's local plan.
    // Until an owner completion decision supersedes it, the contract (plan prose plus the full
    // milestone list) leads each implement attempt and supersedes the planning thread.
    const body = checked?.scopeSuperseded
      ? CURRENT_EXECUTION_STATE_GUIDANCE
      : gatedPlan !== undefined && checked !== undefined
      ? [
          checkedImplementationContext(gatedPlan, checked.milestones ?? [], issues).trimEnd() +
            renderPlanApprovalAdvice(checked.findings, undefined, issues),
          "",
          ...(checked.proceeded ? [PLAN_CHECK_UNMENTIONED_NOTE.trimEnd(), ""] : []),
          checked.humanApproved
            ? `The human ${issues ? "accepted the presented server contract above for implementation" : "approved the presented server contract above"}. Implement THAT contract now`
            : `Your plan was cross-checked and the server contract above was ${verdictWord}. Implement THAT contract now`,
          "on the current branch, delegating to your subagents and iterating until the review passes. It is",
          "your authoritative instruction for this run: it supersedes the plan you drafted in this thread and,",
          `except for in-scope additions the ${issues ? "" : "approval "}advice above permits, the issue text; do not re-plan or resubmit it.`,
        ].join("\n")
      : gatedPlan !== undefined
      ? [
          `Your plan was ${verdictWord} at the gate. Implement it now on the current branch, delegating to`,
          `your subagents and iterating until the review passes. The ${issues ? "accepted" : "approved"} plan below, between the`,
          "<approved_plan> and </approved_plan> tags, is your authoritative instruction for this run and",
          "supersedes the issue text; do not re-plan or resubmit it.",
          "<approved_plan>",
          gatedPlan,
          "</approved_plan>",
        ].join("\n")
      : approved && isSeededOwnerPlan(ctx)
      // The common request builder carries the framing and plan on base AND replacement turns.
      ? "Implement it now on the current branch, delegating to your subagents and iterating until the review passes; do not re-plan or resubmit it."
      : approved && ctx.reviewedPlanResume === true && !ctx.sessionId && ctx.seeded !== true
      ? [
          // Issue #3149: a reviewed-plan resume states the approval. The seeded/no-session terms are
          // defence in depth; the resume-eligibility rule already implies them.
          reviewedResumeGuidance(issues),
          "",
          `The ${issues ? "accepted" : "approved"} plan below, between the <approved_plan> and </approved_plan> tags, is your`,
          "authoritative instruction for this run and supersedes the issue text; do not re-plan or",
          "resubmit it.",
          "<approved_plan>",
          approved,
          "</approved_plan>",
        ].join("\n")
      : approved ? approved : ctx.issueIid != null || ctx.kind === "ci_fix"
        ? [buildIssueContext(ctx.issueTitle, ctx.issueDescription, ctx.issueIid, ctx.issueKey), buildIssueCommentsContext(ctx.issueComments)].filter(Boolean).join("\n\n")
        : `${ctx.issueTitle}\n\n${ctx.issueDescription}`;
    // PRD #1416 M1: prepend the published-floor paragraph whether or not a plan is approved.
    // Empty ⇒ unchanged (a fresh branch).
    // #1416 (MR-rework): thread autoApprove so an autopilot Codex run gets the autopilot-safe
    // rewrite guidance, not the human-only `ask_user` wording (matches the SDK builders).
    const note = publishedTipNote(ctx.publishedTip, ctx.defaultBranchCommit, ctx.autoApprove);
    // PRD #1798 M2 (D4, D13): the same pr_summary ask the Claude implement prompt carries.
    const review = buildReviewCommentsContext(ctx.reviewComments);
    const withReview = review ? `${body}\n\n${review}` : body;
    const restoredState = ctx.reviewedPlanResume === true && !ctx.sessionId ? `${CURRENT_EXECUTION_STATE_GUIDANCE}\n\n` : "";
    const completionGuidance = ctx.completionInterlock === true && resolveRunKind(ctx.kind) === "issue" && !ctx.interactive
      ? `\n\n${COMPLETION_CONTRACT_GUIDANCE}` : "";
    const withClaims = `${restoredState}${withReview}\n\n${PR_SUMMARY_GUIDANCE}${completionGuidance}`;
    // Issue #1674: APPEND the shared milestone tracker guidance (milestoneStatusNote) after the
    // Codex framing. Empty (no approved breakdown) leaves the prompt byte-identical.
    const prompt = withMilestoneNote(note ? `${note}\n\n${withClaims}` : withClaims, milestoneNote);
    const block = buildEnvironmentFactsBlock(facts);
    const withFactsOnly = block ? `${prompt}\n\n${block}` : prompt;
    // PRD #4416 M2: the run's user variables ride every implement prompt this builder returns, like the facts.
    const runEnvBlock = buildRunEnvBlock(ctx.injectedRunEnv);
    const withFacts = runEnvBlock ? `${withFactsOnly}\n\n${runEnvBlock}` : withFactsOnly;
    const dockerResume = dockerScratchResumeNote(ctx.dockerScratchResume);
    return dockerResume ? `${withFacts}\n\n${dockerResume}` : withFacts;
  }

  /** Issue #1866 M2: the Codex environment-probe spawner, routed through `epoch`'s registered
   *  command seam (the same command root, sandbox and scrubbed env a model command gets; the
   *  seam forces the command env, so runEnvProbe's `env` argument is not used here). Cleanup is
   *  proven by the epoch registry: after the seam settles on ANY path, a poisoned registry (the
   *  sticky flag reapRoot sets on an incomplete reap, and registerRoot sets before refusing a
   *  root's admission, whose best-effort dispose outcome the seam discards) or the seam's own
   *  "did not reap cleanly" error throws ProbeCleanupError, which runEnvProbe turns into
   *  EnvProbeCleanupError. Any other seam failure (e.g. "command aborted" on the probe timeout)
   *  with an unpoisoned registry is a clean, unverified probe. */
  private envProbeSpawner(epoch: ProviderEpoch, worktreePath: string): EnvProbeSpawner {
    return async (argv, _env, signal) => {
      let result: SpawnCommandResult | undefined;
      let failure: unknown;
      try {
        result = await epoch.spawnCommand(argv, { cwd: worktreePath, signal });
      } catch (err) {
        failure = err;
      }
      if (epoch.registry.isPoisoned()) {
        throw new ProbeCleanupError("the command registry was poisoned during the probe");
      }
      if (failure instanceof Error && failure.message === COMMAND_ROOT_UNREAPED) {
        throw new ProbeCleanupError(failure.message);
      }
      if (result === undefined) throw failure;
      return { code: result.code, stdout: result.stdout, cleanedUp: true };
    };
  }

}

// ─── production seam defaults (DARK; tests inject fakes) ────────────────────────
/** The HARD byte cap on ONE command's combined stdout+stderr capture. A model-steered
 *  `Bash` (`yes`, `base64 /dev/zero`, `cat /dev/urandom`) would otherwise grow these JS
 *  strings without bound and OOM the worker BEFORE the broker's post-accumulation 64 KiB
 *  display cap can run. 1 MiB is comfortably above that display cap yet firmly bounded; at
 *  the cap we STOP accumulating (keep the byte-bounded prefix) and SIGKILL the child, then
 *  RESOLVE (never reject) with the truncated output so the broker still applies its own cap.
 *  Turn abort and capture-cap trips now dispose the registered supervisor root and
 *  await ECHILD+__WALL before the callback settles. */
export const MAX_COMMAND_CAPTURE_BYTES = 1 << 20; // 1 MiB
/** The exit code reported when a command is SIGKILLed AT the capture cap. 137 = 128 + 9
 *  (SIGKILL), the conventional shell convention, so a capped result is distinguishable from
 *  a clean exit while still being a plain non-zero code the broker/reducer already tolerate. */
export const COMMAND_CAPTURE_KILLED_CODE = 137;

const COMMAND_SANDBOX_BIN = "/usr/local/bin/uzi-codex-command-sandbox";

/** The default command seam's error when a command's supervisor root did not reap cleanly (the
 *  environment probe's spawner reads it as an unconfirmed cleanup, issue #1866). */
const COMMAND_ROOT_UNREAPED = "command supervisor root did not reap cleanly";

/** Issue #1866 M2: the Codex probe's bound. Longer than runEnvProbe's 2s default because the
 *  probe starts a registered, sandboxed command supervisor root, not a bare process. */
const CODEX_ENV_PROBE_TIMEOUT_MS = 10_000;
const CODEX_CATALOG_PROBE_TIMEOUT_MS = 2_000;

async function assertCommandWorktreePosture(worktreePath: string): Promise<void> {
  const stat = await fs.stat(worktreePath);
  const required = 0o2070; // setgid plus group rwx
  if (stat.gid !== RUNNER_UID || (stat.mode & required) !== required) {
    throw new TrustedExecutionRefusal("Codex command worktree lacks the required runner-group setgid/write posture");
  }
}

interface RegisteredEffectRoot {
  readonly handle: CodexRootHandle;
  readonly root: RegisteredRoot;
}

/** Warn once when a disposal reports that the supervisor RETAINED the command's
 *  private tmp: on a clean disposal (the drained dispose's tmpCleanup) and on an
 *  unclean one (the tmpCleanup of an abnormal event whose cleanup drained, or of a
 *  drained dispose the exit then contradicted). Diagnostic only: a retained tmp is
 *  disk left behind for the startup orphan reaper (`reapCodexCommandOrphans`, which
 *  main.ts runs before the worker launches any run), so the reap/dispose result is
 *  unchanged. */
function makeTmpRetainedReporter(log: Pick<Logger, "warn"> | undefined): (outcome: DisposeOutcome) => void {
  let reported = false;
  return (outcome) => {
    if (!log || reported) return;
    const tmp = outcome.clean ? outcome.event.tmpCleanup : (outcome.tmpCleanup ?? outcome.event?.tmpCleanup);
    if (tmp?.state !== "retained") return;
    reported = true;
    log.warn("codex command tmp retained", { reason: tmp.reason, clean: outcome.clean });
  };
}

export function registeredRoot(
  handle: CodexRootHandle,
  kind: RegisteredRoot["kind"],
  log?: Pick<Logger, "warn">,
): RegisteredRoot {
  const reportTmp = makeTmpRetainedReporter(log);
  return {
    kind,
    reap: async (deadlineMs) => {
      const outcome = await handle.dispose(deadlineMs);
      reportTmp(outcome);
      return outcome.clean
        ? { ok: true }
        : { ok: false, error: { category: "tool", message: `${kind} supervisor root disposal not clean` } };
    },
    dispose: async (deadlineMs) => {
      const outcome = await handle.dispose(deadlineMs);
      reportTmp(outcome);
      if (!outcome.clean) throw new Error(`${kind} supervisor root disposal not clean`);
    },
  };
}

type EffectLaunch = (spec: CodexEffectLaunchSpec, deadlineMs?: number, startupCleanup?: StartupCleanupAuthorization) => Promise<CodexRootHandle>;

/**
 * One command-identity launch's claim on the run's cache, taken BEFORE its spec is built.
 * It pins the generation that was admitting at that moment: that generation cannot be
 * retired or removed while the reservation is outstanding.
 */
export interface CacheReservation {
  /** The cache directory the launch's spec must carry. */
  readonly dir: string;
  /** Wrap the INNERMOST real launch. The result is usable ONCE (a second `launch` call, or a
   *  second invocation of the returned launch, throws). Invoking it converts the reservation
   *  into an open root whose disposal outcome counts toward the drained attestation. */
  launch(inner: EffectLaunch): EffectLaunch;
  /** Release a reservation whose launch was never invoked (a pre-spawn abort, a refused
   *  registry reservation, a spec that failed to build). Idempotent; a no-op once the launch
   *  was invoked. */
  cancel(): void;
}

/** Issue #1598: the run's command cache as a command-identity launch site sees it. */
export interface RunCommandCache {
  /** Reserve the cache a NEW command launch may use, or undefined: none is held, the holder
   *  exited or misbehaved, or the run's cache was already settled. Once undefined it stays
   *  undefined, so a command launched after holder loss never gets `--cache` (a later
   *  `--remove-cache` could otherwise race it). Never undefined for a size reason. */
  reserve(): CacheReservation | undefined;
  /** Record a registry whose poison requires exact completed capture evidence at disposal. */
  watchRegistry(registry: ExecutionRegistry): void;
}

/** Resolve the cache for ONE command-identity launch: its directory, the (reservation-wrapped)
 *  launch, and the `cancel` the caller MUST run in a `finally` (a no-op once the launch ran).
 *  Without a cache the launch is returned unchanged. */
function cacheForLaunch(
  cache: RunCommandCache | undefined,
  launch: EffectLaunch,
): { readonly dir?: string; readonly launch: EffectLaunch; readonly cancel: () => void } {
  const reservation = cache?.reserve();
  return reservation === undefined
    ? { launch, cancel: () => undefined }
    : { dir: reservation.dir, launch: reservation.launch(launch), cancel: () => reservation.cancel() };
}

/** Issue #3675: how a run's command cache is measured and rotated. Absent, or a
 *  non-positive budget, means no measurement and no rotation. */
export interface CacheRotationOptions {
  /** Rotate once a complete measurement reaches this many bytes (or any measurement is unknown). */
  readonly budgetBytes: number;
  readonly measure: (token: string, signal: AbortSignal) => Promise<CacheMeasureResult>;
  /** Start a replacement holder. `onSpawned` receives the helper's ACTUAL settlement. */
  readonly startHolder: (token: string, opts: { onSpawned(settlement: Promise<CacheCleanupResult>): void }) => Promise<CommandCacheHolder>;
  /** Throws when capture admission (or the executor lifetime) is closed. */
  readonly admitCapture: () => void;
  readonly remove: (token: string, timeoutMs: number) => Promise<CacheCleanupResult>;
  readonly log: Pick<Logger, "info" | "warn">;
  readonly waits: { readonly releaseMs: number; readonly removeMs: number };
  /** Minimum spacing between two measurement starts of one generation (default 30 s). */
  readonly minIntervalMs?: number;
  readonly now?: () => number;
}

const DEFAULT_CACHE_MEASURE_MIN_INTERVAL_MS = 30 * 1000;

/** One cache directory with its holder and the accounting of what still uses it. */
interface CacheGeneration {
  readonly holder: CommandCacheHolder;
  /** Reservations taken and neither launched nor cancelled. */
  reservations: number;
  openRoots: number;
  unclean: boolean;
  /** No longer admitting: replaced, or the run is settling. */
  closed: boolean;
  rotationPending: boolean;
  registries: ExecutionRegistry[];
  /** The measurement's ACTUAL extent: through the helper's close, not its delivery. */
  inFlight?: Promise<void>;
  /** Aborts a measurement still queued (not yet spawned). */
  queuedAbort?: AbortController;
  again: boolean;
  lastStartedAt?: number;
  /** Retirement (release/remove) was started: terminal settle must not repeat it. */
  retireStarted: boolean;
  deferredLogged: boolean;
  /** Removed/absent: nothing of this generation remains. */
  finished: boolean;
}

/** The single replacement start in flight (or its latched failure). */
interface StartupRecord {
  readonly token: string;
  /** The replacement helper's ACTUAL settlement, from `onSpawned`. */
  settlement?: Promise<CacheCleanupResult>;
}

const cleanedUp = (outcome: CacheCleanupResult): boolean => outcome.state === "removed" || outcome.state === "absent";

/** Resolve true if `p` settles within `ms`, false otherwise (timer unref'd and cleared). */
async function settlesWithinMs(p: Promise<unknown>, ms: number): Promise<boolean> {
  let timer: NodeJS.Timeout | undefined;
  try {
    return await Promise.race([
      p.then(() => true, () => true),
      new Promise<boolean>((resolve) => {
        timer = setTimeout(() => resolve(false), Math.max(0, ms));
        if (typeof timer.unref === "function") timer.unref();
      }),
    ]);
  } finally {
    if (timer) clearTimeout(timer);
  }
}

/**
 * Issue #1598: the run's held command cache plus the evidence for its release.
 *
 * DRAINED ATTESTATION (per generation): true iff every command-identity root launched WITH
 * that generation's cache reported a clean disposal (its registeredRoot reap/dispose, which both
 * go through the handle's dispose), no reservation or measurement of it is outstanding AND every
 * poisoned provider-epoch registry is disposed with its existing exact completed capture proof
 * still accepted. A launch that threw after the spec named the cache makes it false unless that
 * invocation receives the launcher's fresh, exact-attempt certificate for fully closed
 * rejected-startup cleanup. An unclean or rejected disposal, or a root never disposed by the
 * terminal settle, also makes it false. False is the safe direction: the directory is retained for
 * the startup reaper.
 *
 * ROTATION (issue #3675, opt-in through `rotation`): the current generation is measured after
 * its roots are disposed; an over-budget or unknown measurement marks it rotation-pending and a
 * replacement holder is started. The pending generation keeps admitting until the replacement
 * is READY and adopted, so a failed replacement never changes what commands see. The replaced
 * generation then retires (release or remove) once its last reservation, root and
 * measurement helper are gone. A generation that stalls (release retained) or cannot be proven
 * drained is not removed mid-run: it is deferred to the terminal settle.
 */
export class HeldRunCommandCache implements RunCommandCache {
  private current: CacheGeneration;
  private retiring: CacheGeneration | undefined;
  private startup: StartupRecord | undefined;
  private replacementBlocked = false;
  private terminal = false;
  private readonly watched: ExecutionRegistry[] = [];
  private settling: Promise<void> | undefined;

  constructor(
    holder: CommandCacheHolder,
    private readonly completedCapture?: (registry: ExecutionRegistry) => CompletedCredentialFreeCapture | undefined,
    private readonly lifetime?: ExecutorLifetime,
    private readonly rotation?: CacheRotationOptions,
  ) {
    this.current = this.newGeneration(holder);
  }

  private newGeneration(holder: CommandCacheHolder): CacheGeneration {
    return {
      holder,
      reservations: 0,
      openRoots: 0,
      unclean: false,
      closed: false,
      rotationPending: false,
      // A new generation answers for every registry that is still live.
      registries: this.watched.filter((registry) => registry.state() !== "disposed"),
      again: false,
      retireStarted: false,
      deferredLogged: false,
      finished: false,
    };
  }

  reserve(): CacheReservation | undefined {
    if (this.settling !== undefined || this.terminal) return undefined;
    const generation = this.current;
    if (generation.closed || !generation.holder.alive()) return undefined;
    generation.reservations += 1;
    let state: "reserved" | "launching" | "cancelled" = "reserved";
    let wrapped = false;
    return {
      dir: generation.holder.path,
      launch: (inner) => {
        if (wrapped) throw new Error("command cache reservation launch already wrapped");
        wrapped = true;
        return this.trackedLaunch(generation, inner, () => {
          if (state !== "reserved") throw new Error("command cache reservation is no longer available");
          state = "launching";
          generation.reservations -= 1;
          generation.openRoots += 1;
        });
      },
      cancel: () => {
        if (state !== "reserved") return;
        state = "cancelled";
        generation.reservations -= 1;
        this.generationChanged(generation);
      },
    };
  }

  watchRegistry(registry: ExecutionRegistry): void {
    this.watched.push(registry);
    for (const generation of [this.current, this.retiring]) {
      if (generation !== undefined && !generation.finished) generation.registries.push(registry);
    }
  }

  /** Wrap the real launch: once invoked, the reservation becomes an open root. */
  private trackedLaunch(generation: CacheGeneration, launch: EffectLaunch, begin: () => void): EffectLaunch {
    return (spec, deadlineMs, startupCleanup) => {
      begin(); // synchronous: a second use throws
      return this.runTracked(generation, launch, spec, deadlineMs, startupCleanup);
    };
  }

  private async runTracked(
    generation: CacheGeneration,
    launch: EffectLaunch,
    spec: CodexEffectLaunchSpec,
    deadlineMs: number | undefined,
    startupCleanup: StartupCleanupAuthorization | undefined,
  ): Promise<CodexRootHandle> {
    let settled = false;
    const settle = (clean: boolean, disposed: boolean): void => {
      if (!clean) generation.unclean = true;
      if (!settled) {
        settled = true;
        generation.openRoots -= 1;
      }
      if (disposed) this.rootDisposed(generation);
      else this.generationChanged(generation);
    };
    const verifiedStartupCleanup = watchStartupCleanup(startupCleanup);
    let handle: CodexRootHandle;
    try {
      handle = await launch(spec, deadlineMs, startupCleanup);
    } catch (error) {
      // Only this attempt's launcher certificate accounts for a rejected root.
      settle(verifiedStartupCleanup(error), false);
      throw error;
    }
    return {
      started: handle.started,
      supervisorPid: handle.supervisorPid,
      transport: handle.transport,
      snapshot: (timeoutMs) => handle.snapshot(timeoutMs),
      observe: (timeoutMs) => handle.observe(timeoutMs),
      waitChild: (timeoutMs) => handle.waitChild(timeoutMs),
      dispose: async (timeoutMs) => {
        let outcome: DisposeOutcome;
        try {
          outcome = await handle.dispose(timeoutMs);
        } catch (error) {
          settle(false, true);
          throw error;
        }
        settle(outcome.clean, true);
        return outcome;
      },
      get failed() { return handle.failed; },
      whenFailed: handle.whenFailed,
    };
  }

  /** The current generation's attestation. */
  drained(): boolean {
    return this.drainedOf(this.current);
  }

  private drainedOf(generation: CacheGeneration): boolean {
    return !generation.unclean && generation.openRoots === 0 && generation.reservations === 0
      && generation.inFlight === undefined && generation.registries.every((registry) => {
        if (!registry.isPoisoned()) return true;
        // Read the executor-owned evidence for this exact registry at settlement;
        // later poison invalidates it even after disposal has cleared live tables.
        const proof = this.completedCapture?.(registry);
        return proof !== undefined && registry.state() === "disposed" && registry.acceptsCompletedCapture(proof);
      });
  }

  // ─── measurement ───────────────────────────────────────────────────────────────

  private get measuring(): CacheRotationOptions | undefined {
    return this.rotation !== undefined && this.rotation.budgetBytes > 0 ? this.rotation : undefined;
  }

  private admitting(generation: CacheGeneration): boolean {
    return generation === this.current && !generation.closed && !this.terminal && this.settling === undefined;
  }

  /** A reservation-launched root of `generation` was disposed (clean or not). Never awaited. */
  private rootDisposed(generation: CacheGeneration): void {
    this.scheduleMeasure(generation);
    this.generationChanged(generation);
  }

  /** Something that gates a generation's retirement or the next replacement changed. */
  private generationChanged(generation: CacheGeneration): void {
    if (generation === this.retiring) this.maybeRetire();
  }

  private scheduleMeasure(generation: CacheGeneration): void {
    if (this.measuring === undefined || !this.admitting(generation) || generation.rotationPending) return;
    if (generation.inFlight !== undefined) {
      generation.again = true;
      return;
    }
    this.startMeasure(generation);
  }

  private startMeasure(generation: CacheGeneration): void {
    const options = this.measuring;
    if (options === undefined || !this.admitting(generation) || generation.rotationPending) return;
    const now = (options.now ?? Date.now)();
    const interval = options.minIntervalMs ?? DEFAULT_CACHE_MEASURE_MIN_INTERVAL_MS;
    if (generation.lastStartedAt !== undefined && now - generation.lastStartedAt < interval) {
      // Too soon: the next root disposal after the interval starts it.
      generation.again = true;
      return;
    }
    try { options.admitCapture(); } catch { return; }
    generation.lastStartedAt = now;
    generation.again = false;
    const abort = new AbortController();
    generation.queuedAbort = abort;
    const token = generation.holder.token;
    const done = (async (): Promise<void> => {
      let result: CacheMeasureResult;
      try {
        result = await options.measure(token, abort.signal);
      } catch {
        result = { state: "unknown", reason: "protocol" };
      }
      this.measured(generation, result);
      if (result.state === "unknown" && result.settlement !== undefined) {
        options.log.warn("codex command cache measurement helper unresolved", { cache: token, reason: result.reason });
        // The helper's actual end (close, or exit plus a bounded stdout drain), never the
        // delivery: this generation is not retired or removed while it may still be reading
        // the directory.
        await result.settlement.catch(() => undefined);
      }
    })();
    generation.inFlight = done;
    this.lifetime?.join(done);
    void done.finally(() => {
      if (generation.inFlight === done) {
        generation.inFlight = undefined;
        generation.queuedAbort = undefined;
      }
      this.measurementEnded(generation);
    });
  }

  /** Apply a result to the generation that was measured, and only while it still admits. */
  private measured(generation: CacheGeneration, result: CacheMeasureResult): void {
    const options = this.measuring;
    // Defensive: one measurement is in flight per generation and a rotation-pending generation
    // starts no new one, so a result can only reach the generation it measured; adoption also
    // aborts the replaced generation's queued measurement. `admitting` still pins it to `current`.
    if (options === undefined || !this.admitting(generation)) return;
    if (result.state === "cancelled") return;
    const cache = generation.holder.token;
    if (result.state === "complete") {
      options.log.info("codex command cache measured", { cache, state: "complete", bytes: result.bytes });
      if (result.bytes < options.budgetBytes) return;
    } else {
      options.log.info("codex command cache measured", { cache, state: "unknown", reason: result.reason });
    }
    generation.rotationPending = true;
    options.log.info("codex command cache rotation pending", { cache, budgetBytes: options.budgetBytes });
    this.tryRotate();
  }

  private measurementEnded(generation: CacheGeneration): void {
    if (generation === this.retiring) {
      this.maybeRetire();
      return;
    }
    if (generation.again && this.admitting(generation) && !generation.rotationPending) this.scheduleMeasure(generation);
  }

  // ─── rotation ─────────────────────────────────────────────────────────────────

  private tryRotate(): void {
    const options = this.measuring;
    const generation = this.current;
    if (options === undefined || !generation.rotationPending || !this.admitting(generation)) return;
    if (!generation.holder.alive() || this.retiring !== undefined || this.startup !== undefined || this.replacementBlocked) return;
    // A refusal before anything was spawned clears the latch, so a later root disposal
    // re-measures and retries. (A failed start that did spawn keeps `rotationPending`.)
    try { options.admitCapture(); } catch { generation.rotationPending = false; return; }
    let invoked = false;
    const start = (): Promise<void> => {
      invoked = true;
      return this.startReplacement(generation, options);
    };
    if (this.lifetime === undefined) {
      void start();
      return;
    }
    // Admitted work: a lifetime that has closed refuses without invoking, so nothing spawns.
    // Defensive: the catch is unreachable today (admitCapture already asserted the lifetime
    // open above), kept so a future refusal here cannot leave rotationPending stuck.
    this.lifetime.admit(start).catch(() => { if (!invoked) generation.rotationPending = false; });
  }

  private async startReplacement(generation: CacheGeneration, options: CacheRotationOptions): Promise<void> {
    const record: StartupRecord = { token: randomUUID() };
    this.startup = record;
    let holder: CommandCacheHolder;
    try {
      holder = await options.startHolder(record.token, {
        onSpawned: (settlement) => {
          record.settlement = settlement;
          // Join only: this callback judges nothing.
          this.lifetime?.join(settlement);
        },
      });
    } catch (error) {
      // Latch the failed start. Defensive: `rotationPending` also stays set for this generation,
      // so nothing re-calls `tryRotate` for it; the latch only guards a later generation or a
      // future caller from starting a second replacement after a spawned failure.
      this.replacementBlocked = true;
      this.startup = undefined;
      const settlement = record.settlement ?? (error instanceof CommandCacheStartError ? error.settlement : undefined);
      this.judgeSettlement(settlement);
      options.log.warn("codex command cache replacement failed; rotation blocked", {
        cache: generation.holder.token, replacement: record.token, error: errMessage(error),
      });
      return;
    }
    // Adoption is one synchronous decision over the state as it is NOW.
    if (!this.terminal && this.settling === undefined && (this.lifetime?.isOpen() ?? true)
      && this.current === generation && !generation.closed && generation.holder.alive()) {
      const next = this.newGeneration(holder);
      generation.closed = true;
      generation.queuedAbort?.abort();
      this.current = next;
      this.retiring = generation;
      this.startup = undefined;
      options.log.info("codex command cache rotated", { from: generation.holder.token, to: holder.token });
      this.maybeRetire();
      return;
    }
    // Ready too late to be used: release the never-used holder and judge ITS cleanup.
    options.log.warn("codex command cache replacement abandoned", { cache: generation.holder.token, replacement: record.token });
    let released: CacheCleanupResult;
    try {
      released = await holder.release(true, options.waits.releaseMs);
    } catch {
      released = { state: "error", reason: "protocol" };
    }
    const actual = record.settlement
      ?? (released.state === "pending" && released.settlement !== undefined ? released.settlement : Promise.resolve(released));
    const judged = actual.then((outcome) => {
      if (!cleanedUp(outcome)) this.lifetime?.distrust();
      return outcome;
    }, () => {
      this.lifetime?.distrust();
      return { state: "error", reason: "protocol" } as CacheCleanupResult;
    });
    this.lifetime?.retain(judged);
    void judged.then((outcome) => {
      if (this.startup === record) this.startup = undefined;
      if (cleanedUp(outcome)) this.tryRotate();
      else this.replacementBlocked = true;
    });
  }

  /** Judge a helper's ACTUAL close for an ownership-specific cleanup: anything but a removal
   *  forbids the lifetime seal. */
  private judgeSettlement(settlement: Promise<CacheCleanupResult> | undefined): void {
    if (settlement === undefined || this.lifetime === undefined) return;
    this.lifetime.retain(settlement.then((outcome) => {
      if (!cleanedUp(outcome)) this.lifetime!.distrust();
    }));
  }

  // ─── finite retirement of a replaced generation ────────────────────────────────

  private maybeRetire(): void {
    const generation = this.retiring;
    const options = this.rotation;
    if (generation === undefined || options === undefined || generation.retireStarted || this.terminal) return;
    if (generation.reservations !== 0 || generation.openRoots !== 0 || generation.inFlight !== undefined) return;
    const alive = generation.holder.alive();
    if (!this.drainedOf(generation)) {
      // Not provably drained (a live poisoned registry, an unclean root): nothing is released
      // or removed mid-run and nothing is distrusted. The terminal settle judges it.
      if (!generation.deferredLogged) {
        generation.deferredLogged = true;
        options.log.warn("codex command cache retirement deferred to terminal settle", { cache: generation.holder.token });
      }
      return;
    }
    generation.retireStarted = true;
    const retirement = this.retire(generation, alive, options);
    this.lifetime?.retain(retirement);
  }

  private async retire(generation: CacheGeneration, alive: boolean, options: CacheRotationOptions): Promise<void> {
    const token = generation.holder.token;
    const stalled = (): void => {
      options.log.warn("codex command cache retirement stalled; rotation suppressed", { cache: token });
    };
    const cleared = (): void => {
      generation.finished = true;
      if (this.retiring === generation) this.retiring = undefined;
      this.tryRotate();
    };
    try {
      const result = alive
        ? await generation.holder.release(true, options.waits.releaseMs)
        : await options.remove(token, options.waits.removeMs);
      this.observeCleanup(result);
      logCacheOutcome(options.log, alive ? "codex command cache retired" : "codex command cache removed after holder loss", token, true, result);
      if (cleanedUp(result)) cleared();
      else if (result.state === "pending" && result.settlement !== undefined) {
        void result.settlement.then((actual) => { if (cleanedUp(actual)) cleared(); else stalled(); }, stalled);
      } else stalled();
    } catch (error) {
      this.lifetime?.distrust();
      options.log.warn("codex command cache retirement failed", { cache: token, error: errMessage(error) });
      stalled();
    }
  }

  // ─── terminal settle ───────────────────────────────────────────────────────────

  /**
   * Settle the cache once, at the run's terminal registry teardown. Idempotent; never
   * throws; logs every outcome and never changes the run's. Each generation not yet
   * retired (the current one, and a replaced one whose retirement did not start) is judged:
   *   - holder alive: release(drained); a retained or failed result is a warn with its reason,
   *     a slow answer is "pending" (the holder settles on its own, never killed);
   *   - holder lost and drained: `--remove-cache` (the worker's registry attests the drain),
   *     a slow answer is likewise "pending";
   *   - holder lost and not drained: retained for the startup reaper.
   * A measurement helper still running is waited for (up to `waits.releaseMs`); past that the
   * release is chained after its ACTUAL close and retained by the lifetime, so nothing is
   * deleted before the helper closes.
   * `waits` bounds the release and the removal answers (ms).
   */
  settle(
    log: Pick<Logger, "info" | "warn">,
    remove: (token: string, timeoutMs: number) => Promise<CacheCleanupResult>,
    waits: { readonly releaseMs: number; readonly removeMs: number },
  ): Promise<void> {
    if (this.settling !== undefined) return this.settling;
    // Reservations stop here; nothing queued may still spawn.
    this.terminal = true;
    const targets = [this.retiring, this.current].filter(
      (generation): generation is CacheGeneration => generation !== undefined && !generation.retireStarted,
    );
    for (const generation of targets) {
      generation.closed = true;
      generation.queuedAbort?.abort();
    }
    this.settling = (async () => {
      await Promise.all(targets.map((generation) => this.settleGeneration(generation, log, remove, waits)));
    })();
    this.lifetime?.retain(this.settling);
    return this.settling;
  }

  private async settleGeneration(
    generation: CacheGeneration,
    log: Pick<Logger, "info" | "warn">,
    remove: (token: string, timeoutMs: number) => Promise<CacheCleanupResult>,
    waits: { readonly releaseMs: number; readonly removeMs: number },
  ): Promise<void> {
    const token = generation.holder.token;
    try {
      const measurement = generation.inFlight;
      if (measurement !== undefined && !await settlesWithinMs(measurement, waits.releaseMs)) {
        log.warn("codex command cache measurement helper unresolved at settle; cleanup chained after its close", { cache: token });
        // Chained after the helper's actual close; owned by the lifetime (no deadline) when there is one.
        const chained = measurement.then(() => this.settleGeneration(generation, log, remove, waits));
        this.lifetime?.retain(chained);
        return;
      }
      // Compute BEFORE anything else can change the picture: no launch can start past this point.
      const alive = generation.holder.alive();
      const drained = this.drainedOf(generation);
      if (alive) {
        const result = await generation.holder.release(drained, waits.releaseMs);
        this.observeCleanup(result);
        logCacheOutcome(log, "codex command cache released", token, drained, result);
      } else if (drained) {
        const result = await remove(token, waits.removeMs);
        this.observeCleanup(result);
        logCacheOutcome(log, "codex command cache removed after holder loss", token, drained, result);
      } else {
        this.lifetime?.distrust();
        log.warn("codex command cache retained for the startup reaper", { cache: token, drained, reason: "holder lost" });
      }
    } catch (error) {
      this.lifetime?.distrust();
      log.warn("codex command cache settle failed; retained for the startup reaper", { cache: token, error: errMessage(error) });
    }
  }

  /**
   * A `pending` result's `settlement` is the helper's ACTUAL settlement and has no deadline: release waits
   * for the holder channel to close, and remove waits for the helper process, which is never killed. It is
   * retained deliberately, unbounded: a release/remove timeout never counts as settlement, never permits
   * source-use demotion, and never enables conflicting reuse while source-capable work is unresolved. The
   * cost is that a helper that never settles keeps the lifetime seal, and so this execution reservation,
   * pending indefinitely, which the approved #3404 plan (disclosure 4) accepts for cleanup tails. Bounding
   * it as unproven delivery needs an owner decision on the source-lease and reservation consequences.
   */
  private observeCleanup(result: CacheCleanupResult): void {
    if (!this.lifetime) return;
    if (result.state === "pending" && result.settlement) {
      this.lifetime.retain(result.settlement.then(actual => {
        if (actual.state !== "removed" && actual.state !== "absent") this.lifetime!.distrust();
      }, () => this.lifetime!.distrust()));
    } else if (result.state !== "removed" && result.state !== "absent") {
      this.lifetime.distrust();
    }
  }
}

function logCacheOutcome(
  log: Pick<Logger, "info" | "warn">,
  msg: string,
  token: string,
  drained: boolean,
  result: CacheCleanupResult,
): void {
  const fields = { cache: token, drained, state: result.state, reason: result.reason };
  if (result.state === "pending") {
    // Not killed: the holder (or remover) finishes on its own; anything it leaves behind is
    // the startup reaper's.
    log.info(`${msg}: pending, the cache process finishes on its own`, fields);
  } else if (result.state === "removed" || result.state === "absent") log.info(msg, fields);
  else log.warn(msg, fields);
}

async function launchRegisteredEffectRoot(
  registry: ExecutionRegistry,
  launch: (spec: CodexEffectLaunchSpec, deadlineMs?: number) => Promise<CodexRootHandle>,
  spec: CodexEffectLaunchSpec,
  deadlineMs: number,
  kind: RegisteredRoot["kind"],
  log?: Pick<Logger, "warn">,
): Promise<RegisteredEffectRoot> {
  const reservation = registry.reserveLaunch(kind);
  if (reservation.kind !== "reserved") throw new TrustedExecutionRefusal(`${kind} launch admission is closed`);
  const deadlineAt = Date.now() + deadlineMs;
  const remaining = () => Math.max(0, deadlineAt - Date.now());
  let handle: CodexRootHandle;
  try {
    handle = await launch(spec, remaining());
  } catch (error) {
    const classification = classifyCodexLaunchFailure(error);
    // Only production launch classifications prove no spawn; injected error fields do not.
    if (classification !== "profile_quarantine" && !classification.startsWith("spawn_")) {
      registry.markLaunchCleanupUnconfirmed();
    }
    registry.cancelReservation(reservation.reservation);
    throw error;
  }
  const root = registeredRoot(handle, kind, log);
  const admitted = registry.registerRoot(reservation.reservation, root);
  if (!admitted.ok) {
    registry.retainRejectedRoot(reservation.reservation, root);
    const reaped = await registry.reapRoot(root, remaining()).catch(() => undefined);
    if (!reaped?.ok) registry.markLaunchCleanupUnconfirmed();
    await registry.disposeTools(remaining()).then(outcome => {
      if (outcome.kind !== "disposed") registry.markLaunchCleanupUnconfirmed();
    }, () => { registry.markLaunchCleanupUnconfirmed(); });
    throw new TrustedExecutionRefusal(`${kind} root failed registry admission`);
  }
  return { handle, root };
}

/** Issue #4416: the Docker client config directory granted to a run's model commands: the run
 *  home's `.docker`, except for a cross-check run, which is never granted one. */
export function runDockerConfigDir(kind: string | undefined, homeRoot: string): string | undefined {
  return kind === "cross_check" ? undefined : path.join(homeRoot, ".docker");
}

/** Build the fixed argv for the root-owned Landlock wrapper used by uid 10003.
 * Landlock allowlists only this run's worktree, its random private tmp and
 * read-only system/toolchain paths, so sibling `/data`, `/run`, `/proc` and `/tmp`
 * state cannot be enumerated even though every run shares numeric uid 10003.
 *
 * Issue #1598: an optional per-run `cacheDir` (`<cache root>/<uuid>`) is emitted as
 * `--cache <dir>` after `--cwd` and before `--mode`; the sandbox Landlock-grants exactly it.
 *
 * PRD #1493 M3: the worker-supplied sandbox `mode` is emitted as a `--mode <mode>`
 * token BEFORE the `--` separator. It is the trusted worker's Config value (never
 * run/repo/model input); a `--mode` token that the model puts in `command`/`args`
 * lands AFTER `--` and the Go sandbox reads it as part of the child, never as the
 * mode.
 *
 * `dockerConfigDir` (issue #4416) emits `--docker-config <dir>` after the cache flag and before
 * `--mode`. It must be an absolute, clean path whose last element is `.docker` (the run home's
 * Docker config directory); the sandbox creates and Landlock-grants exactly it, or degrades
 * without it. Only model commands of a non-cross-check run pass it.
 *
 * `nullStdin` emits `--stdin null` after `--mode` (also before `--`), giving the command an
 * empty stdin. Only model-authorized commands set it: their inherited stdin is a pipe nobody
 * writes or closes, so `rg PATTERN` or `cat` would block until the wall deadline. The fileop
 * root and boundary processes (git `index-pack --stdin`) leave it unset and keep their stdin. */
export interface CommandSandboxOptions {
  cacheDir?: string;
  nullStdin?: boolean;
  dockerConfigDir?: string;
}

export function commandSandboxArgv(
  worktreePath: string,
  cwd: string,
  command: string,
  args: readonly string[],
  privateTmp: string,
  mode: CommandSandboxMode,
  { cacheDir, nullStdin, dockerConfigDir }: CommandSandboxOptions = {},
): string[] {
  const worktree = path.resolve(worktreePath);
  const workCwd = path.resolve(cwd);
  const rel = path.relative(worktree, workCwd);
  if (rel === ".." || rel.startsWith(`..${path.sep}`) || path.isAbsolute(rel)) {
    throw new TrustedExecutionRefusal("command cwd escapes the worktree sandbox");
  }
  if (!path.isAbsolute(privateTmp) || privateTmp === path.parse(privateTmp).root) {
    throw new TrustedExecutionRefusal("command private tmp must be an absolute non-root path");
  }
  if (cacheDir !== undefined && (path.dirname(cacheDir) !== CODEX_COMMAND_CACHE_ROOT || path.resolve(cacheDir) !== cacheDir)) {
    throw new TrustedExecutionRefusal("command cache must be a clean child of the command cache root");
  }
  if (dockerConfigDir !== undefined
    && (!path.isAbsolute(dockerConfigDir) || path.resolve(dockerConfigDir) !== dockerConfigDir || path.basename(dockerConfigDir) !== ".docker")) {
    throw new TrustedExecutionRefusal("command docker config must be a clean absolute path named .docker");
  }
  return [
    "--root", worktree,
    "--tmp", privateTmp,
    "--cwd", workCwd,
    ...(cacheDir === undefined ? [] : ["--cache", cacheDir]),
    ...(dockerConfigDir === undefined ? [] : ["--docker-config", dockerConfigDir]),
    "--mode", mode,
    ...(nullStdin === true ? ["--stdin", "null"] : []),
    "--", command, ...args,
  ];
}

/**
 * Build the fully-REPLACED credential-free command-identity env: the FIXED
 * toolchain+system PATH ({@link COMMAND_ENV_PATH}), TMPDIR and LANG, folding in the run's
 * allowlisted provisioned `toolEnv` (bounded upstream by PROVISION_ENV_ALLOWLIST to
 * {PATH, NIX_SSL_CERT_FILE, LOCALE_ARCHIVE}). NOTHING from process.env is inherited.
 *
 *   - PATH: the fixed boundary dirs come FIRST and are ALWAYS present; a provisioned
 *     `toolEnv.PATH` is APPENDED after them, so provisioned tools resolve but can never
 *     displace or drop the boundary dirs (the fixed prefix always wins on a collision).
 *   - the OTHER allowlisted vars (NIX_SSL_CERT_FILE / LOCALE_ARCHIVE) are folded in.
 *   - an optional startup-resolved Docker host is set after the toolEnv fold.
 *   - the worker's optional Go concurrency defaults (GOFLAGS=-p=N, GOMAXPROCS=N; issue #3382) and
 *     GOMEMLIMIT (WORKER_GO_MEMLIMIT; an injected run variable named GOMEMLIMIT wins over it)
 *     are set after the fold; absent settings add no key.
 *   - a `toolEnv` entry can NEVER overwrite a boundary literal (PATH/TMPDIR/LANG/HOME) or a
 *     PROTECTED_ENV_KEYS member — {@link COMMAND_ENV_PROTECTED_KEYS} unions both, because
 *     PROTECTED_ENV_KEYS alone omits PATH/TMPDIR/LANG. `commandEffectSpec` later overrides
 *     HOME/TMPDIR to the per-command private tmp, so those stay boundary-safe regardless.
 *   - issue #3907: when `browserDiscovery` is true, AGENT_BROWSER_EXECUTABLE_PATH and
 *     CHROME_PATH (the uzi-chromium wrapper) are set after the fold. The caller passes true
 *     only when the worker's command sandbox mode is `off`. Under `required` discovery is
 *     not advertised: Chromium was observed failing under the enforced Landlock policy
 *     (/proc and /sys are not granted). Under `best-effort` it is not advertised either, by
 *     design, even on a Landlock-less (degraded, unconfined) kernel where Chromium might run:
 *     discovery is advertised only for the mode whose launch the worker-uid proof covers.
 *   - PRD #4416 M2: `runEnv` (lead lane only) adds the run's user variables after the toolEnv
 *     fold, lowest precedence (see foldRunEnv): never a protected key, git config carrier, denied
 *     name or key already set; the worker keys below overwrite it.
 *   - issue #1716: a `toolEnv` entry can NEVER inject git config (GIT_CONFIG_COUNT,
 *     GIT_CONFIG_KEY_n/VALUE_n, GIT_CONFIG_PARAMETERS); run() adds the worker's own
 *     trust afterwards ({@link withCommandGitTrust}).
 */
export function buildCommandEnv(
  tmpdir: string,
  toolEnv: Record<string, string>,
  dockerHost?: string,
  browserDiscovery = false,
  runEnv?: RunEnvInjection,
): NodeJS.ProcessEnv {
  const env = commandPreFoldEnv(tmpdir, toolEnv);
  // PRD #4416 M2: the run's user variables, lowest precedence: after the tool profile, before every
  // worker-set key below, and never a protected key or git config carrier.
  const injectedRunEnv = foldRunEnv(env, runEnv, isCommandRunEnvProtected);
  // PRD #4416 M2: the worker-set keys below overwrite a user variable of the same name silently (no
  // drop event); every such key is also denied by name (RUN_ENV_DENIED_NAMES / prefixes), so a user
  // variable never reaches this point under it. The one exception is GOMEMLIMIT: it is not denied, and
  // the worker default yields to an injected run variable of that name.
  // Issue #3382: the worker's optional Go build concurrency defaults, applied after the fold.
  Object.assign(env, goConcurrencyEnv());
  applyGoMemLimitDefault(env, injectedRunEnv);
  if (dockerHost !== undefined) env.DOCKER_HOST = dockerHost;
  if (browserDiscovery) Object.assign(env, BROWSER_DISCOVERY_ENV);
  return env;
}

/** The keys {@link buildCommandEnv} refuses to let a user variable take. */
const isCommandRunEnvProtected = (k: string): boolean => COMMAND_ENV_PROTECTED_KEYS.has(k) || isGitConfigEnvKey(k);

/** PRD #4416 M2: which of `vars` {@link buildCommandEnv} injects and which it drops for these inputs, computed over
 *  the same pre-fold env the builder folds into and with the same predicate, so the executor can name them
 *  once per run (before any prompt) and pass it to the builder as `RunEnvInjection.set`, which folds exactly it. */
export function commandRunEnvInjected(
  vars: readonly ClaimRunEnvVar[],
  tmpdir: string,
  toolEnv: Record<string, string>,
): RunEnvInjectedSet {
  return runEnvInjectedSet(vars, Object.keys(commandPreFoldEnv(tmpdir, toolEnv)), isCommandRunEnvProtected);
}

/** The command env before the run's variables fold in: the fixed boundary keys, UZI_SQLC_DIR and the
 *  provisioned tool env minus the protected keys and git config carriers. */
function commandPreFoldEnv(tmpdir: string, toolEnv: Record<string, string>): NodeJS.ProcessEnv {
  const provisionedPath = toolEnv.PATH;
  const env: NodeJS.ProcessEnv = {
    // The fixed boundary dirs come first; a provisioned PATH is appended (never prepended,
    // never substituted), so a provisioned entry cannot shadow a boundary dir.
    PATH: provisionedPath ? `${COMMAND_ENV_PATH}:${provisionedPath}` : COMMAND_ENV_PATH,
    TMPDIR: tmpdir,
    LANG: "C",
  };
  // A non-secret image path under /usr, already readable by the command sandbox.
  if (process.env.UZI_SQLC_DIR) env.UZI_SQLC_DIR = process.env.UZI_SQLC_DIR;
  for (const [k, v] of Object.entries(toolEnv)) {
    if (COMMAND_ENV_PROTECTED_KEYS.has(k)) continue; // never breach the boundary / reintroduce a credential key
    // Issue #1716: inline git config is worker-owned (withCommandGitTrust); a provisioned
    // toolEnv can never smuggle a safe.directory (or any other key) in through it.
    if (isGitConfigEnvKey(k)) continue;
    env[k] = v;
  }
  return env;
}

/** Issue #1716: whether `key` injects git config through the environment: the counted
 *  GIT_CONFIG_COUNT / GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n form, or the `git -c`
 *  carrier GIT_CONFIG_PARAMETERS. */
function isGitConfigEnvKey(key: string): boolean {
  return key === "GIT_CONFIG_COUNT" || key === "GIT_CONFIG_PARAMETERS" || /^GIT_CONFIG_(KEY|VALUE)_\d+$/.test(key);
}

/** Issue #1716: a copy of `env` without any environment-injected git config
 *  ({@link isGitConfigEnvKey}), so the command identity's inline git config is exactly
 *  what {@link commandGitTrustEnv} sets and nothing inherited can extend or renumber it. */
function stripGitConfigEnv(env: NodeJS.ProcessEnv): NodeJS.ProcessEnv {
  const out: NodeJS.ProcessEnv = {};
  for (const [k, v] of Object.entries(env)) if (!isGitConfigEnvKey(k)) out[k] = v;
  return out;
}

/**
 * Issue #1716: the git ownership trust of a Codex command. A model-authorized command runs as
 * the runner-cmd uid against the runner-owned checkout, so git's ownership check rejects it
 * ("detected dubious ownership"), and each command's HOME is a fresh private tmp, so a
 * global `safe.directory` could never persist. This is worker-controlled, PROTECTED
 * (command-line scope) config that trusts ONLY the run's canonical checkout:
 *
 *   - pair 0 sets `safe.directory` to the empty value, which RESETS every safe.directory
 *     entry read before it (system, global, including a `*` in the command HOME's
 *     .gitconfig); pair 1 then trusts the checkout alone. No wildcard, ever.
 *   - `checkoutPath` is the realpath of the worktree ({@link canonicalCheckoutPath}), which
 *     matches the canonical checkout path Git computes on the tested worker version, so a
 *     symlinked ancestor does not break the match.
 *   - Do NOT reuse git.ts gitEnv() here: it carries `safe.directory=*` plus worker-only pins
 *     (hooksPath, gc/maintenance, code-exec keys) meant for the worker's own git.
 *   - Local subprocesses of a command (gitleaks, Taskfile gate steps) inherit this through
 *     the process env; commands inside separately launched Docker containers do NOT.
 *   - Codex advice roots need none: they have no worker callbacks (#1566 native async/UTC exceptions).
 *   - It is not a worker-controlled boundary against the model: a command can still widen
 *     trust for its own single invocation with `git -c safe.directory=...`
 *     (GIT_CONFIG_PARAMETERS is read after GIT_CONFIG_COUNT).
 */
function commandGitTrustEnv(checkoutPath: string): NodeJS.ProcessEnv {
  return {
    GIT_CONFIG_COUNT: "2",
    GIT_CONFIG_KEY_0: "safe.directory",
    GIT_CONFIG_VALUE_0: "",
    GIT_CONFIG_KEY_1: "safe.directory",
    GIT_CONFIG_VALUE_1: checkoutPath,
  };
}

/** Issue #1716: the command env run() hands every command + fileop root: `env` with any
 *  environment-injected git config stripped, then {@link commandGitTrustEnv} applied LAST
 *  so nothing in `env` can override or extend it. */
export function withCommandGitTrust(env: NodeJS.ProcessEnv, canonicalCheckout: string): NodeJS.ProcessEnv {
  return { ...stripGitConfigEnv(env), ...commandGitTrustEnv(canonicalCheckout) };
}

/** Issue #1716: the checkout path the command git trust names: the realpath of the
 *  worktree, resolved ONCE at run start (git also resolves the configured value when it
 *  compares). Only the command's Landlock root, which excludes the checkout's parent, stands
 *  between a command and swapping that path: file modes do not (the clone parent is group
 *  `runner` writable, see git.ts), and modes off and best-effort may run without Landlock. Only a
 *  MISSING worktree (ENOENT, e.g. a unit-test rig's placeholder path) falls back to the
 *  lexically resolved path; any other error propagates. */
export async function canonicalCheckoutPath(worktreePath: string): Promise<string> {
  try {
    return await fs.realpath(worktreePath);
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return path.resolve(worktreePath);
    throw error;
  }
}

function commandEffectSpec(
  worktreePath: string,
  cwd: string,
  command: string,
  args: readonly string[],
  env: NodeJS.ProcessEnv,
  mode: CommandSandboxMode,
  { cacheDir, nullStdin, dockerConfigDir }: CommandSandboxOptions = {},
): CodexEffectLaunchSpec {
  const cleanupToken = randomUUID();
  const privateTmp = `/tmp/uzi-codex-command-${cleanupToken}`;
  // Issue #1598: HOME and TMPDIR always stay the per-command private tmp. Only the three
  // cache variables point into the run's shared cache, and only when one is held; without
  // one they are removed, so a command never names a cache the sandbox did not grant.
  const commandEnv: NodeJS.ProcessEnv = { ...env };
  for (const key of Object.keys(commandEnv)) if (isCommandCacheEnvKey(key)) delete commandEnv[key];
  // Issue #4416: DOCKER_CONFIG is likewise owned here: always stripped from the copied
  // variables, then set to the run's granted `.docker` only when one is passed.
  delete commandEnv.DOCKER_CONFIG;
  if (dockerConfigDir !== undefined) commandEnv.DOCKER_CONFIG = dockerConfigDir;
  if (cacheDir !== undefined) {
    commandEnv.GOMODCACHE = `${cacheDir}/gomod`;
    commandEnv.GOCACHE = `${cacheDir}/gocache`;
    commandEnv.npm_config_cache = `${cacheDir}/npm`;
  }
  return {
    identity: "command",
    command: COMMAND_SANDBOX_BIN,
    args: commandSandboxArgv(worktreePath, cwd, command, args, privateTmp, mode, { cacheDir, nullStdin, dockerConfigDir }),
    cwd: worktreePath,
    env: { ...commandEnv, HOME: privateTmp, TMPDIR: privateTmp },
    supervisorBin: SUPERVISOR_BIN,
    cleanupToken,
  };
}

/** Run a model-authorized shell effect as a registered command supervisor root.
 * On the normal path, waitChild observes the primary child's exit, then reapRoot
 * terminates remaining backgrounded descendants before the callback returns; abort/cap
 * paths also reap before returning. At the wall deadline the root is reaped before
 * {@link CommandDeadlineError} is thrown. Any other waitChild rejection also reaps first;
 * with the real launcher that reap is unclean after the supervisor's fail(), so it surfaces
 * as COMMAND_ROOT_UNREAPED with the registry poisoned (fail-closed). `wallMs` and
 * `longWallMs` are test seams; production uses 60 minutes, or 120 minutes for the
 * broker-authorized root-lead `long_running` opt-in. The command gets an empty stdin (`--stdin null`), so a
 * command that reads stdin sees EOF instead of blocking on the supervisor's open pipe. */
export function makeDefaultSpawnCommand(
  registry: ExecutionRegistry,
  launch: (spec: CodexEffectLaunchSpec, deadlineMs?: number) => Promise<CodexRootHandle>,
  reapDeadlineMs: number,
  worktreePath: string,
  commandEnv: NodeJS.ProcessEnv,
  mode: CommandSandboxMode,
  log?: Pick<Logger, "warn">,
  cache?: RunCommandCache,
  wallMs: number = DEFAULT_COMMAND_WALL_MS,
  longWallMs: number = LONG_COMMAND_WALL_MS,
  capturedMemory?: CapturedMemoryContext,
  dockerConfigDir?: string,
): SpawnCommandSeam {
  return async (argv, opts): Promise<SpawnCommandResult> => {
      const effectiveWallMs = opts.long_running === true ? longWallMs : wallMs;
      const originalDeadline = opts.deadlineAt;
      if (originalDeadline !== undefined && (!Number.isFinite(originalDeadline) || Date.now() >= originalDeadline)) {
        throw new CommandDeadlineError(effectiveWallMs, false);
      }
      const deadlineAbort = new AbortController();
      let deadlineExpired = false;
      let cancelCacheReservation: (() => void) | undefined;
      const timer = originalDeadline === undefined ? undefined : setTimeout(() => {
        deadlineExpired = true;
        deadlineAbort.abort();
      }, Math.min(originalDeadline - Date.now(), 2_147_483_647));
      const commandSignal = originalDeadline === undefined ? opts.signal
        : AbortSignal.any([deadlineAbort.signal, ...(opts.signal ? [opts.signal] : [])]);
      try {
      if (capturedMemory && isBrokerModelCommand(opts.modelCommand)
        && !isBrokerModelCommand(opts.modelCommand, capturedMemory)) throw new Error("memory command context binding mismatch");
      if (capturedMemory && isBrokerModelCommand(opts.modelCommand, capturedMemory)
        && (!capturedMemory.commands.isCurrent(capturedMemory.context, capturedMemory.flight, capturedMemory.lifecycleRevision)
          || !capturedMemory.commands.admitsCommands(capturedMemory.context))) throw new Error("captured memory admission closed");
      const [cmd, ...rest] = argv;
      // Issue #3675: the reservation wraps the REAL launch, so a launch that never reaches it (a
      // pre-spawn abort or deadline, a refused registry reservation) ends as a cancel, not unclean.
      const withCache = cacheForLaunch(cache, launch);
      cancelCacheReservation = withCache.cancel;
      const boundedLaunch: typeof launch = originalDeadline === undefined ? withCache.launch : (spec, startupMs) => {
        if (opts.signal?.aborted) throw new Error("command aborted before launch");
        if (Date.now() >= originalDeadline) throw new CommandDeadlineError(effectiveWallMs, false);
        return withCache.launch(spec, Math.max(1, Math.min(startupMs ?? reapDeadlineMs, originalDeadline - Date.now())));
      };
      const launched = await launchRegisteredEffectRoot(
        registry,
        boundedLaunch,
        commandEffectSpec(worktreePath, opts.cwd ?? worktreePath, cmd ?? "/bin/sh", rest, opts.env ?? commandEnv, mode, { cacheDir: withCache.dir, nullStdin: true, dockerConfigDir }),
        reapDeadlineMs,
        "command",
        log,
      );
      let memory: Awaited<ReturnType<typeof enrollMemoryCommand>>;
      try {
        memory = await enrollMemoryCommand(capturedMemory, opts.modelCommand, registry, launched.root, launched.handle, reapDeadlineMs, commandSignal);
      } catch (error) {
        const reaped = await boundedCommandWait(registry.reapRoot(launched.root, reapDeadlineMs), reapDeadlineMs);
        if (!reaped.ok) throw new Error(COMMAND_ROOT_UNREAPED);
        if (deadlineExpired && !opts.signal?.aborted) throw new CommandDeadlineError(effectiveWallMs);
        throw error;
      }
      let stdout = "";
      let stderr = "";
      let capturedBytes = 0;
      let killedAtCap = false;
      let capResolve!: () => void;
      const capTrip = new Promise<void>((resolve) => { capResolve = resolve; });
      // Accumulate up to MAX_COMMAND_CAPTURE_BYTES combined across BOTH streams. On the
      // chunk that would cross the cap, keep only the byte-bounded prefix, mark the capture
      // truncated, and SIGKILL the child (an unbounded producer cannot be allowed to OOM the
      // worker). A later chunk is dropped once truncated. The child is killed AT the cap.
      const accumulate = (chunk: string, onto: "stdout" | "stderr"): void => {
        if (killedAtCap) return;
        const remaining = MAX_COMMAND_CAPTURE_BYTES - capturedBytes;
        const chunkBytes = Buffer.byteLength(chunk, "utf8");
        if (chunkBytes <= remaining) {
          capturedBytes += chunkBytes;
          if (onto === "stdout") stdout += chunk;
          else stderr += chunk;
          return;
        }
        // The chunk crosses the cap: keep the byte-bounded prefix only, then kill.
        let prefix = Buffer.from(chunk, "utf8").subarray(0, remaining).toString("utf8");
        // A byte slice can end mid-codepoint; Buffer.toString would replace that
        // suffix with a three-byte U+FFFD and exceed a 1-2 byte remainder. Trim the
        // decoded suffix until its encoded form is within the hard byte budget.
        while (Buffer.byteLength(prefix, "utf8") > remaining) prefix = prefix.slice(0, -1);
        if (onto === "stdout") stdout += prefix;
        else stderr += prefix;
        capturedBytes = MAX_COMMAND_CAPTURE_BYTES;
        killedAtCap = true;
        capResolve();
      };
      launched.handle.transport.stdout?.setEncoding("utf8");
      launched.handle.transport.stdout?.on("data", (c: string) => accumulate(c, "stdout"));
      launched.handle.transport.stderr?.setEncoding("utf8");
      launched.handle.transport.stderr?.on("data", (c: string) => accumulate(c, "stderr"));
      const ended = (stream: Readable | null): Promise<void> => new Promise((resolve) => {
        if (!stream || stream.readableEnded || stream.destroyed) { resolve(); return; }
        stream.once("end", resolve);
        stream.once("close", resolve);
      });
      const outputEnded = Promise.all([
        ended(launched.handle.transport.stdout),
        ended(launched.handle.transport.stderr),
      ]);

      let onAbort: (() => void) | undefined;
      const aborted = new Promise<"aborted">((resolve) => {
        if (commandSignal?.aborted) resolve("aborted");
        else if (commandSignal) {
          onAbort = () => resolve("aborted");
          commandSignal.addEventListener("abort", onAbort, { once: true });
        }
      });
      const remainingWallMs = originalDeadline === undefined ? effectiveWallMs : Math.max(0, Math.min(effectiveWallMs, originalDeadline - Date.now()));
      const terminal = (remainingWallMs <= 0 ? Promise.resolve({ kind: "deadline" as const })
        : launched.handle.waitChild(remainingWallMs).then((result) => ({ kind: "exit" as const, code: result.code })))
        .catch((error: unknown) => (error instanceof SupervisedChildExitTimeoutError ? { kind: "deadline" as const } : { kind: "failed" as const, error }));
      const ordinary = Promise.race([
        terminal,
        aborted.then(() => ({ kind: "aborted" as const })),
        capTrip.then(() => ({ kind: "cap" as const })),
      ]);
      const first = await Promise.race([
        ordinary,
        ...(memory ? [memory.outcome.then((result) => ({ kind: "memory" as const, result }))] : []),
      ]);
      // A pressure outcome conveys tool feedback, never ordinary disposal authority.
      // Keep this root owned in the foreground until exit, abort, cap or wall deadline.
      const cleanupReason = first.kind === "memory" ? await ordinary : first;
      if (onAbort && commandSignal) commandSignal.removeEventListener("abort", onAbort);
      let cleanupError: unknown;
      let reaped = false;
      try {
        const result = await (memory?.reap() ?? boundedCommandWait(registry.reapRoot(launched.root, reapDeadlineMs), reapDeadlineMs));
        reaped = result.ok;
        if (!result.ok) cleanupError = new Error(COMMAND_ROOT_UNREAPED);
      } catch (error) {
        registry.poison({ category: "protocol", message: "command cleanup completion unconfirmed" });
        cleanupError = error;
      }
      memory?.recordDisposal(reaped);
      try { await boundedCommandWait(outputEnded, reapDeadlineMs); } catch (error) { cleanupError ??= error; }
      const prepared = memory?.preparedOutcome();
      let memoryPressure = first.kind === "memory" ? first.result : undefined;
      try {
        if (!memoryPressure && prepared) memoryPressure = await boundedCommandWait(prepared, reapDeadlineMs);
      } finally {
        if (reaped) memory?.unregister();
      }
      if (memoryPressure) return { code: COMMAND_CAPTURE_KILLED_CODE, stdout, stderr, memoryPressure };
      if (cleanupError) throw cleanupError;
      if (cleanupReason.kind === "aborted" && deadlineExpired && !opts.signal?.aborted) throw new CommandDeadlineError(effectiveWallMs);
      if (cleanupReason.kind === "aborted" || (cleanupReason.kind === "deadline" && opts.signal?.aborted)) throw new Error("command aborted");
      if (cleanupReason.kind === "deadline") throw new CommandDeadlineError(effectiveWallMs);
      if (cleanupReason.kind === "failed") throw cleanupReason.error;
      return {
        code: cleanupReason.kind === "cap" || killedAtCap ? COMMAND_CAPTURE_KILLED_CODE : cleanupReason.code,
        stdout,
        stderr,
      };
      } finally {
        if (timer !== undefined) clearTimeout(timer);
        // A no-op once the launch ran; otherwise the reservation never became a root.
        cancelCacheReservation?.();
      }
  };
}

/** The production effect-root launcher: the real M3a supervisor via `launchCodexEffectRoot`,
 *  with the caller's deadline as the `started` deadline. */
const productionEffectLaunch: EffectLaunch = (spec, deadlineMs, startupCleanup) =>
  launchCodexEffectRoot(spec, { ...(deadlineMs === undefined ? {} : { deadlines: { started: deadlineMs } }), startupCleanup });

/**
 * TEST SEAM (issue #1769 m3) — NOT called by production code. Builds the same boundary-process
 * spawner {@link CodexExecutor} wires into `createCodexExecutionSafety` (`makeBoundaryProcessSpawner`,
 * with an optional run command cache), so a fixture can drive a REAL boundary scope: a `command`
 * identity request launches `commandEffectSpec(request.cwd, request.cwd, …)` (the command
 * sandbox rooted at the request's cwd, under the supervisor), a `worker_pat` one launches the
 * plain supervised spec, and both register as `boundary_action` roots.
 *
 * `launch` defaults to the production launcher (the real supervisor + command sandbox); a unit
 * test may inject a fake. A fixture passes the result as `createCodexExecutionSafety`'s
 * `spawnProcess`, then scopes `GitCache.withBoundaryProcessSpawner` to
 * `(p) => safety.spawnBoundaryProcess(permit, p)` inside `safety.withBoundary(...)`, exactly as
 * the runner does.
 */
export function boundaryProcessSpawnerForTest(
  mode: CommandSandboxMode,
  launch: EffectLaunch = productionEffectLaunch,
  log?: Pick<Logger, "warn">,
  cache?: RunCommandCache,
): SpawnBoundaryProcessSeam {
  return makeBoundaryProcessSpawner(launch, mode, log, cache);
}

function makeBoundaryProcessSpawner(
  launch: EffectLaunch,
  mode: CommandSandboxMode,
  log?: Pick<Logger, "warn">,
  cache?: RunCommandCache,
): SpawnBoundaryProcessSeam {
  return async (request: BoundaryProcessRequest, deadlineMs: number, startupCleanup): Promise<SpawnedBoundaryProcess> => {
    if (isClosedReaperRequest(request)) {
      const handle = await launchCodexReaperRoot(request, { deadlines: { started: deadlineMs }, startupCleanup });
      return { root: registeredRoot(handle, "boundary_action", log),
        stdin: handle.transport.stdin, stdout: handle.transport.stdout, stderr: handle.transport.stderr,
        waitChild: deadline => handle.waitChild(deadline) };
    }
    const [command, ...args] = request.argv;
    if (!command) throw new Error("boundary process argv is empty");
    // Issue #1598: a command-identity boundary process (a post-run durability sink) uses the
    // run's cache like any command; a worker_pat one never does.
    const withCache: { dir?: string; launch: EffectLaunch; cancel: () => void } =
      request.identity === "command" && !isCaptureRequest(request)
        ? cacheForLaunch(cache, launch) : { launch, cancel: () => undefined };
    let handle: CodexRootHandle;
    try {
      const spec: CodexEffectLaunchSpec = request.identity === "command"
        ? commandEffectSpec(request.cwd, request.cwd, command, args, request.env, mode, { cacheDir: withCache.dir })
        : {
            identity: "worker_pat",
            command,
            args,
            cwd: request.cwd,
            env: request.env,
            supervisorBin: SUPERVISOR_BIN,
          };
      bindCaptureLaunch(request, spec, mode);
      handle = await withCache.launch(spec, deadlineMs, startupCleanup);
    } finally {
      // A no-op once the launch ran; otherwise the reservation never became a root.
      withCache.cancel();
    }
    // stderr is consumed by GitCache for all boundary processes. The provider
    // adapter below drains its otherwise-unused stderr independently.
    return {
      root: registeredRoot(handle, "boundary_action", request.identity === "command" ? log : undefined),
      stdin: handle.transport.stdin,
      stdout: handle.transport.stdout,
      stderr: handle.transport.stderr,
      waitChild: async (deadlineMs) => handle.waitChild(deadlineMs),
    };
  };
}

/** Adapt the real M3a launcher for a PROVIDER root. Builds the launcher-fixed spec (the
 *  pinned binary/supervisor/argv) under APP-SERVER AUTH — the launcher emits the production
 *  config and injects NO env credential; the credential enters over the login RPC — launches,
 *  and adapts the {@link CodexRootHandle} into a registry-ownable {@link RegisteredRoot} + the
 *  app-server transport. DARK: never run in tests (a fake `launchProviderRoot` is injected). */
async function defaultLaunchProviderRoot(
  spec: CodexLaunchRootSpec,
  authMode: CodexAppServerAuthMode,
  openAIBaseUrlForTest?: string,
  redactDiagnostic?: (s: string) => string,
  launch: typeof launchCodexRoot = launchCodexRoot,
): Promise<CodexLaunchRootResult> {
  // Keep deadline arming native here; test timer dependencies never come from claims or config.
  const launcherDeps: LauncherDeps = {
    ...(openAIBaseUrlForTest === undefined ? {} : { appServerAuthOpenAIBaseUrlForTest: openAIBaseUrlForTest }),
    ...(redactDiagnostic === undefined ? {} : { redactDiagnostic }),
  };
  const handle = await launch({
    ownedDataRoot: spec.ownedDataRoot,
    // No credentialValue: the token flows over `account/login/start`, never the launcher env.
    ...(spec.providerBinding ? { providerBinding: spec.providerBinding, ...(spec.codexExtraCa ? { codexExtraCa: spec.codexExtraCa } : {}) } : { provider: {
      name: spec.provider.name,
      baseUrl: spec.provider.baseUrl,
      envKey: spec.provider.envKey,
    } }),
    model: spec.model,
    codexBin: CODEX_BIN,
    supervisorBin: SUPERVISOR_BIN,
    kind: "provider",
    childArgv: [...PROVIDER_CHILD_ARGV],
    cwd: spec.cwd,
    useAppServerAuth: true,
    authMode,
    // The run lane enables the code-mode execution host; the intended models route their
    // tool calls through code-mode, and the host is authority-free (environments:[] +
    // untrusted project + broker-mediated callbacks). Subagent threads that run on this same
    // app-server share the host.
    codeModeHost: true,
    seedSession: spec.seedSession,
  }, launcherDeps);
  const stdout = handle.transport.stdout;
  const stdin = handle.transport.stdin;
  if (!stdout || !stdin) throw new TrustedExecutionRefusal("codex provider root is missing a stdio transport channel");
  // Provider stderr is never model-visible or logged, but it must be drained: an
  // unread pipe can fill and deadlock the app-server before the registry can reap it.
  handle.transport.stderr?.resume();
  const transport = createCodexTransport({ inbound: stdout, outbound: stdin });
  const root = registeredRoot(handle, "provider");
  return { root, transport, supervisorPid: handle.supervisorPid ?? -1 };
}
