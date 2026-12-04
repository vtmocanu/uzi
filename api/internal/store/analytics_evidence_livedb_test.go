//go:build analyticsevidence

package store_test

import (
	"context"
	"crypto/md5" //nolint:gosec // G501/G401: md5 is a content fingerprint for evidence comparison, not a security primitive
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #4684 (m5): plan and runtime evidence for the Spend statements and the options reads.
// This is a measurement harness, not a gate: it is compiled only with -tags analyticsevidence
// and runs only with UZI_ANALYTICS_PLAN_EVIDENCE=1 against a throwaway database (it
// TRUNCATEs users CASCADE) that carries the uzi_test_harness.database_marker row seeded by
// e2e/test-database-marker.sql; without it the run fails before touching anything. Run, one named package at a time:
//
//	cd api && UZI_ANALYTICS_PLAN_EVIDENCE=1 UZI_TEST_DATABASE_URL=... \
//	  go test -tags analyticsevidence -count=1 -v -timeout 50m \
//	  -run TestAnalyticsPlanEvidenceLiveDB ./internal/store
//
// Optional environment:
//
//	UZI_EVIDENCE_LOG        raw log path (appended); default stdout only
//	UZI_EVIDENCE_KEEP=1     leave the seed in place (default: TRUNCATE at the end)
//	UZI_EVIDENCE_RESEED=0   reuse an existing seed (skips the TRUNCATE and the seed). The
//	                        Reliability phase rewrites rows (landable-origin step), so a seed it
//	                        already ran on fails the run while the Spend phase is enabled: reseed,
//	                        or set UZI_EVIDENCE_SPEND=0
//	UZI_EVIDENCE_BASELINE=0 skip the baseline phase
//	UZI_EVIDENCE_INDEXES=   comma list of candidate numbers 1-7 (default 1,2,3,4; "" or "0" none; 5 is the #4731 Capacity candidate, 6-7 the #4730 Quality candidates)
//	UZI_EVIDENCE_ONLY=      comma list of workload-name substrings (cap- selects the #4731 capacity workloads)
//	UZI_EVIDENCE_RUNS=20    measured executions per workload and mode
//	UZI_EVIDENCE_MODES=     custom,generic (timing modes for the baseline)
//	UZI_EVIDENCE_SPEND=0    skip the Spend/options phase (and its candidate indexes)
//	UZI_EVIDENCE_RELIABILITY=0  skip the Reliability phase (issue #4685 m3)
//	UZI_EVIDENCE_REL_INDEX=0    skip the runs_terminal_end_idx before/after step
//	UZI_EVIDENCE_QUALITY_SEED=  1 adds the Quality seed extension (evSeedQuality) on a fresh seed;
//	                        0 (explicit) never adds it, and then the retained seed must carry no
//	                        Quality rows and no Quality workload may be selected; unset is auto (the
//	                        Spend phase is on and a quality- workload is selected). The knob only
//	                        affects fresh seeding (RESEED=0 skips seeding). Evidence recorded while
//	                        the extension ran unconditionally (from #4730 until #4747) used the
//	                        extended seed; earlier legacy timings stay valid for their original
//	                        seed, and a direct comparison needs matching seed and JIT settings.
//	                        Auto mode now gives the legacy population for a narrow
//	                        UZI_EVIDENCE_ONLY, for UZI_EVIDENCE_SPEND=0 and for Flow reseeds. The
//	                        HTTP recipe for TestQualityHTTPEvidenceLiveDB is
//	                        UZI_EVIDENCE_QUALITY_SEED=1 UZI_EVIDENCE_SPEND=0
//	                        UZI_EVIDENCE_RELIABILITY=0 UZI_EVIDENCE_KEEP=1 (the Reliability
//	                        phase rewrites fail_origin, which the Quality statements read).
//
// The Reliability phase also logs comparison-only evidence lines (no behaviour change):
// EVIDENCE-ENV, EVIDENCE-TREE and PLANNER-SETTINGS once; INPUT-FINGERPRINT (row counts, index
// definitions, runs by kind/status/fail_origin, recovery tables by state, value distributions of
// the non-uuid, non-timestamp, non-json, non-bytea columns) before and after the landable step;
// PLAN-SHAPE-INVENTORY (the required group/workload/stmt/mode keys, taken before UZI_EVIDENCE_ONLY
// filters) and one PLAN-SHAPE line per EXPLAIN (sql and args md5, full pre-order plan-node tree
// without timings); INDEX-FINGERPRINT (the effective index definitions) at rel-base and rel-idx; and
// PLANNER-STATS after the rel-base and rel-idx pins (diagnostic only, in its earlier format; the
// rel-final entry logs STATS-RECORD lines but no PLANNER-STATS). Since issue #4921 the
// phases also prove the planner statistics equal (STATS-RECORD, STATS-COMPLETE, STATS-CHECK); the
// next section is that proof.
//
// Planner-statistics proof (issue #4921). Two databases built from one archive and measured by the
// same code must hand the planner the same inputs, or a plan-shape or timing difference between
// them can be ANALYZE sampling noise instead of a code difference. Earlier evidence ran an ANALYZE
// per side and logged PLANNER-STATS as a diagnostic, because two samples differ. The mechanism
// that makes them equal:
//
//   - A full-sample ANALYZE, driven by a raised per-column statistics target on ONE designated
//     column per large table that no measured statement reads (runs.issue_description,
//     run_usage.credential_epoch_ordinal, cross_checks.plan_md, run_reviews.summary_md; evDesignatedColumn).
//     ANALYZE samples max over columns of 300 * attstattarget rows; when that is at least both the
//     block count and the live-row count at ANALYZE time, every block is read and every live row is
//     kept in physical order, so there is no random sampling. The MCV and histogram sizes stay
//     bounded by each column's own target (100). For each covered table where
//     max(exact live rows, current blocks) > 300 * 100 the pin runs
//     ALTER TABLE t ALTER COLUMN <designated> SET STATISTICS ceil(max / 300); the other tables keep
//     the default. After the rel-final entry the overrides are reset with SET STATISTICS DEFAULT.
//   - Prerequisites, each proven rather than assumed: identical rows (one archive, restored with
//     RESEED=0), identical physical order (the landable writes are ordered and deterministic: ids
//     are md5-derived, timestamps are literals, the INSERT...SELECT statements ORDER BY the source
//     run id, and the ONE UPDATE of runs (its three changes folded into one statement, so no row
//     is rewritten twice) runs with index, bitmap and index-only scans off after a plain EXPLAIN
//     showed one Seq Scan of runs, on a connection with synchronize_seqscans = off and no parallel
//     workers, with no other writer: no backend with an xid, no replication slot, no prepared
//     transaction, and no backend with only a snapshot (an xmin) that outlasts a 10 s settle with a
//     re-check every 50 ms, because a request whose 8 s client deadline expired is cancelled by pgx
//     asynchronously and its backend can hold a snapshot for a moment. The check runs before and
//     after the landable writes in EVERY mode (an unpaired run still needs the database run
//     with autovacuum off, which only a paired or stats-only run asserts); the check after the
//     writes also fails at once on any holder whose transaction started before the bound taken
//     after the landable writes (and their logging queries), which the settle never excuses. Only the pin and index checks are paired or stats-only: they run at the start of
//     every statistics pin and immediately before the rel-idx index build and the rel-final index
//     drop, and an ordinary unpaired run skips those three), identical
//     effective targets, identical collation and planner settings, one pinned database image
//     digest. Equality is PROVEN by per-phase records; any mismatch is an instrument failure,
//     never a measurement.
//   - Instrument failures: a needed target above 10000; a table needing coverage without a
//     designated column; any other column (index columns included) with a non-default target;
//     autovacuum or autoanalyze having touched a covered table in a paired or stats-only run.
//   - The pin (evPinStats, on a dedicated connection that captures notices): for every covered table
//     (evCoveredTables: the eight evFingerprintTables plus forge_connections and run_usage) assert
//     default_statistics_target = 100; the effective target is max(designated attstattarget, 100);
//     assert 300 * target >= max(count(*), current blocks); run ANALYZE VERBOSE and parse its INFO
//     line "<table>": scanned N of M pages, containing L live rows and D dead rows; S rows in sample,
//     E estimated total rows, requiring N = M = current blocks, S = L = count(*) and E = count(*)
//     (a missing or unparseable line fails); assert pg_class.reltuples = count(*).
//   - Phase entry (enterPhase) runs these steps before any EXPLAIN, timing or request of the phase:
//     1 pin (sup-base re-records without a new pin); 2 the afterPin test hook (nil in production);
//     3 collect STATS-RECORD lines; 4 dependency and record completeness without an EXPLAIN
//     (evSQLDeps over every statement the phase runs, views expanded from pg_depend and pg_rewrite
//     with the functions they call, every base table on the covered list, every covered table and
//     every index of a separate pg_index query recorded; logs STATS-COMPLETE); 5 equality against
//     the reference records (sup-base is also compared with this run's own rel-base records), after
//     which the phase's gate is passed; 6 a plain-EXPLAIN probe of every statement of the phase body
//     in both plan-cache modes (measured runs only), requiring every relation and index it names to
//     have a record. A failure logs STATS-CHECK FAIL, returns an error and no phase body runs.
//     Compared records: per table reltuples, relpages, relallvisible, block count, row count,
//     reloptions, target overrides, an md5 of the pg_stats rows in the earlier PLANNER-STATS
//     formula, an md5 over every pg_stats column, pg_stats_ext and pg_stats_ext_exprs counts and
//     md5s, a ctid:pk layout digest and a constraint-definition digest; per index reltuples,
//     relpages, block count, size, reloptions, OID rank within its table, definition and
//     expression-stats md5; the views and functions of
//     the statements' dependency closure (the expanded views and the application functions they
//     and the statements call: definition, volatility, cost), so an unrelated function cannot fail
//     a phase; the database collation, locale provider and collation version; and the planner
//     settings (with extra_float_digits, TimeZone, DateStyle, IntervalStyle, lc_messages and
//     parallel_leader_participation) read on
//     the harness connection and again inside store.RunAnalyticsSnapshot. Dates of the last ANALYZE
//     are not compared. The expansion fails closed: an application function that is not LANGUAGE sql
//     is followed through pg_depend and reported as unanalysable, an unresolved call, a relation of
//     another schema than the current one and pg_catalog, and an uncovered materialized view are
//     errors. The schema record digests ONE fixed set in every phase: the union of the dependency
//     closures of every phase's statements (the statements of the rel-base and rel-idx bodies plus
//     the static supporting and request-only statements of the sup-base body), computed once before
//     the first phase entry, so the records of different phases (sup-base against this run's own
//     rel-base, rel-final against the reference) compare equal; each phase keeps its own closure
//     for the completeness failures, which also fail when it reaches a view or function outside the
//     union. The pin connection sets lc_messages = C (SET lc_messages needs a superuser, or
//     GRANT SET ON PARAMETER lc_messages, which the throwaway postgres POSTGRES_USER of the harness
//     database provides) and every connection that renders compared text sets extra_float_digits = 3.
//   - Gate: each phase is announced (beginPhase) before its body runs; the rel-idx index build and
//     the rel-final index drop follow their announcement, while the landable writes and the
//     DROP INDEX IF EXISTS before rel-base run before the rel-base announcement (they are not an
//     EXPLAIN, timing or request). An EXPLAIN, timing or
//     request started before enterPhase passed the phase's gate is counted as a violation that
//     fails the run, so moving a phase entry after its body fails. The history-start reads
//     (evRelHistory, run while the workloads are built, before the rel-base gate) are plain
//     uncounted reads that cannot change statistics. A paired or stats-only run also asserts
//     autovacuum = off (and no autovacuum or autoanalyze of a covered table), and every pinned
//     table's pg_stats must list one row per analyzable column (an empty table: none, or the rows an
//     earlier ANALYZE left, which ANALYZE of an empty table does not delete).
//   - Diagnostics only (never compared or gating, not part of STATS-RECORD): STATS-DIAG with an md5
//     of all pg_settings, and BTREE-DIAG lines (pageinspect bt_metap level and fastlevel per btree
//     index, from an extension created WITH SCHEMA uzi_test_harness after the phase's records are
//     collected; level=unavailable when it cannot be created, and nothing fails).
//   - Ruled out: raising the session default_statistics_target (it enlarges every column's MCV and
//     histogram, changing the very inputs under test); analyze once and carry the statistics to the
//     other side (pg_dump --with-statistics is off by default and a pg_statistic copy is not
//     portable; the harness writes after a restore, so the ANALYZE it needs after the writes
//     overwrites carried statistics; PG18 pg_dump never carries CREATE STATISTICS data, none exists
//     today and the records still compare pg_stats_ext; and every phase changes planner inputs, so
//     the exchange would be per phase and cross-process anyway).
//   - Fidelity cost: the statistics are built from every row on both sides, so they are not those
//     an autovacuum sampled ANALYZE would produce; no production-plan claim follows from them.
//   - Residual: the btree height (the planner reads btm_fastlevel from the cached metapage, about
//     0.125 cost per level per descent) is a diagnostic only. A height-only cost difference would
//     not fail the equality check; a plan-shape difference it causes is still caught by the
//     PLAN-SHAPE comparison, and the BTREE-DIAG lines make it visible.
//   - Limits: the proof covers the covered tables, their indexes, the application views and
//     functions and the listed settings; it does not cover the buffer cache, the OS page cache or
//     host load, so a timing difference between two runs stays subject to the usual noise.
//
// Statistics-reference knobs (they need UZI_EVIDENCE_SPEND=0 and UZI_EVIDENCE_RESEED=0 and refuse
// to run otherwise; run the database with autovacuum off):
//
//	UZI_EVIDENCE_STATS_ONLY=1   the reference run: runs the landable writes and every phase entry
//	                        (pins, index build and drop, steps 1-5) for rel-base, sup-base (with
//	                        SUPPORTING on), rel-idx and rel-final, with no-op phase bodies (no
//	                        EXPLAIN, timing or request)
//	UZI_EVIDENCE_STATS_REF=<log>  the reference log (the UZI_EVIDENCE_LOG file of a stats-only run).
//	                        The reference must hold exactly one run (one EVIDENCE-ENV, one
//	                        EVIDENCE-TREE, one EVIDENCE-RUN COMPLETE) with SPEND=0 RESEED=0 and the
//	                        same ONLY, REL_INDEX, overlay hash and image digest as this run. Per
//	                        phase every STATS-RECORD must equal the reference's (a missing or extra
//	                        record, an errored record, a duplicate key or a field difference is
//	                        STATS-CHECK FAIL) before any EXPLAIN; without the knob the harness logs
//	                        STATS-CHECK UNPAIRED
//	EVIDENCE-RUN COMPLETE   logged by a cleanup only when the test did not fail, so a log without it
//	                        is a failed or interrupted run
//
// Tree identity: a pair or stats-only run needs a .evidence-tree file at the export root (the parent
// of the api module directory, the one place read: no further ancestor is searched) with the lines
// commit=<git get-tar-commit-id of the export>, overlay_sha256=<hash of the overlay files> and
// image_digest=<database image digest>; it is logged as EVIDENCE-TREE. TestAnalyticsPlanEvidenceCompare joins two measured logs
// (UZI_EVIDENCE_COMPARE_A and _B, UZI_EVIDENCE_COMPARE_MODE=repeat|historical,
// UZI_EVIDENCE_COMPARE_EXPECT=<commit>[,<base commit>]); it checks the statistics proof first (each
// PASS line's records= count included), then that each side carries every TIMING line its plan
// inventory requires and its REQUEST lines, each with its measurements, and
// reports side-by-side TIMING and REQUEST lines only for a fully clean comparison.
//
// Recipe: restore the retained seed into a fresh database container of the pinned image with
// autovacuum off; run the stats-only reference once; restore the seed again for each measured side
// and run it with UZI_EVIDENCE_STATS_REF=ref.log; compare the two logs. Every side gets its own
// restored database and the same export tree identity apart from the commit under test. Every
// command names its test with -run, so the harness and the call-site self-test below never run in
// one invocation:
//
//	reference: UZI_ANALYTICS_PLAN_EVIDENCE=1 UZI_TEST_DATABASE_URL=... UZI_EVIDENCE_STATS_ONLY=1 \
//	  UZI_EVIDENCE_SPEND=0 UZI_EVIDENCE_RESEED=0 UZI_EVIDENCE_LOG=ref.log \
//	  go test -tags analyticsevidence -count=1 -v -timeout 50m \
//	  -run TestAnalyticsPlanEvidenceLiveDB ./internal/store
//	measured side: the same with UZI_EVIDENCE_STATS_ONLY unset, UZI_EVIDENCE_STATS_REF=ref.log and
//	  its own UZI_EVIDENCE_LOG (UZI_ANALYTICS_PLAN_EVIDENCE=1 and UZI_TEST_DATABASE_URL stay set),
//	  -run TestAnalyticsPlanEvidenceLiveDB
//	compare (reads two logs and needs no database; it skips when both log variables are unset and
//	  fails when only one is set, so confirm --- PASS in the -v output): UZI_EVIDENCE_COMPARE_A=<log> UZI_EVIDENCE_COMPARE_B=<log>
//	  UZI_EVIDENCE_COMPARE_MODE=... UZI_EVIDENCE_COMPARE_EXPECT=... \
//	  go test -tags analyticsevidence -count=1 -v -run TestAnalyticsPlanEvidenceCompare ./internal/store
//	self-test of the phase gate (throwaway database with autovacuum off, never a retained seed: it
//	  reseeds and truncates; it refuses UZI_EVIDENCE_STATS_REF, UZI_EVIDENCE_STATS_ONLY and
//	  UZI_EVIDENCE_KEEP=1, and never writes UZI_EVIDENCE_LOG):
//	  UZI_ANALYTICS_PLAN_EVIDENCE=1 UZI_TEST_DATABASE_URL=... go test -tags analyticsevidence \
//	  -count=1 -v -timeout 50m -run TestAnalyticsEvidenceStatsCheckLiveDB ./internal/store
//	  Without UZI_ANALYTICS_PLAN_EVIDENCE=1 the test skips and go test still prints ok, so read the
//	  -v output for "--- PASS: TestAnalyticsEvidenceStatsCheckLiveDB" and treat "--- SKIP" as no run.
//
// Quality workloads run with jit = off like production (store.RunAnalyticsSnapshot); the store
// Quality table recorded in PRD #4730 was JIT-on and is
// not directly comparable. Every seed() logs one "QUALITY POPULATIONS:" line right after seeding
// or reuse.

const (
	evNowRFC = "2026-11-20T12:00:00Z"
	evRuns   = 120000
)

// evSeed is executed statement by statement on ONE connection (temp tables).
var evSeed = []string{
	`SELECT setseed(0.4684)`,
	`TRUNCATE users CASCADE`,
	// run_usage_fold_state has no FK to runs (a row trigger clears it on run delete, which TRUNCATE
	// does not fire), so its rows survive the users truncate above.
	`TRUNCATE run_usage_fold_state CASCADE`,
	`INSERT INTO users (id, email, password_hash)
	 SELECT gen_random_uuid(), 'evid-' || lpad(g::text, 4, '0') || '@e2e', 'x' FROM generate_series(1, 200) g`,
	`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	 SELECT gen_random_uuid(), id, 'gitlab', 'https://forge.e2e', 'bot', 1, '\x01'::bytea FROM users WHERE email LIKE 'evid-%'`,
	`CREATE TEMP TABLE ev_owner AS
	 SELECT row_number() OVER (ORDER BY u.email) AS idx, u.id AS user_id, c.id AS conn_id
	 FROM users u JOIN forge_connections c ON c.user_id = u.id WHERE u.email LIKE 'evid-%'`,
	// 1250 repos: owner 1 holds 100, owners 2-10 hold 200 between them, the rest spread over 11-200.
	`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
	 SELECT gen_random_uuid(), o.conn_id, j, 'g/evid-' || lpad(j::text, 5, '0'), 'https://forge.e2e/g/evid-' || j, 'main', true
	 FROM generate_series(1, 1250) j
	 JOIN ev_owner o ON o.idx = CASE WHEN j <= 100 THEN 1 WHEN j <= 300 THEN 2 + (j % 9) ELSE 11 + (j % 190) END`,
	`CREATE TEMP TABLE ev_repo AS
	 SELECT r.id, o.idx, row_number() OVER (PARTITION BY o.idx ORDER BY r.path_with_namespace) AS rn,
	        count(*) OVER (PARTITION BY o.idx) AS cnt
	 FROM repos r JOIN ev_owner o ON o.conn_id = r.connection_id WHERE r.path_with_namespace LIKE 'g/evid-%'`,
	// Owner skew: one owner 20%, owners 2-10 another 40% (top 10 = 60%), the rest 40% over 190.
	// Kinds: delivery 81% (issue 50, task 10, self_improve 6, ci_fix 7, prompt 5, job 3),
	// supporting 19% (judge 17, chat 2).
	`CREATE TEMP TABLE ev_gen AS
	 SELECT g, oidx,
	        CASE WHEN rk < 0.50 THEN 'issue' WHEN rk < 0.60 THEN 'task' WHEN rk < 0.66 THEN 'self_improve'
	             WHEN rk < 0.73 THEN 'ci_fix' WHEN rk < 0.78 THEN 'prompt' WHEN rk < 0.81 THEN 'job'
	             WHEN rk < 0.98 THEN 'judge' ELSE 'chat' END AS kind,
	        rs, rm, rq, rr, rh,
	        TIMESTAMPTZ '` + evNowRFC + `' - (CASE WHEN rt < 0.10 THEN (rt / 0.10) * 30
	                                             ELSE 30 + ((rt - 0.10) / 0.90) * 1065 END) * interval '1 day' AS ts
	 FROM (SELECT g,
	              CASE WHEN a < 0.20 THEN 1 WHEN a < 0.60 THEN 2 + floor(random() * 9)::int
	                   ELSE 11 + floor(random() * 190)::int END AS oidx,
	              random() AS rk, random() AS rs, random() AS rt, random() AS rm, random() AS rq,
	              random() AS rr, random() AS rh
	       FROM (SELECT g, random() AS a FROM generate_series(1, ` + strconv.Itoa(evRuns) + `) g) s) s2`,
	`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, created_at,
	                   finished_at, status_since, harness, fail_origin, mr_iid, mr_state, branch, pipeline_id,
	                   pipeline_ref, job_type)
	 SELECT s.id, s.user_id, s.repo_id,
	        CASE WHEN s.kind IN ('issue', 'self_improve') THEN s.g END,
	        't', 'd', s.status, s.kind, s.ts, s.fin, COALESCE(s.fin, s.ts),
	        CASE WHEN s.rh < 0.7 THEN 'claude' ELSE 'codex' END,
	        CASE WHEN s.status = 'failed' THEN
	             CASE WHEN s.rq < 0.15 THEN 'plan_rejected' WHEN s.rq < 0.25 THEN 'base_diverged'
	                  WHEN s.rq < 0.70 THEN 'agent_failure' END END,
	        s.mr_iid,
	        CASE WHEN s.mr_iid IS NOT NULL THEN CASE WHEN s.mr_iid % 5 < 2 THEN 'merged' ELSE 'opened' END END,
	        CASE WHEN s.kind = 'task' THEN 'uzi/task/' || s.id END,
	        CASE WHEN s.kind = 'ci_fix' THEN s.g END,
	        CASE WHEN s.kind = 'ci_fix' THEN 'refs/pipe/' || s.g END,
	        CASE WHEN s.kind = 'job' THEN 'research' END
	 FROM (SELECT gen_random_uuid() AS id, o.user_id, g.g, g.kind, g.ts, g.rh, g.rq,
	              CASE WHEN g.kind IN ('chat', 'job') THEN NULL ELSE r.id END AS repo_id,
	              CASE WHEN g.rs < 0.62 THEN 'completed' WHEN g.rs < 0.80 THEN 'failed' WHEN g.rs < 0.90 THEN 'cancelled'
	                   WHEN g.rs >= 0.97 AND g.kind = 'issue' THEN 'queued' ELSE 'completed' END AS status,
	              CASE WHEN NOT (g.rs >= 0.97 AND g.kind = 'issue') THEN g.ts + (60 + g.rh * 7200) * interval '1 second' END AS fin,
	              CASE WHEN g.kind IN ('issue', 'task', 'self_improve', 'ci_fix', 'prompt') AND g.rm < 0.30
	                   THEN 1 + ((hashtext(g.g::text)::bigint & 2147483647) % 150)::int END AS mr_iid
	       FROM ev_gen g
	       JOIN ev_owner o ON o.idx = g.oidx
	       LEFT JOIN ev_repo r ON r.idx = g.oidx AND r.rn = 1 + floor(g.rr * r.cnt)::int
	       WHERE g.kind <> 'judge') s`,
	`CREATE TEMP TABLE ev_iss AS
	 SELECT id, user_id, row_number() OVER (PARTITION BY user_id ORDER BY created_at, id) AS rn,
	        count(*) OVER (PARTITION BY user_id) AS cnt
	 FROM runs WHERE kind = 'issue'`,
	`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, created_at,
	                   finished_at, status_since, harness, target_run_id)
	 SELECT gen_random_uuid(), o.user_id, NULL, NULL, 't', 'd', CASE WHEN g.rs < 0.8 THEN 'completed' ELSE 'failed' END,
	        'judge', g.ts, g.ts + (60 + g.rh * 900) * interval '1 second', g.ts + (60 + g.rh * 900) * interval '1 second',
	        'claude', i.id
	 FROM ev_gen g
	 JOIN ev_owner o ON o.idx = g.oidx
	 JOIN ev_iss i ON i.user_id = o.user_id AND i.rn = 1 + floor(g.rr * i.cnt)::int
	 WHERE g.kind = 'judge'`,
	// run_usage: ~2 sessions x 2 models x 1-3 epochs per non-chat run; 10% of runs have no usage
	// at all, 15% record session_cumulative legs, 10% subscription and 10% unreported legs.
	`INSERT INTO run_usage (run_id, session_id, model, lineage_epoch, lineage_index, input_tokens, cache_read_tokens,
	                        cache_creation_tokens, output_tokens, cost_usd, harness, cost_status, usage_basis)
	 SELECT r.id, 'sess-' || s, 'ev-model-' || ((r.h % 8 + m * 3) % 8), e, s,
	        CASE WHEN r.h % 100 < 25 THEN (e + 1) * (100 + r.h % 50) ELSE 100 + e * 10 + r.h % 50 END,
	        20 + r.h % 30, 5 + r.h % 7, 50 + e,
	        CASE (r.h / 100) % 10 WHEN 0 THEN 0 WHEN 1 THEN 0
	             ELSE 0.001 * (e + 1) * (1 + r.h % 7) * CASE WHEN r.h % 100 < 25 THEN 2 ELSE 1 END END,
	        r.harness,
	        CASE (r.h / 100) % 10 WHEN 0 THEN 'subscription' WHEN 1 THEN 'unreported' ELSE 'metered' END,
	        CASE WHEN r.h % 100 < 25 THEN 'session_cumulative' ELSE 'per_leg' END
	 FROM (SELECT id, harness, (hashtext(id::text)::bigint & 2147483647) AS h
	       FROM runs WHERE kind <> 'chat' AND user_id IN (SELECT user_id FROM ev_owner)) r
	 CROSS JOIN generate_series(0, 1) s
	 CROSS JOIN generate_series(0, 1) m
	 CROSS JOIN generate_series(0, 2) e
	 WHERE r.h % 100 >= 10 AND e <= r.h % 3`,
	`DROP TABLE ev_gen`, `DROP TABLE ev_iss`, `DROP TABLE ev_repo`, `DROP TABLE ev_owner`,
	`ANALYZE users`, `ANALYZE forge_connections`, `ANALYZE repos`, `ANALYZE runs`, `ANALYZE run_usage`,
}

// evSeedQuality extends the #4684 seed for the #4730 Quality statements (milestone 3). It runs
// after evSeed on the same connection, and only when seed(withQuality) asks for it (#4747). It
// changes the legacy population, so a Spend, Capacity or Reliability measurement taken on an
// extended seed is not comparable to one taken on the base seed. Exactly what it does:
//   - SELECT setseed(0.4730) on the seeding connection;
//   - inserts mr_rework runs (a delivery kind counted in runs, so the Spend, Capacity and
//     Reliability populations change);
//   - UPDATEs about 45% of the unmerged PR-carrying non-rework runs to mr_state = 'merged';
//   - runs VACUUM (ANALYZE) on runs;
//   - inserts cross_checks (plan and code), run_reviews and judge_skips;
//   - ANALYZEs cross_checks, run_reviews, judge_skips and runs.
//
// Stated distributions (the seed logs the measured values):
//   - mr_rework runs: per PR (one row per (repo, mr_iid), owned by the PR's first run's owner)
//     0 reworks 55%, 1 reworks 25%, 2 reworks 12%, 3-5 reworks 8%; 12% of reworks are created
//     before the PR's first run (out of window for window-seeded PRs), 25% have trigger_source
//     manual, 7% point at a run of another PR (an unverified link);
//   - merge witnesses: 45% of the unmerged PR-carrying runs become merged (a majority of PRs
//     end up witnessed; the evSeed 40% of mr runs were already merged);
//   - plan cross-checks: 40% of delivery leads (issue, task, self_improve, prompt, ci_fix) carry
//     1 round (55%), 2 (30%) or 3 (15%) with the automatic round budget on; non-final rounds
//     are revise, the final round approve 60% / block 10% / failed 10% / revise 20%; 12% of the
//     final rounds of leads younger than 10 days are pending; 4% are interrupted; 10% of the
//     leads created 30-60 days ago are decided inside the last 30 days; plan_md, planning_diff
//     and findings are TOASTed text (8 KB, 6 KB on 30% and up to 12 findings of 288 bytes);
//   - code cross-checks: 35% of the leads carry exactly one code attempt: completed 72%, failed
//     20%, pending 8% (leads younger than 10 days only); about half of the completed ones carry findings
//     (1-15 of ~400 bytes; 1.5% of the completed ones with findings are over 64 KB of text
//     (octet_length(findings::text)), the stored size is smaller because the repeated text
//     compresses); guidance, repo-instruction and code_context texts are
//     TOASTed; 10% of the leads created 30-60 days ago are decided inside the last 30 days;
//   - run_reviews: 60% of the judge-eligible (issue, ci_fix) completed/failed runs, 15% of them
//     failed; judge_skips: another 5% of the eligible runs.
var evSeedQuality = []string{
	`SELECT setseed(0.4730)`,
	`CREATE TEMP TABLE ev_pr AS
	 SELECT x.*, lead(x.seed_id) OVER (ORDER BY x.repo_id, x.mr_iid) AS other_id,
	        (hashtext(x.seed_id::text || 'n')::bigint & 2147483647) % 1000 AS rk
	 FROM (SELECT DISTINCT ON (repo_id, mr_iid) repo_id, mr_iid, user_id, id AS seed_id, created_at AS first_at
	       FROM runs WHERE mr_iid IS NOT NULL AND repo_id IS NOT NULL AND kind <> 'mr_rework'
	       ORDER BY repo_id, mr_iid, created_at, id) x`,
	`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, created_at,
	                   finished_at, status_since, harness, mr_iid, pipeline_ref, target_run_id, trigger_source)
	 SELECT gen_random_uuid(), p.user_id, p.repo_id, NULL, 't', 'd', 'completed', 'mr_rework', s.ts,
	        s.ts + interval '1 hour', s.ts + interval '1 hour', CASE WHEN s.h % 3 = 0 THEN 'codex' ELSE 'claude' END,
	        p.mr_iid, 'refs/mr/' || left(p.seed_id::text, 8) || '-' || k,
	        CASE WHEN s.h % 100 < 7 THEN COALESCE(p.other_id, p.seed_id) ELSE p.seed_id END,
	        CASE WHEN s.h % 100 >= 40 AND s.h % 100 < 65 THEN 'manual' ELSE 'mr_rework' END
	 FROM (SELECT q.*, CASE WHEN rk < 550 THEN 0 WHEN rk < 800 THEN 1 WHEN rk < 920 THEN 2 ELSE 3 + rk % 3 END AS n FROM ev_pr q) p
	 CROSS JOIN LATERAL generate_series(1, p.n) k
	 CROSS JOIN LATERAL (SELECT (hashtext(p.seed_id::text || '/' || k::text)::bigint & 2147483647) AS h) hh
	 CROSS JOIN LATERAL (SELECT hh.h,
	        LEAST(CASE WHEN hh.h % 100 < 12 THEN p.first_at - (1 + hh.h % 25) * interval '1 day'
	                   ELSE p.first_at + k * interval '6 hours' + (hh.h % 600) * interval '1 minute' END,
	              TIMESTAMPTZ '` + evNowRFC + `' - interval '2 hours') AS ts) s`,
	`DROP TABLE ev_pr`,
	`UPDATE runs SET mr_state = 'merged'
	 WHERE mr_iid IS NOT NULL AND kind <> 'mr_rework' AND mr_state IS DISTINCT FROM 'merged'
	   AND (hashtext(id::text || 'w')::bigint & 2147483647) % 100 < 45`,
	`VACUUM (ANALYZE) runs`,
	`CREATE TEMP TABLE ev_lead AS
	 SELECT r.id, r.created_at, r.harness,
	        (hashtext(r.id::text || 'p')::bigint & 2147483647) % 1000 AS hp,
	        (hashtext(r.id::text || 'c')::bigint & 2147483647) % 1000 AS hc,
	        (hashtext(r.id::text || 'r')::bigint & 2147483647) % 100 AS hr
	 FROM runs r WHERE r.kind IN ('issue', 'task', 'self_improve', 'prompt', 'ci_fix')`,
	`INSERT INTO cross_checks (lead_run_id, stage, round, lead_claim_generation, plan_md, milestones, size_class, base_commit,
	                          planning_diff, candidate_digest, checker_harness, verdict, reason_class, findings, decided_at,
	                          deadline_at, created_at, interrupted_at, automatic_rounds_enabled, automatic_revision_limit, wait_credited)
	 SELECT f.id, 'plan', f.k, 0, f.blob, '[{"id":"m1"}]'::jsonb, 'M', repeat('a', 40),
	        CASE WHEN f.h % 10 < 3 THEN left(f.blob, 6000) END, sha256(convert_to(f.id::text, 'UTF8')),
	        CASE WHEN f.h % 2 = 0 THEN 'claude' ELSE 'codex' END, f.v,
	        CASE f.v WHEN 'pending' THEN NULL WHEN 'failed' THEN (ARRAY['model_error', 'timed_out', 'superseded', 'checker_unavailable'])[1 + f.h % 4] ELSE f.v END,
	        CASE WHEN f.v IN ('pending', 'failed') THEN NULL
	             ELSE jsonb_build_object('items', COALESCE((SELECT jsonb_agg(jsonb_build_object('id', 'f' || g, 'severity', 'medium', 'text', repeat(md5(g::text || f.h::text), 9)))
	                                                         FROM generate_series(1, CASE WHEN f.v = 'approve' THEN f.h % 3 ELSE 1 + f.h % 12 END) g), '[]'::jsonb)) END,
	        CASE WHEN f.v = 'pending' THEN NULL ELSE f.decided END,
	        f.created + interval '1 hour', f.created,
	        CASE WHEN f.v <> 'pending' AND f.h % 100 >= 96 THEN f.created + interval '1 minute' END,
	        true, 2, true
	 FROM (SELECT g.*, GREATEST(LEAST(g.created0, TIMESTAMPTZ '` + evNowRFC + `' - interval '1 minute'), LEAST(g.decided0, TIMESTAMPTZ '` + evNowRFC + `' - interval '1 second')) AS decided,
	              LEAST(g.created0, TIMESTAMPTZ '` + evNowRFC + `' - interval '1 minute') AS created
	       FROM (SELECT l.id, k, n, l.hr, h, b.blob,
	                    l.created_at + k * interval '40 minutes' AS created0,
	                    CASE WHEN l.created_at < TIMESTAMPTZ '` + evNowRFC + `' - interval '30 days'
	                          AND l.created_at >= TIMESTAMPTZ '` + evNowRFC + `' - interval '60 days' AND h % 100 < 10
	                         THEN TIMESTAMPTZ '` + evNowRFC + `' - (h % 43200) * interval '1 minute'
	                         ELSE l.created_at + k * interval '40 minutes' + (3 + h % 40) * interval '1 minute' END AS decided0,
	                    CASE WHEN k = n AND l.created_at > TIMESTAMPTZ '` + evNowRFC + `' - interval '10 days' AND h % 100 < 12 THEN 'pending'
	                         WHEN k < n THEN 'revise'
	                         WHEN h % 100 < 60 THEN 'approve' WHEN h % 100 < 70 THEN 'block' WHEN h % 100 < 80 THEN 'failed' ELSE 'revise' END AS v
	             FROM (SELECT x.*, CASE WHEN hr < 55 THEN 1 WHEN hr < 85 THEN 2 ELSE 3 END AS n FROM ev_lead x WHERE hp < 400) l
	             CROSS JOIN LATERAL generate_series(1, l.n) k
	             CROSS JOIN LATERAL (SELECT (hashtext(l.id::text || '/' || k::text)::bigint & 2147483647) AS h) hh
	             CROSS JOIN LATERAL (SELECT string_agg(md5(l.id::text || g::text), '') AS blob FROM generate_series(1, 250) g) b) g) f`,
	`INSERT INTO cross_checks (lead_run_id, stage, round, lead_claim_generation, base_commit, head_commit, candidate_digest, verdict,
	                          outcome, reason_class, findings, decided_at, deadline_at, created_at, interrupted_at, checker_harness,
	                          code_context, guidance_snapshot, guidance_text, guidance_digest, repo_instructions_enabled,
	                          repo_instructions_text, repo_instructions_digest, wait_credited)
	 SELECT f.id, 'code', 1, 0, substr(md5(f.id::text) || md5(f.id::text || 'x'), 1, 40), substr(md5(f.id::text || 'h') || md5(f.id::text || 'y'), 1, 40),
	        sha256(convert_to(f.id::text, 'UTF8')), 'failed', f.o,
	        CASE WHEN f.o = 'failed' THEN (ARRAY['model_error', 'timed_out', 'superseded', 'malformed'])[1 + f.h % 4] END,
	        CASE WHEN f.o <> 'completed' OR f.h % 100 < 40 THEN CASE WHEN f.o = 'completed' THEN '[]'::jsonb END
	             ELSE (SELECT jsonb_agg(jsonb_build_object('id', 'f' || g, 'severity', 'medium', 'text', repeat(md5(g::text || f.h::text), 12)))
	                   FROM generate_series(1, CASE WHEN (f.h / 1000) % 1000 < 15 THEN 200 ELSE 1 + f.h % 15 END) g) END,
	        CASE WHEN f.o = 'pending' THEN NULL ELSE f.decided END, f.created + interval '1 hour', f.created,
	        CASE WHEN f.o <> 'pending' AND f.h % 100 >= 97 THEN f.created + interval '1 minute' END,
	        CASE WHEN f.h % 100 < 3 THEN NULL WHEN f.harness = 'claude' THEN 'codex' ELSE 'claude' END,
	        jsonb_build_object('issue_title', 't', 'issue_description', left(f.blob, 3000)),
	        CASE WHEN f.h % 2 = 0 THEN left(f.blob, 3000) ELSE '' END, CASE WHEN f.h % 2 = 0 THEN left(f.blob, 3000) ELSE '' END,
	        sha256(convert_to(CASE WHEN f.h % 2 = 0 THEN left(f.blob, 3000) ELSE '' END, 'UTF8')),
	        f.h % 3 = 0, CASE WHEN f.h % 3 = 0 THEN left(f.blob, 2500) ELSE '' END,
	        sha256(convert_to(CASE WHEN f.h % 3 = 0 THEN left(f.blob, 2500) ELSE '' END, 'UTF8')), true
	 FROM (SELECT g.*, GREATEST(g.created, LEAST(g.decided0, TIMESTAMPTZ '` + evNowRFC + `' - interval '1 second')) AS decided
	       FROM (SELECT l.id, l.harness, h, b.blob,
	                    LEAST(l.created_at + (20 + h % 90) * interval '1 minute', TIMESTAMPTZ '` + evNowRFC + `' - interval '1 minute') AS created,
	                    CASE WHEN l.created_at < TIMESTAMPTZ '` + evNowRFC + `' - interval '30 days'
	                          AND l.created_at >= TIMESTAMPTZ '` + evNowRFC + `' - interval '60 days' AND h % 100 < 10
	                         THEN TIMESTAMPTZ '` + evNowRFC + `' - (h % 43200) * interval '1 minute'
	                         ELSE l.created_at + (30 + h % 90) * interval '1 minute' END AS decided0,
	                    CASE WHEN l.created_at > TIMESTAMPTZ '` + evNowRFC + `' - interval '10 days' AND h % 100 < 8 THEN 'pending'
	                         WHEN h % 100 < 80 THEN 'completed' ELSE 'failed' END AS o
	             FROM ev_lead l
	             CROSS JOIN LATERAL (SELECT (hashtext(l.id::text || '/code')::bigint & 2147483647) AS h) hh
	             CROSS JOIN LATERAL (SELECT string_agg(md5(l.id::text || g::text), '') AS blob FROM generate_series(1, 100) g) b
	             WHERE l.hc < 350) g) f`,
	`DROP TABLE ev_lead`,
	`INSERT INTO run_reviews (target_run_id, user_id, verdict, status, created_at, updated_at)
	 SELECT r.id, r.user_id,
	        CASE WHEN h % 100 < 30 THEN 'ideal' WHEN h % 100 < 75 THEN 'ok' ELSE 'issues' END,
	        CASE WHEN (h / 100) % 100 < 15 THEN 'failed' ELSE 'complete' END,
	        COALESCE(r.finished_at, r.created_at) + interval '5 minutes', COALESCE(r.finished_at, r.created_at) + interval '5 minutes'
	 FROM (SELECT r.*, (hashtext(r.id::text || 'v')::bigint & 2147483647) AS h FROM runs r
	       WHERE r.kind IN ('issue', 'ci_fix') AND r.status IN ('completed', 'failed')) r
	 WHERE r.h % 100 < 60`,
	`INSERT INTO judge_skips (target_run_id, harness, reason)
	 SELECT r.id, 'claude', 'no_usable_credential'
	 FROM (SELECT r.id, (hashtext(r.id::text || 'v')::bigint & 2147483647) AS h FROM runs r
	       WHERE r.kind IN ('issue', 'ci_fix') AND r.status IN ('completed', 'failed')) r
	 WHERE r.h % 100 >= 95`,
	`ANALYZE cross_checks`, `ANALYZE run_reviews`, `ANALYZE judge_skips`, `ANALYZE runs`,
}

type evStmt struct{ name, sql, args string }

type evWorkload struct {
	name  string
	stmts []evStmt
	run   func(ctx context.Context, q *store.Queries) error
	spend bool
	// rawRun, when set, replaces run: it executes a standalone SQL text on the timed connection
	// (the latest-failure row lookup and count parts, which have no sqlc method of their own).
	rawRun func(ctx context.Context, c *pgxpool.Conn) error
	// idx marks the workloads re-measured with the runs_terminal_end_idx candidate.
	idx bool
	// jitOff runs this workload's EXPLAINs and timings with jit = off, like production
	// (store.RunAnalyticsSnapshot). The Quality workloads set it; the legacy Spend workloads keep the
	// server default so their figures stay comparable with earlier evidence.
	jitOff bool
}

type evHarness struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	q        *store.Queries
	conn     *pgxpool.Conn
	log      *os.File
	now      time.Time
	topOwner uuid.UUID
	runs     int
	modes    []string
	// shapeGroup labels the PLAN-SHAPE lines (rel-base, sup-base, rel-idx); empty falls back to
	// the measure phase.
	shapeGroup string
	// jitOff mirrors the production snapshot (store.RunAnalyticsSnapshot sets jit = off) for the
	// Reliability phase; the Spend phase keeps the server default so its figures stay comparable.
	// The Quality workloads switch jit off per workload (evWorkload.jitOff), whatever this says.
	jitOff bool
	// qualitySeededThisRun is set by seed() when this run generated the Quality extension, so the
	// oversized-findings guard asserts only on fixtures this revision produced (#4747 F1).
	qualitySeededThisRun bool
	// Optional observers (nil for the Spend harness): onPlan sees every EXPLAIN measure takes,
	// onTiming every timing it records.
	onPlan   func(w evWorkload, mode string, st evStmt, p *evPlan)
	onTiming func(phase string, w evWorkload, mode string, tm evTiming)

	// Issue #4921: the planner-statistics proof (see the header). The fields below belong to
	// analytics_evidence_statscheck_livedb_test.go, which owns the phase entry.
	//
	// statsRef is the parsed UZI_EVIDENCE_STATS_REF log (nil: unpaired) and statsRefSHA256 its
	// content hash; statsOnly is UZI_EVIDENCE_STATS_ONLY=1 (phase bodies are no-ops); requireQuiet
	// asks the pins to assert no autovacuum or autoanalyze touched a covered table (pair and
	// stats-only runs).
	statsRef       *evLogRun
	statsRefSHA256 string
	statsOnly      bool
	requireQuiet   bool
	tree           map[string]string // the export root's .evidence-tree file; nil when absent
	pin            *evPin
	covered        []string // nil: evCoveredTables
	// gate tracks the Reliability phase announced last (beginPhase, before the phase's body runs)
	// and whether its statistics gate has passed (enterPhase). It counts, per phase, the
	// EXPLAINs, timings and requests started in it, so a failing phase can be shown to have
	// started none, and records an attempt made before the phase's gate passed as a violation
	// that fails reliabilityEvidence.
	gate       evGate
	phaseStmts map[string][]evStmt
	ownBase    []evStatsRecord
	// schemaClo is the closure the schema record digests in every phase (the union of all the
	// phases' closures), computed once by the first phase entry; nil until then.
	schemaClo *evClosure
	// Test hooks (nil in production): afterPin runs after a pin and before the records are
	// collected, beforeSupBase before the sup-base records are collected, refFor stands in for the
	// reference log, collectFault makes one record's collection fail, and tap receives every line
	// logf writes.
	afterPin      func(phase string) error
	beforeSupBase func() error
	refFor        func(phase string, local []evStatsRecord) []evStatsRecord
	collectFault  func(kind, name string) error
	resetFault    func(table string) error // test hook: makes the reset of one table's designated column fail
	tap           *[]string
}

