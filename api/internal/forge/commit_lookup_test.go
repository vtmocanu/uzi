package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLookupCommit(t *testing.T) {
	drivers := []struct {
		kind                                                Type
		repoPath, commitPath, field, authHeader, authPrefix string
	}{
		{TypeGitHub, "/api/v3/repositories/7", "/api/v3/repos/acme/widgets/git/commits/", "sha", "Authorization", "Bearer "},
		{TypeGitLab, "", "/api/v4/projects/7/repository/commits/", "id", "PRIVATE-TOKEN", ""},
		{TypeForgejo, "/api/v1/repositories/7", "/api/v1/repos/acme/widgets/git/commits/", "sha", "Authorization", "token "},
	}
	const repo = `{"id":7,"name":"widgets","owner":{"login":"acme"}}`
	for _, d := range drivers {
		t.Run(string(d.kind), func(t *testing.T) {
			validCommit := fmt.Sprintf(`{"%s":%q}`, d.field, ancHead)
			type lookupCase struct {
				name, sha, body string
				status          int
				repoResponse    bool
				want            string
				wantMissing     bool
				reassigned      bool
			}
			cases := []lookupCase{
				{name: "exact", sha: ancHead, body: validCommit, status: 200, want: ancHead},
				{name: "other SHA", sha: ancHead, body: fmt.Sprintf(`{"%s":%q}`, d.field, ancCand), status: 200},
				{name: "missing SHA", sha: ancHead, body: "{}", status: 200},
				{name: "malformed", sha: ancHead, body: validCommit + "{}", status: 200},
				{name: "partial", sha: ancHead, body: validCommit, status: 206},
				{name: "oversize", sha: ancHead, body: validCommit + strings.Repeat(" ", ancestryBodyLimit), status: 200},
				{name: "missing commit", sha: ancHead, body: validCommit, status: 404, wantMissing: true},
				{name: "rate limited", sha: ancHead, body: ancPAT, status: 429},
				{name: "commit redirect", sha: ancHead, body: validCommit, status: 302},
				{name: "abbreviated", sha: ancHead[:12]},
				{name: "uppercase", sha: strings.Repeat("A", 40)},
				{name: "ref", sha: "refs/heads/main"},
			}
			if d.repoPath != "" {
				cases = append(cases,
					lookupCase{name: "repository reassigned", sha: ancHead, body: validCommit, status: 200, reassigned: true},
					lookupCase{name: "repository redirect", sha: ancHead, body: repo, status: 302, repoResponse: true},
					lookupCase{name: "repository missing", sha: ancHead, status: 404, repoResponse: true},
					lookupCase{name: "wrong repository", sha: ancHead, body: strings.Replace(repo, "7", "8", 1), status: 200, repoResponse: true},
				)
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					rec := &pathRecorder{}
					commitPath := d.commitPath + tc.sha
					slugPath := strings.TrimSuffix(d.commitPath, "/git/commits/")
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						rec.add(r)
						if r.Method != http.MethodGet || r.Header.Get(d.authHeader) != d.authPrefix+ancPAT {
							t.Error("unexpected request method or authentication")
						}
						switch r.URL.Path {
						case d.repoPath:
							if !tc.repoResponse {
								_, _ = fmt.Fprint(w, repo)
								return
							}
						case slugPath:
							id := 7
							if tc.reassigned {
								id = 8
							}
							_, _ = fmt.Fprintf(w, `{"id":%d}`, id)
							return
						case commitPath:
						default:
							t.Errorf("unexpected request to %q", r.URL.Path)
							http.NotFound(w, r)
							return
						}
						w.Header().Set("Location", "/redirect-target")
						w.WriteHeader(tc.status)
						_, _ = fmt.Fprint(w, tc.body)
					}))
					defer server.Close()

					driver, err := New(d.kind, server.URL, ancPAT, 2*time.Second)
					if err != nil {
						t.Fatal(err)
					}
					got, err := driver.(CommitLookup).LookupCommit(context.Background(), 7, tc.sha)
					assertNoPAT(t, err)
					if got != tc.want || (err == nil) != (tc.want != "") || errors.Is(err, ErrCommitNotFound) != tc.wantMissing {
						t.Fatalf("LookupCommit = (%q, %v), want (%q, missing=%t)", got, err, tc.want, tc.wantMissing)
					}
					var wantPaths []string
					if tc.status != 0 {
						if d.repoPath != "" {
							wantPaths = append(wantPaths, d.repoPath)
						}
						if !tc.repoResponse {
							wantPaths = append(wantPaths, commitPath)
								if d.repoPath != "" && (tc.want != "" || tc.reassigned) {
									wantPaths = append(wantPaths, slugPath)
								}
						}
					}
					if gotPaths := rec.list(); !slices.Equal(gotPaths, wantPaths) {
						t.Fatalf("requests = %v, want %v", gotPaths, wantPaths)
					}
				})
			}
		})
	}
}
