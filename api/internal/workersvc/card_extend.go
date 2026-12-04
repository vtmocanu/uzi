package workersvc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The Slack run card's Extend control (PRD #4846): the store and service half of an owner's press
// on it. The card's value (card_controls_token.go) names the state of the run the card was drawn
// against; ExtendFromCard applies the press only while the locked run still is in that state.

var (
	// ErrExtendStale is what ExtendFromCard returns when the press was drawn against an earlier
	// state of the run: the extension total, the deadline's inputs, the park, the step the cap and
	// the room allow now, or a deadline that is no longer inside the window a card offers Extend in.
	// It is also what a write that matched no row returns. Nothing was written.
	ErrExtendStale = errors.New("this card was drawn against an earlier state of the run; nothing was extended")
	// ErrExtendModeChanged is what ExtendFromCard returns when the card offered an Extend on a
	// running run and the run has since parked at its time budget: the press is not replayed as a
	// resuming extend, the owner decides again on a fresh card. Nothing was written.
	ErrExtendModeChanged = errors.New("the run parked at its time budget after this card was drawn; nothing was extended")
	// ErrExtendFreshResume is what ExtendFromCard returns while the run has a pending or claimed
	// fresh resume transfer (issue #4628): an extension writes columns the transfer guards.
	// Nothing was written.
	ErrExtendFreshResume = errors.New("the run is being moved to another worker; nothing was extended")
)

// cardExtendWindow is how close to its deadline a running run has to be for a card's Extend to
// apply: the 15 minutes before the deadline in which the card offers it, plus the minute a press
// may take to arrive.
const cardExtendWindow = 15*time.Minute + 60*time.Second

// extensionCapRowsReader is the optional capability of the run-health settings reader that
// resolves the extension cap from rows read inside the caller's transaction (*settings.Cache).
type extensionCapRowsReader interface {
	RunExtensionCapSecondsFromRows([]store.AppSetting) (int, error)
}

var _ extensionCapRowsReader = (*settings.Cache)(nil)

// ExtendFromCard extends userID's run from the Slack run card: the Extend button. snap is the
// state the card was drawn against (DecodeCardExtendValue of the button's value) and anchor names
// the card and the presser. It runs in runLockedCardTx with the settings admission lock taken
// before every row lock (lock order: settings, run, anchor, users; no worker lock), so the cap it
// reads is the committed one and a settings writer that holds the exclusive lock is waited for, not
// raced.
//
// Under the locks, in order: a terminal run is ErrRunTerminal; a kind or an interactive run with
// no wall-clock timeout is ErrExtendNotTimed; a base-attestation hold is ErrBaseAttestationHeld; an
// active fresh resume is ErrExtendFreshResume; a snapshot of a running run whose row is now a wall
// park is ErrExtendModeChanged, and any other mode that does not describe the row, or any
// difference between the snapshot and the row, is ErrExtendStale; the cap is read from the rows
// (no reader, or a cap of 0, is ErrExtendDisabled); a step under a minute is
// ErrExtensionLimitReached and a step other than the card offered is ErrExtendStale; an active run
// with no deadline, or one further from its deadline than cardExtendWindow, is ErrExtendStale.
// The anchor fence and the eval-owned-run refusal were decided before any of these (runLockedCardTx), so
// a press on a replaced card is ErrCardAnchorMoved or ErrCardDeliveryInvalidated, never stale.
//
// The write adds snap.Secs and the audit row in one statement that also matches only a row still
// in the snapshot's state (submitExtend), or adds, resumes and audits a wall park the same way
// (extendAndResumeWallPark). A statement that matches no row is ErrExtendStale, and the run is not
// re-read. After a successful COMMIT, and only then, anchor.OnCommitted runs when set, and then
// the queued publication a wall-park resume captured, on s. The refusals return the typed errors
// unchanged; every other error before COMMIT is ErrGateTxNotStarted wrapping its cause, and every
// COMMIT error wraps ErrCommitUncertain.
func (s *Service) ExtendFromCard(ctx context.Context, userID, runID uuid.UUID, snap CardExtendSnapshot, anchor CardAnchor) (SubmitInputResult, error) {
	var (
		res    SubmitInputResult
		fanOut func(*Service)
	)
	// The wall-park publication closes over no context (PublishState and notify take none), so the
	// operation context runLockedCardTx cancels on return needs no arm context here, unlike the
	// cancel arm's fan-out (CancelFromCard).
	err := s.runLockedCardTx(ctx, userID, runID, anchor, false,
		func(ctx context.Context, tx pgx.Tx) error { return store.LockSettingsAdmission(ctx, tx) },
		func(opCtx context.Context, _ pgx.Tx, q *store.Queries, run store.Run) error {
			r, err := s.extendUnderCardLocks(opCtx, q, userID, run, snap, &fanOut)
			if err != nil {
				return err
			}
			res = r
			return nil
		})
	if err != nil {
		return SubmitInputResult{}, err
	}
	if anchor.OnCommitted != nil {
		anchor.OnCommitted()
	}
	if fanOut != nil {
		fanOut(s)
	}
	return res, nil
}

