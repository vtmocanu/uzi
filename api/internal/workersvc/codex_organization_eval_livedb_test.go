package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func addOrganizationEvalCaps(f *pcFix) {
	caps := append([]string{capability.CodexProviderOperatorV1, capability.CodexProviderOperatorEvalV1,
		capability.CodexProviderCheckerV1, capability.CodexCustomModelV1}, codexOperatorFloorCaps...)
	f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, f.workerID, caps)
}

func removeOrganizationEvalCapability(f *pcFix) {
	f.env.exec(`UPDATE workers SET protocol_capabilities = array_remove(protocol_capabilities, $2) WHERE id = $1`,
		f.workerID, capability.CodexProviderOperatorEvalV1)
}

func assertOrganizationEvalSignal(t *testing.T, payload *ClaimPayload, d *opDef) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	wire := string(encoded)
	if !payload.OrganizationOutputGuardRequired || !strings.Contains(wire, `"organization_output_guard_required":true`) {
		t.Fatal("organization-funded eval payload is missing the output guard signal")
	}
	if strings.Contains(wire, d.custody.String()) || strings.Contains(wire, `"key_mode"`) {
		t.Fatal("claim includes custody metadata")
	}
}

func TestCodexOrganizationEvalTrialClaimLiveDB(t *testing.T) {
	t.Run("capability and delivery", func(t *testing.T) {
		f := newOpEvalClaimFor(t, harnessCodex)
		removeOrganizationEvalCapability(f.pcFix)
		p, err := f.claim(t)
		run := mustRun(t, f.env, f.runID())
		if p != nil || err != nil || run.Status != "queued" || run.ClaimGeneration != 0 {
			t.Fatalf("worker without output guard obtained a claim: payload=%t, status=%s, generation=%d, error=%v", p != nil, run.Status, run.ClaimGeneration, err)
		}
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads before eligible claim = %d, want zero", n)
		}
		addOrganizationEvalCaps(f.pcFix)
		p, err = f.claim(t)
		f.wantDelivered(t, p, err)
		assertOrganizationEvalSignal(t, p, f.d)
		generation, nextSeq := p.ClaimGeneration, p.LastSeq+1
		appendFrame := func(body string) error {
			return f.svc.AppendMessagesForClaim(f.env.ctx, f.worker(t), f.runID(), []IncomingMessage{
				{Seq: nextSeq, Kind: "status", Agent: "worker", Payload: json.RawMessage(body)},
			}, &generation)
		}
		if err := appendFrame(`{"text":"two\u0000fragments"}`); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("post-scan character removal = %v, want invalid-message refusal", err)
		}
		if err := appendFrame(`{"text":"clean trial progress"}`); err != nil {
			t.Fatalf("safe frame at the same sequence: %v", err)
		}
		var payloadText string
		if err := f.env.pool.QueryRow(f.env.ctx, `SELECT payload ->> 'text' FROM run_messages WHERE run_id=$1 AND seq=$2`,
			f.runID(), nextSeq).Scan(&payloadText); err != nil || payloadText != "clean trial progress" {
			t.Fatalf("safe frame was not persisted after refusal: %v", err)
		}
	})
	t.Run("capability lost before delivery", func(t *testing.T) {
		f := newOpEvalClaimFor(t, harnessCodex)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || !p.OrganizationOutputGuardRequired {
				t.Fatalf("expected a fully assembled marked claim: %v", err)
			}
			removeOrganizationEvalCapability(f.pcFix)
		}}
		p, err := f.claim(t)
		f.wantRefused(t, p, err, EvalConfigurationInvalidated)
	})
	t.Run("missing signal at delivery", func(t *testing.T) {
		f := newOpEvalClaimFor(t, harnessCodex)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || !p.OrganizationOutputGuardRequired {
				t.Fatalf("expected a fully assembled marked claim: %v", err)
			}
			p.OrganizationOutputGuardRequired = false
		}}
		p, err := f.claim(t)
		f.wantRefused(t, p, err, EvalConfigurationInvalidated)
	})
	for _, key := range []string{"1234567890123456", "synthetic:key-shape"} {
		t.Run("D38 "+key, func(t *testing.T) {
			f := newOpEvalClaimFor(t, harnessCodex)
			f.env.exec(`UPDATE model_provider_operator_keys SET ciphertext=$2 WHERE id=$1`, f.d.custody, f.d.seal(key))
			p, err := f.claim(t)
			f.wantRefused(t, p, err, EvalConfigurationInvalidated)
		})
	}
}

