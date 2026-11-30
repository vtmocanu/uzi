package store_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #4700, migration 00549: the materialized per-(run, model) usage fold, its freshness
// state, the write-path lock (fn_run_usage_fold_lock) and MaterializeRunUsageFolds. Every
// test skips without UZI_TEST_DATABASE_URL (run via ./e2e/run-store-it.sh). Races are
// synchronised with open transactions, the materializer's step hook and a bounded poll of
// pg_stat_activity for a backend waiting on a Lock, never with sleeps standing in for order.

type foldEnv struct {
	ctx    context.Context
	pool   *pgxpool.Pool
	q      *store.Queries
	userID uuid.UUID
	connID uuid.UUID
	repoID uuid.UUID

	mu     sync.Mutex
	active *pauseState // the pauseAt entry whose token new background operations carry
}

var foldIIDMu sync.Mutex
var foldIIDNext = time.Now().UnixNano() % 1_000_000_000

func newFoldEnv(t *testing.T) *foldEnv {
	t.Helper()
	ctx, pool := openAnalyticsViewsDB(t)
	return newFoldEnvOn(t, ctx, pool)
}

func newFoldEnvOn(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *foldEnv {
	t.Helper()
	userID, repoID := seedAnalyticsViewsUser(ctx, t, pool, "fold")
	var connID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT connection_id FROM repos WHERE id = $1`, repoID).Scan(&connID); err != nil {
		t.Fatalf("connection id: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	return &foldEnv{ctx: ctx, pool: pool, q: store.New(pool), userID: userID, connID: connID, repoID: repoID}
}

func (e *foldEnv) nextIID() int64 {
	foldIIDMu.Lock()
	defer foldIIDMu.Unlock()
	foldIIDNext++
	return foldIIDNext
}

// run inserts a usage_refolded issue run in the given status.
func (e *foldEnv) run(t *testing.T, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(e.ctx, t, e.pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, usage_refolded)
		 VALUES ($1, $2, $3, $4, 't', 'd', $5, true)`, id, e.userID, e.repoID, e.nextIID(), status)
	return id
}

func (e *foldEnv) chatRun(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(e.ctx, t, e.pool,
		`INSERT INTO runs (id, user_id, issue_title, issue_description, status, kind, usage_refolded)
		 VALUES ($1, $2, 't', 'd', 'completed', 'chat', true)`, id, e.userID)
	return id
}

func numeric(t *testing.T, s string) pgtype.Numeric {
	t.Helper()
	var n pgtype.Numeric
	if err := n.Scan(s); err != nil {
		t.Fatalf("numeric %q: %v", s, err)
	}
	return n
}

func upsertArg(t *testing.T, run uuid.UUID, session, model string, epoch int32, in int64) store.UpsertRunUsageParams {
	return store.UpsertRunUsageParams{
		RunID: run, SessionID: session, Model: model, LineageEpoch: epoch,
		InputTokens: in, CacheReadTokens: in / 5, CacheCreationTokens: in / 25, OutputTokens: in / 10,
		CostUsd: numeric(t, "0.5"), Harness: "claude", CostStatus: "metered", UsageBasis: "per_leg",
	}
}

func (e *foldEnv) upsert(t *testing.T, q *store.Queries, run uuid.UUID, session, model string, epoch int32, in int64) error {
	t.Helper()
	return q.UpsertRunUsage(e.ctx, upsertArg(t, run, session, model, epoch, in))
}

func (e *foldEnv) state(t *testing.T, run uuid.UUID) (exists, stale bool) {
	t.Helper()
	err := e.pool.QueryRow(e.ctx, `SELECT stale FROM run_usage_fold_state WHERE run_id = $1`, run).Scan(&stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false
	}
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	return true, stale
}

func (e *foldEnv) wantState(t *testing.T, label string, run uuid.UUID, wantExists, wantStale bool) {
	t.Helper()
	if exists, stale := e.state(t, run); exists != wantExists || stale != wantStale {
		t.Fatalf("%s: state (exists=%t stale=%t), want (exists=%t stale=%t)", label, exists, stale, wantExists, wantStale)
	}
}

