package pushbroker

// The charge covers the allocation (issue #4910 D4), asserted where it can fail. A phase hook
// sees the request at the end of every phase, once before its reconciliation and once after:
//
//	(i)  before: the charge is at least the allocation of the request directory's REGULAR files.
//	     Only the reservations (a measured unit per creation, every chunk of every write) can
//	     have put it there. Directory growth is left out, because covering it is the margin's job.
//	(ii) after: the charge is at least the whole walked allocation, directories included.
//
// The scenarios are real publishes against an origin, with partial failures injected at the
// scratch's seams, plus a 50,000-object worker pack. Each named mutation turns one assertion red:
//
//	drop the per-creation unit        -> (i)   (the many small loose objects)
//	drop the chunk reservation        -> (i)   (the pack and the large blobs)
//	skip the reconcile on an error exit -> (ii) (TestReconcileRunsOnErrorExitsToo)

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1" //nolint:gosec // G505: SHA-1 is the git pack trailer, not a security primitive.
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// chargeProbe is the phase hook that makes the two assertions.
type chargeProbe struct {
	t      *testing.T
	phases map[string]int
}

func newChargeProbe(t *testing.T, s *Scratch) *chargeProbe {
	t.Helper()
	p := &chargeProbe{t: t, phases: map[string]int{}}
	s.setPhaseHook(p.hook)
	t.Cleanup(func() { s.setPhaseHook(nil) })
	return p
}

func (p *chargeProbe) hook(r *scratchRequest, phase string, after bool) {
	p.t.Helper()
	charged := r.charged()
	if !after {
		p.phases[phase+" before"]++
		walked, err := r.walked(true)
		if err != nil {
			p.t.Errorf("walk of the regular files before the %s phase reconciles: %v", phase, err)
			return
		}
		if charged < walked {
			p.t.Errorf("(i) before the %s phase reconciles the charge is %d, below the %d bytes its regular files allocate", phase, charged, walked)
		}
		return
	}
	p.phases[phase+" after"]++
	walked, err := r.walked(false)
	if err != nil {
		p.t.Errorf("walk after the %s phase: %v", phase, err)
		return
	}
	if charged < walked {
		p.t.Errorf("(ii) after the %s phase the charge is %d, below the %d bytes the request directory allocates", phase, charged, walked)
	}
}

func (p *chargeProbe) requirePhases(phases ...string) {
	p.t.Helper()
	for _, ph := range phases {
		if p.phases[ph+" before"] == 0 || p.phases[ph+" after"] == 0 {
			p.t.Errorf("phase %q did not end with both probes (%v): the assertions were not exercised", ph, p.phases)
		}
	}
}

type accountingScenario struct {
	f         *pubFix
	base, tip string
	pack      []byte
}

// newAccountingScenario is an origin whose main holds 300 small files and a 1.5 MiB blob, and a
// worker pack of 1,500 small files and a 2 MiB blob on top of it: many small creations, and
// writes that span several 1 MiB chunks.
func newAccountingScenario(t *testing.T) *accountingScenario {
	t.Helper()
	f := newPubFix(t)
	files := map[string][]byte{"blob-a.bin": randBytes(t, 1<<20+512<<10)}
	for i := range 300 {
		files[fmt.Sprintf("src/d%02d/f%03d.txt", i%20, i)] = fmt.Appendf(nil, "file %d\n", i)
	}
	base := f.commitFiles(files, "base")
	f.pushMain()
	f.git("checkout", "-b", "agent/issue-5")
	work := map[string][]byte{"blob-b.bin": randBytes(t, 2<<20)}
	for i := range 1500 {
		work[fmt.Sprintf("gen/g%02d/w%04d.txt", i%30, i)] = fmt.Appendf(nil, "work %d\n", i)
	}
	tip := f.commitFiles(work, "work")
	return &accountingScenario{f: f, base: base, tip: tip, pack: f.pack(tip, base)}
}

func (sc *accountingScenario) opts(url string, s *Scratch) Options {
	return Options{CloneURL: url, Branch: "agent/issue-5", DefaultBranch: "main", DeclaredTip: sc.tip, Pack: sc.pack, Scratch: s}
}

