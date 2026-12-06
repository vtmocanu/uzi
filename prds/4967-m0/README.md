# Issue #4967 M1 prototype: provider headroom read designs

Status: non-normative prototype artifacts. Nothing here is wired to a gate, a build or a deploy. Part D1a is the
infrastructure, validated at small scale: the throwaway database, the real schema, the seed, the oracle statements,
the calendar and the self-compare harness. Part D1b adds the rollup tiers, the candidate statements and lever 1,
validated for correctness at scale 0.02 (see "Part D1b"). The 0.5-scale timings and exactness of the first statement shape
(m1, phases P0 to P4) are recorded in "Round 1" below; "Round 2" measures a second statement shape (v2: segment arrays as
parameters, one range read per pair and tier, aggregation inside the per-pair LATERAL) on the same data, and lists the review
fixes of the prototype tooling; "Round 3" measures a 30 minute tier, a restructured outer ranking and covering rollup indexes, and records the candidate left installed. The full exactness pass A at 0.5 scale on that exact candidate is recorded at the end of Round 3
("Pass A at 0.5 scale on the exact final shape"); the maintenance measurements (rule (b): the copy benchmark, the contended sub-runs, retention, the 0.5-scale maintenance work and exactness pass B) are in "Maintenance (b) and pass B" at the end.

## Purpose

Issue #4967 asks for the read design of the Capacity "provider headroom" history, the follow-up to
`prds/4894-capacity-provider-headroom-read.md`: the admin all-users 7d route measured a 7.7 s median at 0.1 scale
(Codex statement about 7.0 s); a full-scale miss of the 4 s bound is predicted, not measured
(`prds/4894-capacity-provider-headroom-read.md` Decision Log). This directory holds a
prototype that measures candidate designs (rollup tiers hourly, hourly plus quarter-hour, a 6 h plus hourly plus
quarter-hour stack, and "lever 1") against the four raw statements, which stay the oracle for correctness.

## What was built on

- Base SHA: 6029060da (the four statements are copied from `api/internal/store/analytics_capacity.sql.go` at that SHA).
- Image: postgres:18.7 (the image the store LiveDB runner uses). Data directory `/var/lib/postgresql/18/docker`,
  on one named docker volume mounted at `/var/lib/postgresql`. No bind mount, no tmpfs.
- Server settings, as flags of the container command: shared_buffers 128MB, max_parallel_workers_per_gather 2,
  work_mem 4MB (the route's), jit off, max_parallel_maintenance_workers 0.
- The container publishes its port on the loopback address with an ephemeral port, only so the repo's Go tests can
  reach it to apply the migrations. Everything else goes through `docker exec ... psql`.

## Files

| file | what |
| --- | --- |
| `proto.sh` | creates and tears down the owned stack (`dbs [db...]` creates further databases), disk check, peak sampler, psql passthrough |
| `seed.sql` | users, identities, metadata and samples in the #4894 harness shapes, plus a small supplementary fixture |
| `oracle.sql` | `PREPARE` of the four raw statements, copied verbatim |
| `bounds.sql` | the route calendar for a case (SQL replica of `ComputeBounds` for non-DST zones) |
| `compare.sql` | the per-case bidirectional EXCEPT ALL harness: 42 cases (14 calendars x 3 zones) x 4 clocks x both providers, row order included |
| `negctl.sql` | negative controls: three wrong candidates (reversed order, outside count 0, identity-only key) the harness must fail |
| `rollup.sql` | D1b: install/drop of a rollup tier set (tables, maintenance triggers, state, the pass, repair, `m0r.verify()`) |
| `templates.sql` | D1b: the segmenter `m0.segments`, its tiling check, and the statement templates shared by the candidates |
| `candidate.sql` | D1b: the four rewritten statements for the installed tier set, `m0.<tierset>_{owner,all}_{claude,codex}` |
| `lever1.sql` | D1b: `m0.lever1_{owner,all}_{claude,codex}` (Codex aggregation pushed inside the per-pair LATERAL) |
| `segtest.sql`, `trigger_path.sql`, `poison.sql`, `hammer.sql` | D1b: the segmenter tiling test, the trigger-path sanity, the poison fixtures, the concurrency smoke |
| `d1b_validate.sh` | D1b: one tier set (or `lever1`) end to end at scale 0.02, through `proto.sh` only |
| `m1_timing.sql`, `m1_time.sh`, `m1_check.sh`, `m1_explain.sh` | m1: statement text for the candidates (`m1.to_stmt`, `m1.prep`), the eight timing cases, the timing driver, the statement-equivalence check, EXPLAIN driver |
| `m1_lever2.sql`, `m1_maxrow.sql` | m1 P3 diagnostics: the typed Codex child table (lever 2) and the largest-row covering-index fixture |
| `m1_summarize.py`, `m1_report.py`, `m1_disk_table.py` | m1: median/max per case, the (c) verdict tables, the per-phase disk table (these produced the tables below); `m1_report.py` fails closed (an ERR row, a missing case-zone or a missing run raises and prints nothing) |
| `v2.sql` | round 2: the v2 statements (`m0.v2<set>_*` mode range, `m0.v2m<set>_*` mode ranges) and the segment-array helper `m2.seg_arrays` |
| `v2_validate.sh` | round 2: one tier set end to end at scale 0.02 in a small database (strict-mode negative control, pass, vacuum, compare A for both modes) |
| `m2_timing.sql`, `m2_run.sh`, `m2_tierset.sh` | round 2: statement text and arguments (`m2.to_stmt`, `m2.mk_args`), the cached-oracle equivalence check, the timing and EXPLAIN drivers, the per-tier-set phases. Follow-up: the cache carries a data fingerprint (`m2.data_fp`, `m2.oracle_fp`; the check refuses on a mismatch), `m2_run.sh calibrate` (order-capture calibration), a diskcheck inside every heavy `m2_run.sh` subcommand, `m2_run.sh time` exits non-zero on any ERR or missing run and quiesces first |
| `m2_tables.py` | round 2: the matrices, the per-set tables and the EXPLAIN summary below (its `explain` calls the one EXPLAIN parser, `m3_tables.py explain`; `m2_plan_summary.py` was a second parser and has been removed) |
| `m3_tierset.sh`, `m3_tables.py` | round 3: the phases of one tier set / candidate (`build`, `oracle`, `stats`, `cover`, `eq`, `time`, `explain`, `best`, `drop`), the projected / measured matrices, the full table and the EXPLAIN summary (rows, probes, buffers, heap fetches) |
| `r3_best_statements.sql` | round 3: the generated statement texts of the candidate left installed (v3q6HQ + xs + cov), as timed (trailing whitespace of six whitespace-only lines was trimmed afterwards, see its header) |
| `m4_passA.sh` | m1 follow-up: the full exactness pass A of the candidate AS INSTALLED (four clocks, one psql session each, behind a diskcheck, wrapped in the sampler) |
| `copybench/main.go`, `maint_run.sh`, `maint_funcs.sql`, `maint_fixture.sql`, `maint_report.sql`, `maint_locks.py` | maintenance part: the Go driver that runs the REAL copy and `DeleteExpired*` statements (pgxpool, 250 ms context; the retention session settings), the phase script (`build`, `setup`, `a-guard`, `a-bulk`, `s1-chunk`, `s1w`, `s2-cascade`, `b-ret`, `s3-prep`, `s3-run`, `c-*`), the benchmark schema `mb` (identities, plans, results, settlement of unknown outcomes), the fixture, the report tables and the lock-pair summary |
| `m5_passB.sh` | maintenance part: exactness pass B (one clock after the maintenance work, `-v relaxed=1`) |
| `round1_wrappers/run-*.sh`, `r2_cover.sql`, `m3_ranges.sql` | the ad-hoc drivers of round 1 (P0, P2, P3 incl. the lever-4 index drivers `run-p3a.sh` / `run-p3b.sh`, P4, pass A, verify), of the round-2 covering-index diagnostic and of the round-3 range-count query, committed unchanged from the scratch directory (see "How round 1 was driven") |

Round 3 also changed: `rollup.sql` (tier sets 6H30 and 6H30Q, `-v action=cover|uncover`), `v2.sql` (four tiers, `rank` oracle / keys / pair / pairk: candidates `v3k`, `v3p`, `v3q`), `m2_timing.sql` (four tiers),
`m2_run.sh load` (third argument: the outer ranking), `segtest.sql` (five tier sets), `v2_validate.sh` (`V2V_VARIANTS`, the two new tier sets).

## Reproduce

Run from the repository root. `TMPDIR` under the scratch directory keeps Go's temp files out of the system temp.

```sh
export TMPDIR="$PWD/.uzi/scratch/tmp"; mkdir -p "$TMPDIR"
P=prds/4967-m0/proto.sh

$P create                                   # volume, then container; records both in .uzi/scratch/4967-proto/resources.env
$P diskcheck post-create 0.5 0.1            # <phase> <docker_est_GiB> <scratch_est_GiB>; fails closed and tears down
                                            # (an unreadable free-space reading fails it too)
$P dbs                                      # databases proto (compared) and proto_poison (poison fixtures), each with the test marker
                                            # ($P dbs proto_small creates only that one, e.g. for v2_validate.sh and edits to the scripts)
$P migrate proto                            # the repo's real goose migrations, see Schema
$P migrate proto_poison

# seed (scale 0.02 here; 1 is the full seed of 5,394,240 rows per table). The sampler wraps the command.
# Disk estimate for the seed phase (docker side, GiB): about 1 at scale 0.02, 6 at scale 0.5, 12 at scale 1.
$P diskcheck seed 1 0.1
$P sample seed -- $P psql -d proto -v ON_ERROR_STOP=1 -v scale=0.02 -v now=2026-11-20T12:00:00Z -f - < prds/4967-m0/seed.sql

# oracle self-compare: 42 cases x 4 clocks x both providers = 336 comparisons; exits non-zero on any difference,
# error or failed fixture expectation. -v ON_ERROR_STOP=1 is REQUIRED (compare.sql refuses to run without it).
$P diskcheck oracle-self-compare 7.5 0.2     # every heavy step: a fresh diskcheck first (fails closed, tears down), then the sampler around it
(cd prds/4967-m0 && cat oracle.sql bounds.sql compare.sql) \
  | $P sample oracle-self-compare -- $P psql -d proto -v ON_ERROR_STOP=1 -v candidate=oracle -f -

$P teardown                                 # verified removal of the recorded container and volume
```

Every `psql` invocation in the scripts passes `-v ON_ERROR_STOP=1`; a script that reads one in a pipeline should too, so
a failing statement is a non-zero exit. The container gets `--shm-size 1g` (override with `PROTO_SHM_SIZE`), as
`e2e/run-store-it.sh` does, so parallel queries do not meet docker's 64 MB `/dev/shm`.

`proto.sh status` shows the record without secrets; `proto.sh dsn <db>` prints a loopback DSN (it contains the
throwaway password, which lives only in a 0600 file under the scratch directory).

### Schema

The prototype database has the real schema: all 573 migrations at the base SHA, applied by goose itself.
`proto.sh migrate <db>` runs one existing, fast store LiveDB test with `UZI_TEST_DATABASE_URL` pointing at the
database, from the `api` module directory:

```sh
cd api && TMPDIR=... UZI_TEST_DATABASE_URL=<dsn of the database> GOMAXPROCS=2 GOFLAGS='-p=1 -buildvcs=false' \
  go test -count=1 -run '^TestAdminListEnabledRepoActivityLiveDB$' ./internal/store
```

That test calls `store.Migrate` (the same call the server makes at boot), seeds two users and deletes them again.
The schema and goose's version table remain; the script then checks that the applied count equals the number of
migration files. `proto.sh dbs` first applies `e2e/test-database-marker.sql` to each database, because some LiveDB
tests refuse a database without that marker. No product code is changed or committed. A later migration is picked
up by running `migrate` again against a fresh database.

### Seed

`seed.sql` reuses the generator SQL of the #4894 harness (`hevClaudeGenSQL`, the Codex window and insert SQL, the
identity plan and metadata of `hevMeta`/`hevEnsureMetadata`). Differences, all deliberate:

- the generator reads an identity table (`m0.ident`) instead of unnest arrays, and the Codex window expression is
  the function `m0.cwin`; the stored values are the same expressions;
- users `evid-0001` to `evid-0051` are inserted directly (the harness gets them from the store seed), with name
  based ids, so owner ids and the identity order differ from a harness run; the supplementary user gets the lowest
  possible id so that its identities are always among the 200 the statements keep;
- there are no runs, so `window=all` anchors on the earliest sample (see `bounds.sql`);
- the supplementary fixture (users `evid-0060@e2e` and `evid-0061@e2e`, in all-users scope and in owner cases of
  `compare.sql`) is a fixed 92 Claude and 145 Codex rows (51 + 41 and 64 + 81), at any scale, under 0.003 percent of
  the full seed; the script asserts these counts exactly and the inserts have no `ON CONFLICT`. It is counted apart
  from the 5,394,240 rows per table of the harness plan, which the script asserts exactly at scale 1. What it
  covers: edge samples at every day-window `from` (UTC, Kolkata, Kathmandu) and at `now`, a rank tie wider than the 8
  kept, null and missing windows, a pair with samples only before the day windows' `from`, a pair whose only sample
  is after every clock, one identity uuid shared by two owners (both providers), fractional used percents, mixed-case
  and punctuated window ids that tie (`COLLATE "C"`), two keys differing only in a NULL against a 604800 window
  length at one total (`NULLS LAST`), and a Codex account with four aliases (one default, mixed case, one disabled,
  one not linked). `seed.sql` states the details.

### Calendar

`bounds.sql` is limited to non-DST zones; UTC, Asia/Kolkata (+05:30) and Asia/Kathmandu (+05:45) are the only zones
M1 uses (all three for exactness; timings later stay UTC and Kolkata). For `window=all`
the history start is the Monday (local) of the earliest sample's local date across both provider tables of the
scope, a stand-in for the earliest run, because the prototype database has no runs.

### Compare harness

`compare.sql` runs 14 calendars (admin 7d, 30d, 90d, all; owners evid-0002 7d, 30d, 90d; evid-0001 all; evid-0060 7d
and all; evid-0061 7d and all; and two window=all cases with an explicit, later history start, for evid-0001 and for
the admin scope) in three zones (UTC, Asia/Kolkata, Asia/Kathmandu) at four clocks against the one seed: 12:00:00Z
(the seed clock), 11:52:30Z and 09:37:30Z (off the grid, with samples after them), 18:29:59Z (after every sample; one
second before Kolkata midnight, already the next local day in Kathmandu); no clock is exactly at a local midnight.
That is 14 x 3 x 4 x 2 providers = 336 comparisons, a number typed in the harness; it fails if fewer ran. Per case
and clock one `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY` covers both providers and both sides. The temp tables
are created before the `BEGIN`. Each side is read `WITH ORDINALITY` and the ordinality is part of every row, so a
different output order is a difference; then both `EXCEPT ALL` directions are counted. The session `TimeZone` is set
to a zone different from the case's. `statement_timeout` is off. A PREPAREd statement cannot feed an
`INSERT ... SELECT`, so `compare.sql` wraps the statement text read back from `pg_prepared_statements` (verbatim) as
the body of a SQL function; a candidate supplies four functions named `m0.<candidate>_{owner,all}_{claude,codex}` and
runs with `-v candidate=<name>`. Before running, the harness requires each candidate function to exist once and to
have the oracle wrapper's `pg_get_function_identity_arguments` (the argument names `p_user`, `p_now`, `p_from`,
`p_outside`, `p_starts`, `p_ends` included) and `pg_get_function_result`.

The oracle's own output is checked against the fixture in each case: a minimum number of distinct identities (admin
200 and `truncated`; evid-0002 4 of each provider; evid-0001 2; the supplementary owners at least 1 to 3),
`outside_calendar_samples > 0` in the two late-history cases, a `window_total` of at least 9 for the owners with the
wide-rank fixtures. A failed expectation fails the run. The two late-history cases make the outside count positive; in
UTC their `from` is a Monday 00:00 and on every rollup grain edge, while in Kolkata (18:30Z) and Kathmandu (18:15Z) it
cuts inside an hourly grain.

Strict mode (round 2): `compare.sql` sets the GUC `m0.require_ready = on`, and the rollup candidate wrappers (`templates.sql` `gen_wrapper`, `v2.sql`)
then RAISE (`object_not_in_prerequisite_state`, an error row, a failed verdict) when their provider's rollup is not ready, instead of silently running the
oracle statement; the oracle self-compare and lever 1 do not read the state. `m0.assert_ready()` (templates.sql) raises unless both providers are ready and
not poisoned; `d1b_validate.sh`, `v2_validate.sh`, `m2_tierset.sh` and `trigger_path.sql` call it before compare A, before and after compare B and at the
start and end of the trigger path, and the m2 timing sessions set the GUC and assert at the start and the end of every session.

Failure policy: an error inside one provider's evaluation is recorded as an error row and fails the verdict; an
error outside it (owner lookup, calendar, `check_bounds`, a missing candidate function, the type check) aborts the run
and, with `-v ON_ERROR_STOP=1`, exits non-zero. `-v ON_ERROR_STOP=1` is required: the script refuses to run without it.
`-v nows=<comma list>` replaces the clocks and then requires `-v expect=<comparisons>`; `-v relaxed=1` lowers the
admin identity minimum and skips the `truncated` check, for the run after `trigger_path.sql` (it deletes four fleet
identities).

Negative controls (`negctl.sql`; the run must end with `COMPARE FAIL`): a candidate returning the oracle rows in
reverse order, one returning `outside_calendar_samples = 0`, and one keyed on the identity alone (the oracle
statement without `user_id` in the per-pair reads and the metadata joins, which merges the owners of the shared
identity uuid).

## Owned-resource protocol (summary)

- Names: container `cdr-4967-<RUN>-<SFX>`, volume `cdr-4967-<RUN>-<SFX>-data`, both labelled `cdr.owner` and
  `cdr.nonce`; `RUN` is the attempt id prefix, `SFX` is 8 random hex characters.
- `create`, `teardown` and the teardown of a failed `diskcheck` run under an exclusive `flock` on
  `.uzi/scratch/4967-proto/lifecycle.lock`, held across the existence checks and the record writes (at most
  `PROTO_LOCK_WAIT` seconds, default 900, then they fail). `create` refuses if the record file already exists (one stack
  at a time). It then lists the containers and volumes ONLY to report: if any `cdr-4967-*` object is listed, `create` STOPS
  (exit 4, nothing created, touched or recorded) with a message for the operator, whose call it is (the plan says ask the
  human); it never cleans up what it did not create. Order: inspect the exact planned names (volume and container; both must be
  free), record the plan (the volume name as `VOLUME_PLANNED`, which teardown never removes), create the volume (a failed
  create stops without recording a removable volume: if the planned volume does not exist the plan record is moved aside, else
  the state is reported, exit 5), confirm both labels, only then record it as `VOLUME`; start the container, confirm its labels
  from the cidfile id, record id and mounts (the named volume must be mounted and be the only mount; an unexpected anonymous
  volume is recorded and fails the setup). Every failure path tears down only what is recorded as ours, after re-reading the labels,
  and leaves a foreign same-name object alone.
- `teardown` reads the record ONCE, from a snapshot copy taken under the lock (a `read` loop over an allow-list of keys, not
  field-by-field reads of a file that could change in between), acts on the recorded container id and the recorded, label-verified
  `VOLUME` only, re-reads the labels, removes, and confirms each is gone; a mismatch or an unreadable state leaves the object and
  exits non-zero. The container goes with `docker rm -f -v <recorded id>`, which also removes the anonymous volumes of THAT
  container; a recorded anonymous volume that is still present afterwards (or whose state docker cannot tell) is REPORTED and left,
  never `docker volume rm`'d, because a volume carries no ownership proof here. A planned volume that was never recorded as `VOLUME`
  is reported, not removed. Nothing is listed, globbed, filtered or pruned.
- The record file is written atomically (temp file and rename), all keys of a resource in one write; the planned
  names, owner and nonce are recorded BEFORE the volume is created. Once the plan is recorded, any create
  failure, including an unexpected command error (an `ERR` trap), runs the verified teardown of exactly what is
  recorded as ours; the named volume must be present in the container's mounts. A `docker run` failure whose cidfile is
  non-empty but whose container labels cannot be read is classified unknown: nothing is removed, the record stays,
  exit 5. On a verified teardown the record is moved aside. `PROTO_TEST_FAIL_AT=after-volume|after-container` forces a
  failure at that point to exercise the path (a test-only toggle).

## Disk safety

`diskcheck <phase> <docker_est_GiB> <scratch_est_GiB>` reads the free bytes of the postgres data directory
inside the container and of the scratch directory, reserves 10 GiB, and ALWAYS treats the two filesystems as shared (from inside
a container they cannot be shown to be distinct, and summing is the conservative reading): the smaller free space must be at least
the larger of 20 GiB and the two estimates plus the reserve. There is no override: an earlier `PROTO_FS_DISTINCT=1` switch was
removed after the measurement (it lowered the reserve without recorded evidence and nested drivers inherited it silently); the
variable is now reported and ignored. A failure prints the readings, tears the stack down and exits 3, so the caller can ask the human.

Guards against a runaway workload: (1) every stack starts with a default `temp_file_limit` (`PROTO_TEMP_FILE_LIMIT`, default 5GB:
the server command line, `ALTER DATABASE ... SET` in `proto.sh dbs`, and the `PGOPTIONS` of every `proto.sh psql` session, so
`maint_run.sh`'s psql helper (`MAINT_TEMP_FILE_LIMIT`), the d1b `m0r.verify()` and every other session carry one; the `copybench`
driver passes `-temp-file-limit` (default 5GB) as a startup parameter of all its connections, copy and retention); the limit is per
process, so a parallel query can use up to (1 + workers) times the limit, and a session may `SET` its own, as the measuring scripts
do; (2) a fresh `diskcheck` before every heavy phase, including `d1b_validate.sh` before `m0r.verify()` and before compare B, and
`m1_time.sh`, `m1_check.sh`, `m1_explain.sh`, `m2_run.sh explain` and `m2_run.sh calibrate`. The sampler below only RECORDS peaks; it
never stops a workload. The cap and the check before the phase are the guards.
Every check is one line in `.uzi/scratch/4967-proto/disk.log`. `sample <phase> -- <command...>` runs a command
while sampling, about once a second, the free bytes of both sides and the size of the postgres temp directory
(`du -sb <PGDATA>/base/pgsql_tmp` inside the container, which includes the subdirectories of parallel filesets that
`pg_ls_tmpdir()` misses), then logs the maxima, the minimum free space and the cumulative
`pg_stat_database.temp_bytes` delta (labelled cumulative: it counts every database since the stats reset; both readings
poll until they are stable for about 2 s). A probe line with a missing field is dropped, and the count is logged.

## Part D1b: the candidates (correctness only, scale 0.02)

Designs prototyped in SQL (the real design segments in Go; `m0.segments` is its SQL stand-in):

- Tier sets `H` (1h), `HQ` (1h + 15m), `6HQ` (6h + 1h + 15m), one table per provider and tier in schema `m0r`, all on
  the date_bin origin 2000-01-01 00:00:00+00; the lock chunk is one day. `rollup.sql` holds the maintenance
  (statement-level triggers with transition tables, advisory chunk locks in key order, fail closed unless READ
  COMMITTED), the poison rules, the pass (one transaction per chunk) and repair.
- A candidate reads `m0r.state`; not ready means the oracle statement unchanged, ready means the rewritten statement
  whose aggregation is the sum of per-segment partial aggregates (rollup grains plus raw edges and the grain
  containing now). Identity scan, probes, 200 cap, labels and output are the oracle's.
- Lever 1 pushes the Codex aggregation inside the per-pair LATERAL, otherwise the oracle.

Reproduce one tier set (the stack and the migrated `proto` database from the section above must exist):

```sh
prds/4967-m0/d1b_validate.sh HQ        # seed 0.02, segmenter test, install, pass, verify, compare A, trigger path, compare B, drop
prds/4967-m0/d1b_validate.sh lever1
P=prds/4967-m0/proto.sh
$P psql -d proto_poison -v action=install -v tierset=HQ -f - < prds/4967-m0/rollup.sql
$P psql -d proto_poison -f - < prds/4967-m0/poison.sql

# negative controls (each must end in COMPARE FAIL; one clock x 3 zones x 14 calendars x 2 providers = 84)
(cd prds/4967-m0 && cat oracle.sql bounds.sql negctl.sql compare.sql) | $P psql -d proto -v ON_ERROR_STOP=1 \
  -v candidate=negrev -v nows=2026-11-20T12:00:00Z -v expect=84 -f -    # also negout0, negident
```

Correctness results (compare A at the four default clocks, 336 comparisons; compare B after the trigger path at the
off-grid clocks 12:37:12Z and 13:07:12Z, the latter after the last trigger-path row, 168 comparisons, `relaxed`):

| candidate | segmenter tiling | m0r.verify after the pass | compare A | trigger path (13 verifies) | compare B |
| --- | --- | --- | --- | --- | --- |
| H | 516 scenarios, 0 failures | 0 / 0 | 336 of 336, 0 errors, 0 differing rows | 0 differences | 168 of 168, 0 errors, 0 differing rows |
| HQ | same | 0 / 0 | same (**pre-strict-mode; readiness inferred**: no writes between the pass and the compare) | 0 differences | same (pre-strict-mode, same inference) |
| 6HQ | same | 0 / 0 | same (**pre-strict-mode; readiness inferred**: no writes between the pass and the compare) | 0 differences | same (pre-strict-mode, same inference) |
| lever1 | n/a | n/a | 336 of 336, 0 errors, 0 differing rows | n/a | n/a |

The trigger path (`trigger_path.sql`): direct inserts at 12:00 to 12:35 (both providers, ON CONFLICT DO NOTHING,
single-row statements up to 12:59:55, so at the 12:37:12 clock the grain containing now holds rows at or after now), mid-grain deletes and
re-inserts that differ, the Kolkata half-hour edge, a whole-grain delete, a retention-style
`bucket_start < 2026-11-15 07:23:41` delete, the cascade of a throwaway user and of fleet user evid-0030, UPDATE
rejection, and the READ COMMITTED fail-closed check for INSERT and DELETE; `m0r.verify()` is zero after each step.
Sensitivity (measured with the earlier 32-comparison harness, not repeated with this one): corrupting one rollup row per provider made compare fail (16 differing rows) and `m0r.repair` restored it. Negative controls of the harness itself (`negctl.sql`, run at the 12:00:00Z clock, 84 comparisons each, all three end in `COMPARE FAIL` with psql exit 3): reversed order 30,756 differing rows, outside count forced to 0 6,072, identity-only key 24,369 (differences concentrate on the owners of the shared identity uuid and on every admin case; a row-order shift moves every later row).
Poison (`poison.sql`, database `proto_poison`): 3,960 w/p/rd combinations agree with the reader's casts; 19 insert
cases (10 that must poison, 9 that must not) behave as specified and no insert raises; the pass keeps the state
poisoned while poison rows exist, repair after deleting them flips it back; TRUNCATE empties the rollups; raw rows of
a missing owner are poison in the pass. Concurrency (`hammer.sql`): four writers plus a pass and a repair, no
deadlock, `m0r.verify()` zero.

The HQ and 6HQ rows were produced before strict mode existed (round 2): `compare.sql` then ran whatever the wrapper chose, so "the rewritten statement ran" is inferred from the order of events (the pass, `m0r.verify`, then compare A with no write in between, so the state was ready), not asserted. The H row was re-run in strict mode in round 2 (`d1b_validate.sh H` on `proto_small`: compare A 336 of 336, compare B 168 of 168); HQ and 6HQ were covered in strict mode only for the v2 / v2m statements (round 2) and for v3q6HQ at 0.02 (round 3), not for the D1b `candidate.sql` statements.

Timings are not part of D1b. Full-scale timings and the maintenance measurements are recorded by later parts.

## Known tooling gaps (PR review, not fixed)

