package workersvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4910 D4: how the three publication services answer the broker's disk scratch. A scratch
// busy refusal (the shared budget, the request's budget, the fetched-object cap, a degraded
// accounting, and any of them swallowed by go-git) is answered as busy; a disk error is transient
// and, because the broker joins it with the error the call would otherwise have returned, it must
// win over every definitive sentinel it is joined with. These tests drive the public services (and
// publishOutcome, pushDefinitelyRefused and brokerErrClass, which the brief names) over fake stores
// and stubbed brokers, and read the logs back through the global slog default (installCapture), so
// they must not run in parallel. The database-backed claims (no row, no marker, the store's lifetime
// around the send) are in broker_scratch_livedb_test.go.

// scratchBusyCase is one busy-class error the broker can return, and what its log line must carry.
type scratchBusyCase struct {
	name     string
	err      error
	reason   string // the refusal line's reason token
	degraded bool   // the line carries scratch_degraded=true
	warn     bool   // the line is a WARN (a deterministic refusal, or a degraded accounting)
}

func scratchBusyCases() []scratchBusyCase {
	return []scratchBusyCase{
		{name: "total exhausted", err: pushbroker.ErrScratchExhausted, reason: "exhausted"},
		{name: "degraded accounting", err: pushbroker.ErrScratchDegraded, reason: "exhausted", degraded: true, warn: true},
		{name: "request budget", err: pushbroker.ErrScratchRequestBudget, reason: "request_budget", warn: true},
		{name: "fetched object cap", err: pushbroker.ErrFetchedPackTooLarge, reason: "fetched_object_cap", warn: true},
		{name: "swallowed request budget", err: fmt.Errorf("%w: %w", pushbroker.ErrScratchRefusalUnreported, pushbroker.ErrScratchRequestBudget),
			reason: "request_budget", warn: true},
		{name: "swallowed exhaustion", err: fmt.Errorf("%w: %w", pushbroker.ErrScratchRefusalUnreported, pushbroker.ErrScratchExhausted),
			reason: "exhausted"},
		{name: "wrapped with a path", err: fmt.Errorf("pushbroker: fetch: %w", pushbroker.ErrScratchRequestBudget),
			reason: "request_budget", warn: true},
	}
}

// scratchDefinitive are the broker's definitive refusals a latched disk error can be joined with.
var scratchDefinitive = []struct {
	name string
	err  error
}{
	{"not_descendant", pushbroker.ErrNotDescendant},
	{"workflow_scope", pushbroker.ErrWorkflowScopeRejected},
	{"ci_config_guard", pushbroker.ErrCIConfigGuard},
	{"tip_missing", pushbroker.ErrTipMissing},
	{"pack_too_large", pushbroker.ErrPackTooLarge},
	{"pack_invalid", pushbroker.ErrPackInvalid},
	{"invalid_ref", pushbroker.ErrInvalidRef},
	{"terminal_prior_moved", pushbroker.ErrTerminalPriorMoved},
	{"terminal_root_unreachable", pushbroker.ErrTerminalRootUnreachable},
	{"terminal_tree_mismatch", pushbroker.ErrTerminalTreeMismatch},
	{"terminal_walk_too_large", pushbroker.ErrTerminalWalkTooLarge},
}

// scratchIOCase is one error of the I/O class: a disk error alone, or joined with a definitive
// sentinel exactly as the broker's latch joins it (errors.Join(ErrScratchIO, err)).
type scratchIOCase struct {
	name string
	err  error
}

func scratchIOCases() []scratchIOCase {
	cases := []scratchIOCase{
		{"bare", pushbroker.ErrScratchIO},
		{"latched success", fmt.Errorf("%w: %w", pushbroker.ErrScratchIO, syscall.EIO)},
	}
	for _, d := range scratchDefinitive {
		cases = append(cases, scratchIOCase{"joined with " + d.name, errors.Join(pushbroker.ErrScratchIO, d.err)})
	}
	return cases
}

