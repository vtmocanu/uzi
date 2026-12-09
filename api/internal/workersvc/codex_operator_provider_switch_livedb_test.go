package workersvc

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// codex_operator_provider_switch_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the #4202 native
// Codex credential switch never reaches a Codex run bound to an organization-funded definition. The Codex twin,
// for the organization mode, of TestCodexProviderSwitchRequestPreflightApplyNoWriteLiveDB
// (codex_provider_switch_livedb_test.go) and, for the Claude shape, of TestProviderBoundRunNeverAppliesAnInPlaceSwitchLiveDB:
// the run's credential is its frozen organization key, so the owner's request, a request with a stripped
// observation, and a forged pending request are each refused ErrCredentialOverrideProviderSource (or the
// provider_bound apply outcome), write nothing, deliver no vendor material, and never read a native credential or
// the sealed organization key. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. Every test name ends LiveDB.

// TestCodexOperatorNativeSwitchIsRefusedLiveDB runs for a named grant and for all-users alone, and over the three
// states of the owner's authority (granted, grant revoked, source cleared): the refusal keys on the run's frozen
// binding, so none of them changes it.
func TestCodexOperatorNativeSwitchIsRefusedLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			run := f.codexTask(t)
			f.wantCodexOperatorBound(t, run)
			target := f.env.seedStaticAPIKey(t, f.userID, "switch-native-target-"+uuid.NewString(), "switch-native-key")
			const gen = int64(7)
			fx := applyFx{env: f.env, svc: f.svc, o: reevalOwner{userID: f.userID, workerID: f.workerID}, gen: gen}
			f.env.exec(`UPDATE workers SET last_heartbeat_at=now(), snapshot_register_nonce=$2, credential_switch_apply_nonce=$2,
				protocol_capabilities=ARRAY['codex_credential_switch_v1','codex_switch_stopped_v1'] WHERE id=$1`, f.workerID, applyFixtureNonce)
			// Custody enrollment of a lawfully created organization run; no vendor tuple or baseline is fabricated.
			f.env.exec(`UPDATE runs SET status='running', worker_id=$2, claim_generation=$3 WHERE id=$1`, run.ID, f.workerID, gen)
			reads := traceCodexSwitch(t, fx)
			opKeyReads := func() int {
				reads.mu.Lock()
				defer reads.mu.Unlock()
				return reads.names["GetOperatorProviderKeyForClaim"]
			}

			states := []struct {
				name  string
				apply func()
			}{
				{"granted", func() {}},
				{"grant revoked", func() { f.d.unadmit(admission) }},
				{"source cleared", func() {
					if err := setCodexSourceAs(t, f.env, f.svc, f.userID, nil); err != nil {
						t.Fatal(err)
					}
				}},
			}
			for _, state := range states {
				state.apply()
				reads.reset()
				fx.noWrite(t, run.ID, func() {
					if _, err := fx.svc.SetRunCredential(fx.env.ctx, f.userID, run.ID, BindModePinned, &target); !errors.Is(err, ErrCredentialOverrideProviderSource) {
						t.Fatalf("%s: SetRunCredential on an organization-funded Codex run = %v, want ErrCredentialOverrideProviderSource", state.name, err)
					}
					// The pre-transaction observation of the verb's own gate, then an observation with the binding
					// stripped (a stale snapshot): the locked backstop refuses it too.
					observed := mustRun(t, fx.env, run.ID)
					if _, err := fx.svc.requestCodexCredentialSwitch(fx.env.ctx, observed, BindModePinned, &target); !errors.Is(err, ErrCredentialOverrideProviderSource) {
						t.Fatalf("%s: switch request with the full observation = %v, want ErrCredentialOverrideProviderSource", state.name, err)
					}
					observed.ModelProviderID = pgtype.UUID{}
					if _, err := fx.svc.requestCodexCredentialSwitch(fx.env.ctx, observed, BindModePinned, &target); !errors.Is(err, ErrCredentialOverrideProviderSource) {
						t.Fatalf("%s: switch request with a stripped observation = %v, want ErrCredentialOverrideProviderSource", state.name, err)
					}
				})
				if got := reads.vendor(); len(got) != 0 {
					t.Fatalf("%s: the refused request queried vendor credentials: %v", state.name, got)
				}
				if n := opKeyReads(); n != 0 {
					t.Fatalf("%s: the refused request read the sealed organization key %d times", state.name, n)
				}
			}

			// A forged pending request does not supply vendor authority: the preflight and the apply are
			// provider_bound, write nothing and deliver no native material.
			op := fx.restamp(t, run.ID)
			req := fx.req(op)
			reads.reset()
			fx.noWrite(t, run.ID, func() {
				pre, err := fx.svc.PreflightCodexCredentialSwitch(fx.env.ctx, fx.worker(t), run.ID,
					CodexSwitchPreflightRequest{CredentialSwitchApplyRequest: req, TargetSecretID: target})
				if err != nil || pre.Outcome != ApplyOutcomeNotApplied || pre.Reason != applyReasonProviderBound {
					t.Fatalf("preflight over an organization-funded run: %v %v, want not_applied/provider_bound", pre, err)
				}
				got := fx.apply(t, run.ID, req)
				fx.want(t, got, ApplyOutcomeNotApplied, applyReasonProviderBound)
				if got.Codex != nil || got.Token != "" {
					t.Fatal("the provider_bound refusal delivered vendor material")
				}
			})
			if got := reads.vendor(); len(got) != 0 {
				t.Fatalf("preflight and apply queried vendor credentials: %v", got)
			}
			if n := opKeyReads(); n != 0 {
				t.Fatalf("preflight and apply read the sealed organization key %d times", n)
			}
			f.d.wantBound(run.ID, f.d.custody, f.d.custRev)
		})
	}
}
