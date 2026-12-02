//go:build brokermemevidence

package memevidence

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // git pack indexes end in a SHA-1
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// writeChainPack writes a pack at path holding one whole blob, a chain of depth OFS_DELTA entries
// built on it (each on the one before) and a second, unrelated whole blob: depths 0 (twice) and
// 1..depth (once each).
func writeChainPack(t *testing.T, path string, depth int) {
	t.Helper()
	const size = 8 << 10
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	pw := newPackWriter(f, uint32(depth+2))
	blob := make([]byte, size)
	for i := range blob {
		blob[i] = byte(i * 7)
	}
	baseOff := pw.object(packBlob, blob)
	for i := range depth {
		baseOff = pw.delta(makeDelta(size, 100+i, []byte("replacement")), pw.off-baseOff)
	}
	pw.object(packBlob, []byte("an unrelated whole object"))
	if _, err := pw.finish(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestScanPackDepth(t *testing.T) {
	for _, depth := range []int{1, 10, 50} {
		t.Run(fmt.Sprintf("chain%d", depth), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pack-chain.pack")
			writeChainPack(t, path, depth)
			got, err := ScanPackDepth(path)
			if err != nil {
				t.Fatal(err)
			}
			if got.Max != depth || got.Objects != depth+2 {
				t.Fatalf("max depth %d over %d objects, want %d over %d", got.Max, got.Objects, depth, depth+2)
			}
			for d := 0; d <= depth; d++ {
				want := 1
				if d == 0 {
					want = 2
				}
				if got.Histogram[d] != want {
					t.Errorf("histogram[%d] = %d, want %d (%v)", d, got.Histogram[d], want, got.Histogram)
				}
			}
		})
	}

	t.Run("a base that is not an entry is an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pack-bad.pack")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		pw := newPackWriter(f, 2)
		pw.object(packBlob, make([]byte, 4096))
		pw.delta(makeDelta(4096, 10, []byte("x")), 3) // 3 bytes back lands inside the first entry
		if _, err := pw.finish(); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		if _, err := ScanPackDepth(path); err == nil || !strings.Contains(err.Error(), "not an entry") {
			t.Fatalf("got %v, want an error naming the missing base entry", err)
		}
	})

	// A REF_DELTA names its base by object id, which the scan turns into an offset through the index.
	t.Run("REF_DELTA chains are resolved through the index", func(t *testing.T) {
		for _, depth := range []int{1, 2, 7} {
			path := filepath.Join(t.TempDir(), "pack-ref.pack")
			writeRefChainPack(t, path, depth, refIndexFull)
			got, err := ScanPackDepth(path)
			if err != nil {
				t.Fatalf("depth %d: %v", depth, err)
			}
			if got.Max != depth || got.Objects != depth+1 || got.RefDeltas != depth {
				t.Fatalf("depth %d: max %d over %d objects with %d REF_DELTAs, want %d over %d with %d",
					depth, got.Max, got.Objects, got.RefDeltas, depth, depth+1, depth)
			}
			for d := 0; d <= depth; d++ {
				if got.Histogram[d] != 1 {
					t.Errorf("depth %d: histogram[%d] = %d, want 1 (%v)", depth, d, got.Histogram[d], got.Histogram)
				}
			}
		}
	})

	t.Run("a REF_DELTA whose pack has no index is an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pack-ref.pack")
		writeRefChainPack(t, path, 2, refIndexNone)
		if _, err := ScanPackDepth(path); err == nil || !strings.Contains(err.Error(), "index") {
			t.Fatalf("got %v, want an error naming the missing index", err)
		}
	})

	t.Run("a REF_DELTA whose base is not an object of the pack is an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pack-ref.pack")
		writeRefChainPack(t, path, 2, refIndexWithoutBase)
		if _, err := ScanPackDepth(path); err == nil || !strings.Contains(err.Error(), "not an object of the pack") {
			t.Fatalf("got %v, want an error naming the missing base", err)
		}
	})
}

// What writeRefChainPack puts in the pack's index.
const (
	refIndexFull        = iota // every entry
	refIndexNone               // no .idx file
	refIndexWithoutBase        // every entry but the whole object the first delta is built on
)

