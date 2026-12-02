//go:build brokermemevidence

package pushbroker_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/memevidence"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// Broker memory evidence (issue #4910, D5). This file is the broker-level case table of the
// evidence harness. It is built only with the brokermemevidence tag and does nothing unless
// UZI_BROKER_MEM_EVIDENCE=1, and it runs through scripts/broker-mem-evidence.sh: the driver lists
// these cases, serves the fixtures from the host, and runs each case in its own memory-limited
// container, where the harness's observer (PID 1) samples the cgroup and the case runs as its
// child.
//
// The file uses the pushbroker public API only and is compiled, byte for byte, against both trees
// the evidence compares (the in-memory base store and the disk-scratch candidate). It therefore
// names nothing the base lacks: no Scratch option, no ErrScratch* sentinel and no OnFetched
// field. The only differences between the trees are handled by two adapters below:
//
//   - closePrepared calls Close on a prepared pack when the type has one (the candidate's
//     prepared packs own an open scratch request; the base's do not);
//   - hookFetched sets Options.OnFetched by reflection when the field exists, to get one extra
//     "fetched" marker and, for a delta-chain fixture (series D), the scan of the pack the broker
//     installed (the candidate keeps it on disk under the request's scratch; the base keeps the
//     fetched objects in memory and records n/a). The phase markers the numbers rest on are the
//     harness's own call boundaries, which both trees share.
//
// Every case works on its own unique refs (checkpoint key, held run id, terminal run id), so
// repeated runs and the two trees never collide on the shared fixture repositories.

func TestBrokerMemEvidence(t *testing.T) { memevidence.Harness(t, evidenceCases()) }

const (
	pathLive = "live"
	pathHeld = "held"
	pathTerm = "terminal"
)

