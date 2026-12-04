package handler

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // G505: SHA-1 is the git pack trailer format, not a security primitive.
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// Issue #4910 D3: the live checkpoint route admits one upload at a time per api process
// (workersvc.AcquireLivePublishSlot). A request that finds the slot taken drains its body and is
// answered as a benign 200 busy skip; the authority's own answers (404, 409 stale_claim, 500) are
// unchanged for a request that holds the slot. These run the real handler and a stubbed broker
// through a real http.Server over HTTP/1.1 and HTTP/2 (worker_publish_deadline_test.go), and over a
// recorder where the transport adds nothing. They scale the package's deadline vars, so they must
// not run in parallel.

const publishBusyBody = `{"published":false,"ref":"","skipped":"busy"}` + "\n"

// publishAnswer is one request's outcome as the client saw it.
type publishAnswer struct {
	code  int
	proto int
	body  string
	err   error
}

// answer posts body to path and reads the whole answer. It is safe to call from a goroutine.
func (pt *publishTransport) answer(t *testing.T, path string, body io.Reader) publishAnswer {
	t.Helper()
	resp, err := pt.post(t, path, body)
	if err != nil {
		return publishAnswer{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return publishAnswer{code: resp.StatusCode, proto: resp.ProtoMajor, body: string(b)}
}

// answerAsync is answer on its own goroutine.
func (pt *publishTransport) answerAsync(t *testing.T, path string, body io.Reader) <-chan publishAnswer {
	t.Helper()
	out := make(chan publishAnswer, 1)
	go func() { out <- pt.answer(t, path, body) }()
	return out
}

func (a publishAnswer) requireBusy(t *testing.T, pt *publishTransport) {
	t.Helper()
	if a.err != nil {
		t.Fatalf("no answer: %v", a.err)
	}
	if a.proto != pt.proto {
		t.Fatalf("protocol = HTTP/%d, want HTTP/%d", a.proto, pt.proto)
	}
	if a.code != http.StatusOK || a.body != publishBusyBody {
		t.Fatalf("answer = %d %q, want 200 %q", a.code, a.body, publishBusyBody)
	}
}

func (a publishAnswer) requirePublished(t *testing.T, pt *publishTransport) {
	t.Helper()
	if a.err != nil {
		t.Fatalf("no answer: %v", a.err)
	}
	var got map[string]any
	if a.code != http.StatusOK || json.Unmarshal([]byte(a.body), &got) != nil || got["published"] != true {
		t.Fatalf("answer = %d %q, want a 200 published", a.code, a.body)
	}
	if a.proto != pt.proto {
		t.Fatalf("protocol = HTTP/%d, want HTTP/%d", a.proto, pt.proto)
	}
}

func receiveAnswer(t *testing.T, ch <-chan publishAnswer, what string) publishAnswer {
	t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(15 * time.Second):
		t.Fatalf("%s: no answer within 15s", what)
		return publishAnswer{}
	}
}

// gatedPublish is a broker stub whose first call parks until unblock is closed, ignoring its
// context the way a forge call that is stuck in a network read does. entered receives once the
// first call is parked; cancelSeen receives the context's error if the context ends while it is.
type gatedPublish struct {
	*publishStub
	entered    chan struct{}
	cancelSeen chan error
	unblock    chan struct{}
	openOnce   sync.Once
}

func newGatedPublish() *gatedPublish {
	g := &gatedPublish{
		publishStub: &publishStub{},
		entered:     make(chan struct{}, 1),
		cancelSeen:  make(chan error, 1),
		unblock:     make(chan struct{}),
	}
	g.fn = func(ctx context.Context, _ pushbroker.Options) (pushbroker.Result, error) {
		if g.calls.Load() == 1 {
			g.entered <- struct{}{}
			select {
			case <-ctx.Done():
				g.cancelSeen <- ctx.Err()
				<-g.unblock
			case <-g.unblock:
			}
		}
		return pushbroker.Result{Ref: "refs/uzi-checkpoints/agent/issue-42"}, nil
	}
	return g
}

// open unparks the first call; it is safe to call twice. A test registers it as a cleanup after it
// built its server, so a test that fails with the call still parked releases it before the server's
// own cleanup waits for that request.
func (g *gatedPublish) open() { g.openOnce.Do(func() { close(g.unblock) }) }

func (g *gatedPublish) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(15 * time.Second):
		t.Fatal("the first publish never reached the broker")
	}
}

