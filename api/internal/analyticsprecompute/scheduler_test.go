package analyticsprecompute

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/store"
)

var t0 = time.Date(2060, 5, 1, 12, 0, 0, 0, time.UTC)

const interval = 4 * time.Hour

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) set(t time.Time)     { c.mu.Lock(); c.t = t; c.mu.Unlock() }
func (c *fakeClock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// observeFn is the phase observer RunBuildObserved and PublishObserved call at the failing point.
type observeFn = func(phase string, err error)

type runBuildFn = func(ctx context.Context, observe observeFn, fn func(ctx context.Context, s *store.AnalyticsSnapshot, counter int64) error) error

// fakeSession records calls; each method's error and the optional hooks are set per test. A failure
// is "observed" (reported through the observer the scheduler passes, as the store does at the
// failing point) unless a field says it is a refusal.
type fakeSession struct {
	env           *env
	statusErr     error
	recheck       *store.AnalyticsPrecomputeState // what the session's own status read sees, when set
	recheckRev    *int64                          // overrides PublishRevision in the session's status read, when set
	buildErr      error                           // RunBuildObserved refuses with this: no observer call, the builder never runs
	beginErr      error                           // observed in phase begin
	counterErr    error                           // observed in phase counter; the builder never runs
	rollbackErr   error                           // returned joined after the builder ran, never observed
	publish       error                           // observed in phase publish
	publishBy     map[string]error                // per-section publish error, wins over publish
	publishRefuse error                           // PublishObserved refuses with this: no observer call
	runBuildFor   map[string]runBuildFn           // per-section replacement of the whole RunBuildObserved
	publishFor    map[string]func(ctx context.Context, observe observeFn) error
	panicIn       bool
	closes        int
	publishes     int
	published     []store.AnalyticsPrecomputedDoc
	counter       int64
	closeErr      error // ctx.Err() the Close call saw on entry
}

func (s *fakeSession) RunBuildObserved(ctx context.Context, observe observeFn, fn func(ctx context.Context, s *store.AnalyticsSnapshot, counter int64) error) error {
	if h := s.runBuildFor[s.env.cur]; h != nil {
		return h(ctx, observe, fn)
	}
	switch {
	case s.buildErr != nil:
		return s.buildErr
	case s.beginErr != nil:
		observe(store.AnalyticsBuildPhaseBegin, s.beginErr)
		return s.beginErr
	case s.counterErr != nil:
		observe(store.AnalyticsBuildPhaseCounter, s.counterErr)
		return s.counterErr
	}
	err := fn(ctx, nil, 7)
	if err != nil {
		observe(store.AnalyticsBuildPhaseBuild, err)
	}
	if s.rollbackErr != nil {
		return errors.Join(err, s.rollbackErr)
	}
	return err
}

func (s *fakeSession) PublishObserved(ctx context.Context, observe observeFn, section string, counter int64, generatedAt time.Time, docs []store.AnalyticsPrecomputedDoc) error {
	s.publishes++
	s.counter = counter
	s.env.addLog("publish:" + section)
	// Deep copy: keys and document bytes, so a later mutation by the builder cannot change what
	// the test inspects.
	s.published = make([]store.AnalyticsPrecomputedDoc, len(docs))
	for i, d := range docs {
		s.published[i] = store.AnalyticsPrecomputedDoc{Key: d.Key, Document: append([]byte(nil), d.Document...)}
	}
	if h := s.publishFor[section]; h != nil {
		return h(ctx, observe)
	}
	if s.publishRefuse != nil {
		return s.publishRefuse
	}
	err := s.publish
	if e, ok := s.publishBy[section]; ok {
		err = e
	}
	if err != nil {
		observe(store.AnalyticsPublishPhase, err)
		return err
	}
	s.env.applyPublish(section, generatedAt, len(docs))
	return nil
}

func (s *fakeSession) Status(context.Context, string, []string) (store.AnalyticsPrecomputeState, error) {
	if s.statusErr != nil {
		return store.AnalyticsPrecomputeState{}, s.statusErr
	}
	if s.recheck != nil {
		return *s.recheck, nil
	}
	st := s.env.dbState(s.env.cur)
	if s.recheckRev != nil {
		st.PublishRevision = *s.recheckRev
	}
	return st, nil
}

func (s *fakeSession) Close(ctx context.Context) (bool, error) {
	s.closes++
	s.closeErr = ctx.Err()
	s.env.addLog("close:" + s.env.cur)
	return true, nil
}

type env struct {
	clock fakeClock
	// state is the stored status of every section when states is nil (single-section tests). A
	// multi-section test sets states, which models the database per section: recordFailure(section)
	// and a publish update that section's row, and the status read returns it.
	state    store.AnalyticsPrecomputeState
	states   map[string]*store.AnalyticsPrecomputeState
	statusEr error
	openErr  error
	busy     bool
	openFn   func(ctx context.Context, section string) (acquired bool, err error) // per-section lock result, when set
	statusFn func(ctx context.Context, section string) error                      // runs inside the pool status read, when set
	sess     *fakeSession
	opens    int
	builds   int
	buildsBy map[string]int
	buildBy  map[string]func(ctx context.Context) error
	cur      string   // the section the pass is working (set by the status read that starts it)
	log      []string // "status:X", "open:X", "build:X", "publish:X", "record:X", "close:X" in call order
	recorded []time.Time
	recordBy []string
	recErr   error
	recRev   []*int64     // the expectedRevision of every recordFailure call
	recSkip  bool         // recordFailure reports (false, nil) and changes nothing, as the store does when the section was published since
	statuses atomic.Int64 // calls of the pool status read
	recCtx   error        // ctx.Err() recordFailure saw on entry
	recDl    time.Time    // the deadline recordFailure's ctx carried
	build    func(ctx context.Context) error
}

func (e *env) addLog(ev string) { e.log = append(e.log, ev) }

// count reports how many times ev is in the log.
func (e *env) count(ev string) int {
	n := 0
	for _, l := range e.log {
		if l == ev {
			n++
		}
	}
	return n
}

func (e *env) dbState(section string) store.AnalyticsPrecomputeState {
	if e.states == nil {
		return e.state
	}
	return *e.states[section]
}

func (e *env) applyPublish(section string, generatedAt time.Time, docs int) {
	if e.states == nil {
		return
	}
	rev := e.states[section].PublishRevision + 1
	*e.states[section] = store.AnalyticsPrecomputeState{Present: int64(docs), OldestGeneratedAt: generatedAt, PublishRevision: rev}
}

var keys = []string{"a", "b"}

// newEnv is a one-section scheduler ("spend") whose stored status is e.state.
func newEnv(t *testing.T) (*env, *Scheduler) {
	t.Helper()
	return newEnvSections(t, false, "spend")
}

// newMulti is a scheduler over the named sections with a per-section database model: every section
// starts with nothing stored and no failure.
func newMulti(t *testing.T, names ...string) (*env, *Scheduler) {
	t.Helper()
	return newEnvSections(t, true, names...)
}

func newEnvSections(t *testing.T, perSection bool, names ...string) (*env, *Scheduler) {
	t.Helper()
	e := &env{buildsBy: map[string]int{}, buildBy: map[string]func(context.Context) error{}}
	e.clock.set(t0)
	e.sess = &fakeSession{env: e}
	if perSection {
		e.states = map[string]*store.AnalyticsPrecomputeState{}
		for _, n := range names {
			e.states[n] = &store.AnalyticsPrecomputeState{}
		}
	}
	var secs []Section
	for _, name := range names {
		secs = append(secs, Section{Name: name, Keys: keys, Build: func(ctx context.Context, _ *store.AnalyticsSnapshot, _ time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
			e.builds++
			e.buildsBy[name]++
			e.addLog("build:" + name)
			if e.sess.panicIn {
				panic("boom")
			}
			if e.build != nil {
				if err := e.build(ctx); err != nil {
					return nil, err
				}
			}
			if h := e.buildBy[name]; h != nil {
				if err := h(ctx); err != nil {
					return nil, err
				}
			}
			return []store.AnalyticsPrecomputedDoc{{Key: "a", Document: []byte(`{"a":1}`)}, {Key: "b", Document: []byte(`{"b":1}`)}}, nil
		}})
	}
	s := newScheduler(interval, secs, deps{
		open: func(ctx context.Context) (session, bool, error) {
			e.opens++
			e.addLog("open:" + e.cur)
			if e.openErr != nil {
				return nil, false, e.openErr
			}
			if e.openFn != nil {
				ok, err := e.openFn(ctx, e.cur)
				if err != nil || !ok {
					return nil, false, err
				}
				return e.sess, true, nil
			}
			if e.busy {
				return nil, false, nil
			}
			return e.sess, true, nil
		},
		status: func(ctx context.Context, section string, _ []string) (store.AnalyticsPrecomputeState, error) {
			e.statuses.Add(1)
			e.cur = section
			e.addLog("status:" + section)
			if e.statusFn != nil {
				if err := e.statusFn(ctx, section); err != nil {
					return store.AnalyticsPrecomputeState{}, err
				}
			}
			return e.dbState(section), e.statusEr
		},
		recordFailure: func(ctx context.Context, section string, at time.Time, expectedRevision *int64) (bool, error) {
			e.recCtx = ctx.Err()
			e.recDl, _ = ctx.Deadline()
			e.recorded = append(e.recorded, at)
			e.recordBy = append(e.recordBy, section)
			e.addLog("record:" + section)
			e.recRev = append(e.recRev, expectedRevision)
			if e.recSkip {
				return false, nil
			}
			if e.states != nil {
				st := e.states[section]
				st.FailureCount++
				st.LastFailureAt = at
			}
			return e.recErr == nil, e.recErr
		},
		clock: e.clock.now,
	})
	return e, s
}

// cycle runs one Pass, waits for its goroutine and reports whether a build goroutine was started
// (Pass itself always returns 0, so a start is seen as a status read).
func cycle(t *testing.T, s *Scheduler, e *env) bool {
	t.Helper()
	before := e.statuses.Load()
	n, err := s.Pass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("Pass = %d, want 0", n)
	}
	s.Wait()
	return e.statuses.Load() > before
}

