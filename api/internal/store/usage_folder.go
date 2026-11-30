package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// Production defaults for the UsageFolder (issue #4700 M2). Every one is overridable through
// UsageFolderOptions so tests run in milliseconds.
const maxFolderLaneLimit int32 = MaxRunUsageFoldBatch

const (
	usageFolderParentTimeout  = 5 * time.Second
	usageFolderLaneTimeout    = 2500 * time.Millisecond
	usageFolderKickTimeout    = 5 * time.Second
	usageFolderSkipTTL        = 10 * time.Minute
	usageFolderMissingBackoff = 5 * time.Minute
	usageFolderMaxKicks       = 2
	// usageFolderMaxSkip bounds the in-memory skip set (and so the @skip array every lane
	// query carries). When it is full of unexpired entries the soonest-to-expire one is
	// evicted; an evicted run is merely retried earlier than its TTL.
	usageFolderMaxSkip = 1000
	// usageFolderMissingWindow is the number of eligible runs one missing-lane query inspects. It
	// MUST equal the LIMIT literal in ListMissingRunUsageFoldRuns (queries/run_usage_folds.sql):
	// a window shorter than this means the traversal reached the end.
	usageFolderMissingWindow int32 = 2000
	// usageFolderRollbackTimeout bounds the cleanup rollback of a lane query's transaction. A
	// capped query phase (see UsageFolder.Pass) bounds it further, to the end of that phase, so a
	// slow cleanup cannot spend the time kept to attempt the lane's pending retries.
	usageFolderRollbackTimeout = 2 * time.Second
)

// UsageFolderDB is what the folder needs from the pool: transactions for the materializer
// and plain queries for the lane selects. *pgxpool.Pool satisfies it.
type UsageFolderDB interface {
	RunUsageFoldBeginner
	DBTX
}

// UsageFolderOptions tunes a UsageFolder. The zero value of every field means the production
// default, so a test overrides only what it needs.
type UsageFolderOptions struct {
	// Materialize replaces MaterializeRunUsageFolds (tests inject failures or blocking).
	Materialize func(ctx context.Context, ids []uuid.UUID) (int64, error)
	// OnFolded is called after every kick's materialization, with its outcome. Test hook.
	OnFolded func(runID uuid.UUID, n int64, err error)
	// Now replaces time.Now for the skip TTL and the missing-lane backoff.
	Now func() time.Time
	// OnLane is called with "stale" or "missing" as each lane of a Pass starts. Test hook.
	OnLane func(lane string)

	ParentTimeout  time.Duration // whole-Pass deadline (default 5s)
	LaneTimeout    time.Duration // per-lane cap, itself bounded by what is left of the parent (2.5s)
	KickTimeout    time.Duration // one kick's materialization (5s)
	SkipTTL        time.Duration // how long a run that failed on its own is excluded (10m)
	MissingBackoff time.Duration // pause after a full missing-lane traversal found nothing (5m)
	LaneLimit      int32         // attempts per lane per tick (MaxRunUsageFoldBatch)
	MaxKicks       int           // concurrent kick goroutines (2)
}

