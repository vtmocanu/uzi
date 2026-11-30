# shellcheck shell=bash
# phase:    eval-zero-forge-writes
# title:    Evals core (#4809): both eval trials finish with patches and perform zero forge writes (stub)
# critical: no
# lane:     gitlab
# executor: stub
# requires: REPO_ID
# provides: -
# handoff:  -
# mutates:  creates one open issue on the fake forge (left closed); creates one eval with two eval_trial runs, cancels the eval after the trials finish, then deletes it; creates and removes refs/e2e-canary/* refs on the fakeremote bares; installs a phase-scoped hooks/reference-transaction and e2e-ref-updates.log on every fakeremote bare; adds one label-catalog POST and one issue close as negative controls
# restores: the eval is deleted; every canary ref is removed; each bare's hook and journal are removed and any pre-existing hooks/reference-transaction is restored from its .e2e78-backup; the setup issue ends closed; the agent scratch clone is removed
# =============================================================================
# Evals core (PRD #4809): an eval never writes to the forge. Two claude candidates, one
# trial each, run end to end on the stub executor; the phase proves the trials completed
# with real patches and then proves, through five independent observation legs, that the
# forge saw no write between two window markers.
#
# LEGS (every read must succeed; a failed read FAILs the phase):
#   (a) fake state   - a canonical jq projection of /_e2e/state (issues, notes, label
#                      events, MRs) and the gitStats.receivePackPosts counter.
#   (b) ref storage  - per bare: every ref (name, sha, symref), HEAD's symbolic target and
#                      a sha256 of every file under refs/ plus packed-refs and HEAD. ALL refs
#                      are compared, not only agent/issue-N branches: checkpoint, held,
#                      terminal and salvage refs (refs/uzi-checkpoints, refs/uzi-held,
#                      refs/uzi-salvage, ...) are forge writes an eval must never make.
#   (c) ref journal  - a phase-scoped reference-transaction hook appends every ref update to
#                      e2e-ref-updates.log in each bare. It sees a ref created and deleted
#                      inside the window, which (b) alone cannot.
#   (d) log scan     - forge-fake's log between two GET markers (a 404 `unhandled GET`
#                      line) is scanned with fake_write_lines for any write line.
#   (e) continuity   - the forge-fake container Id and StartedAt are unchanged, so the
#                      in-memory counters and logs read at the end are the same instance.
#
# GUARANTEES, NARROWLY:
#   - Journal: while the hook, the journal and the writing process are available, every ref
#     update that goes through Git's ref-transaction machinery leaves a journal line before it
#     commits (receive-pack under both transports, update-ref, deletes). No crash-recovery or
#     durability guarantee; direct filesystem writes that bypass Git are seen only by (b) if
#     they persist; an aborted update may leave a line, which fails the phase loudly. The hook
#     exists only during THIS phase, so no other phase pays for it.
#   - Window: covers forge writes COMPLETED during the window (state mutated, journal line
#     written, or log line emitted by the final reads). A request still awaiting its body at the
#     final read is outside it; mitigated by reading after claim release and no
#     worker_active_runs row, and by a settle interval of equal samples.
#   - A push refused by pre-receive commits no ref: under smart-HTTP it still raises
#     receivePackPosts and fails leg (a); under the local transport it leaves no trace.
#
# NEGATIVE CONTROLS (after the no-write assertion, hook still installed): a transient ref
# (journal only), a persistent ref, a symbolic-ref retarget, a journal that fails closed, a
# label-catalog POST (leg d) and an issue close (legs a and d). MR notes/updates are covered by
# the hermetic fake_write_lines cases in e2e/lib.test.sh.
say "Evals core (#4809): two-candidate eval, zero forge writes (stub)"
if [ "$EXECUTOR" != stub ]; then
  say "eval-zero-forge-writes scenario: SKIPPED (stub-only: asserts the fixed stub completion shape and a patch of the stub's UZI_RUN.md; executor=$EXECUTOR)"
else

EZ_T=5                         # settle interval (seconds) between equal samples
EZ_DIR="$RUNROOT/.ez78"
EZ_BODY="$EZ_DIR/body.json"
EZ_FIRST_FAIL=""
EZ_EVAL_ID=""
EZ_ISSUE_IID=""
EZ_BARES=()
EZ_HOOKED=()                   # bares where this phase started hook and journal installation
EZ_AGENT_SRC=/tmp/e2e78-src
# The phase-scoped hook. Git runs hooks with cwd=GIT_DIR in a bare repository, so the journal
# path is relative and resolves under $RUNROOT/fakeremote, /fakeremote (agent) and /gitroot
# (forge-fake) alike. An append failure exits non-zero, which aborts the ref transaction.
EZ_HOOK_BODY='#!/bin/sh
# uzi e2e phase 78 (eval-zero-forge-writes): journal every ref update in the `prepared` state.
if [ "$1" != prepared ]; then
  cat > /dev/null
  exit 0
fi
while read -r old new ref; do
  printf "%s %s %s\n" "$old" "$new" "$ref" >> e2e-ref-updates.log || { echo "e2e78-journal-append-failed" >&2; exit 1; }
done
exit 0
'
rm -rf "$EZ_DIR"
mkdir -p "$EZ_DIR"

# fail, shadowed for THIS phase's subshell only: remember the first failure so the cleanup trap
# can append its own errors to it instead of replacing it as the driver's last FAIL line.
fail() {
  [ -n "$EZ_FIRST_FAIL" ] || EZ_FIRST_FAIL="$1"
  printf '  \033[31mFAIL\033[0m %s\n' "$1"
  exit 1
}

if command -v sha256sum >/dev/null 2>&1; then EZ_SHA=(sha256sum); else EZ_SHA=(shasum -a 256); fi

# ez_http METHOD PATH [JSON] - prints the HTTP status; the response body lands in $EZ_BODY.
ez_http() {
  local m="$1" p="$2" d="${3:-}" args=()
  [ -z "$d" ] || args=(-H 'Content-Type: application/json' -d "$d")
  curl -sS --max-time 60 -b "$JAR" -o "$EZ_BODY" -w '%{http_code}' -X "$m" "$BASE$p" \
    -H "X-CSRF-Token: $(csrf)" ${args[@]+"${args[@]}"}
}

