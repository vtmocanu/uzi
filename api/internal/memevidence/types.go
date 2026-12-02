//go:build brokermemevidence

// Package memevidence is the harness behind the broker memory evidence of issue #4910 (D5).
//
// It is built only with the brokermemevidence tag, so it has no effect on a normal build, lint
// or dead-code run. It holds three cooperating pieces, all driven by the case tables in
// api/internal/pushbroker/memory_evidence_test.go (the broker), api/internal/handler/
// broker_memory_evidence_test.go (the real routes and the full path) and api/internal/workersvc/
// broker_memory_evidence_test.go (the service term), and by scripts/broker-mem-evidence.sh:
//
//   - the observer, which is PID 1 inside the measurement container. It re-executes the test
//     binary as the case child, samples the container's cgroup v2 files, and emits one JSON
//     record (see Record) on stdout;
//   - the child session (Env and Run), which records the idle baseline, loads the worker packs,
//     runs the case and reports the Go heap and the phase markers;
//   - the host driver (Driver), which builds and serves the fixtures with git http-backend
//     outside any container (over plain HTTP and, for the cases that run through the production
//     service, over HTTPS with a CA made for the run), starts one Postgres container for the cases
//     that need a database (each gets its own copy of a migrated template), and runs each case in
//     its own container.
//
// The package depends on the standard library and on go-git v5 (the pack header scan in
// installeddepth.go), which the base tree (6e8d7ab5d) already requires at the same version, so the
// same source builds against that tree without touching its go.mod.
package memevidence

import "time"

// SchemaVersion is the version of the Record layout.
const SchemaVersion = 1

// Environment variable names shared by the driver, the observer and the child.
const (
	// EnvEnable gates every evidence case.
	EnvEnable = "UZI_BROKER_MEM_EVIDENCE"
	// EnvRole selects what the test binary does: list, observer or child. Unset means skip.
	EnvRole = "BME_ROLE"
	// EnvCase names the case the observer runs and the child executes (an exact case id).
	EnvCase = "BME_CASE"
	// EnvOrigin is the base URL of the host's fixture server, for example http://127.0.0.1:41234.
	EnvOrigin = "BME_ORIGIN"
	// EnvControlFD is the file descriptor number of the child's control pipe to the observer.
	EnvControlFD = "BME_CONTROL_FD"
	// EnvTmpBase is the directory the observer hands the child as TMPDIR. The driver bind-mounts a
	// fresh empty host directory there, so the broker scratch sits on a plain directory like the
	// production emptyDir and not on the container's overlay.
	EnvTmpBase = "BME_TMP_BASE"
	// EnvControlBytes is the size of the scratch-write control, in bytes.
	EnvControlBytes = "BME_CONTROL_BYTES"
	// EnvScratchScan=1 makes the observer also walk the scratch directory from inside the cgroup.
	// It is off by default: the driver samples the scratch bytes from the host side of the bind
	// mount, which costs the measured cgroup nothing. See scratchScanner in observer.go.
	EnvScratchScan = "BME_SCRATCH_SCAN"
	// EnvScratchTotalBytes and EnvScratchRequestBytes are the broker scratch budgets the run asked for
	// (--scratch-total and --scratch-request of scripts/broker-mem-evidence.sh), set together or not at
	// all. When set, the child boots the broker's scratch with them, under its TMPDIR and before the
	// case runs, through the configurer a candidate-only test file of each package registers
	// (RegisterScratchConfigurer); unset, the broker keeps its unconfigured default. The record's
	// scratch.budget reports the budget the broker logged at boot and whether it is the one asked for.
	EnvScratchTotalBytes   = "BME_SCRATCH_TOTAL_BYTES"
	EnvScratchRequestBytes = "BME_SCRATCH_REQUEST_BYTES"

	// EnvMemLimitBytes is the container's memory limit in bytes; a case body may size itself by it
	// (the OOM self-test allocates past it).
	EnvMemLimitBytes = "BME_MEM_LIMIT_BYTES"
	// The EnvExpect* variables are what the driver configured. The observer compares them with what
	// the cgroup and the process environment actually show and invalidates the case on any mismatch.
	EnvExpectMemoryMax  = "BME_EXPECT_MEMORY_MAX" // memory.max, in bytes
	EnvExpectSwapMax    = "BME_EXPECT_SWAP_MAX"   // memory.swap.max (0: --memory-swap equals --memory)
	EnvExpectGoMemLimit = "BME_EXPECT_GOMEMLIMIT" // GOMEMLIMIT as the process sees it
	EnvExpectCPUMax     = "BME_EXPECT_CPU_MAX"    // cpu.max, set only when --cpus is given

	// EnvOriginTLS is the https base URL of the same fixtures, set for a case with CaseSpec.TLSOrigin.
	// The container trusts only the run's CA for it (SSL_CERT_FILE).
	EnvOriginTLS = "BME_ORIGIN_TLS"
	// EnvDatabaseURL is the DSN of the case's own throwaway database. The driver sets it for a case
	// whose spec asks for Postgres (CaseSpec.Postgres), and for the migrate role; it is the variable
	// the repository's LiveDB tests already read. The database lives in a container OUTSIDE the
	// measured cgroup, on the host network.
	EnvDatabaseURL = "UZI_TEST_DATABASE_URL"
)

