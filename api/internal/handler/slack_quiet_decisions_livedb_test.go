package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4850 modules 6 and 7, second half, against a REAL Postgres and the REAL flusher and retry pass
// (the harness is slack_quiet_flush_livedb_test.go): the decision pair a flush re-posts through the
// existing gate path (the plan, then its card, then the anchor write), what a failure or a crash in
// that path leaves, and what the scheduler does with a batch that ran out of attempts or a window
// that holds only a decision. Only Slack and the plan-gate submitter are fake. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// dmSequence lists, in call order and from the from-th call on, the calls made to the owner's DM as
// "method:fallback", a failed call suffixed " (failed)".
func (fx *qfFx) dmSequence(from int) []string {
	fx.t.Helper()
	calls := fx.world.to(fx.channel)
	if from > len(calls) {
		fx.t.Fatalf("asked for the DM calls from %d on, only %d were made", from, len(calls))
	}
	var out []string
	for _, c := range calls[from:] {
		s := c.method + ":" + c.fallback
		if c.err != nil {
			s += " (failed)"
		}
		out = append(out, s)
	}
	return out
}

// cardCalls are the gate-card posts the owner's DM received, in call order.
func (fx *qfFx) cardCalls() []qfCall {
	var out []qfCall
	for _, c := range fx.world.to(fx.channel) {
		if c.method == "blocks" && c.fallback == qfCardFallback {
			out = append(out, c)
		}
	}
	return out
}

// --- the press surface: the real gatekeeper over the real store, a fake submitter and poster

// qfSubmitter is the plan-gate submitter of a press: it reads the real run, records the claim and the
// verdict write the gatekeeper makes and lands them without touching the database. Every other method
// of the interface is nil and panics when called, so a press that reaches for anything else fails loudly.
type qfSubmitter struct {
	slacksvc.PlanGateSubmitter
	q       *store.Queries
	mu      sync.Mutex
	claims  []slacksvc.GateClaimRequest
	submits []slacksvc.GateSubmitRequest
}

func (s *qfSubmitter) GetRun(ctx context.Context, userID, runID uuid.UUID) (store.Run, error) {
	run, err := s.q.GetRunByID(ctx, runID)
	if err != nil {
		return store.Run{}, err
	}
	if run.UserID != userID {
		return store.Run{}, pgx.ErrNoRows
	}
	return run, nil
}

func (s *qfSubmitter) ClaimGate(_ context.Context, req slacksvc.GateClaimRequest) (store.SlackRunMessage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claims = append(s.claims, req)
	return store.SlackRunMessage{}, true, nil
}

func (s *qfSubmitter) SubmitClaimedGate(_ context.Context, req slacksvc.GateSubmitRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submits = append(s.submits, req)
	return nil
}

func (s *qfSubmitter) SettleGateClaim(context.Context, uuid.UUID, uuid.UUID) (store.SlackRunMessage, bool, error) {
	return store.SlackRunMessage{}, false, nil
}

func (s *qfSubmitter) counts() (claims, submits int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.claims), len(s.submits)
}

var _ slacksvc.PlanGateSubmitter = (*qfSubmitter)(nil)

// qfPressPoster is the Slack surface of a press: the same fake workspace, recording the ephemeral
// notices a refused press answers with.
type qfPressPoster struct {
	*qfPoster
	mu         sync.Mutex
	ephemerals []string
}

func (p *qfPressPoster) PostEphemeral(_ context.Context, _, _, text string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ephemerals = append(p.ephemerals, text)
	return nil
}

func (p *qfPressPoster) notices() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.ephemerals)
}

// qfPress is the owner's Slack gate surface.
type qfPress struct {
	fx     *qfFx
	g      *slacksvc.Gatekeeper
	sub    *qfSubmitter
	poster *qfPressPoster
}

