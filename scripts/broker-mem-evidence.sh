#!/usr/bin/env bash
# Broker memory evidence driver (issue #4910, milestone m5, D5 Stage 1: the broker-level cases).
#
# It builds the static evidence test binary for the candidate (this checkout) and for the base
# (6e8d7ab5d, the in-memory broker store), then runs the selected cases ONE AT A TIME, each in its
# own memory-limited container (--memory-limit, default 1g, with --memory-swap equal to it,
# GOMEMLIMIT at floor(90% of it), --network host), against fixtures that the host serves with git
# http-backend outside any container. The build step runs go vet with the tag first and stops on a
# vet error. Each case's scratch is a bind mount of a fresh empty host directory (see below). The
# harness is:
#
#   api/internal/pushbroker/memory_evidence_test.go   the case table (same file in both trees)
#   api/internal/memevidence/                         observer, child, fixtures, host driver
#
# Both are behind the brokermemevidence build tag, so they never touch a normal build, lint or
# dead-code run. A case does nothing unless UZI_BROKER_MEM_EVIDENCE=1 (the driver sets it).
#
# Usage:
#   scripts/broker-mem-evidence.sh [options]
#
#   --tree T         candidate (default), base or both. Both runs the candidate, then the base.
#   --cases REGEX    the cases to run: a regular expression over the case ids. Required unless
#                    --list or --build-only is given, so the full matrix is never run by accident.
#   --matrix         shorthand for --cases of the whole matrix (every id except smoke-*).
#   --smoke          shorthand for --cases of the smoke subset, plus live-O16 and selftest-oom.
#   --list           print the case table (id, group, path, fixtures) and exit.
#   --build-only     build the binaries and exit.
#   --skip-build     reuse the binaries from an earlier run (they must exist).
#   --dir DIR        the working directory (default <repo>/.uzi/scratch/bme, or $BME_DIR). It holds
#                    bin/, base-src/, fixtures/ (cached), logs/ and results-<tree>.jsonl.
#   --image REF      the container image (default: the api/Dockerfile runtime base, by digest; if it
#                    cannot be pulled, a local FROM scratch image named bme-static).
#   --memory-limit L the container's --memory: digits and an optional b, k, m or g (default 1g).
#                    --memory-swap is set equal to it (no swap), GOMEMLIMIT to floor(0.9 x L) in
#                    bytes. The observer checks memory.max, memory.swap.max and GOMEMLIMIT inside the
#                    container and invalidates the case on a mismatch; the limit, the swap and
#                    GOMEMLIMIT are in every record (config). Use --results-suffix to keep runs at
#                    different limits apart (for example --memory-limit 8g --results-suffix .8g).
#   --cpus N         the container's --cpus (default: unlimited), for a GOMAXPROCS sensitivity rerun.
#                    Recorded (config.cpus, runtime.cpu_max) and checked like the memory limit.
#   --scratch-scan   also walk the scratch from inside the cgroup (default off: the scratch peak is
#                    sampled from the host side of the bind mount, which costs the measured cgroup
#                    nothing). The in-cgroup walk touches dentries and inodes, which the gate metric
#                    counts as kernel memory, and spends the observer's CPU; its result is
#                    scratch.in_cgroup_scan in the record, with the longest walk in max_scan_ms.
#   --case-timeout D the limit for one container (default 40m).
#   --port N         the fixture server's port (default: a free one).
#   --results-suffix S  write results-<tree>S.jsonl instead of results-<tree>.jsonl, to keep
#                    exploratory and smoke runs out of the matrix results (for example .smoke).
#   -h, --help       this text.
#
# Scratch placement: for each case the driver creates a fresh, empty directory under
# <dir>/casetmp/<case>-<n>, bind-mounts it at /bme-scratch in the container, makes that the child's
# TMPDIR, and removes it afterwards. The broker scratch (os.MkdirTemp under TMPDIR) then sits on a
# plain host filesystem directory, like the production emptyDir, and not on the container's
# overlay. Page cache and slab for it still charge the container's cgroup. The container runs as
# the host user, so the driver can read and remove what the broker wrote. The record's
# scratch.placement, mount_fstype and mount_source say where the scratch really was.
#
# Scratch budget: the candidate runs on the broker's unconfigured default (total 2 GiB, request
# 1 GiB, api/internal/pushbroker/scratch.go), which is NOT the Helm chart's (total = request =
# 1 GiB at the default sizeLimit of 2Gi). scratch.budget in every record carries the budget the
# broker logged at boot, the chart's, and whether they differ.
#
# Results: one JSON line per case appended to <dir>/results-<tree>.jsonl (schema: the Record type
# in api/internal/memevidence/types.go). Every record carries the raw memory.peak, the anon and
# file-backed split at the sampled memory.current peak, memory.events (low, high, max, oom,
# oom_kill), pgscan and pgsteal, the Go allocated and live heap, the memory limit, swap and
# GOMEMLIMIT, the sha256 of the test binary, and whether its source was dirty (the base export
# always is: it carries the harness overlay). Before each case the driver deletes the refs the
# earlier cases pushed into its fixture repositories, and the record carries the ref counts the
# case started with (fixture_refs). Container logs are in <dir>/logs. Each container is named
# bme-<case>-<n> and removed by that exact name; nothing outside the bme- namespace is touched.
#
# Host rules (operator constraints of this run): one Go command and one measurement container at a
# time. This script runs them strictly in sequence and passes -p 1 to every Go build.
#
# Examples:
#   scripts/broker-mem-evidence.sh --tree both --cases '^(live-O16|smoke-held|smoke-term|smoke-mix-c|smoke-control|selftest-oom)$'
#   scripts/broker-mem-evidence.sh --tree candidate --cases '^live-O(16|32)$' --skip-build
#   scripts/broker-mem-evidence.sh --list
#
# The fixtures are built on first use and cached in <dir>/fixtures; the largest (Ccap, O256, the
# near-cap worker packs) take minutes and hundreds of MiB each. Delete <dir>/fixtures to rebuild.

