package workersvc

import (
	"context"
	"log/slog"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// planningWallFreshCounter is the optional store read behind the queued-reason resolver's
// planning-wall-fresh rung (issue #5207). The resolver asserts it on the Service store instead of
// widening Store, so a fake that does not implement it skips the rung, like the other optional
// health reads.
type planningWallFreshCounter interface {
	CountOnlineWorkersSatisfyingPlanningWallFresh(context.Context, store.CountOnlineWorkersSatisfyingPlanningWallFreshParams) (int64, error)
}

var _ planningWallFreshCounter = (*store.Queries)(nil)

// reasonNoPlanningWallFreshCapableWorker (issue #5207) is emitted for a queued run whose claim would
// carry planning_wall_fresh (ListActiveRunsForHealthRow.PlanningWallFreshRequired) when no online worker
// of a shape ClaimRun admits for it advertises planning_wall_fresh_v1: ClaimRun then refuses every worker
// currently marked online (its planning_wall_fresh_v1 claimant clause refuses the workers of those shapes,
// and its other claimant clauses refuse the rest), so the run stays queued until a current worker is
// online.
const reasonNoPlanningWallFreshCapableWorker = "no eligible online worker advertises planning_wall_fresh_v1, which this fresh-context planning resume requires; update or provision a current worker"

// planningWallFreshReason answers reasonNoPlanningWallFreshCapableWorker for a queued run, or "" when
// the rung does not apply or cannot decide (issue #5207).
//
// It runs only for a run with PlanningWallFreshRequired, the SQL projection of the predicate ClaimRun's
// planning_wall_fresh_v1 clause gates on, so the pill and the claim agree. The count is
// CountOnlineWorkersSatisfyingPlanningWallFresh. A ZERO proves no worker marked online of a claimant shape
// ClaimRun admits for this run advertises the capability, so no such worker can claim it (a capable worker
// marked offline is not counted). A
// POSITIVE count proves nothing about whether a worker can take custody now (the count omits ClaimRun's
// other conjuncts), so it only withholds this reason and the run falls through to the rungs below.
//
// A store that does not implement the count, a failed lease read and a failed count all return "": an
// unreadable answer must not invent a block, the same degrade the sibling capability rungs use.
func (s *Service) planningWallFreshReason(ctx context.Context, r store.ListActiveRunsForHealthRow) string {
	if !r.PlanningWallFreshRequired {
		return ""
	}
	q, ok := s.q.(planningWallFreshCounter)
	if !ok {
		return ""
	}
	// The live lease setting, read once per decision. It decides whether a leased ephemeral worker
	// counts, so a failed read skips the count rather than counting without it.
	lease, lerr := s.currentEphemeralLease(ctx)
	if lerr != nil {
		slog.Error("health: ephemeral lease for planning-wall-fresh reason", "run_id", r.ID, "error", lerr)
		return ""
	}
	n, cerr := q.CountOnlineWorkersSatisfyingPlanningWallFresh(ctx, store.CountOnlineWorkersSatisfyingPlanningWallFreshParams{
		RunID:          r.ID,
		UserID:         r.UserID,
		EphemeralLease: LeaseInterval(lease),
	})
	if cerr != nil {
		slog.Error("health: count online workers satisfying planning wall fresh", "run_id", r.ID, "error", cerr)
		return ""
	}
	if n == 0 {
		return reasonNoPlanningWallFreshCapableWorker
	}
	return ""
}
