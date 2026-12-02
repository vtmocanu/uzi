//go:build brokermemevidence

package memevidence

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// BuilderRev invalidates cached fixtures when the builders change.
const BuilderRev = 2

// maxFetchedObjectsCap is the broker's fetched-object cap (request_store.go maxFetchedObjects).
const maxFetchedObjectsCap = 500_000

// tinyPerDir is how many tiny blobs the count fixtures put in one directory.
const tinyPerDir = 500

// FixtureSpec is a parsed fixture id.
//
// The grammar is:
//
//	S             a small base (16 tiny files), for the worker-pack and smoke cases
//	O<MiB>        MiB of 64 KiB incompressible blobs
//	C<count>      count tiny blobs; Ccap is the largest count whose snapshot (blobs, trees and the
//	              commit) is still within the 500,000-object fetched cap, and CcapT the largest
//	              that still leaves terminalWalkHeadroom objects of room under the terminal
//	              connectivity walk's own 500,000-object cap (the walk also visits the worker
//	              pack's objects and the parent commit)
//	L<MiB><i|c>   one blob of MiB MiB, incompressible (i) or compressible (c)
//	D<d>x<MiB>    a delta chain of depth d: d+1 versions of a MiB MiB file, each stored as a delta of
//	              the one before
//	A<count>      a tiny base advertising count extra tags
type FixtureSpec struct {
	ID           string
	Kind         byte
	MiB          int
	Count        int
	Depth        int
	Compressible bool
}

var (
	reDigits = regexp.MustCompile(`^[0-9]+$`)
	reL      = regexp.MustCompile(`^L([0-9]+)([ic])$`)
	reD      = regexp.MustCompile(`^D([0-9]+)x([0-9]+)$`)
)

// ParseFixtureID parses a fixture id.
func ParseFixtureID(id string) (FixtureSpec, error) {
	s := FixtureSpec{ID: id}
	num := func(t string) (int, error) {
		if !reDigits.MatchString(t) {
			return 0, fmt.Errorf("fixture %q: %q is not a positive integer", id, t)
		}
		n, err := strconv.Atoi(t)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("fixture %q: %q is not a positive integer", id, t)
		}
		return n, nil
	}
	var err error
	switch {
	case id == "S":
		s.Kind = 'S'
	case id == "Ccap":
		s.Kind, s.Count = 'C', CapCount()
	case id == "CcapT":
		s.Kind, s.Count = 'C', CapCountTerminal()
	case strings.HasPrefix(id, "O"):
		s.Kind = 'O'
		s.MiB, err = num(id[1:])
	case strings.HasPrefix(id, "C"):
		s.Kind = 'C'
		s.Count, err = num(id[1:])
	case strings.HasPrefix(id, "A"):
		s.Kind = 'A'
		s.Count, err = num(id[1:])
	case reL.MatchString(id):
		m := reL.FindStringSubmatch(id)
		s.Kind = 'L'
		s.MiB, err = num(m[1])
		s.Compressible = m[2] == "c"
	case reD.MatchString(id):
		m := reD.FindStringSubmatch(id)
		s.Kind = 'D'
		if s.Depth, err = num(m[1]); err == nil {
			s.MiB, err = num(m[2])
		}
	default:
		err = fmt.Errorf("unknown fixture id %q", id)
	}
	return s, err
}

// terminalWalkHeadroom is how many objects a terminal snapshot must leave free under the walk's
// 500,000-object cap (pushbroker maxTerminalWalkObjects): the walk visits the worker pack's
// objects (8 in the near-cap pack) and the parent commit with its root tree, on top of the
// snapshot. A snapshot of exactly 500,000 objects is admitted by the fetch and refused by the walk.
const terminalWalkHeadroom = 10

// CapCount is the largest tiny-blob count whose snapshot (blobs, directory trees, the data tree,
// the root tree and the commit) stays within the 500,000-object fetched cap.
func CapCount() int { return capCountFor(maxFetchedObjectsCap) }

// CapCountTerminal is the largest tiny-blob count whose snapshot leaves terminalWalkHeadroom
// objects under the 500,000-object cap, so a terminal walk over it can complete.
func CapCountTerminal() int { return capCountFor(maxFetchedObjectsCap - terminalWalkHeadroom) }

