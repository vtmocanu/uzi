package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

// The edit outcome classification (PRD #4846 m3): which UpdateBlocks failures prove Slack did not
// apply the edit (the root's record is untouched) and which leave it unknown (the root is tainted,
// its sync record forgotten).

func definiteEditErrors() map[string]error {
	errs := map[string]error{
		"budget denial":  fmt.Errorf("edit: %w", ErrSlackBudgetDenied),
		"not sent":       fmt.Errorf("%w: %w", ErrSlackNotSent, errors.New("vault locked")),
		"rate limited":   &slack.RateLimitedError{RetryAfter: 30 * time.Second},
		"wrapped limit":  fmt.Errorf("edit: %w", &slack.RateLimitedError{RetryAfter: 30 * time.Second}),
		"wrapped budget": fmt.Errorf("a: %w", fmt.Errorf("b: %w", ErrSlackBudgetDenied)),
	}
	for _, code := range []string{"invalid_blocks", "message_not_found", "channel_not_found", "cant_update_message", "edit_window_closed", "is_archived"} {
		errs["code "+code] = slack.SlackErrorResponse{Err: code}
		errs["wrapped code "+code] = fmt.Errorf("edit: %w", slack.SlackErrorResponse{Err: code})
	}
	return errs
}

func ambiguousEditErrors() map[string]error {
	return map[string]error{
		"429 without Retry-After":   slack.StatusCodeError{Code: 429, Status: "429 Too Many Requests"},
		"unparseable Retry-After":   &strconv.NumError{Func: "ParseInt", Num: "soon", Err: strconv.ErrSyntax},
		"500":                       slack.StatusCodeError{Code: 500, Status: "500 Internal Server Error"},
		"wrapped 500":               fmt.Errorf("edit: %w", slack.StatusCodeError{Code: 500}),
		"context deadline":          context.DeadlineExceeded,
		"context canceled":          context.Canceled,
		"client timeout":            timeoutErr(),
		"dial error":                &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
		"unknown code":              slack.SlackErrorResponse{Err: "internal_error"},
		"unknown wrapped code":      fmt.Errorf("edit: %w", slack.SlackErrorResponse{Err: "service_unavailable"}),
		"unclassified":              errors.New("boom"),
		"message mentions a code":   errors.New("message_not_found"), // text alone proves nothing
		"permanent code as pointer": &slack.SlackErrorResponse{Err: "message_not_found"},
	}
}

// W4: through the writer, a definite failure leaves the root's record as it was (the next forced
// pass still takes the shortcut) and every other failure taints it (the next forced pass edits).
func TestCardEditOutcomeW4ClassificationTable(t *testing.T) {
	run := func(t *testing.T, err error, wantTaint bool) {
		r := newRefreshEnv(t, "O")
		r.steady()
		r.setRender("B")
		r.n.markCard(r.id, PriorityStatus)
		r.serve(1) // B acknowledged: the root is synced on B and clean

		r.setRender("C")
		r.queue(stepRefused(err), stepRefused(err)) // a plan block refused is retried once
		r.n.markCard(r.id, PriorityStatus)
		r.serve(1)
		if r.edits() < 2 {
			t.Fatalf("setup: the edit must have been attempted: %d edits", r.edits())
		}
		r.clearScript()
		r.setRender("B") // the run is back on what the root is known to show
		r.clk.advance(10 * time.Minute)
		r.serve(1)

		base := r.counts()
		r.request()
		r.clk.advance(cardTelemetryFloor)
		r.serve(1)
		want := counts{renders: 1, reads: 1} // proven: no chat.update
		if wantTaint {
			want = counts{edits: 1, renders: 1, reads: 1}
		}
		r.wantSince(base, want)
	}
	for name, err := range definiteEditErrors() {
		t.Run("definite/"+name, func(t *testing.T) { run(t, err, false) })
	}
	for name, err := range ambiguousEditErrors() {
		t.Run("ambiguous/"+name, func(t *testing.T) { run(t, err, true) })
	}
}

