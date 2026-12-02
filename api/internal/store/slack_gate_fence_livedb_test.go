package store_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 / #4847 couplings: the claim, close and swap fences against a real Postgres. The
// slacksvc fakes model these statements; only this file executes them. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// sgfRoot is the root ts sgrAnchor seeds for the run; the channel is "D1".
func sgfRoot(id uuid.UUID) string { return "root-" + id.String() }

func sgfInvalidate(t *testing.T, fx *wpFixture, id uuid.UUID) {
	t.Helper()
	if _, err := fx.q.InvalidateSlackRunDelivery(fx.ctx, store.InvalidateSlackRunDeliveryParams{RunID: id, ChannelID: "D1", RootTs: sgfRoot(id)}); err != nil {
		t.Fatalf("invalidate: %v", err)
	}
}

func sgfPend(fx *wpFixture, id uuid.UUID, ts string, gen pgtype.Int4) (store.SlackRunMessage, error) {
	return fx.q.SetSlackGateClosePendingIf(fx.ctx, store.SetSlackGateClosePendingIfParams{
		RunID: id, ChannelID: "D1", RootTs: sgfRoot(id), ExpectedGateTs: pgtype.Text{String: ts, Valid: true}, ExpectedGateGeneration: gen,
	})
}

func sgfSwap(fx *wpFixture, id uuid.UUID) (store.SlackRunMessage, error) {
	return fx.q.SwapSlackRunAnchor(fx.ctx, store.SwapSlackRunAnchorParams{
		RunID: id, OldChannelID: "D1", OldRootTs: sgfRoot(id), NewChannelID: "D1", NewRootTs: sgfRoot(id) + "-new",
	})
}

// (a) A claim on an invalidated, not-yet-swapped anchor that otherwise matches is refused, and so
// is a claim made against other anchor coordinates.
func TestClaimSlackRunGateRefusedOnInvalidatedOrMovedAnchorLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	id := sgrAnchor(t, fx, 1)
	if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]store.ClaimSlackRunGateParams{
		"another channel": {ChannelID: "D-other", RootTs: sgfRoot(id)},
		"another root":    {ChannelID: "D1", RootTs: sgfRoot(id) + "-x"},
	} {
		p.Kind, p.ClaimID, p.RunID, p.GateTs, p.GateRevision, p.Allowed = "approve", uuid.New(), id, "g1", 1, []string{"open"}
		if _, err := fx.q.ClaimSlackRunGate(fx.ctx, p); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a claim against %s = %v, want no rows", name, err)
		}
	}
	sgfInvalidate(t, fx, id)
	_, _, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
	sgrWantRefused(t, err, "a claim on an invalidated, unswapped anchor")
	if m := sgrStored(t, fx, id); m.GateState.String != "open" || m.GateClaimID.Valid {
		t.Fatalf("a refused claim changed the anchor: %+v", m)
	}
}

// (b) A claim and a pending gate close exclude each other, in both orders.
func TestClaimSlackRunGateAndClosePendingExcludeEachOtherLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	gen := pgtype.Int4{Int32: 1, Valid: true}

	t.Run("a pending close refuses the claim until the flag is cleared", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := sgfPend(fx, id, "g1", gen); err != nil {
			t.Fatal(err)
		}
		_, _, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
		sgrWantRefused(t, err, "a claim over a pending close")
		cleared, err := fx.q.ClearSlackGateClosePendingIf(fx.ctx, store.ClearSlackGateClosePendingIfParams{
			RunID: id, ChannelID: "D1", RootTs: sgfRoot(id), ExpectedGateTs: pgtype.Text{String: "g1", Valid: true}, ExpectedGateGeneration: gen,
		})
		if err != nil || cleared.GateClosePending {
			t.Fatalf("clear = %+v, %v", cleared, err)
		}
		if _, _, err := sgcClaim(fx, id, "g1", 1, "approve", "open"); err != nil {
			t.Fatalf("claim after the flag cleared: %v", err)
		}
	})

	t.Run("a held claim refuses the close mark", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		_, claim, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
		if err != nil {
			t.Fatal(err)
		}
		_, err = sgfPend(fx, id, "g1", gen)
		sgrWantRefused(t, err, "a close mark over a held claim")
		if m := sgrStored(t, fx, id); m.GateClosePending {
			t.Fatal("the refused mark set gate_close_pending")
		}
		sgcWantClaimed(t, fx, id, claim, "approve", "open")
	})
}

