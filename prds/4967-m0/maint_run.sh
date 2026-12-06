#!/usr/bin/env bash
# Issue #4967 M1 prototype (maintenance part): the copy / retention benchmark phases on database proto_maint.
# Non-normative prototype tooling; through proto.sh only (every heavy phase behind a diskcheck and wrapped in proto.sh sample).
# The caller sets TMPDIR under the scratch directory. Logs and TSVs are under .uzi/scratch/4967-proto/m5-*.
#
#   maint_run.sh build                 build the driver (copybench/main.go) in .uzi/scratch/copybench-build with a generated go.mod
#   maint_run.sh setup                 on a migrated, EMPTY proto_maint: helpers, fixture, tier set 6HQ, passes, stats, covering indexes, vacuum
#   maint_run.sh a-guard               A: uncontended guard cost (1 worker, 4 x 1000 per provider: direct INSERT, copy, direct INSERT, copy)
#   maint_run.sh a-bulk                A: 10,000 inserting copies per provider (4 workers, cap 15,000 attempts, 60 minutes)
#   maint_run.sh s1-chunk              contended sub-run: chunk replacement (m0r.pass on the current day chunk of a hot set) during the copies
#   maint_run.sh s2-cascade <victims> [rate] [delay] [first]   contended sub-run: an owner-delete cascade during the copies of the owner's identities
#                                      (victims first .. first+victims-1; first > 1 appends to the TSV of the earlier ones)
#   maint_run.sh b-ret <tag> [flags]   B: retention batches (real DeleteExpired*, default batch 1000; flags are copybench retention flags, e.g.
#                                      -ret-adaptive, -ret-batch N -ret-tables T) against now - 24h until nothing is left, no copies
#   maint_run.sh s3-prep <B-hour>      S3 preparation: move the lock-chunk boundary to <B-hour> UTC and drain everything older than B - 24h
#   maint_run.sh s3-run <B-hour> <1000|adaptive> [rate] [items]   contended sub-run: retention (cutoff now - 24h) overlapping copies that land in the previous lock chunk
#   maint_run.sh report <regex>        the markdown tables of the runs whose name matches the regex
#   maint_run.sh state                 rollup state, verify, sizes (refuses unless the database is proto_maint or holds at most 100,000 Claude
#                                      sample rows; the verify runs behind a diskcheck, inside proto.sh sample, with temp_file_limit 5GB)
#
# Part C (database proto, MAINT_DB=proto): c-prep, c-trigger, c-retention, c-cascade, c-stats <tag> (see the functions below).
# Every psql carries -v ON_ERROR_STOP=1. The driver is started only through this script.
# Guards: every session starts with a temp_file_limit (MAINT_TEMP_FILE_LIMIT, default 5GB, for the psql helper Q and, through the
# driver's -temp-file-limit, for every copybench connection); a sub-run's phase may SET its own. proto.sh sample only RECORDS peaks, it
# never stops a workload: the cap and the diskcheck before each phase are the guards. A run tag's driver outputs (.tsv/.locks/.log/.ret and the contention files) are never overwritten or
# deleted: a second run under the same tag refuses (use another tag or move the files away). Before dispatch the plan's
# (identity, bucket) pairs and (identity, observed_at) pairs must be unique. The contended sub-runs (s1-chunk, s1w, s2-cascade) end
# non-zero, verdict FAIL, when the competing pass or DELETE failed, or (s2-cascade only) the DELETE did not overlap the copy window;
# for s1-chunk and s1w the recorded blocker window brackets the whole pass loop, so their overlap column is descriptive only.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
O="$ROOT/.uzi/scratch/4967-proto"
B="$ROOT/.uzi/scratch/copybench-build"
BIN="$B/copybench"
DB="${MAINT_DB:-proto_maint}"   # part C runs with MAINT_DB=proto (the 0.5-scale compared database)
TFL="${MAINT_TEMP_FILE_LIMIT:-5GB}"
[[ "$TFL" =~ ^[0-9]+(kB|MB|GB|TB)$ ]] || { echo "maint_run.sh: MAINT_TEMP_FILE_LIMIT must look like 5GB (got '$TFL')" >&2; exit 1; }
Q() { PGOPTIONS="-c temp_file_limit=$TFL" "$P" psql -d "$DB" -v ON_ERROR_STOP=1 -X "$@"; }
step() { printf '== m5 %s\n' "$*" >&2; }
die() { echo "maint_run.sh: $*" >&2; exit 1; }

cmd_build() {
  mkdir -p "$B"
  cp "$HERE/copybench/main.go" "$B/main.go"
  cat >"$B/go.mod" <<'EOF'
module copybench

go 1.26.4

require (
	github.com/jackc/pgx/v5 v5.13.0
	github.com/jackc/pgpassfile v1.0.0
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761
	github.com/jackc/puddle/v2 v2.2.3
	golang.org/x/crypto v0.59.0
	golang.org/x/sync v0.25.0
	golang.org/x/text v0.44.0
)
EOF
  # The committed api/go.sum is the trust anchor (no GOSUMDB=off, no -mod=mod): the build is offline (GOPROXY=off, module cache) and
  # fails when a module's checksum is not in it.
  cp "$ROOT/api/go.sum" "$B/go.sum"
  (cd "$B" && GOFLAGS=-mod=readonly GOPROXY=off GOTOOLCHAIN=local GOMAXPROCS=2 go build -o copybench .)
  step "built $BIN"
}

cmd_setup() {
  "$P" diskcheck m5-maint-setup 4 0.1
  cat "$HERE/maint_funcs.sql" "$HERE/maint_fixture.sql" | Q -v n_users=120 -v per_user=10 -v hist_hours=26 -f - >"$O/m5-fixture.log" 2>&1
  Q -v action=install -v tierset=6HQ -f - <"$HERE/rollup.sql" >"$O/m5-install.log" 2>&1
  "$P" sample m5-maint-pass -- "$P" psql -d "$DB" -v ON_ERROR_STOP=1 -c "SET temp_file_limit='1GB'" -c "CALL m0r.pass('anthropic')" -c "CALL m0r.pass('codex')" >"$O/m5-pass.log" 2>&1
  local a
  for a in stats cover vacuum; do Q -v action="$a" -f - <"$HERE/rollup.sql" >"$O/m5-$a.log" 2>&1; done
  Q -c CHECKPOINT >/dev/null
}