func (h *evHarness) logf(format string, a ...any) {
	line := fmt.Sprintf(format, a...)
	if h.log != nil {
		_, _ = h.log.WriteString(line + "\n")
	}
	if h.tap != nil {
		*h.tap = append(*h.tap, line)
	}
	h.t.Log(line)
}

// attempt counts one EXPLAIN, timing run, request or probe against the phase announced last, and
// records a violation when that phase's statistics gate has not passed.
func (h *evHarness) attempt() { h.gate.attempt() }

func (h *evHarness) simple(sql string) {
	h.t.Helper()
	if _, err := h.conn.Exec(h.ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
		h.t.Fatalf("exec %.200q: %v", sql, err)
	}
}

// deallocateAll drops every prepared statement of the harness connection, on the server and in
// pgx's client-side statement and description caches. A raw `DEALLOCATE ALL` sent as SQL leaves
// the client cache naming statements the server no longer has, so the next extended-protocol query
// that reuses one fails with SQLSTATE 26000 (prepared statement "stmtcache_..." does not exist).
// The phase-gate self-test reuses one harness across many reliabilityEvidence runs and hit exactly
// that (issue #4921, M1.10).
func (h *evHarness) deallocateAll() error {
	return h.conn.Conn().DeallocateAll(h.ctx)
}

