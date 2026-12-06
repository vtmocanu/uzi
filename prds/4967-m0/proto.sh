#!/usr/bin/env bash
# Issue #4967 M1 prototype driver: a throwaway postgres:18.7 container with an OWNED-RESOURCE
# protocol, a disk-safety check and a peak sampler. Non-normative prototype tooling; not wired to
# any gate. See README.md in this directory.
#
#   proto.sh create                              create the volume and container (one owned stack at a time)
#   proto.sh dbs [db...]                         create databases (default proto and proto_poison), apply the test marker
#   proto.sh migrate <db>                        run the repo's goose migrations into <db> (via one store LiveDB test)
#   proto.sh psql [psql args...]                 psql as superuser inside the recorded container (reads stdin)
#   proto.sh dsn <db>                            print a loopback DSN for <db> (contains the throwaway password)
#   proto.sh diskcheck <phase> <docker_GiB> <scratch_GiB>
#   proto.sh sample <phase> -- <command...>      run a command while sampling disk and temp usage
#   proto.sh status                              show the recorded resources (no secrets)
#   proto.sh teardown                            verified removal of the recorded container and volume only
#
# Exit codes: 0 ok, 1 failure, 2 refused (a stack is already recorded), 3 disk check failed
# (teardown already ran), 4 name collision (nothing of the other party touched), 5 unknown state (a label
# read failed on something that is ours by construction: nothing removed, the record kept).
#
# Setup failures: once create has recorded the volume, ANY failure (an explicit check or an unexpected
# command error, through an ERR trap) runs the verified teardown of exactly what is recorded.
# Environment: PROTO_RUN, PROTO_IMAGE, PROTO_SHM_SIZE (default 1g), PROTO_FS_DISTINCT=1 (see diskcheck).
#
# Owned-resource protocol: every docker object this script touches was created by this script, is
# named cdr-4967-<RUN>-<SFX>[-data], carries the labels cdr.owner and cdr.nonce, and is recorded in
# resources.env BEFORE anything depends on it. Teardown acts on the recorded ids and names only,
# after re-reading the labels. It never lists, globs, filters or prunes.
set -Eeuo pipefail
umask 077

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
STATE="$ROOT/.uzi/scratch/4967-proto"
REC="$STATE/resources.env"
CIDFILE="$STATE/container.cid"
DISKLOG="$STATE/disk.log"
PWFILE="$STATE/pgpassword"
RUN="${PROTO_RUN:-a712bb0b}"
IMAGE="${PROTO_IMAGE:-postgres:18.7}"
RESERVE_GIB=10
FLOOR_GIB=20

err() { printf 'proto.sh: %s\n' "$*" >&2; }
say() { printf '%s\n' "$*" >&2; }
die() { err "$*"; exit 1; }

usage() {
  sed -n "2,/^set -/p" "${BASH_SOURCE[0]}" | sed '$d' | sed 's/^# \{0,1\}//' >&2
  exit 1
}

# ---- record file --------------------------------------------------------------------------------

rec_get() {
  [ -f "$REC" ] || return 0
  sed -n "s/^$1=//p" "$REC" | head -n 1
}

