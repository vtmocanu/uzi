package workersvc

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4847 m4 live-DB coverage of the Slack plan-gate claim seam: the transactional verdict path
// (Precondition + ClientRef), the commit-boundary rule, the client_ref unique-violation answer and
// ReconcileSlackGateClaim. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres
// (./e2e/run-store-it.sh); a package that prints ok with PASS=0 is INVALID, not green.

// gcAnchor seeds the run's Slack anchor with a gate card.
func (f *gateFix) gcAnchor(run uuid.UUID, ts, state string, rev int64, gen int32) {
	f.t.Helper()
	if _, err := f.q.InsertSlackRunAnchor(f.ctx, store.InsertSlackRunAnchorParams{RunID: run, ChannelID: "D-" + run.String(), RootTs: "root-" + run.String()}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.q.SetSlackRunGateGenUnclaimed(f.ctx, store.SetSlackRunGateGenUnclaimedParams{
		RunID: run, ChannelID: "D-" + run.String(), RootTs: "root-" + run.String(), GateTs: pgtype.Text{String: ts, Valid: true}, GateState: pgtype.Text{String: state, Valid: true},
		GateGeneration: pgtype.Int4{Int32: gen, Valid: true}, GateRevision: pgtype.Int8{Int64: rev, Valid: rev > 0},
	}); err != nil {
		f.t.Fatal(err)
	}
}

// gcClaim claims the card and returns the claim id.
func (f *gateFix) gcClaim(run uuid.UUID, ts string, rev int64, kind string, allowed ...string) uuid.UUID {
	f.t.Helper()
	claim := uuid.New()
	if _, err := f.q.ClaimSlackRunGate(f.ctx, store.ClaimSlackRunGateParams{
		Kind: kind, ClaimID: claim, RunID: run, GateTs: ts, GateRevision: rev, Allowed: allowed,
		// The coordinates gcAnchor seeds: the claim is fenced to the caller's anchor (PRD #4845).
		ChannelID: "D-" + run.String(), RootTs: "root-" + run.String(),
	}); err != nil {
		f.t.Fatalf("claim: %v", err)
	}
	return claim
}

// gcSubmit is the Slack claimed write for a verdict kind.
func (f *gateFix) gcSubmit(run uuid.UUID, kind string, claim uuid.UUID, ts string, rev int64) (SubmitInputResult, error) {
	f.t.Helper()
	var sel *AgentSelection
	if kind == "approve_plan" {
		sel = &AgentSelection{Source: AgentSourceOwn, Exclusions: []string{}}
	}
	// The coordinates gcAnchor seeds, so a deleted anchor is still addressed.
	return f.svc.SubmitInputWithOptions(f.ctx, f.userID, run, kind, "because", sel, SubmitInputOptions{
		ExpectedGateRevision: &rev, Precondition: SlackGatePrecondition("D-"+run.String(), "root-"+run.String(), ts, rev, claim),
		PostWrite: SlackGatePostWrite(claim), ClientRef: claim,
	})
}

func (f *gateFix) gcAnchorRow(run uuid.UUID) store.SlackRunMessage {
	f.t.Helper()
	m, err := f.q.GetSlackRunMessage(f.ctx, run)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// gcInputs returns the run's input rows as kind -> client_ref list (zero uuid = NULL).
func (f *gateFix) gcInputs(run uuid.UUID) map[string][]uuid.UUID {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT kind, client_ref FROM run_user_inputs WHERE run_id = $1 ORDER BY id`, run)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]uuid.UUID{}
	for rows.Next() {
		var kind string
		var ref *uuid.UUID
		if err := rows.Scan(&kind, &ref); err != nil {
			f.t.Fatal(err)
		}
		id := uuid.Nil
		if ref != nil {
			id = *ref
		}
		out[kind] = append(out[kind], id)
	}
	return out
}

func (f *gateFix) gcBackdate(run uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE slack_run_messages SET gate_claimed_at = now() - interval '31 seconds' WHERE run_id = $1`, run)
}

type gateBcast struct {
	mu     sync.Mutex
	states []string
}

func (b *gateBcast) PublishMessage(uuid.UUID, int32, string, string, string, string, []byte, time.Time) {
}
func (b *gateBcast) PublishState(_ uuid.UUID, s string) {
	b.mu.Lock()
	b.states = append(b.states, s)
	b.mu.Unlock()
}
func (b *gateBcast) PublishHealth(uuid.UUID, string, string, bool) {}
func (b *gateBcast) PublishInput(uuid.UUID)                        {}
func (b *gateBcast) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.states...)
}