// UsageFolder keeps run_usage_model_folds fresh. Two producers feed MaterializeRunUsageFolds:
//
//   - Notify, wired as a run-lifecycle hook, kicks a one-run materialization the moment a run
//     reaches a terminal status. It is the fast path and strictly best-effort.
//   - Pass, registered on the sweeper, is the safety net: it walks a stale lane and a missing
//     lane, so terminal writes that never kicked (a dropped kick, direct SQL, a writer that
//     staled an already-folded run) are caught.
//
// Every materializer call goes through one semaphore: two concurrent calls on the same NEW
// run make one whole batch fail with 55P03 (see MaterializeRunUsageFolds), so the folder
// serialises its own calls.
type UsageFolder struct {
	opt UsageFolderOptions
	db  UsageFolderDB
	mat chan struct{} // capacity 1: serialises every Materialize call

	baseCtx    context.Context
	baseCancel context.CancelFunc

	kickMu sync.Mutex
	closed bool
	slots  int
	wg     sync.WaitGroup

	passMu         sync.Mutex
	tick           uint64
	staleCursor    uuid.UUID
	missingC       time.Time
	missingCID     uuid.UUID
	missingFound   bool
	missingBackoff time.Time
	// retryStale / retryMissing hold the ids that a lane deadline cut short: a batch that failed
	// on the deadline, the tail of an interrupted run-by-run loop, a single run that was never
	// attempted (the materializer was busy) or failed with under half a lane budget left after
	// acquiring it, and the ids a lane selected but had no time left to attempt. Subsequent Passes
	// retry them run by run (subject to the per-tick retry allowance, see planLane), after the
	// lane's query and before it folds the ids that query returned (see Pass). Each queue holds at most LaneLimit ids, in retry order (guarded by passMu).
	retryStale   []uuid.UUID
	retryMissing []uuid.UUID
	// staleFreshTurn / missingFreshTurn make a lane's next query turn a fresh-only one while a
	// retry is pending: with LaneLimit 1 they alternate the lane's ticks, and with a larger
	// LaneLimit they are set when a capped query timed out (see planLane). planLane clears them
	// whenever nothing is pending (guarded by passMu).
	staleFreshTurn   bool
	missingFreshTurn bool

	skipMu sync.Mutex
	skip   map[uuid.UUID]time.Time

	// Test seams, nil in production; set before any Notify or Pass (see the export_test setters).
	// budgetHook replaces the remaining-time read in fullBudget; waitHook is called when
	// materialize finds the semaphore busy, before it blocks.
	budgetHook func(ctx context.Context, site budgetSite) time.Duration
	waitHook   func(ids []uuid.UUID)
	// selectedHook is called with the lane name and the ids a lane's fresh query returned, after
	// every successful query.
	selectedHook func(lane string, ids []uuid.UUID)
}

// NewUsageFolder builds a folder over db. db may be nil only when opts.Materialize is set
// and Pass is never called (unit tests of the kick path).
func NewUsageFolder(db UsageFolderDB, opts UsageFolderOptions) *UsageFolder {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ParentTimeout <= 0 {
		opts.ParentTimeout = usageFolderParentTimeout
	}
	if opts.LaneTimeout <= 0 {
		opts.LaneTimeout = usageFolderLaneTimeout
	}
	if opts.KickTimeout <= 0 {
		opts.KickTimeout = usageFolderKickTimeout
	}
	if opts.SkipTTL <= 0 {
		opts.SkipTTL = usageFolderSkipTTL
	}
	if opts.MissingBackoff <= 0 {
		opts.MissingBackoff = usageFolderMissingBackoff
	}
	if opts.LaneLimit <= 0 || opts.LaneLimit > maxFolderLaneLimit {
		opts.LaneLimit = maxFolderLaneLimit
	}
	if opts.MaxKicks <= 0 {
		opts.MaxKicks = usageFolderMaxKicks
	}
	f := &UsageFolder{opt: opts, db: db, mat: make(chan struct{}, 1), skip: map[uuid.UUID]time.Time{}}
	if opts.Materialize == nil {
		f.opt.Materialize = func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			return MaterializeRunUsageFolds(ctx, db, ids)
		}
	}
	f.baseCtx, f.baseCancel = context.WithCancel(context.Background())
	f.resetMissingCursor()
	return f
}

func (f *UsageFolder) resetMissingCursor() {
	f.missingC = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	f.missingCID = uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")
}

func terminalRunStatus(s string) bool {
	return s == "completed" || s == "failed" || s == "cancelled"
}

// budgetSite names a place that measures the remaining budget; it only exists so a test can
// tell the reads apart through budgetHook.
type budgetSite string

const (
	siteRetry        budgetSite = "retry"
	siteFold         budgetSite = "fold"
	siteFoldEach     budgetSite = "foldEach"
	siteKick         budgetSite = "kick"
	siteMissingQuery budgetSite = "missingQuery"
)