# rec_put KEY VALUE [KEY VALUE ...] rewrites the whole record through a temp file in the same directory
# and mv, so a reader never sees a half-written file. Several pairs are written in ONE atomic rename, so
# a kill can never leave a record that has some of a resource's keys but not the others (OWNER and NONCE
# without VOLUME, say, which teardown would then report as nothing left to remove).
rec_put() {
  local tmp k pat=""
  local -a args=("$@")
  { [ "${#args[@]}" -ge 2 ] && [ $((${#args[@]} % 2)) -eq 0 ]; } || return 1
  for ((k = 0; k < ${#args[@]}; k += 2)); do pat="${pat}${pat:+|}${args[k]}"; done
  tmp="$(mktemp "$STATE/resources.env.XXXXXX")"
  {
    if [ -f "$REC" ]; then grep -Ev "^($pat)=" "$REC" || true; fi
    for ((k = 0; k < ${#args[@]}; k += 2)); do printf '%s=%s\n' "${args[k]}" "${args[k + 1]}"; done
  } >"$tmp"
  mv "$tmp" "$REC"
}

# ---- docker helpers -----------------------------------------------------------------------------

# obj_state container|volume NAME prints present, absent or unknown. Only a "No such" message from a
# failed inspect counts as absent; any other failure is unknown and never read as gone.
obj_state() {
  local out rc=0
  out="$(docker "$1" inspect "$2" 2>&1 >/dev/null)" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo present
  elif printf '%s' "$out" | grep -qi 'no such'; then
    echo absent
  else
    echo unknown
  fi
}

ctr_ident() {
  docker container inspect --format '{{.Id}} {{index .Config.Labels "cdr.owner"}} {{index .Config.Labels "cdr.nonce"}}' "$1"
}

vol_ident() {
  docker volume inspect --format '{{index .Labels "cdr.owner"}} {{index .Labels "cdr.nonce"}}' "$1"
}

need_cid() {
  local cid
  cid="$(rec_get CONTAINER_ID)"
  [ -n "$cid" ] || die "no container is recorded in $REC (run: proto.sh create)"
  printf '%s' "$cid"
}

dexec() {
  local cid
  cid="$(need_cid)"
  docker exec -i "$cid" "$@"
}

# ---- teardown -----------------------------------------------------------------------------------

# do_teardown removes ONLY what resources.env records, in order container then volume, re-reading the
# labels first and confirming each removal. Any mismatch or unreadable state leaves the object, reports
# it and returns non-zero. On full success the record is moved aside so a later create may proceed.
do_teardown() {
  local rc=0 cid vol anon owner nonce st got ctr_gone=1 a
  if [ ! -f "$REC" ]; then
    say "teardown: nothing recorded"
    return 0
  fi
  owner="$(rec_get OWNER)"
  nonce="$(rec_get NONCE)"
  cid="$(rec_get CONTAINER_ID)"
  vol="$(rec_get VOLUME)"
  anon="$(rec_get ANON_VOLUMES)"
  if [ -n "$cid" ]; then
    st="$(obj_state container "$cid")"
    case "$st" in
      absent) say "teardown: container $cid already absent" ;;
      unknown)
        err "teardown: cannot tell whether container $cid exists; leaving it"
        rc=1
        ctr_gone=0
        ;;
      present)
        got="$(ctr_ident "$cid")"
        if [ "$got" = "$cid $owner $nonce" ]; then
          docker rm -f -v "$cid" >/dev/null || true
          if [ "$(obj_state container "$cid")" = absent ]; then
            say "teardown: container $cid removed and confirmed gone"
          else
            err "teardown: container $cid is still present after rm"
            rc=1
            ctr_gone=0
          fi
        else
          err "teardown: container $cid labels do not match the record ($got); leaving it"
          rc=1
          ctr_gone=0
        fi
        ;;
    esac
  fi
  if [ "$ctr_gone" -eq 1 ]; then
    for a in ${anon//,/ }; do
      if [ "$(obj_state volume "$a")" = present ]; then
        docker volume rm "$a" >/dev/null || true
        if [ "$(obj_state volume "$a")" = absent ]; then
          say "teardown: recorded anonymous volume $a removed and confirmed gone"
        else
          err "teardown: recorded anonymous volume $a is still present"
          rc=1
        fi
      fi
    done
    if [ -n "$vol" ]; then
      st="$(obj_state volume "$vol")"
      case "$st" in
        absent) say "teardown: volume $vol already absent" ;;
        unknown)
          err "teardown: cannot tell whether volume $vol exists; leaving it"
          rc=1
          ;;
        present)
          got="$(vol_ident "$vol")"
          if [ "$got" = "$owner $nonce" ]; then
            docker volume rm "$vol" >/dev/null || true
            if [ "$(obj_state volume "$vol")" = absent ]; then
              say "teardown: volume $vol removed and confirmed gone"
            else
              err "teardown: volume $vol is still present after rm"
              rc=1
            fi
          else
            err "teardown: volume $vol labels do not match the record ($got); leaving it"
            rc=1
          fi
          ;;
      esac
    fi
  elif [ -n "$vol" ]; then
    err "teardown: volume $vol left in place because the container is not confirmed gone"
  fi
  if [ "$rc" -eq 0 ]; then
    mv "$REC" "$STATE/resources.env.torn-down.$(date +%s)"
    rm -f "$CIDFILE" "$PWFILE"
    say "teardown: verified, record moved aside"
  fi
  return "$rc"
}

fail_setup() {
  trap - ERR
  err "$1"
  do_teardown || err "teardown reported a problem; inspect $REC"
  exit "${2:-1}"
}

# leave_unknown is for a state we cannot classify (a label read failed on a container we know is ours by
# construction): nothing is removed, the record stays so a later `teardown` re-reads and decides.
leave_unknown() {
  trap - ERR
  err "$1"
  err "unknown state: every docker object and the record $REC are left in place; inspect, then run proto.sh teardown"
  exit 5
}

# create_failed is the ERR trap while create runs after the volume is recorded: any unexpected command
# failure (an inspect, a pipeline, a record write) goes through the same teardown as an explicit failure.
create_failed() {
  local rc="$1" line="$2"
  trap - ERR
  fail_setup "unexpected failure (exit $rc, proto.sh line $line) during create; tearing down the recorded stack"
}

# test_fail <point> forces a failure at a named point when PROTO_TEST_FAIL_AT=<point>; a test-only toggle
# (it exists to exercise the setup-failure path, never set it otherwise).
test_fail() {
  [ "${PROTO_TEST_FAIL_AT:-}" != "$1" ] || false
}

# ---- create -------------------------------------------------------------------------------------

wait_ready() {
  local cid="$1" i
  for i in $(seq 1 150); do
    if docker exec "$cid" pg_isready -q -h 127.0.0.1 -U postgres 2>/dev/null; then
      return 0
    fi
    sleep 1
    [ "$i" -lt 150 ] || return 1
  done
}

cmd_create() {
  local sfx owner ctr vol pw run_rc=0 id got st mounts rows port line typ name dest found=0 bad=0 anon=""
  command -v docker >/dev/null || die "docker not found"
  command -v openssl >/dev/null || die "openssl not found"
  mkdir -p "$STATE"
  if [ -e "$REC" ]; then
    err "refusing to create: $REC already records resources (one owned stack at a time):"
    sed -E 's/^(MOUNTS_JSON)=.*/\1=<elided>/' "$REC" >&2
    exit 2
  fi
  # Report, never touch, anything left over from an earlier attempt.
  line="$( { docker ps -a --format '{{.Names}}' | grep '^cdr-4967-' || true; } | tr '\n' ' ')"
  [ -z "$line" ] || say "NOTICE: pre-existing cdr-4967-* containers (not ours, not touched): $line"
  line="$( { docker volume ls --format '{{.Name}}' | grep '^cdr-4967-' || true; } | tr '\n' ' ')"
  [ -z "$line" ] || say "NOTICE: pre-existing cdr-4967-* volumes (not ours, not touched): $line"

  sfx="$(openssl rand -hex 4)"
  owner="uzi-run-4967-${RUN}"
  ctr="cdr-4967-${RUN}-${sfx}"
  vol="cdr-4967-${RUN}-${sfx}-data"

  # (1) The volume name must be free.
  st="$(obj_state volume "$vol")"
  case "$st" in
    present)
      err "collision: volume $vol already exists; touching nothing"
      exit 4
      ;;
    unknown) die "cannot tell whether volume $vol exists; touching nothing" ;;
  esac

  # (2) Record the planned names, ALL keys in one atomic write, BEFORE the volume exists: a kill after the
  # create leaves a record that names it, and teardown on a name that was never created reads "absent".
  rec_put RUN "$RUN" OWNER "$owner" NONCE "$sfx" VOLUME "$vol" VOLUME_LABELS "cdr.owner=$owner,cdr.nonce=$sfx" \
    CONTAINER_NAME_PLANNED "$ctr" IMAGE "$IMAGE"
  trap 'create_failed $? $LINENO' ERR
  if ! docker volume create --label "cdr.owner=$owner" --label "cdr.nonce=$sfx" "$vol" >/dev/null; then
    fail_setup "docker volume create failed; tearing down what is recorded"
  fi
  # Prove both labels are ours (docker returns an existing same-name volume silently).
  got="$(vol_ident "$vol" 2>/dev/null || true)"
  # The volume was created one line above by this script, so an unreadable inspect (an empty answer) is an UNKNOWN
  # state, not a foreign collision: nothing is removed, the record stays, exit 5.
  [ -n "$got" ] || leave_unknown "volume $vol was just created (ours by construction) but its labels could not be read"
  if [ "$got" != "$owner $sfx" ]; then
    trap - ERR
    err "collision: volume $vol exists but its labels are '$got', not ours; removing only our record, touching nothing else"
    mv "$REC" "$STATE/resources.env.not-ours.$(date +%s)"
    exit 4
  fi
  say "recorded volume $vol (labels confirmed)"
  test_fail after-volume

  # (3) The container. The password is random per stack and lives only in a 0600 file in the scratch dir.
  pw="$(openssl rand -hex 16)"
  printf '%s\n' "$pw" >"$PWFILE"
  rm -f "$CIDFILE"
  # 1g, not docker's 64 MB /dev/shm default: parallel queries allocate dynamic shared memory there (as the
  # repo's e2e/run-store-it.sh does).
  local -a shm=(--shm-size "${PROTO_SHM_SIZE:-1g}")
  POSTGRES_PASSWORD="$pw" docker run -d --cidfile "$CIDFILE" --name "$ctr" \
    --label "cdr.owner=$owner" --label "cdr.nonce=$sfx" \
    -p 127.0.0.1::5432 -e POSTGRES_PASSWORD "${shm[@]}" \
    -v "$vol:/var/lib/postgresql" "$IMAGE" \
    -c shared_buffers=128MB -c max_parallel_workers_per_gather=2 -c work_mem=4MB -c jit=off \
    -c max_parallel_maintenance_workers=0 >/dev/null || run_rc=$?
  if [ "$run_rc" -ne 0 ]; then
    err "docker run failed (rc=$run_rc)"
    id=""
    if [ -s "$CIDFILE" ]; then
      # The cidfile was removed above and is written by our docker run only, so the id in it is ours by
      # construction. Record it either way; teardown re-reads the labels before removing anything.
      id="$(cat "$CIDFILE")"
      rec_put CONTAINER_ID "$id" CONTAINER_NAME "$ctr"
      got="$(ctr_ident "$id" 2>/dev/null || true)"
      if [ "$got" = "$id $owner $sfx" ]; then
        fail_setup "the container was created (ours, labels confirmed) but did not start; tearing down"
      fi
      st="$(obj_state container "$id")"
      case "$st" in
        absent) fail_setup "the container in the cidfile is gone; tearing down our recorded volume" ;;
        present) [ -z "$got" ] || fail_setup "cidfile holds $id but its labels are '$got', not ours; leaving that container alone, tearing down only our volume" ;;
      esac
      leave_unknown "cidfile holds $id (ours by construction) but its labels could not be read (container state: $st)"
    fi
    st="$(obj_state container "$ctr")"
    if [ "$st" = present ]; then
      got="$(ctr_ident "$ctr" 2>/dev/null || true)"
      id="${got%% *}"
      if [ "$got" = "$id $owner $sfx" ]; then
        rec_put CONTAINER_ID "$id" CONTAINER_NAME "$ctr"
        fail_setup "the container $ctr exists with our labels but docker run failed; tearing down"
      fi
      [ -n "$got" ] || leave_unknown "a container named $ctr exists but its labels could not be read"
      fail_setup "collision: a container named $ctr exists without our nonce ('$got'); leaving it untouched, tearing down only our volume" 4
    fi
    [ "$st" != unknown ] || leave_unknown "docker run failed and the state of a container named $ctr cannot be read"
    fail_setup "docker run failed and no container named $ctr was found (state: $st); tearing down our recorded volume"
  fi

  # (4) Confirm and record the container, then the mounts.
  id="$(cat "$CIDFILE" 2>/dev/null || true)"
  [ -n "$id" ] || fail_setup "docker run succeeded but the cidfile is empty; cannot confirm ownership"
  got="$(ctr_ident "$id" 2>/dev/null || true)"
  if [ -z "$got" ]; then
    rec_put CONTAINER_ID "$id" CONTAINER_NAME "$ctr"
    leave_unknown "container $id (from our cidfile) started but its labels could not be read"
  fi
  if [ "$got" != "$id $owner $sfx" ]; then
    fail_setup "container $id has labels '$got', not ours; leaving it, tearing down only our volume"
  fi
  rec_put CONTAINER_ID "$id" CONTAINER_NAME "$ctr"
  test_fail after-container
  mounts="$(docker container inspect --format '{{json .Mounts}}' "$id")"
  rec_put MOUNTS_JSON "$mounts"
  # Our named volume must be mounted, and be the only mount; any unexpected anonymous volume is ours (it
  # came from this container): record it for teardown.
  rows="$(docker container inspect --format '{{range .Mounts}}{{.Type}} {{.Name}} {{.Destination}}{{"\n"}}{{end}}' "$id")"
  while read -r typ name dest; do
    [ -n "$typ" ] || continue
    if [ "$typ" = volume ] && [ "$name" = "$vol" ] && [ "$dest" = /var/lib/postgresql ]; then
      found=1
      continue
    fi
    [ "$typ" != volume ] || anon="${anon:+$anon,}$name"
    err "unexpected mount: type=$typ name=$name destination=$dest"
    bad=1
  done <<<"$rows"
  [ -z "$anon" ] || rec_put ANON_VOLUMES "$anon"
  [ "$found" -eq 1 ] || fail_setup "our named volume $vol is not mounted at /var/lib/postgresql in container $id"
  if [ "$bad" -eq 1 ]; then
    fail_setup "the named volume is not the only mount; unexpected anonymous volumes were recorded as ours"
  fi
  port="$(docker port "$id" 5432/tcp)"
  port="${port%%$'\n'*}"
  port="${port##*:}"
  [ -n "$port" ] || fail_setup "could not read the published loopback port"
  rec_put PORT "$port"
  say "recorded container $ctr ($id), loopback port $port; waiting for postgres"
  wait_ready "$id" || fail_setup "postgres did not become ready in time"
  trap - ERR
  say "ready: $(docker exec "$id" psql -X -U postgres -Atc 'SELECT version()' | cut -c1-60), data_directory $(docker exec "$id" psql -X -U postgres -Atc 'SHOW data_directory')"
}

# ---- databases and schema -----------------------------------------------------------------------

# cmd_dbs [db...]: create the databases (default: proto proto_poison) and apply the test marker to each.
cmd_dbs() {
  local db
  local -a dbs=("$@")
  need_cid >/dev/null
  [ "${#dbs[@]}" -gt 0 ] || dbs=(proto proto_poison)
  for db in "${dbs[@]}"; do
    [[ "$db" =~ ^[a-z][a-z0-9_]*$ ]] || die "invalid database name: $db"
    dexec psql -X -U postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
    dexec psql -X -U postgres -d "$db" -v ON_ERROR_STOP=1 -q <"$ROOT/e2e/test-database-marker.sql" >/dev/null
    say "created database $db with the test marker"
  done
}

cmd_dsn() {
  local db="${1:?usage: proto.sh dsn <db>}" port
  port="$(rec_get PORT)"
  [ -n "$port" ] && [ -f "$PWFILE" ] || die "no running stack is recorded"
  printf 'postgres://postgres:%s@127.0.0.1:%s/%s?sslmode=disable\n' "$(cat "$PWFILE")" "$port" "$db"
}

# cmd_migrate runs the repo's real goose migrations (store.Migrate) into <db> by running one fast store
# LiveDB test against the DSN. The test seeds and deletes its own two users; the schema and goose's
# version table stay. No product code is changed.
cmd_migrate() {
  local db="${1:?usage: proto.sh migrate <db>}" dsn want got
  dsn="$(cmd_dsn "$db")"
  mkdir -p "$ROOT/.uzi/scratch/tmp"
  (
    cd "$ROOT/api"
    TMPDIR="$ROOT/.uzi/scratch/tmp" UZI_TEST_DATABASE_URL="$dsn" GOMAXPROCS=2 GOFLAGS="-p=1 -buildvcs=false" \
      go test -count=1 -run '^TestAdminListEnabledRepoActivityLiveDB$' ./internal/store
  )
  want="$(find "$ROOT/api/internal/store/migrations" -maxdepth 1 -name '*.sql' | wc -l | tr -d ' ')"
  got="$(dexec psql -X -U postgres -d "$db" -Atc 'SELECT count(*) FROM goose_db_version WHERE version_id > 0')"
  say "migrate: $db has $got applied migrations; repo has $want migration files"
  [ "$got" = "$want" ] || die "applied migration count differs from the number of migration files"
}

# ---- disk safety --------------------------------------------------------------------------------

# fs_docker prints "device free_bytes mountpoint" for the postgres data directory, read INSIDE the container.
fs_docker() {
  docker exec "$(need_cid)" bash -c 'd=$(psql -X -U postgres -d postgres -Atc "SHOW data_directory"); df -P -B1 "$d" | awk "NR==2{print \$1, \$4, \$6}"'
}

fs_scratch() {
  df -P -B1 "$ROOT/.uzi/scratch" | awk 'NR==2{print $1, $4, $6}'
}

cmd_diskcheck() {
  local phase="${1:?usage: proto.sh diskcheck <phase> <docker_GiB> <scratch_GiB>}" de="${2:?}" se="${3:?}"
  local d s ddev dfree dmnt sdev sfree smnt mode verdict thr_d thr_s
  # An unreadable free-space reading is a failed check (teardown, exit 3), never a bare error exit.
  d="$(fs_docker 2>/dev/null)" || d=""
  s="$(fs_scratch 2>/dev/null)" || s=""
  read -r ddev dfree dmnt <<<"$d" || true
  read -r sdev sfree smnt <<<"$s" || true
  # Shared unless shown distinct: from inside a container the two almost always look shared, so
  # distinct needs the explicit PROTO_FS_DISTINCT=1 from someone who has shown it.
  mode=shared
  [ "${PROTO_FS_DISTINCT:-0}" != 1 ] || mode=distinct
  if [[ "${dfree:-}" =~ ^[0-9]+$ ]] && [[ "${sfree:-}" =~ ^[0-9]+$ ]]; then
    verdict="$(awk -v de="$de" -v se="$se" -v df="$dfree" -v sf="$sfree" -v mode="$mode" -v res="$RESERVE_GIB" -v floor="$FLOOR_GIB" 'BEGIN {
      g = 1024 * 1024 * 1024
      if (mode == "shared") {
        need = de + se + res; if (need < floor) need = floor
        m = (df < sf) ? df : sf
        ok = (m >= need * g)
        printf "%s %.3f %.3f", (ok ? "OK" : "FAIL"), need, need
      } else {
        nd = de + res; if (nd < floor) nd = floor
        ns = se + res; if (ns < floor) ns = floor
        ok = (df >= nd * g && sf >= ns * g)
        printf "%s %.3f %.3f", (ok ? "OK" : "FAIL"), nd, ns
      }
    }')"
    read -r verdict thr_d thr_s <<<"$verdict"
  else
    verdict=FAIL
    thr_d=unreadable
    thr_s=unreadable
    dfree="${dfree:-unreadable}"
    sfree="${sfree:-unreadable}"
    ddev="${ddev:-?}" dmnt="${dmnt:-?}" sdev="${sdev:-?}" smnt="${smnt:-?}"
  fi
  printf '%s phase=%s docker_est_GiB=%s scratch_est_GiB=%s reserve_GiB=%s mode=%s threshold_docker_GiB=%s threshold_scratch_GiB=%s free_docker_B=%s free_scratch_B=%s docker_fs=%s@%s scratch_fs=%s@%s result=%s\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$phase" "$de" "$se" "$RESERVE_GIB" "$mode" "$thr_d" "$thr_s" "$dfree" "$sfree" "$ddev" "$dmnt" "$sdev" "$smnt" "$verdict" \
    | tee -a "$DISKLOG" >&2
  if [ "$verdict" != OK ]; then
    err "disk check '$phase' FAILED: free docker side $dfree B, scratch $sfree B (mode $mode, thresholds ${thr_d} / ${thr_s} GiB). Tearing down; ask the human before retrying."
    do_teardown || err "teardown reported a problem; inspect $REC"
    exit 3
  fi
}

# probe prints "pgsql_tmp_bytes docker_free_bytes scratch_free_bytes". The temp size is `du -sb` of
# <PGDATA>/base/pgsql_tmp inside the container: pg_ls_tmpdir() lists only the top level and misses the
# subdirectories parallel queries use for their shared filesets. A missing directory is 0.
probe() {
  local c sf
  c="$(docker exec "$(need_cid)" bash -c 'd=$(psql -X -U postgres -d postgres -Atc "SHOW data_directory"); t=$(du -sb "$d/base/pgsql_tmp" 2>/dev/null | cut -f1); f=$(df -P -B1 "$d" | awk "NR==2{print \$4}"); echo "${t:-0} $f"')"
  sf="$(df -P -B1 "$ROOT/.uzi/scratch" | awk 'NR==2{print $4}')"
  printf '%s %s\n' "$c" "$sf"
}

temp_bytes() {
  # No -i: the sampled command owns stdin. A failed read prints nothing (the caller validates).
  docker exec "$(need_cid)" psql -X -U postgres -d postgres -Atc 'SELECT coalesce(sum(temp_bytes),0) FROM pg_stat_database' </dev/null 2>/dev/null || true
}

# temp_bytes_stable polls temp_bytes about once a second until two readings 2 s apart agree (statistics reach
# pg_stat_database after a statement ends and its parallel workers exit), at most 30 polls. A reading counts only
# when it is a non-negative integer (as a probe line does); an unreadable or non-numeric reading never agrees with
# anything and is never turned into 0: if the last reading is not numeric the function prints "unreadable".
temp_bytes_stable() {
  local prev cur same=0 i
  prev="$(temp_bytes)"
  for i in $(seq 1 30); do
    sleep 1
    cur="$(temp_bytes)"
    if [[ "$cur" =~ ^[0-9]+$ ]] && [ "$cur" = "$prev" ]; then same=$((same + 1)); else same=0; fi
    prev="$cur"
    [ "$same" -lt 2 ] || break
  done
  if [[ "$prev" =~ ^[0-9]+$ ]]; then printf '%s\n' "$prev"; else printf 'unreadable\n'; fi
}

cmd_sample() {
  local phase="${1:?usage: proto.sh sample <phase> -- <command...>}" rc=0 f spid tb ta t0 line
  shift
  [ "${1:-}" = "--" ] || die "usage: proto.sh sample <phase> -- <command...>"
  shift
  [ "$#" -gt 0 ] || die "no command given"
  need_cid >/dev/null
  f="$(mktemp "$STATE/sample.XXXXXX")"
  tb="$(temp_bytes_stable)"
  t0="$SECONDS"
  probe >>"$f" || true
  (
    while :; do
      sleep 1
      probe >>"$f" || true
    done
  ) </dev/null &
  spid=$!
  "$@" || rc=$?
  kill "$spid" 2>/dev/null || true
  wait "$spid" 2>/dev/null || true
  probe >>"$f" || true
  ta="$(temp_bytes_stable)"
  # A failed or partial probe leaves a line with a missing field; only complete numeric lines count, so a
  # missing field can never shift the columns.
  # temp_bytes_delta_cumulative_B is "unreadable" unless BOTH temp_bytes readings were non-negative integers.
  line="$(awk -v phase="$phase" -v rc="$rc" -v wall="$((SECONDS - t0))" -v tb="$tb" -v ta="$ta" -v cmd="$1" -v ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)" '
    NF != 3 || $1 !~ /^[0-9]+$/ || $2 !~ /^[0-9]+$/ || $3 !~ /^[0-9]+$/ { bad++; next }
    n == 0 { d0 = $2; s0 = $3; md = $2; ms = $3 }
    { n++; if ($1 > mt) mt = $1; if ($2 < md) md = $2; if ($3 < ms) ms = $3 }
    END {
      dl = (tb ~ /^[0-9]+$/ && ta ~ /^[0-9]+$/) ? sprintf("%d", ta - tb) : "unreadable"
      printf "%s phase=%s sample cmd=%s rc=%s wall_s=%s samples=%d dropped_probes=%d max_pgsql_tmp_B=%d docker_free_start_B=%d docker_free_min_B=%d docker_peak_use_B=%d scratch_free_start_B=%d scratch_free_min_B=%d scratch_peak_use_B=%d temp_bytes_delta_cumulative_B=%s\n",
        ts, phase, cmd, rc, wall, n, bad, mt, d0, md, d0 - md, s0, ms, s0 - ms, dl
    }' "$f")"
  rm -f "$f"
  printf '%s\n' "$line" | tee -a "$DISKLOG" >&2
  return "$rc"
}

# ---- misc ---------------------------------------------------------------------------------------

cmd_psql() {
  dexec psql -X -U postgres "$@"
}

cmd_status() {
  if [ ! -f "$REC" ]; then
    say "no resources recorded"
    return 0
  fi
  sed -E 's/^(MOUNTS_JSON)=.*/\1=<elided>/' "$REC"
}

main() {
  local sub="${1:-}"
  [ -n "$sub" ] || usage
  shift
  mkdir -p "$STATE"
  case "$sub" in
    create) cmd_create "$@" ;;
    dbs) cmd_dbs "$@" ;;
    migrate) cmd_migrate "$@" ;;
    psql) cmd_psql "$@" ;;
    dsn) cmd_dsn "$@" ;;
    diskcheck) cmd_diskcheck "$@" ;;
    sample) cmd_sample "$@" ;;
    status) cmd_status "$@" ;;
    teardown) do_teardown ;;
    *) usage ;;
  esac
}

main "$@"
