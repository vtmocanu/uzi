//go:build brokermemevidence

package memevidence

import (
	"bufio"
	"bytes"
	"context"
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
	// memLimit and gomemlimit are the measured process's limits: 1 GiB, with GOMEMLIMIT at 90%.
	memLimit   = "1g"
	gomemlimit = "966367641"
)

// Driver runs evidence cases, one container each, against fixtures served from the host.
type Driver struct {
	// Dir is the evidence working directory (fixtures, logs, results).
	Dir string
	// Tree is base or candidate, SHA the git commit the binary was built from.
	Tree, SHA string
	// Bin is the static test binary copied into every container.
	Bin string
	// Image is the container image reference.
	Image string
	// Results is the JSON-lines file records are appended to.
	Results string
	// CaseTimeout bounds one container.
	CaseTimeout time.Duration
	// Port is the origin's TCP port; 0 picks a free one.
	Port int
	// Log receives progress lines.
	Log func(format string, args ...any)

	builder *Builder
	imageID string
	digest  string
}

// NewDriver fills the defaults.
func NewDriver(d Driver) (*Driver, error) {
	if d.Dir == "" {
		return nil, errors.New("memevidence: the working directory is required")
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
	var err error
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

// ListCases runs the test binary on the host in its list role and returns the case table.
func (d *Driver) ListCases(ctx context.Context) ([]CaseSpec, error) {
	cmd := exec.CommandContext(ctx, d.Bin, "-test.run", "^TestBrokerMemEvidence$", "-test.count=1")
	cmd.Env = append(os.Environ(), EnvEnable+"=1", EnvRole+"="+RoleList)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("list the cases with %s: %w: %s", d.Bin, err, errb.String())
	}
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), CasesPrefix); ok {
			var specs []CaseSpec
			if err := json.Unmarshal([]byte(rest), &specs); err != nil {
				return nil, fmt.Errorf("parse the case list: %w", err)
			}
			return specs, nil
		}
	}
	return nil, errors.New("the test binary printed no case list")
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
	if _, err := os.Stat(d.Bin); err != nil {
		return nil, fmt.Errorf("the test binary: %w", err)
	}
	origin, err := StartOrigin(filepath.Join(d.Dir, "fixtures"), d.Port)
	if err != nil {
		return nil, err
	}
	defer origin.Close()
	d.Log("origin serving the fixtures at %s", origin.URL())

	var recs []*Record
	for i, spec := range specs {
		d.Log("[%d/%d] case %s (%s, %s)", i+1, len(specs), spec.ID, spec.Group, spec.Path)
		var rec *Record
		if err := d.Prepare(ctx, spec); err != nil {
			rec = d.failRecord(spec, "invalid", "fixture preparation failed: "+err.Error())
		} else {
			origin.ResetStats()
			t0 := time.Now()
			rec, err = d.runContainer(ctx, spec, i, origin)
			if err != nil {
				rec = d.failRecord(spec, "invalid", "container run failed: "+err.Error())
			}
			rec.DriverTotalMS = float64(time.Since(t0)) / 1e6
			rec.Origin = origin.Stats()
		}
		d.attachFixtures(spec, rec)
		if err := d.append(rec); err != nil {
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

// Summary is the one-line form of a record for progress output.
func Summary(r *Record) string {
	mib := func(v int64) string { return strconv.FormatFloat(float64(v)/(1<<20), 'f', 1, 64) }
	return fmt.Sprintf("outcome=%s valid=%v wall=%.1fs total=%.1fs heapΔ=%sMiB gateΔ=%sMiB memory.peak=%sMiB oom_kill=%v scratch_peak=%sMiB %s",
		r.Outcome, r.Valid, r.WallMS/1000, r.DriverTotalMS/1000, mib(r.HeapDeltaAll), mib(r.DeltaAll.Gate),
		mib(int64(r.Kernel.MemoryPeak)), r.OOMKilled, mib(r.Scratch.PeakBytes), r.InvalidReason)
}

func (d *Driver) failRecord(spec CaseSpec, outcome, reason string) *Record {
	return &Record{
		Schema: SchemaVersion, CaseID: spec.ID, Group: spec.Group, Path: spec.Path,
		Selftest: spec.Selftest, ExcludedFromGate: spec.Selftest, Smoke: spec.Smoke, Requests: spec.Requests,
		Note: spec.Note, Outcome: outcome, InvalidReason: reason,
		Fixtures: []Manifest{}, Packs: []PackUse{}, Calls: []CallRecord{}, Marks: []Mark{},
	}
}

func (d *Driver) append(rec *Record) error {
	rec.Tree, rec.GitSHA, rec.Image, rec.Digest, rec.ImageID = d.Tree, d.SHA, d.Image, d.digest, d.imageID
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
			TipBytes: m.TipBytes, DeltaDepthMeasured: m.DeltaDepthMeasured, HostReplicaPackBytes: m.HostReplica.PackBytes,
			RefCount: m.RefCount,
		}
		if p, ok := m.Packs[first.Pack]; ok {
			s.WorkerPack, s.WorkerPackBytes, s.WorkerPackObjects, s.WorkerPackLargestObjectBytes = first.Pack, p.Bytes, p.Objects, p.LargestObjectBytes
		}
		rec.Fixture = s
		return
	}
}

var reName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// runContainer runs one case in its own container and returns the observer's record.
func (d *Driver) runContainer(ctx context.Context, spec CaseSpec, seq int, origin *Origin) (*Record, error) {
	name := fmt.Sprintf("bme-%s-%d", reName.ReplaceAllString(spec.ID, "_"), seq)
	if !strings.HasPrefix(name, "bme-") {
		return nil, fmt.Errorf("refusing a container name outside the bme- namespace: %s", name)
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
		"--memory", memLimit, "--memory-swap", memLimit,
		"-e", "GOMEMLIMIT=" + gomemlimit,
		"-e", EnvEnable + "=1", "-e", EnvRole + "=" + RoleObserver, "-e", EnvCase + "=" + spec.ID,
		"-e", EnvOrigin + "=" + origin.URL(),
	}
	if spec.ControlBytes > 0 {
		args = append(args, "-e", EnvControlBytes+"="+strconv.FormatInt(spec.ControlBytes, 10))
	}
	args = append(args, d.Image, "/evidence.test", "-test.run", "^TestBrokerMemEvidence$",
		"-test.count=1", "-test.timeout=60m", "-test.v")
	if err := d.docker(ctx, nil, os.Stderr, args...); err != nil {
		return nil, fmt.Errorf("docker create: %w", err)
	}
	if err := d.docker(ctx, nil, os.Stderr, "cp", d.Bin, name+":/evidence.test"); err != nil {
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
	started := time.Now()
	runErr := d.docker(runCtx, &stdout, errLog, "start", "-a", name)
	wall := time.Since(started)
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
		if runCtx.Err() != nil {
			why = "the case hit the " + d.CaseTimeout.String() + " container timeout; " + why
		} else if runErr != nil {
			why += " (docker start: " + runErr.Error() + ")"
		}
		rec = d.failRecord(spec, "invalid", why)
	}
	rec.ContainerWallMS = float64(wall) / 1e6
	rec.ContainerOOMKilled, rec.ContainerExit = &oomKilled, &exit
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

// buildFallback imports an empty filesystem as the bme-static image. The container then runs as
// root, which can create /tmp for the observer.
func (d *Driver) buildFallback(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "docker", "import", "-", FallbackImage)
	// An empty tar archive is two zero blocks.
	cmd.Stdin = bytes.NewReader(make([]byte, 1024))
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
