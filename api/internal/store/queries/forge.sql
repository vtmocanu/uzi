-- name: AdminListDockerAllowlistRepos :many
SELECT r.id, r.path_with_namespace, r.enabled, u.email AS owner_email,
       r.connection_id, fc.forge_type, fc.base_url
FROM repos r
JOIN forge_connections fc ON fc.id = r.connection_id
JOIN users u ON u.id = fc.user_id
WHERE r.enabled OR r.id = ANY(@docker_repo_allowlist::uuid[])
ORDER BY u.email, r.path_with_namespace, r.connection_id, r.id;

-- Forge connections -------------------------------------------------------

-- name: UpsertForgeConnection :one
-- Connect or reconnect/rotate: one connection per (user, forge_type, base_url).
-- Reconnecting with a fresh PAT updates the ciphertext and bot identity in place
-- and stamps last_verified_at.
INSERT INTO forge_connections (
    user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext, last_verified_at
) VALUES ($1, $2, $3, $4, $5, $6, now())
ON CONFLICT (user_id, forge_type, base_url) DO UPDATE
SET bot_username      = EXCLUDED.bot_username,
    bot_forge_user_id = EXCLUDED.bot_forge_user_id,
    token_ciphertext  = EXCLUDED.token_ciphertext,
    last_verified_at  = now()
RETURNING *;

