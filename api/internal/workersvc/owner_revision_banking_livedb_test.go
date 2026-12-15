package workersvc

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5155 live-DB regression: an owner-revision gate interval is banked into
// budget_paused_seconds by the statement that ends it, so the run's server wall clock
// does not charge the owner's think time or the revision turn.
//
// SetRunAwaitingApproval and SetRunAwaitingInput credit the interval they leave, in the same
// UPDATE that restarts status_since, and only when the row they read was awaiting_approval or
// awaiting_input. Planning, automatic revisions and a reclaim presentation (running or claimed)
// bank nothing. Every expected value below is derived from the persisted timestamps
// (status_since, updated_at) in integer microseconds and rounded half away from zero in Go, never
// from a sleep or a timing tolerance.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.

// obStarted is the explicit started_at of every fixture run, so the wall-deadline probes are
// relative to it and never to the test clock.
var obStarted = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

// obInitialPaused is B_0, the budget_paused_seconds every fixture run starts with, so the model's
// constant term is exercised.
const obInitialPaused int32 = 7

// obRaceGap is how long the writer that commits second begins after the paused one: at least 2.5 s,
// so the earlier transaction's now() is clearly older than the later one's.
const obRaceGap = 2600 * time.Millisecond

const obQuestion = "question-5155"

// obRow is the part of the run row the banking contract is about.
type obRow struct {
	status   string
	question *string
	since    time.Time // runs.status_since
	updated  time.Time // runs.updated_at, the writing statement's own now()
	paused   int32     // runs.budget_paused_seconds
	gate     int64     // runs.gate_revision
}

// equal compares every field by value (the question is a pointer, the times need Equal).
func (a obRow) equal(b obRow) bool {
	sameQuestion := (a.question == nil) == (b.question == nil) && (a.question == nil || *a.question == *b.question)
	return a.status == b.status && sameQuestion && a.since.Equal(b.since) && a.updated.Equal(b.updated) && a.paused == b.paused && a.gate == b.gate
}

func (f *gateFix) obRead(t *testing.T, id uuid.UUID) obRow {
	t.Helper()
	var r obRow
	if err := f.pool.QueryRow(f.ctx, `SELECT status, open_question_id, status_since, updated_at, budget_paused_seconds, gate_revision
	      FROM runs WHERE id = $1`, id).Scan(&r.status, &r.question, &r.since, &r.updated, &r.paused, &r.gate); err != nil {
		t.Fatalf("read run: %v", err)
	}
	return r
}

// obBackdate moves the gate boundary secs into the past (fractions allowed).
func (f *gateFix) obBackdate(t *testing.T, id uuid.UUID, secs float64) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, `UPDATE runs SET status_since = now() - make_interval(secs => $2::float8) WHERE id = $1`, id, secs); err != nil {
		t.Fatalf("backdate: %v", err)
	}
}

// obNewRun is a run at `running` (initial planning) with an explicit started_at and B_0.
func (f *gateFix) obNewRun(t *testing.T, mode string) uuid.UUID {
	t.Helper()
	id := f.newRun("issue")
	switch mode {
	case "plain":
	case "gated":
		f.exec(`UPDATE runs SET plan_cross_check_gated = true WHERE id = $1`, id)
	default:
		t.Fatalf("unknown mode %q", mode)
	}
	f.exec(`UPDATE runs SET started_at = $2, budget_paused_seconds = $3 WHERE id = $1`, id, obStarted, obInitialPaused)
	f.liveWorker()
	return id
}

func obGateReq(gen int64, pid uuid.UUID, plan string) StateRequest {
	req := gateReq(i64(gen), &pid)
	req.PlanMd = &plan
	return req
}

// obRevision turns a presentation into the lead's re-presentation of an owner revision.
func obRevision(req StateRequest, expectedGate, input int64) StateRequest {
	req.ExpectedGateRevision = i64(expectedGate)
	req.RevisionInputID = &input
	return req
}

func (f *gateFix) obReport(t *testing.T, id uuid.UUID, req StateRequest) store.Run {
	t.Helper()
	run, applied, err := f.svc.SetState(f.ctx, f.wkr, id, req)
	if err != nil || !applied {
		t.Fatalf("%s report = (applied %v, err %v), want applied", req.State, applied, err)
	}
	return run
}

// obRevise submits an owner revise bound to gate revision rev, and has the worker consume and ACK it.
func (f *gateFix) obRevise(t *testing.T, id uuid.UUID, gen, rev int64) int64 {
	t.Helper()
	res, err := f.submit(id, "revise_plan", nil, SubmitInputOptions{ExpectedGateRevision: i64(rev)})
	if err != nil {
		t.Fatalf("revise: %v", err)
	}
	f.crsAck(id, gen, res.ID)
	return res.ID
}

