import type { CodexAdviceHarnessFactory } from "./codex/codex-executor.js";
import { execFile } from "node:child_process";
import type { InterruptedCalls, InterruptedSnapshot } from "./interrupted-calls.js";
import type { PhaseSettings, PhaseSwitchCause } from "./phase-switch-unverified.js";
import { promisify } from "node:util";
import fs from "node:fs/promises";
import { watch } from "node:fs";
import path from "node:path";
import type { Logger } from "./log.js";
import type { SecretSet } from "./redact.js";
import type { CapturedMemoryContext } from "./codex/broker.js";
import type { ExecutorSealResult, ExecutorTerminalSeal } from "./codex/executor-lifetime.js";
import type { UsageSink } from "./usage-recorder.js";
import type { RunCacheDropResult } from "./run-caches.js";
import type { BoundarySink, CodexExecutionSafety, CredentialFreeCaptureContext, HarnessError } from "./harness.js";
import type {
  AgentSelection,
  AgentSource,
  AgentTemplate,
  AskUserQuestion,
  ClaimConfig,
  ClaimPipeline,
  ClaimSkill,
  ClaimSkillDrop,
  CodexOperationIdentity,
  FixVerdict,
  IssueCommentsSnapshot,
  IterationBudget,
  MemoryEntry,
  MessageKind,
  Milestone,
  MilestoneProgress,
  Proposal,
  ReviewCommentsSnapshot,
  RunKind,
  ClaimProviderBinding,
  ClaimRunEnvVar,
} from "./protocol.js";
import type { AnswerVerdict, PauseMode, PlanVerdict } from "./steering.js";
import { normalizeVerifiedSha, type PrSummaryClaim } from "./signals.js";
import type { Delta } from "./summary-runner.js";
import { buildRepoInstructionsContext, type PriorWork } from "./prompt.js";
import { prepareSkillPlugin, resolveSkillCaps } from "./skills-run.js";
import { readRepoInstructions } from "./repo-instructions.js";
import { LimitReachedError } from "./limit.js";
import { TrustedExecutionRefusal } from "./trusted-execution-refusal.js";
import { provisionRunTools, removeProvisionDir } from "./provision-run.js";
import type { provisionTools } from "./provision.js";
import { AGENT_GIT_IDENTITY, gitEnv, runnerGitSpawnEnv } from "./git.js";
import type { RunProcessReap } from "./run-procs.js";
import { runnerCommand, runnerPath, runnerTmpdir } from "./runner-uid.js";
import type { SdkAttemptEnv } from "./sdk-env.js";
import { unmarkedSpawnEnv, type RecordedRoot } from "./worker-spawn-mark.js";

const execFileAsync = promisify(execFile);

/** A single exact-marker fixture wait, bounded to 180 seconds and the original abort signal. */
export async function waitForStubOutboxCut(
  runId: string,
  signal: AbortSignal | undefined,
  ready: () => void,
): Promise<void> {
  if (!/^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i.test(runId))
    throw new Error("invalid stub outbox barrier run id");
  const name = `cdr-outbox-cut-${runId}`;
  const file = path.join("/tmp", name);
  try {
    signal?.throwIfAborted();
    await new Promise<void>((resolve, reject) => {
      let done = false;
      let watcher: ReturnType<typeof watch> | undefined;
      let timer: ReturnType<typeof setTimeout> | undefined;
      const finish = (failed: boolean, error?: unknown) => {
        if (done) return;
        done = true;
        watcher?.close();
        clearTimeout(timer);
        signal?.removeEventListener("abort", abort);
        if (failed) reject(error); else resolve();
      };
      const abort = () => finish(true, signal?.reason ?? new Error("stub outbox barrier aborted"));
      const check = () => {
        if (done) return;
        void fs.access(file).then(() => finish(false), error => {
          if ((error as NodeJS.ErrnoException).code !== "ENOENT") finish(true, error);
        });
      };
      try {
        watcher = watch("/tmp", (_event, changed) => { if (changed === name) check(); });
        watcher.on("error", error => finish(true, error));
        timer = setTimeout(() => finish(true, new Error("stub outbox cut barrier timeout")), 180_000);
        signal?.addEventListener("abort", abort, { once: true });
        if (signal?.aborted) { abort(); return; }
        check();
        ready();
      } catch (error) { finish(true, error); }
    });
    signal?.throwIfAborted();
  } finally {
    // Marker removal is best-effort and must not replace the original abort/failure.
    await fs.unlink(file).catch(() => undefined);
  }
}

/**
 * The resolution of an interactive-task follow-up park (PRD #517 M3). Returned by
 * `RunContext.awaitFollowUp`. Discriminated so the loop can tell "keep going with a new
 * follow-up" apart from every way a park can END:
 *   - `followup` — the next user turn arrived; `body` is its text and `id` its input id (issue
 *     #1800), folded into the next implement turn exactly as a mid-run follow-up is and reported
 *     included (`RunContext.followUpIncluded`) once that turn reaches the model.
 *   - `ended` — the park is over. The disposition DEPENDS on `reason` — it is not one exit:
 *       `idle`      — no follow-up arrived within the park's idle bound (M3); the run
 *                     finalizes NORMALLY (reports `completed`, pushes its branch, opens an MR
 *                     on `open_mr`), exactly as a non-interactive done;
 *       `stopped`   — an explicit `stop` input ended the interactive run (SEAM: M4 wires
 *                     the `stop` input kind + serviceFollowUp precedence; M3 never produces
 *                     it). Reserved for a GRACEFUL stop (stop_kind='stopped'); for now it
 *                     shares the idle normal-finalize;
 *       `cancelled` — the run was cancelled (the existing steering cancel signal). This does
 *                     NOT finalize as `completed`: the executor throws the cancel signal so
 *                     the run reaches its terminal CANCEL path (reports `failed`; the server
 *                     routes the stamped stop_kind='cancelled' to CancelRunByWorker). A parked
 *                     cancel finalized as `completed` would wrongly push + open an MR.
 */
export type FollowUpOutcome =
  | { kind: "followup"; id: number; body: string }
  | { kind: "ended"; reason: "idle" | "stopped" | "cancelled" };

/** A message the executor emits to the run stream (seq assigned downstream). */
export interface EmittedMessage {
  kind: MessageKind;
  agent?: string;
  /** The subagent INVOCATION id (SDK `parent_tool_use_id`) and the task it was
   *  given (SDK `task_description`), PRD #99. Both are pure per-frame fields —
   *  no correlation state — and absent when the frame carries neither field.
   *  "Absent" tracks the SDK fields, not the role name: an agent NAMED lead in a
   *  repo roster is a real subagent and does carry an instance id. */
  agentInstance?: string;
  agentLabel?: string;
  payload: Record<string, unknown>;
  /** Issue #4201: the credential epoch this frame belongs to. Copied to the wire only when > 0
   *  (the base epoch is the absent field), so an older api never receives it. */
  credentialEpochOrdinal?: number;
  /** Issue #4842: worker-internal, never on the wire and never journaled to the outbox. Marks a frame
   *  whose delivery failure must not trip the MessageBatcher's breaker or change a run's verdict.
   *  Worker-internal; intended to be set only by the cross-check runner for usage checkpoints; absent
   *  for every other frame. */
  optional?: true;
}

/** Issue #4201: where an executor reached the in-place credential switch hook from. */
export type InPlaceSwitchSite =
  | "gate_resumed" | "plan_turn" | "plan_gate" | "plan_gate_exhausted" | "plan_source"
  | "plan_gate_revision" | "implement_ready" | "question_reentry" | "ask_user"
  | "follow_up" | "implement_turn" | "retained" | "escaped";

/**
 * PRD #1497 M2: the outcome of a capture-first wall park ({@link RunContext.parkForWall}). See that
 * seam's doc for the full contract. "parked"/"undeliverable" both END the flight keeping clone +
 * HOME (never a terminal report); "refused" continues the run (the owner extended); "cancelled"
 * ends it as a cancel.
 */
export type WallParkOutcome = "parked" | "undeliverable" | "refused" | "cancelled";

/** Both outcomes end the exhausted flight without finalization; retained-stop keeps its work. */
export type IterationParkOutcome = "parked" | "retained-stop";

/**
 * Issue #1600: the run's budget as the server reported it on a REFUSED wall park's 409 body
 * ({@link RunContext.takeWallParkRefresh}). `totalSeconds` is the served three-term total wall and
 * `usedSeconds` the server's active time so far; either may be absent (an older server).
 */
export interface WallParkRefresh {
  completionAttempts?: number;
  totalSeconds?: number;
  usedSeconds?: number;
}

/** Issue #1932: what `RunContext.secretRemediationGate` tells the executor to do at the done point. */
export type SecretRemediationDecision =
  | { action: "proceed" }
  | { action: "remediate"; followUp: string }
  | { action: "fail" };

/**
 * Issue #4313: thrown by `RunContext.secretRemediationGate` when a cancel, claim fence, terminal
 * lifecycle fence, graceful worker shutdown or disk stop stopped the gate before it reached a decision.
 * It is not a decision: none is returned, no attempt is spent and nothing is emitted. State the gate already
 * wrote before the stop (restriction and scan records, in-memory known/everKnown/withholdPaths) and any
 * negative knowledge it records on stopping (a latched trusted finding set) remain. The executor
 * routes the control that caused it (terminal, cancel, disk park, or a cancel when none is visible).
 */
export class SecretRemediationStoppedError extends Error {
  constructor() {
    super("secret remediation gate stopped before a decision");
    this.name = "SecretRemediationStoppedError";
  }
}

/** Marks only the exhausted revision's owner-event wait, excluding recovery work. */
export type PlanRevisionOwnerWaitObserver = (waiting: boolean) => void;

/** Silent recovery spent its wall before owner waiting; the executor owns wall routing. */
export type PlanRevisionRetryOutcome = "wall" | void;

/**
 * Everything an executor needs to work one run.
 *
 * The fields below `emit` are consumed only by the SDK executor (M3); the M2
 * stub ignores them, so they are optional and the interface stays backward
 * compatible. The runner populates them from the claim.
 */
