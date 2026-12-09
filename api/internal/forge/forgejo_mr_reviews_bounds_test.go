package forge

// Bounds of the Forgejo review read: the aggregate response budget, the item cap,
// the count/page-size termination rule and its failure modes. These tests lower
// package vars, so none of them is parallel.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	gitea "code.gitea.io/sdk/gitea"
)

// swapVar sets *p to v for the test and restores it on cleanup.
func swapVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func (f *fjReviewsFake) bytesCopy() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.reqBytes...)
}

// addBodied appends n reviews that each carry a summary body, so each one is one
// returned comment.
func (f *fjReviewsFake) addBodied(n int) *fjReviewsFake {
	for i := 1; i <= n; i++ {
		f.add(fjReview{Body: fmt.Sprintf("r%d", i)})
	}
	return f
}

func sum(xs []int64) int64 {
	var n int64
	for _, x := range xs {
		n += x
	}
	return n
}

// requireTooLarge asserts the overflow class. The driver's redactor returns the
// safe ResponseTooLargeError copy as the whole error, so there is no op prefix.
func requireTooLarge(t *testing.T, comments []MRComment, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("want a response-too-large error, got comments %+v", comments)
	}
	var large *ResponseTooLargeError
	if !errors.As(err, &large) {
		t.Fatalf("error %q is not a *ResponseTooLargeError", err)
	}
	if err.Error() != "forge response body exceeds size limit" {
		t.Errorf("error text = %q", err.Error())
	}
	if comments != nil {
		t.Errorf("comments = %+v, want nil on overflow", comments)
	}
}

// fiveInlineFake: five reviews, each with one ~1 KiB inline comment. The request
// order is repo, issue-comments, reviews page 1, settings, then comments/1..5.
func fiveInlineFake(t *testing.T) *fjReviewsFake {
	f := newFJReviewsFake(t)
	for i := 1; i <= 5; i++ {
		f.add(fjReview{Comments: []map[string]any{fjInline(int64(9000+i), strings.Repeat("x", 1000))}})
	}
	return f
}

func TestForgejoMRCommentsBudgetExhaustedMidFanOut(t *testing.T) {
	probe := fiveInlineFake(t)
	if _, err := probe.list(t); err != nil {
		t.Fatalf("probe: %v", err)
	}
	sizes := probe.bytesCopy()
	order := probe.requests()
	third := -1
	for i, k := range order {
		if k == "comments/3" {
			third = i
		}
	}
	if third < 0 {
		t.Fatalf("no comments/3 in %v", order)
	}
	// Remaining budget at the third comment fetch is one byte short of its body.
	swapVar(t, &forgejoMRCommentsBudgetBytes, sum(sizes[:third])+sizes[third]-1)

	f := fiveInlineFake(t)
	comments, err := f.list(t)
	requireTooLarge(t, comments, err)
	if f.count("comments/") != 3 {
		t.Errorf("comment fetches that reached the server = %d, want 3 (the 4th and 5th must not be sent): %v", f.count("comments/"), f.requests())
	}
}

func TestForgejoMRCommentsErrorStatusOverflow(t *testing.T) {
	f := fiveInlineFake(t)
	f.commentFn = func(id int64) (int, string) {
		if id == 3 {
			return http.StatusNotFound, strings.Repeat("e", 5000)
		}
		return http.StatusOK, "[]"
	}
	comments, err := f.list(t)
	requireTooLarge(t, comments, err)
}

func TestForgejoMRCommentsExactBudget(t *testing.T) {
	probe := fiveInlineFake(t)
	if _, err := probe.list(t); err != nil {
		t.Fatalf("probe: %v", err)
	}
	s := probe.totalBytes()

	swapVar(t, &forgejoMRCommentsBudgetBytes, s)
	comments, err := fiveInlineFake(t).list(t)
	if err != nil || len(comments) != 5 {
		t.Fatalf("budget == S(%d): err=%v comments=%d, want success with 5", s, err, len(comments))
	}

	forgejoMRCommentsBudgetBytes = s - 1
	comments, err = fiveInlineFake(t).list(t)
	requireTooLarge(t, comments, err)
}

