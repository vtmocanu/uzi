#!/bin/sh
# Assert the chart renders the api container's GOMEMLIMIT (issue #4910) as floor(0.9 x
# api.resources.limits.memory), in plain bytes, and ONLY when that is safe to derive. The
# second half of this script (cases (k) to (o)) asserts the api's disk-backed broker scratch,
# also issue #4910: the broker-scratch emptyDir and its mount, the three UZI_BROKER_SCRATCH_*
# variables derived from api.brokerScratch.sizeLimit, the 256Mi margin rule, the
# api.resources.limits.ephemeral-storage rule and the reserved keys. See "BROKER SCRATCH" below.
#
# usage: scripts/assert-api-memory-render.sh [chart-dir]
#
# WHY THIS EXISTS. The api Deployment derives GOMEMLIMIT from its container memory limit with
# a pure-template, never-failing quantity parser (uzi.quantityBytesOrEmpty in
# templates/_helpers.tpl). A parser slip, a 90% step that rounds the wrong way, an exponent
# that loops or fails the render, or a chart env entry that silently overrides an operator's
# api.config / api.secretEnv GOMEMLIMIT (an env entry takes precedence over envFrom) would all
# render and lint clean and surface only as a memory-limit OOM kill in production. Every
# property is asserted on the parsed render, with an EXACT value or the exact absence.
#
# EXPECTED VALUES are floor(0.9 x ceil(bytes)) computed OUTSIDE the chart, with exact
# rational arithmetic (Python fractions) over the Kubernetes quantity grammar, then written
# down here as literals. Nothing below recomputes a value the way the template does.
#
# SUPPORTED SPELLINGS (the helper's frozen grammar): a decimal number with an optional
# fractional part, then nothing, a binary suffix (Ki..Ei), a decimal suffix (n u m k M G T P
# E) or a decimal exponent e/E in [-9, 18]. Bytes are rounded UP, then capped at 2^62. Any
# other spelling gets NO derived GOMEMLIMIT and must NEVER fail the render; the operator sets
# api.config.GOMEMLIMIT. A derived value of 0 is not rendered either.
#
# BROKER SCRATCH. Unlike GOMEMLIMIT, the scratch variables are derived with a parser that must
# FAIL the render when it cannot read api.brokerScratch.sizeLimit (the budget cannot be derived
# without it), so a refusal is asserted by exit status AND by the exact message text: a render
# that fails for an unrelated reason must not pass a case. EXPECTED VALUES are literals from
# exact integer arithmetic done outside the chart: total = floor(sizeLimit / 2), per-request =
# min(1073741824, total), and the render is refused when sizeLimit - total < 268435456 (256Mi,
# which is sizeLimit >= 536870911 bytes, 512Mi at a whole Mi) or when a set
# limits.ephemeral-storage is below sizeLimit + 268435456. Only a missing (null) value is
# "unset": an empty string is an unsupported spelling. The render does NOT check that a set
# limit is at least requests.ephemeral-storage, which the Kubernetes API server rejects, so
# expect_ephemeral asserts it on every passing case that renders both: no case may pass with a
# request above its limit.
#
# OFFLINE, AND NON-VACUOUS. `helm template` against a temp copy of the chart with the CNPG
# subchart dependency stripped. Every absence is asserted on a render that provably has an
# api container with its other env entries, and (where the case sets one) the rendered
# limits.memory, so an absence cannot come from a selector that matched nothing. A render
# that must succeed but fails on the default values is a BROKEN INSTRUMENT (exit 2); a
# render that fails for a quantity under test is the property failing (exit 1), because
# "never fails the render" is the property.
#
# EXIT CODES (the assert-db-capacity-render.sh convention):
#     2 = the instrument is broken (helm/yq/chart missing, the default render failed, or an
#         expected key absent from a render that must have it)
#     1 = a property does not hold (wrong bytes, a derived value where none belongs, an
#         operator's value overridden, a render that failed)
#     0 = every property holds
set -eu

CDPATH=''
SCRIPT_DIR=$(cd -- "$(dirname -- "$0")" && pwd)
CHART_DIR="${1:-$SCRIPT_DIR/../deploy/chart}"

command -v helm >/dev/null 2>&1 || { echo "BROKEN: helm not on PATH" >&2; exit 2; }
command -v yq >/dev/null 2>&1 || { echo "BROKEN: yq (mikefarah v4) not on PATH" >&2; exit 2; }
[ -f "$CHART_DIR/Chart.yaml" ] || { echo "BROKEN: no Chart.yaml under $CHART_DIR" >&2; exit 2; }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT INT TERM

CHART="$WORK/chart"
cp -R "$CHART_DIR" "$CHART"
rm -f "$CHART/Chart.lock"
rm -rf "$CHART/charts"
awk '
  BEGIN { skip = 0 }
  /^dependencies:/ { skip = 1; next }
  skip && /^[^[:space:]-]/ { skip = 0 }
  skip { next }
  { print }
