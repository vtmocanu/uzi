package forge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestForgejoListMergeRequestRefs pins the cheap list call: one ref per open PR
// (IID/HeadSHA/UpdatedAt), order preserved (recentupdate), Limit honoured, and NO
// per-PR enrichment — no /pulls/{n}/reviews route is registered, so a stray reviews
// fold would 404 the mux.
func TestForgejoListMergeRequestRefs(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/pulls": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 5, "state": "open",
					"head": map[string]any{"ref": "feature", "sha": "abc123"}, "updated_at": "2024-03-02T00:00:00Z"},
				{"number": 4, "state": "open",
					"head": map[string]any{"ref": "old", "sha": "def456"}, "updated_at": "2024-03-01T00:00:00Z"},
			})
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	refs, err := d.ListMergeRequestRefs(context.Background(), 7, ListMergeRequestsOptions{})
	if err != nil {
		t.Fatalf("ListMergeRequestRefs: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("expected 2 refs, got %d", len(refs))
	}
	if refs[0].IID != 5 || refs[0].HeadSHA != "abc123" {
		t.Fatalf("ref 0 wrong: %+v", refs[0])
	}
	wantUpd, _ := time.Parse(time.RFC3339, "2024-03-02T00:00:00Z")
	if !refs[0].UpdatedAt.Equal(wantUpd) {
		t.Errorf("ref 0 UpdatedAt = %v, want %v", refs[0].UpdatedAt, wantUpd)
	}
	if refs[1].IID != 4 || refs[1].HeadSHA != "def456" {
		t.Fatalf("ref 1 wrong: %+v", refs[1])
	}

	limited, err := d.ListMergeRequestRefs(context.Background(), 7, ListMergeRequestsOptions{Limit: 1})
	if err != nil {
		t.Fatalf("ListMergeRequestRefs (limited): %v", err)
	}
	if len(limited) != 1 || limited[0].IID != 5 {
		t.Fatalf("Limit=1 must cap to the first row, got %+v", limited)
	}
}

// TestForgejoGetMergeRequestSummary pins the per-iid enrichment: GetPullRequest fills
// Head.Sha, additions/deletions, Conflicts=!Mergeable and State, and the D6 fold runs
// over reviews read via the raw GET helper.
func TestForgejoGetMergeRequestSummary(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/pulls/5": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 5, "title": "Add widget", "state": "open", "draft": false,
				"mergeable": false,
				"user":      map[string]any{"login": "octo"},
				"head":      map[string]any{"ref": "feature", "sha": "abc123"},
				"base":      map[string]any{"ref": "main"},
				"html_url":  "https://forgejo/acme/widgets/pulls/5",
				"additions": 12, "deletions": 3,
			})
		},
		"/repos/acme/widgets/pulls/5/reviews": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"user": map[string]any{"login": "carol"}, "state": "COMMENT", "submitted_at": "2024-01-01T00:00:00Z"},
				{"user": map[string]any{"login": "carol"}, "state": "REQUEST_CHANGES", "submitted_at": "2024-01-02T00:00:00Z"},
			})
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	got, err := d.GetMergeRequestSummary(context.Background(), 7, 5)
	if err != nil {
		t.Fatalf("GetMergeRequestSummary: %v", err)
	}
	if got.IID != 5 || got.Author != "octo" || got.HeadSHA != "abc123" || got.SourceBranch != "feature" || got.TargetBranch != "main" {
		t.Fatalf("fields wrong: %+v", got)
	}
	if got.Additions != 12 || got.Deletions != 3 {
		t.Fatalf("diff stats wrong: %+v", got)
	}
	if got.Conflicts == nil || !*got.Conflicts {
		t.Fatalf("mergeable=false must map to Conflicts=true, got %v", got.Conflicts)
	}
	if got.ReviewDecision != ReviewChangesRequested {
		t.Fatalf("carol's latest non-comment review is REQUEST_CHANGES ⇒ changes_requested, got %q", got.ReviewDecision)
	}
	if got.State != MRStateOpened {
		t.Fatalf("state=open must map to MRStateOpened, got %q", got.State)
	}
}