// evidenceCases is the case table. Ids are stable; the driver selects them by regular expression.
func evidenceCases() []memevidence.Case {
	var cs []memevidence.Case
	add := func(spec memevidence.CaseSpec, run func(*memevidence.Env) error) {
		cs = append(cs, memevidence.Case{Spec: spec, Run: run})
	}
	single := func(id, group, path, fixture, pack string, smoke bool) {
		add(memevidence.CaseSpec{
			ID: id, Group: group, Path: path, Requests: 1, Smoke: smoke,
			Fixtures: []memevidence.FixtureUse{{Fixture: fixture, Pack: pack}},
		}, func(env *memevidence.Env) error { return runSingle(env, path, fixture, pack) })
	}

	// Series O: 16 to 256 MiB of 64 KiB incompressible blobs, live, with the one fixed small
	// worker commit as the upload.
	for _, mib := range []int{16, 32, 64, 128, 256} {
		single(fmt.Sprintf("live-O%d", mib), "O", pathLive, fmt.Sprintf("O%d", mib), memevidence.PackSmall, false)
	}
	// Series O-count: tiny-object snapshots up to the 500,000 fetched-object cap. Ccap is the
	// largest blob count whose snapshot (blobs, trees and the commit) is still within the cap.
	for _, c := range []struct{ id, fixture string }{
		{"live-C10k", "C10000"}, {"live-C50k", "C50000"}, {"live-C100k", "C100000"},
		{"live-C250k", "C250000"}, {"live-Ccap", "Ccap"},
	} {
		single(c.id, "Ocount", pathLive, c.fixture, memevidence.PackSmall, false)
	}
	// Series L: one blob of 8 to 96 MiB, incompressible (i) and compressible (c).
	for _, mib := range []int{8, 16, 32, 64, 96} {
		for _, kind := range []string{"i", "c"} {
			single(fmt.Sprintf("live-L%d%s", mib, kind), "L", pathLive, fmt.Sprintf("L%d%s", mib, kind), memevidence.PackSmall, false)
		}
	}
	// Series D: delta chains of depth 1, 10 and 50 at 8 and 32 MiB. The depth the fetch received is
	// measured twice: by a host-side replica of the fetch (recorded in the fixture as
	// host_replica_delta_depth) and, on the candidate, from the pack the broker installed (the
	// record's installed_delta_depth, taken in the OnFetched hook). The case fails unless the
	// installed pack's longest chain is the depth the fixture was designed for.
	for _, mib := range []int{8, 32} {
		for _, depth := range []int{1, 10, 50} {
			single(fmt.Sprintf("live-D%dx%d", depth, mib), "D", pathLive, fmt.Sprintf("D%dx%d", depth, mib), memevidence.PackSmall, false)
		}
	}
	// Advertisement-heavy repository: 200,000 tags (R8: the base fetch and every send's
	// receive-pack discovery decode the advertisement without a bound).
	single("live-A200k", "Adv", pathLive, "A200000", memevidence.PackSmall, false)

	// Singles on the worst fixtures, each with a near-cap worker pack (about 60 MiB, one 32 MiB
	// object): live, held and terminal. The terminal path's point-in-time preflight refuses an
	// advertisement over 1 MiB, so its advertisement-heavy fixture is one that passes it
	// (12,000 tags, about 0.72 MiB of advertisement); that is a tested point, not a bound on its
	// later fetch or send.
	for _, f := range []struct{ id, fixture string }{{"D50x32", "D50x32"}, {"Ccap", "Ccap"}, {"A200k", "A200000"}} {
		single("single-live-"+f.id, "single", pathLive, f.fixture, memevidence.PackNearCap, false)
		single("single-held-"+f.id, "single", pathHeld, f.fixture, memevidence.PackNearCap, false)
		if f.id == "D50x32" {
			single("single-term-"+f.id, "single", pathTerm, f.fixture, memevidence.PackNearCap, false)
		}
	}
	// The terminal walk has its own 500,000-object cap and also visits the worker pack's objects,
	// so a snapshot of exactly 500,000 objects (Ccap, admitted by the fetch) is refused by it:
	// the terminal cases use CcapT, the largest snapshot the walk can complete.
	single("single-term-Ccap", "single", pathTerm, "CcapT", memevidence.PackNearCap, false)
	single("single-term-A12k", "single", pathTerm, "A12000", memevidence.PackNearCap, false)

	// Near ceilings: a worker pack of 49,000 objects (the apply), and the terminal connectivity
	// walk over the largest snapshot it can complete (CcapT, 499,990 objects), with the held
	// preparation of the same snapshot as the comparison that has no walk.
	single("ceil-apply50k-live", "ceiling", pathLive, "S", memevidence.PackObj50k, false)
	single("ceil-apply50k-held", "ceiling", pathHeld, "S", memevidence.PackObj50k, false)
	single("ceil-walk-Ccap", "ceiling", pathTerm, "CcapT", memevidence.PackSmall, false)
	single("ceil-fetch-Ccap-held", "ceiling", pathHeld, "CcapT", memevidence.PackSmall, false)

	// Broker mixes: one live publish overlapping four pool requests, in one process, on a
	// fixture small enough that the candidate's default scratch budget (2 GiB total, 1 GiB per
	// request) admits every request. A busy refusal makes the case invalid. That default is not
	// the Helm chart's (total = request = 1 GiB at the default sizeLimit of 2Gi); every record
	// carries the budget in effect and says so (scratch.budget in the record). A run that passes
	// --scratch-total and --scratch-request to scripts/broker-mem-evidence.sh boots the scratch
	// with those budgets instead (the candidate only; memory_evidence_scratch_test.go).
	//
	// Every mix must have all of its requests active at the peak, or the case is invalid.
	mix := func(id, fixture, pack string, kinds []string, stagger time.Duration, requireAll, smoke bool) {
		add(memevidence.CaseSpec{
			ID: id, Group: "mix", Path: "mix", Requests: len(kinds), RequireAllActive: requireAll, Smoke: smoke,
			Fixtures: []memevidence.FixtureUse{{Fixture: fixture, Pack: pack}},
			Note:     "kinds=" + fmt.Sprint(kinds) + " stagger=" + stagger.String(),
		}, func(env *memevidence.Env) error { return runMix(env, fixture, pack, kinds, stagger) })
	}
	mixA := []string{pathLive, pathTerm, pathTerm, pathTerm, pathTerm}
	mixB := []string{pathLive, pathHeld, pathHeld, pathHeld, pathHeld}
	mixC := []string{pathLive, pathHeld, pathHeld, pathTerm, pathTerm}
	mixD := []string{pathHeld, pathTerm, pathLive, pathHeld, pathTerm}
	mix("mix-a", "O64", memevidence.PackNearCap, mixA, 0, true, false)
	mix("mix-b", "O64", memevidence.PackNearCap, mixB, 0, true, false)
	mix("mix-c", "O64", memevidence.PackNearCap, mixC, 0, true, false)
	// Staggered: a request starts every 100 ms (the last 400 ms in). The harness invalidates the
	// case unless every request is active at the peak, so a stagger that is too long cannot pass.
	mix("mix-d", "O64", memevidence.PackNearCap, mixD, 100*time.Millisecond, true, false)

	// Scratch-write-only control: write scratch up to the request budget on the container's
	// disk with no broker, to show the page cache's share of memory.peak.
	add(memevidence.CaseSpec{
		ID: "control-scratchwrite", Group: "control", Path: "control", Requests: 1, ControlBytes: 1 << 30,
		Note: "writes, reads back and removes 1 GiB of scratch-like files with no broker",
	}, runControl)

	// Harness self-test: allocates until the kernel kills it. It must record oom_kill >= 1 and is
	// excluded from the owner gate.
	add(memevidence.CaseSpec{
		ID: "selftest-oom", Group: "selftest", Path: "selftest", Requests: 1, Selftest: true,
		Note: "allocates until OOM-killed; excluded from the gate",
	}, runOOMSelftest)

	// Smoke cases: small proofs that each mechanism and fixture type works. They are not part of
	// the matrix.
	single("smoke-held", "smoke", pathHeld, "S", memevidence.PackSmall, true)
	single("smoke-term", "smoke", pathTerm, "S", memevidence.PackSmall, true)
	single("smoke-nearcap-term", "smoke", pathTerm, "S", memevidence.PackNearCap, true)
	single("smoke-live-C1000", "smoke", pathLive, "C1000", memevidence.PackSmall, true)
	single("smoke-live-L2i", "smoke", pathLive, "L2i", memevidence.PackSmall, true)
	single("smoke-live-L2c", "smoke", pathLive, "L2c", memevidence.PackSmall, true)
	single("smoke-live-D10x1", "smoke", pathLive, "D10x1", memevidence.PackSmall, true)
	single("smoke-live-D50x1", "smoke", pathLive, "D50x1", memevidence.PackSmall, true)
	single("smoke-live-A1000", "smoke", pathLive, "A1000", memevidence.PackSmall, true)
	// A snapshot of 500,001 objects, one over the candidate's fetched-object cap. The candidate
	// refuses it as busy, which the harness must report as an INVALID case (never a success); the
	// base has no cap and runs it.
	single("smoke-busy-overcap", "smoke", pathLive, "C499000", memevidence.PackSmall, true)
	mix("smoke-mix-c", "O16", memevidence.PackSmall, mixC, 0, true, true)
	add(memevidence.CaseSpec{
		ID: "smoke-control", Group: "smoke", Path: "control", Requests: 1, ControlBytes: 128 << 20, Smoke: true,
		Note: "the scratch-write control at 128 MiB",
	}, runControl)
	return cs
}

