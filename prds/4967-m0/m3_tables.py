#!/usr/bin/env python3
"""Issue #4967 M1 prototype, round 3: the markdown tables of the README "Round 3" section from the m2 TSVs and the EXPLAIN files.
Run from the repository root:
  python3 -I prds/4967-m0/m3_tables.py matrix proj|max|med <tag>=<label> ...
      projected max (2 x the max of the 5 combined runs), measured combined max or measured combined median of the eight admin columns
      per tag, the worst owner case (projected), and the number of cases that pass in both zones when projected ("F" marks a SHOWN value above its
      decision-rule (c) limit, so the measured tables flag only a measured exceedance)
  python3 -I prds/4967-m0/m3_tables.py full <tag> <label>
      the 16 rows (8 cases x UTC, Asia/Kolkata) of one tag, measured and projected
  python3 -I prds/4967-m0/m3_tables.py explain <glob-of-x3-files>
      one row per EXPLAIN file: instrumented total, root buffers (shared hit / read), the per-pair LATERAL, the rest, and per relation the index
      probes (loops) / rows returned / heap fetches of index-only scans. This is THE EXPLAIN parser of the prototype: m2_tables.py explain
      (round 2 files, prefix x-xs-) calls it; there is no other
Rows come from .uzi/scratch/4967-proto/m2-<tag>.tsv (candidate case zone provider run ms; run 0 is the warm-up and is ignored)."""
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
ADMIN_COLS = [("admin-7d", "UTC"), ("admin-7d", "Asia/Kolkata"), ("admin-30d", "UTC"), ("admin-30d", "Asia/Kolkata"),
              ("admin-90d", "UTC"), ("admin-90d", "Asia/Kolkata"), ("admin-all", "UTC"), ("admin-all", "Asia/Kolkata")]


def load(tag):
    rows = defaultdict(dict)
    for line in open(O + "m2-" + tag + ".tsv"):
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


def matrix(field, specs):
    hdr = [f"{c.replace('admin-', '')} {zshort(z)}" for c, z in ADMIN_COLS]
    print("| candidate | " + " | ".join(hdr) + " | worst owner case (projected max) | cases passing, projected (of 8) |")
    print("| --- | " + " | ".join("---" for _ in hdr) + " | --- | --- |")
    for tag, label in specs:
        r = load(tag)
        cells = []
        for c, z in ADMIN_COLS:
            val = r[(c, z)][field]
            flag = "" if val <= LIM[c] else " F"
            cells.append(f"{val:.2f}{flag}")
        ow = max(((r[(c, z)]["proj"], c, z) for c in LIM if c.startswith("owner") for z in ZONES))
        npass = sum(1 for c in LIM if all(r[(c, z)]["proj"] <= LIM[c] for z in ZONES))
        print(f"| {label} | " + " | ".join(cells) + f" | {ow[0]:.2f} ({ow[1]} {zshort(ow[2])}) | {npass} |")


def full(tag, label):
    r = load(tag)
    print("| candidate | case | zone | claude med | codex med | combined med (s) | combined max (s) | projected max x2 (s) | limit (s) | zone verdict | case verdict |")
    print("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
    for case in LIM:
        ok = all(r[(case, z)]["proj"] <= LIM[case] for z in ZONES)
        for z in ZONES:
            v = r[(case, z)]
            print(f"| {label} | {case} | {z} | {v['cl']:.3f} | {v['cx']:.3f} | {v['med']:.3f} | {v['max']:.3f} | {v['proj']:.3f} | {LIM[case]} | {'pass' if v['proj'] <= LIM[case] else 'FAIL'} | {'pass' if ok else 'FAIL'} |")


REL = r"(anthropic|codex)_(6h|1h|30m|15m|usage_samples)"


def explain(pattern, prefix="x3-", sort_key=None):
    print("| plan | total ms | root buffers hit / read | per-pair LATERAL ms (share) | rest ms | per relation: probes / rows [heap fetches] |")
    print("| --- | --- | --- | --- | --- | --- |")
    for fn in sorted(glob.glob(O + pattern), key=sort_key):
        lines = open(fn).read().splitlines()
        total, lat, probes, rows, fetches, root = None, 0.0, {}, {}, {}, None
        for i, l in enumerate(lines):
            m = re.search(r"Execution Time: ([\d.]+) ms", l)
            if m:
                total = float(m.group(1))
            m = re.match(r"\s*Buffers: shared (?:hit=(\d+))?(?: read=(\d+))?", l)
            if m and root is None:
                root = (int(m.group(1) or 0), int(m.group(2) or 0))
            m = re.search(r"->\s+(HashAggregate|GroupAggregate)\s+\(cost=.*\) \(actual time=[\d.]+\.\.([\d.]+) rows=([\d.]+) loops=(\d+)\)", l)
            if m and int(m.group(4)) >= 100 and lat == 0.0:
                ind = len(l) - len(l.lstrip())
                blk = []
                for l2 in lines[i + 1:]:
                    if len(l2) - len(l2.lstrip()) <= ind and l2.strip().startswith("->"):
                        break
                    blk.append(l2)
                if any(re.search(r"Index (Only )?Scan using .* on " + REL, b) for b in blk):
                    lat = float(m.group(2)) * int(m.group(4))
            m = re.search(r"Index (?:Only )?Scan using (\w+) on (\w+) .*\(actual time=[\d.]+\.\.[\d.]+ rows=([\d.]+) loops=(\d+)\)", l)
            if m and int(m.group(4)) >= 100 and re.match(REL + "$", m.group(2)) and not (
                    "Index Only Scan" in l and m.group(2).endswith("usage_samples")):
                # (index-only scans of the raw sample tables are the identity scan's own probes, not a rollup or raw read of the candidate)
                t = m.group(2)
                probes[t] = probes.get(t, 0) + int(m.group(4))
                rows[t] = rows.get(t, 0) + float(m.group(3)) * int(m.group(4))
                if "Index Only Scan" in l:
                    hf = re.search(r"Heap Fetches: (\d+)", lines[i + 1] if i + 1 < len(lines) else "")
                    for l2 in lines[i + 1:i + 6]:
                        hf = re.search(r"Heap Fetches: (\d+)", l2) or hf
                    fetches[t] = fetches.get(t, 0) + (int(hf.group(1)) if hf else 0)
        if total is None:
            raise SystemExit(f"no Execution Time in {fn}: not a complete EXPLAIN ANALYZE")
        name = os.path.basename(fn)[len(prefix):-len(".txt")].replace("Asia_Kolkata", "Kolkata")
        pr = "; ".join(f"{t.replace('anthropic_', 'a ').replace('codex_', 'c ').replace('_usage_samples', ' raw')}: {int(probes[t]):,} / {int(rows[t]):,}"
                       + (f" [{fetches[t]:,}]" if t in fetches else "") for t in sorted(probes))
        rb = f"{root[0]:,} / {root[1]:,}" if root else "n/a"
        print(f"| {name} | {total:.0f} | {rb} | {lat:.0f} ({100 * lat / total:.0f}%) | {total - lat:.0f} | {pr} |")


if __name__ == "__main__":
    what = sys.argv[1] if len(sys.argv) > 1 else ""
    if what == "matrix":
        matrix(sys.argv[2], [tuple(a.split("=", 1)) for a in sys.argv[3:]])
    elif what == "full":
        full(sys.argv[2], sys.argv[3])
    elif what == "explain":
        explain(sys.argv[2])
    else:
        raise SystemExit(__doc__)
