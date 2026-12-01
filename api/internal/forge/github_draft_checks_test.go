package forge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const draftTestChecksPath = draftTestRepoPath + "/commits/" + draftTestHead + "/check-runs"

func draftTestCheckRun(id int, status, conclusion, associations string) string {
	return fmt.Sprintf(`{"id":%d,"head_sha":%q,"app":{"id":42},"name":" build / Linux ","status":%q,"conclusion":%s,"pull_requests":%s}`,
		id, draftTestHead, status, conclusion, associations)
}

func TestGitHubListDraftCheckRuns(t *testing.T) {
	association := func(id, number, repo int, branch string) string {
		return fmt.Sprintf(`{"id":%d,"number":%d,"head":{"ref":%q,"sha":%q,"repo":{"id":%d}},"base":{"ref":"main","sha":%q,"repo":{"id":7}}}`,
			id, number, branch, draftTestHead, repo, draftTestBase)
	}
	prs := "[" + association(109, 9, 7, draftTestSource) + "," + association(110, 10, 8, "another") + "]"
	g := draftTestDriver(t, map[string]http.HandlerFunc{
		draftTestChecksPath: func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.RawQuery != "filter=all&page=1&per_page=100" {
				t.Errorf("unexpected check request %s %s", r.Method, r.URL)
			}
			appLess := strings.Replace(draftTestCheckRun(12, "completed", `"success"`, prs), `"app":{"id":42}`, `"app":null`, 1)
			_, _ = fmt.Fprintf(w, `{"total_count":3,"check_runs":[%s,%s,%s]}`,
				draftTestCheckRun(10, "completed", `"success"`, prs),
				draftTestCheckRun(11, "in_progress", "null", "[]"), appLess)
		},
	})
	g.slugs[7] = repoSlug{owner: "old", repo: "stale"}
	repo := DraftRepository{ID: 7, Visibility: RepositoryPrivate, Path: "acme/renamed", TargetRef: "refs/heads/main"}
	got, err := g.ListDraftCheckRuns(context.Background(), repo, draftTestHead)
	want := []DraftCheckRun{
		{ID: 10, AppID: 42, HeadSHA: draftTestHead, Name: " build / Linux ", Status: "completed", Conclusion: "success",
			PullRequests: []DraftCheckPullRequest{
				{ID: 109, IID: 9, SourceRepositoryID: 7, TargetRepositoryID: 7,
					SourceRef: "refs/heads/" + draftTestSource, TargetRef: "refs/heads/main", HeadSHA: draftTestHead, BaseSHA: draftTestBase},
				{ID: 110, IID: 10, SourceRepositoryID: 8, TargetRepositoryID: 7,
					SourceRef: "refs/heads/another", TargetRef: "refs/heads/main", HeadSHA: draftTestHead, BaseSHA: draftTestBase},
			}},
		{ID: 11, AppID: 42, HeadSHA: draftTestHead, Name: " build / Linux ", Status: "in_progress", PullRequests: []DraftCheckPullRequest{}},
	}
	appLess := want[0]
	appLess.ID, appLess.AppID = 12, 0
	want = append(want, appLess)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("check runs = %+v, %v, want %+v", got, err, want)
	}
}