# ez_is_our_hook FILE - true when FILE is byte-identical to this phase's hook.
ez_is_our_hook() { printf '%s' "$EZ_HOOK_BODY" | cmp -s - "$1"; }

# ez_git BARE ARGS... - host git inside a bare (-C, so the reference-transaction hook runs with cwd=the bare and its relative journal path resolves), with the harness's neutral config.
ez_git() { local g="$1"; shift; seed_git -C "$g" "$@"; }

# --- cleanup trap ------------------------------------------------------------------------
# Runs on every exit (fail() exits). Records each cleanup error and appends it to the first
# failure; the exit status stays non-zero when the body failed or a cleanup step failed.
ez_cleanup() {
  local rc="$1" errs=() g n s deadline msg canaries backup
  trap - EXIT
  set +e
  # 1. the eval: cancel while non-terminal, wait until terminal, delete.
  if [ -n "$EZ_EVAL_ID" ]; then
    s="$(ez_http GET "/api/evals/$EZ_EVAL_ID")"
    [ "$s" != 404 ] || EZ_EVAL_ID=""
    case "$(jq -r '.status' "$EZ_BODY" 2>/dev/null)" in
      running|grading)
        ez_http POST "/api/evals/$EZ_EVAL_ID/cancel" '{}' >/dev/null
        deadline=$((SECONDS + 120))
        while [ "$SECONDS" -lt "$deadline" ]; do
          ez_http GET "/api/evals/$EZ_EVAL_ID" >/dev/null
          case "$(jq -r '.status' "$EZ_BODY" 2>/dev/null)" in completed|cancelled|failed) break ;; esac
          sleep 1
        done
        ;;
    esac
    if [ -n "$EZ_EVAL_ID" ]; then
      s="$(ez_http DELETE "/api/evals/$EZ_EVAL_ID")"
      case "$s" in 204|404) EZ_EVAL_ID="" ;; *) errs+=("could not delete eval $EZ_EVAL_ID (HTTP $s: $(head -c 200 "$EZ_BODY"))") ;; esac
    fi
  fi
  # 2. repair a journal fault, then remove every canary ref (the hook is still installed).
  for g in "${EZ_HOOKED[@]+"${EZ_HOOKED[@]}"}"; do
    [ ! -d "$g/e2e-ref-updates.log" ] || rmdir "$g/e2e-ref-updates.log" 2>/dev/null \
      || errs+=("could not remove the journal fault directory in $g")
    if [ -e "$g/e2e-ref-updates.log.e2e78-displaced" ]; then
      [ -e "$g/e2e-ref-updates.log" ] || mv "$g/e2e-ref-updates.log.e2e78-displaced" "$g/e2e-ref-updates.log" \
        || errs+=("could not restore the displaced journal in $g")
      rm -f "$g/e2e-ref-updates.log.e2e78-displaced"
    fi
    if canaries="$(ez_git "$g" for-each-ref --format='%(refname)' refs/e2e-canary 2>"$EZ_DIR/cleanup-refs.err")"; then
      while read -r n; do
        [ -n "$n" ] || continue
        ez_git "$g" update-ref -d --no-deref "$n" 2>/dev/null || errs+=("could not remove canary ref $n in $g")
      done <<<"$canaries"
    else
      errs+=("could not list canary refs in $g: $(head -c 200 "$EZ_DIR/cleanup-refs.err" 2>/dev/null)")
    fi
    rmdir "$g/refs/e2e-canary" 2>/dev/null
  done
  "${COMPOSE[@]}" exec -T agent rm -rf "$EZ_AGENT_SRC" >/dev/null 2>&1 \
    || errs+=("could not remove $EZ_AGENT_SRC in the agent container")
  # 3. remove the hook and journal; restore any pre-existing hook from its backup.
  for g in "${EZ_HOOKED[@]+"${EZ_HOOKED[@]}"}"; do
    # Remove the hook only when it is this phase's own (content match), never a foreign one.
    if [ -f "$g/hooks/reference-transaction" ]; then
      if ez_is_our_hook "$g/hooks/reference-transaction"; then
        rm -f "$g/hooks/reference-transaction" || errs+=("could not remove the phase hook in $g")
      else
        errs+=("hooks/reference-transaction in $g is not this phase's hook; left in place")
      fi
    fi
    rm -f "$g/e2e-ref-updates.log" "$g/hooks/.reference-transaction.e2e78-tmp" || errs+=("could not remove the journal or the hook staging file in $g")
    # Preflight rejects stale backups before adding a bare to EZ_HOOKED. The
    # backup on disk is authoritative even if a signal interrupted its rename.
    backup="$g/hooks/reference-transaction.e2e78-backup"
    if [ -e "$backup" ] || [ -L "$backup" ]; then
      if [ -e "$g/hooks/reference-transaction" ] || [ -L "$g/hooks/reference-transaction" ]; then
        errs+=("cannot restore the pre-existing hook in $g: a hook is still in place (backup kept at .e2e78-backup)")
      else
        mv "$backup" "$g/hooks/reference-transaction" \
          || errs+=("could not restore the pre-existing reference-transaction hook in $g")
      fi
    fi
  done
  for g in "${EZ_HOOKED[@]+"${EZ_HOOKED[@]}"}"; do
    [ ! -e "$g/e2e-ref-updates.log" ] && [ ! -e "$g/e2e-ref-updates.log.e2e78-displaced" ] \
      || errs+=("journal files still present in $g")
  done
  # 4. leave the setup issue closed.
  if [ -n "$EZ_ISSUE_IID" ]; then
    close_issue "$EZ_ISSUE_IID" || errs+=("could not close setup issue $EZ_ISSUE_IID")
  fi
  if [ "${#errs[@]}" -gt 0 ]; then
    for msg in "${errs[@]}"; do printf '  cleanup error: %s\n' "$msg"; done
    msg="$(printf '%s; ' "${errs[@]}")"
    printf '  \033[31mFAIL\033[0m %s; cleanup errors: %s\n' "${EZ_FIRST_FAIL:-eval-zero-forge-writes ended with exit $rc}" "${msg%; }"
    [ "$rc" -ne 0 ] || rc=1
  fi
  exit "$rc"
}
trap 'ez_cleanup $?' EXIT