// Bounds and constants of the judge.
const (
	// MaxSamplerGap is the longest pause between two cgroup samples a valid case may have: five
	// sampling intervals. A longer gap means the sampler was starved and a short peak could have
	// fallen between two samples, so the case is invalid. A case the kernel OOM-killed is exempt:
	// its outcome rests on memory.events, not on the sample timeline.
	MaxSamplerGap = 50 * time.Millisecond

	// PeakReadSlackAtLimit is how far a sampled memory.current may exceed memory.peak, in a cgroup
	// that reached its limit (memory.events max > 0), and still be a good read: 4 MiB, two 2 MiB
	// transparent-huge-page charges (/sys/kernel/mm/transparent_hugepage/enabled reads "always" on
	// the host the records were taken on). It is a bound chosen for that host, not a derived one: the
	// kernel mechanism of the difference was not established, the first record that needed any slack
	// (hmix-full-O64 at --memory 1g) was 12,288 B over, and a wrong file read differs by far more.
	// A cgroup that never reached its limit gets no slack.
	PeakReadSlackAtLimit = 4 << 20

	// ChartScratchTotalBytes and ChartScratchRequestBytes are the scratch budgets the Helm chart
	// derives at its default api.brokerScratch.sizeLimit of 2Gi (deploy/chart/values.yaml and
	// deploy/chart/templates/api-deployment.yaml: UZI_BROKER_SCRATCH_BYTES = floor(sizeLimit / 2),
	// UZI_BROKER_SCRATCH_REQUEST_BYTES = min(1 GiB, that)): total = request = 1 GiB.
	ChartScratchTotalBytes   = 1 << 30
	ChartScratchRequestBytes = 1 << 30
)

// Roles of the test binary.
const (
	RoleList     = "list"
	RoleObserver = "observer"
	RoleChild    = "child"
	// RoleMigrate is run by the host driver, outside any container, once per Postgres container: the
	// test binary applies its own tree's migrations to the template database (Hooks.Migrate), so every
	// case then gets a migrated database with one CREATE DATABASE ... TEMPLATE and the migration cost
	// never lands in a measured cgroup.
	RoleMigrate = "migrate"
)

// Prefixes of the lines the test binary writes on stdout for the driver.
const (
	RecordPrefix = "BME_RECORD "
	CasesPrefix  = "BME_CASES "
	// MigratedMarker is the line the migrate role prints once the migrations are applied.
	MigratedMarker = "BME_MIGRATED"
)

// Worker pack kinds a fixture can carry.
const (
	// PackSmall is the one fixed small worker commit (a few small objects) used by the live series.
	PackSmall = "small"
	// PackNearCap is a worker pack of about 60 MiB with one 32 MiB object.
	PackNearCap = "nearcap"
	// PackObj50k is a worker pack of about 49k small loose objects (the apply ceiling).
	PackObj50k = "obj50k"
)

// FixtureUse names one fixture a case needs and, optionally, the worker pack kind built on it.
type FixtureUse struct {
	Fixture string `json:"fixture"`
	Pack    string `json:"pack,omitempty"`
}

// CaseSpec is the part of a case the driver needs: its identity and the fixtures to build.
type CaseSpec struct {
	ID    string `json:"id"`
	Group string `json:"group"`
	// Path is live, held, terminal, mix, control or selftest.
	Path     string       `json:"path"`
	Fixtures []FixtureUse `json:"fixtures"`
	// Requests is the number of broker requests the case runs (one except in the mixes).
	Requests int `json:"requests"`
	// RequireAllActive makes the case invalid when not every request is active at the peak.
	RequireAllActive bool `json:"require_all_active"`
	// Selftest marks the harness self-test: it is excluded from the owner gate.
	Selftest bool `json:"selftest"`
	// Smoke is true for a case that is NOT part of the full matrix (a small proof of mechanism, run to
	// show the harness works). A matrix case is false whatever subset of it a quick run selects.
	Smoke bool `json:"smoke"`
	// ControlBytes is the size of the scratch-write control (control cases only).
	ControlBytes int64 `json:"control_bytes,omitempty"`
	// Postgres asks the driver for a database of its own: the case gets EnvDatabaseURL, a fresh
	// migrated copy of the template database in a Postgres container outside the measured cgroup.
	Postgres bool `json:"postgres,omitempty"`
	// TLSOrigin gives the case the origin's https listener (EnvOriginTLS) and a root pool that holds
	// only the run's CA: the production service derives an https clone URL and refuses any other, so
	// a case that runs through it reaches the fixtures over TLS.
	TLSOrigin bool `json:"tls_origin,omitempty"`
	// Note is a free label carried into the record (for example how an input was sized).
	Note string `json:"note,omitempty"`

	// Bin is the test binary that listed the case. The driver sets it, never the binary: one run can
	// drive several binaries (the broker, the handler and the service packages), and the case runs
	// in the one that registered it.
	Bin string `json:"-"`
}

// PackInfo describes one built worker pack.
type PackInfo struct {
	File    string `json:"file"`
	Bytes   int64  `json:"bytes"`
	Objects int    `json:"objects"`
	// Tip is the commit the pack declares (a child of the fixture's default tip).
	Tip string `json:"tip"`
	// LargestObjectBytes is the biggest object the pack carries, reconstructed.
	LargestObjectBytes int64 `json:"largest_object_bytes"`
}

// HostReplica is what the host-side replica of the broker's depth-1 fetch received, measured
// with the git CLI (git fetch --depth=1 into a scratch repository, then git verify-pack -v). It is
// a replica, not the pack the broker received: upload-pack is the same, but the receiving side
// differs, so every depth figure derived from it is the replica's depth.
type HostReplica struct {
	PackBytes int64 `json:"pack_bytes"`
	Objects   int   `json:"objects"`
	// MaxDeltaDepth is the longest delta chain git verify-pack -v reported for the received pack.
	MaxDeltaDepth int `json:"max_delta_depth"`
	// ChainHistogram maps a chain length to the number of objects at that length.
	ChainHistogram map[int]int `json:"chain_histogram"`
	NonDelta       int         `json:"non_delta"`
}

