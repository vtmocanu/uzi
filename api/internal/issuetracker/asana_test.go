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
	"github.com/vtmocanu/uzi/api/internal/issuesource"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/asanatest"
)

// asanaFix is a fake workspace with one project of two sections, an eligibility tag, and a
// driver bound to them.
type asanaFix struct {
	srv     *asanatest.Server
	refs    TaskRefs
	project string
	todo    string
	doing   string
	tag     string
	drv     *asana
	sleeps  []time.Duration
}

const asanaForgeID = 7

func (f *asanaFix) opts() Options {
	return Options{
		BaseURL:        f.srv.URL,
		Token:          f.srv.Token,
		Workspace:      f.srv.WorkspaceGID,
		Project:        ProjectRef{ID: f.project, ShortName: "ATLAS"},
		ProjectID:      asanaForgeID,
		EligibilityTag: TagRef{ID: f.tag, Name: "uzi"},
		TaskRefs:       f.refs,
		OpenState:      "To do",
		ClosedState:    "Completed",
		ColumnStates:   map[string]string{"active": "Doing"},
	}
}

func (f *asanaFix) build(t *testing.T, o Options) *asana {
	t.Helper()
	d, err := buildAsana(o, f.srv.Client().Transport, func(_ context.Context, d time.Duration) error {
		f.sleeps = append(f.sleeps, d)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func newAsanaFix(t *testing.T) *asanaFix {
	t.Helper()
	srv := asanatest.NewServer(t)
	f := &asanaFix{srv: srv, refs: NewMemoryTaskRefs()}
	f.project = srv.AddProject(srv.WorkspaceGID, "Atlas Platform")
	f.todo = srv.AddSection(f.project, "To do")
	f.doing = srv.AddSection(f.project, "Doing")
	f.tag = srv.AddTag(srv.WorkspaceGID, "uzi")
	f.drv = f.build(t, f.opts())
	return f
}

// task adds a task of the bound project's To do section carrying the eligibility tag.
func (f *asanaFix) task(name string, extra ...string) string {
	return f.srv.AddTask(asanatest.TaskSpec{
		Name: name, Notes: name + " body", Workspace: f.srv.WorkspaceGID, CreatedBy: f.srv.UserGID,
		Tags: append([]string{f.tag}, extra...), Placements: []asanatest.Placement{{Project: f.project, Section: f.todo}},
	})
}

func asanaList2(t *testing.T, f *asanaFix, opts forge.ListIssuesOptions) []issuesource.StatedIssue {
	t.Helper()
	got, err := f.drv.ListIssuesWithState(context.Background(), asanaForgeID, opts)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAsanaShortName(t *testing.T) {
	for name, want := range map[string]string{
		"Atlas Platform":            "ATLASPLATF",
		"web 2.0":                   "WEB20",
		"42 things":                 "THINGS",
		"7":                         "TASK",
		"":                          "TASK",
		"Zażółć gęślą":              "ZAGL",
		"abc-def_ghi":               "ABCDEFGHI",
		"Q3 planning":               "Q3PLANNING",
		"averyveryverylongprojname": "AVERYVERYV",
	} {
		if got := asanaShortName(name); got != want {
			t.Errorf("asanaShortName(%q) = %q, want %q", name, got, want)
		}
		if got := asanaShortName(name); !shortNameRE.MatchString(got) || len(got) > 10 {
			t.Errorf("asanaShortName(%q) = %q is not a valid short name", name, got)
		}
	}
}

func TestAsanaVerifyTokenWorkspaceChoice(t *testing.T) {
	ctx := context.Background()
	srv := asanatest.NewServer(t)
	unbound := func(ws string) *asana {
		d, err := buildAsana(Options{BaseURL: srv.URL, Token: srv.Token, Workspace: ws}, srv.Client().Transport, nil)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	// One workspace: bound without being named.
	acc, err := unbound("").VerifyToken(ctx)
	if err != nil || acc.Workspace != srv.WorkspaceGID || acc.ID != srv.UserGID || acc.Login != "bot@example.com" {
		t.Fatalf("one workspace: %+v, %v", acc, err)
	}
	// Several, none named: refused, and the message offers the choices.
	other := srv.AddWorkspace("Second workspace")
	srv.SetUserWorkspaces(srv.WorkspaceGID, other)
	_, err = unbound("").VerifyToken(ctx)
	if !errors.Is(err, ErrWorkspaceRequired) || !strings.Contains(err.Error(), srv.WorkspaceGID) || !strings.Contains(err.Error(), other) {
		t.Fatalf("several, none named: %v", err)
	}
	// Named, and the account belongs to it.
	acc, err = unbound(other).VerifyToken(ctx)
	if err != nil || acc.Workspace != other {
		t.Fatalf("named: %+v, %v", acc, err)
	}
	// Named, but the account does not belong to it.
	stranger := srv.AddWorkspace("Not mine")
	if _, err = unbound(stranger).VerifyToken(ctx); !errors.Is(err, ErrWorkspaceUnknown) {
		t.Fatalf("not a member: %v", err)
	}
	// No workspace at all.
	srv.SetUserWorkspaces()
	if _, err = unbound("").VerifyToken(ctx); err == nil {
		t.Fatal("an account with no workspace verified")
	}
}

func TestAsanaVerifyTokenRejectsAndRedacts(t *testing.T) {
	srv := asanatest.NewServer(t)
	bad := srv.Token + "x"
	d, err := buildAsana(Options{BaseURL: srv.URL, Token: bad}, srv.Client().Transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.VerifyToken(context.Background())
	if err == nil || forge.Class(err) != forge.ErrorClassAuth {
		t.Fatalf("a bad token: %v (class %v)", err, forge.Class(err))
	}

	// The scrub itself: Asana's 401 body echoes the submitted token next to a marker.
	// The marker must survive (the message is not dropped), the token must not.
	good := asanatest.NewServer(t)
	good.OverrideStatus("/users/me", http.StatusUnauthorized,
		`{"errors":[{"message":"Not Authorized: marker-kept token `+good.Token+` was rejected"}]}`)
	d, err = buildAsana(Options{BaseURL: good.URL, Token: good.Token}, good.Client().Transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.VerifyToken(context.Background())
	if err == nil || forge.Class(err) != forge.ErrorClassAuth {
		t.Fatalf("an echoed token: %v (class %v)", err, forge.Class(err))
	}
	if !strings.Contains(err.Error(), "marker-kept") || strings.Contains(err.Error(), good.Token) {
		t.Errorf("the error must keep the marker and drop the token: %v", err)
	}
}

func TestAsanaConstructorGuards(t *testing.T) {
	f := newAsanaFix(t)
	for name, mutate := range map[string]func(*Options){
		"bound without task refs":   func(o *Options) { o.TaskRefs = nil },
		"bound without workspace":   func(o *Options) { o.Workspace = "" },
		"bad workspace":             func(o *Options) { o.Workspace = "../x" },
		"bad project id":            func(o *Options) { o.Project.ID = "a/b" },
		"bad tag id":                func(o *Options) { o.EligibilityTag.ID = "a b" },
		"http":                      func(o *Options) { o.BaseURL = strings.Replace(o.BaseURL, "https", "http", 1) },
		"short token":               func(o *Options) { o.Token = "x" },
		"half bound (project only)": func(o *Options) { o.ProjectID, o.EligibilityTag = 0, TagRef{} },
	} {
		o := f.opts()
		mutate(&o)
		if _, err := New(KindAsana, o); err == nil {
			t.Errorf("%s: the constructor accepted %+v", name, o)
		}
	}
	// The connection-level driver needs neither refs nor a project.
	if _, err := New(KindAsana, Options{BaseURL: f.srv.URL, Token: f.srv.Token, Workspace: f.srv.WorkspaceGID}); err != nil {
		t.Errorf("unbound driver: %v", err)
	}
}

func TestAsanaProjectsTagsAndWorkspaceConfinement(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	srv := f.srv
	archived := srv.AddProject(srv.WorkspaceGID, "Old")
	srv.ArchiveProject(archived)
	otherWS := srv.AddWorkspace("Elsewhere")
	foreign := srv.AddProject(otherWS, "Foreign")
	srv.AddTag(otherWS, "foreign-tag")
	srv.AddTag(srv.WorkspaceGID, "bug")

	projects, err := f.drv.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || projects[0].ID != f.project || projects[0].ShortName != "ATLASPLATF" || projects[0].Name != "Atlas Platform" {
		t.Fatalf("projects = %+v", projects)
	}
	tags, err := f.drv.ListTags(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tg := range tags {
		names = append(names, tg.Name)
	}
	if !slices.Equal(names, []string{"uzi", "bug"}) {
		t.Fatalf("tags = %v (a tag of another workspace must not be listed)", names)
	}
	// SA2: a project of another workspace is refused by every connection-level call.
	srv.ResetRequests()
	if _, err := f.drv.ListStates(ctx, foreign); !errors.Is(err, ErrWorkspaceMismatch) {
		t.Errorf("ListStates on a foreign project: %v", err)
	}
	if err := f.drv.CheckStateField(ctx, ProjectRef{ID: foreign, ShortName: "FOREIGN"}); !errors.Is(err, ErrWorkspaceMismatch) {
		t.Errorf("CheckStateField on a foreign project: %v", err)
	}
	for _, r := range srv.Requests() {
		if strings.Contains(r.Path, "/sections") {
			t.Errorf("sections of a foreign project were read: %v", r)
		}
	}
}

func TestAsanaListStatesAndCheckStateField(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	states, err := f.drv.ListStates(ctx, f.project)
	if err != nil {
		t.Fatal(err)
	}
	want := []State{{ID: f.todo, Name: "To do", Ordinal: 0}, {ID: f.doing, Name: "Doing", Ordinal: 1}, {ID: "completed", Name: "Completed", Resolved: true, Ordinal: 2}}
	if !slices.Equal(states, want) {
		t.Fatalf("states = %+v, want %+v", states, want)
	}
	if !ClosableState(states[2]) || ClosableState(states[0]) || !OpenableState(states[0]) || OpenableState(states[2]) {
		t.Error("Completed must be closable and not openable, a section openable and not closable")
	}
	ref := ProjectRef{ID: f.project, ShortName: "ATLAS"}
	if err := f.drv.CheckStateField(ctx, ref); err != nil {
		t.Fatalf("a clean project: %v", err)
	}

	// Two sections of one name (confirmed possible on Asana, PRD #4765 A5).
	f.srv.AddSection(f.project, "Doing")
	err = f.drv.CheckStateField(ctx, ref)
	if !errors.Is(err, ErrStateNamesAmbiguous) || !strings.Contains(err.Error(), `"Doing"`) || RemedyOf(err) == "" {
		t.Fatalf("duplicate section names: %v (remedy %q)", err, RemedyOf(err))
	}
}

func TestAsanaCheckStateFieldRefusesASectionNamedCompleted(t *testing.T) {
	f := newAsanaFix(t)
	f.srv.AddSection(f.project, "completed")
	err := f.drv.CheckStateField(context.Background(), ProjectRef{ID: f.project, ShortName: "ATLAS"})
	if !errors.Is(err, ErrStateNamesAmbiguous) || RemedyOf(err) == "" {
		t.Fatalf("a section named like Completed: %v", err)
	}
}

// A tag or project whose listing entry carries no workspace evidence (the member absent or
// null) is not offered, so it can never become a link's project or permanent eligibility tag;
// an entry that names the connection's workspace is (review of #4993).
func TestAsanaListingsRequireAPositiveWorkspaceMatch(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ name, entry string }{
		{"workspace absent", `{"gid":"201","name":"x"}`},
		{"workspace null", `{"gid":"201","name":"x","workspace":null}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newAsanaFix(t)
			ok := fmt.Sprintf(`{"gid":"202","name":"kept","workspace":{"gid":%q}}`, f.srv.WorkspaceGID)
			f.srv.Override("/tags", `{"data":[`+c.entry+`,`+ok+`],"next_page":null}`)
			tags, err := f.drv.ListTags(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(tags) != 1 || tags[0].ID != "202" {
				t.Errorf("tags = %+v, want only the one placed in the workspace", tags)
			}
			f.srv.Override("/projects", `{"data":[`+strings.Replace(c.entry, `"name":"x"`, `"name":"x","archived":false`, 1)+`,`+strings.Replace(ok, `"name":"kept"`, `"name":"kept","archived":false`, 1)+`],"next_page":null}`)
			projects, err := f.drv.ListProjects(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(projects) != 1 || projects[0].ID != "202" {
				t.Errorf("projects = %+v, want only the one placed in the workspace", projects)
			}
		})
	}
}

func TestAsanaIntakeNumbersTasksAndFiltersTheBoundProject(t *testing.T) {
	f := newAsanaFix(t)
	srv := f.srv
	a := f.task("first")
	b := f.task("second", srv.AddTag(srv.WorkspaceGID, "bug"))
	// Untagged: not in the listing.
	srv.AddTask(asanatest.TaskSpec{Name: "untagged", Workspace: srv.WorkspaceGID, Placements: []asanatest.Placement{{Project: f.project, Section: f.todo}}})
	// Tagged but in another project of the workspace: filtered out before numbering.
	other := srv.AddProject(srv.WorkspaceGID, "Other")
	otherSec := srv.AddSection(other, "Backlog")
	elsewhere := srv.AddTask(asanatest.TaskSpec{Name: "elsewhere", Workspace: srv.WorkspaceGID, Tags: []string{f.tag}, Placements: []asanatest.Placement{{Project: other, Section: otherSec}}})
	// A task in another workspace carrying a same-gid-shaped tag is never returned for ours;
	// a completed one is kept, as closed.
	srv.SetCompleted(b, true)

	got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	if len(got) != 2 {
		t.Fatalf("got %d issues: %+v", len(got), got)
	}
	if got[0].Issue.IID != 1 || got[0].Issue.Title != "first" || got[0].State != "To do" || got[0].Issue.State != "opened" {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].Issue.IID != 2 || got[1].Issue.State != "closed" || got[1].State != "Completed" {
		t.Errorf("second = %+v", got[1])
	}
	if !slices.Equal(got[1].Issue.Labels, []string{"uzi", "bug"}) {
		t.Errorf("labels = %v", got[1].Issue.Labels)
	}
	if got[0].Issue.Author != srv.UserGID || got[0].Issue.WebURL == "" {
		t.Errorf("author/permalink = %q %q", got[0].Issue.Author, got[0].Issue.WebURL)
	}
	nums, _ := f.refs.Lookup(context.Background(), []string{a, b, elsewhere})
	if len(nums) != 2 || nums[a] != 1 || nums[b] != 2 {
		t.Errorf("numbers = %v; the task of another project must not be numbered", nums)
	}
	// The listing asked for the fields it needs and no notes.
	for _, r := range srv.Requests() {
		if strings.Contains(r.Path, "/tags/") && strings.Contains(r.Path, "/tasks") && strings.Contains(r.RawQuery, "notes") {
			t.Errorf("the listing asked for notes: %v", r)
		}
	}
}

func TestAsanaMultiHomedTaskStateComesFromTheBoundProject(t *testing.T) {
	f := newAsanaFix(t)
	srv := f.srv
	other := srv.AddProject(srv.WorkspaceGID, "Other")
	otherSec := srv.AddSection(other, "Shipping")
	srv.AddTask(asanatest.TaskSpec{
		Name: "multi", Workspace: srv.WorkspaceGID, Tags: []string{f.tag},
		Placements: []asanatest.Placement{{Project: other, Section: otherSec}, {Project: f.project, Section: f.doing}},
	})
	got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	if len(got) != 1 || got[0].State != "Doing" {
		t.Fatalf("multi-homed state = %+v, want Doing (the bound project's section, not Shipping)", got)
	}
}

func TestAsanaTaskLeavingTheProjectOrLosingTheTagDropsOutOfTheListing(t *testing.T) {
	f := newAsanaFix(t)
	keep, leave, untag := f.task("keep"), f.task("leave"), f.task("untag")
	if got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}}); len(got) != 3 {
		t.Fatalf("before: %d", len(got))
	}
	f.srv.RemoveFromProject(leave, f.project)
	f.srv.RemoveTag(untag, f.tag)
	got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	if len(got) != 1 || got[0].Issue.Title != "keep" {
		t.Fatalf("after: %+v", got)
	}
	// Re-tagging gives the same number: it was kept.
	f.srv.AddTagTo(untag, f.tag)
	got = asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	if len(got) != 2 || got[1].Issue.IID != 3 || got[0].Issue.IID != 1 {
		t.Fatalf("re-tagged: %+v", got)
	}
	_ = keep
}

func TestAsanaListIssuesOnlyResolvesNumbers(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	a := f.task("numbered")
	f.task("not yet numbered")
	if _, err := f.refs.Numbers(ctx, []string{a}); err != nil {
		t.Fatal(err)
	}
	got, err := f.drv.ListIssues(ctx, asanaForgeID, forge.ListIssuesOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Title != "numbered" || got[0].IID != 1 {
		t.Fatalf("ListIssues = %+v; a task with no number must be left out", got)
	}
	nums, _ := f.refs.Lookup(ctx, []string{a})
	all, _ := f.refs.External(ctx, 2)
	if len(nums) != 1 || all != "" {
		t.Errorf("ListIssues allocated a number: external(2) = %q", all)
	}
	// The sync's listing then numbers the other task.
	if got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}}); len(got) != 2 {
		t.Fatalf("the sync listing: %+v", got)
	}
}

func TestAsanaListOptions(t *testing.T) {
	f := newAsanaFix(t)
	bug := f.srv.AddTag(f.srv.WorkspaceGID, "bug")
	a := f.task("a", bug)
	b := f.task("b")
	f.task("c")
	f.srv.SetCompleted(b, true)
	titles := func(opts forge.ListIssuesOptions) []string {
		var out []string
		for _, s := range asanaList2(t, f, opts) {
			out = append(out, s.Issue.Title)
		}
		return out
	}
	if got := titles(forge.ListIssuesOptions{}); !slices.Equal(got, []string{"a", "c", "b"}) {
		t.Errorf("no labels (the eligibility tag): %v", got)
	}
	if got := titles(forge.ListIssuesOptions{Labels: []string{"uzi", "bug"}}); !slices.Equal(got, []string{"a"}) {
		t.Errorf("two labels: %v", got)
	}
	if got := titles(forge.ListIssuesOptions{Labels: []string{"bug"}}); !slices.Equal(got, []string{"a"}) {
		t.Errorf("a non-eligibility label: %v", got)
	}
	if got := titles(forge.ListIssuesOptions{Labels: []string{"nope"}}); len(got) != 0 {
		t.Errorf("an unknown label: %v", got)
	}
	if got := titles(forge.ListIssuesOptions{State: forge.StateOpened}); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("opened: %v", got)
	}
	if got := titles(forge.ListIssuesOptions{State: forge.StateClosed}); !slices.Equal(got, []string{"b"}) {
		t.Errorf("closed: %v", got)
	}
	if got := titles(forge.ListIssuesOptions{Limit: 2}); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("limit: %v", got)
	}
	// UpdatedAfter: the update instant of b, inclusive.
	g, err := f.drv.GetIssue(context.Background(), asanaForgeID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := titles(forge.ListIssuesOptions{UpdatedAfter: &g.UpdatedAt}); !slices.Equal(got, []string{"b"}) {
		t.Errorf("updated after: %v", got)
	}
	_ = a
	if _, err := f.drv.ListIssues(context.Background(), asanaForgeID, forge.ListIssuesOptions{Labels: []string{"a}b"}}); !errors.Is(err, ErrInvalidLabelName) {
		t.Errorf("a bad label name: %v", err)
	}
}

func TestAsanaListIssuesByLabel(t *testing.T) {
	f := newAsanaFix(t)
	first := f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	second := f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	review := f.srv.AddTag(f.srv.WorkspaceGID, "review")
	lookalike := f.srv.AddTag(f.srv.WorkspaceGID, "uzi")
	a := f.task("first", first, lookalike, review)
	f.srv.RemoveTag(a, f.tag)
	f.srv.SetCompleted(a, true)
	b := f.task("second", second)
	both := f.task("both", first, second)
	c := f.task("unmatched", review)
	if _, err := f.refs.Numbers(t.Context(), []string{a, b, both, c}); err != nil {
		t.Fatal(err)
	}
	// Each tag listing fits, but the project's unrelated completed history does not.
	defer func(old int) { maxItems = old }(maxItems)
	maxItems = 5
	for range maxItems {
		f.srv.AddTask(asanatest.TaskSpec{Name: "old", Workspace: f.srv.WorkspaceGID, Completed: true,
			Placements: []asanatest.Placement{{Project: f.project}}})
	}

	for _, tc := range []struct {
		name                  string
		labels, titles, paths []string
	}{
		{"ordinary", []string{"review", "twin"}, []string{"first"}, []string{"/tags", "/tags/" + review + "/tasks"}},
		{"duplicated", []string{"twin"}, []string{"first", "second", "both"}, []string{"/tags", "/tags/" + first + "/tasks", "/tags/" + second + "/tasks"}},
		{"missing", []string{"absent"}, nil, []string{"/tags"}},
		{"eligibility", []string{"twin", "uzi"}, []string{"second", "both"}, []string{"/tags/" + f.tag + "/tasks"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.srv.ResetRequests()
			issues, err := f.drv.ListIssues(t.Context(), asanaForgeID, forge.ListIssuesOptions{Labels: tc.labels})
			var paths, titles []string
			for _, r := range f.srv.Requests() {
				paths = append(paths, strings.TrimPrefix(r.Path, asanaAPIPath))
			}
			if !slices.Equal(paths, tc.paths) {
				t.Errorf("request paths = %v, want %v", paths, tc.paths)
			}
			for _, issue := range issues {
				titles = append(titles, issue.Title)
			}
			if err != nil || !slices.Equal(titles, tc.titles) {
				t.Errorf("ListIssues = %v, %v, want %v", titles, err, tc.titles)
			}
		})
	}
}

func TestAsanaDuplicateTagListingsShareCeilings(t *testing.T) {
	f := newAsanaFix(t)
	first := f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	second := f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	// Each tag lists the same two tasks. Every appearance counts before deduplication.
	for range 2 {
		f.task(strings.Repeat("x", 2048), first, second)
	}
	for _, tc := range []struct {
		name  string
		limit *int
		value int
		want  error
	}{
		{"items", &maxItems, 3, errItemCeiling},
		{"pages", &maxPages, 1, errPageCeiling},
		{"bytes", &maxTotalBytes, 6 << 10, errByteCeiling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func(old int) { *tc.limit = old }(*tc.limit)
			*tc.limit = tc.value
			got, err := f.drv.ListIssuesWithState(t.Context(), asanaForgeID, forge.ListIssuesOptions{Labels: []string{"twin"}})
			if !errors.Is(err, tc.want) || len(got) != 0 {
				t.Errorf("got %d issues and %v, want no issues and %v", len(got), err, tc.want)
			}
		})
	}
}

func TestAsanaPagingFollowsCursorsAndFailsOnAnExpiredOffset(t *testing.T) {
	f := newAsanaFix(t)
	for i := 0; i < 230; i++ {
		f.task(fmt.Sprintf("t%03d", i))
	}
	f.srv.ResetRequests()
	got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	if len(got) != 230 {
		t.Fatalf("got %d, want 230", len(got))
	}
	var pages, withOffset int
	for _, r := range f.srv.Requests() {
		if strings.HasSuffix(r.Path, "/tasks") && strings.Contains(r.Path, "/tags/") {
			pages++
			if !strings.Contains(r.RawQuery, "limit=100") {
				t.Errorf("a page without limit=100: %v", r)
			}
			if strings.Contains(r.RawQuery, "offset=") {
				withOffset++
			}
		}
	}
	if pages != 3 || withOffset != 2 {
		t.Errorf("pages = %d with offset %d, want 3 and 2", pages, withOffset)
	}
	f.srv.ExpireOffsets()
	if _, err := f.drv.ListIssuesWithState(context.Background(), asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}}); err == nil {
		t.Error("an offset the server stopped honouring did not fail the pass")
	}
}

// A 200 that does not carry a data array is not an empty listing, and a next_page without an
// offset is not the last page: either would let linked sync evict tasks Asana never
// confirmed gone. Only data [] with next_page null is an empty tag (review of #4993).
func TestAsanaListingRejectsAnUnusableAnswer(t *testing.T) {
	list := func(f *asanaFix) ([]issuesource.StatedIssue, error) {
		return f.drv.ListIssuesWithState(context.Background(), asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	}
	for _, c := range []struct{ name, body string }{
		{"no data member", `{"next_page":null}`},
		{"null data", `{"data":null,"next_page":null}`},
		{"next_page without an offset", `{"data":[],"next_page":{}}`},
		{"next_page with an empty offset", `{"data":[],"next_page":{"offset":""}}`},
		{"next_page with a null offset", `{"data":[],"next_page":{"offset":null}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newAsanaFix(t)
			f.task("kept")
			f.srv.Override("/tags/"+f.tag+"/tasks", c.body)
			if got, err := list(f); err == nil {
				t.Errorf("listed %d issues from %s without an error", len(got), c.body)
			}
		})
	}
	// A later page whose next_page has no offset fails as an unusable cursor, not as a
	// walk that spins on an empty offset until the page ceiling.
	t.Run("a later page's next_page without an offset", func(t *testing.T) {
		f := newAsanaFix(t)
		for i := 0; i < 150; i++ {
			f.task(fmt.Sprintf("t%03d", i))
		}
		f.srv.Override("offset:/tags/"+f.tag+"/tasks", `{"data":[],"next_page":{}}`)
		_, err := list(f)
		if err == nil || !strings.Contains(err.Error(), "unusable paging offset") || errors.Is(err, errPageCeiling) {
			t.Errorf("later page: %v", err)
		}
	})
	f := newAsanaFix(t)
	f.srv.Override("/tags/"+f.tag+"/tasks", `{"data":[],"next_page":null}`)
	if got, err := list(f); err != nil || len(got) != 0 {
		t.Errorf("an explicit empty listing: %v, %d issues", err, len(got))
	}
}

// The ceilings count every task the tag lists, before the project filter (PRD #4765 A7), and
// fail the pass instead of returning part of it.
func TestAsanaCeilingsCountBeforeTheProjectFilter(t *testing.T) {
	f := newAsanaFix(t)
	other := f.srv.AddProject(f.srv.WorkspaceGID, "Other")
	otherSec := f.srv.AddSection(other, "Backlog")
	for i := 0; i < 5; i++ {
		f.srv.AddTask(asanatest.TaskSpec{Name: "x", Workspace: f.srv.WorkspaceGID, Tags: []string{f.tag}, Placements: []asanatest.Placement{{Project: other, Section: otherSec}}})
	}
	f.task("mine")
	defer func(i, p int) { maxItems, maxPages = i, p }(maxItems, maxPages)
	maxItems = 4
	_, err := f.drv.ListIssuesWithState(context.Background(), asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	if !errors.Is(err, errItemCeiling) {
		t.Fatalf("item ceiling: %v", err)
	}
	maxItems, maxPages = 100000, 1
	for i := 0; i < 100; i++ {
		f.task("more")
	}
	_, err = f.drv.ListIssuesWithState(context.Background(), asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	if !errors.Is(err, errPageCeiling) {
		t.Fatalf("page ceiling: %v", err)
	}
}

func TestAsanaRetryAfter(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	f.task("a")

	// A short Retry-After is waited out, then the call succeeds.
	f.srv.Throttle(1, "2")
	if got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}}); len(got) != 1 {
		t.Fatalf("after one 429: %+v", got)
	}
	if !slices.Equal(f.sleeps, []time.Duration{2 * time.Second}) {
		t.Errorf("slept %v, want [2s]", f.sleeps)
	}

	// Past the cap: no sleep, the call fails as rate-limited.
	f.sleeps = nil
	f.srv.Throttle(1, "30")
	_, err := f.drv.ListIssuesWithState(ctx, asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	if err == nil || forge.Class(err) != forge.ErrorClassRateLimited || len(f.sleeps) != 0 {
		t.Errorf("past the cap: %v class %v sleeps %v", err, forge.Class(err), f.sleeps)
	}

	// No header at all: no sleep either.
	f.srv.Throttle(1, "")
	if _, err = f.drv.ListIssuesWithState(ctx, asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}}); forge.Class(err) != forge.ErrorClassRateLimited || len(f.sleeps) != 0 {
		t.Errorf("no Retry-After: %v sleeps %v", err, f.sleeps)
	}

	// A ctx that cannot wait the Retry-After out: the wait is not started.
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	f.srv.Throttle(1, "5")
	if _, err = f.drv.ListIssuesWithState(short, asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}}); forge.Class(err) != forge.ErrorClassRateLimited || len(f.sleeps) != 0 {
		t.Errorf("short ctx: %v sleeps %v", err, f.sleeps)
	}

	// Persistent throttling stops after the retry bound.
	f.srv.Throttle(100, "1")
	f.srv.ResetRequests()
	if _, err = f.drv.ListIssuesWithState(ctx, asanaForgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}}); forge.Class(err) != forge.ErrorClassRateLimited {
		t.Errorf("persistent 429: %v", err)
	}
	if n := len(f.srv.Requests()); n != asanaMaxRetries+1 {
		t.Errorf("%d requests for a persistent 429, want %d", n, asanaMaxRetries+1)
	}
}

func TestAsanaGetIssueGuards(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	srv := f.srv
	gid := f.task("mine")
	asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}}) // numbers it: 1
	issue, err := f.drv.GetIssue(ctx, asanaForgeID, 1)
	if err != nil || issue.Title != "mine" || issue.Description != "mine body" || issue.IID != 1 {
		t.Fatalf("GetIssue = %+v, %v", issue, err)
	}

	var nf *forge.IssueNotFoundError
	// An unknown number: not found, and no request at all.
	srv.ResetRequests()
	if _, err := f.drv.GetIssue(ctx, asanaForgeID, 99); !errors.As(err, &nf) {
		t.Errorf("unknown number: %v", err)
	}
	if _, err := f.drv.GetIssue(ctx, asanaForgeID, 0); !errors.As(err, &nf) {
		t.Errorf("number 0: %v", err)
	}
	if n := len(srv.Requests()); n != 0 {
		t.Errorf("%d requests for unknown numbers, want 0", n)
	}
	// A different forge project id, and an unbound driver, before any request.
	if _, err := f.drv.GetIssue(ctx, asanaForgeID+1, 1); !errors.Is(err, ErrProjectMismatch) {
		t.Errorf("project mismatch: %v", err)
	}
	unbound := f.build(t, Options{BaseURL: srv.URL, Token: srv.Token, Workspace: srv.WorkspaceGID})
	if _, err := unbound.GetIssue(ctx, asanaForgeID, 1); !errors.Is(err, ErrProjectNotBound) {
		t.Errorf("unbound: %v", err)
	}
	if n := len(srv.Requests()); n != 0 {
		t.Errorf("%d requests for refused calls, want 0", n)
	}

	// A task removed from the project is not found (A4), whatever else it still is.
	srv.RemoveFromProject(gid, f.project)
	if _, err := f.drv.GetIssue(ctx, asanaForgeID, 1); !errors.As(err, &nf) {
		t.Errorf("a task removed from the project: %v", err)
	}
	if _, err := f.drv.ListIssueComments(ctx, asanaForgeID, 1); !errors.As(err, &nf) {
		t.Errorf("comments of a task removed from the project: %v", err)
	}
	if _, err := f.drv.IssueTextMapped(ctx, asanaForgeID, 1); !errors.As(err, &nf) {
		t.Errorf("text mapping of a task removed from the project: %v", err)
	}
}