Review of the landing PR (#5062) reported these defects in the prototype tooling. They were not fixed, and neither the reports nor the recorded runs were re-checked against them; the scripts are non-normative and the stack is gone. Fix them before any re-run.

- `hammer.sql`: the smoke test's bare `wait` ignores a writer's non-zero exit, and the maintenance session lacks `ON_ERROR_STOP`.
- `m1_time.sh`, `m2_run.sh`: a repeated tag appends to an existing TSV, so the table scripts can mix two invocations.
- `m2_tables.py`: the H variant tags (`H-v2H`, `H-v2mH`, `H-v2mH-xs`) do not match the files `m2_tierset.sh measure H` writes.
- `maint_run.sh`: the S2 overlap verdict uses the whole copy window, not one timed operation; a failing copy driver exits before the S1 pass loop is stopped; S3 preparation does not check that the retention backlog was drained; a repeated `C_trig` tag deletes prior evidence before refusing; the fixed-size dense-range retention run lacks `-ret-allow-none`, so an all-57014 run stops before its rows load.
- `proto.sh`: teardown does not check that the resource record was copied and retired; a failed disk check is not bound to the stack it measured (the lifecycle lock is taken after the measurement).
- `rollup.sql`: the TRUNCATE triggers lack the READ COMMITTED check the other triggers have (the PRD's design, section 4.3, requires it).

## Results

Three rounds: Round 1 timed the first statement shape (a plpgsql segmenter inside the statement, all pairs joined with all segments); Round 2 times
the v2 shape; Round 3 adds a 30 minute tier, a restructured Codex outer ranking and covering rollup indexes. Rounds 1 and 2 are kept as they were recorded.

### Round 1 (initial statement shape): the 0.5-scale measurement (informational; 2026-12-05, branch agent/issue-4967 at 9ec85e527)

Scale 0.5 (`seed.sql -v scale=0.5`, now 2026-11-20T12:00:00Z): 2,697,408 harness rows per table plus the fixed supplementary rows
(Claude 2,697,500, Codex 2,697,553 rows; the script's own assertions passed; heap + pkey 363 + 270 MB Claude, 1505 + 270 MB Codex; seeded in 268 s). Fleet
identities hold round(90 x 0.5) = 45 days, evid-0001 holds 183 days. Environment: postgres:18.7 in the owned container (`cdr-4967-a712bb0b-ea1470b4`,
shared_buffers 128MB, work_mem 4MB, max_parallel_workers_per_gather 2, jit off), host Linux x86_64, 4 CPUs, ~98 GB RAM, the data volume on its own device; no other
heavy work during the timings (the sampler's once-a-second `du`/`psql` probe and the two read-only reviewers are the only concurrent activity). VACUUM (ANALYZE)
ran at the end of the seed; `pg_stat_progress_vacuum` was empty before every batch that was checked (before P0 and before the 6HQ install; autovacuum never ran on
the sample tables, `last_autovacuum` is null at the end).

**Caveat on the projection.** The decision rule (c) reads times PROJECTED to full scale = measured x 2. At 0.5 the fleet has 45 days, so the 7d and 30d windows already
read full-scale row counts and x 2 overstates those cases (30d reads 30 of the full 90 days of fleet data at both scales); the 90d windows read 45 of 90 days, so x 2 is
the right factor there, and `window=all` reads 45 days of fleet plus 183 days of evid-0001 against 90 and 365 at full scale. A projection only NOMINATES a provisional
candidate; none is nominated.

**Method.** The compared STATEMENTS are timed, not the SQL-function wrappers: the oracle is its `PREPARE` (oracle.sql); a candidate's statement text is the body of its
generated core function (`m0.<set>_core_<scope>_<provider>`, `m0.lever1_<scope>_codex`) with the named parameters rewritten to `$n` in the oracle's order
(`m1.to_stmt`, which fails if a `p_` token is left), `PREPARE`d as `m1_<scope>_<provider>` (`m1.prep`). The SQL segmenter `m0.segments` (the stand-in of the real design's Go
segmenter) is part of the timed text; it costs 1 to 3 ms per statement (359 segments for 6HQ at Kolkata 90d). Each case is `EXECUTE` with literal parameters from
`bounds.sql` (`m1.build_cases`) under `SET plan_cache_mode = force_custom_plan`, in a `REPEATABLE READ READ ONLY` transaction (Claude then Codex, one transaction per
run), `\timing on`, all rows fetched to the client and discarded (`\o /dev/null`), work_mem 4MB unless stated, `statement_timeout` 600 s, 1 warm-up + 5 timed runs;
"combined" is the Claude plus the Codex time of the same run. The statement text of every candidate was checked equal to the oracle's on content
(`m1_check.sh`: `CREATE TABLE AS EXECUTE` of both, `EXCEPT ALL` both ways, 0 / 0) at admin 7d UTC, owner evid-0002 30d Kolkata and owner evid-0001 window=all for H, HQ
and 6HQ, at admin 7d UTC for lever1, and at admin 7d UTC and Kolkata for lever2 (row order is covered by pass A on the function wrappers of the same text).

#### How round 1 was driven (disclosure)

Round 1's phases (P0 screening, P2 builds and `m0r.verify`, P3 diagnostics, P4 timings, pass A) were NOT run by a committed driver: each was an ad-hoc shell wrapper in the scratch directory (calling `m1_time.sh`, `m1_check.sh`, `m1_explain.sh`
and `proto.sh`). They are now committed unchanged under `round1_wrappers/` (`run-p0.sh`, `run-p0b.sh`, `run-p0c.sh`, `run-p2.sh`, `run-p3a.sh` and `run-p3b.sh` = the lever-4 index drivers for Claude and Codex, `run-p3c.sh` = lever 2, `run-p4t.sh`,
`run-passA.sh`, `run-verify.sh`), with three comment lines added to each (what they are, and a shellcheck directive: their unquoted expansions are as run, not fixed). The round-2 covering-index diagnostic driver is committed as
`r2_cover.sql` and the round-3 per-tier range count query as `m3_ranges.sql`. File times in the scratch directory (2026-12-05 19:16Z to 20:54Z) put the last edit of every wrapper before the end of round 1; `run-p2.sh` and `run-verify.sh` were last edited at 20:54Z,
after the H build and its verify attempts had run (the 5GB verify attempt started at 19:57Z), so the version that ran the H build may be an earlier one: the exact text used for every phase cannot be proven. The `proto.sh sample` lines of these phases record the wrapper (`cmd=bash`) and its exit status,
which is the status of the wrapper's LAST command, not of the statement it ran (see `P2-H-verify5GB` below); outcomes in this section were read from the per-phase logs.

#### Disk checks and sampled peaks (`.uzi/scratch/4967-proto/disk.log`; thresholds are max(20 GiB, estimate + 10 GiB reserve, shared filesystems summed); every check passed)

Estimates passed: P1 seed 6 / 0.2, P0 3 / 0.1, P2 each tier build 1.5 / 0.1, P3 each diagnostic object 4.5 / 0.1, P4 each comparison 7.5 / 0.2 (docker / scratch GiB).
temp_file_limit set on the measuring sessions: P0 2GB, P1 2GB, P2 1GB, P3 5GB, P4 5GB. "Free before" is the docker-side data directory and the scratch filesystem. The
temp_bytes delta is cumulative over every database (labelled so in `proto.sh`). `P2-H-verify5GB` is the SECOND `m0r.verify()` attempt that hit 53400 (the first was at the 1GB limit inside the `P2-H` phase; see
"Timeouts"); the sampled free space fell to 18.2 GiB during it, below the 20 GiB floor that is checked before a phase, not during one. Its sample line in `disk.log` reads
`rc=0` although the statement hit 53400: the sampled command was the ad-hoc wrapper `run-verify.sh`, whose last command is `cat`, so the wrapper's status was 0; the outcome was read from the log
(`m1-P2-H-verify5g.log`), not from `disk.log`. `P0` also covers the first two aborted
setup attempts (a script-generation bug and a scope-name bug in `m1_timing.sql`, no statement ran).

| phase | docker/scratch est (GiB) | reserve | threshold (GiB) | free before docker/scratch (GiB) | result | wall s | peak pgsql_tmp (GiB) | docker peak use (GiB) | scratch peak use (MiB) | temp_bytes delta cumulative (GiB) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| post-create | 0.5 / 0.1 | 10 | 20.000 | 26.83 / 42.79 | OK | - | - | - | - | - |
| P1-seed | 6 / 0.2 | 10 | 20.000 | 26.77 / 42.79 | OK | 268 | 0.00 | 3.40 | 3.4 | 0.00 |
| P0 | 3 / 0.1 | 10 | 20.000 | 23.41 / 43.04 | OK | 101 | 0.21 | 0.21 | 1.2 | 1.26 |
| P0-lever1 | 3 / 0.1 | 10 | 20.000 | 23.41 / 43.29 | OK | 977 | 0.01 | 0.01 | 294.6 | 11.19 |
| P0-oracle-codex | 3 / 0.1 | 10 | 20.000 | 23.41 / 43.26 | OK | 606 | 1.47 | 1.47 | 1.3 | 14.53 |
| P3-l4claude | 4.5 / 0.1 | 10 | 20.000 | 23.41 / 43.26 | OK | 21 | 0.15 | 0.23 | 0.1 | 0.15 |
| P3-l4codex | 4.5 / 0.1 | 10 | 20.000 | 23.41 / 43.26 | OK | 74 | 1.25 | 2.74 | 1.2 | 2.94 |
| P3-maxrow | 4.5 / 0.1 | 10 | 20.000 | 23.41 / 43.26 | OK | 2 | 0.00 | 0.00 | 0.0 | 0.00 |
| P3-lever2 | 4.5 / 0.1 | 10 | 20.000 | 23.41 / 43.20 | OK | 133 | 0.22 | 0.43 | 3.1 | 3.16 |
| P2-H | 1.5 / 0.1 | 10 | 20.000 | 23.41 / 42.99 | OK | 232 | 0.98 | 1.21 | 16.7 | 1.00 |
| P2-H-verify5GB | 7.5 / 0.2 | 10 | 20.000 | 23.18 / 42.98 | OK | 178 | 4.99 | 4.99 | 6.3 | 5.00 |
| P2-H-verify5GB-wm1GB | 7.5 / 0.2 | 10 | 20.000 | 23.18 / 42.97 | OK | 279 | 0.00 | 0.00 | 100.8 | 0.00 |
| P4-H-timing | 7.5 / 0.2 | 10 | 20.000 | 23.18 / 42.95 | OK | 118 | 0.07 | 0.07 | 0.7 | 1.56 |
| P4-H-passA-c1 | 7.5 / 0.2 | 10 | 20.000 | 23.18 / 42.95 | OK | 677 | 1.50 | 1.50 | 11.2 | 16.40 |
| P4-H-passA-c2 | 7.5 / 0.2 | 10 | 20.000 | 23.18 / 43.20 | OK | 693 | 1.50 | 1.50 | 291.7 | 16.40 |
| P4-H-passA-c3 | 7.5 / 0.2 | 10 | 20.000 | 23.18 / 43.18 | OK | 689 | 1.51 | 1.51 | 6.8 | 16.52 |
| P4-H-passA-c4 | 7.5 / 0.2 | 10 | 20.000 | 23.18 / 43.18 | OK | 684 | 1.50 | 1.50 | 9.1 | 16.16 |
| P2-HQ | 1.5 / 0.1 | 10 | 20.000 | 23.41 / 43.17 | OK | 419 | 0.00 | 1.18 | 1.0 | 0.00 |
| P2-HQ-verify5GB-wm1GB | 7.5 / 0.2 | 10 | 20.000 | 22.26 / 43.17 | OK | 581 | 0.00 | 0.02 | 2.0 | 0.00 |
| P4-HQ-timing | 7.5 / 0.2 | 10 | 20.000 | 22.26 / 43.17 | OK | 100 | 0.06 | 0.06 | 1.1 | 1.54 |
| P4-HQ-passA-c1 | 7.5 / 0.2 | 10 | 20.000 | 22.26 / 43.17 | OK | 666 | 1.50 | 1.50 | 280.8 | 16.40 |
| P4-HQ-passA-c2 | 7.5 / 0.2 | 10 | 20.000 | 22.26 / 42.90 | OK | 659 | 1.50 | 1.50 | 11.7 | 16.40 |
| P4-HQ-passA-c3 | 7.5 / 0.2 | 10 | 20.000 | 22.26 / 42.89 | OK | 660 | 1.51 | 1.51 | 14.4 | 16.52 |
| P4-HQ-passA-c4 | 7.5 / 0.2 | 10 | 20.000 | 22.26 / 42.87 | OK | 655 | 1.50 | 1.50 | 273.3 | 16.16 |
| P2-6HQ | 1.5 / 0.1 | 10 | 20.000 | 23.41 / 43.05 | OK | 566 | 0.00 | 1.22 | 487.1 | 0.00 |
| P2-6HQ-verify5GB-wm1GB | 7.5 / 0.2 | 10 | 20.000 | 22.21 / 42.57 | OK | 852 | 0.00 | 0.05 | 1.0 | 0.00 |
| P4-6HQ-timing | 7.5 / 0.2 | 10 | 20.000 | 22.21 / 42.82 | OK | 98 | 0.03 | 0.02 | 2.0 | 1.11 |
| P4-6HQ-passA-c1 | 7.5 / 0.2 | 10 | 20.000 | 22.22 / 42.82 | OK | 662 | 1.50 | 1.50 | 7.5 | 16.40 |
| P4-6HQ-passA-c2 | 7.5 / 0.2 | 10 | 20.000 | 22.22 / 43.06 | OK | 650 | 1.50 | 1.50 | 592.0 | 16.40 |
| P4-6HQ-passA-c3 | 7.5 / 0.2 | 10 | 20.000 | 22.22 / 42.48 | OK | 635 | 1.51 | 1.49 | 0.0 | 16.52 |
| P4-6HQ-passA-c4 | 7.5 / 0.2 | 10 | 20.000 | 22.24 / 42.86 | OK | 643 | 1.50 | 1.50 | 23.0 | 16.16 |

#### P0 screening (UTC, admin all-users; times in seconds, 5 timed runs, work_mem 4MB unless stated; no 53400, no timeout)

| statement | provider | case | measured median | measured max | combined with Claude oracle: median / max | projected max (x2) | (c) limit |
| --- | --- | --- | --- | --- | --- | --- | --- |
| oracle (raw) | Claude | admin 90d | 5.783 | 5.839 | n/a | n/a | n/a |
| oracle (raw) | Codex | admin 7d | 6.167 | 6.191 | 6.648 / 6.673 | 13.35 | 3.34 |
| oracle (raw), extra | Claude | admin 7d / 30d | 0.480 / 3.701 | 0.481 / 3.753 | n/a | n/a | n/a |
| oracle (raw), extra | Codex | admin 30d / 90d | 41.154 / 59.641 | 42.609 / 62.263 | 44.789 / 46.310 (30d); 65.424 / 68.102 (90d) | 92.62 (30d); 136.20 (90d) | 2.15; 1.0 |
| lever 1, work_mem 4MB | Codex | admin 7d | 4.408 | 4.449 | 4.888 / 4.931 | 9.86 | 3.34 |
| lever 1, work_mem 4MB | Codex | admin 30d | 31.217 | 31.396 | 34.855 / 35.134 | 70.27 | 2.15 |
| lever 1, work_mem 4MB | Codex | admin 90d | 47.114 | 47.486 | 52.878 / 53.325 | 106.65 | 1.0 |
| lever 1, `SET LOCAL work_mem = '256MB'` | Codex | admin 7d | 4.338 | 4.368 | 4.820 / 4.849 | 9.70 | 3.34 |
| lever 1, 256MB | Codex | admin 30d | 29.118 | 29.246 | 32.837 / 32.897 | 65.79 | 2.15 |
| lever 1, 256MB | Codex | admin 90d | 45.474 | 45.840 | 51.304 / 51.629 | 103.26 | 1.0 |

Lever 1 does NOT project within the bound (admin 90d projects to 103 to 107 s against 1.0 s; 7d and 30d also fail), so it is not in the full comparison. It takes 21 to 29 percent off the
raw Codex statement (6.17 to 4.41 s at 7d, 41.2 to 31.2 s at 30d, 59.6 to 47.1 s at 90d), but the per-row jsonb expansion stays.

#### P3 diagnostics (diagnostic only; each object dropped after; none projects within the bound, so the "stop and ask" condition did not trigger)

| lever | what | measured | note |
| --- | --- | --- | --- |
| lever 2: typed Codex child table (last 7 days: bucket_start >= 2026-11-13, 1,746,121 rows, 180 MB heap + 36 MB index, built in 8 s) | Codex admin 7d UTC / Kolkata | median 3.771 / 3.988 s (max 3.790 / 4.030); combined with Claude oracle 4.412 / 4.681 s median (max 4.458 / 4.708) | oracle Codex 6.167 s (UTC); projected combined max 8.9 (UTC) and 9.4 (Kolkata) against 3.34. EXPLAIN: external sort of the per-bucket aggregation still spills (123 MB), the child-table reads take about 1.6 s of 4.4 s. Statement equals the oracle's on content at both zones |
| lever 4, Claude: `CREATE INDEX ... ON anthropic_usage_samples (user_id, user_secret_id, bucket_start) INCLUDE (five_hour_pct, seven_day_pct)` (176 MB, built in 3.7 s) | Claude admin 90d UTC | median 1.070 s, max 1.071 (oracle 5.783 s) | projected max 2.14 s for Claude alone, against the combined 1.0 s limit, with the Codex statement (59.6 s raw) still to add. EXPLAIN ANALYZE (BUFFERS): the 200 per-pair reads become index-only scans (heap fetches 0, 4.2 ms and 12,894 rows per pair, about 0.83 s of 1.31 s), the rest is the per-row `width_bucket` and hash aggregation; before the index it was a bitmap heap scan (2.48M buffer hits, 6.51 s). Scan time is about two thirds of what is left |
| lever 4, Codex: `INCLUDE (buckets)` (1519 MB, built in 12.9 s) | Codex admin 7d UTC | median 7.059 s, max 7.078 (oracle 6.167 s): no gain | EXPLAIN ANALYZE: the per-pair index scan time falls from 669 to 385 ms of about 7.1 to 8.2 s (instrumented); the 1.46M-row external sort (221 MB spilled) and the jsonb expansion are untouched. An index alone cannot remove the jsonb work |
| tuple limit of the covering index over the Codex row that is longest by text (the table CHECK caps `buckets::text` at 4096 B; this fixture is 4035 to 4046 B, uniform id length 84; it is not shown to be the largest by stored, compressed size) | `m1_maxrow.sql`: 100 rows (10 accounts x 10 grid points) of 17 buckets, both windows, uniform id length 84 (the longest that keeps `octet_length(buckets::text) <= 4096` with worst-case digits), text length 4035 to 4046 B, `pg_column_size` 2100 B avg / 2129 max (inline, compressed) | `CREATE INDEX ... INCLUDE (buckets)` SUCCEEDED, no "index row size exceeds" error; a second fixture with alphanumeric ids (2136 B avg / 2161 max) also built; inserting the same rows into an existing covering index also succeeded | the btree item limit (2704 B) is not reached because the row compresses to about 2.1 KB; a reading that compressed less could exceed it (not demonstrated; the table CHECK keeps the text at 4096 B). Informational |

#### P2 builds, P4 timings and exactness (per tier set; build = install + one `m0r.pass` per provider, `temp_file_limit` 1GB, no 53400 in a build)

| tier set | rollup rows (Claude / Codex per tier) | rollup size | pass time (Claude + Codex) | ready | `m0r.verify()` | exactness pass A | statement equivalence |
| --- | --- | --- | --- | --- | --- | --- | --- |
| H | 1h: 224,801 / 899,506 | 236 MB | 16.6 s + 3 m 13.7 s | both true, not poisoned | 0 / 0 | 4 clock runs x 84 = 336 of 336, 0 errors, 0 differing rows, 0 failed fixture expectations (**pre-strict-mode; readiness inferred**: no writes between the pass and the compare) | 3 cases, 0 / 0 |
| HQ | 1h as above; 15m: 899,176 / 3,597,160 | 1180 MB | 35.7 s + 6 m 17.2 s | same | 0 / 0 | 336 of 336, same (pre-strict-mode; readiness inferred) | 3 cases, 0 / 0 |
| 6HQ | 6h: 37,476 / 150,072; 1h, 15m as above | 1220 MB | 43.3 s + 8 m 37.1 s | same | 0 / 0 | 336 of 336, same (pre-strict-mode; readiness inferred) | 3 cases, 0 / 0 |

Pass A is the full `compare.sql` (14 calendars x 3 zones x both providers) at the four default clocks, run as four psql sessions, one per clock with `-v nows=<clock> -v
expect=84` (84 comparisons each, 336 in all; one session is about 11 minutes and a single 336-comparison session would exceed the 60-minute command deadline); the
candidate wrappers read `m0r.state`; the rewritten statement ran only if it was ready, which is INFERRED (the pass and the verify were the last writes, nothing wrote between them and the compare): round 1 pre-dates strict mode, so nothing asserted it. Row order is part of every comparison. `m0r.verify()` first hit 53400 at the P2
1GB limit (and again at a 5GB limit) at work_mem 4MB, because it recomputes every rollup from raw in one function; it is a correctness check, not a measured statement, and
it ran clean at `SET work_mem = '1GB'` with `temp_file_limit` 5GB (0 bytes of temp) for all three tier sets.

Timings: the eight cases in UTC and Asia/Kolkata at now 2026-11-20T12:00:00Z, combined Claude + Codex, 1 warm-up + 5 runs, seconds. "projected max" = 2 x the max of the 5 combined
runs; a case passes only if both zones pass. The all-users `window=all` limit is 60 s. (Raw rows: `.uzi/scratch/4967-proto/m1-P4-<set>.tsv`.)

| candidate | case | zone | claude med | codex med | combined med (s) | combined max (s) | projected max x2 (s) | limit (s) | zone verdict | case verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| H | owner0002-7d | UTC | 0.012 | 0.013 | 0.025 | 0.026 | 0.052 | 3.56 | pass | pass |
| H | owner0002-7d | Asia/Kolkata | 0.013 | 0.017 | 0.030 | 0.030 | 0.061 | 3.56 | pass | pass |
| H | owner0002-30d | UTC | 0.018 | 0.024 | 0.042 | 0.042 | 0.084 | 3.13 | pass | pass |
| H | owner0002-30d | Asia/Kolkata | 0.023 | 0.041 | 0.063 | 0.064 | 0.127 | 3.13 | pass | pass |
| H | owner0002-90d | UTC | 0.036 | 0.033 | 0.069 | 0.077 | 0.154 | 3.14 | pass | pass |
| H | owner0002-90d | Asia/Kolkata | 0.044 | 0.059 | 0.102 | 0.105 | 0.210 | 3.14 | pass | pass |
| H | owner0001-all | UTC | 0.031 | 0.041 | 0.072 | 0.081 | 0.163 | 2.64 | pass | pass |
| H | owner0001-all | Asia/Kolkata | 0.035 | 0.048 | 0.083 | 0.084 | 0.168 | 2.64 | pass | pass |
| H | admin-7d | UTC | 0.199 | 0.173 | 0.373 | 0.373 | 0.746 | 3.34 | pass | pass |
| H | admin-7d | Asia/Kolkata | 0.232 | 0.349 | 0.583 | 0.597 | 1.195 | 3.34 | pass | pass |
| H | admin-30d | UTC | 0.597 | 0.839 | 1.443 | 1.449 | 2.899 | 2.15 | FAIL | FAIL |
| H | admin-30d | Asia/Kolkata | 0.855 | 1.732 | 2.592 | 2.745 | 5.490 | 2.15 | FAIL | FAIL |
| H | admin-90d | UTC | 1.435 | 1.412 | 2.856 | 2.878 | 5.755 | 1.0 | FAIL | FAIL |
| H | admin-90d | Asia/Kolkata | 1.942 | 2.922 | 4.888 | 4.962 | 9.923 | 1.0 | FAIL | FAIL |
| H | admin-all | UTC | 0.635 | 0.847 | 1.479 | 1.489 | 2.978 | 60.0 | pass | pass |
| H | admin-all | Asia/Kolkata | 0.726 | 1.033 | 1.761 | 1.791 | 3.582 | 60.0 | pass | pass |
| HQ | owner0002-7d | UTC | 0.011 | 0.013 | 0.024 | 0.025 | 0.049 | 3.56 | pass | pass |
| HQ | owner0002-7d | Asia/Kolkata | 0.012 | 0.014 | 0.025 | 0.026 | 0.052 | 3.56 | pass | pass |
| HQ | owner0002-30d | UTC | 0.018 | 0.023 | 0.042 | 0.042 | 0.085 | 3.13 | pass | pass |
| HQ | owner0002-30d | Asia/Kolkata | 0.021 | 0.026 | 0.047 | 0.047 | 0.095 | 3.13 | pass | pass |
| HQ | owner0002-90d | UTC | 0.036 | 0.032 | 0.068 | 0.071 | 0.142 | 3.14 | pass | pass |
| HQ | owner0002-90d | Asia/Kolkata | 0.040 | 0.036 | 0.076 | 0.078 | 0.155 | 3.14 | pass | pass |
| HQ | owner0001-all | UTC | 0.031 | 0.040 | 0.071 | 0.072 | 0.143 | 2.64 | pass | pass |
| HQ | owner0001-all | Asia/Kolkata | 0.034 | 0.041 | 0.075 | 0.075 | 0.150 | 2.64 | pass | pass |
| HQ | admin-7d | UTC | 0.203 | 0.171 | 0.378 | 0.378 | 0.756 | 3.34 | pass | pass |
| HQ | admin-7d | Asia/Kolkata | 0.228 | 0.200 | 0.429 | 0.436 | 0.871 | 3.34 | pass | pass |
| HQ | admin-30d | UTC | 0.597 | 0.819 | 1.411 | 1.434 | 2.868 | 2.15 | FAIL | FAIL |
| HQ | admin-30d | Asia/Kolkata | 0.733 | 1.005 | 1.740 | 1.752 | 3.505 | 2.15 | FAIL | FAIL |
| HQ | admin-90d | UTC | 1.440 | 1.355 | 2.803 | 2.842 | 5.685 | 1.0 | FAIL | FAIL |
| HQ | admin-90d | Asia/Kolkata | 1.688 | 1.703 | 3.402 | 3.412 | 6.824 | 1.0 | FAIL | FAIL |
| HQ | admin-all | UTC | 0.626 | 0.848 | 1.471 | 1.501 | 3.001 | 60.0 | pass | pass |
| HQ | admin-all | Asia/Kolkata | 0.710 | 0.893 | 1.597 | 1.615 | 3.231 | 60.0 | pass | pass |
| 6HQ | owner0002-7d | UTC | 0.008 | 0.015 | 0.023 | 0.023 | 0.047 | 3.56 | pass | pass |
| 6HQ | owner0002-7d | Asia/Kolkata | 0.012 | 0.015 | 0.028 | 0.030 | 0.059 | 3.56 | pass | pass |
| 6HQ | owner0002-30d | UTC | 0.010 | 0.023 | 0.033 | 0.033 | 0.067 | 3.13 | pass | pass |
| 6HQ | owner0002-30d | Asia/Kolkata | 0.021 | 0.028 | 0.049 | 0.049 | 0.099 | 3.13 | pass | pass |
| 6HQ | owner0002-90d | UTC | 0.013 | 0.039 | 0.052 | 0.052 | 0.104 | 3.14 | pass | pass |
| 6HQ | owner0002-90d | Asia/Kolkata | 0.042 | 0.048 | 0.090 | 0.094 | 0.188 | 3.14 | pass | pass |
| 6HQ | owner0001-all | UTC | 0.013 | 0.031 | 0.044 | 0.044 | 0.088 | 2.64 | pass | pass |
| 6HQ | owner0001-all | Asia/Kolkata | 0.032 | 0.034 | 0.066 | 0.066 | 0.132 | 2.64 | pass | pass |
| 6HQ | admin-7d | UTC | 0.043 | 0.275 | 0.318 | 0.319 | 0.637 | 3.34 | pass | pass |
| 6HQ | admin-7d | Asia/Kolkata | 0.259 | 0.372 | 0.630 | 0.639 | 1.278 | 3.34 | pass | pass |
| 6HQ | admin-30d | UTC | 0.107 | 0.874 | 0.985 | 0.995 | 1.990 | 2.15 | pass | FAIL |
| 6HQ | admin-30d | Asia/Kolkata | 0.729 | 1.242 | 1.971 | 2.038 | 4.077 | 2.15 | FAIL | FAIL |
| 6HQ | admin-90d | UTC | 0.263 | 2.028 | 2.291 | 2.347 | 4.693 | 1.0 | FAIL | FAIL |
| 6HQ | admin-90d | Asia/Kolkata | 1.773 | 2.708 | 4.484 | 4.549 | 9.098 | 1.0 | FAIL | FAIL |
| 6HQ | admin-all | UTC | 0.115 | 0.686 | 0.802 | 0.809 | 1.618 | 60.0 | pass | pass |
| 6HQ | admin-all | Asia/Kolkata | 0.625 | 0.804 | 1.429 | 1.482 | 2.963 | 60.0 | pass | pass |

Per case verdict summary (both zones): owner evid-0002 7d / 30d / 90d and owner evid-0001 window=all pass for H, HQ and 6HQ by a wide margin (projected max 0.05 to 0.21 s against 2.64 to 3.56 s);
admin 7d and admin `window=all` pass for all three (projected max 0.64 to 1.28 s against 3.34 s, and 1.6 to 3.6 s against 60 s); **admin 30d fails for all three** (H 2.90 / 5.49 s,
HQ 2.87 / 3.51 s, 6HQ 1.99 / 4.08 s against 2.15 s; only 6HQ at UTC is within the limit) and **admin 90d fails for all three** (H 5.76 / 9.92 s, HQ 5.69 / 6.82 s, 6HQ 4.69 / 9.10 s against 1.0 s).
The cost left is not in the rollup reads: the identity scan and per-pair probes run as at raw (the Claude statement alone is 1.4 to 1.9 s at 90d for H and HQ), and the number of
per-pair, per-segment reads grows with the segments a calendar needs (6HQ UTC aligns with the 6 h grid, 0.26 s Claude at 90d; Kolkata cuts every bucket at 18:30Z, 1.77 s). This reading of the cost is from the timings and the
segment counts, not from an EXPLAIN of the candidates (the rollups were dropped before it was considered).

**Provisionally qualifying on (a) exactness and (c) read thresholds so far: none.** Exactness (a) holds for H, HQ and 6HQ (336 of 336, 0 differences) and for lever 1
at 0.02 only (not re-run here: lever 1 failed (c) in P0). (c) fails for every candidate on admin 30d and admin 90d. (b) maintenance is not measured here.

#### Timeouts and unknown outcomes

- Timeouts (57014), lock timeouts (55P03), cancellations: none. `statement_timeout` was 600 s in the timing sessions and never reached (longest statement: oracle Codex admin 90d, 62.3 s max); pass A ran with it off.
- 53400 (temp_file_limit): none in any timed statement, baseline, oracle or candidate (P0 largest `pgsql_tmp` 1.47 GiB under the 2GB limit; pass A 1.50 GiB under 5GB). Twice for `m0r.verify()` as described above (H at 1GB and H at 5GB, each at work_mem 4MB), resolved by running the check at work_mem 1GB; HQ and 6HQ were verified that way directly.
- Unknown outcomes: none. Sessions that did not produce numbers: the two aborted P0 setup attempts named above.

#### Left in place after round 1

The owned stack is up (`.uzi/scratch/4967-proto/resources.env`: container `cdr-4967-a712bb0b-ea1470b4`, volume `cdr-4967-a712bb0b-ea1470b4-data`), database `proto` seeded at 0.5 (2467 MB), no rollup
tier set installed (`m0r` dropped), no P3 object left. In the database: `m1.tcase` and the `m1` functions, the candidate functions `m0."H_*"`, `m0."HQ_*"`, `m0."6HQ_*"`, `m0.lever1_*`, `m0.oracle_*`; they are harmless. Docker-side free space is 23.4 GiB against the 20 GiB floor.


### Round 2 (v2 statement shape): the 0.5-scale measurement (informational; 2026-12-06, branch agent/issue-4967 on 5da5f66e8 plus the uncommitted prototype files)

Same data and environment as round 1 (scale 0.5 seed untouched, postgres:18.7, shared_buffers 128MB, work_mem 4MB, max_parallel_workers_per_gather 2, jit off,
`force_custom_plan`; the settings were not changed). **No candidate qualifies**: no tier set and no variant passes the decision-rule (c) read limits on all eight
cases in both zones, so the full exactness pass A at 0.5 scale was not run (it is run only for a tier set that passes (c)). The closest, 6HQ with the v2m shape and
the extended-statistics lever, passes seven of the eight cases and misses **admin 90d** (projected 0.83 s at UTC, within the 1.0 s limit; **2.41 s at Asia/Kolkata**).

The projection caveat of round 1 holds unchanged (x 2 overstates the 7d and 30d cases whose fleet data is already full scale at 0.5, and is right for 90d).

#### Why a second shape, and what changed

Round 1's reviewers expected the statement shape, not the rollup itself, to dominate: the segments came from a plpgsql SRF behind a fence that the planner
estimates at 1000 rows, the Codex tier rows were joined `sel x seg x rollup` for all pairs at once, the Codex grouping ran over all pairs and spilled at 4 MB,
the rollup tables had never been analyzed, and every segment was probed per pair. v2 (`v2.sql`) changes exactly those:

1. **Segments are parameters.** The statement takes arrays, as the Go segmenter would pass them, computed OUTSIDE the timed statement (`m2.seg_arrays` calls the
   SQL segmenter `m0.segments` and returns the arrays; `m2.mk_args` renders them into the literal arguments of the EXECUTE). The oracle's `now`, `from`,
   `outside_before` and `starts` stay parameters; `ends` is not needed. Per tier `a<i>s`, `a<i>e` (and `a<i>o` in mode range) and for the raw segments `a0s`, `a0e`.
2. **One range read per pair and tier**, in a LATERAL under the kept pair (OFFSET 0 keeps it a per-pair read of the rollup primary key), in two modes:
   - **v2 (mode range, the specified shape)**: ONE index range scan over [first segment start, last segment end) of the tier; each grain is assigned to its segment with
     `width_bucket` over the tier's sorted segment starts plus an end check, the ord comes from the segment's ord array; grains outside every segment are discarded.
     The raw segments are read the same way (one scan, same assignment).
   - **v2m (mode ranges, a variant)**: the segmenter merges contiguous segments of one tier (across route buckets) into scan ranges; the LATERAL runs
     `unnest(range arrays) x one index range scan` per pair and the ord is `width_bucket(grain_start, starts)`; nothing is read and discarded. With one range per tier
     (UTC) it is the same scan as v2; with sparse segments (Kolkata: a 15 minute edge, an hour run and a 6 h run every day) it costs one probe per range instead of a scan of the
     whole interval.
3. **Aggregation per pair inside the LATERAL** (lever 1 style): tier rows and raw rows are unioned and grouped per (pair, window key, ord) there, so the outer plan sees one
   row per (pair, window, ord) and no all-pairs grouping. Raw rows go through the oracle's own expressions. cwt/cwr/cwm/windows (total over [from, now), `dense_rank`,
   `rnk <= 8`, `window_total`), the identity scan, the probes, the 200 cap, labels, aliases and the ORDER BY are the oracle's (the same template text).
4. **VACUUM (ANALYZE) of every rollup table after each pass** (`rollup.sql -v action=vacuum`), and one additional lever, measured separately: **extended statistics**
   (`CREATE STATISTICS ... (ndistinct, dependencies) ON user_id, <identity>` on every tier table, `-v action=stats`, "xs" below). The per-pair range reads are estimated as if
   user and identity were independent (about 50 times too few rows, e.g. 82 estimated against 4,235 read), which made the planner SORT for the per-pair aggregation; with the statistics it hashes.

The timing method is round 1's, unchanged (PREPAREd text of the statement itself, EXECUTE with literal arguments, `force_custom_plan`, REPEATABLE READ READ ONLY, rows to
`/dev/null`, work_mem 4MB, `statement_timeout` 600 s, `temp_file_limit` 5GB, 1 warm-up + 5 timed runs, combined = Claude + Codex of the same run), plus the strict readiness
assertion at the start and end of every session. "projected max x2" = 2 x the max of the 5 combined runs; a case passes only if both zones pass.

Reproduce (the stack and the migrated, 0.5-seeded `proto` database must exist; each command is behind a `diskcheck` where it is heavy):

```sh
export TMPDIR="$PWD/.uzi/scratch/tmp"; mkdir -p "$TMPDIR"
M=prds/4967-m0; P=$M/proto.sh
$M/m2_tierset.sh build HQ                       # install, pass, VACUUM (ANALYZE), assert ready, load v2 and v2m
$M/m2_run.sh cases range
$P diskcheck r2-oracle-cache 7.5 0.2            # a fresh diskcheck and the sampler before every heavy step (m2_run.sh oracle / check / time also run their own and fail closed)
$P sample r2-oracle-cache -- $M/m2_run.sh oracle   # once per database: cache the oracle results of the 14 equivalence cases, with their data fingerprint
$M/m2_tierset.sh measure HQ                     # equivalence check, timings (v2, v2m, v2m + xs), EXPLAIN of admin 90d / 30d
$M/m2_tierset.sh drop                           # drop the tier set, CHECKPOINT
$P dbs proto_small && $P migrate proto_small    # once, for the small-scale validation of the v2 functions
PROTO_DB=proto_small $M/v2_validate.sh HQ       # seed 0.02, strict-mode negative control, pass, compare A for v2 and v2m
python3 -I $M/m2_tables.py matrix               # the tables of this section
```

#### Correctness

- **Small scale (0.02), function wrappers, row order included**: `v2_validate.sh` for H, HQ and 6HQ, each for v2 and v2m (six candidates): `compare.sql` at the four default
  clocks, 336 of 336 comparisons per candidate, 0 errors, 0 differing rows, 0 failed fixture expectations (2,016 comparisons). Before each tier set the strict-mode negative
  control ran: with the rollup not ready the same compare ended in `COMPARE FAIL` (psql exit 3), its failing rows naming "refusing the oracle fallback". The negative controls of the
  harness (`negctl.sql`) were re-run after the edit: reversed order 30,756, outside count 0 6,072, identity-only key 24,369 differing rows (the earlier numbers), all `COMPARE FAIL`.
- **0.5 scale, the statements themselves** (`m2_run.sh check`): for each of the six candidates the PREPAREd v2 statement and the oracle statement were each materialised with
  `CREATE TABLE ... AS EXECUTE` plus an identity column that records the output position, and compared with `EXCEPT ALL` in both directions over every column INCLUDING the
  position, at 14 cases x both providers: admin 90d UTC, admin 90d Kolkata, admin 30d Kolkata, owner evid-0002 7d UTC, owner evid-0001 window=all Kolkata, all-users window=all UTC,
  owner evid-0060 window=all Kathmandu, each at now 12:00:00Z and 11:52:30Z. **28 of 28 checks per candidate, 0 / 0, non-empty results** (admin Claude 200 rows, Codex 799 to 802
  rows). The oracle results were materialised once (`m2_run.sh oracle`, 28 tables `m2.o_*`, 7 m 45 s) and reused for every candidate (the sample tables are not written between;
  only `m0r` is). A negative control of the method (the cached oracle copy with its output positions reversed) differs in 798 / 798 rows at every run, so a row-order difference is
  detected. The checks of v2 and v2m ran before the extended statistics were created; the statistics change plans, not statement text (the timing sessions assert readiness only).
- Pass A (the full `compare.sql` at 0.5 scale, four clocks) was not run: no candidate passes (c).

#### Timings

Projected max (x 2, seconds) per tier set and variant; `F` marks a value above its limit (limits: admin 7d 3.34, admin 30d 2.15, admin 90d 1.0, admin `window=all` 60, owner 7d 3.56,
owner 30d 3.13, owner 90d 3.14, owner `window=all` 2.64). The "worst owner case" column is the largest projected max over the four owner cases and both zones (all pass with a wide margin
for every variant).

| tier set | variant | 7d UTC | 7d Kol | 30d UTC | 30d Kol | 90d UTC | 90d Kol | all UTC | all Kol | worst owner case (projected max) | all 8 cases pass |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| H | v2 (range) | 0.48 | 2.66 | 2.30 F | 21.62 F | 3.64 F | 32.96 F | 2.72 | 26.88 | 0.84 (owner0002-90d Kol) | no |
| H | v2m (ranges) | 0.46 | 0.96 | 2.23 F | 4.62 F | 3.48 F | 7.36 F | 2.55 | 3.11 | 0.17 (owner0002-90d Kol) | no |
| H | v2m + xs | 0.33 | 0.82 | 1.46 | 3.87 F | 2.21 F | 6.05 F | 1.76 | 2.31 | 0.15 (owner0002-90d Kol) | no |
| HQ | v2 (range) | 0.55 | 1.05 | 2.33 F | 4.67 F | 3.63 F | 7.41 F | 2.73 | 5.85 | 0.26 (owner0001-all Kol) | no |
| HQ | v2m (ranges) | 0.46 | 0.58 | 2.19 F | 2.82 F | 3.47 F | 4.55 F | 2.54 | 2.75 | 0.15 (owner0001-all Kol) | no |
| HQ | v2m + xs | 0.33 | 0.46 | 1.46 | 1.93 | 2.21 F | 3.07 F | 1.71 | 1.94 | 0.10 (owner0001-all Kol) | no |
| 6HQ | v2 (range) | 0.21 | 0.93 | 0.68 | 4.09 F | 0.99 | 6.17 F | 0.54 | 4.65 | 0.19 (owner0001-all Kol) | no |
| 6HQ | v2m (ranges) | 0.20 | 0.41 | 0.67 | 1.92 | 1.00 F | 3.04 F | 0.51 | 0.88 | 0.10 (owner0002-90d Kol) | no |
| 6HQ | v2m + xs | 0.18 | 0.38 | 0.59 | 1.51 | 0.83 | 2.41 F | 0.37 | 0.68 | 0.08 (owner0002-90d Kol) | no |

Measured combined median (s), same layout (the five-run max is at most 1.22 times the median in every row, the largest ratio being 6HQ v2m + xs admin 7d Kolkata, 0.191 s against 0.157 s; the full per-row median and max are in the tables below and in
`.uzi/scratch/4967-proto/m2-R2-*.tsv`):

| tier set | variant | 7d UTC | 7d Kol | 30d UTC | 30d Kol | 90d UTC | 90d Kol | all UTC | all Kol | worst owner case (projected max) | all 8 cases pass |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| H | v2 (range) | 0.24 | 1.32 | 1.14 F | 10.63 F | 1.80 F | 16.12 F | 1.34 | 13.27 | 0.84 (owner0002-90d Kol) | no |
| H | v2m (ranges) | 0.23 | 0.44 | 1.09 F | 2.28 F | 1.72 F | 3.65 F | 1.27 | 1.55 | 0.17 (owner0002-90d Kol) | no |
| H | v2m + xs | 0.16 | 0.39 | 0.73 | 1.91 F | 1.10 F | 2.97 F | 0.87 | 1.14 | 0.15 (owner0002-90d Kol) | no |
| HQ | v2 (range) | 0.24 | 0.51 | 1.15 F | 2.32 F | 1.80 F | 3.69 F | 1.36 | 2.92 | 0.26 (owner0001-all Kol) | no |
| HQ | v2m (ranges) | 0.23 | 0.27 | 1.09 F | 1.38 F | 1.71 F | 2.26 F | 1.27 | 1.36 | 0.15 (owner0001-all Kol) | no |
| HQ | v2m + xs | 0.16 | 0.20 | 0.72 | 0.96 | 1.09 F | 1.51 F | 0.85 | 0.95 | 0.10 (owner0001-all Kol) | no |
| 6HQ | v2 (range) | 0.10 | 0.45 | 0.34 | 2.01 F | 0.50 | 3.07 F | 0.27 | 2.30 | 0.19 (owner0001-all Kol) | no |
| 6HQ | v2m (ranges) | 0.10 | 0.19 | 0.32 | 0.93 | 0.49 F | 1.51 F | 0.26 | 0.43 | 0.10 (owner0002-90d Kol) | no |
| 6HQ | v2m + xs | 0.09 | 0.16 | 0.28 | 0.74 | 0.41 | 1.20 F | 0.19 | 0.34 | 0.08 (owner0002-90d Kol) | no |

Round 1 for comparison (projected max, admin 90d UTC / Kolkata): H 5.76 / 9.92, HQ 5.69 / 6.82, 6HQ 4.69 / 9.10; admin 30d UTC / Kolkata: H 2.90 / 5.49, HQ 2.87 / 3.51, 6HQ 1.99 / 4.08.
Per provider, 6HQ admin 90d, medians: Claude UTC 0.263 s -> 0.044 s, Kolkata 1.773 s -> 0.290 s; Codex UTC 2.028 s -> 0.369 s, Kolkata 2.708 s -> 0.906 s (v2m + xs).

Reading of the matrix:
- **The statement shape mattered for Claude; for Codex it helped 6HQ and the extended statistics did the rest.** Claude admin 90d medians, shape alone (v2m, no statistics) against round 1: 4.7 to 9.1 times faster in every tier set and zone (H UTC 1.435 -> 0.158 s, H Kolkata 1.942 -> 0.411 s, 6HQ UTC 0.263 -> 0.049 s);
  the statistics add little for Claude (H Kolkata 0.411 -> 0.392 s). Codex admin 90d medians, round 1 -> v2m (shape alone) -> v2m + xs: **the shape alone made H and HQ slower** (H UTC 1.412 -> 1.551 -> 0.941 s; **H Kolkata 2.922 -> 3.239 -> 2.581 s**; HQ UTC 1.355 -> 1.553 -> 0.937 s; HQ Kolkata 1.703 -> 1.934 -> 1.202 s)
  and helped 6HQ (UTC 2.028 -> 0.445 -> 0.369 s; Kolkata 2.708 -> 1.210 -> 0.906 s). So the Codex gain over round 1 needs the extended statistics (1.1 times for H Kolkata, 1.4 times for HQ Kolkata) except for 6HQ, where the shape carries most of it (4.6 times at UTC); the Codex cost is
  the number of rollup rows read and aggregated, which the shape cannot change.
- **Mode range (the specified single scan) is bad wherever segments are sparse**: Kolkata with H reads the raw rows of the whole interval (admin 90d projected 32.96 s against 7.36 s for v2m), and with HQ and 6HQ the 15 minute and
  1 hour tiers are scanned in full (HQ 7.41 s, 6HQ 6.17 s against 4.55 s and 3.04 s). With UTC (one range per tier) the two modes are the same scan and the same speed. The merged scan ranges (v2m) are the better shape; a real
  segmenter would also coalesce ranges whose gap is cheaper to read than to probe (not tried).
- **Extended statistics** take the Codex statement down by 25 to 40 percent (H admin 90d UTC 1.551 -> 0.941 s, HQ Kolkata 1.934 -> 1.202 s, 6HQ Kolkata 1.210 -> 0.906 s) by changing Sort + GroupAggregate into HashAggregate in the per-pair LATERAL.
  It turns admin 30d from FAIL into pass for HQ (both zones) and for H at UTC.
- **Per case**, v2m + xs: owner evid-0002 7d / 30d / 90d and owner evid-0001 `window=all`: pass for H, HQ and 6HQ (largest projected max 0.15 s, 0.10 s, 0.08 s); admin 7d and admin `window=all`: pass for all three;
  admin 30d: pass for HQ and 6HQ, FAIL for H at Kolkata (3.87 s); **admin 90d: FAIL for H (2.21 / 6.05 s) and HQ (2.21 / 3.07 s), and for 6HQ at Kolkata (2.41 s); 6HQ at UTC passes (0.83 s, 17 percent under the limit;
  the same statement without the statistics measured 1.00 s)**. No variant passes admin 90d at Kolkata.

Full rows, v2m + extended statistics (measured median and max, projected max):

| candidate | case | zone | claude med | codex med | combined med (s) | combined max (s) | projected max x2 (s) | limit (s) | zone verdict | case verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| v2mH + xs | owner0002-7d | UTC | 0.008 | 0.012 | 0.019 | 0.019 | 0.039 | 3.56 | pass | pass |
| v2mH + xs | owner0002-7d | Asia/Kolkata | 0.008 | 0.015 | 0.023 | 0.024 | 0.048 | 3.56 | pass | pass |
| v2mH + xs | owner0002-30d | UTC | 0.009 | 0.021 | 0.030 | 0.030 | 0.060 | 3.13 | pass | pass |
| v2mH + xs | owner0002-30d | Asia/Kolkata | 0.011 | 0.042 | 0.053 | 0.055 | 0.109 | 3.13 | pass | pass |
| v2mH + xs | owner0002-90d | UTC | 0.010 | 0.026 | 0.036 | 0.036 | 0.072 | 3.14 | pass | pass |
| v2mH + xs | owner0002-90d | Asia/Kolkata | 0.014 | 0.058 | 0.072 | 0.073 | 0.145 | 3.14 | pass | pass |
| v2mH + xs | owner0001-all | UTC | 0.013 | 0.035 | 0.047 | 0.048 | 0.096 | 2.64 | pass | pass |
| v2mH + xs | owner0001-all | Asia/Kolkata | 0.014 | 0.043 | 0.058 | 0.059 | 0.119 | 2.64 | pass | pass |
| v2mH + xs | admin-7d | UTC | 0.028 | 0.137 | 0.165 | 0.166 | 0.333 | 3.34 | pass | pass |
| v2mH + xs | admin-7d | Asia/Kolkata | 0.057 | 0.338 | 0.394 | 0.410 | 0.820 | 3.34 | pass | pass |
| v2mH + xs | admin-30d | UTC | 0.114 | 0.616 | 0.730 | 0.732 | 1.465 | 2.15 | pass | FAIL |
| v2mH + xs | admin-30d | Asia/Kolkata | 0.248 | 1.666 | 1.910 | 1.937 | 3.874 | 2.15 | FAIL | FAIL |
| v2mH + xs | admin-90d | UTC | 0.163 | 0.941 | 1.099 | 1.106 | 2.212 | 1.0 | FAIL | FAIL |
| v2mH + xs | admin-90d | Asia/Kolkata | 0.392 | 2.581 | 2.968 | 3.027 | 6.055 | 1.0 | FAIL | FAIL |
| v2mH + xs | admin-all | UTC | 0.150 | 0.716 | 0.868 | 0.879 | 1.757 | 60.0 | pass | pass |
| v2mH + xs | admin-all | Asia/Kolkata | 0.195 | 0.952 | 1.144 | 1.153 | 2.305 | 60.0 | pass | pass |

| candidate | case | zone | claude med | codex med | combined med (s) | combined max (s) | projected max x2 (s) | limit (s) | zone verdict | case verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| v2mHQ + xs | owner0002-7d | UTC | 0.008 | 0.012 | 0.020 | 0.020 | 0.040 | 3.56 | pass | pass |
| v2mHQ + xs | owner0002-7d | Asia/Kolkata | 0.008 | 0.012 | 0.020 | 0.020 | 0.041 | 3.56 | pass | pass |
| v2mHQ + xs | owner0002-30d | UTC | 0.009 | 0.021 | 0.030 | 0.030 | 0.061 | 3.13 | pass | pass |
| v2mHQ + xs | owner0002-30d | Asia/Kolkata | 0.010 | 0.023 | 0.034 | 0.034 | 0.068 | 3.13 | pass | pass |
| v2mHQ + xs | owner0002-90d | UTC | 0.010 | 0.027 | 0.036 | 0.037 | 0.074 | 3.14 | pass | pass |
| v2mHQ + xs | owner0002-90d | Asia/Kolkata | 0.012 | 0.030 | 0.042 | 0.043 | 0.085 | 3.14 | pass | pass |
| v2mHQ + xs | owner0001-all | UTC | 0.013 | 0.035 | 0.048 | 0.049 | 0.097 | 2.64 | pass | pass |
| v2mHQ + xs | owner0001-all | Asia/Kolkata | 0.013 | 0.036 | 0.049 | 0.049 | 0.098 | 2.64 | pass | pass |
| v2mHQ + xs | admin-7d | UTC | 0.027 | 0.138 | 0.164 | 0.166 | 0.332 | 3.34 | pass | pass |
| v2mHQ + xs | admin-7d | Asia/Kolkata | 0.037 | 0.164 | 0.201 | 0.228 | 0.455 | 3.34 | pass | pass |
| v2mHQ + xs | admin-30d | UTC | 0.104 | 0.614 | 0.718 | 0.731 | 1.463 | 2.15 | pass | pass |
| v2mHQ + xs | admin-30d | Asia/Kolkata | 0.195 | 0.760 | 0.955 | 0.964 | 1.928 | 2.15 | pass | pass |
| v2mHQ + xs | admin-90d | UTC | 0.150 | 0.937 | 1.088 | 1.107 | 2.214 | 1.0 | FAIL | FAIL |
| v2mHQ + xs | admin-90d | Asia/Kolkata | 0.315 | 1.202 | 1.512 | 1.534 | 3.067 | 1.0 | FAIL | FAIL |
| v2mHQ + xs | admin-all | UTC | 0.137 | 0.715 | 0.851 | 0.855 | 1.709 | 60.0 | pass | pass |
| v2mHQ + xs | admin-all | Asia/Kolkata | 0.172 | 0.781 | 0.951 | 0.971 | 1.942 | 60.0 | pass | pass |

| candidate | case | zone | claude med | codex med | combined med (s) | combined max (s) | projected max x2 (s) | limit (s) | zone verdict | case verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| v2m6HQ + xs | owner0002-7d | UTC | 0.008 | 0.011 | 0.018 | 0.019 | 0.038 | 3.56 | pass | pass |
| v2m6HQ + xs | owner0002-7d | Asia/Kolkata | 0.008 | 0.012 | 0.020 | 0.020 | 0.040 | 3.56 | pass | pass |
| v2m6HQ + xs | owner0002-30d | UTC | 0.008 | 0.015 | 0.023 | 0.023 | 0.047 | 3.13 | pass | pass |
| v2m6HQ + xs | owner0002-30d | Asia/Kolkata | 0.010 | 0.019 | 0.029 | 0.030 | 0.059 | 3.13 | pass | pass |
| v2m6HQ + xs | owner0002-90d | UTC | 0.008 | 0.017 | 0.026 | 0.026 | 0.052 | 3.14 | pass | pass |
| v2m6HQ + xs | owner0002-90d | Asia/Kolkata | 0.012 | 0.026 | 0.038 | 0.039 | 0.078 | 3.14 | pass | pass |
| v2m6HQ + xs | owner0001-all | UTC | 0.009 | 0.017 | 0.026 | 0.026 | 0.053 | 2.64 | pass | pass |
| v2m6HQ + xs | owner0001-all | Asia/Kolkata | 0.010 | 0.019 | 0.029 | 0.029 | 0.059 | 2.64 | pass | pass |
| v2m6HQ + xs | admin-7d | UTC | 0.015 | 0.074 | 0.089 | 0.089 | 0.179 | 3.34 | pass | pass |
| v2m6HQ + xs | admin-7d | Asia/Kolkata | 0.033 | 0.121 | 0.157 | 0.191 | 0.381 | 3.34 | pass | pass |
| v2m6HQ + xs | admin-30d | UTC | 0.033 | 0.248 | 0.281 | 0.293 | 0.587 | 2.15 | pass | pass |
| v2m6HQ + xs | admin-30d | Asia/Kolkata | 0.167 | 0.569 | 0.737 | 0.757 | 1.514 | 2.15 | pass | pass |
| v2m6HQ + xs | admin-90d | UTC | 0.044 | 0.369 | 0.414 | 0.417 | 0.834 | 1.0 | pass | FAIL |
| v2m6HQ + xs | admin-90d | Asia/Kolkata | 0.290 | 0.906 | 1.195 | 1.203 | 2.406 | 1.0 | FAIL | FAIL |
| v2m6HQ + xs | admin-all | UTC | 0.031 | 0.155 | 0.186 | 0.187 | 0.374 | 60.0 | pass | pass |
| v2m6HQ + xs | admin-all | Asia/Kolkata | 0.088 | 0.249 | 0.337 | 0.342 | 0.684 | 60.0 | pass | pass |

#### EXPLAIN (ANALYZE, BUFFERS) summary

Plans of the v2m + xs statements at admin 90d and 30d, UTC and Asia/Kolkata, both providers, in the timing environment (work_mem 4MB, force_custom_plan, REPEATABLE READ READ ONLY), one run each;
EXPLAIN ANALYZE adds instrumentation overhead (the instrumented totals are 15 to 40 percent above the timed medians). `m2_plan_summary.py` (a second parser, since removed) and `m2_tables.py explain` produced the table; the one parser now is `m3_tables.py explain`, which `m2_tables.py explain` calls; "per-pair LATERAL" is the
HashAggregate / GroupAggregate of the per-pair subquery times its 200 loops. In the probes column the first number is index probes (loops), the second the rows they returned; the usage_samples entry with
about 206 probes and 0 rows is the identity scan's outside count, not a raw read.

| plan (v2m + xs, work_mem 4MB, instrumented) | total ms | per-pair LATERAL ms (share) | rest ms (outer windows, sorts, joins, identity scan) | rollup / raw index probes and rows read |
| --- | --- | --- | --- | --- |
| v2mH-admin-90d-UTC-claude | 229 | 213 (93%) | 17 | a 1h: 200 / 214,910; a usage_samples: 206 / 0 |
| v2mH-admin-90d-UTC-codex | 1193 | 920 (77%) | 273 | c 1h: 200 / 846,990; c usage_samples: 209 / 0 |
| v2mH-admin-90d-Kolkata-claude | 506 | 484 (96%) | 22 | a 1h: 18,000 / 205,920; a usage_samples: 18,206 / 107,460 |
| v2mH-admin-90d-Kolkata-codex | 3108 | 2829 (91%) | 279 | c 1h: 18,000 / 811,800; c usage_samples: 18,209 / 105,840 |
| v2mH-admin-30d-UTC-claude | 158 | 140 (89%) | 17 | a 1h: 200 / 140,194; a usage_samples: 206 / 0 |
| v2mH-admin-30d-UTC-codex | 783 | 601 (77%) | 183 | c 1h: 200 / 552,514; c usage_samples: 209 / 0 |
| v2mH-admin-30d-Kolkata-claude | 331 | 314 (95%) | 17 | a 1h: 6,000 / 135,420; a usage_samples: 6,206 / 70,080 |
| v2mH-admin-30d-Kolkata-codex | 2010 | 1826 (91%) | 184 | c 1h: 6,000 / 533,760; c usage_samples: 6,209 / 69,060 |
| v2mHQ-admin-90d-UTC-claude | 207 | 186 (90%) | 22 | a 1h: 200 / 214,910; a usage_samples: 206 / 0 |
| v2mHQ-admin-90d-UTC-codex | 1173 | 890 (76%) | 282 | c 1h: 200 / 846,990; c usage_samples: 209 / 0 |
| v2mHQ-admin-90d-Kolkata-claude | 410 | 388 (95%) | 22 | a 15m: 18,000 / 35,820; a 1h: 18,000 / 205,920; a usage_samples: 206 / 0 |
| v2mHQ-admin-90d-Kolkata-codex | 1476 | 1199 (81%) | 277 | c 15m: 18,000 / 141,120; c 1h: 18,000 / 811,800; c usage_samples: 209 / 0 |
| v2mHQ-admin-30d-UTC-claude | 146 | 127 (87%) | 19 | a 1h: 200 / 140,194; a usage_samples: 206 / 0 |
| v2mHQ-admin-30d-UTC-codex | 782 | 583 (74%) | 200 | c 1h: 200 / 552,514; c usage_samples: 209 / 0 |
| v2mHQ-admin-30d-Kolkata-claude | 255 | 237 (93%) | 18 | a 15m: 6,000 / 23,340; a 1h: 6,000 / 135,420; a usage_samples: 206 / 0 |
| v2mHQ-admin-30d-Kolkata-codex | 966 | 785 (81%) | 182 | c 15m: 6,000 / 92,040; c 1h: 6,000 / 533,760; c usage_samples: 209 / 0 |
| v2m6HQ-admin-90d-UTC-claude | 58 | 40 (70%) | 18 | a 6h: 200 / 35,824; a usage_samples: 206 / 0 |
| v2m6HQ-admin-90d-UTC-codex | 430 | 159 (37%) | 270 | c 6h: 200 / 141,316; c usage_samples: 209 / 0 |
| v2m6HQ-admin-90d-Kolkata-claude | 336 | 317 (94%) | 19 | a 15m: 18,000 / 35,820; a 1h: 18,000 / 44,820; a 6h: 18,000 / 26,820; a usage_samples: 206 / 0 |
| v2m6HQ-admin-90d-Kolkata-codex | 1077 | 799 (74%) | 278 | c 15m: 18,000 / 141,120; c 1h: 18,000 / 176,400; c 6h: 18,000 / 106,020; c usage_samples: 209 / 0 |
| v2m6HQ-admin-30d-UTC-claude | 48 | 31 (65%) | 17 | a 6h: 200 / 23,368; a usage_samples: 206 / 0 |
| v2m6HQ-admin-30d-UTC-codex | 292 | 108 (37%) | 185 | c 6h: 200 / 92,188; c usage_samples: 209 / 0 |
| v2m6HQ-admin-30d-Kolkata-claude | 204 | 187 (92%) | 16 | a 15m: 6,000 / 23,340; a 1h: 6,000 / 29,700; a 6h: 6,000 / 17,640; a usage_samples: 206 / 0 |
| v2m6HQ-admin-30d-Kolkata-codex | 672 | 493 (73%) | 179 | c 15m: 6,000 / 92,040; c 1h: 6,000 / 117,060; c 6h: 6,000 / 69,540; c usage_samples: 209 / 0 |

Which nodes dominate:
- **The per-pair LATERAL is 65 to 96 percent of every statement except the 6HQ Codex statements at UTC (37 percent).** Inside it the cost is rows times a per-row constant plus the probes: roughly 0.4 microseconds per row for the index scan (heap rows;
  `codex_1h` does not fit `shared_buffers`: a scan reads about 23,800 pages not found there, served by the OS cache or the device, not distinguished) and roughly 0.7 microseconds per row for the hash aggregation, plus 5 to 10 microseconds per range probe including its few rows
  (derived from the per-loop times of the plans). H at UTC reads 847k Codex rows for admin 90d (0.92 s of the 1.19 s plan); 6HQ at Kolkata reads 424k rows in 54,000 probes (0.80 s of 1.08 s). H at Kolkata runs 36,000 probes (18,000 on `codex_1h`, 18,000 on the raw table)
  and reads 812k hourly rows plus 106k raw rows that are expanded from jsonb: 2.83 s of 3.11 s.
- **The outer window pipeline is a fixed 0.27 to 0.28 s (0.18 to 0.20 s at 30d) for the Codex statement at admin scope**: the oracle's `cwt` / `cwr` / `cwm` / `windows` over 36,126 rows (200 pairs x about 180 window-bucket rows; in the H plans one of the
  sorts spills 3.9 MB at work_mem 4MB). With 6HQ at UTC it is 63 percent of the plan (0.27 s of 0.43 s); at full scale the row count doubles (90 days of fleet data instead of 45), so projected it is about 0.55 s of the 1.0 s limit on its own.
  The pipeline is the oracle's and was kept (the rank must be exact); restructuring it (rank the 800 distinct window keys instead of 36k rows) was not tried.
