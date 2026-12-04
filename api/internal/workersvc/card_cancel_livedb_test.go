package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 live-DB coverage of the Slack run card's Cancel (CancelFromCard) and of the card write
// transaction it runs in (runLockedCardTx): the decision under the worker, run, anchor and users
// locks, every refusal writing nothing, the lock-order races, the rollback of a cancelled press and
// the server-side timers that end an abandoned session. Skipped unless UZI_TEST_DATABASE_URL points
// at a throwaway Postgres (./e2e/run-store-it.sh); a package that prints ok with PASS=0 is INVALID,
// not green.

// cardFix is the gate fixture plus a Slack-linked owner and a recording broadcaster.
type cardFix struct {
	*gateFix
	bc    *gateBcast
	slack string
	// probe is a dedicated connection for pg_stat_activity and pg_locks reads, so a probe never
	// borrows the pooled connection of the session under test.
	probe *pgx.Conn
}

func newCardFix(t *testing.T) *cardFix {
	t.Helper()
	f := newGateFix(t, 3)
	slack := "UCARD" + strings.ToUpper(strings.ReplaceAll(f.userID.String()[:8], "-", ""))
	f.exec(`UPDATE users SET slack_resolved_id = $2, slack_link_confirmed_at = now(), slack_notify = true, is_active = true WHERE id = $1`, f.userID, slack)
	bc := &gateBcast{}
	f.svc.SetBroadcaster(bc)
	probe, err := pgx.Connect(f.ctx, os.Getenv("UZI_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("probe connection: %v", err)
	}
	t.Cleanup(func() { _ = probe.Close(context.Background()) })
	return &cardFix{gateFix: f, bc: bc, slack: slack, probe: probe}
}

// anchorOf is the CardAnchor of a press on run's card as the owner.
func (f *cardFix) anchorOf(run uuid.UUID) CardAnchor {
	return CardAnchor{ChannelID: "D-" + run.String(), RootTS: "root-" + run.String(), PresserSlackID: f.slack}
}

// run seeds a running issue run on the fixture worker with its Slack anchor. live makes the worker a
// live poller (the cancel is enqueued); otherwise the worker is stale (the cancel is server-side).
func (f *cardFix) run(live bool) uuid.UUID {
	f.t.Helper()
	if live {
		f.liveWorker()
	} else {
		f.staleWorker()
	}
	id := f.newRun("issue")
	if _, err := f.q.InsertSlackRunAnchor(f.ctx, store.InsertSlackRunAnchorParams{
		RunID: id, ChannelID: "D-" + id.String(), RootTs: "root-" + id.String(),
	}); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *cardFix) press(run uuid.UUID) (SubmitInputResult, error) {
	f.t.Helper()
	return f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", f.anchorOf(run))
}

// snapshot is every row a card write can touch for run: the run, its inputs, its anchor, its worker
// and its owner, and the worker's leases for it.
func (f *cardFix) snapshot(run uuid.UUID) string {
	f.t.Helper()
	var out string
	err := f.pool.QueryRow(f.ctx, `SELECT jsonb_build_object(
		'run', (SELECT to_jsonb(r) FROM runs r WHERE r.id = $1),
		'inputs', (SELECT coalesce(jsonb_agg(to_jsonb(i) ORDER BY i.id), '[]'::jsonb) FROM run_user_inputs i WHERE i.run_id = $1),
		'anchor', (SELECT to_jsonb(m) FROM slack_run_messages m WHERE m.run_id = $1),
		'worker', (SELECT to_jsonb(w) FROM workers w WHERE w.id = (SELECT worker_id FROM runs WHERE id = $1)),
		'owner', (SELECT to_jsonb(u) FROM users u WHERE u.id = (SELECT user_id FROM runs WHERE id = $1)),
		'leases', (SELECT coalesce(jsonb_agg(to_jsonb(a) ORDER BY a.worker_id), '[]'::jsonb) FROM worker_active_runs a WHERE a.run_id = $1)
	)::text`, run).Scan(&out)
	if err != nil {
		f.t.Fatalf("snapshot: %v", err)
	}
	return out
}

func (f *cardFix) requireUnchanged(run uuid.UUID, before string) {
	f.t.Helper()
	if after := f.snapshot(run); after != before {
		f.t.Fatalf("a refused press wrote:\nbefore %s\nafter  %s", before, after)
	}
	if got := f.bc.seen(); len(got) != 0 {
		f.t.Fatalf("a refused press published run states %v", got)
	}
}

type runView struct {
	status     string
	stopKind   *string
	stopReason *string
	workerID   *uuid.UUID
	mrIID      *int64
	mrState    *string
	mrWebURL   *string
}

func (f *cardFix) view(run uuid.UUID) runView {
	f.t.Helper()
	var v runView
	if err := f.pool.QueryRow(f.ctx, `SELECT status, stop_kind, stop_reason, worker_id, mr_iid, mr_state, mr_web_url FROM runs WHERE id = $1`, run).
		Scan(&v.status, &v.stopKind, &v.stopReason, &v.workerID, &v.mrIID, &v.mrState, &v.mrWebURL); err != nil {
		f.t.Fatalf("read run: %v", err)
	}
	return v
}

func strOf(p *string) string {
	if p == nil {
		return "<NULL>"
	}
	return *p
}

// nowait tries sql (a SELECT ... FOR UPDATE NOWAIT of one existing row) from the pool. nil means the
// lock was free; a *pgconn.PgError 55P03 means another session holds it.
func (f *cardFix) nowait(sql string, args ...any) error {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	var one int
	err = tx.QueryRow(f.ctx, sql, args...).Scan(&one)
	var pgErr *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pgErr) && pgErr.Code == "55P03":
		return err
	default:
		f.t.Fatalf("probe %q: %v", sql, err)
		return err
	}
}

// cardLockProbe is a NOWAIT probe of one row lock the card transaction holds.
type cardLockProbe struct {
	name string
	sql  string
	args []any
}

// cardLocks are the four row locks of a card press on a run that holds a worker.
func (f *cardFix) cardLocks(run, worker uuid.UUID) []cardLockProbe {
	return []cardLockProbe{
		{"worker", `SELECT 1 FROM workers WHERE id = $1 FOR UPDATE NOWAIT`, []any{worker}},
		{"run", `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE NOWAIT`, []any{run}},
		{"anchor", `SELECT 1 FROM slack_run_messages WHERE run_id = $1 FOR UPDATE NOWAIT`, []any{run}},
		{"owner", `SELECT 1 FROM users WHERE id = $1 FOR UPDATE NOWAIT`, []any{f.userID}},
	}
}

// requireAllFree fails unless every row lock of a card press on run is free; skip names the locks
// whose row does not exist.
func (f *cardFix) requireAllFree(run, worker uuid.UUID, skip ...string) {
	f.t.Helper()
	for _, l := range f.cardLocks(run, worker) {
		if slices.Contains(skip, l.name) {
			continue
		}
		if err := f.nowait(l.sql, l.args...); err != nil {
			f.t.Fatalf("the %s row is still locked: %v", l.name, err)
		}
	}
}

func (f *cardFix) backendExists(pid int32) bool {
	f.t.Helper()
	var n int
	if err := f.probe.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n > 0
}

