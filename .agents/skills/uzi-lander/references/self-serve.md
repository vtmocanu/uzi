# Merge lane: self-serve merges into `vtmocanu/uzi` main

`scripts/merge.sh` gates every `vtmocanu/uzi` main merge on the merge lane. Its header is
the authoritative list; this is the procedure.

- **Run `merge.sh` without sending `MERGE?` first.** `LANE=self_serve`: it merged; send the
  merge-lane owner (tower) one line, `MERGED #N <merge sha>`.
- **Exit 17 (`LANE=ask_tower reason=<reason>`)**: send the tower `MERGE?` with the line from
  `references/batch.md` (*Order*). After its GO, re-run with `--tower-go` (prints
  `LANE=tower_go`; every other guard still runs). Never pass `--tower-go` without that GO.
- **Exit 7** (`MERGE_LOCK_HELD_BY` or `MERGE_LOCK_LOST`): another invocation holds the lock;
  wait and re-run. The lock is broken only when its holder pid is gone, never by age, and
  `--tower-go` never bypasses it.
- `--main-ci-gate`, batch grants and the trials in `references/batch.md` stay tower grants:
  the gate refuses `--main-ci-gate` without `--tower-go`.
- Set `UZI_LANE_LOG=<file>` (machine-local, outside the checkout) to append one line per
  merge for the tower: `<UTC> MERGED #N <sha> lane=self_serve|tower_go by=<session>`.

## What the gate checks

It runs under the repo-wide merge lock, after every other guard, as the last reads before
`gh pr merge --match-head-commit`. It refuses (exit 17) on:

| reason | condition |
|---|---|
| `no_merge_lock` | the lock could not be taken (state dir unavailable) |
| `main_ci_gate_needs_tower` | `--main-ci-gate` without `--tower-go` |
| `lane_paths` | a migration or `.github/workflows/` path (old or new name) |
| `release_auto_active` | a `release-auto.yml` run queued, in progress, waiting, requested or pending |
| `base_overlap` | the PR lacks current main and either `git merge-tree` conflicts or main changed a file the PR touches since their merge-base. A clean overlap only in `specs/human.md` refuses with `detail=specs_needs_buddy`: its exemption (`references/batch.md`) needs the buddy's approval of the integration, which the script cannot verify |
| `release_tag_pending` / `release_tag_mismatch` | a `chore(release):` commit in main's last 50 first-parent commits whose tag is missing on origin or does not peel to that commit |
| `main_ci_red` / `main_ci_rerun` / `main_ci_unknown` | per `ci.yml` and `kind-smoke.yml`, walking main from the tip: the first commit with a rerun (attempt > 1) not completed green (`main_ci_rerun`; it may hide a red) or a decisive completed push run (not cancelled, skipped, stale or neutral) must be green; a commit whose runs are all still running defers to its parent |
| `<check>_unreadable` | any input unreadable, including a completed run without a conclusion |

A running `release.yml` publish does not block. CI slots (`ci-lane.sh`) schedule PR CI and
are not checked.

**Remaining race:** a push to main that bypasses `merge.sh` (another tool, a direct push) can
land between the gate's read and the merge; `--match-head-commit` pins only the PR head.
