package pushbroker

// Budget refusals, begin-failure classes, the settle rule and Close (issue #4910 D4).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
)

// bigBaseScenario is an origin whose main carries a random 2 MiB blob, so a depth-1 fetch of main
// needs about 2 MiB of scratch, and a work branch that was never pushed with a small tip whose
// pack is tiny. Its tests stop reading a pack that is far larger than a pipe buffer, so they run
// over HTTP: go-git's file transport waits for the git subprocess to exit when the session closes,
// and that subprocess is blocked writing to a pipe nobody reads any more.
type bigBaseScenario struct {
	f         *pubFix
	base, tip string
	pack      []byte
}

func newBigBaseScenario(t *testing.T) *bigBaseScenario {
	t.Helper()
	f := newPubFix(t)
	base := f.commitFiles(map[string][]byte{"big.bin": randBytes(t, 2<<20)}, "base")
	f.pushMain()
	f.git("checkout", "-b", "agent/issue-9")
	tip := f.commit("small.txt", []byte("small\n"), "work")
	return &bigBaseScenario{f: f, base: base, tip: tip, pack: f.pack(tip, base)}
}

func (sc *bigBaseScenario) opts(url string, s *Scratch) Options {
	return Options{CloneURL: url, Branch: "agent/issue-9", DefaultBranch: "main", DeclaredTip: sc.tip, Pack: sc.pack, Scratch: s}
}

func TestPublishRefusesAnOverBudgetRequestWithoutSending(t *testing.T) {
	sc := newBigBaseScenario(t)
	s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 64<<20, 512<<10 })
	origin := sc.f.serveHTTP(nil)
	res, err := Publish(context.Background(), sc.opts(origin.url(sc.f), s))
	if !errors.Is(err, ErrScratchRequestBudget) || errors.Is(err, ErrScratchExhausted) || res != (Result{}) {
		t.Fatalf("Publish = %+v, %v; want the zero result and ErrScratchRequestBudget (not the total's)", res, err)
	}
	if got := origin.recvPOSTs.Load(); got != 0 {
		t.Fatalf("receive-pack was invoked %d time(s) after a budget refusal", got)
	}
	if got := sc.f.originRef("refs/uzi-checkpoints/agent/issue-9"); got != "" {
		t.Fatalf("origin checkpoint = %q after a refusal", got)
	}
	requireReleased(t, s)
}

func TestPublishRefusesWhenTheProcessTotalIsSpent(t *testing.T) {
	sc := newBigBaseScenario(t)
	s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 3<<20, 3<<20 })
	other := mustBegin(t, s)
	if err := other.reserve(2<<20 + 512<<10); err != nil {
		t.Fatalf("a request that holds most of the total: %v", err)
	}
	origin := sc.f.serveHTTP(nil)
	_, err := Publish(context.Background(), sc.opts(origin.url(sc.f), s))
	if !errors.Is(err, ErrScratchExhausted) || errors.Is(err, ErrScratchRequestBudget) {
		t.Fatalf("Publish = %v, want ErrScratchExhausted (the request itself is within its own budget)", err)
	}
	if got := origin.recvPOSTs.Load(); got != 0 {
		t.Fatalf("receive-pack was invoked %d time(s) after the total was refused", got)
	}
	other.release()
	requireReleased(t, s)
}

func TestPublishMapsARealOutOfSpaceToExhaustedWithoutLatching(t *testing.T) {
	sc := newBigBaseScenario(t)
	s := newTestScratch(t)
	origin := sc.f.serveHTTP(nil)
	s.setFaultHook(func(op, name string) error {
		if op == "write" && strings.HasPrefix(name, "objects/pack/tmp_pack_") {
			return pathErr(op, name, syscall.ENOSPC)
		}
		return nil
	})
	_, err := Publish(context.Background(), sc.opts(origin.url(sc.f), s))
	if !errors.Is(err, ErrScratchExhausted) || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("Publish = %v, want ErrScratchExhausted carrying ENOSPC", err)
	}
	if errors.Is(err, ErrScratchIO) || s.latchedReqs.Load() != 0 {
		t.Fatalf("ENOSPC is a refusal, not an I/O error: err=%v latched=%d", err, s.latchedReqs.Load())
	}
	if got := origin.recvPOSTs.Load(); got != 0 {
		t.Fatalf("receive-pack was invoked %d time(s) after ENOSPC", got)
	}
	requireReleased(t, s)
}

