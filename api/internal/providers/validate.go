package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
)

// Bounds on user-supplied provider input (PRD #4320, untrusted input).
const (
	MinKeyLen          = 16
	MaxKeyLen          = 4096
	MaxModelMapEntries = 8
	MaxModelLen        = 256
	MinContextWindow   = 8192
	MaxContextWindow   = 10000000
)

// ModelAliases are the model-map keys a provider may define; HaikuAlias is required because the
// SDK's background calls use the small/fast slot.
var ModelAliases = []string{"opus", "sonnet", "haiku", "fable"}

// HaikuAlias is the mandatory model-map key.
const HaikuAlias = "haiku"

var modelNameRE = regexp.MustCompile(`^[A-Za-z0-9._:/@-]+$`)

// EffortOff is the effort value that sends no reasoning effort for a model-map entry (issue #5115). Every
// other valid value is a member of agenttmpl.EffortLevels.
const EffortOff = "off"

// ModelEntry is one mapped gateway model. ContextWindow is optional (tokens). Effort is optional: empty
// means the run's own effort applies; a level replaces only uzi's built-in default for that model (an explicit
// choice still wins); EffortOff sends none, whatever was requested.
//
// A present effort key must be a JSON string equal to a level or EffortOff. UnmarshalJSON never fails on
// a bad effort (the outer decoder would answer a generic message); it records the bad presence in
// effortInvalid and validateModelMap refuses it with a fixed message.
type ModelEntry struct {
	Model         string `json:"model"`
	ContextWindow *int   `json:"context_window,omitempty"`
	Effort        string `json:"effort,omitempty"`

	effortInvalid bool
}