func TestGitHubListDraftCheckRunsPageBound(t *testing.T) {
	for _, tc := range []struct {
		name      string
		total     int
		thirdNext bool
		wantCalls int32
		wantError bool
	}{
		{name: "complete", total: 300, wantCalls: 3},
		{name: "over count limit", total: 301, wantCalls: 1, wantError: true},
		{name: "continuation at limit", total: 300, thirdNext: true, wantCalls: 3, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				draftTestChecksPath: func(w http.ResponseWriter, r *http.Request) {
					page := int(calls.Add(1))
					if r.URL.Query().Get("page") != strconv.Itoa(page) || r.URL.Query().Get("per_page") != "100" {
						t.Errorf("unexpected check request %s", r.URL)
					}
					if page < 3 || tc.thirdNext {
						// Use only the page number. Follow-up requests must stay on the verified route.
						w.Header().Set("Link", fmt.Sprintf(`<https://elsewhere.invalid/?page=%d>; rel="next"`, page+1))
					}
					rows := make([]string, 0, 100)
					for i := 1; i <= 100; i++ {
						rows = append(rows, draftTestCheckRun((page-1)*100+i, "queued", "null", "[]"))
					}
					_, _ = fmt.Fprintf(w, `{"total_count":%d,"check_runs":[%s]}`, tc.total, strings.Join(rows, ","))
				},
			})
			got, err := g.ListDraftCheckRuns(context.Background(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestHead)
			if calls.Load() != tc.wantCalls {
				t.Fatalf("requests = %d, want %d", calls.Load(), tc.wantCalls)
			}
			if tc.wantError {
				if err == nil || got != nil {
					t.Fatalf("incomplete listing returned %d runs with error %v", len(got), err)
				}
				return
			}
			if err != nil || len(got) != 300 {
				t.Fatalf("listing returned %d runs with error %v", len(got), err)
			}
			for i, run := range got {
				if run.ID != int64(i+1) {
					t.Fatalf("run at index %d has ID %d", i, run.ID)
				}
			}
		})
	}
}

func TestGitHubListDraftCheckRunsRejectsIncompleteEvidence(t *testing.T) {
	run := draftTestCheckRun(1, "completed", `"success"`, "[]")
	for _, tc := range []struct {
		name, body string
	}{
		{"missing total", `{"check_runs":[]}`},
		{"missing list", `{"total_count":0}`},
		{"truncated", `{"total_count":2,"check_runs":[` + run + `]}`},
		{"duplicate run ID", `{"total_count":2,"check_runs":[` + run + "," + run + `]}`},
		{"null run", `{"total_count":1,"check_runs":[null]}`},
		{"wrong head", draftCheckTestPayload(strings.Replace(run, draftTestHead, draftTestBase, 1))},
		{"missing app", draftCheckTestPayload(strings.Replace(run, `"app":{"id":42},`, "", 1))},
		{"missing app ID", draftCheckTestPayload(strings.Replace(run, `"app":{"id":42}`, `"app":{}`, 1))},
		{"null app ID", draftCheckTestPayload(strings.Replace(run, `"app":{"id":42}`, `"app":{"id":null}`, 1))},
		{"missing name", draftCheckTestPayload(strings.Replace(run, `"name":" build / Linux ",`, "", 1))},
		{"missing status", draftCheckTestPayload(strings.Replace(run, `"status":"completed",`, "", 1))},
		{"missing conclusion", draftCheckTestPayload(strings.Replace(run, `"conclusion":"success",`, "", 1))},
		{"missing associations", draftCheckTestPayload(strings.Replace(run, `,"pull_requests":[]`, "", 1))},
		{"incomplete association", draftCheckTestPayload(strings.Replace(run, "[]", `[{"id":109,"number":9}]`, 1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				draftTestChecksPath: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, tc.body)
				},
			})
			got, err := g.ListDraftCheckRuns(context.Background(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestHead)
			if !errors.Is(err, ErrDraftEvidence) || got != nil {
				t.Fatalf("incomplete listing returned %+v with error %v", got, err)
			}
		})
	}
}

func draftCheckTestPayload(run string) string {
	return `{"total_count":1,"check_runs":[` + run + `]}`
}

func TestGitHubListDraftCheckRunsEmptyAndNotFound(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			g := draftTestDriver(t, map[string]http.HandlerFunc{
				draftTestChecksPath: func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"total_count":0,"check_runs":[]}`)
				},
			})
			got, err := g.ListDraftCheckRuns(context.Background(), DraftRepository{ID: 7, Visibility: RepositoryPrivate}, draftTestHead)
			if len(got) != 0 || (err == nil) != (status == http.StatusOK) {
				t.Fatalf("status %d returned %+v with error %v", status, got, err)
			}
		})
	}
}