// writeRefChainPack writes a pack of one whole blob and depth REF_DELTA entries, each built on the one
// before and naming it by object id, and the pack's version-2 index beside it as git writes one (the
// scan finds a REF_DELTA's base through it).
func writeRefChainPack(t *testing.T, path string, depth, index int) {
	t.Helper()
	const size = 8 << 10
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	type entry struct {
		id  [20]byte
		off int64
	}
	pw := newPackWriter(f, uint32(depth+1))
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i * 11)
	}
	entries := []entry{{gitID("blob", content), pw.object(packBlob, content)}}
	for i := 1; i <= depth; i++ {
		repl := []byte(fmt.Sprintf("replacement %d", i))
		delta := makeDelta(size, 100+i, repl)
		off := pw.off
		pw.write(entryHeader(7, uint64(len(delta)))) // 7 is REF_DELTA
		pw.write(entries[i-1].id[:])
		pw.write(deflate(delta))
		copy(content[100+i:], repl)
		entries = append(entries, entry{gitID("blob", content), off})
	}
	sum, err := pw.finish()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	switch index {
	case refIndexNone:
		return
	case refIndexWithoutBase:
		entries = entries[1:]
	}
	sort.Slice(entries, func(i, j int) bool { return bytes.Compare(entries[i].id[:], entries[j].id[:]) < 0 })
	var b bytes.Buffer
	u32 := func(v uint32) { _ = binary.Write(&b, binary.BigEndian, v) }
	b.Write([]byte{0xff, 't', 'O', 'c', 0, 0, 0, 2})
	var fan [256]uint32
	for _, e := range entries {
		fan[e.id[0]]++
	}
	total := uint32(0)
	for _, n := range fan {
		total += n
		u32(total)
	}
	for _, e := range entries {
		b.Write(e.id[:])
	}
	for range entries {
		u32(0) // the entry's crc32, which the scan does not read
	}
	for _, e := range entries {
		u32(uint32(e.off))
	}
	b.Write(sum)
	trailer := sha1.Sum(b.Bytes()) //nolint:gosec // the index trailer is SHA-1
	b.Write(trailer[:])
	if err := os.WriteFile(strings.TrimSuffix(path, ".pack")+".idx", b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestInstalledDepth drives the child-side measurement the way a case does: the packs sit under the
// scratch base (TMPDIR) in the layouts the broker makes, and the check passes only for the depth the
// fixture was designed for.
func TestInstalledDepth(t *testing.T) {
	const req = "req-0123456789abcdef0123456789abcdef"
	layouts := map[string]string{
		"the unconfigured default scratch": filepath.Join("uzi-pushbroker-default-123", "uzi-pushbroker", req),
		"a configured scratch":             filepath.Join("uzi-pushbroker", req),
	}
	for name, rel := range layouts {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("TMPDIR", base)
			writeChainPack(t, filepath.Join(base, rel, "objects", "pack", "pack-aaaa.pack"), 10)
			e := &Env{scanned: map[string]bool{}}
			e.MeasureInstalledDepth()
			e.MeasureInstalledDepth() // a pack already scanned is not counted twice
			if err := e.CheckInstalledDepth(10); err != nil {
				t.Fatalf("the designed depth was refused: %v", err)
			}
			if err := e.CheckInstalledDepth(9); err == nil || !strings.Contains(err.Error(), "10") {
				t.Fatalf("a wrong designed depth passed or the error does not name the measured depth: %v", err)
			}
			if e.installed.Objects != 12 || e.installed.Histogram[0] != 2 {
				t.Fatalf("the second measure counted the pack again: %+v", e.installed)
			}
		})
	}

	t.Run("no installed pack", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		e := &Env{scanned: map[string]bool{}}
		e.MeasureInstalledDepth()
		if err := e.CheckInstalledDepth(0); err == nil || !strings.Contains(err.Error(), "no installed pack") {
			t.Fatalf("got %v, want the missing pack to fail the check", err)
		}
	})
	t.Run("never measured", func(t *testing.T) {
		e := &Env{scanned: map[string]bool{}}
		if err := e.CheckInstalledDepth(1); err == nil || !strings.Contains(err.Error(), "never measured") {
			t.Fatalf("got %v, want an unmeasured case to fail the check", err)
		}
	})
	t.Run("a tree with no installed pack", func(t *testing.T) {
		e := &Env{scanned: map[string]bool{}}
		e.InstalledDepthNotApplicable()
		if err := e.CheckInstalledDepth(50); err != nil {
			t.Fatalf("the in-memory tree failed the check: %v", err)
		}
		if e.installed.Status != InstalledNotApplicable {
			t.Fatalf("status %q", e.installed.Status)
		}
	})
}

