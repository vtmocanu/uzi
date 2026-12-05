package issuetracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/asanatest"
)

func asanaWrites(s *asanatest.Server) []string {
	var writes []string
	for _, r := range s.Requests() {
		if r.Method != http.MethodGet {
			writes = append(writes, r.Method+" "+strings.TrimPrefix(r.Path, asanaAPIPath))
		}
	}
	return writes
}

func TestAsanaMoveAndReopenMultiHomedTask(t *testing.T) {
	f := newAsanaFix(t)
	other := f.srv.AddProject(f.srv.WorkspaceGID, "Second")
	section := f.srv.AddSection(other, "Doing")
	gid := f.srv.AddTask(asanatest.TaskSpec{Name: "Shared", Workspace: f.srv.WorkspaceGID, Tags: []string{f.tag}, Completed: true,
		Placements: []asanatest.Placement{{Project: other, Section: section}, {Project: f.project, Section: f.todo}}})
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	move := forge.ColumnMove{Column: "active"}
	if err := f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, move); !errors.Is(err, ErrIssueResolved) || len(asanaWrites(f.srv)) != 0 {
		t.Fatalf("ordinary move of a completed task: %v, writes %v", err, asanaWrites(f.srv))
	}
	move.Reopen = true
	if err := f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, move); err != nil {
		t.Fatal(err)
	}
	issue, err := f.drv.GetIssue(t.Context(), asanaForgeID, iid)
	if err != nil || issue.State != string(forge.StateOpened) || f.srv.TaskSection(gid, f.project) != f.doing || f.srv.TaskSection(gid, other) != section {
		t.Fatalf("after reopening: issue %+v, sections %q/%q, err %v", issue, f.srv.TaskSection(gid, f.project), f.srv.TaskSection(gid, other), err)
	}
	f.srv.SetTaskSubtype(gid, "approval")
	f.srv.ResetRequests()
	err = f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{})
	if err != nil || f.srv.TaskSection(gid, f.project) != f.todo || !slices.Equal(asanaWrites(f.srv), []string{"POST /sections/" + f.todo + "/addTask"}) {
		t.Fatalf("ordinary move of open Approval task: %v, writes %v", err, asanaWrites(f.srv))
	}
}

func TestAsanaCompletionChecksTaskSubtype(t *testing.T) {
	for _, tc := range []struct {
		name, subtype, wantRemedy string
	}{
		{"ordinary", "default_task", ""},
		{"approval", "approval", "Approval"},
		{"missing subtype", "", "task type"},
	} {
		for _, state := range []forge.IssueState{forge.StateClosed, forge.StateOpened} {
			t.Run(tc.name+"/"+string(state), func(t *testing.T) {
				f := newAsanaFix(t)
				gid := f.task("card")
				if tc.subtype != "default_task" {
					f.srv.SetTaskSubtype(gid, tc.subtype)
				}
				initial := forge.StateOpened
				wantWrites := []string{"PUT /tasks/" + gid}
				if state == forge.StateOpened {
					f.srv.SetCompleted(gid, true)
					f.srv.MoveToSection(gid, f.doing)
					initial = forge.StateClosed
					wantWrites = []string{"POST /sections/" + f.todo + "/addTask", "PUT /tasks/" + gid}
				}
				iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
				err := f.drv.SetIssueState(t.Context(), asanaForgeID, iid, state)
				wantState := state
				if tc.wantRemedy != "" {
					if !errors.Is(err, ErrStateNotAllowed) || !strings.Contains(RemedyOf(err), tc.wantRemedy) {
						t.Errorf("refusal = %v, remedy = %q", err, RemedyOf(err))
					}
					wantWrites, wantState = nil, initial
				} else if err != nil {
					t.Fatal(err)
				}
				if got := asanaWrites(f.srv); !slices.Equal(got, wantWrites) {
					t.Errorf("writes = %v, want %v", got, wantWrites)
				}
				issue, err := f.drv.GetIssue(t.Context(), asanaForgeID, iid)
				if err != nil || issue.State != string(wantState) {
					t.Errorf("state = %q, want %q, err = %v", issue.State, wantState, err)
				}
			})
		}
	}
}

func TestAsanaCompletionRechecksAfterRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name, throttleMethod string
		reopen, moveSection  bool
	}{
		{"approval before close retry", http.MethodPut, false, false},
		{"approval before placement retry", http.MethodPost, true, false},
		{"approval before reopen retry", http.MethodPut, true, false},
		{"section changed before reopen retry", http.MethodPut, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAsanaFix(t)
			gid := f.task("card")
			f.srv.SetCompleted(gid, tc.reopen)
			iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
			base := f.srv.Client().Transport
			throttled := false
			f.drv.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if !throttled && r.Method == tc.throttleMethod {
					f.srv.Throttle(1, "1")
					throttled = true
				}
				return base.RoundTrip(r)
			})
			f.drv.sleep = func(_ context.Context, wait time.Duration) error {
				if wait != time.Second {
					t.Fatalf("Retry-After wait = %v", wait)
				}
				if tc.moveSection {
					if got := f.srv.TaskSection(gid, f.project); got != f.doing {
						t.Fatalf("section before concurrent move = %q, want %q", got, f.doing)
					}
					f.srv.MoveToSection(gid, f.todo)
				} else {
					f.srv.SetTaskSubtype(gid, "approval")
				}
				return nil
			}
			var err error
			wantState := forge.StateOpened
			wantWrites := []string{"PUT /tasks/" + gid}
			if tc.reopen {
				err = f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{Column: "active", Reopen: true})
				wantState = forge.StateClosed
				wantWrites = []string{"POST /sections/" + f.doing + "/addTask"}
				if tc.throttleMethod == http.MethodPut {
					wantWrites = append(wantWrites, "PUT /tasks/"+gid)
				}
			} else {
				err = f.drv.SetIssueState(t.Context(), asanaForgeID, iid, forge.StateClosed)
			}
			wantRemedy := "Approval"
			if tc.moveSection {
				wantRemedy = "section"
			}
			if !errors.Is(err, ErrStateNotAllowed) || !strings.Contains(RemedyOf(err), wantRemedy) {
				t.Errorf("after Retry-After: err = %v, remedy = %q", err, RemedyOf(err))
			}
			if got := asanaWrites(f.srv); !slices.Equal(got, wantWrites) {
				t.Errorf("writes = %v, want %v", got, wantWrites)
			}
			issue, err := f.drv.GetIssue(t.Context(), asanaForgeID, iid)
			if err != nil || issue.State != string(wantState) {
				t.Errorf("state = %q, want %q, err = %v", issue.State, wantState, err)
			}
		})
	}
}

func TestAsanaReopenRequiresSectionBeforeFirstPUT(t *testing.T) {
	f := newAsanaFix(t)
	gid := f.task("card")
	f.srv.SetCompleted(gid, true)
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	base := f.srv.Client().Transport
	f.drv.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if err == nil && r.Method == http.MethodPost {
			// Placement succeeded but the following read lacks the section.
			f.srv.Override("/tasks/"+gid, fmt.Sprintf(`{"data":{"gid":%q,"workspace":{"gid":%q},"resource_subtype":"default_task","memberships":[{"project":{"gid":%q}}]}}`, gid, f.srv.WorkspaceGID, f.project))
		}
		return resp, err
	})
	err := f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{Column: "active", Reopen: true})
	if !errors.Is(err, ErrStateNotAllowed) || !slices.Equal(asanaWrites(f.srv), []string{"POST /sections/" + f.doing + "/addTask"}) {
		t.Fatalf("reopen without a section: %v, writes %v", err, asanaWrites(f.srv))
	}
}

func TestAsanaStateWriteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*asanaFix)
		close bool
		want  error
	}{
		{"unmapped column", func(f *asanaFix) { delete(f.drv.columnStates, "active") }, false, ErrColumnNotMapped},
		{"unset open", func(f *asanaFix) { f.drv.openState = "" }, false, ErrStateMappingUnset},
		{"unset closed", func(f *asanaFix) { f.drv.closedState = "" }, true, ErrStateMappingUnset},
		{"invalid closed", func(f *asanaFix) { f.drv.closedState = "Doing" }, true, ErrStateNotAllowed},
		{"missing section", func(f *asanaFix) { f.drv.columnStates["active"] = "Removed" }, false, ErrStateNotAllowed},
		{"synthetic target", func(f *asanaFix) { f.drv.columnStates["active"] = "Completed" }, false, ErrStateNotAllowed},
		{"duplicate sections", func(f *asanaFix) { f.srv.AddSection(f.project, "Doing") }, false, ErrStateNamesAmbiguous},
		{"reserved section", func(f *asanaFix) { f.srv.AddSection(f.project, "Completed") }, true, ErrStateNamesAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAsanaFix(t)
			f.task("kept")
			iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
			tc.setup(f)
			var err error
			if tc.close {
				err = f.drv.SetIssueState(t.Context(), asanaForgeID, iid, forge.StateClosed)
			} else {
				column := "active"
				if tc.want == ErrStateMappingUnset {
					column = ""
				}
				err = f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{Column: column, Reopen: true})
			}
			if !errors.Is(err, tc.want) || len(asanaWrites(f.srv)) != 0 {
				t.Fatalf("err %v, want %v with no writes, got %v", err, tc.want, asanaWrites(f.srv))
			}
		})
	}
}

func TestAsanaTaskWriteGuards(t *testing.T) {
	f := newAsanaFix(t)
	gid := f.srv.AddTask(asanatest.TaskSpec{Name: "Foreign", Workspace: f.srv.AddWorkspace("Other"), Placements: []asanatest.Placement{{Project: f.project, Section: f.todo}}})
	refs, err := f.refs.Numbers(t.Context(), []string{gid})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for name, write := range map[string]func(int64) error{
		"close": func(iid int64) error { return f.drv.SetIssueState(ctx, asanaForgeID, iid, forge.StateClosed) },
		"move": func(iid int64) error {
			return f.drv.MoveToColumn(ctx, asanaForgeID, iid, forge.ColumnMove{Column: "active", Reopen: true})
		},
		"labels":      func(iid int64) error { return f.drv.UpdateIssueLabels(ctx, asanaForgeID, iid, []string{"new"}, nil) },
		"description": func(iid int64) error { return f.drv.UpdateIssueDescription(ctx, asanaForgeID, iid, "x") },
		"note":        func(iid int64) error { _, err := f.drv.CreateIssueNote(ctx, asanaForgeID, iid, "x"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			var missing *forge.IssueNotFoundError
			f.srv.ResetRequests()
			if err := write(99); !errors.As(err, &missing) || len(f.srv.Requests()) != 0 {
				t.Fatalf("unknown number: %v, requests %v", err, f.srv.Requests())
			}
			if err := write(refs[gid]); !errors.Is(err, ErrWorkspaceMismatch) || !errors.As(err, &missing) || len(asanaWrites(f.srv)) != 0 {
				t.Fatalf("foreign task: %v, writes %v", err, asanaWrites(f.srv))
			}
		})
	}
}

