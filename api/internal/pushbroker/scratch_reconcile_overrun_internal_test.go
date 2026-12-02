package pushbroker

// A reconciliation that finds the request over a budget refuses it (issue #4910 D4). The
// reservations are checked only on writes, so allocation written around the counter, or directory
// growth, is found by the walk at the end of a phase and by nothing else: the walk must refuse as
// a refused reservation does, or a held or terminal preparation could finish its last phase over
// budget and go on to the invoke marker and the send.
//
// Each case crosses ONE limit by the walk alone: the phase hook writes extra bytes through the
// request's raw root just before the phase reconciles (past the reservations), and the call must
// answer the matching sentinel, invoke no receive-pack, keep the raised charge until its release
// and leave the process counter at the value it had before the request.

import (
	"context"
	"errors"
	"testing"
)

// overrunProbe writes around the counter at the end of one phase and records what the request
// held once the phase's reconciliation had run.
type overrunProbe struct {
	t     *testing.T
	phase string
	extra int

	wrote              bool
	chargedAfter       int64
	usedAfter          int64
	walkedAfter        int64
	reqBudget, totalBd int64
}

func (p *overrunProbe) hook(r *scratchRequest, phase string, after bool) {
	if phase != p.phase {
		return
	}
	if !after {
		if p.wrote {
			return
		}
		p.wrote = true
		if err := r.root.WriteFile("written-around-the-counter.bin", randBytes(p.t, p.extra), 0o600); err != nil {
			p.t.Errorf("writing around the counter in the %s phase: %v", phase, err)
		}
		return
	}
	walked, err := r.walked(false)
	if err != nil {
		p.t.Errorf("walk after the %s phase: %v", phase, err)
	}
	p.chargedAfter, p.usedAfter, p.walkedAfter = r.charged(), r.s.Used(), walked
	p.reqBudget, p.totalBd = r.s.reqBudget, r.s.totalBudget
}

// overrunLimit is one limit to cross, or (want nil) a control that stays inside both.
type overrunLimit struct {
	name  string
	cfg   func(c *ScratchConfig)
	hold  int64 // reserved by a second open request before the call: the process total's other tenant
	extra int   // written around the counter in the phase under test
	want  error // the sentinel the call must answer; nil is a control that must succeed
	not   error // the other budget sentinel, which must not match
	// check says where the raised charge must stand when the phase ends.
	check func(t *testing.T, p *overrunProbe)
}

var overrunLimits = []overrunLimit{
	{
		name:  "the request budget",
		cfg:   func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 64<<20, 4<<20 },
		extra: 5 << 20,
		want:  ErrScratchRequestBudget, not: ErrScratchExhausted,
		check: func(t *testing.T, p *overrunProbe) {
			if p.chargedAfter <= p.reqBudget || p.usedAfter > p.totalBd {
				t.Errorf("after the phase the charge is %d (request budget %d) and the process counter %d (total %d); want the request over its own budget and the total untouched",
					p.chargedAfter, p.reqBudget, p.usedAfter, p.totalBd)
			}
		},
	},
	{
		name:  "the process total",
		cfg:   func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 10<<20, 8<<20 },
		hold:  6 << 20,
		extra: 5 << 20,
		want:  ErrScratchExhausted, not: ErrScratchRequestBudget,
		check: func(t *testing.T, p *overrunProbe) {
			if p.chargedAfter > p.reqBudget || p.usedAfter <= p.totalBd {
				t.Errorf("after the phase the charge is %d (request budget %d) and the process counter %d (total %d); want the request inside its own budget and the total exceeded",
					p.chargedAfter, p.reqBudget, p.usedAfter, p.totalBd)
			}
		},
	},
	{name: "control: the same write inside both budgets", extra: 5 << 20},
}

// overrunOutcome is what a call answered.
type overrunOutcome struct {
	err error
	// ok is a success: an advanced publish, or a prepared pack.
	ok bool
	// resultBesideError is a result (a Result, a prepared pack) returned together with an error.
	resultBesideError bool
	receives          []int
}

type overrunCall struct {
	name   string
	phases []string
	// controlSends is how many receive-pack invocations the control (no overrun) makes.
	controlSends int
	run          func(t *testing.T, s *Scratch) overrunOutcome
}

