#!/usr/bin/env bash
# Round 1 (issue #4967 m1) ad-hoc phase wrapper, copied unchanged from the scratch directory it ran from (run from the repository root).
# Only these three comment lines were added: the unquoted expansions below are as run; shellcheck is silenced for them, not fixed.
# shellcheck disable=SC2086,SC2206,SC2034
# usage: run-p4t.sh <tierset>  : candidate functions, statement-equivalence check, timing of the 16 case-zones
set -u
SET=$1
PP=prds/4967-m0; S=.uzi/scratch/4967-proto; P=$PP/proto.sh
(cd $PP && cat oracle.sql bounds.sql templates.sql candidate.sql) | $P psql -d proto -v ON_ERROR_STOP=1 -X -q -v tierset=$SET -f - 2>&1 | grep -v 'DETAIL\|cascades\|NOTICE:  \(drop\|type\|schema\|table\)'; echo candidate fns rc=${PIPESTATUS[1]}
$PP/m1_check.sh $SET admin-7d:UTC owner0002-30d:Asia/Kolkata owner0001-all:UTC; echo check rc=$?
CASES=""
for c in admin-7d admin-30d admin-90d owner0002-7d owner0002-30d owner0002-90d owner0001-all admin-all; do CASES="$CASES $c:UTC $c:Asia/Kolkata"; done
$PP/m1_time.sh P4-$SET $SET 5 both 4MB - 600000 5GB $CASES
