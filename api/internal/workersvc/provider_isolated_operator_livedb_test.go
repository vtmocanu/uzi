package workersvc

import (
	"context"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// provider_isolated_operator_livedb_test.go is the organization-funded (operator_key) half of PRD #4322
// M3's claim-time host recheck, against a real Postgres: a granted owner's site-list job is frozen to the
// organization definition (at create, for a listed host), and every claim re-checks the grant, the
// destination and the host in that precedence. The oracle for "zero opens" is the statement trace of the
// sealed-key read (sinkReads). Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. Every test name ends LiveDB.

// newOperatorSite is a provider-sourced owner whose source is a granted organization-funded definition
// (the fixture's gateway host listed) and its queued site-list job, frozen as an operator_key binding.
func newOperatorSite(t *testing.T) (*pisoFix, *opDef, store.Run) {
	t.Helper()
	p := newPIsoFix(t)
	d := newOpDef(t, p.env, p.userID)
	d.grant()
	p.env.exec(`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = $3 WHERE id = $1`, p.userID, d.op, sharedScopeID)
	r := p.mustCreateSite()
	if r.ModelProviderKeyMode.String != "operator_key" || !r.EgressProfileID.Valid {
		t.Fatalf("setup: the job is %+v profile %v, want an operator_key site-list job", bindingOfRun(r), r.EgressProfileID)
	}
	return p, d, r
}

// TestOperatorSiteListJobClaimHostRecheckLiveDB: the host recheck of an organization-funded site-list job.
// The next claim after a host removal is refused at assembly with ZERO sealed-key reads, and no fetch
// credential or snapshot; a removal between assembly and the final locked recheck delivers no payload after
// the one open assembly made; a grant revoked in the same window is provider_not_granted, which outranks
// the host; and at assembly the precedence is stale, grant, destination, host.
//
// MUTATION CHECK: moving assembleOperatorBinding's host check after GetOperatorProviderKeyForClaim turns
// the first subtest red (one read); deleting lockedOperatorRefusal's check turns the second red.
func TestOperatorSiteListJobClaimHostRecheckLiveDB(t *testing.T) {
	t.Run("delivered with the organization key for a listed host", func(t *testing.T) {
		p, d, r := newOperatorSite(t)
		payload, err := p.claim(p.laneWorker(r))
		if err != nil || payload == nil || payload.RunID != r.ID.String() {
			t.Fatalf("Claim = (%+v, %v), want the job", payload, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, d)
		if payload.IsolatedFetch == nil {
			t.Fatal("the claim carries no fetch grant")
		}
		p.wantNoVendor(r.ID)
	})
	t.Run("next claim: a second service with another host list refuses at assembly, zero sealed-key reads", func(t *testing.T) {
		p, _, r := newOperatorSite(t)
		w := p.laneWorker(r)
		svc2 := p.cloneService(pisoOther)
		trace := traceService(t, p.env, svc2, false, nil)
		payload, err := svc2.Claim(p.env.ctx, w, nil)
		if err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want nothing delivered", payload != nil, err)
		}
		got := p.wantFailedTerminally(r.ID, holdProviderHostNotAdmittedIsolated)
		if n := strings.Count(got.FailureReason.String, holdProviderHostNotAdmittedIsolated); n != 1 {
			t.Fatalf("failure_reason %q carries %s %d times, want once", got.FailureReason.String, holdProviderHostNotAdmittedIsolated, n)
		}
		p.wantAssemblyRefusal(r.ID)
		if n := sinkReads(trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens on a host refusal at assembly", n)
		}
	})
	t.Run("final recheck: the host removed between assembly and the recheck delivers nothing", func(t *testing.T) {
		p, d, r := newOperatorSite(t)
		w := p.laneWorker(r)
		trace := traceService(t, p.env, p.svc, false, nil)
		ran := 0
		p.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, payload *ClaimPayload, err error) {
			if run.ID != r.ID {
				return
			}
			ran++
			if err != nil || payload == nil || payload.Secrets.Provider == nil || payload.Secrets.Provider.Credential != d.plain {
				t.Errorf("assembly must succeed with the opened organization key: payload=%v err=%v", payload != nil, err)
			}
			p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		}}
		t.Cleanup(func() { p.svc.claimHooks = nil })
		payload, err := p.claim(w)
		if err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want no payload delivered", payload != nil, err)
		}
		if ran != 1 {
			t.Fatalf("the hook ran %d times, want once (between assembly and the finisher)", ran)
		}
		got := p.wantFailedTerminally(r.ID, holdProviderHostNotAdmittedIsolated)
		if n := strings.Count(got.FailureReason.String, holdProviderHostNotAdmittedIsolated); n != 1 {
			t.Fatalf("failure_reason %q carries %s %d times, want once", got.FailureReason.String, holdProviderHostNotAdmittedIsolated, n)
		}
		if got.Status != "failed" || got.HoldReason.Valid || got.PauseMode.Valid {
			t.Fatalf("status=%s hold=%v pause=%v, want failed and never paused", got.Status, got.HoldReason, got.PauseMode)
		}
		if n := sinkReads(trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want the one open assembly made", n)
		}
	})
	t.Run("final recheck: a grant revoked between assembly and the recheck is provider_not_granted, ahead of the host", func(t *testing.T) {
		p, d, r := newOperatorSite(t)
		w := p.laneWorker(r)
		ran := 0
		p.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, payload *ClaimPayload, err error) {
			if run.ID != r.ID {
				return
			}
			ran++
			if err != nil || payload == nil || payload.Secrets.Provider == nil {
				t.Errorf("assembly must succeed with a provider payload: payload=%v err=%v", payload != nil, err)
			}
			d.revoke()
			p.svc.p.IsolatedProviderHosts = []string{pisoOther} // the host is ALSO refused
		}}
		t.Cleanup(func() { p.svc.claimHooks = nil })
		payload, err := p.claim(w)
		if err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want no payload delivered", payload != nil, err)
		}
		if ran != 1 {
			t.Fatalf("the hook ran %d times, want once", ran)
		}
		got := p.wantFailedTerminally(r.ID, holdProviderNotGranted)
		if strings.Contains(got.FailureReason.String, holdProviderHostNotAdmittedIsolated) {
			t.Fatalf("failure_reason %q names the host: the grant must decide alone", got.FailureReason.String)
		}
	})

	// The precedence at assembly: each row carries its own fault AND every later one, and only the
	// earliest speaks.
	for _, tc := range []struct {
		name   string
		faults func(p *pisoFix, d *opDef)
		want   string
		not    []string
	}{
		{"stale + grant + destination + host", func(p *pisoFix, d *opDef) {
			d.replaceKey()
			d.revoke()
			p.svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL}
			p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		}, holdProviderBindingStale, []string{holdProviderNotGranted, holdProviderDestinationNotAllowed, holdProviderHostNotAdmittedIsolated}},
		{"grant + destination + host", func(p *pisoFix, d *opDef) {
			d.revoke()
			p.svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL}
			p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		}, holdProviderNotGranted, []string{holdProviderBindingStale, holdProviderDestinationNotAllowed, holdProviderHostNotAdmittedIsolated}},
		{"destination + host", func(p *pisoFix, _ *opDef) {
			p.svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL}
			p.svc.p.IsolatedProviderHosts = []string{pisoOther}
		}, holdProviderDestinationNotAllowed, []string{holdProviderBindingStale, holdProviderNotGranted, holdProviderHostNotAdmittedIsolated}},
		{"host alone", func(p *pisoFix, _ *opDef) { p.svc.p.IsolatedProviderHosts = []string{pisoOther} },
			holdProviderHostNotAdmittedIsolated, []string{holdProviderBindingStale, holdProviderNotGranted, holdProviderDestinationNotAllowed}},
	} {
		t.Run("precedence at assembly: "+tc.name, func(t *testing.T) {
			p, d, r := newOperatorSite(t)
			trace := traceService(t, p.env, p.svc, false, nil)
			tc.faults(p, d)
			p.claimRefusedAs(r, tc.want, tc.not...)
			p.wantAssemblyRefusal(r.ID)
			if n := sinkReads(trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens on a refusal at assembly", n)
			}
		})
	}
}