// obApprove submits the owner's approval bound to gate revision rev, and has the worker ACK and apply it.
func (f *gateFix) obApprove(t *testing.T, id uuid.UUID, gen, rev int64) {
	t.Helper()
	res, err := f.submit(id, "approve_plan", nil, SubmitInputOptions{ExpectedGateRevision: i64(rev)})
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	f.crsAck(id, gen, res.ID)
	if applied, err := f.svc.ApplyInputs(f.ctx, f.wkr, id, gen, []int64{res.ID}); err != nil || !applied.Active {
		t.Fatalf("apply approval = %+v, err %v", applied, err)
	}
}

// obRoundSeconds rounds a duration to whole seconds, half away from zero, the way the
// ::int cast of the credited interval does.
func obRoundSeconds(d time.Duration) int32 {
	seconds := d.Round(time.Second) / time.Second
	if seconds < math.MinInt32 || seconds > math.MaxInt32 {
		panic("banking test interval exceeds PostgreSQL integer range")
	}
	return int32(seconds)
}

// obCredit is the credit a status-writing statement owes when it reads oldStatus and its own now()
// is `now`, against the boundary the row held: the interval for a gate status, 0 otherwise.
func obCredit(oldStatus string, boundary, now time.Time) int32 {
	if oldStatus != "awaiting_approval" && oldStatus != "awaiting_input" {
		return 0
	}
	if c := obRoundSeconds(now.Sub(boundary)); c > 0 {
		return c
	}
	return 0
}

// obWrite backdates the gate boundary (when backdate > 0), runs one status-writing statement and
// requires it to have credited exactly the interval from the boundary it read to its own now(),
// and to have moved the boundary forward to that now().
func (f *gateFix) obWrite(t *testing.T, id uuid.UUID, name string, backdate float64, do func()) (before, after obRow, credit int32) {
	t.Helper()
	if backdate > 0 {
		f.obBackdate(t, id, backdate)
	}
	before = f.obRead(t, id)
	do()
	after = f.obRead(t, id)
	if after.since.Before(before.since) {
		t.Fatalf("%s: status_since went backwards: %s -> %s", name, before.since, after.since)
	}
	if !after.since.Equal(after.updated) {
		t.Fatalf("%s: status_since %s is not the statement's own now() %s", name, after.since, after.updated)
	}
	credit = obCredit(before.status, before.since, after.since)
	if got := after.paused - before.paused; got != credit {
		t.Fatalf("%s: budget_paused_seconds grew by %d, want exactly %d (read status %s, interval %s)",
			name, got, credit, before.status, after.since.Sub(before.since))
	}
	return before, after, credit
}

// obQuiet runs a write that is not a status-writing statement (an owner input, a receipt, an
// approval) and requires it to leave both banking columns alone.
func (f *gateFix) obQuiet(t *testing.T, id uuid.UUID, name string, do func()) {
	t.Helper()
	before := f.obRead(t, id)
	do()
	after := f.obRead(t, id)
	if !after.since.Equal(before.since) || after.paused != before.paused {
		t.Fatalf("%s changed the banking columns: status_since %s -> %s, budget_paused_seconds %d -> %d",
			name, before.since, after.since, before.paused, after.paused)
	}
}

// obModel is the expected model for a run of status-writing statements, in integer microseconds. It
// carries no per-write persisted before-values: only E_0 and B_0 (read at the start) and each write's
// own now (its updated_at).
//
//	credit_i = max(0, now_i - E_{i-1}) rounded half away from zero, for a write that read awaiting_*
//	E_i      = max(E_{i-1}, now_i)
type obModel struct {
	e      time.Time // E_i: the boundary the next banking write credits from
	paused int32     // B_0 plus every credit so far
	banked int32     // the credits alone
}

func newObModel(start obRow) *obModel { return &obModel{e: start.since, paused: start.paused} }

// add records a credit already checked against the write's own persisted before and after values.
func (m *obModel) add(credit int32) {
	m.paused += credit
	m.banked += credit
}

// step checks one status-writing statement that read oldStatus against the model and advances it.
func (m *obModel) step(t *testing.T, name, oldStatus string, got obRow) int32 {
	t.Helper()
	credit := obCredit(oldStatus, m.e, got.updated)
	if got.updated.After(m.e) {
		m.e = got.updated
	}
	m.paused += credit
	m.banked += credit
	if !got.since.Equal(m.e) {
		t.Fatalf("%s: status_since = %s, want E_i = %s (the boundary must be max(E_{i-1}, now_i); a write that started earlier must not move it back)",
			name, got.since, m.e)
	}
	if got.paused != m.paused {
		t.Fatalf("%s: budget_paused_seconds = %d, want %d (credit_i %d)", name, got.paused, m.paused, credit)
	}
	return credit
}

