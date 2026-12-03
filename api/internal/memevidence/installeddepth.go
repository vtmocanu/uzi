//go:build brokermemevidence

package memevidence

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
)

const (
	// maxScanObjects bounds the objects one scan walks. The delta-chain fixtures are packs of a few
	// dozen objects; a pack of this many has no chain figure worth the scan's time.
	maxScanObjects = 100_000
	// maxScanChain stops a base chain that is cyclic or longer than go-git's own limit (4095).
	maxScanChain = 4096
)

// installedPackGlobs find the packs the broker has installed, under the scratch base the case runs
// on (the child's TMPDIR). A configured scratch whose directory is the base keeps its requests at
// <base>/uzi-pushbroker/req-<hex>/; the unconfigured default (what the harness runs on) makes a
// directory of its own under the base, uzi-pushbroker-default-<n>, and keeps them one level deeper.
// An install renames the pack into objects/pack as pack-<checksum>.pack after its index is written,
// so a name that matches is a finished install.
var installedPackGlobs = []string{
	"uzi-pushbroker*/req-*/objects/pack/pack-*.pack",
	"uzi-pushbroker*/uzi-pushbroker/req-*/objects/pack/pack-*.pack",
}

// ScanPackDepth reads the object headers of the pack file at path and returns its delta-chain depths:
// a whole object is depth 0 and a delta entry is 1 + the depth of its base. An OFS_DELTA entry names
// its base by offset in the pack; a REF_DELTA entry names it by object id, which is turned into an
// offset through the pack's index (the .idx beside the .pack). It inflates each entry to find where
// the next begins (go-git's packfile.Scanner), and keeps one small record per entry, never an
// object's content.
//
// A REF_DELTA whose base is not an object of the pack (a thin pack), or one whose pack has no
// readable index, is an error: the case fails instead of reporting a depth it did not measure.
func ScanPackDepth(path string) (PackDepth, error) {
	pd := PackDepth{File: filepath.Base(path), Histogram: map[int]int{}}
	f, err := os.Open(path)
	if err != nil {
		return pd, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return pd, err
	}
	pd.Bytes = st.Size()

	sc := packfile.NewScanner(f)
	_, n, err := sc.Header()
	if err != nil {
		return pd, fmt.Errorf("pack header: %w", err)
	}
	if n > maxScanObjects {
		return pd, fmt.Errorf("the pack declares %d objects, over the scan's bound of %d", n, maxScanObjects)
	}
	base := make(map[int64]int64, n)     // entry offset -> its delta base's offset, -1 for a whole object
	refBase := map[int64]plumbing.Hash{} // REF_DELTA entry offset -> the object id of its base
	order := make([]int64, 0, n)
	for i := uint32(0); i < n; i++ {
		h, err := sc.NextObjectHeader()
		if err != nil {
			return pd, fmt.Errorf("object %d: %w", i, err)
		}
		switch h.Type {
		case plumbing.OFSDeltaObject:
			base[h.Offset] = h.OffsetReference
		case plumbing.REFDeltaObject:
			pd.RefDeltas++
			refBase[h.Offset] = h.Reference
		default:
			base[h.Offset] = -1
		}
		order = append(order, h.Offset)
	}
	pd.Objects = len(order)
	if len(refBase) > 0 {
		idxPath := strings.TrimSuffix(path, ".pack") + ".idx"
		idx, err := readPackIndex(idxPath)
		if err != nil {
			return pd, fmt.Errorf("%d REF_DELTA entries need the pack's index: %w", len(refBase), err)
		}
		for off, id := range refBase {
			boff, err := idx.FindOffset(id)
			if err != nil {
				return pd, fmt.Errorf("the REF_DELTA at offset %d names base %s, which is not an object of the pack: %w", off, id, err)
			}
			base[off] = boff
		}
	}

	depth := make(map[int64]int, n)
	resolve := func(off int64) error {
		var chain []int64
		cur, d := off, 0
		for {
			if v, ok := depth[cur]; ok {
				d = v
				break
			}
			b, ok := base[cur]
			if !ok {
				return fmt.Errorf("the delta base at offset %d is not an entry of the pack", cur)
			}
			if b < 0 {
				depth[cur], d = 0, 0
				break
			}
			if chain = append(chain, cur); len(chain) > maxScanChain {
				return errors.New("a delta chain is longer than 4096 entries or cyclic")
			}
			cur = b
		}
		for i := len(chain) - 1; i >= 0; i-- {
			d++
			depth[chain[i]] = d
		}
		return nil
	}
	for _, off := range order {
		if err := resolve(off); err != nil {
			return pd, err
		}
		d := depth[off]
		pd.Histogram[d]++
		pd.Max = max(pd.Max, d)
	}
	return pd, nil
}

