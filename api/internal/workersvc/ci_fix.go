package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// clampWireFixVerdict permits ONLY 'not_code' from a worker's completed state
// report (PRD #6 integrity). verified / fix_failed are stamped server-side by the
// pipeline sync from the actual post-fix pipeline and are NOT worker-reportable —
// so a compromised or buggy worker cannot forge a 'verified' badge by reporting
// it on the wire. Any other value (verified, fix_failed, garbage, or absent) is
// dropped to NULL.
func clampWireFixVerdict(v *string) pgtype.Text {
	if v != nil && *v == "not_code" {
		return pgtype.Text{String: "not_code", Valid: true}
	}
	return pgtype.Text{}
}

// agentIssueBranch is the worktree/branch an issue run uses, mirroring the
// worker's naming (agent/src/git.ts: `agent/issue-${iid}`). The server needs it
// only for the cross-kind same-branch exclusion; it is not otherwise coupled to
// the worker's git layout.
func agentIssueBranch(issueIID int64) string {
	return fmt.Sprintf("agent/issue-%d", issueIID)
}

// issueIIDFromAgentBranch is the strict inverse of agentIssueBranch: it accepts ref only
// when ref == agentIssueBranch(n) for some n > 0, so "agent/issue-007", "agent/issue-+7"
// and "agent/issue-7x" are all rejected. It is deliberately stricter than the poller's
// issueIIDFromBranch (poller/ci_autofix.go), which ParseInts the suffix and so accepts
// "agent/issue-007" as 7. Here the parsed iid drives the issue-run check, which is only
// authoritative under the run-branch lock, and the issue run for n locks
// agentIssueBranch(n) byte-exactly. A lenient parse would make a ci_fix on
// "agent/issue-007" (a different git branch, which issue run 7 never works) refuse on
// issue run 7 while holding a different lock key than that run ("agent/issue-7"), so the
// check would be neither needed nor serialized. The lock key and the check key must match.
func issueIIDFromAgentBranch(ref string) (int64, bool) {
	rest, ok := strings.CutPrefix(ref, "agent/issue-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n <= 0 || agentIssueBranch(n) != ref {
		return 0, false
	}
	return n, true
}

// ErrActiveFixExists is returned when a ci_fix run already exists for the ref
// (backed by the uq_runs_one_active_ci_fix partial index). The handler maps it to
// 409.
var ErrActiveFixExists = errors.New("an active CI-fix run already exists for this ref")

// ErrBranchInUse is returned when an active run of any kind already occupies the
// ref's branch/worktree (the cross-kind same-branch exclusion). Mapped to 409.
var ErrBranchInUse = errors.New("an active run already occupies this branch")

// ErrCIFixReservedEvalRef protects the entire eval publication namespace.
var ErrCIFixReservedEvalRef = errors.New("branches in the reserved uzi/eval/ namespace cannot run Fix CI")

// ErrCIAutofixIneligible is returned by the AUTOMATIC ci_fix create when the in-transaction
// recheck (issue #4617) finds the branch no longer eligible: no selected run, a selected run
// owned by another user, or the selected run's effective opt-in is off. The poller swallows
// it and re-evaluates next tick. The manual path never returns it.
var ErrCIAutofixIneligible = errors.New("ci-autofix is not eligible for this branch")

// FailureSnapshot is the frozen record of the failed pipeline a ci_fix run works
// from (PRD #6). It is captured at queue time — the pipeline_statuses cache row is
// overwritten by later syncs, so the run must carry its own copy — stored as
// runs.failure_snapshot jsonb, and delivered to the worker as ClaimPipeline. The
// log tails are the most attacker-influenceable text uzi feeds an agent; they are
// data, never instructions (the worker frames them as quoted evidence).
type FailureSnapshot struct {
	PipelineID int64         `json:"pipeline_id"`
	Ref        string        `json:"ref"`
	SHA        string        `json:"sha"`
	WebURL     string        `json:"web_url"`
	FailedJobs []SnapshotJob `json:"failed_jobs"`
}

