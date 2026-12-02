package store_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4918: migration run_recovery_wait_evidence creates the diagnostics-only evidence table of an
// adoption-refusal park, and its guarded upsert and owner read. Skipped unless UZI_TEST_DATABASE_URL
// points at a throwaway Postgres (./e2e/run-store-it.sh). Nothing here is a gate: no decision reads the
// table.

// rrweMigrationVersion finds the migration by its name suffix, never by a number that landing renumbers.
func rrweMigrationVersion(t *testing.T) int64 {
	t.Helper()
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_run_recovery_wait_evidence.sql") {
			var v int64
			if _, err := fmt.Sscanf(e.Name(), "%d_", &v); err != nil {
				t.Fatalf("parse the version of %s: %v", e.Name(), err)
			}
			return v
		}
	}
	t.Fatal("no migration named *_run_recovery_wait_evidence.sql")
	return 0
}

func rrweString(v string) *string { return &v }
func rrweInt(v int32) *int32      { return &v }

// rrweRow is the column form of one evidence row.
type rrweRow struct {
	count                                         int32
	reason                                        string
	commit, detector, rule, attribution, variable *string
	more                                          *int32
}

func rrweInsert(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, run uuid.UUID, r rrweRow) error {
	_, err := db.Exec(ctx, `INSERT INTO run_recovery_wait_evidence
		(run_id, recovery_wait_count, reason, finding_commit, finding_detector, finding_rule_id, finding_attribution, finding_variable, finding_more)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		run, r.count, r.reason, r.commit, r.detector, r.rule, r.attribution, r.variable, r.more)
	return err
}

// rrweEnv is a head-schema isolated database with one owner, another user and a repo.
type rrweEnv struct {
	ctx         context.Context
	dsn         string
	pool        *pgxpool.Pool
	q           *store.Queries
	user, other uuid.UUID
	repo        uuid.UUID
	iid         int64
}

func newRrweEnv(t *testing.T, prefix string) *rrweEnv {
	t.Helper()
	ctx, dsn := standIsolatedDB(t, prefix)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	e := &rrweEnv{ctx: ctx, dsn: dsn, pool: pool, q: store.New(pool), user: uuid.New(), other: uuid.New(), repo: uuid.New(), iid: 4918}
	conn := uuid.New()
	for _, u := range []uuid.UUID{e.user, e.other} {
		mustExec(ctx, t, pool, "INSERT INTO users(id,email,password_hash) VALUES($1,$2,'x')", u, u.String()+"@example.com")
	}
	mustExec(ctx, t, pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
 VALUES($1,$2,'github','https://example.com','bot',1,'x')`, conn, e.user)
	mustExec(ctx, t, pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch)
 VALUES($1,$2,1,'example/evidence','https://example.com/evidence','main')`, e.repo, conn)
	return e
}

// parkedRun inserts a run parked at retained_recovery_adoption_failed with the given detail and
// recovery_wait_count.
func (e *rrweEnv) parkedRun(t *testing.T, detail string, count int32) uuid.UUID {
	t.Helper()
	return e.runIn(t, "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString(detail), count)
}

func (e *rrweEnv) runIn(t *testing.T, status string, cause, detail *string, count int32) uuid.UUID {
	t.Helper()
	e.iid++
	id := uuid.New()
	mustExec(e.ctx, t, e.pool, `INSERT INTO runs(id,user_id,repo_id,kind,issue_iid,issue_title,issue_description,status,recovery_wait_cause,recovery_wait_detail,recovery_wait_count)
 VALUES($1,$2,$3,'issue',$4,'evidence','fixture',$5,$6,$7,$8)`, id, e.user, e.repo, e.iid, status, cause, detail, count)
	return id
}

func rrweParams(run uuid.UUID, stamp int32, r rrweRow) store.UpsertRunRecoveryWaitEvidenceParams {
	text := func(s *string) pgtype.Text {
		if s == nil {
			return pgtype.Text{}
		}
		return pgtype.Text{String: *s, Valid: true}
	}
	p := store.UpsertRunRecoveryWaitEvidenceParams{
		RunID: run, Stamp: stamp, Reason: r.reason,
		FindingCommit: text(r.commit), FindingDetector: text(r.detector), FindingRuleID: text(r.rule),
		FindingAttribution: text(r.attribution), FindingVariable: text(r.variable),
	}
	if r.more != nil {
		p.FindingMore = pgtype.Int4{Int32: *r.more, Valid: true}
	}
	return p
}

func rrweNullable(t pgtype.Text) string {
	if !t.Valid {
		return "<null>"
	}
	return t.String
}

const (
	rrweActive  = "secret_remediation_active"
	rrweUnknown = "remediation_proof_unknown"
)

// Both blocks of the migration begin by bounding their lock waits.
func TestRunRecoveryWaitEvidenceMigrationBoundsLockWaits(t *testing.T) {
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), "_run_recovery_wait_evidence.sql") {
			continue
		}
		b, err := os.ReadFile("migrations/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		text := string(b)
		// goose ignores a block's comments, so strip them and look at the first statement.
		for _, marker := range []string{"-- +goose Up", "-- +goose Down"} {
			i := strings.Index(text, marker)
			if i < 0 {
				t.Fatalf("%s has no %q block", e.Name(), marker)
			}
			block := text[i+len(marker):]
			first := ""
			for _, line := range strings.Split(block, "\n") {
				if s := strings.TrimSpace(line); s != "" && !strings.HasPrefix(s, "--") {
					first = s
					break
				}
			}
			if first != "SET LOCAL lock_timeout = '5s';" {
				t.Errorf("%s: the %q block starts with %q, want the lock_timeout statement", e.Name(), marker, first)
			}
		}
		if strings.Contains(text, "NO TRANSACTION") {
			t.Errorf("%s must be transactional", e.Name())
		}
		return
	}
	t.Fatal("no migration named *_run_recovery_wait_evidence.sql")
}

func TestRunRecoveryWaitEvidenceMigrationLiveDB(t *testing.T) {
	ctx, dsn := standIsolatedDB(t, "rrwe_migration_")
	n := rrweMigrationVersion(t)
	if err := store.MigrateTo(ctx, dsn, n-1); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	exists := func() bool {
		t.Helper()
		var reg *string
		if err := pool.QueryRow(ctx, "SELECT to_regclass('run_recovery_wait_evidence')::text").Scan(&reg); err != nil {
			t.Fatal(err)
		}
		return reg != nil
	}
	if exists() {
		t.Fatal("the table exists before its migration")
	}

	// A held lock on runs makes the Up fail after its 5s lock_timeout instead of queueing behind it.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, "LOCK TABLE runs IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	upErr := store.MigrateTo(ctx, dsn, n)
	if upErr == nil || !strings.Contains(upErr.Error(), "lock timeout") {
		t.Fatalf("Up under a held lock on runs = %v, want a lock timeout", upErr)
	}
	if d := time.Since(start); d < 4*time.Second || d > 30*time.Second {
		t.Fatalf("Up gave up after %v, want about the 5s lock_timeout", d)
	}
	_ = holder.Rollback(ctx)
	if exists() {
		t.Fatal("a failed Up left the table behind")
	}

	if err := store.MigrateTo(ctx, dsn, n); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if !exists() {
		t.Fatal("Up did not create the table")
	}

	// Shape: the primary key, the one foreign key (cascading, not deferrable) and every named CHECK.
	var pk, fkCount int
	var fkCascade, fkDeferrable bool
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE contype='p'), count(*) FILTER (WHERE contype='f'),
		COALESCE(bool_or(confdeltype='c') FILTER (WHERE contype='f'), false), COALESCE(bool_or(condeferrable) FILTER (WHERE contype='f'), false)
		FROM pg_constraint WHERE conrelid='run_recovery_wait_evidence'::regclass`).Scan(&pk, &fkCount, &fkCascade, &fkDeferrable); err != nil {
		t.Fatal(err)
	}
	if pk != 1 || fkCount != 1 || !fkCascade || fkDeferrable {
		t.Fatalf("pk=%d fk=%d cascade=%t deferrable=%t, want one primary key and one cascading non-deferrable foreign key", pk, fkCount, fkCascade, fkDeferrable)
	}
	rows, err := pool.Query(ctx, `SELECT conname FROM pg_constraint WHERE conrelid='run_recovery_wait_evidence'::regclass AND contype='c' ORDER BY conname`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if len(name) > 63 {
			t.Errorf("constraint name %q is over 63 bytes", name)
		}
		names = append(names, name)
	}
	rows.Close()
	if len(names) != len(rrweViolations()) {
		t.Fatalf("%d CHECK constraints %v, want one per fixture key", len(names), names)
	}

	// The foreign key cascades: deleting the run deletes its evidence.
	e := &rrweEnv{ctx: ctx, pool: pool, user: uuid.New(), repo: uuid.New(), iid: 1}
	conn := uuid.New()
	mustExec(ctx, t, pool, "INSERT INTO users(id,email,password_hash) VALUES($1,$2,'x')", e.user, e.user.String()+"@example.com")
	mustExec(ctx, t, pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
 VALUES($1,$2,'github','https://example.com','bot',1,'x')`, conn, e.user)
	mustExec(ctx, t, pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch)
 VALUES($1,$2,1,'example/cascade','https://example.com/cascade','main')`, e.repo, conn)
	run := e.parkedRun(t, rrweActive, 1)
	if err := rrweInsert(ctx, pool, run, rrweRow{count: 1, reason: "finding_on_source", commit: rrweString("0123456789ab")}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	mustExec(ctx, t, pool, "DELETE FROM runs WHERE id=$1", run)
	var left int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM run_recovery_wait_evidence WHERE run_id=$1", run).Scan(&left); err != nil || left != 0 {
		t.Fatalf("deleting the run left %d evidence row(s) (err %v), want 0", left, err)
	}

	// Down is lossy by design: it drops the table, and a held lock bounds its wait too.
	run = e.parkedRun(t, rrweActive, 1)
	if err := rrweInsert(ctx, pool, run, rrweRow{count: 1, reason: "finding_on_source"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	holder, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, "LOCK TABLE run_recovery_wait_evidence IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	downErr := store.MigrateDownTo(ctx, dsn, n-1)
	if downErr == nil || !strings.Contains(downErr.Error(), "lock timeout") {
		t.Fatalf("Down under a held lock = %v, want a lock timeout", downErr)
	}
	if d := time.Since(start); d < 4*time.Second || d > 30*time.Second {
		t.Fatalf("Down gave up after %v, want about the 5s lock_timeout", d)
	}
	_ = holder.Rollback(ctx)
	if !exists() {
		t.Fatal("a failed Down dropped the table")
	}
	if err := store.MigrateDownTo(ctx, dsn, n-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if exists() {
		t.Fatal("Down left the table behind")
	}
	if err := store.MigrateTo(ctx, dsn, n); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	var empty int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM run_recovery_wait_evidence").Scan(&empty); err != nil || empty != 0 {
		t.Fatalf("the re-created table holds %d row(s) (err %v), want 0", empty, err)
	}
}

// rrweValid is the column form of every record the validator accepts, one per detector kind.
func rrweValid() map[string]rrweRow {
	c := rrweString("0123456789ab")
	return map[string]rrweRow{
		"reason only, active":                      {count: 1, reason: "finding_on_source"},
		"reason only, proof unavailable":           {count: 1, reason: "proof_unavailable"},
		"gitleaks rule with detector commit":       {count: 1, reason: "finding_on_source", commit: c, detector: rrweString("gitleaks_rule"), rule: rrweString("generic-api-key"), attribution: rrweString("detector_commit"), more: rrweInt(3)},
		"run env with variable and object history": {count: 1, reason: "finding_on_source", commit: c, detector: rrweString("exact_value"), rule: rrweString("uzi-run-env"), attribution: rrweString("object_history"), variable: rrweString("MY_SECRET"), more: rrweInt(999)},
		"provider key at the scanned tip":          {count: 1, reason: "finding_on_source", commit: c, detector: rrweString("exact_value"), rule: rrweString("uzi-provider-key"), attribution: rrweString("scanned_tip")},
		"run env path change":                      {count: 1, reason: "finding_on_source", commit: c, detector: rrweString("exact_value"), rule: rrweString("uzi-run-env"), attribution: rrweString("path_change"), more: rrweInt(1)},
		"run env commit hit":                       {count: 7, reason: "finding_on_source", commit: c, detector: rrweString("exact_value"), rule: rrweString("uzi-run-env"), attribution: rrweString("commit_hit")},
		"restricted root, reachable":               {count: 1, reason: "restricted_root_reachable", commit: c},
		"restricted root, related tip":             {count: 1, reason: "restricted_root_on_related_tip", commit: c},
		"a 64 character rule id":                   {count: 1, reason: "finding_on_source", commit: c, detector: rrweString("gitleaks_rule"), rule: rrweString(strings.Repeat("a", 64)), attribution: rrweString("detector_commit")},
		"a 128 character variable":                 {count: 1, reason: "finding_on_source", commit: c, detector: rrweString("exact_value"), rule: rrweString("uzi-run-env"), attribution: rrweString("commit_hit"), variable: rrweString("_" + strings.Repeat("A", 127))},
	}
}

// rrweViolations maps each named CHECK to column rows that violate exactly that CHECK. The workersvc
// unit test TestRecoveryWaitEvidenceOfRejectsEveryCheckViolation holds the wire forms of the same
// violations for the validator.
func rrweViolations() map[string][]rrweRow {
	c := rrweString("0123456789ab")
	gl := func(rule, attribution string, more *int32, variable *string) rrweRow {
		return rrweRow{count: 1, reason: "finding_on_source", commit: c, detector: rrweString("gitleaks_rule"), rule: rrweString(rule), attribution: rrweString(attribution), more: more, variable: variable}
	}
	ex := func(rule, attribution string, variable *string) rrweRow {
		return rrweRow{count: 1, reason: "finding_on_source", commit: c, detector: rrweString("exact_value"), rule: rrweString(rule), attribution: rrweString(attribution), variable: variable}
	}
	withCommit := func(commit string) rrweRow {
		return rrweRow{count: 1, reason: "restricted_root_reachable", commit: rrweString(commit)}
	}
	return map[string][]rrweRow{
		"rrwe_count_check":  {{count: 0, reason: "finding_on_source"}, {count: -1, reason: "finding_on_source"}},
		"rrwe_reason_check": {{count: 1, reason: "other"}, {count: 1, reason: ""}},
		"rrwe_commit_check": {withCommit("0123456789AB"), withCommit("0123456789a"), withCommit("0123456789abc"), withCommit("0123456789ag"), withCommit("0123456789ab\n")},
		"rrwe_detector_check": {
			{count: 1, reason: "finding_on_source", commit: c, detector: rrweString("x"), rule: rrweString("generic-api-key"), attribution: rrweString("commit_hit")},
		},
		"rrwe_rule_id_check":     {gl("a b", "detector_commit", nil, nil), gl("", "detector_commit", nil, nil), gl(strings.Repeat("a", 65), "detector_commit", nil, nil)},
		"rrwe_attribution_check": {ex("uzi-run-env", "object_change", nil)},
		"rrwe_variable_check": {
			ex("uzi-run-env", "commit_hit", rrweString("my_secret")), ex("uzi-run-env", "commit_hit", rrweString("1A")),
			ex("uzi-run-env", "commit_hit", rrweString(strings.Repeat("A", 129))), ex("uzi-run-env", "commit_hit", rrweString("")),
		},
		"rrwe_more_check": {gl("generic-api-key", "detector_commit", rrweInt(0), nil), gl("generic-api-key", "detector_commit", rrweInt(1000), nil), gl("generic-api-key", "detector_commit", rrweInt(-1), nil)},
		"rrwe_proof_no_finding_check": {
			{count: 1, reason: "proof_unavailable", commit: c},
			{count: 1, reason: "proof_unavailable", commit: c, detector: rrweString("gitleaks_rule"), rule: rrweString("generic-api-key"), attribution: rrweString("detector_commit")},
		},
		"rrwe_commit_required_check": {
			{count: 1, reason: "finding_on_source", detector: rrweString("gitleaks_rule"), rule: rrweString("generic-api-key"), attribution: rrweString("detector_commit")},
			{count: 1, reason: "finding_on_source", detector: rrweString("exact_value"), rule: rrweString("uzi-run-env"), attribution: rrweString("commit_hit"), variable: rrweString("MY_SECRET")},
		},
		"rrwe_detector_group_check": {
			{count: 1, reason: "finding_on_source", commit: c, detector: rrweString("gitleaks_rule")},
			{count: 1, reason: "finding_on_source", commit: c, detector: rrweString("exact_value"), rule: rrweString("uzi-run-env")},
			{count: 1, reason: "finding_on_source", commit: c, rule: rrweString("generic-api-key"), attribution: rrweString("commit_hit")},
			{count: 1, reason: "finding_on_source", commit: c, attribution: rrweString("commit_hit")},
		},
		"rrwe_more_detector_check": {{count: 1, reason: "finding_on_source", commit: c, more: rrweInt(1)}},
		"rrwe_variable_rule_check": {
			gl("generic-api-key", "detector_commit", nil, rrweString("MY_SECRET")),
			ex("uzi-provider-key", "commit_hit", rrweString("MY_SECRET")),
			{count: 1, reason: "finding_on_source", commit: c, variable: rrweString("MY_SECRET")},
		},
		"rrwe_exact_value_rule_check": {ex("generic-api-key", "commit_hit", nil), gl("uzi-run-env", "detector_commit", nil, nil), gl("uzi-provider-key", "detector_commit", nil, nil)},
		"rrwe_detector_commit_check":  {ex("uzi-run-env", "detector_commit", nil), gl("generic-api-key", "path_change", nil, nil)},
	}
}

func TestRunRecoveryWaitEvidenceQueriesLiveDB(t *testing.T) {
	e := newRrweEnv(t, "rrwe_queries_")

	t.Run("every valid record is accepted", func(t *testing.T) {
		for name, row := range rrweValid() {
			run := e.parkedRun(t, rrweActive, row.count)
			if err := rrweInsert(e.ctx, e.pool, run, row); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("each CHECK refuses exactly its own violation", func(t *testing.T) {
		var constraints []string
		rows, err := e.pool.Query(e.ctx, `SELECT conname FROM pg_constraint WHERE conrelid='run_recovery_wait_evidence'::regclass AND contype='c'`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			constraints = append(constraints, n)
		}
		rows.Close()
		sort.Strings(constraints)
		violations := rrweViolations()
		for _, name := range constraints {
			if len(violations[name]) == 0 {
				t.Errorf("CHECK %s has no violating fixture", name)
			}
		}
		for name := range violations {
			if i := sort.SearchStrings(constraints, name); i == len(constraints) || constraints[i] != name {
				t.Errorf("fixture names CHECK %s, which the table does not define", name)
			}
		}
		for name, list := range violations {
			for i, row := range list {
				run := e.parkedRun(t, rrweActive, 1)
				err := rrweInsert(e.ctx, e.pool, run, row)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != name {
					t.Errorf("%s fixture %d: error %v, want SQLSTATE 23514 on %s", name, i, err, name)
					continue
				}
				// Drop only that CHECK inside a transaction: the same row must then insert, which proves
				// the fixture violated nothing else.
				tx, err := e.pool.Begin(e.ctx)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(e.ctx, "ALTER TABLE run_recovery_wait_evidence DROP CONSTRAINT "+name); err != nil {
					t.Fatal(err)
				}
				if err := rrweInsert(e.ctx, tx, run, row); err != nil {
					t.Errorf("%s fixture %d violates another CHECK as well: %v", name, i, err)
				}
				_ = tx.Rollback(e.ctx)
			}
		}
	})

	t.Run("the guarded upsert writes only for the paired current park", func(t *testing.T) {
		finding := rrweRow{reason: "finding_on_source", commit: rrweString("0123456789ab"), detector: rrweString("gitleaks_rule"), rule: rrweString("generic-api-key"), attribution: rrweString("detector_commit"), more: rrweInt(2)}
		upsert := func(run uuid.UUID, stamp int32, row rrweRow) int64 {
			t.Helper()
			n, err := e.q.UpsertRunRecoveryWaitEvidence(e.ctx, rrweParams(run, stamp, row))
			if err != nil {
				t.Fatalf("upsert: %v", err)
			}
			return n
		}
		stored := func(run uuid.UUID) (store.RunRecoveryWaitEvidence, error) {
			return e.q.GetRunRecoveryWaitEvidence(e.ctx, store.GetRunRecoveryWaitEvidenceParams{RunID: run, ViewerID: e.user})
		}
		cases := []struct {
			name          string
			status        string
			cause, detail *string
			count, stamp  int32
			reason        string
			want          int64
		}{
			{"the current park, active", "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString(rrweActive), 3, 3, "finding_on_source", 1},
			{"the current park, proof unknown", "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString(rrweUnknown), 3, 3, "proof_unavailable", 1},
			{"a stamp from an earlier park", "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString(rrweActive), 3, 2, "finding_on_source", 0},
			{"a stamp from a later park", "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString(rrweActive), 3, 4, "finding_on_source", 0},
			{"a run that is no longer parked", "queued", nil, nil, 3, 3, "finding_on_source", 0},
			{"a running run still carrying the old park columns", "running", rrweString("retained_recovery_adoption_failed"), rrweString(rrweActive), 3, 3, "finding_on_source", 0},
			{"another park cause", "recovery_wait", rrweString("retained_recovery_exhausted"), nil, 3, 3, "finding_on_source", 0},
			{"no park cause", "recovery_wait", nil, nil, 3, 3, "finding_on_source", 0},
			{"active reason with the proof-unknown detail", "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString(rrweUnknown), 3, 3, "finding_on_source", 0},
			{"restricted reason with the proof-unknown detail", "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString(rrweUnknown), 3, 3, "restricted_root_reachable", 0},
			{"proof reason with the active detail", "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString(rrweActive), 3, 3, "proof_unavailable", 0},
			{"no detail", "recovery_wait", rrweString("retained_recovery_adoption_failed"), nil, 3, 3, "finding_on_source", 0},
			{"a source_end_declined detail", "recovery_wait", rrweString("retained_recovery_adoption_failed"), rrweString("source_end_declined"), 3, 3, "finding_on_source", 0},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				run := e.runIn(t, c.status, c.cause, c.detail, c.count)
				row := finding
				row.reason = c.reason
				if c.reason == "proof_unavailable" {
					row = rrweRow{reason: c.reason}
				}
				if got := upsert(run, c.stamp, row); got != c.want {
					t.Fatalf("rows affected = %d, want %d", got, c.want)
				}
				_, err := stored(run)
				if c.want == 0 && !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("a refused write left a row: %v", err)
				}
				if c.want == 1 && err != nil {
					t.Fatalf("an accepted write left no row: %v", err)
				}
			})
		}

		t.Run("an unknown run matches nothing", func(t *testing.T) {
			if got := upsert(uuid.New(), 1, finding); got != 0 {
				t.Fatalf("rows affected = %d, want 0", got)
			}
		})

		t.Run("a read is bound to the viewer", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			upsert(run, 1, finding)
			if _, err := e.q.GetRunRecoveryWaitEvidence(e.ctx, store.GetRunRecoveryWaitEvidenceParams{RunID: run, ViewerID: e.other}); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("another user's read = %v, want ErrNoRows", err)
			}
			row, err := stored(run)
			if err != nil || row.RecoveryWaitCount != 1 || row.Reason != "finding_on_source" || rrweNullable(row.FindingRuleID) != "generic-api-key" || row.FindingMore.Int32 != 2 {
				t.Fatalf("the owner's read = (%+v, %v)", row, err)
			}
		})

		t.Run("a newer proof_unavailable overwrites an older finding and clears every finding column", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			full := rrweRow{reason: "finding_on_source", commit: rrweString("0123456789ab"), detector: rrweString("exact_value"), rule: rrweString("uzi-run-env"), attribution: rrweString("object_history"), more: rrweInt(5)}
			upsert(run, 1, full)
			mustExec(e.ctx, t, e.pool, "UPDATE runs SET recovery_wait_count=2, recovery_wait_detail=$2 WHERE id=$1", run, rrweUnknown)
			if got := upsert(run, 2, rrweRow{reason: "proof_unavailable"}); got != 1 {
				t.Fatalf("rows affected = %d, want 1", got)
			}
			row, err := stored(run)
			if err != nil {
				t.Fatal(err)
			}
			if row.RecoveryWaitCount != 2 || row.Reason != "proof_unavailable" {
				t.Fatalf("row = %+v, want stamp 2 and proof_unavailable", row)
			}
			for name, v := range map[string]pgtype.Text{"commit": row.FindingCommit, "detector": row.FindingDetector, "rule_id": row.FindingRuleID, "attribution": row.FindingAttribution, "variable": row.FindingVariable} {
				if v.Valid {
					t.Errorf("finding_%s = %q survived the newer proof_unavailable record", name, v.String)
				}
			}
			if row.FindingMore.Valid {
				t.Errorf("finding_more = %d survived", row.FindingMore.Int32)
			}
		})

		t.Run("a redelivery of the same stamp overwrites", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			upsert(run, 1, rrweRow{reason: "finding_on_source"})
			if got := upsert(run, 1, rrweRow{reason: "restricted_root_reachable", commit: rrweString("aaaaaaaaaaaa")}); got != 1 {
				t.Fatalf("rows affected = %d, want 1", got)
			}
			row, err := stored(run)
			if err != nil || row.Reason != "restricted_root_reachable" || rrweNullable(row.FindingCommit) != "aaaaaaaaaaaa" {
				t.Fatalf("row = (%+v, %v)", row, err)
			}
		})
	})

	t.Run("a variable is kept only when it names a secret receipt of the same run", func(t *testing.T) {
		receipt := func(run, owner uuid.UUID, name string, rev int, secret bool) {
			t.Helper()
			mustExec(e.ctx, t, e.pool, `INSERT INTO run_env_receipts (run_id,user_id,var_id,rev,scope,name,secret,first_claim_generation,last_claim_generation)
 VALUES ($1,$2,$3,$4,'repo',$5,$6,1,1)`, run, owner, uuid.New(), rev, name, secret)
		}
		runEnv := func(variable string) rrweRow {
			return rrweRow{reason: "finding_on_source", commit: rrweString("0123456789ab"), detector: rrweString("exact_value"), rule: rrweString("uzi-run-env"), attribution: rrweString("commit_hit"), variable: rrweString(variable)}
		}
		write := func(run uuid.UUID, row rrweRow) store.RunRecoveryWaitEvidence {
			t.Helper()
			n, err := e.q.UpsertRunRecoveryWaitEvidence(e.ctx, rrweParams(run, 1, row))
			if err != nil || n != 1 {
				t.Fatalf("upsert = (%d, %v), want one row written whatever the variable", n, err)
			}
			got, err := e.q.GetRunRecoveryWaitEvidence(e.ctx, store.GetRunRecoveryWaitEvidenceParams{RunID: run, ViewerID: e.user})
			if err != nil {
				t.Fatal(err)
			}
			return got
		}

		t.Run("a secret receipt of this run is kept", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			receipt(run, e.user, "MY_SECRET", 1, true)
			if got := write(run, runEnv("MY_SECRET")); rrweNullable(got.FindingVariable) != "MY_SECRET" {
				t.Fatalf("variable = %s, want MY_SECRET", rrweNullable(got.FindingVariable))
			}
		})
		t.Run("a retired secret version of this run is kept beside a plain current one", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			receipt(run, e.user, "MY_SECRET", 1, true)
			receipt(run, e.user, "MY_SECRET", 2, false)
			if got := write(run, runEnv("MY_SECRET")); rrweNullable(got.FindingVariable) != "MY_SECRET" {
				t.Fatalf("variable = %s, want MY_SECRET", rrweNullable(got.FindingVariable))
			}
		})
		t.Run("a plain variable of the same name is dropped and the rest is written", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			receipt(run, e.user, "MY_SECRET", 1, false)
			got := write(run, runEnv("MY_SECRET"))
			if got.FindingVariable.Valid || rrweNullable(got.FindingRuleID) != "uzi-run-env" || rrweNullable(got.FindingCommit) != "0123456789ab" {
				t.Fatalf("row = %+v, want the variable omitted and the finding kept", got)
			}
		})
		t.Run("another run's secret is dropped", func(t *testing.T) {
			run, other := e.parkedRun(t, rrweActive, 1), e.parkedRun(t, rrweActive, 1)
			receipt(other, e.user, "MY_SECRET", 1, true)
			if got := write(run, runEnv("MY_SECRET")); got.FindingVariable.Valid {
				t.Fatalf("variable = %q, want it omitted", got.FindingVariable.String)
			}
		})
		t.Run("a secret of another name is dropped", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			receipt(run, e.user, "OTHER_SECRET", 1, true)
			if got := write(run, runEnv("MY_SECRET")); got.FindingVariable.Valid {
				t.Fatalf("variable = %q, want it omitted", got.FindingVariable.String)
			}
		})
		t.Run("no receipt at all is dropped", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			if got := write(run, runEnv("MY_SECRET")); got.FindingVariable.Valid {
				t.Fatalf("variable = %q, want it omitted", got.FindingVariable.String)
			}
		})
		// The statement drops an AWS access-key-id shaped name itself, so a caller that skipped the
		// api's worker-input validator cannot store one even when the name is a secret receipt of this run. The
		// shapes are assembled at runtime so no token-shaped literal sits in source.
		for _, prefix := range []string{"AK", "AS"} {
			shaped := "MY_" + prefix + "IA" + "ABCDEFGHIJ" + "KLMNOP"
			t.Run("a secret receipt named with a "+prefix+"IA key shape is dropped and the rest is written", func(t *testing.T) {
				run := e.parkedRun(t, rrweActive, 1)
				receipt(run, e.user, shaped, 1, true)
				got := write(run, runEnv(shaped))
				if got.FindingVariable.Valid || rrweNullable(got.FindingRuleID) != "uzi-run-env" || rrweNullable(got.FindingCommit) != "0123456789ab" {
					t.Fatalf("row = %+v, want the variable omitted and the finding kept", got)
				}
			})
		}
		t.Run("a secret receipt whose name is one character short of a key shape is kept", func(t *testing.T) {
			near := "MY_AK" + "IA" + "ABCDEFGHIJ" + "KLMNO"
			run := e.parkedRun(t, rrweActive, 1)
			receipt(run, e.user, near, 1, true)
			if got := write(run, runEnv(near)); rrweNullable(got.FindingVariable) != near {
				t.Fatalf("variable = %q, want %q", rrweNullable(got.FindingVariable), near)
			}
		})
		t.Run("a variable on a rule other than uzi-run-env is dropped, never an error", func(t *testing.T) {
			run := e.parkedRun(t, rrweActive, 1)
			receipt(run, e.user, "MY_SECRET", 1, true)
			row := rrweRow{reason: "finding_on_source", commit: rrweString("0123456789ab"), detector: rrweString("gitleaks_rule"), rule: rrweString("generic-api-key"), attribution: rrweString("detector_commit"), variable: rrweString("MY_SECRET")}
			if got := write(run, row); got.FindingVariable.Valid {
				t.Fatalf("variable = %q, want it omitted", got.FindingVariable.String)
			}
		})
	})
}

