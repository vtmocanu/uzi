package workersvc

import (
	"context"
	"log/slog"
	"sync"
)

// afterResponseQueue holds best-effort jobs a request enqueued for AFTER its response was written
// (issue #4918). The handler opens one with WithAfterResponse and defers the returned flush, so a
// job runs only once the handler returned and never delays or reshapes the response it follows.
// Each job carries the dispatch method of the service that enqueued it, which is why the flush
// needs no service handle: the job reaches the same background seam an immediate dispatch uses.
type afterResponseQueue struct {
	mu     sync.Mutex
	closed bool
	jobs   []afterResponseJob
}

type afterResponseJob struct {
	run      func()
	dispatch func(func())
}

type afterResponseKey struct{}

// WithAfterResponse returns ctx carrying a request-scoped after-response queue and its flush.
// The flush closes the queue and hands each queued job to the dispatcher of the service that
// enqueued it, outside the queue lock and in enqueue order. It is idempotent, and a job enqueued
// after it closed the queue is dispatched at once instead, so a late append is never lost. The
// service may enqueue only through Service.afterResponse, which falls back to an immediate
// dispatch when ctx carries no queue.
func WithAfterResponse(ctx context.Context) (context.Context, func()) {
	q := &afterResponseQueue{}
	return context.WithValue(ctx, afterResponseKey{}, q), q.flush
}

// flush is the idempotent close-and-dispatch of WithAfterResponse.
func (q *afterResponseQueue) flush() {
	q.mu.Lock()
	q.closed = true
	jobs := q.jobs
	q.jobs = nil
	q.mu.Unlock()
	for _, j := range jobs {
		j.dispatch(j.run)
	}
}

// append queues the job and reports true while the queue is open.
func (q *afterResponseQueue) append(j afterResponseJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	q.jobs = append(q.jobs, j)
	return true
}

// afterResponse runs job after the request's response was written when ctx carries a queue from
// WithAfterResponse, else dispatches it immediately through the service's background seam.
func (s *Service) afterResponse(ctx context.Context, job func()) {
	j := afterResponseJob{run: job, dispatch: s.dispatchBackground}
	if q, ok := ctx.Value(afterResponseKey{}).(*afterResponseQueue); ok && q != nil && q.append(j) {
		return
	}
	j.dispatch(j.run)
}

// dispatchBackground hands fn to the service's background seam. A service without one runs
// nothing: the jobs it carries are best-effort diagnostics, so the loss is logged, not escalated.
func (s *Service) dispatchBackground(fn func()) {
	if s.background == nil {
		slog.Warn("workersvc: after-response job not run: no background dispatcher")
		return
	}
	s.background(fn)
}
