//go:build brokermemevidence

package memevidence

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	sampleInterval = 10 * time.Millisecond
	// idleSettle is how much of the start of the idle window the baseline ignores.
	idleSettle = 100 * time.Millisecond
	// scratchEvery is the shortest pause between two scans of the scratch base directory; a scan
	// that takes long is followed by a pause of four times its duration, so scanning never takes
	// more than about a fifth of a core.
	scratchEvery = 10 * time.Millisecond
	// tailBytes is how much of the child's output the record keeps.
	tailBytes = 8 << 10
	// defaultTmpBase is the directory the child gets as TMPDIR when the driver names none (a run of
	// the observer by hand). It is on the container's own filesystem, never a tmpfs. The driver
	// always names one: a bind mount of a fresh host directory.
	defaultTmpBase = "/tmp/bme-tmp"
	// childOOMScoreAdj is the oom_score_adj the child sets on itself so that a case that runs the
	// cgroup out of memory loses the child and never the observer that holds the numbers.
	childOOMScoreAdj = 1000
)

// observer aggregates what the cgroup sampler and the child's control pipe report. It keeps only
// running aggregates, never the samples, so the observer's own footprint in the measured cgroup
// stays constant however long a case runs.
type observer struct {
	spec CaseSpec

	mu           sync.Mutex
	phase        int // 0 before the idle window, 1 idle, 2 running
	idleStartAt  int64
	idleSamples  []MemSnapshot
	first        MemSnapshot
	haveFirst    bool
	baseline     MemSnapshot
	haveBaseline bool

	active   map[string]*callWindow
	finished map[string]uint64 // call name -> gate peak while it was active

	peakAll, peakCalls Peaks

	samples       int
	sampErrs      int
	sampFirstErr  string
	maxCurrentAll uint64 // the highest memory.current read in any phase
	lastTs        int64
	maxGap        int64
	ev0           eventCounts
	evLast        eventCounts

	heapBaseObjects, heapBaseTotal, heapBaseLive uint64
	hbPeak, hbLivePeak                           uint64
	final                                        *ChildReport
	marks                                        []Mark

	oomAdjSeen bool
	oomAdj     int
	oomAdjErr  string

	// phases are the all-scope peaks as of each phase marker (ctlMsg.Phase), in arrival order.
	phases []PhasePeak

	scratchPeak   int64
	scratchPeakAt int64
	scratchN      int
	scratchMaxMS  int64
}

type callWindow struct {
	request  bool
	gatePeak uint64
}

func newObserver(spec CaseSpec) *observer {
	return &observer{spec: spec, active: map[string]*callWindow{}, finished: map[string]uint64{}}
}

// observe folds one cgroup read into the aggregates. A read that failed (err != nil) is counted
// and its first message kept, and carries no sample: the case is invalid unless the kernel
// OOM-killed it (see judge).
func (o *observer) observe(s sample, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err != nil {
		o.sampErrs++
		if o.sampFirstErr == "" {
			o.sampFirstErr = err.Error()
		}
		return
	}
	o.samples++
	if o.lastTs != 0 {
		if gap := s.Unix - o.lastTs; gap > o.maxGap {
			o.maxGap = gap
		}
	}
	o.lastTs = s.Unix
	o.evLast = s.Ev
	o.maxCurrentAll = max(o.maxCurrentAll, s.Mem.Current)
	if !o.haveFirst {
		o.first, o.haveFirst = s.Mem, true
	}
	switch o.phase {
	case 1:
		if s.Unix-o.idleStartAt >= int64(idleSettle) {
			o.idleSamples = append(o.idleSamples, s.Mem)
		}
	case 2:
		o.updatePeaks(s)
	}
}