// (c) The swap refuses a held claim; once settled the decided revision survives it, the answer
// receipt table is untouched, and the legacy pending states are reset.
func TestSwapSlackRunAnchorClaimAndDecidedRevisionLiveDB(t *testing.T) {
	fx := newWPFixture(t)

	t.Run("refused while submitting, then succeeds after settle with the decided revision kept", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		mustExec(fx.ctx, t, fx.pool, `INSERT INTO answer_submission_receipts (run_id, question_id, answer_label) VALUES ($1, 'q1', 'Yes')`, id)
		_, claim, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
		if err != nil {
			t.Fatal(err)
		}
		sgfInvalidate(t, fx, id)
		_, err = sgfSwap(fx, id)
		sgrWantRefused(t, err, "a swap over a held claim")
		sgcWantClaimed(t, fx, id, claim, "approve", "open")

		if _, err := fx.q.SettleSlackRunGateClaim(fx.ctx, store.SettleSlackRunGateClaimParams{RunID: id, ClaimID: claim}); err != nil {
			t.Fatal(err)
		}
		row, err := sgfSwap(fx, id)
		if err != nil {
			t.Fatalf("swap after settle: %v", err)
		}
		if sgcDecided(row) != 1 {
			t.Fatalf("swap lost the decided revision: %+v", row)
		}
		if row.RootTs != sgfRoot(id)+"-new" || row.GateTs.Valid || row.GateState.Valid || row.DeliveryInvalidatedAt.Valid {
			t.Fatalf("swapped anchor = %+v", row)
		}
		sgcWantNoClaimColumns(t, row)
		var n int
		if err := fx.pool.QueryRow(fx.ctx, `SELECT count(*) FROM answer_submission_receipts WHERE run_id = $1 AND question_id = 'q1' AND answer_label = 'Yes'`, id).Scan(&n); err != nil || n != 1 {
			t.Fatalf("the seeded receipt = %d (err %v), want it untouched", n, err)
		}
	})

	t.Run("the legacy pending states and a pending close are reset", func(t *testing.T) {
		for _, state := range []string{"revise_pending", "reject_pending", "open"} {
			id := sgrAnchor(t, fx, 1)
			if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
				t.Fatal(err)
			}
			mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_state = $2, gate_close_pending = true, gate_decided_revision = 0 WHERE run_id = $1`, id, state)
			sgfInvalidate(t, fx, id)
			row, err := sgfSwap(fx, id)
			if err != nil {
				t.Fatalf("%s: swap: %v", state, err)
			}
			if row.GateState.Valid || row.GateClosePending || row.GateTs.Valid || row.GateRevision.Valid || row.GateGeneration.Valid || sgcDecided(row) != 0 {
				t.Fatalf("%s: swapped anchor = %+v, want the gate reset and decided revision 0 kept", state, row)
			}
			sgcWantNoClaimColumns(t, row)
		}
	})
}

// (d) Settle and clear reset the close flag; the new fenced queries are bound to the closed gate and
// never touch the decided revision.
func TestSlackGateCloseFencesLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	gen := pgtype.Int4{Int32: 1, Valid: true}
	txt := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

	t.Run("settle and clear reset gate_close_pending", func(t *testing.T) {
		for _, settle := range []bool{true, false} {
			id := sgrAnchor(t, fx, 1)
			if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
				t.Fatal(err)
			}
			_, claim, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
			if err != nil {
				t.Fatal(err)
			}
			mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_close_pending = true WHERE run_id = $1`, id)
			var m store.SlackRunMessage
			if settle {
				m, err = fx.q.SettleSlackRunGateClaim(fx.ctx, store.SettleSlackRunGateClaimParams{RunID: id, ClaimID: claim})
			} else {
				m, err = fx.q.ClearSlackRunGateClaim(fx.ctx, store.ClearSlackRunGateClaimParams{RunID: id, ClaimID: claim})
			}
			if err != nil || m.GateClosePending {
				t.Fatalf("settle=%v: %+v, %v; want gate_close_pending false", settle, m, err)
			}
		}
	})

	type fenced struct {
		name string
		run  func(fx *wpFixture, id uuid.UUID, ts string, gen pgtype.Int4) (store.SlackRunMessage, error)
	}
	for _, q := range []fenced{
		{"ClearSlackGateClosePendingIf", func(fx *wpFixture, id uuid.UUID, ts string, g pgtype.Int4) (store.SlackRunMessage, error) {
			return fx.q.ClearSlackGateClosePendingIf(fx.ctx, store.ClearSlackGateClosePendingIfParams{
				RunID: id, ChannelID: "D1", RootTs: sgfRoot(id), ExpectedGateTs: txt(ts), ExpectedGateGeneration: g})
		}},
		{"ResetSlackGateForRepost", func(fx *wpFixture, id uuid.UUID, ts string, g pgtype.Int4) (store.SlackRunMessage, error) {
			return fx.q.ResetSlackGateForRepost(fx.ctx, store.ResetSlackGateForRepostParams{
				RunID: id, ChannelID: "D1", RootTs: sgfRoot(id), ExpectedGateTs: txt(ts), ExpectedGateGeneration: g})
		}},
	} {
		t.Run(q.name+" is bound to the closed gate and keeps the decided revision", func(t *testing.T) {
			id := sgrAnchor(t, fx, 1)
			if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
				t.Fatal(err)
			}
			// Not pending yet: nothing to clear.
			_, err := q.run(fx, id, "g1", gen)
			sgrWantRefused(t, err, "a gate whose close is not pending")
			mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_close_pending = true, gate_decided_revision = 0 WHERE run_id = $1`, id)
			_, err = q.run(fx, id, "other", gen)
			sgrWantRefused(t, err, "another gate_ts")
			_, err = q.run(fx, id, "g1", pgtype.Int4{Int32: 2, Valid: true})
			sgrWantRefused(t, err, "another generation")
			_, err = q.run(fx, id, "g1", pgtype.Int4{})
			sgrWantRefused(t, err, "a NULL generation against a stored 1")
			sgfInvalidate(t, fx, id)
			_, err = q.run(fx, id, "g1", gen)
			sgrWantRefused(t, err, "an invalidated delivery")
			mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET delivery_invalidated_at = NULL WHERE run_id = $1`, id)
			if q.name == "ResetSlackGateForRepost" {
				// A held claim is reconciled first, never wiped: the repost reset refuses a submitting anchor.
				mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_state = 'submitting', gate_claim_kind = 'approve', gate_claim_prior_state = 'open', gate_claimed_at = now(), gate_claim_id = gen_random_uuid() WHERE run_id = $1`, id)
				_, err = q.run(fx, id, "g1", gen)
				sgrWantRefused(t, err, "an anchor a claim holds (submitting)")
				mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_state = 'open', gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL WHERE run_id = $1`, id)
			}
			if m := sgrStored(t, fx, id); !m.GateClosePending || m.GateTs.String != "g1" {
				t.Fatalf("refused calls changed the anchor: %+v", m)
			}
			got, err := q.run(fx, id, "g1", gen)
			if err != nil {
				t.Fatalf("matching call: %v", err)
			}
			if got.GateClosePending || sgcDecided(got) != 0 {
				t.Fatalf("result = %+v, want the flag cleared and decided revision 0 kept", got)
			}
			if q.name == "ResetSlackGateForRepost" {
				if got.GateTs.Valid || got.GateState.Valid || got.GateGeneration.Valid || got.GateRevision.Valid {
					t.Fatalf("repost reset left the gate: %+v", got)
				}
				sgcWantNoClaimColumns(t, got)
			} else if got.GateTs.String != "g1" || got.GateState.String != "open" || got.GateGeneration.Int32 != 1 {
				t.Fatalf("flag-only clear touched the gate: %+v", got)
			}
		})
	}
}