export interface RunContext {
  /** Eval only. Wait within the current claim, then retry the same provider turn. */
  waitForEvalLimit?: (error: LimitReachedError) => Promise<void>;
  semanticPlanning?: import("./semantic-plan.js").SemanticPlanning;
  /** Called after harness-specific home preparation, before any model invocation. */
  prepareCIEvidence?: () => Promise<import("./ci-evidence.js").PreparedCIEvidence>;
  ciEvidence?: import("./ci-evidence.js").PreparedCIEvidence;
  runId: string;
  /** issue #3644: the per-attempt directory key (`<runId>` or `<runId>.g<N>`) the run's provision dir is named by. Absent = the
   *  run id (today's exact path). */
  dirKey?: string;
  /** Current server claim fence; required to consume a checked plan approval. */
  claimGeneration?: number;
  /** Issue #3870, Claude run flight only (the runner sets it; Codex never does): the managed Go
   *  work dir `<runHome>/.uzi-go-work/g<gen>`. It becomes GOTMPDIR for the lead CLI and the
   *  pre-plan JS-deps install, and is inherited by Bash, subagents and the guarded command lane.
   *  Absent when the runner could not prepare one (launch proceeds without GOTMPDIR). */
  managedGoWorkDir?: string;
  /** Issue #4420, Claude run flight only (the runner sets it; Codex never does): the run-owned
   *  scratch leaf `<scratch root>/run-<runId>`. It becomes TMPDIR for the lead CLI, the provisioning
   *  subprocess and the pre-plan JS-deps install, and is inherited by Bash and subagents. Absent when
   *  the runner could not prepare one (launch proceeds with the shared runner TMPDIR). */
  runTmpdir?: string;
  /** PRD #3244: the claim's single lead-config reporter, constructed by the runner only. Executors
   *  call `enterPhase` before a lead turn; absent for stub/test executors and non-lead lanes. */
  leadConfig?: import("./lead-config-report.js").LeadConfigReporter;
  /** Issue #5115: the run's ONE provider-effort notice sink (the runner's flight owns it), shared by the lead
   *  phases, the subagents, the intent/plan summaries, the Now pass and the PR-description pass so a model is
   *  told once per claim (a resumed run, which gets a new claim, announces again). Absent for stub/test
   *  executors, which fall back to a sink of their own. */
  providerEffortNotice?: (notice: import("./provider-binding.js").ProviderEffortNotice | undefined) => void;
  /** Issue #3251: the claim's single Codex catalog default reporter, built by the runner only when
   *  the claim carries a well-formed `codex_catalog_context`. Absent otherwise. */
  codexCatalogReport?: import("./codex/catalog-report.js").CodexCatalogReporter;
  /** Negotiated before execution/capture; remains binding if registration features shrink. */
  codexIdleStallRecovery?: boolean;
  /** Policy-held (preserve-only) claim: every root lead turn may continue its saved session but must
   *  never start or fall back to a fresh conversation (carried to RunTurnRequest.preserveConversation).
   *  Absent means false, the unconstrained behaviour. */
  preserveConversation?: boolean;
  /** One-claim Fresh allowance of a policy-held claim, shared by reference by every root lead request of the
   *  claim. `remaining` is decremented to 0 BEFORE the single thread/start it permits. Absent means no fresh
   *  conversation is allowed. */
  policyFreshAllowance?: { remaining: number };
  /** Claim support assertion; absent means false. The runner separately gates root and phase. */
  parkRunSupported?: boolean;
  /** Request a park and await its authoritative outcome or a racing owner answer. */
  requestParkRun?(pausedAt: { completedCount: number; total?: number }): Promise<
    { kind: "paused" } | { kind: "answer"; answers: string[] } | { kind: "cancel" }
  >;
  /** Issue #2686: true once this run's claim is fenced (lost), so accounting-only side messages
   *  (summary_usage) are suppressed. Absent = never fenced (stub/test executors). */
  claimFenced?(): boolean;
  /** Fresh operation admission for root/child/advice at the lazy provider send boundary.
   * Returns the repeatable local source guard; no recovery grant is consumed.
   */
  codexRootAdmissionActive?(): boolean;
  prepareCodexRootDispatch?(signal: AbortSignal, check: () => void, kind?: CodexOperationIdentity["kind"]): Promise<() => boolean | void>;
  /** Run kind (PRD #6). "issue" (default when absent) works issueIid's card;
   *  "ci_fix" diagnoses + fixes `pipeline`. */
  kind?: RunKind;
  /** The worked issue for an issue run; null for a ci_fix run (no issue). */
  issueIid: number | null;
  /** PRD 4173: the linked issue's key (ClaimResponse.issue_key); absent on an unlinked run. */
  issueKey?: string;
  issueTitle: string;
  issueDescription: string;
  /** PRD #381: the bounded, bot/system-filtered snapshot of the issue's human
   *  comments, snapshotted at run creation next to `issueDescription`. UNTRUSTED,
   *  multi-author text; the SDK executor threads it to buildPlanPrompt, which renders
   *  it under a per-prompt nonce fence. Absent/null ⇒ nothing is rendered (comment-less
   *  issue, non-issue kind, or unknown bot id). */
  issueComments?: IssueCommentsSnapshot | null;
  /** PRD #700 M4: the mr_rework run's bounded, bot-self-filtered snapshot of the MR's
   *  review comments, snapshotted at run creation. UNTRUSTED, multi-author text; the SDK
   *  executor threads it to buildPlanPrompt, which renders it under a per-prompt nonce
   *  fence. Absent/null ⇒ nothing is rendered (every non-mr_rework kind, or unknown bot
   *  id). Mirrors issueComments. */
  reviewComments?: ReviewCommentsSnapshot | null;
  /** The failed-pipeline snapshot for a ci_fix run (PRD #6): what the agent
   *  diagnoses + fixes. Present only for kind="ci_fix". Log tails are UNTRUSTED. */
  pipeline?: ClaimPipeline | null;
  /** Checked-out worktree the executor edits and commits in (local only). */
  worktreePath: string;
  /** issue #1783 (R2): this execution attempt's marker, which the SDK executor emits into
   *  the agent CLI's env (buildSdkEnv) so the run-quiescence reaper can attribute every
   *  process the agent starts. Absent ⇒ no marker (the stub and Codex executors ignore it). */
  runAttempt?: SdkAttemptEnv;
  branch: string;
  /** The commit `branch` was cut from in the runner clone (git.ts `RunnerClone.baseCommit`).
   *  The executor states it in the lead's prompts so the lead does not have to infer the
   *  branch's parent from the clone's default branch — which is a FROZEN MIRROR taken when
   *  the worker first cloned the repo, and so may sit at, behind, or ahead of this commit.
   *  Optional: the M2 stub executor ignores it, like every field below `emit`. */
  baseCommit?: string;
  /** The default branch's tip (git.ts `RunnerClone.defaultBranchCommit`). Carried
   *  alongside `baseCommit` because on a RESUME the two differ and name different diffs;
   *  the prompt is wrong on exactly the prior-work runs if it only ever sees one. */
  defaultBranchCommit?: string;
  /** PRD #1416 M1: the branch's published forge tip P at claim (runner.ts `RunFlight.publishedTip`,
   *  fact 2). Set only on a run whose branch already existed on the forge at clone (task,
   *  mr_rework, self_improve, ci_fix on an existing branch, every resume of a pushed branch).
   *  Threaded to the plan/implement builders so they name P with the fast-forward-only rule.
   *  Optional; absent (a fresh issue branch) ⇒ no note. See prompt.ts `publishedTipNote`. */
  publishedTip?: string;
  /** PRD #501 REC B: this run is auto-approved (autopilot, claim.auto_approve) — no
   *  human in the loop. Threaded to the plan builders so the lead is told up front to
   *  resolve open decisions on best judgment rather than calling `ask_user`. Optional;
   *  absent ⇒ false (the stub executor and older callers ignore it). */
  autoApprove?: boolean;
  /** PRD #517 M3: this is an INTERACTIVE task run (claim.interactive). Only meaningful for
   *  kind="task": when true the implement loop, on a clean `signal_done`, checkpoint-pushes
   *  and PARKS (via `awaitFollowUp`) instead of finalizing, then resumes the same session on
   *  the next follow-up. Absent ⇒ false (the stub/test executors and non-interactive runs
   *  never enter the park). */
  interactive?: boolean;
  /** Append a message to the run's live stream. */
  emit(msg: EmittedMessage): void;
  /** Issue #2014 (ADR-2014): where the Claude run lane records per-message usage, drained by the
   *  run's MessageBatcher at every flush/close. Absent (tests, the stub, Codex) ⇒ nothing recorded
   *  and no usage stamps on the init/result frames. */
  usage?: UsageSink;
  /** Issue #1583: the run's claim-secret TextRedactor, the same secret set the batcher's payload
   *  redactor is built from. The Codex executor applies it to projected tool text BEFORE bounding,
   *  so a claim secret straddling the cut cannot leave an unredacted prefix. Absent ⇒ identity. */
  redactText?: (s: string) => string;
  /** Anthropic subscription OAuth token (CLAUDE_CODE_OAUTH_TOKEN) for the SDK. Empty on a provider run. */
  oauthToken?: string;
  /** PRD #4320 module 5/6: the decoded provider binding of a provider-bound run (exclusive with
   *  `oauthToken`). Every Claude spawn of the run builds its env from it, never from an OAuth token. */
  provider?: ClaimProviderBinding;
  /** PRD #4416 M2: the run's user environment variables (decoded claim `run_env`). The runner sets it
   *  only for a lead-lane run (run-env-lane.ts, the mirror of the api's LeadLane: kinds issue, ci_fix,
   *  prompt, self_improve, mr_rework, task, no review target, not egress-bound) and only the lead
   *  lane's env builders read it. */
  runEnv?: ClaimRunEnvVar[];
  /** The variables of `runEnv` the executor's env builder injects: a variable dropped for its name, a
   *  protected key or a tool-profile collision is absent. The executor sets it once per executor run, after tool
   *  provisioning and before any prompt or env build, from the same pre-fold keys and predicate the builder
   *  folds with (runEnvInjectedSet), and hands the same set to the builder, which folds exactly it. Every prompt that lists the run's variables reads this list, never `runEnv`. */
  injectedRunEnv?: ClaimRunEnvVar[];
  /** Issue #4201: the run's current Anthropic credential, an immutable `{token, ordinal}` snapshot
   *  that an in-place switch advances. Absent on stubs, which keep reading `oauthToken`. */
  credential?: () => Readonly<{ token: string; ordinal: number }>;
  /** PRD #362 M3c: the model the inline run-summary generator runs on, resolved
   *  user-value-wins from users.summary_model over the instance summary_model at
   *  issue-run claim assembly. Absent ⇒ the generator uses the SDK/account default
   *  model. Claude summary hooks read it; Codex intent/plan summaries use fixed model pins. */
  summaryModel?: string;
  /** PRD #362 M3c (Decision 3): the run's INTENT summary is already set, so the
   *  executor skips intent generation on a resume/re-claim rather than re-spending
   *  the owner's token. Absent/false ⇒ generate the intent summary. */
  summaryIntentPresent?: boolean;
  /** PRD #3 templates (lead + subagents) mapped to SDK AgentDefinitions. */
  agents?: AgentTemplate[];
  /** PRD #37: the roster the worker parsed out of the clone's `.claude/agents/`,
   *  with prompt bodies. Detected before the first turn but INERT until a selection
   *  activates it at the gate (M3); the lead always comes from `agents` above, so a
   *  repo file named `lead` is only ever a subagent candidate. Empty when the repo
   *  ships none. */
  repoAgents?: AgentTemplate[];
  /** M4 (PRD #16): the per-run skill union — materialized into a local plugin dir
   *  and enabled via the SDK `skills` list. */
  skills?: ClaimSkill[];
  /** M4 (PRD #16): skills the server dropped at claim assembly (shadowed /
   *  over-limit). The worker owns the gapless seq, so it logs these. */
  skillsDropped?: ClaimSkillDrop[];
  /** M6 (PRD #16): the repo owner opted in to loading skills from the clone's own
   *  skill roots (`.claude/skills` and `.agents/skills`, issue #1205). Only then
   *  does the worker enumerate them (skills only, lowest precedence); default off. */
  repoSkillsEnabled?: boolean;
  /** PRD #246: the repo owner opted in to the lead reading the clone's ROOT CLAUDE.md
   *  as nonce-fenced UNTRUSTED/ADVISORY context (lead-only, `settingSources` untouched);
   *  default off. Only then does the worker read + sanitize + inject it. */
  repoClaudemdEnabled?: boolean;
  /** PRD #90: the run's (user, repo) cross-run memory, fetched at claim time. The
   *  executor composes it into the lead's plan prompt as inert, nonce-fenced,
   *  UNTRUSTED-advisory context. Absent/empty ⇒ no memory block is injected. */
  memory?: MemoryEntry[];
  /** Trusted runner capability, separate from advisory memory. Read once per Codex
   * provider epoch; never include this accessor or its result in model/provider payloads.
   * An explicit accessor returning undefined refuses epoch startup, even when the
   * executor has a static capturedMemory option. */
  capturedMemory?(): CapturedMemoryContext | undefined;
  /** Issue #2471: the run's redaction secrets, present with `capturedMemory`; the guarded Claude
   *  command lane redacts its inline output windows against them. Never sent to the model. */
  guardedCommandSecrets?: readonly string[] | SecretSet;
  /** Issue #2471: register a listener told, with the runner's own stop, when the worker memory
   *  runtime invalidates this flight's memory authority mid-run. Present with `capturedMemory`.
   *  Returns the unsubscribe. Not fired by epoch renewal, non-running reports or preservation. */
  onMemoryAuthorityLost?(listener: (stop: Error) => void): () => void;
  /** Issue #2083: whether the server enabled the private decisions memo for this run (claim-
   *  time read; false on any read failure). Gates the `decisions_memo` signal_done param. */
  decisionsMemoEnabled?: boolean;
  /** Issue #2083: the earlier run's validated decisions memo body, set ONLY on an mr_rework run
   *  whose memo read parsed cleanly. Composed nonce-fenced, UNTRUSTED, into the plan prompt or (when the
   *  conversation has not seen it) the first implement prompt. */
  decisionsMemo?: string;
  /** Issue #297: work already in flight on the same repo at claim time, carried only
   *  on a self_improve run so the picker avoids overlapping a recommendation with an
   *  active run's work. Absent/empty ⇒ no block injected. UNTRUSTED-content advisory
   *  data — rendered nonce-fenced, never as instructions. */
  inflightTargets?: string[];
  /** PRD #686 D11: the "what was proposed" text of the repo's currently-OPEN self-improve
   *  MRs, carried only on a self_improve run so the picker chooses a NON-OVERLAPPING
   *  improvement. Absent/empty ⇒ no block injected. UNTRUSTED-content advisory data —
   *  rendered nonce-fenced, never as instructions. */
  openSelfImproveMRs?: string[];
  /** PRD #686 M4: self_improve-only. When true the run is dogfooding uzi's OWN repo,
   *  so the plan prompt uses the uzi-specific directive and the post-agent checks run
   *  uzi's fixed suite. Absent ⇒ generic (an arbitrary target repo). */
  selfImproveDogfood?: boolean;
  /** Per-run caps (timeouts in SECONDS, iterations); converted at use sites. */
  config?: ClaimConfig | null;
  /** PRD #1064 M1 (Decision 2, resumed runs): the run's FROZEN milestone list as carried
   *  on the claim (`ClaimResponse.milestones`). The implement loop uses the gate's list
   *  on a fresh approval and this claim's list on a pre-approved resume. Transition frames
   *  also fall back to this list for the `<title>` on a re-claimed run. Absent/null ⇒ a
   *  titleless frame (`milestone m2 started`)
   *  rather than a skip. Never load-bearing — a milestone with no title still emits a frame. */
  frozenMilestones?: Milestone[] | null;
  /** SDK session to resume; null/absent for a fresh run. The runner clears this when
   *  the named transcript is not on THIS worker's disk (issue #105) — the SDK resolves
   *  a resume locally, so passing an unresolvable id fails the whole run before the
   *  first turn instead of resuming anything. */
  sessionId?: string | null;
  /** Best-effort positive branch commit count, independent of SDK session survival.
   *  Planning and first implementation prompts consume it. On resumed snapshots,
   *  interruptedSnapshot supersedes the legacy continuation wording even when this
   *  count is absent or zero. */
  priorWork?: PriorWork;
  /** M2 immutable clone provenance; independent of session survival and evidence availability. */
  interruptedSnapshot?: InterruptedSnapshot;
  /** M3 must call immediately before prompt delivery, after any planning wait. May throw lifecycle errors. */
  getInterruptedCalls?(): InterruptedCalls | undefined;
  /** issue #222: this run was picked up again (a resume), so the runner clone was rebuilt
   *  on this claim (wiped and re-seeded; on a Docker-wired worker, issue #1783 M2, seeded at a
   *  fresh attempt path with the predecessor retained out of reach), so any uncaptured
   *  local-only work an earlier attempt left in its tree is not here. The runner uses
   *  the same prior-execution evidence as the reseed notice: the raw claim's session
   *  id or its planning-wall restart flag. Forwarded to the FIRST implement prompt so the
   *  lead is warned before a queued follow-up written against the destroyed tree arrives.
   *  Optional; absent ⇒ false (the stub executor and older callers ignore it). */
  resumed?: boolean;
  /** Docker-wired resumed attempt: pre-pause Docker fixtures may be gone, even without a session. */
  dockerScratchResume?: boolean;
  /** PRD #35 Decision 6b + PRD #209 D4: this run's plan is ALREADY APPROVED, so the
   *  executor skips the Phase-1 planning turn and the gate and goes straight to
   *  implement⇄review with `approvedPlan` below.
   *
   *  Set by the RUNNER, which is the only layer that can tell the eligible cases apart:
   *  the server said plan_approved, AND EITHER a session id survived issue #105's
   *  transcript check (PRD #35 session-preserving resume) OR the run is
   *  `seeded` (PRD #209 row 2 — the user authored the plan at create time and there is no
   *  session, by construction). Without this a park-and-resume re-plans, re-parks the run
   *  at awaiting_approval in front of a human who already approved, and can fail outright
   *  with REASON_NO_PLAN when the resumed session declines to re-emit signal_plan.
   *
   *  A NON-seeded run whose transcript was dropped is set false here and re-plans (D4 row
   *  3); a park BEFORE approval (only reachable if the planning turn itself died on a
   *  limit) likewise leaves this false and resumes into planning exactly as today. */
  planApproved?: boolean;
  /** PRD #1247 M5b (D13): the phase a RESUME claim after a held-state credential switch should
   *  RESTORE, one of "awaiting_approval" / "awaiting_input" / "implementing" (or absent/"" for a
   *  fresh run). Set by the RUNNER from claim.resume_phase. The executor reads only
   *  "awaiting_approval": it re-presents the ALREADY-CAPTURED plan (ctx.approvedPlan / the persisted
   *  plan_md) at the gate WITHOUT running a planning turn — distinct from planApproved, which skips
   *  the gate entirely for an APPROVED plan; here the plan is not yet approved, so a human still
   *  approves it, then implementation proceeds on the newly-chosen token. The other phases need no
   *  new executor code: "implementing" is the existing preApproved skip, "awaiting_input" is driven
   *  by the existing open_question_id re-park, and "awaiting_followup" collapses to "implementing"
   *  server-side. Absent/other ⇒ today's behaviour. */
  resumePhase?: string;
  /** The claim dropped the planning conversation and the runner reported why. */
  planningWallFresh?: boolean;
  /** PRD #209 (D4 row 2): this run's plan was supplied EXTERNALLY by the user at create
   *  time (claim plan_source='seeded'), not produced by a Phase-1 planning turn. Set by
   *  the runner. Two effects: it relaxes the pre-approved skip so it fires with NO SDK
   *  session (a fresh seeded run never had one to lose — unlike the dropped-transcript
   *  case, which must re-plan), and it drives the "plan supplied externally" feed line
   *  and the seeded implement-prompt opening (Decision A). Absent/false ⇒ today's
   *  behaviour, byte-for-byte. */
  seeded?: boolean;
  /** PRD #759 M4: this is a dropped-session cross-worker resume of a PROVABLY-REVIEWED
   *  approved run (plan_approved && plan_source==='agent' && plan_md, recovery succeeded),
   *  so the executor skips the re-plan/re-gate and implements from the persisted plan —
   *  narrowing #209 D4 row 3, which otherwise re-plans a dropped-session non-seeded run.
   *  Set by the RUNNER (the only layer that knows sessionId was cleared and whether the
   *  reseed recovered a tree). It both relaxes the preApproved session guard and, crucially,
   *  extends the embedSeededPlan gate so the plan BODY reaches the first implement turn
   *  (a bare planApproved flip leaves seededPlanBody undefined and the model falls back to
   *  the issue — the #209 M2 gap). Issue #3178 adds a second, independent term to that gate
   *  (a plan approved at the gate with no session to carry it), which does not use this flag.
   *  Absent/false ⇒ today's behaviour, byte-for-byte. */
  reviewedPlanResume?: boolean;
  /** An issues-mode prompt run (#5338). Its prompts say a plan was "accepted for implementation",
   *  never "approved": such a run may implement a plan no one approved. */
  issuesMode?: boolean;
  /** Policy continuation's first model request carries pending owner inputs, including initial
   *  planning. Context only; never a grant to start a session or broaden approved scope. */
  policyOwnerContinuation?: boolean;
  /** Issue #3149: on a reviewedPlanResume, or fresh policy continuation, the session has none of the run's earlier owner
   *  follow-ups. These are the ones earlier claims consumed (id order, trimmed), complete or
   *  absent: incomplete history drops reviewedPlanResume; a fresh policy continuation instead parks
   *  before provider work. The executor renders them (selectPriorOwnerHistory +
   *  renderPriorOwnerHistory) on its first applicable turn as historical context. */
  priorOwnerFollowUps?: readonly { id: number; body: string }[];
  /** Issue #3149: true when follow-up `id` reaches the lead live on this claim (steering
   *  isLiveDeliveryId), so the history replay skips it by id and it is delivered once. */
  isLiveFollowUpId?: (id: number) => boolean;
  /** Issue #5065: true only when the runner positively read an empty, complete earlier-owner-follow-up
   *  history for this run. Absent or false means the session-less rebuild after a refused post-switch
   *  resume cannot prove no owner context is lost, so it fails closed. */
  ownerHistoryEmpty?: boolean;
  /** PRD #759 M2: the reseed recovered an uncommitted WIP snapshot (a wip(park): marker
   *  reset --soft back to the working tree at adopt time), so the tree carries uncommitted
   *  mid-edit changes rather than a clean checkout. Set by the RUNNER from the runner clone.
   *  Forwarded to the FIRST implement prompt so a cold resumed lead inspects and reconciles
   *  the dirty tree against the plan instead of assuming the recovered edits are complete or
   *  reviewed (R1), and it supersedes the reseedNote (whose "uncommitted changes did not
   *  survive" wording is false on this path). Absent/false ⇒ no note. */
  wipRecovered?: boolean;
  /** Persisted plan text from the claim. An approved resume implements it; an unapproved
   *  awaiting_approval resume re-presents it at the gate. The text grants no approval,
   *  and an empty value never qualifies for the pre-approved skip. */
  approvedPlan?: string;
  /** Cross-check-enrolled runs can persist an approved plan different from the surviving
   *  planning session's draft. Repeat the final approved plan and full milestone contract on
   *  every implementation attempt, including approval at a reclaimed open gate. Enrollment
   *  is not proof of a checker pass and grants no approval; the normal gate and pre-approved
   *  eligibility checks remain authoritative.
   *  Absent for ordinary and seeded runs. */
  repeatApprovedPlan?: boolean;
  /** The run's persisted subagent selection, replayed on the claim (PRD #35).
   *
   *  Used on the pre-approved resume path, where there is no approve_plan verdict to
   *  carry it. Absent means the run never reached a gate (or the server predates the
   *  field), and the executor then applies resolveAgentSelection's absent-default —
   *  which is the CORRECT answer for a gate-less run, not a fallback to tolerate. */
  approvedSelection?: AgentSelection;
  requestedAgentSource?: AgentSource | null;
  reportPlanAgentSource?(source: AgentSource): Promise<void>;
  /** Called once with the SDK session id when first observed (for /state). */
  onSessionId?(sessionId: string): void;
  /** Aborts the SDK subprocess when signalled (cancel/shutdown; wired in M4). */
  signal?: AbortSignal;
  /** Stable terminal cancellation, independent of rearmed pause lifecycles. */
  terminalLifecycleSignal?: AbortSignal;
  /** Issue #2945: the re-armable steering lifecycle signal; replaced after a confirmed credential-switch give-up. */
  lifecycleSignal?(): AbortSignal;
  /** Worker-local evidence after successful terminal, stream settlement and turn cleanup.
   * Async handlers must check live ownership before writing; handler failures propagate. */
  onModelTurnSettled?(processedEvents: number): Promise<void>;
  /**
   * M4 plan gate. Called by the executor after the lead submits a plan: the
   * runner posts /state awaiting_approval with the plan and returns the user's
   * verdict (approve/reject/cancel), polled from /inputs. Absent in M2/M3.
   *
   * PRD #122 M1: the optional CANDIDATE milestone list rides the awaiting_approval
   * report so the human approves the breakdown too. Omitted/empty ⇒ no milestones on
   * the report (additive-optional; a run with no milestones is unchanged).
   *
   * Advisory hook after accepted plan persistence. Both human gates and autopilot
   * start it without awaiting it, so it never delays the verdict wait or implementation. The
   * callback receives the actual stored candidate, including a checked canonical plan.
   * `settles` identifies the revise input this plan answers: it is finalized only
   * after the revised plan's awaiting_approval report is applied; refusal or failure
   * leaves that input replayable after interruption.
   */
  gatePlan?(
    planMd: string,
    milestones?: Milestone[],
    onPlanPersisted?: (planMd: string) => Promise<void>,
    settles?: number,
    semanticSubmission?: import("./semantic-plan.js").SemanticSubmission,
    /**
     * Issue #4806: release of the credential-switch defer window the executor opened for a human revision
     * (openCredentialSwitchDefer). The runner calls it on each presentation, as soon as the revised gate is
     * confirmed published and its revise settled, before the verdict wait. It is idempotent and releases the
     * window only once; the executor also releases it
     * in a finally, so a gate exit that never reaches the wait cannot leak the window.
     */
    releaseSwitchDefer?: () => void,
  ): Promise<PlanVerdict>;
  /**
   * Issue #1604 (D3): a resumed, unapproved claim with a persisted plan calls this before it
   * offers any plan. It resolves once the inputs sent before the claim was released are read,
   * then returns the gate event to act on first — a cancel, else a current-epoch revise (revise
   * the submitted plan instead of re-presenting it), else a buffered reject — or undefined when
   * nothing is pending (an approve stays buffered for the re-presented gate). It never falls back
   * to the gate: a transient give-up throws the recovery park, a protocol failure fails the run,
   * a fenced claim ends quietly. Absent on the stub/test executors ⇒ today's behaviour.
   */
  takeResumedGateEvent?(signal?: AbortSignal): Promise<PlanVerdict | undefined>;
  /** Issue #4158: the approve a retained same-gate handoff already took, applied and reported `running` for. An
   *  executor resumed at the gate (`resumeAtGate`) uses it as the gate's verdict instead of presenting the plan:
   *  it runs no ctx.gatePlan, and a flight carrying it wires no ctx.takeResumedGateEvent. Approve only, with
   *  no canonical bundle. */
  resumedGateVerdict?: Extract<PlanVerdict, { kind: "approve" }>;
  /** Only human revision drivers call this after typed provider exhaustion or measured Codex silence.
   * Resolves to redrive, or throws controls / PlanRevisionReplacedError to exit this driver.
   * The runner must prove ownership before resolving; unknown ownership permits no provider start.
   * remainingWallMs caps silent-recovery work before an owner-event wait; the wait itself is free.
   */
  retryPlanRevisionTurn?(cause: unknown, observer?: PlanRevisionOwnerWaitObserver, remainingWallMs?: () => number): Promise<PlanRevisionRetryOutcome>;
  /** Check the captured source before human revision turns and fresh epoch credential/root admission. */
  beforePlanRevisionTurn?(observer?: PlanRevisionOwnerWaitObserver, remainingWallMs?: () => number): Promise<PlanRevisionRetryOutcome>;
  /** An associated cross-check human gate continues its established wait after switch give-up. */
  continueExistingPlanGate?(otherwise: () => Promise<PlanVerdict>): Promise<PlanVerdict>;
  /**
   * PRD #88 M1 clarification park. Called by the executor after a turn that made an
   * ask_user call: the runner emits the `question` run-message, posts /state
   * awaiting_input, and returns the human's answer (polled from /inputs).
   *
   * Optional, and the executor FAILS OPEN when it is absent — a feed notice and the
   * run continues on the lead's best judgment. That is the opposite of gatePlan,
   * which fails closed, and the asymmetry is deliberate: an ungated plan would push
   * unreviewed work, whereas an unaskable question is only a lost opportunity to
   * clarify. Failing closed here would kill runs on any executor that did not wire it.
   */
  askUser?(questions: AskUserQuestion[]): Promise<AnswerVerdict>;
  /**
   * Issue #1593: the worker-authored fallback park for a planning turn that ended in prose
   * only, even after a corrective nudge. Takes NO model text: the runner parks on a fixed
   * question (plan-missing.ts), and the lead's prose is never passed in — it reaches the
   * owner only as bounded, untrusted data on the status card.
   *
   * `unattended` is an autopilot run, which never parks; the executor then fails with
   * REASON_PLAN_MISSING, as it does when this is absent. Does not count against question_max.
   */
  askPlanMissing?: () => Promise<{ kind: "answer"; answers: string[] } | { kind: "cancel" } | { kind: "unattended" }>;
  /** M4: dequeue the pending owner follow-ups ({id, body}), oldest first. Issue #1800: each executor
   *  pulls them into a dedicated owner slot only immediately before it builds an ordinary implement
   *  prompt, as one batch up to the rune cap (see SteeringChannel.pullFollowUps for the cap and the
   *  oversized-first-entry rule), and carries the batch until a turn whose prompt held it yields its
   *  first event evidencing the model processed it (not init or lifecycle), then reports every id via
   *  {@link followUpIncluded}. The server's consumed_at ("Delivered")
   *  records only the worker's receipt via the steering poll; included_at is the separate record
   *  that the turn carrying it reached the model (not that the model acted on it). */
  pullFollowUps?(remainingRunes: number, batchEmpty: boolean): { id: number; body: string }[];
  /** Issue #1800: follow-up `id` (from pullFollowUps or a park's `followup` outcome) was in a prompt
   *  whose turn reached the model (a model-evidencing event arrived). Called once per follow-up; the runner reports
   *  it to the api (POST /inputs/included). Optional; absent (a stub) ⇒ nothing is reported. */
  followUpIncluded?(id: number): void;
  /** PRD #1416 M2: drain the WORKER-AUTHORITATIVE safety steer armed in-process by the runner's
   *  divergence detection, if any. Consumed with PRIORITY at each executor loop top — ahead of
   *  pullFollowUps — and rendered as worker guidance, NOT as untrusted <follow_up> user input (D3).
   *  Distinct from pullFollowUps: it carries no server input id and never touches the follow-up
   *  wake-guard watermark. Optional; absent (a stub/older wiring) ⇒ no steer. */
  pullSafetySteer?(): string | undefined;
  /** Issue #1660: every operator follow-up received so far (steering.operatorConstraints), read
   *  by the Agent guard at each dispatch and attached to the subagent's prompt, or null when the
   *  earlier ones could not be loaded this claim (the guard denies dispatch). Unlike
   *  pullFollowUps it consumes nothing. Optional;
   *  absent ⇒ no constraints. */
  operatorConstraints?(): readonly string[] | null;
  /**
   * M4: report a running/iteration heartbeat (server persists via GREATEST).
   *
   * PRD #122 M2: it also carries the lead's live milestone `progress` (unioned +
   * overwritten server-side) and RETURNS the server-computed effective per-run budget.
   * The call stays fire-and-forget for reliability — the runner's implementation swallows
   * a failed report so it can never fail the run — but its resolved value, WHEN present, is
   * the budget the implement loop applies (Decisions 5/5b): a scaled iteration ceiling and
   * an effective wall clock. Callers that do not need the budget may ignore the return —
   * the stub executor's `ctx.reportIteration?.(1)` stays valid — and a `void`-returning
   * implementation (or an absent budget) leaves the loop's current budget unchanged.
   */
  reportIteration?(
    iteration: number,
    progress?: MilestoneProgress,
  ): Promise<IterationBudget | undefined> | void;
  /**
   * PRD #1064 M1 (Decision 1): push the lead's live milestone `progress` to the server
   * the MOMENT the scan loop observes a `report_progress` signal, rather than waiting for
   * the next turn-boundary `reportIteration`. It sends the same `running` report the
   * checkpoint closure does (milestone fields, NO `iteration_count`).
   *
   * FIRE-AND-FORGET, and it must NEVER block the scan loop: the runner's implementation
   * ENQUEUES the report onto the per-run running-report chain (serializing it with the
   * turn-boundary `reportIteration` and the checkpoint report so a late push can never
   * overtake the next turn's snapshot) and returns IMMEDIATELY. A failed push is logged
   * (`could not report progress`) and swallowed — an informational field never fails a run
   * (#122 additive-optional). Absent on the stub/test executors, in which case the executor
   * still folds the value into `latestProgress` and the turn-boundary report carries it.
   *
   * PRD #2603: the optional `frozen` is the frozen milestone list the progress is over (the
   * observer's own list, which is the gate's list or the claim's on a pre-approved resume). The
   * runner hands it to the Now-summary controller, which needs the titles and the order; it does
   * not change the report.
   */
  reportProgress?(progress: MilestoneProgress, frozen?: readonly Milestone[]): Promise<void>;
  /**
   * PRD #122 M6: durably checkpoint the run's committed work at a milestone boundary.
   * The executor calls it from the implement loop when a milestone completes.
   *
   * `reap:true` is the MODEL-COOPERATIVE checkpoint (Decision 10): the lead called the
   * `checkpoint` tool, so reap the agent tree THEN fetch the branch back — reap-before-git
   * is the same B1 ordering the done path uses. `reap:false` is the ITERATION-BOUNDARY
   * FALLBACK (Decision 10b): fetch back WITHOUT reaping, so a backgrounded dev server the
   * lead means to reuse next iteration survives. `progress` carries the latest reported
   * milestone progress so the running report names the checkpointed milestone.
   *
   * Fire-and-forget in spirit: BEST-EFFORT, and the runner's implementation swallows any
   * failure so a checkpoint can never fail the run. Absent on the stub/test executors.
   * `sink` (issue #1864) labels which checkpoint sink asked, for boundary-failure
   * diagnostics only.
   */
  checkpoint?(opts: { reap: boolean; progress?: MilestoneProgress; sink?: BoundarySink }): Promise<void>;
  /**
   * Issue #1932: the pre-exit secret remediation gate. Called by the executor at the done point
   * (the lead's `signal_done`), BEFORE any done checkpoint and before the interlock, and only on a
   * non-interactive run. The runner scans the not-yet-published commit range for secrets and
   * decides: `proceed` (clean, untrusted scan, or nothing it may rewrite) continues to the normal
   * done path; `remediate` carries `followUp` (built only from rendered, safe labels), which the
   * executor sends as a follow-up turn in the SAME session so the lead can rewrite the offending
   * commit, then it gates again on the next done; `fail` exits WITHOUT the done checkpoint so the
   * flagged commit is never published, and the runner reports `push_secret_blocked` at finalize.
   * Absent on the stub/test executors (treated as `proceed`).
   * An iteration-park-capable resumed invocation may also call with unpublishedOnly
   * before its first work turn to regenerate lost guidance. That advisory call skips
   * fully published ranges; only remediate changes the prompt, never the turn budget
   * or the authority of the done/checkpoint/finalize guards.
   */
  secretRemediationGate?(options?: { unpublishedOnly: true }): Promise<SecretRemediationDecision>;
  /**
   * Issue #4258: the advisory, NON-TERMINAL mid-run secret remediation consumer. The executor calls it
   * at an admitted work-turn boundary (never at the done point, never on an interactive run, and
   * only when no interruption and no system text such as a clarification answer, completion rework,
   * code repair or resume-preflight remediation owns the turn; otherwise the trigger stays pending). The runner re-validates everything
   * from scratch (a pending content-free trigger recorded by the mid-turn checkpoint scan is only a
   * hint) and returns ONLY `proceed` or `remediate` (with a mid-run rewrite follow-up); it never
   * returns `fail`. It never changes the authority of the done, checkpoint or finalize guards, which
   * keep holding publication while a flagged commit is reachable. Absent is treated as `proceed`.
   */
  midRunSecretRemediation?(): Promise<SecretRemediationDecision>;
  /** Advisory code gate at a finalizing done exit; permits one repair pass. `repairAvailable: false` means no
   *  implementation iteration remains: the gate must not start a repair (findings stay unreported) and never
   *  extends the iteration budget. Absent is treated as available. */
  codeCrossCheckGate?(completion: { interlocked: boolean; reportOnly?: boolean; repairAvailable?: boolean; notCode?: boolean; confirmedEmptyPrompt?: boolean }): Promise<import("./code-cross-check-gate.js").CodeCrossCheckDecision>;
  /** Lead registration: worker-owned identity/generation; available only during the single repair. */
  codeCrossCheckRepairActive?(): boolean;
  codeCrossCheckRepair?(): Promise<import("./code-cross-check-contract.js").CodeCrossCheckRecord | undefined>;
  reportCrossCheckDispositions?(batch: import("./code-cross-check-contract.js").CodeCrossCheckDispositionBatch): Promise<import("./code-cross-check-contract.js").CodeCrossCheckStatus>;
  codeCrossCheckSummary?(): Promise<import("./code-cross-check-gate.js").CodeCrossCheckSummary | undefined>;
  /**
   * PRD #1190 M2: park the run for an owner-requested pause. Called by the implement loop at
   * the server-decided pause boundary (`served.pauseRequested` at the loop top) and when a
   * `now` pause aborted the in-flight turn (PauseNowSignal caught in the loop). The runner's
   * implementation publishes a checkpoint FIRST and reports `paused` ONLY if it lands
   * (Decision 8): a pause whose committed work cannot be made durable does NOT park.
   *
   * Returns true once the run is durably parked (checkpoint on origin AND the server ACKed
   * `paused`), after which the executor breaks and returns `pausedAt` so the runner skips
   * finalization. Returns false when the park did not take (publish failed → the runner
   * reported `pause_failed`; or the server did not ACK `paused`): the loop then CONTINUES the
   * run — a `now` pause restarts the aborted turn on the next iteration, a milestone pause
   * proceeds to the next milestone (the server has cleared the request, so the next ACK carries
   * pauseRequested=false). Absent on the stub/test executors, in which case a pause request is
   * inert (the loop treats it as "not parked" and continues).
   */
  parkForPause?(pausedAt: { completedCount: number; total?: number }): Promise<boolean>;
  /**
   * PRD #1190 rework (N2): true when a `cancel` input has been seen (steering.isCancelled). The
   * implement loop re-checks this at each loop boundary so a cancel that arrives AFTER the shared
   * abort controller was already spent by a declined `now`-park — the controller fires 'abort' once
   * and its once-listener is gone — is still honored (the loop throws to the terminal cancel path).
   * The NORMAL in-flight cancel is unaffected: it aborts the live turn, which throws the cancel
   * error before control returns to the loop top. Absent on the stub/test executors ⇒ the re-check
   * is inert (a bare `ctx.cancelRequested?.()` is undefined).
   */
  cancelRequested?(): boolean;
  /**
   * PRD #1190 M2 (N1): the steering channel's sticky pause mode (steering.getPauseMode) — the mode
   * of a pending owner pause, or null. The implement loop reads it at its FIRST boundary so a
   * seeded (resume, from claim.pause_pending) or steered pause parks even if the running-report
   * ACK's pauseRequested regressed — an ACK-independent fallback. Absent on the stub/test executors
   * ⇒ no fallback (the ACK's pauseRequested is then the sole park trigger, as before).
   */
  pauseModeRequested?(): PauseMode;
  /**
   * PRD #1809 D4 (soft layer): called by the executor at every implement turn boundary, before
   * the next turn is driven. `processAlive` is the executor's quiet-point probe (true while any
   * process of the run is alive: its CLI process groups, plus every process attributed to the run
   * by HOME or working directory, run-procs.ts; unknown is alive); the runner's cache governor calls
   * it only when the run's caches are over its cap, trims them at a quiet point, and resolves
   * "park" when the run stays over the cap: the executor then throws a preventive
   * DiskParkSignal (cache-cap.ts) and the runner parks the run so its caches are dropped. Absent on the
   * stub/test executors and when the cap is off ⇒ no cap.
   */
  cacheCapBoundary?(processAlive: () => Promise<boolean>): Promise<"continue" | "park">;
  /**
   * PRD #1497 M2: park the run at its WALL-CLOCK limit — the CAPTURE-FIRST wall park (D4), NOT
   * handlePausePark's publish-or-stay contract. The runner's implementation reaps the agent tree,
   * sets the preserve flags FIRST, captures a verified restore point via the SHARED captureHoldContext
   * (WIP-commit dirty → fetch-back → positive verify → publish best-effort), then reports the wall_park
   * transition with the captured head. A verified LOCAL capture makes the park; even an UNVERIFIABLE
   * capture parks DEGRADED (flags stay set, clone + HOME retained, head reported empty). It NEVER
   * reports pause_failed and NEVER continues the run on its own. Called by the implement loop when a
   * `wall` pause aborted the turn (PauseNowSignal with getPauseMode()==='wall') or a PRE-attempt
   * REASON_WALL fired, and at the loop-top boundary when a `wall` pause is pending. Outcomes:
   *   - "parked"       — the server answered `paused`: the run is durably parked (the caller latches
   *     {@link ExecutorResult.walled} and breaks; the finally preserves clone + HOME for resume).
   *   - "undeliverable"— the wall_park report could not be delivered (server unreachable / a reclaim
   *     404): the flight RETAINS clone + HOME, reports NOTHING terminal, and ends NON-TERMINAL like
   *     the retained held-state park (D17). The caller latches `walled` and breaks the SAME as
   *     "parked" — both skip finalize and keep the work; reportGenericFailure is never reached.
   *   - "refused"      — the server answered a non-`paused`, non-cancelled status (the owner extended
   *     in the request-then-park window): the caller clears the sticky wall mode (clearWallMode) and
   *     RESTARTS the turn (the declined-`now` path); the wall lifts from the next reportIteration's
   *     served total.
   *   - "cancelled"    — the refused run's status is `cancelled`: the caller ends the run as a cancel.
   * Absent on the stub/test executors ⇒ a wall trip has no seam and the executor falls back to the
   * legacy behaviour (the caller treats the absent seam as "no park").
   */
  parkForWall?(at: { completedCount: number; total?: number; laneUnsettled?: boolean }): Promise<WallParkOutcome>;
  /**
   * Called before a wall park to prove the run's server row is `running` at this claim generation (a wall
   * park on a non-running row answers "undeliverable", which strands the run). Resolves true only when the
   * row is proven `running`; every other outcome throws a typed stop and never resolves: ServerWallParkedError
   * (a server wall park), StaleClaimError (another claim generation), RetainedRecoveryCancelled (a cancelled
   * row), RunningAckTerminalError (a completed/failed row), the input-receipt error unchanged, the cancel /
   * pause-now stops that take precedence, and ApprovedRunningUnconfirmedStop (held, gone, or still unknown
   * after a bounded retry; a retained-recovery stop). A failed confirmation therefore never authorizes the
   * caller to complete the run. A latched unjournaled terminal refusal rejects with TerminalReportUnresolvedError
   * (the runner retains the clone and custody and sends no park or terminal report); the runner's parkForWall
   * also refuses capture admission with the same error while that latch is set, after the same cancel /
   * claim-fence / shutdown / pause-now / stale-claim precedence as the seam. Absent => not proven: the
   * caller must not park.
   */
  confirmRunningForWallPark?(): Promise<true>;
  /** Iteration exhaustion sink: every outcome stops the flight, including refusals and unknown ACKs. */
  parkForIteration?(at: { iterationCount: number; maxIterations: number }): Promise<IterationParkOutcome>;
  /**
   * Issue #1600: the budget the server returned with the most recent REFUSED wall park, consumed
   * once (a second call returns undefined until the next refusal). A caller that re-drives a turn
   * straight after a refusal, without passing reportIteration, reads it to re-arm its wall from the
   * server's remaining time. Absent on the stub/test executors, and undefined when no refusal
   * carried a budget.
   */
  takeWallParkRefresh?(): WallParkRefresh | undefined;
  /**
   * PRD #1497 M2: clear a STICKY `wall` pause mode (steering.clearWallMode). Called by the executor
   * after a REFUSED wall_park so the sticky wall mode does not re-fire the wall seam on the next loop
   * boundary — the owner extended, so the run continues on the (lifted) wall. Absent on the stub/test
   * executors ⇒ inert.
   */
  clearWallMode?(): void;
  /**
   * Issue #5155: true when a held-state credential switch is pending for this claim (steering's
   * pendingCredentialSwitchOp for the flight's own generation). The Claude planning turn reads it after a
   * REFUSED wall park, before re-driving, so a switch that landed during the park round-trip is served
   * first instead of re-driving a turn on the old credential. Absent on the stub/test executors => no
   * pending switch is ever reported.
   */
  credentialSwitchPending?(): boolean;
  /**
   * PRD #1190 rework (N2): register a RE-ARMABLE interrupt (steering.onPauseNow) the steering
   * channel invokes on EVERY `now` pause, so a second `now` after a declined park still drops the
   * in-flight turn — the shared abort controller only fires once. The executor passes a callback
   * that trips the current turn as a pause (REASON_PAUSE_NOW). Absent on the stub/test executors ⇒
   * no re-arm (the first `now` still drops the turn via ctx.signal).
   */
  onPauseNow?(cb: () => void): void;
  /**
   * PRD #1247 M5b: register a RE-ARMABLE interrupt (steering.onCredentialSwitch) the steering
   * channel invokes when a held-state CREDENTIAL SWITCH is pending for this claim, so a switch drops
   * the in-flight turn even after the shared abort controller has already fired once — the exact
   * analog of onPauseNow. The executor passes a callback that trips the current turn with
   * REASON_CREDENTIAL_SWITCH, so driveTurn throws a CredentialSwitchSignal that propagates to the
   * runner's release state machine. Absent on the stub/test executors ⇒ no re-arm (the first switch
   * still drops the turn via ctx.signal's CredentialSwitchSignal abort reason).
   */
  onCredentialSwitch?(cb: () => void): void;
  /**
   * PRD #1247 M5b (data-integrity fix): attempt the held-state credential switch IN PLACE, driven
   * from wherever the run was when the switch tripped — the implement loop's turn catch (a live
   * turn), or one of the idle held-state waiters (the plan gate, an ask_user question, an
   * interactive follow-up). Called INSTEAD of letting the CredentialSwitchSignal propagate to the
   * runner's outer catch, so a GIVE-UP keeps the run running rather than ending the flight while it
   * is still healthy (which no sweep requeues → RUN_TIMEOUT orphan / held-state strand).
   *
   * The runner wires it to `enterCredentialSwitch` (the same two-phase state machine the outer catch
   * uses). Two outcomes:
   *   - `"released"` — a VERIFIED capture + a `queued` release ack: the switch already drained the
   *     batcher, reported `credential_switch`, and parked the HOME; the server requeued the run for a
   *     reclaim at resume_phase on the newly-chosen token. The caller surfaces
   *     {@link ExecutorResult.switchReleased} and ENDS (no more turns) so the runner skips finalize.
   *   - `"gave_up"` — the capture never verified (or the release was not acked): the run CONTINUES on
   *     the OLD token in place (a restarted turn, or a re-presented gate/question/follow-up wait). The
   *     server already cleared the switch stamp, and the runner cleared the flight's preserve flags so
   *     a later NORMAL completion cleans up as usual. This is the fall-through the PRD requires
   *     (D3/D14), exactly like a declined `now` pause continues rather than parks.
   *
   * A third outcome exists only when the api serves the in-place apply route (issue #4201):
   *   - `"applied"` — the new token was applied server-side and published to `credential()`; the
   *     caller continues in place exactly as for `"gave_up"` (same worker, generation, cwd and session
   *     id) but must rebind its token copies first and read `ctx.signal` afresh. `opts` carries the
   *     site and whether the executor's guarded lane is settled (the proof's executor-side half).
   *
   * Absent on the stub/test executors ⇒ the loop/waiters re-throw the CredentialSwitchSignal to the
   * runner's outer catch, byte-identical to the pre-fix behaviour.
   */
  attemptCredentialSwitch?(opts?: { site: InPlaceSwitchSite; laneSettled: boolean; signal?: unknown }): Promise<"released" | "gave_up" | "applied">;
  /**
   * Issue #4939: the last synchronous check before an IMPLEMENTATION provider turn is built (not a plan or revision turn).
   * Throws when the flight must not start the turn: a CredentialSwitchSignal for a switch pending on this claim (the
   * implement-turn catch serves it in place, then re-drives), or a retained-recovery stop when a human approve's `running`
   * confirmation is still unproven. A no-op on a run whose approve armed no admission latch. Absent on stub/test executors.
   */
  admitImplementationTurn?(): void;
  /** Codex-only settled-boundary coordinator; only confirmed continuations return. */
  attemptCodexCredentialSwitch?(opts: { site: InPlaceSwitchSite; laneSettled: boolean }): Promise<"continued_A" | "resumed_B" | "fresh_B">;
  /**
   * PRD #1247 M5b (MAJOR-6): run `fn` with credential-switch trips DEFERRED — a matching switch
   * signal is held (not tripped, the turn not aborted) for the duration, then honored at the next
   * trip point after `fn` returns. The executor wraps a plan-REVISION planning turn (whose new plan
   * is not yet persisted) in this, so a switch never releases mid-revision. A release mid-revision
   * is recoverable since issue #1604 (the revise stays unapplied until its revised plan is
   * persisted, so the reclaim replays it and revises again), but deferring spends no revision turn
   * twice. The switch instead trips at the following gate wait, after gatePlan has persisted the
   * revised plan and the revise is applied. Balanced (begin/finally end) by the runner. Absent on
   * the stub/test executors ⇒ `fn` runs undeferred.
   */
  deferCredentialSwitch?<T>(fn: () => Promise<T>): Promise<T>;
  /**
   * Issue #4806: open a credential-switch defer window that outlives one call, for a human revision that
   * spans its planning turn AND the revised gate's publication. Returns an idempotent `release` that closes
   * the window exactly once. deferCredentialSwitch is this handle scoped to one function.
   */
  openCredentialSwitchDefer?(): { release: () => void };
  /**
   * PRD #517 M3: park an INTERACTIVE task run after a clean `signal_done`, waiting for the
   * next follow-up. The runner's implementation (a) reports `awaiting_followup` and verifies
   * the ack (the park must actually take, mirroring askUser's ack check), then (b) blocks on
   * the steering channel's `awaitFollowUp(idleMs)` and returns the outcome.
   *
   * APPLY-BEFORE-REPORT ORDERING (issue #1673): the follow-up is delivered ONLY from the poll
   * loop's post-route service step (serviceFollowUp), after an active ACK; its APPLIED receipt
   * follows on a later tick. The runner holds every non-failed state report behind that receipt
   * (steering.awaitReceiptSettlement), so the loop's next `reportIteration` (`running`) passes the
   * server's applied-only SetRunRunning wake guard. The same holds for askUser; see runner.ts.
   *
   * The executor calls it OUTSIDE driveTurn (the idle watchdog lives inside driveTurn, so a
   * parked run cannot trip REASON_IDLE), guarded on `ctx.interactive`. Absent on the
   * stub/test/non-interactive executors, in which case the loop finalizes on done as today.
   */
  awaitFollowUp?(idleMs: number): Promise<FollowUpOutcome>;
  /** Issue #281: a cheap fingerprint of the runner clone's committed + working-tree
   *  state (branch tip + `git status --porcelain`), for no-progress detection in the
   *  implement loop. Returns null when unresolvable — the loop then cannot assert
   *  "unchanged" and never trips on that turn. Absent on the stub/chat/non-issue
   *  executors, in which case the detector is inert and the loop is unchanged. */
  worktreeFingerprint?(): Promise<string | null>;
  /** PRD #1226 M3 (D1/D2): this is an INTERLOCKED run (the claim's completion_contract_version
   *  is non-null), so on a clean `signal_done` the implement loop runs the structural completion
   *  protocol (checkpoint-first same-lead attempt loop) instead of finalizing directly. Absent/
   *  false ⇒ a legacy run: the loop finalizes on `signal_done` exactly as today. */
  completionInterlock?: boolean;
  /** PRD #1226 M3 (D3): record ONE same-session structural completion attempt with the SERVER.
   *  The runner wires it to the worker `completion/attempt` client call: the server union-merges
   *  the lead's `declared` milestones into runs.milestones_completed, recomputes the unmet
   *  structural criteria over the merged set, and records a bounded attempt — returning the
   *  server-authoritative unmet set (the executor reworks against THIS, never its own belief) and
   *  the new attempt count. Absent ⇒ the executor never enters the completion protocol (falls
   *  through to the legacy finalize). */
  recordCompletionAttempt?(args: {
    declared: string[];
    nonClosing?: { reason: string };
    head: string | null;
    worktreeFingerprint: string | null;
  }): Promise<{ unmet: string[]; attemptCount: number }>;
  /** PRD #1226 M3/M4 (D6): the completion-hold SEAM. On a repeated no-progress completion attempt
   *  or a post-attempt budget/stall/wall/idle exhaustion, the executor routes here INSTEAD of
   *  throwing a terminal failure, so the run enters a recoverable hold that preserves its Git work
   *  rather than failing. M4 wires the real implementation (SetRunCompletionHold + captureHoldContext
   *  + the fixed park order); when the runner leaves it UNWIRED the executor falls back to the
   *  legacy throw (the runner wires it in production; an unwired seam, as in tests, never fires
   *  the hold).
   *
   *  Returns TRUE for a confirmed hold or unresolved delivery: the runner preserves clone
   *  and HOME and the caller latches {@link ExecutorResult.completionHeld} to skip finalization.
   *  Returns FALSE if ordinary capture was never verified or explicit proof refused the hold.
   *  Wall/budget callers permit degraded capture and stop nonterminally on a refusal; other
   *  live refusals retain clone and HOME because they prove no covering handoff. Other callers
   *  retain their legacy routing. The runner's proof and custody guards determine cleanup,
   *  so a declined hold must not be described as a confirmed park. */
  enterCompletionHold?(reason: string, options?: { allowDegradedCapture?: boolean; laneUnsettled?: boolean }): Promise<boolean>;
  /** PRD #1226 M5 (D6): the completion-question LIVE window. Called at the completion-STALL point
   *  or on an eligible lead request with authoritative unmet milestones, instead of routing straight to the
   *  hold. Authors a completion-interlock question (reports `awaiting_input` marked
   *  `completion_question` so the api stamps runs.completion_question_at and the owner
   *  completion-decision endpoint resolves THIS question), then awaits the owner's answer
   *  for up to the claim's `completion_hold_window_seconds` (default 900s).
   *
   *  Resolves `{ outcome: "continue", guidance? }` on an owner answer WITHIN the window — the
   *  executor then resumes the SAME session for another completion attempt, folding the guidance
   *  into the rework follow-up. Resolves `{ outcome: "expired" }` on the window elapsing — the
   *  executor then routes to the verified park (routeCompletionHold, M4). It NEVER throws
   *  REASON_QUESTION_TIMEOUT: expiry is a normal outcome, not a failure, and it must not surface as a
   *  `failed` report. `unmet` is the server-authoritative unmet-milestone id set at the stall.
   *
   *  `trigger` names why the question opens: `lead_request`, `no_progress` (repeated identical
   *  attempts) or `no_progress_stall` (a worker-initiated attempt after the lead stopped making
   *  progress without signalling done, issue #3139).
   *
   *  Optional: nil in tests/legacy ⇒ the executor falls back to routeCompletionHold at the stall
   *  exactly as M4 behaved. Only reached on an interlocked run (see completionInterlock). */
  askCompletionQuestion?(
    unmet: string[],
    trigger?: import("./completion-attempt.js").CompletionQuestionTrigger,
  ): Promise<{ outcome: "continue"; guidance?: string } | { outcome: "expired" }>;
}