func (e *foldEnv) foldRows(t *testing.T, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, run uuid.UUID) []string {
	t.Helper()
	rows, err := q.Query(e.ctx, `SELECT model || ':' || input_tokens || ':' || cache_read_tokens || ':' || cache_creation_tokens || ':' || output_tokens || ':' || cost_usd::text || ':' || cost_status
		FROM run_usage_model_folds WHERE run_id = $1 ORDER BY model`, run)
	if err != nil {
		t.Fatalf("fold rows: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *foldEnv) materialize(t *testing.T, ids ...uuid.UUID) int64 {
	t.Helper()
	n, err := store.MaterializeRunUsageFolds(e.ctx, e.pool, ids)
	if err != nil {
		t.Fatalf("MaterializeRunUsageFolds: %v", err)
	}
	return n
}

// opResult is the outcome of an operation started on its own backend.
type opResult struct {
	n   int64
	err error
}

// bgOp runs fn on a dedicated pool connection in a goroutine and remembers its backend pid, so
// the test can wait until that backend is blocked on a lock. finished is closed once the
// goroutine has fully ended (result sent, connection released); cancel ends the operation's ctx.
type bgOp struct {
	pid      uint32
	done     chan opResult
	finished chan struct{}
	cancel   context.CancelFunc
}

// activePause returns the pauseAt entry currently installed on this env, if any.
func (e *foldEnv) activePause() *pauseState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.active
}

// bg starts fn on an acquired connection. The operation's ctx carries the active pauseAt token
// (read here, on the test goroutine, before the goroutine starts) and its own cancel, so a step
// hook bound to that token fires for this operation and for no other.
func (e *foldEnv) bg(t *testing.T, fn func(ctx context.Context, conn *pgxpool.Conn) (int64, error)) *bgOp {
	t.Helper()
	ps := e.activePause()
	conn, err := e.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	parent := e.ctx
	if ps != nil {
		parent = store.WithStepToken(parent, ps.token)
	}
	ctx, cancel := context.WithCancel(parent)
	op := &bgOp{pid: conn.Conn().PgConn().PID(), done: make(chan opResult, 1), finished: make(chan struct{}), cancel: cancel}
	if ps != nil {
		ps.add(op)
	}
	go func() {
		defer close(op.finished)
		defer cancel()
		defer conn.Release()
		n, err := fn(ctx, conn)
		op.done <- opResult{n, err}
	}()
	return op
}

// waitSel selects the waiter: one backend by pid, or by application_name (a dedicated pool).
type waitSel struct {
	pid uint32
	app string
}

// waitBlockedBy polls (autocommit, from the shared pool) until exactly one backend matching
// sel waits on a Lock that the holder backend is among the blockers of. A selector matching
// several waiting backends is ambiguous and fails; finished ending first fails too.
func (e *foldEnv) waitBlockedBy(t *testing.T, sel waitSel, holder uint32, finished <-chan struct{}) {
	t.Helper()
	if sel.pid == 0 && sel.app == "" {
		t.Fatal("waitBlockedBy needs a pid or an application_name selector")
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND ($1::bigint = 0 OR pid::bigint = $1) AND ($2::text = '' OR application_name = $2)
			  AND $3::int = ANY(pg_blocking_pids(pid))`, int64(sel.pid), sel.app, int32(holder)).Scan(&n); err != nil { //nolint:gosec // G115: pids fit int32.
			t.Fatalf("pg_stat_activity: %v", err)
		}
		if n > 1 {
			t.Fatalf("%d backends matching %+v wait on holder %d, want exactly one waiter", n, sel, holder)
		}
		if n == 1 {
			return
		}
		select {
		case <-finished:
			t.Fatalf("operation %+v finished instead of blocking on holder %d", sel, holder)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("no backend matching %+v ever blocked on holder %d", sel, holder)
}

// waitBlocked waits until this operation's own backend is blocked by the holder backend.
func (op *bgOp) waitBlocked(t *testing.T, e *foldEnv, holder uint32) {
	t.Helper()
	e.waitBlockedBy(t, waitSel{pid: op.pid}, holder, op.finished)
}

// txPID is the backend pid of the connection a transaction runs on.
func (e *foldEnv) txPID(t *testing.T, tx pgx.Tx) uint32 {
	t.Helper()
	var pid int32
	if err := tx.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("pg_backend_pid: %v", err)
	}
	return uint32(pid) //nolint:gosec // G115: a backend pid is positive.
}

// appPool opens a dedicated pool whose connections carry a unique application_name (well under
// the 63 byte limit), closed at test cleanup, so a statement that runs on a connection the test
// did not acquire (workersvc.RefoldRunUsage begins its own transaction) is still identified.
func (e *foldEnv) appPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	app := "fold-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg := e.pool.Config()
	params := map[string]string{}
	for k, v := range cfg.ConnConfig.RuntimeParams {
		params[k] = v
	}
	params["application_name"] = app
	cfg.ConnConfig.RuntimeParams = params
	pool, err := pgxpool.NewWithConfig(e.ctx, cfg)
	if err != nil {
		t.Fatalf("app pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, app
}

func (op *bgOp) wait(t *testing.T) opResult {
	t.Helper()
	select {
	case r := <-op.done:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("operation did not finish (deadlock or lost wake-up)")
		return opResult{}
	}
}

var errPauseJoinTimeout = errors.New("operations still running after the join timeout")

// joinOps waits for every operation's finished channel, all within one timeout.
func joinOps(ops []*bgOp, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, op := range ops {
		select {
		case <-op.finished:
		case <-timer.C:
			unfinished := 0
			for _, o := range ops {
				select {
				case <-o.finished:
				default:
					unfinished++
				}
			}
			return fmt.Errorf("%w (%v): %d of %d operations unfinished", errPauseJoinTimeout, timeout, unfinished, len(ops))
		}
	}
	return nil
}

// pauseState is one pauseAt installation: the token its step hook is bound to, the operations
// started under that token, and the gates that park them.
type pauseState struct {
	token   *store.StepToken
	reached chan struct{}
	rel     chan struct{}
	hold    chan struct{} // optional second gate, behind rel, that release does not open
	relOnce sync.Once
	finOnce sync.Once // finishPause runs once: a second call must not restore over a later entry
	restore func()
	fired   atomic.Int32 // times the hook was invoked, at any step
	mu      sync.Mutex
	ops     []*bgOp
}

func (ps *pauseState) add(op *bgOp) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.ops = append(ps.ops, op)
}

func (ps *pauseState) release() { ps.relOnce.Do(func() { close(ps.rel) }) }

func (ps *pauseState) snapshot() []*bgOp {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return append([]*bgOp(nil), ps.ops...)
}

// installPause installs a step hook bound to a fresh token that parks the operations carrying
// that token at step until released, and makes the token the one new background operations
// carry. It registers no cleanup; finishPause is the cleanup.
func (e *foldEnv) installPause(step string, hold chan struct{}) *pauseState {
	ps := &pauseState{token: store.NewStepToken(), reached: make(chan struct{}), rel: make(chan struct{}), hold: hold}
	var once sync.Once
	ps.restore = store.SetRunUsageFoldStepHookFor(ps.token, func(_ context.Context, s string) {
		ps.fired.Add(1)
		if s != step {
			return
		}
		once.Do(func() { close(ps.reached) })
		// Deliberately ignores ctx: a parked materializer is released only by the test.
		select {
		case <-ps.rel:
		case <-time.After(30 * time.Second):
		}
		if ps.hold != nil {
			select {
			case <-ps.hold:
			case <-time.After(30 * time.Second):
			}
		}
	})
	e.mu.Lock()
	e.active = ps
	e.mu.Unlock()
	return ps
}

// finishPause is the pauseAt cleanup: release, cancel the operations started under this token,
// join them, report a join failure, then restore the entry and clear the active token.
func (e *foldEnv) finishPause(t *testing.T, ps *pauseState) {
	t.Helper()
	ps.finOnce.Do(func() { e.finishPauseOnce(t, ps) })
}

func (e *foldEnv) finishPauseOnce(t *testing.T, ps *pauseState) {
	t.Helper()
	ps.release()
	ops := ps.snapshot()
	for _, op := range ops {
		op.cancel()
	}
	if err := joinOps(ops, store.PauseJoinTimeout); err != nil {
		store.PauseJoinReport(t, err)
	}
	ps.restore()
	e.mu.Lock()
	if e.active == ps {
		e.active = nil
	}
	e.mu.Unlock()
}

// pauseAtState installs a pause at step and registers its cleanup.
func (e *foldEnv) pauseAtState(t *testing.T, step string) *pauseState {
	t.Helper()
	ps := e.installPause(step, nil)
	t.Cleanup(func() { e.finishPause(t, ps) })
	return ps
}

// pauseAt installs a materializer hook that parks the operations started by bg/matBG at the given
// step until release is called. It returns the channel closed when the step is reached.
func (e *foldEnv) pauseAt(t *testing.T, step string) (reached <-chan struct{}, release func()) {
	t.Helper()
	ps := e.pauseAtState(t, step)
	return ps.reached, ps.release
}

func mustReach(t *testing.T, reached <-chan struct{}) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(20 * time.Second):
		t.Fatal("materializer never reached the hooked step")
	}
}

// matBG runs the materializer on an acquired connection, so op.pid is the materializer's backend.
func (e *foldEnv) matBG(t *testing.T, ids ...uuid.UUID) *bgOp {
	t.Helper()
	return e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
		return store.MaterializeRunUsageFolds(ctx, conn, ids)
	})
}

// -----------------------------------------------------------------------------------------

func TestRunUsageFoldParityLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	use := func(run uuid.UUID, session, model string, epoch, lineage int, basis string, in int64, status, cost string) {
		t.Helper()
		mustExec(e.ctx, t, e.pool,
			`INSERT INTO run_usage (run_id, session_id, model, lineage_epoch, lineage_index, usage_basis,
			     input_tokens, cache_read_tokens, cache_creation_tokens, output_tokens, cost_usd, cost_status)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::numeric, $12)`,
			run, session, model, epoch, lineage, basis, in, in/5, in/25, in/10, cost, status)
	}
	multi := e.run(t, "completed")
	use(multi, "s1", "model-a", 0, 0, "per_leg", 1000, "metered", "1.5")
	use(multi, "s1", "model-a", 1, 0, "per_leg", 300, "metered", "0.5")
	use(multi, "s2", "model-a", 1, 0, "per_leg", 400, "metered", "0.7")
	use(multi, "s1", "model-b", 0, 0, "per_leg", 200, "subscription", "0")
	cum := e.run(t, "failed")
	use(cum, "s1", "model-a", 0, 0, "per_leg", 100, "metered", "0.1")
	use(cum, "s1", "model-a", 1, 0, "session_cumulative", 250, "metered", "0.25")
	use(cum, "s1", "model-a", 2, 0, "session_cumulative", 400, "metered", "0.4")
	use(cum, "s2", "model-a", 3, 1, "session_cumulative", 50, "metered", "0.05")
	use(cum, "s2", "model-b", 0, 0, "per_leg", 50, "metered", "0.05")
	mixed := e.run(t, "cancelled")
	use(mixed, "s1", "model-a", 0, 0, "per_leg", 50, "unreported", "0")
	use(mixed, "s1", "model-b", 0, 0, "per_leg", 100, "metered", "0.02")
	legs := e.run(t, "completed")
	for ep := 0; ep < 3; ep++ {
		for _, m := range []string{"model-a", "model-b", "model-c"} {
			use(legs, "s1", m, ep, 0, "per_leg", int64(50*(ep+1)), "metered", "0.01")
		}
	}
	zero := e.run(t, "completed")
	all := []uuid.UUID{multi, cum, mixed, legs, zero}

	if got := e.materialize(t, all...); got != int64(len(all)) {
		t.Fatalf("materialized %d runs, want %d", got, len(all))
	}
	var missing, extra int
	const cols = `run_id, model, input_tokens, cache_read_tokens, cache_creation_tokens, output_tokens, cost_usd, cost_status`
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM (SELECT `+cols+` FROM run_usage_model_totals WHERE run_id = ANY($1) EXCEPT SELECT `+cols+` FROM run_usage_model_folds WHERE run_id = ANY($1)) d`, all).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM (SELECT `+cols+` FROM run_usage_model_folds WHERE run_id = ANY($1) EXCEPT SELECT `+cols+` FROM run_usage_model_totals WHERE run_id = ANY($1)) d`, all).Scan(&extra); err != nil {
		t.Fatal(err)
	}
	if missing != 0 || extra != 0 {
		t.Fatalf("fold differs from run_usage_model_totals: %d view rows missing from the fold, %d fold rows not in the view", missing, extra)
	}
	wantRows := map[uuid.UUID]int{multi: 2, cum: 2, mixed: 2, legs: 3, zero: 0}
	for id, want := range wantRows {
		if got := len(e.foldRows(t, e.pool, id)); got != want {
			t.Errorf("run %s: %d fold rows, want %d", id, got, want)
		}
		e.wantState(t, "after materialize", id, true, false)
	}
}

func TestRunUsageFoldInvalidationByUpsertLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	run := e.run(t, "completed")
	if err := e.upsert(t, e.q, run, "s1", "model-a", 0, 1000); err != nil {
		t.Fatal(err)
	}
	e.wantState(t, "first upsert creates a stale state", run, true, true)
	if n := e.materialize(t, run); n != 1 {
		t.Fatalf("materialized %d, want 1", n)
	}
	e.wantState(t, "fresh", run, true, false)
	if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:1000:") {
		t.Fatalf("fold = %v", got)
	}

	if err := e.upsert(t, e.q, run, "s1", "model-a", 0, 2000); err != nil { // existing key
		t.Fatal(err)
	}
	e.wantState(t, "existing-key upsert", run, true, true)
	if n := e.materialize(t, run); n != 1 {
		t.Fatalf("materialized %d, want 1", n)
	}
	if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:2000:") {
		t.Fatalf("fold after existing-key upsert = %v", got)
	}

	if err := e.upsert(t, e.q, run, "s1", "model-b", 1, 500); err != nil { // new key
		t.Fatal(err)
	}
	e.wantState(t, "new-key upsert", run, true, true)
	e.materialize(t, run)
	if got := e.foldRows(t, e.pool, run); len(got) != 2 {
		t.Fatalf("fold after new-key upsert = %v", got)
	}

	// DeleteRunUsage marks stale and leaves an empty fold behind once re-materialized.
	if err := e.q.DeleteRunUsage(e.ctx, run); err != nil {
		t.Fatal(err)
	}
	e.wantState(t, "DeleteRunUsage", run, true, true)
	if got := e.foldRows(t, e.pool, run); len(got) != 2 {
		t.Fatalf("stale fold rows must stay until re-materialized, got %v", got)
	}
	e.materialize(t, run)
	e.wantState(t, "empty re-fold", run, true, false)
	if got := e.foldRows(t, e.pool, run); len(got) != 0 {
		t.Fatalf("empty fold expected, got %v", got)
	}

	// A cancelled run folded, then a late straggler frame upserts: stale again.
	cancelled := e.run(t, "cancelled")
	mustExec(e.ctx, t, e.pool, `UPDATE runs SET claim_generation = 3 WHERE id = $1`, cancelled)
	if err := e.upsert(t, e.q, cancelled, "s1", "model-a", 0, 100); err != nil {
		t.Fatal(err)
	}
	e.materialize(t, cancelled)
	e.wantState(t, "cancelled fold", cancelled, true, false)
	if err := e.upsert(t, e.q, cancelled, "s1", "model-a", 7, 100); err != nil {
		t.Fatal(err)
	}
	e.wantState(t, "late upsert on a cancelled run", cancelled, true, true)
}

func TestRunUsageFoldMissingRunLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	ghost := uuid.New()
	err := e.upsert(t, e.q, ghost, "s1", "model-a", 0, 100)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("UpsertRunUsage for a missing run = %v, want SQLSTATE 23503", err)
	}
	e.wantState(t, "missing run upsert", ghost, false, false)
	if err := e.q.DeleteRunUsage(e.ctx, ghost); !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("DeleteRunUsage for a missing run = %v, want SQLSTATE 23503", err)
	}
	e.wantState(t, "missing run delete", ghost, false, false)
}

func TestRunUsageFoldIneligibleAndBatchBoundaryLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	chat := e.chatRun(t)
	running := e.run(t, "running")
	notRefolded := e.run(t, "completed")
	mustExec(e.ctx, t, e.pool, `UPDATE runs SET usage_refolded = false WHERE id = $1`, notRefolded)
	for _, id := range []uuid.UUID{chat, running, notRefolded} {
		mustExec(e.ctx, t, e.pool, `INSERT INTO run_usage_fold_state (run_id, stale) VALUES ($1, true)`, id)
	}
	ghost := uuid.New()
	fresh := e.run(t, "completed") // no state row yet
	if n := e.materialize(t, chat, running, notRefolded, ghost); n != 0 {
		t.Fatalf("ineligible batch materialized %d runs", n)
	}
	for name, id := range map[string]uuid.UUID{"chat": chat, "running": running, "usage_refolded=false": notRefolded} {
		e.wantState(t, name, id, true, true)
	}
	e.wantState(t, "unknown id", ghost, false, false)
	e.wantState(t, "run outside the batch", fresh, false, false)

	// Batch boundary: an eligible stale state row of a run NOT in ids stays untouched.
	in, out := e.run(t, "completed"), e.run(t, "completed")
	for _, id := range []uuid.UUID{in, out} {
		if err := e.upsert(t, e.q, id, "s", "m", 0, 100); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.materialize(t, in); n != 1 {
		t.Fatalf("materialized %d, want 1", n)
	}
	e.wantState(t, "in-batch", in, true, false)
	e.wantState(t, "out-of-batch", out, true, true)
	if got := e.foldRows(t, e.pool, out); len(got) != 0 {
		t.Fatalf("out-of-batch run has fold rows %v", got)
	}

	// The cap is enforced, not silently truncated.
	ids := make([]uuid.UUID, store.MaxRunUsageFoldBatch+1)
	for i := range ids {
		ids[i] = uuid.New()
	}
	if _, err := store.MaterializeRunUsageFolds(e.ctx, e.pool, ids); !errors.Is(err, store.ErrRunUsageFoldBatchTooLarge) {
		t.Fatalf("oversized batch error = %v", err)
	}
	if n, err := store.MaterializeRunUsageFolds(e.ctx, e.pool, nil); n != 0 || err != nil {
		t.Fatalf("empty batch = %d, %v", n, err)
	}
}

// A writer that holds an EXISTING state row (open transaction) makes the materializer skip the
// run, both when the row was fresh and when it was already stale (the upsert's DO UPDATE ...
// WHERE is false, which must still hold the row lock). A writer that CREATED the state row is
// the "state_created_by_open_writer" subtest: the materializer does not skip it, it waits and
// the whole batch fails with 55P03 after lock_timeout.
func TestRunUsageFoldWriterHoldsLockMaterializerSkipsLiveDB(t *testing.T) {
	for _, preStale := range []bool{false, true} {
		t.Run(fmt.Sprintf("preexisting_stale_state=%t", preStale), func(t *testing.T) {
			e := newFoldEnv(t)
			run := e.run(t, "completed")
			if err := e.upsert(t, e.q, run, "s1", "model-a", 0, 1000); err != nil {
				t.Fatal(err)
			}
			if !preStale {
				e.materialize(t, run)
			}
			tx, err := e.pool.Begin(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if err := e.upsert(t, e.q.WithTx(tx), run, "s1", "model-a", 0, 3000); err != nil {
				t.Fatal(err)
			}
			if n := e.materialize(t, run); n != 0 {
				t.Fatalf("materializer folded %d runs while a writer held the run", n)
			}
			if err := tx.Commit(e.ctx); err != nil {
				t.Fatal(err)
			}
			e.wantState(t, "after writer commit", run, true, true)
			if n := e.materialize(t, run); n != 1 {
				t.Fatalf("materialized %d, want 1", n)
			}
			if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:3000:") {
				t.Fatalf("fold = %v, want the writer's 3000", got)
			}
		})
	}

	// The open writer created run A's state row (A had none): step (a) waits on the uncommitted
	// row, lock_timeout (2s) fires and the whole batch [A, B] fails; nothing is folded.
	t.Run("state_created_by_open_writer", func(t *testing.T) {
		e := newFoldEnv(t)
		a := e.run(t, "completed")
		b := e.run(t, "completed")
		if err := e.upsert(t, e.q, b, "s1", "model-b", 0, 2000); err != nil {
			t.Fatal(err)
		}
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if err := e.upsert(t, e.q.WithTx(tx), a, "s1", "model-a", 0, 1000); err != nil {
			t.Fatal(err)
		}
		e.wantState(t, "A while the writer is open", a, false, false)

		n, err := store.MaterializeRunUsageFolds(e.ctx, e.pool, []uuid.UUID{a, b})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("materialize = %d, %v; want a lock-timeout error (SQLSTATE 55P03)", n, err)
		}
		if got := e.foldRows(t, e.pool, b); len(got) != 0 {
			t.Fatalf("B folded despite the failed batch: %v", got)
		}
		e.wantState(t, "B after the failed batch", b, true, true)

		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		e.wantState(t, "A after writer commit", a, true, true)
		if got := e.foldRows(t, e.pool, a); len(got) != 0 {
			t.Fatalf("A has fold rows before any successful materialization: %v", got)
		}

		if n := e.materialize(t, a, b); n != 2 {
			t.Fatalf("retry materialized %d, want 2", n)
		}
		if got := e.foldRows(t, e.pool, a); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:1000:") {
			t.Fatalf("A fold after retry = %v", got)
		}
		if got := e.foldRows(t, e.pool, b); len(got) != 1 || !strings.HasPrefix(got[0], "model-b:2000:") {
			t.Fatalf("B fold after retry = %v", got)
		}
	})
}

// The materializer must stay READ COMMITTED: (d) has to see a writer commit that landed after
// the transaction's first statement. Run A has a stale state row (no lock is taken at (a0) for
// it); a concurrent upsert raises the model's tokens after (a0). Under REPEATABLE READ the
// snapshot taken at (a0) would hide that write from (d) while (e) still marks the run fresh.
func TestRunUsageFoldMaterializerSeesWriteAfterFirstStatementLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	run := e.run(t, "completed")
	if err := e.upsert(t, e.q, run, "s1", "model-a", 0, 1000); err != nil {
		t.Fatal(err)
	}
	e.wantState(t, "precondition", run, true, true)
	reached, release := e.pauseAt(t, "a0")
	mat := e.matBG(t, run)
	mustReach(t, reached)
	if err := e.upsert(t, e.q, run, "s1", "model-a", 0, 5000); err != nil {
		t.Fatal(err)
	}
	release()
	if r := mat.wait(t); r.err != nil || r.n != 1 {
		t.Fatalf("materializer = %d, %v; want 1, nil", r.n, r.err)
	}
	e.wantState(t, "after the materializer", run, true, false)
	if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:5000:") {
		t.Fatalf("run marked fresh with fold %v, want the write committed after (a0) (5000)", got)
	}
}

// Materializer paused after (b): the writer blocks in fn_run_usage_fold_lock, the
// materializer commits its (older) fold, then the writer completes and the run is stale.
func TestRunUsageFoldMaterializerHoldsLockWriterWaitsLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	run := e.run(t, "completed")
	if err := e.upsert(t, e.q, run, "s1", "model-a", 0, 1000); err != nil {
		t.Fatal(err)
	}
	reached, release := e.pauseAt(t, "b")
	mat := e.matBG(t, run)
	mustReach(t, reached)
	arg := upsertArg(t, run, "s1", "model-a", 0, 5000) // built here: t must not be used inside the goroutine
	w := e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
		return 0, store.New(conn).UpsertRunUsage(ctx, arg)
	})
	w.waitBlocked(t, e, mat.pid)
	release()
	if r := mat.wait(t); r.err != nil || r.n != 1 {
		t.Fatalf("materializer = %d, %v", r.n, r.err)
	}
	if r := w.wait(t); r.err != nil {
		t.Fatalf("writer: %v", r.err)
	}
	e.wantState(t, "writer after materializer", run, true, true)
	if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:1000:") {
		t.Fatalf("committed fold = %v, want the pre-write 1000 (stale)", got)
	}
	e.materialize(t, run)
	if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:5000:") {
		t.Fatalf("re-fold = %v", got)
	}
}

// The other two run_usage invalidating writers, DeleteRunUsage and workersvc.RefoldRunUsage,
// against the real materializer in both orders (UpsertRunUsage has its own tests above).
//
// Writer first: the writer transaction stays open, the materializer skips the run (no error, n
// is 0, still fresh), and once the writer commits the run is stale with run_usage emptied.
// RefoldRunUsage opens and commits its own transaction, so it cannot be held open mid-way: the
// writer-first side replays its first two statements (the runs-row lock, then DeleteRunUsage)
// on a held transaction, the same way the workersvc races do. Materializer first: the real
// materializer is paused after step (b); the writer (the real RefoldRunUsage for that case)
// blocks on the state row, the materializer commits its fold, then the writer completes and the
// run ends stale with the pre-delete fold rows still in place until the next materialization.
func TestRunUsageFoldDeleteAndRefoldVsMaterializerLiveDB(t *testing.T) {
	type writer struct {
		name string
		hold func(ctx context.Context, e *foldEnv, tx pgx.Tx, run uuid.UUID) error
		// start runs the writer on its own backend (a bg operation) and returns the waiter
		// selector that identifies it: its acquired connection's pid, or, for
		// workersvc.RefoldRunUsage (which begins its own transaction from a pool), the unique
		// application_name of a dedicated test pool.
		start func(t *testing.T, e *foldEnv, run uuid.UUID) (*bgOp, waitSel)
	}
	writers := []writer{
		{"DeleteRunUsage",
			func(ctx context.Context, e *foldEnv, tx pgx.Tx, run uuid.UUID) error {
				return e.q.WithTx(tx).DeleteRunUsage(ctx, run)
			},
			func(t *testing.T, e *foldEnv, run uuid.UUID) (*bgOp, waitSel) {
				op := e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
					return 0, store.New(conn).DeleteRunUsage(ctx, run)
				})
				return op, waitSel{pid: op.pid}
			}},
		{"RefoldRunUsage",
			func(ctx context.Context, e *foldEnv, tx pgx.Tx, run uuid.UUID) error {
				qtx := e.q.WithTx(tx)
				if _, err := qtx.LockRunForUsageRefold(ctx, run); err != nil {
					return err
				}
				return qtx.DeleteRunUsage(ctx, run)
			},
			func(t *testing.T, e *foldEnv, run uuid.UUID) (*bgOp, waitSel) {
				wpool, app := e.appPool(t)
				op := e.bg(t, func(ctx context.Context, _ *pgxpool.Conn) (int64, error) {
					return 0, workersvc.RefoldRunUsage(ctx, wpool, store.New(wpool), store.Run{ID: run})
				})
				// Registered after appPool's pool.Close, so it runs first (LIFO): release the
				// parked materializer, cancel and join the refold, and only then close the pool.
				// Otherwise a failing test's Close waits on a refold blocked behind the materializer.
				ps := e.activePause()
				t.Cleanup(func() {
					if ps != nil {
						ps.release()
					}
					op.cancel()
					if err := joinOps([]*bgOp{op}, 20*time.Second); err != nil {
						t.Errorf("refold writer: %v", err)
					}
				})
				return op, waitSel{app: app}
			}},
	}
	// freshRun is a completed run with one run_usage row, folded and fresh.
	freshRun := func(t *testing.T, e *foldEnv) uuid.UUID {
		run := e.run(t, "completed")
		if err := e.upsert(t, e.q, run, "s1", "model-a", 0, 1000); err != nil {
			t.Fatal(err)
		}
		if n := e.materialize(t, run); n != 1 {
			t.Fatalf("setup materialized %d, want 1", n)
		}
		e.wantState(t, "setup", run, true, false)
		return run
	}
	usageRows := func(t *testing.T, e *foldEnv, run uuid.UUID) int {
		t.Helper()
		var n int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM run_usage WHERE run_id = $1`, run).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// settled checks the sequential outcome both orders share: run_usage emptied, the run
	// stale with the previous fold rows kept, and one more materialization yields the empty fold.
	settled := func(t *testing.T, e *foldEnv, run uuid.UUID) {
		t.Helper()
		e.wantState(t, "after the race", run, true, true)
		if got := usageRows(t, e, run); got != 0 {
			t.Fatalf("run_usage rows after the delete = %d, want 0", got)
		}
		if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:1000:") {
			t.Fatalf("committed fold = %v, want the pre-delete 1000 row (stale)", got)
		}
		if n := e.materialize(t, run); n != 1 {
			t.Fatalf("final materialize = %d, want 1", n)
		}
		e.wantState(t, "after the final materialize", run, true, false)
		if got := e.foldRows(t, e.pool, run); len(got) != 0 {
			t.Fatalf("final fold = %v, want empty", got)
		}
	}

	for _, w := range writers {
		t.Run(w.name+"/writer holds the lock first", func(t *testing.T) {
			e := newFoldEnv(t)
			run := freshRun(t, e)
			tx, err := e.pool.Begin(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if err := w.hold(e.ctx, e, tx, run); err != nil {
				t.Fatal(err)
			}
			if n, err := store.MaterializeRunUsageFolds(e.ctx, e.pool, []uuid.UUID{run}); err != nil || n != 0 {
				t.Fatalf("materializer while the writer is open = %d, %v; want 0, nil", n, err)
			}
			e.wantState(t, "during the writer", run, true, false)
			if err := tx.Commit(e.ctx); err != nil {
				t.Fatal(err)
			}
			settled(t, e, run)
		})

		t.Run(w.name+"/materializer holds the lock first", func(t *testing.T) {
			e := newFoldEnv(t)
			run := freshRun(t, e)
			// A fresh state would still be locked and re-folded; make it stale so the
			// materializer has work, as it does after any earlier write.
			mustExec(e.ctx, t, e.pool, `UPDATE run_usage_fold_state SET stale = true WHERE run_id = $1`, run)
			reached, release := e.pauseAt(t, "b")
			mat := e.matBG(t, run)
			mustReach(t, reached)
			wop, sel := w.start(t, e, run)
			e.waitBlockedBy(t, sel, mat.pid, wop.finished)
			release()
			if r := mat.wait(t); r.err != nil || r.n != 1 {
				t.Fatalf("materializer = %d, %v; want 1, nil", r.n, r.err)
			}
			if r := wop.wait(t); r.err != nil {
				t.Fatalf("%s: %v", w.name, r.err)
			}
			settled(t, e, run)
		})
	}
}