func TestForgejoMRCommentsBudgetTooSmallForSettings(t *testing.T) {
	probe := fiveInlineFake(t)
	if _, err := probe.list(t); err != nil {
		t.Fatalf("probe: %v", err)
	}
	sizes := probe.bytesCopy()
	idx := -1
	for i, k := range probe.requests() {
		if k == "settings" {
			idx = i
		}
	}
	swapVar(t, &forgejoMRCommentsBudgetBytes, sum(sizes[:idx])+sizes[idx]-1)
	f := fiveInlineFake(t)
	comments, err := f.list(t)
	requireTooLarge(t, comments, err)
	if f.count("comments/") != 0 {
		t.Errorf("a comment fetch followed the settings overflow: %v", f.requests())
	}
}

func TestForgejoMRCommentsZeroTotalNeedsOnePageAndNoSettings(t *testing.T) {
	f := newFJReviewsFake(t)
	comments, err := f.list(t)
	if err != nil || len(comments) != 0 {
		t.Fatalf("err=%v comments=%+v, want none", err, comments)
	}
	if f.count("reviews?") != 1 || f.count("settings") != 0 {
		t.Errorf("requests = %v, want one page and no settings call", f.requests())
	}
}

func TestForgejoMRCommentsEffectivePageSize(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxItems     int
		fixedSize    int
		reviews      int
		wantPages    int
		wantComments int
	}{
		{"max_response_items 5, 51 reviews", 5, 0, 51, 11, 51},
		{"max_response_items 100 leaves eff at 50", 100, 0, 120, 3, 120},
		{"max_response_items 30, 31 reviews", 30, 0, 31, 2, 31},
		// OVERSTATED eff: settings say 50, the server serves 30 per page and ignores
		// limit. The read ends after page 2 (2*50 >= 100) with only 60 reviews
		// covered. This is the documented, undetectable residual of the trust model.
		{"overstated eff ends early (documented residual)", 50, 30, 100, 2, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFJReviewsFake(t)
			f.maxItems, f.fixedSize = tc.maxItems, tc.fixedSize
			f.addBodied(tc.reviews)
			comments, err := f.list(t)
			if err != nil {
				t.Fatalf("ListMergeRequestComments: %v", err)
			}
			if f.count("reviews?") != tc.wantPages || len(comments) != tc.wantComments {
				t.Errorf("pages=%d comments=%d, want pages=%d comments=%d", f.count("reviews?"), len(comments), tc.wantPages, tc.wantComments)
			}
			// Identity, not just length: exactly the review bodies r1..r<wantComments>,
			// each once (the overstated case keeps the first 60, the covered prefix).
			seen := make(map[string]int, len(comments))
			for _, c := range comments {
				seen[c.Body]++
			}
			for i := 1; i <= tc.wantComments; i++ {
				if b := fmt.Sprintf("r%d", i); seen[b] != 1 {
					t.Errorf("review body %q returned %d times, want once", b, seen[b])
				}
			}
			if len(seen) != tc.wantComments {
				t.Errorf("distinct bodies = %d, want %d: %v", len(seen), tc.wantComments, seen)
			}
		})
	}
}