' "$CHART_DIR/Chart.yaml" > "$CHART/Chart.yaml"

fail=0
ok() { echo "OK: $1"; }
bad() { echo "FAIL: $1" >&2; fail=1; }

# helm_t [helm args...]: helm with a wall-clock bound where `timeout` exists, so a template
# loop on a hostile quantity fails the case instead of hanging the gate.
helm_t() {
  if command -v timeout >/dev/null 2>&1; then
    timeout 120 helm "$@" < /dev/null
  else
    helm "$@" < /dev/null
  fi
}

# render <out> <template> [helm args...]: 0 on success; on failure the stderr is in <out>.err.
render() {
  _out="$1"; _tpl="$2"; shift 2
  helm_t template uzi "$CHART" --namespace uzi --show-only "templates/$_tpl" "$@" > "$_out" 2> "$_out.err"
}

# gomemlimit <deployment-file>: every GOMEMLIMIT entry of the api container, comma-joined, as
# the value ("966367641") or "secret:<key>:optional" / "secret:<key>:required"; "ABSENT" when
# there is none.
gomemlimit() {
  _v=$(yq '[.spec.template.spec.containers[0].env[] | select(.name == "GOMEMLIMIT") | (.value // (.valueFrom.secretKeyRef | "secret:" + .key + (if .optional == true then ":optional" else ":required" end)))] | join(",")' "$1")
  case "$_v" in
    ''|'""') echo "ABSENT" ;;
    *) echo "$_v" ;;
  esac
}

# rendered_limit <deployment-file>: the rendered resources.limits.memory, or "ABSENT".
rendered_limit() {
  yq '.spec.template.spec.containers[0].resources.limits.memory // "ABSENT"' "$1"
}

# sanity <label> <deployment-file>: the render really is the api container with its other env
# entries, so "ABSENT" cannot come from a selector that matched nothing. Exit 2 if not.
sanity() {
  if [ "$(yq '.spec.template.spec.containers[0].name' "$2")" != "api" ] \
    || [ "$(yq '[.spec.template.spec.containers[0].env[] | select(.name == "DATABASE_URL")] | length' "$2")" != "1" ] \
    || [ "$(yq '[.spec.template.spec.containers[0].env[] | select(.name == "WORKER_DOCKER_ENABLED")] | length' "$2")" != "1" ]; then
    echo "BROKEN: $1: the render is not the api container with its DATABASE_URL and WORKER_DOCKER_ENABLED env entries (an absence check would be vacuous)" >&2
    exit 2
  fi
}

# expect_gomemlimit <label> <want> <want-limit> [helm args...]
#   <want>       the exact GOMEMLIMIT entry ("966367641", "secret:k:optional") or "ABSENT"
#   <want-limit> the exact rendered resources.limits.memory, "ABSENT" for none, or "-" to skip
expect_gomemlimit() {
  _label="$1"; _want="$2"; _wantlimit="$3"; shift 3
  if ! render "$WORK/d.yaml" api-deployment.yaml "$@"; then
    bad "$_label: the render FAILED (a quantity must never fail it): $(head -c 300 "$WORK/d.yaml.err")"
    return 0
  fi
  sanity "$_label" "$WORK/d.yaml"
  _got=$(gomemlimit "$WORK/d.yaml")
  _lim=$(rendered_limit "$WORK/d.yaml")
  if [ "$_wantlimit" != "-" ] && [ "$_lim" != "$_wantlimit" ]; then
    echo "BROKEN: $_label: limits.memory rendered '$_lim', expected '$_wantlimit' (the case did not set what it claims)" >&2
    exit 2
  fi
  if [ "$_got" = "$_want" ]; then
    ok "$_label -> $_got"
  else
    bad "$_label rendered GOMEMLIMIT '$_got', expected '$_want'"
  fi
}

# env_values <deployment-file> <name>: the value of every env entry of the api container with
# that name, comma-joined ("ABSENT" when there is none, so a duplicate shows as "a,b").
env_values() {
  _v=$(yq "[.spec.template.spec.containers[0].env[] | select(.name == \"$2\") | .value] | join(\",\")" "$1")
  case "$_v" in
    ''|'""') echo "ABSENT" ;;
    *) echo "$_v" ;;
  esac
}