// RecordSlackGateDecidedRevision writes only under the held claim.
func TestRecordSlackGateDecidedRevisionLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	id := sgrAnchor(t, fx, 3)
	if _, err := sgrWrite(fx, id, "g1", 1, 3); err != nil {
		t.Fatal(err)
	}
	rec := func(claim uuid.UUID) int64 {
		n, err := fx.q.RecordSlackGateDecidedRevision(fx.ctx, store.RecordSlackGateDecidedRevisionParams{RunID: id, ClaimID: claim})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := rec(uuid.New()); n != 0 {
		t.Fatalf("with no claim held it matched %d rows", n)
	}
	_, claim, err := sgcClaim(fx, id, "g1", 3, "reject", "open")
	if err != nil {
		t.Fatal(err)
	}
	if n := rec(uuid.New()); n != 0 {
		t.Fatalf("another claim id matched %d rows", n)
	}
	if sgcDecided(sgrStored(t, fx, id)) != -1 {
		t.Fatal("a mismatched claim recorded a decided revision")
	}
	if n := rec(claim); n != 1 {
		t.Fatalf("the held claim matched %d rows, want 1", n)
	}
	if m := sgrStored(t, fx, id); sgcDecided(m) != 3 || m.GateState.String != "submitting" {
		t.Fatalf("anchor = %+v, want decided revision 3 and the claim still held", m)
	}
}