func fresh(at time.Time) store.AnalyticsPrecomputeState {
	return store.AnalyticsPrecomputeState{Present: 2, OldestGeneratedAt: at}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestPassIsNonBlockingAndSingleFlight(t *testing.T) {
	e, s := newEnv(t)
	release, started := make(chan struct{}), make(chan struct{})
	e.build = func(ctx context.Context) error { close(started); <-release; return nil }

	if n, _ := s.Pass(context.Background()); n != 0 {
		t.Fatalf("first Pass = %d, want 0 (starting a check is not a row)", n)
	}
	<-started
	opens, statuses := e.opens, e.statuses.Load()
	if n, _ := s.Pass(context.Background()); n != 0 {
		t.Fatalf("Pass while running = %d, want 0", n)
	}
	if e.opens != opens || e.statuses.Load() != statuses {
		t.Fatal("a second Pass started a second build")
	}
	close(release)
	s.Wait()
	if e.sess.publishes != 1 || e.sess.closes != 1 {
		t.Fatalf("publishes %d closes %d, want 1 and 1", e.sess.publishes, e.sess.closes)
	}
}

func TestPassAfterStopLaunchesNothing(t *testing.T) {
	e, s := newEnv(t)
	s.Stop()
	s.Stop() // idempotent
	if cycle(t, s, e) {
		t.Fatal("Pass launched a build after Stop")
	}
	if s.Checks() != 0 || e.opens != 0 || e.builds != 0 {
		t.Fatalf("checks %d opens %d builds %d, want none", s.Checks(), e.opens, e.builds)
	}
}

const bound = 5 * time.Second

// gate is a channel closed at most once, so a cleanup can release it whatever the test did.
type gate struct {
	once sync.Once
	ch   chan struct{}
}

func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }

// harness owns the gates and helper goroutines of one concurrency test. Its cleanup is registered
// first, so it runs last: it releases every gate, stops the scheduler and joins the helpers, each
// under a bound.
type harness struct {
	t     *testing.T
	s     *Scheduler
	gates []*gate
	wg    sync.WaitGroup
}

func newHarness(t *testing.T, s *Scheduler) *harness {
	t.Helper()
	h := &harness{t: t, s: s}
	t.Cleanup(h.cleanup)
	return h
}

func (h *harness) gate() *gate {
	g := &gate{ch: make(chan struct{})}
	h.gates = append(h.gates, g)
	return g
}

// spawn runs f as a helper goroutine the cleanup joins.
func (h *harness) spawn(f func()) {
	h.wg.Add(1)
	go func() { defer h.wg.Done(); f() }()
}

// await reports whether ch closed within the bound.
func (h *harness) await(ch <-chan struct{}, what string) bool {
	h.t.Helper()
	select {
	case <-ch:
		return true
	case <-time.After(bound):
		h.t.Errorf("timed out waiting for %s", what)
		return false
	}
}

// spawnTracked runs f as a helper goroutine (joined by the cleanup) and returns its goroutine id,
// read from its own stack header, so awaitParkedAt can find exactly that goroutine.
func spawnTracked(h *harness, f func()) string {
	h.t.Helper()
	idc := make(chan string, 1)
	h.spawn(func() {
		buf := make([]byte, 64)
		buf = buf[:runtime.Stack(buf, false)]
		line, _, _ := strings.Cut(string(buf), "\n")
		fields := strings.Fields(line) // "goroutine N [running]:"
		id := ""
		if len(fields) >= 2 && fields[0] == "goroutine" {
			id = fields[1]
		}
		idc <- id
		f()
	})
	select {
	case id := <-idc:
		if id == "" {
			h.t.Errorf("could not read the helper goroutine id")
		}
		return id
	case <-time.After(bound):
		h.t.Errorf("timed out waiting for the helper goroutine to report its id")
		return ""
	}
}

func symbolOf(fn any) string { return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name() }

