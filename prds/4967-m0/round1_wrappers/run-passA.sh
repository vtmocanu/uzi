#!/usr/bin/env bash
# Round 1 (issue #4967 m1) ad-hoc phase wrapper, copied unchanged from the scratch directory it ran from (run from the repository root).
# Only these three comment lines were added: the unquoted expansions below are as run; shellcheck is silenced for them, not fixed.
# shellcheck disable=SC2086,SC2206,SC2034
# usage: run-passA.sh <tierset|lever1> <clock-index 1..4>   one default clock of compare.sql (84 comparisons)
set -u
SET=$1; I=$2
PP=prds/4967-m0; S=.uzi/scratch/4967-proto; P=$PP/proto.sh
CL=(x 2026-11-20T12:00:00Z 2026-11-20T11:52:30Z 2026-11-20T09:37:30Z 2026-11-20T18:29:59Z)
LOG=$S/m1-passA-$SET-c$I.log
{ echo "SET temp_file_limit = '5GB';"; (cd $PP && cat oracle.sql bounds.sql templates.sql candidate.sql compare.sql); } \
  | $P psql -d proto -v ON_ERROR_STOP=1 -X -v candidate=$SET -v tierset=$SET -v nows=${CL[$I]} -v expect=84 -f - > $LOG 2>&1; rc=$?
echo "PASSA $SET clock$I ${CL[$I]} rc=$rc"
grep -E 'COMPARE (PASS|FAIL)|^ERROR|^psql:.*ERROR' $LOG | head -5
