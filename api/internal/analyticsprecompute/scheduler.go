// Package analyticsprecompute schedules the background builds of the stored analytics documents
// (issue #4771, #4837). The sweeper calls Scheduler.Pass every tick; Pass does no I/O and starts at
// most one pass goroutine. A pass walks the sections in a rotating order under one shared time
// budget (the build bound); for each section it reads the status, takes the single-flight advisory
// lock, builds on one snapshot and publishes the generation.
//
// State is kept per section: a section's failure, invalidation and unresolved-publish delays, and
// the failure status the database holds for it, apply to that section only and never defer another
// one. A pass launches when no pass is running and the earliest section delay has passed; a section
// whose own delay is still ahead is skipped without any I/O.
//
// Outcomes of one section, in the order they are classified:
//   - unresolved publish (the commit may have succeeded): not recorded, not a failure; the section
//     is looked at again after 1 minute doubling to 1 hour, and a status read that finds it fresh,
//     or a publish, resets that count;
//   - invalidation (a delete committed mid-build; the data was fine, only stale): not recorded;
//     retried after 1 minute doubling to 1 hour;
//   - budget spent: the shared budget ran out in a section after an earlier section of the same pass
//     had begun building, and the section's own phase failed on that deadline. Not recorded and no
//     backoff; the next pass starts with this section;
//   - failure: everything else, including the expiry of the budget inside the first section that
//     began building. It is recorded on that section's own failure row (so every replica backs off
//     for it together) and delays this process's next attempt at it by 5 minutes doubling to 1 hour.
//     Recording is best effort: if it cannot be written (the database is unreachable) only the local
//     backoff applies. The write is fenced by the section's publish revision the attempt last
//     read, once it holds the lock (the pre-open read until the locked recheck succeeds, then the
//     recheck's; a status or open failure holds no lock and is unfenced). When the store reports the section was published
//     since, the failure is stale: nothing is recorded, no backoff applies (local state resets as
//     after a publish) and the section is looked at again on the next tick;
//   - busy lock (another replica builds): the loop goes on; only that section waits a minute.
//
// Fairness: the walk starts at a rotating index. When the budget ends the pass, the next pass starts
// with the first section that did not complete; otherwise it starts after the first section that
// began building, so one section cannot keep the others from ever being reached.
package analyticsprecompute

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	defaultBuildBound          = 10 * time.Minute
	failureBackoffBase         = 5 * time.Minute
	invalidationBackoffBase    = time.Minute
	unresolvedBackoffBase      = time.Minute
	backoffCap                 = time.Hour
	closeTimeout               = 10 * time.Second
	recordFailureTimeout       = 5 * time.Second
	phaseStatus                = "status"
	phaseOpen                  = "open"
	phaseRecheck               = "recheck"
	phaseBuild                 = store.AnalyticsBuildPhaseBuild
	phasePublish               = store.AnalyticsPublishPhase
	lockBusyRetry              = time.Minute
	analyticsPrecomputeLogName = "analytics precompute"
)

// errPassBudget is the cause of the pass context when the shared pass budget (the build bound) runs
// out, so a deadline from the budget can be told from any other deadline.
var errPassBudget = errors.New("analytics precompute: pass budget spent")

// Section is one stored set: its name, its variant keys and the builder of the whole generation.
type Section struct {
	Name  string
	Keys  []string
	Build func(ctx context.Context, s *store.AnalyticsSnapshot, now time.Time) ([]store.AnalyticsPrecomputedDoc, error)
}

// session is the part of *store.AnalyticsPrecomputeSession a build uses.
type session interface {
	RunBuildObserved(ctx context.Context, observe func(phase string, err error), fn func(ctx context.Context, s *store.AnalyticsSnapshot, counter int64) error) error
	PublishObserved(ctx context.Context, observe func(phase string, err error), section string, counter int64, generatedAt time.Time, docs []store.AnalyticsPrecomputedDoc) error
	Status(ctx context.Context, section string, keys []string) (store.AnalyticsPrecomputeState, error)
	Close(ctx context.Context) (bool, error)
}