// waitBackendGone polls until the backend pid has ended or limit has passed, and reports whether it
// ended.
func (f *cardFix) waitBackendGone(pid int32, limit time.Duration) bool {
	f.t.Helper()
	deadline := time.Now().Add(limit)
	for f.backendExists(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// holdRow opens a second session that locks the run row FOR UPDATE and returns it with its pid.
func (f *cardFix) holdRow(run uuid.UUID) (pgx.Tx, int32) {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var one int
	if err := tx.QueryRow(f.ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, run).Scan(&one); err != nil {
		f.t.Fatalf("hold run: %v", err)
	}
	var pid int32
	if err := tx.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		f.t.Fatal(err)
	}
	return tx, pid
}

// waitBlockedBy polls until a backend waits on blocker's lock (pg_stat_activity wait_event_type
// 'Lock', blocked by that pid) and returns its pid.
func (f *cardFix) waitBlockedBy(blocker int32, done <-chan pressOutcome) int32 {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var pid *int32
		err := f.probe.QueryRow(f.ctx, `SELECT pid FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)) AND wait_event_type = 'Lock' ORDER BY pid LIMIT 1`, blocker).Scan(&pid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			f.t.Fatal(err)
		}
		if pid != nil {
			return *pid
		}
		select {
		case r := <-done:
			f.t.Fatalf("the press finished (%v) without ever waiting on backend %d", r.err, blocker)
		default:
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("no backend ever waited on backend %d", blocker)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type pressOutcome struct {
	res SubmitInputResult
	err error
	at  time.Time
}

func (f *cardFix) pressAsync(ctx context.Context, run uuid.UUID) <-chan pressOutcome {
	done := make(chan pressOutcome, 1)
	go func() {
		res, err := f.svc.CancelFromCard(ctx, f.userID, run, "cancelled from Slack", f.anchorOf(run))
		done <- pressOutcome{res, err, time.Now()}
	}()
	return done
}

func awaitPress(t *testing.T, done <-chan pressOutcome) pressOutcome {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("the press did not return")
		return pressOutcome{}
	}
}

// secondWorker inserts another worker of the fixture owner.
func (f *cardFix) secondWorker() uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO workers (id, user_id, name, token_hash, status) VALUES ($1, $2, $3, $4, 'offline')`, id, f.userID, "w-card-"+id.String(), id[:])
	return id
}

// otherOwner inserts a second, Slack-linked user and returns its id and Slack id.
func (f *cardFix) otherOwner() (uuid.UUID, string) {
	f.t.Helper()
	id := uuid.New()
	slack := "UOTHR" + strings.ToUpper(strings.ReplaceAll(id.String()[:8], "-", ""))
	f.exec(`INSERT INTO users (id, email, password_hash, vault_mode, slack_resolved_id, slack_link_confirmed_at, slack_notify, is_active)
		VALUES ($1, $2, 'x', 'unprotected', $3, now(), true, true)`, id, fmt.Sprintf("card4846-%s@e2e", id), slack)
	trackLiveDBUser(f.t, f.pool, id)
	return id, slack
}

// cardQueryTap wraps the transaction-bound DBTX of the card transaction: it records the name of every
// query and calls after (when set) once a QueryRow was scanned.
type cardQueryTap struct {
	store.DBTX
	mu    sync.Mutex
	names []string
	after func(name string)
}

func cardQueryName(sql string) string {
	first := strings.SplitN(sql, "\n", 2)[0]
	fields := strings.Fields(strings.TrimPrefix(first, "-- name:"))
	if len(fields) == 0 {
		return sql
	}
	return fields[0]
}

func (c *cardQueryTap) record(sql string) string {
	name := cardQueryName(sql)
	c.mu.Lock()
	c.names = append(c.names, name)
	c.mu.Unlock()
	return name
}

func (c *cardQueryTap) sequence() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.names...)
}

func (c *cardQueryTap) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.record(sql)
	return c.DBTX.Exec(ctx, sql, args...)
}

func (c *cardQueryTap) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.record(sql)
	return c.DBTX.Query(ctx, sql, args...)
}

type tapRow struct {
	pgx.Row
	after func()
}

func (r tapRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	if r.after != nil {
		r.after()
	}
	return err
}

func (c *cardQueryTap) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	name := c.record(sql)
	return tapRow{Row: c.DBTX.QueryRow(ctx, sql, args...), after: func() {
		if c.after != nil {
			c.after(name)
		}
	}}
}

// tap installs a recording wrapper on the fixture service's card transactions.
func (f *cardFix) tap() *cardQueryTap {
	c := &cardQueryTap{}
	f.svc.cardTx.wrapDB = func(db store.DBTX) store.DBTX {
		c.DBTX = db
		return c
	}
	return c
}

// cardAuthority are the queries of a card press from the run lock through the authority checks.
var cardAuthority = []string{"LockOwnedRunForCard", "LockSlackRunMessageForUpdate", "LockSlackActorForShare"}

func cardSeq(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// An owner's press on a run whose worker has no live poller cancels it server-side: the run is
// cancelled with the Slack reason, the merge-request columns stay, no input is written and the
// terminal fan-out runs on the outer service (the tx-bound facade has no broadcaster).
func TestCardCancelServerSideLiveDB(t *testing.T) {
	f := newCardFix(t)
	tap := f.tap()
	run := f.run(false)
	f.exec(`UPDATE runs SET mr_iid = 7, mr_state = 'opened', mr_web_url = 'https://forge.e2e/g/gate1795/-/merge_requests/7' WHERE id = $1`, run)
	before := f.view(run)

	res, err := f.press(run)
	if err != nil || !res.ServerSide {
		t.Fatalf("press = %+v, %v; want a server-side cancel", res, err)
	}
	after := f.view(run)
	if after.status != "cancelled" || strOf(after.stopKind) != "cancelled" || strOf(after.stopReason) != "cancelled from Slack" {
		t.Fatalf("run = %+v, want cancelled / stop_kind cancelled / stop_reason 'cancelled from Slack'", after)
	}
	if !reflect.DeepEqual(after.mrIID, before.mrIID) || strOf(after.mrState) != "opened" || strOf(after.mrWebURL) != strOf(before.mrWebURL) {
		t.Fatalf("merge-request columns changed: before %+v after %+v", before, after)
	}
	if got := f.gcInputs(run); len(got) != 0 {
		t.Fatalf("a server-side cancel wrote inputs %v", got)
	}
	if got := f.bc.seen(); !reflect.DeepEqual(got, []string{"cancelled"}) {
		t.Fatalf("published states = %v, want exactly one cancelled from the outer service", got)
	}
	want := cardSeq([]string{"GetRunWorkerRef", "GetWorkerForUpdate"}, cardAuthority,
		[]string{"GetWorkerByID", "RunHasPendingOutcomeLease", "CancelRunServerSide"})
	if got := tap.sequence(); !reflect.DeepEqual(got, want) {
		t.Fatalf("query sequence = %v, want %v", got, want)
	}
	f.requireAllFree(run, f.wkr.ID)
}

// A run with no worker locks no worker row and reads nothing about one.
func TestCardCancelWithoutWorkerLiveDB(t *testing.T) {
	f := newCardFix(t)
	tap := f.tap()
	run := f.run(false)
	f.exec(`UPDATE runs SET worker_id = NULL WHERE id = $1`, run)
	res, err := f.press(run)
	if err != nil || !res.ServerSide {
		t.Fatalf("press = %+v, %v", res, err)
	}
	if v := f.view(run); v.status != "cancelled" || strOf(v.stopReason) != "cancelled from Slack" {
		t.Fatalf("run = %+v", v)
	}
	want := cardSeq([]string{"GetRunWorkerRef"}, cardAuthority, []string{"CancelRunServerSide"})
	if got := tap.sequence(); !reflect.DeepEqual(got, want) {
		t.Fatalf("query sequence = %v, want %v", got, want)
	}
}

// On a run whose worker polls, the cancel is enqueued: the stop stamps land and exactly one cancel
// input is written; the run is not yet terminal and no terminal fan-out runs.
func TestCardCancelLivePollerLiveDB(t *testing.T) {
	f := newCardFix(t)
	tap := f.tap()
	run := f.run(true)
	res, err := f.press(run)
	if err != nil || res.ServerSide {
		t.Fatalf("press = %+v, %v; want an enqueued cancel", res, err)
	}
	v := f.view(run)
	if v.status != "running" || strOf(v.stopKind) != "cancelled" || strOf(v.stopReason) != "cancelled from Slack" {
		t.Fatalf("run = %+v, want running with stop_kind cancelled and the Slack reason", v)
	}
	if got := f.gcInputs(run); len(got) != 1 || len(got["cancel"]) != 1 {
		t.Fatalf("inputs = %v, want exactly one cancel", got)
	}
	var body string
	if err := f.pool.QueryRow(f.ctx, `SELECT body FROM run_user_inputs WHERE run_id = $1 AND kind = 'cancel'`, run).Scan(&body); err != nil || body != "cancelled from Slack" {
		t.Fatalf("cancel body = %q, %v", body, err)
	}
	if got := f.bc.seen(); len(got) != 0 {
		t.Fatalf("an enqueued cancel published states %v", got)
	}
	want := cardSeq([]string{"GetRunWorkerRef", "GetWorkerForUpdate"}, cardAuthority,
		[]string{"GetWorkerByID", "RunHasPendingOutcomeLease", "CreateStopVerdictInput"})
	if got := tap.sequence(); !reflect.DeepEqual(got, want) {
		t.Fatalf("query sequence = %v, want %v", got, want)
	}
	f.requireAllFree(run, f.wkr.ID)
}

// The press is not repeatable: the second one finds a terminal run and the fan-out ran once.
func TestCardCancelSecondPressIsTerminalLiveDB(t *testing.T) {
	f := newCardFix(t)
	run := f.run(false)
	if _, err := f.press(run); err != nil {
		t.Fatal(err)
	}
	if _, err := f.press(run); !errors.Is(err, ErrRunTerminal) {
		t.Fatalf("second press = %v, want ErrRunTerminal", err)
	}
	if got := f.bc.seen(); !reflect.DeepEqual(got, []string{"cancelled"}) {
		t.Fatalf("published states = %v, want one cancelled", got)
	}
}

// Two presses at once serialize on the run lock: one cancels, the other finds it terminal.
func TestCardCancelConcurrentPressesLiveDB(t *testing.T) {
	f := newCardFix(t)
	run := f.run(false)
	const n = 4
	errs := make(chan error, n)
	var start sync.WaitGroup
	start.Add(1)
	for range n {
		go func() {
			start.Wait()
			_, err := f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", f.anchorOf(run))
			errs <- err
		}()
	}
	start.Done()
	var ok, terminal int
	for range n {
		switch err := <-errs; {
		case err == nil:
			ok++
		case errors.Is(err, ErrRunTerminal):
			terminal++
		default:
			t.Fatalf("press = %v, want success or ErrRunTerminal", err)
		}
	}
	if ok != 1 || terminal != n-1 {
		t.Fatalf("%d presses won and %d found it terminal, want 1 and %d", ok, terminal, n-1)
	}
	if got := f.bc.seen(); !reflect.DeepEqual(got, []string{"cancelled"}) {
		t.Fatalf("published states = %v, want one cancelled", got)
	}
}

// Another owner's run, another presser and a cross_check run are all ErrRunNotFound, with nothing
// written.
func TestCardCancelOwnershipLiveDB(t *testing.T) {
	t.Run("foreign owner", func(t *testing.T) {
		f := newCardFix(t)
		run := f.run(false)
		other, otherSlack := f.otherOwner()
		before := f.snapshot(run)
		_, err := f.svc.CancelFromCard(f.ctx, other, run, "cancelled from Slack", CardAnchor{ChannelID: "D-" + run.String(), RootTS: "root-" + run.String(), PresserSlackID: otherSlack})
		if !errors.Is(err, ErrRunNotFound) || errors.Is(err, ErrGateTxNotStarted) {
			t.Fatalf("err = %v, want ErrRunNotFound", err)
		}
		f.requireUnchanged(run, before)
	})
	t.Run("another Slack member presses the owner's card", func(t *testing.T) {
		f := newCardFix(t)
		run := f.run(false)
		_, otherSlack := f.otherOwner()
		before := f.snapshot(run)
		anchor := f.anchorOf(run)
		anchor.PresserSlackID = otherSlack
		_, err := f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", anchor)
		if !errors.Is(err, ErrRunNotFound) {
			t.Fatalf("err = %v, want ErrRunNotFound", err)
		}
		f.requireUnchanged(run, before)
	})
	t.Run("absent run", func(t *testing.T) {
		f := newCardFix(t)
		run := f.run(false)
		if _, err := f.svc.CancelFromCard(f.ctx, f.userID, uuid.New(), "cancelled from Slack", f.anchorOf(run)); !errors.Is(err, ErrRunNotFound) {
			t.Fatalf("err = %v, want ErrRunNotFound", err)
		}
	})
	t.Run("cross_check run", func(t *testing.T) {
		f := newCardFix(t)
		lead := f.run(false)
		checker := f.newRun("issue")
		f.exec(`UPDATE runs SET kind = 'cross_check', issue_iid = NULL, target_run_id = $2, report_only = true, harness = 'codex', budget_wall_seconds = 600 WHERE id = $1`, checker, lead)
		if _, err := f.q.InsertSlackRunAnchor(f.ctx, store.InsertSlackRunAnchorParams{RunID: checker, ChannelID: "D-" + checker.String(), RootTs: "root-" + checker.String()}); err != nil {
			t.Fatal(err)
		}
		beforeChecker, beforeLead := f.snapshot(checker), f.snapshot(lead)
		// Another session holds the checker's worker row. The press must not queue behind it: the
		// unlocked worker read refuses a cross_check run before any worker lock is taken, so the
		// answer is ErrRunNotFound at once, not ErrGateTxNotStarted after the 2s lock timeout.
		held, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = held.Rollback(context.Background()) })
		var one int
		if err := held.QueryRow(f.ctx, `SELECT 1 FROM workers WHERE id = $1 FOR UPDATE`, f.wkr.ID).Scan(&one); err != nil {
			t.Fatalf("hold the checker's worker row: %v", err)
		}
		start := time.Now()
		_, err = f.press(checker)
		if !errors.Is(err, ErrRunNotFound) || errors.Is(err, ErrGateTxNotStarted) {
			t.Fatalf("err = %v, want ErrRunNotFound", err)
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("the press took %v, want it to refuse without waiting on the worker row lock", elapsed)
		}
		f.requireUnchanged(checker, beforeChecker)
		if got := f.snapshot(lead); got != beforeLead {
			t.Fatalf("the lead run changed:\nbefore %s\nafter  %s", beforeLead, got)
		}
	})
}

// The anchor is checked under the run lock: another channel or root message, a missing anchor and an
// invalidated delivery refuse the press and write nothing.
func TestCardCancelAnchorLiveDB(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *cardFix, run uuid.UUID) CardAnchor
		want  error
	}{
		{"wrong root_ts", func(f *cardFix, run uuid.UUID) CardAnchor {
			a := f.anchorOf(run)
			a.RootTS = "root-other"
			return a
		}, ErrCardAnchorMoved},
		{"wrong channel, same root_ts", func(f *cardFix, run uuid.UUID) CardAnchor {
			a := f.anchorOf(run)
			a.ChannelID = "D-other"
			return a
		}, ErrCardAnchorMoved},
		{"no anchor row", func(f *cardFix, run uuid.UUID) CardAnchor {
			f.exec(`DELETE FROM slack_run_messages WHERE run_id = $1`, run)
			return f.anchorOf(run)
		}, ErrCardAnchorMoved},
		{"invalidated delivery", func(f *cardFix, run uuid.UUID) CardAnchor {
			f.gfInvalidate(run)
			return f.anchorOf(run)
		}, ErrCardDeliveryInvalidated},
		{"invalidated delivery and another message", func(f *cardFix, run uuid.UUID) CardAnchor {
			f.gfInvalidate(run)
			a := f.anchorOf(run)
			a.RootTS = "root-other"
			return a
		}, ErrCardAnchorMoved},
		{"anchor swapped to a new root", func(f *cardFix, run uuid.UUID) CardAnchor {
			f.gfInvalidate(run)
			if _, err := f.gfSwap(run); err != nil {
				f.t.Fatal(err)
			}
			return f.anchorOf(run) // the old card
		}, ErrCardAnchorMoved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCardFix(t)
			run := f.run(false)
			anchor := tc.setup(f, run)
			before := f.snapshot(run)
			_, err := f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", anchor)
			if !errors.Is(err, tc.want) || errors.Is(err, ErrGateTxNotStarted) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			other := ErrCardDeliveryInvalidated
			if errors.Is(tc.want, ErrCardDeliveryInvalidated) {
				other = ErrCardAnchorMoved
			}
			if errors.Is(err, other) {
				t.Fatalf("err = %v also matches %v", err, other)
			}
			f.requireUnchanged(run, before)
			if tc.name == "no anchor row" {
				f.requireAllFree(run, f.wkr.ID, "anchor")
			} else {
				f.requireAllFree(run, f.wkr.ID)
			}
		})
	}
}

// The presser's link is checked under the locks, on the owner's newest users row: a revoked or
// unconfirmed link, a deactivated owner and notifications turned off are ErrRunNotFound.
func TestCardCancelSlackLinkLiveDB(t *testing.T) {
	for name, set := range map[string]string{
		"link revoked":        "slack_resolved_id = NULL",
		"link unconfirmed":    "slack_link_confirmed_at = NULL",
		"owner deactivated":   "is_active = false",
		"notifications off":   "slack_notify = false",
		"resolved id changed": "slack_resolved_id = 'UCHANGED' || substr(id::text, 1, 8)",
	} {
		t.Run(name, func(t *testing.T) {
			f := newCardFix(t)
			run := f.run(false)
			f.exec(`UPDATE users SET `+set+` WHERE id = $1`, f.userID)
			before := f.snapshot(run)
			_, err := f.press(run)
			if !errors.Is(err, ErrRunNotFound) || errors.Is(err, ErrGateTxNotStarted) {
				t.Fatalf("err = %v, want ErrRunNotFound", err)
			}
			f.requireUnchanged(run, before)
		})
	}
}

// A revocation committed while the press waits for the run lock is seen: the users row is read after
// the run lock, so the press is refused.
func TestCardCancelRevocationWhileWaitingLiveDB(t *testing.T) {
	f := newCardFix(t)
	run := f.run(false)
	holder, holderPid := f.holdRow(run)
	done := f.pressAsync(f.ctx, run)
	f.waitBlockedBy(holderPid, done)
	f.exec(`UPDATE users SET slack_notify = false WHERE id = $1`, f.userID)
	if err := holder.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	r := awaitPress(t, done)
	if !errors.Is(r.err, ErrRunNotFound) {
		t.Fatalf("press = %v, want ErrRunNotFound", r.err)
	}
	if v := f.view(run); v.status != "running" || v.stopKind != nil {
		t.Fatalf("run = %+v, want untouched", v)
	}
}

// A press whose run reaches a terminal state, an eval trial or holdout or a journaled pending outcome is refused
// with a typed error and writes nothing; the pending outcome is never discarded.
func TestCardCancelRunStateLiveDB(t *testing.T) {
	t.Run("terminal run", func(t *testing.T) {
		for _, status := range []string{"cancelled", "completed", "failed"} {
			t.Run(status, func(t *testing.T) {
				f := newCardFix(t)
				run := f.run(false)
				f.exec(`UPDATE runs SET status = $2, finished_at = now() WHERE id = $1`, run, status)
				before := f.snapshot(run)
				_, err := f.press(run)
				if !errors.Is(err, ErrRunTerminal) || errors.Is(err, ErrGateTxNotStarted) {
					t.Fatalf("err = %v, want ErrRunTerminal", err)
				}
				f.requireUnchanged(run, before)
			})
		}
	})
	t.Run("eval trial", func(t *testing.T) {
		f := newCardFix(t)
		run := f.run(false)
		f.exec(`UPDATE runs SET kind = 'eval_trial', issue_iid = NULL, report_only = true WHERE id = $1`, run)
		before := f.snapshot(run)
		_, err := f.press(run)
		if !errors.Is(err, ErrEvalInputNotAllowed) || errors.Is(err, ErrGateTxNotStarted) {
			t.Fatalf("err = %v, want ErrEvalInputNotAllowed", err)
		}
		f.requireUnchanged(run, before)
	})
	// An eval holdout's cancellation belongs to its eval (which revokes the attempt), so a queued
	// holdout reached through a Slack card is refused like a trial, with nothing written.
	t.Run("eval holdout", func(t *testing.T) {
		f := newCardFix(t)
		run := f.run(false)
		f.exec(`UPDATE runs SET kind = 'eval_holdout', issue_iid = NULL, report_only = true WHERE id = $1`, run)
		before := f.snapshot(run)
		_, err := f.press(run)
		if !errors.Is(err, ErrEvalInputNotAllowed) || errors.Is(err, ErrGateTxNotStarted) {
			t.Fatalf("err = %v, want ErrEvalInputNotAllowed", err)
		}
		f.requireUnchanged(run, before)
	})
	t.Run("pending terminal outcome", func(t *testing.T) {
		for name, live := range map[string]bool{"worker polls": true, "worker stale": false} {
			t.Run(name, func(t *testing.T) {
				f := newCardFix(t)
				run := f.run(live)
				f.exec(`INSERT INTO worker_active_runs (worker_id, run_id, claim_generation, phase, terminal_pending, terminal_pending_until, snapshot_epoch, reported_at)
					VALUES ($1, $2, 1, 'running', true, now() + interval '1 hour', 1, now())`, f.wkr.ID, run)
				before := f.snapshot(run)
				_, err := f.press(run)
				if !errors.Is(err, ErrOutcomePendingConfirmationRequired) || errors.Is(err, ErrGateTxNotStarted) {
					t.Fatalf("err = %v, want ErrOutcomePendingConfirmationRequired", err)
				}
				f.requireUnchanged(run, before)
				f.requireAllFree(run, f.wkr.ID)
			})
		}
	})
}

// The unlocked worker read only orders the locks: the decision is made on the locked run row, and only
// when its worker equals the one the read named. A worker that changed between the read and the lock
// (a different worker, one that appeared after the read saw none, one that was released after the
// read saw one) is ErrCardRetry with nothing written.
func TestCardCancelWorkerChangedBetweenProbeAndLockLiveDB(t *testing.T) {
	// Each case parks the press on the run lock held by a second session, which then changes the run's
	// worker and commits.
	t.Run("a different worker", func(t *testing.T) {
		f := newCardFix(t)
		run := f.run(false)
		w2 := f.secondWorker()
		holder, holderPid := f.holdRow(run)
		done := f.pressAsync(f.ctx, run)
		f.waitBlockedBy(holderPid, done)
		if _, err := holder.Exec(f.ctx, `UPDATE runs SET worker_id = $2 WHERE id = $1`, run, w2); err != nil {
			t.Fatal(err)
		}
		if err := holder.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		r := awaitPress(t, done)
		if !errors.Is(r.err, ErrCardRetry) || errors.Is(r.err, ErrGateTxNotStarted) {
			t.Fatalf("press = %v, want ErrCardRetry", r.err)
		}
		v := f.view(run)
		if v.status != "running" || v.stopKind != nil || v.stopReason != nil || v.workerID == nil || *v.workerID != w2 {
			t.Fatalf("run = %+v, want running on the new worker and nothing stamped", v)
		}
		if got := f.gcInputs(run); len(got) != 0 {
			t.Fatalf("inputs = %v, want none", got)
		}
		if got := f.bc.seen(); len(got) != 0 {
			t.Fatalf("published states %v", got)
		}
		f.requireAllFree(run, f.wkr.ID)
	})
	t.Run("the worker was released", func(t *testing.T) {
		f := newCardFix(t)
		run := f.run(false)
		holder, holderPid := f.holdRow(run)
		done := f.pressAsync(f.ctx, run)
		f.waitBlockedBy(holderPid, done)
		if _, err := holder.Exec(f.ctx, `UPDATE runs SET worker_id = NULL WHERE id = $1`, run); err != nil {
			t.Fatal(err)
		}
		if err := holder.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		r := awaitPress(t, done)
		if !errors.Is(r.err, ErrCardRetry) || errors.Is(r.err, ErrGateTxNotStarted) {
			t.Fatalf("press = %v, want ErrCardRetry", r.err)
		}
		v := f.view(run)
		if v.status != "running" || v.stopKind != nil || v.stopReason != nil || v.workerID != nil {
			t.Fatalf("run = %+v, want running, released, and nothing stamped", v)
		}
		if got := f.gcInputs(run); len(got) != 0 {
			t.Fatalf("inputs = %v, want none", got)
		}
		if got := f.bc.seen(); len(got) != 0 {
			t.Fatalf("published states %v", got)
		}
		f.requireAllFree(run, f.wkr.ID)
	})
	t.Run("a worker appeared after the read saw none", func(t *testing.T) {
		f := newCardFix(t)
		run := f.run(false)
		f.exec(`UPDATE runs SET worker_id = NULL WHERE id = $1`, run)
		holder, holderPid := f.holdRow(run)
		done := f.pressAsync(f.ctx, run)
		f.waitBlockedBy(holderPid, done)
		if _, err := holder.Exec(f.ctx, `UPDATE runs SET worker_id = $2 WHERE id = $1`, run, f.wkr.ID); err != nil {
			t.Fatal(err)
		}
		if err := holder.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		r := awaitPress(t, done)
		if !errors.Is(r.err, ErrCardRetry) {
			t.Fatalf("press = %v, want ErrCardRetry", r.err)
		}
		if v := f.view(run); v.status != "running" || v.stopKind != nil || v.workerID == nil {
			t.Fatalf("run = %+v, want running on the new worker and nothing stamped", v)
		}
	})
	t.Run("the worker row vanished before it was locked", func(t *testing.T) {
		f := newCardFix(t)
		tap := f.tap()
		run := f.run(false)
		w3 := f.secondWorker()
		f.exec(`UPDATE runs SET worker_id = $2 WHERE id = $1`, run, w3)
		deleted := false
		tap.after = func(name string) {
			if name == "GetRunWorkerRef" && !deleted {
				deleted = true
				f.exec(`DELETE FROM workers WHERE id = $1`, w3)
			}
		}
		before := f.view(run)
		_, err := f.press(run)
		if !deleted {
			t.Fatal("the worker was never deleted: the hook did not run")
		}
		if !errors.Is(err, ErrCardRetry) {
			t.Fatalf("press = %v, want ErrCardRetry", err)
		}
		if got := tap.sequence(); got[len(got)-1] != "GetWorkerForUpdate" {
			t.Fatalf("query sequence = %v, want it to end at the failed worker lock", got)
		}
		if v := f.view(run); v.status != before.status || v.stopKind != nil || v.stopReason != nil {
			t.Fatalf("run = %+v, want nothing stamped", v)
		}
	})
}

// A press cancelled while it waits for the run lock returns at once with the cancellation, and its
// session ends within lock_timeout, releasing the worker row it had locked, without writing anything.
func TestCardCancelMidStatementCancelLiveDB(t *testing.T) {
	f := newCardFix(t)
	run := f.run(false)
	before := f.snapshot(run)
	holder, holderPid := f.holdRow(run)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := f.pressAsync(ctx, run)
	pressPid := f.waitBlockedBy(holderPid, done)
	// Control: while it waits for the run lock the press holds the worker row it locked first.
	if err := f.nowait(`SELECT 1 FROM workers WHERE id = $1 FOR UPDATE NOWAIT`, f.wkr.ID); err == nil {
		t.Fatal("the worker row is free while the press waits for the run lock")
	}

	cancelledAt := time.Now()
	cancel()
	r := awaitPress(t, done)
	lockTimeout := cardTxProductionBounds().lock
	if elapsed := r.at.Sub(cancelledAt); elapsed >= lockTimeout {
		t.Fatalf("the press returned %v after its context was cancelled, want under the %v lock_timeout", elapsed, lockTimeout)
	}
	if !errors.Is(r.err, context.Canceled) || !errors.Is(r.err, ErrGateTxNotStarted) || errors.Is(r.err, ErrCommitUncertain) {
		t.Fatalf("press = %v, want ErrGateTxNotStarted wrapping context.Canceled", r.err)
	}
	if !f.waitBackendGone(pressPid, lockTimeout+1500*time.Millisecond) {
		t.Fatal("the cancelled press's session outlived lock_timeout")
	}
	if err := f.nowait(`SELECT 1 FROM workers WHERE id = $1 FOR UPDATE NOWAIT`, f.wkr.ID); err != nil {
		t.Fatalf("the worker row is still locked after the session ended: %v", err)
	}
	if err := holder.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requireUnchanged(run, before)
}

// A press cancelled between statements, with its connection healthy, rolls back on a context that is
// not cancelled: the backend stays, idle, with no lock, and the connection returns to the pool.
func TestCardCancelCancelBetweenStatementsLiveDB(t *testing.T) {
	f := newCardFix(t)
	run := f.run(false)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	var pid int32
	ran := false
	err := f.svc.runLockedCardTx(ctx, f.userID, run, f.anchorOf(run), true,
		func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return err
			}
			cancel()
			return ctx.Err()
		},
		func(context.Context, pgx.Tx, *store.Queries, store.Run) error { ran = true; return nil })
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrGateTxNotStarted) || ran {
		t.Fatalf("err = %v ran = %v, want ErrGateTxNotStarted wrapping context.Canceled and fn not run", err, ran)
	}
	if pid == 0 || !f.backendExists(pid) {
		t.Fatalf("backend %d ended, want it returned to the pool", pid)
	}
	var state string
	if err := f.probe.QueryRow(f.ctx, `SELECT state FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&state); err != nil || state != "idle" {
		t.Fatalf("backend state = %q (%v), want idle", state, err)
	}
	var locks int
	if err := f.probe.QueryRow(f.ctx, `SELECT count(*) FROM pg_locks WHERE pid = $1`, pid).Scan(&locks); err != nil || locks != 0 {
		t.Fatalf("backend holds %d pg_locks rows (%v), want none", locks, err)
	}
}

