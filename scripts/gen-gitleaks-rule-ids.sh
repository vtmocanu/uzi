#!/usr/bin/env bash
# Regenerate agent/src/gitleaks-rule-ids.ts: the vendored list of the rule ids in the pinned
# gitleaks release's DEFAULT ruleset (issue #4918).
#
# WHY A VENDORED LIST: the worker's remediation-hold evidence names the gitleaks rule that fired,
# but a rule id in a finding comes from the scanner's report. Only an id that is in this list (or
# one of the two exact-value rule ids the worker itself emits) may reach a feed line or a park
# record; an unknown id drops the whole finding record. A STALE list therefore only ever DROPS ids
# (the record is omitted), it can never admit one. agent/test/gitleaks-rule-ids.test.ts enforces
# that the list matches its recorded digest and that the three gitleaks pins (the two agent
# Dockerfiles and Taskfile.yml GITLEAKS_VERSION) agree with it, so a Renovate bump of the pins
# fails that test until this script is re-run.
#
# usage: scripts/gen-gitleaks-rule-ids.sh        (from any directory; set TMPDIR to a scratch dir)
#
# SOURCE, in order:
#   1. `go mod download -json github.com/zricethezav/gitleaks/v8@<pin>`: the module zip's go.sum
#      hash (`.Sum`) must equal the pinned module sum, then `config/gitleaks.toml` of that module
#      is read. GOSUMDB, GOFLAGS and the like are left exactly as the caller set them.
#   2. ONLY when that download is unavailable (no network, no proxy, no module cache, a checksum
#      database Go could not reach; subject to LIMIT below): the baked binary named by GITLEAKS_RULE_IDS_FALLBACK_BIN
#      (default /usr/local/bin/gitleaks). Its Go build info must carry exactly one `mod` row, the
#      pinned module path, version and sum, and no `=>` replacement (the identity check of
#      scripts/scan-secrets.sh); the config it embeds is read.
#      A download that SUCCEEDS with a different sum is a hard failure, never a fall back. A download
#      that FAILS exits non-zero as blocked, without reading the baked binary, when Go's output
#      (the whole stdout JSON and stderr) names a hash mismatch or a missing checksum-database entry
#      (`checksum mismatch`, `SECURITY ERROR`, `checksum missing from sumdb`), or names Go's module
#      verification step (`verifying ...`) without one of the transport shapes `dial tcp`,
#      `i/o timeout`, `TLS handshake timeout` or an HTTP 5xx with a reason phrase. So a
#      checksum-database answer that does not authenticate is blocked (subject to LIMIT below), and
#      so, failing closed, is
#      any checksum-database failure not recognised as unavailability (a reset connection, an EOF, a
#      429 or 403); GONOSUMDB or GOSUMDB=off is a safe workaround there, because step 1 checks the
#      pinned sum itself. Every other download failure falls back.
#      LIMIT: this is a text match, and Go embeds server-supplied text in some of these errors (the
#      rejected tree note, an HTTP reason phrase or response body), so whoever answers the
#      checksum-database requests can make a rejected answer read as unavailability and fall back.
#      That party can force the fall back anyway without forging text (by refusing the connection,
#      stalling the TLS handshake or answering 5xx), and the fall back output is pinned regardless:
#      it checks the same module sum, count and list digest, so it can only reproduce the vendored
#      list.
# Either way the `id` of every `[[rules]]` table is extracted (allowlist tables have none), every
# id must match ^[A-Za-z0-9._-]{1,64}$, the sorted unique list must hold the expected count and its
# sha256 (LF-joined, trailing LF) must equal the pinned digest. Otherwise this exits non-zero and
# writes nothing. Raising the pin means updating the constants below together with Dockerfile and
# Taskfile pins, and recording the new count and digest from a reviewed run.
set -euo pipefail

# The pin. Keep in step with the Taskfile.yml GITLEAKS_VERSION and both agent Dockerfiles.
PINNED_VERSION="v8.30.1"
PINNED_MODULE="github.com/zricethezav/gitleaks/v8"
PINNED_MODSUM="h1:PmEvCfVI7ti9dV3s5aMZUY7sS2GxRvG3yzih7E+cS3w="
# The expected result of that release's default ruleset.
PINNED_COUNT=222
PINNED_LIST_DIGEST="7cbb146198e7be99b0cbb104a5d9f40b76abd13e0f5c3d4fc6f36ca9d53d9386"

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dest="$root/agent/src/gitleaks-rule-ids.ts"
fallback_bin="${GITLEAKS_RULE_IDS_FALLBACK_BIN:-/usr/local/bin/gitleaks}"