func (h *evHarness) scalar(sql string, dst ...any) {
	h.t.Helper()
	if err := h.conn.QueryRow(h.ctx, sql, pgx.QueryExecModeSimpleProtocol).Scan(dst...); err != nil {
		h.t.Fatalf("query %.200q: %v", sql, err)
	}
}

func evEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// newEvidenceHarness gates on UZI_ANALYTICS_PLAN_EVIDENCE, proves the throwaway marker, migrates,
// and builds the harness (pool, pinned connection, now, run counts, modes, optional log). The
// Spend and Flow evidence tests share it.
func newEvidenceHarness(t *testing.T) *evHarness {
	t.Helper()
	if os.Getenv("UZI_ANALYTICS_PLAN_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_PLAN_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	// The statistics-reference knobs need the Reliability phase on a retained seed (issue #4921).
	if err := evStatsEnvGuard(os.Getenv); err != nil {
		t.Fatal(err)
	}
	// Verify the throwaway marker BEFORE anything migrates, runs DDL or TRUNCATEs. A missing
	// marker fails (never skips): the operator asked for a destructive harness.
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Fatal("UZI_TEST_DATABASE_URL not set; the evidence harness needs a throwaway database")
	}
	pmRequireThrowawayDB(context.Background(), t, dsn)
	ctx, pool := openAnalyticsViewsDB(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(conn.Release)
	now, err := time.Parse(time.RFC3339, evNowRFC)
	if err != nil {
		t.Fatalf("now: %v", err)
	}
	h := &evHarness{t: t, ctx: ctx, pool: pool, q: store.New(pool), conn: conn, now: now, runs: evEnvInt("UZI_EVIDENCE_RUNS", 20), modes: []string{"custom", "generic"},
		statsOnly: os.Getenv("UZI_EVIDENCE_STATS_ONLY") == "1"}
	h.requireQuiet = h.statsOnly || os.Getenv("UZI_EVIDENCE_STATS_REF") != ""
	if m := os.Getenv("UZI_EVIDENCE_MODES"); m != "" {
		h.modes = strings.Split(m, ",")
	}
	if p := os.Getenv("UZI_EVIDENCE_LOG"); p != "" {
		f, err := os.OpenFile(filepath.Clean(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		h.log = f
	}
	return h
}

func TestAnalyticsPlanEvidenceLiveDB(t *testing.T) {
	h := newEvidenceHarness(t)
	pool := h.pool
	// The marker closes a log that holds a whole run; a failed test never logs it, so a log of a
	// failed run is not a valid reference or comparison input. Registered before the other
	// cleanups so it runs after them and before the log file closes.
	t.Cleanup(func() { h.logRunComplete(t.Failed()) })
	h.simple(`SET statement_timeout = 0`)
	for _, ix := range evIndexes {
		h.simple("DROP INDEX IF EXISTS " + ix.name)
	}
	if os.Getenv("UZI_EVIDENCE_KEEP") != "1" {
		t.Cleanup(func() {
			for _, ix := range evIndexes {
				_, _ = pool.Exec(context.Background(), "DROP INDEX IF EXISTS "+ix.name)
			}
			_, _ = pool.Exec(context.Background(), "DROP INDEX IF EXISTS "+evTerminalIdxName)
			_, _ = pool.Exec(context.Background(), `TRUNCATE users CASCADE`)
			_, _ = pool.Exec(context.Background(), `TRUNCATE run_usage_fold_state CASCADE`)
		})
	}

	// The Quality extension changes the legacy population, so it is seeded only when asked for or
	// when a Quality workload will run (#4747). spendOn is needed before seeding for that decision.
	spendOn := os.Getenv("UZI_EVIDENCE_SPEND") != "0"
	knob := evQualitySeedKnob(t)
	qualitySelected := evQualitySelected(spendOn)
	h.seed(knob == "1" || (knob == "" && qualitySelected), qualitySelected)
	if spendOn && os.Getenv("UZI_EVIDENCE_RESEED") == "0" {
		// The seed carries no human-landable origin, so one means an earlier run's Reliability
		// landable-origin step already rewrote this retained seed.
		var rewritten int64
		h.scalar(`SELECT count(*) FROM runs WHERE fail_origin = ANY(`+evSQLTextArray(workersvc.AllHumanLandableFailOrigins())+`)`, &rewritten)
		if rewritten > 0 {
			t.Fatalf("the retained seed already ran the Reliability landable-origin step (%d runs carry a human-landable fail_origin), "+
				"so the Spend phase would measure rewritten rows; reseed (unset UZI_EVIDENCE_RESEED=0) or set UZI_EVIDENCE_SPEND=0", rewritten)
		}
	}
	var workloads []evWorkload
	if spendOn {
		workloads = h.workloads()
	}

	if spendOn && os.Getenv("UZI_EVIDENCE_BASELINE") != "0" {
		h.logf("\n######## BASELINE (no candidate index) ########")
		h.logDisk("baseline")
		for _, w := range workloads {
			h.measure("baseline", w, h.modes, true)
		}
	}
	list := "1,2,3,4"
	if v, ok := os.LookupEnv("UZI_EVIDENCE_INDEXES"); ok {
		list = v
	}
	if !spendOn {
		list = ""
	}
	for _, s := range strings.Split(list, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 1 || n > len(evIndexes) {
			continue
		}
		ix := evIndexes[n-1]
		h.logf("\n######## CANDIDATE %d: %s ########", n, ix.ddl)
		start := time.Now()
		h.simple(ix.ddl)
		h.simple(`ANALYZE runs`)
		h.simple(`ANALYZE cross_checks`)
		var size int64
		h.scalar(fmt.Sprintf("SELECT pg_relation_size('%s')", ix.name), &size)
		h.logf("CREATE INDEX + ANALYZE took %s; index size %d bytes", time.Since(start).Round(time.Millisecond), size)
		h.logDisk("with " + ix.name)
		for _, w := range workloads {
			h.measure("idx"+strconv.Itoa(n), w, []string{"custom"}, false, ix.name)
		}
		h.simple("DROP INDEX " + ix.name)
		h.simple(`ANALYZE runs`)
		h.simple(`ANALYZE cross_checks`)
	}

	// Issue #4685 (m3): the Reliability evidence runs AFTER every Spend workload, because the
	// landable-origin step rewrites rows the Spend measurements must see untouched.
	if os.Getenv("UZI_EVIDENCE_RELIABILITY") != "0" {
		if err := h.reliabilityEvidence(); err != nil {
			t.Fatalf("reliability evidence: %v", err)
		}
	}
}

// logRunComplete logs the marker that closes a complete run; a failed run logs none.
func (h *evHarness) logRunComplete(failed bool) {
	if !failed {
		h.logf("EVIDENCE-RUN COMPLETE")
	}
}

var evIndexes = []struct{ name, ddl string }{
	{"evid_runs_created_idx", `CREATE INDEX evid_runs_created_idx ON runs (created_at)`},
	{"evid_runs_repo_mr_idx", `CREATE INDEX evid_runs_repo_mr_idx ON runs (repo_id, mr_iid) WHERE mr_iid IS NOT NULL`},
	{"evid_runs_repo_mr_merged_idx", `CREATE INDEX evid_runs_repo_mr_merged_idx ON runs (repo_id, mr_iid) WHERE mr_state = 'merged'`},
	{"evid_runs_user_repo_mr_merged_idx", `CREATE INDEX evid_runs_user_repo_mr_merged_idx ON runs (user_id, repo_id, mr_iid) WHERE mr_state = 'merged'`},
	// #4731 candidate: the terminal-end arm of the admin all-users Capacity statement (no user prefix).
	{"evid_runs_terminal_end_idx", `CREATE INDEX evid_runs_terminal_end_idx ON runs ((COALESCE(finished_at, status_since))) WHERE status IN ('completed', 'failed', 'cancelled')`},
	// Issue #4730 candidates (6 and 7): the rework join and the cross-check decision window.
	{"evid_runs_rework_repo_mr_idx", `CREATE INDEX evid_runs_rework_repo_mr_idx ON runs (repo_id, mr_iid) WHERE kind = 'mr_rework'`},
	{"evid_cc_decided_idx", `CREATE INDEX evid_cc_decided_idx ON cross_checks (decided_at)`},
}

// evQualityWorkloadSpecs lists the Quality workloads once, so workloads() and evQualitySelected
// (the seed decision) use the same names. topOwner picks the owner-shaped statement (the top owner)
// over the all-scope one.
var evQualityWorkloadSpecs = []struct {
	name     string
	topOwner bool
	win      analytics.Window
}{
	{"quality-owner-30d", true, analytics.Window30d},
	{"quality-owner-window-all", true, analytics.WindowAll},
	{"quality-admin-all-users-30d", false, analytics.Window30d},
	{"quality-admin-user-30d", true, analytics.Window30d},
	{"quality-admin-all-users-window-all", false, analytics.WindowAll},
}

// evQualitySeedKnob returns UZI_EVIDENCE_QUALITY_SEED as "1", "0" or "" (unset) and fails the test
// on any other value.
func evQualitySeedKnob(t testing.TB) string {
	t.Helper()
	v := os.Getenv("UZI_EVIDENCE_QUALITY_SEED")
	switch v {
	case "", "0", "1":
		return v
	}
	t.Fatalf("UZI_EVIDENCE_QUALITY_SEED=%q: want 1, 0 or unset", v)
	return ""
}

// evQualitySelected reports whether the run will measure a Quality workload: the Spend phase is on
// and some Quality workload name passes UZI_EVIDENCE_ONLY.
func evQualitySelected(spendOn bool) bool {
	if !spendOn {
		return false
	}
	for _, q := range evQualityWorkloadSpecs {
		if evNameSelected(q.name) {
			return true
		}
	}
	return false
}

// seed (re)builds the legacy seed and, only when withQuality, the Quality extension (evSeedQuality).
// qualitySelected says a Quality workload will be measured; it drives the shape logging and the
// checks that the seed does or does not carry the Quality populations (#4747).
func (h *evHarness) seed(withQuality, qualitySelected bool) {
	h.t.Helper()
	knob := evQualitySeedKnob(h.t)
	decision := "reused (RESEED=0)"
	if os.Getenv("UZI_EVIDENCE_RESEED") != "0" {
		start := time.Now()
		for _, s := range evSeed {
			h.simple(s)
		}
		h.seedCapacity()
		h.logf("seed (Spend base and Capacity) took %s", time.Since(start).Round(time.Second))
		decision = "extension not seeded"
		if withQuality {
			start = time.Now()
			for _, s := range evSeedQuality {
				h.simple(s)
			}
			h.logf("seed (Quality extension) took %s", time.Since(start).Round(time.Second))
			decision = "extension seeded this run"
		}
	}
	var nRework, nPlan, nCode, nReviews, nSkips int64
	var mergedShare pgtype.Text
	h.scalar(`SELECT (SELECT count(*) FROM runs WHERE kind = 'mr_rework'),
	                 (SELECT count(*) FROM cross_checks WHERE stage = 'plan'),
	                 (SELECT count(*) FROM cross_checks WHERE stage = 'code'),
	                 (SELECT count(*) FROM run_reviews), (SELECT count(*) FROM judge_skips),
	                 (SELECT round(100.0 * count(*) FILTER (WHERE mr_state = 'merged') / nullif(count(mr_iid), 0), 1)::text FROM runs)`,
		&nRework, &nPlan, &nCode, &nReviews, &nSkips, &mergedShare)
	merged := "NULL"
	if mergedShare.Valid {
		merged = mergedShare.String
	}
	knobLabel := knob
	if knobLabel == "" {
		knobLabel = "unset"
	}
	anyQuality := nRework+nPlan+nCode+nReviews+nSkips > 0
	line := fmt.Sprintf("QUALITY POPULATIONS: mr_rework=%d plan_cross_checks=%d code_cross_checks=%d run_reviews=%d judge_skips=%d merged_share_of_mr=%s%% UZI_EVIDENCE_QUALITY_SEED=%s seed: %s",
		nRework, nPlan, nCode, nReviews, nSkips, merged, knobLabel, decision)
	if anyQuality && !qualitySelected && knob != "1" {
		line += "; retained seed carries the Quality extension; legacy workloads measure the extended population"
	}
	h.logf("%s", line)
	if knob == "0" && (anyQuality || qualitySelected) {
		var populated []string
		for _, p := range []struct {
			name string
			n    int64
		}{{"mr_rework runs", nRework}, {"plan cross_checks", nPlan}, {"code cross_checks", nCode}, {"run_reviews", nReviews}, {"judge_skips", nSkips}} {
			if p.n > 0 {
				populated = append(populated, fmt.Sprintf("%s=%d", p.name, p.n))
			}
		}
		h.t.Fatalf("UZI_EVIDENCE_QUALITY_SEED=0 but the seed carries Quality populations %v or Quality workloads are selected (%v); Quality measurement needs the extension (reseed)",
			populated, qualitySelected)
	}
	h.qualitySeededThisRun = withQuality && decision == "extension seeded this run"
	var nRuns, nUsage, nRepos, nUsers, nRunRepos int64
	h.scalar(`SELECT (SELECT count(*) FROM runs), (SELECT count(*) FROM run_usage), (SELECT count(*) FROM repos),
	                 (SELECT count(*) FROM users WHERE email LIKE 'evid-%'), (SELECT count(DISTINCT repo_id) FROM runs)`,
		&nRuns, &nUsage, &nRepos, &nUsers, &nRunRepos)
	if nRuns < 100000 {
		h.t.Fatalf("seed has %d runs, need >= 100000", nRuns)
	}
	h.scalar(`SELECT id FROM users WHERE email = 'evid-0001@e2e'`, &h.topOwner)
	h.logf("SEED SHAPE: runs=%d run_usage=%d repos=%d users=%d distinct run repos=%d", nRuns, nUsage, nRepos, nUsers, nRunRepos)
	h.logf("%s", h.shape(`SELECT 'owner1 share', round(100.0 * count(*) FILTER (WHERE user_id = (SELECT id FROM users WHERE email = 'evid-0001@e2e')) / count(*), 1) FROM runs`))
	h.logf("%s", h.shape(`SELECT 'top10 owners share', round(100.0 * sum(c) FILTER (WHERE rk <= 10) / sum(c), 1)
	                       FROM (SELECT count(*) AS c, row_number() OVER (ORDER BY count(*) DESC) AS rk FROM runs GROUP BY user_id) x`))
	h.logf("%s", h.shape(`SELECT 'last 30d share', round(100.0 * count(*) FILTER (WHERE created_at >= TIMESTAMPTZ '`+evNowRFC+`' - interval '30 days') / count(*), 1) FROM runs`))
	h.logf("%s", h.shape(`SELECT 'last 90d share', round(100.0 * count(*) FILTER (WHERE created_at >= TIMESTAMPTZ '`+evNowRFC+`' - interval '90 days') / count(*), 1) FROM runs`))
	h.logf("%s", h.shape(`SELECT 'mr_iid share', round(100.0 * count(mr_iid) / count(*), 1) FROM runs`))
	h.logf("%s", h.shape(`SELECT 'merged share of mr', round(100.0 * count(*) FILTER (WHERE mr_state = 'merged') / nullif(count(mr_iid), 0), 1) FROM runs`))
	h.logf("%s", h.shape(`SELECT 'chat share', round(100.0 * count(*) FILTER (WHERE kind = 'chat') / count(*), 1) FROM runs`))
	h.logf("%s", h.shape(`SELECT 'delivery share', round(100.0 * count(*) FILTER (WHERE kind IN ('issue','mr_rework','ci_fix','prompt','self_improve','task','job')) / count(*), 1) FROM runs`))
	h.logf("%s", h.shape(`SELECT 'status mix', string_agg(status || '=' || c, ' ' ORDER BY status) FROM (SELECT status, count(*) c FROM runs GROUP BY status) x`))
	h.logf("%s", h.shape(`SELECT 'kind mix', string_agg(kind || '=' || c, ' ' ORDER BY kind) FROM (SELECT kind, count(*) c FROM runs GROUP BY kind) x`))
	h.logf("%s", h.shape(`SELECT 'merged witness distinct (repo,mr)', count(*) FROM (SELECT DISTINCT repo_id, mr_iid FROM runs WHERE mr_state = 'merged' AND mr_iid IS NOT NULL AND repo_id IS NOT NULL) x`))
	h.logf("%s", h.shape(`SELECT 'usage legs/run (with usage)', round(count(*)::numeric / count(DISTINCT run_id), 2) FROM run_usage`))
	h.logf("%s", h.shape(`SELECT 'runs without usage (non-chat)', count(*) FROM runs r WHERE kind <> 'chat' AND NOT EXISTS (SELECT 1 FROM run_usage u WHERE u.run_id = r.id)`))
	h.logf("%s", h.shape(`SELECT 'session_cumulative legs', count(*) FROM run_usage WHERE usage_basis = 'session_cumulative'`))
	h.logCapacityShape()
	if qualitySelected || knob == "1" {
		h.qualityShape()
		var missing []string
		for _, p := range []struct {
			name string
			n    int64
		}{{"mr_rework runs", nRework}, {"plan cross_checks", nPlan}, {"code cross_checks", nCode}, {"run_reviews", nReviews}, {"judge_skips", nSkips}} {
			if p.n == 0 {
				missing = append(missing, p.name)
			}
		}
		if len(missing) > 0 {
			h.t.Fatalf("the seed lacks the Quality extension populations %v; reseed with UZI_EVIDENCE_QUALITY_SEED=1", missing)
		}
	}
}

// qualityShape logs the measured #4730 seed: row counts, the 30d range selectivity, the fan-out
// of reworks per PR, plan attempts per lead and reviews per eligible target, and the detoast
// weight of cross_checks.
func (h *evHarness) qualityShape() {
	h.t.Helper()
	// The window the 30d workloads run on: ComputeBounds' UTC midnight 29 calendar days before
	// today through now, not now minus 30 days.
	b30, err := analytics.ComputeBounds(h.now, time.UTC, analytics.Window30d, nil)
	if err != nil {
		h.t.Fatalf("ComputeBounds 30d: %v", err)
	}
	win := `TIMESTAMPTZ '` + b30.From.UTC().Format(time.RFC3339Nano) + `'`
	upper := `TIMESTAMPTZ '` + b30.Now.UTC().Format(time.RFC3339Nano) + `'`
	h.logf("QUALITY SEED SHAPE (30d window %s to %s)", b30.From.UTC().Format(time.RFC3339), b30.Now.UTC().Format(time.RFC3339))
	h.logf("%s", h.shape(`SELECT 'row counts', 'runs=' || (SELECT count(*) FROM runs) || ' mr_rework=' || (SELECT count(*) FROM runs WHERE kind = 'mr_rework')
	    || ' cross_checks=' || (SELECT count(*) FROM cross_checks) || ' (plan ' || (SELECT count(*) FROM cross_checks WHERE stage = 'plan')
	    || ', code ' || (SELECT count(*) FROM cross_checks WHERE stage = 'code') || ') run_reviews=' || (SELECT count(*) FROM run_reviews)
	    || ' judge_skips=' || (SELECT count(*) FROM judge_skips)`))
	h.logf("%s", h.shape(`SELECT 'size', 'runs=' || pg_size_pretty(pg_total_relation_size('runs')) || ' cross_checks=' || pg_size_pretty(pg_total_relation_size('cross_checks'))
	    || ' (toast ' || pg_size_pretty(pg_total_relation_size(reltoastrelid)) || ') run_reviews=' || pg_size_pretty(pg_total_relation_size('run_reviews'))
	    FROM pg_class WHERE oid = 'cross_checks'::regclass`))
	for _, scope := range []struct{ label, pred string }{
		{"overall", "true"},
		{"largest owner", "user_id = (SELECT id FROM users WHERE email = 'evid-0001@e2e')"},
	} {
		h.logf("%s", h.shape(`SELECT '30d range selectivity of runs (`+scope.label+`)', round(100.0 * count(*) FILTER (WHERE created_at >= `+win+` AND created_at < `+upper+`) / nullif(count(*), 0), 2) || '% of ' || count(*) || ' runs ('
	        || count(*) FILTER (WHERE created_at >= `+win+`) || ' in window)' FROM runs WHERE `+scope.pred))
		h.logf("%s", h.shape(`SELECT 'rw_seed cohort 30d (`+scope.label+`)', count(*) || ' PRs from ' || sum(c) || ' delivery runs' FROM
	        (SELECT repo_id, mr_iid, count(*) AS c FROM runs WHERE created_at >= `+win+` AND created_at < `+upper+`
	         AND kind = ANY(ARRAY['issue','mr_rework','ci_fix','prompt','self_improve','task','job']) AND mr_iid IS NOT NULL AND repo_id IS NOT NULL AND `+scope.pred+`
	         GROUP BY repo_id, mr_iid) x`))
	}
	h.logf("%s", h.shape(`SELECT 'PRs (distinct repo,mr) / witnessed share', count(*) || ' / ' || round(100.0 * count(*) FILTER (WHERE w) / nullif(count(*), 0), 1) || '%' FROM
	    (SELECT repo_id, mr_iid, bool_or(mr_state = 'merged') AS w FROM runs WHERE mr_iid IS NOT NULL AND repo_id IS NOT NULL GROUP BY repo_id, mr_iid) x`))
	h.logf("%s", h.shape(`SELECT 'reworks per PR (0 / 1 / 2 / 3+)', string_agg(g || '=' || c, ' ' ORDER BY g) FROM
	    (SELECT CASE WHEN n >= 3 THEN '3+' ELSE n::text END AS g, count(*) AS c FROM
	       (SELECT p.repo_id, p.mr_iid, count(w.id) AS n FROM (SELECT DISTINCT repo_id, mr_iid FROM runs WHERE mr_iid IS NOT NULL AND repo_id IS NOT NULL AND kind <> 'mr_rework') p
	        LEFT JOIN runs w ON w.kind = 'mr_rework' AND w.repo_id = p.repo_id AND w.mr_iid = p.mr_iid GROUP BY p.repo_id, p.mr_iid) y GROUP BY 1) x`))
	h.logf("%s", h.shape(`SELECT 'reworks: manual / created before the 30d window / unverified link', round(100.0 * count(*) FILTER (WHERE r.trigger_source = 'manual') / nullif(count(*), 0), 1) || '% / '
	    || round(100.0 * count(*) FILTER (WHERE r.created_at < `+win+`) / nullif(count(*), 0), 1) || '% / '
	    || round(100.0 * count(*) FILTER (WHERE t.repo_id IS DISTINCT FROM r.repo_id OR t.mr_iid IS DISTINCT FROM r.mr_iid OR t.user_id IS DISTINCT FROM r.user_id) / nullif(count(*), 0), 1) || '%'
	    FROM runs r LEFT JOIN runs t ON t.id = r.target_run_id WHERE r.kind = 'mr_rework'`))
	h.logf("%s", h.shape(`SELECT 'plan attempts per lead (1 / 2 / 3 rounds), leads with plan checks', string_agg(n || '=' || c, ' ' ORDER BY n) || ' of ' || (SELECT count(*) FROM runs WHERE kind IN ('issue','task','self_improve','prompt','ci_fix')) || ' delivery leads' FROM
	    (SELECT n, count(*) AS c FROM (SELECT lead_run_id, count(*) AS n FROM cross_checks WHERE stage = 'plan' GROUP BY lead_run_id) y GROUP BY n) x`))
	h.logf("%s", h.shape(`SELECT 'plan final verdict mix', string_agg(verdict || '=' || c, ' ' ORDER BY verdict) FROM (SELECT verdict, count(*) c FROM cross_checks WHERE stage = 'plan' GROUP BY 1) x`))
	h.logf("%s", h.shape(`SELECT 'code attempts per lead / outcome mix', max(n) || ' max; ' || string_agg(outcome || '=' || c, ' ' ORDER BY outcome) FROM
	    (SELECT outcome, count(*) AS c, 1 AS n FROM cross_checks WHERE stage = 'code' GROUP BY 1) x`))
	h.logf("%s", h.shape(`SELECT 'cross_checks decided in 30d window (plan / code), of which lead created before window', count(*) FILTER (WHERE cc.stage = 'plan') || ' / ' || count(*) FILTER (WHERE cc.stage = 'code')
	    || ', older leads ' || count(*) FILTER (WHERE l.created_at < `+win+`)
	    FROM cross_checks cc JOIN runs l ON l.id = cc.lead_run_id WHERE cc.decided_at >= `+win+` AND cc.decided_at < `+upper+``))
	// #4747 F1 guard: the oversized code-findings fixture must exist (it was unreachable before).
	// About 1.5% of the completed code attempts with findings are oversized, so a seed this revision
	// generated with at least 1000 such attempts and none oversized means the selector is dead again.
	// On a retained seed (RESEED=0) the count is informational: an older revision may have made it.
	var oversized, withFindings int64
	h.scalar(`SELECT count(*) FILTER (WHERE octet_length(findings::text) > 65536),
	                 count(*) FILTER (WHERE CASE WHEN jsonb_typeof(findings) = 'array' THEN jsonb_array_length(findings) > 0 ELSE false END)
	          FROM cross_checks WHERE stage = 'code'`, &oversized, &withFindings)
	h.logf("  code cross_checks with findings over 64 KB of text: %d of %d with findings", oversized, withFindings)
	if h.qualitySeededThisRun && oversized == 0 && withFindings >= 1000 {
		h.t.Errorf("no code cross_check carries findings over 64 KB of text among %d with findings; the oversized fixture is unreachable", withFindings)
	}
	h.logf("%s", h.shape(`SELECT 'pending attempts (plan / code)', count(*) FILTER (WHERE stage = 'plan' AND verdict = 'pending') || ' / ' || count(*) FILTER (WHERE stage = 'code' AND outcome = 'pending') FROM cross_checks`))
	h.logf("%s", h.shape(`SELECT 'judge-eligible targets / reviewed / failed reviews / skips', t.n || ' / ' || t.rev || ' (' || round(100.0 * t.rev / nullif(t.n, 0), 1) || '%) / ' || t.fl || ' / ' || t.sk FROM
	    (SELECT count(*) AS n, count(rv.id) AS rev, count(rv.id) FILTER (WHERE rv.status = 'failed') AS fl, count(js.target_run_id) AS sk
	     FROM runs r LEFT JOIN run_reviews rv ON rv.target_run_id = r.id LEFT JOIN judge_skips js ON js.target_run_id = r.id
	     WHERE r.kind IN ('issue', 'ci_fix') AND r.status IN ('completed', 'failed')) t`))
	h.logf("%s", h.shape(`SELECT 'reviews per eligible target (max)', max(c) FROM (SELECT count(*) AS c FROM run_reviews GROUP BY target_run_id) x`))
}

func (h *evHarness) shape(sql string) string {
	var label, val pgtype.Text
	h.scalar("SELECT a::text, b::text FROM ("+sql+") x(a, b)", &label, &val)
	render := func(t pgtype.Text) string {
		if !t.Valid {
			return "NULL"
		}
		return t.String
	}
	return fmt.Sprintf("  %s: %s", render(label), render(val))
}

func (h *evHarness) logDisk(label string) {
	for _, rel := range []string{"runs", "run_usage"} {
		var rs, is, ts int64
		h.scalar(fmt.Sprintf("SELECT pg_relation_size('%[1]s'), pg_indexes_size('%[1]s'), pg_total_relation_size('%[1]s')", rel), &rs, &is, &ts)
		h.logf("DISK [%s] %-9s relation=%d indexes=%d total=%d bytes", label, rel, rs, is, ts)
	}
}

// ---- workloads ----

// evSpendOpts are the optional filters of a spend workload. The zero value reproduces the
// unfiltered call: every kind, no harness filter, repo names hidden (the owner route).
type evSpendOpts struct {
	harness     string   // "" means no harness filter
	kinds       []string // nil means runkind.All()
	revealRepos bool     // the admin route sets this on the owner-scoped statement
}

func (h *evHarness) spendWorkload(name string, owner uuid.UUID, win analytics.Window, split, breakdown string) evWorkload {
	h.t.Helper()
	return h.spendWorkloadWith(name, owner, win, split, breakdown, evSpendOpts{})
}

func (h *evHarness) spendWorkloadWith(name string, owner uuid.UUID, win analytics.Window, split, breakdown string, opts evSpendOpts) evWorkload {
	h.t.Helper()
	kinds := opts.kinds
	if kinds == nil {
		kinds = runkind.All()
	}
	var harness pgtype.Text
	if opts.harness != "" {
		harness = pgtype.Text{String: opts.harness, Valid: true}
	}
	var hist pgtype.Timestamptz
	var err error
	if owner != uuid.Nil {
		hist, err = h.q.AnalyticsOwnerHistoryStart(h.ctx, store.AnalyticsOwnerHistoryStartParams{UserID: owner, Harness: harness, Kinds: kinds})
	} else {
		hist, err = h.q.AnalyticsAllHistoryStart(h.ctx, store.AnalyticsAllHistoryStartParams{Harness: harness, Kinds: kinds})
	}
	if err != nil {
		h.t.Fatalf("history start: %v", err)
	}
	var earliest *time.Time
	if hist.Valid {
		e := hist.Time
		earliest = &e
	}
	b, err := analytics.ComputeBounds(h.now, time.UTC, win, earliest)
	if err != nil {
		h.t.Fatalf("ComputeBounds: %v", err)
	}
	var prev pgtype.Timestamptz
	if b.PreviousFrom != nil {
		prev = spendTS(*b.PreviousFrom)
	}
	ownerP := store.AnalyticsOwnerSpendParams{
		UserID: owner, RevealRepos: opts.revealRepos, Harness: harness,
		Now: spendTS(b.Now), From: spendTS(b.From), PreviousFrom: prev, FoldFrom: spendTS(b.FoldFrom),
		BucketStarts: spendTSs(b.BucketStarts), BucketEnds: spendTSs(b.BucketEnds),
		RollStarts: spendTSs(b.RollStarts), RollEnds: spendTSs(b.RollEnds),
		Kinds: kinds, DeliveryKinds: runkind.Delivery(), Split: split, Breakdown: breakdown,
	}
	allP := store.AnalyticsAllSpendParams{
		Harness: harness,
		Now:     spendTS(b.Now), From: spendTS(b.From), PreviousFrom: prev, FoldFrom: spendTS(b.FoldFrom),
		BucketStarts: spendTSs(b.BucketStarts), BucketEnds: spendTSs(b.BucketEnds),
		RollStarts: spendTSs(b.RollStarts), RollEnds: spendTSs(b.RollEnds),
		Kinds: kinds, DeliveryKinds: runkind.Delivery(), Split: split, Breakdown: breakdown,
	}
	capture := &capturingDBTX{}
	cq := store.New(capture)
	w := evWorkload{name: name, spend: true}
	if owner != uuid.Nil {
		_, _ = cq.AnalyticsOwnerSpend(h.ctx, ownerP)
		w.stmts = []evStmt{{name: "AnalyticsOwnerSpend", sql: store.AnalyticsOwnerSpendSQL}}
		w.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsOwnerSpend(ctx, ownerP)
			return err
		}
	} else {
		_, _ = cq.AnalyticsAllSpend(h.ctx, allP)
		w.stmts = []evStmt{{name: "AnalyticsAllSpend", sql: store.AnalyticsAllSpendSQL}}
		w.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsAllSpend(ctx, allP)
			return err
		}
	}
	lits := make([]string, len(capture.args))
	for i, a := range capture.args {
		lits[i] = sqlLiteral(h.t, a)
	}
	w.stmts[0].args = strings.Join(lits, ", ")
	h.logf("WORKLOAD %s: window=%s buckets=%d rolling=%d from=%s fold_from=%s split=%s breakdown=%s",
		name, win, len(b.BucketStarts), len(b.RollStarts), b.From.Format(time.RFC3339), b.FoldFrom.Format(time.RFC3339), split, breakdown)
	return w
}

// qualityWorkloads builds every Quality workload named in evQualityWorkloadSpecs.
func (h *evHarness) qualityWorkloads() []evWorkload {
	h.t.Helper()
	out := make([]evWorkload, 0, len(evQualityWorkloadSpecs))
	for _, q := range evQualityWorkloadSpecs {
		owner := uuid.Nil
		if q.topOwner {
			owner = h.topOwner
		}
		out = append(out, h.qualityWorkload(q.name, owner, q.win))
	}
	return out
}

// qualityWorkload is the #4730 Quality statement for owner (owner-shaped, which is also what the
// admin route runs for a selected user) or, for owner == uuid.Nil, the all-scope statement, with
// every kind and no repo or harness filter, exactly as the handler builds it.
func (h *evHarness) qualityWorkload(name string, owner uuid.UUID, win analytics.Window) evWorkload {
	h.t.Helper()
	kinds := runkind.All()
	var hist pgtype.Timestamptz
	var err error
	if owner != uuid.Nil {
		hist, err = h.q.AnalyticsOwnerHistoryStart(h.ctx, store.AnalyticsOwnerHistoryStartParams{UserID: owner, Kinds: kinds})
	} else {
		hist, err = h.q.AnalyticsAllHistoryStart(h.ctx, store.AnalyticsAllHistoryStartParams{Kinds: kinds})
	}
	if err != nil {
		h.t.Fatalf("history start: %v", err)
	}
	var earliest *time.Time
	if hist.Valid {
		e := hist.Time
		earliest = &e
	}
	b, err := analytics.ComputeBounds(h.now, time.UTC, win, earliest)
	if err != nil {
		h.t.Fatalf("ComputeBounds: %v", err)
	}
	var judge []string
	for _, k := range runkind.All() {
		if runkind.JudgeEligible(k) {
			judge = append(judge, k)
		}
	}
	planLead, codeLead := qualityCall{}.leadKinds()
	always, prestart := workersvc.JudgeSkipFailOrigins()
	ownerP := store.AnalyticsOwnerQualityParams{
		UserID: owner, Now: spendTS(b.Now), From: spendTS(b.From), BucketStarts: spendTSs(b.BucketStarts), BucketEnds: spendTSs(b.BucketEnds),
		Kinds: kinds, DeliveryKinds: runkind.Delivery(), AlwaysSkipOrigins: always, PrestartOrigins: prestart, JudgeKinds: judge,
		PlanLeadKinds: planLead, CodeLeadKinds: codeLead,
	}
	allP := store.AnalyticsAllQualityParams{
		Now: spendTS(b.Now), From: spendTS(b.From), BucketStarts: spendTSs(b.BucketStarts), BucketEnds: spendTSs(b.BucketEnds),
		Kinds: kinds, DeliveryKinds: runkind.Delivery(), AlwaysSkipOrigins: always, PrestartOrigins: prestart, JudgeKinds: judge,
		PlanLeadKinds: planLead, CodeLeadKinds: codeLead,
	}
	// Production runs the snapshot with jit = off (store.RunAnalyticsSnapshot), so these workloads do
	// too; measure and timeWorkload apply it for this workload only.
	w := evWorkload{name: name, jitOff: true}
	if owner != uuid.Nil {
		w.stmts = []evStmt{{name: "AnalyticsOwnerQuality", sql: store.AnalyticsOwnerQualitySQL}}
		w.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsOwnerQuality(ctx, ownerP)
			return err
		}
	} else {
		w.stmts = []evStmt{{name: "AnalyticsAllQuality", sql: store.AnalyticsAllQualitySQL}}
		w.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsAllQuality(ctx, allP)
			return err
		}
	}
	w.stmts[0].args = qualityExecuteArgs(h.t, h.ctx, owner, b)
	h.logf("WORKLOAD %s: window=%s buckets=%d from=%s now=%s", name, win, len(b.BucketStarts), b.From.Format(time.RFC3339), b.Now.Format(time.RFC3339))
	return w
}

