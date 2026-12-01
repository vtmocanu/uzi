package poller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// ciAutofixStore is the subset of *store.Queries the CI-autofix detector reads and
// writes: the candidate enumeration plus the loop-guard ledger (PRD #71 M4). Kept
// as an interface for the same reason autopilotStore is — the poller unit tests
// drive it with an in-memory fake, the live SQL is pinned separately.
type ciAutofixStore interface {
	ListCIAutofixCandidateRefs(ctx context.Context, repoID uuid.UUID) ([]store.ListCIAutofixCandidateRefsRow, error)
	GetCIAutofixAttempt(ctx context.Context, arg store.GetCIAutofixAttemptParams) (store.CiAutofixAttempt, error)
	UpsertCIAutofixAttempt(ctx context.Context, arg store.UpsertCIAutofixAttemptParams) error
	RecordCIAutofixPipeline(ctx context.Context, arg store.RecordCIAutofixPipelineParams) error
	SetCIAutofixHaltNotified(ctx context.Context, arg store.SetCIAutofixHaltNotifiedParams) error
	GetActiveCIFixTargetForRef(ctx context.Context, arg store.GetActiveCIFixTargetForRefParams) (pgtype.Int8, error)
}

// CIAutoFixRunStarter creates an automatic ci_fix run through workersvc's shared
// create path (PRD #71 M4). *workersvc.Service satisfies it. Keeping run creation
// on the workersvc side (rather than re-implementing it here) is what makes an
// automatic fix and a manual "Fix CI" click share one state machine and one set of
// guards — the one-active-ci_fix-per-ref index and the cross-kind same-branch
// exclusion — so the detector receives ErrActiveFixExists / ErrBranchInUse to
// swallow on a race with the manual button. It also returns
// workersvc.ErrCIAutofixIneligible when the in-transaction recheck finds the branch's
// selected run opted out (issue #4617); the detector treats that as a skip, not a failure.
type CIAutoFixRunStarter interface {
	CreateAutoCIFixRun(ctx context.Context, userID, repoID uuid.UUID, ref, title, description string, snapshot workersvc.FailureSnapshot, ciConfigPaths []string) (store.Run, error)
}

// CIAutofixNotifier records the halt notification and sends its Slack DM to the ref's
// owner (PRD #71 M6, PRD #1650 D3). *notifysvc.Service satisfies it. Optional
// (nil-safe): a detector built without a notifier still starts/halts runs and posts
// issue comments, it just sends no DM and records no row.
type CIAutofixNotifier interface {
	Notify(ctx context.Context, n notifysvc.Notification) (store.Notification, error)
}

// CIAutofixSettings resolves the admin kill-switch (PRD #914). *settings.Cache
// satisfies it. CiAutofixEnabled is three-state and error-propagating (see its doc);
// the detector maps a non-nil error to OFF (fail closed).
type CIAutofixSettings interface {
	CiAutofixEnabled(ctx context.Context) (bool, error)
}

// CIAutoFix is the poller's post-pipeline-sync CI-autofix detector (PRD #71 M6),
// the sibling of the autopilot detector. It is stateless and safe for concurrent
// use across the per-repo sync goroutines: it only reads its injected collaborators
// and touches distinct (repo, ref) ledger rows. Detection lives HERE, never in
// forgesvc, whose sync methods are shared with the manual board Refresh and must
// never spawn runs.
type CIAutoFix struct {
	q        ciAutofixStore
	runs     CIAutoFixRunStarter
	notifier CIAutofixNotifier
	set      CIAutofixSettings

	maxJobs      int
	logTailBytes int
	maxAttempts  int
	configPaths  []string
}

