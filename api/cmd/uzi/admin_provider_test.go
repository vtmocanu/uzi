package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// PRD #4324: `uzi admin provider list|get` (read-only) and the shared-definition rules of
// `uzi provider` (marker, ambiguity refusal, admin-managed refusal).

const (
	sharedTestID   = "33333333-3333-4333-8333-333333333333"
	sharedOtherID  = "44444444-4444-4444-8444-444444444444"
	hostileSegment = "evil\x1b[31mred\u202egnp\x07"
)

func perUserKey() *string { s := "per_user_key"; return &s }

func sharedAdminFixture(id, name string) apitypes.AdminSharedProviderDTO {
	return apitypes.AdminSharedProviderDTO{
		ID: id, Name: name, Engine: "claude", Protocol: "anthropic_messages", CredentialMode: *perUserKey(),
		BaseURL: "https://gw.example.com/anthropic", AuthStyle: "bearer", CurrentRevision: 3,
		SelectedUserCount: 7, AttachedKeyCount: 5,
		ModelMap: apitypes.ModelMapDTO{
			Haiku:  apitypes.ModelEntryDTO{Model: "corp-haiku", ContextWindow: ptrInt(200000)},
			Sonnet: &apitypes.ModelEntryDTO{Model: "corp-sonnet"},
		},
	}
}

func sharedProviderFixture(id, name string) apitypes.ProviderDTO {
	d := providerFixture(name)
	d.ID = id
	d.CredentialMode = perUserKey()
	return d
}

func TestAdminProviderListTable(t *testing.T) {
	retired := sharedAdminFixture(sharedOtherID, "old-gw")
	retired.Retired = true
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{sharedAdminFixture(sharedTestID, "Corp Shared"), retired}}
	out, errOut, code := runCLI(t, fakeEnv(fc), "admin", "provider", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	header := strings.SplitN(out, "\n", 2)[0]
	if got, want := strings.Fields(header), []string{"NAME", "ENGINE", "MODE", "URL", "AUTH", "RETIRED", "REVISION", "SELECTED", "KEYS", "ORG", "KEY"}; !equalStringSlices(got, want) {
		t.Fatalf("header = %v, want %v", got, want)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Corp Shared") {
			f := strings.Fields(line)
			// NAME is two words: Corp Shared claude per_user_key <url> bearer false 3 7 5 -
			if len(f) != 11 || f[2] != "claude" || f[3] != "per_user_key" || f[6] != "false" || f[7] != "3" || f[8] != "7" || f[9] != "5" || f[10] != "-" {
				t.Errorf("Corp Shared row = %q", line)
			}
		}
		if strings.HasPrefix(line, "old-gw") && !strings.Contains(line, "true") {
			t.Errorf("retired row = %q, want RETIRED true", line)
		}
	}
}

// A Codex-engine shared definition renders its engine next to a Claude one in both list and get.
func TestAdminProviderRendersCodexEngine(t *testing.T) {
	claude := sharedAdminFixture(sharedTestID, "claudegw")
	codex := sharedAdminFixture(sharedOtherID, "codexgw")
	codex.Engine, codex.Protocol, codex.AuthStyle = "codex", "openai_responses", "bearer"
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{claude, codex}}

	out, errOut, code := runCLI(t, fakeEnv(fc), "admin", "provider", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("list: exit = %d, stderr %q", code, errOut)
	}
	engines := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 2 {
			engines[f[0]] = f[1]
		}
	}
	if engines["claudegw"] != "claude" || engines["codexgw"] != "codex" {
		t.Errorf("list engines = %v, want claudegw=claude codexgw=codex:\n%s", engines, out)
	}

	for name, want := range map[string]string{"claudegw": "claude", "codexgw": "codex"} {
		out, errOut, code := runCLI(t, fakeEnv(fc), "admin", "provider", "get", name)
		if code != uzicli.ExitOK {
			t.Fatalf("get %s: exit = %d, stderr %q", name, code, errOut)
		}
		got := ""
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "engine" {
				got = f[1]
			}
		}
		if got != want {
			t.Errorf("get %s: engine = %q, want %q:\n%s", name, got, want, out)
		}
	}
}