// obPauseBeginner is a TxBeginner that, once armed, parks the NEXT Begin after it has returned
// from the database (the transaction's now() is fixed at its BEGIN) and before the caller runs its
// first statement. The wrapper runs no query.
type obPauseBeginner struct {
	pool    *pgxpool.Pool
	armed   atomic.Bool
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func newObPauseBeginner(t *testing.T, pool *pgxpool.Pool) *obPauseBeginner {
	b := &obPauseBeginner{pool: pool, reached: make(chan struct{}, 1), release: make(chan struct{})}
	// A failing test must not leave a parked transaction holding the pool open.
	t.Cleanup(b.open)
	return b
}

func (b *obPauseBeginner) arm()  { b.armed.Store(true) }
func (b *obPauseBeginner) open() { b.once.Do(func() { close(b.release) }) }

func (b *obPauseBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if b.armed.CompareAndSwap(true, false) {
		b.reached <- struct{}{}
		select {
		case <-b.release:
		case <-ctx.Done():
			_ = tx.Rollback(context.Background())
			return nil, ctx.Err()
		}
	}
	return tx, nil
}

func obWaitReached(t *testing.T, b *obPauseBeginner) {
	t.Helper()
	select {
	case <-b.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the paused writer never opened its transaction")
	}
}

type obResult struct {
	run     store.Run
	applied bool
	err     error
}

func obAwait(t *testing.T, ch <-chan obResult) obResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(30 * time.Second):
		t.Fatal("the paused writer never finished after release")
		return obResult{}
	}
}

// obWallParkAt asks the server's wall-park statement (ReportWallPark -> SetRunWallPark) whether the
// run is past its deadline at the instant `at`. A refusal leaves the row `running`.
func (f *gateFix) obWallParkAt(t *testing.T, id uuid.UUID, gen int64, at time.Time) bool {
	t.Helper()
	f.svc.SetClock(func() time.Time { return at })
	run, applied, err := f.svc.ReportWallPark(f.ctx, f.wkr, id, "", false, &gen, nil)
	f.svc.SetClock(nil)
	if err != nil {
		t.Fatalf("wall park probe at %s: %v", at, err)
	}
	if applied {
		if run.Status != "paused" || run.HoldReason.String != "budget_exhausted" {
			t.Fatalf("a parked probe left status %q hold %q, want paused/budget_exhausted", run.Status, run.HoldReason.String)
		}
		return true
	}
	if run.Status != "running" {
		t.Fatalf("a refused probe left status %q, want running", run.Status)
	}
	return false
}

