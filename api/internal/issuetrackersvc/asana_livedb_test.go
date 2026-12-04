package issuetrackersvc

// Live-DB tests of the Asana connect, link and task numbers (PRD #4765 A1, A4, A5, SA2),
// over the real Asana driver and the asanatest fake. They need UZI_TEST_DATABASE_URL and run
// through e2e/run-store-it.sh, which lists this package.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/issuesource"
	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/asanatest"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/issuetrackertest"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type asanaLive struct {
	t         *testing.T
	pool      *pgxpool.Pool
	q         *store.Queries
	svc       *Service
	srv       *asanatest.Server
	user      uuid.UUID
	forgeConn uuid.UUID
	conn      uuid.UUID
	project   string
	tag       string
	repos     int64
}

func newAsanaLive(t *testing.T) *asanaLive {
	t.Helper()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via ./e2e/run-store-it.sh for live-DB coverage")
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

	srv := asanatest.NewServer(t)
	// The driver builds its transport from http.DefaultTransport and takes no TLS option by
	// design, so trust the fake there for the test only.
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
	q := store.New(pool)
	h := &asanaLive{t: t, pool: pool, q: q, srv: srv, user: uuid.New(), forgeConn: uuid.New()}
	h.svc = New(q, box, func(u string) bool { return u == srv.URL }, issuetracker.New).
		UseTransactions(pool, func(tx pgx.Tx) Querier { return q.WithTx(tx) })
	h.svc.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	h.exec(`INSERT INTO users (id, email, password_hash, is_admin, vault_mode) VALUES ($1, $2, 'x', false, 'unprotected')`,
		h.user, fmt.Sprintf("asana-%s@e2e", h.user))
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, h.user); err != nil {
			t.Errorf("cleanup user: %v", err)
		}
	})
	h.exec(`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	        VALUES ($1, $2, 'gitlab', $3, 'bot', 1, $4)`, h.forgeConn, h.user, "https://"+h.forgeConn.String()+".e2e", []byte{0x1})

	h.project = srv.AddProject(srv.WorkspaceGID, "Atlas Platform")
	srv.AddSection(h.project, "To do")
	srv.AddSection(h.project, "Doing")
	h.tag = srv.AddTag(srv.WorkspaceGID, "uzi")
	c, err := h.svc.Connect(ctx, h.user, "asana", srv.URL, srv.Token)
	if err != nil {
		t.Fatal(err)
	}
	h.conn = c.ID
	return h
}

func (h *asanaLive) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(), sql, args...); err != nil {
		h.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (h *asanaLive) freshRepo() uuid.UUID {
	h.t.Helper()
	h.repos++
	r, err := h.q.UpsertRepo(context.Background(), store.UpsertRepoParams{
		ConnectionID: h.forgeConn, ForgeProjectID: 2000 + h.repos,
		PathWithNamespace: fmt.Sprintf("g/r%d", h.repos), WebUrl: "https://forge.e2e/g/r", DefaultBranch: pgtype.Text{String: "main", Valid: true},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return r.ID
}

func (h *asanaLive) workspaceOf(conn uuid.UUID) pgtype.Text {
	h.t.Helper()
	row, err := h.q.GetIssueTrackerConnectionForUser(context.Background(), store.GetIssueTrackerConnectionForUserParams{ID: conn, UserID: h.user})
	if err != nil {
		h.t.Fatal(err)
	}
	return row.WorkspaceID
}

func TestAsanaConnectBindsTheWorkspaceLiveDB(t *testing.T) {
	ctx := context.Background()
	t.Run("the only workspace is bound without being named", func(t *testing.T) {
		h := newAsanaLive(t)
		if ws := h.workspaceOf(h.conn); !ws.Valid || ws.String != h.srv.WorkspaceGID {
			t.Fatalf("workspace = %+v, want %s", ws, h.srv.WorkspaceGID)
		}
		c, _ := h.svc.Get(ctx, h.user, h.conn)
		if c.WorkspaceID != h.srv.WorkspaceGID || c.AccountID != h.srv.UserGID {
			t.Fatalf("connection = %+v", c)
		}
	})
	t.Run("several workspaces need one named, and it must be the account's", func(t *testing.T) {
		h := newAsanaLive(t)
		other := h.srv.AddWorkspace("Second")
		stranger := h.srv.AddWorkspace("Not a member")
		h.srv.SetUserWorkspaces(h.srv.WorkspaceGID, other)
		// A different user, so (user, kind, base_url) is free.
		user := uuid.New()
		h.exec(`INSERT INTO users (id, email, password_hash, is_admin, vault_mode) VALUES ($1, $2, 'x', false, 'unprotected')`, user, fmt.Sprintf("asana-b-%s@e2e", user))
		t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user) })
		e := wantKind(t, errOf(h.svc.Connect(ctx, user, "asana", h.srv.URL, h.srv.Token)), KindBadRequest)
		if !strings.Contains(e.Message, h.srv.WorkspaceGID) || !strings.Contains(e.Message, other) {
			t.Errorf("the refusal must list the workspaces: %q", e.Message)
		}
		_ = wantKind(t, errOf(h.svc.Connect(ctx, user, "asana", h.srv.URL, h.srv.Token, WithWorkspace(stranger))), KindBadRequest)
		_ = wantKind(t, errOf(h.svc.Connect(ctx, user, "asana", h.srv.URL, h.srv.Token, WithWorkspace("../x"))), KindBadRequest)
		c, err := h.svc.Connect(ctx, user, "asana", h.srv.URL, h.srv.Token, WithWorkspace(other))
		if err != nil || c.WorkspaceID != other {
			t.Fatalf("named workspace: %+v, %v", c, err)
		}
	})
	t.Run("a kind with no workspaces refuses one", func(t *testing.T) {
		h := newAsanaLive(t)
		_ = wantKind(t, errOf(h.svc.Connect(ctx, h.user, "youtrack", testHost, tokenA, WithWorkspace("123"))), KindBadRequest)
	})
}

