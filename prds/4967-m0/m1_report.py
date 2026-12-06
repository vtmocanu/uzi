#!/usr/bin/env python3
"""Issue #4967 M1 prototype: markdown tables of the 0.5-scale P4 timings. Run: python3 -I m1_report.py m1-P4-H.tsv m1-P4-HQ.tsv ...
Per candidate x case x zone: measured combined (Claude + Codex of the same run) median and max of 5, the projection (x2) of
the max, the decision-rule (c) limit and the verdict; a case passes only if both zones pass.
Fails closed (SystemExit, nothing printed): an ERR row in any input, or a candidate that lacks one of the eight cases in either zone,
or a case-zone that lacks runs 1..5 of either provider."""
import sys
from collections import defaultdict
from statistics import median

LIMITS = {"owner0002-7d": 3.56, "owner0002-30d": 3.13, "owner0002-90d": 3.14, "owner0001-all": 2.64,
          "admin-7d": 3.34, "admin-30d": 2.15, "admin-90d": 1.0, "admin-all": 60.0}
ORDER = list(LIMITS)
rows = defaultdict(dict)
for fn in sys.argv[1:]:
    for line in open(fn):
        f = line.rstrip("\n").split("\t")
        if f[0] == "ERR":
            raise SystemExit(f"m1_report.py: ERR row in {fn}: {' '.join(f[1:])}")
        if len(f) != 6:
            raise SystemExit(f"m1_report.py: malformed row in {fn}: {line.rstrip()!r}")
        cand, case, zone, prov, run, ms = f
        rows[(cand, case, zone)][(prov, int(run))] = float(ms) / 1000
ZONES = ("UTC", "Asia/Kolkata")
for cand in dict.fromkeys(k[0] for k in rows):
    missing = [(c, z) for c in ORDER for z in ZONES if (cand, c, z) not in rows]
    if missing:
        raise SystemExit(f"m1_report.py: candidate {cand} lacks case-zones {missing}")
res = {}
for (cand, case, zone), d in rows.items():
    absent = [(p, r) for p in ("claude", "codex") for r in range(1, 6) if (p, r) not in d]
    if absent:
        raise SystemExit(f"m1_report.py: {cand} {case} {zone} lacks runs {absent}")
    cl = [d[("claude", r)] for r in range(1, 6)]
    cx = [d[("codex", r)] for r in range(1, 6)]
    comb = [a + b for a, b in zip(cl, cx)]
    res[(cand, case, zone)] = (median(comb), max(comb), 2 * max(comb), median(cl), median(cx))
print("| candidate | case | zone | claude med | codex med | combined med (s) | combined max (s) | projected max x2 (s) | limit (s) | zone verdict | case verdict |")
print("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
for cand in dict.fromkeys(k[0] for k in res):
    for case in ORDER:
        zs = [(z, res[(cand, case, z)]) for z in ("UTC", "Asia/Kolkata") if (cand, case, z) in res]
        ok_all = all(v[2] <= LIMITS[case] for _, v in zs)
        for z, v in zs:
            print(f"| {cand} | {case} | {z} | {v[3]:.3f} | {v[4]:.3f} | {v[0]:.3f} | {v[1]:.3f} | {v[2]:.3f} | {LIMITS[case]} | {'pass' if v[2] <= LIMITS[case] else 'FAIL'} | {'pass' if ok_all else 'FAIL'} |")