// slotTransport serves the route with the deadline budgets divided by div and the live slot's wait
// set to wait. It returns the base listener timeout the scaled budgets imply.
func slotTransport(t *testing.T, http2 bool, div time.Duration, stub *publishStub, wait time.Duration) (*publishTransport, time.Duration) {
	t.Helper()
	base := scalePublishBudgets(t, div)
	pt := publishTransportServer(t, http2, base, stub)
	pt.h.wsvc.SetLivePublishSlotWait(wait)
	return pt, base
}

// holdLiveSlot takes the live slot for the rest of the test, as an upload in flight would.
func holdLiveSlot(t *testing.T, h *Handler) {
	t.Helper()
	release, ok := h.wsvc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the live slot was not free at the start of the test")
	}
	t.Cleanup(release)
}

// requireSlotFree fails if the live slot cannot be taken, then gives it back.
func requireSlotFree(t *testing.T, h *Handler, after string) {
	t.Helper()
	release, ok := h.wsvc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatalf("the live slot was still held after %s", after)
	}
	release()
}

// 1: a second upload of 8 MiB while the slot is held is answered busy and never reaches the broker.
func TestWorkerRunPublishSecondUploadIsBusy(t *testing.T) {
	eachProto(t, func(t *testing.T, http2 bool) {
		gate := newGatedPublish()
		pt, _ := slotTransport(t, http2, 10, gate.publishStub, 50*time.Millisecond)
		t.Cleanup(gate.open)
		first := pt.answerAsync(t, "/publish", strings.NewReader("pack"))
		gate.waitEntered(t)

		got := pt.answer(t, "/publish", bytes.NewReader(make([]byte, 8<<20)))
		got.requireBusy(t, pt)
		if n := gate.calls.Load(); n != 1 {
			t.Fatalf("the broker was called %d times, want 1: the busy upload must not reach it", n)
		}

		// The slot's owner is unaffected and gets its own answer, and then the slot is free again.
		gate.open()
		receiveAnswer(t, first, "the slot owner").requirePublished(t, pt)
		next := pt.answer(t, "/publish", strings.NewReader("pack"))
		next.requirePublished(t, pt)
		if n := gate.calls.Load(); n != 2 {
			t.Fatalf("the broker was called %d times, want 2 (the owner and the admitted next upload)", n)
		}
	})
}

// 2: a busy upload that is read for longer than the base listener's write timeout still gets its
// answer, because the route's extended deadlines cover the drain.
func TestWorkerRunPublishBusyDrainOutlivesBaseTimeout(t *testing.T) {
	eachProto(t, func(t *testing.T, http2 bool) {
		gate := newGatedPublish()
		pt, base := slotTransport(t, http2, 25, gate.publishStub, 50*time.Millisecond)
		t.Cleanup(gate.open)
		upload := publishUploadBudget // captured now: the cleanup restores the var
		first := pt.answerAsync(t, "/publish", strings.NewReader("pack"))
		gate.waitEntered(t)

		// The body trickles for 1.5 x the base timeout: its EOF comes well past the base read and
		// write deadlines and well inside the upload budget.
		pr, pw := io.Pipe()
		const writes = 10
		drain := base + base/2
		if drain >= upload/2 {
			t.Fatalf("scaled drain %v leaves no headroom under the upload budget %v", drain, upload)
		}
		step := drain / (writes - 1)
		t0 := time.Now()
		go func() {
			defer func() { _ = pw.Close() }()
			for i := 0; i < writes; i++ {
				time.Sleep(time.Until(t0.Add(time.Duration(i) * step)))
				_, _ = pw.Write([]byte("x"))
			}
		}()
		got := pt.answer(t, "/publish", pr)
		got.requireBusy(t, pt)
		entered := time.Unix(0, pt.entered.Load())
		if drained := time.Since(entered); drained <= base {
			t.Fatalf("the busy request took %v from the router, not past the base timeout %v: the test proves nothing", drained, base)
		}
		if n := gate.calls.Load(); n != 1 {
			t.Fatalf("the broker was called %d times, want 1", n)
		}
		gate.open()
		receiveAnswer(t, first, "the slot owner").requirePublished(t, pt)
	})
}

