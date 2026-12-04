package forgesvc

// Live-DB tests of the linked sync over the real Asana driver and the asanatest fake (PRD
// #4765 A1, A5, A7, SA2): intake, eviction, a task removed from the project, a multi-homed
// task, an untagged task, and a listing that numbers nothing outside the sync. They need
// UZI_TEST_DATABASE_URL and run through e2e/run-store-it.sh, which lists this package.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/asanatest"
	"github.com/vtmocanu/uzi/api/internal/issuetrackersvc"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const asanaForgeProjectID = 4242

type asanaIntake struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	svc     *Service
	srv     *asanatest.Server
	user    uuid.UUID
	repo    uuid.UUID
	conn    uuid.UUID
	project string
	todo    string
	doing   string
	tag     string
}

func newAsanaIntake(t *testing.T) *asanaIntake {
	t.Helper()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	q := store.New(pool)

	srv := asanatest.NewServer(t)
	def, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatal("http.DefaultTransport is not an *http.Transport")
	}
	saved := def.TLSClientConfig
	def.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	t.Cleanup(func() { def.TLSClientConfig = saved })

	box, err := secretbox.New(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	x := &asanaIntake{t: t, ctx: ctx, pool: pool, srv: srv, user: uuid.New(), repo: uuid.New()}
	forgeConn := uuid.New()
	x.exec(`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, x.user, fmt.Sprintf("asana-intake-%s@e2e", x.user))
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, x.user) })
	x.exec(`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	        VALUES ($1, $2, 'gitlab', $3, 'bot', 1, $4)`, forgeConn, x.user, "https://"+forgeConn.String()+".e2e", []byte{0x1})

	itSvc := issuetrackersvc.New(q, box, func(u string) bool { return u == srv.URL }, issuetracker.New)
	c, err := itSvc.Connect(ctx, x.user, "asana", srv.URL, srv.Token)
	if err != nil {
		t.Fatal(err)
	}
	x.conn = c.ID
	x.project = srv.AddProject(srv.WorkspaceGID, "Atlas Platform")
	x.todo = srv.AddSection(x.project, "To do")
	x.doing = srv.AddSection(x.project, "Doing")
	x.tag = srv.AddTag(srv.WorkspaceGID, "uzi")

	x.exec(`INSERT INTO repos(id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled,
	          issue_tracker_connection_id, issue_tracker_project_id, issue_tracker_project_short, eligibility_tag_id, eligibility_tag_name, issue_tracker_linked_at)
	        VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', 'main', true, $5, $6, 'ATLASPLATF', $7, 'uzi', now())`,
		x.repo, forgeConn, asanaForgeProjectID, x.repo.String(), x.conn, x.project, x.tag)
	// The board column each section maps to.
	x.exec(`INSERT INTO board_columns(repo_id, label_name, position) VALUES ($1, 'In Progress', 0)`, x.repo)
	x.exec(`INSERT INTO repo_issue_tracker_states(repo_id, open_state, closed_state) VALUES ($1, 'To do', 'Completed')`, x.repo)
	x.exec(`INSERT INTO repo_issue_tracker_column_states(repo_id, label_name, state_name) VALUES ($1, 'In Progress', 'Doing')`, x.repo)

	x.svc = newTestService(q)
	x.svc.SetIssueTrackerDrivers(itSvc)
	return x
}

func (x *asanaIntake) exec(sql string, args ...any) {
	x.t.Helper()
	if _, err := x.pool.Exec(context.Background(), sql, args...); err != nil {
		x.t.Fatalf("exec %q: %v", sql, err)
	}
}

// task adds a task of the project's To do section carrying the eligibility tag.
func (x *asanaIntake) task(name string) string {
	return x.srv.AddTask(asanatest.TaskSpec{
		Name: name, Workspace: x.srv.WorkspaceGID, CreatedBy: x.srv.UserGID, Tags: []string{x.tag},
		Placements: []asanatest.Placement{{Project: x.project, Section: x.todo}},
	})
}

func (x *asanaIntake) tracker() forge.IssueTracker {
	x.t.Helper()
	tr, err := x.svc.IssueTrackerForRepo(x.ctx, x.user, x.repo)
	if err != nil {
		x.t.Fatal(err)
	}
	return tr
}