export interface ExecutorResult {
  codeCrossCheckSummary?: import("./code-cross-check-gate.js").CodeCrossCheckSummary;
  /** The branch to report as completed. The runner pushes it + opens the MR. */
  branch: string;
  /** ci_fix only (PRD #6): "not_code" when the agent judged the failure NOT a code
   *  problem (infra/flaky/secret/runner). The runner then completes the run with the
   *  diagnosis and NO push/MR — approving a no-op costs nothing and the diagnosis is
   *  the value. Absent ⇒ a real fix was committed and must be pushed. */
  fixVerdict?: FixVerdict;
  /** PRD #37: the resolved subagent roster the IMPLEMENT phase actually ran with —
   *  the source and the surviving agent names. The runner uses it for the MR
   *  description marker (a `repo`-source run states the internal review was repo-
   *  authored, Decision 3b). Absent for a stub/ci_fix-not_code run that assembled
   *  no roster. */
  agentSelection?: { source: AgentSource; agents: string[] };
  /** PRD #46 M9: the allowlisted provisioned tool env (PATH + nix TLS/locale vars)
   *  the run's tier-1 packages installed, so the self_improve check runner can put
   *  go/vitest/tsc on its subprocess PATH. Absent (or `{}`) when nothing was
   *  provisioned; the check env then falls back to the worker's base PATH. */
  toolEnv?: Record<string, string>;
  /** PRD #72 M4: the repo-relative path the lead declared its PRD moved to (e.g.
   *  `prds/done/72-x.md`), from `signal_done`. ISSUE RUNS ONLY (Decision 13) and
   *  forwarded VERBATIM — the worker clamps length and nothing else. The api
   *  validates the shape (`api/internal/prdpath`) and drops the value if it does
   *  not hold, without ever failing the terminal report. Absent when the run moved
   *  no PRD, which is the common case. StubExecutor never sets it. */
  prdDonePath?: string;
  /** PRD #265 M1: the frozen-milestone ids the lead declared it FINISHED, from
   *  `signal_done`. ISSUE RUNS ONLY and forwarded VERBATIM — the worker parsed them for
   *  transport hygiene (parseProgressIds), and the api re-validates membership against
   *  the run's frozen list before UNIONing them into `milestones_completed` on the
   *  completion path, so a completed run's tracker reflects what actually shipped even
   *  when no mid-run progress was reported. Absent when the lead declared nothing, which
   *  is the common case. StubExecutor never sets it. */
  milestonesCompleted?: string[];
  /** Issue #293 M2 (gate honesty): component dirs with failed or unconfirmed JS
   *  dependency provisioning this run; this does not prove dependencies are absent
   *  or whether gates (e.g. `vitest`, `knip`) ran or passed. Rendered as an "unverified
   *  gates" annotation on the issue-run MR body asking for actual gate evidence
   *  (ANNOTATE posture — never blocks). Dir names are already charset/length-clamped
   *  via safeDirLabel. ISSUE RUNS ONLY and OMITTED (never `[]`/undefined) when no
   *  qualifying failure remains after excluding deliberate no-lockfile skips
   *  (!r.ok && r.detail !== DETAIL_NO_LOCKFILE). StubExecutor never sets it. */
  gatesUnverified?: string[];
  /** Issue #293 M2 (review F1): true when dependency DISCOVERY was truncated at its scan
   *  cap, so components past the cap were never examined and cannot appear in
   *  gatesUnverified. Adds a "coverage was capped" caveat to the same MR annotation so a
   *  silent cap does not read as full coverage. ISSUE RUNS ONLY, OMITTED (never `false`)
   *  when discovery saw the whole tree. StubExecutor never sets it. */
  gatesDiscoveryTruncated?: boolean;
  /** issue #279: the lead declared this a report-only/evidence run on signal_done; the
   *  runner completes it with NO push/MR. Issue runs only. Absent ⇒ normal push+MR path. */
  reportOnly?: boolean;
  /** issue #279: the one-line/short findings summary from signal_done, persisted as
   *  report_md on a report-only issue completion or a prompt completion. Issue and prompt runs only. */
  summary?: string;
  /** PRD #929 M2: a scheduled `prompt` run's structured proposal (title + body) from
   *  signal_done, forwarded verbatim on the prompt-run completion report so the server can
   *  file it as a forge issue. NOT gated on run kind — the runner reads it only on the
   *  prompt completion path. Absent when the run produced no proposal, which is the common
   *  case (a normal/mr-mode run). StubExecutor never sets it. */
  proposal?: Proposal;
  /** PRD #1798 M2 (D4): the lead's structured, plain-English PR claims from signal_done's
   *  `pr_summary` (last-wins across the run's main-thread signal_done calls), parsed and clamped
   *  to the api's raw caps by signals.ts. `verifiedAtSha` is the run worktree's HEAD read by the
   *  executor when it latched done (absent when HEAD could not be read). NOT gated on run kind;
   *  the runner reads it only where it renders a PR description. Absent when the lead declared
   *  none, which an older prompt or a terse lead does. StubExecutor never sets it. */
  prSummary?: PrSummaryClaim;
  /** Issue #2083: the private decisions memo from signal_done's `decisions_memo` (last-wins).
   *  signals.ts passes it through verbatim or drops it whole when over the transport bound;
   *  it is never cut before the runner redacts it, then clamps to the storage cap, and saves
   *  it on an MR-path completion only. It is never part of any persisted message.
   *  StubExecutor never sets it. */
  decisionsMemo?: string;
  /** Latest accepted declaration that an issue delivery leaves the issue open. */
  nonClosing?: { reason: string };
  /** PRD #1798 M2: the plain-English summary of the approved plan that the in-flight plan
   *  summary pass produced and the api accepted,
   *  latched after API acceptance. Codex latches only for the current gate generation: a newer
   *  gate clears its previous latch even if its replacement fails. Absent when the pass did not run or succeed,
   *  including a resumed run past its gate. */
  summaryPlan?: string;
  /** PRD #1798 M2: the tagged deltas (added / changed / dropped) that accompanied
   *  `summaryPlan`, from the same generation. Present only alongside `summaryPlan`. */
  summaryDeltas?: Delta[];
  /** PRD #634 M3: set when the operator's scope ceiling truncated the run at the loop top.
   *  `completedCount` frozen milestones were completed and are the committed slice; `total`
   *  is the frozen count (may be absent on a pre-approved resume where the local frozen list
   *  is not populated). Drives the partial-MR annotation and the `scope_capped` completion.
   *  Issue runs only. Absent on every normal completion. StubExecutor never sets it. */
  scopeCapped?: { completedCount: number; total?: number };
  /** PRD #1190 M2: set when the run PARKED on an owner-requested pause (ctx.parkForPause
   *  returned true). `completedCount` is the milestone count the park landed at; `total` is the
   *  frozen count (absent on a run with no frozen milestones, e.g. a prompt run). The runner
   *  reads it in phasePublish to SKIP finalization — the run already reported `paused`, is
   *  non-terminal, and its HOME is preserved for resume. NOT gated on run kind (unlike
   *  scopeCapped): pause is meaningful for issue, non-interactive task, prompt and self_improve.
   *  Absent on every normal completion. StubExecutor never sets it. */
  pausedAt?: { completedCount: number; total?: number };
  /** PRD #1226 M3 (D3/D6): set when the run entered the COMPLETION HOLD — a repeated no-progress
   *  completion attempt, or a post-attempt budget/stall/wall/idle exhaustion, routed to
   *  `ctx.enterCompletionHold` instead of throwing. The runner reads it in phasePublish to SKIP
   *  finalization (no push, no PR, no completion report), exactly like `pausedAt`: the hold seam
   *  retained the run, either confirmed parked or unresolved. `reason` is the static, content-free failure-reason constant the
   *  route used. Only ever set when `ctx.enterCompletionHold` is wired (M4); nil in M3 production
   *  (the seam is unwired, so the executor falls back to the legacy throw). StubExecutor never
   *  sets it. */
  completionHeld?: { reason: string };
  /** PRD #1497 M2: set when the run PARKED at its WALL-CLOCK limit (ctx.parkForWall returned
   *  "parked" or "undeliverable"), or a post-attempt wall/budget hold was declined and the flight
   *  stopped nonterminally. The runner reads it in phasePublish to SKIP finalization (no
   *  push, no PR, no terminal report), exactly like `pausedAt`/`completionHeld`: the wall seam
   *  already handled the run (a `paused` report on "parked", or NOTHING on "undeliverable", D17) and
   *  the finally preserves clone + HOME on a live refusal; terminal refusals keep existing cleanup.
   *  `reason` is the static, content-free failure-reason constant
   *  the trip used (REASON_WALL). NOT gated on run kind (all six timed kinds park at the wall) or on
   *  harness (both Claude and Codex). Absent on every normal completion. StubExecutor never sets it. */
  walled?: { reason: string };
  /** PRD #3252 D8 (m4): phase verification failed before prompt release or a later init contradicted
   *  the admitted pair (a request may already have been admitted). The runner reads it in phasePublish to SKIP
   *  finalization and enter the phase-switch worker hold (no push, no PR, no terminal report).
   *  Codex also returns this for an unverified cold same-thread implementation handoff. */
  phaseSwitchHeld?: { cause: PhaseSwitchCause; requested: PhaseSettings; observed: PhaseSettings; phase: "plan" | "implement" };
  /** Disposition for every iteration sink outcome. The runner must skip finalization for either. */
  iterationParked?: { outcome: IterationParkOutcome };
  /** PRD #1247 M5b (data-integrity fix): set when a held-state credential switch RELEASED the claim
   *  IN PLACE — `ctx.attemptCredentialSwitch` returned "released" from the implement loop, the plan
   *  gate, an ask_user question, or an interactive follow-up wait. The switch already drained the
   *  batcher, reported `credential_switch`, got the `queued` ack, and parked the HOME; the server
   *  requeued the run for a reclaim at resume_phase on the newly-chosen token. The runner reads it in
   *  phasePublish to SKIP finalization (no push, no MR, no completion report) exactly like
   *  `pausedAt`/`completionHeld` — the run is already non-terminal and requeued, and the finally
   *  retires the clone while preserving the HOME. Absent on every normal completion and on a give-up
   *  (which CONTINUES the run). StubExecutor never sets it. */
  switchReleased?: boolean;
  /** Issue #5155: set together with `walled` or `completionHeld` when the run-end join of the guarded
   *  command lane failed after a PLANNING stop, or (issue #5220) when an implement-phase wall stop was
   *  requested without capture because the lane's turn-end join had already failed. The stop is kept (the
   *  result is returned instead of the join failure being rethrown) and the runner then treats the lane's
   *  commands as unsettled: it records
   *  the settlement receipt as failed and keeps the guarded inventory open, so the retained clone and
   *  session are never declared quiescent on the strength of this flight. Claude only; Codex never sets it. */
  laneUnsettled?: boolean;
}