# scratch_summary <deployment-file>: one line with everything the render says about the broker
# scratch, for an exact comparison:
#   size    the broker-scratch volume's emptyDir.sizeLimit ("ABSENT" when there is none)
#   keys    the emptyDir's keys, so NO medium (a memory-backed volume) and nothing else
#   dir/bytes/request   the three UZI_BROKER_SCRATCH_* env values
#   entries/types       how many of the three entries exist, and that every value is a string
#   mounts  every mount of the volume in EVERY container and init container
scratch_summary() {
  _size=$(yq '[.spec.template.spec.volumes[] | select(.name == "broker-scratch") | .emptyDir.sizeLimit] | join(",")' "$1")
  { [ -n "$_size" ] && [ "$_size" != '""' ]; } || _size="ABSENT"
  _keys=$(yq '[.spec.template.spec.volumes[] | select(.name == "broker-scratch") | .emptyDir | keys | join("+")] | join(",")' "$1")
  _sel='select(.name == "UZI_BROKER_SCRATCH_DIR" or .name == "UZI_BROKER_SCRATCH_BYTES" or .name == "UZI_BROKER_SCRATCH_REQUEST_BYTES")'
  _entries=$(yq "[.spec.template.spec.containers[0].env[] | $_sel] | length" "$1")
  _types=$(yq "[.spec.template.spec.containers[0].env[] | $_sel | .value | tag] | unique | join(\",\")" "$1")
  # shellcheck disable=SC2016 # the single-quoted program is yq's; $c is a yq variable
  _mounts=$(yq '.spec.template.spec | ([.containers[] | .name as $c | (.volumeMounts // [])[] | select(.name == "broker-scratch") | $c + ":" + .mountPath] + [(.initContainers // [])[] | .name as $c | (.volumeMounts // [])[] | select(.name == "broker-scratch") | $c + ":" + .mountPath]) | join(",")' "$1")
  echo "size=$_size keys=$_keys dir=$(env_values "$1" UZI_BROKER_SCRATCH_DIR) bytes=$(env_values "$1" UZI_BROKER_SCRATCH_BYTES) request=$(env_values "$1" UZI_BROKER_SCRATCH_REQUEST_BYTES) entries=$_entries types=$_types mounts=$_mounts"
}

# expect_scratch <label> <want-size> <want-total> <want-request> [helm args...]
#   <want-size>     the exact rendered emptyDir.sizeLimit
#   <want-total>    the exact UZI_BROKER_SCRATCH_BYTES
#   <want-request>  the exact UZI_BROKER_SCRATCH_REQUEST_BYTES
# The volume is disk-backed (its only key is sizeLimit), mounted at the path in the api
# container and nowhere else, and the directory variable is the mount path.
expect_scratch() {
  _label="$1"; _wsize="$2"; _wtotal="$3"; _wreq="$4"; shift 4
  if ! render "$WORK/s.yaml" api-deployment.yaml "$@"; then
    bad "$_label: the render FAILED: $(head -c 300 "$WORK/s.yaml.err")"
    return 0
  fi
  sanity "$_label" "$WORK/s.yaml"
  _got=$(scratch_summary "$WORK/s.yaml")
  _want="size=$_wsize keys=sizeLimit dir=/var/lib/uzi/broker-scratch bytes=$_wtotal request=$_wreq entries=3 types=!!str mounts=api:/var/lib/uzi/broker-scratch"
  if [ "$_got" = "$_want" ]; then
    ok "$_label -> $_got"
  else
    bad "$_label rendered '$_got', expected '$_want'"
  fi
}

# qbytes <quantity>: the byte count of a quantity written as a number with an optional Ki, Mi,
# Gi, k, M or G suffix (the spellings the passing cases below use), or "?" for anything else.
# Plain awk, independent of the chart's parser: it only compares a rendered request with a
# rendered limit.
qbytes() {
  awk -v q="$1" 'BEGIN {
    n = q; m = 1
    if (match(q, /(Ki|Mi|Gi|k|M|G)$/)) {
      s = substr(q, RSTART); n = substr(q, 1, RSTART - 1)
      m = (s == "Ki") ? 1024 : (s == "Mi") ? 1048576 : (s == "Gi") ? 1073741824 : (s == "k") ? 1000 : (s == "M") ? 1000000 : 1000000000
    }
    if (n !~ /^[0-9]+(\.[0-9]+)?$/) { print "?"; exit }
    printf "%.0f\n", n * m
  }'
}

# expect_ephemeral <label> <want-request> <want-limit> [helm args...]: the render SUCCEEDS and
# the api container's requests.ephemeral-storage / limits.ephemeral-storage are exactly these
# ("ABSENT" for none). When both are rendered, the request must also not be above the limit:
# the render does not check that, but the Kubernetes API server rejects such a container, so a
# case that passes with request > limit would present an unappliable manifest as valid.
expect_ephemeral() {
  _label="$1"; _wreq="$2"; _wlim="$3"; shift 3
  if ! render "$WORK/e.yaml" api-deployment.yaml "$@"; then
    bad "$_label: the render FAILED: $(head -c 300 "$WORK/e.yaml.err")"
    return 0
  fi
  sanity "$_label" "$WORK/e.yaml"
  _rreq=$(yq '.spec.template.spec.containers[0].resources.requests["ephemeral-storage"] // "ABSENT"' "$WORK/e.yaml")
  _rlim=$(yq '.spec.template.spec.containers[0].resources.limits["ephemeral-storage"] // "ABSENT"' "$WORK/e.yaml")
  _got="request=$_rreq limit=$_rlim"
  if [ "$_got" != "request=$_wreq limit=$_wlim" ]; then
    bad "$_label rendered '$_got', expected 'request=$_wreq limit=$_wlim'"
    return 0
  fi
  if [ "$_rreq" != ABSENT ] && [ "$_rlim" != ABSENT ]; then
    _rb=$(qbytes "$_rreq"); _lb=$(qbytes "$_rlim")
    if [ "$_rb" = "?" ] || [ "$_lb" = "?" ]; then
      echo "BROKEN: $_label: qbytes cannot read request '$_rreq' or limit '$_rlim' (the request <= limit assertion would be vacuous)" >&2
      exit 2
    fi
    if [ "$_rb" -gt "$_lb" ]; then
      bad "$_label: requests.ephemeral-storage $_rreq ($_rb bytes) is above limits.ephemeral-storage $_rlim ($_lb bytes): the Kubernetes API server rejects this manifest"
      return 0
    fi
  fi
  ok "$_label -> $_got"
}

