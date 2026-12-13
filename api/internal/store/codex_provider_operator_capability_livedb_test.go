package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #5028 D4: a Codex run bound to an organization-funded provider (model_provider_key_mode =
// 'operator_key') is claimable, countable and placeable only on a worker advertising
// codex_provider_operator_v1 on top of the Codex provider set, on every lane (issue run, judge, plan
// checker). Workers of v0.87.0-rc.29 to rc.33 advertise the whole Codex provider set including the judge
// and checker capabilities but predate the provider-key screening (issue #4947), so they must never hold an
// organization key. Every test seeds the binding columns directly (the runs mode CHECK admits operator_key
// on a Codex run since M1); one worker carries the old set and one also carries the operator capability, so
// that capability is the ONLY variable. The controls pin the clause's scope: a Codex user_key run of the same
// kind and a Claude operator_key run stay eligible on a worker without the capability, and the capability
// alone admits neither. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres
// (e2e/run-store-it.sh).

const codexProviderOperatorCap = "codex_provider_operator_v1"

var (
	// cpoOldCaps is the capability set of a v0.87.0-rc.29 to rc.33 Codex worker: the Codex provider set with
	// the judge and checker capabilities (and the plan-checker protocol), without the operator capability.
	cpoOldCaps = []string{"cross_check_v1", "codex_harness_v1", "codex_runtime_v2", "codex_runtime_v3", "codex_runtime_v4", "codex_provider_v1", "codex_provider_judge_v1", "codex_provider_checker_v1"}
	// cpoNewCaps is cpoOldCaps plus the operator capability.
	cpoNewCaps = []string{"cross_check_v1", "codex_harness_v1", "codex_runtime_v2", "codex_runtime_v3", "codex_runtime_v4", "codex_provider_v1", "codex_provider_judge_v1", "codex_provider_checker_v1", codexProviderOperatorCap}
	// cpoOperatorOnlyCaps carries the operator capability and the Codex harness and runtime but neither
	// provider capability (codex_provider_v1, claude_provider_v1): the capability is a refinement, not a
	// substitute.
	cpoOperatorOnlyCaps = []string{"codex_harness_v1", "codex_runtime_v2", "codex_runtime_v3", "codex_runtime_v4", codexProviderOperatorCap}
)

// cpoKind is one run kind the operator term must gate. seed returns a queued Codex run of that kind bound to
// a PERSONAL provider key (the user_key shape the existing helpers stamp); asOperator flips the same row to
// the organization-funded mode, so the mode is the only difference between control and subject.
type cpoKind struct {
	name string
	// kind is the run kind the health count is asked about.
	kind  string
	seed  func(fx *fleetFixture, age time.Duration) uuid.UUID
	claim func(fx *fleetFixture, worker uuid.UUID, caps []string) (store.Run, error)
	// protocol wraps a worker protocol set with what the kind's claim lane needs beyond the Codex set.
	protocol func(caps []string) []string
	lane     string
}

func cpoKinds() []cpoKind {
	same := func(caps []string) []string { return caps }
	return []cpoKind{
		{name: "issue", kind: "issue", seed: func(fx *fleetFixture, _ time.Duration) uuid.UUID { return boundCodexIssue(fx) },
			claim: providerJudgeClaim, protocol: same},
		{name: "judge", kind: "judge", seed: func(fx *fleetFixture, age time.Duration) uuid.UUID { return boundCodexJudge(fx, age) },
			claim: providerJudgeClaim, protocol: same},
		{name: "cross_check", kind: "cross_check", seed: func(fx *fleetFixture, _ time.Duration) uuid.UUID { return boundCodexChecker(fx, true) },
			claim: checkerClaim, protocol: func(caps []string) []string { return append([]string{"cross_check_lane_v1"}, caps...) }, lane: "cross_check"},
	}
}

// asOperator flips a bound run to the organization-funded mode.
func asOperator(fx *fleetFixture, run uuid.UUID) uuid.UUID {
	fx.t.Helper()
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET model_provider_key_mode = 'operator_key' WHERE id = $1`, run)
	return run
}

// boundClaudeOperatorIssue seeds a queued Claude issue run bound to an organization-funded provider.
func boundClaudeOperatorIssue(fx *fleetFixture) uuid.UUID {
	fx.t.Helper()
	id := fx.queuedRun()
	bindRunToProvider(fx, id, "claude-operator-"+uuid.NewString())
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET model_provider_key_mode = 'operator_key', status_since = now() - interval '1 hour' WHERE id = $1`, id)
	return id
}

