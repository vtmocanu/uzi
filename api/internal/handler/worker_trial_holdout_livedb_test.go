package handler

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestTrialHoldoutResultSettlementMatrixLiveDB(t *testing.T) {
	h, _, pool := cliLiveDB(t)
	h.cfg.WorkerHostingEnabled = true
	h.cfg.ControllerTokenSHA256 = jointoken.Hash(testControllerToken)
	h.evalSvc = evalsvc.New(pool, nil, nil)
	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(owner[:]))
	settingstest.Set(t, pool, evalsvc.HoldoutsEnabledKey, "true")
	cliMustExec(t, pool, `INSERT INTO eval_holdout_images (digest) VALUES ($1)`, image)
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_provisions WHERE attempt_id IN
			(SELECT a.id FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id WHERE e.owner_user_id=$1)`, owner)
		cliMustExec(t, pool, `DELETE FROM eval_holdout_attempts WHERE eval_id IN (SELECT id FROM evals WHERE owner_user_id=$1)`, owner)
		cliMustExec(t, pool, `DELETE FROM evals WHERE owner_user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM runs WHERE user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
	})
	routes := holdoutRouteFixture{
		router: controllerRoutes(h), image: image,
		manifest: fmt.Sprintf(`{"version":1,"files":[],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"Suite.Case"}`, image),
	}
	for _, tc := range []struct {
		name, verdict, reason, evidence string
		launch                          bool
	}{
		{"pass", "pass", "", `,"evidence":{"build_succeeded":true,"exit_code":0,"declared_case":"passed"}`, true},
		{"assertion failure", "fail", "", `,"evidence":{"build_succeeded":true,"exit_code":1,"declared_case":"failed"}`, true},
		{"compilation failure", "fail", "compile_failed", `,"evidence":{"build_failure":"compile_failed"}`, true},
		{"missing dependency", "ungradable", "dependency_unavailable", `,"evidence":{"build_failure":"dependency_unavailable"}`, true},
		{"overlay conflict", "ungradable", "overlay_conflict", "", false},
		{"timeout", "ungradable", "timeout", "", true},
		{"lost launch reply", "ungradable", "timeout", "", true},
		{"cleanup before spend settlement", "ungradable", "timeout", "", true},
		{"cancel after launch reservation", "ungradable", "cancelled", "", true},
		{"oom", "ungradable", "oom", "", true},
		{"invalid report", "ungradable", "setup_failed", `,"evidence":{"build_succeeded":true,"exit_code":1,"declared_case":"invalid"}`, true},
		{"other setup failure", "ungradable", "setup_failed", "", false},
		{"report exit mismatch", "ungradable", "inconsistent_result", `,"evidence":{"build_succeeded":true,"exit_code":0,"declared_case":"failed"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			eval, err := h.q.CreateEval(ctx, store.CreateEvalParams{OwnerUserID: owner, RepoID: repo,
				IdempotencyKey: uuid.NewString(), IssueIid: 42, IssueDigest: strings.Repeat("a", 64),
				BaseSha: strings.Repeat("b", 40), MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}")})
			must(err)
			meta, err := h.evalSvc.PutHoldout(ctx, owner, eval.ID, strings.NewReader(routes.manifest), h.box)
			must(err)
			receipt, err := h.evalSvc.RequestHoldoutVerification(ctx, owner, eval.ID)
			must(err)
			if receipt.AttemptID == nil {
				t.Fatal("no verification attempt")
			}
			cliMustExec(t, pool, `UPDATE eval_holdout_attempts SET state='finished' WHERE id=$1`, *receipt.AttemptID)
			cliMustExec(t, pool, `INSERT INTO eval_holdout_results (attempt_id,verdict,elapsed_ms) VALUES ($1,'red',1)`, *receipt.AttemptID)
			_, err = h.q.ConfirmEvalWithHoldout(ctx, store.ConfirmEvalWithHoldoutParams{
				ID: eval.ID, OwnerUserID: owner, Revision: meta.Revision,
				HoldoutVersion:               pgtype.Int4{Int32: meta.Version, Valid: true},
				HoldoutVerificationAttemptID: pgconv.UUID(*receipt.AttemptID),
			})
			must(err)
			candidate, err := h.q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{EvalID: eval.ID, Label: "a", Harness: "claude", Model: "sonnet", Trials: 1})
			must(err)
			trial, err := h.q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
			must(err)
			cliMustExec(t, pool, `UPDATE eval_trials SET status='completed',finished_at=clock_timestamp(),
				usage_finalized_at=clock_timestamp(),usage_snapshot='{}',cost_status='unreported',
				artifact_receipt_id=$2,artifact_worker_id=$3,artifact_claim_generation=1,artifact_digest=repeat('c',64),
				tree_sha=repeat('d',40),patch_sha256=repeat('e',64),patch='',patch_size=0 WHERE id=$1`,
				trial.ID, uuid.New(), uuid.New())
			cliMustExec(t, pool, `UPDATE evals SET status='grading' WHERE id=$1`, eval.ID)
			must(h.evalSvc.Advance(ctx, owner, eval.ID))
			var attempt uuid.UUID
			must(pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1 AND trial_id=$2`, eval.ID, trial.ID).Scan(&attempt))
			p := routes.place(t, attempt, true)
			claim := decodeHoldoutReply[evalsvc.HoldoutClaim](t, p.worker(t, http.MethodPost, "/claim", 0, "", http.StatusOK))
			result := fmt.Sprintf(`{"verdict":%q,"reason":%q,"elapsed_ms":4%s}`, tc.verdict, tc.reason, tc.evidence)
			if tc.reason == "cancelled" {
				result = `{"verdict":"pass","elapsed_ms":4,"evidence":{"build_succeeded":true,"exit_code":0,"declared_case":"passed"}}`
			}
			if tc.launch {
				p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, result, http.StatusConflict)
			}
			if tc.launch || tc.reason == "overlay_conflict" {
				// The separate mounted executable proof verifies real reconstruction.
				// This matrix begins at its trusted stage boundary.
				cliMustExec(t, pool, `UPDATE eval_holdout_attempts SET artifact_released_at=clock_timestamp(),
					artifact_verified_at=clock_timestamp(),bundle_released_at=clock_timestamp(),
					bundle_validated_at=clock_timestamp() WHERE id=$1`, attempt)
			}
			if tc.launch {
				proof := claim.TrialHoldoutProof
				proof.AttemptID = attempt
				body, err := json.Marshal(proof)
				must(err)
				p.worker(t, http.MethodPost, "/stage-verified", claim.ClaimGeneration, string(body), http.StatusNoContent)
				const invalidOverlay = `{"verdict":"ungradable","reason":"overlay_conflict","elapsed_ms":4}`
				if tc.name == "pass" {
					p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, invalidOverlay, http.StatusConflict)
				}
				p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusOK)
				if tc.name == "pass" {
					p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, invalidOverlay, http.StatusConflict)
				}
			}
			cleanupFirst := tc.name == "cleanup before spend settlement"
			wantStatus := "completed"
			if tc.reason == "cancelled" {
				// The worker already has a grant; model the controller
				// stopping its pod before the delayed create can be used.
				_, err := h.evalSvc.Cancel(ctx, owner, eval.ID)
				must(err)
				wantStatus = "cancelled"
				p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusConflict)
				p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, result, http.StatusConflict)
			} else if tc.name == "lost launch reply" || cleanupFirst {
				// The committed reservation survived while the worker never
				// reached Docker create. A fresh service resumes from the DB.
				p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusConflict)
				cliMustExec(t, pool, `UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()-interval '1 second' WHERE id=$1`, attempt)
				if cleanupFirst {
					p.cleanup(t)
					cliMustExec(t, pool, `UPDATE evals SET spend_threshold_usd=0 WHERE id=$1`, eval.ID)
				}
				restarted := evalsvc.New(pool, nil, nil)
				must(restarted.Advance(ctx, owner, eval.ID))
				status := http.StatusConflict
				if cleanupFirst {
					status = http.StatusUnauthorized
				}
				p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, result, status)
			} else {
				p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, result, http.StatusNoContent)
			}
			var verdict, reason, status string
			var finished bool
			must(pool.QueryRow(ctx, `SELECT o.verdict,COALESCE(o.reason,''),e.status,e.finished_at IS NOT NULL
				FROM eval_trial_holdout_outcomes o JOIN evals e ON e.id=o.eval_id
				WHERE o.eval_id=$1 AND o.trial_id=$2 AND o.attempt_id=$3`, eval.ID, trial.ID, attempt).
				Scan(&verdict, &reason, &status, &finished))
			if verdict != tc.verdict || reason != tc.reason || status != wantStatus || !finished {
				t.Fatalf("outcome %s/%s and eval %s (finished %t)", verdict, reason, status, finished)
			}
			if !cleanupFirst {
				p.cleanup(t)
			}
		})
	}
}

