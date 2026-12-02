package pushbroker_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// Characterization of PrepareHeldPack on the production ci_fix "null coordinate" shape and of
// what it reports when its context ends while the HTTP exchange is in flight. It supports
// reading hosted logs in which every "held publication: pack pre-verify failed" line carries
// "context canceled" and none carries a deadline. It does not attribute any hosted attempt.
// The 60 s maxHeldPrepareDuration ceiling is deliberately not timed here.

// promptReturn bounds how long PrepareHeldPack may take to return after its context ends.
const promptReturn = 5 * time.Second

var wantLine = regexp.MustCompile(`want ([0-9a-f]{40})`)

// gatedHeldRemote is a smart-HTTP remote over the fixture's bare repo that records the
// git-upload-pack want lines and can block one stage until the request context ends.
type gatedHeldRemote struct {
	srv *httptest.Server

	// gate is "", "list" (first info/refs for git-upload-pack) or "post" (the upload-pack POST).
	gate    string
	entered chan struct{}
	// respond makes the gated handler RETURN once the request context ends instead of aborting,
	// so net/http may flush the empty 200 the pre-#4221 fixture produced into the client's
	// cancellation window. It reproduces the manufactured response #4223 is about.
	respond bool

	mu       sync.Mutex
	wants    []string
	infoReqs int
	once     sync.Once
}

// gitUploadPack serves one stateless smart-HTTP upload-pack exchange with the real git binary
// (git-http-backend is not installed everywhere), so the wire bytes are git's own.
func gitUploadPack(w http.ResponseWriter, req *http.Request, bare string, body []byte) {
	args := []string{"upload-pack", "--stateless-rpc"}
	if strings.HasSuffix(req.URL.Path, "/info/refs") {
		args = append(args, "--advertise-refs")
	}
	args = append(args, bare)
	cmd := exec.CommandContext(req.Context(), "git", args...) //nolint:gosec // G204: test helper invoking the real git against a test-owned temp repo path, not attacker input.
	cmd.Env = cleanGitEnv()
	cmd.Stdin = bytes.NewReader(body)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	if strings.HasSuffix(req.URL.Path, "/info/refs") {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = w.Write([]byte("001e# service=git-upload-pack\n0000"))
	} else {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	}
	_, _ = w.Write(out.Bytes())
}

func newGatedHeldRemote(t *testing.T, f *gitFixture, gate string, respond bool) *gatedHeldRemote {
	t.Helper()
	r := &gatedHeldRemote{gate: gate, entered: make(chan struct{}), respond: respond}
	release := make(chan struct{})
	// block parks the gated request until the client goes away. It must then ABORT, never
	// return: the server's request context ends only once the client has started closing the
	// connection, and crypto/tls sends close_notify before it closes the socket. A handler
	// that returned normally would let net/http flush an empty 200 into that window, and
	// net/http's client accepts a response that races its own cancellation, so go-git would
	// see "empty input" at list or an up-to-date fetch at post instead of the context cause
	// (#4181). ErrAbortHandler closes the connection without writing a response. The respond
	// mode deliberately keeps that empty 200, which PrepareHeldPack must still report as the
	// context cause because fetchWantedRefs prefers it once the context has ended (#4223).
	block := func(req *http.Request) {
		r.once.Do(func() { close(r.entered) })
		select {
		case <-req.Context().Done():
			if r.respond {
				return
			}
			panic(http.ErrAbortHandler)
		case <-release:
		}
	}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/info/refs"):
			r.mu.Lock()
			r.infoReqs++
			first := r.infoReqs == 1
			r.mu.Unlock()
			if r.gate == "list" && first && req.URL.Query().Get("service") == "git-upload-pack" {
				block(req)
				return
			}
			gitUploadPack(w, req, f.bare, nil)
		case strings.HasSuffix(req.URL.Path, "/git-upload-pack"):
			body, _ := io.ReadAll(req.Body)
			plain := body
			if req.Header.Get("Content-Encoding") == "gzip" {
				if zr, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
					plain, _ = io.ReadAll(zr)
				}
			}
			r.mu.Lock()
			for _, m := range wantLine.FindAllSubmatch(plain, -1) {
				r.wants = append(r.wants, string(m[1]))
			}
			r.mu.Unlock()
			if r.gate == "post" {
				block(req)
				return
			}
			gitUploadPack(w, req, f.bare, plain)
		default:
			http.NotFound(w, req)
		}
	}))
	// Cleanups run last-in-first-out: release any handler still parked before srv.Close waits.
	t.Cleanup(r.srv.Close)
	t.Cleanup(func() { close(release) })
	return r
}

func (r *gatedHeldRemote) cloneURL(f *gitFixture) string {
	return r.srv.URL + "/" + filepath.Base(f.bare)
}

func (r *gatedHeldRemote) wantedTips() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.wants...)
}

