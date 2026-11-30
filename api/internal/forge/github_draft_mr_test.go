package forge

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	draftTestRepoPath = "/repos/acme/renamed"
	draftTestSource   = "uzi/eval/example/opaque"
	draftTestHead     = "0123456789012345678901234567890123456789"
	draftTestBase     = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
)

var draftTestPublication = uuid.MustParse("41d2443b-abf4-4067-a31c-bfd04afac811")

func draftTestRepoJSON(id int64, visibility string) string {
	return fmt.Sprintf(`{"id":%d,"node_id":"R_node","name":"renamed","full_name":"acme/renamed","default_branch":"main","owner":{"login":"acme"},"visibility":%q,"private":%t}`, id, visibility, visibility != "public")
}

func draftTestDriver(t *testing.T, routes map[string]http.HandlerFunc) *github {
	t.Helper()
	for _, path := range []string{"/repositories/7", draftTestRepoPath} {
		if routes[path] == nil {
			routes[path] = func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, draftTestRepoJSON(7, "private"))
			}
		}
	}
	return newGitHubRawDriver(t, newMockGitHub(t, routes), "draft-test-token")
}

func draftTestPR(number, headRepo int, source, state, mergedAt string) string {
	return fmt.Sprintf(`{
		"id":%d,"number":%d,"node_id":"PR_node","html_url":"https://github.com/acme/renamed/pull/%d",
		"state":%q,"draft":true,"merged_at":%s,"created_at":"2026-11-29T18:00:00Z",
		"body":%q,
		"head":{"ref":%q,"sha":%q,"repo":{"id":%d}},
		"base":{"ref":"main","sha":%q,"repo":{"id":7}}
	}`, 100+number, number, number, state, mergedAt, evaluationDraftNotice+"\n\n"+draftMarker(draftTestPublication),
		source, draftTestHead, headRepo, draftTestBase)
}

func draftTestInput() DraftMergeRequestInput {
	return DraftMergeRequestInput{
		SourceRef: "refs/heads/" + draftTestSource, TargetRef: "refs/heads/main",
		HeadSHA: draftTestHead, PublicationID: draftTestPublication,
	}
}

func TestGitHubEvaluationDraftCreateAndClose(t *testing.T) {
	ctx := context.Background()
	var posts, closes, reads atomic.Int32
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath + "/pulls/9": func(w http.ResponseWriter, r *http.Request) {
			reads.Add(1)
			if r.Method != http.MethodGet {
				t.Errorf("unexpected method %s", r.Method)
			}
			state := "open"
			if closes.Load() != 0 {
				state = "closed"
			}
			_, _ = io.WriteString(w, draftTestPR(9, 7, draftTestSource, state, "null"))
		},
		"/api/graphql": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query     string
				Variables map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&body); r.Method != http.MethodPost || err != nil ||
				r.Header.Get("Authorization") != "Bearer draft-test-token" {
				t.Errorf("mutation request = %s, %v", r.Method, err)
			}
			if strings.Contains(body.Query, "createPullRequest") {
				posts.Add(1)
				want := map[string]string{
					"repository": "R_node", "headRepository": "R_node",
					"title": evaluationDraftNotice, "body": evaluationDraftNotice + "\n\n" + draftMarker(draftTestPublication),
					"head": draftTestSource, "base": "main",
				}
				if !reflect.DeepEqual(body.Variables, want) || !strings.Contains(body.Query, "headRepositoryId: $headRepository") ||
					!strings.Contains(body.Query, "repositoryId: $repository") || !strings.Contains(body.Query, "draft: true") {
					t.Errorf("create request = %+v", body)
				}
				_, _ = io.WriteString(w, draftTestCreateAck(draftTestNodePR(7)))
				return
			}
			closes.Add(1)
			if !strings.Contains(body.Query, "closePullRequest") ||
				!reflect.DeepEqual(body.Variables, map[string]string{"pr": "PR_node"}) {
				t.Errorf("close request = %+v", body)
			}
			_, _ = io.WriteString(w, `{"data":{"closePullRequest":{"pullRequest":{"id":"PR_node","state":"CLOSED"}}}}`)
		},
	})
	g.slugs[7] = repoSlug{owner: "old", repo: "stale"}
	repo, err := g.ResolveDraftRepository(ctx, 7)
	if err != nil || repo != (DraftRepository{ID: 7, Visibility: RepositoryPrivate, Path: "acme/renamed", TargetRef: "refs/heads/main"}) {
		t.Fatalf("resolve = %+v, %v", repo, err)
	}
	pr, err := g.CreateDraftMergeRequest(ctx, repo, draftTestInput())
	if err != nil || pr.IID != 9 || pr.ID != 109 || pr.NodeID != "PR_node" ||
		pr.SourceRepositoryID != 7 || pr.TargetRepositoryID != 7 ||
		pr.HeadSHA != draftTestHead || pr.BaseSHA != draftTestBase || pr.Merged || !pr.Draft ||
		pr.CreatedAt.IsZero() || pr.PublicationID != draftTestPublication {
		t.Fatalf("create = %+v, %v", pr, err)
	}
	stale := pr
	stale.ID++
	if _, err := g.CloseMergeRequest(ctx, repo, stale); !errors.Is(err, ErrDraftEvidence) || closes.Load() != 0 {
		t.Fatalf("close with wrong PR ID = %v, closes = %d", err, closes.Load())
	}
	closed, err := g.CloseMergeRequest(ctx, repo, pr)
	if err != nil || closed.State != MRStateClosed || closes.Load() != 1 || reads.Load() != 3 {
		t.Fatalf("close = %+v, %v, closes = %d", closed, err, closes.Load())
	}
	if _, err := g.CreateDraftMergeRequest(ctx, DraftRepository{ID: 7, Visibility: RepositoryPublic}, draftTestInput()); !errors.Is(err, ErrDraftEvidence) || posts.Load() != 1 {
		t.Fatalf("create with wrong visibility = %v, posts = %d", err, posts.Load())
	}
}

