package forge

// The Forgejo review-pagination fake and the tests that fail on a driver which
// trusts the Link header: released Forgejo v16/v17 paginate pull reviews and set
// X-Total-Count but never send a Link header.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fjReview is one review row in the fake, in ascending id order.
type fjReview struct {
	ID       int64
	Reviewer string
	State    string // "COMMENT" or "PENDING"
	Body     string
	Comments []map[string]any
}

// fjReviewsFake emulates released Forgejo's pull-review surface for PR 13 of
// acme/widgets (project 7): an explicit page paginates by min(limit,
// max_response_items), ascending; X-Total-Count counts the unfiltered rows; there
// is never a Link header. It records requests in order and counts the body bytes
// it writes per request.
type fjReviewsFake struct {
	m *mockForgejo

	mu       sync.Mutex
	reviews  []fjReview
	log      []string
	reqBytes []int64

	// maxItems is the server's MAX_RESPONSE_ITEMS (also served by /settings/api).
	maxItems int
	// fixedSize, when > 0, makes the server ignore the requested limit.
	fixedSize int
	// v16Filter drops other users' PENDING reviews AFTER slicing a page, while
	// X-Total-Count still counts the unfiltered rows.
	v16Filter bool
	// noTotal removes X-Total-Count; totalFn replaces its values for a page.
	noTotal bool
	totalFn func(page, unfiltered int) []string
	// pageStatus forces an error status for a review-list page.
	pageStatus map[int]int
	// settingsStatus/settingsBody override /settings/api (empty body = default).
	settingsStatus int
	settingsBody   string
	// commentFn overrides a /reviews/{id}/comments response.
	commentFn func(id int64) (int, string)
}

type fjCountWriter struct {
	http.ResponseWriter
	n int64
}

func (w *fjCountWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.n += int64(n)
	return n, err
}

func fjTime(id int64) time.Time {
	return time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC).Add(time.Duration(id) * time.Second)
}

// fjInline builds one inline review comment as the Forgejo API returns it.
func fjInline(id int64, body string) map[string]any {
	return map[string]any{
		"id": id, "body": body, "path": "api/x.go", "position": 42, "commit_id": "fjhead",
		"created_at": fjTime(id + 100000).Format(time.RFC3339), "updated_at": fjTime(id + 100000).Format(time.RFC3339),
		"user": map[string]any{"id": 42, "login": "carol"},
	}
}

func newFJReviewsFake(t *testing.T) *fjReviewsFake {
	t.Helper()
	f := &fjReviewsFake{maxItems: 50}
	rec := func(key func(*http.Request) string, h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			cw := &fjCountWriter{ResponseWriter: w}
			h(cw, r)
			f.mu.Lock()
			f.log = append(f.log, key(r))
			f.reqBytes = append(f.reqBytes, cw.n)
			f.mu.Unlock()
		}
	}
	const base = "/repos/acme/widgets/pulls/13/reviews"
	f.m = newMockForgejo(t, map[string]http.HandlerFunc{
		"/repositories/7": rec(func(*http.Request) string { return "repo" }, func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 7, "name": "widgets", "full_name": "acme/widgets",
				"owner": map[string]any{"id": 1, "login": "acme"},
			})
		}),
		"/repos/acme/widgets/issues/13/comments": rec(func(*http.Request) string { return "issue-comments" }, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("[]"))
		}),
		base: rec(func(r *http.Request) string { return "reviews?page=" + r.URL.Query().Get("page") }, f.serveReviews),
		base + "/": rec(func(r *http.Request) string {
			return "comments/" + strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1"+base+"/"), "/")[0]
		}, f.serveComments),
		"/settings/api": rec(func(*http.Request) string { return "settings" }, f.serveSettings),
	})
	return f
}

func (f *fjReviewsFake) add(r fjReview) *fjReviewsFake {
	if r.ID == 0 {
		r.ID = int64(len(f.reviews) + 1)
	}
	if r.Reviewer == "" {
		r.Reviewer = "bot"
	}
	if r.State == "" {
		r.State = "COMMENT"
	}
	f.reviews = append(f.reviews, r)
	return f
}

// addBots appends n empty-body COMMENT reviews by "bot".
func (f *fjReviewsFake) addBots(n int) *fjReviewsFake {
	for i := 0; i < n; i++ {
		f.add(fjReview{})
	}
	return f
}

