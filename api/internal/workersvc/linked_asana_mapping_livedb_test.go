package workersvc_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/asanatest"
	"github.com/vtmocanu/uzi/api/internal/issuetrackersvc"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

const asanaMappingProjectID = 77 // the forge project number of the linked repo

type asanaMappingFixture struct {
	pool                  *pgxpool.Pool
	srv                   *asanatest.Server
	sources               *forgesvc.Service
	workers               *workersvc.Service
	user, repo            uuid.UUID
	project, section, tag string
}

func newAsanaMappingFixture(t *testing.T) asanaMappingFixture {
	t.Helper()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via ./e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := store.New(pool)
	box, err := secretbox.New(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	srv := asanatest.NewServer(t)
	// The production driver clones the default transport. Trust the fixture's TLS
	// certificate for this serial test and restore the transport before the next test.
	saved := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = saved })

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	user, repo, forgeConn := uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO users (id, email, password_hash, vault_mode) VALUES ($1, $2, 'x', 'unprotected')`, user, user.String()+"@example.com")
	t.Cleanup(func() {
		exec(`DELETE FROM users WHERE id = $1`, user)
		// Deleting the linked repo records a marker that outlives its user.
		exec(`DELETE FROM repo_removal_markers WHERE user_id = $1`, user)
	})
	sealed, err := box.Seal([]byte("fixture credential"))
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO user_secrets (user_id, kind, label, is_default, ciphertext, sealed_with)
	      VALUES ($1, 'anthropic_token', 'fixture', true, $2, 'master')`, user, sealed)
	exec(`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	      VALUES ($1, $2, 'gitlab', $3, 'bot', 1, $4)`, forgeConn, user, srv.URL, sealed)

	drivers := issuetrackersvc.New(q, box, func(u string) bool { return u == srv.URL }, issuetracker.New)
	conn, err := drivers.Connect(ctx, user, "asana", srv.URL, srv.Token)
	if err != nil {
		t.Fatal(err)
	}
	project := srv.AddProject(srv.WorkspaceGID, "Atlas")
	section := srv.AddSection(project, "To do")
	tag := srv.AddTag(srv.WorkspaceGID, "uzi")
	exec(`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled,
	                         issue_tracker_connection_id, issue_tracker_project_id, issue_tracker_project_short,
	                         eligibility_tag_id, eligibility_tag_name, issue_tracker_linked_at)
	      VALUES ($1, $2, $3, 'group/repo', 'https://forge.example.com/group/repo', 'main', true,
	              $4, $5, 'ATLAS', $6, 'uzi', now())`, repo, forgeConn, asanaMappingProjectID, conn.ID, project, tag)

	sources := forgesvc.New(q, box, 5*time.Second, nil)
	sources.SetIssueTrackerDrivers(drivers)
	workers := workersvc.New(q, box, workersvc.Params{})
	workers.SetTxBeginner(pool)
	workers.SetForges(sources)
	workers.SetIssueSources(sources)
	return asanaMappingFixture{pool: pool, srv: srv, sources: sources, workers: workers, user: user, repo: repo,
		project: project, section: section, tag: tag}
}

