package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4322 M2: a provider-bound Claude plan checker (a Codex lead's opposite-family checker) is
// claimable and placeable only on a worker advertising claude_provider_checker_v1 in addition to
// claude_provider_v1 and the plan-checker protocol (cross_check_v1, cross_check_codex_lead_v1). It is the
// Claude twin of codex_provider_checker_capability_livedb_test.go. Every test seeds the checker child
// directly (kind 'cross_check', Claude harness, the five model_provider_* columns set via
// bindRunToProvider, a pending plan check row of a Codex lead); one worker carries only the base set and
// one also carries the checker capability, so the checker capability is the ONLY variable. The vendor
// Claude checker child is the control proving the clause is scoped to a provider-bound child. Skipped
// unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (e2e/run-store-it.sh).

const claudeProviderCheckerCap = "claude_provider_checker_v1"

var (
	// claudeCheckerBaseCaps is the Claude provider set plus the plan-checker protocol a Codex lead's Claude
	// checker needs, without the checker capability.
	claudeCheckerBaseCaps = []string{"cross_check_v1", "cross_check_codex_lead_v1", claudeProviderCap}
	// claudeCheckerCaps is claudeCheckerBaseCaps plus the checker capability.
	claudeCheckerCaps = append(append([]string{}, claudeCheckerBaseCaps...), claudeProviderCheckerCap)
)

// boundClaudeChecker seeds a queued Claude plan-checker child of a Codex lead running on its own
// worker. bound stamps the provider binding; unbound is the vendor-credential control.
func boundClaudeChecker(fx *fleetFixture, bound bool) uuid.UUID {
	fx.t.Helper()
	leadWorker := fx.worker("lead-host", nil, false)
	lead, child := fx.queuedRun(), fx.queuedRun()
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET status='running',worker_id=$2,claim_generation=1,harness='codex',
		auto_approve=true,plan_cross_check_required=true WHERE id=$1`, lead, leadWorker)
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET kind='cross_check',issue_iid=NULL,target_run_id=$2,harness='claude',
		report_only=true,budget_wall_seconds=1800,required_capabilities='{}',required_tools='{}',
		status_since=now()-interval '1 hour' WHERE id=$1`, child, lead)
	mustExec(fx.ctx, fx.t, fx.pool, `INSERT INTO cross_checks
		(lead_run_id,checker_run_id,stage,round,lead_claim_generation,plan_md,milestones,size_class,base_commit,candidate_digest,
		 checker_harness,deadline_at,automatic_rounds_enabled,automatic_revision_limit)
		VALUES ($1,$2,'plan',1,1,'plan','[]','s',repeat('a',40),$3,'claude',now()+interval '5 minutes',false,0)`,
		lead, child, []byte("digest"))
	if bound {
		bindRunToProvider(fx, child, "claude-checker-"+uuid.NewString())
	}
	return child
}

func claudeCheckerClaim(fx *fleetFixture, worker uuid.UUID, caps []string) (store.Run, error) {
	now := time.Now()
	return fx.q.ClaimRun(fx.ctx, store.ClaimRunParams{WorkerID: pgU(worker), UserID: fx.userID,
		CodexCuratedModels:       []string{"gpt-6-sol"},
		CrossCheckEvaluatedAt:    pgtype.Timestamptz{Time: now, Valid: true},
		CrossCheckAffinityCutoff: pgtype.Timestamptz{Time: now.Add(-2 * time.Minute), Valid: true},
		AffinityCutoff:           pgtype.Timestamptz{Time: now.Add(-2 * time.Minute), Valid: true},
		SpreadCutoff:             pgtype.Timestamptz{Time: now.Add(-time.Minute), Valid: true},
		HeartbeatCutoff:          pgtype.Timestamptz{Time: now.Add(-time.Minute), Valid: true},
		WorkerCaps:               []string{}, WorkerProtocolCaps: caps, CapabilityAware: false})
}