// With no CancelRequest, no ROLLBACK and no close, only the server timers can end a session whose
// client stopped (its goroutine blocked forever, no context deadline). Each case arms one small
// timer and leaves the others at 20 s: the session must end within that timer plus a slack, and
// every row lock it held must go with it.
func TestCardCancelServerTimersEndAbandonedSessionLiveDB(t *testing.T) {
	const slack = 1500 * time.Millisecond
	cases := []struct {
		name   string
		b      cardTxBounds
		bound  time.Duration
		pg17up bool
	}{
		{"idle_in_transaction_session_timeout", cardTxBounds{lock: 20 * time.Second, statement: 20 * time.Second, idle: 300 * time.Millisecond, transaction: 20 * time.Second}, 300 * time.Millisecond, false},
		// transaction_timeout counts from the statement that sets it, so it must also cover the
		// transaction's own statements before the hook; a second keeps a loaded runner from ending the
		// session before the hook is reached.
		{"transaction_timeout", cardTxBounds{lock: 20 * time.Second, statement: 20 * time.Second, idle: 20 * time.Second, transaction: time.Second}, time.Second, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCardFix(t)
			if tc.pg17up {
				var version int
				if err := f.pool.QueryRow(f.ctx, `SELECT current_setting('server_version_num')::int`).Scan(&version); err != nil {
					t.Fatal(err)
				}
				if version < terminalPG17 {
					t.Skipf("transaction_timeout needs PostgreSQL 17 (server_version_num %d)", version)
				}
			}
			run := f.run(false)
			b := tc.b
			f.svc.cardTx.bounds = &b

			pidCh := make(chan int32, 1)
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- f.svc.runLockedCardTx(context.Background(), f.userID, run, f.anchorOf(run), true, nil,
					func(ctx context.Context, tx pgx.Tx, _ *store.Queries, _ store.Run) error {
						var pid int32
						if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
							return err
						}
						pidCh <- pid
						<-release
						return nil
					})
			}()
			var pid int32
			select {
			case pid = <-pidCh:
			case err := <-done:
				t.Fatalf("the transaction ended before its hook was reached: %v", err)
			case <-time.After(10 * time.Second):
				close(release)
				t.Fatal("the hook was never reached")
			}
			stalled := time.Now()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()

			// Control: within its bound the session holds all four row locks.
			for _, l := range f.cardLocks(run, f.wkr.ID) {
				err := f.nowait(l.sql, l.args...)
				if err == nil && time.Since(stalled) < tc.bound/2 {
					t.Fatalf("the %s row is free %v into the stall, want it held", l.name, time.Since(stalled))
				}
			}
			if !f.waitBackendGone(pid, tc.bound+slack-time.Since(stalled)) {
				t.Fatalf("the session was still alive %v into the stall (bound %v)", time.Since(stalled), tc.bound)
			}
			t.Logf("session ended by the server %v into the stall (bound %v), client still blocked", time.Since(stalled), tc.bound)
			f.requireAllFree(run, f.wkr.ID)

			close(release)
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("the transaction committed although its session was ended")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the transaction did not return after its hook was released")
			}
		})
	}
}

