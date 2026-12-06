package handler

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4957: the digest templates behind the PR history evidence harness's seed fingerprint
// (prhevFingerprint in analytics_pr_history_evidence_livedb_test.go, compiled only with
// -tags analyticsevidence). They live in this untagged file so the digest behaviour is covered by
// the ordinary live-DB test below; a base-revision evidence run must copy BOTH harness files into
// the base export.
//
// A digest is md5 over the per-row md5 of a jsonb array of explicit columns, ordered by the
// primary key. jsonb_build_array keeps NULL distinct from any string and keeps column boundaries
// (a concat_ws('|', ...) joins NULL away and cannot tell 'a|b' in one column from 'a' and 'b' in
// two). The column list is explicit so that a migration adding a column to a table does not look
// like seed drift, which row-to-text would.

// prfpRunsColumns is every column of the runs table that the analytics read statements in
// api/internal/store/queries/analytics.sql, analytics_capacity.sql, analytics_pr_outcomes.sql,
// analytics_precomputed.sql and analytics_quality.sql reference. It was derived by listing every
// alias those files bind to the runs table (r, ru, w, lead, t over runs, r3 and the unaliased FROM
// runs of the latest-failure and rework CTEs), collecting each column read through them, and
// intersecting with the runs columns of the generated store.Run model; aliases of other relations
// (repos r, run_usage_model_totals t, CTE rows) were excluded by reading each statement.
const prfpRunsColumns = `id, user_id, repo_id, issue_iid, issue_title, continued_issue_iid, ci_fix_mr_iid, ` +
	`mr_iid, mr_state, kind, harness, status, status_since, fail_origin, auto_approve, plan_md, ` +
	`plan_source, gate_revision, preserved_patch, requeue_count, iteration_count, limit_wait_count, ` +
	`cross_check_lane, target_run_id, created_at, first_started_at, finished_at`

// prfpDigestTmpl returns the digest statement for a table whose primary key is id; the %s verbs
// of the returned template take the relation name (a test constant, never user input).
func prfpDigestTmpl(cols string) string {
	return `SELECT COALESCE(md5(string_agg(` + prfpRowExpr(cols) + `, '' ORDER BY id)), '') FROM %s`
}

// prfpRowExpr is the per-row encoding of the listed columns.
func prfpRowExpr(cols string) string {
	return `md5(jsonb_build_array(` + cols + `)::text)`
}

var (
	prfpRunsDigestSQL        = prfpDigestTmpl(prfpRunsColumns)
	prfpReposDigestSQL       = prfpDigestTmpl(`id, connection_id`)
	prfpConnectionsDigestSQL = prfpDigestTmpl(`id, user_id`)
)

// prfpQuerier is the slice of *pgx.Conn and pgx.Tx the digest reads through.
type prfpQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// prfpDigest runs one digest template over the relation rel.
func prfpDigest(ctx context.Context, q prfpQuerier, tmpl, rel string) (string, error) {
	var d string
	if err := q.QueryRow(ctx, fmt.Sprintf(tmpl, rel)).Scan(&d); err != nil {
		return "", fmt.Errorf("digest of %s: %w", rel, err)
	}
	return d, nil
}

// prfpRelations names the runs, repos and forge connections relations the seed digests read.
type prfpRelations struct{ runs, repos, conns string }

// prfpSeedRelations are the real tables prhevFingerprint digests.
var prfpSeedRelations = prfpRelations{runs: "runs", repos: "repos", conns: "forge_connections"}

// prfpSeedDigests is the runs, repos and connections part of the seed fingerprint: prhevFingerprint
// calls it on prfpSeedRelations, and TestPRHistoryFingerprintRunsDigestLiveDB calls the same
// function on temp tables, so the control exercises the fingerprint's own entry point.
func prfpSeedDigests(ctx context.Context, q prfpQuerier, rel prfpRelations) (runs, repos, conns string, err error) {
	if runs, err = prfpDigest(ctx, q, prfpRunsDigestSQL, rel.runs); err != nil {
		return "", "", "", err
	}
	if repos, err = prfpDigest(ctx, q, prfpReposDigestSQL, rel.repos); err != nil {
		return "", "", "", err
	}
	if conns, err = prfpDigest(ctx, q, prfpConnectionsDigestSQL, rel.conns); err != nil {
		return "", "", "", err
	}
	return runs, repos, conns, nil
}

