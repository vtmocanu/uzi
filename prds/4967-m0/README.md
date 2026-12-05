# Issue #4967 M1 prototype: provider headroom read designs

Status: non-normative prototype artifacts. Nothing here is wired to a gate, a build or a deploy. Part D1a is the
infrastructure, validated at small scale: the throwaway database, the real schema, the seed, the oracle statements,
the calendar and the self-compare harness. Part D1b adds the rollup tiers, the candidate statements and lever 1,
validated for correctness at scale 0.02 (see "Part D1b"). The full-scale timings and the maintenance measurements are
added by later parts; the results section below stays open until then.

## Purpose

Issue #4967 asks for the read design of the Capacity "provider headroom" history, the follow-up to
`prds/4894-capacity-provider-headroom-read.md` (see its Decision Log: the four raw statements measured 7.7 s on the
admin all-users 7d case at 0.1 scale and cannot meet the 4 s bound at full scale). This directory holds a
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
| `compare.sql` | the per-case bidirectional EXCEPT ALL harness over 16 cases and both providers |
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
$P dbs                                      # databases proto (compared) and proto_poison (poison fixtures), each with the test marker
$P migrate proto                            # the repo's real goose migrations, see Schema
$P migrate proto_poison

# seed (scale 0.02 here; 1 is the full seed of 5,394,240 rows per table). The sampler wraps the command.
$P diskcheck seed 1 0.1
$P sample seed -- $P psql -d proto -v scale=0.02 -v now=2026-11-20T12:00:00Z -f - < prds/4967-m0/seed.sql

# oracle self-compare: all 16 cases, both providers; exits non-zero on any difference or error
cat prds/4967-m0/oracle.sql prds/4967-m0/bounds.sql prds/4967-m0/compare.sql \
  | $P psql -d proto -v now=2026-11-20T12:00:00Z -v candidate=oracle -f -

$P teardown                                 # verified removal of the recorded container and volume
```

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
- the supplementary fixture (user `evid-0060@e2e`, in all-users scope only) adds 48 Claude and 61 Codex rows at
  scale 0.02, a few hundred at any scale. It is counted apart from the 5,394,240 rows per table of the harness
  plan, which the script asserts exactly at scale 1.

### Calendar

`bounds.sql` is limited to non-DST zones; UTC and Asia/Kolkata are the only zones M1 uses. For `window=all`
the history start is the Monday (local) of the earliest sample's local date across both provider tables of the
scope, a stand-in for the earliest run, because the prototype database has no runs.

### Compare harness

Per case one `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY` covers both providers and both sides. The temp
tables are created before the `BEGIN`. Each side is inserted with a `row_number()` over the statement's own
`ORDER BY` keys, then both `EXCEPT ALL` directions are counted. The session `TimeZone` is set to a zone different
from the case's. `statement_timeout` is off. A PREPAREd statement cannot feed an `INSERT ... SELECT`, so
`compare.sql` wraps the statement text read back from `pg_prepared_statements` (verbatim) as the body of a SQL
function; a candidate supplies four functions named `m0.<candidate>_{owner,all}_{claude,codex}` with the
oracle's arguments and result columns and runs with `-v candidate=<name>`.

## Owned-resource protocol (summary)

- Names: container `cdr-4967-<RUN>-<SFX>`, volume `cdr-4967-<RUN>-<SFX>-data`, both labelled `cdr.owner` and
  `cdr.nonce`; `RUN` is the attempt id prefix, `SFX` is 8 random hex characters.
- `create` refuses if the record file already exists (one stack at a time). It reports, never touches, leftover
  `cdr-4967-*` resources. Order: volume must not exist, create it, confirm both labels, record it; start the
  container, confirm its labels from the cidfile id, record id and mounts (the named volume must be the only
  mount; an unexpected anonymous volume is recorded as ours and fails the setup). Every failure path tears down
  only what is recorded, after re-reading the labels, and leaves a foreign same-name object alone.
- `teardown` acts on the recorded container id and volume name only, re-reads the labels, removes, and confirms each
  is gone; a mismatch or an unreadable state leaves the object and exits non-zero. Nothing is listed, globbed,
  filtered or pruned.
- The record file is written atomically (temp file and rename). On a verified teardown it is moved aside.

## Disk safety

`diskcheck <phase> <docker_est_GiB> <scratch_est_GiB>` reads the free bytes of the postgres data directory
inside the container and of the scratch directory, reserves 10 GiB, and treats the two filesystems as shared
unless shown distinct (`PROTO_FS_DISTINCT=1`): the smaller free space must be at least the larger of 20 GiB and the
two estimates plus the reserve; distinct, each side must be at least the larger of 20 GiB and its own estimate plus
the reserve. A failure prints the readings, tears the stack down and exits 3, so the caller can ask the human.
Every check is one line in `.uzi/scratch/4967-proto/disk.log`. `sample <phase> -- <command...>` runs a command
while sampling, about once a second, the free bytes of both sides and the size of the postgres temp directory
(`pg_ls_tmpdir()`, superuser), then logs the maxima, the minimum free space and the cumulative
`pg_stat_database.temp_bytes` delta (labelled cumulative: it counts every database since the stats reset).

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
```

Correctness results (compare A at the seed clock 2026-11-20T12:00:00Z, compare B at the off-grid clock 12:37:12Z after
the trigger path; every compare is 16 cases x 2 providers = 32 comparisons):

| candidate | segmenter tiling | m0r.verify after the pass | compare A | trigger path (13 verifies) | compare B |
| --- | --- | --- | --- | --- | --- |
| H | 312 scenarios, 0 failures | 0 / 0 | 32 of 32, 0 errors, 0 differing rows | 0 differences | 32 of 32, 0 errors, 0 differing rows |
| HQ | same | 0 / 0 | same | 0 differences | same |
| 6HQ | same | 0 / 0 | same | 0 differences | same |
| lever1 | n/a | n/a | 32 of 32, 0 errors, 0 differing rows | n/a | n/a |

The trigger path (`trigger_path.sql`): direct inserts at 12:00 to 12:35 (both providers, ON CONFLICT DO NOTHING,
single-row statements up to 12:59:55, so the grain containing now holds rows at or after now), mid-grain deletes and
re-inserts that differ, the Kolkata half-hour edge, a whole-grain delete, a retention-style
`bucket_start < 2026-11-15 07:23:41` delete, the cascade of a throwaway user and of fleet user evid-0030, UPDATE
rejection, and the READ COMMITTED fail-closed check for INSERT and DELETE; `m0r.verify()` is zero after each step.
Sensitivity: corrupting one rollup row per provider makes compare fail (16 differing rows) and `m0r.repair` restores it.
Poison (`poison.sql`, database `proto_poison`): 3,960 w/p/rd combinations agree with the reader's casts; 19 insert
cases (10 that must poison, 9 that must not) behave as specified and no insert raises; the pass keeps the state
poisoned while poison rows exist, repair after deleting them flips it back; TRUNCATE empties the rollups; raw rows of
a missing owner are poison in the pass. Concurrency (`hammer.sql`): four writers plus a pass and a repair, no
deadlock, `m0r.verify()` zero.

Timings are not part of D1b. Full-scale timings and the maintenance measurements are recorded by later parts.

## Results

Correctness results of the candidates are in the section above. Full-scale timings of the compared statements and the
maintenance measurements are not recorded yet.
