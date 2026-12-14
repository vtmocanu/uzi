package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/evalsvc/evalsvctest"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forge/forgetest"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/operatorkey"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

const evalFlowBase = "80a7aca5fdbbd02a30e98bf929a0094b462028bc"

type evalFlowForge struct{ forgetest.BaseFake }

func (*evalFlowForge) GetIssue(_ context.Context, _, iid int64) (forge.Issue, error) {
	return forge.Issue{IID: iid, State: "opened", Title: "Eval issue", Description: "Frozen instructions"}, nil
}

func (*evalFlowForge) LookupCommit(context.Context, int64, string) (string, error) {
	return evalFlowBase, nil
}

func TestEvalWorkerFlowLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
	}{
		{name: "neutral_artifact", status: "completed"},
		{name: "trial_wall_override", status: "completed"},
		{name: "question", status: "failed", reason: "needs_human: question"},
		{name: "invalidated", status: "failed", reason: "configuration_invalidated"},
		{name: "revoked_frozen_package", status: "failed", reason: "configuration_invalidated"},
		{name: "delete_waits_behind_cancel", status: "cancelled"},
		{name: "cancel_waits_behind_delete", status: "cancelled"},
		{name: "usage_races_cancel", status: "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEvalWorkerFlow(t, tc.name, tc.status, tc.reason)
		})
	}
}

func TestEvalGradeWorkerFlowLiveDB(t *testing.T) {
	for _, scenario := range []string{"grade_pairwise", "grade_provider_claude", "grade_provider_codex", "grade_provider_revoked", "grade_provider_key_busy",
		"grade_provider_operator", "grade_provider_operator_revoked"} {
		t.Run(scenario, func(t *testing.T) { testEvalWorkerFlow(t, scenario, "completed", "") })
	}
	t.Run("result", func(t *testing.T) {
		testEvalWorkerFlow(t, "grade_claim", "completed", "")
	})
	t.Run("cancel_before_admission", func(t *testing.T) {
		testEvalWorkerFlow(t, "grade_cancel", "completed", "")
	})
}

func TestCodexOrganizationGradePublicationTransportE2E(t *testing.T) {
	for _, outcome := range []string{"refused", "bare", "wrapped"} {
		t.Run(outcome, func(t *testing.T) {
			testEvalWorkerFlow(t, "grade_provider_operator_codex_"+outcome, "completed", "")
		})
	}
}

func runCodexEvalPublicationDriver(t *testing.T, router http.Handler, token string, claim json.RawMessage, outcome string) {
	t.Helper()
	server := httptest.NewServer(router)
	defer server.Close()
	input := struct {
		URL     string          `json:"url"`
		Token   string          `json:"token"`
		Claim   json.RawMessage `json:"claim"`
		Outcome string          `json:"outcome"`
	}{server.URL, token, claim, outcome}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "--import", "tsx", "test/fixtures/codex-eval-publication.ts")
	cmd.Dir = "../../../agent"
	cmd.Stdin = bytes.NewReader(body)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the guarded publication fixture failed for %s: %v\n%s", outcome, err, out)
	}
}