func TestAdminProviderListJSONAndEmpty(t *testing.T) {
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{sharedAdminFixture(sharedTestID, "corp")}}
	out, _, code := runCLI(t, fakeEnv(fc), "--json", "admin", "provider", "list")
	var got []apitypes.AdminSharedProviderDTO
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil || len(got) != 1 || got[0].SelectedUserCount != 7 || got[0].AttachedKeyCount != 5 {
		t.Fatalf("json list: code %d, out %q", code, out)
	}
	out, _, code = runCLI(t, fakeEnv(&uzicli.FakeClient{}), "--json", "admin", "provider", "list")
	if code != uzicli.ExitOK || strings.TrimSpace(out) != "[]" {
		t.Errorf("empty json list: code %d, out %q", code, out)
	}
}

func TestAdminProviderGetByIDAndName(t *testing.T) {
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{sharedAdminFixture(sharedTestID, "Corp Shared")}}
	wantGets := 0
	for _, arg := range []string{sharedTestID, "corp shared"} {
		out, errOut, code := runCLI(t, fakeEnv(fc), "admin", "provider", "get", arg)
		if code != uzicli.ExitOK {
			t.Fatalf("get %q: exit = %d, stderr %q", arg, code, errOut)
		}
		for _, want := range []string{sharedTestID, "Corp Shared", "https://gw.example.com/anthropic", "bearer", "selected_user_count",
			"attached_key_count", "haiku=corp-haiku:200000", "sonnet=corp-sonnet"} {
			if !strings.Contains(out, want) {
				t.Errorf("get %q missing %q:\n%s", arg, want, out)
			}
		}
		if fc.LastProviderID != sharedTestID {
			t.Errorf("get %q fetched id %q", arg, fc.LastProviderID)
		}
		wantGets++
		if fc.SharedProviderGets != wantGets {
			t.Errorf("get %q: SharedProviderGets = %d, want %d", arg, fc.SharedProviderGets, wantGets)
		}
	}
	out, _, code := runCLI(t, fakeEnv(fc), "--json", "admin", "provider", "get", sharedTestID)
	var got apitypes.AdminSharedProviderDTO
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil || got.ID != sharedTestID {
		t.Errorf("json get: code %d, out %q", code, out)
	}
}

func TestAdminProviderGetPersonalIDIsNotFound(t *testing.T) {
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{sharedAdminFixture(sharedTestID, "corp")}}
	_, errOut, code := runCLI(t, fakeEnv(fc), "admin", "provider", "get", providerTestID)
	if code != uzicli.ExitNotFound || !strings.Contains(errOut, "personal providers are not shown here") || !strings.Contains(errOut, "uzi admin provider list") {
		t.Errorf("code %d, stderr %q", code, errOut)
	}
	if fc.SharedProviderGets != 0 {
		t.Errorf("SharedProviderGets = %d, want 0", fc.SharedProviderGets)
	}
}

func TestAdminProviderRendersHostileStringsInert(t *testing.T) {
	d := sharedAdminFixture(sharedTestID, "pre"+hostileSegment+"post")
	d.BaseURL = "https://gw.example.com/" + hostileSegment
	d.ModelMap.Sonnet = &apitypes.ModelEntryDTO{Model: "m" + hostileSegment}
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{d}}
	for _, args := range [][]string{{"admin", "provider", "list"}, {"admin", "provider", "get", sharedTestID}} {
		out, errOut, code := runCLI(t, fakeEnv(fc), args...)
		if code != uzicli.ExitOK {
			t.Fatalf("%v: exit %d, stderr %q", args, code, errOut)
		}
		for _, bad := range []string{"\x1b", "\u202e", "\x07"} {
			if strings.Contains(out, bad) {
				t.Errorf("%v output carries control %q:\n%q", args, bad, out)
			}
		}
		if !strings.Contains(out, "pre") || !strings.Contains(out, "post") {
			t.Errorf("%v output lost the name text:\n%s", args, out)
		}
	}
}

func TestProviderListMarksSharedAndSanitizes(t *testing.T) {
	own := providerFixture("mine")
	shared := sharedProviderFixture(sharedTestID, "team"+hostileSegment)
	fc := &uzicli.FakeClient{ProviderList: enabledList(own, shared)}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if !strings.Contains(out, "MANAGED BY") {
		t.Fatalf("no MANAGED BY column:\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "team") && !strings.Contains(line, "admin") {
			t.Errorf("shared row not marked: %q", line)
		}
		if strings.HasPrefix(line, "mine") && (strings.Contains(line, "admin") || !strings.HasSuffix(strings.TrimSpace(line), "you")) {
			t.Errorf("owned row not marked you: %q", line)
		}
	}
	for _, bad := range []string{"\x1b", "\u202e", "\x07"} {
		if strings.Contains(out, bad) {
			t.Errorf("list carries control %q", bad)
		}
	}
}