// heldCISetup builds origin with main, decoy agent/checkpoint refs at DIFFERENT commits, and a
// worker pack on top of main. It returns the HeldPackOptions in the production ci_fix shape:
// Branch, WorkBranch and CheckpointKey empty, only DefaultBranch set.
func heldCISetup(t *testing.T, f *gitFixture) (opts pushbroker.HeldPackOptions, mainTip string, decoys []string) {
	t.Helper()
	base := f.commit("a.txt", "base\n", "base")
	f.pushMain()
	f.git("checkout", "-q", "-b", "decoy")
	d1 := f.commit("d1.txt", "decoy one\n", "decoy heads")
	d2 := f.commit("d2.txt", "decoy two\n", "decoy checkpoint")
	f.git("push", "origin", d1+":refs/heads/agent/issue-4140")
	f.git("push", "origin", d2+":refs/uzi-checkpoints/agent/issue-4140")
	f.git("checkout", "-q", "main")
	tip := f.commit("b.txt", "one\n", "c1")
	return pushbroker.HeldPackOptions{
		Username: "uzi-bot", PAT: redirectTestPAT(), RunID: salvageRunID, Generation: 1,
		DefaultBranch: "main", Tip: tip, Pack: f.pack(tip, base),
	}, base, []string{d1, d2}
}

func TestPrepareHeldPackNullCoordinatesRequestsOnlyDefaultBranch(t *testing.T) {
	trustLoopbackTLS(t)
	f := newGitFixture(t)
	opts, mainTip, _ := heldCISetup(t, f)
	for _, ref := range []string{"refs/heads/agent/issue-4140", "refs/uzi-checkpoints/agent/issue-4140"} {
		if f.originRef(ref) == "" {
			t.Fatalf("decoy ref %s missing on origin", ref)
		}
	}
	remote := newGatedHeldRemote(t, f, "", false)
	opts.CloneURL = remote.cloneURL(f)

	p, err := pushbroker.PrepareHeldPack(context.Background(), opts)
	if err != nil {
		t.Fatalf("PrepareHeldPack: %v", err)
	}
	t.Cleanup(p.Close)
	wants := remote.wantedTips()
	if len(wants) != 1 || wants[0] != mainTip {
		t.Fatalf("upload-pack want lines = %v, want exactly the default branch tip %s", wants, mainTip)
	}
}

// causeKept reports whether the context cause is visible to errors.Is at a stage. It is now
// true at both stages. At the "list" stage (info/refs) go-git's transport error wraps the
// context error. At the "post" stage (the git-upload-pack POST inside fetch) go-git wraps the
// client error in a *plumbing.UnexpectedError with no Unwrap method, which hid the cause from
// errors.Is; since #4223 fetchWantedRefs returns the context error itself once the context has
// ended, so the cause is kept there too, and a manufactured empty response (the respond mode)
// can no longer surface as "empty input" or as an up-to-date fetch.
var causeKept = map[string]bool{"list": true, "post": true}

// assertCause checks the cause at a stage: through errors.Is where go-git keeps it, and by
// error text everywhere. The opposite cause must never appear.
func assertCause(t *testing.T, stage string, err error, want error, wantText string, other error, otherText string) {
	t.Helper()
	if causeKept[stage] {
		if !errors.Is(err, want) {
			t.Fatalf("errors.Is(err, %v) = false at stage %s; err = %v", want, stage, err)
		}
	} else if errors.Is(err, want) {
		t.Fatalf("errors.Is(err, %v) = true at stage %s: go-git now keeps the cause; update causeKept and the limitation note; err = %v", want, stage, err)
	}
	if errors.Is(err, other) || strings.Contains(err.Error(), otherText) {
		t.Fatalf("stage %s reported the wrong cause (%s): %v", stage, otherText, err)
	}
	if !strings.Contains(err.Error(), wantText) {
		t.Fatalf("stage %s error text lacks %q: %v", stage, wantText, err)
	}
}

// heldModes are the fixture's two answers to a request whose client has gone away: abort (no
// response, the deterministic #4181 fixture) and respond (an empty 200 that races the client's
// own cancellation, #4223).
var heldModes = []struct {
	name    string
	respond bool
}{{"abort", false}, {"respond", true}}

