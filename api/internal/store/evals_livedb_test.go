package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestClaimRunEvalTrialCapabilityLiveDB(t *testing.T) {
	fx := newRollAffinityFixture(t)
	legacy := fx.worker("legacy", 0, false)
	capable := fx.worker("eval-capable", 0, false)
	mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = ARRAY['eval_trial_v1'] WHERE id = $1`, capable)

	trial := createAdmittedEvalTrial(t, fx)
	now := time.Now()
	params := store.ClaimRunParams{
		UserID: fx.userID, WorkerID: pgU(legacy),
		HeartbeatCutoff: pgtype.Timestamptz{Time: now.Add(-time.Minute), Valid: true},
		AffinityCutoff:  pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true},
		SpreadCutoff:    pgtype.Timestamptz{Time: now.Add(-time.Minute), Valid: true},
		// Ordinary capability matching is disabled and the run has no requirements.
		WorkerProtocolCaps: []string{},
	}
	if _, err := fx.q.ClaimRun(fx.ctx, params); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("legacy claim: got %v, want no rows", err)
	}
	params.WorkerID = pgU(capable)
	if err := fx.pool.QueryRow(fx.ctx, `SELECT protocol_capabilities FROM workers WHERE id = $1`, capable).
		Scan(&params.WorkerProtocolCaps); err != nil {
		t.Fatal(err)
	}
	run, err := fx.q.ClaimRun(fx.ctx, params)
	if err != nil {
		t.Fatalf("claim by eval-capable worker: %v", err)
	}
	if run.ID != uuid.UUID(trial.RunID.Bytes) || run.Kind != runkind.EvalTrial ||
		run.IssueIid.Valid || !run.AutoApprove || !run.ReportOnly ||
		run.PlanCrossCheckRequired || run.PlanCrossCheckGated || run.CodeCrossCheckRequired {
		t.Fatalf("unexpected eval claim shape for run %s (kind %q)", run.ID, run.Kind)
	}
}

func createAdmittedEvalTrial(t *testing.T, fx *rollAffinityFixture) store.EvalTrial {
	t.Helper()
	ctx := fx.ctx
	tx, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := fx.q.WithTx(tx)
	if err := q.LockEvalOwner(ctx, fx.userID); err != nil {
		t.Fatal(err)
	}
	before, err := q.CountNonTerminalEvalsForOwner(ctx, fx.userID)
	if err != nil || before != 0 {
		t.Fatalf("initial owner capacity: count=%d err=%v", before, err)
	}
	eval, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: fx.userID, RepoID: fx.repoID, IdempotencyKey: "trial-fixture",
		IssueIid: 42, IssueTitle: "frozen title", IssueBody: "frozen body",
		IssueDigest: strings.Repeat("b", 64), BaseSha: strings.Repeat("a", 40),
		MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{
		EvalID: eval.ID, Label: "a", Harness: "claude", Model: "fixture-model", Effort: "medium", Trials: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	trial, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.ConfirmEval(ctx, store.ConfirmEvalParams{
		ID: eval.ID, OwnerUserID: fx.userID, Revision: eval.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	trial, err = q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trial.ID, OwnerUserID: fx.userID})
	if err != nil || !trial.RunID.Valid {
		t.Fatalf("admit trial: run=%v err=%v", trial.RunID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return trial
}

const evalsMigration = 560

func evalMigrationDB(t *testing.T) (context.Context, string, *pgxpool.Pool) {
	t.Helper()
	ctx, dsn := standIsolatedDB(t, "eval_migration_")
	if err := store.MigrateTo(ctx, dsn, evalsMigration-1); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, dsn, pool
}

func TestEvalsMigrationCatalogAndDownLiveDB(t *testing.T) {
	ctx, dsn, pool := evalMigrationDB(t)
	if err := store.MigrateTo(ctx, dsn, evalsMigration); err != nil {
		t.Fatal(err)
	}
	var tables int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace
		AND relkind = 'r' AND relname IN ('evals','eval_candidates','eval_trials')`).Scan(&tables); err != nil || tables != 3 {
		t.Fatalf("eval tables = %d, err=%v", tables, err)
	}
	var kindCheck, shapeCheck string
	if err := pool.QueryRow(ctx, `SELECT
		max(pg_get_constraintdef(oid)) FILTER (WHERE conname = 'runs_kind_check'),
		max(pg_get_constraintdef(oid)) FILTER (WHERE conname = 'runs_kind_shape')
		FROM pg_constraint WHERE conrelid = 'runs'::regclass`).Scan(&kindCheck, &shapeCheck); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(kindCheck, "'eval_trial'") || !strings.Contains(shapeCheck, "'eval_trial'") {
		t.Fatalf("missing eval_trial in run catalog checks")
	}

	fx := &rollAffinityFixture{t: t, ctx: ctx, pool: pool, q: store.New(pool), userID: uuid.New(), repoID: uuid.New()}
	connID := uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, fx.userID, fx.userID.String()+"@example.test")
	mustExec(ctx, t, pool, `INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		VALUES ($1, $2, 'gitlab', 'https://forge.example.test', 'bot', 1, $3)`, connID, fx.userID, []byte{1})
	mustExec(ctx, t, pool, `INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch)
		VALUES ($1, $2, 1, 'g/r', 'https://forge.example.test/g/r', 'main')`, fx.repoID, connID)
	trial := createAdmittedEvalTrial(t, fx)
	if _, err := pool.Exec(ctx, `UPDATE runs SET issue_iid = 42 WHERE id = $1`, trial.RunID); !isCheckViolation(err) {
		t.Fatalf("eval trial with live issue reference: %v", err)
	}
	started := time.Now().UTC().Truncate(time.Second)
	mustExec(ctx, t, pool, `UPDATE runs SET claimed_at = $2 WHERE id = $1`, trial.RunID, started)
	stamped, err := fx.q.StampEvalTrialDeadline(ctx, trial.RunID)
	if err != nil || !stamped.Time.Equal(started.Add(2*time.Hour)) {
		t.Fatalf("stamp deadline: got %v, err=%v", stamped, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE eval_trials SET deadline_at = NULL WHERE id = $1`, trial.ID); !isCheckViolation(err) {
		t.Fatalf("clearing an assigned deadline: %v", err)
	}

	if err := store.MigrateDownTo(ctx, dsn, evalsMigration-1); err == nil || !strings.Contains(err.Error(), "eval trial runs still exist") {
		t.Fatalf("Down with eval data: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE evals SET status = 'cancelled', finished_at = now() WHERE id = $1`, trial.EvalID)
	n, err := fx.q.DeleteEvalForOwner(ctx, store.DeleteEvalForOwnerParams{ID: trial.EvalID, OwnerUserID: fx.userID})
	if err != nil || n != 1 {
		t.Fatalf("delete eval: count=%d err=%v", n, err)
	}
	if _, err := fx.q.GetEvalTrialByRun(ctx, trial.RunID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("trial must cascade with eval: %v", err)
	}
	if err := store.MigrateDownTo(ctx, dsn, evalsMigration-1); err == nil || !strings.Contains(err.Error(), "eval trial runs still exist") {
		t.Fatalf("Down with preserved run history: %v", err)
	}
	mustExec(ctx, t, pool, `DELETE FROM runs WHERE id = $1`, trial.RunID)
	if err := store.MigrateDownTo(ctx, dsn, evalsMigration-1); err != nil {
		t.Fatalf("Down after explicit deletion: %v", err)
	}
	var restored bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('evals') IS NULL AND to_regclass('eval_candidates') IS NULL
		AND to_regclass('eval_trials') IS NULL
		AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'runs'::regclass
			AND conname IN ('runs_kind_check','runs_kind_shape') AND pg_get_constraintdef(oid) LIKE '%eval_trial%')`).
		Scan(&restored); err != nil || !restored {
		t.Fatalf("Down did not restore catalog: restored=%t err=%v", restored, err)
	}
}

func TestEvalsMigrationLockContentionLiveDB(t *testing.T) {
	ctx, dsn, pool := evalMigrationDB(t)
	assertTimeout := func(migrate func(context.Context) error) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `LOCK TABLE runs IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var pgErr *pgconn.PgError
		if err := migrate(bounded); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("expected PostgreSQL lock timeout (55P03), got %v", err)
		}
	}
	up := func(ctx context.Context) error { return store.MigrateTo(ctx, dsn, evalsMigration) }
	down := func(ctx context.Context) error { return store.MigrateDownTo(ctx, dsn, evalsMigration-1) }
	assertTimeout(up)
	if err := up(ctx); err != nil {
		t.Fatalf("Up after contention clears: %v", err)
	}
	assertTimeout(down)
	if err := down(ctx); err != nil {
		t.Fatalf("Down after contention clears: %v", err)
	}
}
