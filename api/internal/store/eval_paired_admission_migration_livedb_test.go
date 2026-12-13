package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	pairedIndexRequired          = "eval_trials_one_running_per_candidate_idx is missing, unusable or has the wrong definition; repair the concurrent index before retrying"
	pairedDownRefusedTwoRunning  = "refusing to roll back 00616: a paired eval has two running trials; cancel it or wait for its round to finish"
	pairedDownRefusedStoppedPeer = "refusing to roll back 00616: a stopped paired eval still has a running peer; wait for maintenance to cancel it or run uzi eval cancel"
	pairedDownRefusedCancelled   = "refusing to roll back 00616: a cancelled paired eval still has a running trial; settle the trial before retrying"
	pairedDownRefusedPairedDraft = "refusing to roll back 00616: an unconfirmed paired draft would lose its mode; delete it or confirm it first"
	pairedSequentialNotice       = "Each trial uses an ordinary run slot at normal priority."
)

// pairedStandResult is an isolated database migrated to just below the
// paired-admission index migration. baseline is the applied version read from
// goose, never computed as version-1, because renumbering can leave gaps.
type pairedStandResult struct {
	ctx          context.Context
	dsn          string
	version      int64
	indexVersion int64
	baseline     int64
	pool         *pgxpool.Pool
	ids          rollbackIDs
}