// 3: the slot is released after a success and after a 500, so the next upload is admitted.
func TestWorkerRunPublishSlotReleasedAfterSuccessAnd500(t *testing.T) {
	eachProto(t, func(t *testing.T, http2 bool) {
		stub := &publishStub{}
		stub.fn = func(context.Context, pushbroker.Options) (pushbroker.Result, error) {
			if stub.calls.Load() == 2 {
				return pushbroker.Result{}, errors.New("forge unreachable")
			}
			return pushbroker.Result{Ref: "refs/uzi-checkpoints/agent/issue-42"}, nil
		}
		pt, _ := slotTransport(t, http2, 10, stub, 500*time.Millisecond)

		pt.answer(t, "/publish", strings.NewReader("pack")).requirePublished(t, pt)
		requireSlotFree(t, pt.h, "a successful publish")

		failed := pt.answer(t, "/publish", strings.NewReader("pack"))
		if failed.err != nil || failed.code != http.StatusInternalServerError {
			t.Fatalf("the failing publish = %d %q (%v), want 500", failed.code, failed.body, failed.err)
		}
		requireSlotFree(t, pt.h, "a publish that answered 500")

		pt.answer(t, "/publish", strings.NewReader("pack")).requirePublished(t, pt)
		if n := stub.calls.Load(); n != 3 {
			t.Fatalf("the broker was called %d times, want 3: every upload after a release must be admitted", n)
		}
	})
}

