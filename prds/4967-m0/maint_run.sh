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
#   maint_run.sh s2-cascade <victims>  contended sub-run: an owner-delete cascade during the copies of the owner's identities
#   maint_run.sh b-ret <tag>           B: retention batches (real DeleteExpired*, batch 1000) against now - 24h until nothing is left, no copies
#   maint_run.sh s3-overlap <B-hour>   contended sub-run: retention overlapping copies in the previous lock chunk (chunk boundary at <B-hour> UTC today)
#   maint_run.sh report <regex>        the markdown tables of the runs whose name matches the regex
#   maint_run.sh state                 rollup state, verify, sizes
#
# Every psql carries -v ON_ERROR_STOP=1. The driver is started only through this script.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
O="$ROOT/.uzi/scratch/4967-proto"
B="$ROOT/.uzi/scratch/copybench-build"
BIN="$B/copybench"
DB=proto_maint
Q() { "$P" psql -d "$DB" -v ON_ERROR_STOP=1 -X "$@"; }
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
  (cd "$B" && GOFLAGS=-mod=mod GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOMAXPROCS=2 go build -o copybench .)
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

# drive <run> <provider> [driver flags...]: one copybench run on plan <run>, results loaded into mb.res (and mb.ret when -ret-out is given)
drive() {
  local run="$1" pv="$2" base
  shift 2
  base="$O/m5-$run-$pv"
  rm -f "$base.tsv" "$base.locks" "$base.log" "$base.ret"
  local -a extra=()
  case " $* " in *" -retention "*) extra=(-ret-out "$base.ret") ;; esac
  PGDSN="$("$P" dsn "$DB")" "$BIN" copy -run "$run" -provider "$pv" -out "$base.tsv" -locks "$base.locks" \
    -sqlsrc "$ROOT/api/internal/store/provider_usage_history.sql.go" -retsrc "$ROOT/api/internal/store/history_retention.sql.go" \
    "${extra[@]}" "$@" 2>"$base.log" || { cat "$base.log" >&2; return 1; }
  cat "$base.log" >&2
  Q -c '\copy mb.res FROM STDIN' <"$base.tsv" >/dev/null
  if [ -s "$base.ret" ]; then awk -v r="$run" '{print r "\t" $0}' "$base.ret" | Q -c '\copy mb.ret FROM STDIN' >/dev/null; fi
}

# drop the plan rows of a run and provider that were never executed (not copies: their buckets may be used again)
unplan_unused() {
  Q -At -c "DELETE FROM mb.plan p WHERE p.run = '$1' AND p.provider = '$2' AND NOT EXISTS (SELECT 1 FROM mb.res r WHERE r.run = p.run AND r.provider = p.provider AND r.seq = p.seq)"
}