// materialize runs one materializer call under the folder-wide semaphore; waiting for it
// honours ctx. full reports whether, once the semaphore was acquired, ctx still had at least
// half a lane budget (fullBudget): the budget is measured AFTER the wait, so a call that spent
// its lane queued behind a kick is not mistaken for a run that ran out of time on its own.
// A call that never acquired the semaphore (ctx ended first, or was already done) returns a
// *materializerBusyError and full=false: the run itself was never attempted.
func (f *UsageFolder) materialize(ctx context.Context, ids []uuid.UUID, site budgetSite) (n int64, full bool, err error) {
	if cerr := ctx.Err(); cerr != nil {
		return 0, false, &materializerBusyError{err: cerr}
	}
	select {
	case f.mat <- struct{}{}:
	default:
		if f.waitHook != nil {
			f.waitHook(ids)
		}
		select {
		case f.mat <- struct{}{}:
		case <-ctx.Done():
			return 0, false, &materializerBusyError{err: ctx.Err()}
		}
	}
	defer func() { <-f.mat }()
	// The blocking select picks at random when the slot frees as ctx ends, so a call can win
	// the slot with ctx already cancelled (a cancel leaves a far deadline, so fullBudget would
	// report true). Such a call never attempts the run: class it busy, not as its own failure.
	if cerr := ctx.Err(); cerr != nil {
		return 0, false, &materializerBusyError{err: cerr}
	}
	full = f.fullBudget(ctx, site)
	n, err = f.opt.Materialize(ctx, ids)
	return n, full, err
}

// materializerBusyError means ctx ended before the call could run: while it was still waiting
// for the folder-wide semaphore (a kick held it), on entry, or just as it won the slot. The run
// itself was never attempted, so it must not be skipped.
type materializerBusyError struct{ err error }

func (e *materializerBusyError) Error() string {
	return "materializer not reached: " + e.err.Error()
}
func (e *materializerBusyError) Unwrap() error { return e.err }

// fullBudget reports whether ctx still has at least half a lane budget, i.e. an attempt that
// runs out of time did so on its own and not because the parent deadline cut the lane short.
// For a materializer call it is measured after the semaphore was acquired (see materialize).
// A ctx without a deadline always has the full budget. site only matters to budgetHook.
func (f *UsageFolder) fullBudget(ctx context.Context, site budgetSite) bool {
	dl, ok := ctx.Deadline()
	if !ok {
		return true
	}
	remaining := time.Until(dl)
	if f.budgetHook != nil {
		remaining = f.budgetHook(ctx, site)
	}
	return remaining >= f.opt.LaneTimeout/2
}

// readTx runs fn in a short read-only transaction with a server-side statement_timeout of
// stmtTimeout (a whole lane budget, or the quarter of it a capped query phase gets). pgx v5 sends
// a best-effort CancelRequest when ctx ends (pgconn asyncClose), but it is not guaranteed to
// arrive, so the server-side bound is the backstop that stops a slow lane query from running on
// after the lane gave up. The cleanup rollback runs on a context detached from ctx, bounded by
// usageFolderRollbackTimeout and, when rollbackBy is set, by that instant: a rollback cut short
// closes the connection, which the pool then discards.
func (f *UsageFolder) readTx(ctx context.Context, stmtTimeout time.Duration, rollbackBy time.Time, fn func(q *Queries) error) error {
	tx, err := f.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() {
		until := time.Now().Add(usageFolderRollbackTimeout)
		if !rollbackBy.IsZero() && rollbackBy.Before(until) {
			until = rollbackBy
		}
		rctx, rcancel := context.WithDeadline(context.WithoutCancel(ctx), until)
		defer rcancel()
		if rerr := tx.Rollback(rctx); rerr != nil && !errors.Is(rerr, pgx.ErrTxClosed) {
			slog.Debug("usage fold lane query rollback failed", "error", rerr)
		}
	}()
	ms := stmtTimeout.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", ms)); err != nil {
		return err
	}
	return fn(New(tx))
}

// routineLaneDeadline reports whether err is a lane running out of its budget (the lane
// context's deadline or the server-side statement_timeout), which is routine under load and
// retried on subsequent ticks, as opposed to a real failure.
func routineLaneDeadline(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "57014" && !isCanceledByUser(pgErr)
}

// isCanceledByUser tells a statement_timeout apart from a cancel request (both are 57014).
func isCanceledByUser(pgErr *pgconn.PgError) bool {
	return pgErr.Message == "canceling statement due to user request"
}

