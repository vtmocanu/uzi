# ADR-1783: Confirmed run quiescence and attempt-unique clone paths


**Status**: Accepted and implemented (M1-M3)
**Date**: 2026-09-27
**Related**: GitHub issue vtmocanu/uzi#1783

## Amendment 2026-11-23 — #4632: inventory source proof serialized against same-key seeds

The retained-recovery inventory proof runs unmarked runner-uid git in a failed
predecessor's clone. A same-key attempt seed sweeps every non-live path of the
clone key and read that git as unattributed residue, failing the successor.

- **Bare-lock section.** Each clone's proof (before-scan, runner git, after-scan)
  runs as one section under the repository's bare lock `B`
  (`GitCache.withInventorySourceLock`). Lock wait is 30 s; the section budget is
  12 s; every scan in it, the before-scan included, has 3 s, and the status read
  3 s. A nested call, a boundary
  scope that releases `B` itself, an expired lock wait or an active reclaim
  admission refuses `source_lock_unavailable`. A queued seed waits for the
  flight-boundary `A` wait of 30 s (`codexBoundaryDeadlineMs`); each section ahead
  of it adds at most 15 s (12 s plus the seed probe), `B` is FIFO, and there is no
  end-to-end bound.
- **Stage latch.** Work runs as tracked stages. At the deadline, an abort or the
  section's end a latch closes: no new stage or git call starts (the content
  proof polls it before each git call). The stage gate also checks the clock
  (`Date.now() >= deadlineAt`) before each stage, so a continuation running after
  `D` but before the deadline timer fires cannot start another stage. A late
  callback never changes the verdict, and abandoned work stays tracked until it
  settles. A section that cannot show
  its work settled refuses `source_settlement_unproven`.
- **Forced-helper scans.** The section's scans always run through the helper
  (`forceHelper`), because the in-process scan exempts the scanner's own
  descendants and would not see the proof's git.
- **In-memory exclusion.** Before spawning, the section installs an entry keyed by
  (bare, clone key); a leftover entry is first cleared lazily (2 s). An entry
  clears only when the body ran to its end, git started, everything settled, the
  after-scan was quiescent and at least 1 s remains, and a fresh observe-only
  probe reads clear. The probe never signals a process. Verdict
  (`inventoryClearVerdict`): unmarked in-scope residue blocks; processes marked
  to another live, protected or terminal attempt do not. Any unverified result,
  an undefined result or an unknown reason is not clear. Inventory descendants
  are not necessarily readable by the scanner: a clone-configured hook could
  leave a non-dumpable, unmarked descendant, which reads
  `unreadable_unattributed`. Revised 2026-11-23 on the owner's review of MR
  !4643: the worker cannot establish that an unreadable process is unrelated to
  the inventory operation, and the admitted seed's sweep can still meet it and
  take the terminal residue path, so an unreadable-only result is not clear (this
  replaces the earlier accepted boundary that treated it as clear). Consequence:
  a non-dumpable runner-uid process that persists keeps probes unverified only
  while nothing positively attributes it (see Helper bounds). An attributed peer,
  such as the Codex supervisor (`uzi-codex-super`, measured on the uzi worker),
  no longer blocks. While an unattributed one persists the exclusion stands:
  same-key seeds wait once, retry once and stop for retry nonterminally with
  custody kept, and persistent stranding can exhaust requeues. The production
  probe carries a deadline, and with it a per-PID access denial reaches
  attribution instead of failing the table, so the verdict rule above is what
  decides it.