# --- observation legs ----------------------------------------------------------------------
# ez_leg_b BARE - leg (b) for one bare.
ez_leg_b() {
  local g="$1" list="$EZ_DIR/refs.list" f head_ref
  ez_git "$g" for-each-ref --format='%(objectname) %(refname) %(symref)' | LC_ALL=C sort || return 1
  head_ref="$(ez_git "$g" symbolic-ref HEAD)" || return 1
  printf 'HEAD -> %s\n' "$head_ref"
  ( cd "$g" || exit 1
    find refs -type f > "$list" || exit 1
    LC_ALL=C sort -o "$list" "$list" || exit 1
    while IFS= read -r f; do "${EZ_SHA[@]}" "$f" || exit 1; done < "$list"
    for f in packed-refs HEAD; do
      if [ -f "$f" ]; then "${EZ_SHA[@]}" "$f" || exit 1; else printf 'absent %s\n' "$f"; fi
    done )
}

# ez_leg_a - leg (a): the canonical projection of the fake's recorded state.
ez_leg_a() {
  fake_state | jq -S -c '{
    issues: ([.issues[]? | {iid, state, labels, title, description, updated_at}] | sort_by(.iid)),
    notes: (.notes // []),
    labelEvents: (.labelEvents // {}),
    mrs: (.mrs // [])
  }'
}

# ez_git_stats - the fake's smart-HTTP receive-pack counter; fails unless it is a number.
ez_git_stats() {
  local v
  v="$(fake_state | jq -r '.gitStats.receivePackPosts')" || return 1
  [[ "$v" =~ ^[0-9]+$ ]] || return 1
  printf '%s\n' "$v"
}

# ez_journal_saw BARE FROM_LINE REF create|delete [SHA] - true when a journal line after FROM_LINE
# records REF created at SHA (new value SHA) or deleted (new value all zeros).
ez_journal_saw() {
  local want z=0000000000000000000000000000000000000000
  if [ "$4" = create ]; then want="$5"; else want="$z"; fi
  tail -n +"$(($2 + 1))" "$1/e2e-ref-updates.log" | awk -v r="$3" -v w="$want" '$3 == r && $2 == w { f = 1 } END { exit !f }'
}

# ez_differ X Y - prints "differ" only when diff exits 1 (a real difference); "same" for 0 and
# "error" for any other status, so a comparison error never passes as a detected write.
ez_differ() {
  local rc=0
  diff -r "$1" "$2" >/dev/null 2>&1 || rc=$?
  case "$rc" in 0) echo same ;; 1) echo differ ;; *) echo error ;; esac
}

# ez_instance - leg (e): the forge-fake container identity.
ez_instance() {
  local cid
  cid="$("${COMPOSE[@]}" ps -q forge-fake)" || return 1
  [ -n "$cid" ] || return 1
  docker inspect --format '{{.Id}} {{.State.StartedAt}}' "$cid"
}

# ez_snapshot DIR - legs (c), (b), (a), (e) in that order into DIR.
ez_snapshot() {
  local d="$1" g n c
  rm -rf "$d"; mkdir -p "$d/b" || fail "could not create snapshot dir $d"
  for g in "${EZ_BARES[@]}"; do
    n="$(basename "$g")"
    c="$(ez_journal_count "$g")" && [[ "$c" =~ ^[0-9]+$ ]] || fail "leg (c): could not read the journal of $n"
    printf '%s %s\n' "$n" "$c" >> "$d/c" || fail "leg (c): could not record the journal count of $n"
  done
  for g in "${EZ_BARES[@]}"; do
    n="$(basename "$g")"
    ez_leg_b "$g" > "$d/b/$n" || fail "leg (b): could not read ref storage of $n"
  done
  ez_leg_a > "$d/a.json" || fail "leg (a): could not read the forge-fake state"
  ez_git_stats > "$d/recv" || fail "leg (a): could not read a numeric gitStats.receivePackPosts"
  printf '%s uploadPackPosts=%s\n' "$(basename "$d")" "$(fake_state | jq -r '.gitStats.uploadPackPosts // "absent"' 2>/dev/null)" >> "$EZ_DIR/upload-pack.info" || true
  ez_instance > "$d/e" || fail "leg (e): could not read the forge-fake container identity"
}

# ez_same DIRX DIRY LABEL - fail with a bounded first difference unless the snapshots match.
ez_same() {
  local out
  if ! out="$(diff -r "$1" "$2" 2>&1)"; then
    fail "$3: observations differ: $(printf '%s\n' "$out" | head -20 | tr '\n' '|')"
  fi
}

# ez_marker start|end NONCE - GET a window marker; the fake logs `unhandled GET` and answers 404.
ez_marker() {
  local code
  code="$(curl -sSk --max-time 15 -o /dev/null -w '%{http_code}' "$FAKE_BASE/_e2e-window-$1-$2")" \
    || fail "leg (d): window $1 marker request failed"
  [ "$code" = 404 ] || fail "leg (d): window $1 marker answered HTTP $code, expected the fall-through 404"
}

# ez_window_writes NONCE - leg (d): write the write lines between the two markers to
# $EZ_WRITES (never call it inside $(...): its fail() must reach this shell). Docker copies
# container stdout to its log asynchronously, so the log is re-read (bounded, 30s) until the end
# marker has landed; fails when the read fails or a marker is missing, duplicated or out of order.
EZ_WRITES="$EZ_DIR/writes.txt"
ez_window_writes() {
  local log="$EZ_DIR/forge-fake.log" win="$EZ_DIR/window.log" deadline=$((SECONDS + 30))
  while :; do
    "${COMPOSE[@]}" logs --no-color forge-fake > "$log" 2> "$log.err" \
      || fail "leg (d): reading the forge-fake log failed: $(head -c 300 "$log.err")"
    grep -qF "unhandled GET /_e2e-window-end-$1" "$log" && break
    [ "$SECONDS" -lt "$deadline" ] || break
    sleep 0.5
  done
  awk -v s="unhandled GET /_e2e-window-start-$1" -v e="unhandled GET /_e2e-window-end-$1" '
    index($0, s) { if (state == 0) state = 1; else bad = 1; next }
    index($0, e) { if (state == 1) state = 2; else bad = 1; next }
    state == 1 { print }
    END { exit (state == 2 && !bad) ? 0 : 3 }
  ' "$log" > "$win" || fail "leg (d): window markers for $1 are missing, duplicated or out of order in the forge-fake log"
  fake_write_lines < "$win" > "$EZ_WRITES" || fail "leg (d): scanning the window for write lines failed"
}