// ClaimRun (runtime.sql, the claimant's provider clause).
func TestClaudeProviderCheckerCapabilityClaimRunLiveDB(t *testing.T) {
	t.Run("a base worker cannot claim a bound Claude checker; a checker-capable worker can", func(t *testing.T) {
		fx := newFleetFixture(t)
		t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, "DELETE FROM users WHERE id=$1", fx.userID) })
		child := boundClaudeChecker(fx, true)
		base := fx.jobWorker("base", capOf(4), false, claudeCheckerBaseCaps...)
		got, err := claudeCheckerClaim(fx, base, claudeCheckerBaseCaps)
		wantNoClaim(t, got, err, "base worker, bound Claude checker")
		capable := fx.jobWorker("checker-capable", capOf(4), false, claudeCheckerCaps...)
		got, err = claudeCheckerClaim(fx, capable, claudeCheckerCaps)
		wantClaim(t, got, err, child, "checker-capable worker, bound Claude checker")
		if got.Kind != "cross_check" {
			t.Fatalf("claimed kind %q, want cross_check", got.Kind)
		}
	})
	t.Run("a vendor Claude checker is still claimable by a base worker", func(t *testing.T) {
		fx := newFleetFixture(t)
		t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, "DELETE FROM users WHERE id=$1", fx.userID) })
		child := boundClaudeChecker(fx, false)
		base := fx.jobWorker("base", capOf(4), false, claudeCheckerBaseCaps...)
		got, err := claudeCheckerClaim(fx, base, claudeCheckerBaseCaps)
		wantClaim(t, got, err, child, "base worker, vendor Claude checker")
	})
	t.Run("the checker capability alone does not admit a bound Claude checker", func(t *testing.T) {
		fx := newFleetFixture(t)
		t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, "DELETE FROM users WHERE id=$1", fx.userID) })
		boundClaudeChecker(fx, true)
		onlyChecker := []string{"cross_check_v1", "cross_check_codex_lead_v1", claudeProviderCheckerCap}
		w := fx.jobWorker("checker-only", capOf(4), false, onlyChecker...)
		got, err := claudeCheckerClaim(fx, w, onlyChecker)
		wantNoClaim(t, got, err, "worker with the checker capability but without claude_provider_v1")
	})
}

// The fleet-spread peer mirror: a busy claimant defers to a strictly less loaded eligible peer, so a
// peer that could never claim a bound Claude checker must not be a deferral target.
func TestClaudeProviderCheckerCapabilityPeerLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name         string
		peerCaps     []string
		bound        bool
		wantDeferred bool
	}{
		{"a base peer is not a deferral target for a bound Claude checker", claudeCheckerBaseCaps, true, false},
		{"a checker-capable peer is a deferral target for a bound Claude checker", claudeCheckerCaps, true, true},
		{"a base peer is a deferral target for a vendor Claude checker", claudeCheckerBaseCaps, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFleetFixture(t)
			t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, "DELETE FROM users WHERE id=$1", fx.userID) })
			claimant := fx.jobWorker("claimant", capOf(2), false, claudeCheckerCaps...)
			fx.holdActive(claimant, 1)
			fx.jobWorker("peer", capOf(2), false, tc.peerCaps...)
			child := boundClaudeChecker(fx, tc.bound)
			got, err := claudeCheckerClaim(fx, claimant, claudeCheckerCaps)
			if tc.wantDeferred {
				wantNoClaim(t, got, err, "claimant defers to the eligible less-loaded peer")
				return
			}
			wantClaim(t, got, err, child, "claimant with only an ineligible peer")
		})
	}
}

func TestClaudeProviderCheckerCapabilityCountsLiveDB(t *testing.T) {
	t.Run("CountOnlineWorkersClaimableForRun", func(t *testing.T) {
		fx := newFleetFixture(t)
		t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, "DELETE FROM users WHERE id=$1", fx.userID) })
		bound, vendor := boundClaudeChecker(fx, true), boundClaudeChecker(fx, false)
		fx.jobWorker("base", capOf(2), false, claudeCheckerBaseCaps...)
		if r := claimableRow(fx, bound); r.StrictEligible != 0 || r.Claimable != 0 {
			t.Fatalf("base fleet, bound Claude checker: strict=%d claimable=%d, want 0 and 0", r.StrictEligible, r.Claimable)
		}
		if r := claimableRow(fx, vendor); r.Claimable != 1 {
			t.Fatalf("base fleet, vendor Claude checker: claimable=%d, want 1", r.Claimable)
		}
		fx.jobWorker("checker-capable", capOf(2), false, claudeCheckerCaps...)
		if r := claimableRow(fx, bound); r.Claimable != 1 {
			t.Fatalf("with a checker-capable worker: claimable=%d, want 1", r.Claimable)
		}
	})
	t.Run("CountOnlineWorkersSatisfyingProvider", func(t *testing.T) {
		fx := newFleetFixture(t)
		fx.jobWorker("base", capOf(2), false, claudeCheckerBaseCaps...)
		if got := satisfyingProvider(fx, "claude", "cross_check"); got != 0 {
			t.Fatalf("cross_check kind with a base worker = %d, want 0", got)
		}
		if got := satisfyingProvider(fx, "claude", "issue"); got != 1 {
			t.Fatalf("issue kind with a base worker = %d, want 1", got)
		}
		fx.jobWorker("checker-capable", capOf(2), false, claudeCheckerCaps...)
		if got := satisfyingProvider(fx, "claude", "cross_check"); got != 1 {
			t.Fatalf("cross_check kind with a checker-capable worker = %d, want 1", got)
		}
		// The checker term follows the engine: a Claude checker worker does not satisfy a Codex checker.
		if got := satisfyingProvider(fx, "codex", "cross_check"); got != 0 {
			t.Fatalf("codex cross_check kind with only Claude checker workers = %d, want 0", got)
		}
	})
}