const (
	evSQLUserOptions  = `SELECT u.id, u.email FROM users u ORDER BY u.email COLLATE "C", u.id LIMIT 201`
	evSQLOwnerHistory = `SELECT MIN(r.created_at)::timestamptz FROM runs r WHERE r.user_id = $1::uuid
		AND ($2::uuid IS NULL OR r.repo_id = $2::uuid) AND ($3::text IS NULL OR r.harness = $3::text) AND r.kind = ANY($4::text[])`
	evSQLAllHistory = `SELECT MIN(r.created_at)::timestamptz FROM runs r
		WHERE ($1::uuid IS NULL OR r.repo_id = $1::uuid) AND ($2::text IS NULL OR r.harness = $2::text) AND r.kind = ANY($3::text[])`
)

func (h *evHarness) optionWorkloads() []evWorkload {
	kinds := sqlLiteral(h.t, runkind.All())
	owner := sqlLiteral(h.t, h.topOwner)
	return []evWorkload{
		{
			name: "owner options",
			stmts: []evStmt{
				{"AnalyticsOwnerRepoOptions", store.AnalyticsOwnerRepoOptionsSQL, owner},
				{"AnalyticsOwnerHistoryStart", evSQLOwnerHistory, owner + ", NULL::uuid, NULL::text, " + kinds},
			},
			run: func(ctx context.Context, q *store.Queries) error {
				if _, err := q.AnalyticsOwnerRepoOptions(ctx, h.topOwner); err != nil {
					return err
				}
				_, err := q.AnalyticsOwnerHistoryStart(ctx, store.AnalyticsOwnerHistoryStartParams{UserID: h.topOwner, Kinds: runkind.All()})
				return err
			},
		},
		{
			name: "admin options",
			stmts: []evStmt{
				{"AnalyticsAllRepoOptions", store.AnalyticsAllRepoOptionsSQL, ""},
				{"AnalyticsUserOptions", evSQLUserOptions, ""},
				{"AnalyticsAllHistoryStart", evSQLAllHistory, "NULL::uuid, NULL::text, " + kinds},
			},
			run: func(ctx context.Context, q *store.Queries) error {
				if _, err := q.AnalyticsAllRepoOptions(ctx); err != nil {
					return err
				}
				if _, err := q.AnalyticsUserOptions(ctx); err != nil {
					return err
				}
				_, err := q.AnalyticsAllHistoryStart(ctx, store.AnalyticsAllHistoryStartParams{Kinds: runkind.All()})
				return err
			},
		},
	}
}

func (h *evHarness) workloads() []evWorkload {
	all := []evWorkload{
		h.spendWorkload("owner-30d", h.topOwner, analytics.Window30d, "harness", "kind"),
		h.spendWorkload("owner-90d", h.topOwner, analytics.Window90d, "harness", "kind"),
		h.spendWorkload("admin-all-30d", uuid.Nil, analytics.Window30d, "harness", "kind"),
		h.spendWorkload("admin-all-window-all", uuid.Nil, analytics.WindowAll, "harness", "kind"),
		h.spendWorkload("admin-30d-user-user", uuid.Nil, analytics.Window30d, "user", "user"),
		h.spendWorkload("admin-all-window-user-user", uuid.Nil, analytics.WindowAll, "user", "user"),
		h.spendWorkload("admin-30d-repo-repo", uuid.Nil, analytics.Window30d, "repo", "repo"),
		h.spendWorkload("admin-all-window-repo-repo", uuid.Nil, analytics.WindowAll, "repo", "repo"),
		h.spendWorkload("owner-window-all", h.topOwner, analytics.WindowAll, "harness", "kind"),
		h.spendWorkloadWith("owner-30d-harness-kind", h.topOwner, analytics.Window30d, "harness", "kind",
			evSpendOpts{harness: "claude", kinds: []string{runkind.Issue}}),
		h.spendWorkloadWith("admin-user-30d-harness-kind", h.topOwner, analytics.Window30d, "harness", "kind",
			evSpendOpts{harness: "claude", kinds: []string{runkind.Issue}, revealRepos: true}),
	}
	// Issue #4730: the Quality statements. The admin route's user=<uuid> request runs the same
	// owner-shaped statement as the owner route; it is listed under its own name so the table
	// carries the four scopes the HTTP evidence covers.
	all = append(all, h.qualityWorkloads()...)
	all = append(all, h.optionWorkloads()...)
	all = append(all, h.capacityWorkloads()...)
	return evOnly(all)
}

// evOnly applies UZI_EVIDENCE_ONLY (comma list of workload-name substrings).
func evOnly(all []evWorkload) []evWorkload {
	only := os.Getenv("UZI_EVIDENCE_ONLY")
	if only == "" {
		return all
	}
	var out []evWorkload
	for _, w := range all {
		if evNameSelected(w.name) {
			out = append(out, w)
		}
	}
	return out
}

func evNameSelected(name string) bool {
	only := os.Getenv("UZI_EVIDENCE_ONLY")
	if only == "" {
		return true
	}
	for _, f := range strings.Split(only, ",") {
		if f != "" && strings.Contains(name, f) {
			return true
		}
	}
	return false
}

// ---- measurement ----

type evTiming struct {
	median, p95, max time.Duration
	n                int
	reduced          bool
	// jit and pid are the measuring connection's jit setting (after the SETs) and backend pid.
	jit string
	pid int64
}