// TestForgejoGetMergeRequestSummaryApproved pins the approved fold and a requested
// reviewer with no decision, per iid.
func TestForgejoGetMergeRequestSummaryApproved(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/pulls/6": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 6, "title": "t", "state": "open", "mergeable": true,
				"user": map[string]any{"login": "octo"},
				"head": map[string]any{"ref": "f", "sha": "d0d0"}, "base": map[string]any{"ref": "main"}})
		},
		"/repos/acme/widgets/pulls/6/reviews": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"user": map[string]any{"login": "carol"}, "state": "APPROVED", "submitted_at": "2024-01-02T00:00:00Z"},
			})
		},
		"/repos/acme/widgets/pulls/7": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 7, "title": "t2", "state": "open", "mergeable": true,
				"user": map[string]any{"login": "octo"},
				"head": map[string]any{"ref": "g", "sha": "e1e1"}, "base": map[string]any{"ref": "main"}})
		},
		"/repos/acme/widgets/pulls/7/reviews": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"user": map[string]any{"login": "dave"}, "state": "REQUEST_REVIEW"},
			})
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	mr6, err := d.GetMergeRequestSummary(context.Background(), 7, 6)
	if err != nil {
		t.Fatalf("GetMergeRequestSummary(6): %v", err)
	}
	if mr6.ReviewDecision != ReviewApproved {
		t.Errorf("PR 6 approved, got %q", mr6.ReviewDecision)
	}

	mr7, err := d.GetMergeRequestSummary(context.Background(), 7, 7)
	if err != nil {
		t.Fatalf("GetMergeRequestSummary(7): %v", err)
	}
	if mr7.ReviewDecision != ReviewRequired {
		t.Errorf("PR 7 has only a requested reviewer ⇒ review_required, got %q", mr7.ReviewDecision)
	}
}

// forgejoReviewsDriver serves PR 5 (authored by octo) in the given lifecycle state
// with exactly these reviews.
func forgejoReviewsDriver(t *testing.T, prState string, reviews []map[string]any) Forge {
	t.Helper()
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/pulls/5": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 5, "title": "t", "state": prState, "mergeable": true,
				"user": map[string]any{"login": "octo"},
				"head": map[string]any{"ref": "f", "sha": "d0d0"}, "base": map[string]any{"ref": "main"}})
		},
		"/repos/acme/widgets/pulls/5/reviews": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(reviews)
		},
	})
	return newForgejoDriver(t, m, "forgejo-token-value-123456")
}

// TestForgejoReviewDecisionIgnoresDismissed is the regression test for dismissed
// reviews. Forgejo keeps state at APPROVED / REQUEST_CHANGES and sets only the
// separate dismissed flag, so a driver that drops the flag still counts the review.
func TestForgejoReviewDecisionIgnoresDismissed(t *testing.T) {
	review := func(login, state, day string, dismissed bool) map[string]any {
		return map[string]any{"user": map[string]any{"login": login}, "state": state,
			"dismissed": dismissed, "submitted_at": "2024-01-" + day + "T00:00:00Z"}
	}
	cases := []struct {
		name    string
		reviews []map[string]any
		want    ReviewDecision
	}{
		{"dismissed change request alone", []map[string]any{
			review("carol", "REQUEST_CHANGES", "01", true),
		}, ReviewNone},
		{"dismissed approval alone", []map[string]any{
			review("carol", "APPROVED", "01", true),
		}, ReviewNone},
		{"dismissed change request beside a live approval", []map[string]any{
			review("carol", "REQUEST_CHANGES", "01", true),
			review("dave", "APPROVED", "02", false),
		}, ReviewApproved},
		{"dismissed approval beside a requested review", []map[string]any{
			review("carol", "APPROVED", "01", true),
			review("dave", "REQUEST_REVIEW", "02", false),
		}, ReviewRequired},
		// Forgejo can supersede an older decision without flagging it dismissed, so
		// the newest decision per reviewer is picked first; a dismissed newest
		// decision leaves that reviewer with none, and the older one never resurfaces.
		{"older change request under the same reviewer's newer dismissed approval", []map[string]any{
			review("carol", "REQUEST_CHANGES", "01", false),
			review("carol", "APPROVED", "02", true),
		}, ReviewNone},
		{"older approval under the same reviewer's newer dismissed change request", []map[string]any{
			review("carol", "APPROVED", "01", false),
			review("carol", "REQUEST_CHANGES", "02", true),
		}, ReviewNone},
		{"newer live decision still wins over an older dismissed one", []map[string]any{
			review("carol", "REQUEST_CHANGES", "01", true),
			review("carol", "APPROVED", "02", false),
		}, ReviewApproved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := forgejoReviewsDriver(t, "open", tc.reviews).GetMergeRequestSummary(context.Background(), 7, 5)
			if err != nil {
				t.Fatalf("GetMergeRequestSummary: %v", err)
			}
			if got.ReviewDecision != tc.want {
				t.Errorf("ReviewDecision = %q, want %q", got.ReviewDecision, tc.want)
			}
		})
	}
}

