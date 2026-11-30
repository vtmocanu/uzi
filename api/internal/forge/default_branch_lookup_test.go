package forge

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLookupDefaultBranchHeadBySlug(t *testing.T) {
	for _, driver := range []struct {
		kind                   Type
		api, branchName, field string
	}{
		{TypeGitHub, "/api/v3", "release%2Fmain", "sha"},
		{TypeForgejo, "/api/v1", "release/main", "id"},
	} {
		t.Run(string(driver.kind), func(t *testing.T) {
			numeric := driver.api + "/repositories/7"
			slug := driver.api + "/repos/acme/widgets"
			branch := slug + "/branches/" + driver.branchName
			validRepo := `{"id":7,"owner":{"login":"acme"},"name":"widgets","default_branch":"release/main"}`
			validBranch := fmt.Sprintf(`{"name":"release/main","commit":{"%s":%q}}`, driver.field, ancHead)
			for _, tc := range []struct {
				name        string
				failAt      int
				status      int
				body        string
				wantMissing bool
			}{
				{name: "verified", failAt: -1},
				{name: "wrong numeric ID", failAt: 0, status: 200, body: strings.Replace(validRepo, "7", "8", 1)},
				{name: "numeric redirect", failAt: 0, status: 301, body: validRepo},
				{name: "missing default", failAt: 0, status: 200, body: strings.Replace(validRepo, "release/main", "", 1)},
				{name: "stale slug reassigned", failAt: 1, status: 200, body: `{"id":8}`},
				{name: "slug redirect", failAt: 1, status: 302, body: `{"id":7}`},
				{name: "oversized identity", failAt: 1, status: 200, body: `{"id":7}` + strings.Repeat(" ", ancestryBodyLimit)},
				{name: "missing branch", failAt: 2, status: 404, wantMissing: true},
				{name: "branch redirect", failAt: 2, status: 301, body: validBranch},
				{name: "reassigned during branch read", failAt: 3, status: 200, body: `{"id":8}`},
				{name: "slug disappeared during branch read", failAt: 3, status: 404},
			} {
				t.Run(tc.name, func(t *testing.T) {
					paths := []string{numeric, slug, branch, slug}
					bodies := []string{validRepo, `{"id":7}`, validBranch, `{"id":7}`}
					if tc.failAt >= 0 {
						paths = paths[:tc.failAt+1]
					}
					rec := &pathRecorder{}
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						rec.add(r)
						i := len(rec.list()) - 1
						if i >= len(paths) || r.URL.EscapedPath() != paths[i] {
							t.Errorf("unexpected request to %q", r.URL.EscapedPath())
							http.NotFound(w, r)
							return
						}
						if i == tc.failAt {
							w.Header().Set("Location", "/redirect-target")
							w.WriteHeader(tc.status)
							_, _ = fmt.Fprint(w, tc.body)
							return
						}
						_, _ = fmt.Fprint(w, bodies[i])
					}))
					t.Cleanup(server.Close)
					client, err := New(driver.kind, server.URL, ancPAT, 2*time.Second)
					if err != nil {
						t.Fatal(err)
					}
					got, err := client.(DefaultBranchLookup).LookupDefaultBranchHead(t.Context(), 7)
					assertNoPAT(t, err)
					if tc.failAt < 0 {
						if err != nil || got != ancHead {
							t.Fatalf("head = %q, %v, want %q", got, err, ancHead)
						}
					} else if err == nil || got != "" || errors.Is(err, ErrRefNotFound) != tc.wantMissing {
						t.Fatalf("head = %q, %v, want failure (ref missing=%t)", got, err, tc.wantMissing)
					}
					if got := rec.list(); !slices.Equal(got, paths) {
						t.Fatalf("requests = %v, want %v", got, paths)
					}
				})
			}
		})
	}
}

func TestLookupDefaultBranchHeadGitLab(t *testing.T) {
	const project = "/api/v4/projects/7"
	const branch = project + "/repository/branches/release%2Fmain"
	rec := &pathRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.EscapedPath() {
		case project:
			_, _ = fmt.Fprint(w, `{"id":7,"default_branch":"release/main","path_with_namespace":"old/slug"}`)
		case branch:
			_, _ = fmt.Fprintf(w, `{"name":"release/main","commit":{"id":%q}}`, ancHead)
		default:
			t.Errorf("unexpected request to %q", r.URL.EscapedPath())
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := New(TypeGitLab, server.URL, ancPAT, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.(DefaultBranchLookup).LookupDefaultBranchHead(t.Context(), 7)
	if err != nil || got != ancHead {
		t.Fatalf("head = %q, %v, want %q", got, err, ancHead)
	}
	if got := rec.list(); !slices.Equal(got, []string{project, branch}) {
		t.Fatalf("requests = %v", got)
	}
}