func TestRunUsageFoldMaterializerVsRunDeleteLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	orphans := func(label string, ids ...uuid.UUID) {
		t.Helper()
		var s, f int
		if err := e.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM run_usage_fold_state WHERE run_id = ANY($1)), (SELECT count(*) FROM run_usage_model_folds WHERE run_id = ANY($1))`, ids).Scan(&s, &f); err != nil {
			t.Fatal(err)
		}
		if s != 0 || f != 0 {
			t.Fatalf("%s: %d state rows and %d fold rows left for deleted runs", label, s, f)
		}
	}

	t.Run("uncommitted delete skips the run", func(t *testing.T) {
		run := e.run(t, "completed")
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		mustExecTx(e.ctx, t, tx, `DELETE FROM runs WHERE id = $1`, run)
		if n := e.materialize(t, run); n != 0 {
			t.Fatalf("materialized %d while the run delete was uncommitted", n)
		}
		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		orphans("after commit", run)
	})

	t.Run("delete after (a0) waits for the materializer", func(t *testing.T) {
		run := e.run(t, "completed")
		if err := e.upsert(t, e.q, run, "s", "m", 0, 100); err != nil {
			t.Fatal(err)
		}
		mustExec(e.ctx, t, e.pool, `DELETE FROM run_usage_fold_state WHERE run_id = $1`, run) // no state: a0 selects it
		reached, release := e.pauseAt(t, "a0")
		mat := e.matBG(t, run)
		mustReach(t, reached)
		del := e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
			tag, err := conn.Exec(ctx, `DELETE FROM runs WHERE id = $1`, run)
			return tag.RowsAffected(), err
		})
		del.waitBlocked(t, e, mat.pid)
		release()
		if r := mat.wait(t); r.err != nil || r.n != 1 {
			t.Fatalf("materializer = %d, %v", r.n, r.err)
		}
		if r := del.wait(t); r.err != nil || r.n != 1 {
			t.Fatalf("delete = %d, %v", r.n, r.err)
		}
		orphans("delete after a0", run)
	})

	t.Run("delete of a run holding state while the materializer holds (b)", func(t *testing.T) {
		run := e.run(t, "completed")
		if err := e.upsert(t, e.q, run, "s", "m", 0, 100); err != nil {
			t.Fatal(err)
		}
		reached, release := e.pauseAt(t, "b")
		mat := e.matBG(t, run)
		mustReach(t, reached)
		del := e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
			tag, err := conn.Exec(ctx, `DELETE FROM runs WHERE id = $1`, run)
			return tag.RowsAffected(), err
		})
		del.waitBlocked(t, e, mat.pid)
		release()
		if r := mat.wait(t); r.err != nil || r.n != 1 {
			t.Fatalf("materializer = %d, %v", r.n, r.err)
		}
		if r := del.wait(t); r.err != nil || r.n != 1 {
			t.Fatalf("delete = %d, %v", r.n, r.err)
		}
		orphans("delete during (b)", run)
	})

	t.Run("repo delete cascading over an active batch", func(t *testing.T) {
		userID, repoID := seedAnalyticsViewsUser(e.ctx, t, e.pool, "foldrepo")
		t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
		mustExec(e.ctx, t, e.pool, `UPDATE repos SET enabled = false WHERE id = $1`, repoID)
		var ids []uuid.UUID
		for i := 0; i < 5; i++ {
			id := uuid.New()
			mustExec(e.ctx, t, e.pool, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, usage_refolded)
				VALUES ($1, $2, $3, $4, 't', 'd', 'completed', true)`, id, userID, repoID, e.nextIID())
			if i%2 == 0 {
				if err := e.upsert(t, e.q, id, "s", "m", 0, 100); err != nil {
					t.Fatal(err)
				}
				mustExec(e.ctx, t, e.pool, `DELETE FROM run_usage_fold_state WHERE run_id = $1`, id)
			}
			ids = append(ids, id)
		}
		reached, release := e.pauseAt(t, "a0")
		mat := e.matBG(t, ids...)
		mustReach(t, reached)
		del := e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
			return store.New(conn).DeleteRepoForUser(ctx, store.DeleteRepoForUserParams{ID: repoID, UserID: userID})
		})
		del.waitBlocked(t, e, mat.pid)
		release()
		if r := mat.wait(t); r.err != nil || r.n != int64(len(ids)) {
			t.Fatalf("materializer = %d, %v; want %d, nil", r.n, r.err, len(ids))
		}
		if r := del.wait(t); r.err != nil || r.n != 1 {
			t.Fatalf("repo delete = %d, %v", r.n, r.err)
		}
		orphans("repo delete", ids...)
	})
}