// (f0) The resolve-clear race through real SQL: while a claim holds the anchor a re-card is refused;
// after the claim is restored a newer gate is stamped; the old claim's settle, clear, record and
// restore then all match nothing and the newer gate survives.
func TestOldClaimCannotTouchANewerGateLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	id := sgrAnchor(t, fx, 1)
	if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
		t.Fatal(err)
	}
	_, old, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
	if err != nil {
		t.Fatal(err)
	}
	_, err = sgrWrite(fx, id, "g2", 2, 2)
	sgrWantRefused(t, err, "a re-card while the claim is held")
	if _, err := fx.q.RestoreSlackRunGateClaim(fx.ctx, store.RestoreSlackRunGateClaimParams{RunID: id, ClaimID: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := sgrWrite(fx, id, "g2", 2, 2); err != nil {
		t.Fatalf("newer gate: %v", err)
	}
	if _, err := fx.q.SettleSlackRunGateClaim(fx.ctx, store.SettleSlackRunGateClaimParams{RunID: id, ClaimID: old}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the old claim's settle = %v, want no rows", err)
	}
	if _, err := fx.q.ClearSlackRunGateClaim(fx.ctx, store.ClearSlackRunGateClaimParams{RunID: id, ClaimID: old}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the old claim's clear = %v, want no rows", err)
	}
	if n, err := fx.q.RecordSlackGateDecidedRevision(fx.ctx, store.RecordSlackGateDecidedRevisionParams{RunID: id, ClaimID: old}); err != nil || n != 0 {
		t.Fatalf("the old claim's decided-revision write = %d, %v; want 0 rows", n, err)
	}
	if m := sgrStored(t, fx, id); m.GateTs.String != "g2" || m.GateState.String != "open" || m.GateRevision.Int64 != 2 || sgcDecided(m) != -1 {
		t.Fatalf("the newer gate was touched: %+v", m)
	}
}
