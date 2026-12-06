#!/usr/bin/env python3
"""Issue #4967 M1 prototype, round 2: the markdown tables of the README "Round 2" section from the m2 TSVs and the EXPLAIN files.
Run from the repository root: python3 -I prds/4967-m0/m2_tables.py matrix|measured|full <tierset>|explain
  matrix    projected max (2 x the max of the 5 combined runs, seconds) of the admin cases per tier set and variant, the worst owner
            case, and whether all eight cases pass in both zones ("F" marks a value above its decision-rule (c) limit)
  measured  the same layout with the measured combined median of the 5 timed runs
  full      the 16 rows (8 cases x UTC, Asia/Kolkata) of one tier set for v2m + extended statistics, measured and projected
  explain   one row per EXPLAIN file of admin 90d and 30d (the parser is m3_tables.explain): total, the per-pair LATERAL, the rest, probes and rows read
Rows come from .uzi/scratch/4967-proto/m2-R2-<tag>.tsv (candidate case zone provider run ms; run 0 is the warm-up and is ignored)."""
import os
import re
import sys
from collections import defaultdict
from statistics import median

LIM = {"owner0002-7d": 3.56, "owner0002-30d": 3.13, "owner0002-90d": 3.14, "owner0001-all": 2.64,
       "admin-7d": 3.34, "admin-30d": 2.15, "admin-90d": 1.0, "admin-all": 60.0}
ZONES = ("UTC", "Asia/Kolkata")
O = ".uzi/scratch/4967-proto/"
VARIANTS = [("H", "v2 (range)", "H-v2H"), ("H", "v2m (ranges)", "H-v2mH"), ("H", "v2m + xs", "H-v2mH-xs"),
            ("HQ", "v2 (range)", "HQ-v2"), ("HQ", "v2m (ranges)", "HQ-v2m"), ("HQ", "v2m + xs", "HQ-v2m-xs"),
            ("6HQ", "v2 (range)", "6HQ-v2"), ("6HQ", "v2m (ranges)", "6HQ-v2m"), ("6HQ", "v2m + xs", "6HQ-v2m-xs")]
ADMIN_COLS = [("admin-7d", "UTC"), ("admin-7d", "Asia/Kolkata"), ("admin-30d", "UTC"), ("admin-30d", "Asia/Kolkata"),
              ("admin-90d", "UTC"), ("admin-90d", "Asia/Kolkata"), ("admin-all", "UTC"), ("admin-all", "Asia/Kolkata")]


def load(tag):
    rows = defaultdict(dict)
    for line in open(O + "m2-R2-" + tag + ".tsv"):
        f = line.rstrip("\n").split("\t")
        if f[0] == "ERR":
            raise SystemExit("ERR row in " + tag)
        _, case, zone, prov, run, ms = f
        rows[(case, zone)][(prov, int(run))] = float(ms) / 1000
    res = {}
    for k, d in rows.items():
        cl = [d[("claude", r)] for r in range(1, 6)]
        cx = [d[("codex", r)] for r in range(1, 6)]
        comb = [a + b for a, b in zip(cl, cx)]
        res[k] = {"cl": median(cl), "cx": median(cx), "med": median(comb), "max": max(comb), "proj": 2 * max(comb)}
    return res


def zshort(z):
    return "UTC" if z == "UTC" else "Kol"


def matrix(field):
    hdr = [f"{c.replace('admin-', '')} {zshort(z)}" for c, z in ADMIN_COLS]
    print("| tier set | variant | " + " | ".join(hdr) + " | worst owner case (projected max) | all 8 cases pass |")
    print("| --- | --- | " + " | ".join("---" for _ in hdr) + " | --- | --- |")
    for ts, v, tag in VARIANTS:
        r = load(tag)
        cells = []
        for c, z in ADMIN_COLS:
            val = r[(c, z)][field]
            flag = "" if r[(c, z)]["proj"] <= LIM[c] else " F"
            cells.append(f"{val:.2f}{flag}")
        ow = max(((r[(c, z)]["proj"], c, z) for c in LIM if c.startswith("owner") for z in ZONES))
        ok = all(r[(c, z)]["proj"] <= LIM[c] for c in LIM for z in ZONES)
        print(f"| {ts} | {v} | " + " | ".join(cells) + f" | {ow[0]:.2f} ({ow[1]} {zshort(ow[2])}) | {'yes' if ok else 'no'} |")


def full(ts):
    tag = {"H": "H-v2mH-xs", "HQ": "HQ-v2m-xs", "6HQ": "6HQ-v2m-xs"}[ts]
    cand = {"H": "v2mH", "HQ": "v2mHQ", "6HQ": "v2m6HQ"}[ts]
    r = load(tag)
    print("| candidate | case | zone | claude med | codex med | combined med (s) | combined max (s) | projected max x2 (s) | limit (s) | zone verdict | case verdict |")
    print("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
    for case in LIM:
        ok = all(r[(case, z)]["proj"] <= LIM[case] for z in ZONES)
        for z in ZONES:
            v = r[(case, z)]
            print(f"| {cand} + xs | {case} | {z} | {v['cl']:.3f} | {v['cx']:.3f} | {v['med']:.3f} | {v['max']:.3f} | {v['proj']:.3f} | {LIM[case]} | {'pass' if v['proj'] <= LIM[case] else 'FAIL'} | {'pass' if ok else 'FAIL'} |")


def explain():
    # the one EXPLAIN parser is m3_tables.explain (loaded by path: python -I does not put this directory on sys.path)
    import importlib.util
    spec = importlib.util.spec_from_file_location("m3_tables", os.path.join(os.path.dirname(os.path.abspath(__file__)), "m3_tables.py"))
    m3 = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m3)
    m3.explain("x-xs-v2m*-admin-*.txt", prefix="x-xs-", sort_key=lambda f: (re.search(r"v2m(\w+?)-admin", f).group(1) != "H", re.search(r"v2m(\w+?)-admin", f).group(1) != "HQ", "90d" not in f, "UTC" not in f, "codex" in f))


if __name__ == "__main__":
    what = sys.argv[1] if len(sys.argv) > 1 else ""
    if what == "matrix":
        matrix("proj")
    elif what == "measured":
        matrix("med")
    elif what == "full":
        full(sys.argv[2])
    elif what == "explain":
        explain()
    else:
        raise SystemExit(__doc__)
