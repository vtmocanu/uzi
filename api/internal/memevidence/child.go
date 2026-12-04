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
	"runtime/debug"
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
//
// Setup, when set, runs in the child BEFORE the idle baseline: it is where a case opens its
// database pool, seeds its rows and starts its servers, so that what a standing api process already
// holds is in the baseline and the measured delta is what the requests add. A Setup error makes the
// case fail (it is not a measurement). Teardown, when set, runs after the case body and the
// case_end marker, whatever the body returned, and its error is added to the case's error.
type Case struct {
	Spec     CaseSpec
	Setup    func(env *Env) error
	Run      func(env *Env) error
	Teardown func(env *Env) error
}

// Hooks are the parts of the harness a test package supplies besides its cases.
type Hooks struct {
	// Migrate applies the tree's migrations to the database at dsn. It is called once per Postgres
	// container by the host driver (RoleMigrate), never inside a measurement container.
	Migrate func(ctx context.Context, dsn string) error
}

// Harness is the single entry point of the test function for a package with no database. It does
// nothing unless the evidence is enabled, and then acts as the role the driver chose: list the
// cases, observe one case as PID 1, or run it as the observer's child.
func Harness(tb TB, cases []Case) {
	tb.Helper()
	HarnessWith(tb, cases, Hooks{})
}