// W4: the attempt Slack refused for its plan block is classified like any other (a definite
// failure), and the record holds the fingerprint of the replanned render that was acknowledged.
func TestCardEditOutcomeW4InvalidBlocksReplanSyncsTheReplannedRender(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.fp.updErr = func(_ int, _ string, blks []slack.Block) error {
		if hasPlanBlock(blks) {
			return slack.SlackErrorResponse{Err: "invalid_blocks"}
		}
		return nil
	}
	e.steady("running")
	if !hasPlanBlock(e.fp.posted[0]) {
		t.Fatal("setup: the card must carry a plan block")
	}
	e.bumpNote("one")
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != 2 || hasPlanBlock(e.fp.edited[1]) {
		t.Fatalf("setup: the refused edit must be replanned once: %d edits", e.edits())
	}

	edits, renders := e.edits(), len(e.cl.renders)
	e.n.RequestRefusalRefresh(e.id, e.rc().UserID)
	e.clk.advance(cardTelemetryFloor)
	if got := e.writer(); got != 1 {
		t.Fatalf("one forced pass, got %d", got)
	}
	if e.edits() != edits || len(e.cl.renders) != renders+1 {
		t.Fatalf("the refused attempt must not taint the root, and the replanned render is the synced one: %d edits, %d renders", e.edits()-edits, len(e.cl.renders)-renders)
	}
}

// W4: the plan block's refusal is only definite when it is a Slack error response with the listed
// code. An attempt whose error merely mentions invalid_blocks (a proxy's reply text, a 5xx wrapping
// it) is still replanned, because the writer's replan keys on the error text, but its outcome is
// unknown, so it is classified like every other attempt: it taints the root, the replanned edit that
// follows is acknowledged, and a later forced pass edits instead of taking the no-edit shortcut.
func TestCardEditOutcomeW4AnAmbiguousInvalidBlocksAttemptTaintsTheRootAfterTheReplan(t *testing.T) {
	for name, attemptErr := range map[string]error{
		"proxy text":           errors.New("invalid_blocks via an unexpected proxy reply"),
		"wrapped status error": fmt.Errorf("edit: %w: invalid_blocks", slack.StatusCodeError{Code: 502, Status: "502 Bad Gateway"}),
	} {
		t.Run(name, func(t *testing.T) {
			if !isInvalidBlocks(attemptErr) || classifyCardEdit(attemptErr) != fateUnknown {
				t.Fatalf("setup: %v must read as invalid_blocks to the replan and as unknown to the classifier", attemptErr)
			}
			e := newWriterCardEnv(t, "running")
			e.fp.updErr = func(_ int, _ string, blks []slack.Block) error {
				if hasPlanBlock(blks) {
					return attemptErr
				}
				return nil
			}
			e.steady("running")
			if !hasPlanBlock(e.fp.posted[0]) {
				t.Fatal("setup: the card must carry a plan block")
			}
			e.bumpNote("one")
			e.n.markCard(e.id, PriorityStatus)
			e.writer()
			if e.edits() != 2 || hasPlanBlock(e.fp.edited[1]) {
				t.Fatalf("setup: the attempt must be replanned once and the replanned edit acknowledged: %d edits", e.edits())
			}
			w := e.n.cards
			w.mu.Lock()
			rec, ok := w.roots[e.id]
			w.mu.Unlock()
			if !ok || !rec.ambiguous || rec.syncedFP == "" {
				t.Fatalf("the root record = %+v (present %v), want it tainted with the replanned render acknowledged", rec, ok)
			}

			// Every forced pass on this root edits: the taint is never cleared by a later success.
			for i := 1; i <= 2; i++ {
				edits, renders := e.edits(), len(e.cl.renders)
				e.n.RequestRefusalRefresh(e.id, e.rc().UserID)
				e.clk.advance(cardTelemetryFloor)
				if got := e.writer(); got != 1 {
					t.Fatalf("forced pass %d: one forced pass, got %d", i, got)
				}
				if e.edits() != edits+1 || len(e.cl.renders) != renders+1 {
					t.Fatalf("forced pass %d: the tainted root must be edited once and recorded once, got %d edits, %d renders",
						i, e.edits()-edits, len(e.cl.renders)-renders)
				}
			}
		})
	}
}