func testEvalWorkerFlow(t *testing.T, scenario, terminalStatus, failureReason string) {
	t.Helper()
	fixture, _, pool := cliLiveDB(t)
	ctx := t.Context()
	providerGrade := strings.HasPrefix(scenario, "grade_provider_")
	// Organization reviewers use an administrator's definition and a named grant.
	operatorGrade := strings.HasPrefix(scenario, "grade_provider_operator")
	publicationOutcome, codexOperator := strings.CutPrefix(scenario, "grade_provider_operator_codex_")
	claudeProvider := scenario == "grade_provider_claude" || (operatorGrade && !codexOperator)
	pairwise := scenario == "grade_pairwise"
	grading := providerGrade || pairwise || scenario == "grade_claim" || scenario == "grade_cancel"
	const reviewerEndpoint = "https://reviewer.example.test"
	forgeCalls := forgetest.NewRecorder(&evalFlowForge{})
	// Each create reads the issue and the base commit; confirm rechecks the issue before admitting.
	var wantForgeCalls []string
	t.Cleanup(func() {
		if got := forgeCalls.Calls(); !slices.Equal(got, wantForgeCalls) {
			t.Errorf("forge calls = %v, want only %v", got, wantForgeCalls)
		}
		if got := forgeCalls.Moves(); len(got) != 0 {
			t.Errorf("unexpected forge column moves: %v", got)
		}
	})
	forges := forgesvc.NewWithForgeBuilder(fixture.q, fixture.box, time.Second, nil,
		func(forge.Type, string, string, time.Duration) (forge.Forge, error) { return forgeCalls, nil })
	newWorkerService := func(iterations, revisions int) *workersvc.Service {
		svc := workersvc.New(fixture.q, fixture.box, workersvc.Params{
			CustodyHoldLimit: defaultCustodyLimit(), RunMaxIterations: iterations, PlanMaxRevisions: revisions,
			SkillMaxBytes: 65536, SkillsMaxPerRun: 20,
			ProviderAllowedBaseURLs: []string{reviewerEndpoint},
		})
		svc.SetVault(fixture.vault)
		svc.SetTxBeginner(pool)
		return svc
	}
	fixture.wsvc = newWorkerService(10, 2)
	// New wires the eval service's trial wall limit from the run timeout.
	fixture.cfg.RunTimeout = 6 * time.Hour
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, fixture.wsvc, nil, fixture.hub, fixture.settings)
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)

	owner := cliSeedUser(t, pool, false)
	ownerToken := cliMintToken(t, pool, owner, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)
	cliMustExec(t, pool, "UPDATE users SET default_claude_model='sonnet' WHERE id=$1", owner)
	templateID := uuid.New()
	cliMustExec(t, pool, `INSERT INTO agent_templates (id,name,description,prompt_body,scope,user_id,tools)
		VALUES ($1,'eval-frozen-helper','fixture','frozen prompt','user',$2,'["Read"]')`, templateID, owner)
	cliMustExec(t, pool, `INSERT INTO agent_template_allocations (template_id,user_id,enabled) VALUES ($1,$2,true)`, templateID, owner)
	skillID := uuid.New()
	cliMustExec(t, pool, `INSERT INTO skills(id,name,description,body,scope,user_id)
		VALUES($1,'eval-frozen-skill','fixture','frozen skill body','user',$2)`, skillID, owner)
	cliMustExec(t, pool, `INSERT INTO agent_skill_allocations(template_id,skill_id,user_id)
		VALUES($1,$2,$3)`, templateID, skillID, owner)

	pat, err := forges.EncryptToken("eval-forge-fixture")
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, "UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1", owner, pat)
	credential, err := fixture.box.Seal([]byte("eval-model-fixture"))
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO user_secrets (user_id, kind, label, ciphertext, sealed_with, is_default)
		VALUES ($1,'anthropic_token','eval credential',$2,'master',true)`, owner, credential)

	token, hash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	workerID := uuid.New()
	cliMustExec(t, pool, `INSERT INTO workers (id,user_id,name,token_hash,status)
		VALUES ($1,$2,'eval worker',$3,'online')`, workerID, owner, hash)

	assertStatus := func(rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, want, rec.Body.String())
		}
	}
	workerPost := func(path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := bearerReqBody(router, http.MethodPost, "/api/worker"+path, token, body)
		if rec.Code != want {
			t.Fatalf("POST %s = %d, want %d, body = %s", path, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	readEval := func(rec *httptest.ResponseRecorder, want int) evalsvc.View {
		t.Helper()
		assertStatus(rec, want)
		var view evalsvc.View
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	reviewer := `{"harness":"claude","model":"opus"}`
	var reviewerProvider, reviewerKey uuid.UUID
	var operatorKey string
	providerCaps := ""
	if providerGrade {
		engine, model, protocol := "claude", "opus", "anthropic_messages"
		models := `{"sonnet":{"model":"gateway-sonnet"},"haiku":{"model":"gateway-haiku"},"opus":{"model":"gateway-opus"}}`
		providerCaps = `,"claude_provider_v1"`
		if !claudeProvider {
			engine, model, protocol = "codex", "gpt-6-sol", "openai_responses"
			models = `{"default":{"model":"gateway-default"},"gpt-6-sol":{"model":"gateway-reviewer"}}`
			providerCaps = `,"codex_provider_v1","codex_harness_v1","codex_runtime_v2","codex_runtime_v3", "codex_runtime_v4","codex_custom_model_v1"`
		}
		var providerID uuid.UUID
		if operatorGrade {
			shared, err := fixture.q.InsertSharedOperatorModelProvider(ctx, store.InsertSharedOperatorModelProviderParams{Name: "eval-operator-reviewer-" + uuid.NewString()[:8], Engine: engine})
			if err != nil {
				t.Fatal(err)
			}
			providerID = shared.ID
			t.Cleanup(func() {
				bg := context.Background()
				_, _ = pool.Exec(bg, `UPDATE users SET claude_provider_id=NULL, claude_provider_scope_id=NULL WHERE claude_provider_id=$1`, providerID)
				if _, err := pool.Exec(bg, `DELETE FROM model_providers WHERE id=$1`, providerID); err != nil {
					t.Errorf("delete the organization definition: %v", err)
				}
			})
		} else {
			provider, err := fixture.q.InsertModelProvider(ctx, store.InsertModelProviderParams{
				OwnerUserID: owner, Name: "eval-reviewer", Engine: engine,
			})
			if err != nil {
				t.Fatal(err)
			}
			providerID = provider.ID
		}
		if err := fixture.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
			ProviderID: providerID, Revision: 1, Protocol: protocol, BaseUrl: reviewerEndpoint, AuthStyle: "bearer", ModelMap: []byte(models),
		}); err != nil {
			t.Fatal(err)
		}
		if operatorGrade {
			operatorKey = "org-gw-key-" + uuid.NewString()
			if codexOperator {
				operatorKey = "u0026grade-output-" + "fixture"
			}
			sealed, err := operatorkey.Seal(fixture.box, providerID, []byte(operatorKey))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fixture.q.InsertOperatorProviderKey(ctx, store.InsertOperatorProviderKeyParams{
				ProviderID: providerID, Ciphertext: sealed, SetBy: uuid.New(),
			}); err != nil {
				t.Fatal(err)
			}
			cliMustExec(t, pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2)`, providerID, owner)
			reviewerProvider = providerID
		} else {
			key, err := fixture.q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
				UserID: owner, Label: "reviewer key", SealedWith: "master", Ciphertext: credential, ProviderID: pgconv.UUID(providerID),
			})
			if err != nil {
				t.Fatal(err)
			}
			reviewerProvider, reviewerKey = providerID, key.ID
		}
		reviewer = fmt.Sprintf(`{"harness":%q,"model":%q,"provider":%q}`, engine, model, reviewerProvider)
	}
	createEval := func(key string) *httptest.ResponseRecorder {
		wantForgeCalls = append(wantForgeCalls, "GetIssue(1, 42)", fmt.Sprintf("LookupCommit(1, %q)", evalFlowBase))
		wall := ""
		if scenario == "trial_wall_override" {
			wall = `,"trial_wall_seconds":18000`
		}
		body := fmt.Sprintf(`{"repo_id":%q,"issue_iid":42,"base_sha":%q,"idempotency_key":%q,
			"candidates":[{"label":"a","harness":"claude","model":"sonnet","trials":2},{"label":"b","harness":"claude","model":"inherit","trials":1}],"lead_reviewer":%s,"spend_threshold_usd":5%s}`, repo, evalFlowBase, key, reviewer, wall)
		return bearerReqBody(router, http.MethodPost, "/api/evals", ownerToken, body)
	}
	// Refused before any forge call, so wantForgeCalls stays unchanged.
	if scenario == "trial_wall_override" {
		refuse := func(wall, wantInBody string) {
			t.Helper()
			body := fmt.Sprintf(`{"repo_id":%q,"issue_iid":42,"base_sha":%q,"idempotency_key":%q,
				"candidates":[{"label":"a","harness":"claude","model":"sonnet","trials":1},{"label":"b","harness":"claude","model":"sonnet","trials":1}],
				"lead_reviewer":%s,"trial_wall_seconds":%s}`, repo, evalFlowBase, "wall-"+uuid.NewString(), reviewer, wall)
			rec := bearerReqBody(router, http.MethodPost, "/api/evals", ownerToken, body)
			assertStatus(rec, http.StatusBadRequest)
			if wantInBody == "" {
				return
			}
			var refusal struct {
				Error  string `json:"error"`
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
				t.Fatalf("trial_wall_seconds=%s body = %s: %v", wall, rec.Body.String(), err)
			}
			if refusal.Reason != "invalid_eval_request" || !strings.Contains(refusal.Error, wantInBody) {
				t.Fatalf("trial_wall_seconds=%s refusal = %+v, want reason invalid_eval_request and %q", wall, refusal, wantInBody)
			}
		}
		refuse("1799", "from 1800 to 21600 seconds")
		refuse("21601", "from 1800 to 21600 seconds")
		refuse(`"1800"`, "")
	}
	if scenario == "revoked_frozen_package" {
		cliMustExec(t, pool, `INSERT INTO repo_tool_profiles(user_id,repo_id,packages) VALUES($1,$2,'["jq"]')`, owner, repo)
	}
	draft := readEval(createEval("eval-flow"), http.StatusCreated)
	if draft.ID == uuid.Nil || draft.Status != "draft" || draft.Revision != 1 || draft.TrialID != nil ||
		draft.AdmissionSummary.BaseSHA != evalFlowBase {
		t.Fatalf("unexpected draft: %+v", draft)
	}
	cliMustExec(t, pool, "UPDATE users SET default_claude_model='opus' WHERE id=$1", owner)
	cliMustExec(t, pool, "UPDATE agent_templates SET prompt_body='changed prompt' WHERE id=$1", templateID)

	// Keep the existing #4809 fixture scenarios on the legacy trial-only lifecycle.
	if !grading {
		cliMustExec(t, pool, `UPDATE evals SET grade_config=NULL, admission_summary=admission_summary-'grading' WHERE id=$1`, draft.ID)
	} else if !pairwise {
		// These worker scenarios exercise the existing single-grade protocol.
		cliMustExec(t, pool, `UPDATE evals SET grade_config=grade_config-'max_pairwise_runs',
			admission_summary=admission_summary #- '{grading,max_pairwise_runs}' WHERE id=$1`, draft.ID)
	}
	evalPath := "/api/evals/" + draft.ID.String()
	wantForgeCalls = append(wantForgeCalls, "GetIssue(1, 42)")
	confirmation := fmt.Sprintf(`{"revision":%d,"confirm_grading":true}`, draft.Revision)
	if pairwise {
		// The pre-pairwise API issues this update without recording pairwise consent.
		_, legacyErr := fixture.q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: draft.ID, OwnerUserID: owner, Revision: draft.Revision})
		if legacyErr == nil || !strings.Contains(legacyErr.Error(), "eval_pairwise_confirmed_check") {
			t.Fatalf("legacy confirmation bypassed pairwise consent: %v", legacyErr)
		}
		assertStatus(bearerReqBody(router, http.MethodPost, evalPath+"/confirm", ownerToken, confirmation), http.StatusBadRequest)
		wantForgeCalls = append(wantForgeCalls, "GetIssue(1, 42)")
		confirmation = fmt.Sprintf(`{"revision":%d,"confirm_grading":true,"confirm_pairwise_grading":true}`, draft.Revision)
	}
	confirmed := readEval(bearerReqBody(router, http.MethodPost, evalPath+"/confirm", ownerToken, confirmation), http.StatusOK)
	if confirmed.ID != draft.ID || confirmed.Status != "running" || len(confirmed.Trials) != 3 {
		t.Fatalf("unexpected confirmed eval: %+v", confirmed)
	}

	if scenario == "cli_control" {
		proveEvalCLIControl(t, router, ownerToken, draft.ID)
		return
	}

	register := func(capabilities string) {
		t.Helper()
		workerPost("/register", `{"version":"test","template":"base","protocol_capabilities":`+capabilities+`}`, http.StatusOK)
	}
	register("[]")
	workerPost("/runs/claim", "", http.StatusNoContent)
	register(`["eval_trial_v1","run_env_v1"]`)
	if failureReason == "configuration_invalidated" {
		if confirmed.Trials[0].RunID == nil || confirmed.Trials[0].Status != "running" {
			t.Fatalf("confirm did not admit a trial before invalidation: %+v", confirmed.Trials[0])
		}
		if scenario == "revoked_frozen_package" {
			revokeEvalFlowPackage(t, pool, owner, repo, draft.ID)
		} else {
			cliMustExec(t, pool, `UPDATE evals SET trial_settings='{"version":1}' WHERE id=$1`, draft.ID)
		}
		if refused := workerPost("/runs/claim", "", http.StatusNoContent); refused.Body.Len() != 0 {
			t.Fatalf("refused claim returned a payload: %s", refused.Body.String())
		}
		run, err := fixture.q.GetRunByID(ctx, *confirmed.Trials[0].RunID)
		if err != nil || run.Status != "failed" || run.FailureReason.String != failureReason ||
			!run.ClaimReleasedAt.Valid || run.ReleasedWorkerID != pgconv.UUID(workerID) {
			t.Fatalf("refused claim settlement: status=%s reason=%q released=%v err=%v",
				run.Status, run.FailureReason.String, run.ClaimReleasedAt.Valid, err)
		}
		restarted := evalsvc.New(pool, forges, fixture.wsvc)
		after, err := restarted.Get(ctx, owner, draft.ID)
		if err != nil || after.Status != "failed" || after.FailureReason != failureReason || len(after.Trials) != 3 ||
			after.Trials[0].Status != "failed" {
			t.Fatalf("invalidated after restart = %+v, %v", after, err)
		}
		for _, trial := range after.Trials[1:] {
			if trial.Status != "not_started" || trial.RunID != nil ||
				trial.FailureReason == nil || *trial.FailureReason != failureReason {
				t.Fatalf("remaining trial was not stopped: %+v", trial)
			}
		}
		if err := evalsvctest.MaintainUntil(ctx, restarted.Maintain, func(ctx context.Context) (bool, error) {
			current, err := restarted.Get(ctx, owner, draft.ID)
			if err != nil {
				return false, err
			}
			if current.Status != after.Status || current.FailureReason != after.FailureReason ||
				!reflect.DeepEqual(current.Trials, after.Trials) {
				return false, fmt.Errorf("maintenance changed the invalidated eval: before=%+v after=%+v", after, current)
			}
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		workerPost("/runs/claim", "", http.StatusNoContent)
		return
	}
	rec := workerPost("/runs/claim", "", http.StatusOK)
	var claim workersvc.ClaimPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &claim); err != nil {
		t.Fatal(err)
	}
	runID, err := uuid.Parse(claim.RunID)
	if err != nil || claim.Kind != "eval_trial" || claim.ClaimGeneration != 1 ||
		claim.EvalTrial == nil || claim.EvalTrial.BaseSHA != evalFlowBase || claim.EvalTrial.WallDeadlineAt.IsZero() ||
		claim.Secrets.ForgePAT != "" || claim.Secrets.ForgeFetchPAT == "" ||
		claim.IssueIID != nil || claim.IssueTitle != "Eval issue" || claim.IssueDescription != "Frozen instructions" {
		t.Fatalf("unexpected trial claim for run %q: %v", claim.RunID, err)
	}
	trial, err := fixture.q.GetEvalTrialByRun(ctx, pgconv.UUID(runID))
	if err != nil || trial.ID != confirmed.Trials[0].ID || !trial.WallDeadlineAt.Time.Equal(claim.EvalTrial.WallDeadlineAt) {
		t.Fatalf("claimed run did not match the confirmed trial and deadline: %v", err)
	}

	if scenario == "trial_wall_override" {
		var budget *int
		var stamped bool
		if err := pool.QueryRow(ctx, `SELECT r.budget_wall_seconds,
			t.wall_deadline_at = r.claimed_at + make_interval(secs => 18000)
			FROM eval_trials t JOIN runs r ON r.id = t.run_id WHERE t.id = $1`, trial.ID).Scan(&budget, &stamped); err != nil {
			t.Fatal(err)
		}
		if budget == nil || *budget != 18000 || !stamped {
			got := "NULL"
			if budget != nil {
				got = fmt.Sprint(*budget)
			}
			t.Fatalf("trial wall override: budget_wall_seconds=%s, wall_deadline_at = claimed_at + 18000s: %t", got, stamped)
		}
	}

	runPath := "/runs/" + runID.String()
	state := func(state string, want int) {
		t.Helper()
		workerPost(runPath+"/state", fmt.Sprintf(`{"status":%q,"claim_generation":%d}`, state, claim.ClaimGeneration), want)
	}
	state("running", http.StatusOK)
	if scenario == "delete_waits_behind_cancel" || scenario == "cancel_waits_behind_delete" {
		proveEvalCancelDelete(t, pool, router, owner, ownerToken, evalPath, runID, workerID,
			scenario == "cancel_waits_behind_delete")
		workerPost("/runs/claim", "", http.StatusNoContent)
		return
	}
	if terminalStatus == "cancelled" {
		proveEvalUsageBeforeCancel(t, pool, router, evalPath, runPath, token, ownerToken)
		return
	}
	refused := workerPost(runPath+"/publish", "{}", http.StatusForbidden)
	var refusal struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(refused.Body.Bytes(), &refusal); err != nil || refusal.Reason != "eval_forge_write_refused" {
		t.Fatalf("publication refusal = %s, decode error = %v", refused.Body.String(), err)
	}
	state("completed", http.StatusBadRequest)
	run, err := fixture.q.GetRunByID(ctx, runID)
	if err != nil || run.Status != "running" || run.ClaimReleasedAt.Valid {
		t.Fatalf("ordinary completion did not preserve the active claim: status=%s released=%v err=%v", run.Status, run.ClaimReleasedAt, err)
	}
	const result = `{"claim_generation":1,"messages":[{"seq":1,"kind":"status","agent":"lead","payload":{"event":"result",
		"leg_id":"31ae8e87-5f47-4b7b-a645-7c275c976f23","usage_through":1,
		"modelUsage":{"sonnet":{"inputTokens":123,"outputTokens":17,"costUSD":3}}}}]}`
	workerPost(runPath+"/messages", result, http.StatusNoContent)
	workerPost(runPath+"/messages", strings.Replace(result, `"usage_through":1`, `"usage_through":100`, 1), http.StatusNoContent)
	var covered int64
	if err := pool.QueryRow(ctx, `SELECT covered_through FROM run_usage_legs WHERE run_id=$1`, runID).Scan(&covered); err != nil || covered != 1 {
		t.Fatalf("duplicate usage frame changed coverage: %d, %v", covered, err)
	}

	if grading {
		cliMustExec(t, pool, `UPDATE eval_trials SET failure_reason='cancelled'
			WHERE eval_id=$1 AND status='not_started'`, draft.ID)
		patch := uploadEvalFlowArtifact(t, router, runID, token, claim.ClaimGeneration)
		if err := evalsvctest.MaintainUntil(ctx, h.evalSvc.Maintain, func(ctx context.Context) (bool, error) {
			var status string
			err := pool.QueryRow(ctx, "SELECT status FROM evals WHERE id=$1", draft.ID).Scan(&status)
			return status == "grading", err
		}); err != nil {
			t.Fatal(err)
		}
		workerPost("/runs/claim", "", http.StatusNoContent)
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM eval_gradings WHERE eval_id=$1", draft.ID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("closed activation gate created %d gradings: %v", n, err)
		}
		readReport := func() evalsvc.Report {
			t.Helper()
			rec := bearerReq(router, http.MethodGet, evalPath+"/report", ownerToken)
			assertStatus(rec, http.StatusOK)
			var report evalsvc.Report
			if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			return report
		}
		if scenario == "grade_cancel" {
			pending := readReport()
			if len(pending.Counts) != 2 || pending.Counts[0].Pending != 1 || pending.Counts[0].Ungraded != 0 {
				t.Fatalf("while admission is disabled: %+v", pending.Counts)
			}
			assertStatus(bearerReqBody(router, http.MethodPost, evalPath+"/cancel", ownerToken, ""), http.StatusOK)
			cancelled := readReport()
			if cancelled.Status != "cancelled" || len(cancelled.Counts) != 2 || cancelled.Counts[0].Pending != 0 || cancelled.Counts[0].Ungraded != 1 {
				t.Fatalf("after cancellation: %+v", cancelled)
			}
			return
		}
		if pairwise {
			// Seed the second terminal artifact and already settled single grades.
			// The pairwise grade itself must use the real claim and result routes.
			cliMustExec(t, pool, `UPDATE eval_trials t SET status='completed', failure_reason=NULL,
				finished_at=clock_timestamp(), usage_finalized_at=clock_timestamp(), usage_snapshot='{}',
				cost_status='unreported', tree_sha=a.tree_sha, patch=a.patch || convert_to('b marker','UTF8'),
				patch_size=a.patch_size+8, patch_sha256=encode(sha256(a.patch || convert_to('b marker','UTF8')),'hex')
				FROM eval_trials a, eval_candidates c
				WHERE a.run_id=$2 AND c.eval_id=$1 AND c.label='b' AND t.candidate_id=c.id AND t.ordinal=1`, draft.ID, runID)
			cliMustExec(t, pool, `INSERT INTO eval_gradings (eval_id,trial_id,reviewer,result,finished_at)
				SELECT eval_id,id,'lead','{"rubric_version":1,"verdict":"pass"}',now()
				FROM eval_trials WHERE eval_id=$1 AND status='completed'`, draft.ID)
		}
		h.evalSvc.SetGradeAdmission(true)
		if err := h.evalSvc.Advance(ctx, owner, draft.ID); err != nil {
			t.Fatal(err)
		}
		workerPost("/runs/claim", "", http.StatusNoContent)
		gradeCaps := `["eval_trial_v1","eval_grade_v1","run_env_v1"` + providerCaps
		if providerGrade {
			register(gradeCaps + `,"eval_grade_provider_v1"]`)
			workerPost("/runs/claim", "", http.StatusNoContent)
			if claudeProvider {
				gradeCaps += `,"claude_provider_judge_v1"`
			} else {
				gradeCaps += `,"codex_provider_checker_v1"`
			}
			register(gradeCaps + "]")
			workerPost("/runs/claim", "", http.StatusNoContent) // M1 reported the engine bits already.
			gradeCaps += `,"eval_grade_provider_v1"`
		}
		if pairwise {
			register(gradeCaps + "]")
			workerPost("/runs/claim", "", http.StatusNoContent)
			var generation int
			if err := pool.QueryRow(ctx, `SELECT r.claim_generation FROM runs r JOIN eval_gradings g ON g.run_id=r.id
				WHERE g.eval_id=$1 AND g.mode='pairwise'`, draft.ID).Scan(&generation); err != nil || generation != 0 {
				t.Fatalf("single-only worker claimed a pairwise run: generation=%d err=%v", generation, err)
			}
			gradeCaps += `,"eval_grade_pairwise_v1"`
		}
		if codexOperator {
			gradeCaps += `,"codex_provider_operator_v1"`
			register(gradeCaps + "]")
			workerPost("/runs/claim", "", http.StatusNoContent)
			gradeCaps += `,"codex_provider_operator_eval_v1"`
		}
		register(gradeCaps + "]")
		claimed := workerPost("/runs/claim", "", http.StatusOK)
		var grade workersvc.ClaimPayload
		if err := json.Unmarshal(claimed.Body.Bytes(), &grade); err != nil || grade.EvalGrade == nil ||
			grade.Kind != "eval_grade" || grade.Secrets.ForgePAT != "" || grade.Secrets.ForgeFetchPAT == "" ||
			grade.EvalTrial != nil || grade.IssueDescription != "" || grade.Branch != nil {
			t.Fatalf("incorrect grade claim (kind=%s): %v", grade.Kind, err)
		}
		if providerGrade && (grade.Secrets.Provider == nil || grade.Secrets.Provider.ProviderID != reviewerProvider.String() ||
			grade.Secrets.Provider.Revision != 1 || grade.Secrets.Provider.BaseURL != reviewerEndpoint ||
			grade.Secrets.AnthropicOAuthToken != "" || grade.Secrets.Codex != nil || grade.EvalGrade.CodexCapability != "") {
			t.Fatal("provider grade claim omitted or mixed its frozen authority")
		}
		if grade.OrganizationOutputGuardRequired != codexOperator ||
			bytes.Contains(claimed.Body.Bytes(), []byte(`"organization_output_guard_required"`)) != codexOperator {
			t.Fatal("the grade claim marker did not match its engine and funding")
		}
		if operatorGrade && grade.Secrets.Provider.Credential != operatorKey {
			t.Fatal("the grade claim did not deliver the organization key sealed on the definition's custody row")
		}
		gradePath := "/api/worker/runs/" + grade.RunID
		makeRequest := func(method, suffix, body string, gen int64, want int) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(method, gradePath+suffix, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Eval-Claim-Generation", strconv.FormatInt(gen, 10))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assertStatus(rec, want)
			return rec
		}
		if pairwise {
			if grade.EvalGrade.Mode != "pairwise" {
				t.Fatalf("grade mode %q", grade.EvalGrade.Mode)
			}
			makeRequest(http.MethodGet, "/eval-grade-input", "", grade.ClaimGeneration+1, http.StatusConflict)
			rec := makeRequest(http.MethodGet, "/eval-grade-input", "", grade.ClaimGeneration, http.StatusOK)
			var input evalsvc.GradeInput
			if err := json.Unmarshal(rec.Body.Bytes(), &input); err != nil || input.Mode != "pairwise" ||
				len(input.Artifacts) != 2 || !bytes.Equal(input.Artifacts[0].Patch, []byte(patch)) ||
				!bytes.HasSuffix(input.Artifacts[1].Patch, []byte("b marker")) || input.BaseSHA != "" {
				t.Fatalf("wrong first pairwise input (mode %q, artifacts %d): %v", input.Mode, len(input.Artifacts), err)
			}
			pref := `{"rubric_version":1,"preference":"X"}`
			makeRequest(http.MethodPost, "/eval-grade-result", pref, grade.ClaimGeneration, http.StatusNoContent)
			makeRequest(http.MethodPost, "/eval-grade-result", pref, grade.ClaimGeneration, http.StatusConflict)
			report := readReport()
			if len(report.Preferences) != 2 || report.Preferences[0].Orders[0].Result == nil ||
				report.Preferences[0].Orders[0].Result.Preference != "X" {
				t.Fatalf("pairwise result missing: %+v", report.Preferences)
			}
			return
		}
		if scenario == "grade_provider_revoked" || scenario == "grade_provider_key_busy" || scenario == "grade_provider_operator_revoked" {
			switch scenario {
			case "grade_provider_revoked":
				cliMustExec(t, pool, "UPDATE user_secrets SET enablement_rev=enablement_rev+1 WHERE id=$1", reviewerKey)
			case "grade_provider_operator_revoked":
				// The grade was delivered with the key; the administrator then revokes the owner's named grant.
				cliMustExec(t, pool, "DELETE FROM model_provider_grants WHERE provider_id=$1 AND user_id=$2", reviewerProvider, owner)
			default:
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, "SELECT id FROM user_secrets WHERE id=$1 FOR UPDATE", reviewerKey); err != nil {
					t.Fatal(err)
				}
			}
			makeRequest(http.MethodGet, "/eval-grade-input", "", 1, http.StatusUnprocessableEntity)
			report := readReport()
			if report.Status != "completed" || len(report.Grades) != 1 || !strings.Contains(string(report.Grades[0].Result), "reviewer_unavailable") {
				t.Fatalf("unavailable reviewer was not settled: %+v", report)
			}
			return
		}
		input := makeRequest(http.MethodGet, "/eval-grade-input", "", 1, http.StatusOK)
		var wire evalsvc.GradeInput
		if err := json.Unmarshal(input.Body.Bytes(), &wire); err != nil || string(wire.Patch) != patch || wire.BaseSHA != evalFlowBase ||
			!strings.Contains(wire.Prompt, patch) {
			t.Fatalf("grade input did not carry the frozen artifact: %v", err)
		}
		makeRequest(http.MethodPost, "/publish", "{}", 1, http.StatusForbidden)
		if codexOperator {
			runCodexEvalPublicationDriver(t, router, token, claimed.Body.Bytes(), publicationOutcome)
			report := readReport()
			if len(report.Grades) != 1 {
				t.Fatalf("wanted one reported grade, got %d", len(report.Grades))
			}
			entry := report.Grades[0]
			wire, err := json.Marshal(entry)
			if err != nil || bytes.Contains(wire, []byte(operatorKey)) || bytes.Contains(wire, []byte("grade-output-fixture")) {
				t.Fatal("the public grade report contained the refused fixture output")
			}
			if publicationOutcome == "refused" {
				var withheld bool
				if err := pool.QueryRow(ctx, `SELECT result IS NULL AND usage_snapshot = '{"cost_status":"unreported"}'::jsonb
					AND NOT EXISTS (SELECT 1 FROM run_messages WHERE run_id=$1 AND agent='eval-grader')
					FROM eval_gradings WHERE run_id=$1`, uuid.MustParse(grade.RunID)).Scan(&withheld); err != nil ||
					!withheld || len(entry.Result) != 0 {
					t.Fatalf("the refused body reached storage or publication: %v", err)
				}
				return
			}
			var usage struct {
				Input  int `json:"input_tokens"`
				Output int `json:"output_tokens"`
			}
			if err := json.Unmarshal(entry.Usage, &usage); report.Status != "completed" ||
				!bytes.Contains(entry.Result, []byte("safe-evidence")) || err != nil || usage.Input != 7 || usage.Output != 2 {
				t.Fatalf("the accepted result and usage did not reach the public report: status=%q usage=%+v err=%v",
					report.Status, usage, err)
			}
			return
		}
		if providerGrade {
			makeRequest(http.MethodPost, "/codex/refresh", "{}", 1, http.StatusForbidden)
			makeRequest(http.MethodPost, "/eval-grade-result", "{", 1, http.StatusNoContent)
			report := readReport()
			if report.Status != "completed" || len(report.Grades) != 1 || !strings.Contains(string(report.Grades[0].Result), "malformed_result") {
				t.Fatalf("provider grade did not settle: %+v", report)
			}
			return
		}
		workerPost("/runs/"+grade.RunID+"/messages", `{"claim_generation":1,"messages":[
			{"seq":1,"kind":"status","agent":"eval-grader","payload":{"event":"init","model":"opus","harness":"claude"}},
			{"seq":2,"kind":"status","agent":"eval-grader","payload":{"event":"result","modelUsage":{"opus":{"inputTokens":7,"outputTokens":2,"costUSD":0.25}}}}]}`, http.StatusNoContent)
		makeRequest(http.MethodPost, "/eval-grade-result", "{", 2, http.StatusConflict)
		makeRequest(http.MethodPost, "/eval-grade-result", "{", 1, http.StatusNoContent)
		makeRequest(http.MethodPost, "/eval-grade-result", "{", 1, http.StatusConflict)
		report := readReport()
		if report.Status != "completed" || len(report.Grades) != 1 || !strings.Contains(string(report.Grades[0].Result), "malformed_result") {
			t.Fatalf("grade did not settle the report: %+v", report)
		}
		entry := report.Grades[0]
		var usage struct {
			Status string `json:"cost_status"`
			Input  int    `json:"input_tokens"`
			Output int    `json:"output_tokens"`
		}
		if err := json.Unmarshal(entry.Usage, &usage); err != nil || usage.Status != "metered" || usage.Input != 7 ||
			usage.Output != 2 || entry.CostUSD == nil || entry.CostUSD.String() != "0.250000" && entry.CostUSD.String() != "0.25" {
			t.Fatalf("grade did not persist metered usage: usage=%s cost=%v decode=%v", entry.Usage, entry.CostUSD, err)
		}
		return
	}

	patchPath := evalPath + "/trials/" + confirmed.Trials[0].ID.String() + "/patch"
	assertStatus(bearerReq(router, http.MethodGet, patchPath, ownerToken), http.StatusNotFound)
	if failureReason == "" {
		patch := uploadEvalFlowArtifact(t, router, runID, token, claim.ClaimGeneration)
		rec := bearerReq(router, http.MethodGet, patchPath, ownerToken)
		assertStatus(rec, http.StatusOK)
		if got := rec.Body.String(); got != patch {
			t.Fatalf("downloaded patch = %q, want %q", got, patch)
		}
	} else {
		state("awaiting_input", http.StatusOK)
		assertStatus(bearerReq(router, http.MethodGet, patchPath, ownerToken), http.StatusNotFound)
	}

	run, err = fixture.q.GetRunByID(ctx, runID)
	if err != nil || run.Status != terminalStatus || run.FailureReason.String != failureReason ||
		!run.FinishedAt.Valid || !run.ClaimReleasedAt.Valid || run.ReleasedWorkerID != pgconv.UUID(workerID) {
		t.Fatalf("terminal run: status=%s failure=%q finished=%v released=%v err=%v",
			run.Status, run.FailureReason.String, run.FinishedAt.Valid, run.ClaimReleasedAt.Valid, err)
	}
	trial, err = fixture.q.GetEvalTrialByRun(ctx, pgconv.UUID(runID))
	if err != nil || trial.Status != terminalStatus || trial.FailureReason.String != failureReason ||
		trial.FinishedAt != run.FinishedAt || trial.UsageFinalizedAt != run.FinishedAt ||
		trial.CostStatus.String != "metered" {
		t.Fatalf("terminal trial: status=%s failure=%q usage finalized=%v cost status=%q err=%v",
			trial.Status, trial.FailureReason.String, trial.UsageFinalizedAt, trial.CostStatus.String, err)
	}
	var metered bool
	err = pool.QueryRow(ctx, `SELECT COALESCE(cost_usd=3
		AND usage_snapshot @> '{"input_tokens":123,"output_tokens":17,"cost_usd":3,"cost_status":"metered"}', false)
		FROM eval_trials WHERE id=$1`, trial.ID).Scan(&metered)
	if err != nil || !metered {
		t.Fatalf("unexpected frozen usage %s: %v", trial.UsageSnapshot, err)
	}
	ended := readEval(bearerReq(router, http.MethodGet, evalPath, ownerToken), http.StatusOK)
	if ended.Status != "running" {
		t.Fatalf("eval status = %s, want running between trial settlements", ended.Status)
	}

	workerPost("/runs/claim", "", http.StatusNoContent)
	if terminalStatus == "completed" {
		cliMustExec(t, pool, `UPDATE repos SET repo_devbox_opt_in=NOT repo_devbox_opt_in WHERE id=$1`, repo)
		cliMustExec(t, pool, "UPDATE skills SET body='live skill body' WHERE id=$1", skillID)
		cliMustExec(t, pool, `INSERT INTO repo_tool_profiles(user_id,repo_id,packages)
			VALUES($1,$2,'["live-fixture-package"]')`, owner, repo)
		cliMustExec(t, pool, `INSERT INTO run_env_vars(var_id,user_id,repo_id,name,secret,ciphertext,sealed_with,value_bytes,rev)
			VALUES($1,$2,$3,'EVAL_LATE_VAR',true,$4,'master_aad',1,1)`, uuid.New(), owner, repo, []byte{1})
		fixture.wsvc = newWorkerService(80, 9)
		h = New(pool, fixture.q, fixture.cfg, fixture.box, forges, fixture.wsvc, nil, fixture.hub, fixture.settings)
		router = h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)
	}
	// Independent API instances compete on the same pending trial.
	progress := make(chan error, 2)
	for _, svc := range []*evalsvc.Service{h.evalSvc, evalsvc.New(pool, forges, fixture.wsvc)} {
		go func() { progress <- svc.Advance(ctx, owner, draft.ID) }()
	}
	for range 2 {
		if err := <-progress; err != nil {
			t.Fatal(err)
		}
	}
	current, err := h.evalSvc.Get(ctx, owner, draft.ID)
	if err != nil || current.Trials[1].RunID == nil || current.Trials[2].RunID != nil {
		t.Fatalf("concurrent progression = %+v, %v", current, err)
	}
	direct := "/api/runs/" + current.Trials[1].RunID.String() + "/inputs"
	assertStatus(bearerReqBody(router, http.MethodPost, direct, ownerToken, `{"kind":"cancel"}`), http.StatusConflict)
	if terminalStatus == "failed" {
		// The next trial is queued. Owner cancellation settles it without
		// inventing a worker claim, and never starts the remaining trial.
		cancelled := readEval(bearerReqBody(router, http.MethodPost, evalPath+"/cancel", ownerToken, ""), http.StatusOK)
		if cancelled.Status != "cancelled" || cancelled.Trials[1].Status != "cancelled" ||
			cancelled.Trials[2].Status != "not_started" || cancelled.Trials[2].RunID != nil ||
			cancelled.Trials[1].CostStatus == nil || *cancelled.Trials[1].CostStatus != "unreported" {
			t.Fatalf("cancelled eval = %+v", cancelled)
		}
		workerPost("/runs/claim", "", http.StatusNoContent)
		return
	}

	var next workersvc.ClaimPayload
	rec = workerPost("/runs/claim", "", http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &next); err != nil {
		t.Fatal(err)
	}
	nextID, err := uuid.Parse(next.RunID)
	if err != nil || nextID == runID || next.ClaimGeneration != 1 || next.Config.RepoDevboxOptIn != claim.Config.RepoDevboxOptIn {
		t.Fatalf("second claim = %s generation %d, %v", next.RunID, next.ClaimGeneration, err)
	}
	nextRun, err := fixture.q.GetRunByID(ctx, nextID)
	if err != nil || nextRun.Model.String != "sonnet" || !nextRun.BudgetMaxIterations.Valid || nextRun.BudgetMaxIterations.Int32 != 10 || next.Config.DefaultModel == nil || *next.Config.DefaultModel != "sonnet" {
		t.Fatalf("second trial used the current model default: stored=%q claim=%v err=%v", nextRun.Model.String, next.Config.DefaultModel, err)
	}
	if !slices.ContainsFunc(next.Agents, func(agent workersvc.ClaimAgent) bool {
		return agent.Name == "eval-frozen-helper" && agent.PromptBody == "frozen prompt" && slices.Contains(agent.Tools, "Read")
	}) {
		t.Fatal("later trial lost its frozen template inputs")
	}
	if next.Config.MaxIterations != 10 || next.Config.PlanMaxRevisions != 2 ||
		len(next.Config.ToolPackages) != 0 || strings.Contains(rec.Body.String(), "EVAL_LATE_VAR") ||
		!slices.ContainsFunc(next.Skills, func(skill workersvc.ClaimSkill) bool {
			return skill.Name == "eval-frozen-skill" && skill.Body == "frozen skill body"
		}) {
		t.Fatal("fresh service did not preserve budgets, tools, skills and repo variable isolation")
	}
	nextPath := "/runs/" + next.RunID
	workerPost(nextPath+"/state", `{"status":"running","claim_generation":1}`, http.StatusOK)
	workerPost(nextPath+"/messages", `{"claim_generation":1,"messages":[{"seq":1,"kind":"status","agent":"lead","payload":{"event":"result",
		"modelUsage":{"sonnet":{"inputTokens":123,"outputTokens":17,"costUSD":3}}}}]}`, http.StatusNoContent)
	uploadEvalFlowArtifact(t, router, nextID, token, next.ClaimGeneration)
	cliMustExec(t, pool, "DELETE FROM repo_tool_profiles WHERE user_id=$1 AND repo_id=$2", owner, repo)
	occupyingDraft := readEval(createEval("second-owner-slot"), http.StatusCreated)
	if occupyingDraft.ID == uuid.Nil || occupyingDraft.ID == draft.ID || occupyingDraft.Status != "draft" {
		t.Fatalf("second owner slot = %+v", occupyingDraft)
	}
	rejected := createEval("slot-after-spend-stop")
	assertStatus(rejected, http.StatusBadRequest)
	if !strings.Contains(rejected.Body.String(), "owner already has two non-terminal evals") {
		t.Fatalf("create rejected for the wrong reason: %s", rejected.Body.String())
	}
	proveEvalMaintenancePastLockedOwner(t, h.evalSvc, pool, draft.ID)
	workerPost("/runs/claim", "", http.StatusNoContent)
	rec = bearerReq(router, http.MethodGet, evalPath+"/report", ownerToken)
	assertStatus(rec, http.StatusOK)
	var report evalsvc.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "completed" || len(report.Counts) != 2 || report.Counts[0].Passes != 1 ||
		report.Counts[1].Passes != 1 || len(report.Trials) != 3 || report.Trials[2].FailureReason == nil ||
		*report.Trials[2].FailureReason != "spend_threshold" || report.Trials[2].Status != "not_started" || report.Trials[2].RunID != nil {
		t.Fatalf("spend-controlled report = %+v", report)
	}
	replacement := readEval(createEval("slot-after-spend-stop"), http.StatusCreated)
	if replacement.ID == uuid.Nil || replacement.ID == draft.ID || replacement.ID == occupyingDraft.ID || replacement.Status != "draft" {
		t.Fatalf("unexpected draft admitted after spend stop: %+v", replacement)
	}
	stillDraft := readEval(bearerReq(router, http.MethodGet, "/api/evals/"+occupyingDraft.ID.String(), ownerToken), http.StatusOK)
	if stillDraft.ID != occupyingDraft.ID || stillDraft.Status != "draft" {
		t.Fatalf("spend stop changed the owner's second draft: %+v", stillDraft)
	}
}