func TestGateClaimClientRefAndPreconditionLiveDB(t *testing.T) {
	f := newGateFix(t, 3)

	for _, kind := range []string{"approve_plan", "reject_plan", "revise_plan"} {
		t.Run(kind+" writes client_ref in the verdict row", func(t *testing.T) {
			f.liveWorker()
			run := f.gatedRun()
			f.gcAnchor(run, "g1", "open", 1, 1)
			claim := f.gcClaim(run, "g1", 1, "approve", "open")
			res, err := f.gcSubmit(run, kind, claim, "g1", 1)
			if err != nil || res.AlreadyLanded {
				t.Fatalf("submit = %+v, %v", res, err)
			}
			if got := f.gcInputs(run); len(got) != 1 || len(got[kind]) != 1 || got[kind][0] != claim {
				t.Fatalf("inputs = %v, want one %s row with client_ref %s", got, kind, claim)
			}
		})
		t.Run(kind+" refused by a lost claim leaves nothing", func(t *testing.T) {
			f.liveWorker()
			run := f.gatedRun()
			f.gcAnchor(run, "g1", "open", 1, 1)
			f.gcClaim(run, "g1", 1, "approve", "open")
			_, err := f.gcSubmit(run, kind, uuid.New(), "g1", 1) // another writer's claim id
			if !errors.Is(err, ErrGateClaimLost) {
				t.Fatalf("submit with a foreign claim id = %v, want ErrGateClaimLost", err)
			}
			if got := f.gcInputs(run); len(got) != 0 {
				t.Fatalf("a refused write left inputs %v", got)
			}
			if r := f.row(run); r.status != "awaiting_approval" {
				t.Fatalf("run = %+v", r)
			}
			var stop *string
			if err := f.pool.QueryRow(f.ctx, `SELECT stop_kind FROM runs WHERE id = $1`, run).Scan(&stop); err != nil || stop != nil {
				t.Fatalf("stop_kind = %v (%v), want untouched", stop, err)
			}
			var revises int
			if err := f.pool.QueryRow(f.ctx, `SELECT revise_count FROM runs WHERE id = $1`, run).Scan(&revises); err != nil || revises != 0 {
				t.Fatalf("revise_count = %d (%v), want 0", revises, err)
			}
		})
	}

	t.Run("a Precondition-bearing reject never takes the autocommit path", func(t *testing.T) {
		f.staleWorker() // server-side reject branch
		run := f.gatedRun()
		f.gcAnchor(run, "g1", "open", 1, 1)
		f.gcClaim(run, "g1", 1, "reject", "open")
		if _, err := f.gcSubmit(run, "reject_plan", uuid.New(), "g1", 1); !errors.Is(err, ErrGateClaimLost) {
			t.Fatalf("refused server-side reject = %v", err)
		}
		if r := f.row(run); r.status != "awaiting_approval" {
			t.Fatalf("a refused precondition still rejected the run: %+v", r)
		}
	})

	t.Run("a server-side reject with a claim fails the run and writes no input", func(t *testing.T) {
		f.staleWorker()
		run := f.gatedRun()
		f.gcAnchor(run, "g1", "open", 1, 1)
		claim := f.gcClaim(run, "g1", 1, "reject", "open")
		res, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1)
		if err != nil || !res.ServerSide {
			t.Fatalf("server-side reject = %+v, %v", res, err)
		}
		if r := f.row(run); r.status != "failed" {
			t.Fatalf("run = %+v, want failed", r)
		}
		if got := f.gcInputs(run); len(got) != 0 {
			t.Fatalf("a server-side reject wrote inputs %v", got)
		}
	})

	t.Run("run and anchor mismatches are refused", func(t *testing.T) {
		f.liveWorker()
		run := f.gatedRun()
		f.gcAnchor(run, "g1", "open", 1, 1)
		claim := f.gcClaim(run, "g1", 1, "reject", "open")
		var mismatch *GateRevisionMismatchError
		if _, err := f.gcSubmit(run, "reject_plan", claim, "g1", 2); !errors.As(err, &mismatch) {
			t.Fatalf("revision 2 against a revision-1 gate = %v", err)
		}
		if _, err := f.gcSubmit(run, "reject_plan", claim, "g-other", 1); !errors.Is(err, ErrGateClaimLost) {
			t.Fatalf("another gate_ts = %v", err)
		}
		f.exec(`UPDATE slack_run_messages SET gate_state = 'open', gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL WHERE run_id = $1`, run)
		if _, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1); !errors.Is(err, ErrGateClaimLost) {
			t.Fatalf("a restored (not submitting) anchor = %v", err)
		}
		f.exec(`DELETE FROM slack_run_messages WHERE run_id = $1`, run)
		if _, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1); !errors.Is(err, ErrGateClaimLost) {
			t.Fatalf("no anchor = %v", err)
		}
		if got := f.gcInputs(run); len(got) != 0 {
			t.Fatalf("refusals left inputs %v", got)
		}
	})

	t.Run("a legacy NULL-revision anchor claims at 0 only while the run is at revision 0", func(t *testing.T) {
		f.liveWorker()
		run := f.newRun("issue")
		f.exec(`UPDATE runs SET status = 'awaiting_approval', gate_revision = 0 WHERE id = $1`, run)
		f.gcAnchor(run, "g1", "open", 0, 1)
		claim := f.gcClaim(run, "g1", 0, "reject", "open")
		if _, err := f.gcSubmit(run, "reject_plan", claim, "g1", 0); err != nil {
			t.Fatalf("revision-0 claim on a revision-0 run: %v", err)
		}

		other := f.gatedRun() // run.gate_revision = 1
		f.gcAnchor(other, "g1", "open", 0, 1)
		claim = f.gcClaim(other, "g1", 0, "reject", "open")
		var mismatch *GateRevisionMismatchError
		oa := f.gcAnchorRow(other)
		if _, err := f.svc.SubmitInputWithOptions(f.ctx, f.userID, other, "reject_plan", "x", nil, SubmitInputOptions{
			Precondition: SlackGatePrecondition(oa.ChannelID, oa.RootTs, "g1", 0, claim), ClientRef: claim,
		}); !errors.As(err, &mismatch) {
			t.Fatalf("legacy anchor on a revision-1 run = %v, want a revision mismatch", err)
		}
		if got := f.gcInputs(other); len(got) != 0 {
			t.Fatalf("refusal left inputs %v", got)
		}
	})

	t.Run("a non-gate kind is not applicable", func(t *testing.T) {
		run := f.gatedRun()
		_, err := f.svc.SubmitInputWithOptions(f.ctx, f.userID, run, "follow_up", "x", nil, SubmitInputOptions{ClientRef: uuid.New()})
		if !errors.Is(err, ErrGateClaimNotApplicable) {
			t.Fatalf("follow_up with a client ref = %v", err)
		}
	})
}

