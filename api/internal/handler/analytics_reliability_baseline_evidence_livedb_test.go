//go:build analyticsevidence

package handler

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4898: delivery-figure baseline evidence for the Reliability response. This is evidence
// collection, not a gate. It is compiled only with -tags analyticsevidence (the CI LiveDB sweep
// never selects it) and runs only with UZI_RELIABILITY_BASELINE_EVIDENCE=1 and
// UZI_RELIABILITY_BASELINE_OUT=<dir>, against a database that carries the throwaway marker row
// (e2e/test-database-marker.sql); the marker is checked before anything migrates or writes.
//
// The file compiles against the base commit of the change and against the change: it reads only raw
// response bytes and uses helpers that exist on both sides, never a DTO field or a store function
// of the change. The seed is explicit SQL with constant identities and a fixed clock, so two
// databases seeded by it hold the same rows. Run it once on each side with its own database and
// compare the written files after removing only the top-level supporting_failures member.
//
//	cd api && UZI_RELIABILITY_BASELINE_EVIDENCE=1 UZI_RELIABILITY_BASELINE_OUT=<dir> \
//	  UZI_TEST_DATABASE_URL=... go test -count=1 -p 1 -tags analyticsevidence \
//	  -run '^TestReliabilityBaselineEvidenceLiveDB$' -v ./internal/handler

const blNowRFC = "2026-11-20T12:00:00Z"

// blID is the constant identity of the n-th seeded row of a table.
func blID(table, n int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("48980000-%04d-4000-8000-%012d", table, n))
}

// Table numbers of blID.
const (
	blUsers = iota + 1
	blConns
	blRepos
	blRuns
)

// blRun is one seeded run. Terminal runs end an hour after they were created.
type blRun struct {
	n       int
	user    uuid.UUID
	repo    uuid.UUID // uuid.Nil for chat and judge
	kind    string
	status  string
	origin  string // fail_origin, "" is NULL
	harness string
	ago     time.Duration // created this long before the fixed clock
	target  int           // run number of the target of a judge or cross_check, 0 for none
}

func TestReliabilityBaselineEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_RELIABILITY_BASELINE_EVIDENCE") != "1" {
		t.Skip("set UZI_RELIABILITY_BASELINE_EVIDENCE=1 to run the Reliability baseline evidence")
	}
	out := os.Getenv("UZI_RELIABILITY_BASELINE_OUT")
	if out == "" {
		t.Fatal("UZI_RELIABILITY_BASELINE_OUT is not set; it names the directory the response bodies are written to")
	}
	// The marker is checked before the fixture migrates the database or anything is written.
	rdRequireThrowaway(t)
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("create %s: %v", out, err)
	}

	// The fixture's year only names its year-clear; the seed is dated by blNowRFC instead, and its
	// rows (fixed identities, users outside the fixture's own cleanup) stay in the database. The
	// admin all-users request and the stored documents read every user's rows, so the base and
	// change outputs are comparable only when each side runs on its own freshly created database.
	f := newAnFixture(t, 2098)
	now, err := time.Parse(time.RFC3339, blNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	f.now = now
	ctx := context.Background()

	owner, other, admin := blID(blUsers, 1), blID(blUsers, 2), blID(blUsers, 3)
	repoOwner, repoOther := blID(blRepos, 1), blID(blRepos, 2)
	blSeed(t, f, now, owner, other, admin, repoOwner, repoOther)

	ownerJWT, adminJWT := cliMintJWT(t, f.pool, owner), cliMintJWT(t, f.pool, admin)
	u := owner.String()
	for _, r := range []struct{ name, path, jwt string }{
		{"live_owner_30d", "/api/analytics/reliability?window=30d", ownerJWT},
		{"live_owner_all", "/api/analytics/reliability?window=all", ownerJWT},
		{"live_owner_cross_check_30d", "/api/analytics/reliability?kind=cross_check&window=30d", ownerJWT},
		{"live_admin_user_all", "/api/admin/analytics/reliability?user=" + u + "&window=all", adminJWT},
		{"live_admin_all_users_30d", "/api/admin/analytics/reliability?window=30d", adminJWT},
	} {
		rec := cookieReq(t, f.router, http.MethodGet, r.path, r.jwt, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %s = %d %.300s, want 200", r.name, r.path, rec.Code, rec.Body.String())
		}
		blWrite(t, out, r.name, rec.Body.Bytes())
	}

	// The stored admin all-users all-time Reliability documents, every variant, built on one snapshot.
	sess := apOpenSession(t, f)
	var docs []store.AnalyticsPrecomputedDoc
	if err := sess.RunBuild(ctx, func(ctx context.Context, s *store.AnalyticsSnapshot, _ int64) error {
		var berr error
		docs, berr = buildAllTimeDocs(ctx, s, now, analytics.SectionReliability, 0)
		return berr
	}); err != nil {
		t.Fatalf("build stored reliability documents: %v", err)
	}
	if len(docs) != 5 {
		t.Fatalf("the stored build returned %d documents, want the five Reliability variants", len(docs))
	}
	for _, d := range docs {
		blWrite(t, out, "stored_"+strings.NewReplacer("=", "-", "&", "_").Replace(d.Key), d.Document)
	}
	apCloseOK(t, sess)
	t.Logf("wrote %d live bodies and %d stored documents to %s", 5, len(docs), out)
}

