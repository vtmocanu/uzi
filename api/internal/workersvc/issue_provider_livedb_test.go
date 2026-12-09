package workersvc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/store"
)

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