set -euo pipefail

BASE_REV=6e8d7ab5d
MATRIX_RE='^(live|single|ceil|mix|control|selftest)-'
SMOKE_RE='^(smoke-|live-O16$|selftest-oom$)'

usage() { sed -n '2,/^set -euo/p' "${BASH_SOURCE[0]}" | sed '$d' | sed 's/^# \{0,1\}//'; }

die() {
	echo "broker-mem-evidence: $*" >&2
	exit 1
}

tree=candidate
cases=""
list=0
build_only=0
skip_build=0
dir="${BME_DIR:-}"
image=""
memory_limit=""
cpus=""
scratch_scan=0
case_timeout=""
port=""
results_suffix=""

while [[ $# -gt 0 ]]; do
	case "$1" in
	--tree) tree="${2:?--tree needs a value}"; shift 2 ;;
	--cases) cases="${2:?--cases needs a value}"; shift 2 ;;
	--matrix) cases="$MATRIX_RE"; shift ;;
	--smoke) cases="$SMOKE_RE"; shift ;;
	--list) list=1; shift ;;
	--build-only) build_only=1; shift ;;
	--skip-build) skip_build=1; shift ;;
	--dir) dir="${2:?--dir needs a value}"; shift 2 ;;
	--image) image="${2:?--image needs a value}"; shift 2 ;;
	--memory-limit) memory_limit="${2:?--memory-limit needs a value}"; shift 2 ;;
	--cpus) cpus="${2:?--cpus needs a value}"; shift 2 ;;
	--scratch-scan) scratch_scan=1; shift ;;
	--case-timeout) case_timeout="${2:?--case-timeout needs a value}"; shift 2 ;;
	--port) port="${2:?--port needs a value}"; shift 2 ;;
	--results-suffix) results_suffix="${2:?--results-suffix needs a value}"; shift 2 ;;
	-h | --help) usage; exit 0 ;;
	*) die "unknown option: $1 (see --help)" ;;
	esac
done

case "$tree" in
candidate | base | both) ;;
*) die "--tree must be candidate, base or both" ;;
esac
if [[ $list -eq 0 && $build_only -eq 0 && -z "$cases" ]]; then
	die "--cases REGEX is required (or --matrix, --smoke, --list, --build-only)"
fi

root=$(git rev-parse --show-toplevel)
[[ -n "$dir" ]] || dir="$root/.uzi/scratch/bme"
mkdir -p "$dir/bin" "$root/.uzi/scratch/tmp" "$root/.uzi/scratch/gotmp"
dir=$(cd "$dir" && pwd)

# The Go and git environment every command here runs in: scratch temp dirs inside the worktree
# (TMPDIR without ..), no user or system git config, no VCS stamping in a linked worktree, and a
# static binary.
export TMPDIR="$root/.uzi/scratch/tmp"
export GOTMPDIR="$root/.uzi/scratch/gotmp"
export GIT_CONFIG_GLOBAL=/dev/null
export GIT_CONFIG_SYSTEM=/dev/null
export GOFLAGS="${GOFLAGS:+$GOFLAGS }-buildvcs=false"
export CGO_ENABLED=0

tag=brokermemevidence

# vet_harness is part of the build step: a vet error in the harness, its case table or its driver
# stops the build (set -e), so no case is run on a binary that does not vet.
vet_harness() {
	echo "== go vet -tags $tag (the harness, its driver and the case table)" >&2
	(cd "$root/api" && go vet -tags "$tag" -p 1 ./internal/memevidence/... ./internal/pushbroker)
}

build_driver() {
	echo "== building the host driver (candidate tree)" >&2
	(cd "$root/api" && go build -tags "$tag" -p 1 -o "$dir/bin/bme-driver" ./internal/memevidence/cmd/bme-driver)
}

