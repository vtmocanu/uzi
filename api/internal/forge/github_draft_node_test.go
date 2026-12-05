package forge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGitHubNodeBoundDraftCreateAcknowledgesMovedBase(t *testing.T) {
	// Model the base branch moving from draftTestBase before GitHub creates the draft.
	const movedBase = "fedcbafedcbafedcbafedcbafedcbafedcbafedc"
	ack := draftTestCreateAck(strings.Replace(draftTestNodePR(7),
		fmt.Sprintf(`"baseRefOid":%q`, draftTestBase), fmt.Sprintf(`"baseRefOid":%q`, movedBase), 1))
	in := draftTestInput()
	repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate, Path: "acme/renamed", TargetRef: "refs/heads/main"}
	var mutations atomic.Int32
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		"/api/graphql": func(w http.ResponseWriter, r *http.Request) {
			mutations.Add(1)
			var request struct {
				Query     string
				Variables map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || r.Method != http.MethodPost {
				t.Errorf("GraphQL request = %s, decode error = %v", r.Method, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			wantVars := map[string]string{
				"repository": "R_node", "headRepository": "R_node",
				"head": draftTestSource, "base": "main",
				"title": evaluationDraftNotice, "body": evaluationDraftNotice + "\n\n" + draftMarker(draftTestPublication),
			}
			if !maps.Equal(request.Variables, wantVars) {
				t.Errorf("create variables = %v, want exactly %v", request.Variables, wantVars)
			}
			query := strings.Join(strings.Fields(request.Query), " ")
			const wantInput = `createPullRequest(input: {repositoryId: $repository, headRepositoryId: $headRepository, headRefName: $head, baseRefName: $base, title: $title, body: $body, draft: true})`
			if !strings.HasPrefix(query, "mutation") || !strings.Contains(query, wantInput) ||
				!strings.Contains(query, " baseRefOid ") {
				t.Errorf("create mutation = %s", query)
			}
			_, _ = io.WriteString(w, ack)
		},
	})

	got, err := g.CreateDraftMergeRequest(t.Context(), repo, in)
	if err != nil {
		t.Fatalf("CreateDraftMergeRequest: %v", err)
	}
	if got.BaseSHA != movedBase {
		t.Errorf("acknowledged base SHA = %q, want %q", got.BaseSHA, movedBase)
	}
	if got.ID != 109 || got.IID != 9 || got.NodeID != "PR_node" ||
		got.SourceRepositoryID != 7 || got.TargetRepositoryID != 7 ||
		got.SourceRef != in.SourceRef || got.TargetRef != in.TargetRef || got.HeadSHA != in.HeadSHA ||
		got.State != MRStateOpened || !got.Draft || got.Merged || got.PublicationID != in.PublicationID {
		t.Errorf("unexpected draft acknowledgement: %+v", got)
	}
	if count := mutations.Load(); count != 1 {
		t.Errorf("GraphQL mutations = %d, want 1", count)
	}
}

func TestGitHubNodeBoundDraftEvidence(t *testing.T) {
	const repoFields = `"id":"R_node","fullDatabaseId":"7","nameWithOwner":"acme/renamed","visibility":"PRIVATE","defaultBranchRef":{"name":"main"}`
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

func TestGitHubNodeBoundDraftEvidenceRejectsSlugReassignment(t *testing.T) {
	const originalNode = `"id":"R_node","fullDatabaseId":"7","nameWithOwner":"acme/renamed","visibility":"PRIVATE","defaultBranchRef":{"name":"main"}`
	replacementNode := strings.NewReplacer("R_node", "R_other", `"fullDatabaseId":"7"`, `"fullDatabaseId":"8"`).Replace(originalNode)
	// Cleanup uses numeric scope without pinning a mutable repository path.
	repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate}
	sourceRef := draftTestInput().SourceRef

	for _, tc := range []struct {
		name      string
		pages     bool
		wantReads int32
	}{
		{name: "later page", pages: true, wantReads: 2},
		{name: "ref absence", wantReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reassigned atomic.Bool
			var reads atomic.Int32
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				"/repositories/7": func(w http.ResponseWriter, _ *http.Request) {
					if !tc.pages {
						reassigned.Store(true)
					}
					_, _ = io.WriteString(w, draftTestRepoJSON(7, "private"))
				},
				draftTestRepoPath: func(w http.ResponseWriter, _ *http.Request) {
					t.Error("contacted slug route")
					if reassigned.Load() {
						_, _ = io.WriteString(w, strings.Replace(draftTestRepoJSON(8, "private"), "R_node", "R_other", 1))
						return
					}
					_, _ = io.WriteString(w, draftTestRepoJSON(7, "private"))
				},
				"/api/graphql": func(w http.ResponseWriter, r *http.Request) {
					read := reads.Add(1)
					var request struct {
						Query     string
						Variables map[string]any
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
						request.Variables["repository"] != "R_node" || !strings.Contains(request.Query, "node(id: $repository)") {
						t.Errorf("node lookup = %+v, %v", request, err)
					}
					if !tc.pages {
						if !reassigned.Load() || request.Variables["ref"] != sourceRef ||
							!strings.Contains(request.Query, "ref(qualifiedName: $ref)") {
							t.Errorf("ref lookup after reassignment = %+v", request)
						}
						_, _ = fmt.Fprintf(w, `{"data":{"node":{%s,"ref":null}}}`, replacementNode)
						return
					}
					if read == 1 {
						if request.Variables["after"] != nil || request.Variables["head"] != draftTestSource {
							t.Errorf("first page lookup = %+v", request)
						}
						reassigned.Store(true)
						_, _ = fmt.Fprintf(w, `{"data":{"node":{%s,"pullRequests":{"nodes":[%s],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}}`, originalNode, draftTestNodePR(7))
						return
					}
					if !reassigned.Load() || request.Variables["after"] != "next" || request.Variables["head"] != draftTestSource {
						t.Errorf("later page lookup after reassignment = %+v", request)
					}
					_, _ = fmt.Fprintf(w, `{"data":{"node":{%s,"pullRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}`, replacementNode)
				},
			})
			if tc.pages {
				got, err := g.ListMergeRequestsBySourceHeadBound(t.Context(), repo, sourceRef)
				if got != nil || !errors.Is(err, ErrDraftEvidence) {
					t.Fatalf("listing after reassignment = %+v, %v", got, err)
				}
			} else {
				sha, present, err := g.ReadDraftRef(t.Context(), repo, sourceRef)
				if sha != "" || present || !errors.Is(err, ErrDraftEvidence) {
					t.Fatalf("ref after reassignment = %q, %v, %v", sha, present, err)
				}
			}
			if got := reads.Load(); got != tc.wantReads {
				t.Fatalf("node reads = %d, want %d", got, tc.wantReads)
			}
		})
	}
}

