package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// planningWallNeedsFreshSession checks the proof for the exact ID currently stored.
// A legacy writer can change session_id without changing the last proven pair.
func planningWallNeedsFreshSession(run store.Run) bool {
	return run.PlanningWallGeneration.Valid &&
		(!run.SessionID.Valid || !run.PlanningWallSessionProofID.Valid ||
			run.PlanningWallSessionProofID.String != run.SessionID.String ||
			!run.PlanningWallSessionProofGeneration.Valid ||
			run.PlanningWallSessionProofGeneration.Int64 <= run.PlanningWallGeneration.Int64)
}

// planningWallFreshClaim reports whether the claim built for run carries planning_wall_fresh (issue #5207):
// the planning-wall proof check above, on a run kind whose claim payload reaches that assembly. Chat
// (ChatClaimPayload), judge, job and eval_grade build their payloads on forks that never read the marker,
// so a marker on such a row is inert. It is the Go twin of the SQL helper fn_planning_wall_fresh_claim that
// ClaimRun, the fleet-spread peer and the fresh resume locked step evaluate, pinned to it by
// TestPlanningWallFreshClaimParityLiveDB.
func planningWallFreshClaim(run store.Run) bool {
	switch run.Kind {
	case runkind.Chat, runkind.Judge, runkind.Job, runkind.EvalGrade:
		return false
	}
	return planningWallNeedsFreshSession(run)
}

// reconciledClaimSession leaves the durable session in runs for custody/history,
// but never offers the latest reconciliation's predecessor transcript to a lead.
// Recovery claims remain fresh until a different session is durably recorded.
func (s *Service) reconciledClaimSession(ctx context.Context, run store.Run) (*string, error) {
	session := textPtr(run.SessionID)
	if session == nil || run.GateRevision == 0 {
		return session, nil
	}
	reader, ok := s.q.(interface {
		LatestRunMilestoneReconciliationSession(context.Context, uuid.UUID) ([][]byte, error)
	})
	if !ok {
		return nil, errors.New("reconciliation session reader unavailable")
	}
	rows, err := reader.LatestRunMilestoneReconciliationSession(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return session, nil
	}
	if len(rows) != 1 || len(bytes.TrimSpace(rows[0])) == 0 {
		return nil, errors.New("invalid reconciliation predecessor session")
	}
	var predecessor *string
	if err := json.Unmarshal(rows[0], &predecessor); err != nil {
		return nil, err
	}
	if predecessor != nil && *predecessor == *session {
		return nil, nil
	}
	return session, nil
}
