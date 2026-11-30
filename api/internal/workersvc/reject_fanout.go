package workersvc

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4868: a server-side plan reject (no live poller) commits the run to failed and then owes
// a terminal fan-out: the scope settle, the failed broadcast and notify kick, the judge enqueue
// and the checkpoint settle. RejectRunServerSide writes a run_reject_fanouts marker in the same
// statement, so a COMMIT whose reply was lost, or an API crash after the commit, leaves proof that
// the effects are owed. runRejectFanOut leases the marker, performs the effects and deletes the
// marker; the sweep (replayDueRejectFanOuts) and the Slack gate reconcile replay any marker whose
// writer did not finish.

const (
	// rejectFanOutPassBudget: see Service.rejectFanOutPassBudget. It is the hard deadline of the whole
	// sweep pass, list read included, so the pass delays the next sweeper tick by about this much.
	rejectFanOutPassBudget = 10 * time.Second
	// rejectFanOutOpTimeout: see Service.rejectFanOutOpTimeout. One started item never outlives the
	// pass deadline either.
	rejectFanOutOpTimeout = 8 * time.Second
	// rejectFanOutMinItemTime is the least time that must remain before the pass deadline for the pass
	// to lease another marker: a near-deadline start would burn an attempt (and double the backoff)
	// on an item that cannot finish.
	rejectFanOutMinItemTime = 2 * time.Second
	// rejectFanOutBroadcastFloor is the least item time that must remain to stamp the broadcast, so a
	// deadline cannot routinely land mid-statement on the stamp.
	rejectFanOutBroadcastFloor = time.Second
	// rejectFanOutLeaseBase is the first lease's backoff; each further attempt doubles it up to
	// 2^6 times (LeaseRejectFanOut).
	rejectFanOutLeaseBase = 2 * time.Minute
	// rejectFanOutIdle is how old a never-leased marker must be before the sweep takes it, so the
	// live writer is not raced.
	rejectFanOutIdle = 30 * time.Second
)

// rejectFanOutDeleteBeginner is the transaction beginner of the marker DELETE: the unexported test
// seam rejectFanOutDeleteTx when set, else the service's txBeginner. There is deliberately no
// s.q.(TxBeginner) fallback.
func (s *Service) rejectFanOutDeleteBeginner() TxBeginner {
	if s.rejectFanOutDeleteTx != nil {
		return s.rejectFanOutDeleteTx
	}
	return s.txBeginner
}

