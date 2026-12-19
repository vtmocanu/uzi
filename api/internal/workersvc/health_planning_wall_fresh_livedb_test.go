package workersvc

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5207 LiveDB coverage of the queued-reason planning-wall-fresh rung: the real
// CountOnlineWorkersSatisfyingPlanningWallFresh SQL, the SQL-computed planning_wall_fresh_required
// projection of ListActiveRunsForHealth and the rung wiring in Service.queuedReason, over a throwaway
// Postgres. Skipped unless UZI_TEST_DATABASE_URL points at one (run via ./e2e/run-store-it.sh).
//
// Every sub-case seeds a FRESH user (setupInterlockLiveDB) so one case's fleet never leaks into the next.
// The fleet of each case always holds one online, persistent, intake-accepting worker that predates the
// capability, so the run is never answered by an earlier "no online worker" rung. queuedReason is the
// full (aged-run) evaluation: it has no queued-threshold gate of its own, the detector applies that
// before it calls it.

// planningWallFreshHealthLease is the lease the Service is configured with and the count is called with.
const planningWallFreshHealthLease = time.Hour

type planningWallFreshHealthFix struct {
	e     interlockLiveDB
	svc   *Service
	runID uuid.UUID
}

// newPlanningWallFreshHealthFix seeds a fresh owner with an older persistent worker and one queued
// Claude issue run carrying a planning-wall marker with no session id, so its claim would carry
// planning_wall_fresh.
func newPlanningWallFreshHealthFix(t *testing.T) *planningWallFreshHealthFix {
	t.Helper()
	e := setupInterlockLiveDB(t)
	svc := e.permitService(t)
	svc.SetEphemeralSettings(fakeEphemeralSettings{lease: planningWallFreshHealthLease})
	e.seedHeartbeatWorker(t, nil) // the older persistent intake worker: online, fresh heartbeat, no capability
	runID := e.seedQueuedRun(t, nil, nil)
	e.exec(t, `UPDATE runs SET planning_wall_generation = 1 WHERE id = $1`, runID)
	return &planningWallFreshHealthFix{e: e, svc: svc, runID: runID}
}

// capableWorker seeds an online persistent worker with a fresh heartbeat that advertises
// planning_wall_fresh_v1.
func (f *planningWallFreshHealthFix) capableWorker(t *testing.T) uuid.UUID {
	t.Helper()
	return f.e.seedHeartbeatWorker(t, []string{capability.PlanningWallFreshV1})
}

// count calls the store count for the fixture's run with the given lease interval (a zero interval is NULL).
func (f *planningWallFreshHealthFix) count(t *testing.T, lease pgtype.Interval) int64 {
	t.Helper()
	n, err := f.e.q.CountOnlineWorkersSatisfyingPlanningWallFresh(f.e.ctx, store.CountOnlineWorkersSatisfyingPlanningWallFreshParams{
		RunID: f.runID, UserID: f.e.userID, EphemeralLease: lease,
	})
	if err != nil {
		t.Fatalf("CountOnlineWorkersSatisfyingPlanningWallFresh: %v", err)
	}
	return n
}

// reasons reads the run's ListActiveRunsForHealth row, requires the SQL to project
// planning_wall_fresh_required, and returns queuedReason for the row as projected and for the same row with
// the field cleared (the control).
func (f *planningWallFreshHealthFix) reasons(t *testing.T) (got, control string) {
	t.Helper()
	row := f.e.healthRowFor(t, f.runID)
	if !row.PlanningWallFreshRequired {
		t.Fatal("ListActiveRunsForHealth did not project planning_wall_fresh_required for a marked run with no session id")
	}
	if row.Harness != "claude" || row.Kind != "issue" {
		t.Fatalf("seeded run is harness=%q kind=%q, want a Claude issue run", row.Harness, row.Kind)
	}
	now := time.Now()
	th := thWithLimit(testCustodyLimit)
	got = f.svc.queuedReason(f.e.ctx, now, row, th)
	row.PlanningWallFreshRequired = false
	control = f.svc.queuedReason(f.e.ctx, now, row, th)
	return got, control
}

// wantBlocked asserts the count is zero and the rung names the missing capability, with the generic wait
// as the premise (the same run without the field is simply waiting for a worker).
func (f *planningWallFreshHealthFix) wantBlocked(t *testing.T) {
	t.Helper()
	got, control := f.reasons(t)
	if control != reasonWaitingWorker {
		t.Fatalf("control (field cleared) = %q, want %q", control, reasonWaitingWorker)
	}
	if n := f.count(t, LeaseInterval(planningWallFreshHealthLease)); n != 0 {
		t.Fatalf("count = %d, want 0", n)
	}
	if got != reasonNoPlanningWallFreshCapableWorker {
		t.Fatalf("queuedReason = %q, want %q", got, reasonNoPlanningWallFreshCapableWorker)
	}
}

// wantFallsThrough asserts the count is exactly one capable worker and the reason equals the cleared-field
// control, which is the generic wait and neither an owner hold, a stale-requeue pin nor a cordon.
func (f *planningWallFreshHealthFix) wantFallsThrough(t *testing.T) {
	t.Helper()
	got, control := f.reasons(t)
	if control != reasonWaitingWorker {
		t.Fatalf("control (field cleared) = %q, want %q", control, reasonWaitingWorker)
	}
	if isStaleRequeuePinReason(control) || isManualCordonWaitReason(control) {
		t.Fatalf("control = %q is an owner-hold, stale-pin or cordon reason, so the planning-wall-fresh rung is not reached", control)
	}
	if n := f.count(t, LeaseInterval(planningWallFreshHealthLease)); n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}
	if got != control {
		t.Fatalf("queuedReason = %q, want the cleared-field control %q", got, control)
	}
}