ez_nonce() { printf 'e78-%s-%s-%s' "$$" "$RANDOM" "$1"; }

# ez_journal_count BARE - number of journal lines.
ez_journal_count() {
  local n
  [ -f "$1/e2e-ref-updates.log" ] || return 1
  n="$(wc -l < "$1/e2e-ref-updates.log")" || return 1
  printf '%s' "${n//[[:space:]]/}"
}

# --- step 0: install the phase-scoped journal -------------------------------------------------
[ "${#E2E_REPOSITORIES[@]}" -gt 0 ] || fail "E2E_REPOSITORIES is empty (lib.sh seeding)"
for r in "${E2E_REPOSITORIES[@]}"; do
  g="$RUNROOT/fakeremote/$r.git"
  [ -d "$g" ] || fail "fakeremote bare $g is missing (E2E_REPOSITORIES lists $r)"
  EZ_BARES+=("$g")
done
for g in "${EZ_BARES[@]}"; do
  backup="$g/hooks/reference-transaction.e2e78-backup"
  [ ! -e "$backup" ] && [ ! -L "$backup" ] || fail "stale hook backup in $g (a previous phase 78 run did not clean up)"
  [ ! -e "$g/e2e-ref-updates.log" ] && [ ! -e "$g/e2e-ref-updates.log.e2e78-displaced" ] \
    || fail "stale ref journal in $g (a previous phase 78 run did not clean up)"
  EZ_HOOKED+=("$g")
  if [ -e "$g/hooks/reference-transaction" ] || [ -L "$g/hooks/reference-transaction" ]; then
    mv "$g/hooks/reference-transaction" "$backup" \
      || fail "could not back up the existing reference-transaction hook in $g"
  fi
  # Stage, then rename into place, so a failed write never leaves a truncated live hook.
  printf '%s' "$EZ_HOOK_BODY" > "$g/hooks/.reference-transaction.e2e78-tmp" \
    && chmod 0755 "$g/hooks/.reference-transaction.e2e78-tmp" \
    && mv -f "$g/hooks/.reference-transaction.e2e78-tmp" "$g/hooks/reference-transaction" \
    || fail "could not install the hook in $g"
  : > "$g/e2e-ref-updates.log" || fail "could not create the journal in $g"
  chmod 0666 "$g/e2e-ref-updates.log" || fail "could not chmod the journal in $g"
done
pass "phase-scoped reference-transaction hook and journal installed on ${#EZ_BARES[@]} bares"

REPO_BARE="$RUNROOT/fakeremote/repo.git"
MAINSHA="$(ez_git "$REPO_BARE" rev-parse refs/heads/main)" || fail "could not resolve main in repo.git"
[[ "$MAINSHA" =~ ^[0-9a-f]{40}$ ]] || fail "main in repo.git is not a full sha: $MAINSHA"

# Precondition (host, every bare): hook mode and content, journal mode, and a create/delete of a
# canary ref at that bare's HEAD commit both journaled.
for g in "${EZ_BARES[@]}"; do
  [ "$(stat -c '%a' "$g/hooks/reference-transaction" 2>/dev/null || stat -f '%Lp' "$g/hooks/reference-transaction")" = 755 ] \
    || fail "install precondition: hook mode in $g is not 0755"
  ez_is_our_hook "$g/hooks/reference-transaction" || fail "install precondition: hook content in $g differs"
  [ "$(stat -c '%a' "$g/e2e-ref-updates.log" 2>/dev/null || stat -f '%Lp' "$g/e2e-ref-updates.log")" = 666 ] \
    || fail "install precondition: journal mode in $g is not 0666"
  csha="$(ez_git "$g" rev-parse --verify "HEAD^{commit}")" || fail "install precondition: could not resolve HEAD in $g"
  J0="$(ez_journal_count "$g")" || fail "install precondition: could not read the journal of $g"
  ez_git "$g" update-ref refs/e2e-canary/install "$csha" || fail "install precondition: update-ref failed in $g"
  ez_git "$g" update-ref -d refs/e2e-canary/install || fail "install precondition: update-ref -d failed in $g"
  [ "$(ez_journal_count "$g")" -ge "$((J0 + 2))" ] \
    || fail "install precondition: journal of $g did not record the host create and delete (was $J0, now $(ez_journal_count "$g"))"
  { ez_journal_saw "$g" "$J0" refs/e2e-canary/install create "$csha" && ez_journal_saw "$g" "$J0" refs/e2e-canary/install delete; } \
    || fail "install precondition: journal of $g lacks the create and delete lines of refs/e2e-canary/install"
done

# Precondition (containers): both transports write the journal from their own uid.
B64AUTH="$(printf 'uzi-bot:%s' "$DUMMY_FORGE_PAT" | base64 | tr -d '\r\n')"
"${COMPOSE[@]}" exec -e GIT_CONFIG_GLOBAL=/e2e-git/neutral -T agent sh -c "
  set -e
  rm -rf $EZ_AGENT_SRC
  git clone -q /fakeremote/repo.git $EZ_AGENT_SRC
" || fail "install precondition: could not stage a source clone in the agent container"
J0="$(ez_journal_count "$REPO_BARE")" || fail "could not read the journal of repo.git"
"${COMPOSE[@]}" exec -e GIT_CONFIG_GLOBAL=/e2e-git/neutral -T agent \
  git -C "$EZ_AGENT_SRC" push -q /fakeremote/repo.git "$MAINSHA:refs/e2e-canary/local" \
  || fail "install precondition: local-transport canary push failed"
