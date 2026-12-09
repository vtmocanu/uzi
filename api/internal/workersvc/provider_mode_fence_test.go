package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// #4540 M2: the claim fences dispatch on the frozen key mode before any lookup. An unknown or unset mode
// and a partial operator_key shape are refused as stale by the final decision and the assembly, before any
// revision lookup, key lookup or key open. A fully set operator_key binding on Claude or Codex (PRD #5028
// M2) takes the organization-key arm instead (operator_provider_claim_livedb_test.go,
// codex_operator_fence_livedb_test.go). An operator_key shape on any other harness is stale too
// (TestFrozenOperatorKeyAdmitsClaudeAndCodexOnly).

// modeFenceStore counts the binding reads an assembleProviderBinding call makes. Every read answers
// "no rows", so a fence that wrongly proceeded would still end in a refusal; the counters (and the
// embedded fakeStore's byIDLookups, the vault ciphertext read) are what prove nothing was reached.
type modeFenceStore struct {
	*fakeStore
	revisionLookups int
	keyLookups      int
}

func (m *modeFenceStore) GetModelProviderRevisionForOwner(context.Context, store.GetModelProviderRevisionForOwnerParams) (store.GetModelProviderRevisionForOwnerRow, error) {
	m.revisionLookups++
	return store.GetModelProviderRevisionForOwnerRow{}, pgx.ErrNoRows
}

func (m *modeFenceStore) GetProviderBindingKeyByID(context.Context, store.GetProviderBindingKeyByIDParams) (store.GetProviderBindingKeyByIDRow, error) {
	m.keyLookups++
	return store.GetProviderBindingKeyByIDRow{}, pgx.ErrNoRows
}

// modeFenceLocker is the in-transaction locker handed to lockedProviderRefusal; it counts every call.
type modeFenceLocker struct{ calls int }

func (l *modeFenceLocker) LockProviderBindingKeyForShareNowait(context.Context, store.LockProviderBindingKeyForShareNowaitParams) (store.LockProviderBindingKeyForShareNowaitRow, error) {
	l.calls++
	return store.LockProviderBindingKeyForShareNowaitRow{}, pgx.ErrNoRows
}

func (l *modeFenceLocker) LockProviderBindingRevisionForKeyShareNowait(context.Context, store.LockProviderBindingRevisionForKeyShareNowaitParams) (store.LockProviderBindingRevisionForKeyShareNowaitRow, error) {
	l.calls++
	return store.LockProviderBindingRevisionForKeyShareNowaitRow{}, pgx.ErrNoRows
}

func TestUnusableBindingShapesAreStaleAtEveryClaimFence(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*store.Run)
		caps   []string
	}{
		{"unknown mode", func(r *store.Run) { r.ModelProviderKeyMode = pgtype.Text{String: "bogus_mode", Valid: true} },
			[]string{capability.ClaudeProviderV1}},
		{"operator_key without a revision (partial shape)", func(r *store.Run) {
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
			r.ModelProviderRevision = pgtype.Int4{}
		}, []string{capability.ClaudeProviderV1}},
		{"operator_key without a custody id (partial shape)", func(r *store.Run) {
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
			r.ModelProviderKeySecretID = pgtype.UUID{}
		}, []string{capability.ClaudeProviderV1}},
		{"operator_key without a key_rev (partial shape)", func(r *store.Run) {
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
			r.ModelProviderKeyRev = pgtype.Int8{}
		}, []string{capability.ClaudeProviderV1}},
		{"no mode at all", func(r *store.Run) { r.ModelProviderKeyMode = pgtype.Text{} }, []string{capability.ClaudeProviderV1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := providerBoundRow(runkind.Issue)
			c.mutate(&run)

			if id, ok := frozenProviderKeyID(run); ok {
				t.Errorf("frozenProviderKeyID = (%v, true), want ok=false", id)
			}

			fs := &fakeStore{}
			ms := &modeFenceStore{fakeStore: fs}
			svc := New(ms, newBox(t), testParams())
			svc.p.ProviderAllowedBaseURLs = []string{pvBase}

			locker := &modeFenceLocker{}
			reason, err := svc.lockedProviderRefusal(context.Background(), locker, run, payloadBindingOf(run))
			if err != nil || reason != holdProviderBindingStale {
				t.Errorf("lockedProviderRefusal = (%q, %v), want (%q, nil)", reason, err, holdProviderBindingStale)
			}
			if locker.calls != 0 {
				t.Errorf("locked re-check made %d lock reads, want 0", locker.calls)
			}

			// The promoter's decision reads nothing for these shapes either: its operator arm applies the same
			// shape fence before any read (the nil queries would panic on any read).
			if got, err := svc.providerHoldRefusal(context.Background(), nil, run); err != nil || got != holdProviderBindingStale {
				t.Errorf("providerHoldRefusal = (%q, %v), want (%q, nil)", got, err, holdProviderBindingStale)
			}

			wkr := store.Worker{ProtocolCapabilities: c.caps}
			_, err = svc.assembleProviderBinding(context.Background(), wkr, run)
			var refusal *providerClaimRefusal
			if !errors.As(err, &refusal) || refusal.Reason != holdProviderBindingStale || !errors.Is(err, ErrProviderBindingStale) {
				t.Errorf("assembleProviderBinding err = %v, want a *providerClaimRefusal provider_binding_stale", err)
			}
			if ms.revisionLookups != 0 || ms.keyLookups != 0 || len(fs.byIDLookups) != 0 {
				t.Errorf("lookups: revision=%d key=%d keyOpens=%d, want all 0", ms.revisionLookups, ms.keyLookups, len(fs.byIDLookups))
			}
		})
	}
}