// awaitParkedAt reports whether goroutine id parks in state (a runtime wait reason such as
// "sync.Mutex.Lock" or "chan receive") with method ("Stop" or "Pass") as the first frame outside
// the runtime and sync packages, within the bound.
func awaitParkedAt(h *harness, id, method, state string) bool {
	h.t.Helper()
	if id == "" {
		return false // spawnTracked already reported why
	}
	var want string
	switch method {
	case "Stop":
		want = symbolOf((*Scheduler).Stop)
	case "Pass":
		want = symbolOf((*Scheduler).Pass)
	default:
		h.t.Errorf("awaitParkedAt: unknown method %q", method)
		return false
	}
	prefix := "goroutine " + id + " [" + state
	last := "goroutine not found"
	deadline := time.Now().Add(bound)
	for {
		buf := make([]byte, 1<<16)
		for {
			n := runtime.Stack(buf, true)
			if n < len(buf) {
				buf = buf[:n]
				break
			}
			buf = make([]byte, 2*len(buf))
		}
		for _, block := range strings.Split(string(buf), "\n\n") {
			block = strings.TrimLeft(block, "\n")
			header, rest, _ := strings.Cut(block, "\n")
			if !strings.HasPrefix(header, prefix) {
				continue
			}
			last = "parked in " + header + " but with no frame of " + want
			for _, ln := range strings.Split(rest, "\n") {
				if ln == "" || ln[0] == '\t' || strings.HasPrefix(ln, "created by ") {
					continue
				}
				i := strings.LastIndex(ln, "(")
				if i < 0 {
					continue
				}
				name := ln[:i]
				if strings.HasPrefix(name, "runtime.") || strings.HasPrefix(name, "sync.") || strings.HasPrefix(name, "internal/sync.") {
					continue
				}
				if name == want {
					return true
				}
				last = "parked in " + header + " first at " + name
				break
			}
		}
		if time.Now().After(deadline) {
			h.t.Errorf("goroutine %s never parked in %s at %s (%s)", id, state, method, last)
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (h *harness) cleanup() {
	for _, g := range h.gates {
		g.open()
	}
	stopped := make(chan struct{})
	go func() { h.s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(bound):
		h.t.Errorf("Stop did not return during cleanup")
	}
	joined := make(chan struct{})
	go func() { h.wg.Wait(); close(joined) }()
	select {
	case <-joined:
	case <-time.After(bound):
		h.t.Errorf("helper goroutines did not exit during cleanup")
	}
}

// numberedBuilds makes e's builder number its calls from 1: call n closes started[n] and then
// waits for release[n] when that gate exists. Calls past len(started) neither signal nor block.
type numberedBuilds struct {
	n       atomic.Int32
	started []chan struct{}
	release []*gate
}

func newNumberedBuilds(h *harness, e *env, count int) *numberedBuilds {
	b := &numberedBuilds{}
	for i := 0; i < count; i++ {
		b.started = append(b.started, make(chan struct{}))
		b.release = append(b.release, h.gate())
	}
	e.build = func(context.Context) error {
		n := int(b.n.Add(1))
		if n > count {
			return nil
		}
		close(b.started[n-1])
		<-b.release[n-1].ch
		return nil
	}
	return b
}

func TestStopWaitsForARunningBuild(t *testing.T) {
	e, s := newEnv(t)
	h := newHarness(t, s)
	b := newNumberedBuilds(h, e, 1)
	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.await(b.started[0], "the build to start") {
		return
	}
	stopDone := make(chan struct{})
	stopID := spawnTracked(h, func() { s.Stop(); close(stopDone) })
	// Stop sets the flag before it joins the build; the flag alone does not show it is waiting, the
	// awaitParkedAt check below does.
	deadline := time.Now().Add(bound)
	for {
		// TryLock, so a regression that holds the mutex cannot hang the poll past its deadline.
		if s.mu.TryLock() {
			set := s.stopped
			s.mu.Unlock()
			if set {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("Stop never set the stopped flag")
		}
		runtime.Gosched()
	}
	// With the build still unreleased, Stop must be parked on the build's done channel.
	if !awaitParkedAt(h, stopID, "Stop", "chan receive") {
		return
	}
	if closed(stopDone) {
		t.Fatal("Stop returned while a build was running")
	}
	b.release[0].open()
	if !h.await(stopDone, "Stop to return after the build finished") {
		return
	}
	if e.sess.publishes != 1 || e.sess.closes != 1 {
		t.Fatalf("publishes %d closes %d, want 1 and 1", e.sess.publishes, e.sess.closes)
	}
	e.clock.add(interval)
	if cycle(t, s, e) {
		t.Fatal("Pass launched a build after Stop")
	}
}

// The build reports itself finished (done closed, running cleared) inside the same critical
// section, before any caller released by it can run.
func TestCompletionClosesDoneInsideCriticalSection(t *testing.T) {
	e, s := newEnv(t)
	h := newHarness(t, s)
	b := newNumberedBuilds(h, e, 2)
	b.release[1].open()
	entered, hold := make(chan struct{}), h.gate()
	var calls atomic.Int32
	var doneA <-chan struct{}
	s.d.inCompletion = func() {
		if calls.Add(1) != 1 {
			return
		}
		if !closed(doneA) {
			t.Error("done was not closed inside the completion section")
		}
		if s.mu.TryLock() {
			s.mu.Unlock()
			t.Error("s.mu was not held inside the completion section")
		}
		close(entered)
		<-hold.ch
	}
	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	doneA = s.done
	s.mu.Unlock()
	if !h.await(b.started[0], "build A to start") {
		return
	}
	b.release[0].open()
	if !h.await(entered, "build A to reach its completion section") {
		return
	}
	passDone := make(chan struct{})
	passID := spawnTracked(h, func() { _, _ = s.Pass(context.Background()); close(passDone) })
	// The hook holds s.mu, so the spawned Pass must be parked on it and cannot have started build B.
	if !awaitParkedAt(h, passID, "Pass", "sync.Mutex.Lock") {
		return
	}
	if closed(b.started[1]) {
		t.Error("build B started while the completion section still held s.mu")
	}
	hold.open()
	h.await(passDone, "Pass to return after the completion section")
	h.await(b.started[1], "build B to start")
}

// Stop called while build A is paused inside its completion section must not return until the
// section ends: Stop takes s.mu, which the section holds.
func TestStopWaitsForTheCompletionSection(t *testing.T) {
	e, s := newEnv(t)
	h := newHarness(t, s)
	b := newNumberedBuilds(h, e, 1)
	entered, hold := make(chan struct{}), h.gate()
	var calls atomic.Int32
	var doneA <-chan struct{}
	s.d.inCompletion = func() {
		if calls.Add(1) != 1 {
			return
		}
		if !closed(doneA) {
			t.Error("done was not closed inside the completion section")
		}
		if s.mu.TryLock() {
			s.mu.Unlock()
			t.Error("s.mu was not held inside the completion section")
		}
		close(entered)
		<-hold.ch
	}
	stopCalled := make(chan struct{})
	var once sync.Once
	s.d.stopCalled = func() { once.Do(func() { close(stopCalled) }) }
	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	doneA = s.done
	s.mu.Unlock()
	if !h.await(b.started[0], "build A to start") {
		return
	}
	b.release[0].open()
	if !h.await(entered, "build A to reach its completion section") {
		return
	}
	stopDone := make(chan struct{})
	stopID := spawnTracked(h, func() { s.Stop(); close(stopDone) })
	if !h.await(stopCalled, "Stop to be called") {
		return
	}
	if !awaitParkedAt(h, stopID, "Stop", "sync.Mutex.Lock") {
		return
	}
	if closed(stopDone) {
		t.Fatal("Stop returned while build A was still inside its completion section")
	}
	hold.open()
	h.await(stopDone, "Stop to return after the completion section")
}

// Wait returns when the build active at its call is finished, even though a new build starts
// the moment the first one exits.
func TestWaitIgnoresABuildStartedAfterItSelectedTheActiveOne(t *testing.T) {
	e, s := newEnv(t)
	h := newHarness(t, s)
	b := newNumberedBuilds(h, e, 2)
	selected, waitDone := make(chan struct{}), make(chan struct{})
	waitGate := h.gate()
	s.d.waitSelected = func() { close(selected); <-waitGate.ch }
	var exits atomic.Int32
	s.d.afterBuildExit = func() {
		if exits.Add(1) != 1 {
			return
		}
		_, _ = s.Pass(context.Background()) // starts build B
	}
	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.await(b.started[0], "build A to start") {
		return
	}
	h.spawn(func() { s.Wait(); close(waitDone) })
	if !h.await(selected, "Wait to select build A") {
		return
	}
	b.release[0].open()
	// Build B starts and stays blocked (release[1] unopened) while Wait is still held after its
	// selection; only then is Wait let go.
	if !h.await(b.started[1], "build B to start") {
		return
	}
	waitGate.open()
	if !h.await(waitDone, "Wait to return while build B is still running") {
		return
	}
	// Wait returned while build B (the second check) is still running and its done is still open.
	s.mu.Lock()
	running, checks, doneB := s.running, s.checks, s.done
	s.mu.Unlock()
	if checks != 2 || !running || closed(doneB) {
		t.Fatalf("build B must still be running when Wait returns: checks %d running %v done closed %v", checks, running, closed(doneB))
	}
}

func TestShutdownCancelsRunningBuild(t *testing.T) {
	e, s := newEnv(t)
	base, cancel := context.WithCancel(context.Background())
	s.Start(base)
	started := make(chan struct{})
	e.build = func(ctx context.Context) error { close(started); <-ctx.Done(); return ctx.Err() }
	logs := captureLogs(t)
	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-started
	cancel()
	s.Wait()
	if !strings.Contains(logs.String(), "build cancelled by shutdown") || strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("shutdown must log at info, not error: %s", logs)
	}
	if strings.Contains(logs.String(), "failure not recorded") {
		t.Fatalf("a shutdown must not be reported as a superseded failure skip: %s", logs)
	}
	if len(e.recorded) != 0 {
		t.Fatalf("a shutdown was recorded as a build failure: %v", e.recorded)
	}
	if e.sess.publishes != 0 || e.sess.closes != 1 {
		t.Fatalf("publishes %d closes %d", e.sess.publishes, e.sess.closes)
	}
	// Move past every backoff the cancelled build left behind, so only the cancelled process
	// context can be what stops this Pass.
	e.clock.add(2 * time.Hour)
	if cycle(t, s, e) {
		t.Fatal("Pass started a build after shutdown")
	}
}

// untilBudget blocks the caller until the pass context ends and returns its error, as a statement
// that hangs until the deadline does.
func untilBudget(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// passBudget is the shared budget the budget tests inject. The blocking tests wait it out in real
// time; the quick builders finish far inside it.
const passBudget = 300 * time.Millisecond

func unresolvedErr() error {
	return fmt.Errorf("%w: lost ack", store.ErrAnalyticsPrecomputePublishUnresolved)
}

// Every section waits for its own delay, and a pass launches at the earliest of them. The fake
// models the database per section, so a failure of one section is not another's status.
func TestEachSectionWaitsForItsOwnDelay(t *testing.T) {
	fail := func(name string) func(e *env) {
		return func(e *env) { e.buildBy[name] = func(context.Context) error { return errors.New("boom") } }
	}
	invalid := func(name string) func(e *env) {
		return func(e *env) { e.sess.publishBy[name] = store.ErrAnalyticsPrecomputedInvalidated }
	}
	unresolved := func(name string) func(e *env) {
		return func(e *env) { e.sess.publishBy[name] = unresolvedErr() }
	}
	for name, c := range map[string]struct {
		set1, set2     func(e *env)
		delay1, delay2 time.Duration // what s1 and s2 asked for, from the one observation at t0
		wantRecorded   []string
	}{
		"invalidated then failed": {set1: invalid("s1"), set2: fail("s2"), delay1: time.Minute, delay2: 5 * time.Minute, wantRecorded: []string{"s2"}},
		"unresolved then failed":  {set1: unresolved("s1"), set2: fail("s2"), delay1: time.Minute, delay2: 5 * time.Minute, wantRecorded: []string{"s2"}},
		"failed then invalidated": {set1: fail("s1"), set2: invalid("s2"), delay1: 5 * time.Minute, delay2: time.Minute, wantRecorded: []string{"s1"}},
		"failed then unresolved":  {set1: fail("s1"), set2: unresolved("s2"), delay1: 5 * time.Minute, delay2: time.Minute, wantRecorded: []string{"s1"}},
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newMulti(t, "s1", "s2")
			newHarness(t, s)
			e.sess.publishBy = map[string]error{}
			c.set1(e)
			c.set2(e)
			if !cycle(t, s, e) {
				t.Fatal("no build started")
			}
			if !slices.Equal(e.recordBy, c.wantRecorded) {
				t.Fatalf("recorded sections %v, want %v", e.recordBy, c.wantRecorded)
			}
			// The section that asked for the shorter delay is looked at first; the other is skipped
			// without any I/O until its own deadline.
			short, long, shortDelay, longDelay := "s1", "s2", c.delay1, c.delay2
			if c.delay2 < c.delay1 {
				short, long, shortDelay, longDelay = "s2", "s1", c.delay2, c.delay1
			}
			e.log = nil
			e.clock.set(t0.Add(shortDelay - time.Nanosecond))
			if cycle(t, s, e) {
				t.Fatalf("a pass launched before the earliest delay: %v", e.log)
			}
			e.clock.set(t0.Add(shortDelay))
			if !cycle(t, s, e) {
				t.Fatal("no pass at the earliest delay")
			}
			if e.count("status:"+short) != 1 || e.count("status:"+long) != 0 {
				t.Fatalf("at %v: want only %s looked at, got %v", shortDelay, short, e.log)
			}
			e.log = nil
			e.clock.set(t0.Add(longDelay))
			if !cycle(t, s, e) || e.count("status:"+long) != 1 {
				t.Fatalf("at %v: %s not looked at: %v", longDelay, long, e.log)
			}
		})
	}
}

// (i-1) The skip path: a section whose own delay is still ahead gets no status read and no lock
// attempt strictly before the deadline, and is looked at exactly AT the deadline.
func TestASectionWithAFutureDelayIsSkippedUntilExactlyItsDeadline(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	newHarness(t, s)
	e.buildBy["A"] = func(context.Context) error { return errors.New("boom") }
	if !cycle(t, s, e) {
		t.Fatal("no build started")
	}
	if !slices.Equal(e.recordBy, []string{"A"}) || e.states["B"].Present != 2 {
		t.Fatalf("recorded %v, B stored %d, want A recorded and B published", e.recordBy, e.states["B"].Present)
	}
	e.buildBy["A"] = nil
	e.log = nil
	e.clock.set(t0.Add(failureBackoffBase - time.Nanosecond))
	if !cycle(t, s, e) { // B has no delay, so the pass launches; A must be left alone
		t.Fatal("no pass launched for B")
	}
	if e.count("status:B") != 1 || e.count("status:A") != 0 || e.count("open:A") != 0 {
		t.Fatalf("A touched before its deadline: %v", e.log)
	}
	e.log = nil
	e.clock.set(t0.Add(failureBackoffBase))
	cycle(t, s, e)
	if e.count("status:A") != 1 || e.count("publish:A") != 1 {
		t.Fatalf("A not worked exactly at its deadline: %v", e.log)
	}
}

// (i-3) Preservation coverage (the base loop behaves the same): a busy section does not stop a
// later eligible section from publishing in the same pass, and nothing is recorded.
func TestABusySectionDoesNotStopALaterSectionInTheSamePass(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	newHarness(t, s)
	e.openFn = func(_ context.Context, section string) (bool, error) { return section != "A", nil }
	if !cycle(t, s, e) {
		t.Fatal("no build started")
	}
	openA, publishB := slices.Index(e.log, "open:A"), slices.Index(e.log, "publish:B")
	if e.count("open:A") != 1 || openA >= publishB || e.count("publish:B") != 1 ||
		e.count("publish:A") != 0 || len(e.recorded) != 0 {
		t.Fatalf("recorded %v log %v, want one busy A open before B publishes, with no failures recorded", e.recorded, e.log)
	}
}

// A builder error followed by a joined rollback error records one failure and logs the observed
// error plus the returned (joined) error as returned_error on the ERROR line.
func TestBuildErrorWithJoinedRollbackErrorLogsReturnedError(t *testing.T) {
	e, s := newEnv(t)
	logs := captureLogs(t)
	e.build = func(context.Context) error { return errors.New("builder boom") }
	e.sess.rollbackErr = errors.New("rollback boom")
	if !cycle(t, s, e) {
		t.Fatal("no build started")
	}
	if len(e.recorded) != 1 {
		t.Fatalf("recorded %v, want one failure", e.recorded)
	}
	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "build failed") {
			line = l
		}
	}
	if !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "returned_error=") || !strings.Contains(line, "rollback boom") {
		t.Fatalf("failure line lacks returned_error with the rollback error: %q in %s", line, logs)
	}
}

