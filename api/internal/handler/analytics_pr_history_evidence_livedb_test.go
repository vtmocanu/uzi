//go:build analyticsevidence

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/runkind"
)

// Issue #4892: resource measurement of the PR merge and close history reader (PRD 4892 sections 4
// and 5) through the real router, on the PRD #4684 evidence seed plus a PR history seed written by
// TestAnalyticsPRHistorySeedEvidenceLiveDB. A measurement harness, not a gate: compiled only with
// -tags analyticsevidence, run only with UZI_ANALYTICS_PR_HISTORY_EVIDENCE=1, and refused unless
// the database carries the throwaway marker row (e2e/test-database-marker.sql).
//
// This file uses only handler and test-fixture APIs that exist unchanged before the PR outcomes
// reader (the router, anFixture, cliMintJWT, cookieReqPrepared, runkind) and decodes every
// response generically, so the same file compiles and runs against the base revision and the
// candidate. The base run times what the Spend, Quality and Flow requests cost WITHOUT the
// reader; the candidate run adds UZI_PRH_EXPECT_OUTCOMES=1.
//
// Order (one throwaway database, one seed, then any number of timing runs):
//
//  1. the PRD #4684 store seed: cd api && UZI_TEST_DATABASE_URL=... UZI_ANALYTICS_PLAN_EVIDENCE=1 \
//     UZI_EVIDENCE_KEEP=1 UZI_EVIDENCE_SPEND=0 UZI_EVIDENCE_RELIABILITY=0 UZI_EVIDENCE_QUALITY_SEED=1 \
//     go test -tags analyticsevidence -count=1 -v -timeout 50m -run '^TestAnalyticsPlanEvidenceLiveDB$' ./internal/store
//  2. the history seed (refuses a second run):
//     UZI_ANALYTICS_PR_HISTORY_EVIDENCE=1 UZI_TEST_DATABASE_URL=... UZI_EVIDENCE_LOG=/abs/log \
//     go test -tags analyticsevidence -count=1 -v -timeout 50m -run '^TestAnalyticsPRHistorySeedEvidenceLiveDB$' ./internal/handler
//     It prints "PRH-SEED FINGERPRINT <value>".
//  3. the timing, on the base export and on the candidate, with the same value:
//     UZI_ANALYTICS_PR_HISTORY_EVIDENCE=1 UZI_PR_HISTORY_FINGERPRINT=<value> UZI_PRH_LABEL=cand \
//     UZI_PRH_EXPECT_OUTCOMES=1 go test -tags analyticsevidence -count=1 -v -timeout 55m \
//     -run '^TestAnalyticsPRHistoryReadsEvidenceLiveDB$' ./internal/handler
//
// Fingerprint provenance: a fingerprint counts only if TestAnalyticsPRHistorySeedEvidenceLiveDB
// printed it on a freshly seeded throwaway database. A retained database of unknown provenance is
// re-seeded, never re-fingerprinted (fingerprinting what is there would only certify it to itself).
// A base-revision run copies BOTH harness files into the base export: this tagged file and
// analytics_pr_history_fingerprint_livedb_test.go (untagged, the digest templates it needs).
//
// Optional environment:
//
//	UZI_EVIDENCE_LOG              absolute path, appended (every PRH- line)
//	UZI_PRH_LABEL                 free text printed on every line (base, cand)
//	UZI_PRH_WARM / UZI_PRH_N      warm-up and measured requests per case (default 2 and 25; lower values
//	                              are for dry runs only)
//	UZI_PRH_ONLY                  comma list of case-name substrings
//	UZI_PRH_EXPECT_OUTCOMES=1     candidate only: compare every Spend and Quality pr_outcomes sample to
//	                              the independent oracle, with and without the heavy PR
//	UZI_PRH_EXPECT_RUN_END=1      candidate only (PRD 4892 M2): compare every Flow run_end_to_merge sample
//	                              (all five members) and every Quality rework.run_end_to_merge_seconds
//	                              sample to the independent run end oracle, with and without the heavy PR;
//	                              the heavy-repo requests must show measured = 1 and the heavy gap
//	                              (PRH-ORACLE-RUNEND lines). Usable together with UZI_PRH_EXPECT_OUTCOMES.
//	UZI_PRH_SEED_ROLLBACK=1       seed only: run everything, assert the invariants, then roll back
//
// Seed design (what the comment at each statement repeats where it matters):
//   - PRs: prhevPRs distinct (repo, MR) pairs that existing delivery-kind runs of the #4684 seed
//     already reference through runs.mr_iid (picked by an md5 order, so the choice is
//     deterministic). The seed's runs and repos are left as they are; only if fewer pairs exist
//     than wanted, the shortfall is made up by setting runs.mr_iid on issue runs that carry none.
//     Every such run belongs to the owner of its repo's forge connection, so each PR is in scope for
//     its owner (the owner reader needs the run user and the connection owner to agree) and for the
//     admin all-users reader.
//   - Observation times follow the seed's age distribution (25 percent of first observations in the
//     last 30 days, 25 percent in 30-90 days, 50 percent older, back to about 1090 days), every
//     event is observed at least 5 minutes before the pinned clock, and the events are inserted
//     ordered by observation time so ids interleave across PRs like a live recorder's.
//   - The head of every PR carries the watermark: observed_at = newest event observed_at, and
//     created_at = first observation (the reader's history start).
//   - One heavy owner (evid-0001@e2e, the seed's largest) holds one heavy PR alone in its own new
//     repo: 100000 close events alternating with reopens over the last 6 days, a first merge
//     3 hours before the clock and two delivery runs finishing 3 hours and 1 hour before the merge's
//     observation time. The merge's provider time (its event time) is 30 seconds earlier, so the
//     heavy PR's run end to merge is 1 hour minus 30 seconds (prhevHeavyRunEndGap).

const (
	prhevNowRFC        = "2026-11-20T12:00:00Z"
	prhevPRs           = 20000
	prhevHeavyRepoPath = "g/evid-prh-heavy"
	prhevHeavyMR       = int64(4892)
	prhevHeavyProject  = int64(9000001)
	prhevHeavyCloses   = 100000
	prhevHeavyOwner    = "evid-0001@e2e"
	prhevHeavyDays     = 6
	prhevHeavyMergeAgo = 3 * time.Hour
	// prhevHeavyRunEndGap is the heavy PR's run end to merge in seconds: its later run finishes 1 hour
	// before the merge's observation time and the merge's provider time is 30 seconds before that
	// (prhevHeavyStageSQL).
	prhevHeavyRunEndGap = 3570.0
	prhevMarker         = "recovery-reset-v1"
	prhevP95Limit       = 4 * time.Second
)

func prhevOpenLog(t *testing.T) func(format string, a ...any) {
	t.Helper()
	var f *os.File
	if p := os.Getenv("UZI_EVIDENCE_LOG"); p != "" {
		var err error
		f, err = os.OpenFile(filepath.Clean(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
	}
	return func(format string, a ...any) {
		line := fmt.Sprintf(format, a...)
		if f != nil {
			_, _ = f.WriteString(line + "\n")
		}
		fmt.Println(line)
	}
}

func prhevEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v >= 0 {
		return v
	}
	return def
}

func prhevNow(t *testing.T) time.Time {
	t.Helper()
	now, err := time.Parse(time.RFC3339, prhevNowRFC)
	if err != nil {
		t.Fatalf("pinned clock: %v", err)
	}
	return now
}

// prhevQuerier is the slice of *pgx.Conn and pgx.Tx the helpers read through.
type prhevQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// prhevHeavy identifies the heavy owner and its heavy PR.
type prhevHeavy struct {
	user, repo uuid.UUID
	mr         int64
}

// prhevPreflight runs on a plain connection before anything is migrated or written. It fails,
// never skips, unless the database carries exactly the throwaway marker row, the #4684 seed
// (at least 100000 runs and the heavy owner) and the PR history tables. fresh is the seed's
// requirement (no history, no heavy repo yet); otherwise the history seed must be present.
func prhevPreflight(t *testing.T, fresh bool) (dsn string, owner uuid.UUID) {
	t.Helper()
	dsn = os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Fatal("UZI_TEST_DATABASE_URL not set; the PR history evidence harness needs the retained throwaway database")
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("preflight connect: %v", err)
	}
	defer func() { _ = c.Close(ctx) }()

	rows, err := c.Query(ctx, `SELECT marker FROM uzi_test_harness.database_marker`)
	if err != nil {
		t.Fatalf("refusing to run: uzi_test_harness.database_marker unreadable: %v; initialise a throwaway database with e2e/test-database-marker.sql", err)
	}
	var markers []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			t.Fatalf("marker scan: %v", err)
		}
		markers = append(markers, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("marker rows: %v", err)
	}
	if len(markers) != 1 || markers[0] != prhevMarker {
		t.Fatalf("refusing to run: throwaway marker rows %q, want exactly [%q]", markers, prhevMarker)
	}

	var runs int64
	if err := c.QueryRow(ctx, `SELECT count(*) FROM runs`).Scan(&runs); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if runs < 100000 {
		t.Fatalf("the #4684 evidence seed is absent (runs=%d); run the store harness first with UZI_EVIDENCE_KEEP=1", runs)
	}
	if err := c.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, prhevHeavyOwner).Scan(&owner); err != nil {
		t.Fatalf("the evidence owner %s is absent; run the store harness with UZI_EVIDENCE_KEEP=1: %v", prhevHeavyOwner, err)
	}
	var tables bool
	if err := c.QueryRow(ctx, `SELECT to_regclass('public.pr_history_heads') IS NOT NULL AND to_regclass('public.pr_history_events') IS NOT NULL`).Scan(&tables); err != nil || !tables {
		t.Fatalf("pr_history_heads / pr_history_events are missing (err=%v); the store harness migrates the database", err)
	}
	var heads, heavyRepos int64
	if err := c.QueryRow(ctx, `SELECT (SELECT count(*) FROM pr_history_heads), (SELECT count(*) FROM repos WHERE path_with_namespace = $1)`, prhevHeavyRepoPath).Scan(&heads, &heavyRepos); err != nil {
		t.Fatalf("count history: %v", err)
	}
	switch {
	case fresh && (heads != 0 || heavyRepos != 0):
		t.Fatalf("the PR history seed is already present (heads=%d, repo %s rows=%d); the seed refuses a second run, recreate the database", heads, prhevHeavyRepoPath, heavyRepos)
	case !fresh && (heavyRepos != 1 || heads < prhevPRs):
		t.Fatalf("the PR history seed is absent (heads=%d, repo %s rows=%d); run TestAnalyticsPRHistorySeedEvidenceLiveDB first", heads, prhevHeavyRepoPath, heavyRepos)
	}
	return dsn, owner
}

