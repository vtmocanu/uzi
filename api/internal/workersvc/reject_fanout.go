package workersvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Server-side plan reject fan-out replay (#4868).
//
// RejectRunServerSide commits the run to failed and, in the same statement, inserts a
// server_side_reject_fanouts marker. The terminal fan-out (state broadcast, notify, judge
// enqueue, scope-audit settle, checkpoint retention) used to run only when the reject call
// returned without error, so a COMMIT whose reply was lost left a failed run with no judge, no
// broadcast and a pending scope row. replayRejectFanOut is that fan-out made idempotent: the
// marker survives until the broadcast was claimed and the judge decision is definitive, and
// every step either is a one-time claim or tolerates a repeat.

// rejectReplayResult reports what one replay attempt did, for tests and logging.
type rejectReplayResult struct {
	// started: StartRejectFanOutAttempt returned a marker (false when it was finished or not due).
	started bool
	// claimedNow: this attempt won the one-time broadcast claim.
	claimedNow bool
	// published: the state broadcast was sent by this attempt.
	published bool
	// judge is the judge decision of this attempt (zero value unless started).
	judge judgeOutcome
	// finished: the marker was deleted by this attempt.
	finished bool
	// err is the last error worth logging; the attempt itself never fails the caller.
	err error
}

// replayRejectFanOut runs the terminal fan-out of a committed server-side reject: it is the
// post-commit step of the inline reject (inline true: the notify also fires, as the lifecycle
// callback did before) and of the replay sweep. A repeat is harmless.
func (s *Service) replayRejectFanOut(ctx context.Context, runID uuid.UUID, inline bool) rejectReplayResult {
	return s.replayRejectFanOutForce(ctx, runID, inline, false)
}

// replayRejectFanOutForce is replayRejectFanOut with force, which bypasses the marker's due
// check (a caller that just learned the reject committed, like the Slack reconciler).
//
// Steps: (1) inline notify; (2) StartRejectFanOutAttempt bumps attempts and pushes
// next_attempt_at out; (3) when the broadcast is unclaimed, claim it in a READ COMMITTED
// transaction that first takes a key-share lock on the run row, so it waits for an in-flight
// reject transaction, and publish the broadcast only after that COMMIT succeeded; (4) the
// first-judge-only enqueue; (5) checkpoint retention; (6) delete the marker once the broadcast
// is claimed and the judge decision is not transient.
func (s *Service) replayRejectFanOutForce(ctx context.Context, runID uuid.UUID, inline, force bool) rejectReplayResult {
	var res rejectReplayResult
	if inline {
		s.notify(runID, "failed")
	}
	row, err := s.q.StartRejectFanOutAttempt(ctx, store.StartRejectFanOutAttemptParams{RunID: runID, Force: inline || force})
	if errors.Is(err, pgx.ErrNoRows) {
		return res // already finished, or not due yet
	}
	if err != nil {
		slog.Warn("reject fan-out: start attempt", "run", runID, "error", err)
		res.err = err
		return res
	}
	res.started = true
	if s.rejectReplayAfterCheckHook != nil {
		s.rejectReplayAfterCheckHook(ctx, runID)
	}
	claimed := row.BroadcastClaimedAt.Valid
	if !claimed {
		claim := s.claimRejectFanOut
		if s.claimRejectFanOutFn != nil {
			claim = s.claimRejectFanOutFn
		}
		n, err := claim(ctx, runID)
		switch {
		case err != nil:
			// Nothing is published on an uncertain claim: a later attempt claims or finds it claimed.
			slog.Warn("reject fan-out: claim broadcast", "run", runID, "error", err)
			res.err = err
		case n == 1:
			res.claimedNow = true
			claimed = true
			if s.bcast != nil {
				s.bcast.PublishState(runID, "failed")
				res.published = true
			}
		default:
			// Another attempt claimed it between our start and claim; it publishes.
			claimed = true
		}
	}

	run, err := s.q.GetRunByID(ctx, runID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		res.judge = judgeDefinitiveNoop
	case err != nil:
		slog.Warn("reject fan-out: reload run", "run", runID, "error", err)
		res.err = err
		res.judge = judgeTransient
	default:
		res.judge = s.judgeEnqueueOutcome(ctx, run, true)
		// Retention settles a checkpoint the terminal write left behind; it is idempotent and
		// best-effort, and shares this attempt's deadline.
		s.retainOrDeleteCheckpoint(withRetentionDeadline(ctx), runID, run.Kind, run.IssueIid)
	}

	if claimed && res.judge != judgeTransient {
		finish := s.q.FinishRejectFanOut
		if s.finishRejectFanOutFn != nil {
			finish = s.finishRejectFanOutFn
		}
		if n, err := finish(ctx, runID); err != nil {
			slog.Warn("reject fan-out: finish marker", "run", runID, "error", err)
			res.err = err
		} else {
			// Only a delete this call performed counts: a racing replay may have finished it.
			res.finished = n == 1
		}
	}
	return res
}

// claimRejectFanOut is the production broadcast claim: one READ COMMITTED transaction on the
// outer pool that takes a key-share lock on the run row (waiting out an uncommitted reject),
// then claims the marker's broadcast and settles the scope audit row in one statement. It
// returns the claimed count only when COMMIT succeeded; a failed COMMIT is an error whatever the
// statement returned, so the caller never publishes on an uncertain claim.
func (s *Service) claimRejectFanOut(ctx context.Context, runID uuid.UUID) (int64, error) {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return 0, errors.New("reject fan-out claim requires transaction support")
	}
	opener := &Service{txBeginner: beginner}
	tx, err := opener.beginReadCommitted(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	if _, err := q.LockRunForRejectClaim(ctx, runID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil // the run is gone; the marker cascaded away with it
		}
		return 0, err
	}
	n, err := q.ClaimRejectFanOutBroadcast(ctx, runID)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit reject fan-out claim: %w", err)
	}
	return n, nil
}
