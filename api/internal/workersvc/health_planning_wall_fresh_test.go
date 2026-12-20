package workersvc

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5207: the queued-reason rung that names a run no current worker can claim because its claim
// would carry planning_wall_fresh and no eligible online worker advertises planning_wall_fresh_v1. These
// tests pin the rung's wiring against the optional count read (the SQL itself is pinned against a real
// Postgres by TestPlanningWallFreshHealthReasonLiveDB).

// planningWallFreshHealthStore adds the optional count read to healthFakeStore: it answers a canned count
// or error and records every call's params.
type planningWallFreshHealthStore struct {
	*healthFakeStore
	count  int64
	err    error
	params []store.CountOnlineWorkersSatisfyingPlanningWallFreshParams
}

func (f *planningWallFreshHealthStore) CountOnlineWorkersSatisfyingPlanningWallFresh(_ context.Context, arg store.CountOnlineWorkersSatisfyingPlanningWallFreshParams) (int64, error) {
	f.params = append(f.params, arg)
	return f.count, f.err
}

// leaseErrorEphemeralSettings answers the ephemeral lease read with an error, so the rung's lease read
// fails while the kill-switch read stays quiet.
type leaseErrorEphemeralSettings struct{ err error }

func (leaseErrorEphemeralSettings) EphemeralWorkersEnabled(context.Context) (bool, error) {
	return true, nil
}

func (f leaseErrorEphemeralSettings) EphemeralLease(context.Context) (time.Duration, error) {
	return 0, f.err
}

// planningWallFreshRow is a queued issue run, past the queued threshold, whose claim would carry
// planning_wall_fresh.
func planningWallFreshRow() store.ListActiveRunsForHealthRow {
	r := runRow("queued")
	r.Kind = "issue"
	r.StatusSince = ago(15 * time.Minute)
	r.PlanningWallFreshRequired = true
	return r
}

// planningWallFreshEval runs one detector tick for r over a one-worker free fleet whose count read answers
// count / countErr, and returns the health write and the count calls. settings is the Service's
// ephemeral settings reader (nil leaves it unset).
func planningWallFreshEval(t *testing.T, r store.ListActiveRunsForHealthRow, settings EphemeralSettingsReader, count int64, countErr error) (store.SetRunHealthParams, []store.CountOnlineWorkersSatisfyingPlanningWallFreshParams) {
	t.Helper()
	fs := &healthFakeStore{active: []store.ListActiveRunsForHealthRow{r}, onlineWorkers: 1, freeSlotWorkers: 1}
	q := &planningWallFreshHealthStore{healthFakeStore: fs, count: count, err: countErr}
	svc := healthSvc(fs, defaultHealthSettings())
	svc.q = q
	svc.ephemeralSettings = settings
	svc.detectRunHealth(context.Background(), t0)
	return lastWrite(t, fs, r.ID), q.params
}

// planningWallFreshControl evaluates r with PlanningWallFreshRequired cleared, through a fresh fake and
// service under the same settings, and requires the generic wait: the reason every "falls through" case
// must equal, and a premise that makes the equality meaningful.
func planningWallFreshControl(t *testing.T, r store.ListActiveRunsForHealthRow, settings EphemeralSettingsReader, wantReason string) store.SetRunHealthParams {
	t.Helper()
	r.PlanningWallFreshRequired = false
	got, calls := planningWallFreshEval(t, r, settings, 0, nil)
	if len(calls) != 0 {
		t.Fatalf("control (field cleared) issued %d count calls, want 0", len(calls))
	}
	if got.HealthReason.String != wantReason {
		t.Fatalf("control reason = %q, want %q", got.HealthReason.String, wantReason)
	}
	return got
}

