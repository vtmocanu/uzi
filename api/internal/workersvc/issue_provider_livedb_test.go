package workersvc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestVendorOnlyProviderKeywordVariants(t *testing.T) {
	for _, value := range []string{"none", " None ", "NONE", "\tnone\n"} {
		choice, err := resolveIssueProviderChoiceOn(t.Context(), nil, uuid.Nil, value, nil, nil, 0, 0, false)
		if err != nil || !choice.vendorOnly() {
			t.Errorf("provider %q = %+v, %v; want vendor-only", value, choice, err)
		}
	}
}

func TestExplicitIssueProviderBindingLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.addProvider(pvDefaultMap, false)
	q, ctx := fx.env.q, fx.env.ctx
	row, err := q.GetVisibleProviderForUse(ctx, store.GetVisibleProviderForUseParams{ID: fx.provider, UserID: fx.userID})
	if err != nil {
		t.Fatal(err)
	}
	create := func(provider string, override *RawCredentialOverride) (store.Run, error) {
		t.Helper()
		fx.iid++
		seedEligibleIssue(t, fx.env, fx.repoID, fx.iid)
		return fx.svc.CreateRun(ctx, fx.userID, fx.repoID, fx.iid, "issue body", nil, nil, false, nil, nil, nil, override, nil, nil, &provider)
	}

	named, err := create("  "+strings.ToUpper(row.Name)+"  ", nil)
	if err != nil {
		t.Fatal(err)
	}
	named = mustRun(t, fx.env, named.ID)
	fx.wantBound(named, 1, fx.keyRev())
	if !named.ProviderChoice.Valid || named.ProviderChoice.String != "named" {
		t.Fatalf("named choice = %+v", named.ProviderChoice)
	}
	if _, err := create(fx.provider.String(), &RawCredentialOverride{Mode: CredentialOverrideModeAuto}); !errors.Is(err, ErrCredentialOverrideProviderSource) {
		t.Fatalf("named provider with vendor override: %v", err)
	}

	fx.svc.p.BeforeNamedProviderLock = func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		tx, err := fx.env.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := store.LockSecretMutation(ctx, tx, fx.userID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "UPDATE user_secrets SET disabled_at = now(), enablement_rev = enablement_rev + 1 WHERE id = $1", fx.key); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	before := fx.runCount()
	_, err = create(fx.provider.String(), nil)
	fx.svc.p.BeforeNamedProviderLock = nil
	if !isUnusable(err, SourceUnusableKeyDisabled) || fx.runCount() != before {
		t.Fatalf("disabled key at freeze: err=%v, runs=%d want %d", err, fx.runCount(), before)
	}
	if got := bindingOfRun(mustRun(t, fx.env, named.ID)); got != bindingOfRun(named) {
		t.Fatalf("committed binding changed to %+v", got)
	}

	fx.selectSource()
	fx.anthropic()
	vendor, err := create("none", &RawCredentialOverride{Mode: CredentialOverrideModeDefault})
	if err != nil {
		t.Fatal(err)
	}
	vendor = mustRun(t, fx.env, vendor.ID)
	if vendor.ModelProviderID.Valid || !vendor.ProviderChoice.Valid || vendor.ProviderChoice.String != "none" ||
		vendor.CredentialOverrideMode.String != CredentialOverrideModeDefault {
		t.Fatalf("vendor-only choice = %+v, provider = %+v, token mode = %+v",
			vendor.ProviderChoice, vendor.ModelProviderID, vendor.CredentialOverrideMode)
	}
}

