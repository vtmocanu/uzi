package handler

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// Issue #4921 (m1.11): the two pass/fail gates of the analytics measurement harnesses (build tag
// analyticsevidence), extracted so they compile and are unit-tested WITHOUT the tag and without a
// database. The tagged harnesses call these functions, so the gates the unit tests exercise are the
// gates the measurements run.
//
//   - rsSampleWorkload is the per-workload request loop of
//     TestAnalyticsReliabilityRouteSamplerEvidenceLiveDB. A warm-up request is held to the same
//     deadline as a measured one (it used to discard its duration), so a first request that is slow
//     because of a cold cache fails the run rather than hiding behind the discarded warm-up.
//   - pcFinishSectionsPass evaluates the all-sections scheduler pass of
//     TestAnalyticsPrecomputeEvidenceLiveDB. A pass that published every section but took longer
//     than the scheduler's build bound now fails, where it used to log COMPLETE.
//
// Nothing here references a symbol defined only in a tagged file; the deadline, the bound and the
// pinned instant are parameters (the callers pass store.AnalyticsSnapshotDeadline, pcBuildBound and
// rsNowRFC, the unit tests pass small values).

// evidenceReporter is the slice of *testing.T the gates need, so they can run against a fake.
type evidenceReporter interface {
	Errorf(format string, args ...any)
	Logf(format string, args ...any)
}

var _ evidenceReporter = (*testing.T)(nil)

// rsCrossCheckKind matches a supporting row of the cross_check kind (candidate only).
var rsCrossCheckKind = regexp.MustCompile(`"kind"\s*:\s*"cross_check"`)

// rsPinnedInstant returns the patterns, tolerant of JSON whitespace, for the envelope's generated_at
// and to, both the request's pinned instant (present on the base too).
func rsPinnedInstant(nowRFC string) (generatedAt, to *regexp.Regexp) {
	q := regexp.QuoteMeta(nowRFC)
	return regexp.MustCompile(`"generated_at"\s*:\s*"` + q + `"`), regexp.MustCompile(`"to"\s*:\s*"` + q + `"`)
}