func TestBackoffCountsFromObservedFailureTime(t *testing.T) {
	e, s := newEnv(t)
	logs := captureLogs(t)
	e.build = func(context.Context) error { e.clock.add(11 * time.Minute); return errors.New("slow failure") }
	if !cycle(t, s, e) {
		t.Fatal("no build started")
	}
	failAt := t0.Add(11 * time.Minute)
	if len(e.recorded) != 1 || !e.recorded[0].Equal(failAt) {
		t.Fatalf("recorded %v, want the observed failure time %v", e.recorded, failAt)
	}
	if e.sess.publishes != 0 {
		t.Fatal("a failed build published")
	}
	if !strings.Contains(logs.String(), "analytics precompute: build failed") || !strings.Contains(logs.String(), "phase=build") {
		t.Fatalf("failure log missing: %s", logs)
	}
	e.clock.set(failAt.Add(5*time.Minute - time.Nanosecond))
	if cycle(t, s, e) {
		t.Fatal("Pass before failure+5m started a build")
	}
	e.clock.set(failAt.Add(5 * time.Minute))
	e.build = nil
	if !cycle(t, s, e) {
		t.Fatal("Pass at failure+5m did not start")
	}
}

func TestBackoffDoublesAndCaps(t *testing.T) {
	e, s := newEnv(t)
	e.build = func(context.Context) error { return errors.New("fail") }
	want := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour}
	for i, d := range want {
		if !cycle(t, s, e) {
			t.Fatalf("attempt %d did not start", i)
		}
		at := e.clock.now()
		e.clock.set(at.Add(d - time.Nanosecond))
		if cycle(t, s, e) {
			t.Fatalf("attempt %d: started %v early", i, d)
		}
		e.clock.set(at.Add(d))
	}
	if got := backoff(failureBackoffBase, 1<<30); got != time.Hour {
		t.Fatalf("backoff(huge) = %v", got)
	}
}

func TestPreCaptureErrorsAreRecordedAndBackedOff(t *testing.T) {
	for name, set := range map[string]func(e *env){
		"open":   func(e *env) { e.openErr = errors.New("no conn") },
		"status": func(e *env) { e.statusEr = errors.New("read status") },
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newEnv(t)
			set(e)
			cycle(t, s, e)
			if len(e.recorded) != 1 || !e.recorded[0].Equal(t0) {
				t.Fatalf("recorded %v, want one at %v", e.recorded, t0)
			}
			if e.builds != 0 {
				t.Fatal("built after a pre-capture error")
			}
			e.clock.add(5*time.Minute - time.Nanosecond)
			if cycle(t, s, e) {
				t.Fatal("not backed off")
			}
			e.clock.add(time.Nanosecond)
			if !cycle(t, s, e) {
				t.Fatal("not retried after the backoff")
			}
			s.Wait()
		})
	}
}

func TestUnresolvedPublishIsNotRecordedAndNextTickDecidesFromStatus(t *testing.T) {
	e, s := newEnv(t)
	logs := captureLogs(t)
	e.sess.publish = fmt.Errorf("%w: lost ack", store.ErrAnalyticsPrecomputePublishUnresolved)
	cycle(t, s, e)
	if len(e.recorded) != 0 {
		t.Fatalf("an unresolved publish was recorded: %v", e.recorded)
	}
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("no error log: %s", logs)
	}
	if e.sess.closes != 1 {
		t.Fatalf("closes = %d", e.sess.closes)
	}
	e.clock.add(unresolvedBackoffBase - time.Nanosecond)
	if cycle(t, s, e) {
		t.Fatal("no local delay after an unresolved publish")
	}
	e.clock.add(time.Nanosecond)
	// The commit had landed: status is fresh, so no build.
	e.state = fresh(e.clock.now())
	builds, opens := e.builds, e.opens
	cycle(t, s, e)
	if e.builds != builds || e.opens != opens {
		t.Fatal("rebuilt although the stored set is fresh")
	}
	// Had it not landed (missing keys), the next tick builds.
	e.state = store.AnalyticsPrecomputeState{}
	e.sess.publish = nil
	cycle(t, s, e)
	if e.builds != builds+1 || e.sess.publishes != 2 {
		t.Fatalf("builds %d publishes %d, want a new build and publish", e.builds, e.sess.publishes)
	}
}

func TestInvalidationRetriesSoonWithoutRecording(t *testing.T) {
	e, s := newEnv(t)
	e.sess.publish = store.ErrAnalyticsPrecomputedInvalidated
	for i, d := range []time.Duration{time.Minute, 2 * time.Minute} {
		if !cycle(t, s, e) {
			t.Fatalf("attempt %d did not start", i)
		}
		at := e.clock.now()
		e.clock.set(at.Add(d - time.Nanosecond))
		if cycle(t, s, e) {
			t.Fatalf("attempt %d: retried before %v", i, d)
		}
		e.clock.set(at.Add(d))
	}
	if len(e.recorded) != 0 {
		t.Fatalf("an invalidation was recorded as a failure: %v", e.recorded)
	}
}

func TestFreshSetIsSkippedWithoutOpening(t *testing.T) {
	e, s := newEnv(t)
	e.state = fresh(t0.Add(-interval + time.Nanosecond))
	cycle(t, s, e)
	if e.opens != 0 || e.builds != 0 {
		t.Fatalf("opens %d builds %d for a fresh set", e.opens, e.builds)
	}
}

func TestBuildTriggers(t *testing.T) {
	for name, st := range map[string]store.AnalyticsPrecomputeState{
		"missing key":      {Present: 1, OldestGeneratedAt: t0},
		"empty":            {},
		"age equals":       fresh(t0.Add(-interval)),
		"age beyond":       fresh(t0.Add(-interval - time.Hour)),
		"present no stamp": {Present: 2},
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newEnv(t)
			e.state = st
			cycle(t, s, e)
			if e.builds != 1 || e.sess.publishes != 1 {
				t.Fatalf("builds %d publishes %d, want 1 and 1", e.builds, e.sess.publishes)
			}
			if e.sess.counter != 7 {
				t.Fatalf("published counter %d, want 7", e.sess.counter)
			}
			want := []store.AnalyticsPrecomputedDoc{{Key: "a", Document: []byte(`{"a":1}`)}, {Key: "b", Document: []byte(`{"b":1}`)}}
			got := e.sess.published
			if len(got) != len(want) {
				t.Fatalf("published %d docs, want %d", len(got), len(want))
			}
			for i := range want {
				if got[i].Key != want[i].Key || !bytes.Equal(got[i].Document, want[i].Document) {
					t.Fatalf("published[%d] = %q %q, want %q %q", i, got[i].Key, got[i].Document, want[i].Key, want[i].Document)
				}
			}
		})
	}
}

