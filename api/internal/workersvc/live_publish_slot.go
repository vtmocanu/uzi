package workersvc

import (
	"context"
	"sync"
	"time"
)

// The live checkpoint publish's upload slot (issue #4910). A live publish holds its whole pack in
// memory (the handler reads it with io.ReadAll, capped at 64 MiB) and then fetches, applies and
// pushes it, so concurrent live publishes add up in one api process. The live route therefore
// admits at most livePublishMaxConcurrent uploads at a time, and a request that finds the slot
// taken is answered as a benign busy skip by the handler (WorkerRunPublish) instead of being
// queued. The held and terminal routes keep their own, larger pool (heldPublishMaxConcurrent).
//
// The slot is per Service, not per worker or per run: it caps the process, not any one tenant's
// use of it, and it does not look at who owns the run. Fairness between runs behind the one slot is
// issue #3892.
const (
	// livePublishMaxConcurrent is the live checkpoint uploads in flight process-wide.
	livePublishMaxConcurrent = 1

	// livePublishSlotWaitDefault is how long a live publish waits for the slot before it is
	// answered busy. It is a small share of the agent's shutdown publish budget (see
	// terminalPublishLockRetryBudget), which also has to cover the agent's scan, the upload and the
	// push, and it rides inside the route's upload window (the handler's deadline note).
	livePublishSlotWaitDefault = 3 * time.Second
)

// AcquireLivePublishSlot reserves the live checkpoint upload slot, waiting up to
// livePublishSlotWait for it. It returns early, without the slot, once ctx is done or the wait
// elapses; ok is then false and release is nil. The handler calls it after validating the request
// and before reading the body, and defers release until PublishAttested has returned, so the slot
// covers the body read and the whole service call including its synchronous tail. ctx bounds only
// the wait: the client going away after admission does not release the slot, because release is
// the caller's to call once the service call it guards has returned.
//
// release is idempotent. A caller that was refused (ok false) must not call it.
func (s *Service) AcquireLivePublishSlot(ctx context.Context) (release func(), ok bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	select {
	case s.livePublishSlots <- struct{}{}:
		return s.livePublishRelease(), true
	default:
	}
	if s.livePublishSlotWait <= 0 {
		return nil, false
	}
	timer := time.NewTimer(s.livePublishSlotWait)
	defer timer.Stop()
	select {
	case s.livePublishSlots <- struct{}{}:
		return s.livePublishRelease(), true
	case <-timer.C:
	case <-ctx.Done():
	}
	return nil, false
}

// livePublishRelease is the idempotent release of one taken live slot.
func (s *Service) livePublishRelease() func() {
	var once sync.Once
	return func() { once.Do(func() { <-s.livePublishSlots }) }
}

// SetLivePublishSlotWait overrides how long AcquireLivePublishSlot waits for the slot (a test
// shrinks it to stay fast); a value of zero or less makes it a try-lock. Production keeps
// livePublishSlotWaitDefault. Configure it before serving requests.
func (s *Service) SetLivePublishSlotWait(d time.Duration) { s.livePublishSlotWait = d }