// scratchRefusalRecords returns the captured scratch refusal lines.
func scratchRefusalRecords(c *captureHandler) []captureRecord {
	var out []captureRecord
	for _, r := range c.snapshot() {
		if r.msg == scratchRefusalMsg {
			out = append(out, r)
		}
	}
	return out
}

// requireScratchRefusal checks exactly one refusal line, with the path, run and repository it was
// raised for, the reason token, the level, and scratch_degraded only on a degraded refusal.
func requireScratchRefusal(t *testing.T, c *captureHandler, path string, runID uuid.UUID, repoID pgtype.UUID, tc scratchBusyCase) {
	t.Helper()
	recs := scratchRefusalRecords(c)
	if len(recs) != 1 {
		t.Fatalf("scratch refusal lines = %d, want exactly 1: %v", len(recs), recs)
	}
	r := recs[0]
	r.requireStr(t, "path", path)
	r.requireStr(t, "run_id", runID.String())
	r.requireStr(t, "repo_id", uuid.UUID(repoID.Bytes).String())
	r.requireStr(t, "reason", tc.reason)
	wantLevel := slog.LevelInfo
	if tc.warn {
		wantLevel = slog.LevelWarn
	}
	if r.level != wantLevel {
		t.Fatalf("refusal level = %v, want %v", r.level, wantLevel)
	}
	v, has := r.attrs["scratch_degraded"]
	switch {
	case tc.degraded && (!has || v.Kind() != slog.KindBool || !v.Bool()):
		t.Fatalf("a degraded refusal must carry scratch_degraded=true: %v", r.attrs)
	case !tc.degraded && has:
		t.Fatalf("only a degraded refusal carries scratch_degraded: %v", r.attrs)
	}
	// The line carries ids and fixed tokens only: never the error's text.
	for k, a := range r.attrs {
		if strings.Contains(a.String(), "detail that must not be logged") {
			t.Fatalf("refusal attribute %s carries the error text: %v", k, a)
		}
	}
}

func TestPushDefinitelyRefusedScratchClasses(t *testing.T) {
	for _, tc := range scratchBusyCases() {
		t.Run("busy "+tc.name, func(t *testing.T) {
			if !pushDefinitelyRefused(tc.err) {
				t.Fatalf("pushDefinitelyRefused(%v) = false, want true: nothing was sent, so the attempt row must clear", tc.err)
			}
		})
	}
	for _, tc := range scratchIOCases() {
		t.Run("io "+tc.name, func(t *testing.T) {
			if pushDefinitelyRefused(tc.err) {
				t.Fatalf("pushDefinitelyRefused(%v) = true: a disk error is no proof of refusal, whatever it is joined with", tc.err)
			}
		})
	}
	// Controls: the definitive sentinels alone still are, and an unclassified error is not.
	for _, d := range []error{pushbroker.ErrNotDescendant, pushbroker.ErrWorkflowScopeRejected, pushbroker.ErrTipMissing,
		pushbroker.ErrPackTooLarge, pushbroker.ErrPackInvalid, pushbroker.ErrCIConfigGuard} {
		if !pushDefinitelyRefused(d) {
			t.Fatalf("pushDefinitelyRefused(%v) = false, want true", d)
		}
	}
	if pushDefinitelyRefused(errors.New("transport reset")) || pushDefinitelyRefused(context.Canceled) {
		t.Fatal("an unclassified error or a context error must not count as a definitive refusal")
	}
}