func (h *evHarness) measure(phase string, w evWorkload, modes []string, fullPlans bool, idxNames ...string) {
	h.t.Helper()
	phase = os.Getenv("UZI_EVIDENCE_LABEL") + phase
	h.logf("\n==== [%s] %s ====", phase, w.name)
	// A jit-off workload (Quality) switches jit off on the EXPLAIN connection for its EXPLAINs only
	// and restores the pre value; when the harness already runs jit off (Reliability phase) nothing
	// is touched, so its own SET jit = off stays in force.
	switchJit := w.jitOff && !h.jitOff
	var preJit string
	if switchJit {
		h.scalar(`SELECT current_setting('jit')`, &preJit)
		h.simple("SET jit = off")
	}
	for _, mode := range []string{"custom", "generic"} {
		for _, st := range w.stmts {
			var jit string
			var pid int64
			h.scalar(`SELECT current_setting('jit'), pg_backend_pid()`, &jit, &pid)
			p := h.explain(mode, st)
			group := h.shapeGroup
			if group == "" {
				group = phase
			}
			h.logf("PLAN-SHAPE group=%s key=%s/%s/%s workload=%s stmt=%s mode=%s sql=%s args=%s tree=%s",
				group, w.name, st.name, mode, w.name, st.name, mode, evMD5(st.sql), evMD5(st.args), p.tree)
			if h.onPlan != nil {
				h.onPlan(w, mode, st, p)
			}
			h.logf("-- EXPLAIN %s plan_cache_mode=%s (generic_plans=%d custom_plans=%d): exec=%.1fms planning=%.1fms temp_written_blocks=%d temp_read_blocks=%d disk_sorts=%d jit_ms=%.1f jit_funcs=%.0f shared_hit=%d shared_read=%d jit=%s pid=%d",
				st.name, mode, p.generic, p.custom, p.execMs, p.planMs, p.tempW, p.tempR, p.sortDisk, p.jitMs, p.jitFuncs, p.sharedHit, p.sharedRead, jit, pid)
			for _, n := range idxNames {
				h.logf("   uses %s: %v", n, p.usesIndex(n))
			}
			h.logf("   runs_pkey probes (loops): %.0f", p.loopsOf("Index Scan using runs_pkey on runs")+p.loopsOf("Index Only Scan using runs_pkey on runs"))
			h.logf("   scans:")
			for _, l := range p.scanLines() {
				h.logf("     %s", l)
			}
			for _, l := range p.nlLines {
				h.logf("   NL %s", l)
			}
			if fullPlans {
				h.logf("   plan (interesting nodes):")
				for _, l := range p.lines {
					h.logf("     %s", l)
				}
			}
		}
	}
	if switchJit {
		h.simple("RESET jit")
		var post string
		h.scalar(`SELECT current_setting('jit')`, &post)
		if post != preJit {
			h.t.Fatalf("%s: jit is %q after RESET jit, was %q before the Quality EXPLAINs", w.name, post, preJit)
		}
	}
	for _, mode := range modes {
		tm := h.timeWorkload(w, mode)
		if h.onTiming != nil {
			h.onTiming(phase, w, mode, tm)
		}
		h.logf("TIMING %s %s mode=%s n=%d reduced=%v median=%.1fms p95=%.1fms max=%.1fms jit=%s pid=%d",
			phase, w.name, mode, tm.n, tm.reduced, ms(tm.median), ms(tm.p95), ms(tm.max), tm.jit, tm.pid)
	}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (h *evHarness) timeWorkload(w evWorkload, mode string) evTiming {
	h.t.Helper()
	h.attempt()
	c, err := h.pool.Acquire(h.ctx)
	if err != nil {
		h.t.Fatalf("acquire: %v", err)
	}
	// One deferred func owns the connection from here on: it restores the session and releases the
	// connection, or discards it (Hijack + Close) and fails the test when the restore cannot be
	// proven. It runs on every exit path, including a Fatalf below, and calls exactly one of
	// Release or Hijack.
	var preJit, prePCM string
	var prePid int64
	captured := false
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var problem string
		if !captured {
			problem = "the pre-timing session settings were never captured"
		} else {
			// RESET ALL clears plan_cache_mode, statement_timeout and jit (it leaves pgx's
			// client-side statement cache valid, unlike DISCARD ALL).
			if _, err := c.Exec(rctx, `RESET ALL`, pgx.QueryExecModeSimpleProtocol); err != nil {
				problem = fmt.Sprintf("RESET ALL: %v", err)
			} else {
				var postJit, postPCM string
				var postPid int64
				if err := c.QueryRow(rctx, `SELECT current_setting('jit'), current_setting('plan_cache_mode'), pg_backend_pid()`, pgx.QueryExecModeSimpleProtocol).Scan(&postJit, &postPCM, &postPid); err != nil {
					problem = fmt.Sprintf("read restored settings: %v", err)
				} else if postJit != preJit || postPCM != prePCM || postPid != prePid {
					problem = fmt.Sprintf("restored jit=%s plan_cache_mode=%s pid=%d, want jit=%s plan_cache_mode=%s pid=%d", postJit, postPCM, postPid, preJit, prePCM, prePid)
				} else {
					h.logf("   restored jit=%s plan_cache_mode=%s pid=%d", postJit, postPCM, postPid)
				}
			}
		}
		if problem != "" {
			h.t.Errorf("%s: timing connection not restored (%s); discarding it", w.name, problem)
			pc := c.Hijack()
			_ = pc.Close(rctx)
			return
		}
		c.Release()
	}()
	if err := c.QueryRow(h.ctx, `SELECT current_setting('jit'), current_setting('plan_cache_mode'), pg_backend_pid()`, pgx.QueryExecModeSimpleProtocol).Scan(&preJit, &prePCM, &prePid); err != nil {
		h.t.Fatalf("read session settings: %v", err)
	}
	captured = true
	stmts := []string{`SET statement_timeout = 0`, fmt.Sprintf("SET plan_cache_mode = force_%s_plan", mode)}
	if h.jitOff || w.jitOff {
		stmts = append(stmts, `SET jit = off`)
	}
	for _, s := range stmts {
		if _, err := c.Exec(h.ctx, s, pgx.QueryExecModeSimpleProtocol); err != nil {
			h.t.Fatalf("%s: %v", s, err)
		}
	}
	tm := evTiming{}
	if err := c.QueryRow(h.ctx, `SELECT current_setting('jit'), pg_backend_pid()`, pgx.QueryExecModeSimpleProtocol).Scan(&tm.jit, &tm.pid); err != nil {
		h.t.Fatalf("read timing session settings: %v", err)
	}
	q := store.New(c)
	run := w.run
	if w.rawRun != nil {
		run = func(ctx context.Context, _ *store.Queries) error { return w.rawRun(ctx, c) }
	}
	warm, n := 3, h.runs
	for i := 0; i < warm; i++ {
		start := time.Now()
		if err := run(h.ctx, q); err != nil {
			h.t.Fatalf("%s warm-up: %v", w.name, err)
		}
		// A statement that already takes more than 8 s (the request budget) is measured with one
		// warm-up and at most 8 runs; the table flags it as reduced.
		if i == 0 && time.Since(start) > 8*time.Second {
			warm, n, tm.reduced = 1, min(n, 8), true
		}
	}
	durs := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		if err := run(h.ctx, q); err != nil {
			h.t.Fatalf("%s: %v", w.name, err)
		}
		durs = append(durs, time.Since(start))
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	tm.n = len(durs)
	if tm.n%2 == 1 {
		tm.median = durs[tm.n/2]
	} else {
		tm.median = (durs[tm.n/2-1] + durs[tm.n/2]) / 2
	}
	tm.p95 = durs[int(math.Ceil(0.95*float64(tm.n)))-1]
	tm.max = durs[tm.n-1]
	return tm
}

// ---- EXPLAIN ----

type evScan struct{ loops, rows, ms float64 }

type evPlan struct {
	execMs, planMs        float64
	jitMs, jitFuncs       float64
	tempW, tempR          int64
	sharedHit, sharedRead int64
	generic, custom       int64
	scans                 map[string]*evScan
	lines, nlLines        []string
	indexNames            map[string]bool
	sortDisk              int
	totalMs               float64
	root                  map[string]any // the EXPLAIN plan root, for checks that need the tree
	tree                  string         // complete pre-order node list (evShapeNodes), no timings or rows
}

func (p *evPlan) loopsOf(label string) float64 {
	if s := p.scans[label]; s != nil {
		return s.loops
	}
	return 0
}

func (p *evPlan) usesIndex(name string) bool { return p.indexNames[name] }

func (p *evPlan) scanLines() []string {
	keys := make([]string, 0, len(p.scans))
	for k := range p.scans {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		s := p.scans[k]
		out = append(out, fmt.Sprintf("%-70s loops=%.0f rows=%.0f time=%.1fms", k, s.loops, s.rows, s.ms))
	}
	return out
}

// explain PREPAREs st and runs EXPLAIN (ANALYZE, BUFFERS) EXECUTE under the given plan_cache_mode.
// A generic-mode plan is only accepted when pg_prepared_statements shows generic_plans >= 1.
func (h *evHarness) explain(mode string, st evStmt) *evPlan {
	h.t.Helper()
	h.attempt()
	h.simple(fmt.Sprintf("SET plan_cache_mode = force_%s_plan", mode))
	if err := h.deallocateAll(); err != nil {
		h.t.Fatalf("%s: deallocate all: %v", st.name, err)
	}
	h.simple("PREPARE evstmt AS " + st.sql)
	exec := "EXECUTE evstmt"
	if st.args != "" {
		exec += "(" + st.args + ")"
	}
	var raw []byte
	h.scalar("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+exec, &raw)
	p := &evPlan{scans: map[string]*evScan{}, indexNames: map[string]bool{}}
	h.scalar(`SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE name = 'evstmt'`, &p.generic, &p.custom)
	if err := h.deallocateAll(); err != nil {
		h.t.Fatalf("%s: deallocate all: %v", st.name, err)
	}
	h.simple("RESET plan_cache_mode")
	if mode == "generic" && p.generic < 1 {
		h.t.Fatalf("%s: generic_plans = %d; EXPLAIN did not run the generic plan", st.name, p.generic)
	}
	var doc []map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		h.t.Fatalf("%s: decode EXPLAIN JSON: %v", st.name, err)
	}
	p.execMs, _ = doc[0]["Execution Time"].(float64)
	p.planMs, _ = doc[0]["Planning Time"].(float64)
	if jit, ok := doc[0]["JIT"].(map[string]any); ok {
		p.jitFuncs = evNum(jit, "Functions")
		if tm, ok := jit["Timing"].(map[string]any); ok {
			p.jitMs = evNum(tm, "Total")
		}
	}
	root, _ := doc[0]["Plan"].(map[string]any)
	p.totalMs = p.execMs
	p.root = root
	p.sharedHit, p.sharedRead = int64(evNum(root, "Shared Hit Blocks")), int64(evNum(root, "Shared Read Blocks"))
	p.walk(root, 0)
	var nodes []string
	evShapeNodes(root, 0, &nodes)
	p.tree = strings.Join(nodes, ";")
	return p
}

func evNum(n map[string]any, k string) float64 { f, _ := n[k].(float64); return f }

func evStr(n map[string]any, k string) string { s, _ := n[k].(string); return s }

func evKids(n map[string]any) []map[string]any {
	raw, _ := n["Plans"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, k := range raw {
		if m, ok := k.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func evLabel(n map[string]any) string {
	l := evStr(n, "Node Type")
	if jt := evStr(n, "Join Type"); jt != "" && strings.Contains(l, "Join") {
		l += " (" + jt + ")"
	}
	if ix := evStr(n, "Index Name"); ix != "" {
		l += " using " + ix
	}
	if rel := evStr(n, "Relation Name"); rel != "" {
		l += " on " + rel
	}
	if cte := evStr(n, "CTE Name"); cte != "" {
		l += " " + cte
	}
	if sn := evStr(n, "Subplan Name"); sn != "" {
		l += " [" + sn + "]"
	}
	return l
}

func (p *evPlan) walk(n map[string]any, depth int) {
	loops := evNum(n, "Actual Loops")
	rows := evNum(n, "Actual Rows") * loops
	timeMs := evNum(n, "Actual Total Time") * loops
	label := evLabel(n)
	tw := int64(evNum(n, "Temp Written Blocks"))
	if tw > p.tempW {
		p.tempW = tw
	}
	if tr := int64(evNum(n, "Temp Read Blocks")); tr > p.tempR {
		p.tempR = tr
	}
	if evStr(n, "Sort Space Type") == "Disk" {
		p.sortDisk++
	}
	nodeType := evStr(n, "Node Type")
	isScan := evStr(n, "Relation Name") != "" || evStr(n, "Index Name") != ""
	if ix := evStr(n, "Index Name"); ix != "" {
		p.indexNames[ix] = true
	}
	if isScan {
		s := p.scans[label]
		if s == nil {
			s = &evScan{}
			p.scans[label] = s
		}
		s.loops += loops
		s.rows += rows
		s.ms += timeMs
	}
	isJoin := strings.Contains(nodeType, "Join") || nodeType == "Nested Loop"
	interesting := isScan || isJoin || nodeType == "CTE Scan" || nodeType == "WindowAgg" ||
		tw > 0 || (p.totalMs > 0 && timeMs >= 0.05*p.totalMs)
	if interesting {
		spill := ""
		if tw > 0 {
			spill = fmt.Sprintf(" temp_written=%d", tw)
		}
		if sm := evStr(n, "Sort Method"); sm != "" {
			spill += " sort=" + sm + "/" + evStr(n, "Sort Space Type")
		}
		p.lines = append(p.lines, fmt.Sprintf("%s%s rows=%.0f loops=%.0f time=%.1fms%s", strings.Repeat("  ", min(depth, 24)), label, rows, loops, timeMs, spill))
	}
	kids := evKids(n)
	if nodeType == "Nested Loop" && len(kids) == 2 {
		inner := kids[1]
		il := evNum(inner, "Actual Loops")
		if il >= 1000 || rows >= 50000 {
			p.nlLines = append(p.nlLines, fmt.Sprintf("%s: outer=%s (rows %.0f) inner=%s (loops %.0f, rows/loop %.1f) total_rows=%.0f time=%.1fms",
				evLabel(n), evLabel(kids[0]), evNum(kids[0], "Actual Rows")*evNum(kids[0], "Actual Loops"), evLabel(inner), il, evNum(inner, "Actual Rows"), rows, timeMs))
		}
	}
	for _, k := range kids {
		p.walk(k, depth+1)
	}
}

// ---- Issue #4685 (m3): Reliability and latest-failure evidence ----

const (
	evTerminalIdxName = "runs_terminal_end_idx"
	evTerminalIdxDDL  = `CREATE INDEX runs_terminal_end_idx ON runs ((COALESCE(finished_at, status_since)), id) WHERE status IN ('completed', 'failed', 'cancelled')`
	// evLandablePct is the share (percent) of Delivery agent_failure runs rewritten to a
	// human-landable fail_origin. The seed's origins are not landable, so without the rewrite
	// the needs_landing branch of the cohort statement never fires.
	evLandablePct = 35
)

func evSQLTextArray(vals []string) string {
	return "ARRAY['" + strings.Join(vals, "', '") + "']::text[]"
}

func evHash(col, salt string) string {
	return "(hashtext(" + col + "::text || '" + salt + "')::bigint & 2147483647)"
}

// evLandableWrite is one statement of the landable-origin step. seqOnly marks the UPDATE of runs,
// which runs with index, bitmap and index-only scans off after a plain EXPLAIN has shown one Seq
// Scan of runs, so the new row versions land in physical order.
type evLandableWrite struct {
	sql     string
	seqOnly bool
}

// evLandableStmts is the landable-origin step. Every selection is a function of the run id, so
// the step is idempotent under UZI_EVIDENCE_RESEED=0. Shares: evLandablePct of Delivery
// agent_failure runs get a landable origin; of those, 30% an available recovery capture, 10% an
// expired capture (a decoy the statement must not count), 25% a preserved patch (independent
// hash), the rest neither. 5% of Delivery runs carry a requeue count.
//
// The three changes to runs are ONE UPDATE statement, each column a CASE over the pre-update row,
// so every row is rewritten at most once. As three statements, a row updated by the first would be
// updated again by the second and third; whether each rewrite stays on the page (HOT) or moves to
// another depends on free space, which in-page pruning between the statements changes, and pruning
// can be skipped when the checkpointer or the background writer pins the buffer. The physical row
// placement, and with it the ctid layout digest and the planner statistics, would then differ
// between two runs of the same step.
//
// Issue #4921: the step is deterministic in every byte the planner statistics read. Ids are
// md5(<run id> || '<salt>')::uuid, never gen_random_uuid(); every timestamp, including the
// created_at and updated_at that default to now(), is a literal derived from evNowRFC; both
// INSERT...SELECT statements order by their source run id, so the rows land in a fixed physical
// order. It ends without an ANALYZE: the pin of the rel-base phase (evPinStats) owns that.
func evLandableStmts() []evLandableWrite {
	origins := evSQLTextArray(workersvc.AllHumanLandableFailOrigins())
	deliv := evSQLTextArray(runkind.Delivery())
	n := strconv.Itoa(len(workersvc.AllHumanLandableFailOrigins()))
	at := `TIMESTAMPTZ '` + evNowRFC + `'`
	// ~3.2 KB of incompressible text: stored out of line, so it widens nothing in the heap. The
	// ORDER BY g makes the aggregate a function of the run id alone, not of the scan order.
	patch := `(SELECT string_agg(md5(runs.id::text || g::text), '' ORDER BY g) FROM generate_series(1, 100) g)`
	hashO, hashP, hashQ := evHash("id", "o"), evHash("id", "p"), evHash("id", "q")
	// The three selections, each a function of the pre-update row. origin: a Delivery agent_failure
	// run gets a landable fail_origin. patchRows: a failed run whose origin is landable AFTER that
	// rewrite (origin itself, or already landable) gets the preserved patch; the IS DISTINCT FROM
	// guard keeps a rerun from rewriting the rows with the same value, so a rerun updates no row and
	// the step is physically idempotent. requeue: a Delivery run without a requeue count gets one.
	origin := `status = 'failed' AND fail_origin = 'agent_failure' AND kind = ANY(` + deliv + `) AND ` + hashO + ` % 100 < ` + strconv.Itoa(evLandablePct)
	patchRows := `status = 'failed' AND ((` + origin + `) OR fail_origin = ANY(` + origins + `)) AND ` + hashP + ` % 100 < 25 AND preserved_patch IS DISTINCT FROM ` + patch
	requeue := `kind = ANY(` + deliv + `) AND requeue_count = 0 AND ` + hashQ + ` % 100 < 5`
	return []evLandableWrite{
		{sql: `UPDATE runs SET
			 fail_origin = CASE WHEN ` + origin + ` THEN (` + origins + `)[1 + ((` + hashO + ` / 100) % ` + n + `)::int] ELSE fail_origin END,
			 preserved_patch = CASE WHEN ` + patchRows + ` THEN ` + patch + ` ELSE preserved_patch END,
			 requeue_count = CASE WHEN ` + requeue + ` THEN 1 + ((` + hashQ + ` / 100) % 3)::int ELSE requeue_count END
			 WHERE (` + origin + `) OR (` + patchRows + `) OR (` + requeue + `)`, seqOnly: true},
		{sql: `INSERT INTO recovery_custody_holds (id, user_id, repo_id, run_id, generation, state, original_worker_id, original_worker_identity, created_at, updated_at, released_at)
		 SELECT md5(r.id::text || 'hold')::uuid, r.user_id, r.repo_id, r.id, 1, 'released', md5(r.id::text || 'worker')::uuid, 'ev-worker', ` + at + `, ` + at + `, ` + at + `
		 FROM runs r
		 WHERE r.status = 'failed' AND r.fail_origin = ANY(` + origins + `) AND ` + evHash("r.id", "c") + ` % 100 < 40
		   AND NOT EXISTS (SELECT 1 FROM recovery_custody_holds h WHERE h.run_id = r.id)
		 ORDER BY r.id`},
		{sql: `INSERT INTO recovery_captures (id, hold_id, run_id, user_id, original_worker_identity, source_sha, idempotency_key, state, manifest_bound, created_at, updated_at, expires_at)
		 SELECT md5(h.run_id::text || 'capture')::uuid, h.id, h.run_id, h.user_id, 'ev-worker', md5(h.run_id::text), 'ev-' || h.run_id::text,
		        CASE WHEN ` + evHash("h.run_id", "c") + ` % 100 < 30 THEN 'available' ELSE 'expired' END, true, ` + at + `, ` + at + `, ` + at + ` + interval '7 days'
		 FROM recovery_custody_holds h
		 WHERE h.original_worker_identity = 'ev-worker'
		   AND NOT EXISTS (SELECT 1 FROM recovery_captures c WHERE c.hold_id = h.id)
		 ORDER BY h.run_id`},
	}
}

// evLandableInsertColumns are the columns the two INSERT statements of the landable step set; any
// other column of those tables whose default is volatile would make the step non-deterministic.
var evLandableInsertColumns = map[string][]string{
	"recovery_custody_holds": {"id", "user_id", "repo_id", "run_id", "generation", "state", "original_worker_id", "original_worker_identity", "created_at", "updated_at", "released_at"},
	"recovery_captures":      {"id", "hold_id", "run_id", "user_id", "original_worker_identity", "source_sha", "idempotency_key", "state", "manifest_bound", "created_at", "updated_at", "expires_at"},
}

// checkWriteDeterminism fails when a column the landable INSERTs leave to its default has a
// volatile default (now(), random(), gen_random_uuid() and the like).
func (h *evHarness) checkWriteDeterminism() error {
	for _, table := range slices.Sorted(maps.Keys(evLandableInsertColumns)) {
		cols, err := h.evStrings(`SELECT column_name::text FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ` + evQuoteLit(table) +
			` AND column_default ~* '(now\(|random|clock_timestamp|statement_timestamp|transaction_timestamp|current_timestamp|current_date|gen_random_uuid|uuid_generate)' ORDER BY ordinal_position`)
		if err != nil {
			return fmt.Errorf("write determinism: %w", err)
		}
		for _, c := range cols {
			if !slices.Contains(evLandableInsertColumns[table], c) {
				return fmt.Errorf("write determinism: %s.%s has a volatile default the landable step does not set", table, c)
			}
		}
	}
	return nil
}

func (h *evHarness) landableStep() {
	h.t.Helper()
	h.logf("\n######## RELIABILITY: landable-origin step (%d%% of Delivery agent_failure runs) ########", evLandablePct)
	start := time.Now()
	if err := h.checkWriteDeterminism(); err != nil {
		h.t.Fatal(err)
	}
	for _, w := range evLandableStmts() {
		if !w.seqOnly {
			h.simple(w.sql)
			continue
		}
		for _, set := range []string{"enable_indexscan", "enable_bitmapscan", "enable_indexonlyscan"} {
			h.simple("SET " + set + " = off")
		}
		var raw []byte
		h.scalar("EXPLAIN (FORMAT JSON) "+w.sql, &raw)
		if err := evOnlySeqScanOn(raw, "runs"); err != nil {
			h.t.Fatalf("landable write is not a plain sequential scan of runs: %v: %.120s", err, w.sql)
		}
		h.simple(w.sql)
		for _, set := range []string{"enable_indexscan", "enable_bitmapscan", "enable_indexonlyscan"} {
			h.simple("RESET " + set)
		}
	}
	h.logf("landable step took %s", time.Since(start).Round(time.Millisecond))
	land := "status = 'failed' AND fail_origin = ANY(" + evSQLTextArray(workersvc.AllHumanLandableFailOrigins()) + ")"
	capOK := "EXISTS (SELECT 1 FROM recovery_captures c WHERE c.run_id = runs.id AND c.user_id = runs.user_id AND c.state = 'available')"
	for _, q := range []string{
		`SELECT 'landable-origin failed runs', count(*) FROM runs WHERE ` + land,
		`SELECT '  with available capture only', count(*) FROM runs WHERE ` + land + ` AND ` + capOK + ` AND preserved_patch IS NULL`,
		`SELECT '  with preserved_patch only', count(*) FROM runs WHERE ` + land + ` AND NOT ` + capOK + ` AND preserved_patch IS NOT NULL`,
		`SELECT '  with both', count(*) FROM runs WHERE ` + land + ` AND ` + capOK + ` AND preserved_patch IS NOT NULL`,
		`SELECT '  with neither (not needs_landing)', count(*) FROM runs WHERE ` + land + ` AND NOT ` + capOK + ` AND preserved_patch IS NULL`,
		`SELECT '  expired-capture decoys without patch', count(*) FROM runs WHERE ` + land + ` AND NOT ` + capOK + ` AND preserved_patch IS NULL AND EXISTS (SELECT 1 FROM recovery_captures c WHERE c.run_id = runs.id AND c.state = 'expired')`,
		`SELECT 'recovery_captures available/expired', (SELECT count(*) FILTER (WHERE state = 'available') FROM recovery_captures) || '/' || (SELECT count(*) FILTER (WHERE state = 'expired') FROM recovery_captures)`,
		`SELECT 'failed origins', string_agg(coalesce(fail_origin, 'NULL') || '=' || c, ' ' ORDER BY fail_origin) FROM (SELECT fail_origin, count(*) c FROM runs WHERE status = 'failed' GROUP BY 1) x`,
		`SELECT 'requeued runs', count(*) FROM runs WHERE requeue_count > 0`,
	} {
		h.logf("%s", h.shape(q))
	}
}

// evRelSpec is one request shape: the scope (owner-shaped or all-users statement), the window
// and the cohort filters. breakdowns lists the Breakdown values the shape is measured with.
type evRelSpec struct {
	name       string
	owner      uuid.UUID // uuid.Nil: the all-users statements
	window     analytics.Window
	repo       uuid.UUID
	reveal     bool // the admin route with user=<uuid>: owner-shaped statement, repo names revealed
	breakdowns []string
	idx        bool // re-measured with the runs_terminal_end_idx candidate
	// supportingOnly (issue #4898) is the production kind=supporting request shape: authorize,
	// ComputeBounds(now, UTC, window, nil) and only the supporting-failures statement.
	supportingOnly bool
}

func evRepoArg(id uuid.UUID) pgtype.UUID {
	if id == uuid.Nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: id, Valid: true}
}

// The request-path parameter builders: evRequestOps (the one list of a request's statements) runs
// the statements with them, relRequestOnce on the production snapshot and evRequestStmts on a
// capture that renders the same parameters as EXECUTE literals for the plan-only probe.

func evHistoryOwnerParams(spec evRelSpec) store.AnalyticsOwnerHistoryStartParams {
	return store.AnalyticsOwnerHistoryStartParams{UserID: spec.owner, RepoID: evRepoArg(spec.repo), Kinds: runkind.Delivery()}
}

func evHistoryAllParams(spec evRelSpec) store.AnalyticsAllHistoryStartParams {
	return store.AnalyticsAllHistoryStartParams{RepoID: evRepoArg(spec.repo), Kinds: runkind.Delivery()}
}

func evLatestOwnerParams(spec evRelSpec) store.AnalyticsOwnerLatestFailureParams {
	return store.AnalyticsOwnerLatestFailureParams{UserID: spec.owner, RepoID: evRepoArg(spec.repo), Kinds: runkind.Delivery()}
}

func evLatestAllParams(spec evRelSpec) store.AnalyticsAllLatestFailureParams {
	return store.AnalyticsAllLatestFailureParams{RepoID: evRepoArg(spec.repo), Kinds: runkind.Delivery()}
}

func evRepoAccessParams(spec evRelSpec) store.AnalyticsOwnerRepoAccessibleParams {
	return store.AnalyticsOwnerRepoAccessibleParams{RepoID: spec.repo, UserID: spec.owner}
}

func evRelHistory(ctx context.Context, q *store.Queries, spec evRelSpec) (*time.Time, error) {
	var hist pgtype.Timestamptz
	var err error
	if spec.owner != uuid.Nil {
		hist, err = q.AnalyticsOwnerHistoryStart(ctx, evHistoryOwnerParams(spec))
	} else {
		hist, err = q.AnalyticsAllHistoryStart(ctx, evHistoryAllParams(spec))
	}
	if err != nil || !hist.Valid {
		return nil, err
	}
	e := hist.Time
	return &e, nil
}

func evRelOwnerParams(spec evRelSpec, breakdown string, b analytics.Bounds) store.AnalyticsOwnerReliabilityParams {
	var prev pgtype.Timestamptz
	if b.PreviousFrom != nil {
		prev = spendTS(*b.PreviousFrom)
	}
	return store.AnalyticsOwnerReliabilityParams{
		From: spendTS(b.From), PreviousFrom: prev, Breakdown: breakdown, Now: spendTS(b.Now), FoldFrom: spendTS(b.FoldFrom),
		BucketStarts: spendTSs(b.BucketStarts), BucketEnds: spendTSs(b.BucketEnds),
		RollStarts: spendTSs(b.RollStarts), RollEnds: spendTSs(b.RollEnds),
		RollHarnesses: []string{"claude", "codex"}, LandableOrigins: workersvc.AllHumanLandableFailOrigins(),
		RevealRepos: spec.reveal, UserID: spec.owner, RepoID: evRepoArg(spec.repo), Kinds: runkind.Delivery(),
	}
}

func evRelAllParams(spec evRelSpec, breakdown string, b analytics.Bounds) store.AnalyticsAllReliabilityParams {
	var prev pgtype.Timestamptz
	if b.PreviousFrom != nil {
		prev = spendTS(*b.PreviousFrom)
	}
	return store.AnalyticsAllReliabilityParams{
		From: spendTS(b.From), PreviousFrom: prev, Breakdown: breakdown, Now: spendTS(b.Now), FoldFrom: spendTS(b.FoldFrom),
		BucketStarts: spendTSs(b.BucketStarts), BucketEnds: spendTSs(b.BucketEnds),
		RollStarts: spendTSs(b.RollStarts), RollEnds: spendTSs(b.RollEnds),
		RollHarnesses: []string{"claude", "codex"}, LandableOrigins: workersvc.AllHumanLandableFailOrigins(),
		RepoID: evRepoArg(spec.repo), Kinds: runkind.Delivery(),
	}
}

func (h *evHarness) relCohortWorkload(spec evRelSpec, breakdown string) evWorkload {
	h.t.Helper()
	earliest, err := evRelHistory(h.ctx, h.q, spec)
	if err != nil {
		h.t.Fatalf("history start: %v", err)
	}
	b, err := analytics.ComputeBounds(h.now, time.UTC, spec.window, earliest)
	if err != nil {
		h.t.Fatalf("ComputeBounds: %v", err)
	}
	capture := &capturingDBTX{}
	cq := store.New(capture)
	w := evWorkload{name: "rel-" + spec.name + "-" + breakdown, idx: spec.idx}
	if spec.owner != uuid.Nil {
		p := evRelOwnerParams(spec, breakdown, b)
		_, _ = cq.AnalyticsOwnerReliability(h.ctx, p)
		w.stmts = []evStmt{{name: "AnalyticsOwnerReliability", sql: store.AnalyticsOwnerReliabilitySQL}}
		w.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsOwnerReliability(ctx, p)
			return err
		}
	} else {
		p := evRelAllParams(spec, breakdown, b)
		_, _ = cq.AnalyticsAllReliability(h.ctx, p)
		w.stmts = []evStmt{{name: "AnalyticsAllReliability", sql: store.AnalyticsAllReliabilitySQL}}
		w.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsAllReliability(ctx, p)
			return err
		}
	}
	lits := make([]string, len(capture.args))
	for i, a := range capture.args {
		lits[i] = sqlLiteral(h.t, a)
	}
	w.stmts[0].args = strings.Join(lits, ", ")
	h.logf("WORKLOAD %s: window=%s buckets=%d rolling=%d from=%s fold_from=%s reveal=%v repo=%s",
		w.name, spec.window, len(b.BucketStarts), len(b.RollStarts), b.From.Format(time.RFC3339), b.FoldFrom.Format(time.RFC3339), spec.reveal, spec.repo)
	return w
}