// SnapshotJob is one failed job in a FailureSnapshot: identity + a bounded tail of
// its trace.
type SnapshotJob struct {
	Name    string `json:"name"`
	Stage   string `json:"stage"`
	WebURL  string `json:"web_url"`
	LogTail string `json:"log_tail"`
}

// ClaimPipeline is the ci_fix claim's pipeline payload — the FailureSnapshot as
// the worker receives it. Shapes match FailureSnapshot; kept as a distinct type so
// the wire contract is explicit at the claim boundary.
type ClaimPipeline struct {
	ID         int64            `json:"id"`
	Ref        string           `json:"ref"`
	SHA        string           `json:"sha"`
	WebURL     string           `json:"web_url"`
	FailedJobs []ClaimFailedJob `json:"failed_jobs"`
}

// ClaimFailedJob is one failed job delivered in the claim.
type ClaimFailedJob struct {
	Name    string `json:"name"`
	Stage   string `json:"stage"`
	WebURL  string `json:"web_url"`
	LogTail string `json:"log_tail"`
}

// claimPipelineFromSnapshot decodes a run's stored failure_snapshot jsonb into the
// claim's ClaimPipeline. A malformed/empty snapshot yields nil (the worker treats
// a ci_fix run with no pipeline as a failed claim, same as a missing credential).
func claimPipelineFromSnapshot(raw []byte) *ClaimPipeline {
	if len(raw) == 0 {
		return nil
	}
	var snap FailureSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil
	}
	jobs := make([]ClaimFailedJob, 0, len(snap.FailedJobs))
	for _, j := range snap.FailedJobs {
		jobs = append(jobs, ClaimFailedJob(j))
	}
	return &ClaimPipeline{ID: snap.PipelineID, Ref: snap.Ref, SHA: snap.SHA, WebURL: snap.WebURL, FailedJobs: jobs}
}

// CreateCIFixRun queues a ci_fix run for a failed pipeline (PRD #6). The caller
// (the handler) has already validated repo ownership and captured the failure
// snapshot from the forge; this method enforces the DB-level preconditions and
// inserts the run:
//   - the cross-kind same-branch exclusion (no active run of any kind occupying
//     the ref's branch, and no active issue run for N when ref is agent/issue-N — an
//     issue run and a ci_fix would collide in one worktree), checked inside the create
//     transaction under the run-branch lock (issue #1626);
//   - the one-active-ci_fix-per-ref index (a second Fix CI on the same ref → 409).
//
// title/description are the synthesized human summary stored on the run (issue_iid
// is NULL for ci_fix). snapshot is serialized to failure_snapshot jsonb.
// ciConfigPaths is the guard's watch set (PRD #71 M2), persisted onto the run so the
// claim delivers it to the worker; nil/empty is fine (the column is NULL).
//
// The fix is bound at creation to the branch's single open pull request (runs.ci_fix_mr_iid,
// issue #4079; see resolveCIFixBinding). Ambiguity returns *CIFixPRUnresolvedError
// (errors.Is ErrCIFixPRUnresolved), an unverifiable branch returns an error wrapping
// ErrCIFixPRUnavailable, and a candidate set that moved during the create returns
// ErrCIFixBindingChanged.
//
// This is the MANUAL Fix-CI path: it delegates to createCIFixRun with
// autoApprove=false, so the run parks at the plan gate like any other. Its exported
// signature is unchanged (the handler calls it verbatim); the automatic sibling is
// CreateAutoCIFixRun.
func (s *Service) CreateCIFixRun(ctx context.Context, userID, repoID uuid.UUID, ref, title, description string, snapshot FailureSnapshot, ciConfigPaths []string) (store.Run, error) {
	return s.createCIFixRun(ctx, userID, repoID, ref, title, description, snapshot, ciConfigPaths, false)
}