// obAssertDeadline measures the post-approval `running` row's server wall-park boundary with the
// server's own statement and compares it with the model:
//
//	started_at + COALESCE(budget_wall_seconds, global timeout) + B_0 + every credit
//
// It is refused between the unbanked deadline (B_0 plus the final credit only, the pre-fix value) and
// the banked one, and parks after the banked one. Each probe lies at least 1 s inside its region.
// The run is parked by the last probe.
func (f *gateFix) obAssertDeadline(t *testing.T, id uuid.UUID, gen int64, m *obModel, finalCredit int32) {
	t.Helper()
	var (
		started              time.Time
		wall                 *int32
		ext, fin, completion int32
		rowGen               int64
		released             bool
		fresh, crossChecks   int
		status               string
		paused               int32
	)
	if err := f.pool.QueryRow(f.ctx, `SELECT started_at, budget_wall_seconds, budget_extension_seconds, budget_finalize_seconds,
	        completion_attempts, claim_generation, claim_released_at IS NOT NULL, status, budget_paused_seconds,
	        (SELECT count(*) FROM run_fresh_resumes WHERE run_id = runs.id AND state IN ('pending', 'claimed')),
	        (SELECT count(*) FROM cross_checks WHERE lead_run_id = runs.id)
	      FROM runs WHERE id = $1`, id).Scan(&started, &wall, &ext, &fin, &completion, &rowGen, &released, &status, &paused, &fresh, &crossChecks); err != nil {
		t.Fatalf("read deadline inputs: %v", err)
	}
	// The wall-park statement's pins: running, no completion attempt, this claim generation, an
	// unreleased claim, no pending fresh resume, and a zero cross-check credit term. Approval can set
	// the wall, so it is read from this row.
	if status != "running" || completion != 0 || rowGen != gen || released || fresh != 0 || crossChecks != 0 || ext != 0 || fin != 0 {
		t.Fatalf("deadline pins: status %q completion_attempts %d generation %d released %v fresh resumes %d cross checks %d extension %d finalize %d",
			status, completion, rowGen, released, fresh, crossChecks, ext, fin)
	}
	if paused != m.paused {
		t.Fatalf("budget_paused_seconds = %d, want B_0 + every credit = %d", paused, m.paused)
	}
	wallDuration := f.svc.p.RunTimeout.Truncate(time.Second)
	if wall != nil {
		wallDuration = time.Duration(*wall) * time.Second
	}
	deadline := func(paused int32) time.Time {
		return started.Add(wallDuration + time.Duration(paused)*time.Second)
	}
	banked := deadline(m.paused)
	unbanked := deadline(m.paused - (m.banked - finalCredit))
	if banked.Sub(unbanked) < 3*time.Second {
		t.Fatalf("the intermediate credits (%s) are too small to separate the banked and unbanked deadlines", banked.Sub(unbanked))
	}
	if f.obWallParkAt(t, id, gen, unbanked.Add(time.Second)) {
		t.Fatalf("parked at %s, between the unbanked deadline %s and the banked deadline %s", unbanked.Add(time.Second), unbanked, banked)
	}
	if f.obWallParkAt(t, id, gen, banked.Add(-time.Second)) {
		t.Fatalf("parked at %s, 1 s before the banked deadline %s", banked.Add(-time.Second), banked)
	}
	if !f.obWallParkAt(t, id, gen, banked.Add(time.Second)) {
		t.Fatalf("refused at %s, 1 s after the banked deadline %s", banked.Add(time.Second), banked)
	}
}

// obDriveResult is what the nine-step drive leaves for the deadline subtest.
type obDriveResult struct {
	id          uuid.UUID
	model       *obModel
	finalCredit int32
}