/**
 * Thrown by the executor when the human rejects the plan at the gate. The runner
 * catches it and reports `failed` with the (user-supplied) reason verbatim,
 * rather than treating it as an internal crash. The reason is human/user text,
 * never a secret.
 */
export class PlanRejectedError extends Error {
  constructor(readonly reason: string, readonly sourceGateRevision?: number) {
    super(reason);
    this.name = "PlanRejectedError";
  }
}

/** An accepted replacement ends the failed individual revision driver. */
export class PlanRevisionReplacedError extends Error {
  constructor(readonly verdict: Extract<PlanVerdict, { kind: "revise" }>, public sessionId?: string) {
    super("plan revision replaced");
    this.name = "PlanRevisionReplacedError";
  }
}

/** A proven exact-thread rollout in the credential-free local session store. */
export type UsableSavedRollout = { kind: "usable"; sessionId: string } | { kind: "failed"; reason?: string };

/**
 * Executor-owned A half of a credential switch. Runner must already hold model
 * execution at a settled boundary and confirm the operation before reopenA.
 * Runner owns external drains, server fences and atomic batcher/claim publication.
 */
export interface CodexSuspendedEpoch {
  /** Complete captured A's installer/credential boundary before read-only preflight.
   * remainingMs is computed by the caller using its SwitchBounds monotonic clock.
   */
  reconcileA(bounds: import("./codex-switch-coordinator.js").SwitchBounds, remainingMs: number): Promise<import("./codex/safety.js").ReconcileOutcome>;
  persistRollout(bounds: import("./codex-switch-coordinator.js").SwitchBounds): Promise<UsableSavedRollout>;
  reopenA(bounds: import("./codex-switch-coordinator.js").SwitchBounds): Promise<void>;
  teardown(bounds: import("./codex-switch-coordinator.js").SwitchBounds): Promise<boolean>;
  publishB(bundle: Readonly<import("./codex-switch-coordinator.js").CodexSwitchBundle>, bounds: import("./codex-switch-coordinator.js").SwitchBounds): Promise<void>;
  restartAndResume(sessionId: string, bounds: import("./codex-switch-coordinator.js").SwitchBounds): Promise<import("./codex-switch-coordinator.js").CodexRestartResult>;
  startFreshLineage(bounds: import("./codex-switch-coordinator.js").SwitchBounds): Promise<void>;
  finishB(bounds: import("./codex-switch-coordinator.js").SwitchBounds): Promise<void>;
}