// satisfyingProviderMode is CountOnlineWorkersSatisfyingProvider with the run's frozen key mode.
func satisfyingProviderMode(fx *fleetFixture, engine, kind, mode string) int64 {
	fx.t.Helper()
	p := store.CountOnlineWorkersSatisfyingProviderParams{UserID: fx.userID, Engine: engine, Kind: kind}
	if mode != "" {
		p.ModelProviderKeyMode = pgtype.Text{String: mode, Valid: true}
	}
	n, err := fx.q.CountOnlineWorkersSatisfyingProvider(fx.ctx, p)
	if err != nil {
		fx.t.Fatalf("CountOnlineWorkersSatisfyingProvider: %v", err)
	}
	return n
}

// wantQueuedUntouched asserts a refused claim left the run queued, unowned and unparked.
func wantQueuedUntouched(fx *fleetFixture, run uuid.UUID, why string) {
	fx.t.Helper()
	var status string
	var generation int64
	var held bool
	if err := fx.pool.QueryRow(fx.ctx, `SELECT status, claim_generation, hold_reason IS NOT NULL FROM runs WHERE id = $1`, run).Scan(&status, &generation, &held); err != nil {
		fx.t.Fatal(err)
	}
	if status != "queued" || generation != 0 || held {
		fx.t.Fatalf("%s: run %s status=%s claim_generation=%d held=%v, want queued, generation 0, not held", why, run, status, generation, held)
	}
}

// ClaimRun (runtime.sql, the claimant's provider clause).
func TestCodexProviderOperatorCapabilityClaimRunLiveDB(t *testing.T) {
	for _, k := range cpoKinds() {
		t.Run(k.name+": an old worker cannot claim an operator_key Codex run; an upgraded worker can", func(t *testing.T) {
			fx := newFleetFixture(t)
			run := asOperator(fx, k.seed(fx, time.Minute))
			old := fx.jobWorker("old", capOf(4), false, cpoOldCaps...)
			got, err := k.claim(fx, old, cpoOldCaps)
			wantNoClaim(t, got, err, "old worker, operator_key Codex "+k.name)
			wantQueuedUntouched(fx, run, "after the refused claim")
			upgraded := fx.jobWorker("upgraded", capOf(4), false, cpoNewCaps...)
			got, err = k.claim(fx, upgraded, cpoNewCaps)
			wantClaim(t, got, err, run, "upgraded worker, operator_key Codex "+k.name)
		})
		t.Run(k.name+": a Codex user_key run stays claimable by an old worker", func(t *testing.T) {
			fx := newFleetFixture(t)
			run := k.seed(fx, time.Minute)
			old := fx.jobWorker("old", capOf(4), false, cpoOldCaps...)
			got, err := k.claim(fx, old, cpoOldCaps)
			wantClaim(t, got, err, run, "old worker, user_key Codex "+k.name)
		})
	}
	t.Run("a Claude operator_key run stays claimable by a worker without the Codex capability", func(t *testing.T) {
		fx := newFleetFixture(t)
		run := boundClaudeOperatorIssue(fx)
		claudeOnly := []string{claudeProviderCap}
		w := fx.jobWorker("claude-only", capOf(4), false, claudeOnly...)
		got, err := providerJudgeClaim(fx, w, claudeOnly)
		wantClaim(t, got, err, run, "Claude-only worker, Claude operator_key issue run")
	})
	t.Run("the operator capability alone admits neither a Codex user_key run nor a Claude operator_key run", func(t *testing.T) {
		fx := newFleetFixture(t)
		codex, claude := boundCodexIssue(fx), boundClaudeOperatorIssue(fx)
		w := fx.jobWorker("operator-only", capOf(4), false, cpoOperatorOnlyCaps...)
		got, err := providerJudgeClaim(fx, w, cpoOperatorOnlyCaps)
		wantNoClaim(t, got, err, "worker with the operator capability but neither provider capability")
		// Control: a fully capable worker claims both, so the fixture rows are otherwise claimable.
		full := append(append([]string{}, cpoNewCaps...), claudeProviderCap)
		fw := fx.jobWorker("full", capOf(4), false, full...)
		seen := map[uuid.UUID]bool{}
		for range 2 {
			got, err = providerJudgeClaim(fx, fw, full)
			if err != nil {
				t.Fatalf("full worker claim: %v", err)
			}
			seen[got.ID] = true
		}
		if !seen[codex] || !seen[claude] {
			t.Fatalf("full worker claimed %v, want both %s and %s", seen, codex, claude)
		}
	})
}