// A press that waits on a stuck lock holder is ended by the server: lock_timeout (or, when it is the
// smaller bound, statement_timeout) fails the wait, and the press reports a definite not-written
// outcome whose cause is the *pgconn.PgError.
func TestCardCancelLockWaitBoundsLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    cardTxBounds
		code string
	}{
		{"lock_timeout", cardTxBounds{lock: 300 * time.Millisecond, statement: 20 * time.Second, idle: 20 * time.Second, transaction: 20 * time.Second}, "55P03"},
		{"statement_timeout", cardTxBounds{lock: 20 * time.Second, statement: 300 * time.Millisecond, idle: 20 * time.Second, transaction: 20 * time.Second}, "57014"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCardFix(t)
			run := f.run(false)
			before := f.snapshot(run)
			b := tc.b
			f.svc.cardTx.bounds = &b
			holder, _ := f.holdRow(run)
			start := time.Now()
			_, err := f.press(run)
			elapsed := time.Since(start)
			var pgErr *pgconn.PgError
			if !errors.Is(err, ErrGateTxNotStarted) || errors.Is(err, ErrCommitUncertain) || !errors.As(err, &pgErr) || pgErr.Code != tc.code {
				t.Fatalf("press = %v, want ErrGateTxNotStarted wrapping SQLSTATE %s", err, tc.code)
			}
			if elapsed < 250*time.Millisecond || elapsed > 3*time.Second {
				t.Fatalf("the press waited %v for a 300ms bound", elapsed)
			}
			f.requireAllFree(run, f.wkr.ID, "run")
			if err := holder.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.requireUnchanged(run, before)
		})
	}
}