// ---------------------------------------------------------------------------------------------
// Requests

// runSingle loads the worker pack as a request body, then runs one request on the fixture.
func runSingle(env *memevidence.Env, path, fixture, pack string) error {
	m, err := env.Manifest(fixture)
	if err != nil {
		return err
	}
	body, info, err := env.Pack(fixture, pack)
	if err != nil {
		return err
	}
	if err := doRequest(env, path, path, m, body, info.Tip); err != nil {
		return err
	}
	if want, ok := designedDepth(m); ok {
		return env.CheckInstalledDepth(want)
	}
	return nil
}

// designedDepth is the delta-chain depth a series D fixture was built for (its manifest's depth
// parameter), and false for every other fixture.
func designedDepth(m *memevidence.Manifest) (int, bool) {
	v, ok := m.Params["depth"].(float64) // a number read back from the manifest's JSON
	return int(v), ok
}

// runMix loads one body per request, then starts every request together (or staggered), each in
// its own goroutine, and waits for all of them. Staggered requests load their own body at their
// start. The case fails if any request fails; a busy refusal also invalidates it (the harness
// does that when it classifies the call).
func runMix(env *memevidence.Env, fixture, pack string, kinds []string, stagger time.Duration) error {
	m, err := env.Manifest(fixture)
	if err != nil {
		return err
	}
	type body struct {
		data []byte
		tip  string
	}
	bodies := make([]body, len(kinds))
	if stagger == 0 {
		for i := range kinds {
			data, info, err := env.Pack(fixture, pack)
			if err != nil {
				return err
			}
			bodies[i] = body{data, info.Tip}
		}
	}
	errs := make([]error, len(kinds))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, kind := range kinds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(time.Duration(i) * stagger)
			b := bodies[i]
			if stagger != 0 {
				data, info, err := env.Pack(fixture, pack)
				if err != nil {
					errs[i] = err
					return
				}
				b = body{data, info.Tip}
			}
			errs[i] = doRequest(env, kind, fmt.Sprintf("%s-%d", kind, i), m, b.data, b.tip)
		}()
	}
	close(start)
	wg.Wait()
	return errors.Join(errs...)
}