- **Helper bounds.** Before- and after-scan helpers also get their bound from the
  parent-side group kill at the gate deadline (`run-quiescence.ts`) and the
  section race. The inventory before- and after-scans (opt-in
  `QuiesceRunRequest.helperDeadline`, set only by the runner's inventory quiesce
  wrapper) and observe-only probes carry `deadlineAt` into the helper's
  `ScanRequest`, so the helper's own scan and kill gates stop no later than `D`. Other helper
  scans (the #3980 gate checkpoints, terminal preservation) do not carry it,
  deliberately: forwarding it would let an attributed non-dumpable peer (the Codex
  supervisor) block them.
  In a scan whose serialized request carries `deadlineAt`, a per-PID EACCES or
  EPERM on a process's `environ` or `cwd` is not a table failure. It reaches the
  existing attribution (`attributedToOtherLive`): the pid, its pgid, sid or an
  ancestor must be a recorded root, of another live attempt or a worker-launched
  root, with matching pid and start time. Only such a positively attributed
  process is exempt; there is no exemption by ancestry alone or by start-time
  cutoff. An unattributed or ambiguous one (a start-time mismatch, say) reads
  `unreadable_unattributed`: the scan is unverified, the clear verdict is not
  clear and the exclusion stays. Still fail closed: any other errno, listPids,
  status or stat read failures, the byte, PID and work budgets, and the deadline
  itself. For the opted-in signalling inventory scans the
  `mayKillUnreadableUnattributed` reap (uid split, no other live attempt or
  claim) and the #3915 late-root re-proof are reachable again, as before the
  deadline was forwarded. The #3980 checkpoints and terminal preservation do not
  carry the serialized deadline and are unchanged. An expired helper result of a
  deadline-forwarded scan is withdrawn as unverified in every result state, so a
  late `survivors` result can never read clear.
  Revised 2026-11-23 on the owner's review of MR !4643: the earlier accepted
  liveness cost (any unreadable runner-uid process, including an attributed peer,
  blocked inventory proofs) is withdrawn.
- **Ambient scopes.** The section is bound by the ambient boundary, recovery
  operation, report and maintenance-budget scopes `withLock` honours: their
  signals abort it and their remaining time caps `D`. The predecessor path also
  gates every stage start on its grant staying live. A section that observed an
  abort reports `aborted` and is `source_settlement_unproven`, like a timeout. The
  final clear removes an entry only if no abort or deadline latched while its
  probe was pending. Every read, scope discovery and probe of a clear is tracked
  on the key's entries, so a timed-out one keeps the key unsettled until it ends.
  The result reports `heldMs`, the time `B` was held.
- **Scope-classed clears.** A full clear sweeps the same scope as a seed
  (`nonLiveKeyPaths`) and removes the settled entries. A restore clear uses the
  narrower restore seed scope and only admits that seed; the entry stays. A full
  clear is deferred (`full_probe_deferred_restore`) while a restore entry holds
  the branch.
- **Refusals.** Same-key canonical and attempt seeds, restore seeds and orphan
  reclaims refuse nonterminally while the key is excluded
  (`InventorySourceExclusionRefusal`, not an authority refusal). The runner waits
  once (30 s), retries once, then stops the claim for retry with custody kept. A
  restore seed refused twice is refused `inventory_source_exclusion`. Reclaims
  take a per-target-key admission under `B`, held for the whole proof, which
  makes a section refuse `source_lock_unavailable` meanwhile.
- **Restart boundary.** The registry is process memory. A worker restart is
  safe only where the PID namespace ends with the worker (tini as PID 1, or
  docker-init over tini); other postures are logged once as not namespace-scoped
  and fall back to the unchanged seed sweep after a restart. A census stat read
  that fails other than by vanishing (ENOENT, ESRCH), for example EACCES, also
  makes the posture not scoped.
- **Timing changes.** The inventory status read has a 3 s timeout instead of the
  10 min git default. The predecessor content proof is bounded by the section and
  fails closed on large trees; that path is disabled in production
  (`predecessorFinalForTests`).
- **Accepted boundaries.** Operator discards do not consult the registry. The
  `PendingRecoveryCaptureError` recovery capture is ungated (pre-existing).
  Containers are not covered by the probe. A descendant that forges a marker
  escapes the clear. A canonical reseed is over-excluded. While unmarked residue
  persists, a same-key claim waits once, retries once and stops, so repeated
  claims can exhaust requeues; base would instead have failed the seed
  terminally (`worker_residue_blocked`), since seed mode kills attempt-marked (own or
  terminal) residue, and, under the uid split with no other claim, unreadable
  unattributed processes, but a readable unmarked in-scope process survives as
  `unattributed_in_scope`. The clear's bare-config reads and observe-only probe
  can outlive the section's budget on expiry, but stay tracked until they settle;
  none of them runs in the clone.
- **Rollout.** The checks `source_lock_unavailable` and
  `source_settlement_unproven` are new; older workers do not emit or retry them.

## Amendment 2026-11-15 — #4365: definitive declined source end

A retired source-owner sink whose admission barrier has joined can record a
process-local definitive no-end witness for its exact key and lease epoch when
unjoined tails or remediation prevent ending source use. The owner-held detail
`source_end_declined` requires that positive evidence; retirement alone, queued
ends, pending operations and unconfirmed ends keep transient bounded retry.
This witness grants no reuse, quiescence, publication or disposal authority and
is lost on restart. The existing bare-writer and independent-restore guards
remain in force. See [ADR-4365](4365-retained-source-end-hold.md) for registration
fences, mixed-version Resume behavior, incident uncertainty and verification.

## Context

On the docker lane a run-owned background `docker run -v` outlived its run's park.
The container recreated the clone path as `root:root`, which bricked later runs on
that worker with `EACCES`. `killAgentTree` SIGKILLs only the CLI process groups the
SDK executor itself recorded; it confirms nothing. Claude's CLI tool shell is spawned
detached (its own process group), and anything an agent backgrounds with `setsid`
escapes it the same way — this is inferred from the SDK's own copy of the spawn code
(`agent/src/sdk-spawn.ts`), not reproduced against the deployed CLI. A container is
owned by the Docker daemon, not by any process tree at all, so no process-level kill
ever reaches it. Any of these can keep writing inside a clone, or keep a bind-mounted
container alive, while the worker fetches the branch back, publishes a checkpoint, or
removes the tree.

## Decision

### M1 — confirmed quiescence before every destructive or credentialed clone operation

1. **Every process the agent starts under this run's clone carries a per-attempt
   marker**: `UZI_RUN_ATTEMPT` (`<runId>:<attemptId>`), `UZI_RUN_CLONE`, and
   `UZI_RUN_CLONE_KEY` (`agent/src/sdk-env.ts`, `agent/src/worker-spawn-mark.ts`).
   Separately, `UZI_WORKER_SPAWN` marks a runner-uid process the WORKER itself
   spawned with fixed argv (never a repo- or agent-authored spawn). The two marks
   are disjoint and serve opposite purposes: the attempt marker says "this process
   belongs to this run's clone," the worker mark says "this process is not the
   agent's, do not attribute it to the agent's activity." Only a worker-authored,
   fixed-argv spawn may ever carry `UZI_WORKER_SPAWN`; marking a repo-controlled or
   agent-invoked command would let that command claim worker provenance it does not
   have.
2. **A runner-uid process reaper** (`agent/src/run-quiescence.ts`) scans the process
   table, uid-filtered (only the runner uid), scoped by key/cwd (a process is in
   scope iff its cwd lies, by whole path components, within a target path, or it
   carries both a well-formed attempt marker and a `UZI_RUN_CLONE_KEY` equal to the
   target key — the key alone never scopes a process, or a forged key with no
   marker could wedge every seed of that key), excludes itself, and excludes
   worker-marked spawns. A process carrying this attempt's marker or a
   terminal attempt's marker is killed in every mode; another live attempt's
   process is a `live_attempt_conflict` survivor in every mode, never
   signalled; an unmarked in-scope process is killed only in `own` mode (the
   run's own teardown) and is a survivor in `seed`/`capture` mode, where
   nothing positively attributes it. It rescans until nothing
   is left to kill and nothing is unattributable, and reports one of three
   states: `quiescent`, `survivors`, or `unverified`. `unverified` (an
   unattributable process, a helper timeout, a malformed answer) and `survivors` both **fail closed**: the
   worker never treats "could not prove it" as "proved it."
3. **A Docker Engine API teardown** force-removes every container with a bind
   mount under the clone, together with its anonymous volumes (`v=1`, #2236;
   named volumes survive), then lists until two consecutive listings are clean. Its
   results are `not_wired` (no daemon configured), `docker_unconfirmed`, or
   `docker_error`. **It never reports `quiescent`**: a `create` the daemon already
   accepted can still complete after the last listing, so no Docker result may
   ever be read as proof of quiescence. Because it never reports `quiescent`,
   none of its three outcomes ever blocks anything — a Docker result is
   best-effort cleanup, logged either way, not a gate. The whole teardown is
   bounded by an overall budget (15 s by default): the remaining budget is
   checked before every list and delete request, each individual request is
   capped by whichever is smaller — its own timeout or the time left — with an
   absolute wall-clock deadline so a trickling or stalled response cannot
   outlive the budget, and once the budget is spent the teardown returns
   `docker_error` rather than starting another request.
4. **Gating by site**, all fail-closed on a non-quiescent verdict:
   - the limit, wall-clock and completion-hold parks leave the park standing, with
     no credentialed publish;
   - an owner pause that cannot prove quiescence reports `pause_failed`; ordinary
     refusal leaves the run running, subject to accepted B1's nonterminal stop below,
     under the existing pause rule (PRD #1190 D8: no
     durable checkpoint, no park) rather than
     parking on unproven ground. If capture may have drained a Codex epoch before
     pause failure or withdrawal, proven cleanup permits recreation from saved
     session state before continuation; accepted B1 retains the exact refused or
     unacknowledged owner-pause case on unproven cleanup, as detailed below.
     A vault lock on recreation takes ADR-1766 credential deferral (AI-synced 2026-10-22);
   - finalize fails the run with the typed `fail_origin` `worker_residue_blocked`;
   - terminal retire keeps the clone rather than removing it;
   - graceful shutdown, milestone checkpoint, and restore-point capture are all
     gated the same way.
5. Re-proofs run after any runner-clone git operation, since git itself can run
   repo-configured code (filters, textconv) that spawns processes.
6. Every worker-invoked runner-clone git call sets `GIT_NO_LAZY_FETCH=1`; the
   worker-marked subset additionally sets `GIT_ALLOW_PROTOCOL` to a value naming
   no real protocol, on every worker-marked git subcommand except `clone` (which
   needs a transport to run at all), so those calls refuse every other
   transport. Together these close a promisor/uploadpack exec path that could
   otherwise inherit the worker mark and run arbitrary repo-configured code with
   it.
7. uzi's own e2e scripts use `--mount type=bind` instead of the older `-v` bind
   syntax for every real mount; the Decision-3 sidecar-isolation fixture
   (`e2e/phases/49-docker-sidecar.sh`) deliberately keeps `-v` in its attack
   matrix as a negative probe, proving a sidecar container cannot read worker
   secrets through it.

### Amendment 2026-10-19 — #3123: done-checkpoint settlement

The reaped Codex done-checkpoint path with `executor.safety` starts its absolute
60 s soft / 90 s hard allowance before gate admission and carries the remaining
time through queue admission, reconciliation, quiescence and action. The existing
fresh advisory snapshot request has an independent allowance. Neither a soft
stop nor a forfeited queued callback proves quiescence or ownership. Owned work
must settle before a sibling sink proceeds, and the Runner still requires exact
positive producing-context, generation and committed-receipt proof.

Shutdown stops active and queued done attempts across runs and blocks fresh
snapshot admission. The actual shutdown sink retains
[#3101's typed credential exception](1766-codex-vault-lock-park.md#amendment-3101-actual-graceful-shutdown-durability)
and #3109's genuine installer-before-credential reconciliation within the original
absolute grace (15 s default). Local content tests cover promptly settled
predecessors and verify the latest receiver content within that grace. They are
not hosted/shared-worker acceptance. Awaited storage settlement is unbounded,
and unsafe cleanup may consume the grace and fail closed with source/custody
retained. This changes no process proof, clone retirement or deletion authority;
one private stage may remain per soft-stopped attempt without sweep or adoption
authority. See [ADR-1597's residual boundaries](1597-midturn-checkpoint-durability.md#amendment-2026-10-19--3123-completion-budgets-and-safe-stops).

### M2 — attempt-unique clone paths on Docker-wired workers

8. **Each execution attempt seeds a fresh path**,
   `<runnerRoot>/<repoDir>/<key>.attempt-<attemptId>`
   (`agent/src/attempt-path.ts`), and an exposed attempt path is never reused by a
   later attempt. **This is the isolation guarantee itself** — a later attempt
   never inherits an earlier attempt's residue, escaped process, or bind-mounted
   container, because it never touches that path at all. M1's process sweep and M3's
   quarantine are recovery for what is left behind, not what makes isolation hold.
9. **The `.attempt-` separator**, not `@` or another delimiter: `git
   check-ref-format` accepts `.attempt-` inside a ref, so the choice is not about
   what git's grammar forbids. It is chosen because it uses only
   `[A-Za-z0-9.-]` and carries no
   special meaning to git, npm, Go or nix build tooling the way `@` does (a
   version-pin or scope marker in several of those). The attempt id
   (`<UTC timestamp>-<claim generation>-<16 hex>`) is itself hyphen-separated, so
   the basename grammar still needs to stay unambiguous under a greedy-key
   regex — the parser is anchored and takes the LAST `.attempt-` followed by a
   complete, strictly-formatted id as the true separator, so key and id parse
   back losslessly even if a key happens to contain the literal string
   `.attempt-` followed by other text.
10. A bare-config ledger, `uzi-attempts.<branch>.entry`, records every attempt's
    state: `live`, `abandoned`, `retired`, or `reclaimed`. `reclaimed` (a foreign
    attempt released without capture) is never disposable — it is not eligible for
    the former retention sweep's delete. Since #1858, automatic retention
    deletion is disabled for disposable-kind attempts too.
11. The recovery journal carries the attempt id, so a journal entry and a ledger
    entry can be cross-checked for the same attempt.
12. Journal cases are classified by identity (C'/B'/A'). Historically, C' capture
    established predecessor-scoped quiescence before in-place path release — the
    predecessor was never removed out from under a proof that had not run.
    Current stopped/parked predecessor policy keeps the exact source after
    successful recapture; recapture grants no deletion authority
    ([ADR-1786](1786-stopped-source-retention.md)) (AI-synced 2026-10-18).
13. **Automatic retention reclaim is disabled on every worker (Refs #1858).**
    Disposable-kind attempts (abandoned and crash-window live orphans), shared
    own-key residue from canonical and attempt entries, and orphaned skills are
    retained. The former 3-attempt / 5-residue caps and any-orphan cleanup trigger
    are diagnostic thresholds only; they grant no deletion authority. The original
    Docker-only sweep and #1859 shared residue sweep are superseded history below.
14. The ledger is compacted per seed, but identities for present paths remain.
    Compaction is not a bound on identity metadata or retained bytes. As inventory
    grows, existing per-seed process/teardown scope over non-live paths and ledger
    compaction work also grow; no cap skips safety checks. Since issue #4263,
    compaction may be skipped (ledger unchanged) when another bare's retire
    evidence is unreadable or unidentifiable, or its foreign scan exceeds its
    bare, byte, record or time bounds, and such a skip can persist
    worker-wide until an operator clears it; see ADR-3153.

### Option A — the accepted resume trade-off

15. **On a Docker-wired worker, a resume or re-claim always starts a NEW model
    session** (a fresh Claude SDK session or a fresh Codex thread), because a
    session is keyed by HOME *and* cwd, and every attempt runs at a fresh cwd by
    construction (decision 8). The earlier session's transcript can never resolve
    from the new attempt path. Continuity of WORK, not of conversation, is what
    survives: the tracking ref, the recovery journal, and captured checkpoints
    carry the prior attempt's committed state forward; only the model's own
    memory of the conversation is lost. Ordinary unwired resumes (no Docker
    daemon configured), for keys that never entered retained-source recovery,
    keep same-path continuity. Retained-source recovery uses a fresh attempt
    path and model session even on unwired workers (see the #2512 amendment).
    The reviewers chose this trade-off under the user's delegation: it is a real, disclosed cost
    of the isolation guarantee, not an oversight.

### Option B — the deferred durable follow-up

16. The reviewers named, but did **not** build, a per-attempt Docker API mediation
    proxy that would prove zero container exposure across an attempt boundary and
    so restore safe in-place resume without losing session continuity. This is
    future work, not shipped behavior; do not read decision 15 as permanent.

### M3 — residue quarantine at the canonical clone path

17. **The canonical reseed proves quiescence first**, then deletes as the runner
    uid. Whatever remains after a failed or timed-out-and-settled runner-uid
    delete (the delete reports only an exit code under the uid split, not the
    errno that left something behind) is renamed by the WORKER, in-process
    (`fs.rename` in `quarantineCanonical`), within the SAME parent directory, to
    `.uzi-residue-<key>.residue-<uuid>`, and kept there — it is never deleted by
    this path. The same-parent constraint is not stylistic: `<runnerRoot>/<repoDir>`
    is worker-owned `2775` and not sticky, so the worker may rename any entry
    inside it, including a root-owned one, to another name in that SAME
    directory. Moving a root-owned directory to a DIFFERENT parent instead needs
    write permission on the moved directory itself, for the rename to rewrite
    its `..` entry — permission a root-owned directory denies
    the worker; staying in the same parent needs write permission only on the
    parent, which the worker already has.
18. A symlink or non-directory planted at the canonical path is quarantined
    without ever being followed or opened — a planted link cannot be used to
    redirect the reseed's proof or its delete elsewhere.
19. A run that cannot free the canonical path fails with the typed `fail_origin`
    `worker_residue_blocked`, newly introduced by this work.
20. **Two quarantine conventions coexist, and they are not interchangeable**:
    `<dataDir>/runner-quarantine` holds retired attempts the journal already knows
    about, while `.uzi-residue-*` beside the clones holds UNJOURNALED residue —
    something the reaper could not account for by any recorded identity. Treat a
    `.uzi-residue-*` entry as evidence of an escape this ADR's guarantees did not
    fully close, not as routine bookkeeping.
21. A required reseed has no fail-open filesystem fallback: if the options that
    would let the worker recover are unavailable, seeding fails rather than
    silently accepting a compromised path.
22. The opt-in root fixture `task test:clone-quiescence`
    (`e2e/clone-quiescence/`) exercises the reaper inside the real worker image,
    through its root-start entrypoint and the production uid split, because a
    host or single-uid run cannot reproduce the split and a run wholly as root
    passes vacuously.
23. **An unsettled runner-uid delete blocks the path it was walking, not just the
    caller that started it** (`unsettledDeletes`, `assertNoUnsettledDelete`,
    `runRunnerUidDelete` in `agent/src/git.ts`). A group kill sent to a timed-out
    `rm` still waits for the child's `'close'` event before the delete settles —
    a failed kill (e.g. `ESRCH` racing an already-exiting process) does not
    shortcut that wait. When `'close'` has not arrived within the bounded wait
    after the kill, the delete is left `unsettled` for that resolved path: every
    LATER free or reseed attempt against the same path on this worker blocks
    immediately (`CloneResidueBlockedError`) until `'close'` finally arrives or
    the worker restarts, because an `rm` that may still be walking the tree must
    never be handed a fresh clone or a quarantine rename underneath it. From the
    operator's side this shows up as the same key repeatedly failing with
    `worker_residue_blocked`, not as one isolated failure. The former retention sweep
    also honoured this record; #1858 disables that sweep's deletions entirely.
    The worker log records the path entering (`runner-uid delete recorded as
    unsettled`) and leaving (`left the unsettled record`) the record.

## Disclosed scope reductions

- A container that binds nothing under a clone path is not covered by the Docker
  teardown; it is out of scope by construction, not missed.
- Deliberate env-marker forgery or cwd-based evasion is explicitly out of scope.
  This work addresses the ACCIDENTAL escape path (a detached shell, a stray
  background job); it is not a defense against an agent deliberately trying to
  survive its own reaper.
- A Claude/stub pause that reaches its Linux proof boundary reaps attributed
  background processes. Codex owner-pause capture uses A's held supervisor capture
  (contract below). Clone-bound Docker teardown remains best-effort cleanup,
  not writer-exclusion proof.
- **M3 canonical-path quarantine (`freeCanonicalClonePath`/`quarantineCanonical`
  in `agent/src/git.ts`) runs on EVERY worker, wired or not**: `attemptSeedOptions`
  returns `undefined` when the worker has no Docker endpoint, so
  `runnerCloneForBranch` takes the canonical (non-attempt) path, and that path
  always reseeds through the M3 quarantine, not just on Docker-wired workers.
  **Historical retention scope, superseded:** the original
  `sweepRetainedArtifacts` ran only from Docker-wired attempt seeding, leaving
  unwired residue unswept. #1859 then shared own-key residue reclamation between
  canonical and attempt seeding. #1858 stops automatic retention deletion from
  both entries on every worker, including attempts and orphaned skills. Unbounded
  accumulation is now the explicit retention policy, not an unwired-only gap.
- The ledger rewrite (decision 10/14) needs hard links on the data volume; a
  volume that does not support them is a deployment constraint on this design,
  not a design gap. The compaction that removes obsolete ledger entries
  (`compactAttemptLedger`) is itself best-effort: it catches its own failure,
  logs "attempt ledger compaction failed; the ledger is left as it was", and
  leaves the ledger uncompacted rather than failing the run. Since issue #4263
  it also skips, ledger unchanged, when another bare's retire evidence is
  unreadable or unidentifiable, or the foreign scan exceeds its bounds (see ADR-3153); that skip can persist worker-wide
  until an operator clears it. A volume without
  hard link support therefore degrades to unbounded ledger growth over time,
  not a hard failure.
- Legacy journaled root-owned canonical retire (residue that predates M3) is a
  follow-up, not retrofitted by this work.

## Invariants future code must respect

- **Where a seed or capture sweep uses the process reaper, its `quiescent`
  result is the process proof; a non-quiescent result blocks that operation.**
  Codex's held supervisor capture is a separate proof path, described below.
  `teardownDocker` never returns `quiescent`, ever — its three
  states are `not_wired`, `docker_unconfirmed`, and `docker_error` — so there
  is no Docker result to pair a process proof with. Every Docker outcome is
  treated as best-effort cleanup, never as proof: `docker_unconfirmed` is
  logged and does not block, and `docker_error` is logged and does not block
  either. Fail-closed is the process half's rule alone — a surviving or
  unattributable process (`survivors` or `unverified`) blocks the sink at every
  site that gates on quiescence; a non-quiescent Docker result blocks nothing.
  The reaper's scan itself is skipped, not just relaxed, on a Codex run's own
  `mode: "own"` proof (`runner.ts`'s `processes: (!executor.safety || mode !==
  "own") && process.platform === "linux"`); a `seed`/`capture` sweep runs the
  scan regardless of executor (those paths have no supervisor behind them),
  and so does a Claude/stub run's own-mode proof.

  Own-mode Codex sinks routed end to end through `reapForSink` or
  `withCodexBoundaryOnly` retain their credentialed supervisor boundary: limit
  park, actual graceful-shutdown durability, milestone checkpoint, pre-settle
  reap and finalize.

  **Slice A contract, Refs #2852 (AI-synced 2026-10-18):**
  A separate credential-free GitCache capture callback covers owner pause and
  credential-free recovery, memory-pressure and retained-source captures. It
  holds safety serialization, the epoch fence and closed admission through source
  reads, WIP commit, fetch-back, verification, authorized publication and full
  supervised-child settlement. A successfully settled, intentionally poisoned
  registry admits this narrow capture lane with no provider turn, normal callback,
  admission reopen, credential reconciliation, refresh or release, PAT,
  credential-bearing environment or overlay. Incomplete settlement grants no
  capture authority. #3132's clean cooperative normal checkpoint stops do not
  replace this intentional poison. Normal boundary entry refuses poisoned or
  disposed registries before queue side effects and checks again after the queue.
  A previously queued checkpoint's expiry does not add poison to either state:
  active capture retains its revision and full supervised-child settlement, and
  exact completed evidence survives disposal. Healthy queue expiry still fails
  closed; no deadline is extended. (AI-synced 2026-10-18)
  A's credential-free capture context mints neither a credentialed nor a
  completion permit; absence of that permit does not mean absence of a held
  capture boundary. B's authenticated context instead carries the existing permit
  under private exact-flight/executor/safety identity and callback lifetime checks;
  a structural lookalike or an error field grants no authority (AI-synced 2026-10-23).
  Subsequent C consumes an exact revocable disposal witness for release-dependent
  terminal checks; it neither reuses A/B callback authority after unwind nor
  reacquires either safety queue (AI-synced 2026-10-24).
  [ADR-1106](1106-codex-harness.md#process-root-ownership)
  records the canonical empty helper/askpass launch policy and separate
  credential-presence check for the trusted worker identity `worker_pat`.
  Codex JS dependency installation and Devbox install/shellenv retain their normal
  identity and command/environment contract under registered setup supervisor roots.
  Their fulfilled result grants no process proof without full clean root settlement;
  the private setup binding does not widen the Git-only capture lane or model/credential
  admission. The isolated fixed read-only PATH probe exception is recorded in ADR-1106.
  Executor-owned intent/plan factory, auth, consume, root cleanup and POST remain
  joined past delivery abandonment. Independent registry cleanup faults refuse capture,
  healthy credentials and recreation while preserving primary errors separately;
  other advice factories are unchanged. Authority expires at its original absolute
  deadline, but owned cleanup stays joined under the fence without a new budget.

  GitCache's capture request issuer is module-private and applies its full canonical
  policy. A recipient holding only the capture context cannot choose a validator or
  obtain a generic spawner. Shared pure policy validation cannot register requests;
  the complete policy is checked synchronously again at actual launch. Private
  synthesis bindings, including exact invocation and dynamic environment ownership,
  are described in [ADR-1106](1106-codex-harness.md#process-root-ownership).

  Pre-start predecessor binding uses one fresh, unregistered `newRunAttempt` per
  `runFreeCapture` acquisition, with the current run/generation, exact source path
  and empty recorded roots. It never reuses the source `attemptId`. During the
  owned callback, Runner sets/restores `activeCaptureAttempt`; `quiesceRun` reads
  `activeCaptureAttempt ?? flight.attempt`. The same authenticated object supplies
  the inside clone proof and post-runner-Git reproof. In `recoverRetainedClaim`,
  the initial predecessor quiescence proof also acquires `runFreeCapture`, then
  releases it before #3059's `normalizeRetainedSourceObjects`, which retains its
  independent existing supervision outside A's Git-only scope. `ensureClone`
  remains outside free capture. A later acquisition covers resumed-tip verification,
  direct publication or capture through `recordRecoveryCapture`; this does not
  expand the capture allowlist. (AI-synced 2026-10-18)
  Mode `capture`, exact source targets,
  live-owner conflicts and clone proof/reproof remain required. The executor
  receives only its immutable marker/key/path tuple through the existing optional
  fifth capture argument; its acquisition lifetime is specified in
  [ADR-1106](1106-codex-harness.md#process-root-ownership).
  This fresh process marker is not a recovery-record capture ID (C5b). It changes
  no source identity, normal `flight.attempt`/`attemptId`/`runnerClone`, live registry,
  journal, ledger, successor or deletion authority. C5 remains executing-flight
  `executionTails` ownership; flightless maintenance is unchanged.
  Refs #2852 (AI-synced 2026-10-18).

  **H/C amendment, Refs #2852 (AI-synced 2026-10-18):** ordinary scoped
  helpers retain legacy JSON without `reportDeadline` and unbounded kill-mode
  procfs reads. Genuine `reportBudget` includes the floored deadline and selects
  no-kill report observation, with no new read bounds. Parent operations share
  the minimum absolute scope/report/helper/ambient deadline. Fixed temporary
  creation, existing Node/tsx helper invocation and exact temporary removal use
  registered supervisor roots. Safety refuses reaper entry with pending launches,
  callbacks or unreaped capture children, and ordinary child admission during the
  exclusive pipeline. It joins admitted startup/full completion before releasing
  that pipeline and the safety queue. Raw scoped fallback and mismatched
  attempt/clone-key/target bindings refuse; late/nonzero/overflow/cancel-cleanup
  failure is unverified. Outside executing-flight scope the legacy route remains,
  without new resource waits or budget renewal.

  Human decision C1 adds `HeldRunCommandCache.drained` as a narrow reader of the
  executor's existing `completedCaptures`, alongside epoch teardown. An intentionally
  poisoned registry counts as drained for cache settlement only when it is
  `disposed` and `acceptsCompletedCapture` accepts its exact recorded proof.
  Additional poison/revision, changed roots/launches/callbacks, other poison,
  the sticky unclean flag or open cache roots retain the cache. This prevents
  multi-GiB caches remaining after verified pause/gate capture and terminal
  settlement; it creates no proof, general clean status, admission or
  credential-release authority. Disk-pressure behavior is unchanged. Both free
  capture and reaper roots bypass `cacheForLaunch` / `track`; ordinary cached
  roots retain existing accounting, with no new decorated-environment exception.

  For pending Codex memory capture, the same `executionTails` promise is installed
  synchronously before factory work and owns both the original preservation operation
  and the original executor run, including its serialized finally. The runner's wait
  is bounded only by that memory hold's original deadline; Codex cleanup stays owned
  and unchanged. The public observer can return while that tail still reserves the
  run. Terminal disposal cannot run beneath either pending operation. Only after
  actual settlement may identity-checked deletion release it;
  an old owner cannot delete a queued successor's replacement tail. Same-run local
  duplicates and maintenance respect this ordinary execution reservation, with no
  `inventoryReservations` exemption. Unrelated runs keep their existing admission
  behavior and separate executor registry, clone and HOME; the original run's
  capture context and source reservation remain exclusive. An indefinitely pending callback or cleanup
  can retain the reservation indefinitely; capacity cost and occurrence rates are
  unknown. The original deadline still expires command authority. ACK uncertainty
  grants neither recapture nor success; original receipt, custody and late-ACK
  successor-isolation rules remain unchanged. Flightless maintenance outside an
  executing flight is unchanged. Finalization classifies Codex using the same safety
  markers as free capture.

  Save credential-free session state before capture may drain the epoch. With proven
  cleanup, recreate a possibly drained provider through the existing saved-session
  epoch path before continuing after failed/withdrawn pause or human/automatic
  changed-milestone gate revision. Under accepted B1, production still throws
  `EpochCleanupUnprovenError` when the old registry remains in
  `unverifiedEpochRegistries`; no forced recreation or new in-run epoch passes that
  guard. The runner converts the error to `RetainedRecoveryStop` only when its safety
  facade matches the exact refused or unacknowledged owner-pause capture and newer
  steering authority does not take precedence. A completed capture returning false
  (including publication refusal or a rejected/lost pause ACK) records that same
  facade identity; capture completion alone does not establish an acknowledged pause.
  This matching case stops nonterminally,
  without reporting `failed`, and retains clone, session, journal and custody. The
  conversion is not a rule for every changed-milestone gate revision failure.
  Subsequent execution may recover through existing in-budget requeue or owner
  Resume/hold policy, conditional on budget and hold state; neither automatic
  recovery nor Resume is guaranteed. Retained-source recovery uses a fresh attempt
  path and model session (`thread/start`), not the old model thread.
  Check newer cancellation, pause and vault-lock state before
  credentials or model execution; recreation-time vault lock takes
  [ADR-1766's deferral](1766-codex-vault-lock-park.md#d3-settle-before-capture-and-no-completion-authority-while-locked).
  Keep the prior session generation until provider adoption. `settleForCapture`
  intentionally poisons even a healthy registry; N1's non-poisoning alternative is
  not adopted. An accepted owner pause reached through `OrdinaryOwnerPaused` or
  `requestParkRun`'s `retainPause` continuation acquires a fresh `runFreeCapture`
  scope for source HEAD, generation pin and guarded inventory after the earlier
  scope expired. Refused fresh proof performs no source operations and retains the
  exact parked clone, session, journal and custody; an uncertain ACK grants no
  recapture or new pause attempt. Refs #2852 (AI-synced 2026-10-22).
  The approval path still skips persistence from the old drained HOME. This does
  not make an open approval gate parkable or change retained recovery's fresh
  path/session policy. Retained-source A coverage ends after `recordRecoveryCapture`;
  fresh successor creation from the durable bare pin is outside capture. It reads
  predecessor lstat metadata, not old clone bytes; ordinary seeding trust is unchanged.

  **Slice B contract, Refs #2852 (AI-synced 2026-10-23):** B is implemented in
  this delivery. Healthy Codex wall park, completion hold and ordinary recovery,
  including recovery with `terminalDisk`, keep registered-root process exclusion from before
  the first source operation through WIP commit, import/fetch-back, readback,
  bridge, ownership checks, publication and source-dependent settlement. Scoped
  Git spawners join full child cleanup. New acquisitions order sink gate, safety,
  then bare lock; already-held finalize preserves its original order and deadline.
  The private authenticated capability is bound to the exact flight, executor and
  safety facade and expires with its callback. Before capture-dependent requests,
  the existing safety facade settles owned children while keeping the permit held;
  recovery's ACK-conditioned source settlement stays inside that same callback.
  Saved local verification reused after unwind requires a matching joined-cleanup
  witness for the actual facade and permit. An independent poison invalidates it,
  including empty or capped diagnostic writes; later expiry cannot erase that fact.
  Only the facade's known deadline paths with affirmative full-root cleanup preserve
  local evidence through expiry. These observations grant no launch, credential or
  terminal-retirement authority and never reopen admission.
  Both finalize hold branches use a
  private one-shot continuation after the parent boundary joins; error names,
  causes and actionError fields cannot issue it. Continuation replays neither
  publication nor an ACK.

  One episode starts before public wall/hold sink-gate waiting: 180 s total,
  with 120 s for healthy capture reserving 60 s for fallback. Parent deadlines cap
  both phases; retries and disposition use remaining time, never a renewed deadline.
  Owned cleanup may finish later but stays joined; expiry authorizes no further
  sensitive work and abandons no owned work. Before verified local capture, primary
  poison, boundary refusal or expiry can take A's observed_empty fallback only
  after the primary scope joins, with no refresh, PAT or overlay. Wall/hold fallback
  is local-only; recovery may use its existing join-token publication. An already
  verified local result survives optional publication failure without recapture.
  Cancellation, claim fencing and shutdown revocation grant no fallback. Ordinary
  Codex completion capture therefore stops and retains after runner.shutdown;
  the typed #3109 graceful-shutdown checkpoint path remains separate and unchanged.

  These legacy direct and retained Codex capture-switch entries retain/refuse
  before capture or credential work. The separate owner-authorized live Codex
  switch applies within the same claim without release/reclaim; see
  [ADR-4201](4201-in-place-credential-switch.md#codex-live-owner-switch-2026-11-15).
  Anthropic-only override inputs still reject Codex at run creation. Claude
  capture behavior is unchanged. Codex recovery-park
  cleanup skips its post-scope clone diagnostic at the original cleanup site, after
  the original guards, preserving sourceExitDenied and retention latches. Claude
  and stale reasons retain their prior paths; subsequent C defers release-capable
  Codex terminal checks as specified below.

  **Subsequent slice C contract, Refs #2852 (AI-synced 2026-10-24):**
  `disposeTools` synchronously and irrevocably closes admission with
  `tablesCleared` before yielding. Concurrent and repeated callers join one stored
  disposal attempt; cleared tables cannot turn a failed attempt into success.
  Entry while open or closing, pending launches or callbacks, an active capture
  lane, unreaped roots, unmatched poison, late roots/admission faults or unclean
  cleanup produces `incomplete`. A closed epoch or exact capture-drained epoch
  can qualify, including the unchanged completed-capture witness after intentional
  poison; that terminal use grants no in-run continuation.
  The exact result object is a revocable disposal witness, bound to registry,
  poison revision, root count and launch/callback cursors, reaped/disposed roots
  and successful facade cleanup. Later uncertainty or admission faults revoke it.
  See [registry disposal](../agent/src/codex/registry.ts) and
  [facade acceptance](../agent/src/codex/safety.ts).

  Release-capable Codex handler settlement inside A/B records a deferred request;
  it does no coverage read, process scan or normal/free safety-queue reacquisition.
  Outer terminal cleanup consumes it after disposal of the exact executor/facade.
  Skipped, incomplete, rejected or swapped proof retains clone, journal, inventory
  and paired skills, with the distinct diagnostic
  `codex terminal disposal unproven; retaining runner clone`.
  Release-dependent coverage uses inert hardened reads after disposal, with bounded
  nofollow inventory and marked no-transport Git inspection. The live witness is
  rechecked across awaits, bare-lock waits and destructive dispatches, including
  skills deletion. Existing independent preservation, custody, receipts, memory
  settlement, cancellation, fencing, quarantine and Docker checks can still veto;
  `sourceExitDenied` stays sticky. A supplies no structural completion permit;
  C's exact witness is a deny-only prerequisite, not general deletion authority.

  Current-process completion sources record the exact flight/executor/facade and
  source identity in memory before awaiting durable bind, including partial or
  failed binds. A `knownCodex` source with missing, non-disposed, changed or
  swapped proof retains before the first inventory read and never falls back to
  legacy inspection. Registered same-executor/facade HEAD/root advancement remains
  allowed; conflicting provenance cannot replace an older binding. Bindings are
  forgotten after confirmed completion-source cleanup, with no matching pending
  binder. KnownClaude is unchanged. Owner decision 2026-10-24 narrows R1857-02(e):
  persisted/unknown-provenance sources retain today's behavior for both harnesses.
  No prior-process topology proof or durable format change is supplied.
  **Superseded 2026-10-27 (#3404):** persisted completion sources are now retained
  unless the durable authority proves them; see the
  [2026-10-27 amendment](#amendment-2026-10-27--3404-durable-completion-source-authority-executor-lifetime-seal-and-restart-retirement).

  `CodexExecutor` has no killAgentTree implementation; that optional call is not
  Codex proof. C strengthens registered-process exclusion, not daemon or sibling
  exclusion. Accepted-but-invisible Docker creates (#1860), unregistered writers
  and Claude terminal residuals remain.

  A accounts for **R1857-01 and the credential-free half of R1857-05**, using
  shared R1857-07/08 controls. B covers R1857-03/-04, the credentialed half of
  R1857-05, R1857-06 by Codex unreachability plus worker refusal, and its R1857-07/08
  controls. C implements the registered-process portion of R1857-02 within the
  owner-narrowed provenance boundary; A/B/C do not complete #2852.
  Per-attempt cgroups (#1862) remain unshipped, not an available proof. #1858
  still forbids automatic retention reclaim. Preservation authority is not
  deletion authority: #2746's custody SETTLE and physical CLEANUP stay separate.
  #3031 is independent, not a prerequisite; A changes no model-free coverage,
  producers, ledger, custody or settlement protocol. Whichever lands second
  rebases for coexistence. #2969's live-predecessor policy and #2884's
  plan-rejection producer/discard policy retain their ownership. A adds no runtime
  maintenance-root/HMAC read, write or scan, IDs, classifier or budget.
  A shutdown label alone grants no exception or capture
  authority; the existing typed graceful-shutdown authority remains separate
  from execution cancellation, as recorded under ADR-1766's #3101 amendment.

- Never mark `UZI_WORKER_SPAWN` on anything other than a worker-authored,
  fixed-argv spawn. Marking a repo- or agent-invoked command breaks the
  attribution the reaper depends on to distinguish worker infrastructure from
  agent activity.
- Never introduce a second attempt-path grammar or separator inside the agent:
  parse and mint paths only through `agent/src/attempt-path.ts`'s helpers
  (`cloneKeyOf`, `parseAttemptPath`, `formatResidueName`) and mint attempt ids
  only through `mintAttemptId` (`agent/src/run-quiescence.ts`) — they are the
  single source of truth for every in-process consumer, including the reaper and
  retention diagnostics. `uzi-watcher`'s recovery shell scripts
  (`.agents/skills/uzi-watcher/scripts/backup-runs.sh`) are outside that
  boundary: they cannot import TypeScript, so they parse the same
  `<stem>.attempt-<id>` grammar themselves (`ATTEMPT_RE`, basename matching) — a
  second, necessarily duplicated implementation. Keep it byte-for-byte in sync
  with `attempt-path.ts`'s grammar when either changes.
- Automatic retention deletion is disabled, including for `reclaimed` clones.
  For unchanged cleanup paths, never delete anything as the worker uid when the
  runner uid can do it instead.
- Never follow a symlink or non-directory found at a canonical clone path during
  reseed; quarantine it unopened.
- Keep the two quarantine directories semantically distinct: journaled retirees
  go to `runner-quarantine`, unjournaled residue goes to `.uzi-residue-*`.
  Merging them would erase the diagnostic signal that a `.uzi-residue-*` entry
  carries.
- Never treat a failed group-kill as a settled delete: wait for the child's
  `'close'` regardless of whether the kill itself succeeded, and never free or
  reseed a path an unsettled delete may still be walking (decision 23).

## Consequences

Process proof remains limited to the boundary that actually runs: the Linux
reaper where enabled, the existing credentialed Codex supervisor boundary, or
A's callback-held credential-free GitCache capture or B's whole-region healthy
Codex capture (contracts above). B closes the healthy pre-publish process gap
through source-dependent settlement. Subsequent C defers Codex release-dependent
coverage until exact executor/facade disposal and revalidates its revocable witness
through retirement (AI-synced 2026-10-24). Claude/stub process handling is unchanged.
This says nothing about a Docker
container — the Docker teardown that runs alongside it is best-effort cleanup,
not proof, so a container that still binds the clone path can, in principle,
outlive the checks that gate on process quiescence alone. Attempt-unique clone
paths mean an escaped process or a mis-owned directory from one attempt can
never contaminate a later attempt's work, at the cost of same-cwd session
resume on Docker-wired workers (Option A). Unremovable residue is quarantined
rather than left to wedge the worker or silently deleted. The durable fix for
Option A's continuity loss (Option B, a per-attempt Docker API mediation proxy)
remains open work.

## Reconciliation with PRD #1809 (worker disk safety, #1826)

The branch merged origin/main at `1d4ba878113fc113a7d52778054e83a46b53e269`
(merge commit `d82789ad`), which carries PRD #1809's bounded run caches,
data-volume-full parks and reclaim. Where the two touch the same sink or seed
path:

- **Limit park.** PRD #1809 D8 moved the park's durability publish into a
  `parkSink` closure that `handleLimitReached` runs *before* the `limit_wait`
  report. This ADR's first proof (through `reapForSink` with `flight`) and its
  re-proof after the WIP marker (`quiesceOrBlockSink(flight, executor, "park",
  { processOnly: true })`) run inside that closure. A blocked proof publishes
  nothing, and the report then carries no `checkpoint_contains_latest`. The
  park itself still stands. Because the sink now also runs on a park the server
  refuses, both settle legs are gated on the sink's result
  (`!parkResidueBlocked`), not only on the pre-report reap.
- **Mid-run `data_volume_full` park.** PRD #1809 D4's park runs
  `executor.reapAttributedProcesses?.()` (`run-procs.ts`) and drops the run-home
  caches (Claude/stub runs only; a Codex run skips that early drop) before
  `captureRecoveryRestorePoint`. That reap is cleanup, never
  proof: the capture still opens with this ADR's `recovery_capture` quiescence
  proof. A blocked proof means no WIP marker, no fetch-back, no publish and no
  settle or release. The clone is kept (`preserveRecoveryClone`) and custody
  stays with the run (`agent/test/run-quiescence-disk-park.test.ts`). The cache
  drop touches only the run's home directory, never the clone, so it may run
  ahead of the proof.
- **Finalize.** PRD #1809 added `reapAttributedProcesses` to the finalize
  security reap after the implement loop. The finalize quiescence proof
  (`site: "finalize"`) still runs after it and still gates the push.
- **Worker spawn marks.** PRD #1809 added runner-uid helper spawns in
  `agent/src/rmtree.ts` (`runHelper`, the run-cache and run-home measure
  helpers, and `runAgentHelper`, which `run-procs.ts` uses). Each runs a fixed
  worker-authored `node -e` script with a PATH-only environment, so each now
  carries `workerSpawnEnv(...)`. Without the mark, the reaper would count an
  in-scope helper as an unmarked survivor in `seed`/`capture` mode and fail the
  run as `worker_residue_blocked` by mistake. `agent/test/runner-spawn-sites.test.ts`
  inventories them.
- **Migration and vocabulary.** The fail_origin widening was renumbered to
  `00263_run_fail_origin_worker_residue_blocked.sql`, above main's
  `00261_run_data_volume_full.sql` and `00262_worker_run_disk.sql`. Its Up adds
  `worker_residue_blocked` to 00261's eighteen values, making nineteen. Its Down
  restores exactly those eighteen. `worker_residue_blocked` is the only one of the
  three newest values (with main's `gate_presentation_refused` and `data_volume_full`) that
  a worker may report. All three are never judged, and none is human-landable.

## Worker-wide lockout by an unreadable same-uid process

Found by CI, not the uzi worker: the GitHub Actions runner that ran this
branch's own test suite had a same-uid process (a setgid `ssh-agent`) whose
`/proc/<pid>/environ` and `cwd` are unreadable to a non-root reader by
construction; the uzi worker itself did not have one. Before #1854, `scanOnce`
(decision 2 above) treated any runner-uid process whose env or cwd it could not
read as `unreadable_unattributed`, UNLESS ancestry (its own pid/pgid/sid, or its
ppid chain) POSITIVELY ties it — pid and recorded start time both matching —
to a recorded root of another live attempt or a worker-launched runner-uid
root, in which case it was skipped entirely rather than reported. An
unreadable process not positively attributed this way made the whole scan
`unverified`. Because `unverified` fails closed everywhere the scan runs, a
single such process anywhere on the worker — an
ssh-agent an unrelated tool started, not necessarily this run's own — is a
**worker-wide lockout** for as long as it lived, at every site the scan
covers. Canonical reseed and predecessor/orphan capture run `seed`/`capture`
mode, which scans regardless of executor. Claude and stub `own` mode sites
also scan. Codex `own` mode sites skip the process scan and use their own
supervisor boundary at credentialed sinks and C's exact disposal witness at
release-dependent terminal sinks; the remaining provenance and writer limits are
described in the Invariants section (AI-synced 2026-10-24). Under the revised decision below, only
concurrent-claim and single-uid cases can still lock out these scanning sites
solely because of an unattributed unreadable process. The fresh-attempt seed
exception remains because seeding a fresh path moves or frees nothing.

**Decision revised for #1854.** Under the uid split, an unreadable,
unattributed runner-uid process is killed in `own`, `seed` and `capture` mode
only when no other claim is executing and no other live attempt is recorded.
The worker snapshots its execution registry before the helper scan; the helper
rechecks the candidate's `/proc/<pid>/stat` start time immediately before
SIGKILL, then rescans to prove it is gone. A changed or unreadable start time
vetoes the signal. A pid recycled between that final read and the signal remains
a kernel race; this check narrows it but cannot eliminate it without pidfd.
An unconfirmed kill still fails closed. With another claim
or attempt in flight, or on a single-uid worker, the process stays
`unverified`. A recorded live root and its descendants remain exempt only
when the root's pid and start time both match. The scanner excludes its own
descendants; an unreadable descendant without a readable attempt marker cannot
be chosen as a kill target.

This permission relies on every runner-uid process under the split being
agent-controlled code of a current or finished claim, a recorded worker root
or descendant, a readable worker-marked fixed-argv spawn that runs no repo
code, or the scanner itself. Agent-controlled code includes dependency
installs, provisioning builds, self-improve checks, stub git and runner-clone
git that can run configured code. A future worker spawn that can become
non-dumpable must be recorded as a root. The permission kills a process and
requires its exit; it never clears one as unrelated merely because ancestry
is absent. The accepted admission race is that another claim can start after
the worker's snapshot and before the helper signals.

**Operator visibility.** The `unreadable_unattributed` entry's world-readable
`/proc/<pid>/stat` still names the process, so the failure reason and the
worker log name the pid and its (sanitized, quoted) comm, e.g.:

```
runner-uid pid 4242 "ssh-agent" could not be attributed (env/cwd unreadable)
```

and `describeProcesses` adds `attribution: "could not be attributed"` to that
process's log fields. This remains the operator action when the solitary
uid-split permission does not apply or the kill cannot be confirmed.

**A bounded wait, not an unbounded retry, on a blocked recovery capture.**
`handleRecoveryExhausted`'s capture retry used to retry a blocked quiescence
proof forever — this is what could hang a test run driving the same code
path. It is now bounded: after `RECOVERY_CAPTURE_BLOCKED_ATTEMPTS` (5)
CONSECUTIVE captures whose proof blocked, the run fails with the typed
`fail_origin` `worker_residue_blocked`, the clone and session kept for
inspection. That bound's wall time is typically about 30 s at the defaults
(5 reap deadlines of 5 s plus 4 backoffs; about 40 s on the vault-locked
park, whose backoff doubles) — not a strict ceiling: a `survivors` proof
with nothing left to kill returns at once, so the bound can be reached in as
little as ~4 s, while a proof that also runs the best-effort Docker teardown
(budget 15 s, on a Docker-wired worker) or the runner-uid helper (10 s
timeout) to its own budget can take longer than the roughly-30 s figure —
a `survivors` proof with an unconfirmed kill still runs the full 5 s reap
deadline like an `unverified` one, it just reports a count rather than a
pid. Any capture outcome that is not a
blocked proof resets the count. Shutdown and cancellation still take
precedence over this bound: the loop's top routes a shutdown to the retained
posture and a cancel to the cancel report before the bound is ever checked,
so neither is starved by it. A vault-locked (Codex credential-deferral) park
that hits the bound additionally keeps the custody hold, as its other
given-up paths do. This changes decision 4's restore-point-capture gating
above only in degree: the run still fails `worker_residue_blocked` with the
clone kept, it now does so after a bounded wait instead of an unbounded one.

**Test seam.** Production always scans the real `/proc` with real `SIGKILL`
and the 5 s deadline. A narrower view can be installed only in-process, only
by the programmatic, test-only `setQuiescenceViewForTests` — never by an
environment variable or config read, which would be a fail-open knob on
production code (see the `QuiescenceView` docstring in
`agent/src/run-quiescence.ts`). The runner-uid helper honours a `view` only
when it arrives on the stdin request the worker itself wrote to the child it
spawned, so a test view never crosses a trust boundary the worker does not
already own. Every agent test now installs an empty fake proc root by default
(`agent/test/setup/hermetic-proc.ts`, preloaded and re-imported by the test
harness), so no test's outcome depends on the host's live process table; the
real-procfs `ssh-agent` integration tests
(`agent/test/run-quiescence-procfs-ssh-agent.test.ts`) deliberately clear that
default and pin this fail-closed behaviour against the real proc root on
Linux CI, the same shape that produced the original incident.

The durable fix for this whole class, a per-attempt cgroup v2 boundary, is
not built here; it is Follow-up 5 in *Follow-ups and accepted risks* below.

## Root-only acceptance at the final head

(recorded after the final acceptance run, following the #1826 merge)

**This is mounted-source validation**, not a fresh image build. It covers the
code up to `34b6b6c8`, the final code commit when it ran; `agent/src` has
changed since (see *Not re-run after rework 3* at the end of this section). The merge `d82789ad` (origin/main
`1d4ba878113fc113a7d52778054e83a46b53e269`) and `34b6b6c8` both change
`agent/src`, so acceptance was re-run over that code. The commits up to
`8249dec9` changed only this ADR (`git diff --stat 34b6b6c8 8249dec9 -- agent/src
e2e` is empty).

The shared Docker daemon had 10.2G free of its fixed 29.4G pool, which is not
enough for a fresh build of the ~8.75GB worker base image. (Earlier fresh builds
on this branch failed with "no space left on device".) The run therefore used
an existing worker base image, with this tree's `agent/src` and `e2e/` mounted
into it.

Command: `CQ_SKIP_BUILD=1 CQ_IMAGE=uzi-agent-codex-git-trust:base
CQ_MOUNT_SRC=1 CQ_TIMEOUT=900 task test:clone-quiescence` → exit 0.

- Image ID `sha256:5c04540739e3cfd6fc43aa13620bb888593783a77eb505058a055ac7b879d788`.
- Build SHA (`org.opencontainers.image.revision`) `3692a3801e4ca11759f34b41d40f0acc8a4e097f`.
- Mounted source SHA: `34b6b6c8` (`agent/src` via `CQ_MOUNT_SRC`,
  `fixture.test.ts`: `const SRC = process.env.CQ_SRC ?? "/app/src";`; `e2e/`
  bind-mounted read-only).

Image inputs outside the mounted `agent/src` and `e2e/`, build SHA against the
accepted code commit `34b6b6c8`: `git diff --stat 3692a3801e4ca11759f34b41d40f0acc8a4e097f
34b6b6c8 -- agent/templates agent/package.json agent/package-lock.json
agent/bin agent/codex agent/devbox-global agent/tsconfig.json` is empty. That
covers each of the following:

- the Dockerfile itself, including its digest-pinned `FROM node:24-alpine@sha256:…`
  base layers;
- the entrypoint (`agent/templates/entrypoint.sh` → `/usr/local/sbin/uzi-entrypoint`);
- `setpriv` (installed by the Dockerfile's own `apk add`, with its util-linux
  `--reuid` assertion);
- the Codex supervisor, fileop and command-sandbox binaries (built from
  `agent/codex/supervisor`);
- `agent/devbox-global`, `agent/bin` and the package manifests.

The one remaining input, `COPY . /opt/uzi-src`, differs but is not read by the
fixture.

PASS lines (tests 7, pass 7, fail 0, cancelled 0, skipped 0):

```
✔ runs as the worker uid under the split, not as root or single-uid
✔ A-healthy: a clean clone is quiescent through the real setpriv helper
✔ A-healthy: an attributed runner-uid straggler is reaped by the helper; a sibling key's is not
✔ A-foreign-uids: worker, root and runner-cmd processes in scope are ignored, never unverified
✔ M3: the planted residue is root:root drwxr-sr-x with agent/src and gate-log.loop, and the worker cannot delete it
✔ M3: a CROSS-parent rename of the residue fails EACCES, which is why the quarantine stays in the same parent
✔ M3: the canonical reseed renames it within the same parent, keeps it, and completes
```

### Not re-run after rework 3 (the hermetic-test and bounded-capture rework)

`agent/src` changed after `8249dec9`: the two pr_summary spawn-site fixes
(`8fbaf2a5`, `27bd3789`), two merges of origin/main (`7675a2b1`, `61f4c8e4`), and
rework 3 (`run-quiescence.ts`: the test-only process-table view, the pid and comm
in the operator reason; `runner.ts`: the bounded recovery-capture retry). The
acceptance above therefore no longer covers the final code commit. `task test:clone-quiescence` was **not re-run** for it: the shared Docker
daemon no longer held any image built from `agent/templates/base/Dockerfile`
(neither the `uzi-agent-codex-git-trust:base` used above nor the script's own
default tag), so the mounted-source fallback had nothing to mount into, and with
10.2G free of the fixed 29.4G pool a fresh ~8.75GB build was not attempted. Run
it again once a worker base image is available.

What rework 3 was checked with instead: the agent unit suite (the hermetic view
installed for every test file), `task gate:agent`, `gate:api`, `gate:web` and
the `gate:repo` targets; and the maintainer's reproduction, `node:24-bookworm` as
the non-root `node` user with a setgid, same-uid `ssh-agent` running for the
whole of `task test:agent`, run with `--init`. There, the real-procfs ssh-agent
tests all took the unreadable branch and passed, naming the agent's pid. The one
remaining failure, `pr-size.test.ts`'s `--source` lookup, fails the same way at
origin/main in that image (its git 2.39 lacks `check-attr --source`). Without
`--init`, the container's PID 1 reaps no orphans, and seven process-group tests
fail on zombies.

## Follow-ups and accepted risks

The original follow-ups are recorded below with their later disposition where known.

- **Behaviour change: a resume or re-claim on a Docker-wired worker starts a
  new model session** (Option A above). This is an accepted, disclosed
  trade-off of the isolation guarantee, not a bug, but it is a real change from
  prior behavior worth calling out explicitly to anyone debugging a resumed
  run's apparent memory loss.
- **Follow-up 1 — the "container binding nothing under a clone path" scope
  reduction** (see *Disclosed scope reductions* above) is worth its own
  tracking issue: the Docker teardown only ever targets containers with a bind
  mount under the clone, so a container that touches the clone some other way
  is never found or torn down by this work.
- **Follow-up 2 — Option B, a per-attempt Docker API mediation proxy.** The
  reviewers named but did not build a proxy that would prove zero container
  exposure across an attempt boundary and so restore safe in-place session
  resume without losing conversational continuity (decision 16). This remains
  open work, tracked separately as #1860.
- **Follow-up 3 — unsafe automatic retention deletion disabled (Refs #1858).**
  The former sweep could delete an older attempt or residue after process-only
  proof despite unconfirmed Docker teardown. Disabling it removes that deletion
  path; it does not establish writer exclusion or provide safe automatic reclaim.
  #1860 separately owns daemon mediation. The unchanged `beforeFree` /
  `freeCanonicalClonePath` and quarantine flow still has a **process-proof /
  daemon pending-create residual**: a create already accepted by the daemon can
  complete after the process proof and clean listings. C's registered-process
  strengthening does not fix #2852's Docker/unregistered-writer remainder.
  Currently unwired status is not durable proof of no prior daemon exposure.
- **Follow-up 4 — #2852 remains partial after slices A/B/C (AI-synced 2026-10-24).** A holds owner
  pause and credential-free recovery, memory-pressure and retained-source capture
  through supervised-child settlement, including the narrow lane of an intentionally
  poisoned, successfully settled registry. It restores neither normal admission
  nor credentialed authority. Proven cleanup permits saved-session epoch recreation
  before continuing after possibly drained failed/withdrawn pause or changed-milestone
  gate revision. Accepted B1 retains the exact refused/unacknowledged owner-pause
  case on unproven cleanup as a nonterminal stop, without a new in-run epoch;
  later execution depends on existing budget/hold policy and uses a fresh attempt
  path/model session for retained-source recovery. This is not a blanket gate-revision
  error conversion. Vault lock on recreation takes credential deferral (AI-synced 2026-10-22).
  B now holds healthy Codex wall/hold/ordinary-recovery capture through source-dependent
  settlement, with joined A fallback under the original episode deadline; Codex switch
  entries retain/refuse early. Subsequent C strengthens registered-process terminal
  release: coverage follows exact executor/facade disposal under a revocable witness;
  skipped/incomplete/swapped proof retains the source and paired skills.
  Existing credentialed permits remain required at their sinks; B carries the permit
  under private callback identity/lifetime checks, while A supplies no structural
  completion permit. The invariant above records fallback and finalize-continuation limits.
  Owned summary/setup/auth cleanup remains joined after authority or delivery expiry,
  with independent cleanup faults refusing capture and credential continuation.
  Owner decision 2026-10-24 narrows R1857-02(e) to positively bound current-process
  Codex completion sources. At that date the residual was **persisted completion
  sources without reliable provenance**: both harnesses kept today's behavior
  there, with no prior-process topology proof or durable format change.
  **Superseded 2026-10-27 (#3404):** the
  [2026-10-27 amendment](#amendment-2026-10-27--3404-durable-completion-source-authority-executor-lifetime-seal-and-restart-retirement)
  closes that provenance residual and leaves the rest of this paragraph's
  residuals open. KnownClaude stays unchanged; knownCodex cannot fall
  back to legacy inspection when its exact proof fails. C supplies no daemon
  mediation, unregistered/sibling-writer exclusion, Claude terminal proof,
  per-attempt cgroup proof or safe automatic retention reclaim.
  Refusal/capacity rates remain unknown and retained bytes can grow. Retention and
  capacity pressure confer no deletion authority. Refs #2852.
- **Follow-up 5 — a per-attempt cgroup v2 boundary.** Proper per-run process
  ownership would resolve the remaining concurrent-claim and single-uid
  lockout. This direction was closed as not planned in #1862 (2026-09-28).

**Accepted risks:**

- **The attempt ledger's compaction depends on hard links.** Rewriting the
  ledger atomically (decisions 10/14) publishes the edited config by
  hard-linking a temp file to `config.lock` before renaming it into place
  (`agent/src/git.ts`, `rewriteLedgerAtomically`) — git's own lockfile
  protocol. A data volume that does not support hard links cannot run this
  compaction; that is a deployment constraint on this design, not a design gap.
- **A crash between the hard-link and the rename can leave a stale
  `config.lock`.** This is the same window git's own config writes have, not a
  new one this work introduces: any failure before the rename leaves the bare
  `config` file untouched, but a process killed at exactly that instant leaves
  `config.lock` behind, which would block a later git config write against the
  same bare until the stale lock is cleared.

## Docker-wired Codex worker: attempt seeds are also self-contained

On a Docker-wired worker running Codex, the attempt-path seed introduced by
this work is made self-contained the same way the canonical seed already was
(#1769 materialization): after every ref/checkpoint step, and still under the
bare's lock, the clone is dissociated from the bare because the Codex command
sandbox does not grant the bare and git inside the sandbox cannot follow the
alternate. This applies to both the canonical seed and, since the merge that
reconciled #1783 with #1769, the per-attempt seed as well (see
`runnerCloneForBranch`'s docstring in `agent/src/git.ts`).

## Amendment 2026-10-08 — #2512: retained recovery on unwired workers

The same-path exception in decision 15 applies to ordinary unwired keys
that never entered retained-source recovery. A retained-source claim uses
a fresh attempt path and model session regardless of Docker wiring.
Recovery must not run a model in the predecessor while its source and
evidence remain necessary for custody. This extends the fresh-path trade-off
to retained recovery without changing ordinary unwired continuity.

Discovery precedes forge refresh and disk preflight. Recovery reserves a
durable source-bound budget of 3 total iterations (blocked and nonblocked
together), with a five-minute deadline from the first reservation and the
existing exponential retry cap of 16 times its base. Reservations survive
crash, reclaim and successor handoff; reset requires a trusted, successfully
settled real model turn, or an explicit owner Resume of a
`worker_requeue_exhausted` hold renews it (up to 3 more iterations; see the
[ADR-1197 #3330 amendment](1197-transient-recovery-park.md#amendment-2026-10-25-3330-an-owner-resume-renews-the-retained-source-budget)). External restarts require a genuinely fenced
successor, not reuse of a discovered ready successor as execution authority.

This original terminal policy is narrowed by the #3495 amendment in
[ADR-1197](1197-transient-recovery-park.md): a confirmed persisted
`budget_exhausted` blocker can enter bounded timed retries, then an owner-held
park, when the API advertises support. Owner Resume of either retained park
can also renew the budget on a fresh claim; automatic grants contribute to
the derived claim episode. The later #3527 amendment adds an owner-held
`retained_recovery_adoption_failed` park for exact persisted adoption refusal,
with current ownership and quiescence proved. A fresh raw owner grant and
fresh owned claim renew one charged window; no grant reholds without capture
or model execution. Repeated adoption failure reholds. Other blockers and the
documented compatibility fallback still end `failed` with `keepCustody`, with
no failed-run Resume. The #3031 model-free preservation producer gains no
renewal authority. See the
[ADR-1197 #3527 amendment](1197-transient-recovery-park.md#amendment-2026-10-27-3527-owner-held-retained-adoption-retry).
In this retained-recovery path,
`worker_residue_blocked` denotes actual quiescence failure; archive size,
prerequisite, source, clock, preservation and adoption blockers have their
own accurate reasons. Healthy provider/empty-turn parks and the owner
worker-recovery-exhaustion hold keep their existing budgets.

An actual verified thin bundle under the cap can support local adoption
and model execution with locally available, verified prerequisites despite
unknown remote publication. A nonempty prerequisite list is not itself a
blocker; unavailable/unverifiable needed prerequisites or a still-oversized
fallback are. This local proof grants neither independent recovery, remote
durability nor custody release. Predecessor sources, pins, journals and
descriptors remain until existing verified final disposition or explicit
discard; guarded archive-release conditions are unchanged.

Healthy unknown publication stays in the same generation with the tip,
owed roots and publication time gate retained; confirmed durability requires
positive proof. No API/schema, hold-rebinding, custody-cap or #2486 behavior
change is included, and [ADR-1751](1751-continuation-custody-admission.md)'s
soft cap is unchanged. Local storage loss remains a limit: a failed
source-only run requires operator recovery from retained storage, and
export still requires a manifest-bound available archive. There is no new
download API or failed-run Resume. Downgrade during pending recovery is
unsupported because older workers may drop its recovery fields.

See the matching [ADR-1197 amendment](1197-transient-recovery-park.md#amendment-2026-10-08--2512-source-bound-retained-recovery)
and [user recovery guide](../docs/run-recovery-wait.md#bounded-retained-source-recovery).

## Amendment 2026-10-09 — #2512: terminal retained custody

A terminal run's retained recovery journal must not monopolize a branch's active
slot. After exact terminal ownership validation, the worker validates the full
journal and every source identity, then proves capture-mode quiescence over the
primary, retained predecessors, recovery source and recorded successor. This
also applies to canonical sources on unwired workers.

Detachment compares the full snapshot again after the proof, including recovery
counters and siblings. Under the bare lock it persists and reads back a
worker-owned config record, `uzi-retained.<runId>.journal`, containing
`{version:1,branch,key,journal}`, with the complete original journal. It marks
every attempt source reclaimed and clears only the matching active slot.
Interruption at write, readback, ledger append or clear retains active evidence
or both records for a bounded, idempotent retry. Malformed, duplicate,
conflicting or unattributed evidence refuses detachment and inventory.

Protected records preserve custody evidence, source paths and recovery pins;
they grant no seed, discovery or executor authority. Inventory and ledger
compaction include their sources; the former retention sweep also protected them.
#1858 disables automatic retention deletion. Backup validates the exact run's
full protected descriptor and ledger identities before selecting its current
clone or a retained predecessor, even after a newer run owns the active slot;
completed and cancelled runs with protected sources remain eligible. Inconclusive
evidence fails the backup cycle without replacing the previous latest backup.
The backup remains a selected-source snapshot, not an atomic archive of all
siblings, and detachment grants no remote durability or server custody release.

The per-key attempt-mode marker is persisted before releasing the active slot.
Later runs use fresh attempt paths and model sessions even without Docker;
a canonical source needs no invented attempt id or on-disk marker. Explicit
owner discard addresses the exact protected run, deletes only its validated
pins and descriptor, leaves source bytes intact, and preserves any newer active
journal and the persistent attempt-mode marker.

## Amendment 2026-10-09 — #2512: verification resource limit

**Historical cap policy:** the 1 GiB limit below is superseded by
[ADR-1197's Amendment 2026-10-11 — #2743](1197-transient-recovery-park.md#amendment-2026-10-11--2743).
The current delivered decoded-history cap is worker-configurable through
`UZI_RECOVERY_DECODED_LIMIT_BYTES`, default 8589934592 bytes (8 GiB), with a fixed
ceiling of 68719476736 bytes (64 GiB). The linked amendment records the reported
offline measurement, startup validation, cumulative repeated-read accounting,
restart behavior and deployment exposure boundary. Full reachable-history hash
verification, prerequisites, custody, cancellation, deadlines and archive
quotas remain unchanged. The cap is not a RAM limit: streaming content buffers
are independent of it, metadata listings retain the 64 MiB `GIT_MAX_BUFFER`
output cap, and Git-internal delta decompression and sibling-worker exhaustion
remain the accepted #2512 residual risk.

Human review authorizes a 1 GiB delivered decoded-history limit for reachable
object integrity verification, even for a thin archive below 64 MiB. The
worker verifies hashes under the existing deadline, records a visible blocker
in `uzi run recovery` and its log on overflow, and retains source and custody
on overflow, timeout, corruption or interruption. This limit is separate from
archive size and does not make a thin archive independently recoverable.

The 1 GiB budget counts delivered object contents cumulatively within a
recovery operation, including repeated verification reads. The delivered-byte
cap does **not** bound Git-internal delta decompression memory. The deadline limits only duration, and the shared worker cgroup
does not isolate this verifier from sibling runs. The resulting residual
resource-exhaustion risk is deferred scope, as authorized by the human
review on 2026-10-09 (#2512).

## Amendment 2026-10-14 — #1859: shared per-key residue retention

**Historical implementation record — superseded by #1858 below.** The entire
quoted description records #1859's delivered sweep, not current deletion policy.

> The Docker-only sweep and unwired accepted-gap paragraph in *Disclosed scope
> reductions* records the original implementation. Current code closes that
> residue-reclamation gap without changing ordinary unwired canonical continuity
> or the recovery-enabled fresh-attempt behavior recorded above.
>
> In `agent/src/git.ts`, `runnerCloneForBranch` calls the shared `sweepResidue`
> under the bare lock **after successful canonical free and before the new seed**.
> The attempt path calls the same helper after seed/live registration.
> Abandoned-attempt and orphaned-skills cleanup remains exclusive to the attempt
> path; canonical reseeding adds residue cleanup, not those phases.
>
> The helper considers direct siblings of the same clone key that match the exact
> parser grammar `.uzi-residue-<key>.residue-<uuid>` (`<uuid>` is a lowercase v4
> UUID). Five entries is a best-effort retention target, not a disk bound. It sorts
> the original candidates by their own lstat mtime, then basename, and considers
> only the original oldest excess slice. A refused excess entry stays; no newer
> entry is substituted to compensate. Parent validation and complete enumeration
> precede reclamation. A private fixed 4096-direct-entry budget bounds this
> enumeration, not storage; overflow skips all residue reclamation for that sweep.
> The budget is not a setting. With no excess, the helper returns without a
> redundant journal discovery.
>
> Expensive residue candidate processing is separately capped at 16 attempts per
> sweep, counting refusals. A per-clone-key in-process cursor rotates through the
> original oldest excess slice, so a persistently refused prefix cannot starve
> later excess. The cursor records ordering position only, never safety evidence;
> every attempt repeats the fresh checks below. The newest five remain outside
> the candidate slice. Cursor storage is a 128-key LRU, cleared when no excess
> remains. Process restart or LRU eviction starts that key from the oldest again.
> This is a work-count bound, not a hard elapsed-time bound: a started operation
> still settles under its existing safety/deletion deadlines before returning.
>
> Before deletion, fresh readable journal discovery protects a candidate or any
> descendant named by recovery evidence, and the live registry protects live paths.
> Deletion requires an affirmative scoped seed-process verdict, with journal,
> live and quarantine checks repeated around the proof and before deletion.
> An active or newly latched unreadable-unattributed worker quarantine keeps all
> residue entries. False, absent or unverified proof and generic thrown proof keep
> the candidate with bounded diagnostics; classified control/recovery
> interruptions propagate. Fresh-attempt seeding's unreadable-process relaxation
> never authorizes retention deletion. Off Linux, an absent process verdict keeps
> entries rather than inventing proof. See [ADR-2213](2213-worker-residue-quarantine.md#amendment-2026-10-14--1859-residue-retention-veto).
>
> Canonical retention in `agent/src/runner.ts` forwards the existing configured
> best-effort Docker handling. Unwired workers gain no daemon obligation.
> Attempt retention preserves its existing `processOnly: true` posture.
> **Follow-up 3 remains an inherited risk**: this change introduces no confirmed
> container verdict and does not redesign Docker teardown. Existing runner-uid,
> path/name validation and deletion deadlines remain in place. A possibly alive
> rm stops further cleanup; a file or symlink residue entry is unlinked itself,
> without following its target or recursively deleting through it.
>
> Safety can leave more than five entries. This adds no hard disk bound,
> background timer or custody change. At delivery, the Linux
> `task test:clone-quiescence` image build timed out before actual cases; real
> procfs/uid verification from that leg remains incomplete, pending maintainer
> verification.

## Amendment 2026-10-18 — #1858: retain artifacts, diagnose accumulation

Refs #1858: retention-only, non-closing delivery. `diagnoseRetainedArtifacts`
replaces automatic sweep deletion of disposable-kind attempts (abandoned and
crash-window live orphans), shared own-key residue at both canonical and attempt
entries, and orphaned skills on every worker. All those artifacts remain; there
is no safe automatic reclaim mechanism. No process scan, daemon listing (including
repeated clean listings), time, age, count or disk pressure authorizes retention
deletion. Current unwired status does not prove absence of prior daemon exposure.

The read-only helper validates the direct parent and observes at most 4096 direct
siblings, without a recursive byte walk. Observed counts are lower bounds with
completeness; overflow or read failure gives partial/unknown evidence, never zero
by inference. Existing predicates fail closed. A true `custodyHeld` result means
protected-or-unreadable, so attempt classification is partial without a second
probe. There is no retention proof, deletion, rename or retired-ledger append.

Known excess alone (>3 attempts, >5 residue, or >0 orphaned skills) can emit
`runner clone retention: automatic reclaim disabled`, with a sanitized, truncated
key and observed counts/completeness. Warnings are limited to one per hour per full
canonical key in a bounded 128-key LRU; restart or eviction may warn again.
Diagnostic memory and enumeration are bounded; retained bytes, identity metadata
and the safety inventory are not. Ledger compaction keeps identities for present
paths. Existing process/teardown scope over non-live paths and compaction work
grow with inventory; no cap skips safety checks.

Normal cleanup, `beforeFree` / `freeCanonicalClonePath`, quarantine, capture and
operator discard contracts remain unchanged. The process-proof / daemon
pending-create residual remains; #1860 is separate daemon mediation, and #2852's
Docker and unregistered-writer remainder is not fixed by C's registered-process
strengthening. This delivers no proxy,
marker, ledger, API, schema, configuration flag or new infrastructure.

Attributed attempts and paired skills may use the existing guarded
[retained-source discard](../docs/run-recovery.md#retained-sources-with-no-open-hold-worker-local-inspect-and-discard).
Shared residue and orphaned skills have no supported generic reclaim route.
Server custody discard alone is not local writer-exclusion proof.

## Amendment 2026-10-27 — #3404: durable completion-source authority, executor lifetime seal and restart retirement

Refs #3404. This amendment resolves one residual only: the **registered-process
provenance residual** that the 2026-10-24 owner decision left open for persisted
completion sources (the persisted half of R1857-02(e)). It does not complete #2852.

### Owner decisions, 2026-10-26

1. **Unknown-retain for both historical harnesses.** A completion source that
   cannot present authenticated, durable provenance is retained until a guarded
   operator discard, whichever harness produced it. Classification guesses,
   process scans, receipts, saved outcomes, a restart or the absence of an
   executor never become proof.
2. **The rollback fence is accepted.** A completing bare journal that carries the
   new fence (below) is rejected by an older worker's strict journal parser, so
   an older worker refuses to attach, recover or discard it. Operators accept
   this as the cost of a fence an older worker cannot silently clear.

### Supersession

The 2026-10-24 rule, "persisted/unknown-provenance sources keep today's behavior
for both harnesses" (recorded in Follow-up 4 and the C contract above, and in
`specs/human.md` Feature #1783), is **superseded** by this amendment. Those
passages stay as the history of the 2026-10-24 boundary; the current rule is:

- A persisted completion source is released after a restart only when the
  durable authority below proves it. Legacy, unauthenticated, mixed, partial,
  corrupt, unproven and crashed-`active` sources are retained, with their
  associated metadata and artifacts, until guarded operator discard.
- There is no TTL, cap or disk-pressure reclamation, and no new generic override.
  Retained bytes are unbounded and recurring; capacity cost and occurrence rates
  are unknown.

### What was built

- **Worker lifetime lock W** (`agent/src/authority-lock.ts`). Acquired in
  `main.ts` before `ensureRunnerTmpdir`, with util-linux `flock` on a permanent,
  private lock file under `<dataDir>/.uzi-authority`, held for the process
  lifetime with no release. A second compatible worker on the same data
  directory, a missing util-linux `flock`, a data volume that is not local
  ext4/XFS, untrusted lock metadata or an unavailable procfs descriptor path
  (the lock file is created through a held directory descriptor) refuses
  startup. The pod-epoch shared lock is unrelated to W.
- **Authority transaction lock A** (same directory). A per-transaction exclusive
  lock with a bounded wait on a second permanent file, serialized in process by a
  keyed mutex. Nested callers borrow the opaque active transaction; calling with a
  lifetime beneath a held A is refused rather than left to deadlock.
- **Lock order** `P -> W -> A -> C -> S -> J -> B -> O` (pod ownership, worker
  lifetime, authority transaction, capture cycle, source reservation, journal,
  bare, outbox), plus one edge outside the chain: the per-hold lock H
  (`PredecessorSettler.withHoldLock`) is outer to A, so the order there is
  `H -> A -> C -> S -> J -> B`. Registry and seal joins precede A, and a caller
  never holds C, S, J or B when it asks for A.
- **Authenticated storage and source slots** (`agent/src/completion-authority.ts`).
  An enrollment record binds a storage UUID, the layout and the canonical data
  root. The MAC key is derived, domain-separated, from the worker join token.
  Each source path has one slot keyed by its normalized location digest, in state
  `active`, `claude_ready`, `sealed`, `ineligible`, `retiring` or `retired`, and
  256 head shards record the latest slot sequence per key so a restored old slot
  file is refused rather than trusted. Bounded pending footprints (bare mutation
  or destructive operation, `running` or `settled_failed` with exact residue) ride
  the epoch under A.
- **Source-use epoch invalidation before effects.** Before the worker uses a
  source path (real Git attach, seed, normalize, replace or discard, pre-start
  predecessor capture, executor launch, binding replacement) it durably installs
  a fresh random epoch in an `active` slot. A successor process cannot advance an
  active foreign epoch; only the exact live owner, after its required settlement,
  or the guarded operator discard can. The dispatch inventory is
  `agent/src/git-authority-hooks.ts` (`admitSourceUse`, `beginBareMutation`,
  `assertBareClear`, `beginDestructive`), implemented by
  `agent/src/authority-runtime.ts`. A call whose footprint the inventory cannot
  establish is refused rather than turned into a store-wide blocker.
- **Irreversible executor lifetime seal** (`agent/src/codex/executor-lifetime.ts`).
  A Codex executor's admission fence is monotonic (open, sealing, sealed). A
  failed or unproven seal stays in `sealing` and is never re-sealable. It joins
  the actual producer, observer and cleanup promises, not the enclosing run
  promise, and is never awaited under a safety, journal or bare lock. Codex
  eligibility requires `sealed`. A fresh known-Claude source uses the explicit
  `claude_ready` classification, which is not an executor lease and carries no
  Codex seal; Claude process and quiescence checks are unchanged.
- **Versioned source and fence** (`agent/src/completion-source.ts`).
  `CompletionSourceV2` extends the V1 attempt provenance with storage identity,
  harness and worker/executor/registry/facade incarnations and the epoch. A
  certificate is an HMAC over the canonical source-core digest, minted only by the
  authority store for the exact live lease. The journal fence is exactly
  `{version:1, sourceUseEpoch, sourceCoreDigest}`.
- **Fence in the bare journal** (`agent/src/git.ts`). Written as the last key of
  the completing recovery journal, made durable and read back. A different fence,
  a protected descriptor, a stopped marker or a clear that would drop the fence
  refuses (an orphan reclaim, for one, may not clear a fenced journal).

### Publication write ordering

Triggered by `endFlightSourceUse` in `agent/src/runner.ts` after the flight's
worker-owned source-capable tails were positively joined. It never fails the run
and never retries model work. A flight that cannot publish ends the path
`ineligible`.

1. (Codex) seal the executor lifetime, outside every lock.
2. Under one outer A: re-verify the epoch, owner and live HEAD and roots against
   the bound core, and certify the core.
3. Under J then B (inside A): install the fence, sync the Git config and the bare
   directory, read it back.
4. Rewrite the N cohort records (MAC, write, file sync, rename), sync the run
   directory once, read back, and re-enumerate the physical run directory (a
   malformed, unknown or unattributable entry refuses; an entry that disappeared
   is a failed proof).
5. Publish the slot transition (`sealed` or `claude_ready`) **last**, with the
   authenticated cohort manifest, syncing the slot file and directory and the head
   shard file and directory.

Any failure leaves the slot unpublished, so certified records never confer
eligibility on their own. Durability is awaited asynchronously; no `fsyncSync`
and no fsync on ordinary command, root or callback admission. Cost: **N + 7**
barriers for a cohort of N (N record syncs and one run-directory sync, two for the
fence, four for the slot and head shard), asserted by
`agent/test/completion-publication.test.ts`.

### Restart retirement

`forgetCompletedGeneration` (`agent/src/recovery.ts`) takes the authority first,
before any source inspection or source-dependent preflight, under the outer A:

- the slot is published (or retiring), the physical run directory's generation
  members equal the slot's cohort, every member carries the identical certified
  V2 source, and the completing bare journal carries exactly the source's fence;
  known Codex additionally needs `sealed` and the exact certificate;
- unknown, legacy, mixed, corrupt or unattributable records retain without
  reaching inventory;
- one narrow exception (issue #5053): on the receipt re-drive only (the boot
  sweep, the terminal-source pass and the live re-drive, all through
  `resumeInventory`), a generation
  whose every record carries an unversioned legacy source and whose verdict is
  `invalid` still reads #2625 redundancy-claim evidence from the owned bare
  (resolved and matched exactly as on the release path). It inspects no clone,
  runs no preflight, enters no boundary and keeps the `invalid` outcome; the api
  re-proves the claim. Mixed cohorts, every other retained verdict and the
  handoff caller's retained (non-plan) verdicts claim nothing; the certified
  plan path, handoff included, claims as before;
- the in-memory binding of a running process remains a veto, never the authority;
  the existing receipt, custody, quarantine, live-execution, Docker, cancellation,
  identity and content safeguards still apply.

Destruction is a **retiring** transaction. Before the first deletion the slot
enters `retiring` with an authenticated manifest in deletion order (clone, fence,
paired skills when present, bundles, records, the receipt-bearing record last)
and the prior publication digest. Progress is recorded from confirmed absence of
the leading prefix. After a joined partial failure the retiring record alone
authorizes a residue retry, which refuses additions, changes and unexplained
absence and never reopens source use. The **retired tombstone** is written only
after confirmed exact cleanup, a synced deletion of the records and no pending
binder, and is never garbage collected; fresh use of the path issues a new epoch.
Retirement writes the slot a fixed number of times regardless of cohort size; in
`agent/test/completion-retirement.test.ts` (cohort of 3 with a paired skills
directory) that is eight slot writes (32 barriers) plus one run-directory sync,
not counting the Git config writes of the fence clear.

### Operator discard

The existing guarded retained-source discard is the only takeover: it installs a
fresh `retiring` epoch whose manifest is the footprint the discard already
authorizes, whatever state the slot held (a crashed worker's `active` epoch, an
`ineligible` slot with settled residue), and refuses only on a `running` pending
record. No generic force-clear exists.

### Continuing arrivals and costs

- Sources produced before this change, or by a worker that crashed before
  publication, keep arriving as unknown and are retained; nothing migrates them
  into proof.
- An unresolved bare mutator (a pending `update-ref -d`, a detached destructive
  `rm` after owner death) blocks that repository's seeds and the exact footprint
  indefinitely. No process scan, PID absence or empty lock holder clears it.
- A slot left `active` by a crash blocks reuse of its path until discard.
- Issue #3638 (see the [ADR-2396 amendment](2396-worker-memory-guard.md#amendment-2026-10-30-cooperative-memory-source-settlement-issue-3638))
  leaves this crashed-active boundary unchanged. A memory-parked flight's
  teardown ends its source use cooperatively, and only on positive evidence (a
  park witness and a confirmed durable `ineligible` end); anything less keeps the
  slot active as above. A crash after the park ACK and before teardown still
  leaves the slot active.
- Changing the worker join token on a reused data volume makes the stored state
  fail authentication; the worker retains rather than trusts it. No rotation
  path ships.
- Restoring a head shard together with the slots of the keys being read,
  including a volume snapshot restore, is not detected across a restart.

### Not shipped and residuals that remain

- Docker accepted-but-invisible creates (#1860) and unregistered or sibling
  writers are unchanged: `sourceTailsJoined` does not include Docker teardown
  state, and no process scan or Docker listing confers authority.
- Claude terminal proof is not claimed; `claude_ready` rests on the existing
  Claude quiescence checks and closed worker-owned admission.
- Per-attempt cgroups (#1862), automatic reclaim (#1858), and the custody
  reclaim and SETTLE/CLEANUP separation (#2746) are unchanged.
- No hosted or multi-worker acceptance of the crash behaviour is claimed here;
  hosted acceptance remains a separate human step.

## Amendment 2026-10-30 — #3645: coordinated terminal-owner handoff

Refs #3645. Builds on the #3404 amendment above and is serial with #3638 (landed)
and the open #3639 and #3644. It changes how a successor claimant meets a
terminal owner's fenced source. It does not change the fence, the certificate
or the authority store.

### The problem

A terminal owner whose completing bare journal carried the #3404 completion-source
fence left an orphan that the successor's reclaim could not clear. The reclaim
called the uncertified `retireRunnerClone`, `refuseFenceDrop` refused the fence
drop at `journal_validation`, and the successor failed instead of being seeded.
The refusal is correct: an uncertified path must not clear a fence. What was
missing is a route that retires the source through the certified chain.

### Routing

- `RunRunner.reclaimTerminalOrphan` reads the exact owner journal before any
  effect (`GitCache.readOrphanJournalFence`, one bare-lock read that uses the
  strict journal reader and reports `changed`, `unfenced` or `fenced`). A worker
  without authority reports `unfenced` and keeps its baseline behaviour.
- For a fenced journal it calls `RecoveryCoordinator.retireCompletedSourceForHandoff`,
  which drives the existing certified chain: `forgetCompletedGeneration`, then
  `verifyDurableRetirement`, then `withCompletionSourceBoundary`, then
  `retireRunnerClone` with `expectedFence`. The owner's receipt only selects the
  generation; it is never a certificate. Every certificate, cohort, epoch, source,
  fence, artifact and pending-operation check is redone, and nothing is synthesized.
- `refuseFenceDrop` stays at every call site, including the two the orphan path
  reaches (`retireRunnerClone`, `releaseAttemptInPlace`). The #3404 sentence "an orphan
  reclaim, for one, may not clear a fenced journal" stays true: the handoff
  retires through the certified chain, it does not clear a fence from the
  orphan path.

### Lock order

The handoff is entered holding none of A, C, J or B. It takes A (bounded by the
claimant's `authorityWait(flight, CLONE_AUTHORITY_WAIT_MS)` and ended by its
lifecycle signal), then J for selection only (released), then C in `skip` mode so
it never waits behind a coordinator pass, then J again, then B inside the
boundary. The claimant can still queue for A behind a coordinator cycle that holds
it. That wait is bounded by the wait above (the lesser of 300 seconds and the
remaining maintenance budget) and, on timeout, is a retained stop. There is no
new sleep, timeout or generic retry.

The timeout is the typed `AuthorityLockBusy`, a subclass of `AuthorityRefusal`
with the unchanged message `authority lock timeout`, thrown at the two timeout
sites in `agent/src/authority-lock.ts`. Every existing `AuthorityRefusal` handler
still matches it. Only a timeout while acquiring A is `authority_busy`; every
other refusal and every abort propagates unchanged, except a failed journal read
during selection, which is `uncertain`.

### Outcomes and the claimant disposition

The coordinator answers with a typed `CompletedRetirement`, or `not_completion`
when no record of the owner carries the fence.

| Outcome | Claimant disposition |
|---|---|
| `retired` | Re-admit through ordinary admission. |
| `pending` (including `authority_busy`, `preflight`, `cycle_busy`, `action_failed`) | Retained stop: `RetainedRecoveryStop`, no terminal report, nonterminal, bounded by `RUN_MAX_REQUEUES`. |
| `uncertain` | Retained stop. |
| `invalid` (retire mode) | The unchanged outward refusal. |
| `unsupported` (retire mode) | The unchanged outward refusal. |
| `not_completion` (retire mode) | The unchanged outward refusal. |

After every non-`retired` outcome the journal is re-read. `changed` re-admits (the
pair was retired or replaced under the call). A re-read that throws keeps the
outcome's own disposition. Re-admission is bounded: at most 2 per claim, and the
third is a retained stop.

A seed that meets a slot still `retiring` (typed refusal kind `retiring`) is a
not-ready retirement and a retained stop. This applies to a fresh claim as well as
after a re-admission: a retirement interrupted before the claim arrived leaves the
same slot. It fails safe, because a retained stop is nonterminal and bounded by the
requeue cap; the diagnostic names no owner or path when none is known. The untyped
operator-discard refusal is raised only inside the discard itself, so a seed never
sees it. A `retiring` slot with no blocking pending record is a retained stop. A
retiring slot whose pending record is still running, or whose destructive record
settled failed (as an interrupted operator discard can leave it) raises the untyped "source has an
unresolved pending footprint" refusal at seed first, which stays terminal; it is
outside this change and recorded as a residual.

An error thrown while the entry prepares the retirement once A is held (an I/O
error on a bundle or skills `lstat`, the completion-check cleanup, the redundancy
claims) is `uncertain`/`preparation_error`, never a raw throw that would reach a
failure reason. Any AuthorityRefusal, lifecycle aborts and a spent maintenance
budget still propagate, and the background sweep is unchanged. In classify mode a
coordinator that is disabled or has no authority scope answers
`uncertain`/`classify_unavailable` (a retained stop), not `not_completion`: it
cannot rule out a fenced journal. Retire mode keeps `not_completion`.

### A fenced journal that has retained sources

The certified chain does not retire a journal that carries an episode or retained
sources. Authority decides the disposition, in classify-only mode. Classify-only
selects by fence, looks the authority slot up by clone path, verifies, enters no
boundary and deletes nothing; its only side effect is the settlement drain every
outer A acquisition already runs.

- Only a classify `not_completion` (no record carries the fence and no authority
  slot covers the path) reaches the unchanged baseline `detachTerminalRetained`,
  and that detach is bound to the classified fence: a fence that appeared or
  changed meanwhile is never detached on the earlier answer.
- Every other outcome is a retained stop and is never detached, so the journal,
  fence and bytes stay reachable.
- No protected-descriptor extension was added.

### Quiescence exclusion

The completion boundary's quiescence request counts other claims in flight. While
the handoff runs, the pre-seed claimant's own run is excluded from
`otherClaimInFlight` only while it is the exact current pre-seed flight: its
execution tail is the recorded tail (a queued duplicate that replaced it is not
excluded), it has no claim fence, is not cancelled, is not shutting down, and has
no worktree, clone or attempt. The predicate is rechecked after each awaited
quiesce; if it no longer holds the boundary retains. This is parity with
`quiesceRun`, which excludes the flight's own run. Every other execution tail,
live attempt and the owner's own tail still count; default boundary calls are
unchanged.

### Exhaustion

A retained stop leaves the claimant's own `ClaimRun` custody hold open and fabricates
no evidence. `ReadWorkerExhaustionEvidence` reads it as `custody_uncertain`, so at
the requeue cap (including 0) the run parks `recovery_wait` with cause
`worker_requeue_exhausted` for an owner Resume or Cancel. Every claimant that can
reach this path has the hold: profile-bound runs are routed to the isolated runner
and never reach `RunRunner`, the other kinds have their own runners, and current
images advertise the recovery capabilities the hold requires. Every claim opens its
own hold and the stop leaves it open, so at the default cap of 3 this stop loop accrues
at most 1 + `RUN_MAX_REQUEUES` (4) open holds per exhaustion episode, below the default `custody_hold_limit` of 8; those holds
count toward the owner's admission units (one unit per run and original worker since #4162, ADR-2445), so several
exhausted runs can hold the owner's new claims queued until those holds are discarded or
released; Resume and Cancel leave them open. The `stopOnHeldSource` stop accrues holds the same way. `TestClaimantHandoffExhaustionLiveDB` proves one open
hold per claim, all holds open at the cap (0 and 3), a cancel leaving them open and the ownership change; the
Resume and admission statements rest on the code (`ResumeWorkerRecoveryEpisode`, `fn_custody_admission_count`).

### Diagnostics

The orphan events gain a closed-set `retirement_subreason`, taken from
`OrphanRetirementSubreason` in `agent/src/git.ts`: `fenced_source`, `pair_changed`,
`completion_pending`, `completion_preflight_retained`, `completion_unverified`,
`completion_uncertain`, `completion_unsupported`, `authority_busy`,
`published_source_retained`, `remediation_retained` (#4058) and `unknown`. Anything outside the set is written as
`unknown`, and no error text, path or provider output is included. Outward errors
are unchanged. See [Reading orphan-reclaim diagnostics](../docs/run-recovery.md#reading-orphan-reclaim-diagnostics).

### Rejected alternatives

These came from the preserved earlier attempt (`bc3c7750`).

- A 10 second wait on the owner's execution tail. A live owner tail is `pending`
  and a retained stop, with no wait.
- A boolean result whose `false` fell back to the uncertified reclaim and its
  terminal refusal. The typed outcome replaces it.
- A waiting capture cycle under A.
- A reseed that bypassed #3638's held-source mapping. The loop keeps
  `reseedAfterReclaim` and its `SourceUseHeldRefusal` mapping.

### Known residuals

- A same-process Codex owner without a live disposal witness, a permanently
  refusing preflight, or a valid episode-bearing fenced source stays retained
  until requeue exhaustion, then owner-held.
- Profile-bound runs never reach this path.
- Human and live acceptance on the exact PR head (E2E phases 32 and 71, and the
  combined lane after #3644) is not claimed here.

### Related issues

Out of scope: #3638 and #3639 (memory-park settlement) and #3644 (same-run restart).


## Amendment 2026-11-07 — #4066 shutdown settlement barrier

Refs #4066. Builds on the #3404 and #3645 amendments above. It changes what a
graceful worker exit waits for and reports. It does not change the authority
store, the fence, the certificate or any refusal.

### The problem

A graceful exit trusted that every authority settlement was durable once
`worker.run` returned. It was not: a settlement could be queued behind a holder of
A, spliced out of the queue by a drain that had not finished, applied inline by
code detached from the transaction that owned it, or owed by a Git child or a pin
continuation the caller's deadline had abandoned. Causation of the incident that
motivated the issue is not proven; the amendment closes the mechanisms the code
showed.

### Admission order

`finishWorkerShutdown` (`agent/src/shutdown-barrier.ts`), called by every graceful
exit in `agent/src/main.ts` before its stop log:

1. `worker.run` is joined by the caller.
2. Registered producers, outer transactions (with the inline applies their owners
   joined) and Git children and continuations, including their settlement promises
   (`GitCache.pendingWork()`), are joined together, repeated until quiet; none of them
   is cancelled.
3. `sealForShutdown`: a new outermost transaction throws `AuthorityShutdownRefusal`
   (a subclass of `AuthorityRefusal`). The runtime's own drain is exempt.
4. `drainForShutdown`: the final drain of what is queued.

Step 2 has no timeout; the 35 s observer reports past the deadline without cancelling it.

### Owner-join lock lifetime

An inline apply completes while A is held. The settling transaction registers the
apply, and the outermost callback joins its inline applies (`#closeInline`) before
its transaction releases A. When the join observes none outstanding it marks the
transaction closing in the same tick; a settle that arrives after the closing mark
queues for the drain instead of applying inline. The join has no timeout and takes
no second lock, so the lock order is unchanged and A is never taken beneath B.

### Result deadline and decision

The worker logs one `worker_shutdown_result` (`drained` or `incomplete`, fixed
reasons, counts, at most 16 operation ids, no paths or error text) within 35 s of
the first signal, or of barrier entry when no signal came. The observer is armed
first-wins and the first decision stands. After an `incomplete` decision the
barrier keeps joining the actual work until it completes or the process is killed,
and any late settle stays queued. `incomplete` sets exit code 1. The 15 s
publication grace is unchanged.

Compose (`stop_grace_period`) and hosted pods (`terminationGracePeriodSeconds`,
`controller/internal/kube/render.go`) allow 40 s, the 35 s result deadline plus a
5 s margin. The pod field changes the pod spec hash, so upgrading the controller
rolls every hosted worker once through the paced roll
([ADR-1470](1470-paced-hosted-worker-rolls.md)).

### Failure model

A settlement is durable once its slot was written with `writeDurable` and the
directory sync returned. The tests prove process crashes. For a power loss before
that sync the rename is either lost (the previous `running` slot survives) or kept
(the slot is one ahead of its head and the next transaction completes it through
`#load`). Neither outcome is re-proven here.

### Unchanged residuals

The #3404 and #3645 residuals stand. An unresolved record is refused indefinitely
and there is still no generic force-clear; the guarded operator discard is the only
takeover. An `incomplete` result never certifies anything: any unresolved record
keeps its protections (a successor still refuses it, the intended fail-closed
answer), while a write already started may still complete after the diagnostic;
`incomplete` can also occur with no enrolled operation. A bounded
`bare_slot_refusal` warning (once per operation per process, no paths or footprint
text) now says which kind of record a refusal met.

### Not claimed

Hosted and compose end-to-end acceptance is pending owner acceptance. Power-loss
durability is not claimed.

## Amendment 2026-11-06 — PRD #3431 M1b: gated settle-and-delete at a verified pod epoch

Refs [PRD #3431](../prds/3431-pod-epoch-reclaim.md) M1b. Builds on the #1858 and #3404
amendments above. It adds a deletion phase to the first-process pod-epoch pass
(`runPodEpochShadow`, `agent/src/pod-epoch-reclaim.ts`) that reuses the existing operator
discard core and the existing authority store. It adds no new deletion primitive, no new
authority record and no resolver. Those two amendments remain the history of their
boundaries: the #1858 "no safe automatic reclaim" statement still holds in production
except on the one worker an operator opts in (below).

### Activation gate

Amended 2026-11-10 (#4134): the compile-time constant `EPOCH_RECLAIM_DELETION_ENABLED`
is gone; a startup opt-in replaces it. `readEpochReclaimDeletionActivation` reads
`UZI_EPOCH_RECLAIM_DELETION` once in `main.ts` before the pod epoch is created: unset,
`""` or `0` is off, `1` is on only with `UZI_EPOCH_LOCK=1` and a Docker wiring, and anything
else refuses startup. Without the opt-in the pass stays shadow-only:
no proof is created and nothing is mutated, whatever deletion dependencies the caller
supplies. The opt-in only permits attempting the phase; every gate here stays conjunctive.
The chart default is off, and the controller sets it for at most one selected hosted Docker
worker (`workers.epochReclaim.deletionCanaryWorkerId`).

`main.ts` wires the dependencies (`buildPodEpochDeletionDeps`: authority
runtime, `RunRunner.withSourceReservation`, the worker-wide deny-only capture-mode proof
as `quiesce`, GitCache). A test-only symbol sentinel
is the only other way the phase runs; nothing under `agent/src` passes it. Live
enablement waits on the #3851 implementation being in the deployed worker image and on
refreshed R9 measurements; hosted acceptance is also pending.

### Disposal is plain-only, through one core

The phase calls `discardStoppedSource`, the same entry as the operator's plain discard,
with a worker-issued epoch proof. The epoch branch of `discardRetainedSource` refuses any
mode other than `plain` (`invalid_epoch_proof`), so a protected source is never disposed of
by this path. The phase runs only on an `eligible` shadow verdict with `attested`
authority, an intact pass and a native reclaim scope on the ownership.

### Admitted shapes and structural keeps

The epoch path admits three shapes, each one attempt, one part, sole namer of its path:

- **(a)** the strict three-key journal `{runId, clonePath, attemptId}` (exact raw string,
  no other key) with the attempt ledger `live`, footprint present or missing;
- **(c)** the same journal with the ledger already `retired` and the footprint missing
  (the retry of an interrupted settlement); the retired append is skipped;
- **(b)** the explicitly valued `[""]` empty-journal repair over a `retired` ledger and a
  missing footprint: metadata settlement only, no bytes.

Everything else is kept and counted without any authority read or proof: a no-key journal
(`[]`), a valueless key, duplicates or extra fields, and every marker-less canonical source
are `kept_unrecoverable_shape`; a `local_protected_discard` disposition is `kept_protected`.
Structural keeps never downgrade the verdict. The epoch disposal also refuses any ledger state other than `live` or `retired`
(`reclaimed`, `abandoned`), so a `reclaimed` or `abandoned` attempt with an empty journal is kept
as `kept_unrecoverable_shape`; `[""]` is admitted only as the exact retired-empty-journal
repair (shape b). Journal shape and ledger state are classified before any deletion-phase authority read (the shadow pass has already read ownership and holds).
The shadow pass's `would_delete` may still count such an attempt. A successor's journal is never cleared.

### R5: the proof constructor narrows itself

`createEpochDiscardProof` refuses before granting a proof when the selector is canonical
(an epoch proof names one `ATTEMPT_ID_RE` attempt) or the expected journal is `[]`; a string
journal must parse to exactly the three keys bound to the selector and path. The shape
check in the pass is therefore not the only guard.

### R9 limits (owner answer seq 1162, 2026-11-06)

Epoch-only defaults that test seams may only lower (`epochLimits` in `agent/src/git.ts`):
metadata 16 MiB, worktree content 512 MiB, object store 4 GiB per object-store snapshot
(logical verification work, not a memory ceiling), metadata records 131,072 (the epoch
object-occurrence cap follows it), directory entries 16,384; `maxBares` 1,024 and
`maxSeenPaths` 4,096 unchanged; Git's delta base cache pinned at 96 MiB. An overflow
observed in the content stage is a settled keep (`epoch_content_unproven`). Every
indirection-bearing input is classified before any shared bulk budget is charged, and an
overflow while reading one is UNKNOWN, never a keep. The legacy non-epoch caps are
unchanged.

### Run-wide holds

Deletion needs a fresh terminal lifecycle and a holds response whose list is empty AND whose
`run_open_holds` names the run with count exactly 0; absent, mismatched or non-zero is
unknown and keeps the source. The api reads the predecessor pod's stored capabilities and
the pass runs before the successor registers, so the first roll onto an image advertising
`recovery_run_open_holds_v1` gets no count and keeps everything.

### Per-source order

Serial, each source settled before the next: authority transaction A, then the run's source
reservation S inside it, then fresh lifecycle and hold reads inside S, then the proof (its
`checkLive` binds the reservation and the exact active transaction), then the discard
(the #3404 operator-discard takeover comes last, immediately before the first delete), then
`endSourceUse` after any takeover, then release of S and A, and only then classification.
A thrown error after the discard began is unproven and fatal: the pass keeps EX and refuses
admission. The deletion re-inspection also requires a fresh `bytesState` of `measured` for a
present source (#3851, 2026-11-10).

### Authority persistence model (existing mechanisms only)

- `writeDurable` (`agent/src/completion-authority.ts`): tmp file `O_EXCL|O_NOFOLLOW`,
  write, file sync, directory identity check, rename, directory sync.
- `#save`: slot write, read-back, then head shard.
- `#load`: a slot exactly one ahead of its head is finished only under a writable
  transaction; a read-only load refuses it.
- The takeover save and the `beginDestructive` save both return before the first delete.

### Crash table (process crash only)

| Crash point | State left | Next epoch |
|---|---|---|
| Before or inside the takeover save | prior slot, or `retiring` | ordinary candidate, or retaken |
| After takeover, before `beginDestructive` | `retiring` | retaken |
| Inside or after the `beginDestructive` save, before its settle | `retiring` + pending `running` | **kept, not recovered** |
| After settle ok | `retiring`, footprint gone | retaken, metadata settlement |
| After settle failed | `retiring` + `settled_failed` | retaken, delete retried |
| After the retired append, before the journal clear | ledger `retired` | retaken, no duplicate append |
| After the clear, before the end save | journal `[""]` | retaken, barriers only, tombstone |
| After the end save | `retired` | nothing to do |

The pending-`running` row is the stated residual: the operator-discard takeover refuses a
`running` pending record, and no resolver is added, so that source stays retained until a
later owner-approved mechanism. The table covers process crashes only. No storage or
power-loss durability is claimed: the tree removal's parent directory is not fsynced.

### Accepted historical-writer residual (owner decision 2026-10-24)

Pod-epoch evidence covers the immediately preceding pod, intervening pod use of the
volume, and concurrent participating worker processes under the epoch lock. It does not
prove that every process ever started by an older pod has died. A process from an older
pod may survive its own termination, for example after a runtime dead-shim cleanup
failure, and write into a settled tree after one or more later evidenced epochs. The
owner accepted this residual for verified-epoch reclaim in
[PRD #3430](../prds/3430-pod-epoch-lock-shadow.md) on 2026-10-24.

The epoch lock still closes races during the reclaim interval. This accepted historical
risk does not bypass a current source-use, custody, process, Docker, or epoch-lock
refusal. An observed or unknown current writer still keeps the source under the
applicable guard.

### Not shipped

Production activation (owner co-sign), hosted acceptance, and any resolver for the pending
`running` residual. #3329's genuine-idle reclaim roll, #1860 and #2746 are unchanged.

## Amendment 2026-11-08 — #3644 independent restore

Refs #3644. Builds on the #3404, #3645 and #4066 amendments above. It adds one
route for a retained predecessor whose authority slot a dead worker incarnation
still owns. It does not change the authority store, the fence, the certificate or
any refusal above. In particular, the guarded operator discard stays the only
takeover: the restore does not take the predecessor P over. It seeds a new
attempt S beside P and leaves P's slot, ledger, journal and clone bytes untouched.

### The problem

When a worker process dies and a new incarnation claims generation G+1 of the same
run, the predecessor's slot is still owned by the dead incarnation. The #3645
refusal then stops the run at retained recovery and, with no operator action, parks
it. The saved work is intact on the forge (a pin of generation G) while the clone
that produced it can be neither fenced nor read.

### Scope

- Eligible attempt-path predecessors on Compose, normally Docker-wired, or an unwired
  key already in the supported persisted attempt mode. A fresh unwired (no-DinD) key
  keeps canonical paths, so its predecessor is the canonical unsupported class and is
  parked (amendment 15). A hosted (Kubernetes) slot is not restored and is parked the
  same way; hosted delivery is deferred.
- Guarded `issue`, `mr_rework` and `self_improve` runs only, with the
  `recovery_completed_publication_v1` capability negotiated and the authority
  runtime present (the certified-completion prerequisites).
- Only a predecessor written by a build that recorded a per-process boundary record.
  A worker started by an older build has none, so its predecessor is never restored
  (Q10: a missing, invalid or unsupported record refuses; a missing record is parked,
  amendment 15).

### Evidence

On the G+1 claim the runner (`opaquePreDiscovery`, `runRestoreRoute`,
`restoreFromPin` in `agent/src/runner.ts`) classifies P read-only
(`classifyRestoreRelationships`, `evaluateRestoreRoute` in
`agent/src/restore-route.ts`) before anything is written. Eligibility needs all of:

- the boundary record of the dead incarnation (`establishProcessBoundary`,
  `readLiveIdentity`, `evaluateComposeRestore` in `agent/src/restore-boundary.ts`:
  rules R1-R6, R8 and R9). A procfs mounted `hidepid` or as a subset gives
  `procfs_hidden`;
- exactly one ordinary pin record of generation G, and `verifyRestorePinRefs`;
- the attribution census, and `checkpoint_tip` ancestry of the pin source.

Any miss is a refusal, not a retry with weaker evidence.

### The A, J, B predicate

The seed takes the locks in the existing order A (`inFlightAuthority`), then J (the
recovery journal lock, re-authenticating the pin by `captureId`), then B
(`git.seedIndependentAttempt`). B's `predecessorUnchanged` re-runs the checks, the
digests and P's root device and inode under the locks, so a predecessor that
changed between the read-only pass and the seed refuses. A is never taken beneath B.

### The new attempt

S is seeded at the pin with its own executor and HOME, `agent-home/<runId>.g<N>` and
`provision/<runId>.g<N>`, so nothing of P's HOME is reachable from the flight. The
governor's cache target is rebound through `drainThenBind`
(`agent/src/cache-target.ts`): a callback still holding the old target finishes
before the pair changes. S's attribution lives in
`uzi-restore.<branch>.journal`; P's `uzi-recovery.<branch>.clone` key is never
written. S completes through the ordinary certified path: S's ledger entry goes
`retired` and S's restore entry becomes the tombstone.

### P stays held until the owner discards it

P stays retained. Its generation-G hold fails closed: FINAL, settlement, ancestry
and report retirement all refuse for G (`restorePredecessorHolds`). The exit is the
owner's guarded discard, S first and then P, through the retained-source server;
that route removes the retained-home marker
`<dataDir>/retained-homes/<runId>.json`. The server's existing verified-merge
discard closes only server custody holds (and discards those holds' non-ready
captures, `api/internal/recovery/merged_predecessor.go`). It never deletes P's
worker-side bytes.

### Refusals

A refusal is nonterminal. The worker logs `independent restore refused; predecessor
retained`, puts one bounded line on the feed and stops with `RetainedRecoveryStop`.
It writes nothing to P's journal, ledger or slot. An owner Cancel already persisted is
observed at the pre-write stops. Three positively evidenced classes are parked for the
owner instead of stopping (amendment 15 below); every other refusal keeps this
nonterminal stop and its server-side accounting.

### Costs

- P's hold stays open and counts toward `custody_hold_limit` until the owner
  discards it.
- Every refusal other than the parked classes keeps the item-7 accounting, whose
  per-crash cost is conditional. On the running path the run is charged at most
  `RUN_MAX_REQUEUES - u` claims, then parks at `recovery_wait` /
  `worker_requeue_exhausted` when custody is uncertain (LiveDB-tested). The claimed path
  can consume uncharged generations, up to the run's own hold-admission bound, or park
  at the server-only `retained_continuation_unwitnessed`. A custody-blocked queued run on
  a live worker may stay queued even at the cap: there is no universal hold at the cap.
  Each accepted generation opens a custody hold counting toward `custody_hold_limit`.
- Unmet, deferred: the restore uses the single ordinary pin record of P's authenticated
  generation. Several records refuse `pin_ambiguous`, none `no_eligible_pin`; ordering
  among multiple records and a finalization-pin preference are not implemented.
- Edits made in P after the pin are not carried into S. How much work that loses is
  not measured.
- `finalize-G.json` is never retired.

### Costs measured

- Boundary record: about 410 to 420 bytes with a production UUID incarnation (414
  measured with a `randomUUID` incarnation), written with the real
  `establishProcessBoundary` into a scratch data directory against a synthetic procfs
  fixture and counted with `wc -c`. 378 bytes was measured only with the 5-character
  test incarnation; the size varies with the digit lengths of `nsDev`, `nsIno` and the
  tick. It is one file per worker process.
- Tests: the worker-uid namespace-teardown proof took about 51 s locally. At an earlier
  commit, the 7 files `restore-delayed-writer`, `runner-independent-restore-seed`,
  `runner-independent-restore-stops`, `runner-independent-restore-route`,
  `runner-independent-restore-review`, `retained-source-restore-discard` and
  `restore-boundary` took about 2 m 40 s for 215 tests locally. A later full run of
  `restore-*.test.ts` plus `runner-independent-restore-*.test.ts` was 446 tests in about
  235 s.
- Not measured: production growth (owner: the post-rollout operator) and the CI and
  end-to-end impact.

### Failure model

Narrowed to process and container crashes and injected faults. The boundary record is its
own file, published with a non-replacing link, synced and read back. The seed's ledger
append, the seeding and ready entry writes and the retirement tombstone are Git config
renames followed by a sync. The entry writes and the tombstone are also read back; the
seed's ledger append has no direct read-back (the following `seeding` write re-reads the
config and so checks it indirectly). Later live successor `writeRestoreJournal`
replacements have no following sync. The restore exit's `rewriteConfigAtomically` syncs
its temporary file but not the directory, and the exit then calls `syncRestoreWrite`. No storage or power-loss guarantee is claimed. What holds is
that a crash leaves a refusal, never a reuse of P.

### Rollback

Rolling back to any build before the restore-enabling release after a restore is
unsupported. rc.3 to rc.5 exist and lack the restore code too; the reader-compatibility
proof executed the rc.2 sources specifically.

- Amendment 9 of #3644: rc.2 may write a reservation and a `preservation_failed`
  blocker into P's journal (and `uzi-attemptmode.<key>.enabled`, observed), and deletes
  P's legacy HOME and provision directories once the run is terminal. It keeps S's
  ledger entry, restore entry and clone, and P's clone bytes, owed refs and pins.
  `agent/test/independent-restore-rc2-compat.proof.ts` runs the archived rc.2
  sources against a fixture written by this build and asserts that. Its tests titled
  "OWNER REVIEW PENDING" record what rc.2 was observed to do, not an acceptance of it.
- Amendment 14 of #3644: after rc.2 reclaims P for another run, rolling forward
  recognises the released predecessor, and the guarded discards of S then P reach done
  (attempt-path mode A; mode H, the holding root, whose copy is kept and still needs an
  owner).
- Residual: when rc.2's ledger compaction has dropped the evidence (S tombstoned before
  the rollback in mode A, or a second rollback), the roll-forward refuses fail-closed
  and P's bytes stay. The fence is tracked by #3981.

### Amendment 15: unsupported predecessors are parked for the owner

Decision record (AI-synced 2026-11-09). This qualifies the Refusals and Costs above and
the admission rules of the [ADR-1197 #3644 amendment](1197-transient-recovery-park.md#amendment-2026-11-09-3644-an-unsupported-predecessor-holds-for-its-owner).

- **Classes.** On the restore route (`evaluateRestoreRoute` in
  `agent/src/restore-route.ts`), three classes are positively evidenced. Canonical and
  hosted are decided before any pin check or read of P's boundary record; the
  missing-record class is not.
  - Canonical: P's journal is exactly `{runId, clonePath}` (no attemptId) at the
    canonical clone path, with the slot foreign-owned and active, no pending footprint
    and no publication, and complete, non-conflicting attribution. A journal that carries
    an attemptId at the canonical path still refuses `predecessor_path`.
  - Hosted: this worker's own boundary record is valid, matches live and shows a hosted
    slot, and P's slot has no publication. Hosted outranks canonical. A hosted record of
    P reached from a Compose worker still refuses at R4 `hosted_restore_not_delivered`
    without parking.
  - Missing record (`predecessor_record_missing`): decided inside `evaluateComposeRestore`
    by reading P's record, so only after this worker's own-record check, the single-pin
    checks and the census pass. A record-less predecessor with no pin or several pins
    refuses as `no_eligible_pin` or `pin_ambiguous` and is not parked (the item-7 stop).
- **Park.** `holdUnsupportedRestore` (`agent/src/runner.ts`) logs the refusal, emits one
  conditionally worded guidance line, confirms its delivery, then parks through the
  existing writer at `recovery_wait` / `retained_recovery_adoption_failed`. It requires the
  api capability `recovery_cause_retained_recovery_adoption_failed`, a positive claim
  generation and a first `running` report acknowledged as `running`; otherwise the
  nonterminal stop and item-7 accounting above apply. Feed: `Independent continuation was
  refused before any source effect: this release does not support this predecessor
  (<class>).` Log: `restore unsupported predecessor held`.
- **Third meaning of the cause.** Continuation was refused before any source effect
  because this release does not support the predecessor. It is not an attempted adoption:
  no `adoption_failed` blocker is persisted and no quiescence is proven.
- **No effect on P.** The park changes none of P's bytes (journal, slot, clone, HOME,
  provision) and reaps nothing. Resume claims again, holds again unchanged on this
  release, and adds a claim and an open custody hold, except that a run already at its own `custody_hold_limit` bound is requeued with no claim and no hold (#4162). The parked run holds P's hold
  and the current generation's. A permanent message failure (the batcher breaker) in this hold or
  anywhere from route selection until the seed hands off reports no `failed` and reaps nothing (#4644; see the
  [ADR-1197 #3644 amendment](1197-transient-recovery-park.md#amendment-2026-11-09-3644-an-unsupported-predecessor-holds-for-its-owner)).
- **Hosted.** An owner-held hosted run blocks its worker's ordinary image roll (the run is
  non-terminal) until the owner cancels or discards it.
- **Unchanged.** A stale claim, a credential switch, lost ownership and an owner Cancel
  propagate as before. Every other refusal (for example a path naming another attempt
  id, `predecessor_path`) keeps the nonterminal stop.
- **Reviewed fixes in this branch.** A restored run reads the default-branch tip from
  the bare without fetching, so an unpinned restored claim no longer falls into the
  repo-agent source hold when the bare has `origin/<default>`. A `--require-base`
  restore whose planned base resolves in the bare and differs from the pin holds for
  attestation instead of failing `base_diverged`; a planned commit missing from the bare
  still fails `base_diverged`.

### Limitations and follow-ups

#3998 (non-retired composite claims charge and park), #3999 (feature off with an
existing entry stops), #4000 and #3981. Hosted delivery is deferred.

### Not claimed

Evidence run: the agent unit tests and the rc.2 proof (28 tests) locally; the
worker-uid namespace-teardown proof locally; the LiveDB regression locally. The
end-to-end phase 45 and 52 helpers are tested hermetically only (`lib.test.sh`); the
live end-to-end run is pending exact-head CI. Hosted slots, power-loss durability and
rollback after a restore are not claimed.

## Amendment 2026-11-13: one fresh-root reproof after a concurrent launch (#3915)

The worker snapshots other live attempts' exact PID and start-time roots before its
process helper enumerates procfs. A peer may record a new supervisor root between
those steps. The helper then reports that non-dumpable process as
`unreadable_unattributed`, even though a later root snapshot can identify it.

When the first process proof is non-quiescent solely for
`unreadable_unattributed` entries, had no authority to kill unattributed
processes and killed nothing, the worker may take one
fresh root snapshot. It starts one new, complete process proof only if a newly
recorded root matches both PID and start tick of an unattributed process or
observed ancestor in the first scan's trace, and the applicable deadline still
has time. Group/session candidates without a captured start tick cannot trigger
the retry. Both process scans share the first proof's helper or in-process time
allowance and any shorter caller, report or capture deadline; the second gets
only what remains. Private-temp cleanup retains its existing bounded join.
The second proof supplies the verdict;
the first proof's diagnostic trace never grants quiescence. A mixed blocker,
absent root, reused PID with another start time, or expired budget remains
unverified. This adds no kill authority and does not relax the #1854 rule.
On a single-uid in-process scan, the one fresh-root proof uses the next full
rescan inside the original reap deadline; it does not reserve or renew time.
Raw and scoped helper paths take their one second proof after the first verdict,
within that first proof's remaining allowance.

The worker logs the reproof outcome on a refusal and records guarded-command
supervisor spawn and confirmed disposal by run ID, PID and start
time. These records are diagnostic only. The observed occurrence supports the
snapshot-race explanation but does not establish which claim spawned its
supervisor.

## Amendment 2026-11-19: group-writable managed bare under runner-group trust (#4486)

Under the uid split, the worker runs with umask `002`. On a setgid data volume, its managed bare
repositories are therefore `2775` worker:worker. The automatic content proof's `topology()` refused
every group-writable managed bare (`unowned alternate store`). As a result, neither pod-epoch attempt
reclaim nor the hibernation census could prove these clones. This amendment admits group write only
under the trust contract below. Every other refusal is unchanged.

### P1: process-level runner-group trust

`agent/src/runner-group-trust.ts` probes once per worker process at startup, outside any epoch
scope and before the GitCache is built. It spawns `/bin/cat /proc/self/status` through
`runnerCommand` and through `commandRootCommand`. Trust holds only when all of these are true:

- **Worker identity:** the worker is uid and gid 10001, and that gid is not 10002, 10003 or 10004.
- **Child identity:** both children exit 0. All four `Uid:` fields equal 10002 or 10003, and all
  four `Gid:` fields equal that identity's primary gid.
- **Group exclusion:** gid 10001 is absent from the `Gid:` and `Groups:` lines.
- **Capabilities:** `CapEff`, `CapPrm`, `CapInh` and `CapAmb` are 0, `CapBnd` is 0 or 0xc0, and
  `NoNewPrivs` is 1.

Any other outcome leaves the allowance off for the process. That includes single-uid, a spawn error,
a timeout and unparsable output. The probe never throws, and it adds no startup-fatal path. It
measures the actual effect of `setpriv --init-groups` on the pod `fsGroup`.

### P2: every untrusted spawn goes through the launcher (static audit)

P2 is a static invariant pinned by the runner-uid wrapper tests, not runtime evidence. The audit
below is exhaustive for in-tree, non-test TypeScript and `.mjs` under `agent/src` at `6ac884bd7`. It
was assembled from four sources:

- `git grep -n child_process` over `agent/src`.
- A spawn-family call pattern (`spawn`, `spawnSync`, `execFile`, `execFileSync`, `execSync`, `fork`,
  `nodeSpawn`, `execFileAsync`, `.spawn(`, `promisify(`).
- A sweep for the wrapper callers.
- A trace of the git.ts helpers (`execScoped`, `runGitAsRunner`, `spawnGit`,
  `spawnJoinedEpochChild`).

Class (a) is a worker-trusted launch of a trusted binary. Class (b) is an untrusted surface.

| Site | Launches | Class | Wrapper |
|---|---|---|---|
| `runner-uid.ts` `runnerSpawn` | any runner command; callers `sdk-spawn.ts` `spawnDetached` (the SDK CLI for every executor) and `env-probe.ts` `spawnRunnerProbe` | b | `runnerCommand` |
| `env-probe.ts` `spawnRunnerProbe` | run-start environment probe as the runner | b | `runnerSpawn` (`runnerCommand`) |
| `runner-uid.ts` kill helpers | `setpriv … kill` | a | `setprivArgsForUid` |
| `provision.ts` `defaultRun` | devbox/nix, provision hooks | b | `runnerCommand` |
| `provision.ts` `defaultPathProbe` | fixed worker-authored PATH probe script | a | identity chosen by the caller |
| `js-deps.ts` `execInstall` | npm/pnpm/yarn install | b | `runnerCommand`, checked by `canonicalInstall` |
| `self-improve.ts` check runner | agent-authored check command | b | `runnerCommand` |
| `executor.ts` `readWorktreeHeadSha`, `StubExecutor.git` | git in the runner clone | b | `runnerCommand` |
| `tick-spawner.ts` boundary spawn | boundary argv | b for identity `command`, a for `worker_pat` | `runnerCommand` |
| `run-quiescence.ts` helper spawns | quiescence helpers | b | the caller's `wrap`, `runnerCommand` by default |
| `rmtree.ts`, `run-procs.ts` helpers | worker-authored scripts run as the agent uids | a | `runnerCommand` / `commandRootCommand` |
| `codex/launcher.ts` | supervisor and the Codex provider, setup, command and effect roots | b | `runnerCommand` / `commandRootCommand` / `workerBoundaryCommand` |
| `codex/codex-capability.ts`, `authority-lock.ts`, `dind-*prune.ts`, `hibernation-cache-prune.ts`, `codex/launcher.ts` `id -u` | fixed trusted binaries | a | none |
| `git.ts` `runGitAsRunner` / `runGitAsRunnerBytes` / `spawnGitAsRunnerWithStdin` | runner git; cwd is always a clone or worktree | b | `runnerCommand` |
| `git.ts` `execScoped` / `execMeteredNative` / `spawnJoinedEpochChild` | argv supplied by the caller | set by the caller | the caller wraps; the epoch path is also checked by `preflightEpochNative` |
| `git.ts` `spawnGit` and the worker `execScoped` callers | worker git on a bare or worker path; gitleaks | a | none |
| eval and replay CLIs (`pr-description-eval*`, `code-cross-check-replay*`) | npm-script tooling, not on the worker run path | — | none |
| `runner-group-trust.ts` P1 probe | `/bin/cat` of its own status file, once at startup | a (worker-authored fixed binary, run as the agent uids) | `runnerCommand` / `commandRootCommand` |

The audit table was taken at `6ac884bd7`, plus the last row, which this amendment adds. The audit found no class (b) site that bypasses a wrapper on the split path. One residual is
accepted for a static P2. `execScoped`, `execMeteredNative` and `spawnJoinedEpochChild` take an
arbitrary command and rely on the caller to wrap it. Outside the epoch preflight, no guard would
catch a future unwrapped untrusted launch.

Creation invariant (runner access to the bare):

- **Runner access to the bare is read-only.** Only two runner launches reference a managed bare:
  the git.ts seed and attempt `clone --shared --no-checkout -- <bare> <clone>`. Both read the bare
  and write only the clone, whose `objects/info/alternates` names the bare.
- **Other runner git stays in the clone.** Every other runner git runs with the clone or worktree as
  its cwd.
- **The bare is worker-built.** Bare creation, config and fetch all run as the worker uid
  (`clone --bare`, `config`, `fetch`).

### P3: no untrusted container mounts `/data/repos`

ADR-3153 pins this with `TestDindContainersMountOnlyTheRunnerSubPathOfTheDataVolume`. The rootful
DinD daemon's reach remains the accepted #3831 residual.

### The `topology()` allowance: S1 to S4

The allowance applies per managed store in the alternate graph. Only the issued probe result counts:
the consumer accepts a value only if the module issued it (a `WeakSet`).

- **S1, store ownership and mode.** A wrong uid or a world-writable store is refused, unchanged. A
  store that is not group-writable is admitted whatever its gid, unchanged. A group-writable store
  needs issued trusted trust, `process.getgid()` equal to the trust gid (re-checked at use), and a
  store gid equal to the trust gid. Otherwise the refusal is `unowned alternate store`.
- **S3, ancestors.** Runs in both passes and uses `lstat` only. Every ancestor from the repos root up
  to and including the data dir must be a directory, owned by the worker uid or 0, and not
  world-writable (sticky is no mitigation). It may be group-writable only with the trusted gid.
- **S4, `core.sharedRepository`.** Runs in both passes. Under the allowance it is refused: a byte scan
  in the topology-only pass, a key check in the full pass.
- **S2, bare tree, filesystem and ACLs.** Runs in full passes only, after the topology walk and before
  content:
  - a bounded walk of the whole bare tree, charged against the existing limits (an overflow is
    unknown), where every path passes the S1 predicate;
  - `statfs` of the bare and its ancestors must report ext4, xfs, btrfs, tmpfs or overlay;
  - an ACL observation by `/usr/bin/getfacl --absolute-names --physical --skip-base --numeric --
    <paths>`, in chunks of 512 paths with the ancestors in every chunk. It runs as the worker with
    `PATH=/usr/bin:/bin` and `LC_ALL=C`, through a new audited epoch-native launch shape. Any output,
    error, timeout or missing binary is unknown.

Every full snapshot re-runs all of this, including the final store re-check. A proof takes 3 full
snapshots, and any metadata change between snapshots is refused.

### Fail-closed mapping

Every refusal is the existing unknown (`AutomaticCompletenessUnknown`). It flows through the unchanged
settlement-uncertain and fatal policy for the discard, and to `completeness_unknown` in the
hibernation census. Nothing becomes a keep or an admission.

### Image and rollout

The base and jvm images install Alpine `acl` (`getfacl`, `setfacl`; `getfacl 2.3.2`), with a
fail-closed build assert. `scripts/agent-runtime-key.sh` hashes the runtime stage, so the worker
runtime key changes, the runtime image rebuilds, and the release worker-tag autobump rolls the fleet.
A worker on an older image has no `getfacl`, so group-writable bares stay refused (unknown), as today.

A pod-epoch-real case proves, in both images, admission under the real probe and the real `getfacl`.
It also proves that runner (10002) and runner-cmd (10003) get `EACCES` in `<bare>/objects` and `EPERM`
on `setfacl`, that an access ACL on the store, an inherited default ACL and a non-inherited ACL on the
repos root each refuse, and that a `chgrp` to 10002, 10003 or 10004 at `2775` refuses.

### Feasibility

Measured in the base image with the real `getfacl`, on a full-history bare of this repository: 65,055
packed objects in a pack of 173,397 KiB (about 170 MiB), plus 3,000 loose objects, 2775 gid 10001,
real probe trusted.

- **Paths and calls:** 3,293 walked paths per snapshot, in 7 `getfacl` calls (21 per proof).
- **`getfacl` time:** 114 to 142 ms per snapshot. The slowest single call took 22 ms, against the
  60 s per-call timeout.
- **Whole proof:** about 53.2 s, against 51.1 s for a 0755 bare (n=3 each). Of the ~2.1 s
  difference, `getfacl` accounts for ~0.4 s. The rest is attributed to the S2 walk, which this run
  did not time; a host run of the walk measured about 0.5 s per snapshot.
- **Limit usage per snapshot (same 3,000 loose objects):**
  - The snapshot-wide directory-entry counter (host run) reached about 556 of
    `maxDirectoryEntries` (16,384), about 3.4%. S2 lists the bare's whole tree, including the
    objects root a second time and the refs, hooks and logs.
  - The loose-leaf counter (host run) reached 6,000 of `maxMetadataRecords` (131,072), about 4.6%,
    because loose objects are charged twice.
  - The physical-object occurrence count, derived from `count-objects` rather than logged, predates
    this change. It is the tightest of these record and entry counters: about 68,000 of the same
    131,072 cap, about 52%.
  - The per-snapshot content byte budget (`maxObjectStoreBytes`, 4 GiB) is closer still. S2 charges
    it only for path and name bytes (under 1 MB here), not for object content. A derived lower bound for this bare is about 77% (the summed logical size of
    the objects reachable from HEAD); it was not measured.

Cost scales with paths. This is one measured point, not a worst case.

### Residuals

- A trusted operator's ACL or `chmod` change on the store or its ancestors after the proof is not
  excluded.
- The data dir's parent is not checked (S3 stops at the data dir).
- The rootful DinD daemon's reach stays the accepted #3831 residual.
- A failed probe turns the allowance off for the process lifetime.
- P2 rests on the static audit and the runner-uid wrapper tests, not on runtime evidence.
- `statfs` covers only the bare top and its ancestors, not a mount nested inside the bare. Creating
  one needs a mount privilege the runner lacks.
- For group-writable stores, loose objects are charged twice against the limits. This halves their
  effective budget and fails closed.
- Inherited gap, unchanged by this change by design ("keep today's admitted shapes"): the inner
  directories of a non-group-writable bare are still not mode-checked, as before. It is filed
  separately as an incidental finding.

## Amendment 2026-11-25, #4628: `fresh_pending` and `fresh_unbound` ledger states

Decision record (AI-synced 2026-11-25). A fresh resume seeds a new attempt on a different worker from server-held evidence ([ADR-4628](4628-fresh-resume-durable-evidence.md)). Two attempt-ledger states are added for that seed, and `agent/src/ledger-reader-table.ts` (the table of every ledger consumer and how it reads each state) is extended with them:

- **`fresh_pending`** is written before the seed (step L1, after the fresh journal `uzi-freshresume.<branch>.journal` is written at L0). A consumer that reads the ledger treats it as an attempt that may hold a seed in progress, so an ordinary discard adds the `ledger_fresh` blocker unless the transfer is named in `freshTransferNegative` (the guarded fresh discard).
- **`fresh_unbound`** is a seed that never reached its receipt commit. It is already proven negative, adds no blocker, and is the one fresh state an ordinary discard may retire.

A `ready` fresh journal is decided locally and sets the ledger aside; a `seeding` journal reads the attempt's entry. An agent build that predates these states reads either value as unknown evidence for the **whole bare**, and fails closed (an accepted limit recorded in ADR-4628).