// evLatestSpec is one latest-failure scope: owner uuid.Nil is the all-users statement.
type evLatestSpec struct {
	name        string
	owner, repo uuid.UUID
	idx         bool
}

// evLatestPartsSQL returns the two parts of the latest-failure statement as standalone texts:
// the row lookup (the last_failure CTE) and the strict-after completed count with the failure's
// terminal timestamp as a parameter. The parameter order is $1 repo, $2 harness, $3 kinds, then
// the owner id (owner statement only), then the timestamp (count only).
func evLatestPartsSQL(owner bool) (row, count string) {
	userRow, userCnt, ended := "", "", "$4"
	if owner {
		userRow, userCnt, ended = " AND user_id = $4::uuid", " AND r3.user_id = $4::uuid", "$5"
	}
	row = `SELECT id, user_id, COALESCE(finished_at, status_since) AS ended_at, COALESCE(fail_origin, 'unknown') AS origin
		FROM runs
		WHERE status = 'failed' AND fail_origin IS DISTINCT FROM 'plan_rejected' AND fail_origin IS DISTINCT FROM 'base_diverged'
		  AND fn_outcome_kind(kind)` + userRow + `
		  AND ($1::uuid IS NULL OR repo_id = $1::uuid) AND ($2::text IS NULL OR harness = $2::text) AND kind = ANY($3::text[])
		ORDER BY COALESCE(finished_at, status_since) DESC, id DESC LIMIT 1`
	count = `SELECT count(*)::bigint FROM runs r3
		WHERE COALESCE(r3.finished_at, r3.status_since) > ` + ended + `::timestamptz
		  AND r3.status = 'completed' AND fn_outcome_kind(r3.kind)` + userCnt + `
		  AND ($1::uuid IS NULL OR r3.repo_id = $1::uuid) AND ($2::text IS NULL OR r3.harness = $2::text) AND r3.kind = ANY($3::text[])`
	return row, count
}

func evDrain(ctx context.Context, c *pgxpool.Conn, sql string, args []any) error {
	rows, err := c.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// latestWorkloads returns three workloads for one scope: the full sqlc statement, and its row
// lookup and strict-after count as standalone equivalent queries (the count's timestamp is the
// failure's real terminal timestamp), so the two parts are reported separately.
func (h *evHarness) latestWorkloads(sp evLatestSpec) []evWorkload {
	h.t.Helper()
	kinds := runkind.Delivery()
	repo := evRepoArg(sp.repo)
	ownerScope := sp.owner != uuid.Nil
	capture := &capturingDBTX{}
	cq := store.New(capture)
	full := evWorkload{name: "latest-" + sp.name + "-full", idx: sp.idx}
	var res store.AnalyticsAllLatestFailureRow
	var err error
	if ownerScope {
		p := store.AnalyticsOwnerLatestFailureParams{UserID: sp.owner, RepoID: repo, Kinds: kinds}
		var r store.AnalyticsOwnerLatestFailureRow
		r, err = h.q.AnalyticsOwnerLatestFailure(h.ctx, p)
		res = store.AnalyticsAllLatestFailureRow(r)
		_, _ = cq.AnalyticsOwnerLatestFailure(h.ctx, p)
		full.stmts = []evStmt{{name: "AnalyticsOwnerLatestFailure", sql: store.AnalyticsOwnerLatestFailureSQL}}
		full.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsOwnerLatestFailure(ctx, p)
			return err
		}
	} else {
		p := store.AnalyticsAllLatestFailureParams{RepoID: repo, Kinds: kinds}
		res, err = h.q.AnalyticsAllLatestFailure(h.ctx, p)
		_, _ = cq.AnalyticsAllLatestFailure(h.ctx, p)
		full.stmts = []evStmt{{name: "AnalyticsAllLatestFailure", sql: store.AnalyticsAllLatestFailureSQL}}
		full.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsAllLatestFailure(ctx, p)
			return err
		}
	}
	if err != nil {
		h.t.Fatalf("latest failure: %v", err)
	}
	lits := make([]string, len(capture.args))
	for i, a := range capture.args {
		lits[i] = sqlLiteral(h.t, a)
	}
	full.stmts[0].args = strings.Join(lits, ", ")
	h.logf("LATEST %s: found=%v failed_at=%s origin=%s completed_since=%d repo=%s",
		sp.name, res.Found, res.FailedAt.Time.Format(time.RFC3339), res.Origin, res.CompletedSinceLastFailure, sp.repo)

	rowSQL, cntSQL := evLatestPartsSQL(ownerScope)
	rowArgs := []any{repo, pgtype.Text{}, kinds}
	if ownerScope {
		rowArgs = append(rowArgs, sp.owner)
	}
	cntArgs := append(slices.Clone(rowArgs), res.FailedAt)
	lit := func(args []any) string {
		out := make([]string, len(args))
		for i, a := range args {
			out[i] = sqlLiteral(h.t, a)
		}
		return strings.Join(out, ", ")
	}
	rowW := evWorkload{name: "latest-" + sp.name + "-row", idx: sp.idx,
		stmts:  []evStmt{{name: "latest-row-lookup", sql: rowSQL, args: lit(rowArgs)}},
		rawRun: func(ctx context.Context, c *pgxpool.Conn) error { return evDrain(ctx, c, rowSQL, rowArgs) }}
	cntW := evWorkload{name: "latest-" + sp.name + "-count", idx: sp.idx,
		stmts:  []evStmt{{name: "latest-strict-after-count", sql: cntSQL, args: lit(cntArgs)}},
		rawRun: func(ctx context.Context, c *pgxpool.Conn) error { return evDrain(ctx, c, cntSQL, cntArgs) }}
	return []evWorkload{full, rowW, cntW}
}

func (h *evHarness) busiestRepo(owner uuid.UUID) uuid.UUID {
	h.t.Helper()
	where := ""
	if owner != uuid.Nil {
		where = " AND user_id = '" + owner.String() + "'"
	}
	var id uuid.UUID
	var n int64
	h.scalar(`SELECT repo_id, count(*) FROM runs WHERE repo_id IS NOT NULL AND kind = ANY(`+evSQLTextArray(runkind.Delivery())+`)`+where+
		` GROUP BY repo_id ORDER BY count(*) DESC, repo_id LIMIT 1`, &id, &n)
	h.logf("busiest repo (owner=%s): %s with %d Delivery runs", owner, id, n)
	return id
}

func (h *evHarness) relSpecs() ([]evRelSpec, []evLatestSpec) {
	h.t.Helper()
	ownRepo, allRepo := h.busiestRepo(h.topOwner), h.busiestRepo(uuid.Nil)
	pmH := []string{"primary_model", "harness"}
	specs := []evRelSpec{
		{name: "owner-30d", owner: h.topOwner, window: analytics.Window30d, breakdowns: pmH},
		{name: "owner-all", owner: h.topOwner, window: analytics.WindowAll, breakdowns: pmH},
		{name: "admin-all-30d", window: analytics.Window30d, breakdowns: []string{"primary_model", "harness", "user"}, idx: true},
		{name: "admin-all-90d", window: analytics.Window90d, breakdowns: pmH, idx: true},
		{name: "admin-user-all", owner: h.topOwner, window: analytics.WindowAll, reveal: true, breakdowns: pmH},
		{name: "owner-30d-repo", owner: h.topOwner, window: analytics.Window30d, repo: ownRepo, breakdowns: pmH},
		{name: "admin-all-30d-repo", window: analytics.Window30d, repo: allRepo, breakdowns: pmH, idx: true},
	}
	latest := []evLatestSpec{
		{name: "owner", owner: h.topOwner},
		{name: "owner-repo", owner: h.topOwner, repo: ownRepo},
		{name: "all", idx: true},
		{name: "all-repo", repo: allRepo, idx: true},
	}
	return specs, latest
}

type evReqStep struct{ auth, hist, cohort, latest, supporting time.Duration }

// evReqState carries what a request's later statements take from its earlier ones: the history
// start and the bounds computed from it. given is set when earliest was read in advance (the
// plan-only capture, whose QueryRow returns a zero row whose Scan returns nil, not "no rows"), so
// the history statement leaves it alone.
type evReqState struct {
	earliest *time.Time
	b        analytics.Bounds
	given    bool
}

// evReqOp is one statement of a production request: the generated statement (name and SQL text),
// the timing step its time belongs to, an optional prep that runs untimed before it (the bounds
// the statement's parameters need) and run, which executes it on q with the request-path
// parameters.
type evReqOp struct {
	name, sql string
	step      func(*evReqStep) *time.Duration
	prep      func(*evReqState) error
	run       func(ctx context.Context, q *store.Queries, st *evReqState) error
}

// evRequestOps is the ONE list of the statements a production request of the shape runs, in the
// order it runs them: the authorize-equivalent reads (the timezone list, the user check of the
// admin route, the repo check of a repo filter), the history start, the cohort statement plus its
// document decode, the latest-failure statement and (issue #4898) the supporting-failures
// statement; the kind=supporting shape runs the authorize reads and the supporting statement only.
// relRequestOnce times these operations on the production snapshot and evRequestStmts renders the
// same operations' statements and arguments for the dependency check and the plan-only probe, so a
// statement added here is both timed and checked, and the two cannot drift.
func (h *evHarness) evRequestOps(spec evRelSpec, breakdown string) []evReqOp {
	auth := func(s *evReqStep) *time.Duration { return &s.auth }
	hist := func(s *evReqStep) *time.Duration { return &s.hist }
	cohort := func(s *evReqStep) *time.Duration { return &s.cohort }
	latest := func(s *evReqStep) *time.Duration { return &s.latest }
	supporting := func(s *evReqStep) *time.Duration { return &s.supporting }
	bounds := func(s *evReqState) error {
		b, err := analytics.ComputeBounds(h.now, time.UTC, spec.window, s.earliest)
		s.b = b
		return err
	}
	ops := []evReqOp{{name: "AnalyticsTimezoneNames", sql: store.AnalyticsTimezoneNamesSQL, step: auth,
		run: func(ctx context.Context, q *store.Queries, _ *evReqState) error {
			_, err := q.AnalyticsTimezoneNames(ctx)
			return err
		}}}
	if spec.reveal {
		ops = append(ops, evReqOp{name: "AnalyticsUserExists", sql: store.AnalyticsUserExistsSQL, step: auth,
			run: func(ctx context.Context, q *store.Queries, _ *evReqState) error {
				_, err := q.AnalyticsUserExists(ctx, spec.owner)
				return err
			}})
	}
	if spec.repo != uuid.Nil {
		if spec.owner == uuid.Nil {
			ops = append(ops, evReqOp{name: "AnalyticsRepoExists", sql: store.AnalyticsRepoExistsSQL, step: auth,
				run: func(ctx context.Context, q *store.Queries, _ *evReqState) error {
					_, err := q.AnalyticsRepoExists(ctx, spec.repo)
					return err
				}})
		} else {
			ops = append(ops, evReqOp{name: "AnalyticsOwnerRepoAccessible", sql: store.AnalyticsOwnerRepoAccessibleSQL, step: auth,
				run: func(ctx context.Context, q *store.Queries, _ *evReqState) error {
					_, err := q.AnalyticsOwnerRepoAccessible(ctx, evRepoAccessParams(spec))
					return err
				}})
		}
	}
	sup := evReqOp{name: "AnalyticsAllSupportingFailures", sql: store.AnalyticsAllSupportingFailuresSQL, step: supporting,
		run: func(ctx context.Context, q *store.Queries, s *evReqState) error {
			return evSupportingRead(ctx, q, spec, s.b)
		}}
	if spec.owner != uuid.Nil {
		sup.name, sup.sql = "AnalyticsOwnerSupportingFailures", store.AnalyticsOwnerSupportingFailuresSQL
	}
	if spec.supportingOnly {
		// The production supporting-only path: no history start, no cohort, no latest-failure read,
		// and bounds computed with no earliest run.
		sup.prep = bounds
		return append(ops, sup)
	}
	decode := func(raw []byte, err error) error {
		if err != nil {
			return err
		}
		_, err = store.DecodeAnalyticsReliabilityDoc(raw)
		return err
	}
	histOp := evReqOp{name: "AnalyticsAllHistoryStart", sql: store.AnalyticsAllHistoryStartSQL, step: hist,
		run: func(ctx context.Context, q *store.Queries, s *evReqState) error {
			earliest, err := evRelHistory(ctx, q, spec)
			if err != nil {
				return err
			}
			if !s.given {
				s.earliest = earliest
			}
			return nil
		}}
	cohortOp := evReqOp{name: "AnalyticsAllReliability", sql: store.AnalyticsAllReliabilitySQL, step: cohort, prep: bounds,
		run: func(ctx context.Context, q *store.Queries, s *evReqState) error {
			return decode(q.AnalyticsAllReliability(ctx, evRelAllParams(spec, breakdown, s.b)))
		}}
	latestOp := evReqOp{name: "AnalyticsAllLatestFailure", sql: store.AnalyticsAllLatestFailureSQL, step: latest,
		run: func(ctx context.Context, q *store.Queries, _ *evReqState) error {
			_, err := q.AnalyticsAllLatestFailure(ctx, evLatestAllParams(spec))
			return err
		}}
	if spec.owner != uuid.Nil {
		histOp.name, histOp.sql = "AnalyticsOwnerHistoryStart", store.AnalyticsOwnerHistoryStartSQL
		cohortOp.name, cohortOp.sql = "AnalyticsOwnerReliability", store.AnalyticsOwnerReliabilitySQL
		cohortOp.run = func(ctx context.Context, q *store.Queries, s *evReqState) error {
			return decode(q.AnalyticsOwnerReliability(ctx, evRelOwnerParams(spec, breakdown, s.b)))
		}
		latestOp.name, latestOp.sql = "AnalyticsOwnerLatestFailure", store.AnalyticsOwnerLatestFailureSQL
		latestOp.run = func(ctx context.Context, q *store.Queries, _ *evReqState) error {
			_, err := q.AnalyticsOwnerLatestFailure(ctx, evLatestOwnerParams(spec))
			return err
		}
	}
	ops = append(ops, histOp, cohortOp, latestOp)
	if evSupportingOn() {
		// Issue #4898: the supporting-failures statement, after the latest-failure read on the same snapshot.
		ops = append(ops, sup)
	}
	return ops
}

// relRequestOnce runs the production request sequence (evRequestOps) through
// store.RunAnalyticsSnapshot (8 s deadline, statement_timeout '8s', jit off), adding each
// statement's time to its step of the returned evReqStep. A statement that times out has its elapsed
// time (up to the 8 s deadline) added to its step as well, so the step medians that timeRequests
// reports include timeouts.
func (h *evHarness) relRequestOnce(spec evRelSpec, breakdown string) (time.Duration, evReqStep, error) {
	h.attempt()
	var st evReqStep
	ops := h.evRequestOps(spec, breakdown)
	start := time.Now()
	err := store.RunAnalyticsSnapshot(h.ctx, h.pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
		var state evReqState
		for _, op := range ops {
			if op.prep != nil {
				if err := op.prep(&state); err != nil {
					return err
				}
			}
			t0 := time.Now()
			err := op.run(ctx, s.Q, &state)
			*op.step(&st) += time.Since(t0)
			if err != nil {
				return err
			}
		}
		return nil
	})
	return time.Since(start), st, err
}