# plan <run> <provider> <items> [idents uuid[] literal or NULL] [lo] [hi_off] [hi_abs or NULL] [conflict_every] [guard_every]
plan() {
  local run="$1" pv="$2" n="$3" ids="${4:-NULL}" lo="${5:-56 minutes}" hi="${6:-13 minutes}" abs="${7:-NULL}" ce="${8:-0}" ge="${9:-0}"
  Q -At -c "SELECT mb.make_plan('$run', '$pv', $n, $ids, '$lo', '$hi', $abs, $ce, $ge)"
}

# fresh <file>...: the outputs of a run tag are never overwritten or deleted by this script: refuse when one exists
fresh() {
  local f
  for f in "$@"; do
    [ ! -e "$f" ] || die "output $f of this run tag already exists: use another run tag or move it away (nothing is deleted here)"
  done
}

# plan_unique <run> <provider>: the plan holds items, its (identity, bucket) pairs are unique and so are its (identity, observed_at)
# pairs; anything else would let one committed row settle two copies. (make_plan gives every (identity, bucket) one observed_at
# = bucket + (20 + hash(identity) % 200) s, so the pairs are unique by construction; this checks the plan that is actually there.)
plan_unique() {
  local row n nb no
  row="$(Q -At -F ' ' -c "SELECT count(*), count(DISTINCT (ident, bucket)), count(DISTINCT (ident, observed_at)) FROM mb.plan WHERE run = '$1' AND provider = '$2'")"
  read -r n nb no <<<"$row"
  { [[ "$n" =~ ^[0-9]+$ ]] && [ "$n" -gt 0 ] && [ "$n" = "${nb:-x}" ] && [ "$n" = "${no:-x}" ]; } ||
    die "plan $1 $2 is empty or not unique (items / distinct identity+bucket / distinct identity+observed_at: $row)"
}

# contention_result <run> <provider regex> <blocker_start_ns> <blocker_end_ns> <failures>: prints one TSV line (blocker start and end,
# copy window start and end, all microseconds since the epoch; overlap yes|no|NA; verdict) and returns non-zero for FAIL: the competing
# statement or pass failed (failures is not 0), or its [start, end] does not overlap the window of the copies loaded in mb.res.
contention_result() {
  local run="$1" pv="$2" bs="$3" be="$4" fails="$5" win cs ce overlap=NA verdict=PASS
  win="$(Q -At -F ' ' -c "SELECT min(started_us), max(started_us + lat_us) FROM mb.res WHERE run = '$run' AND provider ~ '$pv'")"
  read -r cs ce <<<"$win"
  if [[ "${cs:-}" =~ ^[0-9]+$ ]] && [[ "${ce:-}" =~ ^[0-9]+$ ]]; then
    overlap=no
    if [ $((bs / 1000)) -lt "$ce" ] && [ $((be / 1000)) -gt "$cs" ]; then overlap=yes; fi
  fi
  { [ "$fails" = 0 ] && [ "$overlap" = yes ]; } || verdict=FAIL
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$((bs / 1000))" "$((be / 1000))" "${cs:-NA}" "${ce:-NA}" "$overlap" "$verdict"
  [ "$verdict" = PASS ]
}

# lines <file>: the number of lines of a file, without padding
lines() { wc -l <"$1" | tr -d ' '; }

# loaded <what> <expected> <before> <after>: the rows a \copy added must equal the expected count (a short load is a failure)
loaded() {
  [ $(($4 - $3)) = "$2" ] || die "$1: loaded $(($4 - $3)) rows, expected $2"
}

# drive <run> <provider> [driver flags...]: one copybench run on plan <run>, results loaded into mb.res (and mb.ret when -ret-out is given).
# The driver's attempts count, the TSV line count and the rows loaded into mb.res must all agree, else the run fails.
drive() {
  local run="$1" pv="$2" base attempts n before after
  shift 2
  base="$O/m5-$run-$pv"
  fresh "$base.tsv" "$base.locks" "$base.log" "$base.ret"
  plan_unique "$run" "$pv"
  local -a extra=()
  case " $* " in *" -retention "*) extra=(-ret-out "$base.ret") ;; esac
  PGDSN="$("$P" dsn "$DB")" "$BIN" copy -temp-file-limit "$TFL" -run "$run" -provider "$pv" -out "$base.tsv" -locks "$base.locks" \
    -sqlsrc "$ROOT/api/internal/store/provider_usage_history.sql.go" -retsrc "$ROOT/api/internal/store/history_retention.sql.go" \
    "${extra[@]}" "$@" 2>"$base.log" || { cat "$base.log" >&2; return 1; }
  cat "$base.log" >&2
  attempts="$(sed -n 's/^copybench: run .*: \([0-9][0-9]*\) attempts, .*/\1/p' "$base.log" | tail -1)"
  [ -n "$attempts" ] || die "drive $run $pv: no attempts line in $base.log"
  n="$(lines "$base.tsv")"
  [ "$n" = "$attempts" ] || die "drive $run $pv: the driver reports $attempts attempts but $base.tsv holds $n lines"
  before="$(Q -At -c "SELECT count(*) FROM mb.res WHERE run = '$run' AND provider = '$pv'")"
  Q -c '\copy mb.res FROM STDIN' <"$base.tsv" >/dev/null
  after="$(Q -At -c "SELECT count(*) FROM mb.res WHERE run = '$run' AND provider = '$pv'")"
  loaded "drive $run $pv" "$attempts" "$before" "$after"
  if [ -s "$base.ret" ]; then load_ret "$run" "$base.ret"; fi
}

# load_ret <run> <file>: the retention batch TSV into mb.ret, the loaded row count checked against the file's line count
load_ret() {
  local before after
  before="$(Q -At -c "SELECT count(*) FROM mb.ret WHERE run = '$1'")"
  awk -v r="$1" '{print r "\t" $0}' "$2" | Q -c '\copy mb.ret FROM STDIN' >/dev/null
  after="$(Q -At -c "SELECT count(*) FROM mb.ret WHERE run = '$1'")"
  loaded "retention $1" "$(lines "$2")" "$before" "$after"
}

# drop the plan rows of a run and provider that were never executed (not copies: their buckets may be used again)
unplan_unused() {
  Q -At -c "DELETE FROM mb.plan p WHERE p.run = '$1' AND p.provider = '$2' AND NOT EXISTS (SELECT 1 FROM mb.res r WHERE r.run = p.run AND r.provider = p.provider AND r.seq = p.seq)"
}