# expect_refused <label> <want-message> [helm args...]: the render FAILS, and its error carries
# <want-message> verbatim, so a render that fails for an unrelated reason does not pass the case.
expect_refused() {
  _label="$1"; _msg="$2"; shift 2
  if render "$WORK/r.yaml" api-deployment.yaml "$@"; then
    bad "$_label: the render SUCCEEDED, expected it to fail with: $_msg"
    return 0
  fi
  if grep -F -q -- "$_msg" "$WORK/r.yaml.err"; then
    ok "$_label -> refused: $_msg"
  else
    bad "$_label: the render failed WITHOUT the expected message '$_msg': $(head -c 300 "$WORK/r.yaml.err")"
  fi
}

# --- (a) default values: the chart's 6Gi limit derives 5798205849, and only the Deployment has it
# 6Gi is 6442450944 bytes; 0.9 x that is 5798205849.6, floored to 5798205849. The 1Gi cases
# below (966367641) pass the limit explicitly, so they stay pinned whatever the default is.
render "$WORK/default.yaml" api-deployment.yaml || {
  echo "BROKEN: the default api-deployment render failed" >&2
  cat "$WORK/default.yaml.err" >&2
  exit 2
}
sanity "(a) default" "$WORK/default.yaml"
expect_gomemlimit "(a) default values (limits.memory 6Gi)" 5798205849 6Gi
render "$WORK/cm.yaml" api-configmap.yaml || {
  echo "BROKEN: the default api-configmap render failed" >&2
  cat "$WORK/cm.yaml.err" >&2
  exit 2
}
if [ "$(yq '.data | length' "$WORK/cm.yaml")" -lt 1 ]; then
  echo "BROKEN: the default api ConfigMap has no data (the absence check would be vacuous)" >&2
  exit 2
fi
if [ "$(yq '.data.GOMEMLIMIT // "ABSENT"' "$WORK/cm.yaml")" = "ABSENT" ]; then
  ok "(a) the derived value is a Deployment env entry, not an api ConfigMap key"
else
  bad "(a) the api ConfigMap carries GOMEMLIMIT by default"
fi

# --- (b) every supported spelling, as a string: floor(0.9 x bytes rounded up) -----------------
# 1500m is 1.5 bytes, rounded up to 2, so 1; 1Ei is 2^60 bytes; the 25-digit fraction rounds
# 1 GiB up by one byte; 007Gi has leading zeros; 123456789u is 123.456789 bytes, rounded up
# to 124.
while read -r spelling want; do
  [ -n "$spelling" ] || continue
  expect_gomemlimit "(b) limits.memory $spelling" "$want" "$spelling" \
    --set-string "api.resources.limits.memory=$spelling"
done <<'EOF'
1Gi 966367641
1073741824 966367641
1.5Gi 1449551462
1G 900000000
1e9 900000000
1500m 1
1Ei 1037629354146162278
0.5Gi 483183820
500Mi 471859200
1.0000000000000000000000001Gi 966367642
1073741824.5 966367642
1E 900000000000000000
1e18 900000000000000000
1E3 900
1e+3 900
1.5e3 1350
10000000000e-9 9
12E-1 1
1000000000e00000000000000000000009 900000000000000000
007Gi 6764573491
123456789u 111
4611686018427387903 4150517416584649112
EOF

# --- (c) the 2^62 cap: anything at or above it derives floor(0.9 x 2^62) -------------------------
# Includes integer parts of 19 digits at and above 2^62, one of 20 digits (past int64), an
# exponent that pushes a short mantissa past it (99999e18), 2^62 - 0.5 (rounds up to exactly
# 2^62) and 2^62 + 0.5 (rounds up past it, so the cap must apply AFTER the round-up).
for spelling in 8Ei 5E 4611686018427387904 4611686018427387905 9223372036854775808 \
  10000000000000000000 18446744073709551616 99999e18 4611686018427387903.5 \
  4611686018427387904.5 99999999999999999999999Gi; do
  expect_gomemlimit "(c) limits.memory $spelling (capped at 2^62)" 4150517416584649113 "$spelling" \
    --set-string "api.resources.limits.memory=$spelling"
done