// A statement that fails inside the card transaction aborts it, and the server releases every row lock
// it held at that moment, before the client rolls back. The aborted block stays open until the client
// ends it: the transaction-local bounds are reverted with the abort, so no timer ends it, which is
// why the deferred rollback of runLockedCardTx matters.
func TestCardCancelFailedStatementReleasesLocksLiveDB(t *testing.T) {
	f := newCardFix(t)
	run := f.run(false)
	other := f.run(false)
	f.holdRow(other)
	b := cardTxBounds{lock: 300 * time.Millisecond, statement: 20 * time.Second, idle: 300 * time.Millisecond, transaction: 20 * time.Second}
	f.svc.cardTx.bounds = &b

	type reached struct {
		pid     int32
		stmtErr error
	}
	reachedCh := make(chan reached, 1)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.svc.runLockedCardTx(context.Background(), f.userID, run, f.anchorOf(run), true, nil,
			func(ctx context.Context, tx pgx.Tx, _ *store.Queries, _ store.Run) error {
				var r reached
				if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&r.pid); err != nil {
					return err
				}
				_, r.stmtErr = tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, other)
				reachedCh <- r
				<-release
				return r.stmtErr
			})
	}()
	var r reached
	select {
	case r = <-reachedCh:
	case err := <-done:
		t.Fatalf("the transaction ended before its hook was reached: %v", err)
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the hook was never reached")
	}
	var pgErr *pgconn.PgError
	if !errors.As(r.stmtErr, &pgErr) || pgErr.Code != "55P03" {
		close(release)
		t.Fatalf("the in-flight statement = %v, want a 55P03 lock wait", r.stmtErr)
	}
	f.requireAllFree(run, f.wkr.ID)
	var state string
	if err := f.probe.QueryRow(f.ctx, `SELECT state FROM pg_stat_activity WHERE pid = $1`, r.pid).Scan(&state); err != nil || state != "idle in transaction (aborted)" {
		close(release)
		t.Fatalf("session state = %q (%v), want an aborted transaction block still open", state, err)
	}
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, ErrGateTxNotStarted) || !errors.As(err, &pgErr) {
			t.Fatalf("transaction = %v, want ErrGateTxNotStarted wrapping the 55P03", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the transaction did not return after its hook was released")
	}
	if !f.waitBackendGone(r.pid, 100*time.Millisecond) && f.probe.QueryRow(f.ctx, `SELECT state FROM pg_stat_activity WHERE pid = $1`, r.pid).Scan(&state) == nil && state != "idle" {
		t.Fatalf("session state = %q after the deferred rollback, want idle", state)
	}
}

// ---------------------------------------------------------------------------------------------
// Transaction boundary, OnCommitted, open pull request, lock-strength and race coverage
// (PRD #4846 m1 unit 1a).
// ---------------------------------------------------------------------------------------------

// cardEvents is an ordered, concurrency-safe log shared by a press's OnCommitted callback and the
// recording broadcaster.
type cardEvents struct {
	mu   sync.Mutex
	list []string
}

func (e *cardEvents) add(s string) {
	e.mu.Lock()
	e.list = append(e.list, s)
	e.mu.Unlock()
}

func (e *cardEvents) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.list...)
}

// cardOrderBcast is the fixture broadcaster that also logs every published state into events.
type cardOrderBcast struct {
	gateBcast
	ev *cardEvents
}

func (b *cardOrderBcast) PublishState(id uuid.UUID, s string) {
	b.ev.add("PublishState:" + s)
	b.gateBcast.PublishState(id, s)
}

// recordEvents installs the ordering broadcaster on the fixture service and returns its log.
func (f *cardFix) recordEvents() *cardEvents {
	ev := &cardEvents{}
	b := &cardOrderBcast{ev: ev}
	f.svc.SetBroadcaster(b)
	f.bc = &b.gateBcast
	return ev
}

func cardStr(s string) *string { return &s }

// cardUnit is the committed unit of a Cancel press as another session reads it: the run's status and
// stop stamp plus its cancel inputs.
type cardUnit struct {
	Status       string   `json:"status"`
	StopKind     *string  `json:"stop_kind"`
	StopReason   *string  `json:"stop_reason"`
	CancelBodies []string `json:"cancel_bodies"`
}

// visibleUnit reads the whole unit in ONE statement on the dedicated probe connection, a session
// other than the press's, so what it returns is what another session sees at a single snapshot.
func (f *cardFix) visibleUnit(run uuid.UUID) cardUnit {
	f.t.Helper()
	var raw string
	err := f.probe.QueryRow(f.ctx, `SELECT jsonb_build_object(
		'status', r.status, 'stop_kind', r.stop_kind, 'stop_reason', r.stop_reason,
		'cancel_bodies', (SELECT coalesce(jsonb_agg(coalesce(i.body, '') ORDER BY i.id), '[]'::jsonb) FROM run_user_inputs i WHERE i.run_id = r.id AND i.kind = 'cancel'))::text
		FROM runs r WHERE r.id = $1`, run).Scan(&raw)
	if err != nil {
		f.t.Fatalf("read the unit: %v", err)
	}
	var u cardUnit
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		f.t.Fatalf("decode %s: %v", raw, err)
	}
	return u
}

// runRow is the run's whole row as text, for a before/after comparison that ignores nothing.
func (f *cardFix) runRow(run uuid.UUID) string {
	f.t.Helper()
	var out string
	if err := f.pool.QueryRow(f.ctx, `SELECT to_jsonb(r)::text FROM runs r WHERE r.id = $1`, run).Scan(&out); err != nil {
		f.t.Fatalf("read the run row: %v", err)
	}
	return out
}

// pressWith presses Cancel on run with an explicit anchor.
func (f *cardFix) pressWith(run uuid.UUID, a CardAnchor) (SubmitInputResult, error) {
	f.t.Helper()
	return f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", a)
}

// holdWriter opens a second session, runs write in a transaction it leaves uncommitted and returns
// the transaction with its backend pid. Its row locks stay held until the caller ends it.
func (f *cardFix) holdWriter(write func(ctx context.Context, q *store.Queries) error) (pgx.Tx, int32) {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if err := write(f.ctx, store.New(tx)); err != nil {
		f.t.Fatalf("uncommitted write: %v", err)
	}
	var pid int32
	if err := tx.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		f.t.Fatal(err)
	}
	return tx, pid
}