// UnmarshalJSON decodes an entry, tracking whether an effort key was present and valid. Unknown fields
// are refused, as the strict request-body decoder did before this type owned its decoding.
func (e *ModelEntry) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil
	}
	var raw struct {
		Model         string          `json:"model"`
		ContextWindow *int            `json:"context_window"`
		Effort        json.RawMessage `json:"effort"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	*e = ModelEntry{Model: raw.Model, ContextWindow: raw.ContextWindow}
	// encoding/json matches keys case-insensitively, but the SQL presence test (fn_provider_effort_protocol_admits,
	// jsonpath $.*.effort) is case-sensitive. A key spelled differently from "effort" (e.g. "Effort") is therefore
	// an invalid effort, never a valid one: validation refuses it at write time and the claim path refuses the
	// stored map for every worker, so Go and SQL can never disagree into a claim/requeue loop.
	if effortKeyMisspelled(data) {
		e.effortInvalid = true
		return nil
	}
	if raw.Effort == nil {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw.Effort, &s); err != nil || !validEffort(s) {
		e.effortInvalid = true
		return nil
	}
	e.Effort = s
	return nil
}

// effortKeyMisspelled reports whether an entry object carries a key equal to "effort" case-insensitively but
// not byte-for-byte. data has already decoded as an object.
func effortKeyMisspelled(data []byte) bool {
	var keys map[string]json.RawMessage
	if json.Unmarshal(data, &keys) != nil {
		return false
	}
	for k := range keys {
		if k != "effort" && strings.EqualFold(k, "effort") {
			return true
		}
	}
	return false
}

// validEffort reports whether s is one of agenttmpl.EffortLevels or EffortOff.
func validEffort(s string) bool {
	return s == EffortOff || agenttmpl.IsEffortLevel(s)
}

func effortRefusal(key string) error {
	return fmt.Errorf("effort for %s must be one of %s or %s", key, strings.Join(agenttmpl.EffortLevels, ", "), EffortOff)
}

// ModelMap maps an engine-specific model key to its gateway model.
type ModelMap map[string]ModelEntry

// HasEffortLevel reports whether any entry sets a level (a member of agenttmpl.EffortLevels). An entry
// with effort off or with no effort does not count: only a level can replace uzi's built-in default.
func (m ModelMap) HasEffortLevel() bool {
	for _, e := range m {
		if agenttmpl.IsEffortLevel(e.Effort) {
			return true
		}
	}
	return false
}

// HasEffortKey reports whether any entry carries an effort key of any value: a level, off, or a malformed
// value the validator refuses (a null, an empty string, a non-string). It is the Go twin of the SQL
// presence test in fn_provider_effort_protocol_admits, which gates a provider-bound run on a worker advertising
// provider_model_effort_v1 whenever the pinned revision has one (issue #5115 D5); unlike HasEffortLevel it
// counts off and malformed values, so a stored map the write path would now refuse still fails closed. One
// deliberate exception: a key spelled differently from "effort" (e.g. "Effort") counts here as a present,
// invalid effort but is invisible to the case-sensitive SQL test; validation refuses such a map for every
// worker before this check matters (see effortKeyMisspelled).
func (m ModelMap) HasEffortKey() bool {
	for _, e := range m {
		if e.Effort != "" || e.effortInvalid {
			return true
		}
	}
	return false
}

// ModelMapJSONHasEffort reports whether a stored model_map document has an `effort` key on any entry, whatever
// its value (the jsonpath $.*.effort presence test of fn_provider_effort_protocol_admits, over the same
// documents the model_provider_revisions column holds: an object of entry objects). A document that does not
// decode reports false; the column is jsonb, so a stored document always decodes.
func ModelMapJSONHasEffort(raw []byte) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	for _, v := range m {
		var entry map[string]json.RawMessage
		if json.Unmarshal(v, &entry) != nil {
			continue
		}
		if _, ok := entry["effort"]; ok {
			return true
		}
	}
	return false
}

// ModelMapJSONHasEffortLevel reports whether a stored model_map document has an entry that sets a level.
// A document that does not decode reports false: callers use it to decide whether to freeze a flag that
// only matters when a level can apply, and a map the claim path would refuse never reaches a worker.
func ModelMapJSONHasEffortLevel(raw []byte) bool {
	var m ModelMap
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	return m.HasEffortLevel()
}

// ValidateKey checks a pasted provider key: 16..4096 characters, each printable ASCII 0x21..0x7E
// (no whitespace, control or non-ASCII). The error never contains the key.
func ValidateKey(key string) error {
	if len(key) < MinKeyLen {
		return fmt.Errorf("key must be at least %d characters", MinKeyLen)
	}
	if len(key) > MaxKeyLen {
		return fmt.Errorf("key must be at most %d characters", MaxKeyLen)
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7E {
			return errors.New("key must contain only printable ASCII characters without spaces")
		}
	}
	return nil
}

// ValidateModelMap enforces the model-map bounds: at most MaxModelMapEntries entries, keys within
// ModelAliases, haiku present, each model 1..MaxModelLen of [A-Za-z0-9._:/@-], and an optional
// integer context window within [MinContextWindow, MaxContextWindow].
func ValidateModelMap(m ModelMap) error {
	return validateModelMap(m, ModelAliases, HaikuAlias, MaxModelMapEntries, false)
}

// ValidateModelMapForEngine validates the exact model vocabulary of an engine.
func ValidateModelMapForEngine(engine string, m ModelMap) error {
	switch engine {
	case EngineClaude:
		return ValidateModelMap(m)
	case EngineCodex:
		return validateModelMap(m, []string{"default", "gpt-6-astra", "gpt-5.6-sol", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra", "gpt-6-luna"}, "default", 9, true)
	default:
		return errors.New("unsupported provider engine")
	}
}

func validateModelMap(m ModelMap, aliases []string, required string, maxEntries int, codex bool) error {
	if len(m) > maxEntries {
		return fmt.Errorf("model map must have at most %d entries", maxEntries)
	}
	if _, ok := m[required]; !ok {
		return fmt.Errorf("model map must define %s", required)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		known := false
		for _, a := range aliases {
			if a == k {
				known = true
			}
		}
		if !known {
			if required == HaikuAlias {
				return errors.New("model map keys must be opus, sonnet, haiku or fable")
			}
			return fmt.Errorf("model map keys must be one of %v", aliases)
		}
		e := m[k]
		if e.Model == "" || len(e.Model) > MaxModelLen {
			return fmt.Errorf("model for %s must be 1..%d characters", k, MaxModelLen)
		}
		if !modelNameRE.MatchString(e.Model) {
			return fmt.Errorf("model for %s may contain only letters, digits and . _ : / @ -", k)
		}
		if e.ContextWindow != nil && (*e.ContextWindow < MinContextWindow || *e.ContextWindow > MaxContextWindow) {
			return fmt.Errorf("context_window for %s must be between %d and %d", k, MinContextWindow, MaxContextWindow)
		}
		if e.effortInvalid || (e.Effort != "" && !validEffort(e.Effort)) {
			return effortRefusal(k)
		}
		if codex && e.Effort == EffortOff {
			if slug, builtin := CodexBuiltinEffortSlug(e.Model); builtin {
				return fmt.Errorf("effort off is not supported for gateway model %q: the Codex runtime applies its own default effort to built-in model %q", e.Model, slug)
			}
		}
	}
	// Entries sharing a gateway model (case-insensitively) must agree on off: the Claude capability switch
	// is keyed by the lowercased model name, so one name cannot be both off and not off.
	seen := make(map[string]string, len(keys))
	for _, k := range keys {
		name := strings.ToLower(m[k].Model)
		first, ok := seen[name]
		if !ok {
			seen[name] = k
			continue
		}
		if (m[first].Effort == EffortOff) != (m[k].Effort == EffortOff) {
			return fmt.Errorf("model map entries %s and %s use the same gateway model, so both or neither must set effort %s", first, k, EffortOff)
		}
	}
	return nil
}

// Supported provider engines, protocols and auth styles.
const (
	AuthBearer        = "bearer"
	AuthXAPIKey       = "x_api_key"
	EngineClaude      = "claude"
	EngineCodex       = "codex"
	ProtocolResponses = "openai_responses"
	ProtocolAnth      = "anthropic_messages"
)

// ValidateAuthStyle accepts bearer or x_api_key.
func ValidateAuthStyle(s string) error {
	if s != AuthBearer && s != AuthXAPIKey {
		return errors.New("auth_style must be bearer or x_api_key")
	}
	return nil
}

// ValidateProfile validates engine/protocol/auth pairing before credentials are used.
func ValidateProfile(engine, protocol, authStyle string, models ModelMap) error {
	switch engine {
	case EngineClaude:
		if protocol != ProtocolAnth {
			return errors.New("claude requires anthropic_messages")
		}
		if err := ValidateAuthStyle(authStyle); err != nil {
			return err
		}
	case EngineCodex:
		if protocol != ProtocolResponses || authStyle != AuthBearer {
			return errors.New("codex requires openai_responses with bearer auth")
		}
	default:
		return errors.New("unsupported provider engine")
	}
	return ValidateModelMapForEngine(engine, models)
}