"${COMPOSE[@]}" exec -e GIT_CONFIG_GLOBAL=/e2e-git/neutral -T agent \
  git -C "$EZ_AGENT_SRC" push -q /fakeremote/repo.git ":refs/e2e-canary/local" \
  || fail "install precondition: local-transport canary delete failed"
{ ez_journal_saw "$REPO_BARE" "$J0" refs/e2e-canary/local create "$MAINSHA" && ez_journal_saw "$REPO_BARE" "$J0" refs/e2e-canary/local delete; } \
  || fail "install precondition: the local transport (agent container) did not journal the create and delete of refs/e2e-canary/local"
J0="$(ez_journal_count "$REPO_BARE")" || fail "could not read the journal of repo.git"
R0="$(ez_git_stats)" || fail "install precondition: could not read a numeric gitStats.receivePackPosts"
"${COMPOSE[@]}" exec -e GIT_CONFIG_GLOBAL=/e2e-git/neutral -T agent \
  git -C "$EZ_AGENT_SRC" -c http.extraHeader="Authorization: Basic $B64AUTH" \
  push -q https://forge-fake.e2e/group/repo.git "$MAINSHA:refs/e2e-canary/smart" \
  || fail "install precondition: smart-HTTP canary push failed"
"${COMPOSE[@]}" exec -e GIT_CONFIG_GLOBAL=/e2e-git/neutral -T agent \
  git -C "$EZ_AGENT_SRC" -c http.extraHeader="Authorization: Basic $B64AUTH" \
  push -q https://forge-fake.e2e/group/repo.git ":refs/e2e-canary/smart" \
  || fail "install precondition: smart-HTTP canary delete failed"
{ ez_journal_saw "$REPO_BARE" "$J0" refs/e2e-canary/smart create "$MAINSHA" && ez_journal_saw "$REPO_BARE" "$J0" refs/e2e-canary/smart delete; } \
  || fail "install precondition: smart-HTTP (forge-fake container) did not journal the create and delete of refs/e2e-canary/smart"
R1="$(ez_git_stats)" || fail "install precondition: could not read a numeric gitStats.receivePackPosts"
[ "$R1" -ge "$((R0 + 2))" ] || fail "install precondition: the smart-HTTP canary pushes did not advance gitStats.receivePackPosts ($R0 -> $R1)"
pass "install precondition: host, agent-local and forge-fake smart-HTTP writers all reach the journal; smart-HTTP pushes advance receivePackPosts"

# --- step 1: setup (before the window) ------------------------------------------------------
EZ_ISSUE_IID="$(fake_post /_e2e/issues '{"title":"E2E eval zero forge writes","description":"implements the evals zero-forge-writes proof","labels":[]}' | jq -r '.iid')" \
  || fail "could not create the setup issue"
{ [ -n "$EZ_ISSUE_IID" ] && [ "$EZ_ISSUE_IID" != null ]; } || fail "setup issue has no iid"
pass "setup issue $EZ_ISSUE_IID created with no labels"

# --- step 2: open the window and take the baseline ----------------------------------------------
NONCE="$(ez_nonce main)"
ez_snapshot "$EZ_DIR/pre"
ez_marker start "$NONCE"
sleep "$EZ_T"
ez_snapshot "$EZ_DIR/base"
ez_same "$EZ_DIR/pre" "$EZ_DIR/base" "background activity before the eval started (window opened, ${EZ_T}s apart)"
pass "window open; baseline stable over ${EZ_T}s (legs a, b, c, e)"

# --- step 3: create and confirm ---------------------------------------------------------------
EZ_CREATE="$(jq -nc --arg repo "$REPO_ID" --argjson iid "$EZ_ISSUE_IID" --arg key "e2e78-$$-$RANDOM" '{
  repo_id: $repo, issue_iid: $iid, idempotency_key: $key,
  lead_reviewer: {harness: "claude", model: "sonnet"},
  candidates: [
    {label: "a", harness: "claude", model: "sonnet", trials: 1},
    {label: "b", harness: "claude", model: "opus", trials: 1}]}')"
code="$(ez_http POST /api/evals "$EZ_CREATE")" || fail "eval create request failed"
[ "$code" = 201 ] || fail "eval create expected 201, got $code: $(head -c 300 "$EZ_BODY")"
EZ_EVAL_ID="$(jq -r '.id' "$EZ_BODY")"
EZ_REV="$(jq -r '.revision' "$EZ_BODY")"
[ "$(jq -r '.status' "$EZ_BODY")" = draft ] || fail "new eval is not a draft: $(jq -c '{status}' "$EZ_BODY")"
[ "$(jq -r '.admission_summary.base_sha' "$EZ_BODY")" = "$MAINSHA" ] \
  || fail "eval base_sha $(jq -r '.admission_summary.base_sha' "$EZ_BODY") is not main in repo.git ($MAINSHA)"
code="$(ez_http POST "/api/evals/$EZ_EVAL_ID/confirm" "$(jq -nc --argjson r "$EZ_REV" \
  '{revision:$r, confirm_grading:true, confirm_pairwise_grading:true}')")" || fail "eval confirm request failed"
[ "$code" = 200 ] || fail "eval confirm expected 200, got $code: $(head -c 300 "$EZ_BODY")"
pass "eval $EZ_EVAL_ID created (draft, base = main $MAINSHA) and confirmed at revision $EZ_REV"

# --- step 4: execution gate -----------------------------------------------------------------------
# The stub has no grader and E2E keeps grade admission disabled. The eval stays
# in grading after trial settlement, with both frozen patches available.
EZ_TIMEOUT="${UZI_E2E_COMPLETE_TIMEOUT:-$COMPLETE_TIMEOUT_DEFAULT}"
EZ_DEADLINE=$((SECONDS + 2 * EZ_TIMEOUT + 60))
EZ_STATUS=""
while [ "$SECONDS" -lt "$EZ_DEADLINE" ]; do
  code="$(ez_http GET "/api/evals/$EZ_EVAL_ID")" || fail "eval read request failed"
  [ "$code" = 200 ] || fail "eval read expected 200, got $code"
  EZ_STATUS="$(jq -r '.status' "$EZ_BODY")"
  case "$EZ_STATUS" in grading|completed|failed|cancelled) break ;; esac
  sleep 1
