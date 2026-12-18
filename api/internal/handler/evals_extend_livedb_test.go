package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5142: POST /api/evals/{id}/extend and the wall fields of the eval view, through the real router and
// the real evalsvc. Run via ./e2e/run-store-it.sh with UZI_STORE_IT_PKG=handler.

// evalExtendRouter is the real router over a handler whose rollout flag is set as asked, with a ceiling well
// above the fixtures' walls.
func evalExtendRouter(t *testing.T, fixture *Handler, pool *pgxpool.Pool, enabled bool) http.Handler {
	t.Helper()
	cfg := fixture.cfg
	cfg.EvalWallExtendEnabled = enabled
	cfg.RunWallCeiling = 72 * time.Hour
	h := New(pool, fixture.q, cfg, fixture.box, forgesvc.New(fixture.q, fixture.box, time.Second, nil), fixture.wsvc, nil, fixture.hub, fixture.settings)
	lim := mw.NewLimiter(1000, time.Minute, nil)
	return h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)
}

// evalExtendSeed is a running one-trial eval whose trial runs on an online worker advertising caps, claimed
// sixty seconds ago with its wall stamped, as the worker's claim finish leaves it.
func evalExtendSeed(t *testing.T, pool *pgxpool.Pool, q *store.Queries, owner, repo uuid.UUID, key string, caps []string) (evalID, trialID uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	eval, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: owner, RepoID: repo, IdempotencyKey: key, IssueIid: 9, IssueDigest: strings.Repeat("a", 64),
		BaseSha: strings.Repeat("b", 40), MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
	})
	if err != nil {
		t.Fatalf("create eval: %v", err)
	}
	if _, err := q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: eval.ID, OwnerUserID: owner, Revision: 1}); err != nil {
		t.Fatalf("confirm eval: %v", err)
	}
	candidate, err := q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{
		EvalID: eval.ID, Label: "a", Harness: "claude", Model: "sonnet", Effort: "medium", Trials: 1,
	})
	if err != nil {
		t.Fatalf("create candidate: %v", err)
	}
	trial, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		t.Fatalf("create trial: %v", err)
	}
	trial, err = q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trial.ID, OwnerUserID: owner})
	if err != nil || !trial.RunID.Valid {
		t.Fatalf("admit trial: %+v, %v", trial, err)
	}
	worker := uuid.New()
	cliMustExec(t, pool, `INSERT INTO workers (id,user_id,name,token_hash,status,protocol_capabilities)
		VALUES ($1,$2,$3,$4,'online',$5)`, worker, owner, "extend-"+worker.String(), worker[:], caps)
	cliMustExec(t, pool, `UPDATE runs SET status='running', worker_id=$2, claim_generation=1,
		claimed_at=clock_timestamp()-interval '60 seconds', started_at=clock_timestamp(), first_started_at=clock_timestamp()
		WHERE id=$1`, uuid.UUID(trial.RunID.Bytes), worker)
	if stamped, err := q.StampEvalTrialDeadline(ctx, trial.RunID); err != nil || !stamped.Valid {
		t.Fatalf("stamp trial wall: %v, %v", stamped, err)
	}
	return eval.ID, trial.ID
}