func TestHealthQueuedReasonNoPlanningWallFreshCapableWorker(t *testing.T) {
	settings := fakeEphemeralSettings{on: true, lease: time.Hour}

	t.Run("required, no capable worker", func(t *testing.T) {
		r := planningWallFreshRow()
		got, calls := planningWallFreshEval(t, r, settings, 0, nil)
		if got.HealthReason.String != reasonNoPlanningWallFreshCapableWorker {
			t.Fatalf("reason = %q, want %q", got.HealthReason.String, reasonNoPlanningWallFreshCapableWorker)
		}
		if got.Health != healthWaitingWorker {
			t.Fatalf("health = %q, want %q", got.Health, healthWaitingWorker)
		}
		if len(calls) != 1 {
			t.Fatalf("count calls = %d, want 1", len(calls))
		}
		c := calls[0]
		if c.RunID != r.ID || c.UserID != r.UserID {
			t.Fatalf("count params run=%s user=%s, want run=%s user=%s", c.RunID, c.UserID, r.ID, r.UserID)
		}
		// The service's configured one-hour lease reaches the count as a valid interval, so a leased
		// ephemeral worker can be counted.
		if !c.EphemeralLease.Valid || c.EphemeralLease.Microseconds != 3_600_000_000 || c.EphemeralLease.Days != 0 || c.EphemeralLease.Months != 0 {
			t.Fatalf("count lease = %+v, want a valid one-hour interval", c.EphemeralLease)
		}
	})

	t.Run("required, no lease configured passes a NULL interval", func(t *testing.T) {
		got, calls := planningWallFreshEval(t, planningWallFreshRow(), fakeEphemeralSettings{on: true}, 0, nil)
		if got.HealthReason.String != reasonNoPlanningWallFreshCapableWorker {
			t.Fatalf("reason = %q, want %q", got.HealthReason.String, reasonNoPlanningWallFreshCapableWorker)
		}
		if len(calls) != 1 || calls[0].EphemeralLease != (pgtype.Interval{}) {
			t.Fatalf("count calls = %+v, want one call with the NULL interval", calls)
		}
	})

	for _, count := range []int64{1, 3} {
		t.Run(fmt.Sprintf("required, count %d falls through", count), func(t *testing.T) {
			r := planningWallFreshRow()
			want := planningWallFreshControl(t, r, settings, reasonWaitingWorker)
			got, calls := planningWallFreshEval(t, r, settings, count, nil)
			if len(calls) != 1 {
				t.Fatalf("count calls = %d, want 1", len(calls))
			}
			if got.Health != want.Health || got.HealthReason.String != want.HealthReason.String {
				t.Fatalf("health=%q reason=%q, want the cleared-field control health=%q reason=%q",
					got.Health, got.HealthReason.String, want.Health, want.HealthReason.String)
			}
		})
	}

	t.Run("not required, no count read", func(t *testing.T) {
		r := planningWallFreshRow()
		r.PlanningWallFreshRequired = false
		got, calls := planningWallFreshEval(t, r, settings, 0, nil)
		if len(calls) != 0 {
			t.Fatalf("count calls = %d, want 0 for a run that does not require the capability", len(calls))
		}
		if got.HealthReason.String != reasonWaitingWorker {
			t.Fatalf("reason = %q, want %q", got.HealthReason.String, reasonWaitingWorker)
		}
	})

	t.Run("count error falls through", func(t *testing.T) {
		r := planningWallFreshRow()
		want := planningWallFreshControl(t, r, settings, reasonWaitingWorker)
		got, calls := planningWallFreshEval(t, r, settings, 0, errors.New("count unavailable"))
		if len(calls) != 1 {
			t.Fatalf("count calls = %d, want 1", len(calls))
		}
		if got.Health != want.Health || got.HealthReason.String != want.HealthReason.String {
			t.Fatalf("health=%q reason=%q, want the cleared-field control health=%q reason=%q",
				got.Health, got.HealthReason.String, want.Health, want.HealthReason.String)
		}
	})

	t.Run("lease read error skips the count and falls through", func(t *testing.T) {
		r := planningWallFreshRow()
		leaseErr := leaseErrorEphemeralSettings{err: errors.New("lease setting unreadable")}
		want := planningWallFreshControl(t, r, leaseErr, reasonWaitingWorker)
		// A count that would answer zero proves the skip: were it called, the reason would be the block.
		got, calls := planningWallFreshEval(t, r, leaseErr, 0, nil)
		if len(calls) != 0 {
			t.Fatalf("count calls = %d, want 0 when the lease cannot be read", len(calls))
		}
		if got.Health != want.Health || got.HealthReason.String != want.HealthReason.String {
			t.Fatalf("health=%q reason=%q, want the cleared-field control health=%q reason=%q",
				got.Health, got.HealthReason.String, want.Health, want.HealthReason.String)
		}
	})

	t.Run("profile-bound run is answered by the isolated lane, never the count", func(t *testing.T) {
		r := planningWallFreshRow()
		r.EgressProfileID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
		want := planningWallFreshControl(t, r, settings, reasonWaitingIsolatedLane)
		got, calls := planningWallFreshEval(t, r, settings, 0, nil)
		if len(calls) != 0 {
			t.Fatalf("count calls = %d, want 0 for a profile-bound run", len(calls))
		}
		if got.HealthReason.String == reasonNoPlanningWallFreshCapableWorker {
			t.Fatalf("profile-bound run got the planning-wall-fresh reason %q", got.HealthReason.String)
		}
		if got.Health != want.Health || got.HealthReason.String != want.HealthReason.String {
			t.Fatalf("health=%q reason=%q, want the cleared-field control health=%q reason=%q",
				got.Health, got.HealthReason.String, want.Health, want.HealthReason.String)
		}
	})

	t.Run("a store without the count read skips the rung", func(t *testing.T) {
		r := planningWallFreshRow()
		want := planningWallFreshControl(t, r, settings, reasonWaitingWorker)
		fs := &healthFakeStore{active: []store.ListActiveRunsForHealthRow{r}, onlineWorkers: 1, freeSlotWorkers: 1}
		svc := healthSvc(fs, defaultHealthSettings())
		svc.ephemeralSettings = settings
		svc.detectRunHealth(context.Background(), t0)
		got := lastWrite(t, fs, r.ID)
		if got.Health != want.Health || got.HealthReason.String != want.HealthReason.String {
			t.Fatalf("health=%q reason=%q, want the cleared-field control health=%q reason=%q",
				got.Health, got.HealthReason.String, want.Health, want.HealthReason.String)
		}
	})
}

// TestHealthReasonNoPlanningWallFreshCapableWorkerText pins the operator-visible wording.
func TestHealthReasonNoPlanningWallFreshCapableWorkerText(t *testing.T) {
	const want = "no eligible online worker advertises planning_wall_fresh_v1, which this fresh-context planning resume requires; update or provision a current worker"
	if reasonNoPlanningWallFreshCapableWorker != want {
		t.Fatalf("reason text drifted: %q", reasonNoPlanningWallFreshCapableWorker)
	}
}
