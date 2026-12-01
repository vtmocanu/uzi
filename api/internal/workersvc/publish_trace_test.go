package workersvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4910 D2: the publication phase log. Each of the three publication services logs a start
// after admission, one start/fetched/end triple per broker call, and an end with the outcome, all
// tied by a per-call publish_id. These tests drive the public services over fake stores and
// stubbed brokers and read the events back through the global slog default (installCapture), so
// they must not run in parallel. The paths that need a live database (a held or terminal publish
// that reaches its send, the terminal-run busy lock) are covered by the LiveDB suites.

const traceTestTip = "0123456789abcdef0123456789abcdef01234567"

// tracePAT is a credential-shaped fixture assembled from fragments, so no complete token-shaped
// literal sits in source. It is the sealed forge credential of every fixture below, so a leak
// through any logged field or error would put it into a captured line.
func tracePAT() string { return "glpat-" + "Zq7Xw2Kd9Lm4" + "Rt8Vb3NcYh" }

// traceLine renders one captured record as the text a log line would carry.
func traceLine(r captureRecord) string {
	var b strings.Builder
	b.WriteString(r.msg)
	for k, v := range r.attrs {
		fmt.Fprintf(&b, " %s=%s", k, v.String())
	}
	return b.String()
}

// brokerEvents returns the captured "broker ..." records in order.
func brokerEvents(c *captureHandler) []captureRecord {
	var out []captureRecord
	for _, r := range c.snapshot() {
		if strings.HasPrefix(r.msg, "broker ") {
			out = append(out, r)
		}
	}
	return out
}

func eventNames(events []captureRecord) []string {
	names := make([]string, len(events))
	for i, e := range events {
		names[i] = e.msg
	}
	return names
}

func requireEvents(t *testing.T, c *captureHandler, want ...string) []captureRecord {
	t.Helper()
	events := brokerEvents(c)
	got := eventNames(events)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("broker events = %q\nwant          %q", got, want)
	}
	return events
}

func (r captureRecord) str(t *testing.T, key string) string {
	t.Helper()
	v, ok := r.attrs[key]
	if !ok {
		t.Fatalf("%q has no %q attribute: %v", r.msg, key, r.attrs)
	}
	return v.String()
}

func (r captureRecord) int(t *testing.T, key string) int64 {
	t.Helper()
	v, ok := r.attrs[key]
	if !ok {
		t.Fatalf("%q has no %q attribute: %v", r.msg, key, r.attrs)
	}
	if v.Kind() != slog.KindInt64 {
		t.Fatalf("%q attribute %q = %v, want an integer", r.msg, key, v)
	}
	return v.Int64()
}

func (r captureRecord) requireStr(t *testing.T, key, want string) {
	t.Helper()
	if got := r.str(t, key); got != want {
		t.Fatalf("%q %s = %q, want %q", r.msg, key, got, want)
	}
}

func (r captureRecord) requireInt(t *testing.T, key string, want int64) {
	t.Helper()
	if got := r.int(t, key); got != want {
		t.Fatalf("%q %s = %d, want %d", r.msg, key, got, want)
	}
}

// requireOnePublishID checks every event carries the same non-empty publish_id and returns it.
func requireOnePublishID(t *testing.T, events []captureRecord) string {
	t.Helper()
	id := events[0].str(t, "publish_id")
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("publish_id %q is not a random id: %v", id, err)
	}
	for _, e := range events {
		e.requireStr(t, "publish_id", id)
	}
	return id
}

// requireNoSecrets fails when any captured line (not only the broker events) carries the PAT or
// the text of the errors the stubs return.
func requireNoSecrets(t *testing.T, c *captureHandler, extra ...string) {
	t.Helper()
	banned := append([]string{tracePAT()}, extra...)
	for _, r := range c.snapshot() {
		line := traceLine(r)
		for _, b := range banned {
			if strings.Contains(line, b) {
				t.Fatalf("a log line carries %q: %s", b, line)
			}
		}
	}
}

type liveTraceFixture struct {
	svc    *Service
	fs     *fakeStore
	run    store.Run
	runID  uuid.UUID
	worker store.Worker
	pack   []byte
}

