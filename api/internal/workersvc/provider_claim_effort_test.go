package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/operatorkey"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// Issue #5115: these tests drive the production assembleProviderBinding over fake stores serving a frozen
// revision's model_map column, so what they pin is what the claim actually ships to a worker.

// effortOperatorStore is the organization-funded claim read surface with a servable sealed key.
type effortOperatorStore struct {
	*fakeStore
	rev    store.GetOperatorBindingRevisionRow
	cust   store.GetOperatorProviderKeyIdentityRow
	sealed []byte
	opens  int
}

func (f *effortOperatorStore) GetOperatorBindingRevision(context.Context, store.GetOperatorBindingRevisionParams) (store.GetOperatorBindingRevisionRow, error) {
	return f.rev, nil
}
func (f *effortOperatorStore) GetOperatorProviderKeyIdentity(context.Context, uuid.UUID) (store.GetOperatorProviderKeyIdentityRow, error) {
	return f.cust, nil
}
func (f *effortOperatorStore) GetOperatorBindingGrant(context.Context, store.GetOperatorBindingGrantParams) (bool, error) {
	return true, nil
}
func (f *effortOperatorStore) GetOperatorProviderKeyForClaim(context.Context, store.GetOperatorProviderKeyForClaimParams) (store.GetOperatorProviderKeyForClaimRow, error) {
	f.opens++
	return store.GetOperatorProviderKeyForClaimRow{Ciphertext: f.sealed}, nil
}

const (
	effortArmUser     = "user key"
	effortArmOperator = "operator key"
)

// assembleEffortBinding runs assembleProviderBinding for a run of the given engine and key arm whose frozen
// revision carries modelMap, on a worker that advertises provider_model_effort_v1, and reports how many times
// the key material was opened.
func assembleEffortBinding(t *testing.T, engine, arm, modelMap string) (*ClaimProviderBinding, int, error) {
	t.Helper()
	return assembleEffortBindingFor(t, engine, arm, modelMap, true)
}

// assembleEffortBindingFor is assembleEffortBinding on a worker that advertises provider_model_effort_v1 only
// when withEffortCap (every other provider capability the lane needs is always advertised).
func assembleEffortBindingFor(t *testing.T, engine, arm, modelMap string, withEffortCap bool) (*ClaimProviderBinding, int, error) {
	t.Helper()
	run := providerBoundRow(runkind.Issue)
	run.Harness = engine
	protocol, caps := providers.ProtocolAnth, []string{capability.ClaudeProviderV1}
	if engine == harnessCodex {
		protocol = providers.ProtocolResponses
		caps = []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4}
	}
	if withEffortCap {
		caps = append(caps, capability.ProviderModelEffortV1)
	}
	pid := uuid.UUID(run.ModelProviderID.Bytes)
	box := newBox(t)
	params := Params{ProviderAllowedBaseURLs: []string{pvBase}}
	ctx := context.Background()
	plain := "provider-" + "fixture-key"
	switch arm {
	case effortArmUser:
		sealed, err := box.Seal([]byte(plain))
		if err != nil {
			t.Fatal(err)
		}
		f := &providerClaimMatrixStore{
			fakeStore: &fakeStore{},
			rev: store.GetModelProviderRevisionForOwnerRow{ProviderID: pid, Revision: 1, Engine: engine, Protocol: protocol,
				AuthStyle: "bearer", BaseUrl: pvBase, ModelMap: []byte(modelMap)},
			key: store.GetProviderBindingKeyByIDRow{Kind: providerKeyKind(engine), ProviderID: run.ModelProviderID, EnablementRev: 1},
			cipher: store.GetUserSecretCiphertextByIDRow{ID: uuid.UUID(run.ModelProviderKeySecretID.Bytes), UserID: run.UserID,
				Kind: providerKeyKind(engine), SealedWith: store.SealedWithMaster, Ciphertext: sealed},
		}
		s := &Service{q: f, box: box, p: params, vlt: vault.New(box, nil, func(context.Context, func(context.Context, vault.Store) error) error {
			return errors.New("unexpected vault transaction")
		})}
		pb, err := s.assembleProviderBinding(vault.WithStateReader(ctx, f), store.Worker{ProtocolCapabilities: caps}, run)
		return pb, f.opens, err
	case effortArmOperator:
		run.ModelProviderKeyMode = pgtype.Text{String: providerKeyModeOperator, Valid: true}
		if engine == harnessCodex {
			caps = withOperatorCap(caps)
		}
		sealed, err := operatorkey.Seal(box, pid, []byte(plain))
		if err != nil {
			t.Fatal(err)
		}
		f := &effortOperatorStore{
			fakeStore: &fakeStore{},
			rev: store.GetOperatorBindingRevisionRow{ProviderID: pid, Revision: 1, Engine: engine, Protocol: protocol,
				AuthStyle: "bearer", BaseUrl: pvBase, ModelMap: []byte(modelMap)},
			cust:   store.GetOperatorProviderKeyIdentityRow{ID: uuid.UUID(run.ModelProviderKeySecretID.Bytes), KeyRev: run.ModelProviderKeyRev.Int64},
			sealed: sealed,
		}
		s := &Service{q: f, box: box, p: params}
		pb, err := s.assembleProviderBinding(ctx, store.Worker{ProtocolCapabilities: caps}, run)
		return pb, f.opens, err
	}
	t.Fatalf("unknown arm %q", arm)
	return nil, 0, nil
}