// publishOutcome over every scratch class, including the joined errors a latch produces.
func TestPublishOutcomeScratchClasses(t *testing.T) {
	svc := New(&fakeStore{}, newBox(t), testParams())
	newPush := func() *checkpointPush {
		return &checkpointPush{s: svc, runID: uuid.New(), ref: "refs/uzi-checkpoints/agent/issue-4910",
			run: store.Run{RepoID: pgconv.UUID(uuid.New())}}
	}
	wantBusy := PublishResult{Published: false, Ref: "", Skipped: "busy"} // byte-identical to the slot refusal

	for _, tc := range scratchBusyCases() {
		t.Run("busy "+tc.name, func(t *testing.T) {
			res, settle, err := svc.publishOutcome(context.Background(), newPush(), false, traceTestTip, tc.err)
			if err != nil || settle || res != wantBusy {
				t.Fatalf("publishOutcome(%v) = %+v, settle=%v, %v; want the benign busy skip %+v", tc.err, res, settle, err, wantBusy)
			}
		})
	}
	for _, tc := range scratchIOCases() {
		t.Run("io "+tc.name, func(t *testing.T) {
			res, settle, err := svc.publishOutcome(context.Background(), newPush(), false, traceTestTip, tc.err)
			if err == nil || settle || res != (PublishResult{}) {
				t.Fatalf("publishOutcome(%v) = %+v, settle=%v, %v; want the 5xx error of the fetch class and no skip", tc.err, res, settle, err)
			}
		})
	}
	t.Run("io error text is scrubbed like the default arm", func(t *testing.T) {
		leak := fmt.Errorf("%w: open \"https://uzi-bot:%s@forge.example/team/repo.git\"", pushbroker.ErrScratchIO, tracePAT())
		_, _, err := svc.publishOutcome(context.Background(), newPush(), false, traceTestTip, leak)
		if err == nil || strings.Contains(err.Error(), tracePAT()) {
			t.Fatalf("error = %v, want an error without the credential", err)
		}
	})

	// Controls: the same arms still answer the definitive sentinels alone.
	for _, tc := range []struct {
		err  error
		skip string
	}{
		{pushbroker.ErrNotDescendant, "not_descendant"},
		{pushbroker.ErrWorkflowScopeRejected, "workflow_scope"},
		{pushbroker.ErrCIConfigGuard, "ci_config_guard"},
		{pushbroker.ErrTipMissing, "tip_missing"},
		{pushbroker.ErrPackTooLarge, "pack_too_large"},
		{pushbroker.ErrPackInvalid, "pack_invalid"},
	} {
		res, _, err := svc.publishOutcome(context.Background(), newPush(), false, traceTestTip, tc.err)
		if err != nil || res.Skipped != tc.skip {
			t.Fatalf("publishOutcome(%v) = %+v, %v; want the %s skip", tc.err, res, err, tc.skip)
		}
	}
}

// Through the whole live publish: a busy refusal is the benign busy skip with its refusal line and
// the fixed trace tokens; the broker is called once and no secret or error text reaches a log.
func TestLivePublishAnswersAScratchBusyRefusalAsTheBusySkip(t *testing.T) {
	for _, tc := range scratchBusyCases() {
		t.Run(tc.name, func(t *testing.T) {
			logs := installCapture(t)
			calls := 0
			f := newLiveTraceFixture(t, func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
				calls++
				return pushbroker.Result{}, fmt.Errorf("%w: detail that must not be logged", tc.err)
			})
			res, err := f.publish()
			if err != nil || res.Published || res.Skipped != "busy" || res.Detail != "" || calls != 1 {
				t.Fatalf("publish = %+v, %v after %d broker calls; want the busy skip after one call", res, err, calls)
			}
			ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
			ev[2].requireStr(t, "result", "scratch_busy")
			ev[3].requireStr(t, "outcome", "skipped:busy")
			requireScratchRefusal(t, logs, publishPathLive, f.runID, f.run.RepoID, tc)
			requireNoSecrets(t, logs, "detail that must not be logged")
		})
	}
}

