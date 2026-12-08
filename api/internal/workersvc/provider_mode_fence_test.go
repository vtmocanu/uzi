package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// #4540 M2: the claim fences dispatch on the frozen key mode before any lookup. An unknown or unset mode,
// an operator_key binding on the Codex engine (operator mode is Claude only) and a partial operator_key
// shape are refused as stale by the final decision and the assembly, before any revision lookup, key
// lookup or key open. A fully set operator_key binding on Claude takes the organization-key arm instead
// (operator_provider_claim_livedb_test.go).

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
		// The worker carries codex_provider_operator_v1 (PRD #5028 D4) so the worker-capability backstop in front
		// of the mode dispatch passes and this case still pins the stale refusal of frozenOperatorKey.
		{"operator_key on the Codex engine (operator mode is Claude only)", func(r *store.Run) {
			r.Harness = "codex"
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
		}, []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexProviderOperatorV1}},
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