func TestCodexOrganizationEvalQueueHealthLiveDB(t *testing.T) {
	f := newOpEvalClaimFor(t, harnessCodex)
	now := time.Now()
	row := store.ListActiveRunsForHealthRow{
		ID: f.runID(), UserID: f.userID, Kind: runkind.EvalTrial, Harness: harnessCodex,
		Status: "queued", StatusSince: pgconv.Time(now.Add(-time.Hour)),
		ModelProviderKeyMode: pgconv.TextOrNull(providerKeyModeOperator),
	}
	makeRow := func(pairwise bool) store.ListActiveRunsForHealthRow {
		r := row
		if pairwise {
			r.Kind, r.EvalGradePairwise = runkind.EvalGrade, true
		}
		return r
	}
	caps := append([]string{capability.CodexProviderOperatorV1, capability.CodexProviderCheckerV1,
		capability.EvalTrialV1, capability.EvalTrialReclaimV1, capability.EvalGradeV1,
		capability.EvalGradeProviderV1, capability.EvalGradePairwiseV1}, codexOperatorFloorCaps...)
	for _, tc := range []struct {
		name, missing string
		pairwise      bool
		wantScreen    bool
	}{
		{name: "trial needs only screening", wantScreen: true},
		{name: "trial also needs M2 operator", missing: capability.CodexProviderOperatorV1},
		{name: "trial also needs reclaim", missing: capability.EvalTrialReclaimV1},
		{name: "pairwise grade needs only screening", pairwise: true, wantScreen: true},
		{name: "grade also needs pairwise", missing: capability.EvalGradePairwiseV1, pairwise: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.env.exec(`UPDATE workers SET protocol_capabilities = array_remove($2::text[], $3) WHERE id = $1`,
				f.workerID, caps, tc.missing)
			got := f.svc.queuedReasonAfterPrerequisites(f.env.ctx, now, makeRow(tc.pairwise), nil, false)
			if got == "" || (got == reasonNoOrganizationEvalOutputGuardWorker) != tc.wantScreen {
				t.Fatalf("health reason = %q, want screen-specific reason: %t", got, tc.wantScreen)
			}
		})
	}
}

func TestCodexOrganizationEvalGradeClaimLiveDB(t *testing.T) {
	t.Run("capability and delivery", func(t *testing.T) {
		f := newOpGradeClaimFor(t, harnessCodex)
		removeOrganizationEvalCapability(f.pcFix)
		p, err := f.claim(t)
		run := mustRun(t, f.env, f.run)
		if p != nil || err != nil || run.Status != "queued" || run.ClaimGeneration != 0 {
			t.Fatalf("worker without output guard obtained a claim: payload=%t, status=%s, generation=%d, error=%v", p != nil, run.Status, run.ClaimGeneration, err)
		}
		f.wantOpens(t, 0, 0)
		addOrganizationEvalCaps(f.pcFix)
		p, err = f.claim(t)
		f.wantDelivered(t, p, err)
		assertOrganizationEvalSignal(t, p, f.d)
	})
	t.Run("capability lost before delivery", func(t *testing.T) {
		f := newOpGradeClaimFor(t, harnessCodex)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || !p.OrganizationOutputGuardRequired {
				t.Fatalf("expected a fully assembled marked claim: %v", err)
			}
			removeOrganizationEvalCapability(f.pcFix)
		}}
		p, err := f.claim(t)
		if p != nil || err != nil {
			t.Fatalf("grade with lost eligibility: delivered=%t, err=%v", p != nil, err)
		}
		f.gw.wantRequests(t, 0, f.d.plain)
	})
	t.Run("missing signal at delivery", func(t *testing.T) {
		f := newOpGradeClaimFor(t, harnessCodex)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || !p.OrganizationOutputGuardRequired {
				t.Fatalf("expected a fully assembled marked claim: %v", err)
			}
			p.OrganizationOutputGuardRequired = false
		}}
		p, err := f.claim(t)
		f.wantRefused(t, p, err)
	})
	for _, key := range []string{"1234567890123456", "synthetic:key-shape"} {
		t.Run("D38 "+key, func(t *testing.T) {
			f := newOpGradeClaimFor(t, harnessCodex)
			f.env.exec(`UPDATE model_provider_operator_keys SET ciphertext=$2 WHERE id=$1`, f.d.custody, f.d.seal(key))
			p, err := f.claim(t)
			f.wantRefused(t, p, err)
		})
	}
}