func TestGitHubEvaluationDraftRejectsReassignedNumericLookup(t *testing.T) {
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		"/repositories/7": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, draftTestRepoJSON(8, "private"))
		},
		"/api/graphql": func(w http.ResponseWriter, _ *http.Request) {
			t.Error("made mutation against a different repository")
			w.WriteHeader(http.StatusInternalServerError)
		},
	})
	if _, err := g.CreateDraftMergeRequest(context.Background(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestInput()); !errors.Is(err, ErrDraftEvidence) || !errors.Is(err, ErrDraftPreSend) {
		t.Fatalf("create error = %v", err)
	}
}

func TestGitHubEvaluationDraftCreateStaysIDBoundAfterSlugReassignment(t *testing.T) {
	var reassigned atomic.Bool
	var mutations atomic.Int32
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath: func(w http.ResponseWriter, _ *http.Request) {
			// The first slug read proves scope. Subsequent reads see its new owner.
			if reassigned.Swap(true) {
				_, _ = io.WriteString(w, strings.Replace(draftTestRepoJSON(8, "private"), "R_node", "R_other", 1))
				return
			}
			_, _ = io.WriteString(w, draftTestRepoJSON(7, "private"))
		},
		draftTestRepoPath + "/pulls": func(w http.ResponseWriter, _ *http.Request) {
			t.Error("create used the reassigned slug")
			w.WriteHeader(http.StatusInternalServerError)
		},
		"/api/graphql": func(w http.ResponseWriter, r *http.Request) {
			mutations.Add(1)
			var body struct {
				Query     string
				Variables map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reassigned.Load() ||
				!strings.Contains(body.Query, "createPullRequest") ||
				body.Variables["repository"] != "R_node" || body.Variables["headRepository"] != "R_node" {
				t.Errorf("create after slug proof = %+v, %v", body, err)
			}
			_, _ = io.WriteString(w, draftTestCreateAck(draftTestNodePR(7)))
		},
	})
	ctx := t.Context()
	repo, err := g.ResolveDraftRepository(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	got, err := g.CreateDraftMergeRequest(ctx, repo, draftTestInput())
	if err != nil || got.IID != 9 || got.SourceRepositoryID != 7 || got.TargetRepositoryID != 7 {
		t.Fatalf("create after slug reassignment = %+v, %v", got, err)
	}
	if _, err := g.CreateDraftMergeRequest(ctx, repo, draftTestInput()); !errors.Is(err, ErrDraftPreSend) || !errors.Is(err, ErrDraftEvidence) || mutations.Load() != 1 {
		t.Fatalf("create with known slug reassignment = %v, mutations = %d", err, mutations.Load())
	}
}

