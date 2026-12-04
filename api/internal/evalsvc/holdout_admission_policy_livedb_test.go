package evalsvc

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

func setTrialHoldoutsEnabled(ctx context.Context, db DB, actor uuid.UUID, enabled bool) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// This is the settings writer's transaction contract.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", store.SettingsMutationLockKey); err != nil {
		return err
	}
	if err := WriteHoldoutsEnabled(ctx, tx, actor, strconv.FormatBool(enabled)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (f trialHoldoutRaceFixture) requireUnadmitted(t *testing.T, revision int32) {
	t.Helper()
	ctx := t.Context()
	row, err := store.New(f.pool).GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: f.evalID, OwnerUserID: f.owner})
	requireHoldoutRaceError(t, "read draft admission", err, nil)
	if row.Status != "draft" || row.Revision != revision || row.ConfirmedAt.Valid ||
		row.HoldoutVersion.Valid || row.HoldoutVerificationAttemptID.Valid {
		t.Fatalf("draft admission changed: status=%q revision=%d confirmed=%v version=%v receipt=%v",
			row.Status, row.Revision, row.ConfirmedAt.Valid, row.HoldoutVersion, row.HoldoutVerificationAttemptID)
	}
	view, err := f.svc.Get(ctx, f.owner, f.evalID)
	requireHoldoutRaceError(t, "read draft trials", err, nil)
	if len(view.Trials) != 2 || slices.ContainsFunc(view.Trials, func(trial TrialView) bool { return trial.RunID != nil }) {
		t.Fatalf("want two unstarted draft trials, got %+v", view.Trials)
	}
}

func (f trialHoldoutRaceFixture) requirePinned(t *testing.T, holdout HoldoutMetadata, receipt uuid.UUID) {
	t.Helper()
	row, err := store.New(f.pool).GetEvalForOwner(t.Context(), store.GetEvalForOwnerParams{ID: f.evalID, OwnerUserID: f.owner})
	requireHoldoutRaceError(t, "read confirmed admission", err, nil)
	if row.Status != "running" || row.Revision != holdout.Revision || !row.ConfirmedAt.Valid ||
		!row.HoldoutVersion.Valid || row.HoldoutVersion.Int32 != holdout.Version ||
		!row.HoldoutVerificationAttemptID.Valid || uuid.UUID(row.HoldoutVerificationAttemptID.Bytes) != receipt {
		t.Fatalf("wrong admission pin: status=%q revision=%d confirmed=%v version=%v receipt=%v",
			row.Status, row.Revision, row.ConfirmedAt.Valid, row.HoldoutVersion, row.HoldoutVerificationAttemptID)
	}
}

func (f trialHoldoutRaceFixture) requireNoTrialHoldoutAttempt(t *testing.T, trial uuid.UUID) {
	t.Helper()
	var attempt uuid.UUID
	err := f.pool.QueryRow(t.Context(), `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1 AND trial_id=$2`,
		f.evalID, trial).Scan(&attempt)
	requireHoldoutRaceError(t, "look up V2 attempt "+attempt.String(), err, pgx.ErrNoRows)
}

