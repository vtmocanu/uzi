# Issue #4967 M1 prototype: provider headroom read designs

Status: non-normative prototype artifacts. Nothing here is wired to a gate, a build or a deploy. Part D1a is the
infrastructure, validated at small scale: the throwaway database, the real schema, the seed, the oracle statements,
the calendar and the self-compare harness. Part D1b adds the rollup tiers, the candidate statements and lever 1,
validated for correctness at scale 0.02 (see "Part D1b"). The full-scale timings and the maintenance measurements are
added by later parts; the results section below stays open until then.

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
| `proto.sh` | creates and tears down the owned stack, disk check, peak sampler, psql passthrough |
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

## Reproduce

Run from the repository root. `TMPDIR` under the scratch directory keeps Go's temp files out of the system temp.

```sh
export TMPDIR="$PWD/.uzi/scratch/tmp"; mkdir -p "$TMPDIR"
P=prds/4967-m0/proto.sh

$P create                                   # volume, then container; records both in .uzi/scratch/4967-proto/resources.env
$P diskcheck post-create 0.5 0.1            # <phase> <docker_est_GiB> <scratch_est_GiB>; fails closed and tears down
                                            # (an unreadable free-space reading fails it too)
$P dbs                                      # databases proto (compared) and proto_poison (poison fixtures), each with the test marker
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

Correctness results of the candidates are in the section above. Full-scale timings of the compared statements and the
maintenance measurements are not recorded yet.
