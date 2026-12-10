package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func TestEvalCreateInheritedModelLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	const providerEndpoint = "https://eval-inherit.example.test"
	forges := forgesvc.NewWithForgeBuilder(fixture.q, fixture.box, time.Second, nil,
		func(forge.Type, string, string, time.Duration) (forge.Forge, error) { return &evalFlowForge{}, nil })
	wsvc := workersvc.New(fixture.q, fixture.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{providerEndpoint},
		SkillMaxBytes: 65536, SkillsMaxPerRun: 20,
	})
	wsvc.SetVault(fixture.vault)
	wsvc.SetTxBeginner(pool)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, wsvc, nil, fixture.hub, fixture.settings)
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)

	owner := cliSeedUser(t, pool, false)
	token := cliMintToken(t, pool, owner, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)
	pat, err := forges.EncryptToken("eval-inherit-forge-fixture")
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, "UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1", owner, pat)
	vendorCredential, err := fixture.box.Seal([]byte("eval-inherit-vendor-fixture"))
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO user_secrets (user_id, kind, label, ciphertext, sealed_with, is_default)
		VALUES ($1,'anthropic_token','eval vendor credential',$2,'master',true)`, owner, vendorCredential)

	create := func(t *testing.T, key string, providerID *uuid.UUID, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		spend := 5.0
		body, err := json.Marshal(evalsvc.CreateRequest{
			RepoID: repo, IssueIID: 42, BaseSHA: evalFlowBase, IdempotencyKey: key, SpendThresholdUSD: &spend,
			Candidates: []evalsvc.Candidate{
				{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1},
				{Label: "b", Harness: "claude", Model: "inherit", Trials: 1, ProviderID: providerID},
			},
			LeadReviewer: &evalsvc.ReviewerRequest{Harness: "claude", Model: "opus"},
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := bearerReqBody(router, http.MethodPost, "/api/evals", token, string(body))
		if rec.Code != wantStatus {
			t.Fatalf("POST /api/evals = %d, want %d, body = %s", rec.Code, wantStatus, rec.Body.String())
		}
		return rec
	}
	assertFrozenModel := func(t *testing.T, key, want string) {
		t.Helper()
		var model string
		if err := pool.QueryRow(t.Context(), `SELECT COALESCE(trial_settings #>> '{candidates,b,model}', '')
			FROM evals WHERE owner_user_id=$1 AND idempotency_key=$2`, owner, key).Scan(&model); err != nil {
			t.Fatalf("read frozen settings for %q: %v", key, err)
		}
		if model != want {
			t.Fatalf("candidate b frozen model = %q, want %q", model, want)
		}
	}

	t.Run("vendor_without_saved_default", func(t *testing.T) {
		cliMustExec(t, pool, "UPDATE users SET default_claude_model=NULL WHERE id=$1", owner)
		rec := create(t, "inherit-vendor-no-default", nil, http.StatusBadRequest)
		var failure struct {
			Reason string `json:"reason"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil {
			t.Fatal(err)
		}
		if failure.Reason != "model_default_required" || !strings.Contains(failure.Error, `candidate "b"`) {
			t.Errorf("expected model_default_required for candidate b, body = %s", rec.Body.String())
		}
		var count int
		if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM evals WHERE owner_user_id=$1", owner).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("eval rows after rejected create = %d, want 0", count)
		}
	})

	t.Run("vendor_with_saved_default", func(t *testing.T) {
		cliMustExec(t, pool, "UPDATE users SET default_claude_model='opus' WHERE id=$1", owner)
		const key = "inherit-vendor-saved-default"
		create(t, key, nil, http.StatusCreated)
		assertFrozenModel(t, key, "opus")
	})

	t.Run("personal_claude_provider", func(t *testing.T) {
		cliMustExec(t, pool, "UPDATE users SET default_claude_model='haiku' WHERE id=$1", owner)
		ctx := t.Context()
		provider, err := fixture.q.InsertModelProvider(ctx, store.InsertModelProviderParams{
			OwnerUserID: owner, Name: "eval-inherit-provider", Engine: "claude",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
			ProviderID: provider.ID, Revision: 1, Protocol: "anthropic_messages", BaseUrl: providerEndpoint, AuthStyle: "bearer",
			ModelMap: []byte(`{"sonnet":{"model":"gateway-sonnet"},"haiku":{"model":"gateway-haiku"},"opus":{"model":"gateway-opus"}}`),
		}); err != nil {
			t.Fatal(err)
		}
		providerCredential, err := fixture.box.Seal([]byte("eval-inherit-gateway-fixture"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
			UserID: owner, Label: "eval provider credential", SealedWith: "master",
			Ciphertext: providerCredential, ProviderID: pgconv.UUID(provider.ID),
		}); err != nil {
			t.Fatal(err)
		}
		const key = "inherit-personal-claude-provider"
		create(t, key, &provider.ID, http.StatusCreated)
		assertFrozenModel(t, key, "sonnet")
	})
}