func TestTrialHoldoutConfirmVersusPolicyLiveDB(t *testing.T) {
	for _, policy := range []struct {
		name string
		set  func(context.Context, *Service, trialHoldoutRaceFixture, bool) error
		want error
	}{
		{
			name: "disable",
			set: func(ctx context.Context, svc *Service, f trialHoldoutRaceFixture, enabled bool) error {
				return setTrialHoldoutsEnabled(ctx, svc.db, f.owner, enabled)
			},
			want: ErrHoldoutDisabled,
		},
		{
			name: "delist",
			set: func(ctx context.Context, svc *Service, f trialHoldoutRaceFixture, allowed bool) error {
				return SetHoldoutImage(ctx, svc.db, f.owner, f.image, allowed)
			},
			want: ErrHoldoutImageDenied,
		},
	} {
		t.Run(policy.name, func(t *testing.T) {
			for _, order := range []struct {
				name         string
				confirmFirst bool
			}{
				{name: "confirm_commits_first", confirmFirst: true},
				{name: "policy_commits_first"},
			} {
				t.Run(order.name, func(t *testing.T) {
					f := newTrialHoldoutRaceFixture(t)
					ctx := t.Context()
					meta := f.attach(t)
					receipt := f.verify(t, f.pool, "red")

					var running View
					confirm := holdoutRaceOperation{name: "confirm", run: func(ctx context.Context, svc *Service) error {
						var err error
						running, err = svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
						return err
					}}
					revoke := holdoutRaceOperation{name: policy.name, run: func(ctx context.Context, svc *Service) error {
						return policy.set(ctx, svc, f, false)
					}}
					if order.confirmFirst {
						f.race(t, confirm, revoke)
						f.requirePinned(t, meta, receipt)
					} else {
						confirm.want = policy.want
						f.race(t, revoke, confirm)
						f.requireUnadmitted(t, meta.Revision)
					}

					// Revocation preserves the owner's result, but restoring policy
					// must not restore the authority of that historical receipt.
					result, err := f.svc.GetHoldoutAttempt(ctx, f.owner, f.evalID, receipt)
					requireHoldoutRaceError(t, "poll revoked receipt", err, nil)
					if result.AttemptID == nil || *result.AttemptID != receipt || result.Verification != "red" ||
						result.Version != meta.Version || result.BundleDigest != meta.BundleDigest {
						t.Fatalf("revocation changed recorded red receipt: %+v", result)
					}
					requireHoldoutRaceError(t, "restore policy", policy.set(ctx, f.svc, f, true), nil)
					if !order.confirmFirst {
						_, err := f.svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
						requireHoldoutRaceError(t, "confirm with revoked receipt after policy restore", err, ErrHoldoutConfirm)
						f.requireUnadmitted(t, meta.Revision)
						fresh := f.verify(t, f.pool, "red")
						_, err = f.svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
						requireHoldoutRaceError(t, "confirm with fresh receipt after policy restore", err, nil)
						f.requirePinned(t, meta, fresh)
						return
					}

					trial, _, _ := f.freezeTrial(t, running)
					requireHoldoutRaceError(t, "advance after policy restore", f.svc.Advance(ctx, f.owner, f.evalID), nil)
					f.requireNoTrialHoldoutAttempt(t, trial.ID)
					report, err := f.svc.Report(ctx, f.owner, f.evalID)
					requireHoldoutRaceError(t, "read policy-revoked trial report", err, nil)
					i := slices.IndexFunc(report.Trials, func(v TrialView) bool { return v.ID == trial.ID })
					if i < 0 {
						t.Fatalf("report omitted trial %s", trial.ID)
					}
					outcome := report.Trials[i].Holdout
					if outcome == nil || outcome.Verdict != "ungradable" ||
						outcome.Reason == nil || *outcome.Reason != "policy_revoked" ||
						outcome.ElapsedMS == nil || *outcome.ElapsedMS != 0 {
						t.Fatalf("want ungradable/policy_revoked, got %+v", outcome)
					}
				})
			}
		})
	}
}

func TestTrialHoldoutConfirmRequiresCurrentRedLiveDB(t *testing.T) {
	f := newTrialHoldoutRaceFixture(t)
	ctx := t.Context()
	meta := f.attach(t)
	red := f.verify(t, f.pool, "red")
	latest := f.requestVerification(t, f.pool)

	_, err := f.svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
	requireHoldoutRaceError(t, "confirm with latest result missing", err, ErrHoldoutConfirm)
	f.requireUnadmitted(t, meta.Revision)

	finishVerificationFixture(t, f.pool, latest, "ungradable", "base_setup_failed")
	result, err := f.svc.GetHoldout(ctx, f.owner, f.evalID)
	requireHoldoutRaceError(t, "poll latest setup failure", err, nil)
	if result.AttemptID == nil || *result.AttemptID != latest ||
		result.Verification != "ungradable" || result.Reason != "base_setup_failed" {
		t.Fatalf("want current setup failure, got %+v", result)
	}
	previous, err := f.svc.GetHoldoutAttempt(ctx, f.owner, f.evalID, red)
	requireHoldoutRaceError(t, "poll earlier red result", err, nil)
	if previous.Verification != "red" {
		t.Fatalf("earlier red result changed: %+v", previous)
	}
	_, err = f.svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
	requireHoldoutRaceError(t, "confirm with latest setup failure", err, ErrHoldoutConfirm)
	f.requireUnadmitted(t, meta.Revision)

	f.verify(t, f.pool, "red")
	f.exec(`UPDATE eval_holdouts SET ciphertext=NULL WHERE eval_id=$1 AND version=$2`, f.evalID, meta.Version)
	_, err = f.svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
	requireHoldoutRaceError(t, "confirm with retired ciphertext", err, ErrHoldoutReupload)
	f.requireUnadmitted(t, meta.Revision)
}