// newLiveTraceFixture is a live issue run the worker owns, whose publish is routed live with
// retention unwired. publish stubs the broker.
func newLiveTraceFixture(t *testing.T, publish func(context.Context, pushbroker.Options) (pushbroker.Result, error)) *liveTraceFixture {
	t.Helper()
	box := newBox(t)
	sealed, err := box.Seal([]byte(tracePAT()))
	if err != nil {
		t.Fatal(err)
	}
	run := store.Run{
		Kind: runkind.Issue, IssueIid: pgtype.Int8{Int64: 4910, Valid: true}, Status: "running",
		RepoID: pgconv.UUID(uuid.New()),
	}
	fs := &fakeStore{runOwned: run, claimCtx: store.GetRunClaimContextRow{
		RepoWebUrl: "https://gitlab.example.com/team/repo", BaseUrl: "https://gitlab.example.com",
		DefaultBranch: pgtype.Text{String: "main", Valid: true}, BotUsername: "uzi-bot", TokenCiphertext: sealed,
	}}
	svc := New(fs, box, testParams())
	svc.SetForgeBaseURLAllowed(func(string) bool { return true })
	svc.SetPublishFn(publish)
	return &liveTraceFixture{svc: svc, fs: fs, run: run, runID: uuid.New(), worker: worker(), pack: []byte("pack-bytes")}
}

func (f *liveTraceFixture) publish() (PublishResult, error) {
	return f.svc.Publish(context.Background(), f.worker, f.runID, traceTestTip, f.pack)
}

// requireLiveStart checks the start event carries the run's identity, the worker and the size.
func (f *liveTraceFixture) requireLiveStart(t *testing.T, e captureRecord) {
	t.Helper()
	if e.msg != "broker publish start" {
		t.Fatalf("first event = %q, want broker publish start", e.msg)
	}
	e.requireStr(t, "path", "live")
	e.requireStr(t, "run_id", f.runID.String())
	e.requireStr(t, "repo_id", uuid.UUID(f.run.RepoID.Bytes).String())
	e.requireStr(t, "worker_id", f.worker.ID.String())
	e.requireInt(t, "uploaded_bytes", int64(len(f.pack)))
}

func TestLivePublishLogsOneBrokerCall(t *testing.T) {
	logs := installCapture(t)
	f := newLiveTraceFixture(t, func(_ context.Context, o pushbroker.Options) (pushbroker.Result, error) {
		o.OnFetched(pushbroker.FetchReport{Duration: 7 * time.Millisecond})
		return pushbroker.Result{Disposition: pushbroker.PublishAdvanced}, nil
	})

	res, err := f.publish()
	if err != nil || !res.Published {
		t.Fatalf("publish = %+v, %v", res, err)
	}

	ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt fetched", "broker attempt end", "broker publish end")
	requireOnePublishID(t, ev)
	f.requireLiveStart(t, ev[0])
	ev[1].requireInt(t, "attempt", 1)
	ev[1].requireStr(t, "phase", "push")
	ev[2].requireInt(t, "attempt", 1)
	ev[2].requireInt(t, "fetch_ms", 7)
	ev[2].requireInt(t, "scratch_bytes", 0)
	ev[3].requireInt(t, "attempt", 1)
	ev[3].requireStr(t, "result", "ok")
	end := ev[4]
	end.requireStr(t, "outcome", "published")
	end.requireInt(t, "attempts", 1)
	end.requireStr(t, "path", "live")
	end.requireStr(t, "run_id", f.runID.String())
	end.requireInt(t, "uploaded_bytes", int64(len(f.pack)))
	for _, k := range []string{"duration_ms", "broker_ms", "retention_ms"} {
		if end.int(t, k) < 0 {
			t.Fatalf("%s = %d, want >= 0", k, end.int(t, k))
		}
	}
	requireNoSecrets(t, logs)
}