// PRD #5028 M2: frozenOperatorKey admits a fully set operator_key binding on a Claude or a Codex run and no
// other harness, so a binding stamped on any other engine is stale at every fence that reads it and the
// store is not read. The engine equality with the definition is operatorIdentityStale's job, pinned below.
func TestFrozenOperatorKeyAdmitsClaudeAndCodexOnly(t *testing.T) {
	for _, c := range []struct {
		harness string
		ok      bool
	}{
		{harnessClaude, true},
		{harnessCodex, true},
		{"gemini", false},
		{"CODEX", false},
		{"", false},
	} {
		run := providerBoundRow(runkind.Issue)
		run.Harness = c.harness
		run.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
		id, rev, ok := frozenOperatorKey(run)
		if ok != c.ok {
			t.Errorf("frozenOperatorKey(harness %q) ok = %v, want %v", c.harness, ok, c.ok)
			continue
		}
		if ok && (id.String() != uuid.UUID(run.ModelProviderKeySecretID.Bytes).String() || rev != run.ModelProviderKeyRev.Int64) {
			t.Errorf("frozenOperatorKey(harness %q) = (%v, %d), want the frozen custody id and key_rev", c.harness, id, rev)
		}
		if !ok && (id != uuid.Nil || rev != 0) {
			t.Errorf("frozenOperatorKey(harness %q) refused but returned (%v, %d)", c.harness, id, rev)
		}
	}
}

// An operator_key binding on an unknown harness reads nothing at the shape fences: the locked decision and the
// promoter's decision answer stale before any lock or read (the queries are nil and the locker counts calls).
func TestOperatorKeyOnAnUnknownHarnessIsStaleBeforeAnyRead(t *testing.T) {
	run := providerBoundRow(runkind.Issue)
	run.Harness = "gemini"
	run.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
	svc := New(&fakeStore{}, newBox(t), testParams())
	svc.p.ProviderAllowedBaseURLs = []string{pvBase}
	locker := &modeFenceLocker{}
	if reason, err := svc.lockedProviderRefusal(context.Background(), locker, run, payloadBindingOf(run)); err != nil || reason != holdProviderBindingStale {
		t.Errorf("lockedProviderRefusal = (%q, %v), want (%q, nil)", reason, err, holdProviderBindingStale)
	}
	if locker.calls != 0 {
		t.Errorf("locked re-check made %d lock reads, want 0", locker.calls)
	}
	if got, err := svc.providerHoldRefusal(context.Background(), nil, run); err != nil || got != holdProviderBindingStale {
		t.Errorf("providerHoldRefusal = (%q, %v), want (%q, nil)", got, err, holdProviderBindingStale)
	}
}

// The definition's engine must equal the run's harness: a Codex run whose frozen revision belongs to a Claude
// definition (or the reverse) is stale by identity, so a Claude organization key is never delivered to a Codex
// run and a Codex one never to a Claude run, whatever else matches.
func TestOperatorIdentityIsStaleOnAnEngineMismatch(t *testing.T) {
	for _, c := range []struct {
		harness, defEngine, protocol, auth, models string
		stale                                      bool
	}{
		{harnessCodex, "codex", "openai_responses", "bearer", `{"default":{"model":"m"}}`, false},
		{harnessClaude, "claude", "anthropic_messages", "bearer", `{"haiku":{"model":"h"}}`, false},
		{harnessCodex, "claude", "anthropic_messages", "bearer", `{"haiku":{"model":"h"}}`, true},
		{harnessClaude, "codex", "openai_responses", "bearer", `{"default":{"model":"m"}}`, true},
		// The two cases above are also refused by providers.ValidateProfile(run.Harness, ...), because the
		// definition's profile is the other engine's. These two carry a profile that is VALID for the run's
		// own engine under the other engine's label, so only the engine comparison makes them stale.
		{harnessCodex, "claude", "openai_responses", "bearer", `{"default":{"model":"m"}}`, true},
		{harnessClaude, "codex", "anthropic_messages", "bearer", `{"haiku":{"model":"h"}}`, true},
		// A Codex run over a Codex-engine row that is not a valid Codex profile is stale too.
		{harnessCodex, "codex", "anthropic_messages", "bearer", `{"default":{"model":"m"}}`, true},
		{harnessCodex, "codex", "openai_responses", "bearer", `{"haiku":{"model":"h"}}`, true},
	} {
		run := providerBoundRow(runkind.Issue)
		run.Harness = c.harness
		run.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
		rev := &store.GetOperatorBindingRevisionRow{
			ProviderID: uuid.UUID(run.ModelProviderID.Bytes), Revision: run.ModelProviderRevision.Int32,
			Protocol: c.protocol, AuthStyle: c.auth, ModelMap: []byte(c.models), Engine: c.defEngine,
		}
		cust := &store.GetOperatorProviderKeyIdentityRow{ID: uuid.UUID(run.ModelProviderKeySecretID.Bytes), KeyRev: run.ModelProviderKeyRev.Int64}
		if got := operatorIdentityStale(run, rev, cust); got != c.stale {
			t.Errorf("operatorIdentityStale(run %s, definition %s %s/%s %s) = %v, want %v", c.harness, c.defEngine, c.protocol, c.auth, c.models, got, c.stale)
		}
	}
}