var overrunCalls = []overrunCall{
	{
		// The fetch and the apply are not the last things Publish does on the scratch: it still sets
		// the local checkpoint ref, a reserved write that an earlier overrun refuses on its own.
		name:         "Publish",
		phases:       []string{"fetch", "apply"},
		controlSends: 1,
		run: func(t *testing.T, s *Scratch) overrunOutcome {
			sc := newPubScenario(t)
			co := sc.f.countingOrigin(s.privPath)
			res, err := Publish(context.Background(), sc.opts(co.url, s))
			return overrunOutcome{
				err: err, ok: err == nil && res.Disposition == PublishAdvanced,
				resultBesideError: err != nil && res != (Result{}), receives: co.receives(),
			}
		},
	},
	{
		// Origin already holds the declared tip: Publish returns after the fetch, which is the last
		// phase and is followed by no write at all.
		name:   "Publish of a tip origin already holds",
		phases: []string{"fetch"},
		run: func(t *testing.T, s *Scratch) overrunOutcome {
			sc := newPubScenario(t)
			sc.f.git("push", "origin", sc.tip+":"+pubCheckpoint)
			co := sc.f.countingOrigin(s.privPath)
			res, err := Publish(context.Background(), sc.opts(co.url, s))
			return overrunOutcome{
				err: err, ok: err == nil && res.AlreadyCurrent,
				resultBesideError: err != nil && res != (Result{}), receives: co.receives(),
			}
		},
	},
	{
		name:   "PrepareHeldPack",
		phases: []string{"fetch", "apply"},
		run: func(t *testing.T, s *Scratch) overrunOutcome {
			h := newHeldFixture(t)
			co := h.f.countingOrigin(s.privPath)
			p, err := PrepareHeldPack(context.Background(), h.heldOpts(co.url, s))
			if p != nil {
				defer p.Close()
			}
			return overrunOutcome{err: err, ok: err == nil && p != nil, resultBesideError: err != nil && p != nil, receives: co.receives()}
		},
	},
	{
		name:   "PrepareTerminalPack",
		phases: []string{"fetch", "apply"},
		run: func(t *testing.T, s *Scratch) overrunOutcome {
			h := newHeldFixture(t)
			co := h.f.countingOrigin(s.privPath)
			p, err := PrepareTerminalPack(context.Background(), h.terminalOpts(co.url, s))
			if p != nil {
				defer p.Close()
			}
			return overrunOutcome{err: err, ok: err == nil && p != nil, resultBesideError: err != nil && p != nil, receives: co.receives()}
		},
	},
	{
		// No worker pack: the tip is already on origin, so the fetch is the last phase of the call.
		name:   "PrepareTerminalPack without a pack",
		phases: []string{"fetch"},
		run: func(t *testing.T, s *Scratch) overrunOutcome {
			h := newHeldFixture(t)
			co := h.f.countingOrigin(s.privPath)
			o := h.terminalOpts(co.url, s)
			o.Tip, o.Pack = h.base, nil
			p, err := PrepareTerminalPack(context.Background(), o)
			if p != nil {
				defer p.Close()
			}
			return overrunOutcome{err: err, ok: err == nil && p != nil, resultBesideError: err != nil && p != nil, receives: co.receives()}
		},
	},
}