/**
 * The unit M3 replaces with the Claude Agent SDK. Keeping it behind this
 * interface is what lets M2 exercise the full state machine (claim → worktree →
 * work → report) with no AI in the loop.
 */
export interface Executor {
  /** Compose external Codex summaries with this executor's authority and cleanup owner. */
  bindCodexSummaryFactory?(build: CodexAdviceHarnessFactory): CodexAdviceHarnessFactory;
  /** Strict credential-free save of the current live leg; does not stop or switch it. */
  saveUsableRollout?(): Promise<UsableSavedRollout>;
  suspendCodexEpoch?(bounds: import("./codex-switch-coordinator.js").SwitchBounds): Promise<CodexSuspendedEpoch>;
  run(ctx: RunContext): Promise<ExecutorResult>;
  /** Close summary admission synchronously, then abort/join within the remaining sink deadline. */
  closeAndSettlePlanSummary?(deadlineMs?: number): Promise<void>;
  /**
   * #3404 M1b: irreversibly close this executor's lifetime and, only when every owned producer,
   * observer and cleanup tail has settled with unchanged successful disposal facts, return an opaque
   * seal bound to `sourceUse` (an opaque caller-owned identity, e.g. the source-use lease). Failure
   * is `{ kind: "unproven" }`, permanently closed, and never changes a completed run. Only the Codex
   * executor implements it; absent means the executor has no closed lifetime to prove. The runner
   * calls it at publication (RunRunner.publishFlightSource): only after every executor-dependent terminal sink, never under a
   * safety, journal or bare lock.
   */
  sealLifetime?(sourceUse: object): Promise<ExecutorSealResult>;
  /** True only for the exact, still-current seal this executor issued for `sourceUse`. */
  acceptsLifetimeSeal?(seal: unknown, sourceUse: object): seal is ExecutorTerminalSeal;
  /**
   * Group-kill every subprocess the agent spawned for the last run. The runner
   * calls this BEFORE any PAT-bearing git op (push) so an agent-backgrounded
   * process cannot survive to read the PAT out of the git child's /proc/environ
   * (M4 audit B1). Optional so the M2 stub and test executors need not implement
   * it; the SDK executor also self-reaps in its own run() finally.
   */
  killAgentTree?(): void;
  /** issue #1783 (R0): the roots of the agent processes this executor has spawned and not yet
   *  reaped (the CLI process groups), each as its pid AND its start time captured at spawn. The
   *  run-quiescence reaper attributes an unreadable runner-uid process to ANOTHER live attempt by
   *  ancestry to one of these, and only while a live process matches both. Optional: an executor
   *  without it contributes no roots. */
  recordedRootPids?(): RecordedRoot[];
  /**
   * PRD #1809 D4: SIGKILL the run's processes that {@link killAgentTree}'s process-group reap
   * misses (the pinned Claude CLI runs every Bash command detached, in its own session and group):
   * every live process attributed to the run by `HOME` or working directory (run-procs.ts). The
   * runner awaits it right after killAgentTree at the mid-run disk parks, before every park cache
   * drop (D2), in quiesceRun (every own-mode proof and the predecessor capture, not the processOnly
   * re-proofs) and in phaseClone's pre-clone reap. Returns the outcome
   * `{killed, left, complete}` and never rejects (a failure reads as `complete: false`); the reap is
   * complete only when `complete && left.length === 0`. A caller must treat an incomplete reap as
   * a failure to fail closed or retain custody on, and must not drop caches unless the reap was
   * complete. Absent on the stub/test and
   * Codex executors.
   */
  reapAttributedProcesses?(opts?: {
    /** issue #3980: absolute epoch-ms deadline of a bounded gate checkpoint. Past it nothing new is
     *  admitted and a join that is still pending reads as an unconfirmed (incomplete) reap. */
    deadlineAt?: number;
  }): Promise<RunProcessReap>;
  /**
   * Issue #2471: dispose and confirm the model commands of a memory-guard-bound Claude flight
   * within `deadlineMs`, and refuse new ones until the next turn. `confirmed: false` means a
   * command's process tree could not be proven stopped. Resolves `{confirmed: true}` at once for
   * an executor with no guarded lane. Absent on the stub/test and Codex executors.
   */
  settleWorkerCommands?(deadlineMs: number): Promise<{ confirmed: boolean }>;
  /**
   * issue #3181: wait, without bound and without starting, aborting or killing anything, for the
   * operations this executor already owns and has running (the guarded lane disposal that
   * killAgentTree started and the background JS-deps install). The runner calls it only on a
   * flight whose retained credential switch could not prove those operations stopped, BEFORE the
   * flight's shared slots are released. Never rejects. Absent on the stub/test and Codex executors.
   */
  joinOwnedOperations?(): Promise<void>;
  /**
   * Issue #4201: the executor's half of the in-place switch's quiescence proof for an executor that
   * has already unwound (the runner's escaped-signal arm cannot ask a live executor). False when a
   * guarded-lane quiesce failed or the lane is poisoned; absent means proven. Reads only.
   */
  laneSettlementProven?(): boolean;
  /**
   * issue #1830: drop the run's rebuildable HOME caches IN PLACE (run-caches.ts dropRunCaches), for
   * a run the hard disk layer cannot park (it waits at a gate, or is finalizing). Kills no process
   * and aborts nothing: the executor leaves out any subtree a still-running step needs (the
   * background JS-deps install reads `.npm/_cacache` until it is joined). Never rejects. Absent on
   * the stub/test and Codex executors; the runner then drops the HOME's caches directly.
   */
  reclaimCachesInPlace?(): Promise<RunCacheDropResult>;
  /** M3 (PRD #1171): a Codex-selected executor supplies this outer safety facade;
   * absence preserves Claude/stub callers (they take the literal legacy killAgentTree branch). */
  safety?: CodexExecutionSafety;
  /** issue #1769: true when this executor runs model commands in the Codex command sandbox
   * (Landlock rooted at the clone), known at construction. Unlike `safety` (populated only
   * inside `run()`), this is readable before the runner clone is seeded, so the seed can make
   * the clone self-contained. Every other executor leaves it unset. */
  readonly sandboxesCommands?: boolean;
  /** issue #3404 M2: this executor's lifetime incarnation, the value a source-use admission binds
   * (`admitSourceUse(tx, clonePath, { executor })`) before the executor launches anything against the
   * flight's clone. Only the Codex executor has one; every other executor leaves it unset. */
  readonly executorIncarnation?: string;
  /** Issue #1604: true when run() awaits a resumed claim's pending gate inputs
   * (ctx.takeResumedGateEvent) and may RE-PRESENT its persisted unapproved plan at the gate
   * (resume_phase "awaiting_approval"). The runner then lets the re-presented gate keep epoch 0.
   * Absent (stub) ⇒ the executor always gates a plan no human has seen on a resumed claim,
   * so the runner bumps the epoch at its first gate. Either way the runner's gatePlan reads the
   * replayed backlog before it reports awaiting_approval. */
  readonly resumesAtGate?: boolean;
  /** Issue #4158: true when run() consumes RunContext.resumedGateVerdict at a resumed gate. Only the Claude SDK
   * executor sets it; the runner admits a retained same-gate handoff for no other executor. */
  readonly consumesResumedGateVerdict?: boolean;
  /**
   * Issue #1766: settle the executor's live execution registry for a CREDENTIAL-FREE capture
   * after a vault-locked or unknown-refresh credential deferral: refuse new launches, reap every root and drain
   * launches and callbacks under one deadline, without reconciling a credential or minting a
   * permit. Explicit purpose `cancel` settles independently of an aborted lifecycle; the default
   * capture keeps its signal semantics. `observed_empty` means nothing of the run can still write to the clone. Optional:
   * only a Codex-selected executor supplies it (the runner fails closed when a `safety`-bearing
   * executor lacks it, and treats a legacy executor's `killAgentTree` reap as settled).
   */
  settleForCredentialFreeCapture?(deadlineMs: number, purpose?: "capture" | "cancel"): Promise<CredentialFreeSettleOutcome>;
  /** Hold executor admission closed through the restricted capture callback and child drain.
   * Acquisition failure returns incomplete with secret-free errors. Once the callback starts,
   * its failure is preserved as a rejection. Expiry/cancellation never detaches owned cleanup.
   */
  withCredentialFreeCapture?<T>(
    deadlineMs: number,
    action: (context: CredentialFreeCaptureContext) => Promise<T>,
    purpose?: "capture" | "cancel",
    signal?: AbortSignal,
    attempt?: Readonly<SdkAttemptEnv>,
  ): Promise<{ kind: "observed_empty"; value: T } | { kind: "incomplete"; errors: readonly HarnessError[] }>;
}