// PRD #4765 SA2: a reconnect that would change the workspace of a connection a repo links to
// is refused, with the workspace named as the reason (the upsert's own WHERE would refuse it
// too, but with the account's wording). An unlinked connection may move.
func TestAsanaReconnectCannotChangeTheWorkspaceUnderALinkLiveDB(t *testing.T) {
	ctx := context.Background()
	h := newAsanaLive(t)
	other := h.srv.AddWorkspace("Second")
	h.srv.SetUserWorkspaces(h.srv.WorkspaceGID, other)
	home := h.srv.WorkspaceGID

	// Unlinked: the workspace may change, and change back.
	c, err := h.svc.Connect(ctx, h.user, "asana", h.srv.URL, h.srv.Token, WithWorkspace(other))
	if err != nil || c.ID != h.conn || c.WorkspaceID != other {
		t.Fatalf("an unlinked reconnect to another workspace: %+v, %v", c, err)
	}
	if _, err := h.svc.Connect(ctx, h.user, "asana", h.srv.URL, h.srv.Token, WithWorkspace(home)); err != nil {
		t.Fatal(err)
	}

	if _, err := h.svc.LinkRepo(ctx, h.user, h.freshRepo(), h.conn, h.project, h.tag); err != nil {
		t.Fatal(err)
	}
	e := wantKind(t, errOf(h.svc.Connect(ctx, h.user, "asana", h.srv.URL, h.srv.Token, WithWorkspace(other))), KindConflict)
	if !strings.Contains(e.Message, "workspace") {
		t.Errorf("message %q must name the workspace as the reason", e.Message)
	}
	if ws := h.workspaceOf(h.conn); ws.String != home {
		t.Errorf("the workspace changed to %q under a link", ws.String)
	}
	// The same workspace rotates fine, and so does leaving it to the only-one default only
	// when that is the same workspace.
	if _, err := h.svc.Connect(ctx, h.user, "asana", h.srv.URL, h.srv.Token, WithWorkspace(home)); err != nil {
		t.Errorf("a reconnect to the same workspace: %v", err)
	}
}