# db_is_small: the database is proto_maint, or it holds at most 100,000 Claude sample rows (the d1b_validate.sh guard). On the 0.5-scale
# database m0r.verify() needs work_mem 1GB and temp_file_limit 5GB and runs about 14 minutes (an unbounded run at the default work_mem
# filled the docker filesystem; see the README): there it is the separate, sampled c-verify.
db_is_small() {
  local big
  [ "$DB" = proto_maint ] && return 0
  big="$(Q -At -c "SELECT CASE WHEN to_regclass('anthropic_usage_samples') IS NULL THEN false ELSE (SELECT count(*) > 100000 FROM (SELECT 1 FROM anthropic_usage_samples LIMIT 100001) x) END")"
  [ "$big" = f ]
}

# guarded_verify <label>: m0r.verify() on a small database only, behind a diskcheck, inside proto.sh sample, with temp_file_limit set;
# prints the number of differing rows (only the command's stdout goes to $out: proto.sh sample reports on stderr). The caller decides what
# a non-zero count means.
guarded_verify() {
  local out="$O/m5-verify-$1.out" bad
  db_is_small || die "$DB is not proto_maint and holds more than 100,000 Claude sample rows: m0r.verify() is only run there by c-verify"
  "$P" diskcheck "m5-verify-$1" 4 0.1 || die "diskcheck failed before m0r.verify() ($1); proto.sh tore the stack down"
  "$P" sample "m5-verify-$1" -- "$P" psql -d "$DB" -v ON_ERROR_STOP=1 -X -q -At -c "SET temp_file_limit = '5GB'" \
    -c "SELECT COALESCE(sum(only_raw + only_rollup), 0) FROM m0r.verify()" >"$out" || { cat "$out" >&2; die "m0r.verify() failed after $1"; }
  bad="$(tail -n 1 "$out")"
  [[ "$bad" =~ ^[0-9]+$ ]] || die "m0r.verify() after $1 printed no row count ($out)"
  printf '%s\n' "$bad"
}

assert_clean() { # <label>: both providers ready and not poisoned and (small databases only) the rollups equal the raw rows
  local bad
  if db_is_small; then
    bad="$(guarded_verify "$1")"
    [ "$bad" = 0 ] || die "m0r.verify() after $1: $bad differing rows"
  fi
  Q -At -c "SELECT string_agg(provider || ' ready=' || ready || ' poisoned=' || poisoned, '; ') FROM m0r.state" | sed "s/^/state after $1: /" >&2
  [ "$(Q -At -c "SELECT count(*) FROM m0r.state WHERE NOT ready OR poisoned")" = 0 ] || die "a provider is not ready or is poisoned after $1"
}

# c-verify: m0r.verify() on the 0.5-scale database: work_mem 1GB, temp_file_limit 5GB, behind a diskcheck, sampled; every difference count must be 0
cmd_c_verify() {
  local out="$O/m5-C-verify.log"
  "$P" diskcheck m5-c-verify 7.5 0.2
  "$P" sample m5-c-verify -- "$P" psql -d "$DB" -v ON_ERROR_STOP=1 -X -At -c "SET work_mem = '1GB'" -c "SET temp_file_limit = '5GB'" \
    -c "SELECT provider || ' ' || tier || ' only_raw=' || only_raw || ' only_rollup=' || only_rollup FROM m0r.verify() ORDER BY 1" >"$out" 2>&1
  cat "$out" >&2
  [ "$(grep -c ' only_raw=0 only_rollup=0$' "$out")" = 6 ] || die "m0r.verify() is not 0 / 0 in all six tier checks"
}

sdrive() { # <phase> <run> <provider> [flags...]: drive under proto.sh sample (disk / temp peaks of the phase)
  local phase="$1"
  shift
  "$P" sample "$phase" -- "${BASH_SOURCE[0]}" _drive "$@"
}

cmd_a_guard() {
  "$P" diskcheck m5-a-guard 4 0.1
  local pv r
  for pv in anthropic codex; do
    for r in d1 c1 d2 c2; do plan "A_gc_$r" "$pv" 1000 >/dev/null; done
  done
  for pv in anthropic codex; do
    sdrive "m5-a-guard-$pv-d1" A_gc_d1 "$pv" -mode direct -workers 1
    sdrive "m5-a-guard-$pv-c1" A_gc_c1 "$pv" -mode copy -workers 1
    sdrive "m5-a-guard-$pv-d2" A_gc_d2 "$pv" -mode direct -workers 1
    sdrive "m5-a-guard-$pv-c2" A_gc_c2 "$pv" -mode copy -workers 1
  done
  assert_clean a-guard
}

cmd_a_bulk() { # [provider ...] (default: both, in this order)
  "$P" diskcheck m5-a-bulk 4 0.1
  local pv
  local -a pvs=("$@")
  [ "${#pvs[@]}" -gt 0 ] || pvs=(anthropic codex)
  for pv in "${pvs[@]}"; do
    plan A_bulk "$pv" 12000 NULL '56 minutes' '13 minutes' NULL 100 100
    sdrive "m5-a-bulk-$pv" A_bulk "$pv" -mode copy -workers 4 -target 10000 -cap 15000 -tmax 60m
    unplan_unused A_bulk "$pv" >/dev/null
  done
  assert_clean a-bulk
}

ids_of() { # <provider> <where-sql> [limit]: a uuid[] literal of identity ids
  Q -At -c "SELECT COALESCE(array_agg(id)::text, '{}') FROM (SELECT id FROM mb.ident WHERE provider = '$1' AND $2 ORDER BY n LIMIT ${3:-100000}) h"
}

