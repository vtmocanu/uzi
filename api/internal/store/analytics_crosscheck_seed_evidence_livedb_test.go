//go:build analyticsevidence

package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Issue #4898 (m3): the cross_check population the Reliability supporting_failures evidence needs.
// The evidence seed that TestAnalyticsPlanEvidenceLiveDB leaves behind carries judge and chat runs
// but no cross_check run, so the supporting statements would measure an empty kind. This step
// adds one, to the retained seed, in pure SQL and deterministically. A measurement harness, not a
// gate: compiled only with -tags analyticsevidence and run only with
// UZI_ANALYTICS_CROSSCHECK_SEED_EVIDENCE=1, against the throwaway database the store harness
// seeded with UZI_EVIDENCE_KEEP=1. Run it once per seed, on the seed container, BEFORE the seed is
// dumped for the base and candidate sides:
//
//	cd api && UZI_ANALYTICS_CROSSCHECK_SEED_EVIDENCE=1 UZI_TEST_DATABASE_URL=... \
//	  go test -tags analyticsevidence -count=1 -v -run TestAnalyticsCrossCheckSeedEvidenceLiveDB ./internal/store
//
// Optional environment: UZI_EVIDENCE_LOG (log path, appended).
//
// Before any write it proves the throwaway marker (uzi_test_harness.database_marker contains
// recovery-reset-v1), the retained seed (at least 100000 runs and the owner evid-0001@e2e) and that
// it has not run already: any existing cross_check run, or any run carrying one of its
// deterministic ids, fails the test and nothing is written. The insert is one transaction.
//
// What it adds (everything a function of the seed's rows and the literal instant 2026-11-20T12:00:00Z,
// never of now(), random() or a run id):
//   - targets: the seed's delivery runs (issue, task, self_improve, ci_fix, prompt) that have a repo
//     and a terminal status (completed, failed or cancelled), so no cross_check run points at a
//     queued or running target,
//     numbered by (created_at, repo path, owner email, kind, issue_iid, pipeline_id) and thinned to
//     an evenly spread subset by ordinal, sized so the total of cross_check runs is about the number
//     of judge runs in the seed;
//   - one cross_check run per picked target, and a second (a later round) for every fourth pick;
//     owner and repo are the target's, the harness is the opposite of the target's (the checker
//     family), report_only is true and budget_wall_seconds is set, as runs_kind_shape requires
//     (migration 00569);
//   - status: completed 58%, failed 27%, cancelled 15%; a failed run's fail_origin: plan_rejected
//     10%, base_diverged 7%, NULL 8%, agent_failure 40%, run_timeout 12%, worker_lost 8%,
//     rate_limited 5%, provisioning_failed 5%, credential_unavailable 5% (percent of the failed runs);
//   - 5% of the runs have a NULL finished_at (their ended instant is status_since);
//   - ids are md5('cc4898:' || pick || ':' || round)::uuid, where pick is the ordinal of the target
//     among the picks: the ids are a function of the seed's rows (their order and count), not of the
//     seed's generated run ids, so the same seed gives the same ids and a different seed may not.
//
// It ends with ANALYZE runs and logs the inserted counts by status and failure origin. Every result
// line starts with "CROSSCHECK-SEED".

const (
	ccSeedNowRFC = "2026-11-20T12:00:00Z"
	ccSeedPrefix = "CROSSCHECK-SEED "
	// ccSeedMinTargets is the fewest eligible targets the step accepts.
	ccSeedMinTargets = 1000
)

