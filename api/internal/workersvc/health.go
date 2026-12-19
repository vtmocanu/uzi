package workersvc

// Run-health detector (PRD #47). Called once per sweep tick, it computes a
// non-terminal, self-clearing flag for every run in a flaggable status from
// telemetry already in Postgres, and writes it through the single SetRunHealth
// writer. It NEVER kills a run — the existing RUN_TIMEOUT / idle / iteration caps
// remain the only liveness backstops; this is early warning only. It is also
// deliberately NOT a guardrail: a hostile worker can suppress `stalled` with junk
// messages or evade `looping` by varying inputs, but it cannot forge health state
// (these columns are sweeper-written server-side) or touch another user's runs.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/usagereserve"
)

// ReasonWorkersUpgrading is shared with fleet.capacity's stored-reason confirmation.
const ReasonWorkersUpgrading = "your workers are finishing their current runs before an upgrade; this run starts after"

// WorkerEligibilityForHealth composes current worker eligibility using the claim configuration.
func (s *Service) WorkerEligibilityForHealth(ctx context.Context, now time.Time, runID uuid.UUID) (store.CountOnlineWorkersClaimableForRunRow, error) {
	return s.workerEligibilityForHealth(ctx, now, runID, s.capabilityAwareOn(ctx))
}

func (s *Service) workerEligibilityForHealth(ctx context.Context, now time.Time, runID uuid.UUID, capAware bool) (store.CountOnlineWorkersClaimableForRunRow, error) {
	return s.workerEligibilityForHealthAssumingEvalScreen(ctx, now, runID, capAware, false)
}

func (s *Service) workerEligibilityForHealthAssumingEvalScreen(ctx context.Context, now time.Time, runID uuid.UUID, capAware, assumeScreen bool) (store.CountOnlineWorkersClaimableForRunRow, error) {
	allowlist := []uuid.UUID{}
	if s.dockerAllowlist != nil {
		var err error
		allowlist, err = s.dockerAllowlist.DockerRepoAllowlist(ctx)
		if err != nil {
			return store.CountOnlineWorkersClaimableForRunRow{}, err
		}
	}
	if allowlist == nil {
		allowlist = []uuid.UUID{}
	}
	// PRD #4212: the live lease, one read per detector call; a failed read fails the call.
	lease, err := s.currentEphemeralLease(ctx)
	if err != nil {
		return store.CountOnlineWorkersClaimableForRunRow{}, err
	}
	return s.q.CountOnlineWorkersClaimableForRun(ctx, store.CountOnlineWorkersClaimableForRunParams{
		RunID:                    runID,
		AssumeOrgEvalScreen:      assumeScreen,
		HeartbeatCutoff:          pgconv.Time(now.Add(-s.p.WorkerHeartbeatStale)),
		AffinityCutoff:           pgconv.Time(now.Add(-s.p.WorkerAffinityCeiling)),
		StaleRequeueCutoff:       StaleRequeueCutoff(now, s.p.WorkerStaleRequeueGrace),
		CrossCheckEvaluatedAt:    pgconv.Time(now),
		CrossCheckAffinityCutoff: pgconv.Time(now.Add(-s.p.WorkerAffinityGrace)),
		DockerRepoAllowlist:      allowlist,
		WorkerDockerEnabled:      s.effectiveDockerTier,
		CapabilityAware:          capAware,
		CodexCuratedModels:       codexCuratedModelsSlice(),
		EphemeralLease:           LeaseInterval(lease),
	})
}

// Settings is the narrow read surface the health detector needs from the instance
// settings cache (PRD #47 Decision 5). *settings.Cache satisfies it; tests use a
// small fake. Declared here rather than importing settings' concrete type so
// workersvc keeps no dependency on that package.
type Settings interface {
	HealthEnabled(ctx context.Context) (bool, error)
	HealthStallSeconds(ctx context.Context) (int, error)
	// HealthToolCallSeconds is how long the oldest open lead tool call may stay in
	// flight on a quiet run before it is flagged stalled (issue #2046). It is also,
	// together with the stall threshold, the silence threshold for an open delegation
	// (issue #3950). 0 disables both arms.
	HealthToolCallSeconds(ctx context.Context) (int, error)
	HealthNearTimeoutPct(ctx context.Context) (int, error)
	HealthQueuedSeconds(ctx context.Context) (int, error)
	HealthApprovalSeconds(ctx context.Context) (int, error)
	// HealthNudgeCooldownSeconds bounds how often a single run may DM its owner
	// (PRD #47 M4). 0 means no cooldown (nudge on every ok→flagged transition).
	HealthNudgeCooldownSeconds(ctx context.Context) (int, error)
	// RunExtensionCapSeconds is the PER-REQUEST maximum of extra wall-clock time an owner may
	// grant a run in one Extend (PRD #1189 M1, #2735; the total is bounded only by
	// MaxRunWallSeconds); 0 disables extending. It rides this run-health-card
	// reader (the setting lives in that admin card and is served by the same *settings.Cache)
	// so the `extend` SubmitInput branch can enforce the maximum; the health detector itself does
	// not read it.
	RunExtensionCapSeconds(ctx context.Context) (int, error)
}

// Health flag values. These mirror the CHECK constraint on runs.health; keep them
// in sync with migrations 00057, 00377 and 00460.
const (
	healthOK                     = "ok"
	healthStalled                = "stalled"
	healthLooping                = "looping"
	healthSlow                   = "slow"
	healthWaitingWorker          = "waiting_worker"
	healthWaitingAccountCooldown = "waiting_account_cooldown"
	healthApprovalIdle           = "approval_idle"
	// healthPublicationWithheld (issue #4257) is a running run whose worker reported that
	// checkpoint publication is withheld by a secret-scan restriction.
	healthPublicationWithheld = "publication_withheld"
)

