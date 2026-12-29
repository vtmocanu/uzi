package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// These tests pin how each forge's own CI state words reach a caller of
// ListChecks. The direction that matters most is an in-flight state read as
// "completed": `uzi pr checks --watch` stops once nothing is pending, so that
// mistake ends the watch while CI is still running.

const checkStateSHA = "abc123"

// checkStateRow is one raw forge state and the neutral pair a caller must see.
type checkStateRow struct {
	raw        string
	status     string
	conclusion string
}

// serveJSON returns a handler that answers every request with v.
func serveJSON(v any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// listChecksByName calls ListChecks, requires exactly want checks and indexes them.
// The count is asserted on the slice, because the index would hide a duplicate.
func listChecksByName(t *testing.T, d CodeHost, want int) map[string]Check {
	t.Helper()
	checks, err := d.ListChecks(context.Background(), 7, checkStateSHA)
	if err != nil {
		t.Fatalf("ListChecks: %v", err)
	}
	if len(checks) != want {
		t.Errorf("check count = %d, want %d: %+v", len(checks), want, checks)
	}
	byName := make(map[string]Check, len(checks))
	for _, c := range checks {
		byName[c.Name] = c
	}
	return byName
}

// assertCheckState requires a check called name with the row's neutral pair.
func assertCheckState(t *testing.T, got map[string]Check, name string, row checkStateRow) {
	t.Helper()
	c, ok := got[name]
	if !ok {
		t.Errorf("%s: check missing", name)
		return
	}
	if c.Status != row.status || c.Conclusion != row.conclusion {
		t.Errorf("%s: state = (%q, %q), want (%q, %q)",
			name, c.Status, c.Conclusion, row.status, row.conclusion)
	}
}

// assertCheckSource requires the reporting source of the check called name.
func assertCheckSource(t *testing.T, got map[string]Check, name, want string) {
	t.Helper()
	if c := got[name]; c.Source != want {
		t.Errorf("%s: source = %q, want %q", name, c.Source, want)
	}
}

// newGitLabChecksDriver serves one pipeline with the given jobs, plus the given
// commit statuses.
func newGitLabChecksDriver(t *testing.T, jobs, statuses []map[string]any) CodeHost {
	t.Helper()
	m := newMockGitLab(t, map[string]http.HandlerFunc{
		"/api/v4/projects/7/pipelines": serveJSON([]map[string]any{
			{"id": 99, "sha": checkStateSHA, "status": "running"},
		}),
		"/api/v4/projects/7/pipelines/99/jobs":                                 serveJSON(jobs),
		"/api/v4/projects/7/repository/commits/" + checkStateSHA + "/statuses": serveJSON(statuses),
	})
	return newTestDriver(t, m, "test-token")
}

// newForgejoChecksDriver serves one Actions run with the given jobs, plus the given
// commit statuses.
func newForgejoChecksDriver(t *testing.T, jobs, statuses []map[string]any) CodeHost {
	t.Helper()
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/runs": serveJSON(map[string]any{
			"total_count":   1,
			"workflow_runs": []map[string]any{{"id": 77, "head_sha": checkStateSHA}},
		}),
		"/repos/acme/widgets/actions/runs/77/jobs": serveJSON(map[string]any{
			"total_count": len(jobs), "jobs": jobs,
		}),
		"/repos/acme/widgets/commits/" + checkStateSHA + "/statuses": serveJSON(statuses),
	})
	return newForgejoDriver(t, m, "test-token")
}

// TestGitLabListChecksStates serves every state the mapper handles both as a
// pipeline job and as a commit status, since each is converted at its own call site.
// The table is the mapper's vocabulary, not a complete list of GitLab's states.
func TestGitLabListChecksStates(t *testing.T) {
	rows := []checkStateRow{
		{"created", "queued", ""},
		{"pending", "queued", ""},
		{"preparing", "queued", ""},
		{"waiting_for_resource", "queued", ""},
		{"scheduled", "queued", ""},
		{"running", "in_progress", ""},
		{"waiting_for_callback", "in_progress", ""},
		{"canceling", "in_progress", ""},
		{"success", "completed", "success"},
		{"failed", "completed", "failure"},
		{"canceled", "completed", "cancelled"},
		{"cancelled", "completed", "cancelled"},
		{"skipped", "completed", "skipped"},
		{"manual", "completed", "action_required"},
		// Not a GitLab state: an unrecognised word is passed through.
		{"invented_state", "completed", "invented_state"},
	}
	var jobs, statuses []map[string]any
	for i, row := range rows {
		jobs = append(jobs, map[string]any{"id": i + 1, "name": "job/" + row.raw, "status": row.raw})
		statuses = append(statuses, map[string]any{"id": i + 1, "name": "status/" + row.raw, "status": row.raw})
	}

	got := listChecksByName(t, newGitLabChecksDriver(t, jobs, statuses), 2*len(rows))
	for _, row := range rows {
		assertCheckState(t, got, "job/"+row.raw, row)
		assertCheckSource(t, got, "job/"+row.raw, "")
		assertCheckState(t, got, "status/"+row.raw, row)
		assertCheckSource(t, got, "status/"+row.raw, "status")
	}
}

