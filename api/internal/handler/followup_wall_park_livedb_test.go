package handler

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// TestFollowupWallParkWireLiveDB (issue #5233) drives the REAL worker /state route for an
// interactive task whose flight was wall-parked (paused, budget_exhausted) or wall-parked and then
// extended (queued at the planning-wall marker). The flight's late stamped awaiting_followup, and
// the failed report a shipped worker journals after a generic refusal, are answered 409 with the
// top-level disposition stale_claim and the unchanged run, so a shipped worker stops quietly through
// its existing stale-claim handling. Every other refusal keeps its answer.
//
// The rows are seeded with literal UPDATEs, so this file overlays on a base export and fails there
// by assertion. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.
func TestFollowupWallParkWireLiveDB(t *testing.T) {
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
	box := newHandlerTestBox(t)
	svc := workersvc.New(q, box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), RunGateRefusalMax: 3, PlanMaxRevisions: 3, WorkerHeartbeatStale: time.Minute,
	})
	svc.SetTxBeginner(pool)
	h := &Handler{pool: pool, q: q, box: box, wsvc: svc, cfg: config.Config{JWTSecret: cliTestSecret, AuthTokenTTL: time.Hour}}
	workerRouter := h.WorkerRoutes(mw.NewLimiter(100000, time.Minute, nil))

	uniq := func(id uuid.UUID) int64 { return int64(binary.BigEndian.Uint64(id[:8]) >> 1) }
	owner, connID, repoID, workerID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	cliMustExec(t, pool, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, owner, fmt.Sprintf("fwpark-%s@e2e", owner))
	cliMustExec(t, pool, `INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	      VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, connID, owner, []byte{0x1})
	cliMustExec(t, pool, `INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
	      VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', 'main', true)`, repoID, connID, uniq(repoID), fmt.Sprintf("g/fwpark-%s", repoID))
	workerToken, tokenHash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO workers (id, user_id, name, token_hash, status, last_heartbeat_at)
	      VALUES ($1, $2, $3, $4, 'online', now())`, workerID, owner, "fwpark-"+workerID.String()[:8], tokenHash)

	post := func(runID uuid.UUID, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/worker/runs/"+runID.String()+"/state", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+workerToken)
		rec := httptest.NewRecorder()
		workerRouter.ServeHTTP(rec, req)
		var out map[string]any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
		}
		return rec.Code, out
	}
	rowJSON := func(runID uuid.UUID) string {
		t.Helper()
		var row string
		if err := pool.QueryRow(ctx, `SELECT row_to_json(r)::text FROM runs r WHERE id = $1`, runID).Scan(&row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	// newRun inserts an interactive task claimed by the worker at generation 1, then applies the
	// shape's literal UPDATE.
	newRun := func(shapeSQL string) uuid.UUID {
		t.Helper()
		runID := uuid.New()
		cliMustExec(t, pool, `INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status, worker_id,
		        claim_generation, auto_approve, plan_source, session_id)
		      VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'running', $5, 1, false, 'agent', 'sess')`, runID, owner, repoID, uniq(runID), workerID)
		cliMustExec(t, pool, `UPDATE runs SET kind='task', issue_iid=NULL, branch='uzi/interactive-test', interactive=true,
		        auto_approve=true, dispatched_at=now() WHERE id = $1`, runID)
		cliMustExec(t, pool, shapeSQL, runID)
		return runID
	}
	const (
		paused        = `UPDATE runs SET status='paused', hold_reason='budget_exhausted' WHERE id = $1`
		queuedMarker  = `UPDATE runs SET status='queued', planning_wall_generation=1 WHERE id = $1`
		queuedStopped = `UPDATE runs SET status='queued', planning_wall_generation=1, stop_kind='stopped' WHERE id = $1`
		queuedPubAuth = `UPDATE runs SET status='queued', publication_auth_hold_generation=1 WHERE id = $1`
		queuedBoth    = `UPDATE runs SET status='queued', planning_wall_generation=1, publication_auth_hold_generation=1 WHERE id = $1`
		cancelled     = `UPDATE runs SET status='cancelled', finished_at=now() WHERE id = $1`
		followupPark  = `{"status":"awaiting_followup","session_id":"sess","claim_generation":1}`
		oldWorkerFail = `{"status":"failed","failure_reason":"could not park the interactive task to await a follow-up (server reports paused)","fail_origin":"agent_failure","claim_generation":1}`
	)

	// requireStale expects the 409 stale_claim answer: top-level disposition, the unchanged run
	// DTO, no refusal reason, and no write.
	requireStale := func(t *testing.T, runID uuid.UUID, body, wantStatus, wantHold string) {
		t.Helper()
		before := rowJSON(runID)
		code, out := post(runID, body)
		run, _ := out["run"].(map[string]any)
		if code != http.StatusConflict || out["disposition"] != "stale_claim" || run == nil || run["status"] != wantStatus {
			t.Fatalf("(%d, %v), want 409 stale_claim carrying run status %q", code, out, wantStatus)
		}
		hold, _ := run["hold_reason"].(string)
		if hold != wantHold {
			t.Fatalf("run hold_reason = %v, want %q", run["hold_reason"], wantHold)
		}
		if _, has := out["reason"]; has {
			t.Fatalf("a stale_claim answer carries no reason: %v", out)
		}
		if after := rowJSON(runID); after != before {
			t.Fatalf("the refused report changed the row:\nbefore %s\nafter  %s", before, after)
		}
	}
	// requireGeneric expects the generic refusal: 409, no disposition, and no write.
	requireGeneric := func(t *testing.T, runID uuid.UUID, body string, wantCode int) {
		t.Helper()
		before := rowJSON(runID)
		code, out := post(runID, body)
		if code != wantCode {
			t.Fatalf("(%d, %v), want %d", code, out, wantCode)
		}
		if _, has := out["disposition"]; has {
			t.Fatalf("answered a disposition %v, want the generic refusal: %v", out["disposition"], out)
		}
		if after := rowJSON(runID); after != before {
			t.Fatalf("the refused report changed the row:\nbefore %s\nafter  %s", before, after)
		}
	}

	t.Run("followup_park_paused_wall_stale_claim", func(t *testing.T) {
		requireStale(t, newRun(paused), followupPark, "paused", "budget_exhausted")
	})
	t.Run("followup_park_queued_marker_stale_claim", func(t *testing.T) {
		requireStale(t, newRun(queuedMarker), followupPark, "queued", "")
	})
	t.Run("old_worker_failed_paused_stale_claim", func(t *testing.T) {
		requireStale(t, newRun(paused), oldWorkerFail, "paused", "budget_exhausted")
	})
	t.Run("old_worker_failed_queued_marker_stale_claim", func(t *testing.T) {
		requireStale(t, newRun(queuedMarker), oldWorkerFail, "queued", "")
	})

	// Controls: every other refusal keeps its answer.
	t.Run("control_stopped_queued_marker_generic", func(t *testing.T) {
		requireGeneric(t, newRun(queuedStopped), followupPark, http.StatusConflict)
	})
	t.Run("control_publication_auth_queued_generic", func(t *testing.T) {
		requireGeneric(t, newRun(queuedPubAuth), followupPark, http.StatusConflict)
	})
	t.Run("control_publication_auth_queued_with_marker_generic", func(t *testing.T) {
		requireGeneric(t, newRun(queuedBoth), followupPark, http.StatusConflict)
	})
	t.Run("control_cancelled_generic", func(t *testing.T) {
		requireGeneric(t, newRun(cancelled), followupPark, http.StatusConflict)
	})
	t.Run("control_non_interactive_queued_marker_400", func(t *testing.T) {
		runID := newRun(queuedMarker)
		cliMustExec(t, pool, `UPDATE runs SET interactive=false WHERE id = $1`, runID)
		requireGeneric(t, runID, followupPark, http.StatusBadRequest)
	})
}