func TestAsanaLinkRepoLiveDB(t *testing.T) {
	ctx := context.Background()
	t.Run("links with the derived short name and reads only", func(t *testing.T) {
		h := newAsanaLive(t)
		h.srv.ResetRequests()
		l, err := h.svc.LinkRepo(ctx, h.user, h.freshRepo(), h.conn, h.project, h.tag)
		if err != nil {
			t.Fatal(err)
		}
		if l.ProjectShort != "ATLASPLATF" || l.TagName != "uzi" || l.ProjectID != h.project || l.TagID != h.tag {
			t.Fatalf("link = %+v", l)
		}
		for _, r := range h.srv.Requests() {
			if r.Method != http.MethodGet {
				t.Errorf("request %s %s is not a read", r.Method, r.Path)
			}
		}
	})
	t.Run("duplicate section names are refused with the clash and the fix", func(t *testing.T) {
		h := newAsanaLive(t)
		h.srv.AddSection(h.project, "Doing")
		repo := h.freshRepo()
		e := wantKind(t, errOf(h.svc.LinkRepo(ctx, h.user, repo, h.conn, h.project, h.tag)), KindConflict)
		for _, want := range []string{"ATLASPLATF", `"Doing"`, "Rename"} {
			if !strings.Contains(e.Message, want) {
				t.Errorf("message %q lacks %q", e.Message, want)
			}
		}
		var linked bool
		if err := h.pool.QueryRow(ctx, `SELECT issue_tracker_connection_id IS NOT NULL FROM repos WHERE id = $1`, repo).Scan(&linked); err != nil || linked {
			t.Errorf("the repo was linked (%v, %v)", linked, err)
		}
	})
	t.Run("a section named Completed is refused", func(t *testing.T) {
		h := newAsanaLive(t)
		h.srv.AddSection(h.project, "Completed")
		_ = wantKind(t, errOf(h.svc.LinkRepo(ctx, h.user, h.freshRepo(), h.conn, h.project, h.tag)), KindConflict)
	})
	t.Run("a project or tag of another workspace is not found", func(t *testing.T) {
		h := newAsanaLive(t)
		ws := h.srv.AddWorkspace("Elsewhere")
		foreignProject := h.srv.AddProject(ws, "Foreign")
		foreignTag := h.srv.AddTag(ws, "foreign")
		_ = wantKind(t, errOf(h.svc.LinkRepo(ctx, h.user, h.freshRepo(), h.conn, foreignProject, h.tag)), KindBadRequest)
		_ = wantKind(t, errOf(h.svc.LinkRepo(ctx, h.user, h.freshRepo(), h.conn, h.project, foreignTag)), KindBadRequest)
	})
	t.Run("a malformed id is a 400 before any request", func(t *testing.T) {
		h := newAsanaLive(t)
		h.srv.ResetRequests()
		_ = wantKind(t, errOf(h.svc.LinkRepo(ctx, h.user, h.freshRepo(), h.conn, "12/34", h.tag)), KindBadRequest)
		if n := len(h.srv.Requests()); n != 0 {
			t.Errorf("%d requests for a malformed project id", n)
		}
	})
	t.Run("the tag's sharing is not judged: any workspace tag links", func(t *testing.T) {
		h := newAsanaLive(t)
		tag := h.srv.AddTag(h.srv.WorkspaceGID, "another")
		l, err := h.svc.LinkRepo(ctx, h.user, h.freshRepo(), h.conn, h.project, tag)
		if err != nil || l.TagName != "another" {
			t.Fatalf("%+v, %v", l, err)
		}
	})
	t.Run("the tag listing carries the Asana verdicts", func(t *testing.T) {
		h := newAsanaLive(t)
		views, err := h.svc.ListTagsWithVerdicts(ctx, h.user, h.conn)
		if err != nil || len(views) != 1 || !views[0].AccountCanApply || !views[0].OthersCanApply {
			t.Fatalf("%+v, %v", views, err)
		}
	})
}

