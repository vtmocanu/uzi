package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalTrialClaimOutputGuardWireLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, engine, funding string
		wantGuard             bool
	}{
		{name: "codex_organization", engine: "codex", funding: "organization", wantGuard: true},
		{name: "codex_per_user", engine: "codex", funding: "per_user"},
		{name: "codex_vendor", engine: "codex", funding: "vendor"},
		{name: "claude_organization", engine: "claude", funding: "organization"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newCodexEvalFx(t)
			var providerID uuid.UUID
			switch tc.funding {
			case "organization":
				providerID = fx.seedOrgDefinition(tc.engine)
				fx.grant(providerID, "namedGrant")
			case "per_user":
				providerID = seedEvalTrialUserCodexProvider(fx)
			case "vendor":
				fx.seedCodexVendorFallback()
			}

			candidate := claudeProviderCand("a", providerID)
			if tc.engine == "codex" {
				provider := ""
				if providerID != uuid.Nil {
					provider = providerID.String()
				}
				candidate = codexCand("a", provider)
			}
			rec := fx.post(candidate, claudeCand("b"))
			var draft evalsvc.View
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &draft) != nil || draft.ID == uuid.Nil {
				t.Fatalf("create eval = %d, want 201 and a draft ID, body = %s", rec.Code, rec.Body.String())
			}
			confirmation := fmt.Sprintf(`{"revision":%d,"confirm_grading":true,"confirm_pairwise_grading":true}`, draft.Revision)
			rec = bearerReqBody(fx.router, http.MethodPost, "/api/evals/"+draft.ID.String()+"/confirm", fx.ownerToken, confirmation)
			var confirmed evalsvc.View
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &confirmed) != nil ||
				confirmed.Status != "running" || len(confirmed.Trials) != 2 || confirmed.Trials[0].Candidate != "a" ||
				confirmed.Trials[0].RunID == nil {
				t.Fatalf("confirm eval = %d, want the admitted trial for candidate a, body = %s", rec.Code, rec.Body.String())
			}

			token, hash, err := jointoken.Generate()
			if err != nil {
				t.Fatal(err)
			}
			cliMustExec(t, fx.pool, `INSERT INTO workers (id,user_id,name,token_hash,status)
				VALUES ($1,$2,'eval worker',$3,'online')`, uuid.New(), fx.owner, hash)
			// All funding controls claim with the same guard-capable worker configuration.
			const register = `{"version":"test","template":"base","protocol_capabilities":[
				"eval_trial_v1","eval_trial_reclaim_v1","claude_provider_v1",
				"codex_harness_v1","codex_runtime_v2","codex_runtime_v3", "codex_runtime_v4","codex_custom_model_v1",
				"codex_provider_v1","codex_provider_operator_v1","codex_provider_operator_eval_v1"]}`
			if rec := bearerReqBody(fx.router, http.MethodPost, "/api/worker/register", token, register); rec.Code != http.StatusOK {
				t.Fatalf("register eval worker = %d, body = %s", rec.Code, rec.Body.String())
			}
			rec = bearerReqBody(fx.router, http.MethodPost, "/api/worker/runs/claim", token, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("claim trial = %d, want 200", rec.Code)
			}
			var wire struct {
				RunID   uuid.UUID       `json:"run_id"`
				Kind    string          `json:"kind"`
				Guard   json.RawMessage `json:"organization_output_guard_required"`
				Secrets struct {
					Provider *struct {
						ID     uuid.UUID `json:"provider_id"`
						Engine string    `json:"engine"`
					} `json:"provider"`
					Codex *struct {
						AuthMode string `json:"auth_mode"`
					} `json:"codex"`
				} `json:"secrets"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Kind != "eval_trial" || wire.RunID != *confirmed.Trials[0].RunID {
				t.Fatal("claim response did not contain the admitted eval trial")
			}
			if providerID != uuid.Nil {
				if wire.Secrets.Provider == nil || wire.Secrets.Provider.ID != providerID || wire.Secrets.Provider.Engine != tc.engine {
					t.Fatal("trial claim did not deliver the expected provider binding")
				}
			} else if wire.Secrets.Provider != nil || wire.Secrets.Codex == nil || wire.Secrets.Codex.AuthMode != "api_key" {
				t.Fatal("vendor trial claim did not deliver the Codex API-key binding")
			}

			if tc.wantGuard {
				if string(wire.Guard) != "true" {
					t.Error("organization_output_guard_required must be present as JSON true")
				}
			} else if wire.Guard != nil {
				t.Error("organization_output_guard_required must be omitted")
			}
		})
	}
}

func seedEvalTrialUserCodexProvider(fx *codexEvalFx) uuid.UUID {
	t := fx.t
	t.Helper()
	ctx := t.Context()
	p, err := fx.q.InsertModelProvider(ctx, store.InsertModelProviderParams{
		OwnerUserID: fx.owner, Name: "eval-trial-gateway", Engine: "codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "openai_responses", BaseUrl: codexEvalEndpoint, AuthStyle: "bearer",
		ModelMap: []byte(`{"default":{"model":"gateway-default"},"gpt-6-sol":{"model":"gateway-default"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	credential, err := fx.box.Seal([]byte("eval-user-" + "gateway-" + "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
		UserID: fx.owner, ProviderID: pgconv.UUID(p.ID), Label: "eval key", SealedWith: "master", Ciphertext: credential,
	}); err != nil {
		t.Fatal(err)
	}
	return p.ID
}