// -----------------------------------------------------------------------------------------

// Atomicity: nothing the materializer did is visible unless it commits.
func TestRunUsageFoldAtomicityLiveDB(t *testing.T) {
	setup := func(e *foldEnv, t *testing.T) uuid.UUID {
		run := e.run(t, "completed")
		if err := e.upsert(t, e.q, run, "s", "model-a", 0, 1000); err != nil {
			t.Fatal(err)
		}
		e.materialize(t, run)
		if err := e.upsert(t, e.q, run, "s", "model-a", 0, 2000); err != nil {
			t.Fatal(err)
		}
		e.wantState(t, "setup", run, true, true)
		return run
	}
	assertIntact := func(e *foldEnv, t *testing.T, run uuid.UUID) {
		t.Helper()
		e.wantState(t, "after interrupted materialization", run, true, true)
		if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:1000:") {
			t.Fatalf("previous fold not intact: %v", got)
		}
	}

	t.Run("context cancelled after (c)", func(t *testing.T) {
		e := newFoldEnv(t)
		run := setup(e, t)
		ctx, cancel := context.WithCancel(e.ctx)
		defer cancel()
		restore := store.SetRunUsageFoldStepHook(func(_ context.Context, s string) {
			if s == "c" {
				cancel()
			}
		})
		defer restore()
		if _, err := store.MaterializeRunUsageFolds(ctx, e.pool, []uuid.UUID{run}); err == nil {
			t.Fatal("cancelled materialization returned nil")
		}
		restore()
		assertIntact(e, t, run)
		if n := e.materialize(t, run); n != 1 {
			t.Fatalf("retry materialized %d", n)
		}
	})

	t.Run("backend terminated before commit", func(t *testing.T) {
		e := newFoldEnv(t)
		run := setup(e, t)
		// The materializer runs on an acquired connection, the same one its transaction uses, so
		// the backend to terminate is known exactly: no pg_stat_activity query guesses it.
		conn, err := e.pool.Acquire(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		pid := conn.Conn().PgConn().PID()
		restore := store.SetRunUsageFoldStepHook(func(_ context.Context, s string) {
			if s != "d" {
				return
			}
			var killed bool
			if err := e.pool.QueryRow(context.Background(), `SELECT pg_terminate_backend($1::int, 5000)`, int32(pid)).Scan(&killed); err != nil || !killed { //nolint:gosec // G115: pids fit int32.
				t.Errorf("could not terminate the materializer backend %d: killed=%t err=%v", pid, killed, err)
			}
		})
		defer restore()
		_, err = store.MaterializeRunUsageFolds(e.ctx, conn, []uuid.UUID{run})
		var pgErr *pgconn.PgError
		if err == nil {
			t.Fatal("materialization on a terminated backend returned nil")
		}
		if (!errors.As(err, &pgErr) || pgErr.Code != "57P01") && !conn.Conn().IsClosed() {
			t.Fatalf("materialization on a terminated backend = %v, want SQLSTATE 57P01 or a closed connection", err)
		}
		restore()
		assertIntact(e, t, run)
	})

	t.Run("concurrent snapshot readers", func(t *testing.T) {
		e := newFoldEnv(t)
		run := setup(e, t)
		rr, err := e.pool.BeginTx(e.ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rr.Rollback(context.Background()) }()
		if got := e.foldRows(t, rr, run); len(got) != 1 {
			t.Fatalf("reader setup: %v", got)
		}
		reached, release := e.pauseAt(t, "d")
		mat := e.matBG(t, run)
		mustReach(t, reached)
		if got := e.foldRows(t, rr, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:1000:") {
			t.Fatalf("REPEATABLE READ reader during an uncommitted replacement saw %v", got)
		}
		if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:1000:") {
			t.Fatalf("fresh-snapshot reader during an uncommitted replacement saw %v", got)
		}
		e.wantState(t, "during replacement", run, true, true)
		release()
		if r := mat.wait(t); r.err != nil || r.n != 1 {
			t.Fatalf("materializer = %d, %v", r.n, r.err)
		}
		if got := e.foldRows(t, rr, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:1000:") {
			t.Fatalf("old snapshot after commit saw %v", got)
		}
		e.wantState(t, "after commit", run, true, false)
		if got := e.foldRows(t, e.pool, run); len(got) != 1 || !strings.HasPrefix(got[0], "model-a:2000:") {
			t.Fatalf("new snapshot after commit saw %v", got)
		}
	})

	t.Run("empty fold commits fresh", func(t *testing.T) {
		e := newFoldEnv(t)
		run := setup(e, t)
		if err := e.q.DeleteRunUsage(e.ctx, run); err != nil {
			t.Fatal(err)
		}
		if n := e.materialize(t, run); n != 1 {
			t.Fatalf("materialized %d", n)
		}
		e.wantState(t, "empty fold", run, true, false)
		if got := e.foldRows(t, e.pool, run); len(got) != 0 {
			t.Fatalf("empty fold expected, got %v", got)
		}
	})
}