// HarnessWith is Harness for a package that needs a database: hooks.Migrate answers RoleMigrate.
func HarnessWith(tb TB, cases []Case, hooks Hooks) {
	tb.Helper()
	if os.Getenv(EnvEnable) != "1" {
		tb.Skip(EnvEnable + "=1 is not set: the broker memory evidence runs through scripts/broker-mem-evidence.sh")
		return
	}
	switch os.Getenv(EnvRole) {
	case RoleMigrate:
		dsn := os.Getenv(EnvDatabaseURL)
		if hooks.Migrate == nil || dsn == "" {
			tb.Fatalf("the migrate role needs the package's Migrate hook and %s", EnvDatabaseURL)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := hooks.Migrate(ctx, dsn); err != nil {
			tb.Fatalf("migrate the template database: %v", err)
			return
		}
		fmt.Printf("\n%s\n", MigratedMarker)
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

// heapNames are the runtime/metrics the child samples every millisecond: the allocated heap
// (live objects plus garbage not yet swept), the total memory the runtime holds, and the live heap
// (what the last GC cycle marked, which only moves when a cycle ends).
var heapNames = []string{"/memory/classes/heap/objects:bytes", "/memory/classes/total:bytes", "/gc/heap/live:bytes"}

// heapReading is one reading of heapNames.
type heapReading struct{ obj, tot, live uint64 }

// readHeapInto reads the metrics into samples (one per heapNames entry). A metric this runtime does
// not support reads as zero.
func readHeapInto(samples []metrics.Sample) heapReading {
	metrics.Read(samples)
	u := func(i int) uint64 {
		if samples[i].Value.Kind() == metrics.KindUint64 {
			return samples[i].Value.Uint64()
		}
		return 0
	}
	return heapReading{obj: u(0), tot: u(1), live: u(2)}
}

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
	installed *InstalledDepth // MeasureInstalledDepth
	scanned   map[string]bool // installed packs already scanned
	phases    []PhaseHeap     // PhaseMark

	peakObjAll, peakTotAll     uint64
	peakObjCalls, peakTotCalls uint64
	peakLiveAll, peakLiveCalls uint64
	peakObjAt                  int64
	heapSamples                int
	baseObj, baseTot, baseLive uint64

	uniq    string
	uniqSeq int
}

type activeCall struct {
	peak uint64
}

// Origin is the base URL of the host's fixture server.
func (e *Env) Origin() string { return e.origin }

// TLSOrigin is the https base URL of the fixtures (empty for a case with no CaseSpec.TLSOrigin).
func (e *Env) TLSOrigin() string { return strings.TrimRight(os.Getenv(EnvOriginTLS), "/") }

// DatabaseURL is the DSN of the case's own throwaway database (empty for a case with no
// CaseSpec.Postgres). The database runs in a container outside the measured cgroup.
func (e *Env) DatabaseURL() string { return os.Getenv(EnvDatabaseURL) }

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

// PhaseMark is Mark for the end of a phase of a request (the end of a body decode, say). Besides the
// marker, the observer keeps the cgroup peaks it had folded in when the marker arrived and the
// child keeps its running Go heap peaks at this instant, and the record reports both as a PhasePeak
// named name, apart from the whole-request peaks. Call it from the code that ends the phase, not
// from a goroutine that learns of it later.
func (e *Env) PhaseMark(name string) time.Time {
	now := time.Now()
	// Fold the heap as it is right now into the running peaks first, so the copy below includes it.
	e.observeHeap(readHeap(), now.UnixNano())
	e.mu.Lock()
	e.marks = append(e.marks, Mark{Name: name, UnixNano: now.UnixNano()})
	e.phases = append(e.phases, PhaseHeap{
		Name: name, UnixNano: now.UnixNano(), PeakObjects: e.peakObjAll, PeakLive: e.peakLiveAll, PeakTotal: e.peakTotAll,
	})
	e.mu.Unlock()
	e.send(ctlMsg{K: "mark", Name: name, Ts: now.UnixNano(), Phase: true})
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

// PackStream opens a worker pack as a stream, for a case whose request body is the pack itself: the
// worker's upload is read from the host origin straight into the request, so the child holds no
// copy of it besides the transport's buffers. The caller closes the stream. Use it where the case
// stands in for a worker in another process; Pack is for the cases that stand in for the handler's
// own body read.
func (e *Env) PackStream(id, kind string) (io.ReadCloser, PackInfo, error) {
	m, err := e.Manifest(id)
	if err != nil {
		return nil, PackInfo{}, err
	}
	info, ok := m.Packs[kind]
	if !ok {
		return nil, PackInfo{}, fmt.Errorf("fixture %s has no %q worker pack", id, kind)
	}
	resp, err := e.http.Get(e.origin + "/meta/" + id + "/" + info.File)
	if err != nil {
		return nil, info, fmt.Errorf("open pack %s:%s: %w", id, kind, err)
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength != info.Bytes {
		code, n := resp.StatusCode, resp.ContentLength
		_ = resp.Body.Close()
		return nil, info, fmt.Errorf("open pack %s:%s: HTTP %d, %d bytes; the manifest says %d", id, kind, code, n, info.Bytes)
	}
	e.mu.Lock()
	e.packs = append(e.packs, PackUse{Fixture: id, Kind: kind, Bytes: info.Bytes, Streamed: true})
	e.mu.Unlock()
	return resp.Body, info, nil
}

// PackExact loads a worker pack into one slice of exactly its size: a body held the way a service
// receives it from its caller, with none of io.ReadAll's growth garbage. The service-term cases use
// it, so that their delta less the pack's capacity is what the service adds; Pack is the one that
// stands in for a handler's own body read.
func (e *Env) PackExact(id, kind string) ([]byte, PackInfo, error) {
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
	if resp.StatusCode != http.StatusOK || resp.ContentLength != info.Bytes {
		return nil, info, fmt.Errorf("load %s: HTTP %d, %d bytes; the manifest says %d", name, resp.StatusCode, resp.ContentLength, info.Bytes)
	}
	body := make([]byte, info.Bytes)
	if _, err := io.ReadFull(resp.Body, body); err != nil {
		return nil, info, fmt.Errorf("load %s: %w", name, err)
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
func (e *Env) observeHeap(h heapReading, now int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.heapSamples++
	if !e.running {
		return
	}
	if h.obj > e.peakObjAll {
		e.peakObjAll, e.peakObjAt = h.obj, now
	}
	e.peakTotAll = max(e.peakTotAll, h.tot)
	e.peakLiveAll = max(e.peakLiveAll, h.live)
	if len(e.active) > 0 {
		e.peakObjCalls = max(e.peakObjCalls, h.obj)
		e.peakTotCalls = max(e.peakTotCalls, h.tot)
		e.peakLiveCalls = max(e.peakLiveCalls, h.live)
		for _, a := range e.active {
			if h.obj > a.peak {
				a.peak = h.obj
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
			peak, live := e.peakObjAll, e.peakLiveAll
			e.mu.Unlock()
			e.send(ctlMsg{K: "hb", Ts: time.Now().UnixNano(), HeapPeak: peak, HeapLivePeak: live})
		case <-tick.C:
			e.observeHeap(readHeapInto(samples), time.Now().UnixNano())
		}
	}
}

func readHeap() heapReading {
	samples := make([]metrics.Sample, len(heapNames))
	for i, n := range heapNames {
		samples[i].Name = n
	}
	return readHeapInto(samples)
}

// idleWindow is how long the child sits idle so the observer can measure the baseline.
const idleWindow = 300 * time.Millisecond

// runChild is the child role: raise its own oom_score_adj, record the idle baseline, run the
// case and report. The control pipe is descriptor 3.
func runChild(c Case) {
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
		notes: map[string]any{}, scanned: map[string]bool{}, uniq: "bme" + hex.EncodeToString(raw[:]),
	}

	// The child is the OOM killer's first choice, so a case that runs the cgroup out of memory
	// kills the child and never the observer that holds the numbers. The write is checked, read
	// back and reported at once (before anything can kill the child): the observer invalidates the
	// case when the value that came back is not childOOMScoreAdj.
	adj, adjErr := setOOMScoreAdj()
	e.send(ctlMsg{K: "oomadj", Ts: time.Now().UnixNano(), Adj: adj, Err: adjErr})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); e.sampleHeap(stop) }()

	// A scratch budget the run asked for is booted first, before Setup and before the idle baseline,
	// the way the api boots its scratch before it serves: the baseline then holds the booted scratch.
	// A failure is the case's error and Setup does not run.
	setupErr := configureScratch()

	// Setup runs before the idle baseline (see Case.Setup), so what it builds is in the baseline. The
	// garbage it leaves is collected and handed back to the OS first: pages the runtime keeps for
	// reuse would otherwise sit in the baseline and hide the same amount of the case's own growth.
	if c.Setup != nil && setupErr == nil {
		e.Mark("setup_start")
		setupErr = guard("setup", func() error { return c.Setup(e) })
		e.Mark("setup_end")
		runtime.GC()
		debug.FreeOSMemory()
	}
	runtime.GC()
	e.Mark("idle_start")
	time.Sleep(idleWindow)
	base := readHeap()
	e.baseObj, e.baseTot, e.baseLive = base.obj, base.tot, base.live
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	idleEnd := time.Now().UnixNano()
	e.mu.Lock()
	e.marks = append(e.marks, Mark{Name: "idle_end", UnixNano: idleEnd})
	e.mu.Unlock()
	e.send(ctlMsg{K: "mark", Name: "idle_end", Ts: idleEnd, HeapObjects: base.obj, HeapTotal: base.tot, HeapLive: base.live})

	var runErr error
	if setupErr != nil {
		runErr = setupErr
	} else {
		runErr = guard("the case", func() error { return c.Run(e) })
	}
	e.Mark("case_end")
	if c.Teardown != nil {
		if err := guard("teardown", func() error { return c.Teardown(e) }); err != nil {
			runErr = errors.Join(runErr, err)
		}
	}
	close(stop)
	wg.Wait()

	e.send(ctlMsg{K: "final", Ts: time.Now().UnixNano(), Final: e.report(runErr)})
}

// guard runs fn and turns a panic into an error that names the stage.
func guard(stage string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in %s: %v", stage, r)
		}
	}()
	if err = fn(); err != nil && stage == "setup" {
		err = fmt.Errorf("setup: %w", err)
	}
	return err
}

// setOOMScoreAdj sets this process's oom_score_adj to childOOMScoreAdj and reads it back. It
// returns the value read back and, when the write or the read failed, why.
func setOOMScoreAdj() (adj int, errMsg string) {
	const path = "/proc/self/oom_score_adj"
	if err := os.WriteFile(path, []byte(strconv.Itoa(childOOMScoreAdj)), 0); err != nil {
		errMsg = "write: " + err.Error()
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, strings.TrimSpace(errMsg + " read back: " + err.Error())
	}
	adj, err = strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, strings.TrimSpace(errMsg + " read back: " + err.Error())
	}
	return adj, errMsg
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
			BaselineObjects: e.baseObj, BaselineTotal: e.baseTot, BaselineLive: e.baseLive,
			PeakObjectsAll: e.peakObjAll, PeakObjectsCalls: e.peakObjCalls,
			PeakLiveAll: e.peakLiveAll, PeakLiveCalls: e.peakLiveCalls,
			PeakTotalAll: e.peakTotAll, PeakTotalCalls: e.peakTotCalls,
			Samples: e.heapSamples, PeakObjectsAtUnixNano: e.peakObjAt,
		},
		Calls: e.calls, Marks: e.marks, Packs: e.packs, Notes: e.notes,
		InstalledDepth: e.installed, Phases: e.phases,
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
