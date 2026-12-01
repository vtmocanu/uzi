package workersvc

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// operator_provider_promotion_livedb_test.go is PRD #4540 M2 m3c (R10, D25) against a real Postgres: the
// credential-disabled promoter's decision for an organization-funded run parked on
// provider_destination_not_allowed. It decides by the operator arm (identity, then the grant, then the
// destination), rewrites a revoked grant to provider_not_granted (never promoted, never listed), and reads
// on a READ COMMITTED snapshot under a repeatable-read database default. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh.

// parkOnDestination parks a granted organization-bound issue run on provider_destination_not_allowed (the
// URL is off the list at its claim) and returns it. The grant is left in place.
func (f *opClaim) parkOnDestination(t *testing.T) uuid.UUID {
	t.Helper()
	f.d.grant()
	f.allow(pcOtherURL)
	runID := f.issue(t)
	if p, err := f.claim(t); err != nil || p != nil {
		t.Fatalf("Claim = (delivered=%t, %v), want a park", p != nil, err)
	}
	f.wantParked(t, runID, "provider_destination_not_allowed")
	return runID
}

// promote runs the owner's promoter pass synchronously and returns how many runs it queued.
func (f *opClaim) promote(t *testing.T) int64 {
	t.Helper()
	n, err := f.svc.promoteCredentialDisabledRuns(f.env.ctx, f.userID)
	if err != nil {
		t.Fatalf("promoter pass: %v", err)
	}
	return n
}

func (f *opClaim) ownerResume(t *testing.T, runID uuid.UUID) error {
	t.Helper()
	_, err := f.env.q.ResumePausedRun(f.env.ctx, store.ResumePausedRunParams{
		ID: runID, UserID: f.userID, GlobalTimeoutSeconds: 3600,
		StaleCutoff: pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true},
	})
	return err
}

// TestOperatorPromoterAllowlistedAndGrantedPromotesLiveDB: a run parked on its destination whose URL is
// allowlisted again, with its grant intact, is promoted to queued; while the URL is still off it stays held.
func TestOperatorPromoterAllowlistedAndGrantedPromotesLiveDB(t *testing.T) {
	f := newOpClaim(t)
	runID := f.parkOnDestination(t)
	if n := f.promote(t); n != 0 {
		t.Fatalf("promoted %d runs while the URL is still off the list", n)
	}
	f.wantParked(t, runID, "provider_destination_not_allowed")
	f.allow(pvBase)
	if n := f.promote(t); n != 1 {
		t.Fatalf("promoted %d runs, want 1", n)
	}
	if r := mustRun(t, f.env, runID); r.Status != "queued" || r.HoldReason.Valid {
		t.Fatalf("after re-allowlisting: status=%s hold=%v, want queued", r.Status, r.HoldReason)
	}
	payload, err := f.claim(t)
	if err != nil || payload == nil {
		t.Fatalf("Claim after the promotion = (delivered=%t, %v)", payload != nil, err)
	}
	wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, f.d)
	wantNoFallback(t, f.trace)
}

