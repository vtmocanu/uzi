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

func TestEvalTrialDoesNotConsumeWorkerRunListLimitLiveDB(t *testing.T) {
	fx := newRollAffinityFixture(t)
	visible := uuid.New()
	mustExec(fx.ctx, t, fx.pool, `INSERT INTO runs (id, user_id, repo_id, kind, issue_title, issue_description, created_at)
		VALUES ($1, $2, $3, 'prompt', 'Visible run', '', now() - interval '1 hour')`, visible, fx.userID, fx.repoID)
	createAdmittedEvalTrial(t, fx)
	rows, err := fx.q.ListRunsForWorkerUser(fx.ctx, store.ListRunsForWorkerUserParams{
		UserID: fx.userID, Lim: 1,
	})
	if err != nil || len(rows) != 1 || rows[0].ID != visible {
		t.Fatalf("worker run list = %v, err = %v; want visible run %s", rows, err, visible)
	}
}

func TestEvalTrialEphemeralPlacementLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	optInEphemeral(fx)
	run := queuedEvalPlacementRun(fx)
	one := int32(1)
	old := hostedWorker(fx, wakeWorkerOpts{maxRuns: &one})
	fx.holdActive(old, 1)

	check := func(gap, saturated bool, claimable int64) {
		t.Helper()
		if got := gapRunIDsAt(fx)[run]; got != gap {
			t.Errorf("capability gap = %t, want %t", got, gap)
		}
		if got := saturationRunIDs(fx)[run]; got != saturated {
			t.Errorf("saturation demand = %t, want %t", got, saturated)
		}
		if got := claimableCount(fx, run, pgtype.Interval{Valid: true}); got != claimable {
			t.Errorf("claimable workers = %d, want %d", got, claimable)
		}
	}
	check(true, false, 0)

	capable := hostedWorker(fx, wakeWorkerOpts{protocol: []string{"eval_trial_v1"}, maxRuns: &one})
	check(false, false, 1)
	fx.holdActive(capable, 1)
	check(false, true, 0)
	// An available legacy worker cannot remove saturation for a trial.
	mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET max_concurrent_runs = NULL WHERE id = $1`, old)
	check(false, true, 0)
}

func TestEvalTrialWakeCapabilityLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	run := queuedEvalPlacementRun(fx)
	old := hostedWorker(fx, wakeWorkerOpts{protocol: []string{"eval_trial_v1"}})
	setHibernated(fx, old, "waking")
	replacement := hostedWorker(fx, wakeWorkerOpts{protocol: []string{"eval_trial_v1"}})
	setHibernated(fx, replacement, "hibernated")
	legacy := hostedWorker(fx, wakeWorkerOpts{})
	setHibernated(fx, legacy, "hibernated")
	if got := wakeDemandFor(fx, nil)[run]; got != old {
		t.Fatalf("initial wake target = %s, want %s", got, old)
	}
	_, err := fx.q.InsertHibernationWake(fx.ctx, store.InsertHibernationWakeParams{
		RunID: run, WorkerID: old, FirstWokenAt: planCrossCheckTime(time.Now()),
	})
	if err != nil {
		t.Fatal(err)
	}

	checkWake := func(want bool) {
		t.Helper()
		admitted, err := fx.q.HibernationWakeProvenanceAdmits(fx.ctx, store.HibernationWakeProvenanceAdmitsParams{RunID: run, WorkerID: old})
		if err != nil || admitted != want {
			t.Errorf("wake provenance admits = %t, err = %v, want %t", admitted, err, want)
		}
		suppressed, err := fx.q.HibernationWakeSuppresses(fx.ctx, store.HibernationWakeSuppressesParams{
			RunID: run, WakeTimeout: pgtype.Interval{Microseconds: int64(time.Minute / time.Microsecond), Valid: true},
		})
		if err != nil || suppressed != want {
			t.Errorf("wake suppresses provisioning = %t, err = %v, want %t", suppressed, err, want)
		}
		pending, err := fx.q.WorkerHasPendingWakeDemand(fx.ctx, old)
		if err != nil || pending != want {
			t.Errorf("worker has pending wake = %t, err = %v, want %t", pending, err, want)
		}
		waking, err := fx.q.RunHasWakingHibernationWake(fx.ctx, run)
		if err != nil || waking != want {
			t.Errorf("run has waking worker = %t, err = %v, want %t", waking, err, want)
		}
		stale, err := fx.q.ListStaleHibernationWakes(fx.ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, row := range stale {
			if row.RunID == run && row.WorkerID == old {
				found = true
			}
		}
		if found == want {
			t.Errorf("wake selected as stale = %t, want %t", found, !want)
		}
	}
	checkWake(true)
	if got := wakeDemandFor(fx, nil)[run]; got != uuid.Nil {
		t.Errorf("valid recorded wake allowed another demand for %s", got)
	}

	mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = '{}' WHERE id = $1`, old)
	checkWake(false)
	if got := wakeDemandFor(fx, nil)[run]; got != replacement {
		t.Errorf("wake target after capability loss = %s, want %s", got, replacement)
	}
	mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = '{}' WHERE id = $1`, replacement)
	if got := wakeDemandFor(fx, nil)[run]; got != uuid.Nil {
		t.Errorf("wake demand selected legacy worker %s", got)
	}
}

func queuedEvalPlacementRun(fx *fleetFixture) uuid.UUID {
	fx.t.Helper()
	run := fx.queuedRun()
	mustExec(fx.ctx, fx.t, fx.pool,
		`UPDATE runs SET kind = 'eval_trial', issue_iid = NULL, report_only = true, harness = 'claude',
		        required_capabilities = '{}', status_since = now() - interval '1 hour' WHERE id = $1`, run)
	return run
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

const evalsMigration = 562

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
	// Seed only columns present at migration 00562. Current generated trial
	// queries also select scan columns introduced by 00581.
	trial := store.EvalTrial{ID: uuid.New(), EvalID: uuid.New(), RunID: pgtype.UUID{Bytes: uuid.New(), Valid: true}}
	candidateID := uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO evals (id, owner_user_id, repo_id, idempotency_key, issue_iid,
		issue_title, issue_body, issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at)
		VALUES ($1,$2,$3,'catalog-fixture',42,'','',repeat('b',64),repeat('a',40),1,'{}','running',now())`,
		trial.EvalID, fx.userID, fx.repoID)
	mustExec(ctx, t, pool, `INSERT INTO eval_candidates (id, eval_id, label, harness, model, effort, trials)
		VALUES ($1,$2,'a','claude','fixture','medium',1)`, candidateID, trial.EvalID)
	mustExec(ctx, t, pool, `INSERT INTO runs (id,user_id,repo_id,kind,issue_title,issue_description,report_only)
		VALUES ($1,$2,$3,'eval_trial','','',true)`, trial.RunID, fx.userID, fx.repoID)
	mustExec(ctx, t, pool, `INSERT INTO eval_trials (id,eval_id,candidate_id,ordinal,base_sha,run_id,status)
		VALUES ($1,$2,$3,1,repeat('a',40),$4,'running')`, trial.ID, trial.EvalID, candidateID, trial.RunID)
	assertEvalSchemaChecks(t, ctx, pool, trial.EvalID)
	if _, err := pool.Exec(ctx, `UPDATE runs SET issue_iid = 42 WHERE id = $1`, trial.RunID); !isCheckViolation(err) {
		t.Fatalf("eval trial with live issue reference: %v", err)
	}
	started := time.Now().UTC().Truncate(time.Second)
	mustExec(ctx, t, pool, `UPDATE runs SET claimed_at = $2 WHERE id = $1`, trial.RunID, started)
	// Raw SQL: the sqlc StampEvalTrialDeadline tracks the head schema (eval_wall_extensions and
	// eval_trials.wall_extension_seconds), which this test's schema lacks. This is the 00562-era text.
	var stamped pgtype.Timestamptz
	err := pool.QueryRow(ctx, `UPDATE eval_trials t SET wall_deadline_at = COALESCE(t.wall_deadline_at,
			r.claimed_at + make_interval(secs => e.trial_wall_seconds))
		FROM runs r, evals e
		WHERE t.run_id = r.id AND e.id = t.eval_id AND t.run_id = $1
		  AND t.status = 'running' AND r.claimed_at IS NOT NULL
		RETURNING t.wall_deadline_at`, trial.RunID).Scan(&stamped)
	if err != nil || !stamped.Time.Equal(started.Add(2*time.Hour)) {
		t.Fatalf("stamp deadline: got %v, err=%v", stamped, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE eval_trials SET wall_deadline_at = NULL WHERE id = $1`, trial.ID); !isCheckViolation(err) {
		t.Fatalf("clearing an assigned deadline: %v", err)
	}

	if err := store.MigrateDownTo(ctx, dsn, evalsMigration-1); err == nil || !strings.Contains(err.Error(), "eval trial runs still exist") {
		t.Fatalf("Down with eval data: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE evals SET status = 'cancelled', finished_at = now() WHERE id = $1`, trial.EvalID)
	// Raw SQL: the sqlc DeleteEvalForOwner tracks the head schema (evals.paired), which this test's schema lacks.
	tag, err := pool.Exec(ctx, `DELETE FROM evals WHERE id = $1 AND owner_user_id = $2
		AND status IN ('draft', 'completed', 'cancelled', 'failed')`, trial.EvalID, fx.userID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("delete eval: rows=%d err=%v", tag.RowsAffected(), err)
	}
	var trialID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM eval_trials WHERE run_id=$1`, trial.RunID).Scan(&trialID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("trial must cascade with eval: %v", err)
	}
	if err := store.MigrateDownTo(ctx, dsn, evalsMigration-1); err == nil || !strings.Contains(err.Error(), "eval trial runs still exist") {
		t.Fatalf("Down with preserved run history: %v", err)
	}
	mustExec(ctx, t, pool, `DELETE FROM runs WHERE id = $1`, trial.RunID)
	draftID := uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
		issue_digest,base_sha,max_trials,admission_summary)
		VALUES ($1,$2,$3,'down-draft',42,'Fixture','',repeat('a',64),repeat('b',40),1,'{}')`, draftID, fx.userID, fx.repoID)
	if err := store.MigrateDownTo(ctx, dsn, evalsMigration-1); err == nil || !strings.Contains(err.Error(), "eval records still exist") {
		t.Fatalf("Down with draft-only data: %v", err)
	}
	mustExec(ctx, t, pool, `DELETE FROM evals WHERE id = $1`, draftID)
	if err := store.MigrateDownTo(ctx, dsn, evalsMigration-1); err != nil {
		t.Fatalf("Down after explicit deletion: %v", err)
	}
	var restored bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('evals') IS NULL AND to_regclass('eval_candidates') IS NULL
		AND to_regclass('eval_trials') IS NULL
		AND to_regprocedure('fn_eval_trial_immutable_deadline()') IS NULL
		AND to_regclass('module_user_data') IS NOT NULL
		AND 2 = (SELECT count(*) FROM pg_constraint WHERE conrelid = 'runs'::regclass
			AND conname IN ('runs_kind_check','runs_kind_shape') AND pg_get_constraintdef(oid) NOT LIKE '%eval_trial%')`).
		Scan(&restored); err != nil || !restored {
		t.Fatalf("Down did not restore catalog: restored=%t err=%v", restored, err)
	}
}

func assertEvalSchemaChecks(t *testing.T, ctx context.Context, pool *pgxpool.Pool, evalID uuid.UUID) {
	t.Helper()
	var legacy bool
	if err := pool.QueryRow(ctx, `SELECT trial_settings IS NULL AND failure_reason IS NULL
		FROM evals WHERE id = $1`, evalID).Scan(&legacy); err != nil || !legacy {
		t.Fatalf("legacy eval defaults: got %t, err=%v", legacy, err)
	}
	for _, invalid := range []string{`null`, `[]`, `{}`, `{"version":null}`, `{"version":"1"}`, `{"version":2}`} {
		_, err := pool.Exec(ctx, `UPDATE evals SET trial_settings = $2::jsonb WHERE id = $1`, evalID, invalid)
		if !isCheckViolation(err) {
			t.Fatalf("trial_settings %s: expected check violation, got %v", invalid, err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE evals SET max_trials = 2 WHERE id = $1`, evalID); !isCheckViolation(err) {
		t.Fatalf("repeated eval missing settings: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE evals SET trial_settings = '{"version":1}' WHERE id = $1`, evalID)
	if _, err := pool.Exec(ctx, `UPDATE evals SET failure_reason = 'example' WHERE id = $1`, evalID); !isCheckViolation(err) {
		t.Fatalf("non-failed eval with failure reason: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE evals SET status = 'failed', finished_at = now() WHERE id = $1`, evalID)
	mustExec(ctx, t, pool, `UPDATE evals SET failure_reason = 'example' WHERE id = $1`, evalID)
	mustExec(ctx, t, pool, `UPDATE evals SET status = 'running', finished_at = NULL,
		failure_reason = NULL, trial_settings = NULL WHERE id = $1`, evalID)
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