// ambiguousList is an owned and a shared definition sharing one name, differing in case.
func ambiguousList() apitypes.ProviderListDTO {
	own := providerFixture("Corp")
	shared := sharedProviderFixture(sharedTestID, "corp")
	return enabledList(own, shared)
}

func TestProviderUseAndTestRefuseAmbiguousName(t *testing.T) {
	for _, args := range [][]string{{"provider", "use", "CORP"}, {"provider", "test", "corp"}} {
		fc := &uzicli.FakeClient{ProviderList: ambiguousList()}
		_, errOut, code := runCLI(t, fakeEnv(fc), args...)
		if code != uzicli.ExitUsage {
			t.Errorf("%v: exit = %d, want %d (stderr %q)", args, code, uzicli.ExitUsage, errOut)
		}
		for _, want := range []string{providerTestID, sharedTestID, "pass an id"} {
			if !strings.Contains(errOut, want) {
				t.Errorf("%v: stderr missing %q: %q", args, want, errOut)
			}
		}
		if fc.ProviderSourceCalls != 0 || fc.ProviderTestCalls != 0 {
			t.Errorf("%v sent a request: source %d, test %d", args, fc.ProviderSourceCalls, fc.ProviderTestCalls)
		}
	}
}

func TestProviderUseAndTestAcceptIDsAndSharedNames(t *testing.T) {
	// An id is exact even when the name is ambiguous.
	own := providerFixture("Corp")
	own.HasKey, own.KeyEnabled = true, true
	shared := sharedProviderFixture(sharedTestID, "corp")
	shared.HasKey, shared.KeyEnabled = true, true
	fc := &uzicli.FakeClient{ProviderList: enabledList(own, shared)}
	if _, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", sharedTestID); code != uzicli.ExitOK || fc.LastProviderSource == nil || *fc.LastProviderSource != sharedTestID {
		t.Fatalf("use by id: code %d, stderr %q, source %v", code, errOut, fc.LastProviderSource)
	}
	if _, errOut, code := runCLI(t, fakeEnv(fc), "provider", "test", sharedTestID); code != uzicli.ExitOK || fc.LastProviderID != sharedTestID {
		t.Fatalf("test by id: code %d, stderr %q, id %q", code, errOut, fc.LastProviderID)
	}
	// A name only a shared definition carries resolves to it.
	only := sharedProviderFixture(sharedOtherID, "team")
	only.HasKey, only.KeyEnabled = true, true
	fc = &uzicli.FakeClient{ProviderList: enabledList(own, only)}
	if _, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", "team"); code != uzicli.ExitOK || *fc.LastProviderSource != sharedOtherID {
		t.Fatalf("use shared by name: code %d, stderr %q", code, errOut)
	}
}

func TestProviderEditAndRetireRefuseSharedWithoutRequest(t *testing.T) {
	shared := sharedProviderFixture(sharedTestID, "team")
	for _, args := range [][]string{
		{"provider", "edit", "TEAM", "--name", "x"},
		{"provider", "edit", sharedTestID, "--model", "haiku=h"},
		{"provider", "retire", "team"},
		{"provider", "retire", sharedTestID},
	} {
		fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("mine"), shared)}
		_, errOut, code := runCLI(t, fakeEnv(fc), args...)
		if code != uzicli.ExitConflict || !strings.Contains(errOut, "managed by your admin") {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
		if fc.LastProviderPatch != nil || fc.ProviderRetireCalls != 0 {
			t.Errorf("%v sent a write request", args)
		}
	}
}

// Errors print through cellText's 200-rune cap, so a refusal must carry its fix step inside it
// even for a maximum-length (64) name and two full UUIDs.
func TestProviderRefusalsSurviveTheErrorCapWithLongName(t *testing.T) {
	long := strings.Repeat("n", 64)
	shared := sharedProviderFixture(sharedTestID, long)
	own := providerFixture(long)

	fc := &uzicli.FakeClient{ProviderList: enabledList(own, shared)}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", long)
	if code != uzicli.ExitUsage || !strings.Contains(errOut, providerTestID) || !strings.Contains(errOut, sharedTestID) ||
		!strings.Contains(errOut, "(yours)") || !strings.Contains(errOut, "(admin)") {
		t.Errorf("ambiguity: code %d, stderr %q", code, errOut)
	}

	fc = &uzicli.FakeClient{ProviderList: enabledList(shared)}
	_, errOut, code = runCLI(t, fakeEnv(fc), "provider", "edit", long, "--name", "x")
	if code != uzicli.ExitConflict || !strings.Contains(errOut, "only an admin can change it") || !strings.Contains(errOut, "uzi provider use") {
		t.Errorf("edit refusal: code %d, stderr %q", code, errOut)
	}
}

