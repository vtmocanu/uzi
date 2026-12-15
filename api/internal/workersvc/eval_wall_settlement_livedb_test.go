package workersvc

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/capability"
)

// eval_wall_settlement_livedb_test.go is issue #5142's settlement split against a real Postgres: a worker's wall
// report is classified by the deadline it stopped at (eval_wall_stopped_at) and the delivery rows of its claim
// generation, and a wall the server observes (register, sweep, a non-wall report on an expired trial) turns into
// wall_extension_unapplied only for a refused acknowledgement. Every extension is written by the D2-contract
// helper (extendEvalWall) and every acknowledgement by AckEvalWall. Skipped unless UZI_TEST_DATABASE_URL points
// at a throwaway Postgres; run via ./e2e/run-store-it.sh.

const (
	wallFailed  = "failed"
	wallInfra   = "infra_failure"
	unappliedRE = evalWallExtensionUnapplied
)

// earlyWall is a claimed trial on the default two-hour wall, so every report in a case arrives long before any of
// its deadlines. d[0] is the first stamp, d[i] the deadline after the i-th hour-long owner extension.
type earlyWall struct {
	*wallFix
	d []time.Time
}

func newEarlyWall(t *testing.T) *earlyWall {
	t.Helper()
	f := admitWallFix(t, 0)
	f.claim(t)
	return &earlyWall{wallFix: f, d: []time.Time{f.d0}}
}

// extend appends one hour; its delivery stays pending until the worker acknowledges it.
func (e *earlyWall) extend(t *testing.T) {
	t.Helper()
	e.d = append(e.d, e.wallFix.extend(t, 3600, fmt.Sprintf("ext-%d", len(e.d))))
}

// arm is the worker acknowledging the current deadline: every pending row up to it becomes applied.
func (e *earlyWall) arm(t *testing.T) {
	t.Helper()
	e.ack(t, 1, e.d[len(e.d)-1], nil)
}

// refuse is the worker keeping the previous deadline and declining the current one: that row becomes failed.
func (e *earlyWall) refuse(t *testing.T) {
	t.Helper()
	n := len(e.d)
	e.ack(t, 1, e.d[n-2], &e.d[n-1])
}

func TestEvalWallStoppedAtClassificationLiveDB(t *testing.T) {
	at := func(i int, shift time.Duration) func(e *earlyWall) StateRequest {
		return func(e *earlyWall) StateRequest {
			d := e.d[i].Add(shift)
			return wallReport(&d)
		}
	}
	for _, tc := range []struct {
		name           string
		setup          func(t *testing.T, e *earlyWall)
		req            func(e *earlyWall) StateRequest
		status, reason string
	}{
		{name: "equal to the current deadline, row pending",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t) }, req: at(1, 0), status: wallFailed, reason: evalWallExceeded},
		{name: "equal to the current deadline, every row applied",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.arm(t) }, req: at(1, 0), status: wallFailed, reason: evalWallExceeded},
		{name: "equal to the current deadline, row refused",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.refuse(t) }, req: at(1, 0), status: wallFailed, reason: evalWallExceeded},
		{name: "equal to the first stamp, unextended",
			setup: func(*testing.T, *earlyWall) {}, req: at(0, 0), status: wallFailed, reason: evalWallExceeded},
		{name: "the current instant spelled with extra digits",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t) },
			req: func(e *earlyWall) StateRequest {
				req := wallReport(nil)
				req.EvalWallStoppedAt = ptr(e.d[1].UTC().Format("2006-01-02T15:04:05.000000000Z07:00"))
				return req
			}, status: wallFailed, reason: evalWallExceeded},
		{name: "old deadline, row pending",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t) }, req: at(0, 0), status: wallInfra, reason: unappliedRE},
		{name: "old deadline, row refused",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.refuse(t) }, req: at(0, 0), status: wallInfra, reason: unappliedRE},
		{name: "acknowledged deadline, a later row pending",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.arm(t); e.extend(t) }, req: at(1, 0), status: wallInfra, reason: unappliedRE},
		{name: "earlier than an acknowledged deadline",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.arm(t) }, req: at(0, 0), status: wallFailed, reason: evalTrialFailed},
		{name: "earlier than an acknowledged deadline, a later unacknowledged row present",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.arm(t); e.extend(t) }, req: at(0, 0), status: wallFailed, reason: evalTrialFailed},
		{name: "later than the current deadline",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t) }, req: at(1, time.Second), status: wallFailed, reason: evalTrialFailed},
		{name: "later than the first stamp, unextended",
			setup: func(*testing.T, *earlyWall) {}, req: at(0, time.Second), status: wallFailed, reason: evalTrialFailed},
		{name: "earlier than the first stamp, no row targets later",
			setup: func(*testing.T, *earlyWall) {}, req: at(0, -time.Second), status: wallFailed, reason: evalTrialFailed},
		{name: "unparsable",
			setup: func(t *testing.T, e *earlyWall) { e.extend(t) },
			req: func(*earlyWall) StateRequest {
				req := wallReport(nil)
				req.EvalWallStoppedAt = ptr("not a time")
				return req
			}, status: wallFailed, reason: evalTrialFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEarlyWall(t)
			tc.setup(t, e)
			if _, applied, err := e.report(t, 1, tc.req(e)); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
			e.wantSettled(t, tc.status, tc.reason)
		})
	}
}

func TestEvalWallUnstoppedClassificationLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name           string
		setup          func(t *testing.T, e *earlyWall)
		status, reason string
	}{
		{name: "a pending row and no acknowledgement", setup: func(t *testing.T, e *earlyWall) { e.extend(t) }, status: wallInfra, reason: unappliedRE},
		{name: "a refused row", setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.refuse(t) }, status: wallInfra, reason: unappliedRE},
		{name: "one row applied, one pending", setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.arm(t); e.extend(t) }, status: wallInfra, reason: unappliedRE},
		{name: "every row applied", setup: func(t *testing.T, e *earlyWall) { e.extend(t); e.arm(t) }, status: wallFailed, reason: evalWallExceeded},
		{name: "unextended", setup: func(*testing.T, *earlyWall) {}, status: wallFailed, reason: evalWallExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEarlyWall(t)
			tc.setup(t, e)
			if _, applied, err := e.report(t, 1, wallReport(nil)); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
			e.wantSettled(t, tc.status, tc.reason)
		})
	}

	t.Run("first stamped with an extension and no rows", func(t *testing.T) {
		f := admitWallFix(t, 0)
		x := extendEvalWall(t, f.env, f.trial.EvalID, f.userID, 3600, "ext-before-claim")
		if len(x.Moved) != 0 {
			t.Fatalf("moved = %+v, want nothing before the first stamp", x.Moved)
		}
		f.claim(t)
		if rows := evalWallDeliveries(t, f.env, f.trial.ID); len(rows) != 0 {
			t.Fatalf("delivery rows = %+v, want none", rows)
		}
		if _, applied, err := f.report(t, 1, wallReport(nil)); err != nil || !applied {
			t.Fatalf("report applied=%t err=%v", applied, err)
		}
		f.wantSettled(t, wallFailed, evalWallExceeded)
	})
}

// A report that is not a wall report never reads the delivery rows: with a refused row on an unexpired trial it
// settles exactly as before.
func TestEvalWallNonWallReportsIgnoreRowsLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name           string
		req            StateRequest
		status, reason string
	}{
		{name: "runner failure", req: StateRequest{State: "failed", FailureReason: ptr("artifact_capture")}, status: wallFailed, reason: "artifact_capture"},
		{name: "worker shutdown", req: StateRequest{State: "failed", FailureReason: ptr("infra_failure: worker_lost")}, status: wallInfra, reason: evalWorkerLost},
		{name: "question", req: StateRequest{State: "awaiting_input"}, status: wallFailed, reason: evalQuestion},
		{name: "running", req: StateRequest{State: "running"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEarlyWall(t)
			e.extend(t)
			e.refuse(t)
			if _, applied, err := e.report(t, 1, tc.req); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
			if tc.status == "" {
				e.wantUnsettled(t)
				return
			}
			e.wantSettled(t, tc.status, tc.reason)
		})
	}
}