// CreateAutoCIFixRun is the AUTOMATIC sibling of CreateCIFixRun, called by the M6
// poller detector when the ci-autofix loop guard proceeds on a failing agent MR
// branch. It differs from CreateCIFixRun in two ways: it passes autoApprove=true, so
// the worker resolves the plan gate with an approve verdict instead of parking the
// run at awaiting_approval (PRD #71 M4, mirroring autopilot's Decision 2), and it
// rechecks per-run CI-autofix eligibility in the create transaction, returning
// ErrCIAutofixIneligible when the branch's selected run opted out (issue #4617). It runs
// the SAME guards — the one-active-ci_fix-per-ref index and the cross-kind
// same-branch exclusion — so the detector gets ErrActiveFixExists / ErrBranchInUse
// to swallow on a race with the manual Fix-CI button. The automatic path rebinds like the
// manual one: the poller's candidate PR number is never trusted, the binding is always
// re-resolved from the forge here.
func (s *Service) CreateAutoCIFixRun(ctx context.Context, userID, repoID uuid.UUID, ref, title, description string, snapshot FailureSnapshot, ciConfigPaths []string) (store.Run, error) {
	return s.createCIFixRun(ctx, userID, repoID, ref, title, description, snapshot, ciConfigPaths, true)
}

// createCIFixRun is the shared body of the manual and automatic ci_fix create
// paths. autoApprove drives two differences: it becomes runs.auto_approve, which the
// worker reads to skip (true) or keep (false) the human plan gate, and it gates the issue
// #4617 eligibility recheck (only the automatic path can return ErrCIAutofixIneligible;
// the manual path always proceeds and just copies the selected run's override). Everything
// else — repo-ownership check, the guards, the snapshot serialization and the queued
// notify — is shared, so the two paths cannot drift.
// isEvalPublicationRef recognizes both short and fully qualified branch names.
func isEvalPublicationRef(ref string) bool {
	return strings.HasPrefix(strings.TrimPrefix(ref, "refs/heads/"), "uzi/eval/")
}