// The fleet-spread peer mirror: a busy claimant defers a fresh run to a strictly less loaded eligible peer,
// so a peer that could never claim an operator_key Codex run must not be a deferral target.
func TestCodexProviderOperatorCapabilityPeerLiveDB(t *testing.T) {
	for _, k := range cpoKinds() {
		busyClaimant := func(fx *fleetFixture) uuid.UUID {
			w := fx.jobWorker("claimant", capOf(2), false, cpoNewCaps...)
			fx.holdActive(w, 1)
			return w
		}
		t.Run(k.name+": an old peer is not a deferral target for an operator_key run", func(t *testing.T) {
			fx := newFleetFixture(t)
			claimant := busyClaimant(fx)
			fx.jobWorker("peer-old", capOf(2), false, cpoOldCaps...)
			run := asOperator(fx, k.seed(fx, 0))
			got, err := k.claim(fx, claimant, cpoNewCaps)
			wantClaim(t, got, err, run, "claimant with only an old peer")
		})
		t.Run(k.name+": an upgraded peer is a deferral target for an operator_key run", func(t *testing.T) {
			fx := newFleetFixture(t)
			claimant := busyClaimant(fx)
			fx.jobWorker("peer-upgraded", capOf(2), false, cpoNewCaps...)
			asOperator(fx, k.seed(fx, 0))
			got, err := k.claim(fx, claimant, cpoNewCaps)
			wantNoClaim(t, got, err, "claimant with an upgraded less-loaded peer defers")
		})
		t.Run(k.name+": an old peer is still a deferral target for a user_key run", func(t *testing.T) {
			fx := newFleetFixture(t)
			claimant := busyClaimant(fx)
			fx.jobWorker("peer-old", capOf(2), false, cpoOldCaps...)
			k.seed(fx, 0)
			got, err := k.claim(fx, claimant, cpoNewCaps)
			wantNoClaim(t, got, err, "claimant with an old less-loaded peer defers a user_key run")
		})
	}
}