// claimWireModelMap returns the `model_map` member of the claim JSON a worker receives for the binding.
func claimWireModelMap(t *testing.T, pb *ClaimProviderBinding) string {
	t.Helper()
	raw, err := json.Marshal(pb)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		ModelMap json.RawMessage `json:"model_map"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	return string(wire.ModelMap)
}

// A frozen revision's per-model effort reaches the claim byte for byte, and a map without effort is exactly
// the claim it always produced, on both key arms.
func TestAssembleProviderBindingCarriesEffortByteForByte(t *testing.T) {
	for _, arm := range []string{effortArmUser, effortArmOperator} {
		for name, tc := range map[string]struct{ engine, revision string }{
			"claude with levels and off": {providers.EngineClaude, `{"fable":{"model":"gw-f","effort":"max"},"haiku":{"model":"gw-h","context_window":200000,"effort":"off"},"opus":{"model":"gw-o","effort":"xhigh"},"sonnet":{"model":"gw-s"}}`},
			"claude without effort":      {providers.EngineClaude, `{"haiku":{"model":"gw-h","context_window":200000},"sonnet":{"model":"gw-s"}}`},
			"codex with off and level":   {providers.EngineCodex, `{"default":{"model":"gw-d","effort":"off"},"gpt-6-sol":{"model":"gw-x","effort":"low"}}`},
			"codex without effort":       {providers.EngineCodex, `{"default":{"model":"gw/gpt-6-astra"},"gpt-6-sol":{"model":"gw/gpt-6-sol"}}`},
		} {
			t.Run(arm+"/"+name, func(t *testing.T) {
				pb, opens, err := assembleEffortBinding(t, tc.engine, arm, tc.revision)
				if err != nil || pb == nil {
					t.Fatalf("binding=%v err=%v", pb, err)
				}
				if opens != 1 {
					t.Fatalf("key opens = %d, want 1", opens)
				}
				if got := claimWireModelMap(t, pb); got != tc.revision {
					t.Fatalf("claim model_map = %s\nwant            = %s", got, tc.revision)
				}
			})
		}
	}
}

// A frozen revision carrying a malformed effort fails closed as a stale binding: the earlier
// providers.ValidateProfile check of the claim refuses it (provider_binding_stale), so no binding is
// returned and the key is never opened.
func TestAssembleProviderBindingRefusesMalformedFrozenEffort(t *testing.T) {
	for _, arm := range []string{effortArmUser, effortArmOperator} {
		for _, revision := range []string{
			`{"haiku":{"model":"gw-h","effort":""}}`,
			`{"haiku":{"model":"gw-h","effort":null}}`,
			`{"haiku":{"model":"gw-h","effort":7}}`,
			`{"haiku":{"model":"gw-h","effort":"ultra"}}`,
		} {
			t.Run(arm+"/"+revision, func(t *testing.T) {
				pb, opens, err := assembleEffortBinding(t, providers.EngineClaude, arm, revision)
				if err == nil || pb != nil {
					t.Fatalf("binding=%v err=%v, want a refusal and no binding", pb, err)
				}
				if opens != 0 {
					t.Fatalf("key opens = %d, want 0", opens)
				}
				refusal, ok := isProviderClaimRefusal(err)
				if !ok || refusal.Reason != holdProviderBindingStale {
					t.Fatalf("err = %v, want a %s refusal", err, holdProviderBindingStale)
				}
			})
		}
	}
}

// A frozen revision carrying a per-model effort is refused with errProviderEffortCapabilityMissing when the
// claiming worker does not advertise provider_model_effort_v1, on both key arms and both engines, and the key is
// never opened. The same worker is shipped the effort-less revision of the same provider.
func TestAssembleProviderBindingRefusesEffortWithoutTheCapability(t *testing.T) {
	for _, arm := range []string{effortArmUser, effortArmOperator} {
		for name, tc := range map[string]struct{ engine, effort, plain string }{
			"claude level": {providers.EngineClaude, `{"haiku":{"model":"gw-h","effort":"high"},"sonnet":{"model":"gw-s"}}`, `{"haiku":{"model":"gw-h"},"sonnet":{"model":"gw-s"}}`},
			"claude off":   {providers.EngineClaude, `{"haiku":{"model":"gw-h","effort":"off"}}`, `{"haiku":{"model":"gw-h"}}`},
			"codex level":  {providers.EngineCodex, `{"default":{"model":"gw-d","effort":"low"}}`, `{"default":{"model":"gw-d"}}`},
			"codex off":    {providers.EngineCodex, `{"default":{"model":"gw-d","effort":"off"}}`, `{"default":{"model":"gw-d"}}`},
		} {
			t.Run(arm+"/"+name, func(t *testing.T) {
				pb, opens, err := assembleEffortBindingFor(t, tc.engine, arm, tc.effort, false)
				if !errors.Is(err, errProviderEffortCapabilityMissing) || pb != nil {
					t.Fatalf("binding=%v err=%v, want errProviderEffortCapabilityMissing and no binding", pb, err)
				}
				if opens != 0 {
					t.Fatalf("key opens = %d, want 0 (the refusal precedes the open)", opens)
				}
				pb, opens, err = assembleEffortBindingFor(t, tc.engine, arm, tc.plain, false)
				if err != nil || pb == nil || opens != 1 {
					t.Fatalf("effort-less revision on the same worker: binding=%v opens=%d err=%v, want a binding, 1 open", pb, opens, err)
				}
			})
		}
	}
}
