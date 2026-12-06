#!/usr/bin/env python3
"""Issue #4967 M1 prototype, round 2: one line per EXPLAIN (ANALYZE, BUFFERS) file: total execution time, the time spent in the
per-pair LATERAL aggregate (the node with loops=<kept pairs> under 'CTE Scan on sel'), the rows it read from the rollup tables and raw
tables, the number of index probes, and the rest (outer windows, sorts, joins). Run: python3 -I m2_plan_summary.py FILE..."""
import re, sys

def parse(fn):
    lines = open(fn).read().splitlines()
    total = None
    lat = 0.0
    probes = {}
    rows = {}
    for i, l in enumerate(lines):
        m = re.search(r"Execution Time: ([\d.]+) ms", l)
        if m:
            total = float(m.group(1))
        # per-pair aggregate: HashAggregate / GroupAggregate with loops=200 whose child chain reads the rollup/raw tables
        m = re.search(r"->\s+(HashAggregate|GroupAggregate)\s+\(cost=.*\) \(actual time=[\d.]+\.\.([\d.]+) rows=([\d.]+) loops=(\d+)\)", l)
        if m and int(m.group(4)) >= 100:
            ind = len(l) - len(l.lstrip())
            # the aggregate is the per-pair lateral if the block below it mentions a rollup, raw or anthropic/codex table before the next line at <= ind
            blk = []
            for l2 in lines[i + 1:]:
                if len(l2) - len(l2.lstrip()) <= ind and l2.strip().startswith("->"):
                    break
                blk.append(l2)
            if any(re.search(r"Index (Only )?Scan using (anthropic|codex)_(6h|1h|15m|usage_samples)", b) for b in blk) and lat == 0.0:
                lat = float(m.group(2)) * int(m.group(4))
        m = re.search(r"Index Scan using (\w+) on (\w+) .*\(actual time=[\d.]+\.\.[\d.]+ rows=([\d.]+) loops=(\d+)\)", l)
        if m and m.group(2) in ("anthropic_6h", "anthropic_1h", "anthropic_15m", "codex_6h", "codex_1h", "codex_15m", "anthropic_usage_samples", "codex_usage_samples") and int(m.group(4)) >= 100:
            t = m.group(2)
            probes[t] = probes.get(t, 0) + int(m.group(4))
            rows[t] = rows.get(t, 0) + float(m.group(3)) * int(m.group(4))
    return total, lat, probes, rows

for fn in sys.argv[1:]:
    total, lat, probes, rows = parse(fn)
    name = fn.split("x-xs-")[-1].replace(".txt", "")
    pr = ", ".join(f"{t.replace('anthropic_', 'a_').replace('codex_', 'c_').replace('_usage_samples', '_raw')}: {int(probes[t])} probes / {int(rows[t])} rows" for t in sorted(probes))
    print(f"{name}: total {total:.0f} ms; per-pair lateral {lat:.0f} ms ({100 * lat / total:.0f}%); rest (windows, sorts, joins, identity scan) {total - lat:.0f} ms; {pr}")