func TestAsanaCreatePlacesAndNumbersInOneWrite(t *testing.T) {
	f := newAsanaFix(t)
	f.srv.AddTag(f.srv.WorkspaceGID, "uzi") // eligibility is addressed by its bound gid
	issue, err := f.drv.CreateIssue(t.Context(), asanaForgeID, "Created", "plain text", []string{"uzi", "new", "new"})
	if err != nil {
		t.Fatal(err)
	}
	writes := asanaWrites(f.srv)
	if !slices.Equal(writes, []string{"POST /tags", "POST /tasks"}) {
		t.Fatalf("writes = %v", writes)
	}
	gid, err := f.refs.External(t.Context(), issue.IID)
	if err != nil || f.srv.TaskSection(gid, f.project) != f.todo {
		t.Fatalf("created with number %d, gid %q, err %v, wrong section", issue.IID, gid, err)
	}
	listed, err := f.drv.ListIssues(t.Context(), asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi", "new"}})
	if err != nil || len(listed) != 1 || listed[0].IID != issue.IID {
		t.Fatalf("created labels and number: %+v, %v", listed, err)
	}
}

type failingAsanaRefs struct {
	TaskRefs
	err error
}

func (r failingAsanaRefs) Numbers(context.Context, []string) (map[string]int64, error) {
	return nil, r.err
}

func TestAsanaCreateAllocationFailureLeavesOneTaskForIntake(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"store error", errors.New("allocation failed"), "allocation failed"},
		{"missing number", nil, "not given a number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAsanaFix(t)
			f.drv.refs = failingAsanaRefs{f.refs, tc.err}
			issue, err := f.drv.CreateIssue(t.Context(), asanaForgeID, "Created", "", []string{"uzi"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || issue.IID != 0 {
				t.Fatalf("allocation: %+v, %v", issue, err)
			}
			f.drv.refs = f.refs
			listed := asanaList2(t, f, forge.ListIssuesOptions{})
			if len(listed) != 1 || listed[0].Issue.IID != 1 || listed[0].Issue.Title != "Created" {
				t.Fatalf("next intake: %+v", listed)
			}
		})
	}
}

func TestAsanaInvalidTagRefusedBeforeWrites(t *testing.T) {
	f := newAsanaFix(t)
	f.task("card")
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	const invalid = "bad}name"
	if err := f.drv.EnsureLabels(t.Context(), asanaForgeID, []forge.Label{{Name: "fresh"}, {Name: invalid}}); !errors.Is(err, ErrInvalidLabelName) {
		t.Errorf("ensure: %v", err)
	}
	if _, err := f.drv.CreateIssue(t.Context(), asanaForgeID, "title", "", []string{"fresh", invalid}); !errors.Is(err, ErrInvalidLabelName) {
		t.Errorf("create: %v", err)
	}
	if err := f.drv.UpdateIssueLabels(t.Context(), asanaForgeID, iid, []string{"fresh"}, []string{invalid}); !errors.Is(err, ErrInvalidLabelName) {
		t.Errorf("update: %v", err)
	}
	if got := asanaWrites(f.srv); len(got) != 0 {
		t.Errorf("writes %v", got)
	}
}

// Read the created task's tag by gid because either twin has the same display name.
func createAsanaTaskWithTwin(t *testing.T, f *asanaFix) string {
	t.Helper()
	issue, err := f.drv.CreateIssue(t.Context(), asanaForgeID, "card", "", []string{"twin"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := f.drv.resolveTask(t.Context(), asanaForgeID, issue.IID, taskFields)
	if err != nil || len(task.Tags) != 1 {
		t.Fatalf("created task tags = %v, err = %v", task.Tags, err)
	}
	return task.Tags[0].GID
}

func TestAsanaWriteUsesStableWorkspaceTag(t *testing.T) {
	f := newAsanaFix(t)
	ws := f.srv.WorkspaceGID
	first := f.srv.AddTag(ws, "twin")
	second := f.srv.AddTag(ws, "twin")
	for _, gid := range []string{second, "1000"} {
		f.srv.Override("/tags", fmt.Sprintf(`{"data":[{"gid":%q,"name":"twin","workspace":{"gid":%q}},{"gid":%q,"name":"twin","workspace":{"gid":%q}}]}`, gid, ws, first, ws))
		if got := createAsanaTaskWithTwin(t, f); got != first {
			t.Errorf("tags %s and %s: attached %s, want %s", gid, first, got, first)
		}
	}
}

func TestAsanaCreateUsesReturnedTagWithoutRelisting(t *testing.T) {
	f := newAsanaFix(t)
	var competing string
	base := f.srv.Client().Transport
	f.drv.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Path == asanaAPIPath+"/tags" {
			competing = f.srv.AddTag(f.srv.WorkspaceGID, "twin")
		}
		return base.RoundTrip(r)
	})
	attached := createAsanaTaskWithTwin(t, f)
	var tagCalls []string
	for _, r := range f.srv.Requests() {
		if r.Path == asanaAPIPath+"/tags" {
			tagCalls = append(tagCalls, r.Method)
		}
	}
	if attached == competing || !slices.Equal(tagCalls, []string{"GET", "POST"}) {
		t.Errorf("attached %q, competing tag %q, workspace tag calls %v", attached, competing, tagCalls)
	}
}