- The Claude statement is small (0.05 to 0.5 s instrumented) and 65 to 96 percent the per-pair LATERAL.
- A diagnostic, not in the tables: covering indexes on the six 6HQ tables (`INCLUDE` the payload columns, 580 MB) turned the rollup reads into index-only scans and took the instrumented 6HQ Kolkata admin 90d Codex plan from 1,077 to 932 ms
  (13 percent); they were dropped again. Not timed.

#### Disk checks and sampled peaks (round 2; `.uzi/scratch/4967-proto/disk.log`; every check passed, no `result=FAIL` line in the log)

Thresholds are max(20 GiB, estimate + 10 GiB reserve, shared filesystems summed), as in round 1. Estimates: small database 1.5 / 0.2, tier build 1.5 / 0.1, comparison and timing phases 7.5 / 0.2, covering-index diagnostic 1.5 / 0.1
(docker / scratch GiB). `temp_file_limit` 1GB on the passes, 5GB on the equivalence checks, timings and EXPLAIN. The small-scale validations (`d1b-*` and `v2v-*` phases, 28 of them, 0.02 scale in `proto_small`) also all passed and are not repeated here.
The lowest docker-side free space read at a check was 22.08 GiB (6HQ installed). The oracle cache, with `work_mem` 256MB, peaked at 1.50 GiB of `pgsql_tmp`.

