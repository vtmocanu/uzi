package store_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalCandidatesCodexOperatorModeDownGuardsLiveDB(t *testing.T) {
	add := operatorMigration(t, "eval_candidates_codex_operator_mode")
	validate := operatorMigration(t, "validate_eval_candidates_codex_operator_mode")
	if validate.predecessor != add.version {
		t.Fatalf("validation migration predecessor = %d, want %d", validate.predecessor, add.version)
	}
	versions := newEvalOpVersions(t, add.predecessor, add.version, validate.version)
	prior := versions.db(t, "evcodex_before_", add.predecessor).modeCheckDef()

	candidate := evalCand{label: "a", harness: "codex", provider: uuid.New(),
		revision: 1, mode: "operator_key", custody: uuid.New(), keyRev: 1}
	for _, m := range []opMigration{add, validate} {
		t.Run(fmt.Sprint(m.version), func(t *testing.T) {
			d := versions.db(t, "evcodex_down_", m.version)
			if got := d.modeCheckValidated(); got != (m == validate) {
				t.Fatalf("CHECK validated = %t at version %d", got, m.version)
			}
			for _, blocker := range []struct {
				name string
				seed func() uuid.UUID
			}{
				{"candidate", func() uuid.UUID {
					id := d.eval("draft", "")
					d.mustCandidate(id, candidate)
					return id
				}},
				{"grader-only lead pin", func() uuid.UUID {
					id := d.eval("draft", pinConfig("operator_key", "-"))
					mustExec(d.ctx, t, d.pool, `UPDATE evals SET grade_config =
						jsonb_set(grade_config, '{lead_reviewer,harness}', '"codex"') WHERE id = $1`, id)
					return id
				}},
				{"grader-only cross pin", func() uuid.UUID {
					id := d.eval("draft", crossOnlyPinConfig())
					mustExec(d.ctx, t, d.pool, `UPDATE evals SET grade_config =
						jsonb_set(grade_config, '{cross_reviewer,harness}', '"codex"') WHERE id = $1`, id)
					return id
				}},
			} {
				t.Run(blocker.name, func(t *testing.T) {
					id := blocker.seed()
					before := d.frozenState()
					wantPgError(t, "the guarded Down", store.MigrateDownTo(d.ctx, d.dsn, m.predecessor),
						"P0001", fmt.Sprintf("refusing to roll back %05d: Codex organization-funded eval state exists (operator_key candidate or reviewer pin)", m.version))
					if appliedVersion(d.ctx, t, d.pool) != m.version || d.frozenState() != before {
						t.Fatal("refused Down changed the schema version or frozen eval state")
					}
					d.deleteEval(id)
				})
			}

			t.Run("committing lead pin writer", func(t *testing.T) {
				id := d.eval("draft", "")
				tx, err := d.pool.Begin(d.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(d.ctx) }()
				if _, err := tx.Exec(d.ctx, `UPDATE evals SET grade_config =
					jsonb_set($2::jsonb, '{lead_reviewer,harness}', '"codex"') WHERE id = $1`,
					id, pinConfig("operator_key", "-")); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- store.MigrateDownTo(d.ctx, d.dsn, m.predecessor) }()
				deadline := time.NewTimer(20 * time.Second)
				defer deadline.Stop()
				poll := time.NewTicker(50 * time.Millisecond)
				defer poll.Stop()
				for {
					select {
					case err := <-done:
						t.Fatalf("Down did not wait for the in-flight pin: %v", err)
					case <-deadline.C:
						t.Fatal("Down did not queue at the parent-table lock")
					case <-poll.C:
					}
					if scalar[bool](d.ctx, t, d.pool, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
						WHERE datname = current_database() AND wait_event_type = 'Lock'
						AND query LIKE 'LOCK TABLE evals%')`) {
						break
					}
				}
				if err := tx.Commit(d.ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					wantPgError(t, "Down after committing a Codex reviewer pin", err, "P0001",
						fmt.Sprintf("refusing to roll back %05d: Codex organization-funded eval state exists (operator_key candidate or reviewer pin)", m.version))
				case <-time.After(30 * time.Second):
					t.Fatal("Down did not finish after the pin writer committed")
				}
				if appliedVersion(d.ctx, t, d.pool) != m.version ||
					!scalar[bool](d.ctx, t, d.pool, `SELECT grade_config #>> '{lead_reviewer,harness}' = 'codex'
						FROM evals WHERE id = $1`, id) {
					t.Fatal("refusal changed the migration version or the writer's committed pin")
				}
				d.deleteEval(id)
			})

			// A Codex lead with a per-user pin and a Claude operator cross pin, and
			// the reverse harness assignment, exercise role matching in both directions.
			lead := d.eval("draft", pinConfig("user_key", "operator_key"))
			cross := d.eval("draft", pinConfig("operator_key", "user_key"))
			mustExec(d.ctx, t, d.pool, `UPDATE evals SET grade_config =
				jsonb_set(grade_config, '{lead_reviewer,harness}', '"codex"') WHERE id = $1`, lead)
			mustExec(d.ctx, t, d.pool, `UPDATE evals SET grade_config =
				jsonb_set(grade_config, '{cross_reviewer,harness}', '"codex"') WHERE id = $1`, cross)
			claude := candidate
			claude.harness = "claude"
			d.mustCandidate(lead, claude)
			userKey := candidate
			userKey.mode = "user_key"
			d.mustCandidate(cross, userKey)
			before := d.frozenState()
			if err := store.MigrateDownTo(d.ctx, d.dsn, m.predecessor); err != nil {
				t.Fatalf("Down with mixed-engine per-user and Claude operator state: %v", err)
			}
			if !d.modeCheckValidated() || d.frozenState() != before {
				t.Fatal("Down left an unvalidated CHECK or changed the frozen eval state")
			}
			if m == add {
				if got := d.modeCheckDef(); got != prior {
					t.Fatalf("restored CHECK = %s, want %s", got, prior)
				}
				_, err := d.candidate(d.eval("draft", ""), candidate)
				wantViolation(t, "Codex operator candidate after Down", err, "23514", evalCandidatesModeCheck)
			}
			// Old binaries can still invoke both grading signatures after either Down.
			if !scalar[bool](d.ctx, t, d.pool, `SELECT
				fn_eval_grade_protocol_admits(ARRAY['eval_grade_v1'], 'claude', false)
				AND fn_eval_grade_run_protocol_admits(ARRAY['eval_grade_v1'], 'claude', false, NULL::uuid)`) {
				t.Fatal("pre-M3 grading signatures did not admit an unbound legacy grade")
			}
			hasOverloads := scalar[bool](d.ctx, t, d.pool, `SELECT
				to_regprocedure('fn_eval_grade_protocol_admits(text[],text,boolean,text)') IS NOT NULL
				AND to_regprocedure('fn_eval_grade_run_protocol_admits(text[],text,boolean,text,uuid)') IS NOT NULL
				AND to_regprocedure('fn_codex_operator_eval_protocol_admits(text[],text,text)') IS NOT NULL`)
			if hasOverloads != (m == validate) {
				t.Fatalf("mode-aware overloads present after Down = %t at version %d", hasOverloads, m.predecessor)
			}
			migrateTo(d.ctx, t, d.dsn, validate.version)
			if !d.modeCheckValidated() {
				t.Fatal("expanded CHECK was not revalidated")
			}
			d.mustCandidate(d.eval("draft", ""), candidate)
		})
	}
}
