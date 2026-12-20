package workersvc

import (
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5207: a fresh resume transfer of a run whose claim would carry planning_wall_fresh may be taken
// only by a destination that advertises planning_wall_fresh_v1. LockFreshClaimTarget is the authoritative
// gate, on the locked run and before the headroom refusal; ListPendingFreshResumeCandidates is a prefilter.
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// freshResumeOwnedScope reads the run, its transfer rows and its custody holds as one document: what a
// skipped candidate must leave untouched.
func (x *fcFix) freshResumeOwnedScope(frid uuid.UUID) string {
	x.t.Helper()
	var scope string
	err := x.env.pool.QueryRow(x.env.ctx, `SELECT jsonb_build_object(
	    'run', (SELECT to_jsonb(r) FROM runs r WHERE r.id = $1),
	    'transfer', (SELECT to_jsonb(t) FROM run_fresh_resumes t WHERE t.id = $2),
	    'holds', (SELECT COALESCE(jsonb_agg(to_jsonb(h) ORDER BY h.id), '[]'::jsonb) FROM recovery_custody_holds h WHERE h.run_id = $1))::text`,
		x.run, frid).Scan(&scope)
	if err != nil {
		x.t.Fatalf("read the transfer scope: %v", err)
	}
	return scope
}

// markPlanningWall marks the held run as an unfinished planning turn that resumes without a proven session.
func (x *fcFix) markPlanningWall() {
	x.t.Helper()
	x.env.exec(`UPDATE runs SET planning_wall_generation = 1, session_id = NULL WHERE id = $1`, x.run)
}

// setDestinationCaps replaces the destination's stored protocol capabilities.
func (x *fcFix) setDestinationCaps(w uuid.UUID, caps ...string) {
	x.t.Helper()
	x.env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, w, caps)
}

func TestPlanningWallFreshFreshResumeLockedGateLiveDB(t *testing.T) {
	incapable := freshBothCaps
	capable := append(append([]string{}, freshBothCaps...), capability.PlanningWallFreshV1)

	// withHeadroomShortfall builds the fixture: a pending transfer for W2 whose owner has no custody
	// headroom left at claim time, so a claim that reaches step 2.5 refuses the transfer and persists it.
	withHeadroomShortfall := func(t *testing.T, destinationCaps []string) (*fcFix, uuid.UUID) {
		f := newFCFix(t, true)
		f.limit.n = 3
		frid := f.pending() // one own hold: 1+2 <= 3 admits the start
		f.hold(1, f.w1)     // a second own hold: 2+2 > 3 refuses at claim time
		f.setDestinationCaps(f.w2, destinationCaps...)
		return f, frid
	}

	t.Run("i_locked_gate_catches_a_marker_committed_after_the_candidate_read", func(t *testing.T) {
		f, frid := withHeadroomShortfall(t, incapable)
		var seamRan bool
		var before string
		afterFreshCandidateRead = func(cands []store.ListPendingFreshResumeCandidatesRow) {
			seamRan = true
			if len(cands) != 1 || cands[0].ID != frid {
				t.Errorf("candidates = %+v, want the one transfer (the prefilter must not see the marker yet)", cands)
			}
			f.markPlanningWall() // committed after the unlocked read: only the locked step can still refuse it
			before = f.freshResumeOwnedScope(frid)
		}
		defer func() { afterFreshCandidateRead = nil }()

		f.wantIdle("incapable destination, marker committed after the read", f.w2)
		if !seamRan {
			t.Fatal("the candidate-read seam never ran, so the proof is vacuous")
		}
		if after := f.freshResumeOwnedScope(frid); after != before {
			t.Fatalf("the skipped candidate changed the run, its transfer or its holds: %s", firstScopeMismatch(before, after))
		}
		if got := f.state(frid); got != "pending" {
			t.Fatalf("transfer = %q, want pending (not refused for headroom)", got)
		}
		f.wantHeld("locked gate")
	})

	t.Run("ii_prefilter_drops_a_marked_run_for_an_incapable_destination", func(t *testing.T) {
		f, frid := withHeadroomShortfall(t, incapable)
		f.markPlanningWall()
		before := f.freshResumeOwnedScope(frid)
		var seen []int
		afterFreshCandidateRead = func(cands []store.ListPendingFreshResumeCandidatesRow) { seen = append(seen, len(cands)) }
		defer func() { afterFreshCandidateRead = nil }()

		f.wantIdle("incapable destination, marker set before the read", f.w2)
		if len(seen) != 1 || seen[0] != 0 {
			t.Fatalf("candidates per poll = %v, want [0]: the marked transfer must not be a candidate", seen)
		}
		if after := f.freshResumeOwnedScope(frid); after != before {
			t.Fatalf("the poll changed the run, its transfer or its holds: %s", firstScopeMismatch(before, after))
		}
	})

	// Controls: the same fixture with a capable destination is not gated, and reaches the headroom refusal of
	// step 2.5, so the incapable cases above stop before it and not for some other reason.
	for _, tc := range []struct {
		name          string
		markBeforeRun bool
	}{
		{name: "iii_capable_destination_reaches_the_headroom_refusal_marker_before_the_read", markBeforeRun: true},
		{name: "iii_capable_destination_reaches_the_headroom_refusal_marker_after_the_read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, frid := withHeadroomShortfall(t, capable)
			var seen []int
			afterFreshCandidateRead = func(cands []store.ListPendingFreshResumeCandidatesRow) {
				seen = append(seen, len(cands))
				if !tc.markBeforeRun {
					f.markPlanningWall()
				}
			}
			defer func() { afterFreshCandidateRead = nil }()
			if tc.markBeforeRun {
				f.markPlanningWall()
			}

			f.wantIdle("capable destination", f.w2)
			if len(seen) != 1 || seen[0] != 1 {
				t.Fatalf("candidates per poll = %v, want [1]: the prefilter must pass a capable destination", seen)
			}
			row := f.transfer(frid)
			if row.State != "refused" || row.RefusalReason.String != FreshRefusalInsufficientHeadroom {
				t.Fatalf("transfer = %q/%q, want refused insufficient_custody_headroom (step 2.5 reached)", row.State, row.RefusalReason.String)
			}
		})
	}
}