Corrections to the first version of this table: **`r2-HQ-build` EXCEEDED its estimate** (docker peak 1.67 GiB against the 1.5 GiB passed to `diskcheck`; it did not matter against the 20 GiB floor, but the estimate was wrong, and the other builds peaked at 0.23 (H), 1.19 (6HQ round 2), 1.19 and 0.73 (round 3 6HQ, 6H30) GiB); and the sampled sub-steps `r2-small-migrate`, `r2-H-vacuum`, `r2-HQ-vacuum`, `r2-HQ-stats`, `r2-6HQ-vacuum` and
`r2-6HQ-stats` were omitted (added above; they have no check line of their own). `disk.log` holds no `r2-H-stats` line: the H statistics step ran without a sampler. **Estimates are guesses made before a phase and are not a basis for full-scale planning: any full-scale disk estimate
for the PRD or the maintenance dispatch must be derived from the measured peaks in these tables (docker peak, `pgsql_tmp` peak, temp_bytes), scaled from 0.5 with the row counts, not from the estimates.**

| phase | docker/scratch est (GiB) | reserve | threshold (GiB) | free before docker/scratch (GiB) | result | wall s | peak pgsql_tmp (GiB) | docker peak use (GiB) | scratch peak use (MiB) | temp_bytes delta cumulative (GiB) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| r2-small-db | 1.5 / 0.2 | 10 | 20.000 | 23.43 / 42.90 | OK | - | - | - | - | - |
| r2-small-migrate | - / - | - | - | - / - | (no check line) | 7 | 0.00 | 0.01 | 52.4 | 0.00 |
| r2-H-build | 1.5 / 0.1 | 10 | 20.000 | 23.80 / 42.24 | OK | 204 | 0.00 | 0.23 | 1.7 | 0.00 |
| r2-H-vacuum | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 0.0 | 0.00 |
| r2-oracle-cache | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 463 | 1.50 | 1.50 | 1.3 | 10.78 |
| r2-H-eq-range | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 64 | 0.00 | 0.00 | 0.3 | 0.00 |
| r2-H-v2H-timing | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 291 | 0.00 | 0.00 | 2.6 | 0.04 |
| r2-H-eq-ranges | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 21 | 0.00 | 0.00 | 0.2 | 0.00 |
| r2-H-v2mH-timing | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 84 | 0.00 | 0.00 | 1.7 | 0.04 |
| r2-H-v2mH-xs-timing | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 65 | 0.00 | 0.00 | 0.8 | 0.04 |
| r2-HQ-build | 1.5 / 0.1 | 10 | 20.000 | 23.80 / 42.75 | OK | 409 | 0.00 | **1.67** | 0.5 | 0.00 |
| r2-HQ-vacuum | - / - | - | - | - / - | (no check line) | 7 | 0.00 | 0.02 | 0.1 | 0.00 |
| r2-HQ-eq-range | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 22 | 0.00 | 0.00 | 0.2 | 0.00 |
| r2-HQ-time-range | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 94 | 0.00 | 0.00 | 1.4 | 0.04 |
| r2-HQ-eq-ranges | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 17 | 0.00 | 0.00 | 0.2 | 0.00 |
| r2-HQ-time-ranges | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 68 | 0.00 | 0.00 | 1.0 | 0.04 |
| r2-HQ-stats | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 0.1 | 0.00 |
| r2-HQ-time-xs | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 48 | 0.00 | 0.00 | 1.8 | 0.04 |
| r2-HQ-explain | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.74 | OK | - | - | - | - | - |
| r2-6HQ-build | 1.5 / 0.1 | 10 | 20.000 | 23.27 / 42.75 | OK | 551 | 0.00 | 1.19 | 134.8 | 0.00 |
| r2-6HQ-vacuum | - / - | - | - | - / - | (no check line) | 7 | 0.00 | 0.02 | 0.0 | 0.00 |
| r2-6HQ-eq-range | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.68 | OK | 19 | 0.00 | 0.00 | 7.7 | 0.00 |
| r2-6HQ-time-range | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.66 | OK | 75 | 0.00 | 0.00 | 3.9 | 0.04 |
| r2-6HQ-eq-ranges | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.68 | OK | 12 | 0.00 | 0.00 | 0.0 | 0.00 |
| r2-6HQ-time-ranges | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.68 | OK | 48 | 0.00 | 0.00 | 16.6 | 0.04 |
| r2-6HQ-stats | - / - | - | - | - / - | (no check line) | 3 | 0.00 | 0.00 | 0.0 | 0.00 |
| r2-6HQ-time-xs | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.68 | OK | 29 | 0.00 | 0.00 | 0.9 | 0.04 |
| r2-6HQ-explain | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.67 | OK | - | - | - | - | - |
| r2-6HQ-cover | 1.5 / 0.1 | 10 | 20.000 | 22.08 / 42.66 | OK | 13 | 0.32 | 0.78 | 1.8 | 0.32 |
| r2-final | 0.1 / 0.1 | 10 | 20.000 | 23.27 / 42.67 | OK | - | - | - | - | - |

#### Timeouts and unknown outcomes

- Timeouts (57014), lock timeouts (55P03), cancellations, 53400 (temp_file_limit): none in any timed or checked statement or in the passes; the longest timed statement run was 11.9 s (Codex, v2 H admin 90d Kolkata, the single-scan shape; 16.5 s combined).
- Unknown outcomes: none. Attempts that produced no numbers (no statement ran or the setup was wrong, all fixed before the recorded runs): the first equivalence run failed at PREPARE (`m2.to_stmt` numbered the RETURNS TABLE
  columns as parameters; fixed to the input arguments); the first `v2_validate.sh H` compare ran on a `proto_small` that an earlier trigger path had modified (63 failed fixture expectations, 0 differing rows; the script now reseeds).

#### Review fixes of the prototype tooling (disposition)

| id | fix | verified |
| --- | --- | --- |
| SF-1 / S-b | `m0r.pass` raises (0A000) at the top of every chunk transaction unless `transaction_isolation` is `read committed` (before anything is read or written) | `trigger_path.sql` step 8: `SET default_transaction_isolation = 'repeatable read'; CALL m0r.pass('anthropic')` fails with "requires READ COMMITTED chunk transactions, got repeatable read", state still ready, rollups still clean; ran in `d1b_validate.sh H` at 0.02 |
| SF-3 / S-a | strict mode: `m0.require_ready = on` makes the wrappers RAISE when the rollup is not ready; set by `compare.sql` and the m2 timing sessions; `m0.assert_ready()` asserts both providers ready and not poisoned before compare A, before and after compare B and in `trigger_path.sql` (start, end) | negative control: with the rollup not ready, compare of v2 ends `COMPARE FAIL` (rc 3) with the refusal message, for all three tier sets; positive: every compare A and B ran after the assertion |
| SF-2 | `proto.sh create`: an unreadable label inspect of the just-created volume (empty answer) goes to `leave_unknown` (exit 5, record and objects kept), not "foreign collision" | a copy of `proto.sh` in a scratch tree with a fake `docker` whose `volume inspect --format` fails: exit 5, the "unknown state" message, record kept |
| N-c | `proto.sh sample`: a `temp_bytes` reading counts only if it is a non-negative integer; an unreadable one makes `temp_bytes_delta_cumulative_B=unreadable`, never 0 (`m1_disk_table.py` prints it as is) | the same scratch tree with a fake `docker` answering `garbage` gave `unreadable`, an answering `1000` gave `0` |
| N-e | stale usage comments fixed: `candidate.sql` (`-v ON_ERROR_STOP=1`, `nows` / `expect` / `relaxed`, no `now`) and `trigger_path.sql` (compare B command, `nows=...,... expect=168 relaxed=1`) | read |
| N-g | `negctl.sql` negident checks each of its two replacements separately | the DO block ran in `proto_small` (three controls created) and all three controls still end in `COMPARE FAIL` with the earlier counts |
| (also) | `d1b_validate.sh`: `PROTO_DB` selects the database and the script refuses to reseed one that holds more than 100,000 Claude sample rows; VACUUM (ANALYZE) after the pass and after the trigger path; `proto.sh dbs [db...]` | ran `d1b_validate.sh H` on `proto_small`: segmenter 516 scenarios, compare A 336 of 336, trigger path 13 steps + the fail-closed pass, compare B 168 of 168 |

Which files round 2 measured. Commit `0630ed361` (2026-12-06T00:48:54Z) was made after the last round-2 measurement artifact (`m2-R2-6HQ-v2m-xs.tsv`, 00:42:34Z; the first was `m2-load-H-range.log`, 00:06:15Z). By file times: `proto.sh`, `compare.sql`, `templates.sql`, `candidate.sql`, `negctl.sql`, `trigger_path.sql`, `d1b_validate.sh`, `m1_report.py` and `m1_disk_table.py` were last
edited at 23:06Z to 23:19Z on 2026-12-05, before the first round-2 session, and are unchanged since; `m2_plan_summary.py` (00:43Z), `m2_tables.py` (00:45Z) and `m2_tierset.sh` (00:47Z) were edited AFTER the last timing (reporting tools and the phase driver; their content at the time of each session is not recorded), and `rollup.sql`, `m2_timing.sql`, `v2.sql`,
`m2_run.sh` and `v2_validate.sh` were edited again in round 3 (additive: two more tier sets, four tiers, the `rank` argument; the diff is in git between `0630ed361` and `985b62d43`), so their state during 00:06Z to 00:42Z is not separately provable. So `0630ed361` holds the round-2 measured files with these post-measurement edits (`m2_tierset.sh`, `m2_tables.py`, `m2_plan_summary.py`) and no way to show the rest are
byte-identical to what ran.

#### Left in place for the next dispatch (round 2)

The owned stack is up (`.uzi/scratch/4967-proto/resources.env`: container `cdr-4967-a712bb0b-ea1470b4`, volume `cdr-4967-a712bb0b-ea1470b4-data`); database `proto` seeded at 0.5 (2484 MB), NO tier set installed
(`m0r` dropped after 6HQ, CHECKPOINT run), no covering index left. In `proto`: the `m0`, `m1` and `m2` functions and tables (`m2.o_*` the 28 cached oracle results, `m2.tcase`, `m2.eq`), the candidate functions
`m0."H_*"`, `"HQ_*"`, `"6HQ_*"`, `m0."v2*"`, `m0."v2m*"`, `m0.lever1_*`, `m0.oracle_*`; they are harmless but `m0.v2*` need a tier set with the same name installed to run. `proto_small` (scale 0.02, 129 MB) is also left for
validating edits to the scripts. Docker-side free space read 23.27 GiB at the last check.

### Round 3 (30 minute tier, outer ranking, covering indexes): the 0.5-scale measurement (informational; 2026-12-06, branch agent/issue-4967 on 0630ed361 plus the uncommitted prototype files)

One bounded round of further levers (maintainer decision of 2026-12-06; the decision rule and the gates are unchanged). A NEW owned stack (the round-2 one was torn down): container `cdr-4967-a712bb0b-3bba5f26`,
volume `cdr-4967-a712bb0b-3bba5f26-data`, postgres:18.7, same server settings, database `proto` migrated (573 migrations) and seeded at scale 0.5, now 2026-11-20T12:00:00Z (seed 270 s; 2,697,500 Claude and
2,697,553 Codex rows, the script's assertions passed; VACUUM (ANALYZE) at the end of the seed). Method, strict readiness mode (`m0.require_ready = on`, `m0.assert_ready()` at the start and end of every timing session and
equivalence run), work_mem 4MB, `force_custom_plan`, REPEATABLE READ READ ONLY, rows to /dev/null, 1 warm-up + 5 runs, literal parameters: all as in rounds 1 and 2. "Projected" is 2 x the measured combined max and is a screening
number only (the round-1 caveat on the 7d and 30d cases holds); measured and projected are reported separately below. **Result: no lever brings admin 90d at Asia/Kolkata within the limit; no candidate passes all eight cases.
Every candidate passes the same seven of eight (all but admin 90d), so by the stated rule the pass count ties.** The levers cut the failing case from a projected 2.43 s to 1.62 to 1.72 s against 1.0 s (measured combined max 1.22 s to 0.81 to
0.86 s, so it is below 1.0 s as measured, above it as projected).

Reproduce (the stack and the migrated `proto` database exist; every heavy phase is behind `proto.sh diskcheck` and wrapped in `proto.sh sample` inside `m3_tierset.sh`):

```sh
export TMPDIR="$PWD/.uzi/scratch/tmp"; mkdir -p "$TMPDIR"
M=prds/4967-m0; P=$M/proto.sh
$M/m3_tierset.sh build 6HQ        # install, pass, VACUUM (ANALYZE), load v2m6HQ (oracle outer ranking), v3k, v3p, v3q; cases for the installed set (6H30, 6H30Q the same way)
$P diskcheck r3-oracle-cache 7.5 0.2   # before every heavy step you run yourself (m3_tierset.sh and m2_run.sh also run their own diskcheck and fail closed)
$M/m3_tierset.sh oracle           # once per database: the cached oracle results of the 14 equivalence cases and their data fingerprint (m2.oracle_fp)
$M/m3_tierset.sh stats            # extended statistics (xs)
$M/m3_tierset.sh cover            # covering secondary indexes + VACUUM (ANALYZE)
$M/m3_tierset.sh eq v3q6HQ        # statement equivalence against the cached oracle, content and order, 14 cases x 2 providers
$M/m3_tierset.sh time R3-final-6HQ-v3q-xs-cov v3q6HQ      # eight cases x UTC, Asia/Kolkata
$M/m3_tierset.sh explain R3-final-6HQ-v3q-xs-cov v3q6HQ  # EXPLAIN (ANALYZE, BUFFERS) of admin 90d and 30d
$M/m3_tierset.sh best 6HQ v3q     # drop the other candidate functions, write r3_best_statements.sql, VACUUM (ANALYZE), assert ready, CHECKPOINT
PROTO_DB=proto_small V2V_VARIANTS="ranges:oracle ranges:keys ranges:pair ranges:pairk" $M/v2_validate.sh 6H30   # small-scale compare A (reseeds proto_small)
python3 -I $M/m3_tables.py matrix proj|max|med <tag>=<label> ...; python3 -I $M/m3_tables.py full <tag> <label>; python3 -I $M/m3_tables.py explain '<glob>'
```

#### Lever 1: a 30 minute tier (6H30 = 6h + 1h + 30m; 6H30Q = 6h + 1h + 30m + 15m)

`rollup.sql` `m0r.tiers_of` knows both sets (every tier divides the 1-day lock chunk and shares the 2000-01-01 origin); `v2.sql` and `m2_timing.sql` take four tiers (`m2.segarr_t` has `a4*`); `segtest.sql` covers five tier sets. The 15m tier of 6H30Q is read only for
:15/:45 zone offsets. The number of scan ranges per tier at admin 90d, now 12:00:00Z (from `m2.seg_arrays`, mode ranges; no build needed): UTC: one 6h range for all three sets and every other tier empty; Asia/Kolkata: 90 ranges of each of the three tiers for 6HQ and for 6H30 (and 6H30Q: the
4th tier is empty); Asia/Kathmandu: 6HQ and 6H30Q read 90 ranges of the 15m tier, **6H30 reads the :15/:45 edges raw (90 raw ranges)**. So at UTC and Kolkata 6H30Q is the same statement work as 6H30 (so it was not built at 0.5 scale, only validated at 0.02).

EXPLAIN (ANALYZE, BUFFERS) of the v2m + xs statements (round 2 shape, work_mem 4MB, force_custom_plan, one run each, instrumented so 15 to 40 percent above the timed medians) on 6HQ and 6H30, Codex. Per relation: index probes (loops) / rows returned. 6HQ round 2 (other stack) read about 424k Codex rows in 54,000 probes at
Kolkata admin 90d; this stack reproduces it (423,540 rows, 54,000 probes):

| plan | total ms | root buffers hit / read | per-pair LATERAL ms (share) | rest ms | per relation: probes / rows [heap fetches] |
| --- | --- | --- | --- | --- | --- |
| 6HQ-v2m-xs-admin-90d-Kolkata-codex | 1063 | 177,703 / 46,997 | 787 (74%) | 276 | c 15m: 18,000 / 141,120; c 1h: 18,000 / 176,400; c 6h: 18,000 / 106,020; c usage_samples: 209 / 0 |
| 6HQ-v2m-xs-admin-90d-UTC-codex | 484 | 12,482 / 4 | 205 (42%) | 280 | c 6h: 200 / 141,316; c usage_samples: 209 / 0 |
| 6H30-v2m-xs-admin-90d-Kolkata-codex | 1057 | 178,097 / 44,635 | 775 (73%) | 281 | c 1h: 18,000 / 176,400; c 30m: 18,000 / 70,560; c 6h: 18,000 / 106,020; c usage_samples: 209 / 0 |
| 6H30-v2m-xs-admin-90d-UTC-codex | 456 | 12,482 / 4 | 179 (39%) | 277 | c 6h: 200 / 141,316; c usage_samples: 209 / 0 |
| 6HQ-v2m-xs-admin-30d-Kolkata-codex | 674 | 59,948 / 31,833 | 494 (73%) | 180 | c 15m: 6,000 / 92,040; c 1h: 6,000 / 117,060; c 6h: 6,000 / 69,540; c usage_samples: 209 / 0 |
| 6H30-v2m-xs-admin-30d-Kolkata-codex | 664 | 60,364 / 30,201 | 478 (72%) | 187 | c 1h: 6,000 / 117,060; c 30m: 6,000 / 46,020; c 6h: 6,000 / 69,540; c usage_samples: 209 / 0 |

| Kolkata admin 90d | 6HQ | 6H30 | change |
| --- | --- | --- | --- |
| Codex rows read | 423,540 (15m 141,120 + 1h 176,400 + 6h 106,020) | 352,980 (30m 70,560 + 1h 176,400 + 6h 106,020) | -16.7 percent |
| Codex index probes | 54,000 | 54,000 | 0 |
| Codex buffers shared hit / read | 177,703 / 46,997 | 178,097 / 44,635 | +0.2 percent / -5.0 percent |
| Codex instrumented total | 1063 ms | 1057 ms | -0.6 percent |
| Codex measured combined median (Claude + Codex, v2m + xs) | 1.201 s | 1.176 s | -2 percent |
| Claude rows / probes / buffers hit / read | 107,460 / 54,000 / 174,153 / 19,689 | 89,640 / 54,000 / 180,151 / 13,436 | -16.6 percent / 0 / +3.4 percent / -31.8 percent |
| rollup size (both providers, 3 tiers) | 1220 MB | 748 MB | -39 percent |

UTC is identical by construction (one 6h range, 200 probes, 141,316 rows, 484 ms against 456 ms: run to run). **Finding: the 30m tier halves the finest grains and so removes 17 percent of the rows read at Kolkata, but not one probe, and not the buffers (hit +0.2 percent; read -5 percent); the time
effect is within run to run noise (3 percent).** The cost is the 54,000 probes (about 7 microseconds each, round 2) plus the rows; a tier of 30m instead of 15m does not change the number of ranges (one per tier and day). I therefore did **not** build on it as the base: the base stays 6HQ (it also keeps :15/:45 zones off the
raw rows without a fourth tier). 6H30 was nevertheless built, equivalence-checked and run through levers 2 and 3 to see whether the rows matter once those are in: they do not change the verdict (below, 6H30 + v3q + xs + cov projects 1.62 s against 1.68 s for 6HQ; the same case fails). 6H30 is the cheaper design to store and maintain (half the Codex fine-grain rows, 748 against 1220 MB) and
is the better pick if :15/:45 zones are accepted to read raw edges; that is the maintainer's call.

#### Lever 2: the outer ranking

The oracle ranks about 36,000 per-bucket rows (200 pairs x about 180 window-bucket rows) with three window passes and caps at `rnk <= 8` after; a fixed 0.27 s of the Codex statement at admin scope. Three restructurings, each with the oracle's output (`v2.sql`, templates `codex_shell_keys`, `codex_shell_pair`, `codex_shell_pairk`; the statement tail from `idents AS (` on is taken from the oracle's own template text):

- **v3k ("keys", as specified)**: `cwo` is MATERIALIZED; the total, the `dense_rank` (same ORDER BY: total DESC, wid COLLATE "C", slot COLLATE "C", w NULLS LAST) and `window_total` are computed over the distinct (pair, window key) rows (805 at admin 90d), `rnk <= 8` is then joined back to `cwo` for the per-bucket arrays (the join compares
  `(w IS NULL, COALESCE(w, 0))` so that it is hashable and NULL-safe).
- **v3p**: the oracle's ranking, but inside the per-pair LATERAL (about 180 rows per pair, sorts in memory); the outer plan sees only the `rnk <= 8` rows.
- **v3q ("pairk")**: per pair one row per window key (about 4) that carries the total and the per-bucket arrays (one grouped aggregate with `array_agg(... ORDER BY ord)`), then the `dense_rank` and `window_total` over those rows inside the LATERAL, `rnk <= 8`. No join back, no per-bucket window pass. (The ranking is over the distinct keys, with the arrays carried along rather than joined back.)

6HQ + xs, Codex, EXPLAIN admin 90d (v2m = the round 2 statement; "rest" = everything outside the per-pair LATERAL):

| plan | total ms | root buffers hit / read | per-pair LATERAL ms (share) | rest ms | per relation: probes / rows [heap fetches] |
| --- | --- | --- | --- | --- | --- |
| 6HQ-v2m-xs-admin-90d-Kolkata-codex | 1063 | 177,703 / 46,997 | 787 (74%) | 276 | c 15m: 18,000 / 141,120; c 1h: 18,000 / 176,400; c 6h: 18,000 / 106,020; c usage_samples: 209 / 0 |
| 6HQ-v2m-xs-admin-90d-UTC-codex | 484 | 12,482 / 4 | 205 (42%) | 280 | c 6h: 200 / 141,316; c usage_samples: 209 / 0 |
| 6HQ-v3k-xs-admin-90d-Kolkata-codex | 1033 | 177,706 / 46,994 | 777 (75%) | 256 | c 15m: 18,000 / 141,120; c 1h: 18,000 / 176,400; c 6h: 18,000 / 106,020; c usage_samples: 209 / 0 |
| 6HQ-v3k-xs-admin-90d-UTC-codex | 425 | 9,140 / 4 | 162 (38%) | 263 | c 6h: 200 / 141,316; c usage_samples: 209 / 0 |
| 6HQ-v3p-xs-admin-90d-Kolkata-codex | 992 | 174,378 / 46,983 | 973 (98%) | 20 | c 15m: 18,000 / 141,120; c 1h: 18,000 / 176,400; c 6h: 18,000 / 106,020; c usage_samples: 209 / 0 |
| 6HQ-v3p-xs-admin-90d-UTC-codex | 354 | 9,143 / 4 | 340 (96%) | 14 | c 6h: 200 / 141,316; c usage_samples: 209 / 0 |
| 6HQ-v3q-xs-admin-90d-Kolkata-codex | 856 | 174,378 / 46,983 | 833 (97%) | 23 | c 15m: 18,000 / 141,120; c 1h: 18,000 / 176,400; c 6h: 18,000 / 106,020; c usage_samples: 209 / 0 |
| 6HQ-v3q-xs-admin-90d-UTC-codex | 237 | 9,143 / 4 | 221 (93%) | 16 | c 6h: 200 / 141,316; c usage_samples: 209 / 0 |

Why v3k gains little: the planner estimates the join back at one row and chooses a merge join on (user, identity) only, with the window-key columns as a join filter (108,726 rows removed by the filter) and a 4 MB external sort of the 144,837 rows on the other side; the cost of the three window passes is replaced by the cost of the join. v3p removes the outer pipeline (rest 276 to 20 ms at Kolkata) but its three per-pair sorts raise the LATERAL (787 to 973 ms). v3q needs one sort per pair and
moves the whole thing into the LATERAL: rest 276 to 23 ms at Kolkata and 280 to 16 ms at UTC, LATERAL +46 ms and +16 ms, total instrumented 1063 to 856 ms (-19 percent) and 484 to 237 ms (-51 percent). Timed (6HQ + xs, combined median admin 90d UTC / Kolkata): v2m 0.421 / 1.201 s, v3k 0.402 / 1.164, v3p 0.343 / 1.127, v3q 0.253 / 1.014. Equivalence at 0.5 scale: 28 of 28 for v2m, v3k, v3p, v3q on 6HQ (below).
At full scale the row count of this pipeline doubles, so the round-2 estimate of 0.55 s on its own is what v3q removes.

#### Lever 3: covering rollup indexes

`rollup.sql -v action=cover`: one covering secondary index per tier table, key (user, identity, grain_start), INCLUDE every column the readers use (Claude: samples, five_n, five_max, seven_n, seven_max; Codex: window_id, slot, window_seconds_null, window_seconds, samples, reported, max_used, approx), then VACUUM (ANALYZE) so the visibility map is set
(every page all-visible after the vacuum; build 10 s, 577 MB for the six indexes: codex 15m 373, 1h 93, 6h 16 MB; Claude 74, 18, 3 MB). The reads become Index Only Scans with 0 heap fetches. Realised in a product as a covering primary key (`PRIMARY KEY (...) INCLUDE (...)`) the read effect should be the same and the secondary index would not exist; I measured the secondary index (no rebuild of the tier) and did NOT measure the write cost of either (the maintenance dispatch does): the increment upserts update existing rows, which clear
the visibility-map bits of the touched pages, so the index-only benefit depends on vacuum keeping up in production; this is not measured here.