// Notify satisfies workersvc.RunLifecycle. For a terminal status it starts a bounded
// background materialization of that run; anything else, a folder that is shutting down, or
// a full set of kick slots is ignored (the Pass catches what a kick misses). It never blocks
// and never reports an error: it is called on the request path.
func (f *UsageFolder) Notify(runID uuid.UUID, status string) {
	if !terminalRunStatus(status) {
		return
	}
	f.kickMu.Lock()
	if f.closed || f.slots >= f.opt.MaxKicks {
		f.kickMu.Unlock()
		return
	}
	f.slots++
	f.wg.Add(1)
	f.kickMu.Unlock()

	go func() {
		defer f.wg.Done()
		defer func() {
			f.kickMu.Lock()
			f.slots--
			f.kickMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(f.baseCtx, f.opt.KickTimeout)
		defer cancel()
		n, _, err := f.materialize(ctx, []uuid.UUID{runID}, siteKick)
		if err != nil {
			slog.Warn("usage fold kick failed", "run_id", runID, "error", err)
		}
		if h := f.opt.OnFolded; h != nil {
			h(runID, n, err)
		}
	}()
}

// Wait stops accepting kicks and waits for the in-flight ones, bounded by ctx. When ctx ends
// first the remaining kicks are cancelled and ctx's error is returned.
func (f *UsageFolder) Wait(ctx context.Context) error {
	f.kickMu.Lock()
	f.closed = true
	f.kickMu.Unlock()

	done := make(chan struct{})
	go func() {
		f.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		f.baseCancel()
		return ctx.Err()
	}
}

// Pass is the sweeper pass: it returns how many runs it folded. See the type comment. One
// lane failing never stops the other; the errors are joined.
//
// Each lane runs, in this order: (1) its fresh query, (2) its pending retries, (3) the fold of
// the ids the query returned. The query comes first so that a retry a busy or slow materializer
// keeps cutting short cannot stop the lane from selecting new work; the retries come before the
// fold so that, when the lane runs both phases, a run kept pending still gets the lane's first
// materializer call (a fresh-only tick, see planLane, runs no retries). When a lane has
// both retries and a fresh query due, the query phase is capped to a quarter of the lane budget
// (and so is its rollback), which plans the retries the rest of it (three quarters when
// the query runs to the cap): that is the time planned for a retry. Whether an
// attempt completes is still up to the database. A capped query that times out makes the lane's
// next query turn uncapped and fresh-only, with the pending retries keeping their queue; the
// turn after is capped again.
//
// The accepted trade-off: when the retries use up a lane, that tick's fresh ids are queued
// unattempted and come back as single-run retries (when the queue already holds LaneLimit ids they
// are dropped and found again after the cursor wraps); that is correct, at lower throughput under
// sustained contention.
func (f *UsageFolder) Pass(ctx context.Context) (int64, error) {
	f.passMu.Lock()
	defer f.passMu.Unlock()

	pctx, cancel := context.WithTimeout(ctx, f.opt.ParentTimeout)
	defer cancel()

	f.tick++
	lanes := []struct {
		name string
		run  func(context.Context) (int64, error)
	}{{"stale", f.staleLane}, {"missing", f.missingLane}}
	if f.tick%2 == 0 {
		lanes[0], lanes[1] = lanes[1], lanes[0]
	}

	var total int64
	var errs []error
	// laneErr records a lane's failure. Running out of budget is routine under load: it is
	// logged at Warn and not reported, so the sweeper does not log an error every tick. A lane
	// can return a joined error (its query failed AND a retry ran out of time), so each part is
	// classed on its own: a routine deadline must not hide a real failure joined with it.
	var laneErr func(name string, err error)
	laneErr = func(name string, err error) {
		if j, ok := err.(interface{ Unwrap() []error }); ok {
			for _, part := range j.Unwrap() {
				laneErr(name, part)
			}
			return
		}
		if routineLaneDeadline(err) {
			slog.Warn("usage fold lane ran out of budget", "lane", name, "error", err)
			return
		}
		errs = append(errs, fmt.Errorf("usage fold %s lane: %w", name, err))
	}
	for _, l := range lanes {
		if err := pctx.Err(); err != nil {
			laneErr(l.name, err)
			continue
		}
		if h := f.opt.OnLane; h != nil {
			h(l.name)
		}
		// WithTimeout under pctx yields min(what is left of the parent, LaneTimeout).
		lctx, lcancel := context.WithTimeout(pctx, f.opt.LaneTimeout)
		n, err := l.run(lctx)
		lcancel()
		total += n
		if err != nil {
			laneErr(l.name, err)
		}
	}
	return total, errors.Join(errs...)
}

// lanePlan is how one lane tick splits its LaneLimit allowance and its time.
type lanePlan struct {
	retries int   // pending retries to attempt first
	limit   int32 // ids the fresh query may return; 0: no query this tick
	capped  bool  // retries and a query are both due: the query phase gets a quarter of the lane
}

// planLane splits the per-tick allowance (LaneLimit attempts) between pending retries and a fresh
// query. queryDue is false while the missing lane backs off. With LaneLimit above 1, retries take
// at most LaneLimit-1 attempts and the query keeps at least one; that capped query phase gets a
// quarter of the lane. When a capped query times out (its query-phase deadline, a quarter of the lane, or the
// statement_timeout; see staleLane and missingLane) *freshTurn is set, and the lane's next query turn is uncapped and fresh-only: LaneLimit ids, no retries (they
// keep their queue), a whole lane budget for the query. The turn after that is capped again, so
// the retries get their slots first; a query that stays slow makes the lane alternate. With
// LaneLimit 1 the two cannot share a tick, so a lane with a retry pending alternates, per lane
// (*freshTurn): a retry tick (one retry, no query), then a fresh tick (a query for one run, no
// retry), and so on until nothing is pending. This plans the slots only: a pass can run out of
// parent budget before a lane, and finishLane returns before retrying when the lane context ended
// with its query.
func (f *UsageFolder) planLane(pending int, queryDue bool, freshTurn *bool) lanePlan {
	limit := int(f.opt.LaneLimit)
	if pending == 0 {
		*freshTurn = false
		if !queryDue {
			return lanePlan{}
		}
		return lanePlan{limit: f.opt.LaneLimit}
	}
	if !queryDue {
		return lanePlan{retries: min(pending, limit)}
	}
	if limit > 1 {
		if *freshTurn {
			*freshTurn = false
			return lanePlan{limit: f.opt.LaneLimit}
		}
		r := min(pending, limit-1)
		return lanePlan{retries: r, limit: f.opt.LaneLimit - int32(r), capped: true} //nolint:gosec // G115: r < LaneLimit (an int32).
	}
	if *freshTurn {
		*freshTurn = false
		return lanePlan{limit: 1}
	}
	*freshTurn = true
	return lanePlan{retries: 1}
}

// queryPhase returns what a lane's query runs under: its context, the statement_timeout, and the
// instant its rollback must be done by (zero: no bound beyond usageFolderRollbackTimeout). An
// uncapped query gets the lane context and a whole lane budget. A capped one gets a quarter of
// what is left of the lane now, at the lane's start: ctx is cut there and so is the rollback,
// which leaves the pending retries the rest of the lane.
func (f *UsageFolder) queryPhase(ctx context.Context, capped bool) (qctx context.Context, cancel context.CancelFunc, stmtTimeout time.Duration, rollbackBy time.Time) {
	dl, ok := ctx.Deadline()
	if !capped || !ok {
		return ctx, func() {}, f.opt.LaneTimeout, time.Time{}
	}
	now := time.Now()
	by := now.Add(dl.Sub(now) / 4)
	qctx, cancel = context.WithDeadline(ctx, by)
	return qctx, cancel, by.Sub(now), by
}

// querySkip is what a fresh query must not return: the skipped runs and the pending retries (a
// pending run is still stale or missing in the database).
func (f *UsageFolder) querySkip(pending []uuid.UUID) []uuid.UUID {
	return append(f.skipList(), pending...)
}

func (f *UsageFolder) noteSelected(lane string, ids []uuid.UUID) {
	if h := f.selectedHook; h != nil {
		h(lane, slices.Clone(ids))
	}
}

// queueRetry appends ids to *queue, after the ids already there, skipping duplicates, until the
// queue holds LaneLimit ids. An id left out stays stale or missing in the database and is found
// again once its lane's cursor wraps.
func (f *UsageFolder) queueRetry(queue *[]uuid.UUID, ids ...uuid.UUID) {
	for _, id := range ids {
		if len(*queue) >= int(f.opt.LaneLimit) {
			return
		}
		if !slices.Contains(*queue, id) {
			*queue = append(*queue, id)
		}
	}
}

// rotateToTail moves id, if queued, behind every other queued id.
func rotateToTail(queue *[]uuid.UUID, id uuid.UUID) {
	i := slices.Index(*queue, id)
	if id == uuid.Nil || i < 0 || i == len(*queue)-1 {
		return
	}
	*queue = append(append((*queue)[:i:i], (*queue)[i+1:]...), id)
}

// finishLane runs a lane's phases after its query: the pending retries, then the fold of ids (the
// query's result; qerr is its failure, in which case there are none). A failed query stops the
// lane only when the lane context ended with it. When a retry ends the lane, ids are queued
// unattempted, behind the retries still pending, and the run that reached the materializer and
// ran out of time without a full budget goes to the tail: it was cut short, not at fault, and
// must not hold up the runs behind it every tick.
func (f *UsageFolder) finishLane(ctx context.Context, queue *[]uuid.UUID, retries int, ids []uuid.UUID, qerr error) (int64, error) {
	if qerr != nil && ctx.Err() != nil {
		return 0, qerr
	}
	n0, rotate, rerr := f.retryPending(ctx, queue, retries)
	if rerr != nil {
		f.queueRetry(queue, ids...)
		rotateToTail(queue, rotate)
		return n0, errors.Join(qerr, rerr)
	}
	n1, ferr := f.fold(ctx, ids, queue)
	return n0 + n1, errors.Join(qerr, ferr)
}

func (f *UsageFolder) staleLane(ctx context.Context) (int64, error) {
	plan := f.planLane(len(f.retryStale), true, &f.staleFreshTurn)
	var ids []uuid.UUID
	var qerr error
	if plan.limit > 0 {
		skip := f.querySkip(f.retryStale)
		qctx, qcancel, stmt, by := f.queryPhase(ctx, plan.capped)
		qerr = f.readTx(qctx, stmt, by, func(q *Queries) error {
			var err error
			ids, err = q.ListStaleRunUsageFoldRuns(qctx, ListStaleRunUsageFoldRunsParams{
				After: f.staleCursor, Skip: skip, Lim: plan.limit,
			})
			return err
		})
		qcancel()
		if qerr != nil {
			if plan.capped && routineLaneDeadline(qerr) {
				f.staleFreshTurn = true
			}
			// The cursor stays where it was; the next tick (one sweeper interval away) retries.
			ids = nil
		} else {
			// Advance even when the fold below fails or times out: the unfolded runs stay stale and
			// come back on the wrap, so one stuck batch cannot starve the lane.
			if len(ids) < int(plan.limit) {
				f.staleCursor = uuid.Nil
			} else {
				f.staleCursor = ids[len(ids)-1]
			}
			f.noteSelected("stale", ids)
		}
	}
	return f.finishLane(ctx, &f.retryStale, plan.retries, ids, qerr)
}

// missingLane walks the eligible runs that have no state row, newest first, one window of
// usageFolderMissingWindow runs per call (see ListMissingRunUsageFoldRuns). A traversal ends
// when a window is shorter than the full window; it backs off MissingBackoff only when the
// whole traversal found no candidate, even a capped one. A failed query (including the lane
// deadline or the server-side statement_timeout) also backs off, so a scan slower than the lane
// budget is retried every MissingBackoff, not every tick, but only for an uncapped query that
// began with at least half a lane budget (fullBudget): a capped query is cut short by design, and
// a short budget at the lane's start says nothing about the query. A capped query that times out
// does not back off; it makes the lane's next query turn uncapped (see planLane), and if that
// full-budget query fails too, the backoff applies. The backoff gates only the query: the
// pending retries and the fold of what the query returned always run.
func (f *UsageFolder) missingLane(ctx context.Context) (int64, error) {
	now := f.opt.Now()
	plan := f.planLane(len(f.retryMissing), !now.Before(f.missingBackoff), &f.missingFreshTurn)
	var ids []uuid.UUID
	var qerr error
	if plan.limit > 0 {
		fullQuery := !plan.capped && f.fullBudget(ctx, siteMissingQuery)
		var rows []ListMissingRunUsageFoldRunsRow
		skip := f.querySkip(f.retryMissing)
		qctx, qcancel, stmt, by := f.queryPhase(ctx, plan.capped)
		qerr = f.readTx(qctx, stmt, by, func(q *Queries) error {
			var err error
			rows, err = q.ListMissingRunUsageFoldRuns(qctx, ListMissingRunUsageFoldRunsParams{
				C:    pgtype.Timestamptz{Time: f.missingC, Valid: true},
				Cid:  f.missingCID,
				Skip: skip,
				Lim:  plan.limit,
			})
			return err
		})
		qcancel()
		if qerr != nil {
			if plan.capped && routineLaneDeadline(qerr) {
				f.missingFreshTurn = true
			}
			if fullQuery {
				f.missingBackoff = now.Add(f.opt.MissingBackoff)
			}
		} else {
			ids = f.advanceMissing(rows, plan.limit, now)
			f.noteSelected("missing", ids)
		}
	}
	return f.finishLane(ctx, &f.retryMissing, plan.retries, ids, qerr)
}

// advanceMissing moves the missing lane's cursor over a successful window and returns the
// candidate ids it holds.
func (f *UsageFolder) advanceMissing(rows []ListMissingRunUsageFoldRunsRow, limit int32, now time.Time) []uuid.UUID {
	var ids []uuid.UUID
	var oldest, end *ListMissingRunUsageFoldRunsRow
	for i := range rows {
		r := &rows[i]
		if r.WindowEnd {
			end = r
			continue
		}
		ids = append(ids, r.ID)
		if oldest == nil || r.CreatedAt.Time.Before(oldest.CreatedAt.Time) ||
			(r.CreatedAt.Time.Equal(oldest.CreatedAt.Time) && r.ID.String() < oldest.ID.String()) {
			oldest = r
		}
	}
	if len(ids) > 0 {
		f.missingFound = true
	}
	switch {
	case len(ids) >= int(limit):
		// More candidates may remain in this window: continue after the last one taken.
		f.missingC, f.missingCID = oldest.CreatedAt.Time, oldest.ID
	case end != nil && end.WindowRows >= usageFolderMissingWindow:
		// The whole window was scanned; the next one starts after its oldest run.
		f.missingC, f.missingCID = end.CreatedAt.Time, end.ID
	default:
		// A short (or empty) window: the traversal reached the end. One that found nothing at
		// all backs off; either way the next one starts from the newest run again.
		if !f.missingFound {
			f.missingBackoff = now.Add(f.opt.MissingBackoff)
		}
		f.missingFound = false
		f.resetMissingCursor()
	}
	return ids
}

// retryPending retries, run by run, the ids queued by an earlier tick, at most allowance of them.
// Progress persists in *pending: an id leaves it once it folded, or once it was skipped for the
// TTL, either because it failed on its own (not a deadline), or because it ran out of time ALONE
// with at least half a lane budget left, measured after it acquired the materializer. An id that
// never acquired the materializer (a kick held it until the lane ended) stays, uncharged by the
// TTL, and so does one that ran out of time with a shorter budget.
//
// When the lane context ends the loop stops and returns an error whose %w target is the lane
// context's own error (the materializer's error is only quoted: it need not wrap it). It also
// returns rotate, the kept id that reached the materializer and ran out of time without a full
// budget, so the lane can move it behind the rest of the queue; a busy id never rotates.
//
// The caller picks the allowance (see planLane): a lane never attempts more than LaneLimit
// pending retries plus new ids in one tick. (The run-by-run retry inside fold of a batch that
// just failed re-attempts the SAME runs of that batch, which the approved contract calls out
// explicitly, so it is not charged again.)
func (f *UsageFolder) retryPending(ctx context.Context, pending *[]uuid.UUID, allowance int) (total int64, rotate uuid.UUID, err error) {
	for attempts := 0; len(*pending) > 0 && attempts < allowance; attempts++ {
		id := (*pending)[0]
		n, full, merr := f.materialize(ctx, []uuid.UUID{id}, siteRetry)
		if merr == nil {
			total += n
			*pending = (*pending)[1:]
			continue
		}
		if cerr := ctx.Err(); cerr != nil {
			var busy *materializerBusyError
			switch {
			case full:
				f.skipRun(id, merr)
				*pending = (*pending)[1:]
			case !errors.As(merr, &busy):
				rotate = id
			}
			return total, rotate, fmt.Errorf("retry of a deadline-failed batch: %w (materializer: %v)", cerr, merr)
		}
		f.skipRun(id, merr)
		*pending = (*pending)[1:]
	}
	return total, uuid.Nil, nil
}

// fold materializes ids as one batch. When the batch fails on its own it retries run by run, and
// a run that fails on its own is skipped for the TTL so one poison run cannot stall the lane.
// When the batch fails because the lane deadline expired, the ids are queued in *retry (behind
// what is already there, see queueRetry) and retried run by run on subsequent ticks, so a run whose
// fold outlasts the lane budget cannot block its neighbours forever. A single run that hits the
// deadline is skipped only when at least half a lane budget was left after it acquired the
// materializer (it ran out of time alone); otherwise, or when it never acquired the materializer,
// it is queued. An interrupted run-by-run loop queues ids[i:]. The error is returned only for a
// failure the lane itself suffers (deadline), never for a run that was individually skipped.
func (f *UsageFolder) fold(ctx context.Context, ids []uuid.UUID, retry *[]uuid.UUID) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	n, full, err := f.materialize(ctx, ids, siteFold)
	if err == nil {
		return n, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		if len(ids) > 1 || !full {
			f.queueRetry(retry, ids...)
		} else {
			f.skipRun(ids[0], err)
		}
		return 0, fmt.Errorf("batch of %d: %w", len(ids), err)
	}
	if len(ids) == 1 {
		f.skipRun(ids[0], err)
		return 0, nil
	}
	slog.Warn("usage fold batch failed, retrying run by run", "runs", len(ids), "error", err)
	var total int64
	for i, id := range ids {
		n1, _, err1 := f.materialize(ctx, []uuid.UUID{id}, siteFoldEach)
		if err1 == nil {
			total += n1
			continue
		}
		if cerr := ctx.Err(); cerr != nil {
			// Out of time part way: the rest, this run included, go on subsequent ticks.
			f.queueRetry(retry, ids[i:]...)
			return total, fmt.Errorf("run-by-run retry: %w", err1)
		}
		f.skipRun(id, err1)
	}
	return total, nil
}