# --- (d) a spelling outside the frozen grammar: no entry, and the render SUCCEEDS ----------------
# 1GiB and 1gi are refused by Kubernetes itself; 1e999, 1e19 and 1e-10 are outside the exponent
# range [-9, 18] (1e999 must be refused by its text, with no loop); .5Gi and 5.Gi are
# Kubernetes-valid but outside the helper's grammar. The limit is still rendered verbatim.
# The two 23-digit exponents sit on a 1e9 mantissa on purpose: an exponent misread as a small
# one would show up as a derived value instead of ABSENT.
for spelling in 1GiB 1e999 1e19 1e-10 1gi -1Gi .5Gi 5.Gi garbage 1e E5 Ki 1.5.5Gi 0x10 \
  1000000000e99999999999999999999999 1000000000e-99999999999999999999999; do
  expect_gomemlimit "(d) unsupported limits.memory $spelling" ABSENT "$spelling" \
    --set-string "api.resources.limits.memory=$spelling"
done
# A 5000-digit mantissa is bounded too: it is a valid number and is capped.
_long=$(awk 'BEGIN { s = ""; for (i = 0; i < 5000; i++) s = s "9"; print s "Ei" }')
expect_gomemlimit "(d) a 5000-digit mantissa is capped, not looped on" 4150517416584649113 "$_long" \
  --set-string "api.resources.limits.memory=$_long"

# --- (e) a derived value of 0 is not rendered (GOMEMLIMIT=0 is a zero-byte soft limit) ----------
for spelling in 0 1 1m 1e-9 0Gi; do
  expect_gomemlimit "(e) limits.memory $spelling derives 0, so no entry" ABSENT "$spelling" \
    --set-string "api.resources.limits.memory=$spelling"
done

# --- (f) typed numbers: --set gives an int64, a values-file number a float64 --------------------
expect_gomemlimit "(f) --set limits.memory=1073741824 (int64)" 966367641 1073741824 \
  --set api.resources.limits.memory=1073741824
expect_gomemlimit "(f) --set limits.memory=0 (int64, no limit)" ABSENT 0 \
  --set api.resources.limits.memory=0
#
# The values-file cases below are only the float64 path if Helm hands the template a float64
# (toYaml renders 1073741824 the same either way, so the Deployment cannot show it). Prove the
# type on a scratch chart first; printf "%v" of that float64 is 1.073741824e+09, which the
# helper reads through its exponent form.
mkdir -p "$WORK/kind/templates"
printf 'apiVersion: v2\nname: kind\nversion: 0.1.0\n' > "$WORK/kind/Chart.yaml"
printf 'kind: {{ kindOf .Values.api.resources.limits.memory }}\n' > "$WORK/kind/templates/kind.yaml"
printf 'api:\n  resources:\n    limits:\n      memory: 1073741824\n' > "$WORK/v-float.yaml"
if [ "$(helm_t template kind "$WORK/kind" -f "$WORK/v-float.yaml" 2>/dev/null | yq '.kind')" != "float64" ]; then
  echo "BROKEN: a values-file number no longer reaches the template as a float64 (the float64 cases below would not test that path)" >&2
  exit 2
fi
expect_gomemlimit "(f) values file limits.memory: 1073741824 (float64)" 966367641 1073741824 \
  -f "$WORK/v-float.yaml"
printf 'api:\n  resources:\n    limits:\n      memory: 1e9\n' > "$WORK/v-exp.yaml"
expect_gomemlimit "(f) values file limits.memory: 1e9 (float64)" 900000000 1000000000 \
  -f "$WORK/v-exp.yaml"
printf 'api:\n  resources:\n    limits:\n      memory: 1e19\n' > "$WORK/v-big.yaml"
expect_gomemlimit "(f) values file limits.memory: 1e19 (float64, exponent 19)" ABSENT 10000000000000000000 \
  -f "$WORK/v-big.yaml"

# --- (g) no limits.memory: no entry ----------------------------------------------------------------
expect_gomemlimit "(g) limits.memory removed" ABSENT ABSENT \
  --set api.resources.limits.memory=null
expect_gomemlimit "(g) limits removed" ABSENT ABSENT \
  --set api.resources.limits=null

# --- (h) api.config.GOMEMLIMIT: no derived entry, and the operator's value reaches the ConfigMap --
expect_gomemlimit "(h) api.config.GOMEMLIMIT set" ABSENT 6Gi \
  --set-string api.config.GOMEMLIMIT=500MiB
if ! render "$WORK/cfg.yaml" api-configmap.yaml --set-string api.config.GOMEMLIMIT=500MiB; then
  echo "BROKEN: the api.config.GOMEMLIMIT api-configmap render failed" >&2
  cat "$WORK/cfg.yaml.err" >&2
  exit 2
fi
if [ "$(yq '.data.GOMEMLIMIT // "ABSENT"' "$WORK/cfg.yaml")" = "500MiB" ]; then
  ok "(h) the operator's api.config.GOMEMLIMIT reaches the api ConfigMap as 500MiB"