// (i-2) The busy delay on an eligible section: its lock attempt is the only I/O, nothing is
// recorded, and the section waits exactly lockBusyRetry from the observation.
func TestLockBusySkipsWithoutRecording(t *testing.T) {
	e, s := newEnv(t)
	e.busy = true
	cycle(t, s, e)
	if e.opens != 1 || e.builds != 0 || len(e.recorded) != 0 {
		t.Fatalf("opens %d builds %d recorded %v", e.opens, e.builds, e.recorded)
	}
	// Another replica is building: wait exactly lockBusyRetry before checking again.
	e.clock.set(t0.Add(time.Minute - time.Nanosecond))
	if cycle(t, s, e) {
		t.Fatal("a busy lock must delay the next attempt by a minute")
	}
	e.clock.set(t0.Add(time.Minute))
	if !cycle(t, s, e) {
		t.Fatal("not retried one minute after a busy lock")
	}
}

// The section's OWN stored failure status (one failure, 5 minutes) keeps it from being built.
func TestOwnStoredBackoffSkipsUntilFiveMinutes(t *testing.T) {
	e, s := newEnv(t)
	e.state = store.AnalyticsPrecomputeState{FailureCount: 1, LastFailureAt: t0}
	e.clock.set(t0.Add(5*time.Minute - time.Nanosecond))
	cycle(t, s, e)
	if e.opens != 0 || len(e.recorded) != 0 {
		t.Fatalf("opens %d recorded %v inside the stored backoff", e.opens, e.recorded)
	}
	// The local state now knows the stored deadline: no goroutine until it passes.
	if cycle(t, s, e) {
		t.Fatal("Pass inside the stored backoff started a goroutine")
	}
	e.clock.add(time.Nanosecond)
	cycle(t, s, e)
	if e.builds != 1 {
		t.Fatalf("builds = %d after the stored backoff", e.builds)
	}
}

func TestSessionRecheckSkipsAndCloses(t *testing.T) {
	e, s := newEnv(t)
	// The pool read says due; the re-check on the locked session sees another replica's publish.
	recheck := fresh(t0)
	e.sess.recheck = &recheck
	cycle(t, s, e)
	if e.builds != 0 || e.sess.closes != 1 {
		t.Fatalf("builds %d closes %d, want a skip and one close", e.builds, e.sess.closes)
	}
}

func TestCloseRunsOnEveryExitAfterAcquisition(t *testing.T) {
	cases := map[string]func(e *env){
		"recheck error": func(e *env) { e.sess.statusErr = errors.New("x") },
		"build error":   func(e *env) { e.sess.buildErr = errors.New("x") },
		"builder error": func(e *env) { e.build = func(context.Context) error { return errors.New("x") } },
		"publish error": func(e *env) { e.sess.publish = errors.New("x") },
		"invalidated":   func(e *env) { e.sess.publish = store.ErrAnalyticsPrecomputedInvalidated },
		"unresolved":    func(e *env) { e.sess.publish = store.ErrAnalyticsPrecomputePublishUnresolved },
		"panic":         func(e *env) { e.sess.panicIn = true },
		"success":       func(e *env) {},
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			e, s := newEnv(t)
			set(e)
			cycle(t, s, e)
			if e.sess.closes != 1 {
				t.Fatalf("closes = %d, want 1", e.sess.closes)
			}
		})
	}
}

func TestSessionFailureIsRecordedBeforeClose(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		phase string
		fail  func(*env)
	}{
		{"recheck", func(e *env) { e.sess.statusErr = boom }},
		{"build", func(e *env) { e.build = func(context.Context) error { return boom } }},
		{"publish", func(e *env) { e.sess.publish = boom }},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			e, s := newEnv(t)
			tc.fail(e)
			if !cycle(t, s, e) {
				t.Fatal("no pass started")
			}
			record, closed := slices.Index(e.log, "record:spend"), slices.Index(e.log, "close:spend")
			if e.count("record:spend") != 1 || e.count("close:spend") != 1 || record >= closed {
				t.Fatalf("calls = %v, want exactly one failure record before Close", e.log)
			}
		})
	}
}

func TestPanicIsRecoveredAndRecorded(t *testing.T) {
	e, s := newEnv(t)
	logs := captureLogs(t)
	e.sess.panicIn = true
	cycle(t, s, e)
	if len(e.recorded) != 1 || e.sess.publishes != 0 {
		t.Fatalf("recorded %v publishes %d", e.recorded, e.sess.publishes)
	}
	if closed, record := slices.Index(e.log, "close:spend"), slices.Index(e.log, "record:spend"); closed < 0 || closed >= record {
		t.Fatalf("panic calls = %v, want Close before the recovered panic is recorded", e.log)
	}
	if !strings.Contains(logs.String(), "phase=build") || !strings.Contains(logs.String(), "panic=true") || strings.Contains(logs.String(), "phase=panic") {
		t.Fatalf("panic must log the phase it happened in plus panic=true: %s", logs)
	}
	if cycle(t, s, e) {
		t.Fatal("no backoff after a panic")
	}
}

func TestRecordFailureErrorIsLoggedAndLocalBackoffApplies(t *testing.T) {
	e, s := newEnv(t)
	logs := captureLogs(t)
	e.openErr = errors.New("db down")
	e.recErr = errors.New("cannot record")
	cycle(t, s, e)
	if !strings.Contains(logs.String(), "record failure") {
		t.Fatalf("record failure error not logged: %s", logs)
	}
	if cycle(t, s, e) {
		t.Fatal("no local backoff when recording fails")
	}
}

func TestSuccessResetsBackoff(t *testing.T) {
	e, s := newEnv(t)
	e.sess.buildErr = errors.New("x")
	cycle(t, s, e)
	e.clock.add(5 * time.Minute)
	e.sess.buildErr = nil
	cycle(t, s, e)
	e.state = store.AnalyticsPrecomputeState{}
	e.sess.buildErr = errors.New("x")
	e.clock.add(interval)
	cycle(t, s, e)
	at := e.clock.now()
	e.clock.set(at.Add(5*time.Minute - time.Nanosecond))
	if cycle(t, s, e) {
		t.Fatal("expected the base backoff after a reset")
	}
	e.clock.set(at.Add(5 * time.Minute))
	if !cycle(t, s, e) {
		t.Fatal("backoff did not reset to 5m after a success (it doubled)")
	}
	s.Wait()
}

// runExpiredBuild runs one build whose bound expires while the builder blocks on its context.
func runExpiredBuild(t *testing.T) (*env, *Scheduler, time.Time) {
	t.Helper()
	e, s := newEnv(t)
	s.buildBound = 20 * time.Millisecond
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	e.build = func(ctx context.Context) error {
		e.clock.add(11 * time.Minute)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stop:
			return errors.New("test ended before the build bound")
		}
	}
	// Pass and Wait run off the test goroutine so a hang can be reported; the goroutine only sends
	// the Pass result back and never calls a method that stops the test.
	type passResult struct {
		n   int64
		err error
	}
	done := make(chan passResult, 1)
	go func() {
		n, err := s.Pass(context.Background())
		s.Wait()
		done <- passResult{n, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || r.n != 0 {
			t.Fatalf("Pass = (%d, %v), want (0, nil)", r.n, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the build was not bounded: Wait did not return")
	}
	return e, s, t0.Add(11 * time.Minute)
}

func TestBuildBoundExpiryRecordsOneFailureOnADetachedContext(t *testing.T) {
	logs := captureLogs(t)
	e, s, failAt := runExpiredBuild(t)
	if len(e.recorded) != 1 || !e.recorded[0].Equal(failAt) {
		t.Fatalf("recorded %v, want one at %v", e.recorded, failAt)
	}
	if !strings.Contains(logs.String(), "phase=build") {
		t.Fatalf("failure not logged in the build phase: %s", logs)
	}
	if !strings.Contains(logs.String(), "build failed") || !strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("an expired build bound must log an ERROR build failure, not a shutdown: %s", logs)
	}
	if e.recCtx != nil {
		t.Fatalf("recordFailure got a done context (%v): it must not inherit the build bound", e.recCtx)
	}
	if left := time.Until(e.recDl); left < 3*time.Second || left > recordFailureTimeout {
		t.Fatalf("recordFailure deadline %v away, want about %v", left, recordFailureTimeout)
	}
	e.clock.set(failAt.Add(failureBackoffBase - time.Nanosecond))
	if cycle(t, s, e) {
		t.Fatal("Pass before failure+5m started a build")
	}
	e.clock.set(failAt.Add(failureBackoffBase))
	if !cycle(t, s, e) {
		t.Fatal("Pass at failure+5m did not start a build")
	}
}

func TestSessionCloseIsNotCancelledByAnExpiredBuild(t *testing.T) {
	e, _, _ := runExpiredBuild(t)
	if e.sess.closes != 1 {
		t.Fatalf("closes = %d", e.sess.closes)
	}
	if e.sess.closeErr != nil {
		t.Fatalf("Close got a done context (%v): it must outlive the build context", e.sess.closeErr)
	}
}

// tight bounds the whole pass at passBudget (real time).
func tight(s *Scheduler) { s.buildBound = passBudget }

// firstLog reports whether the first logged call of the pass is ev.
func firstLog(e *env) string {
	if len(e.log) == 0 {
		return ""
	}
	return e.log[0]
}

// (a) A fails and backs off alone; B publishes in the same pass and is not deferred by A.
func TestAFailureBacksOffThatSectionAloneAndBPublishesInTheSamePass(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	newHarness(t, s)
	e.buildBy["A"] = func(context.Context) error { return errors.New("boom") }
	if !cycle(t, s, e) {
		t.Fatal("no build started")
	}
	if !slices.Equal(e.recordBy, []string{"A"}) {
		t.Fatalf("recorded %v, want A only", e.recordBy)
	}
	if e.states["B"].Present != 2 || e.count("publish:B") != 1 || e.states["A"].FailureCount != 1 {
		t.Fatalf("B stored %d, A failures %d, log %v", e.states["B"].Present, e.states["A"].FailureCount, e.log)
	}
	// One minute on: A is still backed off (no I/O on it), B is looked at (fresh) and the pass runs.
	e.log = nil
	e.clock.add(time.Minute)
	if !cycle(t, s, e) {
		t.Fatal("A's backoff held the whole scheduler back")
	}
	if e.count("status:A") != 0 || e.count("status:B") != 1 {
		t.Fatalf("log %v, want B looked at and A left alone", e.log)
	}
}

// (b) The sweep cadence is longer than A's backoff and A uses the whole budget every pass: A is
// recorded as failed, the next pass starts with B and publishes it, and A's later expiry (an
// earlier section has built by then) is the budget running out, not another failure.
func TestASectionUsingTheWholeBudgetDoesNotStarveTheNext(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	tight(s)
	newHarness(t, s)
	e.buildBy["A"] = untilBudget
	if !cycle(t, s, e) {
		t.Fatal("no build started")
	}
	if !slices.Equal(e.recordBy, []string{"A"}) || e.count("status:B") != 0 {
		t.Fatalf("recorded %v log %v, want A recorded and B not reached", e.recordBy, e.log)
	}
	e.log = nil
	e.clock.add(6 * time.Minute) // past A's 5 minute backoff
	cycle(t, s, e)
	if firstLog(e) != "status:B" || e.count("publish:B") != 1 {
		t.Fatalf("the second pass did not start with B and publish it: %v", e.log)
	}
	if !slices.Equal(e.recordBy, []string{"A"}) {
		t.Fatalf("recorded %v: A's expiry after B built must not be a second failure", e.recordBy)
	}
}

// (c) A publishes with time left and B's build expires: the budget ran out, so nothing is recorded
// and the next pass starts with B.
func TestAnExpiredBuildAfterAnEarlierSectionBuiltIsBudgetSpent(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	tight(s)
	newHarness(t, s)
	logs := captureLogs(t)
	e.buildBy["B"] = func(ctx context.Context) error {
		if e.buildsBy["B"] == 1 {
			return untilBudget(ctx)
		}
		return nil
	}
	cycle(t, s, e)
	if len(e.recorded) != 0 || e.count("publish:A") != 1 || e.count("publish:B") != 0 {
		t.Fatalf("recorded %v log %v", e.recorded, e.log)
	}
	if !strings.Contains(logs.String(), "pass budget spent") || strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("budget spent must log at info: %s", logs)
	}
	e.log = nil
	if !cycle(t, s, e) || firstLog(e) != "status:B" || e.count("publish:B") != 1 {
		t.Fatalf("the next pass did not start with B and publish: %v", e.log)
	}
	if len(e.recorded) != 0 {
		t.Fatalf("recorded %v", e.recorded)
	}
}

