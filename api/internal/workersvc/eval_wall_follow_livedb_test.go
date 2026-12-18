package workersvc

import (
	"slices"
	"testing"
	"time"
)

// eval_wall_follow_livedb_test.go proves, in real time and per path, that a server decision about an eval trial's
// wall follows the deadline the owner's extend moved, not the one the first claim stamped (issue #5142). Each case
// is its own trial on a short wall (wallShortSeconds); the owner's extend adds six seconds through the shared
// extend SQL (extendEvalWall), so D0 (the first stamp) and D1 (the moved deadline) are six seconds apart. A path
// is run between D0 and D1, where the moved deadline must keep the trial alive, and then after D1, where the wall
// is exceeded. The server clock is the database's: every wait is a pg_sleep_until and every action is asserted to
// have run inside its window (inWindow). Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run
// via ./e2e/run-store-it.sh.

const wallExtendSeconds = 6

// extendedDeadline is D1, the first stamp D0 plus the owner's extension. A deadline that did not move is reported
// without ending the test, so a build that drops the move still reaches (and fails) each path's own outcome
// assertions rather than stopping in the setup.
func extendedDeadline(t *testing.T, observed, d0 time.Time) time.Time {
	t.Helper()
	d1 := d0.Add(wallExtendSeconds * time.Second)
	if !observed.Equal(d1) {
		t.Errorf("deadline after the extend = %v, want D0 %v plus %ds = %v", observed, d0, wallExtendSeconds, d1)
	}
	return d1
}

// claimExtended claims the trial once the subtest runs in parallel and extends it, returning D1. Both must land
// before D0, or the extend moves nothing and the case is void.
func claimExtended(t *testing.T, f *wallFix) time.Time {
	t.Helper()
	f.claim(t)
	return extendedDeadline(t, f.extend(t, wallExtendSeconds, "ext-1"), f.d0)
}

// ageHeartbeat leaves the fixture worker's last heartbeat a day old, far outside the sweep's wallStale window: a
// worker that stopped beating after its claim. Call it before a sweep starts, because sweepEvalTrial locks the
// worker row (GetWorkerForUpdate) ahead of the eval lock it may then wait on.
func ageHeartbeat(t *testing.T, f *wallFix) {
	t.Helper()
	f.env.exec(`UPDATE workers SET last_heartbeat_at = clock_timestamp() - interval '1 day' WHERE id = $1`, f.workerID)
}

