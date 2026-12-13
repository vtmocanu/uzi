package workersvc

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115 D5/R1: the lanes the claim finishers do not share with the issue-run and chat tests, each against
// a real Postgres: an eval trial and an eval grade are never selected for a worker without
// provider_model_effort_v1, a fresh-resume claim whose claimant lacks it is refused through
// refuseFreshAtAssembly (the held run is restored, nothing delivered), and a provider-bound ephemeral job whose
// run-bound worker registered without it fails no_job_capable_worker. Each has its capable-worker control.
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

func TestProviderEffortEvalLanesNeverSelectedWithoutCapabilityLiveDB(t *testing.T) {
	t.Run("eval trial", func(t *testing.T) {
		f := newOpEvalClaim(t)
		effortBearingDefinition(f.pcFix, f.d.op)
		payload, err := f.claim(t)
		if err != nil || payload != nil {
			t.Fatalf("Claim by a worker without %s = (delivered=%t, %v), want nothing", capability.ProviderModelEffortV1, payload != nil, err)
		}
		if run := mustRun(t, f.env, f.runID()); run.Status != "queued" || run.ClaimGeneration != 0 || len(f.settled) != 0 {
			t.Fatalf("trial run status=%s generation=%d settlements=%d, want queued, untouched, none", run.Status, run.ClaimGeneration, len(f.settled))
		}
		addEffortCap(f.pcFix)
		payload, err = f.claim(t)
		f.wantDelivered(t, payload, err)
	})
	t.Run("eval grade", func(t *testing.T) {
		f := newOpGradeClaimFor(t, harnessClaude)
		effortBearingDefinition(f.pcFix, f.d.op)
		payload, err := f.claim(t)
		if err != nil || payload != nil {
			t.Fatalf("Claim by a worker without %s = (delivered=%t, %v), want nothing", capability.ProviderModelEffortV1, payload != nil, err)
		}
		if run := mustRun(t, f.env, f.run); run.Status != "queued" || run.ClaimGeneration != 0 {
			t.Fatalf("grade run status=%s generation=%d, want queued and untouched", run.Status, run.ClaimGeneration)
		}
		addEffortCap(f.pcFix)
		payload, err = f.claim(t)
		f.wantDelivered(t, payload, err)
	})
}

