# ADR-122: Checkpoint pushes are brokered through the api, not run on the worker

**Status**: Accepted (design decision; PRD #122 M8 is deferred, so this records the
decision ahead of implementation). Since implemented by PRD #122 M8 and the #4910 extension
below; the deferral is the state when this ADR was written. Supersedes the "no credentialed
mid-run push" conclusion of PRD #110 for the checkpoint case, by a route #110 did not consider.
**Date**: 2026-08-07
**Deciders**: a three-agent, code-grounded security review (researcher + auditor +
architect) that reached a unanimous recommendation; team lead; Vlad (maintainer),
who requested per-checkpoint publish "as secure as possible".
**PRD**: [PRD #122](../prds/done/122-milestone-structured-runs.md), milestone M8 and
Decision 14 — this ADR carries only the decision, its security invariant, and the
alternatives, because each alternative reads as attractive again to anyone who has
not walked the single-uid k8s attack.
**Numbering**: `0122` is a PRD number (`prds/122-*.md`), like `0035`/`0042`/`0065`;
`0106` is an issue number. ADRs are numbered by their tracking item.

## Decision (summary)

M8 publishes the run's branch to origin at each milestone checkpoint so work
survives a **different** worker re-claiming the run (which M6's fetch-back cannot:
its `refs/uzi-runner/<branch>` tracking ref lives on one worker's PVC — #218 R1).

The checkpoint push is **brokered through the api**, not run on the worker:

1. After M6's reap + `fetchAgentBranch`, the worker already holds the agent's
   objects in its own bare as `refs/uzi-runner/<branch>` with **no credential**.
2. The worker ships the delta pack (`origin/<branch>..refs/uzi-runner/<branch>`) to
   a new, **authorization-scoped** `POST /api/worker/runs/{id}/publish` — scoped to
   the run's own repo and branch via the worker join token that already scopes
   claims. A worker can never ask the api to push an arbitrary repo or ref.
3. **The api pushes to origin with the PAT it already decrypts** (`secretbox` lives
   in the api), through a pure-Go smart-HTTP client (go-git), reusing the existing
   `FORGE_ALLOWED_BASE_URLS` SSRF allowlist. **Target ref: superseded 2026-08-08 by
   PRD #122 Decision 15** — the push goes to a checkpoint ref no workflow watches
   (`refs/uzi-checkpoints/<branch>`), never forced, so CI fires on NO forge; the
   original `refs/heads/<branch>`+`ci.skip` was GitLab-only (see the ci.skip
   consequence below).

No PAT-bearing git child ever runs under the agent-reachable uid.

## Context

On hosted k8s (PRD #58, the primary runtime) the worker is single-uid: **agent uid
== worker uid == 10001**, no `CAP_SETUID`. The PAT reaches the worker in the claim
and enters a process environ only when the worker spawns a git child for a push
(injected as `GIT_CONFIG_VALUE_n = "Authorization: Basic …"`). Any same-uid process
can read that child's `/proc/<pid>/environ` with a plain `open()`/`read()` — seccomp
`RuntimeDefault` + `Drop ALL` blocks `ptrace`/`process_vm_readv` (the heap) but not
a same-uid environ read.

PRD #110 closed mid-run push on exactly this ground. Decision 8 argued that reaping
the agent tree before the push restores "temporal closure". The 2026-08-07 review
**demonstrated that the reap is escapable**: `killAgentTree` process-group-kills
only the SDK CLI pid, and a `setsid`/new-session child (writable as an unscanned
script file, then `setsid bash loot.sh &`, both ALLOWED by the guardrail) escapes
the group kill, survives across checkpoints, and reads the next push child's
environ. M8 would turn today's single end-of-run push window into **N windows
interleaved with a re-spawning agent** — the exposure multiplied, not merely
repeated.

uzi's architecture already names the api as "the sole holder of secrets/keys", with
workers outbound-only to the api. That is the boundary this decision reuses.

## The security invariant

> No forge PAT may be present in the environment or memory of any process the
> untrusted agent can read (same uid + pid-namespace) while any agent-controlled
> process is alive.

On single-uid k8s this is satisfiable two ways: **temporal** closure (prove no agent
process is alive at the push instant) or **spatial** closure (keep the PAT out of
the worker's process space entirely). Reap-then-push attempts the temporal form and
fails it, because it depends on `killAgentTree` catching a `setsid` escapee at each
of N windows. The broker achieves the **spatial** form — the PAT never enters the
worker for the push — which does not depend on the reap being complete, and is
therefore strictly stronger.

## Consequences

- **Extended twice, both CAS and never-forced.** [ADR-1810](1810-checkpoint-retention-follows-custody.md)
  adds a ref-create primitive for custody-retained checkpoints; [ADR-1867](1867-failed-run-salvage-ref.md)
  reuses that primitive, widened to a third namespace, for failed-run checkpoint salvage.
- **The api gains its first git capability and its first outbound git push.** It has
  only ever spoken forge REST; the broker adds a pure-Go smart-HTTP push client
  (go-git) and a binary/pack upload endpoint (the existing worker→api channel is
  JSON-only, `DisallowUnknownFields`, 1 MiB cap). New surface on the
  secret-sensitive component — but the api already holds every PAT, so this adds no
  new *secret* exposure, only new code to audit (pin + vendor + govulncheck).
- **The api image stays distroless-static.** A 2026-08-07 source check confirmed
  go-git's `PushOptions.Options` (a `map[string]string`, not the `[]string` first
  recorded — corrected 2026-08-08 against v5.19.2, wire-encoded as `[]*Option`)
  carries git push-options, so `ci.skip` is expressible with no git binary. (Moot
  under Decision 15, which uses no push-option, but the source claim was wrong.)
  Adding a git binary was considered and rejected: it
  would fatten the secrets-holder's base image and CVE surface for no capability the
  pure-Go path lacks. (The git-binary cost is image posture, not a new PAT-leak
  vector — the api has no untrusted co-resident, unlike the worker.)
- **`ci.skip` is GitLab-ONLY among all three forges; the zero-extra-pipelines
  guarantee is broken for the SHIPPING Forgejo driver today, not just future GitHub
  (added 2026-08-07; PRD #238 R8; corrected same day after the maintainer noted
  Forgejo).** "go-git carries the push-option" is confirmed; "the push-option skips
  the pipeline" is a **GitLab-only** fact. Verified from source: **Forgejo Actions
  (= Gitea Actions) skips only via a commit-message marker** (`commit.MessageRaw`
  matched against `setting.Actions.SkipWorkflowStrings`, default `[skip ci]`/
  `[ci skip]`/`[no ci]`/`[skip actions]`/`[actions skip]`; `services/actions/
  notifier_helper.go`, no push-option path), and **GitHub Actions likewise has no
  push-option skip** (docs.github.com, marker-only). So a brokered checkpoint push
  fires a fresh Actions run on **any Forgejo repo now** (uzi's CI-fix loop is wired
  for Forgejo Actions, PRD #65) and **any GitHub repo once #238 lands**, feeding
  uzi's CI-fix watcher a spurious in-flight/red build. **The marker is not a clean
  substitute for the push-option:** off GitLab the only skip lever is a
  commit-message marker, but the broker pushes the agent's *real* commits to
  `refs/heads/<branch>`, so marking the pushed head means rewriting the tip (→
  non-fast-forward → the force-push this ADR forbids) or stacking a throwaway marker
  commit (same divergence) — both fight the never-forced invariant that GitLab's
  content-free push-option respected. The **forge-agnostic fix is to publish
  checkpoints to a ref no workflow watches** (a `refs/uzi-checkpoints/<branch>` on
  origin, mirroring the local `refs/uzi-runner/<branch>` tracking ref): workflows
  trigger on `refs/heads/*`/tags/PRs, not arbitrary refs, so CI fires on **no** forge
  and only the end-of-run push to `refs/heads/<branch>` triggers a pipeline — no
  push-option and no marker needed anywhere. **CHOSEN 2026-08-08 (PRD #122 Decision
  15), validated on GitLab by probe:** GitLab accepts a
  `refs/uzi-checkpoints/*` ref and fires zero pipelines for it (vs one for
  `refs/heads/main`), and a pure-Go go-git v5.19.2 smart-HTTP send-pack over HTTPS to
  the same forge round-trips. Residual on the push-permission question: the probe
  pushed as an OWNER, so a **Developer**-role bot pushing a non-`refs/heads/*` ref is
  high-confidence (custom refs are not protectable) but proven only at M8 impl on the
  worker with the bot PAT; Forgejo/GitHub still to check. Belongs at the driver/broker
  layer.
  **Consequence for M8's own validation plan:** a real send-pack against
  GitLab cannot catch this — it is the one forge where `ci.skip`
  works — so M8 must additionally validate the suppression against a Forgejo (and
  later GitHub) target, or ship the marker-based path from the start.
- **`main` is still never touched**, the bot's Developer role is unchanged (it can
  already push non-protected branches, which is how the worker pushes today), and the
  end-of-run push + MR path is unchanged. This is not a privilege change.
- **The uid split (#51/#58) is no longer a dependency** but remains the primitive
  that would let M8 retire the broker and publish with a plain worker `git push`,
  safe by construction — #110's named revisit condition.
- **Fallback**: if a real-forge go-git send-pack proves fragile, Option A
  (worker reap-then-push) is the validated fallback, but only hardened with
  `hidepid=2` on the worker's `/proc` and a cgroup-based reap that catches the
  `setsid` escape.

## Alternatives considered

- **Worker-side reap-then-push (Decision 8 / Option A).** Rejected as primary: the
  reap is escapable (demonstrated), so it does not meet the invariant for N
  interleaved windows. Retained as the hardened fallback.
- **Infisical agent-vault (forward-MITM credential proxy).** Rejected: its own docs
  require the vault on a separate host/uid, which single-uid k8s cannot provide;
  it needs a network egress lock uzi lacks (the agent can `unset HTTPS_PROXY`; egress
  is CIDR-open, the tracked #50 residual); MITM needs the git client to trust a
  planted CA; git-push-over-HTTPS injection is undocumented; and it moves push
  capability *to* the agent (placeholder credential), weakening the SDK deny-`git
  push` guardrail. Strictly more attack surface than the api boundary uzi already
  has.
- **Short-lived / scoped push tokens** (GitLab project-access or job tokens).
  Rejected as infeasible under the deliberately-minimal Developer bot: minting
  project-access tokens needs Maintainer/Owner, PAT minimum expiry is 1 day (not
  per-checkpoint), and CI job tokens cannot `git push`. Elevating the bot to mint
  them is a net security loss.
- **Forge REST Commits API** (`POST …/repository/commits` with `actions[]`),
  server-side. Rejected: squashes each checkpoint into one synthetic commit (loses
  agent history), collides non-fast-forward with the end-of-run real `git push`, and
  needs a Forge-interface change across both drivers and five test fakes. The
  pack-shipping broker preserves real history and stays fast-forward-compatible with
  the final push.

## Extension (2026-12-02, #4910): disk-backed request scratch, publication slots and the api memory budget

**Problem.** The broker built every request's object store in memory, and the api admitted
any number of live checkpoint uploads at once. The container limit (`1Gi`) was sized for
"a few concurrent publishes". Measured on the commit before this change (the in-memory
store), one live publish of a repository whose tip holds a delta chain of depth 50 of
32 MiB objects (with a near-cap upload) took 3167 MiB of gate memory by itself, the heap
grew about 1.4 bytes per byte of fetched tip and about 5 bytes per byte of the largest
object, and five overlapping publications of that repository (one live, two held, two
terminal, through the real handlers) were OOM-killed in an 8 GiB container
(`hmix-full-D50x32`). The owner chose a
**disk-backed object store** over refusing individual large objects or writing a custom
indexer, and measured the result before fixing the limit. The operator-facing form of all of
this is [docs/configuration.md](../docs/configuration.md#api-memory-budget-issue-4910).

### Decisions

1. **Disk-backed, request-scoped scratch on an `os.Root` handle.** Each request gets a
   private `req-<32 hex>` directory under `<UZI_BROKER_SCRATCH_DIR>/uzi-pushbroker`, which
   is `0700`, a real directory owned by the api's user, and held under an exclusive lock
   taken at boot (two processes must never share a scratch root). go-git runs on a
   billy adapter over the request's `*os.Root`, so every access is relative to the handle
   and a swapped directory or symlink cannot redirect it. The adapter returns `os.Root`'s
   errors unwrapped (go-git detects absence with `os.IsNotExist`, which does not see through
   `%w`) and reports root-relative `Name()`s (go-git reopens files by name). Boot removes
   the `req-<32 hex>` directories a crashed process left. A held or terminal prepared pack
   owns its open store until after its send, so scratch occupancy extends through the send
   (R2). The store settings are kept (`ExclusiveAccess` false, `KeepDescriptors` true,
   `LargeObjectThreshold` 1 MiB, object LRU 8 MiB): no tuning was measured, so no default
   changed. `newOriginRemote`, `eval_fetch`, the eval artifact publication and `agentsource`
   still use an in-memory store.
2. **Install after fetch success.** A fetched pack is written to a reserved temporary file
   and indexed synchronously, only after `FetchContext` returns nil. A cut connection, a
   fetch error, a done context or `already up to date` installs nothing, and no go-git
   goroutine touches the store. The install also requires the pack's last 20 bytes to be the
   checksum the parser computed and the SHA-1 of every byte before them to equal it: the parser
   never reads past the trailer it finds, so a valid pack followed by further bytes passed the
   first check alone. The refusal is an install error (retryable, not `busy`: live `500`, held
   and terminal `forge_unavailable`), and it applies to fetched packs only. The worker's pack
   is applied through `packfile.NewParserWithStorage` under a recover that turns a panic into
   `ErrPackInvalid`; thin-pack acceptance is unchanged.
3. **Ancestry fails closed through the advertised set and an I/O latch.** `resolveHash`
   became `resolveExpected(repo, name, expected)`. A ref the fetch did not advertise
   resolves to the zero hash (absent), as before. A ref it advertised and fetched must
   resolve to a non-zero hash: any error, `ErrReferenceNotFound` included, fails `Publish`
   before the ancestry checks and before the send. This closes a fail-open: go-git's
   `DotGit.Ref` turns any loose-ref read failure into a `packed-refs` lookup, a request
   store has no `packed-refs`, and that lookup returned a bare `ErrReferenceNotFound`
   that the old rule read as "the ref is absent". A separate **I/O latch** records the errors
   the request's OS calls return (not `io.EOF`, not-exist, exist, the adapter's own budget
   refusals, or `ENOSPC`/`EDQUOT`), logs the first errno once per request, and is checked,
   deferred, on every pre-send return of `Publish`, `prepareFetchedPack`, `PrepareHeldPack`
   and `PrepareTerminalPack`, and once before the send. A set latch turns the result into
   `ErrScratchIO` (live `500`; held and terminal `forge_unavailable`, retryable) and
   releases the store, so a disk error the latch records does not become a stored
   `foreign_tip`, `pack_invalid` or `ci_config_guard` refusal. Budget and `ENOSPC` sentinels
   and context errors keep their precedence.
4. **A 500,000 fetched-object cap.** The broker checks the declared object count once the
   first 12 bytes of the pack header have accumulated, and again before parsing, and
   aborts the fetch above `maxFetchedObjects = 500_000`. The cap bounds the parser's
   per-object index metadata, which the disk budget does not limit (it reuses
   the terminal walk's 500,000-object precedent). The refusal is `ErrFetchedPackTooLarge`,
   answered as `busy` (R2). **Contract change:** the cap counts the union of the depth-1
   base snapshots, so a terminal tip whose fetched bases alone exceed 500,000 objects now
   gets the retryable `429` `busy` instead of the definitive `422` `walk_too_large`; a tip
   that exceeds the count only because of the worker's pack still gets `422`.
5. **Margin accounting, not a filesystem-proof bound.** The broker reserves bytes before
   each write (chunks of at most 1 MiB, plus one measured allocation unit per file or
   directory created), against the request budget and the process total under one mutex, and
   after each phase (fetch-and-install, worker-pack apply), on success and error exits alike,
   raises the request's charge to the walked `st_blocks` of its own directory. The
   reconciliation is also a refusal: a walk that leaves the request's charge over its own
   budget returns `ErrScratchRequestBudget`, and one that raised the charge and left the
   process total over its budget returns `ErrScratchExhausted` (whichever request's charge put
   it there), each recorded as a refusal like a refused reservation, so the phase fails before
   any marker or send. A walk that raised nothing is not refused for the total. A charge is
   lowered only by a verified cleanup (or by a `begin()` that created nothing), so a raised
   charge stays until then; a cleanup that
   cannot be verified stays charged in a retry list that a background loop drains. In the
   chart the process total is 50% of the volume's `sizeLimit` and one request gets the
   smaller of 1 GiB and that total. Allocation the reservations under-count until the next
   reconciliation is covered only by the margin (R7): the refusal comes after the bytes are on
   disk.
   A refusal on any of these grounds is answered before anything is sent: the live publish
   answers `200` `skipped: busy`, and held and terminal answer the slot refusal's own
   `429` `busy`, before any publication row, invoke marker or terminal binding exists
   ([ADR-2545](2545-failed-run-held-publication.md), [ADR-4007](4007-terminal-preservation.md)).
   The end-of-fetch reconciliation runs before the live publish's already-current check, so a
   live publish of a tip the origin already holds answers `busy` too when its fetch overran
   (R2).
6. **One live upload at a time, and a `200` `busy` skip.** `POST /api/worker/runs/{id}/publish`
   admits one upload per api process. A request that finds the slot taken after a 3 s wait
   has its body drained (capped at the pack limit, never buffered) and, once the drain
   completes, gets `200` `{"published": false, "ref": "", "skipped": "busy"}` rather than
   queueing (a body over the cap gets `413`, one not fully received by the upload deadline
   `408` and any other read failure `400`, as the admitted path's body read would answer): the live
   checkpoint is best effort, and the worker sends a busy skip once, records no tip and never
   treats it as confirmed, so a later checkpoint attempt publishes the work. The slot is taken
   before the body is read and held through the publish's return, its detached tail included,
   and a client that cancels does not free it.
   Held and terminal keep their existing pool of four, one in flight per worker. The two caps
   are fixed in code: a release that raises either must raise the api memory limit with it.
7. **`GOMEMLIMIT` at 90% of the memory limit** in the chart, so the collector works harder
   before the container limit instead of growing past it between collections. It is a soft
   limit and does not replace sizing the limit.
8. **The api memory limit is `6Gi`, set from measured evidence.** At the previous `1Gi`
   limit the owner gate fires (see "Budget"); the owner raised the limit rather than cut
   the slots. `6Gi` was first chosen from an earlier run of the same harness (`G` about
   3.9 GiB) whose raw records were lost; fresh runs re-measured every term and re-validated
   it with headroom over the measured `G` (3968.0 MiB, the largest of the three full-matrix
   sets: 6 GiB 3968.0, 5 GiB 3727.8, 8 GiB 3804.7; the 6 GiB and 5 GiB sets ran on the code
   this change ships and the chart's scratch budget). It is not the smallest limit that
   passed: `5Gi` passed the same checks, and `4Gi` was not run. `6Gi` was kept over `5Gi`
   because `G` is 71.8% of 90% of `6Gi` against 86.1% of 90% of `5Gi` (73.2% against 87.8%
   under the noise-sensitive `G` of 4047.5 MiB, each `P` term at its largest over the five
   candidate sets), and
   `B` = 320 MiB is an assumed, unmeasured baseline. Going below `5Gi`, raising a slot cap or
   a pack, object or advertisement limit, or changing the request store's settings (open
   descriptors, object cache, large-object threshold) needs a re-measurement with
   `scripts/broker-mem-evidence.sh`.

### Stated ceiling and tested range

The ceiling is stated for the tested range only. Its terms are the fixed ones (the 96 MiB
parser cache, the object LRU, pools), the object-count term (bytes of index metadata per
object, up to the 500,000 cap), the largest-object transient, the delta-chain transient by
depth, the copy of the worker's pack, and the open store during the send. Measured shapes:
heap is flat in fetched tip bytes (1.7 to 3.1 MiB from 16 to 256 MiB of tip, against 24.7 to
364.1 MiB before); the count term grows with the object count up to the cap (414.2 to 590.6 B
per object over the series, 513.7 B per object and 245.0 MiB at 500,000 objects, measured
directly, against 770.5 B and 367.4 MiB before); the largest object costs about 1.0 B per B
(97.6 MiB at 96 MiB, against 468.5 MiB before); a delta chain grows the heap with its depth,
sublinearly in the range measured (depth 1 to 50 is a factor of 10.7 at 8 MiB objects and 4.6
at 32 MiB objects; depth 50 of 32 MiB objects is 448.4 MiB, against 2811.7 MiB before).

| Axis | Tested up to | Beyond it |
|---|---|---|
| Delta chain depth | 50, measured only with objects of 8 and 32 MiB, on the pack the api installed for every broker-level record with a chain (15 records, each equal to the designed depth and to the host replica's); the handler-level cases fetch the same fixture but carry no installed-depth figure of their own | Not bounded (R1) |
| Largest object | 96 MiB, as a single blob without a delta chain; a chain was measured only with objects up to 32 MiB | Not bounded (R1) |
| Fetched objects | 500,000, measured directly (499,990 on the terminal path) | Bounded by the cap |
| Advertised refs | 200,001 (live, held); 12,001 (terminal): a tested point, not a bound, since the 1 MiB cap covers that path's preflight, read-back and reconcile listing, not its fetch's own advertisement or any send's discovery | Not bounded on any path (R8) |
| Worker pack | about 59 MiB near-cap, and a 49,104-object pack (the cap is 50,000) | The pack caps |
| Terminal body | an escaped body within 4,097 bytes of the body cap (90,522,967 of 90,527,064 bytes), decoded in the handler before the broker | The body cap |
| Overlap | 1 live with 2 held and 2 terminal through the real handlers, broker and service (`hmix-full`, 64 MiB-tip and depth-50 fixtures); 1 live with 4 held or terminal, broker only (64 MiB-tip fixture); 4 simultaneous live uploads through the real handlers: `hmix-live4` (1 admitted, 3 drained busy, all 4 active at the peak) and `hmix-live4p` (production 3 s slot wait, all 4 started together; 2 admitted and 2 busy on the 64 MiB-tip fixture, 1 and 3 on the depth-50 fixture) | The slot caps |

**Per-publish ceiling.** Inside the table above, one publish's Go heap Δ was at most about
636 MiB in any of the 44 single-request case ids (`live-*`, `single-*`, `ceil-*`, `hterm-*`)
in each of the three full-matrix sets (132 records; 635.5 MiB, `single-term-D50x32`, at 6 GiB; 635.3 MiB,
`single-live-D50x32`, at 8 GiB), and its gate Δ at most about 707 MiB (706.5 MiB,
`single-live-D50x32`, at 8 GiB). Per path at 6 GiB: live 635.4 MiB of Go heap Δ (gate Δ 700.0),
held 580.7 (642.9) and terminal 635.5 (683.9). Every one of those maxima carried the near-cap
worker pack (61,885,277 B, one 32 MiB object); the largest case with the small worker delta
is `live-D50x32`, 512.3 MiB of Go heap Δ and 547.4 MiB of gate Δ at 6 GiB. The ceiling does
not hold beyond the range: the heap grows with the largest object (about 1.0 B per B), the
delta chain (its depth and the size of the chained objects, R1), the object count up to the
500,000 cap (about 245 MiB at the cap) and the advertisement (about 348 B per ref, R8), and
only the object count is bounded.

`hmix-live4p` is an added production-timing variant of `hmix-live4`, the original 4-upload
case, which forces the slot wait to 0, sends the first upload 400 ms ahead and stalls the
bodies of the other three after 1 MiB until the first is answered (they are routed to the busy
drain at once; a narrower case than production). `hmix-live4p` records
the admitted and busy counts and requires that every busy body drain overlaps an admitted
request, and it deliberately does not require all four uploads to be active at the peak: a
busy request answers after the 3 s wait while the admitted publish runs longer. At 8 GiB the
disk store's gate Δ is 383.1 and 391.8 MiB (64 MiB-tip) and 678.2 and 673.2 MiB (depth-50)
for the two cases; the in-memory store admits all four uploads (1880.7 and 1806.5 MiB, and
7545.2 and 7788.5 MiB).

### Budget

The budget covers overlapping live, held and terminal publications. Measured for #4910 on one
host (Linux 6.12, ext4, Go 1.27.4), one container per case, `GOMEMLIMIT` at 90%, measured
with `scripts/broker-mem-evidence.sh`; single samples that vary: the six cases that drive `G` (the three
depth-50 singles, `hmix-full-D50x32` and, for `P_svc`, `hmix-full-O64` and `mix-c`) differ in
gate Δ between the five candidate sets by 70.7, 56.1, 64.3, 187.0, 108.5 and 56.6 MiB
(`single-live-D50x32`, `single-held-D50x32`, `single-term-D50x32`, `hmix-full-D50x32`,
`hmix-full-O64`, `mix-c`). The runs were, at 4e366196b (a commit of the pull request for issue #4910,
as is b1b8b5c9d below), the candidate and the in-memory store (the base 6e8d7ab5d plus the harness
overlay) on the full 60-case matrix at 8 GiB (the in-memory store's `hmix-full-D50x32` was
OOM-killed even there), the candidate on a 25-case selection at 6 GiB and 5 GiB, and both
trees on a 15-case pass at 1 GiB; and, on the code this change ships (built from b1b8b5c9d),
the candidate on the full 60-case matrix at 6 GiB and at 5 GiB with the chart's scratch budget (`--scratch-total` and
`--scratch-request` 1 GiB each; 120 records, all valid, none re-run). `4Gi` was not run. The
8 GiB matrix and the 25-case selections ran on the broker's built-in scratch budget (2 GiB in
total, 1 GiB per request; the harness left it unconfigured); in every set the five-way mixes'
scratch peaked at 616.0 MiB, and no case was refused for scratch.
"Gate" is `anon + shmem + kernel + sock + file_dirty + file_writeback`, and Δ is a peak minus
the container's idle baseline. Each full-matrix set gives its own `G`, and the budget is the
largest, the 6 GiB set's. In a 6 GiB container the worst single of each kind is the depth-50
chain of 32 MiB objects with a near-cap worker pack: `P_live` 700.0 MiB, `P_held` 642.9 MiB,
`P_term` 683.9 MiB (5 GiB: 635.8, 635.9, 655.5; 8 GiB: 706.5, 639.4, 635.8).

`P_svc` is 42.48 MiB per call (29.96 at 5 GiB, 44.07 at 8 GiB). With stub brokers the service
layer costs 1.25 MiB per call in a five-way mix (0.35 to 0.93 MiB per single call at 6 GiB), but
the full path (real handlers, real broker, production-wired service, Postgres) cost 212.4 MiB
more than the broker-only mix of the same composition started together on the 64 MiB-tip
fixture at 6 GiB (`hmix-full-O64` 1820844032 B against `mix-c` 1598132224 B), for a cause the
evidence does not isolate: the gap holds everything the handlers add beyond the service (body
read, JSON decode), not the service alone. The same pair measured 149.8 MiB more at 5 GiB and
220.4 MiB more at 8 GiB, and 61.1 and 127.4 MiB more in the earlier 6 GiB and 5 GiB selections;
`mix-d`, the same composition staggered 100 ms, gives gaps of 102.6, 53.8 and 88.0 MiB at 6, 5
and 8 GiB (-34.3 and 99.6 in the selections), smaller than the 212.4 used. The full-path gap
replaces the stub figure, which underestimates it, and each set's own gap is spread over five
calls (6 GiB: 222711808 B / 5 = 44542362 B). No broker-only mix ran on the depth-50 fixture.

```text
Δ_additive = (P_live + P_svc) + 4 × (max(P_held, P_term) + P_svc) = 3648.0 MiB
Δ_max      = largest Δ over every candidate case except
             selftest-oom (control-scratchwrite included)           = 3149.9 MiB
G          = B + max(Δ_additive, Δ_max) = 320 + 3648.0            = 3968.0 MiB (3.87 GiB)
```

`B = 320 MiB` is the api's scheduling request, assumed and not measured. `Δ_max` is the
full-path mix of 1 live, 2 held and 2 terminal on the depth-50 fixture (`hmix-full-D50x32`),
the largest gate Δ of the 59 candidate 6 GiB records other than the self-test. The
scratch-write control (gate Δ about 1054 MiB) is one of the 59 and does not change the maximum.
`G` binds on the additive model, not on a measured case: on that
fixture the additive sum is 498.0 MiB above the measured mix (291.9 MiB above with the stub
`P_svc`), and the measured-only reference `B + Δ_max` is 3469.9 MiB (3.39 GiB). The one place
the broker-only figures fall below the full path is the 64 MiB-tip pair that supplies `P_svc`.
With the stub-broker `P_svc` (1.25 MiB per call) `G` is 3761.8 MiB (3.67 GiB), so the choice
adds 206.1 MiB. Taking each `P` term at its largest value over the five candidate sets
(`P_live` 706.5, `P_held` 692.0, `P_term` 700.1, with the largest full-path `P_svc`, 44.07)
gives `G` = 4047.5 MiB (3.95 GiB), 73.2% of 90% of `6Gi`. Out of the budget: the analytics
spike, the eval path and `agentsource`.

**Owner gate.** It fires when `G` exceeds 90% of the limit, when any case's `memory.peak`
exceeds 90% of it, or when any case is OOM-killed (`outcome` `oom_killed`) or records a
`memory.events` `oom` count without a kill (`oom` and `oom_kill` must both be zero). The
deliberate harness self-test (`selftest-oom`) is excluded from the last two rules: it is killed
on purpose and reaches the limit by design, with `memory.peak` at 100% of it in every set.
At `1Gi` it fires on the first two rules: `G` is 430.6% of 90% of the limit (921.6 MiB), and
the four broker mixes and the scratch-write control pin `memory.peak` at 1024.0 MiB (the disk
store is not OOM-killed there). The owner decided to raise the limit and keep the slots at 1
live plus 4 held or terminal. The options not taken were fewer held or terminal slots, a
bounded terminal decode, a lower object cap and a bounded advertisement reader on the fetch and
send paths. At `6Gi` the
rule holds (`G` is 71.8% of 90% of the limit; `GOMEMLIMIT`, 5529.6 MiB, is 1561.6 MiB above
`G` and the 6144 MiB limit is 2176.0 MiB above it), and, outside the self-test, the disk-store
build ran with no OOM and no reclaim at container limits of 5 GiB (the 60-case matrix on the
code this change ships and the chart's scratch budget, highest `memory.peak` 3088.4 MiB), 6 GiB
(the same, 3268.1 MiB) and 8 GiB (the 60-case matrix at 4e366196b on the built-in budget, 3216.4 MiB;
none of these peaks counts the self-test). The smallest limit with `G`
at most 90% of it is 4.31 GiB, so the next whole GiB, `5Gi` (86.1%), also passed; `4Gi` was
not run and its `G` share is 107.6%. The in-memory store was OOM-killed at `1Gi` on the depth-50 singles
and on the four five-way mixes, and at 8 GiB on the full-path mix of the depth-50 fixture.

The disk store adds page cache that the in-memory store never had. A control that writes 1 GiB
of scratch with no broker raised `memory.peak` by about 1 GiB (1071.7 MiB at 8 GiB). The dirty
part counts in `G`; clean cache does not, and is reclaimable. Reclaim under a hard limit was
observed in one run per tree (the control at a `1Gi` limit completed with 4,133 `max` events
and no OOM; at its `memory.current` peak 918.9 MiB of its 982.9 MiB of file pages were clean)
and is not guaranteed.

The terminal body decode is reported apart from the whole request: with an escaped body within
4,097 bytes of the body cap the decode phase peaks at a gate Δ of 287.1 MiB (64 MiB-tip
fixture) and 291.6 MiB (depth-50), against 422.0 and 633.5 MiB for the whole requests (68% and
46%); the same pack in a plain body peaks at 190.3 and 192.6 MiB in the decode (43% and 31% of
445.6 and 616.9 MiB).

### Residual risks

- **R1. Object and chain terms are not bounded.** go-git v5.19.3's indexer inflates every
  fetched object whole and recurses through delta chains, one buffer per level, up to
  `maxDeltaChainDepth` = 4095. The scratch budget counts disk, not heap. The budget is sized
  only from the tested range (a single object up to 96 MiB, delta chains up to depth 50 of
  objects up to 32 MiB, up to 500,000 objects). The cap bounds the count term at about 251 MB
  per request (502 B per object in an audit; 513.7 B per object, 256.9 MB, measured), but five
  concurrent requests at the cap would need about 1.25 GB, so the cap is a safety bound, not a
  budget fit by itself. Measured at 6 GiB, the worst single at the cap is 447.5 MiB of gate Δ
  (`single-term-Ccap`), below the 683.9 MiB (`P_term`, before `P_svc`) the budget already
  charges each held or terminal slot for the depth-50 chain, so five of them (2237.6 MiB,
  2.2 GiB, derived) fall inside the additive term. A five-way mix at the cap was not run, no
  broker-only five-way mix ran on the depth-50 fixture, and no five-way mix ran on a ref-heavy
  fixture.
- **R2. Deterministic per-request overflow.** A snapshot larger than the per-request budget
  gets `busy` on every attempt, and each attempt holds a slot and uses shared budget while it
  runs. The same `busy` applies to a fetched pack declaring more than 500,000 objects, and to
  a request whose phase-end reconciliation finds it over a budget, which includes a live
  publish of a tip the origin already holds when its fetch overran. A worker
  pack near `maxPackObjects` (50,000 loose objects; the measured pack held 49,104) charges
  about 200 MiB (197.3 MiB of scratch measured) and its live publish took 6.9 s on ext4 in the
  8 GiB set (`ceil-apply50k-live`); five at once come to just under the 1 GiB total the chart
  sets by default (5 × 197.3 = 986.5 MiB), so other requests can get `busy` meanwhile. A held or
  terminal request also keeps its scratch until after its send, up to 150 s. The warning
  carries the repository's UUID.
- **R3. Live slot occupancy.** Any authenticated worker can hold the one live slot for its
  upload (up to 60 s) plus the authority's answer. How the slot is shared between runs is a
  fairness question, tracked as #3892.
- **R4. A cancelled run's one-shot shutdown checkpoint is skipped** after a 3 s busy wait.
  Custody is kept.
- **R5. Node disk.** Repository content sits on node disk while a request runs, and after a
  crash until the next boot reclaims it.
- **R6. Node-pressure eviction.** kubelet can evict the pod for node disk pressure before any
  `ENOSPC`, and the broker does not control that.
- **R7. The scratch budget is a margin.** The broker reserves bytes before writing and
  reconciles to walked `st_blocks` after each phase; a reconciliation that finds the request
  over a budget refuses it before any marker or send, but only after the bytes are on disk.
  What the reservations under-count until
  the next reconciliation (filesystem metadata, directory growth, XFS speculative
  preallocation) is covered only by the margin: 50% of `sizeLimit` by default, at least 256Mi
  enforced by the render. On XFS the speculative preallocation of one near-budget fetch can
  use the whole margin transiently, and exceeding the `emptyDir` `sizeLimit` evicts the single
  api replica. This is disclosed, not prevented; the docs advise a larger `sizeLimit` on XFS.
- **R8. The ref advertisement is decoded without a bound**, about 348 B of heap per ref
  (347.6 B measured at 200,001 refs on the live and held paths; an audit estimated 345 B,
  138 MB at 400,000 refs). The 1 MiB cap (`MaxRefAdvertisementBytes`, applied by
  `boundedRefTips`) covers the terminal path's point-in-time preflight, before its base fetch,
  and its confirming read-back after the send, the held and terminal routes' reconcile
  listings (`heldReconcile` through `ListRefTips`, `terminalReconcile` through
  `ListTerminalTip`) and the other `ListRefTips` callers. Uncapped, and so decoded without a
  bound: the base fetch's own (`fetchWantedRefs`: its listing and the fetch's discovery, on
  the live, held and terminal paths), `forwardPack`'s receive-pack discovery before every send
  (all three paths) and the held path's read-back after its send (`listRefTip`). Above the
  measured count the term is unbounded and unmeasured on every path. The 12,001-ref terminal fixture is a tested point, not a
  bound: the preflight refuses an origin already over 1 MiB when it looks, and an origin that
  grows past it later reaches the uncapped reads.

### Not shipped, not claimed

- A per-object size refusal and a custom indexer (the owner's options B and C) are not built;
  R1 stays open for them. The advertisement bound (R8) covers the terminal path's preflight and
  read-back, the held and terminal reconcile listings and the other `ListRefTips` callers, not
  the fetch's own advertisement, any send's discovery or the held path's read-back on the three
  publication paths (the background ref operations, `CreateRef` and the checkpoint deletes,
  also list the origin without it). The live slot's fairness is #3892.
- No filesystem-proof bound on scratch allocation (R7), and no durability or atomicity claim:
  scratch is disposable, custody, attempts, markers and refs stay in Postgres and on the
  forge. Recovery from a process crash or container restart with the filesystem intact is
  claimed; recovery after storage or power loss is not.
- The delta depth is measured on the installed pack for the broker-level records only; the
  handler-level `hmix-*` and `hterm-*` records fetch the same depth-50 fixture but carry no
  installed-depth figure of their own. `B = 320 MiB` is assumed, not measured. Every figure is
  a single sample from one host.
- Not run: `4Gi` (its `G` share is 107.6% by the full-path `G`, 102.0% by the stub one), a
  five-way mix at the object cap, a broker-only five-way mix on the depth-50 fixture, a
  five-way mix on a ref-heavy fixture, a delta chain of objects over 32 MiB, and the 8 GiB
  matrix and the 25-case 6 GiB and 5 GiB selections on the chart's 1 GiB scratch total (they
  ran on the broker's 2 GiB default at 4e366196b; the 6 GiB and 5 GiB full matrices on the code
  this change ships ran on the chart's). `6Gi` is the default chosen with headroom over `G`, not the
  smallest limit that passed.