// NewCIAutoFix builds a detector. q is the store, runs creates the automatic ci_fix
// runs (workersvc), notifier sends the halt DM (notifysvc, nil-safe), set resolves
// the admin kill-switch (settings). maxJobs / logTailBytes bound the failure snapshot;
// maxAttempts is the auto-fix cap; configPaths is the guard's default CI-config watch set.
func NewCIAutoFix(q ciAutofixStore, runs CIAutoFixRunStarter, notifier CIAutofixNotifier, set CIAutofixSettings, maxJobs, logTailBytes, maxAttempts int, configPaths []string) *CIAutoFix {
	return &CIAutoFix{
		q:            q,
		runs:         runs,
		notifier:     notifier,
		set:          set,
		maxJobs:      maxJobs,
		logTailBytes: logTailBytes,
		maxAttempts:  maxAttempts,
		configPaths:  configPaths,
	}
}

// detect is the post-pipeline-sync CI-autofix hook. It runs after a repo's
// pipeline-status cache is fresh (only when the pipeline watch is on), a sibling of
// the autopilot detector. For each eligible failing agent-MR branch it decides,
// through the loop-guard state machine, whether to start an automatic ci_fix run,
// halt with one explanatory comment, or silently record the pipeline.
//
// Every per-candidate failure is log-and-skipped (the poller convention): a forge
// blip or a DB error on one ref must not stall the tick or the other refs, and an
// unrecorded pipeline simply re-evaluates next tick.
func (d *CIAutoFix) detect(ctx context.Context, r store.ListEnabledReposWithConnectionsRow, ch forge.CodeHost, tr forge.IssueTracker) {
	// PRD #914 fail-closed admin gate: CiAutofixEnabled propagates its store error
	// (three-state read), and the detector — the caller that owns the fail-closed
	// decision — maps a non-nil error to OFF. Absent → ON is resolved inside
	// CiAutofixEnabled.
	enabled, err := d.set.CiAutofixEnabled(ctx)
	if err != nil {
		slog.Error("poller: ci-autofix admin gate read", "repo", r.PathWithNamespace, "error", err)
		return // fail closed
	}
	if !enabled {
		return
	}

	cands, err := d.q.ListCIAutofixCandidateRefs(ctx, r.ID)
	if err != nil {
		slog.Error("poller: list ci-autofix candidates", "repo", r.PathWithNamespace, "error", err)
		return
	}
	if len(cands) == 0 {
		return
	}
	for _, cand := range cands {
		if ctx.Err() != nil {
			return
		}
		d.detectOne(ctx, r, ch, tr, cand)
	}
}

