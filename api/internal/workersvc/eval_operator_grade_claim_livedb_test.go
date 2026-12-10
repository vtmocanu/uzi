package workersvc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// eval_operator_grade_claim_livedb_test.go is issue #4900's eval grade claim of an organization-funded
// (operator_key) reviewer, exercised on Claude and Codex against a real Postgres, through the actual claim path (Claim,
// assembleGradeClaim, gradeProviderBinding, the provider assembly and fenceGradeProviderDelivery). The oracles
// are the ones of the eval trial claim test (eval_operator_trial_claim_livedb_test.go): the statement trace of
// the sealed-key read (one read per open), the run row a refused claim leaves, and a loopback gateway stub that
// counts the requests a worker could make with the delivered key (the test emulates the worker: a delivered
// payload makes exactly one request, no payload makes none). Skipped unless UZI_TEST_DATABASE_URL points at a
// throwaway Postgres; run via ./e2e/run-store-it.sh.

// opGradeClaim is an eval-grade claim fixture: a worker advertising the grade and Claude provider
// capabilities, an organization-funded definition whose revision points at the gateway stub (the one allowlisted
// destination, the loopback flag set on this test's service only), the owner granted by name with all-users
// off, a decoy personal secret that shares the custody row's id, one queued grade run frozen at the custody row
// with its reviewer pin on the eval, and a statement trace on the service.
type opGradeClaim struct {
	*pcFix
	d     *opDef
	gw    *evalGateway
	run   uuid.UUID
	trace *queryTrace
}