// readPackIndex loads the pack index (.idx) at path, which maps an object id to its offset in the pack.
func readPackIndex(path string) (*idxfile.MemoryIndex, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	idx := idxfile.NewMemoryIndex()
	if err := idxfile.NewDecoder(f).Decode(idx); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return idx, nil
}

// installedPackPaths lists the installed packs under the scratch base, sorted.
func installedPackPaths(base string) []string {
	var out []string
	for _, g := range installedPackGlobs {
		m, _ := filepath.Glob(filepath.Join(base, g)) // the only error is a malformed pattern
		out = append(out, m...)
	}
	sort.Strings(out)
	return out
}

// MeasureInstalledDepth scans the packs the broker has installed under the child's scratch base and
// adds what it finds to the case's InstalledDepth (a pack already scanned is skipped). A case calls it
// from the candidate's OnFetched hook, which fires once the fetch's pack is installed and before the
// request goes on, so the pack is on disk and the request has not yet used or removed it. The scan
// runs inside the request: its time is ScanMS, and the request's own duration includes it.
//
// What it finds is the pack of every request in flight under the base, so a case that measures
// it runs one request at a time (the delta-depth singles do). It never fails the case: the case
// reads the outcome with CheckInstalledDepth.
func (e *Env) MeasureInstalledDepth() {
	t0 := time.Now()
	base := os.TempDir()
	var found []PackDepth
	var errs []string
	for _, p := range installedPackPaths(base) {
		e.mu.Lock()
		done := e.scanned[p]
		e.scanned[p] = true
		e.mu.Unlock()
		if done {
			continue
		}
		pd, err := ScanPackDepth(p)
		if err != nil {
			errs = append(errs, filepath.Base(p)+": "+err.Error())
			continue
		}
		found = append(found, pd)
	}
	took := time.Since(t0)

	e.mu.Lock()
	defer e.mu.Unlock()
	d := e.installed
	if d == nil || d.Status == InstalledNotApplicable {
		d = &InstalledDepth{Histogram: map[int]int{}}
		e.installed = d
	}
	d.ScanMS += float64(took) / 1e6
	for _, pd := range found {
		d.Packs = append(d.Packs, pd)
		d.Max = max(d.Max, pd.Max)
		d.Objects += pd.Objects
		for k, v := range pd.Histogram {
			d.Histogram[k] += v
		}
	}
	if len(errs) > 0 {
		d.Err = strings.Join(errs, "; ")
	}
	switch {
	case d.Err != "":
		d.Status = InstalledFailed
	case len(d.Packs) == 0:
		d.Status, d.Err = InstalledFailed, "no installed pack under "+base+" (looked for "+strings.Join(installedPackGlobs, ", ")+")"
	default:
		d.Status = InstalledMeasured
	}
}

// InstalledDepthNotApplicable records that the tree under measurement installs no pack on disk (the
// base's in-memory store), so there is no installed depth to scan: the record says n/a, never zero.
func (e *Env) InstalledDepthNotApplicable() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.installed = &InstalledDepth{Status: InstalledNotApplicable}
}

// CheckInstalledDepth is the assertion of a delta-chain case: the installed pack's longest chain
// must be the depth the fixture was designed for. It passes on a tree that has no installed pack
// (InstalledDepthNotApplicable), and fails when the hook never measured anything or the scan failed.
func (e *Env) CheckInstalledDepth(want int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	d := e.installed
	switch {
	case d == nil:
		return errors.New("the installed pack's delta depth was never measured: the OnFetched hook did not run")
	case d.Status == InstalledNotApplicable:
		return nil
	case d.Status != InstalledMeasured:
		return fmt.Errorf("the installed pack's delta depth was not measured: %s", d.Err)
	case d.Max != want:
		return fmt.Errorf("the installed pack's longest delta chain is %d, the fixture was designed for %d", d.Max, want)
	}
	return nil
}