// A second attempt with the same claim id (after an uncertain first one) hits the client_ref
// unique index; it is answered from a new transaction as the landed verdict, writing nothing.
func TestGateClaimUniqueClientRefReturnsLandedLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	for _, kind := range []string{"approve_plan", "reject_plan", "revise_plan"} {
		t.Run(kind, func(t *testing.T) {
			f.liveWorker()
			run := f.gatedRun()
			f.gcAnchor(run, "g1", "open", 1, 1)
			claim := f.gcClaim(run, "g1", 1, "approve", "open")
			if _, err := f.gcSubmit(run, kind, claim, "g1", 1); err != nil {
				t.Fatal(err)
			}
			var landedID int64
			if err := f.pool.QueryRow(f.ctx, `SELECT id FROM run_user_inputs WHERE run_id = $1 AND client_ref = $2`, run, claim).Scan(&landedID); err != nil {
				t.Fatal(err)
			}
			second, err := f.gcSubmit(run, kind, claim, "g1", 1)
			if err != nil {
				t.Fatalf("replay with the same claim id = %v, want success", err)
			}
			if !second.AlreadyLanded || second.ID != landedID {
				t.Fatalf("replay = %+v, want AlreadyLanded naming input %d", second, landedID)
			}
			if got := f.gcInputs(run); len(got[kind]) != 1 {
				t.Fatalf("inputs = %v, want exactly one", got)
			}
			if kind == "revise_plan" {
				var n int
				if err := f.pool.QueryRow(f.ctx, `SELECT revise_count FROM runs WHERE id = $1`, run).Scan(&n); err != nil || n != 1 {
					t.Fatalf("revise_count = %d (%v) after a replayed revise, want 1", n, err)
				}
			}
		})
	}
}

