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
	"runtime"
	"slices"
	"sort"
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
	// defaultTmpBase is the directory the child gets as TMPDIR when the driver names none. It is on
	// the container's own filesystem, never a tmpfs.
	defaultTmpBase = "/tmp/bme-tmp"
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

	samples int
	lastTs  int64
	maxGap  int64
	ev0     eventCounts
	evLast  eventCounts

	heapBaseObjects, heapBaseTotal uint64
	hbPeak                         uint64
	final                          *ChildReport
	marks                          []Mark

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

// observe folds one cgroup sample into the aggregates.
func (o *observer) observe(s sample) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.samples++
	if o.lastTs != 0 {
		if gap := s.Unix - o.lastTs; gap > o.maxGap {
			o.maxGap = gap
		}
	}
	o.lastTs = s.Unix
	o.evLast = s.Ev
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
	case "mark":
		o.marks = append(o.marks, Mark{Name: m.Name, UnixNano: m.Ts})
		switch m.Name {
		case "idle_start":
			o.phase, o.idleStartAt = 1, now
		case "idle_end":
			o.settleBaseline()
			o.heapBaseObjects, o.heapBaseTotal = m.HeapObjects, m.HeapTotal
			o.phase = 2
		}
	case "callstart":
		o.active[m.Name] = &callWindow{request: m.Request}
	case "callend":
		if w, ok := o.active[m.Name]; ok {
			o.finished[m.Name] = w.gatePeak
			delete(o.active, m.Name)
		}
	case "hb":
		if m.HeapPeak > o.hbPeak {
			o.hbPeak = m.HeapPeak
		}
	case "final":
		o.final = m.Final
	}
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

// RunObserver is the PID 1 role: it starts the case child, samples the cgroup until the child is
// gone, then reads the kernel's final counters and returns the merged record. spec names the case
// the child will run (the child finds it by the same id).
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
	rec.Scratch.Dir = tmpBase

	obs := newObserver(spec)
	obs.ev0, obs.evLast = first.Ev, first.Ev

	pr, pw, err := os.Pipe()
	if err != nil {
		return finish("invalid", false, "control pipe: "+err.Error())
	}
	tail := &tailBuffer{max: tailBytes}
	cmd := exec.Command(os.Args[0], os.Args[1:]...) //nolint:gosec // re-executes this very test binary
	cmd.Env = childEnv(tmpBase)
	cmd.ExtraFiles = []*os.File{pw}
	cmd.Stdout = io.MultiWriter(os.Stderr, tail)
	cmd.Stderr = io.MultiWriter(os.Stderr, tail)

	stop := make(chan struct{})
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { // cgroup sampler
		defer bg.Done()
		t := time.NewTicker(sampleInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if s, err := cg.readSample(); err == nil {
					obs.observe(s)
				}
			}
		}
	}()
	go func() { // scratch scanner
		defer bg.Done()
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
			case <-stop:
				return
			case <-time.After(pause):
			}
		}
	}()

	if err := cmd.Start(); err != nil {
		close(stop)
		bg.Wait()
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

	// The child is gone and the cgroup is still alive: read the kernel's final counters now, then
	// stop the samplers. One last sample closes the window the ticker could have missed.
	kfinal, kerr := cg.readFinal()
	if s, err := cg.readSample(); err == nil {
		obs.observe(s)
	}
	close(stop)
	bg.Wait()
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
	rec.Sampler = SamplerHealth{Samples: obs.samples, MaxGapMS: float64(obs.maxGap) / 1e6, IntervalMS: float64(sampleInterval) / 1e6}
	rec.Scratch.PeakBytes, rec.Scratch.PeakAtUnixNs, rec.Scratch.Samples, rec.Scratch.MaxScanMS =
		obs.scratchPeak, obs.scratchPeakAt, obs.scratchN, obs.scratchMaxMS
	rec.Marks = obs.marks
	oomKills := obs.evLast.OOMKill
	if kfinal.Events != nil {
		oomKills = kfinal.Events["oom_kill"]
	}
	rec.OOMKilled = oomKills > obs.ev0.OOMKill

	if f := obs.final; f != nil {
		rec.Fixtures, rec.Packs, rec.Notes = f.Fixtures, f.Packs, f.Notes
		rec.Calls, rec.Marks = f.Calls, f.Marks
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
		rec.Heap = HeapReport{PeakObjectsAll: obs.hbPeak, PeakObjectsCalls: obs.hbPeak}
		rec.HeapPartial = true
		rec.Go = GoInfo{
			Version: runtime.Version(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NumCPU: runtime.NumCPU(),
			GOMAXPROCS: runtime.GOMAXPROCS(0), GOMEMLIMIT: os.Getenv("GOMEMLIMIT"), GOGC: os.Getenv("GOGC"),
		}
	}
	rec.Heap.BaselineObjects, rec.Heap.BaselineTotal = obs.heapBaseObjects, obs.heapBaseTotal
	rec.HeapDeltaAll = int64(rec.Heap.PeakObjectsAll) - int64(obs.heapBaseObjects)
	rec.HeapDeltaCalls = int64(rec.Heap.PeakObjectsCalls) - int64(obs.heapBaseObjects)
	if spec.Requests > 0 {
		rec.AllActiveAtGatePeak = len(obs.peakCalls.Gate.ActiveRequests) == spec.Requests
	}

	outcome, valid, reason := judge(spec, rec, obs.final, kerr, obs.haveBaseline)
	rec.Outcome, rec.Valid, rec.InvalidReason = outcome, valid, reason
	rec.WallMS = float64(rec.EndedUnixNano-rec.StartedUnixNano) / 1e6
	return rec
}

// judge decides the outcome and whether the case can be used.
func judge(spec CaseSpec, rec *Record, f *ChildReport, kerr error, haveBaseline bool) (outcome string, valid bool, reason string) {
	switch {
	case kerr != nil:
		return "invalid", false, "a final memory counter is missing: " + kerr.Error()
	case !haveBaseline:
		return "invalid", false, "the child never reached the idle baseline"
	case spec.Selftest:
		if rec.OOMKilled {
			return "oom_killed", true, ""
		}
		return "failed", false, "the self-test was not OOM-killed (memory.events oom_kill did not rise)"
	case rec.OOMKilled:
		return "oom_killed", true, ""
	case f == nil:
		return "failed", false, fmt.Sprintf("the child ended without a report (exit %d %s)", rec.Child.Code, rec.Child.Signal)
	case f.Invalid != "":
		// A reason the harness gave (a busy refusal, say) outranks the error it came with.
		return "invalid", false, f.Invalid
	case !f.CaseOK:
		return "failed", false, "the case failed: " + f.Error
	case rec.Child.Code != 0:
		return "invalid", false, fmt.Sprintf("the child exited %d after a successful case (the suite's TestMain leak check, or a panic after the report)", rec.Child.Code)
	case spec.RequireAllActive && !rec.AllActiveAtGatePeak:
		return "invalid", false, fmt.Sprintf("not every request was active at the gate peak (%d of %d)", len(rec.PeakCalls.Gate.ActiveRequests), spec.Requests)
	}
	return "ok", true, ""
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
	return e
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
