package workersvc

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 / #4847 couplings at the service seam: the claimed verdict's invalidated-delivery
// refusal, the decided revision recorded in the verdict's own transaction, the anchor lock against
// invalidation, and the answer precondition. Skipped unless UZI_TEST_DATABASE_URL points at a
// throwaway Postgres (./e2e/run-store-it.sh); a package that prints ok with PASS=0 is INVALID.

func (f *gateFix) gfInvalidate(run uuid.UUID) {
	f.t.Helper()
	if _, err := f.q.InvalidateSlackRunDelivery(f.ctx, store.InvalidateSlackRunDeliveryParams{RunID: run, ChannelID: "D-" + run.String(), RootTs: "root-" + run.String()}); err != nil {
		f.t.Fatalf("invalidate: %v", err)
	}
}

func (f *gateFix) gfSwap(run uuid.UUID) (store.SlackRunMessage, error) {
	return f.q.SwapSlackRunAnchor(f.ctx, store.SwapSlackRunAnchorParams{
		RunID: run, OldChannelID: "D-" + run.String(), OldRootTs: "root-" + run.String(),
		NewChannelID: "D-" + run.String(), NewRootTs: "root-new-" + run.String(),
	})
}

func gfDecided(m store.SlackRunMessage) int64 {
	if !m.GateDecidedRevision.Valid {
		return -1
	}
	return m.GateDecidedRevision.Int64
}

// (f) A claim whose card's delivery was invalidated is refused with a typed error, nothing is
// written, and the claim is still restorable (and a reconcile treats it as stale at once).
func TestGateClaimRefusedOnInvalidatedDeliveryLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	for _, kind := range []string{"approve_plan", "reject_plan", "revise_plan"} {
		t.Run(kind, func(t *testing.T) {
			f.liveWorker()
			run := f.gatedRun()
			f.gcAnchor(run, "g1", "open", 1, 1)
			claim := f.gcClaim(run, "g1", 1, "approve", "open")
			f.gfInvalidate(run)
			_, err := f.gcSubmit(run, kind, claim, "g1", 1)
			if !errors.Is(err, ErrGateDeliveryInvalidated) || errors.Is(err, ErrGateClaimLost) {
				t.Fatalf("err = %v, want ErrGateDeliveryInvalidated", err)
			}
			if got := f.gcInputs(run); len(got) != 0 {
				t.Fatalf("a refused claimed write left inputs %v", got)
			}
			if r := f.row(run); r.status != "awaiting_approval" {
				t.Fatalf("run = %+v, want untouched", r)
			}
			m := f.gcAnchorRow(run)
			if m.GateState.String != "submitting" || gfDecided(m) != -1 {
				t.Fatalf("anchor = %+v, want the claim held and no decided revision", m)
			}
			restored, err := f.q.RestoreSlackRunGateClaim(f.ctx, store.RestoreSlackRunGateClaimParams{RunID: run, ClaimID: claim})
			if err != nil || restored.GateState.String != "open" {
				t.Fatalf("restore = %+v, %v; want the claim restorable", restored, err)
			}
		})
	}

	t.Run("a young claim on an invalidated anchor reconciles to restored without the 30 s wait", func(t *testing.T) {
		f.liveWorker()
		run := f.gatedRun()
		f.gcAnchor(run, "g1", "open", 1, 1)
		claim := f.gcClaim(run, "g1", 1, "approve", "open")
		if r, err := f.svc.ReconcileSlackGateClaim(f.ctx, run, claim); err != nil || r.Outcome != GateReconcilePending {
			t.Fatalf("young claim on a live anchor = %+v, %v; want pending", r, err)
		}
		f.gfInvalidate(run)
		r, err := f.svc.ReconcileSlackGateClaim(f.ctx, run, claim)
		if err != nil || r.Outcome != GateReconcileRestored {
			t.Fatalf("young claim on an invalidated anchor = %+v, %v; want restored", r, err)
		}
		if _, err := f.gfSwap(run); err != nil {
			t.Fatalf("swap after the restore: %v", err)
		}
	})
}