-- name: CreateForgeConnectionIfAbsent :one
-- Create-only counterpart of UpsertForgeConnection for the operator setup
-- command (PRD #3760): it never updates an existing row, so a concurrent or
-- earlier connection keeps its token and bot identity. No row is returned on a
-- (user, forge_type, base_url) conflict; the caller then reads the winner with
-- GetForgeConnectionByTarget.
INSERT INTO forge_connections (
    user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext, last_verified_at
) VALUES ($1, $2, $3, $4, $5, $6, now())
ON CONFLICT (user_id, forge_type, base_url) DO NOTHING
RETURNING *;

-- name: GetForgeConnectionByTarget :one
SELECT * FROM forge_connections
WHERE user_id = $1 AND forge_type = $2 AND base_url = $3;

-- name: ListForgeConnectionsByUser :many
SELECT * FROM forge_connections WHERE user_id = $1 ORDER BY created_at ASC;

-- name: GetForgeConnectionForUser :one
SELECT * FROM forge_connections WHERE id = $1 AND user_id = $2;

-- name: TouchForgeConnectionVerified :one
UPDATE forge_connections SET last_verified_at = now() WHERE id = $1 AND user_id = $2
RETURNING *;

-- name: SetForgeConnectionHumanUsername :one
-- Set or clear (NULL $3) the connecting user's own forge username on their
-- connection, scoped to the owner (PRD #19 M3). The partial unique index on
-- (base_url, human_username) rejects a value another user already mapped on the
-- same host with a 23505 the handler surfaces as a hard 409.
UPDATE forge_connections SET human_username = $3
WHERE id = $1 AND user_id = $2
RETURNING *;

-- name: DeleteForgeConnectionForUser :execrows
WITH deletion_scope AS MATERIALIZED (
    SELECT id FROM forge_connections WHERE id = $1 AND user_id = $2
), candidates AS MATERIALIZED (
    SELECT runs.id, runs.kind FROM runs WHERE runs.repo_id IN (SELECT repos.id FROM repos WHERE repos.connection_id IN (SELECT id FROM deletion_scope))
), parent_mapping AS MATERIALIZED (
    SELECT candidates.id AS run_id, parent.id AS parent_id
    FROM candidates
    LEFT JOIN cross_checks cc ON candidates.kind = 'cross_check'
        AND cc.checker_run_id = candidates.id
    LEFT JOIN runs parent ON parent.id = CASE WHEN candidates.kind = 'cross_check'
        THEN cc.lead_run_id ELSE candidates.id END
        AND parent.kind <> 'cross_check'
), locked_parents AS MATERIALIZED (
    SELECT lead.* FROM runs lead
    WHERE lead.id IN (SELECT parent_id FROM parent_mapping)
      AND lead.kind <> 'cross_check'
    ORDER BY lead.id
    FOR UPDATE OF lead
), parent_lock_set AS MATERIALIZED (
    -- Consume the selected parent IDs before allowing the cascading deletion.
    SELECT array_agg(id) AS ids FROM locked_parents
)

DELETE FROM forge_connections WHERE forge_connections.id = $1 AND forge_connections.user_id = $2
  AND NOT EXISTS (
      SELECT 1 FROM parent_mapping mapping CROSS JOIN parent_lock_set locks
      WHERE mapping.parent_id IS NOT NULL
        AND NOT COALESCE(mapping.parent_id = ANY(locks.ids), false)
  );

-- name: ListAllForgeConnections :many
-- Every connection across all users, for the privilege-check sweep (single-API,
-- no leader election — same assumption as the poller/sweeper).
SELECT * FROM forge_connections ORDER BY created_at ASC;

-- name: UpdatePrivilegeReport :execrows
-- Stamp a connection's privilege report + denormalized status. :execrows so a
-- connection deleted mid-sweep is a tolerated 0-row write, not an error.
UPDATE forge_connections
SET privilege_report     = $2,
    privilege_checked_at = $3,
    privilege_status     = $4
WHERE id = $1;

-- Repos --------------------------------------------------------------------

-- name: UpsertRepo :one
-- Upserted whenever the membership list is fetched. Never touches `enabled`, so
-- a re-listing does not un-enable a repo the user already turned on. The insert
-- branch marks a newly discovered repo awaiting_first_enable (PRD #4173 D13), but the
-- repos trigger from 00475 clears it again when a removal marker says the project was
-- enabled before it was removed; the conflict branch never touches it, and the repos
-- trigger from 00474 clears it on first enable.
INSERT INTO repos (connection_id, forge_project_id, path_with_namespace, web_url, default_branch, awaiting_first_enable)
VALUES ($1, $2, $3, $4, $5, true)
ON CONFLICT (connection_id, forge_project_id) DO UPDATE
SET path_with_namespace = EXCLUDED.path_with_namespace,
    web_url             = EXCLUDED.web_url,
    default_branch      = EXCLUDED.default_branch
RETURNING *;

-- name: ListReposByConnectionForUser :many
-- Membership view for one connection, authorized through its owning user.
SELECT r.* FROM repos r
JOIN forge_connections c ON c.id = r.connection_id
WHERE r.connection_id = $1 AND c.user_id = $2
ORDER BY r.path_with_namespace ASC;

-- name: ListEnabledReposForUser :many
-- Enabled repos for the current user (sidebar picker / repos list).
SELECT r.* FROM repos r
JOIN forge_connections c ON c.id = r.connection_id
WHERE c.user_id = $1 AND r.enabled = true
ORDER BY r.path_with_namespace ASC;

-- name: ListLinkedIssueTrackerProjectShorts :many
-- The issue tracker project short name of each LINKED repo among @ids (PRD #4173 M6): the
-- piece the issue key of a run, schedule or finding on that repo is built from. An unlinked
-- or unknown repo is absent from the result, so a caller reads "absent" as "no key".
SELECT r.id, r.issue_tracker_project_short::text AS project_short
FROM repos r
WHERE r.id = ANY(@ids::uuid[])
  AND r.issue_tracker_connection_id IS NOT NULL
  AND r.issue_tracker_project_short <> '';

-- name: GetRepoForUser :one
-- issue_source_locked (PRD #4173 D13): the project was linked to an issue tracker before it was
-- removed and this row is not linked. Every refusal of an operation that reads, imports or
-- writes issues or starts a run reads it with awaiting_first_enable (store.RefuseNeverEnabled).
-- One repo plus the connection fields needed to build a forge client, scoped to
-- the owning user. guardrail_override_reason feeds the #66 gates (M4 enable, M5
-- create): a non-NULL reason means the admin per-repo override is active, so the
-- gate passes Overridden=true and the shared evaluator downgrades the waivable
-- "bot is too strong" findings (never protection_unreadable — D8/D3).
SELECT r.id, r.connection_id, r.forge_project_id, r.path_with_namespace, r.web_url,
       r.default_branch, r.enabled, r.fold_improve_uzi_backlog,
       r.guardrail_override_reason, r.guardrail_override_by, r.guardrail_override_at,
       r.initial_import_state, r.initial_import_error_class, r.initial_import_updated_at,
       r.issue_tracker_connection_id, r.issue_tracker_project_id, r.issue_tracker_project_short,
       r.eligibility_tag_id, r.eligibility_tag_name, r.issue_tracker_linked_at, r.awaiting_first_enable,
       (r.issue_tracker_connection_id IS NULL AND EXISTS (
           SELECT 1 FROM repo_removal_markers m
           WHERE m.user_id = c.user_id AND m.forge_type = c.forge_type AND m.base_url = c.base_url
             AND m.forge_project_id = r.forge_project_id AND m.was_linked))::boolean AS issue_source_locked,
       c.forge_type, c.base_url, c.token_ciphertext, c.user_id, c.bot_forge_user_id
FROM repos r
JOIN forge_connections c ON c.id = r.connection_id
WHERE r.id = $1 AND c.user_id = $2;

-- name: GetRepoByID :one
-- One repo plus the connection fields needed to build a forge client, UNSCOPED by
-- user. Modeled on GetRepoForUser but WITHOUT the user_id filter. The GitHub
-- Projects v2 sync (PRD #364 M3) that drives it is an OWNER-OR-ADMIN route as of
-- issue #534 (relocated out of /admin): a non-admin caller is authorized by the
-- handler's own GetRepoForUser preflight BEFORE this query runs, while an admin
-- skips that preflight and targets a repo by id regardless of which user owns its
-- connection. So the ownership guard for this unscoped query lives in the HANDLER
-- (the preflight), not in the route being admin-only — do not add a caller that
-- reaches this query without an equivalent ownership check (precedent:
-- SetRepoGuardrailOverride is the unscoped admin write). Returns the joined
-- connection fields the forge builder needs (forge_type, base_url, token_ciphertext)
-- plus forge_project_id for slug/issue resolution.
SELECT r.id, r.connection_id, r.forge_project_id, r.path_with_namespace, r.web_url,
       r.default_branch, r.enabled,
       r.issue_tracker_connection_id, r.issue_tracker_project_id, r.issue_tracker_project_short,
       r.eligibility_tag_id, r.eligibility_tag_name, r.issue_tracker_linked_at, r.awaiting_first_enable,
       (r.issue_tracker_connection_id IS NULL AND EXISTS (
           SELECT 1 FROM repo_removal_markers m
           WHERE m.user_id = c.user_id AND m.forge_type = c.forge_type AND m.base_url = c.base_url
             AND m.forge_project_id = r.forge_project_id AND m.was_linked))::boolean AS issue_source_locked,
       c.forge_type, c.base_url, c.token_ciphertext, c.user_id
FROM repos r
JOIN forge_connections c ON c.id = r.connection_id
WHERE r.id = $1;

-- name: SetRepoGuardrailOverride :one
-- PRD #66 M8 (D8): set the admin per-repo guardrail override. ADMIN-ONLY and
-- UNSCOPED by id — there is deliberately no `...ForUser` member variant, because a
-- member self-allowing is exactly the R6 route-around D8 forbids. Gated on
-- user.IsAdmin in the handler; the actor id ($3) and timestamp ($4) come from the
-- session and now(), never the request body. reason ($2) is required non-empty
-- (enforced in the handler). An unknown id returns no rows (mapped to 404).
UPDATE repos
SET guardrail_override_reason = $2,
    guardrail_override_by     = $3,
    guardrail_override_at     = $4
WHERE id = $1
RETURNING *;

-- name: ClearRepoGuardrailOverride :one
-- PRD #66 M8 (D8): revoke the admin per-repo override, re-arming the guardrail
-- immediately at the next gate call. NULLs all three columns — the reason NULL is
-- the active discriminator every gate reads. ADMIN-ONLY, UNSCOPED by id (same
-- reasoning as SetRepoGuardrailOverride). An unknown id returns no rows (404).
UPDATE repos
SET guardrail_override_reason = NULL,
    guardrail_override_by     = NULL,
    guardrail_override_at     = NULL
WHERE id = $1
RETURNING *;

-- name: ListEnabledReposByConnection :many
-- Enabled repos for one connection (privilege sweep + on-demand check). Caller
-- has already authorized access to the connection, so this is keyed by
-- connection id alone.
SELECT * FROM repos WHERE connection_id = $1 AND enabled = true
ORDER BY path_with_namespace ASC;

-- name: AdminListReposWithPrivilege :many
-- PRD #66 M9 (D8): the admin cross-user blocked-repos list. Every repo across ALL
-- connections joined to its connection (for the stored privilege_report, status,
-- checked_at and forge_type) and its owning user (email/id), plus the per-repo
-- guardrail_override_* columns and — via a LEFT JOIN — the override actor's email
-- when resolvable. UNSCOPED (admin-only, gated in the handler, precedent
-- ListActiveRunsAll). The handler computes Blocks() from the report and returns
-- only the blocked-or-overridden rows; the query returns all so the handler can
-- also flag connections that were never checked (privilege_status NULL, R1).
SELECT r.id, r.path_with_namespace, r.enabled,
       r.guardrail_override_reason, r.guardrail_override_by, r.guardrail_override_at,
       c.id AS connection_id, c.forge_type, c.privilege_report,
       c.privilege_status, c.privilege_checked_at,
       u.id AS owner_id, u.email AS owner_email,
       ab.email AS override_by_email
FROM repos r
JOIN forge_connections c ON c.id = r.connection_id
JOIN users u ON u.id = c.user_id
LEFT JOIN users ab ON ab.id = r.guardrail_override_by
ORDER BY u.email ASC, r.path_with_namespace ASC;

-- name: AdminListEnabledRepoActivity :many
-- Issue #4334: the admin cross-user repo-activity list. UNSCOPED (admin-only,
-- gated by RequireAdminRO on the route, precedent AdminListReposWithPrivilege). Returns every repo
-- that is enabled OR has a listed-active run, i.e. a non-terminal run whose kind is
-- not chat/judge/cross_check/eval_trial. That predicate mirrors the listed-active filter of
-- ListActiveRunsAll in runtime.sql, minus its LIMIT 500, so the count is exact.
-- last_run_at is the newest runs.created_at of any kind (NULL when the repo never
-- ran).
SELECT r.id, r.path_with_namespace, r.enabled,
  (SELECT max(ru.created_at) FROM runs ru WHERE ru.repo_id = r.id)::timestamptz AS last_run_at
FROM repos r
WHERE r.enabled OR EXISTS (SELECT 1 FROM runs a WHERE a.repo_id = r.id
  AND a.status NOT IN ('completed','failed','cancelled') AND a.kind NOT IN ('chat','judge','cross_check','eval_trial'))
ORDER BY r.path_with_namespace, r.id;

-- name: SetRepoEnabledForUser :one
UPDATE repos SET enabled = $2
WHERE repos.id = $1
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = $3)
RETURNING *;

-- name: EnableRepoForUser :one
-- Owner-scoped enable that also records the first-import intent (issue #4399).
-- A newly enabled repo, or one whose import has not succeeded, gets a new
-- generation in state 'waiting' for the poller to run; re-enabling an already
-- enabled repo whose import succeeded changes nothing. The SET expressions read
-- the OLD row, so `repos.enabled` below is the pre-update value.
UPDATE repos SET
  enabled = true,
  initial_import_generation = CASE
    WHEN NOT repos.enabled OR repos.initial_import_state IS DISTINCT FROM 'succeeded'
    THEN repos.initial_import_generation + 1 ELSE repos.initial_import_generation END,
  initial_import_state = CASE
    WHEN NOT repos.enabled OR repos.initial_import_state IS DISTINCT FROM 'succeeded'
    THEN 'waiting' ELSE repos.initial_import_state END,
  initial_import_error_class = CASE
    WHEN NOT repos.enabled OR repos.initial_import_state IS DISTINCT FROM 'succeeded'
    THEN NULL ELSE repos.initial_import_error_class END,
  initial_import_updated_at = CASE
    WHEN NOT repos.enabled OR repos.initial_import_state IS DISTINCT FROM 'succeeded'
    THEN now() ELSE repos.initial_import_updated_at END
WHERE repos.id = $1
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = $2)
RETURNING *;

-- name: ClaimRepoInitialImport :execrows
-- The poller's claim of the repo's owed first import at the generation it read.
-- Zero rows means the generation moved (disable/enable) or the import is not owed.
UPDATE repos SET
  initial_import_state = 'running',
  initial_import_error_class = NULL,
  initial_import_updated_at = now()
WHERE repos.id = $1
  AND repos.initial_import_generation = $2
  AND repos.initial_import_state IN ('waiting','running','failed');

-- name: FinishRepoInitialImport :execrows
-- Settles a claimed import: state 'succeeded' with a NULL class, or 'failed' with
-- a class. Generation- and state-guarded so a stale finisher writes zero rows.
UPDATE repos SET
  initial_import_state = sqlc.arg('state')::text,
  initial_import_error_class = sqlc.narg('error_class')::text,
  initial_import_updated_at = now()
WHERE repos.id = sqlc.arg('id')
  AND repos.initial_import_generation = sqlc.arg('generation')
  AND repos.initial_import_state = 'running';

-- name: DeleteRepoForUser :execrows
-- Owner-scoped hard delete of a single repo (PRD #357). The `AND enabled = false`
-- is the atomic race guard (D6): a concurrent enable between the handler's fetch
-- and this delete must not let a tracked repo through. Cascades derived data
-- (runs, cached issues, board columns, ...) via existing FKs.
WITH deletion_scope AS MATERIALIZED (
    SELECT repos.id FROM repos WHERE repos.id = $1
      AND repos.connection_id IN (SELECT id FROM forge_connections WHERE user_id = $2)
      AND repos.enabled = false
), candidates AS MATERIALIZED (
    SELECT runs.id, runs.kind FROM runs WHERE runs.repo_id IN (SELECT id FROM deletion_scope)
), parent_mapping AS MATERIALIZED (
    SELECT candidates.id AS run_id, parent.id AS parent_id
    FROM candidates
    LEFT JOIN cross_checks cc ON candidates.kind = 'cross_check'
        AND cc.checker_run_id = candidates.id
    LEFT JOIN runs parent ON parent.id = CASE WHEN candidates.kind = 'cross_check'
        THEN cc.lead_run_id ELSE candidates.id END
        AND parent.kind <> 'cross_check'
), locked_parents AS MATERIALIZED (
    SELECT lead.* FROM runs lead
    WHERE lead.id IN (SELECT parent_id FROM parent_mapping)
      AND lead.kind <> 'cross_check'
    ORDER BY lead.id
    FOR UPDATE OF lead
), parent_lock_set AS MATERIALIZED (
    -- Consume the selected parent IDs before allowing the cascading deletion.
    SELECT array_agg(id) AS ids FROM locked_parents
)

DELETE FROM repos
WHERE repos.id = $1
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = $2)
  AND repos.enabled = false
  AND NOT EXISTS (
      SELECT 1 FROM parent_mapping mapping CROSS JOIN parent_lock_set locks
      WHERE mapping.parent_id IS NOT NULL
        AND NOT COALESCE(mapping.parent_id = ANY(locks.ids), false)
  );

-- name: CountActiveRunsForRepo :one
-- Non-terminal run count for a repo (PRD #357 D7). "Disabled" is not "quiescent":
-- disabling only drops the repo from the poll set, it does not cancel an in-flight
-- run. Removal is refused while any run is in a non-terminal state. Uses the
-- terminal complement (like CountActiveRunsWithBranch, ci_fix.sql) so it covers
-- limit_wait (a parked run is still in flight, PRD #35) and any future non-terminal
-- status without an edit here.
SELECT count(*) FROM runs
WHERE repo_id = @repo_id::uuid
  AND status NOT IN ('completed', 'failed', 'cancelled');

-- name: CountOpenCustodyHoldsForRepo :one
-- PRD #1296 M4 (D3): the repo-delete custody guard's predicate. DeleteRepoForUser cascades
-- the repo's runs (runs.repo_id ON DELETE CASCADE), which would hit a still-open hold's
-- ON DELETE RESTRICT live_run_id FK and error mid-cascade. This counts the OPEN custody
-- holds on the repo's runs so the delete path can refuse GRACEFULLY with an enumerated
-- count instead — the owner must explicitly discard those captures (or let recovery
-- complete) before the last local source is destroyed. Scoped through the repo's runs,
-- reading recovery_custody_holds.repo_id (recorded at claim) directly so it stays correct
-- even after a run row is later reaped (the hold's run_id FK is SET NULL-free by design).
SELECT count(*) FROM recovery_custody_holds
WHERE repo_id = @repo_id::uuid AND state = 'open';

-- name: SetRepoDevboxOptInForUser :one
-- Tier-2 repo devbox.json opt-in toggle (PRD #18 M5), authorized through the
-- repo's owning connection. A non-owned or unknown id returns no rows (404).
UPDATE repos SET repo_devbox_opt_in = $2
WHERE repos.id = $1
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = $3)
RETURNING *;

-- name: SetRepoDevboxOptIn :one
-- Admin path for the tier-2 opt-in toggle: not scoped to the owning user; gated on
-- the caller being an admin in the handler.
UPDATE repos SET repo_devbox_opt_in = $2 WHERE repos.id = $1 RETURNING *;

-- name: SetRepoFoldImproveUziBacklogForUser :one
-- Per-repo capability flag (PRD #686 M1) toggle, authorized through the repo's owning
-- connection. A non-owned or unknown id returns no rows (404). Mirrors
-- SetRepoDevboxOptInForUser's owner scoping.
UPDATE repos SET fold_improve_uzi_backlog = $2
WHERE repos.id = $1
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = $3)
RETURNING *;

-- name: SetRepoAgentSourceDefaultForUser :one
UPDATE repos SET agent_source_default = sqlc.narg('agent_source_default')::text
WHERE repos.id = @id
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = @user_id)
RETURNING *;

-- name: SetRepoAgentSourceDefault :one
UPDATE repos SET agent_source_default = sqlc.narg('agent_source_default')::text
WHERE repos.id = @id
  AND sqlc.narg('agent_source_default')::text IS DISTINCT FROM 'repo'
RETURNING *;

-- name: SetRepoFoldImproveUziBacklog :one
-- Admin path for the per-repo capability flag (PRD #686 M1): not scoped to the owning
-- user; gated on the caller being an admin in the handler.
UPDATE repos SET fold_improve_uzi_backlog = $2 WHERE repos.id = $1 RETURNING *;

-- name: SetRepoRequiredCapabilitiesForUser :one
-- Static per-repo capability hint (PRD #84 M2), authorized through the repo's owning
-- connection. A non-owned or unknown id returns no rows (404). The incoming list is
-- Filter-ed against the server-owned vocabulary in the handler BEFORE it reaches here,
-- so an unknown/spoofed name is dropped and never persisted.
UPDATE repos SET required_capabilities = $2
WHERE repos.id = $1
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = $3)
RETURNING *;

-- name: SetRepoRequiredCapabilities :one
-- Admin path for the static per-repo capability hint (PRD #84 M2): not scoped to the
-- owning user; gated on the caller being an admin in the handler. The list is
-- Filter-ed against the vocabulary in the handler before it reaches here.
UPDATE repos SET required_capabilities = $2 WHERE repos.id = $1 RETURNING *;

-- name: SetRepoIgnoredInferredCapabilitiesForUser :one
UPDATE repos SET ignored_inferred_capabilities = $2
WHERE repos.id = $1
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = $3)
RETURNING *;

-- name: SetRepoIgnoredInferredCapabilities :one
UPDATE repos SET ignored_inferred_capabilities = $2 WHERE repos.id = $1 RETURNING *;

-- name: SetRepoCapabilityPolicyForUser :one
UPDATE repos SET required_capabilities = $2, ignored_inferred_capabilities = $3
WHERE repos.id = $1
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = $4)
RETURNING *;

-- name: SetRepoCapabilityPolicy :one
UPDATE repos SET required_capabilities = $2, ignored_inferred_capabilities = $3 WHERE repos.id = $1 RETURNING *;

-- name: SetRepoTrustFlags :one
-- Atomic Trusted-repo (PRD #246) toggle: sets repo_skills_enabled and/or
-- repo_claudemd_enabled in ONE round-trip. A nil arg leaves that column unchanged
-- (COALESCE), so the master toggle and each sub-toggle share one code path with no
-- partial-failure window. Admin path (not scoped to owning user).
UPDATE repos SET
  repo_skills_enabled   = COALESCE(sqlc.narg('skills'), repo_skills_enabled),
  repo_claudemd_enabled = COALESCE(sqlc.narg('claudemd'), repo_claudemd_enabled)
WHERE repos.id = sqlc.arg('id')
RETURNING *;

-- name: SetRepoTrustFlagsForUser :one
-- Owner path for the atomic Trusted-repo toggle, authorized through the repo's
-- owning connection. A non-owned or unknown id returns no rows (mapped to 404).
UPDATE repos SET
  repo_skills_enabled   = COALESCE(sqlc.narg('skills'), repo_skills_enabled),
  repo_claudemd_enabled = COALESCE(sqlc.narg('claudemd'), repo_claudemd_enabled)
WHERE repos.id = sqlc.arg('id')
  AND repos.connection_id IN (SELECT forge_connections.id FROM forge_connections WHERE forge_connections.user_id = sqlc.arg('user_id'))
RETURNING *;

-- name: ListEnabledReposWithConnections :many
-- Every enabled repo across all users, with its connection, for the sync
-- engine's poller set.
SELECT r.id, r.connection_id, r.forge_project_id, r.path_with_namespace, r.web_url,
       r.default_branch, r.enabled,
       r.initial_import_state, r.initial_import_generation,
       r.issue_tracker_connection_id, r.issue_tracker_project_id, r.issue_tracker_project_short,
       r.eligibility_tag_id, r.eligibility_tag_name, r.issue_tracker_linked_at, r.awaiting_first_enable,
       c.forge_type, c.base_url, c.token_ciphertext, c.user_id
FROM repos r
JOIN forge_connections c ON c.id = r.connection_id
WHERE r.enabled = true;

-- Board columns ------------------------------------------------------------

-- name: ListBoardColumns :many
SELECT * FROM board_columns WHERE repo_id = $1 ORDER BY position ASC;

-- name: CountBoardColumns :one
SELECT count(*) FROM board_columns WHERE repo_id = $1;

-- name: DeleteBoardColumnsByRepo :exec
DELETE FROM board_columns WHERE repo_id = $1;

-- name: InsertBoardColumn :exec
-- DO NOTHING makes seeding idempotent: two concurrent first-opens (e.g. React
-- StrictMode double-firing GetBoard) can both run the seed without the second
-- hitting the (repo_id, label_name) unique violation.
INSERT INTO board_columns (repo_id, label_name, position)
VALUES ($1, $2, $3)
ON CONFLICT (repo_id, label_name) DO NOTHING;

-- name: InsertDefaultBoardColumns :exec
-- One statement, so a repo gets every default column or none: a failure part
-- way through rolls the whole insert back, and a retry starts from no columns
-- instead of mistaking a partial board for a complete one. Position is the
-- label's 0-based index in @label_names. NOT EXISTS leaves a repo that already
-- has any column (custom columns included) untouched; DO NOTHING keeps two
-- concurrent seeds of the same empty repo from a unique violation.
INSERT INTO board_columns (repo_id, label_name, position)
SELECT @repo_id::uuid, c.label_name, (c.ord - 1)::int
FROM unnest(@label_names::text[]) WITH ORDINALITY AS c(label_name, ord)
WHERE NOT EXISTS (SELECT 1 FROM board_columns b WHERE b.repo_id = @repo_id::uuid)
ON CONFLICT (repo_id, label_name) DO NOTHING;

-- name: ShiftBoardColumnsFrom :exec
-- Make room to insert a column at @from_position by bumping every column at or
-- after it up by one. The Human Review retrofit (GetBoard) uses this so the new
-- column lands right after In Progress with a distinct position instead of tying
-- the column it displaces (position is not unique and ORDER BY would then be
-- arbitrary).
UPDATE board_columns SET position = position + 1
WHERE repo_id = @repo_id AND position >= @from_position;

-- Issues cache -------------------------------------------------------------

-- name: UpsertIssue :one
-- BOTH COLUMN LISTS DELIBERATELY OMIT board_position, and that omission is the ONLY
-- thing protecting manual board order (PRD #102 M5) from being reset once a minute.
-- board_position is uzi-owned — it is never in the forge payload — while every other
-- column here is forge-derived and must be overwritten on every sync. Naming the SET
-- columns explicitly (rather than EXCLUDED.*) is what makes "exclude the uzi-owned
-- one" the default instead of something to remember. Omitting it from the INSERT list
-- likewise leaves a newly synced row at the column default, NULL, which is Decision
-- 7b's "cards synced after a freeze take the fallback rather than jumping to the top".
-- Do not add `board_position = EXCLUDED.board_position` here. Guarded behaviourally by
-- TestUpsertIssuePreservesBoardPositionLiveDB, because a comment cannot catch an edit.
INSERT INTO issues (
    repo_id, forge_issue_iid, title, state, labels, assignee_ids, web_url, author,
    has_prd_link, forge_updated_at, issue_key, synced_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now())
ON CONFLICT (repo_id, forge_issue_iid) DO UPDATE
SET title            = EXCLUDED.title,
    state            = EXCLUDED.state,
    labels           = EXCLUDED.labels,
    assignee_ids     = EXCLUDED.assignee_ids,
    web_url          = EXCLUDED.web_url,
    author           = EXCLUDED.author,
    has_prd_link     = EXCLUDED.has_prd_link,
    forge_updated_at = EXCLUDED.forge_updated_at,
    -- A forge-only writer passes NULL; it must not erase the key of a linked row.
    issue_key        = COALESCE(EXCLUDED.issue_key, issues.issue_key),
    synced_at        = now()
RETURNING *;

-- name: UpsertIssueIfChanged :exec
-- The linked issue sync's write (PRD #4173): the same columns as UpsertIssue (and the same
-- board_position omission, with the same reason), but a row whose cached values are all
-- unchanged is left untouched, so a tick that finds nothing new rewrites nothing and
-- issues.synced_at is not refreshed by it. Nothing reads issues.synced_at. issue_key is
-- compared as written (the linked sync always passes it). It is also the one upsert that
-- writes issues.issue_tracker_column (PRD #4173 M5), the card's board column read from its
-- issue tracker State: NULL is the Open lane, and the column is part of the change check so
-- a changed State mapping is cached again. UpsertIssue and UpsertIssueLabels never touch it.
INSERT INTO issues (
    repo_id, forge_issue_iid, title, state, labels, assignee_ids, web_url, author,
    has_prd_link, forge_updated_at, issue_key, issue_tracker_column, synced_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now())
ON CONFLICT (repo_id, forge_issue_iid) DO UPDATE
SET title            = EXCLUDED.title,
    state            = EXCLUDED.state,
    labels           = EXCLUDED.labels,
    assignee_ids     = EXCLUDED.assignee_ids,
    web_url          = EXCLUDED.web_url,
    author           = EXCLUDED.author,
    has_prd_link     = EXCLUDED.has_prd_link,
    forge_updated_at = EXCLUDED.forge_updated_at,
    issue_key        = EXCLUDED.issue_key,
    issue_tracker_column = EXCLUDED.issue_tracker_column,
    synced_at        = now()
WHERE (issues.title, issues.state, issues.labels, issues.assignee_ids, issues.web_url, issues.author,
       issues.has_prd_link, issues.forge_updated_at, issues.issue_key, issues.issue_tracker_column)
      IS DISTINCT FROM
      (EXCLUDED.title, EXCLUDED.state, EXCLUDED.labels, EXCLUDED.assignee_ids, EXCLUDED.web_url, EXCLUDED.author,
       EXCLUDED.has_prd_link, EXCLUDED.forge_updated_at, EXCLUDED.issue_key, EXCLUDED.issue_tracker_column);

-- name: SetIssueTrackerColumn :one
-- The cached board column of a linked card after a successful move (PRD #4173 M5):
-- writes ONLY issue_tracker_column (an empty column is the Open lane and is stored as
-- NULL, because the table's CHECK refuses an empty string) and synced_at, never state, labels or
-- board_position. Forge-first like every cache write here: the caller has already moved
-- the issue in the issue tracker. RETURNING * for the single-card re-render.
UPDATE issues
SET issue_tracker_column = NULLIF(@issue_tracker_column::text, ''), synced_at = now()
WHERE repo_id = @repo_id AND forge_issue_iid = @forge_issue_iid
RETURNING *;

-- name: ClearIssueTrackerColumnsNotIn :exec
-- Clears the cached column of every issue of the repo whose column is no longer one of
-- the board's columns (PRD #4173 M5), so a removed column puts its cards back in the Open
-- lane instead of leaving a column no board shows. keep is never NULL (NULL would match
-- nothing): an empty array clears every cached column.
UPDATE issues
SET issue_tracker_column = NULL
WHERE repo_id = @repo_id AND issue_tracker_column <> ALL(@keep::text[]);

-- name: UpsertIssueLabels :one
-- Labels is the INSERT seed only. On conflict, remove from CURRENT issues.labels,
-- preserving survivor order and duplicates, then append distinct additions in first
-- occurrence order unless already surviving. An add/remove overlap wins by adding.
-- AddLabels and RemoveLabels are JSON arrays, including typed empty [].
-- Legacy empty moves could store JSON null; treat that current value as an empty
-- array without a migration. The normalization stays inside the conflict update.
-- The label-only cache-write variant for the AutoMove and SetIssueLabel paths (PRD
-- #767). It extends UpsertIssue's board_position preservation (above) to assignee_ids:
-- BOTH column lists here DELIBERATELY OMIT assignee_ids (and keep board_position
-- omitted too), so a label mutation that races a concurrent forge sync can never
-- overwrite the DB's freshly-synced assignee_ids with the caller's STALE in-memory
-- snapshot. assignee_ids is forge-owned — the sync re-derives and re-writes it every
-- poll via UpsertIssue — so a path that only changes labels must leave it exactly as
-- the last sync stored it, or it momentarily drops "assigned-to-bot" run-eligibility
-- until the next poll. On the normal existing-row conflict path the DB's assignee_ids
-- is preserved atomically. A brand-new row would take the column default '[]'
-- (migration 00175, assignee_ids NOT NULL DEFAULT '[]'), which is harmless — these
-- paths only ever operate on already-cached rows. Do not add assignee_ids (or
-- board_position) to either list here. Guarded behaviourally by
-- TestUpsertIssueLabelsPreservesAssigneesLiveDB, because a comment cannot catch an edit.
INSERT INTO issues (
    repo_id, forge_issue_iid, title, state, labels, web_url, author,
    has_prd_link, forge_updated_at, synced_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
ON CONFLICT (repo_id, forge_issue_iid) DO UPDATE
SET title            = EXCLUDED.title,
    state            = EXCLUDED.state,
    labels           = (
        SELECT COALESCE(jsonb_agg(value ORDER BY phase, ord), '[]'::jsonb)
        FROM (
            SELECT value, ord, 0 AS phase
            FROM jsonb_array_elements(COALESCE(NULLIF(issues.labels, 'null'::jsonb), '[]'::jsonb)) WITH ORDINALITY AS current_label(value, ord)
            WHERE NOT (sqlc.arg(remove_labels)::jsonb @> jsonb_build_array(value))
            UNION ALL
            SELECT value, min(ord) AS ord, 1 AS phase
            FROM jsonb_array_elements(sqlc.arg(add_labels)::jsonb) WITH ORDINALITY AS added_label(value, ord)
            WHERE NOT EXISTS (
                SELECT 1
                FROM jsonb_array_elements(COALESCE(NULLIF(issues.labels, 'null'::jsonb), '[]'::jsonb)) AS survivor(value)
                WHERE survivor.value = added_label.value
                  AND NOT (sqlc.arg(remove_labels)::jsonb @> jsonb_build_array(survivor.value))
            )
            GROUP BY value
        ) AS delta_labels
    ),
    web_url          = EXCLUDED.web_url,
    author           = EXCLUDED.author,
    has_prd_link     = EXCLUDED.has_prd_link,
    forge_updated_at = EXCLUDED.forge_updated_at,
    synced_at        = now()
RETURNING *;

-- name: UpdateIssueState :one
-- Flip an issue's cached open/closed state ONLY (the bare-close path, PRD #1034 M2).
-- Deliberately touches nothing else: labels, assignee_ids and board_position are all
-- left exactly as the last sync/move stored them — a close leaves the card's column
-- membership intact (a closed card renders in the Closed lane regardless via
-- board.ResolveColumn) and its slot is meaningless while closed. Forge-first: the
-- caller has already written the forge, this only mirrors the result into the cache.
-- Keyed on (repo_id, forge_issue_iid) like every other issues write here, never on
-- forge_issue_iid alone (that iid is per-project, not global). RETURNING * so the
-- service returns the re-cached row for the single-card re-render.
UPDATE issues
SET state = $3, synced_at = now()
WHERE repo_id = $1 AND forge_issue_iid = $2
RETURNING *;

-- name: ReopenIssueState :one
-- Reopen's cache flip (PRD #1034 M2): set state back to 'opened' AND NULL board_position
-- in one statement, so a reopened card lands at the BOTTOM of its destination lane
-- (ListIssuesByRepo sorts board_position ASC NULLS LAST) rather than silently inheriting
-- its stale pre-close slot. Neither UpsertIssue nor UpsertIssueLabels can null
-- board_position (both omit it by design to protect manual order), so this is the only
-- path that resets it. Labels are left untouched here; the subsequent AutoMove applies the
-- drop-target column's labels (with State already flipped to opened, or its EXCLUDED.state
-- write would clobber this flip back to closed — see forgesvc.ReopenIssue).
UPDATE issues
SET state = 'opened', board_position = NULL, synced_at = now()
WHERE repo_id = $1 AND forge_issue_iid = $2
RETURNING *;

-- name: ListIssuesByRepo :many
-- The board payload's issue half. In PRODUCTION the only caller is handler.buildBoard, so
-- this ORDER BY is the board's rendered order and changing it changes nothing else. (There
-- is a second caller in board_order_integration_test.go, which exists to pin this clause —
-- the earlier flat "only caller" was true of production and wrong as stated.)
--
-- NULLS LAST is Postgres's default for ASC; it is written out because it is
-- load-bearing rather than incidental (PRD #102 Decision 7b). A card nobody has
-- dragged has board_position NULL and therefore sorts after every positioned card,
-- falling back to issue number among its peers. Two consequences the client depends
-- on: a board where nothing has ever been dragged renders byte-for-byte the
-- `forge_issue_iid ASC` order it rendered before M5, and an issue synced after a
-- freeze lands at the BOTTOM of its column rather than jumping to the top. Because
-- positions are board-global and the client buckets by column while preserving
-- relative order, globally-last is within-column-last.
--
-- This clause is also why the web client's "Manual" sort mode is the identity
-- function: the payload already arrives in the manual order. web/src/lib/boardOrder.ts
-- names this query in its comment; the coupling is pinned by
-- TestListIssuesByRepoBoardOrderLiveDB.
SELECT * FROM issues WHERE repo_id = $1
ORDER BY board_position ASC NULLS LAST, forge_issue_iid ASC;

-- name: SetBoardOrderPositions :exec
-- The freeze (PRD #102 Decision 7b): number the submitted iids 1000, 2000, 3000, …
-- in submitted order. Board-global, so a card dragged between columns keeps a number
-- that still means something in its destination.
--
-- The ::bigint cast is EXPLICITNESS, NOT NECESSITY, and the distinction is recorded
-- because the comment here used to assert the opposite. It claimed sqlc would generate
-- the uncast expression as interface{} — measured false: dropping the cast and
-- re-running sqlc v1.30.0 leaves SetBoardOrderPositionsParams byte-identical and the
-- whole generated file differing only in the embedded SQL literal.
--
-- The structural reason CLAUDE.md's inference trap does not reach here: that trap is
-- about a PROJECTION consumed as a Go value, and this is an :exec query with no
-- RETURNING, so `pos` never crosses into Go at all — Postgres consumes it in
-- SET board_position = v.pos. The cast is also semantically inert (WITH ORDINALITY
-- yields bigint, bigint * int is bigint, and the column is bigint).
--
-- Kept anyway, because saying the width out loud next to an arithmetic expression is
-- cheap and survives someone changing the multiplier. It is not load-bearing, and a
-- comment that teaches a false rule about sqlc is worse than no comment.
--
-- THE UNKNOWN-IID RULE IS THIS JOIN, not a code path. An iid the client listed but
-- the server no longer holds (evicted by DeleteIssuesNotIn between render and submit)
-- simply fails to match and updates zero rows. It is a per-iid no-op by construction,
-- never a 404, so one stale card can never fail a whole freeze — and there is no
-- branch anyone can forget to write.
--
-- The gap of 1000 is not consumed by anything today: every write is a full renumber,
-- and no code path inserts between two neighbours. It is kept because dense→gapped
-- later is a data migration while gapped→dense is free.
UPDATE issues i
SET board_position = v.pos
FROM (
    SELECT u.iid AS iid, (u.ord * 1000)::bigint AS pos
    FROM unnest(@iids::bigint[]) WITH ORDINALITY AS u(iid, ord)
) v
WHERE i.repo_id = @repo_id AND i.forge_issue_iid = v.iid;

-- name: ClearBoardOrderExcept :exec
-- The other half of the freeze, and the reason closed cards keep a NULL order
-- (PRD #102 Decision 7b). The client submits only non-closed cards, so any row that
-- holds a position and is absent from the list is nulled here. Without this, a card
-- that had a position and has since closed would keep a stale number and, when it
-- reopens on the forge, land at an arbitrary rank in its new column — precisely the
-- hazard 7b names. It also implements "an open card omitted from a submit falls to
-- the bottom of its column".
--
-- MUST run in the same transaction as SetBoardOrderPositions: between the two the
-- board is torn (some rows renumbered, others still holding old numbers), and the
-- board polls every 10s, so a GET landing in that window would render a scrambled
-- order.
--
-- `<> ALL('{}')` is TRUE for every row, so an EMPTY iids array wipes every position
-- on the board — the same trap DeleteIssuesNotIn documents for its keep-set. The
-- handler guards len(iids) == 0 by running neither statement.
UPDATE issues
SET board_position = NULL
WHERE repo_id = @repo_id
  AND board_position IS NOT NULL
  AND forge_issue_iid <> ALL(@iids::bigint[]);

-- name: ListLatestRunsForRepo :many
-- The board payload's run half (PRD #12 M2): the newest run per issue for a repo,
-- one row per issue that has ever run. DISTINCT ON picks the newest by created_at
-- via the composite index runs (repo_id, issue_iid, created_at DESC). Every row
-- here genuinely has a run, so id/user_id/status are non-null (a LEFT JOIN LATERAL
-- onto issues would leave them NULL for issues with no run, which sqlc mistypes as
-- non-null and would then panic on scan — so the caller maps these onto issues in
-- Go instead, and issues with no run simply render latest_run: null). The owner
-- DISPLAY NAME + worker name ride along for the "started by X" treatment; user_id
-- lets the caller flag viewer ownership. The email is deliberately NOT selected
-- (PRD #33 Decision 5): owner_name is display-name-or-empty and must never carry an
-- identifier, so a shared board can never leak another user's email on a card.
-- run_count is a window count over each issue's runs (evaluated before DISTINCT ON,
-- so it survives the newest-row pick) and drives the board's "×N" retry hint without
-- a per-issue history fan-in. It is ISSUE-SCOPED on purpose (Decision 6): it counts
-- ALL runs of the issue across every user — a board-level fact a shared board
-- legitimately shows (only a count, no identity), not a per-viewer number. Only
-- display fields — never session_id, plan_md, or any secret.
SELECT DISTINCT ON (r.issue_iid)
       r.issue_iid, r.id, r.user_id, r.status, r.mr_iid, r.mr_web_url, r.mr_state, r.failure_reason, r.fail_origin, r.stop_kind, r.stop_reason,
       -- has_plan_md is the presence flag feeding is_planning (issue #321). It trims the
       -- FULL Unicode whitespace set — the code points for which Go's unicode.IsSpace is
       -- true (what strings.TrimSpace trims) — so it agrees with the Go path's TrimSpace in
       -- runToDTO for ALL whitespace, not just ASCII (issue #342). A plan_md of only
       -- whitespace (ASCII newlines/tabs OR Unicode NBSP/em-space/ideographic-space) reads
       -- as absent on BOTH the board card and the run read, keeping the one derived rule
       -- consistent. Server is UTF-8, so the E'\uXXXX' escapes below are valid.
       r.kind, r.iteration_count, (r.plan_md IS NOT NULL AND btrim(r.plan_md, E' \t\n\r\f\v\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000') <> '') AS has_plan_md,
       r.health, r.health_reason, r.health_since,
       -- PRD #1170: the near-timeout inputs the card's deadline_at needs (RunDeadline):
       -- started_at + COALESCE(budget_wall_seconds, RUN_TIMEOUT) + budget_paused_seconds,
       -- null unless running & not chat/judge/interactive.
       -- PRD #1189: budget_extension_seconds is the extra term RunDeadline adds so the card's
       -- deadline_at reflects a granted extension.
       -- Issue #2004: first_started_at + finished_at feed the card's whole-run duration.
       r.started_at, r.first_started_at, r.finished_at, r.budget_wall_seconds, r.budget_paused_seconds, r.interactive,
       r.budget_extension_seconds,
       -- PRD #1497 M1: budget_finalize_seconds is the third RunDeadline term; hold_reason lets the
       -- board badge render a wall park ('budget_exhausted') as needing the owner.
       r.budget_finalize_seconds, r.hold_reason,
       COALESCE((SELECT p.hold_reason FROM run_publication_resume p
                 WHERE p.run_id = r.id AND p.state = 'active'
                   AND r.status = 'recovery_wait' AND r.recovery_wait_phase = 'publication'), '')::text AS publication_hold_reason,
       r.auto_approve_blocked_reasons,
       r.created_at, r.updated_at,
       -- Maintenance outranks the PRD #3522 weekly reserve, which outranks account admission; the
       -- handler hides account details from nonowners. Empty means unrestricted and maps to an
       -- absent queue_reason.
       (CASE WHEN r.status = 'queued' AND (SELECT fn_instance_intake_paused()) AND NOT fn_run_admitted_during_intake_pause(r) THEN 'maintenance'
             WHEN r.status = 'queued' AND r.reserve_hold_reason IS NOT NULL THEN 'weekly_reserve'
             WHEN admission.codex_admission_class = 'rate_limit' THEN 'codex_rate_limit'
             WHEN admission.codex_admission_class = 'overload' THEN 'codex_overload'
             ELSE '' END)::text AS queue_reason,
       admission.codex_admission_class, admission.codex_admission_eligible_at,
       cooldown.account_cooldown_class, cooldown.account_cooldown_eligible_at,
       ru.display_name AS owner_name, rw.name AS worker_name,
       COUNT(*) OVER (PARTITION BY r.issue_iid) AS run_count
FROM runs r
LEFT JOIN codex_active_run_cooldown cooldown ON cooldown.run_id = r.id
LEFT JOIN codex_queued_run_admission admission ON admission.run_id = r.id AND admission.user_id = r.user_id
LEFT JOIN users ru ON ru.id = r.user_id
LEFT JOIN workers rw ON rw.id = r.worker_id
WHERE r.repo_id = @repo_id::uuid AND r.issue_iid IS NOT NULL   -- issue runs only; ci_fix runs (PRD #6) have no card; ::uuid keeps the param non-null after PRD #39
ORDER BY r.issue_iid, r.created_at DESC;

-- name: GetLatestRunForIssue :one
-- One issue's newest run with the same display fields as the board lateral join,
-- for the single-card responses (e.g. after a manual drag) so a card never loses
-- its run badge on partial updates. Like ListLatestRunsForRepo it selects the owner
-- DISPLAY NAME only, never the email (Decision 5). run_count mirrors that query (a
-- window count over the issue's runs, already scoped to one issue by the WHERE, and
-- issue-scoped across all users by design — Decision 6) so the "×N" retry hint
-- survives a drag. Returns no rows when the issue has never run.
SELECT r.id, r.user_id, r.status, r.mr_iid, r.mr_web_url, r.mr_state, r.failure_reason, r.fail_origin, r.stop_kind, r.stop_reason,
       -- has_plan_md: full-Unicode-whitespace-trimmed presence flag matching runToDTO's
       -- strings.TrimSpace (Go's unicode.IsSpace set) so the board card and run read agree
       -- on is_planning for all whitespace, not just ASCII (issue #321, #342).
       r.kind, r.iteration_count, (r.plan_md IS NOT NULL AND btrim(r.plan_md, E' \t\n\r\f\v\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000') <> '') AS has_plan_md,
       r.health, r.health_reason, r.health_since,
       -- PRD #1170: the near-timeout inputs the card's deadline_at needs (RunDeadline).
       -- PRD #1189: budget_extension_seconds is the extra term RunDeadline adds so the card's
       -- deadline_at reflects a granted extension.
       -- Issue #2004: first_started_at + finished_at feed the card's whole-run duration.
       r.started_at, r.first_started_at, r.finished_at, r.budget_wall_seconds, r.budget_paused_seconds, r.interactive,
       r.budget_extension_seconds,
       -- PRD #1497 M1: budget_finalize_seconds is the third RunDeadline term; hold_reason lets the
       -- board badge render a wall park ('budget_exhausted') as needing the owner.
       r.budget_finalize_seconds, r.hold_reason,
       COALESCE((SELECT p.hold_reason FROM run_publication_resume p
                 WHERE p.run_id = r.id AND p.state = 'active'
                   AND r.status = 'recovery_wait' AND r.recovery_wait_phase = 'publication'), '')::text AS publication_hold_reason,
       r.auto_approve_blocked_reasons,
       r.created_at, r.updated_at,
       -- Maintenance outranks the PRD #3522 weekly reserve, which outranks account admission; the
       -- handler hides account details from nonowners. Empty means unrestricted and maps to an
       -- absent queue_reason.
       (CASE WHEN r.status = 'queued' AND (SELECT fn_instance_intake_paused()) AND NOT fn_run_admitted_during_intake_pause(r) THEN 'maintenance'
             WHEN r.status = 'queued' AND r.reserve_hold_reason IS NOT NULL THEN 'weekly_reserve'
             WHEN admission.codex_admission_class = 'rate_limit' THEN 'codex_rate_limit'
             WHEN admission.codex_admission_class = 'overload' THEN 'codex_overload'
             ELSE '' END)::text AS queue_reason,
       admission.codex_admission_class, admission.codex_admission_eligible_at,
       cooldown.account_cooldown_class, cooldown.account_cooldown_eligible_at,
       ru.display_name AS owner_name, rw.name AS worker_name,
       COUNT(*) OVER () AS run_count
FROM runs r
LEFT JOIN codex_active_run_cooldown cooldown ON cooldown.run_id = r.id
LEFT JOIN codex_queued_run_admission admission ON admission.run_id = r.id AND admission.user_id = r.user_id
LEFT JOIN users ru ON ru.id = r.user_id
LEFT JOIN workers rw ON rw.id = r.worker_id
WHERE r.repo_id = @repo_id::uuid AND r.issue_iid = @issue_iid
ORDER BY r.created_at DESC
LIMIT 1;

-- name: ListMRWatchCandidates :many
-- MR-close watcher candidates (PRD #24 M2, Decision 4). Per repo, the issue's
-- LATEST run overall (DISTINCT ON, newest by created_at, riding
-- idx_runs_issue_history) — and ONLY that run, watched only while it is
-- completed with a known MR. The DISTINCT ON runs BEFORE the status/mr_iid
-- filter on purpose: filtering status='completed' inside the DISTINCT ON would
-- pick the latest COMPLETED run, silently watching a superseded MR while a newer
-- non-completed (rework) run exists — exactly the mid-rework misfire Decision 4
-- forbids. So a non-completed latest run yields NO candidate (the watch is
-- suppressed), and a completed latest run whose own mr_iid is NULL yields none
-- either (never fall back to an older run's MR).
--
-- The candidate set now spans TWO lanes. Lane A (UNCHANGED, PRD #24) is the
-- open-issue board-move watch: the issue is open and a COARSE column prefilter
-- keeps the polled set tiny — the card is either labelled Human Review (the
-- close-edge watch) or the run already recorded mr_state='closed' (the
-- reopen-edge watch, Decision 10). This prefilter is deliberately NOT
-- board.ResolveColumn — highest-position-wins across multiple column labels is
-- not cheaply expressible in SQL, so the authoritative source-column guard is the
-- Go ResolveColumn check in the watcher; this only bounds how many MRs get polled.
--
-- Lane B (NEW, #527) is the closed-issue terminal-recording lane. A merge CLOSES
-- the issue (via `Closes #N`) before SyncMRStates runs, so a merged state is only
-- observable once i.state='closed' — Lane A would never see it. Lane B keeps
-- polling a closed issue's latest run until its mr_state reaches a terminal value
-- (merged/closed), recording that state; it moves NO card (bootstrap and the
-- merged/locked transition are move-free, and the edge paths skip a closed issue),
-- so it only backfills historical merged PRs and decays as each run settles to a
-- terminal state. The Go ResolveColumn check remains authoritative for board moves.
--
-- Issue-less MR-bearing runs are watched separately, board-free, by
-- ListBoardFreeMRStateWatchCandidates (PRD #908, widened in issue #1253): the
-- prompt/self_improve lanes plus issue-less helper runs (mr_rework, ci_fix, and
-- issue-less chat/task) that carry an MR — none of which have a board card.
WITH latest AS (
    SELECT DISTINCT ON (r.issue_iid)
           r.id, r.issue_iid, r.status, r.mr_iid, r.mr_state, r.created_at
    FROM runs r
    -- Scheduled-lane runs are excluded HERE, before the per-issue collapse, so this
    -- board-coupled watcher never owns their MR-state transitions (PRD #908 R1). A
    -- prompt run is issue-less and already dropped by the JOIN below, but a self_improve
    -- run carries a real tracking-issue iid whose completed run parks the card in Human
    -- Review (runlifecycle) — so without this filter it satisfies Lane A and syncOneMRState
    -- would move the shared tracking-issue card on an MR close/reopen edge, defeating the
    -- board-free contract. Scheduled kinds have their own tracking-issue iids (never a real
    -- PRD issue's), so excluding them cannot mask an issue-lane rework in the DISTINCT ON.
    WHERE r.repo_id = @repo_id
      AND r.kind NOT IN ('prompt', 'self_improve')
    ORDER BY r.issue_iid, r.created_at DESC
)
SELECT l.id, l.issue_iid, l.mr_iid, l.mr_state
FROM latest l
JOIN issues i ON i.repo_id = @repo_id AND i.forge_issue_iid = l.issue_iid
WHERE l.status = 'completed'
  AND l.mr_iid IS NOT NULL
  -- A repo linked to an external issue tracker (PRD #4173 M4) is owned by
  -- ListBoardFreeMRStateWatchCandidates entirely: that lane moves the card through the
  -- issue tracker (PRD #4173 M5), so its MR state must not depend on the issue cache or a
  -- column label. Excluding the repo here keeps the two lanes disjoint.
  AND NOT EXISTS (SELECT 1 FROM repos lr WHERE lr.id = @repo_id AND lr.issue_tracker_connection_id IS NOT NULL)
  AND (
    -- Lane A (UNCHANGED): open-issue board-move watch — card in Human Review
    -- (close-edge) or run already recorded closed (reopen-edge, Decision 10).
    (i.state = 'opened' AND (jsonb_exists(i.labels, 'Human Review') OR l.mr_state = 'closed'))
    OR
    -- Lane B (NEW, #527): closed-issue terminal-state recording. A merge CLOSES the
    -- issue (Closes #N) before SyncMRStates runs, so the merged state is only
    -- observable after i.state='closed'. Keep polling until mr_state is terminal
    -- (merged/closed). Move-free by construction: bootstrap and the merged/locked
    -- transition never move a card, and the edge paths skip a closed issue
    -- (mr_watch.go syncOneMRState / guardedMRMove). `locked` is a transient
    -- mid-merge state, kept polling so it settles to merged (Decision D5).
    (i.state = 'closed' AND (l.mr_state IS NULL OR l.mr_state IN ('opened', 'locked')))
  )
-- Open-issue (Lane A) candidates first so the board-move watch is never deferred
-- behind a closed-issue backfill burst; then newest runs first so recent merges
-- record before old ones. Qualify l.created_at (not bare) — `issues` has none.
-- LIMIT 100 is a hardcoded burst bound (Decision D4): not a sqlc param, so zero Go
-- signature change; 100 comfortably exceeds any realistic Lane-A count. Keep this
-- rationale ABOVE the statement — a comment trailing after the `;` is grabbed by
-- sqlc as the leading doc of the NEXT query.
ORDER BY (i.state = 'opened') DESC, l.created_at DESC
LIMIT 100;

-- name: ListBoardFreeMRStateWatchCandidates :many
-- Board-FREE MR-state watch for every issue-less MR-bearing run — PRD #908, widened in
-- issue #1253. The board-coupled ListMRWatchCandidates only covers issue-lane runs (its
-- issues JOIN drops issue_iid IS NULL rows, and its latest CTE excludes prompt/self_improve),
-- so this sibling owns everything that lane structurally cannot: the prompt/self_improve
-- lanes plus issue-less helper runs (mr_rework, ci_fix, and issue-less chat/task) that carry
-- an MR. The predicate `issue_iid IS NULL OR kind IN ('prompt','self_improve')` is disjoint
-- from the board lane by construction — an issue_iid IS NULL run never matches that lane's
-- JOIN, and prompt/self_improve are excluded by its CTE. NO issues JOIN and NO DISTINCT ON
-- (issue_iid): these runs are issue-less or share one tracking issue, so neither the
-- board-move machinery nor the per-issue collapse applies. Keyed on the run/branch. Populates
-- runs.mr_state via forgesvc.SyncBoardFreeMRStates so ListMRReworkCandidates' mr_state='opened'
-- gate, the mr_rework ledger eviction, and stop-on-close cancellation all work for these runs.
-- Self-bounding like Lane B: poll a run only until its mr_state reaches a terminal value
-- (merged/closed), then it drops out of this set. LIMIT 100 is a hardcoded burst bound (mirrors
-- ListMRWatchCandidates), not a sqlc param, so zero Go signature change. A repo linked to an
-- external issue tracker (PRD #4173 M4) is widened IN whole: every issue-lane run of such a repo
-- belongs here (the board lane excludes the repo), so linked runs record mr_state and cancel
-- rework, and the issue's latest run moves the linked card on a close or reopen (M5); an unlinked repo matches exactly as before. On a linked repo the
-- lane also keeps watching an issue-lane run recorded mr_state='closed', so a reopen is recorded
-- back to 'opened' (the board lane's Lane A reopen-edge watch, Decision 10), bounded as Lane A is:
-- only the issue's LATEST run (no newer non-scheduled run of the issue, so a superseded rework
-- MR is not watched) and only while the cached issue exists AND is opened (an evicted or closed
-- issue is not polled forever). Live rows (NULL/opened/locked mr_state) sort ahead of closed
-- reopen-watch rows so the latter can never starve them under the LIMIT; among live rows the
-- order is created_at DESC as before, so an unlinked repo's order is unchanged. The output also
-- carries issue_iid, kind and is_latest (PRD #4173 M5): the caller tells an issue-lane run from a
-- scheduled or issue-less one by the first two, and is_latest is true iff no newer run of the same
-- repo and issue_iid with kind NOT IN ('prompt','self_improve') exists, regardless of its status
-- (the board lane's DISTINCT ON (issue_iid) ORDER BY created_at DESC semantics: every status
-- counts), so a linked card moves only for its issue's latest run. They add no filter and change
-- no ordering. Keep this rationale ABOVE the statement — a comment trailing after the `;` is
-- grabbed by sqlc as the NEXT query's doc.
SELECT id, branch, mr_iid, mr_state, issue_iid, kind,
       (issue_iid IS NULL OR kind IN ('prompt', 'self_improve')
        OR NOT EXISTS (SELECT 1 FROM runs nl
                       WHERE nl.repo_id = runs.repo_id AND nl.issue_iid = runs.issue_iid
                         AND nl.kind NOT IN ('prompt', 'self_improve')
                         AND nl.created_at > runs.created_at))::boolean AS is_latest
FROM runs
WHERE repo_id = @repo_id::uuid
  AND (issue_iid IS NULL OR kind IN ('prompt', 'self_improve')
       OR EXISTS (SELECT 1 FROM repos lr WHERE lr.id = @repo_id::uuid AND lr.issue_tracker_connection_id IS NOT NULL))
  AND status = 'completed'
  AND mr_iid IS NOT NULL
  AND (mr_state IS NULL OR mr_state IN ('opened', 'locked')
       OR (mr_state = 'closed'
           AND issue_iid IS NOT NULL
           AND kind NOT IN ('prompt', 'self_improve')
           AND EXISTS (SELECT 1 FROM repos lr WHERE lr.id = @repo_id::uuid AND lr.issue_tracker_connection_id IS NOT NULL)
           AND NOT EXISTS (SELECT 1 FROM runs newer
                           WHERE newer.repo_id = runs.repo_id AND newer.issue_iid = runs.issue_iid
                             AND newer.kind NOT IN ('prompt', 'self_improve')
                             AND newer.created_at > runs.created_at)
           AND EXISTS (SELECT 1 FROM issues i
                       WHERE i.repo_id = runs.repo_id AND i.forge_issue_iid = runs.issue_iid AND i.state = 'opened')))
ORDER BY (mr_state IS NOT DISTINCT FROM 'closed'), created_at DESC
LIMIT 100;

-- name: GetIssueByIID :one
SELECT * FROM issues WHERE repo_id = $1 AND forge_issue_iid = $2;

-- name: DeleteIssuesNotIn :execrows
-- Reconcile eviction: drop cached issues absent from the fresh forge set. An
-- empty keep-set deletes everything for the repo (nothing came back forge-side).
--
-- Since PRD #102 M6 the keep-set is the UNION of TWO fetches — the PRD-labelled set
-- and every open issue — so a caller that builds it from one of them wipes whatever
-- the other owns, on every poll. forgesvc.FullSync is the production caller for a
-- forge-backed repo and it fails closed if either fetch errors, which is what makes an
-- empty keep-set here mean "the forge really is empty" rather than "one request timed
-- out". The linked issue sync's full form (forgesvc.syncLinkedIssues) is the other
-- caller: its keep-set is the eligibility tag's listing, evicted only after the
-- listing and every upsert succeeded.
DELETE FROM issues
WHERE repo_id = $1 AND forge_issue_iid <> ALL(@keep_iids::bigint[]);

-- name: ListPRDLinkPatchCandidates :many
-- The PRD-link patch pass's working set for one repo (PRD #72 M5): completed runs
-- that declared a moved PRD path whose issue link has not yet been reconciled.
--
-- Each predicate, and why:
--
--   * r.repo_id = @repo_id::uuid — the poller's own repo row. The ::uuid cast keeps
--     the generated Go parameter non-nullable (the ListFiledIssueCloseEdges
--     precedent). This is the ONLY tenancy scope here, and it is load-bearing in a
--     way a badge query is not: the watcher holds ONE repo's PAT and performs a
--     description WRITE, so a mis-scoped candidate is a cross-tenant forge write.
--     Its test fixture therefore carries TWO repos sharing an issue IID; on a
--     single-repo fixture this predicate is unpinned and deleting it stays green.
--
--   * r.prd_done_path IS NOT NULL AND r.prd_patch_settled_at IS NULL — THE EDGE.
--     Matches idx_runs_prd_patch_pending exactly. Edge-triggered, not level: once
--     settled it never re-fires, so a human who edits the description afterwards is
--     not fought by the poller.
--
--   * r.kind = 'issue' — DELIBERATELY REDUNDANT with clampWirePRDDonePath's gate,
--     and do not "simplify" it away. Today that clamp is the only writer of
--     prd_done_path, so the invariant lives in exactly ONE place, while
--     idx_runs_prd_patch_pending carries no kind predicate at all — a backfill, a
--     manual row edit, or any future second writer arms a non-issue run and this
--     read site would not notice. Decision 13's stated failure mode is rewriting the
--     self_improve backlog issue, which is a LIVE control document.
--     Note "there is no issue to patch" does NOT save self_improve: selfimprove.sql
--     supplies repo_id, kind, issue_iid, issue_title and issue_description, so such
--     a run is issue-shaped and carries a real iid. Only this predicate excludes it.
--     Written as `= 'issue'`, NEVER as a `<>` exclusion list: runs.kind has grown
--     to eight values (issue | ci_fix | chat | judge | self_improve | prompt | task
--     | mr_rework) while Decision 13's prose enumerates three, so an exclusion list
--     written from that prose would admit judge (and every kind added since). A
--     positive predicate is closed by construction against any future kind.
--
--   * r.mr_iid IS NOT NULL AND r.issue_iid IS NOT NULL — nothing to read, nothing
--     to patch.
--
--   * NO i.state predicate, and NO join to `issues` at all. This is Decision 10's
--     whole point: a merge CLOSES the issue via the `Closes #N` in the MR
--     description, and the poller runs the issue sync BEFORE SyncMRStates, so by the
--     time a merge is observable the issue is already state='closed'.
--     ListMRWatchCandidates now has a closed-issue lane too (#527), BUT that lane
--     only RECORDS mr_state — it performs no forge description write and no
--     PRD-link patch — so ListPRDLinkPatchCandidates remains a SEPARATE query: it
--     does a forge description WRITE with its own superseded-run and edge scoping
--     (Decision 10), which #527's record-only lane does not and cannot supply.
--
-- issue_description is the run's QUEUE-TIME snapshot, pulled in the candidate scan
-- rather than by a second read per candidate. It is what binds the patch target:
-- the agent's declaration says where the file went, never which link to touch.
--
-- KEYSET + HIGH-WATER BOUND: a row can stay pending indefinitely (open MR, unreadable
-- MR), so a plain oldest-first LIMIT would let the first @lim stuck rows starve every
-- newer one. The caller pages with (created_at, id) > (@after_*) and bounds one
-- rotation with (created_at, id) <= (@hw_*), the key GetPRDLinkPatchHighWater read when
-- the rotation began, so rows whose key is above that bound (runs created after the
-- read) wait for the next rotation.
SELECT r.id,
       r.created_at,
       r.issue_iid,
       r.mr_iid,
       r.prd_done_path,
       r.issue_description,
       -- superseded: a LATER issue run exists on this same issue, so this run's
       -- branch is stale. Every conjunct here is load-bearing, and an EXISTS does
       -- NOT inherit the outer WHERE, so each has to be restated:
       --   n.repo_id    — without it, ANY repo's newer run on a colliding issue IID
       --                  marks this candidate superseded and the watcher settles
       --                  the edge WITHOUT patching. Not a cross-tenant write; a
       --                  cross-tenant SUPPRESSION, where repo B's activity
       --                  silently cancels repo A's pending forge write. Issue IIDs
       --                  collide across repos constantly, so this is an ordinary
       --                  shape rather than an exotic one.
       --   n.issue_iid  — supersession is per issue, not per repo.
       --   n.kind       — a self_improve run DOES carry an issue_iid
       --                  (selfimprove.sql sets it), so without this a self_improve
       --                  run on the same issue would count as superseding an issue
       --                  run. Same `= 'issue'` form and same reasoning as the outer
       --                  predicate: positive, never a `<>` exclusion list.
       --   created_at   — strictly later; a run never supersedes itself.
       EXISTS (
           SELECT 1 FROM runs n
           WHERE n.repo_id = r.repo_id
             AND n.issue_iid = r.issue_iid
             AND n.kind = 'issue'
             AND n.created_at > r.created_at
       ) AS superseded
FROM runs r
WHERE r.repo_id = @repo_id::uuid
  AND r.prd_done_path IS NOT NULL
  AND r.prd_patch_settled_at IS NULL
  AND r.kind = 'issue'
  AND r.mr_iid IS NOT NULL
  AND r.issue_iid IS NOT NULL
  AND (r.created_at, r.id) > (@after_created_at::timestamptz, @after_id::uuid)
  AND (r.created_at, r.id) <= (@hw_created_at::timestamptz, @hw_id::uuid)
ORDER BY r.created_at, r.id
LIMIT @lim;

-- name: GetPRDLinkPatchHighWater :one
-- The newest (created_at, id) key among ListPRDLinkPatchCandidates' eligible rows for
-- one repo: the upper bound a rotation starts with. The six eligibility predicates
-- are identical to that query's. No row (pgx.ErrNoRows) means nothing is pending.
SELECT r.created_at, r.id
FROM runs r
WHERE r.repo_id = @repo_id::uuid
  AND r.prd_done_path IS NOT NULL
  AND r.prd_patch_settled_at IS NULL
  AND r.kind = 'issue'
  AND r.mr_iid IS NOT NULL
  AND r.issue_iid IS NOT NULL
ORDER BY r.created_at DESC, r.id DESC
LIMIT 1;

-- name: SettlePRDLinkPatch :execrows
-- Consume one PRD-link patch edge. Guarded on IS NULL so two concurrent pollers
-- cannot both consume it — the same guard ApplyFiledIssueCloseEdge's stamp uses.
UPDATE runs SET prd_patch_settled_at = now()
WHERE id = @id AND prd_patch_settled_at IS NULL;

-- name: ListEnabledRepoIDs :many
SELECT id FROM repos WHERE enabled = true;

-- name: ListEnabledLinkedRepoIDs :many
-- Enabled repos linked to an issue tracker connection: the issue_tracker.sync health
-- check's enumeration.
SELECT id FROM repos WHERE enabled = true AND issue_tracker_connection_id IS NOT NULL;

-- name: RemoveCachedIssueLabel :one
-- Existing cached rows only: remove one label from the current array, preserving
-- concurrent label additions and every non-label column. Array order is retained.
UPDATE issues
SET labels = COALESCE((SELECT jsonb_agg(value ORDER BY ordinal)
    FROM jsonb_array_elements(labels) WITH ORDINALITY AS item(value, ordinal)
    WHERE value <> to_jsonb(@label::text)), '[]'::jsonb)
WHERE repo_id = @repo_id AND forge_issue_iid = @forge_issue_iid
RETURNING *;

-- name: SetRepoCodeCrossCheckInputs :one
UPDATE repos SET
 code_cross_check_guidance = CASE WHEN @guidance_present::boolean THEN sqlc.narg('guidance')::text ELSE code_cross_check_guidance END,
 cross_check_repo_instructions_enabled = COALESCE(sqlc.narg('instructions_enabled')::boolean, cross_check_repo_instructions_enabled)
WHERE id = @id RETURNING *;

-- name: SetRepoCodeCrossCheckInputsForUser :one
UPDATE repos SET
 code_cross_check_guidance = CASE WHEN @guidance_present::boolean THEN sqlc.narg('guidance')::text ELSE code_cross_check_guidance END,
 cross_check_repo_instructions_enabled = COALESCE(sqlc.narg('instructions_enabled')::boolean, cross_check_repo_instructions_enabled)
WHERE repos.id = @id AND repos.connection_id IN (SELECT fc.id FROM forge_connections fc WHERE fc.user_id = @user_id)
RETURNING repos.*;

-- name: ListActiveMRTargetRuns :many
-- Issue #4616 early-polling enumeration: the active ci_fix / mr_rework runs of one repo
-- that carry a verified MR target, so the poller can cancel them once that MR merges or
-- closes. repo_id leads uq_runs_one_active_branch_ref (migration 00167) and
-- idx_runs_repo (00020), so the scan is repo-scoped through an index. The
-- caller takes 32 rows and keeps a keyset cursor (id > @after_id); LIMIT 33 lets it tell
-- whether another page exists. An unbound ci_fix (NULL ci_fix_mr_iid) is deliberately
-- excluded: there is no branch-to-MR inference here.
SELECT id, kind, status, worker_id, claim_generation, pipeline_ref,
       (CASE kind WHEN 'ci_fix' THEN ci_fix_mr_iid ELSE mr_iid END)::bigint AS target_mr_iid
FROM runs
WHERE repo_id = @repo_id::uuid
  AND kind IN ('ci_fix', 'mr_rework')
  AND status NOT IN ('completed', 'failed', 'cancelled')
  AND ((kind = 'ci_fix' AND ci_fix_mr_iid IS NOT NULL)
       OR (kind = 'mr_rework' AND mr_iid IS NOT NULL))
  AND id > @after_id::uuid
ORDER BY id
LIMIT 33;
