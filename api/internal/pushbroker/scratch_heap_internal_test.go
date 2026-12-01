package pushbroker

// Heap red/green (issue #4910 D4). A 48 MiB incompressible tip, run through Publish and through
// PrepareHeldPack, must not live on the heap: the peak growth of the live-object heap while the
// call runs stays below half the tip. On the in-memory store the whole tip sits in the storer, so
// this test is red there and green on the disk store.
//
// The Publish run ends in a refusal at the ancestry check (the declared tip does not descend the
// checkpoint origin holds), so it covers everything the scratch governs: the budget scan, the
// fetch and its install, the apply of the worker pack and the pre-send checks. It deliberately
// does not forward the pack. The send is outside this change, and it copies the pack once more
// whatever the store is: go-git's HTTP receive-pack session buffers the whole request in a
// bytes.Buffer, and its file transport's context writer copies every Write, so a publish that
// reaches the wire peaks at roughly twice the pack on top of the pack itself (about 65 MiB of
// growth here, of which about 13 MiB is the apply).
//
// The test is written to run unchanged against a tree that predates the disk scratch: it needs
// only the fixture (pub_fixture_internal_test.go) and the public Publish and PrepareHeldPack
// surface, closes a prepared pack through an interface assertion (a tree without Close skips
// the call) and brings its own random-byte helper. A tester copies those files into an export of
// the base tree and expects a red.

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	heapTipBytes  = 48 << 20
	heapTipBlobs  = 48
	heapSampleGap = time.Millisecond
)

func heapRandBytes(t testing.TB, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := crand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// heapObjectsMetric is the memory occupied by live objects and by dead objects the collector has
// not yet marked free: the heap the tip would sit in.
const heapObjectsMetric = "/memory/classes/heap/objects:bytes"

func liveHeapBytes() uint64 {
	s := []metrics.Sample{{Name: heapObjectsMetric}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		panic("runtime/metrics does not provide " + heapObjectsMetric + " on this toolchain")
	}
	return s[0].Value.Uint64()
}

// peakHeapGrowth runs call and returns the largest growth of the live-object heap over its value
// just before the call, sampled every millisecond while it runs. The collector runs at GOGC=10
// for the measurement, so garbage the call produced does not pass for retention.
func peakHeapGrowth(call func()) uint64 {
	old := debug.SetGCPercent(10)
	defer debug.SetGCPercent(old)
	runtime.GC()
	baseline := liveHeapBytes()

	var peak atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			if v := liveHeapBytes(); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-stop:
				return
			case <-time.After(heapSampleGap):
			}
		}
	}()
	call()
	close(stop)
	wg.Wait()
	if p := peak.Load(); p > baseline {
		return p - baseline
	}
	return 0
}

type heapScenario struct {
	f         *pubFix
	base, tip string
	pack      []byte
}

func newHeapScenario(t *testing.T) *heapScenario {
	t.Helper()
	f := newPubFix(t)
	base := f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	// The checkpoint origin holds for the work branch is a commit the tip will not descend.
	f.git("checkout", "-b", "checkpoint-side")
	side := f.commit("side.txt", []byte("side\n"), "side")
	f.git("push", "origin", side+":refs/uzi-checkpoints/agent/issue-7")
	f.git("checkout", "-b", "agent/issue-7", base)
	files := make(map[string][]byte, heapTipBlobs)
	for i := range heapTipBlobs {
		files[fmt.Sprintf("blob-%02d.bin", i)] = heapRandBytes(t, heapTipBytes/heapTipBlobs)
	}
	tip := f.commitFiles(files, "a 48 MiB incompressible tip")
	pack := f.pack(tip, base)
	if len(pack) < heapTipBytes {
		t.Fatalf("the worker pack is %d bytes; an incompressible 48 MiB tip must not shrink below it", len(pack))
	}
	return &heapScenario{f: f, base: base, tip: tip, pack: pack}
}

func TestPublishKeepsTheTipOffTheHeap(t *testing.T) {
	sc := newHeapScenario(t)
	var publishErr error
	growth := peakHeapGrowth(func() {
		_, publishErr = Publish(context.Background(), Options{
			CloneURL: sc.f.url(), Branch: "agent/issue-7", DefaultBranch: "main", DeclaredTip: sc.tip, Pack: sc.pack,
		})
	})
	if !errors.Is(publishErr, ErrNotDescendant) {
		t.Fatalf("Publish = %v, want the ancestry refusal that ends the pre-send work without forwarding the pack", publishErr)
	}
	t.Logf("Publish of a %d MiB tip: peak live-heap growth %d MiB", heapTipBytes>>20, growth>>20)
	if growth >= heapTipBytes/2 {
		t.Fatalf("peak heap growth during Publish = %d MiB, want below half the tip (%d MiB): the tip is being held in memory",
			growth>>20, heapTipBytes/2>>20)
	}
}

func TestPrepareHeldPackKeepsTheTipOffTheHeap(t *testing.T) {
	sc := newHeapScenario(t)
	var prepErr error
	growth := peakHeapGrowth(func() {
		p, err := PrepareHeldPack(context.Background(), HeldPackOptions{
			CloneURL: sc.f.url(), RunID: uuid.New(), Generation: 1, Branch: "agent/issue-7", DefaultBranch: "main",
			Tip: sc.tip, Pack: sc.pack,
		})
		prepErr = err
		if c, ok := any(p).(interface{ Close() }); ok {
			c.Close() // a tree without the disk scratch has nothing to close
		}
	})
	if prepErr != nil {
		t.Fatalf("PrepareHeldPack: %v", prepErr)
	}
	t.Logf("PrepareHeldPack of a %d MiB tip: peak live-heap growth %d MiB", heapTipBytes>>20, growth>>20)
	if growth >= heapTipBytes/2 {
		t.Fatalf("peak heap growth during PrepareHeldPack = %d MiB, want below half the tip (%d MiB): the tip is being held in memory",
			growth>>20, heapTipBytes/2>>20)
	}
}