// Statuses of InstalledDepth.
const (
	// InstalledMeasured: the installed pack was found on disk and its object headers were scanned.
	InstalledMeasured = "measured"
	// InstalledNotApplicable: the tree stores the fetched objects in memory, so there is no installed
	// pack to scan (the base tree).
	InstalledNotApplicable = "n/a (in-memory store)"
	// InstalledFailed: the tree installs packs on disk but none could be scanned; Err says why.
	InstalledFailed = "not measured"
)

// PackDepth is the delta-chain depth of one installed pack, taken from its object headers: a
// non-delta object is depth 0, an OFS_DELTA or REF_DELTA entry is 1 + the depth of its base.
type PackDepth struct {
	// File is the pack's file name under objects/pack of its request's scratch directory.
	File    string `json:"file"`
	Bytes   int64  `json:"bytes"`
	Objects int    `json:"objects"`
	// Max is the longest chain in the pack, Histogram maps a chain length to the objects at that
	// length (0 is a whole object).
	Max       int         `json:"max"`
	Histogram map[int]int `json:"histogram"`
	// RefDeltas counts the REF_DELTA entries (their bases are found through the pack's .idx).
	RefDeltas int `json:"ref_deltas"`
}

// InstalledDepth is the delta-chain depth of the pack(s) the broker installed in a request's
// scratch directory, measured from the on-disk pack inside the container once the install was done
// (the candidate's OnFetched hook), as opposed to Manifest.HostReplica, which is a replica of the
// fetch measured on the host with the git CLI.
type InstalledDepth struct {
	// Status is InstalledMeasured, InstalledNotApplicable or InstalledFailed.
	Status string `json:"status"`
	// Max and Histogram aggregate Packs: the longest chain over every pack scanned and the number of
	// objects at each chain length. They are absent for InstalledNotApplicable, which has nothing to
	// aggregate (and so is never mistaken for a depth of zero); a measured pack with no delta at all
	// has Max 0, which is then omitted too, and Histogram says so.
	Max       int         `json:"max,omitempty"`
	Histogram map[int]int `json:"histogram,omitempty"`
	Objects   int         `json:"objects,omitempty"`
	Packs     []PackDepth `json:"packs,omitempty"`
	// ScanMS is the time the scans took inside the request (they run in the hook, so the request's
	// own durations include it).
	ScanMS float64 `json:"scan_ms,omitempty"`
	Err    string  `json:"err,omitempty"`
}

// Manifest describes a built fixture repository. The driver serves it at /meta/<id>/manifest.json.
type Manifest struct {
	ID            string `json:"id"`
	Repo          string `json:"repo"` // path under the origin, for example O16.git
	DefaultBranch string `json:"default_branch"`
	// BaseTip is the commit the default branch points at.
	BaseTip string `json:"base_tip"`
	// Params are the fixture's generation parameters, free-form and human readable.
	Params map[string]any `json:"params"`
	// ObjectCount is the number of objects reachable from the tip (commit, trees and blobs).
	ObjectCount int `json:"object_count"`
	// LargestObjectBytes is the biggest reconstructed object in the snapshot.
	LargestObjectBytes int64 `json:"largest_object_bytes"`
	// TipBytes is the sum of the reconstructed sizes of every object reachable from the tip.
	TipBytes int64 `json:"tip_bytes"`
	// RefCount is the number of refs the origin advertises.
	RefCount int `json:"ref_count"`
	// HostReplica is the delta-chain depth and pack size of a replica of the broker's depth-1 fetch,
	// measured on the host with the git CLI (HostReplica.MaxDeltaDepth is the fixture's measured
	// depth). It is NOT measured from the pack the broker installed in the container: that is the
	// record's InstalledDepth.
	HostReplica HostReplica         `json:"host_replica"`
	Packs       map[string]PackInfo `json:"packs"`
	GitVersion  string              `json:"git_version"`
	BuiltAt     time.Time           `json:"built_at"`
}

// CallRecord is one broker call (or one whole request) as the harness saw it.
type CallRecord struct {
	Name string `json:"name"`
	// Request marks a whole request window (a mix counts requests, not inner calls).
	Request       bool    `json:"request"`
	StartUnixNano int64   `json:"start_unix_nano"`
	EndUnixNano   int64   `json:"end_unix_nano"`
	DurationMS    float64 `json:"duration_ms"`
	// Result is ok, or the error class the harness gave the call (see ClassifyError).
	Result string `json:"result"`
	Err    string `json:"err,omitempty"`
	// Busy is true when the broker refused the call as busy (scratch exhausted, request budget,
	// or an over-cap fetched pack). A busy refusal in a mix makes the case invalid.
	Busy bool `json:"busy,omitempty"`
	// HeapObjectsPeak is the Go heap/objects peak while the call was active (child side).
	HeapObjectsPeak uint64 `json:"heap_objects_peak"`
	// GatePeak is the gate metric's peak while the call was active (observer side).
	GatePeak uint64 `json:"gate_peak_bytes"`
}

// Mark is a named instant in the child's life (a phase marker).
type Mark struct {
	Name     string `json:"name"`
	UnixNano int64  `json:"unix_nano"`
}