// SA2: a task the response places in another workspace is refused even when its
// memberships name the bound project.
func TestAsanaTaskOutsideTheWorkspaceIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	srv := f.srv
	stranger := srv.AddWorkspace("Elsewhere")
	gid := srv.AddTask(asanatest.TaskSpec{Name: "alien", Workspace: stranger, Tags: []string{f.tag}, Placements: []asanatest.Placement{{Project: f.project, Section: f.todo}}})
	if got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}}); len(got) != 0 {
		t.Fatalf("a task of another workspace was listed: %+v", got)
	}
	if _, err := f.refs.Numbers(ctx, []string{gid}); err != nil {
		t.Fatal(err)
	}
	var nf *forge.IssueNotFoundError
	_, err := f.drv.GetIssue(ctx, asanaForgeID, 1)
	if !errors.As(err, &nf) || !errors.Is(err, ErrWorkspaceMismatch) {
		t.Errorf("GetIssue of a task of another workspace: %v", err)
	}
}

func TestAsanaPermalinkIsValidatedBeforeItIsShown(t *testing.T) {
	f := newAsanaFix(t)
	good := f.task("good")
	bad := map[string]string{
		"http":        strings.Replace(f.srv.URL, "https", "http", 1) + "/0/1/2",
		"other host":  "https://evil.example.com/0/1/2",
		"credentials": strings.Replace(f.srv.URL, "https://", "https://u:p@", 1) + "/0/1/2",
		"control":     f.srv.URL + "/0/1/\n2",
		"fragment":    f.srv.URL + "/0/1/2#x",
		"no path":     f.srv.URL,
		"bidi":        f.srv.URL + "/0/\u202e1",
		"javascript":  "javascript:alert(1)",
		"relative":    "/0/1/2",
		"empty":       "",
	}
	for name, link := range bad {
		t.Run(name, func(t *testing.T) {
			f.srv.SetPermalink(good, link)
			got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}})
			if len(got) != 1 || got[0].Issue.WebURL != "" {
				t.Errorf("a permalink %q was kept: %+v", link, got)
			}
		})
	}
	ok := f.srv.URL + "/0/123/456"
	f.srv.SetPermalink(good, ok)
	if got := asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}}); got[0].Issue.WebURL != ok {
		t.Errorf("a valid permalink was dropped: %q", got[0].Issue.WebURL)
	}
}

