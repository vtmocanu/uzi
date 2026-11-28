//go:build analyticsevidence

package store_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Issue #4747 (F2) fixture: the plan-stage cross_checks INSERT of evSeedQuality must never place a
// plan decided_at after evNowRFC, even for a lead created close to evNowRFC. The test seeds one
// lead run created ten minutes before evNowRFC, runs the plan INSERT on it alone and checks the
// round-1 created_at and decided_at bounds. Apart from the migrations openAnalyticsViewsDB applies,
// it leaves nothing behind: everything, including the temp table, happens inside a transaction
// that is rolled back. Run, against a throwaway database
// (the marker is checked first, as in the other evidence tests):
//
//	cd api && UZI_ANALYTICS_PLAN_EVIDENCE=1 UZI_TEST_DATABASE_URL=... \
//	  go test -tags analyticsevidence -count=1 -v \
//	  -run TestAnalyticsEvidenceSeedPlanDecidedLiveDB ./internal/store
func TestAnalyticsEvidenceSeedPlanDecidedLiveDB(t *testing.T) {
	if os.Getenv("UZI_ANALYTICS_PLAN_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_PLAN_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Fatal("UZI_TEST_DATABASE_URL not set; the evidence harness needs a throwaway database")
	}
	pmRequireThrowawayDB(context.Background(), t, dsn)
	ctx, pool := openAnalyticsViewsDB(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(conn.Release)
	now, err := time.Parse(time.RFC3339, evNowRFC)
	if err != nil {
		t.Fatalf("now: %v", err)
	}

	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _, _ = conn.Exec(context.Background(), "ROLLBACK") }()

	userID, connID, repoID, runID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	projectID := int64(uuid.New().ID())
	issueIID := int32(uuid.New().ID() & 0x7fffffff)
	steps := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, []any{userID, "evfix-" + uuid.NewString() + "@e2e"}},
		{`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		  VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, '\x01'::bytea)`, []any{connID, userID}},
		{`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
		  VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/evfix', 'main', true)`, []any{repoID, connID, projectID, "g/evfix-" + uuid.NewString()}},
		{`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, created_at,
		                   finished_at, status_since, harness)
		  VALUES ($1, $2, $3, $4, 't', 'd', 'completed', 'issue', TIMESTAMPTZ '` + evNowRFC + `' - interval '10 minutes',
		          TIMESTAMPTZ '` + evNowRFC + `' - interval '5 minutes', TIMESTAMPTZ '` + evNowRFC + `' - interval '5 minutes', 'claude')`,
			[]any{runID, userID, repoID, issueIID}},
	}
	for _, s := range steps {
		if _, err := conn.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("fixture insert %.80q: %v", s.sql, err)
		}
	}
	// hr = 60 gives n = 2 plan rounds; hc >= 350 gives no code stage. Round 1 is always revise
	// (k < n), so it is never pending.
	if _, err := conn.Exec(ctx, fmt.Sprintf(`CREATE TEMP TABLE ev_lead AS
		SELECT id, created_at, harness, 0 AS hp, 1000 AS hc, 60 AS hr FROM runs WHERE id = '%s'`, runID), pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatalf("create ev_lead: %v", err)
	}

	var planInsert string
	matches := 0
	for _, s := range evSeedQuality {
		if strings.Contains(s, "INSERT INTO cross_checks (lead_run_id, stage, round") && strings.Contains(s, "'plan'") {
			planInsert = s
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("found %d plan cross_checks INSERTs in evSeedQuality, want exactly 1", matches)
	}
	if _, err := conn.Exec(ctx, planInsert, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatalf("plan cross_checks insert: %v", err)
	}

	var createdAt, decidedAt time.Time
	if err := conn.QueryRow(ctx, `SELECT created_at, decided_at FROM cross_checks WHERE lead_run_id = $1 AND stage = 'plan' AND round = 1`, runID).Scan(&createdAt, &decidedAt); err != nil {
		t.Fatalf("read plan round 1: %v", err)
	}
	t.Logf("plan round 1: created_at=%s decided_at=%s evNowRFC=%s", createdAt.UTC().Format(time.RFC3339), decidedAt.UTC().Format(time.RFC3339), evNowRFC)

	if decidedAt.After(now.Add(-time.Second)) {
		t.Errorf("decided_at %s is after evNowRFC %s minus 1s (bound decided_at <= evNowRFC - 1s broken)", decidedAt.UTC().Format(time.RFC3339), evNowRFC)
	}
	if decidedAt.Before(createdAt) {
		t.Errorf("decided_at %s is before created_at %s (bound decided_at >= created_at broken)", decidedAt.UTC().Format(time.RFC3339), createdAt.UTC().Format(time.RFC3339))
	}
	if createdAt.After(now.Add(-time.Minute)) {
		t.Errorf("created_at %s is after evNowRFC %s minus 1min (bound created_at <= evNowRFC - 1min broken)", createdAt.UTC().Format(time.RFC3339), evNowRFC)
	}
}
