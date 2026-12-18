package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// eval_wall_livedb_test.go is issue #5142's worker-protocol seam against a real Postgres: the claim marker and
// raised in-turn wall, the claim finish re-sync of the trial deadline, the re-key or failure of an older
// generation's pending extension deliveries, and the worker's read and acknowledgement. The extend itself is
// written by the test-side evalWallExtend helper (the migration 00619 writer contract). Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh.

// evalWallMaxSeconds pins the wire value of the raised in-turn wall (24 days) independently of the constant.
const evalWallMaxSeconds = 2073600

func evalWallDeliveries(t *testing.T, env codexTestEnv, trialID uuid.UUID) []store.EvalWallExtensionDelivery {
	t.Helper()
	rows, err := env.pool.Query(env.ctx, `SELECT eval_id, extension_id, trial_id, claim_generation, target_deadline_at, state, resolved_at
	    FROM eval_wall_extension_deliveries WHERE trial_id = $1 ORDER BY target_deadline_at, extension_id`, trialID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []store.EvalWallExtensionDelivery
	for rows.Next() {
		var d store.EvalWallExtensionDelivery
		if err := rows.Scan(&d.EvalID, &d.ExtensionID, &d.TrialID, &d.ClaimGeneration, &d.TargetDeadlineAt, &d.State, &d.ResolvedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// wantEvalWallDelivery asserts the one delivery row of the trial: its generation, state and target, and that
// resolved_at is set exactly when the row is no longer pending.
func wantEvalWallDelivery(t *testing.T, env codexTestEnv, trialID uuid.UUID, generation int64, state string, target time.Time) {
	t.Helper()
	rows := evalWallDeliveries(t, env, trialID)
	if len(rows) != 1 {
		t.Fatalf("delivery rows = %d, want 1: %+v", len(rows), rows)
	}
	d := rows[0]
	if d.ClaimGeneration != generation || d.State != state || !d.TargetDeadlineAt.Valid || !d.TargetDeadlineAt.Time.Equal(target) || d.ResolvedAt.Valid == (state == "pending") {
		t.Fatalf("delivery = generation %d state %q target %v resolved %v, want generation %d state %q target %v resolved=%t",
			d.ClaimGeneration, d.State, d.TargetDeadlineAt.Time, d.ResolvedAt.Valid, generation, state, target, state != "pending")
	}
}

func evalTrialDeadline(t *testing.T, env codexTestEnv, runID uuid.UUID) time.Time {
	t.Helper()
	trial, err := env.q.GetEvalTrialByRun(env.ctx, pgconv.UUID(runID))
	if err != nil || !trial.WallDeadlineAt.Valid {
		t.Fatalf("trial deadline = %v (%v), want stamped", trial.WallDeadlineAt, err)
	}
	return trial.WallDeadlineAt.Time
}

func (fx *cdFix) nonce(t *testing.T) string {
	t.Helper()
	nonce := fx.worker(t).SnapshotRegisterNonce
	if !nonce.Valid {
		t.Fatal("fixture worker has no registration nonce")
	}
	return nonce.String
}

func wantEvalWallWire(t *testing.T, payload *ClaimPayload) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	wire := string(raw)
	for _, field := range []string{`"wall_extendable":true`, `"run_timeout_seconds":2073600`} {
		if !strings.Contains(wire, field) {
			t.Errorf("claim wire missing %s", field)
		}
	}
	if payload.EvalTrial == nil || !payload.EvalTrial.WallExtendable || payload.Config.RunTimeoutSeconds != evalWallMaxSeconds {
		t.Fatalf("claim marker = %+v, in-turn wall %d, want wall_extendable and %d", payload.EvalTrial, payload.Config.RunTimeoutSeconds, evalWallMaxSeconds)
	}
}

func TestEvalWallClaimMarkerLiveDB(t *testing.T) {
	t.Run("legacy NULL settings claim", func(t *testing.T) {
		pf := newPCFix(t)
		trial := admitEvalTrialForClaim(t, pf)
		enableEvalClaim(pf)
		var nullSettings bool
		if err := pf.env.pool.QueryRow(pf.env.ctx, `SELECT trial_settings IS NULL FROM evals WHERE id = $1`, trial.EvalID).Scan(&nullSettings); err != nil || !nullSettings {
			t.Fatalf("fixture eval has NULL trial_settings = %t (%v), want a legacy eval", nullSettings, err)
		}
		payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || payload == nil {
			t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
		}
		if payload.evalSettings != nil {
			t.Fatalf("legacy claim carries frozen settings %+v", payload.evalSettings)
		}
		wantEvalWallWire(t, payload)
	})

	t.Run("frozen settings claim leaves the frozen snapshot untouched", func(t *testing.T) {
		pf := newPCFix(t)
		frozen := admitFrozenEvalTrial(t, pf, "", evalMapUnpinned, "")
		enableEvalClaim(pf)
		pf.svc.SetEvalTrialSettler(func(_ context.Context, _ pgx.Tx, _ store.Worker, _ store.Eval, _ store.EvalTrial, _ store.Run, status, reason string) error {
			t.Errorf("the trial claim was refused and settled %s: %s", status, reason)
			return nil
		})
		payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || payload == nil || payload.RunID != frozen.run.String() {
			t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
		}
		if payload.evalSettings == nil || payload.evalSettings.WallSeconds != 7200 {
			t.Fatalf("frozen settings = %+v, want the snapshot with its own 7200s wall", payload.evalSettings)
		}
		wantEvalWallWire(t, payload)
	})

	t.Run("reclaim carries the marker", func(t *testing.T) {
		defer func(d time.Duration) { finishRunClaimRetryDelay = d }(finishRunClaimRetryDelay)
		finishRunClaimRetryDelay = time.Millisecond
		f := newOpEvalClaim(t)
		release := f.d.holdEdit()
		defer release()
		if payload, err := f.claim(t); err != nil || payload != nil {
			t.Fatalf("Claim under the held fence = (delivered=%t, %v), want a quiet release", payload != nil, err)
		}
		release()
		payload, err := f.claim(t)
		f.wantDelivered(t, payload, err)
		if payload.ClaimGeneration != 2 {
			t.Fatalf("reclaim generation = %d, want 2", payload.ClaimGeneration)
		}
		wantEvalWallWire(t, payload)
	})
}

func TestClaimEvalTrialWallExtendableOmittedWhenFalse(t *testing.T) {
	raw, err := json.Marshal(ClaimEvalTrial{BaseSHA: strings.Repeat("a", 40), WallDeadlineAt: time.Date(2030, 1, 2, 3, 4, 5, 123456000, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"base_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","wall_deadline_at":"2030-01-02T03:04:05.123456Z"}`
	if string(raw) != want {
		t.Fatalf("unmarked eval trial wire = %s, want %s", raw, want)
	}
}

func TestEvalWallExtendWriterLiveDB(t *testing.T) {
	t.Run("a stamped running trial moves and a delivery is recorded without applying it", func(t *testing.T) {
		pf := newPCFix(t)
		trial := admitEvalTrialForClaim(t, pf)
		enableEvalClaim(pf)
		payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || payload == nil {
			t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
		}
		before := payload.EvalTrial.WallDeadlineAt

		x := extendEvalWall(t, pf.env, trial.EvalID, pf.userID, 3600, "ext-1")
		if len(x.Moved) != 1 || x.Moved[0].ID != trial.ID {
			t.Fatalf("moved = %+v, want the one stamped running trial", x.Moved)
		}
		moved := before.Add(time.Hour)
		if got := evalTrialDeadline(t, pf.env, uuid.UUID(trial.RunID.Bytes)); !got.Equal(moved) {
			t.Fatalf("deadline = %v, want %v", got, moved)
		}
		after, err := pf.env.q.GetEvalTrialByRun(pf.env.ctx, trial.RunID)
		if err != nil || after.WallExtensionSeconds != 3600 {
			t.Fatalf("extension counter = %d (%v), want 3600", after.WallExtensionSeconds, err)
		}
		wantEvalWallDelivery(t, pf.env, trial.ID, 1, "pending", moved)
	})

	t.Run("an extend before the first claim is folded into the stamp and records no delivery", func(t *testing.T) {
		pf := newPCFix(t)
		trial := admitEvalTrialForClaim(t, pf)
		enableEvalClaim(pf)
		x := extendEvalWall(t, pf.env, trial.EvalID, pf.userID, 3600, "ext-1")
		if len(x.Moved) != 0 {
			t.Fatalf("moved = %+v, want nothing (the trial is not stamped yet)", x.Moved)
		}
		payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || payload == nil {
			t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
		}
		run := mustRun(t, pf.env, uuid.UUID(trial.RunID.Bytes))
		if want := run.ClaimedAt.Time.Add(2*time.Hour + time.Hour); !payload.EvalTrial.WallDeadlineAt.Equal(want) {
			t.Fatalf("first stamp = %v, want claim time + 7200s + 3600s = %v", payload.EvalTrial.WallDeadlineAt, want)
		}
		if rows := evalWallDeliveries(t, pf.env, trial.ID); len(rows) != 0 {
			t.Fatalf("delivery rows = %+v, want none", rows)
		}
	})

	t.Run("a held transaction commits later", func(t *testing.T) {
		pf := newPCFix(t)
		trial := admitEvalTrialForClaim(t, pf)
		enableEvalClaim(pf)
		payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || payload == nil {
			t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
		}
		before := payload.EvalTrial.WallDeadlineAt
		x := beginEvalWallExtend(t, pf.env, trial.EvalID, pf.userID, 600, "ext-held")
		if got := evalTrialDeadline(t, pf.env, uuid.UUID(trial.RunID.Bytes)); !got.Equal(before) {
			t.Fatalf("deadline visible before commit = %v, want %v", got, before)
		}
		x.commit()
		if got := evalTrialDeadline(t, pf.env, uuid.UUID(trial.RunID.Bytes)); !got.Equal(before.Add(10 * time.Minute)) {
			t.Fatalf("deadline after commit = %v, want %v", got, before.Add(10*time.Minute))
		}
	})
}

func TestEvalWallClaimFinishResyncLiveDB(t *testing.T) {
	pf := newPCFix(t)
	trial := admitEvalTrialForClaim(t, pf)
	enableEvalClaim(pf)
	var assembled time.Time
	pf.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, payload *ClaimPayload, assemblyErr error) {
		if assemblyErr != nil || payload == nil || payload.EvalTrial == nil {
			t.Errorf("assembly = (payload present %t, %v), want an eval trial payload", payload != nil, assemblyErr)
			return
		}
		assembled = payload.EvalTrial.WallDeadlineAt
		extendEvalWall(t, pf.env, trial.EvalID, pf.userID, 3600, "ext-between")
	}}
	payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
	if err != nil || payload == nil {
		t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
	}
	if assembled.IsZero() {
		t.Fatal("the afterAssembly seam did not run")
	}
	moved := assembled.Add(time.Hour)
	if !payload.EvalTrial.WallDeadlineAt.Equal(moved) {
		t.Fatalf("delivered deadline = %v, want the re-synced %v (assembled at %v)", payload.EvalTrial.WallDeadlineAt, moved, assembled)
	}
	runID := uuid.UUID(trial.RunID.Bytes)
	if stored := evalTrialDeadline(t, pf.env, runID); !stored.Equal(moved) {
		t.Fatalf("stored deadline = %v, want %v", stored, moved)
	}
	// The claim finish never applies a delivery, and a response the worker never saw leaves the row pending at
	// the generation it was written for while the claim is held.
	wantEvalWallDelivery(t, pf.env, trial.ID, 1, "pending", moved)
	if run := mustRun(t, pf.env, runID); run.Status != "claimed" || run.ClaimGeneration != 1 {
		t.Fatalf("run = %s generation %d, want claimed at generation 1", run.Status, run.ClaimGeneration)
	}

	state, err := pf.svc.ReadEvalWall(pf.env.ctx, pf.worker(t), runID, 1, pf.nonce(t))
	if err != nil || !state.DeadlineAt.Equal(moved) || state.ClaimGeneration != 1 || !state.AckRequested {
		t.Fatalf("read = %+v (%v), want the moved deadline at generation 1 with an acknowledgement requested", state, err)
	}
	ack := EvalWallAckRequest{ClaimGeneration: 1, RegisterNonce: pf.nonce(t), ArmedDeadlineAt: payload.EvalTrial.WallDeadlineAt.Format(time.RFC3339Nano)}
	if err := pf.svc.AckEvalWall(pf.env.ctx, pf.worker(t), runID, ack); err != nil {
		t.Fatalf("ack: %v", err)
	}
	wantEvalWallDelivery(t, pf.env, trial.ID, 1, "applied", moved)
}

func TestEvalWallCompletionBeforeAckLiveDB(t *testing.T) {
	pf := newPCFix(t)
	trial := admitEvalTrialForClaim(t, pf)
	enableEvalClaim(pf)
	payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
	if err != nil || payload == nil {
		t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
	}
	runID := uuid.UUID(trial.RunID.Bytes)
	moved := payload.EvalTrial.WallDeadlineAt.Add(time.Hour)
	extendEvalWall(t, pf.env, trial.EvalID, pf.userID, 3600, "ext-1")
	pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error {
		if _, err := tx.Exec(ctx, `UPDATE runs SET status = 'failed', failure_reason = $2, finished_at = now(), claim_released_at = now() WHERE id = $1`, run.ID, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE eval_trials SET status = $2, finished_at = now(), usage_finalized_at = now(),
		    usage_snapshot = '{}', cost_status = 'unreported' WHERE id = $1`, trial.ID, status)
		return err
	})
	generation := int64(1)
	if _, applied, err := pf.svc.SetState(pf.env.ctx, pf.worker(t), runID, StateRequest{State: "failed", ClaimGeneration: &generation}); err != nil || !applied {
		t.Fatalf("terminal report applied=%t err=%v", applied, err)
	}
	if run := mustRun(t, pf.env, runID); run.Status != "failed" {
		t.Fatalf("run = %s, want failed", run.Status)
	}
	// The trial ended before the worker acknowledged: the delivery stays pending, and the ended claim can no
	// longer acknowledge it.
	wantEvalWallDelivery(t, pf.env, trial.ID, 1, "pending", moved)
	ack := EvalWallAckRequest{ClaimGeneration: 1, RegisterNonce: pf.nonce(t), ArmedDeadlineAt: moved.Format(time.RFC3339Nano)}
	if err := pf.svc.AckEvalWall(pf.env.ctx, pf.worker(t), runID, ack); !errors.Is(err, ErrStaleClaim) {
		t.Fatalf("ack after completion = %v, want ErrStaleClaim", err)
	}
	wantEvalWallDelivery(t, pf.env, trial.ID, 1, "pending", moved)
}

// releasedEvalWall is an organization-funded eval trial whose first claim was released undelivered (generation
// 1, queued) with an owner extend recorded while it waited for the reclaim.
type releasedEvalWall struct {
	*opEvalClaim
	baseline, moved time.Time
}

func newReleasedEvalWall(t *testing.T) *releasedEvalWall {
	t.Helper()
	old := finishRunClaimRetryDelay
	t.Cleanup(func() { finishRunClaimRetryDelay = old })
	finishRunClaimRetryDelay = time.Millisecond
	f := newOpEvalClaim(t)
	release := f.d.holdEdit()
	defer release()
	if payload, err := f.claim(t); err != nil || payload != nil {
		t.Fatalf("Claim under the held fence = (delivered=%t, %v), want a quiet release", payload != nil, err)
	}
	r := &releasedEvalWall{opEvalClaim: f, baseline: evalTrialDeadline(t, f.env, f.runID())}
	extendEvalWall(t, f.env, f.trial.EvalID, f.userID, 3600, "ext-while-queued")
	r.moved = r.baseline.Add(time.Hour)
	if got := evalTrialDeadline(t, f.env, f.runID()); !got.Equal(r.moved) {
		t.Fatalf("deadline after the extend = %v, want %v", got, r.moved)
	}
	// The undelivered release keeps the row pending at the generation it was written for.
	wantEvalWallDelivery(t, f.env, f.trial.ID, 1, "pending", r.moved)
	release()
	return r
}

func (r *releasedEvalWall) advertise(capabilityName string) {
	r.env.exec(`UPDATE workers SET protocol_capabilities = array_append(protocol_capabilities, $2) WHERE id = $1`, r.workerID, capabilityName)
}

func TestEvalWallDeliveryRekeyLiveDB(t *testing.T) {
	t.Run("a capable reclaim re-keys the pending row and applies nothing", func(t *testing.T) {
		r := newReleasedEvalWall(t)
		r.advertise(capability.EvalWallExtendV1)
		payload, err := r.claim(t)
		r.wantDelivered(t, payload, err)
		if payload.ClaimGeneration != 2 || !payload.EvalTrial.WallDeadlineAt.Equal(r.moved) {
			t.Fatalf("reclaim = generation %d deadline %v, want generation 2 at the moved %v", payload.ClaimGeneration, payload.EvalTrial.WallDeadlineAt, r.moved)
		}
		wantEvalWallWire(t, payload)
		wantEvalWallDelivery(t, r.env, r.trial.ID, 2, "pending", r.moved)

		// Only the worker's acknowledgement applies it.
		state, err := r.svc.ReadEvalWall(r.env.ctx, r.worker(t), r.runID(), 2, r.nonce(t))
		if err != nil || !state.DeadlineAt.Equal(r.moved) || state.ClaimGeneration != 2 || !state.AckRequested {
			t.Fatalf("read = %+v (%v), want the moved deadline at generation 2 with an acknowledgement requested", state, err)
		}
		ack := EvalWallAckRequest{ClaimGeneration: 2, RegisterNonce: r.nonce(t), ArmedDeadlineAt: payload.EvalTrial.WallDeadlineAt.Format(time.RFC3339Nano)}
		if err := r.svc.AckEvalWall(r.env.ctx, r.worker(t), r.runID(), ack); err != nil {
			t.Fatalf("ack: %v", err)
		}
		wantEvalWallDelivery(t, r.env, r.trial.ID, 2, "applied", r.moved)
		if state, err := r.svc.ReadEvalWall(r.env.ctx, r.worker(t), r.runID(), 2, r.nonce(t)); err != nil || state.AckRequested {
			t.Fatalf("read after the ack = %+v (%v), want no acknowledgement requested", state, err)
		}
	})

	t.Run("a reclaim without the capability marks the row failed in place", func(t *testing.T) {
		r := newReleasedEvalWall(t)
		payload, err := r.claim(t)
		r.wantDelivered(t, payload, err)
		if payload.ClaimGeneration != 2 || !payload.EvalTrial.WallDeadlineAt.Equal(r.moved) {
			t.Fatalf("reclaim = generation %d deadline %v, want generation 2 at the moved %v", payload.ClaimGeneration, payload.EvalTrial.WallDeadlineAt, r.moved)
		}
		wantEvalWallDelivery(t, r.env, r.trial.ID, 1, "failed", r.moved)
		if state, err := r.svc.ReadEvalWall(r.env.ctx, r.worker(t), r.runID(), 2, r.nonce(t)); err != nil || state.AckRequested {
			t.Fatalf("read = %+v (%v), want no acknowledgement requested for a failed delivery", state, err)
		}
	})

	t.Run("a refused reclaim re-keys nothing", func(t *testing.T) {
		r := newReleasedEvalWall(t)
		r.advertise(capability.EvalWallExtendV1)
		r.d.revoke()
		payload, err := r.claim(t)
		r.wantRefused(t, payload, err, "provider_not_granted")
		wantEvalWallDelivery(t, r.env, r.trial.ID, 1, "pending", r.moved)
	})

	t.Run("an oversize reclaim re-keys nothing", func(t *testing.T) {
		r := newReleasedEvalWall(t)
		r.advertise(capability.EvalWallExtendV1)
		r.svc.claimSizeLimit = 1
		payload, err := r.claim(t)
		if err != nil || payload != nil {
			t.Fatalf("oversize Claim = (delivered=%t, %v), want a refusal with no delivery", payload != nil, err)
		}
		if len(r.settled) != 1 || r.settled[0].status != "failed" || !strings.HasPrefix(r.settled[0].reason, errClaimTooLarge.Error()) {
			t.Fatalf("settlements = %+v, want one failed claim too large", r.settled)
		}
		wantEvalWallDelivery(t, r.env, r.trial.ID, 1, "pending", r.moved)
	})
}

func TestEvalWallAckServiceLiveDB(t *testing.T) {
	t.Run("a refusal fails the row of a claim that never carried a capable worker", func(t *testing.T) {
		pf := newPCFix(t)
		trial := admitEvalTrialForClaim(t, pf)
		enableEvalClaim(pf)
		payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || payload == nil {
			t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
		}
		runID := uuid.UUID(trial.RunID.Bytes)
		before := payload.EvalTrial.WallDeadlineAt
		extendEvalWall(t, pf.env, trial.EvalID, pf.userID, 3600, "ext-1")
		moved := before.Add(time.Hour)
		ack := EvalWallAckRequest{
			ClaimGeneration: 1, RegisterNonce: pf.nonce(t),
			ArmedDeadlineAt: before.Format(time.RFC3339Nano), RefusedDeadlineAt: ptr(moved.Format(time.RFC3339Nano)),
		}
		if err := pf.svc.AckEvalWall(pf.env.ctx, pf.worker(t), runID, ack); err != nil {
			t.Fatalf("ack: %v", err)
		}
		wantEvalWallDelivery(t, pf.env, trial.ID, 1, "failed", moved)
	})

	t.Run("an extend held open serializes the acknowledgement behind the eval lock", func(t *testing.T) {
		pf := newPCFix(t)
		trial := admitEvalTrialForClaim(t, pf)
		enableEvalClaim(pf)
		payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || payload == nil {
			t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
		}
		runID := uuid.UUID(trial.RunID.Bytes)
		before := payload.EvalTrial.WallDeadlineAt
		x := beginEvalWallExtend(t, pf.env, trial.EvalID, pf.userID, 3600, "ext-held")
		moved := before.Add(time.Hour)
		wkr, nonce := pf.worker(t), pf.nonce(t)
		done := make(chan error, 1)
		go func() {
			// The acknowledgement reads the deadline only after the eval and run locks the open extend holds,
			// so it observes the committed move and may arm it.
			done <- pf.svc.AckEvalWall(pf.env.ctx, wkr, runID, EvalWallAckRequest{
				ClaimGeneration: 1, RegisterNonce: nonce, ArmedDeadlineAt: moved.Format(time.RFC3339Nano),
			})
		}()
		select {
		case err := <-done:
			t.Fatalf("ack returned %v while the extend still held the locks", err)
		case <-time.After(300 * time.Millisecond):
		}
		x.commit()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ack after the extend committed = %v, want success", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("ack did not complete after the extend committed")
		}
		wantEvalWallDelivery(t, pf.env, trial.ID, 1, "applied", moved)
	})
}