// recordCheckpointDeletes wires the checkpoint-retention seams onto the fixture service with a
// recording delete seam, run inline, and returns the recorded calls. The forge is never contacted:
// the delete seam is the only forge-side call a terminal transition can make.
func (f *cardFix) recordCheckpointDeletes() func() []pushbroker.DeleteOptions {
	var (
		mu    sync.Mutex
		calls []pushbroker.DeleteOptions
	)
	f.svc.SetForgeBaseURLAllowed(func(u string) bool { return u == "https://forge.e2e" })
	f.svc.SetBackground(func(fn func()) { fn() })
	f.svc.SetRetentionLockPool(f.pool)
	f.svc.SetDeleteCheckpointFn(func(_ context.Context, o pushbroker.DeleteOptions) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, o)
		return nil
	})
	return func() []pushbroker.DeleteOptions {
		mu.Lock()
		defer mu.Unlock()
		return append([]pushbroker.DeleteOptions(nil), calls...)
	}
}

// mrColumns is every merge-request column of the run (mr_*), as a text map.
func (f *cardFix) mrColumns(run uuid.UUID) string {
	f.t.Helper()
	var out string
	if err := f.pool.QueryRow(f.ctx, `SELECT coalesce(jsonb_object_agg(key, value ORDER BY key), '{}'::jsonb)::text
		FROM runs r, jsonb_each(to_jsonb(r)) WHERE r.id = $1 AND key LIKE 'mr\_%'`, run).Scan(&out); err != nil {
		f.t.Fatalf("read the merge-request columns: %v", err)
	}
	return out
}

// The transaction boundary of a Cancel press, for the server-side and the live-poller arm: through the
// beforeCommit hook, which runs after every write and immediately before COMMIT, another session sees
// none of the unit; after COMMIT it sees all of it in one statement; a hook error and a request
// cancelled after the writes leave nothing and no lock.
func TestCardCancelTransactionBoundaryLiveDB(t *testing.T) {
	const reason = "cancelled from Slack"
	for _, mode := range []struct {
		name string
		live bool
		// committed is the whole unit once COMMIT has returned.
		committed cardUnit
		// inTx reports whether the press's own session sees its writes at the hook.
		inTx func(store.Run) bool
	}{
		{"server side", false,
			cardUnit{Status: "cancelled", StopKind: cardStr("cancelled"), StopReason: cardStr(reason), CancelBodies: []string{}},
			func(r store.Run) bool { return r.Status == "cancelled" && r.StopKind.String == "cancelled" }},
		{"live poller", true,
			cardUnit{Status: "running", StopKind: cardStr("cancelled"), StopReason: cardStr(reason), CancelBodies: []string{reason}},
			func(r store.Run) bool { return r.Status == "running" && r.StopKind.String == "cancelled" }},
	} {
		unchanged := cardUnit{Status: "running", CancelBodies: []string{}}
		t.Run(mode.name, func(t *testing.T) {
			t.Run("invisible until COMMIT, then visible together", func(t *testing.T) {
				f := newCardFix(t)
				run := f.run(mode.live)
				if got := f.visibleUnit(run); !reflect.DeepEqual(got, unchanged) {
					t.Fatalf("before the press the unit is %+v, want %+v", got, unchanged)
				}
				var (
					hookRan   int
					duringTx  cardUnit
					ownerView store.Run
				)
				f.svc.cardTx.beforeCommit = func(ctx context.Context, q *store.Queries) error {
					hookRan++
					var err error
					if ownerView, err = q.GetRunByID(ctx, run); err != nil {
						return err
					}
					duringTx = f.visibleUnit(run)
					return nil
				}
				if _, err := f.press(run); err != nil {
					t.Fatalf("press = %v", err)
				}
				if hookRan != 1 {
					t.Fatalf("beforeCommit ran %d times, want 1", hookRan)
				}
				if !mode.inTx(ownerView) {
					t.Fatalf("at the hook the press's own session sees %+v, want its writes in place", ownerView)
				}
				if !reflect.DeepEqual(duringTx, unchanged) {
					t.Fatalf("at the hook another session sees %+v, want none of the unit (%+v)", duringTx, unchanged)
				}
				if got := f.visibleUnit(run); !reflect.DeepEqual(got, mode.committed) {
					t.Fatalf("after COMMIT another session sees %+v, want %+v", got, mode.committed)
				}
			})

			t.Run("a hook error leaves nothing", func(t *testing.T) {
				f := newCardFix(t)
				run := f.run(mode.live)
				before := f.snapshot(run)
				committed := 0
				boom := errors.New("hook failed after the writes")
				f.svc.cardTx.beforeCommit = func(context.Context, *store.Queries) error { return boom }
				a := f.anchorOf(run)
				a.OnCommitted = func() { committed++ }
				_, err := f.pressWith(run, a)
				if !errors.Is(err, ErrGateTxNotStarted) || !errors.Is(err, boom) || errors.Is(err, ErrCommitUncertain) {
					t.Fatalf("press = %v, want ErrGateTxNotStarted wrapping the hook error", err)
				}
				if got := f.visibleUnit(run); !reflect.DeepEqual(got, unchanged) {
					t.Fatalf("the unit is %+v after the aborted press, want %+v", got, unchanged)
				}
				f.requireUnchanged(run, before)
				f.requireAllFree(run, f.wkr.ID)
				if committed != 0 {
					t.Fatalf("OnCommitted ran %d times for a press that did not commit", committed)
				}
			})

			t.Run("a request cancelled after the writes leaves nothing and no lock", func(t *testing.T) {
				f := newCardFix(t)
				run := f.run(mode.live)
				before := f.snapshot(run)
				ctx, cancel := context.WithCancel(f.ctx)
				defer cancel()
				committed := 0
				f.svc.cardTx.beforeCommit = func(context.Context, *store.Queries) error { cancel(); return nil }
				a := f.anchorOf(run)
				a.OnCommitted = func() { committed++ }
				_, err := f.svc.CancelFromCard(ctx, f.userID, run, reason, a)
				if err == nil || !errors.Is(err, context.Canceled) || !errors.Is(err, ErrGateTxNotStarted) {
					t.Fatalf("press = %v, want ErrGateTxNotStarted wrapping context.Canceled", err)
				}
				if got := f.visibleUnit(run); !reflect.DeepEqual(got, unchanged) {
					t.Fatalf("the unit is %+v after the cancelled press, want %+v", got, unchanged)
				}
				f.requireUnchanged(run, before)
				// The run, anchor, owner and worker rows are all free again: the rollback ran on a context
				// that outlives the cancelled request.
				f.requireAllFree(run, f.wkr.ID)
				if committed != 0 {
					t.Fatalf("OnCommitted ran %d times for a cancelled press", committed)
				}
			})
		})
	}
}

// The operation deadline ends a press that waits on a lock past it, even when the server-side bounds
// are far larger, and the press's other locks go with its rollback.
func TestCardCancelOperationDeadlineLiveDB(t *testing.T) {
	f := newCardFix(t)
	run := f.run(false)
	before := f.snapshot(run)
	b := cardTxBounds{lock: 20 * time.Second, statement: 20 * time.Second, idle: 20 * time.Second, transaction: 20 * time.Second}
	f.svc.cardTx.bounds = &b
	f.svc.cardTx.operationTimeout = 300 * time.Millisecond
	holder, holderPid := f.holdRow(run)

	start := time.Now()
	done := f.pressAsync(f.ctx, run)
	pressPid := f.waitBlockedBy(holderPid, done)
	r := awaitPress(t, done)
	elapsed := r.at.Sub(start)
	if !errors.Is(r.err, ErrGateTxNotStarted) || !errors.Is(r.err, context.DeadlineExceeded) || errors.Is(r.err, ErrCommitUncertain) {
		t.Fatalf("press = %v, want ErrGateTxNotStarted wrapping context.DeadlineExceeded", r.err)
	}
	if elapsed < 250*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("the press waited %v for a 300ms operation deadline (server bounds 20s)", elapsed)
	}
	if !f.waitBackendGone(pressPid, 3*time.Second) {
		t.Fatal("the press's backend outlived its operation deadline")
	}
	f.requireAllFree(run, f.wkr.ID, "run")
	if err := holder.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requireUnchanged(run, before)
}