// TestProviderRefusalsKeepEveryIDWithQuoteHeavyAndThreeWayNames: a 64-byte name of quotes (which a
// %q verb would double) and a three-way case-fold collision (own "s…", own "ſ…" which EqualFold
// matches but lower() keeps distinct, and a shared "s…") still print every id in full, untruncated.
func TestProviderRefusalsKeepEveryIDWithQuoteHeavyAndThreeWayNames(t *testing.T) {
	const thirdID = "22222222-2222-4222-8222-222222222222"
	quotes := strings.Repeat(`"`, 40) + strings.Repeat("n", 24)
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture(quotes), sharedProviderFixture(sharedTestID, quotes))}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", quotes)
	if code != uzicli.ExitUsage || !strings.Contains(errOut, providerTestID+" (yours)") || !strings.Contains(errOut, sharedTestID+" (admin)") {
		t.Errorf("quote-heavy ambiguity: code %d, stderr %q", code, errOut)
	}
	fc = &uzicli.FakeClient{ProviderList: enabledList(sharedProviderFixture(sharedTestID, quotes))}
	_, errOut, code = runCLI(t, fakeEnv(fc), "provider", "edit", quotes, "--name", "x")
	if code != uzicli.ExitConflict || !strings.Contains(errOut, "only an admin can change it; you can select it with `uzi provider use`") {
		t.Errorf("quote-heavy edit refusal: code %d, stderr %q", code, errOut)
	}

	base := strings.Repeat("x", 60)
	ownS := providerFixture("s" + base)
	ownLongS := providerFixture("\u017f" + base)
	ownLongS.ID = thirdID
	fc = &uzicli.FakeClient{ProviderList: enabledList(ownS, ownLongS, sharedProviderFixture(sharedTestID, "s"+base))}
	_, errOut, code = runCLI(t, fakeEnv(fc), "provider", "use", "s"+base)
	if code != uzicli.ExitUsage {
		t.Fatalf("three-way: code %d, stderr %q", code, errOut)
	}
	for _, want := range []string{providerTestID + " (yours)", thirdID + " (yours)", sharedTestID + " (admin)", "3 providers are named"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("three-way stderr lacks %q: %q", want, errOut)
		}
	}
}

func TestProviderSharedRefusalRetiredOmitsUseAdvice(t *testing.T) {
	shared := sharedProviderFixture(sharedTestID, "team")
	shared.Retired = true
	fc := &uzicli.FakeClient{ProviderList: enabledList(shared)}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "retire", "team")
	if code != uzicli.ExitConflict || !strings.Contains(errOut, "only an admin can change it") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
	if strings.Contains(errOut, "uzi provider use") {
		t.Errorf("retired refusal suggests use: %q", errOut)
	}
}

func TestProviderRefusalsWithHostileNameCarryNoControlBytes(t *testing.T) {
	name := "x" + hostileSegment
	shared := sharedProviderFixture(sharedTestID, name)
	cases := map[string]apitypes.ProviderListDTO{
		"edit": enabledList(shared),
		"use":  enabledList(providerFixture(name), shared),
	}
	for verb, list := range cases {
		args := []string{"provider", verb, name}
		if verb == "edit" {
			args = append(args, "--name", "y")
		}
		_, errOut, code := runCLI(t, fakeEnv(&uzicli.FakeClient{ProviderList: list}), args...)
		if code == uzicli.ExitOK || errOut == "" {
			t.Fatalf("%s: code %d, stderr %q", verb, code, errOut)
		}
		for _, bad := range []string{"\x1b", "\u202e", "\x07"} {
			if strings.Contains(errOut, bad) {
				t.Errorf("%s stderr carries control %q: %q", verb, bad, errOut)
			}
		}
	}
}