// judgeRecord is a record of a clean, successful case; each test breaks one thing.
func judgeRecord() *Record {
	return &Record{
		Kernel:  KernelFinal{MemoryPeak: 500 << 20, Events: map[string]uint64{"max": 0}},
		Sampler: SamplerHealth{MaxCurrentBytes: 500 << 20, MaxGapBoundMS: 50},
	}
}

func TestJudgePeakAgainstSamples(t *testing.T) {
	ok := &ChildReport{CaseOK: true}
	for _, tc := range []struct {
		name     string
		maxEv    uint64
		peakBy   uint64 // how far memory.peak is below the highest sample
		wantOK   bool
		wantWhat string
	}{
		{"never at the limit, equal", 0, 0, true, "ok"},
		{"never at the limit, one byte below", 0, 1, false, "invalid"},
		{"at the limit, exactly the slack below", 4933, PeakReadSlackAtLimit, true, "ok"},
		{"at the limit, one byte past the slack", 4933, PeakReadSlackAtLimit + 1, false, "invalid"},
		{"at the limit, a 2 MiB huge-page charge below", 4933, 2 << 20, true, "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := judgeRecord()
			rec.Kernel.Events["max"] = tc.maxEv
			rec.Kernel.MemoryPeak -= tc.peakBy
			outcome, valid, reason := judge(CaseSpec{}, rec, ok, nil, true)
			if outcome != tc.wantWhat || valid != tc.wantOK {
				t.Fatalf("outcome %q valid %v (%s), want %q valid %v", outcome, valid, reason, tc.wantWhat, tc.wantOK)
			}
		})
	}
}

// An OOM-killed case rests on memory.events, so a memory.peak below the samples, a sampler read error
// or a sampler gap never make it invalid, and the self-test is judged the same way.
func TestJudgeOOMKilledIsNeverInvalidForTheSampleTimeline(t *testing.T) {
	for _, selftest := range []bool{false, true} {
		t.Run(fmt.Sprintf("selftest=%v", selftest), func(t *testing.T) {
			rec := judgeRecord()
			rec.OOMKilled = true
			rec.Kernel.Events["max"] = 4933
			rec.Kernel.MemoryPeak -= 64 << 20 // far past any slack
			rec.Sampler.ReadErrors, rec.Sampler.FirstError = 3, "read memory.stat: no such process"
			rec.Sampler.MaxGapMS = 900
			outcome, valid, reason := judge(CaseSpec{Selftest: selftest}, rec, nil, nil, true)
			if outcome != "oom_killed" || !valid {
				t.Fatalf("outcome %q valid %v (%s), want oom_killed valid", outcome, valid, reason)
			}
		})
	}

	t.Run("the counters still come first", func(t *testing.T) {
		rec := judgeRecord()
		rec.OOMKilled = true
		if outcome, valid, _ := judge(CaseSpec{}, rec, nil, fmt.Errorf("memory.events has no oom_kill"), true); outcome != "invalid" || valid {
			t.Fatalf("an OOM-killed case with a missing counter was %q valid=%v", outcome, valid)
		}
		if outcome, valid, _ := judge(CaseSpec{}, rec, nil, nil, false); outcome != "invalid" || valid {
			t.Fatalf("an OOM-killed case with no baseline was %q valid=%v", outcome, valid)
		}
	})

	t.Run("a self-test that was not killed failed", func(t *testing.T) {
		outcome, valid, _ := judge(CaseSpec{Selftest: true}, judgeRecord(), &ChildReport{CaseOK: true}, nil, true)
		if outcome != "failed" || valid {
			t.Fatalf("outcome %q valid %v, want failed", outcome, valid)
		}
	})
}