// OnCommitted runs after COMMIT (another session already sees the unit) and, on the server-side arm,
// before the terminal fan-out; the live-poller arm has no fan-out. It never runs for a refusal or a
// failure before COMMIT.
func TestCardCancelOnCommittedLiveDB(t *testing.T) {
	const reason = "cancelled from Slack"
	t.Run("server side: after COMMIT, before the fan-out", func(t *testing.T) {
		f := newCardFix(t)
		ev := f.recordEvents()
		run := f.run(false)
		a := f.anchorOf(run)
		a.OnCommitted = func() { ev.add("OnCommitted(" + f.visibleUnit(run).Status + ")") }
		res, err := f.pressWith(run, a)
		if err != nil || !res.ServerSide {
			t.Fatalf("press = %+v, %v; want a server-side cancel", res, err)
		}
		want := []string{"OnCommitted(cancelled)", "PublishState:cancelled"}
		if got := ev.all(); !reflect.DeepEqual(got, want) {
			t.Fatalf("events = %v, want %v", got, want)
		}
	})

	t.Run("live poller: returns normally and enqueues the cancel", func(t *testing.T) {
		f := newCardFix(t)
		ev := f.recordEvents()
		run := f.run(true)
		calls := 0
		a := f.anchorOf(run)
		a.OnCommitted = func() {
			calls++
			u := f.visibleUnit(run)
			ev.add(fmt.Sprintf("OnCommitted(%s,%s,%v)", u.Status, strOf(u.StopReason), u.CancelBodies))
		}
		res, err := f.pressWith(run, a)
		if err != nil || res.ServerSide {
			t.Fatalf("press = %+v, %v; want a normal return that enqueued the cancel (ServerSide false)", res, err)
		}
		if calls != 1 {
			t.Fatalf("OnCommitted ran %d times, want 1", calls)
		}
		want := []string{"OnCommitted(running,cancelled from Slack,[cancelled from Slack])"}
		if got := ev.all(); !reflect.DeepEqual(got, want) {
			t.Fatalf("events = %v, want %v (OnCommitted only: a live-poller cancel has no fan-out)", got, want)
		}
		if v := f.view(run); strOf(v.stopReason) != reason {
			t.Fatalf("stop_reason = %q, want %q", strOf(v.stopReason), reason)
		}
	})

	t.Run("a refusal or failure never calls it", func(t *testing.T) {
		cases := []struct {
			name  string
			setup func(f *cardFix) (uuid.UUID, CardAnchor)
			want  error
		}{
			{"terminal run", func(f *cardFix) (uuid.UUID, CardAnchor) {
				run := f.run(false)
				f.exec(`UPDATE runs SET status = 'cancelled', finished_at = now() WHERE id = $1`, run)
				return run, f.anchorOf(run)
			}, ErrRunTerminal},
			{"another Slack member", func(f *cardFix) (uuid.UUID, CardAnchor) {
				run := f.run(false)
				_, other := f.otherOwner()
				a := f.anchorOf(run)
				a.PresserSlackID = other
				return run, a
			}, ErrRunNotFound},
			{"anchor moved", func(f *cardFix) (uuid.UUID, CardAnchor) {
				run := f.run(false)
				a := f.anchorOf(run)
				a.RootTS = "root-other"
				return run, a
			}, ErrCardAnchorMoved},
			{"delivery invalidated", func(f *cardFix) (uuid.UUID, CardAnchor) {
				run := f.run(false)
				f.gfInvalidate(run)
				return run, f.anchorOf(run)
			}, ErrCardDeliveryInvalidated},
			{"pending terminal outcome", func(f *cardFix) (uuid.UUID, CardAnchor) {
				run := f.run(false)
				f.exec(`INSERT INTO worker_active_runs (worker_id, run_id, claim_generation, phase, terminal_pending, terminal_pending_until, snapshot_epoch, reported_at)
					VALUES ($1, $2, 1, 'running', true, now() + interval '1 hour', 1, now())`, f.wkr.ID, run)
				return run, f.anchorOf(run)
			}, ErrOutcomePendingConfirmationRequired},
			{"eval trial", func(f *cardFix) (uuid.UUID, CardAnchor) {
				run := f.run(false)
				f.exec(`UPDATE runs SET kind = 'eval_trial', issue_iid = NULL, report_only = true WHERE id = $1`, run)
				return run, f.anchorOf(run)
			}, ErrEvalInputNotAllowed},
			{"absent run", func(f *cardFix) (uuid.UUID, CardAnchor) {
				run := f.run(false)
				return uuid.New(), f.anchorOf(run)
			}, ErrRunNotFound},
			{"failure before COMMIT", func(f *cardFix) (uuid.UUID, CardAnchor) {
				run := f.run(false)
				f.svc.cardTx.beforeCommit = func(context.Context, *store.Queries) error { return errors.New("hook failed") }
				return run, f.anchorOf(run)
			}, ErrGateTxNotStarted},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newCardFix(t)
				ev := f.recordEvents()
				run, a := tc.setup(f)
				calls := 0
				a.OnCommitted = func() { calls++ }
				_, err := f.svc.CancelFromCard(f.ctx, f.userID, run, reason, a)
				if !errors.Is(err, tc.want) {
					t.Fatalf("press = %v, want %v", err, tc.want)
				}
				if calls != 0 {
					t.Fatalf("OnCommitted ran %d times for a press that was refused", calls)
				}
				if got := ev.all(); len(got) != 0 {
					t.Fatalf("events = %v, want none", got)
				}
			})
		}
	})
}

// A run carrying an open pull request cancelled from the card keeps every merge-request column: the
// press never touches the PR, and the only forge-side call of the terminal fan-out is the recorded
// checkpoint-ref delete. The delete does not show that the fan-out ran on a live context: the
// retention path runs on retentionBookkeepingCtx, detached from the request. The scope settle does
// (TestCardCancelSettlesTheScopeInputLiveDB).
func TestCardCancelOpenPullRequestLiveDB(t *testing.T) {
	const tip = "3333333333333333333333333333333333333333"
	seed := func(f *cardFix, live bool) uuid.UUID {
		run := f.run(live)
		f.exec(`UPDATE runs SET mr_iid = 7, mr_state = 'opened', mr_web_url = 'https://forge.e2e/g/gate1795/-/merge_requests/7',
			checkpoint_tip = $2, checkpoint_tip_at = now() WHERE id = $1`, run, tip)
		return run
	}

	t.Run("server side", func(t *testing.T) {
		f := newCardFix(t)
		deletes := f.recordCheckpointDeletes()
		run := seed(f, false)
		before := f.mrColumns(run)
		if !strings.Contains(before, `"mr_state": "opened"`) {
			t.Fatalf("the fixture run has merge-request columns %s, want an open pull request", before)
		}
		res, err := f.press(run)
		if err != nil || !res.ServerSide {
			t.Fatalf("press = %+v, %v; want a server-side cancel", res, err)
		}
		if after := f.mrColumns(run); after != before {
			t.Fatalf("the merge-request columns changed:\nbefore %s\nafter  %s", before, after)
		}
		if v := f.view(run); v.status != "cancelled" {
			t.Fatalf("run = %+v, want cancelled", v)
		}
		calls := deletes()
		if len(calls) != 1 {
			t.Fatalf("forge-side calls = %d (%+v), want exactly the one checkpoint-ref delete", len(calls), calls)
		}
		if c := calls[0]; c.ExpectedOldTip != tip || c.CheckpointKey != "agent/issue-"+fmt.Sprint(f.issueOf(run)) {
			t.Fatalf("delete = {key %q tip %q}, want the run's issue branch checkpoint at %s", c.CheckpointKey, c.ExpectedOldTip, tip)
		}
	})

	t.Run("live poller", func(t *testing.T) {
		f := newCardFix(t)
		deletes := f.recordCheckpointDeletes()
		run := seed(f, true)
		before := f.mrColumns(run)
		if _, err := f.press(run); err != nil {
			t.Fatal(err)
		}
		if after := f.mrColumns(run); after != before {
			t.Fatalf("the merge-request columns changed:\nbefore %s\nafter  %s", before, after)
		}
		if calls := deletes(); len(calls) != 0 {
			t.Fatalf("an enqueued cancel made forge-side calls %+v, want none (the run is not terminal yet)", calls)
		}
	})
}

// cardScopePending is how scopeDispositions reads a scope audit row nobody has settled.
const cardScopePending = "<pending>"