// ccSeedStatements run in one transaction on one connection (temp tables).
var ccSeedStatements = []string{
	// No setseed and no random(): every choice below is a hash or an ordinal of the seed's rows.
	`CREATE TEMP TABLE cc_target AS
	 SELECT row_number() OVER (ORDER BY r.created_at, p.path_with_namespace, u.email, r.kind, r.issue_iid, r.pipeline_id) AS ord,
	        r.id AS target_id, r.user_id, r.repo_id, r.created_at, r.harness
	 FROM runs r
	 JOIN repos p ON p.id = r.repo_id
	 JOIN users u ON u.id = r.user_id
	 WHERE r.kind IN ('issue', 'task', 'self_improve', 'ci_fix', 'prompt') AND r.repo_id IS NOT NULL
	   AND r.status IN ('completed', 'failed', 'cancelled')
	   AND u.email LIKE 'evid-%'`,
	// t = picked targets: with every fourth pick carrying a second run, t + t/4 is about the judge count.
	`CREATE TEMP TABLE cc_param AS
	 SELECT (SELECT count(*) FROM cc_target)::bigint AS m,
	        ((SELECT count(*) FROM runs WHERE kind = 'judge') * 4 / 5)::bigint AS t`,
	`CREATE TEMP TABLE cc_pick AS
	 SELECT row_number() OVER (ORDER BY c.ord) AS k, c.*
	 FROM cc_target c, cc_param p
	 WHERE (c.ord * p.t) / p.m > ((c.ord - 1) * p.t) / p.m`,
	`CREATE TEMP TABLE cc_row AS
	 SELECT pk.k, rnd, pk.target_id, pk.user_id, pk.repo_id, pk.created_at AS target_created_at, pk.harness AS target_harness,
	        (hashtext('cc4898:' || pk.k || ':' || rnd || ':s')::bigint & 2147483647) % 100 AS hs,
	        (hashtext('cc4898:' || pk.k || ':' || rnd || ':o')::bigint & 2147483647) % 100 AS ho,
	        (hashtext('cc4898:' || pk.k || ':' || rnd || ':t')::bigint & 2147483647) AS ht,
	        (hashtext('cc4898:' || pk.k || ':' || rnd || ':f')::bigint & 2147483647) % 100 AS hf
	 FROM cc_pick pk
	 CROSS JOIN LATERAL generate_series(1, CASE WHEN pk.k % 4 = 0 THEN 2 ELSE 1 END) rnd`,
	`CREATE TEMP TABLE cc_final AS
	 SELECT x.*,
	        GREATEST(x.created, LEAST(x.created + (60 + x.ht % 3600) * interval '1 second', TIMESTAMPTZ '` + ccSeedNowRFC + `' - interval '1 second')) AS ended
	 FROM (SELECT r.*,
	              CASE WHEN r.hs < 58 THEN 'completed' WHEN r.hs < 85 THEN 'failed' ELSE 'cancelled' END AS status,
	              CASE WHEN r.hs < 58 OR r.hs >= 85 THEN NULL
	                   WHEN r.ho < 10 THEN 'plan_rejected' WHEN r.ho < 17 THEN 'base_diverged' WHEN r.ho < 25 THEN NULL
	                   WHEN r.ho < 65 THEN 'agent_failure' WHEN r.ho < 77 THEN 'run_timeout' WHEN r.ho < 85 THEN 'worker_lost'
	                   WHEN r.ho < 90 THEN 'rate_limited' WHEN r.ho < 95 THEN 'provisioning_failed'
	                   ELSE 'credential_unavailable' END AS origin,
	              LEAST(r.target_created_at + (3 + r.ht % 40) * interval '1 minute' + (r.rnd - 1) * interval '2 hours',
	                    TIMESTAMPTZ '` + ccSeedNowRFC + `' - interval '1 minute') AS created
	       FROM cc_row r) x`,
	`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, created_at,
	                   finished_at, status_since, harness, fail_origin, target_run_id, report_only, budget_wall_seconds)
	 SELECT md5('cc4898:' || f.k || ':' || f.rnd)::uuid, f.user_id, f.repo_id, NULL, 't', 'd', f.status, 'cross_check', f.created,
	        CASE WHEN f.hf < 5 THEN NULL ELSE f.ended END, f.ended,
	        CASE WHEN f.target_harness = 'claude' THEN 'codex' ELSE 'claude' END,
	        f.origin, f.target_id, true, 900 + (f.ht / 7) % 2700
	 FROM cc_final f`,
}

func ccSeedScan(ctx context.Context, t *testing.T, conn *pgx.Conn, sql string, dst ...any) {
	t.Helper()
	if err := conn.QueryRow(ctx, sql, pgx.QueryExecModeSimpleProtocol).Scan(dst...); err != nil {
		t.Fatalf("query %.200q: %v", sql, err)
	}
}

func TestAnalyticsCrossCheckSeedEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_ANALYTICS_CROSSCHECK_SEED_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_CROSSCHECK_SEED_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Fatal("UZI_TEST_DATABASE_URL not set; the evidence harness needs the retained throwaway database")
	}
	ccSeedApply(t, dsn)
}