func TestGateClaimEveryCommitErrorIsUncertainLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	causes := map[string]error{
		"rollback sentinel": pgx.ErrTxCommitRollback,
		"pg error":          &pgconn.PgError{Code: "40001", Message: "serialization failure"},
		"plain error":       errors.New("connection reset"),
	}
	for name, cause := range causes {
		for _, c := range []struct {
			kind   string
			server bool
		}{{"approve_plan", false}, {"reject_plan", false}, {"revise_plan", false}, {"reject_plan", true}} {
			label := name + "/" + c.kind
			if c.server {
				label += "/server-side"
			}
			t.Run(label, func(t *testing.T) {
				if c.server {
					f.staleWorker()
				} else {
					f.liveWorker()
				}
				run := f.gatedRun()
				f.gcAnchor(run, "g1", "open", 1, 1)
				claim := f.gcClaim(run, "g1", 1, "approve", "open")
				bc := &gateBcast{}
				f.svc.SetBroadcaster(bc)
				f.svc.SetTxBeginner(failingCommitBeginner{inner: f.pool, err: cause})
				defer func() { f.svc.SetTxBeginner(f.pool); f.svc.SetBroadcaster(nil) }()
				_, err := f.gcSubmit(run, c.kind, claim, "g1", 1)
				if !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, cause) {
					t.Fatalf("commit failure = %v, want ErrCommitUncertain wrapping %v", err, cause)
				}
				if got := bc.seen(); len(got) != 0 {
					t.Fatalf("the server-side fan-out ran although COMMIT failed: %v", got)
				}
				// The wrapper committed for real, so the claim is still correlated with its row
				// (uncertain is not "not recorded").
				if !c.server {
					if got := f.gcInputs(run); len(got[c.kind]) != 1 || got[c.kind][0] != claim {
						t.Fatalf("inputs = %v", got)
					}
					return
				}
				// A server-side reject committed too: its marker is the proof the fan-out is owed.
				// Consume it (the replay a reconcile or the sweep would run) so it leaks into no
				// later sweep.
				f.svc.SetTxBeginner(f.pool)
				var markers int
				if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM run_reject_fanouts WHERE run_id = $1`, run).Scan(&markers); err != nil || markers != 1 {
					t.Fatalf("markers after the uncertain commit = %d (%v), want 1", markers, err)
				}
				if done, err := f.svc.runRejectFanOut(f.ctx, run); !done || err != nil {
					t.Fatalf("replay = (%v, %v), want (true, nil)", done, err)
				}
				if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM run_reject_fanouts WHERE run_id = $1`, run).Scan(&markers); err != nil || markers != 0 {
					t.Fatalf("markers after the replay = %d (%v), want 0", markers, err)
				}
				if got := bc.seen(); len(got) != 1 || got[0] != "failed" {
					t.Fatalf("replay broadcasts = %v, want one failed", got)
				}
			})
		}
	}
}

// scopeSettleCall is one scope-settle statement the fault interceptor saw, with the run status a
// separate connection read at that moment.
type scopeSettleCall struct {
	run         uuid.UUID
	disposition string
	statusSeen  string
}