func capCountFor(limit int) int {
	for n := limit; n > 0; n-- {
		if n+dirsFor(n)+3 <= limit {
			return n
		}
	}
	return 0
}

func dirsFor(n int) int { return (n + tinyPerDir - 1) / tinyPerDir }

// Builder builds and caches fixture repositories under Root.
type Builder struct {
	Root string
	Log  func(format string, args ...any)
	env  []string
}

// NewBuilder returns a Builder rooted at root (created if absent).
func NewBuilder(root string, logf func(string, ...any)) (*Builder, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + root, "LC_ALL=C",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=bme", "GIT_AUTHOR_EMAIL=bme@example.invalid",
		"GIT_COMMITTER_NAME=bme", "GIT_COMMITTER_EMAIL=bme@example.invalid",
	}
	return &Builder{Root: root, Log: logf, env: env}, nil
}

// RepoDir is the bare repository of fixture id; MetaDir holds its manifest and worker packs.
func (b *Builder) RepoDir(id string) string { return filepath.Join(b.Root, id+".git") }

// MetaDir is the directory of the fixture's manifest and worker packs.
func (b *Builder) MetaDir(id string) string { return filepath.Join(b.Root, id+".meta") }

// Ensure returns the fixture's manifest, building the fixture first if it is not cached.
func (b *Builder) Ensure(ctx context.Context, id string) (*Manifest, error) {
	spec, err := ParseFixtureID(id)
	if err != nil {
		return nil, err
	}
	if m, ok := b.cached(id); ok {
		return m, nil
	}
	started := time.Now()
	b.Log("fixture %s: building", id)
	_ = os.RemoveAll(b.RepoDir(id))
	_ = os.RemoveAll(b.MetaDir(id))
	if err := os.MkdirAll(b.MetaDir(id), 0o755); err != nil {
		return nil, err
	}
	m, err := b.build(ctx, spec)
	if err != nil {
		_ = os.RemoveAll(b.RepoDir(id))
		_ = os.RemoveAll(b.MetaDir(id))
		return nil, fmt.Errorf("build fixture %s: %w", id, err)
	}
	if err := b.writeManifest(m); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(b.MetaDir(id), "ready"), []byte(strconv.Itoa(BuilderRev)), 0o644); err != nil {
		return nil, err
	}
	b.Log("fixture %s: built in %s (%d objects, largest %d B, %d refs, host-replica max delta depth %d, replica pack %d B)",
		id, time.Since(started).Round(time.Millisecond), m.ObjectCount, m.LargestObjectBytes, m.RefCount,
		m.HostReplica.MaxDeltaDepth, m.HostReplica.PackBytes)
	return m, nil
}

func (b *Builder) cached(id string) (*Manifest, bool) {
	rev, err := os.ReadFile(filepath.Join(b.MetaDir(id), "ready"))
	if err != nil || strings.TrimSpace(string(rev)) != strconv.Itoa(BuilderRev) {
		return nil, false
	}
	raw, err := os.ReadFile(filepath.Join(b.MetaDir(id), "manifest.json"))
	if err != nil {
		return nil, false
	}
	var m Manifest
	if json.Unmarshal(raw, &m) != nil {
		return nil, false
	}
	return &m, true
}

func (b *Builder) writeManifest(m *Manifest) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(b.MetaDir(m.ID), "manifest.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(b.MetaDir(m.ID), "manifest.json"))
}

