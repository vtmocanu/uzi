package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
)

// wireFixture is fixtures/provider-effort-wire/wire.json, written by the agent capture tests from the
// real pinned harnesses. This file is the Go half of that contract: it reads the fixture and compares
// what the probe sends against it, never against the probe's own constants alone.
type wireFixture struct {
	Schema    int `json:"schema"`
	Protocols map[string]struct {
		Levels map[string]wireLevel `json:"levels"`
	} `json:"protocols"`
}

type wireLevel struct {
	EffortFields     map[string]json.RawMessage `json:"effort_fields"`
	CompanionBody    map[string]any             `json:"companion_body"`
	CompanionHeaders map[string][]string        `json:"companion_headers"`
	Budget           *struct {
		Field string  `json:"field"`
		Value float64 `json:"value"`
	} `json:"budget"`
}

// loadWireFixture fails (never skips) when the fixture is unreadable: a skipped contract asserts nothing.
func loadWireFixture(t *testing.T) *wireFixture {
	t.Helper()
	path := filepath.Join("..", "..", "..", "fixtures", "provider-effort-wire", "wire.json")
	b, err := os.ReadFile(path) //nolint:gosec // G304: test reads a fixed repo-relative fixture path
	if err != nil {
		t.Fatalf("fixture unreadable: %s: %v", path, err)
	}
	var fx wireFixture
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatalf("%s is not valid JSON: %v", path, err)
	}
	if fx.Schema != 1 {
		t.Fatalf("fixture schema = %d, this test reads schema 1", fx.Schema)
	}
	return &fx
}

func (fx *wireFixture) level(t *testing.T, protocol, level string) wireLevel {
	t.Helper()
	l, ok := fx.Protocols[protocol].Levels[level]
	if !ok {
		t.Fatalf("fixture has no %s/%s", protocol, level)
	}
	return l
}

func (fx *wireFixture) headerValue(protocol, level, name string) string {
	return strings.Join(fx.Protocols[protocol].Levels[level].CompanionHeaders[name], ",")
}

// The level sets of the fixture and of the probe's wire spec are each exactly the closed set of
// effort levels the product accepts, so a level added there cannot be silently untested here.
func TestEffortLevelSetsEqualAgenttmplEffortLevels(t *testing.T) {
	want := append([]string(nil), agenttmpl.EffortLevels...)
	sort.Strings(want)
	keys := func(m map[string]string) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	fx := loadWireFixture(t)
	if len(fx.Protocols) == 0 {
		t.Fatal("the fixture has no protocols")
	}
	for protocol, fp := range fx.Protocols {
		var got []string
		for level := range fp.Levels {
			got = append(got, level)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("fixture %s levels = %v, want agenttmpl.EffortLevels %v", protocol, got, want)
		}
	}
	if len(effortWires) == 0 {
		t.Fatal("effortWires is empty")
	}
	for protocol, w := range effortWires {
		if got := keys(w.levels); !reflect.DeepEqual(got, want) {
			t.Errorf("effortWires %s levels = %v, want agenttmpl.EffortLevels %v", protocol, got, want)
		}
	}
}