type deps struct {
	open   func(ctx context.Context) (s session, acquired bool, err error)
	status func(ctx context.Context, section string, keys []string) (store.AnalyticsPrecomputeState, error)
	// recordFailure writes the section's failure row. expectedRevision, when non-nil, is the publish
	// revision the attempt read; recorded is false (with a nil error) when the section was published
	// since, in which case nothing was written.
	recordFailure func(ctx context.Context, section string, at time.Time, expectedRevision *int64) (recorded bool, err error)
	clock         func() time.Time

	// Test-only hooks, nil in production. waitSelected runs in Wait after it picked the build to
	// wait for, before it blocks. inCompletion runs inside run's completion critical section (done
	// closed, s.mu held) and must not take s.mu. afterBuildExit runs after the completion section,
	// outside s.mu. stopCalled runs at the very top of Stop, before it takes s.mu.
	waitSelected   func()
	inCompletion   func()
	afterBuildExit func()
	stopCalled     func()
}

// sectionState is one section's local scheduling state. It is written only in run's locked outcome
// section.
type sectionState struct {
	nextAttempt   time.Time // do not look at this section before this instant
	failures      int       // recorded failures in a row (5 minute base)
	invalidations int       // invalidated publishes in a row (1 minute base)
	unresolved    int       // unresolved publishes in a row (1 minute base)
}

// Scheduler decides when to build. Construct it with New, call Start with the process context,
// register Pass with the sweeper, and call Stop at shutdown.
type Scheduler struct {
	interval   time.Duration
	sections   []Section
	d          deps
	buildBound time.Duration

	mu       sync.Mutex
	base     context.Context
	running  bool
	states   []sectionState // one per section, indexed like sections
	resumeAt int            // the section the next pass starts its walk at
	checks   int64
	stopped  bool
	done     chan struct{} // closed when the build started by the latest Pass that launched one has finished; nil before the first
}

// Checks returns how many background checks Pass has started. It is an observability counter:
// Pass always returns 0, so it is the only way to tell that a pass launched a check (which may
// then decide that no build is wanted).
func (s *Scheduler) Checks() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checks
}

// New returns a Scheduler on pool that keeps each section's stored set younger than interval.
func New(pool *pgxpool.Pool, interval time.Duration, sections []Section) *Scheduler {
	return NewWithClock(pool, interval, sections, time.Now)
}

// NewWithClock is New with an injected clock, which decides freshness, the backoffs and the
// generated_at stamp. Tests against a real database use it to move time without sleeping.
func NewWithClock(pool *pgxpool.Pool, interval time.Duration, sections []Section, clock func() time.Time) *Scheduler {
	return newScheduler(interval, sections, deps{
		open: func(ctx context.Context) (session, bool, error) {
			s, ok, err := store.OpenAnalyticsPrecomputeSession(ctx, pool)
			if err != nil || !ok {
				return nil, false, err
			}
			return s, true, nil
		},
		status: func(ctx context.Context, section string, keys []string) (store.AnalyticsPrecomputeState, error) {
			return store.ReadAnalyticsPrecomputeStatus(ctx, pool, section, keys)
		},
		recordFailure: func(ctx context.Context, section string, at time.Time, expectedRevision *int64) (bool, error) {
			return store.RecordAnalyticsPrecomputeFailure(ctx, pool, section, at, expectedRevision)
		},
		clock: clock,
	})
}

func newScheduler(interval time.Duration, sections []Section, d deps) *Scheduler {
	return &Scheduler{
		interval: interval, sections: sections, d: d, buildBound: defaultBuildBound, base: context.Background(),
		states: make([]sectionState, len(sections)),
	}
}

// Start sets the context every build derives from: cancelling it (process shutdown) cancels a
// running build and stops Pass from starting new ones. Call it before registering Pass.
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	s.base = ctx
	s.mu.Unlock()
}

// Wait returns when the build that was active at the call has finished (at once when none was).
// It does not stop later Pass calls from launching another build.
func (s *Scheduler) Wait() {
	s.mu.Lock()
	ch := s.done
	s.mu.Unlock()
	if ch == nil {
		return
	}
	if h := s.d.waitSelected; h != nil {
		h()
	}
	<-ch
}