// TestOwnerRevisionBankingLiveDB drives a run through planning, an owner revision, a repeated
// re-presentation, a second revision with a clarification and the approval, and checks each
// status-writing statement's exact credit, then the controls and the server deadline.
func TestOwnerRevisionBankingLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	const gen = 1
	var drive *obDriveResult

	t.Run("nine-step drive", func(t *testing.T) {
		id := f.obNewRun(t, "plain")
		start := f.obRead(t, id)
		if start.status != "running" || start.paused != obInitialPaused {
			t.Fatalf("fixture: status %q paused %d", start.status, start.paused)
		}
		m := newObModel(start)
		pidA, pidB, pidC := uuid.New(), uuid.New(), uuid.New()

		// 1-2. Planning at running, then the first presentation: 400 s elapsed, nothing banked.
		_, after, credit := f.obWrite(t, id, "present from running", 400, func() {
			f.obReport(t, id, obGateReq(gen, pidA, "# Plan A\n\nFirst."))
		})
		if credit != 0 || after.status != "awaiting_approval" || after.gate != 1 {
			t.Fatalf("first presentation: credit %d status %q gate %d, want 0/awaiting_approval/1: planning time must bank nothing", credit, after.status, after.gate)
		}
		m.add(credit)

		// 3. Owner revise 1.
		var revise1 int64
		f.obQuiet(t, id, "owner revise 1", func() { revise1 = f.obRevise(t, id, gen, 1) })

		// 4. The lead re-presents the revised plan: the owner's think time is banked.
		before, after, credit := f.obWrite(t, id, "re-present revise 1", 100, func() {
			f.obReport(t, id, obRevision(obGateReq(gen, pidB, "# Plan B\n\nRevised once."), 1, revise1))
		})
		if credit < 100 || after.gate != 2 {
			t.Fatalf("re-present: credit %d gate %d, want a credit of at least the 100 s backdate and gate 2", credit, after.gate)
		}
		m.add(credit)

		// 5. An identical repeated re-presentation that really writes: banked again from its own boundary.
		before, after, credit = f.obWrite(t, id, "identical repeated re-present", 200, func() {
			f.obReport(t, id, obGateReq(gen, pidB, "# Plan B\n\nRevised once."))
		})
		if credit < 200 || !after.updated.After(before.updated) || after.gate != 2 {
			t.Fatalf("repeated re-present: credit %d, wrote %v, gate %d, want a credit of at least 200 s and a real write at gate 2",
				credit, after.updated.After(before.updated), after.gate)
		}
		m.add(credit)

		// 6. Owner revise 2, then the lead asks a clarification.
		var revise2 int64
		f.obQuiet(t, id, "owner revise 2", func() { revise2 = f.obRevise(t, id, gen, 2) })
		before, after, credit = f.obWrite(t, id, "clarification park", 300, func() { f.crsPark(id, gen, obQuestion) })
		if credit < 300 || after.status != "awaiting_input" {
			t.Fatalf("clarification park: credit %d status %q, want at least 300 and awaiting_input", credit, after.status)
		}
		m.add(credit)

		// 7. The owner answers.
		f.obQuiet(t, id, "owner answer", func() { f.crsAnswer(id, gen, obQuestion, true) })

		// 8. The lead re-presents straight from the park.
		before, after, credit = f.obWrite(t, id, "re-present from awaiting_input", 500, func() {
			f.obReport(t, id, obRevision(obGateReq(gen, pidC, "# Plan C\n\nRevised twice."), 2, revise2))
		})
		if credit < 500 || after.status != "awaiting_approval" || after.question != nil || after.gate != 3 {
			t.Fatalf("re-present from the park: credit %d status %q question %v gate %d", credit, after.status, after.question, after.gate)
		}
		m.add(credit)

		// 9. The owner approves, and the run starts: the final stretch is banked by SetRunRunning.
		f.obQuiet(t, id, "owner approval", func() { f.obApprove(t, id, gen, 3) })
		before, after, finalCredit := f.obWrite(t, id, "approval running", 600, func() {
			f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(gen)})
		})
		if finalCredit < 600 || after.status != "running" {
			t.Fatalf("approval: credit %d status %q, want at least 600 and running", finalCredit, after.status)
		}
		m.add(finalCredit)
		// The total is B_0 plus the five gate credits; planning contributed nothing.
		if want := obInitialPaused + m.banked; after.paused != want || m.banked < 100+200+300+500+600 {
			t.Fatalf("budget_paused_seconds = %d, model total %d (banked %d)", after.paused, want, m.banked)
		}
		drive = &obDriveResult{id: id, model: m, finalCredit: finalCredit}
	})

	t.Run("cross-check settle path banks the awaiting_input interval exactly", func(t *testing.T) {
		r := f.crsParked("gated")
		before, after, credit := f.obWrite(t, r.id, "clarification settlement", 300, func() {
			if _, applied, err := f.crsSettle(r); err != nil || !applied {
				t.Fatalf("settle = (applied %v, err %v)", applied, err)
			}
		})
		if credit < 300 || before.status != "awaiting_input" || after.status != "awaiting_approval" {
			t.Fatalf("settle: credit %d, status %q -> %q", credit, before.status, after.status)
		}
	})

	t.Run("ordinary answer to running banks the park, and later planning banks nothing", func(t *testing.T) {
		id := f.obNewRun(t, "plain")
		pid := uuid.New()
		f.obReport(t, id, obGateReq(gen, pid, "# Plan\n\nA."))
		revise := f.obRevise(t, id, gen, 1)
		f.obWrite(t, id, "park", 100, func() { f.crsPark(id, gen, obQuestion) })
		f.obQuiet(t, id, "answer", func() { f.crsAnswer(id, gen, obQuestion, true) })
		before, after, credit := f.obWrite(t, id, "answer to running", 200, func() {
			f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(gen)})
		})
		if credit < 200 || before.status != "awaiting_input" || after.status != "running" {
			t.Fatalf("answer to running: credit %d status %q -> %q", credit, before.status, after.status)
		}
		// The rest of the turn is server-charged: re-presenting from running banks nothing.
		_, after, credit = f.obWrite(t, id, "re-present from running", 300, func() {
			f.obReport(t, id, obRevision(obGateReq(gen, uuid.New(), "# Plan\n\nB."), 1, revise))
		})
		if credit != 0 || after.status != "awaiting_approval" {
			t.Fatalf("re-present from running: credit %d status %q, want 0 and awaiting_approval", credit, after.status)
		}
	})

	t.Run("expired-clarification restore banks the awaiting_input interval", func(t *testing.T) {
		id := f.obNewRun(t, "plain")
		pid := uuid.New()
		present := obGateReq(gen, pid, "# Plan\n\nA.")
		f.obReport(t, id, present)
		f.obRevise(t, id, gen, 1)
		f.obWrite(t, id, "park", 100, func() { f.crsPark(id, gen, obQuestion) })
		restore := present
		restore.ExpectedGateRevision = i64(1)
		before, after, credit := f.obWrite(t, id, "expired-clarification restore", 200, func() { f.obReport(t, id, restore) })
		if credit < 200 || before.status != "awaiting_input" || after.status != "awaiting_approval" || after.question != nil || after.gate != 1 {
			t.Fatalf("restore: credit %d status %q -> %q question %v gate %d", credit, before.status, after.status, after.question, after.gate)
		}
	})

	t.Run("a no-write replay leaves both banking columns and the row unchanged", func(t *testing.T) {
		id := f.obNewRun(t, "plain")
		f.obReport(t, id, obGateReq(gen, uuid.New(), "# Plan\n\nA."))
		revise := f.obRevise(t, id, gen, 1)
		req := obRevision(obGateReq(gen, uuid.New(), "# Plan\n\nB."), 1, revise)
		f.obWrite(t, id, "re-present", 100, func() { f.obReport(t, id, req) })
		f.obBackdate(t, id, 400)
		before := f.crsSnapshot(id)
		row := f.obRead(t, id)
		// The same report again, after the settlement receipt is recorded: converges with no write.
		f.obReport(t, id, req)
		if after := f.obRead(t, id); !after.since.Equal(row.since) || after.paused != row.paused || !after.updated.Equal(row.updated) {
			t.Fatalf("the replay wrote: %+v -> %+v", row, after)
		}
		if after := f.crsSnapshot(id); after != before {
			t.Fatalf("the replay changed the row or its inputs:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("controls: planning, a reclaim presentation and an automatic revision bank nothing", func(t *testing.T) {
		for _, status := range []string{"running", "claimed"} {
			id := f.obNewRun(t, "gated")
			f.exec(`UPDATE runs SET status = $2 WHERE id = $1`, id, status)
			_, after, credit := f.obWrite(t, id, "present from "+status, 400, func() {
				f.obReport(t, id, obGateReq(gen, uuid.New(), "# Plan\n\nA."))
			})
			if credit != 0 || after.paused != obInitialPaused || after.status != "awaiting_approval" {
				t.Fatalf("present from %s: credit %d paused %d status %q, want 0/%d/awaiting_approval", status, credit, after.paused, after.status, obInitialPaused)
			}
		}
		// An automatic revision: a presented lead goes back to running and re-presents. A plain run, because
		// a gated one cannot leave awaiting_approval for running without a bound approval.
		id := f.obNewRun(t, "plain")
		f.obReport(t, id, obGateReq(gen, uuid.New(), "# Plan\n\nA."))
		f.exec(`UPDATE runs SET status = 'running' WHERE id = $1`, id)
		_, after, credit := f.obWrite(t, id, "automatic revision", 300, func() {
			f.obReport(t, id, obGateReq(gen, uuid.New(), "# Plan\n\nA, revised by the checker."))
		})
		if credit != 0 || after.paused != obInitialPaused || after.gate != 2 {
			t.Fatalf("automatic revision: credit %d paused %d gate %d, want 0/%d/2", credit, after.paused, after.gate, obInitialPaused)
		}
	})

	t.Run("controls: fenced and refused reports leave the row unchanged", func(t *testing.T) {
		id := f.obNewRun(t, "plain")
		present := obGateReq(gen, uuid.New(), "# Plan\n\nA.")
		f.obReport(t, id, present)
		f.obBackdate(t, id, 300)
		other := store.Worker{ID: uuid.New(), UserID: f.userID}
		stale := present
		stale.ClaimGeneration = i64(gen + 1)
		q := obQuestion
		cases := []struct {
			name string
			wkr  store.Worker
			req  StateRequest
			want error
		}{
			{"awaiting_approval at a stale generation", f.wkr, stale, ErrStaleClaim},
			{"awaiting_input at a stale generation", f.wkr, StateRequest{State: "awaiting_input", OpenQuestionID: &q, ClaimGeneration: i64(gen + 1)}, ErrStaleClaim},
			{"awaiting_approval from another worker", other, present, ErrRunNotOwned},
			{"awaiting_input from another worker", other, StateRequest{State: "awaiting_input", OpenQuestionID: &q, ClaimGeneration: i64(gen)}, ErrRunNotOwned},
			{"awaiting_input without a question id", f.wkr, StateRequest{State: "awaiting_input", ClaimGeneration: i64(gen)}, ErrInvalidState},
		}
		for _, c := range cases {
			before := f.crsSnapshot(id)
			_, applied, err := f.svc.SetState(f.ctx, c.wkr, id, c.req)
			if applied || !errors.Is(err, c.want) {
				t.Fatalf("%s = (applied %v, err %v), want %v", c.name, applied, err, c.want)
			}
			if after := f.crsSnapshot(id); after != before {
				t.Fatalf("%s changed the row:\nbefore %s\nafter  %s", c.name, before, after)
			}
		}
	})

	t.Run("second rounding: every crediting write rounds its own interval", func(t *testing.T) {
		id := f.obNewRun(t, "plain")
		present := obGateReq(gen, uuid.New(), "# Plan\n\nA.")
		f.obReport(t, id, present)
		// Two 100.5 s intervals each round up to 101 s; the whole 201 s rounds to 201. A repeated write can
		// move the integer total by up to 1 s: a precision residual, not a double credit. The pair is retried
		// when a slow host stretches the gap between the backdate and the write past the half second.
		for attempt := 0; attempt < 3; attempt++ {
			b1, a1, c1 := f.obWrite(t, id, "first half", 100.5, func() { f.obReport(t, id, present) })
			b2, a2, c2 := f.obWrite(t, id, "second half", 100.5, func() { f.obReport(t, id, present) })
			if whole := obRoundSeconds(a1.since.Sub(b1.since) + a2.since.Sub(b2.since)); c1+c2 != whole {
				t.Logf("credits %d+%d = %d, the unsplit interval rounds to %d", c1, c2, c1+c2, whole)
				return
			}
		}
		t.Fatal("the fixture never split the rounding: the host was too slow between the backdate and the write")
	})

	t.Run("server deadline: refused between the unbanked and banked deadlines, parks after the banked one", func(t *testing.T) {
		if drive == nil {
			t.Fatal("the nine-step drive did not complete, so there is no approved run to probe")
		}
		f.obAssertDeadline(t, drive.id, gen, drive.model, drive.finalCredit)
	})
}

// TestOwnerRevisionBankingCompetingWritesLiveDB: two accepted writes of one gate whose transactions
// start apart and commit in the opposite order. The one that started earlier commits last and must
// neither move the boundary back nor credit anything, so a later write credits from the later boundary.
func TestOwnerRevisionBankingCompetingWritesLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	const gen = 1
	id := f.obNewRun(t, "plain")
	present := obGateReq(gen, uuid.New(), "# Plan\n\nA.")
	f.obReport(t, id, present)
	f.obBackdate(t, id, 100)
	start := f.obRead(t, id)

	pb := newObPauseBeginner(t, f.pool)
	f.svc.SetTxBeginner(pb)
	t.Cleanup(func() { f.svc.SetTxBeginner(f.pool) })
	pb.arm()
	aDone := make(chan obResult, 1)
	go func() {
		run, applied, err := f.svc.SetState(f.ctx, f.wkr, id, present)
		aDone <- obResult{run, applied, err}
	}()
	obWaitReached(t, pb)
	time.Sleep(obRaceGap)

	// B begins at least 2.5 s after A and commits first.
	f.obReport(t, id, present)
	afterB := f.obRead(t, id)
	if want := obCredit(start.status, start.since, afterB.since); afterB.paused-start.paused != want || want < 100 {
		t.Fatalf("B credited %d, want %d (at least the 100 s backdate)", afterB.paused-start.paused, want)
	}

	pb.open()
	if res := obAwait(t, aDone); res.err != nil || !res.applied {
		t.Fatalf("A = (applied %v, err %v), want applied", res.applied, res.err)
	}
	afterA := f.obRead(t, id)
	if !afterA.updated.Before(afterB.updated) {
		t.Fatalf("A's own now() %s is not earlier than B's %s: the writers did not overlap", afterA.updated, afterB.updated)
	}
	if !afterA.since.Equal(afterB.since) {
		t.Fatalf("A moved status_since from B's %s to %s", afterB.since, afterA.since)
	}
	if afterA.paused != afterB.paused {
		t.Fatalf("A credited %d, want 0", afterA.paused-afterB.paused)
	}

	// A third write credits exactly the interval since B's boundary, not since A's earlier start.
	time.Sleep(1500 * time.Millisecond)
	f.obReport(t, id, present)
	afterC := f.obRead(t, id)
	if want := obCredit(afterB.status, afterB.since, afterC.since); afterC.paused-afterA.paused != want || want < 2 {
		t.Fatalf("the third write credited %d, want %d (at least 2: the interval since B's boundary)", afterC.paused-afterA.paused, want)
	}
}