// -----------------------------------------------------------------------------------------

// The run-delete races: a claim-shaped writer transaction (BEGIN; SELECT ... FROM runs FOR
// UPDATE; upsert; COMMIT) against a real store delete, in both orders, with a cross_check
// child of the lead in the same repo.
func TestRunUsageFoldWriterVsRunDeleteLiveDB(t *testing.T) {
	type deleter struct {
		name string
		del  func(ctx context.Context, q *store.Queries, e *foldEnv, userID, repoID, connID uuid.UUID) (int64, error)
	}
	deleters := []deleter{
		{"DeleteRepoForUser", func(ctx context.Context, q *store.Queries, e *foldEnv, userID, repoID, _ uuid.UUID) (int64, error) {
			return q.DeleteRepoForUser(ctx, store.DeleteRepoForUserParams{ID: repoID, UserID: userID})
		}},
		{"DeleteForgeConnectionForUser", func(ctx context.Context, q *store.Queries, e *foldEnv, userID, _, connID uuid.UUID) (int64, error) {
			return q.DeleteForgeConnectionForUser(ctx, store.DeleteForgeConnectionForUserParams{ID: connID, UserID: userID})
		}},
	}
	for _, d := range deleters {
		for _, writerFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/writerFirst=%t", d.name, writerFirst), func(t *testing.T) {
				e := newFoldEnv(t)
				mustExec(e.ctx, t, e.pool, `UPDATE repos SET enabled = false WHERE id = $1`, e.repoID)
				lead := e.run(t, "running")
				child := e.run(t, "completed")
				mustExec(e.ctx, t, e.pool,
					`UPDATE runs SET kind = 'cross_check', issue_iid = NULL, target_run_id = $2, harness = 'codex', report_only = true,
					        budget_wall_seconds = 1800 WHERE id = $1`, child, lead)
				if err := e.upsert(t, e.q, lead, "s", "m", 0, 100); err != nil {
					t.Fatal(err)
				}
				e.materialize(t, child) // child has state fresh, no rows

				arg := upsertArg(t, lead, "s", "m", 1, 900) // built here: t must not be used inside the goroutine
				writerTx := func(ctx context.Context, tx pgx.Tx) error {
					var id uuid.UUID
					if err := tx.QueryRow(ctx, `SELECT id FROM runs WHERE id = $1 FOR UPDATE`, lead).Scan(&id); err != nil {
						return err
					}
					return store.New(tx).UpsertRunUsage(ctx, arg)
				}

				if writerFirst {
					tx, err := e.pool.Begin(e.ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = tx.Rollback(context.Background()) }()
					if err := writerTx(e.ctx, tx); err != nil {
						t.Fatal(err)
					}
					holder := e.txPID(t, tx)
					del := e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
						return d.del(ctx, store.New(conn), e, e.userID, e.repoID, e.connID)
					})
					del.waitBlocked(t, e, holder)
					if err := tx.Commit(e.ctx); err != nil {
						t.Fatal(err)
					}
					if r := del.wait(t); r.err != nil || r.n != 1 {
						t.Fatalf("delete = %d, %v", r.n, r.err)
					}
				} else {
					tx, err := e.pool.Begin(e.ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = tx.Rollback(context.Background()) }()
					if n, err := d.del(e.ctx, store.New(tx), e, e.userID, e.repoID, e.connID); err != nil || n != 1 {
						t.Fatalf("delete = %d, %v", n, err)
					}
					holder := e.txPID(t, tx)
					w := e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
						wtx, err := conn.Begin(ctx)
						if err != nil {
							return 0, err
						}
						defer func() { _ = wtx.Rollback(context.Background()) }()
						if err := writerTx(ctx, wtx); err != nil {
							return 0, err
						}
						return 0, wtx.Commit(ctx)
					})
					w.waitBlocked(t, e, holder)
					if err := tx.Commit(e.ctx); err != nil {
						t.Fatal(err)
					}
					if r := w.wait(t); !errors.Is(r.err, pgx.ErrNoRows) {
						t.Fatalf("writer on a deleted run = %v, want the claim-shaped SELECT to find no row", r.err)
					}
				}
				var states, folds, usage, runs int
				if err := e.pool.QueryRow(e.ctx, `SELECT
					(SELECT count(*) FROM run_usage_fold_state WHERE run_id = ANY($1)),
					(SELECT count(*) FROM run_usage_model_folds WHERE run_id = ANY($1)),
					(SELECT count(*) FROM run_usage WHERE run_id = ANY($1)),
					(SELECT count(*) FROM runs WHERE id = ANY($1))`, []uuid.UUID{lead, child}).Scan(&states, &folds, &usage, &runs); err != nil {
					t.Fatal(err)
				}
				if states+folds+usage+runs != 0 {
					t.Fatalf("leftovers after delete: state=%d folds=%d usage=%d runs=%d", states, folds, usage, runs)
				}
				// The same lead id upserted after the delete is the FK violation, with no state row.
				err := e.upsert(t, e.q, lead, "s", "m", 2, 1)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
					t.Fatalf("upsert after delete = %v, want 23503", err)
				}
				e.wantState(t, "after failed upsert", lead, false, false)
			})
		}
	}
}