// TestOperatorPromoterRevokedGrantRewritesHoldLiveDB: a destination park whose grant was revoked while it
// was parked is rewritten to provider_not_granted when its URL is allowlisted again, and is not promoted.
// The new hold is not in the promoter's worklist, so a re-grant plus a promoter pass changes nothing; only
// an explicit owner Resume re-queues it, and its next claim, revoked again, re-parks with zero opens.
func TestOperatorPromoterRevokedGrantRewritesHoldLiveDB(t *testing.T) {
	f := newOpClaim(t)
	runID := f.parkOnDestination(t)
	before := mustRun(t, f.env, runID)
	f.d.revoke()
	f.allow(pvBase)
	if n := f.promote(t); n != 0 {
		t.Fatalf("promoted %d runs, want none for a revoked grant", n)
	}
	after := f.wantParked(t, runID, "provider_not_granted")
	if after.StatusSince != before.StatusSince || !after.ClaimReleasedAt.Valid {
		t.Fatalf("the rewrite must keep the pause anchor and released claim: since %v -> %v, released=%v", before.StatusSince, after.StatusSince, after.ClaimReleasedAt)
	}

	// Granted again: the promoter never lists provider_not_granted, so it stays.
	f.d.grant()
	if n := f.promote(t); n != 0 {
		t.Fatalf("promoted %d runs after a re-grant, want none", n)
	}
	if _, err := f.svc.Sweep(f.env.ctx); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	f.wantParked(t, runID, "provider_not_granted")

	// An explicit owner Resume re-queues it.
	if err := f.ownerResume(t, runID); err != nil {
		t.Fatalf("ResumePausedRun = %v, want the resume", err)
	}
	if r := mustRun(t, f.env, runID); r.Status != "queued" {
		t.Fatalf("after the owner Resume: status=%s, want queued", r.Status)
	}

	// Granted at the resume, so the next claim delivers the key through its one open.
	payload, err := f.claim(t)
	if err != nil || payload == nil {
		t.Fatalf("Claim after the resume of a re-granted run = (delivered=%t, %v)", payload != nil, err)
	}
	if n := sinkReads(f.trace); n != 1 {
		t.Fatalf("sealed-key reads = %d, want the one open of the granted claim", n)
	}
}

// TestOperatorPromoterResumeWhileRevokedReparksWithoutOpenLiveDB: an owner Resume of a provider_not_granted
// park while the grant is still revoked re-queues the run, and its next claim parks it again as
// provider_not_granted with zero sealed-key reads.
func TestOperatorPromoterResumeWhileRevokedReparksWithoutOpenLiveDB(t *testing.T) {
	f := newOpClaim(t)
	runID := f.parkOnDestination(t)
	f.d.revoke()
	f.allow(pvBase)
	f.promote(t)
	f.wantParked(t, runID, "provider_not_granted")
	if err := f.ownerResume(t, runID); err != nil {
		t.Fatalf("ResumePausedRun = %v, want the resume", err)
	}
	if p, err := f.claim(t); err != nil || p != nil {
		t.Fatalf("Claim = (delivered=%t, %v), want a re-park", p != nil, err)
	}
	f.wantParked(t, runID, "provider_not_granted")
	if n := sinkReads(f.trace); n != 0 {
		t.Fatalf("sealed-key reads = %d, want zero", n)
	}
}

// TestOperatorPromoterPrecedenceLiveDB: at promotion the binding is judged identity first (stale), then the
// grant (provider_not_granted), then the destination (the hold it already has).
func TestOperatorPromoterPrecedenceLiveDB(t *testing.T) {
	t.Run("stale and revoked is stale", func(t *testing.T) {
		f := newOpClaim(t)
		runID := f.parkOnDestination(t)
		f.d.revoke()
		f.d.replaceKey()
		f.allow(pvBase)
		f.promote(t)
		f.wantParked(t, runID, "provider_binding_stale")
	})
	t.Run("stale with the destination still off is stale", func(t *testing.T) {
		f := newOpClaim(t)
		runID := f.parkOnDestination(t)
		f.d.disableKey()
		f.promote(t)
		f.wantParked(t, runID, "provider_binding_stale")
	})
	t.Run("revoked with the destination still off is not granted", func(t *testing.T) {
		f := newOpClaim(t)
		runID := f.parkOnDestination(t)
		f.d.revoke()
		f.promote(t)
		f.wantParked(t, runID, "provider_not_granted")
	})
	t.Run("destination off alone stays on the destination hold", func(t *testing.T) {
		f := newOpClaim(t)
		runID := f.parkOnDestination(t)
		f.promote(t)
		f.wantParked(t, runID, "provider_destination_not_allowed")
	})
}