// The documented budget is taken at the whole-case gate peak (delta_all, peak_all), which can fall
// where no request is active: the highest sample may come after the calls ended (their garbage still
// held) or between two of them. The calls-scope peak (peak_calls) only sees samples taken while some
// call was active, so it alone cannot tell.
func TestObserverAllActiveIsJudgedAtBothPeaks(t *testing.T) {
	later := time.Now().Add(time.Hour).UnixNano() // past the idle settle time
	snap := func(gate uint64) sample { return sample{Unix: later, Mem: MemSnapshot{Gate: gate, Current: gate}} }
	start := func() *observer {
		o := newObserver(CaseSpec{ID: "x", Requests: 2})
		o.handle(ctlMsg{K: "mark", Name: "idle_start", Ts: 1})
		o.observe(snap(100), nil)
		o.handle(ctlMsg{K: "mark", Name: "idle_end", Ts: 2})
		o.handle(ctlMsg{K: "callstart", Name: "a", Ts: 3, Request: true})
		o.handle(ctlMsg{K: "callstart", Name: "b", Ts: 4, Request: true})
		return o
	}

	t.Run("the whole-case peak is held by both requests", func(t *testing.T) {
		o := start()
		o.observe(snap(500), nil)
		o.handle(ctlMsg{K: "callend", Name: "a", Ts: 5})
		o.handle(ctlMsg{K: "callend", Name: "b", Ts: 6})
		o.observe(snap(300), nil) // lower, with no call active: moves neither peak
		calls, whole := o.allActive(2)
		if !calls || !whole {
			t.Fatalf("allActive = %v, %v; want both peaks held by both requests", calls, whole)
		}
	})

	t.Run("the whole-case peak fell after the requests ended", func(t *testing.T) {
		o := start()
		o.observe(snap(500), nil)
		o.handle(ctlMsg{K: "callend", Name: "a", Ts: 5})
		o.handle(ctlMsg{K: "callend", Name: "b", Ts: 6})
		o.observe(snap(900), nil) // the highest sample of the case, taken while no call was active
		calls, whole := o.allActive(2)
		if !calls || whole {
			t.Fatalf("allActive = %v, %v; want the calls-scope peak held by both requests and the whole-case peak by none", calls, whole)
		}
		if got := o.peakAll.Gate.Bytes; got != 900 {
			t.Fatalf("the whole-case peak is %d, want 900", got)
		}
		if got := len(o.peakAll.Gate.ActiveRequests); got != 0 {
			t.Fatalf("%d request(s) active at the whole-case peak, want none", got)
		}
	})

	t.Run("the whole-case peak fell while only one request was active", func(t *testing.T) {
		o := start()
		o.observe(snap(500), nil)
		o.handle(ctlMsg{K: "callend", Name: "a", Ts: 5})
		o.observe(snap(900), nil)
		calls, whole := o.allActive(2)
		if calls || whole {
			t.Fatalf("allActive = %v, %v; want neither: the calls-scope peak is the later one-request sample too", calls, whole)
		}
	})

	t.Run("a case without requests holds at neither", func(t *testing.T) {
		if calls, whole := start().allActive(0); calls || whole {
			t.Fatalf("allActive(0) = %v, %v", calls, whole)
		}
	})
}

// A case that requires every request active at its peak is valid only when both gate peaks, the
// calls-scope one and the whole-case one, were held by all of them; the record carries both.
func TestJudgeRequireAllActiveNeedsBothPeaks(t *testing.T) {
	ok := &ChildReport{CaseOK: true}
	for _, tc := range []struct {
		name         string
		calls, whole bool
		require      bool
		wantValid    bool
		wantReason   string
	}{
		{"both peaks", true, true, true, true, ""},
		{"the calls-scope peak only", true, false, true, false, "whole-case gate peak"},
		{"the whole-case peak only", false, true, true, false, "not every request was active at the gate peak"},
		{"neither", false, false, true, false, "not every request was active at the gate peak"},
		{"not required", false, false, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := judgeRecord()
			rec.AllActiveAtGatePeak, rec.AllActiveAtWholePeak = tc.calls, tc.whole
			outcome, valid, reason := judge(CaseSpec{Requests: 2, RequireAllActive: tc.require}, rec, ok, nil, true)
			if valid != tc.wantValid || (valid && outcome != "ok") || !strings.Contains(reason, tc.wantReason) {
				t.Fatalf("outcome %q valid %v reason %q, want valid %v and a reason containing %q", outcome, valid, reason, tc.wantValid, tc.wantReason)
			}
		})
	}
}

