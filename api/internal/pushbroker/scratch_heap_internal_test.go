package pushbroker

// Heap red/green (issue #4910 D4). A 48 MiB incompressible snapshot that origin holds, run
// through a full Publish and through PrepareHeldPack, must not live on the heap: the peak growth of
// the live-object heap while the call runs stays below half the snapshot. On the in-memory store
// every fetched blob sits in the storer, so this test is red there and green on the disk store.
//
// The 48 MiB is split into 48 blobs of 1 MiB with no deltas between them, and that split carries
// weight: go-git's install parser stages each fetched object whole (with its delta base, and a
// cached copy of a base with children), so one blob of 24 MiB or more would fail this test on
// the disk store too. That per-object term is the plan's R1 and is measured in D5; this test pins
// only that the store no longer accumulates the snapshot.
//
// The weight is in what the broker FETCHES. The work branch origin holds carries the 48 MiB (the
// broker fetches it at depth 1), and the worker's pack is a small commit on top of it, so the
// worker's request body, which the caller holds in memory whatever the store is, adds nothing to
// the measurement. The Publish run goes all the way: it fetches and installs the snapshot, applies
// the worker pack, passes the ancestry checks, forwards the pack to origin and advances the
// checkpoint ref, so everything the scratch governs is inside the measured call. PrepareHeldPack
// runs to a prepared pack and is then closed.
//
// The test is written to run unchanged against a tree that predates the disk scratch: it needs
// only the fixture (pub_fixture_internal_test.go) and the public Publish and PrepareHeldPack
// surface, closes a prepared pack through an interface assertion (a tree without Close skips
// the call) and brings its own random-byte helper. A tester copies those files into an export of
// the base tree and expects a red.

import (
	"context"
	crand "crypto/rand"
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

	heapBranch     = "agent/issue-7"
	heapCheckpoint = "refs/uzi-checkpoints/" + heapBranch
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
// not yet marked free: the heap the snapshot would sit in.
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

// heapScenario is origin with a 48 MiB work branch and a declared tip: one small commit on top of
// it, with the worker's pack for that commit alone.
type heapScenario struct {
	f    *pubFix
	tip  string
	pack []byte
}

func newHeapScenario(t *testing.T) *heapScenario {
	t.Helper()
	f := newPubFix(t)
	// Random bytes do not compress, so have git store them rather than spend seconds deflating
	// 48 MiB in the work tree, in receive-pack and again in the upload-pack the broker fetches
	// from. The broker's own work is unchanged by it.
	f.git("config", "core.compression", "0")
	pubGit(t, "", "-C", f.bare, "config", "core.compression", "0")
	f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	f.git("checkout", "-b", heapBranch)
	files := make(map[string][]byte, heapTipBlobs)
	for i := range heapTipBlobs {
		files[fmt.Sprintf("blob-%02d.bin", i)] = heapRandBytes(t, heapTipBytes/heapTipBlobs)
	}
	heavy := f.commitFiles(files, "a 48 MiB incompressible snapshot")
	f.git("push", "origin", heavy+":refs/heads/"+heapBranch)
	tip := f.commit("small.txt", []byte("small\n"), "a small commit on top")
	pack := f.pack(tip, heavy)
	if len(pack) > 64<<10 {
		t.Fatalf("the worker pack is %d bytes; the weight must be in what origin holds, not in the worker's request", len(pack))
	}
	return &heapScenario{f: f, tip: tip, pack: pack}
}

func TestPublishKeepsTheTipOffTheHeap(t *testing.T) {
	built := time.Now()
	sc := newHeapScenario(t)
	t.Logf("fixture built in %s", time.Since(built).Round(time.Millisecond))
	var res Result
	var publishErr error
	start := time.Now()
	growth := peakHeapGrowth(func() {
		res, publishErr = Publish(context.Background(), Options{
			CloneURL: sc.f.url(), Branch: heapBranch, DefaultBranch: "main", DeclaredTip: sc.tip, Pack: sc.pack,
		})
	})
	t.Logf("Publish over a %d MiB fetched snapshot: peak live-heap growth %d MiB in %s", heapTipBytes>>20, growth>>20, time.Since(start).Round(time.Millisecond))
	if publishErr != nil || res.Disposition != PublishAdvanced {
		t.Errorf("Publish = %+v, %v; want an advanced publish, so the measured call includes the forward", res, publishErr)
	}
	if got := sc.f.originRef(heapCheckpoint); got != sc.tip {
		t.Errorf("origin checkpoint = %q, want the declared tip %s", got, sc.tip)
	}
	if growth >= heapTipBytes/2 {
		t.Fatalf("peak heap growth during Publish = %d MiB, want below half the snapshot (%d MiB): the fetched blobs are being held in memory",
			growth>>20, heapTipBytes/2>>20)
	}
}

func TestPrepareHeldPackKeepsTheTipOffTheHeap(t *testing.T) {
	built := time.Now()
	sc := newHeapScenario(t)
	t.Logf("fixture built in %s", time.Since(built).Round(time.Millisecond))
	var prepErr error
	start := time.Now()
	growth := peakHeapGrowth(func() {
		p, err := PrepareHeldPack(context.Background(), HeldPackOptions{
			CloneURL: sc.f.url(), RunID: uuid.New(), Generation: 1, Branch: heapBranch, DefaultBranch: "main",
			Tip: sc.tip, Pack: sc.pack,
		})
		prepErr = err
		if c, ok := any(p).(interface{ Close() }); ok {
			c.Close() // a tree without the disk scratch has nothing to close
		}
	})
	t.Logf("PrepareHeldPack over a %d MiB fetched snapshot: peak live-heap growth %d MiB in %s", heapTipBytes>>20, growth>>20, time.Since(start).Round(time.Millisecond))
	if prepErr != nil {
		t.Errorf("PrepareHeldPack: %v; want a prepared pack, so the measured call includes the apply and the tip lookup", prepErr)
	}
	if growth >= heapTipBytes/2 {
		t.Fatalf("peak heap growth during PrepareHeldPack = %d MiB, want below half the snapshot (%d MiB): the fetched blobs are being held in memory",
			growth>>20, heapTipBytes/2>>20)
	}
}
