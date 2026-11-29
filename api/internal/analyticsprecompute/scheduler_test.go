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

// fakeSession records calls; each method's error and the optional hooks are set per test.
type fakeSession struct {
	env       *env
	statusErr error
	recheck   *store.AnalyticsPrecomputeState // what the session's own status read sees, when set
	buildErr  error
	publish   error
	publishBy map[string]error // per-section publish error, wins over publish
	panicIn   bool
	closes    int
	publishes int
	published []store.AnalyticsPrecomputedDoc
	counter   int64
	closeErr  error // ctx.Err() the Close call saw on entry
}

func (s *fakeSession) RunBuild(ctx context.Context, fn func(ctx context.Context, s *store.AnalyticsSnapshot, counter int64) error) error {
	if s.buildErr != nil {
		return s.buildErr
	}
	return fn(ctx, nil, 7)
}

func (s *fakeSession) Publish(_ context.Context, section string, counter int64, _ time.Time, docs []store.AnalyticsPrecomputedDoc) error {
	s.publishes++
	s.counter = counter
	// Deep copy: keys and document bytes, so a later mutation by the builder cannot change what
	// the test inspects.
	s.published = make([]store.AnalyticsPrecomputedDoc, len(docs))
	for i, d := range docs {
		s.published[i] = store.AnalyticsPrecomputedDoc{Key: d.Key, Document: append([]byte(nil), d.Document...)}
	}
	if err, ok := s.publishBy[section]; ok {
		return err
	}
	return s.publish
}

func (s *fakeSession) Status(context.Context, string, []string) (store.AnalyticsPrecomputeState, error) {
	if s.statusErr != nil {
		return store.AnalyticsPrecomputeState{}, s.statusErr
	}
	if s.recheck != nil {
		return *s.recheck, nil
	}
	return s.env.state, nil
}

func (s *fakeSession) Close(ctx context.Context) (bool, error) {
	s.closes++
	s.closeErr = ctx.Err()
	return true, nil
}

type env struct {
	clock    fakeClock
	state    store.AnalyticsPrecomputeState
	statusEr error
	openErr  error
	busy     bool
	sess     *fakeSession
	opens    int
	builds   int
	recorded []time.Time
	recErr   error
	statuses atomic.Int64 // calls of the pool status read: one per started build goroutine
	recCtx   error        // ctx.Err() recordFailure saw on entry
	recDl    time.Time    // the deadline recordFailure's ctx carried
	build    func(ctx context.Context) error
}

var keys = []string{"a", "b"}