func TestGitHubEvaluationDraftVisibilityChangePreventsMutation(t *testing.T) {
	for _, changedRoute := range []string{"/repositories/7", draftTestRepoPath} {
		t.Run(strings.TrimPrefix(changedRoute, "/"), func(t *testing.T) {
			var changed atomic.Bool
			unexpectedWrite := func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected write %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				changedRoute: func(w http.ResponseWriter, _ *http.Request) {
					visibility := "private"
					if changed.Load() {
						visibility = "public"
					}
					_, _ = io.WriteString(w, draftTestRepoJSON(7, visibility))
				},
				draftTestRepoPath + "/pulls/9": func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						unexpectedWrite(w, r)
						return
					}
					_, _ = io.WriteString(w, draftTestPR(9, 7, draftTestSource, "open", "null"))
				},
				draftTestRepoPath + "/labels": func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						unexpectedWrite(w, r)
						return
					}
					_, _ = io.WriteString(w, `[{"name":"uzi-eval","node_id":"label_old","color":"123456"}]`)
				},
				draftTestRepoPath + "/pulls": unexpectedWrite,
				"/api/graphql":               unexpectedWrite,
			})
			ctx := t.Context()
			repo, err := g.ResolveDraftRepository(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			pr, err := g.GetDraftMergeRequest(ctx, repo, 9)
			if err != nil {
				t.Fatal(err)
			}
			changed.Store(true)
			if _, err := g.CreateDraftMergeRequest(ctx, repo, draftTestInput()); !errors.Is(err, ErrDraftPreSend) || !errors.Is(err, ErrDraftEvidence) {
				t.Errorf("create after visibility change = %v", err)
			}
			if _, err := g.CloseMergeRequest(ctx, repo, pr); !errors.Is(err, ErrDraftPreSend) || !errors.Is(err, ErrDraftEvidence) {
				t.Errorf("close after visibility change = %v", err)
			}
			if err := g.AddEvaluationLabel(ctx, repo, pr); !errors.Is(err, ErrDraftEvidence) {
				t.Errorf("label after visibility change = %v", err)
			}
		})
	}
}

func TestGitHubEvaluationDraftCompleteExactHeadSearch(t *testing.T) {
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath + "/pulls": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("state") != "all" || q.Get("head") != "acme:"+draftTestSource || q.Get("base") != "" {
				t.Errorf("unexpected head query %v", q)
			}
			var rows []string
			switch q.Get("page") {
			case "1":
				w.Header().Set("Link", `<https://unused.invalid/pulls?page=2>; rel="next"`)
				rows = []string{
					draftTestPR(1, 9, draftTestSource, "open", "null"),
					draftTestPR(2, 7, draftTestSource+"-other", "open", "null"),
					draftTestPR(3, 7, draftTestSource, "open", "null"),
				}
			case "2":
				rows = []string{
					draftTestPR(4, 7, draftTestSource, "closed", "null"),
					draftTestPR(5, 7, draftTestSource, "closed", `"2026-11-29T18:30:00Z"`),
				}
			default:
				t.Errorf("unexpected page %v", q)
			}
			_, _ = io.WriteString(w, "["+strings.Join(rows, ",")+"]")
		},
	})
	got, err := g.ListMergeRequestsBySourceHead(context.Background(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestInput().SourceRef)
	if err != nil || len(got) != 3 || got[0].IID != 3 || got[0].State != MRStateOpened ||
		got[1].IID != 4 || got[1].State != MRStateClosed || got[2].IID != 5 || !got[2].Merged || got[2].State != MRStateMerged {
		t.Fatalf("head search = %+v, %v", got, err)
	}
}