// bootLine is what the broker logs when its scratch is ready (api/internal/pushbroker/scratch.go).
func bootLine(total, request int64) string {
	return fmt.Sprintf("2026/12/02 11:57:32 INFO pushbroker scratch ready reclaimed=0 leftover_entries=0 charged_bytes=0 unit_bytes=4096 total_bytes=%d request_bytes=%d\n", total, request)
}

func scanBoot(t *testing.T, lines ...string) ScratchBudget {
	t.Helper()
	var s scratchBootScanner
	for _, l := range lines {
		// A write that ends in the middle of a line is joined with the next one.
		half := len(l) / 2
		if _, err := s.Write([]byte(l[:half])); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte(l[half:])); err != nil {
			t.Fatal(err)
		}
	}
	return s.budget()
}

// The record's scratch.budget is always the broker's own boot line; the run's request is reported
// next to it, and a budget the broker did not boot with makes the case invalid.
func TestScratchBudgetReportsWhatWasInForce(t *testing.T) {
	const gib = int64(1 << 30)

	t.Run("no request: the broker's unconfigured default", func(t *testing.T) {
		b := scanBoot(t, bootLine(2*gib, gib))
		if !b.Configured || b.Requested || b.TotalBytes != 2*gib || b.RequestBytes != gib || !b.DiffersFromChart {
			t.Fatalf("budget = %+v, want the 2 GiB / 1 GiB default, not requested, differing from the chart's", b)
		}
		if !b.inForceAsRequested() {
			t.Fatal("a run that asked for nothing is always in force as requested")
		}
	})

	t.Run("the chart's budget, asked for and booted", func(t *testing.T) {
		t.Setenv(EnvScratchTotalBytes, fmt.Sprint(gib))
		t.Setenv(EnvScratchRequestBytes, fmt.Sprint(gib))
		b := scanBoot(t, bootLine(gib, gib))
		if !b.Configured || !b.Requested || b.TotalBytes != gib || b.RequestBytes != gib ||
			b.RequestedTotalBytes != gib || b.RequestedRequestBytes != gib || b.DiffersFromChart || !b.inForceAsRequested() {
			t.Fatalf("budget = %+v, want total = request = 1 GiB, requested, matching and not differing from the chart's", b)
		}
		if !strings.Contains(b.Source, "--scratch-total") {
			t.Fatalf("source %q does not say the budget was asked for", b.Source)
		}
	})

	t.Run("a budget that was asked for and not booted", func(t *testing.T) {
		t.Setenv(EnvScratchTotalBytes, fmt.Sprint(gib))
		t.Setenv(EnvScratchRequestBytes, fmt.Sprint(gib))
		for name, b := range map[string]ScratchBudget{
			"the default came up":  scanBoot(t, bootLine(2*gib, gib)),
			"no boot line at all":  scanBoot(t),
			"another request size": scanBoot(t, bootLine(gib, gib/2)),
		} {
			if b.inForceAsRequested() {
				t.Fatalf("%s: budget %+v counts as in force as requested", name, b)
			}
			rec := judgeRecord()
			rec.Scratch.Budget = b
			outcome, valid, reason := judge(CaseSpec{}, rec, &ChildReport{CaseOK: true}, nil, true)
			if outcome != "invalid" || valid || !strings.Contains(reason, "asked for the scratch budget") {
				t.Fatalf("%s: outcome %q valid %v reason %q, want invalid for the budget", name, outcome, valid, reason)
			}
		}
	})

	t.Run("the child's own error is reported before the budget", func(t *testing.T) {
		t.Setenv(EnvScratchTotalBytes, fmt.Sprint(gib))
		t.Setenv(EnvScratchRequestBytes, fmt.Sprint(gib))
		rec := judgeRecord()
		rec.Scratch.Budget = scanBoot(t) // the child died before it booted anything
		outcome, valid, reason := judge(CaseSpec{}, rec, &ChildReport{CaseOK: false, Error: "configure the broker scratch: boom"}, nil, true)
		if outcome != "failed" || valid || !strings.Contains(reason, "boom") {
			t.Fatalf("outcome %q valid %v reason %q, want the case's own failure", outcome, valid, reason)
		}
	})
}

