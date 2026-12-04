package apiclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHoldoutControllerClient(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	wantPlacement := HoldoutPlacement{
		AttemptID: id, OwnerID: id, EvalID: id, RepoID: id, RunID: id, WorkerID: id,
		Version: 2, ImageDigest: "sha256:" + strings.Repeat("a", 64),
		DeadlineAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Uzi-Holdout-Profile") != holdoutProfile ||
			r.Header.Get("Authorization") != "Bearer synthetic-controller-identity" {
			t.Error("missing holdout capability or authentication")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/controller/holdouts":
			_ = json.NewEncoder(w).Encode([]HoldoutWork{{AttemptID: id}})
		case "POST /api/controller/holdouts/" + id + "/reserve":
			_ = json.NewEncoder(w).Encode(wantPlacement)
		default:
			t.Error("unexpected path or method")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	c := New(server.URL, "synthetic-controller-identity", time.Second, nil, nil)
	work, err := c.HoldoutWork(t.Context(), "")
	if err != nil || len(work) != 1 || work[0] != (HoldoutWork{AttemptID: id}) {
		t.Fatalf("unexpected work %+v, err %v", work, err)
	}
	placed, err := c.ReserveHoldout(t.Context(), id)
	if err != nil || placed != wantPlacement {
		t.Fatalf("unexpected placement %+v, err %v", placed, err)
	}
}

func TestTrialHoldoutProfileFallsBackOnOlderDiscovery(t *testing.T) {
	profiles := make(chan string, 8)
	var upgraded atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		profile := r.Header.Get("X-Uzi-Holdout-Profile")
		profiles <- profile
		if profile == HoldoutTrialProfile && !upgraded.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(server.Close)

	c := New(server.URL, "synthetic-controller-identity", time.Second, nil, nil)
	c.EnableHoldoutTrials()
	if _, err := c.HoldoutWork(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HoldoutWork(t.Context(), "11111111-2222-3333-4444-555555555555"); err != nil {
		t.Fatal(err)
	}
	upgraded.Store(true)
	if _, err := c.HoldoutWork(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if len(profiles) != 4 {
		t.Fatalf("made %d requests, want V2, V1 fallback, V1 continuation and V2 after upgrade", len(profiles))
	}
	for _, want := range []string{HoldoutTrialProfile, holdoutProfile, holdoutProfile, HoldoutTrialProfile} {
		if got := <-profiles; got != want {
			t.Fatalf("profile %q, want %q", got, want)
		}
	}
}

func TestHoldoutControllerClientRefusesUnsupportedResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"legacy API", http.StatusNotFound, ""},
		{"redirect", http.StatusTemporaryRedirect, ""},
		{"oversized", http.StatusOK, strings.Repeat(" ", 16<<10) + "[]"},
		{"trailing JSON", http.StatusOK, "[]{}"},
		{"null", http.StatusOK, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/controller/holdouts" {
					t.Error("followed an unexpected redirect")
				}
				w.Header().Set("Location", "/unexpected")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			c := New(server.URL, "synthetic-controller-identity", time.Second, nil, nil)
			work, err := c.HoldoutWork(t.Context(), "")
			if work != nil || err == nil || (tc.status == http.StatusNotFound && !errors.Is(err, ErrHoldoutProtocolUnavailable)) {
				t.Fatalf("unexpected work %+v, err %v", work, err)
			}
		})
	}
}

func TestHoldoutWorkPagination(t *testing.T) {
	const after = "11111111-2222-3333-4444-555555555555"
	const next = "11111111-2222-3333-4444-555555555556"
	for _, tc := range []struct {
		name string
		ids  []string
		ok   bool
	}{
		{"next page", []string{next}, true},
		{"repeated cursor", []string{after}, false},
		{"unordered", []string{next, after}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := provisionClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/api/controller/holdouts?after="+after {
					t.Error("unexpected pagination request")
				}
				work := make([]HoldoutWork, 0, len(tc.ids))
				for _, id := range tc.ids {
					work = append(work, HoldoutWork{AttemptID: id, Stop: true})
				}
				_ = json.NewEncoder(w).Encode(work)
			})
			work, err := c.HoldoutWork(t.Context(), after)
			if tc.ok {
				if err != nil || len(work) != 1 || work[0] != (HoldoutWork{AttemptID: next, Stop: true}) {
					t.Fatalf("unexpected next page %v, err %v", work, err)
				}
			} else if err == nil || work != nil {
				t.Fatalf("accepted invalid page %v", work)
			}
		})
	}
}