// A not_descendant refusal followed by a supersession that frees the branch slot makes a second
// push: two numbered attempts under one publish_id, each with its own fetch.
func TestLivePublishLogsTheRetryAsASecondBrokerCall(t *testing.T) {
	logs := installCapture(t)
	calls := 0
	f := newLiveTraceFixture(t, func(_ context.Context, o pushbroker.Options) (pushbroker.Result, error) {
		calls++
		o.OnFetched(pushbroker.FetchReport{Duration: time.Duration(calls) * time.Millisecond})
		if calls == 1 {
			return pushbroker.Result{}, pushbroker.ErrNotDescendant
		}
		return pushbroker.Result{Disposition: pushbroker.PublishAdvanced}, nil
	})
	f.svc.freeCheckpointSlotHook = func(context.Context, store.Run, string) bool { return true }

	res, err := f.publish()
	if err != nil || !res.Published || calls != 2 {
		t.Fatalf("publish = %+v, %v after %d broker calls", res, err, calls)
	}

	ev := requireEvents(t, logs, "broker publish start",
		"broker attempt start", "broker attempt fetched", "broker attempt end",
		"broker attempt start", "broker attempt fetched", "broker attempt end",
		"broker publish end")
	requireOnePublishID(t, ev)
	ev[1].requireInt(t, "attempt", 1)
	ev[2].requireInt(t, "fetch_ms", 1)
	ev[3].requireInt(t, "attempt", 1)
	ev[3].requireStr(t, "result", "not_descendant")
	ev[4].requireInt(t, "attempt", 2)
	ev[5].requireInt(t, "attempt", 2)
	ev[5].requireInt(t, "fetch_ms", 2)
	ev[6].requireInt(t, "attempt", 2)
	ev[6].requireStr(t, "result", "ok")
	ev[7].requireStr(t, "outcome", "published")
	ev[7].requireInt(t, "attempts", 2)
}

func TestLivePublishLogsAlreadyCurrent(t *testing.T) {
	logs := installCapture(t)
	f := newLiveTraceFixture(t, func(_ context.Context, o pushbroker.Options) (pushbroker.Result, error) {
		o.OnFetched(pushbroker.FetchReport{})
		return pushbroker.Result{AlreadyCurrent: true}, nil
	})

	if res, err := f.publish(); err != nil || !res.Published {
		t.Fatalf("publish = %+v, %v", res, err)
	}

	ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt fetched", "broker attempt end", "broker publish end")
	ev[3].requireStr(t, "result", "already_current")
	ev[4].requireStr(t, "outcome", "already_current")
	ev[4].requireInt(t, "attempts", 1)
}

// A transport failure whose text carries the credential URL ends as the fixed error outcome; no
// line carries the credential or any of the error's text.
func TestLivePublishLogsAnErrorWithoutItsText(t *testing.T) {
	logs := installCapture(t)
	leak := fmt.Sprintf("Post \"https://uzi-bot:%s@gitlab.example.com/team/repo.git/git-receive-pack\": connection reset", tracePAT())
	f := newLiveTraceFixture(t, func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
		return pushbroker.Result{}, errors.New(leak)
	})

	if _, err := f.publish(); err == nil {
		t.Fatal("publish returned no error for a transport failure")
	}

	ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
	ev[2].requireStr(t, "result", "error")
	ev[3].requireStr(t, "outcome", "error")
	ev[3].requireInt(t, "attempts", 1)
	requireNoSecrets(t, logs, "connection reset", "git-receive-pack", "gitlab.example.com/team")
}

func TestLivePublishLogsTheBrokersBenignSkips(t *testing.T) {
	for _, tc := range []struct {
		err        error
		wantResult string
		wantSkip   string
	}{
		{pushbroker.ErrWorkflowScopeRejected, "workflow_scope", "skipped:workflow_scope"},
		{pushbroker.ErrTipMissing, "tip_missing", "skipped:tip_missing"},
		{pushbroker.ErrNotDescendant, "not_descendant", "skipped:not_descendant"},
	} {
		t.Run(tc.wantResult, func(t *testing.T) {
			logs := installCapture(t)
			f := newLiveTraceFixture(t, func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
				return pushbroker.Result{}, fmt.Errorf("%w: detail that must not be logged", tc.err)
			})

			if res, err := f.publish(); err != nil || res.Published {
				t.Fatalf("publish = %+v, %v; want a benign skip", res, err)
			}

			ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
			ev[2].requireStr(t, "result", tc.wantResult)
			ev[3].requireStr(t, "outcome", tc.wantSkip)
			requireNoSecrets(t, logs, "detail that must not be logged")
		})
	}
}

