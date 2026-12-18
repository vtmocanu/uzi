package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// worker_eval_wall_livedb_test.go is the wire contract of GET and POST /api/worker/runs/{id}/eval-wall (issue
// #5142) through the real worker router against a real Postgres: the exact response and error shapes, every
// stale-claim fence, and the delivery rows an acknowledgement settles. Skipped unless UZI_TEST_DATABASE_URL points
// at a throwaway database; run via ./e2e/run-store-it.sh.

// The trial's wall deadline is pinned: the run is claimed at a fixed instant, so the deadline is that instant plus
// the eval's 7200 s limit, with a microsecond fraction no formatter can drop silently.
const (
	evalWallClaimedAt = "2030-01-02T03:04:05.123456Z"
	evalWallBase      = "2030-01-02T05:04:05.123456Z" // claimed + 7200 s
	evalWallPlus600   = "2030-01-02T05:14:05.123456Z"
	evalWallPlus1200  = "2030-01-02T05:24:05.123456Z"
)

type evalWallRoute struct {
	t       *testing.T
	pool    *pgxpool.Pool
	q       *store.Queries
	router  http.Handler
	owner   uuid.UUID
	repo    uuid.UUID
	worker  uuid.UUID
	token   string
	nonce   string
	evalID  uuid.UUID
	trialID uuid.UUID
	runID   uuid.UUID
}

func newEvalWallRouteEnv(t *testing.T) (*pgxpool.Pool, *store.Queries, http.Handler) {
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
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := store.New(pool)
	svc := workersvc.New(q, newHandlerTestBox(t), workersvc.Params{CustodyHoldLimit: defaultCustodyLimit()})
	svc.SetTxBeginner(pool)
	h := &Handler{q: q, wsvc: svc}
	return pool, q, h.WorkerRoutes(mw.NewLimiter(100000, time.Minute, nil))
}