// The server-side reject's fan-out runs after COMMIT, from its run_reject_fanouts marker (issue
// #4868). A failing scope-settle step never fails the committed reject, sends the one broadcast, and
// keeps the marker; once the fault is gone a replay settles the scope and deletes the marker, with
// no second broadcast.
func TestGateClaimServerSideRejectFanOutRunsAfterCommitLiveDB(t *testing.T) {
	f := newRFFix(t)
	f.staleWorker()
	run := f.gatedRun()
	f.seedScope(run)
	f.gcAnchor(run, "g1", "open", 1, 1)
	claim := f.gcClaim(run, "g1", 1, "reject", "open")

	var mu sync.Mutex
	var calls []scopeSettleCall
	remove := f.icpt.add(&interceptFault{name: "SettleScopeInputDisposition", before: func(ctx context.Context, args []any) error {
		call := scopeSettleCall{}
		for _, a := range args {
			switch v := a.(type) {
			case uuid.UUID:
				call.run = v
			case pgtype.Text:
				call.disposition = v.String
			}
		}
		if err := f.pool.QueryRow(ctx, `SELECT status FROM runs WHERE id = $1`, call.run).Scan(&call.statusSeen); err != nil {
			call.statusSeen = "read error: " + err.Error()
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		return errors.New("scope settle unavailable")
	}})
	res, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1)
	if err != nil || !res.ServerSide {
		t.Fatalf("a failing fan-out step must not fail the committed reject: %+v, %v", res, err)
	}
	if got := f.bc.count(run, "failed"); got != 1 {
		t.Fatalf("fan-out broadcasts = %d, want one failed on the outer service", got)
	}
	if r := f.row(run); r.status != "failed" {
		t.Fatalf("run = %+v", r)
	}
	mu.Lock()
	if len(calls) != 1 || calls[0].run != run || calls[0].disposition != "declined" || calls[0].statusSeen != "failed" {
		t.Fatalf("scope settle must run once after commit with declined: %+v", calls)
	}
	mu.Unlock()
	if m := f.marker(run); !m.exists || !m.broadcast {
		t.Fatalf("marker = %+v, want kept with the broadcast stamped", m)
	}

	remove()
	f.advance(121 * time.Second)
	if done, err := f.svc.runRejectFanOut(f.ctx, run); !done || err != nil {
		t.Fatalf("replay = (%v, %v), want (true, nil)", done, err)
	}
	if d := f.scopeDisposition(run); d == nil || *d != "declined" {
		t.Fatalf("scope after the replay = %v, want declined", d)
	}
	if m := f.marker(run); m.exists {
		t.Fatalf("marker = %+v, want deleted", m)
	}
	if got := f.bc.count(run, "failed"); got != 1 {
		t.Fatalf("broadcasts after the replay = %d, want still 1", got)
	}
}

func TestReconcileSlackGateClaimLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	setup := func(t *testing.T, kind, state string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		f.liveWorker()
		run := f.gatedRun()
		f.gcAnchor(run, "g1", state, 1, 1)
		return run, f.gcClaim(run, "g1", 1, kind, state)
	}
	reconcile := func(t *testing.T, run, claim uuid.UUID) GateReconcileResult {
		t.Helper()
		r, err := f.svc.ReconcileSlackGateClaim(f.ctx, run, claim)
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		return r
	}

	t.Run("found: settled by the input's kind with the decided revision", func(t *testing.T) {
		for kind, in := range map[string]string{"revise": "revise_plan", "reject": "reject_plan", "approve": "approve_plan"} {
			run, claim := setup(t, kind, "open")
			if _, err := f.gcSubmit(run, in, claim, "g1", 1); err != nil {
				t.Fatal(err)
			}
			r := reconcile(t, run, claim)
			if r.Outcome != GateReconcileSettled || r.InputKind != in || r.ClaimKind != kind {
				t.Fatalf("%s: reconcile = %+v", kind, r)
			}
			m := f.gcAnchorRow(run)
			if m.GateTs.Valid || m.GateState.Valid || !m.GateDecidedRevision.Valid || m.GateDecidedRevision.Int64 != 1 || m.GateClaimID.Valid {
				t.Fatalf("%s: anchor = %+v", kind, m)
			}
			if again := reconcile(t, run, claim); again.Outcome != GateReconcileNoClaim {
				t.Fatalf("a settled claim reconciles again as %+v", again)
			}
		}
	})

	t.Run("not found and young: pending, anchor untouched", func(t *testing.T) {
		run, claim := setup(t, "reject", "reject_pending")
		if r := reconcile(t, run, claim); r.Outcome != GateReconcilePending {
			t.Fatalf("reconcile = %+v", r)
		}
		if m := f.gcAnchorRow(run); m.GateState.String != "submitting" || uuid.UUID(m.GateClaimID.Bytes) != claim {
			t.Fatalf("anchor = %+v", m)
		}
	})

	t.Run("not found, old, same revision: restored to the prior state", func(t *testing.T) {
		run, claim := setup(t, "reject", "reject_pending")
		f.gcBackdate(run)
		r := reconcile(t, run, claim)
		if r.Outcome != GateReconcileRestored {
			t.Fatalf("reconcile = %+v", r)
		}
		m := f.gcAnchorRow(run)
		if m.GateState.String != "reject_pending" || m.GateTs.String != "g1" || m.GateClaimID.Valid || m.GateDecidedRevision.Valid {
			t.Fatalf("anchor = %+v", m)
		}
		// The late writer is now refused with no input written.
		if _, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1); !errors.Is(err, ErrGateClaimLost) {
			t.Fatalf("late writer = %v, want ErrGateClaimLost", err)
		}
		if got := f.gcInputs(run); len(got) != 0 {
			t.Fatalf("late writer left inputs %v", got)
		}
	})

	t.Run("an unrelated web input at the same revision never settles the claim", func(t *testing.T) {
		run, claim := setup(t, "revise", "open")
		if _, err := f.submit(run, "revise_plan", nil, SubmitInputOptions{}); err != nil { // web: no client_ref
			t.Fatal(err)
		}
		if r := reconcile(t, run, claim); r.Outcome != GateReconcilePending {
			t.Fatalf("young claim with only a foreign input = %+v, want pending", r)
		}
		f.gcBackdate(run)
		if r := reconcile(t, run, claim); r.Outcome != GateReconcileRestored {
			t.Fatalf("old claim with only a foreign input = %+v, want restored", r)
		}
	})

	t.Run("the gate moved on: cleared without a decided revision", func(t *testing.T) {
		run, claim := setup(t, "approve", "open")
		f.exec(`UPDATE runs SET status = 'running' WHERE id = $1`, run)
		if r := reconcile(t, run, claim); r.Outcome != GateReconcileCleared {
			t.Fatalf("left the gate = %+v", r)
		}
		if m := f.gcAnchorRow(run); m.GateTs.Valid || m.GateState.Valid || m.GateClaimID.Valid || m.GateDecidedRevision.Valid {
			t.Fatalf("anchor = %+v", m)
		}

		run, claim = setup(t, "approve", "open")
		f.exec(`UPDATE runs SET gate_revision = 2 WHERE id = $1`, run)
		if r := reconcile(t, run, claim); r.Outcome != GateReconcileCleared {
			t.Fatalf("a newer revision = %+v", r)
		}
	})

	t.Run("a reject claim on a server-side-rejected run waits for its writer, then is cleared", func(t *testing.T) {
		// A server-side reject writes no input: the run goes failed/plan_rejected at the claimed
		// revision. A young reject claim is left to its own writer (Pending, claim intact); once
		// 30 s old it is cleared as a moved-on gate. The reconciler never settles without a
		// client_ref input, so no decided revision is recorded.
		run, claim := setup(t, "reject", "open")
		f.exec(`UPDATE runs SET status = 'failed', stop_kind = 'plan_rejected', fail_origin = 'plan_rejected' WHERE id = $1`, run)
		if r := reconcile(t, run, claim); r.Outcome != GateReconcilePending {
			t.Fatalf("young reject claim on a plan_rejected run = %+v, want pending", r)
		}
		if m := f.gcAnchorRow(run); m.GateState.String != "submitting" || !m.GateClaimID.Valid || uuid.UUID(m.GateClaimID.Bytes) != claim {
			t.Fatalf("pending left the claim changed: %+v", m)
		}
		f.gcBackdate(run)
		r := reconcile(t, run, claim)
		if r.Outcome != GateReconcileCleared {
			t.Fatalf("old reject claim on a plan_rejected run = %+v, want cleared", r)
		}
		if m := f.gcAnchorRow(run); m.GateTs.Valid || m.GateState.Valid || m.GateClaimID.Valid || m.GateDecidedRevision.Valid {
			t.Fatalf("anchor = %+v, want cleared with no decided revision", m)
		}
		// Other terminal statuses at the claimed revision wait the same way.
		run, claim = setup(t, "reject", "open")
		f.exec(`UPDATE runs SET status = 'cancelled' WHERE id = $1`, run)
		if r := reconcile(t, run, claim); r.Outcome != GateReconcilePending {
			t.Fatalf("young reject claim on a cancelled run = %+v, want pending", r)
		}
		// A terminal run at a later revision is not this claim's gate: cleared at once.
		run, claim = setup(t, "reject", "open")
		f.exec(`UPDATE runs SET status = 'failed', stop_kind = 'plan_rejected', fail_origin = 'plan_rejected', gate_revision = gate_revision + 1 WHERE id = $1`, run)
		if r := reconcile(t, run, claim); r.Outcome != GateReconcileCleared {
			t.Fatalf("plan_rejected at a later revision = %+v, want cleared", r)
		}
		// Only a reject claim waits: an approve claim on a terminal run is cleared at once.
		run, claim = setup(t, "approve", "open")
		f.exec(`UPDATE runs SET status = 'failed', stop_kind = 'plan_rejected', fail_origin = 'plan_rejected' WHERE id = $1`, run)
		if r := reconcile(t, run, claim); r.Outcome != GateReconcileCleared {
			t.Fatalf("approve claim on a plan_rejected run = %+v, want cleared", r)
		}
	})

	t.Run("a stale claimant matches nothing", func(t *testing.T) {
		run, claim := setup(t, "reject", "open")
		if r := reconcile(t, run, uuid.New()); r.Outcome != GateReconcileNoClaim {
			t.Fatalf("foreign claim id = %+v", r)
		}
		if r, err := f.svc.ReconcileSlackGateClaim(f.ctx, uuid.New(), claim); err != nil || r.Outcome != GateReconcileNoClaim {
			t.Fatalf("run without an anchor = %+v, %v", r, err)
		}
		if _, err := f.q.SettleSlackRunGateClaim(f.ctx, store.SettleSlackRunGateClaimParams{RunID: run, ClaimID: uuid.New()}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("settle by a stale id = %v", err)
		}
	})
}