// (c2) A builds, then B's status read or lock acquisition hits the pass deadline: budget spent, B
// stays eligible and the next pass starts with it.
func TestBStatusOrLockAtTheDeadlineAfterABuiltIsBudgetSpent(t *testing.T) {
	for name, set := range map[string]func(e *env){
		"status read": func(e *env) {
			calls := 0
			e.statusFn = func(ctx context.Context, section string) error {
				if section != "B" {
					return nil
				}
				if calls++; calls == 1 {
					return fmt.Errorf("analytics precompute: read status: %w", untilBudget(ctx))
				}
				return nil
			}
		},
		"lock acquisition": func(e *env) {
			calls := 0
			e.openFn = func(ctx context.Context, section string) (bool, error) {
				if section != "B" {
					return true, nil
				}
				if calls++; calls == 1 {
					return false, fmt.Errorf("analytics precompute: acquire connection: %w", untilBudget(ctx))
				}
				return true, nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newMulti(t, "A", "B")
			tight(s)
			newHarness(t, s)
			set(e)
			cycle(t, s, e)
			if len(e.recorded) != 0 || e.count("publish:A") != 1 || e.count("publish:B") != 0 {
				t.Fatalf("recorded %v log %v", e.recorded, e.log)
			}
			e.log = nil
			if !cycle(t, s, e) || firstLog(e) != "status:B" || e.count("publish:B") != 1 || len(e.recorded) != 0 {
				t.Fatalf("B did not stay eligible and go first: recorded %v log %v", e.recorded, e.log)
			}
		})
	}
}

// (c3) With no earlier build in the pass the same hang is a real failure, recorded once.
func TestBStatusHangWithNoEarlierBuildIsOneRecordedFailure(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	tight(s)
	newHarness(t, s)
	*e.states["A"] = *freshPtr(t0)
	e.statusFn = func(ctx context.Context, section string) error {
		if section == "B" {
			return fmt.Errorf("analytics precompute: read status: %w", untilBudget(ctx))
		}
		return nil
	}
	cycle(t, s, e)
	if !slices.Equal(e.recordBy, []string{"B"}) {
		t.Fatalf("recorded %v, want exactly one failure for B", e.recordBy)
	}
}

func freshPtr(at time.Time) *store.AnalyticsPrecomputeState {
	st := fresh(at)
	return &st
}

// (c4) The counter read times out before the builder runs: with an earlier build in the pass it is
// the budget running out (nothing recorded, the builder never ran); as the first section it is a
// failure.
func TestCounterReadTimeoutBeforeTheBuilder(t *testing.T) {
	counterTimeout := func(ctx context.Context, observe observeFn, _ func(context.Context, *store.AnalyticsSnapshot, int64) error) error {
		err := fmt.Errorf("analytics precompute: read counter: %w", untilBudget(ctx))
		observe(store.AnalyticsBuildPhaseCounter, err)
		return err
	}
	t.Run("with an earlier build", func(t *testing.T) {
		e, s := newMulti(t, "A", "B")
		tight(s)
		newHarness(t, s)
		e.sess.runBuildFor = map[string]runBuildFn{"B": counterTimeout}
		cycle(t, s, e)
		if len(e.recorded) != 0 || e.buildsBy["B"] != 0 || e.count("publish:A") != 1 {
			t.Fatalf("recorded %v B builds %d log %v", e.recorded, e.buildsBy["B"], e.log)
		}
	})
	t.Run("as the first section", func(t *testing.T) {
		e, s := newMulti(t, "A", "B")
		tight(s)
		newHarness(t, s)
		*e.states["A"] = *freshPtr(t0)
		e.sess.runBuildFor = map[string]runBuildFn{"B": counterTimeout}
		cycle(t, s, e)
		if !slices.Equal(e.recordBy, []string{"B"}) || e.buildsBy["B"] != 0 {
			t.Fatalf("recorded %v B builds %d, want one failure for B and no builder call", e.recordBy, e.buildsBy["B"])
		}
	})
}

// (c5) B's publish begin hits the deadline after an earlier section built: publish is never
// budget-spent, so it is a recorded failure (intended).
func TestAPublishDeadlineAfterTheBudgetWasSpentIsARecordedFailure(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	tight(s)
	newHarness(t, s)
	e.sess.publishFor = map[string]func(context.Context, observeFn) error{"B": func(ctx context.Context, observe observeFn) error {
		err := fmt.Errorf("analytics precompute: begin publish: %w", untilBudget(ctx))
		observe(store.AnalyticsPublishPhase, err)
		return err
	}}
	cycle(t, s, e)
	if !slices.Equal(e.recordBy, []string{"B"}) || e.count("publish:A") != 1 {
		t.Fatalf("recorded %v log %v", e.recordBy, e.log)
	}
}

