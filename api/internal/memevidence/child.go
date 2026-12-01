//go:build brokermemevidence

package memevidence

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TB is the part of testing.TB the harness needs, so this package does not import testing.
type TB interface {
	Helper()
	Skip(args ...any)
	Fatalf(format string, args ...any)
}

// Case is one registered evidence case: its spec and its body. The body runs in the child.
type Case struct {
	Spec CaseSpec
	Run  func(env *Env) error
}

// Harness is the single entry point of the test function. It does nothing unless the evidence
// is enabled, and then acts as the role the driver chose: list the cases, observe one case as
// PID 1, or run it as the observer's child.
func Harness(tb TB, cases []Case) {
	tb.Helper()
	if os.Getenv(EnvEnable) != "1" {
		tb.Skip(EnvEnable + "=1 is not set: the broker memory evidence runs through scripts/broker-mem-evidence.sh")
		return
	}
	switch os.Getenv(EnvRole) {
	case RoleList:
		specs := make([]CaseSpec, 0, len(cases))
		for _, c := range cases {
			specs = append(specs, c.Spec)
		}
		b, err := json.Marshal(specs)
		if err != nil {
			tb.Fatalf("marshal the case list: %v", err)
			return
		}
		fmt.Printf("\n%s%s\n", CasesPrefix, b)
	case RoleObserver:
		c, ok := find(cases, os.Getenv(EnvCase))
		if !ok {
			tb.Fatalf("no evidence case %q (set %s to an exact case id)", os.Getenv(EnvCase), EnvCase)
			return
		}
		rec := RunObserver(c.Spec)
		b, err := json.Marshal(rec)
		if err != nil {
			tb.Fatalf("marshal the record: %v", err)
			return
		}
		fmt.Printf("\n%s%s\n", RecordPrefix, b)
	case RoleChild:
		c, ok := find(cases, os.Getenv(EnvCase))
		if !ok {
			tb.Fatalf("no evidence case %q", os.Getenv(EnvCase))
			return
		}
		runChild(c)
	default:
		tb.Skip(EnvRole + " is not set (list, observer or child): the evidence runs through scripts/broker-mem-evidence.sh")
	}
}

func find(cases []Case, id string) (Case, bool) {
	for _, c := range cases {
		if c.Spec.ID == id {
			return c, true
		}
	}
	return Case{}, false
}

// heapNames are the two runtime/metrics the child samples every millisecond.
var heapNames = []string{"/memory/classes/heap/objects:bytes", "/memory/classes/total:bytes"}

// Env is what a case body works with in the child: the origin, the manifests and packs, the
// phase markers and the notes it hands back in the report.
type Env struct {
	spec   CaseSpec
	origin string
	ctl    *os.File
	ctlMu  sync.Mutex
	http   *http.Client

	mu        sync.Mutex
	running   bool // after the idle window
	active    map[string]*activeCall
	calls     []CallRecord
	callSeq   map[string]int
	marks     []Mark
	manifests map[string]*Manifest
	manOrder  []string
	packs     []PackUse
	notes     map[string]any
	invalid   string

	peakObjAll, peakTotAll     uint64
	peakObjCalls, peakTotCalls uint64
	peakObjAt                  int64
	heapSamples                int
	baseObj, baseTot           uint64

	uniq    string
	uniqSeq int
}

type activeCall struct {
	peak uint64
}

// Origin is the base URL of the host's fixture server.
func (e *Env) Origin() string { return e.origin }

// Spec is the case's own spec.
func (e *Env) Spec() CaseSpec { return e.spec }

// CloneURL is the git URL of a fixture repository on the host origin.
func (e *Env) CloneURL(m *Manifest) string { return e.origin + "/" + m.Repo }

// Unique returns a short token that differs per run and per call, for ref names, so repeated runs
// and the two trees never collide on the shared fixture repositories.
func (e *Env) Unique() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.uniqSeq++
	return e.uniq + "-" + strconv.Itoa(e.uniqSeq)
}

// Note records a case-specific figure in the report.
func (e *Env) Note(key string, v any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notes[key] = v
}

// Invalidate discards the case with a reason (a busy refusal, say). The first reason wins.
func (e *Env) Invalidate(reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.invalid == "" {
		e.invalid = reason
	}
}

// Mark records a named instant and tells the observer.
func (e *Env) Mark(name string) time.Time {
	now := time.Now()
	e.mu.Lock()
	e.marks = append(e.marks, Mark{Name: name, UnixNano: now.UnixNano()})
	e.mu.Unlock()
	e.send(ctlMsg{K: "mark", Name: name, Ts: now.UnixNano()})
	return now
}

func (e *Env) send(m ctlMsg) {
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	b = append(b, '\n')
	e.ctlMu.Lock()
	defer e.ctlMu.Unlock()
	if e.ctl != nil {
		_, _ = e.ctl.Write(b)
	}
}