// reconcile itself: the refusal is the matching sentinel and a recorded refusal, the raised charge
// and the process counter stay raised (a refusal gives nothing back; only the verified cleanup of
// release does), and a second walk answers the same.
func TestReconcileOverrunKeepsTheRaisedChargeUntilRelease(t *testing.T) {
	writeAround := func(t *testing.T, r *scratchRequest, n int) {
		t.Helper()
		if err := r.root.WriteFile("written-around-the-counter.bin", randBytes(t, n), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("the request budget", func(t *testing.T) {
		s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 64<<20, 4<<20 })
		r := mustBegin(t, s)
		writeAround(t, r, 5<<20)
		err := r.reconcile()
		if !errors.Is(err, ErrScratchRequestBudget) || errors.Is(err, ErrScratchExhausted) {
			t.Fatalf("reconcile = %v, want ErrScratchRequestBudget", err)
		}
		walked, werr := r.walked(false)
		if werr != nil {
			t.Fatal(werr)
		}
		if r.charged() < walked || r.charged() <= s.reqBudget || s.Used() != r.charged() {
			t.Fatalf("charged %d, walked %d, request budget %d, used %d; the measured charge must stay raised in both counters", r.charged(), walked, s.reqBudget, s.Used())
		}
		if !errors.Is(r.refusalErr(), ErrScratchRequestBudget) {
			t.Fatalf("refusalErr() = %v, want the refusal recorded", r.refusalErr())
		}
		raised := r.charged()
		if again := r.reconcile(); !errors.Is(again, ErrScratchRequestBudget) || r.charged() != raised {
			t.Fatalf("a second walk = %v, charge %d -> %d; want the same refusal and no change", again, raised, r.charged())
		}
		r.release()
		requireClean(t, s)
	})

	t.Run("the process total", func(t *testing.T) {
		s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 10<<20, 8<<20 })
		other := mustBegin(t, s)
		if err := other.reserve(6 << 20); err != nil {
			t.Fatal(err)
		}
		innocent := mustBegin(t, s)
		r := mustBegin(t, s)
		writeAround(t, r, 5<<20)
		err := r.reconcile()
		if !errors.Is(err, ErrScratchExhausted) || errors.Is(err, ErrScratchRequestBudget) {
			t.Fatalf("reconcile = %v, want ErrScratchExhausted (the request is inside its own budget)", err)
		}
		if r.charged() > s.reqBudget || s.Used() <= s.totalBudget {
			t.Fatalf("charged %d (request budget %d), used %d (total %d): the walk must have taken the total over, not the request's own budget", r.charged(), s.reqBudget, s.Used(), s.totalBudget)
		}
		if !errors.Is(r.refusalErr(), ErrScratchExhausted) {
			t.Fatalf("refusalErr() = %v, want the refusal recorded", r.refusalErr())
		}

		// A request whose walk raised nothing did not overrun anything, whatever another request did.
		if err := innocent.reconcile(); err != nil {
			t.Fatalf("a request that found nothing beyond its reservations was refused: %v", err)
		}
		innocent.release()
		r.release()
		other.release()
		requireClean(t, s)
	})
}

func TestReconcileFindingAnOverrunRefusesTheCallBeforeTheWire(t *testing.T) {
	for _, call := range overrunCalls {
		for _, phase := range call.phases {
			for _, lim := range overrunLimits {
				t.Run(call.name+"/"+phase+"/"+lim.name, func(t *testing.T) {
					var mut []func(*ScratchConfig)
					if lim.cfg != nil {
						mut = append(mut, lim.cfg)
					}
					s := newTestScratch(t, mut...)
					var other *scratchRequest
					if lim.hold > 0 {
						other = mustBegin(t, s)
						if err := other.reserve(lim.hold); err != nil {
							t.Fatalf("a second request that holds %d bytes of the total: %v", lim.hold, err)
						}
					}
					before := s.Used()
					probe := &overrunProbe{t: t, phase: phase, extra: lim.extra}
					s.setPhaseHook(probe.hook)
					t.Cleanup(func() { s.setPhaseHook(nil) })

					out := call.run(t, s)

					if !probe.wrote {
						t.Fatalf("the %s phase never ended: the walk was not made to find anything", phase)
					}
					if lim.want == nil {
						if out.err != nil || !out.ok {
							t.Fatalf("control: err = %v, ok = %v; the same write inside both budgets must not refuse", out.err, out.ok)
						}
						if len(out.receives) != call.controlSends {
							t.Fatalf("control: receive-pack invocations = %v, want %d", out.receives, call.controlSends)
						}
					} else {
						if !errors.Is(out.err, lim.want) || errors.Is(out.err, lim.not) {
							t.Fatalf("err = %v; want errors.Is %v and not %v", out.err, lim.want, lim.not)
						}
						if errors.Is(out.err, ErrScratchIO) || errors.Is(out.err, ErrScratchRefusalUnreported) {
							t.Fatalf("err = %v; an overrun the walk found is a budget refusal, neither an I/O error nor a swallowed refusal", out.err)
						}
						if out.ok || out.resultBesideError {
							t.Fatalf("the call returned a result beside the refusal: %+v", out)
						}
						if len(out.receives) != 0 {
							t.Fatalf("receive-pack was invoked %d time(s) after the walk found an overrun", len(out.receives))
						}
						// The raised charge is kept until release, not given back by the refusal.
						if probe.chargedAfter < probe.walkedAfter {
							t.Fatalf("after the phase the charge is %d, below the %d bytes the request directory allocates", probe.chargedAfter, probe.walkedAfter)
						}
						lim.check(t, probe)
					}
					if got := s.Used(); got != before {
						t.Fatalf("after the call Used() = %d, want what it was before the request, %d", got, before)
					}
					if other != nil {
						other.release()
					}
					requireReleased(t, s)
				})
			}
		}
	}
}
