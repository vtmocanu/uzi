package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// The schema Down guards and the documented pre-rollback check (docs/providers.md) read a reviewer pin's
// frozen key mode from evals.grade_config at the top level (the lead pin) and inside cross_binding.
// These tests pin the JSON the service writes there, so a rename of the key or a change to how the
// embedded lead pin is flattened cannot silently blind the rollback guards.

func TestFrozenGradeConfigPinJSONShape(t *testing.T) {
	t.Run("operator pins sit where the guards read them", pinJSONShapeOperator)
	t.Run("a legacy pin reads as user_key", pinJSONShapeLegacy)
}

func pinJSONShapeOperator(t *testing.T) {
	provider, crossProvider := uuid.New(), uuid.New()
	custody, crossCustody := uuid.New(), uuid.New()
	rev, crossRev := int64(4), int64(7)
	cfg := frozenGradeConfig{
		GradingConsent: GradingConsent{
			LeadReviewer:  ReviewerRequest{Harness: "claude", Model: "sonnet", ProviderID: &provider},
			CrossReviewer: &ReviewerRequest{Harness: "claude", Model: "haiku", ProviderID: &crossProvider},
			RubricVersion: 1,
		},
		frozenReviewerBinding: frozenReviewerBinding{
			ProviderKeySecretID: &custody, ProviderKeyRev: &rev, ProviderKeyMode: "operator_key",
		},
		CrossBinding: &frozenReviewerBinding{
			ProviderKeySecretID: &crossCustody, ProviderKeyRev: &crossRev, ProviderKeyMode: "operator_key",
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	if mode, _ := got["provider_key_mode"].(string); mode != "operator_key" {
		t.Errorf("top-level provider_key_mode = %v, want operator_key (the lead pin, flattened beside lead_reviewer): %s", got["provider_key_mode"], raw)
	}
	cross, ok := got["cross_binding"].(map[string]any)
	if !ok {
		t.Fatalf("cross_binding = %v, want an object: %s", got["cross_binding"], raw)
	}
	if mode, _ := cross["provider_key_mode"].(string); mode != "operator_key" {
		t.Errorf("cross_binding.provider_key_mode = %v, want operator_key: %s", cross["provider_key_mode"], raw)
	}
	// The request objects carry no pin: a guard that read lead_reviewer would be reading the wrong place.
	for _, key := range []string{"lead_reviewer", "cross_reviewer"} {
		req, ok := got[key].(map[string]any)
		if !ok {
			t.Fatalf("%s = %v, want an object: %s", key, got[key], raw)
		}
		if _, present := req["provider_key_mode"]; present {
			t.Errorf("%s carries provider_key_mode; only the pins do: %s", key, raw)
		}
	}

	// It survives the round trip the grade admission reads it back through.
	var back frozenGradeConfig
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.keyMode() != "operator_key" || back.CrossBinding == nil || back.CrossBinding.keyMode() != "operator_key" {
		t.Errorf("round trip lost the modes: lead %q, cross %+v", back.keyMode(), back.CrossBinding)
	}
}

func pinJSONShapeLegacy(t *testing.T) {
	if got := (frozenReviewerBinding{}).keyMode(); got != "user_key" {
		t.Errorf("an empty mode reads as %q, want user_key", got)
	}

	// A pin frozen before the organization mode existed has no provider_key_mode key at all.
	legacy := `{"vendor_secret_id":"` + uuid.NewString() + `","vendor_auth_mode":"oauth","vendor_enablement_rev":0,` +
		`"provider_key_secret_id":"` + uuid.NewString() + `","provider_key_rev":2}`
	var pin frozenReviewerBinding
	if err := json.Unmarshal([]byte(legacy), &pin); err != nil {
		t.Fatal(err)
	}
	if got := pin.keyMode(); got != "user_key" {
		t.Errorf("a legacy pin reads as %q, want user_key", got)
	}
	if pin.ProviderKeyMode != "" {
		t.Errorf("unmarshalling a legacy pin invented ProviderKeyMode %q", pin.ProviderKeyMode)
	}

	// An unset mode is not written, so a legacy pin round-trips with its stored shape. New per-user pins do not
	// take this path: freezeReviewer sets user_key on them (operator_provider_grade_livedb_test.go, wantPin).
	raw, err := json.Marshal(pin)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if _, present := out["provider_key_mode"]; present {
		t.Errorf("a pin without a mode wrote provider_key_mode: %s", raw)
	}

	for _, explicit := range []string{"user_key", "operator_key"} {
		if got := (frozenReviewerBinding{ProviderKeyMode: explicit}).keyMode(); got != explicit {
			t.Errorf("an explicit %q reads as %q", explicit, got)
		}
	}
}

// TestValidateFrozenReviewerRefusesUnadmittedModes: a provider pin whose frozen mode the reviewer path
// does not admit (neither user_key nor operator_key) is refused as a binding error before any query runs, so
// its key id never reaches a lookup. The nil queries handle proves no statement is issued on the way to the
// refusal: a regression that routes an unknown mode into a provider arm would dereference it, and the recover
// turns that into a named failure; one that merely stops refusing fails the ErrCredentialBinding check. A
// random mode sits beside the named one so that a deny-list of two literals cannot pass.
func TestValidateFrozenReviewerRefusesUnadmittedModes(t *testing.T) {
	provider, custody := uuid.New(), uuid.New()
	revision, keyRev := int32(1), int64(3)
	reviewer := ReviewerRequest{Harness: "claude", Model: "sonnet", ProviderID: &provider}
	for _, tc := range []struct{ name, mode string }{
		{"a named mode", "service_key"},
		{"a random mode", uuid.NewString()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("a %q reviewer pin reached a query (panic on the nil queries handle: %v), want ErrCredentialBinding before any query", tc.mode, r)
				}
			}()
			pin := frozenReviewerBinding{ProviderKeySecretID: &custody, ProviderKeyRev: &keyRev, ProviderKeyMode: tc.mode}
			err := (&Service{}).validateFrozenReviewer(context.Background(), nil, uuid.New(), reviewer, &revision, pin)
			if !errors.Is(err, ErrCredentialBinding) {
				t.Errorf("a %q reviewer pin: err = %v, want ErrCredentialBinding", tc.mode, err)
			}
		})
	}
}