func TestProviderUseConfirmationNamesSharedSource(t *testing.T) {
	shared := sharedProviderFixture(sharedTestID, "team")
	shared.HasKey, shared.KeyEnabled = true, true
	own := providerFixture("mine")
	own.HasKey, own.KeyEnabled = true, true
	for name, want := range map[string]bool{"team": true, "mine": false} {
		fc := &uzicli.FakeClient{ProviderList: enabledList(own, shared)}
		out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", name)
		if code != uzicli.ExitOK {
			t.Fatalf("%s: code %d, stderr %q", name, code, errOut)
		}
		if got := strings.Contains(out, "(shared by your admin)"); got != want {
			t.Errorf("%s: confirmation %q, shared suffix = %v, want %v", name, out, got, want)
		}
	}
}

func TestProviderEditAndRetireResolveOwnedWhenNameIsShared(t *testing.T) {
	own := providerFixture("Corp")
	fc := &uzicli.FakeClient{ProviderList: enabledList(own, sharedProviderFixture(sharedTestID, "corp")), ProviderResult: own}
	if _, errOut, code := runCLI(t, fakeEnv(fc), "provider", "retire", "corp"); code != uzicli.ExitOK || fc.LastProviderID != providerTestID {
		t.Fatalf("retire: code %d, stderr %q, id %q", code, errOut, fc.LastProviderID)
	}
	if _, errOut, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp", "--name", "Renamed"); code != uzicli.ExitOK || fc.LastProviderID != providerTestID {
		t.Fatalf("edit: code %d, stderr %q, id %q", code, errOut, fc.LastProviderID)
	}
}

func operatorAdminFixture(id, name string, key *apitypes.AdminOperatorKeyDTO) apitypes.AdminSharedProviderDTO {
	d := sharedAdminFixture(id, name)
	d.CredentialMode = "operator_key"
	d.OperatorKey = key
	return d
}

// getRows renders `admin provider get` and returns its FIELD/VALUE rows as field -> value.
func getRows(t *testing.T, d apitypes.AdminSharedProviderDTO) map[string]string {
	t.Helper()
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{d}}
	out, errOut, code := runCLI(t, fakeEnv(fc), "admin", "provider", "get", d.ID)
	if code != uzicli.ExitOK {
		t.Fatalf("get: exit %d, stderr %q", code, errOut)
	}
	rows := map[string]string{}
	for _, line := range strings.Split(out, "\n")[1:] {
		if field, value, ok := strings.Cut(strings.TrimRight(line, " "), " "); ok {
			rows[field] = strings.TrimSpace(value)
		}
	}
	return rows
}

// PRD #4540: the credential mode and the organization key state render for every kind of definition.
func TestAdminProviderRendersOrganizationKeyState(t *testing.T) {
	probedAt := time.Date(2026, 11, 27, 9, 30, 0, 0, time.UTC)
	cases := []struct {
		name                                 string
		d                                    apitypes.AdminSharedProviderDTO
		mode, orgKey, orgKeyTest, listOrgKey string
	}{
		{"per-user key", sharedAdminFixture(sharedTestID, "peruser"), "per_user_key", "-", "-", "-"},
		{"operator keyless", operatorAdminFixture(sharedTestID, "keyless", &apitypes.AdminOperatorKeyDTO{}),
			"operator_key", "none", "not tested", "none"},
		{"operator enabled with a probe", operatorAdminFixture(sharedTestID, "probed", &apitypes.AdminOperatorKeyDTO{
			Present: true, Enabled: true, Probe: &apitypes.ProviderProbeDTO{AuthResult: "ok", ToolResult: "passed", ProbedAt: probedAt}}),
			"operator_key", "enabled", "ok/passed at 2026-11-27T09:30:00Z", "enabled"},
		{"operator enabled, tool result absent", operatorAdminFixture(sharedTestID, "notool", &apitypes.AdminOperatorKeyDTO{
			Present: true, Enabled: true, Probe: &apitypes.ProviderProbeDTO{AuthResult: "rejected", ProbedAt: probedAt}}),
			"operator_key", "enabled", "rejected/- at 2026-11-27T09:30:00Z", "enabled"},
		{"operator disabled", operatorAdminFixture(sharedTestID, "off", &apitypes.AdminOperatorKeyDTO{Present: true}),
			"operator_key", "disabled", "not tested", "disabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := getRows(t, tc.d)
			if rows["credential_mode"] != tc.mode || rows["org_key"] != tc.orgKey || rows["org_key_test"] != tc.orgKeyTest {
				t.Errorf("get rows = mode %q org_key %q org_key_test %q, want %q %q %q",
					rows["credential_mode"], rows["org_key"], rows["org_key_test"], tc.mode, tc.orgKey, tc.orgKeyTest)
			}
			fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{tc.d}}
			out, _, code := runCLI(t, fakeEnv(fc), "admin", "provider", "list")
			if code != uzicli.ExitOK {
				t.Fatalf("list: exit %d", code)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			f := strings.Fields(lines[1])
			if len(f) != 10 || f[2] != tc.mode || f[9] != tc.listOrgKey {
				t.Errorf("list row = %q, want MODE %q and ORG KEY %q", lines[1], tc.mode, tc.listOrgKey)
			}
		})
	}
}