func TestChargeCoversAllocationThroughPartialFailures(t *testing.T) {
	// failNth fails the nth operation op of any file whose name has prefix.
	failNth := func(s *Scratch, op, prefix string, n int64, errno syscall.Errno) {
		var seen atomic.Int64
		s.setFaultHook(func(gotOp, name string) error {
			if gotOp == op && strings.HasPrefix(name, prefix) && seen.Add(1) == n {
				return pathErr(op, name, errno)
			}
			return nil
		})
	}
	cases := []struct {
		name   string
		mutate func(c *ScratchConfig)
		// arm injects the failure and returns the context the publish runs under.
		arm    func(s *Scratch, probe *chargeProbe) (context.Context, context.CancelFunc)
		check  func(t *testing.T, res Result, err error)
		phases []string
	}{
		{
			name:   "no failure",
			check:  func(t *testing.T, res Result, err error) { requireNoErr(t, err); requireAdvanced(t, res) },
			phases: []string{"fetch", "apply"},
		},
		{
			name: "a write error in the middle of the fetched pack",
			arm: func(s *Scratch, _ *chargeProbe) (context.Context, context.CancelFunc) {
				failNth(s, "write", "objects/pack/tmp_pack_", 3, syscall.EIO)
				return context.WithCancel(context.Background())
			},
			check:  func(t *testing.T, _ Result, err error) { requireIs(t, err, ErrScratchIO) },
			phases: []string{"fetch"},
		},
		{
			name: "ENOSPC in the middle of the fetched pack",
			arm: func(s *Scratch, _ *chargeProbe) (context.Context, context.CancelFunc) {
				failNth(s, "write", "objects/pack/tmp_pack_", 2, syscall.ENOSPC)
				return context.WithCancel(context.Background())
			},
			check:  func(t *testing.T, _ Result, err error) { requireIs(t, err, ErrScratchExhausted) },
			phases: []string{"fetch"},
		},
		{
			name:   "a request budget refusal while the worker pack applies",
			mutate: func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 64<<20, 3<<20 },
			check:  func(t *testing.T, _ Result, err error) { requireIs(t, err, ErrScratchRequestBudget) },
			phases: []string{"fetch", "apply"},
		},
		{
			name: "a cancelled fetch",
			arm: func(s *Scratch, _ *chargeProbe) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				s.setBackwardSeekHook(cancel)
				return ctx, cancel
			},
			check:  func(t *testing.T, _ Result, err error) { requireIs(t, err, context.Canceled) },
			phases: []string{"fetch"},
		},
		{
			name: "an interrupted apply",
			arm: func(s *Scratch, probe *chargeProbe) (context.Context, context.CancelFunc) {
				// The faults start when the fetch has ended: the 200th loose object's temporary file fails.
				s.setPhaseHook(func(r *scratchRequest, phase string, after bool) {
					probe.hook(r, phase, after)
					if phase == "fetch" && after {
						failNth(s, "openfile", "objects/pack/tmp_obj_", 200, syscall.EIO)
					}
				})
				return context.WithCancel(context.Background())
			},
			check:  func(t *testing.T, _ Result, err error) { requireIs(t, err, ErrScratchIO) },
			phases: []string{"fetch", "apply"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := newAccountingScenario(t)
			mutate := tc.mutate
			if mutate == nil {
				mutate = func(*ScratchConfig) {}
			}
			s := newTestScratch(t, mutate)
			origin := sc.f.serveHTTP(nil)
			probe := newChargeProbe(t, s)
			ctx, cancel := context.WithCancel(context.Background())
			if tc.arm != nil {
				ctx, cancel = tc.arm(s, probe)
			}
			defer cancel()
			res, err := Publish(ctx, sc.opts(origin.url(sc.f), s))
			tc.check(t, res, err)
			probe.requirePhases(tc.phases...)
			requireReleased(t, s)
		})
	}
}

func requireNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
}

func requireAdvanced(t *testing.T, res Result) {
	t.Helper()
	if res.Disposition != PublishAdvanced {
		t.Fatalf("Publish = %+v, want an advanced publish", res)
	}
}

func requireIs(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want errors.Is %v", err, want)
	}
}

// bulkBlobPack is a pack of n distinct tiny blobs, built with one reused zlib writer (the
// per-object helpers of the budget tests allocate a writer per object, which is far too slow for
// 50,000 objects under the race detector).
func bulkBlobPack(t testing.TB, n int) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("PACK")
	_ = binary.Write(&buf, binary.BigEndian, uint32(2))
	_ = binary.Write(&buf, binary.BigEndian, uint32(n)) //nolint:gosec // n is the object ceiling.
	zw, err := zlib.NewWriterLevel(io.Discard, zlib.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	var obj bytes.Buffer
	for i := range n {
		content := fmt.Appendf(nil, "blob %d of the object-ceiling pack\n", i)
		buf.Write(packObjHeader(3, uint64(len(content))))
		obj.Reset()
		zw.Reset(&obj)
		if _, err := zw.Write(content); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		buf.Write(obj.Bytes())
	}
	sum := sha1.Sum(buf.Bytes()) //nolint:gosec // G401: the pack trailer is SHA-1 by format.
	buf.Write(sum[:])
	return buf.Bytes()
}