// ccSeedApply is the seed step itself, shared with TestAnalyticsEvidenceStatsCheckLiveDB (issue
// #4921), which applies it to the database it seeded in the same process.
func ccSeedApply(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	// The marker comes first: nothing below connects for writing, migrates or inserts until it holds.
	pmRequireThrowawayDB(ctx, t, dsn)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	var logFile *os.File
	if p := os.Getenv("UZI_EVIDENCE_LOG"); p != "" {
		logFile, err = os.OpenFile(filepath.Clean(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		t.Cleanup(func() { _ = logFile.Close() })
	}
	logf := func(format string, a ...any) {
		line := ccSeedPrefix + fmt.Sprintf(format, a...)
		if logFile != nil {
			_, _ = logFile.WriteString(line + "\n")
		}
		t.Log(line)
	}

	// Retained seed.
	var runs, owners, judges int64
	ccSeedScan(ctx, t, conn, `SELECT (SELECT count(*) FROM runs), (SELECT count(*) FROM users WHERE email = 'evid-0001@e2e'), (SELECT count(*) FROM runs WHERE kind = 'judge')`, &runs, &owners, &judges)
	if runs < 100000 {
		t.Fatalf("the evidence seed is absent (runs=%d); run the store harness first with UZI_EVIDENCE_KEEP=1", runs)
	}
	if owners != 1 {
		t.Fatalf("the retained evidence owner evid-0001@e2e is absent (count %d); run the store harness with UZI_EVIDENCE_KEEP=1", owners)
	}
	// Idempotent refusal: this step adds the only cross_check runs the seed carries.
	var existing, ours int64
	ccSeedScan(ctx, t, conn, `SELECT (SELECT count(*) FROM runs WHERE kind = 'cross_check'),
	  (SELECT count(*) FROM runs WHERE id IN (SELECT md5('cc4898:' || g || ':1')::uuid FROM generate_series(1, 100000) g))`, &existing, &ours)
	if existing != 0 || ours != 0 {
		t.Fatalf("refusing to run: the database already carries cross_check runs (%d, of which %d with this step's ids); the step runs once per seed", existing, ours)
	}
	var eligible int64
	ccSeedScan(ctx, t, conn, `SELECT count(*) FROM runs r JOIN users u ON u.id = r.user_id
	  WHERE r.kind IN ('issue', 'task', 'self_improve', 'ci_fix', 'prompt') AND r.repo_id IS NOT NULL
	    AND r.status IN ('completed', 'failed', 'cancelled') AND u.email LIKE 'evid-%'`, &eligible)
	if eligible < ccSeedMinTargets || judges == 0 {
		t.Fatalf("not enough seed to extend: %d eligible targets (need %d), %d judge runs", eligible, ccSeedMinTargets, judges)
	}
	logf("SETUP seed_runs=%d judge_runs=%d eligible_targets=%d instant=%s", runs, judges, eligible, ccSeedNowRFC)

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(context.Background())
		}
	}()
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = 0`, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatalf("statement_timeout: %v", err)
	}
	for _, s := range ccSeedStatements {
		if _, err := tx.Exec(ctx, s, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("exec %.120q: %v", s, err)
		}
	}
	var planned int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM cc_final`, pgx.QueryExecModeSimpleProtocol).Scan(&planned); err != nil {
		t.Fatalf("count planned: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	committed = true
	if _, err := conn.Exec(ctx, `ANALYZE runs`, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	var total, withNullFinish, repos, ownersN, topOwner, last30 int64
	ccSeedScan(ctx, t, conn, `SELECT count(*), count(*) FILTER (WHERE finished_at IS NULL), count(DISTINCT repo_id), count(DISTINCT user_id),
	       count(*) FILTER (WHERE user_id = (SELECT id FROM users WHERE email = 'evid-0001@e2e')),
	       count(*) FILTER (WHERE created_at >= TIMESTAMPTZ '`+ccSeedNowRFC+`' - interval '30 days')
	  FROM runs WHERE kind = 'cross_check'`, &total, &withNullFinish, &repos, &ownersN, &topOwner, &last30)
	if total != planned {
		t.Fatalf("inserted %d cross_check runs, planned %d", total, planned)
	}
	logf("INSERTED total=%d judge_runs=%d null_finished_at=%d repos=%d owners=%d top_owner=%d created_in_last_30d=%d", total, judges, withNullFinish, repos, ownersN, topOwner, last30)
	rows, err := conn.Query(ctx, `SELECT status, coalesce(fail_origin, 'NULL'), count(*), count(*) FILTER (WHERE finished_at IS NULL)
	  FROM runs WHERE kind = 'cross_check' GROUP BY 1, 2 ORDER BY 1, 2`, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		t.Fatalf("histogram: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status, origin string
		var n, nullFin int64
		if err := rows.Scan(&status, &origin, &n, &nullFin); err != nil {
			t.Fatalf("histogram scan: %v", err)
		}
		logf("INSERTED status=%s fail_origin=%s count=%d null_finished_at=%d", status, origin, n, nullFin)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("histogram rows: %v", err)
	}
}