// extendUnderCardLocks is ExtendFromCard's decision and write on the locked run, in the order its
// doc comment gives. q is the transaction's queries; the write runs on a facade bound to them.
func (s *Service) extendUnderCardLocks(ctx context.Context, q *store.Queries, userID uuid.UUID, run store.Run, snap CardExtendSnapshot, fanOut *func(*Service)) (SubmitInputResult, error) {
	if terminalStatuses[run.Status] {
		return SubmitInputResult{}, ErrRunTerminal
	}
	if !runkind.WallTimed(run.Kind) || run.Interactive {
		return SubmitInputResult{}, fmt.Errorf("%w (a %s run has no wall-clock timeout)", ErrExtendNotTimed, run.Kind)
	}
	if IsBaseAttestationHeld(run) {
		return SubmitInputResult{}, ErrBaseAttestationHeld
	}
	_, err := q.GetActiveFreshResumeForRun(ctx, run.ID)
	switch {
	case err == nil:
		return SubmitInputResult{}, ErrExtendFreshResume
	case !errors.Is(err, pgx.ErrNoRows):
		return SubmitInputResult{}, err
	}

	parked := isBudgetExhaustedWallPark(run)
	switch {
	case snap.Mode == CardExtendModeActive && run.Status == "running":
	case snap.Mode == CardExtendModeActive && parked:
		return SubmitInputResult{}, ErrExtendModeChanged
	case snap.Mode == CardExtendModeWallPark && parked:
	default:
		return SubmitInputResult{}, ErrExtendStale
	}
	if !s.cardExtendSnapshotMatches(snap, run) {
		return SubmitInputResult{}, ErrExtendStale
	}

	capSeconds, err := s.cardExtendCap(ctx, q)
	if err != nil {
		return SubmitInputResult{}, err
	}
	step := CardExtendStepSeconds(run, capSeconds, s.p.RunTimeout, s.p.RunWallCeiling)
	if step < CardExtendMinSeconds {
		return SubmitInputResult{}, ErrExtensionLimitReached
	}
	if step != snap.Secs {
		return SubmitInputResult{}, ErrExtendStale
	}
	if snap.Mode == CardExtendModeActive {
		deadline := RunDeadline(run.StartedAt, run.BudgetWallSeconds, run.BudgetPausedSeconds, run.Kind, run.Interactive, run.Status,
			s.p.RunTimeout, run.BudgetExtensionSeconds, run.BudgetFinalizeSeconds)
		if deadline == nil {
			return SubmitInputResult{}, ErrExtendStale
		}
		if deadline.Sub(s.now()) > cardExtendWindow {
			return SubmitInputResult{}, ErrExtendStale
		}
	}

	exp := &extendExpectations{extensionSeconds: snap.Ext}
	bound := s.boundClaimControlService(q)
	var res SubmitInputResult
	if snap.Mode == CardExtendModeActive {
		exp.requireRunning = true
		// A snapshot with no start time can only be a run with no deadline, which was refused above;
		// its absent start is no constraint rather than a time that no row can equal.
		if !snap.StartedAt.IsZero() {
			exp.startedAt = pgtype.Timestamptz{Time: snap.StartedAt, Valid: true}
		}
		// -1 expects a NULL budget_wall_seconds (the column is constrained positive).
		wall := int32(-1)
		if snap.WallSeconds != nil {
			wall = *snap.WallSeconds
		}
		exp.wallSeconds = pgtype.Int4{Int32: wall, Valid: true}
		exp.pausedSeconds = pgtype.Int4{Int32: snap.PausedSeconds, Valid: true}
		exp.finalizeSeconds = pgtype.Int4{Int32: snap.FinalizeSeconds, Valid: true}
		res, err = bound.submitExtend(ctx, run, step, capSeconds, exp)
	} else {
		exp.statusSince = pgtype.Timestamptz{Time: snap.StatusSince, Valid: true}
		res, err = bound.extendAndResumeWallPark(ctx, userID, run, step, capSeconds, exp, fanOut)
	}
	if err != nil {
		if store.IsFreshResumeInProgress(err) {
			return SubmitInputResult{}, ErrExtendFreshResume
		}
		return SubmitInputResult{}, err
	}
	return res, nil
}

