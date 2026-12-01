//go:build brokermemevidence

// Package memevidence is the harness behind the broker memory evidence of issue #4910 (D5).
//
// It is built only with the brokermemevidence tag, so it has no effect on a normal build, lint
// or dead-code run. It holds three cooperating pieces, all driven by the case table in
// api/internal/pushbroker/memory_evidence_test.go and by scripts/broker-mem-evidence.sh:
//
//   - the observer, which is PID 1 inside the measurement container. It re-executes the test
//     binary as the case child, samples the container's cgroup v2 files, and emits one JSON
//     record (see Record) on stdout;
//   - the child session (Env and Run), which records the idle baseline, loads the worker packs,
//     runs the case and reports the Go heap and the phase markers;
//   - the host driver (Driver), which builds and serves the fixtures with git http-backend
//     outside any container and runs each case in its own container.
//
// The package depends on the standard library only, so the same source builds against the base
// tree (6e8d7ab5d) without touching that tree's go.mod.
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
	// EnvTmpBase is the directory the observer hands the child as TMPDIR and samples as the scratch.
	EnvTmpBase = "BME_TMP_BASE"
	// EnvControlBytes is the size of the scratch-write control, in bytes.
	EnvControlBytes = "BME_CONTROL_BYTES"
)

// Roles of the test binary.
const (
	RoleList     = "list"
	RoleObserver = "observer"
	RoleChild    = "child"
)

