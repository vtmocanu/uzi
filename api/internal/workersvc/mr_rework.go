package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// ErrActiveMRReworkExists is returned when an mr_rework run already exists for the MR
// (backed by the uq_runs_one_active_mr_rework partial index on (repo_id, mr_iid)).
// The detector swallows it and retries next tick; a handler would map it to 409.
var ErrActiveMRReworkExists = errors.New("an active MR-rework run already exists for this merge request")

// ErrMRReworkCapReached is returned by CreateAutoMRReworkRunAndAdvance when, under the
// branch lock, the ledger's attempt_count has already reached the automatic cap (a concurrent
// cycle spent the last attempt after the caller read its ledger). The watcher skips silently.
// The watcher's "nothing new" gate precedes its cap gate, so when that cycle consumed the same
// comments the next tick exits there; the halt path runs only once a newer eligible comment
// remains.
var ErrMRReworkCapReached = errors.New("the automatic MR-rework cap is already reached for this merge request")

// reworkRecheck makes a create re-validate its decision against the CURRENT ledger row under
// the run-branch lock, inside the create transaction. The caller's decision rested on a
// ledger read taken before it listed the review comments, so a cycle that finished meanwhile
// (another request, the watcher) can have consumed the same comments or spent the cap.
type reworkRecheck struct {
	// fresh is the finished assessment whose eligible comments must still be new.
	fresh *ReviewSnapshotResult
	// enforceCap refuses with ErrMRReworkCapReached once attempt_count >= capLimit.
	enforceCap bool
	capLimit   int
	// requireHead (the automatic path only, issue #5175) additionally refuses with
	// ErrReworkNothingNew unless some new triggering comment names headSHA or carries no head
	// SHA (ReviewSnapshotResult.HasNewOnHeadAgainst). The on-demand path leaves it false: an
	// owner pressing "Rework now" is not subject to the staleness policy.
	requireHead bool
	headSHA     string
}

// CreateAutoMRReworkRun queues an AUTOMATIC mr_rework run for a completed run's MR that
// gained new review comments on a green pipeline (PRD #700 M3, the sibling of
// CreateAutoCIFixRun). It always sets auto_approve=true (the worker resolves its own plan
// gate, Decision 1) and stamps trigger_source='mr_rework'.
//
// It is a thin wrapper over the shared createMRReworkRun body (the createCIFixRun shape):
// PRD #1202 added an on-demand (manual) sibling, CreateManualMRReworkRun, and the
// trigger_source argument is now the ONLY thing that differs between the two callers —
// everything else (auto_approve, the snapshot, and the create-time guards below) is shared,
// so the two paths cannot drift. Its exported signature is unchanged (the poller detector
// calls it verbatim).
//
// ref is the agent/issue-N branch (also the pipeline_ref branch-guard key, written AT
// INSERT so the cross-kind guard below is never create-time-NULL — Decision 6). mrIID
// is the MR the rework folds onto; sourceRunID is the completed run whose MR is
// watched (stored as target_run_id, mirroring judge). snapshot is the MR review
// snapshot the DETECTOR already built and filtered — it rides this create path
// explicitly (Decision 8), NOT via CreateRun's issue-comment fetch — and may be nil
// (stored NULL).
//
// A single atomic guard runs AS the insert: the create query is an
// INSERT … WHERE NOT EXISTS whose predicate matches an active ci_fix run on the same
// pipeline_ref (Decision 6, the create-time CROSS-KIND branch guard — narrowed to the
// cross-kind case only), so a ci_fix and an mr_rework never share one worktree (they
// fire on opposite CI states, so this only bites a genuine race). It reports the branch
// is occupied by the other kind two ways:
//   - a committed ci_fix → zero rows inserted → pgx.ErrNoRows → ErrBranchInUse (the
//     sequential path);
//   - a concurrent-window ci_fix the INSERT's snapshot could not see → the durable
//     uq_runs_one_active_branch_ref spanning index arbitrates and the losing insert
//     raises 23505 on it → ErrBranchInUse.
//
// A second active rework on the SAME MR is a distinct constraint: because the predicate
// above no longer matches mr_rework, a same-MR duplicate proceeds past WHERE NOT EXISTS
// and reaches the uq_runs_one_active_mr_rework unique index (23505 →
// ErrActiveMRReworkExists) — previously that path was shadowed by the broader predicate,
// which returned ErrBranchInUse for a same-MR duplicate.
//
// Before that insert, inside the same transaction, the create takes the run-branch lock
// and refuses (ErrBranchInUse) while an issue run for N is active on agent/issue-N
// (issue #1626): the issue run writes no pipeline_ref and no runs.branch while active, so
// neither the WHERE NOT EXISTS nor the spanning index can see it.
//
// The detector swallows all of these and retries next tick, exactly as ci-autofix does.
//
// This is the UNADVANCED create: it writes no ledger row and re-validates nothing. The review
// watcher calls CreateAutoMRReworkRunAndAdvance instead, which folds the ledger advance and the
// freshness/cap re-validation into the same transaction.
func (s *Service) CreateAutoMRReworkRun(ctx context.Context, userID, repoID uuid.UUID, ref string, mrIID int64, sourceRunID uuid.UUID, title, description string, snapshot *ReviewCommentsSnapshot) (store.Run, error) {
	return s.createMRReworkRun(ctx, userID, repoID, ref, mrIID, sourceRunID, title, description, snapshot, "mr_rework", nil, nil, nil)
}