func TestEffortWireConstantsEqualTheFixture(t *testing.T) {
	fx := loadWireFixture(t)
	if len(fx.Protocols) != len(effortWires) {
		t.Fatalf("fixture has %d protocols, the probe has %d", len(fx.Protocols), len(effortWires))
	}
	var fixturePaths, fixtureNames []string
	for protocol, w := range effortWires {
		fp, ok := fx.Protocols[protocol]
		if !ok {
			t.Fatalf("fixture has no protocol %q", protocol)
		}
		if len(fp.Levels) != len(w.levels) {
			t.Errorf("%s: fixture has %d levels, the probe %d", protocol, len(fp.Levels), len(w.levels))
		}
		for level, fl := range fp.Levels {
			if len(fl.EffortFields) != 1 {
				t.Fatalf("%s/%s: %d effort fields, the probe builds exactly one", protocol, level, len(fl.EffortFields))
			}
			for path, raw := range fl.EffortFields {
				if path != w.fieldPath {
					t.Errorf("%s/%s: effort field %q, the probe sends %q", protocol, level, path, w.fieldPath)
				}
				var v string
				if json.Unmarshal(raw, &v) != nil {
					t.Fatalf("%s/%s: effort value %s is not a string", protocol, level, raw)
				}
				if got, ok := w.levels[level]; !ok || got != v {
					t.Errorf("%s/%s: fixture value %q, the probe sends %q (present %v)", protocol, level, v, got, ok)
				}
				fixturePaths = append(fixturePaths, path)
				fixtureNames = append(fixtureNames, path, path[strings.LastIndex(path, ".")+1:])
			}
			var companion map[string]any
			if err := json.Unmarshal([]byte(w.companionBody), &companion); err != nil {
				t.Fatalf("%s: companion body constant is not JSON: %v", protocol, err)
			}
			if !reflect.DeepEqual(companion, fl.CompanionBody) {
				t.Errorf("%s/%s: companion body %v, fixture %v", protocol, level, companion, fl.CompanionBody)
			}
			headers := w.companionHeaders
			if len(headers) == 0 {
				headers = map[string][]string{}
			}
			fixtureHeaders := fl.CompanionHeaders
			if len(fixtureHeaders) == 0 {
				fixtureHeaders = map[string][]string{}
			}
			if !reflect.DeepEqual(headers, fixtureHeaders) {
				t.Errorf("%s/%s: companion headers %v, fixture %v", protocol, level, headers, fixtureHeaders)
			}
			// The probe sends its own small budget. A capture that starts sending a thinking budget, or
			// a Responses budget, changes what the probe must honour: this test must be revisited then.
			if th, _ := fl.CompanionBody["thinking"].(map[string]any); th["budget_tokens"] != nil {
				t.Errorf("%s/%s: the fixture now carries thinking.budget_tokens; the effort request's budget must be reconsidered", protocol, level)
			}
			if protocol == ProtocolResponses && fl.Budget != nil {
				t.Errorf("%s/%s: the fixture now carries a budget %+v; the effort request's budget must be reconsidered", protocol, level, *fl.Budget)
			}
			if protocol == ProtocolAnth && (fl.Budget == nil || fl.Budget.Field != "max_tokens" || fl.Budget.Value < effortMessagesMaxTokens) {
				t.Errorf("%s/%s: unexpected fixture budget %+v", protocol, level, fl.Budget)
			}
		}
	}

	// The field set the classifier names: the fixture's paths and leaf names, plus the fixed aliases
	// (which are outside the equality assertion, so they are removed from both sides first).
	aliases := map[string]bool{"effort": true, "reasoning_effort": true}
	strip := func(in []string) []string {
		set := map[string]bool{}
		for _, s := range in {
			if !aliases[s] {
				set[s] = true
			}
		}
		var out []string
		for s := range set {
			out = append(out, s)
		}
		sort.Strings(out)
		return out
	}
	if got, want := strip(effortFields), strip(fixtureNames); !reflect.DeepEqual(got, want) {
		t.Errorf("effort field set minus aliases = %v, fixture implies %v", got, want)
	}
	seen := map[string]bool{}
	for _, f := range effortFields {
		if seen[f] {
			t.Errorf("effort field %q is listed twice", f)
		}
		seen[f] = true
	}
	for a := range aliases {
		if !seen[a] {
			t.Errorf("alias %q is missing from the effort field set", a)
		}
	}
	if got, want := strip(effortPaths), strip(fixturePaths); !reflect.DeepEqual(got, want) {
		t.Errorf("effort paths = %v, fixture %v", got, want)
	}
}

// expectedEffortBody builds the request the fixture implies, from the fixture JSON alone: the
// probe's minimum request for the protocol, the level's companion body and its effort field.
func expectedEffortBody(t *testing.T, fx *wireFixture, protocol, level string) map[string]any {
	t.Helper()
	l := fx.level(t, protocol, level)
	want := map[string]any{"model": "corp-haiku"}
	if protocol == ProtocolResponses {
		want["input"], want["max_output_tokens"], want["stream"] = "ping", float64(64), false
	} else {
		want["max_tokens"] = float64(16)
		want["messages"] = []any{map[string]any{"role": "user", "content": "ping"}}
	}
	var merge func(dst, src map[string]any)
	merge = func(dst, src map[string]any) {
		for k, v := range src {
			if sm, ok := v.(map[string]any); ok {
				if dm, ok := dst[k].(map[string]any); ok {
					merge(dm, sm)
					continue
				}
			}
			dst[k] = v
		}
	}
	merge(want, l.CompanionBody)
	for path, raw := range l.EffortFields {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(path, ".")
		cur := want
		for _, p := range parts[:len(parts)-1] {
			next, ok := cur[p].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[p] = next
			}
			cur = next
		}
		cur[parts[len(parts)-1]] = v
	}
	return want
}

func TestEffortRequestEqualsWhatTheFixtureImplies(t *testing.T) {
	fx := loadWireFixture(t)
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for level := range fx.Protocols[pr.protocol].Levels {
			t.Run(pr.name+"/"+level, func(t *testing.T) {
				g.set(pr.okAuth(), pr.okTool(), pr.okReply())
				p, _ := newEffortProber(t, g, pr, 0)
				res, err := p.Probe(context.Background(), effortTarget(pr, level))
				reqs := g.take()
				if err != nil || res.Effort != EffortAccepted || len(reqs) != 3 {
					t.Fatalf("result = %+v, %v, %d requests", res, err, len(reqs))
				}
				var got map[string]any
				if err := json.Unmarshal(reqs[2].body, &got); err != nil {
					t.Fatal(err)
				}
				if want := expectedEffortBody(t, fx, pr.protocol, level); !reflect.DeepEqual(got, want) {
					t.Errorf("effort request = %s\nfixture implies %v", reqs[2].body, want)
				}
			})
		}
	}
}