func pcMs(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// rsStats returns the median (mean of the middle two for an even count), nearest-rank p95 and max.
func rsStats(in []time.Duration) (median, p95, maxD time.Duration) {
	if len(in) == 0 {
		return 0, 0, 0
	}
	s := append([]time.Duration(nil), in...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	if n%2 == 1 {
		median = s[n/2]
	} else {
		median = (s[n/2-1] + s[n/2]) / 2
	}
	rank := (95*n + 99) / 100 // ceil(0.95 n)
	return median, s[max(rank-1, 0)], s[n-1]
}

// rsSampleWorkload issues warm discarded-but-checked warm-up requests and n measured requests of one
// workload through do and reports every failure on rep: a non-200 status (warm-up or measured), a
// request (warm-up or measured) longer than deadline, a first measured response without the pinned
// instant nowRFC as generated_at and to, and a workload with no 200 sample. It logs the RESULT and
// SAMPLES lines on rep.Logf. Latencies of warm-ups are checked but never enter the statistics.
func rsSampleWorkload(rep evidenceReporter, name, path string, do func() (status int, body string, dur time.Duration), warm, n int, deadline time.Duration, nowRFC string) {
	generatedAt, to := rsPinnedInstant(nowRFC)
	for i := 0; i < warm; i++ {
		status, body, d := do()
		if status != http.StatusOK {
			rep.Errorf("%s warm-up %d: status %d, want 200: %.200s", name, i+1, status, body)
		}
		if d > deadline {
			rep.Errorf("%s warm-up %d took %s, over the %s analytics deadline", name, i+1, d, deadline)
		}
	}
	var durs []time.Duration
	statuses := map[int]int{}
	var size, withSupporting, withSnapshot, withCrossCheck int
	var over []string
	firstChecked := false
	for i := 0; i < n; i++ {
		status, body, d := do()
		statuses[status]++
		if status != http.StatusOK {
			rep.Errorf("%s request %d: status %d, want 200: %.200s", name, i+1, status, body)
			continue
		}
		// The envelope's generated_at and to are the request's pinned instant on every live
		// response, base and candidate alike: the first measured response of each workload proves the
		// handler clock reached the response, not only h.now().
		if !firstChecked {
			firstChecked = true
			if !generatedAt.MatchString(body) || !to.MatchString(body) {
				rep.Errorf("%s: the first measured response does not carry the pinned instant %s as generated_at and to: %.300s", name, nowRFC, body)
			}
		}
		if d > deadline {
			over = append(over, fmt.Sprintf("%.1fms", pcMs(d)))
			rep.Errorf("%s request %d took %s, over the %s analytics deadline", name, i+1, d, deadline)
		}
		durs = append(durs, d)
		size = len(body)
		if strings.Contains(body, `"supporting_failures"`) {
			withSupporting++
		}
		if strings.Contains(body, `"snapshot"`) {
			withSnapshot++
		}
		// A log, not a check: the base has no cross_check supporting kind. The candidate's count is
		// compared with the sample count by the reader.
		if rsCrossCheckKind.MatchString(body) {
			withCrossCheck++
		}
	}
	keys := make([]int, 0, len(statuses))
	for k := range statuses {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d=%d", k, statuses[k]))
	}
	med, p95, mx := rsStats(durs)
	rep.Logf("RESULT workload=%s path=%s samples=%d/%d statuses[%s] median=%.1fms p95=%.1fms max=%.1fms bytes=%d body_has_supporting_failures=%d body_has_snapshot=%d body_has_cross_check_kind=%d over_deadline=%d",
		name, path, len(durs), n, strings.Join(parts, " "), pcMs(med), pcMs(p95), pcMs(mx), size, withSupporting, withSnapshot, withCrossCheck, len(over))
	ms := make([]string, len(durs))
	for i, d := range durs {
		ms[i] = fmt.Sprintf("%.1f", pcMs(d))
	}
	rep.Logf("SAMPLES workload=%s ms=%s", name, strings.Join(ms, ","))
	if len(durs) == 0 {
		rep.Errorf("%s: no 200 sample", name)
	}
}

// pcSectionsAdvisory is the advisory 5 minute mark logged as over_5min; only the bound fails a pass.
const pcSectionsAdvisory = 5 * time.Minute

// pcFinishSectionsPass evaluates one all-sections scheduler pass: unpublished lists the sections that
// are not fully stored (including those whose status was unreadable), sections is the section count
// and total the variant count. A pass that left a section unpublished is logged INCOMPLETE and fails
// (never summed as successes). A pass that published every section but took longer than bound is
// logged OVER-BUDGET and fails: the stored documents exist, but the scheduler would have cancelled
// the build at its bound. Otherwise it logs COMPLETE.
func pcFinishSectionsPass(rep evidenceReporter, elapsed time.Duration, unpublished []string, sections, total int, bound time.Duration) {
	over := elapsed > pcSectionsAdvisory
	if len(unpublished) > 0 {
		rep.Logf("SECTIONS-PASS INCOMPLETE elapsed=%s unpublished=%s variants_total=%d over_5min=%v", elapsed.Round(time.Millisecond), strings.Join(unpublished, ","), total, over)
		rep.Errorf("INCOMPLETE pass: unpublished sections %v after %s", unpublished, elapsed)
		return
	}
	if elapsed > bound {
		rep.Logf("SECTIONS-PASS OVER-BUDGET total_wall=%s bound=%s sections=%d variants_total=%d over_5min=%v", elapsed.Round(time.Millisecond), bound, sections, total, over)
		rep.Errorf("OVER-BUDGET pass: every section published but the pass took %s, over the %s build bound", elapsed, bound)
		return
	}
	rep.Logf("SECTIONS-PASS COMPLETE total_wall=%s sections=%d variants_total=%d over_5min=%v", elapsed.Round(time.Millisecond), sections, total, over)
}

// evGateFake records what a gate reported.
type evGateFake struct{ errs, logs []string }

func (f *evGateFake) Errorf(format string, args ...any) {
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
}

func (f *evGateFake) Logf(format string, args ...any) {
	f.logs = append(f.logs, fmt.Sprintf(format, args...))
}

func (f *evGateFake) anyErr(sub string) bool {
	for _, e := range f.errs {
		if strings.Contains(e, sub) {
			return true
		}
	}
	return false
}

func (f *evGateFake) anyLog(sub string) bool {
	for _, l := range f.logs {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

const (
	evGateNow      = "2026-11-20T12:00:00Z"
	evGateDeadline = 100 * time.Millisecond
)

type evGateReply struct {
	status int
	body   string
	dur    time.Duration
}

func evGatePinnedBody() string {
	return fmt.Sprintf(`{"generated_at": %q, "to": %q, "snapshot": {}}`, evGateNow, evGateNow)
}

func evGateOK(d time.Duration) evGateReply {
	return evGateReply{http.StatusOK, evGatePinnedBody(), d}
}

// evGateScript serves the replies in order and counts the calls; an exhausted script fails the test.
func evGateScript(t *testing.T, replies []evGateReply) (do func() (int, string, time.Duration), calls *int) {
	t.Helper()
	calls = new(int)
	return func() (int, string, time.Duration) {
		if *calls >= len(replies) {
			t.Fatalf("the gate issued request %d, the script has %d", *calls+1, len(replies))
		}
		r := replies[*calls]
		*calls++
		return r.status, r.body, r.dur
	}, calls
}

func TestEvidenceGateSlowWarmUpFails(t *testing.T) {
	rep := &evGateFake{}
	do, calls := evGateScript(t, []evGateReply{
		evGateOK(10 * time.Millisecond),
		evGateOK(evGateDeadline + time.Millisecond), // the second warm-up: 200, but over the deadline
		evGateOK(10 * time.Millisecond),
		evGateOK(20 * time.Millisecond),
	})
	rsSampleWorkload(rep, "owner-30d", "/p", do, 2, 2, evGateDeadline, evGateNow)
	if *calls != 4 {
		t.Fatalf("requests issued = %d, want 4 (2 warm-ups + 2 measured)", *calls)
	}
	if len(rep.errs) != 1 || !rep.anyErr("owner-30d warm-up 2 took") || !rep.anyErr("over the 100ms analytics deadline") {
		t.Fatalf("errors = %q, want exactly the slow warm-up 2", rep.errs)
	}
	if !rep.anyLog("RESULT workload=owner-30d path=/p samples=2/2 statuses[200=2]") || !rep.anyLog("over_deadline=0") {
		t.Fatalf("the measured requests were fine and must still be logged; logs = %q", rep.logs)
	}
}

func TestEvidenceGateWarmUpAtDeadlinePasses(t *testing.T) {
	rep := &evGateFake{}
	do, _ := evGateScript(t, []evGateReply{evGateOK(evGateDeadline), evGateOK(evGateDeadline)})
	rsSampleWorkload(rep, "w", "/p", do, 1, 1, evGateDeadline, evGateNow)
	if len(rep.errs) != 0 {
		t.Fatalf("a request exactly at the deadline is within it; errors = %q", rep.errs)
	}
}

func TestEvidenceGateNon200WarmUpFails(t *testing.T) {
	rep := &evGateFake{}
	do, _ := evGateScript(t, []evGateReply{
		{http.StatusInternalServerError, "boom", time.Millisecond},
		evGateOK(time.Millisecond),
	})
	rsSampleWorkload(rep, "w", "/p", do, 1, 1, evGateDeadline, evGateNow)
	if len(rep.errs) != 1 || !rep.anyErr("w warm-up 1: status 500, want 200: boom") {
		t.Fatalf("errors = %q, want the non-200 warm-up", rep.errs)
	}
}

func TestEvidenceGateMeasuredOverDeadlineFails(t *testing.T) {
	rep := &evGateFake{}
	do, _ := evGateScript(t, []evGateReply{evGateOK(time.Millisecond), evGateOK(time.Millisecond), evGateOK(evGateDeadline * 2)})
	rsSampleWorkload(rep, "w", "/p", do, 1, 2, evGateDeadline, evGateNow)
	if len(rep.errs) != 1 || !rep.anyErr("w request 2 took") {
		t.Fatalf("errors = %q, want the slow measured request 2", rep.errs)
	}
	if !rep.anyLog("samples=2/2") || !rep.anyLog("over_deadline=1") {
		t.Fatalf("logs = %q, want the over-deadline sample counted in the RESULT line", rep.logs)
	}
}

func TestEvidenceGateNon200MeasuredAndNoSampleFail(t *testing.T) {
	rep := &evGateFake{}
	do, _ := evGateScript(t, []evGateReply{
		evGateOK(time.Millisecond), // warm-up
		{http.StatusServiceUnavailable, "later", time.Millisecond},
		{http.StatusServiceUnavailable, "later", time.Millisecond},
	})
	rsSampleWorkload(rep, "w", "/p", do, 1, 2, evGateDeadline, evGateNow)
	if !rep.anyErr("w request 1: status 503, want 200: later") || !rep.anyErr("w request 2: status 503") || !rep.anyErr("w: no 200 sample") || len(rep.errs) != 3 {
		t.Fatalf("errors = %q, want two non-200 failures and the no-sample failure", rep.errs)
	}
	if !rep.anyLog("samples=0/2 statuses[503=2]") {
		t.Fatalf("logs = %q, want the status histogram", rep.logs)
	}
}

func TestEvidenceGateFirstResponsePinnedInstantChecked(t *testing.T) {
	rep := &evGateFake{}
	stale := evGateReply{http.StatusOK, `{"generated_at": "2020-01-01T00:00:00Z", "to": "2020-01-01T00:00:00Z"}`, time.Millisecond}
	do, _ := evGateScript(t, []evGateReply{stale, evGateOK(time.Millisecond)})
	rsSampleWorkload(rep, "w", "/p", do, 0, 2, evGateDeadline, evGateNow)
	if len(rep.errs) != 1 || !rep.anyErr("the first measured response does not carry the pinned instant "+evGateNow) {
		t.Fatalf("errors = %q, want the pinned-instant failure only for the first response", rep.errs)
	}
}

func TestEvidenceGateAllFastSamplesPass(t *testing.T) {
	rep := &evGateFake{}
	body := evGatePinnedBody()[:len(evGatePinnedBody())-1] + `, "supporting_failures": [{"kind": "cross_check"}]}`
	do, calls := evGateScript(t, []evGateReply{
		evGateOK(time.Millisecond),
		{http.StatusOK, body, 2 * time.Millisecond},
		{http.StatusOK, body, 4 * time.Millisecond},
		{http.StatusOK, body, 6 * time.Millisecond},
	})
	rsSampleWorkload(rep, "w", "/p", do, 1, 3, evGateDeadline, evGateNow)
	if *calls != 4 || len(rep.errs) != 0 {
		t.Fatalf("calls=%d errors=%q, want 4 requests and no error", *calls, rep.errs)
	}
	if !rep.anyLog("samples=3/3 statuses[200=3] median=4.0ms p95=6.0ms max=6.0ms") ||
		!rep.anyLog("body_has_supporting_failures=3 body_has_snapshot=3 body_has_cross_check_kind=3 over_deadline=0") ||
		!rep.anyLog("SAMPLES workload=w ms=2.0,4.0,6.0") {
		t.Fatalf("logs = %q, want the RESULT and SAMPLES lines", rep.logs)
	}
}

func TestEvidenceGateOverBudgetPassFails(t *testing.T) {
	rep := &evGateFake{}
	pcFinishSectionsPass(rep, 11*time.Minute, nil, 5, 20, 10*time.Minute)
	if len(rep.errs) != 1 || !rep.anyErr("OVER-BUDGET pass") {
		t.Fatalf("errors = %q, want the over-budget failure for a fully published pass", rep.errs)
	}
	if !rep.anyLog("SECTIONS-PASS OVER-BUDGET total_wall=11m0s bound=10m0s sections=5 variants_total=20 over_5min=true") || rep.anyLog("SECTIONS-PASS COMPLETE") {
		t.Fatalf("logs = %q, want OVER-BUDGET and not COMPLETE", rep.logs)
	}
}

func TestEvidenceGateWithinBudgetPassPasses(t *testing.T) {
	for _, elapsed := range []time.Duration{30 * time.Second, 7 * time.Minute, 10 * time.Minute} {
		rep := &evGateFake{}
		pcFinishSectionsPass(rep, elapsed, nil, 5, 20, 10*time.Minute)
		if len(rep.errs) != 0 {
			t.Fatalf("elapsed %s: errors = %q, want none (the bound itself is within budget)", elapsed, rep.errs)
		}
		if !rep.anyLog("SECTIONS-PASS COMPLETE total_wall=") || rep.anyLog("OVER-BUDGET") {
			t.Fatalf("elapsed %s: logs = %q, want COMPLETE", elapsed, rep.logs)
		}
	}
}

func TestEvidenceGateUnpublishedSectionFails(t *testing.T) {
	rep := &evGateFake{}
	pcFinishSectionsPass(rep, time.Minute, []string{"quality(0/2 keys)", "flow(status unreadable)"}, 5, 20, 10*time.Minute)
	if len(rep.errs) != 1 || !rep.anyErr("INCOMPLETE pass: unpublished sections [quality(0/2 keys) flow(status unreadable)] after 1m0s") {
		t.Fatalf("errors = %q, want the incomplete failure", rep.errs)
	}
	if !rep.anyLog("SECTIONS-PASS INCOMPLETE elapsed=1m0s unpublished=quality(0/2 keys),flow(status unreadable) variants_total=20 over_5min=false") || rep.anyLog("SECTIONS-PASS COMPLETE") {
		t.Fatalf("logs = %q, want INCOMPLETE and not COMPLETE", rep.logs)
	}
}

func TestEvidenceGateUnpublishedAndOverBudgetReportsIncompleteOnce(t *testing.T) {
	rep := &evGateFake{}
	pcFinishSectionsPass(rep, 20*time.Minute, []string{"spend(0/1 keys)"}, 5, 20, 10*time.Minute)
	if len(rep.errs) != 1 || !rep.anyErr("INCOMPLETE pass") || !rep.anyLog("over_5min=true") {
		t.Fatalf("errors = %q logs = %q, want one INCOMPLETE failure that notes the pass was also over 5 minutes", rep.errs, rep.logs)
	}
}

// TestEvidenceGatesWiredIntoHarnesses pins the wiring the unit tests above rely on: the tagged
// harnesses must evaluate their gates through rsSampleWorkload and pcFinishSectionsPass. Restoring
// the old inline loop or pass evaluation in place of the call (the helpers kept) leaves every test
// above green, so this reads the tagged sources (go/parser ignores build constraints) and requires
// each call inside its named harness function.
func TestEvidenceGatesWiredIntoHarnesses(t *testing.T) {
	t.Parallel()
	wiring := []struct{ file, fn, call string }{
		{"analytics_reliability_route_sampler_evidence_livedb_test.go", "TestAnalyticsReliabilityRouteSamplerEvidenceLiveDB", "rsSampleWorkload"},
		{"analytics_precomputed_evidence_livedb_test.go", "pcSectionsPhase", "pcFinishSectionsPass"},
	}
	for _, w := range wiring {
		f, err := parser.ParseFile(token.NewFileSet(), w.file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", w.file, err)
		}
		calls, found := 0, false
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name.Name != w.fn || fd.Body == nil {
				continue
			}
			found = true
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && id.Name == w.call {
						calls++
					}
				}
				return true
			})
		}
		if !found {
			t.Errorf("%s: harness function %s not found", w.file, w.fn)
			continue
		}
		if calls == 0 {
			t.Errorf("%s: %s no longer calls %s, so the unit-tested gate is not the gate the harness runs", w.file, w.fn, w.call)
		}
	}
}
