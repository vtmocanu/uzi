package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/producttoken"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// v1_jobs_operator_livedb_test.go is PRD #4540 M2 m5 (R12, D9) through the PRODUCTION /api/v1 router: a job
// created with a PRODUCT token spends the organization key of its owner's selected organization-funded
// definition while the owner is granted, and is refused, with no row, once the owner is ungranted. The
// product token only identifies the caller; the grant decides the spend. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh.

// sharedScopeZero is the selection scope of an admin-shared definition (the nil UUID).
const sharedScopeZero = "00000000-0000-0000-0000-000000000000"

// selectOperatorDefinition seeds an organization-funded definition at the allowlisted gateway with a key,
// and selects it as the user's Claude source WITHOUT granting the user. The returned custody id is the key
// row a bound job must freeze.
func (e *v1JobsEnv) selectOperatorDefinition(user uuid.UUID) (provider, custody uuid.UUID) {
	e.t.Helper()
	ctx := context.Background()
	p, err := e.h.q.InsertSharedOperatorModelProvider(ctx, store.InsertSharedOperatorModelProviderParams{Name: "org-" + uuid.NewString()[:8], Engine: "claude"})
	if err != nil {
		e.t.Fatalf("insert operator definition: %v", err)
	}
	if err := e.h.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "anthropic_messages", BaseUrl: v1ProviderBase, AuthStyle: "bearer", ModelMap: []byte(v1ProviderMap),
	}); err != nil {
		e.t.Fatalf("insert revision: %v", err)
	}
	k, err := e.h.q.InsertOperatorProviderKey(ctx, store.InsertOperatorProviderKeyParams{ProviderID: p.ID, Ciphertext: []byte("ct"), SetBy: uuid.New()})
	if err != nil {
		e.t.Fatalf("insert operator key: %v", err)
	}
	e.exec(`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = $3 WHERE id = $1`, user, p.ID, sharedScopeZero)
	// Registered after the user's cleanup, so it runs first: a selected definition cannot be deleted
	// (RESTRICT), and a job row references it.
	e.t.Cleanup(func() {
		_, _ = e.pool.Exec(ctx, `DELETE FROM runs WHERE user_id = $1 AND kind = 'job'`, user)
		if _, err := e.pool.Exec(ctx, `UPDATE users SET claude_provider_id = NULL, claude_provider_scope_id = NULL WHERE id = $1`, user); err != nil {
			e.t.Errorf("clear the Claude source in cleanup: %v", err)
		}
		if _, err := e.pool.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, p.ID); err != nil {
			e.t.Errorf("delete the operator definition in cleanup: %v", err)
		}
	})
	return p.ID, k.ID
}

// TestV1ProductTokenJobOrganizationKeyGrantLiveDB: a product-token job for a granted owner binds the
// organization key (operator key mode, the custody row frozen, no vendor credential); once the owner is
// ungranted the same call is refused with the typed 409 and leaves no run and no origin row; a re-grant
// restores it.
func TestV1ProductTokenJobOrganizationKeyGrantLiveDB(t *testing.T) {
	e := newV1JobsEnv(t, 0)
	owner, _ := e.user()
	provider, custody := e.selectOperatorDefinition(owner)
	product := e.product(owner, "research")
	tok := v1MintProductToken(t, e.h.q, owner, product, producttoken.Scopes, nil)
	grant := func() {
		e.exec(`INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, provider, owner)
	}

	grant()
	job := e.create(tok.token, v1MinimalJob)
	var gotProvider, gotCustody, anthropic pgtype.UUID
	var mode pgtype.Text
	if err := e.pool.QueryRow(context.Background(),
		`SELECT model_provider_id, model_provider_key_secret_id, model_provider_key_mode, anthropic_secret_id FROM runs WHERE id = $1`,
		job.ID).Scan(&gotProvider, &gotCustody, &mode, &anthropic); err != nil {
		t.Fatal(err)
	}
	if uuid.UUID(gotProvider.Bytes) != provider || uuid.UUID(gotCustody.Bytes) != custody || mode.String != "operator_key" || anthropic.Valid {
		t.Fatalf("job binding = provider %v custody %v mode %q vendor secret %v, want the organization key of %s (custody %s) and no vendor credential",
			gotProvider, gotCustody, mode.String, anthropic, provider, custody)
	}
	var originProduct uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT product_id FROM job_origins WHERE run_id = $1`, job.ID).Scan(&originProduct); err != nil || originProduct != product {
		t.Fatalf("job origin product = %v (%v), want %s: the call was not a product-token call", originProduct, err, product)
	}

	e.exec(`DELETE FROM model_provider_grants WHERE provider_id = $1 AND user_id = $2`, provider, owner)
	before := e.jobOriginCount(owner)
	r := e.call(http.MethodPost, "/api/v1/jobs", tok.token, v1MinimalJob)
	e.want(r, http.StatusConflict, "provider_source_unusable")
	if !strings.Contains(string(r.body), "the provider is not shared with you") {
		t.Fatalf("body = %s, want the not-granted cause (the provider is not shared with you)", r.body)
	}
	var runs int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM runs WHERE user_id = $1 AND kind = 'job'`, owner).Scan(&runs); err != nil || runs != 1 {
		t.Fatalf("job runs = %d (%v), want only the granted job", runs, err)
	}
	if n := e.jobOriginCount(owner); n != before {
		t.Fatalf("job origins = %d, want %d: a refused create left an origin", n, before)
	}

	grant()
	e.create(tok.token, v1MinimalJob)
}