type holdoutRouteFixture struct {
	router   http.Handler
	image    string
	manifest string
}

type placedHoldoutRouteFixture struct {
	holdoutRouteFixture
	provision                                  evalsvc.HoldoutProvision
	profile                                    string
	podUID, node, secretUID, localImage, token string
}

func (f holdoutRouteFixture) controller(t *testing.T, method, suffix, profile string, body any, want int) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/api/controller/holdouts"+suffix, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+testControllerToken)
	req.Header.Set(holdoutControllerCapabilityHeader, profile)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("controller %s %s profile=%s: got %d, want %d with no-store", method, suffix, profile, rec.Code, want)
	}
	return rec
}

func (f holdoutRouteFixture) place(t *testing.T, attempt uuid.UUID, trial bool) *placedHoldoutRouteFixture {
	t.Helper()
	profile := evalsvc.HoldoutPlacementProfile
	base := "/" + attempt.String()
	body := map[string]string{"namespace": "holdout-workers"}
	if trial {
		profile = evalsvc.HoldoutTrialProfile
		f.controller(t, http.MethodPost, base+"/provision", evalsvc.HoldoutPlacementProfile, body, http.StatusServiceUnavailable)
	}
	hasWork := func(profile string) bool {
		t.Helper()
		// Start at the predecessor so other fixture rows cannot crowd this attempt off the page.
		cursor := attempt
		for i := len(cursor) - 1; i >= 0; i-- {
			cursor[i]--
			if cursor[i] != 255 {
				break
			}
		}
		for _, work := range decodeHoldoutReply[[]evalsvc.HoldoutControllerWork](t,
			f.controller(t, http.MethodGet, "?after="+cursor.String(), profile, nil, http.StatusOK)) {
			if work.AttemptID == attempt && !work.Stop {
				return true
			}
		}
		return false
	}
	if !hasWork(profile) || (trial && hasWork(evalsvc.HoldoutPlacementProfile)) {
		t.Fatal("controller discovery did not respect the attempt's profile")
	}
	provision := decodeHoldoutReply[evalsvc.HoldoutProvision](t, f.controller(t, http.MethodPost, base+"/provision", profile, body, http.StatusOK))
	if provision.AttemptID != attempt || provision.Trial != trial || provision.RunID == nil ||
		provision.WorkerID == nil || provision.ImageDigest != f.image {
		t.Fatal("controller returned the wrong provision coordinates")
	}
	p := &placedHoldoutRouteFixture{
		holdoutRouteFixture: f, provision: provision, profile: profile,
		podUID: "pod-" + attempt.String(), node: "fixture-node", secretUID: "secret-" + attempt.String(),
		localImage: "sha256:" + strings.Repeat("b", 64),
	}
	if !trial {
		p.localImage = f.image
	}
	secret := decodeHoldoutReply[evalsvc.HoldoutCreateAuthorization](t,
		p.transition(t, "authorize", map[string]any{"resource": "secret"}))
	if secret.JoinToken == "" {
		t.Fatal("secret authorization omitted its join token")
	}
	p.provision, p.token = secret.HoldoutProvision, secret.JoinToken
	p.observe(t, evalsvc.HoldoutProvisionSecret, p.secretUID, "")
	pod := decodeHoldoutReply[evalsvc.HoldoutCreateAuthorization](t,
		p.transition(t, "authorize", map[string]any{"resource": "pod"}))
	if pod.JoinToken != "" {
		t.Fatal("pod authorization disclosed the join token")
	}
	p.provision = pod.HoldoutProvision
	p.observe(t, evalsvc.HoldoutProvisionPod, p.podUID, p.node)
	evidence := evalsvc.HoldoutProfileEvidence{
		PodUID: p.podUID, NodeName: p.node, ObservedAt: time.Now().UTC(), ImageDigest: f.image, LocalImageID: p.localImage,
		Rootless: true, Preloaded: true, OuterCgroupEnforced: true, CgroupControlsHidden: true,
		CPUMillis: 1000, MemoryBytes: 2 << 30, PIDs: 128, ScratchBytes: 512 << 20, StageBytes: 256 << 20,
	}
	p.provision = decodeHoldoutReply[evalsvc.HoldoutProvision](t, p.transition(t, "bind", map[string]any{"profile": evidence}))
	if !p.provision.Bound || p.provision.Trial != trial || p.provision.PodUID != p.podUID {
		t.Fatal("controller did not bind the intended pod")
	}
	return p
}

