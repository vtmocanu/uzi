#!/usr/bin/env python3
"""Issue #4967 M1 prototype, round 2: the markdown tables of the README "Round 2" section from the m2 TSVs and the EXPLAIN files.
Run from the repository root: python3 -I prds/4967-m0/m2_tables.py matrix|measured|full <tierset>|explain
  matrix    projected max (2 x the max of the 5 combined runs, seconds) of the admin cases per tier set and variant, the worst owner
            case, and whether all eight cases pass in both zones ("F" marks a value above its decision-rule (c) limit)
  measured  the same layout with the measured combined median of the 5 timed runs
  full      the 16 rows (8 cases x UTC, Asia/Kolkata) of one tier set for v2m + extended statistics, measured and projected
  explain   one row per EXPLAIN file of admin 90d and 30d: total, the per-pair LATERAL, the rest, probes and rows read
Rows come from .uzi/scratch/4967-proto/m2-R2-<tag>.tsv (candidate case zone provider run ms; run 0 is the warm-up and is ignored)."""
import glob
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
    print("| plan (v2m + xs, work_mem 4MB, instrumented) | total ms | per-pair LATERAL ms (share) | rest ms (outer windows, sorts, joins, identity scan) | rollup / raw index probes and rows read |")
    print("| --- | --- | --- | --- | --- |")
    for fn in sorted(glob.glob(O + "x-xs-v2m*-admin-*.txt"), key=lambda f: (re.search(r"v2m(\w+?)-admin", f).group(1) != "H", re.search(r"v2m(\w+?)-admin", f).group(1) != "HQ", "90d" not in f, "UTC" not in f, "codex" in f)):
        lines = open(fn).read().splitlines()
        total, lat, probes, rows = None, 0.0, {}, {}
        for i, l in enumerate(lines):
            m = re.search(r"Execution Time: ([\d.]+) ms", l)
            if m:
                total = float(m.group(1))
            m = re.search(r"->\s+(HashAggregate|GroupAggregate)\s+\(cost=.*\) \(actual time=[\d.]+\.\.([\d.]+) rows=([\d.]+) loops=(\d+)\)", l)
            if m and int(m.group(4)) >= 100 and lat == 0.0:
                ind = len(l) - len(l.lstrip())
                blk = []
                for l2 in lines[i + 1:]:
                    if len(l2) - len(l2.lstrip()) <= ind and l2.strip().startswith("->"):
                        break
                    blk.append(l2)
                if any(re.search(r"Index Scan using (anthropic|codex)_(6h|1h|15m|usage_samples)", b) for b in blk):
                    lat = float(m.group(2)) * int(m.group(4))
            m = re.search(r"Index Scan using (\w+) on (\w+) .*\(actual time=[\d.]+\.\.[\d.]+ rows=([\d.]+) loops=(\d+)\)", l)
            if m and int(m.group(4)) >= 100 and re.match(r"(anthropic|codex)_(6h|1h|15m|usage_samples)$", m.group(2)):
                t = m.group(2)
                probes[t] = probes.get(t, 0) + int(m.group(4))
                rows[t] = rows.get(t, 0) + float(m.group(3)) * int(m.group(4))
        name = os.path.basename(fn)[len("x-xs-"):-len(".txt")].replace("Asia_Kolkata", "Kolkata")
        pr = "; ".join(f"{t.replace('anthropic_', 'a ').replace('codex_', 'c ').replace('_usage_samples', ' raw')}: {int(probes[t]):,} / {int(rows[t]):,}" for t in sorted(probes))
        print(f"| {name} | {total:.0f} | {lat:.0f} ({100 * lat / total:.0f}%) | {total - lat:.0f} | {pr} |")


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
