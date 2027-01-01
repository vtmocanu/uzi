// The Claude Agent SDK executor (PRD #4 M3 + M4). Replaces the M2 stub behind the
// same `Executor` interface, so the runner's claim → worktree → work → report
// state machine is unchanged; only the "work" step drives a real agent.
//
// M4 turns the single M3 turn into the full workflow: a PLANNING turn whose plan
// is gated on human approval (ctx.gatePlan), then an implement⇄review LOOP of
// resumed turns (bottega's model — no mid-turn injection), capped at
// RUN_MAX_ITERATIONS, exiting when the lead calls `signal_done`. Follow-up
// corrections are injected between turns via SDK session resume. Cancel aborts
// the current turn's subprocess group. The WORKER performs the branch push + MR
// after this returns; the executor never holds a credential.
//
// Every agent subprocess spawned across the run's turns is group-killed before
// this returns (killAgentTree, run() finally) — the DONE path, not just a
// watchdog/cancel trip — so an agent-backgrounded process can never survive to
// read the PAT out of the worker's git-push subprocess env (M4 audit B1).
//
// Everything that touches the network is behind an injectable `queryFn` (default
// = the SDK's `query`). Tests pass a fake that returns a controllable message
// stream, so the gate, the loop, the guardrails, sparse env, session/resume, and
// watchdogs are all provable with NO live Anthropic session and NO real token
// (testing-credentials policy). The plan/done signals are observed from that
// stream (see signals.ts), so a scripted fake proves them without a live SDK.

import { PhaseSwitchUnverifiedError } from "./phase-switch-unverified.js";
import { isParkAnswer, parkRunEnabled, parkRunEligible, PARK_RUN_CONTINUATION } from "./park-run.js";
import { chunkedTimeout } from "./chunked-timeout.js";
import { TrustedExecutionRefusal } from "./trusted-execution-refusal.js";
import { ClaudeCommandLane, GuardedCommandUnconfirmedError, GUARDED_LANE_JOIN_MS } from "./claude-command/lane.js";
import { buildGuardedCommandServer } from "./claude-command/server.js";
import { GUARDED_COMMAND_SERVER, GUARDED_COMMAND_TOOL, shapeGuardedGrants, type UnavailableRole } from "./claude-command/grants.js";
import type { CapturedMemoryContext } from "./codex/broker.js";
import { checkedImplementationContext, nextAutomaticRound, PLAN_CHECK_UNMENTIONED_NOTE, validateCheckedPlanBundle } from "./checked-plan.js";
import { recordRoot, type RecordedRoot, type StartTimeReader } from "./worker-spawn-mark.js";
import { scopeCapAtBoundary, scopeCapAtDone, scopeSteerAckPayload } from "./scope-cap.js";
import fs from "node:fs/promises";
import path from "node:path";
import type {
  Options as SdkOptions,
  SDKMessage,
  SpawnOptions,
} from "@anthropic-ai/claude-agent-sdk";
import { buildCIEvidenceServer, CI_EVIDENCE_SERVER, ciEvidencePrompt, withCIEvidenceAgents } from "./ci-evidence-tools.js";
import type { Executor, ExecutorResult, InPlaceSwitchSite, RunContext, SecretRemediationDecision, WallParkOutcome, WallParkRefresh } from "./executor.js";
import type { Logger } from "./log.js";
import { leadEffortIsBuiltin, resolveLeadRequest, type LeadRequest, type PhaseEntry } from "./lead-config-report.js";
import { toLeadObservation } from "./runtime-observation.js";
import { assertRunEnvDeliverable, buildSdkEnv, sdkRunEnvInjected, type SdkCredential } from "./sdk-env.js";
import { runEnvDropText } from "./run-env-inject.js";
import { buildRunEnvBlock } from "./run-env-prompt.js";
import { assertAgentModelsMapped, isGatewayLimitStatus, PROVIDER_GATEWAY_LIMIT, providerEffortNoticeOnce, providerEffortOff, resolveProviderModel, sdkCredentialFromBinding, stripProviderCost, type ProviderEffortNotice } from "./provider-binding.js";
import { startDepsInstall, reportDepsInstall, safeDirLabel } from "./js-deps-provision.js";
import { makeProgressObserver } from "./milestone-progress-observer.js";
import type { DockerWiring } from "./docker-wiring.js";
import { provisionTools } from "./provision.js";
import { provisionRunTools, removeProvisionDir } from "./provision-run.js";
import {
  installJsDeps,
  DETAIL_NO_LOCKFILE,
  type JsDepsInstall,
  type JsDepsResult,
} from "./js-deps.js";
import {
  applySubagentModelOverride,
  applyProviderSubagentEffort,
  fillSubagentEffort,
  pinnedSubagentEfforts,
  assembleAgents,
  planTurnSubagents,
  selectSubagents,
  subagentWriteCapabilities,
} from "./agents.js";
import {
  planAgentSource,
  resolveAgentSelection,
  seedAgentSelection,
  gateVerdictSelection,
  type AgentSelectionParse,
  type AgentSource,
  type AskUserQuestion,
  type ClaimConfig,
  type Milestone,
  type MilestoneProgress,
  type Proposal,
} from "./protocol.js";
import {
  buildCIFixPlanPrompt,
  buildImplementPrompt,
  type ImplementPromptInput,
  selectPriorOwnerHistory,
  interruptedCallsNote,
  buildLeadSystemPrompt,
  buildPlanPrompt,
  buildRepoInstructionsContext,
  buildRevisePlanPrompt,
  buildAutomaticRevisionPrompt,
  renderPlanApprovalAdvice,
  buildSelfImprovePlanPrompt,
  dockerScratchResumeNote,
  isNotCodePlan,
} from "./prompt.js";
import { isRunSummaryKind, resolveRunKind } from "./run-kind.js";
import { isDecisionsMemoKind } from "./decisions-memo.js";
import { dropRunCaches, type RunCacheDropResult } from "./run-caches.js";
import { defaultEnvProbeSpawner, environmentFactsSummary, runEnvProbe, type EnvFacts, type EnvProbeSpawner } from "./env-probe.js";
import { readRepoInstructions } from "./repo-instructions.js";
import {
  buildPreToolUseHook,
  buildPathGuardHook,
  buildAgentGuardHook,
  buildSendMessageAliasHook,
  NESTED_AGENT_TOOL,
  SEND_MESSAGE_TOOL,
} from "./guardrails.js";
import {
  buildSignalMcpServer,
  SIGNAL_SERVER_NAME,
  type PrSummaryClaim,
} from "./signals.js";
import { classifyLimitEvidence, classifySpendLimitTerminal, LimitReachedError, SpendLimitHoldError } from "./limit.js";
import { PauseNowSignal, CredentialSwitchSignal, PLAN_APPROVAL_TIMEOUT_REASON, MAX_FOLLOW_UP_BATCH_RUNES, followUpRunes, type PlanVerdict } from "./steering.js";
import { DiskParkSignal } from "./cache-cap.js";
import { MaintenanceBudget, RetainedSwitchSettlement } from "./maintenance-budget.js";
import { type RunProcessOps, type RunProcessReap, type RunProcessScan, defaultRunProcessOps } from "./run-procs.js";
export type { RunProcessOps } from "./run-procs.js";
import { buildMemoryServer, MEMORY_SERVER_NAME } from "./memory-tools.js";
import { buildForgeToolsServer, FORGE_SERVER_NAME } from "./forge-tools.js";
import { buildFindingsToolsServer, FINDINGS_SERVER_NAME } from "./findings-tools.js";
import { isTransientStatus, type PlanCrossCheckFindings, type WorkerClient } from "./client.js";
import type { McpSdkServerConfigWithInstance } from "@anthropic-ai/claude-agent-sdk";
import { describeSkillDrop, qualifiedSkillName, type SkillDrop } from "./skills-plugin.js";
import { prepareSkillPlugin, resolveSkillCaps } from "./skills-run.js";
import { killProcessGroup, killProcessGroupOnly, processGroupPresent, spawnDetached } from "./sdk-spawn.js";
import { defaultQueryFn, providerErrorMessage } from "./sdk-messages.js";
import { ClaudeHarness, claudeTurnEffortDecision, type ClaudeTurnConfig } from "./claude-harness.js";
import { RunTurnReducerImpl } from "./harness-reducer.js";
import { describePluginErrors, REASON_SKILLS_PLUGIN_LOAD_FAILED, type PluginLoadError } from "./plugin-errors.js";
import type {
  HarnessRateLimit,
  HarnessTerminal,
  RunTurnReducer,
  RunTurnRequest,
  TurnStreamEnd,
} from "./harness.js";
import { evidencesModelProcessing } from "./harness.js";
import { RESUME_LINEAGE_BREAK_EVENT } from "./harness-messages.js";
import { isResumeTranscriptIncompatible, ResumeTranscriptRefusedError } from "./sdk-session.js";
import { PlanRejectedError, PlanRevisionReplacedError, SecretRemediationStoppedError, stampPrSummaryHead } from "./executor.js";
import { emitPlanMissingNotice, isProseOnlyPlanTurn, PLAN_MISSING_NUDGE, REASON_PLAN_MISSING, resolvePlanMissing } from "./plan-missing.js";
import { errMessage } from "./util.js";
import { assertResidueQuarantineOpen } from "./residue-quarantine.js";
import { uidSplitActive } from "./runner-uid.js";
import { isSeededOwnerPlan } from "./seeded-plan.js";
import { redactPlanSummary, SummaryRunner, type PlanSummaryResult } from "./summary-runner.js";
import { resolvePrdInput, type PrdInput } from "./prd-link.js";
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
} from "./completion-attempt.js";

// Fallbacks used only when the claim omits `config`. Wire units are SECONDS
// (PRD §Configuration); converted to ms at the timer.
// PRD #122 M2: this and DEFAULT_MAX_ITERATIONS are the SINGLE-milestone / global
// defaults. On a milestone-structured run the server scales the effective budget by
// milestone count (Decisions 5/5b) and serves the scaled numbers — on the claim config
// for a resume, on the per-iteration state-report ACK for a fresh run — which the loop
// applies over these. A small/medium-repo run with no milestones keeps these base values;
// the server also applies a large-repo floor.
const DEFAULT_RUN_TIMEOUT_SECONDS = 6 * 60 * 60; // 6h, mirrors the server RUN_TIMEOUT default
const DEFAULT_IDLE_TIMEOUT_SECONDS = 10 * 60; // 10m
const DEFAULT_MAX_ITERATIONS = 5; // PRD: RUN_MAX_ITERATIONS default 5 (single-milestone)
// PRD #41: the plan-revision cap (PLAN_MAX_REVISIONS, default 3). The server also
// enforces it at submit time (rejects the 4th revise), so the worker counter is a
// belt-and-suspenders guard that rarely trips.
const DEFAULT_MAX_REVISIONS = 3;
// PRD #72 M4: transport clamp on a declared PRD path. Mirrors
// `prdpath.MaxPathLen` (api/internal/prdpath), which is the AUTHORITY — this
// copy only keeps an absurd string off the wire. Keep the two in step.
const PRD_DONE_PATH_MAX_LEN = 512;

// Static (content-free) failure reasons — safe to persist as failure_reason.
const REASON_WALL = "run exceeded its wall-clock timeout";
const REASON_IDLE = "run stalled: no agent activity within the idle timeout";
const REASON_CANCELLED = "run cancelled";
// Issue #2471: the trip reason of a typed carrier (RunDrive.tripError). The carried error, not this
// text, is what the turn throws.
const REASON_MEMORY_AUTHORITY_LOST = "worker memory authority lost";
/** Issue #2471: budget for the guarded command lane to dispose and confirm every live command
 *  at a turn end: the lane's own join budget (worst-case abort cleanup of 42 s plus margin; see
 *  worstCaseAbortJoinMs in claude-command/lane.ts, pinned by a unit test). */
const GUARDED_LANE_QUIESCE_MS = GUARDED_LANE_JOIN_MS;
// PRD #1190 M2: the internal trip reason for a `now` pause abort. Never a failure_reason — it
// is converted to a thrown PauseNowSignal at every driveTurn throw site (tripError), which the
// implement loop's turn catch takes to the pause-park path, so it never reaches a `failed`
// report as text. DISTINCT from REASON_CANCELLED so the two aborts do not collide.
const REASON_PAUSE_NOW = "run paused (now)";
// PRD #1247 M5b: the internal trip reason for a held-state CREDENTIAL SWITCH abort. Never a
// failure_reason — tripError converts it to a thrown CredentialSwitchSignal at every driveTurn
// throw site, which propagates through the implement loop's turn catch to the runner's release
// state machine (enterCredentialSwitch), so it never reaches a `failed` report as text. DISTINCT
// from REASON_CANCELLED and REASON_PAUSE_NOW so the three aborts never collide.
const REASON_CREDENTIAL_SWITCH = "run released for a credential switch";
// Exported so the runner's failed-report site can map it to a fail_origin
// (PRD #69 M7a): a missing Anthropic token is a credential_unavailable failure.
export const REASON_NO_TOKEN = "no Anthropic OAuth token was provided for this run";
/** PRD #4320 D8: a credential switch on a provider-bound run is refused (the run fails; no OAuth token is injected). */
const REASON_PROVIDER_SWITCH_REFUSED = "provider_credential_switch_refused: a provider-bound run cannot switch credentials";
/** PRD #3252: a Claude planning model is set but nothing resolves the implementation model. */
const REASON_PLAN_MODEL_WITHOUT_IMPLEMENT_MODEL =
  "unsupported phase configuration: a Claude planning model is set but no implementation model resolves; set an implementation (worker) model, or clear the Claude planning model";
const REASON_NO_PLAN =
  "the agent ended the planning turn without submitting a plan";
/** PRD #88 M4: the lead kept asking instead of planning. Distinct from
 *  REASON_NO_PLAN so an operator reading a failed run can tell "it never produced a
 *  plan" from "it produced only questions" — different problems with different fixes. */
const REASON_NO_PLAN_AFTER_CLARIFICATION =
  "the agent kept asking clarifying questions without ever submitting a plan";
const REASON_MAX_ITERATIONS =
  "run reached its milestone-scaled implement/review iteration budget without completing";
// PRD #390 M3 (K=2 from the D-log): consecutive work-turn misses (a milestone-bearing
// run left with NO milestone in progress) before the loop emits a feed-only status so a
// silently-non-reporting lead becomes observable. Enforcement is bounded and never fails
// the run.
const PROGRESS_MISS_LIMIT = 2;
// Issue #281: consecutive work turns that are unchanged-tree + no-subagent + verbatim-
// repeated lead response before the loop stops early rather than exhausting the budget.
// First such turn = streak 1; each identical repeat +1; so this many trips on the
// initial turn + (STALL_LIMIT-1) repeats. Conservative: any progress resets the streak.
// Static, content-free (safe to persist as failure_reason). The lead's actual refusal
// is already on the run feed as its per-turn text messages, which this references.
const REASON_NO_PROGRESS =
  "the lead declined the task and made no progress: it repeated the same response with no new commits, no working-tree changes, and no subagent activity across consecutive iterations. Stopped early rather than exhausting the iteration budget; see the lead's response on the run feed.";
// issue #1197 (D-RC2b): bounded, budget-safe in-process retries on a POSITIVELY-EMPTY
// SDK turn (0 turns, no model activity, no plan/questions/done); issue #3179 adds the
// event-free stream (no events, no terminal) to the same bound. Apart from that, ONLY a
// positively-empty RETURN is retried — a genuine wall/idle/cancel trip (state.tripReason) wins first, and
// a turn with MISSING metrics (numTurns undefined) is never treated as empty.
const EMPTY_TURN_MAX_RETRIES = 2;
// Base in-process backoff between empty-turn retries, MULTIPLIED by the attempt number
// (2s, 4s, …). Deliberately small — SECONDS — because the LONG backoff is the
// server-owned recovery_wait park (D-RC2c); this only smooths a transient blip. The
// wait is budget-accounted (debited from the wall) and cancel-safe (polled in slices).
const EMPTY_TURN_BACKOFF_BASE_MS = 2_000;
// The cancel-poll / budget-debit slice length for the between-retry backoff sleep. The
// backoff sleeps in slices this long so a cancel is observed (and the wall debited)
// promptly rather than only at the end of a multi-second wait.
const EMPTY_TURN_BACKOFF_SLICE_MS = 250;

/**
 * A transient failure persisted after bounded in-process retries: escalate to the worker's
 * `recovery_wait` park (runner.ts `handleRecoveryExhausted`), which captures and verifies the
 * local restore point BEFORE reporting a promotable, resumable park, never a work-destroying
 * terminal `failed`. Two producers:
 *  - the Claude lane, {@link SdkExecutor.driveTurnWithEmptyRecovery} (issue #1197 D-RC2b): a
 *    POSITIVELY-EMPTY SDK turn (0 turns, no model activity, no plan/questions/done), a
 *    transient provider error that persisted, or (issue #3179) a stream that ended with no
 *    events and no terminal at all;
 *  - the Codex lane, `CodexExecutor.driveTurnWithWallPark` (issue #2099): a turn that kept
 *    failing with a transient provider classification after its bounded same-thread retries,
 *    or an eligible measured idle turn: zero model-processing evidence (#3462, #3466),
 *    or productive evidence under the negotiated Codex idle-stall contract.
 *    Human revision silence is consumed by its in-flight driver, never the ordinary recovery park.
 *
 * Except for eligible measured Codex idle, wall/idle/cancel/pause interruptions keep their
 * existing terminal/cancelled/paused outcome. It is never thrown on the Claude lane for a turn that RAN but
 * did not submit a plan (that stays REASON_NO_PLAN). A distinct typed error is what lets the
 * runner catch route it to the non-terminal park instead of the generic failure path.
 */
export class TransientRecoveryError extends Error {
  /** PRD #1733: true when the final attempt failed with a transient provider error, or
   *  measured zero-evidence Codex idle retained a transient provider retry. The runner types the recovery_wait park `provider_outage` from this alone; the
   *  empty-turn and gate-recovery throws stay unmarked. */
  public readonly providerOrigin: boolean;
  /** Measured Codex idle provenance; may coexist with providerOrigin for revision recovery. */
  public readonly idleStallKind?: "zero_evidence" | "productive";
  /** Original idle trip retained by identity for unsupported revision recovery. */
  public readonly originalIdle?: Error;
  /** Session resolved by the final failed attempt; undefined means resume no session. */
  public readonly sessionId?: string;
  constructor(
    message = "the model returned a positively-empty result (0 turns, no activity) after bounded in-process retries",
    opts: { providerOrigin?: boolean; sessionId?: string; idleStallKind?: "zero_evidence" | "productive"; originalIdle?: Error } = {},
  ) {
    super(message);
    this.name = "TransientRecoveryError";
    this.providerOrigin = opts.providerOrigin === true;
    this.idleStallKind = opts.idleStallKind;
    this.originalIdle = opts.originalIdle;
    this.sessionId = opts.sessionId;
  }
}

/**
 * issue #1088: a single Anthropic SDK turn ended in a TRANSIENT provider error
 * (429/500/502/503/529/overloaded, a status-less transport api error, or a 403 Cloudflare
 * edge block page, issue #4271). Thrown on
 * driveTurn's failed-terminal throw-path (in place of materializing the generic
 * `Error(provider error: …)`), caught by {@link SdkExecutor.driveTurnWithEmptyRecovery}
 * which retries it with the existing bounded in-process backoff and, on a sustained
 * outage, escalates to {@link TransientRecoveryError} → the `recovery_wait` park —
 * NEVER a work-destroying terminal `failed`. `status` and `sessionId` ride so the park
 * preserves the session lineage on the throw path (the clean path carries it via
 * `turn.sessionId`). `sessionId` is the session this turn actually ran (per-turn, never
 * the once-per-run first-session latch; issue #1666); undefined = start fresh. The default
 * message is composed like the materialize provider message (readable, contains the status,
 * never "success").
 */
export class ProviderTransientError extends Error {
  public readonly status?: number | null;
  public readonly sessionId?: string;
  constructor(
    message = providerErrorMessage(undefined, undefined),
    status?: number | null,
    sessionId?: string,
  ) {
    super(message);
    this.name = "ProviderTransientError";
    this.status = status;
    this.sessionId = sessionId;
  }
}

// issue #1656: in-process resumes of a turn whose SDK CLI died from a FOREIGN SIGTERM/SIGKILL,
// counted per turn on their own counter (provider and empty-turn retries never extend it). Small
// on purpose: a self-inflicted kill can recur on resume, so this never joins the uncapped
// recovery_wait park; exhaustion fails the run exactly as before.
const CLI_SIGNAL_DEATH_MAX_RETRIES = 2;

/** Issue #4201: the lineage-break reason when a resume is refused after an applied in-place switch. */
const CREDENTIAL_SWITCH_RESUME_REFUSED = "credential_switch_resume_refused";
/** Issue #4201: prepended to the prompt of the one fresh-session restart, which has lost the session's history. */
const resumeRefusedPromptNote = (issuesMode?: boolean): string =>
  "Note: your earlier session could not be resumed after a credential switch, so this is a fresh session " +
  "in the same working directory. Your work so far is in the tree and the branch; " +
  `the ${issuesMode ? "plan accepted for implementation" : "approved plan"} is ` +
  "restated below, so check the current state of the tree against it before continuing.\n\n";
/** Issue #5065: the planning-phase variant; a plan turn has no plan to re-read yet. */
const RESUME_REFUSED_PLAN_PROMPT_NOTE =
  "Note: your earlier session could not be resumed after a credential switch, so this is a fresh session " +
  "in the same working directory. Your work so far is in the tree; re-read the task and the current state " +
  "of the repository before planning.\n\n";
// issue #1656: how long, and how often, to poll for a dead CLI's process group to be gone
// after the group SIGKILL, before a resume. Past the deadline the run fails closed.
const CLI_GROUP_REAP_CONFIRM_MS = 1_000;
const CLI_GROUP_REAP_POLL_MS = 25;

/**
 * issue #1656: the SDK CLI child died from a foreign SIGTERM/SIGKILL (or exited 143/137) with
 * no uzi trip pending. Thrown from driveTurn's catch and resumed in-process on the same session
 * by {@link SdkExecutor.driveTurnWithEmptyRecovery}. `sessionId` is the session to resume: the
 * one THIS turn ran, else the requested one when no init reported a fresh session, else none; `pid` is the dead CLI's pid (its process-group id), whose group must be
 * confirmed gone before any resume; `death` names the signal
 * or exit code (never the SDK's stderr tail) for the feed notice; `original` is the SDK's own
 * error, rethrown unchanged when the resume is not possible or its bound is spent, so the run
 * fails exactly as it did before.
 */
class CliSignalDeathError extends Error {
  public readonly original: Error;
  public readonly death: string;
  public readonly sessionId?: string;
  public readonly pid?: number;
  constructor(original: Error, death: string, sessionId?: string, pid?: number) {
    super(original.message);
    this.name = "CliSignalDeathError";
    this.original = original;
    this.death = death;
    this.sessionId = sessionId;
    this.pid = pid;
  }
}

/**
 * issue #3179: a Claude turn whose harness stream ended cleanly with NO events at all and no
 * terminal (an empty iterator, e.g. the CLI exiting before emitting anything). Thrown from
 * driveTurn after its trip checks so the turn is never mistaken for a finished iteration, and
 * caught by {@link SdkExecutor.driveTurnWithEmptyRecovery}, which re-drives the same prompt
 * through its bounded retry. `sessionId` is the session to resume (what resumableSessionId()
 * resolved: with no events seen, the requested one); undefined starts fresh.
 */
class EventFreeStreamError extends Error {
  public readonly sessionId?: string;
  constructor(sessionId?: string) {
    super("the model stream ended without any events");
    this.name = "EventFreeStreamError";
    this.sessionId = sessionId;
  }
}

/**
 * Issue #5155: the planning phase stopped at the run's wall-clock limit (the capture-first wall park took
 * or was undeliverable, or the refused park routed to the completion hold). Private transport only: it
 * passes through runThroughSwitch, the revision catch and the human-defer finally, and phasePlanGate
 * catches it exactly once, turning it into the ExecutorResult the runner reads (`walled` or
 * `completionHeld`). It never reaches a caller outside this file.
 */
class PlanningWallStop extends Error {
  constructor(
    readonly stop: ({ walled: { reason: string } } | { completionHeld: { reason: string } }) &
      Pick<ExecutorResult, "laneUnsettled">,
  ) {
    super("planning stopped at the wall-clock limit");
    this.name = "PlanningWallStop";
  }
}

/** Issue #5155: the slack added to the server's remaining wall after a REFUSED planning wall park, for
 *  whole-second rounding and the deadline race (the Codex REDRIVE_RACE_ALLOWANCE_MS). */
const PLANNING_REDRIVE_ALLOWANCE_MS = 5 * 1000;

/**
 * Issue #3137: build the owner follow-up batch for an ordinary turn. In-memory `queuedOwner`
 * entries (follow-ups an interactive park received while the slot was held) go first, in
 * order, under the same rune cap and oversized-first rule as SteeringChannel.pullFollowUps.
 * The channel is pulled only when `queuedOwner` was fully drained into the batch, so a
 * leftover queued entry never lets a later channel entry jump ahead of it. Mutates
 * `queuedOwner` (taken entries are removed). Returns undefined when nothing is pending.
 */
export function fillOwnerBatch(
  queuedOwner: Array<{ id: number; body: string }>,
  ctx: RunContext,
): Array<{ id: number; body: string }> | undefined {
  const batch: Array<{ id: number; body: string }> = [];
  let remaining = MAX_FOLLOW_UP_BATCH_RUNES;
  while (queuedOwner.length > 0) {
    const head = queuedOwner[0]!;
    const runes = followUpRunes(head.body);
    if (runes <= remaining) {
      batch.push(queuedOwner.shift()!);
      remaining -= runes;
      continue;
    }
    if (batch.length === 0) {
      batch.push(queuedOwner.shift()!);
      remaining = 0;
    }
    break;
  }
  if (queuedOwner.length === 0) {
    const pulled = ctx.pullFollowUps?.(remaining, batch.length === 0);
    if (pulled !== undefined) for (const item of pulled) batch.push(item);
  }
  return batch.length > 0 ? batch : undefined;
}

/**
 * issue #1656: if `err` is the SDK's error for a CLI child ended by SIGTERM/SIGKILL, a short
 * description of the death (`signal SIGTERM`, `exit code 143`); otherwise undefined.
 *
 * READS UNDOCUMENTED SDK INTERNALS: `getProcessExitError` (sdk.mjs) tags its Error with OWN
 * properties `errorClass: "process_killed_by_signal"` + `signal`, or
 * `errorClass: "process_exited_nonzero"` + `exitCode`; none is in the public `.d.ts`. The exit
 * codes 143/137 are the signal-shaped codes for SIGTERM/SIGKILL (the SDK reports a code, not
 * proof of the signal). Crash signals and every other code return false and fail fast.
 * test/sdk-signal-death.test.ts pins the shape against the installed SDK.
 */
function foreignCliTermination(err: Error): string | undefined {
  const own = (key: string): unknown => (Object.hasOwn(err, key) ? Reflect.get(err, key) : undefined);
  const errorClass = own("errorClass");
  if (errorClass === "process_killed_by_signal") {
    const signal = own("signal");
    return signal === "SIGTERM" || signal === "SIGKILL" ? `signal ${signal}` : undefined;
  }
  if (errorClass === "process_exited_nonzero") {
    const exitCode = own("exitCode");
    return exitCode === 143 || exitCode === 137 ? `exit code ${exitCode}` : undefined;
  }
  return undefined;
}

/**
 * issue #1088: whether a FAILED terminal is a TRANSIENT provider error that should be
 * retried and, on a sustained outage, PARKED (recovery_wait) rather than terminal-failed.
 *
 * A present HTTP status decides on its own, whatever `terminal_reason` says (issue #1401):
 * the SDK can report a 529 with no `terminal_reason`, and materialize already treats
 * `terminal_reason === "api_error" || apiErrorStatus != null` as an api error. The status
 * still goes through `isTransientStatus` (client.ts: 408, 429, >=500 incl. 529), so a
 * permanent 401/403/400 is never parked forever in the uncapped recovery park. The one
 * exception is a 403 Cloudflare edge block page ({@link isCloudflareEdgeBlock}, issue
 * #4271): it may clear without a credential change and is retried/parked like any transient provider error. Only a
 * status-less failure falls back to `terminal_reason === "api_error"`: that is a
 * transport/network failure and retryable, while a status-less failure without it is not
 * a provider error at all.
 *
 * Module-private (used only by driveTurn); the 529/401 behavior is proven end-to-end
 * through `run()` in the tests rather than by a direct predicate call.
 */
function isProviderTransient(t: HarnessTerminal): boolean {
  return (
    t.outcome === "failed" &&
    (t.apiErrorStatus != null
      ? isTransientStatus(t.apiErrorStatus) || isCloudflareEdgeBlock(t)
      : t.terminalReason === "api_error")
  );
}

/** Issue #5065: any positive number anywhere in the terminal's result usage wire (`usage`, `modelUsage`). */
function terminalReportsUsage(t: HarnessTerminal): boolean {
  const positive = (value: unknown): boolean => {
    if (typeof value === "number") return value > 0;
    if (Array.isArray(value)) return value.some(positive);
    if (typeof value === "object" && value !== null) return Object.values(value).some(positive);
    return false;
  };
  return positive(t.usage?.wire?.usage) || positive(t.usage?.wire?.modelUsage);
}

/**
 * issue #4271: the `<title>` of the Cloudflare block/challenge page the Anthropic API edge can
 * briefly answer with (HTTP 403). The bundled CLI maps a first-party 401/403 to
 * `Failed to authenticate. API Error: <detail>`, and for an HTML error body `<detail>` is the
 * page title; a real Anthropic 403 is JSON and shows its `error.message` instead. No structured
 * SDK field distinguishes the two, so this exact, case-sensitive text is the only discriminator.
 * If the provider text changes, the 403 is no longer matched and the run fails fast as before
 * (the `classifySpendLimitTerminal` pattern in limit.ts).
 */
const CLOUDFLARE_BLOCK_PAGE_TITLE = "Attention Required! | Cloudflare";

/**
 * issue #4271: a 403 whose result text carries {@link CLOUDFLARE_BLOCK_PAGE_TITLE}, with or
 * without `terminal_reason`. Every other 403 (and every 401/400) stays permanent.
 */
function isCloudflareEdgeBlock(t: HarnessTerminal): boolean {
  return t.apiErrorStatus === 403 && typeof t.resultText === "string" && t.resultText.includes(CLOUDFLARE_BLOCK_PAGE_TITLE);
}

// PRD #517 M3/M5: the FALLBACK idle bound for an INTERACTIVE task's follow-up park — how
// long the run waits at awaiting_followup for the next follow-up before the park ENDS and
// the run finalizes. As of M5 the live value is server-configured via
// WORKER_TASK_IDLE_TIMEOUT, delivered on the claim as `config.task_idle_timeout_seconds`
// (like the other per-run caps); this constant is the fallback used only when that field
// is absent or non-positive (an older server / missing field ⇒ 30m). Kept generous so an
// interactive session survives a human thinking between turns, but bounded so an abandoned
// interactive run does not pin a worker slot forever. NOTE the unit is MS; the park site
// passes it to seconds() as SECONDS (÷1000), since seconds()'s fallback is in seconds.
const TASK_FOLLOWUP_IDLE_MS = 30 * 60_000; // 30m

/**
 * The reading returned by the SDK Query's `getContextUsage()` control method,
 * narrowed to the three fields uzi attaches to the lead's usage frame (PRD #516).
 * The real `SDKControlGetContextUsageResponse` is a superset, so the real `Query`
 * still satisfies this shape (return types are covariant).
 */
export interface ContextUsageReading {
  totalTokens: number;
  rawMaxTokens: number;
  percentage: number;
}

/**
 * Injectable seam over the SDK's `query`. The return only needs to be async
 * iterable for the executor; cancellation goes through `options.abortController`
 * and the process-group kill uses the pid captured by `spawnClaudeCodeProcess`.
 *
 * PRD #516: the runtime object is the SDK's real `Query`, which carries a
 * `getContextUsage()` control method the bare `AsyncIterable<SDKMessage>` does not
 * surface. It is declared here as an OPTIONAL method so the ~10 existing `queryFn`
 * fakes across `agent/test/` (which return a bare async iterable) keep compiling
 * untouched; the producer null-checks it before calling.
 */
export type SdkQueryFn = (params: {
  prompt: AsyncIterable<unknown>;
  options: SdkOptions;
}) => AsyncIterable<SDKMessage> & {
  getContextUsage?(opts?: { detail?: "summary" | "full" }): Promise<ContextUsageReading>;
};

/** PRD #516 R1: how long to wait on the `getContextUsage()` control call before
 *  giving up. A bare `await` on a call that never resolves (CLI mid-shutdown,
 *  control unsupported) would block the turn until the wall watchdog kills it, so
 *  the reading is raced against this timeout and any timeout/error is swallowed.
 *  The read itself now lives in the Claude adapter (claude-harness.ts); this is
 *  the default bound the executor still threads to it. */
const CONTEXT_USAGE_TIMEOUT_MS = 2000;

/** Issue #2686: executor exit waits at most this long for an aborted intent-summary pass to
 *  deliver its usage and settle (the pass's own bounded abort grace plus HOME teardown); a pass
 *  still running then is abandoned and its late usage dropped. Mirrors NOW_STOP_BOUND_MS in
 *  now-summary.ts; never the generation timeout. */
const INTENT_SETTLE_BOUND_MS = 3_000;

/** Issue #2686: the per-run record of the unawaited intent-summary pass. */
interface IntentFlight {
  ctrl: AbortController;
  done: Promise<void>;
  /** Set when the settle bound elapsed: a late usage report is dropped. */
  abandoned: boolean;
  /** Set once the pass's usage was emitted (at most one summary_usage per pass). */
  delivered: boolean;
}

export interface SdkExecutorOptions {
  /** Monotonic clock for relative deadline scheduling; budget accounting still uses Date.now. */
  timeoutNow?: () => number;
  /** Override the SDK entrypoint (tests inject a fake transport here). */
  queryFn?: SdkQueryFn;
  /** Spawn the SDK CLI (default = detached spawn). Injected in tests. */
  spawn?: (opts: SpawnOptions) => { pid?: number };
  /** Group-kill a pid (default = killProcessGroup). Injected in tests. */
  kill?: (pid: number | undefined) => boolean;
  /** issue #1656: SIGKILL a dead CLI's process group only, no bare-pid fallback (default =
   *  killProcessGroupOnly). Injected in tests. */
  killCliGroup?: (pgid: number) => boolean;
  /** issue #1656: whether a process group still has members; undefined = unknowable (default
   *  = processGroupPresent). Injected in tests. */
  cliGroupPresent?: (pgid: number) => boolean | undefined;
  /** issue #1783: read a spawned CLI root's start time (default = procfs). Injected in tests. */
  rootStartTime?: StartTimeReader;
  /** Worker-credential file paths (UZI_WORKER_TOKEN_FILE) the Bash guard denies. */
  secretPaths?: readonly string[];
  /** Root for per-run tool-provisioning dirs (PRD #18 M3), OUTSIDE any clone.
   *  Default: a `provision/` sibling of the provisioning HOME on the data volume. */
  provisionRoot?: string;
  /** issue #3644: the per-attempt provision directory name under `provisionRoot` (`<runId>.g<N>` for a restore's successor);
   *  absent = `<runId>`. */
  dirKey?: string;
  /**
   * SHARED (worker-lifetime) HOME for the tool-provisioning subprocess — the nix
   * single-user profile + devbox state that warm-start relies on (PRD #18; PRD #42
   * Decision 5). Deliberately distinct from the per-run SDK `homeDir`: a per-run
   * provisioning HOME would give every run a cold nix profile and fragment
   * warm-start state, while buying nothing (the per-run provision DIR under
   * `provisionRoot/<runId>` already isolates the synthesized devbox.json, and the
   * nix store is global). Defaults to `homeDir` for callers (tests) that pass one
   * HOME and don't provision; main.ts passes the shared root explicitly.
   */
  provisionHomeDir?: string;
  /** Devbox provisioning fn (PRD #18 M3). Injected in tests so no real nix egress
   *  happens; default = provisionTools. */
  provision?: typeof provisionTools;
  /** The worker's resolved docker wiring (PRD #83 M1 keystone), computed ONCE at
   *  startup (docker-wiring.ts) and the same for every run. Absent/`{}` ⇒ no daemon:
   *  the Bash guardrail denies docker and no DOCKER_HOST reaches the SDK env. Present
   *  ⇒ docker is allowed and DOCKER_HOST is injected. */
  dockerWiring?: DockerWiring;
  /** The worker→API client (PRD #90): threaded so the lead's `save_memory` MCP tool
   *  can POST a cross-run learning. Absent ⇒ no memory server is registered (tests/
   *  stubs that never call it), so the tool wiring is additive and back-compatible. */
  client?: WorkerClient;
  /** Install the cloned repo's JS dependencies (PRD #121 M2); default = installJsDeps.
   *  Injected in tests so no package manager is ever spawned and the kick-off/join
   *  ordering is drivable. */
  installDeps?: typeof installJsDeps;
  /** The inline run-summary generator (PRD #362 M3c); default = a real SummaryRunner
   *  rooted at the SHARED provisioning HOME (a writable data-volume path, never the
   *  clone). Injected in tests so the advisory hooks are drivable with a fake that
   *  records calls and can throw, proving failure isolation with no live SDK. */
  summaryRunner?: SummaryRunner;
  /** Issue #2686: how long executor exit (and a credential-switch attempt) waits for an aborted
   *  intent-summary pass to settle before abandoning it. Default {@link INTENT_SETTLE_BOUND_MS}.
   *  Injectable so a test drives the abandon path in milliseconds. */
  intentSettleBoundMs?: number;
  /** PRD #516 M1: timeout for the per-turn `getContextUsage()` control call.
   *  Default {@link CONTEXT_USAGE_TIMEOUT_MS} (2s); tests lower it so the hang case
   *  resolves fast. */
  contextUsageTimeoutMs?: number;
  /** issue #1197 (D-RC2b): base in-process backoff between POSITIVELY-EMPTY turn
   *  retries (increasing per attempt). Default {@link EMPTY_TURN_BACKOFF_BASE_MS};
   *  finite nonnegative overrides can lower it, including zero. Values above the
   *  default are capped there; invalid values use the default. */
  emptyTurnBackoffBaseMs?: number;
  /** issue #1197 (D-RC2b): how many bounded in-process re-drives a positively-empty
   *  turn gets before escalating to {@link TransientRecoveryError}. Default
   *  {@link EMPTY_TURN_MAX_RETRIES}; finite nonnegative overrides are floored,
   *  with zero disabling in-process retries. Invalid values use the default. */
  emptyTurnMaxRetries?: number;
  /** Issue #5155: the slack added to the server's remaining wall when a REFUSED planning wall park re-arms
   *  the run wall. Default {@link PLANNING_REDRIVE_ALLOWANCE_MS}; finite nonnegative overrides only, so a
   *  test drives the floor in milliseconds. */
  redriveAllowanceMs?: number;
  /** issue #3179: the sleep each between-retry backoff slice awaits (default `sleep`). Tests
   *  inject one to observe entry into the backoff and control time without real waits. */
  emptyTurnSleep?: (ms: number) => Promise<void>;
  /** PRD #1809 D4: how long the quiet-point probe waits for the previous turn's processes to
   *  exit before it calls the run busy (default {@link QUIET_SETTLE_MS}). Injected in tests. */
  quietSettleMs?: number;
  /** PRD #1809 D4: find / SIGKILL the processes attributed to this run by environment (HOME) or
   *  working directory (default run-procs.ts, an agent-uid helper reading the proc tree). Tests
   *  inject a fake. */
  runProcesses?: RunProcessOps;
  /** issue #1866 M2: the run-start environment probe's spawner (default = spawnRunnerProbe
   *  rooted at the run's worktree: the runner uid, its own process group, the SDK env, via
   *  env-probe.ts defaultEnvProbeSpawner). Tests inject a fake to drive the facts. */
  envProbeSpawner?: EnvProbeSpawner;
}

/** issue #1866 M2: one worker status line naming the run-start environment facts, emitted before
 *  the first turn whenever there is something to report (environmentFactsSummary non-empty), for
 *  every run kind. The prompts carry the matching block separately: the plan prompt on issue runs
 *  only (the ci_fix and self_improve plan prompts carry none), and the implement prompt on first
 *  implement turns (gated inside buildImplementPrompt) for every run kind. */
function emitEnvironmentFactsStatus(ctx: RunContext, facts: EnvFacts): void {
  const text = environmentFactsSummary(facts);
  if (text) ctx.emit({ kind: "status", agent: "worker", payload: { text } });
}

/**
 * PRD #1809 D4: throw the hard layer's COUNTED disk park when the worker-local `disk` stop is set
 * (steering's sticky pause mode). Called at every implement boundary and on every path that clears
 * a trip and continues, because the stop's own turn drop is first-wins and can be swallowed there.
 */
/** Issue #2083: the worker status line saying the earlier run's decisions memo was placed into
 *  a prompt (byte count only, never the body). No-op for an absent or blank memo. */
function announceDecisionsMemo(ctx: RunContext): boolean {
  const memo = ctx.decisionsMemo;
  if (!hasDecisionsMemo(memo)) return false;
  ctx.emit({
    kind: "status",
    agent: "worker",
    payload: { text: `decisions memo injected (${Buffer.byteLength(memo, "utf8")} bytes)` },
  });
  return true;
}

/** Issue #2083: whether a memo is non-blank (the same predicate buildDecisionsMemoContext uses
 *  to render a block), without building the fenced block just to test non-emptiness. */
function hasDecisionsMemo(memo: string | undefined | null): memo is string {
  return typeof memo === "string" && memo.trim() !== "";
}

/**
 * Issue #5065: whether the fresh session that follows a refused post-switch resume may be handed a
 * session-less rebuild of the refused turn. Fails closed (false) wherever the lost session could have
 * carried context the rebuild cannot restate: an inherited session from an earlier claim, an owner
 * history that is not positively empty, a planning clarification answer or plan-missing guidance given
 * in this execution, or any text delivered by an EARLIER dispatch that does not also ride the refused
 * turn itself (`earlier` is the delivered-text set before that dispatch; `current` the texts it carries).
 */
function sessionlessRebuildAllowed(
  ctx: RunContext,
  state: RunDrive,
  earlier: ReadonlySet<string>,
  current: readonly string[],
): boolean {
  if (ctx.sessionId != null) return false;
  if (ctx.ownerHistoryEmpty !== true) return false;
  if (state.planAnswerGiven === true || state.planMissingGuided === true) return false;
  const riding = new Set(current);
  for (const text of earlier) if (!riding.has(text)) return false;
  return true;
}

/** Issue #5065: a delivered-text entry tagged with its source kind, so the same body from a different authority
 *  (a worker safety steer vs an owner follow-up) never counts as re-carried. */
function deliveredEntry(kind: string, ...parts: readonly string[]): string {
  return [kind, ...parts].join("\u0000");
}

/** Issue #5065: snapshot the delivered entries, then record the ones this dispatch carries. */
function recordDeliveredTexts(state: RunDrive, entries: readonly (string | undefined)[]): ReadonlySet<string> {
  const delivered = (state.deliveredTexts ??= new Set<string>());
  const earlier: ReadonlySet<string> = new Set(delivered);
  for (const entry of entries) if (entry) delivered.add(entry);
  return earlier;
}

function throwIfDiskStop(ctx: RunContext): void {
  if (ctx.pauseModeRequested?.() === "disk") throw new DiskParkSignal(false);
}

/**
 * PRD #1809 D4: how long the between-turns quiet-point probe polls for every process group of the
 * run to be gone before it reports a live process. A finished turn's CLI can take a moment to exit
 * after its result arrives, and a probe that called that "alive" would block a trim, or with a
 * runaway cache even park the run, for no reason.
 */
const QUIET_SETTLE_MS = 2_000;
const QUIET_POLL_MS = 100;

/** What one turn observed: the session id, and any workflow signals. */
interface TurnResult {
  sessionId?: string;
  plan?: string;
  done: boolean;
  /** PRD #72 M4: the PRD path the lead declared on signal_done, if any. */
  prdDonePath?: string;
  /** PRD #265 M1: the frozen-milestone ids the lead declared FINISHED on signal_done,
   *  if any. Carried into the terminal `completed` report and unioned server-side. */
  milestonesCompleted?: string[];
  /** PRD #88: questions the lead asked via ask_user during this turn. Present and
   *  non-empty ⇒ the caller parks the run OUTSIDE driveTurn. */
  questions?: AskUserQuestion[];
  /** PRD #122 M1: the candidate milestone list the lead passed to submit_plan this
   *  turn, if any. Rides the gate call so the human approves the breakdown. */
  milestones?: Milestone[];
  /** Issue #1626: the lead's malformed submit_plan milestone list (see
   *  ScannedSignals.rejectedMilestones). Sent on the gate report in place of `milestones` so the
   *  server rejects it; never used as the worker's own breakdown. */
  rejectedMilestones?: Milestone[];
  semanticSubmission?: import("./semantic-plan.js").SemanticSubmission;
  /** PRD #122 M2: the latest milestone progress the lead reported via report_progress
   *  during this turn (last-wins within the turn). The loop carries it into the NEXT
   *  iteration's `running` report. */
  progress?: MilestoneProgress;
  /** PRD #122 M6: true when the lead called the turn-ending `checkpoint` tool this turn.
   *  Latched (last-wins/latch within the turn, like `done`): once seen it stays set, and
   *  the loop reaps + fetches the committed milestone work back durably before continuing. */
  checkpoint?: boolean;
  parkRun?: boolean;
  /** issue #279: the `summary` the lead passed to signal_done this turn, if any. Last-wins
   *  within the turn (like prdDonePath); persisted as report_md on a report-only completion. */
  summary?: string;
  /** issue #279: true when the lead declared `report_only: true` on signal_done this turn.
   *  Latched (like `done`): the run completes with NO push/MR. Issue runs only. */
  reportOnly?: boolean;
  /** PRD #929 M2: the structured proposal (title + body) the lead passed to signal_done this
   *  turn, if any. Last-wins within the turn (like summary); forwarded on the prompt-run
   *  completion report so the server can file it as a forge issue. */
  proposal?: Proposal;
  /** PRD #1798 M2 (D4): the structured PR claims the lead passed to signal_done this turn, if
   *  any. Last-wins within the turn (like summary); stamped with the worktree HEAD by the loop
   *  when it latches the claims and forwarded as ExecutorResult.prSummary. */
  prSummary?: PrSummaryClaim;
  /** Issue #2083: forwarded as ExecutorResult.decisionsMemo (last-wins). */
  decisionsMemo?: string;
  /** Latest accepted declaration that an issue delivery leaves the issue open. */
  nonClosing?: { reason: string };
  ownerDecisionRequested?: { reason: string };
  /** Issue #281: the lead's own text emitted this turn, concatenated in order — the
   *  input to the repeated-refusal check. Absent when the lead emitted no text. */
  finalText?: string;
  /** Issue #281: true when any subagent produced a frame this turn (work in flight),
   *  which disqualifies the turn from counting as a no-progress stall. */
  subagentActivity?: boolean;
  /** Issue #3139: true when the lead (main origin) started a non-signal tool call this turn.
   *  Mirrored from ReducedTurnResult like `subagentActivity`. */
  leadToolCall?: boolean;
  /** issue #1197 (D-RC2a): the SDK terminal's positively-reported turn count, coerced
   *  by the reducer to a number ONLY when finite (missing/garbage stays undefined,
   *  never 0). Mirrored here so `driveTurn`'s returned result (reducer.finish().result)
   *  carries it to callers deciding whether a turn was positively empty. */
  numTurns?: number;
  /** issue #1197 (D-RC2a): true when any assistant/tool frame or usage was folded this
   *  turn — the positive "the model did something" signal. Mirrored from ReducedTurnResult
   *  so callers can distinguish a positively-empty turn (numTurns===0 && !sawModelActivity)
   *  from a genuine "ran but no plan" turn. */
  sawModelActivity?: boolean;
  /** PRD #1349 M3: THIS turn's FINAL latest-wins rate-limit observation, mirrored from
   *  ReducedTurnResult (the terminal's `HarnessLimitEvidence.latest`). Per-turn, so it is
   *  the verdict of the attempt that produced this result, never a stale prior one. Read by
   *  {@link SdkExecutor.driveTurnWithEmptyRecovery}: a positively-empty turn whose final
   *  verdict is `rejected` routes to the usage-limit wait path (LimitReachedError) instead
   *  of the generic recovery_wait park. */
  rateLimit?: HarnessRateLimit;
}

/** PRD #88 feed notices for a question that could NOT be put to a human. Both are
 *  "the run continues on a guess", which is pre-#88 behaviour — worth saying on the
 *  feed precisely because the lead had judged a guess costly enough to ask about. */
const QUESTION_UNWIRED_NOTICE =
  "The agent asked a clarifying question, but this run has no way to reach a human — it will proceed on its best judgment.";
const QUESTION_CAP_NOTICE =
  "The agent has already asked its maximum number of clarifying questions for this run — it will proceed on its best judgment.";

/** Default question cap when the claim carries none (an older server, R8). Mirrors
 *  the server's QUESTION_MAX default; the claim value wins when present. */
const DEFAULT_QUESTION_MAX = 5;

function questionMax(config: ClaimConfig | null): number {
  const n = config?.question_max;
  return typeof n === "number" && n > 0 ? n : DEFAULT_QUESTION_MAX;
}

/** Render the questions + answers back into the resumed session as a user turn. The
 *  answers are USER text and the questions are the lead's own, so neither is framed
 *  as an instruction beyond what it is. */
function answeredPrompt(
  questions: AskUserQuestion[],
  answers: string[],
  continuation = "Continue the work with these answers.",
): string {
  const lines = questions.map((q, i) => {
    const a = answers[i]?.trim();
    return `Q: ${q.question}\nA: ${a && a.length > 0 ? a : "(no answer given)"}`;
  });
  return `The human answered your question${questions.length > 1 ? "s" : ""}:\n\n${lines.join("\n\n")}\n\n${continuation}`;
}

/** Issue #281: normalize a turn's lead text for verbatim-repeat comparison — trim and
 *  collapse internal whitespace so trivial reflow does not defeat the match, while a
 *  genuinely different wording still resets the streak (biased toward continuing). */
function normalizeStallText(s: string | undefined): string {
  return (s ?? "").replace(/\s+/g, " ").trim();
}

/** Wrap an answer (or a could-not-ask notice) for a PLANNING turn. The implement-loop
 *  wording says "continue the work", which is wrong before a plan exists — here the
 *  required next step is the plan itself, and saying so is what stops the lead from
 *  treating the answer as permission to start implementing. */
function buildPlanAfterAnswerPrompt(answerBlock: string): string {
  return `${answerBlock}\n\nNow produce the implementation plan and submit it with submit_plan. Do not begin implementing.`;
}

/** Told to the lead when its question could not be delivered. It must not simply
 *  re-ask: nothing about the next turn makes a human any more reachable. */
function unansweredPrompt(questions: AskUserQuestion[]): string {
  const lines = questions.map((q) => `- ${q.question}`).join("\n");
  return `Your question${questions.length > 1 ? "s" : ""} could not be put to a human on this run:\n\n${lines}\n\nProceed on your best judgment. State the assumption you are making, and do not ask again.`;
}

/** Run-level watchdog/cancel state shared across the plan turn and every loop turn.
 *  The first-truthy-session-id latch moved into the per-run reducer (harness-
 *  reducer.ts); the owner delivers ctx.onSessionId from its `firstSessionId`. */
interface RunDrive {
  /** PRD #3244 / #3252: the lead's requested model/effort per phase, the same values the SDK options
   *  were built from; reported through ctx.leadConfig at each lead phase entry. Equal unless the
   *  claim carries `plan_phase`. */
  planRequest: LeadRequest;
  implementRequest: LeadRequest;
  /** Issue #5115: reports a provider-effort notice as ONE `status` run message per model for the whole claim
   *  (lead phases and subagents alike; a resumed run, which gets a new claim, announces again). */
  noteProviderEffort: (notice: ProviderEffortNotice | undefined) => void;
  /** PRD #3244 M2: the phase entries whose first turn already carried the runtime-config callback
   *  ("phase:entry"); a later turn of the same entry (revise round, re-drive) does not get one. */
  observedEntries?: Set<string>;
  refreshCodeCrossCheckTools?: () => Promise<void>;
  tripReason?: string;
  /** Issue #4201: the first failure of a guarded lane quiesce, recorded independently of the
   *  first-wins carrier (tripCarrier drops it while a switch trip is already held). The in-place
   *  switch needs it: a lane that did not settle is unproven quiescence. Issue #5220: it is likewise kept
   *  apart under a first wall trip, and the implement-loop wall sinks and stopIfLaneUnsettled read it. */
  laneSettlementFailure?: Error;
  /** True while the guarded lane belongs to a turn (planning or implement), through its quiesce join. */
  laneTurnOpen?: boolean;
  /** Issue #4201: the shared SDK env object (also the guarded lane's cliEnv); an applied switch
   *  rewrites CLAUDE_CODE_OAUTH_TOKEN in place so the next spawn carries the new token. */
  credentialEnv?: { CLAUDE_CODE_OAUTH_TOKEN?: string };
  /** Issue #4201: re-attach the ctx.signal abort listener after an applied switch replaced the
   *  (spent) signal. Installed by phaseSetup. */
  reattachSignal?: () => void;
  /** Issue #4201: the carrier's own copy of the run's token, kept in step with the credential. */
  rebindDrive?: (token: string) => void;
  /** Issue #4090: sticky for the run. Set when a cancel/pause/switch interrupt landed while another
   *  trip was held, so first-wins dropped it. A declined or refused park then keeps the aborted
   *  ctx.signal fencing guarded commands instead of consuming it in front of the lost stop. */
  interruptDropped: boolean;
  /** Issue #4090: the reason the ctx.signal abort listener just tripped (or found held) for a
   *  pause/switch, until the steering channel's synchronous paired interrupt for the SAME abort
   *  arrives (or a microtask passes). That paired call is the same stop, never a drop. */
  pairedAbsorb?: string;
  /** Issue #2471: the exact error a memory-authority trip carries (the runner's stop, or an
   *  unconfirmed-command error). When set, tripError returns it and no clear-and-continue site
   *  may swallow it. */
  tripError?: Error;
  currentAbort?: AbortController;
  currentChild: { pid?: number };
  wallRemainingMs: number;
  /** Owner-requested planning revisions suspend the worker's wall clock across all their rounds. */
  wallExempt: boolean;
  wallArmedAt?: number;
  wallTimer?: ReturnType<typeof chunkedTimeout>;
  /** issue #1888: the run selected at least one skill, so a skills plugin that reports load
   *  errors at init fails the run closed (REASON_SKILLS_PLUGIN_LOAD_FAILED). */
  skillsSelected: boolean;
  /** issue #1888: a no-skills run warns about plugin load errors once per worker attempt, not
   *  per turn (each claim or resume rebuilds the plugin and may warn again). */
  pluginWarned: boolean;
  /** Issue #3174: the session the most recent driveTurn attempt ran (the same resolution rule as
   *  the transient and signal-death resume), recorded on every exit including a trip, so an
   *  in-place restart of an aborted turn can continue it. */
  lastTurnSessionId?: string;
  /** Issue #3174: sessions that showed model evidence, across the attempts of one logical turn.
   *  Plan-phase turns add to it too; the implement loop replaces it before each implement turn. */
  turnEvidencedSessions: Set<string>;
  /** Issue #4201: armed by an applied in-place switch; the first resumed turn after it consumes the flag
   *  (resume refusal: a fresh init session, or an allowlisted transcript-incompatibility with no model
   *  evidence, restarts in a fresh session in the same cwd). */
  postSwitchResume?: boolean;
  /** Issue #4201: whether the resume-refused lineage break was already emitted for the latest applied switch. */
  resumeRefusalEmitted?: boolean;
  /** Issue #4201: whether the most recent driveTurn was the one that consumed `postSwitchResume`, and
   *  whether it showed model evidence. Read by driveTurnWithEmptyRecovery's refusal arm. */
  lastTurnPostSwitch?: boolean;
  lastTurnModelEvidence?: boolean;
  /** Issue #5065: whether the most recent driveTurn's failure came from its failed terminal (set before any
   *  throw from that block). The refusal arm's legacy text match does not apply to such a failure. */
  lastTurnFailedTerminal?: boolean;
  /** PRD #3252 D8: phases whose settings barrier returned a passing verdict this claim. Set only by that
   *  verdict, so an in-place restart or an event-free retry before a verdict verifies again. */
  phaseVerified?: Set<"plan" | "implement">;
  /** Issue #5065: the phase whose fresh restart after a refused resume must pass the settings barrier even
   *  though it has no session to resume. Set by the refusal arm on every run with phase settings
   *  (an earlier verdict in the phase excuses only resumes); it outranks an earlier verdict and is cleared only once a query of that phase has both
   *  passed its own settings verdict and established a session. */
  forceVerifyPhase?: "plan" | "implement";
  /** Issue #5065: every text an earlier dispatch of this execution delivered to a model (implement follow-ups,
   *  rework, safety steers, owner batches, plan-revision feedback). Run-scoped, shared by plan and implement.
   *  Read by sessionlessRebuildAllowed. */
  deliveredTexts?: Set<string>;
  /** Issue #5065: a planning clarification answer was delivered in this execution. */
  planAnswerGiven?: boolean;
  /** Issue #5065: plan-missing owner guidance was delivered in this execution. */
  planMissingGuided?: boolean;
  /** Issue #5065: the plan gate verdict was adopted in this execution (not a pre-approved start). */
  gateAdopted?: boolean;
}

/** PRD #3252 D8: on a provider run the CLI resolves an alias through the gateway map, so the runtime
 *  applies the mapped id; that id is what the settings barrier must see. Undefined = no mapping. */
const PROVIDER_ALIAS_ENV: Readonly<Record<string, string>> = {
  opus: "ANTHROPIC_DEFAULT_OPUS_MODEL",
  sonnet: "ANTHROPIC_DEFAULT_SONNET_MODEL",
  haiku: "ANTHROPIC_DEFAULT_HAIKU_MODEL",
  fable: "ANTHROPIC_DEFAULT_FABLE_MODEL",
};
function providerMappedModel(ctx: RunContext, turnConfig: ClaudeTurnConfig): string | undefined {
  const key = ctx.provider && turnConfig.model !== undefined && Object.hasOwn(PROVIDER_ALIAS_ENV, turnConfig.model)
    ? PROVIDER_ALIAS_ENV[turnConfig.model] : undefined;
  const mapped = key !== undefined ? turnConfig.env[key] : undefined;
  return mapped !== undefined && mapped !== "" ? mapped : undefined;
}

/**
 * Cross-phase state carrier for SdkExecutor.run() (PRD #949 M3). `phaseSetup`
 * (P1-P4) populates every non-optional field; `phasePlanGate` (P5) fills the four
 * optional products the run loop consumes; run()'s finally reads
 * state/onSignal/depsAbort/depsInstall/provisionDir off it. Deliberately
 * UNEXPORTED — knip `deadcode:agent` gates the export/type tier at zero.
 *
 * `onSignal` is stored as the SAME function reference the abort listener was
 * registered with, so run()'s finally removes the exact listener rather than
 * leaking a rebuilt closure. `baseConfig` is the ONE ClaudeTurnConfig instance the
 * plan turn, the revise loop and the implement turn all read — it is never
 * reconstructed, so the ingredients that feed the guardrail-bearing `settingSources: []`
 * and PreToolUse hooks (assembled into SdkOptions by the Claude adapter) thread through
 * every phase unchanged. The implement turn spreads it, overriding the plan-scoped keys.
 */
interface DriveState {
  oauthToken: string;
  toolEnv: Awaited<ReturnType<typeof provisionRunTools>>["toolEnv"];
  provisionDir: Awaited<ReturnType<typeof provisionRunTools>>["provisionDir"];
  depsAbort: AbortController;
  depsInstall: Promise<JsDepsInstall>;
  depsResults: JsDepsResult[];
  depsTruncated: boolean;
  maxIterations: number;
  latestProgress: MilestoneProgress | undefined;
  frozenMilestones: Milestone[] | undefined;
  maxRevisions: number;
  prepared: Awaited<ReturnType<typeof prepareSkillPlugin>>;
  repoInstructionsBlock: string | undefined;
  survivorNames: Set<string>;
  assembled: ReturnType<typeof assembleAgents>;
  /** The IMPLEMENT lead model (state.implementRequest.model): applied to the implement roster. */
  leadModel: string | undefined;
  /** The implement turns' model after provider mapping (PRD #3252); undefined leaves the key off. */
  implementSpawnModel: string | undefined;
  planSubagentNames: string[];
  planSource: AgentSource;
  subagentCanWrite: ReturnType<typeof subagentWriteCapabilities>;
  preToolUse: (
    allowedSubagents: string[],
    implementation?: boolean,
    unavailable?: readonly UnavailableRole[],
  ) => NonNullable<SdkOptions["hooks"]>["PreToolUse"];
  /** Issue #2471: the guarded command lane of a memory-guard-bound run; undefined otherwise. */
  lane?: ClaudeCommandLane;
  /** Issue #2471: drops the runner's memory-authority listener. */
  unsubscribeAuthority?: () => void;
  isIssueRun: boolean;
  /** issue #1866 M2: the run-start environment facts (runEnvProbe), rendered into the plan
   *  prompt and the first implement prompt. */
  environmentFacts: EnvFacts;
  baseConfig: ClaudeTurnConfig;
  enableImplementationSignals: () => void;
  initialWallMs: number;
  // PRD #1189 M1 (D6): the LARGEST served wall (ms) applied so far — the monotonic
  // upward-only re-arm high-water mark that replaced the one-shot wall-scaling latch. Each
  // served value strictly greater than this lifts the in-turn wall by the delta; the worker
  // never shortens its own wall (an extension only ever grows it), so the first milestone
  // scale AND every later extension each re-arm, and a second bump is not swallowed.
  maxServedWallMs: number;
  state: RunDrive;
  idleMs: number;
  onSignal: () => void;
  resumeId: string | undefined;
  // --- Products of phasePlanGate (P5), consumed by phaseRunLoop (P6-P8) ---
  approvedPlan?: string;
  /** Checked canonical instructions replace the local plan carried by the planning session. */
  checkedPlan?: boolean;
  /** A human approved a presented canonical bundle; checker approval remains false. */
  humanCanonicalPlan?: boolean;
  checkedFindings?: PlanCrossCheckFindings | null;
  /** The plan being implemented was not approved: the checker's last round still asked for changes. */
  proceededPlan?: boolean;
  /** Once owner scope changes, the repeated approved contract stays suppressed through restarts. */
  approvedContractSuperseded?: boolean;
  /** Issue #3178: the plan gate approved (non-cross_check) while NO session exists to carry the
   *  plan (post-gate `resumeId` undefined), e.g. a re-presented stored plan after the SDK
   *  session was dropped. The first implement turn then opens a fresh session, so the approved
   *  plan body must ride its prompt. Absent/false on every other path. */
  gateApprovedWithoutSession?: boolean;
  approvedSelection?: AgentSelectionParse;
  preApproved?: boolean;
  /** Issue #2083: the decisions memo block was already placed in this execution's plan or
   *  session-less revise prompt (so the first implement prompt must not carry it again). */
  decisionsMemoPlaced?: boolean;
  budget?: { asked: number };
  /** Issue #5155: set by phasePlanGate when the PLANNING phase stopped at the wall (a `walled` or
   *  `completionHeld` result). run()'s finally keeps such a result when the guarded lane's run-end join
   *  fails, instead of replacing it with the join failure; no implement-loop result ever sets it (an
   *  implement-loop wall stop on an unsettled lane is kept through its own `laneUnsettled`, issue #5220). */
  planningStop?: boolean;
}

/** Issues #5155 and #5220: the wall sinks' settlement option. A guarded lane whose turn-end join failed asks the
 *  park or hold sink to skip capture (`guarded_lane_unsettled`); a settled lane passes nothing. */
function laneSettlement(state: RunDrive): { laneUnsettled?: true } {
  return state.laneSettlementFailure ? { laneUnsettled: true } : {};
}

/** issue #3181: a reap whose joins outlived the maintenance budget: nothing was proven, so it is incomplete. */
const unconfirmedJoinReap = (): RunProcessReap => ({ killed: [], left: [], complete: false });

export class SdkExecutor implements Executor {
  /** Issue #1604: see Executor.resumesAtGate — the plan gate reads a resumed claim's pending
   *  inputs (takeResumedGateEvent) and re-presents an awaiting_approval claim's plan. */
  readonly resumesAtGate = true;
  /** Issue #4158: run() takes RunContext.resumedGateVerdict as the resumed gate's verdict (see Executor). */
  readonly consumesResumedGateVerdict = true;
  private readonly timeoutNow?: () => number;
  private readonly queryFn: SdkQueryFn;
  private readonly spawn: (opts: SpawnOptions) => { pid?: number };
  private readonly kill: (pid: number | undefined) => boolean;
  private readonly killCliGroup: (pgid: number) => boolean;
  private readonly cliGroupPresent: (pgid: number) => boolean | undefined;
  /** PRD #1809 D4: see SdkExecutorOptions.quietSettleMs. */
  private readonly quietSettleMs: number;
  /** PRD #1809 D4: see SdkExecutorOptions.runProcesses. */
  private readonly runProcesses: RunProcessOps;
  /** issue #1866 M2: see SdkExecutorOptions.envProbeSpawner (undefined ⇒ defaultEnvProbeSpawner). */
  private readonly envProbeSpawner?: EnvProbeSpawner;
  /** PRD #1809 D4: the current run's worktree, for the process attribution (a working directory
   *  inside it is the run's). Set at the start of run(). */
  private runWorktree: string | undefined;
  private readonly secretPaths: readonly string[];
  private readonly provisionRoot: string;
  private readonly dirKey: string | undefined;
  private readonly provisionHomeDir: string;
  private readonly provision: typeof provisionTools;
  private readonly installDeps: typeof installJsDeps;
  /** Resolved once from the worker's docker wiring (PRD #83 M1). `dockerWired` gates
   *  the Bash guardrail; `dockerHost` is injected into the SDK env when present. */
  private readonly dockerWired: boolean;
  private readonly dockerHost?: string;
  /** The worker→API client for the lead's save_memory tool (PRD #90); undefined in
   *  tests/stubs that never register it. */
  private readonly client?: WorkerClient;
  /** The inline run-summary generator (PRD #362 M3c). Real by default (rooted at the
   *  shared provisioning HOME, a writable data-volume path — never the clone); tests
   *  inject a fake. Only used by the advisory summary hooks. */
  private readonly summaryRunner: SummaryRunner;
  /** Issue #5115: one provider-effort notice sink per claim (keyed by its context), so the lead phases, the
   *  subagents and the run's summary passes tell each model once between them (a resumed run gets a new claim). */
  private readonly providerEffortNotifiers = new WeakMap<RunContext, (notice: ProviderEffortNotice | undefined) => void>();
  /** Issue #2686: the bound for {@link waitIntentSummary} and {@link settleIntentSummary}. */
  private readonly intentSettleBoundMs: number;
  /** Issue #2686: this run's in-flight intent-summary pass, undefined when none started. */
  private intentFlight: IntentFlight | undefined;
  private planGeneration = 0;
  private summaryLifecycle = { closed: false };
  private planFlight?: IntentFlight & { generation: number; closed: boolean };
  private readonly planFlights = new Set<IntentFlight & { generation: number; closed: boolean }>();
  /** Issue #2945: the current plan-summary candidate, so a credential-switch give-up can reopen a
   *  candidate that never started generating (see {@link reopenPlanSummary}). */
  private planCandidate?: {
    generation: number; lifecycle: { closed: boolean };
    flight?: IntentFlight & { generation: number; closed: boolean }; generated: boolean;
  };
  /** Issue #2945: a ctx.signal that a credential switch aborted and that then gave up; it is never
   *  un-aborted, so a later plan-summary flight must not treat it as a live cancel. */
  private spentSwitchSignal?: AbortSignal;
  /** Issue #4090: a ctx.signal a `now`/`wall` pause aborted whose park was then declined or
   *  refused, with no interrupt dropped this run; it is never un-aborted, so later turns' guarded
   *  commands must not treat it as a live cancel. Cleared (re-fenced) once any interrupt drops. */
  private consumedPauseSignal?: AbortSignal;

  /** Issue #5115: the run's provider-effort notice sink: ONE `status` run message per gateway model, however
   *  many lead turns, subagents or summary passes the rule changes. */
  private providerEffortNotifier(ctx: RunContext): (notice: ProviderEffortNotice | undefined) => void {
    if (ctx.providerEffortNotice) return ctx.providerEffortNotice;
    let notify = this.providerEffortNotifiers.get(ctx);
    if (notify === undefined) {
      notify = providerEffortNoticeOnce((text) => ctx.emit({ kind: "status", agent: "worker", payload: { text } }));
      this.providerEffortNotifiers.set(ctx, notify);
    }
    return notify;
  }

  /** Close admission before yielding. Intent and all owned plan flights drain concurrently
   * within one short bound; an ignored abort is abandoned and cannot publish or emit usage. */
  async closeAndSettlePlanSummary(deadlineMs?: number): Promise<void> {
    this.summaryLifecycle.closed = true;
    const flights = [...this.planFlights];
    for (const flight of flights) { flight.closed = true; flight.ctrl.abort(); }
    const bound = Math.min(this.intentSettleBoundMs, deadlineMs ?? Infinity);
    await Promise.all([
      this.settleIntentSummary(Math.max(0, bound)),
      ...flights.map(async flight => {
        if (flight.abandoned) return;
        let timer: ReturnType<typeof setTimeout> | undefined;
        try {
          const settled = await Promise.race([
            flight.done.then(() => true, () => true),
            new Promise<boolean>(resolve => { timer = setTimeout(() => resolve(false), Math.max(0, bound)); }),
          ]);
          if (!settled) {
            flight.abandoned = true;
            this.log.warn("plan summary did not settle within the bound");
          }
        } finally { clearTimeout(timer); }
      }),
    ]);
  }

  /** PRD #516 M1: timeout for the per-turn `getContextUsage()` control call. */
  private readonly contextUsageTimeoutMs: number;
  /** issue #1197 (D-RC2b): base in-process backoff between positively-empty turn
   *  retries (× the attempt number). Injectable so tests run the retry paths fast. */
  private readonly emptyTurnBackoffBaseMs: number;
  private readonly emptyTurnSleep: (ms: number) => Promise<void>;
  /** issue #1197 (D-RC2b): bounded in-process re-drive count for a positively-empty
   *  turn before escalating to {@link TransientRecoveryError}. Injectable for tests. */
  private readonly emptyTurnMaxRetries: number;
  /** Issue #5155: the allowance a refused planning wall park adds to the server's remaining wall. */
  private readonly redriveAllowanceMs: number;
  /** Every pid spawned across the current run's turns, for the done-path reap
   *  (a CLI that died from a foreign signal is removed at resume time, once its group
   *  is confirmed gone, issue #1656).
   *  Private to THIS instance — one SdkExecutor is built per run (PRD #42 Decision
   *  4), so two concurrent runs can never wipe/kill each other's set. Shared with
   *  the Claude adapter, which records pids into it; killAgentTree (below, the
   *  legacy path) reaps it. */
  private readonly spawnedPids = new Set<number>();
  /** issue #1656: the subset of spawnedPids whose CLI is known to have died from a foreign
   *  signal (its group not confirmed gone). The run-end reap signals these group-only: after
   *  the leader exited, killProcessGroup's bare-pid fallback could hit a recycled process. */
  private readonly deadCliPids = new Set<number>();
  /** issue #1783 (R0): each spawned CLI root with its start time, captured AT SPAWN (a pid read
   *  later may already name a recycled process). Keyed by pid; read through spawnedPids. */
  private readonly rootStartTimes = new Map<number, RecordedRoot>();
  /** issue #1783: the start-time reader for {@link rootStartTimes} (procfs unless injected). */
  private readonly rootStartTime?: StartTimeReader;
  /** issue #1783: whether an unrecordable CLI root was already logged (warn once per executor). */
  private rootDropWarned = false;
  /** Issue #2471: the current run's guarded command lane (guard-bound runs only); kept after the run
   *  so the sinks that follow it still see the poisoned/empty state. Reset at the next run(). */
  private guardLane: ClaudeCommandLane | undefined;
  /** Issue #2471: the lane disposal killAgentTree started; reapAttributedProcesses joins it. */
  private laneDisposal: Promise<void> | undefined;
  /** Issue #2471: this run's Claude CLI roots protected from the worker memory guard's victim
   *  selection, keyed by pid, with the registry that holds each. */
  private readonly protectedCliRoots = new Map<number, { registry: NonNullable<ClaudeCommandLane["registry"]>; root: ReturnType<NonNullable<ClaudeCommandLane["registry"]>["protect"]> }>();
  /** The Claude run-lane adapter (PRD #1146 M2). Owns query options finalization,
   *  frame decode, the lead context read, process ownership and terminal building;
   *  driveTurn drives it and the per-run reducer. */
  private readonly harness: ClaudeHarness;
  /** The per-run turn reducer, REUSED across every turn of the run (so its run-level
   *  session latch persists). Recreated per run in run() (the latch must not survive
   *  into a second run() on the same instance). Typed as the neutral RunTurnReducer
   *  seam; `beginTurn()`/`accept()`/`finish()` are all on that interface. */
  private reducer: RunTurnReducer;
  /** PRD #1798 M2: the last plan summary + deltas the api accepted this run
   *  (beginPlanSummary), forwarded as ExecutorResult.summaryPlan/summaryDeltas.
   *  Reset per run in run(). */
  private latestPlanSummary: PlanSummaryResult | undefined;

  /**
   * @param homeDir per-run SDK HOME (`agent-home/<runId>` on $UZI_DATA_DIR, PRD #42
   *   Decision 5) so the SDK's process-global $HOME/.claude state (session
   *   transcripts, history, todos, shell snapshots) can't race or leak between
   *   concurrent runs and survives a container restart for resume. The nix/devbox
   *   provisioning HOME is SEPARATE and shared (opts.provisionHomeDir).
   */
  constructor(
    private readonly log: Logger,
    private readonly homeDir: string,
    opts: SdkExecutorOptions = {},
  ) {
    this.timeoutNow = opts.timeoutNow;
    this.queryFn = opts.queryFn ?? defaultQueryFn;
    this.spawn = opts.spawn ?? spawnDetached;
    this.kill = opts.kill ?? killProcessGroup;
    this.killCliGroup = opts.killCliGroup ?? killProcessGroupOnly;
    this.cliGroupPresent = opts.cliGroupPresent ?? processGroupPresent;
    this.rootStartTime = opts.rootStartTime;
    this.quietSettleMs = opts.quietSettleMs ?? QUIET_SETTLE_MS;
    this.runProcesses = opts.runProcesses ?? defaultRunProcessOps();
    this.envProbeSpawner = opts.envProbeSpawner;
    this.secretPaths = opts.secretPaths ?? [];
    // Provisioning HOME + root are SHARED worker-lifetime paths (Decision 5): they
    // must NOT be derived from the per-run SDK homeDir, or the nix profile/devbox
    // warm-start state would fragment per run. Per-run provisioning dirs live under
    // provisionRoot/<runId>, OUTSIDE any clone (Decision 3), so the synthesized
    // devbox.json is never repo-borne.
    this.provisionHomeDir = opts.provisionHomeDir ?? this.homeDir;
    this.provisionRoot =
      opts.provisionRoot ??
      path.join(path.dirname(this.provisionHomeDir), "provision");
    this.provision = opts.provision ?? provisionTools;
    this.dirKey = opts.dirKey;
    this.installDeps = opts.installDeps ?? installJsDeps;
    // Docker wiring (PRD #83 M1): derive the two consumer facts ONCE. `dockerHost` set
    // ⇒ a sidecar daemon is reachable, so the guardrail allows docker and DOCKER_HOST is
    // injected into the SDK env; absent ⇒ docker is denied and never injected.
    this.dockerHost = opts.dockerWiring?.dockerHost;
    this.dockerWired = this.dockerHost !== undefined;
    this.client = opts.client;
    // PRD #362 M3c: default the summary runner to the SHARED provisioning HOME
    // (Decision 1 needs an ephemeral SDK home on the writable data volume; that root
    // is where the judge/run put theirs — NOT the clone). Tests inject a fake.
    this.summaryRunner =
      opts.summaryRunner ?? new SummaryRunner(this.log, { homeRoot: this.provisionHomeDir });
    this.intentSettleBoundMs = opts.intentSettleBoundMs ?? INTENT_SETTLE_BOUND_MS;
    this.contextUsageTimeoutMs =
      opts.contextUsageTimeoutMs ?? CONTEXT_USAGE_TIMEOUT_MS;
    // #1197: accept finite nonnegative overrides. Zero deliberately disables the
    // delay/retries; invalid values fall back. The test backoff knob can lower
    // the production delay, never extend it into an effectively unbounded wait.
    this.emptyTurnSleep = opts.emptyTurnSleep ?? sleep;
    this.emptyTurnBackoffBaseMs =
      typeof opts.emptyTurnBackoffBaseMs === "number"
        && Number.isFinite(opts.emptyTurnBackoffBaseMs)
        && opts.emptyTurnBackoffBaseMs >= 0
        ? Math.min(opts.emptyTurnBackoffBaseMs, EMPTY_TURN_BACKOFF_BASE_MS)
        : EMPTY_TURN_BACKOFF_BASE_MS;
    this.emptyTurnMaxRetries =
      typeof opts.emptyTurnMaxRetries === "number"
        && Number.isFinite(opts.emptyTurnMaxRetries)
        && opts.emptyTurnMaxRetries >= 0
        ? Math.floor(opts.emptyTurnMaxRetries)
        : EMPTY_TURN_MAX_RETRIES;
    this.redriveAllowanceMs =
      typeof opts.redriveAllowanceMs === "number"
        && Number.isFinite(opts.redriveAllowanceMs)
        && opts.redriveAllowanceMs >= 0
        ? opts.redriveAllowanceMs
        : PLANNING_REDRIVE_ALLOWANCE_MS;
    // The Claude adapter carries the SDK-aware run-lane behavior (decode, process
    // ownership, context read, terminal). All its deps are construction-available.
    this.harness = new ClaudeHarness({
      queryFn: this.queryFn,
      spawn: (opts) => this.spawnCli(opts),
      kill: this.kill,
      log: this.log,
      contextUsageTimeoutMs: this.contextUsageTimeoutMs,
      spawnedPids: this.spawnedPids,
      onRootSpawned: (pid) => this.recordCliRoot(pid),
      homeDir: this.homeDir,
    });
    this.reducer = new RunTurnReducerImpl(this.harness.contextHook);
  }

  /**
   * Group-kill every subprocess the agent spawned across this run's turns (M4
   * audit B1). The default per-turn `abort()` only signals the SDK CLI pid, not
   * its process group, so an agent-backgrounded process (`nohup … &`) survives —
   * and could read the PAT out of the git child's /proc/environ during the
   * worker's push. The runner calls this before pushBranch; run()'s finally also
   * calls it so no path leaks an orphan. Idempotent: the set is cleared so a
   * recycled pid is never re-signalled. A CLI known to have died from a foreign
   * signal is signalled group-only, with no bare-pid fallback (issue #1656).
   */
  killAgentTree(): void {
    // Last defense for synchronous callers; async destructive seams join first.
    this.summaryLifecycle.closed = true;
    // Issue #2471: the lane's model commands are not in spawnedPids. Start their disposal now
    // (synchronously triggered, never awaited here); reapAttributedProcesses joins it.
    const lane = this.guardLane;
    if (lane) {
      this.laneDisposal = lane.quiesce(GUARDED_LANE_QUIESCE_MS).then(
        () => undefined,
        (err: unknown) => { this.log.warn("guarded command lane disposal was not confirmed", { error: errMessage(err) }); },
      );
    }
    for (const flight of this.planFlights) { flight.closed = true; flight.ctrl.abort(); }
    this.intentFlight?.ctrl.abort();
    for (const pid of this.spawnedPids) {
      if (this.deadCliPids.has(pid)) this.killCliGroup(pid);
      else this.kill(pid);
    }
    this.spawnedPids.clear();
    this.deadCliPids.clear();
    // A reaped root exempts nothing any more; drop its recorded start time with its pid.
    this.rootStartTimes.clear();
  }

  /** issue #1783 (R0): record a spawned CLI root with its start time, read NOW. A root whose start
   *  time cannot be read is not recorded (it then exempts nothing, and the reaper fails closed on
   *  its unreadable descendants); that is logged once per executor, since it degrades every later
   *  quiescence proof of this run to `unverified` for such descendants. */
  private recordCliRoot(pid: number): void {
    const root = recordRoot(pid, this.rootStartTime);
    if (root) {
      this.rootStartTimes.set(pid, root);
      this.protectCliRoot(root);
      return;
    }
    this.rootStartTimes.delete(pid);
    if (this.rootDropWarned) return;
    this.rootDropWarned = true;
    this.log.warn("agent CLI root not recorded: its start time is unreadable, so it exempts none of its descendants from the quiescence reaper", {
      pid,
    });
  }

  /** Spawn the Claude CLI; on a guard-bound run unprotect its root when it exits (Issue #2471). */
  private spawnCli(opts: SpawnOptions): { pid?: number } {
    const proc = this.spawn(opts);
    const pid = proc.pid;
    const once = (proc as { once?: (event: string, listener: () => void) => unknown }).once;
    if (typeof pid === "number" && typeof once === "function") {
      once.call(proc, "exit", () => this.unprotectCliRoot(pid));
    }
    return proc;
  }

  /** Issue #2471: shield a guard-bound run's CLI root from the worker memory guard (bounded: the
   *  entry is dropped at the CLI's exit and every one at the run's end). */
  private protectCliRoot(root: RecordedRoot): void {
    const registry = this.guardLane?.registry;
    if (!registry) return;
    try {
      this.unprotectCliRoot(root.pid);
      this.protectedCliRoots.set(root.pid, {
        registry,
        root: registry.protect("provider", { pid: root.pid, startTime: String(root.startTime) }),
      });
    } catch (err) {
      this.log.warn("agent CLI root could not be protected from the memory guard", { pid: root.pid, error: errMessage(err) });
    }
  }

  private unprotectCliRoot(pid: number): void {
    const held = this.protectedCliRoots.get(pid);
    if (!held) return;
    this.protectedCliRoots.delete(pid);
    held.registry.unprotect(held.root);
  }

  private unprotectAllCliRoots(): void {
    for (const pid of this.protectedCliRoots.keys()) this.unprotectCliRoot(pid);
  }

  /**
   * Issue #2471: dispose and confirm every model command of a memory-guard-bound run within
   * `deadlineMs`, and close the lane to new commands until the next turn. Resolves confirmed at
   * once when the run has no lane. A lane that could not confirm a disposal stays poisoned, so
   * every later settle reports unconfirmed.
   */
  async settleWorkerCommands(deadlineMs: number): Promise<{ confirmed: boolean }> {
    const lane = this.guardLane;
    if (!lane) return { confirmed: true };
    try {
      await lane.quiesce(deadlineMs);
      return { confirmed: !lane.poisoned };
    } catch {
      return { confirmed: false };
    }
  }

  /** issue #1783 (R0): the CLI process-group roots not yet reaped, each with the start time
   *  captured when it was spawned (see Executor.recordedRootPids). A root whose start time could
   *  not be read at spawn is omitted: it then exempts nothing. A guard-bound run adds the
   *  supervisor roots of its live model commands (lane-owned, never in spawnedPids). */
  recordedRootPids(): RecordedRoot[] {
    const cli = [...this.spawnedPids].flatMap((pid) => {
      const root = this.rootStartTimes.get(pid);
      return root ? [root] : [];
    });
    return this.guardLane ? [...cli, ...this.guardLane.recordedRoots()] : cli;
  }

  /**
   * PRD #1809 D4: SIGKILL every live process attributed to this run by environment (`HOME` = this
   * run's HOME) or working directory (inside the run's worktree or HOME), each by exact pid as the
   * uid that owns it, re-verified immediately before the kill (run-procs.ts). The runner calls it
   * right after {@link killAgentTree} wherever that reap must be complete: the disk parks, every
   * park whose HOME cache drop runs, quiesceRun (every own-mode proof and the predecessor capture, not
   * the processOnly re-proofs) and phaseClone's pre-clone reap. The pinned CLI
   * spawns every Bash command detached (its own session and process group), so a backgrounded
   * build survives the group kill. Never throws.
   */
  async reapAttributedProcesses(opts: { deadlineAt?: number } = {}): Promise<RunProcessReap> {
    // issue #3980: with an absolute `deadlineAt` (the bounded Claude gate checkpoint) every join below
    // also stops waiting at that deadline, nothing new is admitted once it has passed, and the pending
    // operations keep running (an unconfirmed reap, never an abort). Without it: unchanged.
    const { deadlineAt } = opts;
    const expired = (): boolean => deadlineAt !== undefined && Date.now() >= deadlineAt;
    // issue #3181: inside the retained credential switch's settlement (the RetainedSwitchSettlement
    // marker, not merely any MaintenanceBudget: cancellation and terminal maintenance install one
    // too) the joins below are WAITS on operations this executor already runs, so they stop waiting
    // when the budget is spent; nothing new is started and the operations keep running. Every other
    // caller joins without bound, as before.
    const budget = RetainedSwitchSettlement.active() ? MaintenanceBudget.current() : undefined;
    if (expired()) return unconfirmedJoinReap();
    const joined = await this.waitWithin(this.closeAndSettlePlanSummary(), budget, deadlineAt);
    // Issue #2471: join the lane disposal killAgentTree started, so the attributed reap sees
    // the model commands already stopped (it never rejects).
    if (!joined || !await this.waitWithin(this.laneDisposal, budget, deadlineAt)) return unconfirmedJoinReap();
    // The background deps install carries the run's HOME, so the HOME-attributed reap would count
    // it as a survivor and kill npm's children. Tear it down first. A switch that gives up and
    // continues in place loses it: best-effort by design (the agent installs the dependencies itself).
    const deps = this.activeDeps;
    if (deps && !this.depsJoined) {
      if (expired()) return unconfirmedJoinReap();
      deps.abort.abort();
      if (!await this.waitWithin(deps.install, budget, deadlineAt)) return unconfirmedJoinReap();
      this.depsJoined = true;
    }
    if (expired()) return unconfirmedJoinReap();
    const r = await (deadlineAt === undefined
      ? this.runProcesses.reap(this.homeDir, this.runWorktree, [...this.spawnedPids])
      : this.runProcesses.reap(this.homeDir, this.runWorktree, [...this.spawnedPids], { deadlineAt })).catch(
      (): RunProcessReap => ({ killed: [], left: [], complete: false }),
    );
    if (r.killed.length > 0 || r.left.length > 0 || !r.complete) {
      this.log.warn("reaped the run's processes outside its CLI process groups", {
        run_home: this.homeDir,
        killed: r.killed,
        ...(r.left.length > 0 ? { left: r.left } : {}),
        ...(r.left.length > 0 && r.leftReasons && Object.keys(r.leftReasons).length > 0 ? { left_reasons: r.leftReasons } : {}),
        ...(r.complete ? {} : { incomplete: true }),
      });
    }
    return r;
  }

  /**
   * Wait for an executor-owned, already-running promise, giving up (false) once `budget` has no
   * time left. A promise that already settled reads true even with no time left. The timer is
   * always cleared and the awaited operation is never cancelled by the give-up.
   */
  private async waitWithin(pending: Promise<unknown> | undefined, budget: MaintenanceBudget | undefined, deadlineAt?: number): Promise<boolean> {
    if (!pending) return true;
    if (!budget && deadlineAt === undefined) { await pending; return true; }
    let timer: ReturnType<typeof setTimeout> | undefined;
    const limit = Math.min(budget?.remainingMs() ?? Infinity, deadlineAt === undefined ? Infinity : deadlineAt - Date.now());
    const expired = new Promise<false>((resolve) => { timer = setTimeout(() => resolve(false), Math.min(limit, 2_147_483_647)); });
    try { return await Promise.race([pending.then(() => true as const, () => true as const), expired]); }
    finally { clearTimeout(timer); }
  }

  /** Issue #4201: set by the first guarded-lane quiesce failure (see `laneSettlementProven`). */
  private laneUnsettled = false;

  /** Issue #4201: the executor-side proof for the runner's escaped-signal arm (Executor.laneSettlementProven). */
  laneSettlementProven(): boolean {
    return !this.laneUnsettled && !(this.guardLane?.poisoned ?? false);
  }

  /**
   * issue #3181: join, without bound, what this executor already runs: the guarded lane disposal
   * killAgentTree started and the background deps install. Starts, aborts and kills nothing. Never
   * rejects. Marks the deps joined, which re-enables the `.npm/_cacache` drop.
   */
  async joinOwnedOperations(): Promise<void> {
    await this.laneDisposal?.catch(() => undefined);
    const deps = this.activeDeps;
    if (deps && !this.depsJoined) {
      await deps.install.catch(() => undefined);
      this.depsJoined = true;
    }
  }

  /**
   * issue #1830: drop this run's rebuildable HOME caches in place, for a run the hard disk layer
   * cannot park (a gate or question wait, a revision turn, finalize). Kills nothing and aborts
   * nothing. While the background JS-deps install is unjoined it may still be reading
   * `.npm/_cacache` (a drop under a live `npm ci` breaks it, and aborting it would cost the run its
   * node_modules), so that subtree is kept until {@link depsJoined}; the Go caches go regardless.
   * Never throws (dropRunCaches contract).
   */
  async reclaimCachesInPlace(): Promise<RunCacheDropResult> {
    return dropRunCaches(this.homeDir, this.log, {
      message: "run caches dropped in place at the hard disk threshold",
      ...(this.depsJoined ? {} : { keep: [".npm/_cacache"] }),
    });
  }

  /**
   * Log every dropped skill as a run message (PRD #16): the server's assembly
   * drops that rode the claim (ctx.skillsDropped — shadowed / over-limit) plus the
   * worker's own local cap drops (too_large / over_limit over the combined set).
   * The worker owns the gapless per-run seq, so the SERVER never writes these; it
   * hands the worker the {name, reason} list to emit. One status line per drop.
   */
  private emitSkillDrops(
    ctx: RunContext,
    localDrops: readonly SkillDrop[],
  ): void {
    const all: SkillDrop[] = [...(ctx.skillsDropped ?? []), ...localDrops];
    for (const d of all) {
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: { text: describeSkillDrop(d.name, d.reason) },
      });
    }
  }

  /** Invalidate the current plan-summary flight and latched result (bumping the generation, which
   *  the flight's `allowed()` and `onUsage` guards read). Does not reopen {@link summaryLifecycle}.
   *  Returns the new generation. */
  private supersedePlanSummary(): number {
    const generation = ++this.planGeneration;
    if (this.planFlight) {
      this.planFlight.closed = true;
      this.planFlight.ctrl.abort();
    }
    this.latestPlanSummary = undefined;
    return generation;
  }

  /** Prepare once per candidate, before persistence; retries share the owned callback flight. */
  private beginPlanSummary(ctx: RunContext, prdInputP: Promise<PrdInput> | undefined): (planMd: string) => Promise<void> {
    const generation = this.supersedePlanSummary();
    const lifecycle = this.summaryLifecycle;
    lifecycle.closed = false;
    const candidate: NonNullable<typeof this.planCandidate> = { generation, lifecycle, generated: false };
    this.planCandidate = candidate;
    return planMd => {
      if (candidate.flight) return candidate.flight.done;
      // Issue #4201: one credential snapshot at the call's start; the pass uses its token and its usage
      // frame carries its ordinal, even when an in-place switch lands while it runs.
      const cred = this.credentialFor(ctx, ctx.oauthToken ?? "");
      const token = cred.token.trim();
      if (!isRunSummaryKind(ctx.kind) || (!token && !ctx.provider) || !this.client || !prdInputP ||
          lifecycle.closed || generation !== this.planGeneration) return Promise.resolve();
      // Own the flight before the first await, including a repeated storage callback.
      const owned: IntentFlight & { generation: number; closed: boolean } = { ctrl: new AbortController(),
        done: Promise.resolve(), abandoned: false, delivered: false, generation, closed: false };
      candidate.flight = owned;
      // The steering lifecycle is re-armed after a give-up; observe the current one, and skip a
      // ctx.signal that a spent switch already aborted.
      const lifecycleSignal = ctx.lifecycleSignal?.();
      const liveSignal = ctx.signal && ctx.signal !== this.spentSwitchSignal ? ctx.signal : undefined;
      this.planFlight = owned;
      this.planFlights.add(owned);
      const allowed = (): boolean => this.planFlight === owned && generation === this.planGeneration
        && this.summaryLifecycle === lifecycle && !lifecycle.closed && !owned.closed
        && !owned.abandoned && !owned.ctrl.signal.aborted && !ctx.claimFenced?.()
        && !ctx.cancelRequested?.() && !ctx.terminalLifecycleSignal?.aborted && !liveSignal?.aborted
        && !lifecycleSignal?.aborted;
      owned.done = (async () => {
        try {
          if (!allowed()) return;
          const prd = await prdInputP;
          if (!allowed()) return;
          candidate.generated = true;
          const result = await this.summaryRunner.generatePlanSummary({
            token, ...(ctx.provider ? { provider: ctx.provider } : {}), model: ctx.summaryModel ?? "", issueTitle: ctx.issueTitle,
            // Issue #5115: told only by a provider-bound pass; once per model for the claim.
            onProviderEffortNotice: this.providerEffortNotifier(ctx),
            issueBody: ctx.issueDescription, prdText: prd.prdText, planMd,
            signal: AbortSignal.any([owned.ctrl.signal,
              ...(liveSignal ? [liveSignal] : []),
              ...(lifecycleSignal ? [lifecycleSignal] : []),
              ...(ctx.terminalLifecycleSignal ? [ctx.terminalLifecycleSignal] : [])]),
            // Spend observed during bounded settlement counts even after close/abort; only
            // abandonment, a fence or a superseding flight drops it (as for the intent pass).
            onUsage: usage => {
              if (owned.delivered || owned.abandoned || this.planFlight !== owned
                || generation !== this.planGeneration || ctx.claimFenced?.()) return;
              owned.delivered = true;
              ctx.emit({ kind: "summary_usage", agent: "worker", payload: { pass: "plan", model_usage: usage },
                ...(cred.ordinal > 0 ? { credentialEpochOrdinal: cred.ordinal } : {}) });
            },
          });
          if (!result || !allowed()) return;
          // PRD #4416 M2: the generated summary and the plan text leave the worker redacted, like every
          // other agent-derived payload; the redacted value is also what the terminal report carries.
          const safe = redactPlanSummary(result, ctx.redactText);
          await this.client!.postPlanSummary(ctx.runId, {
            ...safe, plan_md: (ctx.redactText?.(planMd) ?? planMd).replaceAll("\u0000", ""),
          });
          if (allowed()) this.latestPlanSummary = safe;
        } catch (error) {
          this.log.warn("plan summary hook failed", { run_id: ctx.runId, error: errMessage(error) });
        } finally { this.planFlights.delete(owned); }
      })();
      return owned.done;
    };
  }

  /** Issue #2945: after a credential-switch give-up closed the lifecycle, reopen a plan candidate
   *  that never began generating so the storage retry can still summarize the accepted plan. A
   *  started flight, a superseded candidate, a fence, a cancel, a live lifecycle abort or a pending
   *  immediate pause (now/wall/disk; the re-armed lifecycle does not carry it) never reopens. */
  private reopenPlanSummary(ctx: RunContext): void {
    const c = this.planCandidate;
    if (!c || c.generation !== this.planGeneration || c.lifecycle !== this.summaryLifecycle || c.generated) return;
    const pause = ctx.pauseModeRequested?.();
    if (ctx.claimFenced?.() || ctx.cancelRequested?.() || ctx.terminalLifecycleSignal?.aborted
      || ctx.lifecycleSignal?.()?.aborted || pause === "now" || pause === "wall" || pause === "disk") return;
    c.lifecycle.closed = false;
    c.flight = undefined;
  }

  /** issue #1830: false from the start of {@link run} until the background JS-deps install has been
   *  joined (or torn down in run()'s finally or by {@link reapAttributedProcesses}); true before any run, when no install exists. */
  private depsJoined = true;
  /** The in-flight background deps install, so {@link reapAttributedProcesses} can tear it down. */
  private activeDeps: { abort: AbortController; install: Promise<unknown> } | undefined;

  async run(ctx: RunContext): Promise<ExecutorResult> {
    this.depsJoined = false;
    this.activeDeps = undefined;
    this.spawnedPids.clear();
    this.deadCliPids.clear();
    this.rootStartTimes.clear();
    this.unprotectAllCliRoots();
    this.guardLane = undefined;
    this.laneDisposal = undefined;
    this.runWorktree = ctx.worktreePath;
    // Fresh per-run reducer: the first-truthy-session latch must not survive a
    // second run() on this instance (one executor per run is the norm, but keep
    // the latch honest regardless).
    this.reducer = new RunTurnReducerImpl(this.harness.contextHook);
    // Issue #2014: each query() of this run records its per-message usage into the run's recorder.
    this.harness.setUsageSink(ctx.usage);
    this.latestPlanSummary = undefined;
    this.intentFlight = undefined;
    this.summaryLifecycle = { closed: false };
    this.planFlight = undefined;
    this.planCandidate = undefined;
    this.spentSwitchSignal = undefined;
    this.consumedPauseSignal = undefined;
    this.planGeneration++;
    let summaryResult: ExecutorResult | undefined;
    let laneFailure: unknown;
    let liveState: RunDrive | undefined;
    const onTerminal = (): void => {
      if (liveState) this.trip(liveState, REASON_CANCELLED);
      this.activeDeps?.abort.abort();
    };
    ctx.terminalLifecycleSignal?.addEventListener("abort", onTerminal, { once: true });
    try {
      this.throwIfTerminal(ctx);
      const drive = await this.phaseSetup(ctx, (state) => {
        liveState = state;
        if (ctx.terminalLifecycleSignal?.aborted || ctx.claimFenced?.()) onTerminal();
      });
      drive.state.rebindDrive = (token) => { drive.oauthToken = token; };
      try {
        const early = await this.phasePlanGate(ctx, drive);
        if (early !== undefined) return (summaryResult = early);
        return (summaryResult = await this.phaseRunLoop(ctx, drive));
      } finally {
        // Issue #2686: settle the intent-summary pass FIRST, while the runner's batcher is still
        // open, so its observed usage is emitted rather than dropped by a closed batcher.
        await this.closeAndSettlePlanSummary();
        if (summaryResult && (ctx.claimFenced?.() || ctx.cancelRequested?.()
          || (ctx.signal?.aborted && ctx.signal !== this.spentSwitchSignal) || ctx.terminalLifecycleSignal?.aborted)) {
          delete summaryResult.summaryPlan;
          delete summaryResult.summaryDeltas;
        }
        this.disarmWall(drive.state);
        if (ctx.signal) ctx.signal.removeEventListener("abort", drive.onSignal);
        // Issue #2471: no model command may outlive the run. Join the lane before the deps join
        // and the reap below; a failure is raised after the rest of the cleanup, and only when
        // the run was otherwise returning a result (it never replaces an in-flight error).
        drive.unsubscribeAuthority?.();
        if (drive.lane) {
          try { await drive.lane.quiesce(GUARDED_LANE_QUIESCE_MS); } catch (err) { laneFailure = err; }
        }
        // PRD #121 M2: no install may outlive the run. On every path that never reached
        // the join — plan rejected, cancelled, no plan submitted, ci_fix not_code — the
        // install may still be in flight, and the runner tears the clone down and pushes
        // with the PAT the moment this returns. Abort FIRST so the await is bounded by a
        // kill rather than by the install's own 10-minute cap (that is what stops a
        // rejected plan blocking on deps nobody needs); the promise already carries its
        // own catch, so awaiting it can never throw here and mask the real failure.
        drive.depsAbort.abort();
        await drive.depsInstall;
        this.depsJoined = true;
        this.activeDeps = undefined;
        // Reap every agent subprocess before returning, so none survives into the
        // worker's PAT-bearing push (B1). Covers the failure/cancel/no-plan paths
        // too, not just the runner's explicit pre-push call.
        this.killAgentTree();
        // Remove the per-run provisioning dir (the synthesized devbox.json + profile
        // symlinks). The nix STORE is global (on the data volume), NOT here, so this
        // never evicts the warm-start cache. Best-effort, uid-aware (PRD #1809 M3).
        if (drive.provisionDir) await removeProvisionDir(drive.provisionDir, this.log);
        this.unprotectAllCliRoots();
        // Issue #5155: a PLANNING stop at the wall (parked, undeliverable or held) is already durable on the
        // server or retained by the runner; replacing it with this failure would send the flight to the
        // generic failure arm and strand the run. Keep the stop and tell the runner the lane did not settle
        // (ExecutorResult.laneUnsettled). The try's own return carries this same object. Issue #5220: an
        // implement-loop wall stop already taken without capture on a lane whose turn-end join failed (the
        // result already carries laneUnsettled) is kept the same way. Every other result, including an
        // implement-loop `walled` or `completionHeld` whose turn-end join settled, still rethrows below
        // (issue #2471).
        if (laneFailure !== undefined && summaryResult !== undefined &&
            (drive.planningStop === true || summaryResult.laneUnsettled === true) &&
            (summaryResult.walled !== undefined || summaryResult.completionHeld !== undefined)) {
          this.log.warn("guarded command lane join failed after a wall stop; keeping the stop", { error: errMessage(laneFailure) });
          summaryResult.laneUnsettled = true;
        } else {
          if (laneFailure !== undefined && summaryResult !== undefined) rethrow(laneFailure);
          // The run is already throwing: the original error stands, the join failure is only logged.
          if (laneFailure !== undefined) {
            this.log.warn("guarded command lane join failed while the run was already failing", { error: errMessage(laneFailure) });
          }
        }
      }
    } finally {
      ctx.terminalLifecycleSignal?.removeEventListener("abort", onTerminal);
    }
  }

  /**
   * Phases P1-P4 (PRD #949 M3): OAuth/HOME/provisioning + JS-deps kickoff, skills +
   * agent roster, hooks/MCP/`baseConfig`, and the wall-clock/watchdog/cancel wiring.
   * Runs BEFORE run()'s try (verbatim to its pre-try prologue), so a throw here — a
   * missing token, a provisioning failure — never reaches the finally, exactly as
   * before the split. Returns the populated carrier; the cancel listener it registers
   * closes over the same `state`/`depsAbort` objects it stores on the carrier.
   */
  private async phaseSetup(ctx: RunContext, observeState: (state: RunDrive) => void): Promise<DriveState> {
    // PRD #4416 M2: run variables are delivered only under the uid split; refuse before anything is provisioned or started.
    assertRunEnvDeliverable(ctx.runEnv);
    const oauthToken = ctx.oauthToken?.trim();
    if (!oauthToken && !ctx.provider) {
      // OAuth is the sole supported credential (no API keys). Detect its
      // absence up front and fail fast rather than spawning a doomed CLI.
      throw new Error(REASON_NO_TOKEN);
    }

    await fs.mkdir(this.homeDir, { recursive: true });
    ctx.ciEvidence = await ctx.prepareCIEvidence?.();
    // The shared provisioning HOME lives elsewhere on the data volume; ensure it
    // exists before the install subprocess sets HOME to it (a no-op when it equals
    // the per-run homeDir, e.g. tests that don't split them).
    if (this.provisionHomeDir !== this.homeDir) {
      await fs.mkdir(this.provisionHomeDir, { recursive: true });
    }

    // Tool provisioning (PRD #18 M3): before the SDK starts, install the run's
    // tier-1 (∪ opted-in tier-2) packages in a secret-scrubbed subprocess and fold
    // the resulting (allowlisted) tool env into the SDK env. No packages ⇒ exactly
    // today's behavior. A provision failure FAILS the run — never silent
    // degradation. Shared with the stub executor (provision-run.ts) so the two
    // never drift. HOME here is the SHARED provisioning HOME (warm-start), NOT the
    // per-run SDK homeDir (Decision 5).
    const { toolEnv, provisionDir } = await provisionRunTools(ctx, {
      provisionRoot: this.provisionRoot,
      homeDir: this.provisionHomeDir,
      log: this.log,
      provision: this.provision,
      ...(this.dirKey === undefined ? {} : { dirKey: this.dirKey }),
    });

    // issue #1783 (R2): the runner's attempt marker rides the CLI env, so every process the
    // agent starts is positively attributable to this attempt by the quiescence reaper.
    // PRD #4320 module 6: a provider run builds its env from the frozen binding and never carries an OAuth token.
    const credential: SdkCredential = ctx.provider ? sdkCredentialFromBinding(ctx.provider) : { kind: "oauth", token: oauthToken! };
    // PRD #4416 M2: the lead lane alone receives the run's user variables (lowest precedence); each
    // dropped name is reported as a run event naming the rule, never the value.
    // The set of variables the builder injects, computed once per executor run after provisioning: each prompt
    // site reads ctx.injectedRunEnv, and the builder folds exactly this set (RunEnvInjection.set).
    const runEnvSet = ctx.runEnv && ctx.runEnv.length > 0
      ? sdkRunEnvInjected(ctx.runEnv, credential, this.homeDir, toolEnv, ctx.runTmpdir)
      : undefined;
    if (runEnvSet) ctx.injectedRunEnv = runEnvSet.injected;
    const env = buildSdkEnv(credential, this.homeDir, toolEnv, this.dockerHost, ctx.runAttempt, ctx.managedGoWorkDir, ctx.runTmpdir,
      ctx.runEnv && runEnvSet
        ? { vars: ctx.runEnv, set: runEnvSet, onDrop: (name, rule) => ctx.emit({ kind: "status", agent: "worker", payload: { text: runEnvDropText(name, rule) } }) }
        : undefined);
    // issue #1866 M2: measure the lead's execution environment once, before the plan turn. The
    // probe runs as the runner uid with this SDK env in its own process group: a baseline for
    // what the lead's commands can do, NOT provably identical to an SDK Bash tool call (the SDK
    // may add its own sandboxing or env). An unconfirmed probe cleanup (EnvProbeCleanupError)
    // propagates and fails the run here, before any plan turn. Probed BEFORE the JS-deps install
    // starts: a throw from phaseSetup never reaches run()'s finally, so nothing started here
    // would be reclaimed; the provisioning dir is removed on that path instead.
    let environmentFacts: EnvFacts;
    try {
      environmentFacts = await runEnvProbe(
        this.envProbeSpawner ?? defaultEnvProbeSpawner(ctx.worktreePath),
        env,
        { harness: "claude", dockerWired: this.dockerWired },
      );
    } catch (err) {
      if (provisionDir) await removeProvisionDir(provisionDir, this.log);
      throw err;
    }
    emitEnvironmentFactsStatus(ctx, environmentFacts);

    // Repo instructions (PRD #246 M2). When the repo owner opted in, read + sanitize
    // the clone's ROOT CLAUDE.md and frame it ONCE as a nonce-fenced UNTRUSTED/ADVISORY
    // block — read once (one file read), framed once (one nonce), threaded to BOTH
    // buildLeadSystemPrompt sites below. `settingSources: []` is untouched: this is our
    // own read+inject channel, never the SDK's project loader. Lead-only. The outcome
    // (injected byte count, or the drop reason) is trace-logged.
    //
    // READ HERE, BEFORE startDepsInstall — deliberately, and load-bearing for the
    // symlink-follow safety. The install runs with --ignore-scripts + per-manager
    // hardening (js-deps.ts), so it does NOT execute repo-authored install code — but the
    // package manager ITSELF writes into the clone (node_modules, lockfiles) and is NOT
    // awaited (it overlaps the plan turn), so it mutates the clone CONCURRENTLY with
    // everything below. Reading the root CLAUDE.md before that install begins removes that
    // same-run writer from readRepoInstructions' resolve→open window; the inode-pinned,
    // O_NOFOLLOW read (open once, fstat + read through the handle) then pins the bytes and
    // rejects a FINAL-component symlink swap. This is a mitigation, not a total guarantee:
    // a PARENT-component swap before open, and documented cross-run races (with
    // WORKER_MAX_CONCURRENT_RUNS > 1 a sibling run's Bash can write another run's worktree
    // — docs/worker-setup.md), remain residual.
    let repoInstructionsBlock: string | undefined;
    if (ctx.repoClaudemdEnabled) {
      const result = await readRepoInstructions(ctx.worktreePath);
      if ("text" in result) {
        repoInstructionsBlock = buildRepoInstructionsContext(result.text);
        // Only claim "injected" when the FRAMED block is non-empty. A present but
        // whitespace-only CLAUDE.md frames to "" (buildLeadSystemPrompt then injects
        // nothing), so emitting "injected … (N bytes)" here would be a false status.
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: {
            text: repoInstructionsBlock
              ? `repo instructions: injected root CLAUDE.md as advisory lead context (${Buffer.byteLength(result.text, "utf8")} bytes)`
              : `repo instructions: not injected (empty)`,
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

    // JS dependency provisioning (PRD #121 M2). Kicked off HERE — after
    // provisionRunTools, so the install resolves the RUN's provisioned node/npm off
    // toolEnv's PATH rather than the image's, and before the plan turn, so it overlaps
    // the plan turn and (on a human-gated run) the whole `awaiting_approval` wait.
    // JOINED before the first implement turn, below. NOT awaited here: awaiting would
    // throw the overlap away, which is the entire wall-clock argument for doing this.
    const depsAbort = new AbortController();
    const depsInstall = this.startDepsInstall(ctx, toolEnv, depsAbort.signal);
    this.activeDeps = { abort: depsAbort, install: depsInstall };
    // The install's per-dir verdicts, kept alive to the END of the run rather than
    // consumed and dropped at the join. The install fires BEFORE the plan turn, so by
    // the time anything downstream asks "were the deps actually there?" the answer is
    // long out of scope — and that question is precisely what gate honesty (PRD #121 M4,
    // split out) has to answer to write a reason line a reviewer can act on. Deliberately
    // INTERNAL: `ExecutorResult` gains no field for it while nothing in this PRD consumes
    // one. The precedent for opening that door cheaply is `toolEnv`, which rides
    // ExecutorResult for exactly this kind of executor-computed state (runner.ts).
    let depsResults: JsDepsResult[] = [];
    // Audit 1: carried alongside the results, because a bounded scan that reads as full
    // coverage is exactly the unexplainable `command not found` this PRD removes — and
    // the prompt's consumer is the agent that will actually run the gates.
    let depsTruncated = false;

    // PRD #122 M2: `let`, not `const` — the implement loop raises it to the server's
    // milestone-scaled ceiling when the state-report ACK serves one (Decisions 5/5b). The
    // claim config already carries the scaled value on a RESUME (the run is frozen); the
    // ACK path is for a FRESH run frozen mid-run at plan-approval, whose claim predated the
    // freeze. Seeded from the claim's max_iterations (scaled on a resume) or the default.
    let maxIterations = positive(ctx.config?.max_iterations, DEFAULT_MAX_ITERATIONS);
    // PRD #122 M2: the newest progress snapshot the lead has reported, carried into the
    // next iteration's `running` report so the server sees it. Updated after each turn.
    // Initialized undefined here (the gate/loop phases assign it via the carrier);
    // the explicit `= undefined` keeps the no-unassigned-vars lint quiet now that
    // this declaration and its later assignments live in different methods.
    let latestProgress: MilestoneProgress | undefined = undefined;
    // PRD #122 M6: the milestone list FROZEN at the gate, hoisted out of the block-scoped
    // `candidateMilestones` inside the plan-and-gate block so the implement loop can name
    // the milestones in its prompt. Assigned once the gate resolves `approve`, or from
    // ctx.frozenMilestones when a pre-approved resume skips the plan-and-gate block.
    // Initialized undefined for the same reason as latestProgress above: it is
    // assigned in phasePlanGate through the carrier, not here.
    let frozenMilestones: Milestone[] | undefined = undefined;
    const maxRevisions = planMaxRevisionsOf(ctx.config);

    // Skills (PRD #16 M4 + M6). Assemble the run's skill set and materialize a
    // local plugin dir OUTSIDE the clone (loads under `settingSources: []`, so the
    // injection defense never loosens), rebuilt on every claim incl. resume. The
    // same prepareSkillPlugin path the stub executor uses, so the two never drift.
    // The worker owns the gapless seq, so it logs every dropped skill.
    const prepared = await prepareSkillPlugin(
      ctx,
      resolveSkillCaps(ctx.config),
    );
    const runSkills = prepared.runSkills;
    const skillsPluginPath = prepared.pluginPath;
    this.emitSkillDrops(ctx, prepared.drops);

    // Subagents: each def.skills is its allocated delivered skills (re-filtered to
    // the materialized survivors, so it never lists a uzi:<name> not in the plugin
    // dir) plus the all-templates repo survivors (PRD §Worker point 3).
    const survivorNames = new Set(runSkills.map((s) => s.name));
    // PRD #4416 M2: the run-variables block rides every subagent's prompt (own and repo rosters).
    const runEnvAppend = buildRunEnvBlock(ctx.injectedRunEnv);
    const assembled = assembleAgents(
      ctx.agents ?? [],
      survivorNames,
      prepared.repoSurvivorNames,
      runEnvAppend,
    );
    // Model precedence (PRD #17 Decision 6): the run owner's per-user default
    // model wins over the lead template's model for the main thread. Set the key
    // ONLY when a model is resolved — `model: undefined` must stay omitted (never
    // an explicit key), so an unset model falls back to the SDK/account default.
    // Computed HERE (before the plan-turn copy at planTurnSubagents) so the PRD #305
    // override of the plan-turn roster copy below runs against the plan lead model.
    //
    // PRD #3244 / #3252: one LeadRequest per lead phase. Without a claim `plan_phase` the two are
    // equal. The model/effort sent below and the lead-config row reported at each phase entry come
    // from these values: `planRequest` drives every plan-block turn, `implementRequest` every
    // implement turn.
    const templateModelInput = assembled.leadModel !== undefined ? { templateModel: assembled.leadModel } : {};
    const implementRequest = resolveLeadRequest({
      harness: "claude",
      phase: "implement",
      config: ctx.config,
      ...templateModelInput,
    });
    const planRequest = resolveLeadRequest({
      harness: "claude",
      phase: "plan",
      config: ctx.config,
      ...templateModelInput,
    });
    const leadModel = implementRequest.model;
    const planLeadModel = planRequest.model;
    // PRD #3252: a planning model with no implementation model to fall back to is an unsupported
    // phase configuration. It is refused (before any turn) only where the planning model could
    // reach the implement turn, and per PRD #3252 it fails visibly rather than being replaced, so it is
    // refused on every non-provider start regardless of approval state. That check sits below, once `preApproved` is known. On a provider run the
    // provider map's default (the sonnet alias) counts as the implementation model only if the map
    // yields a name; resolveProviderModel below throws otherwise.
    // PRD #4320 module 7: a provider run resolves the lead through the bound map BEFORE any content is
    // sent. An unmapped alias or vendor model ID is a typed refusal (provider_model_unmapped) that
    // fails the run; an unset model is the sonnet alias. Never rewritten.
    const spawnModel = ctx.provider ? resolveProviderModel(planLeadModel, ctx.provider.model_map) : planLeadModel;
    const implementSpawnModel = ctx.provider ? resolveProviderModel(leadModel, ctx.provider.model_map) : leadModel;
    // PRD #305: the run's model is applied to every subagent of a roster. The plan-turn copy gets
    // the PLAN lead model (applied to `planAgents` below, after it is copied) and the implement
    // roster gets the IMPLEMENT lead model where it is selected (phaseRunLoop), so a planning
    // model never reaches an implement subagent. Off/no-model = pins win (byte-identical).
    // The names come from the RESULT, never from `assembled.subagents`. They feed
    // the plan turn's Agent-guard allowSet AND the "Available subagents to
    // delegate to:" line of every plan prompt, so a name surviving here while its
    // definition is gone would advertise — and let the lead invoke — an agent the
    // SDK cannot resolve. Every use of this list is plan-turn; the implement turn
    // derives its own from `selectSubagents`.
    const planSource = planAgentSource(ctx.approvedSelection?.source, ctx.requestedAgentSource, (ctx.repoAgents?.length ?? 0) > 0);
    const planPool = planSource === "repo"
      ? selectSubagents(
        "repo",
        assembled.subagents,
        ctx.repoAgents ?? [],
        ctx.approvedSelection?.source === "repo" ? ctx.approvedSelection.exclusions : [],
        survivorNames,
        prepared.repoSurvivorNames,
        runEnvAppend,
      )
      : assembled.subagents;
    const planTurn = planTurnSubagents(planPool);
    // Issue #2471: a memory-guard-bound run (ctx.capturedMemory present at run start, fixed for the
    // run) routes Bash to the supervised command tool, so the roster is shaped to it. The shaped
    // keys feed the Agent guard's allow set and the delegation lines below.
    const guarded = ctx.capturedMemory !== undefined;
    const planShaped = guarded ? shapeGuardedGrants(planTurn.subagents) : undefined;
    // Issue #5115: one provider-effort notice per model for the whole claim (lead phases and subagents).
    const noteProviderEffort = this.providerEffortNotifier(ctx);
    // Fill a copy from this phase; explicit effort pins remain unchanged.
    const planRoster = planShaped ? planShaped.agents : planTurn.subagents;
    const planAgents = fillSubagentEffort(planRoster, planRequest.effort);
    if (ctx.config?.override_subagent_model && planLeadModel) {
      applySubagentModelOverride(planAgents, planLeadModel);
    }
    // PRD #4320 module 7: every subagent the plan turn can run resolves through the bound map (own and
    // repo-sourced rosters alike); an excluded template is never in this map and is not checked.
    if (ctx.provider) {
      assertAgentModelsMapped(planAgents, ctx.provider.model_map);
      // Issue #5115: the provider effort rule per subagent, against its own entry (`inherit` is the plan
      // lead); a template-pinned effort is explicit, an unpinned one follows the plan request.
      for (const notice of applyProviderSubagentEffort(planAgents, pinnedSubagentEfforts(planRoster),
        { model: spawnModel, effort: planRequest.effort, builtin: leadEffortIsBuiltin(ctx.config, "plan") },
        ctx.provider.model_map)) noteProviderEffort(notice);
    }
    const planUnavailable: UnavailableRole[] = planShaped ? planShaped.unavailable : [];
    const planSubagentNames = Object.keys(planAgents);
    const subagentCanWrite = subagentWriteCapabilities(planPool);
    if (planTurn.dropped.length > 0) {
      // Visible rather than silent: an agent missing from the plan wave is a
      // template-shape problem the operator can fix, and the approver should not
      // have to infer the omission from a plan that never mentions the role.
      this.log.warn("plan turn: dropped subagents whose allowlist is only write tools", {
        run_id: ctx.runId,
        dropped: planTurn.dropped,
      });
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: {
          text: `not planning with ${planTurn.dropped.join(", ")}: ${planTurn.dropped.length === 1 ? "its declared toolset is" : "their declared toolsets are"} file-writing only, and the planning turn grants no write tools`,
        },
      });
    }

    if (planUnavailable.length > 0) {
      this.log.warn("plan turn: subagents unavailable under the memory guard", {
        run_id: ctx.runId,
        unavailable: planUnavailable.map((role) => role.name),
      });
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: {
          text: `not planning with ${planUnavailable.map((role) => `${role.name} is unavailable on this run: ${role.reason}`).join("; ")}`,
        },
      });
    }

    // The Bash + path-guard hooks are roster-independent, so build them once and
    // reuse; only the Agent-guard hook's allowSet is frozen at construction and so
    // must be REBUILT when the implement roster differs from the plan roster (PRD
    // #37 — an excluded or repo-sourced subagent must be denied by the guard).
    const bashHook = buildPreToolUseHook(
      this.log,
      this.secretPaths,
      this.dockerWired,
    );
    const pathHook = buildPathGuardHook(ctx.worktreePath, this.log, this.secretPaths, { sdkHomeDir: this.homeDir });
    // Issue #2471: the guarded command lane (one per guard-bound run), created below once the
    // run's MCP servers exist; the hook list reads it when a turn's options are built.
    let lane: ClaudeCommandLane | undefined;
    const preToolUse = (
      allowedSubagents: string[],
      implementation = false,
      unavailable: readonly UnavailableRole[] = [],
    ): NonNullable<SdkOptions["hooks"]>["PreToolUse"] => [
      { matcher: "Bash", hooks: [bashHook] },
      ...(lane ? [
        { matcher: "Bash", hooks: [lane.hook] },
        { matcher: GUARDED_COMMAND_TOOL, hooks: [lane.hook] },
      ] : []),
      {
        matcher: "Read|Edit|Write|MultiEdit|NotebookEdit|Glob|Grep",
        hooks: [pathHook],
      },
      {
        matcher: NESTED_AGENT_TOOL,
        // null (constraints unavailable) must reach the guard as null, never coerce to [].
        hooks: [buildAgentGuardHook(
          allowedSubagents,
          this.log,
          () => (ctx.operatorConstraints ? ctx.operatorConstraints() : []),
          new Map(unavailable.map((role) => [role.name, `denied by guardrail: this role is unavailable on this run: ${role.reason}`])),
        )],
      },
      {
        matcher: SEND_MESSAGE_TOOL,
        hooks: [buildSendMessageAliasHook(allowedSubagents, this.log)],
      },
      { matcher: "mcp__uzi__park_run", hooks: [async (input) => {
        if (!parkRunEnabled(ctx, implementation ? "implement" : "plan")
          || ("agent_id" in input && input.agent_id !== undefined)) {
          return { hookSpecificOutput: { hookEventName: "PreToolUse" as const, permissionDecision: "deny" as const, permissionDecisionReason: "park_run requires supported root issue implementation" } };
        }
        return {};
      }] },
    ];

    // In-process MCP servers the LEAD (full toolset) reaches. The dep-free signal
    // server (plan gate + done) is always present; the memory server (PRD #90) is
    // added ONLY when a client was threaded (main.ts), surfacing save_memory as
    // `mcp__memory__save_memory`. Registered under a DISTINCT key from the signal
    // server so neither disturbs the other; the lead sets no `tools` allowlist, so a
    // registered MCP tool is callable, and save_memory is not in disallowedTools.
    // PRD #72 M4: `prd_done_path` is exposed on signal_done for `issue` runs only
    // (Decision 13). resolveRunKind (run-kind.ts) applies the shared `issue` default;
    // a stricter fail-closed default here would silently break every test that omits
    // kind, and the AUTHORITATIVE gate is the api's, where runs.kind is NOT NULL.
    const isIssueRun = resolveRunKind(ctx.kind) === "issue";
    // Issue #2083: the decisions memo is a memo-kind run with the server-side feature on.
    const decisionsMemoOn =
      ctx.decisionsMemoEnabled === true && isDecisionsMemoKind(resolveRunKind(ctx.kind));
    let signalParkRun = false;
    const buildRunSignalServer = (codeCrossCheck?: NonNullable<Parameters<typeof buildSignalMcpServer>[0]>["codeCrossCheck"]): McpSdkServerConfigWithInstance =>
      buildSignalMcpServer({
        ownerDecisionRequested: ctx.completionInterlock === true && isIssueRun && !ctx.interactive,
        semanticPlanning: ctx.semanticPlanning,
        prdDonePath: isIssueRun,
        // PRD #122 M1: milestones on submit_plan for issue runs only (Decision 13),
        // gated on the same isIssueRun discriminator as prd_done_path.
        milestones: isIssueRun,
        // PRD #122 M2: report_progress, gated identically — a non-issue run has no
        // milestone list to progress against.
        progress: isIssueRun,
        // PRD #122 M6: the checkpoint tool, gated on the same isIssueRun discriminator —
        // a non-issue run has no milestone boundary to checkpoint at.
        checkpoint: isIssueRun,
        // issue #279: report_only on signal_done, gated on the same isIssueRun discriminator —
        // a non-issue run (ci_fix/self_improve/prompt) has its own terminal paths.
        reportOnly: isIssueRun,
        // Issue #2083: decisions_memo on signal_done, only when the memo is enabled.
        decisionsMemo: decisionsMemoOn,
        parkRun: signalParkRun,
        ...(codeCrossCheck ? { codeCrossCheck } : {}),
      });
    // Fresh options bind each server's repair access; retained handlers still revalidate it.
    const mcpServers: Record<string, McpSdkServerConfigWithInstance> = {
      [SIGNAL_SERVER_NAME]: buildRunSignalServer(),
    };
    if (ctx.ciEvidence) mcpServers[CI_EVIDENCE_SERVER] = buildCIEvidenceServer(ctx.ciEvidence);
    const enableImplementationSignals = (): void => {
      signalParkRun = parkRunEnabled(ctx, "implement");
      mcpServers[SIGNAL_SERVER_NAME] = buildRunSignalServer();
    };
    if (guarded) {
      // Issue #2471: the command lane shares the Claude CLI's exact env object (it derives the
      // command env from it) and the run's redaction secrets; its turn trips go through the
      // executor's typed carrier.
      lane = new ClaudeCommandLane({
        worktree: ctx.worktreePath,
        cliEnv: env,
        secretPaths: this.secretPaths,
        dockerWired: this.dockerWired,
        secrets: ctx.guardedCommandSecrets ?? [],
        log: this.log,
        capturedMemory: (): CapturedMemoryContext => {
          const captured = ctx.capturedMemory?.();
          if (!captured) throw new Error("worker memory context is unavailable for this run");
          return captured;
        },
        tripTurn: (error) => {
          // A poisoned lane will throw the same error at the turn's join. Preserve a wall trip that
          // came first (planning, #5155, and implement, #5220) so that join can record the failure
          // and the wall sink can park without capture.
          if (state.laneTurnOpen && state.tripReason === REASON_WALL &&
              error instanceof GuardedCommandUnconfirmedError) return;
          this.tripCarrier(state, error);
        },
      });
      mcpServers[GUARDED_COMMAND_SERVER] = buildGuardedCommandServer(lane);
      this.guardLane = lane;
    }
    if (this.client) {
      mcpServers[MEMORY_SERVER_NAME] = buildMemoryServer({
        client: this.client,
        runId: ctx.runId,
        claimGeneration: ctx.claimGeneration,
        log: this.log,
        redactText: ctx.redactText,
      }).server;
      // PRD #158: run-lane forge READ tools (mcp__forge__*). Endpoints are
      // run-scoped, so the server needs only the client + runId — no RunContext
      // change. The server INSTANCE is registered here in the top-level map, which
      // the SDK exposes to the LEAD session only; each subagent that names a forge
      // tool in its allowlist (e.g. the fact-checker) receives it by reference
      // through its AgentDefinition.mcpServers, wired in agents.ts toDefinition
      // (issue #581). The per-run call budget is a single counter inside the
      // server, genuinely per-session.
      mcpServers[FORGE_SERVER_NAME] = buildForgeToolsServer({
        client: this.client,
        runId: ctx.runId,
        log: this.log,
        redactText: ctx.redactText,
      }).server;
      // PRD #333 M2: the incidental-findings capture tool (mcp__findings__report_-
      // incidental_issue). A PLAIN working tool (POST → emit card → ack, turn
      // continues), so it takes `emit` in addition to the run-scoped {client, runId,
      // log}. Mounted here in the `if (this.client)` block = for the SdkExecutor run
      // lane (issue / ci_fix / prompt / self_improve), NOT chat/judge (separate
      // executors) — which is exactly "all autonomous lanes" (D2). DELIBERATELY not
      // gated on isIssueRun (contrast report_progress/checkpoint above): a bug an agent
      // reads past is equally worth capturing on a ci_fix or self_improve run.
      mcpServers[FINDINGS_SERVER_NAME] = buildFindingsToolsServer({
        client: this.client,
        runId: ctx.runId,
        emit: (m) => ctx.emit(m),
        log: this.log,
        redactText: ctx.redactText,
      }).server;
    }

    // PRD #1146 M2: the owner computes every INGREDIENT; the Claude adapter
    // (claude-harness.ts buildSdkOptions) assembles them into the actual SdkOptions,
    // including the literal `settingSources: []` isolation. The ingredients — and the
    // reasons each is plan-turn-scoped vs shared — are unchanged from the old literal:
    //
    // - env: full replacement — only these keys reach the agent subprocess.
    // - skillsPluginPath (Skills, PRD #16 M4): a local plugin dir OUTSIDE the clone,
    //   loaded independently of settingSources so the isolation never loosens;
    //   skipMcpDiscovery is set by the adapter (this plugin ships ONLY skills).
    // - skills: ALWAYS an explicit plugin-qualified list — the full run union. Omitting
    //   it is NOT "skills off" (sdk.d.ts:1872: CLI defaults would apply); `[]` disables
    //   all. Per-subagent scoping is each AgentDefinition.skills; the lead is the main
    //   thread, covered by this union.
    // - agents (PLAN-TURN roster): every subagent minus the file-write tools (#203).
    //   `baseConfig` drives both planning turns (first plan in Phase 1, re-plan in the
    //   revise loop) while `implementConfig` spreads `baseConfig` and OVERRIDES this
    //   from `selectSubagents(...)`, which reads `assembled.subagents` directly and is
    //   therefore untouched. `agents` is one of the plan-turn-scoped keys `implementConfig`
    //   overrides after the spread: `agents`, `systemPrompt` and `preToolUse` (plus the
    //   model/effort pair, which is set or deleted per phase, see below). Worth knowing
    //   which, because `preToolUse` is where the
    //   recorded upgrade path goes — a plan-turn-only `PreToolUse` deny on the
    //   write-tool family, the one mechanism that would also reach the LEAD's own
    //   writes. DO NOT move that denial down to the adapter's top-level
    //   `disallowedTools`: that key is NOT overridden, so the spread would carry it into
    //   the implement turn and strip write tools for the whole run, breaking `coder`.
    //   The scoping is the point of doing it via preToolUse here.
    // - mcpServers: in-process tools the lead calls — the signal server (gate the plan /
    //   mark done, signals.ts) plus, when a client is threaded, the memory server
    //   (save_memory, PRD #90). Only the lead (full toolset) reaches the signal + memory
    //   servers (lead-only by design). The forge and findings servers are ADDITIONALLY
    //   exposed to allowlisted subagents per-agent via each AgentDefinition.mcpServers
    //   (agents.ts toDefinition, issue #581). These are LIVE in-process INSTANCES, which
    //   is why the ingredients ride the private ClaudeTurnConfig, not the neutral request.
    // - preToolUse (the load-bearing deny layer): a PreToolUse deny blocks a tool even
    //   under bypassPermissions. Bash screening, the file-tool path jail, AND the M4
    //   hard-fail-on-unexpected-subagent guard (item 7) all live here. The plan turn
    //   allows the own subagents THAT SURVIVED the #203 transform — the allowSet is
    //   frozen at construction, so it must be the same list the `agents` map holds, or
    //   the guard admits an Agent call the SDK cannot resolve. The implement turns
    //   rebuild this with the selected roster (PRD #37). The adapter also injects the
    //   run-wide disallowedTools (ASYNC_DEFERRAL_TOOLS plus native AskUserQuestion, #4149):
    //   block the deferral tools so the lead can't background work to a future turn the
    //   per-turn reap would only wake to a killed subagent (#34); delegation is forced
    //   synchronous by the Agent guard hook. Native AskUserQuestion is denied because
    //   clarification goes through uzi's MCP ask_user (PRD #88).
    //
    // `planLeadModel` / `leadModel` are computed above so the PRD #305 plan-roster override
    // can use them; `spawnModel` drives the plan-block lead model. PRD #617 effort
    // and issue #916 attribution are set ONLY when present in the config (never an explicit
    // undefined); when a key is absent the adapter omits it and the SDK applies its own
    // fallback. The runtime adds no default of its own — the API is the policy source and
    // now populates effort with the owner's choice or the uzi default `medium` for an
    // inheriting owner (issue #1157). Attribution reaches the implement turn via the
    // `baseConfig` spread; model and effort do NOT: phaseRunLoop replaces them with the
    // implement pair (or deletes the key).
    // PRD #3252: baseConfig carries the PLAN pair (every plan-block turn reads it); implementConfig
    // replaces model/effort with the implement pair in phaseRunLoop.
    const effort = planRequest.effort;
    const baseConfig: ClaudeTurnConfig = {
      cwd: ctx.worktreePath,
      env: env as unknown as Record<string, string | undefined>,
      skillsPluginPath,
      skills: runSkills.map((s) => qualifiedSkillName(s.name)),
      systemPrompt: buildLeadSystemPrompt(assembled.leadSystemPrompt, {
        repoSourced: planSource === "repo",
        planning: true,
        kind: ctx.kind,
        repoInstructions: repoInstructionsBlock,
        harness: "claude",
        ...(lane ? { guardedCommand: { unavailable: planUnavailable } } : {}),
      }),
      agents: planAgents,
      mcpServers,
      preToolUse: preToolUse(planSubagentNames, false, planUnavailable),
      ...(lane ? { guardedCommand: true as const } : {}),
      ...(spawnModel ? { model: spawnModel } : {}),
      ...(effort ? { effort } : {}),
      // Issue #5115: buildSdkOptions applies the provider effort rule through the map (implementConfig spreads
      // this): `off` sends no effort, a mapped level replaces a built-in request.
      ...(ctx.provider ? { providerModelMap: ctx.provider.model_map } : {}),
      ...(leadEffortIsBuiltin(ctx.config, "plan") ? { effortBuiltin: true } : {}),
      ...(ctx.config?.attribution_enabled === false
        ? { attributionSettings: { attribution: { commit: "", pr: "" } } }
        : {}),
    };

    // PRD #122 M2: the wall budget the run STARTED with, kept so the loop can scale the
    // worker's own soft wall reference by the server-served delta exactly once (below).
    // On a resume this is already the scaled claim value; on a fresh run it is the global
    // default until the ACK serves the scaled seconds.
    const initialWallMs = seconds(
      ctx.config?.run_timeout_seconds,
      DEFAULT_RUN_TIMEOUT_SECONDS,
    );
    // PRD #1189 M1 (D6): the high-water mark for the monotonic upward-only wall re-arm. It
    // starts at the run's initial wall and only ever grows to the largest served wall seen, so
    // the first milestone scale and every later owner-granted extension each lift the in-turn
    // wall by the delta — and a repeated or smaller served value can never re-inflate or shorten
    // it. This replaced the applied-once `wallScaled` latch, which swallowed a second bump.
    let maxServedWallMs = initialWallMs;
    const state: RunDrive = {
      planRequest,
      implementRequest,
      noteProviderEffort,
      currentChild: {},
      wallRemainingMs: initialWallMs,
      wallExempt: false,
      ...(ctx.codeCrossCheckGate && ctx.codeCrossCheckRepairActive && ctx.codeCrossCheckRepair && ctx.reportCrossCheckDispositions && ctx.claimGeneration ? {
        refreshCodeCrossCheckTools: async () => {
          const row = await ctx.codeCrossCheckRepair!();
          mcpServers[SIGNAL_SERVER_NAME] = buildRunSignalServer(row && row.findings.length > 0 ? {
            generation: ctx.claimGeneration!, codeCrossCheckRepairActive: ctx.codeCrossCheckRepairActive!, codeCrossCheckRepair: ctx.codeCrossCheckRepair!,
            reportCrossCheckDispositions: ctx.reportCrossCheckDispositions!,
          } : undefined);
        },
      } : {}),
      skillsSelected: runSkills.length > 0,
      pluginWarned: false,
      turnEvidencedSessions: new Set<string>(),
      interruptDropped: false,
    };
    observeState(state);
    const idleMs = seconds(
      ctx.config?.idle_timeout_seconds,
      DEFAULT_IDLE_TIMEOUT_SECONDS,
    );

    // Cancel/shutdown spans the whole run (all turns + the gate). It trips the
    // current turn's abort; the gate also unblocks via the steering verdict. It also
    // reclaims the dependency install (PRD #121 M2) — a cancelled run must not sit at
    // the join waiting out an install whose results nobody will read.
    const tripFromSignal = (fromListener: boolean): void => {
      // PRD #1190 M2: a `now` pause aborts the SAME controller as a cancel, but with a
      // PauseNowSignal as the abort reason. Trip with REASON_PAUSE_NOW so driveTurn throws a
      // PauseNowSignal (via tripError) instead of Error(REASON_CANCELLED) — the loop then PARKS
      // the run rather than failing it. Every other abort (a steering cancel, a shutdown) has
      // the default reason and takes the cancel path unchanged.
      const reason = ctx.signal?.reason instanceof PauseNowSignal
        ? REASON_PAUSE_NOW
        : // PRD #1247 M5b: a held-state credential switch aborts the SAME controller as a cancel,
          // but with a CredentialSwitchSignal reason. Trip with REASON_CREDENTIAL_SWITCH so
          // driveTurn throws a CredentialSwitchSignal (via tripError) instead of the cancel error —
          // the runner then RELEASES the claim rather than failing the run.
          ctx.signal?.reason instanceof CredentialSwitchSignal
          ? REASON_CREDENTIAL_SWITCH
          : REASON_CANCELLED;
      // Issue #4090: first-wins drops this stop while another trip is held; remember that.
      if (state.tripReason !== undefined) this.markInterruptDropped(state);
      else this.trip(state, reason);
      // Issue #4090: steering invokes the re-armable interrupt synchronously right after this
      // abort; that paired call is the same stop. Only the live listener arms the exemption.
      if (fromListener && (reason === REASON_PAUSE_NOW || reason === REASON_CREDENTIAL_SWITCH)) {
        state.pairedAbsorb = reason;
        queueMicrotask(() => { if (state.pairedAbsorb === reason) state.pairedAbsorb = undefined; });
      }
      depsAbort.abort();
    };
    const onSignal = (): void => tripFromSignal(true);
    let attachedSignal = ctx.signal;
    if (ctx.signal) {
      if (ctx.signal.aborted) tripFromSignal(false);
      else ctx.signal.addEventListener("abort", onSignal, { once: true });
    }
    // Issue #4201: an applied in-place switch replaces the spent ctx.signal with a fresh one; this
    // moves the cancel/pause/switch listener onto it (an already-aborted fresh signal trips at once).
    state.reattachSignal = (): void => {
      const live = ctx.signal;
      if (!live || live === attachedSignal) return;
      attachedSignal?.removeEventListener("abort", onSignal);
      attachedSignal = live;
      if (live.aborted) tripFromSignal(false);
      else live.addEventListener("abort", onSignal, { once: true });
    };
    state.credentialEnv = env;
    // Issue #4090: a re-armable interrupt is a drop when it lands on another held trip, unless it
    // is the synchronous pair of the ctx.signal abort just processed.
    const onInterrupt = (reason: string): void => {
      if (state.pairedAbsorb === reason) state.pairedAbsorb = undefined;
      else if (state.tripReason !== undefined) this.markInterruptDropped(state);
      this.trip(state, reason);
    };

    // PRD #1190 rework (N2): register the RE-ARMABLE pause-now interrupt. The shared cancel
    // controller (ctx.signal) fires 'abort' exactly once, so a SECOND `now` pause after a declined
    // park cannot re-fire it — the once-listener above is spent and an AbortController cannot reset.
    // The steering channel invokes THIS on every `now` pause instead, and trip() is
    // first-wins-per-turn (cleared after a declined park), so a `now` that lands after the loop
    // cleared the prior trip still drops the (restarted) turn. `state` is the run-lifetime drive
    // object, so this one registration covers every turn.
    ctx.onPauseNow?.(() => onInterrupt(REASON_PAUSE_NOW));

    // PRD #1247 M5b: register the RE-ARMABLE credential-switch interrupt, the exact analog of the
    // pause-now interrupt above. The shared cancel controller fires 'abort' once, so a switch that
    // lands after a declined `now` park (which already aborted it) cannot re-fire it; the steering
    // channel invokes THIS on the matching switch, and trip() is first-wins-per-turn, so the switch
    // drops the (restarted) turn as REASON_CREDENTIAL_SWITCH. One registration covers every turn.
    ctx.onCredentialSwitch?.(() => onInterrupt(REASON_CREDENTIAL_SWITCH));

    // Issue #2471: the runner tells a guard-bound run when its memory authority is invalidated
    // mid-run; the lane then trips the turn with that stop and disposes every live command.
    // Subscribed last, so a setup failure above leaves no listener behind.
    const authorityLane = lane;
    const unsubscribeAuthority = authorityLane
      ? ctx.onMemoryAuthorityLost?.((stop) => authorityLane.onAuthorityLost(stop))
      : undefined;

    // The SDK session id evolves across turns; resume each turn from the last.
    let resumeId = ctx.sessionId ?? undefined;

    return {
      oauthToken: oauthToken ?? "",
      toolEnv,
      provisionDir,
      depsAbort,
      depsInstall,
      depsResults,
      depsTruncated,
      maxIterations,
      latestProgress,
      frozenMilestones,
      maxRevisions,
      prepared,
      repoInstructionsBlock,
      survivorNames,
      assembled,
      leadModel,
      implementSpawnModel,
      planSubagentNames,
      planSource,
      subagentCanWrite,
      preToolUse,
      lane,
      unsubscribeAuthority,
      isIssueRun,
      environmentFacts,
      baseConfig,
      enableImplementationSignals,
      initialWallMs,
      maxServedWallMs,
      state,
      idleMs,
      onSignal,
      resumeId,
    };
  }

  /**
   * Phase P5 (PRD #949 M3): the plan gate + revise loop. Returns an ExecutorResult
   * to short-circuit run() (the ci_fix `not_code` outcome — the single early return
   * moved verbatim), or `undefined` to continue into the implement loop after writing
   * its products (approvedPlan, approvedSelection, preApproved, budget, the possibly-
   * updated resumeId/frozenMilestones) onto the carrier. Every throw (plan rejected,
   * cancelled, unwired gate, unexpected verdict) propagates through run()'s try to the
   * finally exactly as before the split.
   */
  private async phasePlanGate(
    ctx: RunContext,
    drive: DriveState,
  ): Promise<ExecutorResult | undefined> {
    try {
      return await this.planGateAndRevisions(ctx, drive);
    } catch (error) {
      // Issue #5155: the one place a planning-phase wall stop leaves the plan gate. It becomes the
      // ExecutorResult the runner reads (`walled`, or `completionHeld` from a refused park's hold) and marks
      // the drive, so run()'s finally keeps it if the guarded lane's run-end join fails.
      if (!(error instanceof PlanningWallStop)) throw error;
      drive.planningStop = true;
      return { branch: ctx.branch, ...error.stop };
    }
  }

  private async planGateAndRevisions(
    ctx: RunContext,
    drive: DriveState,
  ): Promise<ExecutorResult | undefined> {
    const {
      baseConfig,
      state,
      idleMs,
      oauthToken,
      planSubagentNames,
      planSource,
      subagentCanWrite,
      maxRevisions,
      environmentFacts,
    } = drive;
    let planSourceAnnounced = false;
    let planSourceReported = false;
    const reportPlanSource = async (): Promise<void> => {
      if (planSourceReported) return;
      if (!planSourceAnnounced && planSource === "repo") {
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: { text: `planning with the repo's agents (${planSubagentNames.join(", ") || "none"})` },
        });
      }
      planSourceAnnounced = true;
      await ctx.reportPlanAgentSource?.(planSource);
      planSourceReported = true;
    };
    let resumeId = drive.resumeId;
    let frozenMilestones = drive.frozenMilestones;
      // --- PRD #35 Decision 6b + PRD #209 D4: skip planning for an approved plan ---
      //
      // Fires when the plan is approved, there is plan text to implement, AND either a
      // resumable session exists (PRD #35: resume past an approval that already happened)
      // OR the run is SEEDED (PRD #209: the user authored the plan at create time).
      // `planApproved` alone is not enough: without EITHER a session or a seeded plan
      // there is no basis to skip, and without the plan text the implement loop would
      // start with no instructions. All missing ⇒ fall through and plan as today, which
      // is also what a park BEFORE approval does.
      //
      // The seeded relaxation does not weaken the session guard — it removes a guard that
      // never applied. `!!ctx.sessionId` exists to stop a NON-seeded run whose transcript
      // was dropped from skipping planning (it must re-plan — D4 row 3), but a seeded run
      // never had a session, so "no session" is its normal state rather than a lost one.
      // The runner already encodes this: it sets ctx.planApproved only when
      // plan_approved && (sessionId || seeded || the PRD #759 M4 reviewedPlanResume path,
      // see below), so a dropped-transcript non-seeded run that is NOT a provably-reviewed
      // resume arrives here with planApproved=false and this branch is not taken.
      //
      // Skipping the gate is NOT a weakening of the approval guardrail. For a PRD #35
      // resume the approval already happened on this exact plan (a consumed approve_plan
      // input, or autopilot). For a seeded run the plan is the USER'S OWN, supplied
      // through an authenticated create call — there was never a gate to skip, because
      // the human authored the plan instead of approving a worker's. Either way what is
      // skipped is asking a human to approve a plan they already own; the alternative for
      // a seeded run is not "more oversight" but a run that parks unattended and can die
      // on REASON_NO_PLAN.
      // PRD #759 M4: reviewedPlanResume relaxes the session guard the same way `seeded`
      // does — a dropped-session cross-worker resume of a provably-reviewed approved run
      // has no session by construction (the transcript lived on the original worker), so
      // "no session" is its normal state, not a lost one. The runner sets it only when
      // plan_approved && plan_source==='agent' && plan_md && recovery succeeded, so an
      // unreviewed or recovery-failed human-approved run never reaches here true.
      const preApproved =
        ctx.planApproved === true &&
        (!!ctx.sessionId ||
          ctx.seeded === true ||
          ctx.reviewedPlanResume === true) &&
        !!ctx.approvedPlan?.trim();

      // PRD #1247 M5b (D13): a run RECLAIMED after a held-state credential switch at the plan gate.
      // resume_phase == "awaiting_approval" carries the SUBMITTED-but-unapproved plan (persisted
      // plan_md → ctx.approvedPlan). RE-PRESENT that exact plan at the gate WITHOUT running a
      // planning turn, then await a fresh verdict. DISTINCT from preApproved (never both — the plan
      // is not yet approved here); mutually exclusive by the `!preApproved` guard so an approved run
      // still takes the gate-skip path.
      const resumeAtGate =
        !preApproved &&
        ctx.resumePhase === "awaiting_approval" &&
        !!ctx.approvedPlan?.trim();

      // PRD #3252: the unsupported-phase-configuration refusal (see leadModel above), regardless
      // of approval state: a planning model with no implement model has no model key to switch
      // back with, so every start or resume (pre-approved, resumed at the gate, or fresh) is
      // refused rather than left to run or resume under the planning model. A provider run is
      // skipped: resolveProviderModel always yields an explicit model or throws.
      if (
        ctx.config?.plan_phase?.model &&
        state.implementRequest.model === undefined &&
        !ctx.provider
      ) {
        throw new Error(REASON_PLAN_MODEL_WITHOUT_IMPLEMENT_MODEL);
      }

      // Hoisted above the skip so the post-gate code (the ci_fix not_code check, the
      // planning label) reads the same values on both paths.
      const isCIFix = ctx.kind === "ci_fix" && ctx.pipeline != null;
      const isSelfImprove = ctx.kind === "self_improve";
      // Issue #2083: latched when the decisions memo block rides a plan or session-less revise
      // prompt of THIS execution; read by the implement phase so the memo reaches the lead's
      // conversation once.
      let decisionsMemoPlaced = false;
      // Assigned by the gate below, or seeded directly on the pre-approved path.
      let approvedPlan: string;
      // The agent selection the approve verdict carried (PRD #37).
      //
      // The persisted selection now arrives ON THE CLAIM (PRD #35), so a pre-approved
      // resume honours the same human verdict that let it skip the gate. This block
      // used to describe a LIVE DEFECT — the claim carried no selection and a human
      // who excluded a subagent got it back after a park. That is fixed; what follows
      // is about the one path that still resolves without a selection.
      //
      // WHEN THE CLAIM CARRIES NOTHING there are two cases and they want the SAME
      // handling, which is why neither is special-cased:
      //   - the run never reached a gate, so there is no human verdict to honour and
      //     the absent-default IS the correct answer, not a degradation; and
      //   - the server predates the field.
      //
      // WHAT THE ABSENT-DEFAULT DOES, kept because it is what the second case gets
      // and because an earlier version of this comment understated it and got one
      // claim wrong outright:
      //
      //  1. The larger effect is not exclusions, it is the SOURCE — `own` becomes
      //     `repo` whenever the clone has a roster. Dropped exclusions are secondary.
      //  2. "Every subagent is still drawn from the same vetted set" — WHAT THIS
      //     COMMENT USED TO SAY — IS FALSE. selectSubagents("repo", …) returns
      //     subagentsFromTemplates(repoTemplates, …): the CLONED REPO's
      //     `.claude/agents/` files, not the owner's admin-allocated templates. A
      //     different set, not the same set differently filtered.
      //  3. The skill-scoping regime changes with the source, per agents.ts's own
      //     docstring: `own` keeps skills per-template (the allocations ARE the
      //     admin's scoping surface there), while `repo` gives every subagent the
      //     run's whole surviving skill set.
      //
      // The SECURITY claim holds throughout, and was checked rather than assumed:
      // repo agents carry REPO_AGENT_DENIED_TOOLS, canonicalized against aliases so a
      // `tools: [Task]` cannot slip through; sdk-executor re-enforces it; and the
      // Agent-guard hook's allowSet is rebuilt from the RESOLVED selection. A roster
      // and scoping difference, never a guardrail bypass — but do not read "not a
      // bypass" as "no difference", which is where the old wording led.
      // Seeded from the run's PERSISTED selection when the claim carried one, so a
      // pre-approved resume honours the same human verdict that let it skip the gate.
      // The gated path below overwrites this from the approve verdict as before.
      //
      // `{status: "absent"}` when the claim carried nothing. That is the right answer
      // for a run that never reached a gate — and for an older server that predates
      // the field — because resolveAgentSelection's absent-default (repo when a
      // roster was detected, else own) is exactly what such a run should get. It is
      // NOT folded into "invalid": absence is not a signal to distrust, and forcing
      // `own` would pin every gate-less run to a source this code guessed.
      let approvedSelection: AgentSelectionParse = seedAgentSelection(ctx.approvedSelection);

      /** PRD #88: parks used so far, against QUESTION_MAX. Worker-side because a
       *  question is an in-process ask_user signal — there is no run_user_inputs row
       *  for the server to count, unlike a revise_plan.
       *
       *  Declared ABOVE the preApproved branch, not inside it, and that placement is
       *  load-bearing twice over. The cap is per execute() attempt: M4 lets the lead ask before it
       *  plans, so a budget scoped to the planning branch would reset between the
       *  planning and implement phases and silently be worth 2 x QUESTION_MAX. And a
       *  PRE-APPROVED resume (PRD #35) skips the planning branch entirely while its
       *  implement loop can still ask, so a budget declared in the else-block is not
       *  merely mis-scoped there — it does not exist on that path at all.
       *
       *  NOT DURABLE, and the honest bound is worth stating because the other #88
       *  bound already states its own: this is worker memory, so if worker-death
       *  recovery re-queues the run, execute() runs fresh and the count restarts at 0.
       *  With no other fresh executor execution, worker-death retries contribute
       *  QUESTION_MAX x (RUN_MAX_REQUEUES + 1) — 20 on defaults. Initial episode 0
       *  can get one extra via #1742 with a positive cap, so x (RUN_MAX_REQUEUES + 2).
       *  Ordinary transient/limit/credential redispatch can also run execute() fresh
       *  within the same episode, resetting worker-memory question budgets without
       *  changing the episode or charged requeue_count. RUN_MAX_REQUEUES bounds
       *  charged worker-death retries, not all executions; there is no unconditional
       *  per-episode or lifetime question/attempt ceiling from it.
       *  QUESTION_TIMEOUT_SECONDS has the same conditional multipliers.
       *  Documenting one and not the other would be worse than
       *  documenting neither: a reader who finds the timeout's caveat reasonably
       *  infers the cap has none. */
      const budget = { asked: 0 };

      // --- PRD #362 M3c: inline run-summary hooks (advisory, eligible kinds) ---
      // Guard summary work by kind, an OAuth
      // token, and a client to POST to — a stub/e2e run without a token or client is
      // unaffected. resolvePrdInput is memoized ONCE per run (a single file read) and
      // reused by BOTH hooks; it never throws.
      const summariesOn =
        isRunSummaryKind(ctx.kind) &&
        (!!oauthToken || !!ctx.provider) &&
        !!this.client;
      const prdInputP: Promise<PrdInput> | undefined = summariesOn
        ? resolvePrdInput(ctx.issueDescription, ctx.worktreePath, ctx.issueIid, this.log)
        : undefined;

      // INTENT hook (Decision 5: BOTH the seeded/pre-approved AND planning paths get
      // an intent summary, so it sits BEFORE the preApproved branch). FIRE-AND-FORGET
      // (Decision 2: intent is async/non-blocking — planning must proceed immediately,
      // so this is deliberately NOT awaited). Skipped when the intent summary is
      // already set (Decision 3: a resume/re-claim must not re-spend the owner's
      // token). Every failure is swallowed to a warn, and the trailing `.catch`
      // guarantees a late rejection can never surface as an unhandledRejection — the
      // run lives through planning+implement, so the promise has time to settle.
      if (summariesOn && !ctx.summaryIntentPresent) {
        const flight: IntentFlight = {
          ctrl: new AbortController(),
          done: Promise.resolve(),
          abandoned: false,
          delivered: false,
        };
        this.intentFlight = flight;
        // Issue #4201: one credential snapshot at the call's start (see the plan summary).
        const cred = this.credentialFor(ctx, oauthToken);
        flight.done = (async () => {
          try {
            const prd = await prdInputP!;
            if (flight.abandoned || flight.ctrl.signal.aborted || ctx.claimFenced?.() || ctx.cancelRequested?.()) return;
            const summary = await this.summaryRunner.generateIntentSummary({
              token: cred.token,
              ...(ctx.provider ? { provider: ctx.provider } : {}),
              // Issue #5115: told only by a provider-bound pass; once per model for the claim.
              onProviderEffortNotice: this.providerEffortNotifier(ctx),
              model: ctx.summaryModel ?? "",
              issueTitle: ctx.issueTitle,
              issueBody: ctx.issueDescription,
              prdText: prd.prdText,
              signal: flight.ctrl.signal,
              onUsage: (u) => {
                if (this.intentFlight !== flight || flight.delivered || flight.abandoned || ctx.claimFenced?.()) return;
                flight.delivered = true;
                ctx.emit({ kind: "summary_usage", agent: "worker", payload: { pass: "intent", model_usage: u },
                  ...(cred.ordinal > 0 ? { credentialEpochOrdinal: cred.ordinal } : {}) });
              },
            });
            if (summary && this.intentFlight === flight && !flight.abandoned && !flight.ctrl.signal.aborted
                && !ctx.claimFenced?.() && !ctx.cancelRequested?.()) {
              // PRD #4416 M2: redacted like the plan summary, since the intent text derives from the issue and PRD.
              await this.client!.postIntentSummary(ctx.runId, ctx.redactText?.(summary) ?? summary);
            }
          } catch (err) {
            this.log.warn("intent summary hook failed", {
              run_id: ctx.runId,
              error: errMessage(err),
            });
          }
        })().catch(() => {});
      }

      if (preApproved) {
        // PRD #209: distinguish an externally-supplied (seeded) plan from a PRD #35
        // resume so the transcript records the provenance rather than leaving it
        // inferable. Both phrasings carry "skipping the planning turn and the approval
        // gate" (the M6 e2e pins that substring); a non-seeded resume is unchanged.
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: {
            text: ctx.seeded
              ? "implementing a user-supplied plan (seeded) — skipping the planning turn and the approval gate"
              : `resuming an already-${ctx.issuesMode ? "accepted" : "approved"} plan — skipping the planning turn and the approval gate`,
          },
        });
        approvedPlan = ctx.approvedPlan!;
        frozenMilestones = ctx.frozenMilestones ?? undefined;
      } else {
        // --- Phase 1: planning turn ------------------------------------------
        // A ci_fix run (PRD #6) diagnoses a failed pipeline from its frozen snapshot
        // (untrusted job logs) instead of a forge issue; everything else — the plan
        // gate, the implement⇄review loop, the guardrails — is identical.
        let planPrompt: string;
        if (isCIFix) {
          planPrompt = buildCIFixPlanPrompt({
            ref: ctx.pipeline!.ref,
            branch: ctx.branch,
            pipelineWebURL: ctx.pipeline!.web_url,
            failedJobs: ctx.pipeline!.failed_jobs.map((j) => ({
              name: j.name,
              stage: j.stage,
              logTail: j.log_tail,
            })),
            subagentNames: planSubagentNames,
            subagentCanWrite,
            // PRD #90: a ci_fix run can WRITE memory, so it reads the same inert,
            // nonce-fenced cross-run memory back (empty/absent injects nothing).
            memory: ctx.memory,
            // Best-effort existing branch commit count, independent of SDK session
            // recovery; interruptedSnapshot supersedes legacy continuation wording.
            priorWork: ctx.priorWork,
            interruptedSnapshot: ctx.interruptedSnapshot,
            // Judge rec (run 51757591): the commit this branch was cut from, so the lead
            // does not infer the parent from the clone's freshly-fetched default branch.
            baseCommit: ctx.baseCommit,
            defaultBranchCommit: ctx.defaultBranchCommit,
            // PRD #1416 M1: name the published floor P — ci_fix branches are routinely
            // published (PRD fact 17). Absent ⇒ no note.
            publishedTip: ctx.publishedTip,
            // PRD #501 REC B: thread the autopilot flag so the plan note renders.
            autoApprove: ctx.autoApprove,
            // PRD #4416 M2: the run's user variables (names, descriptions, plain values; never a secret value).
            runEnv: ctx.injectedRunEnv,
          });
        } else if (isSelfImprove) {
          // The self_improve run's issue_description carries the untrusted improve_uzi
          // backlog; the trusted "pick one / guardrails / tests" directive lives in the
          // prompt builder, outside the untrusted fence (PRD #46 Decision 10, audit C1).
          planPrompt = buildSelfImprovePlanPrompt({
            branch: ctx.branch,
            recommendations: ctx.issueDescription,
            subagentNames: planSubagentNames,
            subagentCanWrite,
            // PRD #90: a self_improve run can WRITE memory, so it reads the same inert,
            // nonce-fenced cross-run memory back (empty/absent injects nothing).
            memory: ctx.memory,
            // Issue #297: the in-flight avoid-set, rendered in its own untrusted fence.
            inflightTargets: ctx.inflightTargets,
            // PRD #686 D11: the open self-improve MRs' "what was proposed" text, rendered
            // in its own untrusted fence with a trusted non-overlap instruction outside it.
            openSelfImproveMRs: ctx.openSelfImproveMRs,
            // PRD #686 M4: uzi-vs-generic directive selection (absent ⇒ generic).
            selfImproveDogfood: ctx.selfImproveDogfood,
            // Best-effort existing commits, including prior cycles and interrupted experiments.
            priorWork: ctx.priorWork,
            interruptedSnapshot: ctx.interruptedSnapshot,
            // See above. The fixed self_improve branch is routinely seeded off a previous
            // cycle's tip, so its base is the least guessable of the three kinds.
            baseCommit: ctx.baseCommit,
            defaultBranchCommit: ctx.defaultBranchCommit,
            // PRD #1416 M1: name the published floor P — the self_improve branch is
            // routinely published (PRD fact 17). Absent ⇒ no note.
            publishedTip: ctx.publishedTip,
            // PRD #501 REC B: thread the autopilot flag so the plan note renders.
            autoApprove: ctx.autoApprove,
            runEnv: ctx.injectedRunEnv,
          });
        } else {
          planPrompt = buildPlanPrompt({
            kind: ctx.kind,
            issueIid: ctx.issueIid ?? 0,
            issueKey: ctx.issueKey,
            issueTitle: ctx.issueTitle,
            issueDescription: ctx.issueDescription,
            // PRD #381: the snapshotted issue comments, rendered under a per-prompt
            // nonce fence after the captured issue context. Absent/null/empty injects nothing.
            issueComments: ctx.issueComments,
            // PRD #700 M4: the mr_rework run's snapshotted MR review comments, rendered
            // under a per-prompt nonce fence beside the issue-comments block. Absent/
            // null/empty (every non-mr_rework kind) injects nothing.
            reviewComments: ctx.reviewComments,
            branch: ctx.branch,
            subagentNames: planSubagentNames,
            subagentCanWrite,
            // PRD #90: inert, nonce-fenced, untrusted-advisory cross-run memory (the
            // runner fetched it at claim time; empty/absent injects nothing).
            memory: ctx.memory,
            // Issue #2083: the earlier run's private decisions memo (mr_rework only; the
            // runner sets it only then), fenced as UNTRUSTED. Absent injects nothing.
            decisionsMemo: ctx.decisionsMemo,
            // Best-effort existing branch commits; SDK session recovery does not gate the count.
            priorWork: ctx.priorWork,
            interruptedSnapshot: ctx.interruptedSnapshot,
            // See above.
            baseCommit: ctx.baseCommit,
            defaultBranchCommit: ctx.defaultBranchCommit,
            // PRD #1416 M1: name the published floor P on a run with one. Absent ⇒ no note.
            publishedTip: ctx.publishedTip,
            // PRD #501 REC B: thread the autopilot flag so the plan note renders.
            autoApprove: ctx.autoApprove,
            // issue #1866 M2: the run-start environment facts (no block when nothing to say).
            environmentFacts,
            runEnv: ctx.injectedRunEnv,
          });
        }
        const dockerResume = dockerScratchResumeNote(ctx.dockerScratchResume);
        if (dockerResume) planPrompt += `\n\n${dockerResume}`;
        // PRD #1247 M5b (D13): both paths below set `approvedPlan` + the candidate milestone list,
        // then share the gate + revision loop. A resume-at-gate run does NOT run a planning turn —
        // it re-presents the ALREADY-CAPTURED plan (the persisted plan_md → ctx.approvedPlan) at the
        // gate, so `planPrompt` built above is consumed only on the planning path.
        let candidateMilestones: Milestone[] | undefined;
        // Issue #1626: what the gate REPORTS as the candidate. Equal to candidateMilestones except
        // when the lead's list was malformed (ScannedSignals.rejectedMilestones): then the worker
        // keeps no breakdown (candidateMilestones undefined) but the report carries the rejected
        // entries, so the server drops the candidate to NULL rather than reading "no milestones"
        // (or a narrowed list) as the completion contract.
        let gateMilestones: Milestone[] | undefined;
        let semanticSubmission: import("./semantic-plan.js").SemanticSubmission | undefined;
        // Issue #1604 (D3): a resumed, unapproved claim with a persisted plan (resume_phase
        // "awaiting_approval", with or without its session, or "" with none) first reads the inputs
        // the owner sent before the claim was released, and acts on them BEFORE offering any plan:
        // a cancel ends the run, a reject fails it (the failed transition settles the reject), and
        // a revise revises the SUBMITTED plan instead of re-presenting it. An approve stays
        // buffered for the re-presented gate below. The wait never falls back to the gate.
        let pending: PlanVerdict | undefined;
        // Only for an UNAPPROVED plan (the runner guards the same condition): a plan approved by the
        // server but re-planned here (its session is gone) has no pending gate verdict to read.
        if (ctx.planApproved !== true && ctx.approvedPlan?.trim() && ctx.takeResumedGateEvent) {
          const step = await this.runThroughSwitch(ctx, state, () => ctx.takeResumedGateEvent!(ctx.signal), undefined, { site: "gate_resumed" });
          if ("released" in step) return { branch: ctx.branch, switchReleased: true };
          pending = step.value;
        }
        if (pending?.kind === "cancel") throw new Error(REASON_CANCELLED);
        if (pending?.kind === "reject") {
          ctx.emit({
            kind: "status",
            agent: "worker",
            payload: {
              text: "the owner rejected the submitted plan before the claim was released — failing the run without offering it again",
            },
          });
          throw new PlanRejectedError(pending.reason, pending.sourceGateRevision);
        }
        const resumedRevise = pending?.kind === "revise" ? pending : undefined;
        if (resumedRevise) {
          ctx.emit({
            kind: "status",
            agent: "worker",
            payload: {
              text: "resuming at the plan gate with a revision the owner sent before the claim was released — revising the submitted plan instead of re-presenting it",
            },
          });
          approvedPlan = ctx.approvedPlan!;
          // The candidate breakdown the server delivered with the submitted plan (see below).
          candidateMilestones = ctx.frozenMilestones ?? undefined;
          gateMilestones = candidateMilestones;
        } else if (resumeAtGate) {
          // Issue #4158: a retained same-gate handoff already re-presented this gate and took its approve, so no
          // "re-presenting" status is emitted: nothing is re-presented here.
          // After a planning wall park the runner already explained the fresh gate re-presentation.
          if (ctx.resumedGateVerdict === undefined && !ctx.planningWallFresh) ctx.emit({
            kind: "status",
            agent: "worker",
            payload: {
              text: "resuming at the plan gate after a credential switch — re-presenting the submitted plan (no re-plan)",
            },
          });
          approvedPlan = ctx.approvedPlan!;
          // Nothing is frozen before approval: on a resume_phase "awaiting_approval" claim for an
          // INTERLOCKED run (completion_contract_version set) the server delivers the stored
          // CANDIDATE breakdown in `milestones` (issue #1626), which lands here, so the
          // re-presented gate re-sends the same milestones. A legacy (non-interlocked) run's claim,
          // or an older server's, carries only the (NULL) frozen list, so this is undefined there;
          // for an interlocked run the server's planMilestonesParam guard then keeps the stored
          // non-empty candidate rather than reading the milestone-less re-presentation as an empty
          // breakdown (a legacy run never had a completion contract to protect).
          candidateMilestones = ctx.frozenMilestones ?? undefined;
          gateMilestones = candidateMilestones;
        } else {
          const planningLabel = isCIFix
            ? "diagnosing CI failure"
            : isSelfImprove
              ? "planning self-improvement"
              : "planning";
          ctx.emit({
            kind: "status",
            agent: "worker",
            payload: { text: `starting SDK agent (${planningLabel})` },
          });

          // PRD #1247 M5b (data-integrity fix): a credential switch can trip DURING the initial
          // planning turn (a live turn, or its own ask_user park). Handle it IN PLACE via
          // runThroughSwitch: "released" → reclaim re-plans on the new token (surface switchReleased
          // and end), "gave_up" → restart the planning turn on the OLD token (re-run drivePlanningTurn,
          // like the pause_failed turn restart), "applied" → the same restart on the NEW token. Exception
          // (#5291): a guarded lane whose turn-end join failed raises its failure instead of restarting.
          // Issue #2083: the memo block is in planPrompt only on the plain issue/prompt/rework
          // path (the ci_fix and self_improve builders take none). Announced here, where the
          // prompt is actually sent, not when the runner fetched it.
          if (!isCIFix && !isSelfImprove && announceDecisionsMemo(ctx)) decisionsMemoPlaced = true;
          // Issue #3174: a give-up re-runs this closure; a plan turn that started session-less resumes
          // the session the aborted attempt ran (the last planning round's, after a clarification).
          let planResume = resumeId;
          // Issue #5065: a refused post-switch resume of the first planning turn restarts on the full plan prompt.
          const planEarlier = recordDeliveredTexts(state, []);
          const planSessionless = (): string | undefined =>
            sessionlessRebuildAllowed(ctx, state, planEarlier, []) ? planPrompt : undefined;
          const planStep = await this.runThroughSwitch(ctx, state, async () => {
            await reportPlanSource();
            try {
              return await this.drivePlanningTurn(ctx, baseConfig, planResume, planPrompt, drive, idleMs, budget, false, planSessionless);
            } catch (err) {
              if (err instanceof CredentialSwitchSignal && planResume === undefined) planResume = state.lastTurnSessionId;
              throw err;
            }
          }, undefined, { site: "plan_turn" });
          if ("released" in planStep) return { branch: ctx.branch, switchReleased: true };
          const plan = planStep.value;
          resumeId = plan.sessionId ?? resumeId;
          approvedPlan = plan.plan;
          // PRD #122 M1: the CANDIDATE milestone list rides every gate call so the human
          // approves the breakdown. It is REPLACED on each revision round (Decision 2).
          candidateMilestones = plan.milestones;
          gateMilestones = plan.rejectedMilestones ?? plan.milestones;
          semanticSubmission = plan.semanticSubmission;
        }

        // --- Plan gate (+ revision loop, PRD #41) -----------------------------
        // The gate can be re-entered N times under ONE approval budget: a `revise`
        // verdict carries the reviewer's feedback, and the worker runs a fresh planning
        // turn (resumed, so the planning context is retained) and re-gates the new plan.
        // approve/reject/cancel are terminal; the runner advances the steering epoch each
        // time a revise is taken. FAIL-CLOSED: the while-condition + the post-loop guards
        // guarantee the only way past this block is an `approve` (see the explicit guard).
        if (!ctx.gatePlan)
          throw new TrustedExecutionRefusal("plan gate is not wired for this run");
        // Prepare the advisory pass per candidate; gate persistence owns its admission.
        // PRD #1247 M5b (data-integrity fix): the plan gate is a HELD idle state — a credential
        // switch trips by rejecting the parked gate waiter with a CredentialSwitchSignal. Handle it
        // IN PLACE at EVERY gate wait via runThroughSwitch: "released" ends the flight (surface
        // switchReleased; the reclaim first reads the inputs sent before the release (issue #1604)
        // and re-presents this plan only when none of them is a revise or reject), "gave_up"
        // re-presents the SAME gate on the OLD token (re-run ctx.gatePlan — keep waiting for a real
        // verdict). The gate already loops for revisions; this only adds switch-survival to each wait.
        // Issue #1604: a revise read on the resume skips this first gate: the submitted plan was
        // already offered, and the revise enters the revision loop directly.
        let verdict: PlanVerdict;
        if (resumedRevise) verdict = resumedRevise;
        else if (resumeAtGate && ctx.resumedGateVerdict !== undefined) {
          // Issue #4158: the gate was already settled by the runner's retained handoff: no gatePlan, no presentation.
          verdict = ctx.resumedGateVerdict;
          ctx.emit({
            kind: "status",
            agent: "worker",
            payload: { text: "the re-presented plan was approved — implementing it" },
          });
        } else {
          const onPlanPersisted = this.beginPlanSummary(ctx, prdInputP);
          const g0 = await this.runThroughSwitch(ctx, state, () =>
            ctx.gatePlan!(approvedPlan, gateMilestones, onPlanPersisted, undefined, semanticSubmission),

            ctx.continueExistingPlanGate, { site: "plan_gate", reopenPlanSummary: true },
          );
          if ("released" in g0) return { branch: ctx.branch, switchReleased: true };
          verdict = g0.value;
          // Issue #1604 (D5): a verdict that settles a RE-PRESENTED gate gets one line naming it.
          if (resumeAtGate && verdict.kind === "reject" && verdict.expiry !== undefined) {
            // Issue #5068: the server already ended the run `cancelled`; the feed takes nothing after a terminal
            // transition, so this line goes to the log only.
            this.log.info("the re-presented plan timed out waiting for approval — cancelling the run", { gate_revision: verdict.expiry.gateRevision });
          } else if (resumeAtGate && (verdict.kind === "approve" || verdict.kind === "reject"))
            ctx.emit({
              kind: "status",
              agent: "worker",
              payload: {
                text: verdict.kind === "approve"
                  ? verdict.approval === "cross_check_exhausted"
                    ? "the re-presented plan proceeded without approval — implementing it"
                    : "the re-presented plan was approved — implementing it"
                  : verdict.reason === PLAN_APPROVAL_TIMEOUT_REASON
                    ? "the re-presented plan timed out waiting for approval — failing the run"
                    : "the re-presented plan was rejected — failing the run",
              },
            });
        }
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
          // Issue #1604 (D2): the re-gate of the revised plan settles THIS revise, once the revised
          // plan is confirmed persisted; until then an interruption replays it.
          const settles = automatic ? undefined : verdict.inputId;
          // Record the reviewer's feedback on the feed. Ordered BEFORE the revision turn
          // (and thus before the next gatePlan flushes the new plan), so the feed never
          // lags the awaiting_approval re-report.
          ctx.emit({
            kind: "plan_feedback",
            agent: "worker",
            payload: automatic ? { feedback, automatic: true, cross_check_round: automaticRound } : { feedback },
          });
          // Belt-and-suspenders (PRD #41 Decision 3c): the SERVER enforces the same cap at
          // submit time and won't enqueue a revise past it, so this should never trip. If it
          // does, DO NOT run another planning turn — record it and re-gate the current plan so
          // the run stays fail-closed rather than revising unbounded.
          if (!automatic && !acceptedReplacement && revisions >= maxRevisions) {
            this.log.warn(
              "plan revision budget exhausted; re-gating without a turn",
              { run_id: ctx.runId, max_revisions: maxRevisions },
            );
            ctx.emit({
              kind: "status",
              agent: "worker",
              payload: {
                text: "revision budget exhausted — not revising the plan further",
              },
            });
            const gExhausted = await this.runThroughSwitch(ctx, state, () =>
              ctx.gatePlan!(approvedPlan, gateMilestones, undefined, settles, semanticSubmission),
              ctx.continueExistingPlanGate, { site: "plan_gate_exhausted" },
            );
            if ("released" in gExhausted) return { branch: ctx.branch, switchReleased: true };
            verdict = gExhausted.value;
            continue;
          }
          // Accepted revise: the plan being summarised is superseded (the budget-exhausted branch
          // above re-presents the SAME plan and so keeps its summary). The summary of the revised
          // plan starts from the next gatePlan's onPlanPersisted.
          this.supersedePlanSummary();
          if (!automatic) revisions++;
          ctx.emit({
            kind: "plan_revising",
            agent: "worker",
            payload: automatic ? { automatic: true, cross_check_round: automaticRound } : { round: revisions },
          });
          // PRD #1247 M5b (MAJOR-6 rework): DEFER the credential switch across the revision planning
          // turn instead of releasing mid-turn. The turn's new plan is not persisted until the gate
          // report below. Since issue #1604 a mid-turn release is recoverable (the revise stays
          // unapplied until its revised plan is persisted, so the reclaim reads it again before
          // offering any plan and revises the submitted plan), but it would spend the revision
          // turn twice. Deferring holds the switch — which rides every inputs poll — until the NEXT
          // trip point, the gate wait just below, AFTER gatePlan has persisted the revised plan and
          // settled the revise; the reclaim then resumes at the gate on the revised plan. The defer
          // window covers the turn's own ask_user sub-park and closes before the gate wait. A
          // stub/test executor that does not wire the hook runs the turn undeferred (the switch
          // signal then reaches the outer catch, byte-identical to the pre-rework behaviour).
          // Issue #1604 (D4): with no session to resume, the turn has never seen the plan it is
          // revising, so it gets the full planning prompt plus the submitted plan and the feedback.
          const revisionAdvice = verdict.automatic === true
            ? buildAutomaticRevisionPrompt("plan", { summary: feedback, items: verdict.items ?? [] }, resumeId === undefined ? approvedPlan : undefined)
            : buildRevisePlanPrompt(feedback, resumeId === undefined ? approvedPlan : undefined);
          const revisePrompt = resumeId === undefined ? `${planPrompt}\n\n${revisionAdvice}` : revisionAdvice;
          // Issue #2083: a session-less revise re-sends the full planPrompt, which carries the
          // memo block on the plain issue/rework path: announce where it is actually placed.
          if (resumeId === undefined && !isCIFix && !isSelfImprove && announceDecisionsMemo(ctx))
            decisionsMemoPlaced = true;
          const sourceStep = await this.runThroughSwitch(ctx, state, reportPlanSource, undefined, { site: "plan_source" });
          if ("released" in sourceStep) return { branch: ctx.branch, switchReleased: true };
          // Issue #5065: a refused post-switch resume of this revision restarts on the full planning prompt with
          // the submitted draft and this feedback embedded, as the session-less revision above builds it. The
          // draft is captured by value now: approvedPlan is replaced when the revised plan arrives.
          const draftBeingRevised = approvedPlan;
          const revisionItems = verdict.automatic === true ? verdict.items ?? [] : [];
          // The entry carries the structured items of an automatic revision, so a later revision with the same summary but
          // different items is not mistaken for a re-carry.
          const revisionEntry = deliveredEntry(verdict.automatic === true ? "revision:auto" : "revision:human", feedback, JSON.stringify(revisionItems));
          const revisionEarlier = recordDeliveredTexts(state, [revisionEntry]);
          const revisionSessionless = (): string | undefined => {
            if (!sessionlessRebuildAllowed(ctx, state, revisionEarlier, [revisionEntry])) return undefined;
            const advice = automatic
              ? buildAutomaticRevisionPrompt("plan", { summary: feedback, items: revisionItems }, draftBeingRevised)
              : buildRevisePlanPrompt(feedback, draftBeingRevised);
            if (!isCIFix && !isSelfImprove && announceDecisionsMemo(ctx)) decisionsMemoPlaced = true;
            return `${planPrompt}\n\n${advice}`;
          };
          const humanRevision = !automatic;
          const runRevisionTurn = async () => {
            state.wallExempt = humanRevision;
            try {
              return await this.drivePlanningTurn(
                ctx, baseConfig, resumeId, revisePrompt, drive, idleMs, budget, humanRevision, revisionSessionless,
              );
            } finally {
              state.wallExempt = false;
            }
          };
          // Issue #4806: a HUMAN revision keeps its defer window open from before the planning turn (including its
          // ask_user sub-park) until the revised gate is confirmed published and its revise settled, so no switch
          // trips between the turn and the revised gate. The runner closes it early through releaseSwitchDefer;
          // this finally closes it on every other exit (idempotent). An automatic checker revision keeps the
          // turn-only window.
          const humanDefer = !automatic && ctx.openCredentialSwitchDefer ? ctx.openCredentialSwitchDefer() : undefined;
          try {
            let turn: TurnResult & { plan: string };
            try {
              turn = humanDefer ? await runRevisionTurn()
                : ctx.deferCredentialSwitch
                  ? await ctx.deferCredentialSwitch(runRevisionTurn)
                  : await runRevisionTurn();
            } catch (error) {
              if (!(error instanceof PlanRevisionReplacedError)) throw error;
              resumeId = error.sessionId;
              verdict = error.verdict;
              serverAcceptedReplacement = verdict.automatic !== true;
              continue;
            }
            resumeId = turn.sessionId ?? resumeId;
            approvedPlan = turn.plan;
            // Decision 2: the candidate is REPLACED across a revision round.
            candidateMilestones = turn.milestones;
            gateMilestones = turn.rejectedMilestones ?? turn.milestones;
            semanticSubmission = turn.semanticSubmission;
            // PRD #362 M3c: a re-plan REGENERATES the plan summary (Decision 2), fired from
            // the gate's onPlanPersisted callback (after the re-report persists the NEW
            // plan_md) so its stale-write guard matches the new plan.
            const onPlanPersisted = this.beginPlanSummary(ctx, prdInputP);
            const gRev = await this.runThroughSwitch(ctx, state, () =>
              ctx.gatePlan!(
                approvedPlan,
                gateMilestones,
                onPlanPersisted,
                settles,
                semanticSubmission,
                humanDefer?.release,
              ),
              ctx.continueExistingPlanGate, { site: "plan_gate_revision", reopenPlanSummary: true },
            );
            if ("released" in gRev) return { branch: ctx.branch, switchReleased: true };
            verdict = gRev.value;
          } finally { humanDefer?.release(); }
        }
        if (verdict.kind === "reject")
          throw new PlanRejectedError(verdict.reason, verdict.sourceGateRevision);
        if (verdict.kind === "cancel") throw new Error(REASON_CANCELLED);
        // FAIL-CLOSED: the loop + guards above leave only `approve`; any other kind is a
        // bug (e.g. a future verdict variant) and must never fall through into implement.
        if (verdict.kind !== "approve")
          throw new TrustedExecutionRefusal(
            `unexpected plan verdict: ${(verdict as { kind: string }).kind}`,
          );
        const checkedVerdict = verdict.approval === "cross_check" || verdict.approval === "cross_check_exhausted";
        if (checkedVerdict || verdict.canonical !== undefined) {
          // Validate the entire bundle before adopting either value (checked-plan.ts).
          const canonical = validateCheckedPlanBundle(verdict.canonical, ctx.claimGeneration);
          approvedPlan = canonical.plan;
          candidateMilestones = canonical.milestones;
          drive.humanCanonicalPlan = !checkedVerdict;
          if (checkedVerdict) {
            drive.checkedPlan = true;
            drive.checkedFindings = verdict.approval === "cross_check" ? verdict.findings : undefined;
            drive.proceededPlan = verdict.approval === "cross_check_exhausted";
          }
        }
        // Issue #3178: keyed on the post-gate resumeId (a revise turn may have produced a
        // session), never ctx.sessionId. Cross-check approvals carry the canonical contract.
        drive.gateApprovedWithoutSession = !checkedVerdict && resumeId === undefined;
        // Issue #5065: this execution adopted a gate verdict, so a session-less rebuild may restate the plan.
        state.gateAdopted = true;
        approvedSelection = gateVerdictSelection(verdict.selection, ctx.approvedSelection, ctx.requestedAgentSource);
        // PRD #122 M6: freeze the APPROVED milestone breakdown for the implement loop.
        // `candidateMilestones` is block-scoped and REPLACED across revision rounds
        // (Decision 2), so this captures the final approved list — the one the loop names
        // in its prompt and the checkpoint reports progress against.
        frozenMilestones = candidateMilestones;
      } // end of the plan-and-gate block skipped by a pre-approved resume

      // A ci_fix run whose approved plan is a not_code verdict is done: no code to
      // implement, no branch to push. The run completes with the diagnosis as its
      // value (PRD #6). Detected AFTER approval so a human confirmed the verdict.
      if (isCIFix && isNotCodePlan(approvedPlan)) {
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: {
            text: "diagnosis: not a code problem — completing with no fix",
          },
        });
        this.log.info("ci_fix run: not_code verdict", { run_id: ctx.runId });
        return { branch: ctx.branch, fixVerdict: "not_code" };
      }

      drive.resumeId = resumeId;
      drive.frozenMilestones = frozenMilestones;
      drive.approvedPlan = approvedPlan;
      drive.approvedSelection = approvedSelection;
      drive.preApproved = preApproved;
      drive.decisionsMemoPlaced = decisionsMemoPlaced;
      drive.budget = budget;
      return undefined;
  }

  /**
   * Phases P6-P8 (PRD #949 M3): post-plan roster setup, the milestone/turn loop, and
   * result assembly. No early returns — the sole `return result` at the end is the
   * method's only return, so it hands back to run(), which returns it and runs the
   * finally. The declared* accumulators, scopeCapped and the stall triple stay locals
   * here (the finally never reads them); only what crosses a phase boundary is carried.
   */
  private async phaseRunLoop(
    ctx: RunContext,
    drive: DriveState,
  ): Promise<ExecutorResult> {
    const {
      depsInstall,
      leadModel,
      implementSpawnModel,
      assembled,
      survivorNames,
      prepared,
      baseConfig,
      repoInstructionsBlock,
      preToolUse,
      isIssueRun,
      frozenMilestones,
      state,
      idleMs,
      initialWallMs,
      toolEnv,
      environmentFacts,
    } = drive;
    const preApproved = drive.preApproved!;
    const decisionsMemoPlaced = drive.decisionsMemoPlaced === true;
    const approvedPlan = drive.approvedPlan!;
    const approvedSelection = drive.approvedSelection!;
    const budget = drive.budget!;
    let { depsResults, depsTruncated } = drive;
    let resumeId = drive.resumeId;
    let maxIterations = drive.maxIterations;
    let latestProgress = drive.latestProgress;
    let maxServedWallMs = drive.maxServedWallMs;

      // --- Join the JS dependency install (PRD #121 M2) ---------------------
      // The IMPLEMENT phase must never race the install. Past this point the agent
      // runs `npm test` / `vitest` / `tsc`, and will run its own `npm ci` if it thinks
      // deps are missing; npm has NO cross-process `node_modules` lock, so a concurrent
      // worker-side install in the same dir would corrupt the tree. Joining here is what
      // makes that impossible FOR THE IMPLEMENT TURNS — placed after the not_code return
      // above, so a ci_fix that never implements does not wait for deps it will not use.
      //
      // RESIDUAL, AND IT IS NOT CLOSED BY THIS JOIN: the PLAN turn can do the same thing.
      // It runs under `permissionMode: "bypassPermissions"` with full Bash, and
      // guardrails.ts has no package-manager rule of any kind (verified: it screens git
      // push/history/config, credential reads, /proc, secret paths, `env` and docker —
      // nothing about npm/pnpm/yarn/bun). So a planning agent exploring the repo can run
      // `npm ci` in a dir this install is mid-flight in. That window is DELIBERATE — the
      // overlap is the entire wall-clock argument for starting before the plan turn — so
      // it is named here rather than fixed; closing it would mean giving the overlap up.
      //
      // Worth knowing what it costs, because it is worse than "the deps are missing": a
      // half-written `node_modules` still EXISTS, so `defaultCheckRunner`'s
      // `requires: "node_modules"` pre-flight passes, the check runs against a corrupt
      // tree, and it FAILS — accusing good code of failing, which is the one thing
      // self-improve.ts's status mapping exists to prevent.
      ({ results: depsResults, truncated: depsTruncated } =
        await this.joinDepsInstall(ctx, depsInstall));

      // --- Apply the agent selection at the gate boundary (PRD #37 Decision 5) ---
      // The plan turn ran with the OWN subagents; the approved selection now decides
      // the roster for the implement phase. The lead ALWAYS stays uzi's builtin from
      // the claim, so only the subagents change: rebuild the agents map, the
      // Agent-guard hook (its allowSet is frozen at construction — an excluded or
      // repo-sourced subagent must be denied), the lead system prompt (a repo-source
      // run adds the untrusted-review passage), and the subagent names fed to the
      // implement prompt. Malformed selection resolves to `own`, never repo — true of
      // an INVALID selection, and it does NOT generalise to "we never silently pick
      // repo": an ABSENT selection resolves to repo when a roster was detected, which
      // is what a gate-less run and an older server both get (see further up).
      const repoAvailable = (ctx.repoAgents?.length ?? 0) > 0;
      const resolved = resolveAgentSelection(approvedSelection, repoAvailable, ctx.requestedAgentSource);
      if (resolved.note)
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: { text: resolved.note },
        });
      const selection = resolved.selection;
      // Skill scoping is source-dependent from here (PRD #72 M1): `own` keeps the
      // per-template allocations assembled above; `repo` gives every subagent the
      // full survivor set, since a repo roster has no template rows to allocate
      // against. survivorNames is the filter in both cases, so a skill dropped by
      // the cap or a collision is unreachable either way.
      // Template effort (N2/N5): fill from the lead's resolved effort on a copy; the
      // `assembled.subagents` entries selectSubagents may return by reference stay untouched.
      const selectedRoster = selectSubagents(
        selection.source,
        assembled.subagents,
        ctx.repoAgents ?? [],
        selection.exclusions,
        survivorNames,
        prepared.repoSurvivorNames,
        buildRunEnvBlock(ctx.injectedRunEnv),
      );
      const selectedSubagents = fillSubagentEffort(selectedRoster, state.implementRequest.effort);
      // PRD #305: apply the implementation model override to either source's copied roster.
      // The plan roster used its own copy; effort pins and this phase's effort are preserved.
      if (ctx.config?.override_subagent_model && leadModel) {
        applySubagentModelOverride(selectedSubagents, leadModel);
      }
      if (ctx.provider) {
        assertAgentModelsMapped(selectedSubagents, ctx.provider.model_map);
        // Issue #5115: as for the plan roster; `inherit` is the implement lead and an unpinned effort follows
        // the implement request.
        for (const notice of applyProviderSubagentEffort(selectedSubagents, pinnedSubagentEfforts(selectedRoster),
          { model: implementSpawnModel, effort: state.implementRequest.effort, builtin: leadEffortIsBuiltin(ctx.config, "implement") },
          ctx.provider.model_map)) state.noteProviderEffort(notice);
      }
      // Issue #2471: a guard-bound run shapes the implement roster the same way as the plan roster.
      const selectedShaped = drive.lane ? shapeGuardedGrants(selectedSubagents) : undefined;
      const implementAgents = selectedShaped ? selectedShaped.agents : selectedSubagents;
      const implementUnavailable: UnavailableRole[] = selectedShaped ? selectedShaped.unavailable : [];
      const selectedNames = Object.keys(implementAgents);
      if (implementUnavailable.length > 0) {
        this.log.warn("implement roster: subagents unavailable under the memory guard", {
          run_id: ctx.runId,
          unavailable: implementUnavailable.map((role) => role.name),
        });
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: {
            text: `not implementing with ${implementUnavailable.map((role) => `${role.name} is unavailable on this run: ${role.reason}`).join("; ")}`,
          },
        });
      }
      // PRD #266 M1: the implement roster's own capability map. Derived from
      // `selectedSubagents` — NOT the plan-turn `subagentCanWrite` built off
      // `assembled.subagents` — because the repo-source path's defs come from the repo
      // roster and are absent from `assembled.subagents`, so reusing the plan map would
      // miss every repo name and mislabel a write-capable repo subagent read-only.
      // `selectedSubagents` is pre-strip on both sources (effort-filled copies of the assembled
      // or freshly-mapped repo defs), which is exactly M1's "implement-turn defs".
      const selectedCanWrite = subagentWriteCapabilities(selectedSubagents);
      drive.enableImplementationSignals();
      const implementConfig: ClaudeTurnConfig = {
        ...baseConfig,
        agents: implementAgents,
        systemPrompt: buildLeadSystemPrompt(assembled.leadSystemPrompt, {
          repoSourced: selection.source === "repo",
          kind: ctx.kind,
          repoInstructions: repoInstructionsBlock,
          harness: "claude",
          // Issue #3272: an owner-supplied plan skips the gate; the implement prompt says so.
          seeded: isSeededOwnerPlan(ctx),
          ...(drive.lane ? { guardedCommand: { unavailable: implementUnavailable } } : {}),
        }),
        preToolUse: preToolUse(selectedNames, true, implementUnavailable),
        mcpServers: baseConfig.mcpServers,
      };
      // PRD #3252: baseConfig carries the PLAN pair; the implement turns take the implement pair.
      // An unresolved value deletes the key (never `model: undefined`), so the SDK default applies.
      if (implementSpawnModel) implementConfig.model = implementSpawnModel;
      else delete implementConfig.model;
      if (state.implementRequest.effort) implementConfig.effort = state.implementRequest.effort;
      else delete implementConfig.effort;
      // Issue #5115: the built-in flag follows the implement request, never the plan pair baseConfig carries.
      if (leadEffortIsBuiltin(ctx.config, "implement")) implementConfig.effortBuiltin = true;
      else delete implementConfig.effortBuiltin;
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

      // --- Phase 2: implement ⇄ review loop --------------------------------
      // PRD #209 (M2 validation): the seeded plan BODY must reach the first implement turn.
      // A session-less seeded run (row 2 cold start, or a requeued seeded run whose
      // transcript was dropped) has no plan turn AND no resumable session carrying the plan,
      // so without this the model never sees the user's plan and falls back to the issue —
      // defeating the feature. Gated on the ABSENCE of a session: a seeded RESUME already
      // has the plan in its session (byte-identical), and every non-seeded path leaves this
      // undefined. buildImplementPrompt embeds it first-turn-only, as authoritative
      // instructions (D5), never untrusted-fenced. The gate is embedSeededPlan (extracted
      // so its defense-in-depth `seeded` term is testable — see that function's doc).
      // Repeat the checked server contract on every implement attempt: an interrupted
      // first attempt may not have delivered it to the model or updated the old session.
      // Serialize the entire approved list, including nested values and explicit [].
      // Until an owner completion decision supersedes it, repeat the enrolled contract, including a
      // human approval arriving after reclaim at an open gate with a surviving draft session.
      // Missing frozen milestones remain unknown (null), never an inferred empty list.
      const repeatingContract = drive.checkedPlan || drive.humanCanonicalPlan || ctx.repeatApprovedPlan === true;
      if (repeatingContract && hasClaimedOwnerCompletionScope(ctx)) drive.approvedContractSuperseded = true;
      const checkedContext = repeatingContract
        ? checkedImplementationContext(approvedPlan, frozenMilestones ?? null, ctx.issuesMode) +
          renderPlanApprovalAdvice(drive.checkedFindings, undefined, ctx.issuesMode) +
          (drive.proceededPlan ? PLAN_CHECK_UNMENTIONED_NOTE : "") : "";
      const seededPlanBody = embedSeededPlan({
        preApproved,
        seeded: ctx.seeded === true,
        // PRD #759 M4: a provably-reviewed cross-worker resume has no session carrying the
        // plan either, so the plan body must ride the implement prompt (FLAG C / R3).
        reviewedResume: ctx.reviewedPlanResume === true,
        // Issue #3178: a plan approved at the gate with no session to carry it.
        gateApprovedWithoutSession: drive.gateApprovedWithoutSession === true,
        hasSession: !!ctx.sessionId,
      })
        ? approvedPlan
        : undefined;
      let iteration = 0;
      // Issue #1800: SYSTEM texts only (completion rework, clarification answer, secret
      // remediation): worker-authored turn prompts that own the next implement turn outright.
      // Owner follow-ups never ride this variable; they live in ownerBatch below.
      let followUp: string | undefined;
      // Issue #5065: the follow-up text built from a park_run answer (bare answers, the question is not restated), so a
      // session-less rebuild of the turn that carries it fails closed.
      let parkRunFollowUp: string | undefined;
      let completionRework: { text: string; answered: boolean } | undefined;
      // Issue #1800 / #3137: the owner's follow-up batch (never empty), built (fillOwnerBatch) from steering ONLY immediately before an
      // ordinary implement prompt is built, carried across loop iterations, and cleared only when
      // the turn whose prompt held it first yields a model-evidencing event (evidencesModelProcessing;
      // every entry stamped included then, exactly once).
      // A turn that throws, parks, walls, pauses or is restarted first keeps it for the next turn.
      let ownerBatch: Array<{ id: number; body: string }> | undefined;
      // Issue #1800: the first id of the held owner batch the interactive-park branch already ran an extra
      // turn for, so that branch is taken at most once per held batch.
      let serviceTriedId: number | undefined;
      // Issue #1800: follow-ups the interactive park received while ownerBatch was still held,
      // in arrival order. They are already consumed from the server; the queue is in-memory only.
      // They refill the slot at the loop top (ahead of a fresh pull) and are serviced once the
      // held batch reaches the model. A follow-up stranded by a run end stays
      // consumed-but-not-included; the worker re-queues it at its next claim (from the claim-time
      // GET of consumed follow-ups), not the server.
      const queuedOwner: Array<{ id: number; body: string }> = [];
      // PRD #517 M3 (Fix 3): latches TRUE the first time this run parks at an interactive
      // follow-up. The first-turn-only prompt scaffolding (the "your plan was approved"
      // framing, priorWork/deps notes, and the base-commit note) must be emitted on the
      // GENUINE first turn of the whole run, never on a resumed follow-up turn — a follow-up
      // is not a newly-approved plan, and its base-commit note would re-inject the ORIGINAL
      // base across already-landed follow-up work. So `first` is `iteration === 1 &&
      // !hasParked`, not `iteration === 1` (the per-follow-up counter resets to 0 on each
      // follow-up). A non-interactive run never parks, so this stays false and its `first`
      // behaviour is byte-identical to before.
      let hasParked = false;
      let finalizing = false;
      // PRD #390 M3 (D2/D4): mid-run milestone-reporting enforcement state. progressMissedLastTurn
      // escalates the NEXT turn's prompt; consecutiveMisses counts work turns that left the tracker
      // with no milestone in progress. Bounded, feed-only, never fails the run.
      let progressMissedLastTurn = false;
      let consecutiveMisses = 0;
      // Issue #281: no-progress / terminal-refusal detection state.
      let stallStreak = 0;
      // Issue #3139: the worker-initiated no-progress stall detector, independent of the #281 text
      // streak above. It never reads the lead's text; the served attempt count and completed count
      // are refreshed at every loop-top boundary. An absent attempt count means ineligible; an
      // absent completed count falls back to the milestones this flight has seen.
      const noProgress = new NoProgressStallTracker();
      let lastServedCompletionAttempts: number | undefined;
      let lastServedCompletedCount: number | undefined;
      let lastStallFingerprint: string | undefined;
      let lastStallText: string | undefined;
      // The detector trips only on STALL_LIMIT CONSECUTIVE qualifying refusal turns. The
      // checkpoint and clarification/follow-up paths `continue` past the detector below, so
      // each must clear the streak first — otherwise a checkpoint or clarification turn
      // between two refusals leaves the streak intact and three NON-consecutive refusals
      // trip it (CodeRabbit #655). A bypassing turn is progress or new input, never a repeat.
      const resetStallState = () => {
        stallStreak = 0;
        lastStallFingerprint = undefined;
        lastStallText = undefined;
        noProgress.reset();
      };
      // PRD #1226 M3 (D3): completion-interlock attempt-loop state, DISTINCT from the #281 prose
      // stall state above but sharing STALL_LIMIT. completionAttempted latches true once the
      // first structural attempt has run — it gates the post-attempt failure routing.
      // Zero-attempt iteration parks use authoritative history separately. The completion fingerprint is
      // (sorted unmet ids, head, worktree fingerprint); an identical fingerprint across
      // consecutive attempts advances completionStallStreak, and STALL_LIMIT identical attempts
      // route to the hold. completionHeld latches the reason when the run entered the hold, so it
      // survives the `break` into the ExecutorResult (like pausedAt/scopeCapped).
      let completionAttempted = false;
      const history = new CompletionHistory();
      // The runner withholds this capability on review targets and isolated fetches.
      const iterationParkSupported = ctx.config?.iteration_park_version === 1 &&
        !!ctx.parkForIteration && !ctx.interactive &&
        ["issue", "mr_rework", "ci_fix", "task", "prompt", "self_improve"].some(kind => kind === ctx.kind);
      let resumeSecretPreflightPending = iterationParkSupported && ctx.resumed === true;
      let iterationParked: ExecutorResult["iterationParked"];
      const parkIteration = async (iterationCount: number): Promise<boolean> => {
        // Only the latest authoritative zero admits a park. A historical positive
        // survives later zero/missing ACKs; a local false latch proves nothing.
        if (!iterationParkSupported || lastServedCompletionAttempts !== 0 ||
            completionAttempted || history.priorAttempt) return false;
        const ready = await this.runThroughSwitch(ctx, state, async () => {
          this.throwIfTerminal(ctx);
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
          throwIfDiskStop(ctx);
          if (state.tripReason) throw this.tripError(state);
          await this.closeAndSettlePlanSummary();
          this.throwIfTerminal(ctx);
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
          throwIfDiskStop(ctx);
          if (state.tripReason) throw this.tripError(state);
        }, undefined, { site: "implement_ready" });
        if ("released" in ready) { switchReleased = true; return true; }
        // Capture is outside the switch retry wrapper. Once entered, a switch
        // is deferred by the park ACK; a give-up must never re-enter capture.
        iterationParked = { outcome: await ctx.parkForIteration!({ iterationCount, maxIterations }) };
        // Every outcome stops this flight; a refusal never authorizes a redrive.
        return true;
      };
      let completionStallStreak = 0;
      let lastCompletionFingerprint: string | undefined;
      let completionHeld: { reason: string } | undefined;
      // PRD #1497 M2: latched when the run PARKED at its wall-clock limit (the capture-first wall
      // park took, or its report was undeliverable so the flight ends non-terminal keeping the work,
      // D17). Hoisted like completionHeld/pausedAt so it survives the `break` into the ExecutorResult;
      // the runner reads it in phasePublish to SKIP finalize (the wall seam already parked the run or
      // left it non-terminal, and the finally preserves clone + HOME).
      let walled: { reason: string } | undefined;
      // PRD #3252 D8: latched when implement-phase verification fails, before or after prompt release.
      let phaseSwitchHeld: NonNullable<ExecutorResult["phaseSwitchHeld"]> | undefined;
      // Issue #5220: latched when a wall stop (park or hold, taken or refused) was requested without
      // capture because the guarded lane's turn-end join failed; the result then carries laneUnsettled.
      let laneUnsettledStop = false;
      const stopAtWall = async (reason = REASON_WALL): Promise<boolean> => {
        if (!ctx.completionInterlock || !(completionAttempted || history.priorAttempt)) return false;
        // Only a WALL stop takes the uncaptured route; a completion-budget hold keeps today's behaviour
        // (since #5267 an unsettled lane no longer reaches that hold in the implement loop).
        const settlement = reason === REASON_WALL ? laneSettlement(state) : {};
        if (settlement.laneUnsettled) laneUnsettledStop = true;
        if (await this.routeSummaryHold(ctx, reason, true, { allowDegradedCapture: true, ...settlement }))
          completionHeld = { reason };
        else walled = { reason };
        return true;
      };
      const parkWall = async (at: { completedCount: number; total?: number }): Promise<WallParkOutcome | "stopped" | undefined> => {
        const settlement = laneSettlement(state);
        const outcome = await this.parkForWall(ctx, { ...at, ...settlement });
        // A settled or undeliverable sink already owns the nonterminal stop, as in Codex.
        if (outcome === "parked" || outcome === "undeliverable") {
          if (settlement.laneUnsettled) laneUnsettledStop = true;
          return outcome;
        }
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
        if (outcome === "refused") {
          const refresh = ctx.takeWallParkRefresh?.();
          history.observe(refresh?.completionAttempts);
          if (await stopAtWall()) return "stopped";

        }
        return outcome;
      };
      // Issue #5220: a wall-park outcome that would let the run dispatch another provider turn (a refusal, or
      // no seam wired) never does so on a guarded lane whose turn-end join failed: the lane refuses every
      // command from here on. The precedence every other post-park check uses comes first. Unlike the
      // planning sink, a newer `now` pause or pending credential switch is not re-raised: inside the implement
      // turn catch it cannot be re-routed, and a capture-taking pause park on an unsettled lane is what this
      // avoids. A no-op on a settled lane, so the legacy fall-throughs are unchanged.
      const stopIfLaneUnsettled = (): void => {
        if (!state.laneSettlementFailure) return;
        this.throwIfTerminal(ctx);
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
        if (state.tripError) throw state.tripError;
        throwIfDiskStop(ctx);
        throw state.laneSettlementFailure;
      };
      // Hoisted: `turn` is declared INSIDE the loop, so the return below cannot see
      // it and the terminating turn's declaration would be discarded by `break`.
      let declaredPrdPath: string | undefined;
      // PRD #265 M1: hoisted for the same reason as declaredPrdPath — the terminating
      // turn's signal_done declaration must survive the `break` below to reach the
      // completed report.
      let declaredMilestonesCompleted: string[] | undefined;
      // issue #279: hoisted for the same reason as declaredPrdPath — the terminating turn's
      // signal_done report_only/summary declaration must survive the `break` below to reach
      // the final ExecutorResult (and thence the runner's report-only completion path).
      let declaredReportOnly = false;
      let declaredSummary: string | undefined;
      // PRD #929 M2: hoisted for the same reason as declaredSummary — the terminating turn's
      // signal_done proposal must survive the `break` below to reach the final ExecutorResult
      // (and thence the runner's prompt-run completion report).
      let declaredProposal: Proposal | undefined;
      // PRD #1798 M2 (D4): hoisted for the same reason as declaredProposal. Stamped with the
      // worktree HEAD on the done turn that declared it.
      let declaredPrSummary: PrSummaryClaim | undefined;
      // Issue #2083: hoisted for the same reason; last-wins across signal_done turns.
      let declaredDecisionsMemo: string | undefined;
      let declaredNonClosing: { reason: string } | undefined;
      // Issue #2083: latched once the memo block rode an implement prompt (an ask_user turn
      // re-enters the first-turn branch, so the first-turn test alone would re-send it).
      let decisionsMemoImplementInjected = false;
      // Issue #3149: one-shot latch for the earlier-owner-follow-up history of a reviewed-plan resume,
      // spent when the carrying turn completes.
      // Not `first`: the held-batch service path resets `iteration` to 0 without setting hasParked.
      let priorOwnerHistoryPlaced = false;
      // Execution lifetime, independent of iteration resets and system/rework turns.
      // Consumed at harness dispatch after refreshCodeCrossCheckTools has settled.
      let interruptedOwnerDispatched = false;
      // Issue #5065: latched when the first-owner hook dispatched a non-empty interrupted-calls note or the run
      // carries an interrupted snapshot. The calls getter is invalidated by the lifecycle re-arm of every applied
      // switch, so the post-switch rebuild gate reads this latch instead of re-querying it.
      let interruptedContextDelivered = false;
      // Issue #5065: the interrupted-calls note the ORIGINAL dispatch appended ("" when none). An in-place replay
      // re-runs the hook after the lifecycle re-arm invalidated the calls getter, so it can append less.
      let interruptedNoteDelivered = "";
      // Issue #3174: in-place restart carry-over of an aborted implement turn (see prepareInPlaceRestart).
      let replayFirstTurn = false;
      let carriedSafetySteer: string | undefined;
      // Owner follow-up ids already receipted (followUpIncluded) this execution: once per id.
      const receiptedOwnerIds = new Set<number>();
      // PRD #634 M3: latched when the operator's scope ceiling truncates the run at the loop
      // top (the honor gate below). Hoisted like the other loop-latched locals so it survives
      // the `break` into the ExecutorResult assembly. Issue runs only.
      let scopeCapped: { completedCount: number; total?: number } | undefined;
      // Issue #1514: the most recent served scope fields, kept so the done exit (which never
      // reaches the loop-top gate again) can apply the same ceiling.
      let lastServedScope: { scopeCeiling?: number; completedCount?: number; completedIds?: string[] } | undefined;
      // Issue #1514: every completed id seen this run (progress reports + signal_done declarations);
      // latestProgress is pruned/replaced across checkpoints, so the done-exit cap reads this union.
      const seenCompletedIds = new Set<string>();
      // PRD #1190 M2: latched when an owner-requested pause parked the run (the loop-top pause
      // branch, or the `now` pause caught around driveTurn below). Hoisted like scopeCapped so it
      // survives the `break` into the ExecutorResult assembly. ANY kind (NOT gated on isIssueRun).
      let pausedAt: { completedCount: number; total?: number } | undefined;
      let clarificationRounds = 0;
      // PRD #1247 M5b (data-integrity fix): latched TRUE when a held-state credential switch RELEASED
      // the claim IN PLACE (ctx.attemptCredentialSwitch → "released") from a live implement turn, an
      // ask_user question, or an interactive follow-up wait. Hoisted like pausedAt/scopeCapped so it
      // survives the `break` into the ExecutorResult assembly; the runner reads it in phasePublish to
      // SKIP finalization (the release already requeued the run for a reclaim on the new token). A
      // give-up does NOT set it — the run continues on the old token instead.
      let switchReleased = false;
      // PRD #1190 M2 (N1): honour a seeded/steered pause at the FIRST loop boundary as an
      // ACK-independent fallback. On a resume claim.pause_pending seeded steering.pauseMode; read it
      // here (ctx.pauseModeRequested) and treat a set mode as an initial pause request at the first
      // boundary, so a resumed pause parks even if the running-report ACK's pauseRequested regressed
      // (an older/buggy server). ONE-SHOT: the server ACK is the authoritative re-arm from the first
      // boundary on (it clears the request after each attempt), so consulting the sticky mode every
      // iteration would re-attempt a park on a run that already handled its pending pause.
      let seedPauseFallback = ctx.pauseModeRequested?.() != null;
      for (;;) {
        iteration++;
        // PRD #1190 rework (N2): re-check the steering cancel flag at each loop boundary. A cancel
        // that arrives AFTER a declined `now`-park cannot re-fire the shared abort controller — the
        // `now` pause already aborted it and its once-listener is spent — so without this re-check
        // the run would ignore the cancel until it self-completed. The NORMAL in-flight cancel is
        // unaffected: it aborts the LIVE turn, which throws Error(REASON_CANCELLED) from driveTurn
        // before control returns here. Throwing the same error takes the identical terminal cancel
        // path, so a late cancel is honored exactly like an in-flight one.
        this.throwIfTerminal(ctx);
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
        // PRD #1809 D4: a worker-local `disk` stop parks at the next boundary, UNCONDITIONALLY. Its
        // turn drop is first-wins with every other trip (trip()), so a stop that landed while a
        // declined owner `now` park, a given-up credential switch or a refused wall park was being
        // handled was swallowed by that path's `tripReason = undefined; continue`; checking the
        // sticky mode here (not only inside the pause branch below) is what still parks it.
        throwIfDiskStop(ctx);
        // issue #2213: stop at the boundary, before the iteration report and the next prompt.
        assertResidueQuarantineOpen("provider_turn");
        // PRD #122 M2: report the iteration (carrying the latest milestone progress) and
        // apply the server-served effective budget. The cap only ever RISES (a scaled run
        // gets more turns; a single/zero-milestone run's ACK carries none, so this is
        // inert and REASON_MAX_ITERATIONS still trips at the default — the regression gate).
        const served = finalizing ? undefined : await ctx.reportIteration?.(iteration, latestProgress);
        this.throwIfTerminal(ctx);
        if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
        history.observe(served?.completionAttempts);
        lastServedCompletionAttempts = served?.completionAttempts;
        lastServedCompletedCount = served?.completedCount;
        const boundaryCap = isIssueRun ? scopeCapAtBoundary({
          served, frozen: frozenMilestones ?? ctx.frozenMilestones,
        }) : undefined;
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
          if (
            typeof served.maxIterations === "number" &&
            served.maxIterations > maxIterations
          ) {
            maxIterations = served.maxIterations;
          }
          // PRD #1189 M1 (D6): prefer the served TOTAL wall (frozen budget + owner extension)
          // when present, falling back to the plain scaled wall for back-compat with an older
          // api that does not serve the total. The wall is PAUSED across the plan gate and
          // debited only in-turn (armWall/disarmWall), so at loop-top essentially the full
          // remaining budget is intact; adding the DELTA above the largest served wall seen
          // scales the worker's hard wall to match the sweeper's effective timeout. This is
          // MONOTONIC and UPWARD-ONLY: it re-arms on the first milestone scale AND on every
          // later extension (a second bump is not swallowed by a latch), and it never shortens
          // the wall from a smaller-or-equal served value — an extension only ever grows it,
          // and the worker never trips REASON_WALL before the (always >=) server deadline.
          const servedWallSeconds = served.totalWallSeconds ?? served.wallSeconds;
          if (typeof servedWallSeconds === "number") {
            const servedMs = servedWallSeconds * 1000;
            if (servedMs > maxServedWallMs) {
              state.wallRemainingMs += servedMs - maxServedWallMs;
              maxServedWallMs = servedMs;
            }
          }
        }
        // Interlocked rework continues directly to this boundary. Check its existing attempt
        // state after the fresh cap and any upward budget lift, before another provider turn.
        if (isIssueRun && ctx.completionInterlock && completionAttempted && iteration > maxIterations) {
          if (await this.routeSummaryHold(ctx, REASON_MAX_ITERATIONS, completionAttempted)) {
            completionHeld = { reason: REASON_MAX_ITERATIONS };
            break;
          }
          throw new Error(REASON_MAX_ITERATIONS);
        }
        // PRD #1190 M2: owner-requested pause boundary. SEPARATE from the scope block above and
        // deliberately NOT gated on isIssueRun — three of the four pausable kinds (task, prompt,
        // self_improve) are not issue runs, so a prompt run with no frozen milestones must park on
        // the first true ACK too. The SERVER owns the boundary decision (Decision 4): it answers
        // `pauseRequested` on the running-report ACK (true for a `now` pause, or a `milestone`
        // pause once the in-flight milestone completed / on a run with no frozen list). The worker
        // just HONOURS the boolean here. parkForPause publishes the checkpoint FIRST and reports
        // `paused` only if it lands; on a park it breaks, else the run CONTINUES (the server has
        // cleared the request, so the next ACK carries false).
        //
        // PRD #1190 rework (N1): `seedPauseFallback` OR-s in a seeded/steered pause at the FIRST
        // boundary as an ACK-independent fallback (see its declaration), so a resumed pause parks
        // even if the ACK's pauseRequested regressed. It is consumed (set false) on the first
        // boundary that evaluates it, so the server ACK is authoritative thereafter.
        if (served?.pauseRequested || seedPauseFallback) {
          seedPauseFallback = false; // one-shot: the server ACK is authoritative from here on
          const at = {
            completedCount:
              served?.completedCount ?? latestProgress?.completed.length ?? 0,
            total: frozenMilestones?.length,
          };
          // PRD #1497 M2: a `wall` pause takes the CAPTURE-FIRST wall park (D4), NOT handlePausePark.
          // The sweep makes pauseRequested true for a `wall` request at once (M1), and a re-claim with
          // pause_pending + pause_mode='wall' arrives here via seedPauseFallback — either way the
          // pending mode reads `wall`. A post-attempt run never reaches here for a wall (the server's
          // #1226 carve-out steers it to the completion hold via budgetExhausted below instead), so
          // this pre-attempt boundary parks it at the wall.
          // PRD #1809 D4: a worker-local `disk` stop is never an owner pause park.
          throwIfDiskStop(ctx);
          if (ctx.pauseModeRequested?.() === "wall") {
            if (await stopAtWall()) break;
            const outcome = await parkWall(at);
            if (outcome === "stopped") break;
            if (outcome === "parked" || outcome === "undeliverable") {
              walled = { reason: REASON_WALL };
              break;
            }
            if (outcome === "cancelled") throw new Error(REASON_CANCELLED);
            // "refused": the owner extended in the window, so the run CONTINUES. Clear the sticky
            // wall mode (else the next boundary re-routes here) and fall through to the turn; the
            // wall lifts from the next reportIteration's served total. "undefined" (no seam wired —
            // stub/test) also falls through, treating the wall as un-parkable (legacy behaviour).
            // Issue #5220: neither falls through on a lane whose turn-end join failed.
            if (outcome === "refused" || outcome === undefined) {
              if (outcome === "refused") ctx.clearWallMode?.();
              stopIfLaneUnsettled();
            }
          } else if (await this.requestPause(ctx, at)) {
            pausedAt = at;
            break;
          }
        }
        // Preserve the owner-pause boundary's precedence, then stop on a server-observed
        // historical wall or the existing completion-budget steer before dispatching again.
        if ((history.wallSpent(served) || served?.budgetExhausted) &&
            await stopAtWall(served?.budgetExhausted ? REASON_COMPLETION_BUDGET_EXHAUSTED : REASON_WALL)) break;
        // PRD #1809 D4 (soft layer): the per-run cache cap, at this turn boundary. The governor
        // measures the run's caches and, over the cap, trims them only at a proven quiet point (the
        // probe: no process of the run alive). A run that stays over the cap parks here, through
        // the runner's process-ending data_volume_full park (preventive, uncounted), which drops
        // its caches on the way out.
        const capVerdict = await ctx.cacheCapBoundary?.(() => this.runProcessAlive());
        // A hard stop requested while the boundary measured or trimmed wins: it is the COUNTED
        // park, whatever the soft layer concluded.
        throwIfDiskStop(ctx);
        if (capVerdict === "park") throw new DiskParkSignal(true);
        await this.warnLiveWritersAtConfigReset();
        // Checkpoints bypass the post-turn limit. Refresh budget/history and honor
        // controls first; a clarification still owns the uncompleted current turn.
        if (iteration - 1 >= maxIterations && !state.tripReason && state.wallRemainingMs > 0 &&
            await parkIteration(iteration - 1)) break;
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: { text: `implement/review iteration ${iteration}` },
        });
        // PRD #1416 M2: drain the worker-authoritative safety steer BEFORE building the implement
        // prompt, so an M2-armed steer reaches the next turn and an M5-armed steer reaches
        // iteration 1. Every iteration (including the first), and AHEAD of the owner follow-up
        // pull just below — it is rendered as worker guidance OUTSIDE the <follow_up> fence (see
        // buildImplementPrompt).
        // Issue #3174: a steer carried from an in-place restart yields to a newer one armed since.
        const safetySteer = ctx.pullSafetySteer?.() ?? carriedSafetySteer;
        carriedSafetySteer = undefined;
        const replay = replayFirstTurn;
        replayFirstTurn = false;
        state.turnEvidencedSessions = new Set<string>();
        const turnResume = resumeId;
        // Issue #1800: fill the owner slot (only when empty) and decide who owns this turn. A system
        // text owns it outright: the owner follow-up is neither pulled nor rendered then and waits
        // in its slot for the next ordinary turn.
        // A resumed invocation can have lost the previous turn's remediation text
        // when iteration capture ended it. Re-derive guidance before its first work
        // turn, including an attempt-path restore with no surviving provider session.
        // Only remediate owns the prompt; the done/finalize gates remain authoritative.
        if (resumeSecretPreflightPending && !state.tripReason) {
          let decision: SecretRemediationDecision | undefined;
          try {
            decision = await ctx.secretRemediationGate?.({ unpublishedOnly: true });
          } catch (e) {
            if (e instanceof SecretRemediationStoppedError) this.routeSecretRemediationStop(ctx);
            throw e;
          }
          resumeSecretPreflightPending = false;
          this.throwIfTerminal(ctx);
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
          throwIfDiskStop(ctx);
          if (decision?.action === "remediate") followUp = decision.followUp;
          // A switch/pause/wall arriving during the await still goes through the
          // ordinary turn's interruption checks before any model event.
        }
        // Issue #4258: the advisory mid-run secret remediation seam, only at a boundary no control
        // owns and no system text owns (a clarification answer or verdict text in followUp, which
        // also covers a resume-preflight remediate just above, or a completion rework). The trigger
        // stays pending for a later boundary otherwise. A terminal fence, sticky cancel or disk stop
        // arriving during the await is stopped by the explicit post-await checks below; pause,
        // wall, credential switch and shutdown are routed by the turn's own interruption checks
        // before any model event. Remediate replaces this turn's prompt and adds no turn.
        // An exhausted wall (armWall trips it before the next dispatch) must not spend an attempt
        // on guidance no turn would carry.
        if (!ctx.interactive && !state.tripReason && state.wallRemainingMs > 0 && followUp === undefined &&
            !completionRework && ctx.midRunSecretRemediation) {
          const decision = await ctx.midRunSecretRemediation();
          this.throwIfTerminal(ctx);
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
          throwIfDiskStop(ctx);
          if (decision.action === "remediate") followUp = decision.followUp;
        }
        const reworkForTurn = completionRework;
        completionRework = undefined;
        if (repeatingContract && reworkForTurn?.answered) drive.approvedContractSuperseded = true;
        if (followUp === undefined && !reworkForTurn) ownerBatch ??= fillOwnerBatch(queuedOwner, ctx);
        const ownerRides = followUp === undefined && !reworkForTurn ? ownerBatch : undefined;
        const ownerFirstEvent = ownerRides
          ? () => {
              if (ownerBatch !== ownerRides) return;
              ownerBatch = undefined;
              for (const f of ownerRides) {
                if (receiptedOwnerIds.has(f.id)) continue;
                receiptedOwnerIds.add(f.id);
                ctx.followUpIncluded?.(f.id);
              }
            }
          : undefined;
        // PRD #1064 M1 (Decisions 1/2): a per-turn progress observer. It owns the diff base
        // (seeded from the loop-scope latestProgress, the previous turn's final snapshot, so
        // a transition already seen does not re-emit, unioned with the server's served
        // completed ids so a resumed execution does not re-announce completions) and the
        // frozen titles, emits the
        // transition frames, and enqueues the immediate push. Built fresh per turn so a
        // milestone reported in_progress then completed WITHIN the turn (two SDK messages)
        // diffs correctly across the turn's several observations.
        const onProgress = makeProgressObserver(
          ctx,
          latestProgress,
          frozenMilestones,
          lastServedScope?.completedIds,
        );
        // issue #1197 (D-RC2b): a resumed implement turn that returns POSITIVELY empty
        // (0 turns, no activity) is retried in-process and, if still empty, escalated to
        // the recovery_wait park (TransientRecoveryError) instead of terminal-failing —
        // covering the RC2 resume-empty-turn incident on the implement path too.
        // Issue #2083: the memo rides the FIRST implement prompt only when this conversation has
        // not seen it: no session resumed (a resumed session already saw it in its plan prompt,
        // like embedSeededPlan's hasSession guard) and no plan/revise prompt of this execution
        // carried it. The "injected" line is emitted only when the block is placed. Exception (issue
        // #3174): an in-place replay of a turn no model processed re-sends it, status posted once.
        const firstImplementTurn = (iteration === 1 && !hasParked) || replay;
        const firstOrdinaryOwner = (!interruptedOwnerDispatched || replay) && followUp === undefined && !reworkForTurn;
        // Issue #5065: the interrupted-owner context (snapshot note, interrupted-calls note) went to the model on an
        // EARLIER turn and does not ride this one, so a session-less rebuild of this turn cannot restate it.
        // Only the replay of the very turn that carried it (a first ordinary owner) may restate it; the replay of a
        // later turn (an ask_user answer reusing iteration 1) cannot.
        const interruptedContextEarlier = interruptedContextDelivered && !(replay && firstOrdinaryOwner);
        const priorDecisionsMemo =
          firstImplementTurn &&
          !ctx.sessionId &&
          !decisionsMemoPlaced &&
          (!decisionsMemoImplementInjected || replay) &&
          hasDecisionsMemo(ctx.decisionsMemo)
            ? ctx.decisionsMemo
            : undefined;
        if (priorDecisionsMemo !== undefined) {
          if (!decisionsMemoImplementInjected) announceDecisionsMemo(ctx);
          decisionsMemoImplementInjected = true;
        }
        // Issue #3149: history rides only a turn that renders it (not a system-text or rework turn),
        // once. Ids the lead receives live this turn or on this claim are dropped by id. No inclusion
        // receipt is ever issued for a history id.
        let priorOwnerFollowUps: string[] | undefined;
        let historyRides = false;
        if (
          !priorOwnerHistoryPlaced &&
          ctx.reviewedPlanResume === true &&
          !ctx.sessionId &&
          followUp === undefined &&
          !reworkForTurn
        ) {
          const liveIds = new Set((ownerRides ?? []).map((f) => f.id));
          priorOwnerFollowUps = selectPriorOwnerHistory(
            ctx.priorOwnerFollowUps,
            (id) => liveIds.has(id) || (ctx.isLiveFollowUpId?.(id) ?? false),
          );
          historyRides = priorOwnerFollowUps !== undefined && priorOwnerFollowUps.length > 0;
        }
        // The history latch is spent only when the turn completes (below, with resumeId) AND the
        // model processed it, and a success terminal with no model-processing evidence never saw it.
        // An aborted turn's in-place restart (credential switch, pause-now, wall refusal) continues the
        // aborted session (prepareInPlaceRestart): the latch is spent there when that session processed
        // the history, and the history is re-sent only when it did not. Live-id sets only grow
        // (isLiveFollowUpId), so history can first ride only turn 1, which has no session.
        let historyProcessed = false;
        // Issue #3139: a turn whose prompt carries owner or system text is new input, so it breaks
        // the new stall streak. Only the new tracker resets here; the #281 state is untouched.
        if (followUp !== undefined || reworkForTurn || ownerRides || historyRides || safetySteer) {
          noProgress.reset();
        }
        // Issue #3139: the progress sets before this turn, to tell whether the turn changed them.
        const progressBefore = {
          completed: [...(latestProgress?.completed ?? [])],
          in_progress: [...(latestProgress?.in_progress ?? [])],
        };
        const onFirstEvent = () => {
          ownerFirstEvent?.();
          historyProcessed = true;
        };
        const implementInput: ImplementPromptInput = {
            branch: ctx.branch,
            subagentNames: selectedNames,
            // PRD #266 M1: the implement roster's OWN capability map (selectedCanWrite),
            // derived from the actual un-stripped implement defs so it is correct on
            // both the own AND repo sources — not the plan-turn map, which is keyed by
            // `assembled.subagents` and would miss every repo-source name.
            subagentCanWrite: selectedCanWrite,
            // PRD #517 M3 (Fix 3): first-turn scaffolding on the genuine first turn of the
            // WHOLE run only, not the first turn of each follow-up. hasParked latches true
            // once the run has parked, so a resumed follow-up turn (iteration back at 1) is
            // NOT treated as first. Non-interactive runs never park → identical to before.
            first: firstImplementTurn,
            reviewedPlanResume: ctx.reviewedPlanResume === true && !ctx.sessionId,
            issuesMode: ctx.issuesMode,
            // Issue #3178: gate-approved plan on a session-less first implement turn.
            gateApprovedWithoutSession: drive.gateApprovedWithoutSession === true,
            priorDecisionsMemo,
            // issue #222: warn the lead on the first implement turn that this resume's
            // reseed destroyed any local-only prior-attempt work, so a queued follow-up
            // written against the old tree is not acted on as if that work survived. The
            // reseedNote gate is first-turn-only, so later turns are unchanged.
            resumed: ctx.resumed,
            dockerScratchResume: ctx.dockerScratchResume,
            // PRD #759 M2/R1: the reseed recovered an uncommitted WIP snapshot, so the
            // first implement turn tells a cold resumed lead to reconcile the dirty tree
            // against the plan (and supersedes the now-false reseedNote). First turn only.
            wipRecovered: ctx.wipRecovered,
            iteration,
            // PRD #209 (Decision A): a seeded run's first-turn opening says the user
            // supplied the plan, not that it was "approved". First turn only (gated
            // inside buildImplementPrompt); false/absent for every non-seeded run.
            seeded: ctx.seeded,
            // Ordinary seeded/resume plan embedding remains first-turn-only.
            seededPlan: seededPlanBody,
            followUp,
            ownerFollowUps: ownerRides?.map((f) => f.body),
            priorOwnerFollowUps,
            completionRework: reworkForTurn,
            ownerDecisionEligible: ctx.completionInterlock === true && isIssueRun && !ctx.interactive,
            // #157: the join above populated these, so the first implement turn can be told
            // which dirs are ready and which genuinely are not — the facts the plan turn
            // could not have. Correct on the revise path too: the join runs after the LAST
            // gate round, so however many revisions happened, these are the final outcomes.
            deps: depsResults,
            depsTruncated,
            // First turn only (buildImplementPrompt gates it): this is the phase where the
            // lead hands a subagent a diff command, which is where the wrong one was seen.
            baseCommit: ctx.baseCommit,
            defaultBranchCommit: ctx.defaultBranchCommit,
            // PRD #1416 M1: name the published floor P, first turn only (gated inside
            // buildImplementPrompt). Absent ⇒ no note.
            publishedTip: ctx.publishedTip,
            // #1416 (MR-rework): under auto-approve the published-tip note's rewrite guidance
            // must not tell the agent to call `ask_user` (no human answers it), matching the
            // plan builders above.
            autoApprove: ctx.autoApprove,
            // PRD #1416 M2: the worker-authoritative safety steer drained above, EVERY turn it is
            // present (drained fresh each turn, not first-turn-only). Rendered as worker guidance
            // ahead of any <follow_up> block. Absent ⇒ no block.
            safetySteer,
            // PRD #209 (D7): carry existing branch commits on preapproved implementation.
            // Preserve legacy first-turn rendering without a snapshot; with a snapshot,
            // only the first ordinary owner receives this context, including when a
            // clarification reuses iteration 1.
            priorWork: (preApproved || drive.gateApprovedWithoutSession === true) && (!ctx.interruptedSnapshot || firstOrdinaryOwner) ? ctx.priorWork : undefined,
            interruptedSnapshot: firstOrdinaryOwner ? ctx.interruptedSnapshot : undefined,
            // PRD #122 M6: name the frozen milestones and their live status so the lead
            // can see the boundaries and checkpoint at each one. A pre-approved resume
            // uses the claim's frozen list; no approved breakdown adds no note.
            milestones: frozenMilestones,
            progress: latestProgress,
            serverCompletedIds: lastServedScope?.completedIds,
            // PRD #390 M3: escalate this turn when the PREVIOUS work turn left the tracker with no
            // milestone in progress on a milestone-bearing run.
            progressMissedLastTurn,
            // issue #1866 M2: the run-start environment facts, rendered on first turns only
            // (gated inside buildImplementPrompt).
            environmentFacts,
            // PRD #4416 M2: first turn only (gated inside buildImplementPrompt).
            runEnv: ctx.injectedRunEnv,
            // issue #279: teach the lead the report-only evidence path, ISSUE RUNS ONLY —
            // gated on the same isIssueRun discriminator the signal_done schema uses.
            reportOnly: isIssueRun,
            // Issue #2083: ask the lead for decisions_memo (same gate as the signal param).
            decisionsMemo:
              ctx.decisionsMemoEnabled === true && isDecisionsMemoKind(resolveRunKind(ctx.kind)),
        };
        const implementPrefix = reworkForTurn?.answered || drive.approvedContractSuperseded ? "" : checkedContext;
        // Issue #5065: the texts this dispatch carries, recorded for the later gate (the set is snapshotted first,
        // so a text delivered by an EARLIER dispatch that does not ride this turn again fails the rebuild closed).
        const turnTexts = [
          followUp ? deliveredEntry("followUp", followUp) : undefined,
          reworkForTurn?.text ? deliveredEntry("rework", reworkForTurn.text) : undefined,
          safetySteer ? deliveredEntry("steer", safetySteer) : undefined,
          ...(ownerRides?.map((f) => deliveredEntry("owner", String(f.id), f.body)) ?? []),
        ];
        // Issue #5065: the interrupted-calls note this turn's hook appended (set at dispatch, read by the rebuild).
        let turnInterruptedNote = "";
        const earlierTexts = recordDeliveredTexts(state, turnTexts);
        // Issue #5065: the session-less prompt of this turn, for the one fresh restart after a refused post-switch
        // resume. The restarted session has no plan and no transcript, so the turn is rebuilt as the first turn a
        // session-less run would get; undefined (fail closed) wherever that cannot be reproduced.
        const sessionlessPrompt = (): string | undefined => {
          if (!sessionlessRebuildAllowed(ctx, state, earlierTexts, turnTexts.filter((t): t is string => !!t))) return undefined;
          if (reworkForTurn?.answered || hasClaimedOwnerCompletionScope(ctx) || drive.approvedContractSuperseded) return undefined;
          if (interruptedContextEarlier) return undefined;
          // A park_run answer carries the bare answers without the question, which the fresh session never saw.
          if (followUp !== undefined && followUp === parkRunFollowUp) return undefined;
          // An in-place replay that carries no note although the original dispatch delivered one (the calls getter
          // was invalidated by the re-arm) cannot restate what the lost session was told. Compared by presence:
          // each rendering fences its note with a fresh nonce.
          if (replay && interruptedNoteDelivered !== "" && turnInterruptedNote === "") return undefined;
          const gateWithoutSession = state.gateAdopted === true && !drive.checkedPlan;
          const prefix = repeatingContract ? checkedContext : "";
          const body = embedSeededPlan({
            preApproved,
            seeded: ctx.seeded === true,
            reviewedResume: ctx.reviewedPlanResume === true,
            gateApprovedWithoutSession: gateWithoutSession,
            hasSession: false,
          })
            ? approvedPlan
            : undefined;
          if (prefix === "" && body === undefined) return undefined;
          const memo = hasDecisionsMemo(ctx.decisionsMemo) ? ctx.decisionsMemo : undefined;
          if (memo !== undefined) {
            if (!decisionsMemoImplementInjected) announceDecisionsMemo(ctx);
            decisionsMemoImplementInjected = true;
          }
          return prefix + buildImplementPrompt({
            ...implementInput,
            first: true,
            seededPlan: body,
            seeded: ctx.seeded,
            reviewedPlanResume: ctx.reviewedPlanResume === true,
            gateApprovedWithoutSession: gateWithoutSession,
            dockerScratchResume: ctx.dockerScratchResume,
            resumed: !firstImplementTurn && ctx.wipRecovered ? undefined : ctx.resumed,
            wipRecovered: firstImplementTurn ? ctx.wipRecovered : undefined,
            priorWork: (preApproved || gateWithoutSession) && (!ctx.interruptedSnapshot || firstOrdinaryOwner) ? ctx.priorWork : undefined,
            priorDecisionsMemo: memo,
          });
        };
        const turnPromise = this.driveTurnWithEmptyRecovery(
          ctx,
          implementConfig,
          "implement",
          resumeId,
          implementPrefix + buildImplementPrompt(implementInput),
          state,
          idleMs,
          onProgress,
          onFirstEvent,
          firstOrdinaryOwner ? (prompt) => {
            if (interruptedOwnerDispatched && !replay) return prompt;
            const note = interruptedCallsNote(ctx.getInterruptedCalls?.());
            turnInterruptedNote = note ?? "";
            if (!replay) interruptedNoteDelivered = turnInterruptedNote;
            interruptedOwnerDispatched = true;
            interruptedContextDelivered ||= !!note || !!ctx.interruptedSnapshot;
            return note ? `${prompt}\n\n${note}` : prompt;
          } : undefined,
          sessionlessPrompt,
        );
        // PRD #1190 M2: await the turn through a catch for a `now` pause abort. driveTurn is an
        // async function, so even a synchronous trip check surfaces as a REJECTED promise here
        // (never a throw at the call above) — either way a PauseNowSignal lands in this catch. It
        // is DISTINCT from a cancel (Error(REASON_CANCELLED)), so the run PARKS rather than fails.
        // On a park take, break; else (the checkpoint could not be published, so the server
        // cleared the request) CONTINUE — the aborted turn restarts on the next iteration, exactly
        // as a cancelled-then-revised turn does. A non-pause error rethrows to the normal path.
        // Both provider interruptions and idle park waits use the same lifecycle precedence.
        const handlePauseNow = async (at: { completedCount: number; total?: number }): Promise<boolean> => {
          this.throwIfTerminal(ctx);
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
          throwIfDiskStop(ctx);
          if (ctx.pauseModeRequested?.() === "wall") {
            if (await stopAtWall()) return true;
            const outcome = await parkWall(at);
            if (outcome === "stopped") return true;
            if (outcome === "parked" || outcome === "undeliverable") {
              walled = { reason: REASON_WALL };
              return true;
            }
            if (outcome === "cancelled" || ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
            // Issue #5220: a refused or unwired wall park restarts no turn on a lane whose join failed.
            if (outcome === "refused" || outcome === undefined) {
              if (outcome === "refused") ctx.clearWallMode?.();
              stopIfLaneUnsettled();
            }
          } else if (await this.requestPause(ctx, at)) {
            pausedAt = at;
            return true;
          }
          this.throwIfTerminal(ctx);
          this.clearTrip(state);
          throwIfDiskStop(ctx);
          this.settlePauseSignal(ctx, state);
          return false;
        };
        const requestPark: NonNullable<RunContext["requestParkRun"]> = async (at) => {
          const step = await this.runThroughSwitch(ctx, state, async () => {
            // Re-entry shares the run's parked-time budget: a same-id re-entry continues its open
            // interval, while a declined park already closed it and the next attempt opens a new one.
            // Only a settled owner answer permits another attempt; lifecycle refusals keep waiting.
            for (;;) {
              try { return await ctx.requestParkRun!(at); }
              catch (error) {
                if (!(error instanceof PauseNowSignal)) throw error;
                if (await handlePauseNow(at)) return { kind: "paused" } as const;
              }
            }
          }, undefined, { site: "question_reentry" });
          if ("released" in step) { switchReleased = true; return { kind: "paused" }; }
          return step.value;
        };
        // Issue #3174: set up an in-place restart (credential-switch give-up, declined pause-now,
        // refused wall) of this aborted turn. A turn that started session-less continues the session
        // the aborted attempt ran; first-turn content replays only when no model processed it in the
        // continued session. A safety steer the continued session has not seen is carried forward.
        const prepareInPlaceRestart = (): void => {
          if (turnResume === undefined) resumeId = state.lastTurnSessionId;
          const processed = resumeId !== undefined && state.turnEvidencedSessions.has(resumeId);
          if (turnResume === undefined || firstImplementTurn) {
            if (processed) {
              if (historyRides && historyProcessed) priorOwnerHistoryPlaced = true;
            } else {
              if (firstImplementTurn) replayFirstTurn = true;
              // An earlier attempt of this turn receipted and cleared the batch: it rides the replay.
              if (ownerBatch === undefined && ownerRides !== undefined) ownerBatch = ownerRides;
            }
          }
          if (!processed) carriedSafetySteer = safetySteer;
          // A zero-attempt restart continues this uncompleted iteration, like clarification.
          // Leave the existing post-attempt and legacy iteration controls unchanged.
          if (iterationParkSupported && lastServedCompletionAttempts === 0 &&
              !completionAttempted && !history.priorAttempt) iteration--;
        };
        // The worker's completion-attempt sequence, shared by the done path and the issue #3139
        // stall path so both keep one order and one set of cancel/terminal checks.
        const recordAttempt = async (
          declared: string[],
          nonClosing?: { reason: string },
        ): Promise<{ unmet: string[]; head: string | null; worktreeFingerprint: string | null }> => {
          // 1. Checkpoint-FIRST: capture the turn's committed work (reap + fetch-back)
          //    BEFORE any denial/feedback, so a rework prompt or a hold never loses it.
          //    reap:true is the same reap-before-git ordering the done/interactive-park paths
          //    use; the session transcript survives on disk so the SAME session resumes.
          await this.closeAndSettlePlanSummary();
          await ctx.checkpoint?.({ reap: true, progress: latestProgress, sink: "done_checkpoint" });
          this.throwIfTerminal(ctx);
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
          // 2. Read the branch tip + worktree fingerprint. The runner's worktreeFingerprint is
          //    `${tip}\n${porcelain}`, so the FIRST line is the branch head (null when the
          //    fingerprint is unresolvable — then head is null too, which the server accepts).
          const worktreeFingerprint = ctx.worktreeFingerprint
            ? await ctx.worktreeFingerprint()
            : null;
          const head =
            worktreeFingerprint !== null
              ? (worktreeFingerprint.split("\n", 1)[0] ?? null)
              : null;
          // 3. Record the attempt SERVER-side: it unions THIS declaration into
          //    milestones_completed, recomputes unmet over the merged set (server authoritative)
          //    and records a bounded attempt. Pass only this turn's declaration — the server
          //    unions it with prior report_progress.
          this.throwIfTerminal(ctx);
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
          const { unmet } = await ctx.recordCompletionAttempt!({
            declared,
            ...(nonClosing !== undefined ? { nonClosing } : {}),
            head,
            worktreeFingerprint,
          });
          // Latch AFTER the attempt returns — the post-attempt failure routing (step 6) only
          // arms once at least one attempt has actually completed. A thrown attempt call ends the
          // flight before this line, so the latch only gates later routing within this flight.
          completionAttempted = true;
          this.throwIfTerminal(ctx);
          if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
          return { unmet, head, worktreeFingerprint };
        };
        let turn: TurnResult;
        try {
          turn = await turnPromise;
          resumeId = turn.sessionId ?? resumeId;
          if (historyRides && historyProcessed) priorOwnerHistoryPlaced = true;
          if (turn.prdDonePath !== undefined) declaredPrdPath = turn.prdDonePath;
          // PRD #265 M1: latch the finished-milestone declaration the same way, so it
          // survives the terminating turn's `break` into the completed report.
          if (turn.milestonesCompleted !== undefined) {
            declaredMilestonesCompleted = turn.milestonesCompleted;
            for (const id of turn.milestonesCompleted) seenCompletedIds.add(id);
          }
          // issue #279: latch report_only true (like done) and take the last-wins summary
          // (like prdDonePath), so a report-only signal_done on the terminating turn reaches
          // the final ExecutorResult after the break below.
          if (turn.reportOnly) declaredReportOnly = true;
          if (turn.summary !== undefined) declaredSummary = turn.summary;
          // PRD #929 M2: take the last-wins proposal (like summary), so a proposal declared on
          // the terminating turn reaches the final ExecutorResult after the break below.
          if (turn.proposal !== undefined) declaredProposal = turn.proposal;
          // PRD #1798 M2: last-wins like proposal. Stamped with the worktree HEAD only on the turn
          // that CARRIED the claims, so a later bare signal_done (an interlock rework, an interactive
          // follow-up) keeps the earlier claims with the sha they were made at. A turn carrying
          // claims is always a done turn: scanSignals extracts pr_summary only inside the
          // signal_done branch that latches `done`. A HEAD read failure leaves verifiedAtSha absent
          // and never throws.
          if (turn.prSummary !== undefined) {
            declaredPrSummary = await stampPrSummaryHead(turn.prSummary, ctx.worktreePath);
          }
          if (turn.decisionsMemo !== undefined) declaredDecisionsMemo = turn.decisionsMemo;
          if (isIssueRun && turn.nonClosing !== undefined) declaredNonClosing = turn.nonClosing;
          // PRD #122 M2: carry this turn's reported progress into the NEXT iteration's
          // `running` report. Only overwrite when the turn reported something, so a quiet
          // turn keeps the last known progress rather than blanking it.
          if (turn.progress) {
            latestProgress = turn.progress;
            for (const id of turn.progress.completed) seenCompletedIds.add(id);
          }
          const parkAt = { completedCount: lastServedScope?.completedCount ?? latestProgress?.completed?.length ?? 0, total: (frozenMilestones ?? ctx.frozenMilestones)?.length };
          if (turn.parkRun) {
            if (!parkRunEnabled(ctx, "implement") || !ctx.requestParkRun) throw new Error("illicit park_run signal");
            if (clarificationRounds++ >= questionMax(ctx.config ?? null) + 1) throw new Error("clarification rounds exhausted during implementation");
            // The worker callback owns explicit owner retries and the shared parked-time budget.
            const disposition = await requestPark(parkAt);
            if (switchReleased || walled || completionHeld || pausedAt) break;
            if (disposition.kind === "paused") { pausedAt = parkAt; break; }
            if (disposition.kind === "cancel") throw new PlanRejectedError("run cancelled while awaiting clarification");
            followUp = disposition.answers.join("\n") + "\n\n" + (parkRunEnabled(ctx, "implement") ? PARK_RUN_CONTINUATION : "");
            parkRunFollowUp = followUp;
            iteration--;
            resetStallState();
            continue;
          }
          // PRD #88 clarification park. Deliberately OUTSIDE driveTurn, exactly like the
          // plan gate: the idle watchdog only runs inside a turn, so a run waiting on a
          // human cannot trip REASON_IDLE. That property is free by construction here,
          // not something the park has to defend.
          //
          // The answer is fed to the next turn as an ordinary user turn (via followUp)
          // rather than returned as the tool's result — the lead was told to end its
          // turn after asking, so there is no tool call still open to return into. The
          // resumed session keeps full context, so nothing is replayed.
          //
          // `iteration` is deliberately NOT advanced for the answer round-trip: a
          // clarification is not an implement/review iteration, and counting it would
          // let a talkative lead burn the loop budget on questions. The `continue`
          // re-enters the loop, which increments — so the decrement below keeps the
          // clarification turn free.
          const asked = turn.questions;
          if (asked?.length) {
            if (turn.checkpoint) {
              await this.closeAndSettlePlanSummary();
              await ctx.checkpoint?.({ reap: true, progress: latestProgress });
            }
            if (clarificationRounds++ >= questionMax(ctx.config ?? null) + 1) throw new Error("clarification rounds exhausted during implementation");
            // PRD #1247 M5b (data-integrity fix): the clarification park is a HELD idle state — a
            // credential switch can trip while awaiting the answer (steering rejects the answer waiter
            // with a CredentialSwitchSignal, raised out of ctx.askUser inside askUserOrContinue). Handle
            // it IN PLACE: "released" surfaces switchReleased and ends the run (the release requeued it);
            // "gave_up" re-presents the question on the OLD token (runThroughSwitch re-runs
            // askUserOrContinue — keep waiting), never a terminal failure.
            const askStep = await this.runThroughSwitch(ctx, state, () =>
              this.askUserOrContinue(ctx, asked, budget.asked, parkAt, ctx.requestParkRun ? requestPark : undefined),
              undefined, { site: "ask_user" },
            );
            if ("released" in askStep) {
              switchReleased = true;
              break;
            }
            const verdict = askStep.value;
            if (switchReleased || walled || completionHeld || pausedAt) break;
            if (verdict.runPaused) { pausedAt = parkAt; break; }
            if (verdict.parked) {
              budget.asked += verdict.questionsUsed ?? 1;
              if (verdict.cancelled)
                throw new PlanRejectedError(
                  "run cancelled while awaiting clarification",
                );
              followUp = verdict.followUp;
              iteration--;
              resetStallState(); // a clarification park is not a refusal turn → breaks the streak
              continue;
            }
            // Not parked: the cap is spent, or no askUser is wired. Either way the run
            // continues on the lead's judgment; the notice is already on the feed.
            followUp = verdict.followUp;
            iteration--;
            resetStallState(); // a clarification turn is not a refusal → breaks the streak
            continue;
          }

        } catch (err) {
          // PRD #3252 D8: checked FIRST so no credential-switch, pause-now, wall or idle arm below can
          // swallow it. A contradictory init may follow an admitted request; stop further work and hold.
          if (err instanceof PhaseSwitchUnverifiedError) {
            state.phaseVerified?.delete("implement");
            phaseSwitchHeld = { cause: err.cause, requested: err.requested, observed: err.observed, phase: "implement" };
            break;
          }
          // PRD #1247 M5b (data-integrity fix): a held-state credential switch tripped this
          // implement turn (the SDK abort / re-armable interrupt → driveTurn throws
          // CredentialSwitchSignal). Handle it IN PLACE via ctx.attemptCredentialSwitch INSTEAD of
          // re-throwing to the runner's outer catch — the pre-fix re-throw ended the flight while the
          // run was still healthy (worker_id + live heartbeat), which no sweep requeues, so a give-up
          // orphaned the work at RUN_TIMEOUT. Checked FIRST, so no later branch here (the WALL/IDLE
          // completion-hold route, say) can swallow it. This MIRRORS the PauseNowSignal block below:
          //   - "released"  → latch switchReleased and break (like a pause PARK breaks with pausedAt):
          //     the release already requeued the run; the executor returns and the runner skips
          //     finalize on the surfaced latch.
          //   - "gave_up"   → clear the sticky trip and CONTINUE, EXACTLY as the pause_failed continue
          //     just below (state.tripReason = undefined; continue): the aborted turn restarts on the
          //     next iteration and the run keeps executing on the OLD token (the server already cleared
          //     the switch stamp and the runner cleared the preserve flags), so a later NORMAL
          //     completion cleans up. NEVER re-throw to the outer catch on a running give-up, except on a
          //     lane whose turn-end join failed, which raises the lane failure (#5267).
          //   - no hook wired (stub/test executor) → re-throw, byte-identical to the pre-fix behaviour
          //     (the runner's outer catch is then the safety net).
          if (err instanceof CredentialSwitchSignal) {
            const outcome = await this.attemptCredentialSwitch(ctx, state, "implement_turn", err);
            if (outcome === "released") {
              switchReleased = true;
              break;
            }
            if (outcome === "gave_up" || outcome === "applied") {
              this.throwIfTerminal(ctx);
              // Issue #4201: an applied switch restarts the turn exactly as a give-up does (same
              // resumeId and cwd through prepareInPlaceRestart), on the new token.
              if (outcome === "applied") this.rebindCredential(ctx, state);
              this.clearTrip(state);
              this.markSwitchSignalSpent(ctx);
              throwIfDiskStop(ctx);
              // Issue #5267: a give-up/applied switch on a lane whose turn-end join failed restarts no
              // turn (the lane refuses every command); raise the lane failure instead.
              stopIfLaneUnsettled();
              completionRework = reworkForTurn;
              prepareInPlaceRestart();
              continue;
            }
            throw err;
          }
          if (err instanceof PauseNowSignal) {
            const at = {
              completedCount: served?.completedCount ?? latestProgress?.completed.length ?? 0,
              total: frozenMilestones?.length,
            };
            if (await handlePauseNow(at)) break;
            // Issue #5267: a declined non-wall pause restarts no turn on a lane whose join failed.
            stopIfLaneUnsettled();
            completionRework = reworkForTurn;
            prepareInPlaceRestart();
            continue;
          }
          if (err instanceof Error && err.message === REASON_WALL && await stopAtWall()) break;
          if (err instanceof Error && err.message === REASON_IDLE &&
              await this.routeSummaryHold(ctx, err.message, completionAttempted)) {
            completionHeld = { reason: err.message };
            break;
          }
          // A pre-attempt wall can still use the capture-first wall park.
          if (err instanceof Error && err.message === REASON_WALL) {
            const at = {
              completedCount:
                served?.completedCount ?? latestProgress?.completed.length ?? 0,
              total: frozenMilestones?.length,
            };
            const outcome = await parkWall(at);
            if (outcome === "stopped") break;
            if (outcome === "parked" || outcome === "undeliverable") {
              walled = { reason: REASON_WALL };
              break;
            }
            if (outcome === "cancelled") throw new Error(REASON_CANCELLED);
            // "refused" (extended in the window): the run CONTINUES. Clear any sticky wall mode and restart
            // the turn. "undefined" (no seam wired — stub/test): the fall-through below re-throws
            // REASON_WALL, the legacy terminal, but only on a settled lane (issue #5264).
            if (outcome === "refused") {
              ctx.clearWallMode?.();
              this.throwIfTerminal(ctx);
              this.clearTrip(state);
              throwIfDiskStop(ctx);
              this.settlePauseSignal(ctx, state);
              // Issue #5220: the wall trip kept its first-wins carrier over a failed lane join, so clearTrip
              // above does not raise it. The lane refuses every command: stop instead of re-driving.
              stopIfLaneUnsettled();
              completionRework = reworkForTurn;
              prepareInPlaceRestart();
              continue;
            }
            // Issue #5264: an unwired park on a lane whose turn-end join failed raises the recorded lane
            // failure (under the usual stop precedence), not the wall error.
            if (outcome === undefined) stopIfLaneUnsettled();
          }
          throw err;
        }
        clarificationRounds = 0;
        // PRD #122 M6 (Decision 10): the lead cooperatively checkpointed a completed
        // milestone. Reap + fetch-back durably, then continue — it ended its turn and will
        // be re-prompted for the next milestone. A turn that is BOTH done and checkpoint
        // still terminates: the `if (turn.done) break;` below wins because we skip the
        // continue when done.
        if (turn.checkpoint && !turn.done) {
          await this.closeAndSettlePlanSummary();
          await ctx.checkpoint?.({ reap: true, progress: latestProgress });
          // PRD #390 M3: a cooperative checkpoint is a milestone boundary = progress evidence.
          // Re-arm enforcement for the NEXT milestone: reset the miss streak and escalation flag,
          // and clear the in-progress latch so a stale in_progress from the just-finished milestone
          // cannot permanently disarm the trigger. Preserve any real completed ids (an honest
          // "reported, nothing in progress now" snapshot); if nothing real was ever reported, drop
          // latestProgress to undefined so the next running report never persists an empty `[]`
          // (PRD #390 M1's no-signal invariant, enforced here on the executor side).
          progressMissedLastTurn = false;
          consecutiveMisses = 0;
          // PRD #1224 M1 (rework CR !1244): a cooperative checkpoint is a milestone
          // boundary, but this PRD's premise is CONCURRENT in-progress milestones — the lead
          // can finish one milestone while a sibling is still being worked. Blanking
          // in_progress and milestones_agents wholesale would drop the still-active sibling
          // (and its attribution) into the next running report, and the server would overwrite
          // its active state with [] (milestones.go validateProgressIDs/milestoneAgentsParam).
          // So remove ONLY the just-completed ids (those now in `completed`) from in_progress
          // AND its attribution, preserving any still-active concurrent milestone. The
          // just-finished milestone's own stale in_progress entry (if the lead left it in BOTH
          // sets) is dropped by the same completed-set filter, so #390 M3's enforcement re-arm
          // (the `!in_progress.length` nag below) still fires exactly as today on a
          // single-milestone checkpoint. Keep the "nothing real reported -> undefined" fallback
          // (PRD #390 M1's no-signal invariant) so the next running report never persists an
          // empty [] over live state.
          if (latestProgress && latestProgress.completed.length > 0) {
            const done = new Set(latestProgress.completed);
            const stillActive = latestProgress.in_progress.filter((id) => !done.has(id));
            latestProgress = {
              completed: latestProgress.completed,
              in_progress: stillActive,
              milestones_agents: (latestProgress.milestones_agents ?? []).filter((a) =>
                stillActive.includes(a.id),
              ),
            };
          } else {
            latestProgress = undefined;
          }
          resetStallState(); // a cooperative checkpoint is progress → breaks any refusal streak
          // Issue #1800: the system text this turn carried is spent. An owner follow-up is pulled
          // at the next loop top (immediately before its prompt is built), never here, so it
          // cannot be lost to a loop that exits before sending it.
          followUp = undefined;
          continue;
        }
        if (turn.done) {
          // PRD #517 M3: an INTERACTIVE task run does NOT finalize on a clean signal_done —
          // it checkpoint-pushes its branch, PARKS at awaiting_followup, and resumes the SAME
          // session on the next follow-up. Guarded on ctx.interactive AND a wired
          // awaitFollowUp, so a non-interactive run (and any executor that did not wire the
          // callback) breaks to the normal finalize below, byte-identical to today.
          if (ctx.interactive && ctx.awaitFollowUp && !finalizing) {
            // Issue #1800: defensive, not reachable through the public seams today: a turn that
            // reaches signal_done has model evidence, which empties the slot. If an owner follow-up
            // is still held (pulled, never evidenced) the batch has not reached the model yet. Parking
            // would consume another follow-up from the server into an occupied slot, and one of the
            // two would never be included. Service the held batch first: run another turn instead of
            // parking, with the same fresh budgets a received follow-up gets. Bounded: this is taken
            // once per held batch, keyed on its first id (`serviceTriedId`), and the system `followUp` text is cleared so the
            // extra turn cannot replay a spent one. If the slot is STILL held after that turn, fall
            // through to the normal park: the follow-up stays unincluded and is re-queued at the
            // next claim (server-side). A follow-up the park receives meanwhile queues BEHIND the
            // batch (queuedOwner); queued ones are serviced once the held batch reaches the model.
            if (
              (ownerBatch !== undefined && serviceTriedId !== ownerBatch[0]!.id)
              || (ownerBatch === undefined && queuedOwner.length > 0)
            ) {
              if (ownerBatch !== undefined) serviceTriedId = ownerBatch[0]!.id;
              followUp = undefined;
              iteration = 0;
              state.wallRemainingMs = initialWallMs;
              maxServedWallMs = initialWallMs;
              resetStallState();
              continue;
            }
            // Checkpoint-push at every park (Decision 4): the deliverable is commits the user
            // pulls, so try to get the turn's work onto origin before blocking. This is
            // BEST-EFFORT — checkpoint swallows push failures, so the run still PARKS even if
            // the branch tip did not reach the remote; durability is bounded by this push but
            // NOT guaranteed by it. D4 chooses that deliberately ("a park that fails is worse
            // than a park that loses work"), consistent with the existing checkpoint
            // semantics. The backstops are the worker PVC (the commits survive on disk) and a
            // later checkpoint re-push. reap:true — the same reap-before-git ordering the done
            // path uses; the session transcript survives on disk, so the next turn resumes it.
            await this.closeAndSettlePlanSummary();
            await ctx.checkpoint?.({ reap: true, progress: latestProgress });
            // Fix 3: the run has now parked at least once. Latch it so no resumed follow-up
            // turn re-emits the first-turn-only scaffolding (see `first` above and hasParked).
            hasParked = true;
            // Park OUTSIDE driveTurn (the idle watchdog lives inside driveTurn, so a parked
            // run cannot trip REASON_IDLE — the same property the ask_user park relies on).
            // PRD #517 M5: the idle bound is the server-configured WORKER_TASK_IDLE_TIMEOUT
            // delivered on the claim (task_idle_timeout_seconds), with the TASK_FOLLOWUP_IDLE_MS
            // constant as the fallback for an older server / missing field. seconds() converts
            // the claim seconds → ms and guards a non-positive value to the fallback; its
            // fallback is in SECONDS, so the ms constant is passed as seconds (÷1000).
            const followupIdleMs = seconds(
              ctx.config?.task_idle_timeout_seconds,
              TASK_FOLLOWUP_IDLE_MS / 1000,
            );
            // PRD #1247 M5b (data-integrity fix): a held-state credential switch can trip while the
            // run idles here waiting for a follow-up (steering rejects the follow-up waiter with a
            // CredentialSwitchSignal). Handle it IN PLACE: on "released" surface switchReleased and
            // end the run (the release requeued it); on "gave_up" runThroughSwitch re-parks the
            // follow-up wait on the OLD token (keep waiting) — the audit flagged this waiter as
            // previously untested. `ctx.awaitFollowUp` is guaranteed present by the guard above.
            const followUpStep = await this.runThroughSwitch(ctx, state, () =>
              ctx.awaitFollowUp!(followupIdleMs),
              undefined, { site: "follow_up" },
            );
            if ("released" in followUpStep) {
              switchReleased = true;
              break;
            }
            const outcome = followUpStep.value;
            if (outcome.kind === "followup") {
              // Fold the follow-up into the next turn EXACTLY as a mid-run follow-up is
              // (buildImplementPrompt renders `followUp` as UNTRUSTED user input); the
              // resumed session keeps full context, so nothing is replayed.
              // Issue #1800: it enters the owner slot, so it is
              // reported included when the turn carrying it reaches the model.
              followUp = undefined;
              // The slot may still be held (the bounded extra turn above did not evidence it):
              // keep the held one in front and queue this one behind it.
              if (ownerBatch === undefined) ownerBatch = [{ id: outcome.id, body: outcome.body }];
              else queuedOwner.push({ id: outcome.id, body: outcome.body });
              // RESET the iteration budget: each follow-up gets a fresh maxIterations. An
              // interactive run spans many follow-ups over its lifetime and must NOT fail with
              // REASON_MAX_ITERATIONS after N turns SUMMED across them — the budget bounds one
              // task, not the whole conversation. `continue` re-enters the loop, which does
              // iteration++ (→ 1) and reportIteration (→ running); that report passes the
              // server's wake guard because the follow-up was already consumed by the poll
              // loop before awaitFollowUp resolved (consume-before-report).
              iteration = 0;
              // Fix 2: RESET the wall-clock budget too, to the same fresh per-run allowance
              // the loop initialised it to (initialWallMs, ~:816). Each follow-up is a fresh
              // task with a fresh budget — the wall bounds ONE follow-up's in-turn compute,
              // not the whole conversation, matching the iteration-reset rationale above.
              // Without this, cumulative in-turn time SUMMED across all follow-ups debits from
              // one budget and a genuinely long-lived interactive session self-trips
              // REASON_WALL, defeating the feature (the server-side SweepRunningTimeout was
              // exempted for interactive runs in M2 for the same reason). This is the exact
              // field armWall/disarmWall read/debit, so no stale wall accumulator survives.
              // The whole-session cap is the M5 idle timeout, not the per-follow-up wall.
              state.wallRemainingMs = initialWallMs;
              // Reset the monotonic wall re-arm high-water mark to the fresh per-run allowance
              // (matching Fix 2's state.wallRemainingMs reset): a follow-up is a fresh task, so
              // the server's wall scaling (and any extension) must re-apply from initialWallMs.
              // Without this the mark stays at a prior turn's largest served wall and the next
              // served value <= it would be treated as "no growth", leaving the resumed follow-up
              // on the unscaled default wall. PRD #1189 M1 (D6): the upward-only re-arm on the
              // next ACK then lifts it to whatever total the server currently serves.
              maxServedWallMs = initialWallMs;
              resetStallState(); // a follow-up is new input → breaks any refusal streak
              continue;
            }
            // outcome.kind === "ended". Discriminate on the reason (Fix 1):
            if (outcome.reason === "cancelled") {
              // A cancelled parked run is still `awaiting_followup` server-side. Falling
              // through to the normal `break` would finalize it as `completed`
              // (SetRunCompleted admits any non-terminal status and ignores stop_kind), so the
              // branch would be pushed and an MR opened on `open_mr` — WRONG for a cancel.
              // Throw the SAME cancel signal the plan gate (~:1192) and the clarification park
              // use — Error(REASON_CANCELLED), which yields a `cancelled` terminal, NOT
              // PlanRejectedError (that is a plan-rejected terminal). The run then reaches the
              // terminal cancel path: the worker reports `failed`, and the server routes the
              // stamped stop_kind='cancelled' to CancelRunByWorker.
              throw new Error(REASON_CANCELLED);
            }
            finalizing = true;
            // outcome.reason === "idle" (no follow-up arrived within the idle bound) and
            // outcome.reason === "stopped" (PRD #517 M4: a graceful `uzi run stop` — the
            // steering `stop` input the poll loop consumed and routed) BOTH finalize normally
            // via the break below: push + open MR iff open_mr → report `completed`. The server
            // pre-stamped stop_kind='stopped' on the run (SubmitInput's stop branch); SetRun-
            // Completed does NOT clear it, so the completion lands with stop_kind='stopped' and
            // fires --review iff requested. A `stopped` disposition must NOT throw the cancel
            // signal (unlike `cancelled` above) — a graceful stop is a clean completion, not an
            // abort. Named explicitly so the three ended-reasons are exhaustively handled.
          }
          // Issue #1932: consult the pre-exit secret-remediation gate BEFORE the done checkpoint
          // publishes the branch. `remediate` returns to the lead on the SAME session (like a completion
          // rework); `fail` stops here with no done checkpoint and no completion attempt (the runner
          // already recorded the blocked state). Never reached by an interactive run.
          if (!ctx.interactive) {
            let secretDecision: SecretRemediationDecision | undefined;
            try {
              secretDecision = await ctx.secretRemediationGate?.();
            } catch (e) {
              if (e instanceof SecretRemediationStoppedError) this.routeSecretRemediationStop(ctx);
              throw e;
            }
            if (secretDecision?.action === "remediate") {
              followUp = secretDecision.followUp;
              resetStallState();
              turn.done = false;
              continue;
            }
            if (secretDecision?.action === "fail") break;
          }
          // PRD #1226 M3 (D3): the structural completion interlock. On an INTERLOCKED,
          // non-interactive issue run, a clean signal_done is NOT a finalize — it is a
          // completion ATTEMPT. The interactive park above already returned/continued for an
          // interactive run, and this guard is skipped for a legacy run (falls through to the
          // normal break below), so this block only runs for a non-interactive interlocked
          // issue run with the attempt seam wired.
          if (
            ctx.completionInterlock &&
            isIssueRun &&
            !ctx.interactive &&
            ctx.recordCompletionAttempt
          ) {
            // 1. Checkpoint-FIRST: capture the turn's committed work (reap + fetch-back)
            //    BEFORE any denial/feedback, so a rework prompt or a hold never loses it.
            //    reap:true is the same reap-before-git ordering the done/interactive-park paths
            //    use; the session transcript survives on disk so the SAME session resumes.
            const { unmet, head, worktreeFingerprint } = await recordAttempt(
              turn.milestonesCompleted ?? [],
              declaredNonClosing,
            );
            // 4. Every frozen milestone is declared complete → break to the normal finalize path
            //    (phasePublish); M4 adds the permit + PR-head verification there.
            if (unmet.length === 0) {
              const codeDecision = await ctx.codeCrossCheckGate?.({ interlocked: true, reportOnly: declaredReportOnly, repairAvailable: iteration < maxIterations });
              if (codeDecision?.action === "repair") {
                followUp = codeDecision.followUp;
                turn.done = false;
                resetStallState();
                continue;
              }
              break;
            }
            // 5. Unmet non-empty. The completion fingerprint (sorted unmet ids, head, worktree)
            //    is DISTINCT from the #281 prose fingerprint but shares STALL_LIMIT. An identical
            //    fingerprint across consecutive attempts advances the streak; any change resets it
            //    to 1 (this attempt).
            const completionFingerprint = completionAttemptFingerprint(
              unmet,
              head,
              worktreeFingerprint,
            );
            completionStallStreak = updateCompletionStreak(
              completionFingerprint,
              lastCompletionFingerprint,
              completionStallStreak,
            );
            lastCompletionFingerprint = completionFingerprint;
            const leadRequest = turn.ownerDecisionRequested;
            const checkRequestBoundary = async (refresh = true): Promise<boolean> => {
              if (!leadRequest) return false;
              // Refresh the running ACK at the current iteration; this is not another model turn.
              const fresh = refresh ? await ctx.reportIteration?.(iteration, latestProgress) : undefined;
              this.throwIfTerminal(ctx);
              if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
              history.observe(fresh?.completionAttempts);
              if (fresh?.maxIterations && fresh.maxIterations > maxIterations) maxIterations = fresh.maxIterations;
              const wallSeconds = fresh?.totalWallSeconds ?? fresh?.wallSeconds;
              if (typeof wallSeconds === "number" && wallSeconds * 1000 > maxServedWallMs) {
                state.wallRemainingMs += wallSeconds * 1000 - maxServedWallMs;
                maxServedWallMs = wallSeconds * 1000;
              }
              const at = { completedCount: fresh?.completedCount ?? latestProgress?.completed.length ?? 0, total: frozenMilestones?.length };
              // Preserve Claude's pause-before-budget precedence.
              if (fresh?.pauseRequested || ctx.pauseModeRequested?.() === "now" || ctx.pauseModeRequested?.() === "wall") {
                if (ctx.pauseModeRequested?.() === "wall") {
                  const stopped = await handlePauseNow(at);
                  if (!stopped && !ctx.parkForWall) throw new Error(REASON_WALL);
                  return stopped;
                }
                if (await this.requestPause(ctx, at)) {
                  if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
                  pausedAt = at;
                  return true;
                }
              }
              const bound = fresh?.budgetExhausted ? REASON_COMPLETION_BUDGET_EXHAUSTED
                : iteration >= maxIterations ? REASON_MAX_ITERATIONS
                : history.wallSpent(fresh) || state.wallRemainingMs <= 0 ? REASON_WALL : undefined;
              if (bound) {
                if ((bound === REASON_WALL || bound === REASON_COMPLETION_BUDGET_EXHAUSTED) && await stopAtWall(bound)) return true;
                if (await this.routeSummaryHold(ctx, bound, true)) {
                  if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
                  completionHeld = { reason: bound };
                  return true;
                }
                if (bound === REASON_WALL) {
                  const outcome = await parkWall(at);
                  if (outcome === "stopped") return true;
                  if (outcome === "parked" || outcome === "undeliverable") {
                    walled = { reason: REASON_WALL };
                    return true;
                  }
                  if (outcome === "cancelled" || ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
                  if (outcome === "refused") {
                    ctx.clearWallMode?.();
                    this.throwIfTerminal(ctx);
                    this.clearTrip(state);
                    throwIfDiskStop(ctx);
                    this.settlePauseSignal(ctx, state);
                    return false;
                  }
                }
                throw new Error(bound);
              }
              this.throwIfTerminal(ctx);
              if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
              return false;
            };
            if (await checkRequestBoundary()) break;
            if (leadRequest || completionStallStreak >= STALL_LIMIT) {
              const holdReason = leadRequest ? REASON_COMPLETION_LEAD_REQUESTED : REASON_COMPLETION_NO_PROGRESS;
              // An explicit lead request or STALL_LIMIT identical completion attempts opens
              // the completion-question window with the actual trigger. This is the completion-question
              // moment (PRD #1226 M5 D6) — "completion is blocked; owner, continue with guidance or
              // let it park?". When the LIVE-window seam is wired, ask the owner and give them up to
              // completion_hold_window_seconds (default 900s) to answer BEFORE parking; when it is
              // NOT wired the behaviour is byte-for-byte the M4 direct-park below.
              if (completionAttempted && ctx.askCompletionQuestion) {
                this.throwIfTerminal(ctx);
                if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
                const decision = await ctx.askCompletionQuestion(unmet, leadRequest
                  ? { kind: "lead_request", reason: leadRequest.reason } : { kind: "no_progress" });
                this.throwIfTerminal(ctx);
                if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
                // A timeout keeps the question open; do not report running to resolve it.
                if (await checkRequestBoundary(decision.outcome === "continue")) break;
                if (decision.outcome === "continue") {
                  // The owner answered within the window: resume the SAME session for another
                  // completion attempt, folding any guidance into the rework follow-up, and RESET
                  // the completion streak so the next attempt gets a fresh STALL_LIMIT budget. The
                  // iteration/wall budgets are UNCHANGED — a genuinely exhausted run still routes to
                  // the hold at the budget checks. No phasePublish and no forge call occur here.
                  ctx.emit({
                    kind: "status",
                    agent: "worker",
                    payload: {
                      text: "owner answered — resuming for a server-authoritative completion recheck",
                    },
                  });
                  followUp = undefined;
                  completionRework = {
                    text: buildCompletionReworkFollowUp(unmet, frozenMilestones,
                      { kind: "answered", guidance: decision.guidance }),
                    answered: true,
                  };
                  resetStallState(); // owner input is new input → breaks any #281 refusal streak
                  lastCompletionFingerprint = undefined;
                  completionStallStreak = 0;
                  turn.done = false;
                  continue;
                }
                // decision.outcome === "expired": the window elapsed (or the park was not ACKed) —
                // fall through to the verified park (M4), exactly like the direct route below. The
                // window NEVER threw REASON_QUESTION_TIMEOUT; expiry routes here.
              }
              // The recoverable completion hold (M4), or the legacy throw when the seam is unwired
              // (M3 production, and the M4 fallback when askCompletionQuestion is not wired) — and
              // the "expired" landing from the live window above.
              ctx.emit({
                kind: "status",
                agent: "worker",
                payload: {
                  text: leadRequest ? `completion blocked: lead requested an owner decision with ${unmet.length} unmet frozen milestone(s)` : `completion blocked: ${unmet.length} frozen milestone(s) still not complete after ${completionStallStreak} attempts with no progress`,
                },
              });
              if (
                await this.routeSummaryHold(
                  ctx,
                  holdReason,
                  completionAttempted,
                )
              ) {
                if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
                completionHeld = { reason: holdReason };
                break;
              }
              throw new Error(holdReason);
            }
            // Progress is still possible: inject the unmet ids as an AUTONOMOUS same-session
            // follow-up (like a queued owner follow-up, NOT the interactive owner
            // park) and continue, resuming the SAME SDK session. The iteration/wall budgets are
            // NOT reset — the loop is bounded by those budgets plus the completion STALL_LIMIT
            // (exhausting iterations routes to the hold below via completionAttempted). No
            // phasePublish and no forge call occur here.
            ctx.emit({
              kind: "status",
              agent: "worker",
              payload: {
                text: `completion check: ${unmet.length} frozen milestone(s) not yet complete (${unmet.join(", ")}) — returning to the lead`,
              },
            });
            followUp = undefined;
            completionRework = {
              text: buildCompletionReworkFollowUp(unmet, frozenMilestones, undefined,
                ctx.completionInterlock === true && isIssueRun && !ctx.interactive),
              answered: false,
            };
            resetStallState(); // a completion rework is new input → breaks any #281 refusal streak
            turn.done = false;
            continue;
          }
          const codeDecision = await ctx.codeCrossCheckGate?.({ interlocked: false, reportOnly: declaredReportOnly, repairAvailable: iteration < maxIterations });
          if (codeDecision?.action === "repair") {
            followUp = codeDecision.followUp;
            turn.done = false;
            resetStallState();
            continue;
          }
          // Issue #1514: the loop-top scope gate only fires on a further iteration, so a lead that
          // finishes its last permitted milestone and calls signal_done in the same turn exits
          // here. Latch the cap now so the run delivers non-closing. Legacy exit only: the
          // interlocked `unmet.length === 0` break means the server judged the run complete.
          if (isIssueRun) {
            const cap = scopeCapAtDone({
              served: lastServedScope,
              frozen: frozenMilestones ?? ctx.frozenMilestones,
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
        // Issue #3139: a worker-initiated no-progress stall. An eligible run (interlocked issue run,
        // no completion attempt yet, at least one reported completed milestone) whose lead ends
        // STALL_LIMIT consecutive turns with no tool call, no subagent activity, no worktree change
        // and no milestone progress, without signalling done, gets one worker-recorded empty
        // attempt and an owner decision instead of draining the iteration budget. Evaluated before
        // the iteration-budget check so a trip on the last iteration is not lost, and before #281
        // (which stays unchanged below). Never reads the lead's text; never sets done or publishes.
        const stallIsEligible = stallEligible({
          interlocked: !!ctx.completionInterlock,
          issueRun: isIssueRun,
          interactive: !!ctx.interactive,
          attemptSeamWired: !!ctx.recordCompletionAttempt && !!ctx.worktreeFingerprint,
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
            leadToolCall: !!turn.leadToolCall,
            subagentActivity: !!turn.subagentActivity,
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
            // The completion-streak state (completionStallStreak, lastCompletionFingerprint) is
            // deliberately untouched: this attempt is not a lead completion attempt.
            const { unmet } = await recordAttempt([]);
            if (ctx.askCompletionQuestion) {
              this.throwIfTerminal(ctx);
              if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
              const decision = await ctx.askCompletionQuestion(unmet, { kind: "no_progress_stall" });
              this.throwIfTerminal(ctx);
              if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
              if (decision.outcome === "continue") {
                ctx.emit({
                  kind: "status",
                  agent: "worker",
                  payload: {
                    text: "owner answered — resuming for a server-authoritative completion recheck",
                  },
                });
                followUp = undefined;
                completionRework = {
                  text: buildCompletionReworkFollowUp(unmet, frozenMilestones,
                    { kind: "answered", guidance: decision.guidance },
                    ctx.completionInterlock === true && isIssueRun && !ctx.interactive),
                  answered: true,
                };
                resetStallState();
                continue;
              }
            }
            ctx.emit({
              kind: "status",
              agent: "worker",
              payload: {
                text: `completion blocked: the lead stopped making progress without signalling done (${unmet.length} unmet frozen milestone(s)) — holding for an owner decision`,
              },
            });
            if (await this.routeSummaryHold(ctx, REASON_COMPLETION_STALL, completionAttempted)) {
              if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
              completionHeld = { reason: REASON_COMPLETION_STALL };
              break;
            }
            throw new Error(REASON_COMPLETION_STALL);
          }
        }
        if (iteration >= maxIterations) {
          // Post-attempt exhaustion keeps the completion hold. Supported authoritative-zero
          // exhaustion parks separately; legacy or ineligible claims keep the original throw.
          if (
            await this.routeSummaryHold(
              ctx,
              REASON_MAX_ITERATIONS,
              completionAttempted,
            )
          ) {
            completionHeld = { reason: REASON_MAX_ITERATIONS };
            break;
          }
          if (await parkIteration(iteration)) break;
          throw new Error(REASON_MAX_ITERATIONS);
        }

        // PRD #122 M6 (Decision 10b): iteration-boundary fallback checkpoint. Only reached
        // when the model did NOT cooperatively checkpoint this iteration (that path
        // `continue`d above). Fetch-back WITHOUT reaping — a backgrounded dev server the
        // lead means to reuse next iteration must survive (Decision 10b). Best-effort.
        await ctx.checkpoint?.({ reap: false, progress: latestProgress });

        // Issue #1800: the system text this turn carried is spent. Queued owner follow-ups are
        // pulled at the next loop top (FIFO, batched up to the rune cap), immediately before the prompt that
        // carries them is built.
        followUp = undefined;

        // PRD #390 M3 (D2/D4): enforcement evaluation. Only normal work turns reach here — the
        // checkpoint and park paths `continue` above (the checkpoint path `continue`s too; an owner follow-up
        // is pulled at the next loop top, #1152/#1800), and done/max-iter exit above. On a
        // milestone-bearing run (≥1 frozen milestone) where the tracker shows NO milestone in
        // progress, escalate the next turn's prompt and count the miss; after K consecutive misses
        // emit a feed-only status so a silently-non-reporting lead is observable. A lead that
        // declared a milestone in progress (even across several turns) is NOT nagged — the latch
        // stays non-empty — so a compliant multi-turn milestone does not burn re-asks (SC4/R4).
        // NEVER fails the run (D4); it only sets a prompt flag and emits a status line.
        if ((frozenMilestones?.length ?? 0) >= 1 && !latestProgress?.in_progress?.length) {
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

        // Issue #281: stop a lead that declared a terminal refusal and is making no
        // progress, instead of re-prompting identically until the iteration budget
        // drains. Trips only on the CONJUNCTION of the issue's three signals across
        // STALL_LIMIT consecutive turns: the worktree fingerprint (commit tip + porcelain)
        // is unchanged from the previous turn, no subagent produced a frame this turn, and
        // the lead's response is verbatim-identical (whitespace-normalized) to the previous
        // turn's. Any of a new commit, a working-tree change, a subagent frame, or a
        // differently-worded response resets the streak — so a run making real progress
        // never trips. Inert unless the runner wired worktreeFingerprint (stub/chat/non-
        // issue executors leave it absent), so the loop is unchanged for them.
        if (ctx.worktreeFingerprint) {
          const fingerprint = await ctx.worktreeFingerprint();
          const text = normalizeStallText(turn.finalText);
          const capable =
            fingerprint !== null && !turn.subagentActivity && text.length > 0;
          const repeated =
            capable &&
            lastStallFingerprint !== undefined &&
            fingerprint === lastStallFingerprint &&
            text === lastStallText;
          stallStreak = repeated ? stallStreak + 1 : capable ? 1 : 0;
          lastStallFingerprint = capable ? fingerprint : undefined;
          lastStallText = capable ? text : undefined;
          if (stallStreak >= STALL_LIMIT) {
            ctx.emit({
              kind: "status",
              agent: "worker",
              payload: {
                text: "no progress: the lead repeated the same response with an unchanged tree and no subagent activity — stopping early",
              },
            });
            // PRD #1226 M3 (D3): a POST-attempt #281 no-progress stall routes to the completion
            // hold (M4) rather than terminal-failing; PRE-attempt (or seam unwired) it throws the
            // legacy REASON_NO_PROGRESS. The #281 detector itself is unchanged for the
            // NON-completion phase (before any completion attempt), which is the common case.
            if (
              await this.routeSummaryHold(
                ctx,
                REASON_NO_PROGRESS,
                completionAttempted,
              )
            ) {
              completionHeld = { reason: REASON_NO_PROGRESS };
              break;
            }
            throw new Error(REASON_NO_PROGRESS);
          }
        }
      }

      // js_deps records dependency provisioning outcomes in the completion log;
      // it does not establish whether quality gates ran or passed.
      this.log.info("SDK run completed", {
        run_id: ctx.runId,
        branch: ctx.branch,
        agent_source: selection.source,
        js_deps: depsResults.map((r) => ({ dir: r.dir, ok: r.ok })),
      });
      // toolEnv (PRD #46 M9): the allowlisted provisioned tool env, so the self_improve
      // check runner can put the run's provisioned toolchains on its subprocess PATH.
      const result: ExecutorResult = {
        branch: ctx.branch,
        agentSelection: { source: selection.source, agents: selectedNames },
        toolEnv,
      };
      const codeSummary = await ctx.codeCrossCheckSummary?.();
      if (codeSummary) result.codeCrossCheckSummary = codeSummary;
      // PRD #72 M4: forward the declared PRD path on `issue` runs only, clamped to
      // length. TRANSPORT HYGIENE ONLY — no path-shape checks here. The api owns
      // the grammar (api/internal/prdpath), and a second implementation of it would
      // drift silently in both directions.
      //
      // The key is OMITTED, never set to undefined: `runner.ts` spreads this into
      // the state report, and an own `prdDonePath: undefined` would both change the
      // shape every existing deepStrictEqual on this result asserts and blur the
      // wire distinction between "declared nothing" and "field present but empty".
      if (isIssueRun && declaredPrdPath !== undefined) {
        // Redact BEFORE the clamp: a provider key straddling the cut would otherwise leave a prefix
        // that no later whole-key redaction can match.
        result.prdDonePath = (ctx.redactText?.(declaredPrdPath) ?? declaredPrdPath).slice(0, PRD_DONE_PATH_MAX_LEN);
      }
      // PRD #265 M1: forward the declared finished-milestone ids on `issue` runs only,
      // for the same reasons the PRD path is gated and OMITTED-not-undefined above. The
      // ids are transport-hygiene-parsed already (parseProgressIds); the api re-validates
      // membership against the frozen list and unions them into milestones_completed at
      // completion, so a non-issue run — which has no frozen list — never carries them.
      if (isIssueRun && declaredMilestonesCompleted !== undefined) {
        result.milestonesCompleted = declaredMilestonesCompleted;
      }
      // Issue #293 M2: carry the dirs whose dependency provisioning is unverified so
      // the MR requires actual gate evidence; existing deps may still be usable.
      // Reuses the js_deps `ok` signal, which is corroborated against the
      // filesystem so a false "deps ready" cannot be minted. Dir names are clamped
      // with safeDirLabel (repo-controlled text). OMITTED-not-undefined, issue-run
      // only, same convention as prdDonePath/milestonesCompleted above.
      //
      // EXCLUDE by the specific deliberate-skip REASON, not by `manager`: a dir with a
      // package.json but NO recognized lockfile is `{manager:"none", ok:false,
      // detail:DETAIL_NO_LOCKFILE}` — uzi refuses to guess a package manager, so it was
      // never installed rather than failed, and annotating it would cry wolf on a fine
      // delivery. But `manager:"none"` also marks discovery throws/aborts caught by
      // installJsDeps and generic installer failures caught by startDepsInstall.
      // Both leave provisioning unverified and must annotate; filtering all
      // `manager:"none"` records would hide those failures. Everything else with
      // ok:false (including failed/cancelled installs) annotates.
      const gatesUnverified = depsResults
        .filter((r) => !r.ok && r.detail !== DETAIL_NO_LOCKFILE)
        .map((r) => safeDirLabel(r.dir));
      if (isIssueRun && gatesUnverified.length > 0) {
        result.gatesUnverified = gatesUnverified;
      }
      // Issue #293 M2 / review F1: discovery can stop at MAX_PROJECT_DIRS / MAX_SCAN_DIRS
      // (depsTruncated), leaving components past the cap NEVER scanned and so ABSENT from
      // depsResults — their provisioning coverage is unexamined, and gatesUnverified
      // cannot name them. Carry the flag so the MR annotation says coverage was capped; a silent
      // cap reading as full coverage is the exact lie this PRD exists to remove.
      if (isIssueRun && depsTruncated) {
        result.gatesDiscoveryTruncated = true;
      }
      // Forward report-only on issue runs and captured summaries on issue and prompt runs.
      // Omit each key unless the lead declared it, as with prdDonePath above.
      if (isIssueRun && declaredReportOnly) result.reportOnly = true;
      if ((isIssueRun || resolveRunKind(ctx.kind) === "prompt") && declaredSummary !== undefined) {
        result.summary = declaredSummary;
      }
      // PRD #929 M2: forward the declared proposal. NOT gated on isIssueRun — it is the
      // SCHEDULED PROMPT run that delivers a proposal, and the runner reads it only on that
      // kind's completion path (runner.ts). OMITTED-not-undefined like the siblings above, so
      // a run that declared none is byte-identical on the wire and every existing
      // deepStrictEqual on this result holds. The api is the authoritative control.
      if (declaredProposal !== undefined) {
        result.proposal = declaredProposal;
      }
      // PRD #1798 M2: forward the lead's PR claims. NOT gated on run kind (every kind that
      // pushes a branch opens a PR; the runner reads it only where it renders a description).
      // OMITTED-not-undefined like the siblings above.
      if (declaredPrSummary !== undefined) result.prSummary = declaredPrSummary;
      if (declaredDecisionsMemo !== undefined) result.decisionsMemo = declaredDecisionsMemo;
      if (declaredNonClosing !== undefined) result.nonClosing = declaredNonClosing;
      // PRD #1798 M2: the last plan summary + deltas the api accepted this run, if any. Absent
      // on a resume past the gate or when the advisory pass never succeeded.
      if (this.latestPlanSummary !== undefined) {
        result.summaryPlan = this.latestPlanSummary.summary;
        result.summaryDeltas = this.latestPlanSummary.deltas;
      }
      // PRD #634 M3: forward the scope-capped disposition on `issue` runs only, OMITTED (not
      // undefined) like the siblings above so a normal completion's result shape is unchanged
      // and every existing deepStrictEqual on it holds. runner.ts decides MR-vs-no-MR from the
      // actual diff, so no zero-slice special-casing here.
      if (isIssueRun && scopeCapped) result.scopeCapped = scopeCapped;
      // PRD #1190 M2: forward the pause-park disposition. NOT gated on isIssueRun (unlike
      // scopeCapped) — pause is meaningful for task/prompt/self_improve too. Set only when the
      // run actually PARKED (ctx.parkForPause returned true); phasePublish reads it to SKIP
      // finalization (the run already reported `paused`). OMITTED (not undefined) on every normal
      // completion so the result shape is unchanged and existing deepStrictEqual assertions hold.
      if (pausedAt) result.pausedAt = pausedAt;
      // PRD #1226 M3 (D3/D6): forward the completion-hold disposition. Set only when the run
      // entered the hold (a repeated no-progress completion attempt, or a post-attempt
      // budget/stall/wall/idle exhaustion routed to ctx.enterCompletionHold). phasePublish reads
      // it to SKIP finalization exactly like pausedAt. OMITTED (not undefined) on every normal
      // completion so the result shape is unchanged and existing deepStrictEqual assertions hold.
      if (completionHeld) result.completionHeld = completionHeld;
      // PRD #1497 M2: forward the wall-park disposition. Set only when the run PARKED at its
      // wall-clock limit (ctx.parkForWall returned "parked", or "undeliverable" so the flight ends
      // non-terminal keeping the work, D17). phasePublish reads it to SKIP finalization exactly like
      // pausedAt/completionHeld. NOT gated on isIssueRun (all six timed kinds park). OMITTED (not
      // undefined) on every normal completion so existing deepStrictEqual assertions hold.
      if (walled) result.walled = walled;
      // Issue #5220: a wall stop requested without capture because the guarded lane's turn-end join failed.
      // run()'s finally keeps such a result over the run-end join failure; the runner then records the lane
      // as unsettled. OMITTED otherwise, like the siblings above.
      if (laneUnsettledStop && (walled || completionHeld)) result.laneUnsettled = true;
      if (phaseSwitchHeld) result.phaseSwitchHeld = phaseSwitchHeld;
      if (iterationParked) result.iterationParked = iterationParked;
      // PRD #1247 M5b (data-integrity fix): forward the released-in-place disposition. Set only when a
      // held-state credential switch RELEASED the claim (ctx.attemptCredentialSwitch → "released")
      // from the implement loop, an ask_user question, or an interactive follow-up wait — the loop
      // broke with switchReleased latched. phasePublish reads it to SKIP finalization exactly like
      // pausedAt/completionHeld (the release already requeued the run). OMITTED (not undefined) on
      // every normal completion so the result shape is unchanged and existing assertions hold.
      if (switchReleased) result.switchReleased = true;
      return result;
  }

  private startDepsInstall(
    ctx: RunContext,
    toolEnv: Record<string, string> | undefined,
    signal: AbortSignal,
  ): Promise<JsDepsInstall> {
    return startDepsInstall(ctx, this.log, this.homeDir, toolEnv, signal, this.installDeps, ctx.managedGoWorkDir);
  }

  private async joinDepsInstall(
    ctx: RunContext,
    depsInstall: Promise<JsDepsInstall>,
  ): Promise<JsDepsInstall> {
    const result = await depsInstall;
    this.depsJoined = true;
    return reportDepsInstall(ctx, this.log, result);
  }

  /**
   * Issue #2686: wait up to `intentSettleBoundMs` for the intent pass to finish on its own,
   * WITHOUT aborting it. Resolves true when it settled (or none exists, or it was already
   * abandoned: it was aborted and its late usage is dropped, so waiting again could only add a
   * bound), false at the bound.
   */
  private async waitIntentSummary(boundMs = this.intentSettleBoundMs): Promise<boolean> {
    const flight = this.intentFlight;
    if (flight === undefined || flight.abandoned) return true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const timedOut = new Promise<false>((resolve) => {
      timer = setTimeout(() => resolve(false), boundMs);
    });
    try {
      return await Promise.race([flight.done.then(() => true as const, () => true as const), timedOut]);
    } finally {
      clearTimeout(timer);
    }
  }

  /**
   * Issue #2686: abort the unawaited intent-summary pass and wait, bounded, for it to deliver
   * its already-observed usage. Idempotent; never throws; never waits for the generation
   * timeout. A pass still running at the bound is abandoned (its late usage is dropped).
   */
  private async settleIntentSummary(boundMs = this.intentSettleBoundMs): Promise<void> {
    const flight = this.intentFlight;
    if (flight === undefined) return;
    flight.ctrl.abort();
    if (flight.abandoned) return;
    if (!(await this.waitIntentSummary(boundMs))) {
      flight.abandoned = true;
      this.log.warn("intent summary: the aborted pass did not settle within the bound; its late usage is dropped");
    }
  }

  /**
   * Issue #2686: a credential-switch attempt on a verified release closes the runner's batcher
   * before the executor returns, so the intent pass must have reported its usage first. Wait for
   * it to finish naturally (bounded) so a "gave_up" run, which continues in place on the old
   * token, still posts its intent summary; only a pass still running at the bound is aborted and
   * settled. Residual: such a pass is cancelled, so its summary is not posted on a later give-up
   * (usage it reports before the settle bound is still emitted).
   */
  private async attemptCredentialSwitch(
    ctx: RunContext, state: RunDrive, site: InPlaceSwitchSite, signal?: unknown,
  ): Promise<"released" | "gave_up" | "applied" | undefined> {
    // PRD #4320 D8: no live credential switching on a provider run. The server refuses the switch at
    // admission; this is the second layer. Nothing is applied and no OAuth token is ever injected.
    if (ctx.provider) throw new Error(REASON_PROVIDER_SWITCH_REFUSED);
    if (!ctx.attemptCredentialSwitch) return undefined;
    await this.waitIntentSummary();
    await this.closeAndSettlePlanSummary();
    // Issue #4201: the executor-side half of the quiescence proof. The lane failure is read from
    // the independent record, never from the first-wins carrier.
    const laneSettled = state.laneSettlementFailure === undefined && !(this.guardLane?.poisoned ?? false);
    // Issue #4806: the caught error rides along so the runner can tell a switch that surfaced outside every
    // switch site (a receipt failure inside a deferred revision) from an ordinary trip.
    return ctx.attemptCredentialSwitch({ site, laneSettled, ...(signal !== undefined ? { signal } : {}) });
  }

  /** Issue #4201: the run's credential as of this call (token and epoch ordinal). Read once at a consumer's
   *  start. A stub context without a holder keeps the token it was given at the base epoch. */
  private credentialFor(ctx: RunContext, fallbackToken: string): { token: string; ordinal: number } {
    const live = ctx.credential?.();
    return live ? { token: live.token, ordinal: live.ordinal } : { token: fallbackToken, ordinal: 0 };
  }

  /** Issue #4201: tell the feed (and the worker log) that the switch's resume was refused and the run
   *  continues in a fresh session in the same working directory, so the lineage break is attributed. */
  private emitCredentialResumeRefused(ctx: RunContext, state: RunDrive, epoch: number): void {
    // At most once per applied switch, whichever arm (a fresh init, or a refused resume) sees the refusal first.
    if (state.resumeRefusalEmitted === true) return;
    state.resumeRefusalEmitted = true;
    this.log.info("resume session refused after a credential switch: continuing in a fresh session in the same working directory", {
      run_id: ctx.runId, reason: CREDENTIAL_SWITCH_RESUME_REFUSED, event: RESUME_LINEAGE_BREAK_EVENT,
    });
    ctx.emit({
      kind: "status",
      agent: "worker",
      payload: {
        text: "the credential switch was applied, but the earlier session could not be resumed on the new credential — " +
          "continuing in a fresh session in the same working directory WITHOUT its earlier context; the work is in the tree",
        event: RESUME_LINEAGE_BREAK_EVENT,
        reason: CREDENTIAL_SWITCH_RESUME_REFUSED,
      },
      ...(epoch > 0 ? { credentialEpochOrdinal: epoch } : {}),
    });
  }

  /**
   * Issue #4201: after an APPLIED in-place switch, point every copy of the run's token at the new
   * credential: ctx.oauthToken, the shared SDK env object (which the guarded lane launches from),
   * the drive carrier, and the abort listener (the old ctx.signal is spent).
   */
  private rebindCredential(ctx: RunContext, state: RunDrive): void {
    if (ctx.provider) throw new Error(REASON_PROVIDER_SWITCH_REFUSED);
    const token = (ctx.credential?.().token ?? ctx.oauthToken)?.trim();
    if (!token) return;
    ctx.oauthToken = token;
    state.postSwitchResume = true;
    state.resumeRefusalEmitted = false;
    if (state.credentialEnv) state.credentialEnv.CLAUDE_CODE_OAUTH_TOKEN = token;
    state.rebindDrive?.(token);
    state.reattachSignal?.();
  }

  private markSwitchSignalSpent(ctx: RunContext): void {
    if (ctx.signal?.reason instanceof CredentialSwitchSignal) this.spentSwitchSignal = ctx.signal;
  }

  /** Issue #4090: an interrupt was dropped by first-wins. Re-fence now (some continue paths, such
   *  as a switch give-up, restart a turn without a settle site) and never consume again this run. */
  private markInterruptDropped(state: RunDrive): void {
    state.interruptDropped = true;
    this.consumedPauseSignal = undefined;
  }

  /** Issue #4090: after a declined or refused pause/wall park continues in place, stop the spent
   *  PauseNowSignal ctx.signal from fencing later guarded commands, unless an interrupt was
   *  dropped this run (then the stale abort keeps fencing in front of the lost stop; the drop
   *  already re-fenced in markInterruptDropped). */
  private settlePauseSignal(ctx: RunContext, state: RunDrive): void {
    if (!state.interruptDropped && ctx.signal?.reason instanceof PauseNowSignal) this.consumedPauseSignal = ctx.signal;
  }

  /** Drive ONE SDK turn to its result frame, capturing signals + the session id. */
  /**
   * PRD #1247 M5b (data-integrity fix): run an idle held-state WAIT (the plan gate, an ask_user
   * question, an interactive follow-up) or a PLANNING TURN that may reject with a
   * CredentialSwitchSignal, and handle the switch IN PLACE instead of letting it reach the runner's
   * outer catch (which would end the flight while the run is still healthy — no sweep requeues that).
   *
   * Returns `{ value }` on a normal resolution, or `{ released: true }` when the switch RELEASED the
   * claim (a verified capture + queued release ack) — the caller then surfaces
   * {@link ExecutorResult.switchReleased} and ENDS the run (the release already requeued it for a
   * reclaim at resume_phase on the new token). On a GIVE-UP it clears the sticky trip (so the switch
   * does not immediately re-throw the next SDK turn — the same re-arm the pause_failed continue does)
   * and RE-RUNS `run`: a re-presented gate/question/follow-up wait, or a restarted planning turn, on
   * the OLD token. The server already cleared the switch stamp and the runner cleared the flight's
   * preserve flags, so a later NORMAL completion cleans up as usual. Exception (#5291): on the
   * `plan_turn` site, a give-up or applied switch over a guarded lane whose turn-end join failed
   * raises that lane failure instead of re-running (a sticky cancel wins over it).
   *
   * With no attemptCredentialSwitch hook wired (stub/test executor) it re-throws the signal, so it
   * reaches the runner's outer catch byte-identically to the pre-fix behaviour.
   */
  private async runThroughSwitch<T>(
    ctx: RunContext,
    state: RunDrive,
    run: () => Promise<T>,
    continueWait: ((otherwise: () => Promise<T>) => Promise<T>) | undefined,
    options: { site: InPlaceSwitchSite; reopenPlanSummary?: boolean },
  ): Promise<{ value: T } | { released: true }> {
    let attempt = run;
    for (;;) {
      try {
        this.throwIfTerminal(ctx);
        return { value: await attempt() };
      } catch (err) {
        if (!(err instanceof CredentialSwitchSignal)) throw err;
        const outcome = await this.attemptCredentialSwitch(ctx, state, options.site, err);
        if (outcome === "released") return { released: true };
        if (outcome === "gave_up" || outcome === "applied") {
          this.throwIfTerminal(ctx);
          if (outcome === "applied") this.rebindCredential(ctx, state);
          this.clearTrip(state);
          this.markSwitchSignalSpent(ctx);
          // PRD #1809 D4: a `disk` stop that landed during the switch attempt lost its trip to the
          // switch's; it parks now instead of re-running the wait.
          throwIfDiskStop(ctx);
          // Issue #5291: a switch tripped a planning turn whose guarded-lane join then failed. The switch kept its
          // first-wins carrier, so clearTrip above does not raise the lane failure. Restart no turn on a lane that
          // refuses every command (the planning twin of the implement loop's stopIfLaneUnsettled, #5267).
          if (options.site === "plan_turn" && state.laneSettlementFailure) {
            if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
            throw state.laneSettlementFailure;
          }
          if (options.reopenPlanSummary) this.reopenPlanSummary(ctx);
          const guardedRun = (): Promise<T> => {
            this.throwIfTerminal(ctx);
            return run();
          };
          attempt = continueWait ? () => continueWait(guardedRun) : guardedRun;
          continue;
        }
        throw err; // no hook wired: let the runner's outer catch handle it, as before this fix
      }
    }
  }

  /**
   * PRD #88 M4: drive a PLANNING turn, letting the lead ask the human first.
   *
   * Wraps both planning-turn sites — the first plan turn and #41's revision turn —
   * because both end in `if (plan === undefined) throw REASON_NO_PLAN` and a pre-run
   * question ends a planning turn with questions and NO plan. Without this, the
   * feature's own pre-run path hard-fails the run it was meant to clarify. Fixing only
   * the first site would leave a revision turn that asks a question failing exactly
   * that way, which is the harder of the two to reproduce.
   *
   * The contract narrows rather than loosens: "no plan AND no questions" is still
   * REASON_NO_PLAN, so a lead that simply ends its turn without planning still fails
   * closed and un-gated work is still never pushed.
   *
   * On an answer the SAME session is resumed and re-planned, so the lead keeps its
   * full planning context and nothing is replayed. It eventually reaches submit_plan
   * and the normal plan gate; M4 adds no second gate.
   */
  private async drivePlanningTurn(
    ctx: RunContext,
    config: ClaudeTurnConfig,
    resumeId: string | undefined,
    prompt: string,
    drive: DriveState,
    idleMs: number,
    budget: { asked: number },
    humanRevision = false,
    // Issue #5065: the session-less rebuild of `prompt`; forwarded only while the turn still carries `prompt`.
    sessionlessPrompt?: () => string | undefined,
  ): Promise<TurnResult & { plan: string }> {
    const state = drive.state;
    // issue #2213: a quarantined worker stops at the planning boundary, before the prompt is used;
    // the queryFn call-site gate remains the guarantee.
    assertResidueQuarantineOpen("provider_turn");
    let turnPrompt = prompt;
    // Issue #5155: the server's completion attempts as a REFUSED planning wall park reported them. Local to
    // this call; the implement loop keeps its own instance.
    const history = new CompletionHistory();
    // Bounded independently of the park cap. The cap bounds how many times we ASK;
    // this bounds how many times we re-plan, which also covers the rounds where the
    // question could NOT be asked (cap spent, or askUser unwired) and the lead was
    // told to proceed. Without it a lead that answers every answer with another
    // question would loop here forever, never planning and never failing.
    const maxRounds = questionMax(ctx.config ?? null) + 1;
    // Issue #1593: the prose-only recovery budget, LOCAL to this invocation so the first plan
    // turn and every revision turn each get one nudge and one owner park. Kept apart from
    // `round`, which counts clarification rounds only.
    let nudged = false;
    let fallbackUsed = false;
    for (let round = 0; ; ) {
      // issue #1197 (D-RC2b): a POSITIVELY-empty planning turn is retried in-process,
      // then escalated to TransientRecoveryError (the recovery_wait park) by the
      // wrapper — which throws BEFORE the REASON_NO_PLAN control below is reached. A
      // NON-empty turn that neither planned nor asked still falls through to
      // REASON_NO_PLAN, so un-gated work is never pushed (contract preserved).
      let turn: TurnResult;
      // Issue #5155: whether a provider turn was dispatched in THIS round, so a refused wall park re-drives on
      // that turn's session and a park before any dispatch leaves `resumeId` as it was.
      let dispatched = false;
      try {
        if (humanRevision) await ctx.beforePlanRevisionTurn?.();
        // Issue #5155 (PRD #1497 M2, "a re-claim with pause_pending + wall parks before the first turn"): a
        // wall request already pending parks BEFORE the provider is asked, in every planning round. An
        // active owner revision usually reaches the same park through the hook above (its control check
        // throws PauseNowSignal, classified in the catch). A refusal clears the wall mode; the round then
        // dispatches once. With no seam wired this falls through to dispatch, as before.
        if (ctx.pauseModeRequested?.() === "wall") await this.routePlanningWall(ctx, drive, history);
        dispatched = true;
        turn = await this.driveTurnWithEmptyRecovery(
          ctx, config, "plan", resumeId, turnPrompt, state, idleMs,
          undefined, undefined, undefined,
          turnPrompt === prompt ? sessionlessPrompt : undefined,
        );
      } catch (error) {
        if (humanRevision && error instanceof TransientRecoveryError && error.providerOrigin && ctx.retryPlanRevisionTurn) {
          resumeId = error.sessionId;
          for (;;) {
            try {
              // The runner hook owns backoff and control checks; this redrive adds no retry cap
              // or wall-budget reset and keeps the current clarification/prose recovery state.
              await ctx.retryPlanRevisionTurn(error);
              break;
            } catch (control) {
              if (control instanceof PlanRevisionReplacedError) control.sessionId = resumeId;
              // Issue #5155: a wall request that rejected the hook is a wall trip like any other. A refused
              // park re-enters the SAME hook with the same cause, which keeps its re-drive count, its
              // notice and its backoff; every other rejection is rethrown unchanged.
              if (this.isWallTrip(ctx, control) && await this.routePlanningWall(ctx, drive, history) === "redrive") continue;
              throw control;
            }
          }
          continue;
        }
        // Issue #5155: the worker's own wall timer or a `wall` pause stopped the turn (or the revision hook's
        // control check). The park applies to every planning round; a refusal means the owner extended, so
        // the same prompt is re-driven on the session this round's turn ran.
        if (this.isWallTrip(ctx, error) && await this.routePlanningWall(ctx, drive, history) === "redrive") {
          if (dispatched) resumeId = state.lastTurnSessionId ?? resumeId;
          continue;
        }
        if (error instanceof PlanRevisionReplacedError) error.sessionId = resumeId;
        throw error;
      }
      resumeId = turn.sessionId ?? resumeId;
      // Issue #1593: a whitespace-only plan is not a plan (aligned with Codex); it falls through
      // to the prose-only / no-plan handling below instead of reaching the gate.
      if (turn.plan?.trim())
        return { ...turn, sessionId: resumeId, plan: turn.plan };

      // Issue #1593: prose only (no plan, no question, some lead text). Nudge once with fixed
      // text, then park on the owner, then fail. Nothing is derived from the prose: it never
      // becomes a plan, a question or part of a prompt, and any plan still goes to the gate.
      if (isProseOnlyPlanTurn(turn)) {
        if (!nudged) {
          nudged = true;
          turnPrompt = PLAN_MISSING_NUDGE;
          continue;
        }
        if (fallbackUsed) {
          emitPlanMissingNotice(ctx, turn.finalText!);
          throw new Error(REASON_PLAN_MISSING);
        }
        const r = await resolvePlanMissing(ctx, turn.finalText!);
        if (r.kind === "cancel") throw new Error(REASON_CANCELLED);
        fallbackUsed = true;
        state.planMissingGuided = true;
        turnPrompt = r.prompt;
        continue;
      }

      const asked = turn.questions;
      // The unchanged contract: a planning turn that neither planned nor asked (and left no
      // text to recover from) is the original error. Never push un-gated work, even if the
      // lead signalled done.
      if (!asked?.length) throw new Error(REASON_NO_PLAN);
      if (round >= maxRounds)
        throw new Error(REASON_NO_PLAN_AFTER_CLARIFICATION);
      round++;

      const verdict = await this.askUserOrContinue(ctx, asked, budget.asked);
      if (verdict.cancelled) throw new Error(REASON_CANCELLED);
      if (verdict.parked) budget.asked++;
      state.planAnswerGiven = true;
      turnPrompt = buildPlanAfterAnswerPrompt(verdict.followUp);
    }
  }

  /**
   * Issue #5155: whether `error` is a wall trip in the PLANNING phase: the worker's own wall timer
   * (REASON_WALL), or the sweeper's / owner's `wall` pause that aborted the turn or rejected a plan
   * revision hook's control check (a PauseNowSignal while the sticky mode is `wall`). A `now` or `disk`
   * pause, a cancel and every other error are not wall trips and propagate unchanged.
   */
  private isWallTrip(ctx: RunContext, error: unknown): boolean {
    return (error instanceof Error && error.message === REASON_WALL) ||
      (error instanceof PauseNowSignal && ctx.pauseModeRequested?.() === "wall");
  }

  /**
   * Issue #5155 (PRD #1497 M2 for the planning phase): the capture-first wall park for a wall trip, or a
   * `wall` request already pending, before or during a PLANNING turn. The plan gate holds the run at
   * `awaiting_approval`, never a wall-parkable `running`, so until now a planning wall trip was terminal.
   *
   * Returns `"unwired"` when no seam is wired (stub/test executors): the caller keeps the legacy behaviour,
   * rethrowing the trip or, for a pending request, dispatching as before. Returns `"redrive"` when the server
   * REFUSED the park because the owner extended the run in the request-then-park window: the run wall is
   * re-armed (an extension counts once, see {@link rearmWallAfterRefusal}), the sticky wall mode is cleared
   * and the caller re-drives the same prompt. Every other outcome throws:
   *  - `parked` / `undeliverable`: {@link PlanningWallStop} carrying `walled` (both keep clone and HOME and
   *    send no terminal report, as in the implement loop);
   *  - `cancelled`, a sticky cancel, a terminal lifecycle fence: the cancel error;
   *  - a refusal that proves earlier completion attempts under the interlock: {@link PlanningWallStop}
   *    carrying `completionHeld`, or `walled` when the sink refused the hold (no re-drive either way);
   *  - a `disk` stop, a pending `now` pause (PauseNowSignal) or a pending credential switch
   *    (CredentialSwitchSignal): the newer control wins and is raised for its own handling;
   *  - a guarded command lane that did not settle: its failure, since no later turn could run a command.
   *
   * No pre-park completion check: the server refuses a wall park once completion attempts exist.
   */
  private async routePlanningWall(
    ctx: RunContext,
    drive: DriveState,
    history: CompletionHistory,
  ): Promise<"redrive" | "unwired"> {
    if (!ctx.parkForWall) return "unwired";
    const state = drive.state;
    // The precedence every other post-await check uses: terminal fence, sticky cancel, disk stop.
    this.throwIfTerminal(ctx);
    if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
    throwIfDiskStop(ctx);
    const settlement = laneSettlement(state);
    const outcome = await this.parkForWall(ctx, { completedCount: 0, ...settlement });
    if (outcome === undefined) return "unwired";
    if (outcome === "parked" || outcome === "undeliverable") {
      throw new PlanningWallStop({ walled: { reason: REASON_WALL }, ...settlement });
    }
    if (outcome === "cancelled") throw new Error(REASON_CANCELLED);
    // "refused": the owner extended. A sticky cancel that raced the park wins over the extension.
    if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
    const refresh = ctx.takeWallParkRefresh?.();
    history.observe(refresh?.completionAttempts);
    if (ctx.completionInterlock && history.priorAttempt) {
      throw new PlanningWallStop(
        await this.routeSummaryHold(ctx, REASON_WALL, true, { allowDegradedCapture: true, ...settlement })
          ? { completionHeld: { reason: REASON_WALL }, ...settlement }
          : { walled: { reason: REASON_WALL }, ...settlement });
    }
    this.rearmWallAfterRefusal(drive, refresh);
    ctx.clearWallMode?.();
    this.throwIfTerminal(ctx);
    if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
    this.clearTrip(state);
    throwIfDiskStop(ctx);
    this.settlePauseSignal(ctx, state);
    // A newer owner `now` pause (clearWallMode keeps it) or a credential switch that landed during the park
    // round-trip is handled before another provider turn. A switch inside a revision's defer window is not
    // pending by design (steering holds it) and is re-delivered when the window closes.
    if (ctx.pauseModeRequested?.() === "now") throw new PauseNowSignal();
    if (ctx.credentialSwitchPending?.()) throw new CredentialSwitchSignal();
    // A `wall` pause keeps its first-wins trip over a failed lane join, so clearTrip above does not raise it.
    // The lane refuses every command from here on: stop instead of asking the provider again.
    if (state.laneSettlementFailure) throw state.laneSettlementFailure;
    return "redrive";
  }

  /**
   * Issue #5155: re-arm the run wall after a REFUSED planning wall park, so an extension counts exactly once
   * across planning and implementation. A served total above `drive.maxServedWallMs` lifts the wall by the
   * delta and is WRITTEN BACK to the high-water mark, which phaseRunLoop starts from: its own upward-only
   * lift then applies only a larger total. With both server totals the wall becomes the server's own
   * remaining time (total - used, both server-derived, so no cross-host clock comparison), at least the
   * rounding/race allowance; with none it is at least one claim-time wall (the pre-#1600 re-arm). No
   * `running` report is sent for this: the row is `awaiting_approval` and would refuse it.
   */
  private rearmWallAfterRefusal(drive: DriveState, refresh: WallParkRefresh | undefined): void {
    const state = drive.state;
    const total = refresh?.totalSeconds;
    const used = refresh?.usedSeconds;
    if (typeof total === "number") {
      const servedMs = total * 1000;
      if (servedMs > drive.maxServedWallMs) {
        state.wallRemainingMs += servedMs - drive.maxServedWallMs;
        drive.maxServedWallMs = servedMs;
      }
    }
    state.wallRemainingMs = typeof total === "number" && typeof used === "number"
      ? Math.max((total - used) * 1000, this.redriveAllowanceMs)
      : Math.max(state.wallRemainingMs, drive.initialWallMs);
  }

  /**
   * PRD #88 M1: run one clarification park, or explain why it did not happen.
   *
   * Returns what the next turn should be told. Three non-park outcomes, all of which
   * continue the run rather than ending it:
   *
   *  - No ctx.askUser wired ⇒ FAIL OPEN (a feed notice, proceed). The opposite of the
   *    plan gate, which throws when ctx.gatePlan is missing. An ungated plan would
   *    push unreviewed work; an unaskable question only loses a clarification, and
   *    failing closed would kill runs on any executor that never wired it.
   *  - The per-run cap is spent ⇒ notice, proceed. Without this a lead that answers
   *    every answer with another question would park forever, one deadline at a time.
   *  - A park that resolves with `cancel` ⇒ reported so the caller can abort.
   */
  private async askUserOrContinue(
    ctx: RunContext,
    questions: AskUserQuestion[],
    questionsAsked: number,
    parkAt?: { completedCount: number; total?: number },
    requestPark = ctx.requestParkRun,
  ): Promise<{ parked: boolean; runPaused?: boolean; cancelled?: boolean; questionsUsed?: number; followUp: string }> {
    const headers = questions.map((q) => q.header || q.question).join("; ");
    if (!ctx.askUser) {
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: { text: QUESTION_UNWIRED_NOTICE },
      });
      return { parked: false, followUp: unansweredPrompt(questions) };
    }
    const cap = questionMax(ctx.config ?? null);
    if (questionsAsked >= cap) {
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: {
          text: `${QUESTION_CAP_NOTICE} (limit ${cap}). Asked: ${headers}`,
        },
      });
      return { parked: false, followUp: unansweredPrompt(questions) };
    }
    let verdict = await ctx.askUser(questions);
    const questionsUsed = 1;
    // Only a validated answer to an active implementation question is a command.
    // The worker callback consumes owner retries internally; only the model question uses budget.
    if (parkAt && parkRunEligible(ctx, "implement") && isParkAnswer(verdict) && requestPark) {
      const disposition = await requestPark(parkAt);
      if (disposition.kind === "paused") return { parked: true, runPaused: true, followUp: "" };
      if (disposition.kind === "cancel") return { parked: true, cancelled: true, followUp: "" };
      verdict = disposition;
    }
    if (verdict.kind === "cancel")
      return { parked: true, cancelled: true, followUp: "" };
    ctx.emit({
      kind: "answer",
      agent: "lead",
      payload: { answers: verdict.answers },
    });
    return {
      parked: true,
      questionsUsed,
      followUp: answeredPrompt(questions, verdict.answers, parkAt && parkRunEnabled(ctx, "implement") ? PARK_RUN_CONTINUATION : undefined),
    };
  }

  private async driveTurn(
    ctx: RunContext,
    turnConfig: ClaudeTurnConfig,
    phase: "plan" | "implement",
    resumeId: string | undefined,
    prompt: string,
    state: RunDrive,
    idleMs: number,
    // PRD #1064 M1 (Decisions 1/2): called the moment the reducer folds a `report_progress`
    // signal (below), off the hot loop. The implement loop passes a per-turn closure that
    // diffs the observation for transition frames and enqueues the immediate push via
    // `ctx.reportProgress`; the plan gate passes nothing (no progress is reported while
    // planning), keeping the streaming scope ignorant of milestones.
    onProgress?: (progress: MilestoneProgress) => void,
    // Issue #1800: called when the turn first yields an event that evidences the model processing
    // the prompt (evidencesModelProcessing), NOT on init or other lifecycle frames. A re-drive of
    // the same turn (driveTurnWithEmptyRecovery) calls it again, so the handler must be idempotent.
    onFirstEvent?: () => void,
    beforeDispatch?: (prompt: string) => string,
  ): Promise<TurnResult> {
    this.throwIfTerminal(ctx);
    // Issue #3174: recorded on entry so a pre-dispatch trip, which skips the finally below, leaves
    // this attempt's requested session rather than an earlier attempt's.
    state.lastTurnSessionId = resumeId;
    // Issue #4201: the first turn after an applied in-place switch spends the flag, whether or not it
    // resumes a session; only a turn that did ask to resume is watched for a refused resume, so a later
    // unrelated fresh init or transcript error is never attributed to the switch.
    const armed = state.postSwitchResume === true;
    if (armed) state.postSwitchResume = false;
    const postSwitchResume = armed && resumeId !== undefined;
    state.lastTurnPostSwitch = postSwitchResume;
    state.lastTurnModelEvidence = false;
    state.lastTurnFailedTerminal = false;
    // A trip may already be pending (e.g. a cancel that landed during the gate).
    if (state.tripReason) throw this.tripError(state);

    // The owner still owns the neutral abort signal (trip/cancel drives it); the
    // adapter links the SDK's own controller to it. state.currentChild is the sink
    // the adapter's spawn records into, so trip() can group-kill the current child.
    const abortController = new AbortController();
    state.currentAbort = abortController;
    state.currentChild = {};

    let idleTimer: NodeJS.Timeout | undefined;
    // Issue #4201: the credential epoch this whole turn runs under, snapshotted once at turn start.
    // An applied switch cannot happen mid-turn (it needs a trip and a restart), so every frame of
    // the turn carries one ordinal; the base epoch (0) stays the absent field on the wire.
    const epoch = ctx.credential?.().ordinal ?? 0;
    // Issue #2471: the guarded command lane of this run (undefined unless guard-bound).
    const lane = this.guardLane;
    const outstandingTools = new Set<string>();
    const armIdle = (): void => {
      if (idleTimer) clearTimeout(idleTimer);
      idleTimer = undefined;
      if (outstandingTools.size > 0) return;
      idleTimer = setTimeout(() => this.trip(state, REASON_IDLE), idleMs);
      idleTimer.unref?.();
    };

    // PRD #1146 M2: the per-run reducer folds the neutral event stream; the owner
    // keeps trip/precedence/limit-classify and delivers ctx.emit / onProgress /
    // ctx.onSessionId / orphan-warn from each reduction. The adapter decodes raw
    // SDK frames into those neutral events and owns the lead context read.
    const reducer = this.reducer;
    // Per-run reducer, REUSED across turns: reset its per-turn accumulators at the TOP
    // of every turn — unconditionally, before any event is accepted — so a prior turn
    // that ended by throw (skipping the reducer's `finish`) cannot leak stale per-turn
    // state (leadText / turnSessionId / result / signals) into this one. The run-level
    // session latch is preserved (beginTurn does not touch it). Observable no-op on the
    // clean path, where the state is already fresh from construction or the prior turn.
    reducer.beginTurn();
    let sawTerminal = false;
    let terminal: HarnessTerminal | undefined;
    let processedEvents = 0;
    // Issue #3179: every event the stream yielded; zero with no terminal is an event-free stream.
    let eventsSeen = 0;
    // Issue #3174: hoisted so the finally can record per-session model evidence.
    let sawModelEvidence = false;
    let result: TurnResult;
    // issue #1656: the session THIS turn actually runs, read off the turn's own events, and
    // whether an init reported a session other than the requested resume. Unlike the once-per-run
    // latch above, these see a later turn whose requested resume came back as a fresh session.
    // The init's id is authoritative; failing that, the last id on a main-thread event. A
    // subagent frame's id never counts, so it cannot replace the root session.
    let initSessionId: string | undefined;
    let turnSessionId: string | undefined;
    let freshInit = false;
    // Issue #5065: this turn's settings verdict passed while a fresh replacement's verification was forced.
    let forcedVerdict = false;
    // The session a retry/resume of THIS turn should continue: the one the turn ran; with none
    // seen, the requested one, but only when no init reported a different (fresh) session.
    // Shared by the signal-death and provider-transient throw paths (issue #1666).
    const resumableSessionId = (): string | undefined =>
      initSessionId ?? turnSessionId ?? (freshInit ? undefined : resumeId);

    // PRD #3244: record the lead's requested config for this phase before the turn starts. A new
    // entry only on a phase change (a re-driven turn of the same phase is a no-op); bounded to 3 s
    // inside the reporter, which never throws. A trip that landed meanwhile still wins below.
    // An inactive or disabled reporter gets no entry and hands the harness no probe callback.
    let onRuntimeConfig: RunTurnRequest["onRuntimeConfig"];
    let markObserved: (() => void) | undefined;
    if (ctx.leadConfig?.enabled) {
      const reporter = ctx.leadConfig;
      const entry: PhaseEntry = await reporter.enterPhase(phase, phase === "plan" ? state.planRequest : state.implementRequest);
      // PRD #3244 M2: only the first turn of a phase entry asks the runtime for its config, so the
      // single settings probe runs at most once per entry. The callback never throws into the turn.
      const key = `${entry.phase}:${entry.entry}`;
      const seen = (state.observedEntries ??= new Set<string>());
      if (!seen.has(key)) {
        // The key is spent when the lead init arrives (below), not when the callback is handed over:
        // a turn that yields no init and is retried keeps its chance, and a later turn of the entry
        // cannot start a second probe while the first turn's probe is still settling.
        markObserved = () => seen.add(key);
        onRuntimeConfig = (obs) => {
          seen.add(key);
          try {
            reporter.observe(entry, toLeadObservation(obs));
          } catch {
            /* an observation is best-effort and never reaches the turn */
          }
        };
      }
      if (state.tripReason) throw this.tripError(state);
    }
    this.armWall(state);
    // Budget already spent by earlier turns → fail now rather than run unbounded.
    if (state.tripReason) throw this.tripError(state);
    try {
      armIdle();
      if (lane) {
        state.laneTurnOpen = true;
        // Issue #2471: capture the worker-memory context for this turn. A capture failure has
        // already tripped the turn with the runner's own stop (the carrier), and rethrows it.
        // Issue #4076: a ctx.signal already spent by a given-up credential switch stays aborted
        // for the rest of the run; leaving it out keeps the retried turn's guarded commands live.
        // Issue #4090: likewise a PauseNowSignal ctx.signal whose park was declined or refused,
        // unless an interrupt was dropped this run (settlePauseSignal / markInterruptDropped).
        lane.beginTurn(AbortSignal.any([
          abortController.signal,
          ...(ctx.signal && ctx.signal !== this.spentSwitchSignal && ctx.signal !== this.consumedPauseSignal
            ? [ctx.signal] : []),
          ...(ctx.terminalLifecycleSignal ? [ctx.terminalLifecycleSignal] : []),
        ]));
      }
      // The owner hands the adapter the per-turn ClaudeTurnConfig ingredients (plan
      // or implement, computed by phaseSetup/phaseRunLoop, agents.ts used as-is) plus
      // the current-child sink; the adapter assembles the SdkOptions and finalizes
      // resume/abort/spawn per turn.
      if (phase === "implement") await state.refreshCodeCrossCheckTools?.();
      // Issue #4939: no implementation turn is built while a switch is pending or the approved `running` is unconfirmed.
      if (phase === "implement") ctx.admitImplementationTurn?.();
      // Issue #2471: fail closed if a guard-bound run is ever about to build a turn without the
      // guarded command routing (native Bash would then bypass the supervised lane).
      if (lane && turnConfig.guardedCommand !== true) {
        throw new TrustedExecutionRefusal("guard-bound run built a turn config without the guarded command routing");
      }
      this.harness.prepareTurn({ ...turnConfig, agents: withCIEvidenceAgents(turnConfig.agents ?? {}, ctx.ciEvidence) }, state.currentChild);
      // Issue #5115: the effort this turn actually sends, after the provider model-map rule. The barrier below
      // expects it (never the pre-rule request the lead-config row reports), and a change is told once per model.
      const sentEffort = claudeTurnEffortDecision(turnConfig);
      state.noteProviderEffort(sentEffort.notice);
      prompt += ciEvidencePrompt(ctx.ciEvidence);
      if (parkRunEnabled(ctx, phase)) {
        // buildImplementPrompt's later-turn opening must also allow dependency waiting.
        prompt = prompt.replace(
          /^Continue the implementation\. Address any remaining review findings, keep\niterating between your subagents until the review passes\./,
          PARK_RUN_CONTINUATION,
        );
        if (!prompt.startsWith(PARK_RUN_CONTINUATION)) prompt += "\n\n" + PARK_RUN_CONTINUATION;
      }
      if (beforeDispatch) prompt = beforeDispatch(prompt);
      // PRD #3252 D8: with a claim `plan_phase`, the first implement turn and the first plan turn that
      // resumes an existing session withhold the prompt until the runtime's applied settings match.
      // Issue #5065: a fresh restart after a refused post-switch resume (forceVerifyPhase) is verified too.
      // The force outranks an earlier verdict: the replacement is a new query and needs its own verdict, held
      // until that query has also established a session (cleared in the finally below), so an event-free
      // re-drive of the replacement verifies again too.
      const verifyPhase = ctx.config?.plan_phase !== undefined && (state.forceVerifyPhase === phase ||
        (!state.phaseVerified?.has(phase) && (phase === "implement" || resumeId !== undefined)));
      const request: RunTurnRequest = {
        semanticPlanning: ctx.semanticPlanning,
        ownerDecisionRequested: ctx.completionInterlock === true && resolveRunKind(ctx.kind) === "issue" && !ctx.interactive,
        redactText: ctx.redactText,
        prompt,
        // The neutral fields below are carried as-is; the placeholders
        // (systemPrompt/agents/leadSkills) are NOT read by the Claude adapter, which
        // assembles its SdkOptions from turnConfig directly (the agents.ts
        // AgentDefinitions and live in-process MCP server references cannot be
        // round-tripped through the neutral HarnessAgent surface in m1).
        systemPrompt: "",
        resumeSessionId: resumeId,
        signal: abortController.signal,
        phase,
        agents: {},
        leadSkills: [],
        ...(onRuntimeConfig ? { onRuntimeConfig } : {}),
        ...(verifyPhase
          ? {
              verifyApplied: {
                ...(turnConfig.model !== undefined ? { model: providerMappedModel(ctx, turnConfig) ?? turnConfig.model } : {}),
                // Issue #5115: an `off` map entry sends no effort, so the barrier expects the runtime to apply none.
                ...(providerEffortOff(turnConfig.providerModelMap, turnConfig.model)
                  ? { effortOff: true as const }
                  : sentEffort.effort !== undefined ? { effort: sentEffort.effort } : {}),
              },
              onPhaseVerified: () => {
                (state.phaseVerified ??= new Set()).add(phase);
                if (state.forceVerifyPhase === phase) forcedVerdict = true;
              },
              // Issue #5065: the first post-switch resume may read the CLI's refusal frame when the barrier's
              // `getSettings` is rejected (never releasing the prompt); every other turn holds as before.
              ...(postSwitchResume ? { resumeRefusalProbe: true as const } : {}),
            }
          : {}),
      };
      const turn = this.harness.startTurn(request);
      for await (const event of turn.events) {
        eventsSeen++;
        if (evidencesModelProcessing(event)) processedEvents++;
        if (!sawModelEvidence && evidencesModelProcessing(event)) {
          sawModelEvidence = true;
          try {
            onFirstEvent?.();
          } catch (err) {
            this.log.warn("model-evidence handler threw", { run_id: ctx.runId, error: errMessage(err) });
          }
        }
        if (event.kind === "frame") {
          if (event.signals?.parkRun && !parkRunEnabled(ctx, phase)) throw new Error("illicit park_run signal");
          for (const item of event.items) {
            if (item.kind !== "tool" || item.id === undefined) continue;
            if (item.phase === "started" && item.signal === undefined) {
              outstandingTools.add(item.id);
            } else if (item.phase === "finished") {
              outstandingTools.delete(item.id);
            }
          }
        }
        armIdle(); // any event is liveness when no tool is outstanding
        if (event.kind === "initialized") {
          markObserved?.();
          if (event.sessionId) initSessionId = event.sessionId;
          if (event.freshSession === true) freshInit = true;
          // Issue #4201 (a): the SDK started a fresh session instead of resuming the one the switch
          // continued (ADR-1562 fresh_session). The turn already runs in a fresh session in the same cwd.
          if (event.freshSession === true && postSwitchResume) this.emitCredentialResumeRefused(ctx, state, epoch);
        } else if (event.sessionId && !(event.kind === "frame" && event.origin.kind === "subagent")) {
          turnSessionId = event.sessionId;
        }
        const reduction = await reducer.accept(event);
        // First-truthy session id once per run: the run callback, catch-and-warn
        // exactly as before (a handler throw must not fail the turn).
        if (reduction.firstSessionId !== undefined) {
          try {
            ctx.onSessionId?.(reduction.firstSessionId);
          } catch (err) {
            this.log.warn("onSessionId handler threw", {
              run_id: ctx.runId,
              error: errMessage(err),
            });
          }
        }
        // PRD #99: alarm on a frame that carries an invocation id but no role
        // field. Logged HERE rather than in the pure reducer, which has no logger;
        // the `kind` is the ONLY thing logged — no id, no label.
        for (const d of reduction.diagnostics) {
          this.log.warn(
            "frame carried parent_tool_use_id without subagent_type",
            { run_id: ctx.runId, kind: d.frameKind },
          );
        }
        for (const raw of reduction.messages) {
          // PRD #4320 P7: a provider run reports tokens, never the SDK's vendor-priced cost.
          const em = ctx.provider ? stripProviderCost(raw) : raw;
          ctx.emit(epoch > 0 ? { ...em, credentialEpochOrdinal: epoch } : em);
        }
        if (event.kind === "initialized" && event.pluginErrors && event.pluginErrors.length > 0) {
          this.onPluginLoadErrors(ctx, state, event.pluginErrors);
          // A skills run tripped above: stop now rather than let the turn work without them.
          if (state.tripReason) throw this.tripError(state);
        }
        // PRD #1064 M1: push + emit transition frames the MOMENT progress is
        // observed, not at the next turn boundary. Fire-and-forget in the runner.
        if (reduction.progress) onProgress?.(reduction.progress);
        if (event.kind === "turn_finished") {
          sawTerminal = true;
          terminal = event.terminal;
          // The turn is done. Request root stop so a lingering background bash the
          // agent left running can't pin the iterator open (bottega's pattern).
          turn.requestStop("terminal");
          break;
        }
      }

      // Run-lane precedence, EXACTLY as before: the first-wins watchdog/cancel trip
      // wins over every other failure; then a query/iteration/close throw (handled
      // by the catch below); then a failed terminal is classified and materialized
      // into today's typed exception; a clean EOF returns the accumulated result.
      if (state.tripReason) throw this.tripError(state);
      if (sawTerminal && terminal && terminal.outcome === "failed") {
        // Issue #5065: every throw from this block (and a malformed-value throw inside it) comes from the
        // failed terminal itself, so the #4201 refusal arm can tell a terminal-classified failure from a
        // thrown transcript error.
        state.lastTurnFailedTerminal = true;
        // PRD #35: classify at the completion point with Date.now() (not earlier in
        // the stream). A usage-limit death materializes as the TYPED LimitReachedError
        // carrying the normalized reset; a genuine (non-transient) failure materializes
        // via the closure into an accurate message (issue #1088: a readable
        // `provider error: <status> <text>` for an api error, else
        // `agent run failed: ${subtype}`, and NEVER `agent run failed: success`). The
        // materializer retains the RAW subtype; malformed-value conversion throws HERE,
        // at this call site.
        const limitFacts = classifyLimitEvidence(
          terminal.limitEvidence ?? { explicitExhaustion: false },
          Date.now(),
        );
        // issue #1088: a usage-limit death (limitFacts) still wins and materializes the
        // TYPED LimitReachedError. Otherwise, a TRANSIENT provider error (429/5xx/529, a
        // status-less transport api_error, or a 403 Cloudflare edge block page, issue #4271)
        // is thrown as a ProviderTransientError so the
        // recovery wrapper retries it and, on a sustained outage, PARKS via recovery_wait
        // instead of terminal-failing. Every other api error (401, a non-Cloudflare 403, 400)
        // fails through materialize as before (isProviderTransient excludes them).
        //
        // Issue #3767: a lead spend-limit 400 is an owner-held park candidate and is classified
        // FIRST, so neither stale rate-limit evidence (limitFacts) nor the transient branch can
        // shadow it. The runner decides whether the api can take it; otherwise this error's
        // message is today's failure text.
        // PRD #4320 D11: on a provider run a terminal gateway 429 or 529 (after the CLI's own bounded
        // retries) parks as a limit with the provider reason and NO reset time: the vendor reset and
        // pool machinery does not apply to a gateway.
        if (ctx.provider && isGatewayLimitStatus(terminal.apiErrorStatus)) {
          throw new LimitReachedError({ rateLimitType: PROVIDER_GATEWAY_LIMIT, detail: "provider gateway limit" });
        }
        const spend = classifySpendLimitTerminal(terminal);
        if (spend) {
          throw new SpendLimitHoldError(
            providerErrorMessage(terminal.apiErrorStatus, terminal.resultText, ctx.redactText),
            spend.detail,
            resumableSessionId(),
          );
        }
        if (!limitFacts && isProviderTransient(terminal)) {
          throw new ProviderTransientError(
            providerErrorMessage(terminal.apiErrorStatus, terminal.resultText, ctx.redactText),
            terminal.apiErrorStatus,
            resumableSessionId(),
          );
        }
        const thrown = terminal.failure
          ? terminal.failure.materialize(limitFacts)
          : { original: new Error("agent run failed: unknown") };
        // Issue #5065: the CLI's local refusal to resume a transcript it never saved arrives as this
        // result frame, as the query's very first raw frame, not as a thrown error. Typed here so the
        // post-switch arm in driveTurnWithEmptyRecovery can act on the frame's shape, not its text; that
        // arm unwraps it, so it never leaves driveTurnWithEmptyRecovery.
        if (!limitFacts && terminal.resumeRefusalShape === true && terminal.rawFramesBefore === 0 &&
            thrown.original instanceof Error) {
          throw new ResumeTranscriptRefusedError(thrown.original, terminalReportsUsage(terminal), terminal.barrierHold);
        }
        throw thrown.original;
      }
      const end: TurnStreamEnd =
        sawTerminal && terminal
          ? { kind: "terminal", terminal }
          : { kind: "exhausted" };
      result = reducer.finish(end).result;
    } catch (err) {
      // A watchdog/cancel trip surfaces as its static reason, not the raw
      // AbortError the aborted iterator throws.
      if (state.tripReason) throw this.tripError(state);
      // PRD #3252 D8: an unverified phase switch is final for this claim: no resume, no retry.
      if (err instanceof PhaseSwitchUnverifiedError) throw err;
      // issue #1656: only with no trip pending — every uzi kill sets tripReason first — is a
      // SIGTERM/SIGKILL death of the CLI foreign, and resumable by the recovery wrapper.
      const death = err instanceof Error ? foreignCliTermination(err) : undefined;
      if (err instanceof Error && death !== undefined) {
        // Resume the session this turn ran (see resumableSessionId); none: fail as before.
        throw new CliSignalDeathError(err, death, resumableSessionId(), state.currentChild.pid);
      }
      throw err instanceof Error ? err : new Error(errMessage(err));
    } finally {
      // Issue #3174: every exit, trips included, records the session this attempt ran.
      const ranSession = resumableSessionId();
      // Issue #5065: the forced verification of a fresh replacement ends only once that query both passed its
      // own settings verdict and established a session.
      if (forcedVerdict && ranSession !== undefined && state.forceVerifyPhase === phase) state.forceVerifyPhase = undefined;
      state.lastTurnSessionId = ranSession;
      state.lastTurnModelEvidence = sawModelEvidence;
      if (sawModelEvidence && ranSession !== undefined) state.turnEvidencedSessions.add(ranSession);
      if (idleTimer) clearTimeout(idleTimer);
      this.disarmWall(state);
      state.currentAbort = undefined;
      // The turn's CLI has exited: forget its pid so no later trip can signal a recycled one.
      state.currentChild = {};
      if (lane) {
        // Issue #2471: no model command outlives its turn, so this runs before every catch arm of
        // the implement loop and before any pause, wall or credential-switch park. A failed join
        // never replaces an error already in flight: it is carried (first-wins, like any trip) and
        // surfaces through the trip check right after this block when the turn was returning.
        try {
          await lane.quiesce(GUARDED_LANE_QUIESCE_MS);
        } catch (err) {
          const failure = err instanceof Error ? err : new Error(errMessage(err));
          // Issue #4201: recorded apart from the first-wins carrier, which keeps an earlier switch
          // trip and would otherwise lose this failure.
          state.laneSettlementFailure ??= failure;
          this.laneUnsettled = true;
          // A wall trip that came first still needs to reach its disposition sink, in planning (#5155)
          // and in the implement phase (#5220). The sink skips capture.
          if (state.tripReason !== REASON_WALL) this.tripCarrier(state, failure);
        } finally {
          state.laneTurnOpen = undefined;
        }
      }
    }
    // The for-await terminal break has closed the SDK iterator, and the finally above
    // has debited the wall and cleared the turn's watchdog/abort state. The run's trip
    // owns interruption precedence; ctx.signal may still carry a handled PauseNowSignal.
    if (state.tripReason) throw this.tripError(state);
    // Issue #3179: a stream that ended with no events and no terminal is not a completed turn.
    // With no events seen, resumableSessionId() is the requested resume id.
    if (!sawTerminal && eventsSeen === 0) throw new EventFreeStreamError(resumableSessionId());
    if (sawTerminal && terminal?.outcome === "success" && processedEvents > 0 &&
        !ctx.cancelRequested?.() && !ctx.terminalLifecycleSignal?.aborted && (state.wallExempt || state.wallRemainingMs > 0)) {
      await ctx.onModelTurnSettled?.(processedEvents);
    }
    return result;
  }

  /**
   * issue #1197 (D-RC2b) + issue #1088: drive one turn, then bounded/budget-safe/
   * cancel-safe in-process retries when — and ONLY when — that turn either returned
   * POSITIVELY empty (0 turns, no model activity, no plan/questions/done), threw a
   * {@link ProviderTransientError} (a 429/5xx/529, a status-less transport api error or a
   * 403 Cloudflare edge block page), OR
   * threw an {@link EventFreeStreamError} (issue #3179: the stream ended with no events and
   * no terminal; the same prompt is re-driven, and the interrupted-calls note the preceding
   * dispatch appended, if any, is re-sent only after such an attempt).
   * Every OTHER return or throw is unchanged: a turn that ran but did not submit a plan
   * stays REASON_NO_PLAN in the caller, a turn with MISSING metrics returns unchanged,
   * and a genuine (non-transient) failure re-throws to fail the run.
   *
   * BOTH driveTurn calls are inside the try/catch (issue #1088): the FIRST turn's
   * transient throw must be caught here too — otherwise a first-turn ProviderTransientError
   * would escape to runner.ts, which catches only TransientRecoveryError, and the run would
   * FAIL instead of park.
   *
   * Invariants (the reason this is a wrapper, not inlined in driveTurn):
   *  - A genuine cancel/idle/wall trip WINS: `state.tripReason` is thrown FIRST — in the
   *    catch of every drive AND before each backoff/re-drive — so a real trip keeps its
   *    existing terminal/cancelled outcome and is NEVER reclassified as recovery.
   *  - A LimitReachedError (usage-limit death) and any non-transient failure re-throw
   *    unchanged — only a positively-empty turn or a ProviderTransientError is retried.
   *  - Budget exhaustion is NEVER a recovery trigger: the backoff is skipped once the
   *    wall is spent, and the next driveTurn's `armWall` trips REASON_WALL naturally —
   *    the genuine wall outcome, not a park. The between-turns wait is debited from the
   *    wall (disarmed between turns) so the next turn sees the true remaining budget.
   *  - A {@link CliSignalDeathError} (issue #1656: a foreign SIGTERM/SIGKILL of the CLI) is
   *    re-driven at once on the same session, at most CLI_SIGNAL_DEATH_MAX_RETRIES times per
   *    turn on a counter no other retry touches; with no known session, or once spent, the
   *    SDK's own error re-throws and the run fails as before (never the recovery_wait park).
   *  - The re-drive resumes the last session observed — a fresh empty planning turn's
   *    `turn.sessionId`, or a transient throw's `err.sessionId`. The persisted
   *    first-session ID stays authoritative.
   * Only after the bounded retries are exhausted (still positively-empty, or still
   * throwing transient) does this throw {@link TransientRecoveryError} → the
   * recovery_wait park (D-RC2c), with a provider-aware message when the cause was a
   * ProviderTransientError.
   */
  private async driveTurnWithEmptyRecovery(
    ctx: RunContext,
    turnConfig: ClaudeTurnConfig,
    phase: "plan" | "implement",
    resumeId: string | undefined,
    prompt: string,
    state: RunDrive,
    idleMs: number,
    onProgress?: (progress: MilestoneProgress) => void,
    onFirstEvent?: () => void,
    beforeDispatch?: (prompt: string) => string,
    // Issue #5065: rebuilds this turn's prompt for a session that has no history (the one fresh restart after a
    // refused post-switch resume). Undefined, or returning undefined, means the context cannot be rebuilt
    // safely and the refusal is not recovered.
    sessionlessPrompt?: () => string | undefined,
  ): Promise<TurnResult> {
    // issue #1088: a driveTurn either RETURNS a result (possibly positively-empty) or
    // THROWS. A ProviderTransientError throw is captured (retry it, like an empty turn);
    // a CliSignalDeathError is re-driven inside runOnce on its own bound (issue #1656);
    // a trip / LimitReachedError / any other throw re-throws unchanged. `turn` is left
    // undefined on a captured transient throw, `lastProviderErr` records the latest one.
    let turn: TurnResult | undefined;
    let lastProviderErr: ProviderTransientError | undefined;
    // issue #1656: resumes spent on foreign CLI signal deaths in THIS turn. Declared outside
    // runOnce so the provider/empty-turn retries below can neither reset nor extend it.
    let signalDeathRetries = 0;
    // Issue #4201 (b): the one restart a refused post-switch resume is allowed.
    let resumeRefusalSpent = false;
    // issue #3179: the latest attempt ended with an event-free stream (cleared by every other
    // outcome), so the exhaustion throw and the retry notice describe the FINAL attempt.
    let lastEventFree: EventFreeStreamError | undefined;
    // issue #3179: the interrupted-calls note must reach the model once, but an event-free attempt
    // never processed its prompt. `lastSuffix` is what the immediately preceding dispatch appended;
    // `replayAfterEventFree` makes the next dispatch re-send exactly that, without consulting the
    // original hook (whose once-only latch already fired).
    let lastSuffix = "";
    let replayAfterEventFree = false;
    // Whether the original hook has run (its once-only latch fired), so a replay of lastSuffix is owed.
    let hookConsulted = false;
    const dispatchHook = beforeDispatch
      ? (input: string): string => {
          if (replayAfterEventFree) return input + lastSuffix;
          hookConsulted = true;
          const out = beforeDispatch(input);
          lastSuffix = out.startsWith(input) ? out.slice(input.length) : "";
          return out;
        }
      : undefined;
    const runOnce = async (): Promise<void> => {
      for (;;) {
        try {
          turn = await this.driveTurn(
            ctx,
            turnConfig,
            phase,
            resumeId,
            prompt,
            state,
            idleMs,
            onProgress,
            onFirstEvent,
            dispatchHook,
          );
          if (ctx.waitForEvalLimit && isPositivelyEmpty(turn) && turn.rateLimit?.status === "rejected") {
            throw new LimitReachedError({ resetsAtMs: turn.rateLimit.resetsAtMs, rateLimitType: turn.rateLimit.window });
          }
          lastProviderErr = undefined;
          lastEventFree = undefined;
          replayAfterEventFree = false;
          return;
        } catch (err) {
          // A real cancel/idle/wall trip WINS and keeps its existing outcome.
          if (state.tripReason) throw this.tripError(state);
          // PRD #3252 D8: ahead of every retry arm below (event-free, signal death, resume refusal).
          if (err instanceof PhaseSwitchUnverifiedError) throw err;
          if (err instanceof LimitReachedError) {
            if (!ctx.waitForEvalLimit) throw err;
            await ctx.waitForEvalLimit(err);
            if (state.tripReason) throw this.tripError(state);
            resumeId = state.lastTurnSessionId ?? resumeId;
            replayAfterEventFree = hookConsulted;
            continue;
          }
          if (err instanceof EventFreeStreamError) {
            // issue #3179: retry like an empty turn, resuming the session driveTurn resolved.
            lastEventFree = err;
            lastProviderErr = undefined;
            turn = undefined;
            resumeId = err.sessionId;
            replayAfterEventFree = true;
            return;
          }
          replayAfterEventFree = false;
          if (err instanceof CliSignalDeathError) {
            // The CLI is dead: from here on its pid is reaped group-only, whatever happens next.
            if (err.pid !== undefined) this.deadCliPids.add(err.pid);
            // issue #1656: resume the session the dead turn ran (driveTurn resolved it against
            // the id the turn started with). With none, or once the bound is spent, fail exactly
            // as before with the SDK's own error: never a fresh session labelled a resume, never
            // recovery_wait.
            const sessionId = err.sessionId;
            if (sessionId === undefined || signalDeathRetries >= CLI_SIGNAL_DEATH_MAX_RETRIES) {
              throw err.original;
            }
            // Reap the dead CLI's process group before resuming (its orphans, e.g. a nohup'd
            // child that could read the PAT, go with it), and resume only once the group is
            // CONFIRMED gone: a resumed run can last hours, and a pid left for the run-end
            // killAgentTree could by then name a recycled group. Unconfirmed (still present or
            // unknowable, or no recorded pid to check) fails the run as before and keeps any
            // pid for the run-end reap. A trip landing during the confirmation poll wins with
            // its existing outcome, on both branches.
            const pid = err.pid;
            // The dead child's pid must not stay the trip target: a cancel landing during the
            // poll would otherwise group-kill it with killProcessGroup's bare-pid fallback.
            state.currentChild = {};
            const confirmed = pid !== undefined && (await this.reapDeadCliGroup(state, pid));
            // The wall is disarmed between turns, so a budget spent during the poll is noticed
            // here; it and any cancel/pause trip win over both branches.
            if (!state.tripReason && !state.wallExempt && state.wallRemainingMs <= 0) state.tripReason = REASON_WALL;
            if (state.tripReason) throw this.tripError(state);
            if (pid === undefined || !confirmed) {
              this.log.warn("agent CLI died from a foreign signal; its process group is not confirmed gone, not resuming", {
                run_id: ctx.runId,
                death: err.death,
              });
              throw err.original;
            }
            this.spawnedPids.delete(pid);
            this.deadCliPids.delete(pid);
            this.rootStartTimes.delete(pid);
            signalDeathRetries++;
            resumeId = sessionId;
            this.log.warn("agent CLI died from a foreign signal; resuming the session", {
              run_id: ctx.runId,
              death: err.death,
              attempt: signalDeathRetries,
            });
            ctx.emit({
              kind: "status",
              agent: "worker",
              payload: {
                text: `the agent CLI was terminated (${err.death}); resuming the session (${signalDeathRetries}/${CLI_SIGNAL_DEATH_MAX_RETRIES})…`,
              },
            });
            // Re-drive at once. The wall is not reset: driveTurn re-arms it with the remaining
            // budget and trips an already-spent one before any SDK call.
            continue;
          }
          // Issue #4201 (b): the first resumed turn after an applied in-place switch failed with an
          // allowlisted transcript-incompatibility and NO model evidence (nothing processed the prompt):
          // restart ONCE with the resume unset, in the same cwd. Any other failure (auth, billing, policy,
          // transport, partial) takes the ordinary path below, unchanged.
          //
          // Issue #5065: the CLI answers a resume it cannot resolve with a RESULT FRAME, not a thrown error.
          // driveTurn types that frame (its shape judged on the raw frame, first and only frame of the
          // query, in `isResumeRefusalResultFrame`) as ResumeTranscriptRefusedError. The `positiveUsage` veto
          // is defence in depth: that shape check already requires zero usage, so through the real harness it
          // never fires; it stays so retry authority holds here even if the shape check is ever widened. The
          // `!limitFacts` and typed-error exclusions are likewise belts no real refusal frame reaches. So is
          // the `heldUnverified` unwrap below: a barrier-probed refusal only arises on the first resumed turn
          // after a switch, where this arm always fires; it stays so a declined refusal keeps the phase hold.
          // A failure that came from a failed terminal otherwise (an api-error frame
          // that merely carries the phrase, a transient or spend-limit throw) never qualifies by its text;
          // only a thrown error does, as before.
          if (!resumeRefusalSpent && state.lastTurnPostSwitch === true && state.lastTurnModelEvidence === false &&
              resumeId !== undefined &&
              ((err instanceof ResumeTranscriptRefusedError && !err.positiveUsage) ||
                (state.lastTurnFailedTerminal !== true &&
                  !(err instanceof ProviderTransientError) && !(err instanceof SpendLimitHoldError) &&
                  !(err instanceof LimitReachedError) && isResumeTranscriptIncompatible(err)))) {
            // Issue #5065: the fresh session has no plan or transcript, so it gets a session-less rebuild of
            // this turn's prompt. Asked before any state changes: with no builder, or one that cannot rebuild
            // safely (it returns undefined or throws), nothing restarts and the refusal leaves exactly as a
            // declined one does (the phase hold on a probed refusal, otherwise the plain error).
            let rebuilt: string | undefined;
            try { rebuilt = sessionlessPrompt?.(); } catch { rebuilt = undefined; }
            if (rebuilt === undefined) {
              ctx.emit({
                kind: "status",
                agent: "worker",
                payload: {
                  text: "the earlier session could not be resumed and its context cannot be rebuilt safely; not starting a fresh session",
                },
              });
              throw err instanceof ResumeTranscriptRefusedError ? (err.heldUnverified ?? err.original) : err;
            }
            resumeRefusalSpent = true;
            resumeId = undefined;
            // Issue #5065: the fresh restart has no resume, so it would skip the settings barrier. On a run with
            // phase settings it is a new query that needs its own verdict before its prompt is sent, whether or not
            // the refused attempt was barrier-checked (an earlier verdict in this phase excuses only resumes).
            if (ctx.config?.plan_phase !== undefined) state.forceVerifyPhase = phase;
            // The refused attempt may have consumed beforeDispatch's once-only suffix (the interrupted-calls
            // note, issue #3179): the restart re-sends exactly what that dispatch appended.
            replayAfterEventFree = hookConsulted;
            prompt = (phase === "plan" ? RESUME_REFUSED_PLAN_PROMPT_NOTE : resumeRefusedPromptNote(ctx.issuesMode)) + rebuilt;
            this.emitCredentialResumeRefused(ctx, state, ctx.credential?.().ordinal ?? 0);
            continue;
          }
          // A refusal frame the arm did not recover leaves as the plain Error it always was
          // (runner.ts untypedExecutionFailure checks the prototype), never as the typed wrapper.
          if (err instanceof ResumeTranscriptRefusedError) throw err.heldUnverified ?? err.original;
          // Any genuine (non-transient) failure fails the run, exactly as before.
          if (!(err instanceof ProviderTransientError)) throw err;
          // A transient provider error: retry it like an empty turn, and preserve the
          // session lineage on this throw path (the clean path uses turn.sessionId).
          // driveTurn already resolved the session this turn ran, falling back to the requested
          // one when it saw none; undefined therefore means no session seen and none requested (or a
          // fresh init with no id): start fresh.
          lastProviderErr = err;
          lastEventFree = undefined;
          turn = undefined;
          resumeId = err.sessionId;
          return;
        }
      }
    };

    await runOnce();
    // The common path: a non-empty turn returns unchanged. Recovery is entered ONLY on a
    // positively-empty return (isPositivelyEmpty excludes missing metrics, plan, questions,
    // done and any model activity) or a captured ProviderTransientError (turn undefined).
    if (turn && !isPositivelyEmpty(turn)) return turn;

    for (let attempt = 1; attempt <= this.emptyTurnMaxRetries; attempt++) {
      // A real cancel/idle/wall trip WINS and keeps its existing outcome — throw it
      // FIRST, before any backoff or re-drive, so it is never reclassified as recovery.
      if (state.tripReason) throw this.tripError(state);
      // Cancel-safe backoff — charged turns skip it when the wall is already spent
      // (let the next driveTurn's armWall trip REASON_WALL; budget exhaustion is NEVER
      // a recovery trigger). Increasing per attempt; small (seconds) — the long backoff
      // is the server-owned recovery_wait park.
      if (state.wallExempt || state.wallRemainingMs > 0) {
        await this.emptyTurnBackoff(state, this.emptyTurnBackoffBaseMs * attempt);
      }
      // A truthful feed notice each attempt, right before the re-drive: provider-aware
      // when the last drive threw transient, else the empty-turn notice.
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: {
          text: lastProviderErr
            ? `the provider returned a transient error (${lastProviderErr.status ?? "API error"}); retrying…`
            : lastEventFree
              ? "the model stream ended without any events; retrying…"
              : "the model returned an empty result (0 turns, no activity); retrying…",
        },
      });
      // An empty fresh turn can still initialize a session. Resume it on retry:
      // the reducer already persisted that ID through its once-per-run callback.
      // Starting a second session would leave recovery pointing at the first. (On the
      // transient-throw path resumeId was already advanced inside runOnce.)
      if (turn) resumeId = turn.sessionId ?? resumeId;
      await runOnce();
      if (turn && !isPositivelyEmpty(turn)) return turn;
    }
    // PRD #1349 M3: bounded retries exhausted, still positively empty. Branch on THIS
    // (final) attempt's rate-limit verdict:
    //   - status === "rejected" ⇒ the turn was empty BECAUSE the account is rate-limited.
    //     Throw the TYPED LimitReachedError so runner.ts routes it to the usage-limit wait
    //     path (handleLimitReached, which respects `wait_on_limit`), NOT to the endless
    //     local recovery_wait retry. The reset/type ride verbatim; the SERVER owns
    //     rate_limit_type validation, reset validation, fallback scheduling and wait_on_limit.
    //   - anything else (no verdict, allowed/allowed_warning, utilization-only, or a
    //     rejected-then-allowed latest-wins → allowed) stays the generic recovery park.
    // This routing keys ONLY on `rejected` and DELIBERATELY does NOT reuse
    // classifyLimitEvidence's future-reset corroboration (limit.ts): a missing or past
    // reset must STILL take the limit path here — that gate governs a different decision.
    if (turn?.rateLimit?.status === "rejected") {
      throw new LimitReachedError({
        resetsAtMs: turn.rateLimit.resetsAtMs,
        rateLimitType: turn.rateLimit.window,
      });
    }
    // issue #1088: a sustained provider outage carries its provider-aware message into the
    // recovery_wait park; a positively-empty exhaustion uses the default message.
    throw new TransientRecoveryError(
      lastProviderErr
        ? `provider transient error persisted after bounded in-process retries: ${lastProviderErr.message}`
        : lastEventFree
          ? "the model stream ended without any events after bounded in-process retries"
          : undefined,
      // lastProviderErr is cleared by any attempt that returned (even positively empty), so it
      // is set here only when the FINAL attempt threw the provider error.
      { providerOrigin: lastProviderErr !== undefined, sessionId: resumeId },
    );
  }

  /**
   * PRD #1809 D4: the quiet-point probe the cache cap trims behind. Resolves true while any process
   * of this run is alive, by two checks, both of which must come back empty:
   *  - the CLI process groups: each CLI this run spawned leads its own group (spawnDetached); a
   *    group with members (or whose presence cannot be determined, fail closed) is alive. A group
   *    confirmed gone (ESRCH) is pruned from the reap set, so a recycled pid is never signalled;
   *  - the ATTRIBUTED processes (run-procs.ts): the pinned CLI spawns every Bash command detached,
   *    in a new session and process group, so a backgrounded `go test ./... &` is in none of the
   *    CLI's groups. It still carries `HOME=<this run's HOME>` (or a working directory inside the
   *    run's trees), and the scan finds it. A scan that is incomplete (a budget ran out, a uid it
   *    could not read, a helper that failed) is unknown, and unknown is alive.
   * Polls up to {@link quietSettleMs} for both to empty, since the previous turn's CLI and its
   * children may still be exiting. Only meaningful between turns, which is the only place the
   * implement loop calls it.
   */
  private async runProcessAlive(): Promise<boolean> {
    const started = Date.now();
    for (;;) {
      let alive = false;
      // Deleting the current entry while iterating a Set is safe: iteration continues with the next.
      for (const pid of this.spawnedPids) {
        const present = this.cliGroupPresent(pid);
        if (present === false) {
          this.spawnedPids.delete(pid);
          this.deadCliPids.delete(pid);
          continue;
        }
        alive = true;
        break;
      }
      if (!alive) {
        const scan = await this.runProcesses
          .scan(this.homeDir, this.runWorktree, [...this.spawnedPids])
          .catch((): RunProcessScan => ({ pids: [], complete: false }));
        alive = !scan.complete || scan.pids.length > 0;
      }
      if (!alive) return false;
      if (Date.now() - started >= this.quietSettleMs) return true;
      await sleep(QUIET_POLL_MS);
    }
  }

  /**
   * PRD #4416: evidence only, never a reap or a refusal. spawnDetached prepares the CLI's config
   * directory at each CLI start; under the uid split a live runner process cannot change it, so
   * nothing is scanned or logged there. With one uid a process of this run that is still alive (the
   * HOME-attributed scan, one pass, no settle poll) can alter it between that preparation and the
   * CLI's startup read. Logs the count (or an incomplete scan), nothing else. RunProcessOps.scan
   * takes no budget option, so this scan runs under the scan's own default budget.
   */
  private async warnLiveWritersAtConfigReset(): Promise<void> {
    if (uidSplitActive()) return;
    // Advisory only: nothing here may fail the run or skip the reset that follows. A scan that
    // throws or returns a malformed result (no `pids` array) is reported as incomplete, and any
    // error while logging is swallowed.
    try {
      let raw: RunProcessScan | undefined;
      try {
        raw = await this.runProcesses.scan(this.homeDir, this.runWorktree, [...this.spawnedPids]);
      } catch {
        raw = { pids: [], complete: false };
      }
      const pids = Array.isArray(raw?.pids) ? raw.pids : [];
      const complete = raw?.complete === true && Array.isArray(raw?.pids);
      if (complete && pids.length === 0) return;
      const what = complete
        ? `${pids.length} run processes are alive at this turn boundary`
        : `the process scan was incomplete (${pids.length} run processes seen) at this turn boundary`;
      this.log.warn(`${what}; a live process of the run can alter the Claude config directory before the CLI reads it (single uid)`, {
        count: pids.length,
        scanComplete: complete,
      });
    } catch {
      /* advisory: never fails the turn */
    }
  }

  /**
   * issue #1656: SIGKILL a dead CLI's process group (group only; the signal's result is not
   * trusted, since "already gone" and "failed" look alike) and poll, briefly and bounded, until
   * the group is confirmed empty. SIGKILL delivery is asynchronous, hence the poll. The wait is
   * debited from the wall like the empty-turn backoff, and stops early on a trip (the caller
   * checks tripReason). @returns true only when confirmed gone.
   */
  private async reapDeadCliGroup(state: RunDrive, pgid: number): Promise<boolean> {
    // Started before the kill: the group kill is synchronous and, under the split, a spawnSync
    // of setpriv. Include it in the elapsed time for charged turns.
    const started = Date.now();
    try {
      this.killCliGroup(pgid);
      for (;;) {
        // A trip (cancel, pause) landing mid-poll, or the wall budget running out during it,
        // ends it; the caller throws the trip / wall outcome.
        if (state.tripReason || (!state.wallExempt && state.wallRemainingMs - (Date.now() - started) <= 0)) return false;
        const present = this.cliGroupPresent(pgid);
        if (present === false) return true;
        if (present === undefined) return false;
        if (Date.now() - started >= CLI_GROUP_REAP_CONFIRM_MS) return false;
        await sleep(CLI_GROUP_REAP_POLL_MS);
      }
    } finally {
      if (!state.wallExempt) state.wallRemainingMs -= Date.now() - started;
    }
  }

  /**
   * Issue #1197 (D-RC2b): sleep in short slices to observe cancellation promptly.
   * For charged turns, debit each slice and stop waiting when the wall is spent so
   * the next turn's armWall can trip REASON_WALL.
   */
  private async emptyTurnBackoff(state: RunDrive, totalMs: number): Promise<void> {
    let remaining = totalMs;
    while (remaining > 0) {
      // A real cancel/idle/wall trip observed within a slice WINS — throw it, never
      // keep backing off. (Idle/wall are disarmed between turns, so realistically only
      // a cancel lands here, but the check is total by construction.)
      if (state.tripReason) throw this.tripError(state);
      // Budget already exhausted → stop sleeping and let the NEXT driveTurn's armWall
      // trip REASON_WALL. Never convert budget exhaustion into recovery.
      if (!state.wallExempt && state.wallRemainingMs <= 0) return;
      const slice = Math.min(EMPTY_TURN_BACKOFF_SLICE_MS, remaining);
      const before = Date.now();
      await this.emptyTurnSleep(slice);
      // Catch a cancel that landed mid-sleep promptly, before debiting/looping.
      if (state.tripReason) throw this.tripError(state);
      // Debit the ACTUAL elapsed time (mirrors disarmWall) so the subsequent turn's
      // armWall sees the true remaining budget; the wall is disarmed between turns, so
      // this backoff is the only place the between-turns wait is charged.
      if (!state.wallExempt) state.wallRemainingMs -= Date.now() - before;
      remaining -= slice;
    }
    if (state.tripReason) throw this.tripError(state);
  }

  /**
   * PRD #1190 M2: honour an owner-requested pause at a loop boundary. Emits the `steer_ack`
   * that acknowledges the pause directive (mirroring the scope cap's steer_ack) and delegates
   * the actual park to the runner's ctx.parkForPause — which publishes a checkpoint FIRST and
   * reports `paused` only if it lands (Decision 8). Returns whether the run PARKED: true ⇒ the
   * caller latches pausedAt and breaks; false ⇒ the caller CONTINUES the run (a failed publish,
   * or an executor with no parkForPause wired — the stub/tests, where a pause is inert).
   */
  private async routeSummaryHold(ctx: RunContext, reason: string, attempted: boolean, options?: Parameters<NonNullable<RunContext["enterCompletionHold"]>>[1]): Promise<boolean> {
    if (attempted && ctx.enterCompletionHold) await this.closeAndSettlePlanSummary();
    const held = await routeCompletionHold(ctx, reason, attempted, options);
    if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
    return held;
  }

  private async requestPause(
    ctx: RunContext,
    at: { completedCount: number; total?: number },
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
    if (ctx.parkForPause) await this.closeAndSettlePlanSummary();
    return (await ctx.parkForPause?.(at)) ?? false;
  }

  /**
   * PRD #1497 M2: request the CAPTURE-FIRST wall park (D4). Emits the steer_ack that acknowledges
   * the wall-clock limit (mirroring requestPause's steer_ack) and delegates the actual park to the
   * runner's ctx.parkForWall — which reaps, captures a verified restore point via the SHARED
   * captureHoldContext, reports the wall_park transition, and returns the outcome. Returns the seam's
   * WallParkOutcome, or undefined when no seam is wired (the stub/test executors) so the caller can
   * fall back to the legacy behaviour instead of treating an inert seam as a park.
   */
  private async parkForWall(
    ctx: RunContext,
    at: Parameters<NonNullable<RunContext["parkForWall"]>>[0],
  ): Promise<WallParkOutcome | undefined> {
    ctx.emit({
      kind: "steer_ack",
      agent: "worker",
      payload: {
        text:
          at.total !== undefined
            ? `reached the time limit after ${at.completedCount}/${at.total} milestone(s); parking the run`
            : "reached the time limit; parking the run",
        directive: "pause",
        completed: at.completedCount,
        ...(at.total !== undefined ? { total: at.total } : {}),
      },
    });
    if (ctx.parkForWall) await this.closeAndSettlePlanSummary();
    return ctx.parkForWall ? await ctx.parkForWall(at) : undefined;
  }

  /** The error a tripped turn throws (PRD #1190 M2). A `now` pause trip (REASON_PAUSE_NOW)
   *  throws a PauseNowSignal, which the implement loop's turn catch takes to the pause-park
   *  path; every other trip reason throws its static Error(reason) exactly as before. Keeps the
   *  REASON_PAUSE_NOW sentinel from ever surfacing as a `failed` report's text. */
  private tripError(state: RunDrive): Error {
    // Issue #2471: a memory-authority trip throws the exact error it carries (the runner's own
    // stop must reach its retained-custody arm unchanged), never a rebuilt one.
    if (state.tripError) return state.tripError;
    if (state.tripReason === REASON_PAUSE_NOW) return new PauseNowSignal();
    // PRD #1247 M5b: a credential-switch trip throws a CredentialSwitchSignal, which the implement
    // loop's turn catch propagates (it is neither a PauseNowSignal nor a WALL/IDLE trip) to the
    // runner's release state machine — keeping REASON_CREDENTIAL_SWITCH from ever surfacing as a
    // `failed` report's text.
    if (state.tripReason === REASON_CREDENTIAL_SWITCH) return new CredentialSwitchSignal();
    return new Error(state.tripReason ?? REASON_CANCELLED);
  }

  /**
   * issue #1888: the init frame reported plugin load errors. The only plugin the worker passes is
   * the run's skills plugin, so a run that SELECTED skills trips fail-closed with
   * REASON_SKILLS_PLUGIN_LOAD_FAILED before it works without them; a run with no skills posts one
   * status line per worker attempt and continues. The detail is redacted before it is bounded
   * (describePluginErrors) and is the only untrusted text that reaches the reason or status line.
   */
  private onPluginLoadErrors(
    ctx: RunContext,
    state: RunDrive,
    errors: readonly PluginLoadError[],
  ): void {
    const desc = describePluginErrors(errors, ctx.redactText ?? ((s) => s));
    if (state.skillsSelected) {
      this.trip(
        state,
        `${REASON_SKILLS_PLUGIN_LOAD_FAILED}: the run's skills plugin failed to load (${desc}); stopped before working without its selected skills`,
      );
      return;
    }
    if (state.pluginWarned) return;
    state.pluginWarned = true;
    ctx.emit({
      kind: "status",
      agent: "worker",
      payload: { text: `skills plugin failed to load (${desc}); continuing without it` },
    });
  }

  private throwIfTerminal(ctx: RunContext): void {
    if (ctx.terminalLifecycleSignal?.aborted || ctx.claimFenced?.()) throw new Error(REASON_CANCELLED);
  }

  /**
   * Issue #4313: the secret-remediation gate was stopped before it reached a decision. Route the control
   * that stopped it with the same order as every other post-await check (terminal fence, sticky cancel,
   * disk stop); a stop no control explains is a cancel. Never returns, and never finalizes.
   */
  private routeSecretRemediationStop(ctx: RunContext): never {
    this.throwIfTerminal(ctx);
    if (ctx.cancelRequested?.()) throw new Error(REASON_CANCELLED);
    throwIfDiskStop(ctx);
    throw new Error(REASON_CANCELLED);
  }

  /**
   * Issue #2471: stop the current turn with `error` as the error it throws (the guarded command
   * lane's typed carrier). It overrides only an earlier wall or idle trip; any other earlier
   * trip (a pause, a credential switch, a cancel) keeps first-wins, so the owner's park proceeds
   * as today, and the stop then surfaces at the next turn-start capture (memory has ended); for a lane failure, at the
   * next turn-end join or the implement-loop catch.
   * A carrier already set is never replaced.
   */
  private tripCarrier(state: RunDrive, error: Error): void {
    if (state.tripError) return;
    const prior = state.tripReason;
    if (prior !== undefined && prior !== REASON_WALL && prior !== REASON_IDLE) return;
    state.tripError = error;
    state.tripReason = REASON_MEMORY_AUTHORITY_LOST;
    this.log.warn("run memory-guard trip, aborting SDK", { reason: REASON_MEMORY_AUTHORITY_LOST });
    // Kill the CLI only while a turn is live: between turns currentChild holds the previous
    // turn's exited pid, which the kernel may have recycled (issue #1656).
    const live = state.currentAbort !== undefined;
    state.currentAbort?.abort();
    if (live) this.kill(state.currentChild.pid);
  }

  /** Clear a handled trip so the aborted turn restarts. A memory-authority carrier is never
   *  cleared: it is rethrown, so no clear-and-continue site can swallow the runner's stop. */
  private clearTrip(state: RunDrive): void {
    if (state.tripError) throw state.tripError;
    state.tripReason = undefined;
  }

  /** Record a first-wins watchdog/cancel trip and stop the current turn. */
  private trip(state: RunDrive, reason: string): void {
    if (state.tripReason) return; // first trip wins
    state.tripReason = reason;
    this.log.warn("run watchdog/cancel tripped, aborting SDK", { reason });
    // abort() is the primary, asserted stop (SDK: stdin EOF → grace → signal);
    // the group kill is best-effort defense for orphaned children.
    state.currentAbort?.abort();
    this.kill(state.currentChild.pid);
  }

  /** Arm the wall-clock budget for the active turn (paused across the gate). */
  private armWall(state: RunDrive): void {
    if (state.wallExempt || state.wallTimer) return;
    if (state.wallRemainingMs <= 0) {
      this.trip(state, REASON_WALL);
      return;
    }
    state.wallArmedAt = Date.now();
    state.wallTimer = chunkedTimeout(
      () => this.trip(state, REASON_WALL),
      state.wallRemainingMs,
      { now: this.timeoutNow, unref: true },
    );
  }

  /** Pause the wall budget, debiting the elapsed active time. */
  private disarmWall(state: RunDrive): void {
    if (!state.wallTimer) return;
    state.wallTimer.cancel();
    state.wallTimer = undefined;
    if (state.wallArmedAt !== undefined) {
      state.wallRemainingMs -= Date.now() - state.wallArmedAt;
      state.wallArmedAt = undefined;
    }
  }
}

/** Throw a stored failure from a place a bare `throw` would trip the unsafe-finally lint. */
function rethrow(error: unknown): never {
  throw error;
}

/** Convert an optional seconds value (any number tolerated) to ms. */
function seconds(value: number | undefined, fallback: number): number {
  const s = typeof value === "number" && value > 0 ? value : fallback;
  return Math.round(s * 1000);
}

/** A plain ref'd sleep (the backoff must actually resolve, unlike the unref'd
 *  watchdog timers). */
function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => {
    setTimeout(resolve, ms);
  });
}

/**
 * issue #1197 (D-RC2b): a turn is POSITIVELY empty iff it produced NO plan, NO
 * questions, is NOT done, the SDK POSITIVELY reported ZERO turns, AND no model activity
 * was folded. A turn carrying a plan, tool result, questions, done, or any activity is
 * NOT empty. Crucially, MISSING metrics (`numTurns === undefined`) is NOT empty either —
 * a turn that ran but reported no count still flows to the existing REASON_NO_PLAN
 * control, never into recovery (requirement 5). Only a positively-empty result is
 * eligible for the bounded in-process retry / recovery park.
 */
function isPositivelyEmpty(turn: TurnResult): boolean {
  return (
    turn.plan === undefined &&
    !turn.questions?.length &&
    !turn.done &&
    turn.numTurns === 0 &&
    !turn.sawModelActivity
  );
}

/** A positive integer override, else the fallback. */
function positive(value: number | undefined, fallback: number): number {
  return typeof value === "number" && value > 0 ? Math.floor(value) : fallback;
}

/**
 * PRD #41: the worker-side plan-revision cap from the claim config. The server sends
 * `plan_max_revisions` in the claim config (workersvc claim.go) and ALSO enforces it
 * at submit time (rejects the 4th revise), so this worker counter is a belt-and-
 * suspenders guard. An explicit 0 (operator DISABLING revisions) is respected as 0 —
 * only an absent/undefined or negative/garbage value falls back to DEFAULT_MAX_REVISIONS,
 * so the worker counter mirrors operator intent (the server gates first, so this is
 * harmless today, but must not silently re-enable revisions a config disabled).
 */
function planMaxRevisionsOf(config: ClaimConfig | null | undefined): number {
  const v = config?.plan_max_revisions;
  if (typeof v === "number" && Number.isFinite(v) && v >= 0)
    return Math.floor(v);
  return DEFAULT_MAX_REVISIONS;
}

/**
 * PRD #209 (M2 validation): whether to embed the seeded plan BODY in the FIRST implement
 * prompt. True only for a session-less seeded pre-approved run — the row-2 cold start, and
 * a requeued seeded run whose transcript was dropped — which has no planning turn and no
 * resumable session carrying the plan. A seeded RESUME already has the plan in its session,
 * and a non-preApproved run never gets here.
 *
 * The `seeded` term is DEFENSE IN DEPTH and today REDUNDANT: `preApproved` already implies
 * `(session || seeded || reviewedResume)`, so `preApproved && !session` implies
 * `(seeded || reviewedResume)`. It is kept — and this predicate is EXTRACTED from run() —
 * precisely so the currently-unreachable `{preApproved, !seeded, !reviewedResume, !session}`
 * combination is testable independently of how `preApproved` is derived. No executor-driven
 * test can observe the terms' removal (that state cannot occur through the real
 * `preApproved`); a direct unit test on this function can, so if a future change ever
 * decoupled `preApproved` from `(session || seeded || reviewedResume)` the guard that
 * refuses to hand an UNREVIEWED non-seeded run an authoritative <plan> block stays pinned.
 *
 * PRD #759 M4 adds `reviewedResume`: a dropped-session cross-worker resume of a
 * provably-reviewed approved run (row-3 narrowing) likewise has no session carrying the
 * plan, so its plan BODY must ride the first implement prompt too — without this the model
 * silently falls back to the issue (the #209 M2 gap, FLAG C). The `!hasSession` guard is
 * UNCHANGED: a seeded/reviewed RESUME that still has a session already has the plan in it.
 * `reviewedResume` is optional (absent ⇒ false) so existing callers are byte-identical.
 *
 * Issue #3178 adds `gateApprovedWithoutSession`: the plan gate approved a (re-presented)
 * plan while no session exists to carry it (the SDK session was dropped), so the fresh first
 * implement session needs the body too. It is independent of `preApproved` (the gate ran) and
 * keeps the `!hasSession` guard; absent ⇒ false, so the existing truth table is unchanged.
 */
export function embedSeededPlan(args: {
  preApproved: boolean;
  seeded: boolean;
  hasSession: boolean;
  reviewedResume?: boolean;
  gateApprovedWithoutSession?: boolean;
}): boolean {
  return (
    (args.preApproved &&
      (args.seeded || args.reviewedResume === true) &&
      !args.hasSession) ||
    (args.gateApprovedWithoutSession === true && !args.hasSession)
  );
}