func TestAdminProviderCodexOrganizationProbeEvidence(t *testing.T) {
	probedAt := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	d := operatorAdminFixture(sharedTestID, "codex-org", &apitypes.AdminOperatorKeyDTO{
		Present: true, Enabled: true,
		Probe: &apitypes.ProviderProbeDTO{AuthResult: "ok", ToolResult: "passed", ProbedAt: probedAt},
	})
	d.Engine = "codex"
	d.Protocol = "openai_responses"
	rows := getRows(t, d)
	if rows["engine"] != "codex" || rows["protocol"] != "openai_responses" ||
		rows["credential_mode"] != "operator_key" || rows["org_key"] != "enabled" ||
		rows["org_key_test"] != "ok/passed at 2026-12-07T09:00:00Z" {
		t.Errorf("Codex organization provider detail rows = %v", rows)
	}
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{d}}
	out, errOut, code := runCLI(t, fakeEnv(fc), "admin", "provider", "list")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != uzicli.ExitOK || len(lines) != 2 {
		t.Fatalf("list = exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	fields := strings.Fields(lines[1])
	if len(fields) != 10 || fields[2] != "operator_key" || fields[9] != "enabled" || !strings.Contains(lines[1], "codex") {
		t.Errorf("Codex organization provider list row = %q", lines[1])
	}
}

// The probe cells go through cellText like every other server string.
func TestAdminProviderOrganizationKeyCellsAreInert(t *testing.T) {
	d := operatorAdminFixture(sharedTestID, "hostile", &apitypes.AdminOperatorKeyDTO{
		Present: true, Enabled: true,
		Probe: &apitypes.ProviderProbeDTO{AuthResult: "ok" + hostileSegment, ToolResult: "tool" + hostileSegment, ProbedAt: time.Unix(0, 0)}})
	d.CredentialMode = "operator_key" + hostileSegment
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{d}}
	for _, args := range [][]string{{"admin", "provider", "list"}, {"admin", "provider", "get", sharedTestID}} {
		out, _, code := runCLI(t, fakeEnv(fc), args...)
		if code != uzicli.ExitOK {
			t.Fatalf("%v: exit %d", args, code)
		}
		for _, bad := range []string{"\x1b", "\u202e", "\x07"} {
			if strings.Contains(out, bad) {
				t.Errorf("%v output carries control %q:\n%q", args, bad, out)
			}
		}
	}
}

// JSON output carries the DTO unchanged, the organization key state included and nothing else.
func TestAdminProviderJSONCarriesOrganizationKeyState(t *testing.T) {
	d := operatorAdminFixture(sharedTestID, "j", &apitypes.AdminOperatorKeyDTO{Present: true, Enabled: true})
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{d}}
	out, _, code := runCLI(t, fakeEnv(fc), "--json", "admin", "provider", "get", sharedTestID)
	var got apitypes.AdminSharedProviderDTO
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil || got.CredentialMode != "operator_key" ||
		got.OperatorKey == nil || !got.OperatorKey.Present || !got.OperatorKey.Enabled {
		t.Fatalf("json get: code %d, out %q", code, out)
	}
}

