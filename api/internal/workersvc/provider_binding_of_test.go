package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// TestBindingOfRefusesAnInconsistentSource pins PRD #4540 R8's tagged binding: bindingOf writes
// operator_key only for an organization source carrying a custody id and no personal key id, user_key
// only for the reverse, and an all-NULL binding for any other shape, so no source can be frozen with a
// mode that does not match its identity.
func TestBindingOfRefusesAnInconsistentSource(t *testing.T) {
	prov, custody, personal := uuid.New(), uuid.New(), uuid.New()
	cases := []struct {
		name     string
		src      providerSource
		wantMode string // "" = all-NULL binding
		wantKey  uuid.UUID
		wantRev  int64
	}{
		{"operator source", providerSource{ProviderID: prov, Revision: 1, Operator: true, OperatorKeyID: custody, OperatorKeyRev: 7}, providerKeyModeOperator, custody, 7},
		{"personal source", providerSource{ProviderID: prov, Revision: 1, KeySecretID: personal, KeyRev: 3}, providerKeyModeUser, personal, 3},
		{"operator without a custody id", providerSource{ProviderID: prov, Revision: 1, Operator: true, OperatorKeyRev: 7}, "", uuid.Nil, 0},
		{"operator carrying a personal key id", providerSource{ProviderID: prov, Revision: 1, Operator: true, OperatorKeyID: custody, KeySecretID: personal}, "", uuid.Nil, 0},
		{"personal without a key id", providerSource{ProviderID: prov, Revision: 1, KeyRev: 3}, "", uuid.Nil, 0},
		{"personal carrying a custody id", providerSource{ProviderID: prov, Revision: 1, KeySecretID: personal, OperatorKeyID: custody}, "", uuid.Nil, 0},
	}
	for _, c := range cases {
		src := c.src
		b := bindingOf(resolvedHarness{ProviderSource: &src})
		if c.wantMode == "" {
			if b != (bindingParams{}) {
				t.Errorf("%s: binding = %+v, want all-NULL", c.name, b)
			}
			continue
		}
		want := bindingParams{
			ProviderID: pgconv.UUID(prov),
			Revision:   pgtype.Int4{Int32: 1, Valid: true},
			KeyMode:    pgtype.Text{String: c.wantMode, Valid: true},
			KeySecret:  pgconv.UUID(c.wantKey),
			KeyRev:     pgtype.Int8{Int64: c.wantRev, Valid: true},
		}
		if b != want {
			t.Errorf("%s: binding = %+v, want mode %s key %s rev %d", c.name, b, c.wantMode, c.wantKey, c.wantRev)
		}
	}
	if b := bindingOf(resolvedHarness{}); b != (bindingParams{}) {
		t.Errorf("vendor resolution: binding = %+v, want all-NULL", b)
	}
}

// TestVerifyRunBindingRefusesAnInconsistentSource: an inconsistent source's all-NULL binding equals a
// vendor run's columns, so verifyRunBinding must still refuse it (the caller then rolls back the insert)
// rather than accept a provider resolution as a vendor run.
func TestVerifyRunBindingRefusesAnInconsistentSource(t *testing.T) {
	s := &Service{}
	src := providerSource{Engine: "claude", ProviderID: uuid.New(), Revision: 1, Operator: true} // no custody id
	err := s.verifyRunBinding(context.Background(), nil, store.Run{Harness: "claude"}, resolvedHarness{ProviderSource: &src})
	if !errors.Is(err, errProviderBindingMismatch) {
		t.Fatalf("verifyRunBinding = %v, want errProviderBindingMismatch", err)
	}
}
