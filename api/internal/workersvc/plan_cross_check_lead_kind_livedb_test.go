package workersvc

import (
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/runkind"
)

// The plan checker's claim carries lead_kind only when the locked lead row's runs.kind is
// self_improve. The lead here runs on another worker than the checker, so the kind cannot come
// from a lookup that requires the claiming worker to own the lead. The candidate digest never
// moves with the field, and a code-stage child of the same lead never carries it.
func TestPlanCrossCheckLeadKindLiveDB(t *testing.T) {
	t.Run("issue lead omits the field", func(t *testing.T) {
		f := newCheckerCustodyFixture(t, "plan", "claude", "cross_check", false)
		if kind := mustRun(t, f.env, f.lead).Kind; kind != runkind.Issue {
			t.Fatalf("fixture lead kind = %q, want %q", kind, runkind.Issue)
		}
		p := f.claim(t)
		if p.CrossCheck == nil || p.CrossCheck.Stage != "plan" || p.CrossCheck.LeadKind != "" {
			t.Fatalf("issue lead plan claim: %+v", p.CrossCheck)
		}
		raw, err := MarshalCrossCheckClaim(p)
		if err != nil || strings.Contains(string(raw), `"lead_kind"`) {
			t.Fatalf("issue lead plan claim body carries lead_kind: %v", err)
		}
	})

	t.Run("self_improve lead carries the field", func(t *testing.T) {
		f := newCheckerCustodyFixture(t, "plan", "claude", "cross_check", false)
		f.env.exec("UPDATE runs SET kind='self_improve' WHERE id=$1", f.lead)
		if kind := mustRun(t, f.env, f.lead).Kind; kind != runkind.SelfImprove {
			t.Fatalf("lead kind = %q after the update, want %q", kind, runkind.SelfImprove)
		}
		if leadWorker := mustRun(t, f.env, f.lead).WorkerID; !leadWorker.Valid || leadWorker.Bytes == [16]byte(f.worker) {
			t.Fatalf("lead must run on another worker than the checker: %v", leadWorker)
		}
		var stored string
		if err := f.env.pool.QueryRow(f.env.ctx, "SELECT encode(candidate_digest,'hex') FROM cross_checks WHERE checker_run_id=$1", f.child).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		p := f.claim(t)
		if p.CrossCheck == nil || p.CrossCheck.Stage != "plan" || p.CrossCheck.LeadKind != runkind.SelfImprove {
			t.Fatalf("self_improve lead plan claim: %+v", p.CrossCheck)
		}
		if p.CrossCheck.CandidateDigest != stored {
			t.Fatalf("candidate digest %s moved from stored %s", p.CrossCheck.CandidateDigest, stored)
		}
		if err := ValidateCrossCheckClaim(p); err != nil {
			t.Fatalf("claim not admitted: %v", err)
		}
		raw, err := MarshalCrossCheckClaim(p)
		if err != nil || !strings.Contains(string(raw), `"lead_kind":"self_improve"`) {
			t.Fatalf("self_improve lead plan claim body lacks lead_kind: %v", err)
		}
	})

	t.Run("code child of a self_improve lead omits the field", func(t *testing.T) {
		f := newCheckerCustodyFixture(t, "code", "codex", "cross_check", false)
		f.env.exec("UPDATE runs SET kind='self_improve' WHERE id=$1", f.lead)
		if kind := mustRun(t, f.env, f.lead).Kind; kind != runkind.SelfImprove {
			t.Fatalf("lead kind = %q after the update, want %q", kind, runkind.SelfImprove)
		}
		p := f.claim(t)
		if p.CrossCheck == nil || p.CrossCheck.Stage != "code" || p.CrossCheck.LeadKind != "" {
			t.Fatalf("code claim of a self_improve lead: %+v", p.CrossCheck)
		}
		raw, err := MarshalCrossCheckClaim(p)
		if err != nil || strings.Contains(string(raw), `"lead_kind"`) {
			t.Fatalf("code claim body carries lead_kind: %v", err)
		}
	})
}
