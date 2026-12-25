#!/usr/bin/env bash
# sourced by run-e2e.sh; shared helpers used by >=2 phases (PRD #966 M1)
# #2512 same-claim recovery: exact available capture before fresh seed and
# post-clone inventory, with one successor claim. An explicit branch supports
# gate-stage recovery before the stub has committed; finalize recovery derives it.
wait_same_claim_capture_resume() {
  local run="$1" gen="$2" timeout="${3:-60}" deadline=$((SECONDS + ${3:-60}))
  local branch="${4:-}"
  local log_file="$RUNROOT/.f42-capture.log" recovery_file="$RUNROOT/.f42-capture.json"
  while :; do
    "${COMPOSE[@]}" logs --no-color agent > "$log_file" 2>/dev/null \
      || fail "issue 1742: could not read predecessor-capture evidence for $run"
    uzi_cli run recovery "$run" --json > "$recovery_file" \
      || fail "issue 1742: could not read recovery captures for $run"
    if jq -Rse --arg run "$run" --argjson gen "$gen" --arg branch "$branch" --slurpfile recovery "$recovery_file" '
      [split("\n")[] | sub("^[^{]*"; "") | fromjson?] as $events |
      ($events | to_entries) as $indexed |
      [$indexed[] | select(.value.run_id == $run and .value.msg == "run claimed") | .key] as $claims |
      (if $branch != "" then $branch else first($events[] | select(.run_id == $run and .msg == "stub executor committed marker") | .branch) // "" end) as $branch |
      [$indexed[] | select(.value.msg == "runner clone: seeding" and .value.branch == $branch
        and (.value.path | test("-g" + ($gen | tostring) + "-[0-9a-f]{16}$"))) | .key] as $seeds |
      [$indexed[] | select(.value.run_id == $run and .value.msg == "recovery: bundle uploaded (durable capture)"
        and .value.server_state == "available" and (.value.server_capture_id | type == "string" and length > 0))]
        | unique_by(.value.server_capture_id) as $captures |
      [$indexed[] | select(.value.run_id == $run
        and .value.msg == "recovery: prior open custody holds inventoried after clone"
        and .value.claim_generation == $gen) | .key] as $ready |
      [$recovery[0][] | select(.generation == $gen) | .captures[]? | select(.state == "available") | .id] as $available |
      ($claims | length) == 2 and ($seeds | length) == 1 and ($captures | length) == 1
      and ($ready | length) == 1 and ($available | length) == 1
      and $available[0] == $captures[0].value.server_capture_id
      and $claims[1] < $captures[0].key and $captures[0].key < $seeds[0] and $seeds[0] < $ready[0]
    ' "$log_file" >/dev/null; then
      pass "run $run: exact generation $gen captured retained work before fresh reseed without another claim"
      return 0
    fi
    [ "$SECONDS" -lt "$deadline" ] \
      || fail "issue 1742: run $run lacks the exact G+1 same-claim capture-before-reseed sequence after ${timeout}s"
    sleep 0.5
  done
}

# --- #3644 independent restore ------------------------------------------------
# When a run's worker is SIGKILLed and the run is re-claimed at generation G+1, the worker no longer
# captures the retained predecessor P (a bundle upload, wait_same_claim_capture_resume above). It seeds a
# fresh attempt S from P's verified pin and runs it. The production log lines, in production order:
#   run claimed (x2) < runner clone: seeding (seeded_from restore_pin, path ...-g<G+1>-<16 hex>)
#     < independent restore seeded < recovery: prior open custody holds inventoried after clone
# and no "recovery: bundle uploaded (durable capture)" line for the run. The restore line's `slot` is the
# object {kind:"compose",hostname,containerId}; `binding` is owed, recovery_pin_ref or on_default.
# wait_independent_restore_resume RUN GEN BRANCH ALLOWED_BINDINGS [TIMEOUT] — ALLOWED_BINDINGS is comma
# separated. TIMEOUT=0 is a single observation (hermetic decoder regressions). On success it sets
# RESTORE_SOURCE_SHA, RESTORE_SEEDED_HEAD, RESTORE_BINDING, RESTORE_ATTEMPT_PATH, RESTORE_CAPTURE_ID,
# RESTORE_SLOT_CONTAINER, RESTORE_SLOT_HOSTNAME and RESTORE_PRED_INCARNATION (verdict.predecessorIncarnation) for restore_assert_seed_witness.
wait_independent_restore_resume() {
  local run="$1" gen="$2" branch="$3" allowed="$4" timeout="${5:-60}" deadline=$((SECONDS + ${5:-60}))
  local log_file="$RUNROOT/.restore-3644.log" found_file="$RUNROOT/.restore-3644.json"
  [ -n "$branch" ] || fail "issue 3644: wait_independent_restore_resume needs the run's branch"
  while :; do
    "${COMPOSE[@]}" logs --no-color agent > "$log_file" 2>/dev/null \
      || fail "issue 3644: could not read independent-restore evidence for $run"
    if jq -Rse --arg run "$run" --argjson gen "$gen" --arg branch "$branch" --arg allowed "$allowed" '
      [split("\n")[] | sub("^[^{]*"; "") | fromjson? | select(type == "object")] as $events |
      ($events | to_entries) as $ix |
      ($allowed | split(",")) as $bindings |
      [$ix[] | select(.value.run_id == $run and .value.msg == "run claimed") | .key] as $claims |
      [$ix[] | select(.value.msg == "runner clone: seeding" and .value.branch == $branch
        and .value.seeded_from == "restore_pin"
        and ((.value.path // "") | test("-g" + ($gen | tostring) + "-[0-9a-f]{16}$")))] as $seeds |
      [$ix[] | select(.value.run_id == $run and .value.msg == "independent restore seeded")] as $restored |
      [$ix[] | select(.value.run_id == $run
        and .value.msg == "recovery: prior open custody holds inventoried after clone"
        and .value.claim_generation == $gen) | .key] as $ready |
      [$ix[] | select(.value.run_id == $run and .value.msg == "recovery: bundle uploaded (durable capture)")] as $uploads |
      ($restored[0].value // {}) as $r |
      (if ($r.slot | type) == "object" then $r.slot else {kind: $r.slot} end) as $slot |
      if ($claims | length) == 2 and ($seeds | length) == 1 and ($restored | length) == 1
         and ($ready | length) == 1 and ($uploads | length) == 0
         and $slot.kind == "compose" and $r.crossCheck == "ok"
         and ($r.verdict != null and $r.verdict != "" and $r.verdict != {})
         and (($r.verdict | type) == "object") and (($r.verdict.predecessorIncarnation // "") | type == "string" and length > 0)
         and (($bindings | index($r.binding)) != null)
         and $r.pinGeneration == ($gen - 1) and $r.claim_generation == $gen
         and (($r.sourceSha // "") | test("^[0-9a-f]{40}$")) and $r.seededHead == $r.sourceSha
         and $r.attemptPath == $seeds[0].value.path
         and $claims[1] < $seeds[0].key and $seeds[0].key < $restored[0].key and $restored[0].key < $ready[0]
      then {sourceSha: $r.sourceSha, seededHead: $r.seededHead, binding: $r.binding, attemptPath: $r.attemptPath,
        captureId: ($r.captureId // ""), slotContainer: ($slot.containerId // ""), slotHostname: ($slot.hostname // ""),
        predInc: $r.verdict.predecessorIncarnation}
      else null end
    ' "$log_file" > "$found_file"; then
      RESTORE_SOURCE_SHA="$(jq -r .sourceSha "$found_file")"
      RESTORE_SEEDED_HEAD="$(jq -r .seededHead "$found_file")"
      RESTORE_BINDING="$(jq -r .binding "$found_file")"
      RESTORE_ATTEMPT_PATH="$(jq -r .attemptPath "$found_file")"
      RESTORE_CAPTURE_ID="$(jq -r .captureId "$found_file")"
      RESTORE_SLOT_CONTAINER="$(jq -r .slotContainer "$found_file")"
      RESTORE_SLOT_HOSTNAME="$(jq -r .slotHostname "$found_file")"
      RESTORE_PRED_INCARNATION="$(jq -r .predInc "$found_file")"
      pass "run $run: generation $gen restored independently from the verified pin (binding=$RESTORE_BINDING sourceSha=$RESTORE_SOURCE_SHA) with one successor claim and no bundle capture"
      return 0
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      jq -Rr --arg run "$run" '
        [split("\n")[] | sub("^[^{]*"; "") | fromjson? | select(type == "object")] as $e |
        "independent-restore evidence for \($run): claims=\([$e[] | select(.run_id == $run and .msg == "run claimed")] | length)" +
        " seeding=\([$e[] | select(.msg == "runner clone: seeding")] | length)" +
        " restored=\([$e[] | select(.run_id == $run and .msg == "independent restore seeded")] | length)" +
        " admission=\([$e[] | select(.run_id == $run and .msg == "recovery: prior open custody holds inventoried after clone")] | length)" +
        " bundle_uploads=\([$e[] | select(.run_id == $run and .msg == "recovery: bundle uploaded (durable capture)")] | length)"
      ' "$log_file" 2>/dev/null | tail -n 1 >&2 || true
      fail "issue 3644: run $run lacks the independent-restore G+1 sequence (one successor claim, restore_pin seed, restore line, admission line, no bundle upload) after ${timeout}s"
    fi
    sleep 0.5
  done
}

# The agent container's identity: "<Id> <Hostname>", read with docker inspect (works on a stopped container).
restore_agent_container() {
  local ids
  ids="$("${COMPOSE[@]}" ps -a -q agent 2>/dev/null)" || return 1
  [ -n "$ids" ] && [ "$(printf '%s\n' "$ids" | grep -c .)" = 1 ] || return 1
  printf '%s' "$ids"
}
restore_agent_identity() {
  local cid
  cid="$(restore_agent_container)" || return 1
  docker inspect -f '{{.Id}} {{.Config.Hostname}}' "$cid"
}
# restore_assert_agent_identity LABEL BEFORE — the kill/start cycle must restart the SAME container
# (compose slot identity), whose hostname is the first 12 characters of its id.
restore_assert_agent_identity() {
  local label="$1" before="$2" after id host
  after="$(restore_agent_identity)" || fail "issue 3644: $label: cannot read the agent container identity"
  [ "$after" = "$before" ] \
    || fail "issue 3644: $label: the agent container changed across the kill/start cycle (before=[$before] after=[$after])"
  id="${after%% *}"; host="${after#* }"
  [[ "$id" =~ ^[0-9a-f]{64}$ ]] || fail "issue 3644: $label: unexpected container id [$id]"
  [ "$host" = "${id:0:12}" ] || fail "issue 3644: $label: hostname [$host] is not the container id prefix [${id:0:12}]"
  pass "$label: the same agent container (${id:0:12}) was restarted; hostname is its id prefix"
}

# Read-only witness container: shares the agent's /data volumes read-only, has no network, runs only
# fixed commands (config reads on the bare repositories, a file digest of P, a pin-record cat), never a
# git command inside P's clone, and ignores global/system git config. The one script is passed with
# the mode as its first positional argument.
_restore_witness_script() {
  cat <<'WITNESS'
set -eu
# slot_fields — reads one slot file (newlines removed) on stdin, prints "worker epoch" or nothing. Slot files are
# the compact JSON agent/src/completion-authority.ts seal writes (version "uzi-authority-slot/N") in the fixed key order version, key, state,
# epoch, seq, owner{worker, executor}, so the match is anchored at the start of the record: an owner-shaped
# fragment inside a later string field is JSON-escaped (\"owner\") and can never match.
slot_fields() {
  tr -d '\n' | sed -n 's/^{"version":"uzi-authority-slot\/[0-9]*","key":"[0-9a-f]*","state":"[a-z_]*","epoch":"\([^"\\ ]*\)","seq":[0-9]*,"owner":{"worker":"\([^"\\ ]*\)".*/\2 \1/p'
}
mode="$1"; shift
case "$mode" in
  journals)
    for d in /data/repos/*; do
      [ -d "$d" ] || continue
      for k in "uzi-recovery.$1.clone" "uzi-restore.$1.journal"; do
        if v="$(git -c safe.directory='*' -C "$d" config --get "$k" 2>/dev/null)"; then
          printf '%s\t%s\t%s\n' "$d" "$k" "$v"
        fi
      done
    done ;;
  digest)
    p="$1"
    if [ ! -d "$p" ]; then echo MISSING; exit 0; fi
    d="$(find "$p" -path "$p/.git" -prune -o -type f -exec sha256sum {} + | LC_ALL=C sort -k2 | sha256sum | cut -d' ' -f1)"
    h="$(cat "$p/.git/HEAD" 2>/dev/null || echo -)"
    t=-
    ref="${h#ref: }"
    if [ "$ref" != "$h" ] && [ -f "$p/.git/$ref" ]; then t="$(cat "$p/.git/$ref")"; fi
    printf 'digest=%s head=%s tip=%s\n' "$d" "$h" "$t" ;;
  pin) cat "/data/recovery/$1/$2.json" ;;
  shead) git -c safe.directory='*' --git-dir="$1/.git" rev-parse HEAD ;;
  isanc)
    if git -c safe.directory='*' --git-dir="$1/.git" merge-base --is-ancestor "$2" HEAD; then echo yes; else echo no; fi ;;
  slots)
    # one line per authority slot file: name, sha256, owner worker incarnation and slot epoch (tab separated; "-"
    # when they cannot be read). The slot key is a keyed hash of the clone path, so a shell cannot name P's slot;
    # the host selects it by the restore basis's slotOwner (see _restore_p_slots).
    d=/data/.uzi-authority/slots
    [ -d "$d" ] || exit 0
    cd "$d"
    for f in ./*.json; do
      [ -f "$f" ] || continue
      dg="$(sha256sum "$f" | cut -d' ' -f1)"
      of="$(slot_fields < "$f")"
      if [ -n "$of" ]; then w="${of% *}"; e="${of#* }"; else w=-; e=-; fi
      printf '%s\t%s\t%s\t%s\n' "$f" "$dg" "$w" "$e"
    done | LC_ALL=C sort ;;
  bind)
    # bind BARE KIND RUN SHA GENERATION: does the bare evidence the pin binding KIND (agent/src/git.ts
    # verifyRestorePinRefsUnderLock; the e2e repository's default branch is main)?
    bare="$1"; kind="$2"; run="$3"; sha="$4"; gen="$5"
    g() { git -c safe.directory='*' --git-dir="$bare" "$@"; }
    case "$kind" in
      on_default)
        for ref in refs/remotes/origin/main refs/heads/main; do
          if g rev-parse --verify --quiet "$ref^{commit}" >/dev/null && g merge-base --is-ancestor "$sha" "$ref"; then
            echo yes; exit 0
          fi
        done
        echo no ;;
      owed)
        if [ "$(g rev-parse --verify --quiet "refs/uzi-owed/$run/$sha" || true)" = "$sha" ]; then echo yes; else echo no; fi ;;
      recovery_pin_ref)
        if [ "$(g rev-parse --verify --quiet "refs/uzi-recovery-pin/$run/$gen" || true)" = "$sha" ]; then echo yes; else echo no; fi ;;
      *) echo no ;;
    esac ;;
  *) exit 2 ;;
esac
WITNESS
}
# restore_witness_exec MODE ARGS... — stdout of the witness container; the container is removed by its
# exact name before and after (and by cleanup).
restore_witness_exec() {
  local cid image name rc=0
  cid="$(restore_agent_container)" || return 1
  image="$(docker inspect -f '{{.Image}}' "$cid")" || return 1
  name="cdr-3644-witness-$$"
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker run --rm --name "$name" --volumes-from "$cid:ro" --network none --user 0:0 --entrypoint sh \
    -e GIT_CONFIG_GLOBAL=/dev/null -e GIT_CONFIG_NOSYSTEM=1 \
    "$image" -c "$(_restore_witness_script)" witness "$@" || rc=$?
  docker rm -f "$name" >/dev/null 2>&1 || true
  return "$rc"
}
# _restore_journal_value ROWS KEY RUN — the raw journal value of KEY whose run is RUN (a restore tombstone
# names its run under .successor). Prints nothing when absent; never judges.
_restore_journal_value() {
  printf '%s\n' "$1" | awk -F'\t' -v k="$2" '$2 == k { print $3 }' \
    | jq -Rr --arg run "$3" 'select((((fromjson? // {}) | (.runId // .successor.runId)?)) == $run)'
}
# _restore_journal_bare ROWS KEY RUN — the bare directory whose KEY value belongs to RUN (see above).
_restore_journal_bare() {
  local d k v
  while IFS=$'\t' read -r d k v; do
    [ "$k" = "$2" ] || continue
    if printf '%s' "$v" | jq -e --arg run "$3" '((.runId // .successor.runId)? // "") == $run' >/dev/null 2>&1; then
      printf '%s' "$d"; return 0
    fi
  done <<<"$1"
  return 1
}
# _restore_p_slots SLOTS WORKER EPOCH — "name<TAB>digest" of the slot files in the witness `slots` output
# owned by worker WORKER at epoch EPOCH, sorted. That pair is the restore basis's slotOwner, i.e. P's clone slot.
# The restarted worker legitimately rewrites every other slot, even ones the same process owns (bare slots of
# ref deletions, published slots of earlier runs); only P's clone slot is read-only to a restore.
_restore_p_slots() {
  [ -n "$2" ] && [ -n "$3" ] || return 1
  printf '%s\n' "$1" | awk -F'\t' -v w="$2" -v e="$3" 'NF >= 4 && $3 == w && $4 == e { print $1 "\t" $2 }' | LC_ALL=C sort
}
# restore_snapshot_predecessor RUN BRANCH — take AFTER the kill and BEFORE the restart: P's recovery journal
# value (raw), the digest of P's clone contents, every authority slot file's digest, owner and epoch (P's clone
# slot is selected at comparison time, since the restore journal naming its owner does not exist yet), and the
# run's custody hold rows (id state generation) below the successor generation,
# written to $RUNROOT/.restore-p-RUN.json. The holds come from the database so they are readable while the api
# is down. Returns non-zero (never calls fail) so callers that must restore the api first can judge it later.
restore_snapshot_predecessor() {
  local run="$1" branch="$2" out="$RUNROOT/.restore-p-$1.json" rows journal clone digest slots holds
  rows="$(restore_witness_exec journals "$branch")" || { echo "issue 3644: witness could not read the bare journals for $run" >&2; return 1; }
  journal="$(_restore_journal_value "$rows" "uzi-recovery.$branch.clone" "$run")"
  [ -n "$journal" ] && [ "$(printf '%s\n' "$journal" | grep -c .)" = 1 ] \
    || { echo "issue 3644: expected exactly one predecessor journal for run $run on $branch" >&2; return 1; }
  clone="$(printf '%s' "$journal" | jq -er '.clonePath')" || { echo "issue 3644: predecessor journal has no clonePath" >&2; return 1; }
  digest="$(restore_witness_exec digest "$clone")" || { echo "issue 3644: witness could not digest the predecessor clone" >&2; return 1; }
  [ -n "$digest" ] && [ "$digest" != MISSING ] || { echo "issue 3644: predecessor clone $clone is missing before the restart" >&2; return 1; }
  slots="$(restore_witness_exec slots)" || { echo "issue 3644: witness could not read the authority slots" >&2; return 1; }
  [ -n "$slots" ] || { echo "issue 3644: no authority slot files before the restart (P's slot must exist)" >&2; return 1; }
  # Before the restart the run's claim generation is P's, so "<= claim_generation" is the "< successor generation"
  # set that restore_assert_seed_witness compares.
  holds="$(db_psql_rows "SELECT id||' '||state||' '||generation FROM recovery_custody_holds WHERE run_id = '$run' AND generation <= (SELECT claim_generation FROM runs WHERE id = '$run') ORDER BY id")" \
    || { echo "issue 3644: could not read the custody holds of run $run" >&2; return 1; }
  [ -n "$holds" ] || { echo "issue 3644: run $run has no custody hold before the restart" >&2; return 1; }
  jq -nc --arg journal "$journal" --arg clone "$clone" --arg digest "$digest" --arg slots "$slots" --arg holds "$holds" \
    '{journal: $journal, clonePath: $clone, digest: $digest, slots: $slots, holds: $holds}' > "$out"
}
# restore_assert_seed_witness RUN BRANCH GEN [HEAD_MODE] — after wait_independent_restore_resume. Compares the
# log's fields with the bare's restore journal basis (a data read; the pin record's MAC is NOT re-verified
# here) and the binding the log names with the bare's refs. The restore key keeps the basis for the whole
# life of S: completion turns S's entry into a `retired` tombstone and only the owner's guarded discard clears
# it (agent/src/git.ts advanceRestoreEntryUnderLock), so the basis is required for a terminal run too.
# While S is live (run not terminal) the pin record is required and P must be unchanged since the snapshot:
# journal, clone contents, P's clone authority slot file (the one the restore basis's slotOwner names), the run's
# custody hold rows; S's HEAD must be seededHead (HEAD_MODE exact) or a descendant of it (HEAD_MODE descendant, the default).
# Once the run is terminal S's completion discards P legitimately, so only the pin record file is soft.
restore_assert_seed_witness() {
  local run="$1" branch="$2" gen="$3" head_mode="${4:-descendant}" snap="$RUNROOT/.restore-p-$1.json"
  local status live=1 rows rj pin cur shead bare yes pslots sw se
  [ "$head_mode" = exact ] || [ "$head_mode" = descendant ] || fail "issue 3644: unknown successor HEAD mode [$head_mode]"
  [ -n "${RESTORE_SOURCE_SHA:-}" ] || fail "issue 3644: seed witness run before wait_independent_restore_resume for $run"
  [ "$RESTORE_SLOT_HOSTNAME" = "${RESTORE_SLOT_CONTAINER:0:12}" ] \
    || fail "issue 3644: logged slot hostname [$RESTORE_SLOT_HOSTNAME] is not the container id prefix [${RESTORE_SLOT_CONTAINER:0:12}]"
  cur="$(restore_agent_identity)" || fail "issue 3644: cannot read the agent container identity for run $run"
  [ "${cur%% *}" = "$RESTORE_SLOT_CONTAINER" ] \
    || fail "issue 3644: logged slot container [$RESTORE_SLOT_CONTAINER] is not the agent container [${cur%% *}]"
  status="$(db_psql "SELECT status FROM runs WHERE id = '$run'")"
  case "$status" in completed|failed|cancelled) live=0;; esac
  rows="$(restore_witness_exec journals "$branch")" || fail "issue 3644: witness could not read the bare journals for $run"
  rj="$(_restore_journal_value "$rows" "uzi-restore.$branch.journal" "$run")"
  [ -n "$rj" ] || fail "issue 3644: no restore journal (entry or retired tombstone) for run $run on $branch; the restore basis outlives S until the owner's guarded discard"
  [ "$(printf '%s\n' "$rj" | grep -c .)" = 1 ] || fail "issue 3644: several restore journals for run $run on $branch"
  printf '%s' "$rj" | jq -e --arg sha "$RESTORE_SOURCE_SHA" --arg head "$RESTORE_SEEDED_HEAD" --arg cap "$RESTORE_CAPTURE_ID" \
    --argjson gen "$gen" '
    .restore as $b | $b.pin.sourceSha == $sha and $b.restoreTip == $sha and $head == $sha
    and $b.pin.captureId == $cap and $b.pin.generation == ($gen - 1) and $b.predecessor.generation == ($gen - 1)
    and (.restoreStage | IN("seeding", "ready", "retired"))' >/dev/null \
    || fail "issue 3644: restore journal basis for run $run disagrees with the log (sourceSha/restoreTip/seededHead/capture/generation): $rj"
  if [ -f "$snap" ]; then
    jq -e --slurpfile p "$snap" '.restore.predecessor.clonePath == $p[0].clonePath' <<<"$rj" >/dev/null \
      || fail "issue 3644: restore basis names a different predecessor clone than the one snapshot after the kill"
  fi
  # Binding evidence from the bare's own refs, not the log: the binding the worker logged must be true there.
  bare="$(_restore_journal_bare "$rows" "uzi-restore.$branch.journal" "$run")" || fail "issue 3644: cannot tell which bare holds the restore journal of run $run"
  yes="$(restore_witness_exec bind "$bare" "$RESTORE_BINDING" "$run" "$RESTORE_SOURCE_SHA" "$((gen - 1))")" || fail "issue 3644: witness could not check the pin binding for run $run"
  [ "$yes" = yes ] || fail "issue 3644: binding $RESTORE_BINDING of run $run is not evidenced in $bare for $RESTORE_SOURCE_SHA at generation $((gen - 1))"
  pin="$(restore_witness_exec pin "$run" "$RESTORE_CAPTURE_ID" 2>/dev/null)" || pin=""
  if [ -n "$pin" ]; then
    printf '%s' "$pin" | jq -e --arg run "$run" --arg branch "$branch" --arg sha "$RESTORE_SOURCE_SHA" --arg cap "$RESTORE_CAPTURE_ID" \
      --argjson gen "$gen" '.runId == $run and .branch == $branch and .generation == ($gen - 1) and .sourceSha == $sha and .captureId == $cap' >/dev/null \
      || fail "issue 3644: pin record for run $run disagrees with the log"
  elif [ "$live" = 1 ]; then
    fail "issue 3644: pin record $RESTORE_CAPTURE_ID.json for live run $run is not readable"
  else
    echo "  NOTE pin record $RESTORE_CAPTURE_ID.json for terminal run $run not readable (removed at completion); not asserted"
  fi
  if [ "$live" = 1 ]; then
    [ -f "$snap" ] || fail "issue 3644: no predecessor snapshot for live run $run (taken after the kill, before the restart)"
    cur="$(_restore_journal_value "$rows" "uzi-recovery.$branch.clone" "$run")"
    [ "$cur" = "$(jq -r .journal "$snap")" ] || fail "issue 3644: predecessor journal of run $run changed across the restore"
    cur="$(restore_witness_exec digest "$(jq -r .clonePath "$snap")")" || fail "issue 3644: witness could not digest the predecessor clone"
    [ "$cur" = "$(jq -r .digest "$snap")" ] || fail "issue 3644: predecessor clone of run $run changed across the restore (before=[$(jq -r .digest "$snap")] after=[$cur])"
    [ -n "${RESTORE_PRED_INCARNATION:-}" ] || fail "issue 3644: the restore line names no predecessor incarnation for run $run"
    sw="$(printf '%s' "$rj" | jq -er '.restore.slotOwner.worker')" && se="$(printf '%s' "$rj" | jq -er '.restore.slotOwner.epoch')" \
      || fail "issue 3644: restore basis of run $run has no readable slotOwner"
    [ "$sw" = "$RESTORE_PRED_INCARNATION" ] \
      || fail "issue 3644: restore basis slotOwner worker [$sw] is not the predecessor incarnation [$RESTORE_PRED_INCARNATION]"
    pslots="$(_restore_p_slots "$(jq -r .slots "$snap")" "$sw" "$se")"
    [ -n "$pslots" ] && [ "$(printf '%s\n' "$pslots" | grep -c .)" = 1 ] \
      || fail "issue 3644: expected exactly one authority slot owned by predecessor $sw at epoch $se before the restart, found $(printf '%s\n' "$pslots" | grep -c .)"
    cur="$(restore_witness_exec slots)" || fail "issue 3644: witness could not read the authority slots"
    yes="$(comm -23 <(printf '%s\n' "$pslots") <(printf '%s\n' "$cur" | awk -F'\t' 'NF >= 2 { print $1 "\t" $2 }' | LC_ALL=C sort))"
    [ -z "$yes" ] || fail "issue 3644: predecessor-owned authority slot file changed or vanished across the restore: $(printf '%s' "$yes" | tr '\t\n' ' ;')"
    cur="$(db_psql_rows "SELECT id||' '||state||' '||generation FROM recovery_custody_holds WHERE run_id = '$run' AND generation < $gen ORDER BY id")" \
      || fail "issue 3644: could not read the custody holds of run $run"
    [ "$cur" = "$(jq -r .holds "$snap")" ] \
      || fail "issue 3644: predecessor custody holds of run $run changed across the restore (before=[$(jq -r .holds "$snap" | tr '\n' ';')] after=[$(printf '%s' "$cur" | tr '\n' ';')])"
    shead="$(restore_witness_exec shead "$RESTORE_ATTEMPT_PATH")" || fail "issue 3644: witness could not read the successor HEAD"
    [[ "$shead" =~ ^[0-9a-f]{40}$ ]] || fail "issue 3644: successor HEAD [$shead] is not a commit id"
    if [ "$head_mode" = exact ]; then
      [ "$shead" = "$RESTORE_SEEDED_HEAD" ] || fail "issue 3644: successor HEAD $shead of run $run is not the seeded head $RESTORE_SEEDED_HEAD"
    else
      yes="$(restore_witness_exec isanc "$RESTORE_ATTEMPT_PATH" "$RESTORE_SEEDED_HEAD")" || fail "issue 3644: witness could not compare the successor HEAD"
      [ "$yes" = yes ] || fail "issue 3644: seeded head $RESTORE_SEEDED_HEAD is not an ancestor of the successor HEAD $shead of run $run"
    fi
    pass "run $run: restore witness: basis=pin=seed=$RESTORE_SOURCE_SHA ($RESTORE_BINDING evidenced in the bare), predecessor journal, clone, clone authority slot and holds unchanged, successor HEAD $shead (seededHead $RESTORE_SEEDED_HEAD, $head_mode)"
  else
    pass "run $run: restore witness (terminal run): log fields, basis and $RESTORE_BINDING binding agree on $RESTORE_SOURCE_SHA"
  fi
}

# log_hold_census LABEL — logging only: the owner's custody holds as the API reports them.
log_hold_census() {
  printf 'hold census (%s): ' "$1"
  apiget /api/recovery/holds | jq -c '{aggregate, holds: [.holds[] | {run_id, generation, state, attention, has_available_capture, capture_state}]}' \
    || echo unreadable
  return 0
}
# log_custody_entry_census — logging only (phase 72 entry): admission headroom, any queued run and, for each
# queued run, its open holds (run_id, generation) so the queue is attributed.
log_custody_entry_census() {
  local snap queued id
  snap="$(apiget /api/recovery/holds)" || { echo 'custody entry census: holds unreadable'; return 0; }
  printf '%s' "$snap" | jq -r '.aggregate | "custody entry census: limit=\(.custody_hold_limit) counted=\(.admission_counted_holds) open=\(.open_holds) headroom=\(.custody_hold_limit - .admission_counted_holds)"' \
    || echo 'custody entry census: aggregate unreadable'
  queued="$(db_psql_rows "SELECT id FROM runs WHERE status = 'queued' AND user_id = (SELECT id FROM users WHERE email = '$ADMIN_EMAIL') ORDER BY created_at")" \
    || { echo 'custody entry census: queued runs unreadable'; return 0; }
  for id in $queued; do
    db_psql_rows "SELECT 'custody entry census: queued run '||id||' issue '||COALESCE(issue_iid::text,'-')||' since '||created_at FROM runs WHERE id = '$id'" \
      || echo "custody entry census: queued run $id unreadable"
    printf '%s' "$snap" | jq -r --arg r "$id" '"custody entry census: run \($r) open holds: " + (
      [.holds[] | select(.run_id == $r and .state == "open") | "(run_id=\(.run_id) generation=\(.generation))"] | if length == 0 then "none" else join(" ") end)' \
      || echo "custody entry census: holds of run $id unreadable"
  done
  return 0
}
# hold_open_count — the owner's open custody hold count as the API aggregate reports it (an integer, or non-zero).
hold_open_count() {
  apiget /api/recovery/holds | jq -er '.aggregate.open_holds | select(type == "number" and . >= 0 and . == floor)'
}
# assert_hold_count_le LABEL BASELINE — the open custody hold count has not grown past a measured entry baseline.
assert_hold_count_le() {
  local label="$1" baseline="$2" count
  [[ "$baseline" =~ ^[0-9]+$ ]] || fail "hold census ($label): invalid baseline [$baseline]"
  count="$(hold_open_count)" || fail "hold census ($label): the open hold count is unreadable"
  if [ "$count" -gt "$baseline" ]; then
    log_hold_census "$label"
    fail "hold census ($label): $count open custody holds exceed the entry baseline $baseline"
  fi
  pass "hold census ($label): $count open custody holds, entry baseline $baseline"
}
# log_run_hold_census LABEL RUN... — logging only: each run's custody holds (generation, state, attention),
# attributed by run id. Never fails.
log_run_hold_census() {
  local label="$1" run snap
  shift
  snap="$(apiget /api/recovery/holds)" || { echo "run hold census ($label): holds unreadable"; return 0; }
  for run in "$@"; do
    [ -n "$run" ] || continue
    printf '%s' "$snap" | jq -r --arg l "$label" --arg r "$run" '"run hold census (\($l)): run \($r): " + (
      [.holds[] | select(.run_id == $r) | "(generation=\(.generation) state=\(.state) attention=\(.attention))"]
      | if length == 0 then "none" else join(" ") end)' || echo "run hold census ($label): holds of run $run unreadable"
  done
  return 0
}
# assert_no_open_run_holds LABEL RUN... — none of these runs still has an OPEN custody hold (the declared
# discards and receipts have all landed).
assert_no_open_run_holds() {
  local label="$1" run snap open
  shift
  snap="$(apiget /api/recovery/holds)" || fail "hold census ($label): holds unreadable"
  for run in "$@"; do
    [ -n "$run" ] || continue
    open="$(printf '%s' "$snap" | jq -r --arg r "$run" '[.holds[] | select(.run_id == $r and .state == "open") | "generation=\(.generation)"] | join(" ")')" \
      || fail "hold census ($label): holds of run $run unreadable"
    [ -z "$open" ] || fail "hold census ($label): run $run still has open custody holds beyond the declared discards: $open"
  done
  pass "hold census ($label): no open custody hold remains on the phase's runs"
}

# --- #3644 Docker wiring posture -----------------------------------------------
# The agent resolves its Docker wiring ONCE at startup and the runner caches attempt paths from it, so a
# phase that must run attempt-shaped predecessors wires the sidecar BEFORE the agent (re)create it already
# performs and restores the entry posture afterwards. Bookkeeping lives in shell variables owned by the
# calling phase (each phase is its own subshell): DOCKER_WIRE_OWNED (1 when this phase wired the stack),
# DOCKER_WIRE_STARTED (the sidecar services this phase started), DOCKER_WIRE_LINE_OWNED (1 when this phase
# appended the env line). Never `down`, never `-v`, never a volume removal.
# Each hard-kill/independent-restore fixture owns a distinct repository bare. A server hold discard
# deliberately leaves P's local attribution in place, so another restore must not reuse that bare.
RESTORE_FIXTURE_REPOS=()
enable_restore_fixture_repo() {
  local name="$1" connection project id
  case "$name" in restore45a | restore45b | restore52a | restore52b) ;; *) return 1 ;; esac
  connection="$(apiget /api/forge/connections | jq -er '.connections[0].id')" || return 1
  project="$(apiget "/api/forge/connections/$connection/projects" | jq -ce --arg path "group/$name" \
    '[.repos[] | select(.path_with_namespace==$path)] | if length==1 then .[0] else error("fixture repo missing or ambiguous") end')" || return 1
  id="$(jq -er '.id' <<< "$project")" || return 1
  jq -e '.enabled==false' <<< "$project" >/dev/null || { echo "restore fixture group/$name was already enabled; refusing reused fixture state" >&2; return 1; }
  # Record ownership before the enable RPC: an unknown response must still be restored on exit.
  RESTORE_FIXTURE_REPOS+=("$id")
  apiput "/api/repos/$id" '{"enabled":true}' | jq -e '.repo.enabled==true' >/dev/null || return 1
  # The enable returns before the first import; the callers create an issue next, which an in-flight import would evict.
  wait_initial_import "$id" || return 1
  # shellcheck disable=SC2034  # result consumed by the phase caller after this function returns
  RESTORE_FIXTURE_REPO_ID="$id"
  pass "independent restore fixture: group/$name (repo $id), isolated bare"
}
restore_fixture_repo_states() {
  local id rc=0
  for id in ${RESTORE_FIXTURE_REPOS[@]+"${RESTORE_FIXTURE_REPOS[@]}"}; do
    if ! apiput "/api/repos/$id" '{"enabled":false}' | jq -e '.repo.enabled==false' >/dev/null; then
      echo "restore fixture cleanup failed: repo $id remains owned by this phase" >&2
      rc=1
    fi
  done
  if [ "$rc" = 0 ]; then RESTORE_FIXTURE_REPOS=(); fi
  return "$rc"
}

DOCKER_WIRE_LINE='UZI_DIND_SOCKET=/run/dind/docker.sock'
# _docker_wire_service_running SERVICE — 0 running, 1 not running, 2 unreadable.
_docker_wire_service_running() {
  local ids
  ids="$("${COMPOSE[@]}" --profile agent-docker ps -q "$1" 2>/dev/null)" || return 2
  [ -n "$ids" ]
}
# #4165 sidecar startup diagnostics. _docker_wire_diag_limiter names the timeout command that bounds every
# diagnostic Docker read (the storage_diagnostic_snapshot convention); empty when neither is installed, and
# then no Docker read is issued at all (never an unbounded daemon query). resolve_fixture_source_hold's
# receipt-timeout agent log tail (#4606) uses it too.
_docker_wire_diag_limiter() { command -v timeout || command -v gtimeout || true; }
_dw_diag_missing() {
  echo "MISSING-EVIDENCE: docker wiring diagnostics: $1" >&2
  printf 'MISSING-EVIDENCE: %s\n' "$1" >> "$_dw_diagfile" 2>/dev/null || true
}
# _dw_diag_read OUTFILE CMD... — one bounded read into OUTFILE: at most min(cap, remaining budget) seconds
# plus a 2s kill grace; not issued at all once the diagnostic budget is spent. Uses the caller's _dw_* locals.
_dw_diag_read() {
  local out="$1" remaining t rc=0
  shift
  remaining=$((_dw_budget - (SECONDS - _dw_start)))
  if [ "$remaining" -le 0 ]; then
    : > "$out" 2>/dev/null || true
    _dw_diag_missing "budget exhausted, skipped: $*"
    return 1
  fi
  t=$_dw_cap
  if [ "$remaining" -lt "$t" ]; then t=$remaining; fi
  "$_dw_limiter" -k 2 "$t" "$@" > "$out" 2>&1 || rc=$?
  case "$rc" in
    0) ;;
    124 | 137) _dw_diag_missing "timed out after ${t}s: $*" ;;
    *) _dw_diag_missing "read failed (exit $rc): $*" ;;
  esac
  return "$rc"
}
_dw_diag_show() {
  echo "--- docker wiring diagnostics: $1" >&2
  if [ -s "$2" ]; then cat "$2" >&2 || true; else echo "(no output)" >&2; fi
}
# _docker_wire_startup_diagnostics UPLOG — on a failed `up --wait dind`, BEFORE any cleanup removes the
# containers: both sidecar services' state, log tails and selected inspect State fields (never the whole
# object or its environment), plus the host's userns sysctls (read-only; on their own they do not establish
# the cause). Evidence goes to stderr and a unique artifacts/docker-wiring/startup-* dir (never
# artifacts/<phase>/, whose existence makes the driver skip its FAIL capture). Docker reads total at most
# 62s (a 59s budget, since whole-second SECONDS can under-count elapsed time by up to 1s; 10s per read;
# 2s kill grace). Always returns 0; call it in a subshell so nothing in it can pre-empt the caller's fail.
_docker_wire_startup_diagnostics() {
  local uplog="${1:-}" _dw_start=$SECONDS _dw_budget=59 _dw_cap=10 _dw_limiter="" _dw_diagfile=/dev/null
  local d="" tmpd="" scratch svc id ids key val host="" fmt
  fmt='name={{.Name}} ExitCode={{.State.ExitCode}} OOMKilled={{.State.OOMKilled}} Error={{.State.Error}} Health={{if .State.Health}}{{.State.Health.Status}} FailingStreak={{.State.Health.FailingStreak}}{{else}}none{{end}}'
  echo "docker wiring diagnostics: the DinD sidecar did not start; capturing its state before cleanup" >&2
  if [ -n "${RUNROOT:-}" ] && mkdir -p "$RUNROOT/artifacts/docker-wiring" 2>/dev/null \
    && d="$(mktemp -d "$RUNROOT/artifacts/docker-wiring/startup-XXXXXX" 2>/dev/null)"; then
    _dw_diagfile="$d/diagnostics.txt"
    echo "docker wiring diagnostics: evidence saved in $d" >&2
    if [ -n "$uplog" ] && [ -f "$uplog" ]; then cp "$uplog" "$d/up.log" 2>/dev/null || true; fi
  else
    d=""
    _dw_diag_missing "artifact dir unavailable (RUNROOT=${RUNROOT:-unset}); evidence is printed to the log only"
    tmpd="$(mktemp -d 2>/dev/null)" || tmpd=""
  fi
  scratch="${d:-$tmpd}"
  _dw_limiter="$(_docker_wire_diag_limiter)" || _dw_limiter=""
  if [ -z "$_dw_limiter" ]; then
    _dw_diag_missing "no timeout command; Docker reads skipped"
  elif [ -z "$scratch" ]; then
    _dw_diag_missing "no writable scratch dir; Docker reads skipped"
  else
    for svc in dind-init dind; do
      _dw_diag_read "$scratch/.read" "${COMPOSE[@]}" --profile agent-docker ps -a "$svc" || true
      _dw_diag_show "ps -a $svc" "$scratch/.read"
      cat "$scratch/.read" >> "$scratch/ps.txt" 2>/dev/null || true
      _dw_diag_read "$scratch/$svc.log" "${COMPOSE[@]}" --profile agent-docker logs --no-color --tail 80 "$svc" || true
      _dw_diag_show "logs --tail 80 $svc" "$scratch/$svc.log"
      _dw_diag_read "$scratch/.read" "${COMPOSE[@]}" --profile agent-docker ps -a -q "$svc" || true
      ids="$(grep -E '^[[:alnum:]]+$' "$scratch/.read" 2>/dev/null | head -n 2)" || ids=""
      for id in $ids; do
        _dw_diag_read "$scratch/.read" docker inspect --format "$fmt" "$id" || true
        _dw_diag_show "inspect State $svc ${id:0:12}" "$scratch/.read"
        cat "$scratch/.read" >> "$scratch/inspect.txt" 2>/dev/null || true
      done
    done
    rm -f "$scratch/.read" 2>/dev/null || true
  fi
  for key in kernel.apparmor_restrict_unprivileged_userns kernel.unprivileged_userns_clone user.max_user_namespaces; do
    val="$(cat "${DOCKER_WIRE_PROC_SYS:-/proc/sys}/${key//.//}" 2>/dev/null)" || val=""
    host="$host$key=${val:-unavailable}"$'\n'
  done
  echo "--- docker wiring diagnostics: host userns posture (read-only; these values alone do not establish the cause)" >&2
  printf '%s' "$host" >&2
  if [ -n "$d" ]; then printf '%s' "$host" > "$d/host-userns.txt" 2>/dev/null || true; fi
  echo "docker wiring diagnostics: elapsed_seconds=$((SECONDS - _dw_start))" >&2
  printf 'elapsed_seconds=%s\n' "$((SECONDS - _dw_start))" >> "$_dw_diagfile" 2>/dev/null || true
  if [ -n "$tmpd" ]; then rm -rf "$tmpd" 2>/dev/null || true; fi
  return 0
}
# docker_wire_prepare — record the entry posture; when the stack is not already wired, start the sidecar and
# append UZI_DIND_SOCKET to $ENVFILE. The caller performs its own agent force-recreate afterwards. A second
# call in the same phase is a no-op so it cannot clobber the recorded ownership.
docker_wire_prepare() {
  local svc rc running=0 has_line=0 uplog tail_out
  if [ "${DOCKER_WIRE_OWNED:-0}" = 1 ]; then return 0; fi
  DOCKER_WIRE_OWNED=0 DOCKER_WIRE_STARTED="" DOCKER_WIRE_LINE_OWNED=0
  rc=0; _docker_wire_service_running dind || rc=$?
  case "$rc" in 0) running=1 ;; 1) ;; *) fail "docker wiring: cannot read the dind service state at entry" ;; esac
  if grep -qxF "$DOCKER_WIRE_LINE" "$ENVFILE" 2>/dev/null; then has_line=1; fi
  if [ "$running" = 1 ] && [ "$has_line" = 1 ]; then
    echo "docker wiring: the sidecar is already running and wired at entry; this phase owns nothing"
    return 0
  fi
  # Only two entry postures are meaningful: fully unwired, or fully wired. A half-wired stack has no
  # well-defined posture to restore, so refuse it by name rather than guess which half is ours.
  [ "$running" = "$has_line" ] \
    || fail "docker wiring: inconsistent entry posture (dind running=$running, $DOCKER_WIRE_LINE in the env file=$has_line); refusing to wire on top of it"
  for svc in dind-init dind; do
    rc=0; _docker_wire_service_running "$svc" || rc=$?
    case "$rc" in
      0) ;;
      1) DOCKER_WIRE_STARTED="${DOCKER_WIRE_STARTED:+$DOCKER_WIRE_STARTED }$svc" ;;
      *) fail "docker wiring: cannot read the $svc service state at entry" ;;
    esac
  done
  DOCKER_WIRE_OWNED=1
  uplog="$(mktemp)" || fail "docker wiring: could not create a temp file for the sidecar start output"
  if ! "${COMPOSE[@]}" --profile agent-docker up -d --wait dind >"$uplog" 2>&1; then
    ( _docker_wire_startup_diagnostics "$uplog" ) || true
    tail_out="$(tail -n 15 "$uplog" 2>/dev/null || true)"; rm -f "$uplog"
    fail "docker wiring: the DinD sidecar did not become healthy (up -d --wait dind): ${tail_out:-no compose output}"
  fi
  rm -f "$uplog"
  if [ "$has_line" = 0 ]; then
    printf '%s\n' "$DOCKER_WIRE_LINE" >> "$ENVFILE" || fail "docker wiring: could not append $DOCKER_WIRE_LINE to the env file"
    DOCKER_WIRE_LINE_OWNED=1
  fi
  pass "docker wiring prepared: started [${DOCKER_WIRE_STARTED:-nothing}], env line appended=$DOCKER_WIRE_LINE_OWNED"
}
# _docker_wire_check WANT(true|false) TIMEOUT LABEL — judge the CURRENT agent container's own startup log and
# the API worker row of the worker that container registered, never an earlier container's evidence.
_docker_wire_check() {
  local want="$1" timeout="$2" label="$3" cid logs wid="" state want_state deadline=$((SECONDS + $2))
  cid="$(restore_agent_container)" || fail "docker wiring ($label): cannot identify the single agent container"
  while :; do
    logs="$(docker logs "$cid" 2>&1)" || fail "docker wiring ($label): cannot read the logs of agent container ${cid:0:12}"
    wid="$(printf '%s' "$logs" | jq -Rsr '[split("\n")[] | sub("^[^{]*"; "") | fromjson?
      | select(type == "object" and .msg == "registered" and ((.worker_id // "") | type == "string" and length > 0))]
      | last | .worker_id // empty')" || wid=""
    if [ "$want" = false ] && [[ "$logs" == *'"docker_wired":true'* ]]; then
      fail "docker wiring ($label): agent container ${cid:0:12} logged \"docker_wired\":true although the sidecar must be unwired"
    fi
    if [[ "$logs" == *"\"docker_wired\":$want"* ]] && [ -n "$wid" ]; then break; fi
    [ "$SECONDS" -lt "$deadline" ] \
      || fail "docker wiring ($label): agent container ${cid:0:12} startup log lacks \"docker_wired\":$want or a registered worker id after ${timeout}s"
    sleep 1
  done
  if [ "$want" = true ]; then
    [[ "$logs" == *'"capabilities":["docker"]'* ]] \
      || fail "docker wiring ($label): agent container ${cid:0:12} did not report capabilities:[\"docker\"] at register"
    want_state=docker
  else
    want_state=nodocker
  fi
  deadline=$((SECONDS + timeout))
  while :; do
    state="$(apiget /api/workers | jq -r --arg w "$wid" '[.workers[] | select(.id == $w)]
      | if length != 1 then "norow" elif ((.[0].capabilities // []) | index("docker")) != null then "docker" else "nodocker" end')" || state=unreadable
    [ "$state" = "$want_state" ] && break
    [ "$SECONDS" -lt "$deadline" ] \
      || fail "docker wiring ($label): API worker row $wid is [$state], want [$want_state] for the docker capability after ${timeout}s"
    sleep 1
  done
  pass "docker wiring ($label): container ${cid:0:12} logged docker_wired:$want; worker $wid docker capability is $want_state"
}
# docker_wire_assert [TIMEOUT] — after wait_worker_online, before any run is created: the new agent
# container wired the sidecar and registered the docker capability.
docker_wire_assert() {
  _docker_wire_check true "${1:-60}" wired
}
# _docker_wire_drop_line — remove the env line this phase appended (no-op when it did not append one).
_docker_wire_drop_line() {
  local tmp="$ENVFILE.unwire"
  [ "${DOCKER_WIRE_LINE_OWNED:-0}" = 1 ] || return 0
  { grep -vxF "$DOCKER_WIRE_LINE" "$ENVFILE" > "$tmp" || [ "$?" = 1 ]; } \
    && cat "$tmp" > "$ENVFILE" && rm -f "$tmp" || return 1
  DOCKER_WIRE_LINE_OWNED=0
}
# docker_wire_exit_restore [STATUS] — EXIT-trap body for a phase that called docker_wire_prepare: if the phase
# still owns the wiring (a failure or abort before its normal docker_restore_posture), restore the entry
# posture best-effort in a subshell so a restore failure is reported loudly but the phase's original exit
# status is preserved. After a successful docker_restore_posture it is a no-op. Install it BEFORE
# docker_wire_prepare (`trap docker_wire_exit_restore EXIT`), or call it from a phase's own trap.
docker_wire_exit_restore() {
  local rc=${1:-$?}
  if [ "${DOCKER_WIRE_OWNED:-0}" = 1 ]; then
    echo "docker wiring: the phase ended before restoring the entry Docker posture (status $rc); restoring it now" >&2
    ( docker_restore_posture ) \
      || echo "docker wiring: LOUD: the posture restore on exit FAILED; later phases may run with the Docker wiring left in place" >&2
  fi
  return "$rc"
}
# Remove only the wiring this phase introduced. Callers with pending fixture ACKs must settle and stop first.
# The caller must then recreate the agent (wiring is resolved at startup) and verify that final container.
docker_unwire_prepare() {
  local svc
  local -a svcs=()
  if [ "${DOCKER_WIRE_OWNED:-0}" != 1 ]; then
    echo "docker wiring: this phase owns no Docker wiring (entry already wired, or already restored); nothing to restore"
    return 0
  fi
  for svc in dind dind-init; do
    case " ${DOCKER_WIRE_STARTED:-} " in *" $svc "*) svcs+=("$svc") ;; esac
  done
  if [ "${#svcs[@]}" -gt 0 ]; then
    "${COMPOSE[@]}" --profile agent-docker stop "${svcs[@]}" >/dev/null || fail "docker wiring: could not stop ${svcs[*]}"
    "${COMPOSE[@]}" --profile agent-docker rm -f "${svcs[@]}" >/dev/null || fail "docker wiring: could not remove ${svcs[*]}"
  fi
  _docker_wire_drop_line || fail "docker wiring: could not remove $DOCKER_WIRE_LINE from the env file"
}
# Verify the container recreated by the caller, then relinquish this phase's wiring ownership.
# Phase 52 uses its settlement-aware recreate rather than a second blind recreate here.
docker_unwire_assert() {
  [ "${DOCKER_WIRE_OWNED:-0}" = 1 ] || return 0
  _docker_wire_check false "${DOCKER_WIRE_TIMEOUT:-60}" unwired
  DOCKER_WIRE_OWNED=0 DOCKER_WIRE_STARTED="" DOCKER_WIRE_LINE_OWNED=0
}
docker_restore_posture() {
  local before after
  [ "${DOCKER_WIRE_OWNED:-0}" = 1 ] || return 0
  docker_unwire_prepare
  before="$(restore_agent_container 2>/dev/null)" || before=""
  capture_agent_logs docker-wire before-unwire-recreate
  "${COMPOSE[@]}" up -d --no-deps --force-recreate agent >/dev/null || fail "docker wiring: could not recreate the agent to unwire it"
  wait_worker_online
  after="$(restore_agent_container)" || fail "docker wiring: cannot identify the agent container after the unwire recreate"
  [ "$after" != "$before" ] || fail "docker wiring: the agent container was not recreated by the unwire step (${after:0:12})"
  docker_unwire_assert
}

# --- #3644 predecessor shape and canonical-refusal witnesses -------------------
# restore_check_p_shape RUN BRANCH MODE — MODE attempt: P's recovery journal names an attemptId and a
# `.attempt-` clone path; MODE canonical: it is exactly {runId, clonePath} at a path without `.attempt-`.
# Read through the read-only witness, so it works while the agent runs. Returns non-zero with a stderr
# message (never calls fail), so a caller holding the api down can judge it after restoring.
restore_check_p_shape() {
  local run="$1" branch="$2" mode="$3" rows journal
  rows="$(restore_witness_exec journals "$branch")" || { echo "issue 3644: witness could not read the bare journals for $run" >&2; return 1; }
  journal="$(_restore_journal_value "$rows" "uzi-recovery.$branch.clone" "$run")"
  [ -n "$journal" ] && [ "$(printf '%s\n' "$journal" | grep -c .)" = 1 ] \
    || { echo "issue 3644: expected exactly one predecessor journal for run $run on $branch" >&2; return 1; }
  case "$mode" in
    attempt)
      printf '%s' "$journal" | jq -e '(.attemptId | type == "string" and length > 0) and (.clonePath | type == "string" and contains(".attempt-"))' >/dev/null \
        || { echo "issue 3644: predecessor journal of run $run is not attempt-shaped: $journal" >&2; return 1; } ;;
    canonical)
      printf '%s' "$journal" | jq -e 'keys == ["clonePath", "runId"] and (.clonePath | type == "string" and length > 0 and (contains(".attempt-") | not))' >/dev/null \
        || { echo "issue 3644: predecessor journal of run $run is not the canonical {runId, clonePath} shape: $journal" >&2; return 1; } ;;
    *) echo "issue 3644: unknown predecessor shape mode [$mode]" >&2; return 1 ;;
  esac
}
# restore_assert_canonical_refusal RUN GEN [TIMEOUT] — a canonical-shaped predecessor killed and re-claimed at
# generation GEN is refused, not restored: exactly one successor claim, no `independent restore seeded`, the
# frozen refusal line (unsupported canonical) and the held-or-unconfirmed line in the agent log, the
# frozen feed text, and recovery_wait / retained_recovery_adoption_failed with no detail or retry stamp.
# A source_end_declined hold must not satisfy this unsupported-predecessor control.
restore_assert_canonical_refusal() {
  local run="$1" gen="$2" timeout="${3:-90}" deadline=$((SECONDS + ${3:-90}))
  local log_file="$RUNROOT/.restore-3644-canonical.log" counts claims seeded refused held unconfirmed missing row feed
  while :; do
    "${COMPOSE[@]}" logs --no-color agent > "$log_file" 2>/dev/null || fail "issue 3644: could not read canonical-refusal evidence for $run"
    counts="$(jq -Rsr --arg run "$run" '
      [split("\n")[] | sub("^[^{]*"; "") | fromjson? | select(type == "object")] as $e |
      def n(f): [$e[] | select(f)] | length;
      [n(.run_id == $run and .msg == "run claimed"),
       n(.run_id == $run and .msg == "independent restore seeded"),
       n(.msg == "independent restore refused; predecessor retained" and .unsupported == "canonical" and ((.run_id // $run) == $run)),
       n(.msg == "restore unsupported predecessor held" and ((.run_id // $run) == $run)),
       n(.msg == "restore unsupported predecessor hold unconfirmed" and ((.run_id // $run) == $run))] | @tsv' "$log_file")" \
      || fail "issue 3644: could not decode canonical-refusal evidence for $run"
    IFS=$'\t' read -r claims seeded refused held unconfirmed <<<"$counts"
    [ "${seeded:-0}" = 0 ] || fail "issue 3644: canonical predecessor of run $run was independently restored ($seeded 'independent restore seeded' lines)"
    [ "${claims:-0}" -le 2 ] || fail "issue 3644: run $run was claimed $claims times, want exactly one successor claim"
    missing=""
    [ "${claims:-0}" = 2 ] || missing="$missing successor-claim(claims=${claims:-0})"
    [ "${refused:-0}" -ge 1 ] || missing="$missing refusal-log"
    [ $((${held:-0} + ${unconfirmed:-0})) -ge 1 ] || missing="$missing held-log"
    feed="$(apiget "/api/runs/$run/messages" | jq -r --arg s 'this release does not support this predecessor' '[.messages[] | tojson | contains($s)] | any')" || feed=unreadable
    [ "$feed" = true ] || missing="$missing feed-text"
    row="$(db_psql "SELECT status||'|'||COALESCE(recovery_wait_cause,'')||'|'||COALESCE(recovery_wait_detail,'')||'|'||COALESCE(recovery_retry_not_before::text,'')||'|'||claim_generation FROM runs WHERE id = '$run'")" || row=unreadable
    [ "$row" = "recovery_wait|retained_recovery_adoption_failed|||$gen" ] || missing="$missing run-state([$row])"
    if [ -z "$missing" ]; then
      pass "run $run: canonical predecessor refused at generation $gen (one successor claim, refusal $refused, held $held, unconfirmed $unconfirmed, feed text, recovery_wait/retained_recovery_adoption_failed, no retry stamp)"
      return 0
    fi
    [ "$SECONDS" -lt "$deadline" ] || fail "issue 3644: run $run lacks the canonical refusal after ${timeout}s; missing:$missing"
    sleep 0.5
  done
}
# --- output helpers ----------------------------------------------------------
say()  { printf '\n\033[1m==> %s\033[0m\n' "$1"; }
# Read-only, bounded allocation evidence; no contents, credentials or reclamation.
storage_diagnostic_snapshot() {
  [ -n "${RUNROOT:-}" ] && [ -n "${ROOT:-}" ] || return 0
  local label="$1" dir="$RUNROOT/artifacts/storage" limiter start=$SECONDS
  mkdir -p "$dir" || return 0
  {
    printf 'storage snapshot: %s %s\n' "$label" "$(date -u +%FT%TZ)"
    df -Pk "$ROOT" "$RUNROOT" || echo 'storage diagnostic: runner df unavailable'
    # CI provides timeout; local macOS may provide gtimeout. Never run an unbounded
    # daemon query when neither is installed.
    limiter="$(command -v timeout || command -v gtimeout || true)"
    if [ -n "$limiter" ]; then
      "$limiter" 15 docker system df || echo 'storage diagnostic: Docker allocation unavailable or timed out'
    else
      echo 'storage diagnostic: Docker allocation skipped (no timeout command)'
    fi
    if declare -p COMPOSE >/dev/null 2>&1; then
      if [ -n "$limiter" ]; then
        "$limiter" 20 "${COMPOSE[@]}" exec -T -u 0 agent timeout 15 sh -ec \
          'df -Pk /data; du -kx -d 2 /data; if [ -d /data/recovery ]; then du -akx /data/recovery | awk '\''/\.bundle$/ { bundles += $1; bundle_count++ } /\.json$/ { journals += $1; journal_count++ } END { printf "recovery bundles_kib=%d bundle_count=%d journals_kib=%d journal_count=%d\n", bundles, bundle_count, journals, journal_count }'\''; fi' \
          || echo 'storage diagnostic: agent allocation unavailable or timed out'
      else
        echo 'storage diagnostic: agent allocation skipped (no timeout command)'
      fi
    fi
    printf 'storage diagnostic elapsed_seconds=%s\n' "$((SECONDS - start))"
  } > "$dir/$label-$(date -u +%Y%m%dT%H%M%SZ)-$RANDOM.txt" 2>&1 \
    || echo 'storage diagnostic: artifact write failed' >&2
  return 0
}

# Point-in-time agent log snapshot, taken just before a lifecycle op (kill/stop/recreate) discards the
# container. Logs emitted between the snapshot and the op are not guaranteed captured; this is not a
# continuous collector. Files in $RUNROOT/artifacts/agent-logs/ (not artifacts/<NN-slug>/, whose
# existence makes the driver skip its FAIL dump): NNNN-<phase>-<label>.log = captured logs (the only
# success), .missing = capture failed (contents = reason), .absent = no agent container, expected
# (absent-ok). Always returns 0 and guards every command, so it is safe bare under set -e and in traps.
capture_agent_logs() {
  local phase="${1:-}" label="${2:-}" mode="${3:-}" dir stem slot part log out k n=0 tries=0 rc reason=""
  if [ -z "${RUNROOT:-}" ] || ! declare -p COMPOSE >/dev/null 2>&1; then
    echo "MISSING-EVIDENCE: agent logs $phase/$label: no compose session" >&2
    return 0
  fi
  dir="$RUNROOT/artifacts/agent-logs"
  if ! mkdir -p "$dir" 2>/dev/null; then
    echo "MISSING-EVIDENCE: agent logs $phase/$label: write failure (cannot create $dir)" >&2
    return 0
  fi
  for slot in "$dir"/.slot-*; do
    [ -e "$slot" ] || continue
    k="${slot##*.slot-}"
    case "$k" in '' | *[!0-9]*) continue ;; esac
    if [ "$((10#$k))" -gt "$n" ]; then n=$((10#$k)); fi
  done
  while :; do
    n=$((n + 1))
    tries=$((tries + 1))
    slot="$(printf '%s/.slot-%04d' "$dir" "$n")"
    if ( set -C; : > "$slot" ) 2>/dev/null; then break; fi
    if [ "$tries" -ge 1000 ]; then
      echo "MISSING-EVIDENCE: agent logs $phase/$label: write failure (no free snapshot slot)" >&2
      return 0
    fi
  done
  stem="$(printf '%04d-%s-%s' "$n" "$phase" "$label")"
  part="$dir/$stem.log.part"
  log="$dir/$stem.log"
  rc=0
  out="$("${COMPOSE[@]}" ps -a -q agent 2>/dev/null)" || rc=$?
  if [ "$rc" -ne 0 ]; then
    reason="read failure: compose ps exit $rc"
  elif [ -z "$out" ]; then
    if [ "$mode" = absent-ok ]; then
      if { printf 'agent container absent (expected)\n' > "$dir/$stem.absent"; } 2>/dev/null; then
        echo "agent logs $phase/$label: agent container absent (expected); no snapshot" >&2
        return 0
      fi
      reason="write failure (absent marker)"
    else
      reason="agent container absent"
    fi
  elif ! ( : > "$part" ) 2>/dev/null; then
    reason="write failure"
  else
    "${COMPOSE[@]}" logs --no-color agent > "$part" 2>/dev/null || rc=$?
    if [ "$rc" -ne 0 ]; then
      reason="read failure: compose logs exit $rc"
    elif [ ! -s "$part" ]; then
      reason="empty log output"
    else
      mv -n "$part" "$log" 2>/dev/null || true
      if [ ! -f "$log" ] || [ -e "$part" ]; then reason="write failure"; fi
    fi
  fi
  [ -z "$reason" ] && return 0
  rm -f "$part" 2>/dev/null || true
  printf '%s\n' "$reason" > "$dir/$stem.missing" 2>/dev/null || true
  echo "MISSING-EVIDENCE: agent logs $phase/$label: $reason" >&2
  return 0
}

# Retain complete build output; show only a bounded failure tail in the terminal.
compose_build_logged() {
  local status
  mkdir -p "$RUNROOT/artifacts/build" || return $?
  if "${COMPOSE[@]}" --progress=plain build > "$RUNROOT/artifacts/build/compose-build.log" 2>&1; then
    return 0
  else
    status=$?
    tail -n80 "$RUNROOT/artifacts/build/compose-build.log" >&2 || true
    return "$status"
  fi
}

# Failure-only metadata for a retained FINAL or an unstable custody baseline.
# Local records are inspected, not independently MAC-verified by this diagnostic.
_inventory_diagnostic_rows() {
  printf '\nDIAGNOSTIC final inventory comparison %s\n' "$(date -u +%FT%TZ)"
  "${COMPOSE[@]}" exec -T agent node --input-type=module < "$ROOT/e2e/inventory-snapshot.mjs"
  db_psql_rows "SELECT json_build_object('kind','server','observed_at',clock_timestamp(),
    'hold_id',h.id,'run_id',h.run_id,'generation',h.generation,
    'hold_state',h.state,'inventory_guarded',h.inventory_guarded,'final_disposition',h.final_disposition,
    'final_capture_id',h.final_capture_id,'final_source_sha',h.final_source_sha,'final_coverage_digest',h.final_coverage_digest,
    'release_evidence',h.release_evidence,'capture_id',c.id,'capture_state',c.state,'source_sha',c.source_sha,
    'coverage_digest',c.coverage_digest,'manifest_bound',c.manifest_bound,'checksum',c.checksum,'byte_size',c.byte_size,
    'expires_at',c.expires_at,'run_status',r.status,'claim_generation',r.claim_generation)::text
    FROM recovery_custody_holds h JOIN runs r ON r.id=h.run_id LEFT JOIN recovery_captures c ON c.hold_id=h.id
    WHERE h.user_id=(SELECT id FROM users WHERE email='$ADMIN_EMAIL') ORDER BY h.created_at,c.created_at"
  apiget /api/recovery/holds | jq -c '{kind:"owner_recovery",aggregate,holds:[.holds[]|{id,run_id,generation,state,attention,has_available_capture,capture_state,final_receipt}]}'
  apiget /api/workers | jq -c '{kind:"workers",workers:[.workers[]|{id,status,max_concurrent_runs,outbox_pending_messages,outbox_pending_terminal,outbox_blocked,reported_runs}]}'
  local run
  while IFS= read -r run; do
    apiget "/api/runs/$run" | jq -c '{kind:"owner_run",run:(.run|{id,status,health,health_reason,outcome_pending,worker_recovery,fail_origin})}'
  done < <(db_psql_rows "SELECT DISTINCT run_id FROM recovery_custody_holds WHERE user_id=(SELECT id FROM users WHERE email='$ADMIN_EMAIL')")
}
inventory_diagnostic_snapshot() {
  storage_diagnostic_snapshot inventory-failure
  _inventory_diagnostic_rows | tee "$RUNROOT/inventory-diagnostic-$(date -u +%Y%m%dT%H%M%SZ).jsonl"
}
pass() { printf '  \033[32mPASS\033[0m %s\n' "$1"; }
fail() { printf '  \033[31mFAIL\033[0m %s\n' "$1"; exit 1; }

cleanup() {
  local code=$?
  # 🔴 BREADCRUMB FIRST, BEFORE ANYTHING THAT CAN FAIL. It exists to answer one question
  # that was unanswerable after a real run: did the EXIT trap fire at all?
  #
  #   breadcrumb + a teardown/KEEP_STACK line  -> cleanup ran to completion
  #   breadcrumb + NEITHER                     -> cleanup ran and DIED INSIDE
  #   NEITHER                                  -> the trap never fired (signal, or the
  #                                               capture ended before this point)
  #
  # A run ended with no margin report and no teardown line, and none of the three could be
  # distinguished from the log. Three structural hypotheses were eliminated by minimal
  # repro — `set -e` from a failing pipeline in a function, the `env -i` re-exec, and
  # `set -u` in a function all fire the trap normally — and the cause is still unknown.
  # One line converts the next occurrence from an investigation into a reading.
  printf '\n[cleanup] EXIT trap entered (code %s)\n' "$code"
  # #3644 witness container (restore_witness_exec): removed by its exact name; absent is the normal case.
  docker rm -f "cdr-3644-witness-$$" >/dev/null 2>&1 || true
  storage_diagnostic_snapshot teardown || true
  # Margin report BEFORE teardown (PRD #97 M9) — on the failure path too, where it is
  # most useful: a red run's margins usually show the whole suite running hot, which is
  # the difference between "this assertion is wrong" and "this host was slow".
  #
  # 🔴 THE `2>/dev/null` THAT USED TO BE HERE IS GONE, AND ITS REMOVAL IS THE FIX. The
  # wrapper written to stop a broken diagnostic from doing harm was what made its own
  # failure unreportable. `|| true` is what protects the exit code; the stderr suppression
  # protected nothing and cost the only evidence. REPRODUCED: with MARGINS_FILE unbound,
  # `report_margins 2>/dev/null || true` under `set -u` kills the shell MID-CLEANUP and
  # prints nothing at all — `|| true` does not catch it, because an unbound variable is a
  # fatal shell error rather than a command failure, and the redirect eats the one message
  # that would have named it. Empty log, no teardown, no cause.
  #
  # That was not merely hypothetical here: the trap is registered ~200 lines ABOVE
  # MARGINS_FILE's first assignment, so any failure in that window — which covers stack
  # bring-up, where failures are COMMON — hit exactly this. `${MARGINS_FILE:-}` in
  # report_margins closes it at the source; dropping the redirect is what makes the next
  # one visible.
  report_margins || true
  # KEEP_STACK leaves the whole stack running (containers + volumes + rundir) so
  # the auditor can inspect logs, the claim payload path, and the worker's /data
  # against a live run. Tear it down manually with the printed command.
  if [ -n "${KEEP_STACK:-}" ]; then
    say "leaving the stack UP for inspection (KEEP_STACK set)"
    printf '  project:  %s\n  web:      %s\n  rundir:   %s\n' "$PROJECT" "$BASE" "$RUNROOT"
    printf '  logs:     docker compose -p %s logs\n' "$PROJECT"
    printf '  worker:   docker compose -p %s exec agent sh\n' "$PROJECT"
    printf '  teardown: docker compose -p %s --env-file %s -f %s -f %s --profile agent%s down -v\n' \
      "$PROJECT" "$ENVFILE" "$ROOT/docker-compose.yml" "$ROOT/e2e/docker-compose.e2e.yml" \
      "${DOCKER_PROFILE:+ --profile agent-docker}"
    exit $code
  fi
  say "tearing down (down -v)"
  capture_agent_logs teardown before-down absent-ok
  "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  # --- rundir retention on a RED run (PRD #966 M3, D5) ------------------------
  # A red run KEEPS its scratch dir so the per-phase artifacts/ the driver captured
  # survive for post-mortem (and #967's upload). "Red" = a non-zero exit $code OR the
  # driver's `$RUNROOT/.keep-rundir` sentinel, which the driver `touch`es on ANY
  # FAIL (a failed end-of-phase boundary is a FAIL), per D5. The
  # existing KEEP (KEEP_RUNDIR) path keeps it unconditionally and is handled first.
  if [ -n "$KEEP" ]; then
    exit $code
  fi
  if [ "$code" -ne 0 ] || [ -f "$RUNROOT/.keep-rundir" ]; then
    printf '[cleanup] red run — rundir kept: %s\n' "$RUNROOT"
    printf '[cleanup] artifacts: %s\n' "$RUNROOT/artifacts"
    exit $code
  fi
  # The scratch removal MUST NOT flip a passed run to red. Containers write into the
  # bind-mounted fakeremote/ as uids other than the host user — forge-fake's receive-pack
  # as root, the worker as its own in-image uid — so on a CI runner the non-root runner
  # user cannot rm those ref files and `rm -rf` returns non-zero. Under `set -e` that
  # would become the script's exit status, overriding `exit $code` below and failing a
  # green run at teardown. Locally the files are user-owned, so this still cleans fully;
  # on CI the runner is ephemeral and any leftover scratch is discarded with the VM.
  rm -rf "$RUNROOT" || true
  exit $code
}
trap cleanup EXIT

# The worker join token, minted once by phase 13 (after the API is up) then handed to
# every `up`/recreate via the base compose `worker_token` Docker secret (env source
# UZI_WORKER_TOKEN, which phase 13 exports AND provides so it reaches later phases). The
# entrypoint hardens that secret to 0400 worker:worker on every start, so it persists
# read-only across restarts and the runner uid cannot read it (PRD #51 M5) — no per-start
# file re-delivery needed.
# shellcheck disable=SC2034  # set by phase 13 (provides: WTOKEN UZI_WORKER_TOKEN), read by later phases (PRD #966 M1 split)
WTOKEN=""

# retry_read CMD [ARGS...] — run a READ-ONLY command with a short bounded retry, so one
# transient curl/exec blip does not abort the ~20-min run under `set -euo pipefail` (a
# bare point-in-time GET that hiccups would otherwise kill the whole suite). RESTRICTED to
# idempotent GETs — only apiget + fake_state are wrapped below. A retried WRITE could
# double-execute after an ambiguous failure, so the write helpers (apipost/apiput/apipatch,
# fake_post) and db_psql (also used for WRITES, in the #32, #68, #98 and rate-limit phases)
# are deliberately NOT wrapped (PRD #97 M3, fable review). Still returns the last attempt's
# non-zero after 3 tries: this smooths a blip, it never masks a persistent failure. curl -f
# writes nothing to stdout on a failed attempt, so a retry cannot double the captured body.
#
# TWO CORRECTIONS TO THIS COMMENT, both found while building PRD #98 M8b, both the kind of
# defect the comment's own subject matter is about. (1) It listed `apidelete` among the
# helpers "deliberately NOT wrapped". There is no apidelete — it appeared nowhere else in
# this file and was never defined; the harness's single DELETE is an inline `curl -X DELETE`
# against /api/me/secrets/anthropic_token/. It is struck rather than defined, because a
# helper nothing calls is dead code PLUS a comment that has become true about a function
# nobody uses. (2) It cited the db_psql writes by LINE (`:2087/:2191/:2843`), and at the
# time of this edit all three pointed at unrelated text — one blank line, one wait_status,
# and one line of a comment written minutes earlier. This repo's own rule is that a line
# number is meaningless without a SHA; naming the PHASES survives edits.
#
# THEN A THIRD, because the second repair introduced the same family of defect it was
# fixing — one abstraction up. It read "INSERTs, in the #46, #68, #98 and rate-limit
# phases", and both halves were wrong. The `user_secrets` write belongs to **#32**, the
# per-user vault phase; the #46 phase contains no db_psql write at all, only two SELECTs.
# And db_psql performs DELETEs as well, so enumerating only INSERTs understates this
# comment's own argument — which is that a retried WRITE could double-execute. `writes` is
# both accurate and edit-proof. Re-derived by listing the `say "` phase headers and the
# `db_psql "INSERT|DELETE|UPDATE` sites and reading the line numbers against each other,
# rather than by trusting the previous sentence.
retry_read() {
  local n=1 rc
  while :; do
    "$@" && return 0
    rc=$?
    [ "$n" -ge 3 ] && return "$rc"
    n=$((n + 1))
    sleep 0.5
  done
}

# --- api helpers (session cookie + CSRF, like scripts/smoke.sh) --------------
csrf() { awk '$6=="uzi_csrf"{print $7}' "$JAR"; }
login() {
  curl -fsS -c "$JAR" -X POST "$BASE/api/auth/login" -H 'Content-Type: application/json' \
    -d "{\"email\":\"$ADMIN_EMAIL\",\"password\":\"$ADMIN_PASS\"}" >/dev/null
}
apiget()  { retry_read curl -fsS -b "$JAR" "$BASE$1"; }
# apiget_before DEADLINE PATH: apiget bounded by an absolute $SECONDS deadline. Each
# attempt (at most 3, like retry_read) gets curl --max-time of the time remaining, and
# none starts once the deadline has passed, so a blocked read cannot outlive its caller.
apiget_before() {
  local deadline="$1" path="$2" n=1 rem rc
  [[ "$deadline" =~ ^[0-9]+$ ]] || return 2
  while :; do
    rem=$((deadline - SECONDS))
    [ "$rem" -gt 0 ] || return 28
    curl -fsS --max-time "$rem" -b "$JAR" "$BASE$path" && return 0
    rc=$?
    [ "$n" -ge 3 ] && return "$rc"
    n=$((n + 1))
    sleep 0.5
  done
}
apipost() { curl -fsS -b "$JAR" -X POST "$BASE$1" -H 'Content-Type: application/json' \
  -H "X-CSRF-Token: $(csrf)" -d "$2"; }
apiput()  { curl -fsS -b "$JAR" -X PUT "$BASE$1" -H 'Content-Type: application/json' \
  -H "X-CSRF-Token: $(csrf)" -d "$2"; }
apipatch() { curl -fsS -b "$JAR" -X PATCH "$BASE$1" -H 'Content-Type: application/json' \
  -H "X-CSRF-Token: $(csrf)" -d "$2"; }
# db_psql SQL — a bare scalar out of the e2e db (PGPASSWORD from the env-file).
#
# Defined HERE with the other helpers rather than beside its first caller. It used to
# live in the PRD #32 vault-helper block ~1400 lines down, which silently made it
# unavailable to every phase above that point: bash resolves a function at CALL time,
# so an earlier phase using it dies with `db_psql: command not found` (127) — and
# inside a `X="$(db_psql ...)"` assignment `set -e` takes that as the assignment's own
# status and aborts the run with no `fail` line and no diagnosis. Found 2026-07-28
# moving the PRD #35 M6 block earlier. A helper's definition site is a constraint on
# which phases may use it; keep them all up here so there is no such constraint.
#
# The password is read LAZILY, on first call, and that is the other half of hoisting
# this: $ENVFILE is WRITTEN during setup, hundreds of lines below here, so the eager
# `PGPW="$(grep ... "$ENVFILE")"` this replaced aborted the whole run at startup with a
# bare `grep: …/e2e.env: No such file or directory` under `set -e` — before the trap
# had its helpers, so the cleanup itself then died on `report_margins: command not
# found` and the real cause was two errors up. Memoized, so repeat calls cost nothing.
PGPW=""
# A psql DML command-completion TAG (`INSERT 0 1`, `UPDATE 1`, `DELETE 1`, `MERGE n`) is written to
# stdout on its OWN line even under `-t`, alongside any returned row. Two ways it corrupts a scalar
# read (#1351, and the trap phases 37/39/72 already document):
#   - SAME statement (verified against real psql): an `INSERT … RETURNING id` emits `<id>\nINSERT 0 1`;
#   - CROSS invocation (OBSERVED in CI 3/3, mechanism unconfirmed): after a PRIOR phase's discarded
#     `db_psql "INSERT …" >/dev/null`, the FIRST read of the next phase came back `<value>\nINSERT 0 1`
#     (phase 74→75, #1209 triage). A separate `docker compose exec … psql` per call should not bleed a
#     discarded tag, so the exact path is unproven — but the strip below fixes it regardless of cause.
# Either way the old `tr -d '\r\n'` fused `<value>INSERT 0 1` — non-empty (passes a `-n` guard) and
# only exploding statements later inside an unrelated INSERT (`invalid input syntax for type uuid`).
# Drop the tag LINE at the chokepoint (a FULL-line match; no real scalar is `INSERT 0 1`-shaped) so
# every caller gets the clean scalar it already assumes. This retires the per-phase guards in 37/39/72.
_PSQL_TAG_RE='^(INSERT [0-9]+ [0-9]+|UPDATE [0-9]+|DELETE [0-9]+|MERGE [0-9]+)$'
# _psql_strip_tags — from stdin, strip `\r` and drop any DML command-completion tag LINE. The shared
# guts of db_psql/db_psql_rows, split out so e2e/lib.test.sh can exercise it hermetically.
_psql_strip_tags() { tr -d '\r' | awk -v re="$_PSQL_TAG_RE" '$0 !~ re'; }
db_psql() {
  [ -n "$PGPW" ] || PGPW="$(grep '^POSTGRES_PASSWORD=' "$ENVFILE" | cut -d= -f2-)"
  "${COMPOSE[@]}" exec -T -e PGPASSWORD="$PGPW" db psql -U uzi -d uzi -tAc "$1" | _psql_strip_tags | tr -d '\n'
}
# db_psql_rows SQL — like db_psql but PRESERVES row boundaries (one row per line).
# db_psql collapses newlines (tr -d '\r\n') for scalar reads; use THIS for any
# query whose result is enumerated row-by-row (the driver boundary's samples, the
# multi-row artifact dumps) so 2+ rows don't fuse into one garbage token. It strips
# only `\r`, keeping `\n` row separators, and drops any DML command-completion tag LINE
# (see db_psql) so a stray `INSERT 0 1` can never masquerade as an enumerated row. The
# password comes from PGPW when set, else is read from ENVFILE on every call (this function
# never writes PGPW: its body is a subshell).
#
# Optional SECS (a positive integer, else return 1) bounds the whole read: the compose exec runs
# under `timeout --signal=KILL SECS` (or `gtimeout`); with neither installed it prints
# 'db_psql_rows: no timeout limiter' to stderr and returns non-zero rather than run unbounded.
# The body is a ( ... ) subshell with its own `set -o pipefail`, so a psql/compose failure or a
# limiter kill is the function's exit status instead of being masked by the strip filter, and the
# option never leaks into the caller. (PGPW is therefore re-read per call; the grep is cheap.)
db_psql_rows() (
  set -o pipefail
  local pw="$PGPW" secs="${2:-}" lim=()
  [ -n "$pw" ] || pw="$(grep '^POSTGRES_PASSWORD=' "$ENVFILE" | cut -d= -f2-)"
  if [ -n "$secs" ]; then
    case "$secs" in *[!0-9]*) return 1 ;; esac
    [ "$((10#$secs))" -gt 0 ] || return 1
    if command -v timeout >/dev/null 2>&1; then lim=(timeout --signal=KILL "$secs")
    elif command -v gtimeout >/dev/null 2>&1; then lim=(gtimeout --signal=KILL "$secs")
    else echo 'db_psql_rows: no timeout limiter' >&2; return 1; fi
  fi
  ${lim[@]+"${lim[@]}"} "${COMPOSE[@]}" exec -T -e PGPASSWORD="$pw" db psql -U uzi -d uzi -tAc "$1" | _psql_strip_tags
)
# create_run REPO_ID ISSUE_IID — POST a run, tolerating ONLY the transient
# `404 "issue not found on this repo's board"`. That 404 is a create-then-immediately-use
# race against the fast (2s) poller the PRD #24 MR-close phase leaves running: a board
# reconcile that snapshotted the forge BEFORE the just-created issue can momentarily drop
# it from the board cache, and the NEXT poll re-adds it. Bounded-retry ONLY that exact
# 404; fail loudly on any OTHER status or a persistent 404 (never blanket-swallow 404s —
# that would mask a real regression). Prints the run id on stdout; diagnostics to stderr.
# e2e-only (prod polls at 24h, so this race cannot occur there). PRD #51 M6 hardening.
create_run() {
  local repo="$1" iid="$2" code out="$RUNROOT/.run-create.json"
  for _ in 1 2 3 4 5 6; do
    code="$(curl -sS -b "$JAR" -o "$out" -w '%{http_code}' -X POST "$BASE/api/repos/$repo/runs" \
      -H 'Content-Type: application/json' -H "X-CSRF-Token: $(csrf)" -d "{\"issue_iid\":$iid}")"
    case "$code" in
      200|201) jq -r '.run.id' "$out"; return 0 ;;
      404)
        grep -q "issue not found on this repo's board" "$out" \
          || { echo "create_run: non-transient 404 for issue #$iid: $(cat "$out")" >&2; return 1; }
        sleep 1 ;;  # transient board-reconcile race; the next poll re-adds the issue
      *) echo "create_run: HTTP $code for issue #$iid: $(cat "$out")" >&2; return 1 ;;
    esac
  done
  echo "create_run: still transient-404 'issue not found on this repo's board' after 6 tries (issue #$iid)" >&2
  return 1
}
# fresh_code METHOD PATH [BODY] — a non-admin (fresh user) request; prints only the
# HTTP status (no -f), for authz assertions. CSRF from the fresh user's jar.
fresh_code() {
  local method="$1" p="$2" body="${3:-}" tok
  tok="$(awk '$6=="uzi_csrf"{print $7}' "$FRESHJAR")"
  if [ -n "$body" ]; then
    curl -sS -b "$FRESHJAR" -o /dev/null -w '%{http_code}' -X "$method" "$BASE$p" \
      -H 'Content-Type: application/json' -H "X-CSRF-Token: $tok" -d "$body"
  else
    curl -sS -b "$FRESHJAR" -o /dev/null -w '%{http_code}' -X "$method" "$BASE$p" \
      -H 'Content-Type: application/json' -H "X-CSRF-Token: $tok"
  fi
}
# apiput_code — like apiput but never -f: echoes the HTTP status and swallows the
# body, so the caller can assert on 200-vs-4xx (the concurrent-PUT race).
apiput_code() { curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X PUT "$BASE$1" \
  -H 'Content-Type: application/json' -H "X-CSRF-Token: $(csrf)" -d "$2"; }
# apipost_code — like apipost but never -f: echoes only the HTTP status, for
# asserting a 422 (the uzi run-eligibility gate refusing a non-uzi issue).
apipost_code() { curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X POST "$BASE$1" \
  -H 'Content-Type: application/json' -H "X-CSRF-Token: $(csrf)" -d "$2"; }
# boundary_cancel PATH SECS EVIDENCE_PREFIX — the end-of-phase boundary's one-shot run cancel
# (e2e/driver.sh). Bounded by curl --max-time SECS, and every outcome is kept as evidence files:
# PREFIX.body (response), PREFIX.http (status), PREFIX.stderr, PREFIX.exit (curl's exit status).
# Returns 0 iff curl exited 0 AND the status is 2xx; a timeout (curl 28), a transport failure and a
# 4xx/5xx all return 1, and the caller reads PREFIX.exit/.http to tell them apart.
boundary_cancel() {
  local rc=0 code
  curl -sS --max-time "$2" -o "$3.body" -w '%{http_code}' -b "$JAR" -X POST "$BASE$1" \
    -H 'Content-Type: application/json' -H "X-CSRF-Token: $(csrf)" \
    -d '{"kind":"cancel","body":""}' > "$3.http" 2> "$3.stderr" || rc=$?
  printf '%s\n' "$rc" > "$3.exit"
  [ "$rc" -eq 0 ] || return 1
  code="$(cat "$3.http")"
  case "$code" in 2??) return 0 ;; *) return 1 ;; esac
}

# wait_http — poll /api/health until the stack answers. Instrumented (PRD #97 M9b)
# even though it is defined ABOVE record_margin: bash resolves function names at call
# time, and the first wait_http call (~:700) is far below the MARGINS_FILE arming
# (~:535), so this is correct as written — do not "fix" the ordering.
wait_http() {
  local timeout=90
  local start=$SECONDS deadline=$((SECONDS + timeout))
  while [ $SECONDS -lt $deadline ]; do
    if curl -fsS "$BASE/api/health" >/dev/null 2>&1; then
      record_margin "api health" "$((SECONDS - start))" "$timeout"; return 0
    fi
    sleep 0.3
  done
  fail "api health never came up at $BASE"
}

# wait_eq WANT TIMEOUT DESC GETTER [ARGS...] — the generic "reaches state X" wait:
# poll GETTER until its output equals WANT. Every simple equality wait shares this
# skeleton. Bespoke loops remain where the wait is not a plain equality: extra
# early-fail conditions (wait_status, wait_autopilot_done, wait_notes), a non-equality
# predicate (wait_http, wait_review, wait_msg_kind, wait_msg_text, wait_tool_result),
# or a value to echo back on success (wait_run_for_issue).
# ── margin instrumentation (PRD #97 M9, completed in M9b) ─────────────────────
# Every wait_* helper records how long it ACTUALLY waited against the ceiling it was
# given; the tightest are printed at the end of the run. A bare PASS cannot distinguish
# "settled instantly" from "made it with 200ms to spare on a 20s ceiling", and that
# difference is the whole question when deciding whether a phase is safe to speed up or
# is quietly one slow host away from red.
#
# Coverage is now EVERY wait_* helper in this file. Instrumenting the shared wait_eq
# covers its seven wrappers in one place (wait_worker_online / wait_board_pipeline /
# wait_card_pipeline / wait_verdict / wait_card_column / wait_run_mr_state /
# wait_health); the nine helpers with bespoke loops each record at their own success
# return: wait_status, wait_http, wait_run_for_issue, wait_autopilot_done, wait_notes,
# wait_review, wait_msg_kind, wait_msg_text, wait_tool_result. The last three are the
# 20s chat-phase ceilings — the tightest in the suite, and blind until M9b.
#
# Deliberately NOT instrumented, named individually so this claim is checkable rather
# than asserted (M9b exists because M9's coverage claim was not). Each is cited by a
# UNIQUE CONTENT ANCHOR — grep the quoted string — never by line number: this file's
# refs have already gone stale by ~400 lines once, and the first draft of this very
# block cited six line numbers that its own 11 added lines invalidated as it was
# written. One of them then resolved to `wait_run_for_issue()`, an INSTRUMENTED helper,
# inside the bullet claiming it was uninstrumented. A ref that resolves to something
# plausible and wrong costs more than no ref at all. Anchors cannot drift.
#   * four INLINE `while [ $SECONDS -lt … ]` loops that are not helpers, each named by
#     the variable holding its deadline: `deadline=$((SECONDS + 20))` (second proposal
#     card, 20s), `rv_deadline` (plan-revision v2 pickup, 60s), `cap_deadline` (worker
#     cap re-advertise, 40s), `det_end` (docker self-detect, 45s). All four `break` on
#     success and leave the verdict to an assertion AFTER the loop, so the loop has no
#     success return to hang a record on, and the deadline is a give-up point rather
#     than a ceiling anything is asserted against.
#   * a fifth inline loop, `if_end` (PRD #47 (c), 90s), is INVERTED: it polls for a
#     condition that must NEVER become true (health flipping to `stalled`), so running
#     the full 90s IS the success. A record there would print "waited 90s of 90s,
#     headroom 0s" on every green run — the single most alarming row in the report, for
#     a loop behaving exactly as designed.
#   * `assert_no_run_for_issue()` is a fixed `sleep`, not a wait: it settles for a few
#     detector ticks and then reads once. There is no polling, no success event to time,
#     and no ceiling — elapsed is the sleep argument by construction, so a record would
#     carry zero information. Out of scope.
# Five inline loops in total, plus the one fixed sleep. Give any of them a real ceiling
# contract of its own before instrumenting it.
#
# Every helper binds its ceiling into a LOCAL and uses that local for both the deadline
# and the record, so the reported ceiling can never drift from the enforced one. The
# two-statement shape below is LOAD-BEARING, not style:
#
#     local run="$1" timeout="${3:-90}"            # statement 1: bind the ceiling
#     local start=$SECONDS deadline=$((SECONDS + timeout))   # statement 2: use it
#
# bash expands a `local`'s arguments BEFORE executing it, so assignments within ONE
# `local` do not sequence — `timeout` is still unset while `$((SECONDS + timeout))` is
# expanded. Under this script's `set -euo pipefail`, that is not a wrong number, it is a
# HARD ABORT: `bash: timeout: unbound variable`, exit 1, on the very first wait the
# suite reaches. Collapsing these two statements into one therefore takes the whole run
# down, and the failure names the loop variable rather than the edit that caused it.
# (Verified: the collapsed form aborts under `set -u`; without `set -u` it silently
# yields a garbage ceiling instead, which is how it reads as harmless when tried in a
# bare shell.) The code as written is correct and always has been — this note exists to
# stop a future tidy-up, not to flag a live defect.
#
# Diagnostic ONLY: record_margin never asserts and never fails a run — a broken
# diagnostic must not be able to turn a good run red. It is called on the SUCCESS path
# only, never on a fail/early-exit path, and never in a position that could change a
# helper's exit status or pollute its stdout (wait_run_for_issue echoes a run id).
# Resolution is whole seconds ($SECONDS, portable everywhere); that cannot resolve
# sub-second waits, but the question it answers is "which ceilings are we approaching",
# where 1s granularity is ample. Sub-second precision where it matters is done per site
# (see PRD #95). Descriptions carry run ids / issue iids / status+kind literals only —
# never bodies, tokens, or vault material.
MARGINS_FILE=""   # assigned once RUNROOT exists (see the mkdir below)
record_margin() { # record_margin DESC WAITED_S TIMEOUT_S
  [ -n "${MARGINS_FILE:-}" ] || return 0
  printf '%s\t%s\t%s\n' "$2" "$3" "$1" >> "$MARGINS_FILE" 2>/dev/null || true
}

# report_margins — print the waits that came closest to their ceiling. Sorted by
# headroom (timeout - waited) ascending, so the most fragile are first. The cut-off is
# 20 (was 12): M9b roughly doubled the number of instrumented sites, and a top-12 taken
# over twice the population hides exactly the newly-visible tight waits it was added
# to expose.
report_margins() {
  # ${MARGINS_FILE:-}, not $MARGINS_FILE: cleanup calls this, and cleanup can fire BEFORE the
  # assignment ~200 lines below the trap. Under `set -u` a bare reference there is a FATAL
  # shell error, not a return — it kills cleanup mid-flight with no teardown and no message.
  [ -n "${MARGINS_FILE:-}" ] && [ -s "${MARGINS_FILE:-}" ] || return 0
  say "PRD #97 M9 — wait_* margin report (tightest first; headroom = ceiling - actual)"
  # Emit "<headroom>\t<line>", numeric-sort on the leading key, then strip it — sorting
  # the rendered text directly does not work (the number is not at a field boundary).
  # Truncate with `sed -n '1,20p'`, NOT `head -20`: head closes the pipe after 20 lines,
  # sending SIGPIPE upstream to cut ("cut: write error: Broken pipe" in the log). sed drains
  # the whole stream (no early exit without `q`), so nothing upstream gets a broken pipe.
  awk -F'\t' '{ printf "%d\t  %-46s waited %3ss of %3ss ceiling (headroom %3ss)\n", $2-$1, substr($3,1,46), $1, $2, $2-$1 }' \
    "$MARGINS_FILE" | sort -n -k1,1 | cut -f2- | sed -n '1,20p'
  printf '  (%s instrumented waits this run; whole-second resolution)\n' "$(wc -l < "$MARGINS_FILE" | tr -d ' ')"
}

wait_eq() {
  local want="$1" timeout="$2" desc="$3"; shift 3
  local start=$SECONDS deadline=$((SECONDS + timeout)) got
  while [ $SECONDS -lt $deadline ]; do
    got="$("$@")"
    if [ "$got" = "$want" ]; then record_margin "$desc -> $want" "$((SECONDS - start))" "$timeout"; return 0; fi
    sleep 0.3
  done
  fail "timeout: $desc never reached '$want' (last: '${got:-none}')"
}

# Claim-payload-only fixtures, not executors: support the completion contract and
# the frozen repo-agent source/request carried by every new issue claim (#3940/#3941).
# Do not copy the real worker's recovery/publication capabilities: these fixtures
# neither execute agents nor promise those durable protocols.
synthetic_issue_worker_capabilities() {
  printf '%s\n' '["completion_interlock_v1","repo_agent_source_v1","agent_source_request_v1"]'
}

# Verify the owner consent bit before a phase exposes more issues to the poller.
set_owner_autopilot() {
  local enabled="$1"
  apiput /api/me/autopilot "$(jq -cn --argjson enabled "$enabled" '{enabled:$enabled}')" \
    | jq -e --argjson enabled "$enabled" '.user.autopilot_enabled == $enabled' >/dev/null
}

# One-shot getters for wait_eq (and for direct point-in-time assertions).
worker_status()         { apiget /api/workers | jq -r '.workers[0].status // empty'; }
# Worker resource stats (PRD #49): the sample the worker self-reports from its own
# cgroup v2 files on each heartbeat, surfaced on the workers DTO. source is the
# non-empty enum once a sample lands; mem_bytes is the working-set byte count.
worker_stats_source()   { apiget /api/workers | jq -r '.workers[0].stats_source // empty'; }
worker_stats_mem()      { apiget /api/workers | jq -r '.workers[0].stats_mem_bytes // empty'; }
board_pipeline_status() { apiget "/api/repos/$REPO_ID/board" | jq -r '.board.pipeline.status // empty'; }
card_pipeline_status()  { apiget "/api/repos/$REPO_ID/board" | jq -r --argjson iid "$1" '.board.cards[] | select(.iid==$iid) | .pipeline.status // empty'; }
run_verdict()           { apiget "/api/runs/$1" | jq -r '.run.fix_verdict // empty'; }
run_mr_state()          { apiget "/api/runs/$1" | jq -r '.run.mr_state // empty'; }
run_health()            { apiget "/api/runs/$1" | jq -r '.run.health'; }
# card_column IID — the board's resolved column for one issue (empty = Open).
card_column()           { apiget "/api/repos/$REPO_ID/board" | jq -r --argjson iid "$1" '.board.cards[] | select(.iid==$iid) | .column'; }
# run_input_delivery RUN — the receipt state of the run's newest follow_up in its
# owner-scoped steer queue (PRD #95), keyed on consumed_at only: "received" once consumed_at
# is set (the worker has it; it says nothing about routing or prompt inclusion, which the
# web/CLI derive from applied_at / included_at), "queued" while null, "none" when the
# queue is empty. The read endpoint returns newest-first, so .[0] is the latest.
run_input_delivery()    { apiget "/api/runs/$1/inputs" | jq -r '(.inputs // []) | if length == 0 then "none" elif (.[0].consumed_at != null) then "received" else "queued" end'; }

wait_worker_online()  { wait_eq online 40 "worker status" worker_status; }
# Poller-driven waits: PRD #6 CI badges + verification stamp, PRD #24 card moves
# and the watcher-maintained runs.mr_state (PRD #33 surfaces it on the run).
wait_board_pipeline() { wait_eq "$1" "${2:-30}" "board pipeline" board_pipeline_status; }
wait_card_pipeline()  { wait_eq "$2" "${3:-30}" "card #$1 pipeline" card_pipeline_status "$1"; }
wait_verdict()        { wait_eq "$2" "${3:-30}" "run $1 fix_verdict" run_verdict "$1"; }
wait_card_column()    { wait_eq "$2" "${3:-40}" "card #$1 column" card_column "$1"; }
wait_run_mr_state()   { wait_eq "$2" "${3:-30}" "run $1 mr_state" run_mr_state "$1"; }
# wait_health: a run's health flag (PRD #47) rides the run DTO. Generous default
# (a stall needs ~75s of quiet plus a sweep tick).
wait_health()         { wait_eq "$2" "${3:-120}" "run $1 health" run_health "$1"; }

# wait_custody_headroom NEEDED [TIMEOUT]: reserve the case's requested admission
# headroom using the canonical admission_counted_holds aggregate (ADR-2445).
# Total open custody is diagnostic only. Preserve cross-phase source protection.
wait_custody_headroom() {
  local needed="$1" timeout="${2:-180}" start=$SECONDS snapshot count open_count limit
  [[ "$needed" =~ ^[1-9][0-9]*$ ]] || fail "custody headroom: invalid needed=$needed"
  while :; do
    snapshot="$(apiget /api/recovery/holds)"
    count="$(printf '%s' "$snapshot" | jq -er '.aggregate.admission_counted_holds | select(type=="number" and .>=0 and .==floor)')" || fail "custody headroom: invalid admission count"
    open_count="$(printf '%s' "$snapshot" | jq -er '.aggregate.open_holds | select(type=="number" and .>=0 and .==floor)')" || fail "custody headroom: invalid open count"
    limit="$(printf '%s' "$snapshot" | jq -er '.aggregate.custody_hold_limit | select(type=="number" and .>=0 and .==floor)')" || fail "custody headroom: invalid admission limit"
    if [ "$limit" = 0 ] || [ $((count + needed)) -le "$limit" ]; then
      pass "custody headroom: counted=$count open=$open_count limit=$limit needed=$needed; evidence preserved"
      printf '%s' "$snapshot" | jq -c '.holds[] | select(.state=="open" and .attention=="source_only") | {id,run_id,generation,attention}'
      return 0
    fi
    if [ $((SECONDS - start)) -ge "$timeout" ]; then
      printf 'custody headroom exhausted: counted=%s open=%s limit=%s needed=%s\n' "$count" "$open_count" "$limit" "$needed"
      printf '%s' "$snapshot" | jq -c '.holds[] | select(.state=="open") | {id,run_id,generation,attention,capture_state}'
      local run
      while IFS= read -r run; do
        apiget "/api/runs/$run" | jq -c '.run | {id,status,claim_generation}'
      done < <(printf '%s' "$snapshot" | jq -r '[.holds[] | select(.state=="open") | .run_id] | unique[]')
      fail "custody headroom timeout: counted=$count open=$open_count limit=$limit needed=$needed after ${timeout}s; evidence preserved"
    fi
    sleep 2
  done
}

# An ephemeral fixture with no bound run may be reaped between any two checks.
# Absence is global by exact UUID, never inferred from an empty owner-filtered read.
fixture_worker_absent() {
  local worker="$1" count
  [[ "$worker" =~ ^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$ ]] || return 1
  count="$(db_psql "SELECT count(*) FROM workers WHERE id='$worker'")" || return 1
  [ "$count" = 0 ]
}

# Delete only the owned ephemeral peer, or prove the reaper already removed it.
# SQL errors and unexpected RETURNING values remain failures, even if a later read is empty.
remove_fixture_ephemeral_worker() {
  local worker="$1" owner="$2" removed
  [[ "$worker" =~ ^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$ &&
     "$owner" =~ ^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$ ]] || return 1
  removed="$(db_psql "DELETE FROM workers WHERE id='$worker' AND user_id='$owner' AND ephemeral RETURNING id")" || return 1
  [ "$removed" != "$worker" ] || return 0
  [ -z "$removed" ] && fixture_worker_absent "$worker"
}

# End-of-fixture owner choice, ONLY for an explicit run/generation whose phase
# already proved preservation. Captured holds wait for the worker's exact archive
# FINAL; only capture-less holds use owner discard. The receipt path requires every
# available archive to stay available and unchanged. The owner disposition requires each
# one to keep its listed id/checksum/byte_size and either stay available or have been
# expired by the worker's published-redundant claim (#2625, ExpireRedundantCapture), which
# can land concurrently with the discard; that path proves listed metadata, not bytes.
resolve_fixture_source_hold() {
  local run="$1" generation="$2" view hold id state before after reply
  local timeout="${3:-120}" restored_at="${4:-}" start=$SECONDS snapshot attention
  local rem rc last_snapshot=none diag_limiter diag_rc
  [[ "$timeout" =~ ^[1-9][0-9]*$ ]] || fail "invalid fixture receipt timeout: $timeout"
  # One deadline for the whole call: the capture wait and the archive receipt share it,
  # and every read (run, holds, archive listings, receipt SQL) is bounded by what
  # remains (apiget_before / db_psql_rows SECS), never reset.
  local deadline=$((start + timeout))
  [[ "$run" =~ ^[0-9a-fA-F-]{36}$ && "$generation" =~ ^[1-9][0-9]*$ ]] \
    || fail "invalid fixture hold identity: run=$run generation=$generation"
  view="$(apiget_before "$deadline" "/api/runs/$run")" \
    || fail "fixture hold run read failed or exceeded the ${timeout}s deadline: run=$run"
  printf '%s' "$view" | jq -e --arg run "$run" '.run.id==$run and (.run.status|IN("completed","failed","cancelled"))' >/dev/null \
    || fail "fixture hold run is not terminal: $run"
  view="$(apiget_before "$deadline" /api/recovery/holds)" \
    || fail "fixture hold read failed or exceeded the ${timeout}s deadline: run=$run generation=$generation"
  hold="$(printf '%s' "$view" | jq -c --arg run "$run" --argjson generation "$generation" \
    '[.holds[] | select(.run_id==$run and .generation==$generation)]')"
  [ "$(printf '%s' "$hold" | jq -r 'length')" = 1 ] || fail "fixture hold missing/ambiguous: run=$run generation=$generation $hold"
  id="$(printf '%s' "$hold" | jq -r '.[0].id')"
  [[ "$id" =~ ^[0-9a-fA-F-]{36}$ ]] || fail "invalid fixture hold id: $hold"
  # A capture still being prepared/uploaded settles on its own; wait it out on the
  # shared deadline, then branch on whatever it became (available, source_only, released).
  while [ "$(printf '%s' "$hold" | jq -r '.[0].attention // ""')" = capturing ]; do
    if [ $((SECONDS - start)) -ge "$timeout" ]; then
      fail "fixture hold still capturing after ${timeout}s: run=$run generation=$generation hold=$id"
    fi
    sleep 1
    # The pause itself may spend the budget: report the capture, not a refused read.
    [ "$SECONDS" -lt "$deadline" ] \
      || fail "fixture hold still capturing after ${timeout}s: run=$run generation=$generation hold=$id"
    view="$(apiget_before "$deadline" /api/recovery/holds)" \
      || fail "fixture hold read failed or exceeded the ${timeout}s deadline: run=$run generation=$generation hold=$id"
    hold="$(printf '%s' "$view" | jq -c --arg run "$run" --argjson generation "$generation" \
      '[.holds[] | select(.run_id==$run and .generation==$generation)]')"
    [ "$(printf '%s' "$hold" | jq -r 'length')" = 1 ] || fail "fixture hold missing/ambiguous: run=$run generation=$generation $hold"
    [ "$(printf '%s' "$hold" | jq -r '.[0].id')" = "$id" ] || fail "fixture hold identity changed: run=$run generation=$generation $hold"
    # A transition first observed at or past the deadline is never acted on; a hold
    # still capturing falls through to the loop's own timeout diagnostic.
    attention="$(printf '%s' "$hold" | jq -r '.[0].attention // ""')"
    if [ "$SECONDS" -ge "$deadline" ] && [ "$attention" != capturing ]; then
      fail "fixture hold changed after the ${timeout}s deadline: run=$run generation=$generation hold=$id $hold"
    fi
  done
  state="$(printf '%s' "$hold" | jq -r '.[0].state')"
  case "$state" in
    released|discarded) pass "fixture hold already resolved: run=$run generation=$generation hold=$id"; return ;;
    open) ;;
    *) fail "unexpected fixture hold state: $hold" ;;
  esac
  if printf '%s' "$hold" | jq -e '.[0] | .has_available_capture==true and .capture_state=="available"' >/dev/null; then
    before="$(apiget_before "$deadline" "/api/runs/$run/archives")" \
      || fail "fixture archive listing failed or exceeded the ${timeout}s deadline: run=$run hold=$id"
    before="$(printf '%s' "$before" | jq -ce '.archives|select(type=="array")|[.[]|select(.state=="available")|{id,checksum,byte_size}]')" \
      || fail "fixture archive listing malformed: run=$run hold=$id"
    while :; do
      # The receipt SQL is bounded by what remains of the shared deadline (db_psql_rows
      # SECS kills the compose exec); past the deadline no read starts at all.
      rc=0; rem=$((deadline - SECONDS))
      if [ "$rem" -gt 0 ]; then
        snapshot="$(db_psql_rows "SELECT json_build_object('run_id',r.id,'run_status',r.status,
          'holds',COALESCE((SELECT json_agg(json_build_object('id',h.id,'run_id',h.run_id,'generation',h.generation,
            'state',h.state,'inventory_guarded',h.inventory_guarded,'created_at',h.created_at,'updated_at',h.updated_at,
            'final_disposition',h.final_disposition,'release_evidence',h.release_evidence,
            'final_capture_id',h.final_capture_id,'final_source_sha',h.final_source_sha,'final_coverage_digest',h.final_coverage_digest,
            'archive_matches',EXISTS(SELECT 1 FROM recovery_captures c WHERE c.id=h.final_capture_id
              AND c.hold_id=h.id AND c.run_id=h.run_id AND c.user_id=h.user_id AND c.original_worker_id=h.original_worker_id
              AND c.manifest_bound AND c.state='available' AND c.expires_at>clock_timestamp()
              AND c.source_sha=h.final_source_sha AND c.coverage_digest=h.final_coverage_digest),
            'captures',COALESCE((SELECT json_agg(json_build_object('id',c.id,'state',c.state,'manifest_bound',c.manifest_bound,
              'source_sha',c.source_sha,'coverage_digest',c.coverage_digest,'expires_at',c.expires_at))
              FROM recovery_captures c WHERE c.hold_id=h.id),'[]'::json),
            'worker',(SELECT json_build_object('id',w.id,'status',w.status,'last_heartbeat_at',w.last_heartbeat_at,
              'updated_at',w.updated_at,'online_since',w.online_since)
              FROM workers w WHERE w.id=h.original_worker_id))) FROM recovery_custody_holds h
            WHERE h.run_id=r.id AND h.user_id=r.user_id AND h.generation=$generation),'[]'::json))::text
          FROM runs r WHERE r.id='$run' AND r.user_id=(SELECT id FROM users WHERE email='$ADMIN_EMAIL')" "$rem")" || rc=$?
      else
        rc=28
      fi
      if [ "$rc" = 0 ]; then
        snapshot="${snapshot//$'\n'/}"
        last_snapshot="$snapshot"
        printf '%s' "$snapshot" | jq -e --arg run "$run" --arg id "$id" --argjson gen "$generation" '
          .run_id==$run and (.run_status|IN("completed","failed","cancelled")) and
          (.holds|type=="array" and length==1) and (.holds[0] | .id==$id and .run_id==$run and .generation==$gen and .inventory_guarded==true)' >/dev/null \
          || fail "fixture receipt changed identity or outcome: $snapshot"
        if printf '%s' "$snapshot" | jq -e '.holds[0].state=="released"' >/dev/null; then
          printf '%s' "$snapshot" | jq -e '.holds[0] | .final_disposition=="archive" and .release_evidence=="archive" and .archive_matches==true' >/dev/null \
            || fail "fixture receipt lacks archive proof: $snapshot"
          after="$(apiget_before "$deadline" "/api/runs/$run/archives")" \
            || fail "fixture archive listing failed or exceeded the ${timeout}s deadline: run=$run hold=$id"
          printf '%s' "$after" | jq -e --argjson before "$before" \
            '[.archives[]|select(.state=="available")|{id,checksum,byte_size}] as $after | all($before[]; . as $archive | any($after[]; .==$archive))' >/dev/null \
            || fail "fixture receipt changed an available archive: run=$run hold=$id"
          pass "fixture archive custody receipt: run=$run generation=$generation hold=$id; archives preserved"
          return
        fi
        printf '%s' "$snapshot" | jq -e '.holds[0] | .state=="open" and .final_disposition==null and .release_evidence==null
          and (.captures|type=="array" and any(.[]; .state=="available"))' >/dev/null \
          || fail "fixture receipt has unexpected disposition or capture state: $snapshot"
      elif [ "$SECONDS" -lt "$deadline" ]; then
        fail "fixture receipt read failed (rc=$rc) before the ${timeout}s deadline: run=$run hold=$id"
      fi
      # One evidence block for a receipt that never released and for a read the deadline
      # cut short; the last good snapshot is kept, never blanked.
      if [ "$rc" != 0 ] || [ "$SECONDS" -ge "$deadline" ]; then
        printf 'fixture receipt timeout evidence: restore_at=%s snapshot=%s read_rc=%s\n' "${restored_at:-unknown}" "$last_snapshot" "$rc"
        if [ -n "$restored_at" ]; then
          # Evidence only, after the deadline decided the failure: its own 5s allowance plus a
          # 2s kill grace (never the expired receipt budget), never retried, never unbounded.
          diag_limiter="$(_docker_wire_diag_limiter)"
          if [ -n "$diag_limiter" ]; then
            diag_rc=0
            "$diag_limiter" -k 2 5 "${COMPOSE[@]}" logs --no-color --since "$restored_at" --tail 80 agent || diag_rc=$?
            [ "$diag_rc" = 0 ] || echo "fixture receipt diagnostic: agent log tail unavailable or timed out (rc=$diag_rc)"
          else
            echo 'fixture receipt diagnostic: agent log tail skipped (no timeout command)'
          fi
        fi
        fail "fixture archive custody receipt timeout after ${timeout}s; evidence preserved"
      fi
      sleep 1
    done
  fi
  printf '%s' "$hold" | jq -e '.[0] | .attention=="source_only" and .has_available_capture==false and (.capture_state // "")==""' >/dev/null \
    || fail "fixture hold is not a capture-less owner decision: $hold"
  before="$(apiget_before "$deadline" "/api/runs/$run/archives")" \
    || fail "fixture archive listing failed or exceeded the ${timeout}s deadline: run=$run hold=$id"
  printf '%s' "$before" | jq -e --arg id "$id" '.archives|type=="array" and all(.[]; .hold_id!=$id)' >/dev/null \
    || fail "fixture hold has capture evidence: $id"
  before="$(printf '%s' "$before" | jq -c '[.archives[]|select(.state=="available")|{id,checksum,byte_size}]')"
  # Immediately before the owner disposition: past the deadline nothing is discarded.
  [ "$SECONDS" -lt "$deadline" ] \
    || fail "fixture hold deadline of ${timeout}s passed before the owner disposition: run=$run generation=$generation hold=$id"
  reply="$(uzi_cli run discard "$run" --hold "$id" --yes --json)" || fail "fixture owner disposition failed: run=$run hold=$id"
  printf '%s' "$reply" | jq -e '.discarded==true' >/dev/null || fail "fixture owner disposition not acknowledged: $reply"
  view="$(apiget_before "$deadline" /api/recovery/holds)" \
    || fail "fixture owner disposition re-read failed or exceeded the ${timeout}s deadline (discard was acknowledged): run=$run hold=$id"
  printf '%s' "$view" | jq -e --arg run "$run" --arg id "$id" --argjson generation "$generation" \
    '[.holds[] | select(.id==$id and .run_id==$run and .generation==$generation)] | length==1 and .[0].state=="discarded"' >/dev/null \
    || fail "fixture owner disposition has no exact discarded row: run=$run hold=$id"
  after="$(apiget_before "$deadline" "/api/runs/$run/archives")" \
    || fail "fixture archive listing failed or exceeded the ${timeout}s deadline (discard was acknowledged): run=$run hold=$id"
  if ! printf '%s' "$after" | jq -e --argjson before "$before" \
    '[.archives[]] as $after | all($before[]; . as $archive | any($after[];
       .id==$archive.id and .checksum==$archive.checksum and .byte_size==$archive.byte_size
       and ((.state=="available" and {id,checksum,byte_size}==$archive)
            or (.state=="expired" and .reason=="published_redundant"))))' >/dev/null; then
    # Identifies which rows changed and how (the first 20 failing before rows, plus after rows that
    # share their id or match no before id); says nothing about read ordering.
    printf 'fixture owner disposition archive evidence: %s\n' \
      "$(printf '%s' "$after" | jq -c --argjson before "$before" \
        '[.archives[]] as $after | ($before|map(.id)) as $ids
         | [$before[] | . as $archive | select(any($after[];
             .id==$archive.id and .checksum==$archive.checksum and .byte_size==$archive.byte_size
             and ((.state=="available" and {id,checksum,byte_size}==$archive)
                  or (.state=="expired" and .reason=="published_redundant"))) | not)] as $failed
         | {before_count:($before|length), failed_count:($failed|length), failed:$failed[:20],
            after:[$after[] | select(.id as $i | any($failed[:20][]; .id==$i) or (any($ids[]; .==$i) | not))
                   | {id,state,reason,checksum,byte_size}][:20]}' 2>/dev/null \
        || echo unavailable)"
    fail "fixture owner disposition changed an available archive: run=$run hold=$id"
  fi
  pass "fixture owner decision recorded: run=$run generation=$generation hold=$id; available archives unchanged or expired as published-redundant"
}

# Validate immutable held FINAL provenance; expiry and ref deletion do not revoke it.
held_custody_receipt_valid() {
  jq -e '. as $run | .holds[0] as $h | $h.publication as $p |
    ($run.owner_id|type=="string" and length>0) and ($run.repo_id|type=="string" and length>0) and
    ($h.id|type=="string" and length>0) and ($h.original_worker_id|type=="string" and length>0) and
    ($h.final_publication_id|type=="string" and length>0) and ($p|type)=="object" and
    $h.inventory_guarded==true and $h.state=="released" and
    $h.final_disposition=="held_publication" and $h.release_evidence=="held_publication" and
    $h.final_capture_id==null and ($h.final_source_sha|type=="string" and test("^([0-9a-f]{40}|[0-9a-f]{64})$")) and
    ($h.final_coverage_digest|type=="string" and test("^[0-9a-f]{64}$")) and
    $h.run_id==$run.run_id and $h.user_id==$run.owner_id and $h.repo_id==$run.repo_id and
    ($h.generation|type=="number" and .>0 and .==floor) and
    $p.id==$h.final_publication_id and $p.hold_id==$h.id and $p.run_id==$h.run_id and
    $p.user_id==$h.user_id and $p.repo_id==$h.repo_id and $p.generation==$h.generation and
    $p.worker_id==$h.original_worker_id and
    $p.ref==("refs/uzi-held/"+$h.run_id+"/"+($h.generation|tostring)) and
    $p.tip==$h.final_source_sha and $p.coverage_digest==$h.final_coverage_digest' >/dev/null
}

# Earlier FINALs can predate the current outcome and have a different custodian.
# This assertion is read-only and exact; it does not broaden the current wait.
assert_earlier_held_custody_receipt() {
  local run="$1" generation="$2" snapshot
  [[ "$run" =~ ^[0-9a-fA-F-]{36}$ ]] || fail "invalid earlier receipt run: $run"
  [[ "$generation" =~ ^[1-9][0-9]*$ ]] || fail "invalid earlier receipt generation: $generation"
  snapshot="$(db_psql "SELECT json_build_object('run_id',r.id,'status',r.status,'generation',r.claim_generation,
    'owner_id',r.user_id,'repo_id',r.repo_id,
    'holds',COALESCE((SELECT json_agg(json_build_object('id',h.id,'run_id',h.run_id,'user_id',h.user_id,
      'repo_id',h.repo_id,'original_worker_id',h.original_worker_id,'generation',h.generation,
      'inventory_guarded',h.inventory_guarded,'state',h.state,'final_disposition',h.final_disposition,
      'release_evidence',h.release_evidence,'final_capture_id',h.final_capture_id,
      'final_publication_id',h.final_publication_id,'final_source_sha',h.final_source_sha,
      'final_coverage_digest',h.final_coverage_digest,
      'publication',(SELECT json_build_object('id',p.id,'run_id',p.run_id,'user_id',p.user_id,
          'repo_id',p.repo_id,'hold_id',p.hold_id,'generation',p.generation,'worker_id',p.worker_id,
          'ref',p.ref,'tip',p.tip,'coverage_digest',p.coverage_digest)
          FROM run_held_publications p WHERE p.id=h.final_publication_id)))
      FROM recovery_custody_holds h WHERE h.run_id=r.id AND h.user_id=r.user_id
        AND h.generation=$generation AND h.generation>0 AND h.generation<r.claim_generation),'[]'::json))::text
    FROM runs r WHERE r.id='$run' AND r.user_id=(SELECT id FROM users WHERE email='$ADMIN_EMAIL')")"
  printf '%s' "$snapshot" | jq -e --arg run "$run" --argjson gen "$generation" '
    .run_id==$run and
    (.generation|type=="number" and .==floor and .>$gen) and
    (.holds|type=="array" and length==1) and .holds[0].generation==$gen' >/dev/null \
    && printf '%s' "$snapshot" | held_custody_receipt_valid \
    || fail "earlier receipt lacks exact held FINAL proof: $snapshot"
  pass "earlier held custody receipt: run=$run generation=$generation"
}

# A completed status precedes the worker's final custody ACK. Wait only for this
# run's current generation, preserving every older or unrelated source hold.
wait_completed_custody_receipt() {
  local run="$1" timeout="${2:-120}" start=$SECONDS snapshot generation expected=""
  [[ "$run" =~ ^[0-9a-fA-F-]{36}$ ]] || fail "invalid completed receipt run: $run"
  [[ "$timeout" =~ ^[1-9][0-9]*$ ]] || fail "invalid completed receipt timeout: $timeout"
  while :; do
    snapshot="$(db_psql "SELECT json_build_object('run_id',r.id,'status',r.status,'generation',r.claim_generation,
      'owner_id',r.user_id,'worker_id',r.worker_id,'repo_id',r.repo_id,'mr_iid',r.mr_iid,'final_head',r.completion_final_head,
      'branch',CASE WHEN r.kind='issue' THEN 'agent/issue-'||r.issue_iid::text
        WHEN r.kind='mr_rework' THEN r.pipeline_ref WHEN r.kind='self_improve' THEN 'uzi/self-improve/'||r.id::text END,
      'holds',COALESCE((SELECT json_agg(json_build_object('id',h.id,'generation',h.generation,
        'run_id',h.run_id,'user_id',h.user_id,'repo_id',h.repo_id,'original_worker_id',h.original_worker_id,
        'publication',(SELECT json_build_object('id',p.id,'run_id',p.run_id,'user_id',p.user_id,
          'repo_id',p.repo_id,'hold_id',p.hold_id,'generation',p.generation,'worker_id',p.worker_id,
          'ref',p.ref,'tip',p.tip,'coverage_digest',p.coverage_digest)
          FROM run_held_publications p WHERE p.id=h.final_publication_id),
        'inventory_guarded',h.inventory_guarded,'state',h.state,'final_disposition',h.final_disposition,
        'final_capture_id',h.final_capture_id,'final_source_sha',h.final_source_sha,
        'final_coverage_digest',h.final_coverage_digest,'release_evidence',h.release_evidence,
        'final_publication_id',h.final_publication_id,'completion_identity',h.completion_identity,
        'completed_publication_receipt',h.completed_publication_receipt,
        'after_outcome',h.released_at >= r.finished_at,'archive_matches',EXISTS(SELECT 1 FROM recovery_captures c
          WHERE c.id=h.final_capture_id AND c.hold_id=h.id AND c.manifest_bound
            AND c.source_sha=h.final_source_sha AND c.coverage_digest=h.final_coverage_digest)))
        FROM recovery_custody_holds h WHERE h.run_id=r.id AND h.user_id=r.user_id AND h.generation=r.claim_generation),'[]'::json))::text
      FROM runs r WHERE r.id='$run' AND r.user_id=(SELECT id FROM users WHERE email='$ADMIN_EMAIL')")"
    printf '%s' "$snapshot" | jq -e --arg run "$run" '
      .run_id==$run and .status=="completed" and (.generation|type=="number" and .>0 and .==floor)
      and (.holds|type=="array" and length==1) and .holds[0].generation==.generation' >/dev/null \
      || fail "completed receipt missing exact run/generation/hold: $snapshot"
    generation="$(printf '%s' "$snapshot" | jq -r '.generation')"
    [ -z "$expected" ] && expected="$generation"
    [ "$generation" = "$expected" ] || fail "completed receipt generation changed: $snapshot"
    if printf '%s' "$snapshot" | jq -e '.holds[0].state=="released"' >/dev/null; then
      printf '%s' "$snapshot" | jq -e '. as $run | .holds[0] |
        (.inventory_guarded==true and .after_outcome==true and (
          (.final_disposition=="archive" and .release_evidence=="archive" and .archive_matches==true)
          or (.final_disposition=="completed_publication" and .release_evidence=="completed_publication"
            and .final_capture_id==null and .final_source_sha==null and .final_coverage_digest==null
            and .final_publication_id==null and (.completion_identity|type)=="object"
            and (.completed_publication_receipt|type)=="object"
            and (.completed_publication_receipt|del(.observed_branch_head))==.completion_identity
            and .completion_identity.hold_id==.id and .completion_identity.run_id==$run.run_id
            and .completion_identity.owner_id==$run.owner_id and .completion_identity.worker_id==$run.worker_id
            and .completion_identity.generation==$run.generation and .completion_identity.repo_id==$run.repo_id
            and .completion_identity.branch==$run.branch and .completion_identity.mr_iid==$run.mr_iid
            and .completion_identity.final_head==$run.final_head
            and (.completion_identity.final_head|type=="string" and test("^[0-9a-f]{40}$"))
            and (.completed_publication_receipt.observed_branch_head|type=="string" and test("^[0-9a-f]{40}$"))
            and (.completion_identity.connection_id|type=="string" and length>0)
            and (.completion_identity.project_id|type=="number" and .>0 and .==floor)
            and (.completion_identity.forge_type|IN("gitlab","github","forgejo"))
            and (.completion_identity.base_url|type=="string" and startswith("https://")))
          or (.final_disposition=="settled" and (.release_evidence|IN("publication","forge_no_output"))
            and .final_capture_id==null and .final_source_sha==null
            and .final_coverage_digest=="e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")))
        or (.inventory_guarded==false and (.release_evidence|IN("archive","publication")))' >/dev/null \
        || { printf '%s' "$snapshot" | jq -e '.holds[0].after_outcome==true' >/dev/null \
          && printf '%s' "$snapshot" | held_custody_receipt_valid; } \
        || fail "completed receipt lacks final custody proof: $snapshot"
      pass "completed custody receipt: run=$run generation=$generation"
      return
    fi
    printf '%s' "$snapshot" | jq -e '.holds[0] | .state=="open" and .final_disposition==null and .release_evidence==null' >/dev/null \
      || fail "completed receipt has unexpected disposition: $snapshot"
    [ $((SECONDS - start)) -lt "$timeout" ] || fail "completed custody receipt timeout after ${timeout}s: $snapshot"
    sleep 0.5
  done
}

# wait_forge_park_release RUN GENERATION [TIMEOUT] [STATUS]: guarded holds settle after the
# outcome acknowledgement. Require the exact final receipt while the outcome and
# generation are unchanged; legacy claims retain their atomic no_adopted_source assertion.
wait_forge_park_release() {
  local run="$1" generation="$2" timeout="${3:-10}" want="${4:-recovery_wait}" start=$SECONDS snapshot
  [[ "$generation" =~ ^[1-9][0-9]*$ ]] || fail "forge park invalid generation: $generation"
  case "$want" in recovery_wait|cancelled) ;; *) fail "forge park invalid expected status: $want";; esac
  while :; do
    snapshot="$(db_psql "SELECT COALESCE(json_agg(json_build_object('state',h.state,'inventory_guarded',h.inventory_guarded,
      'generation',h.generation,'final_disposition',h.final_disposition,'release_evidence',h.release_evidence,
      'after_outcome',h.released_at >= CASE WHEN r.status='cancelled' THEN r.finished_at ELSE r.status_since END,
      'run_status',r.status,'claim_generation',r.claim_generation)), '[]'::json)::text
      FROM recovery_custody_holds h JOIN runs r ON r.id=h.run_id
      WHERE h.run_id='$run' AND h.generation=$generation")"
    printf '%s' "$snapshot" | jq -e 'type=="array" and length==1' >/dev/null \
      || fail "forge park expected exactly one hold (missing receipt or duplicate): $snapshot"
    snapshot="$(printf '%s' "$snapshot" | jq -c '.[0]')"
    printf '%s' "$snapshot" | jq -e --argjson gen "$generation" --arg want "$want" \
      '.generation==$gen and .claim_generation==$gen and .run_status==$want' >/dev/null \
      || fail "forge park changed run/generation or lost hold: $snapshot"
    if printf '%s' "$snapshot" | jq -e '.inventory_guarded==false' >/dev/null; then
      printf '%s' "$snapshot" | jq -e '.state=="released" and .release_evidence=="no_adopted_source"' >/dev/null \
        || fail "legacy forge park did not atomically release its hold: $snapshot"
      return 0
    fi
    if printf '%s' "$snapshot" | jq -e '.state=="released"' >/dev/null; then
      printf '%s' "$snapshot" | jq -e '.final_disposition=="settled" and .release_evidence=="forge_no_output" and .after_outcome==true' >/dev/null \
        || fail "guarded forge park has wrong release evidence: $snapshot"
      return 0
    fi
    printf '%s' "$snapshot" | jq -e '.state=="open" and .final_disposition==null and .release_evidence==null' >/dev/null \
      || fail "guarded forge park has unexpected disposition: $snapshot"
    [ $((SECONDS - start)) -lt "$timeout" ] || fail "guarded forge park release timeout after ${timeout}s: $snapshot"
    sleep 2
  done
}

# Exact pre-clone claim/custody posture; one snapshot avoids mixing generations.
forge_park_posture() {
  db_psql "SELECT json_build_object('worker_id',r.worker_id,'session_id',r.session_id,
    'generation',r.claim_generation,'claim_released_at',r.claim_released_at,
    'status',r.status,'cause',r.recovery_wait_cause,'retry',r.recovery_retry_not_before,
    'count',r.forge_park_count,'fail_origin',r.fail_origin,'finished_at',r.finished_at,
    'holds',COALESCE((SELECT json_agg(json_build_object('id',h.id,'state',h.state,
      'guarded',h.inventory_guarded,'disposition',h.final_disposition,'evidence',h.release_evidence,
      'after_ack',h.released_at >= r.status_since))
      FROM recovery_custody_holds h WHERE h.run_id=r.id AND h.generation=r.claim_generation), '[]'::json))
    FROM runs r WHERE r.id='$1'"
}

# Assert the exhausted allowance holds the SAME claim. An exact guarded empty
# final receipt after ACK may settle it; a legacy hold must remain open.
assert_forge_owner_hold() {
  local before="$1" after="$2"
  printf '%s' "$after" | jq -e --argjson before "$before" '
    .status=="recovery_wait" and .cause=="forge_unreachable" and .retry==null
    and .count==2 and .fail_origin==null and .finished_at==null
    and .worker_id!=null and .worker_id==$before.worker_id
    and .session_id==$before.session_id and .generation==$before.generation
    and .claim_released_at==null and $before.claim_released_at==null
    and $before.status=="running" and $before.count==2
    and (.holds|length)==1 and ($before.holds|length)==1
    and .holds[0].id==$before.holds[0].id
    and .holds[0].guarded==$before.holds[0].guarded
    and $before.holds[0].state=="open"
    and (.holds[0] | (.state=="open" and .disposition==null and .evidence==null)
      or (.guarded==true and .state=="released" and .disposition=="settled"
        and .evidence=="forge_no_output" and .after_ack==true))' >/dev/null \
    || fail "forge owner hold changed claim/custody or terminalized: $after"
}

# Poll through the existing wait_eq seam; no promise that cooldown/custody admits
# a queued attempt. Call only after checking the fixture's admission headroom.
forge_attempt_ready() {
  local view
  view="$(forge_park_posture "$1")"
  printf '%s' "$view" | jq -e '.status=="failed" or .status=="cancelled"' >/dev/null \
    && fail "forge attempt unexpectedly terminal: $view"
  printf '%s' "$view" | jq -r --argjson previous "${2:-2}" \
    '.status=="running" and .count==2 and .generation==($previous+1)'
}
forge_owner_hold_ready() {
  local view
  view="$(forge_park_posture "$1")"
  printf '%s' "$view" | jq -e '.status=="failed" or .status=="cancelled"' >/dev/null \
    && fail "forge hold unexpectedly terminal: $view"
  printf '%s' "$view" | jq -r '.status=="recovery_wait" and .cause=="forge_unreachable" and .retry==null'
}

# Publication-phase forge park (issue #1324), read through the public run DTO. A timed park
# stamps a retry; the owner hold clears it and names publication_retry_exhausted. Poll these
# through wait_eq (they print true/false). A terminal run prints a FAIL line that wait_eq
# reports at its timeout (fail only exits wait_eq's subshell, so it does not abort early).
publication_park_ready() {
  local view
  view="$(apiget "/api/runs/$1")"
  printf '%s' "$view" | jq -e '.run.status=="failed" or .run.status=="cancelled"' >/dev/null \
    && fail "publication park unexpectedly terminal: $view"
  printf '%s' "$view" | jq -r '.run.status=="recovery_wait" and .run.recovery_wait_cause=="forge_unreachable"
    and .run.recovery_wait_phase=="publication" and .run.recovery_retry_not_before!=null
    and (.run.publication_hold_reason // null)==null'
}
publication_hold_ready() {
  local view
  view="$(apiget "/api/runs/$1")"
  printf '%s' "$view" | jq -e '.run.status=="failed" or .run.status=="cancelled"' >/dev/null \
    && fail "publication hold unexpectedly terminal: $view"
  printf '%s' "$view" | jq -r '.run.status=="recovery_wait" and .run.recovery_wait_phase=="publication"
    and .run.recovery_retry_not_before==null and .run.publication_hold_reason=="publication_retry_exhausted"'
}

# run_executor_runs RUN — how many times the stub executor ran for the run: it emits exactly one
# "stub work committed locally" message per execution, and a publication-only flight never runs
# the executor, so this count must not move across a publication park or resume.
run_executor_runs() {
  apiget "/api/runs/$1/messages" \
    | jq '[.messages[] | select(.kind=="text" and ((.payload.text // "") == "stub work committed locally"))] | length'
}

# fake_fault_create_mr STATUS COUNT — make the fake forge answer the next COUNT merge/pull-request
# CREATE calls (GitLab, Forgejo and GitHub routes) with STATUS. fake_clear_create_mr_fault drops it.
fake_fault_create_mr() {
  fake_post /_e2e/faults "$(jq -nc --argjson s "$1" --argjson c "$2" '{surface:"create-mr",status:$s,count:$c}')" >/dev/null
}
fake_clear_create_mr_fault() { fake_post /_e2e/faults '{"surface":"create-mr","count":0}' >/dev/null; }

# wait_status RUN WANT [TIMEOUT] — poll a run until it reaches WANT; abort early
# if it lands in an unexpected terminal state.
wait_status() {
  local run="$1" want="$2" timeout="${3:-90}" s
  local start=$SECONDS deadline=$((SECONDS + timeout))
  while [ $SECONDS -lt $deadline ]; do
    s="$(apiget "/api/runs/$run" | jq -r '.run.status')"
    if [ "$s" = "$want" ]; then record_margin "run status -> $want" "$((SECONDS - start))" "$timeout"; return 0; fi
    case "$s" in
      failed|cancelled)
        [ "$s" = "$want" ] && return 0
        local reason
        reason="$(apiget "/api/runs/$run" | jq -r '.run.failure_reason // empty')"
        fail "run $run entered '$s' (${reason:-no reason}) while waiting for '$want'";;
    esac
    sleep 0.3
  done
  fail "timeout: run $run never reached '$want' (last: ${s:-none})"
}

# wait_initial_import REPO_ID [TIMEOUT_S] — wait for the repo's first issue import to finish. Enabling a repo
# through the API returns once the enable commits; the poller then runs the first FullSync (board
# initial_import: waiting -> running -> succeeded). A full sync evicts issues absent from its forge listing,
# so an issue created through the API while it is still in flight can be deleted again. A `failed` import is
# retried by the poller, so it is not terminal here: keep polling and name the last state on timeout. Needs
# the session (JAR) of the repo's owner. Returns 1 with a message on stderr on timeout; callers `|| fail`.
wait_initial_import() {
  local id="$1" timeout="${2:-60}" s=none
  local start=$SECONDS deadline=$((SECONDS + timeout))
  while [ $SECONDS -lt $deadline ]; do
    s="$(apiget "/api/repos/$id/board" | jq -r '.board.initial_import.state // "none"' 2>/dev/null)" || s=unreadable
    if [ "$s" = succeeded ]; then record_margin "repo $id initial import succeeded" "$((SECONDS - start))" "$timeout"; return 0; fi
    sleep 1
  done
  echo "timeout: repo $id first issue import did not succeed within ${timeout}s (last state: $s)" >&2
  return 1
}

# run_claimed_at RUN — the run's claimed_at (empty while unclaimed). Capture it BEFORE a
# disruption and hand it to wait_regated.
run_claimed_at() { apiget "/api/runs/$1" | jq -r '.run.claimed_at // empty'; }

# settle_runs_terminal TIMEOUT RUN... — best-effort wait for each run a phase cancelled to
# become terminal (completed/failed/cancelled) before the phase exits. A cancel to a run with a
# live worker is only ENQUEUED; the worker applies it at its next poll, so a phase that exits
# right after its cleanup cancels hands the driver's end-of-phase boundary a still-live run, which
# it cancels again and (if it does not settle in time) FAILs the phase.
# Never fails a phase: it returns 0 whatever happens, and empty ids are skipped. Each status
# read is a single curl capped at 5s (run_status_quick, no retry), so a hung api cannot stretch
# the wait much past TIMEOUT.
run_status_quick() { curl -fsS --max-time 5 -b "$JAR" "$BASE/api/runs/$1" 2>/dev/null | jq -r '.run.status // empty' 2>/dev/null; }
settle_runs_terminal() {
  local timeout="$1" deadline r s; shift
  deadline=$((SECONDS + timeout))
  for r in "$@"; do
    [ -n "$r" ] || continue
    while [ "$SECONDS" -lt "$deadline" ]; do
      s="$(run_status_quick "$r")" || s=""
      case "$s" in completed|failed|cancelled) break ;; esac
      sleep 0.5
    done
  done
  return 0
}

dump_fixture_settlement() {
  # The storage collector lands separately; settlement remains usable without it.
  if declare -F storage_diagnostic_snapshot >/dev/null; then
    storage_diagnostic_snapshot fixture-settlement
  fi
  local dir="$RUNROOT/artifacts/fixture-settlement"
  mkdir -p "$dir"
  "${COMPOSE[@]}" exec -T -u 0 agent timeout 15 node --input-type=module - /data \
    < "$ROOT/e2e/settlement-diagnostic.mjs" > "$dir/recovery.jsonl" 2> "$dir/read-errors.txt" \
    || echo 'fixture settlement: worker diagnostic unavailable' >&2
  # Keep the full already-redacted worker log as evidence of actual redrive cadence.
  "${COMPOSE[@]}" logs --no-color agent > "$dir/agent-redrive.log" 2>/dev/null || true
  db_psql "SELECT json_build_object('worker_id',w.id,'last_heartbeat_at',w.last_heartbeat_at,'max_concurrent_runs',w.max_concurrent_runs,'pending_overflow_until',w.pending_overflow_until,'active',COALESCE((SELECT json_agg(json_build_object('run_id',a.run_id,'generation',a.claim_generation,'phase',a.phase,'terminal_pending',a.terminal_pending,'reported_at',a.reported_at)) FROM worker_active_runs a WHERE a.worker_id=w.id),'[]'::json)) FROM workers w" \
    > "$dir/workers.jsonl" || echo 'fixture settlement: worker snapshot unavailable' >&2
  cat "$dir/recovery.jsonl"
}
wait_worker_heartbeat_after() {
  local worker="$1" restored_at="$2" timeout="${3:-30}" ready deadline=$((SECONDS + ${3:-30}))
  while :; do
    ready="$(db_psql "SELECT COALESCE(last_heartbeat_at > '$restored_at'::timestamptz AND last_heartbeat_at > clock_timestamp() - interval '15 seconds',false) FROM workers WHERE id='$worker'")" || ready=""
    [ "$ready" = t ] && return 0
    if [ "$SECONDS" -ge "$deadline" ]; then
      dump_fixture_settlement || true
      fail "worker $worker has no fresh heartbeat after API restore ($restored_at) within ${timeout}s"
    fi
    sleep 0.5
  done
}
# wait_runs_terminal_off_worker TIMEOUT RUN...: cancellation is enqueued, not
# acknowledged. Before starting the next case or recreating its worker, require
# terminal outcomes AND absence from the worker snapshot for these exact fixtures.
# Never changes custody. One shared deadline bounds the whole batch.
wait_runs_terminal_off_worker() {
  local timeout="$1" run status active start=$SECONDS deadline pending settled; shift
  [[ "$timeout" =~ ^[1-9][0-9]*$ ]] || fail "invalid fixture settlement timeout: $timeout"
  [ "$#" -gt 0 ] || fail "fixture settlement requires run ids"
  deadline=$((SECONDS + timeout))
  while :; do
    pending=(); settled=()
    for run in "$@"; do
      status="$(run_status_quick "$run")" || status=""
      active="$(db_psql "SELECT count(*) FROM worker_active_runs WHERE run_id = '$run'")" || active=""
      case "$status:$active" in
        cancelled:0|failed:0|completed:0) settled+=("run=$run status=$status") ;;
        *) pending+=("run=$run status=${status:-unknown} worker_active_runs=${active:-unknown}") ;;
      esac
    done
    if [ "${#pending[@]}" -eq 0 ]; then
      record_margin "fixtures terminal and off worker" "$((SECONDS - start))" "$timeout"
      for run in "${settled[@]}"; do pass "fixture settled off worker: $run"; done
      return 0
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      dump_fixture_settlement || true
      fail "fixture settlement timeout after ${timeout}s: ${pending[*]}"
    fi
    sleep 0.3
  done
}

# wait_regated RUN PREV_CLAIMED_AT [TIMEOUT] — after a restart/kill of a run parked at the
# plan gate, wait until a NEW claim has re-shown the gate: status awaiting_approval AND
# claimed_at set and different from PREV_CLAIMED_AT. `wait_status RUN awaiting_approval`
# alone passes at once on the pre-disruption row (the orphan is only requeued when the
# worker re-registers), so a verdict posted after it replays into the new claim. A stub or
# Codex claim re-gates a plan no human has seen and discards a replayed approve as stale
# (issue #1604, runner.ts resumesAtGate), leaving the run parked until timeout or another
# verdict (issue #1739).
wait_regated() {
  local run="$1" prev="$2" timeout="${3:-90}" s c
  local start=$SECONDS deadline=$((SECONDS + timeout))
  while [ $SECONDS -lt $deadline ]; do
    read -r s c < <(apiget "/api/runs/$run" | jq -r '[.run.status, (.run.claimed_at // "-")] | @tsv')
    if [ "$s" = awaiting_approval ] && [ "$c" != - ] && [ "$c" != "$prev" ]; then
      record_margin "run re-gated by a new claim" "$((SECONDS - start))" "$timeout"; return 0
    fi
    case "$s" in
      failed|cancelled) fail "run $run entered '$s' while waiting for a new claim to re-gate it";;
    esac
    sleep 0.3
  done
  fail "timeout: run $run was never re-gated by a new claim (last: status=${s:-none} claimed_at=${c:-none}, before=$prev)"
}

# --- forge-fake /_e2e helpers --------------------------------------------------
# The overlay publishes forge-fake's 443 on a per-run loopback port so the
# harness reaches the /_e2e mutators/introspection with plain curl (no
# `compose exec node -e` round-trip per call — wait_notes polls one of these
# every 300ms). -k because the self-signed cert names forge-fake.e2e, not
# 127.0.0.1; TLS fidelity toward uzi is exercised by the api/worker paths, the
# harness's own probes assert application state only.

# fake_post PATH JSON — POST to a forge-fake /_e2e mutator, echoing the response
# body. Used to stage PRD/autopilot-labelled issues and label events the way a
# human filing/labelling an issue would, which uzi's own CreateIssue
# (PRD-label-only) cannot.
fake_post() { curl -fsSk -X POST "$FAKE_BASE$1" -H 'Content-Type: application/json' -d "$2"; }

# flip_mr IID STATE — the harness stand-in for a reviewer closing/reopening/
# merging an MR (PRD #24). Takes a STATE because the MR-close watcher acts in BOTH
# directions and this file calls it both ways (closed and reopened, in the #24 phase).
# Its issue counterpart is `close_issue` and takes no state — see there for why the
# asymmetry tracks a real product difference rather than an oversight.
flip_mr() { fake_post "/_e2e/mrs/$1/state" "$(jq -nc --arg s "$2" '{state:$s}')" >/dev/null; }

# close_issue IID — the harness stand-in for a human closing an issue on the forge
# (PRD #98 M6). Deliberately NOT a two-argument `flip_issue IID STATE` mirroring
# flip_mr, even though the route accepts "opened": the product consumes the
# open→closed EDGE ONLY, and a reopen is explicitly not acted on
# (judge_issue_close.sql: close_synced_at stays stamped, so a flapping issue cannot
# ping-pong a user's backlog). A helper spelled `flip_issue` would advertise a
# round trip the product does not make, and the next reader would write a reopen
# assertion against a guarantee that does not exist.
#
# THE HARNESS DEMONSTRATES THAT BETTER THAN THE ARGUMENT DOES: `flip_mr` is genuinely
# called BOTH ways in the #24 phase (closed, then reopened), because the MR-close
# watcher acts in both directions. Nothing in the product acts on an issue reopen, and
# TestFiledIssueCloseReopenDoesNotReopenLiveDB already pins that NON-behaviour at the
# live-DB layer. So the asymmetry between these two helpers is the product's, not a
# gap in this one.
close_issue() { fake_post "/_e2e/issues/$1/state" '{"state":"closed"}' >/dev/null; }

# fake_state — the fake's recorded state (issues, MRs, notes, label events). Read-only
# GET, wrapped in retry_read (like apiget) so a transient blip on a point-in-time read
# does not abort the run; the /_e2e mutators (fake_post) stay unwrapped (writes).
fake_state() { retry_read curl -fsSk "$FAKE_BASE/_e2e/state"; }

# fake_write_lines — from forge-fake log text on stdin, print the lines that record a forge
# WRITE: the GitLab-dialect handled-write log lines (issue labels/state/note/create, MR create/
# update/state/discussion note, the label-catalog create, the /_e2e mutators, pipeline set), the
# fj/gh issue labels/note/create twins (not their PR, description or actions lines: the only
# consumer, phase 78, is gitlab-lane) and any unserved NON-GET request (HEAD and OPTIONS included, so a
# HEAD probe of forge-fake inside phase 78's window would fail it) (`unhandled <method>
# <path>`, `unhandled /api/v3 <method> <path>`). `unhandled GET` lines (including the window
# markers of the eval zero-forge-writes phase) are reads and never print. Prints nothing and
# exits 0 when there is no write line, so the caller tests for non-empty output.
fake_write_lines() {
  awk '
    /\[forge-fake\] (fj |gh )?(issue [0-9]+ labels ->|issue [0-9]+ state ->|note on issue|issue created)/ { print; next }
    /\[forge-fake\] (MR updated|MR created|MR [0-9]+ state ->|MR discussion note)/ { print; next }
    /\[forge-fake\] (_e2e issue created|_e2e comment on issue|_e2e label event|pipeline set|label created)/ { print; next }
    /\[forge-fake\] unhandled (\/api\/v3 )?[A-Z]+( |$)/ && !/\[forge-fake\] unhandled (\/api\/v3 )?GET( |$)/ { print }
  '
}

# fake_has_label IID LABEL — "yes" if the fake forge currently shows LABEL on issue
# IID, else "no". Use with wait_eq to POLL rather than read once: a label toggle is
# forge-first and the fake forge applies it synchronously, but under heavy concurrent-
# e2e host contention the /_e2e/state read can momentarily race the write, so a one-shot
# check flakes. Polling matches how every other forge-state assertion here waits.
fake_has_label() {
  fake_state | jq -r --argjson iid "$1" --arg lbl "$2" \
    'if any(.issues[]?; .iid==$iid and ((.labels // []) | index($lbl))) then "yes" else "no" end'
}

# note_count IID / notes_text IID — issue-comment introspection.
note_count() { fake_state | jq --argjson iid "$1" '[.notes[]? | select(.issue_iid==$iid)] | length'; }
notes_text() { fake_state | jq -r --argjson iid "$1" '.notes[]? | select(.issue_iid==$iid) | .body'; }

# add_label_event IID ACTION USERNAME — append an add/remove of the `autopilot`
# label by USERNAME (a fresh, larger event id each time).
add_label_event() {
  fake_post "/_e2e/issues/$1/label-events" \
    "$(jq -nc --arg ac "$2" --arg u "$3" '{action:$ac,label:"autopilot",username:$u}')" >/dev/null
}

# create_autopilot_issue TITLE DESC ADDER AUTHOR — stage a PRD+autopilot issue on
# the fake authored by AUTHOR, then record the initial autopilot-label add by
# ADDER. Echoes the new issue iid.
create_autopilot_issue() {
  local iid
  # PRD #764 D7: autopilot candidacy requires BOTH the autopilot label AND the uzi
  # run-eligibility label (the query repointed from the PRD label to uzi_label).
  iid="$(fake_post /_e2e/issues \
    "$(jq -nc --arg t "$1" --arg d "$2" --arg a "$4" '{title:$t,description:$d,labels:["uzi","autopilot"],author:$a}')" \
    | jq -r '.iid')"
  [ -n "$iid" ] && [ "$iid" != null ] || fail "could not stage autopilot issue on the fake"
  add_label_event "$iid" add "$3"
  printf '%s' "$iid"
}

# wait_run_for_issue IID [TIMEOUT] — poll until an autopilot run exists for IID
# (the poller creates it unattended); echoes the run id.
wait_run_for_issue() {
  local iid="$1" timeout="${2:-40}" rid
  local start=$SECONDS deadline=$((SECONDS + timeout))
  while [ $SECONDS -lt $deadline ]; do
    rid="$(apiget "/api/runs?issue_iid=$iid" | jq -r '.runs[0].id // empty')"
    if [ -n "$rid" ]; then
      # record_margin writes only to MARGINS_FILE — it must not touch the stdout this
      # helper uses to hand the run id back to the caller.
      record_margin "autopilot run for issue #$iid" "$((SECONDS - start))" "$timeout"
      printf '%s' "$rid"; return 0
    fi
    sleep 0.3
  done
  fail "timeout: no autopilot run appeared for issue #$iid"
}

# assert_no_run_for_issue IID [SETTLE] — let a few detector ticks pass, then prove
# the issue only drew a comment, never a run.
assert_no_run_for_issue() {
  sleep "${2:-6}"
  local rid; rid="$(apiget "/api/runs?issue_iid=$1" | jq -r '.runs[0].id // empty')"
  [ -z "$rid" ] || fail "issue #$1 unexpectedly spawned run $rid (autopilot should have only commented)"
}

# wait_autopilot_done RUN WANT [TIMEOUT] — like wait_status, but treats
# awaiting_approval as a hard failure: an autopilot run that parks at the plan
# gate means auto-approve is broken (the run would hang there forever).
wait_autopilot_done() {
  local run="$1" want="$2" timeout="${3:-120}" s
  local start=$SECONDS deadline=$((SECONDS + timeout))
  while [ $SECONDS -lt $deadline ]; do
    s="$(apiget "/api/runs/$run" | jq -r '.run.status')"
    if [ "$s" = "$want" ]; then record_margin "autopilot run status -> $want" "$((SECONDS - start))" "$timeout"; return 0; fi
    [ "$s" = awaiting_approval ] && fail "autopilot run $run parked at awaiting_approval — auto-approve did not fire"
    case "$s" in
      failed|cancelled) [ "$s" = "$want" ] || fail "autopilot run $run entered '$s' while waiting for '$want'";;
    esac
    sleep 0.3
  done
  fail "timeout: autopilot run $run never reached '$want' (last: ${s:-none})"
}

# wait_notes IID WANT [TIMEOUT] — poll until IID has exactly WANT comments; fail
# fast if it ever exceeds WANT (the exactly-once guarantee is the whole point).
wait_notes() {
  local iid="$1" want="$2" timeout="${3:-40}" n
  local start=$SECONDS deadline=$((SECONDS + timeout))
  while [ $SECONDS -lt $deadline ]; do
    n="$(note_count "$iid")"
    if [ "$n" = "$want" ]; then record_margin "issue #$iid notes -> $want" "$((SECONDS - start))" "$timeout"; return 0; fi
    { [ -n "$n" ] && [ "$n" -gt "$want" ] 2>/dev/null; } && fail "issue #$iid has $n comments, expected $want (over-commented)"
    sleep 0.3
  done
  fail "timeout: issue #$iid never reached $want comment(s) (last: ${n:-none})"
}

# =============================================================================
say "provisioning scratch dir $RUNROOT (project $PROJECT, web $BASE, executor $EXECUTOR)"
mkdir -p "$RUNROOT/certs" "$RUNROOT/agent-gitconfig" "$RUNROOT/fakeremote" "$RUNROOT/forge-fake-state"
chmod a+rwX "$RUNROOT/forge-fake-state"  # forge-fake persists its recorded state here (survives the restart)
# Clear any red-run evidence from a REUSED E2E_RUN_DIR (a prior red run keeps the rundir,
# PRD #966 M3): a stale .keep-rundir sentinel or artifacts/ would make this run's cleanup
# wrongly report "red run — rundir kept" and skip teardown even when it passes green.
rm -f "$RUNROOT/.keep-rundir"; rm -rf "$RUNROOT/artifacts"
# Arm the wait_* margin recorder now that the scratch dir exists (PRD #97 M9). Waits
# before this point (there are none that matter) simply go unrecorded.
MARGINS_FILE="$RUNROOT/wait-margins.tsv"
: > "$MARGINS_FILE"

# Shared scratch path for the run_printed_instructions helper (below), used by the
# printed-instructions-menu (37) and review-row-cap (39) phases. Defined here as a
# top-level global so it reaches EVERY such phase across PRD #966's per-phase subshells;
# a phase-local assignment (37 used to set it) dies with that subshell and leaves 39's
# call reading an unbound var under `set -u`.
PRINTED_OUT="$RUNROOT/.printed-instruction.out"

# Self-signed cert for forge-fake.e2e (trusted by api/worker/git in the overlay).
cat > "$RUNROOT/certs/openssl.cnf" <<'EOF'
[req]
distinguished_name = dn
x509_extensions = v3
prompt = no
[dn]
CN = forge-fake.e2e
[v3]
basicConstraints = critical,CA:TRUE
subjectAltName = DNS:forge-fake.e2e
EOF
openssl req -x509 -newkey rsa:2048 -nodes -days 2 \
  -keyout "$RUNROOT/certs/key.pem" -out "$RUNROOT/certs/cert.pem" \
  -config "$RUNROOT/certs/openssl.cnf" >/dev/null 2>&1
chmod 0644 "$RUNROOT/certs/"*.pem

# Stub `devbox` for the PRD #18 tool-provisioning scenario: the isolated stack has
# no substituter egress, so a real `devbox install` is neither possible nor wanted.
# This fake satisfies the worker's provision path — `install` is a no-op; `shellenv`
# prints one allowlisted PATH line in real devbox's `export K="v";` form that
# filterShellenv keeps — so the provisioning wiring
# is exercised end to end, fast, with no network. Bind-mounted over the baked-in
# binary by the overlay; only invoked when a run has tier-1 packages.
cat > "$RUNROOT/fake-devbox" <<'EOF'
#!/bin/sh
case "$1" in
  install)  exit 0 ;;
  shellenv) printf 'export PATH="/nix/e2e-tools/bin:${PATH}";\n'; exit 0 ;;
  *)        exit 0 ;;
esac
EOF
chmod 0755 "$RUNROOT/fake-devbox"

# Local bare repos standing in for GitLab's git server, each seeded with a main
# commit. repo2 exists only for the PRD #42 M5 bounded-concurrency scenario: two
# runs on two DIFFERENT repos must clone into independent bare-caches so the
# per-repo GitCache lock (agent/src/git.ts) never serializes them. It stays
# dormant until phase45 enables it. The four restore* projects are reserved for one
# independent-restore fixture each; they start disabled and return to disabled on phase exit.
# Their retained local predecessors are deliberately left intact in those dedicated bares.
# The seed working copy is host-side and deleted right after its push: it must not read
# host git config, where a global core.fsmonitor=true leaves a detached daemon behind.
seed_git() { GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null git "$@"; }
E2E_REPOSITORIES=(repo repo2 restore45a restore45b restore52a restore52b)
for r in "${E2E_REPOSITORIES[@]}"; do
  # --shared=0777 is LOAD-BEARING, not tidiness: this one bind-mounted bare is written
  # by MORE THAN ONE uid (forge-fake's receive-pack as root over smart-HTTP, the worker
  # as its own in-image uid over the local-path insteadOf push — the same multi-uid fact
  # the teardown-rm comment above records). Without it, whichever uid first creates an
  # objects/xx/ dir owns it 0755, and a later push by the OTHER uid whose object sha lands
  # in that same dir fails: "unable to write file ./objects/xx/...: Permission denied ->
  # unable to migrate objects to permanent storage", failing the push and the run. It is
  # sha-prefix-dependent, so it flakes (green until a collision hits). sharedRepository
  # makes every receive-pack create objects/ and refs/ dirs 0777, so any uid can add into
  # a dir another uid created (object files stay 0444, but they are immutable and never
  # rewritten, only added). Set at init so it governs the seed push and every push after.
  #
  # NOTE: git records `--shared=0777` in core.sharedRepository as `0666` (it strips the
  # execute bits, which it re-adds for directories on its own); an omitted `--shared`
  # leaves the key unset. 00-preflight.sh asserts the key is set to a world-shared value,
  # not the literal 0777 — see that phase.
  #
  # E2E_FAULT_PREFLIGHT (PRD #966 M3) is the positive control for 00-preflight's first
  # assertion: when set, the bares are inited WITHOUT sharedRepository, so the key is
  # absent and preflight FAILs naming core.sharedRepository. The later
  # `chmod -R a+rwX "$RUNROOT/fakeremote"` changes only filesystem bits, NOT this tracked
  # config value, so the fault genuinely removes the fact preflight checks.
  shared=--shared=0777
  [ -n "${E2E_FAULT_PREFLIGHT:-}" ] && shared=
  # shellcheck disable=SC2086  # ${shared:+"$shared"} drops the flag entirely when empty
  git init --bare -q ${shared:+"$shared"} "$RUNROOT/fakeremote/$r.git"
  git -C "$RUNROOT/fakeremote/$r.git" symbolic-ref HEAD refs/heads/main
  # Allow pushes over git smart-HTTP (the E2E_GIT_SMART_HTTP variant); a no-op for
  # the default local-path remote.
  git -C "$RUNROOT/fakeremote/$r.git" config http.receivepack true
  seedwc="$RUNROOT/.seedwc-$r"
  seed_git -C "$RUNROOT" clone -q "$RUNROOT/fakeremote/$r.git" ".seedwc-$r"
  seed_git -C "$seedwc" checkout -q -b main
  printf '# %s\n\nSeeded by the uzi E2E harness.\n' "$r" > "$seedwc/README.md"
  if [ "$r" = repo ] || [ "$r" = restore45a ] || [ "$r" = restore52a ] || [ "$r" = restore52b ]; then
    # A repo-borne skill for the PRD #16 M6 opt-in path. Carries a capability key
    # (allowed-tools) that MUST be stripped when the flag is on; the worker loads only
    # name+description. It stays invisible unless the repo owner enables repo skills.
    mkdir -p "$seedwc/.claude/skills/e2e-repo-skill"
    printf -- '---\nname: e2e-repo-skill\ndescription: A repo-borne skill for the M6 opt-in E2E.\nallowed-tools: Bash, Write\n---\n\n# E2E repo skill\n\nProves the repo-skill opt-in path end to end.\n' \
      > "$seedwc/.claude/skills/e2e-repo-skill/SKILL.md"
    # A repo-borne agent roster for the PRD #37 detect→choose→apply path. The worker
    # parses these after clone (settingSources stays []) and reports them on the run;
    # the gate then defaults to the repo source. Two files so the harness can approve
    # with the repo source while EXCLUDING one — proving choose+apply end to end.
    mkdir -p "$seedwc/.claude/agents"
    printf -- '---\nname: repo-coder\ndescription: Repo-defined coder for the M6 E2E.\ntools: Read, Edit, Bash\n---\n\nYou implement changes for this repo.\n' \
      > "$seedwc/.claude/agents/repo-coder.md"
    printf -- '---\nname: repo-reviewer\ndescription: Repo-defined reviewer for the M6 E2E.\ntools: Read, Grep\n---\n\nYou review changes for this repo.\n' \
      > "$seedwc/.claude/agents/repo-reviewer.md"
    seed_git -C "$seedwc" add README.md .claude
  else
    seed_git -C "$seedwc" add README.md
  fi
  seed_git -C "$seedwc" -c user.name=seed -c user.email=seed@uzi.e2e -c commit.gpgsign=false commit -q -m "seed: initial commit ($r)"
  seed_git -C "$seedwc" push -q origin main
  rm -rf "$seedwc"
done

# PRD #97 M1 — protected-branch backstop on the fake remote (Decision 2 / Risk 3).
# The top directive is "main is never touched"; the fake bare would otherwise ACCEPT a
# push to main (http.receivepack true, no ref filter), so the "main-push refused"
# assertion would be vacuous. Install a pre-receive hook that refuses refs/heads/main.
#
# It is LOAD-BEARING and must fire under BOTH e2e git transports. Because the bare is
# ONE shared host dir (mounted /fakeremote in the agent, /gitroot in forge-fake),
# receive-pack reads THIS hook whether it runs in the agent image (local-path insteadOf
# push) or in forge-fake (smart-HTTP). Verified: a pushing client's own core.hooksPath
# override (as the worker's gitEnv sets) does NOT suppress a server-side pre-receive, so
# the hook fires for worker pushes too — and since it rejects ONLY main, every legitimate
# agent-branch push still lands. Installed AFTER the seed `main` push above (else it would
# refuse the seed). POSIX sh + no external tools, so it is portable across the Alpine
# (agent) and Debian (forge-fake) images.
for r in "${E2E_REPOSITORIES[@]}"; do
  cat > "$RUNROOT/fakeremote/$r.git/hooks/pre-receive" <<'EOF'
#!/bin/sh
# uzi e2e: refuse any update to the protected branch main (see run-e2e.sh PRD #97 M1).
status=0
while read -r _old _new ref; do
  case "$ref" in
    refs/heads/main)
      echo "pre-receive: refusing push to protected branch main (uzi never touches main)" >&2
      status=1
      ;;
  esac
done
exit $status
EOF
  chmod 0755 "$RUNROOT/fakeremote/$r.git/hooks/pre-receive"
done

chmod -R a+rwX "$RUNROOT/fakeremote"

if [ -n "${E2E_GIT_SMART_HTTP:-}" ]; then
  # Fidelity variant: leave the clone/push URL pointing at forge-fake's git
  # smart-HTTP endpoint (no insteadOf), so the worker's git-over-HTTPS Basic auth
  # is genuinely exercised (forge-fake 401s without a valid Authorization: Basic).
  # safe.directory=* is carried even here: this file is the worker's GIT_CONFIG_GLOBAL,
  # a config FILE, which is what an ownership check in a spawned receive-pack actually
  # reads — gitEnv()'s inline command-scope pin gets stripped before that child.
  # See the default-branch note below for why the file (not the pin) is load-bearing.
  cat > "$RUNROOT/agent-gitconfig/gitconfig" <<'EOF'
[safe]
	directory = *
EOF
  GIT_MODE="smart-HTTP (Basic auth exercised)"
else
  # Default: rewrite the https clone/push URL to the local bare remote (fast,
  # hermetic; does NOT exercise git-over-HTTPS auth — see README).
  #
  # safe.directory=* is REQUIRED here, not optional: the worker pushes to the local
  # bare /fakeremote/repo.git, whose bind-mounted host dir has an owner uid that
  # differs from the in-container uid on a CI runner (they happen to match on a dev
  # laptop, which is why this passed locally for a long time). git then trips
  # `detected dubious ownership` on the bare and refuses the push. gitEnv() DOES pin
  # safe.directory=* — but only at COMMAND scope (GIT_CONFIG_COUNT/KEY/VALUE), and git
  # STRIPS those vars from the environment when it spawns the local `receive-pack`, so
  # the pin never reaches the ownership check, which runs in that child (verified on
  # git 2.55: the child sees GIT_CONFIG_COUNT unset and no safe.directory; a global
  # config FILE, by contrast, receive-pack reads on its own). So the trust MUST live in
  # this file, which is the worker's GIT_CONFIG_GLOBAL. This mirrors exactly what the
  # `neutral` config below already does for the harness's own git probes.
  cat > "$RUNROOT/agent-gitconfig/gitconfig" <<'EOF'
[safe]
	directory = *
EOF
  for r in "${E2E_REPOSITORIES[@]}"; do
    printf '[url "/fakeremote/%s.git"]\n\tinsteadOf = https://forge-fake.e2e/group/%s.git\n' "$r" "$r" >> "$RUNROOT/agent-gitconfig/gitconfig"
  done
  GIT_MODE="local bare remote via insteadOf"
fi
say "git remote mode: $GIT_MODE"

# A NEUTRAL global gitconfig for the PRD #97 M1 main-reject backstop's harness-driven
# git ops inside the agent: it carries ONLY safe.directory=* (trusted, since it is a
# global config — needed because the bind-mounted bare's owner uid differs from the
# in-container uid) and deliberately NO insteadOf, so a push to a forge-fake.e2e https URL
# actually speaks smart-HTTP instead of being rewritten to the local bare. Used via
# `compose exec -e GIT_CONFIG_GLOBAL=/e2e-git/neutral` so those probes are a plain git
# client, independent of the worker's own gitconfig + pins.
cat > "$RUNROOT/agent-gitconfig/neutral" <<'EOF'
[safe]
	directory = *
EOF

# The HOST-side CLI's GIT_CONFIG_GLOBAL for `uzi handoff` (PRD #966 M5). The handoff
# CLI runs its own `git push`/`git remote get-url`/`git push --delete` client-side in
# the caller's cwd under uzi_cli's `env -i` (see the uzi_cli() env below), so the git
# child sees ONLY that env — it needs a global config FILE.
#
# The origin is a REAL git-over-https URL to forge-fake's host-published git smart-HTTP
# endpoint (https://uzi-bot:<pat>@forge-fake.e2e:<port>/group/repo.git), NOT an insteadOf
# rewrite to the local bare. Handoff only accepts an origin whose HOST equals the host of
# the connected repo's forge web URL (forge-fake.e2e), and forge-fake.e2e does not resolve
# on the host, so `http.curloptResolve` below maps forge-fake.e2e:<port> to 127.0.0.1 (the
# published port): the URL names the forge host, the TCP connection still lands locally.
# insteadOf is fundamentally incompatible with handoff here:
# `git remote get-url --push --all origin` (the push destination) EXPANDS insteadOf (and pushInsteadOf, pushurl), so resolveHandoffRepo (handoff.go) would
# read the rewritten LOCAL PATH instead of the https URL and parseRepoPath could never
# derive `group/repo` from it (a bare filesystem path has no url.Parse Host, so it yields
# the whole path) — handoff would error before dispatch with "could not match origin".
# So there is no insteadOf and no repo2 entry: the phase's clone/push/delete all go over
# the real Basic-authed https endpoint (the SAME endpoint phase 20-git-push-basic-auth
# exercises for the worker; forge-fake 401s without uzi-bot:<pat>).
#
# safe.directory=* is retained for the same #366 dubious-ownership reason the worker's
# gitconfig documents, and http.sslVerify=false because forge-fake's cert is self-signed
# for forge-fake.e2e; the origin host now matches that name, but the cert is not chained to
# a trusted CA, so the host CLI's git over https must still not verify. env -i cannot pass
# an inline `-c`, hence the file.
#
# This file is NOT sufficient on its own: GIT_CONFIG_GLOBAL only replaces the GLOBAL scope,
# so the runner's SYSTEM /etc/gitconfig is still read and its URL-scoped keys outrank this
# file's unscoped http.sslVerify=false. Every host-side git call must therefore ALSO set
# GIT_CONFIG_NOSYSTEM=1 to be hermetic (the uzi_cli() env below, and phase 70's own clone +
# hgit helper). Relying on /etc/gitconfig being benign is the #995 "passes on a laptop,
# fails in CI" trap — a dev laptop has no /etc/gitconfig, a CI runner does.
cat > "$RUNROOT/host-gitconfig" <<EOF
[safe]
	directory = *
[http]
	sslVerify = false
	curloptResolve = forge-fake.e2e:${FAKE_PORT}:127.0.0.1
EOF

# Per-run env-file: strong generated secrets for the base stack + the scratch dir
# the overlay bind-mounts. UZI_WORKER_TOKEN is only a placeholder here (the worker is
# not up yet); phase 13 mints the real token, EXPORTS it before starting the agent, and
# declares `provides: UZI_WORKER_TOKEN` so the export is round-tripped to every later
# phase across PRD #966's per-phase subshells (a bare export would not survive). A shell
# export overrides the --env-file value for the `worker_token` secret source (verified:
# compose ranks shell env above --env-file for an env-sourced secret).
cat > "$ENVFILE" <<EOF
E2E_RUN_DIR=$RUNROOT
E2E_WEB_PORT=$WEB_PORT
E2E_FAKE_PORT=$FAKE_PORT
UZI_E2E_EXECUTOR=$EXECUTOR
POSTGRES_USER=uzi
POSTGRES_DB=uzi
POSTGRES_PASSWORD=$(openssl rand -hex 16)
JWT_SECRET=$(openssl rand -hex 64)
UZI_SECRET_KEY=$(openssl rand -base64 32)
UZI_WORKER_TOKEN=e2e-placeholder-unused
# Tighten the heartbeat-stale window (default 45s) from BOOT so the sweeper's
# worker-loss recovery is bounded for the PRD #42 mid-run-kill step without a
# dedicated mid-suite api recreate. 15s is still 3x the 5s heartbeat interval, so
# a LIVE worker is never spuriously swept; the overlay's api service reads this
# via the E2E_WORKER_HEARTBEAT_STALE interpolation default.
E2E_WORKER_HEARTBEAT_STALE=15s
EOF


# hoisted from phase 18 (PRD #966 M1): used by multiple phases
# GIT_CONFIG_GLOBAL points the CLI's own client-side git (PRD #966 M5 `uzi handoff`
# push/delete/remote-get-url) at the host-gitconfig above; harmless to the non-git CLI
# phases (18/60/61/62), which never spawn git so git never consults it.
#
# GIT_CONFIG_NOSYSTEM=1 makes those git children HERMETIC: `env -i` clears env vars but
# NOT files, so without it `uzi handoff`'s git still reads the runner's /etc/gitconfig,
# whose URL-scoped keys OUTRANK host-gitconfig's unscoped `http.sslVerify=false` (a
# GIT_CONFIG_GLOBAL can never override a more-specific system key) — the exact "transport
# misconfigured" clone/push failure #995 hit in CI, where an /etc/gitconfig exists that a
# dev laptop lacks. This mirrors the worker's own git (agent/src/git.ts sets
# GIT_CONFIG_NOSYSTEM=1); it is inert for the non-git CLI phases, same as GIT_CONFIG_GLOBAL.
uzi_cli() { env -i HOME="$RUNROOT" PATH="$PATH" UZI_URL="$BASE" UZI_TOKEN="$UZI_TOKEN_VAL" GIT_CONFIG_GLOBAL="$RUNROOT/host-gitconfig" GIT_CONFIG_NOSYSTEM=1 UZI_SKILL_AUTO_UPGRADE=0 UZI_VERSION_CHECK=0 "$UZI_BIN" "$@"; }

# hoisted from phase 37 (PRD #966 M1): used by multiple phases
run_printed_instructions() {
  local label="$1" shape="$2" want="$3" out="$4" matches n cmd
  matches="$(printf '%s\n' "$out" | grep -oE "$shape" || true)"
  n="$(printf '%s' "$matches" | grep -c . || true)"
  [ "$n" = "$want" ] || fail "$label: expected exactly $want printed instruction(s) matching /$shape/ in the emitting command's OWN output, got $n. The output was:
$out"
  : > "$PRINTED_OUT"
  # PER-INSTRUCTION CAPTURE, alongside the concatenated $PRINTED_OUT the older rows grep.
  #
  # WHY BOTH. $PRINTED_OUT is the UNION of every execution, so a `grep -q` over it is
  # satisfied by the FIRST instruction alone: N lifted, N executed, ONE certified. That is
  # the same shape as a loop that runs with one element actually checked, and it is the
  # weakness these rows exist to close — the undo row seeds a coordinate on TWO reviews
  # precisely so a single-address regression cannot pass as a green.
  #
  # A COUNT OVER THE UNION IS NOT THE FIX, and that was learned by shipping it: the B4' row
  # replaced `grep -q` with `grep -c … -ge 2` and turned a check satisfiable by ONE line into
  # one satisfiable by NONE, because the two anchored re-reads legitimately print DIFFERENT
  # things. Per-instruction files let a caller assert what is true of EACH execution instead
  # of guessing a number that is true of the pile.
  rm -f "$PRINTED_OUT".[0-9]* 2>/dev/null || true
  PRINTED_N=0
  while IFS= read -r cmd; do
    [ -n "$cmd" ] || continue
    case "$cmd" in
      "uzi "*) ;;
      *) fail "$label: lifted span is not a uzi instruction: $cmd" ;;
    esac
    # THE FLOOR (mechanism 4 above). Anchored at both ends, positive class only. Every span
    # the FOUR current rows lift already satisfies it, so it reddens nothing today — which
    # is exactly why it was exercised deliberately rather than assumed; see the commit.
    #
    # 🔴 `[[ =~ ]]`, NOT `grep -qE`, AND THAT IS THE WHOLE POINT OF THE GUARD. grep is
    # LINE-oriented: `^…$` anchors per LINE, so `grep -q` returns 0 when ANY line matches
    # and the rest of the span is never examined. Measured against the first version of this
    # check: the span "uzi repo list\n; touch /tmp/PWNED" was ACCEPTED, because line 1
    # matched. Bash's `=~` matches the WHOLE STRING and `$` is end-of-string; the same span
    # is rejected and the legal `review undo <uuid> <uuid>` span still passes.
    #
    # Reachability of that hole today is ZERO — `while IFS= read -r cmd` yields one line per
    # iteration, so `cmd` cannot contain a newline. But the floor exists precisely because
    # the safety burden sat on an invariant OUTSIDE the helper, and for newline the grep form
    # left it outside: it moved from the caller's ERE to the read loop. Newline is the one
    # excluded character that is itself a command separator, and a future edit to the lift
    # path (`grep -oEz`, `mapfile`, a `for` over $matches) re-opens it silently while the
    # comment above still reads as if it could not. This form owes nothing to the read loop.
    [[ "$cmd" =~ ^uzi\ [A-Za-z0-9\ ._:/=-]+$ ]] \
      || fail "$label: lifted span carries a character outside the executable allowlist, so it is not runnable verbatim: $cmd"
    PRINTED_N=$((PRINTED_N + 1))
    eval "uzi_cli ${cmd#uzi }" > "$PRINTED_OUT.$PRINTED_N" 2>&1 \
      || fail "$label: the printed instruction FAILED when run VERBATIM: $cmd
$(cat "$PRINTED_OUT.$PRINTED_N")"
    cat "$PRINTED_OUT.$PRINTED_N" >> "$PRINTED_OUT"
    # THE HEREDOC BELOW IS LOAD-BEARING — do not "tidy" it into `printf … | while read`.
    # `fail` ends in `exit 1`. Fed by a heredoc, this loop runs in the CURRENT shell, so a
    # `fail` inside it kills the script. Fed by a PIPE, the loop would run in a subshell and
    # that `exit 1` would kill only the subshell — the run would continue past a failed
    # instruction with its diagnostic swallowed. That is not hypothetical: the probe written
    # to verify this very guard had exactly that bug in its stub, and read as "the floor did
    # not fire" when it had.
  done <<PI_EOF
$matches
PI_EOF
}


# hoisted from phase 40 (PRD #966 M1): used by multiple phases
wait_msg_kind() {
  local run="$1" kind="$2" timeout="${3:-20}"
  local start=$SECONDS deadline=$((SECONDS + timeout))
  while [ $SECONDS -lt $deadline ]; do
    if apiget "/api/runs/$run/messages" \
      | jq -e --arg k "$kind" '[.messages[] | select(.kind==$k)] | length >= 1' >/dev/null 2>&1; then
      record_margin "chat msg kind -> $kind" "$((SECONDS - start))" "$timeout"; return 0
    fi
    sleep 0.3
  done
  fail "timeout: run $run never emitted a '$2' message"
}