// Reason templates. FIXED, server-controlled strings: they never carry a tool name,
// a tool input, or repo content (run_messages are secret-scrubbed by the worker but
// NOT scrubbed of repo content — Decision 4), and never a live duration (the UI
// recomputes elapsed from health_since, so a stored duration would go stale). The
// owner sees these; non-owners never see the reason at all (owner-gated in M3).
const (
	reasonStalled         = "the agent stopped sending updates"
	reasonLooping         = "the agent keeps repeating the same action"
	reasonNearTimeout     = "this run is close to its wall-clock timeout and will be stopped when it reaches it"
	reasonApprovalIdle    = "waiting for the plan to be approved"
	reasonVaultLocked     = "your vault is locked, so this run can't start"
	reasonNoWorker        = "no worker is online to pick up this run"
	reasonWaitingWorker   = "waiting for a worker to pick up this run"
	reasonForgeOriginWait = "waiting for worker forge-origin cooldown or recovery trial; heartbeat online does not prove forge reachability"
	// reasonHandoffSetup (PRD #400 Decision 6 / issue #1367) is the honest queued reason
	// for an UNDISPATCHED task (handoff) run — one whose uzi/task/<id> branch push or
	// dispatch has not yet landed, so dispatched_at is still NULL. ClaimRun never offers
	// such a run (its claim clause is kind<>'task' OR dispatched_at IS NOT NULL), so NO
	// worker gap is the cause and reasonWaitingWorker would be a lie. Same fixed-string
	// contract as its siblings — server-controlled, no tool name, no repo content, no
	// live duration — and maps to the SAME healthWaitingWorker enum (no migration —
	// runs.health_reason is free text). The sweeper (SweepTaskNeverDispatched) expires
	// the run to 'failed' with a terminal failure_reason after DispatchGrace.
	reasonHandoffSetup = "handoff setup has not finished"
	// reasonMaintenance (PRD #3454) is the honest queued reason for a run the instance intake pause
	// holds (fn_instance_intake_paused() and the run not admitted by
	// fn_run_admitted_during_intake_pause): ClaimRun matches no row for it, so no worker gap is the
	// cause. Same fixed-string contract and healthWaitingWorker enum as its siblings.
	reasonMaintenance = "waiting: uzi is in maintenance mode"
	// reasonWakingFromHibernation (PRD #4205 M6) is emitted for a queued run whose recorded wake
	// (hibernation_wakes) names a worker that is waking and has not failed its wake. It is an
	// expected, transient wait mapped to the healthWaitingWorker enum like its siblings, with its
	// per-run Slack nudge suppressed (the state is still written and broadcast), so it never
	// escalates by itself: once the sweeper stamps wake_error (the wake outlived WorkerWakeTimeout)
	// the run falls through to the ordinary queued reasons. Fixed string, no worker name.
	reasonWakingFromHibernation = "your worker is waking from hibernation"
	// reasonStaleRequeuePinPrefix opens both expected owner-hold reasons: stale requeue
	// (#2705) and draining or maintenance (#3000). Unlike its fixed
	// siblings they embed values (the deadline and the worker name). isStaleRequeuePinReason
	// matches their fixed segments; ListWaitingWorkerRuns and ListOwnersWaitingNoCapacity carry
	// the same literal in SQL (pinned in sync by a workersvc test,
	// TestStaleRequeuePinPrefixMatchesListWaitingWorkerRunsSQL). The fixed previous-worker
	// segment and terminal suffixes distinguish both holds from the code cross-check wait.
	reasonStaleRequeuePinPrefix = "waiting until "
	// reasonAllWorkersBusy (PRD #216) distinguishes a saturated fleet from an idle
	// queue: every online worker is at its advertised run-lane cap, so this run is
	// waiting for a SLOT to free — not for a worker to come online — and the
	// fleet-aware claim (migration 00113) may be deferring it to a peer that is itself
	// full. Maps to the SAME healthWaitingWorker enum (no migration owed —
	// runs.health_reason is free text, only runs.health is CHECK-constrained). A NEW
	// const rather than reusing reasonWaitingWorker so the message tells the owner
	// "add capacity" apart from "start a worker".
	reasonAllWorkersBusy = "all your workers are busy; this run is waiting for a free slot"
	// reasonPersistFailing is the PRD #108 M4 reason: the run's messages cannot be
	// written, so the agent keeps re-sending them. Same contract as its siblings —
	// fixed, server-controlled, no tool name, no repo content, no live duration.
	//
	// It names the MECHANISM rather than the symptom: the incident reported a bare
	// wall-clock delay for a run that was neither behind nor working, so the fix was to
	// describe what actually went wrong (updates can't be saved). No migration is owed —
	// runs.health_reason is plain text with no CHECK (00057), and only runs.health is
	// constrained, where 'looping' already exists.
	reasonPersistFailing = "the agent's updates can't be saved, so it keeps resending them"
	// reasonVerdictUndelivered is issue #182's reason: the owner answered the approval
	// gate and the worker has not acted on it yet. Same contract as its siblings — no
	// tool name, no repo content, no live duration.
	//
	// A NEW const rather than a reuse of reasonWaitingWorker, despite both mapping to
	// the healthWaitingWorker enum: that one ("waiting for a worker to pick up this
	// run") belongs to the queued arm and describes an UNCLAIMED run, while this
	// describes a run whose worker already holds it. "response" rather than "approval"
	// or "revision" so one string covers all four verdict kinds without leaking which
	// decision the owner made.
	reasonVerdictUndelivered = "the worker hasn't picked up your response yet"
	// reasonDeprioritized / reasonRestored are PRD #320 D9's queued reasons for a run
	// the kind-derived priority DEMOTED (kind ∈ {judge, self_improve}, no manual
	// override, not yet past the background grace): to its owner it must read as
	// deliberately YIELDING to interactive work, not as stuck. Once the run ages past
	// the grace (D4 fail-open), fn_run_priority_class flips it to `restored` and the
	// reason says it is no longer yielding. Same contract as the siblings — fixed,
	// server-controlled, no tool name, no repo content, no live duration — and both map
	// to the SAME healthWaitingWorker enum so the "stuck for Xm" health_since logic and
	// everything downstream (slacksvc, web badge, CLI) keep their shape; only the
	// owner-visible reason string differs.
	reasonDeprioritized = "deprioritized — yields to interactive work"
	reasonRestored      = "priority restored — no longer yielding"
	// Shared by admin health presentation; the persisted worker wording stays fixed.
	ReasonDeprioritized    = reasonDeprioritized
	ReasonPriorityRestored = reasonRestored
	// reasonNoEligibleWorker (PRD #84 M3) is emitted for a queued run whose
	// required_capabilities are not a subset of ANY online worker's effective caps —
	// distinct from reasonNoWorker (no worker online at all) and reasonAllWorkersBusy
	// (a capable worker exists but is at its slot cap). Maps to the SAME
	// healthWaitingWorker enum (no migration — runs.health_reason is free text). Gated
	// by KeyCapabilityAwareScheduling: when the flag is off this reason is never emitted.
	reasonNoEligibleWorker = "no online worker can run this — it needs a capability none of your workers has; provision a capable worker"
	// reasonNoCompletionCapableWorker (PRD #1226 M1) is emitted for an INTERLOCKED queued run
	// (completion_contract_version set) whose owner has NO online worker self-reporting the
	// 'completion_interlock_v1' protocol capability. Distinct from reasonNoEligibleWorker: that
	// is an ordinary required_capabilities gap an owner CAN override or the kill-switch CAN
	// neutralize, whereas the completion-protocol clause is NON-BYPASSABLE (ClaimRun's dedicated
	// `'completion_interlock_v1' = ANY(worker_protocol_caps)` clause, outside fn_worker_can_claim
	// and the capability-aware flag), so an interlocked run in an all-legacy fleet is genuinely
	// unclaimable until a protocol-capable worker comes online. Maps to the SAME
	// healthWaitingWorker enum (no migration — runs.health_reason is free text). NOT gated by the
	// interlock switch: a run that IS interlocked stays subject to the claim clause regardless of
	// the flag, so the reason reflects the run's actual state. With the switch ON by default
	// (#1626) every new unseeded Claude or Codex issue run is interlocked, so this fires
	// whenever such a run's owner has no protocol-capable worker online.
	reasonNoCompletionCapableWorker = "no online worker implements the completion interlock (completion_interlock_v1); provision a capable worker"
	// reasonNoCIConfigGuardCapableWorker (PRD #2865) is emitted for a GUARDED queued run
	// (runs.ci_config_guard, a default-branch CI repair) whose owner has NO online worker
	// self-reporting 'ci_config_guard_v1'. Like reasonNoCompletionCapableWorker it names a
	// NON-BYPASSABLE block: ClaimRun's standalone guard clause sits outside fn_worker_can_claim,
	// required_capabilities and the capability-aware kill-switch, so an all-old-image fleet
	// leaves the run queued until a worker that enforces the guard comes online.
	// reasonNoIssueKeyCapableWorker (PRD #4173) is emitted for a queued run on a LINKED repo
	// whose owner has no online worker self-reporting 'issue_key_v1': ClaimRun's standalone
	// issue_key clause can never be satisfied until a worker that renders references by
	// issue_key (and never closes #<iid>) comes online.
	// reasonNoRunEnvCapableWorker (PRD #4416 M2/M4) is emitted for a queued lead-lane run that
	// receives repo or user variables (an effective variable, or a secret delivery receipt) whose
	// owner has no online worker satisfying ClaimRun's standalone run_env clause ('run_env_v2', or
	// 'run_env_v1' when no user-scope variable is effective): it can never be satisfied until a
	// worker that injects the variables comes online.
	reasonNoRunEnvCapableWorker             = "no online worker supports run environment variables: repo variables need a worker reporting run_env_v1, and user-level variables need one reporting run_env_v2 (a current worker image); both need the two-uid worker split (UZI_UID_SPLIT, or UZI_WORKER_UID_SPLIT on hosted workers)"
	reasonNoIssueKeyCapableWorker           = "no online worker renders linked issue references (issue_key_v1); upgrade a worker"
	reasonNoCIConfigGuardCapableWorker      = "no online worker enforces the CI-config push guard (ci_config_guard_v1); provision a capable worker"
	reasonNoRepoAgentSourceCapableWorker    = "no regular online worker accepting new intake reads repo agents at a recorded default-branch revision (repo_agent_source_v1); upgrade a worker"
	reasonNoAgentSourceRequestCapableWorker = "no regular online worker accepting new intake honours the run's requested agent source (agent_source_request_v1); upgrade a worker"
	// reasonNoRepoAgentSourceAndRequestCapableWorker (issue #4005) is emitted when each of the two
	// reasons above is satisfied by some worker but no single worker satisfies both.
	reasonNoRepoAgentSourceAndRequestCapableWorker = "no single regular online worker accepting new intake supports both repo agent sources (repo_agent_source_v1) and the requested agent source (agent_source_request_v1); upgrade a worker"
	// reasonNoCodexCapableWorker (PRD #1332 M5A, D3) is emitted for a CODEX-INDICATING queued run
	// (harness='codex', or a surviving M1 binding sentinel) whose owner has NO online worker
	// advertising the 'codex_harness_v1' protocol capability. Like reasonNoCompletionCapableWorker
	// it names a NON-BYPASSABLE block: ClaimRun's dedicated Codex clause sits outside
	// fn_worker_can_claim, required_capabilities, ClearRunRequiredCapabilities and the
	// capability-aware kill-switch, so a Codex-indicating run in an all-incapable fleet is genuinely
	// unclaimable until a worker that passed the Codex runtime probe comes online. The prose is the
	// D3-fixed user-visible text. In M5A only internal test-only Codex rows exist, so this rung is
	// reachable only for them (no public origin can create a Codex run yet). Maps to the SAME
	// healthWaitingWorker enum (no migration — runs.health_reason is free text).
	reasonNoCodexCapableWorker = "no Codex-capable worker is online"
	// reasonNoProviderCapableWorker (PRD #4320 module 5) is emitted for a PROVIDER-BOUND queued run
	// (runs.model_provider_key_mode set) whose owner has NO online worker advertising the
	// provider protocol for the frozen engine (plus the Codex harness/runtime on that same worker).
	// Like reasonNoCodexCapableWorker it names a
	// NON-BYPASSABLE block: ClaimRun's dedicated provider clause sits outside fn_worker_can_claim,
	// required_capabilities and the capability-aware kill-switch, so the run waits until a worker that
	// supports that engine's provider claims comes online. Claude provider execution is activated
	// (#4505); Codex advertisement remains gated on completed delivery. The hosted worker fleet
	// is pinned separately from the app tier. Maps to the SAME healthWaitingWorker enum
	// (runs.health_reason is free text).
	reasonNoProviderCapableWorker = "no worker that supports model providers is online"
	// reasonNoProviderJudgeCapableWorker (PRD #4322 M1a) replaces it for a provider-bound Claude
	// JUDGE: such a judge needs claude_provider_judge_v1 on top of claude_provider_v1 (the claim
	// clause counted by CountOnlineWorkersSatisfyingProvider with Kind), so a fleet that only
	// supports ordinary provider runs still leaves the judge queued, and this names why.
	reasonNoProviderJudgeCapableWorker = "no worker that supports provider judges (claude_provider_judge_v1) is online"
	// reasonNoCodexProviderJudgeCapableWorker (PRD #4574 M1) is the Codex twin: a provider-bound
	// Codex JUDGE needs codex_provider_judge_v1 on top of the Codex provider trio and
	// codex_provider_v1, so a fleet supporting only ordinary Codex provider runs leaves it queued.
	reasonNoCodexProviderJudgeCapableWorker = "no worker that supports Codex provider judges (codex_provider_judge_v1) is online"
	// reasonNoCodexProviderOperatorCapableWorker (PRD #5028 D4) names the one missing capability of an
	// organization-funded (operator_key) Codex run on any lane: the owner has a worker that satisfies the
	// run's ordinary Codex provider protocol (including the judge or checker clause for those kinds) but
	// none advertising codex_provider_operator_v1, the mark of a build carrying the provider-key screening of
	// issue #4947. It is emitted only after a re-count with the mode unset finds such a worker, so a fleet
	// that is missing more than this capability keeps today's judge, job or generic reason.
	reasonNoCodexProviderOperatorCapableWorker = "no worker that supports organization-funded Codex providers (codex_provider_operator_v1) is online"
	reasonNoOrganizationEvalOutputGuardWorker  = "no worker that screens organization-funded Codex eval output (codex_provider_operator_eval_v1) is online"
	// reasonNoProviderEffortCapableWorker (issue #5115 D5) names the one missing capability of a provider-bound
	// run whose pinned revision's model_map carries a per-model effort key: the owner has a worker that satisfies
	// the run's ordinary provider protocol but none advertising provider_model_effort_v1. It is emitted only after
	// a re-count with the provider revision unset finds such a worker, so a fleet missing more than this capability
	// keeps the operator, judge, job or generic reason.
	reasonNoProviderEffortCapableWorker = "no online worker supports per-model provider effort"
	// reasonNoProviderJobCapableWorker (PRD #4322 M1b) is the job counterpart: a provider-bound JOB
	// needs claude_provider_job_v1 (and claude_provider_v1) on a non-Docker job runner, so a fleet that
	// only supports ordinary provider runs or vendor jobs still leaves it queued, and this names why.
	reasonNoProviderJobCapableWorker = "no worker that supports provider jobs (claude_provider_job_v1) is online"
	reasonNoCurrentCodexRuntime      = "no worker with the current Codex runtime is online; waiting for the worker roll"
	// reasonNoCustomCodexCapableWorker (PRD #1551 M4, D6) is emitted for a CUSTOM-Codex-root queued
	// run (harness='codex', not task-review/judge/chat, whose effective worker-root model is a
	// non-curated id) whose owner has NO online worker advertising BOTH 'codex_harness_v1' AND
	// 'codex_custom_model_v1'. Like reasonNoCodexCapableWorker it names a NON-BYPASSABLE block:
	// ClaimRun's dedicated custom-Codex clause sits outside fn_worker_can_claim,
	// required_capabilities and the capability-aware kill-switch, so a custom-root run in a fleet of
	// codex_harness_v1-only workers is genuinely unclaimable until a passthrough-capable worker comes
	// online (rather than silently running Astra). Placed one rung below the plain Codex-harness rung
	// so the more general "no Codex-capable worker" reason keeps precedence when the fleet has no
	// Codex worker at all. Maps to the SAME healthWaitingWorker enum (runs.health_reason is free text).
	reasonNoCustomCodexCapableWorker = "no worker supporting custom Codex models is online"
	// reasonNoPhaseModelsCapableWorker (PRDs #3252/#3253) is emitted for a queued lead-lane run whose
	// owner has a planning value set and has NO online worker advertising the harness's phase-models capability:
	// ClaimRun's phase-models clause can never be satisfied until a current worker comes online.
	reasonNoPhaseModelsCapableWorker     = "no worker supporting separate planning settings is online"
	reasonNoCodexCompletionCapableWorker = "no online worker implements the Codex completion interlock (codex_completion_interlock_v1); provision a capable worker"
	// reasonNoJobCapableWorker (PRD #1908, D-A) is emitted for a queued kind='job' run whose owner has
	// NO online non-docker worker advertising the 'job_runner_v1' protocol capability. Like
	// reasonNoCodexCapableWorker it names a NON-BYPASSABLE block: ClaimRun's dedicated job clause sits
	// outside fn_worker_can_claim, required_capabilities and the capability-aware kill-switch, so a
	// job in a fleet of old-image or docker-only workers is unclaimable until a job-capable worker
	// comes online. PRD #1909 M1: a job stamped with runs.job_protocol additionally needs
	// 'job_files_v1', so the text names both. Maps to the SAME healthWaitingWorker enum (runs.health_reason is free text).
	reasonNoJobCapableWorker              = "no online worker supports jobs (job_runner_v1, job_files_v1); update or provision a non-Docker worker"
	reasonNoCrossCheckCapableWorker       = "no online worker supports plan cross-check (cross_check_v1); update or provision a capable worker"
	reasonNoCrossCheckRoundsCapableWorker = "no online worker supports plan cross-check rounds (cross_check_rounds_v1); update or provision a capable worker"
	reasonNoCrossCheckPinCapableWorker    = "no online worker supports pinned plan cross-check (cross_check_pins_v1); update or provision a pin-aware worker"
	// reasonNoCrossCheckCodexLeadCapableWorker (PRD #2460) is emitted for a queued Claude
	// plan-checker child (it checks a Codex lead) when the only capability the owner's fleet
	// lacks is cross_check_codex_lead_v1, which ClaimRun requires for that child.
	reasonNoCrossCheckCodexLeadCapableWorker = "no online worker supports Codex-lead plan cross-check (cross_check_codex_lead_v1); update or provision a capable worker"
	// PRD #1230: a semantic-enrolled run's plan-stage checker child needs cross_check_semantic_plan_v1
	// and a semantic-enrolled lead needs completion_semantic_publication_v1; both are ClaimRun
	// clauses outside required_capabilities. A checker with no capable worker stays unclaimable until
	// its deadline, then takes the existing deadline-to-human path (never a structural fallback).
	// reasonNoOwnerSteeringCapableWorker (issue #3841) is emitted for a queued plan-stage checker child
	// whose round froze an owner-steering snapshot while the owner has no online worker advertising
	// cross_check_owner_steering_v1, the hard ClaimRun clause the child carries.
	reasonNoOwnerSteeringCapableWorker       = "Plan cross-check is waiting: no online worker supports owner-steering checks (cross_check_owner_steering_v1). Workers pick it up when they next roll while idle; until one does, the check falls back to the human plan gate at its deadline."
	reasonNoSemanticPlanCheckerCapableWorker = "no online worker supports semantic plan cross-check (cross_check_semantic_plan_v1); update or provision a capable worker"
	reasonNoSemanticPublicationCapableWorker = "no online worker supports semantic completion publication (completion_semantic_publication_v1); update or provision a capable worker"
	// reasonWaitingIsolatedLane (PRD #1906 M5) is the queued reason for a PROFILE-BOUND run: only
	// a worker the api provisions into the isolated lane can claim it (ClaimRun's two-way lane
	// clause), so no ordinary worker reason applies. Maps to the SAME healthWaitingWorker enum.
	reasonWaitingIsolatedLane = "waiting for an isolated research-lane worker to pick up this run"
	// reasonIsolatedLaneNeedsDocker (PRD #1906 M5) is the queued reason for a profile-bound run
	// that requires docker: the lane never gets a DinD sidecar, so the provisioner never gives
	// it a worker (ListIsolatedQueuedRunsForEphemeral excludes it) and it can never be claimed.
	reasonIsolatedLaneNeedsDocker = "this research run requires docker, which isolated research-lane workers never have, so no worker can run it"
	// reasonIsolatedLaneProvisioningOff (PRD #1906 M5) is the queued reason for a profile-bound
	// run while the instance ephemeral-worker kill-switch is off: the provisioner is the only
	// source of lane workers and it provisions nothing with the switch off, so the run waits
	// until an admin enables ephemeral workers.
	reasonIsolatedLaneProvisioningOff = "this research run needs an isolated research-lane worker, but ephemeral worker provisioning is turned off on this instance; an admin must enable it"
	// reasonIsolatedLaneNotEnabled (issue #1965) is the queued reason for a profile-bound run on
	// a deployment that did not enable the isolated research lane: the provisioner creates no
	// lane worker there, so the run can never be claimed whatever the kill-switch says.
	reasonIsolatedLaneNotEnabled = "this research run needs an isolated research-lane worker, but the isolated research lane is not enabled on this instance; an admin must enable it in the deployment"
	// reasonRepoNotDockerAllowedAdmin / reasonRepoNotDockerAllowedMember (PRD #361) are the
	// queued reason for a repo-bearing run that no online worker is eligible to claim because
	// every online worker is a Docker worker and the repo is not on the Docker-worker
	// allowlist (fn_worker_can_claim, migration 00113). Same contract as its siblings — fixed,
	// server-controlled, no tool name, no repo content, no live duration — and both map to the
	// SAME healthWaitingWorker enum (no migration owed; runs.health_reason is free text).
	// Distinct from reasonAllWorkersBusy: allowlisting, not a free slot, unblocks it. The
	// variant is chosen by the run OWNER's is_admin (repoNotDockerAllowedReason), so an admin
	// viewing someone else's run sees the owner's variant, not their own.
	reasonRepoNotDockerAllowedAdmin  = "this repo isn't on the Docker worker repo allowlist, so your Docker workers can't run it; add it under Admin → Workers → Docker worker repo allowlist"
	reasonRepoNotDockerAllowedMember = "this repo isn't on the Docker worker repo allowlist, so your Docker workers can't run it; ask an admin to add it under Admin → Workers → Docker worker repo allowlist"
	// reasonCustodyLimit (PRD #1296 M4, D4) is emitted for a queued run whose OWNER is at
	// the custody-hold admission limit — they hold >= the custody_hold_limit setting's
	// admission-counted open holds (ADR-2445), so ClaimRun's owner-scoped custody-admission clause matches no row and
	// the run stays queued until the owner resolves or discards some unpublished-work
	// archives. Resolved against the SAME predicate the claim gates on
	// (GetCustodyAdmissionForRun's admission-counted holds vs the same custody_hold_limit
	// value the claim read, plus ClaimRun's continuation exemption, issue #1751), so the pill and the
	// claim can never disagree. Maps to the SAME healthWaitingWorker enum (no
	// migration — runs.health_reason is free text). A NEW const, never a reuse of the
	// pool_wait/recovery_wait park reasons (D4): this is an owner-admission block, not a
	// credential-pool or transient-recovery hold, and its fix is archive retry/discard.
	reasonCustodyLimit = "recovery custody capacity is full; retained holds still protect your work; resolve or discard a retained hold to free capacity"
	// reasonCustodyLimitUnavailable (#3150) is emitted for a queued non-cross_check run when the
	// custody_hold_limit setting could not be read this tick. ClaimRun is refused the same way
	// (claimLane fails closed on an unreadable limit), so no custody-gated run is admitted and
	// the honest cause is the instance-wide setting, not the owner's holds or the fleet. Same
	// healthWaitingWorker enum; no nudge (see detectRunHealth).
	reasonCustodyLimitUnavailable = "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Workers settings"
	// reasonCustodyLimitUnavailableLegacy is a compatibility READER only, never emitted: the
	// pre-#4423 wording of reasonCustodyLimitUnavailable, from before the custody hold limit
	// moved to Admin → Workers (#4212). A run row persisted by an older server keeps this text
	// until the next health tick rewrites it, and QueuedReasonPrecedesCodexAdmission must give
	// it the same precedence as the current text. Stored values are not rewritten.
	reasonCustodyLimitUnavailableLegacy = "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Instance settings"
	// reasonCodexAccountUnavailable (PRD #1590 M2, D2) is emitted for a queued Codex subscription
	// run that ClaimRun's account gate excludes: its linked account is quarantined, or a re-login
	// on its alias is in flight or has just linked the same identity with newer material. No
	// worker can clear it, so it is resolved with the other fleet-independent owner-state blocks,
	// ahead of every worker reason. Read from ListActiveRunsForHealth's codex_account_gated, the
	// byte-identical copy of the claim gate, so the pill and the claim use the same predicate. The
	// park_codex_account_unavailable pass normally moves such a run to recovery_wait within a
	// tick or a few; this reason covers the window before it does. Maps to the SAME
	// healthWaitingWorker enum (runs.health_reason is free text).
	reasonCodexAccountUnavailable = "your Codex account is unavailable (quarantined or being re-linked), so this run can't start"
	// reasonOutboxQueued (PRD #1391 M5) replaces the misleading `stalled` reason for a
	// running run whose worker is holding its updates in the durable outbox during an
	// api outage: the agent is working and sending, the frames are simply queued on the
	// worker and will replay once it can reach the api. Without this, the health
	// detector reads the outage silence as `stalled` — the exact wrong signal the
	// outbox exists to prevent. It maps to the SAME healthStalled enum (no migration —
	// runs.health_reason is free text, only runs.health is CHECK-constrained;
	// migration 00057), and applies ONLY while the tracked pending-message depth is
	// non-zero: on the next empty report (the backlog drained) or once the worker's set
	// clears, normal stalled detection resumes. Same fixed-string contract as its
	// siblings — no tool name, no repo content, no live duration.
	reasonOutboxQueued = "the agent's updates are queued on its worker and will replay when it can reach the api"
	// reasonOutcomeUndelivered (issue #1994) flags a running / awaiting_approval run whose
	// outcome is journaled on its worker but has stayed undelivered (the worker re-lists it as
	// terminal_pending on every heartbeat, so its lease renews forever) for
	// pendingOutcomeFlagHeartbeats heartbeat intervals. It maps to the SAME healthStalled enum as
	// reasonOutboxQueued, is a warning only, and never touches the lease or authorizes a reclaim,
	// fail or discard. Same fixed-string contract as its siblings.
	reasonOutcomeUndelivered          = "the run's outcome is journaled on its worker but has not been delivered"
	reasonCodeCrossCheckWaitingSuffix = " for code cross-check"
	reasonPlanCrossCheckWaiting       = "waiting for plan cross-check"
	reasonNoCrossCheckWorker          = "no eligible cross-check worker"
	reasonCrossCheckSlotsBusy         = "waiting for a cross-check slot"
	// reasonLongToolCall (issue #2046) flags a running run whose oldest open lead tool call
	// (delegation dispatches excluded) has been in flight longer than health_tool_call_seconds
	// while the run itself has gone quiet. It maps to healthStalled, NOT healthSlow: slow
	// renders as "near timeout" with a deadline countdown everywhere (PRD #1170), which would
	// be a false statement here. runs.health_reason is free text and only runs.health is
	// CHECK-constrained, so no migration. Same fixed-string contract as its siblings: no tool
	// name, no tool input, no live duration.
	reasonLongToolCall = "a tool call has been in progress longer than the configured threshold"
	// reasonSilentDelegation (issue #3950) flags a running run with an open lead delegation
	// dispatch (Agent / Task tool_use without a result) whose whole run has been quiet for
	// max(health_tool_call_seconds, health_stall_seconds). It maps to healthStalled, advisory
	// only. runs.health_reason is free text, so no migration. Same fixed-string contract as
	// its siblings: no tool name, no tool input, no live duration.
	reasonSilentDelegation = "a delegated subagent has sent no updates for longer than the configured threshold"
)

// pendingOutcomeFlagHeartbeats (issue #1994) is how many worker heartbeat intervals a pending
// outcome must stay listed before reasonOutcomeUndelivered fires. A code constant, like the loop
// thresholds: it describes a mechanism, not an operator preference.
const pendingOutcomeFlagHeartbeats = 4

// pendingOutcomeFallbackInterval is the heartbeat interval assumed when the configured one is
// unset or non-positive.
const pendingOutcomeFallbackInterval = 15 * time.Second

// pendingOutcomeThreshold returns how long a terminal-pending outcome may sit before it is flagged.
func (s *Service) pendingOutcomeThreshold() time.Duration {
	interval := s.p.WorkerHeartbeatInterval
	if interval <= 0 {
		interval = pendingOutcomeFallbackInterval
	}
	return pendingOutcomeFlagHeartbeats * interval
}

// Persistence-failure FLAG thresholds (PRD #108 M4), code constants for the same
// reason loopWindow/loopThreshold are: they describe a mechanism, not an operator
// preference.
//
// They sit strictly BELOW M5's kill thresholds (autoStopStreak/autoStopWindow), and
// detectRunHealth runs before the auto-stop step in Sweep, so the PRD's "health
// first, kill second" ordering holds by construction rather than by timing — the
// flag lands at least three sweep ticks before a kill can.
//
// 5 failures is ~2.5s at the incident's observed ~2 Hz — enough not to be one blip;
// the 10s window rides out a single slow query.
const (
	persistFlagStreak = 5
	persistFlagWindow = 10 * time.Second
)

// Loop-detection window (Decision 4), code constants (not settings): flag when any
// tool call with the same result and success/error status recurs at least
// loopThreshold times among the newest loopWindow tool_use. Only valid,
// unambiguous completed pairs count; unmatched or malformed uses still occupy
// the window. An A/B loop can trip when each call keeps returning the same result.
const (
	loopWindow    = 12
	loopThreshold = 4
)

// toolWindowFetch bounds the per-run tool-window fetch (Decisions 4 & 9). It sits
// above the loop window to leave room for interleaved tool_results. Only fetched
// rows can pair; missing or ambiguous completions do not count toward looping.
const toolWindowFetch = 40

// leadToolWindowFetch bounds the per-run LEAD-lane fetch that answers "is a lead
// tool call in flight?" (Decision 9, issue #1394). Nested subagent rows are excluded
// by the query, so this window is spent on the lead's own calls and lifecycle
// boundaries only. When it fills before a boundary is reached, the rule applies to
// the rows fetched.
const leadToolWindowFetch = toolWindowFetch

// healthThresholds are the per-tick resolved thresholds. A zero duration means the
// signal is disabled (the admin set 0, or a read failed and defaulted to 0).
// nearTimeoutPct is a percentage of the run's effective wall-clock budget (0 =
// disabled): unlike the seconds thresholds it needs no clamp, since a percentage is
// below the run's own deadline by construction (PRD #1170).
type healthThresholds struct {
	stall          time.Duration
	toolCall       time.Duration // issue #2046: 0 disables the long-tool-call arm
	nearTimeoutPct int
	queued         time.Duration
	approval       time.Duration
	// custodyLimit is the custody_hold_limit setting read once for this tick, valid only when
	// custodyLimitOK. The zero value (not OK) means UNAVAILABLE, so a threshold struct built
	// without the read can never be mistaken for a configured or disabled limit (#3150).
	custodyLimit   int32
	custodyLimitOK bool
	// nil means unobserved/failed: retain the exact per-run read. A non-nil
	// set is fresh for this health pass only; omitted owners are below the raw
	// open-hold bound and cannot be blocked by discounted admission.
	custodyOwners map[uuid.UUID]struct{}
}

type healthCustodyOwnerReader interface {
	ListHealthCustodyCandidateOwners(context.Context, store.ListHealthCustodyCandidateOwnersParams) ([]uuid.UUID, error)
}

func (s *Service) healthCustodyOwners(ctx context.Context, runs []store.ListActiveRunsForHealthRow, th healthThresholds) map[uuid.UUID]struct{} {
	reader, ok := s.q.(healthCustodyOwnerReader)
	if !ok || !th.custodyLimitOK || th.custodyLimit <= 0 {
		return nil
	}
	seen := make(map[uuid.UUID]struct{})
	var owners []uuid.UUID
	for _, r := range runs {
		if r.Status != "queued" || r.Kind == "cross_check" || r.Kind == runkind.EvalHoldout {
			continue
		}
		if _, exists := seen[r.UserID]; !exists {
			seen[r.UserID] = struct{}{}
			owners = append(owners, r.UserID)
		}
	}
	if len(owners) == 0 {
		return nil
	}
	rows, err := reader.ListHealthCustodyCandidateOwners(ctx, store.ListHealthCustodyCandidateOwnersParams{OwnerIds: owners, CustodyHoldLimit: th.custodyLimit})
	if err != nil {
		slog.Error("health: prefilter custody owners", "error", err)
		return nil
	}
	candidates := make(map[uuid.UUID]struct{}, len(rows))
	for _, owner := range rows {
		candidates[owner] = struct{}{}
	}
	return candidates
}