// TestForgejoReviewDismissedOnlyTrueCounts is a compatibility control: any dismissed
// value other than true leaves the review live and never fails the summary, whose
// lifecycle state other callers depend on.
func TestForgejoReviewDismissedOnlyTrueCounts(t *testing.T) {
	for name, dismissed := range map[string]any{"false": false, "null": nil, "wrong type": "yes"} {
		t.Run(name, func(t *testing.T) {
			d := forgejoReviewsDriver(t, "closed", []map[string]any{
				{"user": map[string]any{"login": "carol"}, "state": "REQUEST_CHANGES", "dismissed": dismissed, "submitted_at": "2024-01-01T00:00:00Z"},
			})
			got, err := d.GetMergeRequestSummary(context.Background(), 7, 5)
			if err != nil {
				t.Fatalf("GetMergeRequestSummary: %v", err)
			}
			if got.State != MRStateClosed || got.ReviewDecision != ReviewChangesRequested {
				t.Errorf("State = %q, ReviewDecision = %q; want %q, %q", got.State, got.ReviewDecision, MRStateClosed, ReviewChangesRequested)
			}
		})
	}
}

// TestForgejoGetMergeRequestSummaryNotFound pins that a 404 from GetPullRequest
// surfaces as ErrMergeRequestNotFound (errors.Is-matchable), not a redacted generic
// error.
func TestForgejoGetMergeRequestSummaryNotFound(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/pulls/999": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	_, err := d.GetMergeRequestSummary(context.Background(), 7, 999)
	if err == nil {
		t.Fatal("expected an error for an absent PR")
	}
	if !errors.Is(err, ErrMergeRequestNotFound) {
		t.Fatalf("a 404 must map to ErrMergeRequestNotFound, got %v", err)
	}
}

// TestForgejoListChecks pins the merge of the sha's commit statuses and the Actions
// jobs of the runs on that sha, deduped by name.
func TestForgejoListChecks(t *testing.T) {
	const sha = "abc123"
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/runs": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("head_sha") != sha {
				t.Errorf("ListChecks must filter runs by head_sha, got %q", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "workflow_runs": []map[string]any{
				{"id": 77, "head_sha": sha, "status": "success"},
			}})
		},
		"/repos/acme/widgets/actions/runs/77/jobs": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "jobs": []map[string]any{
				{"id": 1, "name": "build", "status": "success", "html_url": "u1"},
			}})
		},
		"/repos/acme/widgets/commits/" + sha + "/statuses": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 9, "context": "CodeRabbit", "status": "failure", "description": "1 issue", "target_url": "https://cr/x"},
			})
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	checks, err := d.ListChecks(context.Background(), 7, sha)
	if err != nil {
		t.Fatalf("ListChecks: %v", err)
	}
	byName := map[string]Check{}
	for _, c := range checks {
		byName[c.Name] = c
	}
	if len(checks) != 2 {
		t.Fatalf("expected build + CodeRabbit = 2 checks, got %d: %+v", len(checks), checks)
	}
	if b := byName["build"]; b.Status != "completed" || b.Conclusion != "success" {
		t.Errorf("Actions job → check mapping wrong: %+v", b)
	}
	if cr := byName["CodeRabbit"]; cr.Source != "status" || cr.Conclusion != "failure" {
		t.Errorf("commit-status → check mapping wrong: %+v", cr)
	}
}

