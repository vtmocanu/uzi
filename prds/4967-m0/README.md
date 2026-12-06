# Issue #4967 M1 prototype: provider headroom read designs

Status: non-normative prototype artifacts. Nothing here is wired to a gate, a build or a deploy. Part D1a is the
infrastructure, validated at small scale: the throwaway database, the real schema, the seed, the oracle statements,
the calendar and the self-compare harness. Part D1b adds the rollup tiers, the candidate statements and lever 1,
validated for correctness at scale 0.02 (see "Part D1b"). The 0.5-scale timings and exactness of the first statement shape
(m1, phases P0 to P4) are recorded in "Round 1" below; "Round 2" measures a second statement shape (v2: segment arrays as
parameters, one range read per pair and tier, aggregation inside the per-pair LATERAL) on the same data, and lists the review
fixes of the prototype tooling. The maintenance measurements are added by a later part.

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
| `m1_summarize.py`, `m1_report.py`, `m1_disk_table.py` | m1: median/max per case, the (c) verdict tables, the per-phase disk table (these produced the tables below) |
| `v2.sql` | round 2: the v2 statements (`m0.v2<set>_*` mode range, `m0.v2m<set>_*` mode ranges) and the segment-array helper `m2.seg_arrays` |
| `v2_validate.sh` | round 2: one tier set end to end at scale 0.02 in a small database (strict-mode negative control, pass, vacuum, compare A for both modes) |
| `m2_timing.sql`, `m2_run.sh`, `m2_tierset.sh` | round 2: statement text and arguments (`m2.to_stmt`, `m2.mk_args`), the cached-oracle equivalence check, the timing and EXPLAIN drivers, the per-tier-set phases |
| `m2_tables.py`, `m2_plan_summary.py` | round 2: the matrices, the per-set tables and the EXPLAIN summary below |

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
(cd prds/4967-m0 && cat oracle.sql bounds.sql compare.sql) \
  | $P psql -d proto -v ON_ERROR_STOP=1 -v candidate=oracle -f -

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
- `create` refuses if the record file already exists (one stack at a time). It reports, never touches, leftover
  `cdr-4967-*` resources. Order: volume name must not exist, record the planned names, create the volume, confirm both
  labels; start the container, confirm its labels from the cidfile id, record id and mounts (the named volume must be
  mounted and be the only mount; an unexpected anonymous volume is recorded as ours and fails the setup). Every failure path tears down
  only what is recorded, after re-reading the labels, and leaves a foreign same-name object alone.
- `teardown` acts on the recorded container id and volume name only, re-reads the labels, removes, and confirms each
  is gone; a mismatch or an unreadable state leaves the object and exits non-zero. Nothing is listed, globbed,
  filtered or pruned.
- The record file is written atomically (temp file and rename), all keys of a resource in one write; the planned
  volume name, owner and nonce are recorded BEFORE the volume is created. Once the volume is recorded, any create
  failure, including an unexpected command error (an `ERR` trap), runs the verified teardown of exactly what is
  recorded; the named volume must be present in the container's mounts. A `docker run` failure whose cidfile is
  non-empty but whose container labels cannot be read is classified unknown: nothing is removed, the record stays,
  exit 5. On a verified teardown the record is moved aside. `PROTO_TEST_FAIL_AT=after-volume|after-container` forces a
  failure at that point to exercise the path (a test-only toggle).

## Disk safety

`diskcheck <phase> <docker_est_GiB> <scratch_est_GiB>` reads the free bytes of the postgres data directory
inside the container and of the scratch directory, reserves 10 GiB, and treats the two filesystems as shared
unless shown distinct (`PROTO_FS_DISTINCT=1`): the smaller free space must be at least the larger of 20 GiB and the
two estimates plus the reserve; distinct, each side must be at least the larger of 20 GiB and its own estimate plus
the reserve. A failure prints the readings, tears the stack down and exits 3, so the caller can ask the human.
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
| HQ | same | 0 / 0 | same | 0 differences | same |
| 6HQ | same | 0 / 0 | same | 0 differences | same |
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

Timings are not part of D1b. Full-scale timings and the maintenance measurements are recorded by later parts.

## Results