// (g) The precondition's anchor lock blocks InvalidateSlackRunDelivery until the verdict commits;
// afterwards the reconciler settles the claim from its input, and a swap keeps the decided revision
// the verdict recorded in its own transaction.
func TestGateClaimPreconditionLockBlocksInvalidateLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	run := f.gatedRun()
	f.gcAnchor(run, "g1", "open", 1, 1)
	claim := f.gcClaim(run, "g1", 1, "reject", "open")

	locked, release := make(chan struct{}), make(chan struct{})
	inner := SlackGatePrecondition("D-"+run.String(), "root-"+run.String(), "g1", 1, claim)
	rev := int64(1)
	submitDone := make(chan error, 1)
	go func() {
		_, err := f.svc.SubmitInputWithOptions(f.ctx, f.userID, run, "reject_plan", "because", nil, SubmitInputOptions{
			ExpectedGateRevision: &rev, ClientRef: claim, PostWrite: SlackGatePostWrite(claim),
			Precondition: func(ctx context.Context, q *store.Queries, r store.Run) error {
				if err := inner(ctx, q, r); err != nil {
					return err
				}
				close(locked) // the anchor row is locked FOR UPDATE until this transaction ends
				<-release
				return nil
			},
		})
		submitDone <- err
	}()
	<-locked
	invDone := make(chan error, 1)
	go func() {
		_, err := f.q.InvalidateSlackRunDelivery(f.ctx, store.InvalidateSlackRunDeliveryParams{RunID: run, ChannelID: "D-" + run.String(), RootTs: "root-" + run.String()})
		invDone <- err
	}()
	select {
	case err := <-invDone:
		t.Fatalf("invalidate returned (%v) while the precondition held the anchor lock", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	if err := <-submitDone; err != nil {
		t.Fatalf("claimed write: %v", err)
	}
	select {
	case err := <-invDone:
		if err != nil {
			t.Fatalf("invalidate: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("invalidate never completed after the verdict committed")
	}
	m := f.gcAnchorRow(run)
	if !m.DeliveryInvalidatedAt.Valid || m.GateState.String != "submitting" || gfDecided(m) != 1 {
		t.Fatalf("anchor = %+v, want invalidated, claim held, decided revision 1 from the verdict's own transaction", m)
	}
	if _, err := f.gfSwap(run); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a swap over the held claim = %v, want no rows", err)
	}
	r, err := f.svc.ReconcileSlackGateClaim(f.ctx, run, claim)
	if err != nil || r.Outcome != GateReconcileSettled || r.InputKind != "reject_plan" {
		t.Fatalf("reconcile = %+v, %v; want settled by the reject input", r, err)
	}
	swapped, err := f.gfSwap(run)
	if err != nil || gfDecided(swapped) != 1 {
		t.Fatalf("swap = %+v, %v; want the decided revision kept", swapped, err)
	}
}

// (h) A real claimed server-side reject (no input row) records the decided revision in its own
// transaction, so it survives a settle that never ran: the reconciler's clear and the swap keep it.
func TestGateClaimServerSideRejectKeepsDecidedRevisionLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.staleWorker()
	run := f.gatedRun()
	f.gcAnchor(run, "g1", "open", 1, 1)
	claim := f.gcClaim(run, "g1", 1, "reject", "open")
	res, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1)
	if err != nil || !res.ServerSide {
		t.Fatalf("server-side reject = %+v, %v", res, err)
	}
	if got := f.gcInputs(run); len(got) != 0 {
		t.Fatalf("a server-side reject wrote inputs %v", got)
	}
	m := f.gcAnchorRow(run)
	if m.GateState.String != "submitting" || gfDecided(m) != 1 {
		t.Fatalf("anchor = %+v, want the claim held with decided revision 1 (settle omitted)", m)
	}
	f.gcBackdate(run)
	r, err := f.svc.ReconcileSlackGateClaim(f.ctx, run, claim)
	if err != nil || r.Outcome != GateReconcileCleared {
		t.Fatalf("reconcile = %+v, %v; want cleared", r, err)
	}
	if m := f.gcAnchorRow(run); m.GateTs.Valid || m.GateClaimID.Valid || gfDecided(m) != 1 {
		t.Fatalf("anchor after the clear = %+v, want the gate cleared and decided revision 1 kept", m)
	}
	f.gfInvalidate(run)
	swapped, err := f.gfSwap(run)
	if err != nil || gfDecided(swapped) != 1 {
		t.Fatalf("swap = %+v, %v; want decided revision 1 kept", swapped, err)
	}
}