func pairedMigrationVersion(t *testing.T, suffix string) int64 {
	t.Helper()
	files, err := filepath.Glob("migrations/*_" + suffix)
	if err != nil || len(files) != 1 {
		t.Fatalf("paired admission migration %s: %v %v", suffix, files, err)
	}
	numeric, _, _ := strings.Cut(filepath.Base(files[0]), "_")
	version, err := strconv.ParseInt(numeric, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

func pairedStand(t *testing.T, prefix string) pairedStandResult {
	t.Helper()
	ctx, dsn := standIsolatedDB(t, prefix)
	version := pairedMigrationVersion(t, "eval_paired_admission.sql")
	indexVersion := pairedMigrationVersion(t, "eval_paired_candidate_idx.sql")
	if err := store.MigrateTo(ctx, dsn, indexVersion-1); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var baseline int64
	if err := pool.QueryRow(ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&baseline); err != nil {
		t.Fatal(err)
	}
	return pairedStandResult{ctx: ctx, dsn: dsn, version: version, indexVersion: indexVersion, baseline: baseline, pool: pool, ids: rollbackOwner(ctx, t, pool)}
}

type pairedSchemaFacts struct {
	applied      int64
	column       bool
	frozenTrig   bool
	gateTrig     bool
	perCandidate bool
	oldIndex     bool
	functions    int
}

func (s pairedStandResult) facts(t *testing.T) pairedSchemaFacts {
	t.Helper()
	var f pairedSchemaFacts
	if err := s.pool.QueryRow(s.ctx, `SELECT
		(SELECT max(version_id) FROM goose_db_version WHERE is_applied),
		EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema=current_schema() AND table_name='evals' AND column_name='paired'),
		EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='evals'::regclass AND tgname='evals_paired_frozen' AND NOT tgisinternal),
		EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='eval_trials'::regclass AND tgname='eval_trials_running_gate' AND NOT tgisinternal),
		to_regclass('eval_trials_one_running_per_candidate_idx') IS NOT NULL,
		to_regclass('eval_trials_one_running_idx') IS NOT NULL,
		(SELECT count(*) FROM pg_proc WHERE pronamespace=current_schema()::regnamespace
			AND proname IN ('fn_evals_paired_frozen','fn_eval_trials_running_gate'))`).Scan(
		&f.applied, &f.column, &f.frozenTrig, &f.gateTrig, &f.perCandidate, &f.oldIndex, &f.functions); err != nil {
		t.Fatal(err)
	}
	return f
}

// requireSchema asserts both paired migrations are either applied or absent,
// with the goose version recorded to match.
func (s pairedStandResult) requireSchema(t *testing.T, up bool) {
	t.Helper()
	f := s.facts(t)
	want := s.baseline
	if up {
		want = s.version
	}
	wantFunctions := 0
	if up {
		wantFunctions = 2
	}
	if f.applied != want || f.column != up || f.frozenTrig != up || f.gateTrig != up || f.perCandidate != up || f.oldIndex == up ||
		f.functions != wantFunctions {
		t.Fatalf("schema mismatch (want up=%t, version %d): %+v", up, want, f)
	}
}

func (s pairedStandResult) requireIndexStage(t *testing.T, hasIndex bool) {
	t.Helper()
	want := pairedSchemaFacts{applied: s.indexVersion, perCandidate: hasIndex, oldIndex: true}
	if got := s.facts(t); got != want {
		t.Fatalf("index stage schema = %+v, want %+v", got, want)
	}
}

type pairedEval struct {
	id, a, b uuid.UUID
}

// seedEval inserts an eval with candidates a and b. The paired column exists
// only once the paired admission migration is applied.
func (s pairedStandResult) seedEval(t *testing.T, paired bool, status, summary string) pairedEval {
	t.Helper()
	e := pairedEval{id: uuid.New(), a: uuid.New(), b: uuid.New()}
	columns, values := "", ""
	if paired {
		columns, values = ",paired", ",true"
	}
	finished, failure := "NULL", "NULL"
	if status == "failed" || status == "completed" || status == "cancelled" {
		finished = "now()"
	}
	if status == "failed" {
		failure = "'fixture'"
	}
	mustExec(s.ctx, t, s.pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
		issue_digest,base_sha,status,max_trials,trial_settings,admission_summary,failure_reason,finished_at`+columns+`)
		VALUES ($1,$2,$3,$4,1,'Fixture','',repeat('b',64),repeat('a',40),$5,4,'{"version":1}',$6::jsonb,`+failure+`,`+finished+values+`)`,
		e.id, s.ids.user, s.ids.repo, "paired-"+e.id.String(), status, summary)
	for _, c := range []struct {
		id    uuid.UUID
		label string
	}{{e.a, "a"}, {e.b, "b"}} {
		mustExec(s.ctx, t, s.pool, `INSERT INTO eval_candidates (id,eval_id,label,harness,model,effort,trials)
			VALUES ($1,$2,$3,'claude','m','high',2)`, c.id, e.id, c.label)
	}
	return e
}

func (s pairedStandResult) seedTrial(t *testing.T, e pairedEval, candidate uuid.UUID, ordinal int, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(s.ctx, t, s.pool, `INSERT INTO eval_trials (id,eval_id,candidate_id,ordinal,status,base_sha)
		VALUES ($1,$2,$3,$4,$5,repeat('a',40))`, id, e.id, candidate, ordinal, status)
	return id
}

func pairedPgError(t *testing.T, err error) *pgconn.PgError {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected a postgres error, got: %.300v", err)
	}
	return pgErr
}

func (s pairedStandResult) requireDownRefused(t *testing.T, message string) {
	t.Helper()
	err := store.MigrateDownTo(s.ctx, s.dsn, s.baseline)
	if err == nil || !strings.Contains(err.Error(), message) {
		t.Fatalf("Down was not refused with %q: %.400v", message, err)
	}
	s.requireSchema(t, true)
}

func TestEvalPairedAdmissionIndexGuardLiveDB(t *testing.T) {
	for _, state := range []string{"missing", "invalid", "wrong_keys", "wrong_predicate"} {
		t.Run(state, func(t *testing.T) {
			s := pairedStand(t, "evpaired_idx_")
			if err := store.MigrateTo(s.ctx, s.dsn, s.indexVersion); err != nil {
				t.Fatal(err)
			}
			s.requireIndexStage(t, true)
			mustExec(s.ctx, t, s.pool, `DROP INDEX eval_trials_one_running_per_candidate_idx`)
			switch state {
			case "invalid":
				// Two different evals can each have ordinal 1 running. A concurrent
				// unique build on ordinal alone fails and leaves an invalid index.
				for range 2 {
					e := s.seedEval(t, false, "running", `{}`)
					s.seedTrial(t, e, e.a, 1, "running")
				}
				_, err := s.pool.Exec(s.ctx, `CREATE UNIQUE INDEX CONCURRENTLY eval_trials_one_running_per_candidate_idx
					ON eval_trials (ordinal) WHERE status = 'running'`)
				if err == nil || pairedPgError(t, err).Code != "23505" {
					t.Fatalf("expected duplicate ordinals to leave an invalid index: %v", err)
				}
				var invalid bool
				if err := s.pool.QueryRow(s.ctx, `SELECT NOT indisvalid FROM pg_index
					WHERE indexrelid='eval_trials_one_running_per_candidate_idx'::regclass`).Scan(&invalid); err != nil || !invalid {
					t.Fatalf("expected an invalid index: invalid=%t err=%v", invalid, err)
				}
			case "wrong_keys":
				mustExec(s.ctx, t, s.pool, `CREATE UNIQUE INDEX eval_trials_one_running_per_candidate_idx
					ON eval_trials (candidate_id, eval_id) WHERE status = 'running'`)
			case "wrong_predicate":
				mustExec(s.ctx, t, s.pool, `CREATE UNIQUE INDEX eval_trials_one_running_per_candidate_idx
					ON eval_trials (eval_id, candidate_id)`)
			}
			if state == "wrong_keys" || state == "wrong_predicate" {
				var usable bool
				if err := s.pool.QueryRow(s.ctx, `SELECT indisvalid AND indisready AND indisunique FROM pg_index
					WHERE indexrelid='eval_trials_one_running_per_candidate_idx'::regclass`).Scan(&usable); err != nil || !usable {
					t.Fatalf("expected the wrong index to pass the readiness checks: usable=%t err=%v", usable, err)
				}
			}
			if err := store.MigrateTo(s.ctx, s.dsn, s.version); err == nil || !strings.Contains(err.Error(), pairedIndexRequired) {
				t.Fatalf("Up did not refuse the %s index: %v", state, err)
			}
			s.requireIndexStage(t, state != "missing")
			// Rolling back the index stage lets the next attempt rebuild it.
			if err := store.MigrateDownTo(s.ctx, s.dsn, s.baseline); err != nil {
				t.Fatal(err)
			}
			if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
				t.Fatal(err)
			}
			s.requireSchema(t, true)
		})
	}
}

func TestEvalPairedAdmissionMigrationLiveDB(t *testing.T) {
	t.Run("up_applied", func(t *testing.T) {
		s := pairedStand(t, "evpaired_up_")
		s.requireSchema(t, false)
		before := s.seedEval(t, false, "running", `{}`)
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		s.requireSchema(t, true)
		var paired bool
		if err := s.pool.QueryRow(s.ctx, `SELECT paired FROM evals WHERE id=$1`, before.id).Scan(&paired); err != nil || paired {
			t.Fatalf("existing eval must stay sequential: paired=%t err=%v", paired, err)
		}
		fresh := s.seedEval(t, false, "running", `{}`)
		if err := s.pool.QueryRow(s.ctx, `SELECT paired FROM evals WHERE id=$1`, fresh.id).Scan(&paired); err != nil || paired {
			t.Fatalf("paired must default to false: paired=%t err=%v", paired, err)
		}
		if err := store.MigrateDownTo(s.ctx, s.dsn, s.indexVersion); err != nil {
			t.Fatal(err)
		}
		s.requireIndexStage(t, true)
	})

	t.Run("mode_freeze", func(t *testing.T) {
		s := pairedStand(t, "evpaired_frz_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		sequential := s.seedEval(t, false, "running", `{}`)
		paired := s.seedEval(t, true, "running", `{}`)
		s.seedTrial(t, paired, paired.a, 1, "running")
		s.seedTrial(t, paired, paired.b, 1, "running")
		for name, e := range map[string]pairedEval{"sequential": sequential, "paired": paired} {
			_, err := s.pool.Exec(s.ctx, `UPDATE evals SET paired = NOT paired WHERE id=$1`, e.id)
			if err == nil || pairedPgError(t, err).Code != "55000" {
				t.Fatalf("%s eval: flipping paired must fail with 55000: %.300v", name, err)
			}
			if _, err := s.pool.Exec(s.ctx, `UPDATE evals SET paired = paired WHERE id=$1`, e.id); err != nil {
				t.Fatalf("%s eval: a no-op paired update must succeed: %.300v", name, err)
			}
		}
		var stored bool
		if err := s.pool.QueryRow(s.ctx, `SELECT paired FROM evals WHERE id=$1`, paired.id).Scan(&stored); err != nil || !stored {
			t.Fatalf("paired eval lost its mode: paired=%t err=%v", stored, err)
		}
	})

	t.Run("running_gate", func(t *testing.T) {
		s := pairedStand(t, "evpaired_gate_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		refuse := func(name string, err error, constraint string) {
			t.Helper()
			if err == nil {
				t.Fatalf("%s: second running trial was accepted", name)
			}
			pgErr := pairedPgError(t, err)
			if pgErr.Code != "23505" || pgErr.ConstraintName != constraint {
				t.Fatalf("%s: want 23505 on %s, got %s on %q", name, constraint, pgErr.Code, pgErr.ConstraintName)
			}
		}
		setRunning := func(id uuid.UUID) error {
			_, err := s.pool.Exec(s.ctx, `UPDATE eval_trials SET status='running' WHERE id=$1`, id)
			return err
		}

		sequential := s.seedEval(t, false, "running", `{}`)
		seqA1 := s.seedTrial(t, sequential, sequential.a, 1, "not_started")
		seqB1 := s.seedTrial(t, sequential, sequential.b, 1, "not_started")
		if err := setRunning(seqA1); err != nil {
			t.Fatal(err)
		}
		refuse("sequential same ordinal", setRunning(seqB1), "eval_trials_running_gate")

		paired := s.seedEval(t, true, "running", `{}`)
		a1 := s.seedTrial(t, paired, paired.a, 1, "not_started")
		b1 := s.seedTrial(t, paired, paired.b, 1, "not_started")
		a2 := s.seedTrial(t, paired, paired.a, 2, "not_started")
		b2 := s.seedTrial(t, paired, paired.b, 2, "not_started")
		if err := setRunning(a1); err != nil {
			t.Fatal(err)
		}
		if err := setRunning(b1); err != nil {
			t.Fatalf("paired eval must admit the same-ordinal peer: %.300v", err)
		}
		var peerStatus string
		if err := s.pool.QueryRow(s.ctx, `SELECT status FROM eval_trials WHERE id=$1`, b1).Scan(&peerStatus); err != nil || peerStatus != "running" {
			t.Fatalf("paired peer status = %q, err = %v, want running", peerStatus, err)
		}
		refuse("paired next ordinal, same candidate", setRunning(a2), "eval_trials_running_gate")
		refuse("paired next ordinal, other candidate", setRunning(b2), "eval_trials_running_gate")
		if _, err := s.pool.Exec(s.ctx, `UPDATE eval_trials SET status='cancelled', finished_at=now() WHERE id=$1`, b1); err != nil {
			t.Fatal(err)
		}
		refuse("paired different ordinal peer", setRunning(b2), "eval_trials_running_gate")

		// The per-candidate index is the floor beneath the trigger: with the
		// trigger off, a second running trial of one candidate still fails.
		mustExec(s.ctx, t, s.pool, `ALTER TABLE eval_trials DISABLE TRIGGER eval_trials_running_gate`)
		refuse("trigger disabled, same candidate", setRunning(a2), "eval_trials_one_running_per_candidate_idx")
	})

	t.Run("down_refused_two_running", func(t *testing.T) {
		s := pairedStand(t, "evpaired_d1_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		e := s.seedEval(t, true, "running", `{}`)
		s.seedTrial(t, e, e.a, 1, "running")
		s.seedTrial(t, e, e.b, 1, "running")
		s.requireDownRefused(t, pairedDownRefusedTwoRunning)
	})

	t.Run("down_refused_stopped_peer", func(t *testing.T) {
		s := pairedStand(t, "evpaired_d2_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		e := s.seedEval(t, true, "failed", `{}`)
		s.seedTrial(t, e, e.a, 1, "running")
		s.requireDownRefused(t, pairedDownRefusedStoppedPeer)
	})

	t.Run("down_refused_cancelled_with_running_trial", func(t *testing.T) {
		s := pairedStand(t, "evpaired_dcancel_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		e := s.seedEval(t, true, "running", `{}`)
		s.seedTrial(t, e, e.a, 1, "running")
		mustExec(s.ctx, t, s.pool, `UPDATE evals SET status='cancelled', finished_at=now() WHERE id=$1`, e.id)
		s.requireDownRefused(t, pairedDownRefusedCancelled)
	})

	t.Run("down_refused_paired_draft", func(t *testing.T) {
		s := pairedStand(t, "evpaired_d4_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		// A sequential draft must not be what blocks the Down.
		s.seedEval(t, false, "draft", `{}`)
		s.seedEval(t, true, "draft", `{}`)
		s.requireDownRefused(t, pairedDownRefusedPairedDraft)
	})

	t.Run("down_allowed_sequential_draft", func(t *testing.T) {
		s := pairedStand(t, "evpaired_d5_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		s.seedEval(t, false, "draft", `{}`)
		if err := store.MigrateDownTo(s.ctx, s.dsn, s.baseline); err != nil {
			t.Fatal(err)
		}
		s.requireSchema(t, false)
	})

	t.Run("down_succeeds_restores_old_index", func(t *testing.T) {
		s := pairedStand(t, "evpaired_d3_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		e := s.seedEval(t, true, "running", `{}`)
		a1 := s.seedTrial(t, e, e.a, 1, "not_started")
		b1 := s.seedTrial(t, e, e.b, 1, "not_started")
		if err := store.MigrateDownTo(s.ctx, s.dsn, s.baseline); err != nil {
			t.Fatal(err)
		}
		s.requireSchema(t, false)
		if _, err := s.pool.Exec(s.ctx, `UPDATE eval_trials SET status='running' WHERE id=$1`, a1); err != nil {
			t.Fatal(err)
		}
		_, err := s.pool.Exec(s.ctx, `UPDATE eval_trials SET status='running' WHERE id=$1`, b1)
		if err == nil {
			t.Fatal("second running trial was accepted after Down")
		}
		if pgErr := pairedPgError(t, err); pgErr.Code != "23505" || pgErr.ConstraintName != "eval_trials_one_running_idx" {
			t.Fatalf("want 23505 on eval_trials_one_running_idx, got %s on %q", pgErr.Code, pgErr.ConstraintName)
		}
	})

	t.Run("down_keeps_sequential_summary", func(t *testing.T) {
		s := pairedStand(t, "evpaired_sum_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		summary := `{"capacity_notice":"` + pairedSequentialNotice + `"}`
		e := s.seedEval(t, true, "running", summary)
		s.seedTrial(t, e, e.a, 1, "not_started")
		read := func() string {
			t.Helper()
			var text string
			if err := s.pool.QueryRow(s.ctx, `SELECT admission_summary::text FROM evals WHERE id=$1`, e.id).Scan(&text); err != nil {
				t.Fatal(err)
			}
			return text
		}
		before := read()
		if !strings.Contains(before, pairedSequentialNotice) || strings.Contains(strings.ToLower(before), "paired") {
			t.Fatalf("fixture summary must carry only the sequential notice: %.300s", before)
		}
		if err := store.MigrateDownTo(s.ctx, s.dsn, s.baseline); err != nil {
			t.Fatal(err)
		}
		s.requireSchema(t, false)
		if after := read(); after != before {
			t.Fatalf("Down changed the stored admission summary: %.300s", after)
		}
	})

	// contend holds ACCESS SHARE on eval_trials and a row lock on the eval from a
	// separate connection, runs migrate in the background, proves the migration
	// is waiting on its first lock statement, and expects the lock timeout.
	contend := func(t *testing.T, s pairedStandResult, evalID uuid.UUID, migrate func(context.Context) error) {
		t.Helper()
		blocker, err := pgx.Connect(s.ctx, s.dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = blocker.Close(s.ctx) }()
		tx, err := blocker.Begin(s.ctx)
		if err != nil {
			t.Fatal(err)
		}
		released := false
		release := func() {
			if !released {
				released = true
				_ = tx.Rollback(s.ctx)
			}
		}
		defer release()
		var n int
		if err := tx.QueryRow(s.ctx, `SELECT count(*) FROM eval_trials`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		var locked uuid.UUID
		if err := tx.QueryRow(s.ctx, `SELECT id FROM evals WHERE id=$1 FOR UPDATE`, evalID).Scan(&locked); err != nil {
			t.Fatal(err)
		}

		bounded, cancel := context.WithTimeout(s.ctx, 30*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- migrate(bounded) }()

		// Poll until the lock wait is visible or the migration returns first. The
		// 30 second context above bounds the loop through the migration itself.
		var waiting int
		var early error
		returned := false
		for waiting == 0 && !returned {
			if err := s.pool.QueryRow(s.ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
				  AND wait_event_type = 'Lock'
				  AND position('LOCK TABLE eval_trials, evals' in query) > 0
				  AND position('ALTER TABLE' in query) = 0`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting == 0 {
				select {
				case early = <-done:
					returned = true
				case <-time.After(50 * time.Millisecond):
				}
			}
		}
		if waiting == 0 {
			release()
			t.Fatalf("migration returned before any wait on its first LOCK TABLE statement was observed: %.300v", early)
		}
		var err2 error
		select {
		case err2 = <-done:
		case <-time.After(20 * time.Second):
			release()
			t.Fatal("migration did not time out on the lock")
		}
		if err2 == nil || pairedPgError(t, err2).Code != "55P03" {
			t.Fatalf("migration should fail with lock_not_available: %.300v", err2)
		}
	}

	t.Run("contention_up", func(t *testing.T) {
		s := pairedStand(t, "evpaired_cup_")
		e := s.seedEval(t, false, "running", `{}`)
		if err := store.MigrateTo(s.ctx, s.dsn, s.indexVersion); err != nil {
			t.Fatal(err)
		}
		contend(t, s, e.id, func(ctx context.Context) error { return store.MigrateTo(ctx, s.dsn, s.version) })
		s.requireIndexStage(t, true)
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatalf("migration after the blocker released: %.300v", err)
		}
		s.requireSchema(t, true)
	})

	t.Run("contention_down", func(t *testing.T) {
		s := pairedStand(t, "evpaired_cdn_")
		if err := store.MigrateTo(s.ctx, s.dsn, s.version); err != nil {
			t.Fatal(err)
		}
		e := s.seedEval(t, true, "running", `{}`)
		contend(t, s, e.id, func(ctx context.Context) error { return store.MigrateDownTo(ctx, s.dsn, s.baseline) })
		s.requireSchema(t, true)
		if err := store.MigrateDownTo(s.ctx, s.dsn, s.baseline); err != nil {
			t.Fatalf("Down after the blocker released: %.300v", err)
		}
		s.requireSchema(t, false)
	})
}