6HQ + xs + v3q, EXPLAIN admin 90d, before and after the covering indexes (both providers):

| plan | total ms | root buffers hit / read | per-pair LATERAL ms (share) | rest ms | per relation: probes / rows [heap fetches] |
| --- | --- | --- | --- | --- | --- |
| 6HQ-v3q-xs-admin-90d-Kolkata-claude | 336 | 174,153 / 19,689 | 317 (94%) | 19 | a 15m: 18,000 / 35,820; a 1h: 18,000 / 44,820; a 6h: 18,000 / 26,820; a usage_samples: 206 / 0 |
| 6HQ-v3q-xs-admin-90d-Kolkata-codex | 856 | 174,378 / 46,983 | 833 (97%) | 23 | c 15m: 18,000 / 141,120; c 1h: 18,000 / 176,400; c 6h: 18,000 / 106,020; c usage_samples: 209 / 0 |
| 6HQ-v3q-xs-admin-90d-UTC-claude | 57 | 4,362 / 443 | 40 (70%) | 17 | a 6h: 200 / 35,824; a usage_samples: 206 / 0 |
| 6HQ-v3q-xs-admin-90d-UTC-codex | 237 | 9,143 / 4 | 221 (93%) | 16 | c 6h: 200 / 141,316; c usage_samples: 209 / 0 |
| 6HQ-v3q-xs-cov-admin-90d-Kolkata-claude | 249 | 157,196 / 8,413 | 232 (93%) | 17 | a 15m: 18,000 / 35,820 [0]; a 1h: 18,000 / 44,820 [0]; a 6h: 18,000 / 26,820 [0]; a usage_samples: 206 / 0 |
| 6HQ-v3q-xs-cov-admin-90d-Kolkata-codex | 697 | 186,355 / 21,123 | 678 (97%) | 19 | c 15m: 18,000 / 141,120 [0]; c 1h: 18,000 / 176,400 [0]; c 6h: 18,000 / 106,020 [0]; c usage_samples: 209 / 0 |
| 6HQ-v3q-xs-cov-admin-90d-UTC-claude | 53 | 4,203 / 4 | 32 (61%) | 21 | a 6h: 200 / 35,824 [0]; a usage_samples: 206 / 0 |
| 6HQ-v3q-xs-cov-admin-90d-UTC-codex | 227 | 6,865 / 4 | 209 (92%) | 17 | c 6h: 200 / 141,316 [0]; c usage_samples: 209 / 0 |

Effect: Kolkata Codex 856 to 697 ms instrumented (-19 percent; shared reads 46,983 to 21,123), Kolkata Claude 336 to 249 ms (-26 percent; reads 19,689 to 8,413); UTC about 5 percent (reads 4 either way, the 6h tier fits `shared_buffers`). Timed combined median admin 90d UTC / Kolkata: v2m 0.421 / 1.201 s -> 0.401 / 0.959 (+cov); v3q 0.253 / 1.014 -> 0.248 / 0.828 (+cov). Statement texts do not change.

#### Equivalence (statement text against the oracle, content AND order)

- Small scale (0.02, `v2_validate.sh`, `compare.sql`, 14 calendars x 3 zones x 4 clocks x both providers, row order included): 336 of 336 comparisons, 0 errors, 0 differing rows, 0 failed fixture expectations for 6H30 with v2m, v3k and v3p; 6H30Q with v2m and v3k; 6HQ with v3q; each tier set preceded by the strict-mode negative control (rollup not ready: `COMPARE FAIL`, psql exit 3). The segmenter tiling test over five tier sets: 860 scenarios, 77,799 segments, no gap, no overlap, every probe instant covered exactly once. The harness negative controls (`negctl.sql`) were not re-run (compare.sql is unchanged).
- 0.5 scale (`m2_run.sh check` through `m3_tierset.sh eq`: both materialised with `CREATE TABLE ... AS EXECUTE` plus an output-position column, `EXCEPT ALL` both ways over every column including the position, 14 cases x both providers = 28 checks, non-empty results, each 0 / 0; the oracle results are the cached `m2.o_*` of this stack, the sample tables were not written since): **v2m, v3k, v3p, v3q on 6HQ; v2m and v3q on 6H30 (without and with the covering indexes); the final installed v3q6HQ with extended statistics and covering indexes: 28 of 28 each**. The order-reversed oracle copy differs in 798 of 798 rows at every run (the method detects a row-order difference). Not run with the covering index installed: the first-build 6HQ v2m and v3q timings (+cov); the final rebuilt installation is covered. Pass A (336 comparisons x four clocks at 0.5 scale) on the installed shape is recorded in "Pass A at 0.5 scale on the exact final shape" below.
  The **14 cases** of the 0.5-scale statement equivalence are NOT the eight timed cases: seven calendars, each at two clocks (12:00:00Z and 11:52:30Z, the second off the five-minute grid): admin 90d UTC, admin 90d Asia/Kolkata, admin 30d Asia/Kolkata, owner evid-0002 7d UTC, owner evid-0001 `window=all` Asia/Kolkata,
  all-users `window=all` UTC, owner evid-0060 `window=all` Asia/Kathmandu (`m2.build_eq`; ids `<calendar>_<hhmm>`), each for Claude and Codex = 28 checks. The timed case-zones that none of the 14 covers (admin 7d at both zones, admin 30d at UTC, admin `window=all` at Kolkata, owner evid-0002 7d at Kolkata and 30d and 90d at both zones, owner evid-0001 `window=all` at UTC) are covered by pass A only.

#### Timings (strict readiness, work_mem 4MB, 1 warm-up + 5 runs; xs = extended statistics, cov = covering indexes, v2m/v3k/v3p/v3q = the outer ranking)

Projected max (x 2, seconds; "F" = above the limit; limits: admin 7d 3.34, 30d 2.15, 90d 1.0, window=all 60; owner 7d 3.56, 30d 3.13, 90d 3.14, window=all 2.64). `final-6HQ-v3q-xs-cov` is the rebuilt, installed stack (the second 6HQ build); the rows above it were measured on the first 6HQ build and on the 6H30 build:

| candidate | 7d UTC | 7d Kol | 30d UTC | 30d Kol | 90d UTC | 90d Kol | all UTC | all Kol | worst owner case (projected max) | cases passing, projected (of 8) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 6HQ-v2m-xs | 0.18 | 0.34 | 0.59 | 1.48 | 0.85 | 2.43 F | 0.38 | 0.70 | 0.20 (owner0002-30d Kol) | 7 |
| 6HQ-v3k-xs | 0.17 | 0.34 | 0.54 | 1.44 | 0.81 | 2.35 F | 0.39 | 0.70 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3p-xs | 0.15 | 0.32 | 0.49 | 1.40 | 0.69 | 2.27 F | 0.35 | 0.66 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3q-xs | 0.12 | 0.29 | 0.37 | 1.27 | 0.52 | 2.07 F | 0.34 | 0.64 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v2m-xs-cov | 0.18 | 0.28 | 0.55 | 1.19 | 0.83 | 1.95 F | 0.37 | 0.56 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3q-xs-cov | 0.12 | 0.24 | 0.34 | 1.01 | 0.51 | 1.68 F | 0.30 | 0.50 | 0.06 (owner0002-90d Kol) | 7 |
| 6H30-v2m-xs | 0.19 | 0.34 | 0.59 | 1.51 | 0.87 | 2.36 F | 0.40 | 0.72 | 0.08 (owner0002-90d Kol) | 7 |
| 6H30-v3q-xs | 0.14 | 0.32 | 0.37 | 1.39 | 0.54 | 2.03 F | 0.33 | 0.68 | 0.08 (owner0002-30d Kol) | 7 |
| 6H30-v2m-xs-cov | 0.20 | 0.40 | 0.58 | 1.20 | 0.86 | 1.96 F | 0.37 | 0.57 | 0.08 (owner0002-30d Kol) | 7 |
| 6H30-v3q-xs-cov | 0.13 | 0.25 | 0.48 | 0.96 | 0.51 | 1.62 F | 0.32 | 0.52 | 0.07 (owner0002-90d Kol) | 7 |
| final-6HQ-v3q-xs-cov | 0.13 | 0.30 | 0.40 | 1.07 | 0.49 | 1.71 F | 0.30 | 0.50 | 0.07 (owner0002-90d Kol) | 7 |

Measured combined max (seconds, five runs, "F" only when the measured value itself is above the limit):

| candidate | 7d UTC | 7d Kol | 30d UTC | 30d Kol | 90d UTC | 90d Kol | all UTC | all Kol | worst owner case (projected max) | cases passing, projected (of 8) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 6HQ-v2m-xs | 0.09 | 0.17 | 0.29 | 0.74 | 0.42 | 1.22 F | 0.19 | 0.35 | 0.20 (owner0002-30d Kol) | 7 |
| 6HQ-v3k-xs | 0.09 | 0.17 | 0.27 | 0.72 | 0.41 | 1.17 F | 0.19 | 0.35 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3p-xs | 0.07 | 0.16 | 0.25 | 0.70 | 0.34 | 1.13 F | 0.17 | 0.33 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3q-xs | 0.06 | 0.14 | 0.19 | 0.64 | 0.26 | 1.03 F | 0.17 | 0.32 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v2m-xs-cov | 0.09 | 0.14 | 0.28 | 0.59 | 0.41 | 0.98 | 0.18 | 0.28 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3q-xs-cov | 0.06 | 0.12 | 0.17 | 0.50 | 0.26 | 0.84 | 0.15 | 0.25 | 0.06 (owner0002-90d Kol) | 7 |
| 6H30-v2m-xs | 0.09 | 0.17 | 0.30 | 0.75 | 0.44 | 1.18 F | 0.20 | 0.36 | 0.08 (owner0002-90d Kol) | 7 |
| 6H30-v3q-xs | 0.07 | 0.16 | 0.18 | 0.69 | 0.27 | 1.01 F | 0.16 | 0.34 | 0.08 (owner0002-30d Kol) | 7 |
| 6H30-v2m-xs-cov | 0.10 | 0.20 | 0.29 | 0.60 | 0.43 | 0.98 | 0.18 | 0.28 | 0.08 (owner0002-30d Kol) | 7 |
| 6H30-v3q-xs-cov | 0.07 | 0.13 | 0.24 | 0.48 | 0.25 | 0.81 | 0.16 | 0.26 | 0.07 (owner0002-90d Kol) | 7 |
| final-6HQ-v3q-xs-cov | 0.06 | 0.15 | 0.20 | 0.54 | 0.24 | 0.86 | 0.15 | 0.25 | 0.07 (owner0002-90d Kol) | 7 |

Measured combined median (seconds):

| candidate | 7d UTC | 7d Kol | 30d UTC | 30d Kol | 90d UTC | 90d Kol | all UTC | all Kol | worst owner case (projected max) | cases passing, projected (of 8) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 6HQ-v2m-xs | 0.09 | 0.15 | 0.28 | 0.74 | 0.42 | 1.20 F | 0.19 | 0.34 | 0.20 (owner0002-30d Kol) | 7 |
| 6HQ-v3k-xs | 0.09 | 0.15 | 0.26 | 0.72 | 0.40 | 1.16 F | 0.19 | 0.34 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3p-xs | 0.07 | 0.14 | 0.24 | 0.69 | 0.34 | 1.13 F | 0.17 | 0.32 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3q-xs | 0.06 | 0.13 | 0.18 | 0.63 | 0.25 | 1.01 F | 0.16 | 0.31 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v2m-xs-cov | 0.09 | 0.14 | 0.26 | 0.59 | 0.40 | 0.96 | 0.18 | 0.27 | 0.07 (owner0002-90d Kol) | 7 |
| 6HQ-v3q-xs-cov | 0.06 | 0.12 | 0.17 | 0.49 | 0.25 | 0.83 | 0.15 | 0.24 | 0.06 (owner0002-90d Kol) | 7 |
| 6H30-v2m-xs | 0.09 | 0.16 | 0.29 | 0.73 | 0.43 | 1.18 F | 0.19 | 0.35 | 0.08 (owner0002-90d Kol) | 7 |
| 6H30-v3q-xs | 0.07 | 0.13 | 0.18 | 0.63 | 0.27 | 1.00 F | 0.16 | 0.32 | 0.08 (owner0002-30d Kol) | 7 |
| 6H30-v2m-xs-cov | 0.09 | 0.14 | 0.28 | 0.59 | 0.42 | 0.96 | 0.18 | 0.28 | 0.08 (owner0002-30d Kol) | 7 |
| 6H30-v3q-xs-cov | 0.06 | 0.12 | 0.18 | 0.48 | 0.25 | 0.80 | 0.15 | 0.25 | 0.07 (owner0002-90d Kol) | 7 |
| final-6HQ-v3q-xs-cov | 0.06 | 0.13 | 0.18 | 0.51 | 0.24 | 0.85 | 0.15 | 0.25 | 0.07 (owner0002-90d Kol) | 7 |

All 16 case-zones of the installed candidate, measured and projected (v3q6HQ + xs + cov; the verdict is projected, a case passes only if both zones pass):

| candidate | case | zone | claude med | codex med | combined med (s) | combined max (s) | projected max x2 (s) | limit (s) | zone verdict | case verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| v3q6HQ + xs + cov | owner0002-7d | UTC | 0.008 | 0.010 | 0.018 | 0.020 | 0.039 | 3.56 | pass | pass |
| v3q6HQ + xs + cov | owner0002-7d | Asia/Kolkata | 0.008 | 0.011 | 0.020 | 0.021 | 0.041 | 3.56 | pass | pass |
| v3q6HQ + xs + cov | owner0002-30d | UTC | 0.009 | 0.013 | 0.022 | 0.024 | 0.047 | 3.13 | pass | pass |
| v3q6HQ + xs + cov | owner0002-30d | Asia/Kolkata | 0.011 | 0.018 | 0.029 | 0.031 | 0.061 | 3.13 | pass | pass |
| v3q6HQ + xs + cov | owner0002-90d | UTC | 0.009 | 0.014 | 0.023 | 0.023 | 0.047 | 3.14 | pass | pass |
| v3q6HQ + xs + cov | owner0002-90d | Asia/Kolkata | 0.012 | 0.022 | 0.034 | 0.037 | 0.075 | 3.14 | pass | pass |
| v3q6HQ + xs + cov | owner0001-all | UTC | 0.010 | 0.016 | 0.026 | 0.027 | 0.054 | 2.64 | pass | pass |
| v3q6HQ + xs + cov | owner0001-all | Asia/Kolkata | 0.011 | 0.017 | 0.028 | 0.030 | 0.059 | 2.64 | pass | pass |
| v3q6HQ + xs + cov | admin-7d | UTC | 0.016 | 0.047 | 0.063 | 0.064 | 0.127 | 3.34 | pass | pass |
| v3q6HQ + xs + cov | admin-7d | Asia/Kolkata | 0.035 | 0.096 | 0.129 | 0.150 | 0.299 | 3.34 | pass | pass |
| v3q6HQ + xs + cov | admin-30d | UTC | 0.034 | 0.142 | 0.176 | 0.198 | 0.396 | 2.15 | pass | pass |
| v3q6HQ + xs + cov | admin-30d | Asia/Kolkata | 0.128 | 0.381 | 0.510 | 0.536 | 1.073 | 2.15 | pass | pass |
| v3q6HQ + xs + cov | admin-90d | UTC | 0.044 | 0.200 | 0.244 | 0.244 | 0.488 | 1.0 | pass | FAIL |
| v3q6HQ + xs + cov | admin-90d | Asia/Kolkata | 0.233 | 0.617 | 0.852 | 0.857 | 1.715 | 1.0 | FAIL | FAIL |
| v3q6HQ + xs + cov | admin-all | UTC | 0.028 | 0.121 | 0.148 | 0.149 | 0.298 | 60.0 | pass | pass |
| v3q6HQ + xs + cov | admin-all | Asia/Kolkata | 0.063 | 0.184 | 0.247 | 0.248 | 0.496 | 60.0 | pass | pass |

Per case verdict (projected x 2, both zones): owner 7d, 30d, 90d and `window=all`: pass for every candidate (largest owner projection 0.20 s, 0.06 to 0.08 s for the v3q ones); admin 7d, admin 30d and admin `window=all`: pass for every candidate (30d at Kolkata 0.96 to 1.51 s against 2.15 s); **admin 90d: pass at UTC (0.49 to 0.87 s), FAIL at Kolkata for every candidate (1.62 to 2.43 s against 1.0 s)**,
so the case fails; 7 of 8 cases pass for all eleven rows.
The remaining admin 90d Kolkata cost, installed candidate, instrumented: Codex 735 ms of which the per-pair LATERAL is 714 ms (54,000 index probes and 423,540 rows, all index-only now), Claude 268 ms (54,000 probes, 107,460 rows). Untried levers that attack the probe count (out of this round): coalescing scan ranges whose gap is cheaper to read than to probe, a single table for all tiers, or a per-pair-per-day pre-aggregate.

#### Best candidate and what is installed

By the stated rule (passes most (c) cases; tie, fewest moving parts) the answer is a tie at 7 of 8 among all eleven rows, and the literal tie-break would pick the round-2 shape (6HQ, v2m, xs; the fewest parts). I name instead **v3q6HQ + extended statistics + covering indexes** as the best resulting candidate: it is the combination of the levers that each helped (outer ranking v3q -19 to -51 percent of the Codex plan, covering indexes -19 percent at Kolkata,
xs from round 2), it has the same seven passes, and among the 6HQ candidates it is the closest to the failing limit (projected 1.68 s on the first build and 1.72 s on the installed rebuild at Kolkata admin 90d; round-2 shape 2.43 s); 6H30 + v3q + xs + cov projects 1.62 s, within run to run noise of it, and is not preferred, because it did not clear the step 1 test (above). The maintainer can override the choice; the extra moving parts over the round-2 shape are two: the
rewritten Codex outer ranking (one template) and the covering indexes (an index per tier table; the write cost and the visibility-map upkeep are for the maintenance dispatch).

Installed on the stack (`.uzi/scratch/4967-proto/resources.env`): container `cdr-4967-a712bb0b-3bba5f26`, volume `cdr-4967-a712bb0b-3bba5f26-data`; database `proto` (0.5 scale, 4282 MB): tier set 6HQ installed (`m0r`: 1220 MB of tables, six `*_pair_st` extended statistics, six `*_cov` covering indexes), both providers ready and not poisoned (`m0.assert_ready()` passed), VACUUM (ANALYZE) done after the last write (every `m0r` table all-visible), CHECKPOINT done; only the candidate functions `m0.v3q6HQ_{owner,all}_{claude,codex}` and their `_core_` statements are left (all other round-2 and round-3 candidate functions dropped), plus `m0.oracle_*`, the cached oracle results `m2.o_*` (28), `m2.tcase` and `m2.eq` (built for 6HQ, mode ranges) and the helpers.
`proto_small` (0.02 scale, no tier set) and `proto_poison` (created, not migrated) also exist. The exact statement shape is in the files:

- `v2.sql`: `m2.gen(cand, set, mode, rank)` with mode `ranges` and rank `pairk` (template `codex_shell_pairk` for Codex; the Claude statement is the v2m shape: `claude_tier_ranges`, `claude_raw_ranges`, `claude_shell`), the head and tail from `templates.sql` (`head`, `claude_tail`, `codex_tail` from `idents AS (` on), the segment arrays from `m2.seg_arrays` (mode ranges).
- `rollup.sql`: tier set 6HQ (`m0r.tiers_of`), `-v action=stats` (extended statistics), `-v action=cover` (covering indexes), `-v action=vacuum`.
- `r3_best_statements.sql`: the generated texts of the four statements (`m2.to_stmt('v3q6HQ', scope, provider)`) with their parameter lists, as timed (apart from the trimmed trailing whitespace of six whitespace-only lines; no token changed).
- `m3_tierset.sh` (`build 6HQ`, `stats`, `cover`, `best 6HQ v3q`) reproduces the installed state; `m2_timing.sql` supplies the arguments.

#### Disk checks and sampled peaks (round 3; `.uzi/scratch/4967-proto/disk.log`; every check passed, no `result=FAIL` line; the run began at the 06:24Z `post-create` line)

