package config

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The Go half of the isolated-lane provider host grammar (PRD #4322 M3 D41). The other reader is
// scripts/assert-openshift-render.sh section (h), which renders the chart over the same fixture, so
// a rule change on one side goes red until the other side and the fixture follow. An unreadable or
// empty fixture is a failure, never a skip.
const isolatedProviderHostsFixture = "../../../fixtures/isolated-provider-hosts/cases.json"

type isolatedProviderHostCases struct {
	Accept []string `json:"accept"`
	Refuse []string `json:"refuse"`
}

func loadIsolatedProviderHostCases(t *testing.T) isolatedProviderHostCases {
	t.Helper()
	raw, err := os.ReadFile(isolatedProviderHostsFixture)
	if err != nil {
		t.Fatalf("fixture unreadable: %v -- this contract asserts nothing without it, and skipping would look identical to passing", err)
	}
	var c isolatedProviderHostCases
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("fixture is not the {accept, refuse} shape: %v", err)
	}
	if len(c.Accept) == 0 || len(c.Refuse) == 0 {
		t.Fatalf("fixture has %d accept and %d refuse entries; both lists must be non-empty", len(c.Accept), len(c.Refuse))
	}
	return c
}

// TestIsolatedProviderHostFixture holds the api's parser to the shared fixture: every accept entry
// parses, every refuse entry fails, and a refusal never echoes the entry.
func TestIsolatedProviderHostFixture(t *testing.T) {
	c := loadIsolatedProviderHostCases(t)

	for _, h := range c.Accept {
		if err := checkIsolatedProviderHost(h); err != nil {
			t.Errorf("accept entry %.80q refused: %v", h, err)
		}
	}
	// All accept entries together, as one env value.
	got, err := parseIsolatedProviderHosts(strings.Join(c.Accept, ","))
	if err != nil {
		t.Fatalf("parse(all accept entries) = %v", err)
	}
	if !reflect.DeepEqual(got, c.Accept) {
		t.Errorf("parse(all accept entries) = %d entries, want the %d entries unchanged and in order", len(got), len(c.Accept))
	}

	for _, h := range c.Refuse {
		err := checkIsolatedProviderHost(h)
		if err == nil {
			t.Errorf("refuse entry %.80q accepted", h)
			continue
		}
		if h != "" && strings.Contains(err.Error(), h) {
			t.Errorf("the refusal of %.80q echoes the entry: %v", h, err)
		}
		// Through the env parser too, for an entry it would not trim to something else: it trims
		// whitespace and skips empties, and a comma would split the entry.
		if h == "" || strings.TrimSpace(h) != h || strings.Contains(h, ",") {
			continue
		}
		list, perr := parseIsolatedProviderHosts("ok.example.com," + h)
		if perr == nil {
			t.Errorf("parse accepted the refuse entry %.80q: %v", h, list)
			continue
		}
		if !strings.Contains(perr.Error(), "UZI_ISOLATED_PROVIDER_HOSTS entry 2") {
			t.Errorf("parse error for %.80q = %q, want one naming UZI_ISOLATED_PROVIDER_HOSTS entry 2", h, perr)
		}
		if strings.Contains(perr.Error(), h) {
			t.Errorf("parse error for %.80q echoes the entry: %v", h, perr)
		}
	}
}

// TestIsolatedProviderHostFixtureIsNotVacuous pins the fixture's own coverage, so an edit that
// drops a rule's cases cannot pass quietly: each boundary the grammar states appears on both sides.
func TestIsolatedProviderHostFixtureIsNotVacuous(t *testing.T) {
	c := loadIsolatedProviderHostCases(t)
	has := func(list []string, ok func(string) bool) bool {
		for _, h := range list {
			if ok(h) {
				return true
			}
		}
		return false
	}
	longestLabel := func(h string) int {
		n := 0
		for _, l := range strings.Split(h, ".") {
			n = max(n, len(l))
		}
		return n
	}
	for name, ok := range map[string]func(string) bool{
		"a 63-byte label":                  func(h string) bool { return longestLabel(h) == 63 },
		"a 253-byte name":                  func(h string) bool { return len(h) == 253 },
		"an xn-- label":                    func(h string) bool { return strings.Contains(h, "xn--") },
		"a two-label name":                 func(h string) bool { return strings.Count(h, ".") == 1 },
		"the model host api.anthropic.com": func(h string) bool { return h == "api.anthropic.com" },
	} {
		if !has(c.Accept, ok) {
			t.Errorf("accept has no case for %s", name)
		}
	}
	for name, ok := range map[string]func(string) bool{
		"a 64-byte label":               func(h string) bool { return longestLabel(h) == 64 },
		"a 254-byte name":               func(h string) bool { return len(h) == 254 },
		"the empty string":              func(h string) bool { return h == "" },
		"uppercase":                     func(h string) bool { return h != strings.ToLower(h) },
		"a wildcard":                    func(h string) bool { return strings.Contains(h, "*") },
		"a scheme":                      func(h string) bool { return strings.Contains(h, "://") },
		"a port":                        func(h string) bool { return strings.Contains(h, ":443") },
		"a path":                        func(h string) bool { return strings.Contains(h, "/") && !strings.Contains(h, "://") },
		"a trailing dot":                func(h string) bool { return strings.HasSuffix(h, ".") },
		"a doubled dot":                 func(h string) bool { return strings.Contains(h, "..") },
		"dotted-decimal":                func(h string) bool { return h == "1.2.3.4" },
		"numeric shorthand 0x7f.0x1":    func(h string) bool { return h == "0x7f.0x1" },
		"a numeric-led last label a.1b": func(h string) bool { return h == "a.1b" },
		"a bare IPv6 literal":           func(h string) bool { return h == "::1" },
		"a bracketed IPv6 literal":      func(h string) bool { return h == "[::1]" },
		"localhost":                     func(h string) bool { return h == "localhost" },
		"a single label":                func(h string) bool { return h == "single" },
		"a leading hyphen":              func(h string) bool { return strings.HasPrefix(h, "-") },
		"a trailing label hyphen":       func(h string) bool { return strings.Contains(h, "-.") },
		"an embedded space":             func(h string) bool { return strings.Contains(h, " ") },
		"a .localhost name":             func(h string) bool { return strings.HasSuffix(h, ".localhost") },
		"a .local name":                 func(h string) bool { return strings.HasSuffix(h, ".local") && !strings.HasSuffix(h, ".cluster.local") },
		"a .internal name":              func(h string) bool { return strings.HasSuffix(h, ".internal") },
		"an .arpa name":                 func(h string) bool { return strings.HasSuffix(h, ".arpa") },
		"a .svc name":                   func(h string) bool { return strings.HasSuffix(h, ".svc") },
		"a .cluster.local name":         func(h string) bool { return strings.HasSuffix(h, ".cluster.local") },
	} {
		if !has(c.Refuse, ok) {
			t.Errorf("refuse has no case for %s", name)
		}
	}
}