func (s *Service) createCIFixRun(ctx context.Context, userID, repoID uuid.UUID, ref, title, description string, snapshot FailureSnapshot, ciConfigPaths []string, autoApprove bool) (store.Run, error) {
	if isEvalPublicationRef(ref) {
		return store.Run{}, ErrCIFixReservedEvalRef
	}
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
	// #66 D1 layer 2: the shared service-layer guardrail. Covers both the manual
	// Fix-CI button and the automatic ci-autofix poller (createCIFixRun is shared).
	if err := s.guardDefaultBranch(ctx, row); err != nil {
		return store.Run{}, err
	}

	snapJSON, err := json.Marshal(snapshot)
	if err != nil {
		return store.Run{}, fmt.Errorf("marshal failure snapshot: %w", err)
	}
	// Issue #4079: refuse the cheap, existing conflicts on the pool BEFORE the forge lookup,
	// so ErrBranchInUse / ErrActiveFixExists win over a forge error. These are advisory
	// (unlocked) reads; the authoritative checks stay inside the create transaction below.
	if err := s.ciFixPrecheck(ctx, repoID, ref); err != nil {
		return store.Run{}, err
	}
	// Issue #4079: bind the fix to the branch's single open PR (or leave it unbound). The
	// forge reads happen here, outside the create transaction and its run-branch lock.
	bound, checked, err := s.resolveCIFixBinding(ctx, row, userID, repoID, ref)
	if err != nil {
		return store.Run{}, err
	}
	// PRD #35: the OWNER's default, read on the pool before the create transaction so the
	// lock-holding closure below issues no pool read (issue #1626).
	waitOnLimit := s.resolveWaitOnLimit(ctx, userID, nil)
	// PRD #1429 M2: CI-fix has no reliable target run, so it uses IMPLICIT D11 (nil explicit) — the
	// resolve + freeze commit atomically with the INSERT.
	run, err := s.createRunResolved(ctx, userID, nil /*explicit: implicit D11*/, func(q Store, resolved resolvedHarness) (store.Run, error) {
		// Cross-kind same-branch exclusion (PRD #6, issue #1626), inside the create transaction
		// and after the run-branch lock, so it serializes against an issue / mr_rework create on
		// the same ref (they take the same (repo, ref) key; see store.RunBranchLockClass). The
		// waiter's checks are new READ COMMITTED statements and see the holder's committed row.
		if err := q.LockRunBranch(ctx, repoID, ref); err != nil {
			return store.Run{}, err
		}
		// Any ref: refuse a fix on a ref an active run already holds as runs.branch (a task
		// run's branch). The uq_runs_one_active_ci_fix index cannot express this.
		active, err := q.CountActiveRunsWithBranch(ctx, store.CountActiveRunsWithBranchParams{
			RepoID: repoID,
			Branch: pgtype.Text{String: ref, Valid: true},
		})
		if err != nil {
			return store.Run{}, err
		}
		if active > 0 {
			return store.Run{}, ErrBranchInUse
		}
		// An agent branch: an active issue run for N is working agent/issue-N, and its
		// runs.branch stays NULL until its terminal report, so only issue_iid can see it.
		// A non-canonical ref (agent/issue-007) is not mapped; see issueIIDFromAgentBranch.
		//
		// Known and accepted: the ci-autofix poller treats ErrBranchInUse as a race and records
		// the pipeline as seen (poller/ci_autofix.go), so a failed pipeline refused here while
		// the issue run is active is not retried for that pipeline id; the next failing
		// pipeline on the branch is a fresh candidate.
		if iid, ok := issueIIDFromAgentBranch(ref); ok {
			busy, err := q.HasActiveIssueRunForIID(ctx, store.HasActiveIssueRunForIIDParams{RepoID: repoID, IssueIid: iid})
			if err != nil {
				return store.Run{}, err
			}
			if busy {
				return store.Run{}, ErrBranchInUse
			}
		}
		// Issue #4079: re-read the candidate set on the tx queries and refuse if it moved since
		// the forge check. This narrows the window, it does not close it: SetRunCompleted and
		// ReconcileRunMR record runs.mr_iid without taking the run-branch lock. The guarantee is
		// the publication-time forge barrier (publication_context.go), which requires the bound
		// PR to be opened on the same branch at that instant.
		now, err := q.ListCIFixBindingCandidates(ctx, store.ListCIFixBindingCandidatesParams{
			UserID: userID, RepoID: repoID, Ref: pgtype.Text{String: ref, Valid: true},
		})
		if err != nil {
			return store.Run{}, err
		}
		if !sameCIFixCandidateSet(now, checked) {
			return store.Run{}, ErrCIFixBindingChanged
		}
		// Issue #4617: re-resolve the per-run CI-autofix override in this transaction, after the
		// run-branch lock and every guard above, so the fix copies the value of the run the
		// candidate listing selects for this branch right now. Kept boundaries: (1) the per-run PUT
		// (SetRunCIAutofixEnabled) takes the same LockRunBranch as this create, so it either
		// commits before this read, or follows this insert and lists the new fix as in flight;
		// a cancellation takes no branch lock and still behaves like one made after creation;
		// (2) an override set on run A does not reach an in-flight ci_fix B,
		// which keeps its copied value and governs once it completes with branch+mr_iid (the
		// PUT response surfaces such fixes).
		sel, selErr := q.GetCIAutofixSelectedRun(ctx, store.GetCIAutofixSelectedRunParams{
			RepoID: repoID, Ref: pgtype.Text{String: ref, Valid: true},
		})
		var ciAutofixEnabled pgtype.Bool // NULL = inherit
		switch {
		case errors.Is(selErr, pgx.ErrNoRows):
			if autoApprove {
				return store.Run{}, fmt.Errorf("%w: no selected run on the branch", ErrCIAutofixIneligible)
			}
		case selErr != nil:
			return store.Run{}, selErr
		default:
			if autoApprove {
				if sel.UserID != userID {
					return store.Run{}, fmt.Errorf("%w: selected run belongs to another owner", ErrCIAutofixIneligible)
				}
				eff := sel.RunCiAutofixEnabled
				if !eff.Valid {
					eff = sel.OwnerCiAutofixEnabled
				}
				if eff.Valid && !eff.Bool {
					return store.Run{}, fmt.Errorf("%w: opted out", ErrCIAutofixIneligible)
				}
			}
			ciAutofixEnabled = sel.RunCiAutofixEnabled
		}
		return q.CreateCIFixRun(ctx, store.CreateCIFixRunParams{
			CiAutofixEnabled: ciAutofixEnabled,
			CiFixMrIid:       bound,
			UserID:           userID,
			RepoID:           repoID,
			IssueTitle:       title,
			IssueDescription: description,
			PipelineID:       pgtype.Int8{Int64: snapshot.PipelineID, Valid: true},
			PipelineRef:      pgtype.Text{String: ref, Valid: true},
			FailureSnapshot:  snapJSON,
			CiConfigPaths:    ciConfigPaths,
			// PRD #35: the OWNER's default. A ci_fix run is created by the poller with no
			// user in the loop, so there is no per-run request to honour.
			WaitOnLimit: waitOnLimit,
			// PRD #71 M4: false on the manual path (parks at the plan gate), true on the
			// automatic path (worker approves the plan gate itself).
			AutoApprove: autoApprove,
			// PRD #1429 M2 (D1 auditor invariant): the D11-resolved harness frozen in-tx.
			Harness: string(resolved.Harness),
			// PRD #4320 M4: the five provider binding columns (all NULL for a vendor run). Unstamped
			// would be a silent vendor run; createRunAtomic asserts the inserted row against the resolution.
			ModelProviderID:          bindingOf(resolved).ProviderID,
			ModelProviderRevision:    bindingOf(resolved).Revision,
			ModelProviderKeyMode:     bindingOf(resolved).KeyMode,
			ModelProviderKeySecretID: bindingOf(resolved).KeySecret,
			ModelProviderKeyRev:      bindingOf(resolved).KeyRev,
		})
	}, harnessCreationOrigin{ConsumerGateRepo: gateRepoOf(repoID)})
	if err != nil {
		if isUniqueViolation(err) {
			return store.Run{}, ErrActiveFixExists
		}
		return store.Run{}, err
	}
	// queued drives no column move for a ci_fix run (notifyOnce skips NULL issue_iid),
	// but firing the hook keeps the live status broadcast consistent with issue runs.
	s.notify(run.ID, "queued")
	logRunCreated(run)
	return run, nil
}