func TestTrialHoldoutConfirmVersusDeleteLiveDB(t *testing.T) {
	for _, order := range []struct {
		name         string
		confirmFirst bool
	}{
		{name: "confirm_commits_first", confirmFirst: true},
		{name: "delete_commits_first"},
	} {
		t.Run(order.name, func(t *testing.T) {
			f := newTrialHoldoutRaceFixture(t)
			ctx := t.Context()
			meta := f.attach(t)
			receipt := f.requestVerification(t, f.pool)
			provision, err := f.svc.ReserveHoldoutProvision(ctx, receipt, HoldoutPlacementProfile, "holdout-test")
			requireHoldoutRaceError(t, "reserve V1 placement", err, nil)
			t.Cleanup(func() {
				// Provision history survives deletion of the draft and attempt.
				execHoldoutPlacement(t, context.Background(), f.pool,
					`DELETE FROM eval_holdout_provisions WHERE attempt_id=$1`, receipt)
			})
			// Stand in for a finished worker with placement teardown still due.
			finishVerificationFixture(t, f.pool, receipt, "red", "")

			_, err = f.put(ctx, f.svc, "replacement bundle")
			requireHoldoutRaceError(t, "replace while V1 teardown is pending", err, ErrHoldoutTeardown)
			_, err = f.svc.RequestHoldoutVerification(ctx, f.owner, f.evalID)
			requireHoldoutRaceError(t, "retry while V1 teardown is pending", err, ErrHoldoutTeardown)

			var running View
			confirm := holdoutRaceOperation{name: "confirm", run: func(ctx context.Context, svc *Service) error {
				var err error
				running, err = svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
				return err
			}}
			remove := holdoutRaceOperation{name: "delete", run: func(ctx context.Context, svc *Service) error {
				return svc.Delete(ctx, f.owner, f.evalID)
			}}
			var trial TrialView
			if order.confirmFirst {
				remove.want = ErrStateConflict
				f.race(t, confirm, remove)
				f.requirePinned(t, meta, receipt)
				trial, _, _ = f.freezeTrial(t, running)
				requireHoldoutRaceError(t, "advance while V1 teardown is pending", f.svc.Advance(ctx, f.owner, f.evalID), nil)
				f.requireNoTrialHoldoutAttempt(t, trial.ID)
			} else {
				remove.want = ErrHoldoutTeardown
				confirm.want = ErrHoldoutTeardown
				f.race(t, remove, confirm)
				f.requireUnadmitted(t, meta.Revision)
				_, err := f.svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
				requireHoldoutRaceError(t, "confirm after delete intent commits", err, ErrHoldoutTeardown)
				placement, err := f.svc.ReserveHoldoutPlacement(ctx, receipt, HoldoutPlacementProfile)
				requireHoldoutRaceError(t, "place V1 after delete intent commits", err, ErrHoldoutTeardown)
				if placement != (HoldoutPlacement{}) {
					t.Fatalf("placement returned coordinates after delete intent: %+v", placement)
				}
			}

			work, err := f.svc.ListHoldoutControllerWork(ctx, HoldoutPlacementProfile, uuid.Nil)
			requireHoldoutRaceError(t, "read V1 teardown work", err, nil)
			if !slices.Contains(work, HoldoutControllerWork{AttemptID: receipt, Stop: true}) {
				t.Fatalf("V1 placement %s disappeared from teardown work", receipt)
			}
			stopping, err := f.svc.StopHoldoutProvision(ctx, receipt, provision.Revision)
			requireHoldoutRaceError(t, "stop V1 provision", err, nil)
			if order.confirmFirst {
				requireHoldoutRaceError(t, "advance after stop intent", f.svc.Advance(ctx, f.owner, f.evalID), nil)
				f.requireNoTrialHoldoutAttempt(t, trial.ID)
			}
			cleaned, err := f.svc.AcknowledgeHoldoutCleanup(ctx, receipt, stopping.Revision, HoldoutCleanupEvidence{})
			requireHoldoutRaceError(t, "acknowledge V1 cleanup", err, nil)
			if !cleaned.Stopped {
				t.Fatal("cleanup did not settle V1 provision")
			}

			if !order.confirmFirst {
				requireHoldoutRaceError(t, "delete after V1 teardown", f.svc.Delete(ctx, f.owner, f.evalID), nil)
				_, err := f.svc.Get(ctx, f.owner, f.evalID)
				requireHoldoutRaceError(t, "read deleted draft", err, ErrNotFound)
				return
			}

			requireHoldoutRaceError(t, "advance after V1 teardown", f.svc.Advance(ctx, f.owner, f.evalID), nil)
			var attempt uuid.UUID
			err = f.pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1 AND trial_id=$2 AND state='pending'`,
				f.evalID, trial.ID).Scan(&attempt)
			requireHoldoutRaceError(t, "find V2 attempt after V1 teardown", err, nil)
			placement, err := f.svc.ReserveHoldoutPlacement(ctx, attempt, HoldoutTrialProfile)
			requireHoldoutRaceError(t, "place V2 after V1 teardown", err, nil)
			if !placement.Trial || placement.AttemptID != attempt || placement.Version != meta.Version ||
				placement.ImageDigest != meta.ImageDigest || placement.RunID == uuid.Nil || placement.WorkerID == uuid.Nil {
				t.Fatalf("wrong V2 placement after V1 teardown: %+v", placement)
			}
		})
	}
}