// W4b: the real poster's failures, against a stub Slack server: each is the error shape the
// classifier relies on, and each is classified as the writer needs.
func TestPosterUpdateBlocksOutcomeW4b(t *testing.T) {
	cause := errors.New("vault locked")
	slackJSON := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}
	}
	status := func(code int, retryAfter string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(code)
		}
	}
	// hang outlasts the client's 50 ms timeout and then lets the stub server shut down.
	hang := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
		}
	}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		setup   func(t *testing.T, p *slackPoster)
		check   func(t *testing.T, err error)
		fate    cardEditFate
		calls   int64
	}{
		{"applied", slackJSON(`{"ok":true,"channel":"C1","ts":"1.2"}`), nil, func(t *testing.T, err error) {
			if err != nil {
				t.Fatalf("err = %v", err)
			}
		}, fateApplied, 1},
		{"bot token unreadable", status(500, ""), func(_ *testing.T, p *slackPoster) {
			p.botToken = func(context.Context) (string, error) { return "", cause }
		}, func(t *testing.T, err error) {
			if !errors.Is(err, ErrSlackNotSent) || !errors.Is(err, cause) {
				t.Fatalf("want ErrSlackNotSent with its cause kept, got %v", err)
			}
		}, fateRefused, 0},
		{"bot token not configured", status(500, ""), func(_ *testing.T, p *slackPoster) {
			p.botToken = func(context.Context) (string, error) { return "", nil }
		}, func(t *testing.T, err error) {
			if !errors.Is(err, ErrSlackNotSent) {
				t.Fatalf("want ErrSlackNotSent, got %v", err)
			}
		}, fateRefused, 0},
		{"budget denied", status(500, ""), func(t *testing.T, p *slackPoster) {
			b, _ := newTestBudget()
			drainTo(t, b, 0)
			p.budget = b
		}, func(t *testing.T, err error) {
			if !errors.Is(err, ErrSlackBudgetDenied) {
				t.Fatalf("want the budget denial, got %v", err)
			}
		}, fateRefused, 0},
		{"message_not_found", slackJSON(`{"ok":false,"error":"message_not_found"}`), nil, func(t *testing.T, err error) {
			var se slack.SlackErrorResponse
			if !errors.As(err, &se) || se.Err != "message_not_found" {
				t.Fatalf("want a SlackErrorResponse value, got %T %v", err, err)
			}
		}, fateRefused, 1},
		{"unlisted code", slackJSON(`{"ok":false,"error":"internal_error"}`), nil, func(t *testing.T, err error) {
			var se slack.SlackErrorResponse
			if !errors.As(err, &se) || se.Err != "internal_error" {
				t.Fatalf("want a SlackErrorResponse value, got %T %v", err, err)
			}
		}, fateUnknown, 1},
		{"429 with Retry-After", status(http.StatusTooManyRequests, "20"), nil, func(t *testing.T, err error) {
			var rl *slack.RateLimitedError
			if !errors.As(err, &rl) || rl.RetryAfter != 20*time.Second {
				t.Fatalf("want a RateLimitedError, got %T %v", err, err)
			}
		}, fateRefused, 1},
		{"429 without Retry-After", status(http.StatusTooManyRequests, ""), nil, func(t *testing.T, err error) {
			var sc slack.StatusCodeError
			if !errors.As(err, &sc) || sc.Code != http.StatusTooManyRequests {
				t.Fatalf("want a StatusCodeError 429, got %T %v", err, err)
			}
		}, fateUnknown, 1},
		{"429 with an unparseable Retry-After", status(http.StatusTooManyRequests, "soon"), nil, func(t *testing.T, err error) {
			var ne *strconv.NumError
			if !errors.As(err, &ne) {
				t.Fatalf("want a strconv.NumError, got %T %v", err, err)
			}
		}, fateUnknown, 1},
		{"500", status(http.StatusInternalServerError, ""), nil, func(t *testing.T, err error) {
			var sc slack.StatusCodeError
			if !errors.As(err, &sc) || sc.Code != http.StatusInternalServerError {
				t.Fatalf("want a StatusCodeError 500, got %T %v", err, err)
			}
		}, fateUnknown, 1},
		{"client timeout", hang, func(_ *testing.T, p *slackPoster) {
			p.client = &http.Client{Timeout: 50 * time.Millisecond}
		}, func(t *testing.T, err error) {
			var ue *url.Error
			if !errors.As(err, &ue) || !ue.Timeout() {
				t.Fatalf("want a timed out url.Error, got %T %v", err, err)
			}
		}, fateUnknown, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, calls := posterAgainst(t, tc.handler, nil)
			if tc.setup != nil {
				tc.setup(t, p)
			}
			err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil)
			tc.check(t, err)
			if got := classifyCardEdit(err); got != tc.fate {
				t.Fatalf("classified as %d, want %d (err %v)", got, tc.fate, err)
			}
			if calls.Load() != tc.calls {
				t.Fatalf("the stub saw %d calls, want %d", calls.Load(), tc.calls)
			}
		})
	}
}