/** Issue #1766: the result of {@link Executor.settleForCredentialFreeCapture}. */
export type CredentialFreeSettleOutcome =
  | { kind: "observed_empty" }
  | { kind: "incomplete"; errors: readonly HarnessError[] };

/**
 * Sentinel in an issue's title/description that makes the stub executor throw
 * after the plan gate, standing in for an agent that fails mid-implementation.
 * The E2E harness uses it to drive the autopilot failure path (a failed run →
 * exactly one terminal failure comment) with no live SDK. Off unless present.
 */
export const STUB_FAIL_SENTINEL = "UZI_STUB_FAIL";

/**
 * Sentinel in a ci_fix run's title/description that makes the stub executor return
 * a not_code verdict after the plan gate (PRD #6), standing in for an agent that
 * judged the failure not a code problem. Drives the E2E not_code path with no live
 * SDK. Off unless present.
 */
const STUB_NOT_CODE_SENTINEL = "UZI_STUB_NOT_CODE";

/** PRD #88 M4/M5: drives one ask_user park from the stub executor, so the whole
 *  park → answer → resume path is provable end to end with no Anthropic session —
 *  the same role STUB_NOT_CODE_SENTINEL plays for the ci_fix verdict and planGate
 *  plays for the approval gate. Placed BEFORE the plan gate so it exercises M4's
 *  pre-run park, which is the path that used to hard-fail on REASON_NO_PLAN. */
export const STUB_ASK_SENTINEL = "UZI_STUB_ASK";

/**
 * Sentinel that makes the stub die on a simulated Anthropic usage limit (PRD #35),
 * standing in for a turn whose result frame carried `blocking_limit`. The E2E needs
 * it because the park path is otherwise unreachable without a real exhausted
 * subscription — the same reason STUB_INTERLEAVE_SENTINEL exists for multi-agent
 * streams.
 *
 * It fires ONLY on the first attempt, keyed on `ctx.planApproved`. That is what makes
 * the headline scenario expressible end to end: attempt 1 plans, gates, then parks;
 * the resume arrives pre-approved, does NOT throw, and completes. A sentinel that
 * fired every time could only ever prove the park, never the recovery.
 *
 * Append `:noreset` to report NO reset time, which drives the server's exponential
 * fallback schedule instead of the reported-reset path. On a poller-disabled
 * deployment — which the E2E overlay is, `UZI_USAGE_POLL_INTERVAL: "0"` — that
 * fallback is the ORDINARY path rather than an edge case, because every gauge row
 * classifies stale and neither the cross-check nor NextAvailable can contribute.
 */
const STUB_LIMIT_SENTINEL = "UZI_STUB_LIMIT";

/**
 * How far ahead the stub claims the window reopens. Deliberately small: the server
 * floors retry_not_before at `now + jitter` (60-180s), so anything under that is
 * equivalent, and the point is to exercise the REPORTED-RESET branch of the real
 * computation rather than to control the wait — which the server owns.
 */
const STUB_LIMIT_RESET_MS = 5_000;

/**
 * Sentinel that makes the stub emit a scripted INTERLEAVED multi-agent message
 * stream during the implement phase (PRD #43 M5). A real parallel-subagent run
 * produces messages from several agents woven together; the SDK is the only thing
 * that emits them, so the isolated E2E stack (stub, no live SDK) needs the stub to
 * stand in. The scripted stream lets the E2E prove the persistence/replay contract
 * — gapless per-run seq, strict order, and per-agent attribution surviving REST
 * `?after=<seq>` replay — with no Anthropic session. Off unless present.
 */
export const STUB_INTERLEAVE_SENTINEL = "UZI_STUB_INTERLEAVE";

/**
 * The scripted stream STUB_INTERLEAVE_SENTINEL emits, in emit order. Each frame
 * carries a 1-based `step` in its payload so a consumer can pin exact order and
 * attribution independently of the run's other (worker) messages. The agents
 * alternate lead → coder → reviewer, and each name recurs NON-ADJACENTLY (a second
 * `coder`, then `reviewer`, then `lead`): that is exactly the interleaving a
 * parallel run yields, and it is what makes name-based attribution non-trivial to
 * preserve across persistence and reconnect replay.
 */
/**
 * Run-health E2E sentinels (PRD #47 M6). In an issue's title/description they make
 * the stub reproduce, with no live SDK, the three telemetry shapes the server-side
 * detector keys off:
 *   UZI_STUB_STALL    — go quiet past the stall threshold, then resume.
 *   UZI_STUB_LOOP     — emit the SAME tool call four times (window-hash → looping).
 *   UZI_STUB_INFLIGHT — hold ONE tool call open (no result) past the stall
 *                       threshold, proving `stalled` is SUPPRESSED (working, not stuck).
 * Off unless present; a normal run skips the simulation entirely.
 */
export const STUB_STALL_SENTINEL = "UZI_STUB_STALL";
export const STUB_LOOP_SENTINEL = "UZI_STUB_LOOP";
export const STUB_INFLIGHT_SENTINEL = "UZI_STUB_INFLIGHT";

/**
 * PRD #1391 M5 (Run A): drives the stub to emit a STEADY STREAM of status messages
 * over a bounded window instead of a one-shot pause. The e2e outbox-outage phase
 * stops the api mid-run so the batcher spills the frames produced DURING the outage
 * to the durable outbox and replays them in order once the api returns; that needs a
 * run that stays ALIVE and PRODUCING across the whole stop→wait→start window, which
 * is exactly what this sentinel gives (the STALL sentinel goes quiet — the opposite).
 * Off unless present; a normal run never streams.
 */
export const STUB_OUTBOX_SENTINEL = "UZI_STUB_OUTBOX";

/**
 * PRD #1390 M4: keeps a run parked in `running` (with `stalled` SUPPRESSED, via one held-open
 * tool call) until the run is cancelled/shut down (`ctx.signal`) or a long ceiling elapses. The
 * api-outage-readoption e2e needs a run that stays genuinely `running` across a stop-api /
 * network-disconnect window and the reconciliation that follows (longer than STUB_INFLIGHT's
 * one-shot 95s pause and, unlike it, abort-aware so a cancel frees the slot promptly). Off unless
 * present; a normal run never holds. The ceiling is tunable via `healthPauseMs` so a unit test
 * runs it instantly.
 */
const STUB_HOLD_SENTINEL = "UZI_STUB_HOLD";

/** The STUB_HOLD ceiling: a generous upper bound (10 min) so the e2e's whole outage +
 *  readoption window fits inside it; the hold normally ends earlier when `ctx.signal` aborts
 *  (a cancel or a worker shutdown). Overridable via `healthPauseMs` for an instant unit test. */
const STUB_HEALTH_HOLD_MS = 600_000;

/**
 * Pause lengths for the health sentinels, in ms. STALL/INFLIGHT sit comfortably
 * above the 60s minimum health_stall_seconds the E2E sets, so the detector flags
 * (or, for in-flight, provably does NOT flag) the run before the stub moves on.
 * RESUME is one-plus sweep ticks so the self-clear is observable while still
 * running; LOOP_HOLD is shorter — looping is window-based, not time-based, so one
 * sweep tick after the fourth identical call suffices.
 */
// The stall/in-flight pause is 95s: with a 60s stall threshold and the sweeper's
// 15s tick, the detector flags by threshold+tick (≤75s), so a 95s pause leaves a
// ≥20s window in which `stalled` is observable before the stub resumes — comfortably
// above the E2E's poll interval, so the assertion is not tick-timing-flaky.
const STUB_HEALTH_STALL_MS = 95_000;
const STUB_HEALTH_RESUME_MS = 20_000;
const STUB_HEALTH_LOOP_HOLD_MS = 35_000;

// PRD #1391 M5: the outbox-sentinel stream shape. The stub emits STUB_OUTBOX_TICKS
// status frames spaced STUB_OUTBOX_TICK_MS apart, so the run stays alive and producing
// for ~STUB_OUTBOX_TICKS × STUB_OUTBOX_TICK_MS (90s at the defaults) — long enough that
// the e2e's whole stop-api → sleep → start-api → observe-depth window falls inside it
// and a steady share of frames is produced (and spilled) mid-outage. The e2e leaves
// these at their defaults; a unit test shrinks them via StubExecutorOptions so the
// stream runs instantly (mirroring healthPauseMs for the health sentinels).
const STUB_OUTBOX_TICK_MS = 1_000;
const STUB_OUTBOX_TICKS = 90;

// PRD #99 M2: the same six frames now also carry the per-instance attribution a
// real parallel-subagent run would — `instance` = the SDK's `parent_tool_use_id`
// (the INVOCATION id), `label` = its `task_description`. The two `coder` frames
// are two DISTINCT invocations (`stub-inst-a` / `stub-inst-b`) with distinct
// labels, and they are NON-ADJACENT (a `reviewer` frame sits between them) —
// which is the whole point: under the old consecutive-author grouping they
// render as separate bars that a naive "group by agent name" refactor would
// merge into one garbled `coder` block. Two `reviewer` invocations double a
// second role, so the role-rollup ("coder ×2 · reviewer ×2") is exercisable too.
// The `lead` frames deliberately carry NEITHER field (it is the parentless
// actor), which is the NULL side of the fixture.
//
// FRAME COUNT AND AGENT ORDER ARE FROZEN. `e2e/run-e2e.sh` (PRD #43 M5) pins
// this stream as a literal `[agent, step]` vector (`EXPECT_IL`), and
// `test/executor.test.ts` asserts the emitted stream matches it exactly. The two
// new columns were therefore added to the EXISTING frames rather than by
// appending a new segment — appending would have broken an e2e assertion this
// PRD is not allowed to touch (PRD #97 is rewriting that harness).
export const STUB_INTERLEAVE_STREAM: ReadonlyArray<{
  agent: string;
  text: string;
  instance?: string;
  label?: string;
}> = [
  { agent: "lead", text: "parallel dispatch: units A (api) and B (web)" },
  {
    agent: "coder",
    text: "unit A: editing the api scope",
    instance: "stub-inst-a",
    label: "API wiring",
  },
  {
    agent: "reviewer",
    text: "review wave: auditing unit A",
    instance: "stub-inst-rev-a",
    label: "audit unit A",
  },
  {
    agent: "coder",
    text: "unit B: editing the web scope",
    instance: "stub-inst-b",
    label: "web gate UX",
  },
  {
    agent: "reviewer",
    text: "review wave: auditing unit B",
    instance: "stub-inst-rev-b",
    label: "audit unit B",
  },
  { agent: "lead", text: "integration: scopes disjoint, committing once" },
];

// PRD #40 M6: the stub stands in for the live SDK's usage-bearing frames. It emits
// a per-agent (coder) assistant message carrying PER-CALL usage (Decision 11) and a
// terminal `result` frame carrying CUMULATIVE usage + per-model breakdown (folded
// into run_usage by the API). The live SDK path emits both; without them the E2E
// could not prove usage lands on the run, aggregates into /api/usage, or surfaces a
// per-agent row. Numbers are arbitrary but FIXED so the E2E asserts them exactly.
const STUB_RESULT_USAGE = {
  input_tokens: 21400,
  cache_read_input_tokens: 188000,
  cache_creation_input_tokens: 0,
  output_tokens: 6100,
};
const STUB_RESULT_MODEL_USAGE = {
  "claude-fable-5": {
    inputTokens: 21400,
    outputTokens: 6100,
    cacheReadInputTokens: 188000,
    cacheCreationInputTokens: 0,
    costUSD: 0.24,
  },
};
const STUB_RESULT_COST_USD = 0.24;
const STUB_CODER_USAGE = {
  input_tokens: 12000,
  cache_read_input_tokens: 90000,
  cache_creation_input_tokens: 0,
  output_tokens: 3000,
};