// cardExtendCap reads the per-request extension cap from the app_settings rows of the open
// transaction, after the settings admission lock, through the settings reader's rows accessor. A
// service with no settings reader, a reader without the accessor, or a cap that is not positive
// refuses as ErrExtendDisabled: the cached accessor the web path reads is never consulted here.
func (s *Service) cardExtendCap(ctx context.Context, q *store.Queries) (int, error) {
	reader, ok := s.healthSettings.(extensionCapRowsReader)
	if !ok {
		return 0, ErrExtendDisabled
	}
	rows, err := q.ListAppSettings(ctx)
	if err != nil {
		return 0, err
	}
	capSeconds, err := reader.RunExtensionCapSecondsFromRows(rows)
	if err != nil {
		return 0, err
	}
	if capSeconds <= 0 {
		return 0, ErrExtendDisabled
	}
	return capSeconds, nil
}

// cardExtendSnapshotMatches reports whether snap still describes run: the extension total and, for
// an active snapshot, the start time (to the microsecond PostgreSQL stores), the wall (the column
// when it is set, else the service's RUN_TIMEOUT at full precision, which is what the run's
// deadline falls back to), the paused seconds and the finalize seconds; for a wall-park snapshot,
// the park's own timestamp. A run with no start time matches only a snapshot with none.
func (s *Service) cardExtendSnapshotMatches(snap CardExtendSnapshot, run store.Run) bool {
	if snap.Ext != run.BudgetExtensionSeconds {
		return false
	}
	if snap.Mode == CardExtendModeWallPark {
		return run.StatusSince.Valid && sameMicrosecond(snap.StatusSince, run.StatusSince.Time)
	}
	if run.StartedAt.Valid {
		if !sameMicrosecond(snap.StartedAt, run.StartedAt.Time) {
			return false
		}
	} else if !snap.StartedAt.IsZero() {
		return false
	}
	if run.BudgetWallSeconds.Valid && run.BudgetWallSeconds.Int32 > 0 {
		if snap.WallSeconds == nil || *snap.WallSeconds != run.BudgetWallSeconds.Int32 {
			return false
		}
	} else if snap.WallSeconds != nil || snap.RunTimeoutNanos != int64(s.p.RunTimeout) {
		return false
	}
	return snap.PausedSeconds == run.BudgetPausedSeconds && snap.FinalizeSeconds == run.BudgetFinalizeSeconds
}

// sameMicrosecond reports whether a and b are the same instant at the precision PostgreSQL stores.
func sameMicrosecond(a, b time.Time) bool {
	return a.Truncate(time.Microsecond).Equal(b.Truncate(time.Microsecond))
}
