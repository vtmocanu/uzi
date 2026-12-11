# PRD #5028: Organization-funded Codex provider keys

**Issue**: #5028
**Umbrella**: #4319
**Priority / area**: High / security
**Status**: M1 merged in #5066. M2 merged in #5085. M3 merged in #5103 (`5f0411bf`, 2026-12-10) after exact-head CI passed. Hosted owner acceptance remains pending.
**Entry prerequisites**: #4540 M1 and M2 merged (organization-funded Claude keys, PR #4888). Owner order (2026-12-05): no milestone is dispatched before both #4322 M3 and #4900 (organization-funded Claude evals) have merged; each milestone re-anchors on `main` at dispatch.
**Disposition**: one milestone per gated run, no on-deck enrollment. Each PR is `non_closing` (`Refs #5028`). The issue closes when the owner acceptance rows pass.

## Problem and outcome

#4540 lets an admin fund one gateway key for explicitly granted users, but only on the Claude engine (#4540 "Out of scope": Codex operator keys; R7 "operator mode is Claude only"). The owner wants the same for Codex: organization-funded providers will mostly front local models, so the key carries no per-request vendor cost for the organization.

This PRD adds `operator_key` for Codex definitions, reusing #4540's custody, grants, frozen binding, claim fences and revocation unchanged. The secrets tables, credential modes and grant model are reused. M2 adds the organization-provider capability. M3 adds the eval output-guard capability and its optional claim bit. See the [Decision Log](#decision-log).

Examples:

