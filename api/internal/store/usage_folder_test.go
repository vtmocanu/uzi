package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4700 M2: UsageFolder.Notify and Wait, no database (Materialize is injected).

type foldCall struct {
	ids []uuid.UUID
	n   int64
	err error
}

func recvFold(t *testing.T, ch <-chan foldCall) foldCall {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for onFolded")
		return foldCall{}
	}
}

func TestUsageFolderNotifyIgnoresNonTerminal(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	f := store.NewUsageFolder(nil, store.UsageFolderOptions{
		Materialize: func(context.Context, []uuid.UUID) (int64, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return 1, nil
		},
	})
	for _, st := range []string{"queued", "running", "awaiting_approval", "paused", ""} {
		f.Notify(uuid.New(), st)
	}
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("non-terminal notifications materialized %d times, want 0", calls)
	}
}

func TestUsageFolderNotifyKicksTerminalAndReportsOutcome(t *testing.T) {
	for _, st := range []string{"completed", "failed", "cancelled"} {
		t.Run(st, func(t *testing.T) {
			got := make(chan foldCall, 1)
			var seen []uuid.UUID
			f := store.NewUsageFolder(nil, store.UsageFolderOptions{
				Materialize: func(_ context.Context, ids []uuid.UUID) (int64, error) {
					seen = ids
					return 1, nil
				},
				OnFolded: func(id uuid.UUID, n int64, err error) { got <- foldCall{ids: []uuid.UUID{id}, n: n, err: err} },
			})
			id := uuid.New()
			f.Notify(id, st)
			c := recvFold(t, got)
			if len(c.ids) != 1 || c.ids[0] != id || c.n != 1 || c.err != nil {
				t.Fatalf("onFolded = %+v, want run %s n=1 err=nil", c, id)
			}
			if err := f.Wait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(seen) != 1 || seen[0] != id {
				t.Fatalf("materialized %v, want just [%s]", seen, id)
			}
		})
	}
}

func TestUsageFolderNotifySlotCapDropsThirdKick(t *testing.T) {
	release := make(chan struct{})
	started := make(chan uuid.UUID, 8)
	f := store.NewUsageFolder(nil, store.UsageFolderOptions{
		// Two kicks hold a slot each; the semaphore serialises the actual materialization, so
		// the second kick's goroutine waits on it and still occupies its slot.
		Materialize: func(_ context.Context, ids []uuid.UUID) (int64, error) {
			started <- ids[0]
			<-release
			return 1, nil
		},
	})
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	f.Notify(a, "completed")
	f.Notify(b, "completed")
	f.Notify(c, "completed") // third concurrent kick: no slot, dropped
	if got := recvFoldID(t, started); got != a && got != b {
		t.Fatalf("first materialization was %s, want one of the two accepted kicks", got)
	}
	close(release)
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(started)
	seen := map[uuid.UUID]bool{}
	for id := range started {
		seen[id] = true
	}
	if seen[c] {
		t.Fatal("the dropped third kick was materialized")
	}
}

func recvFoldID(t *testing.T, ch <-chan uuid.UUID) uuid.UUID {
	t.Helper()
	select {
	case id := <-ch:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a materialization")
		return uuid.Nil
	}
}

