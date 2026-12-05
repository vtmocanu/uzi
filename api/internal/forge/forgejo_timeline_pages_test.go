package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// forgejoFirstPageOnly serves body for page 1 of a hand-rolled timeline read and an
// empty array for every later page, which is what the real endpoint returns past
// its last page. ListIssueLabelEvents ends only on an empty page, so a mock that
// ignored `page` would be read until the page cap.
func forgejoFirstPageOnly(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") != "1" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		_, _ = w.Write(body)
	}
}

// clampedTimelineMock serves entries the way a Forgejo instance with a lowered
// MAX_RESPONSE_ITEMS does: at most clamp entries per page whatever `limit` asks
// for, an empty array past the end, and no Link header. It counts requests.
func clampedTimelineMock(t *testing.T, entries []map[string]any, clamp int, requests *atomic.Int64) *mockForgejo {
	t.Helper()
	return newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/issues/11/timeline": func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			page, err := strconv.Atoi(r.URL.Query().Get("page"))
			if err != nil || page < 1 {
				t.Errorf("timeline request without a positive page: %q", r.URL.RawQuery)
				http.Error(w, "bad page", http.StatusBadRequest)
				return
			}
			start := min((page-1)*clamp, len(entries))
			end := min(start+clamp, len(entries))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(entries[start:end])
		},
	})
}

func timelineLabelEntry(id int64, add bool, label, login string) map[string]any {
	body := ""
	if add {
		body = "1"
	}
	return map[string]any{
		"id": id, "type": "label", "body": body,
		"created_at": time.Unix(id, 0).UTC().Format(time.RFC3339),
		"user":       map[string]any{"login": login},
		"label":      map[string]any{"id": 9, "name": label},
	}
}

// TestForgejoListIssueLabelEventsFollowsClampedPages is the regression test for the
// short-page truncation: an instance whose MAX_RESPONSE_ITEMS (20 here) is below
// forgejoPerPage returns 20 entries per page, and the driver used to stop after the
// first page because 20 < 50, silently dropping every later label event. Here the
// autopilot label is removed on page 2 and re-added on page 3, so a truncated read
// would report the stale page-1 add as the label's current state.
func TestForgejoListIssueLabelEventsFollowsClampedPages(t *testing.T) {
	entries := make([]map[string]any, 0, 45)
	for i := int64(1); i <= 45; i++ {
		switch i {
		case 3:
			entries = append(entries, timelineLabelEntry(i, true, "autopilot", "early"))
		case 30:
			entries = append(entries, timelineLabelEntry(i, false, "autopilot", "early"))
		case 44:
			entries = append(entries, timelineLabelEntry(i, true, "autopilot", "owner"))
		default:
			entries = append(entries, map[string]any{
				"id": i, "type": "comment", "body": "note",
				"created_at": time.Unix(i, 0).UTC().Format(time.RFC3339),
				"user":       map[string]any{"login": "dave"},
			})
		}
	}
	var requests atomic.Int64
	m := clampedTimelineMock(t, entries, 20, &requests)
	d := newForgejoDriver(t, m, "forgejo-abcdefabcdef")

	events, err := d.ListIssueLabelEvents(context.Background(), 7, 11)
	if err != nil {
		t.Fatalf("ListIssueLabelEvents: %v", err)
	}
	// Pages of 20, 20 and 5 entries, then the empty page that ends the read.
	if got := requests.Load(); got != 4 {
		t.Fatalf("expected 4 timeline requests (3 data pages + 1 empty), got %d", got)
	}
	want := []struct {
		id     int64
		action string
		user   string
	}{{3, "add", "early"}, {30, "remove", "early"}, {44, "add", "owner"}}
	if len(events) != len(want) {
		t.Fatalf("expected %d label events across all pages, got %d: %+v", len(want), len(events), events)
	}
	for i, w := range want {
		e := events[i]
		if e.ID != w.id || e.Action != w.action || e.Username != w.user || e.LabelName != "autopilot" {
			t.Fatalf("event %d: got %+v, want id=%d action=%s user=%s (oldest-first)", i, e, w.id, w.action, w.user)
		}
	}
}

// TestForgejoListIssueLabelEventsPageCapCountsEmptyProbe pins the page-cap
// semantics of the empty-page loop: maxForgePages counts requests including the
// terminal empty probe, so a history that needs every allowed page fails closed with
// the page-cap error, and a server that never returns an empty page stops at the cap.
func TestForgejoListIssueLabelEventsPageCapCountsEmptyProbe(t *testing.T) {
	defer func(o int) { maxForgePages = o }(maxForgePages)
	maxForgePages = 2

	t.Run("one data page then empty succeeds", func(t *testing.T) {
		var requests atomic.Int64
		m := clampedTimelineMock(t, []map[string]any{
			timelineLabelEntry(1, true, "autopilot", "owner"),
		}, 20, &requests)
		events, err := newForgejoDriver(t, m, "forgejo-abcdefabcdef").ListIssueLabelEvents(context.Background(), 7, 11)
		if err != nil {
			t.Fatalf("ListIssueLabelEvents: %v", err)
		}
		if len(events) != 1 || requests.Load() != 2 {
			t.Fatalf("expected 1 event over 2 requests, got %d events over %d requests", len(events), requests.Load())
		}
	})

	t.Run("two non-empty pages hit the cap", func(t *testing.T) {
		var requests atomic.Int64
		m := clampedTimelineMock(t, []map[string]any{
			timelineLabelEntry(1, true, "autopilot", "owner"),
			timelineLabelEntry(2, false, "autopilot", "owner"),
		}, 1, &requests)
		events, err := newForgejoDriver(t, m, "forgejo-abcdefabcdef").ListIssueLabelEvents(context.Background(), 7, 11)
		if err == nil || !strings.Contains(err.Error(), "page backstop") {
			t.Fatalf("expected the page-cap error, got events=%+v err=%v", events, err)
		}
		if events != nil || requests.Load() != 2 {
			t.Fatalf("expected no events after exactly 2 requests, got %d events over %d requests", len(events), requests.Load())
		}
	})

	t.Run("a server that never ends stops at the cap", func(t *testing.T) {
		var requests atomic.Int64
		m := newMockForgejo(t, map[string]http.HandlerFunc{
			"/repos/acme/widgets/issues/11/timeline": func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_ = json.NewEncoder(w).Encode([]map[string]any{timelineLabelEntry(1, true, "autopilot", "owner")})
			},
		})
		events, err := newForgejoDriver(t, m, "forgejo-abcdefabcdef").ListIssueLabelEvents(context.Background(), 7, 11)
		if err == nil || !strings.Contains(err.Error(), "page backstop") {
			t.Fatalf("expected the page-cap error, got events=%+v err=%v", events, err)
		}
		if got := requests.Load(); got != 2 {
			t.Fatalf("expected exactly 2 requests before the cap, got %d", got)
		}
	})
}