// A publish that is answered before any broker call (here: the run has no repository connection)
// still logs its start and its end, with attempts=0 and no broker time.
func TestLivePublishLogsASkipBeforeAnyBrokerCall(t *testing.T) {
	logs := installCapture(t)
	calls := 0
	f := newLiveTraceFixture(t, func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
		calls++
		return pushbroker.Result{}, nil
	})
	f.fs.claimCtxErr = pgx.ErrNoRows

	res, err := f.publish()
	if err != nil || res.Skipped != "no_ref" || calls != 0 {
		t.Fatalf("publish = %+v, %v after %d broker calls; want the no_ref skip", res, err, calls)
	}

	ev := requireEvents(t, logs, "broker publish start", "broker publish end")
	requireOnePublishID(t, ev)
	ev[1].requireStr(t, "outcome", "skipped:no_ref")
	ev[1].requireInt(t, "attempts", 0)
	ev[1].requireInt(t, "broker_ms", 0)
}

// A request refused at admission never reaches the broker and logs nothing.
func TestLivePublishLogsNothingWhenAdmissionRefuses(t *testing.T) {
	logs := installCapture(t)
	f := newLiveTraceFixture(t, func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
		t.Fatal("the broker was called for a refused request")
		return pushbroker.Result{}, nil
	})
	f.fs.runOwnedErr = ErrRunNotOwned

	if _, err := f.publish(); !errors.Is(err, ErrRunNotOwned) {
		t.Fatalf("publish error = %v, want ErrRunNotOwned", err)
	}
	requireEvents(t, logs)
}

type traceSettleStore struct {
	*fakeStore
}

func (traceSettleStore) GetRunCheckpointTipForRetention(context.Context, uuid.UUID) (pgtype.Text, error) {
	return pgtype.Text{}, nil
}

func (traceSettleStore) GetCheckpointRetention(context.Context, uuid.UUID) (store.CheckpointRetention, error) {
	return store.CheckpointRetention{}, pgx.ErrNoRows
}

// No other run holds the branch slot.
func (traceSettleStore) ListActiveCheckpointRetentionsForBranch(context.Context, store.ListActiveCheckpointRetentionsForBranchParams) ([]store.CheckpointRetention, error) {
	return nil, nil
}

func (traceSettleStore) SetRunCheckpointTipIf(context.Context, store.SetRunCheckpointTipIfParams) (int64, error) {
	return 1, nil
}

// The record is tracked as settling, which owes the publish a settle.
func (traceSettleStore) TrackTerminalCheckpointPublish(context.Context, store.TrackTerminalCheckpointPublishParams) (string, error) {
	return retentionSettling, nil
}

type unavailableRetentionPool struct{}

func (unavailableRetentionPool) Acquire(context.Context) (*pgxpool.Conn, error) {
	return nil, errors.New("no database in this test")
}

// The settle a publish owes runs detached, after the publish returned. Its events carry the id of
// the publish that dispatched it, and only that.
func TestSettleEventsCarryTheDispatchingPublishID(t *testing.T) {
	logs := installCapture(t)
	f := newLiveTraceFixture(t, func(_ context.Context, o pushbroker.Options) (pushbroker.Result, error) {
		o.OnFetched(pushbroker.FetchReport{})
		return pushbroker.Result{Disposition: pushbroker.PublishAdvanced}, nil
	})
	f.svc.q = traceSettleStore{f.fs}
	f.svc.SetRetentionLockPool(unavailableRetentionPool{})
	f.svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error { return nil })
	var detached []func()
	f.svc.SetBackground(func(fn func()) { detached = append(detached, fn) })

	if res, err := f.publish(); err != nil || !res.Published {
		t.Fatalf("publish = %+v, %v", res, err)
	}
	if len(detached) != 1 {
		t.Fatalf("detached settles = %d, want 1", len(detached))
	}
	ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt fetched", "broker attempt end", "broker publish end")
	publishID := requireOnePublishID(t, ev)

	detached[0]()

	ev = requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt fetched", "broker attempt end", "broker publish end",
		"broker settle start", "broker settle end")
	settleStart, settleEnd := ev[5], ev[6]
	for _, e := range []captureRecord{settleStart, settleEnd} {
		e.requireStr(t, "publish_id", publishID)
		e.requireStr(t, "run_id", f.runID.String())
	}
	if settleEnd.int(t, "duration_ms") < 0 {
		t.Fatalf("settle duration_ms = %d", settleEnd.int(t, "duration_ms"))
	}
	requireNoSecrets(t, logs)
}

