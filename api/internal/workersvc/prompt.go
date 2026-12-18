package workersvc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// ErrActivePromptExists is returned when a non-terminal prompt run already exists
// for the schedule (backed by the uq_runs_one_active_prompt_per_schedule partial
// index). The scheduler treats it as "a prior prompt run is still in flight" and
// advances the schedule without firing again (Decision 5-style dedup); it is never
// surfaced to a user (only the scheduler calls CreatePromptRun). Mirrors
// ErrActiveSelfImproveExists.
var ErrActivePromptExists = errors.New("a prompt run is already active for this schedule")

// CreatePromptRun queues a kind='prompt' run for a scheduled prompt fire (PRD #241).
// It is shaped like CreateSelfImproveRun, deliberately NOT createRun: a prompt run is
// repo-ful but ISSUE-LESS (no forge issue, no PRD link), so the normal path's
// cached-PRD-issue and PRD-link gates do not apply. The prompt text is snapshotted
// directly as the run's issue_description and a caller-derived title as its
// issue_title, so the run view is self-contained.
//
// Ownership is still enforced: the prompt path bypasses createRun, where
// GetRepoForUser normally validates that repoID is a repo userID owns, so this
// method replicates that consent check up front (else ownership is silently
// dropped). The #66 default-branch guardrail (D1 layer 2) also gates this path:
// a prompt run is scheduler-fired unattended and receives the bot PAT at claim,
// so an un-gated scheduled prompt against a repo whose bot can reach the default
// branch would bypass the guardrail entirely — hence guardDefaultBranch runs on
// the fetched repo row before the insert, identical to the other PAT-bearing
// run-create paths. auto_approve and wait_on_limit ride straight from the schedule
// the owner configured. A second active run for the schedule is rejected by the
// partial unique index → ErrActivePromptExists.
func (s *Service) CreatePromptRun(ctx context.Context, userID, repoID, scheduleID uuid.UUID, title, prompt string, autoApprove, waitOnLimit bool, mrReworkEnabled *bool, model *string, overrideSubagentModel bool, credOverride *CredentialOverride, explicit *Harness, outputMode string) (store.Run, error) {
	return s.createPromptRunShared(ctx, promptRunInput{
		userID: userID, repoID: repoID, scheduleID: scheduleID, title: title, prompt: prompt,
		autoApprove: autoApprove, waitOnLimit: waitOnLimit, mrReworkEnabled: mrReworkEnabled, model: model,
		overrideSubagentModel: overrideSubagentModel, credOverride: credOverride, explicit: explicit, outputMode: outputMode,
	}, nil)
}

// promptRunInput is the field set shared by CreatePromptRun and CreateCIRepairRun.
type promptRunInput struct {
	userID, repoID, scheduleID uuid.UUID
	title, prompt              string
	autoApprove, waitOnLimit   bool
	mrReworkEnabled            *bool
	model                      *string
	overrideSubagentModel      bool
	credOverride               *CredentialOverride
	explicit                   *Harness
	outputMode                 string // fire-time resolved mr|issues; "" stores NULL (#5157)
}

// promptRunGuard is what CreateCIRepairRun adds to the shared prompt-run create (PRD #2865):
// the run is stamped ci_config_guard with the floor-unioned ci_config_paths, and two hooks run
// INSIDE the create transaction. before runs after the pinned-secret share lock and before the
// run INSERT (it takes the repo, schedule and episode locks and rechecks); after runs once the
// run row exists (the episode write). A nil promptRunGuard is a plain prompt run.
type promptRunGuard struct {
	ciConfigPaths []string
	before        func(ctx context.Context, q Store) error
	after         func(ctx context.Context, q Store, run *store.Run) error
}