// CreateAutoMRReworkRunAndAdvance is the review watcher's create (issue #2347): the automatic
// mr_rework run INSERT, the cycle's ledger advance (per-namespace marks, pending delta; the caller's
// attempt counting is part of the ledger upsert) and a re-validation of the decision all
// happen in ONE transaction under the run-branch lock. res is the finished assessment and
// must be non-nil: its snapshot rides the run, PlanAssessed supplies the advance, and
// the recheck refuses with ErrReworkNothingNew / ErrReworkPermissionUnknown when a concurrent
// cycle already consumed the comments, or ErrMRReworkCapReached when the cap was reached
// meanwhile (capLimit). Any refusal, and an advance failure, leaves neither a run nor a
// ledger write behind.
//
// headSHA is the MR's current head (the green pipeline's SHA). Under the lock the recheck also
// refuses with ErrReworkNothingNew unless some new triggering comment names headSHA or carries
// no head SHA (issue #5175, ReviewSnapshotResult.HasNewOnHeadAgainst), so the watcher's head
// check holds against the current ledger row, not only the pre-listing read.
func (s *Service) CreateAutoMRReworkRunAndAdvance(ctx context.Context, userID, repoID uuid.UUID, ref string, mrIID int64, sourceRunID uuid.UUID, title, description string, res *ReviewSnapshotResult, headSHA string, capLimit int) (store.Run, error) {
	if res == nil {
		return store.Run{}, errors.New("create auto mr rework run: review snapshot result is required")
	}
	plan := res.PlanAssessed()
	return s.createMRReworkRun(ctx, userID, repoID, ref, mrIID, sourceRunID, title, description, res.Snapshot, "mr_rework", nil, &plan,
		&reworkRecheck{fresh: res, enforceCap: true, capLimit: capLimit, requireHead: true, headSHA: headSHA})
}

// CreateManualMRReworkRun is the ON-DEMAND sibling of CreateAutoMRReworkRun (PRD #1202): the
// owner presses "Rework now" (or runs `uzi run rework`) past the automatic cap. It is
// identical to the automatic path except it stamps trigger_source='manual', so the two
// kinds of rework are distinguishable in every listing (Decision 7) while running the SAME
// correctness guards (the create-time cross-kind branch guard and the
// one-active-mr_rework-per-MR index). auto_approve stays true — a rework has no CI-config
// dimension and the owner has just read the findings (Decision 4).
//
// The non-counting ledger mark advance is now folded into the create as ONE atomic
// statement (CreateManualMRReworkRunAndAdvance): the plan's MaxActionable marks (the max
// actionable comment id per namespace, ADR-1199) are what StartMRReworkForRun computed, and
// Postgres commits the run INSERT and the advance together or rolls both back. Previously
// the advance was a separate best-effort call whose failure was only logged — a review
// finding, since a create that returned success with an unadvanced ledger let the automatic
// watcher re-fire on the same comments (see StartMRReworkForRun).
//
// plan carries the ledger's pending_unknown_keys delta (issue #2347) that rides the same atomic
// statement as the advance. recheck, when non-nil, re-validates freshness under the create
// lock (see reworkRecheck); nil skips it (guidance-driven triggers).
func (s *Service) CreateManualMRReworkRun(ctx context.Context, userID, repoID uuid.UUID, ref string, mrIID int64, sourceRunID uuid.UUID, title, description string, snapshot *ReviewCommentsSnapshot, plan ReviewPlan, recheck *reworkRecheck) (store.Run, error) {
	return s.createMRReworkRun(ctx, userID, repoID, ref, mrIID, sourceRunID, title, description, snapshot, "manual", &plan, nil, recheck)
}