// A write that lost a race to a newer park's write must update nothing. The older write is held
// inside its insert by a test-only trigger, the run is parked again, the newer write commits, and the
// older one then runs into the existing row.
func TestRunRecoveryWaitEvidenceMonotonicRaceLiveDB(t *testing.T) {
	e := newRrweEnv(t, "rrwe_race_")
	run := e.parkedRun(t, rrweActive, 1)

	// An advisory key unique to this run, wide enough that both halves of pg_locks' (classid, objid) are set.
	id := uuid.New()
	key := (int64(binary.BigEndian.Uint32(id[:4]))<<8 | int64(id[4])) + 1<<33
	suffix := strings.ReplaceAll(id.String(), "-", "")[:12]
	gate := "rrwe_race_gate_" + suffix
	mustExec(e.ctx, t, e.pool, fmt.Sprintf(`CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.run_id = '%[2]s' AND NEW.recovery_wait_count = 1 THEN
        PERFORM pg_advisory_xact_lock(%[3]d);
    END IF;
    RETURN NEW;
END
$$`, gate, run, key))
	mustExec(e.ctx, t, e.pool, fmt.Sprintf(`CREATE TRIGGER %[1]s BEFORE INSERT ON run_recovery_wait_evidence FOR EACH ROW EXECUTE FUNCTION %[1]s()`, gate))
	// Cleanups run last-in first-out: the registration below, which releases the lock and joins the
	// older write, is declared after this one so it runs BEFORE the trigger is dropped.
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+gate+" ON run_recovery_wait_evidence")
		_, _ = e.pool.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+gate+"()")
	})

	holder, err := e.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(e.ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
		holder.Release()
		t.Fatal(err)
	}
	var unlockOnce sync.Once
	unlock := func() {
		unlockOnce.Do(func() {
			var ok bool
			if err := holder.QueryRow(context.Background(), "SELECT pg_advisory_unlock($1)", key).Scan(&ok); err != nil || !ok {
				t.Errorf("unlock on the locking connection = (%t, %v), want true", ok, err)
			}
			holder.Release()
		})
	}

	var olderRows int64
	var olderErr error
	olderDone := make(chan struct{})
	olderConn, err := e.pool.Acquire(e.ctx)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		unlock()
		select {
		case <-olderDone:
		case <-time.After(30 * time.Second):
			t.Error("the older write never finished")
		}
		olderConn.Release()
	})
	olderRow := rrweRow{reason: "finding_on_source", commit: rrweString("111111111111"), detector: rrweString("gitleaks_rule"), rule: rrweString("generic-api-key"), attribution: rrweString("detector_commit")}
	go func() {
		defer close(olderDone)
		olderRows, olderErr = store.New(olderConn).UpsertRunRecoveryWaitEvidence(e.ctx, rrweParams(run, 1, olderRow))
	}()

	// The older write is inside its insert once its lock request is visible and ungranted.
	classID, objID := key>>32, key&0xffffffff
	deadline := time.Now().Add(20 * time.Second)
	for {
		var waiting int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted AND classid::bigint=$1 AND objid::bigint=$2`, classID, objID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case <-olderDone:
			t.Fatalf("the older write finished before the park moved on: rows=%d err=%v", olderRows, olderErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the older write never reached its insert")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Park again: the run's count moves to 2, and the newer park's write commits.
	mustExec(e.ctx, t, e.pool, "UPDATE runs SET recovery_wait_count=2 WHERE id=$1", run)
	newerRow := rrweRow{reason: "restricted_root_reachable", commit: rrweString("222222222222")}
	rows, err := e.q.UpsertRunRecoveryWaitEvidence(e.ctx, rrweParams(run, 2, newerRow))
	if err != nil || rows != 1 {
		t.Fatalf("the newer write = (%d, %v), want one row", rows, err)
	}

	unlock()
	select {
	case <-olderDone:
		if olderErr != nil || olderRows != 0 {
			t.Fatalf("the older write = (%d rows, %v), want (0, nil): a no-op", olderRows, olderErr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the older write did not finish after the lock was released")
	}

	got, err := e.q.GetRunRecoveryWaitEvidence(e.ctx, store.GetRunRecoveryWaitEvidenceParams{RunID: run, ViewerID: e.user})
	if err != nil {
		t.Fatal(err)
	}
	if got.RecoveryWaitCount != 2 || got.Reason != "restricted_root_reachable" || rrweNullable(got.FindingCommit) != "222222222222" || got.FindingDetector.Valid {
		t.Fatalf("row = %+v, want the newer park's stamp and finding untouched by the older write", got)
	}
}
