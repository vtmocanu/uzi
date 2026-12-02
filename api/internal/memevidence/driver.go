//go:build brokermemevidence

package memevidence

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultImage is the api/Dockerfile runtime base, pinned by digest. It carries no shell and
// nothing else a case could lean on, and its /tmp is a plain directory on the container's overlay.
const DefaultImage = "gcr.io/distroless/static-debian12:nonroot@sha256:1b7b9f0f0e0a1d2155f531db587cc48ec26aaf97ab64364225f5bf18a054e66a"

// FallbackImage is the local scratch image used when DefaultImage cannot be pulled.
const FallbackImage = "bme-static"

const (
	// DefaultMemoryLimit is the container memory limit when none is given: 1 GiB.
	DefaultMemoryLimit = "1g"
	// scratchMountPath is where the per-case host directory is bind-mounted inside the container;
	// it is the child's TMPDIR, so the broker's scratch lives on it.
	scratchMountPath = "/bme-scratch"
	// cpuPeriod is the CFS period docker uses for --cpus.
	cpuPeriod = 100000
)

// Driver runs evidence cases, one container each, against fixtures served from the host.
type Driver struct {
	// Dir is the evidence working directory (fixtures, logs, results).
	Dir string
	// Tree is base or candidate, SHA the git commit the binary was built from.
	Tree, SHA string
	// SourceDirty says the source of the binary differs from SHA (a dirty tree, or the base tree
	// plus the harness overlay), and SourceNote says what. Both go into every record.
	SourceDirty bool
	SourceNote  string
	// Bins lists the static test binaries copied into the containers (the broker, the handler and
	// the service packages each build their own): every case runs in the binary that listed it.
	Bins []string
	// Image is the container image reference.
	Image string
	// MemoryLimit is the container's --memory value (for example 1g or 8g); --memory-swap is set
	// equal to it and GOMEMLIMIT to floor(0.9 x limit). Empty means DefaultMemoryLimit.
	MemoryLimit string
	// CPUs is the container's --cpus value; empty leaves the container CPU-unlimited.
	CPUs string
	// ScratchScan also runs the observer's own in-cgroup walk of the scratch (see EnvScratchScan).
	ScratchScan bool
	// ScratchTotalBytes and ScratchRequestBytes ask for the broker scratch budget (see
	// EnvScratchTotalBytes): both zero leaves the broker on its unconfigured default; otherwise both
	// are positive and the request is at most the total. The candidate tree only.
	ScratchTotalBytes, ScratchRequestBytes int64
	// Results is the JSON-lines file records are appended to.
	Results string
	// CaseTimeout bounds one container.
	CaseTimeout time.Duration
	// Port is the origin's TCP port; 0 picks a free one.
	Port int
	// PG configures the Postgres container a case with CaseSpec.Postgres needs (see postgres.go).
	PG PGConfig
	// Log receives progress lines.
	Log func(format string, args ...any)

	builder *Builder
	imageID string
	digest  string

	limitBytes, gomemlimit int64
	cpuMax                 string // the cpu.max a --cpus value gives, "" when unset
	binSHA                 map[string]string
}