// 4: a client that goes away while the service call is blocked does not release the slot. A second
// upload during that time is busy; the next one after the blocked work returned is admitted.
func TestWorkerRunPublishCancelledClientKeepsSlot(t *testing.T) {
	eachProto(t, func(t *testing.T, http2 bool) {
		gate := newGatedPublish()
		pt, _ := slotTransport(t, http2, 10, gate.publishStub, 50*time.Millisecond)
		t.Cleanup(gate.open)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			pt.srv.URL+"/api/worker/runs/"+uuid.NewString()+"/publish", strings.NewReader("pack"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Uzi-Checkpoint-Tip", validTip)
		clientDone := make(chan error, 1)
		go func() {
			resp, err := pt.client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			clientDone <- err
		}()
		gate.waitEntered(t)

		cancel()
		if err := receiveErr(t, clientDone, "the cancelled client"); !errors.Is(err, context.Canceled) {
			t.Fatalf("the cancelled client's error = %v, want context.Canceled", err)
		}
		// The server saw the cancellation while its service call was still blocked.
		select {
		case err := <-gate.cancelSeen:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the service context ended with %v, want context.Canceled", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the server never saw the client's cancellation")
		}

		pt.answer(t, "/publish", bytes.NewReader(make([]byte, 1<<20))).requireBusy(t, pt)
		if n := gate.calls.Load(); n != 1 {
			t.Fatalf("the broker was called %d times, want 1: the cancelled call still owns the slot", n)
		}

		gate.open()
		// The blocked call returns, the handler unwinds and releases; the next upload is admitted.
		deadline := time.Now().Add(15 * time.Second)
		for {
			got := pt.answer(t, "/publish", strings.NewReader("pack"))
			if got.err == nil && got.body != publishBusyBody {
				got.requirePublished(t, pt)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the slot was not released after the blocked call returned (last answer %d %q, %v)", got.code, got.body, got.err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

// zeroObjectPack is a minimal valid pack: the header, no objects and the SHA-1 trailer. It passes the
// broker's pre-fetch budget scan, so a publish of it reaches the scratch and the fetch.
func zeroObjectPack() []byte {
	hdr := []byte{'P', 'A', 'C', 'K', 0, 0, 0, 2, 0, 0, 0, 0}
	sum := sha1.Sum(hdr) //nolint:gosec // G401: the pack trailer is SHA-1 by the git format, not a security primitive.
	return append(hdr, sum[:]...)
}

// 4, the scratch half (D3 Lifetime: "defer release() covers ... the scratch release inside
// Publish"): a client that goes away while the broker's scratch cleanup is blocked does not release
// the slot. The stub calls the REAL pushbroker.Publish on a scratch of the test's own, whose cleanup
// hook blocks the first request's release of its request directory; the fetch fails fast (the origin
// is a path that does not exist), so the blocked step is exactly the scratch release inside Publish.
// A second upload during that time is busy; the next one after the hook returned is admitted (and is
// answered by the real broker's fetch failure, a 500, which proves the broker ran for it).
func TestWorkerRunPublishCancelledClientKeepsSlotWhileScratchCleanupBlocks(t *testing.T) {
	eachProto(t, func(t *testing.T, http2 bool) {
		scratch, err := pushbroker.NewScratch(pushbroker.ScratchConfig{Dir: t.TempDir(), TotalBytes: 64 << 20, RequestBytes: 32 << 20})
		if err != nil {
			t.Fatalf("NewScratch: %v", err)
		}
		t.Cleanup(func() { _ = scratch.Close() })
		cleanupEntered := make(chan struct{}, 1)
		unblock := make(chan struct{})
		var unblockOnce sync.Once
		open := func() { unblockOnce.Do(func() { close(unblock) }) }
		var hookCalls atomic.Int64
		scratch.SetCleanupHook(func() {
			if hookCalls.Add(1) == 1 {
				cleanupEntered <- struct{}{}
				<-unblock
			}
		})
		origin := "file://" + filepath.Join(t.TempDir(), "missing.git")
		stub := &publishStub{}
		stub.fn = func(ctx context.Context, o pushbroker.Options) (pushbroker.Result, error) {
			o.Scratch, o.CloneURL = scratch, origin
			return pushbroker.Publish(ctx, o)
		}
		pt, _ := slotTransport(t, http2, 10, stub, 50*time.Millisecond)
		// Registered after the server, so it runs first: a test that fails with the hook still
		// blocked releases it before the server's own cleanup waits for that request.
		t.Cleanup(open)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			pt.srv.URL+"/api/worker/runs/"+uuid.NewString()+"/publish", bytes.NewReader(zeroObjectPack()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Uzi-Checkpoint-Tip", validTip)
		clientDone := make(chan error, 1)
		go func() {
			resp, err := pt.client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			clientDone <- err
		}()
		select {
		case <-cleanupEntered:
		case <-time.After(15 * time.Second):
			t.Fatal("the first publish never reached the scratch cleanup")
		}
		if scratch.Used() == 0 {
			t.Fatal("the scratch charges nothing while its cleanup is blocked: the request was not the one held in release")
		}

		cancel()
		if err := receiveErr(t, clientDone, "the cancelled client"); !errors.Is(err, context.Canceled) {
			t.Fatalf("the cancelled client's error = %v, want context.Canceled", err)
		}

		// The cancelled call still owns the slot: it is inside the scratch release, past every context.
		pt.answer(t, "/publish", bytes.NewReader(make([]byte, 1<<20))).requireBusy(t, pt)
		if n := stub.calls.Load(); n != 1 {
			t.Fatalf("the broker was called %d times, want 1: the cancelled call still owns the slot", n)
		}

		open()
		// The hook returns, Publish returns, the handler unwinds and releases; the next upload is admitted.
		deadline := time.Now().Add(15 * time.Second)
		for {
			got := pt.answer(t, "/publish", bytes.NewReader(zeroObjectPack()))
			if got.err == nil && got.body != publishBusyBody {
				if got.code != http.StatusInternalServerError {
					t.Fatalf("the admitted upload = %d %q, want the real broker's fetch failure (500)", got.code, got.body)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the slot was not released after the blocked cleanup returned (last answer %d %q, %v)", got.code, got.body, got.err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if n := stub.calls.Load(); n != 2 {
			t.Fatalf("the broker was called %d times, want 2 (the cancelled call and the admitted next upload)", n)
		}
		if used := scratch.Used(); used != 0 {
			t.Fatalf("the scratch still charges %d bytes after both publishes returned", used)
		}
	})
}

func receiveErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(15 * time.Second):
		t.Fatalf("%s: no result within 15s", what)
		return nil
	}
}

// 5a: a busy upload that is over the pack cap is a 413, never read to its end and never published.
func TestWorkerRunPublishBusyDrainOverCap413(t *testing.T) {
	eachProto(t, func(t *testing.T, http2 bool) {
		stub := &publishStub{}
		pt, _ := slotTransport(t, http2, 10, stub, 50*time.Millisecond)
		holdLiveSlot(t, pt.h)

		got := pt.answer(t, "/publish", io.LimitReader(infReader{}, maxPackBytes+1))
		if got.err != nil || got.code != http.StatusRequestEntityTooLarge {
			t.Fatalf("answer = %d %q (%v), want 413", got.code, got.body, got.err)
		}
		if n := stub.calls.Load(); n != 0 {
			t.Fatalf("the broker was called %d times for a busy upload", n)
		}
	})
}

// 5b: a busy upload that stalls past the upload budget is a 408 (a client that is gone sees none).
func TestWorkerRunPublishBusyDrainStalled408(t *testing.T) {
	eachProto(t, func(t *testing.T, http2 bool) {
		stub := &publishStub{}
		pt, _ := slotTransport(t, http2, 100, stub, 20*time.Millisecond)
		holdLiveSlot(t, pt.h)
		pr, pw := io.Pipe()
		stall := publishUploadBudget * 3 // captured before the goroutine: the cleanup restores the var
		t.Cleanup(func() { _ = pw.Close() })
		go func() {
			_, _ = pw.Write([]byte("x"))
			time.Sleep(stall)
			_ = pw.Close()
		}()
		start := time.Now()
		got := pt.answer(t, "/publish", pr)
		if got.err == nil {
			if got.code != http.StatusRequestTimeout {
				t.Fatalf("answer = %d %q, want 408", got.code, got.body)
			}
		} else if http2 {
			t.Fatalf("no 408 over HTTP/2: %v", got.err)
		}
		if elapsed := time.Since(start); elapsed > publishUploadBudget*2 {
			t.Fatalf("a stalled busy upload held the request open for %v (budget %v)", elapsed, publishUploadBudget)
		}
		if n := stub.calls.Load(); n != 0 {
			t.Fatalf("the broker was called %d times for a busy upload", n)
		}
	})
}

// The slot wait is spent inside the upload window, not added to it: the read deadline is set on
// entry, before the slot, so a request that waited for the slot has less of the window left for its
// body. Here the slot frees after half the window and the body ends at about 1.17 x the window from
// the request's start: inside a window that restarted at admission, past the one that did not.
func TestWorkerRunPublishSlotWaitCountsAgainstTheUploadWindow(t *testing.T) {
	eachProto(t, func(t *testing.T, http2 bool) {
		stub := &publishStub{}
		pt, _ := slotTransport(t, http2, 100, stub, 5*time.Second)
		upload := publishUploadBudget // captured now: the cleanup restores the var
		release, ok := pt.h.wsvc.AcquireLivePublishSlot(context.Background())
		if !ok {
			t.Fatal("the live slot was not free at the start of the test")
		}
		time.AfterFunc(upload/2, release)
		t.Cleanup(release)

		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close() })
		t0 := time.Now()
		go func() {
			_, _ = pw.Write([]byte("x"))
			time.Sleep(time.Until(t0.Add(upload + upload/6)))
			_ = pw.Close()
		}()
		got := pt.answer(t, "/publish", pr)
		if got.err == nil {
			if got.code != http.StatusRequestTimeout {
				t.Fatalf("answer = %d %q, want 408: the upload window must include the slot wait", got.code, got.body)
			}
		} else if http2 {
			t.Fatalf("no 408 over HTTP/2: %v", got.err)
		}
		if n := stub.calls.Load(); n != 0 {
			t.Fatalf("the broker was called %d times for an upload that ended past its window", n)
		}
	})
}

// 5c: the busy drain maps every body-read failure exactly as the admitted read does.
func TestWorkerRunPublishBusyDrainErrorMapping(t *testing.T) {
	cases := []struct {
		name string
		body io.Reader
		want int
	}{
		{"deadline", publishErrReader{os.ErrDeadlineExceeded}, http.StatusRequestTimeout},
		{"wrapped deadline", publishErrReader{errors.Join(errors.New("read"), os.ErrDeadlineExceeded)}, http.StatusRequestTimeout},
		{"net timeout", publishErrReader{publishTimeoutErr{}}, http.StatusRequestTimeout},
		{"other", publishErrReader{errors.New("connection reset")}, http.StatusBadRequest},
		{"too large", infReader{}, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &publishStub{}
			h := newPublishHandler(t, &publishStore{}, newBox(t), func(string) bool { return true }, stub.publish)
			h.wsvc.SetLivePublishSlotWait(0)
			holdLiveSlot(t, h)
			rec := httptest.NewRecorder()
			h.WorkerRunPublish(rec, publishReq(uuid.New(), validTip, tc.body))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d, body %q", rec.Code, tc.want, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "busy") {
				t.Fatalf("a failed drain answered busy: %q", rec.Body.String())
			}
			if n := stub.calls.Load(); n != 0 {
				t.Fatalf("the broker was called %d times after a failed drain", n)
			}
		})
	}
}

// The drain is never buffered: a busy upload far over what a buffer would be allowed to cost leaves
// the process's allocation total almost where it was.
func TestWorkerRunPublishBusyDrainDoesNotBuffer(t *testing.T) {
	stub := &publishStub{}
	h := newPublishHandler(t, &publishStore{}, newBox(t), func(string) bool { return true }, stub.publish)
	h.wsvc.SetLivePublishSlotWait(0)
	holdLiveSlot(t, h)
	const upload = 48 << 20
	rec := httptest.NewRecorder()
	req := publishReq(uuid.New(), validTip, io.LimitReader(infReader{}, upload))

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	h.WorkerRunPublish(rec, req)
	runtime.ReadMemStats(&after)

	if rec.Code != http.StatusOK || rec.Body.String() != publishBusyBody {
		t.Fatalf("answer = %d %q, want 200 %q", rec.Code, rec.Body.String(), publishBusyBody)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > upload/4 {
		t.Fatalf("draining a %d byte busy upload allocated %d bytes: the body was buffered", upload, allocated)
	}
}

// 6: the authority's answers for a request that holds the slot are the base's: 404 for a run the
// worker does not own, 409 stale_claim for a stale generation and 500 for a fault. Each releases the
// slot, and the next request is admitted to the authority again (not answered busy).
func TestWorkerRunPublishAuthorityAnswersReleaseTheSlot(t *testing.T) {
	cases := []struct {
		name       string
		store      func(t *testing.T) (*publishStore, func(string) bool)
		path       string
		want       int
		wantReason string
	}{
		{
			name: "foreign run 404",
			store: func(*testing.T) (*publishStore, func(string) bool) {
				return &publishStore{ownedErr: pgx.ErrNoRows}, func(string) bool { return true }
			},
			path: "/publish", want: http.StatusNotFound,
		},
		{
			name: "stale claim 409",
			store: func(t *testing.T) (*publishStore, func(string) bool) {
				sealed, err := newBox(t).Seal([]byte("pat"))
				if err != nil {
					t.Fatal(err)
				}
				st := &publishStore{ownedRun: issueRun(42), claim: issueClaimRow(sealed)}
				st.ownedRun.ClaimGeneration = 2
				return st, func(string) bool { return true }
			},
			path: "/publish?claim_generation=1", want: http.StatusConflict, wantReason: "stale_claim",
		},
		{
			name: "ssrf reject 500",
			store: func(t *testing.T) (*publishStore, func(string) bool) {
				sealed, err := newBox(t).Seal([]byte("pat"))
				if err != nil {
					t.Fatal(err)
				}
				return &publishStore{ownedRun: issueRun(42), claim: issueClaimRow(sealed)}, func(string) bool { return false }
			},
			path: "/publish", want: http.StatusInternalServerError,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eachProto(t, func(t *testing.T, http2 bool) {
				base := scalePublishBudgets(t, 10)
				st, allow := tc.store(t)
				stub := &publishStub{}
				// newBox is keyed with zeros, so the handler's box opens what the store's sealed.
				h := newPublishHandler(t, st, newBox(t), allow, stub.publish)
				h.wsvc.SetLivePublishSlotWait(500 * time.Millisecond)
				pt := publishTransportServerFor(t, http2, base, h, 0)

				for attempt := 1; attempt <= 2; attempt++ {
					got := pt.answer(t, tc.path, strings.NewReader("pack"))
					if got.err != nil || got.code != tc.want {
						t.Fatalf("attempt %d: answer = %d %q (%v), want %d", attempt, got.code, got.body, got.err, tc.want)
					}
					if tc.wantReason != "" {
						var body map[string]any
						if err := json.Unmarshal([]byte(got.body), &body); err != nil || body["reason"] != tc.wantReason {
							t.Fatalf("attempt %d: body %q, want reason %q", attempt, got.body, tc.wantReason)
						}
					}
					requireSlotFree(t, pt.h, tc.name)
				}
				if n := stub.calls.Load(); n != 0 {
					t.Fatalf("the broker was called %d times for an answer the authority refused", n)
				}
			})
		})
	}
}

// Validation precedes the slot (D3 order, step 1): with the slot taken, a request that fails header
// or query validation still gets its immediate 400, never a busy skip that would read as benign.
func TestWorkerRunPublishValidationPrecedesTheSlot(t *testing.T) {
	cases := []struct {
		name  string
		build func() *http.Request
	}{
		{"bad tip", func() *http.Request { return publishReq(uuid.New(), "nothex", strings.NewReader("pack")) }},
		{"bad attested source", func() *http.Request {
			req := publishReq(uuid.New(), validTip, strings.NewReader("pack"))
			req.Header["X-Uzi-Checkpoint-Attested-Source"] = []string{"nothex"}
			return req
		}},
		{"bad claim_generation", func() *http.Request {
			req := publishReq(uuid.New(), validTip, strings.NewReader("pack"))
			req.URL.RawQuery = "claim_generation=0"
			return req
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newPublishHandler(t, &publishStore{}, newBox(t), func(string) bool { return true }, nil)
			h.wsvc.SetLivePublishSlotWait(0)
			holdLiveSlot(t, h)
			rec := httptest.NewRecorder()
			h.WorkerRunPublish(rec, tc.build())
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("answer = %d %q, want 400: validation must precede the slot", rec.Code, rec.Body.String())
			}
		})
	}
}

// busy is only "no slot": a request for a run this worker does not own is answered busy, not 404,
// while the slot is taken, because the authority is never consulted.
func TestWorkerRunPublishBusyIsNotOwnershipGated(t *testing.T) {
	h := newPublishHandler(t, &publishStore{ownedErr: pgx.ErrNoRows}, newBox(t), func(string) bool { return true }, nil)
	h.wsvc.SetLivePublishSlotWait(0)
	holdLiveSlot(t, h)
	rec := httptest.NewRecorder()
	h.WorkerRunPublish(rec, publishReq(uuid.New(), validTip, strings.NewReader("pack")))
	if rec.Code != http.StatusOK || rec.Body.String() != publishBusyBody {
		t.Fatalf("answer = %d %q, want 200 %q", rec.Code, rec.Body.String(), publishBusyBody)
	}
}

// The busy answer is logged as the handler's own line, naming the run id from the URL as the
// requested (unverified) one, and never as the service's skip line.
func TestWorkerRunPublishBusyLogsItsOwnLine(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newPublishHandler(t, &publishStore{}, newBox(t), func(string) bool { return true }, nil)
	h.wsvc.SetLivePublishSlotWait(0)
	holdLiveSlot(t, h)
	runID := uuid.New()
	req := publishReq(runID, validTip, strings.NewReader("pack"))
	rec := httptest.NewRecorder()
	h.WorkerRunPublish(rec, req)
	if rec.Body.String() != publishBusyBody {
		t.Fatalf("answer = %d %q, want %q", rec.Code, rec.Body.String(), publishBusyBody)
	}

	var busy []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if msg, _ := rec["msg"].(string); strings.HasPrefix(msg, "worker run publish") {
			busy = append(busy, rec)
		}
	}
	if len(busy) != 1 || busy[0]["msg"] != "worker run publish busy" {
		t.Fatalf("worker run publish records = %v, want exactly one \"worker run publish busy\"", busy)
	}
	rec0 := busy[0]
	worker, ok := mw.WorkerFromContext(req.Context())
	if !ok {
		t.Fatal("the request carries no worker")
	}
	if rec0["requested_run_id"] != runID.String() || rec0["worker_id"] != worker.ID.String() {
		t.Fatalf("busy record = %v, want requested_run_id %s and worker_id %s", rec0, runID, worker.ID)
	}
	if _, verified := rec0["run_id"]; verified {
		t.Fatalf("busy record carries run_id, which is reserved for a verified run: %v", rec0)
	}
}

