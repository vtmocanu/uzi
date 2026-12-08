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
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// TestPlanApprovalExpiryWireLiveDB (issue #5068) drives the REAL worker /state, /inputs and
// /ownership routes and the owner /inputs route: the plan_approval_expired report is applied with
// terminal_outcome plan_expiry and replays, every refusal has its 409 {applied:false, reason}, a
// stale claim keeps stale_claim, a malformed report is a 400, an owner verdict that lost the race
// is a 409 plan_expired, and an owner cancel reads terminal_outcome owner_cancel.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.
func TestPlanApprovalExpiryWireLiveDB(t *testing.T) {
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
	lim := mw.NewLimiter(100000, time.Minute, nil)
	ownerRouter := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)
	workerRouter := h.WorkerRoutes(mw.NewLimiter(100000, time.Minute, nil))

	uniq := func(id uuid.UUID) int64 { return int64(binary.BigEndian.Uint64(id[:8]) >> 1) }
	owner, connID, repoID, workerID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	cliMustExec(t, pool, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, owner, fmt.Sprintf("pewire-%s@e2e", owner))
	cliMustExec(t, pool, `INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	      VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, connID, owner, []byte{0x1})
	cliMustExec(t, pool, `INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
	      VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', 'main', true)`, repoID, connID, uniq(repoID), fmt.Sprintf("g/pewire-%s", repoID))
	workerToken, tokenHash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO workers (id, user_id, name, token_hash, status, last_heartbeat_at, protocol_capabilities)
	      VALUES ($1, $2, $3, $4, 'online', now(), $5)`, workerID, owner, "pewire-"+workerID.String()[:8], tokenHash, []string{capability.InputReceiptsV1})
	uzc := cliMintToken(t, pool, owner, clitoken.ScopeUser)

	worker := func(runID uuid.UUID, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/worker/runs/"+runID.String()+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+workerToken)
		rec := httptest.NewRecorder()
		workerRouter.ServeHTTP(rec, req)
		var out map[string]any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode %s %s %q: %v", method, path, rec.Body.String(), err)
			}
		}
		return rec.Code, out
	}
	ownerPost := func(runID uuid.UUID, body string) (int, map[string]any) {
		t.Helper()
		rec := bearerReqBody(ownerRouter, http.MethodPost, "/api/runs/"+runID.String()+"/inputs", uzc, body)
		var out map[string]any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode owner input %q: %v", rec.Body.String(), err)
			}
		}
		return rec.Code, out
	}
	newGated := func() uuid.UUID {
		t.Helper()
		runID := uuid.New()
		cliMustExec(t, pool, `INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status, worker_id,
		        claim_generation, auto_approve, plan_source, session_id, gate_revision)
		      VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'awaiting_approval', $5, 1, false, 'agent', 'sess', 1)`, runID, owner, repoID, uniq(runID), workerID)
		return runID
	}
	const expiryBody = `{"status":"plan_approval_expired","claim_generation":1,"messages_through_seq":0,"plan_approval_expiry":{"gate_revision":1}}`
	runStatus := func(out map[string]any) string {
		run, _ := out["run"].(map[string]any)
		s, _ := run["status"].(string)
		return s
	}

	t.Run("applied: 200, terminal_outcome plan_expiry, replays, and the late owner verdict is plan_expired", func(t *testing.T) {
		runID := newGated()
		code, out := worker(runID, http.MethodPost, "/state", expiryBody)
		if code != http.StatusOK || out["applied"] != true || out["terminal_outcome"] != "plan_expiry" || out["disposition"] != "plan_approval_expired" || runStatus(out) != "cancelled" {
			t.Fatalf("expiry = (%d, %v), want applied cancelled with terminal_outcome plan_expiry", code, out)
		}
		code2, out2 := worker(runID, http.MethodPost, "/state", expiryBody)
		if code2 != http.StatusOK || out2["applied"] != true || out2["terminal_outcome"] != "plan_expiry" {
			t.Fatalf("replay = (%d, %v), want the same applied answer", code2, out2)
		}
		// A terminal report onto the cancelled run also carries the provenance.
		code3, out3 := worker(runID, http.MethodPost, "/state", `{"status":"failed","claim_generation":1}`)
		if code3 != http.StatusConflict || out3["terminal_outcome"] != "plan_expiry" {
			t.Fatalf("failed report onto the expired run = (%d, %v), want 409 with terminal_outcome plan_expiry", code3, out3)
		}
		// The /inputs terminal_cancelled reply and the ownership probe expose it.
		ic, in := worker(runID, http.MethodGet, "/inputs?claim_generation=1", "")
		sig, _ := in["terminal_cancelled"].(map[string]any)
		if _, nested := sig["terminal_outcome"]; ic != http.StatusOK || in["terminal_outcome"] != "plan_expiry" || sig == nil || nested {
			t.Fatalf("inputs = (%d, %v), want terminal_cancelled with terminal_outcome plan_expiry", ic, in)
		}
		oc, own := worker(runID, http.MethodGet, "/ownership", "")
		if oc != http.StatusOK || own["plan_expired"] != true || own["status"] != "cancelled" {
			t.Fatalf("ownership = (%d, %v), want plan_expired true", oc, own)
		}
		// Every late owner verdict is a typed 409 plan_expired (a cancel finds the run finished).
		for _, kind := range []string{"approve_plan", "revise_plan", "reject_plan"} {
			c, o := ownerPost(runID, fmt.Sprintf(`{"kind":%q,"body":"late","expected_gate_revision":1}`, kind))
			if c != http.StatusConflict || o["reason"] != "plan_expired" {
				t.Fatalf("late %s = (%d, %v), want 409 plan_expired", kind, c, o)
			}
			if msg, _ := o["error"].(string); !strings.Contains(msg, "The plan approval expired") {
				t.Fatalf("late %s error text = %q", kind, msg)
			}
		}
		if c, o := ownerPost(runID, `{"kind":"cancel"}`); c != http.StatusConflict {
			t.Fatalf("late cancel = (%d, %v), want 409", c, o)
		}
	})

	t.Run("refusals are 409 {applied:false, reason}", func(t *testing.T) {
		wantRefusal := func(what string, runID uuid.UUID, body, reason string) {
			t.Helper()
			code, out := worker(runID, http.MethodPost, "/state", body)
			if code != http.StatusConflict || out["applied"] != false || out["reason"] != reason {
				t.Fatalf("%s: (%d, applied %v, reason %v), want 409 applied false reason %q: %v", what, code, out["applied"], out["reason"], reason, out)
			}
			if _, has := out["terminal_outcome"]; has {
				t.Fatalf("%s: a live run must not carry terminal_outcome: %v", what, out)
			}
		}
		wantRefusal("another revision", newGated(), strings.Replace(expiryBody, `"gate_revision":1`, `"gate_revision":2`, 1), "gate_changed")
		wantRefusal("another status", func() uuid.UUID {
			id := newGated()
			cliMustExec(t, pool, `UPDATE runs SET status = 'running' WHERE id = $1`, id)
			return id
		}(), expiryBody, "gate_changed")
		reject := newGated()
		if c, o := ownerPost(reject, `{"kind":"reject_plan","body":"no"}`); c != http.StatusAccepted && c != http.StatusOK {
			t.Fatalf("owner reject = (%d, %v)", c, o)
		}
		wantRefusal("owner reject stamped first", reject, expiryBody, "owner_verdict")
		approve := newGated()
		if c, o := ownerPost(approve, `{"kind":"approve_plan","body":"go"}`); c != http.StatusAccepted && c != http.StatusOK {
			t.Fatalf("owner approve = (%d, %v)", c, o)
		}
		wantRefusal("approve committed first", approve, expiryBody, "verdict_pending")
		cliMustExec(t, pool, `UPDATE workers SET protocol_capabilities = '{}' WHERE id = $1`, workerID)
		wantRefusal("worker without receipts", newGated(), expiryBody, "expiry_refused")
		cliMustExec(t, pool, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, workerID, []string{capability.InputReceiptsV1})
	})

	t.Run("a superseded claim keeps the stale_claim disposition", func(t *testing.T) {
		runID := newGated()
		code, out := worker(runID, http.MethodPost, "/state", strings.Replace(expiryBody, `"claim_generation":1`, `"claim_generation":2`, 1))
		if code != http.StatusConflict || out["disposition"] != "stale_claim" {
			t.Fatalf("stale expiry = (%d, %v), want 409 stale_claim", code, out)
		}
		if _, has := out["reason"]; has {
			t.Fatalf("a stale claim must not carry a refusal reason: %v", out)
		}
	})

	t.Run("a malformed report is a 400", func(t *testing.T) {
		runID := newGated()
		for _, body := range []string{
			`{"status":"plan_approval_expired","claim_generation":1,"messages_through_seq":0}`,
			`{"status":"plan_approval_expired","claim_generation":1,"messages_through_seq":0,"plan_approval_expiry":{"gate_revision":0}}`,
			`{"status":"plan_approval_expired","messages_through_seq":0,"plan_approval_expiry":{"gate_revision":1}}`,
			`{"status":"plan_approval_expired","claim_generation":1,"plan_approval_expiry":{"gate_revision":1}}`,
			`{"status":"running","claim_generation":1,"plan_approval_expiry":{"gate_revision":1}}`,
		} {
			code, out := worker(runID, http.MethodPost, "/state", body)
			if code != http.StatusBadRequest {
				t.Fatalf("malformed %s = (%d, %v), want 400", body, code, out)
			}
			if msg, _ := out["error"].(string); !strings.Contains(msg, "plan_approval_expired") {
				t.Fatalf("400 text %q does not list plan_approval_expired", msg)
			}
		}
	})

	t.Run("an owner cancel reads terminal_outcome owner_cancel", func(t *testing.T) {
		runID := newGated()
		cliMustExec(t, pool, `UPDATE workers SET last_heartbeat_at = NULL, status = 'offline' WHERE id = $1`, workerID)
		defer cliMustExec(t, pool, `UPDATE workers SET last_heartbeat_at = now(), status = 'online' WHERE id = $1`, workerID)
		if c, o := ownerPost(runID, `{"kind":"cancel"}`); c != http.StatusAccepted && c != http.StatusOK {
			t.Fatalf("owner cancel = (%d, %v)", c, o)
		}
		code, out := worker(runID, http.MethodPost, "/state", `{"status":"failed","claim_generation":1}`)
		if code != http.StatusConflict || out["terminal_outcome"] != "owner_cancel" {
			t.Fatalf("failed report onto the owner-cancelled run = (%d, %v), want terminal_outcome owner_cancel", code, out)
		}
		ic, in := worker(runID, http.MethodGet, "/inputs?claim_generation=1", "")
		if ic != http.StatusOK || in["terminal_outcome"] != "owner_cancel" {
			t.Fatalf("inputs = (%d, %v), want terminal_outcome owner_cancel", ic, in)
		}
		if oc, own := worker(runID, http.MethodGet, "/ownership", ""); oc != http.StatusOK || own["plan_expired"] != false {
			t.Fatalf("ownership = (%d, %v), want plan_expired false", oc, own)
		}
	})
}
