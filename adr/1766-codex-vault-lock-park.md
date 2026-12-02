# ADR-1766: a locked owner vault is a typed 409, not a failure, and the worker parks credential-free rather than crossing the boundary anyway

**Status**: Accepted (issue #1766): the server typed 409 + recheck, the `vault_locked` recovery
cause, migration and protocol feature, the worker's credential-free park (settle Codex processes,
verified capture, custody kept, report `recovery_wait`/`vault_locked`) and the web/CLI/TUI surfaces.
Issue #1770 extends this decision with durable recovery evidence and bounded
same-operation reconciliation; the former lost-reply waiver is closed for upgraded workers.
The combined acceptance proof remains required before merge (see below).
**Date**: 2026-09-26
**Deciders**: architect (design), coder (implementation), reviewer.
**Related**: issue #1766; ADR-1590 (`adr/1590-codex-binding-same-identity-readmission.md`, the
sibling Codex-hold decision this one follows in shape: hold in `recovery_wait` rather than fail,
one typed cause, no ad-hoc new run status); issue #1770 (closing the former lost-reply waiver,
below); PRD #1147 (`evalCodexReleasePredicate`, the single release-authority gate this decision's
recheck relies on unchanged, adding `vault_locked` as a new outcome of the refresh/release routes
that call it, not of the predicate itself).

## Decision (summary)

A Codex subscription or api_key credential refresh or release (`/worker/runs/{id}/codex/refresh`,
`/worker/runs/{id}/codex/release`) that reaches a locked owner vault normally answers **409
`{"reason":"vault_locked"}`** — a typed, secret-free refusal (pending persistence for an upgraded
worker instead answers contended, as described below) — but only after the request was
**authorized** and authority still held on a **recheck**. This is not a bypass of the
release predicate; `vault_locked` is a new outcome of the refresh/release routes' own later
open/seal calls or a same-operation retry's coherent durable recovery evidence. The authority
checks still precede the vault outcome and are revalidated before the reply; the narrowly tolerated
quarantine refusal grants evidence-check coordinates, not credential release authority (D1).

**Slice A contract, Refs #2852 (AI-synced 2026-10-18):** the held-capture and
epoch-recreation amendments below define slice A's behavior at this revision.
Earlier accepted protocol decisions retain their scope.

Rather than fail the run, the worker **parks** it: it confirms the run is still `running`,
settles Codex execution without touching the credential, and holds credential-free
capture through verified GitCache capture, attempted authorized publication and full
supervised-child settlement. It reports `recovery_wait` with cause `vault_locked`,
keeps the exact source and custody, and does not open the merge request while the vault
stays locked. The park is promoted back to `queued` by a best-effort promotion on the owner's explicit successful vault unlock (issue #1792), with
the ordinary recovery timer as a backstop. A queued run whose vault is still locked idles at claim
and shows "your vault is locked, so this run can't start" until an unlocked claim succeeds.
It is then re-claimed and resumes — the resume costs at least one model turn, then finalize may
open the merge request after the existing completion checks.

A vault lock while sealing the completed provider exchange retains the new login in a protected
recovery slot and quarantines the account. Issue #1770 closes the former lost-response waiver:
the worker reconciles the same operation at most once immediately, then holds its work and custody
if the outcome is still unknown. A retry with coherent, explicitly recorded vault-lock evidence
can receive `vault_locked` even after unlock, before the recovery sweep promotes the login.
That cause describes why sealing failed; it is not a statement of current vault state and grants
no working credential, ready result, boundary permit or merge-request authority.

## Account-unavailable boundary amendment (issue #1595, 2026-10-10)