// detectRunHealth runs one health pass over every active run and returns the number
// of runs whose flag it wrote (raised, changed, or cleared). Best-effort: every
// failure is logged and skipped, never returned — a health hiccup must not fail the
// sweep. A nil settings disables the detector entirely.
func (s *Service) detectRunHealth(ctx context.Context, now time.Time) int64 {
	if s.healthSettings == nil {
		return 0
	}
	enabled, err := s.healthSettings.HealthEnabled(ctx)
	if err != nil {
		slog.Error("health: read health_enabled", "error", err)
		return 0
	}
	if !enabled {
		return 0
	}
	runs, err := s.q.ListActiveRunsForHealth(ctx, codexCuratedModelsSlice())
	if err != nil {
		slog.Error("health: list active runs", "error", err)
		return 0
	}
	if len(runs) == 0 {
		return 0
	}
	th := s.healthThresholds(ctx)
	th.custodyOwners = s.healthCustodyOwners(ctx, runs, th)
	cooldown := healthDur(s.healthSettings.HealthNudgeCooldownSeconds(ctx))

	var changed int64
	for _, r := range runs {
		target, reason := s.healthTargetFor(ctx, now, r, th)
		// Issue #4507: the draining/maintenance owner hold leaves no trace in the projection once it
		// clears, so a quiet named Codex provenance hold observed under it is persisted as an
		// episode-keyed marker (health_owner_hold_since). ownerHold is clock-bounded, never the
		// pinnable flag alone.
		_, ownerHeld := s.ownerHold(now, r)
		ownerQuiet := isCodexProvenanceHoldReason(reason) && reason != codexProvenanceUnavailableText && ownerHeld
		// Issue #4476: a provenance hold that began inside a quiet window (see quietCodexHold below)
		// keeps the same reason text after the window ends, so the unchanged-reason skip would never
		// nudge it. Once the window has passed and this episode was never nudged, re-evaluate it.
		// Only the named reason can start quiet (the unavailable one nudges on entry), only an
		// episode a window could have covered by time qualifies (quietWindowCoveredEpisode), the
		// window must have ended (quietWindowEnded), and the cooldown gates it here too, so a
		// cooled-down run is not rewritten every tick. Issue #4507: an owner hold the detector observed
		// and committed (health_owner_hold_active, the episode-keyed marker) keeps the ceiling deadline
		// even when the stale grace expired earlier; a hold that began and cleared between two ticks,
		// or whose marker write failed, falls back to the pre-#4507 timing (quietWindowEnded): the
		// stale-grace end when the stale pin covered the episode, otherwise the affinity ceiling.
		quietHoldEnded := r.Health == target && textEq(r.HealthReason, reason) &&
			isCodexProvenanceHoldReason(reason) && reason != codexProvenanceUnavailableText &&
			!s.quietCodexHold(now, r, reason) && s.quietWindowCoveredEpisode(r) && s.quietWindowEnded(now, r) &&
			r.HealthSince.Valid && (!r.HealthNotifiedAt.Valid || r.HealthNotifiedAt.Time.Before(r.HealthSince.Time)) &&
			(cooldown == 0 || !r.HealthNotifiedAt.Valid || now.Sub(r.HealthNotifiedAt.Time) >= cooldown)
		if r.Health == target && textEq(r.HealthReason, reason) && !quietHoldEnded &&
			(target != healthPublicationWithheld || r.HealthSince.Valid && r.PublicationWithheldSince.Valid && r.HealthSince.Time.Equal(r.PublicationWithheldSince.Time)) {
			// The owner hold may begin mid-episode: stamp the marker alone (no other health column, no
			// broadcast, not counted). Guarded by the episode just read, so a changed episode matches
			// zero rows; a failed write falls back to the pre-#4507 timing (stale-grace end if the stale pin
			// covered the episode, else the affinity ceiling).
			if ownerQuiet && !r.HealthOwnerHoldActive && r.HealthSince.Valid && r.HealthReason.Valid {
				if _, err := s.q.MarkRunHealthOwnerHold(ctx, store.MarkRunHealthOwnerHoldParams{
					ID:           r.ID,
					Status:       r.Status,
					Health:       r.Health,
					HealthReason: r.HealthReason,
					HealthSince:  r.HealthSince,
				}); err != nil {
					slog.Error("health: mark owner hold", "run_id", r.ID, "error", err)
				}
			}
			continue // nothing changed — skip the write (and, later, its broadcast)
		}
		// Nudge-worthiness (Decision 7): only the ok→flagged transition (a new
		// episode) DMs the owner, and only if the cooldown has elapsed since the last
		// nudge. The sweeper is the single writer of health_notified_at, so it stamps
		// it here — in the same SetRunHealth write — exactly when it emits a nudge.
		// Issue #2705: a run leaving either expected owner-hold explanation for another flag starts a
		// new episode, as if it came from ok: nudge-eligible again (cooldown still applies) and
		// health_since restamped. Without it a run that stays stuck after the hold would never
		// nudge (its flag was already waiting_worker) and would carry the hold in its "stuck for".
		leftPin := target != healthOK && r.Health == healthWaitingWorker && r.HealthReason.Valid &&
			isStaleRequeuePinReason(r.HealthReason.String) && !isStaleRequeuePinReason(reason)
		// PRD #3454: a run leaving the maintenance hold has health_since restamped so its "stuck for"
		// excludes the pause, but it is NOT nudge-eligible on that tick: the whole backlog leaves the
		// hold at once, and nudging here would burst a Slack DM per run right after the lift. Accepted
		// trade-off (PRD #3454 D12): a run still stuck after the lift is not nudged until it
		// clears to ok and flags again; only that later ok->flagged episode nudges. Carve-out
		// (issue #4162): a run leaving the hold straight into the per-run custody bound
		// (enteredRunBound below) does nudge on that tick, because entry into that bound always
		// nudges, subject to the cooldown.
		leftMaintenance := target != healthOK && r.Health == healthWaitingWorker && r.HealthReason.Valid &&
			r.HealthReason.String == reasonMaintenance && reason != reasonMaintenance
		leftAdmission := target != healthOK && r.Health == healthWaitingWorker && r.HealthReason.Valid &&
			apitypes.IsCodexAdmissionReason(r.HealthReason.String) && !apitypes.IsCodexAdmissionReason(reason)
		leftAccountCooldown := r.Health == healthWaitingAccountCooldown && target != healthWaitingAccountCooldown
		// Only independent faults start an episode directly from account cooldown.
		// Expiry into ordinary silence or approval age stays quiet across the cohort.
		independentFault := reason == reasonPersistFailing || reason == reasonLooping ||
			reason == reasonNearTimeout || reason == reasonOutcomeUndelivered
		// Issue #4162: the per-run hold bound is the run's own condition, unlike the owner-level
		// reasonCustodyLimit that the episode reconciler covers. A run that moves from any other
		// waiting_worker reason into the bound reason starts a new nudge-eligible episode: the
		// owner learns about a bound no earlier DM described. Entry from ok is already covered by
		// the r.Health == healthOK term. A run leaving account cooldown straight into the bound
		// also nudges, by design: entry into the per-run bound always nudges, subject to the
		// cooldown. A run already carrying the bound reason does not
		// re-nudge, and the cooldown term below still applies.
		enteredRunBound := reason == apitypes.ReasonCustodyRunHoldBound &&
			(!r.HealthReason.Valid || r.HealthReason.String != apitypes.ReasonCustodyRunHoldBound)
		// Issue #4257: publication_withheld never nudges itself, so a run leaving it into a real fault
		// (stalled, looping, ...) is a new episode no earlier DM described: nudge-eligible, cooldown applies.
		leftWithheld := r.Health == healthPublicationWithheld && target != healthPublicationWithheld && target != healthOK
		// Issue #4476: the unavailable-provenance hold never resolves on its own, so entering it from
		// any other state nudges (cooldown applies), like entry into the per-run custody bound. The
		// only state-keyed suppression it must beat is leftAdmission below; every other suppression
		// is keyed on a reason or target the unavailable text never matches.
		enteredProvenanceUnavailable := reason == codexProvenanceUnavailableText && !textEq(r.HealthReason, reason)
		nudge := target != healthOK && (r.Health == healthOK || leftPin || leftWithheld || enteredRunBound || enteredProvenanceUnavailable || quietHoldEnded || (leftAccountCooldown && independentFault)) &&
			(cooldown == 0 || !r.HealthNotifiedAt.Valid || now.Sub(r.HealthNotifiedAt.Time) >= cooldown)
		// PRD #1349 M6 (D10): SUPPRESS the per-run Slack nudge for the custody-limit reason. The
		// owner-level custody-episode reconciler (slacksvc) coalesces this crossing into ONE owner
		// DM; a per-run nudge here would ALSO DM the owner once per queued run (the exact spam the
		// episode alert exists to prevent). Only the redundant per-run Slack NUDGE is turned off —
		// the STATE (target + reason) is still written and broadcast below, so the web/CLI custody
		// pill is unchanged. Keyed off the reason (not the enum): the healthWaitingWorker enum
		// carries many reasons and only reasonCustodyLimit defers to the episode reconciler. Because
		// no nudge is emitted, health_notified_at is not stamped for this reason (notifiedAt stays
		// NULL below), so the per-run cooldown is never burned by a deferred custody crossing.
		if reason == reasonCustodyLimit {
			nudge = false
		}
		// #3150: an unreadable custody_hold_limit setting is an instance-wide failure that blocks
		// every owner's claims, not a per-run wait; a "waiting for a worker to pick it up" DM
		// (the enum's nudge head) would be false, and an admin acts on the pill, not a DM storm.
		if reason == reasonCustodyLimitUnavailable {
			nudge = false
		}
		// issue #1367: SUPPRESS the per-run Slack nudge for the undispatched-handoff reason too.
		// reasonHandoffSetup maps onto the healthWaitingWorker enum, and slacksvc keys its nudge
		// HEAD off that enum ("waiting for a worker to pick it up") — which is FALSE of an
		// undispatched task run (ClaimRun never offers it), so a nudge would DM the owner a head
		// that contradicts the honest reason block. slacksvc's own doc block forbids a third
		// reason mirror and prescribes a full health enum (migration + web union + badge) for a
		// third meaning on this enum — out of scope here — so suppress the per-run nudge instead.
		// The STATE (waiting_worker + reasonHandoffSetup) is still written and broadcast below, so
		// the web/CLI board reason is unchanged; the actionable signal is the sweeper's terminal
		// failure after DispatchGrace, not a "waiting" nudge during a setup that may still be in
		// flight. Keyed off the reason, exactly like reasonCustodyLimit above.
		if reason == reasonHandoffSetup {
			nudge = false
		}
		// PRD #3454: maintenance is an expected, operator-announced wait; a worker-pickup nudge is noise.
		// Leaving a Codex admission wait is also quiet (the run restarts its clock), EXCEPT when it
		// enters the per-run custody bound (#4162): that is the run's own condition, so it nudges
		// like any other entry into the bound, e.g. after an admin lowers custody_hold_limit.
		if reason == reasonMaintenance || apitypes.IsCodexAdmissionReason(reason) || (leftAdmission && !enteredRunBound && !enteredProvenanceUnavailable) || target == healthWaitingAccountCooldown {
			nudge = false
		}
		// PRD #3522 M3: the weekly usage reserve is the owner's own deliberate limit, not a stuck
		// run; a worker-pickup nudge would say the opposite of the truth. State still written below.
		if isReserveHoldReason(reason) {
			nudge = false
		}
		// PRD #4205 M6: a wake of the owner's hibernated worker is an expected, transient wait
		// (the sweeper fails it past WorkerWakeTimeout); a worker-pickup nudge per queued run is noise.
		if reason == reasonWakingFromHibernation {
			nudge = false
		}
		// Issues #2705/#3000: both owner-hold reasons are expected waiting; a worker-pickup
		// nudge would be noise. Match the prefix shared by their deadline and worker name.
		if isStaleRequeuePinReason(reason) {
			nudge = false
		}
		// Issue #4476: a held Codex run naming its recorded worker is quiet while the
		// stale-requeue or draining/maintenance window would also hold the run (a routine
		// roll); after the windows it nudges like any stuck run. The unavailable-provenance
		// reason never resolves on its own, so it is never suppressed.
		if s.quietCodexHold(now, r, reason) {
			nudge = false
		}
		// A live plan or code cross-check is expected waiting. A worker-pickup nudge would
		// describe its already-running lead incorrectly, even with no checker capacity.
		// Preserve the existing notification stamp and cooldown for ordinary health episodes.
		if isCodeCrossCheckWaitingReason(reason) || reason == reasonPlanCrossCheckWaiting || reason == reasonCrossCheckSlotsBusy || reason == reasonNoCrossCheckWorker ||
			(r.Status == "running" && isManualCordonWaitReason(reason)) {
			nudge = false
		}
		// Issue #4257: Slack is out of scope for the publication-withheld flag; the state is still
		// written and broadcast below.
		if target == healthPublicationWithheld {
			nudge = false
		}
		// PRD #3522 M3: a run leaving the reserve hold (the line was raised, the week reset) but
		// still waiting restarts its "stuck for" clock like leaving maintenance, so the hold is not
		// counted as time stuck; it is not nudge-eligible on that tick either (r.Health is not ok).
		leftReserve := target != healthOK && r.Health == healthWaitingWorker && r.HealthReason.Valid &&
			isReserveHoldReason(r.HealthReason.String) && !isReserveHoldReason(reason)
		since := healthSince(now, target, r)
		// publication_withheld keeps the projected (clamped worker) since whatever state it came from.
		if target != healthPublicationWithheld && (leftPin || leftMaintenance || leftReserve || leftAdmission || leftAccountCooldown) {
			since = pgconv.Time(now)
		}
		notifiedAt := pgtype.Timestamptz{}
		if nudge {
			notifiedAt = pgconv.Time(now)
		}
		n, err := s.q.SetRunHealth(ctx, store.SetRunHealthParams{
			Health:           target,
			HealthReason:     pgconv.TextOrNull(reason),
			HealthSince:      since,
			HealthNotifiedAt: notifiedAt, // NULL → COALESCE preserves the existing stamp
			MarkOwnerHold:    ownerQuiet,
			ID:               r.ID,
			Status:           r.Status, // exit-race scope: no-ops if the run left this status
		})
		if err != nil {
			slog.Error("health: write run health", "run_id", r.ID, "error", err)
			continue
		}
		if n == 0 {
			continue // status-scoped write hit the exit race — no change landed, don't broadcast
		}
		changed += n
		// Fan the change out AFTER it is durable (PRD #47 M3): the live hub prompts a
		// browser re-read within a tick, the Slack notifier (M4) re-renders/nudges.
		// Best-effort and non-blocking by the Broadcaster contract.
		if s.bcast != nil {
			s.bcast.PublishHealth(r.ID, target, reason, nudge)
		}
	}
	return changed
}

// isReserveHoldReason reports a health reason that is a weekly-usage-reserve hold text
// (usagereserve.HeldReason or UnknownReason).
func isReserveHoldReason(reason string) bool {
	return strings.HasPrefix(reason, usagereserve.ReasonPrefix)
}

// healthTargetFor computes the (flag, reason) a run should carry now. It returns
// (healthOK, "") when the run looks healthy, which the caller writes as a
// self-clear. Exactly one flag per run; the running-run priority is inside
// runningTarget.
func (s *Service) healthTargetFor(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, th healthThresholds) (string, string) {
	if r.Kind == runkind.EvalHoldout {
		return healthOK, ""
	}
	// Issue #1994: a journaled-but-undelivered outcome means the agent already stopped, so this rung
	// outranks the approval guard and runningTarget's looping/stalled arms (those signals are stale).
	// A NULL since (no current-owner, current-generation, unexpired pending row) never fires it.
	if (r.Status == "running" || r.Status == "awaiting_approval") &&
		r.TerminalPendingSince.Valid && now.Sub(r.TerminalPendingSince.Time) >= s.pendingOutcomeThreshold() {
		return healthStalled, reasonOutcomeUndelivered
	}
	switch r.Status {
	case "queued":
		// A wedged 'claimed' checkout is handled by SweepClaimedNeverStarted, not
		// here (Decision 8); 'queued' gains only a flag, timed from the last
		// transition into queued (status_since — issue #190: updated_at conflated a
		// real status change with an incidental row write and reset this clock).
		if th.queued == 0 {
			return healthOK, ""
		}
		// PRD #3522 M3: a run the owner's weekly usage reserve holds is explained from the first
		// tick, not after the queued threshold: the owner set the line on purpose and the reason is
		// the answer to "why is it not starting". The reason IS the persisted reserve text. The
		// intake pause (reasonMaintenance) still outranks it, so a paused instance keeps its own
		// pill; a run past the age gate resolves it in queuedReason, in the same order.
		if !r.IntakePauseHeld && r.ReserveHoldReason != "" {
			return healthWaitingWorker, r.ReserveHoldReason
		}
		// Young runs evaluate prerequisites once, then only the established
		// persistent diagnostics. The ordinary fleet tail stays behind the age gate.
		if !olderThan(now, r.StatusSince, th.queued) {
			return s.youngQueuedTarget(ctx, now, r, th)
		}
		// Every queued-past-threshold reason is resolved in queuedReason, most-fundamental
		// first (vault-lock, no online worker, no capability-eligible worker, priority-class
		// re-label, then the fleet reasons). The flag is always healthWaitingWorker; only the
		// reason string differs, so healthSince's "stuck for Xm" preservation keeps working.
		return healthWaitingWorker, s.queuedReason(ctx, now, r, th)
	case "claimed":
		if activeAccountCooldown(now, r) {
			return healthWaitingAccountCooldown, apitypes.AccountCooldownReason
		}
		return healthOK, ""
	case "awaiting_approval":
		if activeAccountCooldown(now, r) {
			return healthWaitingAccountCooldown, apitypes.AccountCooldownReason
		}
		// auto_approve runs self-resolve their gate and must never nudge anyone to
		// approve them (Decision 8).
		if r.AutoApprove || th.approval == 0 || !olderThan(now, r.StatusSince, th.approval) {
			return healthOK, ""
		}
		// The gate is old — but "old" alone does not mean the OWNER is the one holding
		// it up (issue #182). The revise path deliberately never touches runs (see
		// CreateRunReviseInputIfUnderCap), so a user who requested changes at t+50m
		// still hits this arm at t+60m and, before this check existed, was nudged to
		// approve a plan they had already responded to. Between their response and the
		// worker delivering the next plan version the run is waiting on the WORKER.
		//
		// Placed BEHIND the three guards above on purpose: that is what makes a per-run
		// lookup affordable here (see the query's own comment for the indexing
		// argument). It is also why this cannot become a projection on
		// ListActiveRunsForHealth.
		if s.verdictUndelivered(ctx, r) {
			return healthWaitingWorker, reasonVerdictUndelivered
		}
		return healthApprovalIdle, reasonApprovalIdle
	case "running":
		return s.runningTarget(ctx, now, r, th)
	default:
		return healthOK, ""
	}
}

// Optional reader keeps Store implementations without cross-check queries compatible.
type livePlanCrossCheckReader interface {
	HasLivePlanCrossCheck(context.Context, uuid.UUID) (bool, error)
}

type liveCodeCrossCheckReader interface {
	GetLiveCodeCrossCheckDeadline(context.Context, store.GetLiveCodeCrossCheckDeadlineParams) (pgtype.Timestamptz, error)
}

