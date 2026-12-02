package workersvc

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// homeDecisionsStore scripts the two reads OpenDecisionRunIDs makes and the by-ids read of
// ListRunsForUserByIDs. The embedded nil Store panics on any other query, so a stray read fails loudly.
type homeDecisionsStore struct {
	Store
	ids    []uuid.UUID
	idsErr error
	// revisingRuns are the runs whose latest plan-ish message is a plan_revising.
	revisingRuns map[uuid.UUID]bool
	revisingErr  error
	// revisingCalls holds the ids each ListPlanRevisionStateForRuns call asked about.
	revisingCalls [][]uuid.UUID

	byIDsCalls []store.ListRunsForUserByIDsParams
	byIDsRows  []store.ListRunsForUserByIDsRow
}

func (s *homeDecisionsStore) ListOpenDecisionRunIDsForUser(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	return s.ids, s.idsErr
}

func (s *homeDecisionsStore) ListPlanRevisionStateForRuns(_ context.Context, runIDs []uuid.UUID) ([]store.ListPlanRevisionStateForRunsRow, error) {
	s.revisingCalls = append(s.revisingCalls, slices.Clone(runIDs))
	if s.revisingErr != nil {
		return nil, s.revisingErr
	}
	var rows []store.ListPlanRevisionStateForRunsRow
	for _, id := range runIDs {
		if s.revisingRuns[id] {
			rows = append(rows, store.ListPlanRevisionStateForRunsRow{RunID: id, Seq: 2, Kind: "plan_revising"})
		}
	}
	return rows, nil
}

func (s *homeDecisionsStore) ListRunsForUserByIDs(_ context.Context, arg store.ListRunsForUserByIDsParams) ([]store.ListRunsForUserByIDsRow, error) {
	s.byIDsCalls = append(s.byIDsCalls, arg)
	return s.byIDsRows, nil
}

func newHomeDecisionIDs(n int) []uuid.UUID {
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.New()
	}
	return ids
}

func homeDecisionsService(st Store) *Service {
	return New(st, nil, Params{})
}

// Twelve plan gates that are being revised sit ahead of one real decision. The revising check runs
// before the cap of eleven, so the real decision is returned; capping first would fill the
// answer with gates that are not waiting on the user and return nothing.
func TestOpenDecisionRunIDsDropsRevisingGatesBeforeTheCap(t *testing.T) {
	revising := newHomeDecisionIDs(12)
	real := uuid.New()
	st := &homeDecisionsStore{ids: append(slices.Clone(revising), real), revisingRuns: map[uuid.UUID]bool{}}
	for _, id := range revising {
		st.revisingRuns[id] = true
	}

	got, fetchedFull, err := homeDecisionsService(st).OpenDecisionRunIDs(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("OpenDecisionRunIDs: %v", err)
	}
	if !slices.Equal(got, []uuid.UUID{real}) {
		t.Fatalf("ids = %v, want only the real decision %v", got, real)
	}
	if fetchedFull {
		t.Error("fetchedFull = true for 13 ids read, want false")
	}
	if len(st.revisingCalls) != 1 || len(st.revisingCalls[0]) != 13 {
		t.Errorf("revising check covered %v ids per call, want one call over all 13 read ids", callSizes(st.revisingCalls))
	}
}

func callSizes(calls [][]uuid.UUID) []int {
	out := make([]int, len(calls))
	for i, c := range calls {
		out[i] = len(c)
	}
	return out
}

func TestOpenDecisionRunIDsCapAndFetchedFull(t *testing.T) {
	for _, tc := range []struct {
		name     string
		read     int
		wantN    int
		wantFull bool
	}{
		{"none", 0, 0, false},
		{"under the cap", 5, 5, false},
		{"exactly ten", 10, 10, false},
		{"exactly eleven", 11, 11, false},
		{"twelve is capped at eleven", 12, 11, false},
		{"one short of the store limit", 49, 11, false},
		{"the store limit reads as full", 50, 11, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := newHomeDecisionIDs(tc.read)
			st := &homeDecisionsStore{ids: read}
			got, fetchedFull, err := homeDecisionsService(st).OpenDecisionRunIDs(context.Background(), uuid.New())
			if err != nil {
				t.Fatalf("OpenDecisionRunIDs: %v", err)
			}
			if len(got) != tc.wantN {
				t.Fatalf("returned %d ids, want %d", len(got), tc.wantN)
			}
			if !slices.Equal(got, read[:tc.wantN]) {
				t.Errorf("ids = %v, want the first %d read ids in order %v", got, tc.wantN, read[:tc.wantN])
			}
			if fetchedFull != tc.wantFull {
				t.Errorf("fetchedFull = %v, want %v", fetchedFull, tc.wantFull)
			}
		})
	}
}