func (o *observer) updatePeaks(s sample) {
	inCalls := len(o.active) > 0
	for _, w := range o.active {
		if s.Mem.Gate > w.gatePeak {
			w.gatePeak = s.Mem.Gate
		}
	}
	upd := func(p *Peaks) {
		if s.Mem.Gate > p.Gate.Bytes {
			p.Gate = o.point(s, s.Mem.Gate)
		}
		if s.Mem.Current > p.Current.Bytes {
			p.Current = o.point(s, s.Mem.Current)
		}
		if s.Mem.WorkingSet > p.WorkingSet.Bytes {
			p.WorkingSet = o.point(s, s.Mem.WorkingSet)
		}
	}
	upd(&o.peakAll)
	if inCalls {
		upd(&o.peakCalls)
	}
}

// point captures a peak together with which requests and calls were active at that instant.
func (o *observer) point(s sample, v uint64) PeakPoint {
	reqs, calls := []string{}, []string{}
	for name, w := range o.active {
		calls = append(calls, name)
		if w.request {
			reqs = append(reqs, name)
		}
	}
	sort.Strings(reqs)
	sort.Strings(calls)
	return PeakPoint{Bytes: v, AtUnixNano: s.Unix, ActiveRequests: reqs, ActiveCalls: calls, Snapshot: s.Mem}
}

// handle applies one message from the child's control pipe.
func (o *observer) handle(m ctlMsg) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now().UnixNano()
	switch m.K {
	case "oomadj":
		o.oomAdjSeen, o.oomAdj, o.oomAdjErr = true, m.Adj, m.Err
	case "mark":
		o.marks = append(o.marks, Mark{Name: m.Name, UnixNano: m.Ts})
		switch m.Name {
		case "idle_start":
			o.phase, o.idleStartAt = 1, now
		case "idle_end":
			o.settleBaseline()
			o.heapBaseObjects, o.heapBaseTotal, o.heapBaseLive = m.HeapObjects, m.HeapTotal, m.HeapLive
			o.phase = 2
		}
		if m.Phase {
			// The peak is copied by value; the slices inside a PeakPoint are never mutated after
			// point() builds them, so the copy stays what it was at the marker.
			o.phases = append(o.phases, PhasePeak{Name: m.Name, UnixNano: m.Ts, Gate: o.peakAll.Gate})
		}
	case "callstart":
		o.active[m.Name] = &callWindow{request: m.Request}
	case "callend":
		if w, ok := o.active[m.Name]; ok {
			o.finished[m.Name] = w.gatePeak
			delete(o.active, m.Name)
		}
	case "hb":
		o.hbPeak = max(o.hbPeak, m.HeapPeak)
		o.hbLivePeak = max(o.hbLivePeak, m.HeapLivePeak)
	case "final":
		o.final = m.Final
	}
}

// allActive reports whether all of a case's requests were active at the gate peak of the calls
// scope (peakCalls) and at the gate peak of the whole case (peakAll). The documented budget is taken
// at the whole-case peak (delta_all), so a case that requires every request active at its peak has
// to hold at both. The caller holds o.mu or owns the observer. A case with no requests holds at
// neither.
func (o *observer) allActive(requests int) (atCallsPeak, atWholePeak bool) {
	if requests <= 0 {
		return false, false
	}
	return len(o.peakCalls.Gate.ActiveRequests) == requests, len(o.peakAll.Gate.ActiveRequests) == requests
}

// settleBaseline picks the median idle reading (by the gate metric) as the baseline.
func (o *observer) settleBaseline() {
	if len(o.idleSamples) == 0 {
		o.baseline, o.haveBaseline = o.first, o.haveFirst
		return
	}
	s := slices.Clone(o.idleSamples)
	sort.Slice(s, func(i, j int) bool { return s[i].Gate < s[j].Gate })
	o.baseline, o.haveBaseline = s[len(s)/2], true
}