// runningTarget computes the flag for a running run, priority persist-looping >
// tool-looping > live plan cross-check > live code cross-check > stalled > long tool call > silent delegation > publication withheld (issue #4257) > near-timeout
// (Decision 3, extended by PRD #108 M4, #1170 D5, issue #2046 and issue #3950): looping is the strongest evidence of
// pathology, and near-timeout is a budget-relative backstop that must not mask a
// more specific signal.
func (s *Service) runningTarget(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, th healthThresholds) (string, string) {
	// looping, persistence flavour (PRD #108 M4). Checked FIRST, and deliberately
	// NOT from run_messages: the arm below reads ListRunToolWindow, and this wedge IS
	// a failure to persist run_messages, so that evidence source is blind BY
	// CONSTRUCTION rather than by threshold. This arm reads the api's own in-process
	// count of AppendMessages failures for this run instead — evidence produced by
	// the thing that failed, which the wedge cannot suppress because the wedge is the
	// event being counted.
	//
	// Above the tool-window arm because both map to the same `looping` enum and this
	// is the more specific truth: below it, a run that is BOTH repeating a call and
	// failing to persist would report the repeat and hide the wedge. Same enum means
	// nothing downstream (slacksvc, web badge, CLI) changes shape.
	//
	// Bonus worth keeping: returning here skips the per-tick ListRunToolWindow query
	// for exactly the runs whose message stream is broken.
	//
	// NO CLASS NARROWING HERE, and that is deliberate — autoStopKillableKinds narrows
	// only the KILL (PRD #108 §16). The flag is early warning and any repeated
	// persistence failure is worth warning about. The consequence, stated so nobody
	// meets it by surprise: a fault lasting >= persistFlagWindow that hits
	// run_messages inserts specifically will flag EVERY actively-appending run
	// `looping` and nudge each owner, subject to PRD #47's cooldown. A whole-database
	// outage does not reach this — SetRunHealth fails too, and detectRunHealth logs
	// and skips.
	// No IsZero guard on firstAt: `streak >= persistFlagStreak` already implies an
	// entry exists, and recordFailure sets firstAt on every path that creates or
	// resets one. It was here and it was INERT — measured by folding it to `true`,
	// which left the whole suite green. An inert conjunct in a kill's ancestry reads
	// as a guard and defends nothing.
	if fs := s.persistFail.stats(r.ID); fs.streak >= persistFlagStreak && now.Sub(fs.firstAt) >= persistFlagWindow {
		return healthLooping, reasonPersistFailing
	}

	stats := s.toolWindow(ctx, r.ID)

	// looping: the same tool call, result and status recurred past the threshold.
	// Not settings-gated (the window/threshold are code constants); an open call
	// does not suppress evidence from completed pairs in the selected window.
	if stats.looping {
		return healthLooping, reasonLooping
	}

	// The live query owns the current-generation, deadline and required-check predicate;
	// the strict pending/settlement helper is deliberately not a health signal.
	if runkind.PlanCrossCheckable(r.Kind) {
		preserveManual := r.Health == healthWaitingWorker && r.HealthReason.Valid && isManualCordonWaitReason(r.HealthReason.String)
		if reader, ok := s.q.(livePlanCrossCheckReader); ok {
			live, err := reader.HasLivePlanCrossCheck(ctx, r.ID)
			if err != nil {
				slog.Error("health: read live plan cross-check", "run_id", r.ID, "error", err)
				if preserveManual {
					return healthWaitingWorker, r.HealthReason.String
				}
			} else if live {
				if reader, ok := s.q.(interface {
					GetPlanCrossCheckChildForHealth(context.Context, uuid.UUID) (uuid.UUID, error)
				}); ok {
					if childID, err := reader.GetPlanCrossCheckChildForHealth(ctx, r.ID); err == nil {
						if counts, err := s.workerEligibilityForHealth(ctx, now, childID, s.capabilityAwareOn(ctx)); err == nil {
							if reason := manualCordonWaitReason(counts); reason != "" {
								return healthWaitingWorker, reason
							}
							if reason := rollWaitReason(now, counts); reason != "" {
								return healthWaitingWorker, reason
							}
							if counts.ForgeBlocked > 0 && counts.Claimable == 0 {
								return healthWaitingWorker, reasonForgeOriginWait
							}
							if counts.StrictEligible == 0 {
								return healthWaitingWorker, reasonNoCrossCheckWorker
							}
							if counts.Claimable == 0 {
								return healthWaitingWorker, reasonCrossCheckSlotsBusy
							}
						} else if preserveManual {
							return healthWaitingWorker, r.HealthReason.String
						}
					} else if preserveManual {
						return healthWaitingWorker, r.HealthReason.String
					}
				}
				return healthWaitingWorker, reasonPlanCrossCheckWaiting
			}
		}
	}

	if runkind.CodeCrossCheckable(r.Kind) {
		if reader, ok := s.q.(liveCodeCrossCheckReader); ok {
			deadline, err := reader.GetLiveCodeCrossCheckDeadline(ctx, store.GetLiveCodeCrossCheckDeadlineParams{
				LeadRunID: r.ID, ServerNow: pgconv.Time(now),
			})
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) {
					slog.Error("health: read live code cross-check", "run_id", r.ID, "error", err)
				}
			} else if deadline.Valid && deadline.InfinityModifier == pgtype.Finite && deadline.Time.After(now) {
				return healthWaitingWorker, "waiting until " + deadline.Time.UTC().Format(time.RFC3339) + reasonCodeCrossCheckWaitingSuffix
			}
		}
	}

	// Current authority is supplied by codex_active_run_cooldown; wall exhaustion
	// remains actionable while an operation is waiting.
	if activeAccountCooldown(now, r) {
		if eff, ok := runWallClock(r.BudgetWallSeconds, r.Kind, r.Interactive, r.Status, r.StartedAt.Valid, s.p.RunTimeout, r.BudgetExtensionSeconds, r.BudgetFinalizeSeconds); ok {
			active := now.Sub(r.StartedAt.Time) - time.Duration(r.BudgetPausedSeconds)*time.Second
			if active >= eff || (th.nearTimeoutPct > 0 && active >= eff/100*time.Duration(th.nearTimeoutPct)) {
				return healthSlow, reasonNearTimeout
			}
		}
		return healthWaitingAccountCooldown, apitypes.AccountCooldownReason
	}

	// stalled: silence past the threshold, suppressed while a LEAD tool call is in
	// flight (Decision 9, lead lane only since issue #1394; see leadInFlight). A long
	// build/test-suite emits one tool_use then nothing until its result — that is
	// working, not stalled; the same holds for an open parent `Agent` dispatch whose
	// subagent is still working, but one that has gone silent is covered by the
	// silent-delegation arm below (issue #3950). A pathological single call is covered by
	// the long-tool-call arm below (issue #2046), then by the wall-clock slow signal.
	if th.stall > 0 && !stats.inFlight {
		if base := stallBaseline(r); !base.IsZero() && now.Sub(base) >= th.stall {
			// The silence may be an api outage, not a stall (see outboxQueuedForOwner).
			if s.outboxQueuedForOwner(r) {
				return healthStalled, reasonOutboxQueued
			}
			return healthStalled, reasonStalled
		}
	}

	// long tool call (issue #2046): the oldest open LEAD tool call has been in flight for
	// th.toolCall or more AND the run has been quiet for the stall window. The stalled arm
	// above needs !inFlight, so a run hiding behind one never-returning call was invisible
	// until the wall clock killed it; this arm is mutually exclusive with it (it needs an
	// unmatched non-empty-id use, which is inFlight by definition).
	//
	// Delegation dispatches (Agent / Task) stay excluded from THIS arm. (i) One visible in
	// the tail skips the arm outright and is handled by the silent-delegation arm below
	// (issue #3950). (ii) One older than the leadToolWindowFetch-row tail is invisible
	// here, so the quiet guard covers it: every nested subagent frame bumps
	// runs.last_activity_at (AppendMessages), so a streaming delegation keeps the run
	// below the quiet window and this arm cannot fire. Limits, stated honestly: a
	// delegation that has dropped out of the tail is caught only by plain stalled (when no
	// other lead call is open in the tail), by this arm once another open ordinary call in
	// the tail reaches the threshold, or by the silent-delegation arm when another delegation is open in the
	// tail; a still-streaming sibling delegation masks a silent one (the measure is
	// run-level silence); batches made only of progress_note / summary_usage frames do not
	// bump last_activity_at (quiet_activity, PRD #2603), so they count as silence.
	//
	// The quiet window is health_stall_seconds, the same "quiet" the stalled flag means,
	// so Slack's "gone quiet" head and the amber lane dot stay truthful; with stall
	// disabled (0) it falls back to the tool-call threshold itself. An ordinary call older
	// than the tail is invisible, as in leadInFlight, and the run cannot hide behind it:
	// with no open call in the tail stalled fires, with one in the tail this fires once
	// that call itself reaches the threshold. The age comes from created_at (server
	// receive time); an outbox-replayed frame only understates the age.
	if th.toolCall > 0 && !stats.delegationOpen && !stats.oldestOpen.IsZero() && now.Sub(stats.oldestOpen) >= th.toolCall {
		quiet := th.stall
		if quiet == 0 {
			quiet = th.toolCall
		}
		if base := stallBaseline(r); !base.IsZero() && now.Sub(base) >= quiet {
			if s.outboxQueuedForOwner(r) {
				return healthStalled, reasonOutboxQueued
			}
			return healthStalled, reasonLongToolCall
		}
	}

	// silent delegation (issue #3950): an open lead Agent / Task dispatch suppresses the
	// stalled arm (inFlight) and the long-call arm (!delegationOpen), so a run silent behind
	// a delegation was invisible. This arm measures run-level silence via stallBaseline with
	// threshold max(health_tool_call_seconds, health_stall_seconds). It is mutually exclusive
	// with stalled (needs !inFlight; delegationOpen implies inFlight) and with the long-call
	// arm (needs !delegationOpen), and fires whether or not an ordinary lead call is also
	// open. Advisory only: it never touches the lease or the run status.
	if th.toolCall > 0 && stats.delegationOpen {
		quiet := max(th.toolCall, th.stall)
		if base := stallBaseline(r); !base.IsZero() && now.Sub(base) >= quiet {
			if s.outboxQueuedForOwner(r) {
				return healthStalled, reasonOutboxQueued
			}
			return healthStalled, reasonSilentDelegation
		}
	}

	// publication withheld (issue #4257): the worker reported, under the fence the read projection
	// applies, that checkpoint publication is withheld by a secret-scan restriction. Below every
	// liveness arm so a wedged run still reads as wedged, above the budget-relative near-timeout
	// backstop. The account-cooldown branch above stays ahead of it.
	if r.PublicationWithheldSince.Valid {
		return healthPublicationWithheld, apitypes.ReasonCheckpointPublicationWithheld
	}

	// near timeout: active running time (wall clock since start minus paused-at-a-gate
	// seconds) has reached nearTimeoutPct% of the run's effective wall-clock timeout —
	// the exact clock SweepRunningTimeout kills on (D3). runWallClock is shared with
	// RunDeadline so the arm and the served deadline_at can never disagree (D9). Static
	// reason; the live number rides deadline_at on the DTO (D4).
	if th.nearTimeoutPct > 0 {
		if effTimeout, ok := runWallClock(r.BudgetWallSeconds, r.Kind, r.Interactive, r.Status, r.StartedAt.Valid, s.p.RunTimeout, r.BudgetExtensionSeconds, r.BudgetFinalizeSeconds); ok {
			active := now.Sub(r.StartedAt.Time) - time.Duration(r.BudgetPausedSeconds)*time.Second
			if active >= effTimeout/100*time.Duration(th.nearTimeoutPct) { // divide first: no overflow, sub-100ns loss
				return healthSlow, reasonNearTimeout
			}
		}
	}

	return healthOK, ""
}

// outboxQueuedForOwner reports whether the run's silence is an api outage rather than a
// stall: the run's OWNING worker reported a non-zero outbox depth for it (PRD #1391 M5),
// so the agent IS working and sending, and its updates are queued on the worker and will
// replay. Only while depth is non-zero; when the tracker reports nothing (backlog drained
// / cleared) normal detection resumes.
//
// OWNER-GATE (trust boundary): the tracker's runIndex is "last reporter wins"
// with no ownership check, so the reporting worker id must EQUAL the run's
// current owning worker before we trust the depth. Two cases this closes: a
// cross-tenant worker that knows the run's UUID cannot flip a victim's stalled
// reason to the reassuring "queued", and after a reclaim-during-outage (run
// moved to worker B while runIndex still points at the offline worker A until
// the TTL) a genuinely-stalled B is not mislabeled "queued". An unclaimed run
// (worker_id NULL) never qualifies, so it falls through to the honest stall.
func (s *Service) outboxQueuedForOwner(r store.ListActiveRunsForHealthRow) bool {
	d, reporter, ok := s.OutboxRunDepth(r.ID)
	return ok && d.PendingMessages > 0 && r.WorkerID.Valid && uuid.UUID(r.WorkerID.Bytes) == reporter
}

// toolWindowStats are the run-health signals derivable from the tool-call window.
type toolWindowStats struct {
	// inFlight is true when some LEAD-lane tool_use of the current claim/query leg
	// has no matching tool_result yet (leadInFlight). Lead lane only: a nested
	// subagent's rows (agent_instance set) never decide it, so completed nested
	// calls cannot hide the lead's open parent `Agent` dispatch (issue #1394).
	inFlight bool
	// delegationOpen is true when an unmatched lead tool_use in the window is a
	// delegation dispatch (delegationToolNames); the long-tool-call arm skips then
	// (issue #2046) and the silent-delegation arm applies instead (issue #3950).
	delegationOpen bool
	// oldestOpen is the created_at of the OLDEST unmatched non-delegation lead
	// tool_use with a non-empty id and a valid created_at; zero when there is none.
	oldestOpen time.Time
	// looping is true when some eligible tool call/result pair recurs at least
	// loopThreshold times among the newest loopWindow tool_use.
	looping bool
}

// toolWindow fetches and analyzes a running run's recent tool activity: looping
// from the mixed-lane window (ListRunToolWindow), in-flight from the lead lane
// (ListRunLeadToolWindow). Either fetch error degrades its signal to the zero value
// (not looping / not in flight), so a transient DB blip biases toward the
// stalled/slow checks rather than crashing the pass.
func (s *Service) toolWindow(ctx context.Context, runID uuid.UUID) toolWindowStats {
	var stats toolWindowStats
	rows, err := s.q.ListRunToolWindow(ctx, store.ListRunToolWindowParams{
		RunID: runID,
		Lim:   toolWindowFetch,
	})
	if err != nil {
		slog.Error("health: read tool window", "run_id", runID, "error", err)
	} else {
		stats.looping = analyzeToolWindow(rows)
	}
	leadRows, err := s.q.ListRunLeadToolWindow(ctx, store.ListRunLeadToolWindowParams{
		RunID: runID,
		Lim:   leadToolWindowFetch,
	})
	if err != nil {
		slog.Error("health: read lead tool window", "run_id", runID, "error", err)
	} else {
		w := analyzeLeadWindow(leadRows)
		stats.inFlight = w.inFlight
		stats.delegationOpen = w.delegationOpen
		stats.oldestOpen = w.oldestOpen
	}
	return stats
}

