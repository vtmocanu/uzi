package handler

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// selfUsageScopeStore records the user every self-usage read was scoped to and can fail one read.
type selfUsageScopeStore struct {
	*runsStore
	users []uuid.UUID
	// failRead names the read that fails with err: "usage", "outcomes" or "prs".
	failRead string
	err      error
}

func (s *selfUsageScopeStore) SelfUsage(ctx context.Context, id uuid.UUID) (store.SelfUsageRow, error) {
	s.users = append(s.users, id)
	if s.failRead == "usage" {
		return store.SelfUsageRow{}, s.err
	}
	return s.runsStore.SelfUsage(ctx, id)
}

func (s *selfUsageScopeStore) SelfRunOutcomes(ctx context.Context, arg store.SelfRunOutcomesParams) (store.SelfRunOutcomesRow, error) {
	s.users = append(s.users, arg.UserID)
	if s.failRead == "outcomes" {
		return store.SelfRunOutcomesRow{}, s.err
	}
	return s.runsStore.SelfRunOutcomes(ctx, arg)
}

func (s *selfUsageScopeStore) SelfPRCounts(ctx context.Context, id uuid.UUID) (store.SelfPRCountsRow, error) {
	s.users = append(s.users, id)
	if s.failRead == "prs" {
		return store.SelfPRCountsRow{}, s.err
	}
	return s.runsStore.SelfPRCounts(ctx, id)
}

func populatedSelfUsageStore() *runsStore {
	return &runsStore{
		selfUsage: store.SelfUsageRow{
			LifetimeInputTokens: 5000, LifetimeCacheReadTokens: 1200, LifetimeCacheCreationTokens: 300,
			LifetimeOutputTokens: 2500, LifetimeCostUsd: numericFor(0.42), LifetimeSubscriptionRunCount: 2, LifetimeUnreportedRunCount: 1,
			Last7InputTokens: 800, Last7CacheReadTokens: 90, Last7OutputTokens: 400, Last7CostUsd: numericFor(0.07),
			Last7SubscriptionRunCount: 1, Last7UnreportedRunCount: 1,
			RunCount: 3,
		},
		selfRunOutcomes: store.SelfRunOutcomesRow{
			LifetimeFinished: 100, LifetimeCompleted: 80, LifetimeCancelled: 5, LifetimePlanRejected: 3, LifetimeFailed: 12, LifetimeNeedsLanding: 4,
			Last7Finished: 20, Last7Completed: 15, Last7Cancelled: 1, Last7PlanRejected: 1, Last7Failed: 3, Last7NeedsLanding: 1,
			LifetimeFailOrigins: []byte(`{"agent_failure": 8, "run_timeout": 3, "unknown": 1}`),
			Last7FailOrigins:    []byte(`{"agent_failure": 2, "run_timeout": 1}`),
		},
		selfPRCounts: store.SelfPRCountsRow{LifetimePrCount: 7, Last7PrCount: 3},
	}
}

// The Slack App Home's 7-day line reads SelfUsageForViewer, which must be exactly the body SelfUsage
// serves, from reads scoped to the viewer alone.
func TestSelfUsageForViewerMatchesSelfUsage(t *testing.T) {
	viewer := store.User{ID: uuid.New()}
	st := &selfUsageScopeStore{runsStore: populatedSelfUsageStore()}
	h := newRunsHandler(t, st)

	req := httptest.NewRequest(http.MethodGet, "/api/usage", nil)
	httpRec := httptest.NewRecorder()
	h.SelfUsage(httpRec, req.WithContext(mw.ContextWithUser(req.Context(), viewer)))
	if httpRec.Code != http.StatusOK {
		t.Fatalf("SelfUsage = %d: %s", httpRec.Code, httpRec.Body)
	}

	// A context with no user: the viewer argument is all the read needs.
	dto, err := h.SelfUsageForViewer(context.Background(), viewer)
	if err != nil {
		t.Fatalf("SelfUsageForViewer: %v", err)
	}
	direct := httptest.NewRecorder()
	httpx.JSON(direct, http.StatusOK, dto)
	if !bytes.Equal(direct.Body.Bytes(), httpRec.Body.Bytes()) {
		t.Fatalf("SelfUsageForViewer differs from SelfUsage: %s", firstByteDifference(httpRec.Body.Bytes(), direct.Body.Bytes()))
	}

	// The fixture reached the DTO, so the equality above is about real data.
	if dto.Lifetime.InputTokens != 5000 || dto.Last7Days.OutputTokens != 400 || dto.RunCount != 3 ||
		dto.LifetimePRCount != 7 || dto.Last7PRCount != 3 || dto.Last7UnreportedRunCount != 1 || dto.Outcomes.Last7Days.Failed != 3 {
		t.Fatalf("SelfUsageForViewer lost fixture data: %+v", dto)
	}

	// Two full reads (one per path), every one scoped to the viewer.
	if len(st.users) != 6 {
		t.Fatalf("self reads = %d, want 6 (three reads, two calls)", len(st.users))
	}
	for _, id := range st.users {
		if id != viewer.ID {
			t.Fatalf("a self read was scoped to %s, want only the viewer %s", id, viewer.ID)
		}
	}
}

// A failing read comes back to the caller (the Home shows no usage line) and, through the HTTP
// handler, as the generic 500 without the cause.
func TestSelfUsageForViewerReturnsReadErrors(t *testing.T) {
	boom := errors.New("self usage store unavailable")
	for _, read := range []string{"usage", "outcomes", "prs"} {
		t.Run(read, func(t *testing.T) {
			st := &selfUsageScopeStore{runsStore: populatedSelfUsageStore(), failRead: read, err: boom}
			h := newRunsHandler(t, st)
			dto, err := h.SelfUsageForViewer(context.Background(), store.User{ID: uuid.New()})
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want %v", err, boom)
			}
			if dto.Lifetime.InputTokens != 0 || dto.RunCount != 0 {
				t.Fatalf("a failed read returned data: %+v", dto)
			}

			req := httptest.NewRequest(http.MethodGet, "/api/usage", nil)
			rec := httptest.NewRecorder()
			h.SelfUsage(rec, req.WithContext(mw.ContextWithUser(req.Context(), store.User{ID: uuid.New()})))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("SelfUsage = %d, want 500", rec.Code)
			}
		})
	}
}

// Malformed per-origin failure counts are an error too, never a quietly empty breakdown.
func TestSelfUsageForViewerRejectsMalformedFailOrigins(t *testing.T) {
	st := populatedSelfUsageStore()
	st.selfRunOutcomes.Last7FailOrigins = []byte(`{"agent_failure": "many"}`)
	if dto, err := newRunsHandler(t, st).SelfUsageForViewer(context.Background(), store.User{ID: uuid.New()}); err == nil {
		t.Fatalf("SelfUsageForViewer = %+v, want an error for malformed fail_origins", dto)
	}
}