// A settle nobody dispatched from a publish (a sweep, a terminal transition) logs no publish id.
func TestSettleWithoutAPublishCarriesNoPublishID(t *testing.T) {
	logs := installCapture(t)
	f := newLiveTraceFixture(t, nil)
	f.svc.SetRetentionLockPool(unavailableRetentionPool{})
	f.svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error { return nil })
	f.svc.SetBackground(func(fn func()) { fn() })

	f.svc.SettleRetainedCheckpoint(f.runID)

	ev := requireEvents(t, logs, "broker settle start", "broker settle end")
	ev[0].requireStr(t, "publish_id", "")
	ev[1].requireStr(t, "publish_id", "")
}

// heldTraceFixture is a failed task run holding an open, guarded hold, so PublishHeld admits the
// request and reaches its broker preparation without a transaction.
func newHeldTraceFixture(t *testing.T, mismatch bool) (*Service, store.Worker, store.Run) {
	t.Helper()
	w := store.Worker{ID: uuid.New(), UserID: uuid.New(), ProtocolCapabilities: []string{capability.RecoveryHeldPublicationV1}}
	r := store.Run{ID: uuid.New(), UserID: w.UserID, RepoID: pgconv.UUID(uuid.New()),
		WorkerID: pgconv.UUID(w.ID), Kind: "task", Status: "failed", ClaimGeneration: 1, Branch: pgconv.Text("uzi/task/ancestor")}
	if mismatch {
		// An enrolled task whose branch no longer matches its descriptor: refused after admission.
		r.CheckpointCoordinates = heldTaskDescriptor(t, r)
		r.Branch = pgconv.Text("wrong/branch")
	}
	box := newBox(t)
	sealed, err := box.Seal([]byte(tracePAT()))
	if err != nil {
		t.Fatal(err)
	}
	q := &heldCoordinateStore{terminalHeldStore: terminalHeldStore{
		run: r, hold: store.RecoveryCustodyHold{ID: uuid.New(), RunID: r.ID, UserID: w.UserID,
			RepoID: r.RepoID, Generation: 1, OriginalWorkerID: w.ID,
			LiveWorkerID: pgconv.UUID(w.ID), LiveRunID: pgconv.UUID(r.ID), State: "open", InventoryGuarded: true},
	}, claim: store.GetRunClaimContextRow{RepoWebUrl: "https://forge.example/team/repo",
		BaseUrl: "https://forge.example", DefaultBranch: pgconv.Text("main"), TokenCiphertext: sealed}}
	p := testParams()
	p.HeldPublication = true
	svc := New(q, box, p)
	svc.SetForgeBaseURLAllowed(func(string) bool { return true })
	return svc, w, r
}

func TestHeldPublishLogsItsPrepareCall(t *testing.T) {
	logs := installCapture(t)
	svc, w, r := newHeldTraceFixture(t, false)
	svc.heldPrepareFn = func(_ context.Context, o pushbroker.HeldPackOptions) (*pushbroker.PreparedHeldPack, error) {
		o.OnFetched(pushbroker.FetchReport{Duration: 5 * time.Millisecond})
		return nil, fmt.Errorf("%w: https://uzi-bot:%s@forge.example/team/repo.git", pushbroker.ErrTipMissing, tracePAT())
	}
	pack := []byte("held-pack")

	_, err := svc.PublishHeld(context.Background(), w, r.ID, HeldPublishRequest{Generation: 1, Tip: heldTestTip, Coverage: heldTestCov}, pack)
	var refusal *HeldRefusal
	if !errors.As(err, &refusal) || refusal.Reason != HeldReasonTipMissing {
		t.Fatalf("PublishHeld error = %v, want the tip_missing refusal", err)
	}

	ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt fetched", "broker attempt end", "broker publish end")
	requireOnePublishID(t, ev)
	ev[0].requireStr(t, "path", "held")
	ev[0].requireStr(t, "run_id", r.ID.String())
	ev[0].requireStr(t, "repo_id", uuid.UUID(r.RepoID.Bytes).String())
	ev[0].requireStr(t, "worker_id", w.ID.String())
	ev[0].requireInt(t, "uploaded_bytes", int64(len(pack)))
	ev[1].requireInt(t, "attempt", 1)
	ev[1].requireStr(t, "phase", "prepare")
	ev[2].requireInt(t, "fetch_ms", 5)
	ev[2].requireInt(t, "scratch_bytes", 0)
	ev[3].requireStr(t, "result", "tip_missing")
	ev[4].requireStr(t, "outcome", "skipped:tip_missing")
	ev[4].requireInt(t, "attempts", 1)
	ev[4].requireInt(t, "retention_ms", 0)
	requireNoSecrets(t, logs, "forge.example/team")
}

