#!/usr/bin/env python3
# Issue #4967 M1 prototype (maintenance part): summarise the lock-wait samples of copybench (-locks FILE).
#   python3 -I maint_locks.py FILE [FILE ...]
# One input line per (waiting session, blocker) per sample: now_us, waiter pid, waiter app, wait event, wanted locktype, wanted mode,
# classid, objid, relation, blocker pid, blocker app, blocker state, blocker query, waiter query, waiter query age (s). Output: markdown rows of
# the lock PAIR (waiter app + wanted lock -> blocker app + blocker state), the number of samples, the distinct waiter backends and the
# longest waiter query age seen. The advisory class 1970959728 is the rollup chunk lock; 1970959730 would be anything else.
import collections
import sys

pairs = collections.defaultdict(lambda: [0, set(), 0.0])
errs = 0
for path in sys.argv[1:]:
    with open(path, encoding="utf-8", errors="replace") as f:
        for line in f:
            c = line.rstrip("\n").split("\t")
            if c[0] == "ERR":
                errs += 1
                continue
            if len(c) < 15:
                continue
            _, pid, app, we, lt, lm, cls, obj, rel, bpid, bapp, bst, bq, q, age = c[:15]
            wanted = lt + "/" + lm
            if lt == "advisory":
                wanted += " class " + cls
            elif rel:
                wanted += " " + rel
            key = (app or "?", wanted, bapp or ("(none)" if bpid == "0" else "?"), bst, bq[:48])
            e = pairs[key]
            e[0] += 1
            e[1].add((pid, q[:30]))
            try:
                e[2] = max(e[2], float(age))
            except ValueError:
                pass
print("| waiter | wanted lock | blocker | blocker state | blocker query (head) | samples | waiting backends | longest wait seen (s) |")
print("| --- | --- | --- | --- | --- | --- | --- | --- |")
for k, v in sorted(pairs.items(), key=lambda kv: -kv[1][0]):
    print("| %s | %s | %s | %s | %s | %d | %d | %.3f |" % (k[0], k[1], k[2], k[3], k[4].replace("|", "/"), v[0], len({p for p, _ in v[1]}), v[2]))
if not pairs:
    print("| (no lock wait was sampled) | | | | | 0 | 0 | |")
if errs:
    print("sampler errors: %d" % errs, file=sys.stderr)
