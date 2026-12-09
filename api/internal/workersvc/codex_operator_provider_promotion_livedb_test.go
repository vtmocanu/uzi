package workersvc

import (
	"testing"
)

// codex_operator_provider_promotion_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the
// credential-disabled promoter's decision for an organization-funded CODEX run parked on
// provider_destination_not_allowed, the Codex twins of operator_provider_promotion_livedb_test.go. The run is
// created through the production freeze while its base URL is allowlisted, the URL is then dropped from the
// allowlist (destination removal), and the claim parks it with no open. The promoter decides by the operator
// arm (identity, then the grant, then the destination): it re-queues the run once the URL is allowlisted again
// and the grant holds, and rewrites the hold to provider_not_granted when the grant was revoked meanwhile
// (the grant is checked before the destination). Skipped unless UZI_TEST_DATABASE_URL points at a throwaway
// Postgres; run via ./e2e/run-store-it.sh. Every test name ends LiveDB.

// TestCodexOperatorDestinationRemovalIsPromotedWhenAllowlistedAgainLiveDB: the destination is removed after
// the freeze, so the claim parks provider_destination_not_allowed with zero opens and nothing delivered; the
// promoter leaves it held while the URL is still off the list, never opens the sealed key or reads a
// per-user-key table, re-queues it once the URL is allowlisted again, and the next claim delivers the key
// through its one open. For a named grant and for all-users alone.
func TestCodexOperatorDestinationRemovalIsPromotedWhenAllowlistedAgainLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			run := f.codexTask(t)
			f.allow(pcOtherURL) // the frozen base URL is dropped from the allowlist
			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("claim = (delivered %t, %v), want a park", p != nil, err)
			}
			f.wantParked(t, run.ID, "provider_destination_not_allowed")
			if n := sinkReads(f.trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens on a destination refusal", n)
			}

			if n := f.promote(t); n != 0 {
				t.Fatalf("promoted %d runs while the URL is still off the list", n)
			}
			f.wantParked(t, run.ID, "provider_destination_not_allowed")

			f.allow(pvBase)
			if n := f.promote(t); n != 1 {
				t.Fatalf("promoted %d runs, want 1", n)
			}
			if r := mustRun(t, f.env, run.ID); r.Status != "queued" || r.HoldReason.Valid {
				t.Fatalf("after re-allowlisting: status=%s hold=%v, want queued", r.Status, r.HoldReason)
			}
			if n := sinkReads(f.trace); n != 0 {
				t.Fatalf("the promoter read the sealed organization key %d times, want 0", n)
			}
			wantNoFallback(t, f.trace)
			f.wantCodexClaimDelivers(t, run.ID)
		})
	}
}

// TestCodexOperatorDestinationRemovalThenRevokeRewritesHoldLiveDB: the run parked on its destination loses its
// grant (the named grant deleted, or all-users switched off) while parked. The promoter rewrites the hold to
// provider_not_granted, never re-queues it, whether or not the URL was allowlisted again, because the grant
// is checked before the destination. A re-grant and another promoter pass change nothing (only an owner
// Resume re-queues a not-granted park), and the run delivers nothing and opens no key meanwhile.
func TestCodexOperatorDestinationRemovalThenRevokeRewritesHoldLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		for _, urlBack := range []bool{true, false} {
			name := admission + "/the URL is still off the list"
			if urlBack {
				name = admission + "/the URL is allowlisted again"
			}
			t.Run(name, func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				run := f.codexTask(t)
				f.allow(pcOtherURL)
				if p, err := f.claim(t); err != nil || p != nil {
					t.Fatalf("claim = (delivered %t, %v), want a park", p != nil, err)
				}
				before := f.wantParked(t, run.ID, "provider_destination_not_allowed")
				f.d.unadmit(admission)
				if urlBack {
					f.allow(pvBase)
				}
				if n := f.promote(t); n != 0 {
					t.Fatalf("promoted %d runs, want none for a revoked grant", n)
				}
				after := f.wantParked(t, run.ID, "provider_not_granted")
				if after.StatusSince != before.StatusSince || !after.ClaimReleasedAt.Valid {
					t.Fatalf("the rewrite must keep the pause anchor and released claim: since %v -> %v, released=%v", before.StatusSince, after.StatusSince, after.ClaimReleasedAt)
				}

				// Granted again: the promoter never lists provider_not_granted, so it stays.
				f.d.admit(admission)
				f.allow(pvBase)
				if n := f.promote(t); n != 0 {
					t.Fatalf("promoted %d runs after a re-grant, want none", n)
				}
				f.wantParked(t, run.ID, "provider_not_granted")
				if n := sinkReads(f.trace); n != 0 {
					t.Fatalf("sealed-key reads = %d, want zero opens", n)
				}
				wantNoFallback(t, f.trace)

				// An explicit owner Resume re-queues it, and the next claim, granted again, delivers the key.
				if err := f.ownerResume(t, run.ID); err != nil {
					t.Fatalf("ResumePausedRun = %v, want the resume", err)
				}
				f.wantCodexClaimDelivers(t, run.ID)
			})
		}
	}
}
