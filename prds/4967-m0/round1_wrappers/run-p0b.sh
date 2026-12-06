#!/usr/bin/env bash
# Round 1 (issue #4967 m1) ad-hoc phase wrapper, copied unchanged from the scratch directory it ran from (run from the repository root).
# Only these three comment lines were added: the unquoted expansions below are as run; shellcheck is silenced for them, not fixed.
# shellcheck disable=SC2086,SC2206,SC2034
set -u
T=prds/4967-m0/m1_time.sh
$T P0 lever1 5 codex 4MB - 600000 2GB admin-7d:UTC admin-30d:UTC admin-90d:UTC
$T P0-wm256 lever1 5 codex 4MB 256MB 600000 2GB admin-7d:UTC admin-30d:UTC admin-90d:UTC