func (b *Builder) build(ctx context.Context, s FixtureSpec) (*Manifest, error) {
	repo := b.RepoDir(s.ID)
	if _, err := b.git(ctx, "", nil, "init", "--bare", "--quiet", "--initial-branch=main", repo); err != nil {
		return nil, err
	}
	// No auto gc and no delta search: the fixtures must stay exactly as built while the measured
	// runs push into them, and chains exist only where a D fixture put them.
	for k, v := range map[string]string{
		"http.receivepack": "true", "gc.auto": "0", "receive.autogc": "false", "pack.window": "0",
	} {
		if _, err := b.git(ctx, repo, nil, "config", k, v); err != nil {
			return nil, err
		}
	}
	params := map[string]any{"kind": string(s.Kind)}
	seed := sha256.Sum256([]byte("bme-fixture-" + s.ID))
	var err error
	switch s.Kind {
	case 'S':
		err = b.buildSmall(ctx, repo, seed)
	case 'O':
		params["total_mib"], params["blob_bytes"] = s.MiB, 64<<10
		err = b.buildO(ctx, repo, s.MiB, seed)
	case 'C':
		params["blob_count"], params["blobs_per_dir"] = s.Count, tinyPerDir
		err = b.buildC(ctx, repo, s.Count)
	case 'L':
		params["blob_mib"], params["compressible"] = s.MiB, s.Compressible
		err = b.buildL(ctx, repo, s.MiB, s.Compressible, seed)
	case 'D':
		params["depth"], params["file_mib"], params["files"] = s.Depth, s.MiB, s.Depth+1
		params["cache_eviction_expected"] = (s.Depth+1)*s.MiB > 96
		err = b.buildD(ctx, repo, s.Depth, s.MiB, seed)
	case 'A':
		params["extra_tags"] = s.Count
		err = b.buildA(ctx, repo, s.Count, seed)
	}
	if err != nil {
		return nil, err
	}
	tip, err := b.git(ctx, repo, nil, "rev-parse", "refs/heads/main")
	if err != nil {
		return nil, err
	}
	m := &Manifest{
		ID: s.ID, Repo: s.ID + ".git", DefaultBranch: "main", BaseTip: strings.TrimSpace(string(tip)),
		Params: params, Packs: map[string]PackInfo{}, BuiltAt: time.Now().UTC(),
	}
	if v, err := b.git(ctx, "", nil, "version"); err == nil {
		m.GitVersion = strings.TrimSpace(string(v))
	}
	if err := b.stats(ctx, repo, m); err != nil {
		return nil, err
	}
	if m.HostReplica, err = b.replica(ctx, repo); err != nil {
		return nil, err
	}
	if err := b.writeManifest(m); err != nil {
		return nil, err
	}
	return b.EnsurePack(ctx, s.ID, PackSmall)
}