// prfpRun is one synthetic run row.
type prfpRun struct {
	id, user, repo uuid.UUID
	mr             *int64
	finished       time.Time
}

func prfpInsert(ctx context.Context, tx pgx.Tx, rel string, r prfpRun) error {
	created := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	_, err := tx.Exec(ctx, `INSERT INTO `+rel+` (id, user_id, repo_id, issue_title, issue_description, kind, status, harness, mr_iid, created_at, first_started_at, finished_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 't', 'd', 'issue', 'completed', 'claude', $4, $5, $5, $6)`,
		r.id.String(), r.user.String(), r.repo.String(), r.mr, created, r.finished)
	if err != nil {
		return fmt.Errorf("insert into %s: %w", rel, err)
	}
	return nil
}

// TestPRHistoryFingerprintRunsDigestLiveDB proves, through prfpSeedDigests on temp tables, that the
// runs digest sees a change the old heavy-repo-only expression missed, that the repos and
// connections digests move with the scoping columns, that the digest does not depend on insertion
// order, and that the row encoding keeps NULL and delimiters distinct. store.Migrate first applies
// any pending migrations to the database under test (as every live-DB test does); after that, every
// write is to temp tables inside one transaction that is rolled back.
func TestPRHistoryFingerprintRunsDigestLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via ./e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(ctx) })
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range []string{
		`SET LOCAL TimeZone = 'UTC'`,
		`CREATE TEMP TABLE prfp_runs (LIKE runs INCLUDING DEFAULTS) ON COMMIT DROP`,
		`CREATE TEMP TABLE prfp_nulls (LIKE runs INCLUDING DEFAULTS) ON COMMIT DROP`,
		// The repos and connections digests read only these columns.
		`CREATE TEMP TABLE prfp_repos (id uuid PRIMARY KEY, connection_id uuid NOT NULL) ON COMMIT DROP`,
		`CREATE TEMP TABLE prfp_conns (id uuid PRIMARY KEY, user_id uuid NOT NULL) ON COMMIT DROP`,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	rels := prfpRelations{runs: "prfp_runs", repos: "prfp_repos", conns: "prfp_conns"}
	seed := func() (runs, repos, conns string) {
		t.Helper()
		runs, repos, conns, err := prfpSeedDigests(ctx, tx, rels)
		if err != nil {
			t.Fatal(err)
		}
		return runs, repos, conns
	}
	digest := func() string {
		t.Helper()
		d, _, _ := seed()
		return d
	}

	// The fingerprint's own relations are valid inputs to the same entry point (read only).
	if _, _, _, err := prfpSeedDigests(ctx, tx, prfpSeedRelations); err != nil {
		t.Fatal(err)
	}

	// Scoping columns: moving a repo to another connection, or a connection to another user, must
	// move the repos or connections digest and leave the others alone.
	conn1, conn2, owner1, owner2, repo1 := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO prfp_conns (id, user_id) VALUES ($1::uuid, $2::uuid), ($3::uuid, $4::uuid)`, []any{conn1.String(), owner1.String(), conn2.String(), owner1.String()}},
		{`INSERT INTO prfp_repos (id, connection_id) VALUES ($1::uuid, $2::uuid)`, []any{repo1.String(), conn1.String()}},
	} {
		if _, err := tx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("scoping fixture: %v", err)
		}
	}
	r0, p0, c0 := seed()
	if _, err := tx.Exec(ctx, `UPDATE prfp_repos SET connection_id = $1::uuid WHERE id = $2::uuid`, conn2.String(), repo1.String()); err != nil {
		t.Fatalf("move repo: %v", err)
	}
	r1, p1, c1 := seed()
	if p1 == p0 || r1 != r0 || c1 != c0 {
		t.Fatalf("moving a repo to another connection: repos digest changed=%v (want true), runs changed=%v, connections changed=%v (want false)", p1 != p0, r1 != r0, c1 != c0)
	}
	if _, err := tx.Exec(ctx, `UPDATE prfp_conns SET user_id = $1::uuid WHERE id = $2::uuid`, owner2.String(), conn2.String()); err != nil {
		t.Fatalf("move connection: %v", err)
	}
	r2, p2, c2 := seed()
	if c2 == c1 || r2 != r1 || p2 != p1 {
		t.Fatalf("moving a connection to another user: connections digest changed=%v (want true), runs changed=%v, repos changed=%v (want false)", c2 != c1, r2 != r1, p2 != p1)
	}

	// Drift on a run outside the heavy repo: the new digest must move, the old one must not.
	heavy, other, user := uuid.New(), uuid.New(), uuid.New()
	end := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	mr := int64(7)
	for _, r := range []prfpRun{
		{id: uuid.New(), user: user, repo: heavy, mr: &mr, finished: end},
		{id: uuid.New(), user: user, repo: other, mr: &mr, finished: end.Add(time.Hour)},
	} {
		if err := prfpInsert(ctx, tx, "prfp_runs", r); err != nil {
			t.Fatal(err)
		}
	}
	oldExpr := func() string {
		t.Helper()
		var d string
		q := `SELECT COALESCE(md5(string_agg(concat_ws('|', r.user_id, r.repo_id, r.mr_iid, r.kind, r.status, r.created_at, r.finished_at), ',' ORDER BY r.finished_at)), '')
			FROM prfp_runs r WHERE r.repo_id = '` + heavy.String() + `'`
		if err := tx.QueryRow(ctx, q).Scan(&d); err != nil {
			t.Fatalf("old expression: %v", err)
		}
		return d
	}
	d0, o0 := digest(), oldExpr()
	if _, err := tx.Exec(ctx, `UPDATE prfp_runs SET finished_at = finished_at + interval '1 second' WHERE repo_id = $1::uuid`, other.String()); err != nil {
		t.Fatalf("update: %v", err)
	}
	d1, o1 := digest(), oldExpr()
	if d1 == d0 {
		t.Fatalf("runs digest did not change after finished_at moved on a non-heavy run: %s", d0)
	}
	if o1 != o0 {
		t.Fatalf("the old heavy-repo expression changed (%s -> %s), so this case no longer shows the gap the digest closes", o0, o1)
	}

	// Encoding: concat_ws collapses NULL and delimiters; the shared row encoding must not.
	var oldN, newN int
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT concat_ws('|', a, b)), count(DISTINCT `+prfpRowExpr("a, b")+`)
		FROM (VALUES (NULL::text, 'a|b'), ('a', 'b')) v(a, b)`).Scan(&oldN, &newN); err != nil {
		t.Fatalf("encoding probe: %v", err)
	}
	if oldN != 1 || newN != 2 {
		t.Fatalf("encoding probe: old encodings distinct=%d (want 1, the collision), new distinct=%d (want 2)", oldN, newN)
	}
	// The same on real runs columns: two rows identical (same id) except mr_iid NULL versus set.
	nullID := uuid.New()
	other7 := int64(5)
	for _, m := range []*int64{nil, &other7} {
		if err := prfpInsert(ctx, tx, "prfp_nulls", prfpRun{id: nullID, user: user, repo: other, mr: m, finished: end}); err != nil {
			t.Fatal(err)
		}
	}
	var rowN int
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT `+prfpRowExpr(prfpRunsColumns)+`) FROM prfp_nulls`).Scan(&rowN); err != nil {
		t.Fatalf("null row probe: %v", err)
	}
	if rowN != 2 {
		t.Fatalf("rows differing only in mr_iid NULL versus %d encode to %d distinct values, want 2", other7, rowN)
	}

	// Ordering: ties on finished_at and insertion order must not change the digest.
	if _, err := tx.Exec(ctx, `TRUNCATE prfp_runs`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	rows := []prfpRun{
		{id: uuid.MustParse("00000000-0000-0000-0000-00000000000a"), user: user, repo: heavy, mr: &mr, finished: end},
		{id: uuid.MustParse("00000000-0000-0000-0000-00000000000b"), user: user, repo: heavy, mr: &mr, finished: end.Add(time.Hour)},
		{id: uuid.MustParse("00000000-0000-0000-0000-00000000000c"), user: user, repo: other, mr: nil, finished: end.Add(time.Hour)},
	}
	for _, r := range rows {
		if err := prfpInsert(ctx, tx, "prfp_runs", r); err != nil {
			t.Fatal(err)
		}
	}
	fwd := digest()
	if _, err := tx.Exec(ctx, `TRUNCATE prfp_runs`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if err := prfpInsert(ctx, tx, "prfp_runs", rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	if rev := digest(); fwd == "" || rev != fwd {
		t.Fatalf("digest depends on insertion order or is empty: forward %q, reverse %q", fwd, rev)
	}
}
