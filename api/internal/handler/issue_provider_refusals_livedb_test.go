package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func (f *runStartFixture) setIssueProviderService(params workersvc.Params) {
	params.CustodyHoldLimit = defaultCustodyLimit()
	s := workersvc.New(f.h.q, f.h.box, params)
	s.SetTxBeginner(f.pool)
	s.SetForges(f.h.svc)
	f.h.wsvc = s
}

func TestIssueProviderOpaqueAndSpecificRefusalsLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newRunStartFixture(ctx, t)
	f.setIssueProviderService(workersvc.Params{ProviderAllowedBaseURLs: []string{effProviderBase}})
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
	assertRefusal(`,"credential_override":{"mode":"default"}`, "credential_override_provider_source", http.StatusConflict)
	cliMustExec(t, f.pool, `UPDATE model_providers SET retired_at=now() WHERE id=$1`, chosen)
	assertRefusal("", "provider_source_unusable", http.StatusConflict)
	if rows := f.runRows(ctx, t, repo); len(rows) != 0 {
		t.Fatalf("refusals inserted %d runs", len(rows))
	}
}

func (f *runStartFixture) assertIssueProviderRefusal(t *testing.T, repo uuid.UUID, res *httptest.ResponseRecorder, reason, detail string) {
	t.Helper()
	got := decodeErrBody(t, res.Body.Bytes())
	gotDetail, hasDetail := got["detail"]
	if res.Code != http.StatusConflict || got["reason"] != reason ||
		hasDetail != (detail != "") || hasDetail && gotDetail != detail {
		t.Errorf("create = %d %s, want 409 reason %q, detail %q", res.Code, res.Body.String(), reason, detail)
	}
	var runs int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM runs WHERE repo_id=$1`, repo).Scan(&runs); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if runs != 0 {
		t.Errorf("refusal inserted %d runs", runs)
	}
}

func TestIssueCreateRefusesVisibleOperatorProvidersLiveDB(t *testing.T) {
	ctx := t.Context()
	f := newRunStartFixture(ctx, t)
	s := newSharedFx(t, false)
	token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
	for _, tc := range []struct {
		engine string
		base   string
		body   string
	}{
		{"claude", s.base, s.operatorBody("claude-org-"+uuid.NewString()[:8], "bearer")},
		{"codex", s.codexURL(), codexOperatorBody(s, "codex-org-"+uuid.NewString()[:8])},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			rec := s.adminDo(t, http.MethodPost, adminProvidersPath, tc.body)
			if rec.Code != http.StatusCreated {
				t.Fatalf("admin create %s operator provider = %d %s", tc.engine, rec.Code, rec.Body.String())
			}
			def := s.adoptOperator(t, rec)
			s.mustPutOrgKey(t, def.ID, orgKeyFixture())
			if rec := s.adminDo(t, http.MethodPut, grantsPath(def.ID, f.owner.String()), ""); rec.Code != http.StatusNoContent {
				t.Fatalf("grant to run owner = %d %s, want 204", rec.Code, rec.Body.String())
			}
			for _, a := range []struct {
				name string
				urls []string
			}{
				{"allowlisted", []string{tc.base}},
				{"empty_allowlist", nil},
			} {
				t.Run(a.name, func(t *testing.T) {
					f.setIssueProviderService(workersvc.Params{
						ProviderAllowedBaseURLs: a.urls, ProviderAllowLoopback: true,
					})
					repo, path := f.seedIssue(t.Context(), t, 7)
					res := bearerReqBody(f.router, http.MethodPost, path, token,
						fmt.Sprintf(`{"issue_iid":7,"provider":%q,"harness":%q}`, def.ID, tc.engine))
					f.assertIssueProviderRefusal(t, repo, res, "provider_mode_unsupported", "")
				})
			}
		})
	}
}

func TestIssueCreateRefusesUnusableNamedProviderLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allow   []string
		keyless bool
		detail  string
	}{
		{"keyless", []string{effProviderBase}, true, "key_missing"},
		{"disallowed_url", []string{"https://other.example.com/anthropic"}, false, "base_url_not_allowed"},
		{"empty_allowlist", nil, false, "base_url_not_allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newRunStartFixture(ctx, t)
			f.setIssueProviderService(workersvc.Params{ProviderAllowedBaseURLs: tc.allow})
			seedProvider := f.seedRunChoiceProvider
			if tc.keyless {
				seedProvider = f.seedRunChoiceProviderDefinition
			}
			chosen := seedProvider(t, "selected-gateway")
			token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
			repo, path := f.seedIssue(ctx, t, 7)
			res := bearerReqBody(f.router, http.MethodPost, path, token,
				fmt.Sprintf(`{"issue_iid":7,"provider":%q}`, chosen.String()))
			f.assertIssueProviderRefusal(t, repo, res, "provider_source_unusable", tc.detail)
		})
	}
}

func TestIssueCreateRefusesProviderConflictingWithFreshHarnessLabelLiveDB(t *testing.T) {
	ctx := t.Context()
	f := newRunStartFixture(ctx, t, "harness::codex")
	f.setIssueProviderService(workersvc.Params{ProviderAllowedBaseURLs: []string{effProviderBase}})
	chosen := f.seedRunChoiceProvider(t, "claude-gateway")
	token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
	repo, path := f.seedIssue(ctx, t, 7)
	// The board cache still agrees with the provider. The fresh forge issue must win.
	cliMustExec(t, f.pool, `UPDATE issues SET labels='["uzi","harness::claude"]'::jsonb WHERE repo_id=$1 AND forge_issue_iid=7`, repo)

	res := bearerReqBody(f.router, http.MethodPost, path, token,
		fmt.Sprintf(`{"issue_iid":7,"provider":%q}`, chosen.String()))
	f.assertIssueProviderRefusal(t, repo, res, "harness_label_conflict", "")
	if f.issueReads.Load() == 0 {
		t.Error("create did not read the fresh forge issue")
	}
}

func TestNamedProviderFreezeAdminRetirementWinsLiveDB(t *testing.T) {
	ctx := t.Context()
	f := newRunStartFixture(ctx, t)
	s := newSharedFx(t, true)
	cliMustExec(t, f.pool, `UPDATE users SET vault_mode='unprotected' WHERE id=$1`, f.owner)
	recipient := providerFixture{router: s.f.router, jwt: cliMintJWT(t, f.pool, f.owner)}
	recipient.putKeyFor(t, s.shared.ID, testProviderKey)

	retireCalls := 0
	f.setIssueProviderService(workersvc.Params{
		ProviderAllowedBaseURLs: []string{s.base},
		ProviderAllowLoopback:   true,
		BeforeNamedProviderLock: func(context.Context) {
			retireCalls++
			// The separate admin request must not inherit the issue router's route context.
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			router := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				s.f.router.ServeHTTP(w, r.WithContext(ctx))
			})
			rec := cookieReq(t, router, http.MethodPost, adminProvidersPath+"/"+s.shared.ID+"/retire", s.admin.jwt, "")
			if rec.Code != http.StatusOK || !decodeAdminProvider(t, rec).Retired {
				t.Fatalf("competing retirement = %d %s, want 200 with retired provider", rec.Code, rec.Body.String())
			}
		},
	})
	token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
	repo, path := f.seedIssue(ctx, t, 7)
	res := bearerReqBody(f.router, http.MethodPost, path, token,
		fmt.Sprintf(`{"issue_iid":7,"provider":%q}`, s.shared.ID))
	f.assertIssueProviderRefusal(t, repo, res, "provider_source_unusable", "retired")
	if retireCalls != 1 {
		t.Errorf("retirement hook ran %d times, want 1", retireCalls)
	}
}