// Prefixes of the lines the test binary writes on stdout for the driver.
const (
	RecordPrefix = "BME_RECORD "
	CasesPrefix  = "BME_CASES "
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
	// Smoke marks a small proof-of-mechanism case that is not part of the full matrix.
	Smoke bool `json:"smoke"`
	// ControlBytes is the size of the scratch-write control (control cases only).
	ControlBytes int64 `json:"control_bytes,omitempty"`
	// Note is a free label carried into the record (for example how an input was sized).
	Note string `json:"note,omitempty"`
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
// with the git CLI. It is a replica, not the pack the broker received: upload-pack is the same,
// but the receiving side differs.
type HostReplica struct {
	PackBytes int64 `json:"pack_bytes"`
	Objects   int   `json:"objects"`
	// MaxDeltaDepth is the longest delta chain git verify-pack -v reported for the received pack.
	MaxDeltaDepth int `json:"max_delta_depth"`
	// ChainHistogram maps a chain length to the number of objects at that length.
	ChainHistogram map[int]int `json:"chain_histogram"`
	NonDelta       int         `json:"non_delta"`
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
	// DeltaDepthMeasured is HostReplica.MaxDeltaDepth, repeated at the top level for the record.
	DeltaDepthMeasured int                 `json:"delta_depth_measured"`
	HostReplica        HostReplica         `json:"host_replica"`
	Packs              map[string]PackInfo `json:"packs"`
	GitVersion         string              `json:"git_version"`
	BuiltAt            time.Time           `json:"built_at"`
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

	// MemStats is a few runtime.MemStats totals read at the end of the case.
	NumGC      uint32 `json:"num_gc"`
	TotalAlloc uint64 `json:"total_alloc_bytes"`
	Sys        uint64 `json:"sys_bytes"`
}

// PackUse records one worker pack the case loaded as a request body.
type PackUse struct {
	Fixture string `json:"fixture"`
	Kind    string `json:"kind"`
	Bytes   int64  `json:"bytes"`
	// Cap is the capacity of the loaded slice (io.ReadAll growth), which is what the heap holds.
	Cap int64 `json:"cap_bytes"`
}

// HeapReport is the Go heap as the child's 1 ms sampler saw it.
type HeapReport struct {
	// BaselineObjects and BaselineTotal are /memory/classes/heap/objects:bytes and
	// /memory/classes/total:bytes in the idle window.
	BaselineObjects uint64 `json:"baseline_objects_bytes"`
	BaselineTotal   uint64 `json:"baseline_total_bytes"`
	// Peak*All are over everything after the idle window (body loads included); Peak*Calls are
	// over the time at least one call was active.
	PeakObjectsAll   uint64 `json:"peak_objects_all_bytes"`
	PeakObjectsCalls uint64 `json:"peak_objects_calls_bytes"`
	PeakTotalAll     uint64 `json:"peak_total_all_bytes"`
	PeakTotalCalls   uint64 `json:"peak_total_calls_bytes"`
	Samples          int    `json:"samples"`
	// PeakObjectsAtUnixNano is when the all-scope objects peak happened.
	PeakObjectsAtUnixNano int64 `json:"peak_objects_at_unix_nano"`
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

// ScratchReport is the on-disk size of the scratch base directory as sampled.
type ScratchReport struct {
	Dir          string `json:"dir"`
	PeakBytes    int64  `json:"peak_bytes"`
	PeakAtUnixNs int64  `json:"peak_at_unix_nano"`
	Samples      int    `json:"samples"`
	MaxScanMS    int64  `json:"max_scan_ms"`
}

// ChildExit is how the case child ended.
type ChildExit struct {
	Code       int    `json:"code"`
	Signal     string `json:"signal,omitempty"`
	Killed     bool   `json:"killed"`
	WaitErr    string `json:"wait_err,omitempty"`
	OutputTail string `json:"output_tail,omitempty"`
}

// SamplerHealth reports how well the 10 ms sampler kept its cadence.
type SamplerHealth struct {
	Samples    int     `json:"samples"`
	MaxGapMS   float64 `json:"max_gap_ms"`
	IntervalMS float64 `json:"interval_ms"`
}

// RuntimeEnv is the container environment the case ran in.
type RuntimeEnv struct {
	Kernel     string `json:"kernel"`
	CgroupDir  string `json:"cgroup_dir"`
	MemoryMax  string `json:"memory_max"`
	SwapMax    string `json:"swap_max"`
	GOMEMLIMIT string `json:"gomemlimit"`
	PID        int    `json:"observer_pid"`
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

	// Outcome is ok, oom_killed, failed or invalid.
	Outcome string `json:"outcome"`
	// Valid is false when the case must be fixed and re-run (a missing counter, a busy refusal,
	// a case error that is not an OOM, requests not all active at the peak).
	Valid         bool   `json:"valid"`
	InvalidReason string `json:"invalid_reason,omitempty"`
	// OOMKilled is true when memory.events counted an oom_kill during the case.
	OOMKilled bool `json:"oom_killed"`

	Requests int `json:"requests"`
	// AllActiveAtGatePeak is true when every request window held the gate peak (calls scope).
	AllActiveAtGatePeak bool `json:"all_active_at_gate_peak"`

	// Fixture is the driver's flat summary of the case's first fixture (the full manifests are in
	// Fixtures): object count, largest object, tip bytes, measured delta depth, ref count and the
	// worker pack's size.
	Fixture  *FixtureSummary `json:"fixture,omitempty"`
	Fixtures []Manifest      `json:"fixtures"`
	Packs    []PackUse       `json:"packs"`
	Notes    map[string]any  `json:"notes,omitempty"`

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
	// DeltaDepthMeasured is from the host-side replica of the depth-1 fetch (git verify-pack -v).
	DeltaDepthMeasured           int    `json:"delta_depth_measured"`
	HostReplicaPackBytes         int64  `json:"host_replica_pack_bytes"`
	RefCount                     int    `json:"ref_count"`
	WorkerPack                   string `json:"worker_pack,omitempty"`
	WorkerPackBytes              int64  `json:"worker_pack_bytes"`
	WorkerPackObjects            int    `json:"worker_pack_objects"`
	WorkerPackLargestObjectBytes int64  `json:"worker_pack_largest_object_bytes"`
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
	// K is mark, callstart, callend, hb or final.
	K    string `json:"k"`
	Name string `json:"name,omitempty"`
	Ts   int64  `json:"ts"`
	// Request is set on callstart for a whole-request window.
	Request bool `json:"request,omitempty"`
	// Result, Err and Busy are set on callend.
	Result string `json:"result,omitempty"`
	Err    string `json:"err,omitempty"`
	Busy   bool   `json:"busy,omitempty"`
	// HeapObjects and HeapTotal carry the idle reading on the idle_end mark and the running peaks
	// on a heartbeat.
	HeapObjects uint64 `json:"heap_objects,omitempty"`
	HeapTotal   uint64 `json:"heap_total,omitempty"`
	HeapPeak    uint64 `json:"heap_peak,omitempty"`
	// CallHeapPeak is the call's own Go heap/objects peak, set on callend.
	CallHeapPeak uint64       `json:"call_heap_peak,omitempty"`
	Final        *ChildReport `json:"final,omitempty"`
}