// A refusal after admission but before any broker call is a start and an end with attempts=0.
func TestHeldPublishLogsARefusalBeforeTheBroker(t *testing.T) {
	logs := installCapture(t)
	svc, w, r := newHeldTraceFixture(t, true)
	svc.heldPrepareFn = func(context.Context, pushbroker.HeldPackOptions) (*pushbroker.PreparedHeldPack, error) {
		t.Fatal("the broker was called for a refused request")
		return nil, nil
	}

	_, err := svc.PublishHeld(context.Background(), w, r.ID, HeldPublishRequest{Generation: 1, Tip: heldTestTip, Coverage: heldTestCov}, []byte("held-pack"))
	var refusal *HeldRefusal
	if !errors.As(err, &refusal) || refusal.Reason != HeldReasonIdentityChanged {
		t.Fatalf("PublishHeld error = %v, want the identity_changed refusal", err)
	}

	ev := requireEvents(t, logs, "broker publish start", "broker publish end")
	requireOnePublishID(t, ev)
	ev[1].requireStr(t, "outcome", "skipped:identity_changed")
	ev[1].requireInt(t, "attempts", 0)
}

// A worker that never negotiated held publication is refused at admission: no start, no end.
func TestHeldPublishLogsNothingWhenAdmissionRefuses(t *testing.T) {
	logs := installCapture(t)
	svc, w, r := newHeldTraceFixture(t, false)
	w.ProtocolCapabilities = nil

	_, err := svc.PublishHeld(context.Background(), w, r.ID, HeldPublishRequest{Generation: 1, Tip: heldTestTip, Coverage: heldTestCov}, []byte("held-pack"))
	var refusal *HeldRefusal
	if !errors.As(err, &refusal) || refusal.Reason != HeldReasonUnsupported {
		t.Fatalf("PublishHeld error = %v, want the unsupported refusal", err)
	}
	requireEvents(t, logs)
}

type traceTerminalStore struct {
	Store
	run   store.Run
	claim store.GetRunClaimContextRow
}

func (s *traceTerminalStore) GetRunByIDForUser(context.Context, store.GetRunByIDForUserParams) (store.Run, error) {
	return s.run, nil
}

func (s *traceTerminalStore) GetRunClaimContext(context.Context, uuid.UUID) (store.GetRunClaimContextRow, error) {
	return s.claim, nil
}

func (s *traceTerminalStore) GetHeldPublicationHold(context.Context, store.GetHeldPublicationHoldParams) (store.RecoveryCustodyHold, error) {
	return store.RecoveryCustodyHold{}, pgx.ErrNoRows
}

func (s *traceTerminalStore) GetTerminalPreservationByRun(context.Context, uuid.UUID) (store.RunTerminalPreservation, error) {
	return store.RunTerminalPreservation{}, pgx.ErrNoRows
}

func (s *traceTerminalStore) GetTerminalContributionByRunGeneration(context.Context, store.GetTerminalContributionByRunGenerationParams) (store.RunTerminalContribution, error) {
	return store.RunTerminalContribution{}, pgx.ErrNoRows
}

func (s *traceTerminalStore) HasOpenGuardedHoldForWorker(context.Context, store.HasOpenGuardedHoldForWorkerParams) (bool, error) {
	return false, nil
}

type unavailableTx struct{}

func (unavailableTx) Begin(context.Context) (pgx.Tx, error) {
	return nil, errors.New("no database in this test")
}

