package workersvc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestScheduleProviderSelectionLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.addProvider(`{"haiku":{"model":"gateway-small"}}`, false)
	fx.template(effLeadName, "haiku", "")
	fx.template("unmapped-scheduled-agent", "opus", "")
	ctx := fx.env.ctx
	tx, err := fx.env.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	row, err := q.GetVisibleProviderForUse(ctx, store.GetVisibleProviderForUseParams{ID: fx.provider, UserID: fx.userID})
	if err != nil {
		t.Fatal(err)
	}

	// Only the supplied transaction has a query surface.
	svc := New(nil, fx.env.box, fx.svc.p)
	resolve := func(capture *issueinput.Capture, override bool, model *string) (ScheduleProviderSelection, error) {
		return svc.ResolveScheduleProviderOn(ctx, q, fx.userID, strings.ToUpper(row.Name), nil, capture, 42, fx.iid, false, model, override)
	}
	if _, err := resolve(nil, false, nil); !errors.Is(err, ErrProviderModelUnmapped) {
		t.Fatalf("unmapped allocated subagent: %v", err)
	}
	chosen, err := resolve(nil, true, nil)
	if err != nil || chosen.ID() != fx.provider || chosen.Engine() != HarnessClaude || chosen.Name() != row.Name || chosen.VendorOnly() {
		t.Fatalf("overridden subagent inherits the allocated lead model: %+v, %v", chosen, err)
	}
	codexModel := "gpt-6-astra"
	if _, err := resolve(nil, true, &codexModel); err != nil {
		t.Fatalf("Claude schedule falls back from an incompatible schedule model to its lead template: %v", err)
	}
	capture := &issueinput.Capture{ProjectID: 42, Issue: forge.Issue{IID: fx.iid, Labels: []string{"harness::codex"}}}
	if _, err := resolve(capture, true, nil); !errors.Is(err, ErrHarnessLabelConflict) {
		t.Fatalf("named provider and label conflict: %v", err)
	}
	if _, err := svc.ResolveScheduleProviderOn(ctx, q, fx.userID, fx.provider.String(), nil, nil, 0, 0, true, nil, true); !errors.Is(err, ErrIssueProviderTokenConflict) {
		t.Fatalf("named provider and vendor override conflict: %v", err)
	}
	vendor, err := svc.ResolveScheduleProviderOn(ctx, nil, fx.userID, "none", nil, capture, 42, fx.iid, true, nil, false)
	if err != nil || !vendor.VendorOnly() || vendor.ID() != uuid.Nil || vendor.Engine() != "" {
		t.Fatalf("vendor-only selection: %+v, %v", vendor, err)
	}
}

type scheduleLabelForge struct{ originDriftForge }

func (*scheduleLabelForge) GetIssue(_ context.Context, _ int64, iid int64) (forge.Issue, error) {
	return forge.Issue{IID: iid, Labels: []string{"harness::codex"}}, nil
}

func TestScheduleProviderPickerLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.addProvider(pvDefaultMap, false)
	fx.template("unmapped-picker-agent", "fable", "")
	fx.iid++
	seedEligibleIssue(t, fx.env, fx.repoID, fx.iid)
	ctx := fx.env.ctx
	value, model := fx.provider.String(), "haiku"

	fx.svc.SetForges(nil)
	if _, err := fx.svc.PreviewScheduleProviders(ctx, uuid.New(), fx.repoID, 0, nil, &value, &model, false, true); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("foreign sweep repo: %v", err)
	}
	out, err := fx.svc.PreviewScheduleProviders(ctx, fx.userID, fx.repoID, 0, nil, &value, &model, false, false)
	if err != nil || out.Selected != nil || len(out.Candidates) != 0 || !errors.Is(out.Refusal, ErrProviderModelUnmapped) {
		t.Fatalf("sweep picker checks subagent pins: %+v, %v", out, err)
	}
	out, err = fx.svc.PreviewScheduleProviders(ctx, fx.userID, fx.repoID, 0, nil, &value, &model, false, true)
	if err != nil || out.Selected == nil || out.Selected.ID != fx.provider || len(out.Candidates) != 1 || out.Refusal != nil {
		t.Fatalf("sweep picker with subagent override: %+v, %v", out, err)
	}
	fx.svc.SetForges(originDriftForges{f: &scheduleLabelForge{}})
	out, err = fx.svc.PreviewScheduleProviders(ctx, fx.userID, fx.repoID, fx.iid, nil, &value, &model, false, true)
	if err != nil || out.Selected != nil || len(out.Candidates) != 0 || !errors.Is(out.Refusal, ErrHarnessLabelConflict) {
		t.Fatalf("fixed issue picker uses fresh forge labels: %+v, %v", out, err)
	}
	vendor := "none"
	out, err = fx.svc.PreviewScheduleProviders(ctx, fx.userID, fx.repoID, fx.iid, nil, &vendor, &model, false, true)
	if err != nil || !out.VendorOnly || out.Refusal != nil || out.VendorHarness.Explicit == nil ||
		*out.VendorHarness.Explicit != HarnessCodex || !out.VendorHarness.LabelSelected {
		t.Fatalf("vendor-only prediction ignored the fresh label: %+v, %v", out, err)
	}
	claude := HarnessClaude
	out, err = fx.svc.PreviewScheduleProviders(ctx, fx.userID, fx.repoID, fx.iid, &claude, &vendor, &model, false, true)
	if err != nil || !errors.Is(out.Refusal, ErrHarnessLabelConflict) {
		t.Fatalf("vendor-only prediction ignored the label/pin conflict: %+v, %v", out, err)
	}
}

