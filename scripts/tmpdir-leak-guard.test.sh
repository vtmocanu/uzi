#!/bin/sh
# Hermetic contract tests for scripts/tmpdir-leak-guard.sh (issue #2020): a leftover is
# reported with its ledger evidence and a verdict, and the exit codes do not change.
#
# Each case runs the guard around a FAKE command that leaves entries in its TMPDIR and
# writes lines to "$UZI_TMPDIR_GUARD_LEDGER", with the guard's own TMPDIR pointed at a
# directory this test owns so it can prove the scratch dir and the ledger are removed.
set -eu

ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"
GUARD="${UZI_TMPDIR_GUARD_UNDER_TEST:-$ROOT/scripts/tmpdir-leak-guard.sh}"
# Portable template form (check:mktemp-portability): a full path with 6 X's, no -t.
TMP="$(mktemp -d "${TMPDIR:-/tmp}/uzi-tmpdir-guard-test.XXXXXX")"
# shellcheck disable=SC2329 # invoked by the EXIT trap below
cleanup() {
  chmod -R u+rwx "$TMP" 2>/dev/null || true
  rm -rf "$TMP"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

OUTER="$TMP/outer"
mkdir -p "$OUTER"

# The fake commands. `leave NAME MODE` creates NAME/data/x in its TMPDIR; MODE is
# none | created | removed (created and removed lines) | backslash (a created line whose
# test name carries JSON-escaped backslashes) | longer (created and removed
# lines for NAME plus one more character, which must NOT be attributed to NAME). `clean` leaves nothing. `fail RC`
# exits RC. `probe FILE` records the ledger path and the TMPDIR the command saw.
FAKE="$TMP/fake-tests"
cat > "$FAKE" <<'EOS'
#!/bin/sh
case "$1" in
  leave)
    mkdir -p "$TMPDIR/$2/data"
    : > "$TMPDIR/$2/data/x"
    case "$3" in
      created | removed)
        printf '{"entry":"%s","path":"%s/%s","event":"created","pid":1,"at":"t","file":"/w/fake.test.ts","test":"fake test name","site":[]}\n' "$2" "$TMPDIR" "$2" >> "$UZI_TMPDIR_GUARD_LEDGER"
        ;;
    esac
    case "$3" in
      removed)
        printf '{"entry":"%s","path":"%s/%s","event":"removed","pid":1,"at":"t"}\n' "$2" "$TMPDIR" "$2" >> "$UZI_TMPDIR_GUARD_LEDGER"
        ;;
      backslash)
        printf '{"entry":"%s","path":"%s/%s","event":"created","pid":1,"at":"t","file":"/w/bs.test.ts","test":"strips \\\\c and \\\\n","site":[]}\n' "$2" "$TMPDIR" "$2" >> "$UZI_TMPDIR_GUARD_LEDGER"
        ;;
      longer)
        printf '{"entry":"%sX","path":"%s/%sX","event":"created","pid":1,"at":"t","file":"/w/other.test.ts","test":"other","site":[]}\n' "$2" "$TMPDIR" "$2" >> "$UZI_TMPDIR_GUARD_LEDGER"
        printf '{"entry":"%sX","path":"%s/%sX","event":"removed","pid":1,"at":"t"}\n' "$2" "$TMPDIR" "$2" >> "$UZI_TMPDIR_GUARD_LEDGER"
        ;;
    esac
    exit 0
    ;;
  clean) exit 0 ;;
  fail) exit "$2" ;;
  probe)
    printf '%s\n%s\n' "$UZI_TMPDIR_GUARD_LEDGER" "$TMPDIR" > "$2"
    exit 0
    ;;
esac
exit 99
EOS
chmod +x "$FAKE"

cases=0
passed=0
rc=0
ERR="$TMP/stderr"

run_guard() {
  rc=0
  TMPDIR="$OUTER" "$GUARD" "$FAKE" "$@" > /dev/null 2> "$ERR" || rc=$?
}

# check NAME CONDITION...: tally one assertion.
check() {
  name="$1"
  shift
  cases=$((cases + 1))
  if "$@"; then
    passed=$((passed + 1))
  else
    echo "FAIL: $name" >&2
    echo "--- guard stderr ---" >&2
    cat "$ERR" >&2
    echo "--------------------" >&2
  fi
}
rc_is() { [ "$rc" -eq "$1" ]; }
err_has() { grep -qF -- "$1" "$ERR"; }
err_lacks() { ! grep -qF -- "$1" "$ERR"; }
err_line() { grep -qxF -- "$1" "$ERR"; }
outer_empty() { [ -z "$(ls -A "$OUTER")" ]; }

