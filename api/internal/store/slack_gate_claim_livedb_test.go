package store_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4847 m4: the Slack gate claim queries against a real Postgres. The slacksvc fakes cannot
// prove the compare-and-set: only these tests execute the fences. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

func sgcClaim(fx *wpFixture, id uuid.UUID, ts string, rev int64, kind string, allowed ...string) (store.SlackRunMessage, uuid.UUID, error) {
	claim := uuid.New()
	m, err := fx.q.ClaimSlackRunGate(fx.ctx, store.ClaimSlackRunGateParams{
		Kind: kind, ClaimID: claim, RunID: id, GateTs: ts, GateRevision: rev, Allowed: allowed,
		// The coordinates sgrAnchor seeds: the claim is fenced to the caller's anchor (PRD #4845).
		ChannelID: "D1", RootTs: "root-" + id.String(),
	})
	return m, claim, err
}

func sgcWantClaimed(t *testing.T, fx *wpFixture, id uuid.UUID, claim uuid.UUID, kind, prior string) {
	t.Helper()
	m := sgrStored(t, fx, id)
	if m.GateState.String != "submitting" || m.GateClaimKind.String != kind || m.GateClaimPriorState.String != prior ||
		!m.GateClaimedAt.Valid || !m.GateClaimID.Valid || uuid.UUID(m.GateClaimID.Bytes) != claim {
		t.Fatalf("anchor = %+v, want claimed(%s) from %s by %s", m, kind, prior, claim)
	}
}

func sgcWantNoClaimColumns(t *testing.T, m store.SlackRunMessage) {
	t.Helper()
	if m.GateClaimKind.Valid || m.GateClaimPriorState.Valid || m.GateClaimedAt.Valid || m.GateClaimID.Valid {
		t.Fatalf("claim columns not cleared: %+v", m)
	}
}

func sgcDecided(m store.SlackRunMessage) int64 {
	if !m.GateDecidedRevision.Valid {
		return -1
	}
	return m.GateDecidedRevision.Int64
}

func TestClaimSlackRunGateRaceLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	for i := 0; i < 15; i++ {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		claims := make([]uuid.UUID, 2)
		errs := make([]error, 2)
		start := make(chan struct{})
		for j := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, claims[j], errs[j] = sgcClaim(fx, id, "g1", 1, []string{"approve", "reject"}[j], "open")
			}()
		}
		close(start)
		wg.Wait()
		won := 0
		for j := range 2 {
			switch {
			case errs[j] == nil:
				won++
				sgcWantClaimed(t, fx, id, claims[j], []string{"approve", "reject"}[j], "open")
			case !errors.Is(errs[j], pgx.ErrNoRows):
				t.Fatalf("claimant %d: %v", j, errs[j])
			}
		}
		if won != 1 {
			t.Fatalf("iteration %d: %d claimants won, want exactly 1", i, won)
		}
	}
}