func TestAsanaAddAlreadyAttachedTwin(t *testing.T) {
	f := newAsanaFix(t)
	f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	other := f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	f.task("card", other)
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	if err := f.drv.EnsureLabels(t.Context(), asanaForgeID, []forge.Label{{Name: "twin"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.drv.UpdateIssueLabels(t.Context(), asanaForgeID, iid, []string{"twin"}, nil); err != nil {
		t.Fatal(err)
	}
	if writes := asanaWrites(f.srv); len(writes) != 0 {
		t.Errorf("ensuring and adding an existing label wrote %v", writes)
	}
}

func TestAsanaRemoveAttachedTwins(t *testing.T) {
	for _, both := range []bool{false, true} {
		t.Run(fmt.Sprintf("both=%t", both), func(t *testing.T) {
			f := newAsanaFix(t)
			// The bound tag's live name is also "uzi". Removing the ordinary
			// label must leave that gid attached under its stored name.
			opts := f.opts()
			opts.EligibilityTag.Name = "stored"
			f.drv = f.build(t, opts)
			first := f.srv.AddTag(f.srv.WorkspaceGID, "uzi")
			other := f.srv.AddTag(f.srv.WorkspaceGID, "uzi")
			gid := f.task("card", other)
			if both {
				f.srv.AddTagTo(gid, first)
			}
			iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
			if err := f.drv.UpdateIssueLabels(t.Context(), asanaForgeID, iid, nil, []string{"uzi"}); err != nil {
				t.Fatal(err)
			}
			issue, err := f.drv.GetIssue(t.Context(), asanaForgeID, iid)
			if err != nil || !slices.Equal(issue.Labels, []string{"stored"}) {
				t.Fatalf("after removal: labels %v, err %v", issue.Labels, err)
			}
		})
	}
}

func TestAsanaRemoveRequiresTaskTagDetails(t *testing.T) {
	for _, tags := range []string{"null", `[{"name":"twin","gid":"/"}]`, `[{"gid":"110"}]`} {
		f := newAsanaFix(t)
		gid := f.task("card")
		iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
		f.srv.Override("/tasks/"+gid, fmt.Sprintf(`{"data":{"gid":%q,"workspace":{"gid":%q},"memberships":[{"project":{"gid":%q}}],"tags":%s}}`, gid, f.srv.WorkspaceGID, f.project, tags))
		if err := f.drv.UpdateIssueLabels(t.Context(), asanaForgeID, iid, nil, []string{"twin"}); err == nil || len(asanaWrites(f.srv)) != 0 {
			t.Errorf("incomplete task tags %s: err %v, writes %v", tags, err, asanaWrites(f.srv))
		}
	}
}

func TestAsanaRemoveReportsFailureOnSecondTwin(t *testing.T) {
	f := newAsanaFix(t)
	first := f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	other := f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	f.task("card", first, other)
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	base := f.srv.Client().Transport
	f.drv.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if strings.HasSuffix(r.URL.Path, "/removeTag") {
			f.srv.OverrideStatus("/removeTag", http.StatusForbidden, `{"errors":[{"message":"removal refused"}]}`)
		}
		return resp, err
	})
	err := f.drv.UpdateIssueLabels(t.Context(), asanaForgeID, iid, nil, []string{"twin"})
	if err == nil || !strings.Contains(err.Error(), "removal refused") || len(asanaWrites(f.srv)) != 2 {
		t.Fatalf("second removal: err %v, writes %v", err, asanaWrites(f.srv))
	}
}

func TestAsanaWriteRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name, after string
		timeout     time.Duration
		ok          bool
	}{
		{"retry", "1", time.Minute, true}, {"past cap", "30", time.Minute, false}, {"past deadline", "5", time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAsanaFix(t)
			f.task("card")
			iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
			base := f.srv.Client().Transport
			first := true
			f.drv.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && first {
					f.srv.Throttle(1, tc.after)
					first = false
				}
				return base.RoundTrip(r)
			})
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			note, err := f.drv.CreateIssueNote(ctx, asanaForgeID, iid, "one story")
			if tc.ok {
				if err != nil || note.Body != "one story" || !slices.Equal(f.sleeps, []time.Duration{time.Second}) {
					t.Fatalf("retry: %+v, %v; sleeps %v", note, err, f.sleeps)
				}
				notes, err := f.drv.ListIssueComments(ctx, asanaForgeID, iid)
				if err != nil || len(notes) != 1 {
					t.Fatalf("after retry: %+v, %v", notes, err)
				}
			} else if forge.Class(err) != forge.ErrorClassRateLimited || len(f.sleeps) != 0 || len(asanaWrites(f.srv)) != 1 {
				t.Fatalf("expected one rate-limited write: %v, sleeps %v, writes %v", err, f.sleeps, asanaWrites(f.srv))
			}
		})
	}
}