// Manifest fetches a fixture's manifest from the origin (once per case).
func (e *Env) Manifest(id string) (*Manifest, error) {
	e.mu.Lock()
	if m, ok := e.manifests[id]; ok {
		e.mu.Unlock()
		return m, nil
	}
	e.mu.Unlock()
	var m Manifest
	if err := e.getJSON("/meta/"+id+"/manifest.json", &m); err != nil {
		return nil, fmt.Errorf("manifest of fixture %s: %w", id, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if prev, ok := e.manifests[id]; ok {
		return prev, nil
	}
	e.manifests[id] = &m
	e.manOrder = append(e.manOrder, id)
	return &m, nil
}

// maxBody mirrors the handler's cap on a worker pack body.
const maxBody = 64 << 20

// Pack loads a worker pack as a fresh []byte, the way the handler reads a request body
// (io.ReadAll over a size-capped reader), so the pack's heap cost lands in the case's peak. Every
// call returns its own copy: concurrent requests each hold their own body.
func (e *Env) Pack(id, kind string) ([]byte, PackInfo, error) {
	m, err := e.Manifest(id)
	if err != nil {
		return nil, PackInfo{}, err
	}
	info, ok := m.Packs[kind]
	if !ok {
		return nil, PackInfo{}, fmt.Errorf("fixture %s has no %q worker pack", id, kind)
	}
	name := "load:" + id + ":" + kind
	e.Mark(name + ":start")
	resp, err := e.http.Get(e.origin + "/meta/" + id + "/" + info.File)
	if err != nil {
		return nil, info, fmt.Errorf("load %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, info, fmt.Errorf("load %s: HTTP %d", name, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, info, fmt.Errorf("load %s: %w", name, err)
	}
	if int64(len(body)) != info.Bytes {
		return nil, info, fmt.Errorf("load %s: got %d bytes, the manifest says %d", name, len(body), info.Bytes)
	}
	e.Mark(name + ":end")
	e.mu.Lock()
	e.packs = append(e.packs, PackUse{Fixture: id, Kind: kind, Bytes: int64(len(body)), Cap: int64(cap(body))})
	e.mu.Unlock()
	return body, info, nil
}

func (e *Env) getJSON(path string, v any) error {
	resp, err := e.http.Get(e.origin + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// Call runs fn as a named broker call and records its window, result and error class.
func (e *Env) Call(name string, fn func() error) error { return e.call(name, false, fn) }

// Request runs fn as a whole request: a window the mixes count to see that every request is
// active at the peak. It nests the broker calls the request makes.
func (e *Env) Request(name string, fn func() error) error { return e.call(name, true, fn) }

func (e *Env) call(name string, request bool, fn func() error) (err error) {
	e.mu.Lock()
	e.callSeq[name]++
	if n := e.callSeq[name]; n > 1 {
		name = name + "#" + strconv.Itoa(n)
	}
	e.active[name] = &activeCall{}
	e.mu.Unlock()
	start := time.Now()
	e.send(ctlMsg{K: "callstart", Name: name, Ts: start.UnixNano(), Request: request})
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in %s: %v", name, r)
		}
		end := time.Now()
		class, busy := ClassifyError(err)
		e.mu.Lock()
		ac := e.active[name]
		delete(e.active, name)
		rec := CallRecord{
			Name: name, Request: request, StartUnixNano: start.UnixNano(), EndUnixNano: end.UnixNano(),
			DurationMS: float64(end.Sub(start)) / 1e6, Result: class, Busy: busy, HeapObjectsPeak: ac.peak,
		}
		if err != nil {
			rec.Err = truncate(err.Error(), 400)
		}
		e.calls = append(e.calls, rec)
		e.mu.Unlock()
		e.send(ctlMsg{K: "callend", Name: name, Ts: end.UnixNano(), Result: class, Err: rec.Err, Busy: busy, CallHeapPeak: ac.peak})
		if busy {
			e.Invalidate("busy refusal in " + name + ": " + rec.Err)
		}
	}()
	return fn()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ClassifyError names the class of a broker error and reports whether the broker refused the call
// as busy. It matches the sentinels' messages rather than their values, so the same harness file
// compiles against a tree that does not define the scratch sentinels.
func ClassifyError(err error) (class string, busy bool) {
	if err == nil {
		return "ok", false
	}
	msg := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "context deadline exceeded"):
		return "deadline", false
	case errors.Is(err, context.Canceled):
		return "canceled", false
	case strings.Contains(msg, "scratch space exhausted"):
		return "busy_scratch_exhausted", true
	case strings.Contains(msg, "request scratch budget exceeded"):
		return "busy_request_budget", true
	case strings.Contains(msg, "fetched pack declares too many objects"):
		return "busy_fetched_pack_too_large", true
	case strings.Contains(msg, "scratch I/O error"):
		return "scratch_io", false
	case strings.Contains(msg, "ref advertisement exceeds"):
		return "ref_advertisement_too_large", false
	case strings.Contains(msg, "pack exceeds inflation budget"):
		return "pack_too_large", false
	case strings.Contains(msg, "terminal connectivity walk exceeds"):
		return "terminal_walk_too_large", false
	case strings.Contains(msg, "pack is malformed"):
		return "pack_invalid", false
	case strings.Contains(msg, "declared tip not present"):
		return "tip_missing", false
	}
	return "error", false
}

// observeHeap folds one metrics reading into the running peaks.
func (e *Env) observeHeap(obj, tot uint64, now int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.heapSamples++
	if !e.running {
		return
	}
	if obj > e.peakObjAll {
		e.peakObjAll, e.peakObjAt = obj, now
	}
	if tot > e.peakTotAll {
		e.peakTotAll = tot
	}
	if len(e.active) > 0 {
		if obj > e.peakObjCalls {
			e.peakObjCalls = obj
		}
		if tot > e.peakTotCalls {
			e.peakTotCalls = tot
		}
		for _, a := range e.active {
			if obj > a.peak {
				a.peak = obj
			}
		}
	}
}

func (e *Env) sampleHeap(stop <-chan struct{}) {
	samples := make([]metrics.Sample, len(heapNames))
	for i, n := range heapNames {
		samples[i].Name = n
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	beat := time.NewTicker(50 * time.Millisecond)
	defer beat.Stop()
	for {
		select {
		case <-stop:
			return
		case <-beat.C:
			e.mu.Lock()
			peak := e.peakObjAll
			e.mu.Unlock()
			e.send(ctlMsg{K: "hb", Ts: time.Now().UnixNano(), HeapPeak: peak})
		case <-tick.C:
			metrics.Read(samples)
			e.observeHeap(samples[0].Value.Uint64(), samples[1].Value.Uint64(), time.Now().UnixNano())
		}
	}
}

func readHeap() (obj, tot uint64) {
	samples := make([]metrics.Sample, len(heapNames))
	for i, n := range heapNames {
		samples[i].Name = n
	}
	metrics.Read(samples)
	return samples[0].Value.Uint64(), samples[1].Value.Uint64()
}

// idleWindow is how long the child sits idle so the observer can measure the baseline.
const idleWindow = 300 * time.Millisecond

// runChild is the child role: raise its own oom_score_adj, record the idle baseline, run the
// case and report. The control pipe is descriptor 3.
func runChild(c Case) {
	// The child is the OOM killer's first choice, so a case that runs the cgroup out of memory
	// kills the child and never the observer that holds the numbers.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)

	var ctl *os.File
	if fd, err := strconv.Atoi(os.Getenv(EnvControlFD)); err == nil && fd > 2 {
		ctl = os.NewFile(uintptr(fd), "bme-control")
	}
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	e := &Env{
		spec: c.Spec, origin: strings.TrimRight(os.Getenv(EnvOrigin), "/"), ctl: ctl,
		http:   &http.Client{Timeout: 10 * time.Minute},
		active: map[string]*activeCall{}, callSeq: map[string]int{}, manifests: map[string]*Manifest{},
		notes: map[string]any{}, uniq: "bme" + hex.EncodeToString(raw[:]),
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); e.sampleHeap(stop) }()

	runtime.GC()
	e.Mark("idle_start")
	time.Sleep(idleWindow)
	obj, tot := readHeap()
	e.baseObj, e.baseTot = obj, tot
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	idleEnd := time.Now().UnixNano()
	e.mu.Lock()
	e.marks = append(e.marks, Mark{Name: "idle_end", UnixNano: idleEnd})
	e.mu.Unlock()
	e.send(ctlMsg{K: "mark", Name: "idle_end", Ts: idleEnd, HeapObjects: obj, HeapTotal: tot})

	var runErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				runErr = fmt.Errorf("panic in the case: %v", r)
			}
		}()
		runErr = c.Run(e)
	}()
	e.Mark("case_end")
	close(stop)
	wg.Wait()

	e.send(ctlMsg{K: "final", Ts: time.Now().UnixNano(), Final: e.report(runErr)})
}