func evalExtendLedger(t *testing.T, pool *pgxpool.Pool, evalID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM eval_wall_extensions WHERE eval_id=$1`, evalID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEvalExtendRoutesLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	enabled := evalExtendRouter(t, fixture, pool, true)
	disabled := evalExtendRouter(t, fixture, pool, false)

	owner := cliSeedUser(t, pool, false)
	foreign := cliSeedUser(t, pool, false)
	admin := cliSeedUser(t, pool, true)
	repo := cliSeedOwnedRepo(t, pool, owner)
	ownerToken := cliMintToken(t, pool, owner, "user")
	readOnlyToken := cliMintToken(t, pool, owner, "admin_ro")
	foreignToken := cliMintToken(t, pool, foreign, "user")
	adminToken := cliMintToken(t, pool, admin, "admin_ro")
	ownerJWT := cliMintJWT(t, pool, owner)
	capable := []string{capability.EvalTrialV1, capability.EvalWallExtendV1}

	evalID, trialID := evalExtendSeed(t, pool, fixture.q, owner, repo, "extend-routes", capable)
	path := "/api/evals/" + evalID.String() + "/extend"
	body := func(seconds int, key string) string {
		return fmt.Sprintf(`{"seconds":%d,"idempotency_key":%q}`, seconds, key)
	}
	assertStatus := func(t *testing.T, rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, want, rec.Body.String())
		}
	}
	type refusalBody struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
		Limit  *int64 `json:"limit_seconds"`
		Room   *int64 `json:"room_seconds"`
	}
	wantRefusal := func(t *testing.T, rec *httptest.ResponseRecorder, status int, reason string) refusalBody {
		t.Helper()
		assertStatus(t, rec, status)
		var got refusalBody
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Reason != reason || got.Error == "" {
			t.Fatalf("body = %s (%v), want reason %q and a message", rec.Body.String(), err, reason)
		}
		return got
	}

	t.Run("no credential, a stranger and another admin's read-only token write nothing", func(t *testing.T) {
		rec := httptest.NewRecorder()
		enabled.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body(3600, "denied"))))
		assertStatus(t, rec, http.StatusUnauthorized)
		assertStatus(t, bearerReqBody(enabled, http.MethodPost, path, foreignToken, body(3600, "denied")), http.StatusNotFound)
		wantRefusal(t, bearerReqBody(enabled, http.MethodPost, path, adminToken, body(3600, "denied")), http.StatusNotFound, evalsvc.ErrNotFound.Error())
		if n := evalExtendLedger(t, pool, evalID); n != 0 {
			t.Fatalf("ledger rows = %d, want 0", n)
		}
	})
	t.Run("a session cookie without the CSRF header is refused", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body(3600, "no-csrf")))
		req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: ownerJWT}) //nolint:gosec // The test sends a session cookie to httptest.
		rec := httptest.NewRecorder()
		enabled.ServeHTTP(rec, req)
		assertStatus(t, rec, http.StatusForbidden)
		if n := evalExtendLedger(t, pool, evalID); n != 0 {
			t.Fatalf("ledger rows = %d, want 0", n)
		}
	})
	t.Run("an unusable request is a 400 and writes nothing", func(t *testing.T) {
		for name, raw := range map[string]string{
			"below the floor":      body(59, "k"),
			"no key":               `{"seconds":3600}`,
			"an empty key":         body(3600, ""),
			"a key over 256 bytes": body(3600, strings.Repeat("k", 257)),
			"no body":              "",
			"an unknown field":     `{"seconds":3600,"idempotency_key":"k","extra":1}`,
			"seconds as a string":  `{"seconds":"3600","idempotency_key":"k"}`,
			"trailing JSON":        body(3600, "k") + ` {}`,
		} {
			got := wantRefusal(t, bearerReqBody(enabled, http.MethodPost, path, ownerToken, raw), http.StatusBadRequest, evalsvc.ErrInvalidRequest.Error())
			if got.Limit != nil || got.Room != nil {
				t.Errorf("%s: a 400 names a limit: %+v", name, got)
			}
		}
		assertStatus(t, bearerReqBody(enabled, http.MethodPost, "/api/evals/not-a-uuid/extend", ownerToken, body(3600, "k")), http.StatusBadRequest)
		if n := evalExtendLedger(t, pool, evalID); n != 0 {
			t.Fatalf("ledger rows = %d, want 0", n)
		}
	})
	t.Run("the owner's bearer token extends and a replay returns the same view", func(t *testing.T) {
		rec := bearerReqBody(enabled, http.MethodPost, path, ownerToken, body(3600, "first"))
		assertStatus(t, rec, http.StatusOK)
		var view evalsvc.View
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.ID != evalID || len(view.WallExtensions) != 1 ||
			view.WallExtensions[0].Seconds != 3600 || view.WallExtensions[0].WallSecondsAfter != 10800 || view.EffectiveTrialWallSeconds != 10800 {
			t.Fatalf("view = %s (%v)", rec.Body.String(), err)
		}
		if len(view.Trials) != 1 || view.Trials[0].ID != trialID || view.Trials[0].TimeLimit == nil || view.Trials[0].TimeLimit.WallSeconds != 10800 {
			t.Fatalf("trial time limit = %s", rec.Body.String())
		}
		// While the rollout flag is off a replay of an accepted key is still answered, a new key is not.
		replay := bearerReqBody(disabled, http.MethodPost, path, ownerToken, body(3600, "first"))
		assertStatus(t, replay, http.StatusOK)
		var again evalsvc.View
		if err := json.Unmarshal(replay.Body.Bytes(), &again); err != nil || len(again.WallExtensions) != 1 || again.WallExtensions[0].ID != view.WallExtensions[0].ID {
			t.Fatalf("replay = %s (%v)", replay.Body.String(), err)
		}
		wantRefusal(t, bearerReqBody(disabled, http.MethodPost, path, ownerToken, body(3600, "new-key")), http.StatusConflict, evalsvc.ReasonExtendDisabled)
		if n := evalExtendLedger(t, pool, evalID); n != 1 {
			t.Fatalf("ledger rows = %d, want 1", n)
		}
	})
	t.Run("a session cookie with the CSRF header extends", func(t *testing.T) {
		rec := cookieReq(t, enabled, http.MethodPost, path, ownerJWT, body(1800, "cookie"))
		assertStatus(t, rec, http.StatusOK)
		var view evalsvc.View
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || len(view.WallExtensions) != 2 || view.EffectiveTrialWallSeconds != 12600 {
			t.Fatalf("view = %s (%v)", rec.Body.String(), err)
		}
	})
	t.Run("the owner's read-only token extends the owner's eval", func(t *testing.T) {
		evalRO, _ := evalExtendSeed(t, pool, fixture.q, owner, repo, "extend-admin-ro", capable)
		rec := bearerReqBody(enabled, http.MethodPost, "/api/evals/"+evalRO.String()+"/extend", readOnlyToken, body(3600, "ro"))
		assertStatus(t, rec, http.StatusOK)
		var view evalsvc.View
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.ID != evalRO || len(view.WallExtensions) != 1 || view.EffectiveTrialWallSeconds != 10800 {
			t.Fatalf("view = %s (%v)", rec.Body.String(), err)
		}
		if n := evalExtendLedger(t, pool, evalRO); n != 1 {
			t.Fatalf("ledger rows = %d, want 1", n)
		}
	})
	t.Run("an admin's read-only token extends the admin's own eval", func(t *testing.T) {
		adminRepo := cliSeedOwnedRepo(t, pool, admin)
		adminEval, _ := evalExtendSeed(t, pool, fixture.q, admin, adminRepo, "extend-admin-own", capable)
		rec := bearerReqBody(enabled, http.MethodPost, "/api/evals/"+adminEval.String()+"/extend", adminToken, body(3600, "admin-own"))
		assertStatus(t, rec, http.StatusOK)
		var view evalsvc.View
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.ID != adminEval || len(view.WallExtensions) != 1 || view.EffectiveTrialWallSeconds != 10800 {
			t.Fatalf("view = %s (%v)", rec.Body.String(), err)
		}
		if n := evalExtendLedger(t, pool, adminEval); n != 1 {
			t.Fatalf("ledger rows = %d, want 1", n)
		}
	})
	t.Run("a different amount under an accepted key is a conflict", func(t *testing.T) {
		wantRefusal(t, bearerReqBody(enabled, http.MethodPost, path, ownerToken, body(3660, "first")), http.StatusConflict, evalsvc.ErrIdempotencyConflict.Error())
	})
	t.Run("a refusal carries its reason, limit and room", func(t *testing.T) {
		got := wantRefusal(t, bearerReqBody(enabled, http.MethodPost, path, ownerToken, body(57601, "over")), http.StatusConflict, evalsvc.ReasonExtendOverCap)
		if got.Limit == nil || *got.Limit != 57600 || got.Room == nil || *got.Room != 57600 {
			t.Fatalf("over-cap refusal = %+v, want limit 57600 and room 57600", got)
		}
		if n := evalExtendLedger(t, pool, evalID); n != 2 {
			t.Fatalf("ledger rows = %d, want the two accepted requests", n)
		}
	})
	t.Run("an eval that is no longer running is a state conflict", func(t *testing.T) {
		grading, _ := evalExtendSeed(t, pool, fixture.q, owner, repo, "extend-grading", capable)
		cliMustExec(t, pool, `UPDATE evals SET status='grading' WHERE id=$1`, grading)
		wantRefusal(t, bearerReqBody(enabled, http.MethodPost, "/api/evals/"+grading.String()+"/extend", ownerToken, body(3600, "k")),
			http.StatusConflict, "eval_state_conflict")
		if n := evalExtendLedger(t, pool, grading); n != 0 {
			t.Fatalf("ledger rows = %d, want 0", n)
		}
	})
	t.Run("a worker without the capability refuses with its reason and no limit", func(t *testing.T) {
		legacy, _ := evalExtendSeed(t, pool, fixture.q, owner, repo, "extend-legacy", []string{capability.EvalTrialV1})
		got := wantRefusal(t, bearerReqBody(enabled, http.MethodPost, "/api/evals/"+legacy.String()+"/extend", ownerToken, body(3600, "k")),
			http.StatusConflict, evalsvc.ReasonExtendWorkerUnsupported)
		if got.Limit != nil || got.Room != nil {
			t.Fatalf("worker refusal names a limit: %+v", got)
		}
		if n := evalExtendLedger(t, pool, legacy); n != 0 {
			t.Fatalf("ledger rows = %d, want 0", n)
		}
	})
}

// The eval view carries the extension ledger, the effective wall, the warning threshold and each running trial's
// time limit, under their wire names.
func TestEvalViewWallFieldsLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	router := evalExtendRouter(t, fixture, pool, true)
	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	token := cliMintToken(t, pool, owner, "user")
	evalID, trialID := evalExtendSeed(t, pool, fixture.q, owner, repo, "extend-view", []string{capability.EvalTrialV1, capability.EvalWallExtendV1})
	path := "/api/evals/" + evalID.String()

	type timeLimit map[string]json.RawMessage
	read := func(t *testing.T) (view map[string]json.RawMessage, limit timeLimit) {
		t.Helper()
		rec := bearerReq(router, http.MethodGet, path, token)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatalf("view: %v: %s", err, rec.Body.String())
		}
		var trials []struct {
			ID        uuid.UUID `json:"id"`
			TimeLimit timeLimit `json:"time_limit"`
		}
		if err := json.Unmarshal(view["trials"], &trials); err != nil || len(trials) != 1 || trials[0].ID != trialID {
			t.Fatalf("trials = %s (%v)", view["trials"], err)
		}
		return view, trials[0].TimeLimit
	}
	want := func(t *testing.T, fields map[string]json.RawMessage, what, key, value string) {
		t.Helper()
		if got, ok := fields[key]; !ok || string(got) != value {
			t.Fatalf("%s %q = %s (present %t), want %s", what, key, got, ok, value)
		}
	}

	view, limit := read(t)
	want(t, view, "view", "wall_extensions", "[]")
	want(t, view, "view", "effective_trial_wall_seconds", "7200")
	want(t, view, "view", "near_limit_percent", "85")
	if limit == nil {
		t.Fatal("a running stamped trial has no time_limit")
	}
	want(t, limit, "time_limit", "wall_seconds", "7200")
	want(t, limit, "time_limit", "used_percent", "0")
	want(t, limit, "time_limit", "near_limit", "false")
	for _, key := range []string{"started_at", "deadline_at"} {
		var at time.Time
		if err := json.Unmarshal(limit[key], &at); err != nil || at.IsZero() {
			t.Fatalf("time_limit.%s = %s (%v), want a timestamp", key, limit[key], err)
		}
	}
	if _, ok := limit["extension_delivery"]; ok {
		t.Fatalf("time_limit.extension_delivery = %s before any extension, want it absent", limit["extension_delivery"])
	}

	if rec := bearerReqBody(router, http.MethodPost, path+"/extend", token, `{"seconds":3600,"idempotency_key":"view"}`); rec.Code != http.StatusOK {
		t.Fatalf("extend = %d: %s", rec.Code, rec.Body.String())
	}
	view, limit = read(t)
	want(t, view, "view", "effective_trial_wall_seconds", "10800")
	var extensions []map[string]json.RawMessage
	if err := json.Unmarshal(view["wall_extensions"], &extensions); err != nil || len(extensions) != 1 {
		t.Fatalf("wall_extensions = %s (%v)", view["wall_extensions"], err)
	}
	want(t, extensions[0], "wall_extensions[0]", "seconds", "3600")
	want(t, extensions[0], "wall_extensions[0]", "wall_seconds_after", "10800")
	want(t, extensions[0], "wall_extensions[0]", "delivery", `"pending"`)
	for _, key := range []string{"id", "created_at"} {
		if len(extensions[0][key]) == 0 {
			t.Errorf("wall_extensions[0].%s is missing", key)
		}
	}
	want(t, limit, "time_limit", "wall_seconds", "10800")
	want(t, limit, "time_limit", "extension_delivery", `"pending"`)
}