// detectOne runs the loop-guard state machine for one candidate ref (PRD #71
// sequence diagram): dedup, active-run swallow, no-progress / cap halt, or proceed.
func (d *CIAutoFix) detectOne(ctx context.Context, r store.ListEnabledReposWithConnectionsRow, ch forge.CodeHost, tr forge.IssueTracker, cand store.ListCIAutofixCandidateRefsRow) {
	ref := cand.Ref.String

	// Scheduled-run branches (`uzi/prompt-…`, `uzi/self-improve/…`) do not parse to an
	// issue iid, and are now PROCESSED normally (PRD #908): the ci_fix still fires — only
	// the issue comments (start + halt) are suppressed, since there is no issue to comment
	// on. The halt notification (notifyHalt) still fires for both branch shapes. When !ok,
	// iid is 0, which is fine for the notification payload. For an
	// `agent/issue-N` branch the parse still succeeds and the comments still post
	// (issue-run behavior unchanged).
	iid, ok := issueIIDFromBranch(ref)

	// 1. Attempt state. CARRY-FORWARD FROM M4: GetCIAutofixAttempt returns a row with
	// attempt_count=0 for a ref that was only ever RecordCIAutofixPipeline'd (the
	// swallow path), so every gate below keys on attempt_count, NEVER on row-existence.
	// pgx.ErrNoRows is the zero attempt (count=0, no signature, no pipeline, not
	// halt-notified).
	attempt, err := d.q.GetCIAutofixAttempt(ctx, store.GetCIAutofixAttemptParams{RepoID: r.ID, Ref: ref})
	switch {
	case err == nil, errors.Is(err, pgx.ErrNoRows):
		// zero attempt on ErrNoRows (the generated :one returns a zero-value struct).
	default:
		slog.Error("poller: ci-autofix get attempt", "repo", r.PathWithNamespace, "ref", ref, "error", err)
		return
	}
	count := int(attempt.AttemptCount)
	lastPipelineValid := attempt.LastPipelineID.Valid
	lastPipelineID := attempt.LastPipelineID.Int64
	lastSigValid := attempt.LastSignature.Valid
	lastSig := attempt.LastSignature.String
	haltNotified := attempt.HaltNotified

	// 2. DEDUP: this pipeline was already the last one handled for this ref. Nothing to do.
	if lastPipelineValid && lastPipelineID == cand.PipelineID {
		return
	}

	// 3. ACTIVE-RUN SWALLOW (M-b): a ci_fix run is already in flight for this ref.
	// Record this pipeline WITHOUT advancing the counter, but cap the recorded
	// last_pipeline_id at the active run's TARGET (its failing pipeline) — so the
	// fix's OWN result pipeline, which is newer than the target, is not deduped away
	// and gets evaluated as attempt N+1 on a later tick.
	target, err := d.q.GetActiveCIFixTargetForRef(ctx, store.GetActiveCIFixTargetForRefParams{
		RepoID: r.ID,
		Ref:    pgtype.Text{String: ref, Valid: true},
	})
	switch {
	case err == nil:
		// A ci_fix run always carries a non-null pipeline_id (runs_kind_shape CHECK), so
		// target.Valid is effectively always true here. Defensive: on an unexpected NULL,
		// do NOT record cand.PipelineID — advancing last_pipeline_id to the fix's own
		// candidate pipeline could dedup the fix's OWN result pipeline away. Leave the
		// ledger unmoved (re-evaluated next tick, still swallowed while the run is live).
		if !target.Valid {
			return
		}
		recordID := cand.PipelineID
		if target.Int64 < recordID {
			recordID = target.Int64
		}
		d.recordPipeline(ctx, r, ref, recordID)
		return
	case errors.Is(err, pgx.ErrNoRows):
		// No active fix on this ref: fall through.
	default:
		slog.Error("poller: ci-autofix active-fix target", "repo", r.PathWithNamespace, "ref", ref, "error", err)
		return
	}

	// 4. Build the snapshot + signature NOW: the no-progress check needs the current
	// signature, and the proceed path needs the snapshot to freeze onto the run. A
	// transient forge error leaves the ref for the next tick (unrecorded).
	ps := store.PipelineStatus{
		PipelineID: cand.PipelineID,
		Ref:        ref,
		Sha:        cand.Sha,
		WebUrl:     cand.PipelineWebUrl,
	}
	snap, err := workersvc.BuildFailureSnapshot(ctx, ch, r.ForgeProjectID, ps, d.maxJobs, d.logTailBytes)
	if err != nil {
		// Already PAT-redacted by the driver.
		slog.Warn("poller: ci-autofix build snapshot", "repo", r.PathWithNamespace, "ref", ref, "error", err)
		return
	}
	sig := workersvc.FailureSignature(snap)

	// 5. HALT decision. capped: we have spent the attempt budget. noProgress: the last
	// auto attempt targeted the identical failure signature, so another try would loop.
	noProgress := count >= 1 && lastSigValid && lastSig == sig
	capped := count >= d.maxAttempts
	if capped || noProgress {
		// Cap takes precedence over no-progress: at the budget's end we will not retry
		// on ANY failure, so the message must say the limit was reached, not "no progress".
		reason := haltNoProgress
		if capped {
			reason = haltCap
		}
		if !haltNotified {
			// NOTIFY-THEN-LATCH-THEN-COMMENT (issue #1675): after PRD #1650 the Slack DM
			// may be the only halt signal (an issueless branch has no issue to comment on),
			// so it is recorded durably FIRST. A notify that fails to persist returns before
			// the latch and the comment, so the next tick retries the whole halt. If the
			// latch then fails to persist we return before commenting: the next tick
			// re-notifies (a duplicate DM, accepted) but a comment never lacks its latch.
			// Net: the DM is at-least-once, the comment at-most-once.
			if err := d.notifyHalt(ctx, cand, iid, haltReasonPayload(reason, d.maxAttempts)); err != nil {
				slog.Warn("poller: ci-autofix notify halt (halt retried next tick)", "repo", r.PathWithNamespace, "ref", ref, "error", err)
				return
			}
			if err := d.q.SetCIAutofixHaltNotified(ctx, store.SetCIAutofixHaltNotifiedParams{
				LastPipelineID: pgtype.Int8{Int64: cand.PipelineID, Valid: true},
				RepoID:         r.ID,
				Ref:            ref,
			}); err != nil {
				slog.Error("poller: ci-autofix set halt-notified", "repo", r.PathWithNamespace, "ref", ref, "error", err)
				return
			}
			// The issue comment is the primary outward halt signal for an issue-backed
			// branch (best-effort).
			if ok {
				if _, err := tr.CreateIssueNote(ctx, r.ForgeProjectID, iid, haltCommentBody(reason, d.maxAttempts, cand.MrIid)); err != nil {
					// Already PAT-redacted by the driver; the latch is set, so the comment is lost, not retried.
					slog.Warn("poller: ci-autofix halt comment", "repo", r.PathWithNamespace, "ref", ref, "error", err)
				}
			}
		} else {
			// Already notified: silently move last_pipeline_id past this pipeline so it
			// is not re-evaluated. No second comment.
			d.recordPipeline(ctx, r, ref, cand.PipelineID)
		}
		return
	}

	// 6. PROCEED: start an automatic ci_fix run. Resolve the guard's watch set (default
	// globs unioned with the project's own ci_config_path); a fetch failure degrades to
	// the defaults.
	projectPath, err := ch.ProjectCIConfigPath(ctx, r.ForgeProjectID)
	if err != nil {
		slog.Warn("poller: ci-autofix ci_config_path", "repo", r.PathWithNamespace, "ref", ref, "error", err)
		projectPath = ""
	}
	ciConfigPaths := workersvc.MergeCIConfigPaths(d.configPaths, projectPath)

	// Mirror the manual Fix-CI handler's title/description (handler/ci_fix.go).
	title := fmt.Sprintf("Fix CI: %s pipeline #%d", ref, cand.PipelineID)
	description := fmt.Sprintf("Diagnose and fix the failed pipeline for `%s`.\n\nFailing pipeline: %s", ref, cand.PipelineWebUrl)

	// CREATE-THEN-COMMENT: create the run first so a race with the manual button never
	// draws a spurious "started" comment. On success, UPSERT-THEN-COMMENT — the ledger
	// write (which increments the counter) is what makes the next tick's active-run
	// swallow prevent a double run if a crash follows; a lost comment is the accepted trade.
	_, err = d.runs.CreateAutoCIFixRun(ctx, cand.UserID, r.ID, ref, title, description, snap, ciConfigPaths)
	switch {
	case err == nil:
		if err := d.q.UpsertCIAutofixAttempt(ctx, store.UpsertCIAutofixAttemptParams{
			RepoID:         r.ID,
			Ref:            ref,
			LastSignature:  pgtype.Text{String: sig, Valid: true},
			LastPipelineID: pgtype.Int8{Int64: cand.PipelineID, Valid: true},
		}); err != nil {
			// The run is active; the next tick's active-run swallow keeps it from doubling.
			slog.Error("poller: ci-autofix upsert attempt", "repo", r.PathWithNamespace, "ref", ref, "error", err)
			return
		}
		if ok {
			if _, err := tr.CreateIssueNote(ctx, r.ForgeProjectID, iid, startCommentBody(ref, cand.PipelineWebUrl)); err != nil {
				slog.Warn("poller: ci-autofix start comment", "repo", r.PathWithNamespace, "ref", ref, "error", err)
			}
		}
	case errors.Is(err, workersvc.ErrTerminalConsumerGateBusy):
		// Issue #4488: a terminal-ref retirement briefly holds the repo's consumer gate and nothing
		// was created. Unlike the swallow arm below this must NOT record the pipeline: the failing
		// pipeline stays a candidate and the next tick retries.
		slog.Debug("poller: ci-autofix deferred, terminal consumer gate busy", "repo", r.PathWithNamespace, "ref", ref)
	case errors.Is(err, workersvc.ErrCIFixReservedEvalRef):
		d.recordPipeline(ctx, r, ref, cand.PipelineID)
	case errors.Is(err, workersvc.ErrActiveFixExists), errors.Is(err, workersvc.ErrBranchInUse):
		// A race with the manual Fix-CI button (or an issue run on the branch): swallow,
		// no comment, do not advance the counter.
		d.recordPipeline(ctx, r, ref, cand.PipelineID)
	case errors.Is(err, workersvc.ErrCIFixPRUnresolved):
		// The branch's PR association is ambiguous (issue #4079): no run, no comment, no
		// counter. Record the pipeline so the ref is not re-evaluated every tick; the next
		// failing pipeline is a fresh candidate, and the owner can press Fix CI.
		slog.Warn("poller: ci-autofix PR association unresolved", "repo", r.PathWithNamespace, "ref", ref, "error", err)
		d.recordPipeline(ctx, r, ref, cand.PipelineID)
	case errors.Is(err, workersvc.ErrCIFixPRUnavailable), errors.Is(err, workersvc.ErrCIFixBindingChanged):
		// Transient (forge unreachable, locked PR, candidates moved): leave the pipeline
		// unrecorded so the next tick retries.
		slog.Warn("poller: ci-autofix PR binding not verifiable, will retry", "repo", r.PathWithNamespace, "ref", ref, "error", err)
	case errors.Is(err, workersvc.ErrCIAutofixIneligible):
		// Issue #4617: the in-transaction recheck found the branch no longer eligible (opt-out,
		// cancellation or owner change since detection). Nothing was created: no ledger write,
		// no recorded pipeline, no comment. The next tick re-evaluates the ref from the listing.
		slog.Debug("poller: ci-autofix no longer eligible", "repo", r.PathWithNamespace, "ref", ref, "reason", err)
	default:
		// ErrRepoNotFound / a transient DB error: leave unrecorded so the next tick retries.
		slog.Error("poller: ci-autofix create run", "repo", r.PathWithNamespace, "ref", ref, "error", err)
	}
}