// analyzeToolWindow selects the newest loopWindow tool_use rows before checking
// eligibility. The full fetched window supplies IDs and ambiguity counts; a use
// pairs only with a single valid result at a later sequence and a unique use ID.
// A fingerprint combines the call, canonical result content and success/error.
// Digests are transient equality keys, never logged or persisted. The two scans
// are bounded by the fetched rows; an ineligible pair does not block other pairs.
// Lead in-flight analysis remains separate (see leadInFlight).
func analyzeToolWindow(rows []store.ListRunToolWindowRow) bool {
	type completion struct {
		seq     int32
		content json.RawMessage
		isError bool
		valid   bool
	}
	useIDs := make(map[string]int)
	resultIDs := make(map[string]int)
	results := make(map[string]completion)
	var selected []store.ListRunToolWindowRow
	// Parse fields independently so a readable ID still contributes to ambiguity
	// when another field has an invalid type.
	for _, row := range rows {
		if row.Kind == "tool_use" && len(selected) < loopWindow {
			selected = append(selected, row)
		}
		if row.Kind != "tool_use" && row.Kind != "tool_result" {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(row.Payload, &fields) != nil || fields == nil {
			continue
		}
		idField := "id"
		if row.Kind == "tool_result" {
			idField = "tool_use_id"
		}
		var id string
		if json.Unmarshal(fields[idField], &id) != nil || id == "" {
			continue
		}
		if row.Kind == "tool_use" {
			useIDs[id]++
			continue
		}
		resultIDs[id]++
		c := completion{seq: row.Seq, content: fields["content"], valid: len(fields["content"]) > 0}
		if value, present := fields["is_error"]; present {
			// A pointer distinguishes explicit null from a boolean false.
			var isError *bool
			if json.Unmarshal(value, &isError) != nil || isError == nil {
				c.valid = false
			} else {
				c.isError = *isError
			}
		}
		results[id] = c
	}
	counts := make(map[string]int)
	for _, row := range selected {
		var fields map[string]json.RawMessage
		var id, name string
		if json.Unmarshal(row.Payload, &fields) != nil ||
			json.Unmarshal(fields["id"], &id) != nil || id == "" ||
			json.Unmarshal(fields["name"], &name) != nil || name == "" ||
			len(fields["input"]) == 0 {
			continue
		}
		result := results[id]
		if useIDs[id] != 1 || resultIDs[id] != 1 || !result.valid || result.seq <= row.Seq {
			continue
		}
		contentHash := sha256.Sum256(canonicalJSON(result.content))
		// Fixed-width digests and explicit separators keep the components distinct.
		status := "success"
		if result.isError {
			status = "error"
		}
		key := toolCallHash(row.Payload) + ":" + hex.EncodeToString(contentHash[:]) + ":" + status
		counts[key]++
		if counts[key] >= loopThreshold {
			return true
		}
	}
	return false
}

// leadInFlight answers Decision 9's "is a tool call still in flight?" from the
// LEAD lane alone, over rows ordered newest-first (ListRunLeadToolWindow).
//
// Lead lane only: agent_instance IS NULL is the lead (migration 00075); a nested
// subagent frame carries the SDK's parent_tool_use_id there. Before issue #1394 the
// check read the newest tool_use of the MIXED window, so a subagent's completed
// calls hid the lead's still-open parent `Agent` dispatch and a working run was
// flagged stalled.
//
// The rule: scan newest-first, collecting the id of EVERY lead tool_result (an
// unrelated result does not end the scan), and stop only at a lifecycle boundary,
// a lead row whose payload event is `init` (kind status) or `result` (kind status
// or error). A boundary ends the scan even before any tool_use is seen. In flight =
// some lead tool_use seen before the boundary has a non-empty id with no collected
// result. Because a completed call's result has a higher seq than its tool_use,
// that result is always seen first. When the fetch limit is hit without a
// boundary, the rule applies to the rows fetched. Kind and payload event are
// re-checked here, not trusted from the query's filter alone.
//
// Why ANY unmatched use, not only the newest (and no "same assistant batch" rule):
// lead calls do not complete in dispatch order. Codex delegation callbacks run
// concurrently (agent/src/codex/codex-harness.ts emits the lead dispatch tool_use
// when each child binds and its completion when that child's callback settles), so
// "use A, use B, result B, use C, result C" with A still running is a real order.
//
// The orphan bound: a lead call whose result never arrives would otherwise
// suppress stalled forever. One from an EARLIER claim/query leg is excluded by the
// init/result boundary. Within the current leg it suppresses stalled until its
// result, the next boundary, a stale-heartbeat requeue, or, as the backstop, the
// wall-clock limit (SweepRunningTimeout). Codex emits `init` once per claim leg,
// not once per internal provider epoch, so the leg is the granularity here.
//
// Issue #2046 reuses the same single scan for the long-tool-call arm (and issue #3950
// for the silent-delegation arm): of the unmatched
// uses it also reports whether any is a delegation dispatch and the created_at of the
// oldest unmatched non-delegation one (see leadWindowStats).
func leadInFlight(rows []store.ListRunLeadToolWindowRow) bool {
	return analyzeLeadWindow(rows).inFlight
}

// delegationToolNames are the lead tool names that dispatch a subagent: "Agent" (Claude
// SDK, and the Codex DISPATCH_TOOL_NAME in agent/src/codex/codex-harness.ts) and "Task"
// (the legacy SDK alias). Such a call is legitimately open while its subagent works, but
// is flagged once the run goes silent past the threshold (issue #3950).
var delegationToolNames = map[string]bool{"Agent": true, "Task": true}

// leadWindowStats is analyzeLeadWindow's result.
type leadWindowStats struct {
	inFlight       bool
	delegationOpen bool
	// oldestOpen is the created_at of the oldest unmatched non-delegation tool_use
	// with a non-empty id; zero if none. A row whose created_at is not valid is
	// skipped (unknown, never aged).
	oldestOpen time.Time
}

// analyzeLeadWindow is the one scan behind leadInFlight (same boundary rule, see
// there) that also reports the delegation / oldest-open facts the long-tool-call arm
// (issue #2046) and the silent-delegation arm (issue #3950) need.
func analyzeLeadWindow(rows []store.ListRunLeadToolWindowRow) leadWindowStats {
	type openUse struct {
		id      string
		name    string
		created time.Time
	}
	resultIDs := make(map[string]bool)
	var uses []openUse
scan:
	for _, row := range rows {
		switch row.Kind {
		case "tool_result":
			if id := toolResultID(row.Payload); id != "" {
				resultIDs[id] = true
			}
		case "tool_use":
			if id := toolUseID(row.Payload); id != "" {
				u := openUse{id: id, name: toolUseName(row.Payload)}
				if row.CreatedAt.Valid {
					u.created = row.CreatedAt.Time
				}
				uses = append(uses, u)
			}
		case "status":
			if ev := payloadEvent(row.Payload); ev == "init" || ev == "result" {
				break scan
			}
		case "error":
			if payloadEvent(row.Payload) == "result" {
				break scan
			}
		}
	}
	var st leadWindowStats
	for _, u := range uses {
		if resultIDs[u.id] {
			continue
		}
		st.inFlight = true
		if delegationToolNames[u.name] {
			st.delegationOpen = true
			continue
		}
		if !u.created.IsZero() && (st.oldestOpen.IsZero() || u.created.Before(st.oldestOpen)) {
			st.oldestOpen = u.created
		}
	}
	return st
}

// toolCallHash is the loop-detection fingerprint of a tool_use payload:
// sha256(name + NUL + canonical-JSON(input)). Two calls with the same tool and
// semantically-equal input hash alike; a malformed payload hashes its raw bytes so
// it participates deterministically without grouping with a well-formed call. The
// digest is only ever compared for equality — never logged or stored.
func toolCallHash(payload []byte) string {
	var fields map[string]json.RawMessage
	var name string
	if json.Unmarshal(payload, &fields) != nil ||
		(len(fields["name"]) > 0 && json.Unmarshal(fields["name"], &name) != nil) {
		sum := sha256.Sum256(payload)
		return hex.EncodeToString(sum[:])
	}
	h := sha256.New()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write(canonicalJSON(fields["input"]))
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalJSON re-encodes a JSON value so equal values compare equal regardless of
// object-key order (Go's json.Marshal sorts map keys). Array order is preserved (it
// is semantic). An absent or unparseable input degrades to a stable literal / the
// raw bytes so the hash stays deterministic.
func canonicalJSON(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("null")
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}

// stallBaseline is GREATEST(last_activity_at, started_at): the later of the last
// message and the run start (Decision 2). started_at guards the checkout window
// before the first message, when last_activity_at is still NULL.
func stallBaseline(r store.ListActiveRunsForHealthRow) time.Time {
	var base time.Time
	if r.StartedAt.Valid {
		base = r.StartedAt.Time
	}
	if r.LastActivityAt.Valid && r.LastActivityAt.Time.After(base) {
		base = r.LastActivityAt.Time
	}
	return base
}

// queuedReason resolves why an aged queued run (or a young run selected by the
// gated Docker-allowlist probe) is not
// running, MOST-FUNDAMENTAL first (Decision 8, extended by PRD #216, #361, #84 M3, #320 D9,
// #1226 M1 and #1296 M4): a locked owner vault (they unlock and it claims within a poll),
// then (PRD #1296 M4) an owner at the custody-hold admission limit (another fleet-independent
// owner-state block), then no
// online worker at all, then (PRD #84 M3) no online worker whose capabilities can satisfy
// the run's required set, then (PRD #1226 M1) an interlocked run no online worker can serve
// because none implements the completion protocol, then (PRD #320 D9) the deprioritized/
// restored re-label for a kind-demoted run, then (PRD #361) a repo no online worker is
// eligible to claim because every online worker is a Docker worker and the repo is not
// allowlisted, then a saturated fleet where every online worker is at its cap (add capacity),
// else a plain wait for an idle worker to claim.
//
// ORDERING (review finding): vault-lock and no-online-worker come FIRST — ahead of the
// capability reasons — because a locked vault or an empty fleet is the real block, and a
// capability-specific "no eligible worker" for such a run would name the wrong cause. Both
// the capability-gap and the completion-protocol checks stay AHEAD of the priority-class
// re-label, so a demoted-but-unplaceable run still reports the actionable capability block
// rather than a yield message.
func (s *Service) queuedReason(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, th healthThresholds) string {
	return s.queuedReasonWithEligibility(ctx, now, r, th, nil)
}

// healthEligibilityResult belongs to one evaluation, including a failed read.
type healthEligibilityResult struct {
	counts store.CountOnlineWorkersClaimableForRunRow
	err    error
}

// QueuedReasonPrecedesCodexAdmission identifies the owner/setup blockers that
// queuedReasonWithEligibility resolves before temporary provider admission.
// Maintenance is projected separately at read time, so stale maintenance text
// must not keep outranking an active cooldown after maintenance ends.
func QueuedReasonPrecedesCodexAdmission(reason string) bool {
	switch reason {
	case reasonHandoffSetup, reasonVaultLocked, reasonCustodyLimit, apitypes.ReasonCustodyRunHoldBound,
		reasonCustodyLimitUnavailable, reasonCustodyLimitUnavailableLegacy, reasonCodexAccountUnavailable:
		return true
	default:
		return false
	}
}

// queuedPrerequisiteReason preserves the existing owner/setup ordering. Both
// age branches use this prefix; custody is read once before any worker diagnostic.
func (s *Service) queuedPrerequisiteReason(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, th healthThresholds) string {
	// PRD #3454: the instance intake pause outranks every rung, the handoff one included, since the
	// pause is the reason ClaimRun matches nothing.
	if r.IntakePauseHeld {
		return reasonMaintenance
	}
	// PRD #3522 M3: the weekly usage reserve is the next most fundamental cause: ClaimRun matches no
	// row for the run whatever the fleet looks like, so none of the worker-side rungs below is
	// the reason. The reason is the persisted reserve text.
	if r.ReserveHoldReason != "" {
		return r.ReserveHoldReason
	}
	// PRD #400 Decision 6 / issue #1367: an undispatched task run (its uzi/task/<id> branch
	// push or dispatch never landed) is NOT waiting for a worker — ClaimRun never offers it
	// (kind<>'task' OR dispatched_at IS NOT NULL), so none of the fleet reasons below is the
	// real cause. Report the honest saga-setup reason; the sweeper (SweepTaskNeverDispatched)
	// expires it to 'failed' with a terminal failure_reason after DispatchGrace. A dispatched
	// queued task (DispatchedAt.Valid) falls through to the normal rungs.
	if r.Kind == "task" && !r.DispatchedAt.Valid {
		return reasonHandoffSetup
	}
	if s.vlt != nil && s.vlt.RequiresUnlock(ctx, r.UserID) {
		return reasonVaultLocked
	}
	// PRD #1296 M4 (D4): the owner-scoped custody-admission block. When the owner holds
	// >= the custody_hold_limit setting's admission-counted open holds (ADR-2445), ClaimRun's
	// custody-admission clause matches no row and the run stays queued no matter how many idle,
	// capable workers exist — so this is a FUNDAMENTAL, fleet-independent block, resolved right
	// after the vault-lock (the only other owner-account-state block) and AHEAD of every
	// worker-availability reason: adding worker slots cannot clear counted custody, and naming a
	// worker reason would point at the wrong cause. Read against the SAME predicate the
	// claim gates on (GetCustodyAdmissionForRun: the owner's admission-counted holds and the same
	// limit value, read once per tick into th), so the pill and the claim never disagree. Issue
	// #1751 / ADR-1751: a CONTINUATION-EXEMPT run (claim_generation >= 1 and its own open-hold
	// count at least 1 and below the limit, logically equivalent under the hard per-run bound to ClaimRun's custody clause) is
	// admitted at/over the cap, so it never gets the custody reason; a run already holding
	// limit holds of its own is not exempt and gets the per-run bound reason
	// (apitypes.ReasonCustodyRunHoldBound), which outranks the owner-level reason. #3150: there is no
	// disabled/zero limit; when the setting could not be read this tick (th.custodyLimitOK
	// false, which is also the zero value) ClaimRun refuses too, so the rung reports
	// reasonCustodyLimitUnavailable instead of guessing. The per-run read also runs below the
	// queued threshold so custody blocks surface immediately; a per-run read error
	// falls through to the generic reasons below rather than inventing a reason on a failed
	// lookup (the conservative degrade the sibling per-run lookups use).
	// Hold-free cross-check children bypass custody admission independently of
	// bounded code-publishing continuation; their placement and account gates remain.
	if reason := s.queuedCustodyReason(ctx, now, r, th); reason != "" {
		return reason
	}
	// PRD #1590 M2 (D2): the run-level Codex account gate. Like the vault lock and the custody
	// limit it is owner-account state no worker can clear, so it precedes every worker reason.
	if r.CodexAccountGated {
		return reasonCodexAccountUnavailable
	}
	// Temporary provider admission is separate from account availability. The
	// owner-scoped projection already includes this run\'s stable recovery offset.
	if r.CodexAdmissionClass.Valid && r.CodexAdmissionEligibleAt.Valid && now.Before(r.CodexAdmissionEligibleAt.Time) {
		if reason := apitypes.CodexAdmissionReason(r.CodexAdmissionClass.String, r.CodexAdmissionEligibleAt.Time); reason != "" {
			return reason
		}
	}
	return ""
}

func (s *Service) queuedReasonWithEligibility(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, th healthThresholds, projection *healthEligibilityResult) string {
	if reason := s.queuedPrerequisiteReason(ctx, now, r, th); reason != "" {
		return reason
	}
	return s.queuedReasonAfterPrerequisites(ctx, now, r, projection, false)
}

// early stops after manual and retained-worker diagnostics; only aged runs and
// the narrowly gated Docker probe need the ordinary fleet/priority tail.
func (s *Service) queuedReasonAfterPrerequisites(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, projection *healthEligibilityResult, early bool) string {
	// PRD #1906 M5: a profile-bound run is claimable ONLY by an api-provisioned lane worker, so
	// the ordinary fleet rungs below (online, capable, busy workers) cannot describe it; every one
	// of them excludes lane workers. Placed after the owner-account blocks, which still gate it.
	if r.EgressProfileID.Valid {
		return s.isolatedLaneReason(ctx, r)
	}
	// Issue #4476: a Codex run held by claim provenance outranks the manual-cordon, owner-hold and
	// stale-requeue-pin texts below, which all promise "another worker may take it after that"
	// (false here). Account prerequisites already ran before this point and still outrank it.
	if r.CodexProvenanceHeld {
		return codexProvenanceHoldReason(r.CodexProvenanceWorkerName, r.CodexProvenanceRestartRequired)
	}
	// Availability and manual diagnostics share one projection. Manual intent must
	// remain visible alongside an automatic owner hold, but a claimable continuation
	// is not blocked by either soft intent.
	capAware := s.capabilityAwareOn(ctx)
	if projection == nil {
		counts, err := s.workerEligibilityForHealth(ctx, now, r.ID, capAware)
		projection = &healthEligibilityResult{counts: counts, err: err}
	}
	eligibility, eligibilityErr := projection.counts, projection.err
	until, held := s.ownerHold(now, r)
	gapWorker, sourceGap := s.assignedRepoAgentSourceGap(ctx, r)
	preserveManual := eligibilityErr != nil && r.HealthReason.Valid && isManualCordonWaitReason(r.HealthReason.String)
	if eligibilityErr == nil {
		if reason := manualCordonWaitReason(eligibility); reason != "" {
			if held && eligibility.AutomaticOwnerHold {
				reason += "; " + ownerHoldReason(until, r.StaleRequeueWorkerName)
			}
			return reason
		}
	}
	if held && !preserveManual && (eligibilityErr != nil || (eligibility.AssignedClaimable == 0 && (eligibility.ManualCordoned == 0 || eligibility.AutomaticOwnerHold))) {
		return withHeldRepoAgentSourceGap(ownerHoldReason(until, r.StaleRequeueWorkerName), sourceGap)
	}
	if until, pinned := s.staleRequeuePin(now, r); pinned {
		return withHeldRepoAgentSourceGap(staleRequeuePinReason(until, r.StaleRequeueWorkerName), sourceGap)
	}
	if preserveManual {
		// A failed projection cannot prove that the prior manual block ended.
		// Account prerequisites and independent stale requeue pins retain priority.
		return r.HealthReason.String
	}
	if early {
		return ""
	}
	// PRD #4205 M6: a hibernated worker is not online, so without this rung the run would read
	// "no online worker". A failed read falls through rather than inventing a reason.
	if q, ok := s.q.(interface {
		RunHasWakingHibernationWake(context.Context, uuid.UUID) (bool, error)
	}); ok {
		if waking, werr := q.RunHasWakingHibernationWake(ctx, r.ID); werr != nil {
			slog.Error("health: read hibernation wake", "run_id", r.ID, "error", werr)
		} else if waking {
			return reasonWakingFromHibernation
		}
	}
	if eligibilityErr == nil && eligibility.ForgeBlocked > 0 && eligibility.Claimable == 0 {
		return reasonForgeOriginWait
	}
	if r.Kind == "cross_check" {
		if eligibilityErr != nil {
			slog.Error("health: read child eligibility", "run_id", r.ID, "error", eligibilityErr)
			return reasonPlanCrossCheckWaiting
		}
		if reason := rollWaitReason(now, eligibility); reason != "" {
			return reason
		}
		if eligibility.StrictEligible > 0 {
			if eligibility.Claimable == 0 {
				return reasonCrossCheckSlotsBusy
			}
			return reasonPlanCrossCheckWaiting
		}
	}
	orgEval := r.ModelProviderKeyMode.Valid && organizationCodexEval(r.Harness, r.Kind, r.ModelProviderKeyMode.String)
	orgGrade := orgEval && r.Kind == runkind.EvalGrade
	const waitingForGradeSettlement = "waiting for eval grade settlement"
	if eligibilityErr != nil {
		slog.Error("health: read current worker eligibility", "run_id", r.ID, "error", eligibilityErr)
	} else if orgGrade && !eligibility.EvalGradeAdmissible {
		return waitingForGradeSettlement
	} else if reason := rollWaitReason(now, eligibility); reason != "" {
		return reason
	} else if DrainOnlyEligibleForHealth(eligibility) {
		return ReasonWorkersUpgrading
	}
	// The full per-run projection also knows about eligible ephemeral leases.
	orgEvalEligible := orgEval && eligibilityErr == nil && eligibility.IntakeEligible > 0
	if orgEval && eligibilityErr == nil && !orgEvalEligible {
		// Compare the full per-run predicate before the fleet-level fallback.
		// Only the new screening capability is assumed by this query.
		relaxed, err := s.workerEligibilityForHealthAssumingEvalScreen(ctx, now, r.ID, capAware, true)
		if err != nil {
			slog.Error("health: read eval eligibility with screening assumed", "run_id", r.ID, "error", err)
		} else if orgGrade && !relaxed.EvalGradeAdmissible {
			// A grade can expire or settle between the exact and relaxed reads.
			return waitingForGradeSettlement
		} else if relaxed.IntakeEligible > 0 {
			return reasonNoOrganizationEvalOutputGuardWorker
		}
	}
	if (r.Kind == runkind.EvalTrial || r.Kind == runkind.EvalGrade) && !orgEvalEligible {
		protocol, unavailable := capability.EvalTrialV1, reasonNoEvalTrialCapableWorker
		if r.Kind == runkind.EvalGrade {
			protocol, unavailable = capability.EvalGradeV1, "no worker that supports eval grading is online"
		}
		// Issue #4900: an organization-funded trial, or one already claimed once, is only offered to a worker
		// that accepts a reclaim, so the reason names that capability instead of the base protocol.
		if r.Kind == runkind.EvalTrial && evalTrialNeedsReclaim(r.ModelProviderKeyMode, r.ClaimGeneration >= 1) {
			protocol, unavailable = capability.EvalTrialReclaimV1, reasonNoEvalTrialReclaimWorker
		}
		online := func(w store.ListWorkersByUserRow) bool {
			if w.Status != "online" || w.IsolatedLane {
				return false
			}
			if !orgEval {
				return true
			}
			if !w.LastHeartbeatAt.Valid || w.LastHeartbeatAt.Time.Before(now.Add(-s.p.WorkerHeartbeatStale)) {
				return false
			}
			if w.Ephemeral && w.EphemeralRunID != pgconv.UUID(r.ID) {
				return false
			}
			return store.WorkerAcceptsNewIntake(store.Worker{
				ManualCordonedAt: w.ManualCordonedAt, DrainingSince: w.DrainingSince,
				MaintenanceFenced: w.MaintenanceFenced, MaintenancePhase: w.MaintenancePhase,
				HibernationState: w.HibernationState,
			})
		}
		evalProtocol := func(w store.ListWorkersByUserRow) bool {
			return online(w) && slices.Contains(w.ProtocolCapabilities, protocol) &&
				(!r.EvalGradePairwise || slices.Contains(w.ProtocolCapabilities, capability.EvalGradePairwiseV1)) &&
				(!orgEval || r.Kind != runkind.EvalTrial || slices.Contains(w.ProtocolCapabilities, capability.EvalTrialV1))
		}
		matches := func(w store.ListWorkersByUserRow, assumed ...string) bool {
			if !evalProtocol(w) {
				return false
			}
			if !orgEval && (r.Kind != runkind.EvalGrade || !r.ModelProviderKeyMode.Valid) {
				return true
			}
			caps := w.ProtocolCapabilities
			if len(assumed) > 0 {
				caps = append(slices.Clone(caps), assumed...)
			}
			return workerSupportsProvider(store.Worker{ProtocolCapabilities: caps}, r.Harness, r.Kind, r.ModelProviderKeyMode.String, r.EgressProfileID.Valid)
		}
		workers, err := s.q.ListWorkersByUser(ctx, r.UserID)
		if err != nil {
			slog.Error("health: list eval workers", "run_id", r.ID, "error", err)
		} else if !slices.ContainsFunc(workers, func(w store.ListWorkersByUserRow) bool { return matches(w) }) {
			if !orgEval {
				return unavailable
			}
			if r.Kind == runkind.EvalTrial && !slices.ContainsFunc(workers, func(w store.ListWorkersByUserRow) bool {
				return online(w) && slices.Contains(w.ProtocolCapabilities, capability.EvalTrialV1)
			}) {
				return reasonNoEvalTrialCapableWorker
			}
			if !slices.ContainsFunc(workers, evalProtocol) {
				return unavailable
			}
			if slices.ContainsFunc(workers, func(w store.ListWorkersByUserRow) bool {
				return !slices.Contains(w.ProtocolCapabilities, capability.CodexProviderOperatorV1) &&
					matches(w, capability.CodexProviderOperatorEvalV1, capability.CodexProviderOperatorV1)
			}) {
				return reasonNoCodexProviderOperatorCapableWorker
			}
			if slices.ContainsFunc(workers, func(w store.ListWorkersByUserRow) bool {
				return (!slices.Contains(w.ProtocolCapabilities, capability.CodexRuntimeV3) || !slices.Contains(w.ProtocolCapabilities, capability.CodexRuntimeV4)) &&
					matches(w, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CodexProviderOperatorEvalV1)
			}) {
				return reasonNoCurrentCodexRuntime
			}
			return reasonNoProviderCapableWorker
		}
	}
	n, err := s.q.CountOnlineWorkersForUser(ctx, r.UserID)
	if err != nil {
		slog.Error("health: count online workers", "error", err)
		return reasonWaitingWorker
	}
	if n == 0 {
		return reasonNoWorker
	}
	// A run whose required_capabilities no online worker can satisfy is genuinely
	// UNPLACEABLE (PRD #84 M3) — the most actionable reason once a worker IS online — so it
	// is resolved BEFORE the priority-class re-label below: a yield/restored message would
	// hide the real block. Gated by the capability-aware kill-switch (default ON, same fail
	// direction as the claim path in service.go): with the flag OFF the fleet claims
	// best-effort, so there is no "eligible worker" concept to report and this stays silent.
	// This lookup runs for aged queued runs and the gated early Docker probe.
	// A failed read falls through instead of inventing a capability reason.
	if len(r.RequiredCapabilities) > 0 && capAware {
		m, cerr := s.q.CountOnlineWorkersSatisfyingCaps(ctx, store.CountOnlineWorkersSatisfyingCapsParams{
			UserID:               r.UserID,
			RequiredCapabilities: r.RequiredCapabilities,
		})
		if cerr != nil {
			slog.Error("health: count online workers satisfying caps", "run_id", r.ID, "error", cerr)
		} else if m == 0 {
			return reasonNoEligibleWorker
		}
	}
	// PRD #1226 M1: an INTERLOCKED run (completion_contract_version set) whose owner has NO online
	// worker implementing the completion protocol is genuinely UNPLACEABLE — the run's
	// non-bypassable claim clause (ClaimRun's 'completion_interlock_v1' = ANY(worker_protocol_caps))
	// can never be satisfied. Placed right after the ordinary capability-gap rung and AHEAD of the
	// priority-class re-label, for the same reason that rung is: an actionable "provision a capable
	// worker" block must not be hidden behind a yield/restored message. NOT gated by the interlock
	// switch — a run that IS interlocked is subject to the claim clause regardless of the flag
	// (flipping the kill-switch off stamps no NEW run but leaves stamped runs interlocked).
	// Aged runs and the gated early Docker probe reach this lookup; read errors fall through.
	if r.CompletionContractVersion.Valid {
		p, perr := s.q.CountOnlineWorkersSatisfyingProtocol(ctx, r.UserID)
		if perr != nil {
			slog.Error("health: count online workers satisfying completion protocol", "run_id", r.ID, "error", perr)
		} else if p == 0 {
			return reasonNoCompletionCapableWorker
		}
	}
	// PRD #2865: a GUARDED run (ci_config_guard) whose owner has NO online worker reporting
	// ci_config_guard_v1 is genuinely UNPLACEABLE: ClaimRun's standalone guard clause can never be
	// satisfied. Same placement and degrade rules as the completion-protocol rung above.
	if r.CiConfigGuard {
		g, gerr := s.q.CountOnlineWorkersSatisfyingCIConfigGuard(ctx, r.UserID)
		if gerr != nil {
			slog.Error("health: count online workers satisfying CI-config guard", "run_id", r.ID, "error", gerr)
		} else if g == 0 {
			return reasonNoCIConfigGuardCapableWorker
		}
	}
	// PRD #4173: a run on a LINKED repo with no online issue_key_v1 worker is unplaceable; a
	// failed read falls through like the rungs above.
	if r.RepoLinked && r.RepoID.Valid {
		if q, ok := s.q.(interface {
			IssueKeyWorkerMissingForRepo(context.Context, store.IssueKeyWorkerMissingForRepoParams) (bool, error)
		}); ok {
			missing, merr := q.IssueKeyWorkerMissingForRepo(ctx, store.IssueKeyWorkerMissingForRepoParams{RepoID: uuid.UUID(r.RepoID.Bytes), UserID: r.UserID})
			if merr != nil {
				slog.Error("health: check issue_key_v1 workers for linked repo", "run_id", r.ID, "error", merr)
			} else if missing {
				return reasonNoIssueKeyCapableWorker
			}
		}
	}
	// PRD #4416 M2/M4: a lead-lane run that receives repo or user variables with no online run_env worker
	// is unplaceable. The lane is decided in SQL from the run row (the review-target half is not
	// on the health row), so the Go pre-gate only skips the lookup for kinds that never receive
	// variables; a failed read falls through like the rungs above.
	if r.RepoID.Valid && RunEnvDelivered(r.Kind, false, r.EgressProfileID.Valid) {
		if q, ok := s.q.(interface {
			RunEnvWorkerMissingForRun(context.Context, store.RunEnvWorkerMissingForRunParams) (bool, error)
		}); ok {
			missing, merr := q.RunEnvWorkerMissingForRun(ctx, store.RunEnvWorkerMissingForRunParams{RunID: r.ID, UserID: r.UserID})
			if merr != nil {
				slog.Error("health: check run_env workers for run", "run_id", r.ID, "error", merr)
			} else if missing {
				return reasonNoRunEnvCapableWorker
			}
		}
	}
	sourceCapablePeerConfirmed := false
	if r.RepoAgentSourceRequired || r.RepoAgentSourceCommit.Valid {
		if q, ok := s.q.(interface {
			CountOnlineWorkersSatisfyingRepoAgentSource(context.Context, uuid.UUID) (int64, error)
		}); ok {
			n, err := q.CountOnlineWorkersSatisfyingRepoAgentSource(ctx, r.UserID)
			if err != nil {
				slog.Error("health: count repo agent source capable workers", "run_id", r.ID, "error", err)
			} else if n == 0 {
				return withAssignedRepoAgentSourceGap(reasonNoRepoAgentSourceCapableWorker, sourceGap)
			} else {
				sourceCapablePeerConfirmed = n > 0
			}
		}
	}
	if r.AgentSourceRequested.Valid {
		if q, ok := s.q.(interface {
			CountOnlineWorkersSatisfyingAgentSourceRequest(context.Context, uuid.UUID) (int64, error)
		}); ok {
			n, err := q.CountOnlineWorkersSatisfyingAgentSourceRequest(ctx, r.UserID)
			if err != nil {
				slog.Error("health: count agent-source-request capable workers", "run_id", r.ID, "error", err)
			} else if n == 0 {
				return withAssignedRepoAgentSourceGap(reasonNoAgentSourceRequestCapableWorker, sourceGap)
			}
		}
	}
	// Issue #4005: ClaimRun applies both clauses to one worker, so a fleet that splits them
	// passes both rungs above yet cannot claim the run. Same intersection idea as the
	// CountOnlineWorkersSatisfyingCodexCompletion rung below.
	if (r.RepoAgentSourceRequired || r.RepoAgentSourceCommit.Valid) && r.AgentSourceRequested.Valid {
		if q, ok := s.q.(interface {
			CountOnlineWorkersSatisfyingRepoAgentSourceAndRequest(context.Context, uuid.UUID) (int64, error)
		}); ok {
			n, err := q.CountOnlineWorkersSatisfyingRepoAgentSourceAndRequest(ctx, r.UserID)
			if err != nil {
				slog.Error("health: count repo agent source and request capable workers", "run_id", r.ID, "error", err)
			} else if n == 0 {
				return withAssignedRepoAgentSourceGap(reasonNoRepoAgentSourceAndRequestCapableWorker, sourceGap)
			}
		}
	}
	if r.Kind == "prompt" && r.CiConfigGuard && r.CiArtifactsAttached {
		if q, ok := s.q.(interface {
			CountOnlineWorkersSatisfyingCIArtifacts(context.Context, uuid.UUID) (int64, error)
		}); ok {
			n, err := q.CountOnlineWorkersSatisfyingCIArtifacts(ctx, r.UserID)
			if err != nil {
				slog.Error("health: count CI artifact capable workers", "error", err)
			} else if n == 0 {
				return "no online worker supports CI artifact inputs (ci_artifacts_v1); provision a capable worker"
			}
		}
	}
	// PRD #1332 M5A (D3): a CODEX-INDICATING run whose owner has NO online worker advertising the
	// codex_harness_v1 protocol capability is genuinely UNPLACEABLE — the run's non-bypassable Codex
	// claim clause (ClaimRun's 'codex_harness_v1' = ANY(worker_protocol_caps)) can never be
	// satisfied. Placed right after the completion-capability rung and AHEAD of the priority-class
	// re-label, for the same reason: an actionable "provision a capable worker" block must not be
	// hidden behind a yield/restored message. The Codex-indicating test mirrors the claim gate's
	// fail-closed all-three check (harness OR either M1 sentinel), so the pill and the claim can
	// never disagree. In M5A only internal Codex rows exist, so this fires for them alone.
	// Aged runs and the gated early Docker probe reach this lookup; read errors fall through.
	if !orgEvalEligible && (r.Harness == harnessCodex || r.CodexMaterialRevision.Valid || r.CodexSecretID.Valid) {
		c, cerr := s.q.CountOnlineWorkersSatisfyingCodexHarness(ctx, r.UserID)
		if cerr != nil {
			slog.Error("health: count online workers satisfying codex harness", "run_id", r.ID, "error", cerr)
		} else if c == 0 {
			return reasonNoCodexCapableWorker
		}
		current, currentErr := s.q.CountOnlineWorkersSatisfyingCodexRuntime(ctx, r.UserID)
		if currentErr != nil {
			slog.Error("health: count current Codex runtime workers", "run_id", r.ID, "error", currentErr)
		} else if current == 0 {
			return reasonNoCurrentCodexRuntime
		}
	}
	// Provider-bound runs need one worker satisfying their frozen engine's full
	// provider protocol intersection. Keep this ahead of the priority re-label.
	// Read errors fall through, as with the other capability rungs.
	if r.ModelProviderKeyMode.Valid && !orgEvalEligible {
		// ModelProviderKeyMode drives the Codex operator term of the count (PRD #5028 D4); a Claude run and a
		// Codex user_key run ignore it.
		// ModelProviderID and ModelProviderRevision name the pinned revision whose per-model effort keys a worker
		// must admit (issue #5115 D5); a run with no pinned revision leaves them NULL and adds no term.
		params := store.CountOnlineWorkersSatisfyingProviderParams{UserID: r.UserID, Engine: r.Harness, Kind: r.Kind, ModelProviderKeyMode: r.ModelProviderKeyMode,
			ModelProviderID: r.ModelProviderID, ModelProviderRevision: r.ModelProviderRevision}
		if r.EvalGradePairwise {
			params.EvalGradeRunID = pgconv.UUID(r.ID)
		}
		c, cerr := s.q.CountOnlineWorkersSatisfyingProvider(ctx, params)
		if cerr != nil {
			slog.Error("health: count online workers satisfying provider", "run_id", r.ID, "error", cerr)
		} else if c == 0 {
			// Tell a fleet missing only provider_model_effort_v1 from one missing more, first of all the specific
			// reasons below: the second count drops only the effort term (provider revision unset), the same
			// base-count idiom as the operator re-count. A failed re-count falls through to today's reasons.
			if r.ModelProviderID.Valid {
				base := params
				base.ModelProviderID = pgtype.UUID{}
				base.ModelProviderRevision = pgtype.Int4{}
				n, berr := s.q.CountOnlineWorkersSatisfyingProvider(ctx, base)
				if berr != nil {
					slog.Error("health: count online workers satisfying provider (without effort term)", "run_id", r.ID, "error", berr)
				} else if n > 0 {
					return reasonNoProviderEffortCapableWorker
				}
			}
			// Tell a fleet missing only codex_provider_operator_v1 from one missing more: the second count
			// drops only the operator requirement (mode unset), the same base-count idiom as the job runner
			// below. A failed re-count falls through to today's reasons.
			if r.Harness == harnessCodex && r.ModelProviderKeyMode.String == providerKeyModeOperator {
				base := params
				base.ModelProviderKeyMode = pgtype.Text{}
				n, berr := s.q.CountOnlineWorkersSatisfyingProvider(ctx, base)
				if berr != nil {
					slog.Error("health: count online workers satisfying provider (without operator mode)", "run_id", r.ID, "error", berr)
				} else if n > 0 {
					return reasonNoCodexProviderOperatorCapableWorker
				}
			}
			if r.Kind == runkind.Judge && r.Harness == harnessClaude {
				return reasonNoProviderJudgeCapableWorker
			}
			if r.Kind == runkind.Judge && r.Harness == harnessCodex {
				return reasonNoCodexProviderJudgeCapableWorker
			}
			if r.Kind == runkind.Job && r.Harness == harnessClaude {
				return reasonNoProviderJobCapableWorker
			}
			// A provider-bound plan or code checker, Codex (PRD #4574 M2) or Claude (PRD #4322 M2, D27),
			// reads this generic reason: no dedicated string exists for codex_provider_checker_v1 or
			// claude_provider_checker_v1, which the same count requires for kind cross_check. The
			// cross-check rungs below are never reached for such a run while this count is 0.
			return reasonNoProviderCapableWorker
		}
	}
	// PRD #1551 M4 (D6): a CUSTOM-Codex-root run whose owner has NO online worker advertising BOTH
	// codex_harness_v1 AND codex_custom_model_v1 is genuinely UNPLACEABLE — the run's non-bypassable
	// custom-model claim clause can never be satisfied. r.CodexCustomRoot is the SQL-computed
	// projection of that exact clause (task-review/judge/chat already excluded there), so the pill and
	// the claim gate can never disagree. Placed right after the plain Codex-harness rung and AHEAD of
	// the priority-class re-label, for the same reason those rungs are: an actionable "provision a
	// capable worker" block must not be hidden behind a yield/restored message.
	// Aged runs and the gated early Docker probe reach this lookup; read errors fall through.
	if r.CodexCustomRoot && !orgEvalEligible {
		c, cerr := s.q.CountOnlineWorkersSatisfyingCustomCodex(ctx, store.CountOnlineWorkersSatisfyingCustomCodexParams{UserID: r.UserID, PhaseModelsRequired: r.PhaseModelsRequired})
		if cerr != nil {
			slog.Error("health: count online workers satisfying custom codex", "run_id", r.ID, "error", cerr)
		} else if c == 0 {
			return reasonNoCustomCodexCapableWorker
		}
	}
	// A lead-lane run with planning settings needs its harness-specific phase capability.
	// r.PhaseModelsRequired is the SQL projection of ClaimRun's clause.
	if r.PhaseModelsRequired {
		c, cerr := s.q.CountOnlineWorkersSatisfyingPhaseModels(ctx, store.CountOnlineWorkersSatisfyingPhaseModelsParams{UserID: r.UserID, Harness: r.Harness})
		if cerr != nil {
			slog.Error("health: count online workers satisfying phase models", "run_id", r.ID, "error", cerr)
		} else if c == 0 {
			return reasonNoPhaseModelsCapableWorker
		}
	}
	// Issue #5207: a run whose claim would carry planning_wall_fresh is claimable only by a worker
	// advertising planning_wall_fresh_v1. r.PlanningWallFreshRequired is the SQL projection of ClaimRun's
	// clause. A profile-bound run never reaches this rung (isolatedLaneReason answers it first), and its
	// reason surfaces only past the queued threshold when no earlier reason answered (the gated early Docker
	// probe may evaluate it but keeps only a Docker reason). A zero count proves ClaimRun
	// refuses every worker currently marked online; a positive one proves nothing more and falls through. A
	// failed lease or count read also falls through.
	if reason := s.planningWallFreshReason(ctx, r); reason != "" {
		return reason
	}
	// PRD #1908 (D-A): a queued JOB whose owner has NO online non-docker worker advertising
	// job_runner_v1 is genuinely UNPLACEABLE (ClaimRun's non-bypassable job clause can never be
	// satisfied). Same placement, guard and degrade rules as the Codex rungs above.
	if r.Kind == runkind.Job {
		// PRD #1909 M1: a job stamped with runs.job_protocol also needs 'job_files_v1'. A profile-bound
		// job (PRD #1976, runs.egress_profile_id) never reaches this rung: queuedReason returns
		// isolatedLaneReason for it first, and this count excludes ephemeral (lane) workers.
		// PRD #4322 M1b: a provider-bound job also needs claude_provider_v1 and claude_provider_job_v1 on
		// the SAME non-Docker worker (RequiresProviderJob).
		c, cerr := s.q.CountOnlineWorkersSatisfyingJobRunner(ctx, store.CountOnlineWorkersSatisfyingJobRunnerParams{
			UserID: r.UserID, RequiresJobFiles: r.JobProtocol.Valid, RequiresProviderJob: r.ModelProviderKeyMode.Valid,
		})
		if cerr != nil {
			slog.Error("health: count online workers satisfying job runner", "run_id", r.ID, "error", cerr)
		} else if c == 0 {
			if r.ModelProviderKeyMode.Valid {
				// Tell a fleet with no job runner at all from one whose job runners lack the provider
				// capabilities: the second count drops only the provider requirement.
				base, berr := s.q.CountOnlineWorkersSatisfyingJobRunner(ctx, store.CountOnlineWorkersSatisfyingJobRunnerParams{
					UserID: r.UserID, RequiresJobFiles: r.JobProtocol.Valid,
				})
				if berr != nil {
					slog.Error("health: count online workers satisfying job runner (base)", "run_id", r.ID, "error", berr)
				} else if base > 0 {
					return reasonNoProviderJobCapableWorker
				}
			}
			return reasonNoJobCapableWorker
		}
	}
	// PRD #1230: a semantic-enrolled lead or its plan-stage checker child whose owner has NO online
	// worker with the matching semantic capability is unplaceable; the lookup is optional (fakes) and
	// a read error falls through to the generic reasons.
	if sq, ok := s.q.(interface {
		GetRunSemanticHealth(context.Context, store.GetRunSemanticHealthParams) (store.GetRunSemanticHealthRow, error)
	}); ok {
		sem, serr := sq.GetRunSemanticHealth(ctx, store.GetRunSemanticHealthParams{RunID: r.ID, UserID: r.UserID})
		if serr != nil {
			slog.Error("health: read semantic enrollment", "run_id", r.ID, "error", serr)
		} else if sem.PlanCheckerEnrolled && sem.PlanCheckerCapable == 0 {
			return reasonNoSemanticPlanCheckerCapableWorker
		} else if sem.OwnerSteeringEnrolled && sem.OwnerSteeringCapable == 0 {
			return reasonNoOwnerSteeringCapableWorker
		} else if sem.LeadEnrolled && r.Kind != runkind.CrossCheck && sem.PublicationCapable == 0 {
			return reasonNoSemanticPublicationCapableWorker
		}
	}
	// All protocol requirements must be present on one worker. A separate count for each
	// capability can falsely report a split fleet as capable.
	if r.CompletionContractVersion.Valid && (r.Harness == harnessCodex || r.CodexMaterialRevision.Valid || r.CodexSecretID.Valid) {
		c, cerr := s.q.CountOnlineWorkersSatisfyingCodexCompletion(ctx, store.CountOnlineWorkersSatisfyingCodexCompletionParams{
			UserID: r.UserID, CustomRoot: r.CodexCustomRoot,
		})
		if cerr != nil {
			slog.Error("health: count workers satisfying Codex completion protocol", "run_id", r.ID, "error", cerr)
		} else if c == 0 {
			return reasonNoCodexCompletionCapableWorker
		}
	}
	// The snapshot is absent from ListActiveRunsForHealth's projection. Read it only
	// after the queued threshold (or the early docker-allowlist probe), then inspect the owner's fleet for the protocol
	// capability ClaimRun requires. A failed read falls through.
	if run, rerr := s.q.GetRunByID(ctx, r.ID); rerr != nil {
		slog.Error("health: read cross-check requirement", "run_id", r.ID, "error", rerr)
	} else if run.PlanCrossCheckRequired || run.Kind == "cross_check" {
		// Code children have strict local affinity, even after the plan grace.
		// Use their persisted stage before interpreting the plan protocol query.
		if run.Kind == "cross_check" {
			if q, ok := s.q.(*store.Queries); ok {
				cc, err := q.GetCrossCheckByChild(ctx, pgconv.UUID(run.ID))
				if err == nil && cc.Stage == "code" {
					return reasonNoCrossCheckWorker
				}
			}
		}
		requiredProtocol := capability.CrossCheckV1
		protocolAvailable := true
		if run.Kind == "cross_check" {
			round, err := s.q.GetCrossCheckChildProtocol(ctx, run.ID)
			if err != nil {
				slog.Error("health: read cross-check child protocol", "run_id", run.ID, "error", err)
				protocolAvailable = false
			} else if round > 1 {
				requiredProtocol = capability.CrossCheckRoundsV1
			}
		}
		if protocolAvailable {
			workers, werr := s.q.ListWorkersByUser(ctx, r.UserID)
			if werr != nil {
				slog.Error("health: read cross-check capable workers", "run_id", r.ID, "error", werr)
			} else {
				capable := false
				// capableIgnoringCodexLead: a worker that would qualify but for
				// cross_check_codex_lead_v1, which only a Claude checker child needs.
				capableIgnoringCodexLead := false
				capableIgnoringCurrentRuntime := false
				claudeChecker := run.Kind == "cross_check" && run.Harness == harnessClaude
				for _, worker := range workers {
					if worker.Status == "online" && store.WorkerAcceptsNewIntake(store.Worker{
						ManualCordonedAt:  worker.ManualCordonedAt,
						DrainingSince:     worker.DrainingSince,
						MaintenanceFenced: worker.MaintenanceFenced,
						MaintenancePhase:  worker.MaintenancePhase,
						HibernationState:  worker.HibernationState,
					}) && !worker.Ephemeral && !worker.IsolatedLane &&
						slices.Contains(worker.ProtocolCapabilities, capability.CrossCheckV1) &&
						slices.Contains(worker.ProtocolCapabilities, requiredProtocol) &&
						(!r.CrossCheckPinRequired || slices.Contains(worker.ProtocolCapabilities, capability.CrossCheckPinsV1)) &&
						(!r.CodexCustomRoot || slices.Contains(worker.ProtocolCapabilities, capability.CodexCustomModelV1)) &&
						(!r.PhaseModelsRequired || slices.Contains(worker.ProtocolCapabilities, phaseModelsCapability(Harness(r.Harness)))) &&
						((run.Harness != harnessCodex && !run.CodexMaterialRevision.Valid && !run.CodexSecretID.Valid) || (slices.Contains(worker.ProtocolCapabilities, capability.CodexHarnessV1) && slices.Contains(worker.ProtocolCapabilities, capability.CodexRuntimeV2))) {
						requiresRuntime := run.Harness == harnessCodex || run.CodexMaterialRevision.Valid || run.CodexSecretID.Valid
						if requiresRuntime && (!slices.Contains(worker.ProtocolCapabilities, capability.CodexRuntimeV3) || !slices.Contains(worker.ProtocolCapabilities, capability.CodexRuntimeV4)) {
							if !claudeChecker || slices.Contains(worker.ProtocolCapabilities, capability.CrossCheckCodexLeadV1) {
								capableIgnoringCurrentRuntime = true
							}
							continue
						}
						capableIgnoringCodexLead = true
						if !claudeChecker || slices.Contains(worker.ProtocolCapabilities, capability.CrossCheckCodexLeadV1) {
							capable = true
							break
						}
					}
				}
				if !capable {
					if capableIgnoringCurrentRuntime {
						return reasonNoCurrentCodexRuntime
					}
					if capableIgnoringCodexLead {
						return reasonNoCrossCheckCodexLeadCapableWorker
					}
					if requiredProtocol == capability.CrossCheckRoundsV1 {
						return reasonNoCrossCheckRoundsCapableWorker
					}
					if r.CrossCheckPinRequired {
						return reasonNoCrossCheckPinCapableWorker
					}
					if r.Kind == "cross_check" {
						return reasonNoCrossCheckWorker
					}
					return reasonNoCrossCheckCapableWorker
				}
			}
		}
	}
	if r.Kind == "cross_check" {
		return reasonNoCrossCheckWorker
	}
	// A queued run the kind-derived priority DEMOTED (PRD #320 D9) is not stuck — it is
	// yielding to interactive work — so its owner gets a reason that says so rather than the
	// generic wait. The class comes from the SAME SQL function ClaimRun's ORDER BY ranks by
	// (fn_run_priority_class), so the reason and the claim order can never disagree.
	// Only aged runs and the gated early Docker probe reach this lookup. Normal/expedited
	// results and read errors fall through to the generic reasons below.
	switch s.queuedPriorityClass(ctx, now, r) {
	case "background":
		return reasonDeprioritized
	case "restored":
		return reasonRestored
	}
	// PRD #361 (issue #512 M2): a repo-bearing queued run that NO online worker is ELIGIBLE
	// to claim. CountOnlineEligibleWorkersForRepo threads the docker allowlist fence AND the
	// capability subset (capAware mirrored from the same kill-switch the claim path reads), so
	// it and the claim gate can never disagree on ELIGIBILITY. It is an eligibility count, NOT
	// an availability one: it deliberately ignores draining/busy (a draining worker is still
	// counted). That is what keeps this rung honest — excluding draining would misattribute a
	// transient all-draining fleet (during a worker roll) to the docker allowlist, and the
	// draining/busy axis is owned by the generic free-slot logic below instead. We reach here
	// only past the capability-gap rung above, so for a cap-requiring run the fleet already
	// HAS the required caps somewhere (that rung is fence-blind); elig==0 then isolates the
	// docker allowlist fence as the remaining PERSISTENT blocker — every worker that could
	// otherwise take it is a Docker worker and the repo is not allowlisted — which is exactly
	// reasonRepoNotDockerAllowedAdmin/Member, a condition that does not clear on its own the way a roll
	// does. A repo-less run (judge, repoID invalid) never trips this. On a nil reader or any
	// read error we degrade to the generic free-slot logic below. The gated early Docker
	// probe also reaches this rung, and the Admin/Member variant follows
	// the run OWNER's is_admin (repoNotDockerAllowedReason).
	if r.RepoID.Valid && s.dockerAllowlist != nil {
		if al, aerr := s.dockerAllowlist.DockerRepoAllowlist(ctx); aerr != nil {
			slog.Error("health: docker allowlist for queued reason", "error", aerr)
		} else {
			elig, eerr := s.q.CountOnlineEligibleWorkersForRepo(ctx, store.CountOnlineEligibleWorkersForRepoParams{
				UserID:               r.UserID,
				DockerRepoAllowlist:  al,
				RepoID:               uuid.UUID(r.RepoID.Bytes),
				Kind:                 r.Kind,
				RequiredCapabilities: r.RequiredCapabilities,
				CapabilityAware:      capAware,
			})
			if eerr != nil {
				slog.Error("health: count eligible workers for repo", "error", eerr)
			} else if elig == 0 {
				return s.repoNotDockerAllowedReason(ctx, r.UserID)
			}
		}
	}
	// PRD #1497 M1 (D19): a run whose ONLY worker that could claim it is the incarnation a
	// server-side wall park RELEASED is unplaceable until that worker restarts (a restart rotates its
	// snapshot_register_nonce → a fresh, claimable incarnation) or another worker comes online. When
	// NO online worker can actually claim THIS run (CountOnlineWorkersClaimableForRun mirrors
	// ClaimRun's full per-worker conjunction, incl. the released-pair exclusion) AND released_worker_id
	// still names an online worker, name it so the owner knows the actionable fix. Placed after the
	// capability/repo rungs so their more-specific reasons keep precedence; a read error falls through
	// to the generic reasons below. These counts run for aged queued runs and the
	// gated early Docker probe, not ordinary young-run evaluation.
	if r.ReleasedWorkerID.Valid {
		allowlist := []uuid.UUID{}
		if s.dockerAllowlist != nil {
			if al, aerr := s.dockerAllowlist.DockerRepoAllowlist(ctx); aerr != nil {
				slog.Error("health: docker allowlist for released-worker reason", "error", aerr)
			} else {
				if al != nil {
					allowlist = al
				}
			}
		}
		// PRD #4212: the live lease, read once for this count (this block is per run, not a loop). A
		// failed read skips the count, as a failed count below does: the reason falls through to the
		// generic ones.
		lease, lerr := s.currentEphemeralLease(ctx)
		if lerr != nil {
			slog.Error("health: ephemeral lease for released-worker reason", "run_id", r.ID, "error", lerr)
		} else if claimable, cerr := s.q.CountOnlineWorkersClaimableForRun(ctx, store.CountOnlineWorkersClaimableForRunParams{
			RunID:                    r.ID,
			CodexCuratedModels:       codexCuratedModelsSlice(),
			AffinityCutoff:           pgconv.Time(now.Add(-s.p.WorkerAffinityCeiling)),
			StaleRequeueCutoff:       StaleRequeueCutoff(now, s.p.WorkerStaleRequeueGrace),
			CrossCheckEvaluatedAt:    pgconv.Time(now),
			CrossCheckAffinityCutoff: pgconv.Time(now.Add(-s.p.WorkerAffinityGrace)),
			HeartbeatCutoff:          pgconv.Time(now.Add(-s.p.WorkerHeartbeatStale)),
			DockerRepoAllowlist:      allowlist,
			WorkerDockerEnabled:      s.effectiveDockerTier,
			CapabilityAware:          capAware,
			EphemeralLease:           LeaseInterval(lease),
		}); cerr != nil {
			slog.Error("health: count workers claimable for run", "run_id", r.ID, "error", cerr)
		} else if claimable.Claimable == 0 {
			if wkr, werr := s.q.GetWorkerByID(ctx, uuid.UUID(r.ReleasedWorkerID.Bytes)); werr == nil &&
				wkr.LastHeartbeatAt.Valid && !wkr.LastHeartbeatAt.Time.Before(now.Add(-s.p.WorkerHeartbeatStale)) {
				if r.ReleasedByMemoryPark {
					return fmt.Sprintf("waiting for another worker, or restart worker %s (its previous process was released by a memory-pressure park)", wkr.Name)
				}
				return fmt.Sprintf("waiting for another worker, or restart worker %s (its previous process was released at the time limit)", wkr.Name)
			}
		}
	}
	if sourceGap {
		if until, pinned := s.liveAssignedPin(now, r, gapWorker); pinned {
			// ClaimRun still pins peers to the live assigned worker: the hold form, so the run
			// is neither nudged nor alarmed while the pin really holds.
			return withHeldRepoAgentSourceGap(staleRequeuePinReason(until, r.StaleRequeueWorkerName), true)
		}
		// The capability count establishes a peer, not its claimability. Only the
		// composed eligibility projection establishes current unavailability.
		// A source-capable worker and a separate worker that meets the run's other needs
		// are not one compatible peer: require the composed StrictEligible count.
		if sourceCapablePeerConfirmed && eligibilityErr == nil && eligibility.StrictEligible > 0 && eligibility.Claimable == 0 {
			return reasonAssignedRepoAgentSourceGap + sourcePeerUnavailableSuffix
		}
		return reasonAssignedRepoAgentSourceGap
	}
	free, err := s.q.CountOnlineWorkersWithFreeSlotForUser(ctx, r.UserID)
	if err != nil {
		slog.Error("health: count online workers with free slot", "error", err)
		return reasonWaitingWorker
	}
	if free == 0 {
		return reasonAllWorkersBusy
	}
	return reasonWaitingWorker
}

func (s *Service) youngQueuedTarget(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, th healthThresholds) (string, string) {
	if reason := s.queuedPrerequisiteReason(ctx, now, r, th); reason != "" {
		if reason == reasonCustodyLimit || reason == apitypes.ReasonCustodyRunHoldBound {
			return healthWaitingWorker, reason
		}
		return healthOK, ""
	}
	// Profile-specific placement reasons are not early health flags.
	if r.EgressProfileID.Valid {
		return healthOK, ""
	}
	// Issue #4476: a provenance-held Codex run is never claimable by another worker, so it carries
	// the held reason from the first tick instead of waiting out the young-run grace.
	if r.CodexProvenanceHeld {
		return healthWaitingWorker, codexProvenanceHoldReason(r.CodexProvenanceWorkerName, r.CodexProvenanceRestartRequired)
	}
	_, stalePinned := s.staleRequeuePin(now, r)
	_, ownerHeld := s.ownerHold(now, r)
	manualBlocked := false
	var projection *healthEligibilityResult
	if !stalePinned && !ownerHeld {
		counts, err := s.workerEligibilityForHealth(ctx, now, r.ID, s.capabilityAwareOn(ctx))
		projection = &healthEligibilityResult{counts: counts, err: err}
		manualBlocked = (err == nil && manualCordonWaitReason(counts) != "") ||
			(err != nil && r.HealthReason.Valid && isManualCordonWaitReason(r.HealthReason.String))
	}
	if stalePinned || ownerHeld || manualBlocked {
		reason := s.queuedReasonAfterPrerequisites(ctx, now, r, projection, true)
		if isManualCordonWaitReason(reason) || isStaleRequeuePinReason(reason) {
			return healthWaitingWorker, reason
		}
	}
	return s.earlyDockerAllowlistTarget(ctx, now, r, projection)
}

// Prerequisites are already checked. Only an online-but-repo-ineligible fleet
// invokes the full remaining resolver, preserving capability and other blockers
// ahead of the Docker-specific owner lookup. Failed probes stay quiet.
func (s *Service) earlyDockerAllowlistTarget(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, projection *healthEligibilityResult) (string, string) {
	if !r.RepoID.Valid || r.EgressProfileID.Valid || s.dockerAllowlist == nil {
		return healthOK, ""
	}
	online, err := s.q.CountOnlineWorkersForUser(ctx, r.UserID)
	if err != nil {
		slog.Error("health: count online workers for early docker allowlist reason", "run_id", r.ID, "error", err)
		return healthOK, ""
	}
	if online == 0 {
		return healthOK, ""
	}
	al, err := s.dockerAllowlist.DockerRepoAllowlist(ctx)
	if err != nil {
		slog.Error("health: docker allowlist for early reason", "run_id", r.ID, "error", err)
		return healthOK, ""
	}
	elig, err := s.q.CountOnlineEligibleWorkersForRepo(ctx, store.CountOnlineEligibleWorkersForRepoParams{
		UserID:               r.UserID,
		DockerRepoAllowlist:  al,
		RepoID:               uuid.UUID(r.RepoID.Bytes),
		Kind:                 r.Kind,
		RequiredCapabilities: r.RequiredCapabilities,
		CapabilityAware:      s.capabilityAwareOn(ctx),
	})
	if err != nil {
		slog.Error("health: count eligible workers for early reason", "run_id", r.ID, "error", err)
		return healthOK, ""
	}
	if elig != 0 {
		return healthOK, ""
	}
	if reason := s.queuedReasonAfterPrerequisites(ctx, now, r, projection, false); isRepoNotDockerAllowedReason(reason) {
		return healthWaitingWorker, reason
	}
	return healthOK, ""
}

// isolatedLaneReason is queuedReason's rung for a profile-bound run, which only an
// api-provisioned lane worker can claim. It names the two blocks no lane worker will ever
// clear before the generic wait: a docker requirement (the lane has no DinD sidecar), the lane
// not being enabled on this deployment (issue #1965), and the instance ephemeral-worker
// kill-switch being off (the provisioner is the lane's only source).
// A nil reader or a read error cannot tell, so it reports the generic wait rather than
// inventing a block on a failed lookup.
func (s *Service) isolatedLaneReason(ctx context.Context, r store.ListActiveRunsForHealthRow) string {
	if slices.Contains(r.RequiredCapabilities, capability.Docker) {
		return reasonIsolatedLaneNeedsDocker
	}
	if s.isolatedLaneDisabled {
		return reasonIsolatedLaneNotEnabled
	}
	if s.ephemeralSettings != nil {
		on, err := s.ephemeralSettings.EphemeralWorkersEnabled(ctx)
		if err != nil {
			slog.Error("health: read ephemeral kill-switch", "run_id", r.ID, "error", err)
		} else if !on {
			return reasonIsolatedLaneProvisioningOff
		}
	}
	return reasonWaitingIsolatedLane
}

// capabilityAwareOn reads the capability-aware scheduling kill-switch, nil-safe and
// DEFAULTING ON (a nil reader — tests, or a deployment without a settings cache — or a
// read error both leave it true), IDENTICALLY to the claim path in service.go. A run
// the claim gate is fencing for want of an eligible worker must surface its
// capability-specific reason in exactly the flag state that fencing happens in; a
// different fail direction here would report "no eligible worker" for a run the fleet
// is in fact claiming best-effort (flag off), or hide it for a run being fenced.
func (s *Service) capabilityAwareOn(ctx context.Context) bool {
	if s.capabilitySettings == nil {
		return true
	}
	on, err := s.capabilitySettings.CapabilityAwareScheduling(ctx)
	if err != nil {
		return true
	}
	return on
}

// completionInterlockOn reads the completion-interlock switch (PRD #1226 M1, D1; #1626),
// nil-safe and fail-safe. The setting itself defaults ON (no row = on; an explicit "false"
// row is the admin kill-switch), but a nil reader (tests, or a deployment
// without a settings cache) or ANY read error leaves this false: settings.Cache returns an
// error only on a cold read with no valid cached snapshot (a failed refresh over a valid
// cache serves the cached value error-free), and on that error the value is discarded, so a
// momentarily-unreadable setting creates a legacy (unstamped) run. createRun additionally
// stamps only unseeded issue runs; both Claude and Codex can be interlocked.
func (s *Service) completionInterlockOn(ctx context.Context) bool {
	if s.completionInterlock == nil {
		return false
	}
	on, err := s.completionInterlock.CompletionInterlockRollout(ctx)
	if err != nil {
		return false
	}
	return on
}

// verdictUndelivered reports whether the run carries a gate verdict submitted AT OR AFTER
// this gate opened — i.e. the owner has answered and the worker has not acted on it yet
// (issue #182). The predicate, its `>=` boundary and the four-of-six kind list all live in
// RunHasVerdictSinceGateOpened; read that comment before changing either side.
//
// r.StatusSince is passed as the episode boundary rather than re-read in SQL, so this asks
// about exactly the gate the caller's threshold guard just aged. status_since (issue #190)
// moves only on a real status transition, so an incidental row write cannot shift the
// boundary mid-episode the way updated_at could.
//
// A read error degrades to false, which yields the pre-#182 approval_idle. That is the
// conservative direction for a best-effort detector: a nudge the owner has already
// answered is noise, while suppressing one on a gate nobody has touched would hide the
// signal this arm exists to raise. Same shape as toolWindow's degrade-to-zero-value.
func (s *Service) verdictUndelivered(ctx context.Context, r store.ListActiveRunsForHealthRow) bool {
	ok, err := s.q.RunHasVerdictSinceGateOpened(ctx, store.RunHasVerdictSinceGateOpenedParams{
		RunID:        r.ID,
		GateOpenedAt: r.StatusSince,
	})
	if err != nil {
		slog.Error("health: read gate verdict", "run_id", r.ID, "error", err)
		return false
	}
	return ok
}

// isRepoNotDockerAllowedReason reports whether reason is one of the two docker-allowlist
// variants.
func isRepoNotDockerAllowedReason(reason string) bool {
	return reason == reasonRepoNotDockerAllowedAdmin || reason == reasonRepoNotDockerAllowedMember
}

// repoNotDockerAllowedReason picks the docker-allowlist reason variant by the run OWNER's
// is_admin. A read error degrades to the Member variant (the one that names no action the
// owner may be unable to take).
func (s *Service) repoNotDockerAllowedReason(ctx context.Context, ownerID uuid.UUID) string {
	u, err := s.q.GetUserByID(ctx, ownerID)
	if err != nil {
		slog.Error("health: read run owner for docker allowlist reason", "user_id", ownerID, "error", err)
		return reasonRepoNotDockerAllowedMember
	}
	if u.IsAdmin {
		return reasonRepoNotDockerAllowedAdmin
	}
	return reasonRepoNotDockerAllowedMember
}

// queuedCustodyReason shares the claim admission formula between the early
// custody diagnostic and the full queued reason ladder. The per-run hold bound
// (apitypes.ReasonCustodyRunHoldBound) is resolved before the owner-limit arm. A failed per-run read
// falls through; an unavailable setting remains a distinct prerequisite.
func (s *Service) queuedCustodyReason(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow, th healthThresholds) string {
	if r.Kind != "cross_check" {
		if !th.custodyLimitOK {
			return reasonCustodyLimitUnavailable
		}
		if th.custodyOwners != nil {
			if _, possible := th.custodyOwners[r.UserID]; !possible {
				return ""
			}
		}
		adm, cerr := s.q.GetCustodyAdmissionForRun(ctx, store.GetCustodyAdmissionForRunParams{
			UserID: r.UserID, RunID: r.ID, CustodyHoldLimit: th.custodyLimit,
			HeartbeatCutoff: pgconv.Time(now.Add(-s.p.WorkerHeartbeatStale)),
		})
		if cerr != nil {
			slog.Error("health: read custody admission", "run_id", r.ID, "error", cerr)
		} else if adm.RunHoldBoundReached {
			// ClaimRun's hard per-run bound (issue #4162) refuses the run whatever the owner count
			// says, so it is the binding cause and outranks the owner-limit reason.
			return apitypes.ReasonCustodyRunHoldBound
		} else if !adm.ContinuationExempt && adm.AdmissionCountedHolds >= int64(th.custodyLimit) {
			return reasonCustodyLimit
		}
	}
	return ""
}

// queuedPriorityClass resolves the display priority class of a queued run past its
// threshold, or within the gated early Docker probe (PRD #320 D9), from the same
// SQL function ClaimRun's ORDER BY uses, so a
// deprioritized/restored reason can never contradict the claim order. The cutoff is
// built the SAME way service.go builds ClaimRun's — now minus WorkerBackgroundGrace —
// so the D4 fail-open (a demoted run older than the grace collapses to `restored`)
// agrees on both sides.
//
// A read error degrades to "" — an unclassed run — so the caller falls through to the
// generic queuedReason rather than failing the sweep. Same conservative shape as
// verdictUndelivered's degrade-to-false and toolWindow's degrade-to-zero-value: a
// missed pill is noise, never a lost health signal. Only aged queued runs and
// the gated early Docker probe reach this lookup.
func (s *Service) queuedPriorityClass(ctx context.Context, now time.Time, r store.ListActiveRunsForHealthRow) string {
	class, err := s.q.RunPriorityClassForRun(ctx, store.RunPriorityClassForRunParams{
		RunID:                 r.ID,
		BackgroundGraceCutoff: pgconv.Time(now.Add(-s.p.WorkerBackgroundGrace)),
	})
	if err != nil {
		slog.Error("health: read run priority class", "run_id", r.ID, "error", err)
		return ""
	}
	return class
}

// healthThresholds reads all thresholds once per tick (the settings cache is a 5s
// read-through, so this is cheap). Each duration accessor already falls back to its default
// on a read error; healthDur maps a non-positive value to a disabled (zero) signal. The
// custody limit read does NOT fall back (#3150): a nil reader or a read error leaves
// custodyLimitOK false, which queuedReason reports as reasonCustodyLimitUnavailable.
func (s *Service) healthThresholds(ctx context.Context) healthThresholds {
	var limit int32
	limitOK := false
	if s.p.CustodyHoldLimit != nil {
		n, err := s.p.CustodyHoldLimit.CustodyHoldLimit(ctx)
		if err != nil {
			slog.Error("health: read custody_hold_limit", "error", err)
		} else {
			limit, limitOK = n, true
		}
	}
	return healthThresholds{
		custodyLimit:   limit,
		custodyLimitOK: limitOK,
		stall:          healthDur(s.healthSettings.HealthStallSeconds(ctx)),
		toolCall:       healthDur(s.healthSettings.HealthToolCallSeconds(ctx)),
		nearTimeoutPct: healthPct(s.healthSettings.HealthNearTimeoutPct(ctx)),
		queued:         healthDur(s.healthSettings.HealthQueuedSeconds(ctx)),
		approval:       healthDur(s.healthSettings.HealthApprovalSeconds(ctx)),
	}
}

// healthDur turns a settings accessor's (seconds, err) into a duration, mapping a
// non-positive value (0 = disabled, or a read that fell back to a bad value) to a
// zero duration the caller reads as "signal off". The error is already logged by
// the accessor's default fallback path; a strict re-log here would be noise.
func healthDur(secs int, _ error) time.Duration {
	if secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// healthPct turns the near-timeout percentage accessor's (pct, err) into the threshold
// the near-timeout arm compares against, mapping a non-positive value (0 = disabled, or
// a read that fell back to a bad value) to 0 the caller reads as "signal off". The
// error is already logged by the accessor's default fallback path (mirrors healthDur);
// a strict re-log here would be noise. There is NO upper clamp and no RUN_TIMEOUT warn
// — unlike the retired wall-clock seconds threshold, a percentage of a run's own budget is below
// that run's deadline by construction (PRD #1170).
func healthPct(pct int, _ error) int {
	if pct <= 0 {
		return 0
	}
	return pct
}

// runWallClock returns the run's effective wall-clock timeout and whether the run
// has a wall deadline at all (the SweepRunningTimeout exclusion set: not chat/judge,
// not interactive, running, started_at present, positive effTimeout). Shared by
// RunDeadline and the near-timeout health arm so they cannot disagree (D9).
// PRD #1189: budgetExtensionSeconds is folded into effTimeout, so an owner-granted
// extension moves the near-timeout line AND the served deadline together — exactly the
// term SweepRunningTimeout adds to its own interval.
func runWallClock(budgetWallSeconds pgtype.Int4, kind string, interactive bool, status string, startedValid bool, globalTimeout time.Duration, budgetExtensionSeconds, budgetFinalizeSeconds int32) (effTimeout time.Duration, ok bool) {
	if !startedValid || interactive || status != "running" || kind == "chat" || kind == "judge" {
		return 0, false
	}
	effTimeout = globalTimeout
	if budgetWallSeconds.Valid && budgetWallSeconds.Int32 > 0 {
		effTimeout = time.Duration(budgetWallSeconds.Int32) * time.Second
	}
	// PRD #1189 extension term + PRD #1497 finalize term — the same two additive terms the sweep's
	// three-term deadline carries, so the near-timeout line and the park fire together.
	effTimeout += time.Duration(budgetExtensionSeconds) * time.Second
	effTimeout += time.Duration(budgetFinalizeSeconds) * time.Second
	if effTimeout <= 0 {
		return 0, false
	}
	return effTimeout, true
}

// RunDeadline is the one server-computed wall-clock deadline every surface shares
// (D9): started_at + COALESCE(budget_wall_seconds, globalTimeout) + budget_paused_seconds
// + budget_extension_seconds + budget_finalize_seconds (PRD #1497 M1's three-term total),
// or nil when the run has no wall deadline (not running, chat/judge, interactive, or no
// started_at). Pure. It stays nil while PARKED (status != 'running'), by design — a parked
// run has no live deadline; its budget_total_seconds/budget_used_seconds are surfaced instead.
func RunDeadline(startedAt pgtype.Timestamptz, budgetWallSeconds pgtype.Int4, budgetPausedSeconds int32, kind string, interactive bool, status string, globalTimeout time.Duration, budgetExtensionSeconds, budgetFinalizeSeconds int32) *time.Time {
	effTimeout, ok := runWallClock(budgetWallSeconds, kind, interactive, status, startedAt.Valid, globalTimeout, budgetExtensionSeconds, budgetFinalizeSeconds)
	if !ok {
		return nil
	}
	d := startedAt.Time.Add(effTimeout + time.Duration(budgetPausedSeconds)*time.Second)
	return &d
}

// -------------------------------------------------------------------------
// small helpers
// -------------------------------------------------------------------------

// olderThan reports whether ts is valid and at least d in the past relative to now.
func olderThan(now time.Time, ts pgtype.Timestamptz, d time.Duration) bool {
	return ts.Valid && now.Sub(ts.Time) >= d
}

// ownerHold mirrors ClaimRun's draining/maintenance hold. The projection supplies the
// non-time predicate; updated_at plus the affinity ceiling is inclusive, with no
// heartbeat, generation or stale-grace requirement.
func (s *Service) ownerHold(now time.Time, r store.ListActiveRunsForHealthRow) (time.Time, bool) {
	if !r.OwnerHoldPinnable || !r.UpdatedAt.Valid {
		return time.Time{}, false
	}
	until := r.UpdatedAt.Time.Add(s.p.WorkerAffinityCeiling)
	return until, !now.After(until)
}

func ownerHoldReason(until time.Time, workerName string) string {
	who := "its previous worker"
	if workerName != "" {
		who += " " + workerName
	}
	return reasonStaleRequeuePinPrefix + until.UTC().Format(time.RFC3339) + " for " + who +
		" to finish draining or maintenance; another worker may take it after that"
}

// staleRequeuePin reports whether ClaimRun is holding this queued run for its returning worker
// right now (issue #2705) and, if so, the instant the hold ends. It is the Go mirror of the
// effective pin E the provisioning queries use: the non-time half (stale_requeue_pinnable) comes
// from the projection, the time half is status_since + WorkerStaleRequeueGrace, capped by
// updated_at + WorkerAffinityCeiling, which is where ClaimRun lets any worker take the run
// regardless. A zero grace never pins. The grace bound is exclusive and the ceiling bound
// inclusive, matching the SQL comparisons (status_since > cutoff, updated_at >= affinity cutoff).
func (s *Service) staleRequeuePin(now time.Time, r store.ListActiveRunsForHealthRow) (time.Time, bool) {
	if s.p.WorkerStaleRequeueGrace <= 0 || !r.StaleRequeuePinnable || !r.StatusSince.Valid || !r.UpdatedAt.Valid {
		return time.Time{}, false
	}
	graceEnd := r.StatusSince.Time.Add(s.p.WorkerStaleRequeueGrace)
	ceilingEnd := r.UpdatedAt.Time.Add(s.p.WorkerAffinityCeiling)
	if !now.Before(graceEnd) || now.After(ceilingEnd) {
		return time.Time{}, false
	}
	if ceilingEnd.Before(graceEnd) {
		return ceilingEnd, true
	}
	return graceEnd, true
}

// staleRequeuePinReason renders the waiting reason for a pinned run. The deadline leads so a
// clamped render keeps it, and the text is a pure function of (until, name), so it is stable
// across ticks for one episode and the detector does not rewrite it.
func staleRequeuePinReason(until time.Time, workerName string) string {
	who := "its previous worker"
	if workerName != "" {
		who += " " + workerName
	}
	return reasonStaleRequeuePinPrefix + until.UTC().Format(time.RFC3339) + " for " + who +
		" to return; another worker may take it after that"
}

// isStaleRequeuePinReason matches BOTH expected owner holds: stale requeue and
// draining/maintenance. The existing name is retained for the shared lifecycle.
// Match the producers' fixed segments around their deadline and worker name, so the
// code cross-check wait, which shares the "waiting until " prefix, is not an owner hold.
func isStaleRequeuePinReason(reason string) bool {
	return strings.HasPrefix(reason, reasonStaleRequeuePinPrefix) &&
		strings.Contains(reason, " for its previous worker") &&
		(strings.HasSuffix(reason, " to return; another worker may take it after that") ||
			strings.HasSuffix(reason, " to finish draining or maintenance; another worker may take it after that") ||
			strings.HasSuffix(reason, " to return"+heldRepoAgentSourceGapSuffix) ||
			strings.HasSuffix(reason, " to finish draining or maintenance"+heldRepoAgentSourceGapSuffix))
}

const (
	codexProvenanceHoldPrefix      = "held for worker "
	codexProvenanceHoldSuffix      = ": wait for it or cancel the run; only the worker that last ran this Codex run may resume it"
	codexProvenanceRestartSuffix   = ": restart it or cancel the run; its previous process was released; only the worker that last ran this Codex run may resume it"
	codexProvenanceUnavailableText = "held: predecessor provenance unavailable; cancel the run; no worker may resume this Codex run"
)

// codexProvenanceHoldReason renders the waiting reason for a Codex run ClaimRun refuses to offer
// to any other worker (issue #4476). name is the recorded provenance worker, never runs.worker_id;
// "" means the provenance is missing or stale, so no worker may resume the run. The text is a pure
// function of the recorded name and restart fence, so unchanged state has stable text.
func codexProvenanceHoldReason(name string, restart bool) string {
	if name == "" {
		return codexProvenanceUnavailableText
	}
	if restart {
		return codexProvenanceHoldPrefix + name + codexProvenanceRestartSuffix
	}
	return codexProvenanceHoldPrefix + name + codexProvenanceHoldSuffix
}

// quietCodexHold reports a provenance hold naming its recorded worker while the stale-requeue or
// draining/maintenance window would also hold the run (a routine roll or a short stale return):
// expected waiting, so not nudged. The unavailable-provenance reason never resolves on its own and
// is never quiet. When the window ends, detectRunHealth nudges the episode once (quietHoldEnded).
// Issue #4507: while the owner hold is in force the detector also persists the episode marker
// (health_owner_hold_active) so the nudge waits for the ceiling even after the hold clears.
func (s *Service) quietCodexHold(now time.Time, r store.ListActiveRunsForHealthRow, reason string) bool {
	if !isCodexProvenanceHoldReason(reason) || reason == codexProvenanceUnavailableText {
		return false
	}
	_, pinned := s.staleRequeuePin(now, r)
	_, ownerHeld := s.ownerHold(now, r)
	return pinned || ownerHeld
}

// quietWindowCoveredEpisode reports whether a window could have covered this episode by time: the
// owner-hold end (updated_at + WorkerAffinityCeiling, see ownerHold) or the stale-requeue pin end
// (min of status_since + WorkerStaleRequeueGrace and that ceiling, see staleRequeuePin) is after
// health_since. The pinnable flags are deliberately ignored: they can drop mid-window (worker row
// replaced, drain ended, origin-owner pins flipped) and the run would then stay silent forever.
// The pin end never exceeds the ceiling end, so the ceiling end alone decides. A recent updated_at
// therefore still nudges once at the time-window end (accepted).
func (s *Service) quietWindowCoveredEpisode(r store.ListActiveRunsForHealthRow) bool {
	if !r.HealthSince.Valid || !r.UpdatedAt.Valid {
		return false
	}
	return r.UpdatedAt.Time.Add(s.p.WorkerAffinityCeiling).After(r.HealthSince.Time)
}

// quietWindowEnded reports whether the window that could have quieted the episode is over. With a
// owner-hold flag still set (and quietCodexHold already false), the window ended by its own clock
// (the ceiling end), so it is over. Issue #4507: when the detector observed and committed an owner
// hold in this episode (HealthOwnerHoldActive), the window runs to the ceiling end even if the
// stale grace expired earlier; only holds so recorded are remembered, so one that began and cleared
// between two ticks, or whose marker write failed, falls back to the pre-#4507 timing below: the
// stale-grace end when the stale pin covered the episode, otherwise the affinity ceiling. A
// stale-only episode still ends at grace expiry. A stale-requeue flag proves nothing alone (it
// outlives the grace): the pin end (min of status_since + grace and the ceiling end) must be after
// health_since and passed. Otherwise the run waits for the affinity ceiling end (updated_at +
// WorkerAffinityCeiling), the latest instant any window can run to. It is only meaningful together
// with quietWindowCoveredEpisode.
func (s *Service) quietWindowEnded(now time.Time, r store.ListActiveRunsForHealthRow) bool {
	if r.OwnerHoldPinnable {
		return true
	}
	if !r.UpdatedAt.Valid {
		return false
	}
	ceilingEnd := r.UpdatedAt.Time.Add(s.p.WorkerAffinityCeiling)
	if r.HealthOwnerHoldActive {
		return !now.Before(ceilingEnd)
	}
	// stale_requeue_pinnable has no time component in SQL and stays true long after the grace, so the
	// flag alone proves nothing: the pin end must lie after health_since (it covered the episode)
	// and have passed.
	if s.p.WorkerStaleRequeueGrace > 0 && r.StaleRequeuePinnable && r.StatusSince.Valid && r.HealthSince.Valid {
		pinEnd := r.StatusSince.Time.Add(s.p.WorkerStaleRequeueGrace)
		if ceilingEnd.Before(pinEnd) {
			pinEnd = ceilingEnd
		}
		if pinEnd.After(r.HealthSince.Time) && !now.Before(pinEnd) {
			return true
		}
	}
	return !now.Before(ceilingEnd)
}

// isCodexProvenanceHoldReason matches the wait, restart and unavailable texts.
func isCodexProvenanceHoldReason(reason string) bool {
	return reason == codexProvenanceUnavailableText ||
		(strings.HasPrefix(reason, codexProvenanceHoldPrefix) &&
			(strings.HasSuffix(reason, codexProvenanceHoldSuffix) || strings.HasSuffix(reason, codexProvenanceRestartSuffix)))
}

func isCodeCrossCheckWaitingReason(reason string) bool {
	return strings.HasPrefix(reason, "waiting until ") && strings.HasSuffix(reason, reasonCodeCrossCheckWaitingSuffix)
}

// healthSince decides the health_since to write. It stamps now when a flag is raised
// or its enum CHANGES (a genuinely new episode), PRESERVES the existing timestamp
// when only the reason changes within the same enum (so a queued run flipping
// no-worker → waiting keeps the UI's "stuck for Xm" counting from the original flag),
// and clears it when the run returns to ok.
func healthSince(now time.Time, target string, r store.ListActiveRunsForHealthRow) pgtype.Timestamptz {
	switch {
	case target == healthOK:
		return pgtype.Timestamptz{}
	case target == healthPublicationWithheld:
		// The clamped worker-reported since, so the pill ages from when publication was first
		// withheld rather than from the detector's first tick.
		return r.PublicationWithheldSince
	case r.Health == target:
		return r.HealthSince
	default:
		return pgconv.Time(now)
	}
}

// textEq compares a nullable text column against a want string, where "" means the
// column should be NULL. Used to skip a no-op health write when neither the flag nor
// its reason changed.
func textEq(t pgtype.Text, want string) bool {
	if want == "" {
		return !t.Valid
	}
	return t.Valid && t.String == want
}

// toolUseID / toolResultID extract the block ids from a run_message payload. The
// shapes come from the worker's sdk-messages mapping (tool_use carries `id`,
// tool_result carries `tool_use_id`). A malformed payload yields "" — treated as
// "no id", which the caller handles conservatively.
func toolUseID(payload []byte) string {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return ""
	}
	return p.ID
}

// toolUseName extracts a tool_use payload's tool name; "" when malformed or absent.
func toolUseName(payload []byte) string {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return ""
	}
	return p.Name
}

// payloadEvent extracts a status/error run_message's `event` ("init", "result",
// ...). A malformed payload yields "", which is never a lifecycle boundary.
func payloadEvent(payload []byte) string {
	var p struct {
		Event string `json:"event"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return ""
	}
	return p.Event
}

func toolResultID(payload []byte) string {
	var p struct {
		ToolUseID string `json:"tool_use_id"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return ""
	}
	return p.ToolUseID
}

func activeAccountCooldown(now time.Time, r store.ListActiveRunsForHealthRow) bool {
	return r.AccountCooldownClass.Valid && (r.AccountCooldownClass.String == "rate_limit" || r.AccountCooldownClass.String == "overload") && r.AccountCooldownEligibleAt.Valid && r.AccountCooldownEligibleAt.InfinityModifier == pgtype.Finite && r.AccountCooldownEligibleAt.Time.After(now)
}
