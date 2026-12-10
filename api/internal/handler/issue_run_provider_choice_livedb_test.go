package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func (f *runStartFixture) seedRunChoiceProviderDefinition(t *testing.T, name string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	p, err := f.h.q.InsertModelProvider(ctx, store.InsertModelProviderParams{
		OwnerUserID: f.owner, Name: name, Engine: "claude",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = f.h.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "anthropic_messages", AuthStyle: "bearer", BaseUrl: effProviderBase,
		ModelMap: []byte(`{"opus":{"model":"gw-opus"},"sonnet":{"model":"gw-sonnet"},"haiku":{"model":"gw-haiku"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func (f *runStartFixture) seedRunChoiceProvider(t *testing.T, name string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	providerID := f.seedRunChoiceProviderDefinition(t, name)
	_, err := f.h.q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
		UserID: f.owner, Label: name, Ciphertext: mustSealT(ctx, t, f.h.box, []byte(runChoiceKey(name))), SealedWith: "master", ProviderID: pgtype.UUID{Bytes: providerID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return providerID
}

func runChoiceKey(name string) string { return "synthetic-gateway-material-" + name }

func TestIssueRunProviderChoiceLiveDB(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name          string
		choice        string
		withSource    bool
		withoutVendor bool
		wantStatus    int
		wantProvider  bool
		pinToken      bool
	}{
		{name: "name without source", choice: "selected-GATEWAY", withoutVendor: true, wantStatus: http.StatusCreated, wantProvider: true},
		{name: "named overrides source", choice: "selected-gateway", withSource: true, wantStatus: http.StatusCreated, wantProvider: true},
		{name: "vendor only overrides source with a vendor pin", choice: "none", withSource: true, wantStatus: http.StatusCreated, pinToken: true},
		{name: "vendor only cannot fall back", choice: "none", withSource: true, withoutVendor: true, wantStatus: http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunStartFixture(ctx, t)
			wsvc := workersvc.New(f.h.q, f.h.box, workersvc.Params{
				CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{effProviderBase},
			})
			wsvc.SetTxBeginner(f.pool)
			wsvc.SetForges(f.h.svc)
			f.h.wsvc = wsvc
			chosen := f.seedRunChoiceProvider(t, "selected-gateway")
			if tc.withSource {
				source := f.seedRunChoiceProvider(t, "default-gateway")
				cliMustExec(t, f.pool, `UPDATE users SET claude_provider_id=$2, claude_provider_scope_id=id WHERE id=$1`, f.owner, source)
			}
			if tc.withoutVendor {
				cliMustExec(t, f.pool, `DELETE FROM user_secrets WHERE user_id=$1 AND kind IN ('anthropic_token','openai_api_key')`, f.owner)
			}
			token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
			repo, path := f.seedIssue(ctx, t, 7)
			var pin pgtype.UUID
			extra := ""
			if tc.pinToken {
				if err := f.pool.QueryRow(ctx, `SELECT id FROM user_secrets WHERE kind='anthropic_token' AND user_id=$1`, f.owner).Scan(&pin); err != nil {
					t.Fatal(err)
				}
				extra = fmt.Sprintf(`,"credential_override":{"mode":"pinned","secret_id":"%s"}`, uuid.UUID(pin.Bytes))
			}
			res := bearerReqBody(f.router, http.MethodPost, path, token, fmt.Sprintf(`{"issue_iid":7,"provider":%q,"harness":"claude"%s}`, tc.choice, extra))
			if res.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", res.Code, tc.wantStatus, res.Body.String())
			}
			if tc.wantStatus != http.StatusCreated {
				if rows := f.runRows(ctx, t, repo); len(rows) != 0 {
					t.Fatalf("refusal inserted %d runs", len(rows))
				}
				return
			}
			var provider, pinned pgtype.UUID
			var choice string
			if err := f.pool.QueryRow(ctx, `SELECT model_provider_id,credential_override_secret_id,provider_choice FROM runs WHERE repo_id=$1`, repo).Scan(&provider, &pinned, &choice); err != nil {
				t.Fatal(err)
			}
			wantChoice := "none"
			if tc.wantProvider {
				wantChoice = "named"
			}
			if choice != wantChoice {
				t.Fatalf("provider choice = %q, want %q", choice, wantChoice)
			}
			if pinned != pin {
				t.Fatalf("bound vendor pin = %v, want %v", pinned, pin)
			}
			if provider.Valid != tc.wantProvider || tc.wantProvider && uuid.UUID(provider.Bytes) != chosen {
				t.Fatalf("bound provider = %v, want explicit %t with ID %s", provider, tc.wantProvider, chosen)
			}
		})
	}
}

func runNamedProviderWriterWins(t *testing.T, method, body, suffix, detail string, wantWriterStatus int) {
	ctx := context.Background()
	f := newRunStartFixture(ctx, t)
	f.h.cfg.ProviderAllowedBaseURLs = []string{effProviderBase}
	f.h.vault = vault.NewPostgres(f.h.box, f.pool)
	cliMustExec(t, f.pool, `UPDATE users SET vault_mode='unprotected' WHERE id=$1`, f.owner)
	chosen := f.seedRunChoiceProvider(t, "selected-gateway")
	token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
	repo, path := f.seedIssue(ctx, t, 7)
	writes := 0
	beforeLock := func(context.Context) {
		writes++
		rec := httptest.NewRecorder()
		req := userReq(method, "/api/me/providers/"+chosen.String()+"/key"+suffix, body, f.owner, map[string]string{"id": chosen.String()})
		writerCtx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
		defer cancel()
		req = req.WithContext(writerCtx)
		switch method {
		case http.MethodPatch:
			f.h.PatchMyProviderKeyEnabled(rec, req)
		case http.MethodDelete:
			f.h.DeleteMyProviderKey(rec, req)
		case http.MethodPut:
			f.h.PutMyProviderKey(rec, req)
		}
		if rec.Code != wantWriterStatus {
			t.Fatalf("competing mutation returned %d, want %d: %s", rec.Code, wantWriterStatus, rec.Body.String())
		}
	}
	wsvc := workersvc.New(f.h.q, f.h.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{effProviderBase},
		BeforeNamedProviderLock: beforeLock,
	})
	wsvc.SetTxBeginner(f.pool)
	wsvc.SetForges(f.h.svc)
	f.h.wsvc = wsvc
	res := bearerReqBody(f.router, http.MethodPost, path, token, fmt.Sprintf(`{"issue_iid":7,"provider":%q,"harness":"claude"}`, chosen.String()))
	got := decodeErrBody(t, res.Body.Bytes())
	if writes != 1 || res.Code != http.StatusConflict || got["reason"] != "provider_source_unusable" || got["detail"] != detail {
		t.Fatalf("writes = %d, create status = %d, body = %v, want 409 provider_source_unusable/%s", writes, res.Code, got, detail)
	}
	if rows := f.runRows(ctx, t, repo); len(rows) != 0 {
		t.Fatalf("refusal inserted %d runs", len(rows))
	}
}

func TestNamedProviderFreezeKeyDisableWinsLiveDB(t *testing.T) {
	runNamedProviderWriterWins(t, http.MethodPatch, `{"enabled":false}`, "/enabled", "key_disabled", http.StatusOK)
}

func TestNamedProviderFreezeKeyDeleteWinsLiveDB(t *testing.T) {
	runNamedProviderWriterWins(t, http.MethodDelete, "", "", "key_missing", http.StatusNoContent)
}

func TestNamedProviderFreezeUsableKeyRotationWinsLiveDB(t *testing.T) {
	runNamedProviderWriterWins(t, http.MethodPut, `{"key":"synthetic-rotated-material"}`, "", "binding_changed", http.StatusOK)
}

func TestIssueProviderPreviewListsOnlyUsableChoicesLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newRunStartFixture(ctx, t)
	wsvc := workersvc.New(f.h.q, f.h.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{effProviderBase},
	})
	wsvc.SetTxBeginner(f.pool)
	wsvc.SetForges(f.h.svc)
	f.h.wsvc = wsvc
	active := f.seedRunChoiceProvider(t, "active-gateway")
	disabled := f.seedRunChoiceProvider(t, "disabled-gateway")
	cliMustExec(t, f.pool, `UPDATE user_secrets SET disabled_at=now() WHERE provider_id=$1`, disabled)
	token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
	repo, _ := f.seedIssue(ctx, t, 7)
	req := fmt.Sprintf(`{"issue_iid":7,"repo_id":%q,"provider":%q}`, repo.String(), active.String())
	res := bearerReqBody(f.router, http.MethodPost, "/api/me/effective-settings/start-preview", token, req)
	if res.Code != http.StatusOK {
		t.Fatalf("preview status = %d: %s", res.Code, res.Body.String())
	}
	var got apitypes.StartPreviewDTO
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ProviderCandidates == nil || len(*got.ProviderCandidates) != 1 || (*got.ProviderCandidates)[0].ID != active.String() ||
		got.Provider == nil || got.Provider.ID != active.String() {
		t.Fatalf("preview did not select and list only the usable provider: %s", res.Body.String())
	}
	if rows := f.runRows(ctx, t, repo); len(rows) != 0 {
		t.Fatalf("preview inserted %d runs", len(rows))
	}
}

func TestNamedIssueProviderSurvivesResumeAndRecoveryLiveDB(t *testing.T) {
	ctx := context.Background()
	for _, hold := range []struct {
		name  string
		setup string
	}{
		{"owner pause", `UPDATE runs SET status='paused', started_at=now(), budget_wall_seconds=86400 WHERE id=$1`},
		{"recovery hold", `UPDATE runs SET status='recovery_wait', recovery_wait_cause='data_volume_full',
			recovery_retry_not_before=NULL, budget_wall_seconds=86400, disk_park_count=1 WHERE id=$1`},
	} {
		t.Run(hold.name, func(t *testing.T) {
			f := newRunStartFixture(ctx, t)
			newSvc := func() *workersvc.Service {
				svc := workersvc.New(f.h.q, f.h.box, workersvc.Params{
					CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{effProviderBase},
				})
				svc.SetTxBeginner(f.pool)
				svc.SetVault(vault.NewPostgres(f.h.box, f.pool))
				svc.SetForges(f.h.svc)
				return svc
			}
			f.h.wsvc = newSvc()
			chosen := f.seedRunChoiceProvider(t, "original")
			other := f.seedRunChoiceProvider(t, "new-source")
			token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
			repo, path := f.seedIssue(ctx, t, 7)
			created := bearerReqBody(f.router, http.MethodPost, path, token, fmt.Sprintf(`{"issue_iid":7,"provider":%q}`, chosen.String()))
			if created.Code != http.StatusCreated {
				t.Fatalf("create = %d: %s", created.Code, created.Body.String())
			}
			var id uuid.UUID
			if err := f.pool.QueryRow(ctx, "SELECT id FROM runs WHERE repo_id=$1", repo).Scan(&id); err != nil {
				t.Fatal(err)
			}
			snapshot := func() string {
				t.Helper()
				var value string
				err := f.pool.QueryRow(ctx, `SELECT jsonb_build_array(provider_choice, model_provider_id,
					model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)::text
					FROM runs WHERE id=$1`, id).Scan(&value)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			bound := snapshot()
			cliMustExec(t, f.pool, `UPDATE users SET claude_provider_id=$2, claude_provider_scope_id=id WHERE id=$1`, f.owner, other)
			cliMustExec(t, f.pool, `UPDATE users SET vault_mode='unprotected' WHERE id=$1`, f.owner)
			// Admission reads the local fake. Claim needs a canonical HTTPS origin
			// and verifies this stored mapping without making a network request.
			cliMustExec(t, f.pool, `UPDATE repos SET web_url='https://forge.example/g/rso' WHERE id=$1`, repo)
			cliMustExec(t, f.pool, `UPDATE forge_connections SET base_url='https://forge.example' WHERE id=$1`, f.connID)
			f.h.wsvc = newSvc() // Discard the original service's state before resuming the committed row.
			cliMustExec(t, f.pool, hold.setup, id)
			res := bearerReqBody(f.router, http.MethodPost, "/api/runs/"+id.String()+"/resume-now", token, "")
			if res.Code != http.StatusOK {
				t.Fatalf("resume = %d: %s", res.Code, res.Body.String())
			}
			if got := snapshot(); got != bound {
				t.Fatalf("resumed binding = %s, want %s", got, bound)
			}
			run, err := f.h.q.GetRunByID(ctx, id)
			if err != nil || run.Status != "queued" {
				t.Fatalf("resumed status = %q, err = %v", run.Status, err)
			}
			workerID, tokenHash := uuid.New(), uuid.New()
			caps := []string{
				capability.RecoveryArchiveV1, capability.CredentialSwitchV1, capability.ClaudeProviderV1,
				capability.RepoAgentSourceV1, capability.CompletionInterlockV1,
			}
			cliMustExec(t, f.pool, `INSERT INTO workers (id, user_id, name, token_hash, status, protocol_capabilities)
				VALUES ($1, $2, 'named-provider-claimer', $3, 'online', $4)`, workerID, f.owner, tokenHash[:], caps)
			worker, err := f.h.q.GetWorkerByID(ctx, workerID)
			if err != nil {
				t.Fatal(err)
			}
			claim, err := f.h.wsvc.Claim(ctx, worker, nil)
			if err != nil || claim == nil {
				after, readErr := f.h.q.GetRunByID(ctx, id)
				t.Fatalf("claim present = %t, err = %v; status = %q, health = %q, hold = %q, failure = %q, generation = %d, required caps = %v, read err = %v",
					claim != nil, err, after.Status, after.HealthReason.String, after.HoldReason.String, after.FailureReason.String, after.ClaimGeneration, after.RequiredCapabilities, readErr)
			}
			provider := claim.Secrets.Provider
			if claim.RunID != id.String() || provider == nil || provider.ProviderID != chosen.String() ||
				provider.Revision != 1 || provider.Credential != runChoiceKey("original") || claim.Secrets.AnthropicOAuthToken != "" {
				t.Fatal("resumed claim did not deliver the originally bound provider and its key")
			}
		})
	}
}