func TestUsageFolderSlotsFreeAfterKickFinishes(t *testing.T) {
	got := make(chan foldCall, 8)
	f := store.NewUsageFolder(nil, store.UsageFolderOptions{
		Materialize: func(context.Context, []uuid.UUID) (int64, error) { return 1, nil },
		OnFolded:    func(id uuid.UUID, n int64, err error) { got <- foldCall{ids: []uuid.UUID{id}} },
	})
	// onFolded runs just before the kick's slot is released, so a notify straight after it may
	// still be dropped; retry (bounded) until a kick is accepted. More than MaxKicks (2)
	// accepted kicks in a row proves slots are returned.
	for i := 0; i < 5; i++ {
		deadline := time.Now().Add(5 * time.Second)
		for accepted := false; !accepted; {
			if time.Now().After(deadline) {
				t.Fatalf("kick %d never accepted: slots are not released", i)
			}
			f.Notify(uuid.New(), "completed")
			select {
			case <-got:
				accepted = true
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
}

func TestUsageFolderWaitStopsNewKicksAndIsBoundedByCtx(t *testing.T) {
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	calls := 0
	var mu sync.Mutex
	f := store.NewUsageFolder(nil, store.UsageFolderOptions{
		Materialize: func(ctx context.Context, _ []uuid.UUID) (int64, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			entered <- struct{}{}
			select {
			case <-block:
			case <-ctx.Done():
			}
			return 0, ctx.Err()
		},
	})
	f.Notify(uuid.New(), "completed")
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("materialize never started after Notify")
	}
	wctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := f.Wait(wctx)
	if err == nil {
		t.Fatal("Wait returned nil while a kick was blocked")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("Wait took %v, want it bounded by its ctx", time.Since(start))
	}
	// Wait cancelled the stuck kick and closed the folder: nothing starts afterwards.
	f.Notify(uuid.New(), "completed")
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("materialize calls = %d, want 1 (no kick after Wait)", calls)
	}
}

// cancelAfterFirstErrCtx is a context that is live for its first Err() call and cancelled after
// it, with a far deadline. It drives materialize down the path where the semaphore is acquired
// while ctx is already cancelled (the blocking select can pick the slot when it frees as ctx
// ends): materialize's entry check sees a live ctx, the post-acquire check a cancelled one.
type cancelAfterFirstErrCtx struct {
	context.Context
	calls atomic.Int32
	dl    time.Time
}

func (c *cancelAfterFirstErrCtx) Deadline() (time.Time, bool) { return c.dl, true }
func (c *cancelAfterFirstErrCtx) Done() <-chan struct{}       { return nil }
func (c *cancelAfterFirstErrCtx) Err() error {
	if c.calls.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

// A materializer call that wins the semaphore with ctx already cancelled never attempts the run:
// it is classed busy, so the run stays queued instead of being skipped for the TTL (a cancel
// leaves the far deadline in place, so a budget read would wrongly report a full budget).
func TestUsageFolderCancelledAfterAcquireStaysQueued(t *testing.T) {
	var calls atomic.Int32
	f := store.NewUsageFolder(nil, store.UsageFolderOptions{
		LaneTimeout: 30 * time.Second,
		Materialize: func(ctx context.Context, _ []uuid.UUID) (int64, error) {
			calls.Add(1)
			return 0, ctx.Err()
		},
	})
	id := uuid.New()
	ctx := &cancelAfterFirstErrCtx{Context: context.Background(), dl: time.Now().Add(time.Hour)}
	pending, err := f.RetryPendingForTest(ctx, []uuid.UUID{id})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("retryPending err = %v, want context.Canceled", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("Materialize called %d times on a cancelled ctx, want 0", n)
	}
	if len(pending) != 1 || pending[0] != id {
		t.Fatalf("pending after the cancelled acquire = %v, want [%s] still queued", pending, id)
	}
	if s := f.SkippedForTest(); len(s) != 0 {
		t.Fatalf("skipped = %v, want none: the run was never attempted", s)
	}
	if n := f.MaterializerSlotsHeldForTest(); n != 0 {
		t.Fatalf("%d materializer slots still held, want 0", n)
	}
}

// A retry that reached the materializer but ran out of time with less than half a lane left is
// kept (it is not its own fault), and the error names the lane deadline, not the materializer's
// own error: a materializer error that does not wrap the ctx error must not hide it.
func TestUsageFolderRetryDeadlineKeepsRunAndNamesLaneDeadline(t *testing.T) {
	errSentinel := errors.New("materializer sentinel")
	const lane = time.Second
	f := store.NewUsageFolder(nil, store.UsageFolderOptions{
		LaneTimeout: lane,
		Materialize: func(ctx context.Context, _ []uuid.UUID) (int64, error) {
			<-ctx.Done()
			return 0, errSentinel
		},
	})
	store.SetBudgetHookForTest(f, func(_ context.Context, site string) time.Duration {
		if site == "retry" {
			return lane/2 - time.Millisecond // just under half a lane once the slot was acquired
		}
		return lane
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	id := uuid.New()
	pending, err := f.RetryPendingForTest(ctx, []uuid.UUID{id})
	if len(pending) != 1 || pending[0] != id {
		t.Fatalf("pending = %v, want [%s] kept", pending, id)
	}
	if s := f.SkippedForTest(); len(s) != 0 {
		t.Fatalf("skipped = %v, want none: it had under half a lane budget", s)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want it to wrap the lane's context.DeadlineExceeded", err)
	}
	if err == nil || !strings.Contains(err.Error(), "materializer sentinel") {
		t.Fatalf("err = %v, want it to mention the materializer's own error", err)
	}
	if errors.Is(err, errSentinel) {
		t.Fatalf("err = %v wraps the materializer's error: only the ctx cause may be the %%w target", err)
	}
}
