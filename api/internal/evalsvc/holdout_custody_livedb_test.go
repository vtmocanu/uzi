package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
)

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
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"tests/hidden.txt","content":"fixture"}],"build_argv":["build"],"test_argv":["test"],"image_digest":%q,"assertion":"suite.case"}`, image)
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
	place := func(t *testing.T) (HoldoutCustodyIdentity, HoldoutMetadata, uuid.UUID) {
		t.Helper()
		ctx := t.Context()
		row, err := store.New(pool).CreateEval(ctx, store.CreateEvalParams{
			OwnerUserID: owner, RepoID: repo, IdempotencyKey: uuid.NewString(), IssueIid: 9,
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
		if !((first == nil && errors.Is(second, ErrStateConflict)) ||
			(second == nil && errors.Is(first, ErrStateConflict))) {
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