// TestForgejoListWorkflowRuns pins the run mapping (Path as Name, DisplayTitle as
// Title, actor).
func TestForgejoListWorkflowRuns(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/runs": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "workflow_runs": []map[string]any{
				{"id": 88, "display_title": "PRD continuation", "event": "push",
					"head_branch": "main", "head_sha": "cafe", "path": ".forgejo/workflows/ci.yml",
					"run_number": 88, "status": "running", "html_url": "https://forgejo/acme/widgets/actions/runs/88",
					"actor": map[string]any{"login": "uzi-bot"}},
			}})
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	runs, err := d.ListWorkflowRuns(context.Background(), 7, ListWorkflowRunsOptions{})
	if err != nil {
		t.Fatalf("ListWorkflowRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(runs))
	}
	r := runs[0]
	if r.ID != 88 || r.Number != 88 || r.Event != "push" || r.Branch != "main" {
		t.Fatalf("run mapping wrong: %+v", r)
	}
	if r.Name != ".forgejo/workflows/ci.yml" || r.Title != "PRD continuation" || r.Actor != "uzi-bot" {
		t.Fatalf("run name/title/actor mapping wrong: %+v", r)
	}
}

// TestForgejoListMergeRequestReviews pins the detail-view review list (D6), which
// does a real json.Unmarshal of the raw /pulls/{index}/reviews body into
// forgejoReview: a normal review carries author + raw state verbatim + submitted_at;
// a review whose `user` is null (or absent) must NOT panic and yields an empty
// author; and the state is passed through verbatim (REQUEST_CHANGES stays raw, not
// folded to the neutral CHANGES_REQUESTED the decision fold would produce), except that
// a review flagged dismissed reads DISMISSED.
func TestForgejoListMergeRequestReviews(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/pulls/5/reviews": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"user": map[string]any{"login": "carol"}, "state": "APPROVED", "submitted_at": "2024-01-01T00:00:00Z"},
				{"user": nil, "state": "REQUEST_CHANGES", "submitted_at": "2024-01-02T00:00:00Z"},
				{"state": "COMMENT", "submitted_at": "2024-01-03T00:00:00Z"},
				{"user": map[string]any{"login": "erin"}, "state": "APPROVED", "dismissed": true, "submitted_at": "2024-01-04T00:00:00Z"},
			})
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	reviews, err := d.ListMergeRequestReviews(context.Background(), 7, 5)
	if err != nil {
		t.Fatalf("ListMergeRequestReviews: %v", err)
	}
	if len(reviews) != 4 {
		t.Fatalf("expected 4 reviews, got %d: %+v", len(reviews), reviews)
	}
	if reviews[0].Author != "carol" || reviews[0].State != "APPROVED" {
		t.Errorf("review 0 author/state wrong: %+v", reviews[0])
	}
	want0, _ := time.Parse(time.RFC3339, "2024-01-01T00:00:00Z")
	if !reviews[0].SubmittedAt.Equal(want0) {
		t.Errorf("review 0 submitted_at = %v, want %v", reviews[0].SubmittedAt, want0)
	}
	// nil `user` must not panic and yields an empty author; the raw state passes
	// through verbatim (NOT folded to CHANGES_REQUESTED).
	if reviews[1].Author != "" {
		t.Errorf("review 1 has a null user ⇒ empty author, got %q", reviews[1].Author)
	}
	if reviews[1].State != "REQUEST_CHANGES" {
		t.Errorf("review 1 state must be verbatim REQUEST_CHANGES, got %q", reviews[1].State)
	}
	// A review object with no `user` key at all is the same guard.
	if reviews[2].Author != "" {
		t.Errorf("review 2 has no user ⇒ empty author, got %q", reviews[2].Author)
	}
	if reviews[2].State != "COMMENT" {
		t.Errorf("review 2 state must be verbatim COMMENT, got %q", reviews[2].State)
	}
	if reviews[3].Author != "erin" || reviews[3].State != "DISMISSED" {
		t.Errorf("review 3 is dismissed ⇒ state DISMISSED, got %+v", reviews[3])
	}
}