// createMRReworkRun is the shared body of the automatic and manual mr_rework create paths.
// Everything except which store query runs (the repo-ownership check, the snapshot marshal,
// the atomic INSERT … WHERE NOT EXISTS cross-kind guard, the 23505 mappings, the queued
// notify) is identical, so the two paths cannot drift.
//
// manual discriminates the two callers (its MaxActionable marks are what to advance to):
//   - nil (automatic path): CreateAutoMRReworkRun, stamping trigger_source=triggerSource. When
//     advance is non-nil the cycle's ledger upsert runs on the same transaction right after
//     the insert, so the run and the advance commit or roll back together; with a nil advance
//     the ledger is not written here.
//   - non-nil (manual path): CreateManualMRReworkRunAndAdvance, which stamps
//     trigger_source='manual' in SQL AND folds the non-counting mark advance
//     (GREATEST(*highWater), halt_notified reset) into the SAME atomic statement, so the run
//     and the ledger commit together or not at all. triggerSource is unused in this branch.
//
// recheck, when non-nil, runs inside the transaction after the branch lock and the active
// issue-run check: it reads the CURRENT ledger row (no row is a zero row) and refuses with
// ErrMRReworkCapReached (enforceCap) or, when no eligible comment is above its namespace's mark or
// pending set any more, ErrReworkPermissionUnknown / ErrReworkNothingNew.
func (s *Service) createMRReworkRun(ctx context.Context, userID, repoID uuid.UUID, ref string, mrIID int64, sourceRunID uuid.UUID, title, description string, snapshot *ReviewCommentsSnapshot, triggerSource string, manual, advance *ReviewPlan, recheck *reworkRecheck) (store.Run, error) {
	if isEvalPublicationRef(ref) {
		return store.Run{}, ErrBranchInUse
	}
	// Repo-ownership / existence check, mirroring createCIFixRun so an unknown repo is
	// a clean ErrRepoNotFound rather than an FK error at INSERT.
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

	// The MR review snapshot rides the create path explicitly (Decision 8). A nil
	// snapshot stores NULL (sqlc.narg): the detector only proceeds with a non-nil
	// snapshot, but the marshal stays nil-safe so a future caller cannot ship a
	// half-populated column.
	var reviewJSON []byte
	if snapshot != nil {
		b, err := json.Marshal(snapshot)
		if err != nil {
			return store.Run{}, fmt.Errorf("marshal review snapshot: %w", err)
		}
		reviewJSON = b
	}

	// PRD #35: the OWNER's default. An automatic mr_rework run is created by the poller with
	// no user in the loop; the on-demand path is the owner acting, and either way there is no
	// per-run wait_on_limit request to honour.
	waitOnLimit := s.resolveWaitOnLimit(ctx, userID, nil)

	// PRD #1429 M2 (D4): a derived MR-rework INHERITS the source run's harness as an EXPLICIT
	// selection — a review chain must not silently alternate providers. The source run is loaded
	// here (both callers pass its id); an inherited-but-now-unusable harness makes createRunResolved
	// fail with ErrNoCredentialForHarness (explicit classification, no fallback) — the manual handler
	// returns the typed error and the auto poller records a nonsecret skip.
	sourceRun, err := s.q.GetRunByID(ctx, sourceRunID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, ErrRunNotFound
		}
		return store.Run{}, fmt.Errorf("load mr_rework source run: %w", err)
	}
	sourceHarness := Harness(sourceRun.Harness)

	// PRD #4320: the rework is a successor of its source run, so it copies the source run's provider
	// binding (or, for a vendor source, resolves vendor credentials without the owner's provider
	// source), never the owner's current source.
	gate := gateRepoOf(repoID)
	run, err := s.createRunResolved(ctx, userID, &sourceHarness, func(q Store, resolved resolvedHarness) (store.Run, error) {
		// Issue #4488: after the consumer gate, the source run must still exist in the gate's repo.
		if err := requireGateTargetRepo(ctx, q, sourceRunID, gate); err != nil {
			return store.Run{}, err
		}
		// Issue #1626: serialize against an issue-run create on the same agent branch. The
		// run-branch lock is the closure's first statement (same (repo, ref) key the issue run
		// for N takes on agent/issue-N, store.RunBranchLockClass); the check below is a new
		// READ COMMITTED statement, so a waiter sees the holder's committed issue run. An
		// active issue run for N keeps runs.branch NULL until its terminal report, so issue_iid
		// is the only key that sees it; a non-canonical ref is not mapped
		// (issueIIDFromAgentBranch). The returned ErrBranchInUse is a plain sentinel and passes
		// straight through the error mapping after this call.
		if err := q.LockRunBranch(ctx, repoID, ref); err != nil {
			return store.Run{}, err
		}
		if iid, ok := issueIIDFromAgentBranch(ref); ok {
			busy, err := q.HasActiveIssueRunForIID(ctx, store.HasActiveIssueRunForIIDParams{RepoID: repoID, IssueIid: iid})
			if err != nil {
				return store.Run{}, err
			}
			if busy {
				return store.Run{}, ErrBranchInUse
			}
		}
		// Whenever this create writes the ledger (manual always; auto with an advance) the
		// current row is read here, under the branch lock. A LEGACY row (comment_marks NULL,
		// written before ADR-1199) has no namespaced state to advance: the write would be
		// refused or, worse, would mix scalar and namespaced state, so nothing is created and
		// the caller re-reads and bootstraps it (BootstrapReviewLedger).
		var cur store.GetMRReworkLedgerRow
		if recheck != nil || manual != nil || advance != nil {
			var err error
			if cur, err = readReworkLedger(ctx, q, repoID, ref); err != nil {
				return store.Run{}, err
			}
			if cur.Legacy && (manual != nil || advance != nil) {
				return store.Run{}, ErrReworkLedgerChanged
			}
		}
		if recheck != nil {
			if err := recheckReworkLedger(cur, recheck); err != nil {
				return store.Run{}, err
			}
		}
		if manual == nil {
			// Automatic path. PRD #1202: trigger_source is 'mr_rework' from the poller
			// detector. kind stays 'mr_rework' either way; only trigger_source discriminates
			// them (D7). A non-nil advance records the cycle in the same transaction below.
			run, err := q.CreateAutoMRReworkRun(ctx, store.CreateAutoMRReworkRunParams{
				UserID:           userID,
				RepoID:           repoID,
				IssueTitle:       title,
				IssueDescription: description,
				PipelineRef:      pgtype.Text{String: ref, Valid: true},
				MrIid:            pgtype.Int8{Int64: mrIID, Valid: true},
				TargetRunID:      pgtype.UUID{Bytes: sourceRunID, Valid: true},
				ReviewComments:   reviewJSON,
				WaitOnLimit:      waitOnLimit,
				TriggerSource:    triggerSource,
				// PRD #1429 M2 (D4): the inherited source-run harness, frozen in-tx.
				Harness: string(resolved.Harness),
				// PRD #4320 M4: the five provider binding columns (all NULL for a vendor run). Unstamped
				// would be a silent vendor run; createRunAtomic asserts the inserted row against the resolution.
				ModelProviderID:          bindingOf(resolved).ProviderID,
				ModelProviderRevision:    bindingOf(resolved).Revision,
				ModelProviderKeyMode:     bindingOf(resolved).KeyMode,
				ModelProviderKeySecretID: bindingOf(resolved).KeySecret,
				ModelProviderKeyRev:      bindingOf(resolved).KeyRev,
				ProviderChoice:           resolved.ProviderChoice,
			})
			if err != nil || advance == nil {
				return run, err
			}
			n, err := q.UpsertMRReworkLedger(ctx, store.UpsertMRReworkLedgerParams{
				RepoID:              repoID,
				Ref:                 ref,
				HighWater:           advance.MaxActionableID,
				Marks:               encodeMarks(advance.MaxActionable),
				PendingAdd:          encodeKeys(advance.PendingAdd),
				PendingRemove:       encodeKeys(advance.PendingRemove),
				PendingSuperseded:   encodeKeys(advance.PendingSuperseded),
				PendingSupersededBy: encodeKeys(advance.PendingSupersededBy),
			})
			if err != nil {
				return store.Run{}, fmt.Errorf("advance mr rework ledger: %w", err)
			}
			if n == 0 {
				// The row turned legacy-only between the read above and the write; returning
				// an error rolls the run INSERT back with it.
				return store.Run{}, ErrReworkLedgerChanged
			}
			return run, nil
		}
		// Manual (on-demand) path: the run INSERT and the non-counting mark advance
		// commit atomically as ONE statement — trigger_source='manual' is hard-coded in the
		// query, so it is not a param here (PRD #1202 review-finding hardening).
		return q.CreateManualMRReworkRunAndAdvance(ctx, store.CreateManualMRReworkRunAndAdvanceParams{
			UserID:              userID,
			RepoID:              repoID,
			IssueTitle:          title,
			IssueDescription:    description,
			PipelineRef:         pgtype.Text{String: ref, Valid: true},
			MrIid:               pgtype.Int8{Int64: mrIID, Valid: true},
			TargetRunID:         pgtype.UUID{Bytes: sourceRunID, Valid: true},
			ReviewComments:      reviewJSON,
			WaitOnLimit:         waitOnLimit,
			HighWater:           manual.MaxActionableID,
			Marks:               encodeMarks(manual.MaxActionable),
			PendingAdd:          encodeKeys(manual.PendingAdd),
			PendingRemove:       encodeKeys(manual.PendingRemove),
			PendingSuperseded:   encodeKeys(manual.PendingSuperseded),
			PendingSupersededBy: encodeKeys(manual.PendingSupersededBy),
			// PRD #1429 M2 (D4): the inherited source-run harness, frozen in-tx.
			Harness: string(resolved.Harness),
			// PRD #4320 M4: the five provider binding columns (all NULL for a vendor run). Unstamped
			// would be a silent vendor run; createRunAtomic asserts the inserted row against the resolution.
			ModelProviderID:          bindingOf(resolved).ProviderID,
			ModelProviderRevision:    bindingOf(resolved).Revision,
			ModelProviderKeyMode:     bindingOf(resolved).KeyMode,
			ModelProviderKeySecretID: bindingOf(resolved).KeySecret,
			ModelProviderKeyRev:      bindingOf(resolved).KeyRev,
			ProviderChoice:           resolved.ProviderChoice,
		})
	}, harnessCreationOrigin{InheritFrom: &sourceRun, ConsumerGateRepo: gate})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// WHERE NOT EXISTS matched an active cross-kind ci_fix sibling on this pipeline_ref:
			// the branch is occupied. (Sequential path — a committed sibling is visible.)
			return store.Run{}, ErrBranchInUse
		}
		if uniqueViolationOn(err, "uq_runs_one_active_branch_ref") {
			// Concurrent-window race: the durable cross-kind spanning index arbitrated and
			// this insert lost. A ci_fix (or another mr_rework) holds the branch → ErrBranchInUse.
			return store.Run{}, ErrBranchInUse
		}
		if isUniqueViolation(err) {
			// uq_runs_one_active_mr_rework: a second active rework on the same MR. A same-MR
			// duplicate actually trips BOTH partial indexes at once (same MR ⇒ same
			// pipeline_ref), so this branch is reached only because Postgres reports the
			// violation on uq_runs_one_active_mr_rework FIRST — it is created before
			// uq_runs_one_active_branch_ref in migration 00167 (lower OID), so the
			// uq_runs_one_active_branch_ref check above does not match. That ordering is
			// pinned by TestCreateAutoMRReworkRunSameMRDuplicateIsActiveExistsLiveDB; a
			// migration that recreated the two indexes in reverse order would regress this.
			return store.Run{}, ErrActiveMRReworkExists
		}
		return store.Run{}, err
	}
	// queued drives no board-column move for an mr_rework run (issue_iid is NULL, so
	// notifyOnce skips it), but firing the hook keeps the live status broadcast
	// consistent with issue runs.
	s.notify(run.ID, "queued")
	logRunCreated(run)
	return run, nil
}