// A write and a reconcile racing on the anchor lock end in exactly one of two outcomes: the
// write committed first and is found (settled), or the reconcile restored first and the late
// writer was refused with no input. No deadlock or lock timeout occurs on either lock order.
func TestGateClaimWriteRacingReconcileLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	for i := range 25 {
		f.liveWorker()
		run := f.gatedRun()
		f.gcAnchor(run, "g1", "open", 1, 1)
		claim := f.gcClaim(run, "g1", 1, "reject", "open")
		f.gcBackdate(run)

		var wg sync.WaitGroup
		var werr, rerr error
		var rres GateReconcileResult
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, werr = f.gcSubmit(run, "reject_plan", claim, "g1", 1)
		}()
		go func() {
			defer wg.Done()
			<-start
			rres, rerr = f.svc.ReconcileSlackGateClaim(f.ctx, run, claim)
		}()
		close(start)
		wg.Wait()

		if rerr != nil {
			t.Fatalf("iteration %d: reconcile = %v", i, rerr)
		}
		inputs := len(f.gcInputs(run)["reject_plan"])
		switch {
		case werr == nil && rres.Outcome == GateReconcileSettled && inputs == 1:
		case errors.Is(werr, ErrGateClaimLost) && rres.Outcome == GateReconcileRestored && inputs == 0:
		case werr == nil && rres.Outcome == GateReconcileNoClaim && inputs == 1:
			// Not reachable (the claim stays until settled), kept explicit so a regression names itself.
			t.Fatalf("iteration %d: write landed but its claim vanished", i)
		default:
			t.Fatalf("iteration %d: write = %v, reconcile = %+v, inputs = %d: not one of the two outcomes", i, werr, rres, inputs)
		}
	}
}

// The answer path takes run then anchor; the reconciler takes the anchor and only reads the run.
func TestGateClaimReconcileVersusAnswerLockOrderLiveDB(t *testing.T) {
	const qid = "q-lock-order"
	for i := range 20 {
		a := newAnswerFix(t, qid)
		a.anchor(t, "D1-"+a.run.String(), "root-"+a.run.String(), "100.2", qid)
		claim := uuid.New()
		a.exec(`UPDATE slack_run_messages SET gate_ts = 'g1', gate_revision = 1, gate_state = 'submitting', gate_claim_kind = 'reject',
		        gate_claim_prior_state = 'open', gate_claimed_at = now() - interval '31 seconds', gate_claim_id = $2 WHERE run_id = $1`, a.run, claim)
		var wg sync.WaitGroup
		var aerr, rerr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, aerr = a.svc.SubmitAnswers(a.ctx, a.userID, a.run, qid, []string{"yes"}, AnswerOptions{
				Mode: AnswerRecordOnly, Precondition: SlackAnswerAnchorPrecondition("D1-"+a.run.String(), "root-"+a.run.String(), "100.2", qid, ""),
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, rerr = a.svc.ReconcileSlackGateClaim(a.ctx, a.run, claim)
		}()
		close(start)
		wg.Wait()
		for _, err := range []error{aerr, rerr} {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "55P03" || pgErr.Code == "57014") {
				t.Fatalf("iteration %d: lock-order failure %v (answer=%v reconcile=%v)", i, pgErr, aerr, rerr)
			}
		}
		if aerr != nil || rerr != nil {
			t.Fatalf("iteration %d: answer = %v, reconcile = %v", i, aerr, rerr)
		}
	}
}

