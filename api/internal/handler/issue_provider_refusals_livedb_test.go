package handler

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func TestIssueProviderOpaqueAndSpecificRefusalsLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newRunStartFixture(ctx, t)
	s := workersvc.New(f.h.q, f.h.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{effProviderBase},
	})
	s.SetTxBeginner(f.pool)
	s.SetForges(f.h.svc)
	f.h.wsvc = s
	token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
	repo, path := f.seedIssue(ctx, t, 7)
	chosen := f.seedRunChoiceProvider(t, "private-choice-selected")
	hiddenOwner := cliSeedUser(t, f.pool, false)
	foreign := uuid.New()
	cliMustExec(t, f.pool, `INSERT INTO model_providers (id,owner_user_id,scope_owner_id,engine,name,current_revision) VALUES ($1,$2,$2,'claude','foreign-choice',1)`, foreign, hiddenOwner)
	cliMustExec(t, f.pool, `INSERT INTO model_provider_revisions (provider_id, revision, protocol, base_url, auth_style, model_map, engine) SELECT $1,1,protocol,base_url,auth_style,model_map,engine FROM model_provider_revisions WHERE provider_id=$2 AND revision=1`, foreign, chosen)
	try := func(choice, extra string) (int, string) {
		t.Helper()
		res := bearerReqBody(f.router, http.MethodPost, path, token, fmt.Sprintf(`{"issue_iid":7,"provider":%q%s}`, choice, extra))
		return res.Code, res.Body.String()
	}
	baseStatus, baseBody := try(uuid.NewString(), "")
	if baseStatus != http.StatusNotFound {
		t.Fatalf("unknown provider = %d: %s", baseStatus, baseBody)
	}
	for _, choice := range []string{"unknown-provider-name", foreign.String(), "foreign-choice"} {
		if status, body := try(choice, ""); status != baseStatus || body != baseBody {
			t.Fatalf("lookup for %q = %d: %s", choice, status, body)
		}
	}
	assertRefusal := func(extra, reason string, want int) {
		t.Helper()
		status, body := try(chosen.String(), extra)
		got := decodeErrBody(t, []byte(body))
		if status != want || got["reason"] != reason {
			t.Fatalf("refusal = %d %v, want %d %s", status, got, want, reason)
		}
	}
	assertRefusal(`,"harness":"codex"`, "provider_harness_conflict", http.StatusConflict)
	assertRefusal(`,"credential_override":{"mode":"default"}`, "credential_override_provider_source", http.StatusUnprocessableEntity)
	cliMustExec(t, f.pool, `UPDATE model_providers SET retired_at=now() WHERE id=$1`, chosen)
	assertRefusal("", "provider_source_unusable", http.StatusConflict)
	if rows := f.runRows(ctx, t, repo); len(rows) != 0 {
		t.Fatalf("refusals inserted %d runs", len(rows))
	}
}
