package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 m3 (unit 3b): the live run card's Extend commits and then asks the card writer for a
// refresh in memory; if that refresh is lost (a restart, a dropped mark) the card writer's reconcile
// sweep (ClaimSlackCardSweep) is what finds the card again. This pins which Extends the sweep can
// find, against a REAL Postgres (skipped unless UZI_TEST_DATABASE_URL is set; ./e2e/run-store-it.sh
// provides one), with the real store writes of both kinds of Extend:
//
//   - an Extend and resume of a wall-parked run changes the run's status (paused to queued), so the
//     card's rendered `status|health` no longer matches the run's and the anchor is claimed at once;
//   - an Extend of a running run changes no status and no seq (the audit row is not a run message), so
//     its lost render is found only by the card's age (checked over 10 minutes ago) or by a seq lag.
//
// Each case first proves its premise (the write left the seq alone), so a claim can only come from the
// clause under test.

// rdSeed seeds a run with its anchor and a current card: the seq and the `status|health` rendered,
// checked now.
func rdSeed(fx *wpFixture, o wpRun) uuid.UUID {
	fx.t.Helper()
	id := fx.run(o)
	if _, err := fx.q.InsertSlackRunAnchor(fx.ctx, store.InsertSlackRunAnchorParams{
		RunID: id, ChannelID: "D-" + id.String(), RootTs: "root-" + id.String(),
	}); err != nil {
		fx.t.Fatalf("InsertSlackRunAnchor: %v", err)
	}
	swQuiet(fx, id)
	return id
}

// rdExtendAndResume is the store write of an Extend and resume on a wall park.
func rdExtendAndResume(fx *wpFixture, id uuid.UUID) {
	fx.t.Helper()
	if _, err := fx.q.ExtendAndResumeWallPark(fx.ctx, store.ExtendAndResumeWallParkParams{
		ID: id, UserID: fx.userID, Secs: 3600, Cap: 57600, BaseWallUpperSeconds: extendTestBaseWallUpper,
		FinalizeAllowanceSeconds: extendTestFinalizeAllowance, MaxWallSeconds: extendTestMaxWall, GlobalTimeoutSeconds: 7200,
		Body: pgtype.Text{String: "extend+resume", Valid: true},
	}); err != nil {
		fx.t.Fatalf("ExtendAndResumeWallPark: %v", err)
	}
}

func TestClaimSlackCardSweepRediscoveryAfterLostRenderLiveDB(t *testing.T) {
	t.Run("an extend and resume of a wall park is found by its status change", func(t *testing.T) {
		fx := swFixture(t)
		id := rdSeed(fx, wpRun{status: "paused", holdReason: "budget_exhausted", budgetWall: p32(3600), startedAgo: 5 * time.Hour, sinceAgo: time.Minute})
		swNot(t, swClaim(fx), "a current card of a wall-parked run", id)
		before := fx.mustRun(id)

		rdExtendAndResume(fx, id) // the render of the resumed run is lost: nothing re-renders the card

		after := fx.mustRun(id)
		if after.Status != "queued" || after.LastSeq != before.LastSeq {
			t.Fatalf("the extend left status %q seq %d (was %q seq %d), want queued and the same seq", after.Status, after.LastSeq, before.Status, before.LastSeq)
		}
		got := swClaim(fx)
		swWant(t, got, id, true, false, false)
		if !got[id].StatusChanged || got[id].Status != "queued" {
			t.Fatalf("the claim = %+v, want status_changed for the queued run", got[id])
		}
	})

	t.Run("the control: a wall park whose render landed is not claimed", func(t *testing.T) {
		fx := swFixture(t)
		id := rdSeed(fx, wpRun{status: "paused", holdReason: "budget_exhausted", budgetWall: p32(3600), startedAgo: 5 * time.Hour, sinceAgo: time.Minute})
		rdExtendAndResume(fx, id)
		swQuiet(fx, id) // the refresh was served
		swNot(t, swClaim(fx), "a wall park whose resumed card was rendered", id)
	})

	t.Run("an extend of a running run changes nothing the sweep sees until the card is old or the seq lags", func(t *testing.T) {
		fx := swFixture(t)
		id := rdSeed(fx, wpRun{status: "running", budgetWall: p32(3600), startedAgo: 55 * time.Minute})
		before := fx.mustRun(id)

		if _, err := fx.q.CreateExtendInput(fx.ctx, extendParams(id, 3600, 57600, "extend +1h")); err != nil {
			t.Fatalf("CreateExtendInput: %v", err)
		}
		after := fx.mustRun(id)
		if after.Status != "running" || after.LastSeq != before.LastSeq || after.BudgetExtensionSeconds != before.BudgetExtensionSeconds+3600 {
			t.Fatalf("the extend left status %q seq %d extension %d (was %q, %d, %d), want running, the same seq and +3600",
				after.Status, after.LastSeq, after.BudgetExtensionSeconds, before.Status, before.LastSeq, before.BudgetExtensionSeconds)
		}

		swNot(t, swClaim(fx), "an extended running card checked just now", id)
		swSet(fx, id, "card_checked_at = now() - interval '9 minutes'")
		swNot(t, swClaim(fx), "an extended running card checked 9 minutes ago", id)

		swSet(fx, id, "card_checked_at = now() - interval '11 minutes'")
		got := swClaim(fx)
		swWant(t, got, id, true, false, false)
		if got[id].StatusChanged {
			t.Fatalf("the claim = %+v, want a telemetry-only candidate (no status change)", got[id])
		}
	})

	t.Run("a seq lag finds an extended running card whatever its age", func(t *testing.T) {
		fx := swFixture(t)
		id := rdSeed(fx, wpRun{status: "running", budgetWall: p32(3600), startedAgo: 55 * time.Minute})
		if _, err := fx.q.CreateExtendInput(fx.ctx, extendParams(id, 3600, 57600, "extend +1h")); err != nil {
			t.Fatalf("CreateExtendInput: %v", err)
		}
		swNot(t, swClaim(fx), "an extended running card with a current seq", id)

		swRunSet(fx, id, "last_seq = last_seq + 1") // a run message landed after the render
		got := swClaim(fx)
		swWant(t, got, id, true, false, false)
		if got[id].StatusChanged {
			t.Fatalf("the claim = %+v, want a telemetry-only candidate (no status change)", got[id])
		}
	})
}