// createPromptRunShared is the body CreatePromptRun and CreateCIRepairRun share: ownership,
// guardDefaultBranch, createRunResolved, checkStoredOverrideEnabled and lockPinnedOverrideEnabled.
func (s *Service) createPromptRunShared(ctx context.Context, in promptRunInput, g *promptRunGuard) (store.Run, error) {
	userID, repoID, scheduleID := in.userID, in.repoID, in.scheduleID
	credOverride := in.credOverride
	row, err := s.q.GetRepoForUser(ctx, store.GetRepoForUserParams{ID: repoID, UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, ErrRepoNotFound
		}
		return store.Run{}, err
	}
	// PRD 4173 D13: no run of any kind on a never-enabled repo; refused before any forge call.
	if err := store.RefuseNeverEnabled(row.AwaitingFirstEnable, row.IssueSourceLocked); err != nil {
		return store.Run{}, err
	}
	if err := s.guardDefaultBranch(ctx, row); err != nil {
		return store.Run{}, err
	}
	// PRD #1429 M2: resolve + freeze the harness in the same transaction as the INSERT. explicit is
	// the schedule's pinned run_schedules.harness (nil ⇒ implicit D11); the fire-time codex+override
	// conflict is gated by the scheduler's firePrompt (D5).
	run, err := s.createRunResolved(ctx, userID, in.explicit, func(q Store, resolved resolvedHarness) (store.Run, error) {
		// PRD #1732 D2: a stored pin disabled since the schedule was saved starts no run on
		// it (ErrCredentialDisabled -> the credential_disabled skip), inside the create tx.
		if err := checkStoredOverrideEnabled(ctx, q, userID, credOverride); err != nil {
			return store.Run{}, err
		}
		// That read is plain, so the pin is share-locked and re-read in this transaction, as
		// createRun does: a disable committed since is refused, and one committing later waits
		// for this create and meets a stored pin. A pin whose credential vanished inherits.
		if err := lockPinnedOverrideEnabled(ctx, q, userID, credOverride, nil); err != nil {
			return store.Run{}, err
		}
		params := store.CreatePromptRunParams{
			UserID:           userID,
			RepoID:           repoID,
			ScheduleID:       scheduleID,
			IssueTitle:       in.title,
			IssueDescription: in.prompt,
			AutoApprove:      in.autoApprove,
			WaitOnLimit:      in.waitOnLimit,
			// PRD #841 M1: the schedule's mr_rework override, stamped THROUGH live-inherit
			// (D1) — nil ⇒ NULL ⇒ the run follows the owner default at read time.
			MrReworkEnabled: pgconv.BoolPtr(in.mrReworkEnabled),
			// PRD #300: the schedule's per-schedule model override, frozen onto this run.
			// nil → NULL → the run inherits the owner's per-user Worker default.
			Model: pgconv.TextPtr(in.model),
			// PRD #305: the schedule's "apply model also to agents" opt-in, frozen onto this
			// run at fire time (M1 stores only; delivery M3, worker behaviour M4).
			OverrideSubagentModel: in.overrideSubagentModel,
			// PRD #1247 M6: the schedule's stored credential override (nil ⇒ inherit).
			CredentialOverrideMode:     pgOverrideMode(credOverride),
			CredentialOverrideSecretID: pgOverrideSecretID(credOverride),
			// PRD #1429 M2 (D1 auditor invariant): the D11-resolved harness frozen in-tx.
			Harness: string(resolved.Harness),
			// #5157: the fire-time resolved output mode, frozen so every claim delivers it.
			OutputMode: pgconv.TextOrNull(in.outputMode),
			// PRD #4320 M4: the five provider binding columns (all NULL for a vendor run). Unstamped
			// would be a silent vendor run; createRunAtomic asserts the inserted row against the resolution.
			ModelProviderID:          bindingOf(resolved).ProviderID,
			ModelProviderRevision:    bindingOf(resolved).Revision,
			ModelProviderKeyMode:     bindingOf(resolved).KeyMode,
			ModelProviderKeySecretID: bindingOf(resolved).KeySecret,
			ModelProviderKeyRev:      bindingOf(resolved).KeyRev,
		}
		if g != nil {
			if err := g.before(ctx, q); err != nil {
				return store.Run{}, err
			}
			params.CiConfigGuard = pgtype.Bool{Bool: true, Valid: true}
			params.CiConfigPaths = g.ciConfigPaths
		}
		run, err := q.CreatePromptRun(ctx, params)
		if err != nil {
			return store.Run{}, err
		}
		if g != nil {
			if err := g.after(ctx, q, &run); err != nil {
				return store.Run{}, err
			}
		}
		return run, nil
	})
	if err != nil {
		if isUniqueViolation(err) {
			return store.Run{}, ErrActivePromptExists
		}
		return store.Run{}, err
	}
	// queued keeps the live status broadcast consistent with other run kinds.
	s.notify(run.ID, "queued")
	logRunCreated(run)
	return run, nil
}