# a. created line only: attribution, honest verdict, listing.
run_guard leave uzi-agent-test-AAAAAA created
check "a: rc=1" rc_is 1
check "a: file shown" err_has "/w/fake.test.ts"
check "a: test shown" err_has "fake test name"
check "a: verdict" err_has "no successful cleanup recorded"
check "a: listing" err_has "uzi-agent-test-AAAAAA/data/x"
check "a: listing is relative to scratch" err_line "      uzi-agent-test-AAAAAA/data/x"
check "a: no recreated verdict" err_lacks "cleanup ran; the directory was recreated afterwards"
check "a: no missing-creator verdict" err_lacks "no creator recorded in the ledger"
check "a: scratch and ledger removed" outer_empty

# b. created + removed, dir still present.
run_guard leave uzi-agent-test-BBBBBB removed
check "b: rc=1" rc_is 1
check "b: verdict" err_has "cleanup ran; the directory was recreated afterwards"
check "b: no created-only verdict" err_lacks "no successful cleanup recorded"
check "b: scratch and ledger removed" outer_empty

# c. no ledger lines at all.
run_guard leave uzi-agent-test-CCCCCC none
check "c: rc=1" rc_is 1
check "c: verdict" err_has "no creator recorded in the ledger"
check "c: no other verdict" err_lacks "cleanup ran; the directory was recreated afterwards"
check "c: scratch and ledger removed" outer_empty

# g. a ledger entry whose name merely starts with the leftover's name is not its creator.
run_guard leave uzi-agent-test-GGGGGG longer
check "g: rc=1" rc_is 1
check "g: verdict" err_has "no creator recorded in the ledger"
check "g: other entry not attributed" err_lacks "/w/other.test.ts"
check "g: scratch and ledger removed" outer_empty

# h. backslashes in a ledger line print verbatim (an echo under dash would eat `\c`).
run_guard leave uzi-agent-test-HHHHHH backslash
check "h: rc=1" rc_is 1
check "h: backslashes verbatim" err_has '"test":"strips \\c and \\n"'
check "h: line not truncated" err_has 'and \\n","site":[]}'
check "h: scratch and ledger removed" outer_empty

# d. clean command.
run_guard clean
check "d: rc=0" rc_is 0
check "d: scratch and ledger removed" outer_empty

# i. the tool caches are tolerated under their exact names: tsx's pipe directory, its compile
# cache (a separate directory since tsx 4.23.16) and npm's. Another uid's name is a leftover.
uid="$(id -u)"
for cache in "tsx-$uid" "tsx-cache-$uid" node-compile-cache; do
  run_guard leave "$cache" none
  check "i: $cache: rc=0" rc_is 0
  check "i: $cache: not reported" err_lacks "$cache"
  check "i: $cache: scratch and ledger removed" outer_empty
done
run_guard leave "tsx-cache-${uid}0" none
check "i: other tsx-cache name: rc=1" rc_is 1
check "i: other tsx-cache name: reported" err_line "  tsx-cache-${uid}0"

# e. failing command keeps its own status.
run_guard fail 7
check "e: rc=7" rc_is 7
check "e: scratch and ledger removed" outer_empty

# f. the ledger variable reaches the command and lives outside the scratch TMPDIR.
SEEN="$TMP/seen"
run_guard probe "$SEEN"
seen_ledger="$(sed -n 1p "$SEEN")"
seen_tmpdir="$(sed -n 2p "$SEEN")"
check "f: rc=0" rc_is 0
check "f: ledger var set" test -n "$seen_ledger"
check "f: ledger outside scratch" test "${seen_ledger#"$seen_tmpdir"/}" = "$seen_ledger"