// scopeDispositions is the disposition of each of run's scope audit rows, oldest first.
func (f *cardFix) scopeDispositions(run uuid.UUID) []string {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT coalesce(disposition, $2) FROM run_user_inputs WHERE run_id = $1 AND kind = 'scope' ORDER BY id`, run, cardScopePending)
	if err != nil {
		f.t.Fatalf("read the scope inputs: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			f.t.Fatalf("scan a scope input: %v", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatalf("read the scope inputs: %v", err)
	}
	return out
}

// A server-side Cancel from the card settles the run's pending scope input 'declined', as a web cancel
// does (PRD #634 follow-up). The settle is a write of the terminal fan-out, which runs after the
// press's transaction has ended: it fails, with only a logged warning and no error to the press, when
// the context it was given has ended with the transaction, and the audit row would stay pending. So
// this is what pins that the cancel arm and its fan-out run on a live context. A live-poller press
// has no fan-out: the worker's own terminal report settles the row later, so it stays pending.
func TestCardCancelSettlesTheScopeInputLiveDB(t *testing.T) {
	seed := func(t *testing.T, f *cardFix, live bool) uuid.UUID {
		t.Helper()
		run := f.run(live)
		if _, err := f.q.CreateScopeCeilingInput(f.ctx, store.CreateScopeCeilingInputParams{
			RunID: run, Body: pgconv.TextOrNull("1"), ScopeCeiling: pgInt4(1),
		}); err != nil {
			t.Fatalf("CreateScopeCeilingInput: %v", err)
		}
		if got := f.scopeDispositions(run); !reflect.DeepEqual(got, []string{cardScopePending}) {
			t.Fatalf("scope inputs before the press = %v, want exactly one pending row", got)
		}
		return run
	}

	t.Run("server side", func(t *testing.T) {
		f := newCardFix(t)
		run := seed(t, f, false)
		res, err := f.press(run)
		if err != nil || !res.ServerSide {
			t.Fatalf("press = %+v, %v; want a server-side cancel", res, err)
		}
		if v := f.view(run); v.status != "cancelled" {
			t.Fatalf("run = %+v, want cancelled", v)
		}
		if got := f.scopeDispositions(run); !reflect.DeepEqual(got, []string{"declined"}) {
			t.Fatalf("scope inputs after the press = %v, want the one row settled declined", got)
		}
	})

	t.Run("live poller", func(t *testing.T) {
		f := newCardFix(t)
		run := seed(t, f, true)
		if res, err := f.press(run); err != nil || res.ServerSide {
			t.Fatalf("press = %+v, %v; want an enqueued cancel", res, err)
		}
		if got := f.scopeDispositions(run); !reflect.DeepEqual(got, []string{cardScopePending}) {
			t.Fatalf("scope inputs after an enqueued cancel = %v, want the row still pending (the worker settles it)", got)
		}
	})
}

// issueOf is the run's issue number.
func (f *cardFix) issueOf(run uuid.UUID) int64 {
	f.t.Helper()
	var iid int64
	if err := f.pool.QueryRow(f.ctx, `SELECT issue_iid FROM runs WHERE id = $1`, run).Scan(&iid); err != nil {
		f.t.Fatal(err)
	}
	return iid
}

// A revocation that is NOT YET COMMITTED when the press reaches the owner's row makes the press wait
// for it: the presser's link is held FOR SHARE, which conflicts with the non-key UPDATE every
// revocation is. Once the revocation commits the press is refused and wrote nothing. A weaker row lock
// (FOR KEY SHARE, which a non-key UPDATE does not conflict with) or a plain read lets the press commit
// a cancel for a presser whose link was revoked: TestCardCancelRevocationWhileWaitingLiveDB cannot see
// that, because there the revocation is committed before the owner's row is read. The competitor is a
// plain non-key UPDATE (ClearUserSlackLink, SetUserSlackNotify); the vault's SetUserActive takes the
// row FOR UPDATE and would conflict with any share mode.
func TestCardCancelWaitsForAnUncommittedRevocationLiveDB(t *testing.T) {
	revocations := map[string]func(f *cardFix) func(ctx context.Context, q *store.Queries) error{
		"ClearUserSlackLink": func(f *cardFix) func(context.Context, *store.Queries) error {
			return func(ctx context.Context, q *store.Queries) error {
				n, err := q.ClearUserSlackLink(ctx, pgconv.TextOrNull(f.slack))
				if err == nil && n != 1 {
					err = fmt.Errorf("ClearUserSlackLink changed %d rows, want 1", n)
				}
				return err
			}
		},
		"SetUserSlackNotify off": func(f *cardFix) func(context.Context, *store.Queries) error {
			return func(ctx context.Context, q *store.Queries) error {
				_, err := q.SetUserSlackNotify(ctx, store.SetUserSlackNotifyParams{ID: f.userID, SlackNotify: false})
				return err
			}
		},
	}
	for name, revoke := range revocations {
		t.Run(name, func(t *testing.T) {
			f := newCardFix(t)
			run := f.run(false)
			committed := 0
			a := f.anchorOf(run)
			a.OnCommitted = func() { committed++ }
			beforeRun := f.runRow(run)
			writer, writerPid := f.holdWriter(revoke(f))

			done := make(chan pressOutcome, 1)
			go func() {
				res, err := f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", a)
				done <- pressOutcome{res, err, time.Now()}
			}()
			f.waitBlockedBy(writerPid, done)
			// It waits at the owner's row, the last lock of the order: the worker, run and anchor rows
			// are already held by the waiting press.
			for _, l := range f.cardLocks(run, f.wkr.ID)[:3] {
				if err := f.nowait(l.sql, l.args...); err == nil {
					t.Fatalf("the %s row is free while the press waits at the owner's row", l.name)
				}
			}
			if err := writer.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
			r := awaitPress(t, done)
			if !errors.Is(r.err, ErrRunNotFound) || errors.Is(r.err, ErrGateTxNotStarted) {
				t.Fatalf("press = %v, want ErrRunNotFound once the revocation committed", r.err)
			}
			if got := f.runRow(run); got != beforeRun {
				t.Fatalf("a refused press wrote:\nbefore %s\nafter  %s", beforeRun, got)
			}
			if got := f.gcInputs(run); len(got) != 0 {
				t.Fatalf("a refused press wrote inputs %v", got)
			}
			if got := f.bc.seen(); len(got) != 0 {
				t.Fatalf("a refused press published %v", got)
			}
			if committed != 0 {
				t.Fatalf("OnCommitted ran %d times for a refused press", committed)
			}
			f.requireAllFree(run, f.wkr.ID)
		})
	}
}

// An invalidation that is not yet committed when the press reaches the anchor makes the press wait on
// the anchor row lock; once it commits, the press is refused as an invalidated card and wrote nothing.
// A plain read of the anchor would let the press cancel on a card that is being replaced. The owner's
// row is not locked yet while it waits: the anchor comes before the users row.
func TestCardCancelWaitsForAnUncommittedInvalidationLiveDB(t *testing.T) {
	f := newCardFix(t)
	run := f.run(false)
	beforeRun := f.runRow(run)
	committed := 0
	a := f.anchorOf(run)
	a.OnCommitted = func() { committed++ }
	writer, writerPid := f.holdWriter(func(ctx context.Context, q *store.Queries) error {
		_, err := q.InvalidateSlackRunDelivery(ctx, store.InvalidateSlackRunDeliveryParams{RunID: run, ChannelID: a.ChannelID, RootTs: a.RootTS})
		return err
	})

	done := make(chan pressOutcome, 1)
	go func() {
		res, err := f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", a)
		done <- pressOutcome{res, err, time.Now()}
	}()
	f.waitBlockedBy(writerPid, done)
	locks := f.cardLocks(run, f.wkr.ID)
	for _, l := range locks[:2] { // worker, run
		if err := f.nowait(l.sql, l.args...); err == nil {
			t.Fatalf("the %s row is free while the press waits at the anchor", l.name)
		}
	}
	if err := f.nowait(locks[3].sql, locks[3].args...); err != nil {
		t.Fatalf("the owner's row is locked while the press waits at the anchor: %v", err)
	}
	if err := writer.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	r := awaitPress(t, done)
	if !errors.Is(r.err, ErrCardDeliveryInvalidated) || errors.Is(r.err, ErrGateTxNotStarted) {
		t.Fatalf("press = %v, want ErrCardDeliveryInvalidated once the invalidation committed", r.err)
	}
	if got := f.runRow(run); got != beforeRun {
		t.Fatalf("a refused press wrote:\nbefore %s\nafter  %s", beforeRun, got)
	}
	if got := f.gcInputs(run); len(got) != 0 {
		t.Fatalf("a refused press wrote inputs %v", got)
	}
	if got := f.bc.seen(); len(got) != 0 {
		t.Fatalf("a refused press published %v", got)
	}
	if committed != 0 {
		t.Fatalf("OnCommitted ran %d times for a refused press", committed)
	}
	f.requireAllFree(run, f.wkr.ID)
}

// SMOKE, not proof: concurrent writers on the same run are run a fixed number of times and must never
// surface a deadlock (40P01), a lock-wait timeout (55P03) or a statement timeout (57014). Which
// interleavings occur is up to the scheduler, so a pass shows the lock order did not invert in the
// interleavings that happened; the deterministic tests above are the proofs.
func TestCardCancelRaceSmokeLiveDB(t *testing.T) {
	const iterations = 20
	badSQLState := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "55P03" || pgErr.Code == "57014")
	}

	t.Run("card cancel against SubmitAnswers on the same run", func(t *testing.T) {
		f := newCardFix(t)
		for i := range iterations {
			run := f.run(i%2 == 0)
			question := fmt.Sprintf("q-smoke-%d", i)
			f.crsPark(run, 1, question)
			f.exec(`UPDATE slack_run_messages SET question_id = $2, question_ts = $3 WHERE run_id = $1`, run, question, "qts-"+question)
			a := f.anchorOf(run)

			var (
				wg                   sync.WaitGroup
				cancelErr, answerErr error
			)
			start := make(chan struct{})
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, cancelErr = f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", a)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, answerErr = f.svc.SubmitAnswers(f.ctx, f.userID, run, question, []string{"yes"}, AnswerOptions{
					Mode:         AnswerRequired,
					Precondition: SlackAnswerAnchorPrecondition(a.ChannelID, a.RootTS, "qts-"+question, question, ""),
				})
			}()
			close(start)
			wg.Wait()

			for name, err := range map[string]error{"card cancel": cancelErr, "answer": answerErr} {
				if badSQLState(err) {
					t.Fatalf("iteration %d: %s hit %v", i, name, err)
				}
			}
			if cancelErr != nil {
				t.Fatalf("iteration %d: card cancel = %v, want success", i, cancelErr)
			}
			if answerErr != nil && !errors.Is(answerErr, ErrRunNotAwaitingInput) {
				t.Fatalf("iteration %d: answer = %v, want success or ErrRunNotAwaitingInput", i, answerErr)
			}
			var answers, receipts int
			if err := f.pool.QueryRow(f.ctx, `SELECT (SELECT count(*) FROM run_user_inputs WHERE run_id = $1 AND kind = 'answer'),
				(SELECT count(*) FROM answer_submission_receipts WHERE run_id = $1)`, run).Scan(&answers, &receipts); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 1, false: 0}[answerErr == nil]; answers != want || receipts != want {
				t.Fatalf("iteration %d: answer error %v left %d answer inputs and %d receipts, want %d of each", i, answerErr, answers, receipts, want)
			}
			if v := f.view(run); strOf(v.stopKind) != "cancelled" || strOf(v.stopReason) != "cancelled from Slack" {
				t.Fatalf("iteration %d: run = %+v, want the cancel stamped", i, v)
			}
		}
	})

	t.Run("card cancel against worker heartbeats", func(t *testing.T) {
		f := newCardFix(t)
		for i := range iterations {
			run := f.run(true)
			a := f.anchorOf(run)
			var wg sync.WaitGroup
			errs := make([]error, 4)
			start := make(chan struct{})
			for j := range 3 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, errs[j] = f.svc.Heartbeat(f.ctx, f.wkr, nil, nil, nil)
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[3] = f.svc.CancelFromCard(f.ctx, f.userID, run, "cancelled from Slack", a)
			}()
			close(start)
			wg.Wait()
			for j, err := range errs {
				if err != nil {
					t.Fatalf("iteration %d: participant %d = %v (bad SQLSTATE %v), want success", i, j, err, badSQLState(err))
				}
			}
			if v := f.view(run); strOf(v.stopKind) != "cancelled" {
				t.Fatalf("iteration %d: run = %+v, want the cancel stamped", i, v)
			}
		}
	})
}