// (h2) A post-write hook that matches no row rolls the whole claimed transaction back, on every
// commit branch: the standard approve, a live reject, a revise and a server-side reject.
func TestGateClaimPostWriteMatchingNoRowRollsBackLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	for _, tc := range []struct {
		name, kind string
		stale      bool
	}{
		{"approve", "approve_plan", false},
		{"live reject", "reject_plan", false},
		{"revise", "revise_plan", false},
		{"server-side reject", "reject_plan", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.stale {
				f.staleWorker()
			} else {
				f.liveWorker()
			}
			run := f.gatedRun()
			f.gcAnchor(run, "g1", "open", 1, 1)
			claim := f.gcClaim(run, "g1", 1, "approve", "open")
			var sel *AgentSelection
			if tc.kind == "approve_plan" {
				sel = &AgentSelection{Source: AgentSourceOwn, Exclusions: []string{}}
			}
			rev := int64(1)
			_, err := f.svc.SubmitInputWithOptions(f.ctx, f.userID, run, tc.kind, "because", sel, SubmitInputOptions{
				ExpectedGateRevision: &rev, ClientRef: claim,
				Precondition: SlackGatePrecondition("D-"+run.String(), "root-"+run.String(), "g1", 1, claim),
				PostWrite:    SlackGatePostWrite(uuid.New()), // matches no held claim
			})
			if !errors.Is(err, ErrGateClaimLost) {
				t.Fatalf("err = %v, want ErrGateClaimLost", err)
			}
			if got := f.gcInputs(run); len(got) != 0 {
				t.Fatalf("a rolled-back write left inputs %v", got)
			}
			if r := f.row(run); r.status != "awaiting_approval" {
				t.Fatalf("run = %+v, want the transaction rolled back", r)
			}
			if m := f.gcAnchorRow(run); m.GateState.String != "submitting" || gfDecided(m) != -1 {
				t.Fatalf("anchor = %+v, want the claim untouched and no decided revision", m)
			}
		})
	}

	// The semantic approval commits through its own branch (admitApproval's presentation != nil
	// path): a hook that matches no row rolls it back too, leaving no input and the run unchanged.
	t.Run("semantic approval", func(t *testing.T) {
		sf, gate, sel := semanticOverrideReplayFixture(t, false)
		run, rev := sf.run, gate.Approval.PresentationRevision
		ch, root := "D-"+run.String(), "root-"+run.String()
		q := sf.e.q
		if _, err := q.InsertSlackRunAnchor(sf.e.ctx, store.InsertSlackRunAnchorParams{RunID: run, ChannelID: ch, RootTs: root}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.SetSlackRunGateGenUnclaimed(sf.e.ctx, store.SetSlackRunGateGenUnclaimedParams{
			RunID: run, ChannelID: ch, RootTs: root, GateTs: pgtype.Text{String: "g1", Valid: true}, GateState: pgtype.Text{String: "open", Valid: true},
			GateGeneration: pgtype.Int4{Int32: 1, Valid: true}, GateRevision: pgtype.Int8{Int64: rev, Valid: true},
		}); err != nil {
			t.Fatal(err)
		}
		claim := uuid.New()
		if _, err := q.ClaimSlackRunGate(sf.e.ctx, store.ClaimSlackRunGateParams{
			Kind: "approve", ClaimID: claim, RunID: run, GateTs: "g1", GateRevision: rev, Allowed: []string{"open"}, ChannelID: ch, RootTs: root,
		}); err != nil {
			t.Fatalf("claim: %v", err)
		}
		before := semanticRevisionSnapshot(t, sf)
		_, err := sf.svc.SubmitInputWithOptions(sf.e.ctx, sf.e.userID, run, "approve_plan", "", sel, SubmitInputOptions{
			ExpectedGateRevision: &rev, SemanticApproval: &gate.Approval, OverrideCapabilities: true, ClientRef: claim,
			Precondition: SlackGatePrecondition(ch, root, "g1", rev, claim),
			PostWrite:    SlackGatePostWrite(uuid.New()), // matches no held claim
		})
		if !errors.Is(err, ErrGateClaimLost) {
			t.Fatalf("err = %v, want ErrGateClaimLost", err)
		}
		var inputs int
		if err := sf.e.pool.QueryRow(sf.e.ctx, "SELECT count(*) FROM run_user_inputs WHERE run_id=$1", run).Scan(&inputs); err != nil || inputs != 0 {
			t.Fatalf("a rolled-back semantic approval left %d inputs (err %v)", inputs, err)
		}
		if !bytes.Equal(before, semanticRevisionSnapshot(t, sf)) {
			t.Fatal("the rolled-back semantic approval changed persisted run/input/planning state")
		}
		m, err := q.GetSlackRunMessage(sf.e.ctx, run)
		if err != nil || m.GateState.String != "submitting" || gfDecided(m) != -1 {
			t.Fatalf("anchor = %+v (err %v), want the claim untouched and no decided revision", m, err)
		}
	})
}

