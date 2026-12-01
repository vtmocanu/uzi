package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type holdoutValidationDB struct {
	DB
	attempt uuid.UUID
}

func (db holdoutValidationDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := db.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return holdoutValidationTx{Tx: tx, attempt: db.attempt}, nil
}

type holdoutValidationTx struct {
	pgx.Tx
	attempt uuid.UUID
}

// Advance the evidence's effective age between the real spend and validation SQL.
func (tx holdoutValidationTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "SET bundle_validated_at=") {
		if _, err := tx.Tx.Exec(ctx, `UPDATE eval_holdout_attempts
			SET profile_verified_at=clock_timestamp()-interval '31 seconds' WHERE id=$1`, tx.attempt); err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func TestHoldoutCustodyLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL is unset")
	}
	ctx := t.Context()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(owner[:]))
	base := strings.Repeat("a", 40)
	key := sha256.Sum256(repo[:])
	box, err := secretbox.New(key[:])
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"tests/hidden.txt","content":"fixture"}],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"suite.case"}`, image)
	var originalSetting string
	if err := pool.QueryRow(ctx, `SELECT value FROM app_settings WHERE key=$1`, HoldoutsEnabledKey).Scan(&originalSetting); err != nil {
		t.Fatal(err)
	}
	pause, err := store.ReadInstanceIntakePause(ctx, store.New(pool))
	if err != nil || pause.RowMissing {
		t.Fatalf("intake pause singleton missing=%v, err=%v", pause.RowMissing, err)
	}
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		execHoldoutPlacement(t, t.Context(), pool, sql, args...)
	}
	exec(t, `INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@custody.test")
	t.Cleanup(func() {
		ctx := context.Background()
		execHoldoutPlacement(t, ctx, pool, `UPDATE instance_intake_pause SET active=$1,since=$2 WHERE id`, pause.Active, pause.Since)
		execHoldoutPlacement(t, ctx, pool, `UPDATE app_settings SET value=$1 WHERE key=$2`, originalSetting, HoldoutsEnabledKey)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_attempts WHERE eval_id IN
			(SELECT id FROM evals WHERE owner_user_id=$1)`, owner)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM users WHERE id=$1`, owner)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
	})
	exec(t, `INSERT INTO forge_connections
		(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
		VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
	exec(t, `INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/custody','https://forge.test/g/custody','main',true)`, repo, conn)
	exec(t, `UPDATE app_settings SET value='true' WHERE key=$1`, HoldoutsEnabledKey)
	exec(t, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
	if err := SetHoldoutImage(ctx, pool, owner, image, true); err != nil {
		t.Fatal(err)
	}

	svc := New(pool, nil, nil)
	placeAt := func(t *testing.T, sourceRepo uuid.UUID) (HoldoutCustodyIdentity, HoldoutMetadata, uuid.UUID) {
		t.Helper()
		ctx := t.Context()
		row, err := store.New(pool).CreateEval(ctx, store.CreateEvalParams{
			OwnerUserID: owner, RepoID: sourceRepo, IdempotencyKey: uuid.NewString(), IssueIid: 9,
			IssueDigest: fixedIssueDigest, BaseSha: base, MaxTrials: 1,
			TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
		})
		if err != nil {
			t.Fatal(err)
		}
		meta, err := svc.PutHoldout(ctx, owner, row.ID, strings.NewReader(manifest), box)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RequestHoldoutVerification(ctx, owner, row.ID); err != nil {
			t.Fatalf("request verification: %v", err)
		}
		var attempt uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1`, row.ID).Scan(&attempt); err != nil {
			t.Fatal(err)
		}
		placement, err := svc.ReserveHoldoutPlacement(ctx, attempt, HoldoutPlacementProfile)
		if err != nil {
			t.Fatal(err)
		}
		id := HoldoutCustodyIdentity{
			AttemptID: attempt, RunID: placement.RunID, WorkerID: placement.WorkerID,
			PodUID: uuid.NewString(), JoinTokenHash: sha256.Sum256([]byte(uuid.NewString())), ImageDigest: image,
		}
		// Stand in for the controller's attested bind. The placement has no
		// ordinary worker and the test never creates one.
		exec(t, `UPDATE eval_holdout_attempts SET pod_uid=$2,join_token_hash=$3,
			prepared_image_digest=$4,profile_verified_at=clock_timestamp() WHERE id=$1`,
			attempt, id.PodUID, id.JoinTokenHash[:], image)
		return id, meta, row.ID
	}
	place := func(t *testing.T) (HoldoutCustodyIdentity, HoldoutMetadata, uuid.UUID) {
		t.Helper()
		return placeAt(t, repo)
	}
	wantError := func(t *testing.T, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("error=%v, want %v", err, want)
		}
	}
	wantClaimError := func(t *testing.T, id HoldoutCustodyIdentity, want error) {
		t.Helper()
		claim, err := svc.ClaimHoldout(t.Context(), id)
		wantError(t, err, want)
		if claim != (HoldoutClaim{}) {
			t.Fatal("rejected claim returned coordinates")
		}
	}
	wantReleaseError := func(t *testing.T, id HoldoutCustodyIdentity, box *secretbox.Box, want error) {
		t.Helper()
		plain, err := svc.ReleaseHoldoutBundle(t.Context(), id, box)
		wantError(t, err, want)
		if plain != nil {
			t.Fatal("rejected release returned plaintext")
		}
	}
	okClaim := func(t *testing.T, id HoldoutCustodyIdentity) HoldoutClaim {
		t.Helper()
		claim, err := svc.ClaimHoldout(t.Context(), id)
		if err != nil || claim.ClaimGeneration != 1 {
			t.Fatalf("claim generation=%d, err=%v", claim.ClaimGeneration, err)
		}
		return claim
	}
	nonzero := int32(7)
	red := HoldoutVerificationResult{Verdict: "red", ElapsedMS: 123,
		Evidence: &HoldoutVerificationEvidence{BuildSucceeded: true, ExitCode: &nonzero, DeclaredCase: "failed"}}

	t.Run("paused fresh claim and exact one-shot custody", func(t *testing.T) {
		ctx := t.Context()
		id, meta, evalID := place(t)
		exec(t, `UPDATE instance_intake_pause SET active=true,since=now() WHERE id`)
		t.Cleanup(func() {
			execHoldoutPlacement(t, context.Background(), pool, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
		})
		wantClaimError(t, id, ErrHoldoutIntakePaused)
		exec(t, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)

		for _, change := range []struct {
			name string
			edit func(*HoldoutCustodyIdentity)
		}{
			{"attempt", func(id *HoldoutCustodyIdentity) { id.AttemptID = uuid.New() }},
			{"run", func(id *HoldoutCustodyIdentity) { id.RunID = uuid.New() }},
			{"worker", func(id *HoldoutCustodyIdentity) { id.WorkerID = uuid.New() }},
			{"pod", func(id *HoldoutCustodyIdentity) { id.PodUID = uuid.NewString() }},
			{"hash", func(id *HoldoutCustodyIdentity) { id.JoinTokenHash[0] ^= 1 }},
			{"digest", func(id *HoldoutCustodyIdentity) { id.ImageDigest = "sha256:" + strings.Repeat("f", 64) }},
		} {
			t.Run(change.name, func(t *testing.T) {
				wrong := id
				change.edit(&wrong)
				wantClaimError(t, wrong, ErrStateConflict)
			})
		}

		claim := okClaim(t, id)
		if claim.EvalID != evalID || claim.OwnerID != owner || claim.RepoID != repo ||
			claim.BaseSHA != base || claim.BundleDigest != meta.BundleDigest || claim.ImageDigest != image {
			t.Fatal("claim coordinates differ from placement and attachment")
		}
		wantClaimError(t, id, ErrStateConflict)
		id.ClaimGeneration = claim.ClaimGeneration
		stale := id
		stale.ClaimGeneration++
		wantReleaseError(t, stale, box, ErrStateConflict)
		wantError(t, svc.ReserveHoldoutLaunch(ctx, id), ErrStateConflict)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, red), ErrStateConflict)

		exec(t, `UPDATE instance_intake_pause SET active=true,since=now() WHERE id`)
		plain, err := svc.ReleaseHoldoutBundle(ctx, id, box)
		if err != nil || !bytes.Equal(plain, []byte(manifest)) {
			t.Fatalf("release did not return the exact manifest, err=%v", err)
		}
		wantReleaseError(t, id, box, ErrStateConflict)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, red), ErrStateConflict)

		launches := make(chan error, 2)
		for range 2 {
			go func() { launches <- New(pool, nil, nil).ReserveHoldoutLaunch(ctx, id) }()
		}
		first, second := <-launches, <-launches
		firstWon := first == nil && errors.Is(second, ErrStateConflict)
		secondWon := second == nil && errors.Is(first, ErrStateConflict)
		if !firstWon && !secondWon {
			t.Fatalf("competing launch reservations: %v, %v", first, second)
		}
		wantError(t, svc.FinishHoldoutVerification(ctx, stale, red), ErrStateConflict)
		exec(t, `UPDATE eval_holdout_attempts SET bundle_validated_at=NULL WHERE id=$1`, id.AttemptID)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, red), ErrStateConflict)
		exec(t, `UPDATE eval_holdout_attempts SET bundle_validated_at=bundle_released_at WHERE id=$1`, id.AttemptID)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, HoldoutVerificationResult{Verdict: "pass"}), ErrInvalidRequest)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, HoldoutVerificationResult{Verdict: "green", ElapsedMS: 180001}), ErrInvalidRequest)
		// Execution can outlast the preparation attestation, but the
		// independently persisted result deadline must still be current.
		exec(t, `UPDATE eval_holdout_attempts SET created_at=clock_timestamp()-interval '250 seconds',
			profile_verified_at=clock_timestamp()-interval '200 seconds' WHERE id=$1`, id.AttemptID)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, red), nil)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, red), ErrStateConflict)
		got, err := svc.GetHoldout(ctx, owner, evalID)
		if err != nil || got.Verification != "red" || got.ElapsedMS == nil || *got.ElapsedMS != 123 {
			t.Fatalf("verification metadata=%+v, err=%v", got, err)
		}
		wantError(t, SetHoldoutImage(ctx, pool, owner, image, false), nil)
		defer func() { wantError(t, SetHoldoutImage(ctx, pool, owner, image, true), nil) }()
		got, err = svc.GetHoldoutAttempt(ctx, owner, evalID, id.AttemptID)
		if err != nil || got.Verification != "red" || got.ElapsedMS == nil || *got.ElapsedMS != 123 {
			t.Fatalf("revocation changed committed verification metadata=%+v, err=%v", got, err)
		}
		work, err := svc.ListHoldoutControllerWork(ctx, HoldoutPlacementProfile, uuid.Nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range work {
			if item.AttemptID == id.AttemptID && item.Stop {
				return
			}
		}
		t.Fatal("finished attempt was not visible as cleanup work")
	})

	t.Run("30 second prelaunch fence", func(t *testing.T) {
		ctx := t.Context()
		age := func(attempt uuid.UUID) {
			exec(t, `UPDATE eval_holdout_attempts SET created_at=clock_timestamp()-interval '2 minutes',
				profile_verified_at=clock_timestamp()-interval '60 seconds' WHERE id=$1`, attempt)
		}
		readSpend := func(attempt uuid.UUID, wantSpent bool) {
			t.Helper()
			var spent, validated, launched bool
			wantError(t, pool.QueryRow(ctx, `SELECT bundle_released_at IS NOT NULL, bundle_validated_at IS NOT NULL,
				launch_reserved_at IS NOT NULL FROM eval_holdout_attempts WHERE id=$1`, attempt).
				Scan(&spent, &validated, &launched), nil)
			if spent != wantSpent || validated || launched {
				t.Fatalf("spent=%v validated=%v launched=%v, want spent=%v with no validation or launch", spent, validated, launched, wantSpent)
			}
		}

		t.Run("release", func(t *testing.T) {
			id, _, _ := place(t)
			age(id.AttemptID)
			id.ClaimGeneration = okClaim(t, id).ClaimGeneration
			wantReleaseError(t, id, box, ErrStateConflict)
			readSpend(id.AttemptID, false)
			wantError(t, svc.FinishHoldoutVerification(t.Context(), id,
				HoldoutVerificationResult{Verdict: "ungradable", Reason: "base_setup_failed"}), nil)
		})
		t.Run("lock wait", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			id, _, _ := place(t)
			id.ClaimGeneration = okClaim(t, id).ClaimGeneration
			exec(t, `UPDATE eval_holdout_attempts SET created_at=clock_timestamp()-interval '2 minutes',
				profile_verified_at=clock_timestamp()-interval '29 seconds' WHERE id=$1`, id.AttemptID)
			lock, err := pool.Begin(ctx)
			wantError(t, err, nil)
			defer func() { _ = lock.Rollback(context.Background()) }()
			var lockPID int32
			wantError(t, lock.QueryRow(ctx, `SELECT pg_backend_pid() FROM eval_holdout_attempts
				WHERE id=$1 FOR UPDATE`, id.AttemptID).Scan(&lockPID), nil)
			waiter, err := pool.Acquire(ctx)
			wantError(t, err, nil)
			defer waiter.Release()
			waiterPID := waiter.Conn().PgConn().PID()
			done := make(chan error, 1)
			go func() {
				_, err := New(waiter, nil, nil).ReleaseHoldoutBundle(ctx, id, box)
				done <- err
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var ready bool
				err = lock.QueryRow(ctx, `SELECT $1::int = ANY(pg_blocking_pids($2::int))
					AND profile_verified_at <= clock_timestamp()-interval '30 seconds'
					FROM eval_holdout_attempts WHERE id=$3`, lockPID, waiterPID, id.AttemptID).Scan(&ready)
				if err != nil {
					cancel()
					if releaseErr := <-done; releaseErr != nil {
						t.Logf("release after abort: %v", releaseErr)
					}
					t.Fatal(err)
				}
				if ready {
					break
				}
				select {
				case releaseErr := <-done:
					t.Fatalf("release completed before lock commit: %v", releaseErr)
				case <-ticker.C:
				case <-ctx.Done():
					if releaseErr := <-done; releaseErr != nil {
						t.Logf("release after abort: %v", releaseErr)
					}
					t.Fatal(ctx.Err())
				}
			}
			err = lock.Commit(ctx)
			releaseErr := <-done
			wantError(t, err, nil)
			wantError(t, releaseErr, ErrStateConflict)
			readSpend(id.AttemptID, false)
		})

		t.Run("validation", func(t *testing.T) {
			id, _, _ := place(t)
			id.ClaimGeneration = okClaim(t, id).ClaimGeneration
			exec(t, `UPDATE eval_holdout_attempts SET created_at=clock_timestamp()-interval '1 minute' WHERE id=$1`, id.AttemptID)
			plain, err := New(holdoutValidationDB{DB: pool, attempt: id.AttemptID}, nil, nil).
				ReleaseHoldoutBundle(t.Context(), id, box)
			wantError(t, err, ErrHoldoutUnavailable)
			if plain != nil {
				t.Fatal("expired validation returned plaintext")
			}
			readSpend(id.AttemptID, true)
			wantReleaseError(t, id, box, ErrStateConflict)
			wantError(t, svc.ReserveHoldoutLaunch(t.Context(), id), ErrStateConflict)
		})
		t.Run("launch", func(t *testing.T) {
			id, _, _ := place(t)
			id.ClaimGeneration = okClaim(t, id).ClaimGeneration
			_, err := svc.ReleaseHoldoutBundle(t.Context(), id, box)
			wantError(t, err, nil)
			age(id.AttemptID)
			var deadline time.Time
			wantError(t, pool.QueryRow(t.Context(), `SELECT deadline_at FROM eval_holdout_attempts WHERE id=$1`, id.AttemptID).Scan(&deadline), nil)
			wantError(t, svc.ReserveHoldoutLaunch(t.Context(), id), ErrStateConflict)
			var deadlineUnspent bool
			wantError(t, pool.QueryRow(t.Context(), `SELECT launch_reserved_at IS NULL
				AND deadline_at=$2 FROM eval_holdout_attempts WHERE id=$1`, id.AttemptID, deadline).Scan(&deadlineUnspent), nil)
			if !deadlineUnspent {
				t.Fatal("denied launch changed launch state or deadline")
			}
		})
	})

	t.Run("current profile policy deadline and ciphertext", func(t *testing.T) {
		id, _, evalID := place(t)
		exec(t, `UPDATE eval_holdout_attempts
			SET prepared_image_digest=NULL,profile_verified_at=NULL WHERE id=$1`, id.AttemptID)
		wantClaimError(t, id, ErrStateConflict)
		exec(t, `UPDATE eval_holdout_attempts
			SET prepared_image_digest=$2,profile_verified_at=created_at-interval '1 second' WHERE id=$1`, id.AttemptID, image)
		wantClaimError(t, id, ErrStateConflict)
		exec(t, `UPDATE eval_holdout_attempts SET profile_verified_at=clock_timestamp()+interval '1 hour' WHERE id=$1`, id.AttemptID)
		wantClaimError(t, id, ErrStateConflict)
		exec(t, `UPDATE eval_holdout_attempts SET profile_verified_at=clock_timestamp() WHERE id=$1`, id.AttemptID)
		id.ClaimGeneration = okClaim(t, id).ClaimGeneration

		exec(t, `UPDATE eval_holdout_attempts SET deadline_at=now()-interval '1 second' WHERE id=$1`, id.AttemptID)
		wantReleaseError(t, id, box, ErrStateConflict)
		exec(t, `UPDATE eval_holdout_attempts SET deadline_at=now()+interval '3 minutes', image_generation=image_generation+1 WHERE id=$1`, id.AttemptID)
		wantReleaseError(t, id, box, ErrAdmissionChanged)
		exec(t, `UPDATE eval_holdout_attempts SET image_generation=image_generation-1, instance_generation=instance_generation+1 WHERE id=$1`, id.AttemptID)
		wantReleaseError(t, id, box, ErrAdmissionChanged)
		exec(t, `UPDATE eval_holdout_attempts SET instance_generation=instance_generation-1 WHERE id=$1`, id.AttemptID)
		exec(t, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
		wantReleaseError(t, id, box, ErrHoldoutImageDenied)
		exec(t, `INSERT INTO eval_holdout_images(digest) VALUES ($1)`, image)
		exec(t, `INSERT INTO eval_holdouts (eval_id,version,bundle_digest,image_digest,base_sha,ciphertext)
			SELECT eval_id,version+1,bundle_digest,image_digest,base_sha,ciphertext
			FROM eval_holdouts WHERE eval_id=$1`, evalID)
		wantReleaseError(t, id, box, ErrAdmissionChanged)
		exec(t, `DELETE FROM eval_holdouts WHERE eval_id=$1 AND version=2`, evalID)
		exec(t, `UPDATE eval_holdouts SET ciphertext=NULL WHERE eval_id=$1`, evalID)
		wantReleaseError(t, id, box, ErrAdmissionChanged)
	})

	t.Run("policy commit orders", func(t *testing.T) {
		for _, tc := range []struct{ policy, first string }{
			{"instance", "custody"},
			{"instance", "policy"},
			{"image", "custody"},
			{"image", "policy"},
		} {
			t.Run(tc.policy+"/"+tc.first+"_first", func(t *testing.T) {
				ctx := t.Context()
				candidate, _, _ := place(t)
				unfetched, _, _ := place(t)
				released, _, _ := place(t)
				candidate.ClaimGeneration = okClaim(t, candidate).ClaimGeneration
				unfetched.ClaimGeneration = okClaim(t, unfetched).ClaimGeneration
				released.ClaimGeneration = okClaim(t, released).ClaimGeneration
				requireBundle := func(db DB, id HoldoutCustodyIdentity) {
					t.Helper()
					plain, err := New(db, nil, nil).ReleaseHoldoutBundle(ctx, id, box)
					if err != nil || !bytes.Equal(plain, []byte(manifest)) {
						t.Fatalf("release did not return the exact bundle, err=%v", err)
					}
				}
				requireBundle(pool, released)
				// Leave one released attempt eligible to launch and finish until revocation.
				policyConn, err := pool.Acquire(ctx)
				wantError(t, err, nil)
				defer policyConn.Release()
				custodyConn, err := pool.Acquire(ctx)
				wantError(t, err, nil)
				defer custodyConn.Release()

				change := func(db DB, allow bool) {
					t.Helper()
					if tc.policy == "image" {
						wantError(t, SetHoldoutImage(ctx, db, owner, image, allow), nil)
						return
					}
					tx, err := db.Begin(ctx)
					wantError(t, err, nil)
					defer func() { _ = tx.Rollback(ctx) }()
					_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", store.SettingsMutationLockKey)
					wantError(t, err, nil)
					wantError(t, WriteHoldoutsEnabled(ctx, tx, owner, fmt.Sprint(allow)), nil)
					wantError(t, tx.Commit(ctx), nil)
				}
				// Probe the opposite lock from the independent session while the
				// real transaction is still open. A try-lock avoids sleeps or polling.
				checkContended := func(other DB, query string) func(context.Context, pgx.Tx) error {
					return func(ctx context.Context, tx pgx.Tx) error {
						probe, err := other.Begin(ctx)
						wantError(t, err, nil)
						defer func() { _ = probe.Rollback(ctx) }()
						var acquired bool
						wantError(t, probe.QueryRow(ctx, query, store.SettingsMutationLockKey).Scan(&acquired), nil)
						if acquired {
							t.Fatal("competing policy/custody lock acquired before commit")
						}
						return tx.Commit(ctx)
					}
				}
				if tc.first == "custody" {
					requireBundle(holdoutCommitDB{DB: custodyConn, commit: checkContended(policyConn,
						"SELECT pg_try_advisory_xact_lock($1)")}, candidate)
					change(policyConn, false)
				} else {
					change(holdoutCommitDB{DB: policyConn, commit: checkContended(custodyConn,
						"SELECT pg_try_advisory_xact_lock_shared($1)")}, false)
					want := ErrStateConflict
					if tc.policy == "instance" {
						want = ErrHoldoutDisabled
					}
					plain, err := New(custodyConn, nil, nil).ReleaseHoldoutBundle(ctx, candidate, box)
					wantError(t, err, want)
					if plain != nil {
						t.Fatal("policy-first release exposed plaintext")
					}
				}
				change(policyConn, true)
				for _, id := range []HoldoutCustodyIdentity{candidate, unfetched, released} {
					wantReleaseError(t, id, box, ErrStateConflict)
					wantError(t, svc.ReserveHoldoutLaunch(ctx, id), ErrStateConflict)
					wantError(t, svc.FinishHoldoutVerification(ctx, id, HoldoutVerificationResult{
						Verdict: "ungradable", Reason: "base_setup_failed", ElapsedMS: 5,
					}), ErrStateConflict)
				}
				work, err := svc.ListHoldoutControllerWork(ctx, HoldoutPlacementProfile, uuid.Nil)
				wantError(t, err, nil)
				for _, id := range []HoldoutCustodyIdentity{candidate, unfetched, released} {
					if !slices.Contains(work, HoldoutControllerWork{AttemptID: id.AttemptID, Stop: true}) {
						t.Fatalf("revoked attempt %s did not reconcile to stop after policy reversal", id.AttemptID)
					}
				}
				// A fresh attempt verifies that the policy really was restored.
				fresh, _, _ := place(t)
				fresh.ClaimGeneration = okClaim(t, fresh).ClaimGeneration
				requireBundle(custodyConn, fresh)
			})
		}
	})

	t.Run("expiry reconciles while disabled", func(t *testing.T) {
		ctx := t.Context()
		id, _, evalID := place(t)
		id.ClaimGeneration = okClaim(t, id).ClaimGeneration
		// Isolate expiry from the policy writer's eager revocation.
		exec(t, `UPDATE app_settings SET value='false' WHERE key=$1`, HoldoutsEnabledKey)
		t.Cleanup(func() {
			execHoldoutPlacement(t, context.Background(), pool, `UPDATE app_settings SET value='true' WHERE key=$1`, HoldoutsEnabledKey)
		})
		exec(t, `UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id.AttemptID)
		work, err := svc.ListHoldoutControllerWork(ctx, HoldoutPlacementProfile, uuid.Nil)
		wantError(t, err, nil)
		if !slices.Contains(work, HoldoutControllerWork{AttemptID: id.AttemptID, Stop: true}) {
			t.Fatal("expired attempt was not visible as stop work while disabled")
		}
		wantError(t, svc.maintainHoldoutCustody(ctx), nil)
		exec(t, `UPDATE app_settings SET value='true' WHERE key=$1`, HoldoutsEnabledKey)
		meta, err := svc.GetHoldout(ctx, owner, evalID)
		wantError(t, err, nil)
		if meta.Verification != "revoked" {
			t.Fatalf("verification=%q, want durable revocation", meta.Verification)
		}
		wantReleaseError(t, id, box, ErrStateConflict)
		wantError(t, svc.ReserveHoldoutLaunch(ctx, id), ErrStateConflict)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, red), ErrStateConflict)
	})

	t.Run("owner polling waits for committed launch and result transitions", func(t *testing.T) {
		ctx := t.Context()
		id, _, evalID := place(t)
		id.ClaimGeneration = okClaim(t, id).ClaimGeneration
		_, err := svc.ReleaseHoldoutBundle(ctx, id, box)
		wantError(t, err, nil)
		checkStatus := func(want string) {
			t.Helper()
			receipt, err := svc.GetHoldoutAttempt(ctx, owner, evalID, id.AttemptID)
			wantError(t, err, nil)
			if receipt.Verification != want {
				t.Fatalf("owner saw %q before expected transition to %q", receipt.Verification, want)
			}
		}
		transition := func(run func(*Service) error, after string) {
			t.Helper()
			// Model the observed clock crossing the old deadline without a
			// wall-time wait. A transaction which previously passed the time
			// check can still have an uncommitted launch or result update.
			exec(t, `UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id.AttemptID)
			tx, err := pool.Begin(ctx)
			wantError(t, err, nil)
			defer func() { _ = tx.Rollback(ctx) }()
			_, err = tx.Exec(ctx, `UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()+interval '1 minute' WHERE id=$1`, id.AttemptID)
			wantError(t, err, nil)
			wantError(t, run(New(tx, nil, nil)), nil)
			checkStatus("active")
			wantError(t, tx.Commit(ctx), nil)
			checkStatus(after)
		}
		transition(func(svc *Service) error { return svc.ReserveHoldoutLaunch(ctx, id) }, "active")
		transition(func(svc *Service) error { return svc.FinishHoldoutVerification(ctx, id, red) }, "red")
	})

	for _, cause := range []string{"cancellation", "deadline"} {
		t.Run(cause+" requests teardown before retry", func(t *testing.T) {
			ctx := t.Context()
			id, _, evalID := place(t)
			id.ClaimGeneration = okClaim(t, id).ClaimGeneration
			retryErr := ErrStateConflict
			if cause == "cancellation" {
				cancelled, err := svc.Cancel(ctx, owner, evalID)
				wantError(t, err, nil)
				if cancelled.Status != "cancelled" {
					t.Fatal("cancel did not terminalize the parent")
				}
			} else {
				exec(t, `UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id.AttemptID)
				retryErr = ErrHoldoutTeardown
			}
			wantReleaseError(t, id, box, ErrStateConflict)
			wantError(t, svc.FinishHoldoutVerification(ctx, id, red), ErrStateConflict)
			work, err := svc.ListHoldoutControllerWork(ctx, HoldoutPlacementProfile, uuid.Nil)
			wantError(t, err, nil)
			if !slices.Contains(work, HoldoutControllerWork{AttemptID: id.AttemptID, Stop: true}) {
				t.Fatal("controller did not receive teardown work")
			}
			_, err = svc.RequestHoldoutVerification(ctx, owner, evalID)
			wantError(t, err, retryErr)
		})
	}

	t.Run("parent deletion waits for the authorized release and then fences custody", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sourceRepo := uuid.New()
		exec(t, `INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
			VALUES ($1,$2,43,'g/race-custody','https://forge.test/g/race-custody','main',true)`, sourceRepo, conn)
		t.Cleanup(func() {
			execHoldoutPlacement(t, context.Background(), pool, `DELETE FROM repos WHERE id=$1`, sourceRepo)
		})
		id, _, evalID := placeAt(t, sourceRepo)
		t.Cleanup(func() {
			execHoldoutPlacement(t, context.Background(), pool, `DELETE FROM eval_holdout_attempts WHERE id=$1`, id.AttemptID)
		})
		id.ClaimGeneration = okClaim(t, id).ClaimGeneration
		releaseTx, err := pool.Begin(ctx)
		wantError(t, err, nil)
		defer func() { _ = releaseTx.Rollback(context.Background()) }()
		var releasePID int32
		wantError(t, releaseTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&releasePID), nil)

		// Release commits a savepoint; this outer transaction keeps the parent
		// and policy locks while the independent repo cascade reaches them.
		plain, err := New(releaseTx, nil, nil).ReleaseHoldoutBundle(ctx, id, box)
		if err != nil || !bytes.Equal(plain, []byte(manifest)) {
			t.Fatalf("release did not accept the pinned bundle: %v", err)
		}
		deletion, err := pool.Acquire(ctx)
		wantError(t, err, nil)
		deletePID := deletion.Conn().PgConn().PID()
		done := make(chan error, 1)
		go func() {
			_, err := deletion.Exec(ctx, `DELETE FROM repos WHERE id=$1`, sourceRepo)
			deletion.Release()
			done <- err
		}()
		for {
			var blocked bool
			err := pool.QueryRow(ctx, `SELECT $1::int = ANY(pg_blocking_pids($2::int))`, releasePID, deletePID).Scan(&blocked)
			if err != nil {
				cancel()
				deleteErr := <-done
				t.Fatalf("waiting for concurrent parent deletion: %v (deletion returned %v)", err, deleteErr)
			}
			if blocked {
				break
			}
		}
		commitErr := releaseTx.Commit(ctx)
		deleteErr := <-done
		wantError(t, commitErr, nil)
		wantError(t, deleteErr, nil)

		_, err = svc.GetHoldoutAttempt(ctx, owner, evalID, id.AttemptID)
		wantError(t, err, ErrNotFound)
		wantReleaseError(t, id, box, ErrStateConflict)
		wantError(t, svc.FinishHoldoutVerification(ctx, id, red), ErrStateConflict)
		var teardown bool
		wantError(t, pool.QueryRow(ctx, `SELECT state='revoked' AND delete_requested AND bundle_validated_at IS NOT NULL
			AND teardown_confirmed_at IS NULL FROM eval_holdout_attempts WHERE id=$1`, id.AttemptID).Scan(&teardown), nil)
		if !teardown {
			t.Fatal("parent cascade lost the released attempt's cleanup coordinates")
		}
	})

	t.Run("decryption failure spends release and admits setup failure", func(t *testing.T) {
		ctx := t.Context()
		id, _, evalID := place(t)
		id.ClaimGeneration = okClaim(t, id).ClaimGeneration
		wrongKey := sha256.Sum256(conn[:])
		wrongBox, err := secretbox.New(wrongKey[:])
		if err != nil {
			t.Fatal(err)
		}
		wantReleaseError(t, id, wrongBox, ErrHoldoutUnavailable)
		wantReleaseError(t, id, box, ErrStateConflict)
		wantError(t, svc.ReserveHoldoutLaunch(ctx, id), ErrStateConflict)
		failure := HoldoutVerificationResult{Verdict: "ungradable", Reason: "base_setup_failed", ElapsedMS: 5}
		wantError(t, svc.FinishHoldoutVerification(ctx, id, failure), nil)
		got, err := svc.GetHoldout(ctx, owner, evalID)
		if err != nil || got.Verification != failure.Verdict || got.Reason != failure.Reason {
			t.Fatalf("verification metadata=%+v, err=%v", got, err)
		}
		wantError(t, svc.ReserveHoldoutLaunch(ctx, id), ErrStateConflict)
	})
}
