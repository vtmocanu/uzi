package forge

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGitHubDraftRouteRenameEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, visibility, target string
		id                       int64
		wantRename               bool
	}{
		{"same scoped repository", "private", "main", 7, true},
		{"different id", "private", "main", 8, false},
		{"different visibility", "public", "main", 7, false},
		{"different default branch", "private", "other", 7, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				"/repositories/7": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, strings.Replace(draftTestRepoJSON(tc.id, tc.visibility), `"main"`, `"`+tc.target+`"`, 1))
				},
				"/api/graphql": func(w http.ResponseWriter, _ *http.Request) {
					t.Error("unexpected draft mutation")
					w.WriteHeader(http.StatusInternalServerError)
				},
			})
			repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate, Path: "acme/old", TargetRef: "refs/heads/main"}
			_, err := g.CreateDraftMergeRequest(t.Context(), repo, draftTestInput())
			if !errors.Is(err, ErrDraftPreSend) || !errors.Is(err, ErrDraftEvidence) || errors.Is(err, ErrDraftRouteRenamed) != tc.wantRename {
				t.Fatalf("create error = %v, want rename marker %t", err, tc.wantRename)
			}
		})
	}
}

func TestGitHubDraftListPreservesMatchOnFailedRouteRecheck(t *testing.T) {
	for _, rename := range []bool{false, true} {
		name := "transient"
		if rename {
			name = "rename"
		}
		t.Run(name, func(t *testing.T) {
			var lookups atomic.Int32
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				"/repositories/7": func(w http.ResponseWriter, _ *http.Request) {
					if lookups.Add(1) > 1 {
						if rename {
							body := strings.ReplaceAll(draftTestRepoJSON(7, "private"), "renamed", "new")
							_, _ = io.WriteString(w, body)
							return
						}
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = io.WriteString(w, draftTestRepoJSON(7, "private"))
				},
				draftTestRepoPath + "/pulls": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, "["+draftTestPR(9, 7, draftTestSource, "open", "null")+"]")
				},
			})
			repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate, Path: "acme/renamed"}
			prs, err := g.ListMergeRequestsBySourceHead(t.Context(), repo, draftTestInput().SourceRef)
			if len(prs) != 0 || !errors.Is(err, ErrDraftListObservedMatch) || errors.Is(err, ErrDraftRouteRenamed) != rename {
				t.Fatalf("list = %+v, %v, want match marker and rename marker %t", prs, err, rename)
			}
			if !rename && Class(err) != ErrorClassServerError {
				t.Fatalf("transient cause lost: %v (%s)", err, Class(err))
			}
		})
	}
}