// -----------------------------------------------------------------------------------------

// Plan properties of the two statements the protocol leans on, under a generic plan (what a
// prepared pgx statement settles on): the delete's lock EXISTS stays a one-time filter, and the
// fold's run_usage access goes through the primary key, never a sequential scan.
func TestRunUsageFoldPlanPropertiesLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	conn, err := e.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	mustExecTx(e.ctx, t, tx, `SET LOCAL plan_cache_mode = force_generic_plan`)
	explain := func(name, prepared, args string) string {
		t.Helper()
		mustExecTx(e.ctx, t, tx, "PREPARE "+name+" AS "+prepared)
		rows, err := tx.Query(e.ctx, "EXPLAIN EXECUTE "+name+"("+args+")", pgx.QueryExecModeSimpleProtocol)
		if err != nil {
			t.Fatalf("explain %s: %v", name, err)
		}
		defer rows.Close()
		var sb strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			sb.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return sb.String()
	}
	id := uuid.New().String()
	del := explain("fold_del", store.DeleteRunUsageSQL, "'"+id+"'")
	if !strings.Contains(del, "One-Time Filter") {
		t.Errorf("DeleteRunUsage generic plan has no One-Time Filter:\n%s", del)
	}
	// The planner may legitimately prefer a sequential scan on a near-empty table; disabling it
	// makes the assertion about reachability: the run_id qual must be pushable into the view's
	// run_usage scan, or the plan would have to read the whole table.
	mustExecTx(e.ctx, t, tx, `SET LOCAL enable_seqscan = off`)
	fold := explain("fold_ins", store.InsertRunUsageModelFoldsSQL, "'{"+id+"}'")
	if !strings.Contains(fold, "run_usage_pkey") {
		t.Errorf("fold insert does not use run_usage_pkey:\n%s", fold)
	}
	if regexp.MustCompile(`Seq Scan on run_usage(\s|$)`).MatchString(fold) {
		t.Errorf("fold insert scans run_usage sequentially:\n%s", fold)
	}
}