// An error after the receive-pack was invoked keeps its class: nothing about the scratch can
// reclassify it, and the outcome stays unknown.
func TestPublishPostInvokeErrorKeepsItsClass(t *testing.T) {
	sc := newPubScenario(t)
	s := newTestScratch(t)
	co := sc.f.failingReceiveOrigin(s.privPath)
	res, err := Publish(context.Background(), sc.opts(co.url, s))
	if res.Disposition != PublishOutcomeUnknown || err == nil || !strings.Contains(err.Error(), "pushbroker: push:") {
		t.Fatalf("Publish = %+v, %v; want an unknown outcome with the push error", res, err)
	}
	for _, sentinel := range []error{ErrScratchIO, ErrScratchExhausted, ErrScratchRequestBudget, ErrFetchedPackTooLarge, ErrScratchRefusalUnreported} {
		if errors.Is(err, sentinel) {
			t.Fatalf("a post-invoke error was reclassified as %v: %v", sentinel, err)
		}
	}
	if got := co.receives(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("receive-pack invocations = %v, want one, started while the request was still open", got)
	}
	requireReleased(t, s)
}

// begin()'s own failures reach the caller unchanged, from all three entry points, before any
// network: a degraded scratch, a spent total and a scratch that could not be created.
func TestBeginFailuresPropagateUnchanged(t *testing.T) {
	pack := assemblePack(t, blobObject(t, []byte("x")))
	tip := strings.Repeat("1", 40)
	calls := map[string]func(s *Scratch) error{
		"Publish": func(s *Scratch) error {
			_, err := Publish(context.Background(), Options{
				CloneURL: "file:///nonexistent/never-dialed.git", Branch: "main", DeclaredTip: tip, Pack: pack, Scratch: s,
			})
			return err
		},
		"PrepareHeldPack": func(s *Scratch) error {
			p, err := PrepareHeldPack(context.Background(), HeldPackOptions{
				CloneURL: "file:///nonexistent/never-dialed.git", RunID: uuid.New(), Generation: 1, Branch: "main",
				Tip: tip, Pack: pack, Scratch: s,
			})
			p.Close()
			return err
		},
		"PrepareTerminalPack": func(s *Scratch) error {
			p, err := PrepareTerminalPack(context.Background(), TerminalPackOptions{
				CloneURL: "file:///nonexistent/never-dialed.git", RunID: uuid.New(), Tip: tip, Pack: pack, Scratch: s,
			})
			p.Close()
			return err
		},
	}
	scratches := map[string]struct {
		mk   func(t *testing.T) *Scratch
		want []error
	}{
		"degraded": {
			mk: func(t *testing.T) *Scratch {
				s := newTestScratch(t, func(c *ScratchConfig) {
					c.seam = &scratchOps{walkPrivate: func(*os.Root) (map[string]int64, error) { return nil, syscall.EIO }}
				})
				expectLeftovers(s) // a degraded boot charges the whole total: that is the state under test
				return s
			},
			want: []error{ErrScratchDegraded, ErrScratchExhausted},
		},
		"total spent": {
			mk: func(t *testing.T) *Scratch {
				unit := newTestScratch(t).unit
				s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 2*unit, 2*unit })
				first, second := mustBegin(t, s), mustBegin(t, s)
				t.Cleanup(func() { first.release(); second.release() })
				return s
			},
			want: []error{ErrScratchExhausted},
		},
		"no scratch could be created": {
			mk:   func(*testing.T) *Scratch { return &Scratch{initErr: errors.New("no temporary directory")} },
			want: []error{ErrScratchIO},
		},
	}
	for callName, call := range calls {
		for scName, sc := range scratches {
			t.Run(callName+"/"+scName, func(t *testing.T) {
				err := call(sc.mk(t))
				for _, want := range sc.want {
					if !errors.Is(err, want) {
						t.Fatalf("err = %v, want errors.Is %v", err, want)
					}
				}
				if sc.want[0] != ErrScratchIO && errors.Is(err, ErrScratchIO) {
					t.Fatalf("err = %v; a refusal must not be reported as an I/O error", err)
				}
			})
		}
	}
}

