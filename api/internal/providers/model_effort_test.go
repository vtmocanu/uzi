package providers

import (
	"encoding/json"
	"strings"
	"testing"
)

const effortRefusalMsg = "effort for haiku must be one of low, medium, high, xhigh, max or off"

func decodeModelMap(t *testing.T, raw string) ModelMap {
	t.Helper()
	var m ModelMap
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

func TestModelEntryEffortDecode(t *testing.T) {
	for _, level := range []string{"low", "medium", "high", "xhigh", "max", "off"} {
		t.Run("accepts "+level, func(t *testing.T) {
			m := decodeModelMap(t, `{"haiku":{"model":"gw-h","effort":"`+level+`"}}`)
			if err := ValidateModelMap(m); err != nil {
				t.Fatalf("refused: %v", err)
			}
			if m["haiku"].Effort != level {
				t.Fatalf("effort = %q", m["haiku"].Effort)
			}
			out, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if want := `{"haiku":{"model":"gw-h","effort":"` + level + `"}}`; string(out) != want {
				t.Fatalf("marshal = %s, want %s", out, want)
			}
		})
	}
	for name, raw := range map[string]string{
		"empty string":   `{"haiku":{"model":"gw-h","effort":""}}`,
		"null":           `{"haiku":{"model":"gw-h","effort":null}}`,
		"number":         `{"haiku":{"model":"gw-h","effort":3}}`,
		"bool":           `{"haiku":{"model":"gw-h","effort":true}}`,
		"object":         `{"haiku":{"model":"gw-h","effort":{}}}`,
		"array":          `{"haiku":{"model":"gw-h","effort":["low"]}}`,
		"unknown string": `{"haiku":{"model":"gw-h","effort":"ultra"}}`,
		"wrong case":     `{"haiku":{"model":"gw-h","effort":"High"}}`,
		"padded":         `{"haiku":{"model":"gw-h","effort":" low"}}`,
		"runtime value":  `{"haiku":{"model":"gw-h","effort":"runtime"}}`,
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			m := decodeModelMap(t, raw)
			err := ValidateModelMap(m)
			if err == nil || err.Error() != effortRefusalMsg {
				t.Fatalf("err = %v, want %q", err, effortRefusalMsg)
			}
			if err := ValidateModelMapForEngine(EngineClaude, m); err == nil {
				t.Fatal("engine validator accepted it")
			}
		})
	}
	t.Run("refuses a hand-built bad level", func(t *testing.T) {
		err := ValidateModelMap(ModelMap{"haiku": {Model: "gw-h", Effort: "bogus"}})
		if err == nil || err.Error() != effortRefusalMsg {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("unknown entry field still fails the decode", func(t *testing.T) {
		var m ModelMap
		if err := json.Unmarshal([]byte(`{"haiku":{"model":"gw-h","bogus":1}}`), &m); err == nil {
			t.Fatal("accepted an unknown entry field")
		}
	})
	t.Run("a null entry decodes to the zero entry and is refused", func(t *testing.T) {
		m := decodeModelMap(t, `{"haiku":null}`)
		if err := ValidateModelMap(m); err == nil {
			t.Fatal("accepted a null entry")
		}
	})
}

func TestModelEntryAbsentEffortUnchanged(t *testing.T) {
	const raw = `{"haiku":{"model":"gw-h","context_window":200000},"sonnet":{"model":"gw-s"}}`
	m := decodeModelMap(t, raw)
	if err := ValidateModelMap(m); err != nil {
		t.Fatal(err)
	}
	if m["haiku"].Effort != "" || m["sonnet"].Effort != "" {
		t.Fatalf("absent effort decoded non-empty: %+v", m)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != raw {
		t.Fatalf("marshal = %s, want byte-identical %s", out, raw)
	}
	// An entry decoded into a reused map slot must not carry the previous effort.
	slot := ModelMap{"haiku": {Model: "old", Effort: "high"}}
	if err := json.Unmarshal([]byte(`{"haiku":{"model":"new"}}`), &slot); err != nil {
		t.Fatal(err)
	}
	if slot["haiku"].Effort != "" {
		t.Fatalf("effort leaked across decodes: %q", slot["haiku"].Effort)
	}
}

func TestModelMapSameModelEffortOffAgreement(t *testing.T) {
	two := func(a, b ModelEntry) ModelMap { return ModelMap{"haiku": a, "sonnet": b} }
	cases := []struct {
		name string
		m    ModelMap
		bad  bool
	}{
		{"both off", two(ModelEntry{Model: "gw", Effort: "off"}, ModelEntry{Model: "gw", Effort: "off"}), false},
		{"neither off, absent", two(ModelEntry{Model: "gw"}, ModelEntry{Model: "gw"}), false},
		{"neither off, level and absent", two(ModelEntry{Model: "gw", Effort: "high"}, ModelEntry{Model: "gw"}), false},
		{"off vs absent", two(ModelEntry{Model: "gw", Effort: "off"}, ModelEntry{Model: "gw"}), true},
		{"off vs level", two(ModelEntry{Model: "gw", Effort: "off"}, ModelEntry{Model: "gw", Effort: "low"}), true},
		{"off vs absent, case variant", two(ModelEntry{Model: "GW-Model", Effort: "off"}, ModelEntry{Model: "gw-model"}), true},
		{"both off, case variant", two(ModelEntry{Model: "GW-Model", Effort: "off"}, ModelEntry{Model: "gw-MODEL", Effort: "off"}), false},
		{"different models", two(ModelEntry{Model: "gw-a", Effort: "off"}, ModelEntry{Model: "gw-b"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateModelMap(tc.m)
			if !tc.bad {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted a disagreeing pair")
			}
			if !strings.Contains(err.Error(), "haiku") || !strings.Contains(err.Error(), "sonnet") {
				t.Fatalf("message must name both keys: %v", err)
			}
		})
	}
	t.Run("codex applies the same rule", func(t *testing.T) {
		m := ModelMap{"default": {Model: "gw/Custom", Effort: "off"}, "gpt-6-sol": {Model: "gw/custom"}}
		err := ValidateModelMapForEngine(EngineCodex, m)
		if err == nil || !strings.Contains(err.Error(), "default") || !strings.Contains(err.Error(), "gpt-6-sol") {
			t.Fatalf("err = %v", err)
		}
		m["gpt-6-sol"] = ModelEntry{Model: "gw/custom", Effort: "off"}
		if err := ValidateModelMapForEngine(EngineCodex, m); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCodexBuiltinOffRefusal(t *testing.T) {
	const want = `effort off is not supported for gateway model "gpt-6-astra": the Codex runtime applies its own default effort to built-in model "gpt-6-astra"`
	t.Run("codex refuses off on a built-in name", func(t *testing.T) {
		err := ValidateModelMapForEngine(EngineCodex, ModelMap{"default": {Model: "gpt-6-astra", Effort: "off"}})
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
	})
	t.Run("codex refuses a namespaced or cased built-in name and names the slug", func(t *testing.T) {
		for model, slug := range map[string]string{
			"corp/gpt-6-astra": "gpt-6-astra",
			"Corp/GPT-6-Astra": "gpt-6-astra",
			"gpt-5.5-mini":     "gpt-5.5",
			"openai/gpt-5.5":   "gpt-5.5",
		} {
			err := ValidateModelMapForEngine(EngineCodex, ModelMap{"default": {Model: model, Effort: "off"}})
			want := `effort off is not supported for gateway model "` + model + `": the Codex runtime applies its own default effort to built-in model "` + slug + `"`
			if err == nil || err.Error() != want {
				t.Fatalf("%s: err = %v, want %q", model, err, want)
			}
		}
	})
	t.Run("codex accepts a level on a built-in name", func(t *testing.T) {
		if err := ValidateModelMapForEngine(EngineCodex, ModelMap{"default": {Model: "gpt-6-astra", Effort: "high"}}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("codex accepts off on a custom name", func(t *testing.T) {
		for _, model := range []string{"gw-model-a", "custom-model", "corp/gpt-6", "gpt-6"} {
			if err := ValidateModelMapForEngine(EngineCodex, ModelMap{"default": {Model: model, Effort: "off"}}); err != nil {
				t.Fatalf("%s: %v", model, err)
			}
		}
	})
	t.Run("claude never applies the codex rule", func(t *testing.T) {
		if err := ValidateModelMap(ModelMap{"haiku": {Model: "gpt-6-astra", Effort: "off"}}); err != nil {
			t.Fatal(err)
		}
		if err := ValidateProfile(EngineClaude, ProtocolAnth, AuthBearer, ModelMap{"haiku": {Model: "gpt-6-astra", Effort: "off"}}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("ValidateProfile reaches the codex rule", func(t *testing.T) {
		err := ValidateProfile(EngineCodex, ProtocolResponses, AuthBearer, ModelMap{"default": {Model: "gpt-6-astra", Effort: "off"}})
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v", err)
		}
	})
}