// prhevStatements are the seed's SQL, in order. The $n are bound by prhevSeed.
const (
	// prhevFnSQL is a deterministic uniform [0, 1) hash of (n, k), so a given PR draws the same
	// scenario and times however the rows happen to be ordered.
	prhevFnSQL = `CREATE FUNCTION pg_temp.prhev_u(bigint, int) RETURNS double precision LANGUAGE sql IMMUTABLE AS
$$ SELECT (('x' || substr(md5($1::text || ':' || $2::text), 1, 8))::bit(32)::bigint)::double precision / 4294967296.0 $$`

	// prhevPairsSQL picks the PRs: distinct (repo, MR) pairs that delivery-kind runs reference.
	prhevPairsSQL = `CREATE TEMP TABLE prhev_pr ON COMMIT DROP AS
SELECT (row_number() OVER (ORDER BY k))::bigint AS n, repo_id, mr_iid
FROM (SELECT d.repo_id, d.mr_iid, md5(d.repo_id::text || ':' || d.mr_iid::text) AS k
      FROM (SELECT DISTINCT r.repo_id, r.mr_iid FROM runs r
            WHERE r.mr_iid IS NOT NULL AND r.repo_id IS NOT NULL AND r.kind = ANY(%DELIVERY%)) d
      ORDER BY k LIMIT $1) x`

	// prhevScenarioSQL draws a scenario, a first observation time and a lifespan per PR.
	prhevScenarioSQL = `CREATE TEMP TABLE prhev_pr2 ON COMMIT DROP AS
WITH x AS (
  SELECT n, repo_id, mr_iid, pg_temp.prhev_u(n, 1) AS a, pg_temp.prhev_u(n, 2) AS lu, pg_temp.prhev_u(n, 3) AS s FROM prhev_pr),
y AS (
  SELECT n, repo_id, mr_iid, lu, s,
         $1::timestamptz - make_interval(secs => 86400 * CASE WHEN a < 0.25 THEN 0.25 + a / 0.25 * 29.75
                                                              WHEN a < 0.5 THEN 30 + (a - 0.25) / 0.25 * 60
                                                              ELSE 90 + (a - 0.5) / 0.5 * 1000 END) AS t0
  FROM x)
SELECT n, repo_id, mr_iid, t0,
       CASE WHEN s < 0.55 THEN 'A' WHEN s < 0.59 THEN 'B' WHEN s < 0.71 THEN 'C' WHEN s < 0.74 THEN 'D'
            WHEN s < 0.77 THEN 'E' WHEN s < 0.79 THEN 'F' WHEN s < 0.82 THEN 'G' WHEN s < 0.86 THEN 'H'
            WHEN s < 0.88 THEN 'I' WHEN s < 0.895 THEN 'J' WHEN s < 0.905 THEN 'K' ELSE 'L' END AS sc,
       LEAST(3600 + power(lu, 2) * 864000,
             (EXTRACT(EPOCH FROM ($1::timestamptz - interval '5 minutes' - t0))::double precision)) AS life
FROM y`

	// prhevTemplateSQL is the event script of each scenario. pos is the position of the event
	// inside the PR's lifespan; lagk is the provider-time lag ('s' up to 10 minutes, 'l' 1 hour to
	// 3 days, used where the PR was first seen already finished, so its provider time is before
	// its first observation).
	//   A merged, provider time (55%)            B merged, observation time only (4%)
	//   C closed, provider time (12%)            D closed, observation time only (3%)
	//   E one reopen, then closed (3%)           F two reopens, then closed (2%)
	//   G reopen, then merged (3%)               H first seen merged, provider time (4%)
	//   I first seen merged, observation only (2%, excluded from counts)
	//   J first seen closed, provider time (1.5%) K first seen closed, observation only (1%)
	//   L still open (9.5%)
	prhevTemplateSQL = `CREATE TEMP TABLE prhev_tpl (sc text, ord int, pos double precision, from_state text, to_state text,
  tsrc text, boot boolean, fm boolean, lagk text) ON COMMIT DROP;
INSERT INTO prhev_tpl VALUES
 ('A',1,0,NULL,'opened','observation_fallback',true,false,'s'),
 ('A',2,1,'opened','merged','provider',false,true,'s'),
 ('B',1,0,NULL,'opened','observation_fallback',true,false,'s'),
 ('B',2,1,'opened','merged','observation_fallback',false,true,'s'),
 ('C',1,0,NULL,'opened','observation_fallback',true,false,'s'),
 ('C',2,1,'opened','closed','provider',false,false,'s'),
 ('D',1,0,NULL,'opened','observation_fallback',true,false,'s'),
 ('D',2,1,'opened','closed','observation_fallback',false,false,'s'),
 ('E',1,0,NULL,'opened','observation_fallback',true,false,'s'),
 ('E',2,0.33,'opened','closed','provider',false,false,'s'),
 ('E',3,0.55,'closed','opened','observation_fallback',false,false,'s'),
 ('E',4,1,'opened','closed','provider',false,false,'s'),
 ('F',1,0,NULL,'opened','observation_fallback',true,false,'s'),
 ('F',2,0.2,'opened','closed','provider',false,false,'s'),
 ('F',3,0.35,'closed','opened','observation_fallback',false,false,'s'),
 ('F',4,0.6,'opened','closed','observation_fallback',false,false,'s'),
 ('F',5,0.75,'closed','opened','observation_fallback',false,false,'s'),
 ('F',6,1,'opened','closed','provider',false,false,'s'),
 ('G',1,0,NULL,'opened','observation_fallback',true,false,'s'),
 ('G',2,0.3,'opened','closed','provider',false,false,'s'),
 ('G',3,0.6,'closed','opened','observation_fallback',false,false,'s'),
 ('G',4,1,'opened','merged','provider',false,true,'s'),
 ('H',1,0,NULL,'merged','provider',true,true,'l'),
 ('I',1,0,NULL,'merged','observation_fallback',true,true,'s'),
 ('J',1,0,NULL,'closed','provider',true,false,'l'),
 ('K',1,0,NULL,'closed','observation_fallback',true,false,'s'),
 ('L',1,0,NULL,'opened','observation_fallback',true,false,'s')`

	prhevStageSQL = `CREATE TEMP TABLE prhev_stage ON COMMIT DROP AS
SELECT p.repo_id, p.mr_iid, t.ord, t.from_state, t.to_state, t.tsrc, t.boot, t.fm,
       p.t0 + make_interval(secs => t.pos * p.life) AS obs,
       CASE WHEN t.tsrc = 'provider' THEN
            p.t0 + make_interval(secs => t.pos * p.life)
            - make_interval(secs => CASE t.lagk WHEN 'l' THEN 3600 + pg_temp.prhev_u(p.n, 10 + t.ord) * 259200
                                                ELSE pg_temp.prhev_u(p.n, 10 + t.ord) * 600 END) END AS prov
FROM prhev_pr2 p JOIN prhev_tpl t ON t.sc = p.sc`

	// prhevHeavyStageSQL adds the heavy PR: a bootstrap opened event, then 2*closes events that
	// alternate close and reopen, then the first merge, evenly spread from $3 over $4
	// microseconds so the merge lands exactly at the end. Every tenth close has no provider time.
	prhevHeavyStageSQL = `INSERT INTO prhev_stage (repo_id, mr_iid, ord, from_state, to_state, tsrc, boot, fm, obs, prov)
SELECT $1::uuid, $2::bigint, g.i,
       CASE g.kind WHEN 'boot' THEN NULL WHEN 'close' THEN 'opened' WHEN 'reopen' THEN 'closed' ELSE 'opened' END,
       CASE g.kind WHEN 'boot' THEN 'opened' WHEN 'close' THEN 'closed' WHEN 'reopen' THEN 'opened' ELSE 'merged' END,
       CASE WHEN g.kind = 'merge' OR (g.kind = 'close' AND ((g.i - 1) / 2) % 10 <> 0) THEN 'provider' ELSE 'observation_fallback' END,
       g.kind = 'boot', g.kind = 'merge', g.obs,
       CASE WHEN g.kind = 'merge' THEN g.obs - interval '30 seconds'
            WHEN g.kind = 'close' AND ((g.i - 1) / 2) % 10 <> 0 THEN g.obs - interval '1 second' END
FROM (SELECT i, CASE WHEN i = 0 THEN 'boot' WHEN i = $5::int THEN 'merge' WHEN i % 2 = 1 THEN 'close' ELSE 'reopen' END AS kind,
             $3::timestamptz + (i::bigint * $4::bigint / $5::bigint) * interval '1 microsecond' AS obs
      FROM generate_series(0, $5::int) i) g`

	prhevHeadsSQL = `INSERT INTO pr_history_heads (repo_id, mr_iid, state, observed_at, last_provider_at, first_merged_at, first_merged_source,
    last_changed, last_from_state, last_to_state, last_event_provider_at, last_time_source, last_bootstrap, last_first_merge,
    created_at, updated_at)
SELECT a.repo_id, a.mr_iid, l.to_state, a.max_obs, a.max_prov, f.fm_at, f.fm_src,
       true, l.from_state, l.to_state, l.prov, l.tsrc, l.boot, l.fm, a.min_obs, a.max_obs
FROM (SELECT repo_id, mr_iid, max(obs) AS max_obs, min(obs) AS min_obs, max(prov) AS max_prov FROM prhev_stage GROUP BY repo_id, mr_iid) a
JOIN (SELECT DISTINCT ON (repo_id, mr_iid) * FROM prhev_stage ORDER BY repo_id, mr_iid, obs DESC, ord DESC) l USING (repo_id, mr_iid)
LEFT JOIN (SELECT repo_id, mr_iid, COALESCE(prov, obs) AS fm_at, tsrc AS fm_src FROM prhev_stage WHERE fm) f USING (repo_id, mr_iid)
ORDER BY a.max_obs, a.repo_id, a.mr_iid`

	prhevEventsSQL = `INSERT INTO pr_history_events (repo_id, mr_iid, from_state, to_state, provider_at, time_source, observed_at, bootstrap, first_merge)
SELECT repo_id, mr_iid, from_state, to_state, prov, tsrc, obs, boot, fm FROM prhev_stage ORDER BY obs, repo_id, mr_iid, ord`
)

