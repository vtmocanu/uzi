package workersvc

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Sweeper side of the server-side reject fan-out replay (#4868): ReplayRejectFanOutsPass drives the
// markers the inline fan-out and the Slack reconciler did not finish. The tunables are package
// variables so a test can shrink them; production never changes them.
var (
	// rejectReplayPassBudget bounds one pass: the pass returns by then whatever its body is doing.
	rejectReplayPassBudget = 10 * time.Second
	// rejectReplayItemTimeout bounds one marker's attempt (further capped by the pass deadline) and
	// the detached Slack-triggered replay.
	rejectReplayItemTimeout = 8 * time.Second
	// rejectReplayBatch is the most markers one pass lists, oldest next_attempt_at first.
	rejectReplayBatch int32 = 50
	// rejectReplayWarnAge is the age past which a still-pending marker logs a warning per attempt.
	rejectReplayWarnAge = 24 * time.Hour
)

// ReplayRejectFanOutsPass replays the terminal fan-out of every due server-side reject marker
// (due-only, no inline notify) and returns how many markers it finished. It is an independent
// sweeper.Pass, so it must never hold the sweep tick: the body (list, then one attempt per marker)
// runs on its own goroutine under a deadline computed before dispatch, and the pass returns when
// the body ends or that deadline passes, whichever is first. The list read and every attempt use
// that deadline, no attempt starts after it, and each attempt is further capped at
// rejectReplayItemTimeout. A body still running at the deadline (a call that ignores its context)
// keeps rejectReplayRunning set, so later ticks return (0, nil) until it ends instead of piling up
// goroutines. A marker the pass did not reach stays due and is listed first-by-age next tick; the
// list order is next_attempt_at, and every attempt pushes the marker's next_attempt_at out, so a
// stalled marker rotates behind healthy ones.
//
// The list error is returned only when the body completed before the deadline; a late one is logged.
func (s *Service) ReplayRejectFanOutsPass(ctx context.Context) (int64, error) {
	if !s.rejectReplayRunning.CompareAndSwap(false, true) {
		return 0, nil
	}
	deadline := time.Now().Add(rejectReplayPassBudget)
	passCtx, cancel := context.WithDeadline(ctx, deadline)
	var finished atomic.Int64
	done := make(chan error, 1)
	go func() {
		if s.rejectReplayPassGoStartHook != nil {
			s.rejectReplayPassGoStartHook()
		}
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("reject fan-out replay pass panicked", "panic", r)
					err = fmt.Errorf("reject fan-out replay pass panicked: %v", r)
				}
			}()
			err = s.replayDueRejectFanOuts(passCtx, deadline, &finished)
		}()
		// Clear the flag before the result is sent, so a caller that returns on the result and
		// calls again never finds the previous pass still marked running.
		cancel()
		s.rejectReplayRunning.Store(false)
		if s.rejectReplayBeforeReportHook != nil {
			s.rejectReplayBeforeReportHook()
		}
		done <- err
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case err := <-done:
		return finished.Load(), err
	case <-timer.C:
		slog.Warn("reject fan-out replay pass reached its deadline", "finished", finished.Load())
	case <-ctx.Done():
	}
	return finished.Load(), nil
}

// replayDueRejectFanOuts is the pass body: list the due markers and attempt each one in order.
func (s *Service) replayDueRejectFanOuts(ctx context.Context, deadline time.Time, finished *atomic.Int64) error {
	rows, err := s.q.ListDueServerSideRejectFanOuts(ctx, rejectReplayBatch)
	if err != nil {
		if ctx.Err() != nil {
			// The budget ran out under the read: not a failure, the next tick lists again.
			slog.Warn("reject fan-out replay: list ran out of budget", "error", err)
			return nil
		}
		return fmt.Errorf("list due reject fan-outs: %w", err)
	}
	for _, row := range rows {
		if row.CreatedAt.Valid && time.Since(row.CreatedAt.Time) > rejectReplayWarnAge {
			slog.Warn("server-side reject fan-out still pending", "run", row.RunID, "attempts", row.Attempts)
		}
		// Checked after the warning so the log call can never push a start past the deadline.
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return nil // out of budget: the rest stay due for the next tick
		}
		ictx, cancel := context.WithTimeout(ctx, rejectReplayItemTimeout)
		res := s.replayRejectFanOutForce(ictx, row.RunID, false, false)
		cancel()
		if res.finished {
			finished.Add(1)
		}
	}
	return nil
}

// startRejectReplay runs a forced, notify-free replay of runID's reject fan-out on a tracked
// goroutine detached from ctx's cancellation. The Slack reconciler calls it after it learned that a
// reject's COMMIT may have landed: a reject that never committed has no marker, so the attempt is a
// no-op. The item deadline is fixed here, before the goroutine starts.
func (s *Service) startRejectReplay(ctx context.Context, runID uuid.UUID) {
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rejectReplayItemTimeout)
	s.rejectReplayWG.Add(1)
	go func() {
		defer s.rejectReplayWG.Done()
		defer cancel()
		if s.rejectReplayGoStartHook != nil {
			s.rejectReplayGoStartHook()
		}
		defer func() {
			if r := recover(); r != nil {
				slog.Error("reject fan-out replay panicked", "run", runID, "panic", r)
			}
		}()
		s.replayRejectFanOutForce(ictx, runID, false, true)
	}()
}
