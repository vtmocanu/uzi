---
paths:
  - "agent/**"
---

# agent (Node 26 + tsx, Claude Agent SDK worker)

Loaded when you touch `agent/`. The repo-wide map is the root `CLAUDE.md`.

## Commands

```sh
task gate:agent        # deps-check + lint + deadcode + typecheck + test
task lint:agent        # lint slot alone (oxlint; NOT ratcheted)
task deadcode:agent    # dead-code slot alone (knip)
task test:agent        # node --test via tsx
task typecheck:agent
cd agent && env GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null node --import tsx --import ./test/setup/hermetic-proc.ts --test --test-timeout=120000 test/worker.test.ts   # single file — no Task target
```

- knip gates every rule at `error`, including the unused-export/type family (#597): a new unused export reddens `task deadcode:agent`. A missing knip loud-SKIPs (exit 0) locally, exits 2 in CI (`UZI_DEADCODE_AGENT_REQUIRED=1`).
- Carry `--test-timeout=120000` and the `./test/setup/hermetic-proc.ts` preload on the single-file form; `test/run-unit-tests.ts` passes both to every file, and a single-file recipe that differs from the gate can return a different verdict. The flag does bind: a 3s body under `--test-timeout=1000` is cancelled.

## `--test-timeout`

- CI's `test-agent` runs Node 26 on `ubuntu-latest`. There, as on local node v26.8, each file runs in its own child process and the flag caps each test, not the whole file. What the flag caps has changed across node majors (the old `node:22-alpine` CI capped the whole file), so check which node the SLOWEST environment runs before reading a timeout.
- Keep a single test well under the cap rather than raising 120000.
- A cap kill is reported `cancelled`, not `fail`, so the summary reads `fail 0` on a red job; the cancelled test is named in the `✖` list.
- Settle an unexplained failure by re-running one unchanged commit, rather than inventing a mechanism from the diff.
- Read the durations before assuming which cause you have: `test/judge-runner.test.ts` unrefs a 60s timer, load-bearing for wall time but not for the cap (an idle timer holding the event loop open is not body duration), while `agent/test/fake-api.ts` records the other one, a leaked listening handle on musl with every subtest passing.

## `npm ci` / `npm install` in `agent/` clobber the host's `agent-browser`

`agent/package.json` pins `agent-browser`, and that package's `postinstall` rewrites `/opt/homebrew/bin/agent-browser` into whatever `node_modules` just installed it, over the brew formula's symlink. Both commands do it, so adding a devDependency triggers it too; delete the worktree afterwards and the CLI is off `PATH` host-wide with a dangling link.

- npm 11.17's `npm warn allow-scripts N packages have install scripts not yet covered by allowScripts:` naming `agent-browser` is advisory: the postinstall ran anyway.
- `web/` is not exposed: `agent-browser` is in `agent/package.json` and in neither `web/package.json` nor `web/package-lock.json` (which does carry 4 `hasInstallScript` packages, esbuild x3 and fsevents, none of them this one).
- When you must write `package.json` and the lockfile, use `npm install --ignore-scripts --save-dev --save-exact <pkg>@<version>`; a repo `.npmrc` with `ignore-scripts=false` does NOT override the CLI flag (`agent/src/js-deps.ts`). It skips every package's install scripts, so anything needing a genuine native build stays unbuilt — recover by reinstalling that one package.
- Otherwise do not install at all: a validator needing deps in a throwaway worktree should symlink `node_modules` from a long-lived worktree. No install, no postinstall, no clobber, and faster than `npm ci`.
- Do not assume the `main` checkout has a `node_modules` to borrow. Symlink from any sibling worktree whose `agent/package-lock.json` is byte-identical to yours (`shasum` both first; a mismatch is a version skew the symlink would silently import), or run `npm ci --ignore-scripts` in the `main` checkout to populate a borrow source.
- Matching lockfiles is necessary but not sufficient: the source worktree's installed tree can be stale even when its lockfile matches. After linking, run `task deps-check:agent` in the borrowing worktree before a gate. If it reports version drift, remove the symlink and run `npm ci --ignore-scripts` in the target worktree (or refresh the source tree); never treat the matching hash as proof that dependencies are current.
- The tell is silent: a clobbered link still resolves while the worktree exists, so `agent-browser --version` answers happily and differs only in the version printed (the npm pin vs the brew formula). The check that discriminates is `ls -l /opt/homebrew/bin/agent-browser` — target under `/opt/homebrew/Cellar`, or under somebody's `node_modules`?
- Repair with `brew unlink agent-browser` then `brew link --overwrite agent-browser`. Each alone fails: `brew link --overwrite` answers "Already linked" and refuses; `brew unlink && brew link` removes 0 symlinks and then refuses because a file is in the way. The repair does not hold — the next `npm ci` in `agent/` undoes it.
- To drive a browser without that cycle, call the Cellar binary directly: `/opt/homebrew/Cellar/agent-browser/<version>/libexec/bin/agent-browser`, which no npm postinstall touches.

## Reading `node --test` output

- It prints `ℹ fail 0` while tests are failing, when they fail by TIMEOUT: the failures surface under `✖ failing tests:` and go uncounted in the tally, while `$?` is 1 throughout. Read the exit code and the named failing tests, never a bare tally. Mirror image of the `PASS=0` trap in `.claude/rules/go.md`.
- The unit stage also writes `agent/.test-report/<id>/` (newest: `latest.json`) and prints its `summary.txt` at the end of that stage: read that, not the spec log. `progress.json` is live while tests run. It covers the unit stage only (the gate verdict is task's exit code); a missing summary or `running`/`incomplete` is never green. `HUNG` names a file whose tests ended but whose process never exited, stopped after 10 min of silence once every other file finished.

## macOS: the Codex M4 P layer runs in a Linux container

- The M4 P-layer conformance tests (`e2e/codex-m4/{startup-smoke,policy-real,native-bypass}.test.ts`) drive the pinned Linux `codex` binary, so they cannot run natively on macOS.
- On macOS, `task gate:agent` / `task test:codex-m4` auto-route that P leg through a pinned Linux container (a `platforms: [darwin]` command running `e2e/codex-m4/run-macos-linux.ts`); the U-layer tests still run natively. `task test:codex-m4:macos` is the standalone maintainer entry for the same container path.
- Prerequisite: a working Docker on the macOS host. Missing Docker, an unsupported architecture, or an unexpected `/etc/codex` is a hard failure (loud throw), never a silent platform skip.
- On Linux (the worker/CI) nothing changes: the P files run natively in the single `test:codex-m4` invocation.

## Worker runtime

- The guardrail DENIES reading the process environment (bare `env`), the process table (`ps` / `pgrep`) and `/proc` — `agent/src/guardrails.ts`, `REASON_ENV` / `REASON_PS` / `REASON_PROC` — because they leak the worker's join token. A trace that burned a retry on a denied read is showing the environment, not a broken tool.
- The base image is `node:26-alpine` (`agent/templates/base/Dockerfile`), but do not assume BusyBox limits: the baked toolchain at `/opt/uzi-toolchain/bin` is FIRST on the agent PATH and prepends GNU `coreutils` (so GNU flags such as `ls --time-style=full-iso` work) plus `file`, `perl` and others (`agent/devbox-global/devbox.json`, guarded by `toolchain-guard.tsv`).
- Guardrail invariant #6, `settingSources: []`, is enforced by `semgrep/settings-sources-isolation.yml` at every SDK query site under `agent/src/`. It fires on an explicit widening (`settingSources: ["project"]`, or a variable in that position) but does NOT catch an omitted key, since the SDK default is fail-open and loads every source, including a cloned repo's `.claude/`. Full boundary in [`docs/security-gate.md`](../../docs/security-gate.md).