func TestForgejoMRCommentsUnusableSettingsHitTheCap(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"404", http.StatusNotFound, `{"message":"nope"}`},
		{"500", http.StatusInternalServerError, `{"message":"boom"}`},
		{"malformed", 0, `{"max_response_items":`},
		{"null", 0, `null`},
		{"empty object", 0, `{}`},
		{"zero", 0, `{"max_response_items":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFJReviewsFake(t)
			f.settingsStatus, f.settingsBody = tc.status, tc.body
			f.add(fjReview{Body: "x"})
			comments, err := f.list(t)
			if err == nil || comments != nil {
				t.Fatalf("err=%v comments=%+v, want an error and no list", err, comments)
			}
			if f.count("reviews?") != 20 || f.count("settings") != 1 || f.count("comments/") != 0 {
				t.Errorf("pages=%d settings=%d comments=%d, want 20/1/0", f.count("reviews?"), f.count("settings"), f.count("comments/"))
			}
		})
	}
}

func TestForgejoMRCommentsPartiallyFilteredShortPageContinues(t *testing.T) {
	f := newFJReviewsFake(t)
	f.v16Filter = true
	for i := 0; i < 20; i++ {
		f.add(fjReview{Body: "a"})
	}
	for i := 0; i < 30; i++ {
		f.add(fjReview{Reviewer: "dave", State: "PENDING", Body: "hidden"})
	}
	for i := 0; i < 50; i++ {
		f.add(fjReview{Body: "b"})
	}
	comments, err := f.list(t)
	if err != nil || len(comments) != 70 {
		t.Fatalf("err=%v comments=%d, want 70", err, len(comments))
	}
	if f.count("reviews?") != 2 {
		t.Errorf("pages = %d, want 2 (page 1 is short after filtering)", f.count("reviews?"))
	}
}

// An understated X-Total-Count ends the scan early (accepted residual).
func TestForgejoMRCommentsLowTotalEndsEarly(t *testing.T) {
	f := newFJReviewsFake(t).addBodied(62)
	f.totalFn = func(int, int) []string { return []string{"50"} }
	comments, err := f.list(t)
	if err != nil || len(comments) != 50 || f.count("reviews?") != 1 {
		t.Fatalf("err=%v comments=%d pages=%d, want 50 comments after 1 page", err, len(comments), f.count("reviews?"))
	}
}

// An UNDERSTATED page size never ends the scan early.
func TestForgejoMRCommentsUnderstatedPageSize(t *testing.T) {
	t.Run("server serves more than settings say", func(t *testing.T) {
		f := newFJReviewsFake(t).addBodied(60)
		f.fixedSize = 50
		f.settingsBody = `{"max_response_items":30}`
		comments, err := f.list(t)
		if err == nil || comments != nil {
			t.Fatalf("err=%v comments=%d, want the len(page) > eff error", err, len(comments))
		}
		if f.count("reviews?") != 1 || f.count("comments/") != 0 {
			t.Errorf("requests = %v, want the error on page 1 with no comment fetch", f.requests())
		}
	})
	t.Run("server honours limit", func(t *testing.T) {
		f := newFJReviewsFake(t).addBodied(60)
		f.maxItems = 30
		comments, err := f.list(t)
		if err != nil || len(comments) != 60 {
			t.Fatalf("err=%v comments=%d, want all 60", err, len(comments))
		}
	})
}

func TestForgejoMRCommentsFailFastOnOversizedTotal(t *testing.T) {
	t.Run("1001 fails after one page", func(t *testing.T) {
		f := newFJReviewsFake(t).addBodied(1)
		f.totalFn = func(int, int) []string { return []string{"1001"} }
		comments, err := f.list(t)
		if err == nil || comments != nil {
			t.Fatalf("err=%v comments=%+v, want an error", err, comments)
		}
		if f.count("reviews?") != 1 || f.count("comments/") != 0 {
			t.Errorf("requests = %v, want 1 page and no comment fetch", f.requests())
		}
	})
	t.Run("1000 is within the cap", func(t *testing.T) {
		f := newFJReviewsFake(t).addBodied(1)
		f.totalFn = func(int, int) []string { return []string{"1000"} }
		comments, err := f.list(t)
		if err != nil || len(comments) != 1 {
			t.Fatalf("err=%v comments=%d, want success", err, len(comments))
		}
		if f.count("reviews?") != 20 {
			t.Errorf("pages = %d, want 20", f.count("reviews?"))
		}
	})
}

func TestForgejoMRCommentsMalformedTotalHitsTheCap(t *testing.T) {
	for _, tc := range []struct {
		name string
		vals []string
	}{
		{"negative", []string{"-5"}},
		{"plus", []string{"+5"}},
		{"two values", []string{"5", "5"}},
		// Not listed: a value with a leading space (net/http trims it on the wire, so
		// the driver would see a clean "5") and one carrying a control byte such as
		// "12" + ESC + "[2J" (net/http's client refuses the response as a malformed
		// MIME header before the driver sees it, so the driver's parser is never
		// reached; that error text comes from net/http, not from this driver).
		{"too many digits", []string{"1234567890123456789"}},
		{"not a number", []string{"abc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFJReviewsFake(t).addBodied(1)
			f.totalFn = func(int, int) []string { return tc.vals }
			comments, err := f.list(t)
			if err == nil || comments != nil {
				t.Fatalf("err=%v comments=%+v, want an error and no list", err, comments)
			}
			if !strings.Contains(err.Error(), "did not complete within 20 pages") {
				t.Errorf("error %q is not the page-cap error", err)
			}
			for _, v := range tc.vals {
				if strings.Contains(err.Error(), v) {
					t.Errorf("error %q carries the raw header value %q", err, v)
				}
			}
		})
	}
}

func TestForgejoMRCommentsTotalDecreasingErrors(t *testing.T) {
	f := newFJReviewsFake(t).addBodied(100)
	f.totalFn = func(page, _ int) []string {
		if page == 1 {
			return []string{"100"}
		}
		return []string{"50"}
	}
	comments, err := f.list(t)
	if err == nil || comments != nil {
		t.Fatalf("err=%v comments=%+v, want an error", err, comments)
	}
	if f.count("reviews?") != 2 || f.count("comments/") != 0 {
		t.Errorf("requests = %v, want the error on page 2 with no comment fetch", f.requests())
	}
}

func TestForgejoMRCommentsOversizedPageWithUnknownPageSize(t *testing.T) {
	f := newFJReviewsFake(t).addBodied(60)
	f.fixedSize = 60
	f.settingsStatus, f.settingsBody = http.StatusNotFound, `{"message":"nope"}`
	comments, err := f.list(t)
	if err == nil || comments != nil {
		t.Fatalf("err=%v comments=%+v, want an error", err, comments)
	}
	if f.count("reviews?") != 1 {
		t.Errorf("pages = %d, want the error on page 1", f.count("reviews?"))
	}
}

func TestForgejoMRCommentsLaterPageFailureReturnsNothing(t *testing.T) {
	f := newFJReviewsFake(t).addBodied(60)
	f.pageStatus = map[int]int{2: http.StatusServiceUnavailable}
	comments, err := f.list(t)
	if err == nil || comments != nil {
		t.Fatalf("err=%v comments=%+v, want an error and no partial list", err, comments)
	}
}

func TestForgejoMRCommentsItemCapAcrossPerReviewResponses(t *testing.T) {
	swapVar(t, &maxForgeItems, 3)
	f := newFJReviewsFake(t)
	for i := 0; i < 3; i++ {
		f.add(fjReview{Comments: []map[string]any{fjInline(int64(9100+i*2), ""), fjInline(int64(9101+i*2), "")}})
	}
	comments, err := f.list(t)
	if err == nil || comments != nil {
		t.Fatalf("err=%v comments=%+v, want the item-cap error", err, comments)
	}
	if !strings.Contains(err.Error(), "item backstop of 3") {
		t.Errorf("error %q is not the item-cap error", err)
	}
	// The second review's response crosses the cap; the third is never requested.
	if f.count("comments/2") != 1 || f.count("comments/3") != 0 {
		t.Errorf("requests = %v, want comments/2 fetched and comments/3 never requested", f.requests())
	}
}

// An earlier, larger page must be re-checked once the effective page size is
// learned from a later page.
func TestForgejoMRCommentsEarlierPageLargerThanLearnedPageSize(t *testing.T) {
	const base = "/repos/acme/widgets/pulls/13/reviews"
	review := func(id int) map[string]any {
		return map[string]any{
			"id": id, "body": fmt.Sprintf("r%d", id), "state": "COMMENT", "commit_id": "fjhead",
			"submitted_at": fjTime(int64(id)).Format(time.RFC3339),
			"user":         map[string]any{"id": 43, "login": "bot"},
		}
	}
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repositories/7": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 7, "name": "widgets", "full_name": "acme/widgets",
				"owner": map[string]any{"id": 1, "login": "acme"},
			})
		},
		"/repos/acme/widgets/issues/13/comments": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("[]"))
		},
		base: func(w http.ResponseWriter, r *http.Request) {
			lo, hi := 1, 50 // page 1: 50 reviews, no X-Total-Count
			if r.URL.Query().Get("page") == "2" {
				lo, hi = 31, 60
				w.Header().Set("X-Total-Count", "60")
			}
			out := []map[string]any{}
			for id := lo; id <= hi; id++ {
				out = append(out, review(id))
			}
			_ = json.NewEncoder(w).Encode(out)
		},
		// Per-review comments succeed, so only the page-size check can fail the read.
		base + "/": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) },
		"/settings/api": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"max_response_items":30,"default_paging_num":30}`))
		},
	})
	d := newForgejoDriver(t, m, "forgejo-abcdefabcdef")
	comments, err := d.ListMergeRequestComments(context.Background(), 7, 13)
	if err == nil || comments != nil {
		t.Fatalf("err=%v comments=%d, want an error and nil comments", err, len(comments))
	}
	if !strings.Contains(err.Error(), "larger than the effective page size") {
		t.Errorf("error %q is not the page-size error", err)
	}
}

