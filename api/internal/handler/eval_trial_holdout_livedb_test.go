package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

const (
	holdoutTrialOverlay     = "private_probe/check.txt"
	holdoutTrialContentMark = "synthetic holdout assertion contents"
	holdoutTrialPrivateText = holdoutTrialContentMark + ": candidate fixes the issue"
	holdoutTrialAssertion   = "Fixture.privateCheck"
	holdoutTrialIssueBody   = "Public behavior: repair the sample implementation."
	holdoutTrialForgeToken  = "synthetic-holdout-forge"
)

type holdoutTrialForge struct {
	evalFlowForge
	base string
}

func (*holdoutTrialForge) GetIssue(_ context.Context, _, iid int64) (forge.Issue, error) {
	return forge.Issue{IID: iid, State: "opened", Title: "Eval issue", Description: holdoutTrialIssueBody}, nil
}

func (f *holdoutTrialForge) LookupCommit(context.Context, int64, string) (string, error) {
	return f.base, nil
}

type holdoutTrialGitArtifact struct {
	patch, pack   []byte
	tree, neutral string
}

func holdoutTrialGitFixtures(t *testing.T, emptyFirstPatch bool) (string, string, string, [2]holdoutTrialGitArtifact) {
	t.Helper()
	dir := t.TempDir()
	env := append(isolatedGitEnv(t), "TMPDIR="+os.Getenv("TMPDIR"))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	git := func(input string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // Literal Git fixture commands with temporary paths and generated IDs.
		cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("fixture git %s: %v", args[0], err)
		}
		return out
	}
	git("", "init", "--bare", "--object-format=sha1", "--template=")
	tree := func(sample string, conflict bool) string {
		t.Helper()
		blob := func(content string) string {
			t.Helper()
			return strings.TrimSpace(string(git(content+"\n", "hash-object", "-w", "--stdin")))
		}
		input := "100644 blob " + blob(sample) + "\tsample.txt\n"
		input += "100644 blob " + blob(holdoutTrialDependency) + "\toffline-requirement.txt\n"
		if conflict {
			// A public file blocks the private overlay's parent directory.
			input += "100644 blob " + blob("candidate blocks the overlay directory") + "\tprivate_probe\n"
		}
		return strings.TrimSpace(string(git(input, "mktree")))
	}
	baseTree := tree("base implementation", false)
	baseCommit := fmt.Sprintf("tree %s\nauthor Fixture <fixture@example.test> 1 +0000\ncommitter Fixture <fixture@example.test> 1 +0000\n\nbase\n", baseTree)
	base := strings.TrimSpace(string(git(baseCommit, "hash-object", "-w", "-t", "commit", "--stdin")))
	basePack := git(base+"\n", "pack-objects", "--stdout", "--revs")
	packFile := filepath.Join(dir, "synthetic-base.pack")
	if err := os.WriteFile(packFile, basePack, 0o600); err != nil {
		t.Fatal(err)
	}
	var artifacts [2]holdoutTrialGitArtifact
	candidateTrees := [2]string{tree("candidate fixes the issue", false), tree("base implementation", true)}
	if emptyFirstPatch {
		candidateTrees[0] = baseTree
	}
	for i, candidateTree := range candidateTrees {
		commit := fmt.Sprintf("tree %s\nparent %s\nauthor Uzi Eval <eval@uzi.invalid> 0 +0000\ncommitter Uzi Eval <eval@uzi.invalid> 0 +0000\n\nEval artifact\n", candidateTree, base)
		neutral := strings.TrimSpace(string(git(commit, "hash-object", "-w", "-t", "commit", "--stdin")))
		patch := git("", "diff", "--binary", "--full-index", "--no-renames", baseTree, candidateTree)
		pack := git(neutral+"\n^"+base+"\n", "pack-objects", "--stdout", "--revs", "--window=0")
		if (len(patch) == 0) != (emptyFirstPatch && i == 0) {
			t.Fatal("candidate fixture has an empty patch")
		}
		artifacts[i] = holdoutTrialGitArtifact{patch: patch, pack: pack, tree: candidateTree, neutral: neutral}
	}
	return base, baseTree, packFile, artifacts
}

