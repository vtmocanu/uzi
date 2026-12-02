package workersvc

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recordingRunner is a Service.background seam that only records what it was handed, so a test
// controls when (and whether) each job runs.
type recordingRunner struct {
	mu   sync.Mutex
	jobs []func()
}

func (r *recordingRunner) dispatch(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = append(r.jobs, fn)
}

func (r *recordingRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.jobs)
}

func (r *recordingRunner) runAll() {
	r.mu.Lock()
	jobs := r.jobs
	r.jobs = nil
	r.mu.Unlock()
	for _, j := range jobs {
		j()
	}
}

func TestAfterResponseJobsWaitForTheFlush(t *testing.T) {
	rr := &recordingRunner{}
	s := &Service{background: rr.dispatch}
	ctx, flush := WithAfterResponse(context.Background())

	var order []string
	s.afterResponse(ctx, func() { order = append(order, "first") })
	s.afterResponse(ctx, func() { order = append(order, "second") })
	if rr.count() != 0 {
		t.Fatalf("%d job(s) dispatched before the flush, want 0", rr.count())
	}

	flush()
	if rr.count() != 2 {
		t.Fatalf("%d job(s) dispatched by the flush, want 2", rr.count())
	}
	if len(order) != 0 {
		t.Fatalf("the flush ran the jobs itself (%v); it must only hand them to the background seam", order)
	}
	rr.runAll()
	if len(order) != 2 || order[0] != "first" || order[1] != "second" {
		t.Fatalf("jobs ran in order %v, want [first second]", order)
	}
}

func TestAfterResponseFlushIsIdempotent(t *testing.T) {
	rr := &recordingRunner{}
	s := &Service{background: rr.dispatch}
	ctx, flush := WithAfterResponse(context.Background())
	s.afterResponse(ctx, func() {})
	flush()
	flush()
	flush()
	if rr.count() != 1 {
		t.Fatalf("%d dispatches after three flushes, want exactly 1", rr.count())
	}
}

func TestAfterResponseAppendAfterCloseDispatchesImmediately(t *testing.T) {
	rr := &recordingRunner{}
	s := &Service{background: rr.dispatch}
	ctx, flush := WithAfterResponse(context.Background())
	flush()
	s.afterResponse(ctx, func() {})
	if rr.count() != 1 {
		t.Fatalf("a job appended after the close was not dispatched at once: %d dispatched", rr.count())
	}
}

func TestAfterResponseWithoutQueueDispatchesImmediately(t *testing.T) {
	rr := &recordingRunner{}
	s := &Service{background: rr.dispatch}
	s.afterResponse(context.Background(), func() {})
	if rr.count() != 1 {
		t.Fatalf("a job with no queue in its context was not dispatched at once: %d dispatched", rr.count())
	}
}

func TestAfterResponseNilBackgroundRunsNothingAndDoesNotPanic(t *testing.T) {
	s := &Service{}
	var ran atomic.Int32
	job := func() { ran.Add(1) }

	s.afterResponse(context.Background(), job)
	ctx, flush := WithAfterResponse(context.Background())
	s.afterResponse(ctx, job)
	flush()
	s.afterResponse(ctx, job)
	flush()
	if ran.Load() != 0 {
		t.Fatalf("a service with no background dispatcher ran %d job(s), want 0", ran.Load())
	}
}

func TestAfterResponseReentrantAppendDuringFlushDoesNotDeadlock(t *testing.T) {
	// A synchronous background runs each job inside the flush. A job that enqueues another sees the
	// queue already closed and dispatches it at once, and the flush holds no lock while it runs.
	var order []string
	s := &Service{background: func(fn func()) { fn() }}
	ctx, flush := WithAfterResponse(context.Background())
	s.afterResponse(ctx, func() {
		order = append(order, "outer")
		s.afterResponse(ctx, func() { order = append(order, "inner") })
	})

	done := make(chan struct{})
	go func() {
		flush()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("flush deadlocked on a job that enqueued another")
	}
	if len(order) != 2 || order[0] != "outer" || order[1] != "inner" {
		t.Fatalf("order = %v, want [outer inner]", order)
	}
}

func TestAfterResponseDispatchesThroughTheEnqueuingService(t *testing.T) {
	a, b := &recordingRunner{}, &recordingRunner{}
	sa, sb := &Service{background: a.dispatch}, &Service{background: b.dispatch}
	ctx, flush := WithAfterResponse(context.Background())
	sa.afterResponse(ctx, func() {})
	sb.afterResponse(ctx, func() {})
	sb.afterResponse(ctx, func() {})
	flush()
	if a.count() != 1 || b.count() != 2 {
		t.Fatalf("service a got %d job(s), b got %d; want 1 and 2", a.count(), b.count())
	}
}

func TestAfterResponseConcurrentAppendAndFlushDispatchEachJobOnce(t *testing.T) {
	s := &Service{background: func(fn func()) { fn() }}
	ctx, flush := WithAfterResponse(context.Background())

	const n = 64
	var ran [n + 2]atomic.Int32
	appendJob := func(id int) {
		s.afterResponse(ctx, func() { ran[id].Add(1) })
	}
	appendJob(0)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			appendJob(i)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		flush()
		flush()
	}()
	close(start)
	wg.Wait()
	appendJob(n + 1)
	flush()
	for id := range ran {
		if count := ran[id].Load(); count != 1 {
			t.Errorf("job %d ran %d time(s), want exactly once", id, count)
		}
	}
}