func TestCodexProviderOperatorCapabilityCountsLiveDB(t *testing.T) {
	for _, k := range cpoKinds() {
		t.Run("CountOnlineWorkersClaimableForRun/"+k.name, func(t *testing.T) {
			fx := newFleetFixture(t)
			operator, control := asOperator(fx, k.seed(fx, time.Minute)), k.seed(fx, time.Minute)
			fx.jobWorker("old", capOf(2), false, cpoOldCaps...)
			if r := claimableRow(fx, operator); r.StrictEligible != 0 || r.Claimable != 0 {
				t.Fatalf("old fleet, operator_key Codex %s: strict=%d claimable=%d, want 0 and 0", k.name, r.StrictEligible, r.Claimable)
			}
			if r := claimableRow(fx, control); r.Claimable != 1 {
				t.Fatalf("old fleet, user_key Codex %s: claimable=%d, want 1", k.name, r.Claimable)
			}
			fx.jobWorker("upgraded", capOf(2), false, cpoNewCaps...)
			if r := claimableRow(fx, operator); r.Claimable != 1 {
				t.Fatalf("with an upgraded worker: claimable=%d, want 1", r.Claimable)
			}
		})
	}
	// CountOnlineWorkersSatisfyingProvider takes the frozen mode as its own parameter (the health reason).
	t.Run("CountOnlineWorkersSatisfyingProvider", func(t *testing.T) {
		fx := newFleetFixture(t)
		fx.jobWorker("old", capOf(2), false, cpoOldCaps...)
		for _, k := range cpoKinds() {
			if got := satisfyingProviderMode(fx, "codex", k.kind, "operator_key"); got != 0 {
				t.Fatalf("codex %s, operator_key, old worker = %d, want 0", k.kind, got)
			}
			for _, mode := range []string{"user_key", ""} {
				if got := satisfyingProviderMode(fx, "codex", k.kind, mode); got != 1 {
					t.Fatalf("codex %s, mode %q, old worker = %d, want 1", k.kind, mode, got)
				}
			}
		}
		fx.jobWorker("upgraded", capOf(2), false, cpoNewCaps...)
		for _, k := range cpoKinds() {
			if got := satisfyingProviderMode(fx, "codex", k.kind, "operator_key"); got != 1 {
				t.Fatalf("codex %s, operator_key, with an upgraded worker = %d, want 1", k.kind, got)
			}
		}
		// The term is Codex-only: a Claude run's count ignores the mode.
		fx.jobWorker("claude", capOf(2), false, claudeProviderCap)
		if got := satisfyingProviderMode(fx, "claude", "issue", "operator_key"); got != 1 {
			t.Fatalf("claude issue, operator_key, one Claude worker = %d, want 1", got)
		}
		// The operator capability alone satisfies no engine.
		fx2 := newFleetFixture(t)
		fx2.jobWorker("operator-only", capOf(2), false, cpoOperatorOnlyCaps...)
		for _, engine := range []string{"codex", "claude"} {
			if got := satisfyingProviderMode(fx2, engine, "issue", "operator_key"); got != 0 {
				t.Fatalf("%s issue, operator_key, operator-only worker = %d, want 0", engine, got)
			}
		}
	})
}

// Placement: the capability-gap trigger (fn_placement_admitting_workers, its 00607 definition) and the
// saturation trigger (ListSaturationQueuedRunsForEphemeral's two copies).
func TestCodexProviderOperatorCapabilityPlacementLiveDB(t *testing.T) {
	setup := func(t *testing.T) *fleetFixture {
		fx := newFleetFixture(t)
		optInEphemeral(fx)
		return fx
	}
	iv := leaseInterval(leaseTwoHours)
	for _, k := range cpoKinds() {
		t.Run(k.name+"/gap trigger", func(t *testing.T) {
			fx := setup(t)
			operator := asOperator(fx, k.seed(fx, time.Hour))
			control := k.seed(fx, time.Hour)
			fx.jobWorker("old", capOf(1), false, cpoOldCaps...)
			got := listedUnplaceable(fx, 1000, iv)
			if !got[operator] {
				t.Fatalf("operator_key Codex %s %s not listed although only an old worker is online", k.name, operator)
			}
			if got[control] {
				t.Fatalf("user_key Codex %s %s listed although an old worker can claim it", k.name, control)
			}
			fx.jobWorker("upgraded", capOf(1), false, cpoNewCaps...)
			if listedUnplaceable(fx, 1000, iv)[operator] {
				t.Fatalf("operator_key Codex %s %s listed although an upgraded worker is online", k.name, operator)
			}
		})
		t.Run(k.name+"/saturation trigger: a free old worker does not hide the full upgraded one", func(t *testing.T) {
			fx := setup(t)
			operator := asOperator(fx, k.seed(fx, time.Hour))
			fx.holdActive(fx.jobWorker("upgraded-full", capOf(1), false, cpoNewCaps...), 1)
			fx.jobWorker("old-free", capOf(1), false, cpoOldCaps...)
			if !listedSaturation(fx, 1000, iv)[operator] {
				t.Fatalf("operator_key Codex %s %s not listed as saturation although the only capable worker is full", k.name, operator)
			}
		})
		t.Run(k.name+"/saturation trigger: a free upgraded worker is not saturation", func(t *testing.T) {
			fx := setup(t)
			operator := asOperator(fx, k.seed(fx, time.Hour))
			fx.holdActive(fx.jobWorker("upgraded-full", capOf(1), false, cpoNewCaps...), 1)
			fx.jobWorker("upgraded-free", capOf(1), false, cpoNewCaps...)
			if listedSaturation(fx, 1000, iv)[operator] {
				t.Fatalf("operator_key Codex %s %s listed as saturation although an upgraded worker has a free slot", k.name, operator)
			}
		})
		// The first copy (the "a capable worker exists" half): with only old workers online, free or full, the
		// run is the gap trigger's, never saturation, since no old worker counts as a capable-but-full one.
		t.Run(k.name+"/saturation trigger: old workers alone are never saturation", func(t *testing.T) {
			fx := setup(t)
			operator := asOperator(fx, k.seed(fx, time.Hour))
			fx.jobWorker("old-free", capOf(1), false, cpoOldCaps...)
			if listedSaturation(fx, 1000, iv)[operator] {
				t.Fatalf("operator_key Codex %s %s listed as saturation although only a free old worker is online", k.name, operator)
			}
			fx.holdActive(fx.jobWorker("old-full", capOf(1), false, cpoOldCaps...), 1)
			if listedSaturation(fx, 1000, iv)[operator] {
				t.Fatalf("operator_key Codex %s %s listed as saturation although only old workers are online", k.name, operator)
			}
		})
	}
	t.Run("a Claude operator_key run is placeable on a worker without the Codex capability", func(t *testing.T) {
		fx := setup(t)
		run := boundClaudeOperatorIssue(fx)
		fx.jobWorker("claude-only", capOf(1), false, claudeProviderCap)
		if listedUnplaceable(fx, 1000, iv)[run] {
			t.Fatalf("Claude operator_key run %s listed although a Claude provider worker is online", run)
		}
	})
	t.Run("the operator capability alone places neither a Codex user_key run nor a Claude operator_key run", func(t *testing.T) {
		fx := setup(t)
		codex, claude := boundCodexIssue(fx), boundClaudeOperatorIssue(fx)
		fx.jobWorker("operator-only", capOf(1), false, cpoOperatorOnlyCaps...)
		got := listedUnplaceable(fx, 1000, iv)
		if !got[codex] || !got[claude] {
			t.Fatalf("listed codex=%v claude=%v, want both listed although only an operator-capability-only worker is online", got[codex], got[claude])
		}
	})
}

