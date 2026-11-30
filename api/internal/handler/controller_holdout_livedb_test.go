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

func TestControllerHoldoutPlacementLiveDB(t *testing.T) {
	h, _, pool := cliLiveDB(t)
	h.cfg.WorkerHostingEnabled = true
	h.cfg.ControllerTokenSHA256 = jointoken.Hash(testControllerToken)
	h.evalSvc = evalsvc.New(pool, nil, nil)
	router := controllerRoutes(h)
	ctx := t.Context()
	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	id, attempt := uuid.New(), uuid.New()
	image := "sha256:" + strings.ReplaceAll(id.String()+uuid.NewString(), "-", "")
	var originalSetting string
	if err := pool.QueryRow(ctx, `SELECT value FROM app_settings WHERE key='eval_holdouts_enabled'`).Scan(&originalSetting); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_attempts WHERE eval_id=$1`, id)
		cliMustExec(t, pool, `DELETE FROM evals WHERE id=$1`, id)
		cliMustExec(t, pool, `DELETE FROM runs WHERE user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
		cliMustExec(t, pool, `UPDATE app_settings SET value=$1 WHERE key='eval_holdouts_enabled'`, originalSetting)
	})
	cliMustExec(t, pool, `UPDATE app_settings SET value='true' WHERE key='eval_holdouts_enabled'`)
	cliMustExec(t, pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,
		issue_body,issue_digest,base_sha,max_trials,admission_summary)
		VALUES ($1,$2,$3,$4,10,'test','',repeat('1',64),repeat('2',40),1,'{}')`, id, owner, repo, id.String())
	cliMustExec(t, pool, `INSERT INTO eval_holdout_images (digest) VALUES ($1)`, image)
	cliMustExec(t, pool, `INSERT INTO eval_holdouts (eval_id,version,bundle_digest,image_digest,base_sha,ciphertext)
		VALUES ($1,1,repeat('3',64),$2,repeat('2',40),decode('ca','hex'))`, id, image)
	cliMustExec(t, pool, `INSERT INTO eval_holdout_attempts (id,eval_id,version,state,deadline_at,instance_generation)
		VALUES ($1,$2,1,'pending',statement_timestamp()+interval '1 minute',
		COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=''),0))`, attempt, id)

	const workPath = "/api/controller/holdouts"
	reservePath := workPath + "/" + attempt.String() + "/reserve"
	call := func(method, path, token, profile string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if profile != "" {
			req.Header.Set(holdoutControllerCapabilityHeader, profile)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, res.Code, res.Body.String(), want)
		}
		return res
	}
	call(http.MethodGet, workPath, testControllerToken, "", http.StatusNotFound)
	call(http.MethodPost, reservePath, testControllerToken, "", http.StatusNotFound)
	call(http.MethodGet, workPath, "invalid-test-identity", evalsvc.HoldoutPlacementProfile, http.StatusUnauthorized)
	res := call(http.MethodGet, workPath, testControllerToken, evalsvc.HoldoutPlacementProfile, http.StatusOK)
	var work []evalsvc.HoldoutControllerWork
	if err := json.Unmarshal(res.Body.Bytes(), &work); err != nil || len(work) != 1 || work[0].AttemptID != attempt || work[0].Stop {
		t.Fatalf("unexpected controller work %+v, err %v", work, err)
	}
	res = call(http.MethodPost, reservePath, testControllerToken, evalsvc.HoldoutPlacementProfile, http.StatusOK)
	if got := res.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q", got)
	}
	var placed evalsvc.HoldoutPlacement
	if err := json.Unmarshal(res.Body.Bytes(), &placed); err != nil || placed.AttemptID != attempt ||
		placed.ImageDigest != image || placed.RunID == uuid.Nil || placed.WorkerID == uuid.Nil {
		t.Fatalf("unexpected reserved placement %+v, err %v", placed, err)
	}
	var persisted uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT run_id FROM eval_holdout_attempts WHERE id=$1`, attempt).Scan(&persisted); err != nil || placed.RunID != persisted {
		t.Fatalf("placement not committed before response: %v", err)
	}

	cliMustExec(t, pool, `UPDATE app_settings SET value='false' WHERE key='eval_holdouts_enabled'`)
	res = call(http.MethodGet, workPath, testControllerToken, evalsvc.HoldoutPlacementProfile, http.StatusOK)
	if err := json.Unmarshal(res.Body.Bytes(), &work); err != nil || len(work) != 1 || work[0].AttemptID != attempt || !work[0].Stop {
		t.Fatalf("disabled controller work did not retain cleanup: %+v, err %v", work, err)
	}

	// More unresolved cleanup items than fit on one page must not hide the
	// remaining items, even when the earlier items cannot be retired.
	var orphanIDs []uuid.UUID
	for i := 1; i <= 33; i++ {
		orphanIDs = append(orphanIDs, uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012x", i)))
	}
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_attempts WHERE id=ANY($1::uuid[])`, orphanIDs)
	})
	cliMustExec(t, pool, `INSERT INTO eval_holdout_attempts (id,eval_id,version,run_id,state,deadline_at)
		SELECT id,gen_random_uuid(),1,gen_random_uuid(),'revoked',now() FROM unnest($1::uuid[]) AS id`, orphanIDs)
	res = call(http.MethodGet, workPath, testControllerToken, evalsvc.HoldoutPlacementProfile, http.StatusOK)
	if err := json.Unmarshal(res.Body.Bytes(), &work); err != nil || len(work) != 32 || work[31].AttemptID != orphanIDs[31] {
		t.Fatalf("unexpected first cleanup page, length %d, err %v", len(work), err)
	}
	res = call(http.MethodGet, workPath+"?after="+orphanIDs[31].String(), testControllerToken,
		evalsvc.HoldoutPlacementProfile, http.StatusOK)
	if err := json.Unmarshal(res.Body.Bytes(), &work); err != nil || len(work) != 2 || !work[0].Stop || !work[1].Stop ||
		work[0].AttemptID != orphanIDs[32] || work[1].AttemptID != attempt {
		t.Fatalf("unexpected later cleanup page %+v, err %v", work, err)
	}

}