func TestEvalWallStoppedAtShapeLiveDB(t *testing.T) {
	stopped := ptr("2030-01-02T03:04:05Z")
	t.Run("only a failed wall_exceeded eval trial report may carry it", func(t *testing.T) {
		e := newEarlyWall(t)
		for _, tc := range []struct {
			name string
			req  StateRequest
		}{
			{name: "running", req: StateRequest{State: "running"}},
			{name: "awaiting_input", req: StateRequest{State: "awaiting_input"}},
			{name: "completed", req: StateRequest{State: "completed"}},
			{name: "failed with another reason", req: StateRequest{State: "failed", FailureReason: ptr("artifact_capture")}},
			{name: "failed with no reason", req: StateRequest{State: "failed"}},
		} {
			tc.req.EvalWallStoppedAt = stopped
			if _, applied, err := e.report(t, 1, tc.req); !errors.Is(err, ErrInvalidState) || applied {
				t.Fatalf("%s with eval_wall_stopped_at applied=%t err=%v, want ErrInvalidState", tc.name, applied, err)
			}
		}
		e.wantUnsettled(t)
	})

	t.Run("a non-eval run refuses it", func(t *testing.T) {
		f := admitWallFix(t, 0)
		id := f.queuedRun(t, "issue")
		gen := int64(1)
		req := StateRequest{State: "failed", FailureReason: ptr(evalWallExceeded), EvalWallStoppedAt: stopped, ClaimGeneration: &gen}
		if _, applied, err := f.svc.SetState(f.env.ctx, f.worker(t), id, req); !errors.Is(err, ErrInvalidState) || applied {
			t.Fatalf("issue run report with eval_wall_stopped_at applied=%t err=%v, want ErrInvalidState", applied, err)
		}
		if run := mustRun(t, f.env, id); run.Status != "queued" || run.FailureReason.Valid {
			t.Fatalf("issue run = %s reason %v, want untouched queued", run.Status, run.FailureReason)
		}
	})
}

func TestEvalWallReportFencesLiveDB(t *testing.T) {
	t.Run("a stale generation settles nothing", func(t *testing.T) {
		e := newEarlyWall(t)
		e.extend(t)
		stopped := e.d[1]
		if _, applied, err := e.report(t, 2, wallReport(&stopped)); !errors.Is(err, ErrStaleClaim) || applied {
			t.Fatalf("report at generation 2 applied=%t err=%v, want ErrStaleClaim", applied, err)
		}
		e.wantUnsettled(t)
		wantEvalWallDelivery(t, e.env, e.trial.ID, 1, "pending", e.d[1])
	})

	t.Run("the terminal message fence holds before the classification settles", func(t *testing.T) {
		e := newEarlyWall(t)
		e.extend(t)
		req := wallReport(nil)
		req.MessagesThroughSeq = ptr(int64(3))
		if _, applied, err := e.report(t, 1, req); !errors.Is(err, ErrMessagesPending) || applied {
			t.Fatalf("report with undelivered messages applied=%t err=%v, want ErrMessagesPending", applied, err)
		}
		e.wantUnsettled(t)
		wantEvalWallDelivery(t, e.env, e.trial.ID, 1, "pending", e.d[1])
		// The resend without the fence settles: the fence only defers, it never classifies.
		if _, applied, err := e.report(t, 1, wallReport(nil)); err != nil || !applied {
			t.Fatalf("resend applied=%t err=%v", applied, err)
		}
		e.wantSettled(t, wallInfra, unappliedRE)
	})
}

// A reclaim of the trial at generation 2: only the rows of the claim that is live count.
func TestEvalWallReclaimClassificationLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name           string
		capable        bool
		stopped        bool // the report carries eval_wall_stopped_at, at the baseline deadline
		status, reason string
	}{
		// A reclaim that cannot acknowledge fails the pending row in place at generation 1; the live claim
		// at generation 2 owes no acknowledgement, so an early wall report is clock skew, not an unapplied extension.
		{name: "a reclaim without the capability, fieldless report", status: wallFailed, reason: evalWallExceeded},
		{name: "a reclaim without the capability, report at the baseline deadline", stopped: true, status: wallFailed, reason: evalTrialFailed},
		// A capable reclaim carries the pending row to generation 2, which owes it an acknowledgement.
		{name: "a capable reclaim, fieldless report", capable: true, status: wallInfra, reason: unappliedRE},
		{name: "a capable reclaim, report at the baseline deadline", capable: true, stopped: true, status: wallInfra, reason: unappliedRE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReleasedEvalWall(t)
			if tc.capable {
				r.advertise(capability.EvalWallExtendV1)
			}
			payload, err := r.claim(t)
			r.wantDelivered(t, payload, err)
			if payload.ClaimGeneration != 2 || !payload.EvalTrial.WallDeadlineAt.Equal(r.moved) {
				t.Fatalf("reclaim = generation %d deadline %v, want generation 2 at %v", payload.ClaimGeneration, payload.EvalTrial.WallDeadlineAt, r.moved)
			}
			var stopped *time.Time
			if tc.stopped {
				stopped = &r.baseline
			}
			gen := int64(2)
			req := wallReport(stopped)
			req.ClaimGeneration = &gen
			if _, applied, err := r.svc.SetState(r.env.ctx, r.worker(t), r.runID(), req); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
			if len(r.settled) != 1 || r.settled[0] != (evalSettlement{status: tc.status, reason: tc.reason}) {
				t.Fatalf("settlements = %+v, want exactly %s / %s", r.settled, tc.status, tc.reason)
			}
		})
	}
}