else
  bad "(h) the api ConfigMap does not carry the operator's GOMEMLIMIT 500MiB"
fi
# An api.config GOMEMLIMIT also suppresses the entry for an unsupported limit (nothing to derive).
expect_gomemlimit "(h) api.config.GOMEMLIMIT with an unsupported limit" ABSENT 1GiB \
  --set-string api.config.GOMEMLIMIT=500MiB --set-string api.resources.limits.memory=1GiB

# --- (i) api.secretEnv.GOMEMLIMIT: only the secretKeyRef entry (optional: true) -----------------
expect_gomemlimit "(i) api.secretEnv.GOMEMLIMIT set" "secret:gomemlimit-key:optional" 6Gi \
  --set-string api.secretEnv.GOMEMLIMIT=gomemlimit-key
expect_gomemlimit "(i) api.secretEnv.GOMEMLIMIT with a 2Gi limit" "secret:gomemlimit-key:optional" 2Gi \
  --set-string api.secretEnv.GOMEMLIMIT=gomemlimit-key --set-string api.resources.limits.memory=2Gi
expect_gomemlimit "(i) api.config and api.secretEnv both set" "secret:gomemlimit-key:optional" 6Gi \
  --set-string api.secretEnv.GOMEMLIMIT=gomemlimit-key --set-string api.config.GOMEMLIMIT=500MiB

# --- (j) a different limit changes the derived value (the value is not a constant) --------------
expect_gomemlimit "(j) limits.memory 2Gi" 1932735283 2Gi --set-string api.resources.limits.memory=2Gi

# =============================== BROKER SCRATCH (issue #4910) ================================

# --- (k) default values: a 2Gi disk-backed emptyDir, mounted only in the api container -----------
# The totals are 50% of 2Gi = 1073741824, and min(1 GiB, 1073741824) = 1073741824; the request
# for ephemeral storage is the chart's 2560Mi (2Gi + 512Mi) and no limit is set.
expect_scratch "(k) default values (sizeLimit 2Gi)" 2Gi 1073741824 1073741824
expect_ephemeral "(k) default values: requests.ephemeral-storage 2560Mi, no limit" 2560Mi ABSENT
# The three variables are Deployment env entries, never ConfigMap keys, and no env name repeats.
if [ "$(yq '[.data | keys | .[] | select(. == "UZI_BROKER_SCRATCH_DIR" or . == "UZI_BROKER_SCRATCH_BYTES" or . == "UZI_BROKER_SCRATCH_REQUEST_BYTES")] | length' "$WORK/cm.yaml")" = "0" ]; then
  ok "(k) the broker scratch variables are Deployment env entries, not api ConfigMap keys"
else
  bad "(k) the api ConfigMap carries a UZI_BROKER_SCRATCH_* key"
fi
if [ "$(yq '.spec.template.spec.containers[0].env | ([.[].name] | length) - ([.[].name] | unique | length)' "$WORK/default.yaml")" = "0" ]; then
  ok "(k) no env name repeats on the api container"
else
  bad "(k) an env name repeats on the api container"
fi

# --- (l) sizeLimit derives the totals: floor(b / 2), and min(1073741824, total) ----------------
# 4Gi and 3Gi cap the request at 1 GiB; 2049Mi is the first Mi above the cap (total 1074266112
# > 1073741824) and 2047Mi the last below it (total = request = 1073217536); 1Gi gives
# request = total. 512Mi has a margin of exactly 256Mi; 536870911 is the smallest byte count
# that passes (total 268435455, margin 268435456). 1073741825 is odd, so floor(b / 2) drops half
# a byte. A plain byte count and the other spellings are the same grammar as GOMEMLIMIT's.
while read -r spelling want_total want_request; do
  [ -n "$spelling" ] || continue
  expect_scratch "(l) sizeLimit $spelling" "$spelling" "$want_total" "$want_request" \
    --set-string "api.brokerScratch.sizeLimit=$spelling"
done <<'EOF'
2Gi 1073741824 1073741824
4Gi 2147483648 1073741824
3Gi 1610612736 1073741824
1Gi 536870912 536870912
2047Mi 1073217536 1073217536
2049Mi 1074266112 1073741824
512Mi 268435456 268435456
536870911 268435455 268435455
1073741825 536870912 536870912
2147483648 1073741824 1073741824
1000M 500000000 500000000
EOF
# A typed number (--set gives an int64) renders as its byte count; a values-file number is a
# float64 that prints as 2.147483648e+09 in a template, so it too renders as the byte count.
expect_scratch "(l) --set sizeLimit=2147483648 (int64)" 2147483648 1073741824 1073741824 \
  --set api.brokerScratch.sizeLimit=2147483648
printf 'api:\n  brokerScratch:\n    sizeLimit: 2147483648\n' > "$WORK/v-scratch.yaml"
expect_scratch "(l) values file sizeLimit: 2147483648 (float64)" 2147483648 1073741824 1073741824 \
  -f "$WORK/v-scratch.yaml"