func evStats(d []time.Duration) (median, p95, maxD time.Duration) {
	if len(d) == 0 {
		return 0, 0, 0
	}
	s := slices.Clone(d)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	if n%2 == 1 {
		median = s[n/2]
	} else {
		median = (s[n/2-1] + s[n/2]) / 2
	}
	return median, s[int(math.Ceil(0.95*float64(n)))-1], s[n-1]
}

// timeRequests measures the request sequence on the production pool (default plan_cache_mode).
// A request that hits the 8 s deadline or statement_timeout is counted as a timeout and its
// elapsed time kept; any other error fails the harness. The elapsed time of a timed-out statement
// (up to the 8 s deadline) is added to its step, so the per-step medians include timeouts.
func (h *evHarness) timeRequests(phase string, spec evRelSpec, breakdown string) {
	h.t.Helper()
	name := "rel-" + spec.name + "-" + breakdown
	if !evNameSelected(name) {
		return
	}
	warm, n := 3, h.runs
	var totals, auth, hist, cohort, latest, supporting []time.Duration
	timeouts, warmTimeouts := 0, 0
	for i := 0; i < warm+n; i++ {
		d, st, err := h.relRequestOnce(spec, breakdown)
		timedOut := false
		if err != nil {
			if !errors.Is(store.ClassifyAnalyticsErr(err), store.ErrAnalyticsTimeout) {
				h.t.Fatalf("%s request: %v", name, err)
			}
			timedOut = true
		}
		if i < warm {
			// A warm-up is never a sample, timed out or not. A timed-out warm-up ends the warm-up
			// phase at itself (so the next request is measured) and shortens the measured run.
			if timedOut {
				warmTimeouts++
				warm, n = i+1, min(n, 5)
			}
			continue
		}
		if timedOut {
			timeouts++
		}
		totals, auth, hist, cohort, latest = append(totals, d), append(auth, st.auth), append(hist, st.hist), append(cohort, st.cohort), append(latest, st.latest)
		supporting = append(supporting, st.supporting)
	}
	med, p95, mx := evStats(totals)
	ma, _, _ := evStats(auth)
	mh, _, _ := evStats(hist)
	mc, _, _ := evStats(cohort)
	ml, _, _ := evStats(latest)
	msup, _, _ := evStats(supporting)
	h.logf("REQUEST %s%s %s n=%d timeouts=%d warm_timeouts=%d total median=%.1fms p95=%.1fms max=%.1fms | step medians: auth=%.1fms history=%.1fms cohort+decode=%.1fms latest=%.1fms supporting=%.1fms",
		os.Getenv("UZI_EVIDENCE_LABEL"), phase, name, len(totals), timeouts, warmTimeouts, ms(med), ms(p95), ms(mx), ms(ma), ms(mh), ms(mc), ms(ml), ms(msup))
}

// ---- comparison-only evidence lines (see the header) ----

func evMD5(s string) string {
	sum := md5.Sum([]byte(s)) //nolint:gosec // G501/G401: md5 is a content fingerprint for evidence comparison, not a security primitive
	return hex.EncodeToString(sum[:])
}

// evShapeNodes appends the pre-order node list of an EXPLAIN plan tree, one entry per node:
// <depth>:<Node Type>[,join=..][,rel=..][,idx=..][,strat=..][,parent=..].
func evShapeNodes(n map[string]any, depth int, out *[]string) {
	s := fmt.Sprintf("%d:%s", depth, evStr(n, "Node Type"))
	for _, f := range [...]struct{ key, label string }{
		{"Join Type", "join"}, {"Relation Name", "rel"}, {"Index Name", "idx"},
		{"Strategy", "strat"}, {"Parent Relationship", "parent"},
	} {
		if v := evStr(n, f.key); v != "" {
			s += "," + f.label + "=" + v
		}
	}
	*out = append(*out, s)
	for _, k := range evKids(n) {
		evShapeNodes(k, depth+1, out)
	}
}

// logShapeInventory logs the required PLAN-SHAPE keys of a workload list: every statement in both
// plan modes (measure EXPLAINs both whatever its modes argument says).
func (h *evHarness) logShapeInventory(group string, ws []evWorkload) {
	for _, w := range ws {
		for _, st := range w.stmts {
			for _, mode := range []string{"custom", "generic"} {
				h.logf("PLAN-SHAPE-INVENTORY group=%s key=%s/%s/%s", group, w.name, st.name, mode)
			}
		}
	}
}

// logEvidenceEnv logs the run's identity: the knobs the comparator reads (it joins two logs only
// when these agree), the statistics-reference identity and the export tree the run came from.
// Appended fields follow the earlier ones, so a parser of the older line still works.
func (h *evHarness) logEvidenceEnv() {
	e := os.Getenv
	var sv string
	h.scalar(`SELECT current_setting('server_version')`, &sv)
	refPath, refSHA := "", "none"
	if h.statsRef != nil {
		refPath, refSHA = strings.ReplaceAll(e("UZI_EVIDENCE_STATS_REF"), " ", "_"), h.statsRefSHA256
	}
	h.logf("EVIDENCE-ENV ONLY=%s REL_INDEX=%s RUNS=%d RESEED=%s KEEP=%s SPEND=%s SUPPORTING=%s MODES=%s STATS_REF=%s STATS_REF_SHA256=%s STATS_ONLY=%s server_version=%s",
		e("UZI_EVIDENCE_ONLY"), e("UZI_EVIDENCE_REL_INDEX"), h.runs, e("UZI_EVIDENCE_RESEED"),
		e("UZI_EVIDENCE_KEEP"), e("UZI_EVIDENCE_SPEND"), e("UZI_EVIDENCE_SUPPORTING"), strings.Join(h.modes, ","),
		refPath, refSHA, e("UZI_EVIDENCE_STATS_ONLY"), strings.ReplaceAll(sv, " ", "_"))
	if h.tree != nil {
		h.logf("%s", evTreeLine(h.tree))
	} else {
		h.logf("EVIDENCE-TREE unavailable")
	}
}

func (h *evHarness) logPlannerSettings() {
	var s string
	h.scalar(`SELECT coalesce(string_agg(name||'='||setting, ';' ORDER BY name), '') FROM pg_settings
	 WHERE category LIKE 'Query Tuning%' OR name IN ('jit','work_mem','shared_buffers')`, &s)
	h.logf("PLANNER-SETTINGS %s", s)
}

// evFingerprintTables are the tables the input fingerprints and the PLANNER-STATS diagnostics
// cover. The statistics pin and its records cover evCoveredTables: these eight plus
// forge_connections and run_usage.
var evFingerprintTables = []string{"runs", "users", "repos", "cross_checks", "run_reviews", "judge_skips",
	"recovery_custody_holds", "recovery_captures"}

// evRecoveryStateTables carry a `state` column (migration 00223_recovery_archive.sql).
var evRecoveryStateTables = map[string]bool{"recovery_custody_holds": true, "recovery_captures": true}

// evQuery runs one single-row query on the pinned connection and returns the error instead of
// failing the test: the fingerprint and stats lines are evidence, so one unreadable column logs
// itself rather than aborting the measurement.
func (h *evHarness) evQuery(sql string, dst ...any) error {
	return h.conn.QueryRow(h.ctx, sql, pgx.QueryExecModeSimpleProtocol).Scan(dst...)
}

func (h *evHarness) tableExists(table string) bool {
	var ok bool
	h.scalar(fmt.Sprintf(`SELECT to_regclass(%s) IS NOT NULL`, evQuoteLit(table)), &ok)
	return ok
}

func evQuoteLit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// inputFingerprint logs the stable inputs of the measured statements: exact row counts, effective
// index definitions, runs grouped by kind/status/fail_origin, the recovery tables by state and the
// value distribution of every non-uuid, non-timestamp, non-date, non-json, non-bytea column.
// Generated UUIDs and wall-clock timestamps are excluded.
func (h *evHarness) inputFingerprint(label string) {
	h.t.Helper()
	start := time.Now()
	defer func() { h.logf("INPUT-FINGERPRINT %s took %s", label, time.Since(start).Round(time.Millisecond)) }()
	for _, t := range evFingerprintTables {
		if !h.tableExists(t) {
			h.logf("INPUT-FINGERPRINT %s rows %s=absent", label, t)
			continue
		}
		var n int64
		h.scalar("SELECT count(*) FROM "+pgx.Identifier{t}.Sanitize(), &n)
		h.logf("INPUT-FINGERPRINT %s rows %s=%d", label, t, n)
	}
	h.indexDefs("INPUT-FINGERPRINT " + label + " indexes")
	if h.tableExists("runs") {
		var raw, sum string
		var groups int64
		h.scalar(`SELECT coalesce(string_agg(kind || '|' || status || '|' || coalesce(fail_origin, '<null>') || '|' || c, ';' ORDER BY kind, status, fail_origin), ''),
		 coalesce(md5(string_agg(kind || '|' || status || '|' || coalesce(fail_origin, '<null>') || '|' || c, ';' ORDER BY kind, status, fail_origin)), 'none'),
		 count(*)
		 FROM (SELECT kind::text AS kind, status::text AS status, fail_origin::text AS fail_origin, count(*) AS c FROM runs GROUP BY 1, 2, 3) g`, &raw, &sum, &groups)
		h.logf("INPUT-FINGERPRINT %s runs-by-kind-status-origin %s n=%d", label, sum, groups)
		h.logf("INPUT-FINGERPRINT %s runs-by-kind-status-origin-rows %s", label, raw)
	}
	for _, t := range evFingerprintTables {
		if !evRecoveryStateTables[t] {
			continue
		}
		if !h.tableExists(t) {
			h.logf("INPUT-FINGERPRINT %s by-state %s.state=absent", label, t)
			continue
		}
		var s string
		h.scalar(fmt.Sprintf(`SELECT coalesce(string_agg(state || '=' || c, ';' ORDER BY state), '') FROM (SELECT state::text AS state, count(*) AS c FROM %s GROUP BY 1) g`,
			pgx.Identifier{t}.Sanitize()), &s)
		h.logf("INPUT-FINGERPRINT %s by-state %s.state=%s", label, t, s)
	}
	for _, t := range evFingerprintTables {
		if !h.tableExists(t) {
			continue
		}
		for _, col := range h.distColumns(t) {
			var sum string
			var distinct int64
			err := h.evQuery(fmt.Sprintf(`SELECT coalesce(md5(string_agg(coalesce(v::text, '<null>') || '#' || c::text, ',' ORDER BY v::text NULLS FIRST, c)), 'empty'), count(*)
			 FROM (SELECT v, count(*) AS c FROM (SELECT %s AS v FROM %s) x GROUP BY v) y`,
				pgx.Identifier{col}.Sanitize(), pgx.Identifier{t}.Sanitize()), &sum, &distinct)
			if err != nil {
				h.logf("INPUT-FINGERPRINT %s dist %s.%s=error distinct=0 err=%v", label, t, col, err)
				continue
			}
			h.logf("INPUT-FINGERPRINT %s dist %s.%s=%s distinct=%d", label, t, col, sum, distinct)
		}
	}
}

// indexDefs logs, per covered table, an md5 of its ordered index definitions with validity under
// the given line prefix.
func (h *evHarness) indexDefs(prefix string) {
	h.t.Helper()
	for _, t := range evFingerprintTables {
		if !h.tableExists(t) {
			h.logf("%s %s=absent", prefix, t)
			continue
		}
		var sum string
		h.scalar(fmt.Sprintf(`SELECT coalesce(md5(string_agg(i.indexdef || ' valid=' || x.indisvalid, E'\n' ORDER BY i.indexname)), 'none')
		 FROM pg_indexes i JOIN pg_index x ON x.indexrelid = (quote_ident(i.schemaname) || '.' || quote_ident(i.indexname))::regclass
		 WHERE i.schemaname = current_schema() AND i.tablename = %s`, evQuoteLit(t)), &sum)
		h.logf("%s %s=%s", prefix, t, sum)
	}
}

// distColumns lists the columns of a table whose values are stable inputs (not uuid, timestamp,
// date, json or bytea), in ordinal order.
func (h *evHarness) distColumns(table string) []string {
	rows, err := h.conn.Query(h.ctx, `SELECT column_name::text FROM information_schema.columns
	 WHERE table_schema = current_schema() AND table_name = $1
	   AND data_type NOT IN ('uuid', 'timestamp with time zone', 'timestamp without time zone', 'date', 'json', 'jsonb', 'bytea')
	 ORDER BY ordinal_position`, table)
	if err != nil {
		h.t.Fatalf("list columns of %s: %v", table, err)
	}
	cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		h.t.Fatalf("list columns of %s: %v", table, err)
	}
	return cols
}

// plannerStats logs, per table of evFingerprintTables, the planner inputs after a pin: reltuples,
// relpages, the analyze timestamps, the pg_stats row count and an md5 of the ordered pg_stats rows;
// for runs also one line per column of interest. Diagnostic only and kept in its earlier format:
// the STATS-RECORD lines carry the compared planner inputs (with a stricter digest of every
// pg_stats column), and a log without them (an earlier run) was never an equality proof.
func (h *evHarness) plannerStats(phase string) {
	h.t.Helper()
	for _, t := range evFingerprintTables {
		if !h.tableExists(t) {
			h.logf("PLANNER-STATS %s %s absent", phase, t)
			continue
		}
		lit := evQuoteLit(t)
		var tuples float64
		var pages, statRows int64
		var la, laa, statMD5 string
		if err := h.evQuery(fmt.Sprintf(`SELECT c.reltuples::float8, c.relpages::bigint,
		   coalesce((SELECT last_analyze::text FROM pg_stat_user_tables WHERE relid = c.oid), 'n/a'),
		   coalesce((SELECT last_autoanalyze::text FROM pg_stat_user_tables WHERE relid = c.oid), 'n/a'),
		   (SELECT count(*) FROM pg_stats s WHERE s.schemaname = current_schema() AND s.tablename = %[1]s),
		   (SELECT coalesce(md5(string_agg(format('%%s|%%s|%%s|%%s|%%s|%%s|%%s|%%s', attname, inherited, null_frac, n_distinct, correlation, most_common_vals::text, most_common_freqs::text, histogram_bounds::text), E'\n' ORDER BY attname, inherited)), 'none')
		    FROM pg_stats s WHERE s.schemaname = current_schema() AND s.tablename = %[1]s)
		 FROM pg_class c WHERE c.oid = to_regclass(%[1]s)`, lit), &tuples, &pages, &la, &laa, &statRows, &statMD5); err != nil {
			h.logf("PLANNER-STATS %s %s error err=%v", phase, t, err)
			continue
		}
		h.logf("PLANNER-STATS %s %s reltuples=%.0f relpages=%d last_analyze=%s last_autoanalyze=%s pg_stats_rows=%d pg_stats_md5=%s",
			phase, t, tuples, pages, la, laa, statRows, statMD5)
	}
	if !h.tableExists("runs") {
		return
	}
	for _, col := range []string{"kind", "status", "user_id", "repo_id", "created_at", "finished_at", "status_since", "fail_origin"} {
		var line string
		err := h.evQuery(fmt.Sprintf(`SELECT format('null_frac=%%s n_distinct=%%s correlation=%%s mcv_md5=%%s mcf_md5=%%s hist_md5=%%s',
		   null_frac, n_distinct, correlation, coalesce(md5(most_common_vals::text), '<null>'),
		   coalesce(md5(most_common_freqs::text), '<null>'), coalesce(md5(histogram_bounds::text), '<null>'))
		 FROM pg_stats WHERE schemaname = current_schema() AND tablename = 'runs' AND attname = %s AND NOT inherited`, evQuoteLit(col)), &line)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			h.logf("PLANNER-STATS %s runs.%s absent", phase, col)
		case err != nil:
			h.logf("PLANNER-STATS %s runs.%s error err=%v", phase, col, err)
		default:
			h.logf("PLANNER-STATS %s runs.%s %s", phase, col, line)
		}
	}
}

// reliabilityEvidence runs the Reliability phases: rel-base, sup-base, rel-idx and rel-final. Each
// phase is announced (beginPhase) before its body runs (the landable writes and the DROP INDEX IF
// EXISTS of rel-base precede its announcement) and starts with enterPhase
// (analytics_evidence_statscheck_livedb_test.go), which pins and proves the planner statistics
// before any EXPLAIN, timing or request of the phase runs; an attempt made while an announced
// phase has not passed its gate fails the run (evGate). It returns the first instrument failure;
// the caller fails the test with it.
func (h *evHarness) reliabilityEvidence() (err error) {
	h.t.Helper()
	defer func() {
		err = errors.Join(err, h.gate.err())
		h.gate.end()
	}()
	if err := h.prepareStatsInputs(); err != nil {
		return err
	}
	h.logEvidenceEnv()
	if err := h.validateStatsRef(); err != nil {
		return err
	}
	// Issue #4921: the writes below run on this connection alone, with sequential scans
	// unsynchronized and no parallel workers, so the new row versions land in one physical order.
	h.simple(`SET synchronize_seqscans = off`)
	h.simple(`SET max_parallel_workers_per_gather = 0`)
	if err := h.assertQuiescent("before the landable writes"); err != nil {
		return err
	}
	h.inputFingerprint("pre-landable")
	h.landableStep()
	// This instant follows the landable writes and their logging queries: a holder that began before
	// it may have overlapped the landable writes and fails the check at once (a holder that began
	// during the logging fails too, which errs only toward failing); the settle only excuses one that
	// began later.
	var landedAt string
	h.scalar(`SELECT clock_timestamp()::text`, &landedAt)
	if err := h.assertQuiescentSince("after the landable writes", landedAt); err != nil {
		return err
	}
	h.simple(`RESET synchronize_seqscans`)
	h.simple(`RESET max_parallel_workers_per_gather`)
	h.inputFingerprint("post-landable")
	h.jitOff = true
	h.simple(`SET jit = off`)
	h.logPlannerSettings()
	h.logf("Reliability phase runs with jit = off, as store.RunAnalyticsSnapshot does")
	h.simple("DROP INDEX IF EXISTS " + evTerminalIdxName)

	specs, latest := h.relSpecs()
	var ws []evWorkload
	for _, sp := range specs {
		for _, bd := range sp.breakdowns {
			ws = append(ws, h.relCohortWorkload(sp, bd))
		}
	}
	for _, ls := range latest {
		ws = append(ws, h.latestWorkloads(ls)...)
	}
	h.logShapeInventory("rel-base", ws)
	var idxWs []evWorkload
	for _, w := range ws {
		if w.idx {
			idxWs = append(idxWs, w)
		}
	}
	h.logShapeInventory("rel-idx", idxWs)
	ws = evOnly(ws)

	// The statements each phase body will run, for the dependency check and the plan-only probe.
	h.phaseStmts = map[string][]evStmt{}
	for _, w := range ws {
		h.phaseStmts["rel-base"] = append(h.phaseStmts["rel-base"], w.stmts...)
		if w.idx {
			h.phaseStmts["rel-idx"] = append(h.phaseStmts["rel-idx"], w.stmts...)
		}
	}
	for _, sp := range specs {
		for _, bd := range sp.breakdowns {
			if !evNameSelected("rel-" + sp.name + "-" + bd) {
				continue
			}
			st := h.evRequestStmts(sp, bd)
			h.phaseStmts["rel-base"] = append(h.phaseStmts["rel-base"], st...)
			if sp.idx {
				h.phaseStmts["rel-idx"] = append(h.phaseStmts["rel-idx"], st...)
			}
		}
	}

	h.beginPhase("rel-base")
	if err := h.enterPhase("rel-base"); err != nil {
		return err
	}
	h.indexDefs("INDEX-FINGERPRINT rel-base")
	h.plannerStats("rel-base")
	var idxList string
	h.scalar(`SELECT string_agg(indexname || '=' || pg_relation_size(indexname::regclass), ' ' ORDER BY indexname) FROM pg_indexes WHERE tablename = 'runs'`, &idxList)
	h.logf("runs indexes (bytes): %s", idxList)
	h.logDisk("reliability baseline")

	if !h.statsOnly {
		h.logf("\n######## RELIABILITY BASELINE (no %s) ########", evTerminalIdxName)
		h.shapeGroup = "rel-base"
		for _, w := range ws {
			h.measure("rel-base", w, h.modes, true)
		}
		h.shapeGroup = ""
		h.logf("\n######## RELIABILITY REQUEST-LEVEL (baseline) ########")
		for _, sp := range specs {
			for _, bd := range sp.breakdowns {
				h.timeRequests("rel-base", sp, bd)
			}
		}
	}
	if evSupportingOn() {
		// The statement-level supporting additions (the population scans, the sup- workloads and
		// the supporting-only request shapes) run here, so no candidate work precedes the
		// statement-level baseline above (review NB-1). The request-level rows above already
		// include the supporting step by design (relRequestOnce times it after the latest
		// read), so their per-step medians are not base-equivalent: later iterations follow a
		// supporting read. The planner statistics are the same as the baseline's: the phase
		// entry re-records them without a new pin and fails on any difference.
		h.beginPhase("sup-base")
		supAll := h.supportingWorkloads()
		h.logShapeInventory("sup-base", supAll)
		sws := evOnly(supAll)
		for _, w := range sws {
			h.phaseStmts["sup-base"] = append(h.phaseStmts["sup-base"], w.stmts...)
		}
		for _, sp := range h.supportingSpecs() {
			if evNameSelected("rel-" + sp.name + "-only") {
				h.phaseStmts["sup-base"] = append(h.phaseStmts["sup-base"], h.evRequestStmts(sp, "only")...)
			}
		}
		if err := h.enterPhase("sup-base"); err != nil {
			return err
		}
		if !h.statsOnly {
			h.logSupportingSettings("rel-base")
			prevOnPlan := h.onPlan
			h.onPlan = func(w evWorkload, mode string, st evStmt, p *evPlan) {
				if prevOnPlan != nil {
					prevOnPlan(w, mode, st, p)
				}
				h.logSupportingPlan(w, mode, st, p)
			}
			prevOnTiming := h.onTiming
			h.onTiming = func(phase string, w evWorkload, mode string, tm evTiming) {
				if prevOnTiming != nil {
					prevOnTiming(phase, w, mode, tm)
				}
				if note := evSupportingInformational(w.name, mode); note != "" {
					h.logf("SUPPORTING-RESULT-NOTE %s %s mode=%s INFORMATIONAL: %s", phase, w.name, mode, note)
				}
			}
			h.logf("\n######## SUPPORTING BASELINE (statement level) ########")
			h.shapeGroup = "sup-base"
			for _, w := range sws {
				h.measure("rel-base", w, h.modes, true)
			}
			h.shapeGroup = ""
			h.onPlan, h.onTiming = prevOnPlan, prevOnTiming
			h.logf("\n######## SUPPORTING-ONLY REQUEST-LEVEL (kind=supporting: authorize, ComputeBounds, supporting statement) ########")
			for _, sp := range h.supportingSpecs() {
				h.timeRequests("rel-base", sp, "only")
			}
		}
	}
	if os.Getenv("UZI_EVIDENCE_REL_INDEX") == "0" {
		return nil
	}

	h.logf("\n######## CANDIDATE: %s ########", evTerminalIdxDDL)
	h.beginPhase("rel-idx")
	// The index build is a write the statistics depend on: nothing but this connection may be writing.
	if err := h.assertQuietIfRequired("before the rel-idx index build"); err != nil {
		return err
	}
	start := time.Now()
	h.simple(evTerminalIdxDDL)
	// The time is taken before the phase entry: the entry's pin (ANALYZE of every covered table) and
	// its checks are not the index build.
	took := time.Since(start)
	if err := h.enterPhase("rel-idx"); err != nil {
		return err
	}
	var size int64
	h.scalar(fmt.Sprintf("SELECT pg_relation_size('%s')", evTerminalIdxName), &size)
	h.logf("CREATE INDEX took %s (the phase entry's pin is not included); index size %d bytes", took.Round(time.Millisecond), size)
	h.indexDefs("INDEX-FINGERPRINT rel-idx")
	h.plannerStats("rel-idx")
	h.logDisk("with " + evTerminalIdxName)
	if !h.statsOnly {
		h.shapeGroup = "rel-idx"
		for _, w := range ws {
			if w.idx {
				h.measure("rel-idx", w, h.modes, true, evTerminalIdxName)
			}
		}
		h.shapeGroup = ""
		h.logf("\n######## RELIABILITY REQUEST-LEVEL (with %s) ########", evTerminalIdxName)
		for _, sp := range specs {
			if !sp.idx {
				continue
			}
			for _, bd := range sp.breakdowns {
				h.timeRequests("rel-idx", sp, bd)
			}
		}
	}
	h.beginPhase("rel-final")
	if err := h.assertQuietIfRequired("before the rel-final index drop"); err != nil {
		return err
	}
	h.simple("DROP INDEX " + evTerminalIdxName)
	return h.enterPhase("rel-final")
}