// -----------------------------------------------------------------------------------------

// pauseAt's cleanup must end the operations it parked, and a step hook must be bound to the
// operations started under its token: an operation that outlives its pauseAt (a materializer
// stuck past the join timeout) must never fire a hook installed by a later one.
func TestPauseAtCleanupJoinsParkedMaterializerLiveDB(t *testing.T) {
	e := newFoldEnv(t)
	if store.StepHookInstalledForTest() {
		t.Fatal("a step hook is already installed: an earlier test leaked its entry")
	}
	// mk takes the calling test's t and is only ever called on that test's goroutine.
	mk := func(t *testing.T) uuid.UUID {
		t.Helper()
		run := e.run(t, "completed")
		if err := e.upsert(t, e.q, run, "s1", "model-a", 0, 1000); err != nil {
			t.Fatal(err)
		}
		return run
	}

	// Part (i): a subtest parks a materializer at step b and returns without releasing it. Its
	// cleanup (release, cancel, join, restore) must have run by the time the subtest returns.
	var parked *bgOp
	var fired *atomic.Int32
	t.Run("parks and returns without releasing", func(t *testing.T) {
		pause := e.pauseAtState(t, "b")
		fired = &pause.fired
		parked = e.matBG(t, mk(t))
		mustReach(t, pause.reached)
	})
	select {
	case <-parked.finished:
	default:
		t.Fatal("the parked materializer was not joined by the pauseAt cleanup")
	}
	if store.StepHookInstalledForTest() {
		t.Fatal("the pauseAt entry was not restored")
	}
	if e.activePause() != nil {
		t.Fatal("the active pause token was not cleared")
	}
	before := fired.Load()
	if n := e.materialize(t, mk(t)); n != 1 {
		t.Fatalf("fresh materialize = %d, want 1", n)
	}
	if r := e.matBG(t, mk(t)).wait(t); r.err != nil || r.n != 1 {
		t.Fatalf("fresh background materializer = %d, %v; want 1, nil", r.n, r.err)
	}
	if got := fired.Load(); got != before {
		t.Fatalf("the old hook fired %d more times for fresh materializers", got-before)
	}

	// Part (ii): the cleanup's join times out on a stuck operation. The stuck operation ignores
	// cancellation (it runs on context.WithoutCancel of its ctx, which keeps the old token) and
	// parks behind a gate release does not open. The join timeout and the reporter are swapped
	// so the timeout is observed, never failing the real t. With the old entry restored, a
	// replacement entry is installed on the same env; the stuck operation's continuation, and a
	// direct dispatcher call with the old token's ctx, must fire neither replacement.
	rounds := []struct {
		name string
		// install installs the replacement entry and returns how often it fired, a ctx that
		// positively fires it, and a function that unparks it.
		install func(t *testing.T) (fired func() int64, positive context.Context, unpark func())
	}{
		{"token-bound replacement", func(t *testing.T) (func() int64, context.Context, func()) {
			pause := e.pauseAtState(t, "b")
			return func() int64 { return int64(pause.fired.Load()) }, store.WithStepToken(e.ctx, pause.token), pause.release
		}},
		{"tokenless replacement", func(t *testing.T) (func() int64, context.Context, func()) {
			var n atomic.Int64
			restore := store.SetRunUsageFoldStepHook(func(context.Context, string) { n.Add(1) })
			t.Cleanup(restore)
			return n.Load, e.ctx, func() {}
		}},
	}
	for _, r := range rounds {
		t.Run(r.name, func(t *testing.T) {
			oldTimeout, oldReport := store.PauseJoinTimeout, store.PauseJoinReport
			var reported []error
			store.PauseJoinTimeout = 50 * time.Millisecond
			store.PauseJoinReport = func(_ *testing.T, err error) { reported = append(reported, err) }
			t.Cleanup(func() { store.PauseJoinTimeout, store.PauseJoinReport = oldTimeout, oldReport })

			hold := make(chan struct{})
			var holdOnce sync.Once
			openHold := func() { holdOnce.Do(func() { close(hold) }) }
			t.Cleanup(openHold)
			stuckRun := mk(t) // t must not be used inside the goroutine
			old := e.installPause("b", hold)
			// Idempotent backstop: if anything below fails before the explicit finishPause, the
			// entry and the active token are still restored (finishPause runs once).
			t.Cleanup(func() { openHold(); e.finishPause(t, old) })
			stuck := e.bg(t, func(ctx context.Context, conn *pgxpool.Conn) (int64, error) {
				return store.MaterializeRunUsageFolds(context.WithoutCancel(ctx), conn, []uuid.UUID{stuckRun})
			})
			mustReach(t, old.reached)

			// The real cleanup path: it times out on the stuck operation and reports it.
			e.finishPause(t, old)
			if len(reported) != 1 || !errors.Is(reported[0], errPauseJoinTimeout) {
				t.Fatalf("join reports = %v, want exactly one join timeout", reported)
			}
			select {
			case <-stuck.finished:
				t.Fatal("the stuck operation finished before its gate opened")
			default:
			}
			if store.StepHookInstalledForTest() {
				t.Fatal("the old entry was not restored after the join timeout")
			}

			// Replacement entry, same env, while the stuck operation still carries the old token.
			fired, positive, unpark := r.install(t)
			unpark() // a token-bound replacement would park a firing hook; fired counts entries
			oldCtx := store.WithStepToken(e.ctx, old.token)
			store.DispatchStepHookForTest(oldCtx, "b")
			if got := fired(); got != 0 {
				t.Fatalf("a dispatcher call with the old token's ctx fired the replacement %d times", got)
			}
			// The other cross case: a token-bound replacement must not fire for a tokenless ctx
			// (a tokenless replacement is meant to, which its positive control below covers).
			if positive != e.ctx {
				store.DispatchStepHookForTest(e.ctx, "b")
				if got := fired(); got != 0 {
					t.Fatalf("a tokenless dispatcher call fired the token-bound replacement %d times", got)
				}
			}

			// The stuck operation's continuation: it must reach the dispatcher, with the old token,
			// while the replacement is installed, and fire nothing.
			baseline := old.token.Calls()
			openHold()
			if err := joinOps([]*bgOp{stuck}, 20*time.Second); err != nil {
				t.Fatalf("stuck operation: %v", err)
			}
			if got := old.token.Calls() - baseline; got < 1 {
				t.Fatalf("the continuation made %d dispatcher calls with the old token, want at least 1 (non-vacuous)", got)
			}
			if got := fired(); got != 0 {
				t.Fatalf("the old operation's continuation fired the replacement %d times", got)
			}

			// Positive control: a ctx the replacement is meant for does fire it.
			store.DispatchStepHookForTest(positive, "b")
			if got := fired(); got != 1 {
				t.Fatalf("a matching ctx fired the replacement %d times, want 1", got)
			}
		})
	}
}
