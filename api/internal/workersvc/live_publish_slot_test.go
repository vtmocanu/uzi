package workersvc

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Issue #4910 D3: AcquireLivePublishSlot is a pool of one per Service with an idempotent release.
// It waits up to the service's livePublishSlotWait (3 s by default) and returns early once its
// context is done.

func newSlotService(t *testing.T, wait time.Duration) *Service {
	t.Helper()
	svc := New(&fakeStore{}, newBox(t), testParams())
	svc.SetLivePublishSlotWait(wait)
	return svc
}

func TestLivePublishSlotDefaultWaitIsThreeSeconds(t *testing.T) {
	if got := New(&fakeStore{}, newBox(t), testParams()).livePublishSlotWait; got != 3*time.Second {
		t.Fatalf("default live slot wait = %v, want 3s", got)
	}
}

func TestLivePublishSlotIsAPoolOfOne(t *testing.T) {
	svc := newSlotService(t, 0)
	first, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the first acquire was refused")
	}
	if release, ok := svc.AcquireLivePublishSlot(context.Background()); ok {
		release()
		t.Fatal("a second acquire was admitted while the slot was held")
	}
	first()
	again, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the slot was not free after its release")
	}
	again()
}

// A second call of a release must not free a slot that another holder has since taken.
func TestLivePublishSlotReleaseIsIdempotent(t *testing.T) {
	svc := newSlotService(t, 0)
	first, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the first acquire was refused")
	}
	first()
	second, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the slot was not free after its release")
	}

	first() // a stale second release of the first holder
	if _, ok := svc.AcquireLivePublishSlot(context.Background()); ok {
		t.Fatal("a repeated release freed the slot the second holder still owns")
	}
	second()
}

// The slot is per Service: another Service's slot is its own.
func TestLivePublishSlotIsPerService(t *testing.T) {
	a, b := newSlotService(t, 0), newSlotService(t, 0)
	releaseA, ok := a.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("service a refused its first acquire")
	}
	defer releaseA()
	releaseB, ok := b.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("service b refused its first acquire while only service a held a slot")
	}
	releaseB()
}

func TestLivePublishSlotWaitsForARelease(t *testing.T) {
	svc := newSlotService(t, 5*time.Second)
	held, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the first acquire was refused")
	}
	freed := make(chan time.Time, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		freed <- time.Now()
		held()
	}()

	release, ok := svc.AcquireLivePublishSlot(context.Background())
	got := time.Now()
	if !ok {
		t.Fatal("a request that waited inside its window was refused")
	}
	defer release()
	if at := <-freed; got.Before(at) {
		t.Fatal("the slot was admitted before it was released")
	}
}

func TestLivePublishSlotRefusesAfterItsWait(t *testing.T) {
	const wait = 80 * time.Millisecond
	svc := newSlotService(t, wait)
	held, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the first acquire was refused")
	}
	defer held()

	start := time.Now()
	release, ok := svc.AcquireLivePublishSlot(context.Background())
	if ok {
		release()
		t.Fatal("a second acquire was admitted while the slot was held")
	}
	if waited := time.Since(start); waited < wait {
		t.Fatalf("refused after %v, before its %v wait elapsed", waited, wait)
	}
}

func TestLivePublishSlotReturnsEarlyWhenItsContextIsDone(t *testing.T) {
	svc := newSlotService(t, time.Minute)
	held, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the first acquire was refused")
	}
	defer held()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	release, ok := svc.AcquireLivePublishSlot(ctx)
	if ok {
		release()
		t.Fatal("a cancelled acquire was admitted while the slot was held")
	}
	if waited := time.Since(start); waited > 10*time.Second {
		t.Fatalf("the cancelled acquire waited %v of its minute", waited)
	}
}

// A context that is already done takes nothing, even from a free slot.
func TestLivePublishSlotDoneContextTakesNothing(t *testing.T) {
	svc := newSlotService(t, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if release, ok := svc.AcquireLivePublishSlot(ctx); ok {
		release()
		t.Fatal("an acquire with a done context was admitted")
	}
	release, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the slot was left taken by the refused acquire")
	}
	release()
}

// The live slot and the held/terminal pool are independent: one does not take the other's capacity.
func TestLivePublishSlotIsIndependentOfTheHeldPool(t *testing.T) {
	svc := newSlotService(t, 0)
	live, ok := svc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the live acquire was refused")
	}
	defer live()
	for i := 0; i < heldPublishMaxConcurrent; i++ {
		release, ok := svc.AcquireHeldPublishSlot(uuid.New())
		if !ok {
			t.Fatalf("held slot %d was refused while only the live slot was held", i+1)
		}
		defer release()
	}
}
