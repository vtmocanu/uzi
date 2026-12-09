package workersvc

import (
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
)

// PRD #5028 D4: the wake paths carry the same worker floor as the claim. A hibernated worker without
// codex_provider_operator_v1 is neither listed as demand for an organization-funded Codex run
// (fn_placement_admitting_workers), nor woken by a direct DemandWake (the Go recheck), and a recorded wake of
// a worker that no longer carries the capability is released as stale (ReleaseStaleWake's recheck). The
// Codex user_key run of the same fixture is the control: the same sleeper, with the same capabilities, is
// admitted.
func TestCodexOperatorWakeWorkerFloorLiveDB(t *testing.T) {
	p, f := codexProviderWakeFixture(t)
	// The rc.29 to rc.33 shape: every Codex provider capability of the wake fixture, without the operator one.
	old := f.sleepingWorker()
	setWakeCaps(f, old, codexWakeCaps())
	userRun := frozenCodexWakeRun(t, p)
	if got := wakeCandidate(t, f, userRun.ID); got != old {
		t.Fatalf("control: the old sleeper is not admitted for a Codex user_key run (candidate %s, want %s)", got, old)
	}
	// Flip the same row to the organization-funded mode: the capabilities are now the only variable.
	p.env.exec(`UPDATE runs SET model_provider_key_mode = 'operator_key' WHERE id = $1`, userRun.ID)
	run := mustRun(t, p.env, userRun.ID)

	if got := wakeCandidate(t, f, run.ID); got != uuid.Nil {
		t.Fatalf("the old sleeper was selected for an operator_key Codex run: %s", got)
	}
	before := f.wakeColumns(old)
	res, err := f.svc.DemandWake(f.env.ctx, run.ID, old)
	if err != nil || res != DemandWakeNone {
		t.Fatalf("DemandWake of the old sleeper = %v, %v; want None", res, err)
	}
	if f.wakeRows(run.ID) != 0 || f.state(old) != "hibernated" || f.wakeColumns(old) != before {
		t.Fatal("a refused DemandWake recorded a wake row or changed the sleeping worker")
	}

	// An upgraded sleeper is admitted and woken.
	upgraded := f.sleepingWorker()
	setWakeCaps(f, upgraded, append(codexWakeCaps(), capability.CodexProviderOperatorV1))
	if got := wakeCandidate(t, f, run.ID); got != upgraded {
		t.Fatalf("the upgraded sleeper was not selected: candidate %s, want %s", got, upgraded)
	}
	wantCodexWake(t, f, run.ID, upgraded)

	// The recorded wake is kept while the worker carries the capability and released once it does not.
	if released, err := f.svc.ReleaseStaleWake(f.env.ctx, run.ID); err != nil || released {
		t.Fatalf("release of a wake whose worker carries the capability = %v, %v; want kept", released, err)
	}
	setWakeCaps(f, upgraded, codexWakeCaps())
	if released, err := f.svc.ReleaseStaleWake(f.env.ctx, run.ID); err != nil || !released {
		t.Fatalf("release of a wake whose worker lost the capability = %v, %v; want released", released, err)
	}
	if f.wakeRows(run.ID) != 0 {
		t.Fatal("losing the operator capability left a stale wake row")
	}
}