// RunObserver is the PID 1 role: it checks the container's limits against what the driver
// configured, starts the case child, samples the cgroup until the child is gone, stops the sampler,
// then reads the kernel's final counters (memory.peak, memory.events, memory.stat) and returns the
// merged record. spec names the case the child will run (the child finds it by the same id).
func RunObserver(spec CaseSpec) *Record {
	started := time.Now()
	rec := &Record{
		Schema: SchemaVersion, CaseID: spec.ID, Group: spec.Group, Path: spec.Path,
		Selftest: spec.Selftest, ExcludedFromGate: spec.Selftest, Smoke: spec.Smoke,
		Requests: spec.Requests, Note: spec.Note, StartedUnixNano: started.UnixNano(),
		Fixtures: []Manifest{}, Packs: []PackUse{}, Calls: []CallRecord{}, Marks: []Mark{},
	}
	finish := func(outcome string, valid bool, reason string) *Record {
		rec.Outcome, rec.Valid, rec.InvalidReason = outcome, valid, reason
		rec.EndedUnixNano = time.Now().UnixNano()
		rec.WallMS = float64(rec.EndedUnixNano-rec.StartedUnixNano) / 1e6
		return rec
	}

	cg, err := openCgroup()
	if err != nil {
		return finish("invalid", false, "cgroup v2 files are not readable: "+err.Error())
	}
	defer cg.close()
	rec.Runtime = runtimeEnv(cg)
	// What the cgroup shows must be what the driver configured, or every figure is for the wrong
	// limit: the case is invalid before the child starts.
	if msg := checkLimits(&rec.Runtime); msg != "" {
		return finish("invalid", false, msg)
	}
	first, err := cg.readSample()
	if err != nil {
		return finish("invalid", false, "a memory counter is missing: "+err.Error())
	}
	if _, err := cg.readFinal(); err != nil {
		return finish("invalid", false, "a memory counter is missing: "+err.Error())
	}

	tmpBase := os.Getenv(EnvTmpBase)
	if tmpBase == "" {
		tmpBase = defaultTmpBase
	}
	if err := os.MkdirAll(tmpBase, 0o700); err != nil {
		return finish("invalid", false, "cannot create the scratch base "+tmpBase+": "+err.Error())
	}
	rec.Scratch = scratchPlacement(tmpBase)

	obs := newObserver(spec)
	obs.ev0, obs.evLast = first.Ev, first.Ev

	pr, pw, err := os.Pipe()
	if err != nil {
		return finish("invalid", false, "control pipe: "+err.Error())
	}
	tail := &tailBuffer{max: tailBytes}
	boot := &scratchBootScanner{}
	cmd := exec.Command(os.Args[0], os.Args[1:]...) //nolint:gosec // re-executes this very test binary
	cmd.Env = childEnv(tmpBase)
	cmd.ExtraFiles = []*os.File{pw}
	cmd.Stdout = io.MultiWriter(os.Stderr, tail, boot)
	cmd.Stderr = io.MultiWriter(os.Stderr, tail, boot)

	// The cgroup sampler and the optional scratch scanner stop separately: the sampler must be gone
	// before the final counters are read (see the read below), the scanner need not be.
	stopSampler, stopScan := make(chan struct{}), make(chan struct{})
	var samplerWG, scanWG sync.WaitGroup
	samplerWG.Add(1)
	go func() { // cgroup sampler
		defer samplerWG.Done()
		t := time.NewTicker(sampleInterval)
		defer t.Stop()
		for {
			select {
			case <-stopSampler:
				return
			case <-t.C:
				s, err := cg.readSample()
				obs.observe(s, err)
			}
		}
	}()
	if os.Getenv(EnvScratchScan) == "1" {
		scanWG.Add(1)
		go func() { // in-cgroup scratch scanner: opt in, see ScratchReport.InCgroupScan
			defer scanWG.Done()
			for {
				t0 := time.Now()
				n, _ := allocatedBytes(tmpBase)
				took := time.Since(t0)
				obs.mu.Lock()
				obs.scratchN++
				if n > obs.scratchPeak {
					obs.scratchPeak, obs.scratchPeakAt = n, time.Now().UnixNano()
				}
				if ms := took.Milliseconds(); ms > obs.scratchMaxMS {
					obs.scratchMaxMS = ms
				}
				obs.mu.Unlock()
				pause := max(scratchEvery, 4*took)
				select {
				case <-stopScan:
					return
				case <-time.After(pause):
				}
			}
		}()
	}

	if err := cmd.Start(); err != nil {
		close(stopSampler)
		close(stopScan)
		samplerWG.Wait()
		scanWG.Wait()
		return finish("invalid", false, "cannot start the case child: "+err.Error())
	}
	_ = pw.Close()

	ctlDone := make(chan struct{})
	go func() {
		defer close(ctlDone)
		rd := bufio.NewReaderSize(pr, 1<<20)
		for {
			line, err := rd.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				var m ctlMsg
				if jerr := json.Unmarshal(line, &m); jerr == nil {
					obs.handle(m)
				}
			}
			if err != nil {
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	select {
	case <-ctlDone:
	case <-time.After(10 * time.Second):
	}
	_ = pr.Close()

	// The child is gone and this process (PID 1) is still in the cgroup, so the cgroup is alive.
	// Stop the sampler FIRST and read the kernel's final counters only after it has returned:
	//
	//   - the sampler and the final reads share the cgroup files' read buffer, and a final read that
	//     overlapped a sample parsed the sampler's bytes (cgroupFiles.mu now also forbids that);
	//   - memory.peak is the cgroup's own high-water mark of memory.current, so read after the last
	//     sample it is expected to be at least every sampled value. judge checks that: a memory.peak
	//     below a sample is a bad read, except by the bounded slack of peakReadSlack in a cgroup that
	//     reached its limit, where the two have been seen to differ.
	//
	// One last sample, taken after the sampler stopped and before memory.peak is read, closes the
	// window the ticker could have missed.
	close(stopSampler)
	samplerWG.Wait()
	s, serr := cg.readSample()
	obs.observe(s, serr)
	kfinal, kerr := cg.readFinal()
	close(stopScan)
	scanWG.Wait()
	rec.EndedUnixNano = time.Now().UnixNano()

	rec.Child = childExit(cmd, waitErr, tail.String())
	obs.mu.Lock()
	defer obs.mu.Unlock()
	rec.Kernel = kfinal
	rec.Baseline = obs.baseline
	rec.PeakAll, rec.PeakCalls = obs.peakAll, obs.peakCalls
	rec.CleanFileAtGatePeak = obs.peakAll.Gate.Snapshot.CleanFile
	rec.DeltaAll = deltas(obs.peakAll, obs.baseline)
	rec.DeltaCalls = deltas(obs.peakCalls, obs.baseline)
	rec.Sampler = SamplerHealth{
		Samples: obs.samples, MaxGapMS: float64(obs.maxGap) / 1e6, IntervalMS: float64(sampleInterval) / 1e6,
		MaxGapBoundMS: float64(MaxSamplerGap) / 1e6, ReadErrors: obs.sampErrs, FirstError: obs.sampFirstErr,
		MaxCurrentBytes: obs.maxCurrentAll,
	}
	if os.Getenv(EnvScratchScan) == "1" {
		rec.Scratch.Method = "in-cgroup-walk"
		rec.Scratch.PeakBytes, rec.Scratch.PeakAtUnixNs, rec.Scratch.Samples, rec.Scratch.MaxScanMS =
			obs.scratchPeak, obs.scratchPeakAt, obs.scratchN, obs.scratchMaxMS
		rec.Scratch.InCgroupScan = &ScanReport{
			PeakBytes: obs.scratchPeak, PeakAtUnixNs: obs.scratchPeakAt, Samples: obs.scratchN, MaxScanMS: obs.scratchMaxMS,
		}
	}
	rec.Scratch.Budget = boot.budget()
	rec.ChildOOMScoreAdj = obs.oomAdj
	rec.Marks = obs.marks
	oomKills := obs.evLast.OOMKill
	if kfinal.Events != nil {
		oomKills = kfinal.Events["oom_kill"]
	}
	rec.OOMKilled = oomKills > obs.ev0.OOMKill

	if f := obs.final; f != nil {
		rec.Fixtures, rec.Packs, rec.Notes = f.Fixtures, f.Packs, f.Notes
		rec.Calls, rec.Marks = f.Calls, f.Marks
		rec.InstalledDepth = f.InstalledDepth
		for i := range rec.Calls {
			rec.Calls[i].GatePeak = obs.finished[rec.Calls[i].Name]
		}
		rec.Heap = f.Heap
		rec.Go = GoInfo{
			Version: f.GoVersion, GOOS: f.GOOS, GOARCH: f.GOARCH, NumCPU: f.NumCPU, GOMAXPROCS: f.GOMAXPROCS,
			GOMEMLIMIT: f.GOMEMLIMIT, GOGC: f.GOGC, NumGC: f.NumGC, TotalAlloc: f.TotalAlloc, Sys: f.Sys,
		}
	} else {
		// A killed child sends no report: keep what its heartbeats carried.
		// Its heap peak is therefore a lower bound: the highest value a heartbeat (every 50 ms)
		// carried before the kill.
		rec.Heap = HeapReport{
			PeakObjectsAll: obs.hbPeak, PeakObjectsCalls: obs.hbPeak,
			PeakLiveAll: obs.hbLivePeak, PeakLiveCalls: obs.hbLivePeak,
		}
		rec.HeapPartial = true
		rec.Go = GoInfo{
			Version: runtime.Version(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NumCPU: runtime.NumCPU(),
			GOMAXPROCS: runtime.GOMAXPROCS(0), GOMEMLIMIT: os.Getenv("GOMEMLIMIT"), GOGC: os.Getenv("GOGC"),
		}
	}
	rec.Heap.BaselineObjects, rec.Heap.BaselineTotal, rec.Heap.BaselineLive = obs.heapBaseObjects, obs.heapBaseTotal, obs.heapBaseLive
	rec.HeapDeltaAll = int64(rec.Heap.PeakObjectsAll) - int64(obs.heapBaseObjects)
	rec.HeapDeltaCalls = int64(rec.Heap.PeakObjectsCalls) - int64(obs.heapBaseObjects)
	// The phase peaks: the cgroup side is the observer's, the Go heap side the child's (absent for a
	// child that sent no report).
	rec.Phases = obs.phases
	for i := range rec.Phases {
		p := &rec.Phases[i]
		p.GateDelta = int64(p.Gate.Bytes) - int64(obs.baseline.Gate)
		if obs.final == nil {
			continue
		}
		for _, h := range obs.final.Phases {
			if h.Name == p.Name {
				p.HeapPeakObjects, p.HeapPeakLive = h.PeakObjects, h.PeakLive
				p.HeapDeltaObjects = int64(h.PeakObjects) - int64(obs.heapBaseObjects)
				break
			}
		}
	}
	rec.AllActiveAtGatePeak, rec.AllActiveAtWholePeak = obs.allActive(spec.Requests)

	outcome, valid, reason := judge(spec, rec, obs.final, kerr, obs.haveBaseline)
	if reason == "" && !obs.oomAdjSeen {
		outcome, valid, reason = "invalid", false, "the child never reported its oom_score_adj"
	} else if reason == "" && obs.oomAdj != childOOMScoreAdj {
		outcome, valid, reason = "invalid", false,
			fmt.Sprintf("the child's oom_score_adj reads back as %d, not %d: %s", obs.oomAdj, childOOMScoreAdj, obs.oomAdjErr)
	}
	rec.Outcome, rec.Valid, rec.InvalidReason = outcome, valid, reason
	rec.WallMS = float64(rec.EndedUnixNano-rec.StartedUnixNano) / 1e6
	return rec
}

// judge decides the outcome and whether the case can be used. The checks that a measurement
// stands on come first and invalidate whatever the child did:
//
//   - a memory.events without one of requiredEventKeys, or no memory counter at all (kerr), or a
//     child that never reached its idle baseline: there is nothing to judge a case by.
//
// A kernel OOM kill is judged next, before the checks on the sample timeline: a case the kernel
// OOM-killed rests on memory.events (oom_kill rose), not on the sample timeline, and the one
// disagreement between the sampled memory.current and memory.peak seen so far was in a cgroup at its
// limit. An OOM-killed case is therefore never recorded invalid for either of these:
//
//   - memory.peak below the highest sampled memory.current (beyond peakReadSlack): the final read
//     cannot be trusted;
//   - a sampler read error, or a gap between two samples above MaxSamplerGap: a short peak could
//     have fallen between two samples.
func judge(spec CaseSpec, rec *Record, f *ChildReport, kerr error, haveBaseline bool) (outcome string, valid bool, reason string) {
	switch {
	case kerr != nil:
		return "invalid", false, "a final memory counter is missing: " + kerr.Error()
	case !haveBaseline:
		return "invalid", false, "the child never reached the idle baseline"
	case rec.OOMKilled:
		// The self-test passes here too: its OOM kill is the outcome it exists to show.
		return "oom_killed", true, ""
	case rec.Kernel.MemoryPeak+peakReadSlack(rec) < rec.Sampler.MaxCurrentBytes:
		return "invalid", false, fmt.Sprintf("memory.peak (%d B) is below the highest sampled memory.current (%d B) by more than the %d B allowed: the final read is wrong",
			rec.Kernel.MemoryPeak, rec.Sampler.MaxCurrentBytes, peakReadSlack(rec))
	case rec.Sampler.ReadErrors > 0:
		return "invalid", false, fmt.Sprintf("the cgroup sampler failed %d read(s), the first: %s", rec.Sampler.ReadErrors, rec.Sampler.FirstError)
	case rec.Sampler.MaxGapMS > rec.Sampler.MaxGapBoundMS:
		return "invalid", false, fmt.Sprintf("the cgroup sampler paused %.1f ms between two samples, over the %.0f ms bound",
			rec.Sampler.MaxGapMS, rec.Sampler.MaxGapBoundMS)
	case spec.Selftest:
		return "failed", false, "the self-test was not OOM-killed (memory.events oom_kill did not rise)"
	case f == nil:
		return "failed", false, fmt.Sprintf("the child ended without a report (exit %d %s)", rec.Child.Code, rec.Child.Signal)
	case f.Invalid != "":
		// A reason the harness gave (a busy refusal, say) outranks the error it came with.
		return "invalid", false, f.Invalid
	case !f.CaseOK:
		return "failed", false, "the case failed: " + f.Error
	case !rec.Scratch.Budget.inForceAsRequested():
		// What the record reports as the budget is the broker's own boot line, so a run that asked for a
		// budget is only evidence for it when the broker says it booted with it.
		b := rec.Scratch.Budget
		return "invalid", false, fmt.Sprintf("the run asked for the scratch budget total %d / request %d, but the broker's boot line says total %d / request %d (configured=%v)",
			b.RequestedTotalBytes, b.RequestedRequestBytes, b.TotalBytes, b.RequestBytes, b.Configured)
	case rec.Child.Code != 0:
		return "invalid", false, fmt.Sprintf("the child exited %d after a successful case (the suite's TestMain leak check, or a panic after the report)", rec.Child.Code)
	case spec.RequireAllActive && !rec.AllActiveAtGatePeak:
		return "invalid", false, fmt.Sprintf("not every request was active at the gate peak (%d of %d)", len(rec.PeakCalls.Gate.ActiveRequests), spec.Requests)
	case spec.RequireAllActive && !rec.AllActiveAtWholePeak:
		return "invalid", false, fmt.Sprintf("not every request was active at the whole-case gate peak, the one delta_all and the budget are taken at (%d of %d)",
			len(rec.PeakAll.Gate.ActiveRequests), spec.Requests)
	}
	return "ok", true, ""
}

// peakReadSlack is the tolerance of the memory.peak >= sampled memory.current check. It is zero for a
// cgroup that never reached its limit (memory.events max is 0): there a memory.peak below a sample
// is a bad read. In one that did reach it the two have been seen to differ: the first record of
// this kind (hmix-full-O64 at --memory 1g, memory.events max 4933) had its highest sample 86,016 B
// above memory.max and 12,288 B above memory.peak, and no other counter was inconsistent. The
// tolerance there is PeakReadSlackAtLimit (4 MiB, two transparent-huge-page charges), a bound chosen
// for the host the records were taken on and not a derived one; a wrong file read differs by far more.
func peakReadSlack(rec *Record) uint64 {
	if rec.Kernel.Events["max"] > 0 {
		return PeakReadSlackAtLimit
	}
	return 0
}

func deltas(p Peaks, base MemSnapshot) Deltas {
	d := func(peak, base uint64) int64 { return int64(peak) - int64(base) }
	return Deltas{
		Gate:       d(p.Gate.Bytes, base.Gate),
		Current:    d(p.Current.Bytes, base.Current),
		WorkingSet: d(p.WorkingSet.Bytes, base.WorkingSet),
	}
}

func runtimeEnv(cg *cgroupFiles) RuntimeEnv {
	e := RuntimeEnv{CgroupDir: cg.dir, GOMEMLIMIT: os.Getenv("GOMEMLIMIT"), PID: os.Getpid()}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		e.Kernel = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(cg.dir + "/memory.max"); err == nil {
		e.MemoryMax = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(cg.dir + "/memory.swap.max"); err == nil {
		e.SwapMax = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(cg.dir + "/cpu.max"); err == nil {
		e.CPUMax = strings.TrimSpace(string(b))
	}
	return e
}

// checkLimits compares what the observer reads inside the container (memory.max, memory.swap.max,
// GOMEMLIMIT and, when --cpus was given, cpu.max) with what the driver configured and passed in
// the EnvExpect* variables. It returns a reason when one differs; a run of the observer by hand,
// with none of them set, is not checked (LimitsChecked stays false).
func checkLimits(e *RuntimeEnv) string {
	for _, c := range []struct{ env, what, got string }{
		{EnvExpectMemoryMax, "memory.max", e.MemoryMax},
		{EnvExpectSwapMax, "memory.swap.max", e.SwapMax},
		{EnvExpectGoMemLimit, "GOMEMLIMIT", e.GOMEMLIMIT},
		{EnvExpectCPUMax, "cpu.max", e.CPUMax},
	} {
		want, ok := os.LookupEnv(c.env)
		if !ok {
			continue
		}
		e.LimitsChecked = true
		if c.got != want {
			return fmt.Sprintf("%s is %q inside the container, but the driver configured %q", c.what, c.got, want)
		}
	}
	return ""
}

// scratchPlacement reports where the scratch base directory lives, from /proc/self/mountinfo.
func scratchPlacement(dir string) ScratchReport {
	r := ScratchReport{Dir: dir, Method: "none"}
	point, fstype, source, err := mountOf(dir)
	if err != nil {
		r.Placement = "unknown: " + err.Error()
		return r
	}
	r.MountPoint, r.MountFSType, r.MountSource = point, fstype, source
	if point == dir {
		r.Placement = fmt.Sprintf("bind mount of a host directory at %s (%s, source %s)", dir, fstype, source)
	} else {
		r.Placement = fmt.Sprintf("no mount of its own: a plain directory of the %s mount at %s (source %s)", fstype, point, source)
	}
	return r
}

var mountEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// mountOf returns the mount that holds path: the longest mount point that is path or a parent of
// it (the last one listed wins when two are stacked on the same point), with its filesystem type
// and source.
func mountOf(path string) (point, fstype, source string, err error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", "", "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		sep := slices.Index(f, "-")
		if sep < 6 || len(f) < sep+3 {
			continue
		}
		mp := mountEscapes.Replace(f[4])
		if path != mp && !strings.HasPrefix(path, strings.TrimSuffix(mp, "/")+"/") {
			continue
		}
		if len(mp) >= len(point) {
			point, fstype, source = mp, f[sep+1], f[sep+2]
		}
	}
	if point == "" {
		return "", "", "", fmt.Errorf("no mount holds %s", path)
	}
	return point, fstype, source, nil
}

// scratchBootScanner watches the child's output for the broker's scratch boot line, "pushbroker
// scratch ready ... total_bytes=N request_bytes=M", and keeps the two budgets. A tree without a
// scratch (the in-memory base store) never logs it.
type scratchBootScanner struct {
	mu             sync.Mutex
	partial        []byte
	total, req     int64
	totalOK, reqOK bool
}

var (
	reBootTotal = regexp.MustCompile(`\btotal_bytes=([0-9]+)`)
	reBootReq   = regexp.MustCompile(`\brequest_bytes=([0-9]+)`)
)

func (s *scratchBootScanner) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.partial = append(s.partial, p...)
	for {
		i := bytes.IndexByte(s.partial, '\n')
		if i < 0 {
			break
		}
		s.line(string(s.partial[:i]))
		s.partial = s.partial[i+1:]
	}
	if len(s.partial) > 64<<10 { // a runaway line without a newline is not the boot line
		s.partial = nil
	}
	return len(p), nil
}

func (s *scratchBootScanner) line(l string) {
	if !strings.Contains(l, "pushbroker scratch ready") {
		return
	}
	if m := reBootTotal.FindStringSubmatch(l); m != nil {
		s.total, _ = strconv.ParseInt(m[1], 10, 64)
		s.totalOK = true
	}
	if m := reBootReq.FindStringSubmatch(l); m != nil {
		s.req, _ = strconv.ParseInt(m[1], 10, 64)
		s.reqOK = true
	}
}

// budget is the scratch budget in effect, set against the chart's default and against the budget
// the run asked for, when it asked for one (requestedScratch). The figures are always the broker's
// own: what it logged at boot.
func (s *scratchBootScanner) budget() ScratchBudget {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := ScratchBudget{ChartTotalBytes: ChartScratchTotalBytes, ChartRequestBytes: ChartScratchRequestBytes}
	// A malformed request leaves the requested figures zero, which no boot line matches. The child
	// fails to configure the scratch for it, so the case ends "failed" before the budget check.
	if total, request, ok, _ := requestedScratch(); ok {
		b.Requested, b.RequestedTotalBytes, b.RequestedRequestBytes = true, total, request
	}
	if !s.totalOK || !s.reqOK {
		b.Source = "no \"pushbroker scratch ready\" line in the child's output: the tree has no scratch, or the case died before the first publish"
		return b
	}
	b.Configured, b.TotalBytes, b.RequestBytes = true, s.total, s.req
	b.Source = "the broker's boot log line \"pushbroker scratch ready\" in the child's output (an unconfigured process gets defaultScratchTotalBytes and defaultScratchRequestBytes, api/internal/pushbroker/scratch.go)"
	if b.Requested {
		b.Source = "the broker's boot log line \"pushbroker scratch ready\" in the child's output; the run asked for these budgets (--scratch-total, --scratch-request) and the child booted the scratch with them through pushbroker.ConfigureScratch before the case ran"
	}
	b.DiffersFromChart = b.TotalBytes != b.ChartTotalBytes || b.RequestBytes != b.ChartRequestBytes
	return b
}

// childEnv is the observer's environment turned into the child's.
func childEnv(tmpBase string) []string {
	var env []string
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, EnvRole+"="), strings.HasPrefix(kv, EnvControlFD+"="), strings.HasPrefix(kv, "TMPDIR="):
		default:
			env = append(env, kv)
		}
	}
	// The control pipe is the first extra file, so it is descriptor 3 in the child.
	return append(env, EnvRole+"="+RoleChild, EnvControlFD+"=3", "TMPDIR="+tmpBase)
}

func childExit(cmd *exec.Cmd, waitErr error, tail string) ChildExit {
	e := ChildExit{OutputTail: tail}
	if cmd.ProcessState != nil {
		e.Code = cmd.ProcessState.ExitCode()
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			e.Signal = ws.Signal().String()
			e.Killed = ws.Signal() == syscall.SIGKILL
		}
	}
	var ee *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &ee) {
		e.WaitErr = waitErr.Error()
	}
	return e
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
