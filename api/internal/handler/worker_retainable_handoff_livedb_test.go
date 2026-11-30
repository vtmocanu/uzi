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
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// TestWorkerRetainableHandoffFencesLiveDB drives the REAL worker route for issue #4158: the opt-in
// require_no_switch_pending and require_claimed_source fences answer 409 {run, reason} with no
// stale_claim disposition, and the shape violations answer 400.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.
func TestWorkerRetainableHandoffFencesLiveDB(t *testing.T) {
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
	svc := workersvc.New(q, box, workersvc.Params{CustodyHoldLimit: defaultCustodyLimit(), RunGateRefusalMax: 3})
	svc.SetTxBeginner(pool)
	h := &Handler{pool: pool, q: q, box: box, wsvc: svc}
	router := h.WorkerRoutes(mw.NewLimiter(1000, time.Minute, nil))

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	uniq := func(id uuid.UUID) int64 { return int64(binary.BigEndian.Uint64(id[:8]) >> 1) }
	userID, connID, repoID := uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, userID, fmt.Sprintf("retain4158-%s@e2e", userID))
	exec(`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	      VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, connID, userID, []byte{0x1})
	exec(`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
	      VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', 'main', true)`, repoID, connID, uniq(repoID), fmt.Sprintf("g/r-%s", repoID))
	workerID := uuid.New()
	token, hash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workers (id, user_id, name, token_hash, protocol_capabilities) VALUES ($1, $2, $3, $4, $5)`,
		workerID, userID, "retain4158-"+workerID.String()[:8], hash,
		[]string{capability.InputReceiptsV1, capability.GateRevisionV1, capability.GateRetainableV1})
	newRun := func() uuid.UUID {
		t.Helper()
		id := uuid.New()
		exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status, worker_id,
		        claim_generation, auto_approve, plan_source, session_id)
		      VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'running', $5, 1, false, 'agent', 'sess')`, id, userID, repoID, uniq(id), workerID)
		return id
	}
	state := func(run uuid.UUID, body string, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/worker/runs/"+run.String()+"/state", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("POST /state %s status %d want %d: %s", body, rec.Code, want, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		return out
	}
	gate := func(pid uuid.UUID, flag bool) string {
		body := `{"status":"awaiting_approval","plan_md":"# Plan","session_id":"sess","claim_generation":1,"presentation_id":"` + pid.String() + `"`
		if flag {
			body += `,"require_claimed_source":true`
		}
		return body + "}"
	}
	requireRefusal := func(out map[string]any, reason string) {
		t.Helper()
		if out["reason"] != reason || out["run"] == nil {
			t.Fatalf("409 body = %v, want reason %q with the run", out, reason)
		}
		if _, has := out["disposition"]; has {
			t.Fatalf("409 body carries a stale_claim disposition: %v", out)
		}
	}

	t.Run("require_claimed_source", func(t *testing.T) {
		run := newRun()
		a := uuid.New()
		state(run, gate(a, false), http.StatusOK)
		exec(`UPDATE runs SET status = 'claimed' WHERE id = $1`, run)

		if out := state(run, gate(a, true), http.StatusOK); out["gate_revision"] != float64(1) {
			t.Fatalf("flagged retain ACK = %v, want gate_revision 1", out)
		}
		requireRefusal(state(run, gate(uuid.New(), true), http.StatusConflict), "represent_not_retainable")
		exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, run)
		requireRefusal(state(run, gate(a, true), http.StatusConflict), "represent_source_not_claimed")
		// The flag without a presentation id is a shape error, not a refusal.
		state(run, `{"status":"awaiting_approval","plan_md":"# Plan","claim_generation":1,"require_claimed_source":true}`, http.StatusBadRequest)
	})

	t.Run("require_no_switch_pending", func(t *testing.T) {
		run := newRun()
		exec(`UPDATE runs SET auto_approve = true WHERE id = $1`, run)
		if n, err := q.StampHeldCredentialSwitch(ctx, store.StampHeldCredentialSwitchParams{
			Generation: pgtype.Int8{Int64: 1, Valid: true}, ID: run, UserID: userID, WorkerID: pgconv.UUID(workerID)}); err != nil || n != 1 {
			t.Fatalf("stamp = %d, %v", n, err)
		}
		requireRefusal(state(run, `{"status":"running","claim_generation":1,"require_no_switch_pending":true}`, http.StatusConflict), "running_switch_pending")
		state(run, `{"status":"running","claim_generation":1}`, http.StatusOK)
		// The flag on a report without a generation is a shape error.
		state(run, `{"status":"running","require_no_switch_pending":true}`, http.StatusBadRequest)
	})
}
