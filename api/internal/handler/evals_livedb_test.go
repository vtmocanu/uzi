package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/evalsvc/evalsvctest"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
)

func TestEvalPublicRoutesLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	forges := forgesvc.New(fixture.q, fixture.box, time.Second, nil)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, fixture.wsvc, nil, fixture.hub, fixture.settings)
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)

	owner := cliSeedUser(t, pool, false)
	foreign := cliSeedUser(t, pool, false)
	ownerJWT := cliMintJWT(t, pool, owner)
	ownerToken := cliMintToken(t, pool, owner, "user")
	foreignToken := cliMintToken(t, pool, foreign, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)

	evalID, candidateID, trialID := uuid.New(), uuid.New(), uuid.New()
	baseSHA := strings.Repeat("a", 40)
	patch := "diff --git a/a b/a\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(patch)))
	cliMustExec(t, pool, `INSERT INTO evals
		(id, owner_user_id, repo_id, idempotency_key, revision, issue_iid, issue_title,
		 issue_body, issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at, finished_at)
		VALUES ($1, $2, $3, 'eval-route-test', 2, 42, 'issue', '', $4, $5, 1, '{}', 'completed', now(), now())`,
		evalID, owner, repo, digest, baseSHA)
	cliMustExec(t, pool, `INSERT INTO eval_candidates
		(id, eval_id, label, harness, model, effort, trials) VALUES ($1, $2, 'a', 'claude', 'sonnet', '', 1)`, candidateID, evalID)
	cliMustExec(t, pool, `INSERT INTO eval_trials
		(id, eval_id, candidate_id, ordinal, base_sha, status, finished_at, artifact_receipt_id,
		 artifact_worker_id, artifact_claim_generation, artifact_digest, patch, patch_sha256, patch_size)
		VALUES ($1, $2, $3, 1, $4, 'completed', now(), $5, $6, 1, $7, $8, $7, $9)`,
		trialID, evalID, candidateID, baseSHA, uuid.New(), uuid.New(), digest, []byte(patch), len(patch))

	evalPath := "/api/evals/" + evalID.String()
	confirmPath := evalPath + "/confirm"
	patchPath := evalPath + "/trials/" + trialID.String() + "/patch"
	createBody := fmt.Sprintf(`{"repo_id":%q,"issue_iid":42,"idempotency_key":"create","candidates":[{"label":"a","harness":"claude","model":"sonnet","trials":1},{"label":"b","harness":"claude","model":"sonnet","trials":1}],"lead_reviewer":{"harness":"claude","model":"opus"}}`, repo.String())
	confirmBody := `{"revision":2}`
	assertStatus := func(t *testing.T, rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, want, rec.Body.String())
		}
	}

	policyPath := "/api/evals/publication/" + repo.String()
	policyBody := `{"revision":0,"draft_pr_enabled":false}`
	adminRead := cliMintToken(t, pool, owner, "admin_ro")
	assertStatus(t, bearerReq(router, http.MethodGet, policyPath, adminRead), http.StatusOK)
	// Ownership decides who may write a policy, not the credential's scope: another admin's read-only token is a
	// stranger to this repository, while that admin's own repository is theirs to configure.
	admin := cliSeedUser(t, pool, true)
	adminToken := cliMintToken(t, pool, admin, "admin_ro")
	denied := bearerReqBody(router, http.MethodPut, policyPath, adminToken, policyBody)
	assertStatus(t, denied, http.StatusNotFound)
	var deniedBody struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(denied.Body.Bytes(), &deniedBody); err != nil || deniedBody.Reason != evalsvc.ErrNotFound.Error() {
		t.Fatalf("another admin's policy write: %s (%v), want reason %q", denied.Body.String(), err, evalsvc.ErrNotFound.Error())
	}
	adminRepo := cliSeedOwnedRepo(t, pool, admin)
	adminPolicyRec := bearerReqBody(router, http.MethodPut, "/api/evals/publication/"+adminRepo.String(), adminToken, policyBody)
	assertStatus(t, adminPolicyRec, http.StatusOK)
	var adminPolicy evalsvc.PublicationPolicy
	if err := json.Unmarshal(adminPolicyRec.Body.Bytes(), &adminPolicy); err != nil || adminPolicy.Revision != 1 || adminPolicy.DraftPREnabled {
		t.Fatalf("the admin's own policy: %s (%v)", adminPolicyRec.Body.String(), err)
	}
	assertStatus(t, bearerReqBody(router, http.MethodPut, policyPath, adminRead, "malformed policy"), http.StatusBadRequest)
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/api/evals", createBody},
		{http.MethodGet, policyPath, ""},
		{http.MethodPut, policyPath, policyBody},
		{http.MethodGet, evalPath, ""},
		{http.MethodPost, confirmPath, confirmBody},
		{http.MethodGet, patchPath, ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			assertStatus(t, rec, http.StatusUnauthorized)
			assertStatus(t, bearerReqBody(router, tc.method, tc.path, foreignToken, tc.body), http.StatusNotFound)
			if tc.method == http.MethodPost || tc.method == http.MethodPut {
				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: ownerJWT}) //nolint:gosec // The test sends a session cookie to httptest.
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				assertStatus(t, rec, http.StatusForbidden)
			}
		})
	}

	rec := bearerReq(router, http.MethodGet, policyPath, ownerToken)
	assertStatus(t, rec, http.StatusOK)
	var policy evalsvc.PublicationPolicy
	if err := json.Unmarshal(rec.Body.Bytes(), &policy); err != nil || policy.RepoID != repo || policy.Revision != 0 || !policy.DraftPREnabled {
		t.Fatalf("default policy: %s (%v)", rec.Body.String(), err)
	}
	rec = bearerReqBody(router, http.MethodPut, policyPath, ownerToken, policyBody)
	assertStatus(t, rec, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &policy); err != nil || policy.Revision != 1 || policy.DraftPREnabled {
		t.Fatalf("updated policy: %s (%v)", rec.Body.String(), err)
	}
	assertStatus(t, bearerReqBody(router, http.MethodPut, policyPath, ownerToken, policyBody), http.StatusConflict)
	assertStatus(t, bearerReqBody(router, http.MethodPut, policyPath, ownerToken, `{"draft_pr_enabled":true}`), http.StatusBadRequest)
	for _, tc := range []struct {
		request string
		status  int
		checks  string
	}{
		{`{"revision":1,"draft_pr_enabled":true,"expected_checks":[{"app_id":8,"name":"checks / test"}]}`, http.StatusOK, `[{"app_id":8,"name":"checks / test"}]`},
		{`{"revision":2,"draft_pr_enabled":false}`, http.StatusOK, `[{"app_id":8,"name":"checks / test"}]`},
		{`{"revision":3,"draft_pr_enabled":true,"expected_checks":[{"app_id":8,"name":"bad\u202ename"}]}`, http.StatusBadRequest, ""},
		{`{"revision":3,"draft_pr_enabled":true,"expected_checks":[]}`, http.StatusOK, `[]`},
	} {
		rec := bearerReqBody(router, http.MethodPut, policyPath, ownerToken, tc.request)
		assertStatus(t, rec, tc.status)
		if tc.checks != "" {
			rec := bearerReq(router, http.MethodGet, policyPath, ownerToken)
			assertStatus(t, rec, http.StatusOK)
			var saved struct {
				Checks json.RawMessage `json:"expected_checks"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil || string(saved.Checks) != tc.checks {
				t.Fatalf("saved checks = %s, want %s (%v)", saved.Checks, tc.checks, err)
			}
		}
	}
	// The owner's read-only token configures the owner's policy at the current revision, and the owner reads it back.
	rec = bearerReqBody(router, http.MethodPut, policyPath, adminRead, `{"revision":4,"draft_pr_enabled":true,"expected_checks":[]}`)
	assertStatus(t, rec, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &policy); err != nil || policy.Revision != 5 || !policy.DraftPREnabled {
		t.Fatalf("policy written by the read-only token: %s (%v)", rec.Body.String(), err)
	}
	rec = bearerReq(router, http.MethodGet, policyPath, ownerToken)
	assertStatus(t, rec, http.StatusOK)
	var readBack evalsvc.PublicationPolicy
	if err := json.Unmarshal(rec.Body.Bytes(), &readBack); err != nil || readBack.Revision != 5 {
		t.Fatalf("policy read back after the read-only write: %s (%v)", rec.Body.String(), err)
	}
	for _, step := range []struct {
		label string
		rec   *httptest.ResponseRecorder
	}{
		{"cookie-get", cookieReq(t, router, http.MethodGet, evalPath, ownerJWT, "")},
		{"confirm-cookie", cookieReq(t, router, http.MethodPost, confirmPath, ownerJWT, confirmBody)},
		{"confirm-bearer", bearerReqBody(router, http.MethodPost, confirmPath, ownerToken, confirmBody)},
	} {
		rec := step.rec
		assertStatus(t, rec, http.StatusOK)
		assertFrozenFields(t, step.label, rec.Body.Bytes(), repo, 42)
		var view evalsvc.View
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.ID != evalID || view.Revision != 2 ||
			view.TrialID == nil || *view.TrialID != trialID || view.AdmissionSummary.Publication != nil {
			t.Fatalf("unexpected eval response %s (decode error %v)", rec.Body.String(), err)
		}
	}
	assertStatus(t, bearerReqBody(router, http.MethodPost, confirmPath, ownerToken, `{"revision":1}`), http.StatusConflict)
	assertStatus(t, bearerReqBody(router, http.MethodPost, confirmPath, ownerToken, `{"revision":2} {}`), http.StatusBadRequest)
	cliMustExec(t, pool, `UPDATE evals SET grade_config = '{}' WHERE id = $1`, evalID)
	assertStatus(t, bearerReqBody(router, http.MethodPost, confirmPath, ownerToken, confirmBody), http.StatusBadRequest)
	assertStatus(t, bearerReqBody(router, http.MethodPost, confirmPath, ownerToken, `{"revision":1,"confirm_grading":true}`), http.StatusConflict)
	assertStatus(t, bearerReqBody(router, http.MethodPost, confirmPath, ownerToken, `{"revision":2,"confirm_grading":true}`), http.StatusOK)

	rec = bearerReqBody(router, http.MethodPost, evalPath+"/cancel", ownerToken, "")
	assertStatus(t, rec, http.StatusOK)
	var settled evalsvc.View
	if err := json.Unmarshal(rec.Body.Bytes(), &settled); err != nil || settled.Status != "completed" {
		t.Fatalf("settled cancel: %s (%v)", rec.Body.String(), err)
	}
	assertFrozenFields(t, "cancel", rec.Body.Bytes(), repo, 42)
	rec = bearerReq(router, http.MethodGet, patchPath, ownerToken)
	assertStatus(t, rec, http.StatusOK)
	if got := rec.Body.String(); got != patch {
		t.Fatalf("patch = %q, want %q", got, patch)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="trial.patch"` {
		t.Errorf("Content-Disposition = %q", got)
	}
	assertStatus(t, bearerReq(router, http.MethodGet, evalPath+"/report", foreignToken), http.StatusNotFound)
	report := bearerReq(router, http.MethodGet, evalPath+"/report", ownerToken)
	assertStatus(t, report, http.StatusOK)
	assertFrozenFields(t, "report", report.Body.Bytes(), repo, 42)
	list := bearerReq(router, http.MethodGet, "/api/evals", foreignToken)
	assertStatus(t, list, http.StatusOK)
	if strings.Contains(list.Body.String(), evalID.String()) {
		t.Fatal("foreign list includes owner eval")
	}
	ownerList := bearerReq(router, http.MethodGet, "/api/evals", ownerToken)
	assertStatus(t, ownerList, http.StatusOK)
	var listed struct {
		Evals []json.RawMessage `json:"evals"`
	}
	if err := json.Unmarshal(ownerList.Body.Bytes(), &listed); err != nil {
		t.Fatalf("owner list: %s (%v)", ownerList.Body.String(), err)
	}
	foundListed := false
	for _, raw := range listed.Evals {
		var item struct {
			ID uuid.UUID `json:"id"`
		}
		if json.Unmarshal(raw, &item) == nil && item.ID == evalID {
			foundListed = true
			assertFrozenFields(t, "owner-list", raw, repo, 42)
		}
	}
	if !foundListed {
		t.Errorf("frozen-fields[owner-list]: eval %s is missing from the owner list: %s", evalID, ownerList.Body.String())
	}
	cliMustExec(t, pool, `UPDATE evals SET finished_at=now()-interval '31 days' WHERE id=$1`, evalID)
	assertStatus(t, bearerReq(router, http.MethodGet, patchPath, ownerToken), http.StatusNotFound)
	if err := evalsvctest.MaintainUntil(t.Context(), h.evalSvc.Maintain, func(ctx context.Context) (bool, error) {
		var purged bool
		err := pool.QueryRow(ctx, `SELECT patch IS NULL AND patch_size=$2 AND artifacts_purged_at IS NOT NULL
			FROM eval_trials WHERE id=$1`, trialID, len(patch)).Scan(&purged)
		return purged, err
	}); err != nil {
		t.Fatalf("expiry did not preserve metadata: %v", err)
	}
	assertStatus(t, bearerReq(router, http.MethodDelete, evalPath, foreignToken), http.StatusNotFound)
	assertStatus(t, bearerReq(router, http.MethodDelete, evalPath, ownerToken), http.StatusNoContent)
	assertStatus(t, bearerReq(router, http.MethodGet, evalPath, ownerToken), http.StatusNotFound)

}

// assertFrozenFields checks, non-fatally, that an eval JSON object (a view, report or list
// item) carries the eval's frozen repo_id and issue_iid under their wire keys. It reads the
// raw JSON so it needs no typed field for them.
func assertFrozenFields(t *testing.T, label string, body []byte, repo uuid.UUID, iid int64) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Errorf("frozen-fields[%s]: body is not a JSON object: %v: %s", label, err, body)
		return
	}
	if got, want := string(fields["repo_id"]), fmt.Sprintf("%q", repo.String()); got != want {
		t.Errorf("frozen-fields[%s]: repo_id = %s, want %s", label, got, want)
	}
	if got, want := string(fields["issue_iid"]), fmt.Sprint(iid); got != want {
		t.Errorf("frozen-fields[%s]: issue_iid = %s, want %s", label, got, want)
	}
}

func TestEvalRetentionCapOnCancelLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forgesvc.New(fixture.q, fixture.box, time.Second, nil),
		fixture.wsvc, nil, fixture.hub, fixture.settings)
	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	active := uuid.New()
	cliMustExec(t, pool, `INSERT INTO evals (id, owner_user_id, repo_id, idempotency_key,
		issue_iid, issue_title, issue_body, issue_digest, base_sha, max_trials, admission_summary,
		status, confirmed_at, finished_at)
		SELECT gen_random_uuid(), $1, $2, 'retained-'||n, 42, 'issue','',repeat('a',64),repeat('b',40),1,
		'{}','completed',now(),now()-make_interval(secs=>n)
		FROM generate_series(1,50) n`, owner, repo)
	cliMustExec(t, pool, `INSERT INTO evals (id, owner_user_id, repo_id, idempotency_key,
		issue_iid, issue_title, issue_body, issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at)
		VALUES ($1,$2,$3,'cancel-at-cap',42,'issue','',repeat('a',64),repeat('b',40),1,'{}','running',now())`, active, owner, repo)
	cliMustExec(t, pool, `INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
		SELECT id,'a','claude','sonnet','',1 FROM evals WHERE owner_user_id=$1`, owner)
	cliMustExec(t, pool, `INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha,status,finished_at,
		artifact_receipt_id,artifact_worker_id,artifact_claim_generation,artifact_digest,patch,patch_sha256,patch_size,neutral_pack)
		SELECT e.id,c.id,1,e.base_sha,'completed',COALESCE(e.finished_at,now()-interval '2 days'),gen_random_uuid(),gen_random_uuid(),
		1,repeat('c',64),repeat('x',2097152)::bytea,repeat('c',64),2097152,repeat('x',2097152)::bytea
		FROM evals e JOIN eval_candidates c ON c.eval_id=e.id WHERE e.owner_user_id=$1`, owner)
	if view, err := h.evalSvc.Cancel(t.Context(), owner, active); err != nil || view.Status != "cancelled" {
		t.Fatalf("cancel at cap: %s, %v", view.Status, err)
	}
	var bytes int64
	var evicted bool
	if err := pool.QueryRow(t.Context(), `SELECT
		sum(COALESCE(octet_length(t.patch),0)+COALESCE(octet_length(t.neutral_pack),0)),
		bool_or(e.idempotency_key='cancel-at-cap' AND t.patch IS NULL AND t.neutral_pack IS NULL
			AND t.artifacts_purged_at IS NOT NULL AND t.artifact_receipt_id IS NOT NULL AND t.patch_size=2097152)
		FROM evals e JOIN eval_trials t ON t.eval_id=e.id WHERE e.owner_user_id=$1`, owner).
		Scan(&bytes, &evicted); err != nil || bytes != 200*1024*1024 || !evicted {
		t.Fatalf("retention cap = %d bytes, oldest evicted=%t, err=%v", bytes, evicted, err)
	}

	// A contended owner at the front of the expiry page must not prevent
	// another owner's artifact from expiring during the same sweep.
	other := cliSeedUser(t, pool, false)
	otherRepo := cliSeedOwnedRepo(t, pool, other)
	otherEval := uuid.New()
	cliMustExec(t, pool, `INSERT INTO evals(id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
		issue_digest,base_sha,max_trials,admission_summary,status,finished_at)
		VALUES($1,$2,$3,'other-expired',42,'issue','',repeat('a',64),repeat('b',40),1,'{}','completed',now()-interval '31 days')`,
		otherEval, other, otherRepo)
	cliMustExec(t, pool, `WITH candidate AS (
		INSERT INTO eval_candidates(eval_id,label,harness,model,effort,trials)
		VALUES($1,'a','claude','sonnet','',1) RETURNING id)
		INSERT INTO eval_trials(eval_id,candidate_id,ordinal,base_sha,status,finished_at,patch,patch_sha256,patch_size)
		SELECT $1,id,1,repeat('b',40),'completed',now()-interval '31 days','x'::bytea,repeat('c',64),1 FROM candidate`, otherEval)
	cliMustExec(t, pool, `UPDATE evals SET finished_at=now()-interval '32 days'
		WHERE owner_user_id=$1 AND idempotency_key='retained-50'`, owner)
	ctx := t.Context()
	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Rollback(ctx) }()
	if err := fixture.q.WithTx(locker).LockEvalOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := h.evalSvc.Maintain(ctx); err == nil {
		t.Fatal("contended owner did not reach the bounded lock timeout")
	}
	var otherPurged bool
	if err := pool.QueryRow(ctx, "SELECT patch IS NULL FROM eval_trials WHERE eval_id=$1", otherEval).Scan(&otherPurged); err != nil || !otherPurged {
		t.Fatalf("second owner starved behind locked owner: purged=%t err=%v", otherPurged, err)
	}
	if err := locker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// Put this fixture ahead of other expired rows in the shared LiveDB.
	cliMustExec(t, pool, `UPDATE evals SET finished_at='0002-01-01 UTC' WHERE owner_user_id=$1`, owner)
	t.Run("expiry page limit", func(t *testing.T) {
		probe := &evalExpiryPageProbe{DB: pool}
		err := evalsvc.New(probe, nil, nil).Maintain(t.Context())
		if !errors.Is(err, errEvalExpiryPageProbe) || probe.err != nil || probe.count != 32 {
			t.Fatalf("expiry selected %d rows, want 32 (query error=%v, maintenance error=%v)", probe.count, probe.err, err)
		}
	})

	// Force one item to hit its real deadline while the rest of the page can
	// make progress. Keep the lock until the first maintenance pass returns.
	expiryLock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = expiryLock.Rollback(ctx) }()
	var lockedTrial uuid.UUID
	if err := expiryLock.QueryRow(ctx, `SELECT t.id
		FROM eval_trials t JOIN evals e ON e.id=t.eval_id
		WHERE e.owner_user_id=$1 AND (t.patch IS NOT NULL OR t.neutral_pack IS NOT NULL)
		ORDER BY e.finished_at,e.id LIMIT 1 FOR UPDATE OF t`, owner).Scan(&lockedTrial); err != nil {
		t.Fatal(err)
	}
	firstPass := true
	maintain := func(ctx context.Context) error {
		err := h.evalSvc.Maintain(ctx)
		if firstPass {
			firstPass = false
			if releaseErr := expiryLock.Rollback(t.Context()); releaseErr != nil {
				t.Fatal(releaseErr)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expiry pass did not hit the forced item deadline: %v", err)
			}
		}
		return err
	}
	if err := evalsvctest.MaintainUntil(ctx, maintain, func(ctx context.Context) (bool, error) {
		var remaining int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM eval_trials t JOIN evals e ON e.id=t.eval_id
			WHERE e.owner_user_id=$1 AND (t.patch IS NOT NULL OR t.neutral_pack IS NOT NULL)`, owner).Scan(&remaining)
		return remaining == 0, err
	}); err != nil {
		t.Fatalf("expiry did not drain all retained artifacts: %v", err)
	}
}

var errEvalExpiryPageProbe = errors.New("stop maintenance probe before processing page")

// evalExpiryPageProbe runs the actual expiry selector and counts its rows
// without executing maintenance writes or timing any per-item transactions.
type evalExpiryPageProbe struct {
	evalsvc.DB
	count int
	err   error
}

func (p *evalExpiryPageProbe) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (p *evalExpiryPageProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "e.finished_at <") {
		rows, err := p.DB.Query(ctx, sql, args...)
		if err != nil {
			p.err = err
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			p.count++
		}
		p.err = rows.Err()
	}
	return nil, errEvalExpiryPageProbe
}

func TestEvalSnapshotReadQuotasLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	ownerID := pgconv.UUID(owner)
	for _, tc := range []struct {
		name        string
		rows, bytes int
	}{
		{"count", 257, 1},
		{"bytes", 40, 65536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			template := uuid.New()
			cliMustExec(t, pool, `INSERT INTO agent_templates(id,name,description,prompt_body,scope,user_id)
				VALUES($1,$2,'description','body','user',$3)`, template, "skill-quota-"+tc.name, owner)
			cliMustExec(t, pool, `WITH made AS (
				INSERT INTO skills(name,description,body,scope,user_id)
				SELECT $2||n,'description',repeat('x',$3),'user',$1 FROM generate_series(1,$4::int) n
				RETURNING id)
				INSERT INTO agent_skill_allocations(template_id,skill_id,user_id)
				SELECT $5,id,$1 FROM made`, owner, tc.name, tc.bytes, tc.rows, template)
			rows, err := fixture.q.ListEvalSkillAllocations(t.Context(), ownerID)
			if err != nil || len(rows) == 0 || len(rows) > 257 {
				t.Fatalf("skill quota rows=%d err=%v", len(rows), err)
			}
			for _, row := range rows {
				if row.WithinLimit || row.Body != "" || row.Description != "" {
					t.Fatal("oversized skills returned body data")
				}
			}
			cliMustExec(t, pool, "DELETE FROM skills WHERE user_id=$1", owner)
		})
	}
	for _, tc := range []struct {
		name        string
		rows, bytes int
	}{
		{"template_count", 65, 1},
		{"template_bytes", 32, 65536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliMustExec(t, pool, "DELETE FROM agent_templates WHERE user_id=$1", owner)
			cliMustExec(t, pool, `WITH made AS (
				INSERT INTO agent_templates(name,description,prompt_body,scope,user_id)
				SELECT 'template-quota-'||n,'description',repeat('x',$3),'user',$1 FROM generate_series(1,$2::int) n
				RETURNING id)
				INSERT INTO agent_template_allocations(template_id,user_id,enabled)
				SELECT id,$1,true FROM made`, owner, tc.rows, tc.bytes)
			if tc.name == "template_bytes" {
				visible, err := fixture.q.ListClaimAgentTemplates(t.Context(), ownerID)
				if err != nil || len(visible) > 64 {
					t.Fatalf("template byte fixture would trip row quota: rows=%d err=%v", len(visible), err)
				}
			}
			snapshot, err := fixture.q.GetEvalTemplateSnapshot(t.Context(), ownerID)
			if err != nil || snapshot.WithinLimit || string(snapshot.Payload) != "[]" {
				t.Fatalf("oversized template snapshot: within=%t bytes=%d err=%v", snapshot.WithinLimit, len(snapshot.Payload), err)
			}
		})
	}
}