func TestGitHubEvaluationDraftLabelExistingIDOnly(t *testing.T) {
	for _, scenario := range []string{"present", "absent", "deleted"} {
		t.Run(scenario, func(t *testing.T) {
			var mutations atomic.Int32
			path := draftTestRepoPath + "/labels"
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				path: func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						t.Errorf("unexpected label REST write %s", r.Method)
					}
					body := `[{"name":"uzi-eval","node_id":"label_old","color":"123456"}]`
					if scenario == "absent" {
						body = "[]"
					}
					_, _ = io.WriteString(w, body)
				},
				draftTestRepoPath + "/pulls/9": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, draftTestPR(9, 7, draftTestSource, "open", "null"))
				},
				"/api/graphql": func(w http.ResponseWriter, r *http.Request) {
					mutations.Add(1)
					var input struct {
						Query     string
						Variables map[string]string
					}
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil ||
						!strings.Contains(input.Query, "addLabelsToLabelable") ||
						!reflect.DeepEqual(input.Variables, map[string]string{"pr": "PR_node", "label": "label_old"}) {
						t.Errorf("unexpected GraphQL request %+v, %v", input, err)
					}
					if scenario == "deleted" {
						_, _ = io.WriteString(w, `{"errors":[{"type":"NOT_FOUND","message":"label deleted"}]}`)
						return
					}
					_, _ = io.WriteString(w, `{"data":{"addLabelsToLabelable":{"labelable":{"id":"PR_node"}}}}`)
				},
			})
			ctx := context.Background()
			repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate}
			pr, err := g.GetDraftMergeRequest(ctx, repo, 9)
			if err != nil {
				t.Fatal(err)
			}
			err = g.AddEvaluationLabel(ctx, repo, pr)
			if (scenario == "deleted") != errors.Is(err, ErrDraftEvidence) ||
				(scenario != "deleted" && err != nil) {
				t.Errorf("label result = %v", err)
			}
			want := int32(1)
			if scenario == "absent" {
				want = 0
			}
			if mutations.Load() != want {
				t.Errorf("GraphQL calls = %d, want %d", mutations.Load(), want)
			}
		})
	}
}

func TestGitHubEvaluationDraftCreateErrorClassification(t *testing.T) {
	const refused = `{"data":{"createPullRequest":null},"errors":[{"type":"UNPROCESSABLE","message":"Draft pull requests are not supported in this repository."}]}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		gzip   bool
		want   error
	}{
		{"refused", 200, refused, false, ErrDraftRefused},
		{"other-validation", 422, `{"message":"already exists"}`, false, nil},
		{"untyped-message", 200, `{"errors":[{"message":"Draft pull requests are not supported in this repository."}]}`, false, ErrDraftEvidence},
		{"errors-with-ack", 200, strings.TrimSuffix(draftTestCreateAck(draftTestNodePR(7)), "}") + `,"errors":[{"type":"UNPROCESSABLE","message":"Draft pull requests are not supported in this repository."}]}`, false, ErrDraftEvidence},
		{"oversized-error", 422, refused + strings.Repeat(" ", int(draftErrorBytes)), true, ErrResponseTooLarge},
		{"oversized-success", 200, `{}` + strings.Repeat(" ", int(objectResponseBytes)), true, ErrResponseTooLarge},
		{"wrong-result", 200, draftTestCreateAck(draftTestNodePR(8)), false, ErrDraftEvidenceConflict},
		{"redirect", 307, `{}`, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				"/api/graphql": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Location", "/api/v3/redirect-target")
					if tc.gzip {
						w.Header().Set("Content-Encoding", "gzip")
					}
					w.WriteHeader(tc.status)
					if tc.gzip {
						compressed := gzip.NewWriter(w)
						_, _ = io.WriteString(compressed, tc.body)
						_ = compressed.Close()
					} else {
						_, _ = io.WriteString(w, tc.body)
					}
				},
				"/redirect-target": func(w http.ResponseWriter, _ *http.Request) {
					t.Error("followed mutation redirect")
					w.WriteHeader(http.StatusInternalServerError)
				},
			})
			got, err := g.CreateDraftMergeRequest(context.Background(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestInput())
			wantEvidence := tc.name == "errors-with-ack" || tc.want == ErrDraftEvidenceConflict
			if err == nil || (got.ID != 0) != wantEvidence || errors.Is(err, ErrDraftPreSend) || (tc.want != nil && !errors.Is(err, tc.want)) ||
				(tc.want != ErrDraftRefused && errors.Is(err, ErrDraftRefused)) {
				t.Fatalf("create = %+v, %v, want error %v", got, err, tc.want)
			}
		})
	}
}

func TestGitHubEvaluationDraftListBoundRejectsPartialResults(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{"pulls", draftTestRepoPath + "/pulls"},
		{"labels", draftTestRepoPath + "/labels"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pages atomic.Int32
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				tc.path: func(w http.ResponseWriter, r *http.Request) {
					pages.Add(1)
					page, _ := strconv.Atoi(r.URL.Query().Get("page"))
					w.Header().Set("Link", fmt.Sprintf(`<https://unused.invalid/?page=%d>; rel="next"`, page+1))
					body := draftTestPR(page, 7, draftTestSource, "open", "null")
					if tc.name == "labels" {
						body = `{"name":"uzi-eval","node_id":"label_old"}`
					}
					_, _ = io.WriteString(w, "["+body+"]")
				},
			})
			ctx := context.Background()
			if tc.name == "pulls" {
				got, err := g.ListMergeRequestsBySourceHead(ctx, DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestInput().SourceRef)
				if got != nil || err == nil {
					t.Fatalf("head search = %+v, %v", got, err)
				}
			} else {
				got, err := g.listBoundedLabels(ctx, "repos/acme/renamed")
				if got != nil || err == nil {
					t.Fatalf("list labels = %+v, %v", got, err)
				}
			}
			if pages.Load() != draftPageLimit {
				t.Errorf("requested %d pages, want %d", pages.Load(), draftPageLimit)
			}
		})
	}
}