Two rounds: Round 1 timed the first statement shape (a plpgsql segmenter inside the statement, all pairs joined with all segments); Round 2 times
the v2 shape. Round 1 is kept as it was recorded.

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

#### Disk checks and sampled peaks (`.uzi/scratch/4967-proto/disk.log`; thresholds are max(20 GiB, estimate + 10 GiB reserve, shared filesystems summed); every check passed)

Estimates passed: P1 seed 6 / 0.2, P0 3 / 0.1, P2 each tier build 1.5 / 0.1, P3 each diagnostic object 4.5 / 0.1, P4 each comparison 7.5 / 0.2 (docker / scratch GiB).
temp_file_limit set on the measuring sessions: P0 2GB, P1 2GB, P2 1GB, P3 5GB, P4 5GB. "Free before" is the docker-side data directory and the scratch filesystem. The
temp_bytes delta is cumulative over every database (labelled so in `proto.sh`). `P2-H-verify5GB` is the first `m0r.verify()` attempt that hit 53400 (see
"Timeouts"); the sampled free space fell to 18.2 GiB during it, below the 20 GiB floor that is checked before a phase, not during one. `P0` also covers the first two aborted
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
| tuple limit of the covering index over the largest admissible Codex row | `m1_maxrow.sql`: 100 rows (10 accounts x 10 grid points) of 17 buckets, both windows, uniform id length 84 (the longest that keeps `octet_length(buckets::text) <= 4096` with worst-case digits), text length 4035 to 4046 B, `pg_column_size` 2100 B avg / 2129 max (inline, compressed) | `CREATE INDEX ... INCLUDE (buckets)` SUCCEEDED, no "index row size exceeds" error; a second fixture with alphanumeric ids (2136 B avg / 2161 max) also built; inserting the same rows into an existing covering index also succeeded | the btree item limit (2704 B) is not reached because the row compresses to about 2.1 KB; a reading that compressed less could exceed it (not demonstrated; the table CHECK keeps the text at 4096 B). Informational |

#### P2 builds, P4 timings and exactness (per tier set; build = install + one `m0r.pass` per provider, `temp_file_limit` 1GB, no 53400 in a build)

| tier set | rollup rows (Claude / Codex per tier) | rollup size | pass time (Claude + Codex) | ready | `m0r.verify()` | exactness pass A | statement equivalence |
| --- | --- | --- | --- | --- | --- | --- | --- |
| H | 1h: 224,801 / 899,506 | 236 MB | 16.6 s + 3 m 13.7 s | both true, not poisoned | 0 / 0 | 4 clock runs x 84 = 336 of 336, 0 errors, 0 differing rows, 0 failed fixture expectations | 3 cases, 0 / 0 |
| HQ | 1h as above; 15m: 899,176 / 3,597,160 | 1180 MB | 35.7 s + 6 m 17.2 s | same | 0 / 0 | 336 of 336, same | 3 cases, 0 / 0 |
| 6HQ | 6h: 37,476 / 150,072; 1h, 15m as above | 1220 MB | 43.3 s + 8 m 37.1 s | same | 0 / 0 | 336 of 336, same | 3 cases, 0 / 0 |

Pass A is the full `compare.sql` (14 calendars x 3 zones x both providers) at the four default clocks, run as four psql sessions, one per clock with `-v nows=<clock> -v
expect=84` (84 comparisons each, 336 in all; one session is about 11 minutes and a single 336-comparison session would exceed the 60-minute command deadline); the
candidate wrappers read `m0r.state`, which was ready, so the rewritten statement ran. Row order is part of every comparison. `m0r.verify()` first hit 53400 at the P2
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
$M/m2_run.sh cases range && $M/m2_run.sh oracle # once per database: cache the oracle results of the 14 equivalence cases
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
- **The statement shape mattered, much more for Claude than for Codex.** Claude admin 90d is 5 to 10 times faster in every tier set and zone (H UTC 1.435 -> 0.163 s); Codex gains 1.1 times (H Kolkata 2.922 -> 2.581 s) to 5.5 times (6HQ UTC 2.028 -> 0.369 s),
  because its cost is the number of rollup rows read and aggregated, which the shape cannot change.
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
EXPLAIN ANALYZE adds instrumentation overhead (the instrumented totals are 15 to 40 percent above the timed medians). `m2_plan_summary.py` / `m2_tables.py explain` produced the table; "per-pair LATERAL" is the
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

