package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// #4540 M2 m4: inherited creation dispatches on the frozen key mode before any lock or read. An unknown or
// unset mode, an operator_key binding on a harness that is neither Claude nor Codex (PRD #5028 M2 admits
// Codex) and a partial operator_key shape are stale. The transaction and the queries are nil: any lock or
// read would panic, so reaching the error proves nothing was touched.
func TestInheritRefusesUnusableBindingShapesAsStaleBeforeAnyRead(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*store.Run)
	}{
		{"unknown mode", func(r *store.Run) { r.ModelProviderKeyMode = pgtype.Text{String: "bogus_mode", Valid: true} }},
		{"no mode at all", func(r *store.Run) { r.ModelProviderKeyMode = pgtype.Text{} }},
		{"operator_key on an unknown harness", func(r *store.Run) {
			r.Harness = "gemini"
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
		}},
		{"operator_key on a Codex run without a revision", func(r *store.Run) {
			r.Harness = "codex"
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
			r.ModelProviderRevision = pgtype.Int4{}
		}},
		{"operator_key without a revision", func(r *store.Run) {
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
			r.ModelProviderRevision = pgtype.Int4{}
		}},
		{"operator_key without a custody id", func(r *store.Run) {
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
			r.ModelProviderKeySecretID = pgtype.UUID{}
		}},
		{"operator_key without a key_rev", func(r *store.Run) {
			r.ModelProviderKeyMode = pgtype.Text{String: "operator_key", Valid: true}
			r.ModelProviderKeyRev = pgtype.Int8{}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := providerBoundRow(runkind.Issue)
			c.mutate(&run)
			svc := New(&fakeStore{}, newBox(t), testParams())
			svc.p.ProviderAllowedBaseURLs = []string{pvBase}
			_, err := svc.inheritProviderBinding(context.Background(), nil, nil, run)
			if !errors.Is(err, ErrProviderBindingStale) {
				t.Fatalf("inheritProviderBinding err = %v, want provider_binding_stale", err)
			}
		})
	}
}