func newTerminalTraceFixture(t *testing.T) (*Service, store.Worker, store.Run, TerminalPublishRequest) {
	t.Helper()
	w := store.Worker{ID: uuid.New(), UserID: uuid.New(), ProtocolCapabilities: []string{capability.RecoveryTerminalPreservationV1}}
	r := store.Run{ID: uuid.New(), UserID: w.UserID, RepoID: pgconv.UUID(uuid.New()), WorkerID: pgconv.UUID(w.ID),
		Kind: runkind.Issue, IssueIid: pgtype.Int8{Int64: 4910, Valid: true}, Status: "running", ClaimGeneration: 1}
	box := newBox(t)
	sealed, err := box.Seal([]byte(tracePAT()))
	if err != nil {
		t.Fatal(err)
	}
	q := &traceTerminalStore{run: r, claim: store.GetRunClaimContextRow{RepoWebUrl: "https://forge.example/team/repo",
		BaseUrl: "https://forge.example", DefaultBranch: pgconv.Text("main"), TokenCiphertext: sealed}}
	svc := New(q, box, testParams())
	svc.SetForgeBaseURLAllowed(func(string) bool { return true })
	svc.SetTxBeginner(unavailableTx{})
	req := TerminalPublishRequest{
		Generation: 1, Tip: traceTestTip, Pack: []byte("terminal-pack"),
		Manifest: apitypes.TerminalManifest{RunID: r.ID.String(), Generation: 1, WorkerID: w.ID.String()},
	}
	return svc, w, r, req
}

// The terminal route's prepare is a broker call with its own fetch; a failure after it (here the
// bind transaction, which this test cannot open) ends the publish as an error, with one attempt.
func TestTerminalPublishLogsItsPrepareCall(t *testing.T) {
	logs := installCapture(t)
	svc, w, r, req := newTerminalTraceFixture(t)
	svc.terminal.prepare = func(_ context.Context, o pushbroker.TerminalPackOptions) (*pushbroker.PreparedTerminalPack, error) {
		o.OnFetched(pushbroker.FetchReport{Duration: 9 * time.Millisecond})
		return nil, nil
	}

	if _, err := svc.PublishTerminal(context.Background(), w, r.ID, req); err == nil {
		t.Fatal("PublishTerminal succeeded without a database")
	}

	ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt fetched", "broker attempt end", "broker publish end")
	requireOnePublishID(t, ev)
	ev[0].requireStr(t, "path", "terminal")
	ev[0].requireStr(t, "run_id", r.ID.String())
	ev[0].requireStr(t, "repo_id", uuid.UUID(r.RepoID.Bytes).String())
	ev[0].requireStr(t, "worker_id", w.ID.String())
	ev[0].requireInt(t, "uploaded_bytes", int64(len(req.Pack)))
	ev[1].requireInt(t, "attempt", 1)
	ev[1].requireStr(t, "phase", "prepare")
	ev[2].requireInt(t, "fetch_ms", 9)
	ev[2].requireInt(t, "scratch_bytes", 0)
	ev[3].requireStr(t, "result", "ok")
	ev[4].requireStr(t, "outcome", "error")
	ev[4].requireInt(t, "attempts", 1)
	requireNoSecrets(t, logs, "no database in this test")
}

func TestTerminalPublishLogsAPrepareRefusal(t *testing.T) {
	logs := installCapture(t)
	svc, w, r, req := newTerminalTraceFixture(t)
	svc.terminal.prepare = func(context.Context, pushbroker.TerminalPackOptions) (*pushbroker.PreparedTerminalPack, error) {
		return nil, fmt.Errorf("%w: https://uzi-bot:%s@forge.example/team/repo.git", pushbroker.ErrPackInvalid, tracePAT())
	}

	_, err := svc.PublishTerminal(context.Background(), w, r.ID, req)
	var refusal *TerminalRefusal
	if !errors.As(err, &refusal) || refusal.Reason != apitypes.TerminalReasonPackInvalid {
		t.Fatalf("PublishTerminal error = %v, want the pack_invalid refusal", err)
	}

	ev := requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt end", "broker publish end")
	ev[2].requireStr(t, "result", "pack_invalid")
	ev[3].requireStr(t, "outcome", "skipped:"+apitypes.TerminalReasonPackInvalid)
	ev[3].requireInt(t, "attempts", 1)
	requireNoSecrets(t, logs, "forge.example/team")
}

// A worker without the capability is refused before the admission reads: nothing is logged.
func TestTerminalPublishLogsNothingWhenAdmissionRefuses(t *testing.T) {
	logs := installCapture(t)
	svc, w, r, req := newTerminalTraceFixture(t)
	w.ProtocolCapabilities = nil

	_, err := svc.PublishTerminal(context.Background(), w, r.ID, req)
	var refusal *TerminalRefusal
	if !errors.As(err, &refusal) || refusal.Reason != apitypes.TerminalReasonUnsupported {
		t.Fatalf("PublishTerminal error = %v, want the unsupported refusal", err)
	}
	requireEvents(t, logs)
}