# s1-chunk [hot=100] [rate=60]: copies for a hot set of identities while m0r.pass replaces the CURRENT day chunk of those identities in a loop
# (one chunk transaction per identity: exclusive advisory chunk lock, fresh-snapshot statements). One provider after the other.
# Env: S1_RUN (plan / result run name, default S1_chunk), S1_PARALLEL=1 (instead of ONE loop over all hot identities, one concurrent
# session per hot identity, each calling m0r.pass for that identity back to back for 15 s: the chunk of every hot identity is replaced
# almost continuously, the heaviest chunk-replacement load the benchmark can put on a copy).
cmd_s1_chunk() {
  local hot="${1:-100}" rate="${2:-60}" run="${S1_RUN:-S1_chunk}" par="${S1_PARALLEL:-0}" pv ids chunk stop items id bs be fails passlog cres bad=0
  local -a pids
  "$P" diskcheck m5-s1-chunk 4 0.1
  for pv in anthropic codex; do
    ids="$(ids_of "$pv" "kind = 'fleet'" "$hot")"
    chunk="$(Q -At -c "SELECT date_bin(interval '1 day', now(), m0r.chunk_origin())")"
    items="$(plan "$run" "$pv" 1500 "'$ids'::uuid[]" '56 minutes' '13 minutes')"
    step "S1 $run $pv: $items planned for $hot hot identities, chunk $chunk, parallel=$par"
    stop="$O/m5-$run-$pv.stop"
    passlog="$O/m5-$run-$pv.pass.log"
    fresh "$stop" "$passlog" "$O/m5-$run-$pv.pass.cycles" "$O/m5-$run-$pv.contention"
    bs="$(date +%s%N)"
    pids=()
    if [ "$par" = 1 ]; then
      for id in $(tr -d '{}' <<<"$ids" | tr ',' ' '); do
        Q -c "SET application_name = 'pass'" -c "DO \$\$ DECLARE t timestamptz := clock_timestamp() + interval '15 seconds'; BEGIN WHILE clock_timestamp() < t LOOP CALL m0r.pass('$pv', '$chunk'::timestamptz, ARRAY['$id']::uuid[]); END LOOP; END \$\$" >>"$O/m5-$run-$pv.pass.log" 2>&1 || echo "PASS FAILED" >>"$O/m5-$run-$pv.pass.log" &
        pids+=("$!")
      done
    else
      (
        while [ ! -e "$stop" ]; do
          Q -c "SET application_name = 'pass'" -c "CALL m0r.pass('$pv', '$chunk'::timestamptz, '$ids'::uuid[])" >>"$O/m5-$run-$pv.pass.log" 2>&1 || echo "PASS FAILED" >>"$O/m5-$run-$pv.pass.log"
          date +%s%N >>"$O/m5-$run-$pv.pass.cycles"
        done
      ) &
      pids+=("$!")
    fi
    sleep 1
    sdrive "m5-s1-chunk-$pv" "$run" "$pv" -mode copy -workers 4 -rate "$rate"
    touch "$stop"
    wait "${pids[@]}"
    be="$(date +%s%N)"
    unplan_unused "$run" "$pv" >/dev/null
    # a failed pass (its psql exited non-zero: the "PASS FAILED" marker line) or a missing pass log fails the sub-run
    if [ -f "$passlog" ]; then fails="$(grep -c '^PASS FAILED$' "$passlog" || true)"; else fails=NA; fi
    cres="$(contention_result "$run" "^$pv\$" "$bs" "$be" "$fails")" || bad=1
    printf '%s\t%s\t%s\tpass_failures=%s\n' "$run" "$pv" "$cres" "$fails" | tee "$O/m5-$run-$pv.contention" >&2
  done
  assert_clean s1-chunk
  [ "$bad" = 0 ] || die "S1 $run: verdict FAIL (a pass failed): see $O/m5-$run-*.contention"
}

# s2-cascade <victims> [rate=40] [delay=1.2] [first=1] (env S2_MODE=copy|direct, S2_PREFIX=S2, S2_HIST=26 hours of history per identity): per victim a fresh owner of 10 Claude tokens and 10 Codex accounts with 26 hours of history is created;
# copies for ITS identities (both providers, concurrently) run while the owner is deleted (DELETE FROM users, the FK cascade) after <delay> seconds.
cmd_s2_cascade() {
  local pre="${S2_PREFIX:-S2}" mode="${S2_MODE:-copy}" hours="${S2_HIST:-26}" n="${1:?victims}" rate="${2:-40}" delay="${3:-1.2}" first="${4:-1}" k uid hist ia ic t0 t1 rows delrc left cres
  "$P" diskcheck m5-s2-cascade 4 0.1
  if [ "$first" -gt 1 ]; then
    [ -e "$O/m5-$pre-cascade.tsv" ] || die "first=$first appends to $O/m5-$pre-cascade.tsv, which does not exist"
  else
    fresh "$O/m5-$pre-cascade.tsv"
    : >"$O/m5-$pre-cascade.tsv"
  fi
  for k in $(seq "$first" $((first + n - 1))); do
    hist="date_bin(interval '5 minutes', now() - interval '65 minutes', TIMESTAMPTZ '2000-01-01 00:00:00+00')"
    Q -At -c "SELECT mb.mk_identities('victim', 'v$(date +%H%M%S)$k', 1, 10, $hours, $hist)" >/dev/null
    uid="$(Q -At -c "SELECT user_id FROM mb.ident WHERE kind = 'victim' ORDER BY n DESC LIMIT 1")"
    ia="$(ids_of anthropic "user_id = '$uid'")"
    ic="$(ids_of codex "user_id = '$uid'")"
    plan "${pre}_$k" anthropic 400 "'$ia'::uuid[]" >/dev/null
    plan "${pre}_$k" codex 400 "'$ic'::uuid[]" >/dev/null
    rows="$(Q -At -c "SELECT format('%s+%s raw rows, %s rollup rows', (SELECT count(*) FROM anthropic_usage_samples WHERE user_id = '$uid'), (SELECT count(*) FROM codex_usage_samples WHERE user_id = '$uid'), (SELECT sum(c) FROM (SELECT count(*) c FROM m0r.anthropic_6h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.anthropic_1h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.anthropic_15m WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.codex_6h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.codex_1h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.codex_15m WHERE user_id = '$uid') x))")"
    # no proto.sh sample here: it waits for the temp_bytes statistic to settle (at least two polls, 2 s) before it starts its command,
    # which would delay the copies past the delete. (No CHECKPOINT and no autovacuum-idle wait is done anywhere in the maintenance timings.)
    drive "${pre}_$k" anthropic -mode "$mode" -workers 2 -rate "$rate" &
    local pa=$! rca=0 rcc=0 bad=0
    drive "${pre}_$k" codex -mode "$mode" -workers 2 -rate "$rate" &
    local pc=$!
    sleep "$delay"
    t0="$(date +%s%N)"
    delrc=0
    Q -c "SET application_name = 'cascade'" -c "DELETE FROM users WHERE id = '$uid'" >"$O/m5-$pre-$k.delete.log" 2>&1 || { delrc=$?; echo "DELETE FAILED" >>"$O/m5-$pre-$k.delete.log"; }
    t1="$(date +%s%N)"
    # the owner must be gone, else the delete did not do its job whatever psql said
    left="$(Q -At -c "SELECT count(*) FROM users WHERE id = '$uid'")" || left=NA
    [ "$left" = 0 ] || delrc=1
    # each background driver is waited on separately: `wait a b` returns only the status of b
    wait "$pa" || rca=$?
    wait "$pc" || rcc=$?
    # the blocker's start and end and the copy window (both providers) are part of the result; FAIL when the DELETE failed or
    # did not overlap the copies
    bad=0
    cres="$(contention_result "${pre}_$k" '.' "$t0" "$t1" "$delrc")" || bad=1
    printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$k" "$uid" "$(( (t1 - t0) / 1000000 ))" "$(( t0 / 1000 ))" "$rows" "$cres" | tee -a "$O/m5-$pre-cascade.tsv" >&2
    [ "$rca" = 0 ] && [ "$rcc" = 0 ] || die "S2 victim $k: a driver failed (anthropic rc=$rca, codex rc=$rcc)"
    [ "$bad" = 0 ] || die "S2 victim $k: verdict FAIL (the owner DELETE failed, the owner is still there, or the DELETE did not overlap the copy window): see $O/m5-$pre-cascade.tsv"
  done
  assert_clean s2-cascade
}