// ChildReport is what the child hands the observer at the end of the case.
type ChildReport struct {
	CaseOK bool   `json:"case_ok"`
	Error  string `json:"error,omitempty"`
	// Invalid is a reason the harness gives for discarding the case (a busy refusal, say).
	Invalid string `json:"invalid,omitempty"`

	GoVersion  string `json:"go_version"`
	GOOS       string `json:"goos"`
	GOARCH     string `json:"goarch"`
	NumCPU     int    `json:"num_cpu"`
	GOMAXPROCS int    `json:"gomaxprocs"`
	GOMEMLIMIT string `json:"gomemlimit"`
	GOGC       string `json:"gogc"`

	Heap  HeapReport   `json:"heap"`
	Calls []CallRecord `json:"calls"`
	Marks []Mark       `json:"marks"`

	Fixtures []Manifest     `json:"fixtures"`
	Packs    []PackUse      `json:"packs"`
	Notes    map[string]any `json:"notes,omitempty"`
	// InstalledDepth is the delta depth of the installed pack, when the case measured it (Env.MeasureInstalledDepth).
	InstalledDepth *InstalledDepth `json:"installed_delta_depth,omitempty"`
	// Phases are the Go heap peaks up to each phase marker (Env.PhaseMark).
	Phases []PhaseHeap `json:"phases,omitempty"`

	// MemStats is a few runtime.MemStats totals read at the end of the case.
	NumGC      uint32 `json:"num_gc"`
	TotalAlloc uint64 `json:"total_alloc_bytes"`
	Sys        uint64 `json:"sys_bytes"`
}

// PackUse records one worker pack the case loaded as a request body, or opened as a stream.
type PackUse struct {
	Fixture string `json:"fixture"`
	Kind    string `json:"kind"`
	Bytes   int64  `json:"bytes"`
	// Cap is the capacity of the loaded slice (io.ReadAll growth), which is what the heap holds. It
	// is 0 for a pack the case streamed (Env.PackStream): no copy of it is held in the child.
	Cap int64 `json:"cap_bytes"`
	// Streamed is true for a pack the case read from the origin straight into a request body, so the
	// client side of the case holds none of it.
	Streamed bool `json:"streamed,omitempty"`
}

// PostgresInfo says which database a case used. The server's memory is in no figure of the record.
type PostgresInfo struct {
	Image     string `json:"image"`
	Container string `json:"container"`
	// Addr is host:port on the host network, Database the case's own database (a copy of the migrated
	// template), Server the server version the container reported.
	Addr     string `json:"addr"`
	Database string `json:"database"`
	Server   string `json:"server_version,omitempty"`
}

// HeapReport is the Go heap as the child's 1 ms sampler saw it.
type HeapReport struct {
	// BaselineObjects and BaselineTotal are /memory/classes/heap/objects:bytes and
	// /memory/classes/total:bytes in the idle window; BaselineLive is /gc/heap/live:bytes.
	BaselineObjects uint64 `json:"baseline_objects_bytes"`
	BaselineTotal   uint64 `json:"baseline_total_bytes"`
	BaselineLive    uint64 `json:"baseline_live_bytes"`
	// Peak*All are over everything after the idle window (body loads included); Peak*Calls are
	// over the time at least one call was active.
	//
	// PeakObjects* is the ALLOCATED heap (/memory/classes/heap/objects:bytes: live objects plus
	// garbage not yet swept). PeakLive* is the LIVE heap (/gc/heap/live:bytes: what the last GC
	// marked), which only moves at a GC cycle, so it is a lower bound of the true live peak when
	// the cycles are far apart. Both are reported side by side.
	PeakObjectsAll   uint64 `json:"peak_objects_all_bytes"`
	PeakObjectsCalls uint64 `json:"peak_objects_calls_bytes"`
	PeakLiveAll      uint64 `json:"peak_live_all_bytes"`
	PeakLiveCalls    uint64 `json:"peak_live_calls_bytes"`
	PeakTotalAll     uint64 `json:"peak_total_all_bytes"`
	PeakTotalCalls   uint64 `json:"peak_total_calls_bytes"`
	Samples          int    `json:"samples"`
	// PeakObjectsAtUnixNano is when the all-scope objects peak happened.
	PeakObjectsAtUnixNano int64 `json:"peak_objects_at_unix_nano"`
}

// PhaseHeap is the child's running Go heap peaks (since the idle window) at the instant of a phase
// marker (Env.PhaseMark).
type PhaseHeap struct {
	Name        string `json:"name"`
	UnixNano    int64  `json:"unix_nano"`
	PeakObjects uint64 `json:"peak_objects_bytes"`
	PeakLive    uint64 `json:"peak_live_bytes"`
	PeakTotal   uint64 `json:"peak_total_bytes"`
}

// PhasePeak is what a case had peaked at up to a phase marker, reported apart from the whole-request
// peaks: the terminal body cases mark the end of the body decode, so their "decode peak" is the
// peak of the decode alone, which the whole request's peak (the broker's work after it) can hide.
//
// The cgroup side is the observer's all-scope running peak when the marker's message arrived: the
// samples it had folded in by then, so a sample taken in the microseconds between the marker and the
// observer reading it can be in. The Go heap side is the child's own running peak at the marker.
type PhasePeak struct {
	Name     string `json:"name"`
	UnixNano int64  `json:"unix_nano"`
	// Gate is the gate-metric peak up to the marker and GateDelta its excess over the idle baseline.
	Gate      PeakPoint `json:"gate"`
	GateDelta int64     `json:"gate_delta"`
	// HeapPeakObjects is the allocated-heap peak up to the marker, HeapPeakLive the live-heap peak
	// (see HeapReport) and HeapDeltaObjects the former over the idle baseline.
	HeapPeakObjects  uint64 `json:"heap_peak_objects_bytes"`
	HeapPeakLive     uint64 `json:"heap_peak_live_bytes"`
	HeapDeltaObjects int64  `json:"heap_delta_objects"`
}