func TestEvalHoldoutTrialReportLiveDB(t *testing.T) {
	testEvalHoldoutTrialReportLiveDB(t, false)
}

func TestEvalHoldoutEmptyArtifactLiveDB(t *testing.T) {
	t.Setenv("UZI_HOLDOUT_E2E_CLI", "")
	t.Setenv("UZI_HOLDOUT_E2E_ACQUISITION", "")
	testEvalHoldoutTrialReportLiveDB(t, true)
}

type holdoutLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *holdoutLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func captureHoldoutLogs(t *testing.T) {
	t.Helper()
	var captured holdoutLogBuffer
	prev := slog.Default()
	logger := slog.New(slog.NewTextHandler(&captured, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slog.SetDefault(logger)
	const marker = "holdout fixture log capture"
	logger.Info(marker)
	t.Cleanup(func() {
		slog.SetDefault(prev)
		captured.mu.Lock()
		defer captured.mu.Unlock()
		if !bytes.Contains(captured.buf.Bytes(), []byte(marker)) {
			t.Fatal("API log capture missed its positive control")
		}
		assertNoHoldoutModelInput(t, "API logs", captured.buf.Bytes())
		assertNoHoldoutSourceCredential(t, "API logs", captured.buf.Bytes())
	})
}

func testEvalHoldoutTrialReportLiveDB(t *testing.T, emptyFirstPatch bool) {
	t.Helper()
	captureHoldoutLogs(t)
	fixture, _, pool := cliLiveDB(t)
	base, baseTree, basePack, artifacts := holdoutTrialGitFixtures(t, emptyFirstPatch)

	fixture.cfg.WorkerHostingEnabled = true
	fixture.cfg.ControllerTokenSHA256 = jointoken.Hash(testControllerToken)
	fixture.cfg.ForgeAllowedBaseURLs = []string{"https://forge.e2e"}
	forges := forgesvc.NewWithForgeBuilder(fixture.q, fixture.box, time.Second, nil,
		func(forge.Type, string, string, time.Duration) (forge.Forge, error) {
			return &holdoutTrialForge{base: base}, nil
		})
	wsvc := workersvc.New(fixture.q, fixture.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), RunMaxIterations: 10, PlanMaxRevisions: 2,
		SkillMaxBytes: 65536, SkillsMaxPerRun: 20,
	})
	wsvc.SetVault(fixture.vault)
	wsvc.SetTxBeginner(pool)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, wsvc, nil, fixture.hub, fixture.settings)
	h.SetNotifier(notifysvc.New(fixture.q, nil, 0, nil))
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)

	owner := cliSeedUser(t, pool, false)
	ownerToken := cliMintToken(t, pool, owner, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)
	pat, err := forges.EncryptToken(holdoutTrialForgeToken)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := fixture.box.Seal([]byte("synthetic-holdout-model"))
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, "UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1", owner, pat)
	cliMustExec(t, pool, `INSERT INTO user_secrets (user_id,kind,label,ciphertext,sealed_with,is_default)
		VALUES ($1,'anthropic_token','holdout fixture',$2,'master',true)`, owner, credential)
	modelToken, modelHash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO workers (user_id,name,token_hash,status) VALUES ($1,'holdout model worker',$2,'online')`, owner, modelHash)

	settingstest.Set(t, pool, evalsvc.HoldoutsEnabledKey, "true")
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(owner[:]))
	missingImage := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(owner.String()+":missing")))
	cliMustExec(t, pool, `INSERT INTO eval_holdout_images (digest) VALUES ($1), ($2)`, image, missingImage)
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_provisions WHERE attempt_id IN
			(SELECT a.id FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id WHERE e.owner_user_id=$1)`, owner)
		cliMustExec(t, pool, `DELETE FROM eval_holdout_attempts WHERE eval_id IN (SELECT id FROM evals WHERE owner_user_id=$1)`, owner)
		cliMustExec(t, pool, `DELETE FROM evals WHERE owner_user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM runs WHERE user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM workers WHERE user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM eval_holdout_images WHERE digest IN ($1, $2)`, image, missingImage)
	})

	executables := newHoldoutTrialExecutables(t, router, ownerToken, basePack, image, missingImage)
	callOwner := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := bearerReqBody(router, method, path, ownerToken, body)
		if rec.Code != status {
			t.Fatalf("owner %s %s: got %d, want %d, body %s", method, path, rec.Code, status, rec.Body.String())
		}
		return rec
	}
	draftBody := fmt.Sprintf(`{"repo_id":%q,"issue_iid":42,"base_sha":%q,"idempotency_key":"trial-holdout",
		"publish":"local","lead_reviewer":{"harness":"claude","model":"opus"},
		"candidates":[{"label":"a","harness":"claude","model":"sonnet","trials":1},{"label":"b","harness":"claude","model":"sonnet","trials":1}]}`, repo, base)
	draft := decodeHoldoutReply[evalsvc.View](t, callOwner(http.MethodPost, "/api/evals", draftBody, http.StatusCreated))
	if draft.Status != "draft" || draft.AdmissionSummary.BaseSHA != base {
		t.Fatalf("unexpected draft status or base: %s %s", draft.Status, draft.AdmissionSummary.BaseSHA)
	}
	evalPath := "/api/evals/" + draft.ID.String()
	holdoutPath := evalPath + "/holdout"
	attach := func(digest string, revision int32) (holdoutRouteFixture, evalsvc.HoldoutMetadata) {
		t.Helper()
		manifest := fmt.Sprintf(`{"version":1,"files":[{"path":%q,"content":%q}],"build_argv":["build","--offline"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":%q}`,
			holdoutTrialOverlay, holdoutTrialPrivateText, digest, holdoutTrialAssertion)
		attachment := decodeHoldoutReply[evalsvc.HoldoutMetadata](t, callOwner(http.MethodPut, holdoutPath, manifest, http.StatusOK))
		if attachment.Revision != revision || attachment.BaseSHA != base || attachment.ImageDigest != digest {
			t.Fatal("attachment was not pinned to the draft revision, base and image")
		}
		return holdoutRouteFixture{router: router, image: digest, manifest: manifest}, attachment
	}
	custody, attachment := attach(missingImage, draft.Revision+1)
	verify := func(result, expectation string) evalsvc.HoldoutMetadata {
		t.Helper()
		cli := startHoldoutCLIRouteHarness(t, router, holdoutPath, ownerToken, draft.ID)
		var queued *httptest.ResponseRecorder
		if cli == nil {
			queued = callOwner(http.MethodPost, holdoutPath+"/verify", "", http.StatusAccepted)
		} else {
			queued = cli.obtainQueue(t)
		}
		if queued.Code != http.StatusAccepted {
			t.Fatalf("base verification queue returned %d", queued.Code)
		}
		meta := decodeHoldoutReply[evalsvc.HoldoutMetadata](t, queued)
		if meta.AttemptID == nil {
			t.Fatal("verification did not return an attempt ID")
		}
		placed := custody.place(t, *meta.AttemptID, false)
		if executables.acquisition != "" {
			executables.runWorker(t, placed, expectation, baseTree)
		} else {
			claim := decodeHoldoutReply[evalsvc.HoldoutClaim](t, placed.worker(t, http.MethodPost, "/claim", 0, "", http.StatusOK))
			if claim.Trial || claim.BaseSHA != base || claim.ClaimGeneration != 1 {
				t.Fatal("base verification received the wrong claim")
			}
			placed.releaseBundle(t, claim.ClaimGeneration)
			placed.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusNoContent)
			placed.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, result, http.StatusNoContent)
		}
		placed.cleanup(t)
		receipt := decodeHoldoutReply[evalsvc.HoldoutMetadata](t, callOwner(http.MethodGet, holdoutPath+"?attempt="+meta.AttemptID.String(), "", http.StatusOK))
		if cli != nil {
			if expectation == "dependency_unavailable" {
				cli.wantMissingDependency(t)
			} else {
				cli.wantReceipt(t, receipt)
			}
		}
		return receipt
	}

	confirmation := func(revision int32) string {
		return fmt.Sprintf(`{"revision":%d,"confirm_grading":true,"confirm_pairwise_grading":true}`, revision)
	}
	missing := verify(`{"verdict":"ungradable","reason":"base_setup_failed","elapsed_ms":13}`, "dependency_unavailable")
	if missing.AttemptID == nil || missing.Verification != "ungradable" || missing.Reason != "base_setup_failed" {
		t.Fatalf("missing offline prerequisite was not recorded: %+v", missing)
	}
	refused := callOwner(http.MethodPost, evalPath+"/confirm", confirmation(attachment.Revision), http.StatusConflict)
	if !strings.Contains(refused.Body.String(), "holdout_verification_required") {
		t.Fatalf("unexpected confirmation refusal: %s", refused.Body.String())
	}
	current := decodeHoldoutReply[evalsvc.View](t, callOwner(http.MethodGet, evalPath, "", http.StatusOK))
	if current.Status != "draft" {
		t.Fatalf("failed base setup changed the draft to %q", current.Status)
	}
	for _, trial := range current.Trials {
		if trial.RunID != nil || trial.Status != "not_started" {
			t.Fatal("failed base setup admitted trial work")
		}
	}
	custody, attachment = attach(image, attachment.Revision+1)
	red := verify(`{"verdict":"red","elapsed_ms":23,"evidence":{"build_succeeded":true,"exit_code":7,"declared_case":"failed"}}`, "failed")
	if red.Verification != "red" || red.AttemptID == nil || *red.AttemptID == *missing.AttemptID {
		t.Fatalf("retry did not verify red on the base: %+v", red)
	}
	running := decodeHoldoutReply[evalsvc.View](t, callOwner(http.MethodPost, evalPath+"/confirm", confirmation(attachment.Revision), http.StatusOK))
	if running.Status != "running" || len(running.Trials) != len(artifacts) {
		t.Fatalf("verified draft did not admit two trials: %+v", running)
	}
	ctx := t.Context()
	eval, err := fixture.q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: draft.ID, OwnerUserID: owner})
	if err != nil || eval.HoldoutVersion.Int32 != red.Version || eval.HoldoutVerificationAttemptID != pgconv.UUID(*red.AttemptID) {
		t.Fatalf("eval did not freeze the verified red receipt: %v", err)
	}

	advance := func() {
		t.Helper()
		if err := h.evalSvc.Advance(ctx, owner, draft.ID); err != nil {
			t.Fatal(err)
		}
	}
	modelWorker := holdoutReportModelWorker{router: router, token: modelToken}
	modelWorker.call(t, http.MethodPost, "/register", 0,
		`{"version":"test","template":"base","protocol_capabilities":["eval_trial_v1","eval_grade_v1","eval_grade_pairwise_v1","run_env_v1"]}`, http.StatusOK)
	var frozen [2]evalsvc.TrialHoldoutProof
	for i, trial := range running.Trials {
		claim := modelWorker.claim(t, "eval_trial")
		runID := uuid.MustParse(claim.RunID)
		if claim.EvalTrial == nil || claim.EvalTrial.BaseSHA != base || claim.IssueDescription != holdoutTrialIssueBody {
			t.Fatal("ordinary trial claim omitted the pinned base or public issue body")
		}
		row, err := fixture.q.GetEvalTrialByRun(ctx, pgconv.UUID(runID))
		if err != nil || row.ID != trial.ID {
			t.Fatalf("ordinary worker claimed a different trial: %v", err)
		}
		modelWorker.call(t, http.MethodPost, "/runs/"+claim.RunID+"/state", 0,
			fmt.Sprintf(`{"status":"running","claim_generation":%d}`, claim.ClaimGeneration), http.StatusOK)
		receipt := modelWorker.upload(t, runID, claim.ClaimGeneration, base, artifacts[i])
		row, err = fixture.q.GetEvalTrialByRun(ctx, pgconv.UUID(runID))
		if err != nil || row.Status != "completed" || row.ArtifactReceiptID != pgconv.UUID(receipt.ID) ||
			row.TreeSha.String != artifacts[i].tree || !bytes.Equal(row.Patch, artifacts[i].patch) {
			t.Fatalf("artifact upload did not freeze the trial: %v", err)
		}
		frozen[i] = evalsvc.TrialHoldoutProof{ArtifactReceiptID: receipt.ID, ArtifactDigest: row.ArtifactDigest.String, TreeSHA: artifacts[i].tree}
		advance()
		if emptyFirstPatch {
			var attempt uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE trial_id=$1 AND state='pending'`,
				trial.ID).Scan(&attempt); err != nil {
				t.Fatal(err)
			}
			placed := custody.place(t, attempt, true)
			claim := decodeHoldoutReply[evalsvc.HoldoutClaim](t, placed.worker(t, http.MethodPost, "/claim", 0, "", http.StatusOK))
			artifact := placed.worker(t, http.MethodGet, "/artifact", claim.ClaimGeneration, "", http.StatusOK)
			assertHoldoutArtifactFrame(t, artifact, []byte{})
			placed.cleanup(t)
			return
		}
	}

	beforeModel := decodeHoldoutReply[evalsvc.Report](t, callOwner(http.MethodGet, evalPath+"/report", "", http.StatusOK))
	if beforeModel.Status != "grading" || len(beforeModel.Trials) != len(running.Trials) {
		t.Fatal("expected all completed trials to be awaiting model review")
	}
	for _, trial := range beforeModel.Trials {
		if trial.Status != "completed" || trial.ModelVerdict == nil || *trial.ModelVerdict != "pending" ||
			trial.JoinedVerdict == nil || *trial.JoinedVerdict != "ungraded" {
			t.Fatal("outstanding model review did not appear as pending with an ungraded join")
		}
	}
	h.evalSvc.SetGradeAdmission(true)
	// A fake reviewer sends the real protocols for both single grades and the
	// two order-balanced comparisons included in the owner's confirmed draft.
	maxPairwise := running.AdmissionSummary.Grading.MaxPairwiseRuns
	if maxPairwise != 2 {
		t.Fatalf("pairwise runs = %d, want 2", maxPairwise)
	}
	for range running.Trials {
		advance()
		modelWorker.grade(t, false)
	}
	pending := decodeHoldoutReply[evalsvc.Report](t, callOwner(http.MethodGet, evalPath+"/report", "", http.StatusOK))
	if pending.Status != "grading" || len(pending.Grades) != 2 {
		t.Fatalf("eval should wait for both holdouts after grading: status=%q grades=%d", pending.Status, len(pending.Grades))
	}

	for i, trial := range running.Trials {
		var attempt uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts
			WHERE eval_id=$1 AND trial_id=$2 AND state='pending'`, draft.ID, trial.ID).Scan(&attempt); err != nil {
			t.Fatalf("no holdout was queued for candidate %s: %v", trial.Candidate, err)
		}
		placed := custody.place(t, attempt, true)
		expectation := []string{"pass", "overlay_conflict"}[i]
		if executables.acquisition != "" {
			outcome := []string{"passed", "overlay_conflict"}[i]
			executables.runWorker(t, placed, outcome, "")
		} else {
			placed.runTrial(t, trial.ID, base, frozen[i], artifacts[i].patch, expectation)
		}
		var artifactVerified, bundleValidated, stageVerified, launched bool
		err := pool.QueryRow(ctx, `SELECT artifact_verified_at IS NOT NULL, bundle_validated_at IS NOT NULL,
			stage_verified_at IS NOT NULL, trial_launch_reserved_at IS NOT NULL
			FROM eval_holdout_attempts WHERE id=$1`, attempt).Scan(&artifactVerified, &bundleValidated, &stageVerified, &launched)
		if shouldLaunch := expectation == "pass"; err != nil || !artifactVerified || !bundleValidated ||
			stageVerified != shouldLaunch || launched != shouldLaunch {
			t.Fatalf("wrong custody milestones for %s: artifact=%v bundle=%v stage=%v launch=%v err=%v",
				expectation, artifactVerified, bundleValidated, stageVerified, launched, err)
		}
		holdoutRunID := *placed.provision.RunID
		placed.cleanup(t)
		archives := callOwner(http.MethodGet, "/api/runs/"+holdoutRunID.String()+"/archives", "", http.StatusOK)
		summary := decodeHoldoutReply[apitypes.RecoveryArchiveSummaryDTO](t, archives)
		if summary.Supported || summary.HasOpenHold || len(summary.Archives) != 0 {
			t.Fatal("isolated holdout run received ordinary recovery custody")
		}
		assertNoHoldoutModelInput(t, "recovery archive summary", archives.Body.Bytes())
		advance()
	}

	beforePairwise := decodeHoldoutReply[evalsvc.Report](t, callOwner(http.MethodGet, evalPath+"/report", "", http.StatusOK))
	if beforePairwise.Status != "grading" || len(beforePairwise.Trials) != 2 {
		t.Fatal("settled holdouts should wait for pairwise grading")
	}
	conflict := beforePairwise.Trials[1]
	if conflict.Holdout == nil || conflict.Holdout.Reason == nil ||
		*conflict.Holdout.Reason != "overlay_conflict" || conflict.ModelVerdict == nil || *conflict.ModelVerdict != "pass" ||
		conflict.JoinedVerdict == nil || *conflict.JoinedVerdict != "ungraded" {
		t.Fatal("joined overlay conflict did not remain a model pass while grading")
	}
	for range maxPairwise {
		advance()
		modelWorker.grade(t, true)
	}

	eval, err = fixture.q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: draft.ID, OwnerUserID: owner})
	if err != nil || eval.Status != "completed" || !eval.FinishedAt.Valid {
		t.Fatalf("parent did not finish after both outcomes: status=%q finished_at=%v err=%v", eval.Status, eval.FinishedAt, err)
	}
	report := callOwner(http.MethodGet, evalPath+"/report", "", http.StatusOK)
	for _, response := range []*httptest.ResponseRecorder{report, callOwner(http.MethodGet, evalPath, "", http.StatusOK)} {
		view := decodeHoldoutReply[evalsvc.View](t, response)
		if view.Status != "completed" || view.FinishedAt == nil || !view.FinishedAt.Equal(eval.FinishedAt.Time) {
			t.Fatal("owner API omitted the recorded completion timestamp")
		}
	}
	// These eval and holdout terminal paths emit no ordinary notifications.
	// Keep the notifier wired so a future emit cannot evade the assertion.
	var notifications int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM notifications WHERE user_id=$1", owner).Scan(&notifications); err != nil {
		t.Fatal(err)
	}
	if notifications != 0 {
		t.Fatalf("holdout eval unexpectedly emitted %d notifications", notifications)
	}
	foreign := cliMintToken(t, pool, cliSeedUser(t, pool, false), "user")
	if denied := bearerReq(router, http.MethodGet, evalPath+"/report", foreign); denied.Code != http.StatusNotFound {
		t.Fatalf("foreign owner report status %d, want 404", denied.Code)
	}
	for _, secret := range []string{holdoutTrialOverlay, holdoutTrialContentMark, holdoutTrialAssertion} {
		var leaked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM notifications WHERE user_id=$1 AND
			 (strpos(payload::text,$2)>0 OR strpos(COALESCE(slack_render::text,''),$2)>0)
			UNION ALL SELECT 1 FROM run_messages m JOIN runs r ON r.id=m.run_id
			 WHERE r.user_id=$1 AND strpos(to_jsonb(m)::text,$2)>0)`, owner, secret).Scan(&leaked); err != nil {
			t.Fatal(err)
		}
		if leaked {
			t.Fatal("terminal transitions exposed holdout material in notifications or run traces")
		}
	}
	assertReport := func(raw []byte) {
		t.Helper()
		assertHoldoutTrialReport(t, raw, draft.ID, frozen)
	}
	assertReport(report.Body.Bytes())
	executables.assertReports(t, draft.ID, assertReport)
}

func decodeHoldoutReply[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("could not decode holdout fixture response: %v", err)
	}
	return result
}

type holdoutReportModelWorker struct {
	router http.Handler
	token  string
}

func (w holdoutReportModelWorker) call(t *testing.T, method, suffix string, generation int64, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/worker"+suffix, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.Header.Set("Content-Type", "application/json")
	if generation != 0 {
		req.Header.Set("X-Eval-Claim-Generation", strconv.FormatInt(generation, 10))
	}
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("model worker %s %s: got %d, want %d, body %s", method, suffix, rec.Code, want, rec.Body.String())
	}
	return rec
}

func (w holdoutReportModelWorker) claim(t *testing.T, kind string) workersvc.ClaimPayload {
	t.Helper()
	rec := w.call(t, http.MethodPost, "/runs/claim", 0, "", http.StatusOK)
	claim := decodeHoldoutReply[workersvc.ClaimPayload](t, rec)
	assertNoHoldoutModelInput(t, kind+" claim", rec.Body.Bytes())
	if claim.Kind != kind || claim.ClaimGeneration != 1 || claim.RunID == "" {
		t.Fatalf("model worker claimed kind %q, want %q, generation %d", claim.Kind, kind, claim.ClaimGeneration)
	}
	return claim
}

func (w holdoutReportModelWorker) upload(t *testing.T, runID uuid.UUID, generation int64, base string, artifact holdoutTrialGitArtifact) evalsvc.ArtifactReceipt {
	t.Helper()
	req := evalArtifactRequest(runID, bytes.NewReader(bytes.Join([][]byte{artifact.patch, artifact.pack}, nil)))
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.Header.Set("X-Eval-Claim-Generation", strconv.FormatInt(generation, 10))
	req.Header.Set("X-Eval-Patch-Size", strconv.Itoa(len(artifact.patch)))
	req.Header.Set("X-Eval-Pack-Size", strconv.Itoa(len(artifact.pack)))
	req.Header.Set("X-Eval-Base-Sha", base)
	req.Header.Set("X-Eval-Head-Sha", artifact.neutral)
	req.Header.Set("X-Eval-Tree-Sha", artifact.tree)
	req.Header.Set("X-Eval-Neutral-Sha", artifact.neutral)
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("artifact upload: %d %s", rec.Code, rec.Body.String())
	}
	receipt := decodeHoldoutReply[evalsvc.ArtifactReceipt](t, rec)
	if receipt.ID == uuid.Nil {
		t.Fatal("artifact upload omitted its receipt")
	}
	return receipt
}

func (w holdoutReportModelWorker) grade(t *testing.T, pairwise bool) {
	t.Helper()
	claim := w.claim(t, "eval_grade")
	if claim.EvalGrade == nil || (claim.EvalGrade.Mode == "pairwise") != pairwise {
		t.Fatalf("model worker received wrong grading mode for pairwise=%v", pairwise)
	}
	prefix := "/runs/" + claim.RunID
	rec := w.call(t, http.MethodGet, prefix+"/eval-grade-input", claim.ClaimGeneration, "", http.StatusOK)
	input := decodeHoldoutReply[evalsvc.GradeInput](t, rec)
	if !strings.Contains(input.Prompt, holdoutTrialIssueBody) {
		t.Fatalf("grader input omitted the public issue body (pairwise=%v)", pairwise)
	}
	assertNoHoldoutModelInput(t, "grader input", rec.Body.Bytes())
	if bytes.Contains(rec.Body.Bytes(), []byte("overlay_conflict")) {
		t.Fatal("grader input contained the settled holdout reason")
	}
	assertNoHoldoutModelInput(t, "grader prompt", []byte(input.Prompt))
	assertNoHoldoutModelInput(t, "grader patch", input.Patch)
	for _, artifact := range input.Artifacts {
		assertNoHoldoutModelInput(t, "pairwise grader patch", artifact.Patch)
	}
	result := `{"rubric_version":1,"verdict":"pass","criteria":{
		"solves_issue":{"score":5,"evidence":"fixture"},"acceptance_criteria":{"score":4,"evidence":"fixture"},
		"correctness":{"score":4,"evidence":"fixture"},"tests":{"score":4,"evidence":"fixture"},
		"scope_discipline":{"score":4,"evidence":"fixture"},"maintainability":{"score":4,"evidence":"fixture"}}}`
	if pairwise {
		result = `{"rubric_version":1,"preference":"X"}`
	}
	w.call(t, http.MethodPost, prefix+"/eval-grade-result", claim.ClaimGeneration, result, http.StatusNoContent)
}

func holdoutTrialBasicCredential() string {
	// cliSeedOwnedRepo registers the fixture's forge bot as "bot".
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("bot:"+holdoutTrialForgeToken))
}

func assertNoHoldoutSourceCredential(t *testing.T, surface string, raw []byte) {
	t.Helper()
	wire := strings.TrimPrefix(holdoutTrialBasicCredential(), "Basic ")
	if bytes.Contains(raw, []byte(holdoutTrialForgeToken)) || bytes.Contains(raw, []byte(wire)) {
		t.Fatalf("%s exposed the synthetic forge credential", surface)
	}
}

func assertNoHoldoutModelInput(t *testing.T, input string, raw []byte) {
	t.Helper()
	for _, private := range []string{holdoutTrialOverlay, holdoutTrialContentMark, holdoutTrialAssertion} {
		if bytes.Contains(raw, []byte(private)) {
			t.Fatalf("%s exposed private holdout material", input)
		}
	}
}

func assertHoldoutTrialReport(t *testing.T, raw []byte, id uuid.UUID, frozen [2]evalsvc.TrialHoldoutProof) {
	t.Helper()
	assertNoHoldoutModelInput(t, "owner report", raw)
	assertNoHoldoutSourceCredential(t, "owner report", raw)
	var report evalsvc.Report
	if err := json.Unmarshal(raw, &report); err != nil || report.ID != id || report.Status != "completed" ||
		len(report.Trials) != 2 || len(report.Counts) != 2 {
		t.Fatalf("unexpected report envelope: id=%v status=%q trials=%d counts=%d err=%v",
			report.ID, report.Status, len(report.Trials), len(report.Counts), err)
	}
	wantCounts := [2]evalsvc.CandidateReport{
		{Label: "a", Passes: 1, Denominator: 1, AllTrialsPassed: "yes"},
		{Label: "b", Ungraded: 1, AllTrialsPassed: "unavailable"},
	}
	for i, want := range wantCounts {
		if got := report.Counts[i]; got != want {
			t.Fatalf("candidate %s counts = %+v, want %+v", want.Label, got, want)
		}
		trial := report.Trials[i]
		if trial.Candidate != want.Label || trial.PatchSize == nil || *trial.PatchSize == 0 ||
			trial.ModelVerdict == nil || *trial.ModelVerdict != "pass" || trial.JoinedVerdict == nil ||
			trial.Holdout == nil || trial.Holdout.ArtifactDigest == nil || *trial.Holdout.ArtifactDigest != frozen[i].ArtifactDigest ||
			trial.Holdout.TreeSHA == nil || *trial.Holdout.TreeSHA != frozen[i].TreeSHA {
			t.Fatalf("candidate %s report did not preserve the separate grades and frozen coordinates", want.Label)
		}
		wantVerdict := []string{"pass", "ungradable"}[i]
		reason := []string{"", "overlay_conflict"}[i]
		if trial.Holdout.Verdict != wantVerdict || *trial.JoinedVerdict != []string{"pass", "ungraded"}[i] ||
			(reason == "" && trial.Holdout.Reason != nil) || (reason != "" && (trial.Holdout.Reason == nil || *trial.Holdout.Reason != reason)) {
			t.Fatalf("candidate %s has holdout %+v and joined verdict %q", want.Label, trial.Holdout, *trial.JoinedVerdict)
		}
	}
}