func TestClaimSlackRunGateAllowedStatesLiveDB(t *testing.T) {
	cases := []struct {
		name    string
		state   string
		allowed []string
		ok      bool
	}{
		{"open in {open}", "open", []string{"open"}, true},
		{"reject_pending not in {open}", "reject_pending", []string{"open"}, false},
		{"revise_pending not in {open}", "revise_pending", []string{"open"}, false},
		{"open in {open,reject_pending}", "open", []string{"open", "reject_pending"}, true},
		{"reject_pending in {open,reject_pending}", "reject_pending", []string{"open", "reject_pending"}, true},
		{"revise_pending not in {open,reject_pending}", "revise_pending", []string{"open", "reject_pending"}, false},
		{"revise_pending in {revise_pending}", "revise_pending", []string{"revise_pending"}, true},
		{"open not in {revise_pending}", "open", []string{"revise_pending"}, false},
		{"reject_pending in {reject_pending}", "reject_pending", []string{"reject_pending"}, true},
		{"open not in {reject_pending}", "open", []string{"reject_pending"}, false},
	}
	fx := newWPFixture(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := sgrAnchor(t, fx, 1)
			if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
				t.Fatal(err)
			}
			mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_state = $2 WHERE run_id = $1`, id, tc.state)
			_, claim, err := sgcClaim(fx, id, "g1", 1, "reject", tc.allowed...)
			if tc.ok {
				if err != nil {
					t.Fatalf("claim: %v", err)
				}
				sgcWantClaimed(t, fx, id, claim, "reject", tc.state)
				return
			}
			sgrWantRefused(t, err, "a claim from a state outside the allowed set")
			if got := sgrStored(t, fx, id).GateState.String; got != tc.state {
				t.Fatalf("refused claim changed gate_state to %q", got)
			}
		})
	}

	t.Run("a submitting anchor is never claimable", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sgcClaim(fx, id, "g1", 1, "approve", "open"); err != nil {
			t.Fatal(err)
		}
		_, _, err := sgcClaim(fx, id, "g1", 1, "approve", "open", "reject_pending", "revise_pending")
		sgrWantRefused(t, err, "a second claim on a submitting anchor")
	})
}

func TestClaimSlackRunGateFencesLiveDB(t *testing.T) {
	fx := newWPFixture(t)

	t.Run("a different gate_ts or revision claims nothing", func(t *testing.T) {
		id := sgrAnchor(t, fx, 2)
		if _, err := sgrWrite(fx, id, "g1", 1, 2); err != nil {
			t.Fatal(err)
		}
		_, _, err := sgcClaim(fx, id, "other", 2, "approve", "open")
		sgrWantRefused(t, err, "a claim on another gate_ts")
		_, _, err = sgcClaim(fx, id, "g1", 1, "approve", "open")
		sgrWantRefused(t, err, "a claim at a lower revision")
		_, _, err = sgcClaim(fx, id, "g1", 3, "approve", "open")
		sgrWantRefused(t, err, "a claim at a higher revision")
		if m := sgrStored(t, fx, id); m.GateState.String != "open" {
			t.Fatalf("refused claims moved gate_state to %q", m.GateState.String)
		}
	})

	t.Run("a legacy NULL revision claims at 0 only", func(t *testing.T) {
		id := sgrAnchor(t, fx, 0)
		if _, err := sgrWrite(fx, id, "g1", 1, 0); err != nil {
			t.Fatal(err)
		}
		_, _, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
		sgrWantRefused(t, err, "a claim at revision 1 on a NULL-revision anchor")
		if _, _, err := sgcClaim(fx, id, "g1", 0, "approve", "open"); err != nil {
			t.Fatalf("claim at revision 0: %v", err)
		}
	})

	t.Run("decided fence: a same-revision re-card cannot be claimed, a higher revision can", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		_, claim, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
		if err != nil {
			t.Fatal(err)
		}
		settled, err := fx.q.SettleSlackRunGateClaim(fx.ctx, store.SettleSlackRunGateClaimParams{RunID: id, ClaimID: claim})
		if err != nil {
			t.Fatal(err)
		}
		if settled.GateTs.Valid || settled.GateState.Valid || sgcDecided(settled) != 1 {
			t.Fatalf("settled anchor = %+v, want cleared gate and decided revision 1", settled)
		}
		sgcWantNoClaimColumns(t, settled)
		// A re-card of the same revision at a newer generation.
		if _, err := sgrWrite(fx, id, "g2", 2, 1); err != nil {
			t.Fatal(err)
		}
		_, _, err = sgcClaim(fx, id, "g2", 1, "approve", "open")
		sgrWantRefused(t, err, "a claim on a re-card of an already decided revision")
		// The run's next gate revision is claimable.
		if _, err := sgrWrite(fx, id, "g3", 3, 2); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sgcClaim(fx, id, "g3", 2, "approve", "open"); err != nil {
			t.Fatalf("claim at the next revision: %v", err)
		}
	})

	t.Run("unnumbered: a settled rev-0 card does not block the next numbered gate", func(t *testing.T) {
		id := sgrAnchor(t, fx, 0)
		if _, err := sgrWrite(fx, id, "g1", 1, 0); err != nil {
			t.Fatal(err)
		}
		_, claim, err := sgcClaim(fx, id, "g1", 0, "revise", "open")
		if err != nil {
			t.Fatal(err)
		}
		settled, err := fx.q.SettleSlackRunGateClaim(fx.ctx, store.SettleSlackRunGateClaimParams{RunID: id, ClaimID: claim})
		if err != nil || sgcDecided(settled) != 0 {
			t.Fatalf("settle = %+v, %v; want decided revision 0", settled, err)
		}
		if _, err := sgrWrite(fx, id, "g2", 2, 0); err != nil { // another unnumbered card
			t.Fatal(err)
		}
		_, _, err = sgcClaim(fx, id, "g2", 0, "revise", "open")
		sgrWantRefused(t, err, "a claim on another revision-0 card")
		if _, err := sgrWrite(fx, id, "g3", 3, 1); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sgcClaim(fx, id, "g3", 1, "revise", "open"); err != nil {
			t.Fatalf("claim of the numbered card: %v", err)
		}
	})
}

func TestSlackGateClaimTransitionsAreFencedLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	seed := func(t *testing.T, state string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_state = $2 WHERE run_id = $1`, id, state)
		_, claim, err := sgcClaim(fx, id, "g1", 1, "reject", state)
		if err != nil {
			t.Fatal(err)
		}
		return id, claim
	}

	t.Run("a stale claim id writes nothing", func(t *testing.T) {
		id, claim := seed(t, "open")
		stale := uuid.New()
		if _, err := fx.q.SettleSlackRunGateClaim(fx.ctx, store.SettleSlackRunGateClaimParams{RunID: id, ClaimID: stale}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("settle by a stale id = %v, want no rows", err)
		}
		if _, err := fx.q.RestoreSlackRunGateClaim(fx.ctx, store.RestoreSlackRunGateClaimParams{RunID: id, ClaimID: stale}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("restore by a stale id = %v, want no rows", err)
		}
		if _, err := fx.q.ClearSlackRunGateClaim(fx.ctx, store.ClearSlackRunGateClaimParams{RunID: id, ClaimID: stale}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("clear by a stale id = %v, want no rows", err)
		}
		sgcWantClaimed(t, fx, id, claim, "reject", "open")
	})

	t.Run("restore returns the prior state and drops the claim", func(t *testing.T) {
		id, claim := seed(t, "reject_pending")
		m, err := fx.q.RestoreSlackRunGateClaim(fx.ctx, store.RestoreSlackRunGateClaimParams{RunID: id, ClaimID: claim})
		if err != nil {
			t.Fatal(err)
		}
		if m.GateState.String != "reject_pending" || m.GateTs.String != "g1" || sgcDecided(m) != -1 {
			t.Fatalf("restored anchor = %+v", m)
		}
		sgcWantNoClaimColumns(t, m)
		if _, err := fx.q.RestoreSlackRunGateClaim(fx.ctx, store.RestoreSlackRunGateClaimParams{RunID: id, ClaimID: claim}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a second restore = %v, want no rows", err)
		}
	})

	t.Run("clear drops the gate without a decided revision", func(t *testing.T) {
		id, claim := seed(t, "open")
		m, err := fx.q.ClearSlackRunGateClaim(fx.ctx, store.ClearSlackRunGateClaimParams{RunID: id, ClaimID: claim})
		if err != nil {
			t.Fatal(err)
		}
		if m.GateTs.Valid || m.GateState.Valid || sgcDecided(m) != -1 {
			t.Fatalf("cleared anchor = %+v", m)
		}
		sgcWantNoClaimColumns(t, m)
	})
}

