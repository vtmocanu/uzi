package handler

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// Router-level coverage of the provider Test effort precedence once a model-map entry carries an effort
// (issue #5115): a picked level wins; a level the probe model's entry pins replaces only the built-in
// default (source provider_model); an account level and the runtime default keep their meaning; an entry
// whose effort is off sends no effort request at all (not_run, model_effort_off), with or without a
// picked level. The organization route checks off first and then keeps level_required. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// effortEntryFixture is effortFixture whose probe model's entry (haiku for Claude, default for Codex)
// carries entryEffort.
func effortEntryFixture(t *testing.T, responses bool, entryEffort string) (providerFixture, *effortGateway, apitypes.ProviderDTO, string) {
	t.Helper()
	g := newEffortGateway(t, responses)
	body, base := effortProviderBody(g, "effort-gw")
	model, old := "corp-haiku", `"corp-haiku","context_window":200000}`
	if responses {
		model, old = "gateway-default", `"gateway-default"}`
	}
	pinned := strings.Replace(body, old, old[:len(old)-1]+`,"effort":"`+entryEffort+`"}`, 1)
	if pinned == body {
		t.Fatalf("the probe entry was not found in %s", body)
	}
	f := newProviderFixture(t, base)
	f.h.cfg.ProviderAllowLoopback = true
	p := f.create(t, pinned)
	f.setKey(t, p.ID)
	return f, g, p, model
}

var effortPrecedenceEngines = []struct {
	name      string
	responses bool
}{{"claude", false}, {"codex", true}}

func TestProviderTestModelEffortPrecedenceLiveDB(t *testing.T) {
	for _, engine := range effortPrecedenceEngines {
		t.Run(engine.name, func(t *testing.T) {
			f, gw, p, model := effortEntryFixture(t, engine.responses, "low")
			cases := []struct {
				name string
				pref string
				body string
				want apitypes.ProviderEffortCheckDTO
				reqs []string
			}{
				{"a picked level beats the entry level", "", `{"effort":"high"}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: model, Source: "requested"}, []string{"auth", "tool", "effort"}},
				{"a picked level beats the entry level and the account level", "xhigh", `{"effort":"max"}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "max", Model: model, Source: "requested"}, []string{"auth", "tool", "effort"}},
				{"nothing picked, built-in default: the entry level", "", "", apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "low", Model: model, Source: "provider_model"}, []string{"auth", "tool", "effort"}},
				{"nothing picked, null body: the entry level", "", `{"effort":null}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "low", Model: model, Source: "provider_model"}, []string{"auth", "tool", "effort"}},
				{"an account level beats the entry level", "xhigh", "", apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "xhigh", Model: model, Source: "user_default"}, []string{"auth", "tool", "effort"}},
				{"an account level equal to the built-in one is still an account level", "medium", "", apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "medium", Model: model, Source: "user_default"}, []string{"auth", "tool", "effort"}},
				{"the runtime default keeps sending no effort", "runtime", "", apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: model, Source: "user_default", Reason: "runtime_default"}, []string{"auth", "tool"}},
				{"a picked level beats a runtime default", "runtime", `{"effort":"medium"}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "medium", Model: model, Source: "requested"}, []string{"auth", "tool", "effort"}},
			}
			for _, c := range cases {
				f.setEffortPref(t, engine.responses, c.pref)
				before := len(gw.requests())
				out := decodeTestResult(t, bearerReqBody(f.router, http.MethodPost, testPathOf(p), f.uzc, c.body))
				wantEffortCheck(t, c.name, out.EffortCheck, c.want)
				if got := gw.kinds()[before:]; !slices.Equal(got, c.reqs) {
					t.Errorf("%s: gateway saw %v, want %v", c.name, got, c.reqs)
				}
				if c.want.Level != "" && gw.sentLevel(t) != c.want.Level {
					t.Errorf("%s: the effort request carried %q, want %q", c.name, gw.sentLevel(t), c.want.Level)
				}
			}
		})
	}
}

