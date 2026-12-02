//go:build brokermemevidence

// Command bme-driver is the host side of the broker memory evidence (issue #4910 D5). It builds
// and serves the fixtures with git http-backend and runs each evidence case in its own container.
// scripts/broker-mem-evidence.sh is the supported way to run it.
//
//	bme-driver list  -bin BIN[,BIN...]
//	bme-driver build -dir DIR [-packs small,nearcap,obj50k] FIXTURE...
//	bme-driver run   -dir DIR -tree base|candidate -sha SHA -bin BIN[,BIN...] -cases REGEX [-image REF]
//	                 [-memory-limit 1g] [-cpus N] [-src-dirty -src-note TEXT] [-scratch-scan]
//	                 [-scratch-total BYTES -scratch-request BYTES]
//	                 [-pg-marker e2e/test-database-marker.sql] [-pg-image postgres:18.7]
//
// -bin takes one or more test binaries (comma separated): the broker's, the handler's and the
// service package's each register their own cases, and every case runs in the binary that listed it.
// A case that needs a database starts one Postgres container for the whole run (see -pg-marker).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/vtmocanu/uzi/api/internal/memevidence"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "list":
		err = list(ctx, os.Args[2:])
	case "build":
		err = build(ctx, os.Args[2:])
	case "run":
		err = run(ctx, os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bme-driver:", err)
		os.Exit(1)
	}
}

// splitList splits a comma separated list, dropping empty items.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: bme-driver list|build|run [flags]")
	os.Exit(2)
}

func list(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	bin := fs.String("bin", "", "the static evidence test binaries, comma separated")
	dir := fs.String("dir", ".", "the evidence working directory")
	_ = fs.Parse(args)
	d, err := memevidence.NewDriver(memevidence.Driver{Dir: *dir, Bins: splitList(*bin)})
	if err != nil {
		return err
	}
	specs, err := d.ListCases(ctx)
	if err != nil {
		return err
	}
	for _, s := range specs {
		var fx []string
		for _, f := range s.Fixtures {
			fx = append(fx, strings.TrimSuffix(f.Fixture+"+"+f.Pack, "+"))
		}
		fmt.Printf("%-34s %-9s %-9s req=%d smoke=%v selftest=%v postgres=%v fixtures=%s bin=%s\n",
			s.ID, s.Group, s.Path, s.Requests, s.Smoke, s.Selftest, s.Postgres, strings.Join(fx, ","), filepath.Base(s.Bin))
	}
	return nil
}

func build(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	dir := fs.String("dir", ".", "the evidence working directory")
	packs := fs.String("packs", "", "worker pack kinds to build too, comma separated")
	_ = fs.Parse(args)
	b, err := memevidence.NewBuilder(*dir+"/fixtures", func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) })
	if err != nil {
		return err
	}
	for _, id := range fs.Args() {
		if _, err := b.Ensure(ctx, id); err != nil {
			return err
		}
		for _, k := range strings.Split(*packs, ",") {
			if k == "" {
				continue
			}
			m, err := b.EnsurePack(ctx, id, k)
			if err != nil {
				return err
			}
			fmt.Printf("fixture %s pack %s: %+v\n", id, k, m.Packs[k])
		}
		m, err := b.Ensure(ctx, id)
		if err != nil {
			return err
		}
		fmt.Printf("fixture %s: objects=%d largest=%d tip_bytes=%d refs=%d host_replica_delta_depth=%d replica_pack=%d histogram=%v params=%v\n",
			id, m.ObjectCount, m.LargestObjectBytes, m.TipBytes, m.RefCount, m.HostReplica.MaxDeltaDepth,
			m.HostReplica.PackBytes, m.HostReplica.ChainHistogram, m.Params)
	}
	return nil
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	dir := fs.String("dir", ".", "the evidence working directory")
	tree := fs.String("tree", "", "base or candidate")
	sha := fs.String("sha", "", "the git commit the binary was built from")
	bin := fs.String("bin", "", "the static evidence test binaries, comma separated")
	pgMarker := fs.String("pg-marker", "", "e2e/test-database-marker.sql, mounted into the Postgres container (required for a case that needs a database)")
	pgImage := fs.String("pg-image", "", "the Postgres image (default "+memevidence.DefaultPGImage+")")
	image := fs.String("image", "", "the container image (default: the api/Dockerfile runtime base)")
	results := fs.String("results", "", "the JSON-lines results file (default: <dir>/results-<tree>.jsonl)")
	cases := fs.String("cases", "", "a regular expression over the case ids")
	port := fs.Int("port", 0, "the fixture server's port (0 picks a free one)")
	timeout := fs.Duration("case-timeout", 40*time.Minute, "the limit for one container")
	memLimit := fs.String("memory-limit", memevidence.DefaultMemoryLimit,
		"the container's --memory (digits and b, k, m or g): --memory-swap is set equal to it and GOMEMLIMIT to floor(0.9 x it)")
	cpus := fs.String("cpus", "", "the container's --cpus (for a GOMAXPROCS sensitivity rerun); empty leaves it CPU-unlimited")
	srcDirty := fs.Bool("src-dirty", false, "the binary was built from source that differs from -sha (a dirty tree, or the base plus the harness overlay)")
	srcNote := fs.String("src-note", "", "what -src-dirty means, recorded with every case")
	scan := fs.Bool("scratch-scan", false, "also walk the scratch from inside the cgroup (costs the measured cgroup; the host-side walk is always on)")
	scratchTotal := fs.Int64("scratch-total", 0, "boot the broker's scratch with this total budget in bytes (candidate only; give -scratch-request too); 0 keeps the broker's unconfigured default")
	scratchRequest := fs.Int64("scratch-request", 0, "boot the broker's scratch with this per-request budget in bytes (candidate only; give -scratch-total too); 0 keeps the broker's unconfigured default")
	_ = fs.Parse(args)
	if *tree != "base" && *tree != "candidate" {
		return fmt.Errorf("-tree must be base or candidate")
	}
	if *cases == "" {
		return fmt.Errorf("-cases is required: a regular expression over the case ids (see: bme-driver list)")
	}
	re, err := regexp.Compile(*cases)
	if err != nil {
		return fmt.Errorf("-cases: %w", err)
	}
	d, err := memevidence.NewDriver(memevidence.Driver{
		Dir: *dir, Tree: *tree, SHA: *sha, Bins: splitList(*bin), Image: *image, Results: *results,
		Port: *port, CaseTimeout: *timeout, MemoryLimit: *memLimit, CPUs: *cpus,
		SourceDirty: *srcDirty, SourceNote: *srcNote, ScratchScan: *scan,
		ScratchTotalBytes: *scratchTotal, ScratchRequestBytes: *scratchRequest,
		PG: memevidence.PGConfig{Image: *pgImage, Marker: *pgMarker},
	})
	if err != nil {
		return err
	}
	specs, err := d.ListCases(ctx)
	if err != nil {
		return err
	}
	selected := memevidence.Select(specs, re)
	if len(selected) == 0 {
		return fmt.Errorf("no case matches %q", *cases)
	}
	recs, err := d.Run(ctx, selected)
	bad := 0
	for _, r := range recs {
		if !r.Valid {
			bad++
		}
	}
	fmt.Fprintf(os.Stderr, "%d case(s) run, %d invalid; results in %s\n", len(recs), bad, d.Results)
	if err != nil {
		return err
	}
	if bad > 0 {
		return fmt.Errorf("%d invalid case(s): fix and re-run them", bad)
	}
	return nil
}