func TestAsanaCommentsAndAuthorMapping(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	srv := f.srv
	gid := f.task("card")
	asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	srv.AddStory(gid, asanatest.System, srv.OtherUserGID, "added to uzi")
	srv.AddStory(gid, asanatest.Comment, srv.OtherUserGID, "from someone else")
	srv.AddStory(gid, asanatest.Comment, srv.UserGID, "from the account")
	srv.AddStory(gid, asanatest.Comment, "", "from a rule")
	got, err := f.drv.ListIssueComments(ctx, asanaForgeID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Body != "from someone else" || got[0].AuthorUsername != srv.OtherUserGID ||
		got[1].AuthorUsername != srv.UserGID || got[2].AuthorUsername != "" || got[0].AuthorForgeUserID != 0 {
		t.Fatalf("comments = %+v (system stories must be dropped, oldest first)", got)
	}
	for _, c := range got {
		maps, err := f.drv.MapsAuthor(ctx, c.AuthorUsername)
		if err != nil {
			t.Fatal(err)
		}
		if want := c.AuthorUsername == srv.UserGID; maps != want {
			t.Errorf("MapsAuthor(%q) = %v, want %v", c.AuthorUsername, maps, want)
		}
	}
	if ok, _ := f.drv.MapsAuthor(ctx, ""); ok {
		t.Error("an empty author mapped")
	}
}

// PRD #4765 A10: the text of a task is permission_unknown even when every visible story is
// the account's own, because a story listing cannot prove who wrote the current text.
func TestAsanaIssueTextMappedIsAlwaysFalse(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	gid := f.task("card") // created by the connection's own account
	asanaList2(t, f, forge.ListIssuesOptions{Labels: []string{"uzi"}})
	f.srv.AddStory(gid, asanatest.Comment, f.srv.UserGID, "mine")
	ok, err := f.drv.IssueTextMapped(ctx, asanaForgeID, 1)
	if err != nil || ok {
		t.Fatalf("IssueTextMapped = %v, %v; want false, nil", ok, err)
	}
	var _ interface {
		MapsAuthor(context.Context, string) (bool, error)
		IssueTextMapped(context.Context, int64, int64) (bool, error)
	} = f.drv
}

func TestAsanaUnsupportedOperations(t *testing.T) {
	f := newAsanaFix(t)
	f.task("kept")
	iid := asanaList2(t, f, forge.ListIssuesOptions{})[0].Issue.IID
	f.srv.ResetRequests()
	err := f.drv.UpdateIssueDescription(t.Context(), asanaForgeID, iid, "replacement")
	if !errors.Is(err, issuesource.ErrIssueWriteNotOffered) {
		t.Errorf("update description: %v", err)
	}
	_, err = f.drv.ListIssueLabelEvents(t.Context(), asanaForgeID, iid)
	if !errors.Is(err, issuesource.ErrIssueWriteNotOffered) {
		t.Errorf("label events: %v", err)
	}
	for _, r := range f.srv.Requests() {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write: %+v", r)
		}
	}
}

