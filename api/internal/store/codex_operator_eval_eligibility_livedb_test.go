package store_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

const codexOperatorEvalCap = "codex_provider_operator_eval_v1"

func codexOperatorEvalCaps() []string {
	return append(slices.Clone(cpoNewCaps), codexOperatorEvalCap,
		"eval_trial_v1", "eval_trial_reclaim_v1", "eval_grade_v1", "eval_grade_provider_v1")
}

func withoutEvalCap(caps []string, capability string) []string {
	return slices.DeleteFunc(slices.Clone(caps), func(cap string) bool { return cap == capability })
}

func queuedCodexOperatorTrial(fx *fleetFixture) uuid.UUID {
	run := queuedEvalPlacementRun(fx)
	bindCodexPlacementRun(fx, run)
	return asOperator(fx, run)
}

func TestCodexOperatorEvalEligibilityLiveDB(t *testing.T) {
	for _, kind := range []string{"eval_trial", "eval_grade"} {
		t.Run(kind, func(t *testing.T) {
			fx := newFleetFixture(t)
			optInEphemeral(fx)
			var run uuid.UUID
			if kind == "eval_trial" {
				run = queuedCodexOperatorTrial(fx)
			} else {
				run = seedCodexOperatorGrade(fx)
			}

			full := codexOperatorEvalCaps()
			w := fx.jobWorker("grader-or-trial", capOf(1), false, full...)
			mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET snapshot_register_nonce = 'eval-fixture' WHERE id = $1`, w)
			setCaps := func(caps []string) {
				t.Helper()
				mustExec(fx.ctx, t, fx.pool, "UPDATE workers SET protocol_capabilities = $2 WHERE id = $1", w, caps)
			}
			lease := leaseInterval(leaseTwoHours)
			check := func(want int64) {
				t.Helper()
				if row := claimableRow(fx, run); row.StrictEligible != want || row.Claimable != want {
					t.Errorf("eligible workers = %d, claimable = %d, want %d each", row.StrictEligible, row.Claimable, want)
				}
				params := store.CountOnlineWorkersSatisfyingProviderParams{
					UserID: fx.userID, Engine: "codex", Kind: kind,
					ModelProviderKeyMode: pgtype.Text{String: "operator_key", Valid: true},
					EvalGradeRunID:       pgU(run),
				}
				count, err := fx.q.CountOnlineWorkersSatisfyingProvider(fx.ctx, params)
				if err != nil || count != want {
					t.Errorf("provider count = %d, err = %v, want %d", count, err, want)
				}
				if got := phaseListedUnplaceable(fx, lease)[run]; got != (want == 0) {
					t.Errorf("listed for capability gap = %t with %d eligible workers", got, want)
				}
			}

			for _, missing := range []string{codexOperatorEvalCap, codexProviderOperatorCap, "codex_runtime_v3", "codex_runtime_v4"} {
				t.Run("missing "+missing, func(t *testing.T) {
					caps := withoutEvalCap(full, missing)
					setCaps(caps)
					check(0)
					got, err := providerJudgeClaim(fx, w, caps)
					wantNoClaim(t, got, err, "missing "+missing)
					wantQueuedUntouched(fx, run, "after the refused claim")
				})
			}

			setCaps(full)
			check(1)
			fx.holdActive(w, 1)
			legacy := fx.jobWorker("legacy", capOf(1), false, withoutEvalCap(full, codexOperatorEvalCap)...)
			if !phaseListedSaturation(fx, lease)[run] {
				t.Fatal("idle worker without the screening capability incorrectly cleared saturation")
			}
			mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, legacy, full)
			if phaseListedSaturation(fx, lease)[run] {
				t.Fatal("idle eligible worker did not clear saturation")
			}

			mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, legacy, withoutEvalCap(full, codexOperatorEvalCap))
			got, err := providerJudgeClaim(fx, w, full)
			wantClaim(t, got, err, run, "capable claimant with a legacy peer")
			if kind == "eval_grade" {
				var args store.GetClaimedEvalGradeParams
				args.RunID, args.OwnerID, args.WorkerID = run, fx.userID, pgU(w)
				if err := fx.pool.QueryRow(fx.ctx, `SELECT snapshot_register_nonce, token_hash FROM workers WHERE id = $1`, w).
					Scan(&args.RegistrationNonce, &args.WorkerTokenHash); err != nil {
					t.Fatal(err)
				}
				if _, err := fx.q.GetClaimedEvalGrade(fx.ctx, args); err != nil {
					t.Fatalf("grader input with the full capability set: %v", err)
				}
				setCaps(withoutEvalCap(full, codexOperatorEvalCap))
				if _, err := fx.q.GetClaimedEvalGrade(fx.ctx, args); !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("grader input after capability loss: %v, want no rows", err)
				}
			}
		})
	}
}

func seedCodexOperatorGrade(fx *fleetFixture) uuid.UUID {
	fx.t.Helper()
	d := &evalOpDB{t: fx.t, ctx: fx.ctx, pool: fx.pool, q: fx.q, owner: fx.userID, repo: fx.repoID}
	eval, trial := d.gradeableEval()
	def := uuid.New()
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE evals SET grade_config = jsonb_build_object(
		'lead_reviewer', jsonb_build_object('provider', $2::uuid, 'harness', 'codex'),
		'lead_provider_revision', 1, 'provider_key_mode', 'operator_key') WHERE id = $1`, eval, def)
	id, err := fx.q.AdmitLeadEvalGrade(fx.ctx, store.AdmitLeadEvalGradeParams{
		EvalID: eval, TrialID: trial, Harness: "codex", ProviderID: pgU(def),
		Model: pgtype.Text{String: "gpt-6-sol", Valid: true}, ProviderRevision: pgtype.Int4{Int32: 1, Valid: true},
		ProviderKeyMode: pgtype.Text{String: "operator_key", Valid: true}, ProviderKeySecretID: pgU(uuid.New()),
		ProviderKeyRev: pgtype.Int8{Int64: 1, Valid: true},
	})
	if err != nil || !id.Valid {
		fx.t.Fatalf("admit Codex operator grade: %v, %v", id, err)
	}
	run := uuid.UUID(id.Bytes)
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET status_since = now() - interval '1 hour' WHERE id = $1`, run)
	return run
}

func TestCodexOperatorEvalTrialRecordedWakeLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	full := codexOperatorEvalCaps()
	owner := hostedWorker(fx, wakeWorkerOpts{protocol: full})
	run := queuedCodexOperatorTrial(fx)
	got, err := providerJudgeClaim(fx, owner, full)
	wantClaim(t, got, err, run, "initial claim records provenance")
	requeued, err := fx.q.ReleaseUndeliveredEvalTrialClaim(fx.ctx, store.ReleaseUndeliveredEvalTrialClaimParams{
		ID: run, WorkerID: pgU(owner), ClaimGeneration: got.ClaimGeneration, ExpectedEpoch: got.CodexClaimEpoch,
	})
	if err != nil || requeued != 1 {
		t.Fatalf("release undelivered claim = %d, err = %v", requeued, err)
	}
	other := hostedWorker(fx, wakeWorkerOpts{protocol: full})
	setHibernated(fx, owner, "hibernated")
	setHibernated(fx, other, "waking")
	mustExec(fx.ctx, t, fx.pool, `INSERT INTO hibernation_wakes(run_id, worker_id, first_woken_at)
		VALUES ($1, $2, now())`, run, other)

	check := func(w uuid.UUID, want bool) {
		t.Helper()
		pending, err := fx.q.WorkerHasPendingWakeDemand(fx.ctx, w)
		if err != nil || pending != want {
			t.Errorf("worker %s pending wake = %t, err = %v, want %t", w, pending, err, want)
		}
		waking, err := fx.q.RunHasWakingHibernationWake(fx.ctx, run)
		if err != nil || waking != want {
			t.Errorf("run has waking worker = %t, err = %v, want %t", waking, err, want)
		}
	}
	check(other, false)
	if demand := wakeDemandFor(fx, nil)[run]; demand != owner {
		t.Fatalf("demand with a non-owner wake = %s, want recorded claimant %s", demand, owner)
	}

	setHibernated(fx, owner, "waking")
	mustExec(fx.ctx, t, fx.pool, `UPDATE hibernation_wakes SET worker_id = $2 WHERE run_id = $1`, run, owner)
	check(owner, true)
	if demand := wakeDemandFor(fx, nil)[run]; demand != uuid.Nil {
		t.Errorf("valid recorded claimant wake allowed a second wake for %s", demand)
	}
	mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, owner, withoutEvalCap(full, codexOperatorEvalCap))
	check(owner, false)
}

func TestCodexOperatorEvalReapLiveDB(t *testing.T) {
	for _, kind := range []string{"eval_trial", "eval_grade"} {
		t.Run(kind, func(t *testing.T) {
			fx := newFleetFixture(t)
			var run uuid.UUID
			if kind == "eval_trial" {
				run = queuedCodexOperatorTrial(fx)
			} else {
				run = seedCodexOperatorGrade(fx)
			}
			w := seedEphemeralWorkerBound(fx, run)
			now := time.Now()
			setWorkerClock(fx, w, now, now)
			full := codexOperatorEvalCaps()
			mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = $2, last_heartbeat_at = now() WHERE id = $1`, w, full)
			reap := func() {
				t.Helper()
				if _, err := store.ReapEphemeralWorkers(fx.ctx, fx.pool, pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true}, pgtype.Interval{}); err != nil {
					t.Fatal(err)
				}
			}
			reap()
			if !workerExists(fx, w) {
				t.Fatal("capable eval worker reaped")
			}
			mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, w, withoutEvalCap(full, codexOperatorEvalCap))
			reap()
			if workerExists(fx, w) {
				t.Fatal("eval worker missing the screening capability was kept")
			}
		})
	}
}