# retention <run> [driver flags...]: the real DeleteExpired* statements in a retention-like session, no copies; results into mb.ret
retention() {
  local run="$1" base
  shift
  base="$O/m5-$run"
  fresh "$base.ret" "$base.log"
  PGDSN="$("$P" dsn "$DB")" "$BIN" retention -temp-file-limit "$TFL" -ret-out "$base.ret" -retsrc "$ROOT/api/internal/store/history_retention.sql.go" "$@" 2>"$base.log" || { cat "$base.log" >&2; return 1; }
  cat "$base.log" >&2
  load_ret "$run" "$base.ret"
}

cmd__retention() { retention "$@"; }

cmd_b_ret() { # <tag> [driver flags]: every batch below now - 24h until a cycle deletes nothing (default flags: -ret-batch 1000)
  local tag="${1:?tag}"
  shift
  [ "$#" -gt 0 ] || set -- -ret-batch 1000 -ret-allow-none   # batch 1000 is expected to never commit here: that is the result
  "$P" diskcheck m5-b-ret 4 0.1
  "$P" sample "m5-b-ret-$tag" -- "${BASH_SOURCE[0]}" _retention "B_ret_$tag" "$@"
  assert_clean "b-ret-$tag"
}

# s3-prep <B-hour>: the lock-chunk boundary becomes <B-hour>:00 UTC (a multiple of the largest tier, 6 h) and every row older than
# B - 24 h is deleted (fixed cutoff, the same real statements), so that the retention backlog of the sub-run is the rows between
# B - 24 h and now - 24 h: the same lock chunk as the copies whose observed_at lies before B.
cmd_s3_prep() {
  local bh="${1:?B-hour (0, 6, 12 or 18)}" b
  case "$bh" in 0 | 6 | 12 | 18) ;; *) die "B-hour must be 0, 6, 12 or 18" ;; esac
  b="$(date -u -d "$(date -u +%Y-%m-%d) $(printf '%02d' "$bh"):00:00" +%Y-%m-%dT%H:%M:%SZ)"
  "$P" diskcheck m5-s3-prep 4 0.1
  Q -At -c "SELECT 'chunk origin ' || m0r.set_chunk_shift(interval '$bh hours')"
  step "S3 boundary B = $b; draining everything older than B - 24 h"
  "$P" sample m5-s3-prep-drain -- "${BASH_SOURCE[0]}" _retention S3_predrain -ret-adaptive -ret-batch 1000 -ret-maxfail 400 -ret-cutoff "$(date -u -d "$b - 24 hours" +%Y-%m-%dT%H:%M:%SZ)"
  assert_clean s3-prep
}

# s3-run <B-hour> <1000|adaptive> [rate=40] [items=600]: now must be in [B + 15 min, B + 50 min) of today's boundary B (the previous chunk still
# holds the observed_at window start .. B, and the retention cutoff now - 24 h lies in the same chunk). Per provider: copies for fleet
# identities with observed_at < B, concurrently with the retention loop (cutoff now - 24 h) over that provider's table, either at the
# fixed batch 1000 (a failed batch deletes nothing, so the backlog stays for the next round) or sized by the product's controller.
cmd_s3_run() {
  local bh="${1:?B-hour}" mode="${2:?1000|adaptive}" rate="${3:-40}" items="${4:-600}" pv b ok n
  local -a rflags
  case "$mode" in
    1000) rflags=(-ret-batch 1000 -ret-maxfail 50 -ret-allow-none) ;;
    adaptive) rflags=(-ret-adaptive -ret-batch 1000 -ret-maxfail 400) ;;
    *) die "mode must be 1000 or adaptive" ;;
  esac
  "$P" diskcheck m5-s3-run 4 0.1
  b="$(Q -At -c "SELECT to_char(date_bin(interval '1 day', now(), m0r.chunk_origin()) AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS+00')")"
  ok="$(Q -At -c "SELECT (now() >= TIMESTAMPTZ '$b' + interval '15 minutes' AND now() < TIMESTAMPTZ '$b' + interval '50 minutes' AND EXTRACT(hour FROM TIMESTAMPTZ '$b' AT TIME ZONE 'UTC') = $bh)")"
  [ "$ok" = t ] || die "now is not within [B + 15 min, B + 50 min) of the boundary $b (B-hour $bh)"
  for pv in anthropic codex; do
    n="$(plan "S3_$mode" "$pv" "$items" NULL '56 minutes' '13 minutes' "TIMESTAMPTZ '$b'")"
    step "S3 $mode $pv: $n copies planned with observed_at before $b"
    sdrive "m5-s3-run-$mode-$pv" "S3_$mode" "$pv" -mode copy -workers 4 -rate "$rate" -retention -ret-tables "$pv" "${rflags[@]}"
    unplan_unused "S3_$mode" "$pv" >/dev/null
  done
  assert_clean s3-run
}

# ---- part C: the 0.5-scale compared database (MAINT_DB=proto) ------------------------------------------------------------------

