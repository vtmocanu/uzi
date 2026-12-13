package workersvc

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115 D5/R1: the lanes whose finisher already holds the claimant's worker row FOR UPDATE (an eval
// trial, an eval grade, a publication-enrolled run) take the effort fence's capability read from that row. The
// fence adds NO worker-lock statement to them, so an effort-bearing claim of each lane runs exactly the worker
// lock statements its effort-less twin runs (the whole Claim is traced, so the count includes the claim
// transaction's own GetWorkerForUpdate; the assertion is equality with the twin, never LockWorkerForShareNoWait),
// and a registration change
// that drops provider_model_effort_v1 after assembly is still refused before commit with the lane's own
// settlement. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// effortBearingDefinition gives the operator definition's revision a per-model effort on haiku (the model the
// eval fixtures claim with), in place, keeping every other entry of the seeded map.
func effortBearingDefinition(pf *pcFix, provider uuid.UUID) {
	pf.env.exec(`UPDATE model_provider_revisions SET model_map = jsonb_set(model_map, '{haiku,effort}', '"low"') WHERE provider_id = $1 AND revision = 1`, provider)
}

func addEffortCap(pf *pcFix) {
	pf.env.exec(`UPDATE workers SET protocol_capabilities = array_append(protocol_capabilities, $2) WHERE id = $1`, pf.workerID, capability.ProviderModelEffortV1)
}

func dropEffortCap(pf *pcFix) {
	pf.env.exec(`UPDATE workers SET protocol_capabilities = array_remove(protocol_capabilities, $2) WHERE id = $1`, pf.workerID, capability.ProviderModelEffortV1)
}

func traceCount(tr *queryTrace, name string) int {
	return len(tr.named("-- name: " + name + " "))
}

// workerLockStatements are the statements that lock the worker row; the sum is what "one worker-lock statement"
// counts.
var workerLockStatements = []string{"GetWorkerForUpdate", "LockWorkerForShareNoWait"}

func workerLocks(tr *queryTrace) map[string]int {
	out := map[string]int{}
	for _, n := range workerLockStatements {
		out[n] = traceCount(tr, n)
	}
	return out
}

func TestProviderEffortFenceReusesEvalTrialWorkerLockLiveDB(t *testing.T) {
	claimTwin := func(t *testing.T, effort bool) map[string]int {
		t.Helper()
		f := newOpEvalClaim(t)
		if effort {
			effortBearingDefinition(f.pcFix, f.d.op)
		}
		addEffortCap(f.pcFix)
		payload, err := f.claim(t)
		f.wantDelivered(t, payload, err)
		return workerLocks(f.trace)
	}
	plain, effort := claimTwin(t, false), claimTwin(t, true)
	t.Logf("worker lock statements: effort-less %v, effort-bearing %v", plain, effort)
	if effort["LockWorkerForShareNoWait"] != 0 {
		t.Fatalf("an effort-bearing eval trial claim ran LockWorkerForShareNoWait %d times, want 0 (the FOR UPDATE row is reused)", effort["LockWorkerForShareNoWait"])
	}
	if effort["GetWorkerForUpdate"] != plain["GetWorkerForUpdate"] || plain["GetWorkerForUpdate"] == 0 {
		t.Fatalf("GetWorkerForUpdate executions = %d (effort-bearing), %d (effort-less), want equal and non-zero: the fence adds no worker lock", effort["GetWorkerForUpdate"], plain["GetWorkerForUpdate"])
	}

	t.Run("refused at finish after the capability dropped: the trial settles failed through the eval refusal", func(t *testing.T) {
		f := newOpEvalClaim(t)
		effortBearingDefinition(f.pcFix, f.d.op)
		addEffortCap(f.pcFix)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) { dropEffortCap(f.pcFix) }}
		payload, err := f.claim(t)
		if err != nil || payload != nil {
			t.Fatalf("Claim = (delivered=%t, %v), want no delivery and no error", payload != nil, err)
		}
		f.gw.wantRequests(t, 0, f.d.plain)
		if len(f.settled) != 1 || f.settled[0].status != "failed" || f.settled[0].reason != errProviderEffortCapabilityMissing.Error() {
			t.Fatalf("settlements = %+v, want exactly one failed with reason %q", f.settled, errProviderEffortCapabilityMissing.Error())
		}
		run := mustRun(t, f.env, f.runID())
		if run.Status != "failed" || run.HoldReason.Valid || run.FailureReason.String != errProviderEffortCapabilityMissing.Error() || !run.ClaimReleasedAt.Valid {
			t.Fatalf("run status=%s hold=%v reason=%q released=%t, want failed, not parked, with the effort reason, released",
				run.Status, run.HoldReason, run.FailureReason.String, run.ClaimReleasedAt.Valid)
		}
		if got := workerLocks(f.trace); got["LockWorkerForShareNoWait"] != 0 || got["GetWorkerForUpdate"] != effort["GetWorkerForUpdate"] {
			t.Fatalf("worker lock statements = %v, want no LockWorkerForShareNoWait and the delivered claim's %d GetWorkerForUpdate", got, effort["GetWorkerForUpdate"])
		}
		f.wantNoVendorWrites(t, run)
	})
}