func TestPrepareHeldPackReportsContextCause(t *testing.T) {
	for _, mode := range heldModes {
		for _, stage := range []string{"list", "post"} {
			t.Run(mode.name+"/"+stage+"/parent cancelled", func(t *testing.T) {
				trustLoopbackTLS(t)
				f := newGitFixture(t)
				opts, _, _ := heldCISetup(t, f)
				remote := newGatedHeldRemote(t, f, stage, mode.respond)
				opts.CloneURL = remote.cloneURL(f)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				type result struct {
					err error
					at  time.Time
				}
				done := make(chan result, 1)
				go func() {
					p, err := pushbroker.PrepareHeldPack(ctx, opts)
					p.Close() // nil on the expected failure; closed anyway so a wrong success cannot leak
					done <- result{err, time.Now()}
				}()
				select {
				case <-remote.entered:
				case <-time.After(30 * time.Second):
					t.Fatal("handler gate never entered")
				}
				cancelledAt := time.Now()
				cancel()
				select {
				case res := <-done:
					elapsed := res.at.Sub(cancelledAt)
					t.Logf("stage=%s elapsed after cancel=%v err=%v", stage, elapsed, res.err)
					if res.err == nil {
						t.Fatal("PrepareHeldPack succeeded against a blocked remote")
					}
					if elapsed > promptReturn {
						t.Fatalf("returned %v after cancel, want < %v", elapsed, promptReturn)
					}
					assertCause(t, stage, res.err, context.Canceled, "context canceled", context.DeadlineExceeded, "deadline exceeded")
				case <-time.After(promptReturn + 10*time.Second):
					t.Fatal("PrepareHeldPack did not return after the parent context was cancelled")
				}
			})

			t.Run(mode.name+"/"+stage+"/parent deadline", func(t *testing.T) {
				trustLoopbackTLS(t)
				f := newGitFixture(t)
				opts, _, _ := heldCISetup(t, f)
				remote := newGatedHeldRemote(t, f, stage, mode.respond)
				opts.CloneURL = remote.cloneURL(f)

				// The parent deadline is armed only once the gate is entered, so the fixture's
				// setup time (TLS handshake, git subprocesses) can never use it up under load
				// (#4181). It is far below the 60 s internal ceiling, so it is the deadline that
				// fires.
				ctx := newGateDeadline()
				type result struct {
					err error
					at  time.Time
				}
				done := make(chan result, 1)
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					p, err := pushbroker.PrepareHeldPack(ctx, opts)
					p.Close() // nil on the expected failure; closed anyway so a wrong success cannot leak
					done <- result{err, time.Now()}
				}()
				// Registered after the remote's cleanups, so it runs first (LIFO): it stops the
				// timer, ends the context and waits for PrepareHeldPack while the server is up,
				// so nothing started here outlives the subtest.
				t.Cleanup(func() {
					ctx.stop()
					select {
					case <-finished:
					case <-time.After(promptReturn + 10*time.Second):
						t.Error("PrepareHeldPack goroutine still running at cleanup")
					}
				})
				select {
				case <-remote.entered:
				case <-time.After(30 * time.Second):
					t.Fatal("handler gate never entered")
				}
				firedAt := ctx.arm(50 * time.Millisecond)
				select {
				case res := <-done:
					elapsed := res.at.Sub(<-firedAt)
					t.Logf("stage=%s elapsed after deadline=%v err=%v", stage, elapsed, res.err)
					if res.err == nil {
						t.Fatal("PrepareHeldPack succeeded against a blocked remote")
					}
					if elapsed > promptReturn {
						t.Fatalf("returned %v after the deadline, want < %v", elapsed, promptReturn)
					}
					assertCause(t, stage, res.err, context.DeadlineExceeded, "context deadline exceeded", context.Canceled, "context canceled")
				case <-time.After(promptReturn + 10*time.Second):
					t.Fatal("PrepareHeldPack did not return after the parent deadline")
				}
			})
		}
	}
}

// gateDeadline is a parent context whose deadline is armed by the test once the handler gate
// is entered. Once it fires, Err (and so context.Cause of every context derived from it, since
// Value returns nil) is context.DeadlineExceeded, so PrepareHeldPack observes what an expired
// parent deadline gives it after the gate. It is not a stdlib timer context: Deadline reports
// none, so PrepareHeldPack's derived context keeps its own 60 s ceiling as its Deadline, and the
// expiry reaches derived contexts through the context package's goroutine propagation.
type gateDeadline struct {
	done  chan struct{}
	fired chan time.Time
	once  sync.Once

	mu    sync.Mutex
	err   error
	timer *time.Timer
}

func newGateDeadline() *gateDeadline {
	return &gateDeadline{done: make(chan struct{}), fired: make(chan time.Time, 1)}
}

// fire ends the context once: Err is set before Done closes, as the Context contract requires.
func (c *gateDeadline) fire() {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = context.DeadlineExceeded
		c.mu.Unlock()
		c.fired <- time.Now()
		close(c.done)
	})
}

// arm starts the deadline d from now and returns a channel that yields the fire time.
func (c *gateDeadline) arm(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timer = time.AfterFunc(d, c.fire)
	return c.fired
}

// stop stops a pending timer and ends the context, so nothing waits on it after the subtest.
func (c *gateDeadline) stop() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
	}
	c.mu.Unlock()
	c.fire()
}

func (c *gateDeadline) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *gateDeadline) Done() <-chan struct{} { return c.done }

func (c *gateDeadline) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *gateDeadline) Value(any) any { return nil }
