package handler

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
)

func TestDedicatedHoldoutWorkerRoutesLiveDB(t *testing.T) {
	h, _, pool := cliLiveDB(t)
	h.cfg.WorkerHostingEnabled = true
	h.cfg.ControllerTokenSHA256 = jointoken.Hash(testControllerToken)
	h.cfg.ForgeAllowedBaseURLs = []string{"https://forge.e2e"}
	h.evalSvc = evalsvc.New(pool, nil, nil)
	router := controllerRoutes(h)
	ctx := t.Context()

	owner := cliSeedUser(t, pool, false)
	ownerToken := cliMintToken(t, pool, owner, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)
	sourceCiphertext, err := h.box.Seal([]byte("synthetic-fetch-authorization"))
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1`, owner, sourceCiphertext)
	id := uuid.New()
	digest := "sha256:" + strings.ReplaceAll(id.String()+uuid.NewString(), "-", "")
	var originalSetting string
	if err := pool.QueryRow(ctx, `SELECT value FROM app_settings WHERE key='eval_holdouts_enabled'`).Scan(&originalSetting); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_provisions WHERE attempt_id IN
			(SELECT id FROM eval_holdout_attempts WHERE eval_id=$1)`, id)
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
	cli := startHoldoutCLIRouteHarness(t, router, ownerPath, ownerToken, id)
	if cli == nil {
		rec = bearerReq(router, http.MethodPost, ownerPath+"/verify", ownerToken)
	} else {
		rec = cli.obtainQueue(t)
	}
	var queued evalsvc.HoldoutMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &queued); rec.Code != http.StatusAccepted || err != nil ||
		queued.Revision != 2 || queued.Version != 1 || queued.Verification != "pending" || queued.AttemptID == nil {
		t.Fatalf("owner verification failed to queue with pinned coordinates, status %d", rec.Code)
	}
	var attempt uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1`, id).Scan(&attempt); err != nil {
		t.Fatal(err)
	}
	if attempt != *queued.AttemptID {
		t.Fatal("queue response did not pin the committed attempt")
	}
	controlPath := "/api/controller/holdouts/" + attempt.String()
	control := func(endpoint string, body any, result any, want int) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, controlPath+endpoint, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+testControllerToken)
		req.Header.Set(holdoutControllerCapabilityHeader, evalsvc.HoldoutPlacementProfile)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != want || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("controller %s status %d, want %d", endpoint, response.Code, want)
		}
		if result != nil {
			if err := json.Unmarshal(response.Body.Bytes(), result); err != nil {
				t.Fatal("invalid controller response")
			}
		}
	}
	var provision evalsvc.HoldoutProvision
	control("/provision", map[string]string{"namespace": "holdout-workers"}, &provision, http.StatusOK)
	if provision.RunID == nil || provision.WorkerID == nil {
		t.Fatal("controller did not reserve dedicated placement")
	}
	placement := evalsvc.HoldoutPlacement{RunID: *provision.RunID, WorkerID: *provision.WorkerID}
	transition := func(action string, extra map[string]any, result any, want int) {
		t.Helper()
		body := map[string]any{"action": action, "revision": provision.Revision}
		for key, value := range extra {
			body[key] = value
		}
		control("/transition", body, result, want)
	}
	var authorized evalsvc.HoldoutCreateAuthorization
	transition("authorize", map[string]any{"resource": "secret"}, &authorized, http.StatusOK)
	if authorized.JoinToken == "" {
		t.Fatal("Secret create was not granted one-shot identity")
	}
	holdoutToken := authorized.JoinToken
	provision = authorized.HoldoutProvision
	transition("authorize", map[string]any{"resource": "secret"}, nil, http.StatusConflict)
	transition("observe", map[string]any{"observation": evalsvc.HoldoutCreateObservation{
		Resource: evalsvc.HoldoutProvisionSecret, Outcome: evalsvc.HoldoutCreateSucceeded, UID: "trusted-secret-uid",
	}}, &provision, http.StatusOK)
	authorized = evalsvc.HoldoutCreateAuthorization{}
	transition("authorize", map[string]any{"resource": "pod"}, &authorized, http.StatusOK)
	if authorized.JoinToken != "" {
		t.Fatal("pod create response repeated join material")
	}
	provision = authorized.HoldoutProvision
	const uid, node = "trusted-pod-uid", "trusted-node"
	transition("observe", map[string]any{"observation": evalsvc.HoldoutCreateObservation{
		Resource: evalsvc.HoldoutProvisionPod, Outcome: evalsvc.HoldoutCreateSucceeded, UID: uid, NodeName: node,
	}}, &provision, http.StatusOK)
	evidence := evalsvc.HoldoutProfileEvidence{
		PodUID: uid, NodeName: node, ObservedAt: time.Now().UTC(), ImageDigest: digest, LocalImageID: digest,
		Rootless: true, Preloaded: true, OuterCgroupEnforced: true, CgroupControlsHidden: true,
		CPUMillis: 1000, MemoryBytes: 2 << 30, PIDs: 128, ScratchBytes: 512 << 20, StageBytes: 256 << 20,
	}
	rootful := evidence
	rootful.Rootless = false
	transition("bind", map[string]any{"profile": rootful}, nil, http.StatusBadRequest)
	transition("bind", map[string]any{"profile": evidence}, &provision, http.StatusOK)

	composeToken, composeHash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO workers (user_id,name,token_hash) VALUES ($1,'compose-registration',$2)`,
		owner, composeHash)
	rec = bearerReqBody(router, http.MethodPost, "/api/worker/register", composeToken,
		`{"version":"test","name":"compose-registration","template":"base","protocol_capabilities":["eval_holdout_v1"]}`)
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
	if cli != nil {
		cli.runWorker(t, attempt, placement.RunID, placement.WorkerID, digest, holdoutToken, uid)
	} else {
		rec = call(http.MethodPost, "/claim", holdoutToken, uid, "", "", placement.RunID, placement.WorkerID, http.StatusOK)
		var claimed struct {
			evalsvc.HoldoutClaim
			Source holdoutFetchSource `json:"source"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &claimed); err != nil || claimed.ClaimGeneration != 1 ||
			claimed.RunID != placement.RunID || claimed.BaseSHA != strings.Repeat("2", 40) ||
			claimed.Source.RepoURL != "https://forge.e2e/g/r.git" || !strings.HasPrefix(claimed.Source.Authorization, "Basic ") {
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
		call(http.MethodPost, "/result", holdoutToken, uid, "1", `{"verdict":"red","elapsed_ms":23}`,
			placement.RunID, placement.WorkerID, http.StatusBadRequest)
		call(http.MethodPost, "/result", holdoutToken, uid, "1", `{"verdict":"red","evidence":{"build_succeeded":true,"exit_code":7,"declared_case":"failed"}}`,
			placement.RunID, placement.WorkerID, http.StatusBadRequest)
		result := `{"verdict":"red","elapsed_ms":23,"evidence":{"build_succeeded":true,"exit_code":7,"declared_case":"failed"}}`
		call(http.MethodPost, "/result", holdoutToken, uid, "1", result, placement.RunID, placement.WorkerID, http.StatusNoContent)
		call(http.MethodPost, "/result", holdoutToken, uid, "1", result, placement.RunID, placement.WorkerID, http.StatusConflict)
	}

	transition("stop", nil, &provision, http.StatusOK)
	transition("process_stopped", map[string]any{"pod_uid": uid, "node_name": node}, &provision, http.StatusOK)
	cleanup := evalsvc.HoldoutCleanupEvidence{
		PodUID: uid, NodeName: node, PodTerminated: true, SecretUID: "trusted-secret-uid", JoinRemoved: true,
	}
	transition("cleanup", map[string]any{"cleanup": cleanup}, nil, http.StatusConflict)
	cleanup.VolumesRemoved = true
	transition("cleanup", map[string]any{"cleanup": cleanup}, &provision, http.StatusOK)
	call(http.MethodGet, "/bundle", holdoutToken, uid, "1", "", placement.RunID, placement.WorkerID, http.StatusUnauthorized)

	rec = bearerReq(router, http.MethodPost, ownerPath+"/verify", ownerToken)
	var later evalsvc.HoldoutMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &later); rec.Code != http.StatusAccepted || err != nil ||
		later.AttemptID == nil || *later.AttemptID == attempt || later.Version != queued.Version || later.Revision != queued.Revision {
		t.Fatal("retry did not queue independent work for the same attachment")
	}

	rec = bearerReq(router, http.MethodGet, ownerPath+"?attempt="+attempt.String(), ownerToken)
	var receipt evalsvc.HoldoutMetadata
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &receipt) != nil ||
		receipt.AttemptID == nil || *receipt.AttemptID != attempt || receipt.Version != queued.Version || receipt.Revision != queued.Revision ||
		receipt.BaseSHA != strings.Repeat("2", 40) || receipt.BaseSHA != queued.BaseSHA ||
		receipt.BundleDigest != fmt.Sprintf("%x", sha256.Sum256([]byte(manifest))) ||
		receipt.BundleDigest != queued.BundleDigest || receipt.ImageDigest != digest || receipt.ImageDigest != queued.ImageDigest ||
		receipt.Verification != "red" || receipt.ElapsedMS == nil || (cli == nil && *receipt.ElapsedMS != 23) ||
		strings.Contains(rec.Body.String(), "Fixture.Red") || strings.Contains(rec.Body.String(), "private") ||
		strings.Contains(rec.Body.String(), "holdout_test.go") {
		t.Fatal("owner verification metadata was incomplete or exposed manifest data")
	}
	if cli != nil {
		cli.wantReceipt(t, receipt)
	}
	confirmPath := strings.TrimSuffix(ownerPath, "/holdout") + "/confirm"
	rec = bearerReqBody(router, http.MethodPost, confirmPath, ownerToken, fmt.Sprintf(`{"revision":%d}`, receipt.Revision))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "holdout_admission_unavailable") {
		t.Fatal("verified attached draft admitted with holdouts enabled")
	}
}
