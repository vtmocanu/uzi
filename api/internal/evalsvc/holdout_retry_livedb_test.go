package evalsvc

import (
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

func TestHoldoutVerificationRetryBudgetLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL is unset")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.Migrate(ctx, dsn))
	pool, err := store.OpenPool(ctx, dsn)
	must(err)
	t.Cleanup(pool.Close)

	owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(owner[:]))
	key := sha256.Sum256(repo[:])
	box, err := secretbox.New(key[:])
	must(err)
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"tests/hidden.txt","content":"fixture"}],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"suite.case"}`, image)
	exec := func(sql string, args ...any) {
		t.Helper()
		execHoldoutPlacement(t, ctx, pool, sql, args...)
	}
	var originalSetting string
	must(pool.QueryRow(ctx, `SELECT value FROM app_settings WHERE key=$1`, HoldoutsEnabledKey).Scan(&originalSetting))
	t.Cleanup(func() {
		ctx := context.Background()
		execHoldoutPlacement(t, ctx, pool, `UPDATE app_settings SET value=$1 WHERE key=$2`, originalSetting, HoldoutsEnabledKey)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM users WHERE id=$1`, owner)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
	})
	exec(`INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@holdout-retry.test")
	exec(`INSERT INTO forge_connections
		(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
		VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
	exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/retry','https://forge.test/g/retry','main',true)`, repo, conn)
	exec(`UPDATE app_settings SET value='true' WHERE key=$1`, HoldoutsEnabledKey)
	must(SetHoldoutImage(ctx, pool, owner, image, true))
	row, err := store.New(pool).CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: owner, RepoID: repo, IdempotencyKey: uuid.NewString(), IssueIid: 9,
		IssueDigest: fixedIssueDigest, BaseSha: strings.Repeat("a", 40), MaxTrials: 1,
		TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
	})
	must(err)
	t.Cleanup(func() {
		execHoldoutPlacement(t, context.Background(), pool, `DELETE FROM eval_holdout_attempts WHERE eval_id=$1`, row.ID)
	})

	svc := New(pool, nil, nil)
	attach := func(body string) HoldoutMetadata {
		t.Helper()
		out, err := svc.PutHoldout(ctx, owner, row.ID, strings.NewReader(body), box)
		must(err)
		return out
	}
	request := func(wantErr error) HoldoutMetadata {
		t.Helper()
		out, err := svc.RequestHoldoutVerification(ctx, owner, row.ID)
		if !errors.Is(err, wantErr) {
			t.Fatalf("verify error = %v, want %v", err, wantErr)
		}
		return out
	}
	wantCount := func(version int32, want int) {
		t.Helper()
		var count int
		must(pool.QueryRow(ctx, `SELECT verification_attempts FROM eval_holdouts WHERE eval_id=$1 AND version=$2`,
			row.ID, version).Scan(&count))
		if count != want {
			t.Fatalf("version %d used %d attempts, want %d", version, count, want)
		}
	}
	wantAttempt := func(out HoldoutMetadata, version int32, state string) uuid.UUID {
		t.Helper()
		if out.AttemptID == nil || out.Version != version || out.Verification != state {
			t.Fatalf("verify = %+v, want an attempt for version %d in %s", out, version, state)
		}
		return *out.AttemptID
	}
	makeActive := func(attempt uuid.UUID) {
		t.Helper()
		exec(`UPDATE eval_holdout_attempts SET state='active', run_id=$2, worker_id=$3,
			claim_generation=1, pod_uid='retry-test-pod' WHERE id=$1`, attempt, uuid.New(), uuid.New())
	}
	expire := func(attempt uuid.UUID) {
		t.Helper()
		exec(`UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()-interval '1 second' WHERE id=$1`, attempt)
	}

	version := attach(manifest).Version
	wantCount(version, 0)
	first := wantAttempt(request(nil), version, "pending")
	if replay := wantAttempt(request(nil), version, "pending"); replay != first {
		t.Fatalf("pending replay = %s, want %s", replay, first)
	}
	makeActive(first)
	expire(first)
	request(ErrHoldoutTeardown)
	wantCount(version, 1)
	exec(`UPDATE eval_holdout_attempts SET teardown_confirmed_at=clock_timestamp() WHERE id=$1`, first)

	second := wantAttempt(request(nil), version, "pending")
	if second == first {
		t.Fatal("retry reused first attempt")
	}
	wantCount(version, 2)
	expire(second)
	third := wantAttempt(request(nil), version, "pending")
	if third == first || third == second {
		t.Fatal("retry reused an earlier attempt")
	}
	makeActive(third)
	if replay := wantAttempt(request(nil), version, "active"); replay != third {
		t.Fatalf("active replay at the limit = %s, want %s", replay, third)
	}
	wantCount(version, 3)

	expire(third)
	request(ErrHoldoutTeardown)
	exec(`UPDATE eval_holdout_attempts SET teardown_confirmed_at=clock_timestamp() WHERE id=$1`, third)
	request(ErrHoldoutAttemptsExhausted)
	var remaining int
	must(pool.QueryRow(ctx, `SELECT count(*) FROM eval_holdout_attempts WHERE eval_id=$1 AND state='revoked'`, row.ID).Scan(&remaining))
	if remaining != 3 {
		t.Fatalf("revoked attempts = %d, want 3", remaining)
	}
	exec(`DELETE FROM eval_holdout_attempts WHERE eval_id=$1`, row.ID)
	request(ErrHoldoutAttemptsExhausted)
	wantCount(version, 3)

	replacement := attach(strings.Replace(manifest, "fixture", "replacement fixture", 1))
	if replacement.Version != version+1 || replacement.Verification != "unverified" {
		t.Fatalf("replacement = %+v, want unverified version %d", replacement, version+1)
	}
	wantCount(replacement.Version, 0)
	wantAttempt(request(nil), replacement.Version, "pending")
	wantCount(replacement.Version, 1)
	wantCount(version, 3)
}
