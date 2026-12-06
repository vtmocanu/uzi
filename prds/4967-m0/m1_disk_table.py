#!/usr/bin/env python3
"""Issue #4967 M1 prototype: one markdown row per phase from disk.log (the diskcheck line joined with the sample line of the
same phase name). Run: python3 -I m1_disk_table.py disk.log 2026-12-05T19:08   (only lines at or after the given UTC prefix)."""
import re, sys
GIB = 1024 ** 3
fn, since = sys.argv[1], sys.argv[2]
chk, smp, order = {}, {}, []
for line in open(fn):
    if line[:len(since)] < since:
        continue
    kv = dict(re.findall(r"(\w+)=(\S+)", line))
    ph = kv.get("phase")
    ph = {"P0-baselines": "P0"}.get(ph, ph)
    if " sample cmd=" in line:
        smp.setdefault(ph, []).append(kv)
        if ph not in order:
            order.append(ph)
    else:
        chk.setdefault(ph, []).append(kv)
        if ph not in order:
            order.append(ph)
print("| phase | docker/scratch est (GiB) | reserve | threshold (GiB) | free before docker/scratch (GiB) | result | wall s | peak pgsql_tmp (GiB) | docker peak use (GiB) | scratch peak use (MiB) | temp_bytes delta cumulative (GiB) |")
print("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
for ph in order:
    c = chk.get(ph, [{}])[0]
    s = smp.get(ph, [{}])
    s0 = s[-1]
    n = len(chk.get(ph, [])) if len(chk.get(ph, [])) > 1 else 1
    f = lambda k, d, fmt="{:.2f}": (fmt.format(int(d[k]) / GIB) if d[k].isdigit() else d[k]) if k in d else "-"
    thr = c.get("threshold_docker_GiB", "-")
    print(f"| {ph} | {c.get('docker_est_GiB','-')} / {c.get('scratch_est_GiB','-')} | {c.get('reserve_GiB','-')} | {thr} | {f('free_docker_B', c)} / {f('free_scratch_B', c)} | {c.get('result','(no check line)')} | {s0.get('wall_s','-')} | {f('max_pgsql_tmp_B', s0)} | {f('docker_peak_use_B', s0)} | {int(s0['scratch_peak_use_B'])/1048576:.1f} | {f('temp_bytes_delta_cumulative_B', s0)} |" if s0 else f"| {ph} | {c.get('docker_est_GiB','-')} / {c.get('scratch_est_GiB','-')} | {c.get('reserve_GiB','-')} | {thr} | {f('free_docker_B', c)} / {f('free_scratch_B', c)} | {c.get('result','-')} | - | - | - | - | - |")