// Stop is for shutdown: it makes every later Pass launch nothing, then blocks until the build
// that was active at the call has finished. Because the flag is set under the same mutex Pass
// holds when it starts a build, no build can start once Stop has returned. It is idempotent.
func (s *Scheduler) Stop() {
	if h := s.d.stopCalled; h != nil {
		h()
	}
	s.mu.Lock()
	s.stopped = true
	ch := s.done
	s.mu.Unlock()
	if ch != nil {
		<-ch
	}
}

// Pass is the sweeper pass. It does no I/O: when no pass is running, the process context is live
// and the earliest section delay has passed, it starts one pass goroutine. It always returns 0: the
// sweeper logs only rows touched; the pass logs its own outcomes.
func (s *Scheduler) Pass(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.base.Err() != nil || s.running || s.d.clock().Before(s.earliestLocked()) {
		return 0, nil
	}
	s.running = true
	s.checks++
	done := make(chan struct{})
	s.done = done
	go s.run(s.base, done)
	return 0, nil
}

// earliestLocked is the earliest section nextAttempt (the zero time when there is none, or when a
// section has no delay). The caller holds s.mu.
func (s *Scheduler) earliestLocked() time.Time {
	var earliest time.Time
	for i, st := range s.states {
		if i == 0 || st.nextAttempt.Before(earliest) {
			earliest = st.nextAttempt
		}
	}
	return earliest
}

type outcomeKind int

const (
	outSkipped     outcomeKind = iota // the section's own nextAttempt is ahead: no I/O at all
	outFresh                          // the stored set is current: nothing to build
	outBackedOff                      // due, but the section's stored failure status forbids a build until deferUntil
	outPublished                      // a generation was published
	outFailed                         // a failure: recorded on the section (counts toward its backoff), or its record failed or was not attempted on shutdown; not a superseded skip
	outSuperseded                     // a failure the store refused to record because the section was published since the attempt read its status: not a failure, no backoff
	outInvalidated                    // a delete committed mid-build: short local retry, not recorded
	outUnresolved                     // publish commit result unknown: short local retry, not recorded
	outBusy                           // another replica holds the build lock: local retry after lockBusyRetry
	outBudgetSpent                    // the shared pass budget ran out in this section: no record, no backoff
)

// sectionOutcome is what one section's attempt came to.
type sectionOutcome struct {
	kind       outcomeKind
	began      bool      // the counter read succeeded and the builder was entered
	deferUntil time.Time // outBackedOff: the instant the stored failure status allows the next look
	at         time.Time // when the outcome was observed (the failure/delay is counted from here)
}

type sectionResult struct {
	idx int
	sectionOutcome
}