// leaseTo makes the ephemeral worker w a leased worker (live lease, no bound run) for repoID and the
// branch the lease names.
func (f *planningWallFreshHealthFix) leaseTo(t *testing.T, w, repoID uuid.UUID, branch string) {
	t.Helper()
	f.e.exec(t, `UPDATE workers SET ephemeral = true, ephemeral_run_id = NULL,
	             lease_since = now(), lease_repo_id = $2, lease_branch = $3 WHERE id = $1`, w, repoID, branch)
}

// runBranch is the effective branch identity of the seeded issue run, which a lease must name.
func (f *planningWallFreshHealthFix) runBranch(t *testing.T) string {
	t.Helper()
	var iid int64
	if err := f.e.pool.QueryRow(f.e.ctx, `SELECT issue_iid FROM runs WHERE id = $1`, f.runID).Scan(&iid); err != nil {
		t.Fatalf("read issue_iid: %v", err)
	}
	return fmt.Sprintf("agent/issue-%d", iid)
}

// TestPlanningWallFreshHealthReasonLiveDB drives the real Service.queuedReason for a queued run whose claim
// would carry planning_wall_fresh. A fleet whose only workers predate the capability gets the planning-wall-fresh
// reason; a fleet with a capable worker in a claimant shape ClaimRun admits for the run (bound ephemeral,
// leased ephemeral, draining assignee) falls through to the generic wait. The negative cases cover these
// filters of the count: a lease for another repo, an expired or NULL lease, a draining worker that is not the
// run's assignee, an ephemeral worker bound to another run and a fenced worker are not counted. The online,
// isolated-lane and hibernation filters have no negative case here.
func TestPlanningWallFreshHealthReasonLiveDB(t *testing.T) {
	t.Run("a older workers only", func(t *testing.T) {
		f := newPlanningWallFreshHealthFix(t)
		f.wantBlocked(t)
	})

	t.Run("b capable ephemeral worker bound to the run", func(t *testing.T) {
		f := newPlanningWallFreshHealthFix(t)
		w := f.capableWorker(t)
		f.e.exec(t, `UPDATE workers SET ephemeral = true, ephemeral_run_id = $2 WHERE id = $1`, w, f.runID)
		f.wantFallsThrough(t)
	})

	t.Run("c capable leased ephemeral worker", func(t *testing.T) {
		f := newPlanningWallFreshHealthFix(t)
		w := f.capableWorker(t)
		f.leaseTo(t, w, f.e.repoID, f.runBranch(t))
		f.wantFallsThrough(t)

		// A NULL lease interval admits no lease, so the same worker stops counting.
		if n := f.count(t, pgtype.Interval{}); n != 0 {
			t.Fatalf("count with a NULL lease interval = %d, want 0", n)
		}
		// An expired lease admits nothing either, whatever the interval says.
		f.e.exec(t, `UPDATE workers SET lease_since = now() - interval '2 hours' WHERE id = $1`, w)
		f.wantBlocked(t)
	})

	t.Run("d capable leased worker for another repo", func(t *testing.T) {
		f := newPlanningWallFreshHealthFix(t)
		otherRepo := uuid.New()
		f.e.exec(t, `INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
		             SELECT $1, connection_id, 2, 'g/other', 'https://forge.e2e/g/other', 'main', true FROM repos WHERE id = $2`,
			otherRepo, f.e.repoID)
		w := f.capableWorker(t)
		f.leaseTo(t, w, otherRepo, f.runBranch(t))
		f.wantBlocked(t)
	})

	t.Run("e capable draining assignee", func(t *testing.T) {
		f := newPlanningWallFreshHealthFix(t)
		wd := f.capableWorker(t)
		f.e.exec(t, `UPDATE workers SET draining_since = now() WHERE id = $1`, wd)
		// The run is the draining worker's own, long enough ago that no owner-hold window is open: the
		// assignee arm of ClaimRun's claimant clause admits it, a plain intake check would not.
		f.e.exec(t, `UPDATE runs SET worker_id = $2, updated_at = now() - interval '3 hours' WHERE id = $1`, f.runID, wd)
		f.wantFallsThrough(t)
	})

	t.Run("f capable draining worker that is not the assignee", func(t *testing.T) {
		f := newPlanningWallFreshHealthFix(t)
		wd := f.capableWorker(t)
		f.e.exec(t, `UPDATE workers SET draining_since = now() WHERE id = $1`, wd)
		f.wantBlocked(t)
	})

	t.Run("g capable ephemeral worker bound to another run", func(t *testing.T) {
		f := newPlanningWallFreshHealthFix(t)
		otherRun := f.e.seedQueuedRun(t, nil, nil)
		w := f.capableWorker(t)
		f.e.exec(t, `UPDATE workers SET ephemeral = true, ephemeral_run_id = $2 WHERE id = $1`, w, otherRun)
		f.wantBlocked(t)
	})

	t.Run("h capable fenced worker", func(t *testing.T) {
		f := newPlanningWallFreshHealthFix(t)
		w := f.capableWorker(t)
		f.e.exec(t, `UPDATE workers SET maintenance_fenced = true WHERE id = $1`, w)
		f.wantBlocked(t)
	})
}
