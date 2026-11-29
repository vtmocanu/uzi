package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4847 module 2 storage: answer_submission_receipts, the slack_run_messages gate-claim
// columns and CHECKs, run_user_inputs.client_ref and migration 00566's Down. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

func TestAnswerReceiptsCascadeWithRunLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	id := fx.run(wpRun{status: "awaiting_input"})
	got, err := fx.q.InsertAnswerSubmissionReceipt(fx.ctx, store.InsertAnswerSubmissionReceiptParams{
		RunID: id, QuestionID: "q1", AnswerLabel: pgtype.Text{String: "A", Valid: true},
	})
	if err != nil || got.QuestionID != "q1" || got.AnswerLabel.String != "A" {
		t.Fatalf("first insert = %+v, %v", got, err)
	}
	if _, err := fx.q.InsertAnswerSubmissionReceipt(fx.ctx, store.InsertAnswerSubmissionReceiptParams{RunID: id, QuestionID: "q1"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a conflicting insert must return no row, got %v", err)
	}
	read, err := fx.q.GetAnswerSubmissionReceipt(fx.ctx, store.GetAnswerSubmissionReceiptParams{RunID: id, QuestionID: "q1"})
	if err != nil || read.AnswerLabel.String != "A" {
		t.Fatalf("the first writer's label must survive a conflict: %+v, %v", read, err)
	}
	mustExec(fx.ctx, t, fx.pool, `DELETE FROM runs WHERE id = $1`, id)
	var n int
	if err := fx.pool.QueryRow(fx.ctx, `SELECT count(*) FROM answer_submission_receipts WHERE run_id = $1`, id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("receipts after run delete = %d (err %v), want 0 (ON DELETE CASCADE)", n, err)
	}
}

func TestSlackGateClaimChecksLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	id := sgrAnchor(t, fx, 1)
	for name, sql := range map[string]string{
		"unknown gate_state":            `UPDATE slack_run_messages SET gate_state = 'bogus' WHERE run_id = $1`,
		"unknown claim kind":            `UPDATE slack_run_messages SET gate_claim_kind = 'nope' WHERE run_id = $1`,
		"submitting as a prior state":   `UPDATE slack_run_messages SET gate_claim_prior_state = 'submitting' WHERE run_id = $1`,
		"submitting without claim data": `UPDATE slack_run_messages SET gate_state = 'submitting' WHERE run_id = $1`,
	} {
		if _, err := fx.pool.Exec(fx.ctx, sql, id); err == nil {
			t.Errorf("%s must be refused by a CHECK", name)
		} else if code, _ := pgCodeC(err); code != "23514" {
			t.Errorf("%s: error %v, want check_violation 23514", name, err)
		}
	}
	// A fully claimed submitting row is accepted, and the client_ref correlation resolves.
	claim := uuid.New()
	slackSubmitting(t, fx, id, claim, "reject_pending", 1)
	mustExec(fx.ctx, t, fx.pool, `INSERT INTO run_user_inputs (run_id, kind, client_ref) VALUES ($1, 'reject_plan', $2)`, id, claim)
	if _, err := fx.pool.Exec(fx.ctx, `INSERT INTO run_user_inputs (run_id, kind, client_ref) VALUES ($1, 'reject_plan', $2)`, id, claim); err == nil {
		t.Fatal("a second input with the same client_ref must violate the unique index")
	}
}