func blWrite(t *testing.T, dir, name string, body []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".json"), body, 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// blSeed replaces the constant-identity seed rows with their fixed content. It deletes only rows
// with the seed's own constant ids, so it is repeatable and touches nothing else.
func blSeed(t *testing.T, f *anFixture, now time.Time, owner, other, admin, repoOwner, repoOther uuid.UUID) {
	t.Helper()
	conn1, conn2 := blID(blConns, 1), blID(blConns, 2)
	for _, u := range []struct {
		id    uuid.UUID
		email string
		admin bool
	}{
		{owner, "bl4898-owner@e2e.test", false},
		{other, "bl4898-other@e2e.test", false},
		{admin, "bl4898-admin@e2e.test", true},
	} {
		cliMustExec(t, f.pool,
			`INSERT INTO users (id, email, password_hash, is_admin, vault_mode) VALUES ($1, $2, 'x', $3, 'unprotected')
			 ON CONFLICT (id) DO NOTHING`, u.id, u.email, u.admin)
	}
	for _, c := range []struct{ id, user uuid.UUID }{{conn1, owner}, {conn2, other}} {
		cliMustExec(t, f.pool,
			`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
			 VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3) ON CONFLICT (id) DO NOTHING`, c.id, c.user, []byte{0x1})
	}
	for i, r := range []struct {
		id, conn uuid.UUID
		path     string
	}{{repoOwner, conn1, "bl4898/repo-owner"}, {repoOther, conn2, "bl4898/repo-other"}} {
		cliMustExec(t, f.pool,
			`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
			 VALUES ($1, $2, $3, $4, 'https://forge.e2e/x', 'main', true) ON CONFLICT (id) DO NOTHING`, r.id, r.conn, 4898000+i, r.path)
	}

	day := 24 * time.Hour
	hour := time.Hour
	runs := []blRun{
		// Delivery runs of the owner: inside and outside the 30-day window, several outcomes.
		{n: 1, user: owner, repo: repoOwner, kind: "issue", status: "completed", harness: "claude", ago: 2 * day},
		{n: 2, user: owner, repo: repoOwner, kind: "issue", status: "failed", origin: "agent_failure", harness: "claude", ago: 5 * day},
		{n: 3, user: owner, repo: repoOwner, kind: "issue", status: "cancelled", harness: "codex", ago: 9 * day},
		{n: 4, user: owner, repo: repoOwner, kind: "issue", status: "completed", harness: "claude", ago: 60 * day},
		{n: 5, user: owner, repo: repoOwner, kind: "issue", status: "failed", origin: "worker_lost", harness: "codex", ago: 100 * day},
		{n: 6, user: owner, repo: repoOwner, kind: "issue", status: "failed", origin: "plan_rejected", harness: "claude", ago: 11 * day},
		// Delivery runs of the other user.
		{n: 7, user: other, repo: repoOther, kind: "issue", status: "completed", harness: "claude", ago: 3 * day},
		{n: 8, user: other, repo: repoOther, kind: "issue", status: "failed", origin: "agent_failure", harness: "claude", ago: 6 * day},
		// Supporting runs of the owner.
		{n: 20, user: owner, repo: repoOwner, kind: "cross_check", status: "failed", origin: "agent_failure", harness: "claude", ago: 3 * day, target: 1},
		{n: 21, user: owner, repo: repoOwner, kind: "cross_check", status: "failed", origin: "worker_lost", harness: "codex", ago: 80 * day, target: 4},
		{n: 22, user: owner, repo: repoOwner, kind: "cross_check", status: "completed", harness: "claude", ago: 4 * day, target: 1},
		{n: 23, user: owner, kind: "judge", status: "failed", origin: "agent_failure", harness: "claude", ago: 2 * day, target: 1},
		{n: 24, user: owner, kind: "judge", status: "failed", origin: "plan_rejected", harness: "claude", ago: 8 * day, target: 1},
		{n: 25, user: owner, kind: "chat", status: "failed", origin: "agent_failure", harness: "claude", ago: 1 * day},
		{n: 26, user: owner, repo: repoOwner, kind: "eval_trial", status: "failed", origin: "agent_failure", harness: "claude", ago: 6 * day},
		{n: 27, user: owner, repo: repoOwner, kind: "eval_grade", status: "failed", origin: "agent_failure", harness: "claude", ago: 7 * day},
		// Supporting runs of the other user.
		{n: 30, user: other, repo: repoOther, kind: "cross_check", status: "failed", origin: "agent_failure", harness: "claude", ago: 1 * day, target: 7},
		{n: 31, user: other, kind: "chat", status: "failed", origin: "worker_lost", harness: "claude", ago: 12 * hour},
	}
	ids := make([]uuid.UUID, 0, len(runs))
	for _, r := range runs {
		ids = append(ids, blID(blRuns, r.n))
	}
	cliMustExec(t, f.pool, `DELETE FROM runs WHERE id = ANY($1)`, ids)

	// Insert targets before the runs that point at them: delivery runs have the lowest numbers.
	for _, r := range runs {
		created := now.Add(-r.ago)
		var repo, target, origin any
		report, budget := false, any(nil)
		if r.repo != uuid.Nil {
			repo = r.repo
		}
		if r.target != 0 {
			target = blID(blRuns, r.target)
		}
		if r.origin != "" {
			origin = r.origin
		}
		var iid any
		switch r.kind {
		case "issue":
			iid = 4898000 + r.n
		case "cross_check":
			report, budget = true, 600
		case "eval_trial", "eval_grade":
			report = true
		}
		cliMustExec(t, f.pool,
			`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, created_at, status_since,
			                   finished_at, harness, fail_origin, target_run_id, report_only, budget_wall_seconds)
			 VALUES ($1, $2, $3, $4, 't', 'd', $5, $6, $7, $8, $8, $9, $10, $11, $12, $13)`,
			blID(blRuns, r.n), r.user, repo, iid, r.status, r.kind, created, created.Add(time.Hour), r.harness, origin, target, report, budget)
	}
}