// MemSnapshot is one cgroup reading, in bytes.
type MemSnapshot struct {
	Anon          uint64 `json:"anon"`
	File          uint64 `json:"file"`
	Kernel        uint64 `json:"kernel"`
	Sock          uint64 `json:"sock"`
	Shmem         uint64 `json:"shmem"`
	FileDirty     uint64 `json:"file_dirty"`
	FileWriteback uint64 `json:"file_writeback"`
	InactiveFile  uint64 `json:"inactive_file"`
	ActiveFile    uint64 `json:"active_file"`
	Current       uint64 `json:"memory_current"`
	// Gate is anon + shmem + kernel + sock + file_dirty + file_writeback.
	Gate uint64 `json:"gate"`
	// WorkingSet is memory.current - inactive_file.
	WorkingSet uint64 `json:"working_set"`
	// CleanFile is file - file_dirty - file_writeback.
	CleanFile uint64 `json:"clean_file"`
}

// PeakPoint is the highest value of one metric and what was true when it happened.
type PeakPoint struct {
	Bytes          uint64      `json:"bytes"`
	AtUnixNano     int64       `json:"at_unix_nano"`
	ActiveRequests []string    `json:"active_requests"`
	ActiveCalls    []string    `json:"active_calls"`
	Snapshot       MemSnapshot `json:"snapshot"`
}

// Peaks groups the three tracked peaks of one scope.
type Peaks struct {
	Gate       PeakPoint `json:"gate"`
	Current    PeakPoint `json:"memory_current"`
	WorkingSet PeakPoint `json:"working_set"`
}

// Deltas are the peaks minus the idle baseline, in bytes (negative never occurs in practice).
type Deltas struct {
	Gate       int64 `json:"gate"`
	Current    int64 `json:"memory_current"`
	WorkingSet int64 `json:"working_set"`
}

// KernelFinal is what the observer read once the child had exited, while the cgroup was alive.
type KernelFinal struct {
	// MemoryPeak is memory.peak, the cgroup's own high-water mark of memory.current.
	MemoryPeak uint64 `json:"memory_peak_bytes"`
	MemoryMax  string `json:"memory_max"`
	// Events is the final memory.events (low, high, max, oom, oom_kill, oom_group_kill).
	Events map[string]uint64 `json:"events"`
	Pgscan uint64            `json:"pgscan"`
	// Pgsteal is the page-steal counter of the final memory.stat.
	Pgsteal uint64            `json:"pgsteal"`
	Stat    map[string]uint64 `json:"stat"`
}

// ScratchReport is where the scratch base directory is and how large it got.
//
// The directory is a bind mount of a fresh, empty host directory (one per case, removed after it),
// so the broker scratch sits on a plain filesystem like the production emptyDir and not on the
// container's overlay. Page cache and slab for the scratch still charge the container's cgroup.
// PeakBytes is the allocated size (st_blocks x 512) of the directory, sampled from the HOST side
// of the bind mount, so the measured cgroup pays nothing for the sampling.
type ScratchReport struct {
	// Dir is the directory inside the container (the child's TMPDIR).
	Dir string `json:"dir"`
	// Placement says in words where Dir lives, from the observer's /proc/self/mountinfo.
	Placement string `json:"placement"`
	// MountPoint, MountFSType and MountSource are the mount that holds Dir inside the container; a
	// bind mount of a host directory has MountPoint == Dir, the overlay has MountPoint "/".
	MountPoint  string `json:"mount_point"`
	MountFSType string `json:"mount_fstype"`
	MountSource string `json:"mount_source"`
	// HostDir is the host path of the bind mount ("" when the case ran without one).
	HostDir string `json:"host_dir,omitempty"`
	// Method says how PeakBytes was sampled: host-bind-mount-walk, in-cgroup-walk or none.
	Method       string `json:"method"`
	PeakBytes    int64  `json:"peak_bytes"`
	PeakAtUnixNs int64  `json:"peak_at_unix_nano"`
	Samples      int    `json:"samples"`
	MaxScanMS    int64  `json:"max_scan_ms"`
	// InCgroupScan is the observer's own walk of Dir from inside the cgroup, present only when
	// BME_SCRATCH_SCAN=1. Its cost is the walk itself: every scan stats each entry from inside the
	// measured cgroup, which touches dentries and inodes (kernel memory the gate metric counts) and
	// spends the observer's CPU while the case runs. MaxScanMS is its longest single walk.
	InCgroupScan *ScanReport `json:"in_cgroup_scan,omitempty"`
	// Budget is the scratch budget the broker booted with.
	Budget ScratchBudget `json:"budget"`
}

// ScanReport is one scratch walker's result.
type ScanReport struct {
	PeakBytes    int64 `json:"peak_bytes"`
	PeakAtUnixNs int64 `json:"peak_at_unix_nano"`
	Samples      int   `json:"samples"`
	MaxScanMS    int64 `json:"max_scan_ms"`
}