// recordPipeline moves last_pipeline_id WITHOUT advancing the attempt counter (the
// swallow / silent path). Best-effort: a write failure only re-evaluates the ref
// next tick, which the guards make a no-op.
func (d *CIAutoFix) recordPipeline(ctx context.Context, r store.ListEnabledReposWithConnectionsRow, ref string, pipelineID int64) {
	if err := d.q.RecordCIAutofixPipeline(ctx, store.RecordCIAutofixPipelineParams{
		RepoID:         r.ID,
		Ref:            ref,
		LastPipelineID: pgtype.Int8{Int64: pipelineID, Valid: true},
	}); err != nil {
		slog.Error("poller: ci-autofix record pipeline", "repo", r.PathWithNamespace, "ref", ref, "error", err)
	}
}

// notifyHalt lands the ci_autofix_halted notification for the ref's owner (nil-safe: a
// nil notifier returns nil). No RunID (no run was started). The halt is actionable (the
// owner now presses Fix CI themselves), so it also DMs on Slack (PRD #1650 D3), linking
// to the failing pipeline. The Slack DM is DURABLE (issue #1675): redelivered by the
// notifysvc Redeliverer until posted. The caller notifies BEFORE setting the
// halt_notified latch and returns the error so the halt is retried next tick, which makes
// the DM at-least-once (a latch-write failure repeats it); the latch then keeps a settled
// halt to one notification.
//
// The ref (a forge branch name) and the reason go into Body RAW: the notifier's
// SlackMrkdwn owns their escaping, and escaping here too would double-escape them. The
// pipeline URL is forge-supplied, so it becomes the link only when notifysvc.SafeLinkURL
// accepts it; otherwise the DM goes out without a link.
func (d *CIAutoFix) notifyHalt(ctx context.Context, cand store.ListCIAutofixCandidateRefsRow, iid int64, reason string) error {
	if d.notifier == nil {
		return nil
	}
	ref := cand.Ref.String
	_, err := d.notifier.Notify(ctx, notifysvc.Notification{
		UserID:  cand.UserID,
		Kind:    "ci_autofix_halted",
		Payload: notifysvc.CIAutofixPayload{Ref: ref, PipelineWebURL: cand.PipelineWebUrl, IssueIID: iid, Reason: reason},
		RunID:   nil,
		Slack: &notifysvc.SlackRender{
			Emoji:     "🛑",
			Title:     "CI auto-fix stopped",
			Body:      "uzi stopped fixing CI automatically on " + ref + ": " + reason + ". Use Fix CI in uzi to try again yourself.",
			Link:      notifysvc.SafeLinkURL(cand.PipelineWebUrl),
			LinkLabel: "Open the pipeline",
		},
		DurableSlack: true,
	})
	return err
}