func (p *placedHoldoutRouteFixture) transition(t *testing.T, action string, fields map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return p.transitionStatus(t, action, fields, http.StatusOK)
}

func (p *placedHoldoutRouteFixture) transitionStatus(t *testing.T, action string, fields map[string]any, status int) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"action": action, "revision": p.provision.Revision}
	for key, value := range fields {
		body[key] = value
	}
	return p.controller(t, http.MethodPost, "/"+p.provision.AttemptID.String()+"/transition", p.profile, body, status)
}

func (p *placedHoldoutRouteFixture) observe(t *testing.T, resource evalsvc.HoldoutProvisionResource, uid, node string) {
	t.Helper()
	p.provision = decodeHoldoutReply[evalsvc.HoldoutProvision](t, p.transition(t, "observe", map[string]any{
		"observation": evalsvc.HoldoutCreateObservation{Resource: resource, Outcome: evalsvc.HoldoutCreateSucceeded, UID: uid, NodeName: node},
	}))
}

func (p *placedHoldoutRouteFixture) cleanup(t *testing.T) {
	t.Helper()
	p.provision = decodeHoldoutReply[evalsvc.HoldoutProvision](t, p.transition(t, "stop", nil))
	p.provision = decodeHoldoutReply[evalsvc.HoldoutProvision](t, p.transition(t, "process_stopped", map[string]any{
		"pod_uid": p.podUID, "node_name": p.node,
	}))
	if p.provision.Trial {
		p.transitionStatus(t, "cleanup", map[string]any{
			"cleanup": evalsvc.HoldoutCleanupEvidence{
				PodUID: p.podUID, NodeName: p.node, PodTerminated: true, SecretUID: p.secretUID, JoinRemoved: true,
			},
		}, http.StatusConflict)
	}
	p.provision = decodeHoldoutReply[evalsvc.HoldoutProvision](t, p.transition(t, "cleanup", map[string]any{
		"cleanup": evalsvc.HoldoutCleanupEvidence{
			PodUID: p.podUID, NodeName: p.node, PodTerminated: true, VolumesRemoved: true, SecretUID: p.secretUID, JoinRemoved: true,
		},
	}))
	if !p.provision.Stopped {
		t.Fatal("provision did not confirm teardown")
	}
	p.worker(t, http.MethodGet, "/bundle", 1, "", http.StatusUnauthorized)
}