// doRequest runs one broker request of the given path as a request window with its calls nested.
func doRequest(env *memevidence.Env, path, tag string, m *memevidence.Manifest, body []byte, tip string) error {
	return env.Request("req/"+tag, func() error {
		switch path {
		case pathLive:
			return doLive(env, tag, m, body, tip)
		case pathHeld:
			return doHeld(env, tag, m, body, tip)
		case pathTerm:
			return doTerminal(env, tag, m, body, tip)
		}
		return fmt.Errorf("unknown request path %q", path)
	})
}

func doLive(env *memevidence.Env, tag string, m *memevidence.Manifest, body []byte, tip string) error {
	u := env.Unique()
	o := pushbroker.Options{
		CloneURL: env.CloneURL(m), WorkBranch: "agent/" + u, CheckpointKey: u,
		DefaultBranch: m.DefaultBranch, DeclaredTip: tip, Pack: body,
	}
	hookFetched(env, tag, m, &o)
	var res pushbroker.Result
	err := env.Call(tag+".publish", func() error {
		var e error
		res, e = pushbroker.Publish(context.Background(), o)
		return e
	})
	if err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	if res.Disposition != pushbroker.PublishAdvanced {
		return fmt.Errorf("publish did not advance the checkpoint ref: %+v", res)
	}
	return nil
}

func doHeld(env *memevidence.Env, tag string, m *memevidence.Manifest, body []byte, tip string) error {
	u := env.Unique()
	o := pushbroker.HeldPackOptions{
		CloneURL: env.CloneURL(m), RunID: uuid.New(), Generation: 1,
		WorkBranch: "agent/" + u, CheckpointKey: u, DefaultBranch: m.DefaultBranch, Tip: tip, Pack: body,
	}
	fetched := hookFetched(env, tag, m, &o)
	var p *pushbroker.PreparedHeldPack
	prepStart := time.Now()
	err := env.Call(tag+".prepare", func() error {
		var e error
		p, e = pushbroker.PrepareHeldPack(context.Background(), o)
		return e
	})
	noteAfterFetch(env, tag+".prepare_after_fetch_ms", fetched, prepStart)
	if err != nil {
		return fmt.Errorf("prepare held: %w", err)
	}
	closed := false
	closeP := func() {
		if !closed {
			closed = true
			_ = env.Call(tag+".close", func() error { closePrepared(p); return nil })
		}
	}
	defer closeP()
	var out pushbroker.HeldCreateOutcome
	err = env.Call(tag+".send", func() error {
		var e error
		out, e = pushbroker.SendHeldCreate(context.Background(), p)
		return e
	})
	if err != nil {
		return fmt.Errorf("send held create: %w", err)
	}
	if out != pushbroker.HeldCreateCreated {
		return fmt.Errorf("held create outcome %s", out)
	}
	closeP()
	return nil
}

func doTerminal(env *memevidence.Env, tag string, m *memevidence.Manifest, body []byte, tip string) error {
	u := env.Unique()
	o := pushbroker.TerminalPackOptions{
		CloneURL: env.CloneURL(m), RunID: uuid.New(),
		WorkBranch: "agent/" + u, CheckpointKey: u, DefaultBranch: m.DefaultBranch, Tip: tip, Pack: body,
	}
	fetched := hookFetched(env, tag, m, &o)
	var p *pushbroker.PreparedTerminalPack
	prepStart := time.Now()
	err := env.Call(tag+".prepare", func() error {
		var e error
		p, e = pushbroker.PrepareTerminalPack(context.Background(), o)
		return e
	})
	noteAfterFetch(env, tag+".prepare_after_fetch_ms", fetched, prepStart)
	if err != nil {
		return fmt.Errorf("prepare terminal: %w", err)
	}
	closed := false
	closeP := func() {
		if !closed {
			closed = true
			_ = env.Call(tag+".close", func() error { closePrepared(p); return nil })
		}
	}
	defer closeP()
	var out pushbroker.TerminalOutcome
	err = env.Call(tag+".send", func() error {
		var e error
		out, e = pushbroker.SendTerminalCreate(context.Background(), p)
		return e
	})
	if err != nil {
		return fmt.Errorf("send terminal create: %w", err)
	}
	if out != pushbroker.TerminalApplied {
		return fmt.Errorf("terminal create outcome %s", out)
	}
	closeP()
	return nil
}

// closePrepared releases the scratch request a prepared pack owns, when its type has a Close
// (the disk-scratch candidate). The in-memory base has none, and this is then a no-op.
func closePrepared(p any) {
	if c, ok := p.(interface{ Close() }); ok {
		c.Close()
	}
}