// Dropping revising gates keeps the order of the others, and a store-limit read stays "full" even
// when the survivors are few: decisions beyond the fifty read are unknown.
func TestOpenDecisionRunIDsKeepsOrderAndFullFlagAfterFiltering(t *testing.T) {
	read := newHomeDecisionIDs(50)
	st := &homeDecisionsStore{ids: read, revisingRuns: map[uuid.UUID]bool{}}
	for i, id := range read {
		if i%2 == 0 {
			st.revisingRuns[id] = true
		}
	}
	got, fetchedFull, err := homeDecisionsService(st).OpenDecisionRunIDs(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("OpenDecisionRunIDs: %v", err)
	}
	var want []uuid.UUID
	for i, id := range read {
		if i%2 == 1 && len(want) < OpenDecisionReturnLimit {
			want = append(want, id)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ids = %v, want the first %d odd-indexed ids %v", got, OpenDecisionReturnLimit, want)
	}
	if !fetchedFull {
		t.Error("fetchedFull = false after reading 50 ids, want true")
	}
}

// An unreadable revising flag is decoration, as in the run list: every id is kept.
func TestOpenDecisionRunIDsKeepsIDsWhenRevisingReadFails(t *testing.T) {
	read := newHomeDecisionIDs(3)
	st := &homeDecisionsStore{ids: read, revisingErr: errors.New("revising read down")}
	got, _, err := homeDecisionsService(st).OpenDecisionRunIDs(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("a failed revising read must not fail the read: %v", err)
	}
	if !slices.Equal(got, read) {
		t.Fatalf("ids = %v, want every read id %v", got, read)
	}
}

func TestOpenDecisionRunIDsReturnsTheStoreError(t *testing.T) {
	boom := errors.New("store down")
	st := &homeDecisionsStore{idsErr: boom}
	got, fetchedFull, err := homeDecisionsService(st).OpenDecisionRunIDs(context.Background(), uuid.New())
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the store error", err)
	}
	if got != nil || fetchedFull {
		t.Errorf("ids = %v, fetchedFull = %v on error, want nothing", got, fetchedFull)
	}
	if len(st.revisingCalls) != 0 {
		t.Errorf("revising read made after a failed id read: %v", callSizes(st.revisingCalls))
	}
}

func TestListRunsForUserByIDsSetsOwnerIDsAndCutoff(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	user := uuid.New()
	ids := newHomeDecisionIDs(OpenDecisionFetchLimit)
	st := &homeDecisionsStore{byIDsRows: []store.ListRunsForUserByIDsRow{{PriorityClass: "normal"}}}
	svc := New(st, nil, Params{WorkerBackgroundGrace: 90 * time.Minute})
	svc.SetClock(func() time.Time { return now })

	rows, err := svc.ListRunsForUserByIDs(context.Background(), user, ids)
	if err != nil {
		t.Fatalf("ListRunsForUserByIDs: %v", err)
	}
	if len(rows) != 1 || rows[0].PriorityClass != "normal" {
		t.Fatalf("rows = %+v, want the store's rows", rows)
	}
	if len(st.byIDsCalls) != 1 {
		t.Fatalf("store calls = %d, want 1", len(st.byIDsCalls))
	}
	arg := st.byIDsCalls[0]
	if arg.UserID != user || !slices.Equal(arg.Ids, ids) {
		t.Errorf("owner/ids = %v/%d ids, want the caller's", arg.UserID, len(arg.Ids))
	}
	if wantCutoff := now.Add(-90 * time.Minute); !arg.BackgroundGraceCutoff.Valid || !arg.BackgroundGraceCutoff.Time.Equal(wantCutoff) {
		t.Errorf("cutoff = %v, want now minus the background grace %v", arg.BackgroundGraceCutoff, wantCutoff)
	}
}

func TestListRunsForUserByIDsRefusesOverTheLimitAndSkipsEmpty(t *testing.T) {
	st := &homeDecisionsStore{}
	svc := homeDecisionsService(st)

	if _, err := svc.ListRunsForUserByIDs(context.Background(), uuid.New(), newHomeDecisionIDs(OpenDecisionFetchLimit+1)); !errors.Is(err, ErrTooManyRunIDs) {
		t.Fatalf("err = %v, want ErrTooManyRunIDs for %d ids", err, OpenDecisionFetchLimit+1)
	}
	rows, err := svc.ListRunsForUserByIDs(context.Background(), uuid.New(), nil)
	if err != nil || len(rows) != 0 {
		t.Fatalf("empty ids: rows = %v, err = %v, want nothing", rows, err)
	}
	if len(st.byIDsCalls) != 0 {
		t.Fatalf("store reads = %d, want none for a refused or empty request", len(st.byIDsCalls))
	}
}