/** Options for the stub executor. */
export interface StubExecutorOptions {
  /**
   * Drive the M4 plan-approval gate before committing (emit a plan → the runner
   * posts awaiting_approval → await the human verdict). Off by default so the
   * bare M2 stub goes straight to a local commit; the E2E harness turns it on
   * (UZI_STUB_PLAN_GATE) to exercise the full workflow with no live SDK.
   */
  planGate?: boolean;
  /**
   * When set, the stub exercises the SAME tool-provisioning path as the SDK
   * executor (PRD #18 M8): pinned HOME for the install subprocess. Omitted ⇒ no
   * provisioning (unit tests). The E2E sets it and stubs the `devbox` binary, so a
   * provisioned-tool run is observable with no live SDK and no substituter egress.
   */
  homeDir?: string;
  /** Injected in tests so no real devbox/nix egress happens; default = provisionTools. */
  provision?: typeof provisionTools;
  /**
   * E2E-only (PRD #47 M6): override the health-sentinel pause lengths (ms). Unit
   * tests set 0 so the stall / loop / in-flight simulation runs instantly; the real
   * E2E leaves it undefined to use the STUB_HEALTH_* defaults (which sit above the
   * server's stall threshold).
   */
  healthPauseMs?: number;
  /**
   * E2E/test-only (PRD #1391 M5): override the outbox-sentinel stream shape — the tick
   * interval in ms (`outboxTickMs`) and the number of ticks (`outboxTicks`). A unit test
   * sets tiny values so the stream runs instantly; the real e2e leaves them undefined to
   * use the STUB_OUTBOX_* defaults (a ~90s window the outage falls inside).
   */
  outboxTickMs?: number;
  outboxTicks?: number;
}

/**
 * M2 stand-in for the real agent: writes a marker file into the worktree and
 * makes a single local commit. No SDK, no network, no push (push + MR is M4).
 * The commit lands on `agent/issue-{iid}` in the shared bare object store, so a
 * test can assert the branch advanced exactly as a real run would.
 *
 * With `planGate` on it also drives the M4 plan gate: it submits a static plan,
 * calls ctx.gatePlan (parking the run at awaiting_approval), and honours the
 * verdict — approve continues to the commit, reject/cancel abort — so the whole
 * plan→approve→work→MR path is provable end-to-end without a live Anthropic
 * session (mirrors SdkExecutor's gate handling).
 */
/** The `git` subcommand argv readWorktreeHeadSha runs (after `-C <worktree>`). */
const WORKTREE_HEAD_SHA_ARGS = ["rev-parse", "--verify", "HEAD^{commit}"] as const;

/**
 * issue #1783 (R4): the env readWorktreeHeadSha spawns with. A fixed, driver-free `rev-parse`
 * carries the worker mark (a concurrent quiescence scan must not read it as the run's own
 * residue) plus the GIT_ALLOW_PROTOCOL transport pin, exactly as runGitAsRunner applies them
 * (runnerGitSpawnEnv).
 */
export function worktreeHeadShaEnv(): NodeJS.ProcessEnv {
  const env = runnerGitSpawnEnv(WORKTREE_HEAD_SHA_ARGS, {
    ...gitEnv(),
    PATH: runnerPath(),
    ...(process.env.GIT_CEILING_DIRECTORIES !== undefined
      ? { GIT_CEILING_DIRECTORIES: process.env.GIT_CEILING_DIRECTORIES }
      : {}),
  });
  const tmp = runnerTmpdir();
  if (tmp) env.TMPDIR = tmp;
  return env;
}

/**
 * PRD #1798 M2: read the run worktree's HEAD for a pr_summary's `verifiedAtSha`. Runs git AS
 * the runner uid (the worktree is the runner-owned clone; see StubExecutor.git for why a
 * worker-uid git there is wrong) with gitEnv()'s replacement env. Returns the lowercase 40-hex
 * id, or undefined on ANY failure (no repo, unborn HEAD, timeout, odd output). Never throws.
 */
export async function readWorktreeHeadSha(worktreePath: string): Promise<string | undefined> {
  try {
    const wrapped = runnerCommand("git", ["-C", worktreePath, ...WORKTREE_HEAD_SHA_ARGS]);
    const { stdout } = await execFileAsync(wrapped.command, wrapped.args, { env: worktreeHeadShaEnv(), timeout: 30_000 });
    return normalizeVerifiedSha(String(stdout));
  } catch {
    return undefined;
  }
}

/**
 * PRD #1798 M2: stamp a latched pr_summary with the worktree HEAD at the done signal. Returns a
 * NEW claim (the input is not mutated) carrying `verifiedAtSha` when HEAD was readable, the
 * claim unchanged (minus any stale stamp) when it was not, and undefined for no claim, in which
 * case git is not run at all. Never throws.
 */
export async function stampPrSummaryHead(
  claim: PrSummaryClaim | undefined,
  worktreePath: string,
  readHead: (worktreePath: string) => Promise<string | undefined> = readWorktreeHeadSha,
): Promise<PrSummaryClaim | undefined> {
  if (claim === undefined) return undefined;
  const { verifiedAtSha: _stale, ...rest } = claim;
  let sha: string | undefined;
  try {
    sha = normalizeVerifiedSha(await readHead(worktreePath));
  } catch {
    sha = undefined;
  }
  return sha === undefined ? rest : { ...rest, verifiedAtSha: sha };
}

export class StubExecutor implements Executor {
  constructor(
    private readonly log: Logger,
    private readonly opts: StubExecutorOptions = {},
  ) {}