Thresholds as before (max(20 GiB, estimate + 10 GiB reserve), shared filesystems summed); estimates: seed 6 / 0.2, small database 1.5 / 0.2, tier build 1.5 / 0.1, timing / comparison / EXPLAIN phases 7.5 / 0.2, covering-index build 4.5 / 0.1 (docker / scratch GiB). `temp_file_limit` 1GB on the passes, 5GB on the equivalence checks and timings, 2GB on EXPLAIN. The lowest docker-side free space read at a check
was 21.53 GiB (6HQ with the covering indexes). Phases that ran more than once (the 6HQ build and its vacuum twice, `r3-stats` and `r3-cover` three times: 6HQ, 6H30, the final 6HQ) show the first check and the last sampled run; rows without a check line are sampled sub-steps of a phase that was checked. The scratch peak column is the used-space growth of the scratch filesystem while the phase ran; other writers on that filesystem (for example the reviewers' exports) are not separated out, so values of hundreds of MiB (`r3-6HQ-build`, `v2v-6H30Q-strict`) are not attributed to the phase.

| phase | docker/scratch est (GiB) | reserve | threshold (GiB) | free before docker/scratch (GiB) | result | wall s | peak pgsql_tmp (GiB) | docker peak use (GiB) | scratch peak use (MiB) | temp_bytes delta cumulative (GiB) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| post-create | 0.5 / 0.1 | 10 | 20.000 | 26.83 / 44.78 | OK | - | - | - | - | - |
| seed | 6 / 0.2 | 10 | 20.000 | 26.79 / 44.78 | OK | 270 | 0.00 | 3.45 | 1.1 | 0.00 |
| r3-small-db | 1.5 / 0.2 | 10 | 20.000 | 23.43 / 45.04 | OK | - | - | - | - | - |
| v2v-6H30-seed | 1 / 0.1 | 10 | 20.000 | 23.41 / 45.04 | OK | - | - | - | - | - |
| v2v-6H30-install | 1.5 / 0.1 | 10 | 20.000 | 23.30 / 45.04 | OK | - | - | - | - | - |
| v2v-6H30-strict | - / - | - | - | - / - | (no check line) | 30 | 0.00 | 0.00 | 0.0 | 0.00 |
| v2v-6H30-pass | 0.3 / 0.1 | 10 | 20.000 | 23.30 / 45.04 | OK | - | - | - | - | - |
| v2v-6H30-v2m6H30 | 0.2 / 0.1 | 10 | 20.000 | 23.27 / 45.04 | OK | - | - | - | - | - |
| v2v-6H30-A-v2m6H30 | - / - | - | - | - / - | (no check line) | 114 | 0.00 | 0.00 | 0.2 | 0.00 |
| v2v-6H30-v3k6H30 | 0.2 / 0.1 | 10 | 20.000 | 23.27 / 45.04 | OK | - | - | - | - | - |
| v2v-6H30-A-v3k6H30 | - / - | - | - | - / - | (no check line) | 114 | 0.00 | 0.00 | 0.0 | 0.00 |
| v2v-6H30-v3p6H30 | 0.2 / 0.1 | 10 | 20.000 | 23.27 / 45.04 | OK | - | - | - | - | - |
| v2v-6H30-A-v3p6H30 | - / - | - | - | - / - | (no check line) | 119 | 0.00 | 0.00 | 0.0 | 0.00 |
| v2v-6H30Q-seed | 1 / 0.1 | 10 | 20.000 | 23.30 / 44.99 | OK | - | - | - | - | - |
| v2v-6H30Q-install | 1.5 / 0.1 | 10 | 20.000 | 23.30 / 44.60 | OK | - | - | - | - | - |
| v2v-6H30Q-strict | - / - | - | - | - / - | (no check line) | 31 | 0.00 | 0.00 | 1404.6 | 0.00 |
| v2v-6H30Q-pass | 0.3 / 0.1 | 10 | 20.000 | 23.30 / 43.22 | OK | - | - | - | - | - |
| v2v-6H30Q-v2m6H30Q | 0.2 / 0.1 | 10 | 20.000 | 23.23 / 43.22 | OK | - | - | - | - | - |
| v2v-6H30Q-A-v2m6H30Q | - / - | - | - | - / - | (no check line) | 114 | 0.00 | 0.00 | 1.2 | 0.00 |
| v2v-6H30Q-v3k6H30Q | 0.2 / 0.1 | 10 | 20.000 | 23.23 / 43.22 | OK | - | - | - | - | - |
| v2v-6H30Q-A-v3k6H30Q | - / - | - | - | - / - | (no check line) | 113 | 0.00 | 0.00 | 5.5 | 0.00 |
| r3-6HQ-build | 1.5 / 0.1 | 10 | 20.000 | 23.32 / 43.22 | OK | 557 | 0.00 | 1.19 | 1065.5 | 0.00 |
| r3-6HQ-vacuum | - / - | - | - | - / - | (no check line) | 7 | 0.00 | 0.02 | 0.0 | 0.00 |
| r3-oracle-cache | 7.5 / 0.2 | 10 | 20.000 | 22.11 / 42.77 | OK | 472 | 1.50 | 1.51 | 2.8 | 10.78 |
| r3-stats | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 3.1 | 0.00 |
| r3-eq-v2m6HQ | 7.5 / 0.2 | 10 | 20.000 | 22.09 / 42.77 | OK | 8 | 0.00 | 0.00 | 0.0 | 0.00 |
| r3-time-R3-6HQ-v2m-xs | 7.5 / 0.2 | 10 | 20.000 | 22.09 / 42.77 | OK | 29 | 0.00 | 0.00 | 1.3 | 0.04 |
| r3-explain-R3-6HQ-v2m-xs | 7.5 / 0.2 | 10 | 20.000 | 22.09 / 42.77 | OK | - | - | - | - | - |
| r3-eq-v3k6HQ | 7.5 / 0.2 | 10 | 20.000 | 22.09 / 43.22 | OK | 8 | 0.00 | 0.00 | 0.2 | 0.00 |
| r3-time-R3-6HQ-v3k-xs | 7.5 / 0.2 | 10 | 20.000 | 22.09 / 43.22 | OK | 29 | 0.01 | 0.00 | 0.9 | 0.09 |
| r3-explain-R3-6HQ-v3k-xs | 7.5 / 0.2 | 10 | 20.000 | 22.11 / 43.21 | OK | - | - | - | - | - |
| r3-eq-v3p6HQ | 7.5 / 0.2 | 10 | 20.000 | 22.11 / 43.21 | OK | 8 | 0.00 | 0.00 | 0.2 | 0.00 |
| r3-time-R3-6HQ-v3p-xs | 7.5 / 0.2 | 10 | 20.000 | 22.11 / 43.21 | OK | 28 | 0.00 | 0.00 | 1.0 | 0.00 |
| r3-explain-R3-6HQ-v3p-xs | 7.5 / 0.2 | 10 | 20.000 | 22.11 / 43.21 | OK | - | - | - | - | - |
| r3-eq-v3q6HQ | 7.5 / 0.2 | 10 | 20.000 | 22.11 / 42.77 | OK | 7 | 0.00 | 0.00 | 15.1 | 0.00 |
| r3-time-R3-6HQ-v3q-xs | 7.5 / 0.2 | 10 | 20.000 | 22.11 / 42.77 | OK | 26 | 0.00 | 0.00 | 1.2 | 0.00 |
| r3-explain-R3-6HQ-v3q-xs | 7.5 / 0.2 | 10 | 20.000 | 22.11 / 42.77 | OK | - | - | - | - | - |
| r3-cover | 4.5 / 0.1 | 10 | 20.000 | 22.11 / 42.77 | OK | 10 | 0.32 | 0.78 | 844.3 | 0.47 |
| r3-cover-vacuum | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 209.9 | 0.00 |
| r3-time-R3-6HQ-v2m-xs-cov | 7.5 / 0.2 | 10 | 20.000 | 21.54 / 42.77 | OK | 27 | 0.00 | 0.00 | 1.8 | 0.04 |
| r3-time-R3-6HQ-v3q-xs-cov | 7.5 / 0.2 | 10 | 20.000 | 21.54 / 42.77 | OK | 22 | 0.00 | 0.00 | 0.0 | 0.00 |
| r3-explain-R3-6HQ-v3q-xs-cov | 7.5 / 0.2 | 10 | 20.000 | 21.54 / 43.21 | OK | - | - | - | - | - |
| r3-6H30-build | 1.5 / 0.1 | 10 | 20.000 | 23.30 / 43.21 | OK | 502 | 0.00 | 0.73 | 273.6 | 0.00 |
| r3-6H30-vacuum | - / - | - | - | - / - | (no check line) | 5 | 0.00 | 0.00 | 1.0 | 0.00 |
| r3-eq-v2m6H30 | 7.5 / 0.2 | 10 | 20.000 | 22.57 / 43.19 | OK | 7 | 0.00 | 0.00 | 0.1 | 0.00 |
| r3-time-R3-6H30-v2m-xs | 7.5 / 0.2 | 10 | 20.000 | 22.57 / 43.19 | OK | 29 | 0.00 | 0.00 | 2.1 | 0.04 |
| r3-explain-R3-6H30-v2m-xs | 7.5 / 0.2 | 10 | 20.000 | 22.57 / 43.19 | OK | - | - | - | - | - |
| r3-eq-v3q6H30 | 7.5 / 0.2 | 10 | 20.000 | 22.57 / 43.19 | OK | 6 | 0.00 | 0.00 | 0.0 | 0.00 |
| r3-time-R3-6H30-v3q-xs | 7.5 / 0.2 | 10 | 20.000 | 22.57 / 43.19 | OK | 26 | 0.00 | 0.00 | 1.1 | 0.00 |
| r3-explain-R3-6H30-v3q-xs | 7.5 / 0.2 | 10 | 20.000 | 22.57 / 43.19 | OK | - | - | - | - | - |
| r3-time-R3-6H30-v2m-xs-cov | 7.5 / 0.2 | 10 | 20.000 | 22.22 / 43.19 | OK | 27 | 0.00 | 0.00 | 2.1 | 0.04 |
| r3-time-R3-6H30-v3q-xs-cov | 7.5 / 0.2 | 10 | 20.000 | 22.22 / 43.19 | OK | 22 | 0.00 | 0.00 | 1.8 | 0.00 |
| r3-explain-R3-6H30-v3q-xs-cov | 7.5 / 0.2 | 10 | 20.000 | 22.22 / 43.19 | OK | - | - | - | - | - |
| r3-time-R3-final-6HQ-v3q-xs-cov | 7.5 / 0.2 | 10 | 20.000 | 21.53 / 39.75 | OK | 24 | 0.00 | 0.00 | 107.5 | 0.00 |
| r3-explain-R3-final-6HQ-v3q-xs-cov | 7.5 / 0.2 | 10 | 20.000 | 21.53 / 39.42 | OK | - | - | - | - | - |
| r3-best-vacuum | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 0.0 | 0.00 |
| r3-final | 0.1 / 0.1 | 10 | 20.000 | 21.53 / 39.42 | OK | - | - | - | - | - |

#### Timeouts and unknown outcomes

- Timeouts (57014), lock timeouts (55P03), cancellations, 53400 (temp_file_limit): none in any timed statement, EXPLAIN, equivalence check or pass (searched the logs for the codes; no ERR row in any timing TSV); the longest timed statement run was 0.94 s combined (6H30 v2m + xs).
- Unknown outcomes: none. Attempts that produced no numbers: none (every script run in this round completed with exit status 0). One tooling surprise: the first `m3_tables.py explain` counted the identity scan's own Index Only Scans of the raw sample tables as raw reads of the candidate (824 probes, 618 rows); fixed to ignore them, as the round-2 summary did.

### Round 3 follow-up (m1, INFORMATIONAL; 2026-12-06 07:41Z to 08:37Z, branch agent/issue-4967 on 985b62d43 plus the uncommitted edits of this part)

Two things: the review fixes of the prototype tooling (table below) and the full exactness pass A at 0.5 scale on the candidate as installed (maintainer decision of 2026-12-06, item 3). Same stack as round 3 (container `cdr-4967-a712bb0b-3bba5f26`, database `proto`, 0.5 scale, now 2026-11-20T12:00:00Z). No timings were taken in this part.

Pass A ran although no candidate passes decision-rule (c) on all eight cases (admin 90d at Asia/Kolkata fails, see "Best candidate and what is installed"): the maintainer asked for the exactness evidence of the best candidate regardless, so that it exists whichever way the (c) question is decided. Round 1 ran pass A for H, HQ and 6HQ before strict mode existed; round 2 and round 3 ran none at 0.5 scale.

#### Pass A at 0.5 scale on the exact final shape

The candidate is `v3q6HQ` AS INSTALLED: the functions `m0.v3q6HQ_{owner,all}_{claude,codex}` and their `_core_` statements built at 07:32Z, NOT reloaded or regenerated for this run (`m4_passA.sh` loads only `oracle.sql`, `bounds.sql` and `compare.sql`). Tier set 6HQ, both providers `ready = true`, `poisoned = false`, six extended statistics, six valid covering indexes
(each asserted and logged before every session by `m4_passA.sh`; the same state and the same md5 of the eight installed function bodies were logged before clock 1 and after clock 4: `v3q6HQ_all_claude` 0e1a3375, `_all_codex` ef8d312d, `_core_all_claude` b67b57e1, `_core_all_codex` 4034449d, `_core_owner_claude` bb71b105, `_core_owner_codex` e3c1eb0d, `_owner_claude` 5bc3ccbf, `_owner_codex` 5c224b59).
Four psql sessions, one per default clock of `compare.sql` (`-v candidate=v3q6HQ -v nows=<clock> -v expect=84`): 14 calendars x 3 zones x 2 providers = 84 comparisons per clock, both sides in one `REPEATABLE READ READ ONLY` transaction per case, `EXCEPT ALL` both ways over every column including the output position (row order is part of every comparison), the oracle's own output
checked against the fixture expectations, strict mode (`m0.require_ready = on`: a wrapper that is not ready RAISES instead of running the oracle), `SET temp_file_limit = '5GB'`, `compare.sql`'s own `SET LOCAL work_mem = '256MB'`. A `proto.sh diskcheck` (7.5 / 0.2) before and `proto.sh sample` around each session; `m0.assert_ready()` before and after each.

| clock (UTC, 2026-11-20) | comparisons | errors | differing rows | failed fixture expectations | empty oracle results | wall s | peak pgsql_tmp (GiB) | verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 12:00:00 | 84 of 84 | 0 | 0 | 0 | 0 | 653 | 1.50 | COMPARE PASS |
| 11:52:30 (off the 5 minute grid) | 84 of 84 | 0 | 0 | 0 | 0 | 586 | 1.50 | COMPARE PASS |
| 09:37:30 (off grid, before samples that exist) | 84 of 84 | 0 | 0 | 0 | 0 | 572 | 1.51 | COMPARE PASS |
| 18:29:59 (after every sample, one second before Kolkata midnight) | 84 of 84 | 0 | 0 | 0 | 0 | 566 | 1.50 | COMPARE PASS |
| **total** | **336 of 336** | **0** | **0** | **0** | **0** | | | |

Scope of what this shows: exactness (content and row order) of the four statements as functions with the oracle's signature, in strict mode, against the oracle statements, at 0.5 scale, 14 calendars x 3 zones (UTC, Asia/Kolkata, Asia/Kathmandu) x 4 clocks x both providers. The sessions run at `work_mem` 256MB, as `compare.sql` does for the untimed materialisation, while the timings ran at the route's 4MB: the statement text and the arguments are the same, but the plans (hash against sort) can differ, and a result that depended on the plan would not be seen here (the ORDER BY is the oracle's; equality at 4MB was not tested). Passes A and B both ran at `work_mem` 256MB while the route uses 4MB. Results can differ between the two settings only if the oracle's `ORDER BY` has ties; the keys (Claude `user_id, ident`; Codex `user_id, ident, rnk`, with `rnk` a `dense_rank` over `(total DESC, wid, slot, w)`, so equal ranks mean equal `(wid, slot, w)` and the grouped output has one row per `(user_id, ident, rnk)`) form a unique key of the output, so no tie exists to order differently. This is an analytical argument read from `oracle.sql`, not a 4MB run.
Not covered: the maintenance paths at this scale (`trigger_path.sql` ran at 0.02 only), concurrent writers, a cold cache. Logs: `.uzi/scratch/4967-proto/m4-passA-v3q6HQ-c<1..4>.log` (and `.state-before.log`, `.state-after.log`); `grep` of those logs for 57014, 55P03, 53400 and "canceling" finds nothing.

#### Equivalence of the statements once more, with the fingerprint guard; order-capture calibration

- **The cache was rebuilt with a fingerprint.** The cache built in round 2 carried no record of the data it was computed from. `m2.fp_begin()` (the first statement of `m2.oracle_script()`) refuses to extend a cache that has no fingerprint or a different one, and `m2.fp_check()` (the last statement of `oracle_script`, and the first and last of every `m2.eq_script`) RAISEs on a mismatch, so `m2_run.sh check` exits non-zero. On the existing cache both raised ("holds 28 cached oracle results but no data fingerprint" /
  "no data fingerprint is stored"). The 28 tables were renamed `m2.old_o_*`, the cache was rebuilt by `m2_run.sh oracle` (481 s, peak `pgsql_tmp` 1.50 GiB; its first invocation cached all 28 and then exited 1 because of a bug in the script's own final `grep` (aligned psql output), which was fixed, and a second invocation cached 0 and confirmed the fingerprint), and the new tables were compared with the old ones
  (`EXCEPT ALL` both ways over every column including the output position): **28 tables, 8,082 rows each side, 0 differing rows**, so the round-2 and round-3 cached results were current. The old tables were then dropped. Fingerprint (taken 07:46:05Z, md5 `c94eafca99ade118e93e9af9012588b6`): `users` 53 rows, max xmin 1462, inserted 55, deleted 2; `user_secrets` 358 / 1871; `codex_provider_account` 187 / 1467;
  `codex_credential_state` 173 / 1872; `anthropic_usage_samples` 2,697,500 / 1868; `codex_usage_samples` 2,697,553 / 1870 (rows / max xmin; inserted = rows, no update, no delete for those). The fingerprint is the row count, `max(xmin)` and the `pg_stat_user_tables` counters `n_tup_ins`, `n_tup_upd`, `n_tup_del` of the six tables the oracle statements read. **What the fingerprint is and is not** (stated after the measurement): a QUIESCENCE HEURISTIC, not a snapshot proof. It is read statement by statement outside one snapshot, so it only means something when nothing writes the six compared tables between the moment the cache is built and the moment it is checked; that precondition held in every recorded run (no writer ran). A concurrent writer, or a change that restores the same counts, is not guaranteed to be seen. The exact method is a same-snapshot comparison (`compare.sql` evaluates the oracle and the candidate in one `REPEATABLE READ` transaction), which does not depend on this precondition.
  It fails closed: a crash or `pg_stat_reset` (the counters restart) or a `VACUUM FREEZE` (frozen tuples report xmin 2) would also mismatch.
- **Statement equivalence, 28 of 28** (`m3_tierset.sh eq v3q6HQ`, 07:54:50Z; the 14 cases above x both providers, content AND order, non-empty results, each 0 / 0; the Claude admin results 200 rows, the Codex ones 799 to 802): `EQSUMMARY cand=v3q6HQ equivalence_checks=28 failing=0 order_negative_control_detected=1 fingerprint_checks=2`, with `start FP ok c94eafca...` and `end FP ok c94eafca...` (same digest), the order-reversed oracle copy differing in 798 of 798 rows.
- **The guard works.** With the stored fingerprint altered (a `1` inserted into the `codex_usage_samples` row count; the original was saved and restored afterwards, `m2.fp_check()` ok again), `m2_run.sh check v3q6HQ` exited 1 with "the data changed since the oracle cache was built: stored ... / now ..." and printed no EQ line (`.uzi/scratch/4967-proto/m4-fp-tamper.log`).
- **Order-capture calibration** (`m2_run.sh calibrate [table]`, `m2.calibrate`). The check materialises each side with `CREATE TABLE ... AS EXECUTE` and adds the identity column by `ALTER TABLE ... ADD COLUMN ord ... GENERATED ALWAYS AS IDENTITY`, so `ord` is the HEAP order of the materialised rows; the existing negative control only reverses `ord` by an `UPDATE`. The calibration re-creates a cached oracle result with the same columns in a different HEAP order (`ORDER BY ord`, `ORDER BY ord DESC`, `ORDER BY random()`), adds the identity column the same way and compares with the original by `EXCEPT ALL` both ways over all columns including `ord`:

| cached result | rows | same order (`ORDER BY ord`) | reversed (`ORDER BY ord DESC`) | random order |
| --- | --- | --- | --- | --- |
| `m2.o_admin90_utc_1200_codex` | 799 | 0 / 0 differing | **798 / 798** (all but the middle row of an odd count) | 797 / 797 |
| `m2.o_admin30_kol_1152_claude` | 200 | 0 / 0 | **200 / 200** | 199 / 199 |
| `m2.o_own0002_7_utc_1200_claude` | 4 | 0 / 0 | 4 / 4 | 3 / 3 |

  The method therefore detects a full row-order difference introduced in the heap order (as a different `ORDER BY` of a candidate would produce), and a same-order copy gives exactly 0. What it does not test: that the oracle's own ORDER BY is total for every possible input (ties would let two executions of the SAME statement order differently); pass A and the 28 checks passed repeatedly, which is evidence, not a proof.

#### Review fixes of the prototype tooling (m1 follow-up, disposition)

| id | change | verified |
| --- | --- | --- |
| S-1 | README: `P2-H-verify5GB` was the second 53400 hit (the first at 1GB inside `P2-H`); the round-2 "statement shape" bullet separates the shape effect from the xs effect (Codex H admin 90d Kolkata: 2.922 s round 1, 3.239 s with the shape alone, 2.581 s with xs; the gain needs xs, for H and HQ) | the medians recomputed from `m1-P4-*.tsv` and `m2-R2-*.tsv` (the numbers are in the bullet) |
| S-2 | README: `r2-HQ-build` exceeded its estimate (1.67 against 1.5 GiB); the omitted `r2-small-migrate` and `r2-{H,HQ,6HQ}-vacuum`, `r2-{HQ,6HQ}-stats` sample rows added (there is no `r2-H-stats` line in `disk.log`); full-scale estimates must derive from the measured peaks | rows regenerated by `m1_disk_table.py` from `disk.log`; no `result=FAIL` line in `disk.log` |
| S-3 | README: round-1 pass A (all three tier sets) and the D1b HQ and 6HQ rows labelled "pre-strict-mode; readiness inferred (no writes between pass and compare)" | read |
| S-4 | `m2_timing.sql`: `m2.data_fp`, `m2.oracle_fp`, `m2.fp_begin`, `m2.fp_check`; `oracle_script` and `eq_script` call them; `m2_run.sh oracle` requires both fingerprint lines with one digest, `m2_run.sh check` requires two `FP ok` lines | the legacy cache refused; cache rebuilt; 28 of 28 with FP lines; the tampered fingerprint exited 1 (above) |
| S-5 | README Reproduce blocks: a `diskcheck` (and the sampler) before the oracle self-compare, `m2_run.sh oracle`, `m3_tierset.sh oracle`; `m2_run.sh oracle`, `check` and `time` run their own `diskcheck` (7.5 / 0.2) first and exit with its status (3 after the teardown) | `disk.log` lines `phase=m2run-oracle`, `m2run-check`, `m2run-time-<tag>` |
| S-6 | README "How round 1 was driven": the ad-hoc wrappers, the lever-4 index drivers (`run-p3a.sh`, `run-p3b.sh`), the round-2 cover driver (`r2_cover.sql`), `m3_ranges.sql`, copied unchanged into `prds/4967-m0/` (not committed by this part: the lead commits); `disk.log` records `P2-H-verify5GB` rc=0 although it hit 53400 (the wrapper's last command was `cat`; the outcome was read from the logs) | `shellcheck` clean on every file (the wrappers carry a directive for their as-run unquoted expansions) |
| S-7 | `m1_report.py` raises on an ERR row, a malformed row, a candidate without all eight cases in both zones, or a case-zone without runs 1 to 5 of both providers; `m2_run.sh time` exits non-zero on a failed psql, an ERR row or fewer than (runs + 1) x providers timed rows per case-zone (the ERR row is written, the other case-zones still run); `m2_tierset.sh` and `m3_tierset.sh` keep the status of the sampled command (no `\| grep` in front of it) and fail on a failed report | a TSV with an ERR row: `m1_report.py` exit 1; a TSV with 40 rows: exit 1 "lacks case-zones"; `m2_run.sh time` on one good case-zone: exit 0 (rows discarded); on a nonexistent case: exit 1; with `statement_timeout` 1ms (an INDUCED 57014, test only): ERR row and exit 1; the real v3q6HQ TSV still reports |
| S-8 | `m2.calibrate`, `m2_run.sh calibrate` | the table above |
| S-9 | README: the 0.5 equivalence coverage is "14 cases" and they are listed (seven calendars x two clocks; they are not the eight timed cases, and the timed case-zones they do not cover are named) | read |
| N-1 | README: the P3 covering-index fixture is "longest by text", not "largest admissible" | read |
| N-2 | README: `0630ed361` holds the round-2 measured files with named post-measurement edits (`m2_tierset.sh`, `m2_tables.py`, `m2_plan_summary.py`), and which files cannot be proven byte-identical | file times and `git diff 0630ed361 985b62d43 --stat` |
| N-3 | `v2_validate.sh` refuses any database that holds more than 100,000 Claude sample rows (`d1b_validate.sh`'s guard), or whose size cannot be read, unless `PROTO_RESEED_LARGE=1`; the default-name refusal stays | `PROTO_DB=proto` refused by name; `PROTO_V2_ALLOW_PROTO=1 PROTO_DB=proto` refused by the row-count guard |
| N-4 | `m2_tierset.sh` and `m3_tierset.sh` no longer `rm -f` the TSV of a tag: they refuse if it exists | read; shellcheck clean |
| N-5 | one EXPLAIN parser: `m3_tables.py explain` (with `prefix` and `sort_key`); `m2_tables.py explain` calls it by path; `m2_plan_summary.py` removed | `m2_tables.py explain` (26 lines) and `m3_tables.py explain 'x3-*.txt'` (50 lines) run on the existing plan files |
| S-c | the timing-hygiene table below | |
| SF3, invariants | the design notes below | |

Timing hygiene (dba S-c). No timing was taken in this part, so the "do a CHECKPOINT and a short quiescence before timing" instruction had nothing to apply to; the status of each item for the timings recorded in rounds 1 to 3:

| item | status | detail |
| --- | --- | --- |
| CHECKPOINT and quiescence before a timed batch | OPEN for every recorded timing; CLOSED in `m2_run.sh time` only | rounds 1 to 3 timed right after builds, vacuums and index creation with no `CHECKPOINT` and no wait (round 3's final timing started within about a minute of the `VACUUM (ANALYZE)` that followed the covering-index build); `m2_run.sh time` now does `CHECKPOINT`, waits (at most 60 s, else it fails) until no autovacuum worker runs and sleeps 5 s before the first run. The maintenance timings of the next part do NOT inherit it: they do not go through `m2_run.sh time`, and the only wait before them is `proto.sh sample`'s settle of the `temp_bytes` statistic (see the last row) |
| interleaving against back-to-back variants | OPEN | each candidate was timed in its own sessions, variant after variant; variants were never interleaved, so a slow drift (cache state, background load) would bias the later variant. The only repeat measures: the same final candidate measured twice, first build and installed rebuild, projected 1.68 and 1.72 s at admin 90d Kolkata (2.4 percent), and the round-3 6HQ columns against the 6H30 ones within about 3 percent |
| OS page cache | OPEN | not dropped or controlled (host about 98 GB RAM, `shared_buffers` 128MB): a warm-up run per session is discarded, every timed run is warm at the OS level; the reads that `shared_buffers` misses are served from the page cache and not distinguished from the device; cold-cache latency is unmeasured |
| concurrent sampler | OPEN | every timed session ran inside `proto.sh sample`, whose once-a-second probe (a `docker exec` with `du` and `psql`) runs concurrently; its cost was never measured against an unsampled run; the timed numbers are with the sampler |
| maintenance timings (copy, retention, cascade and chunk-replacement runs of the next part, `m5-*`) | OPEN | no `CHECKPOINT` and no autovacuum-idle wait before any of them (`maint_run.sh setup` ended with one `CHECKPOINT`; no step after it did one); the only wait is `proto.sh sample`'s temp-bytes settle (two equal readings 2 s apart, at most 30 polls), and `s2-cascade` runs without `sample` at all; the guard-cost runs alternate direct, copy, direct, copy (one interleave, not randomised); the OS page cache was not controlled; the lock sampler (every 20 ms) and the `sample` probe ran concurrently with the contended runs and were never costed against an unsampled run |

#### Design notes for the PRD (from the dba review)

1. **Statistics are part of the design, not tuning.** Ship the `CREATE STATISTICS` objects (the per-table `ndistinct, dependencies` on `(user_id, <identity>)`, `rollup.sql -v action=stats`) in the migration that creates the rollup tables, and run `ANALYZE` on the rollup tables BEFORE a provider's state flips to `ready = true`. The measured plans depend on them: without the statistics the per-pair range reads are estimated about 50 times too low (82 against 4,235 rows) and the planner sorts instead of hashing (round 2: 25 to 40 percent of the Codex time);
   with the covering indexes the index-only scans also depend on the visibility map (a vacuum after the writes). In the prototype `m0r.pass` flips `ready` (a compare-and-set on the generation) WITHOUT an `ANALYZE` or a vacuum; the harness ran `VACUUM (ANALYZE)` as a separate step (`rollup.sql -v action=vacuum`) after every pass. A product that flips `ready` first serves the first reads with default statistics.
2. **Invariants the statements rely on.** (a) The segment arrays (`a<i>s`, `a<i>e`, and `a<i>o` in mode range) must be SORTED by start, DISJOINT, and of EQUAL LENGTH per tier: the statement `unnest`s them in parallel (an unequal pair is padded with NULLs, which would be read as an unbounded range) and assigns grains with `width_bucket` over the sorted starts. The prototype's `m0.segments` guarantees it (`segtest.sql`: 860 scenarios, no gap, no overlap, every probe instant covered once); a Go segmenter must test the same and the API should validate the arrays before executing. (b) The Claude max composition (the maximum over per-tier maxima equals the maximum over raw rows, with the raw edges composed by the oracle's own expressions) relies on the table CHECKs `five_hour_pct` and `seven_day_pct` BETWEEN 0 AND 100
   (`api/internal/store/migrations/00547_provider_usage_samples.sql` lines 30 and 32); a migration that relaxes them breaks the composition.

#### Disk checks and sampled peaks (m1 follow-up; `.uzi/scratch/4967-proto/disk.log`; every check passed, no `result=FAIL` line)

Thresholds as before; estimates 7.5 / 0.2 (docker / scratch GiB). `m2run-*` lines are the checks that `m2_run.sh` now runs itself (nested in the sampled phase of the same step, so they have no sample line). `r4-oracle-rebuild` is the first, failed-by-script-bug oracle invocation described above. The lowest docker-side free space read at a check was 21.53 GiB; the lowest sampled during a session 20.04 GiB (21,521,674,240 B), above the 20 GiB floor.

| phase | docker/scratch est (GiB) | reserve | threshold (GiB) | free before docker/scratch (GiB) | result | wall s | peak pgsql_tmp (GiB) | docker peak use (GiB) | scratch peak use (MiB) | temp_bytes delta cumulative (GiB) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| m2run-oracle | 7.5 / 0.2 | 10 | 20.000 | 21.53 / 38.05 | OK | - | - | - | - | - |
| r4-oracle-rebuild | - / - | - | - | - / - | (no check line) | 481 | 1.50 | 1.50 | 458.7 | 10.78 |
| r3-eq-v3q6HQ | 7.5 / 0.2 | 10 | 20.000 | 21.54 / 38.05 | OK | 8 | 0.00 | 0.00 | 0.0 | 0.00 |
| m2run-check (nested in `r3-eq-v3q6HQ` and in the tampered-fingerprint run) | 7.5 / 0.2 | 10 | 20.000 | 21.54 / 38.05 | OK | - | - | - | - | - |
| m4-passA-v3q6HQ-c1 | 7.5 / 0.2 | 10 | 20.000 | 21.54 / 38.05 | OK | 653 | 1.50 | 1.50 | 280.5 | 16.40 |
| m4-passA-v3q6HQ-c2 | 7.5 / 0.2 | 10 | 20.000 | 21.54 / 45.00 | OK | 586 | 1.50 | 1.50 | 0.1 | 16.40 |
| m4-passA-v3q6HQ-c3 | 7.5 / 0.2 | 10 | 20.000 | 21.54 / 45.00 | OK | 572 | 1.51 | 1.49 | 0.0 | 16.52 |
| m4-passA-v3q6HQ-c4 | 7.5 / 0.2 | 10 | 20.000 | 21.56 / 45.00 | OK | 566 | 1.50 | 1.50 | 0.0 | 16.16 |

(The scratch peak of `r4-oracle-rebuild` and clock 1 is the growth of the scratch filesystem, which other writers share; not attributed to the phase.)

#### Timeouts and unknown outcomes (m1 follow-up)

- Timeouts (57014), lock timeouts (55P03), cancellations, 53400 (temp_file_limit): none in the four pass A sessions, the equivalence check or the oracle rebuild (searched the logs). Exactly one 57014 was INDUCED on purpose: a functional test of the fail-closed path of `m2_run.sh time` ran one admin 7d case with `statement_timeout` 1ms; the ERR row and the non-zero exit were the expected outcome, and the row was deleted (it is no measurement).
- Unknown outcomes: none. Attempts that produced no result: the first `m2_run.sh oracle` exited 1 although it had cached all 28 results (a `grep` of the aligned output in the script itself; fixed, then re-run: cached 0, fingerprint ok); the deliberate tampered-fingerprint check (exit 1, expected); a `time` test with a nonexistent case (script generation error, expected).

#### Left in place (after the m1 follow-up)

The owned stack is UP and was not touched beyond the above: container `cdr-4967-a712bb0b-3bba5f26`, volume `cdr-4967-a712bb0b-3bba5f26-data` (`.uzi/scratch/4967-proto/resources.env`). Database `proto` (0.5 scale, 4283 MB): tier set 6HQ installed with six extended statistics and six covering indexes, both providers ready and not poisoned (`m0.assert_ready()` passed after the last session), `CHECKPOINT` done; the candidate functions `m0.v3q6HQ_*`; the rebuilt oracle cache `m2.o_*` (28 tables) with `m2.oracle_fp`
(`m2.fp_check()` ok); the old cache tables were dropped. `proto_small` (0.02 scale, no tier set) and `proto_poison` also exist. Docker-side free space 21.57 GiB at the last check (`r4-final`). The next dispatch measures maintenance on this stack and must do its own `diskcheck` first, then a `CHECKPOINT` and quiescence before any timing (as `m2_run.sh time` now does). Files of this part (uncommitted in the worktree): the modified scripts and README, the new `m4_passA.sh`, `round1_wrappers/`, `r2_cover.sql`, `m3_ranges.sql`, and the removed `m2_plan_summary.py`.

### Maintenance (b) and pass B (m1, INFORMATIONAL; 2026-12-06 08:55Z (the previous part's set-up) to 12:35Z, branch agent/issue-4967 on 882c3541a plus the uncommitted edits of this part)

Maintenance of the best candidate (tier set 6HQ = 6h + 1h + 15m, six extended statistics, six covering indexes; the statements `v3q6HQ`), measured against decision rule (b) on the same stack as rounds 1 to 3 (container `cdr-4967-a712bb0b-3bba5f26`, postgres:18.7, `shared_buffers` 128MB, 4 CPUs on the host). Two databases: `proto_maint` (a purpose-built maintenance database, below) for the copy and retention benchmarks, and `proto` (the 0.5-scale compared database) for part C and exactness pass B. This part was a RESUME of an interrupted dispatch; the first table says what was already complete and valid and what was run here.

**Verdict, in one paragraph.** The uncontended copy is cheap and the guard cost is small (10,004 inserting copies per provider, p99 2.2 ms Claude and 3.7 ms Codex, max 7.8 and 17.7 ms; no error, unknown or lock timeout; the guard costs about 0.2 ms at p50 for Codex, nothing resolvable for Claude, and is not resolvable at p99). Rule (b) as written FAILS for this candidate, on two counts that are the same mechanism: (1) the delete trigger's exact recompute makes the real `DeleteExpired*` batch of 1000 rows exceed `statement_timeout` 300 ms (150 of 150 batches at 1000 rolled back with 57014 in `proto_maint`: 50 of 50 when retention ran alone, 100 of 100 in S3, 0 rows deleted; with the product's batch controller they commit only at 50 to 968 rows, every sixth to eighth batch still times out and the commits reach 340 ms client-side) and (2) while such a statement runs, its exclusive chunk locks block the copies for the same chunk (S3: 76 and 74 of 600 copies hit the 250 ms deadline at batch 1000, 11 of them had committed). Count (1) is unconditional (retention alone, no copies: `B_ret_main` 50 of 50); count (2) is conditional: the retention and copy lock overlap exists only when the retention window R is shorter than about 25 h 05 min (the minimum is 24 h, `api/internal/config/config.go` `MinHistoryRetention`) and only in the first about 65 minutes after each chunk boundary, and a retention delete and a copy never share a rollup grain. An owner-delete cascade of a long-history owner (S2x, 30 days) and a worst-case chunk replacement (S1w) also produce deadline outcomes. The copy 23503 errors of the cascade sub-runs (S2, S2h) are counted under rule (b) and FAIL it; that the plain INSERT fails the same way is NOT shown to be product behaviour (the control ran with the rollup triggers installed, the rollup tables also have foreign keys to `users`, and which constraint fired was not recorded). Exactness is not in question: pass B is 84 of 84 with 0 differences after the maintenance work, and `m0r.verify()` is 0 / 0 in all six tier checks. Details, numbers and the unknown-outcome list follow.

#### What was complete when this part resumed, and what was run here

| item | state at resume | validity | action here |
| --- | --- | --- | --- |
| `proto_maint` set-up (fixture 120 users x 10 Claude tokens and 10 Codex accounts = 1,200 identities per provider, 26 h of five minute history; tier set 6HQ installed, pass (Claude 2,400 chunks 7.4 s, Codex 2,400 chunks 66 s), stats, covering indexes, vacuum) | done (`m5-install.log`, `m5-pass.log`) | valid: `m0r.verify()` 0 differing rows, both providers ready, not poisoned | none |
| A guard cost (4 x 1,000 copies per provider: direct, copy, direct, copy; 1 worker) | done | valid: 8,000 inserting copies, self-check 0 payload mismatches | none |
| A bulk (target 10,000 inserting copies per provider, 4 workers, cap 15,000 attempts / 60 min) | done: 10,004 inserting copies per provider in 10,209 attempts (5.2 s and 8.2 s) | valid: 0 payload mismatches, designed conflicts and guard misses landed in the expected classes. The first codex invocation (09:03:57Z, rc 1 after 3 s, no results loaded) was repeated at 09:04:12Z; its cause was not recorded; only the repeated run's rows exist in `mb.res` | none |
| S2 owner-delete cascade | 2 victims done, 49 + 50 (Claude) and 49 + 49 (Codex) inserting copies: 99 and 98 in total, i.e. BELOW the 100 inserting copies required | the two runs are valid but insufficient | 4 more victims (6 in total: 300 and 295 inserting copies), plus controls (below) |
| S1 chunk replacement, B retention, S3 overlap, part C, pass B | not started | | run here; the driver and `maint_run.sh` were extended (see "Tooling changed") |

#### Method

- **Driver** (`copybench/main.go`, built by `maint_run.sh build` in `.uzi/scratch/copybench-build` with a generated `go.mod` and a copy of the committed `api/go.sum` (the checksums are the trust anchor: `-mod=readonly`, `GOPROXY=off`, no `GOSUMDB=off`; the build fails when a checksum is missing; before the review fix it ran with `-mod=mod` and `GOSUMDB=off`), no product code touched): reads the real copy statements `copyAnthropicUsageSample` / `copyCodexUsageSample` and the retention statements `deleteExpiredAnthropicUsageSamples` / `deleteExpiredCodexUsageSamples` verbatim from the sqlc output of the api module, and executes each copy as ONE autocommit statement through a `pgxpool` under a 250 ms context that includes the pool acquisition (the pollers' `q.db.Exec`). Per copy it first writes the gauge row to the copy's values (untimed; the poller's own upsert), then times the copy. Each copy has its own (identity, 5 minute bucket) and its own `observed_at`; nothing is retried. Per copy it records rowcount, latency (client wall), outcome (`ok`, `deadline`, `cancel`, `transport` (a client error that is neither a context error nor a PostgreSQL error: a lost reply, a reset connection), `error` + SQLSTATE (a known PostgreSQL error), `setup`).
- **Classes** (`mb.v_res`): `insert` = rowcount 1; `n = 0` split afterwards into `n0_conflict` (a row existed for the bucket) and `n0_guard` (no row: the guard selected nothing); an unknown (`deadline`, `cancel` or `transport`) is SETTLED by the full payload: the bucket row's `observed_at`, `enablement_rev`, `source`, both pcts and both resets (Claude) or `observed_at`, generation, credential revision and the full `buckets` document compared with the independently computed projection `mb.cx_expected` (Codex) either matches the copy's parameters (`unknown_committed`) or not (`unknown_not_committed`); when no row matches because the owner or the identity was deleted (an owner-delete cascade run, with no settlement taken before the delete), the copy is `unknown_unresolved`, not "not committed": it may have committed and been deleted with its owner. Unknowns are excluded from the inserting count and from p99 and still count against rule (b). Percentiles are `percentile_cont` over the inserting copies of the run, in ms.
- **Retention session**: one dedicated connection with `statement_timeout` 300 ms, `lock_timeout` 200 ms, read committed, one `DeleteExpired*` per call under a 1.75 s context, cutoff `statement_timestamp() - 24h` read each cycle (or a fixed instant), batch 1000 (the product's maximum). `-ret-adaptive` ports `historyretention.BatchController` (start 1000, halve on 57014 with floor 50, grow back toward the ceiling).
- **Lock sampler**: every 20 ms, one line per (waiting session, blocker) from `pg_stat_activity` / `pg_locks` / `pg_blocking_pids` (`maint_locks.py` summarises them as lock pairs). A wait shorter than the period can be missed, so the samples are a floor on the number of waits, not a count.
- All copy and retention runs are in `proto_maint` (831 MB at the start of the contended runs); `proto` was used for part C and pass B only.

#### A. Copy benchmark, uncontended

Guard cost (4 runs per provider x 1,000 copies, 1 worker, pooled 2,000 per mode; every statement inserted one row; latencies in ms):

| provider | mode | n | p50 | p90 | p99 | max |
| --- | --- | --- | --- | --- | --- | --- |
| Claude | direct `INSERT ... ON CONFLICT DO NOTHING` | 2,000 | 0.924 | 1.106 | 1.920 | 12.834 |
| Claude | real copy statement | 2,000 | 0.874 | 1.008 | 1.188 | 12.067 |
| Codex | direct INSERT | 2,000 | 1.491 | 1.696 | 3.077 | 19.410 |
| Codex | real copy statement | 2,000 | 1.694 | 1.868 | 2.560 | 13.373 |

**Guard cost** = real-copy minus direct-INSERT: p50 -0.05 ms (Claude) and +0.20 ms (Codex). For Codex that is about 0.2 ms at p50 (per run, from `m5-A_gc_*-codex.tsv`: copy 1.680 and 1.708 ms against direct 1.406 and 1.551 ms), not resolvable at p99: the p99 differences are -0.73 and -0.52 ms (the copy's p99 is BELOW the direct INSERT's; the four p99s per provider are 1.157 / 1.226 (copy) against 1.920 / 1.903 (direct) for Claude and 2.546 / 2.633 against 3.350 / 2.542 for Codex, so the tail does not resolve a guard cost above the run-to-run noise). The two modes differ in more than the guard: the copy connections are warmed (statement described, three no-op copies) and the direct runs are not, and the direct mode also skips the untimed gauge `UPDATE` that the copy mode runs before every timed copy.

Bulk (4 workers, run `A_bulk`, designed n = 0 copies every 100th item: a conflict (a row written first) and a guard miss (stale enablement revision / signature)):

| provider | attempts | inserting copies | rows inserted | p50 | p99 | p99.9 | max | n = 0 conflict (n, p99, max) | n = 0 guard (n, p99, max) | unknown | errors | wall |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Claude | 10,209 | **10,004** | 10,004 | 1.214 | 2.235 | 3.823 | 7.750 | 102 (0.632, 0.723) | 103 (0.686, 0.858) | 0 | 0 | 5.2 s |
| Codex | 10,209 | **10,004** | 10,004 | 1.959 | 3.655 | 6.686 | 17.707 | 102 (1.453, 1.488) | 103 (0.603, 2.302) | 0 | 0 | 8.2 s |

The target of 10,000 inserting copies per provider was reached inside the cap (15,000 attempts, 60 minutes). Codex: 10 copies above 10 ms, none above 20 ms. No lock wait was sampled in any uncontended run.

#### Contended sub-runs

Every row is a sub-run with at least 100 inserting copies per provider, EXCEPT S1w (Codex only, 74 inserting copies) and S2x (99 Claude and 98 Codex inserting copies, below the required 100; its two victims were not extended; `m5-S2x_{1,2}-{anthropic,codex}.log`: 50 + 49 and 49 + 49). Latencies in ms over the INSERTING copies; `n = 0` = copies that returned 0 rows (all `n0_guard`: the owner or the gauge was gone; the cause was decided afterwards from the data); an "error" is any server error other than a deadline; "unknown" = deadline outcomes, settled as described (committed / not committed).

| sub-run | provider | attempts | inserting | p50 | p99 | max | n = 0 | unknown (committed / not) | errors |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| S1 chunk replacement, 20 hot identities, one `m0r.pass` loop over them (44 / 18 cycles) | Claude | 128 | 128 | 1.521 | 6.009 | 7.592 | 0 | 0 | 0 |
| | Codex | 115 | 115 | 2.149 | 19.049 | 19.353 | 0 | 0 | 0 |
| S1h chunk replacement, 40 hot identities, 40 parallel loops (one session per identity, back to back, 15 s) | Claude | 151 | 151 | 2.636 | 8.822 | 10.743 | 0 | 0 | 0 |
| | Codex | 164 | 164 | 14.139 | 60.287 | 64.688 | 0 | 0 | 0 |
| S1w WORST-case chunk replacement: 10 Codex accounts whose chunk holds about 258 rows x 17 buckets (chunk boundary at 12:00Z, the chunk is 21.4 h full), 10 parallel loops | Codex | 137 | 74 | 94.241 | 128.686 | 132.356 | 2 (guard, max 29.7) | **61** (0 / 61) | 0 |
| S2 owner-delete cascade, 6 victims (10 tokens + 10 accounts, 26 h history, 3,120 + 3,120 raw rows, 5,440 to 5,480 rollup rows; `DELETE FROM users` 175 to 211 ms), 2 workers per provider at 40 items/s, delete after 1.2 s | Claude | 829 | 300 | 1.111 | 3.371 | 7.145 | 520 (guard, p99 1.172, max 1.347) | 0 | **9** x 23503 (max 73.5 ms) |
| | Codex | 825 | 295 | 2.091 | 5.845 | 6.636 | 518 (p99 3.754, max 5.219) | 0 | **12** x 23503 (max 77.5 ms) |
| S2h, 3 victims with 7 days of history (20,160 + 20,160 raw rows, 34,840 rollup rows; cascade 333 to 343 ms) | Claude | 410 | 148 | 1.495 | 3.561 | 7.882 | 256 | 0 | **6** x 23503 (max 214.1 ms) |
| | Codex | 411 | 146 | 2.059 | 6.147 | 6.279 | 259 | 0 | **6** x 23503 (max 212.5 ms) |
| S2x, 2 victims with 30 days of history (86,400 + 86,400 raw rows, 148,840 rollup rows; cascade 1,010 and 961 ms) | Claude | 279 | 99 | 1.215 | 4.962 | 5.240 | 172 | **8** (0 / 8) | 0 |
| | Codex | 278 | 98 | 1.966 | 7.573 | 12.779 | 172 | **8** (0 / 8) | 0 |
| S2 control: the same cascade (26 h victims, 3), DIRECT INSERT instead of the copy | Claude | 420 | 152 | 1.286 | 7.010 | 7.250 | n/a | n/a | 268 x 23503 (max 71.4 ms) |
| | Codex | 420 | 152 | 1.755 | 9.222 | 14.710 | n/a | n/a | 268 x 23503 (max 70.6 ms) |
| S3 retention overlap, fixed batch 1000 | Claude | 600 | 524 | 3.727 | 244.795 | **250.313** | 0 | **76** (6 / 70) | 0 |
| | Codex | 600 | 526 | 5.293 | 248.954 | **250.305** | 0 | **74** (5 / 69) | 0 |
| S3 retention overlap, batches sized by the controller | Claude | 600 | 597 | 1.466 | 216.101 | 248.237 | 0 | **3** (0 / 3) | 0 |
| | Codex | 600 | 597 | 3.087 | 191.370 | 237.728 | 0 | **3** (1 / 2) | 0 |

Lock pairs (waiter, wanted lock, blocker; from the sampler; `ret` = the retention session, `pass` = `m0r.pass`, `cascade` = the `DELETE FROM users` session):

| sub-run | waiter | wanted lock | blocker | samples (waiting backends) | longest wait seen |
| --- | --- | --- | --- | --- | --- |
| S1 | copy | `advisory` ShareLock, class 1970959728 (the chunk lock, taken by the INSERT trigger) | `pass`, active (`CALL m0r.pass(...)`: its chunk transaction holds the EXCLUSIVE chunk lock) | Claude 0; Codex 2 (1) | 10 ms |
| S1h | copy | same | `pass`, active (`DO` loop) | Claude 0; Codex 106 (3) | 50 ms |
| S1w | copy | same | `pass`, active | 943 (64) | 251 ms (the copy's deadline) |
| S1w | `pass` | `advisory` ExclusiveLock, class 1970959728 | copy, active | 4 (4) | n/a (the loops wait for a copy's shared lock; the 8.9 s is the age of the loop's own `DO`) |
| S2 (26 h, 6 victims) | copy | `transactionid` ShareLock (the row lock of the deleted owner / its dependants: the INSERT's foreign-key check waits for the deleting transaction) | `cascade`, active (`DELETE FROM users WHERE id = ...`) | 112 (3 to 4 backends per victim) | 74 ms |
| S2 | `setup` (the untimed gauge `UPDATE`) | `transactionid` ShareLock | `cascade` | 11 (1 per victim) | 27 ms |
| S2x (30 d) | copy | `transactionid` ShareLock | `cascade` | 387 (8 + 8 backends) | 252 ms |
| S3, batch 1000 | copy | `advisory` ShareLock, class 1970959728 | `ret`, active (`DeleteExpiredAnthropicUsageSamples` / `DeleteExpiredCodexUsageSamples`; its delete trigger holds the EXCLUSIVE chunk locks of up to 1000 keys until the statement ends or is cancelled at 300 ms) | Claude 2,219 (79), Codex 2,184 (77) | 249 ms |
| S3, controller | copy | same | `ret`, active | Claude 357 (6), Codex 242 (6) | 249 ms |

Reading the table:

- **S1 (typical chunk replacement)** never hurts a copy beyond 65 ms, even with 40 sessions replacing the chunks of 40 identities back to back on a 4 CPU host (the CPU, not the lock, dominates the Codex p50 of 14 ms there). A typical chunk replacement is short (below), so a copy only collides with it rarely.
- **S1w (worst case)**: a chunk replacement of a full 288 rows x 17 buckets takes 0.41 to 0.42 s (below; about 0.37 s for the 258 rows here, not measured separately), longer than the copy's 250 ms deadline. With ten such replacements running continuously on the ten identities being copied, 61 of 137 copies waited for the exclusive chunk lock until the deadline. All 61 were settled as NOT committed (the row is absent). The inserting copies' p99 (129 ms) hides them. This is an adversarial load (a repair running back to back on exactly the identities being written); a repair is not part of the routine write path.
- **S2**: a copy in flight for an identity of the owner being deleted waits for the deleting transaction (the wait is the remaining cascade time) and then fails with 23503 (the owner is gone); the plain INSERT also fails (control `S2D`: 268 errors of 420 per provider, 23503, a similar wait, because every insert after the delete fails there while the copy's guard returns 0 rows instead). These 23503 errors (S2 9 + 12, S2h 6 + 6) are counted as errors under rule (b), which FAILS on them. The control does not show "product behaviour": it ran with the rollup triggers installed, the rollup tables also have foreign keys to `users` (`rollup.sql`), and which constraint fired (raw table or rollup table) was not recorded. The cascade with the rollups costs about 4.6 to 4.8 times the raw cascade (961 / 209 and 1,010 / 209): 30 days of history cascade in 1,010 / 961 ms with the rollups (`S2x`) against a 209 ms baseline without them. That 209 ms (86,400 + 86,400 raw rows, `DELETE FROM users`) is a single unlogged measurement, found only in the harness spill log `.uzi/scratch/uzi-cmd/3ade86ed-f41d-42a8-934c-2921c3cf3031.log` (phase `m5-base-cascade`, "DELETE 1, Time: 209.131 ms"), with no concurrent copies and no repetition (SF-C). The retained log names neither the database nor the tier-set state ("in `proto_small`, no tier set installed" rests on the operator's account only), so it is a baseline from an unrecorded database and setup, not a controlled pair. The likely split of the extra cost is deleting about 149k rollup rows (148,840, each with its primary key and covering index entries), capturing about 173k raw rows (172,800) into the transition table, and seven scans of `old_rows` in the delete trigger; it was not measured. At 30 days the wait exceeds the copy's 250 ms deadline, so the copies in flight at that moment return as deadline outcomes instead of an FK error (8 per provider here, all settled NOT committed; the settlement is moot, because after the cascade no row can exist for a deleted owner either way). evid-0003 of the 0.5-scale database (45 days, 54,664 + 54,664 raw rows and 116,260 rollup rows) cascades in 2.23 s (part C).
- **S3** (the overlap): see the retention section. The numbers above are for the real statements at the batch size the protocol names (1000, which cannot commit) and for the sizes the product's own controller picks. How much of each copy run the retention actually overlapped (from the `.ret` and `.log` files of the runs): at batch 1000 the retention loop ran about 17.3 s (first to last batch start: 17.30 s Claude, 17.38 s Codex) of the copy runs' 20.58 s and 20.48 s; with the controller the Claude retention ended after about 3.1 s of a 15.65 s copy run (about 80 percent of that run was uncontended), and the Codex retention ran 37.3 s, longer than its 15.10 s copy run (full overlap). The controller rows are therefore not a like-for-like contended measurement across providers. Scope: this overlap exists only when the retention window R is below about 25 h 05 min (the minimum is 24 h, `MinHistoryRetention` in `api/internal/config/config.go`) and only in the first about 65 minutes after each chunk boundary, and a retention delete and a copy never share a rollup grain; the unconditional failure is retention alone (`B_ret_main`: 50 of 50 at batch 1000, no copies).

#### B. Retention (`proto_maint`, real `DeleteExpired*`, retention-session settings)

Batch 1000, cutoff `now() - 24h`, no copies (run `B_ret_main`): **50 of 50 batches rolled back with 57014 after 301 to 302 ms (25 per table), 0 rows deleted**, nothing else (no 55P03, no cancellation). The same result with copies running: 50 of 50 per table in S3 (100 of 100), so 150 of 150 batches at 1000 in `proto_maint` (`B_ret_main` 25 + 25, `S3_1000` 50 + 50; from `m5-B_ret_main.ret` and `m5-S3_1000-{anthropic,codex}.ret`).

Why (diagnostic, each statement in a rolled-back transaction with `statement_timeout` 0; `EXPLAIN (ANALYZE)` attributes 527 ms of the first 533 ms to the trigger `m0r_del`): the delete trigger recomputes every affected grain of every deleted row from the remaining raw rows, so the cost grows with the number of affected (identity, grain) pairs: the oldest 1000 rows of this database are one bucket of 1,000 different identities, i.e. 1,000 x (one 6h, one 1h and one or two 15m grains).

| batch size | Claude `DELETE` (ms) | Codex `DELETE` (ms) |
| --- | --- | --- |
| 1000 | 510, 494 | 4,990, 4,952 |
| 500 | 152 | 1,307 |
| 250 | 65 | 382 |
| 100 | 20 | 91 |
| 50 | 13 | 38 |

The cost grows faster than the batch size (SF-A): per doubling of the batch from 500 to 1000 rows Claude goes from 152 to 510 ms (3.4 times) and Codex from 1,307 to 4,990 ms (3.8 times; 250 to 500 rows: 2.3 and 3.4 times). Which statement or plan node inside the trigger dominates is NOT established: `EXPLAIN (ANALYZE)` attributes 527 of the first 533 ms to the trigger `m0r_del` and no per-statement breakdown of the trigger was taken. The candidates, none tested, are the `NOT EXISTS` anti-join against the aggregate, the `IN (old_rows) ... FOR UPDATE` row locking, temp-file spills (2.96 GiB of temp files in the controller run), and buffer thrash; the cause of the superlinear growth is OPEN.

Retention with the product's batch controller (`B_ret_adaptive`, the backlog of 3.5 h = 54,410 rows per table, both tables interleaved like a tick, 209 s wall, temp files 2.96 GiB cumulative at `work_mem` 4MB, peak `pgsql_tmp` 12 MiB):

| table | committing batches | rows | commit p50 / p99 / max (ms, client wall) | commits above 300 ms | batch sizes | 57014 (batch sizes) | other outcomes |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Claude | 88 | 54,410 | 255.2 / 302.6 / 309.1 | 5 | 337 to 875 | 12 (675 to 1000) | none |
| Codex | 573 | 54,410 | 274.3 / 301.3 / 311.6 | 19 | 50 to 233 | 101 (74 to 1000) | none |

(The controller grows the batch back toward the size that timed out, so it keeps probing the limit: 12 and 101 rolled-back batches, each wasting 300 ms of a 2 s tick budget. The 575 zero-row commits of Claude that the loop made while Codex was still draining are not counted. A `commit` above 300 ms is the client-side wall of a statement the server finished before its timeout fired; `statement_timeout` is checked at interrupt points, not at commit.) At the sizes that commit, Codex retires about 95 rows per batch.

Overlap batches (S3 pre-drain and the two S3 rounds) are in the S3 rows above. The pre-drain (`S3_predrain`, adaptive, rows older than 2026-12-05 12:00Z, 35,090 rows per table): Claude 54 committing batches (301.5 ms max), 7 x 57014; Codex 240 (302.8 ms max), 37 x 57014. S3 with the controller: Claude 11 committing batches (8,470 rows, p50 231 ms, max 284.9 ms, sizes 492 to 968) and 2 x 57014; Codex 112 (8,470 rows, p50 282 ms, max 301.0 ms, sizes 50 to 93), 5 above 300 ms, 22 x 57014. Chunk boundary for S3 moved to 12:00Z with `m0r.set_chunk_shift(12 h)` (a multiple of the largest tier), so that for `now` in [12:00Z + 15 min, 12:00Z + 50 min) the copies' `observed_at` before 12:00Z and the retention cutoff `now - 24h` lie in the SAME lock chunk (the S3 rounds ran at 12:27Z and 12:30Z); the retention backlog was 7,260 rows per table at 12:27:47Z (between 2026-12-05 12:00Z and the cutoff; 8,470 rows per table had been deleted when the controller round ended, the cutoff having advanced).

#### C. Maintenance in the 0.5-scale compared database (`proto`)

Counters before the work (`.uzi/scratch/4967-proto/m5-C-stats-before.tsv`): tier set 6HQ installed as of round 3 (the installed triggers predate `m0r.chunk_origin()`, so `proto` keeps the literal midnight chunk boundary and the old `m0r.pass(provider)` signature; the shifted-origin and partial-pass features were measured in `proto_maint`), both providers ready, not poisoned, 2,697,500 Claude and 2,697,553 Codex raw rows, database 4,491,179,711 bytes.

| step | what | result |
| --- | --- | --- |
| C1 three backdated trigger-path days | 2026-11-20 12:05Z to 2026-11-23 12:00Z, 864 buckets x the first 60 fleet identities per provider, direct single-row `INSERT ... ON CONFLICT DO NOTHING`, one autocommit statement each, 1 worker, rollup triggers installed. Run in two invocations (`C_trig` = the first 15,000 statements: the driver's default attempt cap; `C_trig2` = the remaining 36,840) | 51,840 statements per provider, all rowcount 1 (0 conflicts). Claude p50 0.785 / p90 0.855 / p99 1.190 / p99.9 4.224 / max 51.395 ms (1 above 50 ms); Codex p50 1.195 / p90 1.325 / p99 2.182 / p99.9 8.259 / max 104.080 ms (3 above 50 ms). Adding the measured guard cost (p50 -0.05 and +0.20 ms; p99 not measurable above noise) does not change these figures materially |
| C2 retention cutoff mid-grain in old data | `DeleteExpired*` with fixed cutoffs, batch 1000 unless noted. R1: 2026-06-02T07:23:41Z (the sparse range: two long-history identities) | 7 committing batches per table (6 of 1,000 and one of 803 rows, 6,803 rows) and one empty one, p50 17.4 / p99 33.2 / max 34.1 ms (Claude) and 31.6 / 49.0 / 50.0 ms (Codex) |
| | R2 at the fixed batch 1000, cutoff 2026-10-07T01:07:41Z (the dense start: about 200 identities; stopped after 10 failures) | Claude: 82 batches committed (82,000 rows), p50 17.4 / p99 75.3 / max 158.0 ms. Codex: 72 batches committed (72,000 rows, max 47.5 ms) then **10 x 57014** (303.9 to 307.3 ms) |
| | R2 with the controller, to the same cutoff | Claude 23 committing batches (22,615 rows, max 63.9 ms); Codex 326 committing batches (32,615 rows, p50 259.3 / p99 315.1 / max 340.1 ms, 11 above 300 ms, sizes 50 to 500) and **55 x 57014** |
| | | no 55P03, no cancellation, no unknown outcome; 111,418 rows per table removed in total; both providers ready and not poisoned afterwards |
| C3 owner-delete cascade of evid-0003 | `DELETE FROM users` of `evid-0003@e2e` | **2,231.8 ms** (psql `\timing`); 54,664 raw Claude + 54,664 raw Codex + 116,260 rollup rows removed |
| C4 chunk replacement (`proto_maint`, `m0r.pass(provider, chunk, ARRAY[identity])`, one identity, one chunk; the duration the procedure reports, enumeration included, 10 repetitions) | typical, a 261-row day chunk (22 h, one fleet identity per repetition) | Claude mean 19.7 (17.7 to 27.7) ms; Codex mean 50.6 (46.6 to 57.7) ms (the same on a 9 h chunk: 18.3 and 36.9 ms) |
| | worst case: a full 288-row day chunk of a Codex account whose rows carry 17 buckets x 2 windows (fixture of 864 raw rows, 9,792 15m / 2,448 1h / 408 6h rollup rows) | **0.414 to 0.425 s** (mean 0.421 s) |
| C5 exactness and state | `m0r.verify()` after C1 to C4 and a `VACUUM (ANALYZE)` (`work_mem` 1GB, `temp_file_limit` 5GB, 787 s) | 0 / 0 in all six tier checks; `m0r.state`: both ready, not poisoned, generation 0 |

HOT and size (counters are cumulative; deltas over C1 to C4, taken from `pg_stat_user_tables` before and after, the "after" before the vacuum):

| table | inserts | updates | HOT updates | deletes | dead tuples before / after vacuum | total size before > after (bytes) |
| --- | --- | --- | --- | --- | --- | --- |
| `m0r.anthropic_15m` | 17,340 | 39,143 | **0** | 55,236 | 94,379 / 0 | 235,864,064 > 247,078,912 |
| `m0r.anthropic_1h` | 4,380 | 53,754 | **0** | 13,814 | 20,108 / 0 | 59,023,360 > 64,241,664 |
| `m0r.anthropic_6h` | 780 | 57,884 | **0** | 2,276 | 764 / 0 | 9,904,128 > 12,181,504 |
| `m0r.codex_15m` | 52,020 | 187,440 | **0** | 220,758 | 412,264 / 0 | 1,223,139,328 > 1,269,776,384 |
| `m0r.codex_1h` | 13,140 | 261,056 | **0** | 55,266 | 146,271 / 0 | 305,979,392 > 336,281,600 |
| `m0r.codex_6h` | 2,340 | 287,443 | **0** | 9,959 | 0 / 0 | 51,126,272 > 56,598,528 |
| `anthropic_usage_samples` (raw) | 51,840 | 0 | 0 | 166,082 (111,418 retention + 54,664 cascade) | 166,082 / 0 | 682,745,856 > 696,057,856 |
| `codex_usage_samples` (raw) | 51,840 | 0 | 0 | 186,076 (the same 166,082 + 19,994 tuple deletions that the counter holds for the 65 rolled-back Codex batches; inferred from the arithmetic, not separately verified) | 166,082 / 0 | 1,880,989,696 > 1,887,002,624 |

The database grew from 4,491,179,711 to 4,707,358,399 bytes (+216 MB, 4.8 percent; the rows the three days add are 51,840 per provider, the retention and the cascade remove 111,418 + 54,664 per provider). **Not one HOT update on any rollup table**, although the tables have `fillfactor` 80: the covering indexes INCLUDE the counters that every increment changes, so every upsert writes a new heap tuple and new entries in the primary key and in the covering index. Diagnostic in `proto_maint` (`m5-hot.txt`; 3,000 direct inserts per provider with the covering indexes, then the same with them dropped and recreated afterwards; 6HQ):

| | HOT updates / updates (Claude 15m, 1h, 6h; Codex 15m, 1h, 6h) | direct INSERT p50 / p99 (ms), Claude; Codex |
| --- | --- | --- |
| with the six covering indexes (one run each, not repeated) | 0 / 640, 0 / 2,801, 0 / 3,000; 0 / 1,920, 0 / 8,400, 0 / 9,000 | 0.823 / 1.447; 1.311 / 2.727 |
| without them | 2,400 / 2,400, 2,193 / 2,400, 3,000 / 3,000; 6,921 / 7,200, 7,042 / 7,200, 9,000 / 9,000 | 0.786 / 1.034; 1.166 / 1.775 |

So the covering indexes (which round 3 added to make the per-pair range reads index-only) cost the maintenance path every HOT update (0 percent against 91 to 100 percent) and about 0.04 to 0.15 ms at p50 and 0.4 to 1.0 ms at p99 of a direct insert; the vacuum after the writes is also what keeps the index-only scans index-only.

#### D. Exactness pass B (`proto`, after part C)

`m5_passB.sh`: the candidate as installed (the same eight function bodies, md5 `0e1a3375`, `ef8d312d`, `b67b57e1`, `4034449d`, `bb71b105`, `e3c1eb0d`, `5bc3ccbf`, `5c224b59`, logged before and after), clock **2026-11-23T12:37:12Z** (off the 5 minute grid, after the last trigger-path row of 2026-11-23 12:00), surviving owners (evid-0003 gone; retention removed everything before 2026-10-07 01:07:41Z), strict mode (`m0.require_ready = on`), `-v relaxed=1 -v expect=84`, `temp_file_limit` 5GB, 14 calendars x 3 zones (UTC, Asia/Kolkata, Asia/Kathmandu) x 2 providers, both sides `EXCEPT ALL` including the output position:

| comparisons | cases | clocks | errors | failed fixture expectations | differing rows | empty oracle results | wall s | peak `pgsql_tmp` | verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 84 of 84 | 42 | 1 | 0 | 0 | 0 | 0 | 576 | 1.45 GiB | COMPARE PASS |

Pass B ran at `work_mem` 256MB (`compare.sql`'s own setting), as pass A did, while the route uses 4MB; the same analytical argument applies (the oracle's `ORDER BY` keys form a unique key of the output, so the work_mem setting cannot change the row order; not a 4MB run).

`m0r.verify()` = 0 differing rows in all six tier checks (C5); `m0r.state` both ready and not poisoned, generation 0 (the state showed `poisoned = false` after every step in `proto` and in `proto_maint`); extended statistics 6 and valid covering indexes 6 before and after. Raw rows at the end: 2,583,258 Claude, 2,583,311 Codex.

#### E. Rule (b) for the best candidate (6HQ + xs + covering indexes)

| clause | measured | verdict |
| --- | --- | --- |
| copies: p99 over the INSERTING copies, chunk waits included, at most 250 ms | 2.2 / 3.7 ms uncontended; at most 60.3 ms in S1, S1h, S2 and 128.7 ms in S1w; 244.8 / 249.0 ms in S3 at batch 1000 (216.1 / 191.4 ms with the controller). The metric excludes the deadline outcomes: with them counted at their 250 ms the p99 of S1w and S3 is 250 ms | holds as defined, with 2.1 and 0.4 percent headroom in S3 at batch 1000 |
| each contended sub-run: max over inserting copies at most 250 ms | S1 7.6 / 19.4, S1h 10.7 / 64.7, S1w 132.4 (Codex), S2 7.1 / 6.6, S2h 7.9 / 6.3, S2x 5.2 / 12.8, S3 controller 248.2 / 237.7 | holds, EXCEPT S3 at batch 1000: **250.313 / 250.305 ms** (a copy that returned success at its deadline) |
| zero errors, 55P03 and unknowns anywhere | 55P03: none anywhere; cancellations: none; errors: 23503 in S2 (9 + 12) and S2h (6 + 6) = 33 (owner deleted mid-statement; counted as errors under this rule; the plain INSERT of the control also failed, but that is not shown to be product behaviour: triggers installed, FKs on the rollup tables too, constraint not recorded); unknowns: S1w 61, S2x 16 (unresolved: the owner was deleted, moot), S3 at batch 1000 150, S3 with the controller 6 (12 of them settled committed: 11 + 1) | **FAILS** |
| 10,000 inserting copies per provider within the cap | 10,004 in 10,209 attempts per provider | holds |
| at least 100 inserting copies per provider in each contended sub-run (Claude / Codex; `m5-<run>-<provider>.log`) | S1 128 / 115, S1h 151 / 164, S1w Codex only 74, S2 300 / 295, S2h 148 / 146, **S2x 99 / 98**, S2 control (`S2D`) 152 / 152, S3 batch 1000 524 / 526, S3 controller 597 / 597 | holds, EXCEPT S1w (74) and S2x (99 and 98: below the required 100) |
| every `DeleteExpired*` batch commits (zero 57014, 55P03, cancellations, unknowns) and max at most 300 ms, overlap batches included | batch 1000: 150 of 150 batches 57014 in `proto_maint` (`B_ret_main` 25 + 25, `S3_1000` 50 + 50), 10 of 164 in `proto` (`C_ret_r2_1000`, all Codex; Claude 82 of 82 committed); with the controller alone 181 x 57014 in `proto_maint` (`B_ret_adaptive` 113, `S3_predrain` 44, `S3_adaptive` 24) and 55 in `proto` (`C_ret_r2_adaptive`; the 65 of the timeouts table include the batch-1000 run's 10), commits up to 340.1 ms; 55P03, cancellations, unknown outcomes: none (counted from `.uzi/scratch/4967-proto/m5-*.ret`) | **FAILS** |
| scope of the retention / copy overlap (S3) | the overlap exists only when the retention window R is below about 25 h 05 min (minimum 24 h, `MinHistoryRetention` in `api/internal/config/config.go`) and only in the first about 65 minutes after each chunk boundary; a retention delete and a copy never share a rollup grain. Coverage of the S3 runs: retention ran about 17.3 of the copy runs' 20.5 s at batch 1000, about 3.1 of 15.6 s for Claude with the controller (about 80 percent uncontended), and the whole Codex copy run with the controller | the unconditional failure is retention alone (`B_ret_main`, 50 of 50 at batch 1000, no copies); the S3 deadline outcomes are conditional on that window |

**Rule (b) fails for the best candidate**, because of the retention delete path (the delete trigger's recompute at the product's batch size and the exclusive chunk locks it holds for the length of the statement) and, for the unknown count, the cascade of long-history owners and a worst-case chunk replacement. What holds: the guard cost is small (about 0.2 ms at p50 for Codex, not resolvable at p99), the target volume, no lock timeout anywhere, typical chunk replacement and typical-owner cascades stay far below 250 ms, and exactness survives all of it (pass B, `m0r.verify()`).

Timeouts and unknown outcomes (every one, with case, lock pair and resolution; all statements are listed in `mb.res` / `mb.ret` of the throwaway databases and in the per-run TSVs under `.uzi/scratch/4967-proto/m5-*`):

| case | what | count | lock pair | resolution |
| --- | --- | --- | --- | --- |
| `B_ret_main`, `S3_1000`, `S3_predrain`, `S3_adaptive`, `B_ret_adaptive`, `C_ret_r2_1000`, `C_ret_r2_adaptive` (`C_ret_r1`: none) | 57014 (statement_timeout 300 ms) of a `DeleteExpired*` batch | `proto_maint` 331 = `B_ret_main` 50 + `S3_1000` 100 + `S3_predrain` 44 + `S3_adaptive` 24 + `B_ret_adaptive` 113 (150 at batch 1000, 181 with the controller); `proto` 65 = `C_ret_r2_1000` 10 + `C_ret_r2_adaptive` 55 (`m5-*.ret`) | n/a (CPU in the delete trigger) | rolled back, 0 rows deleted, retried with a smaller batch or at the next cycle; no data effect |
| S3 batch 1000 | copy deadline (250 ms) | 76 Claude + 74 Codex | copy waits for the chunk lock (`advisory` ShareLock 1970959728) held by `ret` (its delete trigger) | settled by the full payload: 11 committed (6 + 5: the row exists with exactly the copy's values, the client gave up before the answer), 139 not committed |
| S3 controller | copy deadline | 3 + 3 | same | 1 committed, 5 not committed |
| S1w | copy deadline | 61 Codex | copy waits for the chunk lock held by `pass` | 0 committed, 61 not committed (settled before the fixture was deleted) |
| S2x | copy deadline | 8 + 8 | copy waits for `cascade` (`transactionid` ShareLock) | owner deleted: unresolved (moot: after the cascade no row can exist either way; the view of the time labelled such copies "not committed", which no payload check supports; `maint_funcs.sql` now labels them `unknown_unresolved`) |
| S2, S2h | 23503 after a wait | 9 + 12, 6 + 6 | same | the owner is gone; no row; counted as errors under rule (b) (which constraint fired was not recorded) |
| everywhere else | 57014, 55P03, cancellations, unknown outcomes, `setup` failures | 0 | | |

An invalid first attempt is kept out of every figure: `S1w_void` (the same sub-run with the fixture deleted BEFORE the unknowns were settled; 140 attempts, 80 inserting, 60 deadline outcomes whose settlement was lost, which the view would have mislabelled "not committed"); the run was repeated with the settlement taken first.

#### Design findings (not decisions)

- Retention is the binding path. The trigger recomputes the affected grain from raw for every deleted row; at 1,200 identities and the product's batch of 1,000 the statement costs 0.5 s (Claude) and 5 s (Codex). A retention-aware maintenance (dropping whole rollup grains older than the cutoff and recomputing only the boundary grain per identity), a smaller maximum batch, or a retention that runs under its own lock policy are the levers; none was built or measured here.
- A statement that holds the exclusive chunk locks for up to its `statement_timeout` (300 ms) is longer than the copy's deadline (250 ms): any maintenance statement longer than the copy deadline can produce deadline outcomes (committed or not), which the pollers cannot tell apart without the payload.
- The covering indexes remove HOT (table above); they are the price of the index-only reads.

Levers for retention (not measured; the dba's ranked proposals, none built or timed here):

1. Hierarchical recompute: recompute the finest tier from raw rows and the coarser tiers from the next finer one, finest first.
2. Decrement the additive columns and recompute only the maxima that need it (a targeted max recompute) instead of recomputing the whole grain from raw.
3. A lock key per 6 h grain instead of the 1-day chunk: removes the retention / copy chunk-lock overlap and cuts the worst chunk replacement.
4. Retention-horizon semantics: a product decision (what a grain that straddles the cutoff means).
5. A deferred maintenance queue (retention changes enqueue the recompute, a worker applies it).
6. A smaller maximum batch (a fallback, not a fix).

Lever for the owner cascade: an early return in the delete trigger when no surviving owner is left in `old_rows`.

HOT note: if the covering reads are kept, define them as `PRIMARY KEY (...) INCLUDE (...)` rather than a second index, and set per-table autovacuum reloptions on the rollup tables (flag for the infra owner).
- The owner cascade multiplies by 4.6 to 4.8 with the rollups against a single unlogged baseline (209 ms, database and tier-set state not recorded, to 961 and 1,010 ms for 30 days of one owner's history; 2.2 s for the 45 day evid-0003, which has no baseline).

#### Tooling changed in this part

`copybench/main.go` (retention batch controller port, `-ret-adaptive`, `-ret-maxfail`, the batch size in the retention TSV; gofmt applied), `maint_run.sh` (subcommands `s2-cascade [victims rate delay first]` with `S2_MODE` / `S2_PREFIX` / `S2_HIST`, `s1-chunk` with `S1_RUN` / `S1_PARALLEL`, `s1w`, `b-ret`, `s3-prep`, `s3-run`, `c-prep`, `c-stats`, `c-trigger`, `c-retention`, `c-cascade`, `c-chunks`, `c-verify`; the database is `MAINT_DB`, default `proto_maint`), `maint_funcs.sql` (`mb.mk_worst_set`, `mb.settled`, the retention table with a batch column), `maint_report.sql` (an aggregate block per provider), `m5_passB.sh` (new), `rollup.sql` unchanged from the previous part. `shellcheck` is clean on both scripts; `gofmt -l` is clean; the driver builds with the api module's pgx.

Mistakes made here and their disposition (disclosure): (1) `assert_clean` ran `m0r.verify()` on the 0.5-scale `proto` at the default `work_mem` and without `temp_file_limit` and outside the sampler: it spilled until the docker filesystem was full (`could not write to file "base/pgsql_tmp/...": No space left on device` after 14 minutes; the transaction aborted and the temp files were removed). The free space read 21.0 GiB at the check before it and 22.5 GiB afterwards (the diskcheck ran before the heavy step, not during it); no other container was running (the only other containers had exited days earlier). Fixed: `assert_clean` checks the state only on `proto`, the verify is the separate `c-verify` with `work_mem` 1GB, `temp_file_limit` 5GB, a diskcheck and the sampler (peak 0). (2) C1's first invocation stopped at the driver's default attempt cap of 15,000 (the rest ran as `C_trig2`, below). (3) The first `b-ret` exited non-zero because the driver treated 50 failed batches as an error and did not load its rows; the driver was changed to stop and exit 0 and the rows were loaded from its TSV (no data lost). After the review (below) the driver exits non-zero again when no batch ever committed, unless `-ret-allow-none` (which since 711dc4081 tolerates only 57014 failures) is given, which `maint_run.sh` passes for the batch-1000 runs (`b-ret` default flags, `s3-run ... 1000`); no database run was repeated with it. (4) `S1w_void`, above.

#### Review fixes of the maintenance tooling and README (rework of this part, disposition)

The stack was torn down before these edits; the tooling changes below were checked with `shellcheck` (maint_run.sh), `gofmt -l` and `go vet` (the driver, offline in the scratch build directory) only, and were NOT executed against a database. The README figures were re-derived from the retained files named in each row.

| id | change | verified |
| --- | --- | --- |
| B-1a | retention counts in section E and the timeouts table: 150 of 150 at batch 1000 in `proto_maint`, 181 with the controller alone (113 + 44 + 24), 55 in `proto` with the controller (65 with the batch-1000 run's 10); the timeouts-table label names every run it sums | counted from `m5-B_ret_main.ret`, `m5-B_ret_adaptive.ret`, `m5-S3_predrain.ret`, `m5-S3_1000-*.ret`, `m5-S3_adaptive-*.ret`, `m5-C_ret_*.ret` |
| B-1b | S2x has 99 and 98 inserting copies (disclosed, "below the required 100"); a new section E row lists every sub-run's counts | `m5-S2x_{1,2}-*.log` |
| B-1c | cascade ratio 4.6 to 4.8; the 209 ms baseline labelled a single unlogged measurement from an unrecorded database and setup (SF-C) from a harness spill log; the cost split named as unmeasured | the spill log `.uzi/scratch/uzi-cmd/3ade86ed-f41d-42a8-934c-2921c3cf3031.log` |
| S-d, S-e, S-f, S-g | guard cost "about 0.2 ms at p50 for Codex, not resolvable at p99"; S3 overlap fractions; the 23503 statement; the S2x settlement called moot | per-run p50s from `m5-A_gc_*-codex.tsv`; spans of `m5-S3_*.ret` against the `.log` walls |
| SF-A, SF-B, SF-D, SF-E | superlinear retention cost with the cause OPEN; the S3 scope; the maintenance timings added to the hygiene table as OPEN, and the wrong "inherits it" removed; the work_mem 256MB argument (analytical) | read |
| levers | the dba's retention levers listed as unmeasured proposals | read |
| S-a | `maint_run.sh s2-cascade` waits on each driver separately and fails if either failed | shellcheck |
| S-b | `copybench/main.go`: TSV write and close errors fail the run; `-target` not reached exits non-zero; a retention loop that never committed exits non-zero unless `-ret-allow-none`, and (since 711dc4081, not yet exercised against a database) even then when any failure is not 57014; lock-sampler config, scan and rows errors write an `ERR` line; the gauge `UPDATE` row count is the last TSV column (`mb.res.gauge_rows`, reported by `maint_report.sql`; a zero is recorded and the copy still runs); the `doItem` comment now says the copy is not attempted after a failed gauge write. `maint_run.sh drive` compares the driver's attempts, the TSV lines and the rows loaded into `mb.res`, and the retention loader compares the loaded rows with the file | gofmt, go vet, shellcheck |
| S-c | `maint_run.sh state` and `assert_clean` run `m0r.verify()` only on `proto_maint` or a database with at most 100,000 Claude sample rows, behind a `diskcheck`, inside `proto.sh sample`, with `temp_file_limit` 5GB | shellcheck |
| whitespace | `r3_best_statements.sql`: trailing whitespace of six whitespace-only lines trimmed (header says so) | `git diff --check` |

#### Cross-check repair pass of the prototype tooling (disposition)

The stack was already torn down. Each change below was made to the committed scripts afterwards, checked with `shellcheck`, `bash -n`, `gofmt -l`, an offline `go vet` of the driver and `git diff --check`, and was **fixed after the measurement; not re-executed against a database**. The recorded measurements above were produced by the earlier versions of these scripts and stay as they were.

| id | change | verified |
| --- | --- | --- |
| X-1 temp-file cap | every heavy entry point runs with a `temp_file_limit`: the server starts with `PROTO_TEMP_FILE_LIMIT` (default 5GB), `proto.sh dbs` sets it on each database, `proto.sh psql` passes it as `PGOPTIONS` to every session, `maint_run.sh`'s psql helper sets `MAINT_TEMP_FILE_LIMIT` (default 5GB), `copybench` has `-temp-file-limit` (default 5GB, all connections), the `d1b_validate.sh` verify sets 5GB; a fresh `diskcheck` was added before `d1b_validate.sh`'s verify and compare B and in `m1_time.sh`, `m1_check.sh`, `m1_explain.sh`, `m2_run.sh explain` and `calibrate`; the sampler records peaks and never stops a workload (stated in `proto.sh` and in Disk safety) | fixed after the measurement; not re-executed against a database |
| X-2 shared-disk override | `PROTO_FS_DISTINCT` removed: `diskcheck` always sums the shared filesystems; the variable is reported and ignored, so no nested driver can inherit a lowered reserve | fixed after the measurement; not re-executed against a database |
| X-3 volume removal | teardown removes the container with `docker rm -f -v <recorded id>` and never `docker volume rm`s an anonymous volume (a still-present or unreadable one is reported, exit 1, record kept) nor a planned name; only the recorded, label-verified `VOLUME` is removed | fixed after the measurement; not re-executed against a database |
| X-4 record race | `create`, `teardown` and a failed `diskcheck`'s teardown take an exclusive `flock` on `lifecycle.lock` across the existence check and the record write; teardown reads the record once from a snapshot copy | fixed after the measurement; not re-executed against a database |
| X-5 collision protocol | `create` inspects only the exact planned names and STOPS (exit 4) if any `cdr-4967-*` object is listed; a failed `docker volume create` removes nothing (the plan record with `VOLUME_PLANNED` is moved aside when the volume does not exist, and kept with exit 5 when its state is present or unknown); the planned name lives in `VOLUME_PLANNED` and becomes `VOLUME` only after the labels are verified | fixed after the measurement; not re-executed against a database |
| X-6 copy settlement | `mb.v_res` labels an unknown whose owner or identity was deleted, with no settlement snapshot, `unknown_unresolved` (not "not committed"); `copybench` classifies a transport or lost-reply error as the unknown outcome `transport`, settled by payload, apart from known PostgreSQL SQLSTATEs; the cascade unknowns above are called unresolved or moot | fixed after the measurement; not re-executed against a database |
| X-7 contention failures | `s1-chunk`, `s1w` and `s2-cascade` end non-zero with verdict FAIL when the competing pass or DELETE failed (or the owner is still there) or (`s2-cascade` only) did not overlap the copy window; for `s1-chunk` and `s1w` the recorded blocker window brackets the whole pass loop, so their overlap column is descriptive, not a check; the blocker's start and end and the copy window are columns of the sub-run's result (`m5-<run>-<provider>.contention`, and appended to `m5-<prefix>-cascade.tsv`) | fixed after the measurement; not re-executed against a database |
| X-8 cached-oracle fingerprint | the fingerprint is documented as a quiescence heuristic, not a snapshot proof (this README and `m2_timing.sql`); same-snapshot comparison (`compare.sql`) is the exact method | fixed after the measurement; not re-executed against a database |
| X-9 offline build | `maint_run.sh build` seeds the scratch `go.sum` from the committed `api/go.sum` and builds with `-mod=readonly`, `GOPROXY=off` and no `GOSUMDB=off` (it still resolves offline: `go vet` and `go build` of the driver passed that way) | fixed after the measurement; not re-executed against a database |
| X-10 contended-attempt accounting | `maint_run.sh` refuses to run a driver, retention, `s1-chunk`, `s1w`, `s2-cascade`, `c-chunks` or `c-stats` whose output for that run tag already exists (nothing is deleted); before dispatch it asserts that the plan has items and that its (identity, bucket) pairs and (identity, `observed_at`) pairs are unique. `mb.make_plan` gives each (identity, 5 minute bucket) one `observed_at` = bucket + (20 + hash(identity) mod 200) s: 200 offsets per bucket spread the identities, and one pair has one value, so `observed_at` is unique per (identity, bucket) by construction (two identities may share an offset; that does not matter, a copy is settled by its own identity and bucket) | fixed after the measurement; not re-executed against a database |

Re-running after this change: the sub-runs with fixed tags (`a-guard`, `a-bulk`, `c-trigger`, `s3-run`, `s3-prep`, `c-prep`, `c-retention`) refuse while their earlier `m5-*` outputs are present in `.uzi/scratch/4967-proto`; move those files aside first. `s1-chunk`, `s1w`, `s2-cascade` and `c-chunks` refuse likewise under their default tags unless the tag is overridden. `guarded_verify` (`m5-verify-<label>.out`), `c-prep` (`m5-C-prep.log`) and `c-verify` (`m5-C-verify.log`) still overwrite their own logs.

#### Disk checks and sampled peaks (maintenance part; `.uzi/scratch/4967-proto/disk.log`; every `diskcheck` line passed, no `result=FAIL`)

Thresholds as before: max(20 GiB, estimate + 10 GiB reserve), shared filesystems summed; estimates 4 / 0.1 (maintenance, docker / scratch GiB) and 7.5 / 0.2 (`proto`). The lowest docker-side free space read at a check was 20.97 GiB (the `m5-s2-cascade` check), the lowest sampled during a phase 20.55 GiB (22,069,989,376 B, during pass B); the unsampled `m0r.verify()` above is the one place where free space reached 0. Rows without a check line are the sampled commands nested in a checked phase.

| phase | docker/scratch est (GiB) | reserve | threshold (GiB) | free before docker/scratch (GiB) | result | wall s | peak pgsql_tmp (GiB) | docker peak use (GiB) | scratch peak use (MiB) | temp delta (GiB) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| m5-fixture | 4 / 0.1 | 10 | 20.000 | 21.55 / 44.99 | OK | - | - | - | - | - |
| m5-maint-install | 4 / 0.1 | 10 | 20.000 | 21.25 / 44.99 | OK | - | - | - | - | - |
| m5-maint-pass | - / - | - | - | - / - | (no check line) | 77 | 0.00 | 0.13 | 0.2 | 0.00 |
| m5-a-guard | 4 / 0.1 | 10 | 20.000 | 21.07 / 44.99 | OK | - | - | - | - | - |
| m5-a-guard-anthropic-d1 | - / - | - | - | - / - | (no check line) | 3 | 0.00 | 0.00 | 0.1 | 0.00 |
| m5-a-guard-anthropic-c1 | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 0.1 | 0.00 |
| m5-a-guard-anthropic-d2 | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 0.1 | 0.00 |
| m5-a-guard-anthropic-c2 | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 0.1 | 0.00 |
| m5-a-guard-codex-d1 | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 0.1 | 0.00 |
| m5-a-guard-codex-c1 | - / - | - | - | - / - | (no check line) | 6 | 0.00 | 0.00 | 0.1 | 0.00 |
| m5-a-guard-codex-d2 | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.02 | 0.1 | 0.00 |
| m5-a-guard-codex-c2 | - / - | - | - | - / - | (no check line) | 5 | 0.00 | 0.00 | 0.1 | 0.00 |
| m5-a-bulk | 4 / 0.1 | 10 | 20.000 | 21.04 / 44.99 | OK | - | - | - | - | - |
| m5-a-bulk-anthropic | - / - | - | - | - / - | (no check line) | 8 | 0.00 | 0.01 | 0.5 | 0.00 |
| m5-a-bulk-codex | - / - | - | - | - / - | (no check line) | 11 | 0.00 | 0.02 | 0.5 | 0.01 |
| m5-s2-cascade | 4 / 0.1 | 10 | 20.000 | 20.97 / 44.99 | OK | - | - | - | - | - |
| m5-s2-cascade-1-a | - / - | - | - | - / - | (no check line) | 6 | 0.00 | 0.00 | 0.0 | 0.00 |
| m5-s2-cascade-1-c | - / - | - | - | - / - | (no check line) | 6 | 0.00 | 0.00 | 0.0 | 0.00 |
| m5-s1-chunk | 4 / 0.1 | 10 | 20.000 | 21.05 / 44.98 | OK | - | - | - | - | - |
| m5-s1-chunk-anthropic | - / - | - | - | - / - | (no check line) | 7 | 0.00 | 0.02 | 1.6 | 0.00 |
| m5-s1-chunk-codex | - / - | - | - | - / - | (no check line) | 7 | 0.00 | 0.01 | 0.6 | 0.00 |
| m5-b-ret | 4 / 0.1 | 10 | 20.000 | 21.00 / 44.98 | OK | - | - | - | - | - |
| m5-b-ret-main | - / - | - | - | - / - | (no check line) | 20 | 0.00 | 0.00 | 0.0 | 0.00 |
| m5-b-ret-adaptive | - / - | - | - | - / - | (no check line) | 209 | 0.01 | 0.01 | 0.1 | 2.96 |
| m5-c-prep | 7.5 / 0.2 | 10 | 20.000 | 21.00 / 44.97 | OK | - | - | - | - | - |
| m5-c-trigger | 7.5 / 0.2 | 10 | 20.000 | 21.00 / 44.97 | OK | - | - | - | - | - |
| m5-c-trigger-anthropic | - / - | - | - | - / - | (no check line) | 15 | 0.00 | 0.01 | 0.8 | 0.00 |
| m5-c-trigger-codex | - / - | - | - | - / - | (no check line) | 22 | 0.00 | 0.03 | 0.7 | 0.00 |
| m5-post-enospc | 4 / 0.1 | 10 | 20.000 | 22.50 / 44.97 | OK | - | - | - | - | - |
| m5-c-trigger2 | 7.5 / 0.2 | 10 | 20.000 | 22.48 / 44.97 | OK | - | - | - | - | - |
| m5-c-trigger2-anthropic | - / - | - | - | - / - | (no check line) | 34 | 0.00 | 0.03 | 2.0 | 0.00 |
| m5-c-trigger2-codex | - / - | - | - | - / - | (no check line) | 50 | 0.00 | 0.06 | 1.9 | 0.00 |
| m5-c-retention | 7.5 / 0.2 | 10 | 20.000 | 22.39 / 44.97 | OK | - | - | - | - | - |
| m5-c-retention-r1 | - / - | - | - | - / - | (no check line) | 4 | 0.00 | 0.00 | 0.0 | 0.00 |
| m5-c-retention-r2-1000 | - / - | - | - | - / - | (no check line) | 11 | 0.01 | 0.01 | 0.0 | 0.14 |
| m5-c-retention-r2-adaptive | - / - | - | - | - / - | (no check line) | 105 | 0.01 | 0.16 | 0.1 | 2.07 |
| m5-c-cascade | 7.5 / 0.2 | 10 | 20.000 | 22.23 / 44.97 | OK | - | - | - | - | - |
| m5-c-chunks | 4 / 0.1 | 10 | 20.000 | 22.01 / 44.97 | OK | - | - | - | - | - |
| m5-c-vacuum | 7.5 / 0.2 | 10 | 20.000 | 22.01 / 44.97 | OK | 14 | 0.00 | 0.00 | 0.0 | 0.00 |
| m5-c-verify | 7.5 / 0.2 | 10 | 20.000 | 22.01 / 44.97 | OK | 787 | 0.00 | 0.00 | 1858.5 | 0.00 |
| m5-passB-v3q6HQ-c1 | 7.5 / 0.2 | 10 | 20.000 | 22.01 / 42.90 | OK | 576 | 1.45 | 1.46 | 190.7 | 15.00 |
| m5-s1w | 4 / 0.1 | 10 | 20.000 | 22.01 / 42.71 | OK | - | - | - | - | - |
| m5-s1w-codex | - / - | - | - | - / - | (no check line) | 9 | 0.00 | 0.00 | 0.3 | 0.00 |
| m5-base-cascade | 4 / 0.1 | 10 | 20.000 | 22.01 / 43.15 | OK | - | - | - | - | - |
| m5-hot-diag | 4 / 0.1 | 10 | 20.000 | 22.06 / 43.15 | OK | - | - | - | - | - |
| m5-hot-H_cov-anthropic | - / - | - | - | - / - | (no check line) | 6 | 0.00 | 0.00 | 0.2 | 0.00 |
| m5-hot-H_cov-codex | - / - | - | - | - / - | (no check line) | 7 | 0.00 | 0.00 | 0.2 | 0.00 |
| m5-hot-H_nocov-anthropic | - / - | - | - | - / - | (no check line) | 6 | 0.00 | 0.00 | 0.2 | 0.00 |
| m5-hot-H_nocov-codex | - / - | - | - | - / - | (no check line) | 6 | 0.00 | 0.00 | 0.2 | 0.00 |
| m5-s3-prep | 4 / 0.1 | 10 | 20.000 | 22.21 / 43.15 | OK | - | - | - | - | - |
| m5-s3-prep-drain | - / - | - | - | - / - | (no check line) | 87 | 0.01 | 0.01 | 13.8 | 0.12 |
| m5-s3-run | 4 / 0.1 | 10 | 20.000 | 22.20 / 44.94 | OK | - | - | - | - | - |
| m5-s3-run-1000-anthropic | - / - | - | - | - / - | (no check line) | 24 | 0.00 | 0.01 | 0.6 | 0.18 |
| m5-s3-run-1000-codex | - / - | - | - | - / - | (no check line) | 23 | 0.01 | 0.01 | 0.6 | 0.57 |
| m5-s3-run-adaptive-anthropic | - / - | - | - | - / - | (no check line) | 19 | 0.00 | 0.00 | 0.2 | 0.03 |
| m5-s3-run-adaptive-codex | - / - | - | - | - / - | (no check line) | 40 | 0.01 | 0.01 | 0.1 | 0.68 |

#### Teardown (2026-12-06 12:36Z)

Final state read just before: `proto` 4,489 MB and `proto_maint` 836 MB, both providers ready, not poisoned, generation 0 in each. `proto.sh teardown` (verified): "container <recorded id> removed and confirmed gone", "volume cdr-4967-a712bb0b-3bba5f26-data removed and confirmed gone", "verified, record moved aside"; `docker ps -a` lists only two containers that are not ours (both exited days earlier, untouched), `docker volume inspect cdr-4967-a712bb0b-3bba5f26-data` answers "no such volume", `resources.env` is gone. Nothing is left running. The oracle cache `m2.o_*` of the round-3 follow-up and the `m5-*` result files under `.uzi/scratch/4967-proto/` (per-run TSVs, lock-sample files, retention TSVs, logs, `disk.log`) are the only artifacts of the measurements; the databases are gone with the volume, so a re-run starts from `proto.sh create`, the seed, `d1b`/`m3` installs and `maint_run.sh setup`.
