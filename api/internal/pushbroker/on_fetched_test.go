package pushbroker_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// Issue #4910 D2: every broker preparation reports its completed base fetch through an optional
// OnFetched hook, so the api can log how long the fetch took apart from the rest of the call.
// The hook fires once, after the fetch succeeded, and never for a call that failed before or
// during it. ScratchBytes is the request's charge once the fetch and its install are reconciled.

type fetchRecorder struct{ reports []pushbroker.FetchReport }

func (r *fetchRecorder) hook(rep pushbroker.FetchReport) { r.reports = append(r.reports, rep) }

func (r *fetchRecorder) requireOne(t *testing.T) {
	t.Helper()
	if len(r.reports) != 1 {
		t.Fatalf("OnFetched calls = %d, want 1", len(r.reports))
	}
	if got := r.reports[0]; got.Duration < 0 || got.ScratchBytes <= 0 {
		t.Fatalf("FetchReport = %+v, want a non-negative duration and the request's scratch charge", got)
	}
}

func TestPublishReportsTheCompletedBaseFetch(t *testing.T) {
	f := newGitFixture(t)
	base := f.commit("a.txt", "base\n", "base")
	f.pushMain()
	tip := f.commit("b.txt", "one\n", "c1")

	var rec fetchRecorder
	if _, err := pushbroker.Publish(context.Background(), pushbroker.Options{
		CloneURL: f.cloneURL(), Branch: "main", DefaultBranch: "main",
		DeclaredTip: tip, Pack: f.pack(tip, base), OnFetched: rec.hook,
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	rec.requireOne(t)
}

// An origin that already holds the declared tip is a success that returns right after the fetch:
// the fetch happened, so it is reported.
func TestPublishReportsTheFetchOfAnAlreadyCurrentTip(t *testing.T) {
	f := newGitFixture(t)
	base := f.commit("a.txt", "base\n", "base")
	f.pushMain()
	tip := f.commit("b.txt", "one\n", "c1")
	pack := f.pack(tip, base)
	opts := pushbroker.Options{CloneURL: f.cloneURL(), Branch: "main", DefaultBranch: "main", DeclaredTip: tip, Pack: pack}
	if _, err := pushbroker.Publish(context.Background(), opts); err != nil {
		t.Fatalf("first Publish: %v", err)
	}

	var rec fetchRecorder
	opts.OnFetched = rec.hook
	res, err := pushbroker.Publish(context.Background(), opts)
	if err != nil || !res.AlreadyCurrent {
		t.Fatalf("second Publish = %+v, %v; want AlreadyCurrent", res, err)
	}
	rec.requireOne(t)
}

func TestPublishDoesNotReportAFetchThatNeverCompleted(t *testing.T) {
	missing := "file://" + filepath.Join(t.TempDir(), "no-such-origin.git")
	var rec fetchRecorder
	_, err := pushbroker.Publish(context.Background(), pushbroker.Options{
		CloneURL: missing, Branch: "main", DefaultBranch: "main",
		DeclaredTip: "1111111111111111111111111111111111111111", Pack: []byte("not-a-pack"), OnFetched: rec.hook,
	})
	if err == nil {
		t.Fatal("Publish against a missing origin succeeded")
	}
	if len(rec.reports) != 0 {
		t.Fatalf("OnFetched fired %d time(s) for a call that failed before its fetch completed", len(rec.reports))
	}
}

func TestPrepareHeldPackReportsTheCompletedBaseFetch(t *testing.T) {
	_, url, _, tip, pack := termFileFixture(t)

	var rec fetchRecorder
	o := heldOpts(url, tip, pack)
	o.OnFetched = rec.hook
	p, err := pushbroker.PrepareHeldPack(context.Background(), o)
	if err != nil {
		t.Fatalf("PrepareHeldPack: %v", err)
	}
	t.Cleanup(p.Close)
	rec.requireOne(t)
}

func TestPrepareHeldPackDoesNotReportWhenTheFetchIsNeverReached(t *testing.T) {
	_, url, _, tip, _ := termFileFixture(t)

	var rec fetchRecorder
	o := heldOpts(url, tip, []byte("not-a-pack"))
	o.OnFetched = rec.hook
	if _, err := pushbroker.PrepareHeldPack(context.Background(), o); !errors.Is(err, pushbroker.ErrPackInvalid) {
		t.Fatalf("PrepareHeldPack(bad pack) = %v, want ErrPackInvalid", err)
	}
	if len(rec.reports) != 0 {
		t.Fatalf("OnFetched fired %d time(s) for a pack refused before the fetch", len(rec.reports))
	}
}

func TestPrepareTerminalPackReportsTheCompletedBaseFetch(t *testing.T) {
	_, url, _, tip, pack := termFileFixture(t)

	var rec fetchRecorder
	o := terminalOpts(url, tip, pack)
	o.OnFetched = rec.hook
	p, err := pushbroker.PrepareTerminalPack(context.Background(), o)
	if err != nil {
		t.Fatalf("PrepareTerminalPack: %v", err)
	}
	t.Cleanup(p.Close)
	rec.requireOne(t)
}