// readReworkLedger reads the current ledger row under the run-branch lock. A missing row is a
// zero row (non-legacy, empty) and must not escape as pgx.ErrNoRows, which the caller would map
// to ErrBranchInUse.
func readReworkLedger(ctx context.Context, q Store, repoID uuid.UUID, ref string) (store.GetMRReworkLedgerRow, error) {
	cur, err := q.GetMRReworkLedger(ctx, store.GetMRReworkLedgerParams{RepoID: repoID, Ref: ref})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return store.GetMRReworkLedgerRow{}, fmt.Errorf("read mr rework ledger: %w", err)
		}
		return store.GetMRReworkLedgerRow{}, nil
	}
	return cur, nil
}

// recheckReworkLedger is the in-transaction re-validation of a create decision (issue #2347).
// It must run under the run-branch lock so a competing create has committed or is waiting, on
// the row readReworkLedger returned. Deltas stay with the pre-listing plan; only freshness, the
// cap and, on the automatic path (requireHead, issue #5175), the head rule are judged on that row.
func recheckReworkLedger(cur store.GetMRReworkLedgerRow, rc *reworkRecheck) error {
	state, err := LedgerStateFromRow(cur)
	if err != nil {
		// A legacy row is refused earlier, under the lock; what reaches here is a stored
		// ledger that does not decode, which a retry cannot fix.
		return fmt.Errorf("decode mr rework ledger: %w", err)
	}
	if rc.enforceCap && int(cur.AttemptCount) >= rc.capLimit {
		return ErrMRReworkCapReached
	}
	if !rc.fresh.HasNewAgainst(state) {
		if rc.fresh.PlanAssessed().UnknownNew > 0 {
			return ErrReworkPermissionUnknown
		}
		return ErrReworkNothingNew
	}
	if rc.requireHead && !rc.fresh.HasNewOnHeadAgainst(state, rc.headSHA) {
		// Everything still new was written against a superseded head (issue #5175).
		slog.Debug("workersvc: mr rework refused: every new comment names a superseded head")
		return ErrReworkNothingNew
	}
	return nil
}