// ScratchBudget is the broker scratch budget in effect for the case, and how it compares with
// what the Helm chart derives by default.
type ScratchBudget struct {
	// Configured is false for a tree with no scratch (the in-memory base store).
	Configured   bool  `json:"configured"`
	TotalBytes   int64 `json:"total_bytes"`
	RequestBytes int64 `json:"request_bytes"`
	// Source says where TotalBytes and RequestBytes came from: the broker's own boot log line
	// "pushbroker scratch ready" in the child's output.
	Source string `json:"source"`
	// ChartTotalBytes and ChartRequestBytes are the budgets the chart derives at its default
	// api.brokerScratch.sizeLimit of 2Gi (total = request = 1 GiB), see ChartScratchTotalBytes.
	ChartTotalBytes   int64 `json:"chart_default_total_bytes"`
	ChartRequestBytes int64 `json:"chart_default_request_bytes"`
	// DiffersFromChart is true when the budget in force (TotalBytes, RequestBytes) is not the chart's.
	// Without --scratch-total and --scratch-request the candidate runs on the broker's unconfigured
	// default, total 2 GiB and request 1 GiB, which differs.
	DiffersFromChart bool `json:"differs_from_chart_default"`
	// Requested is true when the run asked for the budget (--scratch-total and --scratch-request) and
	// the child booted the broker's scratch with it before the case; RequestedTotalBytes and
	// RequestedRequestBytes are what it asked for. TotalBytes and RequestBytes stay what the broker
	// logged, and a case is invalid when they are not the requested ones.
	Requested             bool  `json:"requested"`
	RequestedTotalBytes   int64 `json:"requested_total_bytes,omitempty"`
	RequestedRequestBytes int64 `json:"requested_request_bytes,omitempty"`
}

// inForceAsRequested reports whether the budget the broker logged at boot is the one the run asked
// for. It is true for a run that asked for none.
func (b ScratchBudget) inForceAsRequested() bool {
	return !b.Requested || (b.Configured && b.TotalBytes == b.RequestedTotalBytes && b.RequestBytes == b.RequestedRequestBytes)
}

// ChildExit is how the case child ended.
type ChildExit struct {
	Code       int    `json:"code"`
	Signal     string `json:"signal,omitempty"`
	Killed     bool   `json:"killed"`
	WaitErr    string `json:"wait_err,omitempty"`
	OutputTail string `json:"output_tail,omitempty"`
}

// SamplerHealth reports how well the 10 ms sampler kept its cadence. A case with any read error,
// or a gap above MaxGapBoundMS (unless the kernel OOM-killed it), is invalid.
type SamplerHealth struct {
	Samples    int     `json:"samples"`
	MaxGapMS   float64 `json:"max_gap_ms"`
	IntervalMS float64 `json:"interval_ms"`
	// MaxGapBoundMS is the longest gap a valid case may have (MaxSamplerGap).
	MaxGapBoundMS float64 `json:"max_gap_bound_ms"`
	ReadErrors    int     `json:"read_errors"`
	FirstError    string  `json:"first_error,omitempty"`
	// MaxCurrentBytes is the highest memory.current the sampler read in any phase. memory.peak is
	// read after the sampler stops and is expected to be at least this. In a cgroup that never
	// reached its limit a memory.peak below it is a bad read and the case is invalid; in one that did
	// (memory.events max > 0) the judge tolerates PeakReadSlackAtLimit, which is an observed bound and
	// not a derived one (see peakReadSlack).
	MaxCurrentBytes uint64 `json:"max_memory_current_bytes"`
}

// RuntimeEnv is the container environment the case ran in. MemoryMax, SwapMax, CPUMax and
// GOMEMLIMIT are what the observer read inside the container; LimitsChecked says they were
// compared with what the driver configured (and matched).
type RuntimeEnv struct {
	Kernel        string `json:"kernel"`
	CgroupDir     string `json:"cgroup_dir"`
	MemoryMax     string `json:"memory_max"`
	SwapMax       string `json:"swap_max"`
	CPUMax        string `json:"cpu_max"`
	GOMEMLIMIT    string `json:"gomemlimit"`
	PID           int    `json:"observer_pid"`
	LimitsChecked bool   `json:"limits_checked"`
}

// RunConfig is what the driver set up for the case. Every record carries it, the invalid ones too.
type RunConfig struct {
	// MemoryLimit is the --memory value as given (for example 1g or 8g), and MemoryLimitBytes its
	// value in bytes. --memory-swap is set equal to it, so the cgroup has no swap.
	MemoryLimit      string `json:"memory_limit"`
	MemoryLimitBytes int64  `json:"memory_limit_bytes"`
	MemorySwapBytes  int64  `json:"memory_swap_bytes"`
	// GOMEMLIMITBytes is floor(0.9 x MemoryLimitBytes), set as GOMEMLIMIT in the container.
	GOMEMLIMITBytes int64 `json:"gomemlimit_bytes"`
	// CPUs is the --cpus value, empty when the container is not CPU-limited.
	CPUs string `json:"cpus,omitempty"`
	// ContainerUser is the --user the container ran as: the host user, so the bind-mounted scratch
	// is readable (for the host-side sampler) and removable by the driver.
	ContainerUser string `json:"container_user"`
}

// BuildInfo says which binary and which source a record comes from.
type BuildInfo struct {
	// BinarySHA256 is the sha256 of the test binary copied into the container.
	BinarySHA256 string `json:"binary_sha256"`
	// SourceDirty is true when the source the binary was built from differs from GitSHA (a dirty
	// working tree, or for the base tree the harness overlay). SourceNote says what.
	SourceDirty bool   `json:"source_dirty"`
	SourceNote  string `json:"source_note,omitempty"`
}