func TestRequestedScratch(t *testing.T) {
	const gib = int64(1 << 30)
	for _, tc := range []struct {
		name           string
		total, request *string
		wantOK         bool
		wantErr        bool
	}{
		{name: "neither is set"},
		{name: "both", total: ptr("2147483648"), request: ptr("1073741824"), wantOK: true},
		{name: "equal", total: ptr("1073741824"), request: ptr("1073741824"), wantOK: true},
		{name: "only the total", total: ptr("1073741824"), wantOK: true, wantErr: true},
		{name: "only the request", request: ptr("1073741824"), wantOK: true, wantErr: true},
		{name: "the request above the total", total: ptr("1073741824"), request: ptr("2147483648"), wantOK: true, wantErr: true},
		{name: "not an integer", total: ptr("1g"), request: ptr("1073741824"), wantOK: true, wantErr: true},
		{name: "zero", total: ptr("0"), request: ptr("0"), wantOK: true, wantErr: true},
		{name: "negative", total: ptr("-1"), request: ptr("-1"), wantOK: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{EnvScratchTotalBytes, EnvScratchRequestBytes} {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
			if tc.total != nil {
				t.Setenv(EnvScratchTotalBytes, *tc.total)
			}
			if tc.request != nil {
				t.Setenv(EnvScratchRequestBytes, *tc.request)
			}
			total, request, ok, err := requestedScratch()
			if ok != tc.wantOK || (err != nil) != tc.wantErr {
				t.Fatalf("requestedScratch() = %d, %d, %v, %v; want ok %v, error %v", total, request, ok, err, tc.wantOK, tc.wantErr)
			}
			if tc.name == "both" && (total != 2*gib || request != gib) {
				t.Fatalf("requestedScratch() = %d, %d", total, request)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// The child boots the scratch with the requested budget, under its TMPDIR, before the case; a run that
// asked for none touches nothing, and a binary that registered no configurer refuses a request.
func TestConfigureScratch(t *testing.T) {
	prev := scratchConfigurer
	t.Cleanup(func() { scratchConfigurer = prev })
	base := t.TempDir()
	t.Setenv("TMPDIR", base)

	type call struct {
		dir            string
		total, request int64
	}
	var calls []call
	scratchConfigurer = func(dir string, total, request int64) error {
		calls = append(calls, call{dir, total, request})
		return nil
	}

	t.Run("nothing asked for", func(t *testing.T) {
		_ = os.Unsetenv(EnvScratchTotalBytes)
		_ = os.Unsetenv(EnvScratchRequestBytes)
		if err := configureScratch(); err != nil || len(calls) != 0 {
			t.Fatalf("configureScratch() = %v after %v; want no call and no error", err, calls)
		}
	})

	t.Run("asked for", func(t *testing.T) {
		t.Setenv(EnvScratchTotalBytes, "1073741824")
		t.Setenv(EnvScratchRequestBytes, "536870912")
		if err := configureScratch(); err != nil {
			t.Fatal(err)
		}
		if want := (call{base, 1 << 30, 512 << 20}); len(calls) != 1 || calls[0] != want {
			t.Fatalf("calls = %v, want exactly %v", calls, want)
		}
	})

	t.Run("the configurer fails", func(t *testing.T) {
		t.Setenv(EnvScratchTotalBytes, "1073741824")
		t.Setenv(EnvScratchRequestBytes, "1073741824")
		scratchConfigurer = func(string, int64, int64) error { return fmt.Errorf("scratch is already configured") }
		if err := configureScratch(); err == nil || !strings.Contains(err.Error(), "already configured") {
			t.Fatalf("configureScratch() = %v, want the configurer's error", err)
		}
	})

	t.Run("no configurer in the binary", func(t *testing.T) {
		t.Setenv(EnvScratchTotalBytes, "1073741824")
		t.Setenv(EnvScratchRequestBytes, "1073741824")
		scratchConfigurer = nil
		if err := configureScratch(); err == nil || !strings.Contains(err.Error(), "candidate-only") {
			t.Fatalf("configureScratch() = %v, want the candidate-only refusal", err)
		}
	})
}

// The driver puts the requested budget into the container's environment, and only when one was asked
// for: the default run's container is exactly what it was. The base tree has no scratch to configure.
func TestDriverScratchBudget(t *testing.T) {
	newDriver := func(d Driver) (*Driver, error) {
		d.Dir = t.TempDir()
		return NewDriver(d)
	}

	d, err := newDriver(Driver{Tree: "candidate"})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.scratchBudgetArgs(); len(got) != 0 {
		t.Fatalf("a run that asked for no budget passes %v into the container", got)
	}

	d, err = newDriver(Driver{Tree: "candidate", ScratchTotalBytes: 1 << 30, ScratchRequestBytes: 512 << 20})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-e", EnvScratchTotalBytes + "=1073741824", "-e", EnvScratchRequestBytes + "=536870912"}
	if got := d.scratchBudgetArgs(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("container arguments = %v, want %v", got, want)
	}

	for name, dr := range map[string]Driver{
		"only the total":              {Tree: "candidate", ScratchTotalBytes: 1 << 30},
		"only the request":            {Tree: "candidate", ScratchRequestBytes: 1 << 30},
		"the request above the total": {Tree: "candidate", ScratchTotalBytes: 1 << 20, ScratchRequestBytes: 1 << 30},
		"negative":                    {Tree: "candidate", ScratchTotalBytes: -1, ScratchRequestBytes: -1},
	} {
		if _, err := newDriver(dr); err == nil {
			t.Errorf("%s: NewDriver accepted the budget", name)
		}
	}
	if _, err := newDriver(Driver{Tree: "base", ScratchTotalBytes: 1 << 30, ScratchRequestBytes: 1 << 30}); err == nil || !strings.Contains(err.Error(), "candidate-only") {
		t.Fatalf("NewDriver for the base tree with a scratch budget = %v, want the candidate-only refusal", err)
	}
	if _, err := newDriver(Driver{Tree: "base"}); err != nil {
		t.Fatalf("the base tree without a scratch budget: %v", err)
	}
}

// A phase marker keeps the observer's gate peak as of the marker and leaves the whole-case peak
// alone: a later, higher sample raises the second and not the first.
func TestObserverPhasePeakIsThePeakUpToTheMarker(t *testing.T) {
	o := newObserver(CaseSpec{ID: "x", Requests: 1})
	later := time.Now().Add(time.Hour).UnixNano() // past the idle settle time
	snap := func(gate uint64) sample { return sample{Unix: later, Mem: MemSnapshot{Gate: gate, Current: gate}} }

	o.handle(ctlMsg{K: "mark", Name: "idle_start", Ts: 1})
	o.observe(snap(100), nil)
	o.handle(ctlMsg{K: "mark", Name: "idle_end", Ts: 2})
	o.handle(ctlMsg{K: "callstart", Name: "req", Ts: 3, Request: true})
	o.observe(snap(500), nil)
	o.observe(snap(800), nil)
	o.observe(snap(300), nil)
	o.handle(ctlMsg{K: "mark", Name: "decoded", Ts: 4, Phase: true})
	o.observe(snap(2000), nil)
	o.handle(ctlMsg{K: "callend", Name: "req", Ts: 5})

	if len(o.phases) != 1 || o.phases[0].Name != "decoded" {
		t.Fatalf("phases: %+v", o.phases)
	}
	if got := o.phases[0].Gate.Bytes; got != 800 {
		t.Errorf("the peak up to the marker is %d, want 800", got)
	}
	if got := o.peakAll.Gate.Bytes; got != 2000 {
		t.Errorf("the whole-case peak is %d, want 2000", got)
	}
	if reqs := o.phases[0].Gate.ActiveRequests; len(reqs) != 1 || reqs[0] != "req" {
		t.Errorf("active requests at the phase peak: %v", reqs)
	}
}