func TestAsanaCreateChecksPlacementBeforeNumbering(t *testing.T) {
	for _, tc := range []struct{ name, workspace, project, section string }{
		{"wrong workspace", "elsewhere", "", ""}, {"wrong project", "", "elsewhere", ""}, {"wrong section", "", "", "elsewhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAsanaFix(t)
			ws, p, sec := f.srv.WorkspaceGID, f.project, f.todo
			if tc.workspace != "" {
				ws = tc.workspace
			}
			if tc.project != "" {
				p = tc.project
			}
			if tc.section != "" {
				sec = tc.section
			}
			f.srv.Override("/tasks", fmt.Sprintf(`{"data":{"gid":"999","workspace":{"gid":%q},"memberships":[{"project":{"gid":%q},"section":{"gid":%q}}]}}`, ws, p, sec))
			_, err := f.drv.CreateIssue(t.Context(), asanaForgeID, "x", "", nil)
			refs, lookupErr := f.refs.Lookup(t.Context(), []string{"999"})
			if err == nil || lookupErr != nil || len(refs) != 0 {
				t.Fatalf("create err %v, allocated %v, lookup err %v", err, refs, lookupErr)
			}
		})
	}
}

func TestAsanaReopenPlacementFailureLeavesTaskCompleted(t *testing.T) {
	f := newAsanaFix(t)
	gid := f.task("card")
	f.srv.SetCompleted(gid, true)
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	f.srv.OverrideStatus("/addTask", http.StatusServiceUnavailable, `{"errors":[{"message":"unavailable"}]}`)
	err := f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{Column: "active", Reopen: true})
	if err == nil || !slices.Equal(asanaWrites(f.srv), []string{"POST /sections/" + f.doing + "/addTask"}) {
		t.Fatalf("move: %v, writes %v", err, asanaWrites(f.srv))
	}
	got, err := f.drv.GetIssue(t.Context(), asanaForgeID, iid)
	if err != nil || got.State != string(forge.StateClosed) {
		t.Fatalf("after failed placement: %+v, %v", got, err)
	}
}