// slackSubmitting puts the run's anchor into a submitting claim.
func slackSubmitting(t *testing.T, fx *wpFixture, run, claim uuid.UUID, prior string, anchorRev int64) {
	t.Helper()
	mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages
	  SET gate_ts = 'gate-ts', gate_state = 'submitting', gate_claim_kind = 'reject', gate_claim_prior_state = $3,
	      gate_claimed_at = now(), gate_claim_id = $2, gate_decided_revision = $4, gate_revision = $4
	  WHERE run_id = $1`, run, claim, prior, anchorRev)
}

type anchorState struct {
	ts, state *string
}

func readAnchorState(t *testing.T, ctx context.Context, tx pgx.Tx, run uuid.UUID) anchorState {
	t.Helper()
	var a anchorState
	if err := tx.QueryRow(ctx, `SELECT gate_ts, gate_state FROM slack_run_messages WHERE run_id = $1`, run).Scan(&a.ts, &a.state); err != nil {
		t.Fatal(err)
	}
	return a
}

func (a anchorState) want(t *testing.T, name string, ts, state string) {
	t.Helper()
	eq := func(got *string, want string) bool {
		if want == "" {
			return got == nil
		}
		return got != nil && *got == want
	}
	if !eq(a.ts, ts) || !eq(a.state, state) {
		t.Errorf("%s: anchor ts=%v state=%v, want ts=%q state=%q", name, anchorDeref(a.ts), anchorDeref(a.state), ts, state)
	}
}

func anchorDeref(s *string) string {
	if s == nil {
		return "<NULL>"
	}
	return *s
}

// The Down runs inside a transaction that is rolled back, so the shared test database keeps its
// schema. It proves the three row classes the claim cleanup distinguishes, plus an untouched
// legacy pending row.
func TestSlackModalsDownRowClassesLiveDB(t *testing.T) {
	fx := newWPFixture(t)

	landed := sgrAnchor(t, fx, 2) // a verdict input carrying the claim id already exists
	landedClaim := uuid.New()
	slackSubmitting(t, fx, landed, landedClaim, "open", 2)
	mustExec(fx.ctx, t, fx.pool, `INSERT INTO run_user_inputs (run_id, kind, client_ref) VALUES ($1, 'reject_plan', $2)`, landed, landedClaim)

	left := sgrAnchor(t, fx, 2) // the run left awaiting_approval
	slackSubmitting(t, fx, left, uuid.New(), "open", 2)
	mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET status = 'failed' WHERE id = $1`, left)

	moved := sgrAnchor(t, fx, 3) // the run's gate revision moved past the claim's
	slackSubmitting(t, fx, moved, uuid.New(), "revise_pending", 2)

	restored := sgrAnchor(t, fx, 2) // an uncommitted claim at the live revision
	slackSubmitting(t, fx, restored, uuid.New(), "reject_pending", 2)

	legacy := sgrAnchor(t, fx, 2) // a pre-claim pending row, never submitting
	mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_ts = 'legacy-ts', gate_state = 'revise_pending' WHERE run_id = $1`, legacy)

	tx, err := fx.pool.Begin(fx.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(fx.ctx) }()
	for _, stmt := range migrationDownStatements(t, "00566_slack_modals.sql") {
		if _, err := tx.Exec(fx.ctx, stmt); err != nil {
			t.Fatalf("00566 Down: %v\n%s", err, stmt)
		}
	}
	readAnchorState(t, fx.ctx, tx, landed).want(t, "landed verdict", "", "")
	readAnchorState(t, fx.ctx, tx, left).want(t, "run left awaiting_approval", "", "")
	readAnchorState(t, fx.ctx, tx, moved).want(t, "revision moved", "", "")
	readAnchorState(t, fx.ctx, tx, restored).want(t, "uncommitted claim", "gate-ts", "reject_pending")
	readAnchorState(t, fx.ctx, tx, legacy).want(t, "legacy pending row", "legacy-ts", "revise_pending")
	var cols int
	if err := tx.QueryRow(fx.ctx, `SELECT count(*) FROM information_schema.columns
	  WHERE (table_name = 'slack_run_messages' AND column_name LIKE 'gate_claim%')
	     OR (table_name = 'run_user_inputs' AND column_name = 'client_ref')`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("columns left after Down = %d (err %v)", cols, err)
	}
	var left2 int
	if err := tx.QueryRow(fx.ctx, `SELECT count(*) FROM information_schema.columns
	  WHERE table_name = 'slack_run_messages' AND column_name = 'gate_decided_revision'`).Scan(&left2); err != nil || left2 != 0 {
		t.Fatalf("gate_decided_revision left after Down = %d (err %v)", left2, err)
	}
	var checks int
	if err := tx.QueryRow(fx.ctx, `SELECT count(*) FROM pg_constraint
	  WHERE conrelid = 'slack_run_messages'::regclass AND conname IN (
	    'slack_run_messages_gate_state_check', 'slack_run_messages_gate_claim_kind_check',
	    'slack_run_messages_gate_claim_prior_state_check', 'slack_run_messages_gate_submitting_claim_check')`).Scan(&checks); err != nil || checks != 0 {
		t.Fatalf("gate CHECKs left after Down = %d (err %v)", checks, err)
	}
	var tbl *string
	if err := tx.QueryRow(fx.ctx, `SELECT to_regclass('answer_submission_receipts')::text`).Scan(&tbl); err != nil || tbl != nil {
		t.Fatalf("answer_submission_receipts left after Down: %v (err %v)", tbl, err)
	}
}