// ciFixPrecheck runs the pool-side advisory form of the create guards (branch occupied by
// an active run, active issue run for agent/issue-N, active ci_fix on the ref) so those
// refusals precede any forge call. The in-transaction checks remain authoritative.
func (s *Service) ciFixPrecheck(ctx context.Context, repoID uuid.UUID, ref string) error {
	active, err := s.q.CountActiveRunsWithBranch(ctx, store.CountActiveRunsWithBranchParams{
		RepoID: repoID,
		Branch: pgtype.Text{String: ref, Valid: true},
	})
	if err != nil {
		return err
	}
	if active > 0 {
		return ErrBranchInUse
	}
	if iid, ok := issueIIDFromAgentBranch(ref); ok {
		busy, err := s.q.HasActiveIssueRunForIID(ctx, store.HasActiveIssueRunForIIDParams{RepoID: repoID, IssueIid: iid})
		if err != nil {
			return err
		}
		if busy {
			return ErrBranchInUse
		}
	}
	// Same predicate as uq_runs_one_active_branch_ref (kind ci_fix or mr_rework,
	// pipeline_ref, non-terminal): an active mr_rework on the ref refuses here, before any
	// forge call, as it did before the binding lookup existed. The in-transaction insert
	// stays authoritative.
	branchRef, err := s.q.CountActiveBranchRunsForRef(ctx, store.CountActiveBranchRunsForRefParams{
		RepoID:      repoID,
		PipelineRef: pgtype.Text{String: ref, Valid: true},
	})
	if err != nil {
		return err
	}
	if branchRef > 0 {
		return ErrActiveFixExists
	}
	// Same predicate as uq_runs_one_active_ci_fix: kind ci_fix, pipeline_ref, non-terminal.
	_, err = s.q.GetActiveCIFixTargetForRef(ctx, store.GetActiveCIFixTargetForRefParams{
		RepoID: repoID,
		Ref:    pgtype.Text{String: ref, Valid: true},
	})
	switch {
	case err == nil:
		return ErrActiveFixExists
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	}
	return err
}