// TestForgejoListWorkflowRunsUnsupported pins the honest degrade path: a 404 from
// the Actions runs endpoint (feature absent on this server version) surfaces as
// ErrForgeVersionUnsupported, not a redacted generic error.
func TestForgejoListWorkflowRunsUnsupported(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/runs": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	_, err := d.ListWorkflowRuns(context.Background(), 7, ListWorkflowRunsOptions{})
	if err == nil {
		t.Fatal("expected an error for an absent Actions endpoint")
	}
	if !errors.Is(err, ErrForgeVersionUnsupported) {
		t.Fatalf("a 404 on the Actions endpoint must wrap ErrForgeVersionUnsupported, got %v", err)
	}
}

// TestForgejoGetWorkflowRun pins the single-run GET mapping (the `ci` drill-in
// header): GetRepoActionRun hits /actions/runs/{id} and maps through the same
// toForgejoWorkflowRun as the list, so the identity scalars carry through.
func TestForgejoGetWorkflowRun(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/runs/88": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 88, "display_title": "PRD continuation", "event": "push",
				"head_branch": "main", "head_sha": "cafe", "path": ".forgejo/workflows/ci.yml",
				"run_number": 88, "status": "running",
				"html_url": "https://forgejo/acme/widgets/actions/runs/88",
				"actor":    map[string]any{"login": "uzi-bot"},
			})
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	r, err := d.GetWorkflowRun(context.Background(), 7, 88)
	if err != nil {
		t.Fatalf("GetWorkflowRun: %v", err)
	}
	if r.ID != 88 || r.Number != 88 || r.Event != "push" || r.Branch != "main" || r.SHA != "cafe" {
		t.Fatalf("run mapping wrong: %+v", r)
	}
	if r.Name != ".forgejo/workflows/ci.yml" || r.Title != "PRD continuation" || r.Actor != "uzi-bot" {
		t.Fatalf("run name/title/actor mapping wrong: %+v", r)
	}
}

// TestForgejoGetWorkflowRunUnsupported pins the honest degrade path for the single
// GET: a 404 whose runs-list probe also 404s (Actions API absent on this server
// version) surfaces as ErrForgeVersionUnsupported, exactly as the list does.
func TestForgejoGetWorkflowRunUnsupported(t *testing.T) {
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/runs/88": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		},
		"/repos/acme/widgets/actions/runs": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		},
	})
	d := newForgejoDriver(t, m, "forgejo-token-value-123456")

	_, err := d.GetWorkflowRun(context.Background(), 7, 88)
	if err == nil {
		t.Fatal("expected an error for an absent Actions endpoint")
	}
	if !errors.Is(err, ErrForgeVersionUnsupported) {
		t.Fatalf("a 404 on the Actions run endpoint must wrap ErrForgeVersionUnsupported, got %v", err)
	}
}

// TestForgejoGetWorkflowRunMissingRun pins issue #1343: on an Actions-capable server
// (the runs list answers), a 404 for one run id means the run is gone, not that the
// API is absent. It must NOT wrap ErrForgeVersionUnsupported (which the handler turns
// into the "not available on this forge version" notice) and must stay redacted.
func TestForgejoGetWorkflowRunMissingRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe http.HandlerFunc
	}{
		{"runs list answers", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "workflow_runs": []any{}})
		}},
		{"runs list fails otherwise", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockForgejo(t, map[string]http.HandlerFunc{
				"/repos/acme/widgets/actions/runs/88": func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
				},
				"/repos/acme/widgets/actions/runs": tc.probe,
			})
			d := newForgejoDriver(t, m, "forgejo-token-value-123456")

			_, err := d.GetWorkflowRun(context.Background(), 7, 88)
			if err == nil {
				t.Fatal("expected an error for a missing run id")
			}
			if errors.Is(err, ErrForgeVersionUnsupported) {
				t.Fatalf("a missing run on an Actions-capable server must not claim the version degrade, got %v", err)
			}
			if !strings.Contains(err.Error(), "forgejo: get workflow run:") {
				t.Fatalf("want the plain wrapped get error, got %v", err)
			}
			if strings.Contains(err.Error(), "forgejo-token-value-123456") {
				t.Fatalf("error leaked the PAT: %v", err)
			}
		})
	}
}