// settle is the one rule every pre-send return applies.
func TestSettleRule(t *testing.T) {
	eio := pathErr("read", "x", syscall.EIO)
	type state struct{ latched, refused bool }
	wrapped := func(e error) error { return fmt.Errorf("pushbroker: fetch: %w", e) }
	cases := []struct {
		name      string
		st        state
		in        error
		want      []error // every one must match
		wantNot   []error
		unchanged bool
	}{
		{name: "a clean request leaves an error alone", in: ErrTipMissing, unchanged: true},
		{name: "a clean request leaves a success alone", in: nil, unchanged: true},
		{name: "a latched success becomes ErrScratchIO", st: state{latched: true}, in: nil, want: []error{ErrScratchIO, syscall.EIO}},
		{name: "a latched definitive refusal is joined, not replaced", st: state{latched: true}, in: ErrCIConfigGuard, want: []error{ErrScratchIO, ErrCIConfigGuard}},
		{name: "a latched pack-invalid read is transient", st: state{latched: true}, in: fmt.Errorf("%w: read tree", ErrPackInvalid), want: []error{ErrScratchIO, ErrPackInvalid}},
		{name: "a context error keeps its class", st: state{latched: true}, in: wrapped(context.Canceled), unchanged: true},
		{name: "a deadline keeps its class", st: state{latched: true}, in: wrapped(context.DeadlineExceeded), unchanged: true},
		{name: "a request budget refusal keeps its class", st: state{latched: true}, in: wrapped(ErrScratchRequestBudget), unchanged: true},
		{name: "an exhausted total keeps its class", st: state{latched: true}, in: wrapped(ErrScratchExhausted), unchanged: true},
		{name: "the fetched-object cap keeps its class", st: state{latched: true}, in: wrapped(ErrFetchedPackTooLarge), unchanged: true},
		{name: "an error that is already ErrScratchIO is not joined again", st: state{latched: true}, in: ErrScratchIO, unchanged: true},
		{
			name: "a refusal go-git swallowed fails a success, keeping its class", st: state{refused: true}, in: nil,
			want: []error{ErrScratchRefusalUnreported, ErrScratchRequestBudget}, wantNot: []error{ErrScratchIO},
		},
		{
			name: "a swallowed refusal replaces a definitive refusal", st: state{refused: true}, in: ErrTipMissing,
			want: []error{ErrScratchRefusalUnreported, ErrScratchRequestBudget}, wantNot: []error{ErrTipMissing},
		},
		{
			name: "a swallowed refusal beats the latch", st: state{refused: true, latched: true}, in: nil,
			want: []error{ErrScratchRefusalUnreported}, wantNot: []error{ErrScratchIO},
		},
		{name: "a swallowed refusal leaves a context error alone", st: state{refused: true}, in: wrapped(context.Canceled), unchanged: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScratch(t)
			r := mustBegin(t, s)
			defer r.release()
			if tc.st.latched {
				r.latch("read", eio)
			}
			if tc.st.refused {
				r.noteRefusal(ErrScratchRequestBudget)
			}
			out, replaced := r.settle(tc.in)
			if tc.unchanged {
				if replaced || out != tc.in { //nolint:errorlint // identity: an unchanged outcome must be the very error that went in.
					t.Fatalf("settle(%v) = %v, replaced=%t; want it returned unchanged", tc.in, out, replaced)
				}
				return
			}
			if !replaced {
				t.Fatalf("settle(%v) = %v unchanged; want it replaced", tc.in, out)
			}
			for _, w := range tc.want {
				if !errors.Is(out, w) {
					t.Errorf("settle(%v) = %v; want errors.Is %v", tc.in, out, w)
				}
			}
			for _, w := range tc.wantNot {
				if errors.Is(out, w) {
					t.Errorf("settle(%v) = %v; must not match %v", tc.in, out, w)
				}
			}
		})
	}
}

// ioFailure keeps a winning class and otherwise joins the I/O failure.
func TestIOFailureKeepsAWinningClass(t *testing.T) {
	io := fmt.Errorf("%w: walk", ErrScratchIO)
	if got := ioFailure(nil, nil); got != nil {
		t.Fatalf("ioFailure(nil, nil) = %v", got)
	}
	if got := ioFailure(nil, io); got != io { //nolint:errorlint // identity.
		t.Fatalf("ioFailure(nil, io) = %v", got)
	}
	if got := ioFailure(context.Canceled, io); got != context.Canceled { //nolint:errorlint // identity.
		t.Fatalf("a context error must win: %v", got)
	}
	if got := ioFailure(ErrScratchRequestBudget, io); got != ErrScratchRequestBudget { //nolint:errorlint // identity.
		t.Fatalf("a budget refusal must win: %v", got)
	}
	got := ioFailure(ErrTipMissing, io)
	if !errors.Is(got, ErrScratchIO) || !errors.Is(got, ErrTipMissing) {
		t.Fatalf("ioFailure(definitive, io) = %v, want both", got)
	}
}