// PRD #4540 M2: `uzi admin provider get` shows who may use an organization-funded definition (the all-users
// switch and the number of named grants), in the table and in JSON. Both cells are a boolean and a count
// formatted by the CLI, so no server text is drawn into them.
func TestAdminProviderGetShowsRecipients(t *testing.T) {
	op := operatorAdminFixture(sharedTestID, "org", &apitypes.AdminOperatorKeyDTO{Present: true, Enabled: true})
	op.OperatorAllUsers, op.NamedGrantCount = true, 3
	rows := getRows(t, op)
	if rows["operator_all_users"] != "true" || rows["named_grant_count"] != "3" {
		t.Errorf("operator get rows = all_users %q named_grant_count %q, want true and 3", rows["operator_all_users"], rows["named_grant_count"])
	}
	off := operatorAdminFixture(sharedOtherID, "org-off", &apitypes.AdminOperatorKeyDTO{})
	if rows := getRows(t, off); rows["operator_all_users"] != "false" || rows["named_grant_count"] != "0" {
		t.Errorf("no-recipient get rows = all_users %q named_grant_count %q, want false and 0", rows["operator_all_users"], rows["named_grant_count"])
	}
	if rows := getRows(t, sharedAdminFixture(sharedTestID, "peruser")); rows["operator_all_users"] != "false" || rows["named_grant_count"] != "0" {
		t.Errorf("per-user get rows = all_users %q named_grant_count %q, want false and 0", rows["operator_all_users"], rows["named_grant_count"])
	}

	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{op}}
	out, _, code := runCLI(t, fakeEnv(fc), "--json", "admin", "provider", "get", sharedTestID)
	var raw map[string]json.RawMessage
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &raw) != nil {
		t.Fatalf("json get: code %d, out %q", code, out)
	}
	if string(raw["operator_all_users"]) != "true" || string(raw["named_grant_count"]) != "3" {
		t.Errorf("json operator_all_users = %s named_grant_count = %s, want true and 3", raw["operator_all_users"], raw["named_grant_count"])
	}
}

// The recipient rows survive a hostile name: the surrounding cells are inert and the two new rows are intact.
func TestAdminProviderGetRecipientRowsWithHostileNameAreInert(t *testing.T) {
	d := operatorAdminFixture(sharedTestID, "pre"+hostileSegment+"post", &apitypes.AdminOperatorKeyDTO{Present: true, Enabled: true})
	d.OperatorAllUsers, d.NamedGrantCount = true, 2
	fc := &uzicli.FakeClient{SharedProviders: []apitypes.AdminSharedProviderDTO{d}}
	out, _, code := runCLI(t, fakeEnv(fc), "admin", "provider", "get", sharedTestID)
	if code != uzicli.ExitOK {
		t.Fatalf("exit %d", code)
	}
	for _, bad := range []string{"\x1b", "\u202e", "\x07"} {
		if strings.Contains(out, bad) {
			t.Errorf("output carries control %q:\n%q", bad, out)
		}
	}
	if !strings.Contains(out, "operator_all_users") || !strings.Contains(out, "named_grant_count") {
		t.Errorf("recipient rows missing:\n%s", out)
	}
}

// PRD #4540 M2: `uzi provider list` names the mode of an organization-funded definition in KEY (the key is
// the organization's, not the caller's), keeps MANAGED BY at admin, and leaves the personal and per-user-key
// cells unchanged.
func TestProviderListRendersOrganizationKeyMode(t *testing.T) {
	operator := func(name string, hasKey, enabled bool) apitypes.ProviderDTO {
		d := sharedProviderFixture(sharedTestID, name)
		mode := "operator_key"
		d.CredentialMode, d.HasKey, d.KeyEnabled = &mode, hasKey, enabled
		return d
	}
	peruser := sharedProviderFixture(sharedOtherID, "peruser")
	peruser.HasKey, peruser.KeyEnabled = true, true
	own := providerFixture("mine")
	fc := &uzicli.FakeClient{ProviderList: enabledList(own, peruser, operator("orgok", true, true), operator("orgoff", true, false), operator("orgnone", false, false))}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	want := map[string]string{
		"mine":    "no",
		"peruser": "yes",
		"orgok":   "organization key",
		"orgoff":  "organization key (disabled)",
		"orgnone": "organization key (none)",
	}
	for name, key := range want {
		var line string
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, name+" ") {
				line = l
			}
		}
		if line == "" {
			t.Fatalf("no row for %s in:\n%s", name, out)
		}
		managed := "admin"
		if name == "mine" {
			managed = "you"
		}
		// Cells are separated by two or more spaces; KEY is the sixth and MANAGED BY the ninth.
		cells := regexp.MustCompile(`\s{2,}`).Split(strings.TrimSpace(line), -1)
		if len(cells) != 9 || cells[5] != key || cells[8] != managed {
			t.Errorf("%s row = %q, want KEY %q and MANAGED BY %q", name, line, key, managed)
		}
	}
}