func TestGitHubCloseReturnsBaseDriftAfterLostAcknowledgement(t *testing.T) {
	const drift = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name, beforeClose, afterClose, state, wantState string
	}{
		{"closed-with-drift", drift, drift, "closed", MRStateClosed},
		{"closed-after-round-trip", drift, draftTestBase, "closed", MRStateClosed},
		{"open-after-round-trip", drift, draftTestBase, "open", MRStateOpened},
		{"open-with-drift-on-readback", draftTestBase, drift, "open", MRStateOpened},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, mutations atomic.Int32
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				draftTestRepoPath + "/pulls/9": func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						t.Errorf("unexpected method %s", r.Method)
					}
					state, base := "open", draftTestBase
					switch reads.Add(1) {
					case 2:
						base = tc.beforeClose
					case 3:
						state, base = tc.state, tc.afterClose
					}
					_, _ = io.WriteString(w, strings.ReplaceAll(draftTestPR(9, 7, draftTestSource, state, "null"), draftTestBase, base))
				},
				"/api/graphql": func(w http.ResponseWriter, _ *http.Request) {
					mutations.Add(1)
					w.WriteHeader(http.StatusBadGateway)
				},
			})
			ctx := t.Context()
			repo, err := g.ResolveDraftRepository(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			expected, err := g.GetDraftMergeRequest(ctx, repo, 9)
			if err != nil || expected.BaseSHA != draftTestBase {
				t.Fatalf("initial draft = %+v, %v", expected, err)
			}
			got, err := g.CloseMergeRequest(ctx, repo, expected)
			if err == nil || errors.Is(err, ErrDraftPreSend) || errors.Is(err, ErrDraftEvidenceConflict) ||
				!got.CloseBaseDrift || got.BaseSHA != tc.afterClose || got.State != tc.wantState ||
				reads.Load() != 3 || mutations.Load() != 1 {
				t.Fatalf("close = %+v, %v, reads = %d, mutations = %d", got, err, reads.Load(), mutations.Load())
			}
			if tc.wantState == MRStateOpened && !errors.Is(err, ErrDraftEvidence) {
				t.Fatalf("open readback = %v, want ErrDraftEvidence", err)
			}
		})
	}
}

func TestGitHubDraftRepositoryEvidencePreservesLargeID(t *testing.T) {
	const id = 2147483648
	const repoFields = `"id":"R_node","fullDatabaseId":"2147483648","nameWithOwner":"acme/renamed","visibility":"PRIVATE","defaultBranchRef":{"name":"main"}`
	prJSON := strings.ReplaceAll(draftTestNodePR(7), `"fullDatabaseId":"7"`, `"fullDatabaseId":"2147483648"`)
	rest := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, draftTestRepoJSON(id, "private"))
	}
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		"/repositories/2147483648": rest,
		draftTestRepoPath:          rest,
		"/api/graphql": func(w http.ResponseWriter, r *http.Request) {
			var request struct{ Query string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			if strings.Contains(request.Query, "databaseId") {
				t.Error("query requested the 32-bit repository ID")
			}
			switch {
			case strings.Contains(request.Query, "createPullRequest"):
				_, _ = io.WriteString(w, draftTestCreateAck(prJSON))
			case strings.Contains(request.Query, "pullRequests("):
				_, _ = fmt.Fprintf(w, `{"data":{"node":{%s,"pullRequests":{"nodes":[%s],"pageInfo":{"hasNextPage":false}}}}}`, repoFields, prJSON)
			default:
				_, _ = fmt.Fprintf(w, `{"data":{"node":{%s,"ref":null}}}`, repoFields)
			}
		},
	})
	repo := DraftRepository{ID: id, Visibility: RepositoryPrivate}
	in := draftTestInput()
	t.Run("create", func(t *testing.T) {
		pr, err := g.CreateDraftMergeRequest(t.Context(), repo, in)
		if err != nil || pr.SourceRepositoryID != id || pr.TargetRepositoryID != id {
			t.Fatalf("create evidence = %+v, %v", pr, err)
		}
	})
	t.Run("list", func(t *testing.T) {
		prs, err := g.ListMergeRequestsBySourceHeadBound(t.Context(), repo, in.SourceRef)
		if err != nil || len(prs) != 1 || prs[0].SourceRepositoryID != id || prs[0].TargetRepositoryID != id {
			t.Fatalf("listing evidence = %+v, %v", prs, err)
		}
	})
	t.Run("ref", func(t *testing.T) {
		if _, present, err := g.ReadDraftRef(t.Context(), repo, in.SourceRef); err != nil || present {
			t.Fatalf("ref evidence = %v, %v", present, err)
		}
	})
}