func TestIssueProviderPreviewRejectsUnmappedAllocatedTemplateLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.addProvider(pvDefaultMap, false)
	fx.iid++
	seedEligibleIssue(t, fx.env, fx.repoID, fx.iid)
	preview := func() IssueProviderPreview {
		t.Helper()
		out, err := fx.svc.PreviewIssueProviders(fx.env.ctx, fx.userID, fx.repoID, fx.iid, nil, nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := preview(); len(out.Candidates) != 1 || out.Candidates[0].ID != fx.provider {
		t.Fatalf("before template: candidates = %+v", out.Candidates)
	}
	fx.template("unmapped-provider-preview", "fable", "")
	if out := preview(); len(out.Candidates) != 0 {
		t.Fatalf("unmapped template: candidates = %+v", out.Candidates)
	}
}

func TestNamedSharedCodexIssueProviderLiveDB(t *testing.T) {
	fx := newProvFix(t)
	ctx := fx.env.ctx
	q := fx.env.q
	name := "named-shared-" + uuid.NewString()
	provider, err := q.InsertSharedModelProvider(ctx, store.InsertSharedModelProviderParams{Name: name, Engine: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	err = q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: provider.ID, Revision: 1, Protocol: "openai_responses",
		BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(`{"default":{"model":"gateway"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	key, err := q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
		UserID: fx.userID, ProviderID: pgtype.UUID{Bytes: provider.ID, Valid: true},
		Label: name, Ciphertext: []byte("synthetic"), SealedWith: "master",
	})
	if err != nil {
		t.Fatal(err)
	}
	fx.provider, fx.key = provider.ID, key.ID
	t.Cleanup(func() {
		fx.env.exec(`DELETE FROM model_providers WHERE id=$1`, provider.ID)
	})
	private, err := q.InsertModelProvider(ctx, store.InsertModelProviderParams{OwnerUserID: fx.userID, Name: name, Engine: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: private.ID, Revision: 1, Protocol: "anthropic_messages",
		BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(pvDefaultMap),
	}); err != nil {
		t.Fatal(err)
	}
	create := func(choice string) (store.Run, error) {
		fx.iid++
		seedEligibleIssue(t, fx.env, fx.repoID, fx.iid)
		return fx.svc.CreateRun(ctx, fx.userID, fx.repoID, fx.iid, "shared codex issue", nil, nil, false, nil, nil, nil, nil, nil, nil, &choice)
	}
	if _, err := create(name); !errors.Is(err, ErrIssueProviderAmbiguous) || fx.runCount() != 0 {
		t.Fatalf("ambiguous create: %v, runs=%d", err, fx.runCount())
	}
	run, err := create(provider.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if run.Harness != "codex" || run.ProviderChoice.String != "named" || !run.ModelProviderKeySecretID.Valid || uuid.UUID(run.ModelProviderKeySecretID.Bytes) != key.ID {
		t.Fatalf("wrong shared Codex binding: harness=%s binding=%+v", run.Harness, bindingOfRun(run))
	}
}

func TestIssueProviderPreviewChecksFullAllocatedRosterLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.addProvider(pvDefaultMap, false)
	fx.iid++
	seedEligibleIssue(t, fx.env, fx.repoID, fx.iid)
	seed := func(start, end int) {
		fx.env.exec(`WITH made AS (
			INSERT INTO agent_templates(name,description,prompt_body,scope,user_id,model)
			SELECT 'provider-preview-bound-' || n, 'd', 'body', 'user', $1,'opus'
			FROM generate_series($2::integer,$3::integer) n RETURNING id
		) INSERT INTO agent_template_allocations(template_id,user_id,enabled)
		SELECT id,$1,true FROM made`, fx.userID, start, end)
	}
	choice := fx.provider.String()
	preview := func() IssueProviderPreview {
		t.Helper()
		out, err := fx.svc.PreviewIssueProviders(fx.env.ctx, fx.userID, fx.repoID, fx.iid, nil, &choice, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	seed(1, 300)
	if out := preview(); len(out.Candidates) != 1 || out.Selected == nil || out.Refusal != nil {
		t.Fatalf("mapped roster gave %+v", out)
	}
	fx.env.exec(`UPDATE agent_templates SET model='unmapped-model' WHERE scope='user' AND user_id=$1
		AND name='provider-preview-bound-300'`, fx.userID)
	if out := preview(); len(out.Candidates) != 0 || out.Selected != nil || !errors.Is(out.Refusal, ErrProviderModelUnmapped) {
		t.Fatalf("unmapped lead role in large roster gave %+v", out)
	}
}

func TestIssueProviderPreviewRosterStatementTimeoutLiveDB(t *testing.T) {
	fx := newProvFix(t)
	ctx := fx.env.ctx
	tx, err := fx.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "LOCK TABLE agent_templates IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	candidate := previewProviderMap{ID: uuid.New(), Models: providers.ModelMap{}}
	refusals, err := fx.svc.previewTemplateRefusals(ctx, fx.userID, []previewProviderMap{candidate})
	var pgErr *pgconn.PgError
	if refusals != nil || !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("blocked roster check = %v, %v; want PostgreSQL statement timeout and no result", refusals, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	refusals, err = fx.svc.previewTemplateRefusals(ctx, fx.userID, []previewProviderMap{candidate})
	if err != nil || len(refusals) != 0 {
		t.Fatalf("roster check after contention = %v, %v", refusals, err)
	}
}
