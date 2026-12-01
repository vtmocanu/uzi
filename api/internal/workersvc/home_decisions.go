package workersvc

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
)

const (
	// OpenDecisionFetchLimit is the most run ids ListOpenDecisionRunIDsForUser returns (its LIMIT)
	// and the most ListRunsForUserByIDs accepts, so the by-ids read that follows stays bounded.
	OpenDecisionFetchLimit = 50
	// OpenDecisionReturnLimit is how many open decisions OpenDecisionRunIDs returns: the Slack App
	// Home shows ten, and the eleventh proves there are more.
	OpenDecisionReturnLimit = 11
)

// ErrTooManyRunIDs is ListRunsForUserByIDs refusing a list longer than OpenDecisionFetchLimit.
var ErrTooManyRunIDs = errors.New("workersvc: too many run ids")

// OpenDecisionRunIDs returns the ids of the user's runs that are waiting on a human decision (the
// plan gate or a question), oldest wait first, for the Slack App Home (PRD #4848). The Home shows ten,
// so it returns the first OpenDecisionReturnLimit that are really waiting on the user.
//
// A plan gate that is being revised is waiting on the lead, not the user: it is dropped here, and
// before the cap, so a user with a dozen revising gates older than a real decision still sees it.
// The check is best-effort, as the run list's revising flag is: if it cannot be read, every id is
// kept (a revising gate then shows as waiting, which is the run list's own failure mode too).
//
// fetchedFull reports that the store hit its limit, so more decisions may exist than were read. The
// caller adds it to "more than ten survived" to decide whether to say there are more.
func (s *Service) OpenDecisionRunIDs(ctx context.Context, userID uuid.UUID) (ids []uuid.UUID, fetchedFull bool, err error) {
	raw, err := s.q.ListOpenDecisionRunIDsForUser(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	fetchedFull = len(raw) >= OpenDecisionFetchLimit
	revising, err := s.PlanRevisingForRuns(ctx, raw)
	if err != nil {
		slog.Error("open decisions: plan revising states", "error", err)
		revising = nil
	}
	ids = make([]uuid.UUID, 0, min(len(raw), OpenDecisionReturnLimit))
	for _, id := range raw {
		if revising[id] { // a nil map reads false
			continue
		}
		ids = append(ids, id)
		if len(ids) == OpenDecisionReturnLimit {
			break
		}
	}
	return ids, fetchedFull, nil
}
