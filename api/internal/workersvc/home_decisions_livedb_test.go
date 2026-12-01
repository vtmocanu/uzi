package workersvc

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres. PRD #4848: the Slack App
// Home's open decisions read real SQL (ListOpenDecisionRunIDsForUser) and the real plan-revising
// detection (ListPlanRevisionStateForRuns) together, since each half passes alone against a fake.

// homeDecisionIID gives every seeded issue run its own iid, as the one-active-run-per-issue index needs.
var homeDecisionIID int64 = 4_848_100

// homeDecisionRun inserts an issue run owned by user at status, entered at statusSince, and
// returns its id. A real decision needs no messages; plan-ish messages come from seedPlanMessages.
func (e codexTestEnv) homeDecisionRun(t *testing.T, user, repo uuid.UUID, status string, statusSince time.Time) uuid.UUID {
	t.Helper()
	homeDecisionIID++
	id := uuid.New()
	e.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status, status_since)
	        VALUES ($1, $2, $3, 'issue', $4, 't', 'd', $5, $6)`, id, user, repo, homeDecisionIID, status, statusSince)
	return id
}

// seedPlanMessages writes the run's plan-ish messages in order, seq 1..n. The run is revising iff the
// last is a plan_revising, which is the rule PlanRevisingForRuns reads.
func (e codexTestEnv) seedPlanMessages(t *testing.T, run uuid.UUID, kinds ...string) {
	t.Helper()
	for i, kind := range kinds {
		e.exec(`INSERT INTO run_messages (run_id, seq, kind, payload) VALUES ($1, $2, $3, '{}'::jsonb)`, run, i+1, kind)
	}
}

// Twelve plan gates that are being revised are older than one that is not. The revising gates are
// dropped before the cap of eleven, so the real decision is returned; with the cap first the answer
// would be eleven revising gates and then nothing.
func TestOpenDecisionRunIDsSkipsRevisingGatesLiveDB(t *testing.T) {
	env := setupCodexLiveDB(t)
	owner, _, repo := env.seedCodexInfra(t)
	other, _, otherRepo := env.seedCodexInfra(t)
	base := time.Now().Add(-6 * time.Hour).Truncate(time.Second)

	var revising []uuid.UUID
	for i := range 12 {
		id := env.homeDecisionRun(t, owner, repo, "awaiting_approval", base.Add(time.Duration(i)*time.Minute))
		env.seedPlanMessages(t, id, "plan", "plan_revising")
		revising = append(revising, id)
	}
	// Revised and re-presented: its latest plan-ish message is a plan again, so it is waiting on the user.
	revised := env.homeDecisionRun(t, owner, repo, "awaiting_approval", base.Add(time.Hour))
	env.seedPlanMessages(t, revised, "plan", "plan_revising", "plan")
	// A plain gate and a question, newer still.
	gate := env.homeDecisionRun(t, owner, repo, "awaiting_approval", base.Add(2*time.Hour))
	env.seedPlanMessages(t, gate, "plan")
	question := env.homeDecisionRun(t, owner, repo, "awaiting_input", base.Add(3*time.Hour))
	// Not the owner's, and not a decision: neither may appear.
	env.homeDecisionRun(t, other, otherRepo, "awaiting_approval", base.Add(-time.Hour))
	env.homeDecisionRun(t, owner, repo, "running", base.Add(-2*time.Hour))

	svc := New(env.q, env.box, testParams())
	ids, fetchedFull, err := svc.OpenDecisionRunIDs(env.ctx, owner)
	if err != nil {
		t.Fatalf("OpenDecisionRunIDs: %v", err)
	}
	want := []uuid.UUID{revised, gate, question}
	if !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want the three real decisions oldest first %v (revising gates %v dropped)", ids, want, revising)
	}
	if fetchedFull {
		t.Error("fetchedFull = true after 15 ids read, want false")
	}

	// The by-ids read returns exactly those runs, owner-scoped, through the Service wrapper.
	rows, err := svc.ListRunsForUserByIDs(env.ctx, owner, append(slices.Clone(ids), revising[0]))
	if err != nil {
		t.Fatalf("ListRunsForUserByIDs: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("by-ids rows = %d, want the 4 requested runs", len(rows))
	}
	foreign, err := svc.ListRunsForUserByIDs(env.ctx, other, ids)
	if err != nil {
		t.Fatalf("ListRunsForUserByIDs (other owner): %v", err)
	}
	if len(foreign) != 0 {
		t.Fatalf("another owner read %d of the owner's runs by id, want none", len(foreign))
	}
}

// Fifty open gates fill the store's limit: fetchedFull is set, and eleven come back.
func TestOpenDecisionRunIDsReportsAFullFetchLiveDB(t *testing.T) {
	env := setupCodexLiveDB(t)
	owner, _, repo := env.seedCodexInfra(t)
	base := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	var all []uuid.UUID
	for i := range 52 {
		id := env.homeDecisionRun(t, owner, repo, "awaiting_input", base.Add(time.Duration(i)*time.Minute))
		all = append(all, id)
	}

	ids, fetchedFull, err := New(env.q, env.box, testParams()).OpenDecisionRunIDs(env.ctx, owner)
	if err != nil {
		t.Fatalf("OpenDecisionRunIDs: %v", err)
	}
	if !fetchedFull {
		t.Error("fetchedFull = false with 52 open decisions, want true")
	}
	if !slices.Equal(ids, all[:OpenDecisionReturnLimit]) {
		t.Fatalf("ids = %v, want the %d longest-waiting runs %v", ids, OpenDecisionReturnLimit, all[:OpenDecisionReturnLimit])
	}
}