// The on-demand mr_rework validation sentinels (PRD #1202). Each is a DISTINCT typed error
// so StartMRReworkForRun's caller (the handler) can map it to a specific status + message;
// their Error() text is the user-facing reason the handler surfaces verbatim on a 409. They
// are the CORRECTNESS guards the manual path keeps (Decision 2) — the policy gates (cap,
// debounce, staleness, green pipeline) are deliberately skipped.
var (
	// ErrReworkKindUnsupported / ErrReworkRunNotCompleted: the run is not a completed
	// issue/prompt/self_improve run. Two sentinels (the handler test distinguishes the kind
	// and status classes) sharing one user message, since both mean "not a completed
	// reworkable run".
	ErrReworkKindUnsupported = errors.New("only a completed issue, prompt or self-improvement run can be reworked")
	ErrReworkRunNotCompleted = errors.New("only a completed issue, prompt or self-improvement run can be reworked")
	ErrReworkNoMR            = errors.New("this run has no merge request")
	ErrReworkNoBranch        = errors.New("this run has no merge request branch")
	ErrReworkMRNotOpen       = errors.New("the merge request is not open")
	ErrReworkNoToken         = errors.New("add an Anthropic token first")
	ErrReworkNothingNew      = errors.New("nothing to rework: no new review comments since the last cycle, and no guidance given")
	// ErrReworkPermissionUnknown (issue #2347): there are new review comments, but none of
	// their authors could be verified as having repository access yet (the forge lookup failed
	// or ran out of time), and no guidance was given. Retrying later can succeed, which is what
	// distinguishes it from ErrReworkNothingNew.
	ErrReworkPermissionUnknown = errors.New("the new review comments are from authors whose repository access could not be verified yet; try again shortly, or give guidance")
	// ErrReworkLedgerChanged (ADR-1199): the MR's ledger row is legacy, or changed under a
	// bootstrap or an advance, so nothing was created or written. Retrying re-reads the row
	// (and bootstraps a legacy one) and succeeds.
	ErrReworkLedgerChanged = errors.New("the review comment state changed while this request ran; try again")
	// ErrReviewLedgerBootstrapOverflow: upgrading a legacy ledger row would expand its pending
	// ids past ReviewPendingCap (an id present in several comment namespaces becomes one key per
	// namespace). The row is left untouched; an operator must reset it.
	ErrReviewLedgerBootstrapOverflow = errors.New("this merge request's review ledger is too large to upgrade automatically; an operator must reset it (see docs/mr-review-watcher.md)")
)