// TestForgejoListChecksStates does the same for Forgejo, whose Actions jobs and
// commit statuses use two different vocabularies: "pending" is queued for a job and
// in progress for a commit status.
func TestForgejoListChecksStates(t *testing.T) {
	jobRows := []checkStateRow{
		{"waiting", "queued", ""},
		{"blocked", "queued", ""},
		{"queued", "queued", ""},
		{"pending", "queued", ""},
		{"running", "in_progress", ""},
		{"in_progress", "in_progress", ""},
		{"success", "completed", "success"},
		{"failure", "completed", "failure"},
		{"error", "completed", "failure"},
		{"cancelled", "completed", "cancelled"},
		{"canceled", "completed", "cancelled"},
		{"skipped", "completed", "skipped"},
		{"unknown", "completed", "neutral"},
	}
	statusRows := []checkStateRow{
		{"success", "completed", "success"},
		{"pending", "in_progress", ""},
		{"failure", "completed", "failure"},
		{"error", "completed", "failure"},
		{"warning", "completed", "action_required"},
		{"skipped", "completed", "skipped"},
		// Not a Forgejo state: an unrecognised word is passed through.
		{"invented_state", "completed", "invented_state"},
	}
	// Each status after the first is created at the moment the previous one was
	// updated, so reading the wrong timestamp yields a neighbouring row's time.
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	updatedAt := func(i int) time.Time { return base.Add(time.Duration(i+1) * time.Hour) }

	var jobs, statuses []map[string]any
	for i, row := range jobRows {
		jobs = append(jobs, map[string]any{"id": i + 1, "name": "job/" + row.raw, "status": row.raw})
	}
	for i, row := range statusRows {
		statuses = append(statuses, map[string]any{
			"id": i + 1, "context": "status/" + row.raw, "status": row.raw,
			"created_at": updatedAt(i - 1), "updated_at": updatedAt(i),
		})
	}

	got := listChecksByName(t, newForgejoChecksDriver(t, jobs, statuses), len(jobRows)+len(statusRows))
	for _, row := range jobRows {
		assertCheckState(t, got, "job/"+row.raw, row)
		assertCheckSource(t, got, "job/"+row.raw, "")
	}
	for i, row := range statusRows {
		name := "status/" + row.raw
		assertCheckState(t, got, name, row)
		assertCheckSource(t, got, name, "status")
		completedAt := got[name].CompletedAt
		if row.status == "completed" {
			if !completedAt.Equal(updatedAt(i)) {
				t.Errorf("%s: finished check CompletedAt = %v, want its update time %v", name, completedAt, updatedAt(i))
			}
		} else if !completedAt.IsZero() {
			t.Errorf("%s: unfinished check CompletedAt = %v, want zero", name, completedAt)
		}
	}
}

// TestListChecksRunningJobBeatsSameNamedStatus pins which side wins a name
// collision: a finished commit status must not hide a job that is still running.
func TestListChecksRunningJobBeatsSameNamedStatus(t *testing.T) {
	want := checkStateRow{raw: "running", status: "in_progress"}
	jobs := []map[string]any{{"id": 1, "name": "build", "status": "running"}}

	t.Run("gitlab", func(t *testing.T) {
		d := newGitLabChecksDriver(t, jobs, []map[string]any{{"id": 2, "name": "build", "status": "success"}})
		assertCheckState(t, listChecksByName(t, d, 1), "build", want)
	})
	t.Run("forgejo", func(t *testing.T) {
		d := newForgejoChecksDriver(t, jobs, []map[string]any{{"id": 2, "context": "build", "status": "success"}})
		assertCheckState(t, listChecksByName(t, d, 1), "build", want)
	})
}

// TestForgejoListChecksWithoutActionsAPI pins that a server without the Actions API
// (404 on the runs endpoint) still reports the commit's external statuses.
func TestForgejoListChecksWithoutActionsAPI(t *testing.T) {
	var runsRequested atomic.Bool
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/runs": func(w http.ResponseWriter, _ *http.Request) {
			runsRequested.Store(true)
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
		},
		"/repos/acme/widgets/commits/" + checkStateSHA + "/statuses": serveJSON([]map[string]any{
			{"id": 1, "context": "lint", "status": "success"},
			{"id": 2, "context": "review", "status": "failure"},
		}),
	})

	got := listChecksByName(t, newForgejoDriver(t, m, "test-token"), 2)
	// Fixture check only: without this request the 404 path was never exercised.
	if !runsRequested.Load() {
		t.Fatal("fixture: the Actions runs endpoint was never requested")
	}
	assertCheckState(t, got, "lint", checkStateRow{raw: "success", status: "completed", conclusion: "success"})
	assertCheckState(t, got, "review", checkStateRow{raw: "failure", status: "completed", conclusion: "failure"})
}