# write_build_info records, next to a binary, whether its source is clean and what that means; the
# driver copies it into every record (build.source_dirty, build.source_note).
write_build_info() {
	local t="$1" dirty="$2" note="$3"
	printf 'dirty=%s\nnote=%s\n' "$dirty" "$note" >"$dir/bin/$t.build"
}

build_candidate() {
	echo "== building the candidate test binary" >&2
	(cd "$root/api" && go test -c -tags "$tag" -p 1 -o "$dir/bin/candidate.test" ./internal/pushbroker)
	local head changed
	head=$(git -C "$root" rev-parse HEAD)
	changed=$(git -C "$root" status --porcelain --untracked-files=normal -- api | wc -l)
	if [[ "$changed" -gt 0 ]]; then
		write_build_info candidate true "built from a dirty tree: $changed path(s) under api/ differ from HEAD $head (git status --porcelain)"
	else
		write_build_info candidate false "built from a clean tree at HEAD $head"
	fi
}

build_base() {
	local src="$dir/base-src"
	echo "== exporting the base ($BASE_REV) and building its test binary" >&2
	rm -rf "$src"
	mkdir -p "$src"
	git -C "$root" archive "$BASE_REV" | tar -x -C "$src"
	cp -r "$root/api/internal/memevidence" "$src/api/internal/"
	cp "$root/api/internal/pushbroker/memory_evidence_test.go" "$src/api/internal/pushbroker/"
	(cd "$src/api" && go test -c -tags "$tag" -p 1 -o "$dir/bin/base.test" ./internal/pushbroker)
	# The base export is never a clean checkout of a commit: it is $BASE_REV plus the harness
	# overlay copied above, and the overlay may itself come from a working tree with edits.
	local head overlay_changed note
	head=$(git -C "$root" rev-parse HEAD)
	overlay_changed=$(git -C "$root" status --porcelain --untracked-files=normal -- api/internal/memevidence api/internal/pushbroker/memory_evidence_test.go | wc -l)
	note="the base export of $BASE_REV plus the harness overlay (api/internal/memevidence and api/internal/pushbroker/memory_evidence_test.go) copied from candidate HEAD $head; the overlay files are not part of $BASE_REV"
	if [[ "$overlay_changed" -gt 0 ]]; then
		note="$note; $overlay_changed overlay path(s) had uncommitted changes against that HEAD"
	fi
	write_build_info base true "$note"
}

if [[ $skip_build -eq 0 ]]; then
	vet_harness
	build_driver
	if [[ "$tree" == candidate || "$tree" == both ]]; then build_candidate; fi
	if [[ "$tree" == base || "$tree" == both ]]; then build_base; fi
fi
[[ -x "$dir/bin/bme-driver" ]] || die "no driver binary at $dir/bin/bme-driver (run without --skip-build)"
if [[ $build_only -eq 1 ]]; then
	echo "built into $dir/bin" >&2
	exit 0
fi

sha_of() {
	case "$1" in
	candidate) git -C "$root" rev-parse HEAD ;;
	base) git -C "$root" rev-parse "$BASE_REV" ;;
	esac
}

if [[ $list -eq 1 ]]; then
	t=candidate
	[[ "$tree" == base ]] && t=base
	[[ -x "$dir/bin/$t.test" ]] || die "no $t test binary (run without --skip-build)"
	exec "$dir/bin/bme-driver" list -dir "$dir" -bin "$dir/bin/$t.test"
fi

run_tree() {
	local t="$1"
	[[ -x "$dir/bin/$t.test" ]] || die "no $t test binary at $dir/bin/$t.test (run without --skip-build)"
	[[ -f "$dir/bin/$t.build" ]] || die "no build info at $dir/bin/$t.build (run without --skip-build)"
	local dirty note
	dirty=$(sed -n 's/^dirty=//p' "$dir/bin/$t.build")
	note=$(sed -n 's/^note=//p' "$dir/bin/$t.build")
	local args=(run -dir "$dir" -tree "$t" -sha "$(sha_of "$t")" -bin "$dir/bin/$t.test" -cases "$cases"
		-src-dirty="$dirty" -src-note "$note")
	[[ -z "$image" ]] || args+=(-image "$image")
	[[ -z "$memory_limit" ]] || args+=(-memory-limit "$memory_limit")
	[[ -z "$cpus" ]] || args+=(-cpus "$cpus")
	[[ $scratch_scan -eq 0 ]] || args+=(-scratch-scan)
	[[ -z "$case_timeout" ]] || args+=(-case-timeout "$case_timeout")
	[[ -z "$port" ]] || args+=(-port "$port")
	[[ -z "$results_suffix" ]] || args+=(-results "$dir/results-$t$results_suffix.jsonl")
	echo "== running the $t tree: cases matching $cases" >&2
	"$dir/bin/bme-driver" "${args[@]}"
}

status=0
if [[ "$tree" == candidate || "$tree" == both ]]; then run_tree candidate || status=$?; fi
if [[ "$tree" == base || "$tree" == both ]]; then run_tree base || status=$?; fi
exit "$status"
