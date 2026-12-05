package workersvc

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/issuesource"
	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/asanatest"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// asanaFixture is one linked repo whose Asana task the driver numbered as issue 1.
type asanaFixture struct {
	srv   *asanatest.Server
	task  string
	fs    *fakeStore
	svc   *Service
	forge *eligibilityCountingForge
}

// newAsanaFixture builds a task created by the user creator picks ("" for none) in the bound project, with
// the stories given, behind the real Asana driver. The forge's author lookup is counted: a
// linked repo must never ask it about an Asana person.
func newAsanaFixture(t *testing.T, creator func(*asanatest.Server) string, stories func(srv *asanatest.Server, task string)) asanaFixture {
	t.Helper()
	srv := asanatest.NewServer(t)
	def, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatal("http.DefaultTransport is not an *http.Transport")
	}
	saved := def.TLSClientConfig
	def.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	t.Cleanup(func() { def.TLSClientConfig = saved })

	project := srv.AddProject(srv.WorkspaceGID, "Atlas")
	section := srv.AddSection(project, "To do")
	tag := srv.AddTag(srv.WorkspaceGID, "uzi")
	task := srv.AddTask(asanatest.TaskSpec{
		Name: "a card", Notes: "card body", Workspace: srv.WorkspaceGID, CreatedBy: creator(srv), Tags: []string{tag},
		Placements: []asanatest.Placement{{Project: project, Section: section}},
	})
	if stories != nil {
		stories(srv, task)
	}
	d, err := issuetracker.New(issuetracker.KindAsana, issuetracker.Options{
		BaseURL: srv.URL, Token: srv.Token, Workspace: srv.WorkspaceGID,
		Project: issuetracker.ProjectRef{ID: project, ShortName: "ATLAS"}, ProjectID: 77,
		EligibilityTag: issuetracker.TagRef{ID: tag, Name: "uzi"}, TaskRefs: issuetracker.NewMemoryTaskRefs(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The sync numbers the task first, as in production: it becomes issue 1.
	if _, err := d.(issuesource.IssueStateLister).ListIssuesWithState(context.Background(), 77, forge.ListIssuesOptions{Labels: []string{"uzi"}}); err != nil {
		t.Fatal(err)
	}

	row := linkedRepoRow()
	row.ForgeProjectID = 77
	row.EligibilityTagName.String = "uzi"
	fs := &fakeStore{repoRow: row, issueByID: store.Issue{Labels: []byte(`["uzi"]`)}, createRunResult: store.Run{ID: uuid.New()}}
	f := &eligibilityCountingForge{m2Forge: m2Forge{disposition: forge.AuthorEligible}}
	svc := New(fs, newBox(t), testParams())
	svc.SetForges(m2Builder{f})
	svc.SetIssueSources(&fakeSources{tr: linkedYouTrack{Driver: d}})
	return asanaFixture{srv: srv, task: task, fs: fs, svc: svc, forge: f}
}

const asanaIssue = 1

func none(*asanatest.Server) string        { return "" }
func account(srv *asanatest.Server) string { return srv.UserGID }

func (x asanaFixture) thread(t *testing.T) issueinput.Thread {
	t.Helper()
	var th issueinput.Thread
	if err := json.Unmarshal(x.fs.createRunParams.IssueComments, &th); err != nil {
		t.Fatal(err)
	}
	return th
}

// PRD #4765 A10: a comment is kept only when its creator is the connection's account; one
// from another person, and one with no creator (a rule, a form), is withheld behind the
// placeholder. The forge's membership lookup is never asked.
func TestAsanaCommentsFromUnmappedAuthorsAreWithheld(t *testing.T) {
	var other, bot string
	x := newAsanaFixture(t, none, func(srv *asanatest.Server, task string) {
		other, bot = srv.OtherUserGID, srv.UserGID
		srv.AddStory(task, asanatest.Comment, srv.OtherUserGID, "UNMAPPED_RAW")
		srv.AddStory(task, asanatest.Comment, srv.UserGID, "the account's own comment")
		srv.AddStory(task, asanatest.Comment, "", "RULE_RAW")
	})
	if _, err := x.svc.CreateRun(context.Background(), uuid.New(), uuid.New(), asanaIssue, "", nil, nil, false, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	raw := string(x.fs.createRunParams.IssueComments)
	if strings.Contains(raw, "UNMAPPED_RAW") || strings.Contains(raw, "RULE_RAW") {
		t.Fatalf("an unmapped comment reached the run: %s", raw)
	}
	th := x.thread(t)
	if len(th.Comments) != 3 {
		t.Fatalf("comments = %+v", th.Comments)
	}
	if c := th.Comments[0]; c.AuthorUsername != other || c.Body != issueinput.Placeholder || c.Reason != issueinput.Unknown {
		t.Errorf("another person's comment = %+v", c)
	}
	if c := th.Comments[1]; c.AuthorUsername != bot || c.Body != "the account's own comment" || c.Reason != "" {
		t.Errorf("the account's comment = %+v", c)
	}
	if c := th.Comments[2]; c.Body != issueinput.Placeholder || c.Reason != issueinput.Unknown {
		t.Errorf("a comment with no creator = %+v", c)
	}
	if x.forge.lookups != 0 {
		t.Fatalf("the forge's author lookup ran %d times for a linked repo", x.forge.lookups)
	}
}

// PRD #4765 A10: a task created by someone else never stops a manual start, and a scheduled
// start is created but not auto-approved.
func TestAsanaUnmappedTaskAuthorManualStartProceedsAndScheduledIsNotAutoApproved(t *testing.T) {
	ctx := context.Background()
	for name, creator := range map[string]func(*asanatest.Server) string{
		"another person": func(srv *asanatest.Server) string { return srv.OtherUserGID },
		"nobody":         none,
	} {
		t.Run(name, func(t *testing.T) {
			x := newAsanaFixture(t, creator, nil)
			if _, err := x.svc.CreateRun(ctx, uuid.New(), uuid.New(), asanaIssue, "", nil, nil, false, nil, nil, nil, nil, nil, nil); err != nil {
				t.Fatalf("a manual start was refused: %v", err)
			}
			p := x.fs.createRunParams
			if p == nil || p.AutoApprove || len(p.AutoApproveBlockedReasons) != 0 || p.IssueInputReason.String != issueinput.Unknown {
				t.Fatalf("manual create params = %+v, want a created run, permission_unknown recorded", p)
			}
			if _, err := x.svc.CreateScheduledAutopilotRun(ctx, uuid.New(), uuid.New(), asanaIssue, "", nil, nil, nil, false, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			p = x.fs.createRunParams
			if p.AutoApprove || strings.Join(p.AutoApproveBlockedReasons, ",") != issueinput.Unknown {
				t.Fatalf("scheduled create params = %+v, want AutoApprove=false, reasons [permission_unknown]", p)
			}
			if x.forge.lookups != 0 {
				t.Fatalf("the forge's author lookup ran %d times", x.forge.lookups)
			}
		})
	}
}

// PRD #4765 A10: even a task whose creator maps and whose every visible story other than a
// comment maps (or which has none) is not auto-approved on a scheduled start, because a story
// listing cannot prove who wrote the current title and body.
func TestAsanaScheduledStartIsNeverAutoApprovedEvenWhenEveryVisibleStoryMaps(t *testing.T) {
	ctx := context.Background()
	for name, stories := range map[string]func(*asanatest.Server, string){
		"no stories": nil,
		"every story is the account's": func(srv *asanatest.Server, task string) {
			srv.AddStory(task, asanatest.System, srv.UserGID, "added to uzi")
			srv.AddStory(task, asanatest.Comment, srv.UserGID, "own")
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := newAsanaFixture(t, account, stories)
			if _, err := x.svc.CreateScheduledAutopilotRun(ctx, uuid.New(), uuid.New(), asanaIssue, "", nil, nil, nil, false, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			p := x.fs.createRunParams
			if p.AutoApprove || strings.Join(p.AutoApproveBlockedReasons, ",") != issueinput.Unknown {
				t.Fatalf("create params = %+v, want AutoApprove=false, reasons [permission_unknown]", p)
			}
			if _, err := x.svc.CreateAutopilotRun(ctx, uuid.New(), uuid.New(), asanaIssue, "", nil); err != nil {
				t.Fatal(err)
			}
			if p := x.fs.createRunParams; p.AutoApprove {
				t.Fatalf("the label poller's run was auto-approved: %+v", p)
			}
		})
	}
}