// newEvalWallRoute seeds an owner, repo, worker (with a registration nonce) and one running eval whose single trial
// is claimed by that worker at generation 1. When stamp is set the trial's deadline is stamped at evalWallBase.
func newEvalWallRoute(t *testing.T, stamp bool) *evalWallRoute {
	t.Helper()
	pool, q, router := newEvalWallRouteEnv(t)
	f := &evalWallRoute{t: t, pool: pool, q: q, router: router}
	f.owner = cliSeedUser(t, pool, false)
	f.repo = cliSeedOwnedRepo(t, pool, f.owner)
	f.worker, f.token, f.nonce = f.seedWorker(f.owner)

	ctx := t.Context()
	e, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: f.owner, RepoID: f.repo, IdempotencyKey: "eval-wall-" + uuid.NewString(), IssueIid: 9,
		IssueDigest: strings.Repeat("a", 64), BaseSha: strings.Repeat("b", 40),
		MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: e.ID, OwnerUserID: f.owner, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	candidate, err := q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{EvalID: e.ID, Label: "a", Harness: "claude", Model: "sonnet", Trials: 1})
	if err != nil {
		t.Fatal(err)
	}
	trial, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	trial, err = q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trial.ID, OwnerUserID: f.owner})
	if err != nil || !trial.RunID.Valid {
		t.Fatalf("admit trial: run=%v error=%v", trial.RunID, err)
	}
	f.evalID, f.trialID, f.runID = e.ID, trial.ID, uuid.UUID(trial.RunID.Bytes)
	cliMustExec(t, pool, `UPDATE runs SET status = 'running', worker_id = $2, claim_generation = 1,
	    claimed_at = $3::timestamptz, started_at = now(), first_started_at = now() WHERE id = $1`, f.runID, f.worker, evalWallClaimedAt)
	if stamp {
		if _, err := q.StampEvalTrialDeadline(ctx, trial.RunID); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// seedWorker inserts a worker of user with its own token and registration nonce.
func (f *evalWallRoute) seedWorker(user uuid.UUID) (id uuid.UUID, token, nonce string) {
	f.t.Helper()
	id, token, nonce = uuid.New(), uuid.NewString(), "nonce-"+uuid.NewString()
	cliMustExec(f.t, f.pool, `INSERT INTO workers (id, user_id, name, token_hash, status, snapshot_register_nonce)
	    VALUES ($1, $2, $3, $4, 'online', $5)`, id, user, id.String(), jointoken.Hash(token), nonce)
	return id, token, nonce
}

// extend appends one ledger row and moves the stamped running trial, recording the pending delivery, the way the
// owner's extend does (single trial and no concurrent writer, so no locks are needed here).
func (f *evalWallRoute) extend(seconds int32, key string) {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	var total int32
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(seconds), 0)::int FROM eval_wall_extensions WHERE eval_id = $1`, f.evalID).Scan(&total); err != nil {
		f.t.Fatal(err)
	}
	ext, err := q.CreateEvalWallExtension(ctx, store.CreateEvalWallExtensionParams{
		EvalID: f.evalID, Seconds: seconds, WallSecondsAfter: 7200 + total + seconds, IdempotencyKey: key, CreatedBy: f.owner,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	moved, err := q.ExtendEvalTrialWalls(ctx, store.ExtendEvalTrialWallsParams{Seconds: seconds, EvalID: f.evalID, LockedTrialIds: []uuid.UUID{f.trialID}})
	if err != nil || len(moved) != 1 {
		f.t.Fatalf("move deadline: %d rows (%v)", len(moved), err)
	}
	if err := q.CreateEvalWallExtensionDeliveries(ctx, store.CreateEvalWallExtensionDeliveriesParams{ExtensionID: ext.ID, EvalID: f.evalID, TrialIds: []uuid.UUID{f.trialID}}); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
}

// states is the trial's delivery states in target-deadline order.
func (f *evalWallRoute) states() []string {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT state FROM eval_wall_extension_deliveries WHERE trial_id = $1 ORDER BY target_deadline_at`, f.trialID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (f *evalWallRoute) wantStates(want ...string) {
	f.t.Helper()
	if got := f.states(); strings.Join(got, ",") != strings.Join(want, ",") {
		f.t.Fatalf("delivery states = %v, want %v", got, want)
	}
}

func (f *evalWallRoute) path(runID uuid.UUID, generation, nonce string) string {
	q := url.Values{}
	if generation != "" {
		q.Set("claim_generation", generation)
	}
	if nonce != "" {
		q.Set("register_nonce", nonce)
	}
	return "/api/worker/runs/" + runID.String() + "/eval-wall?" + q.Encode()
}

func (f *evalWallRoute) do(method, target, token, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func (f *evalWallRoute) get(generation, nonce string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.do(http.MethodGet, f.path(f.runID, generation, nonce), f.token, "")
}

func (f *evalWallRoute) post(body string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.do(http.MethodPost, "/api/worker/runs/"+f.runID.String()+"/eval-wall", f.token, body)
}

func (f *evalWallRoute) ackBody(armed string, refused string) string {
	body := fmt.Sprintf(`{"claim_generation":1,"register_nonce":%q,"armed_deadline_at":%q`, f.nonce, armed)
	if refused != "" {
		body += fmt.Sprintf(`,"refused_deadline_at":%q`, refused)
	}
	return body + "}"
}

// wantError asserts the exact error envelope: status, the {"error","reason"} key set and the reason.
func wantEvalWallError(t *testing.T, rec *httptest.ResponseRecorder, status int, reason string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, status, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body) != 2 || body["error"] == "" || body["reason"] != reason {
		t.Fatalf("body = %s, want {error, reason:%q}", rec.Body.String(), reason)
	}
}

// claimPayloadDeadline is the wall_deadline_at the claim payload serializes for the trial's stored deadline.
func (f *evalWallRoute) claimPayloadDeadline() string {
	f.t.Helper()
	trial, err := f.q.GetEvalTrialByRun(f.t.Context(), pgconv.UUID(f.runID))
	if err != nil || !trial.WallDeadlineAt.Valid {
		f.t.Fatalf("trial deadline = %v (%v)", trial.WallDeadlineAt, err)
	}
	raw, err := json.Marshal(workersvc.ClaimEvalTrial{WallDeadlineAt: trial.WallDeadlineAt.Time.UTC()})
	if err != nil {
		f.t.Fatal(err)
	}
	var wire struct {
		WallDeadlineAt string `json:"wall_deadline_at"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		f.t.Fatal(err)
	}
	return wire.WallDeadlineAt
}

func TestWorkerEvalWallGetLiveDB(t *testing.T) {
	t.Run("a held stamped claim reads its deadline", func(t *testing.T) {
		f := newEvalWallRoute(t, true)
		rec := f.get("1", f.nonce)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || len(raw) != 3 {
			t.Fatalf("body = %s (%v), want exactly deadline_at, claim_generation, ack_requested", rec.Body.String(), err)
		}
		if string(raw["deadline_at"]) != `"`+evalWallBase+`"` || string(raw["claim_generation"]) != "1" || string(raw["ack_requested"]) != "false" {
			t.Fatalf("body = %s, want deadline_at %s, claim_generation 1, ack_requested false", rec.Body.String(), evalWallBase)
		}
		if want := f.claimPayloadDeadline(); string(raw["deadline_at"]) != `"`+want+`"` {
			t.Fatalf("deadline_at = %s, want the claim payload's %q byte for byte", raw["deadline_at"], want)
		}
	})

	t.Run("a pending extension asks for an acknowledgement until it is applied", func(t *testing.T) {
		f := newEvalWallRoute(t, true)
		f.extend(600, "k1")
		rec := f.get("1", f.nonce)
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"deadline_at":"`+evalWallPlus600+`","claim_generation":1,"ack_requested":true}` {
			t.Fatalf("status = %d, body = %s, want the moved deadline with ack_requested true", rec.Code, rec.Body.String())
		}
		if ack := f.post(f.ackBody(evalWallPlus600, "")); ack.Code != http.StatusNoContent {
			t.Fatalf("ack status = %d, body = %s", ack.Code, ack.Body.String())
		}
		rec = f.get("1", f.nonce)
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"deadline_at":"`+evalWallPlus600+`","claim_generation":1,"ack_requested":false}` {
			t.Fatalf("status = %d, body = %s, want ack_requested false once applied", rec.Code, rec.Body.String())
		}
	})

	t.Run("only a pending delivery of this generation asks for an acknowledgement", func(t *testing.T) {
		f := newEvalWallRoute(t, true)
		f.extend(600, "k1")
		const wantFalse = `{"deadline_at":"` + evalWallPlus600 + `","claim_generation":1,"ack_requested":false}`
		cliMustExec(t, f.pool, `UPDATE eval_wall_extension_deliveries SET claim_generation = 2 WHERE trial_id = $1`, f.trialID)
		if rec := f.get("1", f.nonce); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != wantFalse {
			t.Fatalf("another generation: status = %d, body = %s, want ack_requested false", rec.Code, rec.Body.String())
		}
		cliMustExec(t, f.pool, `UPDATE eval_wall_extension_deliveries SET claim_generation = 1, state = 'failed', resolved_at = now() WHERE trial_id = $1`, f.trialID)
		if rec := f.get("1", f.nonce); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != wantFalse {
			t.Fatalf("failed row: status = %d, body = %s, want ack_requested false", rec.Code, rec.Body.String())
		}
	})

	t.Run("a stale or foreign claim is 409 stale_claim", func(t *testing.T) {
		f := newEvalWallRoute(t, true)
		_, otherToken, otherNonce := f.seedWorker(f.owner)
		foreignUser := cliSeedUser(t, f.pool, false)
		_, foreignToken, foreignNonce := f.seedWorker(foreignUser)
		chat := uuid.New()
		cliMustExec(t, f.pool, `INSERT INTO runs (id, user_id, kind, issue_title, issue_description, status, worker_id, claim_generation)
		    VALUES ($1, $2, 'chat', 't', 'd', 'running', $3, 1)`, chat, f.owner, f.worker)
		for _, tc := range []struct {
			name   string
			target string
			token  string
		}{
			{"another generation", f.path(f.runID, "2", f.nonce), f.token},
			{"a stale registration nonce", f.path(f.runID, "1", "nonce-old"), f.token},
			{"no registration nonce", f.path(f.runID, "1", ""), f.token},
			{"another worker of the same owner", f.path(f.runID, "1", otherNonce), otherToken},
			{"another owner's worker", f.path(f.runID, "1", foreignNonce), foreignToken},
			{"a run that is not an eval trial", f.path(chat, "1", f.nonce), f.token},
			{"an unknown run", f.path(uuid.New(), "1", f.nonce), f.token},
		} {
			t.Log(tc.name)
			wantEvalWallError(t, f.do(http.MethodGet, tc.target, tc.token, ""), http.StatusConflict, "stale_claim")
		}
	})

	t.Run("a claim that is not held is 409 stale_claim", func(t *testing.T) {
		for _, tc := range []struct{ name, sql string }{
			{"queued run", `UPDATE runs SET status = 'queued' WHERE id = $1`},
			{"released claim", `UPDATE runs SET claim_released_at = now() WHERE id = $1`},
			{"stopped run", `UPDATE runs SET stop_kind = 'cancelled' WHERE id = $1`},
			{"another holder", `UPDATE runs SET worker_id = (SELECT id FROM workers WHERE user_id = runs.user_id AND id <> runs.worker_id LIMIT 1) WHERE id = $1`},
			{"terminal run", `UPDATE runs SET status = 'failed' WHERE id = $1`},
			{"trial no longer running", `UPDATE eval_trials SET status = 'cancelled', finished_at = now() WHERE run_id = $1`},
			{"eval no longer running", `UPDATE evals SET status = 'cancelled', finished_at = now() WHERE id = (SELECT eval_id FROM eval_trials WHERE run_id = $1)`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newEvalWallRoute(t, true)
				f.seedWorker(f.owner)
				cliMustExec(t, f.pool, tc.sql, f.runID)
				wantEvalWallError(t, f.get("1", f.nonce), http.StatusConflict, "stale_claim")
			})
		}
		for _, status := range []string{"claimed", "limit_wait"} {
			t.Run("a "+status+" run is held", func(t *testing.T) {
				f := newEvalWallRoute(t, true)
				cliMustExec(t, f.pool, `UPDATE runs SET status = $2 WHERE id = $1`, f.runID, status)
				if rec := f.get("1", f.nonce); rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("an unstamped trial is 409 stale_claim", func(t *testing.T) {
		f := newEvalWallRoute(t, false)
		wantEvalWallError(t, f.get("1", f.nonce), http.StatusConflict, "stale_claim")
	})

	t.Run("a malformed query is 400", func(t *testing.T) {
		f := newEvalWallRoute(t, true)
		for _, generation := range []string{"", "0", "-1", "abc", "1.5"} {
			wantEvalWallError(t, f.get(generation, f.nonce), http.StatusBadRequest, "claim_generation_required")
		}
		if rec := f.do(http.MethodGet, "/api/worker/runs/not-a-uuid/eval-wall?claim_generation=1", f.token, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 for a malformed run id", rec.Code)
		}
	})

	t.Run("an unauthenticated request is 401", func(t *testing.T) {
		f := newEvalWallRoute(t, true)
		if rec := f.do(http.MethodGet, f.path(f.runID, "1", f.nonce), "", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})
}

func TestWorkerEvalWallAckLiveDB(t *testing.T) {
	// Two extensions give the trial two pending deliveries: targets +600 s and +1200 s over the base deadline,
	// which is also the current deadline once both are recorded.
	twoExtensions := func(t *testing.T) *evalWallRoute {
		f := newEvalWallRoute(t, true)
		f.extend(600, "k1")
		f.extend(600, "k2")
		f.wantStates("pending", "pending")
		return f
	}

	for _, tc := range []struct {
		name           string
		armed, refused string
		want           []string
	}{
		{"armed the first target applies only that row", evalWallPlus600, "", []string{"applied", "pending"}},
		{"armed the current deadline applies every row", evalWallPlus1200, "", []string{"applied", "applied"}},
		{"armed the base deadline changes nothing", evalWallBase, "", []string{"pending", "pending"}},
		{"refused the first target fails only that row", evalWallBase, evalWallPlus600, []string{"failed", "pending"}},
		{"refused the current deadline fails every row", evalWallBase, evalWallPlus1200, []string{"failed", "failed"}},
		{"armed the first and refused the second applies one and fails one", evalWallPlus600, evalWallPlus1200, []string{"applied", "failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := twoExtensions(t)
			rec := f.post(f.ackBody(tc.armed, tc.refused))
			if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
				t.Fatalf("status = %d, body = %q, want 204 with no body", rec.Code, rec.Body.String())
			}
			f.wantStates(tc.want...)
			// A replay of an acknowledged request is 204 and changes nothing.
			if replay := f.post(f.ackBody(tc.armed, tc.refused)); replay.Code != http.StatusNoContent {
				t.Fatalf("replay status = %d, body = %s", replay.Code, replay.Body.String())
			}
			f.wantStates(tc.want...)
		})
	}

	t.Run("a later acknowledgement never rewrites a resolved row", func(t *testing.T) {
		f := twoExtensions(t)
		if rec := f.post(f.ackBody(evalWallPlus600, "")); rec.Code != http.StatusNoContent {
			t.Fatalf("first ack status = %d, body = %s", rec.Code, rec.Body.String())
		}
		f.wantStates("applied", "pending")
		if rec := f.post(f.ackBody(evalWallBase, evalWallPlus1200)); rec.Code != http.StatusNoContent {
			t.Fatalf("second ack status = %d, body = %s", rec.Code, rec.Body.String())
		}
		f.wantStates("applied", "failed")
	})

	t.Run("a stale or foreign claim is 409 stale_claim and changes nothing", func(t *testing.T) {
		f := twoExtensions(t)
		_, otherToken, otherNonce := f.seedWorker(f.owner)
		_, foreignToken, foreignNonce := f.seedWorker(cliSeedUser(t, f.pool, false))
		target := "/api/worker/runs/" + f.runID.String() + "/eval-wall"
		body := func(generation int, nonce string) string {
			return fmt.Sprintf(`{"claim_generation":%d,"register_nonce":%q,"armed_deadline_at":%q}`, generation, nonce, evalWallPlus1200)
		}
		for _, tc := range []struct {
			name, token, body string
		}{
			{"another generation", f.token, body(2, f.nonce)},
			{"a stale registration nonce", f.token, body(1, "nonce-old")},
			{"no registration nonce", f.token, `{"claim_generation":1,"armed_deadline_at":"` + evalWallPlus1200 + `"}`},
			{"another worker of the same owner", otherToken, body(1, otherNonce)},
			{"another owner's worker", foreignToken, body(1, foreignNonce)},
		} {
			t.Log(tc.name)
			wantEvalWallError(t, f.do(http.MethodPost, target, tc.token, tc.body), http.StatusConflict, "stale_claim")
		}
		f.wantStates("pending", "pending")
		cliMustExec(t, f.pool, `UPDATE runs SET claim_released_at = now() WHERE id = $1`, f.runID)
		wantEvalWallError(t, f.post(f.ackBody(evalWallPlus1200, "")), http.StatusConflict, "stale_claim")
		f.wantStates("pending", "pending")
	})

	t.Run("an impossible deadline is 400 and changes nothing", func(t *testing.T) {
		f := twoExtensions(t)
		later := "2030-01-02T05:24:05.123457Z" // one microsecond past the current deadline
		for _, tc := range []struct {
			name, body, reason string
		}{
			{"armed later than the current deadline", f.ackBody(later, ""), "deadline_later_than_current"},
			{"refused later than the current deadline", f.ackBody(evalWallPlus600, later), "deadline_later_than_current"},
			{"refused equal to armed", f.ackBody(evalWallPlus600, evalWallPlus600), "refused_not_after_armed"},
			{"refused before armed", f.ackBody(evalWallPlus1200, evalWallPlus600), "refused_not_after_armed"},
			{"refused within the same microsecond as armed", f.ackBody("2030-01-02T05:14:05.123456Z", "2030-01-02T05:14:05.123456999Z"), "refused_not_after_armed"},
			{"armed not a time", f.ackBody("soon", ""), "invalid_deadline"},
			{"refused not a time", f.ackBody(evalWallBase, "later"), "invalid_deadline"},
			{"no armed deadline", fmt.Sprintf(`{"claim_generation":1,"register_nonce":%q}`, f.nonce), "invalid_deadline"},
			{"no claim generation", fmt.Sprintf(`{"register_nonce":%q,"armed_deadline_at":%q}`, f.nonce, evalWallBase), "claim_generation_required"},
		} {
			t.Log(tc.name)
			wantEvalWallError(t, f.post(tc.body), http.StatusBadRequest, tc.reason)
		}
		f.wantStates("pending", "pending")
	})

	t.Run("a malformed body is 400 and changes nothing", func(t *testing.T) {
		f := twoExtensions(t)
		for _, body := range []string{
			``, `not json`, `[]`,
			fmt.Sprintf(`{"claim_generation":1,"register_nonce":%q,"armed_deadline_at":%q,"extra":true}`, f.nonce, evalWallBase),
			fmt.Sprintf(`{"claim_generation":"1","register_nonce":%q,"armed_deadline_at":%q}`, f.nonce, evalWallBase),
			f.ackBody(evalWallBase, "") + f.ackBody(evalWallBase, ""),
		} {
			if rec := f.post(body); rec.Code != http.StatusBadRequest {
				t.Fatalf("body %q: status = %d (%s), want 400", body, rec.Code, rec.Body.String())
			}
		}
		oversized := fmt.Sprintf(`{"claim_generation":1,"register_nonce":%q,"armed_deadline_at":%q}`, strings.Repeat("n", 5000), evalWallBase)
		if rec := f.post(oversized); rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized body: status = %d (%s), want 413", rec.Code, rec.Body.String())
		}
		f.wantStates("pending", "pending")
	})

	t.Run("an unauthenticated request is 401", func(t *testing.T) {
		f := twoExtensions(t)
		if rec := f.do(http.MethodPost, "/api/worker/runs/"+f.runID.String()+"/eval-wall", "", f.ackBody(evalWallBase, "")); rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})
}