func TestScheduleProviderPreviewAllowsUncachedIssueLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.addProvider(pvDefaultMap, false)
	// Schedules may refer to a positive issue IID before the first sync.
	iid := fx.iid + 1
	named := fx.provider.String()
	out, err := fx.svc.PreviewScheduleProviders(fx.env.ctx, fx.userID, fx.repoID, iid, nil, &named, nil, false, false)
	if err != nil || out.Refusal != nil || out.Selected == nil || out.Selected.ID != fx.provider ||
		len(out.Candidates) != 1 || out.Candidates[0].ID != fx.provider {
		t.Fatalf("uncached schedule issue should retain provider eligibility: %+v, %v", out, err)
	}
	if _, err := fx.svc.PreviewIssueProviders(fx.env.ctx, fx.userID, fx.repoID, iid, nil, &named, nil, false); !errors.Is(err, ErrIssueNotFound) {
		t.Fatalf("manual start preview for an uncached issue: %v", err)
	}
}

func TestManualVendorPreviewDoesNotApplyScheduleLabelsLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.iid++
	seedEligibleIssue(t, fx.env, fx.repoID, fx.iid)
	fx.svc.SetForges(originDriftForges{f: &scheduleLabelForge{}})
	vendor, claude := "none", HarnessClaude
	out, err := fx.svc.PreviewIssueProviders(fx.env.ctx, fx.userID, fx.repoID, fx.iid, &claude, &vendor, nil, false)
	if err != nil || !out.VendorOnly || out.Refusal != nil || out.VendorHarness.Explicit != nil {
		t.Fatalf("manual vendor-only preview applied schedule label rules: %+v, %v", out, err)
	}
}

func TestVendorScheduleCredentialsLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.addProvider(pvDefaultMap, true)
	fx.anthropic()
	ctx, q := fx.env.ctx, fx.env.q
	claude := HarnessClaude
	if got, err := fx.svc.ResolveVendorHarnessForUserOn(ctx, q, fx.userID, &claude); err != nil || got != claude {
		t.Fatalf("vendor harness with an account provider: %q, %v", got, err)
	}
	override, err := fx.svc.ResolveVendorScheduleCredentialOverrideOn(ctx, q, fx.userID, runkind.Issue, string(claude), CredentialOverrideModePinned, &fx.token)
	if err != nil || override == nil || override.SecretID == nil || *override.SecretID != fx.token {
		t.Fatalf("vendor pin with an account provider: %+v, %v", override, err)
	}
	if err := fx.svc.CheckStoredScheduleCredentialOverride(ctx, fx.userID, override, false); !errors.Is(err, ErrCredentialOverrideProviderSource) {
		t.Fatalf("inherited provider conflicts with vendor pin: %v", err)
	}
	if err := fx.svc.CheckStoredScheduleCredentialOverride(ctx, fx.userID, override, true); err != nil {
		t.Fatalf("vendor-only pin: %v", err)
	}
	fx.env.exec(`UPDATE user_secrets SET disabled_at = now(), is_default = false WHERE id = $1`, fx.token)
	if err := fx.svc.CheckStoredScheduleCredentialOverride(ctx, fx.userID, override, true); !errors.Is(err, ErrCredentialDisabled) {
		t.Fatalf("disabled vendor-only pin: %v", err)
	}
	if err := fx.svc.ScheduleCredentialDisabledForChoice(ctx, fx.userID, nil, &claude, true); !errors.Is(err, ErrHarnessCredentialDisabled) {
		t.Fatalf("disabled vendor-only harness: %v", err)
	}
}