// TestEvalOperatorProviderOpacityLiveDB: over the public API an organization-funded definition the caller is not
// granted is indistinguishable from a definition that does not exist. The 404 of an ungranted explicit candidate
// provider, of an ungranted explicit reviewer provider and of a candidate that takes the caller's selected source
// (still the definition, its grant removed) is byte-identical to the 404 of a random id, and a granted caller is
// admitted by the very same requests.
func TestEvalOperatorProviderOpacityLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	ctx := t.Context()
	const reviewerEndpoint = "https://reviewer.example.test"
	forges := forgesvc.NewWithForgeBuilder(fixture.q, fixture.box, time.Second, nil,
		func(forge.Type, string, string, time.Duration) (forge.Forge, error) {
			return forgetest.NewRecorder(&evalFlowForge{}), nil
		})
	fixture.wsvc = workersvc.New(fixture.q, fixture.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{reviewerEndpoint},
	})
	fixture.wsvc.SetVault(fixture.vault)
	fixture.wsvc.SetTxBeginner(pool)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, fixture.wsvc, nil, fixture.hub, fixture.settings)
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)

	owner := cliSeedUser(t, pool, false)
	ownerToken := cliMintToken(t, pool, owner, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)
	cliMustExec(t, pool, "UPDATE users SET default_claude_model='sonnet' WHERE id=$1", owner)
	pat, err := forges.EncryptToken("eval-forge-fixture")
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, "UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1", owner, pat)
	credential, err := fixture.box.Seal([]byte("eval-model-fixture"))
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO user_secrets (user_id, kind, label, ciphertext, sealed_with, is_default)
		VALUES ($1,'anthropic_token','eval credential',$2,'master',true)`, owner, credential)

	shared, err := fixture.q.InsertSharedOperatorModelProvider(ctx, store.InsertSharedOperatorModelProviderParams{Name: "eval-opaque-" + uuid.NewString()[:8], Engine: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	definition := shared.ID
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `UPDATE users SET claude_provider_id=NULL, claude_provider_scope_id=NULL WHERE claude_provider_id=$1`, definition)
		if _, err := pool.Exec(bg, `DELETE FROM model_providers WHERE id=$1`, definition); err != nil {
			t.Errorf("delete the organization definition: %v", err)
		}
	})
	if err := fixture.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: definition, Revision: 1, Protocol: "anthropic_messages", BaseUrl: reviewerEndpoint, AuthStyle: "bearer",
		ModelMap: []byte(`{"sonnet":{"model":"gateway-sonnet"},"haiku":{"model":"gateway-haiku"},"opus":{"model":"gateway-opus"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	sealed, err := operatorkey.Seal(fixture.box, definition, []byte("org-gw-key-"+uuid.NewString()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.q.InsertOperatorProviderKey(ctx, store.InsertOperatorProviderKeyParams{
		ProviderID: definition, Ciphertext: sealed, SetBy: uuid.New(),
	}); err != nil {
		t.Fatal(err)
	}

	// vendor names no provider: with the owner's selected source cleared it takes the owner's Anthropic credential.
	candidate := func(label, provider string) string {
		if provider == "" {
			return fmt.Sprintf(`{"label":%q,"harness":"claude","model":"inherit","trials":1}`, label)
		}
		return fmt.Sprintf(`{"label":%q,"harness":"claude","model":"sonnet","provider_id":%q,"trials":1}`, label, provider)
	}
	lead := func(provider string) string {
		if provider == "" {
			return `{"harness":"claude","model":"opus"}`
		}
		return fmt.Sprintf(`{"harness":"claude","model":"opus","provider":%q}`, provider)
	}
	post := func(a, b, reviewer string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"repo_id":%q,"issue_iid":42,"base_sha":%q,"idempotency_key":%q,"candidates":[%s,%s],"lead_reviewer":%s}`,
			repo, evalFlowBase, uuid.NewString(), a, b, reviewer)
		return bearerReqBody(router, http.MethodPost, "/api/evals", ownerToken, body)
	}
	notFound := func(name string, rec *httptest.ResponseRecorder) string {
		t.Helper()
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, body = %s, want 404", name, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	// created posts a request that must be admitted and deletes the draft again: an owner holds two at most.
	created := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		var view evalsvc.View
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &view) != nil || view.ID == uuid.Nil {
			t.Fatalf("%s = %d, body = %s, want 201", name, rec.Code, rec.Body.String())
		}
		if del := bearerReq(router, http.MethodDelete, "/api/evals/"+view.ID.String(), ownerToken); del.Code != http.StatusNoContent {
			t.Fatalf("delete the %s draft = %d, body = %s", name, del.Code, del.Body.String())
		}
	}
	checkNotFound := func(phase, random string) {
		t.Helper()
		missingCandidate := notFound(phase+": a random candidate provider", post(candidate("a", random), candidate("b", ""), lead("")))
		missingReviewer := notFound(phase+": a random reviewer provider", post(candidate("a", ""), candidate("b", ""), lead(random)))
		if missingCandidate != missingReviewer {
			t.Fatalf("%s: the unknown-id bodies differ: %q and %q", phase, missingCandidate, missingReviewer)
		}
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"the operator id as a candidate provider": post(candidate("a", definition.String()), candidate("b", ""), lead("")),
			"the operator id as the lead reviewer":    post(candidate("a", ""), candidate("b", ""), lead(definition.String())),
		} {
			if got := notFound(phase+": "+name, rec); got != missingCandidate {
				t.Fatalf("%s: %s answered %q, want the body of an unknown id %q", phase, name, got, missingCandidate)
			}
		}
	}

	// Not granted.
	checkNotFound("ungranted", uuid.NewString())

	// Granted: the same requests, and the selected source, are admitted.
	cliMustExec(t, pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2)`, definition, owner)
	created("granted explicit candidate", post(candidate("a", definition.String()), candidate("b", ""), lead("")))
	created("granted explicit reviewer", post(candidate("a", ""), candidate("b", ""), lead(definition.String())))
	cliMustExec(t, pool, "UPDATE users SET claude_provider_id=$2, claude_provider_scope_id=$3 WHERE id=$1", owner, definition, uuid.Nil)
	created("granted selected source", post(candidate("a", ""), candidate("b", ""), lead("")))

	// The grant is removed while the selection still names the definition.
	cliMustExec(t, pool, `DELETE FROM model_provider_grants WHERE provider_id=$1 AND user_id=$2`, definition, owner)
	random := uuid.NewString()
	unknown := notFound("revoked: a random candidate provider", post(candidate("a", random), candidate("b", ""), lead("")))
	if got := notFound("revoked: the selected source", post(candidate("a", ""), candidate("b", ""), lead(""))); got != unknown {
		t.Fatalf("the revoked selected source answered %q, want the body of an unknown id %q", got, unknown)
	}
	// Clear the selection so the other candidates resolve as in the ungranted phase: otherwise the reviewer
	// requests would get their 404 from the revoked selected source (candidate a) before the reviewer is read.
	cliMustExec(t, pool, "UPDATE users SET claude_provider_id=NULL, claude_provider_scope_id=NULL WHERE id=$1", owner)
	checkNotFound("revoked", random)

	codex := uuid.New()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM model_providers WHERE id=$1`, codex)
	})
	cliMustExec(t, pool, `INSERT INTO model_providers (id, name, engine, current_revision, credential_mode, scope_owner_id)
		VALUES ($1, $2, 'codex', 1, 'operator_key', $3)`, codex, "staged-"+codex.String()[:8], uuid.Nil)
	if err := fixture.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: codex, Revision: 1, Protocol: "openai_responses", BaseUrl: reviewerEndpoint, AuthStyle: "bearer",
		ModelMap: []byte(`{"default":{"model":"gateway-default"},"gpt-6-sol":{"model":"gateway-default"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	codexSealed, err := operatorkey.Seal(fixture.box, codex, []byte("org-gw-key-"+uuid.NewString()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.q.InsertOperatorProviderKey(ctx, store.InsertOperatorProviderKeyParams{
		ProviderID: codex, Ciphertext: codexSealed, SetBy: uuid.New(),
	}); err != nil {
		t.Fatal(err)
	}
	codexCandidate := func(id string) string {
		return fmt.Sprintf(`{"label":"a","harness":"codex","model":"gpt-6-sol","trials":1,"provider_id":%q}`, id)
	}
	codexReviewer := func(id string) string {
		return fmt.Sprintf(`{"harness":"codex","model":"gpt-6-sol","provider":%q}`, id)
	}
	for _, mode := range []string{"namedGrant", "allUsers"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "namedGrant" {
				cliMustExec(t, pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1,$2)`, codex, owner)
			} else {
				cliMustExec(t, pool, `DELETE FROM model_provider_grants WHERE provider_id=$1`, codex)
				cliMustExec(t, pool, `UPDATE model_providers SET operator_all_users=true WHERE id=$1`, codex)
			}
			created("Codex organization candidate", post(codexCandidate(codex.String()), candidate("b", ""), lead("")))
			created("Codex organization reviewer", post(candidate("a", ""), candidate("b", ""), codexReviewer(codex.String())))
			cliMustExec(t, pool, `DELETE FROM model_provider_grants WHERE provider_id=$1`, codex)
			cliMustExec(t, pool, `UPDATE model_providers SET operator_all_users=false WHERE id=$1`, codex)
			missing := uuid.NewString()
			unknown := notFound("unknown Codex reviewer", post(candidate("a", ""), candidate("b", ""), codexReviewer(missing)))
			got := notFound("revoked Codex reviewer", post(candidate("a", ""), candidate("b", ""), codexReviewer(codex.String())))
			if got != unknown {
				t.Fatal("revoked and unknown reviewer responses differ")
			}
		})
	}
}

func proveEvalUsageBeforeCancel(t *testing.T, pool *pgxpool.Pool, router http.Handler, evalPath, runPath, workerToken, ownerToken string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cliMustExec(t, pool, `CREATE FUNCTION eval_test_pause_usage() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		PERFORM pg_advisory_xact_lock(48090001);
		RETURN NEW;
	END $$`)
	cliMustExec(t, pool, `CREATE TRIGGER eval_test_pause_usage BEFORE INSERT ON run_usage
		FOR EACH ROW EXECUTE FUNCTION eval_test_pause_usage()`)
	defer func() {
		cliMustExec(t, pool, `DROP TRIGGER eval_test_pause_usage ON run_usage`)
		cliMustExec(t, pool, `DROP FUNCTION eval_test_pause_usage()`)
	}()
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, "SELECT pg_advisory_xact_lock(48090001)"); err != nil {
		t.Fatal(err)
	}

	const result = `{"claim_generation":1,"messages":[{"seq":1,"kind":"status","agent":"lead","payload":{"event":"result",
		"modelUsage":{"sonnet":{"inputTokens":123,"outputTokens":17,"costUSD":3}}}}]}`
	appendPath := "/api/worker" + runPath + "/messages"
	messages := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		messages <- bearerReqBody(router, http.MethodPost, appendPath, workerToken, result)
	}()
	for {
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks
			WHERE locktype='advisory' AND objid=48090001 AND NOT granted)`).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancelled := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		cancelled <- bearerReqBody(router, http.MethodPost, evalPath+"/cancel", ownerToken, "")
	}()
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var view evalsvc.View
	select {
	case rec := <-messages:
		if rec.Code != http.StatusNoContent {
			t.Fatalf("message acknowledgement = %d, %s", rec.Code, rec.Body.String())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case rec := <-cancelled:
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &view) != nil || view.Status != "cancelled" ||
			len(view.Trials) == 0 || view.Trials[0].CostUSD == nil {
			t.Fatalf("cancellation omitted committed fold: %d, %s", rec.Code, rec.Body.String())
		}
		if cost, err := view.Trials[0].CostUSD.Float64(); err != nil || cost != 3 {
			t.Fatalf("cancellation froze cost %v, %v; want 3", cost, err)
		}
		var sameFinish bool
		if err := pool.QueryRow(ctx, `SELECT e.finished_at=t.finished_at AND t.finished_at=r.finished_at
			FROM eval_trials t JOIN evals e ON e.id=t.eval_id JOIN runs r ON r.id=t.run_id WHERE t.id=$1`,
			view.Trials[0].ID).Scan(&sameFinish); err != nil || !sameFinish {
			t.Fatalf("cancel settlement timestamps differ: %v", err)
		}

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if rec := bearerReqBody(router, http.MethodPost, appendPath, workerToken, result); rec.Code/100 == 2 {
		t.Fatalf("settled claim acknowledged late usage: %d", rec.Code)
	}
}

func uploadEvalFlowArtifact(t *testing.T, router http.Handler, runID uuid.UUID, token string, generation int64) string {
	t.Helper()
	// The thin pack used by TestValidateGitThinPack appends "changed record" to sample.
	const wire = `UEFDSwAAAAIAAAADlgx4nI2KOwoCMRBA+5xiekEms8magIiNR/AAM8kEA+6HkLXY07t4Al/xeMXr
TRWKRzs4S5Q4Zu+yWnVxyITJOimqPuBIEtGs3HTuEJAvnNiXLJKReECNQUqkyIjRiRsJKUgyvPXX
0uC5V3h8+A1XPXzf9nqu81E13wDhhAcmLdNUe9f/bvMbuPVaOHXzBf+xPJiiAnicMzQwMDMxUShO
zC3ISWVYXbhZP1qsgq9eiO+fgz+P6Y8XVzcCALixDJr3AcYWoj9mQ7A0nIIlQSiQ5w1L9L/PeJzb
FHAwYIORBn9yRmJeemqKQlFqcn5RChcAbvoIoDeJRsZpqJqzRXePrumsUkAGb2fa`
	const patch = "diff --git a/sample b/sample\n--- a/sample\n+++ b/sample\n@@ -398,3 +398,4 @@\n shared fixture record 397\n shared fixture record 398\n shared fixture record 399\n+changed record\n"
	pack, err := base64.StdEncoding.DecodeString(wire)
	if err != nil {
		t.Fatal(err)
	}
	req := evalArtifactRequest(runID, bytes.NewReader(append([]byte(patch), pack...)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Eval-Claim-Generation", strconv.FormatInt(generation, 10))
	req.Header.Set("X-Eval-Patch-Size", strconv.Itoa(len(patch)))
	req.Header.Set("X-Eval-Pack-Size", strconv.Itoa(len(pack)))
	req.Header.Set("X-Eval-Base-Sha", evalFlowBase)
	req.Header.Set("X-Eval-Head-Sha", "345707a038474215432399b4cb60b53115984b37")
	req.Header.Set("X-Eval-Tree-Sha", "f50134122ca9d54de1e493d20c14bfee58062b90")
	req.Header.Set("X-Eval-Neutral-Sha", "420707a038474215432399b4cb60b53115984b37")

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var receipt evalsvc.ArtifactReceipt
	if err := json.Unmarshal(rec.Body.Bytes(), &receipt); rec.Code != http.StatusOK || err != nil || receipt.ID == uuid.Nil {
		t.Fatalf("neutral upload = %d, body = %s, decode error = %v", rec.Code, rec.Body.String(), err)
	}
	return patch
}