// Placement: the capability-gap trigger (fn_placement_admitting_workers) and the saturation trigger
// (ListSaturationQueuedRunsForEphemeral's two copies).
func TestClaudeProviderCheckerCapabilityPlacementLiveDB(t *testing.T) {
	setup := func(t *testing.T) *fleetFixture {
		fx := newFleetFixture(t)
		optInEphemeral(fx)
		t.Cleanup(func() {
			mustExec(fx.ctx, t, fx.pool, `UPDATE users SET ephemeral_workers_enabled=false WHERE id=$1`, fx.userID)
			mustExec(fx.ctx, t, fx.pool, "DELETE FROM users WHERE id=$1", fx.userID)
		})
		return fx
	}
	iv := leaseInterval(leaseTwoHours)
	t.Run("gap trigger", func(t *testing.T) {
		fx := setup(t)
		bound, vendor := boundClaudeChecker(fx, true), boundClaudeChecker(fx, false)
		fx.jobWorker("base", capOf(1), false, claudeCheckerBaseCaps...)
		got := listedUnplaceable(fx, 1000, iv)
		if !got[bound] {
			t.Fatalf("bound Claude checker %s not listed although only a base worker is online", bound)
		}
		if got[vendor] {
			t.Fatalf("vendor Claude checker %s listed although a base worker can claim it", vendor)
		}
		fx.jobWorker("checker-capable", capOf(1), false, claudeCheckerCaps...)
		if listedUnplaceable(fx, 1000, iv)[bound] {
			t.Fatalf("bound Claude checker %s listed although a checker-capable worker is online", bound)
		}
	})
	t.Run("saturation trigger: a free base worker does not hide the full capable one", func(t *testing.T) {
		fx := setup(t)
		bound := boundClaudeChecker(fx, true)
		fx.holdActive(fx.jobWorker("capable-full", capOf(1), false, claudeCheckerCaps...), 1)
		fx.jobWorker("base-free", capOf(1), false, claudeCheckerBaseCaps...)
		if !listedSaturation(fx, 1000, iv)[bound] {
			t.Fatalf("bound Claude checker %s not listed as saturation although the only capable worker is full", bound)
		}
	})
	t.Run("saturation trigger: a free capable worker is not saturation", func(t *testing.T) {
		fx := setup(t)
		bound := boundClaudeChecker(fx, true)
		fx.holdActive(fx.jobWorker("capable-full", capOf(1), false, claudeCheckerCaps...), 1)
		fx.jobWorker("capable-free", capOf(1), false, claudeCheckerCaps...)
		if listedSaturation(fx, 1000, iv)[bound] {
			t.Fatalf("bound Claude checker %s listed as saturation although a capable worker has a free slot", bound)
		}
	})
}