func newEnv(t *testing.T) (*env, *Scheduler) {
	t.Helper()
	e := &env{}
	e.clock.set(t0)
	e.sess = &fakeSession{env: e}
	sec := Section{Name: "spend", Keys: keys, Build: func(ctx context.Context, _ *store.AnalyticsSnapshot, _ time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
		e.builds++
		if e.sess.panicIn {
			panic("boom")
		}
		if e.build != nil {
			if err := e.build(ctx); err != nil {
				return nil, err
			}
		}
		return []store.AnalyticsPrecomputedDoc{{Key: "a", Document: []byte(`{"a":1}`)}, {Key: "b", Document: []byte(`{"b":1}`)}}, nil
	}}
	s := newScheduler(interval, []Section{sec}, deps{
		open: func(context.Context) (session, bool, error) {
			e.opens++
			if e.openErr != nil {
				return nil, false, e.openErr
			}
			if e.busy {
				return nil, false, nil
			}
			return e.sess, true, nil
		},
		status: func(context.Context, string, []string) (store.AnalyticsPrecomputeState, error) {
			e.statuses.Add(1)
			return e.state, e.statusEr
		},
		recordFailure: func(ctx context.Context, _ string, at time.Time) error {
			e.recCtx = ctx.Err()
			e.recDl, _ = ctx.Deadline()
			e.recorded = append(e.recorded, at)
			return e.recErr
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

// sameTimes compares two timestamp lists element-wise with Equal.
func sameTimes(got, want []time.Time) bool {
	return slices.EqualFunc(got, want, time.Time.Equal)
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

// With several sections the next attempt waits for the latest delay any outcome asked for. In
// production the shared failure row would make section 2 defer after section 1 failed; here the
// fake status ignores it so both sections run and the aggregation is what is under test.
func TestNextAttemptWaitsForTheLatestDelayAcrossSections(t *testing.T) {
	for name, first := range map[string]struct {
		buildErr error
		publish  error
		recorded []time.Time
	}{
		"failed build":       {buildErr: errors.New("boom"), recorded: []time.Time{t0}},
		"unresolved publish": {publish: fmt.Errorf("%w: lost ack", store.ErrAnalyticsPrecomputePublishUnresolved)},
	} {
		t.Run(name, func(t *testing.T) {
			e, base := newEnv(t)
			docs := func() ([]store.AnalyticsPrecomputedDoc, error) {
				return []store.AnalyticsPrecomputedDoc{{Key: "a", Document: []byte(`{}`)}}, nil
			}
			s := newScheduler(interval, []Section{
				{Name: "s1", Keys: []string{"a"}, Build: func(context.Context, *store.AnalyticsSnapshot, time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
					if first.buildErr != nil {
						return nil, first.buildErr
					}
					return docs()
				}},
				{Name: "s2", Keys: []string{"a"}, Build: func(context.Context, *store.AnalyticsSnapshot, time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
					e.clock.add(10 * time.Minute)
					return docs()
				}},
			}, base.d)
			newHarness(t, s)
			e.sess.publishBy = map[string]error{"s2": store.ErrAnalyticsPrecomputedInvalidated}
			if first.publish != nil {
				e.sess.publishBy["s1"] = first.publish
			}
			if !cycle(t, s, e) {
				t.Fatal("no build started")
			}
			if !sameTimes(e.recorded, first.recorded) {
				t.Fatalf("recorded %v, want %v", e.recorded, first.recorded)
			}
			s.mu.Lock()
			failures, invalidations := s.failures, s.invalidations
			s.mu.Unlock()
			if failures != 1 || invalidations != 1 {
				t.Fatalf("failures %d invalidations %d, want 1 and 1", failures, invalidations)
			}
			// s1 asked for t0+5m (failure backoff), s2 for t0+10m+1m (invalidation): the later wins.
			e.clock.set(t0.Add(11*time.Minute - time.Second))
			if cycle(t, s, e) {
				t.Fatal("Pass before the latest delay started a build")
			}
			e.clock.set(t0.Add(11 * time.Minute))
			if !cycle(t, s, e) {
				t.Fatal("Pass at the latest delay did not start a build")
			}
		})
	}
}

// The mirror of the test above: the invalidation is observed first and the failure later, so the
// failure deadline is the later one and a run that was both failed and invalidated counts both.
func TestNextAttemptWaitsForTheFailureDelayWhenItIsTheLaterOne(t *testing.T) {
	e, base := newEnv(t)
	docs := func() ([]store.AnalyticsPrecomputedDoc, error) {
		return []store.AnalyticsPrecomputedDoc{{Key: "a", Document: []byte(`{}`)}}, nil
	}
	s := newScheduler(interval, []Section{
		{Name: "s1", Keys: []string{"a"}, Build: func(context.Context, *store.AnalyticsSnapshot, time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
			return docs()
		}},
		{Name: "s2", Keys: []string{"a"}, Build: func(context.Context, *store.AnalyticsSnapshot, time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
			e.clock.add(10 * time.Minute)
			return nil, errors.New("boom")
		}},
	}, base.d)
	newHarness(t, s)
	e.sess.publishBy = map[string]error{"s1": store.ErrAnalyticsPrecomputedInvalidated}
	if !cycle(t, s, e) {
		t.Fatal("no build started")
	}
	if want := []time.Time{t0.Add(10 * time.Minute)}; !sameTimes(e.recorded, want) {
		t.Fatalf("recorded %v, want %v", e.recorded, want)
	}
	s.mu.Lock()
	failures, invalidations := s.failures, s.invalidations
	s.mu.Unlock()
	if failures != 1 || invalidations != 1 {
		t.Fatalf("failures %d invalidations %d, want 1 and 1", failures, invalidations)
	}
	// s1 asked for t0+1m (invalidation), s2 for t0+10m+5m (failure backoff): the later wins.
	e.clock.set(t0.Add(15*time.Minute - time.Second))
	if cycle(t, s, e) {
		t.Fatal("Pass before the failure delay started a build")
	}
	e.clock.set(t0.Add(15 * time.Minute))
	if !cycle(t, s, e) {
		t.Fatal("Pass at the failure delay did not start a build")
	}
}

// A busy lock in a later section counts even when an earlier section failed: section 1 fails at t0
// (deadline t0+5m); section 2 observes the busy lock at t0+10m (deadline t0+11m), the later one.
func TestBusyLockInALaterSectionCountsAlongsideAnEarlierFailure(t *testing.T) {
	e, base := newEnv(t)
	d := base.d
	d.status = func(_ context.Context, section string, _ []string) (store.AnalyticsPrecomputeState, error) {
		e.statuses.Add(1)
		if section == "s2" {
			e.clock.add(10 * time.Minute)
		}
		return e.state, nil
	}
	var opens int
	d.open = func(context.Context) (session, bool, error) {
		opens++
		if opens == 1 {
			return e.sess, true, nil
		}
		return nil, false, nil
	}
	build := func(context.Context, *store.AnalyticsSnapshot, time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
		return nil, errors.New("boom")
	}
	s := newScheduler(interval, []Section{
		{Name: "s1", Keys: []string{"a"}, Build: build},
		{Name: "s2", Keys: []string{"a"}, Build: build},
	}, d)
	newHarness(t, s)
	if !cycle(t, s, e) {
		t.Fatal("no build started")
	}
	if want := []time.Time{t0}; opens != 2 || !sameTimes(e.recorded, want) {
		t.Fatalf("opens %d recorded %v, want 2 opens and the one failure of section 1 at %v", opens, e.recorded, want)
	}
	e.clock.set(t0.Add(11*time.Minute - time.Second))
	if cycle(t, s, e) {
		t.Fatal("Pass before the busy deadline (t0+10m+1m) started a build")
	}
	e.clock.set(t0.Add(11 * time.Minute))
	if !cycle(t, s, e) {
		t.Fatal("Pass at the busy deadline did not start a build")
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
	e.clock.add(5*time.Minute - time.Nanosecond)
	if cycle(t, s, e) {
		t.Fatal("no local backoff after an unresolved publish")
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

func TestSharedBackoffSkipsUntilFiveMinutes(t *testing.T) {
	e, s := newEnv(t)
	e.state = store.AnalyticsPrecomputeState{FailureCount: 1, LastFailureAt: t0}
	e.clock.set(t0.Add(5*time.Minute - time.Nanosecond))
	cycle(t, s, e)
	if e.opens != 0 || len(e.recorded) != 0 {
		t.Fatalf("opens %d recorded %v inside the shared backoff", e.opens, e.recorded)
	}
	// The local state now knows the shared deadline: no goroutine until it passes.
	if cycle(t, s, e) {
		t.Fatal("Pass inside the shared backoff started a goroutine")
	}
	e.clock.add(time.Nanosecond)
	cycle(t, s, e)
	if e.builds != 1 {
		t.Fatalf("builds = %d after the shared backoff", e.builds)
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

func TestPanicIsRecoveredAndRecorded(t *testing.T) {
	e, s := newEnv(t)
	logs := captureLogs(t)
	e.sess.panicIn = true
	cycle(t, s, e)
	if len(e.recorded) != 1 || e.sess.publishes != 0 {
		t.Fatalf("recorded %v publishes %d", e.recorded, e.sess.publishes)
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
	s.mu.Lock()
	next := s.nextAttempt
	s.mu.Unlock()
	if want := failAt.Add(failureBackoffBase); !next.Equal(want) {
		t.Fatalf("nextAttempt %v, want %v", next, want)
	}
	if e.recCtx != nil {
		t.Fatalf("recordFailure got a done context (%v): it must not inherit the build bound", e.recCtx)
	}
	if left := time.Until(e.recDl); left < 3*time.Second || left > recordFailureTimeout {
		t.Fatalf("recordFailure deadline %v away, want about %v", left, recordFailureTimeout)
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