// (d) Real errors stay failures (or invalidations) even at or around the pass deadline. Every case
// has A building first, so only the classification of B's own error decides.
func TestRealErrorsNearTheDeadlineStayFailures(t *testing.T) {
	timeoutErr := fmt.Errorf("slow query: %w", context.DeadlineExceeded)
	// The observed builder error, then a rollback that crosses the deadline.
	observedThenRollbackTimeout := func(ctx context.Context, observe observeFn, fn func(context.Context, *store.AnalyticsSnapshot, int64) error) error {
		err := fn(ctx, nil, 7)
		observe(store.AnalyticsBuildPhaseBuild, err)
		<-ctx.Done()
		return errors.Join(err, ctx.Err())
	}
	for name, c := range map[string]struct {
		set          func(e *env)
		wantRecorded []string
	}{
		"non-timeout error at expiry": {
			set: func(e *env) {
				e.buildBy["B"] = func(ctx context.Context) error { <-ctx.Done(); return errors.New("real failure") }
			},
			wantRecorded: []string{"B"},
		},
		"independent timeout while the pass is live": {
			set:          func(e *env) { e.buildBy["B"] = func(context.Context) error { return timeoutErr } },
			wantRecorded: []string{"B"},
		},
		"timeout captured before expiry then a rollback crossing the deadline": {
			set: func(e *env) {
				e.buildBy["B"] = func(context.Context) error { return timeoutErr }
				e.sess.runBuildFor = map[string]runBuildFn{"B": observedThenRollbackTimeout}
			},
			wantRecorded: []string{"B"},
		},
		"real fn error then an unrelated rollback timeout": {
			set: func(e *env) {
				e.buildBy["B"] = func(context.Context) error { return errors.New("real failure") }
				e.sess.runBuildFor = map[string]runBuildFn{"B": observedThenRollbackTimeout}
			},
			wantRecorded: []string{"B"},
		},
		"invalidated publish at the deadline": {
			set: func(e *env) {
				e.sess.publishFor = map[string]func(context.Context, observeFn) error{"B": func(ctx context.Context, observe observeFn) error {
					<-ctx.Done()
					observe(store.AnalyticsPublishPhase, store.ErrAnalyticsPrecomputedInvalidated)
					return errors.Join(store.ErrAnalyticsPrecomputedInvalidated, ctx.Err())
				}}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newMulti(t, "A", "B")
			tight(s)
			newHarness(t, s)
			logs := captureLogs(t)
			c.set(e)
			cycle(t, s, e)
			if !slices.Equal(e.recordBy, c.wantRecorded) {
				t.Fatalf("recorded %v, want %v", e.recordBy, c.wantRecorded)
			}
			if strings.Contains(logs.String(), "pass budget spent") {
				t.Fatalf("classified as budget spent: %s", logs)
			}
		})
	}
	t.Run("an invalidated publish retries after a minute, not at once", func(t *testing.T) {
		e, s := newMulti(t, "A", "B")
		tight(s)
		newHarness(t, s)
		e.sess.publishFor = map[string]func(context.Context, observeFn) error{"B": func(ctx context.Context, observe observeFn) error {
			<-ctx.Done()
			observe(store.AnalyticsPublishPhase, store.ErrAnalyticsPrecomputedInvalidated)
			return errors.Join(store.ErrAnalyticsPrecomputedInvalidated, ctx.Err())
		}}
		cycle(t, s, e)
		e.sess.publishFor = nil
		e.log = nil
		e.clock.set(t0.Add(invalidationBackoffBase - time.Nanosecond))
		cycle(t, s, e)
		if e.count("status:B") != 0 {
			t.Fatalf("B retried before its minute: %v", e.log)
		}
		e.clock.set(t0.Add(invalidationBackoffBase))
		cycle(t, s, e)
		if e.count("status:B") != 1 {
			t.Fatalf("B not retried at its deadline: %v", e.log)
		}
	})
}

// (d2) An error no phase observer saw is a recorded failure of the build or publish phase, never
// the budget running out (even at the deadline), and nothing is published after a build error.
func TestUnobservedErrorsAreRecordedFailures(t *testing.T) {
	for name, c := range map[string]struct {
		set       func(e *env)
		wantPhase string
		published bool
	}{
		"builder succeeded, rollback failed": {
			set: func(e *env) {
				e.sess.runBuildFor = map[string]runBuildFn{"B": func(ctx context.Context, _ observeFn, fn func(context.Context, *store.AnalyticsSnapshot, int64) error) error {
					if err := fn(ctx, nil, 7); err != nil {
						return err
					}
					return errors.New("analytics precompute: rollback: connection is not idle after rollback")
				}}
			},
			wantPhase: "phase=build",
		},
		"builder succeeded, rollback timed out at the deadline": {
			set: func(e *env) {
				e.sess.runBuildFor = map[string]runBuildFn{"B": func(ctx context.Context, _ observeFn, fn func(context.Context, *store.AnalyticsSnapshot, int64) error) error {
					if err := fn(ctx, nil, 7); err != nil {
						return err
					}
					return fmt.Errorf("analytics precompute: rollback: %w", untilBudget(ctx))
				}}
			},
			wantPhase: "phase=build",
		},
		"RunBuildObserved refuses at the deadline": {
			set: func(e *env) {
				e.sess.runBuildFor = map[string]runBuildFn{"B": func(ctx context.Context, _ observeFn, _ func(context.Context, *store.AnalyticsSnapshot, int64) error) error {
					return fmt.Errorf("analytics precompute: session is closed, broken or busy: %w", untilBudget(ctx))
				}}
			},
			wantPhase: "phase=build",
		},
		"PublishObserved refuses at the deadline": {
			set: func(e *env) {
				e.sess.publishFor = map[string]func(context.Context, observeFn) error{"B": func(ctx context.Context, _ observeFn) error {
					return fmt.Errorf("analytics precompute: session is closed, broken or busy: %w", untilBudget(ctx))
				}}
			},
			wantPhase: "phase=publish",
			published: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newMulti(t, "A", "B")
			tight(s)
			newHarness(t, s)
			logs := captureLogs(t)
			c.set(e)
			cycle(t, s, e)
			if !slices.Equal(e.recordBy, []string{"B"}) {
				t.Fatalf("recorded %v, want B", e.recordBy)
			}
			if got := e.count("publish:B") == 1; got != c.published {
				t.Fatalf("publish attempted = %v, want %v: %v", got, c.published, e.log)
			}
			if !strings.Contains(logs.String(), c.wantPhase) || strings.Contains(logs.String(), "pass budget spent") {
				t.Fatalf("log: %s", logs)
			}
		})
	}
}

// (e) A is fresh and B's build expires: exactly one failure for B, on the second pass. The first
// pass only spent the budget.
func TestASecondPassRecordsTheExpiredBuildOnce(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	tight(s)
	newHarness(t, s)
	e.buildBy["B"] = untilBudget
	cycle(t, s, e) // A builds and publishes; B runs out of budget
	if len(e.recorded) != 0 {
		t.Fatalf("first pass recorded %v", e.recorded)
	}
	cycle(t, s, e) // A is fresh now, so B is the first section that builds
	if !slices.Equal(e.recordBy, []string{"B"}) {
		t.Fatalf("recorded %v after the second pass, want exactly one for B", e.recordBy)
	}
}

// (f) The deadline inside the first section's commit is an unresolved publish, not a failure.
func TestDeadlineInsideTheCommitIsUnresolvedNotAFailure(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	tight(s)
	newHarness(t, s)
	logs := captureLogs(t)
	e.sess.publishFor = map[string]func(context.Context, observeFn) error{"A": func(ctx context.Context, observe observeFn) error {
		err := fmt.Errorf("%w: %w", store.ErrAnalyticsPrecomputePublishUnresolved, untilBudget(ctx))
		observe(store.AnalyticsPublishPhase, err)
		return err
	}}
	cycle(t, s, e)
	if len(e.recorded) != 0 || !strings.Contains(logs.String(), "publish result unknown") || e.count("status:B") != 0 {
		t.Fatalf("recorded %v log %v logs %s", e.recorded, e.log, logs)
	}
}

// (g) An unresolved publish is that section's business only.
//
// Red on the base scheduler: it counted an unresolved publish toward one process-wide 5 minute
// delay, so a later section that became due inside it was not looked at.
func TestUnresolvedSectionDoesNotDeferALaterDueSection(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	newHarness(t, s)
	// B is fresh now and becomes due 30 seconds on.
	*e.states["B"] = *freshPtr(t0.Add(-interval + 30*time.Second))
	e.sess.publishBy = map[string]error{"A": unresolvedErr()}
	cycle(t, s, e)
	if len(e.recorded) != 0 || e.count("publish:A") != 1 || e.count("status:B") != 1 || e.count("publish:B") != 0 {
		t.Fatalf("recorded %v log %v", e.recorded, e.log)
	}
	e.log = nil
	e.clock.add(30 * time.Second) // before A's one minute, B is now due
	if !cycle(t, s, e) {
		t.Fatal("no pass launched for the due section B")
	}
	if e.count("publish:B") != 1 || e.count("status:A") != 0 {
		t.Fatalf("B did not publish with A skipped: %v", e.log)
	}
	// At A's own deadline it is looked at again, and it was never recorded.
	e.log = nil
	e.clock.add(30 * time.Second)
	cycle(t, s, e)
	if e.count("status:A") != 1 || len(e.recorded) != 0 {
		t.Fatalf("A not looked at at its deadline: recorded %v log %v", e.recorded, e.log)
	}
}

// (g) After A's deadline the next look decides from the stored status: a fresh set is not rebuilt,
// a missing one is.
func TestUnresolvedSectionAfterItsDeadlineDecidesFromStatus(t *testing.T) {
	for name, c := range map[string]struct {
		stored         func() *store.AnalyticsPrecomputeState
		wantBuilds     int
		wantOpensAfter int
	}{
		"the commit had landed": {stored: func() *store.AnalyticsPrecomputeState { return freshPtr(t0) }, wantBuilds: 1},
		"the commit had not":    {stored: func() *store.AnalyticsPrecomputeState { return &store.AnalyticsPrecomputeState{} }, wantBuilds: 2},
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newMulti(t, "A", "B")
			newHarness(t, s)
			*e.states["B"] = *freshPtr(t0)
			e.sess.publishBy = map[string]error{"A": unresolvedErr()}
			cycle(t, s, e)
			*e.states["A"] = *c.stored()
			e.sess.publishBy = nil
			e.clock.add(unresolvedBackoffBase)
			cycle(t, s, e)
			if e.buildsBy["A"] != c.wantBuilds || len(e.recorded) != 0 {
				t.Fatalf("A builds %d recorded %v, want %d builds", e.buildsBy["A"], e.recorded, c.wantBuilds)
			}
		})
	}
}