assert_clean() { # <label>: the rollups equal the raw rows and both providers are ready and not poisoned
  local bad
  bad="$(Q -At -c "SELECT COALESCE(sum(only_raw + only_rollup), 0) FROM m0r.verify()")"
  [ "$bad" = 0 ] || die "m0r.verify() after $1: $bad differing rows"
  Q -At -c "SELECT string_agg(provider || ' ready=' || ready || ' poisoned=' || poisoned, '; ') FROM m0r.state" | sed "s/^/state after $1: /" >&2
  [ "$(Q -At -c "SELECT count(*) FROM m0r.state WHERE NOT ready OR poisoned")" = 0 ] || die "a provider is not ready or is poisoned after $1"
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
cmd_s1_chunk() {
  local hot="${1:-100}" rate="${2:-60}" pv ids chunk stop pid items
  "$P" diskcheck m5-s1-chunk 4 0.1
  for pv in anthropic codex; do
    ids="$(ids_of "$pv" "kind = 'fleet'" "$hot")"
    chunk="$(Q -At -c "SELECT date_bin(interval '1 day', now(), m0r.chunk_origin())")"
    items="$(plan "S1_chunk" "$pv" 1500 "'$ids'::uuid[]" '56 minutes' '13 minutes')"
    step "S1 $pv: $items planned for $hot hot identities, chunk $chunk"
    stop="$O/m5-S1-$pv.stop"
    rm -f "$stop" "$O/m5-S1-$pv.pass.log"
    (
      while [ ! -e "$stop" ]; do
        Q -c "SET application_name = 'pass'" -c "CALL m0r.pass('$pv', '$chunk'::timestamptz, '$ids'::uuid[])" >>"$O/m5-S1-$pv.pass.log" 2>&1 || echo "PASS FAILED" >>"$O/m5-S1-$pv.pass.log"
        date +%s%N >>"$O/m5-S1-$pv.pass.cycles"
      done
    ) &
    pid=$!
    sleep 1
    sdrive "m5-s1-chunk-$pv" S1_chunk "$pv" -mode copy -workers 4 -rate "$rate"
    touch "$stop"
    wait "$pid"
    grep -c 'FAILED' "$O/m5-S1-$pv.pass.log" || true
    unplan_unused S1_chunk "$pv" >/dev/null
  done
  assert_clean s1-chunk
}

# s2-cascade <victims> [rate=40] [delay=1.2]: per victim a fresh owner of 10 Claude tokens and 10 Codex accounts with 26 hours of history is created;
# copies for ITS identities (both providers, concurrently) run while the owner is deleted (DELETE FROM users, the FK cascade) after <delay> seconds.
cmd_s2_cascade() {
  local n="${1:?victims}" rate="${2:-40}" delay="${3:-1.2}" k uid hist ia ic t0 t1 rows
  "$P" diskcheck m5-s2-cascade 4 0.1
  : >"$O/m5-S2-cascade.tsv"
  for k in $(seq 1 "$n"); do
    hist="date_bin(interval '5 minutes', now() - interval '65 minutes', TIMESTAMPTZ '2000-01-01 00:00:00+00')"
    Q -At -c "SELECT mb.mk_identities('victim', 'v$(date +%H%M%S)$k', 1, 10, 26, $hist)" >/dev/null
    uid="$(Q -At -c "SELECT user_id FROM mb.ident WHERE kind = 'victim' ORDER BY n DESC LIMIT 1")"
    ia="$(ids_of anthropic "user_id = '$uid'")"
    ic="$(ids_of codex "user_id = '$uid'")"
    plan "S2_$k" anthropic 400 "'$ia'::uuid[]" >/dev/null
    plan "S2_$k" codex 400 "'$ic'::uuid[]" >/dev/null
    rows="$(Q -At -c "SELECT format('%s+%s raw rows, %s rollup rows', (SELECT count(*) FROM anthropic_usage_samples WHERE user_id = '$uid'), (SELECT count(*) FROM codex_usage_samples WHERE user_id = '$uid'), (SELECT sum(c) FROM (SELECT count(*) c FROM m0r.anthropic_6h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.anthropic_1h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.anthropic_15m WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.codex_6h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.codex_1h WHERE user_id = '$uid' UNION ALL SELECT count(*) FROM m0r.codex_15m WHERE user_id = '$uid') x))")"
    # no proto.sh sample here: its quiescence wait before the command would delay the copies past the delete
    drive "S2_$k" anthropic -mode copy -workers 2 -rate "$rate" &
    local pa=$!
    drive "S2_$k" codex -mode copy -workers 2 -rate "$rate" &
    local pc=$!
    sleep "$delay"
    t0="$(date +%s%N)"
    Q -c "SET application_name = 'cascade'" -c "DELETE FROM users WHERE id = '$uid'" >"$O/m5-S2-$k.delete.log" 2>&1 || echo "DELETE FAILED" >>"$O/m5-S2-$k.delete.log"
    t1="$(date +%s%N)"
    wait "$pa" "$pc"
    printf '%s\t%s\t%s\t%s\t%s\n' "$k" "$uid" "$(( (t1 - t0) / 1000000 ))" "$(( t0 / 1000 ))" "$rows" | tee -a "$O/m5-S2-cascade.tsv" >&2
  done
  assert_clean s2-cascade
}

cmd_report() {
  Q -At -v runs="$1" -f - <"$HERE/maint_report.sql"
}

cmd_state() {
  Q -At -c "SELECT 'state ' || provider || ' ready=' || ready || ' poisoned=' || poisoned || ' generation=' || generation FROM m0r.state ORDER BY 1" \
    -c "SELECT 'verify differing rows: ' || COALESCE(sum(only_raw + only_rollup), 0) FROM m0r.verify()" \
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
    report) cmd_report "${1:?regex}" ;;
    state) cmd_state ;;
    *) die "unknown subcommand $sub" ;;
  esac
}

main "$@"