func TestAsanaSubsequentWriteRechecksMembership(t *testing.T) {
	for _, op := range []string{"reopen", "labels"} {
		t.Run(op, func(t *testing.T) {
			f := newAsanaFix(t)
			old := f.srv.AddTag(f.srv.WorkspaceGID, "old")
			f.srv.AddTag(f.srv.WorkspaceGID, "new")
			gid := f.task("card", old)
			f.srv.SetCompleted(gid, true)
			iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
			base := f.srv.Client().Transport
			f.drv.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(r)
				if err == nil && r.Method == http.MethodPost {
					f.srv.RemoveFromProject(gid, f.project)
				}
				return resp, err
			})
			var err error
			if op == "reopen" {
				err = f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{Column: "active", Reopen: true})
			} else {
				err = f.drv.UpdateIssueLabels(t.Context(), asanaForgeID, iid, []string{"new"}, []string{"old"})
			}
			var missing *forge.IssueNotFoundError
			if !errors.As(err, &missing) || len(asanaWrites(f.srv)) != 1 {
				t.Fatalf("after task left project: %v, writes %v", err, asanaWrites(f.srv))
			}
		})
	}
}

func TestAsanaMoveRequiresCompletionState(t *testing.T) {
	f := newAsanaFix(t)
	gid := f.task("card")
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	f.srv.Override("/tasks/"+gid, fmt.Sprintf(`{"data":{"gid":%q,"workspace":{"gid":%q},"memberships":[{"project":{"gid":%q}}]}}`, gid, f.srv.WorkspaceGID, f.project))
	if err := f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{Column: "active"}); err == nil || len(asanaWrites(f.srv)) != 0 {
		t.Fatalf("move without completion state: %v, writes %v", err, asanaWrites(f.srv))
	}
}

func TestAsanaCreatedTagMustMatchRequest(t *testing.T) {
	for _, response := range []string{
		`{"gid":"ok","name":"new","workspace":{"gid":"other"}}`,
		`{"gid":"../x","name":"new","workspace":{"gid":"%s"}}`,
		`{"gid":"ok","name":"wrong","workspace":{"gid":"%s"}}`,
		`{"gid":"ELIG","name":"new","workspace":{"gid":"%s"}}`,
	} {
		f := newAsanaFix(t)
		f.task("card")
		iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
		base := f.srv.Client().Transport
		f.drv.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tags") {
				raw := strings.NewReplacer("%s", f.srv.WorkspaceGID, "ELIG", f.tag).Replace(response)
				f.srv.Override("/tags", `{"data":`+raw+`}`)
			}
			return base.RoundTrip(r)
		})
		err := f.drv.UpdateIssueLabels(t.Context(), asanaForgeID, iid, []string{"new"}, nil)
		requests := f.srv.Requests()
		if err == nil || !slices.Equal(asanaWrites(f.srv), []string{"POST /tags"}) || requests[len(requests)-1].Method != http.MethodPost {
			t.Errorf("tag response %s: %v, requests %v", response, err, requests)
		}
	}
}