// (g) The unresolved delay doubles with each repeat and resets once a status read finds the set
// fresh.
func TestUnresolvedDelayDoublesAndResetsOnAFreshStatusRead(t *testing.T) {
	e, s := newEnv(t)
	newHarness(t, s)
	e.sess.publish = unresolvedErr()
	if !cycle(t, s, e) {
		t.Fatal("first attempt did not start")
	}
	// Second attempt after 1 minute; its own delay is then 2 minutes.
	e.clock.set(t0.Add(time.Minute - time.Nanosecond))
	if cycle(t, s, e) {
		t.Fatal("retried before 1m")
	}
	e.clock.set(t0.Add(time.Minute))
	if !cycle(t, s, e) {
		t.Fatal("not retried at 1m")
	}
	e.clock.set(t0.Add(3*time.Minute - time.Nanosecond))
	if cycle(t, s, e) {
		t.Fatal("retried before the doubled 2m delay")
	}
	// The commit had landed: a fresh status read resets the count.
	at := t0.Add(3 * time.Minute)
	e.clock.set(at)
	e.state = fresh(at)
	builds := e.builds
	if !cycle(t, s, e) {
		t.Fatal("not looked at at 3m")
	}
	if e.builds != builds || e.sess.publishes != 2 {
		t.Fatalf("builds %d publishes %d: a fresh set must not be rebuilt", e.builds, e.sess.publishes)
	}
	// Missing again and unresolved again: the delay is back to 1 minute, not 4.
	e.state = store.AnalyticsPrecomputeState{}
	if !cycle(t, s, e) {
		t.Fatal("no attempt after the reset")
	}
	e.clock.set(at.Add(time.Minute - time.Nanosecond))
	if cycle(t, s, e) {
		t.Fatal("retried before the reset 1m delay")
	}
	e.clock.set(at.Add(time.Minute))
	if !cycle(t, s, e) {
		t.Fatal("the unresolved delay did not reset to 1m (it kept doubling)")
	}
}

// (g, preservation coverage; the base loop does this too) An unresolved publish in an earlier
// section does not stop the later one from publishing in the same pass.
func TestUnresolvedPublishDoesNotStopALaterSectionInTheSamePass(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	newHarness(t, s)
	e.sess.publishBy = map[string]error{"A": unresolvedErr()}
	cycle(t, s, e)
	if len(e.recorded) != 0 || e.count("publish:B") != 1 || e.states["B"].Present != 2 {
		t.Fatalf("recorded %v log %v", e.recorded, e.log)
	}
}

// (h) A's stored (database) backoff does not defer B.
func TestASectionsStoredBackoffDoesNotDeferAnother(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	newHarness(t, s)
	failedAt := t0.Add(-time.Minute)
	e.states["A"].FailureCount, e.states["A"].LastFailureAt = 3, failedAt // 20 minute backoff
	cycle(t, s, e)
	if e.count("open:A") != 0 || e.count("publish:B") != 1 || len(e.recorded) != 0 {
		t.Fatalf("recorded %v log %v, want A skipped without a lock attempt and B published", e.recorded, e.log)
	}
}

// (j) A restarted process has no local state: it decides from the stored status, so sections that
// are fresh or backed off in the database are not built.
func TestARestartedSchedulerSkipsFreshAndStoredBackoffSections(t *testing.T) {
	e, first := newMulti(t, "A", "B")
	newHarness(t, first)
	*e.states["A"] = *freshPtr(t0)
	e.states["B"].FailureCount, e.states["B"].LastFailureAt = 1, t0
	restarted := newScheduler(interval, first.sections, first.d)
	newHarness(t, restarted)
	if !cycle(t, restarted, e) {
		t.Fatal("the restarted scheduler did not look")
	}
	if e.count("status:A") != 1 || e.count("status:B") != 1 || e.opens != 0 || e.builds != 0 {
		t.Fatalf("opens %d builds %d log %v", e.opens, e.builds, e.log)
	}
	// B's stored backoff ends at 5 minutes: the restarted scheduler builds it then.
	e.clock.set(t0.Add(failureBackoffBase))
	cycle(t, restarted, e)
	if e.buildsBy["B"] != 1 {
		t.Fatalf("B builds %d at its stored deadline", e.buildsBy["B"])
	}
}

// A success resets that section's backoff only: B keeps its own doubled delay.
func TestSuccessResetsOnlyThatSectionsBackoff(t *testing.T) {
	e, s := newMulti(t, "A", "B")
	newHarness(t, s)
	boom := func(context.Context) error { return errors.New("boom") }
	e.buildBy["A"], e.buildBy["B"] = boom, boom
	cycle(t, s, e) // both fail at t0: 5 minutes each
	at := t0.Add(failureBackoffBase)
	e.clock.set(at)
	e.buildBy["A"] = nil
	cycle(t, s, e) // A publishes (reset); B fails again (10 minutes)
	if e.states["A"].Present != 2 || e.states["B"].FailureCount != 2 {
		t.Fatalf("A stored %d, B failures %d", e.states["A"].Present, e.states["B"].FailureCount)
	}
	*e.states["A"] = store.AnalyticsPrecomputeState{}
	e.buildBy["A"] = boom
	e.clock.set(at.Add(time.Minute))
	cycle(t, s, e) // A fails again: its delay is back to 5 minutes
	e.log = nil
	e.clock.set(at.Add(time.Minute + failureBackoffBase - time.Nanosecond))
	cycle(t, s, e)
	if e.count("status:A") != 0 || e.count("status:B") != 0 {
		t.Fatalf("a section was looked at early: %v", e.log)
	}
	e.clock.set(at.Add(time.Minute + failureBackoffBase))
	cycle(t, s, e)
	if e.count("status:A") != 1 || e.count("status:B") != 0 {
		t.Fatalf("A (reset to 5m) not looked at, or B (10m) looked at early: %v", e.log)
	}
	e.log = nil
	e.clock.set(at.Add(2 * failureBackoffBase))
	cycle(t, s, e)
	if e.count("status:B") != 1 {
		t.Fatalf("B not looked at at its doubled deadline: %v", e.log)
	}
}

// revOf is the revision a recordFailure call carried, or -1 for an unfenced (nil) call.
func revOf(r *int64) int64 {
	if r == nil {
		return -1
	}
	return *r
}

// oneRev asserts exactly one recordFailure call and returns its revision (-1 when unfenced).
func oneRev(t *testing.T, e *env) int64 {
	t.Helper()
	if len(e.recRev) != 1 {
		t.Fatalf("recordFailure calls = %d, want 1 (log %v)", len(e.recRev), e.log)
	}
	return revOf(e.recRev[0])
}

// (a) A failure after the locked recheck is fenced by the recheck's revision, not the pool read's.
func TestFailureFenceUsesRecheckRevision(t *testing.T) {
	const pool, recheck = 3, 9
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		fail func(e *env)
	}{
		{"build", func(e *env) { e.build = func(context.Context) error { return boom } }},
		{"publish", func(e *env) { e.sess.publish = boom }},
		{"build panic", func(e *env) { e.sess.panicIn = true }},
		{"publish panic", func(e *env) {
			e.sess.publishFor = map[string]func(context.Context, observeFn) error{
				"spend": func(context.Context, observeFn) error { panic("boom") },
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, s := newEnv(t)
			e.state.PublishRevision = pool
			rev := int64(recheck)
			e.sess.recheckRev = &rev
			tc.fail(e)
			cycle(t, s, e)
			if got := oneRev(t, e); got != recheck {
				t.Fatalf("fence = %d, want the recheck revision %d (pool read %d)", got, recheck, pool)
			}
		})
	}
}

// (b) A failed recheck holds the lock but has no recheck revision: it uses the pre-open one.
func TestFailureFenceOfFailedRecheckIsPreOpenRevision(t *testing.T) {
	e, s := newEnv(t)
	e.state.PublishRevision = 4
	rev := int64(11)
	e.sess.recheckRev = &rev
	e.sess.statusErr = errors.New("x")
	cycle(t, s, e)
	if got := oneRev(t, e); got != 4 {
		t.Fatalf("fence = %d, want the pre-open revision 4", got)
	}
}

// (c) No lock is held at a status read or open, so those failures are unfenced even when the status
// carries a revision.
func TestFailureBeforeLockIsUnfenced(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(e *env)
	}{
		{"status error", func(e *env) { e.statusEr = errors.New("x") }},
		{"open error", func(e *env) { e.openErr = errors.New("x") }},
		{"open panic", func(e *env) {
			e.openFn = func(context.Context, string) (bool, error) { panic("boom") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, s := newEnv(t)
			e.state.PublishRevision = 6
			tc.set(e)
			cycle(t, s, e)
			if got := oneRev(t, e); got != -1 {
				t.Fatalf("fence = %d, want unfenced (nil)", got)
			}
		})
	}
}

// (d) A write the store skipped (published since) is not a failure: it is logged at Info, leaves no
// local backoff, and the section is attempted again on the next tick without the clock moving.
func TestSkippedFailureWriteLeavesSectionUnthrottled(t *testing.T) {
	e, s := newEnv(t)
	logs := captureLogs(t)
	e.recSkip = true
	e.build = func(context.Context) error { return errors.New("boom") }
	if !cycle(t, s, e) {
		t.Fatal("first pass did not start")
	}
	if !cycle(t, s, e) {
		t.Fatal("a skipped failure write throttled the section: no second attempt without a clock advance")
	}
	if len(e.recRev) != 2 {
		t.Fatalf("recordFailure calls = %d, want 2", len(e.recRev))
	}
	var skipLine bool
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "failure not recorded: section published since the attempt read its status") {
			skipLine = true
			if !strings.Contains(line, "level=INFO") {
				t.Fatalf("skip line not at INFO: %s", line)
			}
		}
		if strings.Contains(line, "record failure") {
			t.Fatalf("a skip logged a record-failure error: %s", line)
		}
	}
	if !skipLine {
		t.Fatalf("no skip line logged: %s", logs)
	}
}