func TestAsanaListLabels(t *testing.T) {
	ctx := context.Background()
	f := newAsanaFix(t)
	f.srv.AddTag(f.srv.WorkspaceGID, "bug")
	f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	f.srv.AddTag(f.srv.WorkspaceGID, "twin")
	f.srv.AddTag(f.srv.WorkspaceGID, "has}brace")
	got, err := f.drv.ListLabels(ctx, asanaForgeID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, l := range got {
		names = append(names, l.Name)
	}
	if !slices.Equal(names, []string{"uzi", "bug", "twin"}) {
		t.Errorf("labels = %v", names)
	}
	if _, err := f.drv.ListLabels(ctx, asanaForgeID+1); !errors.Is(err, ErrProjectMismatch) {
		t.Errorf("project mismatch: %v", err)
	}
}

// A server error never carries the token, whatever form it echoes it in.
func TestAsanaErrorsNeverCarryTheToken(t *testing.T) {
	f := newAsanaFix(t)
	for name, echo := range map[string]string{
		"bare":   f.srv.Token,
		"bearer": "Bearer " + f.srv.Token,
		"quoted": `\"` + f.srv.Token + `\"`,
	} {
		t.Run(name, func(t *testing.T) {
			f.srv.OverrideStatus("/projects", http.StatusBadRequest,
				`{"errors":[{"message":"marker-kept bad request `+echo+` end"}]}`)
			_, err := f.drv.ListProjects(context.Background())
			if err == nil || !strings.Contains(err.Error(), "marker-kept") || strings.Contains(err.Error(), f.srv.Token) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