// TestOperatorPromoterReadsNoPerUserKeyTablesLiveDB: the operator arm of the promoter reads only operator
// twins and custody, never user_secrets or the per-user revision twin.
func TestOperatorPromoterReadsNoPerUserKeyTablesLiveDB(t *testing.T) {
	f := newOpClaim(t)
	f.parkOnDestination(t)
	f.allow(pvBase)
	f.trace = traceService(t, f.env, f.svc, false, nil) // only the promoter pass is traced
	if n := f.promote(t); n != 1 {
		t.Fatalf("promoted %d runs, want 1", n)
	}
	for _, name := range []string{"GetOperatorBindingGrant", "GetOperatorBindingRevision"} {
		if !f.trace.anyMentions("-- name: " + name + " ") {
			t.Fatalf("the promoter pass never ran the operator read %s: the operator arm did not run", name)
		}
	}
	if n := sinkReads(f.trace); n != 0 {
		t.Fatalf("the promoter pass read the sealed organization key %d times, want 0", n)
	}
	wantNoFallback(t, f.trace)
}

// TestOperatorPromoterReadsGrantOnFreshStatementUnderRepeatableReadLiveDB: PRD #4540 D25 row (e). With a
// repeatable-read connection default, a named-grant revoke committed after the promotion transaction's
// first statement and before its grant read is still seen: the promoter rewrites the hold to
// provider_not_granted instead of queueing the run on a first-snapshot grant.
func TestOperatorPromoterReadsGrantOnFreshStatementUnderRepeatableReadLiveDB(t *testing.T) {
	f := newOpClaim(t)
	runID := f.parkOnDestination(t)
	f.allow(pvBase)
	f.trace = traceService(t, f.env, f.svc, true, nil)
	revoked := 0
	f.svc.credPromoteHooks = &credentialPromoteTestHooks{afterLock: func(context.Context, uuid.UUID) error {
		revoked++
		f.d.revoke() // its own connection (the harness pool), committed before the grant read
		return nil
	}}
	if n := f.promote(t); n != 0 {
		t.Fatalf("promoted %d runs, want none for a grant revoked mid-transaction", n)
	}
	if revoked != 1 {
		t.Fatalf("the revoke hook ran %d times, want once", revoked)
	}
	f.wantParked(t, runID, "provider_not_granted")
}

// TestOperatorPromoterReadsAllUsersOnFreshStatementUnderRepeatableReadLiveDB: the all-users twin of the
// test above. The user is authorized by all-users alone (no named grant); the switch is turned off after
// the transaction's first statement, so the one-statement grant read sees it and the hold is rewritten.
func TestOperatorPromoterReadsAllUsersOnFreshStatementUnderRepeatableReadLiveDB(t *testing.T) {
	f := newOpClaim(t)
	runID := f.parkOnDestination(t)
	f.d.revoke()
	f.d.setAllUsers(true) // authorized by all-users alone
	f.allow(pvBase)
	f.trace = traceService(t, f.env, f.svc, true, nil)
	switched := 0
	f.svc.credPromoteHooks = &credentialPromoteTestHooks{afterLock: func(context.Context, uuid.UUID) error {
		switched++
		f.d.setAllUsers(false) // its own connection, committed before the grant read
		return nil
	}}
	if n := f.promote(t); n != 0 {
		t.Fatalf("promoted %d runs, want none for all-users switched off mid-transaction", n)
	}
	if switched != 1 {
		t.Fatalf("the switch hook ran %d times, want once", switched)
	}
	f.wantParked(t, runID, "provider_not_granted")
}

// TestOperatorHoldRefusalIntactBindingIsAllowedLiveDB: the operator arm of providerHoldRefusal on a freshly
// frozen, granted run whose URL is allowlisted decides "" (the promotion), not the old stale answer.
func TestOperatorHoldRefusalIntactBindingIsAllowedLiveDB(t *testing.T) {
	f := newOpClaim(t)
	f.d.grant()
	run := mustRun(t, f.env, f.issue(t))
	tx, err := f.env.pool.Begin(f.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.env.ctx) }()
	if reason, err := f.svc.providerHoldRefusal(f.env.ctx, store.New(tx), run); err != nil || reason != "" {
		t.Fatalf("providerHoldRefusal = (%q, %v), want an intact binding", reason, err)
	}
	f.d.revoke()
	if reason, err := f.svc.providerHoldRefusal(f.env.ctx, store.New(f.env.pool), run); err != nil || reason != holdProviderNotGranted {
		t.Fatalf("providerHoldRefusal after the revoke = (%q, %v), want provider_not_granted", reason, err)
	}
}
