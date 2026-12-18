package handler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/evalholdout"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
)

func TestEvalHoldoutRoutesLiveDB(t *testing.T) {
	h, _, pool := cliLiveDB(t)
	settingstest.Set(t, pool, evalsvc.HoldoutsEnabledKey, "false")
	h.evalSvc = evalsvc.New(pool, nil, nil)
	h.cfg.WorkerHostingEnabled = true
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)
	ctx := context.Background()
	owner := cliSeedUser(t, pool, false)
	admin := cliSeedUser(t, pool, true)
	repo := cliSeedOwnedRepo(t, pool, owner)
	id := uuid.New()
	cliMustExec(t, pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,
		issue_body,issue_digest,base_sha,max_trials,admission_summary)
		VALUES ($1,$2,$3,$4,42,'test','',repeat('1',64),repeat('2',40),1,'{}')`, id, owner, repo, id.String())
	adminJWT := cliMintJWT(t, pool, admin)
	ownerJWT := cliMintJWT(t, pool, owner)
	adminToken := cliMintToken(t, pool, admin, "admin_ro")
	ownerToken := cliMintToken(t, pool, owner, "user")
	ownerAdminToken := cliMintToken(t, pool, owner, "admin_ro")
	path := "/api/evals/" + id.String() + "/holdout"
	const images = "/api/admin/holdout-images"
	digest := "sha256:" + strings.Repeat("a", 64)
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"holdout_probe.go","content":"private sentinel"}],"build_argv":["make"],"test_argv":["test-runner","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"Probe.failed"}`, digest)
	expect := func(rec *httptest.ResponseRecorder, want int, fragment string) {
		t.Helper()
		if rec.Code != want || !strings.Contains(rec.Body.String(), fragment) {
			t.Fatalf("got %d %s, want %d with %q", rec.Code, rec.Body.String(), want, fragment)
		}
		for _, private := range []string{"private sentinel", "holdout_probe.go", "Probe.failed", "test-runner"} {
			if strings.Contains(rec.Body.String(), private) {
				t.Fatal("response exposed private manifest data")
			}
		}
	}
	enable := func(value string) {
		t.Helper()
		expect(cookieReq(t, router, http.MethodPut, "/api/admin/settings", adminJWT,
			fmt.Sprintf(`{"settings":{"eval_holdouts_enabled":%q}}`, value)), http.StatusOK, fmt.Sprintf(`"eval_holdouts_enabled":%q`, value))
	}
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM evals WHERE id=$1`, id)
		cliMustExec(t, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, digest)
	})
	expect(bearerReqBody(router, http.MethodPut, path, ownerToken, manifest), http.StatusServiceUnavailable, "holdouts_disabled")
	expect(bearerReq(router, http.MethodGet, images, adminToken), http.StatusOK, `{"digests":[]}`)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		expect(bearerReq(router, method, images+"/"+digest, adminToken), http.StatusUnauthorized, "")
		expect(bearerReq(router, method, images+"/"+digest, ownerToken), http.StatusUnauthorized, "")
		expect(cookieReq(t, router, method, images+"/"+digest, cliMintJWT(t, pool, owner), ""), http.StatusForbidden, "")
	}
	noCSRF := httptest.NewRequest(http.MethodPut, images+"/"+digest, nil)
	noCSRF.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: adminJWT}) //nolint:gosec // Test request cookie.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, noCSRF)
	expect(rec, http.StatusForbidden, "")

	enable("true")
	expect(bearerReqBody(router, http.MethodPut, path, ownerToken, manifest), http.StatusConflict, "holdout_image_not_allowed")
	expect(cookieReq(t, router, http.MethodPut, images+"/"+digest, adminJWT, ""), http.StatusNoContent, "")
	expect(bearerReq(router, http.MethodGet, images, adminToken), http.StatusOK, digest)
	// A non-admin session must not read the admin holdout-image allowlist, and the
	// refusal must not echo the digest the admin just added.
	nonAdminList := cookieReq(t, router, http.MethodGet, images, ownerJWT, "")
	if nonAdminList.Code != http.StatusForbidden || strings.Contains(nonAdminList.Body.String(), digest) {
		t.Fatalf("non-admin cookie GET %s = %d %s, want 403 without the seeded digest", images, nonAdminList.Code, nonAdminList.Body.String())
	}
	// A real admin's read-only token is not the eval's owner, so its upload is a 404 and stores nothing.
	expect(bearerReqBody(router, http.MethodPut, path, adminToken, manifest), http.StatusNotFound, "eval_resource_not_found")
	var holdouts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM eval_holdouts WHERE eval_id=$1`, id).Scan(&holdouts); err != nil || holdouts != 0 {
		t.Fatalf("the admin's refused upload left %d holdout rows, err=%v", holdouts, err)
	}
	foreignToken := cliMintToken(t, pool, cliSeedUser(t, pool, false), "user")
	expect(bearerReqBody(router, http.MethodPut, path, foreignToken, manifest), http.StatusNotFound, "")
	expect(bearerReqBody(router, http.MethodPut, path, ownerToken, strings.Repeat(" ", evalholdout.MaxBundleBytes+1)), http.StatusRequestEntityTooLarge, "holdout_too_large")
	ownerWriteWithoutCSRF := httptest.NewRequest(http.MethodPut, path, strings.NewReader(manifest))
	ownerWriteWithoutCSRF.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: ownerJWT}) //nolint:gosec // Test request cookie.
	ownerWriteResult := httptest.NewRecorder()
	router.ServeHTTP(ownerWriteResult, ownerWriteWithoutCSRF)
	expect(ownerWriteResult, http.StatusForbidden, "")
	expect(cookieReq(t, router, http.MethodPut, path, ownerJWT, manifest), http.StatusOK, `"revision":2`)
	expect(bearerReq(router, http.MethodGet, path, foreignToken), http.StatusNotFound, "")
	expect(bearerReq(router, http.MethodGet, path, adminToken), http.StatusNotFound, "")
	var ciphertext []byte
	var bundleDigest string
	if err := pool.QueryRow(ctx, `SELECT ciphertext,bundle_digest FROM eval_holdouts WHERE eval_id=$1 AND version=1`, id).
		Scan(&ciphertext, &bundleDigest); err != nil {
		t.Fatal(err)
	}
	aad := fmt.Appendf(nil, "eval_holdout|%s|%s|1|%s", owner, id, bundleDigest)
	plain, err := h.box.OpenWithAAD(ciphertext, aad)
	if err != nil || !bytes.Contains(plain, []byte("private sentinel")) {
		t.Fatal("ciphertext did not open with the specified AAD")
	}
	wrong := fmt.Appendf(nil, "eval_holdout|%s|%s|2|%s", owner, id, bundleDigest)
	if _, err := h.box.OpenWithAAD(ciphertext, wrong); err == nil {
		t.Fatal("ciphertext opened under a different version")
	}

	// With a bundle attached, a verify from another user's read-only token must still be a 404 that starts no attempt.
	expect(bearerReq(router, http.MethodPost, path+"/verify", adminToken), http.StatusNotFound, "eval_resource_not_found")
	var attempts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM eval_holdout_attempts WHERE eval_id=$1`, id).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("the admin's refused verify left %d holdout attempts, err=%v", attempts, err)
	}
	expect(bearerReq(router, http.MethodPost, path+"/verify", ownerAdminToken), http.StatusAccepted, `"verification":"pending"`)
	expect(bearerReq(router, http.MethodGet, path, ownerToken), http.StatusOK, `"verification":"pending"`)
	expect(bearerReqBody(router, http.MethodPut, path, ownerAdminToken, manifest), http.StatusOK, `"revision":3`)
	expect(bearerReq(router, http.MethodGet, path, ownerToken), http.StatusOK, `"verification":"unverified"`)
	var oldAttempt uuid.UUID
	var oldRevoked, oldRetired bool
	if err := pool.QueryRow(ctx, `SELECT a.id,a.state='revoked',h.ciphertext IS NULL FROM eval_holdouts h
		JOIN eval_holdout_attempts a USING (eval_id,version) WHERE h.eval_id=$1 AND h.version=1`, id).
		Scan(&oldAttempt, &oldRevoked, &oldRetired); err != nil || !oldRevoked || !oldRetired {
		t.Fatalf("replacement did not revoke attempt and retire ciphertext, err=%v", err)
	}
	expect(bearerReq(router, http.MethodGet, path+"?attempt="+oldAttempt.String(), ownerToken), http.StatusNotFound, "")
	type policyGenerations struct{ instance, image int64 }
	attemptGenerations := func() policyGenerations {
		t.Helper()
		var g policyGenerations
		if err := pool.QueryRow(ctx, `SELECT instance_generation,image_generation
			FROM eval_holdout_attempts WHERE eval_id=$1 AND state='pending'`, id).
			Scan(&g.instance, &g.image); err != nil {
			t.Fatal(err)
		}
		return g
	}
	verify := func() {
		t.Helper()
		expect(bearerReq(router, http.MethodPost, path+"/verify", ownerToken), http.StatusAccepted, `"verification":"pending"`)
	}

	verify()
	for cycle := range 2 {
		if cycle > 0 {
			expect(bearerReqBody(router, http.MethodPut, path, ownerToken, manifest), http.StatusOK, `"version":3`)
			verify()
		}
		before := attemptGenerations()
		expect(cookieReq(t, router, http.MethodDelete, images+"/"+digest, adminJWT, ""), http.StatusNoContent, "")
		expect(cookieReq(t, router, http.MethodDelete, images+"/"+digest, adminJWT, ""), http.StatusNoContent, "")
		expect(bearerReq(router, http.MethodGet, path, ownerToken), http.StatusOK, `"verification":"revoked"`)
		expect(bearerReq(router, http.MethodPost, path+"/verify", ownerToken), http.StatusConflict, "holdout_image_not_allowed")
		expect(cookieReq(t, router, http.MethodPut, images+"/"+digest, adminJWT, ""), http.StatusNoContent, "")
		verify()
		afterImage := attemptGenerations()
		if want := (policyGenerations{before.instance, before.image + 1}); afterImage != want {
			t.Fatalf("after image re-add, got generations %+v, want %+v", afterImage, want)
		}
		enable("false")
		expect(bearerReq(router, http.MethodGet, path, ownerToken), http.StatusOK, `"verification":"revoked"`)
		enable("true")
		verify()
		if got, want := attemptGenerations(), (policyGenerations{afterImage.instance + 1, afterImage.image}); got != want {
			t.Fatalf("after re-enable, got generations %+v, want %+v", got, want)
		}
	}

	enable("false")
	enable("true")

	// A repository cascade removes the bundle but retains bound teardown coordinates.
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_attempts WHERE eval_id=$1`, id)
	})
	var bound uuid.UUID
	if err := pool.QueryRow(ctx, `UPDATE eval_holdout_attempts a SET
		run_id=$2,worker_id=$3,pod_uid='test-pod-uid',claim_generation=1,state='finished',deadline_at=now()+interval '1 minute'
		FROM eval_holdouts h WHERE a.eval_id=$1 AND h.eval_id=a.eval_id AND h.version=3 AND a.version=h.version
		AND a.verification_ordinal=h.verification_attempts RETURNING a.id`, id, uuid.New(), uuid.New()).Scan(&bound); err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO eval_holdout_results (attempt_id,verdict,elapsed_ms)
		VALUES ($1,'red',37)`, bound)
	expect(bearerReq(router, http.MethodGet, path, ownerToken), http.StatusOK, `"elapsed_ms":37`)
	evalPath := strings.TrimSuffix(path, "/holdout")
	expect(bearerReqBody(router, http.MethodPut, path, ownerToken, manifest), http.StatusConflict, "holdout_teardown_pending")
	retained := bearerReq(router, http.MethodGet, path, ownerToken)
	expect(retained, http.StatusOK, `"revision":4`)
	expect(retained, http.StatusOK, `"elapsed_ms":37`)
	expect(bearerReq(router, http.MethodDelete, evalPath, ownerToken), http.StatusConflict, "holdout_teardown_pending")
	expect(bearerReqBody(router, http.MethodPut, path, ownerToken, manifest), http.StatusConflict, "holdout_teardown_pending")

	confirm, retry := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() {
		confirm <- bearerReqBody(router, http.MethodPost, evalPath+"/confirm", ownerToken, `{"revision":4}`)
	}()
	go func() {
		retry <- bearerReq(router, http.MethodPost, path+"/verify", ownerToken)
	}()
	expect(<-confirm, http.StatusConflict, "holdout_teardown_pending")
	expect(<-retry, http.StatusConflict, "holdout_teardown_pending")

	// Exercise the independent cascade fence without a preexisting delete
	// marker from the owner-facing case above.
	cliMustExec(t, pool, `UPDATE eval_holdout_attempts SET state='finished',delete_requested=false WHERE id=$1`, bound)
	cliMustExec(t, pool, `DELETE FROM repos WHERE id=$1`, repo)
	var revoked, teardown bool
	if err := pool.QueryRow(ctx, `SELECT state='revoked',delete_requested AND teardown_confirmed_at IS NULL
		FROM eval_holdout_attempts WHERE id=$1`, bound).Scan(&revoked, &teardown); err != nil || !revoked || !teardown {
		t.Fatalf("cascade lost the holdout teardown obligation, err=%v", err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM eval_holdout_attempts WHERE eval_id=$1`, id).
		Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("unbound holdout intents survived the cascade: %d, err=%v", remaining, err)
	}
}