// ---- Issue #4898: Reliability supporting_failures evidence ----
//
// The supporting-failures statements run after the latest-failure read on the request's snapshot
// whenever the kind filter selects a supporting kind (the default filter, kind=supporting and the
// single supporting kinds do). The harness measures them three ways: as a step of every Reliability
// request shape (evReqStep.supporting), as the production kind=supporting request shape (authorize,
// ComputeBounds with no earliest run, only the supporting statement), and as statement-level
// workloads in custom and generic plan modes whose EXPLAIN (ANALYZE, BUFFERS) plans log the
// `latest` CTE's sort method, memory and spill (logSupportingPlan). The retained seed must carry
// cross_check runs (TestAnalyticsCrossCheckSeedEvidenceLiveDB adds them): the seed itself has none,
// and the repo-filtered shapes need a repo that does.
//
//	UZI_EVIDENCE_SUPPORTING=0   leave the supporting step, request shape and workloads out (default on)

// evSupportingKinds is the kind list the handler passes, in the handler's fixed order.
var evSupportingKinds = []string{runkind.CrossCheck, runkind.Judge, runkind.Chat, runkind.EvalTrial, runkind.EvalGrade, runkind.EvalHoldout}

func evSupportingOn() bool { return os.Getenv("UZI_EVIDENCE_SUPPORTING") != "0" }

// evSupportingFrom is the statement's lower bound as the handler passes it: NULL for window=all,
// the calendar's From otherwise.
func evSupportingFrom(window analytics.Window, b analytics.Bounds) pgtype.Timestamptz {
	if window == analytics.WindowAll {
		return pgtype.Timestamptz{}
	}
	return spendTS(b.From)
}

func evSupportingOwnerParams(owner, repo uuid.UUID, window analytics.Window, b analytics.Bounds) store.AnalyticsOwnerSupportingFailuresParams {
	return store.AnalyticsOwnerSupportingFailuresParams{
		Kinds: evSupportingKinds, UserID: owner, RepoID: evRepoArg(repo), WindowFrom: evSupportingFrom(window, b), Now: spendTS(b.Now),
	}
}

func evSupportingAllParams(repo uuid.UUID, window analytics.Window, b analytics.Bounds) store.AnalyticsAllSupportingFailuresParams {
	return store.AnalyticsAllSupportingFailuresParams{
		Kinds: evSupportingKinds, RepoID: evRepoArg(repo), WindowFrom: evSupportingFrom(window, b), Now: spendTS(b.Now),
	}
}

// evSupportingRead runs the owner or all-scope supporting statement for the spec on q and checks
// that it returned one row per kind (the handler's mapping refuses anything else).
func evSupportingRead(ctx context.Context, q *store.Queries, spec evRelSpec, b analytics.Bounds) error {
	var n int
	if spec.owner != uuid.Nil {
		rows, err := q.AnalyticsOwnerSupportingFailures(ctx, evSupportingOwnerParams(spec.owner, spec.repo, spec.window, b))
		if err != nil {
			return err
		}
		n = len(rows)
	} else {
		rows, err := q.AnalyticsAllSupportingFailures(ctx, evSupportingAllParams(spec.repo, spec.window, b))
		if err != nil {
			return err
		}
		n = len(rows)
	}
	if n != len(evSupportingKinds) {
		return fmt.Errorf("supporting failures returned %d rows for %d kinds", n, len(evSupportingKinds))
	}
	return nil
}

// evStrings runs a one-column query on the pinned connection and returns the column.
func (h *evHarness) evStrings(sql string) ([]string, error) {
	rows, err := h.conn.Query(h.ctx, sql, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// evRequestStmts lists, with their arguments, the statements one production request of the shape
// runs: the operations of evRequestOps, the list relRequestOnce times, each run on an evQueryCapture
// whose Query and QueryRow record the arguments instead of running the statement, and rendered as
// EXECUTE literals. The SQL texts are the generated ones (the exports of
// analytics_evidence_export_test.go and analytics_reliability_export_test.go) and the parameters
// come from the builders the request itself uses, so the plan-only probe plans what the request
// would run. The history start is read once from the harness pool, so the later statements get the
// bounds the request would compute.
func (h *evHarness) evRequestStmts(spec evRelSpec, breakdown string) []evStmt {
	h.t.Helper()
	st := &evReqState{given: true}
	if !spec.supportingOnly {
		earliest, err := evRelHistory(h.ctx, h.q, spec)
		if err != nil {
			h.t.Fatalf("history start: %v", err)
		}
		st.earliest = earliest
	}
	var out []evStmt
	for _, op := range h.evRequestOps(spec, breakdown) {
		if op.prep != nil {
			if err := op.prep(st); err != nil {
				h.t.Fatalf("ComputeBounds: %v", err)
			}
		}
		c := &evQueryCapture{}
		// The capture refuses to run a :many query and answers a :one query with a zero row whose
		// Scan returns nil, so the error run returns is the capture's, not a failure; only the
		// arguments it recorded matter.
		_ = op.run(h.ctx, store.New(c), st)
		lits := make([]string, len(c.args))
		for i, a := range c.args {
			lits[i] = sqlLiteral(h.t, a)
		}
		out = append(out, evStmt{name: op.name, sql: op.sql, args: strings.Join(lits, ", ")})
	}
	return out
}

// evQueryCapture records the arguments of the last Query or QueryRow, so the argument order of a
// generated :many method can be rendered as EXECUTE literals (capturingDBTX records QueryRow only).
type evQueryCapture struct{ capturingDBTX }

func (c *evQueryCapture) Query(_ context.Context, _ string, args ...interface{}) (pgx.Rows, error) {
	c.args = args
	return nil, errors.New("evQueryCapture: arguments captured, query not run")
}

// crossCheckRepo returns the repo with the most cross_check runs for owner (uuid.Nil: all users),
// ties broken by path_with_namespace so the pick is a function of the data, not of ids.
func (h *evHarness) crossCheckRepo(owner uuid.UUID) uuid.UUID {
	h.t.Helper()
	where := ""
	if owner != uuid.Nil {
		where = " AND r.user_id = '" + owner.String() + "'"
	}
	var total int64
	h.scalar(`SELECT count(*) FROM runs r WHERE r.kind = 'cross_check'`+where, &total)
	if total == 0 {
		h.t.Fatalf("the retained seed carries no cross_check runs (owner=%s); run TestAnalyticsCrossCheckSeedEvidenceLiveDB first, or set UZI_EVIDENCE_SUPPORTING=0", owner)
	}
	var id uuid.UUID
	var path string
	var n int64
	h.scalar(`SELECT r.repo_id, p.path_with_namespace, count(*) FROM runs r JOIN repos p ON p.id = r.repo_id WHERE r.kind = 'cross_check'`+where+
		` GROUP BY r.repo_id, p.path_with_namespace ORDER BY count(*) DESC, p.path_with_namespace LIMIT 1`, &id, &path, &n)
	h.logf("cross_check repo (owner=%s): %s (%s) with %d cross_check runs", owner, id, path, n)
	return id
}

// logSupportingPopulation logs the supporting populations the statements read.
func (h *evHarness) logSupportingPopulation() {
	h.t.Helper()
	h.logf("\n######## SUPPORTING POPULATIONS ########")
	for _, q := range []string{
		`SELECT 'runs by supporting kind', string_agg(kind || '=' || c, ' ' ORDER BY kind) FROM (SELECT kind, count(*) c FROM runs WHERE kind = ANY(` + evSQLTextArray(evSupportingKinds) + `) GROUP BY 1) x`,
		`SELECT 'cross_check by status', string_agg(status || '=' || c, ' ' ORDER BY status) FROM (SELECT status, count(*) c FROM runs WHERE kind = 'cross_check' GROUP BY 1) x`,
		`SELECT 'cross_check failed by origin', string_agg(coalesce(fail_origin, 'NULL') || '=' || c, ' ' ORDER BY fail_origin) FROM (SELECT fail_origin, count(*) c FROM runs WHERE kind = 'cross_check' AND status = 'failed' GROUP BY 1) x`,
		`SELECT 'cross_check repos / owners', (SELECT count(DISTINCT repo_id) FROM runs WHERE kind = 'cross_check') || ' / ' || (SELECT count(DISTINCT user_id) FROM runs WHERE kind = 'cross_check')`,
		`SELECT 'cross_check runs of the top owner', count(*) FROM runs WHERE kind = 'cross_check' AND user_id = '` + h.topOwner.String() + `'`,
	} {
		h.logf("%s", h.shape(q))
	}
}

// supportingWorkloads returns the statement-level workloads: owner and all-users, window 30d and
// all, each unfiltered and filtered to a repo that has cross_check runs.
func (h *evHarness) supportingWorkloads() []evWorkload {
	h.t.Helper()
	h.logSupportingPopulation()
	ownRepo, allRepo := h.crossCheckRepo(h.topOwner), h.crossCheckRepo(uuid.Nil)
	var ws []evWorkload
	for _, c := range []struct {
		name   string
		owner  uuid.UUID
		window analytics.Window
		repo   uuid.UUID
	}{
		{"sup-owner-30d", h.topOwner, analytics.Window30d, uuid.Nil},
		{"sup-owner-window-all", h.topOwner, analytics.WindowAll, uuid.Nil},
		{"sup-admin-all-30d", uuid.Nil, analytics.Window30d, uuid.Nil},
		{"sup-admin-all-window-all", uuid.Nil, analytics.WindowAll, uuid.Nil},
		{"sup-owner-30d-repo", h.topOwner, analytics.Window30d, ownRepo},
		{"sup-owner-window-all-repo", h.topOwner, analytics.WindowAll, ownRepo},
		{"sup-admin-all-30d-repo", uuid.Nil, analytics.Window30d, allRepo},
		{"sup-admin-all-window-all-repo", uuid.Nil, analytics.WindowAll, allRepo},
	} {
		ws = append(ws, h.supportingWorkload(c.name, c.owner, c.window, c.repo))
	}
	return ws
}

func (h *evHarness) supportingWorkload(name string, owner uuid.UUID, window analytics.Window, repo uuid.UUID) evWorkload {
	h.t.Helper()
	// The supporting-only production path computes its bounds with no earliest run.
	b, err := analytics.ComputeBounds(h.now, time.UTC, window, nil)
	if err != nil {
		h.t.Fatalf("ComputeBounds: %v", err)
	}
	capture := &evQueryCapture{}
	cq := store.New(capture)
	w := evWorkload{name: name, jitOff: true}
	var rows []store.AnalyticsOwnerSupportingFailuresRow
	if owner != uuid.Nil {
		p := evSupportingOwnerParams(owner, repo, window, b)
		_, _ = cq.AnalyticsOwnerSupportingFailures(h.ctx, p)
		w.stmts = []evStmt{{name: "AnalyticsOwnerSupportingFailures", sql: store.AnalyticsOwnerSupportingFailuresSQL}}
		w.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsOwnerSupportingFailures(ctx, p)
			return err
		}
		rows, err = h.q.AnalyticsOwnerSupportingFailures(h.ctx, p)
	} else {
		p := evSupportingAllParams(repo, window, b)
		_, _ = cq.AnalyticsAllSupportingFailures(h.ctx, p)
		w.stmts = []evStmt{{name: "AnalyticsAllSupportingFailures", sql: store.AnalyticsAllSupportingFailuresSQL}}
		w.run = func(ctx context.Context, q *store.Queries) error {
			_, err := q.AnalyticsAllSupportingFailures(ctx, p)
			return err
		}
		var allRows []store.AnalyticsAllSupportingFailuresRow
		allRows, err = h.q.AnalyticsAllSupportingFailures(h.ctx, p)
		for _, r := range allRows {
			rows = append(rows, store.AnalyticsOwnerSupportingFailuresRow(r))
		}
	}
	if err != nil {
		h.t.Fatalf("%s: %v", name, err)
	}
	if len(rows) != len(evSupportingKinds) {
		h.t.Fatalf("%s: %d rows for %d kinds", name, len(rows), len(evSupportingKinds))
	}
	lits := make([]string, len(capture.args))
	for i, a := range capture.args {
		lits[i] = sqlLiteral(h.t, a)
	}
	w.stmts[0].args = strings.Join(lits, ", ")
	h.logf("WORKLOAD %s: owner=%s window=%s from=%s now=%s repo=%s", name, owner, window, evSupportingFrom(window, b).Time.Format(time.RFC3339), b.Now.Format(time.RFC3339), repo)
	for _, r := range rows {
		h.logf("  SUPPORTING-RESULT %s kind=%s finished=%d failed=%d found=%v failed_at=%s origin=%s", name, r.Kind, r.Finished, r.Failed, r.Found, r.FailedAt.Time.UTC().Format(time.RFC3339), r.Origin)
	}
	return w
}

// supportingSpecs are the production kind=supporting request shapes: owner and all-users, window
// 30d and all. The admin all-users window=all shape is stored-only for unfiltered requests and a
// kind filter refuses it in production, so it is NOT a production route: it is measured (and tagged
// -informational in its REQUEST line) only for the statement's cost in that scope.
func (h *evHarness) supportingSpecs() []evRelSpec {
	return []evRelSpec{
		{name: "supporting-owner-30d", owner: h.topOwner, window: analytics.Window30d, supportingOnly: true},
		{name: "supporting-owner-all", owner: h.topOwner, window: analytics.WindowAll, supportingOnly: true},
		{name: "supporting-admin-all-30d", window: analytics.Window30d, supportingOnly: true},
		{name: "supporting-admin-all-all-informational", window: analytics.WindowAll, supportingOnly: true},
	}
}

// evPlanScope walks an EXPLAIN plan and appends one line per node of interest inside the named CTE
// (sorts and incremental sorts with their method and memory or disk use, unique nodes, scans).
func evPlanScope(n map[string]any, cte string, inScope bool, out *[]string) {
	if sn := evStr(n, "Subplan Name"); strings.HasPrefix(sn, "CTE ") {
		inScope = sn == "CTE "+cte
	}
	nodeType := evStr(n, "Node Type")
	if inScope {
		switch nodeType {
		case "Sort":
			*out = append(*out, fmt.Sprintf("Sort method=%s space_type=%s space_kB=%.0f key=%v rows=%.0f loops=%.0f temp_read_blocks=%.0f temp_written_blocks=%.0f",
				evStr(n, "Sort Method"), evStr(n, "Sort Space Type"), evNum(n, "Sort Space Used"), n["Sort Key"],
				evNum(n, "Actual Rows"), evNum(n, "Actual Loops"), evNum(n, "Temp Read Blocks"), evNum(n, "Temp Written Blocks")))
			// Per-worker sort stats: a parallel sort's leader line says nothing about a worker's spill.
			ws, _ := n["Workers"].([]any)
			for _, raw := range ws {
				if wk, ok := raw.(map[string]any); ok {
					*out = append(*out, fmt.Sprintf("  worker=%.0f Sort method=%s space_type=%s space_kB=%.0f",
						evNum(wk, "Worker Number"), evStr(wk, "Sort Method"), evStr(wk, "Sort Space Type"), evNum(wk, "Sort Space Used")))
				}
			}
		case "Gather", "Gather Merge":
			*out = append(*out, fmt.Sprintf("%s workers_planned=%.0f workers_launched=%.0f rows=%.0f loops=%.0f",
				nodeType, evNum(n, "Workers Planned"), evNum(n, "Workers Launched"), evNum(n, "Actual Rows"), evNum(n, "Actual Loops")))
		case "Incremental Sort":
			*out = append(*out, fmt.Sprintf("Incremental Sort key=%v presorted=%v rows=%.0f loops=%.0f full_sort_groups=%v pre_sorted_groups=%v temp_written_blocks=%.0f",
				n["Sort Key"], n["Presorted Key"], evNum(n, "Actual Rows"), evNum(n, "Actual Loops"), n["Full-sort Groups"], n["Pre-sorted Groups"], evNum(n, "Temp Written Blocks")))
		case "Unique", "WindowAgg":
			*out = append(*out, fmt.Sprintf("%s rows=%.0f loops=%.0f", nodeType, evNum(n, "Actual Rows"), evNum(n, "Actual Loops")))
		case "Aggregate": // EXPLAIN JSON reports every aggregate as Aggregate with a Strategy
			// A hashed aggregate over its memory budget spills in batches: HashAgg Batches > 1 and a
			// non-zero Disk Usage are the signature (both absent on a plain or sorted aggregate).
			*out = append(*out, fmt.Sprintf("%s strategy=%s rows=%.0f loops=%.0f hashagg_batches=%.0f planned_partitions=%.0f peak_memory_kB=%.0f disk_usage_kB=%.0f",
				nodeType, evStr(n, "Strategy"), evNum(n, "Actual Rows"), evNum(n, "Actual Loops"),
				evNum(n, "HashAgg Batches"), evNum(n, "Planned Partitions"), evNum(n, "Peak Memory Usage"), evNum(n, "Disk Usage")))
		default:
			if evStr(n, "Relation Name") != "" || evStr(n, "Index Name") != "" {
				*out = append(*out, fmt.Sprintf("%s rows=%.0f loops=%.0f rows_removed_by_filter=%.0f rows_removed_by_index_recheck=%.0f exact_heap_blocks=%.0f lossy_heap_blocks=%.0f",
					evLabel(n), evNum(n, "Actual Rows"), evNum(n, "Actual Loops"),
					evNum(n, "Rows Removed by Filter"), evNum(n, "Rows Removed by Index Recheck"), evNum(n, "Exact Heap Blocks"), evNum(n, "Lossy Heap Blocks")))
			}
		}
	}
	for _, k := range evKids(n) {
		evPlanScope(k, cte, inScope, out)
	}
}

// evSupportingInformational returns a non-empty note when a sup- workload's result in the given plan
// mode is informational only: production builds the admin all-users window=all document under
// plan_cache_mode = force_custom_plan (api/internal/store/analytics_precomputed.go,
// AnalyticsPrecomputeSession.RunBuildObserved), so its generic-plan figures are not a production path.
// The repo-filtered all-users window=all shape is not a production request in either mode: the route
// refuses a filter on the all-users all-time view (msgAnalyticsAllTimeUnfilteredUTC).
func evSupportingInformational(name, mode string) string {
	if name == "sup-admin-all-window-all-repo" {
		return "not a production request: the all-users window=all view refuses a repo filter (msgAnalyticsAllTimeUnfilteredUTC)"
	}
	if name == "sup-admin-all-window-all" && mode == "generic" {
		return "generic plan is not a production path for the admin all-users window=all document (built under force_custom_plan, analytics_precomputed.go RunBuildObserved)"
	}
	return ""
}

// logSupportingSettings logs the memory settings the supporting plans' sort and hash spill
// behaviour depends on, as seen by the pinned EXPLAIN connection (called for the rel-base phase).
func (h *evHarness) logSupportingSettings(phase string) {
	h.t.Helper()
	var wm, hmm, mpw string
	h.scalar(`SELECT current_setting('work_mem'), coalesce(current_setting('hash_mem_multiplier', true), 'unset'), current_setting('max_parallel_workers_per_gather')`, &wm, &hmm, &mpw)
	h.logf("SUPPORTING-PLAN-SETTINGS phase=%s work_mem=%s hash_mem_multiplier=%s max_parallel_workers_per_gather=%s (the EXPLAIN connection)", phase, wm, hmm, mpw)
}

// logSupportingPlan logs, for every sup- workload EXPLAIN, the `latest` CTE's sort and scan nodes
// and the plan-wide spill counters (the harness's own EXPLAIN line logs the totals too).
func (h *evHarness) logSupportingPlan(w evWorkload, mode string, _ evStmt, p *evPlan) {
	if !strings.HasPrefix(w.name, "sup-") || p.root == nil {
		return
	}
	if note := evSupportingInformational(w.name, mode); note != "" {
		h.logf("SUPPORTING-PLAN %s mode=%s INFORMATIONAL: %s", w.name, mode, note)
	}
	for _, cte := range []string{"latest", "win"} {
		var lines []string
		evPlanScope(p.root, cte, false, &lines)
		h.logf("SUPPORTING-PLAN %s mode=%s cte=%s plan_temp_written_blocks=%d plan_temp_read_blocks=%d plan_disk_sorts=%d nodes=%d", w.name, mode, cte, p.tempW, p.tempR, p.sortDisk, len(lines))
		for _, l := range lines {
			h.logf("SUPPORTING-PLAN %s mode=%s cte=%s   %s", w.name, mode, cte, l)
		}
	}
}