// Each mutate edits the frozen reviewer pin before it is stored.
func newOpGradeClaimFor(t *testing.T, engine string, mutate ...func(pin map[string]any)) *opGradeClaim {
	t.Helper()
	pf := newPCFix(t)
	pf.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, pf.workerID,
		[]string{capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.ClaudeProviderJudgeV1})
	d := newOpDefFor(t, pf.env, pf.userID, engine)
	model, decoyKind := "haiku", "anthropic_compatible_key"
	if engine == harnessCodex {
		model, decoyKind = "default", "openai_compatible_key"
		addOrganizationEvalCaps(pf)
	}
	gw := newEvalGateway(t)
	pf.env.exec(`UPDATE model_provider_revisions SET base_url = $2 WHERE provider_id = $1 AND revision = 1`, d.op, gw.base)
	pf.svc.p.ProviderAllowedBaseURLs = []string{gw.base}
	pf.svc.p.ProviderAllowLoopback = true
	f := &opGradeClaim{pcFix: pf, d: d, gw: gw, run: uuid.New()}
	// The decoy is the fallback a wrong code path would find: the owner's own provider key, filed under
	// the SAME id as the organization custody row and for the same definition.
	pf.env.exec(`INSERT INTO user_secrets (id, user_id, kind, label, is_default, auto_eligible, ciphertext, sealed_with, provider_id, provider_scope_id)
	    VALUES ($1, $2, $5, $3, false, false, decode('01','hex'), 'master', $4, '00000000-0000-0000-0000-000000000000'::uuid)`,
		d.custody, pf.userID, "decoy-"+uuid.NewString(), d.op, decoyKind)
	d.grant()
	pf.env.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_title, issue_description, status, report_only, harness, model, effort,
	    model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
	    VALUES ($1, $2, $3, 'eval_grade', 'Grade fixture', '', 'queued', true, $7, $8, 'medium', $4, 1, 'operator_key', $5, $6)`,
		f.run, pf.userID, pf.repoID, d.op, d.custody, d.custRev, engine, model)
	seedNativeGradeLedger(t, pf.env, pf.userID, pf.repoID, f.run, gradeVendorPin{})
	pin := map[string]any{
		"lead_reviewer":          map[string]any{"harness": engine, "model": model, "provider": d.op.String()},
		"lead_provider_revision": 1,
		"endpoint":               gw.base,
		"rubric_version":         1,
		"max_runs":               1,
		"provider_key_mode":      providerKeyModeOperator,
		"provider_key_secret_id": d.custody.String(),
		"provider_key_rev":       d.custRev,
	}
	for _, edit := range mutate {
		edit(pin)
	}
	raw, err := json.Marshal(pin)
	if err != nil {
		t.Fatal(err)
	}
	pf.env.exec(`UPDATE evals SET grade_config = $2 WHERE id = (SELECT eval_id FROM eval_gradings WHERE run_id = $1)`, f.run, raw)
	f.trace = traceService(t, pf.env, pf.svc, false, nil)
	return f
}

func (f *opGradeClaim) enablePairwise() {
	f.env.exec(`UPDATE eval_gradings SET mode='pairwise', comparison_order=1 WHERE run_id=$1`, f.run)
	f.env.exec(`UPDATE workers SET protocol_capabilities=array_append(protocol_capabilities, $2) WHERE id=$1`,
		f.workerID, capability.EvalGradePairwiseV1)
}

// claim is the worker's poll followed by the worker's request, if a payload came back.
func (f *opGradeClaim) claim(t *testing.T) (*ClaimPayload, error) {
	t.Helper()
	payload, err := f.svc.Claim(f.env.ctx, f.worker(t), nil)
	f.gw.workerSends(t, payload)
	return payload, err
}

// otherGrantee is a second user with a named grant on the definition (all-users stays off). A revoke of the
// owner must leave it granted.
func (f *opGradeClaim) otherGrantee(t *testing.T) *opDef {
	t.Helper()
	other := *f.d
	other.userID = f.env.seedUser(t)
	other.grant()
	return &other
}

func (f *opGradeClaim) wantOtherStillGranted(t *testing.T, other *opDef) {
	t.Helper()
	granted, err := f.env.q.GetOperatorBindingGrant(f.env.ctx, store.GetOperatorBindingGrantParams{ProviderID: f.d.op, UserID: other.userID})
	if err != nil || !granted {
		t.Fatalf("the other grantee is granted = %t (%v), want still granted", granted, err)
	}
}

// wantDelivered asserts the claim delivered the grade with the organization binding and no vendor credential.
func (f *opGradeClaim) wantDelivered(t *testing.T, payload *ClaimPayload, err error) {
	t.Helper()
	if err != nil || payload == nil {
		t.Fatalf("Claim = (delivered=%t, %v), want the grade", payload != nil, err)
	}
	if payload.RunID != f.run.String() || payload.Kind != runkind.EvalGrade || payload.EvalGrade == nil {
		t.Fatalf("Claim delivered run %s of kind %q (eval grade present %t), want the grade run %s",
			payload.RunID, payload.Kind, payload.EvalGrade != nil, f.run)
	}
	b := payload.Secrets.Provider
	if b == nil || payload.Secrets.AnthropicOAuthToken != "" || payload.Secrets.Codex != nil {
		t.Fatalf("secrets = (provider binding present %t, vendor token present %t, codex present %t), want the provider binding alone",
			b != nil, payload.Secrets.AnthropicOAuthToken != "", payload.Secrets.Codex != nil)
	}
	if b.KeyMode != providerKeyModeOperator || b.CustodyID != f.d.custody || b.KeyRev != f.d.custRev ||
		b.ProviderID != f.d.op.String() || b.Revision != 1 || b.BaseURL != f.gw.base || b.Credential != f.d.plain {
		t.Fatalf("binding = mode %q provider %s custody %s key_rev %d revision %d base %q (credential matches %t), want the organization binding of %s at %s",
			b.KeyMode, b.ProviderID, b.CustodyID, b.KeyRev, b.Revision, b.BaseURL, b.Credential == f.d.plain, f.d.op, f.gw.base)
	}
	run := mustRun(t, f.env, f.run)
	if run.Status != "claimed" {
		t.Fatalf("after a delivery the run is %s, want claimed", run.Status)
	}
	f.wantNoVendorWrites(t, run)
}

// wantRefused asserts a refused claim: nothing delivered, nothing sent to the gateway, and the grade run failed
// as an unavailable reviewer with the credential_unavailable origin.
func (f *opGradeClaim) wantRefused(t *testing.T, payload *ClaimPayload, err error) {
	t.Helper()
	if err != nil || payload != nil {
		t.Fatalf("Claim = (delivered=%t, %v), want no delivery and no error", payload != nil, err)
	}
	f.gw.wantRequests(t, 0, f.d.plain)
	run := mustRun(t, f.env, f.run)
	if run.Status != "failed" || run.FailureReason.String != "reviewer_unavailable" || run.FailOrigin.String != "credential_unavailable" {
		t.Fatalf("refused run: status=%s reason=%q origin=%q, want failed, reviewer_unavailable, credential_unavailable",
			run.Status, run.FailureReason.String, run.FailOrigin.String)
	}
	f.wantNoVendorWrites(t, run)
}

// wantOpens asserts how many sealed-key reads the claim made and how many of them matched a row (an open).
func (f *opGradeClaim) wantOpens(t *testing.T, reads, opens int) {
	t.Helper()
	if r, o := sinkReads(f.trace), sinkOpens(f.trace); r != reads || o != opens {
		t.Fatalf("sealed-key reads = %d (%d matched), want %d (%d matched)", r, o, reads, opens)
	}
}

// wantContained asserts the claim never reached for the decoy or the vendor resolver: none of the per-user
// key or vendor statements ran, and no statement over the personal secrets received the custody id.
func (f *opGradeClaim) wantContained(t *testing.T) {
	t.Helper()
	wantNoFallback(t, f.trace)
	for _, name := range []string{"GetSecretEnablement", "GetDefaultUserSecretMeta", "GetUserSecretCiphertextByID"} {
		if f.trace.anyMentions("-- name: " + name + " ") {
			t.Fatalf("an organization-funded grade claim ran the personal-secret statement %s", name)
		}
	}
	if f.trace.argsMention("user_secrets", f.d.custody) {
		t.Fatal("a statement over the personal secrets received the custody id as an argument")
	}
}

func TestEvalOperatorGradeClaimLiveDB(t *testing.T) {
	testEvalOperatorGradeClaim(t, harnessClaude)
}

func TestCodexOrganizationEvalGradeFencesLiveDB(t *testing.T) {
	testEvalOperatorGradeClaim(t, harnessCodex)
}

func testEvalOperatorGradeClaim(t *testing.T, engine string) {
	t.Helper()
	t.Run("delivered", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine)
		payload, err := f.claim(t)
		f.wantDelivered(t, payload, err)
		f.wantOpens(t, 1, 1)
		f.gw.wantRequests(t, 1, f.d.plain)
		f.wantContained(t)
		// Positive control for the argument trace: the custody id reached the sealed-key read, which does not
		// name the personal secrets.
		if !f.trace.argsMention("-- name: GetOperatorProviderKeyForClaim", f.d.custody) {
			t.Fatal("the argument trace did not see the custody id reach the sealed-key read")
		}
		// The delivery fence took the organization definition once, and the claim read no personal key.
		if n := len(f.trace.named(evalFenceMarker)); n != 1 {
			t.Fatalf("definition fence statements = %d, want the delivery fence's one", n)
		}
	})

	t.Run("a pin without a mode while the run is organization-funded", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine, func(pin map[string]any) { delete(pin, "provider_key_mode") })
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err)
		f.wantOpens(t, 0, 0)
		f.wantContained(t)
	})

	t.Run("a pin of the personal mode while the run is organization-funded", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine, func(pin map[string]any) { pin["provider_key_mode"] = providerKeyModeUser })
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err)
		f.wantOpens(t, 0, 0)
		f.wantContained(t)
	})

	t.Run("a pin generation that is not the run's", func(t *testing.T) {
		// A custody generation is never negative, so -1 can never be the run's.
		f := newOpGradeClaimFor(t, engine, func(pin map[string]any) { pin["provider_key_rev"] = int64(-1) })
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err)
		f.wantOpens(t, 0, 0)
		f.wantContained(t)
	})

	t.Run("a pin destination that is not the revision's", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine, func(pin map[string]any) { pin["endpoint"] = pcOtherURL })
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err)
		// The pin's destination is judged after the binding is assembled, so the key was opened and not sent.
		f.wantOpens(t, 1, 1)
		f.wantContained(t)
	})

	t.Run("revoked before the claim", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine)
		other := f.otherGrantee(t)
		f.d.revoke()
		f.wantOtherStillGranted(t, other)
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err)
		f.wantOpens(t, 0, 0)
		if n := len(f.trace.named(evalFenceMarker)); n != 0 {
			t.Fatalf("definition fence statements = %d, want none: the preliminary denial ends the claim first", n)
		}
		f.wantContained(t)
	})

	t.Run("revoked after the open, before the fence", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine)
		other := f.otherGrantee(t)
		revoked := 0
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || p.Secrets.Provider == nil {
				t.Fatalf("before revoke: assembled provider binding missing, error=%v", err)
			}
			b := p.Secrets.Provider
			if b.KeyMode != providerKeyModeOperator || b.CustodyID != f.d.custody || b.Credential != f.d.plain {
				t.Fatal("before revoke: assembly did not open the frozen organization key")
			}
			revoked++
			f.d.revoke()
		}}
		payload, err := f.claim(t)
		if revoked != 1 {
			t.Fatalf("afterAssembly ran %d times, want one revoke after opening the key", revoked)
		}
		f.wantOtherStillGranted(t, other)
		f.wantRefused(t, payload, err)
		f.wantOpens(t, 1, 1)
		// The fence reached its definition lock and refused there: the revoke was not seen before the open.
		if n := len(f.trace.named(evalFenceMarker)); n != 1 {
			t.Fatalf("definition fence statements = %d, want the delivery fence's one", n)
		}
		f.wantContained(t)
	})

	t.Run("key rotated before the claim", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine)
		f.d.replaceKey()
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err)
		f.wantOpens(t, 0, 0)
		f.wantContained(t)
	})

	t.Run("destination removed from the allowlist", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine)
		f.svc.p.ProviderAllowedBaseURLs = []string{pvBase}
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err)
		f.wantOpens(t, 0, 0)
		f.wantContained(t)
	})
	t.Run("admitted grade survives retirement", func(t *testing.T) {
		f := newOpGradeClaimFor(t, engine)
		f.env.exec(`UPDATE model_providers SET retired_at = now() WHERE id = $1`, f.d.op)
		payload, err := f.claim(t)
		f.wantDelivered(t, payload, err)
		f.wantOpens(t, 1, 1)
		f.gw.wantRequests(t, 1, f.d.plain)
		f.wantContained(t)
	})

}
