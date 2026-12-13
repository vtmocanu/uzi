package workersvc

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115 D5: the code stage's guarded write. CreateCodeCrossCheckChild checks the LEAD's worker (the code
// checker runs there) and reads the stamped provider revision: a child bound to a revision whose model_map
// carries any per-model effort key is written only when the lead worker also advertises
// provider_model_effort_v1, whatever else it carries; an effort-less revision keeps today's predicate. The SQL
// is the authority (the Go fast-fail in CreateCodeCrossCheck only fails earlier), so it is pinned here directly.
func TestProviderEffortCodeCheckerGuardedWriteLiveDB(t *testing.T) {
	fx := newCLFix(t)
	// The lead is created vendor, BEFORE the source is selected (a selected Claude source would bind a Claude lead);
	// the stamp below only needs the source's ids.
	lead := fx.codexLead("code")
	fx.selectClaude()
	plain := fx.claudeBinding()
	// A second revision of the same provider whose map carries an effort key, stored verbatim.
	fx.env.exec(`INSERT INTO model_provider_revisions (provider_id, revision, protocol, base_url, auth_style, model_map, engine)
		SELECT provider_id, 2, protocol, base_url, auth_style, '{"haiku":{"model":"corp-haiku","effort":"high"}}'::jsonb, engine
		FROM model_provider_revisions WHERE provider_id = $1 AND revision = 1`, fx.claudeProvider)
	effort := plain
	effort.Revision = pgtype.Int4{Int32: 2, Valid: true}
	call := func(b bindingParams) error {
		_, err := fx.env.q.CreateCodeCrossCheckChild(fx.env.ctx, store.CreateCodeCrossCheckChildParams{
			ChildID: uuid.New(), ChildHarness: "claude", LeadRunID: lead.ID, UserID: fx.userID, WorkerID: pgtype.UUID{Bytes: fx.workerID, Valid: true},
			ClaimGeneration: 1, BudgetWallSeconds: 300,
			ModelProviderID: b.ProviderID, ModelProviderRevision: b.Revision, ModelProviderKeyMode: b.KeyMode, ModelProviderKeySecretID: b.KeySecret, ModelProviderKeyRev: b.KeyRev})
		return err
	}
	oldSet := clCaps(clClaudeCaps...)
	newSet := clCaps(append(append([]string{}, clClaudeCaps...), "provider_model_effort_v1")...)
	for _, tc := range []struct {
		name   string
		caps   []string
		bind   bindingParams
		wantOK bool
	}{
		{"effort-bearing revision, a worker without the capability", oldSet, effort, false},
		{"effort-bearing revision, the effort capability alone", clCaps("provider_model_effort_v1"), effort, false},
		{"effort-bearing revision, a worker advertising it", newSet, effort, true},
		{"effort-less revision, a worker without the capability", oldSet, plain, true},
		{"effort-less revision, a worker advertising it", newSet, plain, true},
	} {
		fx.worker(tc.caps)
		before := fx.runCount()
		err := call(tc.bind)
		if tc.wantOK {
			if err != nil {
				t.Fatalf("%s: err = %v, want the row", tc.name, err)
			}
			if fx.runCount() != before+1 {
				t.Fatalf("%s: created %d runs, want 1", tc.name, fx.runCount()-before)
			}
			// A lead takes one code check: remove the row so the next case starts clean.
			fx.env.exec(`DELETE FROM runs WHERE target_run_id=$1 AND kind='cross_check'`, lead.ID)
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("%s: err = %v, want pgx.ErrNoRows", tc.name, err)
		}
		if fx.runCount() != before {
			t.Fatalf("%s: the guarded write inserted a run", tc.name)
		}
	}
}