// PRD #4765 A2/A10. Each start gets a distinct task so another case's queued run
// cannot trip the active-run guard.
func TestLinkedAsanaRunApprovalLiveDB(t *testing.T) {
	f := newAsanaMappingFixture(t)
	ctx := t.Context()
	cases := []struct {
		name        string
		creator     string
		scheduled   bool
		systemStory bool
	}{
		{name: "manual missing created_by"},
		{name: "manual other creator", creator: f.srv.OtherUserGID},
		{name: "scheduled missing created_by", scheduled: true},
		{name: "scheduled other creator", creator: f.srv.OtherUserGID, scheduled: true},
		{name: "scheduled mapped creator without stories", creator: f.srv.UserGID, scheduled: true},
		{name: "scheduled mapped creator and system story", creator: f.srv.UserGID, scheduled: true, systemStory: true},
	}
	const body = "Task text from Asana"
	for _, tc := range cases {
		task := f.srv.AddTask(asanatest.TaskSpec{
			Name: tc.name, Notes: body, Workspace: f.srv.WorkspaceGID, CreatedBy: tc.creator,
			Tags: []string{f.tag}, Placements: []asanatest.Placement{{Project: f.project, Section: f.section}},
		})
		if tc.creator == "" {
			// AddTask encodes an empty creator as JSON null. Omit the field on the
			// single-task reads used by the start, as can happen for a form or rule.
			f.srv.Override("/tasks/"+task, fmt.Sprintf(`{"data":{"gid":%q,"name":%q,"notes":%q,
				"workspace":{"gid":%q},"memberships":[{"project":{"gid":%q},"section":{"gid":%q}}],
				"tags":[{"gid":%q,"name":"uzi"}]}}`, task, tc.name, body, f.srv.WorkspaceGID, f.project, f.section, f.tag))
		}
		if tc.systemStory {
			f.srv.AddStory(task, asanatest.System, f.srv.UserGID, "added to uzi")
		}
	}
	tracker, err := f.sources.IssueTrackerForRepo(ctx, f.user, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.sources.SyncIssues(ctx, f.user, f.repo, asanaMappingProjectID, tracker); err != nil {
		t.Fatal(err)
	}
	mapper, ok := tracker.(issueinput.AuthorMapper)
	if !ok {
		t.Fatal("resolved Asana tracker lacks author mapping")
	}

	q := store.New(f.pool)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var iid int64
			if err := f.pool.QueryRow(ctx, `SELECT forge_issue_iid FROM issues WHERE repo_id = $1 AND title = $2`, f.repo, tc.name).Scan(&iid); err != nil {
				t.Fatalf("read synced task number: %v", err)
			}
			// An unmapped creator and unprovable text both yield permission_unknown.
			// Establish which author the production resolver sees before testing the decision.
			issue, err := tracker.GetIssue(ctx, asanaMappingProjectID, iid)
			if err != nil || issue.Author != tc.creator {
				t.Fatalf("task author = %q, err = %v, want %q", issue.Author, err, tc.creator)
			}
			wantMapped := tc.creator == f.srv.UserGID
			if mapped, err := mapper.MapsAuthor(ctx, issue.Author); err != nil || mapped != wantMapped {
				t.Fatalf("MapsAuthor(%q) = %t, %v, want %t", issue.Author, mapped, err, wantMapped)
			}

			var created store.Run
			var wantBlocked []string
			if tc.scheduled {
				created, err = f.workers.CreateScheduledAutopilotRun(ctx, f.user, f.repo, iid, "", nil, nil, nil, false, nil, nil, nil)
				wantBlocked = []string{"permission_unknown"}
			} else {
				created, err = f.workers.CreateRun(ctx, f.user, f.repo, iid, "", nil, nil, false, nil, nil, nil, nil, nil, nil)
			}
			if err != nil {
				t.Fatalf("start task: %v", err)
			}
			run, err := q.GetRunByID(ctx, created.ID)
			if err != nil {
				t.Fatalf("read persisted run: %v", err)
			}
			if run.Status != "queued" || run.IssueTitle != tc.name || run.IssueDescription != body {
				t.Errorf("stored status/title/body = %q/%q/%q, want queued with the Asana task text", run.Status, run.IssueTitle, run.IssueDescription)
			}
			if !run.IssueInputReason.Valid || run.IssueInputReason.String != "permission_unknown" {
				t.Errorf("stored issue_input_reason = %+v, want permission_unknown", run.IssueInputReason)
			}
			if run.AutoApprove || !slices.Equal(run.AutoApproveBlockedReasons, wantBlocked) {
				t.Errorf("stored auto_approve = %t, blocked reasons = %q, want false and %q", run.AutoApprove, run.AutoApproveBlockedReasons, wantBlocked)
			}
		})
	}
}
