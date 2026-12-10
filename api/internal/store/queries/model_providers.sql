-- name: LockModelProviderOwner :exec
-- Serializes one owner's provider creates so the per-owner cap (20, retired providers included)
-- cannot be passed twice by two concurrent creates under READ COMMITTED: the create transaction
-- runs this lock first, then CountModelProvidersForOwner, then InsertModelProvider. Same
-- reasoning as LockJobCreate.
--
-- Two-int advisory lock: class 1970957680 = 0x757A6D70 ("uzmp"), the value of
-- store.ModelProviderOwnerLockClass in migrate.go; TestModelProviderOwnerLockClassMatchesSQL pins
-- this literal to it. XACT-scoped: it must run on a transaction-bound Queries (on a bare pool it
-- would release immediately). Lock order in the handler: the secret-mutation lock first
-- (withSecretLock), then this one.
SELECT pg_advisory_xact_lock(
    1970957680,
    hashtext(sqlc.arg(owner_user_id)::uuid::text)
);

-- name: CountModelProvidersForOwner :one
-- The cap count: every provider the owner has ever created and not deleted, retired included
-- (retiring must not free a slot, or create/retire cycles would be unbounded). Run under
-- LockModelProviderOwner.
SELECT count(*) FROM model_providers WHERE owner_user_id = @owner_user_id::uuid;

-- name: InsertModelProvider :one
-- A personal definition: scope_owner_id is the owner (the shared scope is the nil UUID, written only
-- by InsertSharedModelProvider). credential_mode stays NULL: it is set exactly on shared rows.
INSERT INTO model_providers (owner_user_id, name, engine, current_revision, scope_owner_id)
VALUES (@owner_user_id::uuid, @name, @engine, 1, @owner_user_id::uuid)
RETURNING id, owner_user_id, name, engine, current_revision, retired_at, created_at, credential_mode, scope_owner_id;

-- name: InsertModelProviderRevision :exec
-- A revision is immutable: this is the ONLY statement that writes model_provider_revisions rows
-- (there is no UPDATE; TestNoModelProviderRevisionOrKeyAssociationUpdate pins that over every
-- query file). An edit inserts the next revision.
INSERT INTO model_provider_revisions (provider_id, revision, protocol, base_url, auth_style, model_map, engine)
SELECT p.id, @revision, @protocol, @base_url, @auth_style, @model_map, p.engine
FROM model_providers p WHERE p.id = @provider_id;

-- name: GetModelProviderRevision :one
SELECT provider_id, revision, protocol, base_url, auth_style, model_map, created_at
FROM model_provider_revisions
WHERE provider_id = $1 AND revision = $2;

-- name: BumpModelProviderRevision :one
-- Advancing current_revision takes the provider row's exclusive lock (RenameModelProvider takes it
-- too, so in an edit the provider row is row-locked by one of them before the revision insert), so
-- it waits for any run-create that holds LockSelectedProviderForFreeze and blocks the next run-create
-- until the edit commits. Edits run under the per-user secret-mutation lock; a run-create must take
-- LockSecretMutationShared before FOR SHARE on the provider row, or the two lock orders cycle. The
-- caller then inserts the revision this returns. Owner-scoped; a retired provider is not edited
-- (0 rows).
UPDATE model_providers
SET current_revision = current_revision + 1
WHERE id = @id AND owner_user_id = @owner_user_id::uuid AND retired_at IS NULL
RETURNING current_revision;

-- name: PruneModelProviderRevisions :execrows
-- Deletes non-current revisions without a run or frozen eval candidate or reviewer reference (any status).
-- Run this after the edit commits so a run or draft that froze the previous revision
-- under LockModelProviderForShare is visible to this statement.
DELETE FROM model_provider_revisions rev
USING model_providers p
WHERE rev.provider_id = @provider_id
  AND p.id = rev.provider_id
  AND p.owner_user_id = @owner_user_id::uuid
  AND rev.revision <> p.current_revision
  AND NOT EXISTS (
        SELECT 1 FROM runs r
         WHERE r.model_provider_id = rev.provider_id
           AND r.model_provider_revision = rev.revision)
  AND NOT EXISTS (
        SELECT 1 FROM eval_candidates c
         WHERE c.provider_id = rev.provider_id
           AND c.provider_revision = rev.revision)
  AND NOT EXISTS (
        SELECT 1 FROM evals e WHERE
          e.grade_config @> jsonb_build_object('lead_reviewer', jsonb_build_object('provider', rev.provider_id),
                                             'lead_provider_revision', rev.revision)
          OR e.grade_config @> jsonb_build_object('cross_reviewer', jsonb_build_object('provider', rev.provider_id),
                                                'cross_provider_revision', rev.revision));