# c-stats <tag>: HOT / size / tuple counters of the sample tables and the rollup tables (cumulative counters: the report takes deltas)
cmd_c_stats() {
  local tag="${1:?tag}"
  fresh "$O/m5-C-stats-$tag.tsv" "$O/m5-C-stats-$tag.txt"
  Q -At -F $'\t' -c "SELECT '$tag', s.schemaname || '.' || s.relname, s.n_tup_ins, s.n_tup_upd, s.n_tup_hot_upd, s.n_tup_del, s.n_live_tup, s.n_dead_tup,
       pg_relation_size(s.relid), pg_indexes_size(s.relid), pg_total_relation_size(s.relid)
     FROM pg_stat_user_tables s
     WHERE (s.schemaname = 'public' AND s.relname IN ('anthropic_usage_samples', 'codex_usage_samples')) OR (s.schemaname = 'm0r' AND s.relname ~ '^(anthropic|codex)_')
     ORDER BY 2" >"$O/m5-C-stats-$tag.tsv"
  Q -At -c "SELECT '$tag database ' || pg_database_size('$DB')" >>"$O/m5-C-stats-$tag.txt"
  step "stats $tag written ($(wc -l <"$O/m5-C-stats-$tag.tsv") tables)"
}

cmd_c_prep() {
  "$P" diskcheck m5-c-prep 7.5 0.2
  Q -q -f - <"$HERE/maint_funcs.sql" >"$O/m5-C-prep.log" 2>&1
  Q -At -c "SELECT m0.assert_ready()" >>"$O/m5-C-prep.log"
  cmd_c_stats before
}

# c-trigger [idents=60]: three backdated days (2026-11-20 12:05 .. 2026-11-23 12:00, 864 five minute buckets) of direct single-row
# INSERT ... ON CONFLICT DO NOTHING for the first <idents> fleet identities of each provider, one autocommit statement each, one worker
# (time ordered, bucket by bucket), run name C_trig. The rollup triggers are installed: every statement pays their maintenance.
cmd_c_trigger() {
  local n="${1:-60}" pv
  "$P" diskcheck m5-c-trigger 7.5 0.2
  Q -c "DELETE FROM mb.plan WHERE run = 'C_trig'" -c "DELETE FROM mb.res WHERE run = 'C_trig'" >/dev/null
  Q -c "INSERT INTO mb.plan (run, seq, provider, user_id, ident, observed_at, bucket, kind, a_rev, a_source, a_five, a_five_reset, a_seven, a_seven_reset,
          gauge_rev, c_gen, c_credrev, c_sig, gauge_sig, c_buckets, c_expected)
        SELECT 'C_trig', (row_number() OVER (ORDER BY b.bs, i.n))::int, 'anthropic', i.user_id, i.id, b.bs + ((i.n * 7 + b.k * 13) % 250 + 10) * interval '1 second', b.bs, 'ok',
               1, CASE WHEN (i.n + b.k) % 10 = 0 THEN 'header_probe' ELSE 'usage_endpoint' END,
               CASE WHEN b.k % 20 <> 0 THEN ((i.n * 11 + b.k) % 101)::smallint END, CASE WHEN b.k % 20 <> 0 THEN b.bs + interval '2 hours' END,
               ((i.n * 7 + b.k) % 101)::smallint, b.bs + interval '3 days', 1, NULL, NULL, NULL, NULL, NULL, NULL
        FROM m0.ident i CROSS JOIN LATERAL (SELECT k, TIMESTAMPTZ '2026-11-20 12:05:00+00' + k * interval '5 minutes' AS bs FROM generate_series(0, 863) k) b
        WHERE i.provider = 'claude' AND NOT i.supp AND i.n < $n" \
    -c "INSERT INTO mb.plan (run, seq, provider, user_id, ident, observed_at, bucket, kind, a_rev, a_source, a_five, a_five_reset, a_seven, a_seven_reset,
          gauge_rev, c_gen, c_credrev, c_sig, gauge_sig, c_buckets, c_expected)
        SELECT 'C_trig', (row_number() OVER (ORDER BY b.bs, i.n))::int, 'codex', i.user_id, i.id, b.bs + ((i.n * 11 + b.k * 17) % 250 + 10) * interval '1 second', b.bs, 'ok',
               NULL, NULL, NULL, NULL, NULL, NULL, NULL, 1, 1, NULL, NULL, NULL, mb.cx_stored(i.n, b.k, b.bs)
        FROM m0.ident i CROSS JOIN LATERAL (SELECT k, TIMESTAMPTZ '2026-11-20 12:05:00+00' + k * interval '5 minutes' AS bs FROM generate_series(0, 863) k) b
        WHERE i.provider = 'codex' AND NOT i.supp AND i.n < $n" >/dev/null
  for pv in anthropic codex; do
    sdrive "m5-c-trigger-$pv" C_trig "$pv" -mode direct -workers 1 -cap 100000
  done
  assert_clean c-trigger
}

# c-retention: the real DeleteExpired* against the old data of proto. R1: a fixed mid-grain cutoff inside the sparse old range (two long-history
# identities), batch 1000. R2: a fixed mid-grain cutoff just after the dense range starts (about 200 identities), first at the fixed batch 1000
# (a failed batch deletes nothing; 10 failures stop the run), then with the product's batch controller until nothing older than the cutoff is left.
cmd_c_retention() {
  "$P" diskcheck m5-c-retention 7.5 0.2
  "$P" sample m5-c-retention-r1 -- "${BASH_SOURCE[0]}" _retention C_ret_r1 -ret-batch 1000 -ret-maxfail 10 -ret-cutoff 2026-06-02T07:23:41Z
  assert_clean c-retention-r1
  "$P" sample m5-c-retention-r2-1000 -- "${BASH_SOURCE[0]}" _retention C_ret_r2_1000 -ret-batch 1000 -ret-maxfail 10 -ret-cutoff 2026-10-07T01:07:41Z
  assert_clean c-retention-r2-1000
  "$P" sample m5-c-retention-r2-adaptive -- "${BASH_SOURCE[0]}" _retention C_ret_r2_adaptive -ret-adaptive -ret-batch 1000 -ret-maxfail 400 -ret-cutoff 2026-10-07T01:07:41Z
  assert_clean c-retention-r2-adaptive
}