func (e *Env) report(runErr error) *ChildReport {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	e.mu.Lock()
	defer e.mu.Unlock()
	r := &ChildReport{
		CaseOK: runErr == nil, Invalid: e.invalid,
		GoVersion: runtime.Version(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		NumCPU: runtime.NumCPU(), GOMAXPROCS: runtime.GOMAXPROCS(0),
		GOMEMLIMIT: os.Getenv("GOMEMLIMIT"), GOGC: os.Getenv("GOGC"),
		Heap: HeapReport{
			BaselineObjects: e.baseObj, BaselineTotal: e.baseTot,
			PeakObjectsAll: e.peakObjAll, PeakObjectsCalls: e.peakObjCalls,
			PeakTotalAll: e.peakTotAll, PeakTotalCalls: e.peakTotCalls,
			Samples: e.heapSamples, PeakObjectsAtUnixNano: e.peakObjAt,
		},
		Calls: e.calls, Marks: e.marks, Packs: e.packs, Notes: e.notes,
		NumGC: ms.NumGC, TotalAlloc: ms.TotalAlloc, Sys: ms.Sys,
	}
	if runErr != nil {
		r.Error = runErr.Error()
	}
	for _, id := range e.manOrder {
		r.Fixtures = append(r.Fixtures, *e.manifests[id])
	}
	return r
}