// hookFetched sets the OnFetched field of an options struct, by reflection, to mark the instant
// the base fetch finished. The field exists on the candidate only; the hook fires once the fetch's
// pack is installed, so for a delta-chain fixture (series D, see designedDepth) it also scans that
// pack's delta depth from the request's scratch directory (Env.MeasureInstalledDepth). On the base
// there is no field and no installed pack (the fetched objects stay in memory), so a delta-chain
// fixture is recorded as n/a there and nothing else happens. The returned counter holds the
// unix-nano instant of the marker (0 when the hook never ran).
func hookFetched(env *memevidence.Env, tag string, m *memevidence.Manifest, opts any) *atomic.Int64 {
	at := new(atomic.Int64)
	_, chain := designedDepth(m)
	f := reflect.ValueOf(opts).Elem().FieldByName("OnFetched")
	if !f.IsValid() || f.Kind() != reflect.Func || !f.CanSet() {
		if chain {
			env.InstalledDepthNotApplicable()
		}
		return at
	}
	f.Set(reflect.MakeFunc(f.Type(), func([]reflect.Value) []reflect.Value {
		at.Store(env.Mark(tag + ".fetched").UnixNano())
		if chain {
			env.MeasureInstalledDepth()
		}
		return nil
	}))
	return at
}

// noteAfterFetch records how long a preparation ran after its base fetch finished (the apply,
// the guard and, for a terminal request, the connectivity walk), when the fetched marker exists.
// For a delta-chain fixture on the candidate the figure includes the installed-pack scan, whose own
// time is installed_delta_depth.scan_ms in the record.
func noteAfterFetch(env *memevidence.Env, key string, fetched *atomic.Int64, prepStart time.Time) {
	if ns := fetched.Load(); ns != 0 {
		env.Note(key, float64(time.Since(prepStart)-time.Duration(ns-prepStart.UnixNano()))/1e6)
	}
}

// ---------------------------------------------------------------------------------------------
// Control and self-test

// runControl writes scratch-like files to the container's disk up to the case's byte count with
// no broker involved, reads them back (as the install and the walk do), and removes them. It
// shows what the disk store's page cache costs memory.peak on its own.
func runControl(env *memevidence.Env) error {
	total := env.Spec().ControlBytes
	if v, err := strconv.ParseInt(os.Getenv(memevidence.EnvControlBytes), 10, 64); err == nil && v > 0 {
		total = v
	}
	dir := filepath.Join(os.TempDir(), "uzi-scratch-control")
	const fileBytes = 64 << 20
	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = byte(i*131 + i>>8)
	}
	env.Note("control_bytes", total)
	env.Note("control_dir", dir)
	return env.Request("req/control", func() error {
		defer os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		var names []string
		if err := env.Call("control.write", func() error {
			for written, n := int64(0), 0; written < total; n++ {
				name := filepath.Join(dir, fmt.Sprintf("file-%04d", n))
				names = append(names, name)
				f, err := os.Create(name)
				if err != nil {
					return err
				}
				for w := int64(0); w < fileBytes && written < total; {
					c := chunk[:min(int64(len(chunk)), total-written)]
					if _, err := f.Write(c); err != nil {
						_ = f.Close()
						return err
					}
					w += int64(len(c))
					written += int64(len(c))
				}
				if err := f.Close(); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if err := env.Call("control.read", func() error {
			buf := make([]byte, 1<<20)
			for _, name := range names {
				f, err := os.Open(name)
				if err != nil {
					return err
				}
				_, err = io.CopyBuffer(io.Discard, f, buf)
				_ = f.Close()
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		return env.Call("control.remove", func() error { return os.RemoveAll(dir) })
	})
}

// runOOMSelftest allocates and touches memory until the kernel kills the process. A return means
// it never was killed, which the harness reports as a failed self-test. It allocates up to twice
// the container's memory limit (at least 4 GiB), so it also dies at a raised limit.
func runOOMSelftest(env *memevidence.Env) error {
	ceiling := int64(4 << 30)
	if v, err := strconv.ParseInt(os.Getenv(memevidence.EnvMemLimitBytes), 10, 64); err == nil && 2*v > ceiling {
		ceiling = 2 * v
	}
	return env.Request("req/oom", func() error {
		var hold [][]byte
		for allocated := int64(0); allocated < ceiling; allocated += 16 << 20 {
			b := make([]byte, 16<<20)
			for i := 0; i < len(b); i += 4096 {
				b[i] = 1
			}
			hold = append(hold, b)
		}
		runtime.KeepAlive(hold)
		return fmt.Errorf("the self-test allocated %d bytes and was not OOM-killed", ceiling)
	})
}
