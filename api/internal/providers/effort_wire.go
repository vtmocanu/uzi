package providers

import (
	"encoding/json"
	"sort"
	"strings"
)

// The provider Test effort check (issue #5112) is a third request that carries the effort fields a
// real run would send. What a real run sends is pinned by fixtures/provider-effort-wire/wire.json,
// which two capture tests in the agent package write from the real pinned harnesses. The values
// below mirror that fixture; effort_wire_test.go reads the fixture and fails when they differ.

// Effort outcomes, returned verbatim in ProbeResult.Effort.
const (
	EffortAccepted     = "accepted"
	EffortRejected     = "rejected"
	EffortInconclusive = "inconclusive"
	EffortNotRun       = "not_run"
)

// Reasons ProbeResult.EffortReason carries with EffortNotRun. Probe sets auth_not_ok and
// no_wire_value; runtime_default, level_required and model_effort_off are set by the handlers, which
// decide whether a level is requested at all. They live here so the vocabulary has one home.
const (
	// EffortReasonAuthNotOK: the auth step did not return ok, so no effort request was made.
	EffortReasonAuthNotOK = "auth_not_ok"
	// EffortReasonRuntimeDefault: the caller's preference is the runtime default, which sends no level.
	EffortReasonRuntimeDefault = "runtime_default"
	// EffortReasonLevelRequired: an organization key is tested only with an explicit level.
	EffortReasonLevelRequired = "level_required"
	// EffortReasonModelEffortOff: the provider's probe model entry sets effort off (issue #5115), so no
	// effort is sent whatever level the caller picked.
	EffortReasonModelEffortOff = "model_effort_off"
	// EffortReasonNoWireValue: the wire spec has no string value for the requested level on this
	// protocol. The handlers validate levels against agenttmpl.EffortLevels and the fixture covers
	// every one of them, so this is unreachable through them; it keeps Probe total for any caller.
	EffortReasonNoWireValue = "no_wire_value"
)

const (
	// effortMessagesMaxTokens is the Messages effort request's output budget. The fixture's
	// max_tokens (32000) is the harness's own run budget, not a probe budget, and the captured
	// companions carry no thinking.budget_tokens that would raise the minimum.
	effortMessagesMaxTokens = 16
	// effortResponsesMaxOutputTokens is the Responses effort request's output budget: the tool
	// probe's own, since the capture sends no budget field.
	effortResponsesMaxOutputTokens = 64
)

// effortWire is what one protocol's effort request carries at each level.
type effortWire struct {
	// fieldPath is the dotted body path of the effort field.
	fieldPath string
	// levels maps a level to the string value the harness sends for it.
	levels map[string]string
	// companionBody is a JSON object merged into the request body beside the effort field.
	companionBody string
	// companionHeaders maps an allowlisted header name to its token list.
	companionHeaders map[string][]string
}

var effortWires = map[string]effortWire{
	ProtocolAnth: {
		fieldPath:        "output_config.effort",
		levels:           map[string]string{"low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": "max"},
		companionBody:    `{"thinking":{"type":"adaptive"}}`,
		companionHeaders: map[string][]string{"anthropic-beta": {"effort-2025-11-24"}},
	},
	ProtocolResponses: {
		fieldPath:     "reasoning.effort",
		levels:        map[string]string{"low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": "max"},
		companionBody: `{"reasoning":{"context":"all_turns"}}`,
	},
}

// effortAliases are effort field names a gateway reports that neither harness sends (a gateway that
// translates to chat-completions names reasoning_effort). They are outside the fixture-equality
// assertion and apply to both protocols.
var effortAliases = []string{"effort", "reasoning_effort"}

// nonEffortFields are the request fields whose rejection must not read as an effort rejection.
var nonEffortFields = sortedUnique([]string{
	"model", "max_tokens", "max_output_tokens", "max_completion_tokens", "budget_tokens",
	"thinking.budget_tokens", "messages", "input", "tools", "tool_choice", "stream", "thinking",
	"reasoning.context",
})

// nonEffortMaxSegs is the most '.'-separated segments any nonEffortFields entry has: the longest run
// isOtherField compares.
var nonEffortMaxSegs = func() int {
	n := 0
	for _, f := range nonEffortFields {
		n = max(n, strings.Count(f, ".")+1)
	}
	return n
}()

// effortPaths are the fixture's effort field paths, one per protocol.
var effortPaths = func() []string {
	var out []string
	for _, w := range effortWires {
		out = append(out, w.fieldPath)
	}
	return sortedUnique(out)
}()

// effortFields are the names an error message may use for the effort field: the fixture paths, their
// leaf names and the aliases, longest first.
var effortFields = func() []string {
	out := append([]string(nil), effortAliases...)
	for _, p := range effortPaths {
		out = append(out, p, p[strings.LastIndex(p, ".")+1:])
	}
	return sortedUnique(out)
}()

// sortedUnique returns the distinct elements of in, longest first, ties alphabetical.
func sortedUnique(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func stringSet(in []string) map[string]bool {
	m := make(map[string]bool, len(in))
	for _, s := range in {
		m[s] = true
	}
	return m
}

// effortBody builds the effort request for protocol from the wire spec; value is the wire value of
// the tested level. The result is the probe's minimum request plus the effort field and its
// companions, nothing else.
func effortBody(protocol, model, value string) []byte {
	w := effortWires[protocol]
	m := map[string]any{"model": model}
	if protocol == ProtocolResponses {
		m["input"] = "ping"
		m["max_output_tokens"] = effortResponsesMaxOutputTokens
		m["stream"] = false
	} else {
		m["max_tokens"] = effortMessagesMaxTokens
		m["messages"] = []map[string]string{{"role": "user", "content": "ping"}}
	}
	var companion map[string]any
	_ = json.Unmarshal([]byte(w.companionBody), &companion)
	mergeMaps(m, companion)
	setPath(m, w.fieldPath, value)
	b, _ := json.Marshal(m)
	return b
}

// mergeMaps copies src into dst, merging nested objects.
func mergeMaps(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				mergeMaps(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}

// setPath sets the dotted path in m, creating nested objects.
func setPath(m map[string]any, path string, v any) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[parts[len(parts)-1]] = v
}