| phase | docker/scratch est (GiB) | reserve | threshold (GiB) | free before docker/scratch (GiB) | result | wall s | peak pgsql_tmp (GiB) | docker peak use (GiB) | scratch peak use (MiB) | temp_bytes delta cumulative (GiB) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| r2-small-db | 1.5 / 0.2 | 10 | 20.000 | 23.43 / 42.90 | OK | - | - | - | - | - |
| r2-H-build | 1.5 / 0.1 | 10 | 20.000 | 23.80 / 42.24 | OK | 204 | 0.00 | 0.23 | 1.7 | 0.00 |
| r2-oracle-cache | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 463 | 1.50 | 1.50 | 1.3 | 10.78 |
| r2-H-eq-range | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 64 | 0.00 | 0.00 | 0.3 | 0.00 |
| r2-H-v2H-timing | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 291 | 0.00 | 0.00 | 2.6 | 0.04 |
| r2-H-eq-ranges | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 21 | 0.00 | 0.00 | 0.2 | 0.00 |
| r2-H-v2mH-timing | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 84 | 0.00 | 0.00 | 1.7 | 0.04 |
| r2-H-v2mH-xs-timing | 7.5 / 0.2 | 10 | 20.000 | 23.57 / 42.75 | OK | 65 | 0.00 | 0.00 | 0.8 | 0.04 |
| r2-HQ-build | 1.5 / 0.1 | 10 | 20.000 | 23.80 / 42.75 | OK | 409 | 0.00 | 1.67 | 0.5 | 0.00 |
| r2-HQ-eq-range | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 22 | 0.00 | 0.00 | 0.2 | 0.00 |
| r2-HQ-time-range | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 94 | 0.00 | 0.00 | 1.4 | 0.04 |
| r2-HQ-eq-ranges | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 17 | 0.00 | 0.00 | 0.2 | 0.00 |
| r2-HQ-time-ranges | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 68 | 0.00 | 0.00 | 1.0 | 0.04 |
| r2-HQ-time-xs | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.75 | OK | 48 | 0.00 | 0.00 | 1.8 | 0.04 |
| r2-HQ-explain | 7.5 / 0.2 | 10 | 20.000 | 22.12 / 42.74 | OK | - | - | - | - | - |
| r2-6HQ-build | 1.5 / 0.1 | 10 | 20.000 | 23.27 / 42.75 | OK | 551 | 0.00 | 1.19 | 134.8 | 0.00 |
| r2-6HQ-eq-range | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.68 | OK | 19 | 0.00 | 0.00 | 7.7 | 0.00 |
| r2-6HQ-time-range | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.66 | OK | 75 | 0.00 | 0.00 | 3.9 | 0.04 |
| r2-6HQ-eq-ranges | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.68 | OK | 12 | 0.00 | 0.00 | 0.0 | 0.00 |
| r2-6HQ-time-ranges | 7.5 / 0.2 | 10 | 20.000 | 22.08 / 42.68 | OK | 48 | 0.00 | 0.00 | 16.6 | 0.04 |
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

#### Left in place for the next dispatch (round 2)

The owned stack is up (`.uzi/scratch/4967-proto/resources.env`: container `cdr-4967-a712bb0b-ea1470b4`, volume `cdr-4967-a712bb0b-ea1470b4-data`); database `proto` seeded at 0.5 (2484 MB), NO tier set installed
(`m0r` dropped after 6HQ, CHECKPOINT run), no covering index left. In `proto`: the `m0`, `m1` and `m2` functions and tables (`m2.o_*` the 28 cached oracle results, `m2.tcase`, `m2.eq`), the candidate functions
`m0."H_*"`, `"HQ_*"`, `"6HQ_*"`, `m0."v2*"`, `m0."v2m*"`, `m0.lever1_*`, `m0.oracle_*`; they are harmless but `m0.v2*` need a tier set with the same name installed to run. `proto_small` (scale 0.02, 129 MB) is also left for
validating edits to the scripts. Docker-side free space read 23.27 GiB at the last check.