// Wake: ListHibernationWakeDemand matches the claim (it calls the placement function), and
// ListStaleHibernationWakes drops a wake whose worker lacks the capability.
func TestCodexProviderOperatorCapabilityWakeLiveDB(t *testing.T) {
	one := int32(1)
	for _, k := range cpoKinds() {
		for _, tc := range []struct {
			name string
			caps []string
			want bool
		}{{"old sleeper", cpoOldCaps, false}, {"upgraded sleeper", cpoNewCaps, true}} {
			t.Run("demand/"+k.name+"/"+tc.name, func(t *testing.T) {
				fx := newFleetFixture(t)
				h := hostedWorker(fx, wakeWorkerOpts{protocol: k.protocol(tc.caps), crossSlots: &one})
				run := asOperator(fx, k.seed(fx, time.Minute))
				setHibernated(fx, h, "hibernated")
				demanded := wakeDemandFor(fx, nil)[run] == h
				if demanded != tc.want {
					t.Fatalf("demand lists the operator_key Codex %s for the sleeper = %v, want %v", k.name, demanded, tc.want)
				}
				if claimed := claimsAfterWake(fx, h, run, nil, k.lane, false); claimed != demanded {
					t.Fatalf("differential: demand=%v but the awake worker's claim=%v", demanded, claimed)
				}
			})
		}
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
	for _, k := range cpoKinds() {
		t.Run("stale/"+k.name+": an old worker's wake for an operator_key run is stale until it gains the capability", func(t *testing.T) {
			fx := newFleetFixture(t)
			w := hostedWorker(fx, wakeWorkerOpts{protocol: cpoOldCaps})
			run := asOperator(fx, k.seed(fx, time.Minute))
			mustExec(fx.ctx, t, fx.pool, `INSERT INTO hibernation_wakes(run_id,worker_id,first_woken_at) VALUES($1,$2,now())`, run, w)
			if !stale(fx, run) {
				t.Fatalf("a wake of an old worker for an operator_key Codex %s is not listed as stale", k.name)
			}
			mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, w, cpoNewCaps)
			if stale(fx, run) {
				t.Fatalf("a wake of an upgraded worker for an operator_key Codex %s is listed as stale", k.name)
			}
		})
		t.Run("stale/"+k.name+": an old worker's wake for a user_key run is kept", func(t *testing.T) {
			fx := newFleetFixture(t)
			w := hostedWorker(fx, wakeWorkerOpts{protocol: cpoOldCaps})
			run := k.seed(fx, time.Minute)
			mustExec(fx.ctx, t, fx.pool, `INSERT INTO hibernation_wakes(run_id,worker_id,first_woken_at) VALUES($1,$2,now())`, run, w)
			if stale(fx, run) {
				t.Fatalf("a wake of an old worker for a user_key Codex %s is listed as stale", k.name)
			}
		})
	}
	t.Run("stale/a Claude operator_key run's wake on a worker without the Codex capability is kept", func(t *testing.T) {
		fx := newFleetFixture(t)
		w := hostedWorker(fx, wakeWorkerOpts{protocol: []string{claudeProviderCap}})
		run := boundClaudeOperatorIssue(fx)
		mustExec(fx.ctx, t, fx.pool, `INSERT INTO hibernation_wakes(run_id,worker_id,first_woken_at) VALUES($1,$2,now())`, run, w)
		if stale(fx, run) {
			t.Fatal("a wake of a Claude-capable worker for a Claude operator_key run is listed as stale")
		}
	})
}

