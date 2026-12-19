-- +goose Up

-- Issue #5207: a fresh-context planning-wall resume claim carries planning_wall_fresh and withholds the
-- session id. A worker built before #5165 ignores the field and can set the owned checkpoint aside, so
-- the claim is gated on the planning_wall_fresh_v1 protocol capability (api/internal/capability).
--
-- fn_planning_wall_fresh_claim is the one SQL predicate for "this run's claim would carry
-- planning_wall_fresh". planningWallFreshClaim in api/internal/workersvc/reconciled_claim_session.go is
-- its Go twin (claim assembly), pinned to it by TestPlanningWallFreshClaimParityLiveDB: change either
-- side and that test goes red.
--
-- The kinds excluded here are kinds whose claim payload is built on a path that never reaches the
-- planning_wall_fresh assembly (chat: ChatClaimPayload; judge, job and eval_grade: their own payload
-- forks), so a marker on such a row is inert and must never gate a claim. The list is not every such
-- kind: eval_holdout never reaches the assembly either, but ClaimRun already filters r.kind <>
-- 'eval_holdout', so it needs no entry here.
--
-- The function is deliberately not STRICT (a NULL p_kind or any NULL input must read as a definite
-- answer, never as NULL: the outer COALESCE turns an unknown into TRUE, the fail-closed side, which is
-- unreachable for a real row because runs.kind is NOT NULL) and carries no SET or SECURITY DEFINER, so
-- the planner can inline it. CREATE FUNCTION takes no table lock, so there is no lock_timeout.
--
-- Rollback: a code-only rollback is safe, the function is inert to old code. Running this Down while the
-- new code serves makes every query that calls it (ClaimRun, the fresh resume lock and candidate list, and
-- any later caller) fail ("function does not exist"), so roll the code back first.
--
-- The migration number is a draft: it is renumbered above the live head at landing.

-- +goose StatementBegin
CREATE FUNCTION fn_planning_wall_fresh_claim(
    p_kind text,
    p_wall_generation bigint,
    p_session_id text,
    p_proof_id text,
    p_proof_generation bigint
) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$
    SELECT COALESCE(
        p_kind NOT IN ('chat', 'judge', 'job', 'eval_grade')
        AND p_wall_generation IS NOT NULL
        AND (p_session_id IS NULL
             OR p_proof_id IS NULL
             OR p_proof_id <> p_session_id
             OR p_proof_generation IS NULL
             OR p_proof_generation <= p_wall_generation),
        true);
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION IF EXISTS fn_planning_wall_fresh_claim(text, bigint, text, text, bigint);