func TestAsanaCreateNoteRequiresAComment(t *testing.T) {
	f := newAsanaFix(t)
	f.task("card")
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	for _, body := range []string{`{"data":{"gid":"s","resource_subtype":"added_to_tag"}}`, `{"data":{"resource_subtype":"comment_added"}}`} {
		f.srv.Override("/stories", body)
		if _, err := f.drv.CreateIssueNote(t.Context(), asanaForgeID, iid, "text"); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestAsanaRefusedWriteRechecksTaskAfterRetryAfter(t *testing.T) {
	for _, op := range []string{"note", "close", "label", "move"} {
		t.Run(op, func(t *testing.T) {
			f := newAsanaFix(t)
			gid := f.task("card")
			iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
			base := f.srv.Client().Transport
			first := true
			f.drv.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet && first {
					f.srv.Throttle(1, "1")
					first = false
				}
				return base.RoundTrip(r)
			})
			f.drv.sleep = func(context.Context, time.Duration) error {
				if op == "move" {
					f.srv.SetCompleted(gid, true)
				} else {
					f.srv.RemoveFromProject(gid, f.project)
				}
				return nil
			}
			var err error
			switch op {
			case "note":
				_, err = f.drv.CreateIssueNote(t.Context(), asanaForgeID, iid, "text")
			case "close":
				err = f.drv.SetIssueState(t.Context(), asanaForgeID, iid, forge.StateClosed)
			case "label":
				err = f.drv.UpdateIssueLabels(t.Context(), asanaForgeID, iid, nil, []string{"uzi"})
			case "move":
				err = f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{Column: "active"})
			}
			var missing *forge.IssueNotFoundError
			if op == "move" && !errors.Is(err, ErrIssueResolved) || op != "move" && !errors.As(err, &missing) || len(asanaWrites(f.srv)) != 1 {
				t.Errorf("after Retry-After: %v, writes %v; only the rejected request was allowed", err, asanaWrites(f.srv))
			}
		})
	}
}

func TestAsanaRefusesUnknownState(t *testing.T) {
	f := newAsanaFix(t)
	f.task("card")
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	if err := f.drv.SetIssueState(t.Context(), asanaForgeID, iid, forge.StateAll); err == nil || len(asanaWrites(f.srv)) != 0 {
		t.Fatalf("setting an unknown state: %v, writes %v", err, asanaWrites(f.srv))
	}
}

// A renamed eligibility tag is still addressed only by gid. An ordinary tag
// sharing its live name remains addressable, so ListLabels should offer it.
func TestAsanaListLabelsCountsOnlyOrdinaryTagsByName(t *testing.T) {
	f := newAsanaFix(t)
	opts := f.opts()
	opts.EligibilityTag.Name = "stored"
	f.drv = f.build(t, opts)
	f.srv.AddTag(f.srv.WorkspaceGID, "uzi")
	labels, err := f.drv.ListLabels(t.Context(), asanaForgeID)
	if err != nil || !slices.Equal(labels, []forge.Label{{Name: "stored"}, {Name: "uzi"}}) {
		t.Fatalf("usable labels: %v, %v", labels, err)
	}
}

func TestAsanaCreateRejectsAnotherProjectInLookup(t *testing.T) {
	f := newAsanaFix(t)
	f.srv.Override("/projects/"+f.project, fmt.Sprintf(`{"data":{"gid":"other","workspace":{"gid":%q}}}`, f.srv.WorkspaceGID))
	_, err := f.drv.CreateIssue(t.Context(), asanaForgeID, "card", "", []string{"new"})
	if err == nil || len(asanaWrites(f.srv)) != 0 {
		t.Fatalf("wrong project: %v, writes %v", err, asanaWrites(f.srv))
	}
}

func TestAsanaGoneTaskPrecedesStateMappingRefusals(t *testing.T) {
	f := newAsanaFix(t)
	gid := f.task("gone")
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	f.srv.RemoveFromProject(gid, f.project)
	f.drv.closedState = ""
	f.srv.ResetRequests()
	for _, err := range []error{
		f.drv.MoveToColumn(t.Context(), asanaForgeID, iid, forge.ColumnMove{Column: "unmapped"}),
		f.drv.SetIssueState(t.Context(), asanaForgeID, iid, forge.StateClosed),
	} {
		var missing *forge.IssueNotFoundError
		if !errors.As(err, &missing) {
			t.Errorf("removed task: %v, want issue-not-found", err)
		}
	}
	for _, r := range f.srv.Requests() {
		if r.Method != http.MethodGet || r.Path != asanaAPIPath+"/tasks/"+gid {
			t.Errorf("unexpected request: %v", r)
		}
	}
}