// Whole-table invariants, each of which must count zero violations.
var prhevInvariants = []struct{ name, sql string }{
	{"event observed after its head's watermark", `SELECT count(*) FROM pr_history_events e JOIN pr_history_heads h USING (repo_id, mr_iid) WHERE e.observed_at > h.observed_at`},
	{"head watermark is not its newest event", `SELECT count(*) FROM pr_history_heads h WHERE h.observed_at IS DISTINCT FROM
		(SELECT max(e.observed_at) FROM pr_history_events e WHERE e.repo_id = h.repo_id AND e.mr_iid = h.mr_iid)`},
	{"head created_at is not its oldest event", `SELECT count(*) FROM pr_history_heads h WHERE h.created_at IS DISTINCT FROM
		(SELECT min(e.observed_at) FROM pr_history_events e WHERE e.repo_id = h.repo_id AND e.mr_iid = h.mr_iid)`},
	{"event without a head", `SELECT count(*) FROM pr_history_events e WHERE NOT EXISTS
		(SELECT 1 FROM pr_history_heads h WHERE h.repo_id = e.repo_id AND h.mr_iid = e.mr_iid)`},
	{"head state is not its last event's state", `SELECT count(*) FROM pr_history_heads h WHERE h.state IS DISTINCT FROM
		(SELECT e.to_state FROM pr_history_events e WHERE e.repo_id = h.repo_id AND e.mr_iid = h.mr_iid ORDER BY e.observed_at DESC, e.id DESC LIMIT 1)`},
}

func prhevCheckInvariants(ctx context.Context, q prhevQuerier) error {
	for _, inv := range prhevInvariants {
		var n int64
		if err := q.QueryRow(ctx, inv.sql).Scan(&n); err != nil {
			return fmt.Errorf("invariant %q: %w", inv.name, err)
		}
		if n != 0 {
			return fmt.Errorf("invariant %q: %d violations, want 0", inv.name, n)
		}
	}
	return nil
}

// prhevFingerprint is the seed's identity: row counts, an md5 over every history row, md5 digests
// of every run (the columns the analytics statements read), repo and forge connection, and the
// heavy ids. The digests are the shared templates of analytics_pr_history_fingerprint_livedb_test.go.
// The session time zone is pinned to UTC so the row text is the same on every connection.
func prhevFingerprint(ctx context.Context, c *pgx.Conn) (string, prhevHeavy, error) {
	var h prhevHeavy
	if _, err := c.Exec(ctx, `SET TimeZone = 'UTC'`); err != nil {
		return "", h, fmt.Errorf("set time zone: %w", err)
	}
	h.mr = prhevHeavyMR
	if err := c.QueryRow(ctx, `SELECT rp.id, fc.user_id FROM repos rp JOIN forge_connections fc ON fc.id = rp.connection_id WHERE rp.path_with_namespace = $1`,
		prhevHeavyRepoPath).Scan(&h.repo, &h.user); err != nil {
		return "", h, fmt.Errorf("heavy repo: %w", err)
	}
	var runs, repos, heads, events int64
	var headsMD5, eventsMD5, runsMD5, reposMD5, connsMD5 string
	for _, q := range []struct {
		sql string
		dst []any
	}{
		{`SELECT count(*) FROM runs`, []any{&runs}},
		{`SELECT count(*) FROM repos`, []any{&repos}},
		{`SELECT count(*) FROM pr_history_heads`, []any{&heads}},
		{`SELECT count(*) FROM pr_history_events`, []any{&events}},
		{`SELECT COALESCE(md5(string_agg(md5(h::text), '' ORDER BY h.repo_id, h.mr_iid)), '') FROM pr_history_heads h`, []any{&headsMD5}},
		{`SELECT COALESCE(md5(string_agg(md5(e::text), '' ORDER BY e.id)), '') FROM pr_history_events e`, []any{&eventsMD5}},
		{fmt.Sprintf(prfpRunsDigestSQL, "runs"), []any{&runsMD5}},
		{fmt.Sprintf(prfpReposDigestSQL, "repos"), []any{&reposMD5}},
		{fmt.Sprintf(prfpConnectionsDigestSQL, "forge_connections"), []any{&connsMD5}},
	} {
		if err := c.QueryRow(ctx, q.sql).Scan(q.dst...); err != nil {
			return "", h, fmt.Errorf("fingerprint %.60q: %w", q.sql, err)
		}
	}
	return fmt.Sprintf("runs=%d,repos=%d,heads=%d,events=%d,heads_md5=%s,events_md5=%s,runs_md5=%s,repos_md5=%s,connections_md5=%s,heavy_repo=%s,heavy_mr=%d,heavy_user=%s",
		runs, repos, heads, events, headsMD5, eventsMD5, runsMD5, reposMD5, connsMD5, h.repo, h.mr, h.user), h, nil
}