func TestGitHubEvaluationDraftSearchRejectsIncompleteMergeEvidence(t *testing.T) {
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath + "/pulls": func(w http.ResponseWriter, _ *http.Request) {
			row := strings.Replace(draftTestPR(9, 7, draftTestSource, "closed", "null"), `"merged_at":null,`, "", 1)
			_, _ = io.WriteString(w, "["+row+"]")
		},
	})
	got, err := g.ListMergeRequestsBySourceHead(context.Background(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestInput().SourceRef)
	if got != nil || !errors.Is(err, ErrDraftEvidence) {
		t.Fatalf("head search = %+v, %v", got, err)
	}
}

func TestGitHubEvaluationDraftSearchRejectsMissingContinuation(t *testing.T) {
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath + "/pulls": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `<https://unused.invalid/?page=2>; rel="last"`)
			_, _ = io.WriteString(w, "[]")
		},
	})
	got, err := g.ListMergeRequestsBySourceHead(t.Context(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestInput().SourceRef)
	if got != nil || !errors.Is(err, ErrDraftEvidence) {
		t.Fatalf("incomplete head search = %+v, %v", got, err)
	}
}

func TestGitHubEvaluationDraftSearchRemembersAdvertisedLastPage(t *testing.T) {
	var pages atomic.Int32
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath + "/pulls": func(w http.ResponseWriter, r *http.Request) {
			pages.Add(1)
			if r.URL.Query().Get("page") == "1" {
				w.Header().Set("Link", `<https://unused.invalid/?page=2>; rel="next", <https://unused.invalid/?page=3>; rel="last"`)
				_, _ = io.WriteString(w, "["+draftTestPR(9, 7, "unrelated-head", "open", "null")+"]")
				return
			}
			_, _ = io.WriteString(w, "[]")
		},
	})
	got, err := g.ListMergeRequestsBySourceHead(t.Context(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestInput().SourceRef)
	if pages.Load() != 2 || got != nil || !errors.Is(err, ErrDraftEvidence) {
		t.Fatalf("incomplete head search after %d pages = %+v, %v", pages.Load(), got, err)
	}
}

func TestGitHubListLabelsContinuesPastEvaluationPageLimit(t *testing.T) {
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath + "/labels": func(w http.ResponseWriter, r *http.Request) {
			page := 1
			if p := r.URL.Query().Get("page"); p != "" {
				page, _ = strconv.Atoi(p)
			}
			if page <= draftPageLimit {
				w.Header().Set("Link", fmt.Sprintf(`<https://unused.invalid/?page=%d>; rel="next"`, page+1))
			}
			_, _ = fmt.Fprintf(w, `[{"name":"label-%d","node_id":"node-%d"}]`, page, page)
		},
	})
	labels, err := g.ListLabels(t.Context(), 7)
	if err != nil || len(labels) != draftPageLimit+1 || labels[draftPageLimit].NodeID != fmt.Sprintf("node-%d", draftPageLimit+1) {
		t.Fatalf("ordinary label list returned %d labels, error %v", len(labels), err)
	}
}

func TestGitHubListLabelsRejectsOversizedLaterPage(t *testing.T) {
	var pages atomic.Int32
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestRepoPath + "/labels": func(w http.ResponseWriter, r *http.Request) {
			pages.Add(1)
			switch r.URL.Query().Get("page") {
			case "1":
				w.Header().Set("Link", `<https://unused.invalid/?page=2>; rel="next"`)
				_, _ = io.WriteString(w, `[{"name":"first","node_id":"node-1"}]`)
			case "2":
				// A valid page with one label. Only its response size violates the limit.
				_, _ = fmt.Fprintf(w, `[{"name":"second","node_id":"node-2","description":%q}]`,
					strings.Repeat("x", draftPageBytes))
			default:
				t.Errorf("unexpected label page %q", r.URL.Query().Get("page"))
				http.NotFound(w, r)
			}
		},
	})
	labels, err := g.ListLabels(t.Context(), 7)
	var tooLarge *ResponseTooLargeError
	if pages.Load() != 2 || labels != nil || !errors.As(err, &tooLarge) {
		t.Fatalf("ordinary label list after %d pages returned %d labels, error %v", pages.Load(), len(labels), err)
	}
}