func (p *placedHoldoutRouteFixture) worker(t *testing.T, method, suffix string, generation int64, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/holdout-worker/"+p.provision.AttemptID.String()+suffix, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Uzi-Holdout-Run", p.provision.RunID.String())
	req.Header.Set("X-Uzi-Holdout-Worker", p.provision.WorkerID.String())
	req.Header.Set("X-Uzi-Holdout-Pod", p.podUID)
	req.Header.Set("X-Uzi-Holdout-Image", p.image)
	if p.provision.Trial {
		req.Header.Set("X-Uzi-Holdout-Protocol", p.profile)
	}
	if generation != 0 {
		req.Header.Set("X-Uzi-Holdout-Generation", strconv.FormatInt(generation, 10))
	}
	rec := httptest.NewRecorder()
	p.router.ServeHTTP(rec, req)
	if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("dedicated worker %s %s: got %d, want %d with no-store", method, suffix, rec.Code, want)
	}
	return rec
}

func (p *placedHoldoutRouteFixture) releaseBundle(t *testing.T, generation int64) {
	t.Helper()
	bundle := p.worker(t, http.MethodGet, "/bundle", generation, "", http.StatusOK)
	if bundle.Body.String() != p.manifest {
		t.Fatal("custody did not release the pinned bundle bytes")
	}
}

func assertHoldoutArtifactFrame(t *testing.T, artifact *httptest.ResponseRecorder, patch []byte) {
	t.Helper()
	header, rawPatch, framed := bytes.Cut(artifact.Body.Bytes(), []byte{'\n'})
	var source holdoutFetchSource
	if !framed || len(header)+1 > holdoutArtifactSourceLineLimit || !bytes.Equal(rawPatch, patch) ||
		artifact.Header().Get("Content-Type") != "application/octet-stream" ||
		artifact.Header().Get("X-Uzi-Holdout-Repo") != "" || artifact.Header().Get("X-Uzi-Holdout-Authorization") != "" ||
		json.Unmarshal(header, &source) != nil || source.RepoURL != "https://forge.e2e/g/r.git" ||
		source.Authorization != holdoutTrialBasicCredential() {
		t.Fatal("artifact route did not return the private source line and the exact raw patch")
	}
}