// Reap arm (g), through both statements: LockReapableEphemeralWorkers selects, DeleteLockedEphemeralWorkers
// re-checks the same predicate on a fresh snapshot. An ephemeral worker bound to an operator_key Codex run
// that cannot serve it is removed.
func TestCodexProviderOperatorCapabilityReapLiveDB(t *testing.T) {
	seed := func(t *testing.T, run func(*fleetFixture) uuid.UUID, caps []string) (*fleetFixture, uuid.UUID, uuid.UUID, time.Time) {
		fx := newFleetFixture(t)
		r := run(fx)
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
	for _, k := range cpoKinds() {
		operatorRun := func(fx *fleetFixture) uuid.UUID { return asOperator(fx, k.seed(fx, time.Minute)) }
		userRun := func(fx *fleetFixture) uuid.UUID { return k.seed(fx, time.Minute) }
		t.Run(k.name+": an old ephemeral worker of an operator_key run is reaped, an upgraded one is kept", func(t *testing.T) {
			fx, _, w, now := seed(t, operatorRun, cpoOldCaps)
			reaped(fx, now)
			if workerExists(fx, w) {
				t.Fatal("old worker bound to an operator_key Codex run was not reaped")
			}
			fx, _, w, now = seed(t, operatorRun, cpoNewCaps)
			reaped(fx, now)
			if !workerExists(fx, w) {
				t.Fatal("upgraded worker bound to an operator_key Codex run was reaped")
			}
		})
		t.Run(k.name+": an old ephemeral worker of a user_key run is kept", func(t *testing.T) {
			fx, _, w, now := seed(t, userRun, cpoOldCaps)
			reaped(fx, now)
			if !workerExists(fx, w) {
				t.Fatal("old worker bound to a user_key Codex run was reaped")
			}
		})
	}
	t.Run("a Claude operator_key run's ephemeral worker without the Codex capability is kept", func(t *testing.T) {
		fx, _, w, now := seed(t, boundClaudeOperatorIssue, []string{claudeProviderCap})
		reaped(fx, now)
		if !workerExists(fx, w) {
			t.Fatal("Claude-capable worker bound to a Claude operator_key run was reaped")
		}
	})
	t.Run("the operator capability alone does not keep an ephemeral worker bound to a Codex user_key run", func(t *testing.T) {
		fx, _, w, now := seed(t, boundCodexIssue, cpoOperatorOnlyCaps)
		reaped(fx, now)
		if workerExists(fx, w) {
			t.Fatal("worker with only the operator capability, bound to a Codex user_key run, was not reaped")
		}
	})
	t.Run("lock and delete statements each apply the term", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			caps []string
			want bool
		}{{"old", cpoOldCaps, true}, {"upgraded", cpoNewCaps, false}} {
			t.Run(tc.name, func(t *testing.T) {
				fx, _, w, now := seed(t, func(fx *fleetFixture) uuid.UUID { return asOperator(fx, boundCodexIssue(fx)) }, tc.caps)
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
}