// A cross_check run has no Slack gate: the claimed write path refuses it with ErrRunNotFound for
// every verdict kind and writes nothing (PRD #4847 m4). The web path is deliberately not asserted.
func TestGateClaimRefusesCrossCheckRunLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	for _, kind := range []string{"approve_plan", "reject_plan", "revise_plan"} {
		t.Run(kind, func(t *testing.T) {
			f.liveWorker()
			parent := f.gatedRun()
			run := f.gatedRun()
			f.gcAnchor(run, "g1", "open", 1, 1)
			claim := f.gcClaim(run, "g1", 1, "approve", "open")
			// Re-shape the gated run into a cross_check child (runs_kind_shape).
			f.exec(`UPDATE runs SET kind='cross_check', issue_iid=NULL, target_run_id=$2, harness='codex',
			        report_only=true, budget_wall_seconds=60 WHERE id=$1`, run, parent)
			before := f.row(run)
			_, err := f.gcSubmit(run, kind, claim, "g1", 1)
			if !errors.Is(err, ErrRunNotFound) {
				t.Fatalf("claimed %s on a cross_check run = %v, want ErrRunNotFound", kind, err)
			}
			if got := f.gcInputs(run); len(got) != 0 {
				t.Fatalf("refused write left inputs %v", got)
			}
			if after := f.row(run); after.status != before.status || after.revision != before.revision || string(after.digest) != string(before.digest) ||
				after.refusals != before.refusals || after.generation != before.generation {
				t.Fatalf("run changed: status %s->%s revision %d->%d", before.status, after.status, before.revision, after.revision)
			}
			var revises int
			if err := f.pool.QueryRow(f.ctx, `SELECT revise_count FROM runs WHERE id = $1`, run).Scan(&revises); err != nil || revises != 0 {
				t.Fatalf("revise_count = %d (%v), want 0", revises, err)
			}
		})
	}
}

// The precondition binds the anchor's channel and root message too: a claim written against
// another channel or root is refused under the lock with no input written.
func TestGateClaimPreconditionBindsAnchorCoordinatesLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	for name, coords := range map[string][2]string{
		"channel mismatch": {"D-other", ""},
		"root mismatch":    {"", "root-other"},
	} {
		t.Run(name, func(t *testing.T) {
			run := f.gatedRun()
			f.gcAnchor(run, "g1", "open", 1, 1)
			claim := f.gcClaim(run, "g1", 1, "reject", "open")
			a := f.gcAnchorRow(run)
			ch, root := a.ChannelID, a.RootTs
			if coords[0] != "" {
				ch = coords[0]
			}
			if coords[1] != "" {
				root = coords[1]
			}
			rev := int64(1)
			_, err := f.svc.SubmitInputWithOptions(f.ctx, f.userID, run, "reject_plan", "x", nil, SubmitInputOptions{
				ExpectedGateRevision: &rev, Precondition: SlackGatePrecondition(ch, root, "g1", 1, claim), ClientRef: claim,
			})
			if !errors.Is(err, ErrGateClaimLost) {
				t.Fatalf("err = %v, want ErrGateClaimLost", err)
			}
			if got := f.gcInputs(run); len(got) != 0 {
				t.Fatalf("refusal left inputs %v", got)
			}
			if m := f.gcAnchorRow(run); m.GateState.String != "submitting" {
				t.Fatalf("anchor = %+v, want the claim untouched", m)
			}
			// The matching coordinates land.
			if _, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1); err != nil {
				t.Fatalf("matching coordinates: %v", err)
			}
		})
	}
}