work="$(mktemp -d "${TMPDIR:-/tmp}/gen-gitleaks-rule-ids.XXXXXX")" || {
  echo "gen-gitleaks-rule-ids: cannot create a scratch directory" >&2
  exit 2
}
cleanup() { rm -rf "$work"; }
trap cleanup EXIT

die() {
  echo "gen-gitleaks-rule-ids: $*" >&2
  exit 1
}

# The only lines of the config this script reads. The same filter runs over the module's
# gitleaks.toml and over the (binary) fallback executable, so both sources share one parser.
filter_config() {
  LC_ALL=C grep -a -E '^(title = "gitleaks config"|\[\[rules\]\]|id = "[A-Za-z0-9._-]{1,64}")$' "$1" || true
}

# Reads filtered lines on stdin, prints the `id` that opens each [[rules]] table, one per line.
# Exits non-zero when a table has no (valid) id or when no config title was seen.
extract_ids() {
  awk '
    /^title = "gitleaks config"$/ { started = 1; next }
    !started { next }
    /^\[\[rules\]\]$/ { tables++; want = 1; next }
    want && /^id = "/ {
      id = $0
      sub(/^id = "/, "", id)
      sub(/"$/, "", id)
      print id
      ids++
      want = 0
    }
    END { if (!started || tables == 0 || tables != ids) exit 1 }
  '
}

source_label=""
config_lines="$work/config-lines.txt"

if dl="$(cd "$work" && go mod download -json "$PINNED_MODULE@$PINNED_VERSION" 2>"$work/download.err")"; then
  sum="$(printf '%s\n' "$dl" | sed -n 's/^[[:space:]]*"Sum": "\([^"\\]*\)",\{0,1\}$/\1/p')"
  dir="$(printf '%s\n' "$dl" | sed -n 's/^[[:space:]]*"Dir": "\([^"\\]*\)",\{0,1\}$/\1/p')"
  [ "$sum" = "$PINNED_MODSUM" ] ||
    die "module sum mismatch for $PINNED_MODULE@$PINNED_VERSION: got '${sum:-none}', want '$PINNED_MODSUM'"
  if [ -z "$dir" ] || [ ! -r "$dir/config/gitleaks.toml" ]; then
    die "the downloaded module has no readable config/gitleaks.toml"
  fi
  filter_config "$dir/config/gitleaks.toml" >"$config_lines"
  source_label="go module $PINNED_MODULE@$PINNED_VERSION ($PINNED_MODSUM)"
else
  # `go mod download -json` reports a download failure in the JSON on stdout (`Error`) and exits on a
  # fatal verification failure on stderr; both channels are read.
  reason="$(printf '%s\n' "$dl" | sed -n 's/^[[:space:]]*"Error": "\(.*\)",\{0,1\}$/\1/p' | head -c 300)"
  [ -n "$reason" ] || reason="$(head -c 300 "$work/download.err" | tr '\n' ' ')"
  # A verification failure is not an unavailable download, and the baked binary must not stand in for
  # it: (1) the text names a hash mismatch or a missing checksum-database entry; (2) it names Go's
  # verification step (`verifying module: ...`, `verifying <mod>@<ver>: ...`) without a transport
  # shape, which fails closed on an unrecognised checksum-database failure. A text match over output
  # that can carry server-supplied detail: see LIMIT in the header.
  failure_text="$(printf '%s\n' "$dl"; head -c 65536 "$work/download.err")"
  if grep -q -E 'SECURITY ERROR|checksum mismatch|checksum missing from sumdb' <<<"$failure_text" ||
    { grep -q -F 'verifying ' <<<"$failure_text" &&
      ! grep -q -E 'dial tcp|i/o timeout|TLS handshake timeout|: 5[0-9][0-9] [A-Z]' <<<"$failure_text"; }; then
    die "blocked: go reported a module verification failure, or a checksum-database failure not recognised as unavailability, for $PINNED_MODULE@$PINNED_VERSION (${reason:-no detail}); not falling back to the baked binary, nothing was written"
  fi
  echo "gen-gitleaks-rule-ids: module download failed (${reason:-no detail}); trying the baked binary $fallback_bin" >&2
  [ -r "$fallback_bin" ] || die "fallback binary $fallback_bin is not readable"
  metadata="$(go version -m "$fallback_bin" 2>/dev/null)" ||
    die "cannot read the Go build info of $fallback_bin"
  printf '%s\n' "$metadata" | awk -v mod="$PINNED_MODULE" -v ver="$PINNED_VERSION" -v sum="$PINNED_MODSUM" '
    $1 == "mod" { modules++; if ($2 == mod && $3 == ver && $4 == sum) matched = 1 }
    $1 == "=>" { replaced = 1 }
    END { exit !(modules == 1 && matched && !replaced) }
  ' || die "$fallback_bin is not exactly $PINNED_MODULE $PINNED_VERSION $PINNED_MODSUM (or carries a replacement)"
  filter_config "$fallback_bin" >"$config_lines"
  source_label="baked binary $fallback_bin ($PINNED_MODULE $PINNED_VERSION, identity verified)"
fi

extract_ids <"$config_lines" >"$work/ids.raw" ||
  die "could not read a [[rules]] id for every rule table from the config"
LC_ALL=C sort -u "$work/ids.raw" >"$work/ids.txt"

if LC_ALL=C grep -q -v -E '^[A-Za-z0-9._-]{1,64}$' "$work/ids.txt"; then
  die "a rule id does not match ^[A-Za-z0-9._-]{1,64}\$"
fi
count="$(wc -l <"$work/ids.txt" | tr -d '[:space:]')"
[ "$count" = "$PINNED_COUNT" ] || die "expected $PINNED_COUNT rule ids, found $count"

if command -v sha256sum >/dev/null 2>&1; then
  digest="$(sha256sum "$work/ids.txt" | awk '{print $1}')"
else
  digest="$(shasum -a 256 "$work/ids.txt" | awk '{print $1}')"
fi
[ "$digest" = "$PINNED_LIST_DIGEST" ] ||
  die "rule id list digest mismatch: got '$digest', want '$PINNED_LIST_DIGEST'"

out="$work/gitleaks-rule-ids.ts"
{
  cat <<EOF
// GENERATED by scripts/gen-gitleaks-rule-ids.sh. Do not edit by hand.
//
// The rule ids of the pinned gitleaks release's default ruleset: the \`id\` of every \`[[rules]]\`
// table in config/gitleaks.toml of ${PINNED_MODULE} ${PINNED_VERSION}, read from the module
// itself or, when the module cannot be downloaded, from the identity-checked baked binary (the
// result must hash to the digest below either way).
//
// remediation-hold-evidence.ts admits a gitleaks rule id into a feed line or a park record only
// when it is in this set (or is one of the worker's own exact-value rule ids), so a STALE list can
// only drop ids, never admit one. Regenerate it whenever the gitleaks pin moves (Renovate moves the
// pins in agent/templates/base/Dockerfile, agent/templates/jvm/Dockerfile and Taskfile.yml
// GITLEAKS_VERSION together; agent/test/gitleaks-rule-ids.test.ts fails until this file is
// regenerated and the three pins agree with GITLEAKS_RULE_IDS_VERSION):
//
//   TMPDIR=<a scratch directory> scripts/gen-gitleaks-rule-ids.sh
//
// The generator verifies the module's sum, the id grammar, the count and the digest below before
// it writes anything.

/** The gitleaks release the ids were read from. */
export const GITLEAKS_RULE_IDS_VERSION = "${PINNED_VERSION}";

/** The go.sum hash of that release's module zip. */
export const GITLEAKS_MODULE_SUM = "${PINNED_MODSUM}";

/** sha256 of the sorted ids, LF-joined with a trailing LF (the test recomputes it). */
export const GITLEAKS_RULE_IDS_SHA256 = "${PINNED_LIST_DIGEST}";

/** The default ruleset's rule ids: sorted, unique, each matching ^[A-Za-z0-9._-]{1,64}\$. */
export const GITLEAKS_DEFAULT_RULE_IDS: ReadonlySet<string> = new Set([
EOF
  sed 's/^\(.*\)$/  "\1",/' "$work/ids.txt"
  echo "]);"
} >"$out"

cp "$out" "$dest.new" && mv -f "$dest.new" "$dest"
echo "gen-gitleaks-rule-ids: wrote $dest ($count rule ids, sha256 $digest) from $source_label"