# A removed (null) sizeLimit is "unset" and falls back to the 2Gi default.
expect_scratch "(l) sizeLimit removed (null) falls back to 2Gi" 2Gi 1073741824 1073741824 \
  --set api.brokerScratch.sizeLimit=null
expect_scratch "(l) api.brokerScratch removed (null) falls back to 2Gi" 2Gi 1073741824 1073741824 \
  --set api.brokerScratch=null

# --- (m) a sizeLimit that leaves less than 256Mi, or that cannot be parsed, fails the render ----
# 511Mi = 535822336 (total 267911168), one byte under the 536870911 boundary (total 268435455,
# margin 268435455), 0 and 1Mi. The message names the budget and the volume in bytes.
expect_refused "(m) sizeLimit 511Mi" \
  "api.brokerScratch.sizeLimit 511Mi leaves less than the 256Mi margin between the broker scratch budget (267911168 bytes, 50% of it) and the volume size (535822336 bytes)" \
  --set-string api.brokerScratch.sizeLimit=511Mi
expect_refused "(m) sizeLimit 536870910 (one byte under the boundary)" \
  "api.brokerScratch.sizeLimit 536870910 leaves less than the 256Mi margin between the broker scratch budget (268435455 bytes, 50% of it) and the volume size (536870910 bytes)" \
  --set-string api.brokerScratch.sizeLimit=536870910
expect_refused "(m) sizeLimit 0" \
  "api.brokerScratch.sizeLimit 0 leaves less than the 256Mi margin between the broker scratch budget (0 bytes, 50% of it) and the volume size (0 bytes)" \
  --set-string api.brokerScratch.sizeLimit=0
expect_refused "(m) sizeLimit 1Mi" \
  "api.brokerScratch.sizeLimit 1Mi leaves less than the 256Mi margin between the broker scratch budget (524288 bytes, 50% of it) and the volume size (1048576 bytes)" \
  --set-string api.brokerScratch.sizeLimit=1Mi
# Spellings outside the helper's frozen grammar (the same one GOMEMLIMIT uses), including the
# empty string (only a MISSING value is unset): the budget cannot be derived, so the render fails
# and asks for a supported spelling.
for spelling in 2GiB 2gi .5Gi garbage -2Gi 1e999 1e19 ''; do
  expect_refused "(m) unsupported sizeLimit '$spelling'" \
    "api.brokerScratch.sizeLimit \"$spelling\" is not a supported quantity spelling, so the broker scratch budget cannot be derived from it. Use a number with an optional binary suffix" \
    --set-string "api.brokerScratch.sizeLimit=$spelling"
done

# --- (n) api.resources.limits.ephemeral-storage, when set, must be >= sizeLimit + 256Mi ---------
# With the default 2Gi that is 2415919104 bytes: 2304Mi exactly passes and 2303Mi fails, in every
# spelling (2.25Gi, a plain byte count, a decimal 2500M); 2400M (2400000000) fails. With 4Gi it
# is 4563402752 = 4352Mi. A limit in a spelling the helper does not know fails too, so it cannot
# bypass the rule, as does an empty string (only a MISSING limit is unset) and a limit of 0.
#
# Every PASSING case here must also be one the Kubernetes API server accepts: the render does not
# check requests.ephemeral-storage <= limits.ephemeral-storage, so expect_ephemeral does. The
# default request is 2560Mi (2684354560 bytes), above the render's 2304Mi floor, so the passing
# cases are of two kinds. Limits at or above the default request need nothing else set (2560Mi
# is the smallest; 2.5Gi and 2684354560 are the same bytes in other spellings, 2700M and 3Gi are
# larger). The render's own boundary is pinned with the request lowered to 2304Mi alongside it.
for spelling in 2560Mi 2.5Gi 2684354560 2700M 3Gi; do
  expect_ephemeral "(n) limits.ephemeral-storage $spelling (sizeLimit 2Gi, default request)" 2560Mi "$spelling" \
    --set-string "api.resources.limits.ephemeral-storage=$spelling"
done
expect_ephemeral "(n) --set limits.ephemeral-storage=2684354560 (int64, default request)" 2560Mi 2684354560 \
  --set api.resources.limits.ephemeral-storage=2684354560
for spelling in 2304Mi 2.25Gi 2415919104 2500M; do
  expect_ephemeral "(n) limits.ephemeral-storage $spelling at the render boundary (sizeLimit 2Gi, request 2304Mi)" 2304Mi "$spelling" \
    --set-string api.resources.requests.ephemeral-storage=2304Mi \
    --set-string "api.resources.limits.ephemeral-storage=$spelling"
done
expect_ephemeral "(n) --set limits.ephemeral-storage=2415919104 at the render boundary (int64, request 2304Mi)" 2304Mi 2415919104 \
  --set-string api.resources.requests.ephemeral-storage=2304Mi \
  --set api.resources.limits.ephemeral-storage=2415919104
