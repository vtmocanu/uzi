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
// they must not run in parallel. A held or terminal publish that reaches its send phase needs a
// live database, and nothing covers its events: the LiveDB suites do not read them, so the send
// attempt's events and the published outcome of those two paths are unasserted. The pure outcome
// mappers they end with are pinned by TestPublicationOutcomeMapping.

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

// traceSleep is how long the stubbed broker call and the stubbed slot freeing take in the timing
// assertions below. A sleep lasts at least that long, so each is a lower bound a measured field must
// reach; no upper bound is asserted on a clock a loaded machine can stretch.
const traceSleep = 30 * time.Millisecond

func TestLivePublishLogsOneBrokerCall(t *testing.T) {
	logs := installCapture(t)
	f := newLiveTraceFixture(t, func(_ context.Context, o pushbroker.Options) (pushbroker.Result, error) {
		o.OnFetched(pushbroker.FetchReport{Duration: 7 * time.Millisecond})
		time.Sleep(traceSleep)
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
	// The one stubbed call took traceSleep, and its attempt end event reports that same time.
	if got := ev[3].int(t, "duration_ms"); got < traceSleep.Milliseconds() {
		t.Fatalf("attempt duration_ms = %d, want at least the %v the broker call took", got, traceSleep)
	}
	requireTimingFields(t, end, traceSleep.Milliseconds(), 0)
	requireNoSecrets(t, logs)
}

// requireTimingFields checks a "broker publish end" event's three clocks: broker_ms reaches the
// least time the broker calls took, retention_ms the least the retention work took, and the two
// together never exceed the call's own duration_ms. The last one is what keeps broker time out of
// retention: a stretch counted in both would push their sum past the time that passed.
func requireTimingFields(t *testing.T, end captureRecord, minBrokerMS, minRetentionMS int64) {
	t.Helper()
	broker, retention, duration := end.int(t, "broker_ms"), end.int(t, "retention_ms"), end.int(t, "duration_ms")
	if broker < minBrokerMS {
		t.Fatalf("broker_ms = %d, want at least %d", broker, minBrokerMS)
	}
	if retention < minRetentionMS {
		t.Fatalf("retention_ms = %d, want at least %d", retention, minRetentionMS)
	}
	if broker+retention > duration {
		t.Fatalf("broker_ms %d + retention_ms %d = %d exceeds duration_ms %d: a stretch is counted twice",
			broker, retention, broker+retention, duration)
	}
}

// A not_descendant refusal followed by a supersession that frees the branch slot makes a second
// push: two numbered attempts under one publish_id, each with its own fetch.
func TestLivePublishLogsTheRetryAsASecondBrokerCall(t *testing.T) {
	logs := installCapture(t)
	calls := 0
	f := newLiveTraceFixture(t, func(_ context.Context, o pushbroker.Options) (pushbroker.Result, error) {
		calls++
		o.OnFetched(pushbroker.FetchReport{Duration: time.Duration(calls) * time.Millisecond})
		time.Sleep(traceSleep)
		if calls == 1 {
			return pushbroker.Result{}, pushbroker.ErrNotDescendant
		}
		return pushbroker.Result{Disposition: pushbroker.PublishAdvanced}, nil
	})
	// Freeing the branch slot is retention work and takes as long as a broker call: a broker time
	// counted as retention (or the reverse) shows in the clocks below.
	f.svc.freeCheckpointSlotHook = func(context.Context, store.Run, string) bool {
		time.Sleep(traceSleep)
		return true
	}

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
	// Two broker calls and one slot freeing, each at least traceSleep; the whole call at least the sum.
	for _, i := range []int{3, 6} {
		if got := ev[i].int(t, "duration_ms"); got < traceSleep.Milliseconds() {
			t.Fatalf("attempt %d duration_ms = %d, want at least %v", i/3, got, traceSleep)
		}
	}
	requireTimingFields(t, ev[7], 2*traceSleep.Milliseconds(), traceSleep.Milliseconds())
	if got := ev[7].int(t, "duration_ms"); got < 3*traceSleep.Milliseconds() {
		t.Fatalf("duration_ms = %d, want at least the 3 x %v the two calls and the slot freeing took", got, traceSleep)
	}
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

// sleepingRetentionPool is an unavailable pool whose Acquire takes delay first, so a settle that
// reaches the retention lock lasts at least that long.
type sleepingRetentionPool struct{ delay time.Duration }

func (p *sleepingRetentionPool) Acquire(context.Context) (*pgxpool.Conn, error) {
	time.Sleep(p.delay)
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
	pool := &sleepingRetentionPool{} // no delay until the publish is over: only the settle sleeps
	f.svc.SetRetentionLockPool(pool)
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

	pool.delay = traceSleep
	detached[0]()

	ev = requireEvents(t, logs, "broker publish start", "broker attempt start", "broker attempt fetched", "broker attempt end", "broker publish end",
		"broker settle start", "broker settle end")
	settleStart, settleEnd := ev[5], ev[6]
	for _, e := range []captureRecord{settleStart, settleEnd} {
		e.requireStr(t, "publish_id", publishID)
		e.requireStr(t, "run_id", f.runID.String())
	}
	// The settle reached the retention lock, which took traceSleep to answer.
	if got := settleEnd.int(t, "duration_ms"); got < traceSleep.Milliseconds() {
		t.Fatalf("settle duration_ms = %d, want at least the %v its lock acquire took", got, traceSleep)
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

func (s *traceTerminalStore) RunPlanProceeded(context.Context, uuid.UUID) (bool, error) {
	return false, nil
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

// A live publish of a run that is already terminal takes the retention-locked path. When it never
// gets the run's retention lock (both retention slots are taken, so the pool is not even asked, and
// either its retry budget is spent or its context is done while it waits), the publish is answered
// as the plain not_descendant skip with no broker call, and its end event names the real cause.
func TestLivePublishLogsAnUnobtainedRetentionLockAsSkippedBusy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget time.Duration
		ctx    func() context.Context
	}{
		{"retry budget spent", 0, context.Background},
		{"context done while waiting", time.Hour, func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := installCapture(t)
			f := newLiveTraceFixture(t, func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
				t.Fatal("the broker was called for a publish that never got the retention lock")
				return pushbroker.Result{}, nil
			})
			f.fs.runOwned.Status = "cancelled"
			f.svc.SetRetentionLockPool(unavailableRetentionPool{})
			f.svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error { return nil })
			for i := 0; i < cap(f.svc.retentionSem); i++ {
				f.svc.retentionSem <- struct{}{}
			}
			f.svc.terminalLockRetryBudget = tc.budget

			res, err := f.svc.Publish(tc.ctx(), f.worker, f.runID, traceTestTip, f.pack)
			if err != nil || res.Published || res.Skipped != "not_descendant" {
				t.Fatalf("publish = %+v, %v; want the benign not_descendant skip", res, err)
			}

			ev := requireEvents(t, logs, "broker publish start", "broker publish end")
			requireOnePublishID(t, ev)
			ev[1].requireStr(t, "outcome", "skipped:busy")
			ev[1].requireInt(t, "attempts", 0)
			ev[1].requireInt(t, "broker_ms", 0)
			requireNoSecrets(t, logs)
		})
	}
}

// The pure outcome mappers decide published against already_current and the skip and error tokens
// of the three publication paths. Each path has its own done state, so a held answer in the terminal
// path's done state (and the reverse) is not a success.
func TestPublicationOutcomeMapping(t *testing.T) {
	sent := &publishTrace{sent: true}
	unsent := &publishTrace{}

	t.Run("held", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			tr   *publishTrace
			res  HeldPublishResult
			err  error
			want string
		}{
			{"created after a send", sent, HeldPublishResult{State: "created"}, nil, "published"},
			{"created without a send", unsent, HeldPublishResult{State: "created"}, nil, "already_current"},
			{"created on a nil trace", nil, HeldPublishResult{State: "created"}, nil, "already_current"},
			{"the terminal done state is not a held success", sent, HeldPublishResult{State: "published"}, nil, "error"},
			{"refused without a reason", unsent, HeldPublishResult{State: "refused"}, nil, "skipped:refused"},
			{"qualified state", sent, HeldPublishResult{State: "unknown", Reason: HeldReasonForgeUnavailable}, nil, "skipped:forge_unavailable"},
			{"sent, outcome unknown", sent, HeldPublishResult{State: "unknown"}, nil, "error"},
			{"unsent, other state", unsent, HeldPublishResult{State: "pending"}, nil, "skipped:pending"},
			{"refusal", sent, HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonTipMissing}, "skipped:tip_missing"},
			{"wrapped refusal", sent, HeldPublishResult{}, fmt.Errorf("held: %w", &HeldRefusal{Reason: HeldReasonPackInvalid}), "skipped:pack_invalid"},
			{"other error", sent, HeldPublishResult{State: "created"}, errors.New("db down"), "error"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := tc.tr.heldOutcome(tc.res, tc.err); got != tc.want {
					t.Fatalf("heldOutcome(%+v, %v) = %q, want %q", tc.res, tc.err, got, tc.want)
				}
			})
		}
	})

	t.Run("terminal", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			tr   *publishTrace
			res  TerminalPublishResult
			err  error
			want string
		}{
			{"published after a send", sent, TerminalPublishResult{State: "published"}, nil, "published"},
			{"published without a send", unsent, TerminalPublishResult{State: "published"}, nil, "already_current"},
			{"published on a nil trace", nil, TerminalPublishResult{State: "published"}, nil, "already_current"},
			{"the held done state is not a terminal success", sent, TerminalPublishResult{State: "created"}, nil, "error"},
			{"refused without a reason", unsent, TerminalPublishResult{State: "refused"}, nil, "skipped:refused"},
			{"qualified state", sent, TerminalPublishResult{State: "unknown", Reason: apitypes.TerminalReasonForgeUnavailable}, nil, "skipped:forge_unavailable"},
			{"sent, outcome unknown", sent, TerminalPublishResult{State: "unknown"}, nil, "error"},
			{"refusal", unsent, TerminalPublishResult{}, &TerminalRefusal{Reason: apitypes.TerminalReasonPackInvalid}, "skipped:pack_invalid"},
			{"wrapped refusal", unsent, TerminalPublishResult{}, fmt.Errorf("terminal: %w", &TerminalRefusal{Reason: apitypes.TerminalReasonTipMissing}), "skipped:tip_missing"},
			{"other error", sent, TerminalPublishResult{State: "published"}, errors.New("db down"), "error"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := tc.tr.terminalOutcome(tc.res, tc.err); got != tc.want {
					t.Fatalf("terminalOutcome(%+v, %v) = %q, want %q", tc.res, tc.err, got, tc.want)
				}
			})
		}
	})

	t.Run("live", func(t *testing.T) {
		current := &publishTrace{alreadyCurrent: true}
		busy := &publishTrace{skipReason: busyReason}
		for _, tc := range []struct {
			name string
			tr   *publishTrace
			res  PublishResult
			err  error
			want string
		}{
			{"advanced", unsent, PublishResult{Published: true}, nil, "published"},
			{"already current", current, PublishResult{Published: true}, nil, "already_current"},
			{"skip", unsent, PublishResult{Skipped: "workflow_scope"}, nil, "skipped:workflow_scope"},
			{"busy replaces the skip", busy, PublishResult{Skipped: "not_descendant"}, nil, "skipped:busy"},
			{"error", unsent, PublishResult{Published: true}, errors.New("db down"), "error"},
			{"unspecified", unsent, PublishResult{}, nil, "skipped:unspecified"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := tc.tr.liveOutcome(tc.res, tc.err); got != tc.want {
					t.Fatalf("liveOutcome(%+v, %v) = %q, want %q", tc.res, tc.err, got, tc.want)
				}
			})
		}
	})
}