// bindFreshRunToEffortProvider freezes a user-key provider binding on the fixture's held run: a provider whose
// revision carries rawMap, a real sealed key, and the five binding columns.
func bindFreshRunToEffortProvider(t *testing.T, f *fcFix, rawMap string) {
	t.Helper()
	p, err := f.env.q.InsertModelProvider(f.env.ctx, store.InsertModelProviderParams{OwnerUserID: f.user, Name: "fresh-" + uuid.NewString()[:8], Engine: "claude"})
	if err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	if err := f.env.q.InsertModelProviderRevision(f.env.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "anthropic_messages", BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(rawMap),
	}); err != nil {
		t.Fatalf("insert revision: %v", err)
	}
	sealed, err := f.env.box.Seal([]byte("gw-key-" + uuid.NewString()))
	if err != nil {
		t.Fatal(err)
	}
	k, err := f.env.q.InsertProviderKeySecret(f.env.ctx, store.InsertProviderKeySecretParams{
		UserID: f.user, Label: p.ID.String(), Ciphertext: sealed, SealedWith: "master", ProviderID: pgtype.UUID{Bytes: p.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("insert key: %v", err)
	}
	f.env.exec(`UPDATE runs SET harness = 'claude', model_provider_id = $2, model_provider_revision = 1,
	    model_provider_key_mode = 'user_key', model_provider_key_secret_id = $3,
	    model_provider_key_rev = (SELECT enablement_rev FROM user_secrets WHERE id = $3) WHERE id = $1`, f.run, p.ID, k.ID)
	f.svc.SetVault(f.env.vlt)
	f.svc.p.ProviderAllowedBaseURLs = []string{pvBase}
}

// A fresh-resume claim of an effort-bearing provider run: a destination without provider_model_effort_v1 is
// never offered the transfer (the candidate read is placement-gated), and a destination whose registration
// dropped the capability after assembly is refused by the finisher's effort fence through
// refuseFreshAtAssembly: the transfer is refused as assembly_requeue, the held run is restored to its prior
// hold, nothing is delivered. The control, the same run claimed by a destination advertising the capability,
// takes the transfer.
func TestProviderEffortFreshClaimLiveDB(t *testing.T) {
	providerCaps := []string{capability.FreshResumeV1, capability.RecoveryInventoryV1, capability.ClaudeProviderV1}
	withEffort := append(append([]string(nil), providerCaps...), capability.ProviderModelEffortV1)

	t.Run("destination without the capability is never offered the transfer", func(t *testing.T) {
		f := newFCFix(t, true)
		bindFreshRunToEffortProvider(t, f, effortFenceMap)
		f.env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, f.w2, providerCaps)
		frid := f.pending()
		before := f.fcTuple()
		if p, err := f.claimAs(f.w2); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v), want an idle poll", p != nil, err)
		}
		if got := f.state(frid); got != "pending" {
			t.Fatalf("transfer = %q, want still pending (never claimed by a worker without %s)", got, capability.ProviderModelEffortV1)
		}
		if after := f.fcTuple(); after != before {
			t.Fatalf("the held run moved:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("capability dropped after assembly: refused through refuseFreshAtAssembly, held run restored", func(t *testing.T) {
		f := newFCFix(t, true)
		bindFreshRunToEffortProvider(t, f, effortFenceMap)
		f.env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, f.w2, withEffort)
		frid := f.pending()
		before := f.fcTuple()
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || p.Secrets.Provider == nil {
				t.Errorf("assembly = (payload %v, %v), want an effort-bearing binding", p != nil, err)
			}
			f.env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, f.w2, providerCaps)
		}}
		if p, err := f.claimAs(f.w2); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v), want an idle poll", p != nil, err)
		}
		row := f.transfer(frid)
		if row.State != "refused" || row.RefusalReason.String != freshRefusalAssemblyRequeue {
			t.Fatalf("transfer = %q/%q, want refused %s", row.State, row.RefusalReason.String, freshRefusalAssemblyRequeue)
		}
		var gen int64
		if err := f.env.pool.QueryRow(f.env.ctx, `SELECT claim_generation FROM runs WHERE id = $1`, f.run).Scan(&gen); err != nil || gen != 3 {
			t.Fatalf("claim_generation = %d (%v), want 3: the claim ran and was refused, not skipped", gen, err)
		}
		if after := f.fcTuple(); after != before {
			t.Fatalf("the run did not return to its prior hold:\nbefore %s\nafter  %s", before, after)
		}
		if f.openHoldsOf(f.w2) != 0 || f.openHoldsOf(f.w1) != 1 {
			t.Fatalf("holds: W2 %d, W1 %d, want none of W2's and W1's kept", f.openHoldsOf(f.w2), f.openHoldsOf(f.w1))
		}
		f.wantOnlyRecoveryWaitPublished()
	})

	t.Run("control: a destination advertising the capability takes the transfer", func(t *testing.T) {
		f := newFCFix(t, true)
		bindFreshRunToEffortProvider(t, f, effortFenceMap)
		f.env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, f.w2, withEffort)
		frid := f.pending()
		p := f.mustClaimAs(f.w2)
		if p == nil || p.RunID != f.run.String() || p.FreshResume == nil || p.Secrets.Provider == nil || p.Secrets.Provider.ModelMap["opus"].Effort != "high" {
			t.Fatalf("Claim by a capable destination = %+v, want the transfer delivered with the effort-bearing binding", p)
		}
		if got := f.state(frid); got == "refused" || got == "pending" {
			t.Fatalf("transfer state = %q, want taken", got)
		}
	})
}

// An ephemeral worker is bound to one provider job and has no other job to serve: one that registered without
// provider_model_effort_v1 for an effort-bearing job fails the job no_job_capable_worker (the sweep's
// LockUnservableEphemeralJobWorkers) and is deleted; one that registered with it, and the same worker for an
// effort-less job, are left alone.
func TestProviderEffortEphemeralJobUnservableLiveDB(t *testing.T) {
	const deadline = 10 * time.Minute
	for _, tc := range []struct {
		name   string
		rawMap string
		caps   []string
		fail   bool
	}{
		{"effort-bearing job, worker without provider_model_effort_v1", effortFenceMap, pjobFullWorkerCaps, true},
		{"control: effort-bearing job, worker advertising it", effortFenceMap, append(append([]string(nil), pjobFullWorkerCaps...), capability.ProviderModelEffortV1), false},
		{"control: effort-less job, worker without it", plainFenceMap, pjobFullWorkerCaps, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPJobFixMap(t, tc.rawMap)
			r := p.mustCreate()
			w := p.je.seedEphemeralWorker(t, p.userID, r.ID)
			p.je.registerEphemeral(t, w, tc.caps...)
			n, err := p.svc.FailJobsWithUnservableEphemeral(p.env.ctx, deadline)
			if err != nil {
				t.Fatal(err)
			}
			got := mustRun(t, p.env, r.ID)
			if tc.fail {
				if n != 1 || got.Status != "failed" || got.FailOrigin.String != "no_job_capable_worker" {
					t.Fatalf("pass=%d job=%s/%q, want failed/no_job_capable_worker", n, got.Status, got.FailOrigin.String)
				}
				if p.je.workerExists(t, w.ID) {
					t.Fatal("the unservable ephemeral worker row must be deleted")
				}
				return
			}
			if n != 0 || got.Status != "queued" || !p.je.workerExists(t, w.ID) {
				t.Fatalf("pass=%d job=%s: a capable ephemeral worker, or an effort-less job, must be left alone", n, got.Status)
			}
		})
	}
}