// A disk error is the 5xx of the fetch class, never a skip, whatever it is joined with, and it never
// takes the supersession fallback of a not_descendant (which would free another run's slot on the
// strength of an ancestry read through a failing disk).
func TestLivePublishAnswersAScratchIOErrorAsAFetchFailure(t *testing.T) {
	for _, tc := range scratchIOCases() {
		t.Run(tc.name, func(t *testing.T) {
			logs := installCapture(t)
			calls, freed := 0, 0
			f := newLiveTraceFixture(t, func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
				calls++
				return pushbroker.Result{}, tc.err
			})
			f.svc.freeCheckpointSlotHook = func(context.Context, store.Run, string) bool {
				freed++
				return true
			}
			res, err := f.publish()
			if err == nil || res.Published || res.Skipped != "" || calls != 1 || freed != 0 {
				t.Fatalf("publish = %+v, %v after %d broker calls and %d slot freeings; want one broker call, an error and no supersession", res, err, calls, freed)
			}
			ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
			ev[2].requireStr(t, "result", "scratch_io")
			ev[3].requireStr(t, "outcome", "error")
			if recs := scratchRefusalRecords(logs); len(recs) != 0 {
				t.Fatalf("a disk error logged a busy refusal line: %v", recs)
			}
		})
	}
	t.Run("control: a bare not_descendant still frees the slot and retries", func(t *testing.T) {
		calls, freed := 0, 0
		f := newLiveTraceFixture(t, func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
			calls++
			return pushbroker.Result{}, pushbroker.ErrNotDescendant
		})
		f.svc.freeCheckpointSlotHook = func(context.Context, store.Run, string) bool {
			freed++
			return true
		}
		res, err := f.publish()
		if err != nil || res.Skipped != "not_descendant" || calls != 2 || freed != 1 {
			t.Fatalf("publish = %+v, %v after %d broker calls and %d slot freeings; want the retry after one freeing", res, err, calls, freed)
		}
	})
}