func prhevSQLList(vals []string) string {
	q := make([]string, len(vals))
	for i, v := range vals {
		q[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	return "ARRAY[" + strings.Join(q, ",") + "]::text[]"
}

// TestAnalyticsPRHistorySeedEvidenceLiveDB writes the PR history seed. It refuses to run twice.
func TestAnalyticsPRHistorySeedEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_ANALYTICS_PR_HISTORY_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_PR_HISTORY_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	dsn, owner := prhevPreflight(t, true)
	log := prhevOpenLog(t)
	ctx := context.Background()
	now := prhevNow(t)
	delivery := prhevSQLList(runkind.Delivery())

	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(ctx) })
	started := time.Now()

	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	committed := false
	t.Cleanup(func() {
		if !committed {
			_ = tx.Rollback(context.Background())
		}
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed statement %.80q: %v", sql, err)
		}
	}
	scalar := func(sql string, dst any, args ...any) {
		t.Helper()
		if err := tx.QueryRow(ctx, sql, args...).Scan(dst); err != nil {
			t.Fatalf("seed query %.80q: %v", sql, err)
		}
	}
	exec(`SET LOCAL statement_timeout = 0`)

	var conn uuid.UUID
	scalar(`SELECT id FROM forge_connections WHERE user_id = $1`, &conn, owner)

	// Top-up: only if the seed's runs reference fewer distinct PRs than wanted.
	var have int64
	scalar(`SELECT count(*) FROM (SELECT DISTINCT repo_id, mr_iid FROM runs WHERE mr_iid IS NOT NULL AND repo_id IS NOT NULL AND kind = ANY(`+delivery+`)) d`, &have)
	topUp := int64(0)
	if have < prhevPRs {
		topUp = prhevPRs - have
		exec(`UPDATE runs SET mr_iid = 100000 + c.rn, mr_state = 'opened'
		      FROM (SELECT id, (row_number() OVER (ORDER BY md5(id::text)))::bigint AS rn FROM runs
		            WHERE kind = 'issue' AND repo_id IS NOT NULL AND mr_iid IS NULL ORDER BY md5(id::text) LIMIT $1) c
		      WHERE runs.id = c.id`, topUp)
	}
	log("PRH-SEED distinct_referenced_prs=%d topped_up_runs=%d wanted=%d", have, topUp, prhevPRs)

	exec(prhevFnSQL)
	exec(strings.ReplaceAll(prhevPairsSQL, "%DELIVERY%", delivery), prhevPRs)
	exec(prhevScenarioSQL, now)
	for _, stmt := range strings.SplitAfter(prhevTemplateSQL, ";\n") {
		if strings.TrimSpace(stmt) != "" {
			exec(stmt)
		}
	}
	exec(prhevStageSQL)

	// The heavy PR, alone in a new repo on the heavy owner's connection.
	heavyRepo := uuid.New()
	exec(`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
	      VALUES ($1, $2, $3, $4, 'https://forge.e2e/' || $4, 'main', true)`, heavyRepo, conn, prhevHeavyProject, prhevHeavyRepoPath)
	heavyT0 := now.Add(-prhevHeavyDays * 24 * time.Hour)
	mergeAt := now.Add(-prhevHeavyMergeAgo)
	last := 2*prhevHeavyCloses + 1
	exec(prhevHeavyStageSQL, heavyRepo, prhevHeavyMR, heavyT0, mergeAt.Sub(heavyT0).Microseconds(), int64(last))
	var heavyRunIDs [2]uuid.UUID
	heavyFin := [2]time.Time{mergeAt.Add(-3 * time.Hour), mergeAt.Add(-1 * time.Hour)}
	for i := range heavyRunIDs {
		heavyRunIDs[i] = uuid.New()
		exec(`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, created_at, finished_at,
		                        status_since, harness, mr_iid, mr_state)
		      VALUES ($1, $2, $3, $4, 't', 'd', 'completed', 'issue', $5, $6, $6, 'claude', $7, 'merged')`,
			heavyRunIDs[i], owner, heavyRepo, 4890001+i, heavyFin[i].Add(-40*time.Minute), heavyFin[i], prhevHeavyMR)
	}

	exec(prhevHeadsSQL)
	exec(prhevEventsSQL)

	// Every PR is in scope for its owner (a delivery run by the user who owns the repo's connection).
	var outOfScope int64
	scalar(`SELECT count(*) FROM prhev_pr2 p WHERE NOT EXISTS (
	          SELECT 1 FROM runs r JOIN repos rp ON rp.id = r.repo_id JOIN forge_connections fc ON fc.id = rp.connection_id AND fc.user_id = r.user_id
	          WHERE r.repo_id = p.repo_id AND r.mr_iid = p.mr_iid AND r.kind = ANY(`+delivery+`))`, &outOfScope)
	if outOfScope != 0 {
		t.Fatalf("%d seeded PRs have no delivery run by their connection owner", outOfScope)
	}
	if err := prhevCheckInvariants(ctx, tx); err != nil {
		t.Fatal(err)
	}
	var scen []string
	rows, err := tx.Query(ctx, `SELECT sc, count(*) FROM prhev_pr2 GROUP BY sc ORDER BY sc`)
	if err != nil {
		t.Fatalf("scenario counts: %v", err)
	}
	for rows.Next() {
		var sc string
		var n int64
		if err := rows.Scan(&sc, &n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		scen = append(scen, fmt.Sprintf("%s=%d", sc, n))
	}
	rows.Close()
	log("PRH-SEED scenarios %s", strings.Join(scen, " "))

	if os.Getenv("UZI_PRH_SEED_ROLLBACK") == "1" {
		log("PRH-SEED ROLLBACK requested (UZI_PRH_SEED_ROLLBACK=1): statements and invariants passed, nothing was committed")
		t.Skip("UZI_PRH_SEED_ROLLBACK=1 dry run: nothing was committed and no fingerprint was written; this is not a seed")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	committed = true
	log("PRH-SEED committed in %s", time.Since(started).Round(time.Second))

	for _, stmt := range []string{`VACUUM (ANALYZE) pr_history_heads`, `VACUUM (ANALYZE) pr_history_events`, `VACUUM (ANALYZE) runs`, `ANALYZE repos`} {
		if _, err := c.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := prhevCheckInvariants(ctx, c); err != nil {
		t.Fatalf("after commit: %v", err)
	}
	log("PRH-SEED INVARIANTS whole-table: 0 violations (%d checks)", len(prhevInvariants))

	var heads, events, heavyEvents, closes, firstMerges, bootObs int64
	var minObs, maxObs time.Time
	var heavyUser string
	var heavyOwnerPRs int64
	for _, q := range []struct {
		sql string
		dst []any
	}{
		{`SELECT count(*) FROM pr_history_heads`, []any{&heads}},
		{`SELECT count(*), count(*) FILTER (WHERE to_state = 'closed'), count(*) FILTER (WHERE first_merge),
		         count(*) FILTER (WHERE bootstrap AND time_source = 'observation_fallback' AND (first_merge OR to_state = 'closed')),
		         min(observed_at), max(observed_at) FROM pr_history_events`, []any{&events, &closes, &firstMerges, &bootObs, &minObs, &maxObs}},
		{`SELECT count(*) FROM pr_history_events WHERE repo_id = '` + heavyRepo.String() + `'`, []any{&heavyEvents}},
		{`SELECT email FROM users WHERE id = '` + owner.String() + `'`, []any{&heavyUser}},
		{`SELECT count(DISTINCT (r.repo_id, r.mr_iid)) FROM runs r JOIN pr_history_heads h ON h.repo_id = r.repo_id AND h.mr_iid = r.mr_iid
		  WHERE r.user_id = '` + owner.String() + `' AND r.kind = ANY(` + delivery + `)`, []any{&heavyOwnerPRs}},
	} {
		if err := c.QueryRow(ctx, q.sql).Scan(q.dst...); err != nil {
			t.Fatalf("shape %.60q: %v", q.sql, err)
		}
	}
	log("PRH-SEED SHAPE heads=%d events=%d closes=%d first_merges=%d obs_only_bootstraps=%d observed=%s..%s", heads, events, closes, firstMerges, bootObs,
		minObs.UTC().Format(time.RFC3339), maxObs.UTC().Format(time.RFC3339))
	log("PRH-SEED HEAVY owner=%s user=%s repo=%s mr=%d events=%d first_merge_at=%s runs=%s@%s,%s@%s window_start=%s",
		heavyUser, owner, heavyRepo, prhevHeavyMR, heavyEvents, mergeAt.Format(time.RFC3339),
		heavyRunIDs[0], heavyFin[0].Format(time.RFC3339), heavyRunIDs[1], heavyFin[1].Format(time.RFC3339), heavyT0.Format(time.RFC3339))
	log("PRH-SEED HEAVY-OWNER distinct_prs_with_history=%d", heavyOwnerPRs)

	fp, _, err := prhevFingerprint(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	log("PRH-SEED wall=%s", time.Since(started).Round(time.Second))
	log("PRH-SEED FINGERPRINT %s", fp)
}

// ---- timing and oracle -------------------------------------------------------------------

// prhevCase is one request.
type prhevCase struct {
	name, section, scope, window string
	path                         string
	owner                        bool // the heavy owner's session, else the admin's
	repo                         uuid.UUID
}

// prhevEnvelope is what every section shares; pr_outcomes stays raw so a base run never decodes it.
type prhevEnvelope struct {
	Scope struct {
		Route string `json:"route"`
		User  string `json:"user"`
	} `json:"scope"`
	GeneratedAt time.Time `json:"generated_at"`
	Window      string    `json:"window"`
	Buckets     []struct {
		Start time.Time `json:"start"`
		End   time.Time `json:"end"`
	} `json:"buckets"`
	PROutcomes json.RawMessage `json:"pr_outcomes"`
	// RunEndToMerge is Flow's member and Rework Quality's section; both stay raw so a base run never
	// decodes them.
	RunEndToMerge json.RawMessage `json:"run_end_to_merge"`
	Rework        json.RawMessage `json:"rework"`
}

// prhevValidate decodes body and checks what every sample must carry.
//
// allStart is the expected first bucket start of an owner "all" window (prhevOwnerAllStart); it is
// ignored for the other windows.
func prhevValidate(body []byte, c prhevCase, owner uuid.UUID, now time.Time, allStart *time.Time) (*prhevEnvelope, error) {
	var env prhevEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	route, user := "admin", "all"
	if c.owner {
		route, user = "owner", owner.String()
	}
	switch {
	case env.Scope.Route != route:
		return nil, fmt.Errorf("scope.route %q, want %q", env.Scope.Route, route)
	case env.Scope.User != user:
		return nil, fmt.Errorf("scope.user %q, want %q", env.Scope.User, user)
	case env.Window != c.window:
		return nil, fmt.Errorf("window %q, want %q", env.Window, c.window)
	case !env.GeneratedAt.Equal(now):
		return nil, fmt.Errorf("generated_at %s, want the pinned clock %s", env.GeneratedAt, now)
	case len(env.Buckets) == 0:
		return nil, errors.New("no buckets")
	}
	if err := prhevCheckBucketBounds(&env, c.window, now, allStart); err != nil {
		return nil, err
	}
	return &env, nil
}

// prhevMaxBuckets is the most weekly buckets an "all" window may carry before the width doubles.
const prhevMaxBuckets = 104

// prhevCheckBucketBounds checks the envelope's buckets against the pinned clock and the request's
// window, without calling the production bounds code: every bucket ends where the next starts, the
// last one ends at now, a day window starts at the UTC midnight of its first day and has one bucket
// per day, and an "all" window starts at the UTC Monday of the owner's history start (allStart) with
// a weekly width that doubles while the span would exceed prhevMaxBuckets buckets. The handler's
// default time zone is UTC.
func prhevCheckBucketBounds(env *prhevEnvelope, window string, now time.Time, allStart *time.Time) error {
	b := env.Buckets
	if len(b) == 0 {
		return errors.New("no buckets")
	}
	for i := 0; i+1 < len(b); i++ {
		if !b[i].End.Equal(b[i+1].Start) {
			return fmt.Errorf("bucket %d ends %s but bucket %d starts %s", i, b[i].End, i+1, b[i+1].Start)
		}
	}
	if last := b[len(b)-1]; !last.End.Equal(now) {
		return fmt.Errorf("last bucket ends %s, want the pinned clock %s", last.End, now)
	}
	midnight := func(t time.Time) time.Time {
		y, m, d := t.UTC().Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	days := map[string]int{"7d": 7, "30d": 30, "90d": 90}[window]
	switch {
	case days > 0:
		want := midnight(now).AddDate(0, 0, -(days - 1))
		if !b[0].Start.Equal(want) {
			return fmt.Errorf("%s first bucket starts %s, want %s", window, b[0].Start, want)
		}
		if len(b) != days {
			return fmt.Errorf("%s has %d buckets, want %d", window, len(b), days)
		}
	case window == "all":
		if allStart == nil {
			return errors.New("all window: no expected history start was supplied")
		}
		monday := *allStart
		span := int(midnight(now).Sub(monday).Hours() / 24)
		w := 1
		for span/(7*w)+1 > prhevMaxBuckets {
			w *= 2
		}
		n := span/(7*w) + 1
		if len(b) != n {
			return fmt.Errorf("all has %d buckets, want %d (history start %s, width %d weeks)", len(b), n, monday, w)
		}
		for i := range b {
			if want := monday.AddDate(0, 0, i*w*7); !b[i].Start.Equal(want) {
				return fmt.Errorf("all bucket %d starts %s, want %s (history start %s, width %d weeks)", i, b[i].Start, want, monday, w)
			}
		}
	default:
		return fmt.Errorf("no bounds rule for window %q", window)
	}
	return nil
}

// prhevOwnerAllStart is the expected first bucket start of the owner "all" window: the UTC Monday of
// the owner's earliest run of any kind (no repo or harness filter, the AnalyticsOwnerHistoryStart
// statement's scope), clamped to today. It is computed with the harness's own SQL on q.
func prhevOwnerAllStart(ctx context.Context, q prhevQuerier, owner uuid.UUID, now time.Time) (*time.Time, error) {
	var earliest *time.Time
	if err := q.QueryRow(ctx, `SELECT min(created_at) FROM runs WHERE user_id = $1::uuid AND kind = ANY($2::text[])`,
		owner.String(), runkind.All()).Scan(&earliest); err != nil {
		return nil, fmt.Errorf("owner history start: %w", err)
	}
	if earliest == nil {
		return nil, fmt.Errorf("owner %s has no runs, so no all window start can be expected", owner)
	}
	date := func(t time.Time) time.Time {
		y, m, d := t.UTC().Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	d, today := date(*earliest), date(now)
	if today.Before(d) {
		d = today
	}
	monday := d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
	return &monday, nil
}

func (e *prhevEnvelope) bounds() (starts, ends []time.Time) {
	for _, b := range e.Buckets {
		starts, ends = append(starts, b.Start), append(ends, b.End)
	}
	return starts, ends
}

// prhevPR is one pull request.
type prhevPR struct {
	repo uuid.UUID
	mr   int64
}

// prhevEv is one recorded event of a PR, as the oracle reads it.
type prhevEv struct {
	id         int64
	firstMerge bool
	toState    string
	src        string
	provAt     *time.Time
	obsAt      time.Time
	bootstrap  bool
}

// at is the event time: the provider time when the source is provider, else the observation time.
func (e prhevEv) at() time.Time {
	if e.src == "provider" && e.provAt != nil {
		return *e.provAt
	}
	return e.obsAt
}

// prhevWant is the expected counted outcome of a window: per bucket the merged and closed PR
// counts, the provider and observation split of each total, and the excluded observation-only
// bootstraps.
type prhevWant struct {
	merged, closed     []int64
	mProv, mFall       int64
	cProv, cFall       int64
	bootMerged, bootCl int64
}

func prhevBucket(starts, ends []time.Time, t time.Time) int {
	i := sort.Search(len(starts), func(i int) bool { return starts[i].After(t) }) - 1
	if i < 0 || !t.Before(ends[i]) {
		return -1
	}
	return i
}

// prhevCompute counts the window per PR in Go: a first merge counts once, at its event time; a
// close counts at most once per PR per bucket, with the source of the PR's earliest close of that
// bucket; an observation-only bootstrap is counted apart. skip leaves one PR out.
func prhevCompute(events map[prhevPR][]prhevEv, starts, ends []time.Time, skip *prhevPR) prhevWant {
	w := prhevWant{merged: make([]int64, len(starts)), closed: make([]int64, len(starts))}
	type first struct {
		at  time.Time
		id  int64
		src string
	}
	for key, evs := range events {
		if skip != nil && key == *skip {
			continue
		}
		closes := map[int]first{}
		for _, e := range evs {
			if !e.firstMerge && e.toState != "closed" {
				continue
			}
			b := prhevBucket(starts, ends, e.at())
			if b < 0 {
				continue
			}
			if e.bootstrap && e.src == "observation_fallback" {
				if e.firstMerge {
					w.bootMerged++
				} else {
					w.bootCl++
				}
				continue
			}
			if e.firstMerge {
				w.merged[b]++
				if e.src == "provider" {
					w.mProv++
				} else {
					w.mFall++
				}
			}
			if e.toState == "closed" {
				cur, ok := closes[b]
				if at := e.at(); !ok || at.Before(cur.at) || (at.Equal(cur.at) && e.id < cur.id) {
					closes[b] = first{at, e.id, e.src}
				}
			}
		}
		for b, c := range closes {
			w.closed[b]++
			if c.src == "provider" {
				w.cProv++
			} else {
				w.cFall++
			}
		}
	}
	return w
}

// prhevHeavyDirect is the heavy PR's own contribution, read straight off its rows with no shared
// code path to prhevCompute: one merge in the bucket holding its first merge, one close in every
// bucket holding at least one of its closes (with the source of the earliest of them).
func prhevHeavyDirect(evs []prhevEv, starts, ends []time.Time) prhevWant {
	w := prhevWant{merged: make([]int64, len(starts)), closed: make([]int64, len(starts))}
	for _, e := range evs {
		if !e.firstMerge {
			continue
		}
		for b := range starts {
			if !e.at().Before(starts[b]) && e.at().Before(ends[b]) {
				w.merged[b]++
				if e.src == "provider" {
					w.mProv++
				} else {
					w.mFall++
				}
			}
		}
	}
	for b := range starts {
		var best *prhevEv
		for i := range evs {
			e := &evs[i]
			if e.toState != "closed" || e.at().Before(starts[b]) || !e.at().Before(ends[b]) {
				continue
			}
			if best == nil || e.at().Before(best.at()) || (e.at().Equal(best.at()) && e.id < best.id) {
				best = e
			}
		}
		if best != nil {
			w.closed[b]++
			if best.src == "provider" {
				w.cProv++
			} else {
				w.cFall++
			}
		}
	}
	return w
}

// prhevCheckHeavyDiff asserts with - without == the heavy PR's own contribution, field by field.
func prhevCheckHeavyDiff(with, without, heavy prhevWant) error {
	for b := range with.merged {
		if d := with.merged[b] - without.merged[b]; d != heavy.merged[b] {
			return fmt.Errorf("bucket %d merged: with-without = %d, heavy PR's own = %d", b, d, heavy.merged[b])
		}
		if d := with.closed[b] - without.closed[b]; d != heavy.closed[b] {
			return fmt.Errorf("bucket %d closed: with-without = %d, heavy PR's own = %d", b, d, heavy.closed[b])
		}
	}
	for _, f := range []struct {
		name          string
		with, without int64
		heavy         int64
	}{
		{"merged provider", with.mProv, without.mProv, heavy.mProv},
		{"merged observation", with.mFall, without.mFall, heavy.mFall},
		{"closed provider", with.cProv, without.cProv, heavy.cProv},
		{"closed observation", with.cFall, without.cFall, heavy.cFall},
		{"bootstrap merged", with.bootMerged, without.bootMerged, heavy.bootMerged},
		{"bootstrap closed", with.bootCl, without.bootCl, heavy.bootCl},
	} {
		if d := f.with - f.without; d != f.heavy {
			return fmt.Errorf("%s: with-without = %d, heavy PR's own = %d", f.name, d, f.heavy)
		}
	}
	return nil
}

// ---- run end to merge oracle (PRD 4892 M2) ------------------------------------------------

// prhevRunEnd is the expected run end to merge of a window: the counted first merges split into the
// measured ones (a finished delivery run of the scope ended at or before the merge's event time) and
// the others, the measured ones split by the merge's time source, and the seconds of every measured
// gap. It is computed here from the SQL-loaded events and run finish times, with no code shared with
// the reader.
type prhevRunEnd struct {
	measured, none, prov, fall int64
	gaps                       []float64 // sorted ascending
}

// prhevRunEndOf counts the window's first merges the way the PRD states it: a first merge counts once
// at its event time unless it is an observation-only bootstrap; its run end is the latest finish of
// the PR's finished delivery runs that is not after the merge.
func prhevRunEndOf(events map[prhevPR][]prhevEv, runEnds map[prhevPR][]time.Time, starts, ends []time.Time, skip *prhevPR) prhevRunEnd {
	var w prhevRunEnd
	for key, evs := range events {
		if skip != nil && key == *skip {
			continue
		}
		for _, e := range evs {
			if !e.firstMerge || (e.bootstrap && e.src == "observation_fallback") {
				continue
			}
			at := e.at()
			if prhevBucket(starts, ends, at) < 0 {
				continue
			}
			var latest *time.Time
			for i := range runEnds[key] {
				if f := runEnds[key][i]; !f.After(at) && (latest == nil || f.After(*latest)) {
					latest = &runEnds[key][i]
				}
			}
			if latest == nil {
				w.none++
				continue
			}
			w.measured++
			if e.src == "provider" {
				w.prov++
			} else {
				w.fall++
			}
			w.gaps = append(w.gaps, at.Sub(*latest).Seconds())
		}
	}
	sort.Float64s(w.gaps)
	return w
}

// pct is the linear-interpolation percentile p (0..1) of the gaps, nil when none is measured.
func (r prhevRunEnd) pct(p float64) *float64 {
	if len(r.gaps) == 0 {
		return nil
	}
	pos := p * float64(len(r.gaps)-1)
	lo := int(math.Floor(pos))
	hi := min(lo+1, len(r.gaps)-1)
	v := r.gaps[lo] + (pos-float64(lo))*(r.gaps[hi]-r.gaps[lo])
	return &v
}

// prhevHeavyRunEndDirect is the heavy PR's own contribution, read straight off its rows: its first
// merge, when the window holds it, is measured against the latest of its runs that ended by then.
func prhevHeavyRunEndDirect(evs []prhevEv, fins []time.Time, starts, ends []time.Time) prhevRunEnd {
	var w prhevRunEnd
	for _, e := range evs {
		if !e.firstMerge || prhevBucket(starts, ends, e.at()) < 0 {
			continue
		}
		var best time.Time
		for _, f := range fins {
			if !f.After(e.at()) && f.After(best) {
				best = f
			}
		}
		if best.IsZero() {
			w.none++
			continue
		}
		w.measured++
		if e.src == "provider" {
			w.prov++
		} else {
			w.fall++
		}
		w.gaps = append(w.gaps, e.at().Sub(best).Seconds())
	}
	return w
}

// prhevCheckRunEndHeavyDiff asserts with - without == the heavy PR's own contribution, and that the
// heavy PR's own gap is the seed's (prhevHeavyRunEndGap) whenever it is measured.
func prhevCheckRunEndHeavyDiff(with, without, heavy prhevRunEnd) error {
	for _, f := range []struct {
		name                 string
		with, without, heavy int64
	}{
		{"measured", with.measured, without.measured, heavy.measured},
		{"no_run_end", with.none, without.none, heavy.none},
		{"provider", with.prov, without.prov, heavy.prov},
		{"observation_fallback", with.fall, without.fall, heavy.fall},
	} {
		if d := f.with - f.without; d != f.heavy {
			return fmt.Errorf("run end %s: with-without = %d, heavy PR's own = %d", f.name, d, f.heavy)
		}
	}
	for _, g := range heavy.gaps {
		if math.Abs(g-prhevHeavyRunEndGap) > 1e-6 {
			return fmt.Errorf("heavy PR run end gap = %v s, the seed's is %v s", g, prhevHeavyRunEndGap)
		}
	}
	return nil
}

// prhevNumber is a nullable number with its reason, as the responses carry it.
type prhevNumber struct {
	Value  *float64 `json:"value"`
	Reason *string  `json:"reason"`
}

// prhevCheckNumber requires got to be the oracle's percentile v to 1e-6 s with no reason, or, when
// the oracle has none (nothing measured), null with the reason no_merge_history.
func prhevCheckNumber(name string, got prhevNumber, v *float64) error {
	if v == nil {
		if got.Value != nil || got.Reason == nil || *got.Reason != "no_merge_history" {
			return fmt.Errorf("%s = %+v, oracle: null with no_merge_history", name, got)
		}
		return nil
	}
	if got.Value == nil || got.Reason != nil || math.Abs(*got.Value-*v) > 1e-6 {
		return fmt.Errorf("%s = %+v, oracle %v", name, got, *v)
	}
	return nil
}

// prhevCompareFlowRunEnd checks all five members of Flow's run_end_to_merge against want.
func prhevCompareFlowRunEnd(raw json.RawMessage, want prhevRunEnd) error {
	if len(raw) == 0 || string(raw) == "null" {
		return errors.New("run_end_to_merge absent")
	}
	var got struct {
		P50         prhevNumber `json:"p50_seconds"`
		P90         prhevNumber `json:"p90_seconds"`
		Measured    int64       `json:"measured"`
		NoRunEnd    int64       `json:"no_run_end"`
		TimeSources struct {
			Provider            int64 `json:"provider"`
			ObservationFallback int64 `json:"observation_fallback"`
		} `json:"time_sources"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&got); err != nil {
		return fmt.Errorf("decode run_end_to_merge: %w", err)
	}
	for _, f := range []struct {
		name      string
		got, want int64
	}{
		{"measured", got.Measured, want.measured},
		{"no_run_end", got.NoRunEnd, want.none},
		{"time_sources.provider", got.TimeSources.Provider, want.prov},
		{"time_sources.observation_fallback", got.TimeSources.ObservationFallback, want.fall},
	} {
		if f.got != f.want {
			return fmt.Errorf("run_end_to_merge.%s = %d, oracle %d", f.name, f.got, f.want)
		}
	}
	if err := prhevCheckNumber("run_end_to_merge.p50_seconds", got.P50, want.pct(0.5)); err != nil {
		return err
	}
	return prhevCheckNumber("run_end_to_merge.p90_seconds", got.P90, want.pct(0.9))
}

// prhevCompareQualityRunEnd checks Quality's rework.run_end_to_merge_seconds against the oracle p50.
func prhevCompareQualityRunEnd(raw json.RawMessage, want prhevRunEnd) error {
	if len(raw) == 0 || string(raw) == "null" {
		return errors.New("rework absent")
	}
	var got struct {
		RunEndToMergeSeconds prhevNumber `json:"run_end_to_merge_seconds"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		return fmt.Errorf("decode rework: %w", err)
	}
	return prhevCheckNumber("rework.run_end_to_merge_seconds", got.RunEndToMergeSeconds, want.pct(0.5))
}

// TestPRHistoryRunEndOracleSelfCheck pins the run end oracle's own arithmetic on the PRD example
// (gaps of 100 s, 200 s and 1000 s give p50 200 and p90 840), without a database: a wrong oracle
// would otherwise agree with a wrong reader.
func TestPRHistoryRunEndOracleSelfCheck(t *testing.T) {
	day := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	starts, ends := []time.Time{day}, []time.Time{day.AddDate(0, 0, 30)}
	repo := uuid.New()
	events := map[prhevPR][]prhevEv{}
	runEnds := map[prhevPR][]time.Time{}
	for i, gap := range []time.Duration{100 * time.Second, 200 * time.Second, 1000 * time.Second} {
		k := prhevPR{repo, int64(i + 1)}
		at := day.Add(time.Duration(i+1) * time.Hour)
		events[k] = []prhevEv{{id: int64(i + 1), firstMerge: true, toState: "merged", src: "provider", provAt: &at, obsAt: at.Add(time.Minute)}}
		runEnds[k] = []time.Time{at.Add(-gap), at.Add(-gap - time.Hour), at.Add(time.Minute)} // only the first counts
	}
	none := prhevPR{repo, 9} // an observation-timed merge whose only run ended after it
	nAt := day.Add(9 * time.Hour)
	events[none] = []prhevEv{{id: 9, firstMerge: true, toState: "merged", src: "observation_fallback", obsAt: nAt}}
	runEnds[none] = []time.Time{nAt.Add(time.Second)}

	w := prhevRunEndOf(events, runEnds, starts, ends, nil)
	if w.measured != 3 || w.none != 1 || w.prov != 3 || w.fall != 0 {
		t.Fatalf("oracle counts = %+v", w)
	}
	if p50, p90 := w.pct(0.5), w.pct(0.9); p50 == nil || p90 == nil || *p50 != 200 || math.Abs(*p90-840) > 1e-9 {
		t.Fatalf("oracle p50 %v p90 %v, want 200 and 840", p50, p90)
	}
	skip := prhevPR{repo, 3}
	if wo := prhevRunEndOf(events, runEnds, starts, ends, &skip); wo.measured != 2 || w.measured-wo.measured != prhevHeavyRunEndDirect(events[skip], runEnds[skip], starts, ends).measured {
		t.Fatalf("without PR 3: %+v", wo)
	}
	if empty := prhevRunEndOf(map[prhevPR][]prhevEv{}, nil, starts, ends, nil); empty.pct(0.5) != nil || empty.pct(0.9) != nil {
		t.Fatal("an empty oracle has percentiles")
	}
}

// The response's pr_outcomes member, values only.
type prhevOutcomes struct {
	HistoryStart *time.Time `json:"history_start"`
	Buckets      []struct {
		Index  int `json:"index"`
		Merged struct {
			Value *int64 `json:"value"`
		} `json:"merged"`
		Closed struct {
			Value *int64 `json:"value"`
		} `json:"closed"`
	} `json:"buckets"`
	MergedTimeSources struct {
		Provider            int64 `json:"provider"`
		ObservationFallback int64 `json:"observation_fallback"`
	} `json:"merged_time_sources"`
	ClosedTimeSources struct {
		Provider            int64 `json:"provider"`
		ObservationFallback int64 `json:"observation_fallback"`
	} `json:"closed_time_sources"`
	BootstrapWithoutTime struct {
		Merged int64 `json:"merged"`
		Closed int64 `json:"closed"`
	} `json:"bootstrap_without_time"`
}

// prhevCompareOutcomes returns the first difference between a response's pr_outcomes and want
// (and the number of differing fields), or nil. Values only: coverage and reasons are not compared.
func prhevCompareOutcomes(raw json.RawMessage, want prhevWant, wantStart *time.Time) error {
	if len(raw) == 0 || string(raw) == "null" {
		return errors.New("pr_outcomes absent")
	}
	var got prhevOutcomes
	if err := json.Unmarshal(raw, &got); err != nil {
		return fmt.Errorf("decode pr_outcomes: %w", err)
	}
	var first string
	diffs := 0
	note := func(format string, a ...any) {
		if diffs == 0 {
			first = fmt.Sprintf(format, a...)
		}
		diffs++
	}
	if len(got.Buckets) != len(want.merged) {
		return fmt.Errorf("pr_outcomes has %d buckets, want %d", len(got.Buckets), len(want.merged))
	}
	val := func(p *int64) string {
		if p == nil {
			return "null"
		}
		return strconv.FormatInt(*p, 10)
	}
	for i, b := range got.Buckets {
		if b.Merged.Value == nil || *b.Merged.Value != want.merged[i] {
			note("bucket %d merged = %s, oracle %d", i, val(b.Merged.Value), want.merged[i])
		}
		if b.Closed.Value == nil || *b.Closed.Value != want.closed[i] {
			note("bucket %d closed = %s, oracle %d", i, val(b.Closed.Value), want.closed[i])
		}
	}
	for _, f := range []struct {
		name      string
		got, want int64
	}{
		{"merged_time_sources.provider", got.MergedTimeSources.Provider, want.mProv},
		{"merged_time_sources.observation_fallback", got.MergedTimeSources.ObservationFallback, want.mFall},
		{"closed_time_sources.provider", got.ClosedTimeSources.Provider, want.cProv},
		{"closed_time_sources.observation_fallback", got.ClosedTimeSources.ObservationFallback, want.cFall},
		{"bootstrap_without_time.merged", got.BootstrapWithoutTime.Merged, want.bootMerged},
		{"bootstrap_without_time.closed", got.BootstrapWithoutTime.Closed, want.bootCl},
	} {
		if f.got != f.want {
			note("%s = %d, oracle %d", f.name, f.got, f.want)
		}
	}
	switch {
	case wantStart == nil && got.HistoryStart != nil:
		note("history_start = %s, oracle null", got.HistoryStart.UTC().Format(time.RFC3339Nano))
	case wantStart != nil && (got.HistoryStart == nil || !got.HistoryStart.Equal(*wantStart)):
		note("history_start = %v, oracle %s", got.HistoryStart, wantStart.UTC().Format(time.RFC3339Nano))
	}
	if diffs > 0 {
		return fmt.Errorf("%d differences from the oracle; first: %s", diffs, first)
	}
	return nil
}

// prhevScope is the oracle's raw material for one scope: every history event of the PRs a scope
// reads, and the earliest first observation among them.
type prhevScope struct {
	events map[prhevPR][]prhevEv
	// runEnds is the finish time of every finished delivery run of the scope, per PR.
	runEnds map[prhevPR][]time.Time
	start   *time.Time
	rows    int
	runRows int
}

// prhevLoadScope reads the scope with its own statements: the PR set first (distinct pairs of
// delivery runs, with the connection owner matching the user on the owner scope), then their
// heads and events.
func prhevLoadScope(ctx context.Context, c *pgx.Conn, owner, repo uuid.UUID) (prhevScope, error) {
	from := ` FROM runs r`
	args := []any{runkind.Delivery()}
	cond := ` WHERE r.mr_iid IS NOT NULL AND r.kind = ANY($1::text[])`
	if owner != uuid.Nil {
		from += ` JOIN repos rp ON rp.id = r.repo_id JOIN forge_connections fc ON fc.id = rp.connection_id`
		args = append(args, owner)
		cond += ` AND r.user_id = $2 AND fc.user_id = $2`
	}
	if repo != uuid.Nil {
		args = append(args, repo)
		cond += ` AND r.repo_id = $` + strconv.Itoa(len(args))
	}
	scope := `SELECT DISTINCT r.repo_id, r.mr_iid` + from + cond

	out := prhevScope{events: map[prhevPR][]prhevEv{}, runEnds: map[prhevPR][]time.Time{}}
	hrows, err := c.Query(ctx, `SELECT min(h.created_at) FROM pr_history_heads h JOIN (`+scope+`) s ON s.repo_id = h.repo_id AND s.mr_iid = h.mr_iid`, args...)
	if err != nil {
		return out, fmt.Errorf("scope heads: %w", err)
	}
	for hrows.Next() {
		if err := hrows.Scan(&out.start); err != nil {
			hrows.Close()
			return out, fmt.Errorf("scope heads scan: %w", err)
		}
	}
	hrows.Close()
	if err := hrows.Err(); err != nil {
		return out, err
	}

	erows, err := c.Query(ctx, `SELECT e.repo_id, e.mr_iid, e.id, e.first_merge, e.to_state, e.time_source, e.provider_at, e.observed_at, e.bootstrap
	  FROM pr_history_events e
	  JOIN pr_history_heads h ON h.repo_id = e.repo_id AND h.mr_iid = e.mr_iid
	  JOIN (`+scope+`) s ON s.repo_id = e.repo_id AND s.mr_iid = e.mr_iid`, args...)
	if err != nil {
		return out, fmt.Errorf("scope events: %w", err)
	}
	defer erows.Close()
	for erows.Next() {
		var k prhevPR
		var e prhevEv
		if err := erows.Scan(&k.repo, &k.mr, &e.id, &e.firstMerge, &e.toState, &e.src, &e.provAt, &e.obsAt, &e.bootstrap); err != nil {
			return out, fmt.Errorf("scope events scan: %w", err)
		}
		out.events[k] = append(out.events[k], e)
		out.rows++
	}
	if err := erows.Err(); err != nil {
		return out, err
	}

	// The run ends: the finish time of every finished delivery run of the scope (the same filters as
	// the PR set), kept per PR for the run end oracle.
	rrows, err := c.Query(ctx, `SELECT r.repo_id, r.mr_iid, r.finished_at`+from+cond+` AND r.finished_at IS NOT NULL`, args...)
	if err != nil {
		return out, fmt.Errorf("scope runs: %w", err)
	}
	defer rrows.Close()
	for rrows.Next() {
		var k prhevPR
		var fin time.Time
		if err := rrows.Scan(&k.repo, &k.mr, &fin); err != nil {
			return out, fmt.Errorf("scope runs scan: %w", err)
		}
		out.runEnds[k] = append(out.runEnds[k], fin)
		out.runRows++
	}
	return out, rrows.Err()
}

// ---- measurement ------------------------------------------------------------------------

func prhevRank(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[max(int(math.Ceil(p*float64(len(sorted))))-1, 0)]
}

func prhevSum(v []int64) (n int64) {
	for _, x := range v {
		n += x
	}
	return n
}

func prhevMs(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

type prhevSession struct {
	t        *testing.T
	f        *anFixture
	owner    uuid.UUID
	jwtAdmin string
	jwtOwner string
}

func (s *prhevSession) do(c prhevCase) (time.Duration, int, []byte) {
	jwt := s.jwtAdmin
	if c.owner {
		jwt = s.jwtOwner
	}
	serve := cookieReqPrepared(s.t, s.f.router, http.MethodGet, c.path, jwt, "")
	start := time.Now()
	rec := serve()
	el := time.Since(start)
	return el, rec.Code, rec.Body.Bytes()
}

func prhevCases(owner, heavyRepo uuid.UUID) []prhevCase {
	var cases []prhevCase
	for _, section := range []string{"spend", "quality", "flow"} {
		for _, w := range []string{"7d", "30d", "90d", "all"} {
			cases = append(cases, prhevCase{name: section + "-owner-" + w, section: section, scope: "owner", window: w, owner: true,
				path: "/api/analytics/" + section + "?window=" + w})
		}
		for _, w := range []string{"7d", "30d", "90d"} {
			cases = append(cases, prhevCase{name: section + "-admin-" + w, section: section, scope: "admin", window: w,
				path: "/api/admin/analytics/" + section + "?window=" + w})
		}
		for _, w := range []string{"7d", "30d", "90d"} {
			cases = append(cases, prhevCase{name: section + "-owner-repo-" + w, section: section, scope: "owner-repo", window: w, owner: true, repo: heavyRepo,
				path: "/api/analytics/" + section + "?window=" + w + "&repo=" + heavyRepo.String()})
		}
	}
	return cases
}

func prhevFilter(cases []prhevCase) []prhevCase {
	only := os.Getenv("UZI_PRH_ONLY")
	if only == "" {
		return cases
	}
	var out []prhevCase
	for _, c := range cases {
		for _, f := range strings.Split(only, ",") {
			if f != "" && strings.Contains(c.name, f) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// TestAnalyticsPRHistoryReadsEvidenceLiveDB times Spend, Quality and Flow through the router on
// the PR history seed. It never seeds: the preflight fails unless the seed is present and its
// fingerprint equals UZI_PR_HISTORY_FINGERPRINT. The only rows it writes are the admin session
// user the fixture creates (removed by the fixture's cleanup).
func TestAnalyticsPRHistoryReadsEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_ANALYTICS_PR_HISTORY_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_PR_HISTORY_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	dsn, owner := prhevPreflight(t, false)
	wantFP := os.Getenv("UZI_PR_HISTORY_FINGERPRINT")
	if wantFP == "" {
		t.Fatal("UZI_PR_HISTORY_FINGERPRINT not set; pass the value the seed printed as PRH-SEED FINGERPRINT")
	}
	log := prhevOpenLog(t)
	ctx := context.Background()
	label := os.Getenv("UZI_PRH_LABEL")
	if label == "" {
		label = "unlabeled"
	}
	n, warm := prhevEnvInt("UZI_PRH_N", 25), prhevEnvInt("UZI_PRH_WARM", 2)
	expect := os.Getenv("UZI_PRH_EXPECT_OUTCOMES") == "1"
	expectRunEnd := os.Getenv("UZI_PRH_EXPECT_RUN_END") == "1"

	dbc, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = dbc.Close(ctx) })
	gotFP, heavy, err := prhevFingerprint(ctx, dbc)
	if err != nil {
		t.Fatal(err)
	}
	if gotFP != wantFP {
		t.Fatalf("the seed changed since the fingerprint was taken:\n got  %s\n want %s", gotFP, wantFP)
	}
	if heavy.user != owner {
		t.Fatalf("heavy repo belongs to %s, want %s", heavy.user, owner)
	}
	log("PRH-RUN label=%s fingerprint_ok=true expect_outcomes=%v expect_run_end=%v n=%d warm=%d heavy_user=%s heavy_repo=%s", label, expect, expectRunEnd, n, warm, owner, heavy.repo)

	f := newAnFixture(t, 2026)
	f.now = prhevNow(t)
	allStart, err := prhevOwnerAllStart(ctx, dbc, owner, f.now)
	if err != nil {
		t.Fatal(err)
	}
	s := &prhevSession{t: t, f: f, owner: owner}
	admin := f.user(true)
	s.jwtAdmin, s.jwtOwner = cliMintJWT(t, f.pool, admin), cliMintJWT(t, f.pool, owner)

	scopes := map[string]*prhevScope{}
	loadScope := func(c prhevCase) *prhevScope {
		key := c.scope
		if sc, ok := scopes[key]; ok {
			return sc
		}
		var o, r uuid.UUID
		if c.owner {
			o = owner
		}
		r = c.repo
		started := time.Now()
		sc, err := prhevLoadScope(ctx, dbc, o, r)
		if err != nil {
			t.Fatalf("oracle scope %s: %v", key, err)
		}
		hk := prhevPR{heavy.repo, heavy.mr}
		if len(sc.events[hk]) == 0 {
			t.Fatalf("oracle scope %s does not contain the heavy PR", key)
		}
		log("PRH-ORACLE-SCOPE label=%s scope=%s prs=%d event_rows=%d run_rows=%d load_ms=%.0f", label, key, len(sc.events), sc.rows, sc.runRows, prhevMs(time.Since(started)))
		scopes[key] = &sc
		return &sc
	}

	failedCases := 0
	cases := prhevFilter(prhevCases(owner, heavy.repo))
	for _, c := range cases {
		var fails []string
		fail := func(format string, a ...any) {
			if len(fails) < 3 {
				fails = append(fails, fmt.Sprintf(format, a...))
			}
		}
		oracleOn := expect && (c.section == "spend" || c.section == "quality")
		runEndOn := expectRunEnd && (c.section == "flow" || c.section == "quality")

		// Untimed probe: the bucket bounds, and the oracle for them.
		_, code, body := s.do(c)
		var want, without prhevWant
		var wantRE, withoutRE prhevRunEnd
		var wantStart *time.Time
		var boundsKey string
		if code != http.StatusOK {
			fail("probe status %d: %.120s", code, strings.TrimSpace(string(body)))
		} else if env, err := prhevValidate(body, c, owner, f.now, allStart); err != nil {
			fail("probe: %v", err)
		} else {
			starts, ends := env.bounds()
			boundsKey = fmt.Sprint(starts, ends)
			if runEndOn {
				sc := loadScope(c)
				hk := prhevPR{heavy.repo, heavy.mr}
				wantRE = prhevRunEndOf(sc.events, sc.runEnds, starts, ends, nil)
				withoutRE = prhevRunEndOf(sc.events, sc.runEnds, starts, ends, &hk)
				if err := prhevCheckRunEndHeavyDiff(wantRE, withoutRE, prhevHeavyRunEndDirect(sc.events[hk], sc.runEnds[hk], starts, ends)); err != nil {
					fail("heavy PR run end contribution: %v", err)
				}
				if c.scope == "owner-repo" {
					// The heavy repo holds the heavy PR alone: its one first merge is measured against its
					// later run.
					if p50, p90 := wantRE.pct(0.5), wantRE.pct(0.9); wantRE.measured != 1 || wantRE.none != 0 || p50 == nil || p90 == nil ||
						math.Abs(*p50-prhevHeavyRunEndGap) > 1e-6 || math.Abs(*p90-prhevHeavyRunEndGap) > 1e-6 {
						fail("heavy repo run end oracle = %+v, want measured 1 and the %v s gap", wantRE, prhevHeavyRunEndGap)
					}
				}
			}
			if oracleOn {
				sc := loadScope(c)
				hk := prhevPR{heavy.repo, heavy.mr}
				want = prhevCompute(sc.events, starts, ends, nil)
				without = prhevCompute(sc.events, starts, ends, &hk)
				wantStart = sc.start
				if err := prhevCheckHeavyDiff(want, without, prhevHeavyDirect(sc.events[hk], starts, ends)); err != nil {
					fail("heavy PR contribution: %v", err)
				}
			}
		}

		durs := make([]time.Duration, 0, n)
		for i := 0; i < warm+n; i++ {
			el, code, body := s.do(c)
			var problem string
			if code != http.StatusOK {
				problem = fmt.Sprintf("status %d: %.120s", code, strings.TrimSpace(string(body)))
			} else if env, err := prhevValidate(body, c, owner, f.now, allStart); err != nil {
				problem = err.Error()
			} else {
				if starts, ends := env.bounds(); boundsKey != "" && fmt.Sprint(starts, ends) != boundsKey {
					problem = "bucket bounds differ from the probe's"
				} else if oracleOn {
					if err := prhevCompareOutcomes(env.PROutcomes, want, wantStart); err != nil {
						problem = err.Error()
					}
				}
				if problem == "" && runEndOn {
					var err error
					if c.section == "flow" {
						err = prhevCompareFlowRunEnd(env.RunEndToMerge, wantRE)
					} else {
						err = prhevCompareQualityRunEnd(env.Rework, wantRE)
					}
					if err != nil {
						problem = err.Error()
					}
				}
			}
			if problem != "" {
				fail("sample %d: %s", i, problem)
			}
			if i >= warm {
				durs = append(durs, el)
			}
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		p50, p95, mx := prhevRank(durs, 0.5), prhevRank(durs, 0.95), time.Duration(0)
		if len(durs) > 0 {
			mx = durs[len(durs)-1]
		}
		ok := len(fails) == 0 && p95 <= prhevP95Limit
		if p95 > prhevP95Limit {
			fail("p95 %.1f ms over the %s limit", prhevMs(p95), prhevP95Limit)
		}
		if !ok {
			failedCases++
		}
		log("PRH-CASE %s case=%s section=%s scope=%s window=%s n=%d p50_ms=%.1f p95_ms=%.1f max_ms=%.1f oracle=%v ok=%v",
			label, c.name, c.section, c.scope, c.window, len(durs), prhevMs(p50), prhevMs(p95), prhevMs(mx), oracleOn, ok)
		if oracleOn {
			// What the oracle expected, so a run of all zeros cannot pass unnoticed.
			var merged, closed int64
			for i := range want.merged {
				merged, closed = merged+want.merged[i], closed+want.closed[i]
			}
			log("PRH-ORACLE %s case=%s buckets=%d merged=%d closed=%d merged_prov=%d merged_obs=%d closed_prov=%d closed_obs=%d bootstrap_merged=%d bootstrap_closed=%d without_heavy_closed=%d",
				label, c.name, len(want.merged), merged, closed, want.mProv, want.mFall, want.cProv, want.cFall, want.bootMerged, want.bootCl, prhevSum(without.closed))
		}
		for _, m := range fails {
			log("PRH-FAIL %s case=%s %s", label, c.name, m)
		}
		if runEndOn {
			p50, p90 := -1.0, -1.0 // -1 prints for "none measured"
			if v := wantRE.pct(0.5); v != nil {
				p50 = *v
			}
			if v := wantRE.pct(0.9); v != nil {
				p90 = *v
			}
			log("PRH-ORACLE-RUNEND %s case=%s measured=%d no_run_end=%d provider=%d observation_fallback=%d p50_s=%.6f p90_s=%.6f without_heavy_measured=%d",
				label, c.name, wantRE.measured, wantRE.none, wantRE.prov, wantRE.fall, p50, p90, withoutRE.measured)
		}
	}
	verdict := prhevVerdict(failedCases, n, warm, len(cases), len(prhevCases(owner, heavy.repo)))
	log("PRH-RESULT %s label=%s cases=%d failed=%d n=%d warm=%d oracles=%s", verdict, label, len(cases), failedCases, n, warm, prhevOracleScope(expect, expectRunEnd))
	if failedCases > 0 {
		t.Fatalf("%d of %d cases failed", failedCases, len(cases))
	}
	if verdict != "PASS" {
		t.Skipf("%s: a reduced workload (n=%d warm=%d, %d of %d cases) is not a gate measurement", verdict, n, warm, len(cases), len(prhevCases(owner, heavy.repo)))
	}
}

// prhevVerdict is the timing run's verdict: FAIL on any failed case; DRY-RUN when the workload
// is smaller than the approved gate (fewer than 25 measured or 2 warm-up requests per case, or a
// UZI_PRH_ONLY filter that dropped cases), so a reduced run can never read as a PASS.
func prhevVerdict(failed, n, warm, cases, total int) string {
	switch {
	case failed > 0:
		return "FAIL"
	case n < 25 || warm < 2 || cases < total || total == 0:
		return "DRY-RUN"
	default:
		return "PASS"
	}
}

// prhevOracleScope names which candidate oracles ran: none for a base run, outcomes for the M1
// candidate gate, outcomes+run_end for the M2 candidate gate.
func prhevOracleScope(outcomes, runEnd bool) string {
	switch {
	case outcomes && runEnd:
		return "outcomes+run_end"
	case outcomes:
		return "outcomes"
	case runEnd:
		return "run_end"
	default:
		return "none(base)"
	}
}

// TestPRHistoryValidateBucketBounds is a pure test (no database) of the bucket bounds checks in
// prhevValidate: a valid envelope passes and each defect is refused.
func TestPRHistoryValidateBucketBounds(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) // a Friday
	owner := uuid.MustParse("00000000-0000-0000-0000-0000000000a1")
	day := func(n int) time.Time { return time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC).AddDate(0, 0, n) }
	type bk struct{ s, e time.Time }
	body := func(window string, bs []bk, generated time.Time) []byte {
		var parts []string
		for _, b := range bs {
			parts = append(parts, fmt.Sprintf(`{"start":%q,"end":%q}`, b.s.Format(time.RFC3339), b.e.Format(time.RFC3339)))
		}
		return []byte(fmt.Sprintf(`{"scope":{"route":"owner","user":%q},"generated_at":%q,"window":%q,"buckets":[%s]}`,
			owner, generated.Format(time.RFC3339), window, strings.Join(parts, ",")))
	}
	// daily: seven day buckets ending at now.
	daily := func() []bk {
		var bs []bk
		for i := -6; i <= 0; i++ {
			e := day(i + 1)
			if i == 0 {
				e = now
			}
			bs = append(bs, bk{day(i), e})
		}
		return bs
	}
	// weekly: Monday 2026-11-02 start, three weekly buckets (Nov 2, 9, 16), the last ending at now.
	monday := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	weekly := func() []bk {
		return []bk{{monday, monday.AddDate(0, 0, 7)}, {monday.AddDate(0, 0, 7), monday.AddDate(0, 0, 14)}, {monday.AddDate(0, 0, 14), now}}
	}
	// long: buckets of w weeks from longMonday, the last ending at now.
	longMonday := time.Date(2024, 9, 2, 0, 0, 0, 0, time.UTC)
	long := func(w int) []bk {
		var bs []bk
		for s := longMonday; s.Before(now); s = s.AddDate(0, 0, 7*w) {
			e := s.AddDate(0, 0, 7*w)
			if !e.Before(now) {
				e = now
			}
			bs = append(bs, bk{s, e})
		}
		return bs
	}
	check := func(window string, bs []bk, allStart *time.Time) error {
		_, err := prhevValidate(body(window, bs, now), prhevCase{window: window, owner: true}, owner, now, allStart)
		return err
	}
	if err := check("7d", daily(), nil); err != nil {
		t.Fatalf("valid 7d envelope refused: %v", err)
	}
	if err := check("all", weekly(), &monday); err != nil {
		t.Fatalf("valid all envelope refused: %v", err)
	}
	wrongMonday := monday.AddDate(0, 0, 1)
	// merged: two day buckets merged into one, so the first start, contiguity and the last end
	// still hold and only the count check can refuse it.
	merged := daily()
	merged[2].e = merged[3].e
	merged = append(merged[:3], merged[4:]...)
	gap := daily()
	gap[3].e = gap[3].e.Add(-time.Hour)
	shifted := daily()
	shifted[0].s = shifted[0].s.Add(time.Hour)
	lastEnd := daily()
	lastEnd[6].e = now.Add(time.Minute)
	allGap := weekly()
	allGap[1].e = allGap[1].e.AddDate(0, 0, 1)
	allCount := weekly()[:2]
	allCount[1].e = now
	for _, tc := range []struct {
		name   string
		window string
		bs     []bk
		start  *time.Time
	}{
		{"shifted first start", "7d", shifted, nil},
		{"last end is not now", "7d", lastEnd, nil},
		{"gap between buckets", "7d", gap, nil},
		{"wrong bucket count", "7d", merged, nil},
		{"wrong Monday", "all", weekly(), &wrongMonday},
		{"all gap", "all", allGap, &monday},
		{"all wrong count", "all", allCount, &monday},
		{"all without expected start", "all", weekly(), nil},
		{"all long history at one-week width", "all", long(1), &longMonday},
	} {
		if err := check(tc.window, tc.bs, tc.start); err == nil {
			t.Errorf("%s: envelope accepted, want refusal", tc.name)
		}
	}
	// Width doubling: 2024-09-02 (a Monday) to 2026-11-20 is 809 days, so one-week buckets would be
	// 809/7+1 = 116 > 104 and the width doubles to two weeks: 809/14+1 = 58 buckets.
	if n := len(long(2)); n != 58 {
		t.Fatalf("fixture has %d two-week buckets, want 58", n)
	}
	if err := check("all", long(2), &longMonday); err != nil {
		t.Errorf("valid two-week all envelope refused: %v", err)
	}
}