func TestEvalWallExtendedDeadlineFollowedLiveDB(t *testing.T) {
	old := finishRunClaimRetryDelay
	finishRunClaimRetryDelay = time.Millisecond
	t.Cleanup(func() { finishRunClaimRetryDelay = old })
	open := time.Time{}

	t.Run("running report", func(t *testing.T) {
		f := admitWallFix(t, wallShortSeconds)
		t.Parallel()
		d1 := claimExtended(t, f)
		waitUntil(t, f.env, f.d0)
		inWindow(t, f.env, "running report between D0 and D1", f.d0, d1, func() {
			if _, applied, err := f.report(t, 1, StateRequest{State: "running"}); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		f.wantUnsettled(t)
		if got := evalTrialDeadline(t, f.env, f.runID()); !got.Equal(d1) {
			t.Fatalf("deadline = %v, want the extended %v", got, d1)
		}
		waitUntil(t, f.env, d1)
		inWindow(t, f.env, "running report after D1", d1, open, func() {
			if _, applied, err := f.report(t, 1, StateRequest{State: "running"}); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		f.wantSettled(t, "failed", evalWallExceeded)
	})

	t.Run("register between D0 and D1", func(t *testing.T) {
		f := admitWallFix(t, wallShortSeconds)
		t.Parallel()
		d1 := claimExtended(t, f)
		waitUntil(t, f.env, f.d0)
		inWindow(t, f.env, "register between D0 and D1", f.d0, d1, func() { f.register(t) })
		// Not the wall: the worker's process went away while the trial was inside its extended time.
		f.wantSettled(t, "infra_failure", evalWorkerLost)
	})

	t.Run("register after D1", func(t *testing.T) {
		f := admitWallFix(t, wallShortSeconds)
		t.Parallel()
		d1 := claimExtended(t, f)
		waitUntil(t, f.env, d1)
		inWindow(t, f.env, "register after D1", d1, open, func() { f.register(t) })
		f.wantSettled(t, "failed", evalWallExceeded)
	})

	t.Run("sweep of an active claim", func(t *testing.T) {
		f := admitWallFix(t, wallShortSeconds)
		t.Parallel()
		d1 := claimExtended(t, f)
		candidate := evalSweepCandidate{runID: f.runID(), workerID: f.workerID}
		waitUntil(t, f.env, f.d0)
		inWindow(t, f.env, "sweep between D0 and D1", f.d0, d1, func() {
			candidates, err := f.svc.evalSweepCandidates(f.env.ctx, wallStale)
			if err != nil || slices.Contains(candidates, candidate) {
				t.Fatalf("selection between D0 and D1 holds the trial = %t (%v), want it left alone", slices.Contains(candidates, candidate), err)
			}
			if run, applied := f.sweep(t); applied || run.Status != "claimed" {
				t.Fatalf("sweep between D0 and D1 = %s applied=%t, want a no-op on the claimed run", run.Status, applied)
			}
		})
		f.wantUnsettled(t)
		waitUntil(t, f.env, d1)
		inWindow(t, f.env, "sweep after D1", d1, open, func() {
			candidates, err := f.svc.evalSweepCandidates(f.env.ctx, wallStale)
			if err != nil || !slices.Contains(candidates, candidate) {
				t.Fatalf("selection after D1 holds the trial = %t (%v), want it", slices.Contains(candidates, candidate), err)
			}
			if run, applied := f.sweep(t); !applied || run.Status != "failed" {
				t.Fatalf("sweep after D1 = %s applied=%t, want a settled run", run.Status, applied)
			}
		})
		f.wantSettled(t, "failed", evalWallExceeded)
	})

	// The stale-heartbeat twin of the case above: the extended wall keeps the trial from the wall, but a worker that
	// stopped beating is still lost. The selection holds it on the heartbeat alone (D1 is ahead) and the sweep
	// between D0 and D1 settles worker_lost, never wall_exceeded.
	t.Run("sweep of an active claim with a stale heartbeat", func(t *testing.T) {
		f := admitWallFix(t, wallShortSeconds)
		t.Parallel()
		d1 := claimExtended(t, f)
		ageHeartbeat(t, f)
		candidate := evalSweepCandidate{runID: f.runID(), workerID: f.workerID}
		waitUntil(t, f.env, f.d0)
		inWindow(t, f.env, "sweep between D0 and D1", f.d0, d1, func() {
			candidates, err := f.svc.evalSweepCandidates(f.env.ctx, wallStale)
			if err != nil || !slices.Contains(candidates, candidate) {
				t.Fatalf("selection between D0 and D1 holds the stale trial = %t (%v), want it", slices.Contains(candidates, candidate), err)
			}
			if run, applied := f.sweep(t); !applied || run.Status != "failed" {
				t.Fatalf("sweep between D0 and D1 = %s applied=%t, want a settled run", run.Status, applied)
			}
		})
		f.wantSettled(t, "infra_failure", evalWorkerLost)
	})

	// The selection read the first stamp (the extend had not committed), the sweep then waited behind the extend's
	// eval lock, and the extend committed after D0 had passed: the locked re-read must see D1.
	t.Run("sweep locked recheck", func(t *testing.T) {
		f := admitWallFix(t, wallShortSeconds)
		t.Parallel()
		f.claim(t)
		d1 := f.d0.Add(wallExtendSeconds * time.Second)
		if before := dbClock(t, f.env); !before.Before(f.d0) {
			t.Fatalf("the extend would begin at %v, past D0 %v: the case is void", before, f.d0)
		}
		x := beginEvalWallExtend(t, f.env, f.trial.EvalID, f.userID, wallExtendSeconds, "ext-held")
		if len(x.Moved) != 1 {
			t.Errorf("held extend moved %+v, want the one trial", x.Moved)
		}
		waitUntil(t, f.env, f.d0)
		candidate := evalSweepCandidate{runID: f.runID(), workerID: f.workerID}
		candidates, err := f.svc.evalSweepCandidates(f.env.ctx, wallStale)
		if err != nil || !slices.Contains(candidates, candidate) {
			t.Fatalf("selection past D0 with the extend uncommitted holds the trial = %t (%v), want it", slices.Contains(candidates, candidate), err)
		}
		type outcome struct {
			applied bool
			err     error
		}
		done := make(chan outcome, 1)
		go func() {
			_, applied, err := f.svc.sweepEvalTrial(f.env.ctx, candidate, wallStale)
			done <- outcome{applied, err}
		}()
		select {
		case got := <-done:
			t.Fatalf("sweep returned %+v while the extend still held the eval lock", got)
		case <-time.After(300 * time.Millisecond):
		}
		inWindow(t, f.env, "sweep after the held extend committed", f.d0, d1, func() {
			x.commit()
			select {
			case got := <-done:
				if got.err != nil || got.applied {
					t.Fatalf("sweep after the extend committed applied=%t err=%v, want a no-op", got.applied, got.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("sweep did not complete after the extend committed")
			}
		})
		f.wantUnsettled(t)
		if got := evalTrialDeadline(t, f.env, f.runID()); !got.Equal(d1) {
			t.Fatalf("deadline = %v, want the extended %v", got, d1)
		}
		waitUntil(t, f.env, d1)
		if run, applied := f.sweep(t); !applied || run.Status != "failed" {
			t.Fatalf("sweep after D1 = %s applied=%t, want a settled run", run.Status, applied)
		}
		f.wantSettled(t, "failed", evalWallExceeded)
	})

	// The same held extend with a worker that stopped beating: the sweep waits behind the extend's eval lock, and
	// the locked re-read sees D1, so it settles worker_lost (not wall_exceeded, which the stale D0 would read).
	// The heartbeat is aged before the void check, so that check is the last step ahead of the extend.
	t.Run("sweep locked recheck with a stale heartbeat", func(t *testing.T) {
		f := admitWallFix(t, wallShortSeconds)
		t.Parallel()
		f.claim(t)
		d1 := f.d0.Add(wallExtendSeconds * time.Second)
		ageHeartbeat(t, f)
		if before := dbClock(t, f.env); !before.Before(f.d0) {
			t.Fatalf("the extend would begin at %v, past D0 %v: the case is void", before, f.d0)
		}
		x := beginEvalWallExtend(t, f.env, f.trial.EvalID, f.userID, wallExtendSeconds, "ext-held")
		if len(x.Moved) != 1 {
			t.Errorf("held extend moved %+v, want the one trial", x.Moved)
		}
		waitUntil(t, f.env, f.d0)
		candidate := evalSweepCandidate{runID: f.runID(), workerID: f.workerID}
		candidates, err := f.svc.evalSweepCandidates(f.env.ctx, wallStale)
		if err != nil || !slices.Contains(candidates, candidate) {
			t.Fatalf("selection past D0 with the extend uncommitted holds the trial = %t (%v), want it", slices.Contains(candidates, candidate), err)
		}
		type outcome struct {
			applied bool
			err     error
		}
		done := make(chan outcome, 1)
		go func() {
			_, applied, err := f.svc.sweepEvalTrial(f.env.ctx, candidate, wallStale)
			done <- outcome{applied, err}
		}()
		select {
		case got := <-done:
			t.Fatalf("sweep returned %+v while the extend still held the eval lock", got)
		case <-time.After(300 * time.Millisecond):
		}
		inWindow(t, f.env, "sweep after the held extend committed", f.d0, d1, func() {
			x.commit()
			select {
			case got := <-done:
				if got.err != nil || !got.applied {
					t.Fatalf("sweep after the extend committed applied=%t err=%v, want the stale worker settled", got.applied, got.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("sweep did not complete after the extend committed")
			}
		})
		f.wantSettled(t, "infra_failure", evalWorkerLost)
		if got := evalTrialDeadline(t, f.env, f.runID()); !got.Equal(d1) {
			t.Fatalf("deadline = %v, want the extended %v", got, d1)
		}
	})

	t.Run("worker wall report stopped at D0", func(t *testing.T) {
		f := admitWallFix(t, wallShortSeconds)
		t.Parallel()
		d1 := claimExtended(t, f)
		waitUntil(t, f.env, f.d0)
		inWindow(t, f.env, "wall report between D0 and D1", f.d0, d1, func() {
			if _, applied, err := f.report(t, 1, wallReport(&f.d0)); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		// The worker never armed the extension, so the owner's extend is what failed, not the trial's time.
		f.wantSettled(t, "infra_failure", evalWallExtensionUnapplied)
	})

	t.Run("claim between D0 and D1", func(t *testing.T) {
		f := newOpEvalClaim(t)
		f.env.exec(`UPDATE evals SET trial_wall_seconds = $2 WHERE id = $1`, f.trial.EvalID, wallShortSeconds)
		t.Parallel()
		d0 := f.releaseUndelivered(t)
		d1 := extendedDeadline(t, f.extend(t, wallExtendSeconds, "ext-1"), d0)
		waitUntil(t, f.env, d0)
		inWindow(t, f.env, "reclaim between D0 and D1", d0, d1, func() {
			payload, err := f.claim(t)
			f.wantDelivered(t, payload, err)
			if payload.ClaimGeneration != 2 || !payload.EvalTrial.WallDeadlineAt.Equal(d1) {
				t.Fatalf("reclaim = generation %d deadline %v, want generation 2 at the extended %v", payload.ClaimGeneration, payload.EvalTrial.WallDeadlineAt, d1)
			}
		})
	})

	t.Run("claim after D1", func(t *testing.T) {
		f := newOpEvalClaim(t)
		f.env.exec(`UPDATE evals SET trial_wall_seconds = $2 WHERE id = $1`, f.trial.EvalID, wallShortSeconds)
		t.Parallel()
		d0 := f.releaseUndelivered(t)
		d1 := extendedDeadline(t, f.extend(t, wallExtendSeconds, "ext-1"), d0)
		waitUntil(t, f.env, d1)
		inWindow(t, f.env, "reclaim after D1", d1, open, func() {
			if payload, err := f.claim(t); err != nil || payload != nil {
				t.Fatalf("reclaim after D1 = (delivered=%t, %v), want a refusal with no delivery", payload != nil, err)
			}
		})
		if len(f.settled) != 1 || f.settled[0] != (evalSettlement{status: "failed", reason: evalWallExceeded}) {
			t.Fatalf("settlements = %+v, want exactly failed / wall_exceeded", f.settled)
		}
		if run := mustRun(t, f.env, f.runID()); run.Status != "failed" {
			t.Fatalf("run = %s, want failed", run.Status)
		}
	})

	t.Run("sweep of an undelivered release", func(t *testing.T) {
		f := newOpEvalClaim(t)
		f.env.exec(`UPDATE evals SET trial_wall_seconds = $2 WHERE id = $1`, f.trial.EvalID, wallShortSeconds)
		t.Parallel()
		d0 := f.releaseUndelivered(t)
		d1 := extendedDeadline(t, f.extend(t, wallExtendSeconds, "ext-1"), d0)
		candidate := evalSweepCandidate{runID: f.runID(), workerID: f.workerID}
		sweep := func() (applied bool) {
			t.Helper()
			run, applied, err := f.svc.sweepEvalTrial(f.env.ctx, candidate, wallStale)
			if err != nil {
				t.Fatalf("sweepEvalTrial: %v", err)
			}
			if applied && run.Status != "failed" {
				t.Fatalf("sweep settled the run as %s, want failed", run.Status)
			}
			return applied
		}
		waitUntil(t, f.env, d0)
		inWindow(t, f.env, "sweep between D0 and D1", d0, d1, func() {
			candidates, err := f.svc.evalSweepCandidates(f.env.ctx, wallStale)
			if err != nil || slices.Contains(candidates, candidate) {
				t.Fatalf("selection between D0 and D1 holds the release = %t (%v), want it left alone", slices.Contains(candidates, candidate), err)
			}
			if sweep() {
				t.Fatal("sweep between D0 and D1 settled the undelivered release")
			}
		})
		if len(f.settled) != 0 {
			t.Fatalf("settlements = %+v, want none", f.settled)
		}
		waitUntil(t, f.env, d1)
		inWindow(t, f.env, "sweep after D1", d1, open, func() {
			candidates, err := f.svc.evalSweepCandidates(f.env.ctx, wallStale)
			if err != nil || !slices.Contains(candidates, candidate) {
				t.Fatalf("selection after D1 holds the release = %t (%v), want it", slices.Contains(candidates, candidate), err)
			}
			if !sweep() {
				t.Fatal("sweep after D1 left the undelivered release")
			}
		})
		if len(f.settled) != 1 || f.settled[0] != (evalSettlement{status: "failed", reason: evalWallExceeded}) {
			t.Fatalf("settlements = %+v, want exactly failed / wall_exceeded", f.settled)
		}
	})
}