// TestOwnerRevisionBankingMixedWriterLiveDB: SettleRunClarificationToGate (T1) begins first, is
// held before its first statement, and commits after a competing writer (T2) that began at least
// 2.5 s later. Every status-writing statement is checked against the expected model. Variant (ii),
// a repeated same-question park, leaves the settlement applicable after T2 and is the one that can
// move the boundary back; variant (i), a re-presentation, makes the settlement a 0-row statement.
func TestOwnerRevisionBankingMixedWriterLiveDB(t *testing.T) {
	for _, repark := range []bool{true, false} {
		name := "(ii) a repeated same-question park commits first"
		if !repark {
			name = "(i) control: a re-presentation commits first"
		}
		t.Run(name, func(t *testing.T) {
			f := newGateFix(t, 3)
			r := f.crsParked("gated")
			f.exec(`UPDATE runs SET started_at = $2, budget_paused_seconds = $3 WHERE id = $1`, r.id, obStarted, obInitialPaused)
			// Any backdate happens before the race; E_0 and B_0 are read once at its start.
			f.obBackdate(t, r.id, 300)
			start := f.obRead(t, r.id)
			if start.status != "awaiting_input" || start.question == nil || start.paused != obInitialPaused {
				t.Fatalf("fixture: %+v", start)
			}
			m := newObModel(start)

			pb := newObPauseBeginner(t, f.pool)
			f.svc.SetTxBeginner(pb)
			t.Cleanup(func() { f.svc.SetTxBeginner(f.pool) })
			pb.arm()
			t1 := make(chan obResult, 1)
			go func() {
				run, applied, err := f.crsSettle(r)
				t1 <- obResult{run, applied, err}
			}()
			obWaitReached(t, pb)
			time.Sleep(obRaceGap)

			// T2 begins at least 2.5 s after T1 and commits first.
			if repark {
				q := r.question
				if _, applied, err := f.svc.SetState(f.ctx, f.wkr, r.id, StateRequest{State: "awaiting_input", OpenQuestionID: &q, ClaimGeneration: i64(r.gen)}); err != nil || !applied {
					t.Fatalf("T2 park = (applied %v, err %v)", applied, err)
				}
			} else {
				f.obReport(t, r.id, approvalGuardReplacement(r.revise))
			}
			afterT2 := f.obRead(t, r.id)
			if !afterT2.updated.After(start.updated) {
				t.Fatalf("T2 did not write: updated_at %s -> %s", start.updated, afterT2.updated)
			}
			if (repark && afterT2.status != "awaiting_input") || (!repark && (afterT2.status != "awaiting_approval" || afterT2.gate != start.gate+1)) {
				t.Fatalf("T2 left %q at gate %d", afterT2.status, afterT2.gate)
			}
			m.step(t, "T2", "awaiting_input", afterT2)

			pb.open()
			res := obAwait(t, t1)
			if res.err != nil {
				t.Fatalf("T1 settlement: %v", res.err)
			}
			afterT1 := f.obRead(t, r.id)
			if repark {
				// T1 applied, judged from the row snapshot, and its own now() is earlier than T2's.
				if !res.applied || afterT1.status != "awaiting_approval" || afterT1.question != nil {
					t.Fatalf("T1 did not apply: applied %v status %q question %v", res.applied, afterT1.status, afterT1.question)
				}
				if !afterT1.updated.Before(afterT2.updated) {
					t.Fatalf("T1's own now() %s is not earlier than T2's %s: the writers did not overlap", afterT1.updated, afterT2.updated)
				}
				m.step(t, "T1 settlement", "awaiting_input", afterT1)
				// The lead then presents the revised plan, and the owner approves it.
				before, after, _ := f.obWrite(t, r.id, "re-present", 0, func() { f.obReport(t, r.id, approvalGuardReplacement(r.revise)) })
				if after.gate != 2 {
					t.Fatalf("gate after the re-presentation = %d, want 2", after.gate)
				}
				m.step(t, "re-present", before.status, after)
			} else {
				// T2 applied the re-presentation, so T1's WHERE no longer matches: a 0-row statement is not a
				// model step and leaves the row exactly as T2 did.
				if res.applied || !afterT1.equal(afterT2) {
					t.Fatalf("T1 after a re-presentation: applied %v, row %+v, want not applied and the row %+v", res.applied, afterT1, afterT2)
				}
			}
			f.obQuiet(t, r.id, "owner approval", func() { f.obApprove(t, r.id, r.gen, 2) })
			before, after, _ := f.obWrite(t, r.id, "approval running", 0, func() {
				f.obReport(t, r.id, StateRequest{State: "running", ClaimGeneration: i64(r.gen)})
			})
			if after.status != "running" {
				t.Fatalf("status = %q, want running", after.status)
			}
			finalCredit := m.step(t, "approval running", before.status, after)
			f.obAssertDeadline(t, r.id, r.gen, m, finalCredit)
		})
	}
}
