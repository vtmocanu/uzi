package workersvc

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// eval_wall_fixture_livedb_test.go is the shared fixture of issue #5142's settlement-split tests
// (eval_wall_settlement_livedb_test.go) and its extended-deadline tests (eval_wall_follow_livedb_test.go): a
// claimed eval trial with a recording settler, the owner's extend written through the D2-contract helper
// (extendEvalWall), the worker's acknowledgement through AckEvalWall, and the server-clock waits and windows the
// real-time cases need. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh.

// wallStale is the heartbeat window of a sweep decision: a worker that beat inside it is fresh.
var wallStale = pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true}

// wallShortSeconds is the per-trial limit of a real-time case: a deadline this far past the first claim leaves the
// claim and the owner's extend (both made once the parallel subtests start) time to land before it passes, even
// with a dozen sibling fixtures sharing the database.
const wallShortSeconds = 3

// stubSettleEvalTrial applies a settlement the way the other eval claim tests' stubs do: the run and the trial
// reach a terminal state with the claim closed, so a later report finds an inactive trial.
func stubSettleEvalTrial(ctx context.Context, tx pgx.Tx, trial store.EvalTrial, run store.Run, status, reason string) error {
	if _, err := tx.Exec(ctx, `UPDATE runs SET status = 'failed', failure_reason = $2,
	    finished_at = now(), claim_released_at = now() WHERE id = $1`, run.ID, reason); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE eval_trials SET status = $2, finished_at = now(),
	    usage_finalized_at = now(), usage_snapshot = '{}', cost_status = 'unreported' WHERE id = $1`, trial.ID, status)
	return err
}

// wallFix is one claimed eval trial of the plain fixture owner with a recording settler.
type wallFix struct {
	*pcFix
	trial   store.EvalTrial
	payload *ClaimPayload
	d0      time.Time // the deadline the first claim stamped
	settled []evalSettlement
}

// admitWallFix admits one trial and, when wallSeconds is positive, shortens the eval's per-trial limit before
// the first claim stamps it. It claims nothing: a real-time test claims after t.Parallel so that every parallel
// subtest anchors its deadline at about the same moment.
func admitWallFix(t *testing.T, wallSeconds int32) *wallFix {
	t.Helper()
	pf := newPCFix(t)
	trial := admitEvalTrialForClaim(t, pf)
	if wallSeconds > 0 {
		pf.env.exec(`UPDATE evals SET trial_wall_seconds = $2 WHERE id = $1`, trial.EvalID, wallSeconds)
	}
	enableEvalClaim(pf)
	f := &wallFix{pcFix: pf, trial: trial}
	pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error {
		f.settled = append(f.settled, evalSettlement{status: status, reason: reason})
		return stubSettleEvalTrial(ctx, tx, trial, run, status, reason)
	})
	return f
}

func (f *wallFix) runID() uuid.UUID { return uuid.UUID(f.trial.RunID.Bytes) }

// claim delivers the trial to the fixture worker at generation 1 and records the deadline it stamped.
func (f *wallFix) claim(t *testing.T) {
	t.Helper()
	payload, err := f.svc.Claim(f.env.ctx, f.worker(t), nil)
	if err != nil || payload == nil || payload.EvalTrial == nil {
		t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
	}
	f.payload, f.d0 = payload, payload.EvalTrial.WallDeadlineAt
}

// extend runs the owner's extend through the writer-contract helper and returns the trial's deadline after it.
// A trial the extend did not move is reported without ending the test, so a case run against a build that
// drops the move also reaches (and fails) its outcome assertions.
func (f *wallFix) extend(t *testing.T, seconds int32, key string) time.Time {
	t.Helper()
	x := extendEvalWall(t, f.env, f.trial.EvalID, f.userID, seconds, key)
	if len(x.Moved) != 1 || x.Moved[0].ID != f.trial.ID {
		t.Errorf("extend %s moved %+v, want the one running trial", key, x.Moved)
	}
	return evalTrialDeadline(t, f.env, f.runID())
}

// ack is the worker's acknowledgement of generation gen: it armed `armed` and, when refused is set, declined that
// later deadline.
func (f *wallFix) ack(t *testing.T, gen int64, armed time.Time, refused *time.Time) {
	t.Helper()
	req := EvalWallAckRequest{ClaimGeneration: gen, RegisterNonce: f.nonce(t), ArmedDeadlineAt: wallString(armed)}
	if refused != nil {
		req.RefusedDeadlineAt = ptr(wallString(*refused))
	}
	if err := f.svc.AckEvalWall(f.env.ctx, f.worker(t), f.runID(), req); err != nil {
		t.Fatalf("ack armed %v refused %v: %v", armed, refused, err)
	}
}

// wallString is a deadline as the server serializes it, which a worker echoes back as eval_wall_stopped_at.
func wallString(d time.Time) string { return d.UTC().Format(time.RFC3339Nano) }

// report sends a worker report at claim generation gen.
func (f *wallFix) report(t *testing.T, gen int64, req StateRequest) (store.Run, bool, error) {
	t.Helper()
	req.ClaimGeneration = &gen
	return f.svc.SetState(f.env.ctx, f.worker(t), f.runID(), req)
}

// wallReport is a worker's failed wall_exceeded report, with eval_wall_stopped_at when stopped is set.
func wallReport(stopped *time.Time) StateRequest {
	req := StateRequest{State: "failed", FailureReason: ptr(evalWallExceeded)}
	if stopped != nil {
		req.EvalWallStoppedAt = ptr(wallString(*stopped))
	}
	return req
}

// register is the worker's re-registration, which settles the trials its previous process held.
func (f *wallFix) register(t *testing.T) {
	t.Helper()
	old := f.worker(t)
	if _, _, err := f.svc.Register(f.env.ctx, old, "fixture", "", nil, nil, old.ProtocolCapabilities, nil); err != nil {
		t.Fatalf("register: %v", err)
	}
}

// sweep is the sweep's locked decision on this trial: the worker heartbeat is judged against wallStale.
func (f *wallFix) sweep(t *testing.T) (store.Run, bool) {
	t.Helper()
	run, applied, err := f.svc.sweepEvalTrial(f.env.ctx, evalSweepCandidate{runID: f.runID(), workerID: f.workerID}, wallStale)
	if err != nil {
		t.Fatalf("sweepEvalTrial: %v", err)
	}
	return run, applied
}

// wantSettled asserts exactly one settlement, with this status and reason, and a terminal trial.
func (f *wallFix) wantSettled(t *testing.T, status, reason string) {
	t.Helper()
	if len(f.settled) != 1 || f.settled[0] != (evalSettlement{status: status, reason: reason}) {
		t.Fatalf("settlements = %+v, want exactly %s / %s", f.settled, status, reason)
	}
	if trial, err := f.env.q.GetEvalTrialByRun(f.env.ctx, f.trial.RunID); err != nil || trial.Status != status {
		t.Fatalf("trial = %q (%v), want %q", trial.Status, err, status)
	}
}

// wantUnsettled asserts nothing settled and the trial still holds its claim.
func (f *wallFix) wantUnsettled(t *testing.T) {
	t.Helper()
	if len(f.settled) != 0 {
		t.Fatalf("settlements = %+v, want none", f.settled)
	}
	run := mustRun(t, f.env, f.runID())
	trial, err := f.env.q.GetEvalTrialByRun(f.env.ctx, f.trial.RunID)
	if err != nil || trial.Status != "running" || run.ClaimReleasedAt.Valid || terminalStatuses[run.Status] {
		t.Fatalf("run = %s released=%t, trial = %q (%v), want a live claim on a running trial", run.Status, run.ClaimReleasedAt.Valid, trial.Status, err)
	}
}

// dbClock is the database server's wall clock, the one the deadline checks read.
func dbClock(t *testing.T, env codexTestEnv) time.Time {
	t.Helper()
	var now time.Time
	if err := env.pool.QueryRow(env.ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// waitUntil sleeps on the database clock until at (plus a margin that keeps the next read strictly past it).
func waitUntil(t *testing.T, env codexTestEnv, at time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(env.ctx, 30*time.Second)
	defer cancel()
	if _, err := env.pool.Exec(ctx, `SELECT pg_sleep_until($1)`, at.Add(50*time.Millisecond)); err != nil {
		t.Fatalf("wait until %v: %v", at, err)
	}
}

// inWindow runs act and asserts its whole run fell inside the server-clock window [lo, hi); a zero hi leaves the
// window open. A window miss means the measurement is void (a slow host), not that the code is wrong.
func inWindow(t *testing.T, env codexTestEnv, what string, lo, hi time.Time, act func()) {
	t.Helper()
	before := dbClock(t, env)
	act()
	after := dbClock(t, env)
	if before.Before(lo) || (!hi.IsZero() && !after.Before(hi)) {
		t.Fatalf("%s ran over server time [%s, %s], outside its window [%s, %s)", what,
			before.Format(time.RFC3339Nano), after.Format(time.RFC3339Nano), lo.Format(time.RFC3339Nano), hi.Format(time.RFC3339Nano))
	}
}

// releaseUndelivered claims the organization-funded trial under the held definition fence, which releases the
// claim undelivered (queued at generation 1, worker kept), and returns the deadline that first claim stamped.
func (f *opEvalClaim) releaseUndelivered(t *testing.T) time.Time {
	t.Helper()
	release := f.d.holdEdit()
	defer release()
	if payload, err := f.claim(t); err != nil || payload != nil {
		t.Fatalf("Claim under the held fence = (delivered=%t, %v), want a quiet release", payload != nil, err)
	}
	return evalTrialDeadline(t, f.env, f.runID())
}

// extend is the owner's extend of the released trial through the writer-contract helper.
func (f *opEvalClaim) extend(t *testing.T, seconds int32, key string) time.Time {
	t.Helper()
	x := extendEvalWall(t, f.env, f.trial.EvalID, f.userID, seconds, key)
	if len(x.Moved) != 1 || x.Moved[0].ID != f.trial.ID {
		t.Errorf("extend %s moved %+v, want the one running trial", key, x.Moved)
	}
	return evalTrialDeadline(t, f.env, f.runID())
}