1. An admin creates a Codex definition (Responses, Bearer) in organization-funded mode, acknowledges recipient trust, sets the key and tests it. Until M2 no user can see, select or bind it.
2. In M2 the admin grants B. B selects it as the Codex source; B's Codex issue and task runs, successors, Codex judge and Codex cross-check checker receive `claim.secrets.provider.credential` in the same wire shape as a personal Codex key. C gets the opaque 404 an unknown id gets.
3. Revoke, rotate, disable, destination removal, retirement and source switches behave exactly as for organization-funded Claude (#4540 R9-R11): next-claim revocation, `provider_not_granted` / `provider_binding_stale`, and no vendor Codex or personal-key fallback. Retirement stops fresh freezes; existing frozen runs and inheriting successors retain authority while their grant, key and destination pass. Switching sources leaves their binding intact.
4. In M3 B creates an eval whose Codex candidate or Codex reviewer uses the definition (the #4900 design, widened to Codex).

## Owner decisions and residuals

- **D1 (owner, 2026-12-05): scope.** Add organization funding where Codex already takes custom providers, so an organization-funded Codex source reaches exactly the run kinds a personal Codex provider reaches today, minus chat and jobs: `issue`, `task`, `prompt`, `self_improve`, `ci_fix`, `mr_rework` and other successors (generic freeze and inheritance, `harness_resolver.go`), `judge` (`freezeProviderJudge`), `cross_check` (as checker via `checkerLaneDecision`, and a Codex lead beside a Claude checker), and in M3 `eval_trial` and `eval_grade`. `eval_holdout` never carries a credential. Codex chat and Codex jobs (including isolated site-list jobs) stay unsupported for every key type, as today: provider-bound Codex chat and jobs are refused at claim (`claim_assembly.go` `errProviderLaneClaimRefused`), Codex jobs are refused at create while any provider source is selected (`harness_resolver.go`), while Claude organization-funded chat is supported (`chat.go`). As today, selecting any Codex source also blocks the user's vendor Codex jobs; recipients will meet that rule, so the docs state it. Full parity (custom providers in Codex chat and jobs for all three key types) is a separate, later design.
- **D2 (owner, 2026-12-05): the redirect and forwarding residual is accepted for Codex organization keys.** The API probes refuse redirects and the exact-base-URL allowlist fixes where requests start, but the pinned Codex runtime may forward request bodies, and depending on redirect handling the Bearer key, beyond the allowlisted gateway. The earlier acceptance for personal and shared Codex keys (`prds/done/4323-codex-compatible-providers.md`) and #4540 D6 (Claude organization keys) did not cover an organization key on Codex; this decision does, for every lane in D1 including eval datasets and judge traces. #4496 would remove the residual; it stays parked.
- **D3: #4540 D4 and D9 carry over.** Recipients and code in their runs can copy the key; revocation does not take a copy back (rotate at the gateway, per-key spend limits). D9 (delegated job authority) has no Codex consumer here, since Codex jobs stay out of scope.
- **D4: M2 leaves the wire shape unchanged and adds one worker capability for organization-funded Codex claims.** Mode, custody id and key generation stay server-only (`ClaimProviderBinding` `json:"-"`, `provider_claim.go`); the worker sees the existing Codex provider shape and managed-auth launch. But "no new capability" is unsafe: `codex_provider_checker_v1` shipped (#4785, first tag `v0.87.0-rc.29`) before the fail-closed key screening and key-shape refusal (#4947, first tag `v0.87.0-rc.34`; `docs/providers.md`, `docs/cross-check.md`), and code-stage checker findings are published to the merge request, so an older worker could leak a reconstructed organization key to repo readers who are not recipients. #4540 had no such gap because `claude_provider_checker_v1` landed with the screening. So M2 adds `codex_provider_operator_v1`, advertised only by workers carrying the #4947 screening, and requires it, **mode-conditionally**, for every claim of a Codex run whose binding is `operator_key`, on every lane (runs, judge, checker; M3 eval trial and grade): in the ClaimRun SQL, the placement clauses and `workerSupportsProvider` (`provider_claim.go`). Personal and shared per-user Codex keys are unchanged. Without such a worker a plan-stage operator checker times out to the human gate and a code-stage one is unavailable, as for a missing checker capability today; other lanes wait in the queue. The term is Codex-specific and written so per-user-key and Claude paths keep today's predicate: it lives inside each site's Codex branch (`engine = 'codex' AND (model_provider_key_mode IS DISTINCT FROM 'operator_key' OR '<cap>' = ANY(caps))`, and the Go equivalent). M2 pins a Claude organization-funded control: Claude operator claims stay eligible on workers without the new capability. Sites (anchors at `b7004dac5`, re-verify at dispatch):
  - **Required, safety fences** (without the term an organization key reaches an unscreened worker): `runtime.sql` `ClaimRun`, both arms; `code_cross_check.sql` `CreateCodeCrossCheckChild` (checks the lead's worker; reads the child's mode parameter); `workerSupportsProvider` (`provider_claim.go`) gains a mode argument, and all its callers pass it: `claim_assembly.go`, `provider_claim.go`, `code_cross_check.go` (creation time: the mode comes from `resolved.ProviderSource.Operator`), `eval_grade_claim.go`, `hibernation_wake.go` (two sites), `health.go`.
  - **Required, placement:** `fn_placement_admitting_workers` (latest body in `00594_placement_claude_provider_checker_capability.sql`; called from `hibernation.sql` and `runtime.sql`) via a new M2 migration (`CREATE OR REPLACE FUNCTION` of its one signature; Down restores the 00594 body).
  - **Required, M3:** M3 adds mode-aware overloads of `fn_eval_grade_protocol_admits` (00571) and `fn_eval_grade_run_protocol_admits` (00572). The overloads add the organization Codex eval capability rule while retaining the existing signatures for older API images. Pass the frozen mode in: `eval_grading.sql` `GetClaimedEvalGrade`, `hibernation.sql` (7 sites), `hosted_workers.sql` (2 sites), and the `runtime.sql` claim (`ClaimRun`), count (`CountOnlineWorkersClaimableForRun`, `CountOnlineWorkersSatisfyingProvider`), placement-demand and saturation sites.
  - **Kept consistent with the claim fence** (otherwise runs strand or workers leak): `CountOnlineWorkersClaimableForRun` and `ListSaturationQueuedRunsForEphemeral` (`runtime.sql`), `LockReapableEphemeralWorkers` and `DeleteLockedEphemeralWorkers` (`hosted_workers.sql`), `ListStaleHibernationWakes` (`hibernation.sql`), and `CountOnlineWorkersSatisfyingProvider` (`runtime.sql`), which provider-bound queued health calls (`health.go`) and which needs the mode so health names the missing capability.
- **Advertising and rollout.** The worker advertises the capability under the Codex harness gate next to `codex_provider_v1` (`agent/src/worker.ts`), not in the `crossCheckSlots > 0` block where `codex_provider_checker_v1` sits, so slot-less workers still take organization-funded runs and judges. The API's capability vocabulary and order (`api/internal/capability/capability.go`) gain the constant, since `FilterProtocol` drops unknown names. API first: organization-funded Codex work waits until the worker pin rolls, and run health names the missing capability. Worker first: the capability is filtered until the API knows it, and takes effect when the upgraded worker refreshes its capability report on heartbeat after the API upgrade.
- **Admin warning.** The existing `acknowledge_recipient_trust` warning is extended to Codex definitions and names D2's Codex-specific forwarding residual.

## Current seams (to re-verify at dispatch)

At the pre-M1 design baseline, the Claude-only restrictions were explicit and few; the rest of #4540 was engine-neutral:

| Site | Today | Change |
|---|---|---|
| `00551_model_providers_operator_mode.sql` `model_providers_operator_engine_check` | operator mode requires `engine = 'claude'` | M1 drops it (new migration; Down refuses while a Codex operator definition exists) |
| `handler/providers_admin.go` create; `model_providers.sql` operator insert | Codex + operator → 400; insert hard-codes Claude | M1 accepts Codex with the acknowledgment; insert takes the engine |
| `handler/providers_admin_probe.go` admin Test | validates as Claude, Claude probe model | M1 selects the definition's engine and reuses the user Test's Responses probe (`api/internal/providers/probe.go`); redirects still refused |
| `model_providers.sql` `LockSelectedProviderForFreeze`, `GetUserProviderSource`, `SetUserProviderSource` (Codex part) | exclude or ignore Codex operator rows | M2: identity-only freeze lock; full Codex arm of the source reader; grant-aware select (R2) |
| `workersvc/provider_source.go` `EvaluateProviderSource` | explicit non-Claude operator refusal | M2 removes it for Codex |
| `workersvc/provider_claim.go` `frozenOperatorKey` | `run.Harness != harnessClaude` → not an operator binding | M2 admits Codex; all tuple, identity, grant and destination checks unchanged |
| `web/src/pages/AdminSharedProviders.tsx`, mocks, `docs/providers.md` | organization mode offered for Claude only | M1 offers it for Codex (Responses/Bearer only) |
| evals (after #4900): candidate CHECK pinning `operator_key` to `harness = 'claude'`, Claude-only operator arms in `evalsvc` and `AdmitEvalTrial` | Codex operator selection → today's 404 | M3 widens to Codex |

Also changed (M2): the statement classifier `api/internal/store/model_provider_visibility_sql_test.go` pins "the Codex part keeps the per-user-key rule" (`codexFrom`); M2 makes the Codex arms grant-aware there, reclassifies the freeze lock as identity-only for both engines and re-pins the grant callers. `GetOperatorProviderForTest` and its generated row gain `p.engine` (M1).

Unchanged and reused: custody (`00553`), grants (`00577`), the runs mode CHECK (`00579`/`00580`, already engine-neutral), the operator SQL twins (identity reads with no engine predicate), `lockedOperatorRefusal`, the redaction and pre-push key scans (keyed on the delivered credential, mode-blind), and `LockModelProviderForShare`, which stays per-user-key only on purpose.

## Design

### R1. Catalogue, custody and admin Test (M1)

- New migration replaces `model_providers_operator_engine_check` by nothing (drop). Down: `LOCK TABLE model_providers IN ACCESS EXCLUSIVE MODE`, refuse while any `operator_key` row has `engine = 'codex'`, then restore the check (validated).
- Admin create accepts `engine = 'codex'` with `credential_mode = 'operator_key'` only for the Codex profile uzi already supports (Responses API, Bearer); the acknowledgment is required and audited as for Claude.
- Admin Test uses the captured definition's immutable engine (`GetOperatorProviderForTest` gains `p.engine`) for profile validation and the probe (Codex probe model `models["default"]`, as the user Test does), with the existing pre-dial and evidence rechecks, timeout, no redirects and plaintext zeroing. The D38 key-shape advisory applies as for Claude.
- **M1 fence (normative):** after M1 no recipient path can see, select, freeze or claim a Codex operator definition. A new definition has no grant, and the existing Codex arms of `SetUserProviderSource`, `GetUserProviderSource` and `LockSelectedProviderForFreeze`, `EvaluateProviderSource`, `frozenOperatorKey` and evalsvc's `LockModelProviderForShare` already refuse it. The recipient readers (`ListVisibleProviders`, `GetVisibleProviderForUse`, `LockProviderForSelect`, `ListRunProviderNames`) admit a granted operator row of either engine. M1 therefore adds a read fence: the grant-aware operator branch of those readers (and every other recipient reader with that branch, per the `model_provider_visibility_sql_test.go` classification) gains `AND p.engine = 'claude'`, so a Codex operator row stays invisible even with a grant row present. Defence in depth, M1 also blocks the only way to create a grant: the named-grant writer and all-users enablement refuse a Codex operator definition with 409 `codex_operator_grants_unavailable`. Both read the engine from the row `LockSharedModelProviderForEdit` locks. Revoke and all-users disable stay available. M1 tests, for a recipient with a named grant and, separately, with all-users seeded directly in the database (bypassing the blocked writers), and with both grant writers refused: list succeeds and omits the definition; direct get and select return the opaque 404; `ListRunProviderNames` does not name it; a selection row seeded directly in the database is refused at freeze and claim; and (after #4900) explicit-id eval candidate and reviewer requests return the opaque 404. These are the M1 fence tests. Codex organization-funded eval bindings stay closed through M2 and open only in M3. M2 lifts the reader engine term and the writer block together with the source and claim changes.
- Web: the admin form offers organization mode for Codex, keeps resetting the acknowledgment on engine change, and shows the D2 warning. CLI admin provider reads need no change beyond fixtures.

### R2. Recipients: selection, freeze and claims (M2)

- The three SQL seams change differently (re-verify at dispatch):
  - `LockSelectedProviderForFreeze`: widen its Codex mode admission while keeping the engine, id, scope and `FOR SHARE` checks: an identity lock with no grant predicate, as #4540 R6 does for Claude. Grant and custody are read separately under READ COMMITTED (`provider_source.go`). Test: a revoke that commits first still lets the freeze lock the definition and is refused `not_granted`, not read as a missing definition.
  - `GetUserProviderSource`, Codex arm: mirror the Claude arm in full: the grant-aware branch, the denial join (`not_granted`, D11 detail), the custody join, the `credential_mode` projection, and `credential_mode IS DISTINCT FROM 'operator_key'` on the per-user key join.
  - `SetUserProviderSource`, Codex branch: the #4540 R5 (a) grant-aware predicate (named grant or all-users). After M2 its two arms may collapse to `p.engine = @engine` (optional).
  - Opaque 404 for ungranted callers and the stale-selection-does-no-work rule are kept. Recipient key PUT/PATCH/DELETE/Test stay refused on operator rows (`LockModelProviderForShare` unchanged).
- `EvaluateProviderSource` judges a Codex operator source with the Codex profile rules (Responses, Bearer, model map, allowlist); unusable is distinct from unset; never a vendor fallback.
- `frozenOperatorKey` admits `harnessCodex`. Freeze (`freezeProviderSource`), inheritance (`inheritProviderBinding`), park and hold reevaluation (`provider_claim.go`, `credential_disabled.sql` grant hold writers) are exercised for Codex.
- Lanes: Codex issue/task leads and successors (generic claim and finisher); Codex judge (#4574 M1 path, terminal provider refusal); Codex cross-check checker and a Codex organization-funded lead beside a Claude checker (#4574 M2 / #4322 M2 paths, lead-first settlement, D24/D25 same-model guard, D33 sinks, D38 shape refusal). An opposite-engine vendor checker remains its own authorized path, never a fallback for a refused provider checker.
- Codex chat and jobs keep their refusals; tests pin that a Codex operator selection does not open them.
- Until M3, an eval with a Codex candidate under a selected Codex organization source is the opaque 404 (`evalsvc/credential.go`), with no vendor fallback (M2 test).
- Adjacent policies: organization-funded bindings stay outside #4202's native Codex account switch (`runs_model_provider_exclusive_check` already keeps provider-bound runs out); if #3068's provider safety-policy refusal recovery (`policy_resume.go` / `policy_hold.go`) reaches provider-bound Codex runs, it keeps the frozen operator authority and the grant rechecks and never substitutes a personal or vendor credential (tests pin both).
- Worker runtime: no agent change beyond advertising the D4 capability. The key enters through the managed login RPC (`account/login/start`, `agent/src/codex/appserver-auth.ts`), never the launch environment or the generated `config.toml`; managed login may write `auth.json` inside the private per-root `CODEX_HOME`. The worker never sees the key mode, so the #4323 canaries already pin auth-state exclusion from the session subset and recovery packaging (`agent/test/codex-provider-session-canary.test.ts`, `agent/test/codex-session-state.test.ts`); M2 cites them and keeps them green. Teardown is qualified, not absolute: the root, including `auth.json`, is removed only after process disposal is proven and filesystem cleanup succeeds (`agent/src/codex/launcher.ts`); when either is unproven the root can retain `auth.json`, the existing documented residual, now with organization spend authority. M2 pins removal after proven disposal and successful cleanup. That auth-file exclusion is separate from the residual for key content echoed into transcripts (R4). Wire compatibility is pinned mechanically: a Go test that the marshalled `secrets.provider` object of an operator Codex binding has exactly the keys of a `user_key` binding. Any runtime change found necessary is a material plan change.

### R3. Codex evals (M3, after #4900)

Reuse #4900's mode-aware design for candidate and reviewer freeze, trial admission in the admitting transaction, `checkEvalProviderClaim`, reviewer pin mode and the grader-input fence. Admit Codex in the candidate CHECK (`NOT VALID`, followed by validation), in `freezeCandidate`, `freezeReviewer`, `validateFrozenCredential` and `AdmitEvalTrial`, and at the grade claim and input fence. A mixed-engine eval can bind a Codex organization provider independently as candidate, lead reviewer or cross reviewer.

Require both `codex_provider_operator_v1` and `codex_provider_operator_eval_v1` on a worker claiming a Codex organization-funded trial or grade, in addition to the applicable provider and eval requirements. Before delivery the API rejects D38 numeric-only or JSON-structural keys for these claims. Admin save and Test stay available. Send `organization_output_guard_required: true` only for these trial and grade claims. The worker installs the guard before using the credential. Mode, custody ID and key revision stay server-only. See the [owner decisions](#decision-log).

### R4. Redaction, audit, docs

- The custody ID stays on the server. The existing mode-blind protections apply to supported key forms in logs, usage, judge advice, checker verdicts and eval artifacts. The forge publication key scan remains in place. M3 adds a fail-closed output guard for organization-funded Codex eval claims, including worker logs and the API JSON sinks. Marked trial output stays in memory on the worker, with no spill or terminal replay. The documented residual stays: content echoing the key into a private recovery archive is not scanned (`docs/providers.md`), and with an organization key its blast radius is the organization's spend authority; the forge publication scan is a separate protection, not a cover for it.
- `docs/providers.md`: organization-funded keys on both engines, the D1 lane list, D2 and D3, the D4 worker floor, admin steps. Stale "Claude only" wording is corrected in `ARCHITECTURE.md`, `docs/cross-check.md`, `web/src/components/Providers.tsx`, `web/src/lib/apiTypes.ts`, and the comments in `provider_source.go`, `provider_claim.go` (`frozenOperatorKey`) and `model_providers.sql`; the mock Codex source refusal (`web/src/mocks/mockApi/providers.ts`) moves in M2. ADR-4324 amended (or a new ADR if a seam changes). `specs/human.md` AI-synced. `task docs:sync`.

### R5. Migrations and rollback

Each migration is additive with a guarded Down, and each milestone documents a stopped-API image-rollback procedure with exact read-only SQL, as #4900 does:
- M1: drain or cancel affected work, stop the API, check the primary for Codex organization-funded definitions, and pin the older chart and image before restoring replicas. See the [stopped-API rollback procedure](../docs/providers.md#before-rolling-back-an-image-codex-organization-keys). M2 adds the placement-function migration with a Down restoring the previous body. M3 adds mode-aware grading protocol overloads, with a Down removing them and retaining the older signatures.
- Past M3, the check blocks on a Codex `operator_key` eval candidate, lead reviewer or cross reviewer pin, and on nonterminal Codex organization-funded `eval_trial` and `eval_grade` runs. The three eval pin rows return the eval UUID in the appended fifth column, `eval_id`, and NULL in `run_id`. Both M3 Downs lock `evals` then `eval_candidates` and refuse on any of the three exact role matches. The stopped-API check also sees orphaned runs.
- Past M2, the check also blocks on Codex organization-funded selections and the remaining nonterminal Codex organization-funded runs. Past M1, it also blocks on Codex organization-funded definitions, as does the M1 Down.

Draft migration numbers renumber at landing.

## Out of scope

- Codex chat and Codex jobs (including isolated site-list jobs) for any key type (D1).
- A server-side proxy keeping the key off workers (#50) and a redirect-free transport (#4496).
- Per-user spend limits or budgets for organization keys.

## Milestones

### M1: An admin stages and tests a Codex organization key that no user can reach
Migration, admin create, admin Test, web admin form, docs for admins. Acceptance: LiveDB and handler tests for create (with and without acknowledgment), the grant-writer block (named grant and all-users refused, revoke allowed), opaque list/get/select with a DB-seeded grant, Test (success, redirect refused, wrong auth style refused), migration up/down/up with the Down refusing on a Codex operator row; the M1 fence tests above; web form test for the Codex option and warning; red on current `main` for create.

**M1 API evidence (2026-12-07).** Focused LiveDB runs recorded a failure with
the relevant guard removed and a pass with it restored for each of the six
fences: `ListVisibleProviders`, `GetVisibleProviderForUse`,
`LockProviderForSelect`, `ListRunProviderNames`, `AdminPutProviderGrant` and
`AdminPutProviderAllUsers`. The four reader tests exercised both seeded named
grants and seeded all-users access. `TestCodexOperatorAdminCreateLiveDB`
failed on the pre-M1 API at its Claude-only create rejection and passed on
the staged API, including the acknowledgment, auth and protocol refusals.
Focused web coverage passed for the setup, acknowledgment and recipient controls
in unit tests and Chromium at 390px. PR CI and hosted acceptance remain pending.

### M2: Granted recipients use it on Codex runs, judge and cross-check
Selection, freeze, claims, holds, lanes in R2; the M1 grant-writer block lifted. Acceptance: LiveDB tests per enabled run kind (D1 enumeration) for named grant and all-users; ungranted opaque 404; revoke before assembly (no open), after the open before the final fence (one open, nothing delivered), after delivery (kept); rotate, disable, destination removal, retirement, source switch after creation; successor and reclaim; a custody id never read as a `user_secrets` row; Codex chat and job refusals pinned; the D4 worker floor (a worker with only the rc.29-rc.33 capability set is neither placed nor able to claim an organization-funded Codex run, judge or checker; the plan-stage checker times out to the human gate and the code-stage one is unavailable; an upgraded worker claims it; personal-key Codex claims unchanged); the wire-key equality test; key absence in Codex lane outputs; red on current `main` at the first refusing seam.

**M2 evidence (2026-12-09).** The implementation run was cancelled after repeated worker memory-pressure
holds. Before cancellation it reported focused LiveDB passes for the capability and recipient units
and red results on the planned guard mutations, including independent removal of each of the four
recipient read fences. The recovered commits include tests for the claim and lane behavior, wire
shape and web recipient controls. The local finish added the runtime documentation and exercised
the documented rollback query on LiveDB. The intact query reported all expected blockers, and
changing its run predicate to Claude failed the queued Codex run assertion. M2 merged in #5085. Exact-head full race and LiveDB sweep results remain unverified in this record.
Hosted owner acceptance is pending.

### M3: Codex evals on organization-funded providers
R3. Acceptance includes both capabilities on organization-funded Codex trial and grade claims,
D38 refusal with admin save and Test still available, the optional wire bit and its guarded sinks,
and the memory-only marked trial path with committed-prefix settlement. Exercise #4900's acceptance
list with a Codex candidate and Codex reviewers, including both mixed-engine reviewer orders. The
M3 Downs must refuse on each exact match for a candidate, lead pin or cross pin, and the documented
stopped-API check must report each case and surviving nonterminal eval runs.

**M3 evidence (2026-12-10).** Focused PostgreSQL checks exercised the capability pair,
claim-marker and D38 refusals, both mixed reviewer assignments, revocation before grader input,
and grade report encoding. Both downgrade guards refused after a concurrent reviewer-pin write
committed, and the documented rollback query identified the expected blockers. The affected Go
packages passed with the race detector. The health comparison uses the same per-run eligibility
query with only the eval screening capability supplied. Focused cases exercised both pairwise
orders and preservation of the committed message prefix after wall expiry or worker loss,
including a write whose HTTP reply was lost. A Node worker used an actual claim to exercise
the result and usage fences through the PostgreSQL-backed API. The unsafe fixture reached
neither route. Accepted bare and wrapped grades appeared in the public report with usage.
The joined proof runs in the existing Node-enabled CI lane. Removing either final output fence
in an isolated export failed the refusal assertion. A child process stopped during a delivery
outage left no replayable segment on the guarded lane. The three per-user key-shape controls
retained their segments and attempted replay.
On the pre-M3 base, the new admission regression returned 404 for a granted Codex definition.
Removing the marker, D38 refusal or SQL capability gate in isolated exports failed the
corresponding claim and eligibility assertions. The required `task test:codex-m4` check failed in the same
Docker prerequisite layer on the implementation and the base. Remaining in-run validation,
exact-head PR CI and hosted owner acceptance are pending.

The repair pass exercised the Codex trial and grader authority fences on PostgreSQL, including
admission, progression, claim delivery and grader input. The contended trial reclaimed on the
original worker at its original wall, with a separate started-trial refusal. The actual HTTP
trial claim emitted the marker only for a Codex organization binding. Pairwise grade claims
refused both D38 key shapes and admitted an eligible control. The lead-config reporter tests
used a stub transport to check budget drops, truncation rows, drain completion and delivery
failures. The separate worker client tests exercised screening of serialized lead-config bodies.

### Owner acceptance (outside the milestones)
Hosted, on a real gateway fronting a local model: an admin creates and tests a Codex organization key; a granted user runs a Codex issue run, a Codex judge and a Codex checker on it; a revoke stops the next claim; an ungranted user sees nothing; restricted worker egress still reaches the gateway; after M3, a Codex organization-funded eval trial and grade, with a revoke before grader input refused at the input fence (`evalsvc/grade_result.go`).

Hosted grant, recipient run, judge, checker and revoke checks wait for #4770 M1 or an owner revision of
#4540 D31. Until then, keep every hosted organization-funded definition without named grants and with
**All users** off. Admin create, Test and capability checks can proceed. Check the ungranted user's
opaque 404 with **All users** off and test **All users** separately.

### In-run boundary
Per CLAUDE.md "Run economy": API/web focused checks and LiveDB focused runs in-run; `full agent suite: exact-head PR CI` and the LiveDB producers as landing obligations. No `.github/workflows/**` change.

## Decision Log

- D1-D4 above (2026-12-05). v2: D4 changed from "no new capability" to one mode-conditional capability (dual architecture review: older checker workers lack the #4947 screening); the M1 fence keeps the reader engine term (opacity even with a seeded grant) plus the grant-writer block; the opus reviewer's simplification to the writer block alone was declined by lead and buddy as defence in depth for a security fence.

- **M2 decision record (2026-12-09).** Claude organization-funded chat already works. Chat uses the
  Claude harness and Codex chat remains outside scope. Worker-first rollout uses heartbeat protocol
  refresh after the API upgrade. The capability-specific health reason names the missing worker
  capability only when removing that requirement would admit a worker. An old ephemeral image can
  be provisioned and reaped repeatedly until the image is updated.
- The freeze lock is identity-only on both engines. Scope checks and composite foreign keys enforce
  ownership boundaries, and a separate read under the lock decides the grant and custody. Retirement
  and changes to account selection preserve frozen authority for existing runs and inheriting
  successors. Fresh freezes follow the lane's current source and refusal rules.
- Codex recipient writes retain M1's completion path, preserving another card's draft and refreshing
  the first grant page to discard stale pagination. Claude's existing completion behavior stays in
  place. A Claude-harness eval candidate naming a granted, usable Codex organization definition
  returns a harness-mismatch 400 and freezes no binding. Codex organization-funded evals stay closed.
- The [Codex rollback check](../docs/providers.md#before-rolling-back-an-image-codex-organization-keys)
  distinguishes definitions that block rollback past M1 from selections and nonterminal runs that
  block rollback past M2. Hosted recipient access follows #4540 D31 even though M2 lifts the
  server-side grant-writer fence.

- **M3 owner decisions (2026-12-10).**
  - **Scope and worker floor.** Widen #4900's behavior to Codex candidates and both named reviewer
    roles, including single and pairwise grades and mixed-engine reviewer pairs. Require
    `codex_provider_operator_v1` and `codex_provider_operator_eval_v1` on the same worker in addition
    to the standard eval and provider capabilities. Apply the same rule to claim, placement,
    health, wake and reap. Per-user eval and Claude behavior stay in place.
  - **Key shape and wire contract.** Apply the D38 numeric-only and JSON structural exclusions
    at the organization-funded Codex eval claim boundary. Saving and admin Test remain available.
    The optional top-level `organization_output_guard_required` bit is set to `true` for these
    claims and omitted elsewhere. The worker installs the guard before using the credential.
    The claim carries the existing provider payload, with key mode, custody ID and key revision
    kept on the API side.
  - **Failure and durability.** Screen the actual outbound payload and refuse output that
    cannot be screened safely. Marked trials use memory-only buffering, with no message spill or
    terminal journal. For a refusal or transport failure, retain the API's committed prefix,
    including an accepted write with a lost reply. Unsaved output can be lost. Leave an ambiguous
    artifact upload to API reconciliation. A trial that remains claimed settles as `wall_exceeded`
    at expiry, or as infrastructure failure `worker_lost` if its worker goes stale or re-registers
    before expiry. A trial released before delivery under the existing reclaim rule keeps the
    original wall and is unaffected by its former worker's loss or re-registration.
  - **Rollback and accepted boundaries.** In the stopped-API procedure, retain the existing
    four columns and blocker names, and append UUID `eval_id` for the separate Codex candidate,
    lead reviewer and cross reviewer cases. The older rows carry NULL `eval_id`, and the three
    eval pin rows carry NULL `run_id`. Apply each milestone's rollback boundary to its own target.
    The accepted Claude boundaries and Codex D2 and D3 risks stand. The hosted grant hold under
    #4540 D31 stays in effect, including for Codex evals.
- 2026-12-11 (owner): the Claude organization-funded grading gap found in M3 review (no D38 refusal, no fail-closed serialized-body screen) is accepted as a residual under #4540 D4 and #5028 D3 rather than extended to Claude; recorded in ADR-4324 ("Accepted residual: Claude organization-funded grading") and `docs/providers.md`. Revisit if a reader who is not a granted recipient gains access to stored grades, usage rows or worker logs.
