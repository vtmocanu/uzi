package forge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGitHubNodeBoundDraftEvidence(t *testing.T) {
	const repoFields = `"id":"R_node","databaseId":7,"nameWithOwner":"acme/renamed","visibility":"PRIVATE","defaultBranchRef":{"name":"main"}`
	repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate, Path: "acme/renamed", TargetRef: "refs/heads/main"}
	tests := []struct {
		name, field              string
		list, wantError, present bool
	}{
		{name: "empty listing", field: `"pullRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}}`, list: true},
		{name: "positive listing", field: `"pullRequests":{"nodes":[` + draftTestNodePR(7) + `],"pageInfo":{"hasNextPage":false}}`, list: true, present: true},
		{name: "repeated cursor", field: `"pullRequests":{"nodes":[` + draftTestNodePR(7) + `],"pageInfo":{"hasNextPage":true,"endCursor":"repeat"}}`, list: true, wantError: true},
		{name: "explicit ref absence", field: `"ref":null`},
		{name: "omitted ref", field: `"other":null`, wantError: true},
		{name: "positive ref", field: fmt.Sprintf(`"ref":{"name":%q,"prefix":"refs/heads/","target":{"__typename":"Commit","oid":%q}}`, draftTestSource, draftTestHead), present: true},
		{name: "wrong ref", field: fmt.Sprintf(`"ref":{"name":"other","prefix":"refs/heads/","target":{"__typename":"Commit","oid":%q}}`, draftTestHead), wantError: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				draftTestRepoPath: func(w http.ResponseWriter, _ *http.Request) {
					t.Error("contacted slug route")
					w.WriteHeader(http.StatusInternalServerError)
				},
				"/api/graphql": func(w http.ResponseWriter, r *http.Request) {
					var request struct {
						Query     string
						Variables map[string]any
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
						request.Variables["repository"] != "R_node" || !strings.Contains(request.Query, "node(id: $repository)") {
						t.Errorf("node lookup = %+v, %v", request, err)
					}
					field := tc.field
					if tc.name == "repeated cursor" && request.Variables["after"] == "repeat" {
						field = strings.NewReplacer(`"PR_node"`, `"PR_next"`, `"109"`, `"110"`, `"number":9`, `"number":10`).Replace(field)
					}
					_, _ = fmt.Fprintf(w, `{"data":{"node":{%s,%s}}}`, repoFields, field)
				},
			})
			var reader DraftEvidenceReader = g
			if tc.list {
				got, err := reader.ListMergeRequestsBySourceHeadBound(t.Context(), repo, draftTestInput().SourceRef)
				if (err != nil) != tc.wantError || (len(got) == 1) != tc.present || (tc.wantError && got != nil) {
					t.Fatalf("listing = %+v, %v", got, err)
				}
				return
			}
			got, present, err := reader.ReadDraftRef(t.Context(), repo, draftTestInput().SourceRef)
			if (err != nil) != tc.wantError || present != tc.present || (present && got != draftTestHead) {
				t.Fatalf("ref = %q, %v, %v", got, present, err)
			}
		})
	}
}

func TestGitHubCloseReturnsBaseDriftAfterLostAcknowledgement(t *testing.T) {
	var closed atomic.Bool
	const drift = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath + "/pulls/9": func(w http.ResponseWriter, _ *http.Request) {
			state := "open"
			if closed.Load() {
				state = "closed"
			}
			_, _ = io.WriteString(w, strings.ReplaceAll(draftTestPR(9, 7, draftTestSource, state, "null"), draftTestBase, drift))
		},
		"/api/graphql": func(w http.ResponseWriter, _ *http.Request) {
			closed.Store(true)
			w.WriteHeader(http.StatusBadGateway)
		},
	})
	repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate}
	var pr githubDraftPR
	if err := json.Unmarshal([]byte(draftTestPR(9, 7, draftTestSource, "open", "null")), &pr); err != nil {
		t.Fatal(err)
	}
	expected, err := pr.evidence(repo)
	if err != nil {
		t.Fatal(err)
	}
	got, err := g.CloseMergeRequest(t.Context(), repo, expected)
	if err == nil || errors.Is(err, ErrDraftPreSend) || got.BaseSHA != drift || got.State != MRStateClosed {
		t.Fatalf("close = %+v, %v", got, err)
	}
}