func TestProviderEffortFenceReusesEvalGradeWorkerLockLiveDB(t *testing.T) {
	claimTwin := func(t *testing.T, effort bool) map[string]int {
		t.Helper()
		f := newOpGradeClaimFor(t, harnessClaude)
		if effort {
			effortBearingDefinition(f.pcFix, f.d.op)
		}
		addEffortCap(f.pcFix)
		payload, err := f.claim(t)
		f.wantDelivered(t, payload, err)
		return workerLocks(f.trace)
	}
	plain, effort := claimTwin(t, false), claimTwin(t, true)
	t.Logf("worker lock statements: effort-less %v, effort-bearing %v", plain, effort)
	if effort["LockWorkerForShareNoWait"] != 0 {
		t.Fatalf("an effort-bearing eval grade claim ran LockWorkerForShareNoWait %d times, want 0 (the FOR UPDATE row is reused)", effort["LockWorkerForShareNoWait"])
	}
	if effort["GetWorkerForUpdate"] != plain["GetWorkerForUpdate"] || plain["GetWorkerForUpdate"] == 0 {
		t.Fatalf("GetWorkerForUpdate executions = %d (effort-bearing), %d (effort-less), want equal and non-zero: the fence adds no worker lock", effort["GetWorkerForUpdate"], plain["GetWorkerForUpdate"])
	}

	t.Run("refused at the delivery fence after the capability dropped: reviewer_unavailable", func(t *testing.T) {
		f := newOpGradeClaimFor(t, harnessClaude)
		effortBearingDefinition(f.pcFix, f.d.op)
		addEffortCap(f.pcFix)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) { dropEffortCap(f.pcFix) }}
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err)
		// The reviewer_unavailable settlement takes its own worker lock, so only the share lock is pinned here.
		if got := workerLocks(f.trace); got["LockWorkerForShareNoWait"] != 0 {
			t.Fatalf("worker lock statements = %v, want no LockWorkerForShareNoWait", got)
		}
	})
}

// enrollActive inserts an active publication-resume enrollment for the claimed run at its generation, the state
// a resumed publication-only run is in when the claim finisher reads it.
func enrollActive(t *testing.T, pf *pcFix, run store.Run) {
	t.Helper()
	tx, err := pf.env.pool.Begin(pf.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(pf.env.ctx) }()
	if err := store.New(tx).OptInPublicationResume(pf.env.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(pf.env.ctx, `INSERT INTO run_publication_resume (run_id, enrollment_seq, claim_generation, worker_id, intent, state)
	    VALUES ($1, 1, $2, $3, json_build_object('run_id', $1::uuid::text), 'active')`, run.ID, run.ClaimGeneration, pf.workerID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(pf.env.ctx); err != nil {
		t.Fatal(err)
	}
}

func TestProviderEffortFenceReusesEnrolledRunWorkerLockLiveDB(t *testing.T) {
	enroll := func(pf *pcFix, dropAfter bool) *claimTestHooks {
		return &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, _ *ClaimPayload, _ error) {
			enrollActive(t, pf, run)
			if dropAfter {
				pf.setCaps(plainFenceCaps...)
			}
		}}
	}
	claimTwin := func(t *testing.T, rawMap string) map[string]int {
		t.Helper()
		pf, tr := newEffortFix(t)
		pf.runWithMap(t, rawMap)
		pf.svc.claimHooks = enroll(pf, false)
		tr.reset()
		if p, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil); err != nil || p == nil || p.Secrets.Provider == nil {
			t.Fatalf("Claim = (%v, %v), want delivered", p != nil, err)
		}
		if tr.count("GetActivePublicationResume") == 0 {
			t.Fatal("the finisher never read the enrollment: the run was not treated as enrolled")
		}
		return map[string]int{"GetWorkerForUpdate": tr.count("GetWorkerForUpdate"), "LockWorkerForShareNoWait": tr.count("LockWorkerForShareNoWait")}
	}
	plain, effort := claimTwin(t, plainFenceMap), claimTwin(t, effortFenceMap)
	t.Logf("worker lock statements: effort-less %v, effort-bearing %v", plain, effort)
	if effort["LockWorkerForShareNoWait"] != 0 {
		t.Fatalf("an effort-bearing enrolled claim ran LockWorkerForShareNoWait %d times, want 0 (the FOR UPDATE row is reused)", effort["LockWorkerForShareNoWait"])
	}
	if effort["GetWorkerForUpdate"] != plain["GetWorkerForUpdate"] {
		t.Fatalf("GetWorkerForUpdate executions = %d (effort-bearing), %d (effort-less), want equal", effort["GetWorkerForUpdate"], plain["GetWorkerForUpdate"])
	}

	t.Run("refused at finish after the capability dropped: requeued, no payload", func(t *testing.T) {
		pf, tr := newEffortFix(t)
		id := pf.runWithMap(t, effortFenceMap)
		pf.svc.claimHooks = enroll(pf, true)
		tr.reset()
		p, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v), want no payload and no error", p != nil, err)
		}
		pf.wantRequeued(t, id, "enrolled effort-bearing run after the registration dropped the capability")
		if got := tr.count("LockWorkerForShareNoWait"); got != 0 {
			t.Fatalf("LockWorkerForShareNoWait executions = %d, want 0 (the enrolled run's FOR UPDATE row is reused)", got)
		}
	})
}