// FixtureRefs is the advertised ref count of one fixture repository when the case started, after
// the driver deleted every ref an earlier case had pushed into it.
type FixtureRefs struct {
	Fixture string `json:"fixture"`
	// Removed is how many non-fixture refs the reset deleted before this case.
	Removed int `json:"removed"`
	// AtStart is the ref count the origin advertises at the start of the case.
	AtStart int `json:"at_start"`
	// Manifest is the ref count the fixture was built with.
	Manifest int `json:"manifest"`
}

// Record is the single JSON object a case emits. The observer fills everything it can; the
// driver adds Tree, GitSHA, Image, ImageDigest and the origin counters.
type Record struct {
	Schema   int    `json:"schema"`
	CaseID   string `json:"case_id"`
	Group    string `json:"group"`
	Path     string `json:"path"`
	Tree     string `json:"tree,omitempty"`
	GitSHA   string `json:"git_sha,omitempty"`
	Image    string `json:"image,omitempty"`
	Digest   string `json:"image_digest,omitempty"`
	ImageID  string `json:"image_id,omitempty"`
	Selftest bool   `json:"selftest"`
	// ExcludedFromGate is true for the self-test only.
	ExcludedFromGate bool   `json:"excluded_from_gate"`
	Smoke            bool   `json:"smoke"`
	Note             string `json:"note,omitempty"`

	// Config is what the driver set up (memory limit, swap, GOMEMLIMIT, CPUs, container user) and
	// Build says which binary and source the case ran; the driver sets both on every record.
	Config RunConfig `json:"config"`
	Build  BuildInfo `json:"build"`

	// Outcome is ok, oom_killed, failed or invalid.
	Outcome string `json:"outcome"`
	// Valid is false when the case must be fixed and re-run (a missing or inconsistent counter, a
	// sampler read error or gap over the bound, a configured limit that is not the one in effect,
	// a busy refusal, a case error that is not an OOM, requests not all active at the peak).
	Valid         bool   `json:"valid"`
	InvalidReason string `json:"invalid_reason,omitempty"`
	// OOMKilled is true when memory.events counted an oom_kill during the case, or, when no
	// record came back, when the container runtime reports the container was OOM-killed.
	OOMKilled bool `json:"oom_killed"`
	// ObserverLost is true when the container was OOM-killed and no record came back from the
	// observer: the outcome is oom_killed, from the container runtime alone, and every cgroup
	// figure is absent.
	ObserverLost bool `json:"observer_lost,omitempty"`
	// ChildOOMScoreAdj is /proc/self/oom_score_adj as the child read it back after setting 1000.
	ChildOOMScoreAdj int `json:"child_oom_score_adj"`

	// FixtureRefs is the advertised ref count of each fixture at the start of the case.
	FixtureRefs []FixtureRefs `json:"fixture_refs,omitempty"`

	Requests int `json:"requests"`
	// AllActiveAtGatePeak is true when every request window held the gate peak of the calls scope
	// (peak_calls: the highest sample taken while some call was active).
	AllActiveAtGatePeak bool `json:"all_active_at_gate_peak"`
	// AllActiveAtWholePeak is true when every request window held the gate peak of the whole case
	// (peak_all, the peak delta_all and the documented budget are taken at). It can differ from
	// AllActiveAtGatePeak when the whole-case peak fell between requests. A case with
	// RequireAllActive is valid only when both are true.
	AllActiveAtWholePeak bool `json:"all_active_at_whole_peak"`

	// Fixture is the driver's flat summary of the case's first fixture (the full manifests are in
	// Fixtures): object count, largest object, tip bytes, measured delta depth, ref count and the
	// worker pack's size.
	Fixture  *FixtureSummary `json:"fixture,omitempty"`
	Fixtures []Manifest      `json:"fixtures"`
	Packs    []PackUse       `json:"packs"`
	Notes    map[string]any  `json:"notes,omitempty"`
	// InstalledDepth is the delta depth of the pack the broker installed, measured from the on-disk
	// pack in the container; absent for a case that did not measure it. Fixture carries the same
	// figure next to host_replica_delta_depth.
	InstalledDepth *InstalledDepth `json:"installed_delta_depth,omitempty"`
	// Phases are the peaks up to each phase marker the case set (the terminal body cases mark the end
	// of the body decode), reported apart from the whole-request peaks above.
	Phases []PhasePeak `json:"phases,omitempty"`
	// Postgres is the database container a case with CaseSpec.Postgres ran against (the driver sets
	// it). Its memory is not in any figure of the record: it runs outside the measured cgroup.
	Postgres *PostgresInfo `json:"postgres,omitempty"`

	// CleanFileAtGatePeak is file - file_dirty - file_writeback at the all-scope gate peak, the
	// reclaimable page cache the gate metric leaves out (also in peak_all.gate.snapshot).
	CleanFileAtGatePeak uint64 `json:"clean_file_at_gate_peak"`

	Baseline   MemSnapshot   `json:"baseline"`
	PeakAll    Peaks         `json:"peak_all"`
	PeakCalls  Peaks         `json:"peak_calls"`
	DeltaAll   Deltas        `json:"delta_all"`
	DeltaCalls Deltas        `json:"delta_calls"`
	Kernel     KernelFinal   `json:"kernel"`
	Scratch    ScratchReport `json:"scratch"`
	Heap       HeapReport    `json:"go_heap"`
	// HeapPartial is true when the child sent no final report (it was killed), so the Go heap
	// figures are lower bounds taken from its last heartbeat.
	HeapPartial bool `json:"go_heap_partial"`
	// HeapDeltaAll and HeapDeltaCalls are the Go heap/objects peaks minus the idle baseline.
	HeapDeltaAll   int64 `json:"go_heap_delta_all"`
	HeapDeltaCalls int64 `json:"go_heap_delta_calls"`

	Calls   []CallRecord  `json:"calls"`
	Marks   []Mark        `json:"marks"`
	Sampler SamplerHealth `json:"sampler"`
	Runtime RuntimeEnv    `json:"runtime"`
	Go      GoInfo        `json:"go"`
	Child   ChildExit     `json:"child"`
	Origin  OriginStats   `json:"origin,omitempty"`

	StartedUnixNano int64   `json:"started_unix_nano"`
	EndedUnixNano   int64   `json:"ended_unix_nano"`
	WallMS          float64 `json:"wall_ms"`
	// DriverTotalMS is the driver's wall time for the whole case: docker create, cp, start,
	// inspect and rm (set by the driver). It is what a run of the case costs end to end.
	DriverTotalMS float64 `json:"driver_total_ms,omitempty"`
	// ContainerWallMS is the driver's wall time around docker start (set by the driver).
	ContainerWallMS    float64 `json:"container_wall_ms,omitempty"`
	ContainerOOMKilled *bool   `json:"container_oom_killed,omitempty"`
	ContainerExit      *int    `json:"container_exit_code,omitempty"`
}