# A macOS caller commonly ends TMPDIR with a slash. The command must see the same
# spelling as path.join, while the scratch and ledger still live under our parent's
# physical path (the guard resolves symlinks such as macOS's /var).
rc=0
TMPDIR="$OUTER///" "$GUARD" "$FAKE" probe "$SEEN" > /dev/null 2> "$ERR" || rc=$?
seen_ledger="$(sed -n 1p "$SEEN")"
seen_tmpdir="$(sed -n 2p "$SEEN")"
normalized_outer="$(cd "$OUTER" && pwd -P)"
check "trailing slash: rc=0" rc_is 0
check "trailing slash: normalized scratch spelling" test "${seen_tmpdir#"$normalized_outer"/}" != "$seen_tmpdir"
check "trailing slash: normalized ledger spelling" test "${seen_ledger#"$normalized_outer"/}" != "$seen_ledger"
no_double_slash() { case "$1" in *//*) return 1 ;; *) return 0 ;; esac; }
check "trailing slash: scratch has no double slash" no_double_slash "$seen_tmpdir"
check "trailing slash: ledger has no double slash" no_double_slash "$seen_ledger"
check "trailing slash: scratch and ledger removed" outer_empty

# A TMPDIR reached through a symlink: the command sees the physical path, with no
# symlinked component, and the scratch and ledger still live (and are removed) there (#1912).
LINKED="$TMP/linked"
ln -s "$OUTER" "$LINKED"
physical_outer="$(cd "$OUTER" && pwd -P)"
rc=0
TMPDIR="$LINKED" "$GUARD" "$FAKE" probe "$SEEN" > /dev/null 2> "$ERR" || rc=$?
seen_ledger="$(sed -n 1p "$SEEN")"
seen_tmpdir="$(sed -n 2p "$SEEN")"
check "symlinked TMPDIR: rc=0" rc_is 0
check "symlinked TMPDIR: scratch under the physical parent" test "${seen_tmpdir#"$physical_outer"/uzi-tmpdir-guard.}" != "$seen_tmpdir"
check "symlinked TMPDIR: ledger under the physical parent" test "${seen_ledger#"$physical_outer"/uzi-tmpdir-guard-ledger.}" != "$seen_ledger"
# Compare with the slash-normalized spelling ($TMPDIR may end in a slash), or the
# prefix test is vacuous.
linked_spelled="$(printf '%s' "$LINKED" | tr -s '/')"
check "symlinked TMPDIR: no symlinked spelling" test "${seen_tmpdir#"$linked_spelled"/}" = "$seen_tmpdir"
check "symlinked TMPDIR: scratch and ledger removed" outer_empty

# A TMPDIR that does not exist fails closed: exit 2, the command never runs, nothing is created.
rm -f "$SEEN"
rc=0
TMPDIR="$TMP/no-such-dir" "$GUARD" "$FAKE" probe "$SEEN" > /dev/null 2> "$ERR" || rc=$?
check "missing TMPDIR: rc=2" rc_is 2
check "missing TMPDIR: named" err_has "cannot resolve TMPDIR"
check "missing TMPDIR: command not run" test ! -e "$SEEN"
check "missing TMPDIR: nothing created" outer_empty

# Prove the root-only spelling without creating anything at the filesystem root.
FAKEBIN="$TMP/root-bin"
mkdir -p "$FAKEBIN"
REAL_MKTEMP="$(command -v mktemp)"
cat > "$FAKEBIN/mktemp" <<'EOS'
#!/bin/sh
if [ "$1" = -d ]; then
  case "$2" in /uzi-tmpdir-guard.XXXXXX) ;; *) exit 42 ;; esac
  exec "$REAL_MKTEMP" -d "$ROOT_PROBE_PARENT/${2##*/}"
fi
case "$1" in /uzi-tmpdir-guard-ledger.XXXXXX) ;; *) exit 42 ;; esac
exec "$REAL_MKTEMP" "$ROOT_PROBE_PARENT/${1##*/}"
EOS
chmod +x "$FAKEBIN/mktemp"
rc=0
TMPDIR=/ REAL_MKTEMP="$REAL_MKTEMP" ROOT_PROBE_PARENT="$OUTER" PATH="$FAKEBIN:$PATH" \
  "$GUARD" "$FAKE" clean > /dev/null 2> "$ERR" || rc=$?
check "root-only TMPDIR: single-slash template is valid" rc_is 0
check "root-only TMPDIR: owned scratch and ledger removed" outer_empty

echo "cases=$cases passed=$passed"
if [ "$cases" -eq 0 ] || [ "$passed" -ne "$cases" ]; then
  exit 1
fi
