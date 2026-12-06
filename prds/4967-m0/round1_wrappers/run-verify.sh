#!/usr/bin/env bash
# Round 1 (issue #4967 m1) ad-hoc phase wrapper, copied unchanged from the scratch directory it ran from (run from the repository root).
# Only these three comment lines were added: the unquoted expansions below are as run; shellcheck is silenced for them, not fixed.
# shellcheck disable=SC2086,SC2206,SC2034
set -u
S=.uzi/scratch/4967-proto; PP=prds/4967-m0
$PP/proto.sh psql -d proto -v ON_ERROR_STOP=1 -X -c "SET temp_file_limit = '5GB'" -c "SET work_mem = '1GB'" -c "SELECT * FROM m0r.verify()" > $S/m1-P2-$1-verify5g.log 2>&1; echo verify rc=$?
cat $S/m1-P2-$1-verify5g.log
