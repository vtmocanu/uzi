package workersvc

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #5028 D4: the code stage's guarded write. CreateCodeCrossCheckChild checks the LEAD's worker (the
// code checker runs there) and reads the child's own mode parameter: a Codex child stamped operator_key is
// written only when the lead worker also carries codex_provider_operator_v1, whatever else it carries; a
// Codex user_key stamp and a Claude operator_key stamp keep today's predicate. The Go fast-fail of
// CreateCodeCrossCheck takes its mode from the resolved source, which cannot be a Codex organization key
// until the recipient path opens, so the SQL twin is pinned here directly.
func TestCodexOperatorCodeCheckerGuardedWriteLiveDB(t *testing.T) {
	fx := newCLFix(t)
	// Both leads are created vendor, BEFORE the sources are selected (a selected Claude source would bind a
	// Claude lead); the stamps below only need the sources' ids.
	codexLead := fx.codexLead("code")
	claudeLead := fx.lead("code", false)
	fx.selectClaude()
	fx.selectCodex()
	claudeBind, codexBind := fx.claudeBinding(), fx.codexBinding()
	operator := func(b bindingParams) bindingParams {
		b.KeyMode = pgtype.Text{String: providerKeyModeOperator, Valid: true}
		return b
	}
	call := func(lead store.Run, harness string, b bindingParams) error {
		_, err := fx.env.q.CreateCodeCrossCheckChild(fx.env.ctx, store.CreateCodeCrossCheckChildParams{
			ChildID: uuid.New(), ChildHarness: harness, LeadRunID: lead.ID, UserID: fx.userID, WorkerID: pgtype.UUID{Bytes: fx.workerID, Valid: true},
			ClaimGeneration: 1, BudgetWallSeconds: 300,
			ModelProviderID: b.ProviderID, ModelProviderRevision: b.Revision, ModelProviderKeyMode: b.KeyMode, ModelProviderKeySecretID: b.KeySecret, ModelProviderKeyRev: b.KeyRev})
		return err
	}
	// The rc.29 to rc.33 lead worker: the full Codex checker set, without the operator capability.
	oldSet := append(append([]string{}, clProviderCaps...), clCheckerCap)
	newSet := append(append([]string{}, oldSet...), "codex_provider_operator_v1")
	for _, tc := range []struct {
		name   string
		caps   []string
		lead   store.Run
		child  string
		bind   bindingParams
		wantOK bool
	}{
		{"codex operator stamp, the rc.29 to rc.33 set", clCaps(oldSet...), claudeLead, "codex", operator(codexBind), false},
		{"codex operator stamp, the operator capability alone", clCaps("codex_provider_operator_v1"), claudeLead, "codex", operator(codexBind), false},
		{"codex operator stamp, the upgraded set", clCaps(newSet...), claudeLead, "codex", operator(codexBind), true},
		{"codex user_key stamp, the rc.29 to rc.33 set", clCaps(oldSet...), claudeLead, "codex", codexBind, true},
		{"claude operator stamp, both Claude capabilities and no Codex capability", clCaps(clClaudeCaps...), codexLead, "claude", operator(claudeBind), true},
	} {
		fx.worker(tc.caps)
		before := fx.runCount()
		err := call(tc.lead, tc.child, tc.bind)
		if tc.wantOK {
			if err != nil {
				t.Fatalf("%s: err = %v, want the row", tc.name, err)
			}
			if fx.runCount() != before+1 {
				t.Fatalf("%s: created %d runs, want 1", tc.name, fx.runCount()-before)
			}
			// A lead takes one code check: remove the row so the next case starts clean.
			fx.env.exec(`DELETE FROM runs WHERE target_run_id=$1 AND kind='cross_check'`, tc.lead.ID)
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