  async run(ctx: RunContext): Promise<ExecutorResult> {
    ctx.emit({
      kind: "status",
      agent: "worker",
      payload: { text: "stub executor starting" },
    });

    // Synthesize the skills plugin the SAME way the SDK executor does (shared
    // prepareSkillPlugin), then read it back and report exactly what landed on
    // disk. This makes skill delivery + the repo-skill opt-in observable in the M6
    // E2E, which runs the stub (no live SDK session). Dropped skills are logged
    // too. Non-fatal: a skills failure must never fail the stub's core commit path.
    try {
      const prepared = await prepareSkillPlugin(
        ctx,
        resolveSkillCaps(ctx.config),
      );
      const loaded = await readPluginSkillNames(prepared.pluginPath);
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: {
          text: `plugin skills: ${loaded.join(", ") || "(none)"}`,
          plugin_skills: loaded,
        },
      });
      const drops = [...(ctx.skillsDropped ?? []), ...prepared.drops];
      for (const d of drops) {
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: {
            text: `skill dropped: ${d.name} (${d.reason})`,
            dropped_skill: d.name,
            dropped_reason: d.reason,
          },
        });
      }
    } catch (err) {
      this.log.warn("stub: skills plugin synthesis failed", {
        run_id: ctx.runId,
        error: String(err),
      });
    }

    // Repo instructions (PRD #246 M2). Parity with the SDK executor so the two never
    // drift: when the repo owner opted in, read + sanitize the clone's root CLAUDE.md
    // and emit the SAME injected/dropped trace. The stub builds no real lead prompt, so
    // it only makes the read + outcome observable in the E2E. Non-fatal.
    if (ctx.repoClaudemdEnabled) {
      try {
        const result = await readRepoInstructions(ctx.worktreePath);
        // Parity with the SDK executor: a present but whitespace-only CLAUDE.md
        // frames to "" and injects nothing, so it must not be logged as "injected".
        let text: string;
        if ("text" in result) {
          text = buildRepoInstructionsContext(result.text)
            ? `repo instructions: injected root CLAUDE.md as advisory lead context (${Buffer.byteLength(result.text, "utf8")} bytes)`
            : `repo instructions: not injected (empty)`;
        } else {
          text = `repo instructions: not injected (${result.dropped})`;
        }
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: { text },
        });
      } catch (err) {
        this.log.warn("stub: repo instructions read failed", {
          run_id: ctx.runId,
          error: String(err),
        });
      }
    }

    // Delivered agent templates (PRD #18 M7/M8): report the claim's template set so
    // a user-scoped template's delivery — after the server's allocation +
    // shared-precedence resolution — is observable in the E2E (the stub runs no lead).
    const agentNames = (ctx.agents ?? []).map((a) => a.name);
    ctx.emit({
      kind: "status",
      agent: "worker",
      payload: {
        text: `agents: ${agentNames.join(", ") || "(none)"}`,
        agents: agentNames,
      },
    });

    // Tool provisioning (PRD #18 M8): exercise the SAME path as the SDK executor
    // (provision-run.ts), against the E2E's stubbed devbox. No packages ⇒ a no-op;
    // a provision failure fails the run, matching the SDK executor. The provisioned
    // env is unused by the stub — the point is to prove the install path end to end.
    if (this.opts.homeDir) {
      const provisionRoot = path.join(
        path.dirname(this.opts.homeDir),
        "provision",
      );
      const { provisionDir } = await provisionRunTools(ctx, {
        provisionRoot,
        homeDir: this.opts.homeDir,
        log: this.log,
        provision: this.opts.provision,
      });
      if (provisionDir) await removeProvisionDir(provisionDir, this.log);
    }

    const isCIFix = ctx.kind === "ci_fix";
    const label = isCIFix
      ? `CI fix on \`${ctx.branch}\``
      : `issue #${ctx.issueIid}`;
    // A ci_fix run can conclude that the failure is not a code problem (PRD #6):
    // the E2E drives that path via the sentinel.
    const notCode =
      isCIFix &&
      (ctx.issueDescription.includes(STUB_NOT_CODE_SENTINEL) ||
        ctx.issueTitle.includes(STUB_NOT_CODE_SENTINEL) ||
        (ctx.pipeline?.failed_jobs ?? []).some((j) =>
          j.log_tail.includes(STUB_NOT_CODE_SENTINEL),
        ));

    // PRD #88 M4: a pre-run clarification, BEFORE the plan gate. Autopilot resolves it
    // without parking (runner.askUser short-circuits on claim.auto_approve), so the
    // same sentinel drives both the human path and the never-parks assertion.
    if (
      ctx.issueDescription.includes(STUB_ASK_SENTINEL) ||
      ctx.issueTitle.includes(STUB_ASK_SENTINEL)
    ) {
      if (ctx.askUser) {
        const verdict = await ctx.askUser([
          {
            question:
              "The stub executor was asked to clarify something before planning. Any answer continues the run.",
            header: "Stub clarification",
            options: [
              { label: "proceed", description: "carry on with the stub plan" },
              {
                label: "proceed differently",
                description: "also carries on — the stub ignores the choice",
              },
            ],
          },
        ]);
        if (verdict.kind === "cancel") throw new Error("run cancelled");
        ctx.emit({
          kind: "answer",
          agent: "lead",
          payload: { answers: verdict.answers },
        });
      } else {
        // Fail OPEN, matching sdk-executor (D-A): a question the worker cannot
        // surface must not kill the run.
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: {
            text: "stub clarification skipped — no askUser is wired for this run",
          },
        });
      }
    }

    // PRD #35 Decision 6b, stub half: a resume PAST an approval that already happened
    // must not ask for it again. Both conditions are required for the same reasons
    // sdk-executor.ts gives at its own `preApproved`: without the plan text there are
    // no instructions to implement, and `planApproved` alone does not imply one.
    //
    // `ctx.sessionId` is deliberately NOT re-checked here, though SdkExecutor does
    // check it (relaxed for seeded, PRD #209; and for a reviewed cross-worker resume,
    // PRD #759 M4). The runner sets ctx.planApproved only when the claim's plan_approved
    // holds AND one of: a surviving session id, the run is SEEDED (PRD #209 D4 row 2), OR
    // it is a PRD #759 M4 provably-reviewed cross-worker resume (plan_approved &&
    // plan_source==='agent' && plan_md present && recovery succeeded). So an "approved but
    // no session" run reaching this branch is either a seeded run — which never had a
    // session to lose — or that reviewed-resume run, whose transcript lived on the original
    // worker and so has no session by construction. The stub correctly relaxes for ANY
    // `planApproved && approvedPlan`, so the reviewed-resume path works here identically to
    // seeded: the stub has no SDK conversation to resume in either case, so a session id
    // would be a proxy for nothing it uses. A dropped-session run that is NOT
    // provably-reviewed (a recovery-failed human-approved run) is still set
    // planApproved=false by the runner and re-plans (D4 row 3), so it never reaches here.
    //
    // Without this the stub re-enters ctx.gatePlan on the resumed run and parks it at
    // awaiting_approval a SECOND time, waiting on a human verdict that the unattended
    // recovery path has no one left to give — measured 2026-07-28 on the M6 e2e, where
    // the sweeper-promoted run went limit_wait -> awaiting_approval with
    // limit_wait_count=1 and sat there until the harness timed out. The class doc above
    // already claims the gate handling "mirrors SdkExecutor's"; this is what makes that
    // true, and the M6 e2e asserts the resulting feed line appears exactly once.
    const preApproved = ctx.planApproved === true && !!ctx.approvedPlan?.trim();

    if (this.opts.planGate && ctx.gatePlan) {
      if (preApproved) {
        // PRD #209: a seeded run's plan was AUTHORED by the user, not resumed from a
        // prior approval — say that plainly so the transcript records the provenance
        // rather than leaving it inferable, and do not mislabel a fresh seeded run as a
        // "resume". A non-seeded pre-approved resume keeps its exact wording (the M6 e2e
        // pins the "skipping the planning turn" substring, which both phrasings carry).
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: {
            text: ctx.seeded
              ? "implementing a user-supplied plan (seeded) — skipping the planning turn and the approval gate"
              : "resuming an already-approved plan — skipping the planning turn and the approval gate",
          },
        });
      } else {
        const planMd = [
          isCIFix
            ? `## Stub CI-fix diagnosis for \`${ctx.branch}\``
            : `## Stub plan for issue #${ctx.issueIid}`,
          ``,
          ...(notCode
            ? [
                `VERDICT: not_code`,
                ``,
                `The failure is an infra/flaky problem, not a code bug (stub diagnosis).`,
              ]
            : [
                `- write a marker file documenting the run`,
                `- commit it on \`${ctx.branch}\``,
              ]),
          ``,
          `Generated by the stub executor to drive the plan-approval gate with`,
          `no live Anthropic session.`,
        ].join("\n");
        // Plan gate (+ revision loop, PRD #41). The stub synthesizes plan text instead
        // of driving a live SDK, so a `revise` verdict appends a version marker to the
        // canned plan and re-gates it — mirroring sdk-executor.ts's revise loop so the
        // E2E can assert on the plan_feedback + plan_revising feed contract. The server
        // enforces PLAN_MAX_REVISIONS at submit time, so the stub needs no local cap; it
        // stays fail-closed via the post-loop guards (only `approve` reaches implement).
        let revisedPlan = planMd;
        let verdict = await ctx.gatePlan(revisedPlan);
        let round = 0;
        let automaticRound = 0;
        while (verdict.kind === "revise") {
          const automatic = verdict.automatic === true;
          if (verdict.automatic === true) {
            if (!Number.isInteger(verdict.round) || verdict.round <= automaticRound || verdict.round > 4)
              throw new TrustedExecutionRefusal("invalid automatic plan revision round");
            automaticRound = verdict.round;
          }
          // Record the reviewer's feedback on the feed BEFORE the next gatePlan flushes
          // the revised plan, so the feed never lags the awaiting_approval re-report —
          // same ordering as the real executor.
          ctx.emit({
            kind: "plan_feedback",
            agent: "worker",
            payload: automatic
              ? { feedback: verdict.feedback, automatic: true, cross_check_round: automaticRound }
              : { feedback: verdict.feedback },
          });
          if (!automatic) round++;
          ctx.emit({
            kind: "plan_revising",
            agent: "worker",
            payload: automatic ? { automatic: true, cross_check_round: automaticRound } : { round },
          });
          revisedPlan = automatic
            ? `${revisedPlan}\n\n(automatic revision ${automaticRound}: applied feedback)`
            : `${revisedPlan}\n\n(revision ${round}: applied feedback)`;
          // Issue #1604: the re-gate settles the revise once the revised plan is persisted.
          verdict = await ctx.gatePlan(revisedPlan, undefined, undefined, automatic ? undefined : verdict.inputId);
        }
        // Fail closed: only an approve may proceed to implement. revise exits the loop
        // above; reject/cancel throw here. `verdict` is now narrowed to `approve` — if a
        // future PlanVerdict variant is added, these lines stop type-checking, forcing it
        // to be handled rather than silently falling through to an unapproved plan.
        if (verdict.kind === "reject")
          throw new PlanRejectedError(verdict.reason, verdict.sourceGateRevision);
        if (verdict.kind === "cancel") throw new Error("run cancelled");
        // Stub implementation is fixed behaviour and does not implement the approved plan text.
        if (verdict.approval === "cross_check" || verdict.approval === "cross_check_exhausted")
          throw new TrustedExecutionRefusal("stub cannot consume checked plan approval");
      }
      if (notCode) {
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: { text: "stub diagnosis: not a code problem" },
        });
        return { branch: ctx.branch, fixVerdict: "not_code" };
      }
      ctx.reportIteration?.(1);
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: { text: "plan approved; implementing" },
      });
    }

    // E2E failure hook: throw AFTER the (auto-)approved plan so the run fails
    // during "implementation", exercising the worker-terminated failure path.
    if (
      ctx.issueDescription.includes(STUB_FAIL_SENTINEL) ||
      ctx.issueTitle.includes(STUB_FAIL_SENTINEL)
    ) {
      throw new Error(
        `stub executor: forced failure (${STUB_FAIL_SENTINEL} sentinel present)`,
      );
    }

    // PRD #35 E2E hook: die on a simulated usage limit, but only on the FIRST
    // attempt. `planApproved` is the discriminator because it is exactly what the
    // server sets once a human approved and the run is resuming — so the resume runs
    // straight through and completes, which is the whole point of the scenario.
    const limitText = `${ctx.issueDescription}\n${ctx.issueTitle}`;
    if (limitText.includes(STUB_LIMIT_SENTINEL) && !ctx.planApproved) {
      const noReset = limitText.includes(`${STUB_LIMIT_SENTINEL}:noreset`);
      // Report a synthetic SDK session id, standing in for the live session exactly
      // as the stub already stands in for usage frames and interleaved streams.
      // Without it runs.session_id stays NULL, the resumed run has no session,
      // plan_approved is unusable, and every resume goes back through the plan gate —
      // so the gate-skip path would be untestable under the stub.
      //
      // Reported HERE rather than at the top of run(), deliberately: onSessionId
      // triggers an extra `running` state report, and doing it unconditionally
      // changed the observable report sequence of EVERY stub run (three existing
      // tests pinned the old sequence and went red). Scoped to the sentinel, an
      // ordinary stub run is byte-identical to before.
      //
      // Derived from the run id so it is stable across a resume of the SAME run.
      ctx.onSessionId?.(`stub-session-${ctx.runId}`);
      throw new LimitReachedError({
        rateLimitType: "five_hour",
        // Omitted for :noreset, which is what sends the server down its exponential
        // fallback rather than the reported-reset branch.
        resetsAtMs: noReset ? undefined : Date.now() + STUB_LIMIT_RESET_MS,
        detail: "stub sentinel",
      });
    }

    // PRD #43 M5: emit a scripted interleaved multi-agent stream so the E2E can
    // assert that persistence + REST replay keep it gapless, ordered, and
    // per-agent attributed — the piece the live SDK would otherwise produce. Emits
    // are synchronous and ordered, so the downstream batcher assigns them a gapless
    // seq run; the trailing "committed" message keeps them mid-stream, not last.
    if (
      ctx.issueDescription.includes(STUB_INTERLEAVE_SENTINEL) ||
      ctx.issueTitle.includes(STUB_INTERLEAVE_SENTINEL)
    ) {
      STUB_INTERLEAVE_STREAM.forEach((frame, i) => {
        // Spread the optional PRD #99 fields only when the frame has them, so a
        // lead frame emits no agentInstance/agentLabel key at all (matching the
        // live mapper, where the lead's null parent_tool_use_id probes to
        // undefined) and the API stores SQL NULL rather than "".
        ctx.emit({
          kind: "text",
          agent: frame.agent,
          ...(frame.instance !== undefined
            ? { agentInstance: frame.instance }
            : {}),
          ...(frame.label !== undefined ? { agentLabel: frame.label } : {}),
          payload: { text: frame.text, step: i + 1 },
        });
      });
    }

    // PRD #47 M6: reproduce a stall / loop / long in-flight tool call so the
    // server-side run-health detector is provable end to end with no live SDK.
    // Gated on the UZI_STUB_* sentinels; a normal run is unaffected.
    await this.simulateHealth(ctx);

    const markerPath = path.join(ctx.worktreePath, "UZI_RUN.md");
    const marker = [
      `# uzi stub run`,
      ``,
      `- run_id: ${ctx.runId}`,
      `- ${label} — ${ctx.issueTitle}`,
      `- branch: ${ctx.branch}`,
      ``,
      `This file is written by the M2 stub executor to prove the claim →`,
      `worktree → work → report loop end to end. M3 replaces it with the`,
      `Claude Agent SDK.`,
      ``,
    ].join("\n");
    await fs.writeFile(markerPath, marker, "utf8");

    // Local commit only. Identity is pinned per-invocation via -c so nothing is
    // written to the worktree's git config, and gpg signing is forced off so a
    // signing config on the host image can't block the commit.
    await this.git(ctx.worktreePath, ["add", "UZI_RUN.md"]);
    // Issue #1742: a re-execution of the same run (resumed from a tracking ref that
    // already carries the marker commit) rewrites an identical marker, so the tree is
    // clean and `git commit` would fail with "nothing to commit". Skip the commit then,
    // like a real agent that finds its work already done; the prior commit is the work.
    const pending = await this.git(ctx.worktreePath, [
      "status",
      "--porcelain",
      "--",
      "UZI_RUN.md",
    ]);
    if (pending.trim() !== "") {
      await this.git(ctx.worktreePath, [
        "-c",
        `user.name=${AGENT_GIT_IDENTITY.name}`,
        "-c",
        `user.email=${AGENT_GIT_IDENTITY.email}`,
        "-c",
        "commit.gpgsign=false",
        "commit",
        "-m",
        `uzi stub: work on ${label}`,
      ]);
    }

    ctx.emit({
      kind: "text",
      agent: "worker",
      payload: { text: "stub work committed locally" },
    });

    // PRD #40 M6: stand in for the live SDK's usage frames — a per-agent (coder)
    // message with per-call usage (Decision 11) and the terminal result frame with
    // cumulative usage + modelUsage (the API folds it into run_usage). Emitted on
    // every stub run, so a normal E2E run carries usage without a sentinel.
    ctx.emit({
      kind: "text",
      agent: "coder",
      payload: {
        text: "coder: implemented the change",
        usage: STUB_CODER_USAGE,
      },
    });
    ctx.emit({
      kind: "status",
      agent: "lead",
      payload: {
        event: "result",
        subtype: "success",
        num_turns: 9,
        duration_ms: 100000,
        total_cost_usd: STUB_RESULT_COST_USD,
        usage: STUB_RESULT_USAGE,
        modelUsage: STUB_RESULT_MODEL_USAGE,
      },
    });

    this.log.info("stub executor committed marker", {
      run_id: ctx.runId,
      branch: ctx.branch,
    });
    return { branch: ctx.branch };
  }

  /**
   * PRD #47 M6 run-health simulation. Reproduces, with no live SDK, the three
   * telemetry shapes the server-side detector keys off, gated on the UZI_STUB_*
   * sentinels in the issue text. A normal run matches none and returns immediately.
   * All pauses are well under the worker's own idle/run timeouts.
   */
  private async simulateHealth(ctx: RunContext): Promise<void> {
    const has = (s: string) =>
      ctx.issueDescription.includes(s) || ctx.issueTitle.includes(s);
    const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
    const override = this.opts.healthPauseMs;
    const stallMs = override ?? STUB_HEALTH_STALL_MS;
    const resumeMs = override ?? STUB_HEALTH_RESUME_MS;
    const loopHoldMs = override ?? STUB_HEALTH_LOOP_HOLD_MS;

    if (has(STUB_STALL_SENTINEL)) {
      // Go quiet past the stall threshold (detector flags `stalled`), then resume:
      // the activity bump self-clears the flag, and the short trailing pause keeps
      // the run running so the clear is observable before it completes.
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: { text: "stub: pausing to simulate a stall" },
      });
      await sleep(stallMs);
      ctx.emit({
        kind: "status",
        agent: "worker",
        payload: { text: "stub: resuming after the pause" },
      });
      await sleep(resumeMs);
      return;
    }

    if (has(STUB_OUTBOX_SENTINEL)) {
      // PRD #1391 M5: emit a STEADY STREAM of status frames over a bounded window so the
      // e2e can stop the api mid-run. The batcher spills the frames produced during the
      // outage to the durable outbox and replays them in order once the api returns; the
      // run stays alive and producing across the whole outage window (unlike the one-shot
      // health pauses above). Tick interval + count are tunable so a unit test shrinks the
      // stream to run instantly; the e2e leaves the STUB_OUTBOX_* defaults.
      //
      // PRD #1391 Run B M6 (e2e ONLY): the api-outage-outbox phase (52) additionally drives
      // the stub run all the way to its TERMINAL inside a bounded outage — the write-ahead
      // terminal-journal + boot-gate-replay cases — which needs a SHORTER stream than the 90s
      // Run A default so the whole stop-api → journal → (restart) → start-api window stays
      // UNDER the phase's raised heartbeat-stale window (the run must not be swept stale
      // mid-outage). UZI_STUB_OUTBOX_TICKS shrinks the stream. It is UNSET in production and in
      // every other e2e run (config.ts never reads it, the shipped compose never passes it, the
      // e2e overlay passes it only when phase 52 exports it), so this is inert everywhere else —
      // the same env-gated-seam discipline UZI_E2E_DROP_ON_SENTINEL uses in runner.ts. A unit
      // test's explicit opts still win over the env.
      const envOutboxTicks = ((): number | undefined => {
        const raw = process.env.UZI_STUB_OUTBOX_TICKS;
        if (raw === undefined || raw.trim() === "") return undefined;
        const n = Number(raw);
        return Number.isInteger(n) && n > 0 ? n : undefined;
      })();
      const outboxTickMs = this.opts.outboxTickMs ?? STUB_OUTBOX_TICK_MS;
      const outboxTicks = this.opts.outboxTicks ?? envOutboxTicks ?? STUB_OUTBOX_TICKS;
      for (let i = 1; i <= outboxTicks; i++) {
        ctx.emit({
          kind: "status",
          agent: "worker",
          payload: { text: `stub: outbox tick ${i}` },
        });
        await sleep(outboxTickMs);
      }
      // Stub-only E2E barrier: helper startup may outlast the stream. The harness
      // releases this exact run only after stopping the API, never by elapsed time.
      const cutBarrier = ctx.issueDescription.includes("UZI_STUB_OUTBOX_CUT_BARRIER");
      const firstClaimBarrier = ctx.issueDescription.includes("UZI_STUB_OUTBOX_FIRST_CUT_BARRIER");
      if (firstClaimBarrier && (!Number.isSafeInteger(ctx.claimGeneration) || ctx.claimGeneration! < 1))
        throw new Error("invalid stub outbox barrier claim generation");
      if (cutBarrier || (firstClaimBarrier && ctx.claimGeneration === 1)) {
        await waitForStubOutboxCut(ctx.runId, ctx.signal, () => {
          ctx.emit({ kind: "status", agent: "worker", payload: { text: "stub: outbox waiting for API cut" } });
        });
      }
      return;
    }

    if (has(STUB_LOOP_SENTINEL)) {
      // Emit the SAME tool call four times, each with its result (so none is "in
      // flight"): the detector's window hash counts four identical calls → looping.
      // Hold briefly so a sweep tick catches it before the run completes.
      for (let i = 0; i < 4; i++) {
        const id = `stub-loop-${i}`;
        ctx.emit({
          kind: "tool_use",
          agent: "worker",
          payload: { id, name: "Bash", input: { command: "go test ./..." } },
        });
        ctx.emit({
          kind: "tool_result",
          agent: "worker",
          payload: {
            tool_use_id: id,
            content: "same failing output",
            is_error: true,
          },
        });
      }
      await sleep(loopHoldMs);
      return;
    }

    if (has(STUB_HOLD_SENTINEL)) {
      // PRD #1390 M4: hold the run OPEN in `running` for the whole outage/readoption window.
      // One unmatched tool_use keeps the newest message an in-flight call, so `stalled` stays
      // SUPPRESSED (working, not stuck) exactly like the INFLIGHT sentinel — but the wait is
      // long AND abort-aware: it resolves the moment ctx.signal aborts (a cancel or worker
      // shutdown), so a case's cleanup `cancel` frees the worker slot promptly instead of
      // pinning it for the full ceiling. Close the tool out on exit so a non-aborted end (the
      // ceiling elapsed) still lets the run complete cleanly.
      const holdMs = override ?? STUB_HEALTH_HOLD_MS;
      const id = "stub-hold-0";
      ctx.emit({
        kind: "tool_use",
        agent: "worker",
        payload: { id, name: "Bash", input: { command: "sleep infinity" } },
      });
      await new Promise<void>((resolve) => {
        const sig = ctx.signal;
        const timer = setTimeout(finish, holdMs);
        function finish(): void {
          clearTimeout(timer);
          sig?.removeEventListener("abort", finish);
          resolve();
        }
        if (sig?.aborted) return finish();
        sig?.addEventListener("abort", finish, { once: true });
      });
      ctx.emit({
        kind: "tool_result",
        agent: "worker",
        payload: { tool_use_id: id, content: "hold released", is_error: false },
      });
      return;
    }

    if (has(STUB_INFLIGHT_SENTINEL)) {
      // Emit ONE tool call and hold it OPEN (no result) past the stall threshold:
      // the newest message is an unmatched tool_use, so `stalled` is SUPPRESSED —
      // the run is working, not stuck. Close it out afterwards so the run completes.
      const id = "stub-inflight-0";
      ctx.emit({
        kind: "tool_use",
        agent: "worker",
        payload: { id, name: "Bash", input: { command: "make provision" } },
      });
      await sleep(stallMs);
      ctx.emit({
        kind: "tool_result",
        agent: "worker",
        payload: {
          tool_use_id: id,
          content: "provision finished",
          is_error: false,
        },
      });
      return;
    }
  }

  private async git(cwd: string, args: string[]): Promise<string> {
    // Run AS the RUNNER uid (PRD #51 M5), mirroring GitCache.runGitAsRunner. The stub
    // commits into `ctx.worktreePath`, which under (b) is the RUNNER-owned clone (the
    // agent's checkout+commit tree — runner.ts wires runnerClone.path here). The real
    // SDK agent already commits there as `runner` (via runnerSpawn), so its git euid
    // matches the runner-owned store; the stub must too. A worker-uid git here hits
    // `fatal: detected dubious ownership` on the runner tree — and papering over it with
    // `safe.directory=*` would write worker-owned objects into a runner store (ownership
    // drift, diverging from the real path), so we run-AS-runner via runnerCommand instead.
    //
    // Env is gitEnv()'s REPLACEMENT env (M10 discipline: no process.env spread, so the
    // join token / API URL are absent by construction), with the RUNNER PATH + the
    // runner's private 0700 TMPDIR overriding the worker's (else the setpriv child would
    // inherit the worker's owner-only /tmp/uzi-worker and git scratch would EPERM).
    // Commit identity rides the caller's `-c` flags, which survive the setpriv `--`
    // passthrough. Single-uid (#58 / no split): runnerCommand is a passthrough and
    // runnerPath/runnerTmpdir fall back to the ambient PATH/TMPDIR — a plain git.
    //
    // issue #1783 (R4): NOT worker-marked. This is the stub's stand-in for the agent's own git
    // (`add`/`commit` in the clone), and such a git runs whatever filter/driver the clone's
    // agent-writable `.git/config` + `.gitattributes` name, so anything it leaks must stay
    // reapable (in scope by cwd). It runs inside the stub's run() body, awaited to completion
    // before run() returns, so it never overlaps the post-run quiescence scan anyway.
    const env: NodeJS.ProcessEnv = unmarkedSpawnEnv({ ...gitEnv(), PATH: runnerPath() });
    const tmp = runnerTmpdir();
    if (tmp) env.TMPDIR = tmp;
    const wrapped = runnerCommand("git", ["-C", cwd, ...args]);
    const { stdout } = await execFileAsync(wrapped.command, wrapped.args, {
      env,
      timeout: 60_000,
    });
    return String(stdout);
  }
}

/** Read back the skill directory names actually materialized under a plugin dir
 *  (`<pluginPath>/skills/<name>/`), sorted. This reflects what is ON DISK, so the
 *  E2E asserting on it proves the plugin was truly synthesized (not just that the
 *  claim carried the names). Missing dir ⇒ no skills. */
async function readPluginSkillNames(pluginPath: string): Promise<string[]> {
  try {
    const entries = await fs.readdir(path.join(pluginPath, "skills"), {
      withFileTypes: true,
    });
    return entries
      .filter((e) => e.isDirectory())
      .map((e) => e.name)
      .sort();
  } catch {
    return [];
  }
}