func (x *asanaIntake) sync() {
	x.t.Helper()
	if _, err := x.svc.SyncIssues(x.ctx, x.user, x.repo, asanaForgeProjectID, x.tracker()); err != nil {
		x.t.Fatal(err)
	}
}

type cachedIssue struct {
	IID    int64
	Key    string
	Title  string
	State  string
	Column string
	WebURL string
}

func (x *asanaIntake) cached() []cachedIssue {
	x.t.Helper()
	rows, err := x.pool.Query(x.ctx, `SELECT forge_issue_iid, COALESCE(issue_key, ''), title, state, COALESCE(issue_tracker_column, ''), web_url
	                                  FROM issues WHERE repo_id = $1 ORDER BY forge_issue_iid`, x.repo)
	if err != nil {
		x.t.Fatal(err)
	}
	defer rows.Close()
	var out []cachedIssue
	for rows.Next() {
		var c cachedIssue
		if err := rows.Scan(&c.IID, &c.Key, &c.Title, &c.State, &c.Column, &c.WebURL); err != nil {
			x.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func keys(cs []cachedIssue) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Key)
	}
	return out
}

func (x *asanaIntake) refCount() int {
	x.t.Helper()
	var n int
	if err := x.pool.QueryRow(x.ctx, `SELECT count(*) FROM issue_tracker_task_refs WHERE connection_id = $1`, x.conn).Scan(&n); err != nil {
		x.t.Fatal(err)
	}
	return n
}

// Intake caches the tagged tasks of the bound project under the derived key, with the
// permalink as the web link and the section's column; an untagged task is not cached.
func TestAsanaIntakeCachesTaggedTasksLiveDB(t *testing.T) {
	x := newAsanaIntake(t)
	x.task("first")
	x.srv.AddTask(asanatest.TaskSpec{Name: "untagged", Workspace: x.srv.WorkspaceGID, Placements: []asanatest.Placement{{Project: x.project, Section: x.todo}}})
	second := x.task("second")
	x.srv.AddTagTo(second, x.tag) // a duplicate tag assignment changes nothing
	x.sync()
	got := x.cached()
	if !slices.Equal(keys(got), []string{"ATLASPLATF-1", "ATLASPLATF-2"}) {
		t.Fatalf("cached = %+v", got)
	}
	if got[0].State != "opened" || got[0].Column != "" || got[0].Title != "first" || got[0].WebURL == "" {
		t.Errorf("first = %+v", got[0])
	}
	if want := fmt.Sprintf("%s/0/%s/", x.srv.URL, x.project); len(got[0].WebURL) <= len(want) || got[0].WebURL[:len(want)] != want {
		t.Errorf("the web link is not the task's permalink: %q", got[0].WebURL)
	}
	// A task of the section a column maps to lands in that column; a completed one is closed.
	x.srv.AddTask(asanatest.TaskSpec{Name: "doing", Workspace: x.srv.WorkspaceGID, Tags: []string{x.tag}, Placements: []asanatest.Placement{{Project: x.project, Section: x.doing}}})
	x.srv.SetCompleted(second, true)
	x.sync()
	got = x.cached()
	if len(got) != 3 || got[2].Column != "In Progress" || got[1].State != "closed" || got[1].Column != "" {
		t.Fatalf("after the second pass: %+v", got)
	}
}

// A task that loses the tag is evicted, keeps its number, and gets the same key back when it
// is tagged again (PRD #4765 A7).
func TestAsanaIntakeEvictsAnUntaggedTaskAndKeepsItsNumberLiveDB(t *testing.T) {
	x := newAsanaIntake(t)
	a := x.task("a")
	x.task("b")
	x.sync()
	x.srv.RemoveTag(a, x.tag)
	x.sync()
	if got := x.cached(); !slices.Equal(keys(got), []string{"ATLASPLATF-2"}) {
		t.Fatalf("after the untag: %+v", got)
	}
	c := x.task("c") // a new task numbers after the evicted one: numbers are never reused
	x.sync()
	if got := x.cached(); !slices.Equal(keys(got), []string{"ATLASPLATF-2", "ATLASPLATF-3"}) {
		t.Fatalf("after a new task: %+v", got)
	}
	x.srv.AddTagTo(a, x.tag)
	x.sync()
	if got := x.cached(); !slices.Equal(keys(got), []string{"ATLASPLATF-1", "ATLASPLATF-2", "ATLASPLATF-3"}) {
		t.Fatalf("after the re-tag: %+v", got)
	}
	_ = c
}