// TestParseIsolatedProviderHosts: empty means no list, entries are trimmed and deduplicated in
// first-seen order, and a bad entry is a boot error naming the variable and the 1-based position of
// the entry among the non-empty ones, never the entry's text.
func TestParseIsolatedProviderHosts(t *testing.T) {
	for _, empty := range []string{"", "   ", " , ,", ",,"} {
		got, err := parseIsolatedProviderHosts(empty)
		if err != nil || got != nil {
			t.Errorf("parse(%q) = %v, %v; want nil, nil", empty, got, err)
		}
	}

	got, err := parseIsolatedProviderHosts(" gw-b.example.com , gw-a.example.com,, gw-b.example.com ,api.anthropic.com,gw-a.example.com ")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []string{"gw-b.example.com", "gw-a.example.com", "api.anthropic.com"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parse = %v, want %v (trimmed, deduplicated, first-seen order)", got, want)
	}

	// The position counts non-empty entries, so a skipped empty does not shift it.
	const bad = "Zz-Bad-Entry.example.com"
	for _, raw := range []string{
		"ok.example.com, " + bad,
		"ok.example.com,, " + bad,
		" ,ok.example.com , " + bad + " ,other.example.com",
	} {
		_, err := parseIsolatedProviderHosts(raw)
		if err == nil {
			t.Fatalf("parse(%q) accepted an uppercase entry", raw)
		}
		if !strings.Contains(err.Error(), "UZI_ISOLATED_PROVIDER_HOSTS entry 2") {
			t.Errorf("parse(%q) error %q does not name UZI_ISOLATED_PROVIDER_HOSTS entry 2", raw, err)
		}
		if strings.Contains(err.Error(), bad) || strings.Contains(strings.ToLower(err.Error()), strings.ToLower(bad)) {
			t.Errorf("parse(%q) error %q echoes the entry text", raw, err)
		}
	}
	if _, err := parseIsolatedProviderHosts("zz-first-bad-entry.internal"); err == nil || !strings.Contains(err.Error(), "UZI_ISOLATED_PROVIDER_HOSTS entry 1") || strings.Contains(err.Error(), "zz-first-bad-entry") {
		t.Errorf("first-entry error = %v, want one naming entry 1 without the text", err)
	}
}

// TestLoadReadsIsolatedProviderHosts is the boot-level proof: Load carries the parsed list, parses
// it whether or not anything else is set, and refuses boot on a bad entry with an error that names
// the variable and the position but not the entry.
func TestLoadReadsIsolatedProviderHosts(t *testing.T) {
	autoselectEnv(t)
	const env = "UZI_ISOLATED_PROVIDER_HOSTS"

	// Truly unset, not just empty: t.Setenv registers the restore, then Unsetenv removes it.
	t.Setenv(env, "x")
	if err := os.Unsetenv(env); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with %s unset: %v", env, err)
	}
	if cfg.IsolatedProviderHosts != nil {
		t.Errorf("default = %v, want nil", cfg.IsolatedProviderHosts)
	}

	// Parsed with the provider base-URL allowlist empty: the host list does not depend on it.
	t.Setenv("UZI_PROVIDER_ALLOWED_BASE_URLS", "")
	t.Setenv(env, " gw-a.example.com , gw-b.example.com,gw-a.example.com")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load = %v", err)
	}
	if want := []string{"gw-a.example.com", "gw-b.example.com"}; !reflect.DeepEqual(cfg.IsolatedProviderHosts, want) {
		t.Errorf("IsolatedProviderHosts = %v, want %v", cfg.IsolatedProviderHosts, want)
	}
	if cfg.ProviderAllowedBaseURLs != nil {
		t.Errorf("ProviderAllowedBaseURLs = %v, want nil", cfg.ProviderAllowedBaseURLs)
	}

	t.Setenv(env, "gw-a.example.com,Zz-Boot-Bad.example.com")
	_, err = Load()
	if err == nil {
		t.Fatal("Load accepted an uppercase entry")
	}
	if !strings.Contains(err.Error(), env+" entry 2") {
		t.Errorf("boot error = %q, want one naming %s entry 2", err, env)
	}
	if strings.Contains(strings.ToLower(err.Error()), "zz-boot-bad") {
		t.Errorf("boot error %q echoes the entry text", err)
	}
}