// Wake: ListHibernationWakeDemand matches the claim, and ListStaleHibernationWakes drops a wake
// whose worker lacks the capability.
func TestClaudeProviderCheckerCapabilityWakeLiveDB(t *testing.T) {
	one := int32(1)
	laneProtocol := func(caps []string) []string {
		return append([]string{"cross_check_lane_v1"}, caps...)
	}
	for _, tc := range []struct {
		name     string
		protocol []string
		want     bool
	}{
		{"base sleeper", laneProtocol(claudeCheckerBaseCaps), false},
		{"checker-capable sleeper", laneProtocol(claudeCheckerCaps), true},
	} {
		t.Run("demand/"+tc.name, func(t *testing.T) {
			fx := newFleetFixture(t)
			t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, `DELETE FROM users WHERE id = $1`, fx.userID) })
			h := hostedWorker(fx, wakeWorkerOpts{protocol: tc.protocol, crossSlots: &one})
			child := boundClaudeChecker(fx, true)
			setHibernated(fx, h, "hibernated")
			demanded := wakeDemandFor(fx, nil)[child] == h
			if demanded != tc.want {
				t.Fatalf("demand lists the bound Claude checker for the sleeper = %v, want %v", demanded, tc.want)
			}
			if claimed := claimsAfterWake(fx, h, child, nil, "cross_check", false); claimed != demanded {
				t.Fatalf("differential: demand=%v but the awake worker's claim=%v", demanded, claimed)
			}
		})
		t.Run("suppress/"+tc.name, func(t *testing.T) {
			fx := newFleetFixture(t)
			t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, `DELETE FROM users WHERE id = $1`, fx.userID) })
			w := hostedWorker(fx, wakeWorkerOpts{protocol: tc.protocol, crossSlots: &one})
			child := boundClaudeChecker(fx, true)
			setHibernated(fx, w, "waking")
			mustExec(fx.ctx, t, fx.pool, `INSERT INTO hibernation_wakes(run_id,worker_id,first_woken_at) VALUES($1,$2,now())`, child, w)
			suppressed, err := fx.q.HibernationWakeSuppresses(fx.ctx, store.HibernationWakeSuppressesParams{
				RunID: child, CodexCuratedModels: []string{"gpt-6-sol"}, WakeTimeout: leaseInterval(leaseTwoHours), EphemeralLease: leaseInterval(leaseTwoHours),
				CrossCheckEvaluatedAt: planCrossCheckTime(time.Now()), CrossCheckAffinityCutoff: planCrossCheckTime(time.Now().Add(-time.Hour)),
			})
			if err != nil || suppressed != tc.want {
				t.Fatalf("wake suppression=(%v,%v) want %v", suppressed, err, tc.want)
			}
		})
	}
	stale := func(fx *fleetFixture, run uuid.UUID) bool {
		fx.t.Helper()
		rows, err := fx.q.ListStaleHibernationWakes(fx.ctx, 10000)
		if err != nil {
			fx.t.Fatal(err)
		}
		for _, r := range rows {
			if r.RunID == run {
				return true
			}
		}
		return false
	}
	t.Run("a base worker's wake for a bound Claude checker is stale until it gains the capability", func(t *testing.T) {
		fx := newFleetFixture(t)
		t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, `DELETE FROM users WHERE id = $1`, fx.userID) })
		w := hostedWorker(fx, wakeWorkerOpts{protocol: claudeCheckerBaseCaps})
		child := boundClaudeChecker(fx, true)
		mustExec(fx.ctx, t, fx.pool, `INSERT INTO hibernation_wakes(run_id,worker_id,first_woken_at) VALUES($1,$2,now())`, child, w)
		if !stale(fx, child) {
			t.Fatal("a wake of a base worker for a bound Claude checker is not listed as stale")
		}
		mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, w, claudeCheckerCaps)
		if stale(fx, child) {
			t.Fatal("a wake of a checker-capable worker is listed as stale")
		}
	})
	t.Run("a base worker's wake for a vendor Claude checker is kept", func(t *testing.T) {
		fx := newFleetFixture(t)
		t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, `DELETE FROM users WHERE id = $1`, fx.userID) })
		w := hostedWorker(fx, wakeWorkerOpts{protocol: claudeCheckerBaseCaps})
		child := boundClaudeChecker(fx, false)
		mustExec(fx.ctx, t, fx.pool, `INSERT INTO hibernation_wakes(run_id,worker_id,first_woken_at) VALUES($1,$2,now())`, child, w)
		if stale(fx, child) {
			t.Fatal("a wake of a base worker for a vendor Claude checker is listed as stale")
		}
	})
}