func (s *Scheduler) run(base context.Context, done chan struct{}) {
	// Ordering invariant: this completion defer must stay the FIRST one registered in run, so it
	// runs LAST. The outcome section below holds s.mu through its own defer, and cancel must run
	// before the build is reported finished; registering this later would take s.mu while it is
	// still held and deadlock. Closing done and clearing running happen in one critical section, so
	// a caller released by done always sees running == false.
	defer func() {
		s.mu.Lock()
		s.running = false
		close(done)
		if h := s.d.inCompletion; h != nil {
			h()
		}
		s.mu.Unlock()
		if h := s.d.afterBuildExit; h != nil {
			h()
		}
	}()
	passCtx, cancel := context.WithTimeoutCause(base, s.buildBound, errPassBudget)
	defer cancel()

	// Only run writes the section state and resumeAt, one pass at a time, so this snapshot of the
	// delays holds for the whole pass.
	s.mu.Lock()
	start := s.resumeAt
	next := make([]time.Time, len(s.states))
	for i, st := range s.states {
		next[i] = st.nextAttempt
	}
	s.mu.Unlock()

	n := len(s.sections)
	var results []sectionResult
	firstBegan, firstIncomplete := -1, -1
	for k := 0; k < n; k++ {
		i := (start + k) % n
		if passCtx.Err() != nil {
			// Unstarted sections stay untouched. Only the pass budget makes this section the next start.
			if base.Err() == nil && context.Cause(passCtx) == errPassBudget {
				firstIncomplete = i
			}
			break
		}
		if s.d.clock().Before(next[i]) {
			continue
		}
		o := s.runSection(passCtx, base, s.sections[i], firstBegan >= 0)
		results = append(results, sectionResult{idx: i, sectionOutcome: o})
		if o.began && firstBegan < 0 {
			firstBegan = i
		}
		if o.kind == outBudgetSpent {
			firstIncomplete = i
			break
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range results {
		st := &s.states[r.idx]
		switch r.kind {
		case outFresh:
			*st = sectionState{}
		case outBackedOff:
			st.nextAttempt = r.deferUntil
		case outPublished, outSuperseded:
			*st = sectionState{}
		case outFailed:
			st.failures++
			st.nextAttempt = r.at.Add(backoff(failureBackoffBase, st.failures))
		case outInvalidated:
			st.invalidations++
			st.nextAttempt = r.at.Add(backoff(invalidationBackoffBase, st.invalidations))
		case outUnresolved:
			st.unresolved++
			st.nextAttempt = r.at.Add(backoff(unresolvedBackoffBase, st.unresolved))
		case outBusy:
			st.nextAttempt = laterOf(st.nextAttempt, r.at.Add(lockBusyRetry))
		}
	}
	switch {
	case firstIncomplete >= 0:
		s.resumeAt = firstIncomplete
	case firstBegan >= 0:
		s.resumeAt = (firstBegan + 1) % n
	}
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// backoff is base doubled n-1 times, capped; it never overflows.
func backoff(base time.Duration, n int) time.Duration {
	d := base
	for i := 1; i < n && d < backoffCap; i++ {
		d *= 2
	}
	return min(d, backoffCap)
}

// due reports whether a build is wanted: a key is missing, or the oldest stored document is at
// least one interval old.
func (s *Scheduler) due(st store.AnalyticsPrecomputeState, sec Section, now time.Time) bool {
	return st.Present < int64(len(sec.Keys)) || st.OldestGeneratedAt.IsZero() || !now.Before(st.OldestGeneratedAt.Add(s.interval))
}

// backedOff reports the instant until which the section's own stored failure status forbids a
// build, or the zero time when it does not.
func backedOff(st store.AnalyticsPrecomputeState, now time.Time) time.Time {
	if st.FailureCount <= 0 || st.LastFailureAt.IsZero() {
		return time.Time{}
	}
	if until := st.LastFailureAt.Add(backoff(failureBackoffBase, int(st.FailureCount))); now.Before(until) {
		return until
	}
	return time.Time{}
}

// phaseFailure is where and how one section's attempt failed, captured at the failing point: the
// cause is the pass context's cause and at the clock at that moment. Classification uses only this
// record, never the (possibly joined) error a later rollback returns.
type phaseFailure struct {
	phase      string
	err        error
	cause      error // context.Cause of the pass context when the failure was captured
	at         time.Time
	unobserved bool // no phase observer saw it: a session refusal, or a rollback failure after the builder succeeded
	panicked   bool
	returned   error  // the error the session call returned when it differs from err (e.g. a joined rollback failure); logged on the recorded-failure path only
	revision   *int64 // the publish revision fencing the failure write at capture time; nil when no lock was held (status and open failures)
}

// runSection works one section. passCtx is base bounded by the shared pass budget; earlierBuilt
// reports whether an earlier section of this pass began building.
func (s *Scheduler) runSection(passCtx, base context.Context, sec Section, earlierBuilt bool) (out sectionOutcome) {
	phase := phaseStatus
	began := false
	var pf *phaseFailure
	// fence is the publish revision a failure write must still find. It stays nil until the lock is
	// held, then is the pre-open revision, then the locked recheck's revision; capture and the
	// recover defer read it at the failing point.
	var fence *int64
	capture := func(ph string, err error, unobserved bool) {
		pf = &phaseFailure{phase: ph, err: err, cause: context.Cause(passCtx), at: s.d.clock(), unobserved: unobserved, revision: fence}
	}
	observe := func(ph string, err error) {
		if pf == nil {
			capture(ph, err, false)
		}
	}
	// Classify ordinary session failures before the deferred Close releases the build lock,
	// when the session still holds it. Consume the failure so the outer defer handles only
	// pre-open failures and panics.
	classifySessionFailure := func() sectionOutcome {
		failure := *pf
		pf = nil
		return s.classify(base, sec, failure, earlierBuilt)
	}
	defer func() {
		if r := recover(); r != nil {
			pf = &phaseFailure{phase: phase, err: fmt.Errorf("panic: %v", r), cause: context.Cause(passCtx), at: s.d.clock(), panicked: true, revision: fence}
		}
		if pf != nil {
			out = s.classify(base, sec, *pf, earlierBuilt)
		}
		out.began = began
	}()

	st, err := s.d.status(passCtx, sec.Name, sec.Keys)
	if err != nil {
		capture(phaseStatus, err, false)
		return
	}
	if skip, o := s.skip(st, sec); skip {
		return o
	}
	preOpen := st.PublishRevision

	phase = phaseOpen
	sess, acquired, err := s.d.open(passCtx)
	if err != nil {
		capture(phaseOpen, err, false)
		return
	}
	if !acquired {
		return sectionOutcome{kind: outBusy, at: s.d.clock()}
	}
	fence = &preOpen
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(passCtx), closeTimeout)
		defer cancel()
		if unlocked, cerr := sess.Close(cctx); cerr != nil || !unlocked {
			slog.Warn(analyticsPrecomputeLogName+": close session", "section", sec.Name, "unlocked", unlocked, "error", cerr)
		}
	}()

	phase = phaseRecheck
	st, err = sess.Status(passCtx, sec.Name, sec.Keys)
	if err != nil {
		capture(phaseRecheck, err, false)
		return classifySessionFailure()
	}
	rev := st.PublishRevision
	fence = &rev
	if skip, o := s.skip(st, sec); skip {
		return o
	}

	phase = phaseBuild
	started := s.d.clock()
	generatedAt := started.UTC().Truncate(time.Microsecond)
	var docs []store.AnalyticsPrecomputedDoc
	var counter int64
	err = sess.RunBuildObserved(passCtx, observe, func(bctx context.Context, snap *store.AnalyticsSnapshot, c int64) error {
		began = true
		counter = c
		var berr error
		docs, berr = sec.Build(bctx, snap, generatedAt)
		return berr
	})
	if err != nil {
		// The observer saw the primary error where it happened. A refusal, or a rollback failure
		// after a successful builder, never reaches it: it is a failure of the build phase and is
		// never read as the budget running out. A build error never leads to a publish.
		if pf == nil {
			capture(phaseBuild, err, true)
		} else if err != pf.err {
			pf.returned = err
		}
		return classifySessionFailure()
	}

	phase = phasePublish
	err = sess.PublishObserved(passCtx, observe, sec.Name, counter, generatedAt, docs)
	if err == nil {
		slog.Info(analyticsPrecomputeLogName+": published", "section", sec.Name, "generated_at", generatedAt,
			"variants", len(docs), "duration", s.d.clock().Sub(started))
		return sectionOutcome{kind: outPublished}
	}
	if pf == nil {
		capture(phasePublish, err, true)
	} else if err != pf.err {
		pf.returned = err
	}
	return classifySessionFailure()
}

// classify turns a captured phase failure into an outcome. The order matters: an unresolved or
// invalidated publish is decided first, then the budget, and everything else is a failure that is
// recorded, fenced by pf.revision. When the store reports the section was published since the
// attempt read its status the failure is stale: the outcome is outSuperseded (nothing recorded, no
// backoff) after the build failure itself has been logged.
func (s *Scheduler) classify(base context.Context, sec Section, pf phaseFailure, earlierBuilt bool) sectionOutcome {
	switch {
	case errors.Is(pf.err, store.ErrAnalyticsPrecomputePublishUnresolved):
		slog.Error(analyticsPrecomputeLogName+": publish result unknown", "section", sec.Name, "error", pf.err)
		return sectionOutcome{kind: outUnresolved, at: pf.at}
	case errors.Is(pf.err, store.ErrAnalyticsPrecomputedInvalidated):
		slog.Info(analyticsPrecomputeLogName+": build invalidated by a delete, will retry", "section", sec.Name)
		return sectionOutcome{kind: outInvalidated, at: pf.at}
	case budgetSpent(base, pf, earlierBuilt):
		slog.Info(analyticsPrecomputeLogName+": pass budget spent", "section", sec.Name, "phase", pf.phase, "error", pf.err)
		return sectionOutcome{kind: outBudgetSpent, at: pf.at}
	}
	s.logFailure(base, sec.Name, pf)
	if s.recordFailure(base, sec.Name, pf.at, pf.err, pf.revision) {
		slog.Info(analyticsPrecomputeLogName+": failure not recorded: section published since the attempt read its status",
			"section", sec.Name, "phase", pf.phase, "revision", revisionAttr(pf.revision))
		return sectionOutcome{kind: outSuperseded, at: pf.at}
	}
	return sectionOutcome{kind: outFailed, at: pf.at}
}

// budgetSpent reports whether pf is the shared pass budget running out in a section that was cut
// short, as opposed to a failure of the section itself. All must hold: the phase is one the
// deadline can interrupt before anything is published (publish is never budget-spent, so an
// unresolved or invalidated publish is always decided first), the failure was seen by its phase
// (a session refusal and a panic are failures), an earlier section of the pass began building (the
// first section that begins building owns the whole budget and its expiry is a real failure), the
// process is not shutting down, the pass context's cause was the budget when the failure was
// captured, and the error itself is deadline-caused. An independent timeout that coincides with the
// pass deadline can look like this; the next pass starts with that section, and a repeat is then a
// recorded failure.
func budgetSpent(base context.Context, pf phaseFailure, earlierBuilt bool) bool {
	switch pf.phase {
	case phaseStatus, phaseOpen, phaseRecheck, store.AnalyticsBuildPhaseBegin, store.AnalyticsBuildPhaseCounter, phaseBuild:
	default:
		return false
	}
	if pf.unobserved || pf.panicked || !earlierBuilt || base.Err() != nil || pf.cause != errPassBudget {
		return false
	}
	return errors.Is(pf.err, context.DeadlineExceeded) || errors.Is(store.ClassifyAnalyticsErr(pf.err), store.ErrAnalyticsTimeout)
}

// skip reports whether the status says no build is wanted now, with the outcome that records why:
// a current stored set, or the section's own failure status forbidding a build until a given time.
func (s *Scheduler) skip(st store.AnalyticsPrecomputeState, sec Section) (bool, sectionOutcome) {
	now := s.d.clock()
	if !s.due(st, sec, now) {
		return true, sectionOutcome{kind: outFresh}
	}
	if until := backedOff(st, now); !until.IsZero() {
		return true, sectionOutcome{kind: outBackedOff, deferUntil: until}
	}
	return false, sectionOutcome{}
}

// logFailure logs a failed section. A process shutdown (base cancelled) is expected, not an error.
func (s *Scheduler) logFailure(base context.Context, section string, pf phaseFailure) {
	attrs := []any{"section", section, "phase", pf.phase, "panic", pf.panicked, "error", pf.err}
	if pf.returned != nil {
		attrs = append(attrs, "returned_error", pf.returned)
	}
	if base.Err() != nil {
		slog.Info(analyticsPrecomputeLogName+": build cancelled by shutdown", attrs...)
		return
	}
	slog.Error(analyticsPrecomputeLogName+": build failed", attrs...)
}

// recordFailure writes the failure on a fresh pooled connection under its own deadline, fenced by
// revision (nil: unfenced). It reports skipped only when the store answered without error and wrote
// nothing, which means the section was published since the attempt read the revision. A process
// shutdown (base cancelled) is not a build failure and records nothing, and a write error is logged:
// neither is a skip.
func (s *Scheduler) recordFailure(base context.Context, section string, at time.Time, cause error, revision *int64) (skipped bool) {
	if base.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(base), recordFailureTimeout)
	defer cancel()
	recorded, err := s.d.recordFailure(ctx, section, at, revision)
	if err != nil {
		slog.Error(analyticsPrecomputeLogName+": record failure", "error", err, "build_error", cause)
		return false
	}
	return !recorded
}

// revisionAttr renders a fence revision for a log line: the number, or "none" when unfenced.
func revisionAttr(r *int64) any {
	if r == nil {
		return "none"
	}
	return *r
}