// A request waits for the slot up to its wait: one freed inside the window admits the request.
func TestWorkerRunPublishWaitsForTheSlot(t *testing.T) {
	box := newBox(t)
	sealed, err := box.Seal([]byte("pat"))
	if err != nil {
		t.Fatal(err)
	}
	stub := &publishStub{}
	h := newPublishHandler(t, &publishStore{ownedRun: issueRun(42), claim: issueClaimRow(sealed)}, box,
		func(string) bool { return true }, stub.publish)
	h.wsvc.SetLivePublishSlotWait(5 * time.Second)
	release, ok := h.wsvc.AcquireLivePublishSlot(context.Background())
	if !ok {
		t.Fatal("the live slot was not free")
	}
	var freed atomic.Int64
	go func() {
		time.Sleep(150 * time.Millisecond)
		freed.Store(time.Now().UnixNano())
		release()
	}()

	rec := httptest.NewRecorder()
	h.WorkerRunPublish(rec, publishReq(uuid.New(), validTip, strings.NewReader("pack")))
	returned := time.Now()
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "busy") || stub.calls.Load() != 1 {
		t.Fatalf("answer = %d %q after %d broker calls, want an admitted publish", rec.Code, rec.Body.String(), stub.calls.Load())
	}
	if f := freed.Load(); f == 0 || returned.UnixNano() < f {
		t.Fatalf("the request returned before the slot was freed (freed at %d)", f)
	}
}
