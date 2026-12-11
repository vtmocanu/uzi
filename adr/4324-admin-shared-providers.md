# ADR-4324: Admin-shared provider definitions with per-user keys (Claude and Codex engines)

**Status**: Accepted (PRD #4324, issue #4324). Delivered 2026-11-23 for the Claude engine with `per_user_key` custody only; amended for #4633 (2026-11-25) to admit the Codex engine, see [the amendment](#amended-for-4633-2026-11-25). Hosted acceptance of the Codex amendment is likewise owner acceptance, not verified here. Hosted acceptance is a separate maintainer-owned issue, not verified by this delivery. Amended for #4540 M1 (2026-11-27, staged organization keys) and M2 (2026-11-29, explicit recipients and next-claim revocation), see [the M2 amendment](#amended-for-4540-m2-2026-11-29); hosted acceptance of both is owner acceptance (#4770), not verified here. Amended for #4900 (2026-12-05, organization-funded Claude providers for evals), see [the #4900 amendment](#amended-for-4900-2026-12-05); #4900 needs no hosted acceptance beyond exact-head CI. Amended for [#5028 M1](#amended-for-5028-m1-2026-12-07) to stage Codex organization keys. Amended for [#5028 M2](#amended-for-5028-m2-2026-12-09) to enable granted Codex recipients. Amended for [#5028 M3](#amended-for-5028-m3-2026-12-10) to cover evals.
**Date**: 2026-11-23
**Deciders**: the maintainer + agent team; the owner decisions of 2026-11-20 (the per-user-key split, the accepted redirect residual) and 2026-11-23 (the image-only rollback stance, deleting the owner-only Claude source twins) are in the PRD Decision Log.
**Related**: [PRD #4324](../prds/done/4324-admin-shared-providers.md) (Decision Log D1-D11 and the delivery entries), [ADR-4320](4320-custom-model-providers.md) (the provider core, the owner-only model this extends), umbrella #4319.

## Decision (summary)

An admin defines a Claude or Codex gateway once: a name, a base URL, an auth style and a model map. Every user then sees it next to their own providers, attaches **their own key** to it, tests it, and selects it as their Claude or Codex source (matching the definition's engine). Through uzi's admin UI and API the admin never holds, sees or can repoint anyone's key; whoever operates the gateway, the admin included if they run it, receives each key sent to it. User-owned providers are unchanged.

Shipped: the admin catalogue (`/api/admin/providers`, the Admin **Shared providers** page, read-only `uzi admin provider list|get`), the shared visibility rule, the composite scope foreign keys, per-user Test evidence, the shared-aware freeze, select and key fences, and the user-facing disclosure.

Not shipped:

- **Operator-key custody** (organization-funded keys, recipient grants, spend caps, a proxy): a separate child, #4540, blocked by this one. `credential_mode` admits only `per_user_key`.
- **Admin-shared Codex definitions**: shipped later by #4633, see [the amendment](#amended-for-4633-2026-11-25). The original delivery was Claude only in the schema and the handlers.
- Hosted acceptance of this feature (personal-data upgrade, key attachment and Test isolation across recipients on the hosted tier) is owner acceptance, pending. It is not verified here.
- The terms-of-use recheck from umbrella #4319 stays a maintainer obligation. Nothing in this delivery performs or replaces it.

## Context

[ADR-4320](4320-custom-model-providers.md) made every provider owner-bound: the owner id was in the composite foreign keys, in every query and in the key's vault identity, so one user's provider was invisible to every other user. That is the right default for a user-defined gateway, and the wrong shape for an operator who wants to publish one vetted gateway to everyone without collecting keys. Reusing the provider objects and revisions, rather than adding a second catalogue, keeps the frozen-binding, retire-versus-revoke and probe machinery unchanged.

## Decisions

### D1. Visibility: a user sees their own definitions and the shared per-user-key ones

A shared definition is a `model_providers` row with `owner_user_id IS NULL` and `credential_mode = 'per_user_key'`. The recipient predicate is one exact expression, repeated in every recipient read:

```sql
(p.owner_user_id = @user OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
```

It is used by the visible list and get (`ListVisibleProviders`, `GetVisibleProviderForUse`), key insert and lock, Test, source selection, the freeze and inherit reads, claim rechecks, hold promotion and run-provider names. The mode check is on every shared reader, so a later credential mode (#4540) cannot be admitted by accident. Owner mutation paths (rename, retire, delete, prune, count, the owner edit's pre-read) stay `owner_user_id = @caller`, so an owner route cannot reach a shared definition, an admin included: a rename-only PATCH on a shared id is a 404 before any write. Shared definitions are mutated only through dedicated admin queries scoped to `owner_user_id IS NULL`.

The legacy owner-only Claude source readers and writers (`GetUserClaudeProviderSource`, `SetUserClaudeProviderSource`, the `claudeProviderSource` fallback) were deleted, so one source reader and one writer remain and no owner-only recipient twin can silently ignore a shared selection. `store/model_provider_visibility_sql_test.go` classifies every provider query as owner-arm, visibility-predicate, identity-only (a named query keyed by exact ids, e.g. the evidence key lock) or a named shared-admin exception.

### D2. Personal key custody

Each recipient's key is the recipient's own sealed `anthropic_compatible_key` row, with the existing `(user, kind)` AAD, inserted under that user's secret-mutation lock. The admin routes carry no key and no per-user result: admin reads show only a selected-user count and an attached-key count. A recipient's key insert and source update use the shared visibility arm but write only rows the caller owns, so no recipient query accepts another user's vault identity. The admin cannot see, rotate or repoint a user's key, and a user cannot see another user's key or Test evidence.

### D3. The composite scope foreign keys

A NULL owner cannot be a foreign key parent, so each definition carries a derived `scope_owner_id`: the owner's id for a personal definition, the nil UUID (`00000000-0000-0000-0000-000000000000`) for a shared one. `UNIQUE (scope_owner_id, id)` is the parent key (`model_providers_scope_owner_id_key`). The references:

- `user_secrets (provider_scope_id, provider_id)` -> `model_providers (scope_owner_id, id)`, `ON DELETE CASCADE` (00527).
- `users (claude_provider_scope_id, claude_provider_id)` -> `model_providers (scope_owner_id, id)`, `ON DELETE RESTRICT` (00528).

CHECKs keep the pair honest and the scopes closed:

| CHECK | Rule |
|---|---|
| `model_providers_shared_mode_check` | `(owner_user_id IS NULL) = (credential_mode IS NOT NULL)` |
| `model_providers_credential_mode_check` | `credential_mode IN ('per_user_key', 'operator_key')` (migration 00551 model_providers_operator_mode widened it from `('per_user_key')` for #4540 M1) |
| `model_providers_shared_engine_check` | `owner_user_id IS NOT NULL OR engine IN ('claude', 'codex')` (Claude only until #4633 widened it, migration 00536 model_providers_shared_codex_engine) |
| `model_providers_scope_owner_check` | `scope_owner_id = COALESCE(owner_user_id, nil)`, never NULL |
| `model_providers_owner_not_nil_check` | no personal owner is the nil UUID |
| `user_secrets_provider_scope_check` | id and scope both NULL, or both set with scope = the user, or the nil scope for kind `anthropic_compatible_key` only (also `openai_compatible_key` since #4633, migration 00537 user_secrets_shared_codex_scope) |
| `users_claude_provider_scope_check` | id and scope both NULL, or both set with scope = the user or the nil scope |

Explicit NULL checks mean SQL's UNKNOWN cannot admit a half-set pair. A private provider owned by A therefore cannot be referenced by B's key or source even by a direct write, a Codex key could never carry the shared scope, and `users.codex_provider_id` kept its owner-bound composite FK (00517), so a shared definition could never be a Codex source. **Both statements were true for the original delivery only**: #4633 relaxed them (migrations 00537 user_secrets_shared_codex_scope and 00538 users_codex_provider_scope, see the amendment). The database constraints, the SQL predicates and the handler checks are independent layers: each rejects the cross-owner reference on its own. The parent key `model_providers_owner_id_key` (00476) is untouched: it stays as the owner-keyed parent even though `users_codex_provider_fkey` moved to the scope key in #4633.

### D4. Engine: Claude, or Codex since #4633

Originally a shared definition's engine was `claude` only. Since #4633 an admin chooses `claude` (the default when omitted) or `codex` at creation; `model_providers_shared_engine_check` admits exactly those two and the admin create handler refuses any other engine with a 400 that writes no row. A Codex definition uses `openai_responses` with Bearer auth and needs a `default` model slot. **The protocol defaults per engine** when omitted (`anthropic_messages` for Claude, `openai_responses` for Codex); personal create does not default a Codex protocol, so the two create paths deliberately differ. The Codex source route now accepts a visible shared per-user-key Codex definition.

### D5. The destination is fixed at creation

An admin sets engine, base URL, protocol and auth style once. The **engine never changes after creation**. A later admin edit changes only the **name** and the **model map**; a body naming `base_url`, `auth_style`, `engine` or `protocol` is a 400 and the edit copies the destination forward into the new revision. Ownership and credential mode are immutable. A new endpoint or auth style is a new definition that each user must select and attach a key to, so an admin can never silently repoint keys users already attached. The edit also refuses a retired definition, and a model-map edit is refused while the definition's current URL is off the operator allowlist. **Edit precedence:** the model map is validated against the definition's own engine, once before the transaction and again under the row lock. Before the transaction the engine is not yet known for an unknown id, so that case validates as Claude: a malformed body is a 400 before a missing id is a 404, as it was for Claude-only definitions.

An edit of the model map creates a new immutable revision. A fresh run freezes the current revision, so the map decides which model and context window a user's own key pays for on the next fresh run. This is an accepted trust decision for the admin and is stated in the user-facing disclosure. Frozen runs keep their revision.

The accepted redirect residual of [ADR-4320](4320-custom-model-providers.md#known-accepted-limit-the-cli-follows-redirects-activated-without-the-relay) applies to a shared definition under either auth style (owner decision, 2026-11-20). For a shared Claude definition, a redirecting gateway can re-send a selecting user's prompts to the `Location` host and the key to a same-host sibling path under Bearer, or cross-host under `x_api_key`. A shared Codex definition has no same-host limit: the runtime can forward the Bearer header beyond the approved URL (see "Redirect exposure" in [the amendment](#amended-for-4633-2026-11-25) and ADR-4320). Exact-key redaction and the push scan are unchanged. The attach and select panels say so.

### D6. Per-user Test evidence

Test evidence belongs to the tested credential, so it moved to a new table, `model_provider_key_test_results`, one row per `(provider_id, user_id)` carrying the provider revision, the key secret id and the key's `enablement_rev`. Readers return it only while that exact tuple is current, so rotating a key, editing the map or replacing the key makes old evidence read as "not tested". B's success and C's failure never mix. Migration 00531 discards the provider-wide legacy rows (`DELETE FROM model_provider_probe_results`) so existing personal providers start as "not tested", and keeps that legacy table and its `(provider_id, revision)` conflict target for older API images.

The write is fenced **after** the dial, in one short transaction that holds no lock across the network call: `LockVisibleProviderForEvidence` (provider row `FOR SHARE`, still visible, still at the probed revision, not retired), then `LockProviderKeyForEvidence` (the caller's key row `FOR SHARE`, same row id and enablement revision, enabled), then the upsert. If either row is gone or changed, zero rows come back, nothing is written, and the handler answers 409 ("the provider was edited or removed while it was being tested"). `FOR SHARE` on the provider row makes a revision bump (which takes `FOR NO KEY UPDATE`) wait instead of committing past the writer, so a late response cannot overwrite current evidence. Before the dial the handler still takes #4320's snapshot of revision, key identity and enablement revision and refuses (409) if it changed.

### D7. Lock orders

Every path takes locks in one order, so no cycle exists:

| Path | Order |
|---|---|
| Run create (freeze) and Claude or Codex source select | per-user secret-mutation lock (shared for the freeze, exclusive for select) -> provider row `FOR SHARE` -> (select only) `SetUserProviderSource` -> usability recheck, held through commit |
| Key insert or rotate | per-user secret-mutation lock -> provider row `FOR SHARE` (`LockModelProviderForShare`) -> key row `FOR UPDATE` when present |
| Key enable, disable or delete | per-user secret-mutation lock -> provider row `FOR KEY SHARE` (`LockVisibleProviderForKeyMutation`) -> key row lock |
| Test evidence write | provider row `FOR SHARE` -> key row `FOR SHARE`, in a short transaction after the dial |
| Admin edit and retire | provider row `FOR NO KEY UPDATE` (`LockSharedModelProviderForEdit`) |
| Admin delete | provider row `FOR UPDATE`, then the selection count, then the attached keys, then the definition |
| Admin create | the advisory catalogue lock (class `1970957680`, keyed by the nil UUID), then the count, then the insert |

**No admin path takes a per-user secret-mutation lock.** A recipient's freeze or select takes that lock and then the provider row, so an admin path that held the provider row and then asked for a per-user lock would cycle with it. `FOR NO KEY UPDATE` on an edit still blocks `FOR SHARE` (the freeze), so a run is never bound to a revision edited away under it, and key PUT takes the same share lock so its final check and write serialize with edits and retirement. Enable, disable and delete take `FOR KEY SHARE`, which can proceed through an edit. Admin delete's `FOR UPDATE` conflicts with every other row lock, so the selection and key counts it reads cannot change before the delete commits, and a key mutation holding `KEY SHARE` cannot cycle with the key delete. Claim-time rechecks keep the existing frozen-key and `NOWAIT` revision fences; no claim-time provider-row share lock was added. This is the order [ADR-4320](4320-custom-model-providers.md#codex-engine-prd-4323-2026-11-23) calls "the order every edit uses".

### D8. Deletion, retirement and chat

- **Retire** stops fresh selections and runs. A user who selected it keeps the selection, which reads as `provider_source_unusable`; nothing falls back to vendor spend. Frozen runs keep their binding (#4320's retire versus revoke). A retired definition still counts toward the 50-definition shared cap, enforced across all admins under the catalogue lock. A user can still disable or delete their own key on a retired definition.
- **Delete is refused while any user has it selected**: 409 `provider_in_use_as_source`, from the selection count under the definition lock, with the `users_claude_provider_fkey` `RESTRICT` (and, since #4633, `users_codex_provider_fkey`, migration 00538 `users_codex_provider_scope`) as the structural backstop. When allowed, it deletes every user's attached key (their Test evidence cascades), preserves run history, makes non-terminal bound runs `provider_binding_stale` at their next claim, and answers 200 with `deleted_key_count`, the exact number of keys removed, which is also logged.
- **Chat fails closed.** `CreateChatRun` resolves the Claude source through the engine source reader. A store that cannot read the provider source returns an error; it never creates an unchecked vendor chat.

### D9. Audit

The API writes one structured `provider_audit` log line (`slog.Info`) per provider mutation with `action`, `actor_id` and `provider_id`: `create`, `edit`, `retire`, `delete` for a user's own definitions and `admin_create`, `admin_edit`, `admin_retire`, `admin_delete` for shared ones. `admin_delete` adds `deleted_key_count`. The lines carry identifiers and counts only, never a key, a model map or an upstream body.

### D10. Admin surface and CLI authority

Reads (`GET /api/admin/providers`, `GET /api/admin/providers/{id}`) are `RequireAdminRO`: a `uza_` admin-read token may list and show. Every write (create, PATCH, retire, DELETE) is cookie plus CSRF admin only, so a `uza_` Bearer call is a 401. `uzi admin provider list|get` is therefore read-only, and no CLI write credential exists. Users' key writes keep their existing cookie-only routes; Test and source selection keep their user-scoped Bearer-capable authority. In the CLI, `uzi provider list` adds a MANAGED BY column (`you` or `admin`); `use` and `test` refuse an ambiguous name that matches both an owned and a shared definition (usage exit 2, "pass an id"), and `edit` and `retire` resolve owned definitions only and refuse a shared one as managed by the admin.

## Migrations and failure model

Eight migrations, 00524-00531, all additive and staged (the #4633 migrations 00536-00541 are in [the amendment](#amended-for-4633-2026-11-25)):

| File | Does |
|---|---|
| 00524 | refuses a nil-UUID user or owner; `owner_user_id` nullable; adds `credential_mode`, `scope_owner_id`; bounded backfill; the five CHECKs `NOT VALID` |
| 00525 | validates those CHECKs; `scope_owner_id SET NOT NULL` |
| 00526 | `NO TRANSACTION`: `model_providers_scope_owner_id_key (scope_owner_id, id)`, `model_providers_shared_name_lower_key (lower(name)) WHERE credential_mode IS NOT NULL`, partial `users_claude_provider_id_idx (claude_provider_id) WHERE claude_provider_id IS NOT NULL` |
| 00527 | `user_secrets.provider_scope_id`, its CHECK, the composite key FK (`NOT VALID`) |
| 00528 | `users.claude_provider_scope_id`, its CHECK, the composite source FK (`NOT VALID`) |
| 00529, 00530 | validate the 00527 and 00528 constraints |
| 00531 | `model_provider_key_test_results`; discards the legacy provider-wide cache rows |

Each FK is dropped and re-added under the same name in one `ALTER`, so no window exists without a provider foreign key. Every transactional file sets `lock_timeout = '5s'`.

**Failure model.** Each transactional file is atomic: it either commits with its version row or leaves nothing, across a migrator interruption while PostgreSQL stays available (see "Failure model (narrowed)" below), and the next boot re-runs the unrecorded file. This ADR claims no storage- or power-loss durability beyond PostgreSQL's own commit guarantee. 00526 is the exception, because `CREATE INDEX CONCURRENTLY` cannot run in a transaction. Each of its indexes is dropped first and rebuilt, so a re-run after an interrupted build replaces the invalid index instead of keeping it. **00526 must precede 00527 and 00528**: both foreign keys reference the scope key index, and each refuses to apply (`refusing to apply 00527` / `00528`) if it is missing, invalid or not unique, so a half-built index can never become a foreign key's parent. users_codex_provider_scope (#4633) carries the same guard. Recovery is the runbook in Scope-index recovery below, not a 00526 rollback. 00524 refuses a nil-UUID user or provider owner and rolls back completely, leaving its version unrecorded. The API is a hard singleton that runs Goose at boot before serving, so no older writer races the migration. The upgrade preserves every personal provider, key, selection and ciphertext.

### Scope-index recovery

The guard in 00527, 00528 and users_codex_provider_scope refuses unless `model_providers_scope_owner_id_key` is a valid, unique index. This is the runbook for that refusal.

**When the text takes effect.** The revised message appears only while an affected migration (00527, 00528 or users_codex_provider_scope) is still pending, including a retry after an earlier refusal: a refusal rolls the file back with no version row (`store.Migrate` runs `goose.UpContext`, `api/internal/store/migrate.go`), so it stays pending. goose skips versions already applied, so installs past these migrations never see it. An operator who sees the old "roll 00526 back and apply it again" message from an older image follows this runbook too; that advice is a dead end once 00527 is applied and shared keys or selections exist, because shared Claude selections block the 00528 Down and shared Claude keys the 00527 Down (see "Migration Downs are out of band" under Rollback hazards); at users_codex_provider_scope the already-applied 00537 and 00536 Downs also refuse while shared Codex keys or definitions exist (Down guard G), and users_codex_provider_scope itself is still pending, so its own Down cannot run. While 00527 is still pending nothing depends on the index yet, but still follow this runbook.

**Preconditions.** API stopped, and this returns zero rows. Run it as a superuser or a role with `pg_read_all_stats`: an ordinary role sees other roles' rows with `relid`, `command` and `phase` NULL, so a relid-only filter could return zero during a build. Any row returned means wait:

```sql
SELECT pid, command, phase FROM pg_stat_progress_create_index WHERE relid = to_regclass('model_providers') OR relid IS NULL;
```

**Inspection.** Run from the migration's database, role and search_path. `<schema>` is the schema of `to_regclass('model_providers')`:

```sql
-- <schema>
SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = to_regclass('model_providers');
-- relation kind (i = index)
SELECT relkind FROM pg_class WHERE oid = to_regclass('model_providers_scope_owner_id_key');
-- for an index: parent (must be <schema>.model_providers), flags, definition
SELECT indrelid = to_regclass('<schema>.model_providers') AS on_model_providers,
       indisvalid, indisready, indisunique, pg_get_indexdef(indexrelid)
FROM pg_index WHERE indexrelid = to_regclass('model_providers_scope_owner_id_key');
-- foreign keys that depend on the index (user_secrets, then users)
SELECT conrelid::regclass, conname, conindid = to_regclass('model_providers_scope_owner_id_key') AS on_index,
       pg_get_constraintdef(oid), convalidated
FROM pg_constraint
WHERE contype = 'f' AND conrelid IN (to_regclass('user_secrets'), to_regclass('users'))
  AND conname IN ('user_secrets_provider_fkey', 'users_claude_provider_fkey');
-- count of foreign keys on the index (any table)
SELECT count(*) FROM pg_constraint WHERE contype = 'f' AND conindid = to_regclass('model_providers_scope_owner_id_key');
-- migration head
SELECT max(version_id) FROM goose_db_version WHERE is_applied;
```

**Exact index definition:** `CREATE UNIQUE INDEX model_providers_scope_owner_id_key ON <schema>.model_providers USING btree (scope_owner_id, id)`.

**Expected foreign keys per stage.** At 00527 the count query above must return 0: the named foreign keys still show their old owner-key forms (`user_secrets_provider_fkey` and `users_claude_provider_fkey` not on the index), which is expected and not "FKs different". At 00528 only `user_secrets_provider_fkey` is on the index (the count is 1); `users_claude_provider_fkey` still shows its owner-key form, `FOREIGN KEY (id, claude_provider_id) REFERENCES model_providers(owner_user_id, id) ON DELETE RESTRICT`. At 00528: `user_secrets_provider_fkey` is `FOREIGN KEY (provider_scope_id, provider_id) REFERENCES model_providers(scope_owner_id, id) ON DELETE CASCADE NOT VALID`, convalidated false. At users_codex_provider_scope: that definition without ` NOT VALID`, plus `users_claude_provider_fkey` = `FOREIGN KEY (claude_provider_scope_id, claude_provider_id) REFERENCES model_providers(scope_owner_id, id) ON DELETE RESTRICT`; both convalidated true, both `conindid` equal to the index oid. The referenced table prints schema-qualified when its schema is off the search_path. The migration head from the last inspection query is the version just below the refusing file (526, 527, or the predecessor of users_codex_provider_scope); any other head means the wrong stage row.

| State | Action |
|---|---|
| No relation of that name, refusing file 00527 | Recreate outside any transaction: `CREATE UNIQUE INDEX CONCURRENTLY model_providers_scope_owner_id_key ON <schema>.model_providers (scope_owner_id, id);` then retry |
| No relation of that name, refusing file 00528 or users_codex_provider_scope | Stop and inspect the FKs: the index was renamed, moved, or dropped with CASCADE, which also removed the FKs; recreating it only defers the failure to 00529 or silently loses the FKs |
| relkind is not `i` (a table, a view, or a partitioned index `I`) | Stop |
| An index on another table or schema, or a definition that is not exact | Stop; do not drop it or roll migrations back |
| The exact definition without UNIQUE (a non-unique index) | Stop (REINDEX cannot add uniqueness) |
| Exact, unique, invalid, and the stage's FKs as expected (00527: the count query returns 0) | With the API stopped: `REINDEX INDEX <schema>.model_providers_scope_owner_id_key;` then retry. Keeps the index oid, the dependent FKs, selections and keys. Not REINDEX CONCURRENTLY (it gives the index a new oid) |
| Exact, unique, but the stage's FKs missing or different (valid or invalid) | Stop |
| Exact, unique, valid, and the stage's FKs as expected (e.g. a recreate whose acknowledgement was lost) | Retry |

After an interrupted or uncertain recreate or REINDEX: re-check the preconditions, re-inspect, and map the state again (an interrupted CONCURRENTLY build can leave no index, an invalid one, or a valid one).

**Failure boundary.** This covers a migrator or operator-session interruption while PostgreSQL stays available; no server-crash, storage or power-loss claim. Each refused file is transactional and leaves no change or version row (pinned by `TestSharedCodexMigrationFailureRollbackLiveDB`, `TestSharedScopeNilUserRollsBack00524LiveDB` and this runbook's tests in `api/internal/store/model_provider_scope_index_recovery_livedb_test.go`). 00526 is the only NO TRANSACTION file in 00524-00541.

**Residual gap.** If the index is dropped with CASCADE and then recreated valid, the unchanged guard passes and no message appears: 00528 then fails at 00529, and at users_codex_provider_scope the Claude-era FKs stay missing silently. Closing it needs a guard change, out of scope for #4710.

### Rollback hazards

Pinned by `TestSharedScopeImageOnlyRollbackLiveDB` and `TestSharedScopeDownGuardsAndFullDownLiveDB` (`api/internal/store/model_provider_shared_scope_livedb_test.go`) and by the guards in `model_provider_down_guard_livedb_test.go`.

- **Migration Downs are out of band; shipped images run no Downs.** Each guarded Down locks its table `ACCESS EXCLUSIVE` before checking, and refuses rather than destroy or reassign data: 00528 while any user has a shared Claude source selected, 00527 while any key is attached to a shared definition, 00524 while any NULL-owner definition exists. 00529 and 00530 roll back freely; 00531 drops the evidence table (the data is a cache, and its Down loses it). Nothing clears a source for fallback, reassigns ownership or deletes key custody automatically. Once the references are gone, the full Down restores 00477's and 00479's owner-only FKs under their original names, and the schema matches a 00523 database. A re-upgrade then works.
- **Image-only rollback (original delivery, 00524-00531 only; for #4633's schema see the amendment, which changes the Codex statement below).** The newer schema stays, and an older API image writes without the scope fields. Provider creation, key attachment and Claude source set and clear fail closed (a NOT NULL or CHECK violation), **including a user clearing a personal source back to vendor**. A user who already has a personal Claude source can still switch between their own personal providers, because the scope pair is unchanged; switching away from a shared selection is refused by the foreign key. On an older post-#4323 image **with only the 00524-00531 schema**, Codex source set and clear still worked, since the Claude scope pair was untouched and the Codex FK was unchanged, but provider creation and key attachment failed for both engines. **With the #4633 schema (00538) that Codex statement no longer holds**: see the amendment. Key disable and delete, provider retirement and the older Test upsert (into the retained legacy table) keep working, as stop levers for rows the older API can address. Shared selections can read as `provider_missing` and shared bindings can go stale. The owner chose to document this rather than add a compatibility trigger. **Pause or cancel affected runs before rolling back.**
- **Recovery is a re-upgrade.** Re-deploying the new image restores provider writes; there is nothing to repair by hand beyond the Scope-index recovery above.

## Consequences

- Operators can publish a vetted Claude or Codex gateway to everyone; each user supplies and controls their own credential, and Test results and keys never cross users.
- A shared definition adds the redirect residual of ADR-4320 for every recipient, plus the model-map trust decision; both are disclosed before a user attaches a key or selects the definition.
- Image-only rollback loses provider-write availability until the re-upgrade; the hazards above are the cost of keeping the scope CHECKs without a compatibility trigger.
- Docs: [docs/providers.md](../docs/providers.md#admin-shared-providers), [docs/cli.md](../docs/cli.md#model-providers-uzi-provider), [docs/vault-threat-model.md](../docs/vault-threat-model.md#residual-risks-accepted).

## Amended for #4633 (2026-11-25)

Admin-shared **Codex** definitions (issue #4633). The Claude decisions above stand; this section records what changed. Not shipped: operator-key custody (#4540, `credential_mode` still admits only `per_user_key`), Codex on the judge and cross-check lanes (#4574), and hosted acceptance of the Codex path, which is owner acceptance and not verified here.

Amended 2026-11-27: Codex on the judge shipped in #4574 M1 and Codex provider checkers in #4574 M2 (see ADR-4320 D9). The "not shipped" text above is kept as the record at #4633.

### Behaviour

- An admin creates a shared definition for either engine; the engine is chosen at creation, Claude is the default, and it never changes afterwards (D4, D5). A Codex definition is `openai_responses` with Bearer auth and a `default` model slot. An omitted protocol defaults per engine, which differs from personal create (D4).
- Each recipient attaches their own `openai_compatible_key` to the definition, tests it (results are per user; the admin sees counts only) and selects the definition as their Codex source. Codex key rows may now carry the nil scope (`user_secrets_provider_scope_check`).
- With no usable key, run creation is refused as `provider_source_unusable`. There is never a fallback to the vendor Codex credential.
- Frozen bindings work as for Claude. A run binds the revision and the recipient's key; an admin edit makes a new revision for fresh runs only; retirement refuses fresh runs while inherited and reclaimed runs keep their binding; rotating, disabling or deleting the key makes the next claim `provider_binding_stale`.
- Delete is refused with 409 `provider_in_use_as_source` while any user selects the definition for either engine. The admin selected-user count covers both.
- **Redirect exposure.** The admin chooses the base URL, and that URL receives every recipient's Codex key as a Bearer token. The pinned Codex runtime follows redirects and can forward request bodies and the Bearer header beyond the approved URL; the allowlist is admission control, not confinement ([ADR-4320](4320-custom-model-providers.md#codex-engine-prd-4323-2026-11-23), owner decision 2026-11-19). The web create form and the recipient disclosure both warn of this exposure; only the admin create form carries the advice to share only a gateway you trust not to redirect, while the recipient disclosure warns that redirects can resend prompts, code and the key. A wrong choice exposes every recipient who attached a key, not one user.

### Migrations 00536-00541

Draft numbers; they are renumbered at merge, so match by name: 00536 model_providers_shared_codex_engine through 00541 validate_users_codex_provider_scope.

| File | Does |
|---|---|
| 00536 (`model_providers_shared_codex_engine`) | widens `model_providers_shared_engine_check` to `claude` or `codex` |
| 00537 (`user_secrets_shared_codex_scope`) | widens `user_secrets_provider_scope_check` so the nil scope admits `openai_compatible_key` |
| 00538 (`users_codex_provider_scope`) | adds `users.codex_provider_scope_id`, `users_codex_provider_scope_check` and the partial index `users_codex_provider_id_idx`; moves `users_codex_provider_fkey` to `(codex_provider_scope_id, codex_provider_id)` -> `model_providers (scope_owner_id, id)` `ON DELETE RESTRICT` |
| 00539 (`validate_model_providers_shared_codex_engine`) | validates `model_providers_shared_engine_check` |
| 00540 (`validate_user_secrets_shared_codex_scope`) | validates `user_secrets_provider_scope_check` |
| 00541 (`validate_users_codex_provider_scope`) | validates `users_codex_provider_scope_check` and `users_codex_provider_fkey`; four constraints are validated across the three files |

00538 first takes an explicit `LOCK TABLE model_providers, users IN ACCESS EXCLUSIVE MODE`. The database reviewer reproduced a deadlock without it, and taking both tables up front in one statement avoids that case. The partial index is built inside the migration transaction, on the stated assumption that `users` is small. That size is unmeasured and the risk is accepted: on a very large `users` table the build would hold the lock for its duration.

**Down guard G.** Every Down of these files locks `model_providers`, `user_secrets` and `users` `ACCESS EXCLUSIVE`, in that order, then refuses with a distinct message. 00538-00541 refuse while a shared Codex selection exists (they postdate the `users.codex_provider_scope_id` column); 00536 and 00537 predate that column, so they check only for shared Codex keys and definitions, not selections. Nothing clears a selection, reassigns ownership or deletes key custody automatically.

**Lock-order caveat.** The guard's order is not exactly the order every application path uses: some paths touch `users` or `user_secrets` before `model_providers`. A Down running against live traffic can therefore deadlock with such a path in a narrow window; PostgreSQL aborts one side and no data is lost. Run Downs with the API stopped. This ADR does not claim the guard's order matches the application's.

**Failure model (narrowed).** The claim covers a migrator interruption while PostgreSQL stays available. Each file is one goose transaction (its statements plus the version row). An interrupted Up rolls back and re-runs at the next boot. An interrupted Down rolls back and keeps that file's version; in a multi-file down, the earlier files stay committed. The operator checks `goose version` and re-runs the down. A lost COMMIT acknowledgement is ambiguous: read `goose_db_version` first to see whether the file committed. No server-crash, storage or power-loss claim is made. This matches the failure model above.

### Rollback change (image-only)

This **contradicts** the Codex statements in the rollback hazards above and in [ADR-4320](4320-custom-model-providers.md#rollback-hazards). On an older API image running against the new schema:

- A fresh Codex source select and a Codex clear now fail with 23514 on `users_codex_provider_scope_check`, because the older image does not write `codex_provider_scope_id`. A personal-to-personal Codex switch still works.
- **The Codex "clear back to vendor" stop lever is gone on an older image.** A user cannot return a Codex source to the vendor credential until the API is re-upgraded.
- The older reader reads a shared Codex selection as `provider_missing`: it fails closed, with no fallback to the vendor credential.
- The older admin delete of a selected shared Codex definition hits the `RESTRICT` foreign key and is refused.

The API is a Recreate singleton, so this bites only on an image-only rollback. Pause or cancel affected runs first, and recover by re-upgrading.

## Amended for #4540 M1 (2026-11-27)

Organization-funded (`operator_key`) shared **Claude** definitions, staged only (PRD #4540 M1). The decisions above stand for `per_user_key` definitions; this section records what changed. **Not shipped at #4540 M1:** recipient grants, run binding, claim-time authority and recipient-facing paths (planned for #4540 M2). In M1 no user can list, select, attach a key to or test an operator definition, and no run can bind one. Hosted acceptance is owner acceptance (#4770 M1) and is not verified here.

### Behaviour

- `credential_mode` admits `per_user_key` or `operator_key` (`model_providers_credential_mode_check`). A new CHECK, `model_providers_operator_engine_check`, keeps an operator definition Claude only: `credential_mode IS DISTINCT FROM 'operator_key' OR engine = 'claude'`. Create refuses Codex with operator mode, an unknown mode, and a missing `acknowledge_recipient_trust`, each with its own 400.
- The mode is immutable: PATCH refuses `credential_mode` ("create a new definition instead"). The 50-definition cap is one count across both modes, retired included, under the catalogue lock.
- The organization key is held in `model_provider_operator_keys`, sealed with `UZI_SECRET_KEY` through the instance secretbox with AAD bound to the provider id. There is no reveal route. Set, replace, enable, disable and delete are cookie and CSRF admin routes (`/api/admin/providers/{id}/key`, `…/key/enabled`).
- Admin **Test** (`POST /api/admin/providers/{id}/test`) decrypts the key and probes the allowlisted gateway with no redirects, re-checking the tuple before the dial and storing evidence only for the current tuple. Each admitted Test writes one `provider_audit` line with an outcome. A process crash writes none.
- `uzi admin provider list|get` shows the mode and key status (`MODE`, `ORG KEY`; `credential_mode`, `org_key`, `org_key_test`) and never key material.

### D3, narrowed

Operator definitions are kept out of every recipient path by the recipient SQL predicates (`credential_mode = 'per_user_key'`), pinned by exact-text classifier tests, so a change that widens one fails the build. Separately, the organization-key routes (set/replace, enable/disable, delete) refuse a per-user-key definition with 409 `provider_not_operator_key`; the admin Test reads operator definitions only, so a per-user-key definition there is a 404. The `model_providers_credential_mode_check` row of the D3 table now reads `credential_mode IN ('per_user_key', 'operator_key')`, and `model_providers_shared_engine_check` is unchanged.

### D7, operator rows

The existing orders stand. The operator paths add these, none of which takes a per-user secret-mutation lock:

| Path | Order |
|---|---|
| Organization key set, replace, enable, disable, delete | definition `FOR NO KEY UPDATE` (`LockSharedModelProviderForEdit`) -> custody row `FOR UPDATE` (`LockOperatorProviderKeyForWrite`) -> write |
| Admin Test evidence write | definition `FOR SHARE` -> key row `FOR SHARE` -> upsert, in a short transaction after the dial; each lock wait is bounded by a transaction-local `lock_timeout` of 2 s |
| Admin delete | definition `FOR UPDATE` -> selection count -> custody row `FOR UPDATE`, a presence read only (the definition lock already excludes key writers) -> attached keys -> definition. Custody and evidence then cascade |

The definition is always locked before custody, so no cycle exists with the key-write order. Admin Test reads and probes outside any transaction and takes locks only for the evidence write.

### Probe tuple and evidence fence

The evidence tuple is the current revision, base URL, auth style, protocol, model map, the custody id, `key_rev`, enabled and not retired. A key replace, enable, disable or delete, a model-map edit and retirement invalidate it; a rename does not. A retired definition hides its evidence (current status, not history). The fence is exact for the write: a change committed before the evidence write's locks gets 409 and no write, and a change that starts while the write holds them waits and then hides the result. It is not a fence on the dial: a change made after the pre-dial recheck can still let the in-flight probe use the key and endpoint it captured.

Each lock wait of the evidence write is bounded at 2 s (a transaction-local `lock_timeout`, per lock acquisition attempt; no bound on the total wait is claimed). A wait that runs out records nothing, answers 409 (audit outcome `probed_lock_timeout`) and frees the Test's admission slot; a holder that ends within the bound is still waited for and re-checked. The bound exists because the in-memory limiter's instance-wide cap of 4 in-flight probes is shared with users' own Tests, so an admin Test stuck on a lock also held one of those.

### Migrations 00551-00553

Draft numbers; they are renumbered at merge, so match by name.

| File | Does |
|---|---|
| 00551 (`model_providers_operator_mode`) | replaces the mode CHECK and adds the operator engine CHECK, both `NOT VALID` |
| 00552 (`validate_model_providers_operator_mode`) | validates both |
| 00553 (`model_provider_operator_keys`) | creates the custody table, its `key_rev` sequence and the Test evidence table |

Each Down is guarded: it takes `ACCESS EXCLUSIVE` locks before the check, then refuses while an operator definition, custody row or evidence row exists (00552's Down is a guarded no-op that keeps a rollback between 00551 and 00552 in step). Nothing deletes a key or definition automatically. Run Downs with the API stopped; as for 00538, the lock order is not guaranteed to match every application path, so a Down against live traffic can deadlock in a narrow window, with one side aborted and nothing lost.

**Indexes.** There is no standalone index. Both tables are new and empty, and their primary keys and unique constraints are the only lookups the statements use, so no `CONCURRENTLY` file exists. This departs from the PRD's wording that CONCURRENTLY indexes go in separate files (R14), which assumed an index on an existing table.

**Failure model (limited).** The recovery claim covers an API-process failure with PostgreSQL intact. A migration file or key write whose transaction had not committed rolls back; one that PostgreSQL committed stays committed (a migration with its `goose_db_version` row), even if the process failed before it saw the commit result. The next boot reads `goose_db_version` and re-runs only unrecorded files, and an admin re-reads the key status before retrying a key write. It does not cover a PostgreSQL or host crash or storage loss, and it does not cover concurrent migrators.

### Rollback (image-only)

An older API image cannot see operator definitions, so it neither lists nor guards them. Its cap count covers `per_user_key` definitions only, so after a rollback the combined catalogue can exceed 50 when definitions are created there. The shared name index `model_providers_shared_name_lower_key ON model_providers (lower(name)) WHERE credential_mode IS NOT NULL` (migration 00526) covers both credential modes, so a pre-M1 image (before PR #4783) answers 409 `provider_name_taken` to a create or rename that reuses an operator definition's name, although its catalogue does not show that name. Operators should use another name, or re-upgrade. Operator definitions and their keys stay in the database untouched, and re-upgrading restores them. A schema rollback is refused by the guarded Downs above while any exist.

## Amended for #4540 M2 (2026-11-29)

Explicit recipients for an organization-funded (`operator_key`) Claude definition (PRD #4540 M2). The decisions above and the M1 amendment stand for `per_user_key` definitions and for the staged key; this section records what M2 changed. Hosted acceptance is owner acceptance (#4770 M2) and is not verified here. **Not shipped at #4540 M2:** Codex operator keys, a shared-only source restriction, uzi-enforced spend budgets, instant revocation, and a key kept off workers. The Claude-checker refusals stood at M2 and were lifted by #4322 M2 (2026-12-02): a Codex lead's Claude checker for an owner whose Claude source is an organization-funded definition selects the lane like a personal source and freezes the operator binding, with no vendor Anthropic token. A grant revoked before the claim opens no sealed key, and one revoked between assembly and the final locked re-check delivers nothing; both decide the check `checker_unavailable` lead-first and never park the child. See [ADR-4320 D9](4320-custom-model-providers.md#codex-engine-prd-4323-2026-11-23).

### Behaviour

- **Grants.** `model_provider_grants(provider_id, user_id)` (primary key, foreign keys cascading to both tables, an index on `user_id`) and `model_providers.operator_all_users boolean NOT NULL DEFAULT false`. The default is no recipients. A named-grant cap of 10,000 per definition is enforced by the grant writer. A CHECK allows all-users only on an `operator_key` row (`NOT operator_all_users OR credential_mode IS NOT DISTINCT FROM 'operator_key'`, NULL-safe so a personal row cannot pass).
- **Admin grant API.** `GET /api/admin/providers/{id}/grants` (admin read-only, keyset paged by `user_id`), `PUT` and `DELETE /api/admin/providers/{id}/grants/{user_id}`, `PUT /api/admin/providers/{id}/all-users`, `POST /api/admin/providers/{id}/revoke-recipients` (cookie and CSRF). Writes are idempotent where stated in [docs/providers.md](../docs/providers.md#recipients-admin), are allowed on a retired definition, and refuse a per-user-key definition with 409 `provider_not_operator_key`. Audit lines: `admin_grant_add`, `admin_grant_remove`, `admin_all_users`, `admin_revoke_recipients`.
- **The reader rule (D1, widened).** A recipient reader admits an operator definition only through the grant-aware predicate: `owner_user_id IS NULL AND credential_mode = 'operator_key' AND (operator_all_users OR EXISTS (a grant row for that user))`, beside the unchanged per-user-key predicate. It covers `ListVisibleProviders`, `GetVisibleProviderForUse`, the select lock (`LockProviderForSelect`), `ListRunProviderNames` and the Claude part of `SetUserProviderSource`; the Codex part keeps the per-user-key rule. An ungranted caller gets the same opaque 404 or empty result as an unknown id. The key attach and mutation locks (`LockModelProviderForShare`, `LockVisibleProviderForKeyMutation`) stay per-user-key only. For a granted caller the user key and Test routes answer 409 `provider_key_managed_by_organization` from the grant-aware pre-read, before any key read. Recipient readers join the custody row for presence and disabled only, never `ciphertext`, its `id` or `key_rev`.
- **Selected-source resolver.** `GetUserProviderSource` reads the caller's selected definition by identity and, when it is organization-funded and the caller is not granted, NULLs every metadata and key column and reports `not_granted`, so preview and create return `provider_source_unusable` with the cause `not_granted` (the effective-settings and schedule previews carry it as `refusal_detail`; a create 409 carries the reason, with the cause named in its message) and never `provider_missing`.
- **Frozen binding.** A run freezes `model_provider_key_mode = 'operator_key'`, the custody row id in `model_provider_key_secret_id` (a tagged identity, not a foreign key) and `key_rev` in `model_provider_key_rev`. Only `runs_model_provider_key_mode_check` widens; the all-or-none check is unchanged. The binding paths dispatch on the frozen mode before any lookup: `user_key` reads `user_secrets` through the vault, `operator_key` reads custody through `OpenWithAAD`, and no branch falls back to the other table or to a vendor credential. Revision and custody are read by identity through operator-mode twins (`GetOperatorBindingRevision`, `LockOperatorBindingRevisionForKeyShareNowait`, `GetOperatorProviderKeyIdentity`); the per-user-key originals still miss an operator revision.
- **Claim decisions.** The preliminary decision in `assembleProviderBinding` checks identity, then the grant (`GetOperatorBindingGrant`, one statement), then opens the key (a denial makes zero opens). The final decision in `lockedProviderRefusal` runs after the open and before delivery, takes the definition row `FOR SHARE NOWAIT`, keeps the revision `FOR KEY SHARE OF r NOWAIT`, then reads custody and the grant plainly, and compares the opened id, `key_rev`, mode, revision and grant (zero deliveries on a revoke or rotation in between). A 55P03 uses the finishers' bounded retry. A change committed after the final decision applies at the next claim. Precedence: stale, then `provider_not_granted`, then `provider_destination_not_allowed`; the same pair runs at inherit and at promotion.
- **READ COMMITTED is an invariant.** A named-grant revoke locks the definition row without updating it, so a grant read after the lock sees the revoke only under READ COMMITTED. `finishRunClaimTx`, the select and the admin writers already began RC; `finishChatClaimTx`, `createChatRunBound`, `continueChatBound`, `createRunAtomic` and `promoteCredentialDisabledRun` now begin it explicitly and do not rely on the database default (a repeatable-read default is tested). Turning all-users off updates the row, so under repeatable read the later `FOR SHARE NOWAIT` fails with 40001 instead of missing it.
- **Settlement.** Issue, task and chat runs park on `provider_not_granted` (the reason guard of both park writers is widened). Judges and jobs fail terminally with the typed reason and never park. The promoter rewrites a destination hold to `provider_not_granted` (`RewriteProviderDestinationHoldNotGranted`, fenced on run id, user id and claim generation under the run lock), and `provider_not_granted` stays out of `ListCredentialDisabledRuns`, so it is never auto-promoted. `ResumePausedRun` admits it: the next claim re-evaluates and re-parks with zero opens while the grant is missing. Accepted observation window: the promoter sees a hold only during a pass, so a revoke and a re-grant that both commit between two passes leave the destination hold to re-queue under a grant valid by then; this is safe because the claim decides again.
- **Inherited successors.** Inherited creation for an operator source runs the same order (identity, grant, destination) before the successor is inserted and refuses with `ErrProviderNotGranted`, mapped to 409 `provider_not_granted` in `writeProviderCreateRefusal` (manual MR rework, chat continuation). Server-enqueued task review and then-fix successors log the refusal and create no run. `skipReasonForErr` maps it to the schedule skip reason `provider_not_granted` defensively; no current fire path inherits.
- **Incident stop.** Disabling or deleting the key stops everyone at the next claim. **Revoke all recipients** turns all-users off and deletes every named grant in one transaction (either step alone keeps the other group). Retire stops fresh use only, and frozen authority survives (D8). Copies a recipient already holds are revoked only by rotating the key at the gateway. Admin delete stays refused while any user, a revoked one included, has the definition selected.

### D7, operator rows for M2

Every existing order, M1's included, stands unchanged. M2 adds these (U = per-user secret lock, D = definition row, R = revision row):

| Path | Order |
|---|---|
| Select (operator source) | U exclusive -> D `FOR SHARE` (`LockProviderForSelect`) -> users row update -> re-read through the resolver |
| Freeze | [consumer gate] -> U shared -> D `FOR SHARE` (`LockSelectedProviderForFreeze`, by the selected id and scope pair, engine checked, no grant term) -> re-read (grant and key facts, a separate statement) -> insert |
| Inherit | [consumer gate] -> U shared -> D `FOR SHARE` (`LockOperatorBindingDefinitionForInherit`, by the source run's frozen provider id) -> R `FOR KEY SHARE` -> plain reads -> insert |
| Grant, all-users, revoke-all | D `FOR NO KEY UPDATE` (`LockSharedModelProviderForEdit`) -> on a grant add, the grantee's users row `FOR KEY SHARE` (`LockUserForGrant`) -> grant rows, or the D update |
| Claim final check | run row -> D `FOR SHARE NOWAIT` -> R `FOR KEY SHARE NOWAIT` -> plain custody and grant reads -> (run finisher only, when it must fence run env or redaction) users row `FOR KEY SHARE NOWAIT` |
| Promoter | U exclusive -> worker -> run row -> R `FOR KEY SHARE` -> plain reads -> rewrite |

The writer invariant is that every grant, all-users, key, edit, retire and delete write takes the definition row first (`FOR NO KEY UPDATE`, or `FOR UPDATE` for delete). Two writers are exempt: a user-delete cascade of grants (which also cascades that user's runs) and revision prune (`PruneSharedModelProviderRevisions`), a separate statement after the edit commit that deletes only revisions no run references; the retained revision `FOR KEY SHARE OF r NOWAIT` covers the prune-first order. The select lock cannot be the key-attach lock, because one lock cannot both exclude operator definitions (key attach) and admit them (select). A locking statement's own predicate is evaluated on its pre-wait snapshot, so the freeze re-reads grant and key facts in a separate statement after the lock. The recipient paths take U before D and the admin paths take D without U, as before, so no cycle exists. The cost is hot-row MultiXact traffic on the definition row (many `FOR SHARE` holders against `FOR NO KEY UPDATE`), accepted at the expected scale; a `grant_epoch` column was rejected as an extra moving part.

### Migrations 00577-00580

Draft numbers; they are renumbered at merge, so match by name.

| File | Does |
|---|---|
| 00577 (`model_provider_grants`) | adds `operator_all_users` and its NOT VALID CHECK, creates the grants table and its `user_id` index |
| 00578 (`validate_model_provider_grants_all_users`) | validates the all-users CHECK |
| 00579 (`runs_model_provider_operator_mode`) | replaces `runs_model_provider_key_mode_check` to admit `operator_key`, NOT VALID |
| 00580 (`validate_runs_model_provider_operator_mode`) | validates it |

Each Down takes `ACCESS EXCLUSIVE` locks before its guard. 00577's and 00578's refuse while a grant row or an all-users switch exists. 00579's refuses once **any** run is bound with `operator_key`, terminal runs included (the 00481 convention); a run's frozen mode is never rewritten. Run Downs with the API stopped. There is no standalone `CONCURRENTLY` index file: the grants table is new and empty.

### Rollback (image-only)

An M1 image shows operator definitions to admins only and has no grant or operator-bound-run paths, and an older image treats an `operator_key` binding as stale: issue, task and chat claims park `provider_binding_stale` (a hold with no promoter that Resume refuses, so it survives a re-upgrade), and judges and jobs fail terminally (`credential_unavailable` with that reason). Runs are never rewritten into vendor runs. **Drain or cancel operator-bound runs before rolling back.** Grants and the all-users flag stay in the database untouched and re-upgrading restores them. A schema rollback of the runs migration is refused permanently once any operator-bound run exists, terminal ones included.

## Amended for #4900 (2026-12-05)

Organization-funded (`operator_key`) **Claude** providers for evals, as an eval candidate's provider and as an eval reviewer's provider (issue #4900). The decisions above and the #4540 amendments stand for runs and definitions; this section records what changed. **Not shipped at #4900:** Codex organization-funded evals (at that point, the #4540 M1 engine constraint admitted Claude organization-funded definitions only) and a web provider picker for evals (the CLI and API take the provider explicitly). **Hosted acceptance:** none is required for #4900 beyond exact-head CI; the organization key's own hosted acceptance (#4770) is unchanged.

### Behaviour

- **Who and where.** A granted user creates an eval whose Claude candidate uses an organization-funded provider, either as their selected Claude source or by explicit provider id (`--provider-id label=<id>`, API candidate `provider_id`), and whose Claude lead or cross reviewer names one explicitly (`--lead-reviewer-provider` or `--cross-reviewer-provider`, by name or id; API reviewer object `provider` UUID). The draft freezes the organization key binding (the custody row id, `key_rev` and the provider revision); the key itself is never shown or stored per user. A reviewer with no named provider does not take the selected source (`freezeReviewer` reads a source only for an explicit provider id). At #4900, a Codex candidate or reviewer could not use one and got the same 404 as an unknown id.
- **Create.** A user who is not granted (never granted, or revoked) gets the same 404 as for an unknown id, whatever else is true of the definition, and also when the definition is their selected source. Unlike run create, which answers `provider_source_unusable` with the cause `not_granted`, an eval reads a not-granted or missing selected source as an unknown definition. A granted user whose definition is unusable (retired, no key, key disabled, or its URL no longer allowed) gets 422 with reason `no_credential_for_harness` (credential unavailable).
- **Confirm.** Confirm re-checks the grant, the key (the same key and generation, still enabled), retirement, the frozen revision and, for the frozen profile, the destination allowlist. A change in the grant, key, retirement or revision since the draft is refused with 409 and reason `eval_admission_changed`, and nothing starts. A destination removed from the allowlist since the draft, or a profile that became invalid, is refused with 422 and reason `no_credential_for_harness`, not 409 (`validateFrozenOperatorCredential` ends in `validateProviderProfile`, which returns `ErrCredentialUnavailable`, and `writeEvalError` answers that 422), and nothing starts. A trial admission refused for one of these reasons after the eval started is a permanent admission error: it fails the whole eval as `configuration_invalidated` (`StopEvalAdmission` with status `failed`), so its remaining trials never start; an operational error such as a lock timeout propagates and never stops the eval. An admin edit of the definition does not refuse anything: trials and grades keep the frozen revision.
- **Trial claim.** Revocation, key rotation, disabling and removal of the destination take effect at the trial's next claim, as on the other run lanes: the trial fails with a reason that begins with the typed reason (`provider_not_granted`, `provider_binding_stale` or `provider_destination_not_allowed`; the stale-binding refusal can carry a detail, as in `provider_binding_stale: <detail>`). A claim already delivered keeps its key until the run ends. A retired definition fails a granted owner's not-yet-claimed trial as `configuration_invalidated`; retirement is never disclosed to an owner who lost the grant. A trial claim refused for these causes does not park the trial: `invalidateEvalClaim` runs `StopEvalAdmission` with status `failed` and reason `configuration_invalidated`, so the whole eval fails and its remaining trials never start, as for a refused trial admission.
- **Grades.** A reviewer whose grant was revoked, whose key changed or whose destination was removed is refused at grade admission (the grade is skipped as `reviewer_unavailable`), at claim (the run fails `reviewer_unavailable`) or at grader input (no input is returned and the grade closes `reviewer_unavailable`). No model call happens in any of the three. The grader-input read is the last check: once it has delivered the input, the worker holds the key and the input, and that grade can finish. A definition retired before grade admission skips the grade as `reviewer_unavailable` too (`validateFrozenOperatorCredential` returns `ErrAdmissionChanged`, a permanent admission error); retiring it after grade admission does not stop that grade. Advance admits grades only after its trial step succeeds in the same pass: a pass whose trial admission is refused (for example a candidate on the same definition) fails the eval before reaching any grade, so grades not yet admitted are neither admitted nor skipped; a grade reached in an earlier pass, while another trial ran or after another candidate's trial was admitted, is skipped as above.
- **Disclosure.** The frozen consent shown to the eval owner (the reviewer endpoint and provider ids) holds no key material. Holdouts never carry a credential. Reports, views and comparisons carry no custody id or key.

### D7, eval rows

The existing orders stand. The eval paths add these (U = per-user secret lock, D = definition row, R = revision row):

| Path | Order |
|---|---|
| Freeze (candidate or reviewer pin) | U shared -> D `FOR SHARE` (blocking, `LockOperatorBindingDefinitionForInherit`) -> grant and custody, plain `READ COMMITTED` reads -> R `FOR KEY SHARE` -> candidate insert. An explicit id passes a grant-aware pre-read gate before the D lock, so an ungranted caller never waits behind an admin write. A selected source locks by the selection's identity with no grant term (`LockSelectedProviderForFreeze`) and re-reads the facts afterwards, as the run freeze does |
| Frozen-binding re-check (Confirm, trial admission and grade admission) | U shared (`LockSecretMutationShared`) -> D `FOR SHARE` (blocking, `LockOperatorBindingDefinitionForInherit`), held to commit -> grant (plain) -> custody identity (plain) -> R `FOR KEY SHARE` (`GetOperatorBindingRevision`), held to commit. Retirement is read from the locked D row itself, with no separate read, and the revision read is a lock, not a plain read. One routine, `validateFrozenOperatorCredential`, takes this order from Confirm (`Confirm` -> `validateFrozenCredential` for candidates, and `checkGradingConsent` -> `validateFrozenReviewer` for reviewers), from trial admission (`Advance` -> `advanceLocked` -> `validateFrozenCredential`) and from grade admission (`admitGradeLocked` -> `validateFrozenReviewer` -> `validateFrozenCredential`). Operational errors propagate: they never stop the eval and never skip a grade |
| Trial claim | the finisher's run lock -> D `FOR SHARE NOWAIT` -> the grant. A held definition returns 55P03 raw so the finisher retries. An ungranted owner passes this check, so the existing claim decision settles `provider_not_granted` without disclosing retirement; a granted owner of a retired definition is invalidated |
| Grader input | `READ COMMITTED`: D `FOR SHARE NOWAIT` -> R `FOR KEY SHARE NOWAIT` -> custody identity -> grant -> destination, retried within a bounded budget and then `reviewer_unavailable`. The pin's mode must equal the run's |

The blocking paths (freeze and the Confirm, trial admission and grade admission re-check) take U before D, and take R after D, the order of the M2 recipient paths, and the admin writers take D with no per-user lock, so they add no cycle with the admin writers. The claim and grader-input locks are `NOWAIT`: they never wait on an admin writer, and a held definition surfaces as 55P03 for a bounded retry. The `READ COMMITTED` invariant of the M2 amendment applies to the grader-input fence for the same reason: a named-grant revoke locks the definition row without updating it.

### Migrations

Two migrations; their numbers are assigned at landing, so match by behaviour.

| File | Does |
|---|---|
| widen (`eval_candidates_operator_mode`) | replaces `eval_candidates_provider_key_mode_check` with `provider_key_mode IN ('user_key', 'operator_key')` and `operator_key` only for `harness = 'claude'`, added `NOT VALID` (metadata only, under a 5 s lock timeout) |
| validate (`validate_eval_candidates_operator_mode`) | validates that CHECK |

Reviewer pins live in `evals.grade_config` and need no schema change.

### Rollback boundary

Each Down locks `evals` and then `eval_candidates` `ACCESS EXCLUSIVE` (parent before child) before its guard, so a pin or candidate written concurrently cannot land between the check and the constraint change. Each refuses while an `eval_candidates` row has `provider_key_mode = 'operator_key'`, or while a reviewer pin is organization-funded: `evals.grade_config ->> 'provider_key_mode'` (the lead pin) or `evals.grade_config -> 'cross_binding' ->> 'provider_key_mode'` (the cross pin) equals `operator_key`. The widen Down then restores `CHECK (provider_key_mode = 'user_key')`; the validate Down is a guarded no-op that keeps a rollback between the two in step. Nothing rewrites a frozen mode.

**Runs are not seen by the guard.** An organization-funded eval run of a live eval is covered by the candidate or pin it came from, and runs an eval delete leaves behind are listed by the check below. A rollback past the runs migration of the M2 amendment still refuses while any `operator_key` run exists, terminal ones included. No CHECK on `grade_config` constrains the pin mode, so once a Down commits, a newer image that is still running could write a new pin; that is why the API stays stopped for the whole procedure.

**Rollback procedure.** The operator procedure below is a copy of the subsection of the same name in [docs/providers.md](../docs/providers.md#before-rolling-back-an-image-organization-funded-evals); keep the two in step. `TestPreRollbackCheckADRMatchesDocs` (`api/internal/uzidocs/prerollback_adr_test.go`) fails when the subsection body or its SQL block differs between the two files. `api/internal/store/eval_operator_prerollback_test.go` reads its SQL block from the embedded copy of that page and a LiveDB test (`api/internal/store/eval_candidates_operator_mode_livedb_test.go`) runs it against PostgreSQL.

### Before rolling back an image (organization-funded evals)

An eval's Claude candidate or Claude reviewer can be bound to an organization key. An older image does
not know that a reviewer is organization-funded: it reads the reviewer as using a per-user key. And on an
older image, a grade run of a live eval still bound to an organization key can be claimed and handed the
key; only the older grader-input check stops the model call. So before rolling the image back past the release that
added organization-funded evals:

1. **Drain, with the current image running.** Every eval route is owner-scoped, so each eval's owner does
   this for their own evals. For every eval that carries organization-funded work, let it finish or cancel
   it (`uzi eval cancel`), and wait until its trial and grade runs have ended. Save anything you need
   (`uzi eval get`, `uzi eval report`, `uzi eval patch`): deleting an eval removes its trials, patches,
   grades, eval usage and holdout storage. Then delete it (`uzi eval delete`); a 409 "holdout cleanup is
   pending" means retry later. Never edit or delete `evals` or `eval_candidates` rows (`grade_config`
   included) with hand-written SQL: a delete bypasses the holdout teardown, and an edit can rewrite a
   frozen key mode. While an owner has not drained, the rollback stays blocked.
2. **Stop the API and keep it stopped.** While the API serves, a new organization-funded eval, admission or
   claim can appear after a clean check. Under GitOps with automated self-heal, set `api.replicaCount: 0`
   in the GitOps source (the sturdier option: a paused child Application can be re-synced by a parent
   app-of-apps), or first pause auto-sync and self-heal for the uzi Application; otherwise self-heal
   recreates the current API pod. Then scale the api Deployment to 0 and wait until its pod is
   gone. On compose, stop the `api` service. Confirm zero API replicas right before step 3 and again
   before step 4.
3. **Run the check below** with `psql` against the primary database, inside `BEGIN READ ONLY;` and
   `ROLLBACK;`. It needs `SELECT` on `eval_candidates`, `evals` and `runs`, and lists each blocker with its
   owner. Optionally, in the same session, `SELECT count(*) FROM pg_stat_activity WHERE datname =
   current_database() AND backend_type = 'client backend' AND pid <> pg_backend_pid()` must return 0. Run
   that probe as a superuser, the API's database role or a member of `pg_read_all_stats`: for other roles'
   sessions PostgreSQL hides `backend_type`, so the count would miss them. Run that way, another client,
   a monitor say, can only block the rollback here, never unblock it.
4. **Zero rows:** run any schema downgrade now, while the API is still stopped. Confirm zero API replicas
   again right before deploying the older image: under the pause-self-heal option of step 2, a parent
   app-of-apps can re-sync the paused Application, and a current image that restarts between the downgrade
   and that deploy re-applies the migrations on boot and could write a new organization-funded pin
   unchecked. If the current image came back, start over from step 2 and run the check again. Then deploy
   the older image, pinning the older chart version (a `0.*` target revision re-resolves to the newest
   chart), and restore `api.replicaCount` or self-heal. **Any rows:** start the current image again and
   find the rows with the step 3 check, which lists `blocker`, `owner_user_id`, `eval_id` and `run_id`; the
   run rows leave `eval_id` empty. Have the listed owners resolve them: for an `operator_candidate` or
   `operator_reviewer_pin` row, as in step 1; for a `nonterminal_operator_eval_trial` row, the owner runs
   `uzi run cancel <run-id>`, which ends the run if its eval was deleted. If that is refused with
   `eval_input_not_allowed`, the trial's eval still exists: find it with `uzi eval list` and `uzi eval get <eval-id> --json`, whose trials name their `run_id`. If the eval is still
   running, stop it with `uzi eval cancel <eval-id>`. If it has already finished, delete it with
   `uzi eval delete <eval-id>` and then run `uzi run cancel <run-id>` again. For a
   `nonterminal_operator_eval_grade` row, the owner runs `uzi run cancel <run-id>`. After the listed rows
   clear, repeat from step 2, including running the check again.

```sql
SELECT DISTINCT 'operator_candidate' AS blocker, e.owner_user_id AS owner_user_id, c.eval_id AS eval_id, NULL::uuid AS run_id
  FROM eval_candidates c
  JOIN evals e ON e.id = c.eval_id
 WHERE c.provider_key_mode = 'operator_key'
UNION ALL
SELECT 'operator_reviewer_pin', e.owner_user_id, e.id, NULL::uuid
  FROM evals e
 WHERE e.grade_config ->> 'provider_key_mode' = 'operator_key'
    OR e.grade_config -> 'cross_binding' ->> 'provider_key_mode' = 'operator_key'
UNION ALL
SELECT 'nonterminal_operator_' || r.kind, r.user_id, NULL::uuid, r.id
  FROM runs r
 WHERE r.model_provider_id IS NOT NULL
   AND r.kind IN ('eval_trial', 'eval_grade')
   AND r.model_provider_key_mode = 'operator_key'
   AND r.status NOT IN ('completed', 'failed', 'cancelled')
 ORDER BY 1, 2, 3, 4;
```

The run rows are a fail-closed backstop: a run of an eval that still exists is also listed by the
candidate or reviewer rows, and an eval delete leaves its runs behind, although their claims are refused
because the eval is gone. Only `completed`, `failed` and `cancelled` runs are finished; any other status,
`paused` or `recovery_wait` included, can still be claimed or resumed. Zero rows covers evals only:
every other organization-funded run, of any kind, follows the drain guidance above. The schema
downgrade itself refuses while an organization-funded candidate or reviewer exists, but it cannot see
runs or a newer image still running, which is why the API stays stopped and this check comes first.

### Accepted residuals

- **The frozen consent stays visible after a revoke.** The eval owner keeps seeing the reviewer endpoint and provider ids that the draft froze, after the grant is revoked. It holds no key material, and a user who was never granted cannot obtain it. This is an exception to [docs/providers.md](../docs/providers.md#what-a-recipient-sees), which says an ungranted user is not told the definition's name or URL.
- **An admin write can cost a grade.** An admin write that holds the definition past the grader-input retry budget settles an in-flight grade `reviewer_unavailable`. This fails closed: the grade is lost and no model call happens.
- **An older API replica fails closed for the model call, not for key delivery.** During an upgrade, an older API replica (one with the #4540 operator claim arm but without #4900) can claim a surviving organization-funded grade run and hand its worker the key; only that replica's grader-input check then stops the model call, as the rollback procedure above says. The grade fails closed, but the key may have been delivered to a worker. The chart runs a single API replica with a `Recreate` strategy (`deploy/chart/templates/api-deployment.yaml`, a hard singleton), so its rollout never runs an older and a newer replica together; the residual applies to a deployment that runs more than one.
- **Recipients can copy a delivered key.** As for #4540, a trial or grade run that holds the key, and code in it, can copy it. Revoking in uzi stops later claims and, for a grade, any grader input not yet delivered; it cannot take back a key or input already delivered, so rotating the key at the gateway is the only way to take a copy back.

## Amended for #5028 M1 (2026-12-07)

The admin catalogue, organization-key custody and admin Test cover both Claude
and Codex. Codex requires `openai_responses`, Bearer auth and a `default` model
slot. Creation requires `acknowledge_recipient_trust: true` on either engine.
Admin Test uses the definition's engine and model map. For Codex it sends
Responses requests to `<base_url>/responses` using the `default` model. Test
refuses redirects for both engines.

Codex stays staged in M1. The recipient list, lookup, selection and run-name
queries constrain the grant-aware branch to Claude. A Codex organization-funded
definition remains opaque to recipients even with a named grant or all-users
access in the database. Source freeze, claim and eval admission also refuse it.
The named-grant writer and all-users enable return 409
`codex_operator_grants_unavailable` for a Codex organization-funded definition.
Admin reads, named grant removal, all-users disable and revoke-all remain
available. The #4540 recipient, claim, revocation and delegated-job rules above
apply to Claude. Codex recipient runtime use, including judges and cross-checks,
is planned for M2, and evals for M3.

The owner's D2 acceptance covers future Codex runtime use: the pinned runtime
can forward request bodies and may forward the Bearer key beyond the allowlisted
gateway when following redirects. The allowlist controls the initial destination.
Under D3, recipients and code in their runs can copy a delivered key. Rotation
at the gateway invalidates copies. Delegated product-token jobs use the Claude
flow. See [PRD #5028](../prds/5028-codex-organization-funded-provider-keys.md#owner-decisions-and-residuals).

Migration 00605 drops `model_providers_operator_engine_check`. Its Down takes
an `ACCESS EXCLUSIVE` lock on `model_providers`, then refuses while a Codex
organization-funded definition exists before restoring the Claude-only CHECK.

### Before rolling back an image (staged Codex organization keys)

Before rolling back to a release that predates #5028 M1, require zero Codex
organization-funded definitions. The chart's singleton API uses `Recreate` to
avoid overlap between old and new API versions. Keep the API stopped throughout
the check and image replacement.

1. **Drain or cancel affected work** while the staged API is still running.
2. **Stop the API.** On Kubernetes, set `api.replicaCount: 0` in the authoritative
   GitOps source, sync it and wait until there are zero API pods. On Compose,
   stop the `api` service and confirm it is stopped.
3. **Run this read-only check** with `psql` against the API's primary database.
   Proceed only if the query succeeds and returns zero rows.

   ```sql
   BEGIN READ ONLY;
   SELECT id FROM model_providers WHERE engine = 'codex' AND credential_mode = 'operator_key';
   ROLLBACK;
   ```

4. **If the check returns rows,** bring back the staged API and delete each
   listed definition through the admin deletion route (`DELETE /api/admin/providers/{id}`).
   Clear any source selection that blocks deletion. Retirement leaves the
   definition row in place. Drain or cancel any affected work, stop the API
   again and repeat the check.
5. **With zero rows,** keep the API stopped for any schema downgrade and image
   replacement. In GitOps, pin the older chart version and API image and apply
   them with `api.replicaCount: 0`. On Compose, pin the older API image and
   prepare the replacement without starting the service. Confirm the API is
   still stopped before image replacement and again before restoring replicas
   or starting the service. If the API came back during the procedure, stop it and start
   again from step 2, including the database check. Restore replicas or start
   the service only after the older version is pinned and the stopped-API
   check is clean.


## Amended for #5028 M2 (2026-12-09)

Granted recipients can use organization-funded Codex definitions on supported Codex runs and
successors, judges and cross-checks. The M1 reader and grant-writer staging fences are lifted.
Codex chat, jobs and organization-funded evals stay outside this milestone.

Source selection uses the same named-grant or all-users predicate for both engines. The freeze
locks only the selected definition's engine and identity, with scope proven by the selection scope
checks and composite foreign keys. A separate READ COMMITTED statement under the lock rechecks
grant and custody. The claim checks the frozen identity, grant and destination before opening
the key and again before delivery, using the existing organization-key path. Retiring the
definition stops fresh freezes. Existing bindings and inheriting successors keep their authority
while the grant, key and destination pass. Switching sources leaves those bindings intact.

The mode-specific `codex_provider_operator_v1` capability gates delivery to workers with provider-key
screening. Claim, placement, count, wake and reap predicates agree. A worker upgraded first can
refresh its capability on heartbeat after the API rolls. An old ephemeral image can cause repeated
provisioning and reaping while a run waits. Worker image rollout ends that cycle. The Codex wire
shape is unchanged.

D2 accepts the risk that the Codex runtime may forward request bodies and the Bearer key beyond
the allowlisted gateway on redirect. D3 accepts that recipients and code in their runs can copy a
delivered key. Admin Test refuses redirects. Rotate the key at the gateway to invalidate copies.

Hosted verification is owner acceptance. Under #4540 D31, keep named grants empty and **All users**
off on hosted until #4770 M1 passes or the owner revises D31. Admin create and Test may proceed.
M2 removes the server-side Codex grant refusal, so administrators enforce this restriction.

See [the stopped-API rollback procedure](../docs/providers.md#before-rolling-back-an-image-codex-organization-keys)
for the per-target blockers. The placement migration's Down restores the previous worker-admission
function.

## Amended for #5028 M3 (2026-12-10)

Organization-funded Codex evals reuse the #4900 freeze, admission, claim, grader-input and
settlement fences. A candidate uses the selected Codex source or an explicit provider ID.
A lead or cross reviewer names a provider for its own engine. This covers single and pairwise
grades, including mixed Codex and Claude reviewer roles. An ungranted caller gets the unknown-ID
404. A frozen binding has no credential fallback. The Claude behavior and accepted residuals above
still apply. Codex retains the owner's D2 runtime redirect and D3 recipient-copy acceptances,
including for eval traffic. Hosted grants stay empty and **All users** stays off under #4540 D31
until #4770 M1 passes or the owner revises D31. Admin create and Test can proceed.

### Claim and output boundaries

- **Worker admission.** An organization-funded Codex trial or grade needs
  `codex_provider_operator_v1` and `codex_provider_operator_eval_v1` on the same worker, in addition
  to the applicable provider and eval capabilities. This includes `eval_trial_v1` and
  `eval_trial_reclaim_v1` for trials, `eval_grade_v1` and `eval_grade_provider_v1` for provider
  grades, and `eval_grade_pairwise_v1` for pairwise grades. Claim, placement, counts, wake and reap
  use the same capability floor.
- **Claim and wire.** The API applies D38's numeric-only and JSON structural key-shape refusal
  before delivering an organization-funded Codex eval claim. Admin saving and Test remain
  available. The claim adds the optional top-level `organization_output_guard_required` bit,
  sent as `true` for these claims. The provider payload stays unchanged. Mode, custody ID and key
  revision stay server-side. The worker validates the marker and installs the run- and
  generation-scoped guard before using the credential, including before grader input.
- **Output and settlement.** The worker screens serialized trial messages, usage, state and lead
  configuration, grade results and worker logs for supported key forms. It refuses payloads it
  cannot establish as safe. Marked trials keep their output buffer in memory and use no message
  spill or terminal journal. If the worker stops after a refusal or a delivery failure, the
  API retains its committed prefix, including writes whose reply was lost. Uncommitted output
  can be lost. An ambiguous artifact upload is left to API reconciliation. If a trial remains
  claimed, the wall settles it as `wall_exceeded`, or a stale heartbeat or worker re-registration
  before the wall settles it as infrastructure failure `worker_lost`. A pre-delivery claim
  released to the queue under contention still follows #4900 reclaim and its original wall.
  Per-user eval behavior is unchanged.

### Migration and rollback

The widen migration replaces the candidate mode check with a check admitting `operator_key`
on Claude and Codex, then a separate migration validates it. The widen migration adds mode-aware
grading protocol function overloads and keeps the existing signatures available to older images.
Serve a single API version during the upgrade. The API deployment uses `Recreate` so M2 stops
serving before M3 can admit a Codex organization-funded eval.
Both Downs lock `evals` before `eval_candidates` and refuse while a Codex operator candidate,
lead reviewer pin or cross reviewer pin exists. The widen Down restores the Claude-only check
and drops the added function signatures. The validation Down leaves the validated check in place
after applying its guard.

The stopped-API image check also catches nonterminal Codex organization-funded trial and grade
runs, including orphaned runs that the schema guard cannot see. Its three eval binding rows carry
the eval UUID as the fifth column, `eval_id`, with NULL `run_id`. Rolling back past M3 clears these
eval blockers. Rolling back past M2 also clears Codex selections and remaining nonterminal Codex
organization-funded runs. Rolling back past M1 additionally requires deleting the Codex organization
definitions. See [the stopped-API rollback procedure](../docs/providers.md#before-rolling-back-an-image-codex-organization-keys)
and [the owner decisions in PRD #5028](../prds/5028-codex-organization-funded-provider-keys.md#decision-log).

### Accepted residual: Claude organization-funded grading (owner decision 2026-12-11)

Claude organization-funded eval grades (#4900) do not get the M3 output guard. The owner accepted
this residual after a review against #5028 M3 found it. What Claude grading has:

- Single grades check the raw result text for supported key forms. They then compare each decoded
  string with its redacted copy (`validateEvalGradeResult`). The checker logger redacts the
  registered key forms.
- Pairwise grades redact the key forms from the result, usage and log lines in the read-only model
  pass. The pairwise result is re-serialized to fixed constants.

What it lacks compared with Codex:

- There is no D38 key-shape refusal at claim.
- There is no fail-closed check of the final serialized result or usage body, including the
  `resolved_model` envelope.
- There is no guarded claim logger that refuses the grade on a residual key form.

The lack of a final check leaves room for a supported key form to appear during serialization or
later API re-encoding. D38 also excludes numeric-only and JSON-structural keys from the Codex
guarantee. The remaining risk depends on the sink: single-grade results, usage, and worker logs can
carry dynamic text, while pairwise results serialize to a fixed rubric version and a closed set of
preference values.

Why this is accepted: the eval owner is a granted recipient who may copy the key (#4540 D4,
#5028 D3), and every eval route is owner-scoped, so the guard would be defence in depth, not a
recipient boundary. Adding it would also stop Claude organization-funded grading for existing keys
with those shapes. Claude organization-funded trials stay under the #4540 rules. Revisit this if a
reader who is not a granted recipient gains access to stored grades, usage rows or worker logs.