func (f *UsageFolder) skipRun(id uuid.UUID, cause error) {
	slog.Warn("usage fold run skipped", "run_id", id, "ttl", f.opt.SkipTTL.String(), "error", cause)
	now := f.opt.Now()
	f.skipMu.Lock()
	defer f.skipMu.Unlock()
	f.pruneSkipLocked(now)
	if len(f.skip) >= usageFolderMaxSkip {
		var oldest uuid.UUID
		var oldestAt time.Time
		for k, v := range f.skip {
			if oldestAt.IsZero() || v.Before(oldestAt) {
				oldest, oldestAt = k, v
			}
		}
		delete(f.skip, oldest)
	}
	f.skip[id] = now.Add(f.opt.SkipTTL)
}

func (f *UsageFolder) pruneSkipLocked(now time.Time) {
	for k, until := range f.skip {
		if !now.Before(until) {
			delete(f.skip, k)
		}
	}
}

// skipList returns the unexpired skip set (never nil, so the array parameter is empty rather
// than NULL, and NOT (x = ANY(NULL)) would match nothing).
func (f *UsageFolder) skipList() []uuid.UUID {
	f.skipMu.Lock()
	defer f.skipMu.Unlock()
	f.pruneSkipLocked(f.opt.Now())
	out := make([]uuid.UUID, 0, len(f.skip))
	for k := range f.skip {
		out = append(out, k)
	}
	return out
}