// The prepared packs' Close is nil-safe and idempotent, also on a zero value (what a test fake
// of the prepare seam returns).
func TestPreparedPackCloseIsNilSafeAndIdempotent(t *testing.T) {
	var h *PreparedHeldPack
	h.Close()
	(&PreparedHeldPack{}).Close()
	var p *PreparedTerminalPack
	p.Close()
	(&PreparedTerminalPack{}).Close()

	f := newPubFix(t)
	base := f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	tip := f.commit("b.txt", []byte("tip\n"), "tip")
	s := newTestScratch(t)
	hp, err := PrepareHeldPack(context.Background(), HeldPackOptions{
		CloneURL: f.url(), RunID: uuid.New(), Generation: 1, Branch: "main", DefaultBranch: "main",
		Tip: tip, Pack: f.pack(tip, base), Scratch: s,
	})
	if err != nil {
		t.Fatal(err)
	}
	tp, err := PrepareTerminalPack(context.Background(), TerminalPackOptions{
		CloneURL: f.url(), RunID: uuid.New(), DefaultBranch: "main", Tip: tip, Pack: f.pack(tip, base), Scratch: s,
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Used() == 0 || len(reqDirs(t, s)) != 2 {
		t.Fatalf("two open prepared packs must hold two requests: used=%d dirs=%v", s.Used(), reqDirs(t, s))
	}
	hp.Close()
	hp.Close()
	if len(reqDirs(t, s)) != 1 {
		t.Fatalf("closing one prepared pack must release exactly its own request: %v", reqDirs(t, s))
	}
	tp.Close()
	tp.Close()
	requireReleased(t, s)
}

// A reconciliation walk that fails raises the charge to the whole request budget and fails the call
// pre-send with ErrScratchIO, from the fetch phase of every entry point; the request is released
// and the budget comes back.
func TestFailedReconciliationWalkFailsTheCallBeforeTheWire(t *testing.T) {
	failWalks := func(s *Scratch) {
		s.mutateOps(func(o *scratchOps) {
			o.walkRequest = func(*os.Root, bool) (int64, error) { return 0, syscall.EIO }
		})
	}
	t.Run("Publish", func(t *testing.T) {
		sc := newPubScenario(t)
		s := newTestScratch(t)
		co := sc.f.countingOrigin(s.privPath)
		failWalks(s)
		var charged int64
		s.setPhaseHook(func(r *scratchRequest, phase string, after bool) {
			if phase == "fetch" && after {
				charged = r.charged()
			}
		})
		res, err := Publish(context.Background(), sc.opts(co.url, s))
		if !errors.Is(err, ErrScratchIO) || res != (Result{}) {
			t.Fatalf("Publish = %+v, %v; want the zero result and ErrScratchIO", res, err)
		}
		if charged != s.reqBudget {
			t.Fatalf("after the failed walk the charge is %d, want the whole request budget %d", charged, s.reqBudget)
		}
		sc.requireNoSend(t, co)
		s.mutateOps(func(o *scratchOps) { o.walkRequest = realScratchOps().walkRequest })
		requireReleased(t, s)
	})
	t.Run("PrepareHeldPack", func(t *testing.T) {
		h := newHeldFixture(t)
		s := newTestScratch(t)
		failWalks(s)
		p, err := PrepareHeldPack(context.Background(), h.heldOpts(h.f.url(), s))
		if p != nil { // the assertion below fails on a result beside the error; do not strand its request behind that failure
			defer p.Close()
		}
		if p != nil || !errors.Is(err, ErrScratchIO) {
			t.Fatalf("PrepareHeldPack = %v, %v; want no result and ErrScratchIO", p, err)
		}
		s.mutateOps(func(o *scratchOps) { o.walkRequest = realScratchOps().walkRequest })
		requireReleased(t, s)
	})
}