# c-cascade: the owner-delete cascade of evid-0003 (timed, with the number of rows it removes)
cmd_c_cascade() {
  local uid rows ms
  "$P" diskcheck m5-c-cascade 7.5 0.2
  uid="$(Q -At -c "SELECT id FROM users WHERE email = 'evid-0003@e2e'")"
  [ -n "$uid" ] || die "evid-0003 does not exist"
  rows="$(Q -At -c "SELECT format('%s raw Claude, %s raw Codex, %s rollup rows', (SELECT count(*) FROM anthropic_usage_samples WHERE user_id = '$uid'), (SELECT count(*) FROM codex_usage_samples WHERE user_id = '$uid'),
    (SELECT sum(c) FROM (SELECT count(*) c FROM m0r.anthropic_6h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.anthropic_1h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.anthropic_15m WHERE user_id = '$uid'
      UNION ALL SELECT count(*) FROM m0r.codex_6h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.codex_1h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.codex_15m WHERE user_id = '$uid') x))")"
  Q -c '\timing on' -c "DELETE FROM users WHERE id = '$uid'" >"$O/m5-C-cascade.log" 2>&1
  ms="$(sed -n 's/^Time: \([0-9.]*\) ms.*/\1/p' "$O/m5-C-cascade.log" | tail -1)"
  printf 'evid-0003 %s: DELETE FROM users took %s ms (psql \\timing), %s\n' "$uid" "$ms" "$rows" | tee "$O/m5-C-cascade.txt" >&2
  assert_clean c-cascade
}

# c-chunks [reps=10]: chunk replacement, typical and worst case, in proto_maint. Typical: one fleet identity's day chunk (today), per provider, `reps`
# distinct identities. Worst: a day chunk (288 raw rows, 17 buckets x 2 windows each = 9,792 window rows to aggregate) of the worst-case Codex
# identity (mb.mk_worst), `reps` repetitions. Each figure is the duration m0r.pass reports for ONE identity and ONE chunk (it includes the
# enumeration of the chunk keys and the chunk transaction); the worst fixture's owner is deleted afterwards (timed).
cmd_c_chunks() {
  local reps="${1:-10}" tag="${C_CHUNKS_TAG:-}" worst="${C_CHUNKS_WORST:-1}" wid wchunk tchunk pv id i out ms
  "$P" diskcheck m5-c-chunks 4 0.1
  fresh "$O/m5-C-chunks$tag.tsv" "$O/m5-C-chunks$tag.txt"
  : >"$O/m5-C-chunks$tag.tsv"
  : >"$O/m5-C-chunks$tag.txt"
  if [ "$worst" = 1 ]; then
  Q -At -c "SELECT mb.mk_worst(72, TIMESTAMPTZ '2026-12-05 23:55:00+00')" >/dev/null
  wid="$(Q -At -c "SELECT id FROM mb.ident WHERE kind = 'worst'")"
  wchunk="$(Q -At -c "SELECT date_bin(interval '1 day', TIMESTAMPTZ '2026-12-05 12:00:00+00', m0r.chunk_origin())")"
  Q -At -c "SELECT 'worst fixture: ' || (SELECT count(*) FROM codex_usage_samples WHERE provider_account_id = '$wid') || ' raw rows, ' || (SELECT count(*) FROM m0r.codex_15m WHERE provider_account_id = '$wid') || ' 15m / ' || (SELECT count(*) FROM m0r.codex_1h WHERE provider_account_id = '$wid') || ' 1h / ' || (SELECT count(*) FROM m0r.codex_6h WHERE provider_account_id = '$wid') || ' 6h rollup rows; day chunk ' || '$wchunk' || ' holds ' || (SELECT count(*) FROM codex_usage_samples WHERE provider_account_id = '$wid' AND bucket_start >= '$wchunk' AND bucket_start < '$wchunk'::timestamptz + interval '1 day') || ' raw rows'" | tee "$O/m5-C-chunks$tag.txt" >&2
  for i in $(seq 1 "$reps"); do
    out="$(Q -c "CALL m0r.pass('codex', '$wchunk'::timestamptz, ARRAY['$wid']::uuid[])" 2>&1)"
    ms="$(sed -n 's/.*in 00:00:\([0-9.]*\),.*/\1/p' <<<"$out" | tail -1)"
    printf 'worst\tcodex\t%s\t%s\n' "$i" "$ms" >>"$O/m5-C-chunks$tag.tsv"
  done
  fi
  tchunk="$(Q -At -c "SELECT date_bin(interval '1 day', now(), m0r.chunk_origin())")"
  Q -At -c "SELECT 'typical chunk ' || '$tchunk' || ': ' || (SELECT count(*) FROM codex_usage_samples s JOIN mb.ident i ON i.id = s.provider_account_id AND i.kind = 'fleet' AND i.n = (SELECT min(n) FROM mb.ident WHERE provider = 'codex' AND kind = 'fleet') WHERE s.bucket_start >= '$tchunk') || ' raw rows for the first fleet Codex identity'" >>"$O/m5-C-chunks$tag.txt"
  for pv in anthropic codex; do
    for i in $(seq 0 $((reps - 1))); do
      id="$(Q -At -c "SELECT id FROM mb.ident WHERE provider = '$pv' AND kind = 'fleet' AND n = (SELECT min(n) FROM mb.ident WHERE provider = '$pv' AND kind = 'fleet') + $i * 7")"
      out="$(Q -c "CALL m0r.pass('$pv', '$tchunk'::timestamptz, ARRAY['$id']::uuid[])" 2>&1)"
      ms="$(sed -n 's/.*in 00:00:\([0-9.]*\),.*/\1/p' <<<"$out" | tail -1)"
      printf 'typical\t%s\t%s\t%s\n' "$pv" "$((i + 1))" "$ms" >>"$O/m5-C-chunks$tag.tsv"
    done
  done
  if [ "$worst" = 1 ]; then
    Q -c '\timing on' -c "DELETE FROM users WHERE id = (SELECT user_id FROM mb.ident WHERE kind = 'worst')" 2>&1 | sed -n 's/^Time: \([0-9.]*\) ms.*/worst fixture owner cascade: \1 ms/p' >>"$O/m5-C-chunks$tag.txt"
  fi
  cat "$O/m5-C-chunks$tag.tsv" "$O/m5-C-chunks$tag.txt" >&2
  assert_clean c-chunks
}