done
[ "$EZ_STATUS" = grading ] \
  || fail "eval did not reach pending grading (status ${EZ_STATUS:-none}): $(jq -c '{status, failure_reason, trials: [.trials[]? | {candidate, status, failure_reason}]}' "$EZ_BODY")"
jq -e '
  (.trials | length) == 2
  and ([.trials[] | "\(.candidate)/\(.ordinal)"] | sort) == ["a/1","b/1"]
  and ([.trials[].id] | unique | length) == 2
  and ([.trials[].run_id] | unique | length) == 2
  and all(.trials[]; .status == "completed" and .run_id != null and .queue_ms != null and .elapsed_ms != null)' "$EZ_BODY" >/dev/null \
  || fail "eval trials are not exactly two completed, distinct trials a/1 and b/1 with timings: $(jq -c '[.trials[]? | {candidate, ordinal, status, run_id, queue_ms, elapsed_ms}]' "$EZ_BODY")"
EZ_TRIALS="$(jq -r '.trials[] | "\(.id) \(.run_id) \(.candidate)"' "$EZ_BODY")"
EZ_RUNS=()
while read -r tid rid cand; do
  EZ_RUNS+=("$rid")
  run_json="$(apiget "/api/runs/$rid")" || fail "could not read trial run $rid"
  echo "$run_json" | jq -e '.run.kind == "eval_trial" and .run.status == "completed"
      and ((.run.issue_iid // null) == null) and (.run.first_started_at != null)' >/dev/null \
    || fail "trial $cand run $rid is not a completed eval_trial with a null issue_iid and a first_started_at: $(echo "$run_json" | jq -c '.run | {kind, status, issue_iid, first_started_at}')"
  apiget "/api/runs/$rid/messages" \
    | jq -e '[.messages[] | select((.payload.text // "") | contains("stub work committed locally"))] | length >= 1' >/dev/null \
    || fail "trial $cand run $rid never reported the stub's 'stub work committed locally' message"
  code="$(curl -sS --max-time 60 -b "$JAR" -o "$EZ_DIR/trial-$cand.patch" -w '%{http_code}' "$BASE/api/evals/$EZ_EVAL_ID/trials/$tid/patch")" \
    || fail "patch download request failed for trial $cand"
  [ "$code" = 200 ] || fail "trial $cand patch download expected 200, got $code"
  [ -s "$EZ_DIR/trial-$cand.patch" ] || fail "trial $cand patch is empty"
  if ! awk '/^diff --git / { f = ($0 == "diff --git a/UZI_RUN.md b/UZI_RUN.md"); next }
            f && /^new file mode / { ok = 1 } END { exit !ok }' "$EZ_DIR/trial-$cand.patch"; then
    fail "trial $cand patch does not add UZI_RUN.md: $(head -5 "$EZ_DIR/trial-$cand.patch" | tr '\n' '|')"
  fi
done <<<"$EZ_TRIALS"
pass "execution gate: eval reached grading with exactly two completed eval_trial runs (a/1, b/1), each with a non-empty patch adding UZI_RUN.md"

# --- step 5: settle -----------------------------------------------------------------------------------
EZ_SETTLE_DEADLINE=$((SECONDS + 60))
while :; do
  released="$(db_psql "SELECT count(*) FROM runs WHERE id IN ('${EZ_RUNS[0]}','${EZ_RUNS[1]}') AND claim_released_at IS NOT NULL")" || released=""
  active="$(db_psql "SELECT count(*) FROM worker_active_runs")" || active=""
  [ "$released" = 2 ] && [ "$active" = 0 ] && break
  [ "$SECONDS" -lt "$EZ_SETTLE_DEADLINE" ] \
    || fail "settle: within 60s the two trial claims were not released or worker_active_runs is not empty (released=${released:-unknown}/2, worker_active_runs=${active:-unknown}; deliberately global: no in-flight run of any phase may write during the window)"
  sleep 0.5
done
# Cancel the pending grading before closing the window so the same no-write
# assertion also covers cancellation. Teardown can then delete the eval.
code="$(ez_http POST "/api/evals/$EZ_EVAL_ID/cancel" '{}')" || fail "eval cancel request failed"
[ "$code" = 200 ] || fail "eval cancel expected 200, got $code: $(head -c 300 "$EZ_BODY")"
[ "$(jq -r '.status' "$EZ_BODY")" = cancelled ] || fail "eval did not cancel: $(jq -c '{status}' "$EZ_BODY")"
ez_snapshot "$EZ_DIR/s1"
sleep "$EZ_T"
ez_snapshot "$EZ_DIR/s2"
ez_same "$EZ_DIR/s1" "$EZ_DIR/s2" "settle: observations still changing after claim release (${EZ_T}s apart)"
pass "settled: both claims released, no worker_active_runs rows, eval cancelled, observations equal ${EZ_T}s apart"

# --- step 6: close the window and take the final reads (c, b, a, e, d) -----------------------------
ez_marker end "$NONCE"
ez_snapshot "$EZ_DIR/final"

# --- step 7: the no-write assertion ------------------------------------------------------------------
# Every leg is evaluated and every failing leg reported (bounded), so one forge write is named by
# each leg that saw it (the journal lines name the ref; leg (a) names the changed collections).
EZ_FAILS=()
[ "$(cat "$EZ_DIR/base/e")" = "$(cat "$EZ_DIR/final/e")" ] \
  || EZ_FAILS+=("leg (e): forge-fake was recreated during the window ($(cat "$EZ_DIR/base/e") -> $(cat "$EZ_DIR/final/e"))")
[ "$(cat "$EZ_DIR/base/recv")" = "$(cat "$EZ_DIR/final/recv")" ] \
  || EZ_FAILS+=("leg (a): smart-HTTP receive-pack POSTs rose $(cat "$EZ_DIR/base/recv") -> $(cat "$EZ_DIR/final/recv") during the eval")
if ! diff -q "$EZ_DIR/base/c" "$EZ_DIR/final/c" >/dev/null 2>&1; then
  EZ_JNEW=""
  while read -r n c0; do
    c1="$(awk -v n="$n" '$1 == n { print $2 }' "$EZ_DIR/final/c")"
    [ "$c0" = "$c1" ] && continue
    EZ_JNEW+="$n $c0->${c1:-?}: $(tail -n +"$((c0 + 1))" "$RUNROOT/fakeremote/$n/e2e-ref-updates.log" 2>/dev/null | head -10 | tr '\n' '|' || true) "
  done < "$EZ_DIR/base/c"
  EZ_FAILS+=("leg (c): the ref journal grew during the eval: ${EZ_JNEW:-unreadable}")
fi
if ! EZ_OUT="$(diff -r "$EZ_DIR/base/b" "$EZ_DIR/final/b" 2>&1)"; then
  EZ_REFS="$(printf '%s\n' "$EZ_OUT" | grep -E '^[<>] [0-9a-f]{40} ' | head -10 | tr '\n' '|' || true)"
  EZ_FAILS+=("leg (b): ref storage changed during the eval: ${EZ_REFS:-$(printf '%s\n' "$EZ_OUT" | head -8 | tr '\n' '|' || true)}")
fi
if ! cmp -s "$EZ_DIR/base/a.json" "$EZ_DIR/final/a.json"; then
  EZ_OUT="$(jq -nc --slurpfile x "$EZ_DIR/base/a.json" --slurpfile y "$EZ_DIR/final/a.json" '
    [($x[0] + $y[0] | keys[]) as $k | select($x[0][$k] != $y[0][$k])
     | {($k): {before: ($x[0][$k] | tostring | .[0:300]), after: ($y[0][$k] | tostring | .[0:300])}}] | add' 2>&1 | head -c 1500 || true)"
  EZ_FAILS+=("leg (a): the fake forge's recorded state changed during the eval: $EZ_OUT")
fi
ez_window_writes "$NONCE"
[ ! -s "$EZ_WRITES" ] || EZ_FAILS+=("leg (d): forge write line(s) between the window markers: $(head -20 "$EZ_WRITES" | tr '\n' '|')")
if [ "${#EZ_FAILS[@]}" -gt 0 ]; then
  for m in "${EZ_FAILS[@]}"; do printf '  no-write assertion: %s\n' "$m"; done
  fail "no-write assertion: ${#EZ_FAILS[@]} leg(s) saw a forge write during the eval: $(printf '%s; ' "${EZ_FAILS[@]}" | head -c 3000)"
fi
pass "no-write assertion: legs (a) state and receive-pack POSTs, (b) all refs, (c) journal, (d) log scan and (e) instance show zero forge writes across the eval"

# --- step 8: live negative controls (hook still installed) -------------------------------------------
# transient ref: invisible to (b), visible to (c).
ez_snapshot "$EZ_DIR/n0"
J0="$(ez_journal_count "$REPO_BARE")" || fail "could not read the journal of repo.git"
ez_git "$REPO_BARE" update-ref refs/e2e-canary/transient "$MAINSHA" || fail "control: could not create the transient ref"
ez_git "$REPO_BARE" update-ref -d refs/e2e-canary/transient || fail "control: could not delete the transient ref"
ez_snapshot "$EZ_DIR/n1"
diff -r "$EZ_DIR/n0/b" "$EZ_DIR/n1/b" >/dev/null || fail "control (transient ref): leg (b) reported a difference for a ref that was created and deleted"
[ "$(ez_differ "$EZ_DIR/n0/c" "$EZ_DIR/n1/c")" = differ ] || fail "control (transient ref): leg (c) did not report the create and delete"
{ ez_journal_saw "$REPO_BARE" "$J0" refs/e2e-canary/transient create "$MAINSHA" && ez_journal_saw "$REPO_BARE" "$J0" refs/e2e-canary/transient delete; } \
  || fail "control (transient ref): the journal lacks the create (new=$MAINSHA) or the delete (new=0) of refs/e2e-canary/transient"
pass "control: a transient ref is invisible to leg (b) and reported by leg (c)"

# persistent ref: visible to (b).
ez_git "$REPO_BARE" update-ref refs/e2e-canary/persist-keep "$MAINSHA" || fail "control: could not create the persistent ref"
ez_snapshot "$EZ_DIR/n2"
PERSIST_DIFF="$(diff -r "$EZ_DIR/n1/b" "$EZ_DIR/n2/b" || true)"
printf '%s\n' "$PERSIST_DIFF" | grep -qF refs/e2e-canary/persist-keep \
  || fail "control (persistent ref): leg (b) did not report the new ref"
ez_git "$REPO_BARE" update-ref -d refs/e2e-canary/persist-keep || fail "control: could not delete the persistent ref"
pass "control: a persistent ref is reported by leg (b)"

# symbolic ref retarget: visible to (b).
ez_git "$REPO_BARE" update-ref refs/e2e-canary/x "$MAINSHA" || fail "control: could not create canary x"
ez_git "$REPO_BARE" update-ref refs/e2e-canary/y "$MAINSHA" || fail "control: could not create canary y"
ez_git "$REPO_BARE" symbolic-ref refs/e2e-canary/s refs/e2e-canary/x || fail "control: could not create the symbolic ref"
ez_snapshot "$EZ_DIR/n3"
ez_git "$REPO_BARE" symbolic-ref refs/e2e-canary/s refs/e2e-canary/y || fail "control: could not retarget the symbolic ref"
ez_snapshot "$EZ_DIR/n4"
[ "$(ez_differ "$EZ_DIR/n3/b" "$EZ_DIR/n4/b")" = differ ] || fail "control (symbolic ref): leg (b) did not report the retarget of refs/e2e-canary/s"
SYM_DIFF="$(diff -r "$EZ_DIR/n3/b" "$EZ_DIR/n4/b" || true)"
printf '%s\n' "$SYM_DIFF" | grep -qE '^[<>] [0-9a-f]{40} refs/e2e-canary/s refs/e2e-canary/[xy]$' \
  || fail "control (symbolic ref): leg (b)'s difference does not name refs/e2e-canary/s and its target"
ez_git "$REPO_BARE" update-ref -d --no-deref refs/e2e-canary/s || fail "control: could not delete the symbolic ref"
ez_git "$REPO_BARE" update-ref -d refs/e2e-canary/x || fail "control: could not delete canary x"
ez_git "$REPO_BARE" update-ref -d refs/e2e-canary/y || fail "control: could not delete canary y"
pass "control: a symbolic-ref retarget is reported by leg (b)"

# journal fail-closed: an unwritable journal aborts the ref update.
JOURNAL="$REPO_BARE/e2e-ref-updates.log"
mv "$JOURNAL" "$JOURNAL.e2e78-displaced" || fail "control: could not move the journal aside"
mkdir "$JOURNAL" || fail "control: could not create the journal fault directory"
FC_RC=0
FC_ERR="$(ez_git "$REPO_BARE" update-ref refs/e2e-canary/f "$MAINSHA" 2>&1)" || FC_RC=$?
rmdir "$JOURNAL" || fail "control: could not remove the journal fault directory"
mv "$JOURNAL.e2e78-displaced" "$JOURNAL" || fail "control: could not restore the journal"
[ "$FC_RC" -ne 0 ] || fail "control (journal fail-closed): update-ref succeeded although the journal was unwritable"
printf '%s\n' "$FC_ERR" | grep -qF "e2e78-journal-append-failed" \
  || fail "control (journal fail-closed): stderr lacks the hook's own append-failure diagnostic: $(printf '%s' "$FC_ERR" | head -c 300)"
if ez_git "$REPO_BARE" show-ref --verify --quiet refs/e2e-canary/f; then
  fail "control (journal fail-closed): the ref exists although the hook aborted the transaction"
fi
J0="$(ez_journal_count "$REPO_BARE")" || fail "could not read the journal of repo.git"
ez_git "$REPO_BARE" update-ref refs/e2e-canary/f "$MAINSHA" || fail "control (journal fail-closed): the repeat after restoring the journal failed"
ez_journal_saw "$REPO_BARE" "$J0" refs/e2e-canary/f create "$MAINSHA" || fail "control (journal fail-closed): the repeat did not journal the create of refs/e2e-canary/f"
ez_git "$REPO_BARE" update-ref -d refs/e2e-canary/f || fail "control: could not delete the fail-closed canary"
pass "control: an unwritable journal aborts the ref update (stderr carries the hook's append-failure marker); restored, the same update succeeds and is journaled"

# label-catalog POST: seen by leg (d) as `label created`.
FAKE_PID="$(fake_state | jq -r '.project.id')" || fail "control: could not read the fake project id"
{ [ -n "$FAKE_PID" ] && [ "$FAKE_PID" != null ]; } || fail "control: the fake reported no project id"
NONCE2="$(ez_nonce label)"
ez_marker start "$NONCE2"
code="$(curl -sSk --max-time 15 -o /dev/null -w '%{http_code}' -X POST "$FAKE_BASE/api/v4/projects/$FAKE_PID/labels" \
  -H 'Content-Type: application/json' -d '{"name":"e2e78-control","color":"#112233"}')" || fail "control: label POST request failed"
[ "$code" = 201 ] || fail "control: label POST expected 201, got $code"
ez_marker end "$NONCE2"
ez_window_writes "$NONCE2"; W="$(cat "$EZ_WRITES")"
printf '%s\n' "$W" | grep -qF "label created" || fail "control (label catalog): leg (d) did not report 'label created' (write lines: ${W:-none})"
pass "control: a label-catalog POST is reported by leg (d)"

# issue write: seen by (a) and (d).
NONCE3="$(ez_nonce issue)"
ez_snapshot "$EZ_DIR/n5"
ez_marker start "$NONCE3"
close_issue "$EZ_ISSUE_IID" || fail "control: could not close the setup issue"
ez_marker end "$NONCE3"
ez_snapshot "$EZ_DIR/n6"
[ "$(ez_differ "$EZ_DIR/n5/a.json" "$EZ_DIR/n6/a.json")" = differ ] || fail "control (issue write): leg (a) did not report the issue close"
jq -e --argjson iid "$EZ_ISSUE_IID" '.issues[] | select(.iid == $iid) | .state == "closed"' "$EZ_DIR/n6/a.json" >/dev/null \
  || fail "control (issue write): leg (a) does not show issue $EZ_ISSUE_IID closed"
EZ_UA0="$(jq -r --argjson iid "$EZ_ISSUE_IID" '.issues[] | select(.iid == $iid) | .updated_at' "$EZ_DIR/n5/a.json")" || fail "control (issue write): could not read updated_at before"
EZ_UA1="$(jq -r --argjson iid "$EZ_ISSUE_IID" '.issues[] | select(.iid == $iid) | .updated_at' "$EZ_DIR/n6/a.json")" || fail "control (issue write): could not read updated_at after"
[ "$EZ_UA0" != "$EZ_UA1" ] || fail "control (issue write): leg (a) did not report an updated_at change ($EZ_UA0)"
ez_window_writes "$NONCE3"; W="$(cat "$EZ_WRITES")"
printf '%s\n' "$W" | grep -qF "issue $EZ_ISSUE_IID state ->" || fail "control (issue write): leg (d) did not report 'issue $EZ_ISSUE_IID state ->' (write lines: ${W:-none})"
pass "control: an issue close is reported by legs (a) and (d)"

# --- step 9: teardown ---------------------------------------------------------------------------------------------
code="$(ez_http DELETE "/api/evals/$EZ_EVAL_ID")" || fail "eval delete request failed"
[ "$code" = 204 ] || fail "eval delete expected 204, got $code: $(head -c 300 "$EZ_BODY")"
code="$(ez_http GET "/api/evals/$EZ_EVAL_ID")" || fail "eval read-after-delete request failed"
[ "$code" = 404 ] || fail "deleted eval still readable (HTTP $code)"
EZ_EVAL_ID=""
pass "teardown: eval deleted; the cleanup trap removes the hook, journal and canaries and leaves the setup issue closed"

fi
