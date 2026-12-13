package workersvc

import (
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115 D5: the hibernation wake paths carry the effort term like the claim does. A hibernated worker
// that does not advertise provider_model_effort_v1 is never woken for a provider run whose pinned revision
// carries a per-model effort (DemandWake's HibernationWakeProvenanceAdmits recheck, the only Go-side gate:
// workerSupportsProvider does not look at the revision), and a recorded wake whose worker lost the capability
// is released as stale (ListStaleHibernationWakes selects it, ReleaseStaleWake deletes it under the locks).
// The effort-less run of the same fixture, on the same worker without the capability, is the control.
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

func effortWakeFixture(t *testing.T) (*pcFix, *hibFx) {
	t.Helper()
	pf := newPCFix(t)
	pf.svc.SetTxBeginner(pf.env.pool)
	// The provider fixture's ordinary online worker must not be the one the wake is recorded on.
	pf.env.exec(`UPDATE workers SET status='offline' WHERE id=$1`, pf.workerID)
	f := &hibFx{t: t, env: pf.env, svc: pf.svc, set: &fakeHibSettings{on: true},
		user: pf.userID, repo: pf.repoID, actor: HibernationActor{ID: pf.userID, Label: "admin"}, deploy: uuid.NewString()}
	f.svc.SetHibernationSettings(f.set)
	f.advertise(1, 5, 0)
	return pf, f
}

func effortWakeCaps(withEffort bool) []string {
	caps := []string{capability.RepoAgentSourceV1, capability.ClaudeProviderV1}
	if withEffort {
		caps = append(caps, capability.ProviderModelEffortV1)
	}
	return caps
}

func wakeAdmits(t *testing.T, f *hibFx, run, worker uuid.UUID) bool {
	t.Helper()
	ok, err := f.env.q.HibernationWakeProvenanceAdmits(f.env.ctx, store.HibernationWakeProvenanceAdmitsParams{RunID: run, WorkerID: worker})
	if err != nil {
		t.Fatalf("HibernationWakeProvenanceAdmits: %v", err)
	}
	return ok
}

func staleWakeListed(t *testing.T, f *hibFx, run uuid.UUID) bool {
	t.Helper()
	rows, err := f.env.q.ListStaleHibernationWakes(f.env.ctx, 10000)
	if err != nil {
		t.Fatalf("ListStaleHibernationWakes: %v", err)
	}
	for _, r := range rows {
		if r.RunID == run {
			return true
		}
	}
	return false
}

func TestProviderEffortWakeAdmissionLiveDB(t *testing.T) {
	t.Run("a sleeper without the capability is not woken for an effort-bearing run", func(t *testing.T) {
		pf, f := effortWakeFixture(t)
		old := f.sleepingWorker()
		setWakeCaps(f, old, effortWakeCaps(false))
		run := pf.runWithMap(t, effortFenceMap)
		if wakeAdmits(t, f, run, old) {
			t.Fatal("HibernationWakeProvenanceAdmits admitted a worker without provider_model_effort_v1 for an effort-bearing run")
		}
		before := f.wakeColumns(old)
		if res, err := f.svc.DemandWake(f.env.ctx, run, old); err != nil || res != DemandWakeNone {
			t.Fatalf("DemandWake = %v, %v, want None", res, err)
		}
		if f.wakeRows(run) != 0 || f.state(old) != "hibernated" || f.wakeColumns(old) != before {
			t.Fatal("a refused DemandWake recorded a wake row or touched the sleeping worker")
		}
		// The same sleeper, upgraded, is admitted and woken: the capability is the only variable.
		setWakeCaps(f, old, effortWakeCaps(true))
		if !wakeAdmits(t, f, run, old) {
			t.Fatal("HibernationWakeProvenanceAdmits refused a worker advertising provider_model_effort_v1")
		}
		if res, err := f.svc.DemandWake(f.env.ctx, run, old); err != nil || res != DemandWakeWoke {
			t.Fatalf("DemandWake on the upgraded sleeper = %v, %v, want Woke", res, err)
		}
		if f.wakeRows(run) != 1 || f.wakeWorker(run) != old {
			t.Fatal("the upgraded sleeper's wake was not recorded")
		}
	})

	t.Run("control: an effort-less run is admitted and woken on a sleeper without the capability", func(t *testing.T) {
		pf, f := effortWakeFixture(t)
		old := f.sleepingWorker()
		setWakeCaps(f, old, effortWakeCaps(false))
		run := pf.runWithMap(t, plainFenceMap)
		if !wakeAdmits(t, f, run, old) {
			t.Fatal("HibernationWakeProvenanceAdmits refused an effort-less run on a worker without provider_model_effort_v1")
		}
		if res, err := f.svc.DemandWake(f.env.ctx, run, old); err != nil || res != DemandWakeWoke {
			t.Fatalf("DemandWake = %v, %v, want Woke", res, err)
		}
	})
}

func TestProviderEffortWakeCapabilityLossReleaseLiveDB(t *testing.T) {
	pf, f := effortWakeFixture(t)
	w := f.sleepingWorker()
	setWakeCaps(f, w, effortWakeCaps(true))
	effortRun := pf.runWithMap(t, effortFenceMap)
	if res, err := f.svc.DemandWake(f.env.ctx, effortRun, w); err != nil || res != DemandWakeWoke {
		t.Fatalf("DemandWake = %v, %v, want Woke", res, err)
	}
	// Settle the wake awake, so only capability loss (not the hibernated/preparing arm) can make the row stale.
	f.env.exec(`UPDATE workers SET hibernation_state = 'none' WHERE id = $1`, w)
	// Control: an effort-less run with its own wake row on a second worker that never had the capability.
	other := f.sleepingWorker()
	setWakeCaps(f, other, effortWakeCaps(false))
	plainRun := pf.runWithMap(t, plainFenceMap)
	if res, err := f.svc.DemandWake(f.env.ctx, plainRun, other); err != nil || res != DemandWakeWoke {
		t.Fatalf("control DemandWake = %v, %v, want Woke", res, err)
	}
	f.env.exec(`UPDATE workers SET hibernation_state = 'none' WHERE id = $1`, other)

	if staleWakeListed(t, f, effortRun) || staleWakeListed(t, f, plainRun) {
		t.Fatal("a wake whose worker advertises the capability, or an effort-less run's wake, was listed as stale before any change")
	}
	if released, err := f.svc.ReleaseStaleWake(f.env.ctx, effortRun); err != nil || released {
		t.Fatalf("ReleaseStaleWake on an admitted wake = %v, %v, want kept", released, err)
	}

	// A re-registration drops the capability.
	setWakeCaps(f, w, effortWakeCaps(false))
	if !staleWakeListed(t, f, effortRun) {
		t.Fatal("ListStaleHibernationWakes omitted the wake whose worker lost provider_model_effort_v1")
	}
	if staleWakeListed(t, f, plainRun) {
		t.Fatal("ListStaleHibernationWakes selected the effort-less control wake")
	}
	if wakeAdmits(t, f, effortRun, w) {
		t.Fatal("HibernationWakeProvenanceAdmits still admits the worker that lost the capability")
	}
	if released, err := f.svc.ReleaseStaleWake(f.env.ctx, effortRun); err != nil || !released {
		t.Fatalf("ReleaseStaleWake after the capability loss = %v, %v, want released", released, err)
	}
	if f.wakeRows(effortRun) != 0 {
		t.Fatal("the capability loss left a stale wake row")
	}
	if released, err := f.svc.ReleaseStaleWake(f.env.ctx, plainRun); err != nil || released || f.wakeRows(plainRun) != 1 {
		t.Fatalf("ReleaseStaleWake on the effort-less control = %v, %v (rows %d), want kept", released, err, f.wakeRows(plainRun))
	}
}