// loadManifest reads the manifest file, whether or not the fixture is marked ready.
func (b *Builder) loadManifest(id string) (*Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(b.MetaDir(id), "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

var reFixtureTag = regexp.MustCompile(`^refs/tags/t[0-9]{6,}$`)

// fixtureOwnsRef reports whether a ref is one the fixture was built with: the default branch and,
// in an A fixture, the tags the builder wrote. Every other ref was pushed by an earlier case.
func fixtureOwnsRef(name string) bool {
	return name == "refs/heads/main" || reFixtureTag.MatchString(name)
}

// ResetRefs deletes every ref an earlier case pushed into the fixture repository (checkpoint,
// held, terminal and work-branch refs), so that the next case is advertised exactly the refs the
// fixture was built with and not the leftovers of the cases that ran before it. It returns how many
// refs it removed and how many remain.
func (b *Builder) ResetRefs(ctx context.Context, id string) (removed, left int, err error) {
	repo := b.RepoDir(id)
	out, err := b.git(ctx, repo, nil, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return 0, 0, err
	}
	var del bytes.Buffer
	for _, name := range strings.Split(string(out), "\n") {
		switch {
		case name == "":
		case fixtureOwnsRef(name):
			left++
		default:
			fmt.Fprintf(&del, "delete %s\n", name)
			removed++
		}
	}
	if removed > 0 {
		if _, err := b.git(ctx, repo, &del, "update-ref", "--stdin"); err != nil {
			return 0, 0, err
		}
	}
	return removed, left, nil
}

// ---------------------------------------------------------------------------------------------
// Repository builders

const baseTime = 1700000000

type deterministicBytes struct{ r *rand.ChaCha8 }

func newDeterministicBytes(seed [32]byte) *deterministicBytes {
	return &deterministicBytes{r: rand.NewChaCha8(seed)}
}

func (d *deterministicBytes) fill(p []byte) { _, _ = d.r.Read(p) }

// fastImport runs git fast-import on repo and lets write produce the stream.
func (b *Builder) fastImport(ctx context.Context, repo string, write func(w *bufio.Writer) error) error {
	cmd := exec.CommandContext(ctx, "git", "-c", "core.compression=1", "-c", "pack.compression=1",
		"-C", repo, "fast-import", "--quiet", "--done", "--depth=0")
	cmd.Env = b.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	bw := bufio.NewWriterSize(in, 1<<20)
	werr := write(bw)
	if werr == nil {
		_, werr = bw.WriteString("done\n")
	}
	if werr == nil {
		werr = bw.Flush()
	}
	_ = in.Close()
	if cerr := cmd.Wait(); cerr != nil {
		return fmt.Errorf("git fast-import: %w: %s", cerr, strings.TrimSpace(stderr.String()))
	}
	if werr != nil {
		return fmt.Errorf("write the fast-import stream: %w", werr)
	}
	return nil
}

func fiCommit(w *bufio.Writer, ref string, from, msg string) {
	fmt.Fprintf(w, "commit %s\nauthor bme <bme@example.invalid> %d +0000\ncommitter bme <bme@example.invalid> %d +0000\ndata %d\n%s\n",
		ref, baseTime, baseTime, len(msg), msg)
	if from != "" {
		fmt.Fprintf(w, "from %s\n", from)
	}
}

func fiFile(w *bufio.Writer, path string, data []byte) {
	fmt.Fprintf(w, "M 100644 inline %s\ndata %d\n", path, len(data))
	_, _ = w.Write(data)
	_ = w.WriteByte('\n')
}

func (b *Builder) buildSmall(ctx context.Context, repo string, _ [32]byte) error {
	return b.fastImport(ctx, repo, func(w *bufio.Writer) error {
		fiCommit(w, "refs/heads/main", "", "small base")
		for i := range 16 {
			fiFile(w, fmt.Sprintf("data/f%02d", i), fmt.Appendf(nil, "bme small fixture file %d\n", i))
		}
		return nil
	})
}

func (b *Builder) buildO(ctx context.Context, repo string, mib int, seed [32]byte) error {
	const blob = 64 << 10
	n := mib * (1 << 20) / blob
	rnd := newDeterministicBytes(seed)
	buf := make([]byte, blob)
	return b.fastImport(ctx, repo, func(w *bufio.Writer) error {
		fiCommit(w, "refs/heads/main", "", fmt.Sprintf("O fixture, %d MiB of 64 KiB blobs", mib))
		for i := range n {
			rnd.fill(buf)
			fiFile(w, fmt.Sprintf("data/d%03d/f%04d", i/64, i%64), buf)
		}
		return nil
	})
}

func (b *Builder) buildC(ctx context.Context, repo string, count int) error {
	return b.fastImport(ctx, repo, func(w *bufio.Writer) error {
		fiCommit(w, "refs/heads/main", "", fmt.Sprintf("C fixture, %d tiny blobs", count))
		for i := range count {
			fiFile(w, fmt.Sprintf("data/d%04d/f%03d", i/tinyPerDir, i%tinyPerDir), fmt.Appendf(nil, "bme tiny object %09d\n", i))
		}
		return nil
	})
}

func (b *Builder) buildL(ctx context.Context, repo string, mib int, compressible bool, seed [32]byte) error {
	total := mib << 20
	return b.fastImport(ctx, repo, func(w *bufio.Writer) error {
		fiCommit(w, "refs/heads/main", "", fmt.Sprintf("L fixture, one %d MiB blob", mib))
		fmt.Fprintf(w, "M 100644 inline data/big.bin\ndata %d\n", total)
		chunk := make([]byte, 1<<20)
		rnd := newDeterministicBytes(seed)
		var pattern []byte
		if compressible {
			for l := range 1000 {
				pattern = append(pattern, fmt.Appendf(nil, "bme compressible line %04d lorem ipsum dolor sit amet\n", l)...)
			}
		}
		for written := 0; written < total; {
			n := min(len(chunk), total-written)
			if compressible {
				for i := 0; i < n; i += len(pattern) {
					copy(chunk[i:n], pattern)
				}
			} else {
				rnd.fill(chunk[:n])
			}
			if _, err := w.Write(chunk[:n]); err != nil {
				return err
			}
			written += n
		}
		return w.WriteByte('\n')
	})
}

func (b *Builder) buildA(ctx context.Context, repo string, tags int, seed [32]byte) error {
	if err := b.buildSmall(ctx, repo, seed); err != nil {
		return err
	}
	tip, err := b.git(ctx, repo, nil, "rev-parse", "refs/heads/main")
	if err != nil {
		return err
	}
	hexTip := strings.TrimSpace(string(tip))
	f, err := os.Create(filepath.Join(repo, "packed-refs"))
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	_, _ = bw.WriteString("# pack-refs with: peeled fully-peeled sorted \n")
	for i := range tags {
		fmt.Fprintf(bw, "%s refs/tags/t%06d\n", hexTip, i)
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// ---------------------------------------------------------------------------------------------
// Measurement of a built fixture

// stats fills the object figures from git cat-file over every object of the repository (the
// snapshot is the whole repository, so every object is reachable from the tip).
func (b *Builder) stats(ctx context.Context, repo string, m *Manifest) error {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "cat-file", "--batch-all-objects", "--batch-check=%(objecttype) %(objectsize)")
	cmd.Env = b.env
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		n, _ := strconv.ParseInt(f[1], 10, 64)
		m.ObjectCount++
		m.TipBytes += n
		if n > m.LargestObjectBytes {
			m.LargestObjectBytes = n
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git cat-file: %w: %s", err, stderr.String())
	}
	refs, err := b.git(ctx, repo, nil, "for-each-ref", "--format=x")
	if err != nil {
		return err
	}
	m.RefCount = bytes.Count(refs, []byte{'\n'})
	return nil
}

var (
	reChain   = regexp.MustCompile(`^chain length = ([0-9]+): ([0-9]+) objects?$`)
	reNonDelt = regexp.MustCompile(`^non delta: ([0-9]+) objects?$`)
)

// replica replays the broker's depth-1 fetch of the default branch with the git CLI into a
// scratch repository and measures the pack it received with git verify-pack -v.
func (b *Builder) replica(ctx context.Context, repo string) (HostReplica, error) {
	var r HostReplica
	tmp, err := os.MkdirTemp(b.Root, "replica-*")
	if err != nil {
		return r, err
	}
	defer os.RemoveAll(tmp)
	dst := filepath.Join(tmp, "r.git")
	if _, err := b.git(ctx, "", nil, "init", "--bare", "--quiet", dst); err != nil {
		return r, err
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		return r, err
	}
	// transfer.unpackLimit=1 keeps the received pack as a pack, with its deltas, instead of
	// exploding it into loose objects.
	if _, err := b.git(ctx, dst, nil, "-c", "transfer.unpackLimit=1", "-c", "fetch.unpackLimit=1",
		"fetch", "--quiet", "--depth=1", "--no-tags", "file://"+abs, "refs/heads/main:refs/heads/main"); err != nil {
		return r, fmt.Errorf("replica fetch: %w", err)
	}
	packs, err := filepath.Glob(filepath.Join(dst, "objects", "pack", "*.idx"))
	if err != nil || len(packs) != 1 {
		return r, fmt.Errorf("replica fetch left %d packs (want 1): %v", len(packs), err)
	}
	if st, err := os.Stat(strings.TrimSuffix(packs[0], ".idx") + ".pack"); err == nil {
		r.PackBytes = st.Size()
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dst, "verify-pack", "-v", packs[0])
	cmd.Env = b.env
	out, err := cmd.StdoutPipe()
	if err != nil {
		return r, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return r, err
	}
	r.ChainHistogram = map[int]int{}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if m := reChain.FindStringSubmatch(line); m != nil {
			d, _ := strconv.Atoi(m[1])
			n, _ := strconv.Atoi(m[2])
			r.ChainHistogram[d] = n
			r.Objects += n
			r.MaxDeltaDepth = max(r.MaxDeltaDepth, d)
		} else if m := reNonDelt.FindStringSubmatch(line); m != nil {
			r.NonDelta, _ = strconv.Atoi(m[1])
			r.Objects += r.NonDelta
		}
	}
	if err := cmd.Wait(); err != nil {
		return r, fmt.Errorf("git verify-pack: %w: %s", err, stderr.String())
	}
	return r, nil
}

// ---------------------------------------------------------------------------------------------
// git plumbing

// git runs the git CLI and returns its stdout. A non-zero exit is an error carrying stderr.
func (b *Builder) git(ctx context.Context, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = b.env
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

var errNoSuchPack = errors.New("unknown worker pack kind")