// Reap arm (g), through both statements: LockReapableEphemeralWorkers selects, DeleteLockedEphemeralWorkers
// re-checks the same predicate on a fresh snapshot.
func TestClaudeProviderCheckerCapabilityReapLiveDB(t *testing.T) {
	seed := func(t *testing.T, bound bool, caps []string) (*fleetFixture, uuid.UUID, uuid.UUID, time.Time) {
		fx := newFleetFixture(t)
		t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, "DELETE FROM users WHERE id=$1", fx.userID) })
		r := boundClaudeChecker(fx, bound)
		w := seedEphemeralWorkerBound(fx, r)
		now := time.Now()
		setWorkerClock(fx, w, now, now)
		mustExec(fx.ctx, t, fx.pool, "UPDATE workers SET protocol_capabilities=$2 WHERE id=$1", w, caps)
		return fx, r, w, now
	}
	reaped := func(fx *fleetFixture, now time.Time) {
		fx.t.Helper()
		if _, err := store.ReapEphemeralWorkers(fx.ctx, fx.pool, pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true}, pgtype.Interval{}); err != nil {
			fx.t.Fatal(err)
		}
	}
	t.Run("a base ephemeral worker of a bound Claude checker is reaped, a capable one is kept", func(t *testing.T) {
		fx, _, w, now := seed(t, true, claudeCheckerBaseCaps)
		reaped(fx, now)
		if workerExists(fx, w) {
			t.Fatal("base worker bound to a Claude provider checker was not reaped")
		}
		fx, _, w, now = seed(t, true, claudeCheckerCaps)
		reaped(fx, now)
		if !workerExists(fx, w) {
			t.Fatal("checker-capable worker bound to a Claude provider checker was reaped")
		}
	})
	t.Run("a base ephemeral worker of a vendor Claude checker is kept", func(t *testing.T) {
		fx, _, w, now := seed(t, false, claudeCheckerBaseCaps)
		reaped(fx, now)
		if !workerExists(fx, w) {
			t.Fatal("base worker bound to a vendor Claude checker was reaped")
		}
	})
	t.Run("lock and delete statements each apply the clause", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			caps []string
			want bool
		}{{"base", claudeCheckerBaseCaps, true}, {"checker-capable", claudeCheckerCaps, false}} {
			t.Run(tc.name, func(t *testing.T) {
				fx, _, w, now := seed(t, true, tc.caps)
				tx, err := fx.pool.Begin(fx.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(fx.ctx) }()
				q := store.New(tx)
				cutoff := pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true}
				ids, err := q.LockReapableEphemeralWorkers(fx.ctx, store.LockReapableEphemeralWorkersParams{DeadlineCutoff: cutoff})
				if err != nil {
					t.Fatal(err)
				}
				locked := false
				for _, id := range ids {
					locked = locked || id == w
				}
				if locked != tc.want {
					t.Fatalf("lock statement selected the worker = %v, want %v", locked, tc.want)
				}
				n, err := q.DeleteLockedEphemeralWorkers(fx.ctx, store.DeleteLockedEphemeralWorkersParams{Ids: []uuid.UUID{w}, DeadlineCutoff: cutoff})
				wantN := int64(0)
				if tc.want {
					wantN = 1
				}
				if err != nil || n != wantN {
					t.Fatalf("delete statement removed %d (err=%v), want %d", n, err, wantN)
				}
			})
		}
	})
	t.Run("busy and custody guards still protect a base worker of a bound Claude checker", func(t *testing.T) {
		for _, protect := range []string{"busy", "custody"} {
			t.Run(protect, func(t *testing.T) {
				fx, run, w, now := seed(t, true, claudeCheckerBaseCaps)
				switch protect {
				case "busy":
					mustExec(fx.ctx, t, fx.pool, "UPDATE runs SET worker_id=$2, status='running' WHERE id=$1", run, w)
				case "custody":
					mustExec(fx.ctx, t, fx.pool, `INSERT INTO recovery_custody_holds
 (id,user_id,repo_id,run_id,generation,state,original_worker_id,original_worker_identity,live_worker_id,live_run_id)
 SELECT $1,user_id,repo_id,id,1,'open',$2,'ident',$2,id FROM runs WHERE id=$3`, uuid.New(), w, run)
					// The hold's live_worker_id FK is ON DELETE RESTRICT: drop it before the fixture
					// cleanup (registered earlier, so it runs later) or the worker, run and user leak.
					t.Cleanup(func() {
						mustExec(fx.ctx, t, fx.pool, "DELETE FROM recovery_custody_holds WHERE run_id=$1", run)
					})
				}
				reaped(fx, now)
				if !workerExists(fx, w) {
					t.Fatalf("%s-protected worker was reaped", protect)
				}
			})
		}
	})
}