// The server observes a wall that has passed on the claim it holds. wall_extension_unapplied needs a refused row
// (only a refused acknowledgement writes one at the active generation); a lost acknowledgement leaves the row
// pending and the wall is exceeded. The scenarios share the waits: each is its own trial on a short wall extended
// by two seconds, and runs in parallel.
func TestEvalWallExpiryClassificationLiveDB(t *testing.T) {
	old := finishRunClaimRetryDelay
	finishRunClaimRetryDelay = time.Millisecond
	t.Cleanup(func() { finishRunClaimRetryDelay = old })

	// afterWall admits a trial on a short wall, claims it once the subtests run in parallel, extends it by
	// two seconds (the worker refuses that extension when refuse is set) and waits for the extended deadline.
	afterWall := func(t *testing.T, refuse bool) (f *wallFix, d0, d1 time.Time) {
		f = admitWallFix(t, wallShortSeconds)
		t.Parallel()
		f.claim(t)
		d0 = f.d0
		d1 = f.extend(t, 2, "ext-1")
		if refuse {
			f.ack(t, 1, d0, &d1)
		}
		waitUntil(t, f.env, d1)
		return f, d0, d1
	}
	wantRow := func(t *testing.T, f *wallFix, state string, d1 time.Time) {
		t.Helper()
		wantEvalWallDelivery(t, f.env, f.trial.ID, 1, state, d1)
	}
	open := time.Time{}

	t.Run("lost acknowledgement, running report on the expired arm", func(t *testing.T) {
		f, _, d1 := afterWall(t, false)
		inWindow(t, f.env, "running report", d1, open, func() {
			if _, applied, err := f.report(t, 1, StateRequest{State: "running"}); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		wantRow(t, f, "pending", d1)
		f.wantSettled(t, wallFailed, evalWallExceeded)
	})
	t.Run("lost acknowledgement, register", func(t *testing.T) {
		f, _, d1 := afterWall(t, false)
		inWindow(t, f.env, "register", d1, open, func() { f.register(t) })
		wantRow(t, f, "pending", d1)
		f.wantSettled(t, wallFailed, evalWallExceeded)
	})
	t.Run("lost acknowledgement, sweep", func(t *testing.T) {
		f, _, d1 := afterWall(t, false)
		inWindow(t, f.env, "sweep", d1, open, func() {
			if run, applied := f.sweep(t); !applied || run.Status != "failed" {
				t.Fatalf("sweep = %s applied=%t, want a settled run", run.Status, applied)
			}
		})
		wantRow(t, f, "pending", d1)
		f.wantSettled(t, wallFailed, evalWallExceeded)
	})
	t.Run("refused row, sweep", func(t *testing.T) {
		f, _, d1 := afterWall(t, true)
		inWindow(t, f.env, "sweep", d1, open, func() {
			if run, applied := f.sweep(t); !applied || run.Status != "failed" {
				t.Fatalf("sweep = %s applied=%t, want a settled run", run.Status, applied)
			}
		})
		wantRow(t, f, "failed", d1)
		f.wantSettled(t, wallInfra, unappliedRE)
	})
	t.Run("refused row, register", func(t *testing.T) {
		f, _, d1 := afterWall(t, true)
		inWindow(t, f.env, "register", d1, open, func() { f.register(t) })
		f.wantSettled(t, wallInfra, unappliedRE)
	})
	t.Run("refused row, running report on the expired arm", func(t *testing.T) {
		f, _, d1 := afterWall(t, true)
		inWindow(t, f.env, "running report", d1, open, func() {
			if _, applied, err := f.report(t, 1, StateRequest{State: "running"}); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		f.wantSettled(t, wallInfra, unappliedRE)
	})
	t.Run("refused row, fieldless wall report after the extended deadline and its stripped resend", func(t *testing.T) {
		f, _, d1 := afterWall(t, true)
		inWindow(t, f.env, "wall reports", d1, open, func() {
			// The fielded original (stopped at the current deadline, which would settle wall_exceeded) is held
			// back by the terminal message fence: nothing is written.
			original := wallReport(&d1)
			original.MessagesThroughSeq = ptr(int64(1))
			if _, applied, err := f.report(t, 1, original); !errors.Is(err, ErrMessagesPending) || applied {
				t.Fatalf("fielded original applied=%t err=%v, want ErrMessagesPending", applied, err)
			}
			f.wantUnsettled(t)
			// Its resend lost the field (ADR-4809 residual 3): the report cannot say which deadline it stopped at.
			if _, applied, err := f.report(t, 1, wallReport(nil)); err != nil || !applied {
				t.Fatalf("stripped resend applied=%t err=%v", applied, err)
			}
		})
		f.wantSettled(t, wallInfra, unappliedRE)
	})
	t.Run("pending row, fieldless wall report after the extended deadline", func(t *testing.T) {
		f, _, d1 := afterWall(t, false)
		inWindow(t, f.env, "wall report", d1, open, func() {
			if _, applied, err := f.report(t, 1, wallReport(nil)); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		f.wantSettled(t, wallInfra, unappliedRE)
	})
	t.Run("stopped at the current deadline, delivered after it, row pending", func(t *testing.T) {
		f, _, d1 := afterWall(t, false)
		inWindow(t, f.env, "wall report", d1, open, func() {
			if _, applied, err := f.report(t, 1, wallReport(&d1)); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		f.wantSettled(t, wallFailed, evalWallExceeded)
	})
	t.Run("stopped at the current deadline, delivered after it, row refused", func(t *testing.T) {
		f, _, d1 := afterWall(t, true)
		inWindow(t, f.env, "wall report", d1, open, func() {
			if _, applied, err := f.report(t, 1, wallReport(&d1)); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		f.wantSettled(t, wallFailed, evalWallExceeded)
	})
	t.Run("stopped at the old deadline, delivered after the current one, row pending", func(t *testing.T) {
		f, d0, d1 := afterWall(t, false)
		inWindow(t, f.env, "wall report", d1, open, func() {
			if _, applied, err := f.report(t, 1, wallReport(&d0)); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		f.wantSettled(t, wallInfra, unappliedRE)
	})
	t.Run("stopped at the old deadline, delivered after the current one, row refused", func(t *testing.T) {
		f, d0, d1 := afterWall(t, true)
		inWindow(t, f.env, "wall report", d1, open, func() {
			if _, applied, err := f.report(t, 1, wallReport(&d0)); err != nil || !applied {
				t.Fatalf("report applied=%t err=%v", applied, err)
			}
		})
		f.wantSettled(t, wallInfra, unappliedRE)
	})
	t.Run("undelivered release ignores a refused row", func(t *testing.T) {
		f := newOpEvalClaim(t)
		f.env.exec(`UPDATE evals SET trial_wall_seconds = $2 WHERE id = $1`, f.trial.EvalID, wallShortSeconds)
		t.Parallel()
		f.releaseUndelivered(t)
		d1 := f.extend(t, 2, "ext-1")
		// Seeded: the only real writer of a failed row at an active generation is a refused acknowledgement,
		// which a released claim has no live flight to send. The branch must not consult the rows at all.
		f.env.exec(`UPDATE eval_wall_extension_deliveries SET state = 'failed', resolved_at = clock_timestamp() WHERE trial_id = $1`, f.trial.ID)
		wantEvalWallDelivery(t, f.env, f.trial.ID, 1, "failed", d1)
		waitUntil(t, f.env, d1)
		inWindow(t, f.env, "sweep", d1, open, func() {
			run, applied, err := f.svc.sweepEvalTrial(f.env.ctx, evalSweepCandidate{runID: f.runID(), workerID: f.workerID}, wallStale)
			if err != nil || !applied || run.Status != "failed" {
				t.Fatalf("sweep = %s applied=%t err=%v, want a settled run", run.Status, applied, err)
			}
		})
		if len(f.settled) != 1 || f.settled[0] != (evalSettlement{status: wallFailed, reason: evalWallExceeded}) {
			t.Fatalf("settlements = %+v, want exactly failed / wall_exceeded", f.settled)
		}
	})
}