// A task removed from the bound project is filtered out and evicted, though it still carries
// the tag.
func TestAsanaIntakeEvictsATaskRemovedFromTheProjectLiveDB(t *testing.T) {
	x := newAsanaIntake(t)
	gone := x.task("leaves")
	x.task("stays")
	x.sync()
	if n := len(x.cached()); n != 2 {
		t.Fatalf("before: %d", n)
	}
	x.srv.RemoveFromProject(gone, x.project)
	x.sync()
	if got := x.cached(); len(got) != 1 || got[0].Title != "stays" {
		t.Fatalf("after: %+v", got)
	}
	// Its issue-side reads say it is gone: a live run's writes are skipped (A4).
	_, err := x.tracker().GetIssue(x.ctx, asanaForgeProjectID, 1)
	if !IssueWriteSkippable(err) {
		t.Errorf("GetIssue of a task removed from the project: %v, want a skippable not-found", err)
	}
}

// A task in two projects takes its State from the bound project's section, never the other's;
// and a tagged task that lives only in another project is neither cached nor numbered.
func TestAsanaIntakeMultiHomedTaskUsesTheBoundProjectsSectionLiveDB(t *testing.T) {
	x := newAsanaIntake(t)
	other := x.srv.AddProject(x.srv.WorkspaceGID, "Other")
	otherDoing := x.srv.AddSection(other, "Doing")
	x.srv.AddTask(asanatest.TaskSpec{
		Name: "multi", Workspace: x.srv.WorkspaceGID, Tags: []string{x.tag},
		// In another project's "Doing" (which maps to a column of this repo by name) and in
		// this project's "To do": only the latter counts.
		Placements: []asanatest.Placement{{Project: other, Section: otherDoing}, {Project: x.project, Section: x.todo}},
	})
	otherBacklog := x.srv.AddSection(other, "Backlog")
	x.srv.AddTask(asanatest.TaskSpec{Name: "elsewhere", Workspace: x.srv.WorkspaceGID, Tags: []string{x.tag}, Placements: []asanatest.Placement{{Project: other, Section: otherBacklog}}})
	x.sync()
	got := x.cached()
	if len(got) != 1 || got[0].Title != "multi" || got[0].Column != "" {
		t.Fatalf("cached = %+v; the column must come from the bound project's section (To do, the open lane)", got)
	}
	if n := x.refCount(); n != 1 {
		t.Errorf("%d numbers allocated, want 1: the other project's task is filtered before numbering", n)
	}
}

// Only the sync numbers a task: ListIssues, which the worker route, the digest and findings
// dedup call, resolves numbers and leaves a task with none out (PRD #4765 A1).
func TestAsanaListIssuesAllocatesNothingLiveDB(t *testing.T) {
	x := newAsanaIntake(t)
	x.task("fresh")
	tr := x.tracker()
	for _, opts := range []forge.ListIssuesOptions{{}, {Labels: []string{"uzi"}}, {State: forge.StateOpened, Limit: 5}} {
		got, err := tr.ListIssues(x.ctx, asanaForgeProjectID, opts)
		if err != nil || len(got) != 0 {
			t.Fatalf("ListIssues(%+v) before any sync = %+v, %v", opts, got, err)
		}
	}
	if n := x.refCount(); n != 0 {
		t.Fatalf("ListIssues allocated %d numbers", n)
	}
	x.sync()
	got, err := tr.ListIssues(x.ctx, asanaForgeProjectID, forge.ListIssuesOptions{})
	if err != nil || len(got) != 1 || got[0].IID != 1 {
		t.Fatalf("ListIssues after the sync = %+v, %v", got, err)
	}
	// A task tagged later is not visible to a read until the sync numbers it.
	x.task("later")
	if got, _ := tr.ListIssues(x.ctx, asanaForgeProjectID, forge.ListIssuesOptions{}); len(got) != 1 {
		t.Errorf("a read saw the un-numbered task: %+v", got)
	}
	if n := x.refCount(); n != 1 {
		t.Errorf("%d numbers after the read, want still 1", n)
	}
}