func TestGitHubEvaluationCreateRejectsUnconsentedPath(t *testing.T) {
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		"/api/graphql": func(w http.ResponseWriter, _ *http.Request) {
			t.Error("create reached new repository path")
			w.WriteHeader(http.StatusInternalServerError)
		},
	})
	repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate, Path: "acme/old", TargetRef: "refs/heads/main"}
	if _, err := g.CreateDraftMergeRequest(t.Context(), repo, draftTestInput()); !errors.Is(err, ErrDraftEvidence) {
		t.Fatalf("create at changed path = %v", err)
	}
}

func TestGitHubEvaluationGitURLRequiresWritePermission(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(strconv.FormatBool(allowed), func(t *testing.T) {
			g, err := newGitHub("", "fixture", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			g.ancClient = &http.Client{Transport: ciRoundTripper(func(req *http.Request) (*http.Response, error) {
				count++
				doc := strings.TrimSuffix(draftTestRepoJSON(7, "private"), "}") +
					fmt.Sprintf(`,"permissions":{"pull":true,"push":%t},"html_url":"https://github.com/acme/renamed"}`, allowed)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(doc)), Request: req}, nil
			})}
			got, err := g.ResolveEvalGitURL(t.Context(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, "https://api.github.com")
			if count != 2 {
				t.Fatalf("got %d evidence reads", count)
			}
			if allowed {
				if err != nil || got != "https://github.com/acme/renamed.git" {
					t.Fatalf("write credential rejected: %q, %v", got, err)
				}
			} else if got != "" || !errors.Is(err, ErrDraftEvidence) {
				t.Fatalf("read-only credential accepted: %q, %v", got, err)
			}
		})
	}
}

func draftTestNodePR(headRepo int) string {
	return fmt.Sprintf(`{"id":"PR_node","fullDatabaseId":"109","number":9,
		"url":"https://github.com/acme/renamed/pull/9","createdAt":"2026-11-29T18:00:00Z",
		"body":%q,"state":"OPEN","isDraft":true,"merged":false,"headRefName":%q,"baseRefName":"main",
		"headRefOid":%q,"baseRefOid":%q,
		"headRepository":{"id":"R_node","fullDatabaseId":"%d"},"baseRepository":{"id":"R_node","fullDatabaseId":"7"}}`,
		draftMarker(draftTestPublication), draftTestSource, draftTestHead, draftTestBase, headRepo)
}

func draftTestCreateAck(pr string) string {
	return `{"data":{"createPullRequest":{"pullRequest":` + pr + `}}}`
}

func TestGitHubEnterpriseCloudEvalGitURLNormalizesDefaultPort(t *testing.T) {
	for _, tc := range []struct {
		api, web, want string
	}{
		{"https://api.tenant.ghe.com:443", "https://tenant.ghe.com", "https://tenant.ghe.com/acme/renamed.git"},
		{"https://api.tenant.ghe.com", "https://tenant.ghe.com:443", "https://tenant.ghe.com:443/acme/renamed.git"},
		{"https://api.tenant.ghe.com:444", "https://tenant.ghe.com", ""},
		{"https://api.tenant.ghe.com", "https://tenant.ghe.com:444", ""},
	} {
		t.Run(tc.api+" "+tc.web, func(t *testing.T) {
			g, err := newGitHub(tc.api, "fixture", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			g.ancClient = &http.Client{Transport: ciRoundTripper(func(req *http.Request) (*http.Response, error) {
				doc := strings.TrimSuffix(draftTestRepoJSON(7, "private"), "}") +
					fmt.Sprintf(`,"permissions":{"push":true},"html_url":%q}`, tc.web+"/acme/renamed")
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(doc)), Request: req}, nil
			})}
			got, err := g.ResolveEvalGitURL(t.Context(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, "https://api.tenant.ghe.com")
			if got != tc.want || ((err != nil) != (tc.want == "")) {
				t.Fatalf("Git URL=%q error=%v, want %q", got, err, tc.want)
			}
		})
	}
}