// (h3) An ordinary (web or CLI) approval never runs the hook and never records a decided revision.
func TestOrdinaryApprovalDoesNotRecordADecidedRevisionLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	run := f.gatedRun()
	f.gcAnchor(run, "g1", "open", 1, 1)
	rev := int64(1)
	if _, err := f.svc.SubmitInputWithOptions(f.ctx, f.userID, run, "approve_plan", "", &AgentSelection{Source: AgentSourceOwn, Exclusions: []string{}}, SubmitInputOptions{ExpectedGateRevision: &rev}); err != nil {
		t.Fatalf("ordinary approval: %v", err)
	}
	if got := f.gcInputs(run); len(got["approve_plan"]) != 1 {
		t.Fatalf("inputs = %v, want the approval", got)
	}
	if m := f.gcAnchorRow(run); gfDecided(m) != -1 || m.GateState.String != "open" {
		t.Fatalf("anchor = %+v, want an ordinary approval to leave the anchor alone", m)
	}
}

// (i) An answer written against an invalidated anchor is refused with no input and no receipt; a
// receipt written before the swap survives it.
func TestSlackAnswerOnInvalidatedAnchorLiveDB(t *testing.T) {
	const qid = "q-inval"
	a := newAnswerFix(t, qid)
	ch, root := "D1-"+a.run.String(), "root-"+a.run.String()
	a.anchor(t, ch, root, "100.2", qid)
	pre := SlackAnswerAnchorPrecondition(ch, root, "100.2", qid, "")
	if _, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, qid, []string{"first"}, AnswerOptions{Mode: AnswerRecordOnly, Precondition: pre}); err != nil {
		t.Fatalf("answer on a live anchor: %v", err)
	}
	a.wantCounts(t, qid, 1, 1)
	if _, err := a.q.InvalidateSlackRunDelivery(a.ctx, store.InvalidateSlackRunDeliveryParams{RunID: a.run, ChannelID: ch, RootTs: root}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, qid, []string{"second"}, AnswerOptions{Mode: AnswerRecordOnly, Precondition: pre}); !errors.Is(err, ErrAnswerCardReplaced) {
		t.Fatalf("answer on an invalidated anchor = %v, want ErrAnswerCardReplaced", err)
	}
	a.wantCounts(t, qid, 1, 1)
	if _, err := a.q.SwapSlackRunAnchor(a.ctx, store.SwapSlackRunAnchorParams{RunID: a.run, OldChannelID: ch, OldRootTs: root, NewChannelID: ch, NewRootTs: root + "-new"}); err != nil {
		t.Fatalf("swap: %v", err)
	}
	a.wantCounts(t, qid, 1, 1)
}