// The store-backed task numbers hold the same contract as the in-memory ones (PRD #4765 A1,
// A2 acceptance), and a scripted sequence gives identical answers on both.
func TestTaskRefsStoreAndMemoryAgreeLiveDB(t *testing.T) {
	ctx := context.Background()
	h := newAsanaLive(t)
	fresh := func(t *testing.T) issuetracker.TaskRefs {
		t.Helper()
		// A project gid of its own per case, so the cases do not share numbers.
		return &storeTaskRefs{q: h.q, connID: h.conn, project: "p" + uuid.NewString()}
	}
	t.Run("store", func(t *testing.T) { issuetrackertest.RunTaskRefsContract(t, fresh) })

	t.Run("differential", func(t *testing.T) {
		mem, db := issuetracker.NewMemoryTaskRefs(), fresh(t)
		script := [][]string{{"a"}, {"b", "c"}, {"a", "d"}, {"c", "c", "e"}, nil, {"f"}}
		for i, batch := range script {
			m, err := mem.Numbers(ctx, batch)
			if err != nil {
				t.Fatal(err)
			}
			s, err := db.Numbers(ctx, batch)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(m) != fmt.Sprint(s) {
				t.Fatalf("step %d %v: memory %v, store %v", i, batch, m, s)
			}
		}
		for n := int64(0); n <= 8; n++ {
			me, merr := mem.External(ctx, n)
			se, serr := db.External(ctx, n)
			if me != se || (merr == nil) != (serr == nil) {
				t.Errorf("External(%d): memory %q %v, store %q %v", n, me, merr, se, serr)
			}
		}
	})

	t.Run("two repos on one project share one number per task", func(t *testing.T) {
		a := &storeTaskRefs{q: h.q, connID: h.conn, project: "shared"}
		b := &storeTaskRefs{q: h.q, connID: h.conn, project: "shared"}
		var wg sync.WaitGroup
		got := make([]map[string]int64, 2)
		for i, r := range []*storeTaskRefs{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[i], _ = r.Numbers(ctx, []string{"t1", "t2", "t3"})
			}()
		}
		wg.Wait()
		if fmt.Sprint(got[0]) != fmt.Sprint(got[1]) || len(got[0]) != 3 {
			t.Fatalf("the two views disagree: %v vs %v", got[0], got[1])
		}
	})

	t.Run("deleting the connection deletes its numbers", func(t *testing.T) {
		other := newAsanaLive(t)
		r := &storeTaskRefs{q: other.q, connID: other.conn, project: "gone"}
		if _, err := r.Numbers(ctx, []string{"x"}); err != nil {
			t.Fatal(err)
		}
		if err := other.svc.Delete(ctx, other.user, other.conn); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := other.pool.QueryRow(ctx, `SELECT count(*) FROM issue_tracker_task_refs WHERE connection_id = $1`, other.conn).Scan(&n); err != nil || n != 0 {
			t.Errorf("%d rows left (%v)", n, err)
		}
	})
}

// Two repos linked to one project, each with its own forge project id, see the same number
// for a task, and the numbers are written once (PRD #4765 A1).
func TestDriverForNumbersTasksPerConnectionAndProjectLiveDB(t *testing.T) {
	ctx := context.Background()
	h := newAsanaLive(t)
	todo := h.srv.AddSection(h.project, "Review")
	for _, name := range []string{"one", "two"} {
		h.srv.AddTask(asanatest.TaskSpec{Name: name, Workspace: h.srv.WorkspaceGID, Tags: []string{h.tag}, Placements: []asanatest.Placement{{Project: h.project, Section: todo}}})
	}
	bind := func(forgeID int64) issuetracker.Binding {
		return issuetracker.Binding{
			Project: issuetracker.ProjectRef{ID: h.project, ShortName: "ATLASPLATF"}, ProjectID: forgeID,
			EligibilityTag: issuetracker.TagRef{ID: h.tag, Name: "uzi"},
		}
	}
	var seen [2][]int64
	for i, forgeID := range []int64{31, 32} {
		d, err := h.svc.DriverFor(ctx, h.user, h.conn, bind(forgeID), issuetracker.StateMapping{})
		if err != nil {
			t.Fatal(err)
		}
		issues, err := d.ListIssues(ctx, forgeID, forge.ListIssuesOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && len(issues) != 0 {
			t.Fatalf("ListIssues numbered %d tasks before any sync", len(issues))
		}
		lister, ok := d.(issuesource.IssueStateLister)
		if !ok {
			t.Fatal("the Asana driver is not an IssueStateLister")
		}
		stated, err := lister.ListIssuesWithState(ctx, forgeID, forge.ListIssuesOptions{Labels: []string{"uzi"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range stated {
			seen[i] = append(seen[i], s.Issue.IID)
		}
	}
	if fmt.Sprint(seen[0]) != "[1 2]" || fmt.Sprint(seen[1]) != "[1 2]" {
		t.Fatalf("numbers = %v and %v, want [1 2] for both repos", seen[0], seen[1])
	}
	var n int
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM issue_tracker_task_refs WHERE connection_id = $1`, h.conn).Scan(&n); err != nil || n != 2 {
		t.Errorf("%d number rows (%v), want 2", n, err)
	}
}