func TestProviderTestModelEffortOffSendsNoEffortLiveDB(t *testing.T) {
	for _, engine := range effortPrecedenceEngines {
		t.Run(engine.name, func(t *testing.T) {
			f, gw, p, model := effortEntryFixture(t, engine.responses, "off")
			want := apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: model, Reason: "model_effort_off"}
			for _, c := range []struct{ name, pref, body string }{
				{"nothing picked, built-in default", "", ""},
				{"an account level", "high", ""},
				{"the runtime default", "runtime", ""},
				{"a picked level", "", `{"effort":"high"}`},
				{"a picked level over an account level", "xhigh", `{"effort":"max"}`},
			} {
				f.setEffortPref(t, engine.responses, c.pref)
				before := len(gw.requests())
				out := decodeTestResult(t, bearerReqBody(f.router, http.MethodPost, testPathOf(p), f.uzc, c.body))
				if out.Probe.AuthResult != "ok" || out.Probe.ToolResult != "passed" {
					t.Errorf("%s: probe = %+v, want ok/passed", c.name, out.Probe)
				}
				wantEffortCheck(t, c.name, out.EffortCheck, want)
				if got := gw.kinds()[before:]; !slices.Equal(got, []string{"auth", "tool"}) {
					t.Errorf("%s: gateway saw %v, want auth and tool only", c.name, got)
				}
			}
			// A rejected auth step has no effort request to skip: off is still the reason.
			gw.rejectAuth(http.StatusUnauthorized)
			before := len(gw.requests())
			out := decodeTestResult(t, bearerReqBody(f.router, http.MethodPost, testPathOf(p), f.uzc, `{"effort":"high"}`))
			wantEffortCheck(t, "rejected auth", out.EffortCheck, want)
			if got := gw.kinds()[before:]; !slices.Equal(got, []string{"auth"}) {
				t.Errorf("rejected auth: gateway saw %v, want the auth request only", got)
			}
		})
	}
}

// The organization route has no preference: off is checked first, then level_required keeps its meaning
// (a level entry does not stand in for a picked level there).
func TestProviderTestModelEffortAdminRouteLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	gw := newEffortGateway(t, false)
	s.base = gw.srv.URL + "/anthropic"
	s.f.h.cfg.ProviderAllowedBaseURLs = append(s.f.h.cfg.ProviderAllowedBaseURLs, s.base)
	create := func(entryEffort string) apitypes.AdminSharedProviderDTO {
		t.Helper()
		name := "org-" + uuid.NewString()[:8]
		body := s.operatorBody(name, "bearer")
		const old = `"haiku":{"model":"corp-haiku","context_window":200000}`
		if entryEffort != "" {
			body = strings.Replace(body, old, `"haiku":{"model":"corp-haiku","context_window":200000,"effort":"`+entryEffort+`"}`, 1)
		}
		rec := s.adminDo(t, http.MethodPost, adminProvidersPath, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create operator with effort %q = %d %s", entryEffort, rec.Code, rec.Body.String())
		}
		d := s.adoptOperator(t, rec)
		s.mustPutOrgKey(t, d.ID, orgKeyFixture())
		return d
	}
	cases := []struct {
		name        string
		entryEffort string
		body        string
		want        apitypes.ProviderEffortCheckDTO
		reqs        []string
	}{
		{"off entry, no level", "off", "", apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: "corp-haiku", Reason: "model_effort_off"}, []string{"auth", "tool"}},
		{"off entry, a picked level", "off", `{"effort":"max"}`, apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: "corp-haiku", Reason: "model_effort_off"}, []string{"auth", "tool"}},
		{"level entry, no level", "low", "", apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: "corp-haiku", Reason: "level_required"}, []string{"auth", "tool"}},
		{"level entry, a picked level", "low", `{"effort":"max"}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "max", Model: "corp-haiku", Source: "requested"}, []string{"auth", "tool", "effort"}},
		{"effort-less entry, no level", "", "", apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: "corp-haiku", Reason: "level_required"}, []string{"auth", "tool"}},
	}
	for _, c := range cases {
		d := create(c.entryEffort)
		before := len(gw.requests())
		out := decodeTestResult(t, s.adminDo(t, http.MethodPost, testRoute(d.ID), c.body))
		wantEffortCheck(t, c.name, out.EffortCheck, c.want)
		if got := gw.kinds()[before:]; !slices.Equal(got, c.reqs) {
			t.Errorf("%s: gateway saw %v, want %v", c.name, got, c.reqs)
		}
	}
}