# s1w <B-hour> [accounts=10] [rate=40]: S1 against the WORST-case chunk replacement. The lock chunk boundary is moved to <B-hour>:00 (so the chunk that
# holds the copies' observed_at window is nearly a full day old) and `accounts` worst-case Codex accounts (17 buckets x 2 windows per row, raw rows from
# the chunk start to 65 minutes before now, about 265 rows each) are created; copies for exactly those accounts run while one session per account
# calls m0r.pass for that account's chunk back to back. The fixture's owner is deleted afterwards. Codex only.
cmd_s1w() {
  local bh="${1:?B-hour}" n="${2:-10}" rate="${3:-40}" ids chunk items id run="${S1W_RUN:-S1w_chunk}" bs be fails passlog cres bad=0
  local -a pids
  "$P" diskcheck m5-s1w 4 0.1
  Q -c "UPDATE mb.ident SET kind = 'worst_done' WHERE kind = 'worst'" >/dev/null
  Q -At -c "SELECT 'chunk origin ' || m0r.set_chunk_shift(interval '$bh hours')" >&2
  chunk="$(Q -At -c "SELECT date_bin(interval '1 day', now(), m0r.chunk_origin())")"
  Q -At -c "SELECT mb.mk_worst_set('w' || to_char(clock_timestamp(), 'HH24MISS'), $n, 24, date_bin(interval '5 minutes', now() - interval '65 minutes', TIMESTAMPTZ '2000-01-01 00:00:00+00'))" >/dev/null
  ids="$(ids_of codex "kind = 'worst'" "$n")"
  step "S1w: $(Q -At -c "SELECT count(*) || ' raw rows, ' || count(*) FILTER (WHERE bucket_start >= '$chunk') || ' of them in the current chunk' FROM codex_usage_samples WHERE provider_account_id = ANY ('$ids'::uuid[])")"
  items="$(plan "$run" codex 400 "'$ids'::uuid[]" '56 minutes' '13 minutes')"
  step "S1w codex: $items copies planned for $n worst-case accounts, chunk $chunk"
  passlog="$O/m5-$run-codex.pass.log"
  fresh "$passlog" "$O/m5-$run-codex.contention"
  bs="$(date +%s%N)"
  pids=()
  for id in $(tr -d '{}' <<<"$ids" | tr ',' ' '); do
    Q -c "SET application_name = 'pass'" -c "DO \$\$ DECLARE t timestamptz := clock_timestamp() + interval '25 seconds'; BEGIN WHILE clock_timestamp() < t LOOP CALL m0r.pass('codex', '$chunk'::timestamptz, ARRAY['$id']::uuid[]); END LOOP; END \$\$" >>"$O/m5-$run-codex.pass.log" 2>&1 || echo "PASS FAILED" >>"$O/m5-$run-codex.pass.log" &
    pids+=("$!")
  done
  sleep 1
  sdrive m5-s1w-codex "$run" codex -mode copy -workers 4 -rate "$rate"
  wait "${pids[@]}"
  be="$(date +%s%N)"
  unplan_unused "$run" codex >/dev/null
  if [ -f "$passlog" ]; then fails="$(grep -c '^PASS FAILED$' "$passlog" || true)"; else fails=NA; fi
  cres="$(contention_result "$run" '^codex$' "$bs" "$be" "$fails")" || bad=1
  printf '%s\tcodex\t%s\tpass_failures=%s\n' "$run" "$cres" "$fails" | tee "$O/m5-$run-codex.contention" >&2
  # settle every copy against the rows BEFORE the fixture is deleted
  Q -c "INSERT INTO mb.settled (run, provider, seq, bucket_row, payload_match) SELECT run, provider, seq, bucket_row, payload_match FROM mb.v_res WHERE run = '$run' ON CONFLICT DO NOTHING" >/dev/null
  Q -c "DELETE FROM users WHERE id = (SELECT user_id FROM mb.ident WHERE kind = 'worst' ORDER BY n DESC LIMIT 1)" >/dev/null
  Q -c "UPDATE mb.ident SET kind = 'worst_done' WHERE kind = 'worst'" >/dev/null
  assert_clean s1w
  [ "$bad" = 0 ] || die "S1w $run: verdict FAIL (a pass failed): see $O/m5-$run-codex.contention"
}

cmd_report() {
  Q -At -v runs="$1" -f - <"$HERE/maint_report.sql"
}

cmd_state() {
  local bad
  db_is_small || die "state: $DB is not proto_maint and holds more than 100,000 Claude sample rows (use c-verify for m0r.verify() there)"
  bad="$(guarded_verify state)"
  Q -At -c "SELECT 'state ' || provider || ' ready=' || ready || ' poisoned=' || poisoned || ' generation=' || generation FROM m0r.state ORDER BY 1" \
    -c "SELECT 'verify differing rows: $bad'" \
    -c "SELECT 'size ' || relname || ' ' || pg_size_pretty(pg_total_relation_size(c.oid)) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'm0r' AND c.relkind = 'r' AND c.relname ~ '^(anthropic|codex)_' ORDER BY 1" \
    -c "SELECT 'database ' || pg_size_pretty(pg_database_size('$DB'))"
}

main() {
  local sub="${1:-}"
  [ -n "$sub" ] || { sed -n '2,/^set -/p' "${BASH_SOURCE[0]}" | sed '$d' | sed 's/^# \{0,1\}//' >&2; exit 1; }
  shift
  case "$sub" in
    build) cmd_build ;;
    setup) cmd_setup ;;
    _drive) drive "$@" ;;
    a-guard) cmd_a_guard ;;
    a-bulk) cmd_a_bulk "$@" ;;
    s1-chunk) cmd_s1_chunk "$@" ;;
    s2-cascade) cmd_s2_cascade "$@" ;;
    _retention) cmd__retention "$@" ;;
    b-ret) cmd_b_ret "$@" ;;
    s3-prep) cmd_s3_prep "$@" ;;
    s3-run) cmd_s3_run "$@" ;;
    s1w) cmd_s1w "$@" ;;
    c-verify) cmd_c_verify ;;
    c-chunks) cmd_c_chunks "$@" ;;
    c-prep) cmd_c_prep ;;
    c-stats) cmd_c_stats "$@" ;;
    c-trigger) cmd_c_trigger "$@" ;;
    c-retention) cmd_c_retention ;;
    c-cascade) cmd_c_cascade ;;
    report) cmd_report "${1:?regex}" ;;
    state) cmd_state ;;
    *) die "unknown subcommand $sub" ;;
  esac
}

main "$@"