expect_ephemeral "(n) limits.ephemeral-storage 4352Mi (sizeLimit 4Gi, default request)" 2560Mi 4352Mi \
  --set-string api.brokerScratch.sizeLimit=4Gi --set-string api.resources.limits.ephemeral-storage=4352Mi
while read -r spelling need; do
  [ -n "$spelling" ] || continue
  expect_refused "(n) limits.ephemeral-storage $spelling (sizeLimit 2Gi)" \
    "api.resources.limits.ephemeral-storage $spelling is below api.brokerScratch.sizeLimit plus the 256Mi margin ($need bytes needed)" \
    --set-string "api.resources.limits.ephemeral-storage=$spelling"
done <<'EOF'
2303Mi 2415919104
2415919103 2415919104
2400M 2415919104
2Gi 2415919104
0 2415919104
EOF
expect_refused "(n) --set limits.ephemeral-storage=2415919103 (int64)" \
  "api.resources.limits.ephemeral-storage 2415919103 is below api.brokerScratch.sizeLimit plus the 256Mi margin (2415919104 bytes needed)" \
  --set api.resources.limits.ephemeral-storage=2415919103
expect_refused "(n) limits.ephemeral-storage 4351Mi (sizeLimit 4Gi)" \
  "api.resources.limits.ephemeral-storage 4351Mi is below api.brokerScratch.sizeLimit plus the 256Mi margin (4563402752 bytes needed)" \
  --set-string api.brokerScratch.sizeLimit=4Gi --set-string api.resources.limits.ephemeral-storage=4351Mi
for spelling in 3GiB 3gi .5Gi garbage 1e999 ''; do
  expect_refused "(n) unsupported limits.ephemeral-storage '$spelling'" \
    "api.resources.limits.ephemeral-storage \"$spelling\" is not a supported quantity spelling, so it cannot be checked against api.brokerScratch.sizeLimit plus the 256Mi margin" \
    --set-string "api.resources.limits.ephemeral-storage=$spelling"
done
# The two messages also carry what an operator needs to write a limit that applies: the example
# is a valid limit with the default request (2560Mi), and the request constraint is named.
expect_refused "(n) the unsupported-spelling message gives a valid example" \
  "or exponent, for example 3Gi" \
  --set-string api.resources.limits.ephemeral-storage=3GiB
expect_refused "(n) the below-floor message names the request constraint" \
  "A set limit must also be at least api.resources.requests.ephemeral-storage, which the Kubernetes API server enforces and this chart does not check: use the larger of the two (at least 2560Mi with the defaults; 3Gi works)" \
  --set-string api.resources.limits.ephemeral-storage=2303Mi

# --- (o) the three variables are reserved: any of them in api.config or api.secretEnv fails -----
# Whatever the value, because the chart's own env entry would override it: a container env entry
# takes precedence over envFrom (api.config), and the chart renders its entries after the
# api.secretEnv ones. The setting would look applied and not be.
for name in UZI_BROKER_SCRATCH_DIR UZI_BROKER_SCRATCH_BYTES UZI_BROKER_SCRATCH_REQUEST_BYTES; do
  for where in config secretEnv; do
    expect_refused "(o) api.$where.$name" \
      "Set $name through api.brokerScratch.sizeLimit, not api.$where" \
      --set-string "api.$where.$name=anything"
  done
done
expect_refused "(o) the api.config refusal says why" \
  "its env entries override api.config, so a value set here would look applied and not be" \
  --set-string "api.config.UZI_BROKER_SCRATCH_DIR=anything"
expect_refused "(o) the api.secretEnv refusal says why" \
  "its env entries render after api.secretEnv and win, so a value set here would look applied and not be" \
  --set-string "api.secretEnv.UZI_BROKER_SCRATCH_DIR=anything"
expect_refused "(o) api.config.UZI_BROKER_SCRATCH_BYTES with an empty value" \
  "Set UZI_BROKER_SCRATCH_BYTES through api.brokerScratch.sizeLimit, not api.config" \
  --set-string "api.config.UZI_BROKER_SCRATCH_BYTES="

if [ "$fail" -ne 0 ]; then
  echo "FAIL: the api GOMEMLIMIT or the api broker scratch is NOT rendered as documented" >&2
  exit 1
fi
echo "OK: the api GOMEMLIMIT is floor(0.9 x limits.memory) in bytes for every supported spelling, capped at 2^62, absent for an unsupported or absent limit, never fails the render, and never overrides api.config or api.secretEnv"
echo "OK: the api broker scratch is a disk-backed emptyDir mounted only in the api container, with UZI_BROKER_SCRATCH_{DIR,BYTES,REQUEST_BYTES} derived exactly from api.brokerScratch.sizeLimit; the render fails below the 256Mi margin, for an unparseable sizeLimit or ephemeral-storage limit, for a limit under sizeLimit + 256Mi, and for a reserved key in api.config or api.secretEnv; no passing case renders requests.ephemeral-storage above limits.ephemeral-storage"