// brokerErrClass logs the scratch classes first, so a joined error is never logged as a definitive
// refusal.
func TestBrokerErrClassScratchPrecedence(t *testing.T) {
	for _, tc := range scratchBusyCases() {
		if got := brokerErrClass(tc.err); got != "scratch_busy" {
			t.Fatalf("brokerErrClass(%s) = %q, want scratch_busy", tc.name, got)
		}
	}
	for _, tc := range scratchIOCases() {
		if got := brokerErrClass(tc.err); got != "scratch_io" {
			t.Fatalf("brokerErrClass(%s) = %q, want scratch_io", tc.name, got)
		}
	}
	// Controls: the definitive sentinels alone and the context errors keep their classes.
	for _, tc := range []struct {
		err  error
		want string
	}{
		{pushbroker.ErrNotDescendant, "not_descendant"},
		{pushbroker.ErrCIConfigGuard, "ci_config_guard"},
		{pushbroker.ErrPackInvalid, "pack_invalid"},
		{context.DeadlineExceeded, "timeout"},
		{context.Canceled, "canceled"},
		{errors.New("transport reset"), "error"},
	} {
		if got := brokerErrClass(tc.err); got != tc.want {
			t.Fatalf("brokerErrClass(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func heldScratchRequest() HeldPublishRequest {
	return HeldPublishRequest{Generation: 1, Tip: heldTestTip, Coverage: heldTestCov}
}

// A busy refusal of the held preparation is ErrBrokerScratchBusy, returned before the invoke
// transaction: the fixture has no transaction beginner, so reaching heldInvoke would answer another
// error. The send is never reached.
func TestHeldPublishAnswersAScratchBusyRefusalBeforeTheInvoke(t *testing.T) {
	for _, tc := range scratchBusyCases() {
		t.Run(tc.name, func(t *testing.T) {
			logs := installCapture(t)
			svc, w, r := newHeldTraceFixture(t, false)
			prepares := 0
			svc.heldPrepareFn = func(context.Context, pushbroker.HeldPackOptions) (*pushbroker.PreparedHeldPack, error) {
				prepares++
				return nil, fmt.Errorf("%w: detail that must not be logged", tc.err)
			}
			svc.heldSendFn = func(context.Context, *pushbroker.PreparedHeldPack) (pushbroker.HeldCreateOutcome, error) {
				t.Fatal("the send was reached after a scratch refusal")
				return pushbroker.HeldCreateUnknown, nil
			}

			_, err := svc.PublishHeld(context.Background(), w, r.ID, heldScratchRequest(), []byte("held-pack"))
			var refusal *HeldRefusal
			if !errors.Is(err, ErrBrokerScratchBusy) || errors.As(err, &refusal) || prepares != 1 {
				t.Fatalf("PublishHeld error = %v after %d prepares, want ErrBrokerScratchBusy (and no refusal) after one", err, prepares)
			}
			ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
			ev[2].requireStr(t, "result", "scratch_busy")
			ev[3].requireStr(t, "outcome", "skipped:busy")
			ev[3].requireInt(t, "attempts", 1)
			requireScratchRefusal(t, logs, publishPathHeld, r.ID, r.RepoID, tc)
			requireNoSecrets(t, logs, "detail that must not be logged")
		})
	}
}

// A disk error is the retryable forge_unavailable refusal, whatever definitive sentinel it is joined
// with, and the definitive sentinels alone keep their own reasons.
func TestHeldPublishAnswersAScratchIOErrorAsForgeUnavailable(t *testing.T) {
	for _, tc := range scratchIOCases() {
		t.Run(tc.name, func(t *testing.T) {
			logs := installCapture(t)
			svc, w, r := newHeldTraceFixture(t, false)
			svc.heldPrepareFn = func(context.Context, pushbroker.HeldPackOptions) (*pushbroker.PreparedHeldPack, error) {
				return nil, tc.err
			}
			_, err := svc.PublishHeld(context.Background(), w, r.ID, heldScratchRequest(), []byte("held-pack"))
			var refusal *HeldRefusal
			if !errors.As(err, &refusal) || refusal.Reason != HeldReasonForgeUnavailable {
				t.Fatalf("PublishHeld error = %v, want the retryable forge_unavailable refusal", err)
			}
			ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
			ev[2].requireStr(t, "result", "scratch_io")
			ev[3].requireStr(t, "outcome", "skipped:forge_unavailable")
			if recs := scratchRefusalRecords(logs); len(recs) != 0 {
				t.Fatalf("a disk error logged a busy refusal line: %v", recs)
			}
		})
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{pushbroker.ErrPackTooLarge, HeldReasonPackTooLarge},
		{pushbroker.ErrPackInvalid, HeldReasonPackInvalid},
		{pushbroker.ErrInvalidRef, HeldReasonPackInvalid},
		{pushbroker.ErrTipMissing, HeldReasonTipMissing},
		{pushbroker.ErrCIConfigGuard, HeldReasonCIConfigGuard},
	} {
		svc, w, r := newHeldTraceFixture(t, false)
		svc.heldPrepareFn = func(context.Context, pushbroker.HeldPackOptions) (*pushbroker.PreparedHeldPack, error) {
			return nil, tc.err
		}
		_, err := svc.PublishHeld(context.Background(), w, r.ID, heldScratchRequest(), []byte("held-pack"))
		var refusal *HeldRefusal
		if !errors.As(err, &refusal) || refusal.Reason != tc.want {
			t.Fatalf("control: PublishHeld(%v) = %v, want the %s refusal", tc.err, err, tc.want)
		}
	}
}

// A busy refusal of the terminal preparation is ErrBrokerScratchBusy, returned before the bind
// transaction: the fixture's transaction beginner fails, so reaching terminalBind would answer that
// failure instead.
func TestTerminalPublishAnswersAScratchBusyRefusalBeforeTheBind(t *testing.T) {
	for _, tc := range scratchBusyCases() {
		t.Run(tc.name, func(t *testing.T) {
			logs := installCapture(t)
			svc, w, r, req := newTerminalTraceFixture(t)
			prepares := 0
			svc.terminal.prepare = func(context.Context, pushbroker.TerminalPackOptions) (*pushbroker.PreparedTerminalPack, error) {
				prepares++
				return nil, fmt.Errorf("%w: detail that must not be logged", tc.err)
			}
			svc.terminal.sendCreate = func(context.Context, *pushbroker.PreparedTerminalPack) (pushbroker.TerminalOutcome, error) {
				t.Fatal("the send was reached after a scratch refusal")
				return pushbroker.TerminalUnknown, nil
			}

			_, err := svc.PublishTerminal(context.Background(), w, r.ID, req)
			var refusal *TerminalRefusal
			if !errors.Is(err, ErrBrokerScratchBusy) || errors.As(err, &refusal) || prepares != 1 {
				t.Fatalf("PublishTerminal error = %v after %d prepares, want ErrBrokerScratchBusy (and no refusal) after one", err, prepares)
			}
			ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
			ev[2].requireStr(t, "result", "scratch_busy")
			ev[3].requireStr(t, "outcome", "skipped:busy")
			ev[3].requireInt(t, "attempts", 1)
			requireScratchRefusal(t, logs, publishPathTerminal, r.ID, r.RepoID, tc)
			requireNoSecrets(t, logs, "detail that must not be logged")
		})
	}
}

// A disk error is the retryable forge_unavailable refusal, whatever definitive sentinel it is joined
// with (the terminal prior-ref read, the connectivity walk and the guards all read the scratch after
// the fetch), and the definitive sentinels alone keep their own reasons.
func TestTerminalPublishAnswersAScratchIOErrorAsForgeUnavailable(t *testing.T) {
	for _, tc := range scratchIOCases() {
		t.Run(tc.name, func(t *testing.T) {
			logs := installCapture(t)
			svc, w, r, req := newTerminalTraceFixture(t)
			svc.terminal.prepare = func(context.Context, pushbroker.TerminalPackOptions) (*pushbroker.PreparedTerminalPack, error) {
				return nil, tc.err
			}
			_, err := svc.PublishTerminal(context.Background(), w, r.ID, req)
			var refusal *TerminalRefusal
			if !errors.As(err, &refusal) || refusal.Reason != apitypes.TerminalReasonForgeUnavailable {
				t.Fatalf("PublishTerminal error = %v, want the retryable forge_unavailable refusal", err)
			}
			ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
			ev[2].requireStr(t, "result", "scratch_io")
			ev[3].requireStr(t, "outcome", "skipped:forge_unavailable")
			if recs := scratchRefusalRecords(logs); len(recs) != 0 {
				t.Fatalf("a disk error logged a busy refusal line: %v", recs)
			}
		})
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{pushbroker.ErrPackTooLarge, apitypes.TerminalReasonPackTooLarge},
		{pushbroker.ErrPackInvalid, apitypes.TerminalReasonPackInvalid},
		{pushbroker.ErrInvalidRef, apitypes.TerminalReasonPackInvalid},
		{pushbroker.ErrTipMissing, apitypes.TerminalReasonTipMissing},
		{pushbroker.ErrCIConfigGuard, apitypes.TerminalReasonCIConfigGuard},
		{pushbroker.ErrNotDescendant, apitypes.TerminalReasonNotDescendant},
		{pushbroker.ErrTerminalRootUnreachable, apitypes.TerminalReasonRootUnreachable},
		{pushbroker.ErrTerminalTreeMismatch, apitypes.TerminalReasonTreeMismatch},
		{pushbroker.ErrTerminalWalkTooLarge, apitypes.TerminalReasonWalkTooLarge},
		{pushbroker.ErrTerminalPriorMoved, apitypes.TerminalReasonForeignTip},
	} {
		svc, w, r, req := newTerminalTraceFixture(t)
		svc.terminal.prepare = func(context.Context, pushbroker.TerminalPackOptions) (*pushbroker.PreparedTerminalPack, error) {
			return nil, tc.err
		}
		_, err := svc.PublishTerminal(context.Background(), w, r.ID, req)
		var refusal *TerminalRefusal
		if !errors.As(err, &refusal) || refusal.Reason != tc.want {
			t.Fatalf("control: PublishTerminal(%v) = %v, want the %s refusal", tc.err, err, tc.want)
		}
	}
}
