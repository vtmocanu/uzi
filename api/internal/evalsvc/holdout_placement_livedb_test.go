package evalsvc

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestReserveHoldoutPlacementLiveDB(t *testing.T) {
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
	image := "sha256:" + strings.ReplaceAll(owner.String()+uuid.NewString(), "-", "")
	base := strings.Repeat("a", 40)
	execHoldoutPlacement(t, ctx, pool, `INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`,
		owner, owner.String()+"@holdout.test")
	t.Cleanup(func() {
		ctx := context.Background()
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_attempts WHERE eval_id IN
			(SELECT id FROM evals WHERE owner_user_id=$1)`, owner)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM users WHERE id=$1`, owner)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_policy_generations WHERE policy_key=$1`, image)
	})
	execHoldoutPlacement(t, ctx, pool, `INSERT INTO forge_connections
		(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
		VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
	execHoldoutPlacement(t, ctx, pool, `INSERT INTO repos
		(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/eval','https://forge.test/g/eval','main',true)`, repo, conn)

	var originalSetting string
	if err := pool.QueryRow(ctx, `SELECT value FROM app_settings WHERE key=$1`, HoldoutsEnabledKey).Scan(&originalSetting); err != nil {
		t.Fatal(err)
	}
	pause, err := store.ReadInstanceIntakePause(ctx, store.New(pool))
	if err != nil || pause.RowMissing {
		t.Fatalf("expected seeded intake row, missing=%v err=%v", pause.RowMissing, err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		execHoldoutPlacement(t, ctx, pool, `UPDATE app_settings SET value=$1 WHERE key=$2`, originalSetting, HoldoutsEnabledKey)
		execHoldoutPlacement(t, ctx, pool, `UPDATE instance_intake_pause SET active=$1,since=$2 WHERE id`, pause.Active, pause.Since)
	})
	execHoldoutPlacement(t, ctx, pool, `UPDATE app_settings SET value='true' WHERE key=$1`, HoldoutsEnabledKey)
	execHoldoutPlacement(t, ctx, pool, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
	if err := SetHoldoutImage(ctx, pool, owner, image, true); err != nil {
		t.Fatal(err)
	}

	svc := New(pool, nil, nil)
	newAttempt := func(t *testing.T) (uuid.UUID, uuid.UUID) {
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
		execHoldoutPlacement(t, ctx, pool, `INSERT INTO eval_holdouts
			(eval_id,version,bundle_digest,image_digest,base_sha,ciphertext)
			VALUES ($1,1,$2,$3,$4,$5)`, row.ID, strings.Repeat("b", 64), image, base, []byte{1})
		if _, err := svc.RequestHoldoutVerification(ctx, owner, row.ID); err != nil {
			t.Fatalf("request verification: %v", err)
		}
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1`, row.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return row.ID, id
	}
	refuse := func(t *testing.T, id uuid.UUID, profile string, want error) {
		t.Helper()
		got, err := svc.ReserveHoldoutPlacement(t.Context(), id, profile)
		if !errors.Is(err, want) || got != (HoldoutPlacement{}) {
			t.Fatalf("placement=%+v err=%v, want zero placement and %v", got, err, want)
		}
	}
	countRuns := func(t *testing.T, want int) {
		t.Helper()
		var count int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM runs WHERE user_id=$1`, owner).Scan(&count); err != nil || count != want {
			t.Fatalf("run count=%d err=%v, want %d", count, err, want)
		}
	}

	t.Run("pause exact profile and concurrent restart replay", func(t *testing.T) {
		ctx := t.Context()
		evalID, id := newAttempt(t)
		refuse(t, id, HoldoutPlacementProfile+" ", ErrHoldoutUnavailable)
		execHoldoutPlacement(t, ctx, pool, `UPDATE instance_intake_pause SET active=true,since=now() WHERE id`)
		refuse(t, id, HoldoutPlacementProfile, ErrHoldoutIntakePaused)
		countRuns(t, 0)
		execHoldoutPlacement(t, ctx, pool, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)

		type result struct {
			placement HoldoutPlacement
			err       error
		}
		results := make(chan result, 2)
		for range 2 {
			go func() {
				out, err := New(pool, nil, nil).ReserveHoldoutPlacement(ctx, id, HoldoutPlacementProfile)
				results <- result{out, err}
			}()
		}
		first, second := <-results, <-results
		got := first.placement
		if first.err != nil || second.err != nil || got != second.placement {
			t.Fatalf("concurrent placements differ: %+v / %+v", first, second)
		}
		if got.AttemptID != id || got.OwnerID != owner || got.EvalID != evalID || got.RepoID != repo ||
			got.Version != 1 || got.ImageDigest != image || got.RunID == uuid.Nil || got.WorkerID == uuid.Nil ||
			got.DeadlineAt.IsZero() {
			t.Fatalf("invalid placement: %+v", got)
		}
		countRuns(t, 1)
		var reserved bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM eval_holdout_attempts a JOIN runs r ON r.id=a.run_id
			WHERE a.id=$1 AND a.state='pending' AND a.run_id=$2 AND a.worker_id=$3
			  AND a.pod_uid IS NULL AND a.claim_generation IS NULL AND a.deadline_at=$6
			  AND r.kind='eval_holdout' AND r.status='queued' AND r.issue_iid IS NULL
			  AND r.issue_description='' AND r.repo_id=$4 AND r.user_id=$5 AND r.worker_id IS NULL
			  AND NOT EXISTS (SELECT 1 FROM workers WHERE id=a.worker_id))`,
			id, got.RunID, got.WorkerID, repo, owner, got.DeadlineAt).Scan(&reserved)
		if err != nil || !reserved {
			t.Fatalf("expected durable pending placement, reserved=%v err=%v", reserved, err)
		}

		execHoldoutPlacement(t, ctx, pool, `UPDATE instance_intake_pause SET active=true,since=now() WHERE id`)
		replay, err := New(pool, nil, nil).ReserveHoldoutPlacement(ctx, id, HoldoutPlacementProfile)
		execHoldoutPlacement(t, ctx, pool, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
		if err != nil || replay != got {
			t.Fatalf("restart replay: %+v err=%v, want %+v", replay, err, got)
		}
		if err := svc.Delete(ctx, owner, evalID); !errors.Is(err, ErrHoldoutTeardown) {
			t.Fatalf("delete with reserved placement: %v", err)
		}
		refuse(t, id, HoldoutPlacementProfile, ErrHoldoutTeardown)
		var retained bool
		err = pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM eval_holdout_attempts WHERE id=$1 AND state='revoked'
			  AND delete_requested AND run_id=$2 AND worker_id=$3)`,
			id, got.RunID, got.WorkerID).Scan(&retained)
		if err != nil || !retained {
			t.Fatalf("deletion lost teardown coordinates, retained=%v err=%v", retained, err)
		}
		countRuns(t, 1)
	})

	t.Run("policy fences on fresh and reserved attempts", func(t *testing.T) {
		ctx := t.Context()
		freshEval, fresh := newAttempt(t)
		_, reserved := newAttempt(t)
		if _, err := svc.ReserveHoldoutPlacement(ctx, reserved, HoldoutPlacementProfile); err != nil {
			t.Fatal(err)
		}

		for _, fence := range []struct {
			name string
			sql  string
			undo string
			args []any
			want error
		}{
			{"disabled", `UPDATE app_settings SET value='false' WHERE key=$1`,
				`UPDATE app_settings SET value='true' WHERE key=$1`, []any{HoldoutsEnabledKey}, ErrHoldoutDisabled},
			{"allowlist", `DELETE FROM eval_holdout_images WHERE digest=$1`,
				`INSERT INTO eval_holdout_images(digest) VALUES ($1)`, []any{image}, ErrHoldoutImageDenied},
			{"instance generation", `UPDATE eval_holdout_attempts SET instance_generation=instance_generation+1 WHERE id IN ($1,$2)`,
				`UPDATE eval_holdout_attempts SET instance_generation=instance_generation-1 WHERE id IN ($1,$2)`,
				[]any{fresh, reserved}, ErrAdmissionChanged},
			{"image generation", `INSERT INTO eval_holdout_policy_generations(policy_key,generation) VALUES ($1,1)`,
				`DELETE FROM eval_holdout_policy_generations WHERE policy_key=$1`, []any{image}, ErrAdmissionChanged},
			{"deadline", `UPDATE eval_holdout_attempts SET deadline_at=now()-interval '1 second' WHERE id IN ($1,$2)`,
				`UPDATE eval_holdout_attempts SET deadline_at=now()+interval '3 minutes' WHERE id IN ($1,$2)`,
				[]any{fresh, reserved}, ErrAdmissionChanged},
		} {
			t.Run(fence.name, func(t *testing.T) {
				execHoldoutPlacement(t, t.Context(), pool, fence.sql, fence.args...)
				t.Cleanup(func() { execHoldoutPlacement(t, context.Background(), pool, fence.undo, fence.args...) })
				refuse(t, fresh, HoldoutPlacementProfile, fence.want)
				refuse(t, reserved, HoldoutPlacementProfile, fence.want)
				countRuns(t, 2)
			})
		}
		execHoldoutPlacement(t, ctx, pool, `INSERT INTO eval_holdouts (eval_id,version,bundle_digest,image_digest,base_sha,ciphertext)
			SELECT eval_id,version+1,bundle_digest,image_digest,base_sha,ciphertext FROM eval_holdouts WHERE eval_id=$1`, freshEval)
		refuse(t, fresh, HoldoutPlacementProfile, ErrAdmissionChanged)
		execHoldoutPlacement(t, ctx, pool, `UPDATE eval_holdouts SET ciphertext=NULL
			WHERE eval_id=(SELECT eval_id FROM eval_holdout_attempts WHERE id=$1)`, reserved)
		refuse(t, reserved, HoldoutPlacementProfile, ErrAdmissionChanged)
		countRuns(t, 2)
	})

	t.Run("removing and restoring image does not restore authority", func(t *testing.T) {
		ctx := t.Context()
		_, id := newAttempt(t)
		if _, err := svc.ReserveHoldoutPlacement(ctx, id, HoldoutPlacementProfile); err != nil {
			t.Fatal(err)
		}
		if err := SetHoldoutImage(ctx, pool, owner, image, false); err != nil {
			t.Fatal(err)
		}
		if err := SetHoldoutImage(ctx, pool, owner, image, true); err != nil {
			t.Fatal(err)
		}
		refuse(t, id, HoldoutPlacementProfile, ErrStateConflict)
		countRuns(t, 3)
	})

	t.Run("parent and run row contention returns a retryable refusal", func(t *testing.T) {
		_, id := newAttempt(t)
		contention := func(sql string, lockID uuid.UUID) {
			t.Helper()
			locked, err := pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = locked.Rollback(context.Background()) }()
			if _, err := locked.Exec(t.Context(), sql, lockID); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err = svc.ReserveHoldoutPlacement(ctx, id, HoldoutPlacementProfile)
			if !errors.Is(err, ErrHoldoutPlacementBusy) {
				t.Fatalf("expected retryable reservation result with a contended row, got %v", err)
			}
		}
		contention(`SELECT id FROM users WHERE id=$1 FOR UPDATE`, owner)
		contention(`SELECT id FROM repos WHERE id=$1 FOR UPDATE`, repo)
		placement, err := svc.ReserveHoldoutPlacement(t.Context(), id, HoldoutPlacementProfile)
		if err != nil {
			t.Fatal(err)
		}
		contention(`SELECT id FROM runs WHERE id=$1 FOR UPDATE`, placement.RunID)
	})
}

func execHoldoutPlacement(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}
