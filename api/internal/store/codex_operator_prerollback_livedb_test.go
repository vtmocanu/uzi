package store_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

const codexOperatorPreRollbackHeading = "#### Before rolling back an image (Codex organization keys)"

func TestCodexOperatorPreRollbackCheckLiveDB(t *testing.T) {
	sql := documentedPreRollbackSQL(t, codexOperatorPreRollbackHeading)
	db := newEvalOpDB(t, "codex_operator_prerollback_", 0)
	provider, err := db.q.InsertSharedOperatorModelProvider(db.ctx, store.InsertSharedOperatorModelProviderParams{
		Name: "codex-rollback", Engine: "codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	type blocker struct {
		Label      string
		UserID     pgtype.UUID
		ProviderID uuid.UUID
		RunID      pgtype.UUID
		EvalID     pgtype.UUID
	}
	check := func(stage string, want ...blocker) {
		t.Helper()
		tx, err := db.pool.BeginTx(db.ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(db.ctx) }()
		rows, err := tx.Query(db.ctx, sql)
		if err != nil {
			t.Fatalf("%s: execute the documented rollback check: %v", stage, err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[blocker])
		if err != nil {
			t.Fatalf("%s: read rollback blockers: %v", stage, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: rollback blockers = %+v, want %+v", stage, got, want)
		}
	}

	definition := blocker{Label: "codex_operator_definition", ProviderID: provider.ID}
	check("staged definition only", definition)

	mustExec(db.ctx, t, db.pool, "UPDATE users SET codex_provider_id = $1, codex_provider_scope_id = $2 WHERE id = $3",
		provider.ID, uuid.Nil, db.owner)
	selection := blocker{Label: "codex_operator_selection", UserID: pgUUID(db.owner), ProviderID: provider.ID}
	check("selected source", definition, selection)
	mustExec(db.ctx, t, db.pool, "UPDATE users SET codex_provider_id = NULL, codex_provider_scope_id = NULL WHERE id = $1", db.owner)
	check("selection cleared", definition)

	run := uuid.New()
	mustExec(db.ctx, t, db.pool, `INSERT INTO runs (id, user_id, repo_id, kind, branch, issue_title, issue_description,
		harness, model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
		VALUES ($1, $2, $3, 'task', 'rollback-check', 'Rollback check', '',
			'codex', $4, 1, 'operator_key', $5, 1)`, run, db.owner, db.repo, provider.ID, uuid.New())
	boundRun := blocker{Label: "nonterminal_codex_operator_task", UserID: pgUUID(db.owner),
		ProviderID: provider.ID, RunID: pgUUID(run)}
	check("queued run", definition, boundRun)

	for _, status := range []string{"completed", "failed", "cancelled"} {
		mustExec(db.ctx, t, db.pool, "UPDATE runs SET status = $2, status_since = now(), finished_at = now() WHERE id = $1", run, status)
		check(status+" run", definition)
	}
	for _, kind := range []string{"eval_trial", "eval_grade"} {
		orphan := uuid.New()
		// No eval row can be used to find this surviving run.
		mustExec(db.ctx, t, db.pool, `INSERT INTO runs (id, user_id, repo_id, kind, issue_title, issue_description, report_only,
			harness, model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
			VALUES ($1, $2, $3, $6, 'Rollback check', '', true, 'codex', $4, 1, 'operator_key', $5, 1)`,
			orphan, db.owner, db.repo, provider.ID, uuid.New(), kind)
		check("orphaned "+kind, definition, blocker{Label: "nonterminal_codex_operator_" + kind,
			UserID: pgUUID(db.owner), ProviderID: provider.ID, RunID: pgUUID(orphan)})
		mustExec(db.ctx, t, db.pool, "UPDATE runs SET status = 'cancelled', finished_at = now() WHERE id = $1", orphan)
		check("settled "+kind, definition)
	}
	candidate := db.eval("draft", "")
	db.mustCandidate(candidate, evalCand{label: "a", harness: "codex", provider: provider.ID, revision: 1,
		mode: "operator_key", custody: uuid.New(), keyRev: 1})
	check("Codex organization candidate", definition,
		blocker{Label: "codex_operator_eval_candidate", UserID: pgUUID(db.owner), ProviderID: provider.ID, EvalID: pgUUID(candidate)})
	db.deleteEval(candidate)

	lead := db.eval("draft", fmt.Sprintf(`{"lead_reviewer":{"harness":"codex","provider":%q},"provider_key_mode":"operator_key"}`, provider.ID))
	check("Codex organization lead", definition,
		blocker{Label: "codex_operator_eval_lead_reviewer", UserID: pgUUID(db.owner), ProviderID: provider.ID, EvalID: pgUUID(lead)})
	db.deleteEval(lead)

	cross := db.eval("draft", fmt.Sprintf(`{"lead_reviewer":{"harness":"claude"},
		"cross_reviewer":{"harness":"codex","provider":%q},"cross_binding":{"provider_key_mode":"operator_key"}}`, provider.ID))
	check("Codex organization cross", definition,
		blocker{Label: "codex_operator_eval_cross_reviewer", UserID: pgUUID(db.owner), ProviderID: provider.ID, EvalID: pgUUID(cross)})
	db.deleteEval(cross)

	mixed := db.eval("draft", fmt.Sprintf(`{"lead_reviewer":{"harness":"codex","provider":%q},
		"provider_key_mode":"user_key","cross_reviewer":{"harness":"claude"},"cross_binding":{"provider_key_mode":"operator_key"}}`, provider.ID))
	check("Codex user-key lead with Claude organization cross", definition)
	db.deleteEval(mixed)

	mustExec(db.ctx, t, db.pool, "DELETE FROM model_providers WHERE id = $1", provider.ID)
	check("definition deleted")
}