// issueIIDFromBranch parses the issue iid out of an agent MR branch. It is the
// inverse of the hard contract at workersvc/ci_fix.go — agentIssueBranch formats
// `agent/issue-<iid>` — and returns false for anything that does not match, so the
// detector never posts on a ref it cannot attribute to an issue.
func issueIIDFromBranch(ref string) (int64, bool) {
	const prefix = "agent/issue-"
	rest, ok := strings.CutPrefix(ref, prefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// Comment bodies. Posted to the forge (user-facing), so they avoid em dashes and
// name the manual "Fix CI" button as the escape hatch after a halt.

func startCommentBody(ref, pipelineWebURL string) string {
	return fmt.Sprintf(
		"**Automatic CI fix started.**\n\n"+
			"uzi noticed the pipeline for `%s` failed and started an automatic fix run. "+
			"Failing pipeline: %s\n\n"+
			"Follow it on the run in uzi. To take over instead, stop the run and use the \"Fix CI\" button to run it yourself.",
		ref, pipelineWebURL)
}

// haltReason distinguishes the two halt episodes so the outward comment and the
// halt DM's reason can each be truthful. They are NOT interchangeable: a cap halt is
// final for this branch, a no-progress halt below the cap is not — a different
// failure on the same branch can still be auto-fixed.
type haltReason int

const (
	haltCap        haltReason = iota // count >= maxAttempts: the attempt budget is spent.
	haltNoProgress                   // count >= 1 and the signature did not change: this failure is stuck.
)

// haltCommentBody is the user-facing forge comment for a halt. Two truthful bodies:
// the cap body says uzi will not retry this branch automatically; the no-progress
// body says only THIS failure is stuck and a different one may still be auto-fixed.
// User-facing, so no em dashes, and both name the manual "Fix CI" button.
func haltCommentBody(reason haltReason, maxAttempts int, mrIid pgtype.Int8) string {
	mrRef := ""
	if mrIid.Valid {
		mrRef = fmt.Sprintf(" on merge request !%d", mrIid.Int64)
	}
	if reason == haltCap {
		return fmt.Sprintf(
			"**Automatic CI fix stopped.**\n\n"+
				"uzi has reached the automatic CI fix attempt limit (%d) for this branch%s and will not retry automatically. "+
				"Use the \"Fix CI\" button in uzi to retry manually.",
			maxAttempts, mrRef)
	}
	return fmt.Sprintf(
		"**Automatic CI fix stopped.**\n\n"+
			"uzi stopped the automatic CI fix for this branch%s because the last attempt did not change the failure signature. "+
			"A different failure on this branch may still be auto-fixed (up to the %d-attempt limit), and you can use the \"Fix CI\" button in uzi to retry this one manually.",
		mrRef, maxAttempts)
}

// haltReasonPayload is the halt notification's `reason`: a short, DISTINCT phrase per
// halt kind, recorded in the payload and quoted in the Slack DM body. Kept separate
// from the fuller forge comment body so the two can evolve independently.
func haltReasonPayload(reason haltReason, maxAttempts int) string {
	if reason == haltCap {
		return fmt.Sprintf("reached the %d-attempt limit", maxAttempts)
	}
	return "the last attempt did not change the failure signature"
}