func TestForgejoReviewTotalRejectsUnwireableValues(t *testing.T) {
	mk := func(vs ...string) *gitea.Response {
		return &gitea.Response{Response: &http.Response{Header: http.Header{"X-Total-Count": vs}}}
	}
	for _, v := range []string{" 5", "5 ", "12\x1b[2J", "-5", "+5", "", "1234567890123456789"} {
		if n, ok := forgejoReviewTotal(mk(v)); ok {
			t.Errorf("value %q accepted as %d", v, n)
		}
	}
	if n, ok := forgejoReviewTotal(mk("5", "6")); ok {
		t.Errorf("two values accepted as %d", n)
	}
	for _, v := range []string{"5", "0"} {
		if _, ok := forgejoReviewTotal(mk(v)); !ok {
			t.Errorf("value %q rejected", v)
		}
	}
	if _, ok := forgejoReviewTotal(nil); ok {
		t.Error("nil response accepted")
	}
	if _, ok := forgejoReviewTotal(&gitea.Response{}); ok {
		t.Error("empty response accepted")
	}
}

// cancelOnPageTwo cancels the caller's context from inside the page-2 request and
// records what that request's own context said at that moment.
type cancelOnPageTwo struct {
	base   http.RoundTripper
	cancel func()
	mu     sync.Mutex
	seen   error
	hit    bool
}

func (c *cancelOnPageTwo) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/pulls/13/reviews") && req.URL.Query().Get("page") == "2" {
		c.cancel()
		c.mu.Lock()
		c.seen, c.hit = req.Context().Err(), true
		c.mu.Unlock()
	}
	return c.base.RoundTrip(req)
}

func TestForgejoMRCommentsCancellationOnPageTwo(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &cancelOnPageTwo{base: http.DefaultTransport, cancel: cancel}
	// The override must be in place before the driver (and its client) is built.
	swapVar[http.RoundTripper](t, &forgeTransportOverride, rt)

	f := newFJReviewsFake(t).addBodied(60)
	comments, err := f.listCtx(t, ctx)
	if err == nil || comments != nil {
		t.Fatalf("err=%v comments=%+v, want an error and no list", err, comments)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if !rt.hit || !errors.Is(rt.seen, context.Canceled) {
		t.Errorf("page-2 request context error = %v (hit=%v), want context.Canceled", rt.seen, rt.hit)
	}
	if f.count("reviews?page=3") != 0 || f.count("comments/") != 0 {
		t.Errorf("requests after cancellation: %v", f.requests())
	}
}