// leaseRejectFanOut leases the run's marker in its own short transaction, which commits before any
// effect. ok is false when there is no marker or its backoff has not expired.
func (s *Service) leaseRejectFanOut(ctx context.Context, runID uuid.UUID) (token int32, owed, ok bool, err error) {
	tx, err := s.txBeginner.Begin(ctx)
	if err != nil {
		return 0, false, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := store.New(tx).LeaseRejectFanOut(ctx, store.LeaseRejectFanOutParams{
		Now: pgconv.Time(s.now()), RunID: runID, LeaseSecs: rejectFanOutLeaseBase.Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, false, err
	}
	return row.Token, row.Owed, true, nil
}

// deleteRejectFanOut removes the marker in its own transaction, fenced on the lease token. It
// reports whether this runner's DELETE affected the row.
func (s *Service) deleteRejectFanOut(ctx context.Context, runID uuid.UUID, token int32) (bool, error) {
	tx, err := s.rejectFanOutDeleteBeginner().Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	n, err := store.New(tx).DeleteRejectFanOut(ctx, store.DeleteRejectFanOutParams{RunID: runID, Token: token})
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return n > 0, nil
}

// runRejectFanOut replays the terminal fan-out of a committed server-side reject from its marker,
// including the checkpoint settle (the request-path form). It reports true when the effects ran to
// completion and this runner's fenced DELETE removed the marker.
//
// Order: lease (own transaction, committed before any effect), reload the run, then the effects;
// the marker is kept (its backoff applies) when any effect failed or may not have landed, and is
// deleted fenced on the lease token otherwise. A marker whose run no longer shows the committed
// reject (a worker-consumed reject ends failed/plan_rejected too, but only RejectRunServerSide
// writes a marker) owes nothing and is deleted without effects. With no transaction beginner it
// does nothing.
//
// The failed broadcast and the notify kick are AT MOST ONCE: ClaimRejectFanOutBroadcast stamps the
// marker before PublishState and notify run, fenced on the lease token, so neither repeats on a
// retry or a takeover. The owner accepted the residual: a crash, or a deadline that cuts the stamp
// statement after the server received it, can leave the stamp set with nothing published. That
// suppresses only the live event (the event-only Slack thread reply and DM); the Slack card, the
// run page and the Runs list recover from the database state. The stamp is attempted only while at
// least rejectFanOutBroadcastFloor of the item's time remains.
func (s *Service) runRejectFanOut(ctx context.Context, runID uuid.UUID) (bool, error) {
	return s.runRejectFanOutWith(ctx, runID, true)
}

// runRejectFanOutWith is runRejectFanOut with the checkpoint settle optional: the sweep pass skips
// it. retainOrDeleteCheckpoint's bookkeeping detaches from the item context with a bound of its
// own, and the durable handoff does not need it: trigger 00266 writes the retention record inside
// the reject's own statement, and ReconcileCheckpointRetentions settles it.
func (s *Service) runRejectFanOutWith(ctx context.Context, runID uuid.UUID, withCheckpoint bool) (bool, error) {
	if s.txBeginner == nil {
		return false, nil
	}
	token, owed, ok, err := s.leaseRejectFanOut(ctx, runID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if !owed {
		_, err := s.deleteRejectFanOut(ctx, runID, token)
		return false, err
	}
	if s.rejectFanOutAfterLeaseHook != nil {
		s.rejectFanOutAfterLeaseHook(ctx, runID)
	}
	run, err := s.q.GetRunByID(ctx, runID)
	if err != nil {
		return false, err // keep the marker: the run could not be read
	}

	retry := false
	// 1. Scope settle (idempotent).
	if run.ScopeCeiling.Valid {
		switch {
		case ctx.Err() != nil:
			retry = true
		default:
			if _, serr := s.q.SettleScopeInputDisposition(ctx, store.SettleScopeInputDispositionParams{
				RunID: runID, Disposition: pgconv.TextOrNull("declined"),
			}); serr != nil {
				slog.Warn("settle scope input disposition (server-side reject)", "run", runID, "error", serr)
				retry = true
			}
		}
	}
	// 2. Broadcast and notify kick: record, then publish, bound to the single winning stamp.
	switch {
	case ctx.Err() != nil:
		retry = true
	case rejectFanOutBelowFloor(ctx):
		retry = true
	default:
		n, cerr := s.q.ClaimRejectFanOutBroadcast(ctx, store.ClaimRejectFanOutBroadcastParams{
			Now: pgconv.Time(s.now()), RunID: runID, Token: token,
		})
		switch {
		case cerr != nil:
			slog.Warn("reject fan-out: claim broadcast", "run", runID, "error", cerr)
			retry = true
		case n > 0:
			if s.bcast != nil {
				s.bcast.PublishState(runID, "failed")
			}
			s.notify(runID, "failed") // origin restore kick; the durable path is the move_pending_since marker
		}
	}
	// 3. Judge enqueue (serialized against overlapping runners).
	if ctx.Err() != nil {
		retry = true
	} else if s.enqueueJudgeOutcome(ctx, run, judgeOpts{replay: true}) == judgeRetry {
		retry = true
	}
	// 4. Checkpoint settle (request path only; re-entrant).
	if withCheckpoint {
		s.retainOrDeleteCheckpoint(ctx, runID, run.Kind, run.IssueIid)
	}
	if retry {
		return false, nil
	}
	return s.deleteRejectFanOut(ctx, runID, token)
}

// rejectFanOutBelowFloor reports that ctx has a deadline with less than rejectFanOutBroadcastFloor left.
func rejectFanOutBelowFloor(ctx context.Context) bool {
	dl, ok := ctx.Deadline()
	return ok && time.Until(dl) < rejectFanOutBroadcastFloor
}

// replayDueRejectFanOuts is the sweep's backstop for every reject path (web, CLI, Slack): it
// replays the markers whose writer did not finish. It is log-and-continue (no error fails the
// sweep) and returns the number of fan-outs it completed.
//
// rejectFanOutPassBudget is a hard deadline for the WHOLE pass: the context is created before the
// list read, so a stalled read ends at the deadline, and each started item runs under the earlier
// of that deadline and rejectFanOutOpTimeout. Before each lease the pass stops when less than
// rejectFanOutMinItemTime remains, leaving the rest unleased (attempts and leased_at untouched) so
// they stay due. The deadline uses wall time, so a test clock cannot disable it.
func (s *Service) replayDueRejectFanOuts(ctx context.Context) int64 {
	if s.txBeginner == nil {
		return 0
	}
	deadline := time.Now().Add(s.rejectFanOutPassBudget)
	passCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	ids, err := s.q.ListDueRejectFanOuts(passCtx, store.ListDueRejectFanOutsParams{
		Now: pgconv.Time(s.now()), IdleSecs: rejectFanOutIdle.Seconds(), LeaseSecs: rejectFanOutLeaseBase.Seconds(),
	})
	if err != nil {
		slog.Error("sweeper: list due reject fan-outs failed", "error", err)
		return 0
	}
	var replayed int64
	for _, id := range ids {
		if passCtx.Err() != nil || time.Until(deadline) < rejectFanOutMinItemTime {
			break
		}
		itemCtx, itemCancel := context.WithTimeout(passCtx, s.rejectFanOutOpTimeout)
		done, ferr := s.runRejectFanOutWith(itemCtx, id, false)
		itemCancel()
		if ferr != nil {
			slog.Warn("sweeper: reject fan-out replay failed", "run", id, "error", ferr)
			continue
		}
		if done {
			replayed++
		}
	}
	return replayed
}