// StartMRReworkForRun mints an ON-DEMAND mr_rework run for a completed run's still-open MR,
// past the automatic cap, with optional owner guidance (PRD #1202). It OWNS the run-state
// checks and the create so the web and CLI (which both reach it through one endpoint) cannot
// drift, mirroring how createCIFixRun centralises the ci-autofix guards.
//
// It skips the four POLICY gates the automatic detector applies (the cap, the quiet-period
// debounce, the head-SHA staleness check, and the green-pipeline requirement — a human
// pressing the button is attended spend on their own token, Decision 1/2) and keeps every
// CORRECTNESS guard: the run must be a completed issue/prompt/self_improve run whose MR is
// open and whose branch is present, its owner must hold an Anthropic token, and the
// create-time cross-kind branch guard + one-active-mr_rework index still run inside
// CreateManualMRReworkRun. The admin
// kill-switch is enforced by the handler (the settings cache is out of workersvc's reach).
//
// res is the finished author assessment of the MR's review comments the handler built from
// the forge (nil is fine — a guidance-only trigger still proceeds). Its snapshot carries
// ELIGIBLE comments only (issue #2347). On success it advances the consumed
// marks WITHOUT spending an automatic cycle (GREATEST/advance-only, attempt_count
// untouched) and resets the halt latch (halt_notified→false, unconditional even on a
// guidance-only cycle) — Decision 1/9 — so the automatic watcher never re-fires on the same
// comments and a genuinely-new comment that later hits the cap is announced once more.
//
// That advance is now performed ATOMICALLY with the create, in ONE SQL statement
// (CreateManualMRReworkRunAndAdvance): Postgres commits both the run and the ledger advance
// or neither. Previously the create and the advance were two non-atomic steps and an advance
// failure was only logged while the create returned success — leaving an unadvanced ledger
// that let the automatic watcher fire a DUPLICATE cycle on the same comments once the manual
// run went terminal. Folding them into one statement closes that window (the review finding
// this hardening addresses).
func (s *Service) StartMRReworkForRun(ctx context.Context, userID, runID uuid.UUID, guidance string, res *ReviewSnapshotResult) (store.Run, error) {
	// Owner-scoped read — never trust a handler-supplied row. A foreign/missing run is
	// ErrRunNotFound, which the handler maps to 404 (never 403).
	run, err := s.q.GetRunByIDForUser(ctx, store.GetRunByIDForUserParams{ID: runID, UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, ErrRunNotFound
		}
		return store.Run{}, err
	}

	// Correctness guards (Decision 2), each a distinct 409 reason.
	switch run.Kind {
	case runkind.Issue, runkind.Prompt, runkind.SelfImprove:
	default:
		return store.Run{}, ErrReworkKindUnsupported
	}
	if run.Status != "completed" {
		return store.Run{}, ErrReworkRunNotCompleted
	}
	if !run.MrIid.Valid {
		return store.Run{}, ErrReworkNoMR
	}
	if run.MrState.String != "opened" {
		return store.Run{}, ErrReworkMRNotOpen
	}
	// A completed issue/prompt/self_improve run's branch is nullable (only 'task' forces
	// branch NOT NULL), and an empty-but-valid branch would slip through the mr_rework
	// pipeline_ref-NOT-NULL constraint and then fail at worker claim assembly ("mr_rework
	// run claim is missing its MR branch (pipeline_ref)"). Refuse before token/ledger/create.
	if !run.Branch.Valid || run.Branch.String == "" {
		return store.Run{}, ErrReworkNoBranch
	}

	repoID := uuid.UUID(run.RepoID.Bytes)
	ref := run.Branch.String
	mrIID := run.MrIid.Int64

	// The owner must be able to pay for the run this would mint (the candidate query's
	// token gate, applied at the door instead of burning a worker on a doomed run).
	// PRD #1429 M2: the door gate is HARNESS-AWARE — a Codex source run inherits Codex, whose
	// usability is Codex-credential-based, so an Anthropic token is NOT required for it. The
	// authoritative codex-usability check is createRunResolved (it fails ErrNoCredentialForHarness
	// if the inherited codex harness is unusable). Only a Claude source run keeps the Anthropic gate.
	if Harness(run.Harness) != HarnessCodex {
		// PRD #1732 D15: only an ENABLED token can pay; a slot whose tokens are all
		// disabled has no default and refuses at the door like a token-less owner.
		hasToken, err := s.q.UserHasEnabledAnthropicToken(ctx, userID)
		if err != nil {
			return store.Run{}, fmt.Errorf("check anthropic token: %w", err)
		}
		if !hasToken {
			return store.Run{}, ErrReworkNoToken
		}
	}

	// What the assessed snapshot means for the ledger row the assessment began with (read by the
	// handler BEFORE it listed the comments, so a pending key absent from the listing is gone;
	// the DELTAS come from that pre-listing row, while freshness is re-validated against the
	// current row under the create lock), computed EXACTLY as the detector does
	// (ReviewSnapshotResult.Plan): only an eligible actionable comment counts, and
	// plan.HasNew is the "there is something new and actionable" test. The automatic watcher
	// additionally applies the head rule (HasNewOnHeadAssessed, issue #5175); the on-demand path
	// deliberately does not.
	var snapshot *ReviewCommentsSnapshot
	var plan ReviewPlan
	if res != nil {
		snapshot = res.Snapshot
		plan = res.PlanAssessed()
	}

	// A bare trigger with nothing new and no guidance is refused: there is nothing to do
	// (Decision 3: guidance alone is a valid trigger). When the reason is that the new
	// comments' authors could not be verified yet, say so: that one is worth retrying.
	if !plan.HasNew && strings.TrimSpace(guidance) == "" {
		// Pending keys the caps evicted fall back to human review even though no run is created
		// (with guidance the create below removes them in its own statement).
		// Best-effort, like the watcher: a failed removal must not turn the 409 refusal into a 500.
		// The next tick retries the same removal, so only the error text (no comment bodies) is logged.
		if err := s.dropEvictedPending(ctx, repoID, ref, plan); err != nil {
			slog.Warn("mr rework: dropping evicted pending review comment ids failed; still refusing", "repo_id", repoID, "ref", ref, "error", err)
		}
		if plan.UnknownNew > 0 {
			return store.Run{}, ErrReworkPermissionUnknown
		}
		return store.Run{}, ErrReworkNothingNew
	}

	// Compose the description: the automatic path's sentence (mirrored from the detector)
	// plus the owner's guidance section via the one shared composer. Title names the
	// on-demand origin so it is distinguishable at a glance from an automatic cycle.
	body := fmt.Sprintf("Address the new review comments on merge request !%d for `%s`, folding the fixes onto the existing branch.", mrIID, ref)
	description := ComposeRunDescription(body, guidance)
	title := fmt.Sprintf("Rework MR review (on demand): %s (!%d)", ref, mrIID)

	// The create and the non-counting mark advance are ONE atomic statement
	// (CreateManualMRReworkRunAndAdvance): plan.MaxActionable are the marks to advance to
	// (UNCONDITIONAL — GREATEST keeps it where it is on a guidance-only trigger, and the
	// advance is what resets halt_notified for the new halt episode, Decision 9). Postgres
	// commits the run and the advance together or rolls both back, so a returned run can
	// never leave the ledger unadvanced.
	// A bare trigger (no guidance) is only worth a run while its comments are still new, so it
	// re-validates freshness under the create lock: another request may have consumed them
	// since the handler's pre-listing ledger read. Guidance is a valid trigger on its own.
	// The on-demand path stays exempt from the automatic cap (enforceCap false).
	var recheck *reworkRecheck
	if res != nil && strings.TrimSpace(guidance) == "" {
		recheck = &reworkRecheck{fresh: res}
	}
	run, err = s.CreateManualMRReworkRun(ctx, userID, repoID, ref, mrIID, run.ID, title, description, snapshot, plan, recheck)
	if err != nil {
		// ErrBranchInUse / ErrActiveMRReworkExists map straight through to the handler's 409s.
		return store.Run{}, err
	}

	return run, nil
}

// dropEvictedPending removes the pending keys the snapshot caps evicted from the ledger's
// pending set without creating a run or spending a cycle (RemoveMRReworkPendingKeys).
func (s *Service) dropEvictedPending(ctx context.Context, repoID uuid.UUID, ref string, plan ReviewPlan) error {
	if len(plan.PendingEvicted) == 0 {
		return nil
	}
	if err := s.q.RemoveMRReworkPendingKeys(ctx, store.RemoveMRReworkPendingKeysParams{RepoID: repoID, Ref: ref, Keys: encodeKeys(plan.PendingEvicted)}); err != nil {
		return fmt.Errorf("drop evicted pending review comment keys: %w", err)
	}
	return nil
}
