#!/bin/sh
# Hermetic contract tests for scripts/check-postgres-pin-parity.sh: synthetic compose
# workflow and store-it files prove 0 (parity), 1 (pin drift in digest or tag, or a
# floating postgres tag off the pin) and 2 (a pin missing, duplicated or malformed), so
# a gutted check cannot read green. Ends with the real repo files, which must agree.
set -eu

ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"
SUT="$ROOT/scripts/check-postgres-pin-parity.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
  echo "check-postgres-pin-parity.test.sh: FAIL: $*" >&2
  exit 1
}

A=5c855ad7b85e68e48a62f34662853f38b57c1c1d80f3a927ab58034fd6d31c5e
B=2d2b8998d31037bf721cfdf764d76ba74171b4fab3431b7f72c27c56ddbdf9e3
printf '%s="${%s:-postgres:18.7}"\n' PGIMAGE UZI_STORE_IT_PG_IMAGE > "$TMP/reset.sh"
printf '%s="${%s:-postgres:18.7}"\n' IMAGE UZI_STORE_IT_PG_IMAGE > "$TMP/reset-live.sh"
printf '%s\n' 'POSTGRES_TEST_IMAGE=postgres:18.7' > "$TMP/reset-test.sh"
printf '%s="${%s:-postgres:18.7}"\n' PGIMAGE UZI_ROLLUP_M0_PG_IMAGE > "$TMP/rollups.sh"

parity() {
  "$SUT" "$@" "$TMP/reset.sh" "$TMP/reset-live.sh" "$TMP/reset-test.sh" "$TMP/rollups.sh"
}

# check <case> <expected-rc> <compose image line> <ci image line> [<ci extra> [<store-it default>]]
check() {
  printf 'services:\n  db:\n%s\n' "$3" > "$TMP/$1.compose.yml"
  printf 'jobs:\n  t:\n    env:\n%s\n    steps:\n      - run: ./scripts/docker-pull-fallback.sh %s\n' \
    "$4" "${5:-postgres:18.7}" > "$TMP/$1.ci.yml"
  printf 'PGIMAGE="${UZI_STORE_IT_PG_IMAGE:-%s}"\n' "${6:-postgres:18.7}" > "$TMP/$1.storeit.sh"
  printf 'services:\n  db:\n    image: postgres:18.7@sha256:%s\n' "$A" > "$TMP/$1.deploy.yml"
  printf 'unrelated:\n  tag: "ignore-me"\ndatabase:\n  mode: simple\n  simple:\n    image:\n      repository: postgres\n      tag: "18.7@sha256:%s"\n' "$A" > "$TMP/$1.chart.yml"
  printf '  CDR_M3B_PG_IMAGE="${CDR_M3B_PG_IMAGE:-postgres:18.7@sha256:%s}"\n' "$A" > "$TMP/$1.server.sh"
  printf 'PG_IMAGE="${CDR_M3B_PG_IMAGE:-postgres:18.7@sha256:%s}"\n' "$A" > "$TMP/$1.lifecycle.sh"
  rc=0
  parity "$TMP/$1.compose.yml" "$TMP/$1.ci.yml" "$TMP/$1.storeit.sh" \
    "$TMP/$1.deploy.yml" "$TMP/$1.chart.yml" "$TMP/$1.server.sh" "$TMP/$1.lifecycle.sh" > "$TMP/$1.out" 2>&1 || rc=$?
  [ "$rc" = "$2" ] || fail "$1: exit $rc, want $2 ($(cat "$TMP/$1.out"))"
}

check same    0 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A"
check digest  1 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$B"
check tag     1 "    image: postgres:19@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A"
check nodig   2 "    image: postgres:18.7"           "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A"
check short   2 "    image: postgres:18.7@sha256:${A%?}" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A"
check hubci   2 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: postgres:18.7@sha256:$A"
check twice   2 "    image: postgres:18.7@sha256:$A
    image: postgres:18.7@sha256:$B" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A"

check extrac  2 "    image: postgres:18.7@sha256:$A
    image: postgres:19" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A"
check extraci 2 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A
      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:${A%?}"
check floatci 1 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A" postgres:18.8
check floatsi 1 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A" postgres:18.7 postgres:16
check notname 0 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A" my-postgres:9
check missing 2 "    image: postgres:18.7@sha256:$A" ""
check cidig   2 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7"
check cishort 2 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:abc"
check wrongdup 2 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A
      UZI_CI_PG_IMAGE: postgres:18.7@sha256:$A"

# Every newly covered site must reject drift, absence, duplication and malformed
# extraction. Mutate one site at a time so a missing check cannot pass vacuously.
for site in deploy.yml chart.yml server.sh lifecycle.sh; do
  for defect in drift tag missing duplicate malformed; do
    check extra 0 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A"
    cp "$TMP/extra.$site" "$TMP/original"
    case $defect in
      drift) awk -v old="$A" -v new="$B" '{ gsub(old,new); print }' "$TMP/original" > "$TMP/extra.$site"; want=1 ;;
      tag) awk '{ gsub(/18[.]7@/,"18.8@"); print }' "$TMP/original" > "$TMP/extra.$site"; want=1 ;;
      missing) : > "$TMP/extra.$site"; want=2 ;;
      duplicate) cat "$TMP/original" "$TMP/original" > "$TMP/extra.$site"; want=2 ;;
      malformed) awk -v old="$A" '{ gsub(old,"abc"); print }' "$TMP/original" > "$TMP/extra.$site"; want=2 ;;
    esac
    rc=0
    parity "$TMP/extra.compose.yml" "$TMP/extra.ci.yml" "$TMP/extra.storeit.sh" \
      "$TMP/extra.deploy.yml" "$TMP/extra.chart.yml" "$TMP/extra.server.sh" "$TMP/extra.lifecycle.sh" > "$TMP/extra.out" 2>&1 || rc=$?
    [ "$rc" = "$want" ] || fail "$site $defect: exit $rc, want $want ($(cat "$TMP/extra.out"))"
  done
done

for site in reset.sh reset-live.sh reset-test.sh rollups.sh; do
  cp "$TMP/$site" "$TMP/original"
  awk '{ sub(/postgres:18[.]7/, "postgres:18.8"); print }' "$TMP/original" > "$TMP/$site"
  check "${site%.sh}-drift" 1 "    image: postgres:18.7@sha256:$A" "      UZI_CI_PG_IMAGE: mirror.gcr.io/library/postgres:18.7@sha256:$A"
  cp "$TMP/original" "$TMP/$site"
done

rc=0
(cd "$ROOT" && "$SUT") > "$TMP/repo.out" 2>&1 || rc=$?
[ "$rc" = 0 ] || fail "repo: docker-compose.yml and ci.yml postgres pins differ ($(cat "$TMP/repo.out"))"

echo "check-postgres-pin-parity.test.sh: PASS (16 original + 24 drift/extraction cases + real files)"