func (p *placedHoldoutRouteFixture) runTrial(t *testing.T, trial uuid.UUID, base string, proof evalsvc.TrialHoldoutProof, patch []byte, expectation string) {
	t.Helper()
	rec := p.worker(t, http.MethodPost, "/claim", 0, "", http.StatusOK)
	wire := decodeHoldoutReply[map[string]json.RawMessage](t, rec)
	if _, leaked := wire["source"]; leaked || strings.Contains(rec.Body.String(), "https://forge.e2e") {
		t.Fatal("trial claim disclosed acquisition source")
	}
	claim := decodeHoldoutReply[evalsvc.HoldoutClaim](t, rec)
	if !claim.Trial || claim.TrialHoldoutArtifact == nil || claim.TrialID != trial ||
		claim.ArtifactReceiptID != proof.ArtifactReceiptID || claim.ArtifactDigest != proof.ArtifactDigest ||
		claim.TreeSHA != proof.TreeSHA || claim.AttemptID != p.provision.AttemptID ||
		claim.PatchSHA != fmt.Sprintf("%x", sha256.Sum256(patch)) ||
		claim.BaseSHA != base || claim.LocalImageID != p.localImage || claim.ClaimGeneration != 1 ||
		claim.RunID != *p.provision.RunID || claim.WorkerID != *p.provision.WorkerID {
		t.Fatal("trial claim did not authorize the exact frozen artifact and local image")
	}
	refresh := evalsvc.HoldoutProfileEvidence{
		PodUID: p.podUID, NodeName: p.node, ObservedAt: time.Now().UTC(), ImageDigest: p.image,
		LocalImageID: "sha256:" + strings.Repeat("c", 64),
		Rootless:     true, Preloaded: true, OuterCgroupEnforced: true, CgroupControlsHidden: true,
		CPUMillis: 1000, MemoryBytes: 2 << 30, PIDs: 128, ScratchBytes: 512 << 20, StageBytes: 256 << 20,
	}
	p.transitionStatus(t, "bind", map[string]any{"profile": refresh}, http.StatusConflict)
	refresh.LocalImageID = p.localImage
	p.transition(t, "bind", map[string]any{"profile": refresh})

	proof.AttemptID = claim.AttemptID
	gen := claim.ClaimGeneration
	p.worker(t, http.MethodGet, "/artifact", gen+1, "", http.StatusConflict)
	p.worker(t, http.MethodGet, "/bundle", gen, "", http.StatusConflict)
	artifact := p.worker(t, http.MethodGet, "/artifact", gen, "", http.StatusOK)
	assertHoldoutArtifactFrame(t, artifact, patch)
	p.worker(t, http.MethodGet, "/artifact", gen, "", http.StatusConflict)

	encode := func(proof evalsvc.TrialHoldoutProof) string {
		t.Helper()
		raw, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	mismatched := proof
	mismatched.ArtifactReceiptID = uuid.New()
	p.worker(t, http.MethodPost, "/artifact-verified", gen, encode(mismatched), http.StatusConflict)
	replayed := proof
	replayed.AttemptID = uuid.New()
	p.worker(t, http.MethodPost, "/artifact-verified", gen, encode(replayed), http.StatusConflict)
	p.worker(t, http.MethodPost, "/artifact-verified", gen, encode(proof), http.StatusNoContent)
	p.releaseBundle(t, gen)
	p.worker(t, http.MethodPost, "/launch", gen, "", http.StatusConflict)

	result := `{"verdict":"ungradable","reason":"overlay_conflict","elapsed_ms":17}`
	if expectation == "pass" {
		p.worker(t, http.MethodPost, "/stage-verified", gen, encode(mismatched), http.StatusConflict)
		p.worker(t, http.MethodPost, "/stage-verified", gen, encode(proof), http.StatusNoContent)
		launch := decodeHoldoutReply[struct {
			LocalImageID string `json:"local_image_id"`
		}](t, p.worker(t, http.MethodPost, "/launch", gen, "", http.StatusOK))
		if launch.LocalImageID != p.localImage {
			t.Fatal("trial launch did not return the controller-attested image ID")
		}
		p.worker(t, http.MethodPost, "/launch", gen, "", http.StatusConflict)
		result = `{"verdict":"pass","elapsed_ms":23,"evidence":{"build_succeeded":true,"exit_code":0,"declared_case":"passed"}}`
	}
	p.worker(t, http.MethodPost, "/result", gen+1, result, http.StatusConflict)
	p.worker(t, http.MethodPost, "/result", gen, result, http.StatusNoContent)
	p.worker(t, http.MethodPost, "/result", gen, result, http.StatusConflict)
}