-- name: LockModelProviderForShare :one
-- The key-attach lock (PRD #4540 R6, the first of the three definition-row locks; run creation now
-- takes LockSelectedProviderForFreeze instead): key PUT takes this share lock, so a concurrent edit
-- (BumpModelProviderRevision, BumpSharedModelProviderRevision) or retirement waits until the key
-- write's transaction ends. owner_user_id is the CALLER: the provider must be visible to them, their own or a shared
-- per-user-key definition.
SELECT p.id, p.current_revision, p.retired_at FROM model_providers p
WHERE p.id = @id
  AND (p.owner_user_id = @owner_user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
FOR SHARE OF p;

-- name: LockSelectedProviderForFreeze :one
-- The freeze lock for run creation (PRD #4540 R6, the third of the three definition-row locks), replacing
-- LockModelProviderForShare in freezeProviderSource: the definition's row FOR SHARE, taken after the
-- per-user secret lock and held through the run insert. FOR SHARE (not KEY SHARE) so it conflicts with the
-- revoker's and the editor's FOR NO KEY UPDATE. It reads by IDENTITY, with no grant term: the caller's
-- selected provider id and scope pair for the frozen engine (Claude: claude_provider_id and
-- claude_provider_scope_id; Codex: codex_provider_id and codex_provider_scope_id), the engine checked, each
-- matched to id and scope_owner_id. It is identity-only for BOTH engines (PRD #5028 M2): there is no
-- ownership or mode term, because the selection's scope pair already bounds what it can name. For Codex,
-- users_codex_provider_scope_check (migration 00538, validated in 00541) limits codex_provider_scope_id to
-- the user's own id or the nil UUID, users_codex_provider_fkey (re-created in 00538, validated in 00541)
-- maps (codex_provider_scope_id, codex_provider_id) to model_providers (scope_owner_id, id), and
-- scope_owner_id is COALESCE(owner_user_id, nil UUID) (model_providers_scope_owner_check, 00524, validated in
-- 00525), so the pair can only name the user's own
-- definition or a shared one with no owner (a per-user-key or an organization-funded definition). Claude has
-- the same chain through users_claude_provider_scope_check and users_claude_provider_fkey (00528, validated in
-- 00530). A locking statement's own predicate is
-- evaluated on its pre-wait snapshot, and whether the caller may USE a shared or organization-funded
-- definition is a grant and key fact, so neither is decided here: the caller re-reads them in a SEPARATE
-- statement once the lock is held
-- (GetUserProviderSource, which reads not_granted for a denied operator selection). Locking by identity
-- is what lets a revoke that committed before this statement still take the lock and then be refused
-- as not_granted, instead of reading as a missing definition. The eval candidate's organization-funded
-- selected-source freeze (evalsvc/credential.go, issue #4900) takes it the same way.
SELECT p.id, p.current_revision, p.retired_at
FROM users u
JOIN model_providers p ON p.engine = @engine
 AND p.id = CASE @engine::text WHEN 'claude' THEN u.claude_provider_id WHEN 'codex' THEN u.codex_provider_id END
 AND p.scope_owner_id = CASE @engine::text WHEN 'claude' THEN u.claude_provider_scope_id WHEN 'codex' THEN u.codex_provider_scope_id END
WHERE u.id = @user_id::uuid
FOR SHARE OF p;

-- name: RenameModelProvider :execrows
UPDATE model_providers SET name = @name WHERE id = @id AND owner_user_id = @owner_user_id::uuid;

-- name: RetireModelProvider :execrows
-- Retiring is idempotent: the first retirement time is kept.
UPDATE model_providers SET retired_at = COALESCE(retired_at, now()) WHERE id = @id AND owner_user_id = @owner_user_id::uuid;

-- name: DeleteModelProvider :execrows
-- Owner-scoped. Cascades to the provider's revisions, probe results and key. Refused with a
-- foreign-key violation (users_claude_provider_fkey / users_codex_provider_fkey, ON DELETE RESTRICT)
-- while any user has the provider selected as their source; the handler maps that to provider_in_use_as_source.
DELETE FROM model_providers WHERE id = @id AND owner_user_id = @owner_user_id::uuid;

-- name: ListModelProvidersForOwner :many
-- Owner-only: the owner's own definitions with their key and the Test evidence for that exact key
-- (the evidence row joins only while its provider revision and key identity and enablement revision
-- are all current). Shared definitions are read through ListVisibleProviders.
SELECT p.id, p.name, p.engine, p.current_revision, p.retired_at, p.created_at,
       r.protocol, r.base_url, r.auth_style, r.model_map,
       k.id AS key_secret_id, k.disabled_at AS key_disabled_at, k.enablement_rev AS key_enablement_rev,
       pr.auth_result AS probe_auth_result, pr.tool_result AS probe_tool_result, pr.probed_at AS probed_at
FROM model_providers p
JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN user_secrets k ON k.user_id = p.owner_user_id AND k.provider_id = p.id
LEFT JOIN model_provider_key_test_results pr ON pr.provider_id = p.id AND pr.user_id = p.owner_user_id
     AND pr.revision = p.current_revision AND pr.key_secret_id = k.id AND pr.key_enablement_rev = k.enablement_rev
WHERE p.owner_user_id = @owner_user_id::uuid
ORDER BY lower(p.name), p.id;

-- name: GetModelProviderForOwner :one
SELECT p.id, p.name, p.engine, p.current_revision, p.retired_at, p.created_at,
       r.protocol, r.base_url, r.auth_style, r.model_map,
       k.id AS key_secret_id, k.disabled_at AS key_disabled_at, k.enablement_rev AS key_enablement_rev,
       pr.auth_result AS probe_auth_result, pr.tool_result AS probe_tool_result, pr.probed_at AS probed_at
FROM model_providers p
JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN user_secrets k ON k.user_id = p.owner_user_id AND k.provider_id = p.id
LEFT JOIN model_provider_key_test_results pr ON pr.provider_id = p.id AND pr.user_id = p.owner_user_id
     AND pr.revision = p.current_revision AND pr.key_secret_id = k.id AND pr.key_enablement_rev = k.enablement_rev
WHERE p.id = @id AND p.owner_user_id = @owner_user_id::uuid;

-- name: ListRunProviderNames :many
-- The current name of the provider each given run was bound to (PRD #4320 run surfaces). The join
-- matches the provider only when it is visible to the RUN'S owner: their own definition, a shared
-- per-user-key one, or an organization-funded one the owner is CURRENTLY granted (all-users or a named
-- grant; PRD #4540 R7). Another user's private definition never resolves, and a revoked owner gets no
-- row, so a name can never cross users or outlive a revoke; a run with no binding, or whose provider
-- row has since been deleted (runs carry no foreign key to model_providers), returns no row.
SELECT r.id AS run_id, p.name
FROM runs r
JOIN model_providers p ON p.id = r.model_provider_id
 AND (p.owner_user_id = r.user_id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')
       OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users
           OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = r.user_id))))
WHERE r.id = ANY(@run_ids::uuid[]);

-- name: UpsertModelProviderProbeResult :execrows
-- LEGACY provider-wide cache, no longer written or read by the current API: Test evidence now lives
-- in model_provider_key_test_results (UpsertProviderKeyTestResult). Kept for the image-only rollback
-- test, which proves an older API image's upsert still works against the retained table.
-- Stores the latest Test probe result for the provider's CURRENT revision only (PRD #4320 section
-- 8): the row is written only while the owner's provider still has that revision as its current
-- one, so a probe that raced an edit (or a retire/delete) writes nothing and returns 0 rows. One
-- row per (provider, revision); a later probe replaces it.
INSERT INTO model_provider_probe_results (provider_id, revision, auth_result, tool_result, probed_at)
SELECT p.id, p.current_revision, @auth_result, @tool_result, now()
FROM model_providers p
WHERE p.id = @provider_id AND p.owner_user_id = @owner_user_id::uuid AND p.current_revision = @revision
ON CONFLICT (provider_id, revision) DO UPDATE
SET auth_result = EXCLUDED.auth_result, tool_result = EXCLUDED.tool_result, probed_at = EXCLUDED.probed_at;

-- name: InsertProviderKeySecret :one
-- Stores the CALLER's gateway key for a definition visible to them (their own, or a shared per-user-key
-- one); derives its kind from the definition's engine. The key is always the caller's, never the
-- admin's: user_id is the caller and provider_scope_id is the definition's scope (the caller's own id,
-- or the nil UUID for a shared definition of either engine).
-- Deliberately NOT InsertUserSecret: that statement forces the first secret of a kind to be the
-- default and the first anthropic_token into the auto-select pool, and a provider key must be
-- neither (is_default=false, auto_eligible=false), so it never enters a default slot, the poller,
-- the weekly reserve or pool selection. provider_id and provider_scope_id are written here and by no
-- UPDATE. The composite foreign key (provider_scope_id, provider_id) keeps the key under a scope the
-- caller may use, and user_secrets_provider_scope_check pins that scope to the caller's id or the
-- shared scope; the unique index user_secrets_one_provider_key allows one key per
-- (user, provider). The label is the provider id.
INSERT INTO user_secrets (user_id, kind, label, is_default, auto_eligible, ciphertext, sealed_with, provider_id, provider_scope_id)
SELECT @user_id::uuid, CASE p.engine WHEN 'claude' THEN 'anthropic_compatible_key' WHEN 'codex' THEN 'openai_compatible_key' END,
       @label, false, false, @ciphertext, @sealed_with, @provider_id, p.scope_owner_id
FROM model_providers p
WHERE p.id = @provider_id
  AND (p.owner_user_id = @user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
RETURNING id, kind, label, is_default, auto_eligible, created_at, updated_at;

-- name: GetProviderKeyForUpdate :one
-- The caller's provider key identity and enablement, locked inside a mutation transaction. user_id
-- is the CALLER; the definition must be visible to them (their own or a shared per-user-key one).
SELECT k.id, k.disabled_at, k.enablement_rev FROM user_secrets k
JOIN model_providers p ON p.id = k.provider_id
 AND (p.owner_user_id = k.user_id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
WHERE k.user_id = $1 AND k.provider_id = $2
  AND k.kind = CASE p.engine WHEN 'claude' THEN 'anthropic_compatible_key' WHEN 'codex' THEN 'openai_compatible_key' END
FOR UPDATE OF k;

-- name: DeleteProviderKeySecret :execrows
DELETE FROM user_secrets
WHERE user_id = $1 AND provider_id = $2 AND kind IN ('anthropic_compatible_key', 'openai_compatible_key');

-- name: GetProviderBindingKeyByID :one
-- A bound run's frozen key, re-read at inherited creation: the secret row by id, owner-scoped.
SELECT id, kind, provider_id, disabled_at, enablement_rev FROM user_secrets
WHERE id = $1 AND user_id = $2;

-- name: LockProviderBindingKeyForShareNowait :one
-- The claim finisher's in-transaction re-check of a PROVIDER-BOUND run's frozen key (PRD #4320
-- module 5, D9), taken under the exact-claim run lock. FOR SHARE blocks a concurrent rotation,
-- disable or delete (which lock the row FOR UPDATE under the owner's secret mutation lock) until the
-- claim decision commits; NOWAIT means the finisher never waits on that writer while holding the
-- run row: a held row is 55P03 and finishRunClaim / finishChatClaim retry the whole transaction.
-- Owner-scoped; a missing row is pgx.ErrNoRows (the key was deleted: stale).
SELECT id, kind, provider_id, disabled_at, enablement_rev FROM user_secrets
WHERE id = $1 AND user_id = $2
FOR SHARE NOWAIT;

-- name: LockProviderBindingRevisionForKeyShareNowait :one
-- The claim finisher's revision read (PRD #4320 module 5, D9): the same SELECT as
-- GetModelProviderRevisionForOwner but FOR KEY SHARE OF r NOWAIT. The finisher already holds the run
-- row and the key row FOR SHARE; a provider delete cascades the revision and key rows in either
-- order, so a BLOCKING revision lock here against a delete mid-cascade can be a lock cycle (40P01,
-- which the finishers do not retry). NOWAIT turns that contention into 55P03, which finishRunClaim /
-- finishChatClaim already retry as a bounded whole-transaction retry. A missing row is
-- pgx.ErrNoRows (stale).
SELECT r.provider_id, r.revision, r.protocol, r.base_url, r.auth_style, r.model_map, p.engine
FROM model_provider_revisions r
JOIN model_providers p ON p.id = r.provider_id
WHERE r.provider_id = @provider_id AND r.revision = @revision
  AND (p.owner_user_id = @owner_user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
FOR KEY SHARE OF r NOWAIT;

-- name: GetModelProviderRevisionForOwner :one
-- A frozen revision of a provider visible to the CALLER (owner_user_id is the caller: their own
-- definition or a shared per-user-key one); inherited creation re-checks the URL against the
-- allowlist. FOR KEY SHARE OF r only protects the prune-FIRST ordering (a prune that
-- already took the row's key lock makes this read wait, then find the row gone): it is released with
-- the transaction and does not by itself keep the revision. What keeps PruneModelProviderRevisions off
-- a revision is the source run row's own reference (model_provider_revision), which stays true while
-- run rows are never deleted.
SELECT r.provider_id, r.revision, r.protocol, r.base_url, r.auth_style, r.model_map, p.engine
FROM model_provider_revisions r
JOIN model_providers p ON p.id = r.provider_id
WHERE r.provider_id = @provider_id AND r.revision = @revision
  AND (p.owner_user_id = @owner_user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
FOR KEY SHARE OF r;

-- name: GetOperatorBindingRevision :one
-- The operator-mode identity twin of GetModelProviderRevisionForOwner (PRD #4540 R8, D14), for the claim's
-- PRELIMINARY decision: the frozen revision of an organization-funded definition, read by identity with
-- credential_mode = 'operator_key', a NULL owner and NO grant term (the grant is a separate read). The
-- per-user-key original keeps its own predicate and misses an operator revision. Same lock strength as the
-- original: FOR KEY SHARE OF r. A missing row is pgx.ErrNoRows (stale). Authorized caller: claim assembly, inherited run creation, the promoter's operator arm,
-- and eval candidate and reviewer freeze and admission (evalsvc, issue #4900), which hold it to commit.
SELECT r.provider_id, r.revision, r.protocol, r.base_url, r.auth_style, r.model_map, p.engine
FROM model_provider_revisions r
JOIN model_providers p ON p.id = r.provider_id
WHERE r.provider_id = @provider_id AND r.revision = @revision
  AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'
FOR KEY SHARE OF r;

-- name: LockOperatorBindingRevisionForKeyShareNowait :one
-- The operator-mode identity twin of LockProviderBindingRevisionForKeyShareNowait (PRD #4540 R8, R9), for
-- the claim finisher's FINAL decision: the same identity read as GetOperatorBindingRevision with the same
-- lock strength as the original, FOR KEY SHARE OF r NOWAIT, so a held row is 55P03 and the finishers'
-- bounded whole-transaction retry applies. A missing row is pgx.ErrNoRows (stale). Authorized caller: the
-- claim finisher and the eval grader-input fence (evalsvc/grade_result.go, issue #4900).
SELECT r.provider_id, r.revision, r.protocol, r.base_url, r.auth_style, r.model_map, p.engine
FROM model_provider_revisions r
JOIN model_providers p ON p.id = r.provider_id
WHERE r.provider_id = @provider_id AND r.revision = @revision
  AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'
FOR KEY SHARE OF r NOWAIT;

-- name: LockOperatorBindingDefinitionForShareNowait :one
-- The final claim decision's definition-row fence (PRD #4540 R9), taken under the finisher's run lock: the
-- organization-funded definition FOR SHARE NOWAIT, by identity and with no grant term. FOR SHARE (not KEY
-- SHARE) conflicts with the revoker's, the editor's and the key writer's FOR NO KEY UPDATE and with the
-- delete's FOR UPDATE, so a revoke or rotation either committed first (seen by the plain reads that follow,
-- under READ COMMITTED) or waits for this decision to commit. NOWAIT turns a held row into 55P03, which the
-- finishers retry; no wait ever spans the run lock. A missing row is pgx.ErrNoRows (stale). Authorized
-- caller: the claim finisher, the eval trial claim check (workersvc/eval_trial_claim.go) and the eval
-- grader-input fence (evalsvc/grade_result.go), issue #4900.
SELECT p.id, p.current_revision, p.retired_at
FROM model_providers p
WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'
FOR SHARE OF p NOWAIT;

-- name: LockOperatorBindingDefinitionForInherit :one
-- The inherited creation's definition-row fence (PRD #4540 R6, D19), taken after the per-user secret lock
-- and held through the successor insert: the organization-funded definition FOR SHARE, by the source run's
-- frozen provider id, with a NULL owner and no grant term. Same strength as the claim's NOWAIT twin
-- (LockOperatorBindingDefinitionForShareNowait) but WITHOUT NOWAIT: creation holds no run lock, so waiting
-- for an in-flight revoke, edit or rotation to commit is safe, and the plain reads that follow then see its
-- committed result under READ COMMITTED. A missing row is pgx.ErrNoRows (stale). Authorized caller:
-- inherited run creation (workersvc/provider_source.go), and eval candidate and reviewer freeze and trial
-- and grade admission (evalsvc/credential.go, issue #4900), which likewise hold no run lock.
SELECT p.id, p.current_revision, p.retired_at
FROM model_providers p
WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'
FOR SHARE OF p;

-- name: GetOperatorBindingGrant :one
-- Whether the run's owner may use an organization-funded definition, in ONE statement: all-users, or an
-- exact named grant for this user (PRD #4540 R5 (e), R8, R9). Both facts are read together so no split read
-- can pair a stale all-users flag with a fresh grant list. Never a lock: a missing grant is protected by the
-- definition-row fence, not by locking an absent row. A missing definition is pgx.ErrNoRows. Authorized
-- caller: the claim's preliminary and final decisions, inherited run creation, the promoter's operator arm,
-- and eval freeze, admission, the eval trial claim check and the eval grader-input fence (issue #4900).
SELECT (p.operator_all_users OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid))::boolean AS granted
FROM model_providers p
WHERE p.id = @provider_id AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key';

-- name: GetUserProviderSource :one
-- The caller's selected source for one engine with everything run creation needs to judge it usable
-- in ONE read: the setting, the provider, its CURRENT revision and the key. Each arm resolves the
-- caller's own definition, a shared per-user-key one, or an organization-funded one the caller is
-- currently granted (PRD #4540 D15; the same R5 (a) predicate) of that engine (p.engine = @engine). The
-- Claude arm reads claude_provider_id and claude_provider_scope_id, the Codex arm codex_provider_id and
-- codex_provider_scope_id (PRD #5028 M2), and the two are otherwise identical. For an organization-funded
-- definition the key facts come from the custody row (identity, revision and enablement only, never the
-- ciphertext) and the caller's user_secrets join is empty, so an organization definition never resolves a
-- personal key. When the selected definition is organization-funded and the caller is NOT granted, p is
-- NULL, so every metadata and key column is NULL, and not_granted is true (the second join d reads no
-- column of the definition). provider_id is always the users row's own setting, so a denied selection
-- still reads as selected. The per-user key join is always the caller's own (k.user_id = u.id), so a
-- shared definition never resolves another user's key. A NULL setting returns a row whose provider columns
-- are all NULL (no rows only for an unknown user). Plain read: the freeze takes LockSecretMutationShared
-- and then LockSelectedProviderForFreeze around its own re-read. Each arm also binds the selection's scope pair
-- (p.scope_owner_id = u.<engine>_provider_scope_id): the users composite foreign keys make it always true on
-- valid data, so it is an identity bind, not a behaviour change.
SELECT u.claude_provider_id AS provider_id,
       p.engine, r.protocol, p.current_revision, p.retired_at,
       r.base_url, r.auth_style, r.model_map,
       k.id AS key_secret_id, k.kind AS key_kind, k.provider_id AS key_provider_id,
       k.disabled_at AS key_disabled_at, k.enablement_rev AS key_enablement_rev,
       p.credential_mode AS credential_mode,
       (d.id IS NOT NULL)::boolean AS not_granted,
       cust.id AS operator_key_id, cust.key_rev AS operator_key_rev, cust.disabled_at AS operator_key_disabled_at
FROM users u
LEFT JOIN model_providers p ON p.id = u.claude_provider_id AND p.scope_owner_id = u.claude_provider_scope_id
 AND (p.owner_user_id = u.id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')
       OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users
           OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id)))) AND p.engine = @engine
LEFT JOIN model_providers d ON d.id = u.claude_provider_id AND d.scope_owner_id = u.claude_provider_scope_id AND p.id IS NULL
 AND d.owner_user_id IS NULL AND d.credential_mode = 'operator_key' AND d.engine = @engine
LEFT JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN user_secrets k ON k.user_id = u.id AND k.provider_id = p.id AND p.credential_mode IS DISTINCT FROM 'operator_key'
 AND k.kind = CASE p.engine WHEN 'claude' THEN 'anthropic_compatible_key' WHEN 'codex' THEN 'openai_compatible_key' END
LEFT JOIN model_provider_operator_keys cust ON cust.provider_id = p.id AND p.credential_mode = 'operator_key'
WHERE u.id = @id AND @engine::text = 'claude'
UNION ALL
SELECT u.codex_provider_id AS provider_id,
       p.engine, r.protocol, p.current_revision, p.retired_at,
       r.base_url, r.auth_style, r.model_map,
       k.id AS key_secret_id, k.kind AS key_kind, k.provider_id AS key_provider_id,
       k.disabled_at AS key_disabled_at, k.enablement_rev AS key_enablement_rev,
       p.credential_mode AS credential_mode,
       (d.id IS NOT NULL)::boolean AS not_granted,
       cust.id AS operator_key_id, cust.key_rev AS operator_key_rev, cust.disabled_at AS operator_key_disabled_at
FROM users u
LEFT JOIN model_providers p ON p.id = u.codex_provider_id AND p.scope_owner_id = u.codex_provider_scope_id
 AND (p.owner_user_id = u.id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')
       OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users
           OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id)))) AND p.engine = @engine
LEFT JOIN model_providers d ON d.id = u.codex_provider_id AND d.scope_owner_id = u.codex_provider_scope_id AND p.id IS NULL
 AND d.owner_user_id IS NULL AND d.credential_mode = 'operator_key' AND d.engine = @engine
LEFT JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN user_secrets k ON k.user_id = u.id AND k.provider_id = p.id AND p.credential_mode IS DISTINCT FROM 'operator_key'
 AND k.kind = CASE p.engine WHEN 'claude' THEN 'anthropic_compatible_key' WHEN 'codex' THEN 'openai_compatible_key' END
LEFT JOIN model_provider_operator_keys cust ON cust.provider_id = p.id AND p.credential_mode = 'operator_key'
WHERE u.id = @id AND @engine::text = 'codex';


-- name: GetUserProviderLaneSources :one
-- One owner snapshot, without opening keys or resolving either source.
SELECT claude_provider_id, codex_provider_id FROM users WHERE id = $1;

-- name: GetUserJudgeLanePolicy :one
-- The judge's authoritative creation decision (PRD #4322 M1a): the pin policy and both lane sources in
-- one statement, read under the shared secret-mutation lock so every writer of these four columns is excluded.
SELECT judge_anthropic_bind_mode, judge_anthropic_secret_id, claude_provider_id, codex_provider_id FROM users WHERE id = $1;

-- name: SetUserProviderSource :one
-- Sets or clears (NULL) the caller's source for one engine; a NULL provider_id CLEARS the setting and
-- the engine must be named. The Claude branch accepts a definition visible to the caller (their own,
-- a shared per-user-key one, or an organization-funded one the caller is granted: PRD #4540 R5 (a)) and writes claude_provider_scope_id from that definition in the same
-- statement (NULL when clearing); the Codex branch likewise writes codex_provider_scope_id from the
-- definition and never touches the Claude scope. Each branch accepts a definition of its own engine
-- that the caller may use, by the same R5 (a) predicate on both engines (the caller's own, a shared
-- per-user-key one or a granted organization-funded one; Codex joined the organization-funded term in
-- PRD #5028 M2). A definition of the other engine is
-- refused (no row). The scope checks and composite foreign keys together (users_claude_provider_scope_check
-- and users_claude_provider_fkey, users_codex_provider_scope_check and users_codex_provider_fkey, with
-- model_providers_scope_owner_check) only limit a selection to the caller's own definition or an unowned
-- shared one; no constraint can see a grant, so this statement's grant term is the only grant check inside
-- the write (the handler's GetVisibleProviderForUse pre-read is the primary refusal, and the freeze
-- re-reads the grant). Usability is
-- checked by the caller, which holds the user's secret-mutation lock.
UPDATE users u
SET claude_provider_id = CASE WHEN @engine::text = 'claude' THEN sqlc.narg('provider_id')::uuid ELSE claude_provider_id END,
    claude_provider_scope_id = CASE WHEN @engine::text = 'claude'
        THEN (SELECT sp.scope_owner_id FROM model_providers sp WHERE sp.id = sqlc.narg('provider_id')::uuid)
        ELSE claude_provider_scope_id END,
    codex_provider_id = CASE WHEN @engine::text = 'codex' THEN sqlc.narg('provider_id')::uuid ELSE codex_provider_id END,
    codex_provider_scope_id = CASE WHEN @engine::text = 'codex'
        THEN (SELECT sp.scope_owner_id FROM model_providers sp WHERE sp.id = sqlc.narg('provider_id')::uuid)
        ELSE codex_provider_scope_id END
WHERE u.id = @id AND @engine::text IN ('claude', 'codex')
  AND (sqlc.narg('provider_id')::uuid IS NULL
       OR (@engine::text = 'claude' AND EXISTS (
            SELECT 1 FROM model_providers p WHERE p.id = sqlc.narg('provider_id')::uuid
              AND (p.owner_user_id = u.id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')
       OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users
           OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id))))
              AND p.engine = 'claude'))
       OR (@engine::text = 'codex' AND EXISTS (
            SELECT 1 FROM model_providers p WHERE p.id = sqlc.narg('provider_id')::uuid
              AND (p.owner_user_id = u.id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')
       OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users
           OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id))))
              AND p.engine = 'codex')))
RETURNING claude_provider_id, codex_provider_id;

-- name: ListVisibleProviders :many
-- Every definition visible to the CALLER: their own (either engine), the shared per-user-key
-- catalogue (either engine) and the organization-funded definitions they are granted (all-users or a
-- named grant; PRD #4540 R5 (a)). For an organization-funded row the key columns are empty (no personal
-- key) and the custody join projects presence and disabled only (R5 (b)): never the ciphertext, the
-- custody id, key_rev or set_by. The key and the Test evidence are always the CALLER's: the key join is
-- (caller, definition, the engine's key kind) and the evidence joins only while its provider revision,
-- key identity and key enablement revision are all current, so a rotated or edited definition reads as
-- not tested and another user's key or result never appears. owner_user_id is NULL on a shared row.
SELECT p.id, p.name, p.engine, p.current_revision, p.retired_at, p.created_at,
       p.credential_mode, p.owner_user_id,
       r.protocol, r.base_url, r.auth_style, r.model_map,
       k.id AS key_secret_id, k.disabled_at AS key_disabled_at, k.enablement_rev AS key_enablement_rev,
       t.auth_result AS probe_auth_result, t.tool_result AS probe_tool_result, t.probed_at AS probed_at,
       (cust.provider_id IS NOT NULL)::boolean AS operator_key_present,
       cust.disabled_at AS operator_key_disabled_at
FROM model_providers p
JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN model_provider_operator_keys cust ON cust.provider_id = p.id AND p.credential_mode = 'operator_key'
LEFT JOIN user_secrets k ON k.user_id = @user_id::uuid AND k.provider_id = p.id AND p.credential_mode IS DISTINCT FROM 'operator_key'
     AND k.kind = CASE p.engine WHEN 'claude' THEN 'anthropic_compatible_key' WHEN 'codex' THEN 'openai_compatible_key' END
LEFT JOIN model_provider_key_test_results t ON t.provider_id = p.id AND t.user_id = @user_id::uuid
     AND t.revision = p.current_revision AND t.key_secret_id = k.id AND t.key_enablement_rev = k.enablement_rev
WHERE (p.owner_user_id = @user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')
       OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users
           OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid))))
ORDER BY lower(p.name), p.id;

-- name: ListScheduleProviderNames :many
-- Resolve names for the caller's saved selections without collecting deleted provider IDs.
SELECT p.id, p.name
FROM model_providers p
WHERE p.credential_mode IS DISTINCT FROM 'operator_key'
  AND (p.owner_user_id = @user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
  AND EXISTS (
      SELECT 1 FROM run_schedules s
      WHERE s.user_id = @user_id::uuid AND s.provider_choice_id = p.id AND s.provider_choice_mode = 'named'
        AND (sqlc.narg('schedule_id')::uuid IS NULL OR s.id = sqlc.narg('schedule_id')::uuid)
  );

-- name: GetVisibleProviderForUse :one
-- One definition visible to the CALLER, with the same columns and caller-bound key and evidence joins
-- as ListVisibleProviders. A private definition of another user, or an organization-funded one the caller
-- is not (or no longer) granted, is no row (the same 404 to the caller).
SELECT p.id, p.name, p.engine, p.current_revision, p.retired_at, p.created_at,
       p.credential_mode, p.owner_user_id,
       r.protocol, r.base_url, r.auth_style, r.model_map,
       k.id AS key_secret_id, k.disabled_at AS key_disabled_at, k.enablement_rev AS key_enablement_rev,
       t.auth_result AS probe_auth_result, t.tool_result AS probe_tool_result, t.probed_at AS probed_at,
       (cust.provider_id IS NOT NULL)::boolean AS operator_key_present,
       cust.disabled_at AS operator_key_disabled_at
FROM model_providers p
JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN model_provider_operator_keys cust ON cust.provider_id = p.id AND p.credential_mode = 'operator_key'
LEFT JOIN user_secrets k ON k.user_id = @user_id::uuid AND k.provider_id = p.id AND p.credential_mode IS DISTINCT FROM 'operator_key'
     AND k.kind = CASE p.engine WHEN 'claude' THEN 'anthropic_compatible_key' WHEN 'codex' THEN 'openai_compatible_key' END
LEFT JOIN model_provider_key_test_results t ON t.provider_id = p.id AND t.user_id = @user_id::uuid
     AND t.revision = p.current_revision AND t.key_secret_id = k.id AND t.key_enablement_rev = k.enablement_rev
WHERE p.id = @id
  AND (p.owner_user_id = @user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')
       OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users
           OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid))));

