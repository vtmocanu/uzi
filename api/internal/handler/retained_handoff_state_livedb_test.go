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

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// TestWorkerStateRetainedHandoffTypedBodiesLiveDB drives the REAL worker route for issue #4158:
// the two typed 409 refusals ({applied:false, run, reason}) and the typed 400 shape/skew
// refusals, each leaving the run row untouched.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.
func TestWorkerStateRetainedHandoffTypedBodiesLiveDB(t *testing.T) {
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
	exec(`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, userID, fmt.Sprintf("handoff4158-%s@e2e", userID))
	exec(`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	      VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, connID, userID, []byte{0x1})
	exec(`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
	      VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', 'main', true)`, repoID, connID, uniq(repoID), fmt.Sprintf("g/r-%s", repoID))

	tokens := map[uuid.UUID]string{}
	newWorker := func(caps []string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		token, hash, err := jointoken.Generate()
		if err != nil {
			t.Fatal(err)
		}
		tokens[id] = token
		exec(`INSERT INTO workers (id, user_id, name, token_hash, protocol_capabilities) VALUES ($1, $2, $3, $4, $5)`,
			id, userID, "handoff-"+id.String()[:8], hash, caps)
		return id
	}
	newRun := func(worker uuid.UUID, gated bool) uuid.UUID {
		t.Helper()
		id := uuid.New()
		exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status, worker_id,
		        claim_generation, auto_approve, plan_source, session_id, plan_cross_check_gated)
		      VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'running', $5, 1, false, 'agent', 'sess', $6)`, id, userID, repoID, uniq(id), worker, gated)
		return id
	}
	post := func(worker, run uuid.UUID, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/worker/runs/"+run.String()+"/state", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokens[worker])
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	status := func(run uuid.UUID) string {
		var s string
		if err := pool.QueryRow(ctx, `SELECT status || '/' || gate_refusal_count FROM runs WHERE id = $1`, run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	capable := []string{capability.InputReceiptsV1, capability.GateRevisionV1, capability.RetainedGateHandoffV1}
	pending := `{"status":"running","claim_generation":1,"require_no_switch_pending":true}`

	t.Run("switch_pending is a typed 409 with the run and nothing written", func(t *testing.T) {
		worker := newWorker(capable)
		run := newRun(worker, false)
		exec(`UPDATE runs SET credential_switch_requested_at = now(), credential_switch_generation = 1 WHERE id = $1`, run)
		rec := post(worker, run, pending)
		out := handoffBody(t, rec)
		if rec.Code != http.StatusConflict || out["reason"] != "switch_pending" || out["applied"] != false || out["run"] == nil {
			t.Fatalf("flagged running = %d %s, want 409 {applied:false, run, reason:switch_pending}", rec.Code, rec.Body.String())
		}
		if got := status(run); got != "running/0" {
			t.Fatalf("row = %s, want untouched running/0", got)
		}
		// Control: the same stamp does not stop an unflagged report.
		if rec := post(worker, run, `{"status":"running","claim_generation":1}`); rec.Code != http.StatusOK {
			t.Fatalf("unflagged running = %d %s, want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("retained_handoff_refused is a typed 409 with no write and no count", func(t *testing.T) {
		worker := newWorker(capable)
		run := newRun(worker, true)
		unseen := uuid.New()
		body := `{"status":"awaiting_approval","claim_generation":1,"session_id":"sess","presentation_id":"` + unseen.String() +
			`","plan_md":"# Plan","required_capabilities":[],"required_tools":[],"require_claimed_source":true}`
		rec := post(worker, run, body)
		out := handoffBody(t, rec)
		if rec.Code != http.StatusConflict || out["reason"] != "retained_handoff_refused" || out["applied"] != false || out["run"] == nil {
			t.Fatalf("flagged presentation = %d %s, want 409 {applied:false, run, reason:retained_handoff_refused}", rec.Code, rec.Body.String())
		}
		if got := status(run); got != "running/0" {
			t.Fatalf("row = %s, want untouched running/0", got)
		}
	})

	t.Run("shape and skew are typed 400s", func(t *testing.T) {
		worker := newWorker(capable)
		run := newRun(worker, false)
		for name, body := range map[string]string{
			"extra registration evidence": `{"status":"running","claim_generation":1,"require_no_switch_pending":true,"registration_evidence":{}}`,
			"extra iteration":             `{"status":"running","claim_generation":1,"require_no_switch_pending":true,"iteration_count":1}`,
		} {
			rec := post(worker, run, body)
			out := handoffBody(t, rec)
			if rec.Code != http.StatusBadRequest || out["reason"] != "retained_handoff_shape" {
				t.Fatalf("%s = %d %s, want 400 retained_handoff_shape", name, rec.Code, rec.Body.String())
			}
		}
		old := newWorker([]string{capability.InputReceiptsV1, capability.GateRevisionV1})
		oldRun := newRun(old, false)
		rec := post(old, oldRun, pending)
		if out := handoffBody(t, rec); rec.Code != http.StatusBadRequest || out["reason"] != "retained_handoff_shape" {
			t.Fatalf("flag from a worker without the capability = %d %s, want 400 retained_handoff_shape", rec.Code, rec.Body.String())
		}
		if got := status(oldRun); got != "running/0" {
			t.Fatalf("row = %s", got)
		}
	})
}

func handoffBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}