var (
	reMemLimit = regexp.MustCompile(`^([0-9]+)([bBkKmMgG]?)$`)
	reCPUs     = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]{1,9}))?$`)
)

// ParseMemoryLimit parses a docker --memory value: digits and an optional b, k, m or g (powers of
// 1024). It returns the limit in bytes and GOMEMLIMIT, which is floor(0.9 x limit).
func ParseMemoryLimit(s string) (limit, gomemlimit int64, err error) {
	m := reMemLimit.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, fmt.Errorf("memory limit %q: want digits and an optional b, k, m or g (for example 1g, 8g, 512m)", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("memory limit %q: %w", s, err)
	}
	shift := map[string]uint{"": 0, "b": 0, "k": 10, "m": 20, "g": 30}[strings.ToLower(m[2])]
	if n > (1<<50)>>shift {
		return 0, 0, fmt.Errorf("memory limit %q is out of range", s)
	}
	limit = n << shift
	if limit < 64<<20 {
		return 0, 0, fmt.Errorf("memory limit %q is below 64m", s)
	}
	return limit, limit/10*9 + limit%10*9/10, nil
}

// cpuMaxFor is the cpu.max a docker --cpus value gives inside the container: quota and period of
// 100000, the quota being cpus x period rounded down.
func cpuMaxFor(cpus string) (string, error) {
	m := reCPUs.FindStringSubmatch(cpus)
	if m == nil {
		return "", fmt.Errorf("cpus %q: want a positive number such as 2 or 1.5", cpus)
	}
	whole, _ := strconv.ParseInt(m[1], 10, 64)
	nano, _ := strconv.ParseInt((m[2] + "000000000")[:9], 10, 64) // the fraction in billionths
	quota := whole*cpuPeriod + nano*cpuPeriod/1_000_000_000
	if quota <= 0 {
		return "", fmt.Errorf("cpus %q: must be positive", cpus)
	}
	return fmt.Sprintf("%d %d", quota, cpuPeriod), nil
}

// NewDriver fills the defaults.
func NewDriver(d Driver) (*Driver, error) {
	if d.Dir == "" {
		return nil, errors.New("memevidence: the working directory is required")
	}
	var err error
	// The per-case scratch directory is bind-mounted into the container, which needs an absolute path.
	if d.Dir, err = filepath.Abs(d.Dir); err != nil {
		return nil, err
	}
	if d.MemoryLimit == "" {
		d.MemoryLimit = DefaultMemoryLimit
	}
	if d.limitBytes, d.gomemlimit, err = ParseMemoryLimit(d.MemoryLimit); err != nil {
		return nil, err
	}
	if d.CPUs != "" {
		if d.cpuMax, err = cpuMaxFor(d.CPUs); err != nil {
			return nil, err
		}
	}
	if err := ValidateScratchBudget(d.ScratchTotalBytes, d.ScratchRequestBytes); err != nil {
		return nil, err
	}
	if d.ScratchTotalBytes > 0 && d.Tree == "base" {
		return nil, errors.New("--scratch-total and --scratch-request are candidate-only: the base tree's broker (6e8d7ab5d, the in-memory store) has no pushbroker.ConfigureScratch to boot a scratch with")
	}
	if d.Log == nil {
		d.Log = func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	}
	if d.Image == "" {
		d.Image = DefaultImage
	}
	if d.CaseTimeout == 0 {
		d.CaseTimeout = 40 * time.Minute
	}
	if d.Results == "" {
		d.Results = filepath.Join(d.Dir, "results-"+d.Tree+".jsonl")
	}
	d.builder, err = NewBuilder(filepath.Join(d.Dir, "fixtures"), d.Log)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(d.Dir, "logs"), 0o755); err != nil {
		return nil, err
	}
	return &d, nil
}

// Builder returns the driver's fixture builder.
func (d *Driver) Builder() *Builder { return d.builder }

// ListCases runs every test binary on the host in its list role and returns the case table: each
// binary's cases in the order it lists them, binaries in the order given. A case id must be unique
// across the binaries, and each spec records the binary that listed it (CaseSpec.Bin).
func (d *Driver) ListCases(ctx context.Context) ([]CaseSpec, error) {
	var all []CaseSpec
	seen := map[string]string{}
	for _, bin := range d.Bins {
		specs, err := d.listOne(ctx, bin)
		if err != nil {
			return nil, err
		}
		for i := range specs {
			if prev, dup := seen[specs[i].ID]; dup {
				return nil, fmt.Errorf("case id %q is registered by both %s and %s", specs[i].ID, prev, bin)
			}
			seen[specs[i].ID] = bin
			specs[i].Bin = bin
		}
		all = append(all, specs...)
	}
	if len(all) == 0 {
		return nil, errors.New("no test binary given (-bin)")
	}
	return all, nil
}

func (d *Driver) listOne(ctx context.Context, bin string) ([]CaseSpec, error) {
	cmd := exec.CommandContext(ctx, bin, "-test.run", "^TestBrokerMemEvidence$", "-test.count=1")
	cmd.Env = append(os.Environ(), EnvEnable+"=1", EnvRole+"="+RoleList)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("list the cases with %s: %w: %s", bin, err, errb.String())
	}
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), CasesPrefix); ok {
			var specs []CaseSpec
			if err := json.Unmarshal([]byte(rest), &specs); err != nil {
				return nil, fmt.Errorf("parse the case list of %s: %w", bin, err)
			}
			return specs, nil
		}
	}
	return nil, fmt.Errorf("the test binary %s printed no case list", bin)
}

// Select returns the cases whose id matches re, in table order.
func Select(specs []CaseSpec, re *regexp.Regexp) []CaseSpec {
	var out []CaseSpec
	for _, s := range specs {
		if re.MatchString(s.ID) {
			out = append(out, s)
		}
	}
	return out
}

// Prepare builds every fixture and worker pack the case needs.
func (d *Driver) Prepare(ctx context.Context, spec CaseSpec) error {
	for _, u := range spec.Fixtures {
		if _, err := d.builder.Ensure(ctx, u.Fixture); err != nil {
			return err
		}
		if u.Pack != "" {
			if _, err := d.builder.EnsurePack(ctx, u.Fixture, u.Pack); err != nil {
				return err
			}
		}
	}
	return nil
}

// Run runs every selected case, one container at a time, and appends one record per case to the
// results file. It returns the records. A case that cannot even start is recorded as invalid.
func (d *Driver) Run(ctx context.Context, specs []CaseSpec) ([]*Record, error) {
	if len(specs) == 0 {
		return nil, errors.New("no case matches")
	}
	if err := d.ensureImage(ctx); err != nil {
		return nil, err
	}
	var err error
	d.binSHA = map[string]string{}
	for _, spec := range specs {
		if _, done := d.binSHA[spec.Bin]; done {
			continue
		}
		if d.binSHA[spec.Bin], err = fileSHA256(spec.Bin); err != nil {
			return nil, fmt.Errorf("the test binary: %w", err)
		}
	}
	origin, err := StartOrigin(filepath.Join(d.Dir, "fixtures"), d.Port)
	if err != nil {
		return nil, err
	}
	defer origin.Close()
	d.Log("origin serving the fixtures at %s", origin.URL())
	d.Log("memory limit %s (%d B, swap equal), GOMEMLIMIT %d, cpus %q; source dirty=%v",
		d.MemoryLimit, d.limitBytes, d.gomemlimit, d.CPUs, d.SourceDirty)
	for bin, sum := range d.binSHA {
		d.Log("binary %s sha256 %s", bin, sum)
	}

	// One Postgres container for the whole run, when any selected case needs a database. It is
	// started once, its template database migrated once with the binary of the first such case, and
	// every case gets its own copy.
	var pg *pgServer
	for _, spec := range specs {
		if !spec.Postgres {
			continue
		}
		if pg, err = d.startPostgres(ctx, spec.Bin); err != nil {
			return nil, fmt.Errorf("postgres: %w", err)
		}
		defer pg.stop()
		break
	}

	var recs []*Record
	for i, spec := range specs {
		d.Log("[%d/%d] case %s (%s, %s)", i+1, len(specs), spec.ID, spec.Group, spec.Path)
		var rec *Record
		var refs []FixtureRefs
		err := d.Prepare(ctx, spec)
		if err != nil {
			rec = d.failRecord(spec, "invalid", "fixture preparation failed: "+err.Error())
		} else if refs, err = d.resetRefs(ctx, spec); err != nil {
			rec = d.failRecord(spec, "invalid", "resetting the fixture refs failed: "+err.Error())
		} else {
			origin.ResetStats()
			t0 := time.Now()
			rec, err = d.runContainer(ctx, spec, i, origin, pg)
			if err != nil {
				rec = d.failRecord(spec, "invalid", "container run failed: "+err.Error())
			}
			rec.DriverTotalMS = float64(time.Since(t0)) / 1e6
			rec.Origin = origin.Stats()
			rec.FixtureRefs = refs
		}
		d.attachFixtures(spec, rec)
		if err := d.append(rec, spec.Bin); err != nil {
			return recs, err
		}
		recs = append(recs, rec)
		d.Log("    -> %s", Summary(rec))
		if ctx.Err() != nil {
			return recs, ctx.Err()
		}
	}
	return recs, nil
}

// Summary is the one-line form of a record for progress output: the raw memory.peak, the anon and
// file-backed split at the sampled memory.current peak, the reclaim and OOM counters, and the Go
// heap (allocated and live) beside the cgroup figures.
func Summary(r *Record) string {
	mib := func(v int64) string { return strconv.FormatFloat(float64(v)/(1<<20), 'f', 1, 64) }
	ev := r.Kernel.Events
	at := r.PeakAll.Current.Snapshot
	// What a case measured besides the whole-case peaks: the installed pack's delta depth (the host
	// replica's is in the fixture) and the peaks up to each phase marker.
	var extra strings.Builder
	if d := r.InstalledDepth; d != nil {
		fmt.Fprintf(&extra, " | installed_depth=%q", d.Status)
		if d.Status == InstalledMeasured {
			fmt.Fprintf(&extra, " max=%d", d.Max)
		}
		if r.Fixture != nil {
			fmt.Fprintf(&extra, " (host replica %d)", r.Fixture.HostReplicaDeltaDepth)
		}
		if d.Err != "" {
			fmt.Fprintf(&extra, " err=%s", d.Err)
		}
	}
	for _, p := range r.Phases {
		fmt.Fprintf(&extra, " | phase %s: gateΔ=%sMiB heapΔ=%sMiB", p.Name, mib(p.GateDelta), mib(p.HeapDeltaObjects))
	}
	return fmt.Sprintf("outcome=%s valid=%v wall=%.1fs total=%.1fs limit=%s gomemlimit=%d | memory.peak=%sMiB anon@peak=%sMiB file@peak=%sMiB "+
		"events[high=%d max=%d oom=%d oom_kill=%d] pgscan=%d pgsteal=%d gateΔ=%sMiB | heap allocΔ=%sMiB live-peak=%sMiB | scratch_peak=%sMiB (%s) %s%s",
		r.Outcome, r.Valid, r.WallMS/1000, r.DriverTotalMS/1000, r.Config.MemoryLimit, r.Config.GOMEMLIMITBytes,
		mib(int64(r.Kernel.MemoryPeak)), mib(int64(at.Anon)), mib(int64(at.File)),
		ev["high"], ev["max"], ev["oom"], ev["oom_kill"], r.Kernel.Pgscan, r.Kernel.Pgsteal, mib(r.DeltaAll.Gate),
		mib(r.HeapDeltaAll), mib(int64(r.Heap.PeakLiveAll)), mib(r.Scratch.PeakBytes), r.Scratch.Method, r.InvalidReason, extra.String())
}

func (d *Driver) failRecord(spec CaseSpec, outcome, reason string) *Record {
	return &Record{
		Schema: SchemaVersion, CaseID: spec.ID, Group: spec.Group, Path: spec.Path,
		Selftest: spec.Selftest, ExcludedFromGate: spec.Selftest, Smoke: spec.Smoke, Requests: spec.Requests,
		Note: spec.Note, Outcome: outcome, InvalidReason: reason,
		Fixtures: []Manifest{}, Packs: []PackUse{}, Calls: []CallRecord{}, Marks: []Mark{},
	}
}

// resetRefs deletes, in every fixture repository the case uses, the refs the cases before it pushed,
// and checks that what remains is what the fixture was built with. The per-fixture counts go into
// the record: they are the ref advertisement the case's fetches really saw.
func (d *Driver) resetRefs(ctx context.Context, spec CaseSpec) ([]FixtureRefs, error) {
	var out []FixtureRefs
	seen := map[string]bool{}
	for _, u := range spec.Fixtures {
		if seen[u.Fixture] {
			continue
		}
		seen[u.Fixture] = true
		m, err := d.builder.loadManifest(u.Fixture)
		if err != nil {
			return nil, err
		}
		removed, left, err := d.builder.ResetRefs(ctx, u.Fixture)
		if err != nil {
			return nil, fmt.Errorf("fixture %s: %w", u.Fixture, err)
		}
		if left != m.RefCount {
			return nil, fmt.Errorf("fixture %s advertises %d refs after the reset but was built with %d", u.Fixture, left, m.RefCount)
		}
		out = append(out, FixtureRefs{Fixture: u.Fixture, Removed: removed, AtStart: left, Manifest: m.RefCount})
	}
	return out, nil
}

// fileSHA256 is the hex sha256 of a file.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (d *Driver) append(rec *Record, bin string) error {
	rec.Tree, rec.GitSHA, rec.Image, rec.Digest, rec.ImageID = d.Tree, d.SHA, d.Image, d.digest, d.imageID
	rec.Config = RunConfig{
		MemoryLimit: d.MemoryLimit, MemoryLimitBytes: d.limitBytes, MemorySwapBytes: d.limitBytes,
		GOMEMLIMITBytes: d.gomemlimit, CPUs: d.CPUs, ContainerUser: d.containerUser(),
	}
	rec.Build = BuildInfo{BinarySHA256: d.binSHA[bin], SourceDirty: d.SourceDirty, SourceNote: d.SourceNote}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(d.Results, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// attachFixtures fills the record's fixture manifests and flat summary from the driver's own
// copies when the child could not report them (a killed child sends nothing).
func (d *Driver) attachFixtures(spec CaseSpec, rec *Record) {
	if len(rec.Fixtures) == 0 {
		seen := map[string]bool{}
		for _, u := range spec.Fixtures {
			if seen[u.Fixture] {
				continue
			}
			seen[u.Fixture] = true
			if m, err := d.builder.loadManifest(u.Fixture); err == nil {
				rec.Fixtures = append(rec.Fixtures, *m)
			}
		}
	}
	if len(spec.Fixtures) == 0 {
		return
	}
	first := spec.Fixtures[0]
	for _, m := range rec.Fixtures {
		if m.ID != first.Fixture {
			continue
		}
		s := &FixtureSummary{
			ID: m.ID, Params: m.Params, ObjectCount: m.ObjectCount, LargestObjectBytes: m.LargestObjectBytes,
			TipBytes: m.TipBytes, HostReplicaDeltaDepth: m.HostReplica.MaxDeltaDepth, HostReplicaPackBytes: m.HostReplica.PackBytes,
			InstalledDeltaDepth: rec.InstalledDepth, RefCount: m.RefCount,
		}
		if p, ok := m.Packs[first.Pack]; ok {
			s.WorkerPack, s.WorkerPackBytes, s.WorkerPackObjects, s.WorkerPackLargestObjectBytes = first.Pack, p.Bytes, p.Objects, p.LargestObjectBytes
		}
		rec.Fixture = s
		return
	}
}

var reName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// containerUser is the --user of every container: the host user, so the files the broker writes
// into the bind-mounted scratch are the host user's own, readable by the host-side sampler and
// removable by the driver without privileges. Nothing the cases do needs root or the image user.
func (d *Driver) containerUser() string {
	return strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
}

// caseScratchDir makes the fresh, empty host directory case n bind-mounts as its scratch (under
// <Dir>/casetmp, one per case) and returns it with the function that removes it. Nothing outside
// <Dir>/casetmp is ever removed.
func (d *Driver) caseScratchDir(spec CaseSpec, seq int) (dir string, remove func(), err error) {
	root := filepath.Join(d.Dir, "casetmp")
	dir = filepath.Join(root, fmt.Sprintf("%s-%d", reName.ReplaceAllString(spec.ID, "_"), seq))
	if !strings.HasPrefix(dir, root+string(os.PathSeparator)) || strings.ContainsAny(dir, ",:") {
		return "", nil, fmt.Errorf("refusing the scratch directory %q", dir)
	}
	remove = func() { _ = os.RemoveAll(dir) }
	remove() // fresh: a leftover of an earlier run of the same case and sequence number is gone
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	return dir, remove, nil
}

// hostScratchSampler walks the host side of the scratch bind mount while the container runs and
// keeps the peak allocated size (st_blocks x 512). The walk costs the measured cgroup nothing: it
// runs in the driver, outside the container. A walk takes real time on a big tree, so a very short
// peak between two walks can be missed: the peak is a lower bound, and MaxScanMS says how long the
// longest walk took.
type hostScratchSampler struct {
	stop, done chan struct{}
	rep        ScanReport
}

func startHostScratchSampler(dir string) *hostScratchSampler {
	h := &hostScratchSampler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(h.done)
		for {
			t0 := time.Now()
			n, _ := allocatedBytes(dir)
			took := time.Since(t0)
			h.rep.Samples++
			if n > h.rep.PeakBytes {
				h.rep.PeakBytes, h.rep.PeakAtUnixNs = n, time.Now().UnixNano()
			}
			h.rep.MaxScanMS = max(h.rep.MaxScanMS, took.Milliseconds())
			select {
			case <-h.stop:
				return
			case <-time.After(max(scratchEvery, 4*took)):
			}
		}
	}()
	return h
}

// Stop ends the sampler and returns what it saw.
func (h *hostScratchSampler) Stop() ScanReport {
	close(h.stop)
	<-h.done
	return h.rep
}

// originCAPath is where a case that uses the origin's https listener finds the run's CA.
const originCAPath = "/bme-origin-ca.pem"

// writeOriginCA writes the origin's CA certificate to <Dir>/origin-ca.pem (world readable: the
// container runs as the host user, but the file is public anyway) and returns its absolute path.
func (d *Driver) writeOriginCA(origin *Origin) (string, error) {
	path := filepath.Join(d.Dir, "origin-ca.pem")
	if strings.ContainsAny(path, ",") {
		return "", fmt.Errorf("refusing the CA path %q", path)
	}
	return path, os.WriteFile(path, origin.CAPEM(), 0o644)
}

// scratchBudgetArgs are the container's -e arguments for the scratch budget a run asked for; none
// when it asked for none, which leaves the broker on its unconfigured default.
func (d *Driver) scratchBudgetArgs() []string {
	if d.ScratchTotalBytes <= 0 {
		return nil
	}
	return []string{
		"-e", EnvScratchTotalBytes + "=" + strconv.FormatInt(d.ScratchTotalBytes, 10),
		"-e", EnvScratchRequestBytes + "=" + strconv.FormatInt(d.ScratchRequestBytes, 10),
	}
}

// runContainer runs one case in its own container and returns the observer's record.
func (d *Driver) runContainer(ctx context.Context, spec CaseSpec, seq int, origin *Origin, pg *pgServer) (*Record, error) {
	name := fmt.Sprintf("bme-%s-%d", reName.ReplaceAllString(spec.ID, "_"), seq)
	if !strings.HasPrefix(name, "bme-") {
		return nil, fmt.Errorf("refusing a container name outside the bme- namespace: %s", name)
	}
	scratchDir, removeScratch, err := d.caseScratchDir(spec, seq)
	if err != nil {
		return nil, fmt.Errorf("scratch directory: %w", err)
	}
	defer removeScratch()
	// A case that needs a database gets its own copy of the migrated template, so cases never see
	// one another's rows, and the copy is dropped when the case is done.
	var caseDB *pgCase
	if spec.Postgres {
		if pg == nil {
			return nil, errors.New("the case needs Postgres but none was started")
		}
		if caseDB, err = pg.createCaseDB(ctx, spec, seq); err != nil {
			return nil, fmt.Errorf("case database: %w", err)
		}
		defer caseDB.drop()
	}
	// Only a container of this namespace and exact name is ever removed.
	_ = d.docker(ctx, nil, nil, "rm", "-f", "-v", name)
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = d.docker(rmCtx, nil, nil, "rm", "-f", "-v", name)
	}()

	args := []string{
		"create", "--name", name, "--network", "host",
		"--memory", d.MemoryLimit, "--memory-swap", d.MemoryLimit,
		"--user", d.containerUser(),
		"--mount", "type=bind,source=" + scratchDir + ",target=" + scratchMountPath,
		"-e", "GOMEMLIMIT=" + strconv.FormatInt(d.gomemlimit, 10),
		"-e", EnvEnable + "=1", "-e", EnvRole + "=" + RoleObserver, "-e", EnvCase + "=" + spec.ID,
		"-e", EnvOrigin + "=" + origin.URL(), "-e", EnvTmpBase + "=" + scratchMountPath,
		"-e", EnvMemLimitBytes + "=" + strconv.FormatInt(d.limitBytes, 10),
		"-e", EnvExpectMemoryMax + "=" + strconv.FormatInt(d.limitBytes, 10),
		"-e", EnvExpectSwapMax + "=0", // --memory-swap equal to --memory leaves no swap
		"-e", EnvExpectGoMemLimit + "=" + strconv.FormatInt(d.gomemlimit, 10),
	}
	if d.CPUs != "" {
		args = append(args, "--cpus", d.CPUs, "-e", EnvExpectCPUMax+"="+d.cpuMax)
	}
	if d.ScratchScan {
		args = append(args, "-e", EnvScratchScan+"=1")
	}
	args = append(args, d.scratchBudgetArgs()...)
	if spec.ControlBytes > 0 {
		args = append(args, "-e", EnvControlBytes+"="+strconv.FormatInt(spec.ControlBytes, 10))
	}
	if caseDB != nil {
		args = append(args, "-e", EnvDatabaseURL+"="+caseDB.dsn)
	}
	if spec.TLSOrigin {
		// The container trusts the run's CA and nothing else for this case: a read-only mount of the
		// CA certificate and SSL_CERT_FILE, which Go's root pool reads on Linux.
		ca, err := d.writeOriginCA(origin)
		if err != nil {
			return nil, fmt.Errorf("origin CA: %w", err)
		}
		args = append(args, "--mount", "type=bind,source="+ca+",target="+originCAPath+",readonly",
			"-e", "SSL_CERT_FILE="+originCAPath, "-e", EnvOriginTLS+"="+origin.TLSURL())
	}
	args = append(args, d.Image, "/evidence.test", "-test.run", "^TestBrokerMemEvidence$",
		"-test.count=1", "-test.timeout=60m", "-test.v")
	if err := d.docker(ctx, nil, os.Stderr, args...); err != nil {
		return nil, fmt.Errorf("docker create: %w", err)
	}
	if err := d.docker(ctx, nil, os.Stderr, "cp", spec.Bin, name+":/evidence.test"); err != nil {
		return nil, fmt.Errorf("docker cp: %w", err)
	}

	logBase := filepath.Join(d.Dir, "logs", fmt.Sprintf("%s-%s-%d", d.Tree, reName.ReplaceAllString(spec.ID, "_"), seq))
	errLog, err := os.Create(logBase + ".stderr.log")
	if err != nil {
		return nil, err
	}
	defer errLog.Close()
	var stdout bytes.Buffer

	runCtx, cancel := context.WithTimeout(ctx, d.CaseTimeout)
	defer cancel()
	scratchWalk := startHostScratchSampler(scratchDir)
	started := time.Now()
	runErr := d.docker(runCtx, &stdout, errLog, "start", "-a", name)
	wall := time.Since(started)
	hostScratch := scratchWalk.Stop()
	_ = os.WriteFile(logBase+".stdout.log", stdout.Bytes(), 0o644)

	var oomKilled bool
	var exit int
	if out, err := d.dockerOut(ctx, "inspect", "-f", "{{.State.OOMKilled}} {{.State.ExitCode}}", name); err == nil {
		f := strings.Fields(out)
		if len(f) == 2 {
			oomKilled = f[0] == "true"
			exit, _ = strconv.Atoi(f[1])
		}
	}

	rec, perr := parseRecord(&stdout)
	if perr != nil {
		why := "no record from the observer: " + perr.Error()
		timedOut := runCtx.Err() != nil
		if timedOut {
			why = "the case hit the " + d.CaseTimeout.String() + " container timeout; " + why
		} else if runErr != nil {
			why += " (docker start: " + runErr.Error() + ")"
		}
		switch {
		case oomKilled && !timedOut && !spec.Selftest:
			// The kernel OOM-killed the container and took the observer with it, so no record came
			// back. That is an OOM outcome, not an invalid case: the runtime's own verdict stands,
			// with every cgroup figure absent. (The self-test must show oom_kill in the observer's
			// record, so for it the loss of the observer is a failure of the self-test.)
			rec = d.failRecord(spec, "oom_killed", "")
			rec.Valid, rec.OOMKilled, rec.ObserverLost = true, true, true
			rec.Note = strings.TrimSpace(rec.Note + " [the container was OOM-killed and the observer returned no record: " + why + "]")
		case oomKilled && !timedOut:
			rec = d.failRecord(spec, "invalid", "the self-test's OOM kill took the observer too, so no oom_kill counter was recorded: "+why)
		default:
			rec = d.failRecord(spec, "invalid", why)
		}
	}
	rec.ContainerWallMS = float64(wall) / 1e6
	rec.ContainerOOMKilled, rec.ContainerExit = &oomKilled, &exit
	if caseDB != nil {
		rec.Postgres = caseDB.info()
	}

	// The scratch is sampled from the host side of the bind mount: it is the peak the record
	// reports. An observer scan (BME_SCRATCH_SCAN=1), when it ran, stays in InCgroupScan.
	rec.Scratch.HostDir = scratchDir
	rec.Scratch.Method = "host-bind-mount-walk"
	rec.Scratch.PeakBytes, rec.Scratch.PeakAtUnixNs = hostScratch.PeakBytes, hostScratch.PeakAtUnixNs
	rec.Scratch.Samples, rec.Scratch.MaxScanMS = hostScratch.Samples, hostScratch.MaxScanMS
	if rec.Scratch.Dir == "" {
		rec.Scratch.Dir = scratchMountPath
		rec.Scratch.Placement = "bind mount of a fresh host directory at " + scratchMountPath + " (the observer returned no record to confirm it)"
	}
	return rec, nil
}

func parseRecord(r io.Reader) (*Record, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadString('\n')
		if rest, ok := strings.CutPrefix(line, RecordPrefix); ok {
			var rec Record
			if jerr := json.Unmarshal([]byte(rest), &rec); jerr != nil {
				return nil, fmt.Errorf("the record is not valid JSON: %w", jerr)
			}
			return &rec, nil
		}
		if err != nil {
			return nil, errors.New("the observer printed no " + strings.TrimSpace(RecordPrefix) + " line")
		}
	}
}

// docker runs the docker CLI. stdout and stderr may be nil.
func (d *Driver) docker(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

func (d *Driver) dockerOut(ctx context.Context, args ...string) (string, error) {
	var out bytes.Buffer
	if err := d.docker(ctx, &out, nil, args...); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// ensureImage makes the image available (pulling it, or building the scratch fallback) and
// records its digest and id.
func (d *Driver) ensureImage(ctx context.Context) error {
	have := func() bool { return d.docker(ctx, nil, nil, "image", "inspect", d.Image) == nil }
	if !have() {
		d.Log("pulling %s", d.Image)
		if err := d.docker(ctx, nil, os.Stderr, "pull", "--quiet", d.Image); err != nil {
			if d.Image != DefaultImage {
				return fmt.Errorf("image %s is not available: %w", d.Image, err)
			}
			d.Log("the pull failed (%v): falling back to a local FROM scratch image %s", err, FallbackImage)
			if err := d.buildFallback(ctx); err != nil {
				return err
			}
			d.Image = FallbackImage
		}
	}
	id, err := d.dockerOut(ctx, "image", "inspect", "-f", "{{.Id}}", d.Image)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", d.Image, err)
	}
	d.imageID = id
	if _, dg, ok := strings.Cut(d.Image, "@"); ok {
		d.digest = dg
	} else if out, err := d.dockerOut(ctx, "image", "inspect", "-f", "{{index .RepoDigests 0}}", d.Image); err == nil {
		d.digest = out
	} else {
		d.digest = d.imageID // a local image has no registry digest: its id is its identity
	}
	d.Log("image %s digest %s id %s", d.Image, d.digest, d.imageID)
	return nil
}

// buildFallback imports an empty filesystem as the bme-static image. Every container runs as the
// host user (Driver.containerUser) with its scratch bind-mounted at scratchMountPath and handed to
// the child as TMPDIR, so the image needs nothing of its own: no user, no /tmp, no shell.
func (d *Driver) buildFallback(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "docker", "import", "-", FallbackImage)
	// An empty tar archive is two zero blocks.
	cmd.Stdin = bytes.NewReader(make([]byte, 1024))
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