-- name: LockProviderForSelect :one
-- The select lock of setMyProviderSource (PRD #4540 R6, the second of the three definition-row locks): the
-- definition's row FOR SHARE, taken after the per-user secret lock. It admits the caller's own definition,
-- a shared per-user-key one, or an organization-funded one with all-users or an exact grant, so it takes the
-- same R5 (a) predicate as the readers. Revoke, edit and retire take the row FOR NO KEY UPDATE, which
-- conflicts, so select and revoke serialize. A locking statement's own predicate is evaluated on its
-- pre-wait snapshot, so this one is NOT the authority: the caller re-reads grant and usability in a
-- SEPARATE statement after the lock (GetVisibleProviderForUse, then the selected-source resolver).
SELECT p.id, p.current_revision, p.retired_at FROM model_providers p
WHERE p.id = @id
  AND (p.owner_user_id = @user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')
       OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users
           OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid))))
FOR SHARE OF p;

-- name: LockVisibleProviderForKeyMutation :one
-- Enable, disable and delete take the visible definition's FOR KEY SHARE lock before the
-- caller's key row. It blocks a definition delete, and retired definitions remain eligible.
-- Key PUT instead takes LockModelProviderForShare to fence retirement and edits.
SELECT p.id, p.engine, p.current_revision, p.retired_at, p.credential_mode, p.owner_user_id
FROM model_providers p
WHERE p.id = @id
  AND (p.owner_user_id = @user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
FOR KEY SHARE OF p;

-- name: LockVisibleProviderForEvidence :one
-- First half of the Test evidence fence, run in one short transaction AFTER the probe returns (no lock
-- spans the dial): the definition must still be visible to the CALLER, still at the probed revision and
-- not retired. FOR SHARE (not KEY SHARE) so a revision bump, which takes FOR NO KEY UPDATE, waits for
-- this transaction instead of committing past it. Followed by LockProviderKeyForEvidence, then
-- UpsertProviderKeyTestResult.
SELECT p.id, p.engine, p.current_revision
FROM model_providers p
WHERE p.id = @id
  AND (p.owner_user_id = @user_id::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
  AND p.current_revision = @revision
  AND p.retired_at IS NULL
FOR SHARE OF p;

-- name: LockProviderKeyForEvidence :one
-- Second half of the Test evidence fence: the caller's key row for this definition, locked FOR SHARE,
-- only while it is the exact key the probe used (same row id and enablement revision) and enabled. A
-- rotation, disable or delete that committed first finds no row here; one still in flight holds the row
-- FOR UPDATE, so this waits for it and re-checks (READ COMMITTED), which also finds no row. Identity
-- is the exact key row id and provider id: it takes no visibility predicate because the provider lock
-- just before it already proved visibility.
SELECT k.id, k.enablement_rev FROM user_secrets k
WHERE k.id = @key_id AND k.user_id = @user_id AND k.provider_id = @provider_id
  AND k.enablement_rev = @key_rev AND k.disabled_at IS NULL
FOR SHARE;

-- name: UpsertProviderKeyTestResult :exec
-- Records the Test evidence for one (provider, user): the exact tuple the probe ran against. Called only
-- after LockVisibleProviderForEvidence and LockProviderKeyForEvidence both returned a row in the same
-- transaction; the foreign keys (provider revision, user, user key) are the structural backstop.
INSERT INTO model_provider_key_test_results (provider_id, user_id, revision, key_secret_id, key_enablement_rev, auth_result, tool_result, probed_at)
VALUES (@provider_id, @user_id, @revision, @key_secret_id, @key_enablement_rev, @auth_result, @tool_result, now())
ON CONFLICT (provider_id, user_id) DO UPDATE
SET revision = EXCLUDED.revision, key_secret_id = EXCLUDED.key_secret_id,
    key_enablement_rev = EXCLUDED.key_enablement_rev, auth_result = EXCLUDED.auth_result,
    tool_result = EXCLUDED.tool_result, probed_at = EXCLUDED.probed_at;

-- name: LockSharedModelProviderCatalogue :exec
-- Serializes shared-definition creates so the shared cap (retired definitions included) cannot be passed
-- twice by two concurrent admins under READ COMMITTED: create runs this lock, then
-- CountSharedModelProviders, then InsertSharedModelProvider. The same advisory class as
-- LockModelProviderOwner (1970957680, store.ModelProviderOwnerLockClass), keyed by the nil UUID, which
-- no real owner can use (model_providers_owner_not_nil_check). XACT-scoped: it must run on a
-- transaction-bound Queries. Shared admin edits take NO per-user secret-mutation lock, and no lock
-- other than the definition row's own.
-- Authorized caller: the admin create path (cookie + CSRF) only.
SELECT pg_advisory_xact_lock(
    1970957680,
    hashtext('00000000-0000-0000-0000-000000000000')
);

-- name: CountSharedModelProviders :one
-- The shared cap count: retired definitions included (retiring must not free a slot), and both
-- credential modes (an organization-funded definition holds a slot too). Run under
-- LockSharedModelProviderCatalogue. Authorized caller: the admin create path.
SELECT count(*) FROM model_providers WHERE owner_user_id IS NULL AND credential_mode IN ('per_user_key', 'operator_key');

-- name: InsertSharedModelProvider :one
-- A shared definition of the named engine (claude or codex): NULL owner, per-user-key mode, the nil
-- shared scope. The handler validates the engine; the CHECKs
-- (model_providers_shared_mode_check, _shared_engine_check, _scope_owner_check) enforce the same shape.
-- Authorized caller: the admin create path.
INSERT INTO model_providers (owner_user_id, name, engine, current_revision, credential_mode, scope_owner_id)
VALUES (NULL, @name, @engine, 1, 'per_user_key', '00000000-0000-0000-0000-000000000000'::uuid)
RETURNING id, owner_user_id, name, engine, current_revision, retired_at, created_at, credential_mode, scope_owner_id;

-- name: InsertSharedOperatorModelProvider :one
-- An organization-funded shared definition: NULL owner, operator-key mode, the named engine, and the nil
-- shared scope. Its key is held in model_provider_operator_keys. Authorized caller: the admin create path.
INSERT INTO model_providers (owner_user_id, name, engine, current_revision, credential_mode, scope_owner_id)
VALUES (NULL, @name, @engine, 1, 'operator_key', '00000000-0000-0000-0000-000000000000'::uuid)
RETURNING id, owner_user_id, name, engine, current_revision, retired_at, created_at, credential_mode, scope_owner_id;

-- name: LockSharedModelProviderForEdit :one
-- The edit transaction's first statement for a shared definition: FOR NO KEY UPDATE takes the same lock
-- the bump and the rename would, so the order is fixed up front and a concurrent run-create share lock
-- (LockSelectedProviderForFreeze) waits for the edit. No per-user lock is involved. A retired definition is
-- returned so the handler can refuse it with the right error. operator_all_users is the previous value the
-- grant writes report, read under this lock. Authorized callers: admin edit, key writes, grant writes.
SELECT p.id, p.name, p.engine, p.current_revision, p.retired_at, p.credential_mode, p.operator_all_users FROM model_providers p
WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key')
FOR NO KEY UPDATE OF p;

-- name: LockSharedModelProviderForDelete :one
-- The delete transaction's first statement for a shared definition: FOR UPDATE conflicts with every other
-- row lock (including the KEY SHARE of key mutations and the FOR SHARE of run creation and evidence), so
-- the selection and key counts that follow cannot change before the delete commits. Authorized caller:
-- admin delete.
SELECT p.id, p.name, p.current_revision, p.retired_at FROM model_providers p
WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key')
FOR UPDATE OF p;

-- name: BumpSharedModelProviderRevision :one
-- Advances a shared definition's current_revision (the caller then inserts that revision). A retired
-- definition is not edited (0 rows). Authorized caller: admin edit, after LockSharedModelProviderForEdit.
UPDATE model_providers
SET current_revision = current_revision + 1
WHERE id = @id AND owner_user_id IS NULL AND credential_mode IN ('per_user_key', 'operator_key') AND retired_at IS NULL
RETURNING current_revision;

-- name: RenameSharedModelProvider :execrows
-- Authorized caller: admin edit. A case-insensitive name collision is a unique violation
-- (model_providers_shared_name_lower_key).
UPDATE model_providers SET name = @name
WHERE id = @id AND owner_user_id IS NULL AND credential_mode IN ('per_user_key', 'operator_key');

-- name: RetireSharedModelProvider :execrows
-- Idempotent: the first retirement time is kept. Authorized caller: admin retire.
UPDATE model_providers SET retired_at = COALESCE(retired_at, now())
WHERE id = @id AND owner_user_id IS NULL AND credential_mode IN ('per_user_key', 'operator_key');

-- name: PruneSharedModelProviderRevisions :execrows
-- Applies the same run, eval candidate and reviewer retention as PruneModelProviderRevisions.
-- Run this after the edit commits.
-- Authorized caller: admin edit.
DELETE FROM model_provider_revisions rev
USING model_providers p
WHERE rev.provider_id = @id
  AND p.id = rev.provider_id
  AND p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key')
  AND rev.revision <> p.current_revision
  AND NOT EXISTS (
        SELECT 1 FROM runs r
         WHERE r.model_provider_id = rev.provider_id
           AND r.model_provider_revision = rev.revision)
  AND NOT EXISTS (
        SELECT 1 FROM eval_candidates c
         WHERE c.provider_id = rev.provider_id
           AND c.provider_revision = rev.revision)
  AND NOT EXISTS (
        SELECT 1 FROM evals e WHERE
          e.grade_config @> jsonb_build_object('lead_reviewer', jsonb_build_object('provider', rev.provider_id),
                                             'lead_provider_revision', rev.revision)
          OR e.grade_config @> jsonb_build_object('cross_reviewer', jsonb_build_object('provider', rev.provider_id),
                                                'cross_provider_revision', rev.revision));

-- name: DeleteSharedProviderKeys :many
-- Deletes every user's key attached to one shared definition and returns the ids, so the delete's
-- warning and audit record the exact count under the same provider lock. The shared scope is the nil
-- UUID, which only a shared definition's key (either engine) may carry. The cascading foreign keys then remove their Test
-- evidence. Authorized caller: admin delete, after LockSharedModelProviderForDelete and a zero
-- CountSharedProviderSelections.
DELETE FROM user_secrets
WHERE provider_id = @id::uuid AND provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid
RETURNING id;

-- name: CountSharedProviderSelections :one
-- How many users have this shared definition selected as their source, in either engine's lane. A
-- delete is refused while it is above zero (users_claude_provider_fkey and users_codex_provider_fkey are
-- ON DELETE RESTRICT as the structural backstop). Authorized caller: admin delete.
SELECT count(*) FROM users
WHERE (claude_provider_id = @id::uuid AND claude_provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid)
   OR (codex_provider_id = @id::uuid AND codex_provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid);

-- name: DeleteSharedModelProvider :execrows
-- Cascades to the definition's revisions and legacy probe rows. Refused with a foreign-key violation
-- while any user has it selected. Authorized caller: admin delete.
DELETE FROM model_providers WHERE id = @id AND owner_user_id IS NULL AND credential_mode IN ('per_user_key', 'operator_key');

-- name: ListSharedModelProvidersAdmin :many
-- The shared catalogue as an admin sees it: the current revision's fields and two counts, and for an
-- organization-funded definition whether its key is set, enabled and when, plus the Test evidence for
-- that exact key, the all-users switch and the named-grant count (no user ids). Never a key, its ciphertext, its revision or a per-user result. Authorized caller: admin list (cookie, or the admin-read token).
SELECT p.id, p.name, p.engine, p.current_revision, p.retired_at, p.created_at,
       p.credential_mode, p.operator_all_users,
       (SELECT count(*) FROM model_provider_grants g WHERE g.provider_id = p.id)::bigint AS named_grant_count,
       r.protocol, r.base_url, r.auth_style, r.model_map,
       COALESCE(su.n, 0)::bigint AS selected_user_count,
       COALESCE(ak.n, 0)::bigint AS attached_key_count,
       (cust.provider_id IS NOT NULL)::boolean AS operator_key_present,
       cust.disabled_at AS operator_key_disabled_at,
       cust.set_at AS operator_key_set_at,
       cev.auth_result, cev.tool_result, cev.probed_at
FROM model_providers p
JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN model_provider_operator_keys cust ON cust.provider_id = p.id
LEFT JOIN model_provider_operator_key_test_results cev ON cev.provider_id = p.id AND cev.revision = p.current_revision
     AND cev.key_id = cust.id AND cev.key_rev = cust.key_rev AND p.retired_at IS NULL
LEFT JOIN (SELECT sel.pid, count(*) AS n FROM (
              SELECT id AS uid, claude_provider_id AS pid FROM users
               WHERE claude_provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid
              UNION
              SELECT id AS uid, codex_provider_id AS pid FROM users
               WHERE codex_provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid) sel
            GROUP BY sel.pid) su ON su.pid = p.id
LEFT JOIN (SELECT provider_id AS pid, count(*) AS n FROM user_secrets
            WHERE provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid
            GROUP BY provider_id) ak ON ak.pid = p.id
WHERE p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key')
ORDER BY lower(p.name), p.id;

-- name: GetSharedModelProviderAdmin :one
-- One shared definition as ListSharedModelProvidersAdmin returns it. Authorized caller: admin get.
SELECT p.id, p.name, p.engine, p.current_revision, p.retired_at, p.created_at,
       p.credential_mode, p.operator_all_users,
       (SELECT count(*) FROM model_provider_grants g WHERE g.provider_id = p.id)::bigint AS named_grant_count,
       r.protocol, r.base_url, r.auth_style, r.model_map,
       COALESCE(su.n, 0)::bigint AS selected_user_count,
       COALESCE(ak.n, 0)::bigint AS attached_key_count,
       (cust.provider_id IS NOT NULL)::boolean AS operator_key_present,
       cust.disabled_at AS operator_key_disabled_at,
       cust.set_at AS operator_key_set_at,
       cev.auth_result, cev.tool_result, cev.probed_at
FROM model_providers p
JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN model_provider_operator_keys cust ON cust.provider_id = p.id
LEFT JOIN model_provider_operator_key_test_results cev ON cev.provider_id = p.id AND cev.revision = p.current_revision
     AND cev.key_id = cust.id AND cev.key_rev = cust.key_rev AND p.retired_at IS NULL
LEFT JOIN (SELECT sel.pid, count(*) AS n FROM (
              SELECT id AS uid, claude_provider_id AS pid FROM users
               WHERE claude_provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid
              UNION
              SELECT id AS uid, codex_provider_id AS pid FROM users
               WHERE codex_provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid) sel
            GROUP BY sel.pid) su ON su.pid = p.id
LEFT JOIN (SELECT provider_id AS pid, count(*) AS n FROM user_secrets
            WHERE provider_scope_id = '00000000-0000-0000-0000-000000000000'::uuid
            GROUP BY provider_id) ak ON ak.pid = p.id
WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key');

-- name: LockOperatorProviderKeyForWrite :one
-- The organization key's identity, revision and enablement, locked FOR UPDATE inside a key write or a
-- definition delete. It reads no ciphertext. A key write takes the definition's edit lock first, so the
-- order is always definition then key; a delete takes it as a presence read, and no row (pgx.ErrNoRows)
-- means no key is set. Authorized callers: the admin key writes and admin delete.
SELECT id, key_rev, disabled_at FROM model_provider_operator_keys
WHERE provider_id = @provider_id
FOR UPDATE;

-- name: InsertOperatorProviderKey :one
-- Sets the organization key of a definition: the first key only (provider_id is unique). key_rev comes
-- from the column default, the one sequence every write to custody draws from. The caller seals the key
-- with operatorkey.Seal. Authorized caller: admin key set, after LockSharedModelProviderForEdit.
INSERT INTO model_provider_operator_keys (provider_id, ciphertext, set_by)
VALUES (@provider_id, @ciphertext, @set_by)
RETURNING id, key_rev, disabled_at, set_at;

-- name: ReplaceOperatorProviderKey :one
-- Replaces the sealed key in place: a new key_rev from the sequence, the setter and the time, and the
-- enablement kept as it was. Authorized caller: admin key replace, after LockOperatorProviderKeyForWrite.
UPDATE model_provider_operator_keys
SET ciphertext = @ciphertext, key_rev = nextval('model_provider_operator_key_rev_seq'), set_by = @set_by, set_at = now()
WHERE provider_id = @provider_id
RETURNING id, key_rev, disabled_at, set_at;

-- name: DisableOperatorProviderKey :execrows
-- Disabling is a state change: it draws a new key_rev. Disabling a disabled key matches no row, so a
-- repeat leaves key_rev alone. Authorized caller: admin key disable, after LockOperatorProviderKeyForWrite.
UPDATE model_provider_operator_keys
SET disabled_at = now(), key_rev = nextval('model_provider_operator_key_rev_seq')
WHERE provider_id = @provider_id AND disabled_at IS NULL;

-- name: EnableOperatorProviderKey :execrows
-- Enabling is a state change: it draws a new key_rev. Enabling an enabled key matches no row.
-- Authorized caller: admin key enable, after LockOperatorProviderKeyForWrite.
UPDATE model_provider_operator_keys
SET disabled_at = NULL, key_rev = nextval('model_provider_operator_key_rev_seq')
WHERE provider_id = @provider_id AND disabled_at IS NOT NULL;

-- name: DeleteOperatorProviderKey :execrows
-- Removes the organization key and, through the foreign key, its Test evidence. A later set inserts a
-- new row with a new id and a larger key_rev. Authorized caller: admin key delete, which holds
-- LockSharedModelProviderForEdit first and then LockOperatorProviderKeyForWrite.
DELETE FROM model_provider_operator_keys WHERE provider_id = @provider_id;

-- name: GetOperatorProviderKeyForTest :one
-- The ONE read of the sealed organization key, for the admin Test probe. It matches only the exact key
-- the probe captured (row id, definition and key_rev) while it is enabled, so a replaced, disabled or
-- deleted key reads as no row. Authorized caller: admin Test.
SELECT ciphertext, key_rev FROM model_provider_operator_keys
WHERE id = @id AND provider_id = @provider_id AND key_rev = @key_rev AND disabled_at IS NULL;

-- name: GetOperatorProviderKeyIdentity :one
-- The organization key's identity, revision and enablement by definition, a plain read with no lock and no
-- ciphertext (PRD #4540 R8, R9): the claim's preliminary decision compares it to the run's frozen
-- binding, and the final decision re-reads it under the definition-row fence. No row (pgx.ErrNoRows) means
-- no key is set. Authorized caller: claim assembly, the claim finisher, inherited run creation, the promoter's operator arm,
-- and eval freeze, admission and the eval grader-input fence (issue #4900).
SELECT id, key_rev, disabled_at FROM model_provider_operator_keys
WHERE provider_id = @provider_id;

-- name: GetOperatorProviderKeyForClaim :one
-- The ONE read of the sealed organization key at claim (PRD #4540 R5 (d), R9), after the preliminary
-- decision allowed it. It matches only the exact key the run froze (row id, definition and key_rev) while
-- it is enabled, so a replaced, disabled or deleted key reads as no row (stale). Authorized caller: claim
-- assembly.
SELECT ciphertext, key_rev FROM model_provider_operator_keys
WHERE id = @id AND provider_id = @provider_id AND key_rev = @key_rev AND disabled_at IS NULL;

-- name: GetOperatorProviderForTest :one
-- The admin Test probe's snapshot of an organization-funded definition in one statement: whether it is
-- retired, its current revision and that revision's profile, and the key's identity, revision and
-- enablement (all NULL when no key is set). It never returns ciphertext. Authorized caller: admin Test.
SELECT p.id, p.name, p.engine, p.current_revision, p.retired_at,
       r.protocol, r.base_url, r.auth_style, r.model_map,
       cust.id AS key_id, cust.key_rev AS key_rev, cust.disabled_at AS key_disabled_at
FROM model_providers p
JOIN model_provider_revisions r ON r.provider_id = p.id AND r.revision = p.current_revision
LEFT JOIN model_provider_operator_keys cust ON cust.provider_id = p.id
WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key';

-- name: LockOperatorProviderForEvidence :one
-- First half of the admin Test evidence fence, in one short transaction AFTER the probe returns: the
-- definition must still be an organization-funded one at the probed revision and not retired. FOR SHARE
-- (not KEY SHARE) so a revision bump, which takes FOR NO KEY UPDATE, waits for this transaction instead
-- of committing past it. Followed by LockOperatorProviderKeyForEvidence, then
-- UpsertOperatorProviderKeyTestResult. Authorized caller: admin Test.
SELECT p.id, p.current_revision
FROM model_providers p
WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'
  AND p.current_revision = @revision
  AND p.retired_at IS NULL
FOR SHARE OF p;

-- name: LockOperatorProviderKeyForEvidence :one
-- Second half of the admin Test evidence fence: the exact key row the probe used, locked FOR SHARE, only
-- while it is at the probed key_rev and enabled. Every supported organization-key write (set, replace,
-- enable, disable, delete) takes the definition FOR NO KEY UPDATE before the key row, and a definition
-- delete takes it FOR UPDATE first; both conflict with LockOperatorProviderForEvidence's FOR SHARE, which
-- this transaction already holds, so contention with those writes serializes at the definition lock.
-- Under READ COMMITTED this statement's snapshot is taken after that lock was granted, so it sees the
-- committed key state and finds no row if the probed key id, key_rev or enablement no longer matches (a
-- no-op enable or disable changes none of them); a committed definition delete already left the first
-- half with no row. The key-row FOR SHARE still waits, bounded by lock_timeout, on a conflicting lock on
-- this row taken without the definition lock, and once acquired is held until the transaction ends.
-- Authorized caller: admin Test.
SELECT k.id, k.key_rev FROM model_provider_operator_keys k
WHERE k.id = @key_id AND k.provider_id = @provider_id AND k.key_rev = @key_rev AND k.disabled_at IS NULL
FOR SHARE;

-- name: UpsertOperatorProviderKeyTestResult :exec
-- Records the Test evidence for one definition: the exact tuple the probe ran against. Called only after
-- LockOperatorProviderForEvidence and LockOperatorProviderKeyForEvidence both returned a row in the same
-- transaction; the foreign keys (revision, custody) are the structural backstop. Authorized caller: admin Test.
INSERT INTO model_provider_operator_key_test_results (provider_id, revision, key_id, key_rev, auth_result, tool_result, probed_at, probed_by)
VALUES (@provider_id, @revision, @key_id, @key_rev, @auth_result, @tool_result, now(), @probed_by)
ON CONFLICT (provider_id) DO UPDATE
SET revision = EXCLUDED.revision, key_id = EXCLUDED.key_id, key_rev = EXCLUDED.key_rev,
    auth_result = EXCLUDED.auth_result, tool_result = EXCLUDED.tool_result,
    probed_at = EXCLUDED.probed_at, probed_by = EXCLUDED.probed_by;

-- name: LockUserForGrant :one
-- Locks the grantee's user row FOR KEY SHARE, so a concurrent user delete waits and a deleted user reads
-- as no row (pgx.ErrNoRows, mapped to 404 user_not_found). Taken after LockSharedModelProviderForEdit.
-- Authorized caller: admin grant add.
SELECT 1::int AS one FROM users WHERE id = @user_id FOR KEY SHARE;

-- name: CountModelProviderGrants :one
-- The named-grant count of one definition, for the 10,000 cap. Authorized caller: admin grant add, after
-- LockSharedModelProviderForEdit.
SELECT count(*)::bigint AS named_grant_count FROM model_provider_grants WHERE provider_id = @provider_id;

-- name: HasModelProviderGrant :one
-- Whether one named grant exists, so a repeat PUT at the cap is a 204 and not a cap refusal. Authorized
-- caller: admin grant add, after LockSharedModelProviderForEdit.
SELECT EXISTS (SELECT 1 FROM model_provider_grants WHERE provider_id = @provider_id AND user_id = @user_id)::boolean AS granted;

-- name: InsertModelProviderGrant :execrows
-- Adds one named recipient; an existing grant matches nothing (0 rows), so a repeat is idempotent.
-- Authorized caller: admin grant add, after LockSharedModelProviderForEdit and LockUserForGrant.
INSERT INTO model_provider_grants (provider_id, user_id)
VALUES (@provider_id, @user_id)
ON CONFLICT DO NOTHING;

-- name: DeleteModelProviderGrant :execrows
-- Removes one named recipient; an absent grant is 0 rows. Authorized caller: admin grant remove.
DELETE FROM model_provider_grants WHERE provider_id = @provider_id AND user_id = @user_id;

-- name: DeleteAllModelProviderGrants :execrows
-- Removes every named recipient of one definition and returns how many. Authorized caller: admin revoke.
DELETE FROM model_provider_grants WHERE provider_id = @provider_id;

-- name: ListModelProviderGrantsPage :many
-- One keyset page of a definition's named recipients, ordered by user_id after the cursor. The caller asks
-- for limit+1 rows to know whether another page exists. Authorized caller: admin grant reader.
SELECT user_id FROM model_provider_grants
WHERE provider_id = @provider_id AND user_id > @after_user_id::uuid
ORDER BY user_id
LIMIT @page_limit::int;

-- name: SetOperatorAllUsers :execrows
-- Sets the all-users switch of an organization-funded shared definition; the CHECK
-- model_providers_operator_all_users_check is the structural backstop. Authorized callers: admin
-- all-users and admin revoke, after LockSharedModelProviderForEdit.
UPDATE model_providers SET operator_all_users = @enabled
WHERE id = @id AND owner_user_id IS NULL AND credential_mode = 'operator_key';
