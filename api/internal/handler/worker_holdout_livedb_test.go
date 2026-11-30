package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
)

func TestDedicatedHoldoutWorkerRoutesLiveDB(t *testing.T) {
	h, _, pool := cliLiveDB(t)
	h.cfg.WorkerHostingEnabled = true
	h.evalSvc = evalsvc.New(pool, nil, nil)
	router := controllerRoutes(h)
	ctx := t.Context()

	owner := cliSeedUser(t, pool, false)
	ownerToken := cliMintToken(t, pool, owner, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)
	id := uuid.New()
	digest := "sha256:" + strings.ReplaceAll(id.String()+uuid.NewString(), "-", "")
	var originalSetting string
	if err := pool.QueryRow(ctx, `SELECT value FROM app_settings WHERE key='eval_holdouts_enabled'`).Scan(&originalSetting); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_attempts WHERE eval_id=$1`, id)
		cliMustExec(t, pool, `DELETE FROM evals WHERE id=$1`, id)
		cliMustExec(t, pool, `DELETE FROM runs WHERE user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM workers WHERE user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, digest)
		cliMustExec(t, pool, `UPDATE app_settings SET value=$1 WHERE key='eval_holdouts_enabled'`, originalSetting)
	})
	cliMustExec(t, pool, `UPDATE app_settings SET value='true' WHERE key='eval_holdouts_enabled'`)
	cliMustExec(t, pool, `INSERT INTO eval_holdout_images (digest) VALUES ($1)`, digest)
	cliMustExec(t, pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,
		issue_body,issue_digest,base_sha,max_trials,admission_summary)
		VALUES ($1,$2,$3,$4,10,'test','',repeat('1',64),repeat('2',40),1,'{}')`, id, owner, repo, id.String())
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"holdout_test.go","content":"private <fixture>"}],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"Fixture.Red"}`, digest)
	ownerPath := "/api/evals/" + id.String() + "/holdout"
	rec := bearerReqBody(router, http.MethodPut, ownerPath, ownerToken, manifest)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner upload status %d", rec.Code)
	}
	rec = bearerReq(router, http.MethodPost, ownerPath+"/verify", ownerToken)
	var queued evalsvc.HoldoutMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &queued); rec.Code != http.StatusAccepted || err != nil ||
		queued.Revision != 2 || queued.Version != 1 || queued.Verification != "pending" {
		t.Fatalf("owner verification failed to queue with pinned coordinates, status %d", rec.Code)
	}
	var attempt uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1`, id).Scan(&attempt); err != nil {
		t.Fatal(err)
	}
	placement, err := h.evalSvc.ReserveHoldoutPlacement(ctx, attempt, evalsvc.HoldoutPlacementProfile)
	if err != nil {
		t.Fatal(err)
	}

	holdoutToken, holdoutHash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	const uid = "trusted-pod-uid"
	cliMustExec(t, pool, `UPDATE eval_holdout_attempts SET
		pod_uid=$2,join_token_hash=$3,prepared_image_digest=$4,profile_verified_at=clock_timestamp() WHERE id=$1`,
		attempt, uid, holdoutHash, digest)

	composeToken, composeHash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO workers (user_id,name,token_hash) VALUES ($1,'compose-registration',$2)`,
		owner, composeHash)
	rec = bearerReqBody(router, http.MethodPost, "/api/worker/register", composeToken,
		`{"version":"test","name":"compose-registration","template":"base"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("ordinary Compose registration status %d", rec.Code)
	}

	workerPath := "/api/holdout-worker/" + attempt.String()
	call := func(method, path, token, pod, generation, body string, run, worker uuid.UUID, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, workerPath+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Uzi-Holdout-Run", run.String())
		req.Header.Set("X-Uzi-Holdout-Worker", worker.String())
		req.Header.Set("X-Uzi-Holdout-Pod", pod)
		req.Header.Set("X-Uzi-Holdout-Image", digest)
		if generation != "" {
			req.Header.Set("X-Uzi-Holdout-Generation", generation)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, path, res.Code, want)
		}
		return res
	}
	call(http.MethodPost, "/claim", composeToken, uid, "", "", placement.RunID, placement.WorkerID, http.StatusUnauthorized)
	call(http.MethodPost, "/claim", holdoutToken, "successor-pod", "", "", placement.RunID, placement.WorkerID, http.StatusUnauthorized)
	call(http.MethodPost, "/claim", holdoutToken, uid, "", "", uuid.New(), placement.WorkerID, http.StatusUnauthorized)
	call(http.MethodPost, "/claim", holdoutToken, uid, "", "", placement.RunID, uuid.New(), http.StatusUnauthorized)
	rec = call(http.MethodPost, "/claim", holdoutToken, uid, "", "", placement.RunID, placement.WorkerID, http.StatusOK)
	var claimed evalsvc.HoldoutClaim
	if err := json.Unmarshal(rec.Body.Bytes(), &claimed); err != nil || claimed.ClaimGeneration != 1 ||
		claimed.RunID != placement.RunID || claimed.BaseSHA != strings.Repeat("2", 40) {
		t.Fatal("claim omitted its pinned coordinates")
	}

	call(http.MethodGet, "/bundle", composeToken, uid, "1", "", placement.RunID, placement.WorkerID, http.StatusUnauthorized)
	call(http.MethodGet, "/bundle", holdoutToken, uid, "2", "", placement.RunID, placement.WorkerID, http.StatusConflict)
	rec = call(http.MethodGet, "/bundle", holdoutToken, uid, "1", "", placement.RunID, placement.WorkerID, http.StatusOK)
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Body.String() != manifest {
		t.Fatal("bundle response did not preserve validated bytes with no-store")
	}
	call(http.MethodGet, "/bundle", holdoutToken, uid, "1", "", placement.RunID, placement.WorkerID, http.StatusConflict)
	call(http.MethodPost, "/launch", holdoutToken, uid, "1", "", placement.RunID, placement.WorkerID, http.StatusNoContent)
	call(http.MethodPost, "/launch", holdoutToken, uid, "1", "", placement.RunID, placement.WorkerID, http.StatusConflict)
	call(http.MethodPost, "/result", holdoutToken, uid, "1", strings.Repeat(" ", 4097),
		placement.RunID, placement.WorkerID, http.StatusRequestEntityTooLarge)
	result := `{"verdict":"red","elapsed_ms":23}`
	call(http.MethodPost, "/result", holdoutToken, uid, "1", result, placement.RunID, placement.WorkerID, http.StatusNoContent)
	call(http.MethodPost, "/result", holdoutToken, uid, "1", result, placement.RunID, placement.WorkerID, http.StatusConflict)

	rec = bearerReq(router, http.MethodGet, ownerPath, ownerToken)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"verification":"red"`) ||
		!strings.Contains(rec.Body.String(), `"elapsed_ms":23`) || strings.Contains(rec.Body.String(), "Fixture.Red") ||
		strings.Contains(rec.Body.String(), "private") || strings.Contains(rec.Body.String(), "holdout_test.go") {
		t.Fatal("owner verification metadata was incomplete or exposed manifest data")
	}
}