[PRD #1595](../prds/done/1595-codex-boundary-account-park.md) extends this typed-409,
credential-free park mechanism to a running Codex **subscription** run's durability-boundary
reconcile. M1/M2 are implemented and reviewed on the issue branch; maintainer-hosted
acceptance is pending. The hold classifier and same-identity re-admission remain owned by
[ADR-1590](1590-codex-binding-same-identity-readmission.md).

The API computes an advisory hold hint from its own account and alias state after checking
worker ownership, capability epoch/hash and the unreleased claim. It uses the unchanged
claim-time classifier: quarantine at the frozen identity and credential revision, or a
same-alias re-login in flight. Eligible kinds are `issue`, `ci_fix`, `self_improve`,
`prompt`, `task` and `mr_rework`, without an egress profile. An eligible refusal to a
worker advertising `codex_account_park_v1` answers HTTP 409 with
`{"error":"codex credential is not available","reason":"codex_account_unavailable"}`.
Message text, a generic refusal or the worker's account interpretation grants no authority.

The worker interprets this boundary reply as `account_unavailable` and uses D3's
credential-free ordering: confirm running ownership, settle execution, then hold the
capture callback through WIP commit, fetch-back into the bare tracking ref, verification,
attempted authorized publication and supervised-child settlement before reporting the park.
Publication is best-effort, not a promise of an available server archive. Until capture
and acknowledgement are verified, local work and session are retained and retried with
capped backoff. After the park ACK, the exact clone and existing journal stay retained
even when covered; the tracking ref and session remain recovery sources. The custody hold is
not settled by this path, and `worker_id` remains the source worker. Resume prefers that
worker under the existing affinity rules, rather than guaranteeing it in every case.

The worker sends `recovery_cause: "codex_account_unavailable"` only when the API
advertises `recovery_cause_codex_account_unavailable`; otherwise it reports an untyped
`recovery_wait`. Admission requires `codex_account_park_v1` and `claim_generation`;
missing capability or generation returns 400 before state mutation. The API re-decides
in a transaction: lock the run, check generation/unreleased claim and running status,
honour a stamped stop, then classify under alias and account `FOR SHARE NOWAIT` locks.
A hold writes the typed park and revokes the capability in the same SQL statement
(`codex_cap_hash=NULL`, epoch incremented). Thus this cause is **never written on the
worker's word**, and the typed hold has no live credential capability. A changed verdict
writes the existing untyped park with an explicit NULL cause through the transaction's
queries. Exhausted NOWAIT retries use a fresh transaction for that untyped fallback.
Custody remains held in either case.

The typed hold has no expiry or recovery timer. ADR-1590's account-driven promoter and
verified same-alias, same-identity re-admission resume it; definite binding changes still
fail `credential_unavailable` with custody retained. Old workers receive the original
untyped error bodies; an old API supplies neither the reason nor the feature. If API
rollback leaves a stale advertised feature and rejects the typed report with 400, the
worker retains source/session and retries rather than releasing custody.

The mid-turn app-server bridge and startup-release latch remain `vault_locked`-only.
Excluded kinds, egress-profile runs, non-credential boundary faults, transient or ambiguous
refresh faults, and a restored account with an unrecoverable old operation keep their
handling. This amendment does not establish that the unconfirmed original boundary
failure would have been saved. The PRD records diagnostics, regression evidence and
the pending hosted acceptance.

## Context

Before this issue, a Codex credential call that hit a locked vault had no typed signal, and the two
call sites did not even fail the same way. The pre-exchange open (the ordinary refresh/release
path, before any provider call) surfaced a plain `secretopen.ErrVaultLocked`, and the route answered
it as a generic 500 (`codexErrInternal`, `"codex operation failed"`,
`api/internal/handler/worker_codex.go`), indistinguishable from any other internal error. The
post-exchange seal — a vault lock hit while resealing credential material a completed exchange had
just landed — instead quarantined the account and surfaced `ErrCodexRefreshQuarantined`, which the
route already answered as a typed 409 `"codex refresh is unavailable"`. Either way, the worker's
boundary reconcile treated any error outcome the same way — it blocks and does not proceed — so
either failure ran the same path as a genuine defect: the run failed terminally, throwing away
completed work and the custody hold,
for a cause that is the owner's current state, not a defect in the run's binding, and that clears
on its own (the owner unlocks it) without the run's credential binding changing at all — the same
reason a quarantined Codex account was wrong before ADR-1590. No caller ever proceeded through the
boundary on an unresolved vault lock; that is the alternative D2 considers and rejects below, not
what happened before this issue.

`evalCodexReleasePredicate` (`api/internal/workersvc/codexauthz.go`) remains the source of
release authority, as in ADR-1590. The original #1766 change left this predicate unchanged.
Issue #1770 keeps its release checks and adds a private refresh authorization path that retains
coordinates on a quarantine-only refusal. Those coordinates permit a credential-free evidence
check; ordinary release still refuses quarantined accounts.

## D1: authorization precedes the vault outcome, and quarantine is the LAST predicate check

The authorization wrapper checks worker ownership, scope, capability epoch and hash, and an
active claim with `claim_released_at IS NULL`. `evalCodexReleasePredicate` then checks kind/mode
consistency, actively-claimed status, per-alias material revision and, for a subscription, the
frozen identity tuple and account credential revision, with `coord_state != 'quarantined'` last.
The initial open/seal path follows successful authorization. A first vault-lock response still
requires the full post-operation recheck and an explicitly unreleased claim.

**Keep the quarantine check LAST.** A quarantine-only refusal is tolerable for evidence checking
because reaching that sentinel proves the earlier predicate checks held. It does not authorize
opening the vault, calling the provider or releasing a credential. Moving that check earlier
requires re-deriving the recheck's correctness.

For a same-operation retry, `CoordinatedCodexRefresh` routes that private quarantine-only result to
`codexRecoveryDeferral` (`api/internal/workersvc/codexrefresh.go`). It checks account and intent
evidence in one snapshot, reauthorizes ownership, the unreleased active claim, capability and
binding checks, verifies the resolved account still matches, then checks the evidence again.
Only coherent evidence for this owner, account, operation and observed generation returns
`vault_locked`: the account is quarantined, not marked for reauthentication, and has a protected
slot, key discriminator and matching recovery/current generation; the associated intent is
`rotating` or `reconciled` with the same operation and starting generation.

The account's `recovery_cause = 'vault_locked'` must have been explicitly supplied by the actual
post-exchange seal-lock branch and written atomically with the slot metadata and quarantine
(`SetCodexRecoverySlot`, `api/internal/store/queries/codex_binding.sql`). Neither slot existence,
operation state nor the current vault state infers or backfills that cause. Background persistence
uses the same immutable operation/generation parameters and cause. Non-vault quarantines retain
their existing refusal, without a vault-state oracle. The evidence path opens no vault or login,
calls no provider and releases no credential; it is eligible both while locked and after unlock
before promotion. A lost authority or evidence recheck returns its own refusal, never a deferral.

## D2: park credential-free, not fail — and never cross the boundary anyway

**Decision**: on the typed 409, the worker treats it as a **deferral**, not a failure. The Codex
executor's boundary reconcile (`buildRunLaneReconcile`, `agent/src/codex/codex-executor.ts`) turns
the 409 into a `{kind: "blocked", deferral: "vault_locked"}` outcome rather than a generic blocked
result — the parsed reason crosses back into the generic safety code, never the error's own text,
so no request path, body or token can leak through it. `startProviderEpoch` throws
`CodexCredentialDeferredError` (a fixed, secret-free message) for the initial-epoch case, tearing
down the half-built epoch first; it propagates out of `run()` so the runner can park the run for
recovery instead of failing it outright.

**Rejected alternative: treat `vault_locked` as "authorized, proceed through the boundary anyway."**
This was considered and rejected. Authorization answering "yes, this run may act on its credential"
is a different question from "is a credential currently obtainable," and folding the second into the
first would redefine the reconcile contract: every other caller of the boundary reconcile assumes a
`{kind: "ready"}` outcome means a credential was actually minted and registered. Proceeding on a
vault-locked authorization would mean completing a turn, or worse, opening a merge request, without
a route to durably reseal any new material the exchange produced — exactly the risk this decision
exists to avoid. The deferral outcome keeps the contract: `blocked` always means no working
credential is in hand, whatever additionally caused the block.

## D3: settle before capture, and no completion authority while locked

**Slice B amendment, Refs #2852 (AI-synced 2026-10-23):** wall, completion-hold
and ordinary Codex recovery now hold process proof across the whole capture region.
Before accepted local verification, a poisoned/refused/expired healthy phase can
use A only after owned primary work joins and A establishes `observed_empty`.
The same episode allows 180 s total, at most 120 s healthy, reserving fallback time;
no retry or deferral renews it. Independent A credential-deferral episodes retain
their existing bounds. Fallback performs no second refresh/release, credential
overlay or PAT-bearing launch; wall/hold stay local-only and recovery keeps its
existing join-token publication. Optional publication failure preserves verified
local work without recapture. Cancellation, fencing and revoked shutdown authority
never allow fallback; the typed #3109 graceful-shutdown path is unchanged.
[ADR-1783](1783-run-quiescence-and-attempt-clone-paths.md#invariants-future-code-must-respect)
records the held-finalize continuation and subsequent C's remaining writer limits.

**Subsequent C amendment, Refs #2852 (AI-synced 2026-10-24):** release-capable
Codex settlement within A/B defers coverage until exact executor/facade disposal;
it does not reacquire a normal or free safety queue. Disposal synchronously closes
admission irrevocably through `tablesCleared` and joins one stored attempt.
Open/closing entry, pending launches/callbacks, unmatched poison, late admission
or unclean cleanup is incomplete. Exact revocable disposal evidence gates inert
hardened source reads and retirement. Skipped/incomplete/swapped proof retains
clone, journal, inventory and paired skills with a distinct disposal diagnostic.
Current-process completion sources bind the executor/facade in memory before
durable bind; knownCodex without exact disposed proof retains before inventory
and cannot use legacy fallback. KnownClaude is unchanged. Owner decision
2026-10-24 narrowed R1857-02(e): persisted/unknown-provenance sources kept the
pre-C behavior for both harnesses. **Superseded by #3404 (2026-10-27):** after a
restart such a source is released only when durable published authority proves it
(`forgetCompletedGeneration` / `verifyDurableRetirement` in `agent/src/recovery.ts`);
legacy and unproven sources are retained until guarded operator discard (see
[ADR-1783's #3404 amendment](1783-run-quiescence-and-attempt-clone-paths.md#amendment-2026-10-27--3404-durable-completion-source-authority-executor-lifetime-seal-and-restart-retirement)).
C proves no Docker accepted-invisible-create (#1860) or unregistered/sibling
writer exclusion and leaves Claude terminal residuals, #1858 no reclaim and
#2746 SETTLE/CLEANUP separation intact.

The worker's park sequence, in order: confirm the run is still `running` (a stale or already-parked
run does not re-park); stop Codex execution without any credential operation, then
hold safety serialization, the epoch fence and closed admission through source reads,
WIP commit, fetch-back, verification, authorized credential-free publication and full
supervised-child settlement for this credential-free park scope. This does not
extend authority to other shutdown-labelled sinks (#3109); the typed #3101
shutdown authority and execution-cancellation separation below are unchanged.
The intentionally poisoned, successfully settled registry
admits this narrow capture lane, with no provider turn, normal callback, admission
reopen, credential reconciliation, refresh or release, PAT, credential-bearing environment
or overlay. Auth close joins raw refresh and direct-handler work, with synchronous
epoch checks before token delivery and before/after release. Executor-owned summary
and setup cleanup must join; an independent registry cleanup fault refuses capture,
healthy credential reconciliation and recreation, separately from primary errors.
The original absolute authority deadline expires without detaching owned cleanup or
renewing authority. An incomplete proof grants no capture authority. Then report `recovery_wait` with cause
`vault_locked` when the api advertises the `recovery_cause_vault_locked` protocol feature, else an
untyped `recovery_wait`; keep the custody hold. The run does not open its merge request while parked this
way — finalize, and the completion authority that would open the MR, run only after a successful
resume past the lock.

Retiring a verified ordinary or intentionally capture-drained epoch preserves the
public Codex safety marker, so a normal runner boundary cannot fall into the legacy
branch. A poisoned or disposed normal facade refuses before credential reconciliation.
If a healthy checkpoint epoch fully tears down and the next provider's initial
credential release exhausts, a later owned free capture can select a fresh production
capture-only facade for that exact retired facade. Ordinary evidence is created
only by `ProviderEpoch.dispose` replacing an abandoned epoch, with observed
quiescence and matching-epoch reaping, successful disposal, harness close and
fileop cleanup for that exact public facade, with the registry still disposed and
unpoisoned.
The exact registry's pre-reap epoch, root count and existing launch/callback
cursors, with initially zero pending launches and callbacks, must remain unchanged
through aggregate reaping, registry/harness/fileop cleanup and later eligibility
checks; a newly admitted root or pending reservation invalidates the clean result
and retains the old registry as unverified, even if disposal clears its tables.
Terminal run cleanup and partial-build cleanup do not create this
ordinary fact from cleared tracking tables. Intentional capture instead requires
the exact completed scope/epoch/registry proof to revalidate clean teardown and an
unchanged poison revision. Selection follows the
owned joins and outstanding-registry drain checks; arbitrary disposed registries,
cleared tables, failed cleanup, new poison or roots, and foreign facades do not
qualify. The new acquisition still intentionally poisons its fresh registry through
`settleForCapture`, with its own settlement under the original deadline and no
model/provider, reconciliation, credential-release or PAT authority. This ordinary
teardown evidence does not broaden cache eligibility or retention. Human decision
C1 still permits `HeldRunCommandCache.drained` to
read the exact existing completed-capture proof for cache settlement, requiring `disposed`
state and `acceptsCompletedCapture`; later poison, changed root/launch/callback
facts, unclean cache tracking or open roots retain the cache. This narrow reader
grants no general clean status, admission, credential-release or capture authority.
Refs #2852 (AI-synced 2026-10-18).
Pre-start retained-source capture can bind that existing capture-only facade with
optional worker-internal marker/key/path metadata. Its acquisition-local binding
and refusal rules are specified in [ADR-1106](1106-codex-harness.md#process-root-ownership);
this enables an eligible predecessor proof without a provider start, credential
reconciliation or changes to the normal run binding. Missing metadata retains
pre-start scoped-reaper refusal. Refs #2852 (AI-synced 2026-10-18).
That acquisition still needs its own settlement and deadline. New poison or unknown
cleanup retains the outstanding registry and refuses capture; this is not a blanket
command-cache retention rule. Cache settlement uses the exact C1 checks above.
(AI-synced 2026-10-18)

This mirrors the credential-free discipline the reconcile closure already keeps (D2): once the
vault is known to be locked, nothing on the park path may assume it can still reach the credential,
even to clean up. The #3101 actual graceful-shutdown exception below applies to a separate
credentialed durability sink; it does not change this credential-free settle.

Issue #1770 also routes the internal `refresh_unknown` deferral through this credential-free
hold. It reports untyped `recovery_wait` with neutral notices: no vault classification, token,
operation metadata or raw response errors reach the feed. The typed vault park's existing
`recovery_cause_vault_locked` feature check is separate from the first-response compatibility flag
described below.

The blocked-proof retention exception covers `vault_locked`, `refresh_unknown` and
`account_unavailable` (the #1595 amendment above).
Settlement must be observed empty before the callback, and capture must complete with
its supervised children settled; quiescence, WIP commit, fetch-back, tracking-ref
verification, canonical and foreign-residue checks, and completion proofs remain required.
A blocked proof retains the clone, session and custody with capped waits and no terminal
blocked-capture cap for these three deferrals; it does not permit a park or completion without the
proof. Noncredential recovery keeps its existing terminal blocked-proof cap. Cancellation,
shutdown and claim loss take precedence and retain their existing exit and stale-claim cleanup
semantics (`handleRecoveryExhausted`, `agent/src/runner.ts`), subject to the narrow actual
graceful-shutdown durability exception below.

Owner pause uses this held credential-free capture discipline. Save the credential-free
session before capture can drain the provider epoch. With proven cleanup, continuing
after a failed or withdrawn pause or human/automatic changed-milestone gate revision
recreates a possibly drained provider through the existing saved-session epoch path.
Unproven cleanup still throws `EpochCleanupUnprovenError`. Only the exact matching
refused/unacknowledged owner-pause safety facade receives accepted B1's
`RetainedRecoveryStop`, retaining clone/session/journal/custody without a failed terminal
report or new in-run epoch. This is not a blanket gate-revision error conversion.
Subsequent execution remains conditional on existing budget/hold recovery policy;
retained-source recovery starts a fresh attempt path and model session. See ADR-1783's
B1 boundary below (AI-synced 2026-10-22).
Newer cancellation, pause and vault-lock state are checked before credentials or model
execution; a vault lock on recreation takes
this ADR's credential-deferral park. An accepted owner-pause continuation uses
fresh held capture authority for source
HEAD/pin and guarded inventory; refused proof leaves the exact parked source,
session, existing journal and custody intact without another capture or pause attempt.
The approval path still skips persistence from the old, drained HOME. This does not make an open `awaiting_approval` gate parkable or
change fresh-path retained recovery. See [ADR-1783](1783-run-quiescence-and-attempt-clone-paths.md#invariants-future-code-must-respect)
for A's scope, B's whole-region capture and subsequent C's registered-process
terminal strengthening and residual boundaries (AI-synced 2026-10-24).

### Amendment #3101: actual graceful-shutdown durability

The actual `execute()` graceful-shutdown durability sink carries a typed shutdown cause;
it may reconcile despite the execution lifecycle's shutdown abort. Execution remains aborted.
This admits one logical bounded release/refresh (including #1770's same-operation retry),
using only the original absolute shutdown grace's remaining time for admission, reconciliation,
proof, capture, publication and unwind. It starts no control-observation loop or polling during
grace. Other reconciliation sinks labelled `shutdown` keep their lifecycle checks; the label alone
grants no exception. Disposal semantics are unchanged.

Already-delivered terminal stops, a claim fence or a credential switch block admission. An
owner `stop` that requests normal finish does not abort execution or revoke shutdown capture. Effective
revocation, ownership, unreleased claim, generation, credential authorization and deadlines
remain enforced. Only a late **remote** owner cancellation after successful reconciliation may
still allow bounded broker publication for the still-bound same claim generation through
[PRD #1810's terminal route](../prds/done/1810-retain-failed-run-checkpoint-ref.md), consistent with
#3030. Terminal cancellation still refuses credential release/refresh on the server; a pending
queued cancellation is not itself that terminal credential refusal. No local stop, effective
revocation, claim loss, switch or expired deadline gains a publication waiver.

This is a credentialed path, with no credential-free fallback or revival of a poisoned registry.
D3's credential-free settle after a typed deferral remains unchanged and attempts no refresh or
release. Quiescence and completion proofs, secret/remediation and workflow guards, and
missing-source refusal remain required. The [#1036 workflow overlay](1036-checkpoint-workflow-overlay.md)
still runs after reap. Best-effort WIP capture can include dirty and untracked work; it does not
guarantee ignored files, bytes written after proof/capture or work from late writers. The separate
episode-journal terminal failure remains unsolved. This exception changes no retention, deletion, drain, recovery
framework or episode journal.

### Amendment 2026-10-19 — #3123: done-checkpoint stopping

A proven clean cooperative done-checkpoint stop can avoid registry poisoning;
it grants no credential authority. Credential or lifecycle failures,
`refresh_unknown`, uncertain refresh operations, hard expiry and unsafe cleanup
retain their existing fail-closed handling. Git hard aborts keep their internal
hard discriminator despite the historical `AbortError` name.

Worker shutdown stops active and queued done attempts, including sibling runs,
and prevents admission of a fresh advisory snapshot. This leaves #3101's typed
actual-shutdown credential exception above intact, sharing the original absolute
15 s default grace. The genuine installer-before-credential reconciliation
established by #3109 remains required; cancellation must settle the installer,
not bypass reconciliation with a fabricated ready result. Storage settlement
cannot be interrupted by the soft allowance and unsafe cleanup can consume the
grace; source and custody remain retained on a fail-closed result. Local tests
with promptly settled predecessors verify receiver content within the original
grace, not a guarantee for stalled storage or hosted/shared-worker acceptance.
See [ADR-1597](1597-midturn-checkpoint-durability.md#amendment-2026-10-19--3123-completion-budgets-and-safe-stops).

**#3132 coexistence with slice A (Refs #2852) (AI-synced 2026-10-18):**
Clean cooperative normal checkpoint stops do not replace `settleForCapture`'s
intentional poison (N1 remains rejected). Normal boundary entry refuses a
poisoned or disposed registry before queue admission or timer installation;
the guard after the queue remains. A checkpoint queued before capture that
later expires adds no poison to an already poisoned or disposed registry,
preserving active capture's revision and full supervised-child settlement,
and exact completed-capture evidence after disposal. Queue expiry while the
registry is healthy still fails closed. The checkpoint wrapper forwards the
same identity-branded Git request; this changes no product API, schema or deadline.

## D4: explicit unlock promotion with the ordinary recovery timer as backstop

### Original decision (#1766; amended by #1792)

The following timer-only decision records the original rationale; the #1792 amendment below
supersedes its promotion trigger.

Unlike the Codex-account hold (ADR-1590), which has no timer and resumes only when the account
itself clears, a `vault_locked` park is not held on an unlock signal at all — an unlock event is
readable (see the rejected alternative below), but nothing wires a parked run's promotion to it. It
is promoted back to `queued` by the same capped-backoff recovery timer an empty-turn park uses
(`RUN_RECOVERY_PARK_BASE` up to
`RUN_RECOVERY_MAX_PARK`), with no lifetime cap. Unlocking the vault does not promote the run early.
If the timer promotes the run while the vault is still locked, claiming it idles: the run shows
`queued` with the health reason "your vault is locked, so this run can't start" until an unlocked
claim attempt actually succeeds.

**Rejected alternative: an unlock-triggered promotion**, mirrored on the Codex-account hold's
account-availability signal. The api is not blind to an unlock — `VaultUnlock`
(`api/internal/handler/vault.go`) already pokes the Codex usage poker on a successful unlock, and
`s.vlt.Unlocked(userID)` is read at claim time (`Claim`, `api/internal/workersvc/service.go`) and by
the health reasoner (`api/internal/workersvc/health.go`), so a readable unlock signal exists. The
alternative is rejected anyway, for this cause specifically: the ordinary recovery timer already
exists and already bounds the delay to at most one backoff interval, so an unlock-triggered promote
of parked runs would only shave that bound — a UX-latency improvement, not something correctness
needs. It stays a possible follow-up rather than part of this decision.

### Amendment #1792: explicit unlock reduces queue latency

A successful explicit `POST /api/vault/unlock` synchronously makes a best-effort attempt to
promote this owner's already parked `recovery_wait` runs with cause `vault_locked` to `queued`,
regardless of `recovery_retry_not_before` or `recovery_wait_count`. The owner, status and cause
predicates in `PromoteVaultLockedRecoveryWaitRuns` (`api/internal/store/queries/runtime.sql`)
leave other owners and causes untouched. Worker start still uses the normal claim path; this is
an early queue promotion, not an instant worker start. Login, startup and passphrase creation
do not gain this trigger.

`VaultUnlock` (`api/internal/handler/vault.go`) calls the promotion before responding. A database
failure is logged without changing the successful 204 response or skipping the Codex usage poke.
The ordinary capped-backoff recovery timer remains the backstop, with no lifetime cap; a late
worker park reported after the unlock UPDATE waits for that timer.

The service (`api/internal/workersvc/vault_recovery.go`) checks the unlocked cache, then runs SQL
without holding the vault mutex. A lock between the check and UPDATE can therefore queue a
locked run, the same state the timer permits. `Claim` (`api/internal/workersvc/service.go`) idles
until the owner unlocks again. This amendment accepts that race rather than holding the vault
mutex over database I/O, and changes no credential, capture, custody or completion decision.

## Closing the former lost-reply waiver (issue #1770)

The original #1766 decision waived a post-exchange seal lock whose reply was lost: the worker
treated the transport error as an ordinary block, and quarantine refused a retry. The revised
behavior closes that gap for workers with the complete reconciliation and retention logic.
It does not extend the mid-turn app-server refresh scope of #1770; the existing #1789 behavior
described below is a separate change.

`buildRunLaneReconcile` (`agent/src/codex/codex-executor.ts`) makes at most two immediate
attempts in the same flight, with identical operation ID, capability and observed generation.
An ambiguous response or a contended reply permits one retry. A validated success registers the
credential and clears the frozen operation; a typed vault refusal defers. A generic unavailable
409 after ambiguity, or a remaining ambiguous 500, holds as `refresh_unknown`. A first definite
refusal keeps its prior behavior. Unknown does not become a vault cause, a working credential,
a ready reconcile, a boundary/completion permit or an MR. Claim-loss checks still win. Lifecycle
cancellation also wins, except that the actual typed graceful-shutdown durability sink may
reconcile after worker shutdown under the narrow #3101 exception in D3. Its execution stays aborted; the exception grants no
credential-free fallback and changes neither the deferral nor the credential-free settle.

### First-response compatibility

The exact flag `codex_refresh_recovery_v1`, stored in `workers.protocol_capabilities`, is the sole
compatibility gate for the first response when seal-lock persistence has been handed to the
background and is still pending. It is not scheduler eligibility or credential authority, adds no wire shape and requires
no new `protocol_features` advertisement.

A released worker without the flag keeps its typed first `vault_locked` reply after the full
authorization recheck, including an explicitly unreleased claim, even for a pending background
handoff. A complete worker advertising the flag gets contended for that pending first response
and then safely reconciles or holds unknown. A durable slot gives a typed first reply to either.
A same-operation retry, regardless of flag, gets a typed deferral only from the coherent durable
cause and authorization/evidence rechecks in D1.

### Unlock and resume

Unlock alone neither releases the retained login nor proves completion. The existing recovery
sweep opens the protected slot with its recorded key, verifies the frozen identity through
nonrotating discovery, reseals under the owner's DEK and promotes with the generation fence.
Until that promotion, the historical vault-lock cause can still justify a credential-free
deferral. Resume retains the existing claim, binding and completion checks. The original refresh
token is not spent again; later boundaries use distinct operations and the promoted credential
lineage. An MR requires successful resume and fresh completion authority.

### Coordinated rollout and rollback

Migration `00293_codex_refresh_recovery_cause.sql` adds a nullable, constrained account cause:
`vault_locked` requires quarantine and populated recovery-slot metadata. Existing slots stay
NULL without inference or backfill. PostgreSQL takes an AccessExclusive lock on
`codex_provider_account` while validating these constraints; schedule a coordinated pause
without assuming a lock duration.

Drain and **stop all old API processes and background writers before new constrained cause
writes**. The chart's existing `api.replicaCount: 1` and API Deployment `strategy: Recreate`
already prevent old/new API overlap; no chart change is needed. Other deployments must stop
old writers before starting the new API. Deploy API first, worker second. Advertise
`codex_refresh_recovery_v1` only with the complete revised worker logic. #1770 is resolved for
affected runs only after those workers are upgraded; old workers retain the lost-reply behavior.

For rollback, stop writers first, then clear only cause metadata:

```sql
UPDATE codex_provider_account SET recovery_cause=NULL WHERE recovery_cause IS NOT NULL;
```

Preserve the protected slot, live login, generations and intents. Optional goose Down for 00293
drops only the cause column and its two constraints, matching the migration; it does not remove
recovery material. Restart the rollback API only after this coordinated metadata step.

### Required combined acceptance proof

Before merge, the dedicated opt-in `task test:codex-refresh-lostreply-e2e` target must run,
including the LiveDB sweep and a real HTTP/PostgreSQL `RunRunner` recovery, unlock and MR proof.
Its preflight must require Node, npm and the agent dependencies; the fixture must need no secrets
or provider, model or forge network. It executes the combined fixture after the serial LiveDB
sweep against the same throwaway database; separate server and worker regressions do not
establish that combined proof.

Existing CI Go LiveDB server tests and `agent/test/*.test.ts` worker tests cover the M1/M2
pieces separately, not the combined proof. The worker HTTP reconciliation cases in
`agent/test/runner-codex-sinks.test.ts` use fixed API replies without a provider exchange;
`agent/test/runner-recovery-blocked-bounded.test.ts` covers the two credential deferrals retaining
custody beyond the noncredential blocked-proof cap. These are not substitutes for the dedicated
target. A maintainer-only follow-up must wire it into `.github/workflows/ci.yml` with the Node
and agent prerequisites; workflow wiring is outside this change.

Note (2026-11-04): CI runs the dedicated target once, in `test-codex-refresh-lostreply-e2e`, on a Postgres pinned by digest. That single execution is also the LiveDB sweep behind the required `test-api-store-it` context, which now only requires the producer's success (the former duplicate sweep is gone). The sweep-then-combined-proof order on the same database, and this acceptance contract, are unchanged.

Amendment (2026-11-13, issue #4232): CI splits that sweep across two jobs, each on its own
throwaway database, through `e2e/run-store-it.sh`'s `UZI_STORE_IT_GROUP`. `test-livedb-workersvc`
sweeps `workersvc` alone (issue #4142 later moved `handler` into that job, after workersvc); `test-codex-refresh-lostreply-e2e` sweeps the other packages, in
their existing order, then runs the combined proofs on that database. `test-api-store-it`
requires both to succeed. The combined proofs now follow a partial sweep, and the `workersvc`
sweep runs concurrently on its own database, so the former global sweep-then-proof order
holds only within the rest job. That is safe because the proofs do not depend on sweep
residue: `TestCodexRefreshLostReplyE2E` and `TestCodexRetainedStopE2E` each migrate a fresh
per-test schema, and `TestPrerequisiteClosureReleaseE2E` and
`TestRecoveryRestoreWorkerClientSmallE2E` use the ephemeral database from
`newPrerequisiteClosureEnv`. The no-skip guards and every package's coverage per CI run are
unchanged. The script refuses an opt-in proof with the `workersvc` group, and refuses any
other group value, the empty string included. Without the variable the local target still
runs the full thirteen-package sweep (every `ALL_PKGS` entry, `workersvc` and `handler` included) before the proofs.

The dedicated target, including LiveDB, remains required acceptance before merge. If Docker is
actually unavailable, record blocked/not run rather than passed and leave acceptance required
for the maintainer. An executed red result blocks merge. This is an enforcement requirement,
not a claim that the combined test has passed.

A lock during a long turn — a mid-turn app-server refresh hitting the same 409 — was first left
out of this park and is now covered by issue #1789. The run-lane refresh bridge
(`buildAppServerRefreshBridge`, `agent/src/codex/codex-executor.ts`) recognises the typed reply
from its `reason` field before the app-server auth owner collapses it into a generic refresh
failure. It latches a run-scoped deferral, drops the live turn, and leaves `run()` with
`CodexCredentialDeferredError`, so the runner takes this same park. Once latched, the
bridge and the checkpoint and finalize reconciles make no further credential call. A cancel or shutdown still wins,
and a pause or wall trip that fired first keeps its own path. One window stays out: while a plan
gate is open (from the first plan submission until approval) the run sits at `awaiting_approval`,
which can never park. A lock seen then is not latched for the run and does not drop the turn; the
bridge alone refuses further calls within that provider epoch, so the revise turn fails only if
the turn itself fails. If it still completes, the run continues, and the post-approval epoch
builds a fresh bridge, so a later lock is handled as above.

One related path is not covered by this decision:

- Advice-lane credential calls (the isolated advice harness's own credential bridge) are not
  deferred either, but a vault lock there does not fail the run: the judge falls back to its
  deterministic review, and a review-advice run posts a failed review and completes. The cost is
  a degraded or failed advice result, not a failed run.

## Consequences and residuals

- An authorized run deferred by a vault lock retains its work and custody. It parks after verified
  capture. An explicit successful owner unlock best-effort queues an already parked run promptly
  (#1792), with the recovery timer as backstop; it resumes after recovery promotion and the
  ordinary claim checks, at the cost of at least one extra model turn on resume.
- The merge request waits for recovery promotion, successful resume and fresh completion
  authority; neither unlock nor the early queue promotion establishes any of those checks.
- `evalCodexReleasePredicate`'s check order is now a correctness invariant for a second reason
  (D1): a future change to that function must preserve "quarantine check last" or re-verify the
  vault-locked recheck's tolerance from scratch.
- Issue #1770 closes the lost-reply waiver with durable cause evidence, bounded reconciliation
  and credential-free custody retention for upgraded workers. Unknown outcomes stay neutral;
  non-vault quarantine and noncredential recovery limits remain unchanged. Full rollout and the
  required combined acceptance proof remain explicit boundaries, not an assumed test pass.
- A mid-turn app-server refresh now parks through the same path (issue #1789), except during a
  plan revise round, where the run is `awaiting_approval`: a lock there does not defer the run,
  and the revise turn fails only if the turn itself fails.
  Advice-lane credential calls remain un-deferred, but degrade to fallback or failed advice
  rather than failing the run.
