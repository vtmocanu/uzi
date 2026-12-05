#!/usr/bin/env python3
"""Issue #4967 M1 prototype: summarise m1-<tag>.tsv rows (candidate case zone provider run ms) into median / max per
provider and the combined (Claude + Codex of the same run) per candidate, case and zone. Run: python3 -I m1_summarize.py FILE...
Run 0 is the warm-up and is listed but not part of the median or the max."""
import sys
from collections import defaultdict
from statistics import median

rows = defaultdict(dict)   # (cand, case, zone) -> {(prov, run): ms}
errs = []
for fn in sys.argv[1:]:
    for line in open(fn):
        f = line.rstrip("\n").split("\t")
        if f[0] == "ERR":
            errs.append(f[1:])
            continue
        cand, case, zone, prov, run, ms = f
        rows[(cand, case, zone)][(prov, int(run))] = float(ms)
print("cand\tcase\tzone\twarm_claude\twarm_codex\tclaude_med\tclaude_max\tcodex_med\tcodex_max\tcomb_med\tcomb_max\truns\t(seconds)")
for key in sorted(rows):
    d = rows[key]
    def col(pv):
        v = [d[(pv, r)] / 1000 for r in range(1, 100) if (pv, r) in d]
        return v
    cl, cx = col("claude"), col("codex")
    def fmt(v):
        return "-" if v is None else f"{v:.3f}"
    comb = []
    if cl and cx and len(cl) == len(cx):
        comb = [a + b for a, b in zip(cl, cx)]
    out = [fmt(d.get(("claude", 0)) and d[("claude", 0)] / 1000), fmt(d.get(("codex", 0)) and d[("codex", 0)] / 1000),
           fmt(median(cl) if cl else None), fmt(max(cl) if cl else None),
           fmt(median(cx) if cx else None), fmt(max(cx) if cx else None),
           fmt(median(comb) if comb else None), fmt(max(comb) if comb else None), f"{len(cl)}/{len(cx)}"]
    print("\t".join(list(key) + out))
for e in errs:
    print("ERR", *e, sep="\t")