func (f *fjReviewsFake) serveReviews(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if status := f.pageStatus[page]; status != 0 {
		w.WriteHeader(status)
		return
	}
	size := limit
	if size <= 0 {
		size = 30
	}
	size = min(size, f.maxItems)
	if f.fixedSize > 0 {
		size = f.fixedSize
	}
	start := (max(page, 1) - 1) * size
	end := min(start+size, len(f.reviews))
	rows := []fjReview{}
	if start < end {
		rows = f.reviews[start:end]
	}
	out := make([]map[string]any, 0, len(rows))
	for _, rv := range rows {
		if f.v16Filter && rv.State == "PENDING" && rv.Reviewer != "uzi-bot" {
			continue
		}
		out = append(out, map[string]any{
			"id": rv.ID, "body": rv.Body, "state": rv.State, "commit_id": "fjhead",
			"submitted_at": fjTime(rv.ID).Format(time.RFC3339),
			"user":         map[string]any{"id": 43, "login": rv.Reviewer},
		})
	}
	if !f.noTotal {
		vals := []string{strconv.Itoa(len(f.reviews))}
		if f.totalFn != nil {
			vals = f.totalFn(page, len(f.reviews))
		}
		for _, v := range vals {
			w.Header().Add("X-Total-Count", v)
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fjReviewsFake) serveComments(w http.ResponseWriter, r *http.Request) {
	const base = "/api/v1/repos/acme/widgets/pulls/13/reviews/"
	id, _ := strconv.ParseInt(strings.Split(strings.TrimPrefix(r.URL.Path, base), "/")[0], 10, 64)
	if f.commentFn != nil {
		status, body := f.commentFn(id)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return
	}
	out := []map[string]any{}
	for _, rv := range f.reviews {
		if rv.ID == id && rv.Comments != nil {
			out = rv.Comments
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fjReviewsFake) serveSettings(w http.ResponseWriter, _ *http.Request) {
	if f.settingsStatus != 0 {
		w.WriteHeader(f.settingsStatus)
	}
	body := f.settingsBody
	if body == "" {
		body = fmt.Sprintf(`{"max_response_items":%d,"default_paging_num":30}`, f.maxItems)
	}
	_, _ = w.Write([]byte(body))
}

func (f *fjReviewsFake) list(t *testing.T) ([]MRComment, error) {
	t.Helper()
	return f.listCtx(t, context.Background())
}

func (f *fjReviewsFake) listCtx(t *testing.T, ctx context.Context) ([]MRComment, error) {
	t.Helper()
	d := newForgejoDriver(t, f.m, "forgejo-abcdefabcdef")
	return d.ListMergeRequestComments(ctx, 7, 13)
}

// requests returns a copy of the ordered request log.
func (f *fjReviewsFake) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

// count returns how many logged requests have the given key prefix.
func (f *fjReviewsFake) count(prefix string) int {
	n := 0
	for _, k := range f.requests() {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

func (f *fjReviewsFake) totalBytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, b := range f.reqBytes {
		n += b
	}
	return n
}

// A1: only the oldest page of reviews was ever read, because the SDK's NextPage
// comes only from a Link header Forgejo never sends.
func TestForgejoMRCommentsReadReviewsPastFirstPage(t *testing.T) {
	f := newFJReviewsFake(t).addBots(54)
	f.add(fjReview{Reviewer: "carol", Body: "please fix", Comments: []map[string]any{fjInline(9001, "guard nil here")}})
	comments, err := f.list(t)
	if err != nil {
		t.Fatalf("ListMergeRequestComments: %v", err)
	}
	var bodies []string
	for _, c := range comments {
		bodies = append(bodies, c.Body)
	}
	if len(comments) != 2 || !contains(bodies, "please fix") || !contains(bodies, "guard nil here") {
		t.Fatalf("want carol's summary and inline comment, got %q", bodies)
	}
	var lists []string
	lastList := -1
	firstComment := -1
	for i, k := range f.requests() {
		switch {
		case strings.HasPrefix(k, "reviews?") || k == "settings":
			lists = append(lists, k)
			lastList = i
		case strings.HasPrefix(k, "comments/") && firstComment < 0:
			firstComment = i
		}
	}
	if got, want := strings.Join(lists, ","), "reviews?page=1,settings,reviews?page=2"; got != want {
		t.Errorf("list requests = %s, want %s", got, want)
	}
	if firstComment < lastList {
		t.Errorf("a per-review comment fetch (request %d) happened before the last list page (request %d)", firstComment, lastList)
	}
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// A2: on v16 a page can be empty because the post-slice filter dropped every row
// while later pages still hold reviews; an empty page is not the end.
func TestForgejoMRCommentsPendingFilteredPageIsNotTheEnd(t *testing.T) {
	f := newFJReviewsFake(t)
	f.v16Filter = true
	f.addBots(50)
	for i := 0; i < 50; i++ {
		f.add(fjReview{Reviewer: "dave", State: "PENDING"})
	}
	f.add(fjReview{Reviewer: "carol", Comments: []map[string]any{fjInline(9002, "guard nil here")}})
	comments, err := f.list(t)
	if err != nil {
		t.Fatalf("ListMergeRequestComments: %v", err)
	}
	if len(comments) != 1 || comments[0].Body != "guard nil here" {
		t.Fatalf("want carol's inline comment, got %+v", comments)
	}
	if n := f.count("reviews?"); n != 3 {
		t.Errorf("list pages = %d, want exactly 3", n)
	}
}

// A3: completeness that cannot be shown is an error, never a partial list.
func TestForgejoMRCommentsUnknownCompletenessErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fjReviewsFake)
	}{
		{"no total count header", func(f *fjReviewsFake) { f.noTotal = true }},
		{"settings unavailable", func(f *fjReviewsFake) {
			f.settingsStatus = http.StatusNotFound
			f.settingsBody = `{"message":"not found"}`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFJReviewsFake(t)
			tc.setup(f)
			f.add(fjReview{Reviewer: "carol", Body: "please fix"})
			comments, err := f.list(t)
			if err == nil {
				t.Fatalf("want an error, got comments %+v", comments)
			}
			if comments != nil {
				t.Errorf("comments = %+v, want nil on error", comments)
			}
			if n := f.count("reviews?"); n != 20 {
				t.Errorf("list pages = %d, want 20", n)
			}
			if n := f.count("comments/"); n != 0 {
				t.Errorf("comment fetches = %d, want 0", n)
			}
		})
	}
}