func TestSlackGateUnclaimedNotifierWritesLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	gen := func(id uuid.UUID, ts string, g int32, rev int64) (store.SlackRunMessage, error) {
		return fx.q.SetSlackRunGateGenUnclaimed(fx.ctx, store.SetSlackRunGateGenUnclaimedParams{
			RunID: id, ChannelID: "D1", RootTs: "root-" + id.String(), GateTs: pgtype.Text{String: ts, Valid: true}, GateState: pgtype.Text{String: "open", Valid: true},
			GateGeneration: pgtype.Int4{Int32: g, Valid: true}, GateRevision: pgtype.Int8{Int64: rev, Valid: rev > 0},
		})
	}

	t.Run("a submitting anchor refuses the re-card and the clear", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		_, claim, err := sgcClaim(fx, id, "g1", 1, "approve", "open")
		if err != nil {
			t.Fatal(err)
		}
		_, err = gen(id, "g2", 5, 9)
		sgrWantRefused(t, err, "a re-card over a claim")
		if _, err := fx.q.ClearSlackRunGateUnclaimed(fx.ctx, id); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a notifier clear over a claim = %v, want no rows", err)
		}
		sgcWantClaimed(t, fx, id, claim, "approve", "open")
	})

	t.Run("an unclaimed anchor is written, claim columns null, decided revision untouched", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		_, claim, _ := sgcClaim(fx, id, "g1", 1, "approve", "open")
		if _, err := fx.q.SettleSlackRunGateClaim(fx.ctx, store.SettleSlackRunGateClaimParams{RunID: id, ClaimID: claim}); err != nil {
			t.Fatal(err)
		}
		m, err := gen(id, "g2", 2, 2)
		if err != nil {
			t.Fatalf("re-card: %v", err)
		}
		if m.GateTs.String != "g2" || m.GateRevision.Int64 != 2 || sgcDecided(m) != 1 {
			t.Fatalf("anchor = %+v, want g2 at revision 2 and decided revision 1 kept", m)
		}
		sgcWantNoClaimColumns(t, m)
		// The generation/revision guard still refuses an older write.
		_, err = gen(id, "g1-slow", 1, 9)
		sgrWantRefused(t, err, "an older-generation re-card")
		cleared, err := fx.q.ClearSlackRunGateUnclaimed(fx.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if cleared.GateTs.Valid || cleared.GateState.Valid || sgcDecided(cleared) != 1 {
			t.Fatalf("cleared = %+v, want no gate and decided revision 1 kept", cleared)
		}
		sgcWantNoClaimColumns(t, cleared)
	})
}

func TestClearSlackRunGateObservedLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	obs := func(id uuid.UUID, ts, state string) store.ClearSlackRunGateObservedParams {
		return store.ClearSlackRunGateObservedParams{
			RunID: id, ChannelID: "D1", RootTs: "root-" + id.String(), GateTs: pgtype.Text{String: ts, Valid: true}, GateState: pgtype.Text{String: state, Valid: true},
		}
	}

	t.Run("clears on a match, claim columns null, decided revision kept", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		_, claim, _ := sgcClaim(fx, id, "g1", 1, "approve", "open")
		if _, err := fx.q.SettleSlackRunGateClaim(fx.ctx, store.SettleSlackRunGateClaimParams{RunID: id, ClaimID: claim}); err != nil {
			t.Fatal(err)
		}
		// A settled anchor holds no gate; a fresh card at the next revision is the one observed.
		if _, err := sgrWrite(fx, id, "g2", 2, 2); err != nil {
			t.Fatal(err)
		}
		cleared, err := fx.q.ClearSlackRunGateObserved(fx.ctx, obs(id, "g2", "open"))
		if err != nil {
			t.Fatalf("clear on a match: %v", err)
		}
		if cleared.GateTs.Valid || cleared.GateState.Valid || sgcDecided(cleared) != 1 {
			t.Fatalf("cleared = %+v, want no gate and decided revision 1 kept", cleared)
		}
		sgcWantNoClaimColumns(t, cleared)
	})

	t.Run("refuses a different gate_ts", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g2", 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.q.ClearSlackRunGateObserved(fx.ctx, obs(id, "g1", "open")); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("clear of another gate_ts = %v, want no rows", err)
		}
		if m := sgrStored(t, fx, id); m.GateTs.String != "g2" {
			t.Fatalf("anchor = %+v, want g2 untouched", m)
		}
	})

	t.Run("refuses a submitting anchor", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		_, claim, _ := sgcClaim(fx, id, "g1", 1, "approve", "open")
		if _, err := fx.q.ClearSlackRunGateObserved(fx.ctx, obs(id, "g1", "submitting")); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("clear over a claim = %v, want no rows", err)
		}
		sgcWantClaimed(t, fx, id, claim, "approve", "open")
	})

	t.Run("refuses a changed state", func(t *testing.T) {
		id := sgrAnchor(t, fx, 1)
		if _, err := sgrWrite(fx, id, "g1", 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.q.ClearSlackRunGateObserved(fx.ctx, obs(id, "g1", "decided")); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("clear with a stale observed state = %v, want no rows", err)
		}
		if m := sgrStored(t, fx, id); m.GateTs.String != "g1" || m.GateState.String != "open" {
			t.Fatalf("anchor = %+v, want untouched", m)
		}
	})
}