func (fx *qfFx) newPress() *qfPress {
	sub := &qfSubmitter{q: fx.q}
	poster := &qfPressPoster{qfPoster: &qfPoster{world: fx.world}}
	logger := slog.New(slog.NewTextHandler(&fx.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &qfPress{fx: fx, g: slacksvc.NewGatekeeper(fx.q, sub, poster, logger), sub: sub, poster: poster}
}

// approve presses Approve on the gate card the owner's DM shows at messageTS.
func (p *qfPress) approve(run uuid.UUID, messageTS string) {
	p.g.HandleBlockAction(context.Background(), slacksvc.BlockAction{
		SlackUserID: p.fx.slackID, ActionID: slacksvc.ActionGateApprove, Value: run.String(),
		ChannelID: p.fx.channel, MessageTS: messageTS,
	})
}

// --- (3a) a partial pair

// TestQuietFlushPartialDecisionPairIsRepostedAsPlanAndCardLiveDB: a flush that posts the plan and then
// fails to post its card leaves the decision pending with no gate on the anchor; the retry pass of a
// later process posts BOTH again, the plan and then the card, and nothing else, and the decision ends
// anchored on the retried card.
func TestQuietFlushPartialDecisionPairIsRepostedAsPlanAndCardLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	g := fx.seedGate(2, base.Add(-time.Hour))

	p1 := fx.start(func(p *qfProc) {
		p.poster.onBlocks = func(c qfCall) error {
			if c.fallback == qfCardFallback {
				return errors.New("channel_not_found")
			}
			return nil
		}
	})
	fx.waitSend(0, "posted")
	p1.stop()
	if got, want := fx.dmSequence(0), []string{"blocks:" + qfPlanFallback, "blocks:" + qfCardFallback + " (failed)", "scheduled:While you were away"}; !slices.Equal(got, want) {
		t.Fatalf("calls to the owner's DM = %v, want the plan, the failed card, then the summary: %v", got, want)
	}
	if it := fx.item(g.decision); it.State.String != "pending" || it.Consumed || it.Attempts != 1 || !it.LastFailed.Valid {
		t.Fatalf("after the partial pair the decision row is %+v, want pending with one failure recorded", it)
	}
	if ts, _, _ := fx.anchor(g.run); ts.Valid {
		t.Fatalf("the anchor shows a gate card %q although the card post failed", ts.String)
	}
	made := len(fx.world.to(fx.channel))

	// The failure's backoff is wall time: age it, then a restarted process runs the retry pass.
	cliMustExec(t, fx.pool, `UPDATE slack_deferred_items SET last_failed_at = now() - interval '10 minutes' WHERE id = $1`, g.decision)
	p2 := fx.start()
	fx.waitFor("the retry to anchor the card", func() bool { return fx.item(g.decision).State.String == "anchored" })
	p2.waitTick()

	if got, want := fx.dmSequence(made), []string{"blocks:" + qfPlanFallback, "blocks:" + qfCardFallback}; !slices.Equal(got, want) {
		t.Fatalf("after the failure the retry made the calls %v, want both the plan and its card again: %v", got, want)
	}
	retried := fx.world.to(fx.channel)[made+1]
	if retried.err != nil || retried.thread != "1.root" {
		t.Fatalf("the retried card is %+v, want an accepted post in the run's thread", retried)
	}
	if ts, state, revision := fx.anchor(g.run); ts.String != retried.ts || state.String != "open" || revision.Int64 != 2 {
		t.Fatalf("the anchor shows gate %q %q revision %v, want the retried card %q open at revision 2", ts.String, state.String, revision, retried.ts)
	}
	if it := fx.item(g.decision); it.State.String != "anchored" || !it.Consumed {
		t.Fatalf("the decision row is %+v, want anchored and consumed", it)
	}
}

// --- (3b) acceptance before the anchor write

// TestQuietFlushCardAcceptedBeforeTheAnchorWriteIsRepostedAndOnlyTheAnchoredCardActsLiveDB: Slack
// accepts the gate card and the process dies before the anchor write commits (its pool is closed from
// the poster, right after the acceptance). The decision is still pending and the anchor shows no card;
// a restarted process re-posts the pair and anchors the new card once. A press on the stranded card
// (it is the card of the same revision, but the anchor never named it) is refused with no claim and no
// verdict written; the press on the anchored card submits once.
func TestQuietFlushCardAcceptedBeforeTheAnchorWriteIsRepostedAndOnlyTheAnchoredCardActsLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	g := fx.seedGate(2, base.Add(-time.Hour))

	var once sync.Once
	p1 := fx.start(func(p *qfProc) {
		p.poster.onBlocks = func(c qfCall) error {
			if c.fallback == qfCardFallback {
				once.Do(p.crash) // the card is accepted below; the process never learns it, the anchor write fails
			}
			return nil
		}
	})
	fx.waitFor("the plan and the accepted card", func() bool { return len(fx.world.to(fx.channel)) == 2 })
	p1.stop()

	if got, want := fx.dmSequence(0), []string{"blocks:" + qfPlanFallback, "blocks:" + qfCardFallback}; !slices.Equal(got, want) {
		t.Fatalf("calls to the owner's DM = %v, want the plan and the card: %v", got, want)
	}
	stranded := fx.world.to(fx.channel)[1]
	if stranded.err != nil || stranded.ts == "" {
		t.Fatalf("the first card was not accepted: %+v", stranded)
	}
	if ts, _, _ := fx.anchor(g.run); ts.Valid {
		t.Fatalf("the anchor shows %q: the anchor write committed although the process died before it", ts.String)
	}
	if it := fx.item(g.decision); it.State.String != "pending" || it.Consumed {
		t.Fatalf("after the crash the decision row is %+v, want pending", it)
	}
	if s := fx.sends(); len(s) != 0 {
		t.Fatalf("a claim exists after the crash: %+v", s)
	}
	made := len(fx.world.to(fx.channel))

	p2 := fx.start()
	fx.waitFor("the restarted process to anchor the card", func() bool { return fx.item(g.decision).State.String == "anchored" })
	p2.waitTick()

	var blocks []string
	for _, c := range fx.world.to(fx.channel)[made:] {
		if c.method == "blocks" {
			blocks = append(blocks, c.fallback)
		}
	}
	if want := []string{qfPlanFallback, qfCardFallback}; !slices.Equal(blocks, want) {
		t.Fatalf("the restarted process posted the gate calls %v, want the plan and its card again: %v", blocks, want)
	}
	cards := fx.cardCalls()
	if len(cards) != 2 || cards[0].ts != stranded.ts || cards[1].ts == stranded.ts {
		t.Fatalf("cards posted = %+v, want the stranded one and one new one", cards)
	}
	anchored := cards[1].ts
	if ts, state, revision := fx.anchor(g.run); ts.String != anchored || state.String != "open" || revision.Int64 != 2 {
		t.Fatalf("the anchor shows gate %q %q revision %v, want the re-posted card %q open at revision 2", ts.String, state.String, revision, anchored)
	}
	if it := fx.item(g.decision); it.State.String != "anchored" || !it.Consumed {
		t.Fatalf("the decision row is %+v, want anchored and consumed", it)
	}
	var anchoredRows int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND class = 'decision' AND decision_state = 'anchored'`, fx.owner).Scan(&anchoredRows); err != nil || anchoredRows != 1 {
		t.Fatalf("anchored decision rows = %d, %v, want exactly one", anchoredRows, err)
	}

	// The press on the stranded card: the anchor names another card, so the press is refused.
	press := fx.newPress()
	press.approve(g.run, stranded.ts)
	if claims, submits := press.sub.counts(); claims != 0 || submits != 0 {
		t.Fatalf("the press on the stranded card claimed %d and wrote %d verdicts, want none", claims, submits)
	}
	if got := press.poster.notices(); len(got) != 1 || !strings.Contains(got[0], "superseded") {
		t.Fatalf("the press on the stranded card was answered with %q, want one superseded notice", got)
	}

	// The press on the anchored card submits once, for this run, this owner, this card and revision.
	press.approve(g.run, anchored)
	claims, submits := press.sub.counts()
	if claims != 1 || submits != 1 {
		t.Fatalf("the press on the anchored card claimed %d and wrote %d verdicts, want one of each", claims, submits)
	}
	got := press.sub.submits[0]
	if got.RunID != g.run || got.UserID != fx.owner || got.Kind != slacksvc.GateClaimApprove || got.GateTS != anchored || got.GateRevision != 2 || got.ChannelID != fx.channel {
		t.Fatalf("the verdict write is %+v, want an approval of run %s by %s on card %q at revision 2", got, g.run, fx.owner, anchored)
	}
	if n := press.poster.notices(); len(n) != 1 {
		t.Fatalf("a press on the anchored card was refused: %q", n)
	}
}

// --- (4a) an exhausted batch waits for the next window's slot

// TestQuietFlushExhaustedBatchWaitsForTheNextWindowSlotLiveDB: a summary whose three attempts all
// failed definitively is final for its slot: a restarted process does not claim the slot again and
// posts nothing. A row deferred in the next window gives a new slot, whose summary carries the
// exhausted batch's row too, once; the exhausted slot stays at three attempts.
func TestQuietFlushExhaustedBatchWaitsForTheNextWindowSlotLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	a := fx.deferRow("quiet", qfKindA, base.Add(-3*time.Hour))
	exhausted := qfSlot(base.Add(-3 * time.Hour))

	// One process is one tick, so each attempt is a new process (new boot id, new pool).
	for attempt := int32(1); attempt <= 3; attempt++ {
		p := fx.start(func(p *qfProc) {
			p.poster.onScheduled = func(int) error {
				return &slacksvc.SendError{Outcome: slacksvc.SendDefinite, Err: errors.New("channel_not_found")}
			}
		})
		fx.waitFor(fmt.Sprintf("attempt %d to fail definitively", attempt), func() bool {
			s := fx.sends()
			return len(s) == 1 && s[0].State == "failed_definite" && s[0].Attempts == attempt
		})
		p.stop()
	}
	if s := fx.onlySend(); s.Slot != exhausted || s.State != "failed_definite" || s.Attempts != 3 {
		t.Fatalf("after three failed attempts the claim is %+v, want failed_definite at attempt 3 in slot %s", s, exhausted)
	}
	if it := fx.item(a); it.Claim.Valid || it.Consumed || it.Attempts != 3 {
		t.Fatalf("row a after three failed attempts is %+v, want released, unconsumed, three failures stamped", it)
	}
	if n := len(fx.world.to(fx.channel)); n != 3 {
		t.Fatalf("calls to the owner's DM = %d, want the three failed attempts", n)
	}

	// A restart with nothing new: the final slot is not selected and nothing is posted.
	idle := fx.start()
	idle.waitTick()
	if idle.st.selectedOwner(fx.owner) {
		t.Fatal("an exhausted slot was selected for a flush")
	}
	if n := len(fx.world.to(fx.channel)); n != 3 {
		t.Fatalf("calls to the owner's DM = %d after the restart, want still the three failed attempts", n)
	}
	if s := fx.onlySend(); s.State != "failed_definite" || s.Attempts != 3 {
		t.Fatalf("the exhausted claim changed: %+v", s)
	}
	idle.stop()

	// The next window ends with its own row: its slot carries both rows, in one summary.
	b := fx.deferRow("quiet", qfKindB, base.Add(-time.Hour))
	fx.start()
	second := fx.waitSend(1, "posted")
	sends := fx.sends()
	if sends[0].State != "failed_definite" || sends[0].Attempts != 3 || sends[0].Slot != exhausted {
		t.Fatalf("the exhausted slot changed to %+v", sends[0])
	}
	if second.Slot != qfSlot(base.Add(-time.Hour)) || second.Attempts != 1 || second.ID == sends[0].ID {
		t.Fatalf("the next window's claim is %+v, want a new slot %s at attempt 1", second, qfSlot(base.Add(-time.Hour)))
	}
	posted := fx.summaries(fx.channel)
	if len(posted) != 4 || len(fx.world.to(fx.channel)) != 4 {
		t.Fatalf("calls to the owner's DM = %+v, want the three failed attempts and one summary", fx.world.to(fx.channel))
	}
	for i, c := range posted[:3] {
		if c.err == nil {
			t.Fatalf("call %d of the exhausted batch was accepted: %+v", i, c)
		}
	}
	if posted[3].err != nil {
		t.Fatalf("the next window's summary failed: %+v", posted[3])
	}
	qfWantLines(t, posted[3], []string{qfLabelA, qfLabelB}, nil)
	fx.consumedBy("row a of the exhausted batch", a, second.ID)
	fx.consumedBy("row b of the next window", b, second.ID)
}

// --- (4b) a window that holds only a decision

// TestQuietFlushDecisionOnlyWindowAnchoredBeforeSelectionIsSummarizedLiveDB: a window whose only
// content is a decision whose card was anchored before the scheduler selected the owner still gets its
// summary, and so does one whose first flush died after the claim and is run by a process that starts
// more than 48 hours later, and one that starts after the retention age of consumed rows (the anchored
// row is consumed, but its summary is still owed, so retention keeps it). The line carries the card's
// link and never claims the decision still waits.
func TestQuietFlushDecisionOnlyWindowAnchoredBeforeSelectionIsSummarizedLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name      string
		crash     bool
		laterHour int // how long after the window the next process starts (0: the first process posts)
	}{
		{"first process posts", false, 0},
		{"restart 60 hours later after a crash", true, 60},
		{"restart 8 days later after a crash", true, 8 * 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newQfFx(t)
			base := fx.dbNow()
			g := fx.seedGate(2, base.Add(-time.Hour))
			// The card is on the anchor before any selection (a recovery or the retry posted it), and
			// the row is anchored: no pending decision and no notification row is left in the window.
			cliMustExec(t, fx.pool, `UPDATE slack_run_messages SET gate_ts = '1.card', gate_state = 'open', gate_generation = 1, gate_revision = 2 WHERE run_id = $1`, g.run)
			marked, err := fx.q.MarkSlackDecisionAnchored(context.Background(), store.MarkSlackDecisionAnchoredParams{
				UserID: fx.owner, ItemKey: fmt.Sprintf("gate:%s:%d", g.run, 2), RunID: g.run, GateRevision: pgtype.Int8{Int64: 2, Valid: true},
			})
			if err != nil || marked != 1 {
				t.Fatalf("anchor the decision: %d rows, %v", marked, err)
			}
			if it := fx.item(g.decision); it.State.String != "anchored" || !it.Consumed || it.Summarized.Valid {
				t.Fatalf("the decision row is %+v, want anchored, consumed and not yet summarized", it)
			}

			var first *qfProc
			if tc.crash {
				crashed := make(chan struct{})
				var once sync.Once
				first = fx.start(func(p *qfProc) {
					p.st.beforeStart = func() {
						once.Do(func() {
							p.crash() // the claim has committed; the send never starts
							close(crashed)
						})
					}
				})
				select {
				case <-crashed:
				case <-time.After(20 * time.Second):
					t.Fatal("the first process never reached the send")
				}
				first.stop()
				claim := fx.onlySend()
				if claim.State != "claimed" || claim.Attempts != 1 {
					t.Fatalf("after the crash the claim is %+v, want claimed at attempt 1", claim)
				}
				if n := len(fx.world.to(fx.channel)); n != 0 {
					t.Fatalf("%d calls were made before the crash", n)
				}
				// Time passes: everything the window recorded is older by the downtime, so the slot
				// (the latest window end) and the claim's own slot move by exactly as much.
				hours := tc.laterHour
				cliMustExec(t, fx.pool, fmt.Sprintf(`UPDATE slack_deferred_items SET created_at = created_at - interval '%[1]d hours', window_end = window_end - interval '%[1]d hours',
					consumed_at = consumed_at - interval '%[1]d hours', checked_at = checked_at - interval '%[1]d hours' WHERE id = $1`, hours), g.decision)
				cliMustExec(t, fx.pool, fmt.Sprintf(`UPDATE slack_scheduled_sends SET slot = $2, claimed_at = claimed_at - interval '%d hours' WHERE id = $1`, hours),
					claim.ID, qfSlot(base.Add(-time.Hour-time.Duration(hours)*time.Hour)))
			}

			p := fx.start()
			sent := fx.waitSend(0, "posted")
			p.waitTick()
			wantAttempts := int32(1)
			if tc.crash {
				wantAttempts = 2
			}
			if sent.Attempts != wantAttempts {
				t.Fatalf("the claim is %+v, want it posted at attempt %d", sent, wantAttempts)
			}
			if got := fx.owned(sent.ID); len(got) != 0 {
				t.Fatalf("the claim owns %v although no row but the decision is in the window", got)
			}
			summaries := fx.summaries(fx.channel)
			if len(summaries) != 1 || len(fx.world.to(fx.channel)) != 1 {
				t.Fatalf("calls to the owner's DM = %+v, want exactly the summary: the card is on the anchor already", fx.world.to(fx.channel))
			}
			qfWantLines(t, summaries[0], []string{"Plan ready", "g/r#42", "Cache the plan"}, []string{"waiting"})
			if it := fx.item(g.decision); it.State.String != "anchored" || !it.Summarized.Valid {
				t.Fatalf("the decision row is %+v, want anchored and summarized", it)
			}
			if s := fx.onlySend(); s.ID != sent.ID {
				t.Fatalf("a second claim appeared: %+v", fx.sends())
			}
		})
	}
}
