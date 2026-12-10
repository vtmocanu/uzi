# ADR-4201: In-place credential switch

**Status**: Accepted (issue #4201; the worker, the apply route, the epoch journal, the worker-side holds, the m3a release-path server gate, the nonce fence on the op-carrying failed report, the in-place input ACK during a pending switch and the `old_cumulative` reading have landed; m3b is not done, blocked by the fleet capability cutoff)
**Date**: 2026-11-13
**Deciders**: the maintainer + agent team; owner decisions of 2026-11-12 are listed below.
**Amends**: [ADR-1247](1247-per-run-token-selection.md) Seam 2 ("a switch happens only at a claim boundary"). Seams 1 and 3 and the fence column are unchanged.
**Related**: [ADR-1562](1562-run-usage-session-cumulative-basis.md) (the two-basis usage fold the epoch attribution must not break), [ADR-2014](2014-run-usage-estimated-tail.md) (the usage tail), #3181 (the retained-switch settling and unsettled holds, recorded as the 2026-10-21 amendment in ADR-1247).

## Decision (summary)

A live Claude run's owner can switch its Anthropic token **in place**. On a worker that negotiated the capability `credential_switch_in_place_v1`, against an api that serves the feature `credential_switch_apply_v1`, `uzi run set-token` (and the web override) no longer releases the claim and waits for the next one. The worker proves its own processes are quiescent, then asks one fenced, idempotent route for the new token, restarts the SDK on it, resuming the same session when the bundled CLI can find that session's saved transcript, and carries on. The worker, the claim generation and the working directory stay the same. If the CLI refuses the resume because that transcript is not saved on disk, the run gets a fresh session in the same directory with a `resume_lineage_break` notice, reason `credential_switch_resume_refused`, only when its prompt can be rebuilt without the lost session; otherwise the run fails as before or holds, and no fresh query starts (see the amendment of 2026-12-10, #5065).

Workers without the capability (v1) keep the release/reclaim path of ADR-1247 until the fleet cutoff. Removing that path is **m3b**, a later PR under #4201 that is blocked by the fleet cutoff. It has not been done; the checklist at the end of this ADR is its scope.

Not shipped: m3b (the removal of the v1 release path and its tests), a durability claim beyond Postgres defaults, an epoch field on the `/usage` side channel, and real cross-account Codex provider acceptance. The Codex extension below
is implemented with fake-provider evidence; owner two-account acceptance remains
pending and non-closing.

## Codex live owner switch (2026-11-15)

This amendment extends in-place switching to eligible live Codex runs and
amends [ADR-1590](1590-codex-binding-same-identity-readmission.md). The sole
identity-changing exception to its write-once binding is a separately
owner-authorized, fenced live switch. Re-login, automatic selection and
park promotion do not authorize identity changes; other identity changes
remain terminal `credential_unavailable`.

The owner explicitly chooses an enabled owner-owned Codex subscription or
OpenAI API-key label through CLI set-token or the web picker. Auto, default,
inherit and the Anthropic selection ladder are not Codex switch modes.
Running and worker-held awaiting_approval/input/followup apply at the next
safe boundary; claimed returns 409, queued and every park return 422,
including worker-held limit_wait/recovery_wait. Unresolved policy episodes
reject request and apply. Busy refresh leases/intents refuse with retry
guidance.

Success keeps worker, generation and worktree, with zero attempt, custody
or reclaim transitions. B authority is immutable, worker-owned and issued
into a fresh CODEX_HOME; sessions alone are copied, never auth.json. Resume
attempts the saved ID. Confirmed provider refusal alone permits a fresh
thread with explicit lineage, subject to preservation holds.

A failed persistence before teardown permits proven A to continue only when
an exact-operation acknowledgement establishes non-application and the worker
proves it still owns the run. Unknown teardown retains the
settling/unsettled fence. An uncertain apply takes the plain owner pause
with credential_switch_uncertain; neither A nor B executes until resolved.
This extension adds no release/reclaim fallback.

Actual worker-loss recovery may use a new claim and checkout. Its authority
comes from the database-committed Codex binding, with a new capability and
ordinal 0, not Claude claimSecretID resolution. The candidate session is
claim.session_id, subject to path, rollout and provider checks; fresh cwd
requires explicit lineage, and missing IDs produce an explicit retained-
recovery notice. Preservation refuses fresh cwd or a missing conversation.

Recovery after a crash is two separate guarantees (decision 11). **uzi-operation
fencing (server):** a fresh claim increments the generation, remints the
capability and records the baseline, and stale applies and stale capabilities
are refused. A failed fence check (`codexSwitchFence` in
`api/internal/workersvc/credential_switch_codex.go`) returns
`Outcome: ApplyOutcomeFenced`; the apply's zero-row writes
(`credential_switch_codex_apply.go`) return `ErrStaleClaim`. Settlement does not
prove the run's processes stopped (`settleCredentialSwitchHold`), and fencing
refuses stale uzi operations only.
**Predecessor stop (worker):** `recoverRetainedClaimBody` (`agent/src/runner.ts`)
runs the `predecessor_capture` quiescence proof before `executor.run`. The
design property is that, on same-worker retained recovery, delivered Codex
material (A or B) is not used for login, provider start, refresh, release or
any other credential operation before that proof passes. The evidence is
narrower: same-worker retained recovery for API-key A to subscription B, with
release and refresh controlled before the proof (ledger U21). Request bodies,
launches and requests before the proof are asserted only, and other auth
directions are uncredited. If the proof reports survivors or is unverified, the
material stays unused and the run ends as a terminal `failed` with the
`quiescence_failed` blocker (`worker_residue_blocked`), clone and custody kept.
That is not an owner pause. Claim-payload delivery of the material may remain;
delivery is not evidence of quiescence.

**Crash point 5 (predecessor host unreachable)** is an owner-recorded scope
decision (2026-11-18): unvalidated and uncredited, an environmental limitation.
Fencing refuses stale uzi operations, but neither a different B credential nor
revoking A's uzi capability stops a provider credential an unreachable
predecessor already holds. The owner's stated requirement is that B is never
used while predecessor quiescence is unproven, with the run held for the owner
instead (on the same-worker path that means terminal `failed`,
`worker_residue_blocked`, with clone and custody kept; not an owner pause).
**Landing amendment (2026-11-20):** #4476, landed by #4500, closes the
cross-worker Codex reclaim path with a server-side claim-provenance gate
([ADR-4476](4476-codex-claim-provenance.md)). Once claimed, a Codex run admits
a fresh claim only from its recorded worker with provenance matching the current
generation, subject to existing fences. Affinity expiry, stale-worker grace,
worker deletion and the cross-check bypass cannot admit a peer. Legacy or stale
provenance refuses every fresh claim; existing-flight readoption remains subject
to its existing fences, otherwise the owner must cancel. Cancellation alone does
not release custody. This restriction supplies no quiescence proof and does not
revoke credentials already delivered to the old host.

**The remaining Codex nonconformance is the same-worker new-incarnation path.**
Provenance binds a worker id and generation, not a process or pod incarnation.
A replacement under the same worker id may therefore claim while the previous
incarnation still runs. Its local `predecessor_capture` cannot observe that
other pod, so full decision 11 remains unmet. This residual stays unvalidated
and uncredited; the worker-id restriction must not be called positive takeover
proof. Claude cross-worker reclaim and the predecessor's forge PAT remain
separate, unfixed gaps recorded in ADR-4476. Continuation is never justified by
"the host is gone". No new credential-delivery protocol was started.

Residuals recorded as unvalidated and uncredited, never as proven, including:
token-absence surfaces with no guard to remove (outside the stopped route),
stopped-route binding identity, positive X/Y withdrawn-switch settlement credit,
Now's gate during B publication (masked) and summary gating (untested),
suspension of B's startup refresh before finish (its red was a timeout), the
explicit-request refusals the ledger lists as unvalidated (pool_wait, terminal
statuses, pinned-without-secret, lane, no-live-worker, unsupported-worker and
foreign-subscription), and crash point 5. Every residue the ledger's "Clause
accounting" table marks unvalidated or not controlled is recorded as
unvalidated and uncredited; the table in
`agent/test/credential-switch-proof-ledger.md` is the source of truth.

Real cross-account provider acceptance remains UNPROVEN; fake-provider
evidence does not settle it. Owner two-account acceptance is pending and
non-closing. Neither universal crash-resume nor storage durability is claimed. The Claude legacy release
compatibility paths, D6 claim-resolution description and residuals remain
Claude scope.

## Context

ADR-1247 chose to deliver a new token only through the claim payload: a switch quiesced the flight, released its claim, and the next claim carried the token. That cost the step in flight, a requeue and a possible long wait for capacity, and for a run with retained recovery work it needed the settling and unsettled holds of #3181 whenever quiescence could not be proven. Nothing in the fence required the release: `claim_generation` already names the flight, and the token can ride a fenced transaction instead of a claim.

The hard part is not the transaction. It is that the apply can **commit and lose its reply**, so the worker must never use the old token after a possible commit, never use the new token it did not receive, and never describe the result as certain when it is not.

## Decisions

### D1. One fenced, idempotent apply route (amends ADR-1247 Seam 2)

`POST /api/worker/runs/{id}/credential-switch/apply` is one transaction (`api/internal/workersvc/credential_switch_apply.go`, `ApplyCredentialSwitch`). It takes the worker row, then the run row, `FOR UPDATE`, as every claim mutation does, and fences on the registration nonce, the worker, the claim generation, an unreleased claim and a live run status.

- It resolves the credential the next claim would spend (the same `claimSecretID` ladder, ADR-1247 Seam 1; the ladder is still in exactly one function), journals a child epoch row in `run_credential_switch_epochs`, withdraws the switch stamp, records the credential on the run and appends the `credential_switch` feed message whose seq the worker's next frame follows.
- The token is returned **only after COMMIT**, in a `Cache-Control: no-store` response.
- A replay by op id returns the same bytes, or `refused_committed` when the token can no longer be handed out (rotated, disabled, rejected or deleted since, or the vault is locked or the secret is not decryptable at replay time). The worker cannot reconstruct that state, so it reports uncertain (D5).
- Outcomes are `applied`, `superseded` (a newer request replaced the named op), `not_applied` with a closed reason vocabulary, `refused_committed` and `fenced`.
- The same registration-nonce fence covers every op-carrying worker report of the switch, not only the apply: the held report (D4), the uncertain report (D5) and the failed (give-up) report all name `op_id` and must carry the current `register_nonce`, so a delayed report from a superseded incarnation commits nothing (for the failed and uncertain reports, D8's wire rule; the op-carrying held report still answers 400 for a missing nonce; the op-less v1 reports are unchanged, and Residual 8 is the rollout exception where an in-place worker still sends the op-less failed report).

An op id is minted by a database trigger whenever the switch stamp changes; stamps that existed before the upgrade are backfilled (migration 00442). A request therefore always names a specific operation, and a newer `set-token` supersedes an older one instead of being applied under its id.

### D2. The token-row lock is FOR SHARE NOWAIT with a bounded retry (deviation from the plan)

The plan called for a waiting `FOR SHARE` lock on the chosen token row, so the returned bytes are those of a token that could not be rotated, disabled or deleted while the apply decided. A **waiting** lock deadlocks: a token delete locks the secret row first, and its `ON DELETE SET NULL` cascade then needs the run and worker rows the apply already holds (SQLSTATE 40P01). The claim side already follows this rule for the same reason (`credential_disabled.go`).

The fresh path therefore takes `FOR SHARE NOWAIT` (`LockAnthropicSecretForApply`). A held row answers 55P03; the apply rolls the whole transaction back and retries it a bounded number of times, then answers `not_applied` with reason `credential_busy`. A replay that stays busy returns an error rather than an outcome, because nothing changed and the worker retries the same op. The second foreign key of the epoch table (to `user_secrets`) is its own migration (00447) for the same lock-order reason.

### D3. Epoch attribution and the delta (telescoping) rule

The in-generation switch is a child of the claim's credential epoch. `run_credential_switch_epochs` stores one row per applied switch: ordinal `1..n` within the generation, the op id (unique, which makes a retried apply idempotent), the credential, and the `message_seq` at which it took effect. Codex claims journal their binding epoch with select reason `codex_binding` in `run_credential_epochs` (the claim-epoch table, not `run_credential_switch_epochs`); Codex live switches use the separate fenced extension above.

Every frame the worker sends carries `credential_epoch_ordinal`, fenced at append under the same run lock the apply holds: a frame is stored at its sent ordinal only when that epoch is already committed for the run's current generation, otherwise at the permanent **-1** (unattributed, with a warning). Absent or 0 means the claim's base epoch.

The usage view `run_usage_totals` (ADR-1562) is not additive over an arbitrary partition of a run's legs, because a resumed session's session-cumulative reading is high-water folded against the per-leg readings before it. Per-epoch usage is therefore computed at **read time by telescoping** (`api/internal/handler/credential_epoch_usage.go`): take the view's algebra over every attributed leg at or before the epoch, and subtract the same total over the legs before it. The deltas sum exactly to the attributed total, the unattributed bucket is whatever the full-run total holds beyond that, and `sum(epoch usage) + unattributed == run total` holds by construction. Nothing about the stored legs, the fold or the estimated tail (ADR-2014) changes.

### D4. Quiescence is proven before every apply; unproven keeps the existing fence

Before each apply the worker runs the same proof the retained path of #3181 uses (guarded command settle, agent-tree handling, HOME-attributed reap, own-mode quiescence), under one bounded allowance, with site `in_place_credential_switch` (`retained_credential_switch` on the retained arm). Two outcomes:

- **Proven**: the batcher is held, its buffer, usage recorder and outbox are drained, and the apply proceeds.
- **Unproven**: nothing is applied. The worker reports `credential_switch_held` with the pending op id and the run takes the settling then unsettled fence of #3181 with custody kept. The hold-state semantics are those of ADR-1247's amendment; **admission changed** (D8): the hold now also accepts `awaiting_*` runs when an op id is given, it is op-fenced, it writes the hold-identity columns (migration 00442), and it refuses the unfenced form from apply-negotiated workers. The old token is never used to "make progress" meanwhile.

### D5. Proven quiescence with an uncertain outcome is a plain owner pause (option A)

When quiescence is proven but the apply's outcome is not (`refused_committed`, a reply lost past the retries, or a swap that failed after the server committed), the worker reports `credential_switch_uncertain` with the op id. The run goes `paused` with **no** hold reason (so it is an ordinary owner pause and Resume works), keeping the worker, session and open question, and a `credential_switch_uncertain` message explains it. The **worker** posts that feed line itself, through its own message stream (`inPlaceOptionA` in `agent/src/runner.ts`), once per uncertain outcome and only after the state report is confirmed (a refused or unconfirmed report posts nothing, so the line never announces a pause that did not happen); the server does not write it, because a server-written message raced the worker's seq space. The owner sees it in the run feed. Neither token is used again. **Claude Resume re-resolves the token from the override**, so the owner's current choice wins whichever side of the commit the lost reply was on. A pending wall or reserve pause is left alone and the server answers 409 `park_pending`; that park belongs to the worker's own park path.

**Report retries (the in-place held and uncertain reports).** Unlike the v1 (op-less) hold report, which keeps one identical retry and an ownership read, the op-carrying report retries transient failures (transport errors, 5xx, 408, 429; an unparseable ack just leaves the report unconfirmed and is retried, an oversized ack is not transient) on a capped exponential backoff, with an ownership read from the fifth attempt (a lost reply that did land confirms there), until it is confirmed, refused, the claim goes stale or ownership is lost, or a lifecycle stop arrives (cancel, claim fence or shutdown surface as the lifecycle guard's throw). Any other failure, such as a non-transient `RequestError`, an oversized ack or the client's own local precondition refusal (`ReportPreconditionError`), ends it unconfirmed: the flight stops retained, with work and custody kept and no feed line.

### D6. Narrowed recovery: a durable ledger and sticky per-op ambiguity

The worker keeps a write-ahead ledger at `<dataDir>/credential-switch-ops/<runId>.json` (`agent/src/credential-switch-op-ledger.ts`; temp file, fsync, rename, fsync of the directory). Every send is recorded before it leaves, as `sending`, then `ambiguous`, `clean_route_absent` or `settled`.

- Only chi's exact plain-text 404 counts as "route absent" (an api without the route, so the v1 release path is the correct fallback), and only when **no earlier send of that op was ambiguous**. A 405, a JSON 404 or any other answer is not "absent". This is strict classification; it is never relaxed to fall back to the old token.
- Ambiguity is **sticky per op**. After an ambiguous send, only `superseded`, `not_applied` with reason `no_pending_switch` and `not_applied` with reason `generation_mismatch` prove nothing committed. Every other answer, including a later "route absent", ends in an owner hold (D5 or D4's held report), never a fallback to the old token, with one exception: `fenced` ends in a stale-claim stop (the worker no longer owns the flight) with its work retained, not an owner hold. A replayed `applied` is not ambiguous: it returns the committed token and the run continues on the new token.
- A transient `credential_busy` or `vault_locked` after an ambiguous send goes straight to the owner pause; it is not retried into a possible second commit (residual 4 below).
- The ledger is one instance per worker data directory. It is cleaned at a run's terminal state and pruned below a newer claim generation (`pruneGenerationsBelow`), and it never drops a `sending` or `ambiguous` entry of the current generation, because that entry is the only memory that a send may have committed.
- **The ledger is live-flight memory.** It decides the same-op retries and re-entries of one flight of one claim generation. It is never a cross-restart resend path: once an apply commits, the stamp is cleared, and a flight that finds no pending op gives up without an apply (`runner.ts`, after `settleSwitchQuiescence`). The prune at a new claim is fire-and-forget (`void ...pruneGenerationsBelow`), so it may finish after the new flight's first model turn. That is harmless: entries are looked up only by `(runId, opId)`, and a new generation's switches carry new op ids (the claim clears the old stamp; the op-id trigger mints a fresh id on every stamp change). A late or failed prune only delays disk cleanup.
- **Claude recovery after a worker process crash.** The restarted worker re-registers, which rotates the registration nonce. From then on, the dead flight's apply and its op-carrying held, failed and uncertain reports commit nothing (all of them are fenced on the registration nonce). Then, by the state the crash left:
  - **The run was active** (`claimed`, `running`, `awaiting_*`): register requeues it, and the next claim opens a new generation. Register requeues an active run only within the requeue cap; over the cap the run takes the exhaustion path instead. Its credential is the **current claim resolution** (`claimSecretID`: the run's override, else the worker's binding, which is auto-ranked when the worker is auto-bound and otherwise its pinned secret or the default, all under the weekly-reserve gate), and `RecordRunCredentialEpoch` clears any leftover stamp. A pinned switch is the override, so the pinned token is spent. On the auto lane, the next claim may rank to a different token than the one the lost apply committed.
  - **The uncertain pause had committed** (`paused`, no hold reason): the requeue skips paused runs, so the run waits for the owner's Resume, which re-resolves the token.
  - **A settling or unsettled hold had committed:** it keeps its #3181 rules.

### D7. Per-call attribution and one flight-wide secret set

Every model pass snapshots the credential holder at the start of the call, so a call is attributed to the token that actually started it even if the switch lands mid-call. The holder is immutable and its ordinal strictly increases. Redaction uses one flight-wide secret set that the new token joins synchronously with publication, so no log, summary or artifact path can print a token the redactor has not yet seen. The SDK environment object is shared with the guarded-command lane and mutated in place, so no second copy of the token is left behind.

### D8. The release path for in-place workers (m3a, server)

When the worker's current registration negotiated in-place apply, the api refuses the v1 `credential_switch` release report with a 409 (`credential_switch_release_retired`); a v1 release with no `claim_generation` is an invalid report and gets 400 before that 409. A settling hold is admitted only with the pending op id, or as a replay of the persisted hold identity (the `credential_switch_hold_*` columns of migration 00442). An older api replica mid-roll still accepts v1 reports, so a rolling deploy cannot strand an in-place worker on the release path. v1 workers are unaffected.

On the worker, a negotiated Claude flight with a pending op whose in-place route is closed (a restore-route predecessor, a completed retained successor, or no ledger or holder) never takes the v1 release: it gets the escaped-arm treatment (`closedInPlaceSwitch` and `escapedInPlaceSwitch` in `agent/src/runner.ts`), that is the quiescence proof, then option A (D5) or the op-fenced hold (D4). These Claude compatibility paths do not apply to the Codex extension above. A restore-route predecessor always gets the op-fenced hold and goes straight to it without any settlement, because its processes, clone and HOME belong to another incarnation until the successor is seeded (issue #3644 plan 3.4 (b)). A worker whose registration the api counts as negotiated still takes the v1 release in three cases, all mid-roll: the clean `route_absent` of D6 (an api without the route), a switch signal that carries no op id for the current generation (an older api replica's poll or ack; an older stamp with no minted op id also omits it, `api/internal/workersvc/credential_switch_signal.go`; the flight first waits up to `switchSupersedeWaitMs`, 30 s by default, for a poll to name the op id, and takes the in-place route if one does), and a feature cache that an old replica's heartbeat dropped `credential_switch_apply_v1` from (Residual 5). In each case, if a new replica answers, it refuses the release with the 409, and the flight stops non-terminal with its work and custody kept (Residual 5).

**Wire rule for the failed and uncertain reports.** An op-carrying `credential_switch_failed` or `credential_switch_uncertain` report must carry the current `register_nonce`: a missing or malformed one, like a stale one (a superseded registration), changes nothing and gets the ordinary not-applied 409. A missing `claim_generation` and a malformed `op_id` remain 400. The op-less v1 failed report is unchanged.

**Inputs during a pending switch.** An in-place worker (capabilities `credential_switch_in_place_v1` and `input_receipts_v1`) keeps its claim through the switch, so there is no reclaim for its inputs to wait for. Its `/inputs` drain and its ACK behave as on an active claim while a switch is pending, and the switch signal rides alongside the inputs. Its APPLIED (and discard) receipts do not: they are refused `switch_pending` until the switch has settled in place, because an APPLIED row leaves the replay list. An input drained during a switch that then ends in a hold, an owner pause or a crash therefore stays unapplied and is replayed by the next claim (at-least-once). The existing revise_plan APPLIED and approve_plan discard allowances still apply. A v1 worker keeps the older contract: signal and no drain, and its ACKs and its other receipts are refused `switch_pending`.

## Owner decisions of 2026-11-12

1. The unproven-quiescence fence: unproven keeps the #3181 settling/unsettled hold with custody kept (D4).
2. The owner pause for uncertain outcomes, option A (D5).
3. The m3b slicing: the removal of the v1 release path is a separate later PR, blocked by the fleet cutoff.
4. Strict 404/405 classification (D6).
5. Sticky per-op ambiguity (D6).

## Residuals

1. **Ledger loss.** The ledger is written temp file, fsync, rename, fsync of the directory; survival across storage or power loss is not claimed or tested. Within a live flight, the ledger is the only memory of an ambiguous send. Losing it needs data-directory loss **and** an api rollback (to an api without the route, which answers the exact 404 that D6 treats as clean) after a committed-but-lost apply. Only that combination lets the worker mistake a committed op for one that was never sent, because the ledger is the sole worker-side memory of it. Either loss alone is covered: the ledger survives an api rollback, and the api's epoch journal survives a worker data-directory loss.
2. **No durability claim beyond Postgres defaults.** The apply's commit is as durable as the deployment's Postgres settings. The tests prove ordering, fencing and idempotence, not crash or storage durability. (`e2e/run-store-it.sh` runs postgres:17 with defaults; the throwaway database used locally in this run used `fsync=off`.)
3. **The `/usage` side channel has no epoch field.** Usage read through the side channel is not attributed to an epoch; only frames carry `credential_epoch_ordinal`.
4. **Transient `credential_busy` or `vault_locked` after an ambiguous send goes straight to an owner pause** (D6), at the cost of an owner Resume that a retry might have avoided.
5. **Mixed-replica rollout window.** The api decides "negotiated" once, at registration, from the worker's capability. The worker decides per call, from the capability and the feature cache that each heartbeat refreshes. While old and new api replicas serve the same fleet, three things can leave the worker with no report a new replica accepts, so the flight stops non-terminal with its work and custody kept and the switch completes only through a later claim: a heartbeat answered by an old replica (it drops `credential_switch_apply_v1`), a signal without an op id, or a clean `route_absent`. Accepted as a rollout boundary. It closes once every replica serves the feature.
6. **Per-credential usage across a switch is approximate; `old_cumulative` is the last known reading and omits the aborted turn.** The apply request has an optional `old_cumulative` field (stored in `run_credential_switch_epochs.old_cumulative`, informational, never used to decide anything). The worker sends the last-known `modelUsage` reading of the old credential's session: the batcher keeps it from the most recent session-cumulative result frame (success or error shape, `usage_basis: session_cumulative`) and resets it when a fresh-session init frame passes. It is read once, after the quiescence proof and the drain and before the apply loop, and is sent unchanged on every same-op retry and for the newer op after a `superseded` answer; it is omitted when there is none. A session-cumulative result whose `modelUsage` yields nothing (absent, `{}` or all invalid) clears the reading, so that switch sends no `old_cumulative`. Keys are `<model>.<field>` for the four token counters, kept only as non-negative safe integers, at most 200 UTF-8 bytes and free of C0 control characters and DEL (a longer or control-bearing key is skipped, never truncated), sorted and capped at 64, within the server's `validateOldCumulative` limits. The batcher spans the switch and Claude's cumulative reading is session-wide, so from the second switch on (ordinal 2 or later), or after a resumed session, `old_cumulative` includes the earlier epochs' usage; a per-credential reader must take differences between consecutive epochs' readings. The in-flight turn that the switch aborts emits no result frame, so the reading omits that turn's tail. A resumed session's cumulative reading on the new token continues from the whole session, so part of an aborted old-token turn can be attributed to the new epoch. Any future per-credential usage reader must disclose this limit and must not treat epoch boundaries as exact usage boundaries.
7. **A Claude claim after a crash does not replay the committed binding.** It spends the current claim resolution (D6, "Recovery after a worker process crash"). That equals the committed switch when the owner pinned a token, and may differ on the auto lane.
8. **A stripped `op_id` makes the failed report the unfenced v1 form.** When an old replica's heartbeat drops `credential_switch_apply_v1` from the worker's feature cache (Residual 5), the client strips `op_id`, so a `credential_switch_failed` report sent then is the op-less v1 form with no nonce fence. A delayed one from a dead process could clear a same-generation stamp. Accepted as part of the same rollout boundary as Residual 5.
9. **The first in-place trip can be op-less when the stamp lands between an ACK and its APPLIED.** The steering poll skips its GET while a batch is held, so a stamp that lands in that window is first seen through the APPLIED refusal, which has no op id. With no op pending and no live settled window (the window opens at `settleCredentialSwitch`, whether applied, gave_up or cleared, at the current claim generation, and closes at the next switch signal or a signal-less poll), that refusal trips the generation-only (op-less) switch. A bounded wait closes the common case: before choosing the in-place or the escaped path, the runner (`awaitPendingSwitchOpId`, bounded by `switchSupersedeWaitMs`) polls steering for the op id, which the next inputs GET carries and which fills in the op-less pending switch; the batch the refusal dropped is still unapplied, so the same claim's next GET re-holds it and its APPLIED lands after the settle. What remains is only the case where no op id arrives within the bound (for example a stamp cleared in between, or a GET that keeps failing): the runner then takes the D8 op-less path, which an api that serves the feature refuses, so the flight stops non-terminal with its work and custody kept. This is older than the receipt changes (identical at e4665f117). A second, narrower case of the same class: a ready-lane APPLIED (gate inputs) sent just before an apply commits can have its switch_pending refusal arrive after a signal-less poll has already closed the settled window; the same bounded wait applies when that refusal trips an op-less switch, but no test reproduces this ordering. Both fail safe (non-terminal stop, work and custody kept, nothing lost).

## Plan-gate revise after an in-place apply (#4806, 2026-11-28)

Scope: Claude runs with the worker memory guard on, at a parked human plan gate. Issue #4806 stays open: this PR is non-closing (see "The m1a outcome" and the proposal below).

### Problem

- An in-place apply at a parked human plan gate retired the gate's worker-memory context.
- A bound human revise then had its guarded revision turn stopped (`RetainedRecoveryStop` at `captureWorkerMemory`'s renewal guard).
- The ordinary gate also re-published, under a new presentation id.

### Parked renewal at apply settlement

- The retire path records a marker before clearing it. The marker is set only when a switch signal retired a parked context that held its phase.
- At the `plan_gate`, `plan_gate_revision` and `plan_gate_exhausted` sites only, the applied arm renews the context through the same factored begin that capture uses (`renewParkedWorkerMemory`). It keeps the same worker incarnation, claim, memory episode and spent allowance, and re-takes the phase hold. The held context admits no command or provider admission.
- Only the bound verdict, an exact clarification settlement, or the existing running-ACK rule releases the hold.
- Control outcomes skip renewal and return "applied", so they route as before: cancel, fence/stale, shutdown, disk, terminal lifecycle, now/wall pause, and a newer pending op. The marker survives only for a newer op.
- A milestone pause renews.
- Memory failures retire the context and stop with retained custody: an incarnation change, held/hold, invalidation, exhaustion and a `holdPhase` failure.

### Ordinary-gate continuation and shared verdict settlement

- Applied only: the ordinary gate continues its existing wait after an in-place apply instead of re-publishing under a new presentation id. The give-up path is unchanged.
- `settleGateVerdict` is the shared verdict settlement (`ciFixHumanApproved`, accept on every verdict, phase release).

### Extended deferral

- For human revisions, the credential-switch deferral spans the revision turn, its clarification sub-park, and the revised gate's checkpoint and publication. An applied `awaiting_approval` ACK releases the window after any separate APPLIED receipt settles. A definitive decline releases the window without settling the revise, so the next claim can replay it. The executor always releases it on exit (`humanDefer` in `agent/src/sdk-executor.ts`).
- Automatic checker revisions keep the turn-only window.
- A deferred trip still revokes checkpoint authority.
- On an in-place (draining) worker, inputs are delivered and only their APPLIED receipt is refused under the stamp, except own-revise batches.
- Stops end the window.

### Fail-closed tagged signals

- A switch signal created by a receipt refusal while the window is open is tagged (`isDeferredReceiptSignal` in `agent/src/steering.ts`).
- At the hook and at `executeClaim`'s outer switch arm, after the existing #3974, Codex and candidate checks, a tagged signal goes through one classifier (`classifyDeferredReceiptSignal`), in this order: a claim fence → `StaleClaimError`; cancel → "run cancelled"; shutdown; disk; now/wall pause; terminal `InputReceiptError`; otherwise `CredentialSwitchRetainedStop("unconfirmed")` with custody kept. At the outer arm the fence and shutdown steps are skipped, because earlier `executeClaim` arms already handle them.
- The outer arm dispatches the normalized error rather than throwing it.
- Untagged and Codex signals keep the previous order.

### Residuals

1. The fail-closed `CredentialSwitchRetainedStop("unconfirmed")` exit leaves the run non-terminal and requeueable. On a gated cross-check run, its reclaim met #4158's `claimed` loop. The retained same-gate handoff ([ADR-1795](1795-gate-revision-bound-verdicts.md#amendment-2026-12-01-retained-same-gate-handoff-4158-partial)) now covers the plain unapproved case (re-present the same gate, wait for a durable approve, then `running`); a credential switch or revise at that gate is still a custody stop there, so switch serving at the handoff is not built and #4158 stays open for it. Today's untagged path ends in the same retained stop through the D8 409, so this is not a regression. That behaviour is cited from the issue and is not verified by these tests.
2. A non-negotiated (v1) worker inside the extended window now fails closed instead of releasing, consistent with #4807.
3. A now pause routed at the implement-turn site shows `completed: 0` in the paused feed line. This is display only.
4. A milestone pause that coincides with a tagged receipt signal is classified fail-closed. That is safe and costs only availability; it is a follow-up.
5. Give-up followed by a revise is unchanged (#4081).
6. An explicitly unbound human revise (no source gate revision) that steering accepts at the gate releases the renewed phase hold, as it releases the hold of an unrenewed parked gate today. Only steering's acceptance gates it, and refusing the release would stop the revision turn it starts.
7. If a reply that proves neither application nor refusal reaches the verdict wait, the revision's defer window stays open until the gate exits. A switch requested during that wait can be delayed up to the plan-approval timeout. An explicit 409 is a refusal even when it supplies no reason, so it does not delay the switch.

### The m1a outcome

- Reproduced with the unchanged fake: a revision-bound clarification answer delivered while a deferred switch stamp is pending is refused (APPLIED 409 `switch_pending`), because the server admits only own `revise_plan` rows under the stamp (`applyUnderSwitch` in `api/internal/workersvc/input_receipts.go`). `clarification_settled` is never sent.
- On base, the run then attempted the v1 release: an api serving `credential_switch_apply_v1` refused it for this in-place-negotiated worker (D8 409), leaving a retained stop (the fake, like a non-negotiated worker, released). Now it fails closed with custody kept before any release attempt.
- The mid-run review was a status line plus an owner question. Under the owner's guidance, choosing (a) permits only a proposal for separate review, not an implementation on this approval; the proposal is below, and the receipt decision itself stays open.
- #4806's deferral-control clarification case therefore stays open, and this PR is non-closing.

### Proposal, not implemented, for separate review: a fenced `switch_pending` APPLIED allowance for the exact revision-bound clarification answer

Server change in `applyReceipts` in `api/internal/workersvc/input_receipts.go`. Extend the `switch_pending` admission so that a batch whose rows are all kind `answer` is admitted only when every one of these holds:

1. The claim is active apart from the stamp: same worker, same claim generation, not released, and reason `switch_pending`.
2. The worker negotiated in-place drain (`inPlaceSwitchDrains`).
3. Each row is this claim's own receipt (consumed by this worker at this generation).
4. Each row answers the run's currently open revision-bound question. Its question id matches the open question, and the run is parked `awaiting_input` with a revision settlement binding (revision_input_id, gate_revision) equal to the run's current bound revise and confirmed gate revision.
5. The batch contains no other kinds.

Everything else keeps the existing refusal.

Open question for that review: whether the `clarification_settled` state report itself is admitted under a pending stamp, and how its acceptance is ordered relative to the stamp.

Proposed tests, none written yet:

- LiveDB tests in `api/internal/workersvc` for the admitted exact answer, and refusals for a non-in-place worker, another worker, another generation, a released claim, a stale or other question, a mixed batch, and a non-revision question.
- A route test for POST .../inputs/applied under `switch_pending` in the worker API handler package, `api/internal/handler`.
- An agent test where the deferral-control clarification settles exactly and the revision resumes on the authorized credential before the new gate.

### Validation

Covered by `agent/test/runner-worker-memory-claude.test.ts`, `agent/test/runner-credential-switch-revision-memory.test.ts`, the shared harness `agent/test/gate-switch-harness.ts`, `agent/test/runner-credential-switch-in-place.test.ts` and `agent/test/sdk-executor-credential-switch.test.ts`. These are fake-provider and fake-API tests; the proposal above has no tests.

## Amendment 2026-12-10 (#5065): the refused resume is a local, first-frame result

**Mechanism.** The restart passes `--resume <session id>`. The bundled Claude CLI resolves it locally, against the transcript under the run's per-run home directory (`$HOME/.claude/projects/<dir>/<session-id>.jsonl`), before any network call. A switch that lands before the CLI has saved that transcript (for example seconds after a fresh planning init) finds none, and the CLI refuses the resume on any account. The new token's account plays no part: a switch to a token on the same account fails the same way. Earlier text here that had the provider or the new account refusing the session was wrong.

**Evidence (probe of the pinned SDK 0.3.332's bundled CLI, offline, empty scratch home, clean environment, `--resume` of a random UUID).** The CLI answers with one result frame, the first and only frame of the query, with no init frame: `subtype: "error_during_execution"`, `is_error: true`, zero turns, zero API time, zero cost, every usage counter 0, `modelUsage: {}`, `session_id` equal to the requested id, `errors: ["No conversation found with session ID: <id>"]`, and neither an `api_error_status` nor a `terminal_reason` key. With the prompt withheld behind the settings barrier, `getSettings()` rejected after about 0.4 s and the queued result frame was still readable as the next frame.

**Fix.** The worker's fallback previously matched only thrown error text, so it never fired for this frame. It now also recognises the frame's shape: it names exactly the requested id, it is the query's first raw frame, and it carries zero turns, usage and cost. A failure from a result frame (an api-error frame that merely carries the phrase, a transient or spend-limit provider error) no longer qualifies by its text and takes the ordinary failure or provider path; only a thrown error still matches by text. A second refusal, a refusal after model activity and a result that mixes other errors keep their failure path.

On the first turn after an applied switch, with no model activity, a confirmed refusal has three outcomes:

- **Restart.** The worker starts one fresh session in the same working directory with the `resume_lineage_break` notice (reason `credential_switch_resume_refused`) and rebuilds the prompt without the lost session: the approved plan for implementation (reproducing the session-less assembly for the approval kind, for example a cross-check contract), the full planning prompt for a first plan turn, or the full planning prompt plus the submitted draft and the feedback for a plan revision. On a run with a separate planning model, that fresh session first passes the planning settings check ([ADR-3252](3252-phase-model-switch.md)) before it receives its prompt. This happens only when the prompt can be rebuilt: the session was started in this execution of the run (not inherited from an earlier claim), the run's earlier owner follow-up history is proven empty, and no earlier distinct owner text, answer or guidance (follow-ups, question answers, completion answers, worker steering, revision feedback, clarification answers, plan-missing guidance) was delivered earlier in this run's current execution (stricter than the lost session alone). An earlier text counts as re-carried only when the same input, by source kind and, for an owner follow-up, by its id, rides the refused turn again; two owner follow-ups with the same text are two instructions. The restart also fails closed when the interrupted-work context (the interrupted snapshot or interrupted-calls note) was delivered on an earlier turn or is missing from the refused turn, when the refused turn carries an owner-answered completion rework or a bare park-run answer, when the claim carries an owner-approved completion scope, and when the approved contract was superseded.
- **Hold.** A refusal that hit the pre-prompt settings check (confirmed by the barrier probe) and cannot be rebuilt keeps the existing planning-model hold, `phase_switch_unavailable`.
- **Original error.** Any other refusal the worker cannot rebuild returns the original error, so the run fails as it did before #5065.

No fresh query starts in either fail-closed case.

**Owner decision, 2026-12-10.** The owner (maintainer) approved that a confirmed resume refusal on a session inherited from an earlier claim (`ctx.sessionId` set) no longer restarts fresh. It returns the original failure, or keeps the phase-settings hold when the barrier probed it. This removes the earlier automatic recovery for that case on purpose; ordinary resumes that succeed are unaffected.

**Accepted boundaries.** Answers to `ask_user` questions and worker texts delivered in an earlier claim are not recoverable: the consumed-input history carries follow-up rows only. A session inherited from an earlier claim may hold such input, hence it fails closed. A failed read of that history also fails closed.

**Planning-model runs (exception, owner-approved).** On a run with separate planning settings ([ADR-3252](3252-phase-model-switch.md)) the resumed turn's pre-prompt `getSettings` check (in practice the plan turn's; the first implement turn is covered the same way) is rejected by the same refusal, which used to park the run on `phase_switch_unavailable`. On the first resumed turn after an applied switch the worker now treats a confirmed refusal as no verdict. The conditions and the unchanged general rule are in the amendment recorded in ADR-3252.

**Unchanged.** The fence, quiescence, apply route, epoch journal and hold semantics; the one-shot limit on the fresh session (still one fresh session, and only when its prompt is rebuildable); and the general rule that an unverified phase switch holds. Codex resume refusal is separate and untouched.

## Consequences

- A switch on an in-place worker costs a short quiescent window, not a release and a queue wait. Resume ids are kept.
- The settling and unsettled holds remain, now reached only when quiescence is unproven (D4) or, on v1 workers and retained flights, by the older path.
- The fence invariants are unchanged: every worker mutation is still predicated on `claim_generation` and an unreleased claim; the apply adds no new increment path.
- User docs: [docs/anthropic-token.md](../docs/anthropic-token.md#where-you-can-pick-it), [docs/run-pause.md](../docs/run-pause.md), [docs/cli.md](../docs/cli.md).

## m3b checklist

m3b removes the v1 release/reclaim path once the fleet cutoff passes. It is **not done**. This list is the audit at HEAD adf95ad06, from `git grep -n -F` over `api`, `agent`, `web`, `api/cmd/uzi` and `e2e` for `ReleaseCredentialSwitch`, `credential_switch_settling`, `credential_switch_unsettled`, `credential_switch_held`, `credential_switch_hold_settled`, `switchReleased` and `CredentialSwitchRetainedStop`, plus the switch writes of `claim_released_at`. `e2e` has no hit for any of them. Re-run the greps before starting m3b; they drift.

### Remove in m3b (the release path)

- **`ReleaseCredentialSwitch`** and its release write of `claim_released_at` (the statement sets `claim_released_at = now()`; it is the only switch write of that column, the other `claim_released_at` hits are the general claim fence and other parks, which stay):
  - Query and generated code: `api/internal/store/queries/runtime.sql`, `api/internal/store/runtime.sql.go`.
  - Service: `api/internal/workersvc/credential_switch.go` (`releaseCredentialSwitch`), `api/internal/workersvc/service.go` (the interface method and call sites), and comment references in `api/internal/workersvc/claim_assembly.go`, `credential_disabled.go`, `run_credential.go`.
  - Tests: `api/internal/workersvc/credential_switch_livedb_test.go`, `claim_resume_phase_test.go`, `semantic_plan_livedb_test.go`; `api/internal/handler/worker_input_receipts_livedb_test.go`, `worker_state_stale_claim_livedb_test.go`; `api/internal/store/plan_cross_check_admission_test.go`; fixture `api/internal/workersvc/testdata/task-checkpoint-legacy/legacy-ClaimRun.sql` (a frozen legacy copy of `ClaimRun`; review, do not blindly edit).
- **`switchReleased`** (the executor's "released" arm of `attemptCredentialSwitch` and its resume bookkeeping):
  - Source: `agent/src/executor.ts`, `agent/src/runner.ts`, `agent/src/sdk-executor.ts`.
  - Tests: `agent/test/runner-credential-switch.test.ts`, `sdk-executor-credential-switch.test.ts`, `sdk-executor-intent-usage.test.ts`, `sdk-executor-secret-gate.test.ts`, `sdk-executor.test.ts`, `runner-gate-revision.test.ts`, `runner-park-race.test.ts`, `issue-1742-finalize-record.test.ts`, `clone-attempt-paths.test.ts`.
- **`CredentialSwitchRetainedStop`** is shared; the class and its `disposition` stay. Decide by call site, all in `agent/src/runner.ts` (14 hits at HEAD; the executeClaim catch arm that handles every disposition stays). In the `attemptCredentialSwitch` hook:
  - Removed in m3b, because they follow `v1_release` and `enterCredentialSwitch`: `throw new CredentialSwitchRetainedStop("held")` after `outcome === "retained_held"`, and the bare `throw new CredentialSwitchRetainedStop()` after `outcome === "retained_stop"`.
  - KEPT, the in-place switch arms: `fence_held` (`inPlace.held ? "held" : "unconfirmed"`, so it still throws `unconfirmed`), `option_a` (`"uncertain"`) and `retained_stop` (the default `unconfirmed`).
  - Test file: `agent/test/runner-retained-switch-settlement.test.ts` (review per case; it covers both families).
- The v1 `credential_switch` release report on the wire (`agent/src/protocol.ts`, `agent/src/client.ts`, the handler and service state switch) and the D8 refusal that guards it.
- The v1 release docs text in `docs/anthropic-token.md`, `docs/run-pause.md` and `docs/cli.md` that describes release-then-reclaim as the way a running switch lands.

### KEPT in m3b

The two hold states are **distinct and never converted into each other or into a release**: `credential_switch_settling` (the worker is still finishing its own operations; Resume and set-token are refused while the holding worker is live and the same registration) and `credential_switch_unsettled` (the worker joined; processes were not proven stopped). Kept with them:

- **The predicates** (`CredentialSwitchHoldSettling` and the settling/unsettled clauses in resume, set-token, board and wait): `api/internal/store/queries/runtime.sql`, `runtime.sql.go`, `api/internal/workersvc/credential_switch.go`, `run_credential.go`, `service.go`, `dind_maintenance.go`; `api/internal/handler/resume.go`, `board.go`, `worker_protocol.go`; `api/internal/apitypes/run.go`.
- **The held report** `credential_switch_held` (D4): `agent/src/client.ts`, `agent/src/protocol.ts`, `agent/src/runner.ts`, `api/internal/handler/worker_protocol.go`, `api/internal/workersvc/credential_switch.go`, `service.go`.
- **The settled ack** `credential_switch_hold_settled`: `agent/src/client.ts`, `agent/src/protocol.ts`, `agent/src/runner.ts`, `api/internal/handler/worker_protocol.go`, `api/internal/workersvc/credential_switch.go`, `service.go`.
- **The hold-identity columns** `credential_switch_hold_op_id`, `_generation`, `_worker_id`, `_register_nonce` (migration `api/internal/store/migrations/00442_credential_switch_op_identity.sql`), which D8's replay admission reads.
- **CLI and web rendering**: `api/cmd/uzi/credential_switch_hold.go`; `web/src/lib/credentialSwitchHold.ts`, `runBadge.ts`, `overview.ts`, `apiTypes.ts`, `web/src/components/ui.tsx`, `web/src/pages/RunView.tsx`, `web/src/mocks/data/runs.ts`.
- **The agent skill and embedded docs**: `api/internal/uzicli/skill/SKILL.md`, `api/internal/uzidocs/embed/anthropic-token.md`, `cli.md`, `run-pause.md`, `run-recovery.md` (mirrors of `docs/`; regenerate with `task docs:sync`, never hand-edit).
- **Tests of the kept states**: `api/internal/workersvc/credential_switch_hold_livedb_test.go`, `credential_switch_apply_livedb_test.go`, `credential_switch_apply_negotiated_livedb_test.go`, `memory_park_settlement_livedb_test.go`; `api/internal/handler/resume_credential_switch_hold_livedb_test.go`, `worker_credential_switch_hold_ack_livedb_test.go`, `credential_switch_apply_routes_livedb_test.go`, `worker_hold_reason_test.go`; `api/internal/store/credential_switch_op_livedb_test.go`; `agent/test/fake-api.ts`, `runner-credential-switch-in-place.test.ts`, `runner-retained-switch-settlement.test.ts`, `runner-spend-limit-hold.test.ts`, `spend-limit-client.test.ts`, `client-credential-switch-apply.test.ts`; `web/src/components/LastRun.test.tsx`, `RunCredentialOverride.test.tsx`, `ui.test.tsx`, `web/src/lib/runBadge.test.ts`, `web/src/mocks/credentialSwitchHold.test.ts`, `web/src/pages/RunView.test.tsx`.

m3b is done only when the v1 release items are gone, the kept items above still pass, and a v1 worker (if any remains) is refused with a documented message rather than silently stranded.