// A 50,000-object worker pack (the object ceiling) applies as 50,000 loose objects: every one a
// creation, every one a unit. The charge stays above the allocation, and stays within the
// request's budget.
func TestChargeCoversA50kObjectWorkerPack(t *testing.T) {
	const n = maxPackObjects
	pack := bulkBlobPack(t, n)

	s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 1<<30, 512<<20 })
	probe := newChargeProbe(t, s)
	g := newStoreRig(t, s, "file:///nonexistent")
	started := time.Now()
	if err := applyWorkerPack(g.req, g.store, pack); err != nil {
		t.Fatalf("applyWorkerPack: %v", err)
	}
	t.Logf("applying %d objects took %v (this includes the probe's four walks)", n, time.Since(started))
	probe.requirePhases("apply")
	charged := g.req.charged()
	walked, err := g.req.walked(false)
	if err != nil {
		t.Fatal(err)
	}
	if charged < walked || charged > 512<<20 {
		t.Fatalf("charge %d, walked %d, request budget %d", charged, walked, int64(512<<20))
	}
	if min := int64(n) * g.s.unit; charged < min {
		t.Fatalf("charge %d is below one unit per object (%d)", charged, min)
	}
	released := time.Now()
	g.req.release()
	t.Logf("releasing took %v", time.Since(released))
	requireReleased(t, s)
}

// Reconciliation runs on error exits too: allocation the counter never saw (here written through
// the raw directory) is picked up when the phase fails, so the request is charged for what it
// holds while its cleanup is still pending.
func TestReconcileRunsOnErrorExitsToo(t *testing.T) {
	underCount := func(t *testing.T, g *storeRig) int64 {
		t.Helper()
		const raw = 3 << 20
		if err := os.WriteFile(filepath.Join(g.dir(), "written-around-the-counter.bin"), randBytes(t, raw), 0o600); err != nil {
			t.Fatal(err)
		}
		walked, err := g.req.walked(false)
		if err != nil {
			t.Fatal(err)
		}
		if g.req.charged() >= walked {
			t.Fatalf("the setup must leave the charge (%d) below the allocation (%d)", g.req.charged(), walked)
		}
		return walked
	}

	t.Run("the apply phase", func(t *testing.T) {
		s := newTestScratch(t)
		g := newStoreRig(t, s, "file:///nonexistent")
		underCount(t, g)
		err := applyWorkerPack(g.req, g.store, []byte("this is not a pack, so the phase takes its error exit"))
		if err == nil {
			t.Fatal("applyWorkerPack accepted garbage")
		}
		walked, werr := g.req.walked(false)
		if werr != nil {
			t.Fatal(werr)
		}
		if got := g.req.charged(); got < walked {
			t.Fatalf("(ii) after an error exit of the apply phase the charge is %d, below the %d bytes allocated", got, walked)
		}
		g.req.release()
		requireReleased(t, s)
	})

	t.Run("the fetch phase", func(t *testing.T) {
		s := newTestScratch(t)
		missing := "file://" + filepath.Join(t.TempDir(), "no-such-origin.git")
		g := newStoreRig(t, s, missing)
		underCount(t, g)
		if _, err := g.fetchMain(context.Background()); err == nil {
			t.Fatal("a fetch from a missing origin succeeded")
		}
		walked, werr := g.req.walked(false)
		if werr != nil {
			t.Fatal(werr)
		}
		if got := g.req.charged(); got < walked {
			t.Fatalf("(ii) after an error exit of the fetch phase the charge is %d, below the %d bytes allocated", got, walked)
		}
		g.req.release()
		requireReleased(t, s)
	})
}

// The fetch report carries the charge the request holds once the phase is reconciled.
func TestFetchReportCarriesTheReconciledCharge(t *testing.T) {
	sc := newAccountingScenario(t)
	s := newTestScratch(t)
	origin := sc.f.serveHTTP(nil)
	var afterFetch, reported int64
	s.setPhaseHook(func(r *scratchRequest, phase string, after bool) {
		if phase == "fetch" && after {
			afterFetch = r.charged()
		}
	})
	o := sc.opts(origin.url(sc.f), s)
	o.OnFetched = func(rep FetchReport) { reported = rep.ScratchBytes }
	if _, err := Publish(context.Background(), o); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if reported == 0 || reported != afterFetch {
		t.Fatalf("ScratchBytes = %d, the charge after the fetch's reconciliation = %d; they must be the same figure", reported, afterFetch)
	}
	if reported < 1<<20 {
		t.Fatalf("ScratchBytes = %d; a fetch of a 1.5 MiB blob holds at least its pack", reported)
	}
	requireReleased(t, s)
}