// FixtureSummary is a flat view of a fixture's manifest and the worker pack the case used.
type FixtureSummary struct {
	ID                 string         `json:"id"`
	Params             map[string]any `json:"params"`
	ObjectCount        int            `json:"object_count"`
	LargestObjectBytes int64          `json:"largest_object_bytes"`
	TipBytes           int64          `json:"tip_bytes"`
	// HostReplicaDeltaDepth is the longest delta chain of the HOST-SIDE replica of the depth-1
	// fetch (git verify-pack -v on a git CLI fetch). It is not measured from the pack the broker
	// installed in the container.
	HostReplicaDeltaDepth int   `json:"host_replica_delta_depth"`
	HostReplicaPackBytes  int64 `json:"host_replica_pack_bytes"`
	// InstalledDeltaDepth is the longest delta chain (and the histogram) of the pack the broker
	// installed, scanned from the on-disk pack in the container (see InstalledDepth); absent when
	// the case did not measure it. On the in-memory base it says n/a.
	InstalledDeltaDepth          *InstalledDepth `json:"installed_delta_depth,omitempty"`
	RefCount                     int             `json:"ref_count"`
	WorkerPack                   string          `json:"worker_pack,omitempty"`
	WorkerPackBytes              int64           `json:"worker_pack_bytes"`
	WorkerPackObjects            int             `json:"worker_pack_objects"`
	WorkerPackLargestObjectBytes int64           `json:"worker_pack_largest_object_bytes"`
}

// GoInfo is the Go runtime the child ran on.
type GoInfo struct {
	Version    string `json:"version"`
	GOOS       string `json:"goos"`
	GOARCH     string `json:"goarch"`
	NumCPU     int    `json:"num_cpu"`
	GOMAXPROCS int    `json:"gomaxprocs"`
	GOMEMLIMIT string `json:"gomemlimit"`
	GOGC       string `json:"gogc"`
	NumGC      uint32 `json:"num_gc"`
	TotalAlloc uint64 `json:"total_alloc_bytes"`
	Sys        uint64 `json:"sys_bytes"`
}

// OriginStats are the host server's counters for one case (set by the driver).
type OriginStats struct {
	UploadPackPOSTs  int64 `json:"upload_pack_posts"`
	ReceivePackPOSTs int64 `json:"receive_pack_posts"`
	BytesOut         int64 `json:"bytes_out"`
	AdvertGETs       int64 `json:"advert_gets"`
}

// ctlMsg is one line the child writes on the control pipe.
type ctlMsg struct {
	// K is oomadj, mark, callstart, callend, hb or final. oomadj is the child's first message: Adj
	// is /proc/self/oom_score_adj as read back after the write of 1000, and Err says why the write
	// or the read-back failed. It is its own message so that a child the kernel kills still told
	// the observer whether it was the preferred victim.
	K    string `json:"k"`
	Name string `json:"name,omitempty"`
	Ts   int64  `json:"ts"`
	Adj  int    `json:"adj,omitempty"`
	// Request is set on callstart for a whole-request window.
	Request bool `json:"request,omitempty"`
	// Phase is set on a mark that ends a phase (Env.PhaseMark): the observer keeps its running peaks
	// as of that message (PhasePeak).
	Phase bool `json:"phase,omitempty"`
	// Result, Err and Busy are set on callend.
	Result string `json:"result,omitempty"`
	Err    string `json:"err,omitempty"`
	Busy   bool   `json:"busy,omitempty"`
	// HeapObjects, HeapTotal and HeapLive carry the idle reading on the idle_end mark; HeapPeak and
	// HeapLivePeak carry the running peaks on a heartbeat.
	HeapObjects  uint64 `json:"heap_objects,omitempty"`
	HeapTotal    uint64 `json:"heap_total,omitempty"`
	HeapLive     uint64 `json:"heap_live,omitempty"`
	HeapPeak     uint64 `json:"heap_peak,omitempty"`
	HeapLivePeak uint64 `json:"heap_live_peak,omitempty"`
	// CallHeapPeak is the call's own Go heap/objects peak, set on callend.
	CallHeapPeak uint64       `json:"call_heap_peak,omitempty"`
	Final        *ChildReport `json:"final,omitempty"`
}
